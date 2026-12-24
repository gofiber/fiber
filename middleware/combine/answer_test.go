package combine_test

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/combine"
)

const (
	basic  = `Basic realm="users"`
	bearer = `Bearer realm="api"`
)

// challenge returns a method that answers with status and a WWW-Authenticate line for each of challenges.
func challenge(status int, challenges ...string) fiber.Handler {
	return func(c fiber.Ctx) error {
		c.Response().Header.Del(fiber.HeaderWWWAuthenticate)
		for _, line := range challenges {
			c.Response().Header.Add(fiber.HeaderWWWAuthenticate, line)
		}
		return c.SendStatus(status)
	}
}

// A client that was refused learns every way to authenticate, in the order of the methods.
func Test_Any_SendsEveryChallenge(t *testing.T) {
	t.Parallel()
	proxy := func(c fiber.Ctx) error {
		c.Set(fiber.HeaderProxyAuthenticate, basic)
		return c.SendStatus(fiber.StatusProxyAuthRequired)
	}
	for _, tc := range []struct {
		group  fiber.Handler
		name   string
		www    []string
		proxy  []string
		status int
	}{
		{
			name: "both", status: fiber.StatusUnauthorized, www: []string{basic, bearer},
			group: combine.Any(challenge(fiber.StatusUnauthorized, basic), challenge(fiber.StatusUnauthorized, bearer)),
		},
		{
			name: "the same once", status: fiber.StatusForbidden, www: []string{basic, bearer},
			group: combine.Any(challenge(fiber.StatusUnauthorized, basic), challenge(fiber.StatusUnauthorized, bearer),
				challenge(fiber.StatusForbidden, basic)),
		},
		{
			name: "several of one method", status: fiber.StatusUnauthorized, www: []string{basic, bearer, "Negotiate"},
			group: combine.Any(challenge(fiber.StatusUnauthorized, basic, bearer), challenge(fiber.StatusUnauthorized, "Negotiate")),
		},
		{
			name: "none of the last", status: fiber.StatusForbidden, www: []string{basic},
			group: combine.Any(challenge(fiber.StatusUnauthorized, basic), challenge(fiber.StatusForbidden)),
		},
		{
			name: "an error is the last answer", status: fiber.StatusForbidden, www: []string{basic},
			group: combine.Any(challenge(fiber.StatusUnauthorized, basic), func(fiber.Ctx) error { return fiber.ErrForbidden }),
		},
		{
			name: "none", status: fiber.StatusForbidden,
			group: combine.Any(challenge(fiber.StatusUnauthorized), challenge(fiber.StatusForbidden)),
		},
		{
			name: "of a proxy", status: fiber.StatusUnauthorized, www: []string{bearer}, proxy: []string{basic},
			group: combine.Any(proxy, challenge(fiber.StatusUnauthorized, bearer)),
		},
		{
			name: "all-of in any-of", status: fiber.StatusForbidden, www: []string{basic, bearer},
			group: combine.Any(challenge(fiber.StatusUnauthorized, basic), combine.All(func(c fiber.Ctx) error {
				c.Set(fiber.HeaderWWWAuthenticate, bearer)
				return c.Next()
			}, func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusForbidden) })),
		},
		{
			name: "any-of in any-of", status: fiber.StatusUnauthorized, www: []string{basic, "Digest", bearer},
			group: combine.Any(
				combine.Any(challenge(fiber.StatusUnauthorized, basic), challenge(fiber.StatusUnauthorized, "Digest")),
				challenge(fiber.StatusUnauthorized, bearer),
			),
		},
		{
			name: "any-of in all-of", status: fiber.StatusUnauthorized, www: []string{basic, bearer},
			group: combine.All(pass, combine.Any(challenge(fiber.StatusUnauthorized, basic), challenge(fiber.StatusUnauthorized, bearer))),
		},
		{
			name: "not once a method let the request through", status: fiber.StatusOK,
			group: combine.Any(challenge(fiber.StatusUnauthorized, basic), challenge(fiber.StatusUnauthorized, bearer), pass),
		},
		{
			name: "stored in lower case", status: fiber.StatusUnauthorized, www: []string{basic, bearer},
			group: combine.Any(challenge(fiber.StatusUnauthorized, basic), func(c fiber.Ctx) error {
				c.Response().Header.DisableNormalizing()
				c.Set("www-authenticate", bearer)
				return c.SendStatus(fiber.StatusUnauthorized)
			}),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/", tc.group, func(c fiber.Ctx) error { return c.SendString(granted) })

			resp := apptest.Expect(t, app, "/", tc.status)
			require.Equal(t, tc.www, resp.Header.Values(fiber.HeaderWWWAuthenticate))
			require.Equal(t, tc.proxy, resp.Header.Values(fiber.HeaderProxyAuthenticate))
		})
	}
}

// streams returns a method that fails with a stream of length bytes. declared is the length it announces, -1 for none.
func streams(length, declared int) fiber.Handler {
	return func(c fiber.Ctx) error {
		c.Set(fiber.HeaderContentEncoding, "gzip")
		return c.Status(fiber.StatusBadGateway).SendStream(strings.NewReader(strings.Repeat("x", length)), declared)
	}
}

