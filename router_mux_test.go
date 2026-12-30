package fiber

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/apptest"
)

// Test_ServeMux_AnswersAsNetHTTP registers the same routes on a ServeMux and on an app that routes with one, and
// expects the same route, path values, 404, 405 and redirect from both. ServeMux knows CONNECT by another name here: it
// does not clean the path of a CONNECT request, and the app does, as for any other method.
func Test_ServeMux_AnswersAsNetHTTP(t *testing.T) {
	t.Parallel()
	const connect = "CONNECT0"
	rename := strings.NewReplacer(MethodConnect, connect)
	mux, app := http.NewServeMux(), New(Config{Router: RouterServeMux})
	for _, route := range []struct{ method, path string }{
		{MethodGet, "/{$}"},
		{MethodGet, "/users/{id}"},
		{MethodPost, "/users/{id}"},
		{MethodDelete, "/users/{id}"},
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
		{MethodGet, "/x/a/{id}"}, // it and the next one match "/x/a/b" alike, which ServeMux takes for two methods only
		{MethodPost, "/x/{org}/b"},
		{MethodConnect, "/tree/"},
		{MethodGet, "/s/{$}"},
		{MethodPost, "/s/{x}"},
		{"", "/s/{path...}"},
	} {
		body := func(value func(name string) string) string {
			return fmt.Sprintf("%s %s %q %q %q", route.method, route.path, value("id"), value("org"), value("path"))
		}
		mux.HandleFunc(strings.TrimSpace(rename.Replace(route.method)+" "+route.path), func(w http.ResponseWriter, r *http.Request) {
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
		"/v1/name:verb", "/v1/name%3Averb", "/only/delete", "/nope", "//nope", "/x/a/b", "/x/a/c", "/x/c/b", "/x/c/c", "/tree", "/tree/", "/tree/a",
		"/%2F", "/users/%2F", "/users/%2f", "/images/%2F", "/orgs/%2F/repos/7", // ServeMux reads "/users/%2F" as "/users/"
		"/s/%2F", "/s/%2f", "/s/%2F/secret", "/s/", "/s//x",
	} {
		for _, method := range []string{MethodGet, MethodHead, MethodPost, MethodPut, MethodDelete, MethodOptions, MethodConnect} {
			want := httptest.NewRecorder()
			mux.ServeHTTP(want, apptest.Req(rename.Replace(method), target))
			got := apptest.Do(t, app, apptest.Req(method, target))
			require.Equal(t, want.Code, got.StatusCode, "%s %s", method, target)
			for _, name := range []string{HeaderAllow, HeaderLocation} {
				header := strings.ReplaceAll(want.Header().Get(name), connect, MethodConnect)
				require.Equal(t, header, got.Header.Get(name), "%s of %s %s", name, method, target)
			}
			if want.Code == StatusOK && method != MethodHead && method != MethodConnect { // neither has a body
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
			mounted := New(Config{Router: RouterServeMux})
			mounted.Use(next("twice"))
			app.Use("/users", mounted)
			app.Use("/users", mounted)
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
				{target: "/users/7", status: StatusOK, want: "all twice twice auth user 7"},
				{method: MethodHead, target: "/users/7", status: StatusOK, want: "all twice twice auth user 7"},
				{target: "/admin", status: StatusOK, want: "all admin home"},
				{target: "/admin/7", status: StatusOK, want: "all admin admins 7"},
				{target: "/administrator", status: StatusNotFound, want: "all late"},
				{target: "/orgs/a%20b/7", status: StatusOK, want: "all org a%20b repo a%20b 7"},
				{target: "/over/exact", status: StatusNotFound, want: "all exact late"},
				{target: "/images", status: StatusTemporaryRedirect, want: "all"},
				{target: "/fail", status: StatusInternalServerError, want: "all"},
				{target: "/nope", status: StatusNotFound, want: "all late"},
				{target: "/100%", status: StatusBadRequest, want: "all late"},
				{method: MethodPost, target: "/users/7", status: StatusMethodNotAllowed, want: "all twice twice late"},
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

	// A segment that is empty or just an escaped slash is no {x} to ServeMux, but there is a route or a handler behind the
	// guard for it all the same. ServeMux would even take the path of a CONNECT request with the empty one in it.
	app := New(Config{Router: RouterServeMux})
	secret := func(c Ctx) error { return c.SendString("secret") }
	for _, prefix := range []string{"/a/{x}", "/b/{x}", "/c/d"} {
		app.Use(prefix, func(c Ctx) error { return c.SendStatus(StatusUnauthorized) })
	}
	app.All("/a/{rest...}", secret)
	app.Use("/b", secret)
	app.All("/c/{rest...}", secret)
	for _, method := range []string{MethodGet, MethodPost, MethodConnect} {
		for _, target := range []string{
			"/a/b/secret", "/a/%2F/secret", "/a/%2f", "/a//secret", "/a//", "/b/x", "/b/%2F/x", "/b//x", "/c/d/secret",
		} {
			apptest.Expect(t, app, apptest.Req(method, target), StatusUnauthorized)
		}
		resp := apptest.Expect(t, app, apptest.Req(method, "/c//d/secret"), StatusTemporaryRedirect)
		require.Equal(t, "/c/d/secret", resp.Header.Get(HeaderLocation), method)
	}

	// Next to a sign that a path cannot hold as it is, net/url reads an escaped slash as a separator, which Use does not.
	app = New(Config{Router: RouterServeMux})
	app.Use("/a/b", func(c Ctx) error { return c.SendStatus(StatusUnauthorized) })
	app.Get("/a/b/{id}", func(c Ctx) error { return c.SendString("secret") })
	app.Get("/a%2Fb/{id}", func(c Ctx) error { return c.SendString(c.Params("id")) })
	req := apptest.Req(MethodGet, "/")
	req.URL.Opaque = "/a%2Fb/é%20|" // sent as it is
	apptest.ExpectBody(t, app, req, StatusOK, "é%20|")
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
	app.Get("/late/{id}", func(c Ctx) error { return c.Next() })
	app.Use("/late", func(c Ctx) error {
		// the request is past the route of the first, and another route ran before the second
		c.Path(map[string]string{"/late": "/new/7", "/late/7": "/after"}[c.Path()])
		assert.Nil(t, c.Endpoint())
		return c.Next()
	})
	app.Get("/after", func(c Ctx) error { return c.SendString("never run") })
	for _, tc := range []struct {
		method, target, override, endpoint, body string
		status                                   int
	}{
		{method: MethodGet, target: "/old/7", status: StatusOK, endpoint: "GET /new/{id}", body: "new 7"},
		{method: MethodHead, target: "/old/7", status: StatusOK, endpoint: "GET /new/{id}"},
		{method: MethodGet, target: "/old/guarded", status: StatusUnauthorized, endpoint: "GET /new/{id}", body: "Unauthorized"},
		{method: MethodPost, target: "/new/7", override: MethodDelete, status: StatusOK, endpoint: "DELETE /new/{id}", body: "deleted 7"},
		{method: MethodGet, target: "/again", status: StatusOK, endpoint: "GET /new/{id}", body: "new again"},
		{method: MethodGet, target: "/late", status: StatusNotFound, body: "Not Found"},
		{method: MethodGet, target: "/late/7", status: StatusNotFound, endpoint: "GET /late/{id}", body: "Not Found"},
		{method: MethodGet, target: "/nope", status: StatusNotFound, body: "Not Found"},
	} {
		resp := apptest.ExpectBody(t, app, apptest.Req(tc.method, tc.target, apptest.WithHeaderIf("X-Method", tc.override)), tc.status, tc.body)
		require.Equal(t, tc.endpoint, resp.Header.Get("X-Endpoint"), "%s %s", tc.method, tc.target)
	}
}

// Test_ServeMux_EndpointOnlyLooks pins that a request goes on where it was after a handler asked for the endpoint it
// would have with another method, which has other Use routes.
func Test_ServeMux_EndpointOnlyLooks(t *testing.T) {
	t.Parallel()
	puts, app, runs := New(Config{Router: RouterServeMux, RequestMethods: []string{MethodPut}}), New(Config{Router: RouterServeMux}), 0
	puts.Use(func(c Ctx) error { return c.Next() })
	app.Use(puts)
	app.Use(func(c Ctx) error {
		runs++
		if runs > 1 {
			return c.SendStatus(StatusLoopDetected)
		}
		c.Method(MethodPut)
		assert.Equal(t, "/x/{put}", c.Endpoint().Path)
		c.Method(MethodPost)
		assert.Equal(t, "/x/{post}", c.Endpoint().Path)
		return c.Next()
	})
	app.Put("/x/{put}", func(c Ctx) error { return c.SendString("put") })
	app.Post("/x/{post}", func(c Ctx) error { return c.SendString("post") })
	apptest.ExpectBody(t, app, apptest.Req(MethodPost, "/x/7"), StatusOK, "post")
}

// Test_ServeMux_RedirectKeepsParams pins that a middleware reads its own parameters after a redirect, which no route
// of the request takes them over for.
func Test_ServeMux_RedirectKeepsParams(t *testing.T) {
	t.Parallel()
	app := New(Config{Router: RouterServeMux})
	app.Use("/orgs/{org}", func(c Ctx) error {
		err := c.Next()
		c.Set("X-Org", c.Params("org"))
		return err
	})
	app.Use("/{a}/{b}/other", func(c Ctx) error { return c.Next() })
	app.Get("/orgs/{org}/", func(c Ctx) error { return c.SendString("org") })
	require.Equal(t, "acme", apptest.Expect(t, app, "/orgs/acme", StatusTemporaryRedirect).Header.Get("X-Org"))
}

// Test_ServeMux_RequestChanges pins that what a handler changes about the request counts for what comes behind it: the host
// for the route, as with Fiber's own router, and the query for a redirect.
func Test_ServeMux_RequestChanges(t *testing.T) {
	t.Parallel()
	for name, router := range map[string]RouterEngine{"fiber": RouterFiber, "servemux": RouterServeMux} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := New(Config{Router: router})
			app.Use(func(c Ctx) error {
				if host := c.Get("X-Host"); host != "" {
					c.Request().SetHost(host)
				}
				return c.Next()
			})
			for _, host := range []string{"a.example", "b.example", "longer.example"} {
				app.Domain(host).Get("/x", func(c Ctx) error { return c.SendString(host) })
			}
			for _, from := range []string{"a.example", "b.example", "longer.example", "z.example"} {
				for _, to := range []string{"a.example", "b.example", "longer.example"} {
					apptest.ExpectBody(t, app, apptest.Req(MethodGet, "/x", apptest.WithHost(from), apptest.WithHeader("X-Host", to)), StatusOK, to)
				}
				apptest.Expect(t, app, apptest.Req(MethodGet, "/x", apptest.WithHost(from), apptest.WithHeader("X-Host", "z.example")), StatusNotFound)
			}
		})
	}
	for change, want := range map[string]string{
		"":     "/images/?old=1&b=a%20b&c", // as the client spelled it
		"args": "/images/?b=a+b&c",
		"text": "/images/?new=2",
	} {
		app := New(Config{Router: RouterServeMux})
		app.Use(func(c Ctx) error {
			switch uri := c.Request().URI(); change {
			case "args":
				uri.QueryArgs().Del("old")
			case "text":
				uri.SetQueryString("new=2")
			default:
				require.Equal(t, "1", c.Query("old"))
			}
			return c.Next()
		})
		app.Get("/images/", func(c Ctx) error { return c.SendString("images") })
		resp := apptest.Expect(t, app, "/images?old=1&b=a%20b&c", StatusTemporaryRedirect)
		require.Equal(t, want, resp.Header.Get(HeaderLocation), change)
	}
}

func Test_ServeMux_SkipUnmatchedRoutes(t *testing.T) {
	t.Parallel()
	app := New(Config{Router: RouterServeMux, SkipUnmatchedRoutes: true, RequestMethods: []string{MethodGet, MethodPost, MethodOptions}})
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
		{req: apptest.Req(MethodGet, "//nope"), status: StatusTemporaryRedirect},
		{req: apptest.Req(MethodPost, "/images/"), status: StatusMethodNotAllowed},
		{req: apptest.Req(MethodOptions, "/images/", preflight...), status: StatusMethodNotAllowed, ran: "yes"},
		{req: apptest.Req(MethodGet, "/images"), status: StatusTemporaryRedirect, ran: "yes"},
		{req: apptest.Req(MethodGet, "/images/a"), status: StatusOK, ran: "yes"},
	} {
		resp := apptest.Expect(t, app, tc.req, tc.status)
		require.Equal(t, tc.ran, resp.Header.Get("X-Ran"), "%s %s", tc.req.Method, tc.req.URL)
		if tc.status == StatusMethodNotAllowed {
			require.Equal(t, MethodGet, resp.Header.Get(HeaderAllow)) // the app does not serve the HEAD that ServeMux adds
		}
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

	for _, unescape := range []bool{false, true} { // the app a route is mounted on reads its paths
		around, sub := New(Config{Router: RouterServeMux, UnescapePath: unescape}), New(Config{Router: RouterServeMux, UnescapePath: !unescape})
		sub.Get("/{id}", func(c Ctx) error { return c.SendString(c.Params("id")) }).Name("mounted")
		around.Use("/sub", sub)
		around.Handler()
		location, err := around.GetRoute("mounted").URL(Map{"id": "a/b"})
		if unescape {
			require.ErrorIs(t, err, ErrRouteNotRepresentable)
			continue
		}
		require.NoError(t, err)
		apptest.ExpectBody(t, around, location, StatusOK, "a%2Fb")
	}
}

func Test_ServeMux_Refuses(t *testing.T) {
	t.Parallel()
	h := func(c Ctx) error { return c.Next() }
	for want, register := range map[string]func(app *App){
		`route "/users/:id" for http.ServeMux: ":id" is a pattern of Fiber's own router`: func(app *App) { app.Get("/users/:id", h) },
		`route "/admin/*" for http.ServeMux: "*" is a pattern of Fiber's own router`:     func(app *App) { app.Use("/admin/*", h) },
		`route "/files/{path...}" for http.ServeMux: a Use route covers every path`:      func(app *App) { app.Use("/files/{path...}", h) },
		"add: invalid http method " + methodsOfAll[0]:                                    func(app *App) { app.Add([]string{methodsOfAll[0]}, "/x", h) }, // the text alone is not All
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

	both := New(Config{Router: RouterServeMux})
	both.Add([]string{MethodGet, MethodHead}, "/x/{id}", h).Get("/x/new", h)
	require.NotPanics(t, func() { both.Handler() }) // GET serves HEAD: "HEAD /x/{id}" would conflict with "GET /x/new"

	twice, sub := New(Config{Router: RouterServeMux}), New(Config{Router: RouterServeMux, RequestMethods: []string{MethodGet, MethodPost}})
	sub.All("/x", h)
	twice.Use("/sub", sub)
	twice.Use("/sub", sub)
	twice.Add([]string{MethodGet, MethodPost}, "/sub/x", h) // answers in place of both
	requirePanicContains(t, "GET /sub/x matches the same requests as GET /sub/x", func() { twice.Handler() })

	connect := New(Config{Router: RouterServeMux}) // which the mux knows by another name
	connect.Connect("/x", h).Connect("/x", h)
	requirePanicContains(t, "CONNECT /x matches the same requests as CONNECT /x", func() { connect.Handler() })

	requirePanicContains(t, "unknown Config.Router 9", func() { New(Config{Router: 9}) })
}

// requirePanicContains requires fn to panic with a message that holds want.
func requirePanicContains(t *testing.T, want string, fn func()) {
	t.Helper()
	defer func() { require.Contains(t, fmt.Sprint(recover()), want) }()
	fn()
}

// Test_ServeMux_All pins that a route that names its method answers before one of All on the same path, as ServeMux has
// it, also if its app serves no other method, or fewer than the app it is mounted on.
func Test_ServeMux_All(t *testing.T) {
	t.Parallel()
	for _, methods := range [][]string{{MethodGet, MethodHead}, {MethodPost}} {
		app, around := New(Config{Router: RouterServeMux, RequestMethods: methods}), New(Config{Router: RouterServeMux})
		around.Use("/app", app)
		routers := map[string]Router{"": app, "/group": app.Group("/group"), "/host": app.Domain("example.com").Group("/host")}
		for _, router := range routers {
			router.All("/x", func(c Ctx) error { return c.SendString("all") })
			router.Add(methods[:1], "/x", func(c Ctx) error { return c.SendString("named") }) // also with the very list of the app
		}
		for prefix := range routers {
			apptest.ExpectBody(t, app, apptest.Req(methods[0], prefix+"/x"), StatusOK, "named")
			apptest.ExpectBody(t, around, apptest.Req(methods[0], "/app"+prefix+"/x"), StatusOK, "named")
		}
	}

	// All of a mounted app that serves one method, beside a route of the app around it
	other := func(c Ctx) error { return c.SendStatus(StatusAccepted) }
	for name, tc := range map[string]struct {
		register    func(around *App)
		method, all string
		status      int
	}{
		"escaped":      {method: MethodPost, all: "/%78", register: func(app *App) { app.Post("/app/x", other) }, status: StatusAccepted},
		"wildcard":     {method: MethodPost, all: "/{a}", register: func(app *App) { app.Post("/app/{b}", other) }, status: StatusAccepted},
		"GET for HEAD": {method: MethodHead, all: "/x", register: func(app *App) { app.Get("/app/x", other) }, status: StatusAccepted},
		"other host":   {method: MethodPost, all: "/x", register: func(app *App) { app.Domain("a.test").Post("/app/x", other) }, status: StatusOK},
		"All":          {method: MethodPost, all: "/x", register: func(app *App) { app.All("/app/x", other) }, status: StatusOK},
	} {
		app, around := New(Config{Router: RouterServeMux, RequestMethods: []string{tc.method}}), New(Config{Router: RouterServeMux})
		app.All(tc.all, func(c Ctx) error { return c.SendStatus(StatusOK) })
		around.Use("/app", app)
		tc.register(around)
		require.Equal(t, tc.status, apptest.Do(t, around, apptest.Req(tc.method, "/app/x")).StatusCode, name)
	}
}

func Test_ServeMux_Mounts(t *testing.T) {
	t.Parallel()
	newShop := func() *App {
		shop := New(Config{Router: RouterServeMux, RequestMethods: []string{MethodGet, MethodPost}})
		shop.Use(func(c Ctx) error {
			if c.Get("X-Key") == "" {
				return c.SendStatus(StatusUnauthorized)
			}
			return c.Next()
		})
		shop.Get("/items/{id}", func(c Ctx) error { return c.SendString(c.Params("id") + " of " + c.Params("shop")) })
		return shop
	}
	app := New(Config{Router: RouterServeMux})
	app.Use("/shops/{shop}", newShop())
	shop := newShop()
	app.Domain("shop.example.com").Use("/café/{shop}", shop)
	app.Domain("store.example.com").Use("/café/{shop}", shop)
	app.Group("/café/{shop}").Get("/items/{id}", func(c Ctx) error { return c.SendString("group " + c.Params("shop")) })
	app.Get("/shops/new", func(c Ctx) error { return c.SendString("new") })

	key, host := apptest.WithHeader("X-Key", "1"), apptest.WithHost("shop.example.com")
	for _, tc := range []struct {
		req    *http.Request
		body   string
		status int
	}{
		{req: apptest.Req(MethodGet, "/shops/acme/items/7", key), status: StatusOK, body: "7 of acme"},
		{req: apptest.Req(MethodGet, "/shops/acme/items/7"), status: StatusUnauthorized, body: "Unauthorized"},
		{req: apptest.Req(MethodHead, "/shops/acme/items/7"), status: StatusUnauthorized}, // the guard is on GET and POST alone
		{req: apptest.Req(MethodGet, "/shops/new", key), status: StatusOK, body: "new"},
		{req: apptest.Req(MethodGet, "/shops/new"), status: StatusUnauthorized, body: "Unauthorized"}, // covered by /shops/{shop}
		{req: apptest.Req(MethodGet, "/caf%C3%A9/acme/items/7", key, host), status: StatusOK, body: "7 of acme"},
		{req: apptest.Req(MethodGet, "/caf%C3%A9/acme/items/7", key, apptest.WithHost("store.example.com")), status: StatusOK, body: "7 of acme"},
		{req: apptest.Req(MethodHead, "/caf%C3%A9/acme/items/7", host), status: StatusUnauthorized},
		{req: apptest.Req(MethodGet, "/caf%C3%A9/acme/items/7"), status: StatusOK, body: "group acme"},
	} {
		apptest.ExpectBody(t, app, tc.req, tc.status, tc.body)
	}

	handler, running := app.Handler(), &fasthttp.RequestCtx{}
	app.Use("/late/{shop}", newShop())
	app.RebuildTree()
	running.Request.SetRequestURI("/late/acme/items/7")
	handler(running)
	require.Equal(t, StatusNotFound, running.Response.StatusCode()) // its routes are added when the app starts again
	apptest.ExpectBody(t, app, apptest.Req(MethodGet, "/late/acme/items/7", key), StatusOK, "7 of acme")
	apptest.Expect(t, app, "/late/acme/items/7", StatusUnauthorized)
}

// Test_ServeMux_MountSettings pins that the ErrorHandler of a mounted app answers for a literal mount path and for a
// Domain mount, and no app for the routes of another one, as with Fiber's own router.
func Test_ServeMux_MountSettings(t *testing.T) {
	t.Parallel()
	newApp := func(name string) *App {
		app := New(Config{Router: RouterServeMux, ErrorHandler: func(c Ctx, _ error) error { return c.SendString(name) }})
		app.Get("/fail", func(Ctx) error { return errors.New("failed") })
		return app
	}
	app := newApp("root")
	app.Use("/café", newApp("literal"))
	app.Use("/{tenant}", newApp("wildcard"))
	app.Domain("example.com").Use("/shops/{shop}", newApp("domain"))
	for target, want := range map[string]string{
		"/fail": "root", "/caf%C3%A9/fail": "literal", "/caf%C3%A9/nope": "literal", "/acme/fail": "root",
		"/shops/acme/fail": "domain", "/shops/acme/nope": "domain",
	} {
		apptest.ExpectBody(t, app, target, StatusOK, want)
	}
}

// Test_ServeMux_HeadRunsGuards pins that a HEAD request runs the guards of HEAD and those of GET, also when an app
// that serves only one of the two brings them along, in front of the routes behind that app's mount and of no other.
func Test_ServeMux_HeadRunsGuards(t *testing.T) {
	t.Parallel()
	ok, deny := func(c Ctx) error { return c.SendString("ok") }, func(c Ctx) error { return c.SendStatus(StatusUnauthorized) }
	for _, method := range []string{MethodHead, MethodGet} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			guard, sub := New(Config{Router: RouterServeMux, RequestMethods: []string{method}}), New(Config{Router: RouterServeMux})
			guard.Use("/open", deny) // older than the route in front of its mount
			sub.Get("/open", ok)
			sub.Use("/old", func(c Ctx) error {
				c.Path(strings.Replace(c.Path(), "/old", "/get", 1))
				return c.Next()
			})
			sub.Use(guard)
			sub.Get("/get", ok)
			sub.All("/all", ok)
			sub.Head("/head", ok)
			guard.Use(deny) // younger than the routes behind its mount
			app := New(Config{Router: RouterServeMux})
			app.Use("/sub", sub)
			app.Domain("example.com").Use("/domain", sub)
			for _, prefix := range []string{"/sub", "/domain"} {
				apptest.Expect(t, app, apptest.Req(MethodHead, prefix+"/open"), StatusOK)
				for _, path := range []string{"/get", "/all", "/head", "/old"} {
					apptest.Expect(t, app, apptest.Req(MethodHead, prefix+path), StatusUnauthorized)
				}
			}
			apptest.Expect(t, app, "/sub/get", map[string]int{MethodHead: StatusOK, MethodGet: StatusUnauthorized}[method])
		})
	}
}

