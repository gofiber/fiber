package fiber

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3/internal/apptest"
)

// Test_ServeMux_AnswersAsNetHTTP registers the same routes on a ServeMux and on an app that routes with one, and
// expects the same route, path values, 404, 405 and redirect from both.
func Test_ServeMux_AnswersAsNetHTTP(t *testing.T) {
	t.Parallel()
	mux, app := http.NewServeMux(), New(Config{Router: RouterServeMux})
	for _, route := range []struct{ method, path string }{
		{MethodGet, "/{$}"},
		{MethodGet, "/users/{id}"},
		{MethodPost, "/users/{id}"},
		{MethodGet, "/users/new"},
		{MethodHead, "/users/new"},
		{MethodGet, "/files/{path...}"},
		{MethodGet, "/images/"},
		{"", "/any/{id}"},
		{MethodPut, "/any/special"},
		{MethodGet, "/orgs/{org}/repos/{id}"},
		{MethodGet, "/café/{id}"},
		{MethodGet, "/a%2Fb"},
		{MethodGet, "/v1/name:verb"},
		{MethodDelete, "/only/delete"},
	} {
		body := func(value func(name string) string) string {
			return fmt.Sprintf("%s %s %q %q %q", route.method, route.path, value("id"), value("org"), value("path"))
		}
		mux.HandleFunc(strings.TrimSpace(route.method+" "+route.path), func(w http.ResponseWriter, r *http.Request) {
			_, err := w.Write([]byte(body(r.PathValue)))
			assert.NoError(t, err)
		})
		handler := func(c Ctx) error {
			return c.SendString(body(func(name string) string {
				value, err := url.PathUnescape(c.Params(name))
				assert.NoError(t, err)
				return value
			}))
		}
		if route.method == "" {
			app.All(route.path, handler)
			continue
		}
		app.Add([]string{route.method}, route.path, handler)
	}
	for _, target := range []string{
		"/", "/users/7", "/users/new", "/users", "/users/", "/users/7/", "/Users/7", "/users/a%2Fb", "/users/a%20b",
		"//users/7", "/users//7?q=1", "/files", "/files/", "/files/a/b%2Fc", "/images", "/images?q=1", "/images/a/b",
		"/any/1", "/any/special", "/orgs/acme/repos/7", "/caf%C3%A9/7", "/caf%c3%a9/7", "/a%2Fb", "/a%2fb", "/a/b",
		"/v1/name:verb", "/v1/name%3Averb", "/only/delete", "/nope", "//nope",
	} {
		for _, method := range []string{MethodGet, MethodHead, MethodPost, MethodPut, MethodDelete, MethodOptions} {
			want := httptest.NewRecorder()
			mux.ServeHTTP(want, apptest.Req(method, target))
			got := apptest.Do(t, app, apptest.Req(method, target))
			require.Equal(t, want.Code, got.StatusCode, "%s %s", method, target)
			for _, name := range []string{HeaderAllow, HeaderLocation} {
				require.Equal(t, want.Header().Get(name), got.Header.Get(name), "%s of %s %s", name, method, target)
			}
			if want.Code == StatusOK && method != MethodHead {
				require.Equal(t, want.Body.String(), apptest.Body(t, got), "%s %s", method, target)
			}
		}
	}
}

// Test_ServeMux_Next pins which handlers run, and in what order: the Use handlers that cover the path around the one
// route ServeMux picked, and no other route.
func Test_ServeMux_Next(t *testing.T) {
	t.Parallel()
	for name, app := range map[string]*App{
		"default ctx": New(Config{Router: RouterServeMux}),
		"custom ctx":  newCustomApp(Config{Router: RouterServeMux}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var trace []string
			next := func(name string) Handler {
				return func(c Ctx) error {
					trace = append(trace, name)
					return c.Next()
				}
			}
			last := func(name string) Handler {
				return func(c Ctx) error {
					trace = append(trace, name, c.Params("org"), c.Params("id"))
					return nil
				}
			}
			app.Use(next("all"))
			app.Use("/admin/", next("admin"))
			app.Use("/orgs/{org}", func(c Ctx) error { return next("org " + c.Params("org"))(c) })
			app.Get("/users/{id}", next("auth"), last("user"))
			app.Get("/admin", last("home"))
			app.Get("/admin/{id}", last("admins"))
			app.Get("/orgs/{org}/{id}", last("repo"))
			app.Get("/over/{id}", last("general"))
			app.Get("/over/exact", next("exact"))
			app.Get("/images/", last("images"))
			app.Get("/fail", func(Ctx) error { return errors.New("failed") })
			app.Use(next("late"))
			for _, tc := range []struct {
				method, target, want string
				status               int
			}{
				{target: "/users/7", status: StatusOK, want: "all auth user 7"},
				{target: "/admin", status: StatusOK, want: "all admin home"},
				{target: "/admin/7", status: StatusOK, want: "all admin admins 7"},
				{target: "/administrator", status: StatusNotFound, want: "all late"},
				{target: "/orgs/a%20b/7", status: StatusOK, want: "all org a%20b repo a%20b 7"},
				{target: "/over/exact", status: StatusNotFound, want: "all exact late"},
				{target: "/images", status: StatusTemporaryRedirect, want: "all"},
				{target: "/fail", status: StatusInternalServerError, want: "all"},
				{target: "/nope", status: StatusNotFound, want: "all late"},
				{target: "/100%", status: StatusBadRequest, want: "all late"},
				{method: MethodPost, target: "/users/7", status: StatusMethodNotAllowed, want: "all late"},
			} {
				trace = nil
				req := httptest.NewRequest(MethodGet, "/", http.NoBody)
				req.Method, req.URL.Opaque = tc.method, tc.target // a stray percent sign is no URL to net/url
				apptest.Expect(t, app, req, tc.status)
				got := strings.ReplaceAll(strings.Join(trace, " "), "prefix_", "") // customCtx puts it before every param
				require.Equal(t, tc.want, strings.Join(strings.Fields(got), " "), tc.target)
			}
		})
	}
}