// An outage must not look like bad credentials: a 5xx is sent in place of the last method's refusal.
func Test_Any_SendsAFailure(t *testing.T) {
	t.Parallel()
	unavailable := func(c fiber.Ctx) error {
		c.Set(fiber.HeaderRetryAfter, "30")
		return c.Status(fiber.StatusServiceUnavailable).SendString("no key server")
	}
	refused := challenge(fiber.StatusUnauthorized, basic)
	const file = "../../.github/testdata/index.html"
	page, err := os.ReadFile(file)
	require.NoError(t, err)
	for _, tc := range []struct {
		group      fiber.Handler
		name       string
		body       string
		retryAfter string
		status     int
	}{
		{name: "written", group: combine.Any(unavailable, refused), status: fiber.StatusServiceUnavailable, body: "no key server", retryAfter: "30"},
		{
			name: "written as a file", status: fiber.StatusServiceUnavailable, body: string(page),
			group: combine.Any(func(c fiber.Ctx) error { return c.Status(fiber.StatusServiceUnavailable).SendFile(file) }, refused),
		},
		// A stream cannot be set aside while the next method runs, so it is left out unless it is known to be short.
		{name: "written as a short stream", group: combine.Any(streams(13, 13), refused), status: fiber.StatusBadGateway, body: strings.Repeat("x", 13)},
		{name: "written as a stream of any length", group: combine.Any(streams(13, -1), refused), status: fiber.StatusBadGateway},
		{name: "written as a long stream", group: combine.Any(streams(1<<20, 1<<20), refused), status: fiber.StatusBadGateway},
		{name: "written as a stream that breaks", group: combine.Any(streams(13, 100), refused), status: fiber.StatusBadGateway},
		{
			name: "written with the lowest status of a failure", status: fiber.StatusInternalServerError, body: "Internal Server Error",
			group: combine.Any(func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusInternalServerError) }, refused),
		},
		{
			name: "returned", status: fiber.StatusBadGateway, body: "Bad Gateway",
			group: combine.Any(func(fiber.Ctx) error { return fiber.ErrBadGateway }, refused),
		},
		{
			name: "returned within another error", status: fiber.StatusBadGateway, body: "keys: Bad Gateway",
			group: combine.Any(func(fiber.Ctx) error { return fmt.Errorf("keys: %w", fiber.ErrBadGateway) }, refused),
		},
		{
			name: "an error without a status", status: fiber.StatusInternalServerError, body: "no key server",
			group: combine.Any(func(fiber.Ctx) error { return errors.New("no key server") }, refused),
		},
		{
			name: "an error that is a nil pointer", status: fiber.StatusInternalServerError, body: "Internal Server Error",
			group: combine.Any(func(fiber.Ctx) error { return (*fiber.Error)(nil) }, refused),
		},
		{
			name: "of the last method that failed", status: fiber.StatusServiceUnavailable, body: "no key server", retryAfter: "30",
			group: combine.Any(func(fiber.Ctx) error { return fiber.ErrBadGateway }, unavailable, refused),
		},
		{
			name: "of the last method", status: fiber.StatusBadGateway, body: "Bad Gateway",
			group: combine.Any(unavailable, func(fiber.Ctx) error { return fiber.ErrBadGateway }),
		},
		{
			name: "of a nested group", status: fiber.StatusServiceUnavailable, body: "no key server", retryAfter: "30",
			group: combine.Any(combine.Any(unavailable, refused), refused),
		},
		{
			name: "not a refusal that is returned", status: fiber.StatusUnauthorized, body: "Unauthorized",
			group: combine.Any(func(fiber.Ctx) error { return fiber.ErrForbidden }, refused),
		},
		{name: "not once a method let the request through", group: combine.Any(unavailable, refused, pass), status: fiber.StatusOK, body: granted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/", tc.group, func(c fiber.Ctx) error { return c.SendString(granted) })

			resp := apptest.ExpectBody(t, app, "/", tc.status, tc.body)
			require.Equal(t, tc.retryAfter, resp.Header.Get(fiber.HeaderRetryAfter))
			if tc.body == "" {
				require.Empty(t, resp.Header.Get(fiber.HeaderContentEncoding), "it describes the content that was left out")
			}
			if tc.status == fiber.StatusOK {
				require.Empty(t, resp.Header.Values(fiber.HeaderWWWAuthenticate))
			} else if tc.name != "of the last method" {
				require.Equal(t, []string{basic}, resp.Header.Values(fiber.HeaderWWWAuthenticate), "another method may still let the client in")
			}
		})
	}
}

// If the last handler answers without calling c.Next(), the client gets its answer.
func Test_Any_LastHandlerOverridesTheAnswer(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", combine.Any(challenge(fiber.StatusForbidden, basic), func(c fiber.Ctx) error {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "no such page"})
	}), func(c fiber.Ctx) error { return c.SendString(granted) })

	resp := apptest.ExpectBody(t, app, "/", fiber.StatusNotFound, `{"error":"no such page"}`)
	require.Equal(t, []string{basic}, resp.Header.Values(fiber.HeaderWWWAuthenticate), "the client may still log in")
}

// Any does not ask the app's ErrorHandler whether an error is a refusal: only one with a *fiber.Error in it is.
func Test_Any_ErrorHandlerIsNotAsked(t *testing.T) {
	t.Parallel()
	errToken := errors.New("no token")
	for _, tc := range []struct {
		err        error
		name, body string
	}{
		{name: "own error", err: errToken, body: "mapped: no token"},
		{name: "with a refusal in it", err: fmt.Errorf("%w: %w", fiber.ErrUnauthorized, errToken), body: "last"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
				return c.Status(fiber.StatusUnauthorized).SendString("mapped: " + err.Error())
			}})
			app.Get("/", combine.Any(func(fiber.Ctx) error { return tc.err }, refuse("last")))

			apptest.ExpectBody(t, app, "/", fiber.StatusUnauthorized, tc.body)
		})
	}
}
