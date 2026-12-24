package combine_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/fiber/v3/middleware/basicauth"
	"github.com/gofiber/fiber/v3/middleware/combine"
	"github.com/gofiber/fiber/v3/middleware/csrf"
	"github.com/gofiber/fiber/v3/middleware/ipfilter"
	"github.com/gofiber/fiber/v3/middleware/keyauth"
	"github.com/gofiber/fiber/v3/middleware/limiter"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/session"
)

const (
	keyHeader    = "X-API-Key"
	keyChallenge = `ApiKey realm="Restricted"`
)

// withPassword authenticates a request as john with basicauth.
func withPassword(password string) apptest.Option {
	return apptest.WithHeader(fiber.HeaderAuthorization, "Basic "+base64.StdEncoding.EncodeToString([]byte("john:"+password)))
}

// newAPIKey returns a method that accepts the key "service".
func newAPIKey() fiber.Handler {
	return keyauth.New(keyauth.Config{
		Extractor: extractors.FromHeader(keyHeader),
		Validator: func(_ fiber.Ctx, key string) (bool, error) { return key == "service", nil },
	})
}

// newPassword returns a method that accepts any user with the password "secret".
func newPassword() fiber.Handler {
	return basicauth.New(basicauth.Config{
		Realm:      "users",
		Authorizer: func(_, password string, _ fiber.Ctx) bool { return password == "secret" },
	})
}

// newToken returns a method that accepts the bearer tokens "guest" and "admin". It stores the token, as the JWT
// middleware stores the claims.
func newToken() fiber.Handler {
	return keyauth.New(keyauth.Config{Validator: func(c fiber.Ctx, key string) (bool, error) {
		c.Locals("role", key)
		return key == "guest" || key == "admin", nil
	}})
}

// isAdmin lets a request through if its token is that of an administrator.
func isAdmin(c fiber.Ctx) error {
	if c.Locals("role") != "admin" {
		return fiber.ErrForbidden
	}
	return c.Next()
}

// newOffice returns a method that accepts the addresses in 10.0.0.0/8. An app with officeConfig reads the address from
// X-Forwarded-For.
func newOffice() fiber.Handler {
	return ipfilter.New(ipfilter.Config{AllowedIPs: []string{"10.0.0.0/8"}})
}

func officeConfig() fiber.Config {
	return fiber.Config{
		TrustProxy: true, ProxyHeader: fiber.HeaderXForwardedFor, EnableIPValidation: true,
		TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}},
	}
}

// whoami answers with what the methods stored about the client.
func whoami(c fiber.Ctx) error {
	return c.SendString(fmt.Sprintf("user %q, key %q, role %v",
		basicauth.UsernameFromContext(c), keyauth.TokenFromContext(c), c.Locals("role")))
}