// Test_ServeMux_GuardsEverySpelling pins that a Use guard and ServeMux read a path alike: no spelling of a path reaches
// a route below the guard's prefix without the guard.
func Test_ServeMux_GuardsEverySpelling(t *testing.T) {
	t.Parallel()
	for _, unescape := range []bool{false, true} {
		for prefix, spellings := range map[string][]string{
			"/admin":      {"/admin", "/%61dmin", "/x/../admin", "/x/%2e%2e/admin", "/./admin"},
			"/café":       {"/caf%C3%A9", "/caf%c3%a9"},
			"/tag@2x":     {"/tag@2x", "/tag%402x"},
			"/orgs/{org}": {"/orgs/acme", "/orgs/a%20b", "/orgs/a%2Fb"},
		} {
			open, guarded := New(Config{Router: RouterServeMux, UnescapePath: unescape}), New(Config{Router: RouterServeMux, UnescapePath: unescape})
			guarded.Use(prefix, func(c Ctx) error { return c.SendStatus(StatusUnauthorized) })
			for _, app := range []*App{open, guarded} {
				app.Get(prefix+"/{rest...}", func(c Ctx) error { return c.SendString("secret") })
			}
			for _, spelling := range spellings {
				apptest.Expect(t, open, spelling+"/x", StatusOK)
				apptest.Expect(t, guarded, spelling+"/x", StatusUnauthorized)
			}
		}
	}
}

// Test_ServeMux_NetHTTPHandler pins that a net/http handler is given what it is given behind a ServeMux, for every
// spelling of a name, as ServeMux takes them for one.
func Test_ServeMux_NetHTTPHandler(t *testing.T) {
	t.Parallel()
	app := New(Config{Router: RouterServeMux})
	app.Get("/users/{id}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := fmt.Fprintf(w, "%s %s", r.PathValue("id"), r.Pattern)
		assert.NoError(t, err)
	}))
	for _, target := range []string{"/users/a@b.com", "/users/a%40b.com"} {
		apptest.ExpectBody(t, app, target, StatusOK, "a@b.com /users/{id}")
	}
}

// Test_ServeMux_Rerouting pins that the mux is asked again once a handler changed the path or the method, and that
// Endpoint names the route it picks then.
func Test_ServeMux_Rerouting(t *testing.T) {
	t.Parallel()
	app := New(Config{Router: RouterServeMux})
	app.Use(func(c Ctx) error {
		if id, isOld := strings.CutPrefix(c.Path(), "/old/"); isOld {
			c.Path("/new/" + id)
		}
		c.Method(c.Get("X-Method", c.Method()))
		if route := c.Endpoint(); route != nil {
			c.Set("X-Endpoint", route.Method+" "+route.Path)
		}
		return c.Next()
	})
	app.Use("/new/guarded", func(c Ctx) error { return c.SendStatus(StatusUnauthorized) })
	app.Get("/new/{id}", func(c Ctx) error { return c.SendString("new " + c.Params("id")) })
	app.Delete("/new/{id}", func(c Ctx) error { return c.SendString("deleted " + c.Params("id")) })
	app.Get("/again", func(c Ctx) error {
		c.Path("/new/again")
		return c.RestartRouting()
	})
	for _, tc := range []struct {
		method, target, override, endpoint, body string
		status                                   int
	}{
		{method: MethodGet, target: "/old/7", status: StatusOK, endpoint: "GET /new/{id}", body: "new 7"},
		{method: MethodHead, target: "/old/7", status: StatusOK, endpoint: "GET /new/{id}"},
		{method: MethodGet, target: "/old/guarded", status: StatusUnauthorized, endpoint: "GET /new/{id}", body: "Unauthorized"},
		{method: MethodPost, target: "/new/7", override: MethodDelete, status: StatusOK, endpoint: "DELETE /new/{id}", body: "deleted 7"},
		{method: MethodGet, target: "/again", status: StatusOK, endpoint: "GET /new/{id}", body: "new again"},
		{method: MethodGet, target: "/nope", status: StatusNotFound, body: "Not Found"},
	} {
		resp := apptest.ExpectBody(t, app, apptest.Req(tc.method, tc.target, apptest.WithHeaderIf("X-Method", tc.override)), tc.status, tc.body)
		require.Equal(t, tc.endpoint, resp.Header.Get("X-Endpoint"), "%s %s", tc.method, tc.target)
	}
}

