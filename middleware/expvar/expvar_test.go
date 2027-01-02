package expvar

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// expvarTestApp returns an app that serves "escaped" at / behind the middleware.
func expvarTestApp() *fiber.App {
	app := fiber.New()
	app.Use(New())
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("escaped") })
	return app
}

func Test_Non_Expvar_Path(t *testing.T) {
	t.Parallel()
	apptest.ExpectBody(t, expvarTestApp(), "/", 200, "escaped")
}

// Test_Expvar_Vars covers the full index and the index narrowed by the r query.
func Test_Expvar_Vars(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		target  string
		memstat bool // whether memstat is part of the output
	}{
		{name: "index", target: "/debug/vars", memstat: true},
		{name: "filter", target: "/debug/vars?r=cmd", memstat: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp := apptest.Expect(t, expvarTestApp(), tc.target, 200)
			require.Equal(t, fiber.MIMEApplicationJSONCharsetUTF8, resp.Header.Get(fiber.HeaderContentType))

			b := apptest.BodyBytes(t, resp)
			require.True(t, bytes.Contains(b, []byte("cmdline")))
			require.Equal(t, tc.memstat, bytes.Contains(b, []byte("memstat")))
		})
	}
}

// Mounted with Use, the middleware gets requests with every method.
func Test_Expvar_Methods(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		method, target, allow string
		status                int
	}{
		{method: fiber.MethodGet, target: "/debug/vars", status: fiber.StatusOK},
		{method: fiber.MethodHead, target: "/debug/vars", status: fiber.StatusOK},
		{method: fiber.MethodGet, target: "/debug/vars?r=(", status: fiber.StatusBadRequest},
		{method: fiber.MethodPost, target: "/debug/vars", status: fiber.StatusMethodNotAllowed, allow: "GET, HEAD"},
		{method: fiber.MethodDelete, target: "/debug/vars/303", status: fiber.StatusMethodNotAllowed, allow: "GET, HEAD"},
	} {
		t.Run(tc.method+" "+tc.target, func(t *testing.T) {
			t.Parallel()
			resp := apptest.Expect(t, expvarTestApp(), apptest.Req(tc.method, tc.target), tc.status)
			require.Equal(t, tc.allow, resp.Header.Get(fiber.HeaderAllow))
			require.Equal(t, "no-store", resp.Header.Get(fiber.HeaderCacheControl))
		})
	}
}

// Fiber runs the middleware for a request the server refused, and sends the headers it sets with the refusal.
func Test_Expvar_RefusedRequest(t *testing.T) {
	t.Parallel()
	var headers string
	app := fiber.New(fiber.Config{BodyLimit: 1, ErrorHandler: func(c fiber.Ctx, err error) error {
		headers = fmt.Sprint(c.GetRespHeaders())
		return fiber.DefaultErrorHandler(c, err)
	}})
	app.Use(New())

	_, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/debug/vars", strings.NewReader("too large")))
	require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge)
	require.Equal(t, "map[Content-Type:[text/plain; charset=utf-8]]", headers)
}

func Test_Expvar_Other_Path(t *testing.T) {
	t.Parallel()
	apptest.Expect(t, expvarTestApp(), "/debug/vars/303", fiber.StatusSeeOther)
}

// Test_Expvar_Redirect_KeepsQuery keeps the r filter on the redirect to
// /debug/vars: /debug/vars/?r=cmd used to land on the unfiltered index.
func Test_Expvar_Redirect_KeepsQuery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ target, location string }{
		{"/debug/vars/?r=cmd", "/debug/vars?r=cmd"},
		{"/debug/vars/foo?r=mem&x=%2F", "/debug/vars?r=mem&x=%2F"},
		{`/debug/vars/?a=\|{}&b=100%`, "/debug/vars?a=%5C%7C%7B%7D&b=100%25"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			t.Parallel()
			resp := apptest.Expect(t, expvarTestApp(), tc.target, fiber.StatusSeeOther)
			require.Equal(t, tc.location, resp.Header.Get(fiber.HeaderLocation))
		})
	}
}

func Test_Expvar_Next(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Next: func(_ fiber.Ctx) bool { return true }}))
	apptest.Expect(t, app, "/debug/vars", 404)
}

// Test_Expvar_Sibling_Prefix_Path ensures a route that merely starts with the
// same characters as /debug/vars is not swallowed by the middleware.
func Test_Expvar_Sibling_Prefix_Path(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	app.Get("/debug/varsdump", func(c fiber.Ctx) error { return c.SendString("app route") })

	apptest.ExpectBody(t, app, "/debug/varsdump", fiber.StatusOK, "app route")
}
