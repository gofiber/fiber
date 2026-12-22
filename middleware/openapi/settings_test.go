package openapi

import (
	"html"
	"maps"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/basicauth"
	"github.com/gofiber/fiber/v3/middleware/cache"
	"github.com/gofiber/fiber/v3/middleware/csrf"
	"github.com/gofiber/fiber/v3/middleware/deprecation"
	"github.com/gofiber/fiber/v3/middleware/healthcheck"
	"github.com/gofiber/fiber/v3/middleware/idempotency"
	"github.com/gofiber/fiber/v3/middleware/keyauth"
	"github.com/gofiber/fiber/v3/middleware/limiter"
	"github.com/gofiber/fiber/v3/middleware/paginate"
	"github.com/gofiber/fiber/v3/middleware/requestid"
	"github.com/gofiber/fiber/v3/middleware/responsetime"
	"github.com/gofiber/fiber/v3/middleware/session"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/stretchr/testify/require"
)

// keyAuthFrom is the keyauth middleware reading its key with extractor.
func keyAuthFrom(extractor extractors.Extractor) fiber.Handler {
	return keyauth.New(keyauth.Config{Extractor: extractor, Validator: func(fiber.Ctx, string) (bool, error) { return true, nil }})
}

// Test_OpenAPI_KeyAuthSettings pins that the document says where a keyauth middleware reads its key from: one scheme
// for each source, any of which lets a request in.
func Test_OpenAPI_KeyAuthSettings(t *testing.T) {
	t.Parallel()
	apiKey := func(in, name string) map[string]any { return map[string]any{"type": "apiKey", "in": in, "name": name} }
	bearer := map[string]any{"type": "http", "scheme": "bearer"}
	basic := map[string]any{"type": "http", "scheme": "basic"}
	header := extractors.FromHeader("X-API-Key")
	needs := func(schemes ...string) map[string]any {
		requirement := map[string]any{}
		for _, scheme := range schemes {
			requirement[scheme] = []any{}
		}
		return requirement
	}
	for _, tc := range []struct {
		schemes  map[string]any
		name     string
		handlers []any
		security []any
		cfg      Config
	}{
		{name: "by default", handlers: []any{chainKeyAuth()}, security: []any{needs("bearerAuth")}, schemes: map[string]any{"bearerAuth": bearer}},
		{name: "a header", handlers: []any{keyAuthFrom(header)}, security: []any{needs("apiKeyAuth")}, schemes: map[string]any{"apiKeyAuth": apiKey("header", "X-API-Key")}},
		{name: "a query parameter", handlers: []any{keyAuthFrom(extractors.FromQuery("key"))}, security: []any{needs("apiKeyAuth")}, schemes: map[string]any{"apiKeyAuth": apiKey("query", "key")}},
		{name: "a cookie", handlers: []any{keyAuthFrom(extractors.FromCookie("key"))}, security: []any{needs("apiKeyAuth")}, schemes: map[string]any{"apiKeyAuth": apiKey("cookie", "key")}},
		{name: "another scheme of Authorization", handlers: []any{keyAuthFrom(extractors.FromAuthHeader("Token"))}, security: []any{needs("tokenAuth")}, schemes: map[string]any{"tokenAuth": map[string]any{"type": "http", "scheme": "token"}}},
		{name: "Authorization as it is", handlers: []any{keyAuthFrom(extractors.FromAuthHeader(""))}, security: []any{needs("apiKeyAuth")}, schemes: map[string]any{"apiKeyAuth": apiKey("header", "Authorization")}},
		{
			name: "one of several sources", handlers: []any{keyAuthFrom(extractors.Chain(extractors.FromAuthHeader("Bearer"), extractors.Chain(header, extractors.FromForm("key"))))},
			security: []any{needs("bearerAuth"), needs("apiKeyAuth")}, schemes: map[string]any{"bearerAuth": bearer, "apiKeyAuth": apiKey("header", "X-API-Key")},
		},
		{
			name: "beside another authentication", handlers: []any{chainBasicAuth(), keyAuthFrom(extractors.Chain(extractors.FromAuthHeader("Bearer"), header))},
			security: []any{needs("basicAuth", "bearerAuth"), needs("basicAuth", "apiKeyAuth")},
			schemes:  map[string]any{"basicAuth": basic, "bearerAuth": bearer, "apiKeyAuth": apiKey("header", "X-API-Key")},
		},
		{
			name: "two keys on one route", handlers: []any{keyAuthFrom(header), keyAuthFrom(extractors.FromHeader("X-Admin-Key"))},
			security: []any{needs("apiKeyAuth", "apiKeyAuth_X-Admin-Key")},
			schemes:  map[string]any{"apiKeyAuth": apiKey("header", "X-API-Key"), "apiKeyAuth_X-Admin-Key": apiKey("header", "X-Admin-Key")},
		},
		{name: "a source OpenAPI has no scheme for", handlers: []any{keyAuthFrom(extractors.FromForm("key"))}},
		{
			name: "KeyAuthLookup wins", handlers: []any{keyAuthFrom(header)}, cfg: Config{KeyAuthLookup: &APIKeyLookup{In: "query", Name: "k"}},
			security: []any{needs("apiKeyAuth")}, schemes: map[string]any{"apiKeyAuth": apiKey("query", "k")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/x", tc.handlers[0], append(tc.handlers[1:len(tc.handlers):len(tc.handlers)], listUsers)...)
			spec := modelSpec(t, app, tc.cfg)
			op := modelOperation(t, spec, "/x", "get")
			require.Contains(t, chainResponses(t, op), "401")
			if tc.security == nil {
				require.NotContains(t, op, "security")
				require.NotContains(t, spec, "components")
				return
			}
			require.Equal(t, tc.security, op["security"])
			require.Equal(t, tc.schemes, requireMap(t, spec["components"])["securitySchemes"])
		})
	}
}