// Test_ServeMux_MethodOverrideKeepsGuards pins that a request goes on behind the Use routes that ran when a handler
// changes its method and the Use routes of the new method are others, and that this ends if it goes back and forth.
func Test_ServeMux_MethodOverrideKeepsGuards(t *testing.T) {
	t.Parallel()
	posts := New(Config{Router: RouterServeMux, RequestMethods: []string{MethodPost}})
	posts.Use(func(c Ctx) error { return c.Next() })
	app := New(Config{Router: RouterServeMux})
	app.Use(posts)
	app.Use(func(c Ctx) error {
		c.Set("X-Override", MethodDelete)
		c.Method(MethodDelete)
		return c.Next()
	})
	app.Use("/x", func(c Ctx) error { // on "/", it would merge into the one before
		if c.Get("X-Key") == "" {
			return c.SendStatus(StatusUnauthorized)
		}
		c.Method(MethodPut)
		return c.Next()
	})
	app.Delete("/x", func(c Ctx) error { return c.SendString("deleted") })
	for range 10 { // contexts are pooled: what lies behind one request does not lie behind the next
		apptest.Expect(t, app, apptest.Req(MethodPost, "/x", apptest.WithHeader("X-Key", "1")), StatusMethodNotAllowed)
		resp := apptest.Expect(t, app, apptest.Req(MethodPost, "/x"), StatusUnauthorized)
		require.Equal(t, MethodDelete, resp.Header.Get("X-Override"))
	}

	noDelete := New(Config{Router: RouterServeMux})
	noDelete.Use(func(c Ctx) error {
		if c.Method() == MethodDelete {
			return c.SendStatus(StatusForbidden)
		}
		return c.Next()
	})
	twice := New(Config{Router: RouterServeMux})
	twice.Use(noDelete)
	twice.Use("/x", func(c Ctx) error {
		c.Method(MethodDelete)
		return c.Next()
	})
	twice.Use(noDelete) // the same guard once more, for the method the request has now
	twice.Delete("/x", func(c Ctx) error { return c.SendString("deleted") })
	apptest.Expect(t, twice, apptest.Req(MethodPost, "/x"), StatusForbidden)

	flip, flips := New(Config{Router: RouterServeMux}), 0
	for _, method := range []string{MethodPost, MethodPut} { // each method has a Use route of its own to go back for
		own := New(Config{Router: RouterServeMux, RequestMethods: []string{method}})
		own.Use(func(c Ctx) error { return c.Next() })
		flip.Use(own)
	}
	flip.Use(func(c Ctx) error {
		flips++
		c.Method(map[string]string{MethodPost: MethodPut, MethodPut: MethodPost}[c.Method()])
		return c.Next()
	})
	apptest.Expect(t, flip, apptest.Req(MethodPut, "/x"), StatusNotFound)
	require.Equal(t, 2, flips)

	guard := New(Config{Router: RouterServeMux, RequestMethods: []string{MethodPost}})
	guard.Use("/private", func(c Ctx) error { return c.SendStatus(StatusUnauthorized) })
	restart := New(Config{Router: RouterServeMux})
	restart.Use(guard)
	restart.Use(func(c Ctx) error {
		c.Method(map[string]string{MethodPost: MethodPut, MethodPut: MethodPost}[c.Method()])
		return c.Next()
	})
	restart.Put("/public", func(c Ctx) error {
		c.Path("/private")
		return c.RestartRouting() // nothing lies behind the request then, the guard it passed on the way here included
	})
	restart.Post("/private", func(c Ctx) error { return c.SendString("secret") })
	apptest.Expect(t, restart, apptest.Req(MethodPost, "/public"), StatusUnauthorized)
}