// Test_Authentication names each group after the rule it stands for, and sends it the requests that a mistake in the
// group would let in. The rows with a key from outside the office cover the authorization bypass that @fastify/auth had
// (CVE-2026-92087): a failed check in a nested group was forgotten once a later one passed.
func Test_Authentication(t *testing.T) {
	t.Parallel()
	const (
		tokenChallenge    = `Bearer realm="Restricted"`
		passwordChallenge = `Basic realm="users", charset="UTF-8"`
		service           = `user "", key "service", role <nil>`
		john              = `user "john", key "", role <nil>`
		admin             = `user "", key "admin", role admin`
	)
	apiKey, password, token, office := newAPIKey(), newPassword(), newToken(), newOffice()
	groups := map[string]fiber.Handler{
		"key or password":                  combine.Any(apiKey, password),
		"key, or token of an admin":        combine.Any(apiKey, combine.All(token, isAdmin)),
		"token of an admin, or key":        combine.Any(combine.All(token, isAdmin), apiKey),
		"key or token, of an admin":        combine.All(combine.Any(apiKey, token), isAdmin),
		"key in the office, or password":   combine.Any(combine.All(office, apiKey), password),
		"key, in the office, or password":  combine.Any(combine.All(apiKey, office), password),
		"password, or key in the office":   combine.Any(password, combine.All(office, apiKey)),
		"password, or key, in the office":  combine.Any(password, combine.All(apiKey, office)),
		"(key or password), in the office": combine.All(combine.Any(apiKey, password), office),
		"in the office, (key or password)": combine.All(office, combine.Any(apiKey, password)),
	}
	type options = []apptest.Option
	key := func(value string) apptest.Option { return apptest.WithHeader(keyHeader, value) }
	bearer := func(value string) apptest.Option {
		return apptest.WithHeader(fiber.HeaderAuthorization, "Bearer "+value)
	}
	from := func(ip string) apptest.Option { return apptest.WithHeader(fiber.HeaderXForwardedFor, ip) }
	inside, outside := from("10.1.2.3"), from("203.0.113.7")
	for _, tc := range []struct {
		group      string
		name       string
		body       string // for a refusal, the body of the method that answers
		request    options
		challenges []string
		status     int
	}{
		{group: "key or password", name: "nothing", status: 401, body: "Unauthorized", challenges: []string{keyChallenge, passwordChallenge}},
		{group: "key or password", name: "the key", request: options{key("service")}, status: 200, body: service},
		{group: "key or password", name: "the password", request: options{withPassword("secret")}, status: 200, body: john},
		{group: "key or password", name: "a wrong key and the password", request: options{key("?"), withPassword("secret")}, status: 200, body: john},
		{group: "key or password", name: "the key and a wrong password", request: options{key("service"), withPassword("?")}, status: 200, body: service},
		{group: "key or password", name: "both wrong", request: options{key("?"), withPassword("?")}, status: 401, body: "Unauthorized", challenges: []string{keyChallenge, passwordChallenge}},

		{group: "key, or token of an admin", name: "the key", request: options{key("service")}, status: 200, body: service},
		{group: "key, or token of an admin", name: "an admin", request: options{bearer("admin")}, status: 200, body: admin},
		{group: "key, or token of an admin", name: "a guest", request: options{bearer("guest")}, status: 403, body: "Forbidden", challenges: []string{keyChallenge}},
		{group: "key, or token of an admin", name: "nothing", status: 401, body: keyauth.ErrMissingOrMalformedAPIKey.Error(), challenges: []string{keyChallenge, tokenChallenge}},
		{group: "token of an admin, or key", name: "a guest with the key", request: options{bearer("guest"), key("service")}, status: 200, body: service},
		{group: "key or token, of an admin", name: "an admin", request: options{bearer("admin")}, status: 200, body: admin},
		{group: "key or token, of an admin", name: "the key", request: options{key("service")}, status: 403, body: "Forbidden"},
		{group: "key or token, of an admin", name: "a guest", request: options{bearer("guest")}, status: 403, body: "Forbidden"},

		{group: "key in the office, or password", name: "the key inside", request: options{key("service"), inside}, status: 200, body: service},
		{group: "key in the office, or password", name: "the key outside", request: options{key("service"), outside}, status: 401, body: "Unauthorized", challenges: []string{passwordChallenge}},
		{group: "key in the office, or password", name: "a wrong key inside", request: options{key("?"), inside}, status: 401, body: "Unauthorized", challenges: []string{keyChallenge, passwordChallenge}},
		{group: "key in the office, or password", name: "the password outside", request: options{withPassword("secret"), outside}, status: 200, body: john},
		{group: "key, in the office, or password", name: "the key outside", request: options{key("service"), outside}, status: 401, body: "Unauthorized", challenges: []string{passwordChallenge}},
		{group: "key, in the office, or password", name: "the key and the password outside", request: options{key("service"), withPassword("secret"), outside}, status: 200, body: john},
		{group: "password, or key in the office", name: "the key outside", request: options{key("service"), outside}, status: 403, body: "Forbidden", challenges: []string{passwordChallenge}},
		{group: "password, or key, in the office", name: "the key outside", request: options{key("service"), outside}, status: 403, body: "Forbidden", challenges: []string{passwordChallenge}},
		{group: "(key or password), in the office", name: "the key inside", request: options{key("service"), inside}, status: 200, body: service},
		{group: "(key or password), in the office", name: "the key outside", request: options{key("service"), outside}, status: 403, body: "Forbidden"},
		{group: "(key or password), in the office", name: "the password outside", request: options{withPassword("secret"), outside}, status: 403, body: "Forbidden"},
		{group: "in the office, (key or password)", name: "the password inside", request: options{withPassword("secret"), inside}, status: 200, body: john},
		{group: "in the office, (key or password)", name: "the key outside", request: options{key("service"), outside}, status: 403, body: "Forbidden"},
		{group: "in the office, (key or password)", name: "nothing inside", request: options{inside}, status: 401, body: "Unauthorized", challenges: []string{keyChallenge, passwordChallenge}},
	} {
		t.Run(tc.group+"/"+tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(officeConfig())
			app.Get("/", groups[tc.group], whoami)

			resp := apptest.ExpectBody(t, app, apptest.Req(fiber.MethodGet, "/", tc.request...), tc.status, tc.body)
			require.Equal(t, tc.challenges, resp.Header.Values(fiber.HeaderWWWAuthenticate))
		})
	}
}