// Test_OpenAPI_SettingsPerRoute pins that each route shows the instance it is behind, on the route, a group, a mounted
// app or a domain, and that the closest one wins where two of a kind are.
func Test_OpenAPI_SettingsPerRoute(t *testing.T) {
	t.Parallel()
	id := func(header string) fiber.Handler { return requestid.New(requestid.Config{Header: header}) }
	app, sub := fiber.New(), fiber.New()
	app.Use(id("X-App"))
	app.Get("/app", listUsers)
	app.Get("/route", id("X-Route"), listUsers)
	app.Group("/group", id("X-Group")).Get("/x", listUsers)
	sub.Use(id("X-Sub"))
	sub.Get("/x", listUsers)
	app.Use("/sub", sub)
	app.Domain("api.example.com").Get("/domain", id("X-Domain"), listUsers)
	app.Get("/one", keyAuthFrom(extractors.FromHeader("X-One")), listUsers)
	app.Get("/two", keyAuthFrom(extractors.FromHeader("X-Two")), listUsers)
	app.Get("/one-again", keyAuthFrom(extractors.FromHeader("X-One")), listUsers)
	spec := modelSpec(t, app)
	for path, header := range map[string]string{"/app": "X-App", "/route": "X-Route", "/group/x": "X-Group", "/sub/x": "X-Sub", "/domain": "X-Domain"} {
		headers := chainHeaders(t, rfResp(t, spec, path, "get", "200"))
		require.ElementsMatch(t, []string{header}, rfKeys(headers), path)
	}
	for path, scheme := range map[string]string{"/one": "apiKeyAuth", "/two": "apiKeyAuth_X-Two", "/one-again": "apiKeyAuth"} {
		require.Equal(t, []any{map[string]any{scheme: []any{}}}, modelOperation(t, spec, path, "get")["security"], path)
	}
}