// Test_ServeMux_RebuiltOnTheWay pins that a request goes on with the new routes once a handler rebuilt the app, as with
// Fiber's own router, and that no guard is missed because one in front of it is gone.
func Test_ServeMux_RebuiltOnTheWay(t *testing.T) {
	t.Parallel()
	answer := func(c Ctx) error { return c.SendString("answer") }
	for name, tc := range map[string]struct {
		change func(app *App)
		goOn   func(c Ctx) error
		target string
		status int
	}{
		"added":               {target: "/new", status: StatusOK, goOn: Ctx.Next, change: func(app *App) { app.Get("/new", answer) }},
		"added and restarted": {target: "/new", status: StatusOK, goOn: Ctx.RestartRouting, change: func(app *App) { app.Get("/new", answer) }},
		"no redirect left":    {target: "/dir", status: StatusOK, goOn: Ctx.Next, change: func(app *App) { app.Get("/dir", answer) }},
		"removed":             {target: "/old", status: StatusNotFound, goOn: Ctx.Next, change: func(app *App) { app.RemoveRoute("/old", MethodGet) }},
		"guard moved":         {target: "/guarded", status: StatusUnauthorized, goOn: Ctx.Next, change: func(app *App) { app.RemoveRouteByName("first") }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, isRebuilt := New(Config{Router: RouterServeMux}), false
			app.Use(func(c Ctx) error {
				if isRebuilt {
					return c.Next()
				}
				isRebuilt = true
				tc.change(app)
				app.RebuildTree()
				return tc.goOn(c)
			}).Name("first")
			app.Use("/guarded", func(c Ctx) error { return c.SendStatus(StatusUnauthorized) })
			app.Get("/old", answer).Get("/dir/", answer).Get("/guarded", answer)
			app.Use(func(c Ctx) error { return c.Next() })
			apptest.Expect(t, app, tc.target, tc.status)
		})
	}
}