// Whatever a middleware that refuses the request leaves on it, the response is the same as without that middleware.
func Test_Any_AfterMiddlewareRefused(t *testing.T) {
	t.Parallel()
	for name, refused := range map[string]fiber.Handler{
		"keyauth":     newToken(),
		"basicauth":   newPassword(),
		"ipfilter":    newOffice(),
		"csrf":        csrf.New(),
		"limiter":     limiter.New(limiter.Config{MaxFunc: func(fiber.Ctx) int { return -1 }}),
		"session":     combine.All(session.New(), refuse("no user")),
		"net/http":    adaptor.HTTPMiddleware(func(http.Handler) http.Handler { return http.NotFoundHandler() }),
		"passed some": combine.All(limiter.New(), csrf.New(csrf.Config{Next: func(fiber.Ctx) bool { return true }}), session.New(), refuse("last")),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			respond := func(method fiber.Handler) string {
				app := fiber.New(officeConfig())
				app.Post("/", method, whoami)
				return dump(t, app, apptest.Req(fiber.MethodPost, "/", apptest.WithHeader(keyHeader, "service")))
			}
			want := respond(newAPIKey())
			require.Contains(t, want, "200 OK")
			require.Equal(t, want, respond(combine.Any(refused, newAPIKey())))
		})
	}
}

// A method that read the request body leaves it for the next one and for the handler, also if the server streams it.
func Test_Any_RequestBody(t *testing.T) {
	t.Parallel()
	const form = "old=wrong&new=service"
	field := func(name string) fiber.Handler {
		return keyauth.New(keyauth.Config{
			Extractor: extractors.FromForm(name),
			Validator: func(_ fiber.Ctx, key string) (bool, error) { return key == "service", nil },
		})
	}
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("streamed %v", stream), func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{StreamRequestBody: stream})
			app.Post("/", combine.Any(field("old"), field("new")), func(c fiber.Ctx) error { return c.Send(c.Body()) })

			req := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader(form))
			req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationForm)
			apptest.ExpectBody(t, app, req, fiber.StatusOK, form)
		})
	}
}

// limiter looks at the answer after its c.Next() returns. The methods after it and the handler have run by then.
func Test_All_Limiter(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", combine.Any(combine.All(limiter.New(limiter.Config{Max: 1, SkipFailedRequests: true}), newAPIKey()), newPassword()), whoami)
	key := func(value string) *http.Request {
		return apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(keyHeader, value))
	}

	for range 3 {
		apptest.Expect(t, app, key("wrong"), fiber.StatusUnauthorized) // not counted
	}
	resp := apptest.Expect(t, app, key("service"), fiber.StatusOK)
	require.Equal(t, "0", resp.Header.Get("X-RateLimit-Remaining"))
	resp = apptest.Expect(t, app, key("service"), fiber.StatusUnauthorized)
	require.Empty(t, resp.Header.Get(fiber.HeaderRetryAfter), "the limit is not what the last method refused")
	apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/", withPassword("secret")), fiber.StatusOK)
}