// Test_OpenAPI_MiddlewareSettings compares, for each middleware, the parameters, the response headers and the statuses
// documented for an instance with settings of its own.
func Test_OpenAPI_MiddlewareSettings(t *testing.T) {
	t.Parallel()
	limited := limiter.New(limiter.Config{DisableHeaders: true})
	for _, tc := range []struct {
		handler  fiber.Handler
		name     string
		params   map[string]bool // by location and name, whether each is required
		headers  []string        // of the success response
		statuses []string        // 200 when empty
		cfg      Config
	}{
		{name: "requestid", handler: requestid.New(requestid.Config{Header: "X-Correlation-Id"}), headers: []string{"X-Correlation-Id"}},
		{name: "requestid, configured", handler: requestid.New(requestid.Config{Header: "X-Correlation-Id"}), cfg: Config{RequestIDHeader: "X-Edge-Id"}, headers: []string{"X-Edge-Id"}},
		{name: "cache", handler: cache.New(cache.Config{CacheHeader: "X-Saved"}), headers: []string{"X-Saved"}},
		{name: "responsetime", handler: responsetime.New(responsetime.Config{Header: "X-Took"}), headers: []string{"X-Took"}},
		{name: "idempotency", handler: idempotency.New(idempotency.Config{KeyHeader: "X-Once"}), params: map[string]bool{"header:X-Once": false}},
		{
			name: "idempotency that requires a key and marks a replay", handler: idempotency.New(idempotency.Config{RequireKey: true, ReplayHeader: "X-Replayed"}),
			params: map[string]bool{"header:Idempotency-Key": true}, headers: []string{"X-Replayed"}, statuses: []string{"200", "400"},
		},
		{name: "limiter without headers", handler: limited, statuses: []string{"200", "429"}},
		{name: "csrf from a header", handler: csrf.New(csrf.Config{Extractor: extractors.FromHeader("X-Token")}), params: map[string]bool{"header:X-Token": true}, statuses: []string{"200", "403"}},
		{name: "csrf from a query parameter", handler: csrf.New(csrf.Config{Extractor: extractors.FromQuery("t")}), params: map[string]bool{"query:t": true}, statuses: []string{"200", "403"}},
		{name: "csrf from a form", handler: csrf.New(csrf.Config{Extractor: extractors.FromForm("t")}), statuses: []string{"200", "403"}},
		{
			name: "csrf from one of two", handler: csrf.New(csrf.Config{Extractor: extractors.Chain(extractors.FromHeader("X-Token"), extractors.FromForm("t"))}),
			params: map[string]bool{"header:X-Token": false}, statuses: []string{"200", "403"},
		},
		{name: "csrf, configured", handler: csrf.New(csrf.Config{Extractor: extractors.FromForm("t")}), cfg: Config{CSRFHeader: "X-Edge-Token"}, params: map[string]bool{"header:X-Edge-Token": true}, statuses: []string{"200", "403"}},
		{name: "csrf without a token", handler: csrf.NewCrossOriginProtection(), statuses: []string{"200", "403"}},
		{name: "session in a header", handler: session.New(session.Config{Extractor: extractors.FromHeader("X-Session")}), params: map[string]bool{"header:X-Session": false}, headers: []string{"X-Session"}},
		{
			name: "session of a store", handler: session.New(session.Config{Store: session.NewStore(session.Config{Extractor: extractors.FromHeader("X-Session")})}),
			params: map[string]bool{"header:X-Session": false}, headers: []string{"X-Session"},
		},
		{name: "session read from a query parameter only", handler: session.New(session.Config{Extractor: extractors.FromQuery("sid")}), params: map[string]bool{"query:sid": false}},
		{
			name: "session in a cookie or a header", handler: session.New(session.Config{Extractor: extractors.Chain(extractors.FromCookie("sid"), extractors.FromHeader("X-Session"))}),
			params: map[string]bool{"cookie:sid": false, "header:X-Session": false}, headers: []string{"Set-Cookie", "X-Session"},
		},
		{
			name: "session, configured", handler: session.New(session.Config{Extractor: extractors.FromHeader("X-Session")}), cfg: Config{SessionLookup: &APIKeyLookup{In: "cookie", Name: "edge"}},
			params: map[string]bool{"cookie:edge": false}, headers: []string{"Set-Cookie"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Post("/x", tc.handler, listUsers)
			op := modelOperation(t, modelSpec(t, app, tc.cfg), "/x", "post")
			params := map[string]bool{}
			for key, param := range chainParams(t, op) {
				required, ok := param["required"].(bool)
				params[key] = ok && required
			}
			if tc.params == nil {
				tc.params = map[string]bool{}
			}
			require.Equal(t, tc.params, params)
			responses := chainResponses(t, op)
			if tc.statuses == nil {
				tc.statuses = []string{"200"}
			}
			require.ElementsMatch(t, tc.statuses, rfKeys(responses))
			require.ElementsMatch(t, tc.headers, rfKeys(chainHeaders(t, responses["200"])))
			for status, resp := range responses {
				require.NotContains(t, chainHeaders(t, resp), fiber.HeaderRetryAfter, status)
			}
		})
	}
}