// Test_ServeMux_RefusedRequest pins that only the Use routes run for a request the server refuses, as for one with a
// body past the limit, and that the mux adds nothing to its answer.
func Test_ServeMux_RefusedRequest(t *testing.T) {
	t.Parallel()
	app := New(Config{Router: RouterServeMux})
	app.Use(func(c Ctx) error {
		c.Set("X-Use", "ran")
		return c.Next()
	})
	app.Post("/images/", func(c Ctx) error {
		c.Set("X-Route", "ran")
		return nil
	})
	app.Handler()
	for _, target := range []string{"/images/", "/images", "/nope"} {
		for _, method := range []string{MethodPost, MethodPut} {
			fctx := routerBenchCtx(method, target)
			app.serverErrorHandler(fctx, fasthttp.ErrBodyTooLarge)
			require.Equal(t, StatusRequestEntityTooLarge, fctx.Response.StatusCode())
			require.Equal(t, "ran", string(fctx.Response.Header.Peek("X-Use")))
			for _, name := range []string{"X-Route", HeaderAllow, HeaderLocation} {
				require.Empty(t, fctx.Response.Header.Peek(name), "%s of %s %s", name, method, target)
			}
		}
	}
}

func Test_ServeMux_Domain(t *testing.T) {
	t.Parallel()
	app := New(Config{Router: RouterServeMux})
	app.Domain(":tenant.example.com").Use(func(c Ctx) error {
		c.Set("X-Tenant", DomainParam(c, "tenant"))
		return c.Next()
	})
	app.Get("/users/{id}", func(c Ctx) error { return c.SendString("any " + c.Params("id")) })
	app.Domain("api.example.com").Get("/users/{id}", func(c Ctx) error { return c.SendString("api " + c.Params("id")) })
	sub := New(Config{Router: RouterServeMux})
	sub.Domain("api.example.com").Get("/users/{id}", func(Ctx) error { return nil })
	app.Domain("www.example.com").Use(sub) // no host is both, so ServeMux is not given a second route for the first
	for host, want := range map[string]string{"api.example.com": "api 7", "API.Example.com:8080": "api 7", "www.example.com": "any 7"} {
		resp := apptest.ExpectBody(t, app, apptest.Req(MethodGet, "/users/7", apptest.WithHost(host)), StatusOK, want)
		require.NotEmpty(t, resp.Header.Get("X-Tenant"))
	}

	wildcard := New(Config{Router: RouterServeMux})
	wildcard.Domain(":tenant.example.com").Get("/x", func(c Ctx) error { return c.SendString("x") })
	requirePanicContains(t, `route "/x" of the domain ":tenant.example.com": http.ServeMux has no wildcard hosts`, func() { wildcard.Handler() })
}