// session saves after its c.Next() returns, so that includes what the handler stored.
func Test_All_Session(t *testing.T) {
	t.Parallel()
	loggedIn := func(c fiber.Ctx) error {
		if session.FromContext(c).Get("user") == nil {
			return c.SendStatus(fiber.StatusUnauthorized)
		}
		return c.Next()
	}
	sessions := session.New()
	app := fiber.New()
	app.Get("/login", sessions, func(c fiber.Ctx) error {
		session.FromContext(c).Set("user", "john")
		return nil
	})
	app.Get("/", combine.Any(combine.All(sessions, loggedIn), newAPIKey()), func(c fiber.Ctx) error {
		m := session.FromContext(c)
		if m == nil {
			return c.SendString("no session")
		}
		visits, ok := m.Get("visits").(int)
		if !ok {
			visits = 0
		}
		m.Set("visits", visits+1)
		return c.JSON(visits + 1)
	})
	login := apptest.Expect(t, app, "/login", fiber.StatusOK).Cookies()
	require.Len(t, login, 1)

	req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderCookie, login[0].Name+"="+login[0].Value))
	apptest.ExpectBody(t, app, req, fiber.StatusOK, "1")
	apptest.ExpectBody(t, app, req, fiber.StatusOK, "2")
	resp := apptest.ExpectBody(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(keyHeader, "service")), fiber.StatusOK, "no session")
	require.Empty(t, resp.Cookies())
	apptest.Expect(t, app, "/", fiber.StatusUnauthorized)
}

// The stores that a request uses keep the IDs they issued for it in one list. Its entries go back to a pool when the
// request ends. If one entry went back twice, two visitors would share a session.
func Test_Any_KeepsSessionsApart(t *testing.T) {
	t.Parallel()
	visitors := session.NewStore(session.Config{Extractor: extractors.FromCookie("visitor")})
	logins := session.NewStore(session.Config{Extractor: extractors.FromCookie("login")})
	// id returns the ID of the session that store has for the request.
	id := func(c fiber.Ctx, store *session.Store) string {
		s, err := store.Get(c)
		require.NoError(t, err)
		defer s.Release()
		require.NoError(t, s.Save())
		return s.ID()
	}
	app := fiber.New()
	app.Use(recoverer.New(), func(c fiber.Ctx) error {
		visitor := id(c, visitors)
		err := c.Next()
		require.Equal(t, visitor, id(c, visitors), "the session of another visitor")
		return err
	})
	app.Get("/", combine.Any(func(c fiber.Ctx) error {
		id(c, logins)
		return c.SendStatus(fiber.StatusUnauthorized)
	}, newAPIKey()), func(c fiber.Ctx) error { return c.SendString(granted) })
	app.Get("/visit", func(c fiber.Ctx) error { return c.SendString("alone") })
	app.Get("/meet", func(c fiber.Ctx) error {
		apptest.ExpectBody(t, app, "/visit", fiber.StatusOK, "alone")
		return c.SendString("met")
	})

	for range 20 {
		apptest.ExpectBody(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(keyHeader, "service")), fiber.StatusOK, granted)
	}
	apptest.ExpectBody(t, app, "/meet", fiber.StatusOK, "met")
}