func Test_OpenAPI_HealthcheckSettings(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	for path, format := range map[string]healthcheck.ResponseFormat{
		"/text": healthcheck.FormatText, "/json": healthcheck.FormatJSON, "/xml": healthcheck.FormatXML, "/msgpack": healthcheck.FormatMsgPack, "/cbor": healthcheck.FormatCBOR,
	} {
		app.Get(path, healthcheck.New(healthcheck.Config{ResponseFormat: format}))
	}
	mediaTypes := func(spec map[string]any, path, status string) []string {
		return rfKeys(requireMap(t, rfResp(t, spec, path, "get", status)["content"]))
	}
	spec := modelSpec(t, app)
	for path, mediaType := range map[string]string{
		"/text": fiber.MIMETextPlainCharsetUTF8, "/json": fiber.MIMEApplicationJSON, "/xml": fiber.MIMEApplicationXML, "/msgpack": fiber.MIMEApplicationMsgPack, "/cbor": fiber.MIMEApplicationCBOR,
	} {
		require.Equal(t, []string{mediaType}, mediaTypes(spec, path, "200"), path)
		require.Equal(t, []string{mediaType}, mediaTypes(spec, path, "503"), path)
	}
	app = fiber.New()
	app.Get("/json", healthcheck.New(healthcheck.Config{ResponseFormat: healthcheck.FormatJSON}))
	spec = modelSpec(t, app, Config{HealthcheckProduces: fiber.MIMEApplicationXML})
	require.Equal(t, []string{fiber.MIMEApplicationXML}, mediaTypes(spec, "/json", "200"), "the config wins")
}

// Test_OpenAPI_DeprecationSettings pins that a route behind the deprecation middleware is deprecated once its date has
// passed, and documents the headers that are configured.
func Test_OpenAPI_DeprecationSettings(t *testing.T) {
	t.Parallel()
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	for _, tc := range []struct {
		config     deprecation.Config
		name       string
		headers    []string
		cfg        Config
		deprecated bool
	}{
		{name: "deprecated", config: deprecation.Config{Deprecation: past}, deprecated: true, headers: []string{"Deprecation"}},
		{name: "to be deprecated", config: deprecation.Config{Deprecation: future, Sunset: future}, headers: []string{"Deprecation", "Sunset"}},
		{name: "to end", config: deprecation.Config{Sunset: future, SunsetLink: "/policy"}, headers: []string{"Sunset", "Link"}},
		{name: "a policy", config: deprecation.Config{Link: "/policy"}, headers: []string{"Link"}},
		{name: "left out", config: deprecation.Config{Deprecation: past}, cfg: Config{InferMiddleware: func(_ *fiber.Route, name string) bool { return name != MiddlewareDeprecation }}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Group("/old", deprecation.New(tc.config)).Get("/x", listUsers)
			Doc(app.Get("/declared", listUsers)).Deprecated()
			spec := modelSpec(t, app, tc.cfg)
			op := modelOperation(t, spec, "/old/x", "get")
			require.Equal(t, tc.deprecated, op["deprecated"] != nil)
			require.ElementsMatch(t, tc.headers, rfKeys(chainHeaders(t, chainResponses(t, op)["200"])))
			require.Equal(t, true, modelOperation(t, spec, "/declared", "get")["deprecated"])
		})
	}
}