func Test_ServeMux_MountsShareTheRouter(t *testing.T) {
	t.Parallel()
	mux, own := Config{Router: RouterServeMux}, Config{}
	for name, mount := range map[string]func(app, sub *App){
		"app":    func(app, sub *App) { app.Use("/sub", sub) },
		"group":  func(app, sub *App) { app.Group("/api").Use(sub) },
		"domain": func(app, sub *App) { app.Domain("example.com").Use(sub) },
	} {
		require.NotPanics(t, func() { mount(New(mux), New(mux)) }, name)
		for _, cfgs := range [][2]Config{{mux, own}, {own, mux}} {
			requirePanicContains(t, "use different routers", func() { mount(New(cfgs[0]), New(cfgs[1])) })
		}
	}
}

func Test_ServeMux_RoutePatternMatch(t *testing.T) {
	t.Parallel()
	cfg := New(Config{Router: RouterServeMux}).Config()
	for pattern, paths := range map[string][2]string{ // one it matches and one it does not
		"/users/{id}":      {"/users/7", "/users/7/x"},
		"/files/{path...}": {"/files/a/b", "/files"},
		"/images/":         {"/images/a", "/images"},
		"/café/{$}":        {"/caf%C3%A9/", "/caf%C3%A9/x"},
		"/x":               {"/y/../x", "/X"},
		"/y/{rest...}":     {"/y/a%2F%2Fb", "/y//a"}, // redirected
		"/z/{id}":          {"/z/100%25", "/z/100%"}, // refused
	} {
		require.True(t, RoutePatternMatch(paths[0], pattern, cfg), "%s %s", pattern, paths[0])
		require.False(t, RoutePatternMatch(paths[1], pattern, cfg), "%s %s", pattern, paths[1])
	}
}