// A client that sends an API key needs no CSRF token. A browser that is logged in with a cookie does.
func Test_All_CSRF(t *testing.T) {
	t.Parallel()
	hasSession := func(c fiber.Ctx) error {
		if c.Cookies("user") == "" {
			return c.SendStatus(fiber.StatusUnauthorized)
		}
		return c.Next()
	}
	app := fiber.New()
	app.All("/", combine.Any(newAPIKey(), combine.All(hasSession, csrf.New())), whoami)
	resp := apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderCookie, "user=john")), fiber.StatusOK)
	require.Len(t, resp.Cookies(), 1)
	token := resp.Cookies()[0]
	cookies := apptest.WithHeader(fiber.HeaderCookie, "user=john; "+token.Name+"="+token.Value)

	for _, tc := range []struct {
		name    string
		request []apptest.Option
		cookies int
		status  int
	}{
		{name: "nothing", status: fiber.StatusUnauthorized},
		{name: "the cookies", request: []apptest.Option{cookies}, status: fiber.StatusForbidden},
		{name: "a forged token", request: []apptest.Option{cookies, apptest.WithHeader(csrf.HeaderName, "forged")}, status: fiber.StatusForbidden},
		{name: "the token without a login", request: []apptest.Option{apptest.WithHeader(csrf.HeaderName, token.Value)}, status: fiber.StatusUnauthorized},
		{name: "the token", request: []apptest.Option{cookies, apptest.WithHeader(csrf.HeaderName, token.Value)}, status: fiber.StatusOK, cookies: 1},
		{name: "the key", request: []apptest.Option{apptest.WithHeader(keyHeader, "service")}, status: fiber.StatusOK},
		{name: "the key and the cookies", request: []apptest.Option{cookies, apptest.WithHeader(keyHeader, "service")}, status: fiber.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp := apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/", tc.request...), tc.status)
			if tc.status == fiber.StatusOK {
				require.Len(t, resp.Cookies(), tc.cookies)
			}
		})
	}
}

// A net/http middleware lets a request through by calling next, and may pass on a context of its own.
func Test_NetHTTPMiddleware(t *testing.T) {
	t.Parallel()
	team := adaptor.HTTPMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			name := r.Header.Get("X-Team")
			if name == "" {
				http.Error(w, "no team", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey("team"), name)))
		})
	})
	app := fiber.New()
	handler := func(c fiber.Ctx) error { return c.SendString(fmt.Sprint(c.Value(ctxKey("team")))) }
	app.Get("/any", combine.Any(newAPIKey(), team), handler)
	app.Get("/all", combine.All(team, newAPIKey()), handler)
	inTeam, withKey := apptest.WithHeader("X-Team", "blue"), apptest.WithHeader(keyHeader, "service")

	apptest.ExpectBody(t, app, apptest.Req(fiber.MethodGet, "/any", inTeam), fiber.StatusOK, "blue")
	apptest.ExpectBody(t, app, apptest.Req(fiber.MethodGet, "/any", withKey), fiber.StatusOK, "<nil>")
	apptest.ExpectBody(t, app, "/any", fiber.StatusForbidden, "no team\n")
	apptest.ExpectBody(t, app, apptest.Req(fiber.MethodGet, "/all", inTeam, withKey), fiber.StatusOK, "blue")
	apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/all", inTeam), fiber.StatusUnauthorized)
	apptest.ExpectBody(t, app, apptest.Req(fiber.MethodGet, "/all", withKey), fiber.StatusForbidden, "no team\n")
}

// Concurrent requests do not see each other's groups.
func Test_ParallelRequests(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", combine.Any(combine.All(newToken(), isAdmin), combine.All(pass, newAPIKey()), newPassword()), whoami)
	requests := []struct {
		option apptest.Option
		body   string
		status int
	}{
		{option: apptest.WithHeader(fiber.HeaderAuthorization, "Bearer admin"), status: 200, body: `user "", key "admin", role admin`},
		{option: apptest.WithHeader(fiber.HeaderAuthorization, "Bearer guest"), status: 401, body: "Unauthorized"},
		{option: apptest.WithHeader(keyHeader, "service"), status: 200, body: `user "", key "service", role <nil>`},
		{option: withPassword("secret"), status: 200, body: `user "john", key "", role <nil>`},
		{option: withPassword("wrong"), status: 401, body: "Unauthorized"},
	}
	for i := range 20 {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			for j := range 50 {
				req := requests[(i+j)%len(requests)]
				apptest.ExpectBody(t, app, apptest.Req(fiber.MethodGet, "/", req.option), req.status, req.body)
			}
		})
	}
}