func Test_ServeMux_SkipUnmatchedRoutes(t *testing.T) {
	t.Parallel()
	app := New(Config{Router: RouterServeMux, SkipUnmatchedRoutes: true})
	app.Use(func(c Ctx) error {
		c.Set("X-Ran", "yes")
		return c.Next()
	})
	app.Get("/images/", func(c Ctx) error { return c.SendString("images") })
	preflight := []apptest.Option{apptest.WithHeader(HeaderOrigin, "https://a.example"), apptest.WithHeader(HeaderAccessControlRequestMethod, MethodGet)}
	for _, tc := range []struct {
		req    *http.Request
		ran    string
		status int
	}{
		{req: apptest.Req(MethodGet, "/nope"), status: StatusNotFound},
		{req: apptest.Req(MethodPost, "/images/"), status: StatusMethodNotAllowed},
		{req: apptest.Req(MethodOptions, "/images/", preflight...), status: StatusMethodNotAllowed, ran: "yes"},
		{req: apptest.Req(MethodGet, "/images"), status: StatusTemporaryRedirect, ran: "yes"},
		{req: apptest.Req(MethodGet, "/images/a"), status: StatusOK, ran: "yes"},
	} {
		require.Equal(t, tc.ran, apptest.Expect(t, app, tc.req, tc.status).Header.Get("X-Ran"), "%s %s", tc.req.Method, tc.req.URL)
	}
}

// Test_ServeMux_RouteURL pins that the URL of a named route leads back to it with the same parameters.
func Test_ServeMux_RouteURL(t *testing.T) {
	t.Parallel()
	for _, unescape := range []bool{false, true} {
		app := New(Config{Router: RouterServeMux, UnescapePath: unescape})
		for name, path := range map[string]string{"file": "/café/{user}/{path...}", "home": "/a b:c+d/{$}"} {
			app.Get(path, func(c Ctx) error {
				return c.SendString(c.Route().Name + " " + c.Params("user") + " " + c.Params("path"))
			}).Name(name)
		}
		c := apptest.Ctx(t, app)
		for name, want := range map[string]string{"file": "/caf%C3%A9/a%20b/c/d%20e", "home": "/a%20b:c+d/"} {
			location, err := c.GetRouteURL(name, Map{"user": "a b", "path": "c/d e"})
			require.NoError(t, err)
			require.Equal(t, want, location)
			body := apptest.Body(t, apptest.Expect(t, app, location, StatusOK))
			plain, err := url.PathUnescape(body)
			require.NoError(t, err)
			require.Equal(t, map[string]string{"file": "file a b c/d e", "home": "home  "}[name], plain)
		}
	}
}

func Test_ServeMux_Refuses(t *testing.T) {
	t.Parallel()
	h := func(c Ctx) error { return c.Next() }
	for want, register := range map[string]func(app *App){
		`route "/users/:id" for http.ServeMux: ":id" is a pattern of Fiber's own router`: func(app *App) { app.Get("/users/:id", h) },
		`route "/admin/*" for http.ServeMux: "*" is a pattern of Fiber's own router`:     func(app *App) { app.Use("/admin/*", h) },
		`route "/files/{path...}" for http.ServeMux: a Use route covers every path`:      func(app *App) { app.Use("/files/{path...}", h) },
		`route "/api/v1/{id}/x/{id}" for http.ServeMux`:                                  func(app *App) { app.Group("/api").Group("/v1").Get("/{id}/x/{id}", h) },
	} {
		app := New(Config{Router: RouterServeMux})
		requirePanicContains(t, want, func() { register(app) })
	}

	// what only shows once every route is known
	for want, paths := range map[string][]string{
		`pattern "GET /a/b/{id}" conflicts with pattern "GET /a/{id}/b"`:       {"/a/{id}/b", "/a/b/{id}"},
		`pattern "GET /users/{id}" conflicts with pattern "GET /users/{name}"`: {"/users/{name}", "/users/{id}"},
		`GET /twice matches the same requests as GET /twice`:                   {"/twice", "/twice"},
	} {
		app := New(Config{Router: RouterServeMux})
		for _, path := range paths {
			app.Get(path, h)
		}
		for range 2 { // recovered, the app is not left locked, and does not start either
			requirePanicContains(t, want, func() { app.Handler() })
		}
	}
	requirePanicContains(t, "unknown Config.Router 9", func() { New(Config{Router: 9}) })
}

// requirePanicContains requires fn to panic with a message that holds want.
func requirePanicContains(t *testing.T, want string, fn func()) {
	t.Helper()
	defer func() { require.Contains(t, fmt.Sprint(recover()), want) }()
	fn()
}