// Test_OpenAPI_PaginateSettings pins that a route behind the paginate middleware documents the query parameters it
// reads, with the names, the defaults and, where it refuses other values, the bounds it is configured with.
func Test_OpenAPI_PaginateSettings(t *testing.T) {
	t.Parallel()
	integer := func(keywords map[string]any) map[string]any {
		schema := map[string]any{"type": "integer"}
		maps.Copy(schema, keywords)
		return schema
	}
	for _, tc := range []struct {
		schemas map[string]map[string]any // by parameter name
		name    string
		headers []string
		config  paginate.Config
	}{
		{name: "by default", schemas: map[string]map[string]any{
			"page": integer(map[string]any{"default": 1.0}), "limit": integer(map[string]any{"default": 10.0}), "offset": integer(map[string]any{"default": 0.0}), "cursor": stringSchema,
		}},
		{
			name: "configured",
			config: paginate.Config{
				PageKey: "p", LimitKey: "size", OffsetKey: "skip", CursorKey: "after", PreviousCursorKey: "before", SortKey: "order", AllowedSorts: []string{"name", "id"},
				DefaultSort: "name", DefaultPage: 2, DefaultLimit: 20, MaxLimit: 50, Strict: true, LinkHeader: true,
			},
			schemas: map[string]map[string]any{
				"p": integer(map[string]any{"default": 2.0, "minimum": 1.0}), "size": integer(map[string]any{"default": 20.0, "minimum": 1.0, "maximum": 50.0}),
				"skip": integer(map[string]any{"default": 0.0, "minimum": 0.0}), "after": stringSchema, "before": stringSchema,
				"order": {"type": "string", "default": "name"},
			},
			headers: []string{"Link"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/x", paginate.New(tc.config), listUsers)
			app.Get("/left-out", paginate.New(tc.config), listUsers)
			spec := modelSpec(t, app, Config{InferMiddleware: func(r *fiber.Route, name string) bool { return name != MiddlewarePaginate || r.Path == "/x" }})
			op := modelOperation(t, spec, "/x", "get")
			schemas := map[string]map[string]any{}
			for key, param := range chainParams(t, op) {
				in, name, _ := strings.Cut(key, ":")
				require.Equal(t, "query", in)
				require.NotEqual(t, true, param["required"], name)
				require.NotEmpty(t, param["description"], name)
				schemas[name] = requireMap(t, param["schema"])
			}
			require.Equal(t, tc.schemas, schemas)
			require.ElementsMatch(t, []string{"200", "400"}, rfKeys(chainResponses(t, op)))
			require.ElementsMatch(t, tc.headers, rfKeys(chainHeaders(t, chainResponses(t, op)["200"])))
			require.Empty(t, chainParams(t, modelOperation(t, spec, "/left-out", "get")))
		})
	}
}

// Test_OpenAPI_TitleFromAppName pins that the document and the UI page are titled after the app, unless Config.Title
// titles them, and that two apps that share a handler keep their own.
func Test_OpenAPI_TitleFromAppName(t *testing.T) {
	t.Parallel()
	shared := New()
	for _, tc := range []struct {
		handler fiber.Handler
		name    string
		app     string
		want    string
	}{
		{name: "an app with a name", handler: shared, app: "Shop <v2>", want: "Shop <v2>"},
		{name: "another app with the same handler", handler: shared, app: "Bank", want: "Bank"},
		{name: "an app without a name", handler: shared, want: "Fiber API"},
		{name: "Config.Title", handler: New(Config{Title: "Public API"}), app: "Shop", want: "Public API"},
		{name: "Config.Title that is the default", handler: New(Config{Title: "Fiber API"}), app: "Shop", want: "Fiber API"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{AppName: tc.app})
			app.Get("/x", listUsers)
			app.Use(tc.handler)
			require.Equal(t, tc.want, requireMap(t, mountedSpec(t, app)["info"])["title"])
			page := apptest.Body(t, apptest.Expect(t, app, "/swagger", fiber.StatusOK))
			require.Contains(t, page, "<title>"+html.EscapeString(tc.want)+" - Swagger UI</title>")
		})
	}
	named := fiber.New(fiber.Config{AppName: "Shop"})
	data, err := Generate(named)
	require.NoError(t, err)
	require.Contains(t, string(data), `"title":"Shop"`)
}