// Test_ServeMux_MethodNotAllowed pins what decides between a 404 and a 405 besides the path: the host, the decoding of
// UnescapePath, and any number of methods.
func Test_ServeMux_MethodNotAllowed(t *testing.T) {
	t.Parallel()
	methods := append([]string{"CONNECT-"}, DefaultMethods...) // a name the mux could know CONNECT by
	for i := range 64 {
		methods = append(methods, fmt.Sprintf("X%d", i))
	}
	app := New(Config{Router: RouterServeMux, UnescapePath: true, RequestMethods: methods})
	ok := func(c Ctx) error { return c.SendString("ok") }
	app.Domain("api.example.com").Post("/host", ok)
	app.Post("/a%2541", ok)
	app.Add([]string{"X63"}, "/many", ok)
	app.Connect("/connect", ok)
	app.Connect("/both", ok).Add([]string{"CONNECT-"}, "/both", ok)
	for _, tc := range []struct{ method, target, host, allow string }{
		{method: MethodGet, target: "/host", host: "example.com"},
		{method: MethodGet, target: "/host", host: "api.example.com", allow: MethodPost},
		{method: MethodGet, target: "/a%2541", host: "example.com", allow: MethodPost},
		{method: MethodGet, target: "/many", host: "example.com", allow: "X63"},
		{method: "CONNECT-", target: "/connect", host: "example.com", allow: MethodConnect},
		{method: MethodGet, target: "/both", host: "example.com", allow: "CONNECT, CONNECT-"},
	} {
		status := StatusMethodNotAllowed
		if tc.allow == "" {
			status = StatusNotFound
		}
		resp := apptest.Expect(t, app, apptest.Req(tc.method, tc.target, apptest.WithHost(tc.host)), status)
		require.Equal(t, tc.allow, resp.Header.Get(HeaderAllow), "%s of %s", tc.target, tc.host)
	}

	for _, path := range []string{"/", "/{path...}"} { // a route for all the rest leaves neither a 404 nor a 405
		app = New(Config{Router: RouterServeMux})
		app.Post("/users", ok)
		app.All(path, ok)
		apptest.Expect(t, app, "/users", StatusOK)
	}
}