// Test_OpenAPI_TagsFromPaths pins the tags of routes that no group tags: the first segment of the path that names
// something, once at least two operations share it.
func Test_OpenAPI_TagsFromPaths(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		register func(app *fiber.App)
		want     map[string][]any // by path of a GET operation, the tags; none for an untagged one
		name     string
		cfg      Config
	}{
		{name: "shared by two paths", register: func(app *fiber.App) {
			app.Get("/api/v1/users", listUsers)
			app.Get("/api/v1/users/:id", listUsers)
			app.Get("/login", listUsers)
			app.Get("/:tenant/orders", listUsers)
			app.Get("/orders/:id", listUsers)
			app.Get("/", listUsers)
		}, want: map[string][]any{
			"/api/v1/users": {"users"}, "/api/v1/users/{id}": {"users"}, "/login": nil, "/{tenant}/orders": {"orders"}, "/orders/{id}": {"orders"}, "/": nil,
		}},
		{name: "shared by two methods", register: func(app *fiber.App) { app.Get("/login", listUsers); app.Post("/login", listUsers) }, want: map[string][]any{"/login": {"login"}}},
		{name: "shared with a group or a declared tag", register: func(app *fiber.App) {
			app.Get("/users", listUsers)
			app.Group("/users").Get("/:id", listUsers)
			app.Get("/carts", listUsers)
			Doc(app.Get("/basket", listUsers)).Tags("carts")
		}, want: map[string][]any{"/users": {"users"}, "/users/{id}": {"users"}, "/carts": {"carts"}, "/basket": {"carts"}}},
		{name: "described in the config", cfg: Config{Tags: []Tag{{Name: "login", Description: "Sign in"}}}, register: func(app *fiber.App) { app.Get("/login", listUsers) }, want: map[string][]any{"/login": {"login"}}},
		{name: "not by a route that is hidden", register: func(app *fiber.App) {
			app.Get("/users", listUsers)
			Doc(app.Get("/users/:id", listUsers)).Hidden()
		}, want: map[string][]any{"/users": nil}},
		{name: "Defaults win", cfg: Config{Defaults: []Defaults{{PathPrefix: "/", Tags: []string{"all"}}}}, register: func(app *fiber.App) {
			app.Get("/users", listUsers)
			app.Get("/users/:id", listUsers)
		}, want: map[string][]any{"/users": {"all"}, "/users/{id}": {"all"}}},
		{name: "disabled", cfg: Config{DisableGroupTags: true}, register: func(app *fiber.App) {
			app.Get("/users", listUsers)
			app.Get("/users/:id", listUsers)
		}, want: map[string][]any{"/users": nil, "/users/{id}": nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			tc.register(app)
			spec := modelSpec(t, app, tc.cfg)
			got := map[string][]any{}
			for path := range tc.want {
				tags, ok := modelOperation(t, spec, path, "get")["tags"].([]any)
				if got[path] = nil; ok {
					got[path] = tags
				}
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// Test_OpenAPI_ProblemDetailsFromTheApp pins that errors are documented as problem details when the app answers them
// with ProblemErrorHandler, unless the config describes them.
func Test_OpenAPI_ProblemDetailsFromTheApp(t *testing.T) {
	t.Parallel()
	wrapped := func(c fiber.Ctx, err error) error { c.Set("X-Failed", "1"); return ProblemErrorHandler(c, err) }
	for _, tc := range []struct {
		handler fiber.ErrorHandler
		name    string
		want    string // the media type of a failed bind
		cfg     Config
	}{
		{name: "ProblemErrorHandler", handler: ProblemErrorHandler, want: MIMEApplicationProblemJSON},
		{name: "without default media types", handler: ProblemErrorHandler, cfg: Config{DisableDefaultMediaTypes: true}, want: MIMEApplicationProblemJSON},
		{name: "a handler that calls it cannot be seen", handler: wrapped, want: fiber.MIMETextPlainCharsetUTF8},
		{name: "the default handler", want: fiber.MIMETextPlainCharsetUTF8},
		{name: "a schema in the config", handler: ProblemErrorHandler, cfg: Config{ErrorSchema: learnOther{}}, want: fiber.MIMEApplicationJSON},
		{name: "a media type in the config", handler: ProblemErrorHandler, cfg: Config{ErrorProduces: fiber.MIMETextHTML}, want: fiber.MIMETextHTML},
		{name: "the default media type in the config", handler: ProblemErrorHandler, cfg: Config{ErrorProduces: fiber.MIMETextPlainCharsetUTF8}, want: fiber.MIMETextPlainCharsetUTF8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{ErrorHandler: tc.handler})
			Typed(app, fiber.MethodPost, "/x", func(fiber.Ctx, *learnUser) (*learnUser, error) { return &learnUser{}, nil })
			spec := modelSpec(t, app, tc.cfg)
			content := requireMap(t, rfResp(t, spec, "/x", "post", "400")["content"])
			require.Equal(t, []string{tc.want}, rfKeys(content))
			if tc.want == MIMEApplicationProblemJSON {
				require.Equal(t, componentRef("Problem"), requireMap(t, content[tc.want])["schema"])
			}
		})
	}
}

// Test_OpenAPI_ProblemDetailsAndRefusals pins that what a middleware answers itself, as text, is not documented as the
// problem details the app's error handler writes, unless the config says that every error is one.
func Test_OpenAPI_ProblemDetailsAndRefusals(t *testing.T) {
	t.Parallel()
	valid := func(fiber.Ctx, string) (bool, error) { return true, nil }
	hangs := make(chan struct{})
	t.Cleanup(func() { close(hangs) })
	late := func(fiber.Ctx) error { <-hangs; return nil }
	returns := func(err error) fiber.Handler { return func(fiber.Ctx) error { return err } }
	text, problem := fiber.MIMETextPlainCharsetUTF8, MIMEApplicationProblemJSON
	for _, tc := range []struct {
		handler fiber.Handler
		name    string
		want    string
		before  int // how many requests are let through before one is refused
		status  int
	}{
		{name: "keyauth", handler: chainKeyAuth(), status: fiber.StatusUnauthorized, want: text},
		{name: "keyauth, by the app", status: fiber.StatusUnauthorized, want: problem, handler: keyauth.New(keyauth.Config{
			Validator: valid, ErrorHandler: func(fiber.Ctx, error) error { return fiber.ErrUnauthorized },
		})},
		{name: "basicauth", handler: chainBasicAuth(), status: fiber.StatusUnauthorized, want: text},
		{name: "basicauth, by the app", handler: basicauth.New(basicauth.Config{Unauthorized: returns(fiber.ErrUnauthorized)}), status: fiber.StatusUnauthorized, want: problem},
		{name: "limiter", handler: limiter.New(limiter.Config{Max: 1}), before: 1, status: fiber.StatusTooManyRequests, want: text},
		{name: "limiter, by the app", handler: limiter.New(limiter.Config{Max: 1, LimitReached: returns(fiber.ErrTooManyRequests)}), before: 1, status: fiber.StatusTooManyRequests, want: problem},
		{name: "timeout", handler: timeout.New(late, timeout.Config{Timeout: time.Millisecond}), status: fiber.StatusServiceUnavailable, want: text},
		{name: "timeout, which sends the error of OnTimeout itself", status: fiber.StatusServiceUnavailable, want: text, handler: timeout.New(late, timeout.Config{
			Timeout: time.Millisecond, OnTimeout: returns(fiber.ErrServiceUnavailable),
		})},
		{name: "csrf, which leaves it to the app", handler: csrf.New(), status: fiber.StatusForbidden, want: problem},
		{name: "paginate, which leaves it to the app", handler: paginate.New(), status: fiber.StatusBadRequest, want: problem},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			newApp := func() *fiber.App {
				app := fiber.New(fiber.Config{ErrorHandler: ProblemErrorHandler})
				app.Post("/x", tc.handler, passThrough, func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
				return app
			}
			mediaTypes := func(cfg Config) []string {
				responses := chainResponses(t, modelOperation(t, modelSpec(t, newApp(), cfg), "/x", "post"))
				return rfKeys(requireMap(t, requireMap(t, responses[strconv.Itoa(tc.status)])["content"]))
			}
			require.Equal(t, []string{tc.want}, mediaTypes(Config{}))
			require.Equal(t, []string{problem}, mediaTypes(Config{ProblemDetails: true}), "the config says so")

			// What the document says is what is sent.
			app := newApp()
			for range tc.before {
				apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/x"), fiber.StatusOK)
			}
			resp := apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/x?cursor=@@"), tc.status)
			require.Equal(t, tc.want, resp.Header.Get(fiber.HeaderContentType))
		})
	}
	jwt := routeFacts{links: []chainLink{{kind: kindJWT}}}
	require.Equal(t, text, jwt.refusal(kindJWT), "contrib/jwt answers with text, and cannot say when it does not")
}