// GODEBUG=httpmuxgo121=1 brings back the ServeMux that reads no patterns, and every route would answer 404. net/http reads
// the setting when the process starts, so the test runs in one of its own.
func Test_ServeMux_NeedsPatterns(t *testing.T) {
	t.Parallel()
	const old = "GODEBUG=httpmuxgo121=1"
	if "GODEBUG="+os.Getenv("GODEBUG") != old {
		exe, err := os.Executable()
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), old)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return
	}
	require.PanicsWithValue(t, "fiber: RouterServeMux needs the patterns of ServeMux, which "+old+" turns off", func() {
		New(Config{Router: RouterServeMux})
	})
	require.NotPanics(t, func() { New() })
}

// To answer a 404 takes fewer allocations than a ServeMux needs to find out that it is one. Sequential, because
// testing.AllocsPerRun panics in a parallel test.
func Test_ServeMux_NotFoundAllocations(t *testing.T) {
	app, mux := New(Config{Router: RouterServeMux}), http.NewServeMux()
	for _, method := range []string{MethodGet, MethodPost} {
		app.Add([]string{method}, "/users/{id}", func(Ctx) error { return nil })
		mux.Handle(method+" /users/{id}", http.NotFoundHandler())
	}
	handler, c := routerBenchHandler(app, MethodGet, "/nothing/here")
	req := apptest.Req(MethodGet, "/nothing/here")
	require.Less(t, testing.AllocsPerRun(100, func() { handler(c) }), testing.AllocsPerRun(100, func() { mux.Handler(req) }))
	require.Equal(t, StatusNotFound, c.Response.StatusCode())
}

func Benchmark_ServeMux(b *testing.B) {
	app := New(Config{Router: RouterServeMux})
	app.Use(func(c Ctx) error { return c.Next() })
	for _, method := range []string{MethodGet, MethodPut, MethodDelete} {
		app.Add([]string{method}, "/users/{id}", func(Ctx) error { return nil })
	}
	for _, bb := range []struct{ name, method, path string }{
		{"Found", MethodGet, "/users/42"},
		{"NotFound", MethodGet, "/nothing/here"},
		{"MethodNotAllowed", MethodPost, "/users/42"},
	} {
		b.Run(bb.name, func(b *testing.B) {
			handler, c := routerBenchHandler(app, bb.method, bb.path)
			b.ReportAllocs()
			for b.Loop() {
				handler(c)
			}
		})
	}
}
