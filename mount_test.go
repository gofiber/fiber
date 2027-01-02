// ⚡️ Fiber is an Express inspired web framework written in Go with ☕️
// 🤖 GitHub Repository: https://github.com/gofiber/fiber
// 📌 API Documentation: https://docs.gofiber.io

package fiber

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/requestwatch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// Test_App_Mount_ExpansionLockOrder checks that a parent expanding the mounts of a sub-app takes the sub-app's
// lock before its Once, in the order the sub-app's own startup does. Taken inside the Once, a parent and a
// sub-app starting together deadlock: the parent holds the Once and waits for the lock, the sub-app holds the
// lock and waits for the Once.
func Test_App_Mount_ExpansionLockOrder(t *testing.T) {
	t.Parallel()
	leaf := New()
	leaf.Get("/x", testEmptyHandler)
	sub := New()
	sub.Use("/leaf", leaf)
	parent := New()
	parent.Use("/sub", sub)

	// The sub-app's own startup holds its lock throughout, mount expansion included.
	sub.mutex.Lock()
	released := false
	defer func() {
		if !released {
			sub.mutex.Unlock()
		}
	}()
	sub.collectSubApps()

	expanded := make(chan struct{})
	go func() {
		defer close(expanded)
		parent.mutex.Lock()
		defer parent.mutex.Unlock()
		parent.mountStartupProcess()
	}()
	// Let the parent reach the sub-app, where taking the lock inside the Once would leave it holding the Once.
	time.Sleep(50 * time.Millisecond)

	apptest.Bounded(t, boundedTimeout, "a sub-app expanding its mounts while its parent expands them", sub.mountStartupProcess)
	released = true
	sub.mutex.Unlock()
	apptest.Recv(t, expanded, boundedTimeout, "the parent finishing its expansion")

	apptest.Expect(t, parent, "/sub/leaf/x", StatusOK)
}

func Test_App_Mount_PreservesSubAppRegexHandler(t *testing.T) {
	t.Parallel()
	parent := New(Config{
		CaseSensitive: true,
		RegexHandler: func(pattern string) *matchOnlyRegexCompiler {
			return &matchOnlyRegexCompiler{re: regexp.MustCompile("(?i)" + pattern)}
		},
	})

	sub := New(Config{CaseSensitive: true, RegexHandler: regexp.MustCompile})
	sub.Get("/resource/:id<regex(ALLOW)>", func(c Ctx) error { return c.SendStatus(StatusOK) })

	parent.Use("/mounted", sub)
	apptest.Expect(t, sub, "/resource/ALLOW", StatusOK)
	apptest.Expect(t, parent, "/mounted/resource/ALLOW", StatusOK)
	apptest.Expect(t, sub, "/resource/allow", StatusNotFound)
	apptest.Expect(t, parent, "/mounted/resource/allow", StatusNotFound)
}

func Test_App_Mount(t *testing.T) {
	t.Parallel()
	micro := New()
	micro.Get("/doe", func(c Ctx) error { return c.SendStatus(StatusOK) })

	app := New()
	app.Use("/john", micro)
	apptest.Expect(t, app, "/john/doe", 200)
	require.Equal(t, uint32(2), app.handlersCount)
}

func Test_App_Mount_RootPath_Nested(t *testing.T) {
	t.Parallel()
	app := New()
	dynamic := New()
	apiserver := New()

	apiroutes := apiserver.Group("/v1")
	apiroutes.Get("/home", func(c Ctx) error { return c.SendString("home") })

	dynamic.Use("/api", apiserver)
	app.Use("/", dynamic)

	apptest.Expect(t, app, "/api/v1/home", 200)
	require.Equal(t, uint32(2), app.handlersCount)
}

func Test_App_Mount_Nested(t *testing.T) {
	t.Parallel()
	app := New()
	one := New()
	two := New()
	three := New()

	two.Use("/three", three)
	app.Use("/one", one)
	one.Use("/two", two)
	one.Get("/doe", func(c Ctx) error { return c.SendStatus(StatusOK) })
	two.Get("/nested", func(c Ctx) error { return c.SendStatus(StatusOK) })
	three.Get("/test", func(c Ctx) error { return c.SendStatus(StatusOK) })
	for _, path := range []string{"/one/doe", "/one/two/nested", "/one/two/three/test"} {
		apptest.Expect(t, app, path, 200)
	}
	require.Equal(t, uint32(6), app.handlersCount)
}

func Test_App_Mount_Express_Behavior(t *testing.T) {
	t.Parallel()
	createTestHandler := func(body string) func(c Ctx) error { return func(c Ctx) error { return c.SendString(body) } }

	app := New()
	subApp := New()
	subApp.Get("/hello", createTestHandler("subapp hello!"))
	subApp.Get("/world", createTestHandler("subapp world!")) // <- wins

	app.Get("/hello", createTestHandler("app hello!")) // <- wins
	app.Use("/", subApp)                               // <- subApp registration
	app.Get("/world", createTestHandler("app world!"))

	app.Get("/bar", createTestHandler("app bar!"))
	subApp.Get("/bar", createTestHandler("subapp bar!")) // <- wins

	subApp.Get("/foo", createTestHandler("subapp foo!")) // <- wins
	app.Get("/foo", createTestHandler("app foo!"))

	// 404 Handler
	app.Use(func(c Ctx) error { return c.SendStatus(StatusNotFound) })
	apptest.ExpectBody(t, app, "/world", StatusOK, "subapp world!")
	apptest.ExpectBody(t, app, "/hello", StatusOK, "app hello!")
	apptest.ExpectBody(t, app, "/bar", StatusOK, "subapp bar!")
	apptest.ExpectBody(t, app, "/foo", StatusOK, "subapp foo!")
	apptest.ExpectBody(t, app, "/unknown", StatusNotFound, ErrNotFound.Message)

	require.Equal(t, uint32(17), app.handlersCount)
}

func Test_App_Mount_RoutePositions(t *testing.T) {
	t.Parallel()
	app := New()
	subApp1 := New()
	subApp2 := New()
	app.Use(func(c Ctx) error {
		c.Locals("world", "world")
		return c.Next()
	})
	app.Use("/subApp1", subApp1)
	app.Use(func(c Ctx) error { return c.Next() })
	app.Get("/bar", func(c Ctx) error { return c.SendString("ok") })
	app.Use(func(c Ctx) error {
		// is overwritten when the positioning is not correct
		c.Locals("world", "hello")
		return c.Next()
	})
	methods := subApp2.Group("/subApp2")
	methods.Get("/world", func(c Ctx) error {
		v, ok := c.Locals("world").(string)
		if !ok {
			panic("unexpected data type")
		}
		return c.SendString(v)
	})
	app.Use("", subApp2)

	apptest.ExpectBody(t, app, "/subApp2/world", StatusOK, "hello")

	routeStackGET := app.Stack()[0]
	require.Len(t, routeStackGET, 5)
	for i, want := range []struct {
		path string
		use  bool
	}{{"/", true}, {"/", true}, {"/bar", false}, {"/", true}, {"/subapp2/world", false}} {
		require.Equal(t, want.use, routeStackGET[i].use, "route %d", i)
		require.Equal(t, want.path, routeStackGET[i].path, "route %d", i)
	}
}

func Test_App_MountPath(t *testing.T) {
	t.Parallel()
	app := New()
	one := New()
	two := New()
	three := New()

	two.Use("/three", three)
	one.Use("/two", two)
	app.Use("/one", one)

	require.Equal(t, "/one", one.MountPath())
	require.Equal(t, "/one/two", two.MountPath())
	require.Equal(t, "/one/two/three", three.MountPath())
	require.Empty(t, app.MountPath())
}

func Test_App_Mount_ErrorHandler(t *testing.T) {
	t.Parallel()
	const (
		routeErr = "0: GET error"
		body     = "1: custom error"
	)

	tests := []struct {
		name   string
		group  string // the mounted app is mounted on this group of the parent when set
		prefix string // where the mounted app is mounted
		route  string // the route of the mounted app, which always fails
		target string // the request that reaches the failing route
		// handledByParent tells which app has the custom error handler: the one mounting or the mounted one.
		handledByParent bool
	}{
		{name: "group mount", group: "/v1", prefix: "/john", route: "/doe", target: "/v1/john/doe"},
		{name: "group mount at the root level", group: "/v1", prefix: "/", route: "/john/doe", target: "/v1/john/doe"},
		{name: "the mounting app's handler is used", prefix: "/api", route: "/", target: "/api", handledByParent: true},
		{name: "the mounted app's handler is used", prefix: "/api", route: "/", target: "/api"},
		{name: "the mounted app's handler is used at the root level", prefix: "/", route: "/api", target: "/api"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			errorHandler := func(c Ctx, err error) error {
				require.Equal(t, routeErr, err.Error())
				return c.Status(StatusInternalServerError).SendString(body)
			}

			app := New()
			micro := New()
			if tc.handledByParent {
				app = New(Config{ErrorHandler: errorHandler})
			} else {
				micro = New(Config{ErrorHandler: errorHandler})
			}
			micro.Get(tc.route, func(_ Ctx) error { return errors.New(routeErr) })

			var router Router = app
			if tc.group != "" {
				router = app.Group(tc.group)
			}
			router.Use(tc.prefix, micro)

			apptest.ExpectBody(t, app, tc.target, StatusInternalServerError, body)
		})
	}
}

func Test_App_Group_Mount(t *testing.T) {
	t.Parallel()
	micro := New()
	micro.Get("/doe", func(c Ctx) error { return c.SendStatus(StatusOK) })

	app := New()
	v1 := app.Group("/v1")
	v1.Use("/john", micro)

	apptest.Expect(t, app, "/v1/john/doe", 200)
	require.Equal(t, uint32(2), app.handlersCount)
}

func Test_App_UseMountedErrorHandlerForBestPrefixMatch(t *testing.T) {
	t.Parallel()
	app := New()

	tripleSubFiber := domainTestFailingApp(200, "hi, i'm a custom sub fiber error 2", "/")

	subfiber := domainTestFailingApp(200, "hi, i'm a custom sub fiber error", "/")
	subfiber.Use("/third", tripleSubFiber)

	fiber := domainTestFailingApp(200, "hi, i'm a custom error", "/")
	fiber.Use("/sub", subfiber)

	app.Use("/api", fiber)
	app.Use(`/\l\o\n\g`, domainTestFailingApp(200, "of the longer path", "/"))
	app.Use("/long/x", domainTestFailingApp(200, "of the deeper path", "/"))
	app.Use("/long/x/y/z", New())

	apptest.ExpectBody(t, app, "/api/sub", 200, "hi, i'm a custom sub fiber error")
	apptest.ExpectBody(t, app, "/api/sub/third", 200, "hi, i'm a custom sub fiber error 2")
	apptest.ExpectBody(t, app, "/long/x", 200, "of the deeper path")
	apptest.ExpectBody(t, app, "/long/x/y/z", 200, "of the deeper path")
}

func Test_Mount_Route_Names(t *testing.T) {
	t.Parallel()
	subApp1 := New()
	subApp1.Get("/users", func(c Ctx) error {
		url, err := c.GetRouteURL("add-user", Map{})
		require.NoError(t, err)
		require.Equal(t, "/app1/users", url, "handler: app1.add-user") // the prefix is /app1 because of the mount
		// if subApp1 is not mounted, expected url just /users
		return nil
	}).Name("get-users")
	subApp1.Post("/users", func(c Ctx) error {
		route := c.App().GetRoute("get-users")
		require.Equal(t, MethodGet, route.Method, "handler: app1.get-users method")
		require.Equal(t, "/app1/users", route.Path, "handler: app1.get-users path")
		return nil
	}).Name("add-user")

	subApp2 := New()
	app2Grp := subApp2.Group("/users").Name("users.")
	app2Grp.Get("", emptyHandler).Name("get")
	app2Grp.Post("", emptyHandler).Name("add")

	rootApp := New()
	_ = rootApp.Use("/app1", subApp1)
	_ = rootApp.Use("/app2", subApp2)

	rootApp.startupProcess()

	for _, tc := range []struct {
		app    *App
		name   string
		method string
		path   string
	}{
		// take route directly from sub-app
		{app: subApp1, name: "get-users", method: MethodGet, path: "/users"},
		{app: subApp1, name: "add-user", method: MethodPost, path: "/users"},
		// take route directly from sub-app with group
		{app: subApp2, name: "users.get", method: MethodGet, path: "/users"},
		{app: subApp2, name: "users.add", method: MethodPost, path: "/users"},
		// take route from root app (using names of sub-apps)
		{app: rootApp, name: "add-user", method: MethodPost, path: "/app1/users"},
		{app: rootApp, name: "users.add", method: MethodPost, path: "/app2/users"},
	} {
		route := tc.app.GetRoute(tc.name)
		require.Equal(t, tc.method, route.Method, tc.name)
		require.Equal(t, tc.path, route.Path, tc.name)
	}

	// GetRouteURL inside handler
	apptest.Expect(t, rootApp, "/app1/users", StatusOK)

	// ctx.App().GetRoute() inside handler
	apptest.Expect(t, rootApp, apptest.Req(MethodPost, "/app1/users"), StatusOK)
}

func Test_Ctx_Render_Mount(t *testing.T) {
	t.Parallel()
	sub := New(Config{Views: domainTestEngine(t, "")})
	sub.Get("/:name", func(c Ctx) error { return c.Render("hello_world.tmpl", Map{"Name": c.Params("name")}) })

	app := New()
	app.Use("/hello", sub)

	apptest.ExpectBody(t, app, "/hello/a", StatusOK, "<h1>Hello a!</h1>")
}

func Test_Ctx_Render_Mount_ParentOrSubHasViews(t *testing.T) {
	t.Parallel()
	sub := New(Config{Views: domainTestEngine(t, "testdata3")})
	sub2 := New(Config{Views: domainTestEngine(t, "testdata2")})
	app := New(Config{Views: domainTestEngine(t, "")})
	app.Get("/test", func(c Ctx) error { return c.Render("index.tmpl", Map{"Title": "Hello, World!"}) })
	sub.Get("/world/:name", func(c Ctx) error { return c.Render("hello_world.tmpl", Map{"Name": c.Params("name")}) })
	sub2.Get("/moment", func(c Ctx) error { return c.Render("bruh.tmpl", Map{}) })
	sub.Use("/bruh", sub2)
	app.Use("/hello", sub)

	apptest.ExpectBody(t, app, "/hello/world/a", StatusOK, "<h1>Hello a!</h1>")
	apptest.ExpectBody(t, app, "/test", StatusOK, "<h1>Hello, World!</h1>")
	apptest.ExpectBody(t, app, "/hello/bruh/moment", StatusOK, "<h1>I'm Bruh</h1>")
}

func Test_Ctx_Render_MountGroup(t *testing.T) {
	t.Parallel()
	micro := New(Config{Views: domainTestEngine(t, "")})
	micro.Get("/doe", func(c Ctx) error { return c.Render("hello_world.tmpl", Map{"Name": "doe"}) })

	app := New()
	v1 := app.Group("/v1")
	v1.Use("/john", micro)

	apptest.ExpectBody(t, app, "/v1/john/doe", 200, "<h1>Hello doe!</h1>")
}

// Test_App_Mount_FewerRequestMethods verifies that a sub-app serving only some
// of the parent's request methods can be mounted, directly and through another
// mount: the parent must read the sub-app's routes by method, not by its own
// stack index.
func Test_App_Mount_FewerRequestMethods(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, path string
		nested     bool // micro is reached through another mount
	}{
		{name: "direct", path: "/john/doe"},
		{name: "nested", path: "/john/v1/doe", nested: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			micro := New(Config{RequestMethods: []string{MethodGet}})
			micro.Get("/doe", func(c Ctx) error { return c.SendString("doe") })
			mounted := micro
			if tc.nested {
				mounted = New()
				mounted.Use("/v1", micro)
			}
			app := New()
			app.Use("/john", mounted)
			apptest.ExpectBody(t, app, tc.path, StatusOK, "doe")
		})
	}
}

// Test_App_Mount_ReorderedRequestMethods verifies that a sub-app which lists
// the same request methods in a different order keeps serving each route under
// the method it was registered with.
func Test_App_Mount_ReorderedRequestMethods(t *testing.T) {
	t.Parallel()
	// Swap GET and POST, so the two apps' stack indexes disagree.
	methods := append([]string{}, DefaultMethods...)
	for i, method := range methods {
		switch method {
		case MethodGet:
			methods[i] = MethodPost
		case MethodPost:
			methods[i] = MethodGet
		}
	}

	micro := New(Config{RequestMethods: methods})
	micro.Get("/doe", func(c Ctx) error { return c.SendString("get doe") })
	micro.Post("/doe", func(c Ctx) error { return c.SendString("post doe") })

	app := New()
	app.Use("/john", micro)

	apptest.ExpectBody(t, app, "/john/doe", StatusOK, "get doe")

	apptest.ExpectBody(t, app, apptest.Req(MethodPost, "/john/doe"), StatusOK, "post doe")
}

// onlyFooConstraint and onlyBarConstraint are custom constraints used to check
// that a mounted app's constraints survive the mount's route expansion.
type onlyFooConstraint struct{}

func (*onlyFooConstraint) Name() string { return "onlyfoo" }

func (*onlyFooConstraint) Execute(param string, _ ...string) bool { return param == "foo" }

type onlyBarConstraint struct{}

func (*onlyBarConstraint) Name() string { return "onlybar" }

func (*onlyBarConstraint) Execute(param string, _ ...string) bool { return param == "bar" }

// mountSameNameConstraint is named "same" whatever value it accepts, as two
// apps mounted side by side are free to give one name different meanings.
type mountSameNameConstraint struct{ allowed string }

func (*mountSameNameConstraint) Name() string { return "same" }

func (c *mountSameNameConstraint) Execute(param string, _ ...string) bool { return param == c.allowed }

// Test_App_Mount_SiblingConstraintNames verifies that a constraint binds only
// the routes of the app that registered it: two apps mounted side by side can
// name one differently, and the app above them must not hold either to the
// other's.
func Test_App_Mount_SiblingConstraintNames(t *testing.T) {
	t.Parallel()
	// A fresh tree per case: mounting one app on two parents would have the
	// first expand it before the second cloned it.
	build := func() *App {
		handler := func(c Ctx) error { return c.SendString("ok") }

		foo := New()
		foo.RegisterCustomConstraint(&mountSameNameConstraint{allowed: "foo"})
		foo.Get("/:value<same>", handler)

		bar := New()
		bar.RegisterCustomConstraint(&mountSameNameConstraint{allowed: "bar"})
		bar.Get("/:value<same>", handler)

		subApp := New()
		subApp.Use("/foo", foo)
		subApp.Use("/bar", bar)

		return subApp
	}

	plain := New()
	plain.Use("/sub", build())

	domain := New()
	domain.Domain("api.example.com").Use("/sub", build())

	want := map[string]int{
		"/sub/foo/foo": StatusOK,
		"/sub/foo/bar": StatusNotFound,
		"/sub/bar/bar": StatusOK,
		"/sub/bar/foo": StatusNotFound,
	}

	for path, status := range want {
		resp := apptest.Do(t, plain, path)
		require.Equal(t, status, resp.StatusCode, "plain "+path)

		resp = apptest.Do(t, domain, apptest.Req(MethodGet, path, apptest.WithHost("api.example.com")))
		require.Equal(t, status, resp.StatusCode, "domain "+path)
	}
}

// mountAnyConstraint accepts every value under the name of another constraint.
type mountAnyConstraint struct{ name string }

func (c *mountAnyConstraint) Name() string { return c.name }

func (*mountAnyConstraint) Execute(string, ...string) bool { return true }

// Test_App_Mount_PrefixConstraintOfMountingApp verifies that a constraint in a
// mount prefix stays the one of the app that wrote the prefix, as for middleware
// on it, when the mounted app gives the same name to a constraint of its own or
// overrides a built-in one.
func Test_App_Mount_PrefixConstraintOfMountingApp(t *testing.T) {
	t.Parallel()
	const host = "api.example.com"
	guard := func(c Ctx) error { return c.SendStatus(StatusUnauthorized) }
	handler := func(c Ctx) error { return c.SendString(c.Params("own")) }

	for _, tc := range []struct{ constraint, covered, outside string }{
		{constraint: "same", covered: "foo", outside: "FOO"},
		{constraint: ConstraintInt, covered: "12", outside: "twelve"},
	} {
		prefix := "/t/:name<" + tc.constraint + ">"
		newApp := func() *App {
			app := New()
			app.RegisterCustomConstraint(&mountSameNameConstraint{allowed: "foo"})
			return app
		}
		newMicro := func() *App {
			micro := New()
			micro.RegisterCustomConstraint(&mountAnyConstraint{name: tc.constraint})
			micro.Get("/doe/:own<"+tc.constraint+">", handler)
			return micro
		}
		mounts := map[string]func(app *App, guard Handler){
			"plain":  func(app *App, guard Handler) { app.Use(prefix, guard); app.Use(prefix, newMicro()) },
			"group":  func(app *App, guard Handler) { app.Group(prefix, guard).Use("/", newMicro()) },
			"domain": func(app *App, guard Handler) { app.Use(prefix, guard); app.Domain(host).Use(prefix, newMicro()) },
			"nested": func(app *App, guard Handler) {
				mid := New()
				mid.Use("/", newMicro())
				app.Use(prefix, guard)
				app.Use(prefix, mid)
			},
			"nested prefix": func(app *App, guard Handler) {
				mid := newApp()
				mid.Use(prefix, guard)
				mid.Use(prefix, newMicro())
				app.Use("/", mid)
			},
			"nested in domain": func(app *App, guard Handler) {
				mid := newApp()
				mid.Use(prefix, guard)
				mid.Use(prefix, newMicro())
				app.Domain(host).Use("/", mid)
			},
		}
		for name, mount := range mounts {
			t.Run(tc.constraint+" "+name, func(t *testing.T) {
				t.Parallel()
				do := func(app *App, method, path string) int {
					return apptest.Do(t, app, apptest.Req(method, path, apptest.WithHost(host))).StatusCode
				}
				get := func(app *App, path string) int { return do(app, MethodGet, path) }

				app := newApp()
				mount(app, guard)
				require.Equal(t, StatusUnauthorized, get(app, "/t/"+tc.covered+"/doe/x"))
				require.Equal(t, StatusNotFound, get(app, "/t/"+tc.outside+"/doe/x"))
				require.Equal(t, StatusNotFound, do(app, MethodHead, "/t/"+tc.outside+"/doe/x"))

				// the mounted app's own parameter keeps the mounted app's constraint
				open := newApp()
				mount(open, func(c Ctx) error { return c.Next() })
				require.Equal(t, StatusOK, get(open, "/t/"+tc.covered+"/doe/"+tc.outside))
				require.Equal(t, StatusNotFound, get(open, "/t/"+tc.outside+"/doe/"+tc.outside))
			})
		}
	}
}

// mountTwoLetterAlpha overrides the built-in alpha with a stricter rule.
type mountTwoLetterAlpha struct{}

func (*mountTwoLetterAlpha) Name() string { return ConstraintAlpha }

func (*mountTwoLetterAlpha) Execute(param string, _ ...string) bool { return len(param) == 2 }

// A constraint one app registers binds none of the routes of the apps mounted beside it, for any method or mount
// order: neither the built-in a guard names nor a name nothing above the guard defines.
func Test_App_Mount_SiblingConstraintOverride(t *testing.T) {
	t.Parallel()
	const host = "api.example.com"
	for _, tc := range []struct {
		constraint CustomConstraint
		guard      string
	}{
		{guard: "/:section<alpha>", constraint: &mountTwoLetterAlpha{}},
		{guard: "/:section<same>", constraint: &mountSameNameConstraint{allowed: "foo"}},
	} {
		for _, mount := range []string{"guarded first", "override first", "nested", "domain"} {
			t.Run(tc.guard+" "+mount, func(t *testing.T) {
				t.Parallel()
				guarded := New()
				guarded.Use(tc.guard, func(c Ctx) error { return c.SendStatus(StatusUnauthorized) })
				guarded.All("/users/export", func(c Ctx) error { return c.SendString("export") })
				override := New()
				override.RegisterCustomConstraint(tc.constraint)
				override.All("/:value<"+tc.constraint.Name()+">", func(c Ctx) error { return c.SendString("ok") })

				mid := New()
				if mount == "override first" {
					mid.Use("/override", override)
					mid.Use("/guarded", guarded)
				} else {
					mid.Use("/guarded", guarded)
					mid.Use("/override", override)
				}
				app := mid
				switch mount {
				case "nested":
					app = New()
					app.Use("/", mid)
				case "domain":
					app = New()
					app.Domain(host).Use("/", mid)
				}
				for _, method := range []string{MethodGet, MethodHead, MethodPost, MethodDelete} {
					resp := apptest.Do(t, app, apptest.Req(method, "/guarded/users/export", apptest.WithHost(host)))
					require.Equal(t, StatusUnauthorized, resp.StatusCode, method)
				}
			})
		}
	}
}

// A mount prefix whose parameter is followed by text matches what middleware on that prefix matches, with or
// without a constraint the mounted app also names: the parameter ends where the text ends its segment.
func Test_App_Mount_PrefixParamBeforeText(t *testing.T) {
	t.Parallel()
	const host = "api.example.com"
	for _, tc := range []struct {
		prefix, path, body string
		guarded            bool
	}{
		{prefix: "/f/:name.json", path: "/f/a.json.json/doe", body: "a.json", guarded: true},
		{prefix: "/f/:name.json", path: "/f/a.json/doe", body: "a", guarded: true},
		{prefix: "/f/:name<same>.json", path: "/f/foo.json/doe", body: "foo", guarded: true},
		{prefix: "/f/:name<same>.json", path: "/f/foo.json.json/doe"},
		{prefix: "/f/:name<same>.json", path: "/f/bar.json/doe"},
	} {
		for _, domain := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s %s domain=%v", tc.prefix, tc.path, domain), func(t *testing.T) {
				t.Parallel()
				newApp := func(guard Handler) *App {
					micro := New()
					micro.RegisterCustomConstraint(&mountAnyConstraint{name: "same"})
					micro.Get("/*", func(c Ctx) error { return c.SendString(c.Params("name")) })
					app := New()
					app.RegisterCustomConstraint(&mountSameNameConstraint{allowed: "foo"})
					app.Use(tc.prefix, guard)
					if domain {
						app.Domain(host).Use(tc.prefix, micro)
					} else {
						app.Use(tc.prefix, micro)
					}
					return app
				}
				req := apptest.Req(MethodGet, tc.path, apptest.WithHost(host))

				guarded := newApp(func(c Ctx) error { return c.SendStatus(StatusUnauthorized) })
				open := newApp(func(c Ctx) error { return c.Next() })
				if !tc.guarded {
					apptest.Expect(t, guarded, req, StatusNotFound)
					apptest.Expect(t, open, req, StatusNotFound)
					return
				}
				apptest.Expect(t, guarded, req, StatusUnauthorized)
				apptest.ExpectBody(t, open, req, StatusOK, tc.body)
			})
		}
	}
}

// Test_App_Mount_PrefixRegexHandlerOfMountedApp verifies that the RegexHandler of
// a mounted app compiles the regex() constraints of the mount prefix too.
func Test_App_Mount_PrefixRegexHandlerOfMountedApp(t *testing.T) {
	t.Parallel()
	const prefix = "/:code<regex(^[a-z]+$)>"
	micro := New(Config{RegexHandler: func(pattern string) *matchOnlyRegexCompiler {
		return &matchOnlyRegexCompiler{re: regexp.MustCompile("(?i)" + pattern)}
	}})
	micro.Get("/doe", func(c Ctx) error { return c.SendString("doe") })

	app := New()
	app.Use(prefix, micro)

	apptest.Expect(t, app, "/foo/doe", StatusOK)
	apptest.Expect(t, app, "/FOO/doe", StatusOK)
	apptest.Expect(t, app, "/123/doe", StatusNotFound)
}

// Test_App_Mount_RouteConstraintOfMountingApp verifies that a name a mounted
// app's route could not resolve is still resolved among the constraints of the
// app it is mounted on, beside the constraint its parameter arrived with.
func Test_App_Mount_RouteConstraintOfMountingApp(t *testing.T) {
	t.Parallel()
	micro := New()
	micro.RegisterCustomConstraint(&mountAnyConstraint{name: ConstraintInt})
	micro.Get("/doe/:own<int;same>", func(c Ctx) error { return c.SendString(c.Params("own")) })

	app := New()
	app.RegisterCustomConstraint(&mountSameNameConstraint{allowed: "foo"})
	app.Use("/john", micro)

	apptest.Expect(t, app, "/john/doe/foo", StatusOK)
	apptest.Expect(t, app, "/john/doe/12", StatusNotFound)
}

// Test_App_Mount_BuiltinConstraintOfMountedApp verifies that a built-in
// constraint in a mounted app's route stays the built-in one when the app it is
// mounted on overrides that name for its own routes.
func Test_App_Mount_BuiltinConstraintOfMountedApp(t *testing.T) {
	t.Parallel()
	handler := func(c Ctx) error { return c.SendString(c.Params("own")) }

	micro := New()
	micro.Get("/doe/:own<int>", handler)

	app := New()
	app.RegisterCustomConstraint(&mountAnyConstraint{name: ConstraintInt})
	app.Get("/jane/:own<int>", handler)
	app.Use("/john", micro)

	apptest.Expect(t, app, "/jane/twelve", StatusOK)
	apptest.Expect(t, app, "/john/doe/12", StatusOK)
	apptest.Expect(t, app, "/john/doe/twelve", StatusNotFound)
}

// Test_App_Mount_PreservesNestedCustomConstraint verifies that a custom
// constraint registered on an app reached through two mounts still validates.
// Expanding a mount re-parses the routes against the app above, so the
// constraint has to travel with them or it silently stops rejecting anything.
func Test_App_Mount_PreservesNestedCustomConstraint(t *testing.T) {
	t.Parallel()
	micro := New()
	micro.RegisterCustomConstraint(&onlyFooConstraint{})
	micro.Get("/doe/:name<onlyfoo>", func(c Ctx) error { return c.SendString(c.Params("name")) })

	sub := New()
	sub.Use("/v1", micro)

	app := New()
	app.Use("/john", sub)

	apptest.Expect(t, app, "/john/v1/doe/foo", StatusOK)

	apptest.Expect(t, app, "/john/v1/doe/bar", StatusNotFound)
}

// Test_App_Mount_CarriesDomainMount verifies that mounting an app which has a
// domain mount of its own carries that mount's config along, host check
// included.
func Test_App_Mount_CarriesDomainMount(t *testing.T) {
	t.Parallel()
	micro := domainTestFailingApp(596, "micro error", "/doe")

	sub := New()
	sub.Domain("api.example.com").Use("/v1", micro)

	app := New()
	app.Use("/john", sub)

	apptest.Expect(t, app, apptest.Req(MethodGet, "/john/v1/doe", apptest.WithHost("api.example.com")), 596)

	// The route does not match on another host, and the sub-app's error
	// handler must not answer for it either.
	apptest.Expect(t, app, apptest.Req(MethodGet, "/john/v1/doe", apptest.WithHost("www.example.com")), StatusNotFound)
}

// routerMountVariant is a way to mount an app: mount puts micro into app, prefix is where micro's routes are served
// and host is the Host that reaches them.
type routerMountVariant struct {
	mount  func(app, micro *App)
	host   apptest.Option
	name   string
	prefix string
}

// routerMountVariants are the two ways a test mounts an app: plainly under /john, and through a domain router under
// /api on api.example.com.
var routerMountVariants = []routerMountVariant{
	{
		name: "plain", prefix: "/john", host: apptest.WithHost("example.com"),
		mount: func(app, micro *App) { app.Use("/john", micro) },
	},
	{
		name: "domain", prefix: "/api", host: apptest.WithHost("api.example.com"),
		mount: func(app, micro *App) { app.Domain("api.example.com").Use("/api", micro) },
	},
}

// Test_App_Mount_AutoHeadKeepsMiddleware verifies that a mounted app which does
// not serve HEAD gets no synthesized HEAD routes once its routes are expanded
// into the parent, directly or through a domain router — they would run without
// the middleware it registered.
func Test_App_Mount_AutoHeadKeepsMiddleware(t *testing.T) {
	t.Parallel()
	// The same behind another mount: once flattened, the app that left HEAD out is no longer walked, only its
	// routes' marks are.
	apiHost := apptest.WithHost("api.example.com")
	flattened := []routerMountVariant{
		{name: "inner domain mount", prefix: "/mid/sub", host: apiHost, mount: func(app, micro *App) {
			mid := New()
			mid.Domain("api.example.com").Use("/sub", micro)
			app.Domain("api.example.com").Use("/mid", mid)
		}},
		{name: "plain mount over a domain mount", prefix: "/mid/sub", host: apiHost, mount: func(app, micro *App) {
			inner := New()
			inner.Domain("api.example.com").Use("/sub", micro)
			mid := New()
			mid.Use("/", inner)
			app.Domain("api.example.com").Use("/mid", mid)
		}},
		{name: "started before mounting", prefix: "/mid/sub", host: apiHost, mount: func(app, micro *App) {
			mid := New()
			mid.Use("/sub", micro)
			mid.Handler()
			app.Domain("api.example.com").Use("/mid", mid)
		}},
	}
	for _, tc := range slices.Concat(routerMountVariants, flattened) {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			micro := New(Config{RequestMethods: []string{MethodGet, MethodPost}})
			micro.Use(func(c Ctx) error { return c.SendStatus(StatusUnauthorized) })
			micro.Get("/doe", func(c Ctx) error {
				c.Set("X-Secret", "leaked")
				return c.SendString("doe")
			})

			app := New()
			tc.mount(app, micro)
			target := tc.prefix + "/doe"

			apptest.Expect(t, app, apptest.Req(MethodGet, target, tc.host), StatusUnauthorized)

			// Twice: app.Test runs the startup process on every call, and the second
			// pass sees the mount already expanded into the parent's stack.
			for range 2 {
				resp := apptest.Expect(t, app, apptest.Req(MethodHead, target, tc.host), StatusMethodNotAllowed)
				require.Empty(t, resp.Header.Get("X-Secret"))
			}
		})
	}
}

// Test_App_Mount_ParentDisableHeadAutoRegister verifies that an app that turned the automatic HEAD
// routes off takes none from the apps mounted into it: a guard it registered with Get has no HEAD
// companion, so a HEAD route flattened from a sub-app would run the handler without it.
func Test_App_Mount_ParentDisableHeadAutoRegister(t *testing.T) {
	t.Parallel()
	// The shared variants, plus the shapes a parent's opt-out has to reach: a group, a nested
	// mount, and apps started before they were mounted.
	host := apptest.WithHost("example.com")
	extra := []routerMountVariant{
		{name: "group", prefix: "/admin", host: host, mount: func(app, sub *App) { app.Group("/admin").Use("/", sub) }},
		{name: "nested", prefix: "/admin", host: host, mount: func(app, sub *App) {
			mid := New()
			mid.Use("/", sub)
			app.Use("/admin", mid)
		}},
		{name: "started before mounting", prefix: "/admin", host: host, mount: func(app, sub *App) {
			sub.Handler()
			app.Use("/admin", sub)
		}},
		{name: "domain started before mounting", prefix: "/admin", host: apptest.WithHost("api.example.com"), mount: func(app, sub *App) {
			sub.Handler()
			app.Domain("api.example.com").Use("/admin", sub)
		}},
	}
	for _, tc := range slices.Concat(routerMountVariants, extra) {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := New(Config{DisableHeadAutoRegister: true})
			app.Get(tc.prefix+"/*", func(c Ctx) error {
				c.Set("X-Guard", "ran")
				return c.Next()
			})
			sub := New()
			sub.Get("/x", func(c Ctx) error {
				c.Set("X-Secret", "leaked")
				return c.SendString("admin")
			})
			tc.mount(app, sub)

			target := tc.prefix + "/x"
			resp := apptest.ExpectBody(t, app, apptest.Req(MethodGet, target, tc.host), StatusOK, "admin")
			require.Equal(t, "ran", resp.Header.Get("X-Guard"))
			// Twice: the second pass sees the mount already expanded into the parent's stack.
			for range 2 {
				resp = apptest.Expect(t, app, apptest.Req(MethodHead, target, tc.host), StatusMethodNotAllowed)
				require.Empty(t, resp.Header.Get("X-Secret"))
			}
			require.Empty(t, app.Stack()[app.methodInt(MethodHead)])
		})
	}
}

// Test_App_Mount_RootMountKeepsParentAutoHead verifies that a mounted app which
// does not serve HEAD only withholds automatic HEAD routes from its own routes.
// A mount at "/" covers every path, and the app above keeps its own.
func Test_App_Mount_RootMountKeepsParentAutoHead(t *testing.T) {
	t.Parallel()
	micro := New(Config{RequestMethods: []string{MethodGet, MethodPost}})
	micro.Get("/doe", func(c Ctx) error { return c.SendString("doe") })

	app := New()
	app.Get("/own", func(c Ctx) error { return c.SendString("own") })
	app.Use("/", micro)

	// the app's own route keeps its HEAD route
	apptest.Expect(t, app, apptest.Req(MethodHead, "/own"), StatusOK)
	// the mounted app serves no HEAD
	apptest.Expect(t, app, apptest.Req(MethodHead, "/doe"), StatusMethodNotAllowed)
}

// mountTestApp returns a new app with all that an app brings to the one it is mounted on: a route that answers name at
// /x, one that renders a page with its own views at /view, and one that fails at /fail, for its own error handler to
// answer "<name> failed" as a teapot.
func mountTestApp(t *testing.T, name string) *App {
	t.Helper()
	app := New(Config{
		Views:        domainTestEngine(t, "testdata2"),
		ErrorHandler: domainTestErrorHandler(StatusTeapot, name+" failed"),
	})
	app.Get("/x", func(c Ctx) error { return c.SendString(name) })
	app.Get("/view", func(c Ctx) error { return c.Render("bruh.tmpl", Map{}) })
	app.Get("/fail", domainTestBoom)
	return app
}

// sharedPathApp returns a new app with routes that fail and render under its name. Its error handler and its views answer
// with the name as well, but the app called bare has neither.
func sharedPathApp(name string) *App {
	cfg := Config{}
	if name != "bare" {
		cfg.Views = taggedViews(name)
		cfg.ErrorHandler = func(c Ctx, _ error) error {
			c.Set("X-Handler", name)
			return c.Render("error", nil)
		}
	}
	app := New(cfg)
	app.Get("/"+name+"/fail", domainTestBoom)
	app.Get("/"+name+"/view", func(c Ctx) error { return c.Render("page", nil) })
	return app
}

// taggedViews renders every template as its own name.
type taggedViews string

func (taggedViews) Load() error { return nil }

func (v taggedViews) Render(w io.Writer, _ string, _ any, _ ...string) error {
	if _, err := io.WriteString(w, string(v)); err != nil {
		return fmt.Errorf("write rendered view: %w", err)
	}
	return nil
}

// Test_App_Mount_SharedPath verifies whose settings a request gets when several apps are mounted on one path: those of
// the app whose route runs, or of the nearest app around it, and for a 404 those of the app mounted last. The app mounted
// last used to answer for the routes of the others too, and of an app and another at its root it changed with each start.
func Test_App_Mount_SharedPath(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mount func(app, a, b, bare *App)
		want  map[string]string // the app that answers each request
		name  string
	}{
		{
			name: "both with settings",
			mount: func(app, a, b, _ *App) {
				a.Use(Ctx.Next)
				app.Use("/api", a)
				app.Group("/").Use("/api", b)
			},
			want: map[string]string{"/api/a/fail": "a", "/api/a/view": "a", "/api/b/fail": "b", "/api/none": "b"},
		},
		{
			name: "the last without settings",
			mount: func(app, a, _, bare *App) {
				app.Use("/api", a)
				app.Use("/api", bare)
			},
			want: map[string]string{"/api/a/fail": "a", "/api/a/view": "a", "/api/bare/fail": "root", "/api/none": "root"},
		},
		{
			name: "the first without settings",
			mount: func(app, a, _, bare *App) {
				app.Use("/api", bare)
				app.Use("/api", a)
			},
			want: map[string]string{"/api/bare/fail": "root", "/api/bare/view": "root", "/api/a/fail": "a"},
		},
		{
			name: "an app inside the first",
			mount: func(app, a, b, bare *App) {
				a.Use("/c", bare)
				app.Use("/api", a)
				app.Use("/api", b)
			},
			want: map[string]string{"/api/c/bare/fail": "a", "/api/c/bare/view": "a", "/api/c/none": "b"},
		},
		{
			name: "an app at the root of another",
			mount: func(app, a, _, bare *App) {
				a.Use(bare)
				app.Use(a)
			},
			want: map[string]string{"/a/fail": "a", "/bare/fail": "a", "/bare/view": "a", "/none": "a"},
		},
		{
			name: "an app at the root of another without settings",
			mount: func(app, a, _, bare *App) {
				bare.Use(a)
				app.Use(bare)
			},
			want: map[string]string{"/a/fail": "a", "/bare/fail": "root", "/none": "a"},
		},
		{
			name: "an app with settings at the root of another below a path",
			mount: func(app, a, b, bare *App) {
				a.Use(b)
				app.Use("/api", a)
				app.Use("/api", bare)
			},
			want: map[string]string{"/api/a/fail": "a", "/api/b/fail": "b", "/api/bare/fail": "root"},
		},
		{
			name: "an app mounted on the first after the last",
			mount: func(app, a, b, bare *App) {
				app.Use("/api", bare)
				app.Use("/api", b)
				bare.Use("/late", a)
			},
			want: map[string]string{"/api/late/a/fail": "a", "/api/bare/fail": "root", "/api/late/none": "b"},
		},
		{
			name: "a domain mount in the first",
			mount: func(app, a, b, bare *App) {
				a.Use(Ctx.Next)
				bare.Domain("example.com").Use("/c", a)
				app.Use("/api", bare)
				app.Use("/api", b)
			},
			want: map[string]string{"/api/c/a/fail": "a", "/api/c/a/view": "a", "/api/c/none": "b", "/api/bare/fail": "root"},
		},
		{
			name: "inside a domain mount",
			mount: func(app, a, b, bare *App) {
				a.Use("/api", bare)
				a.Use("/api", b)
				app.Domain("example.com").Use("/", a)
			},
			want: map[string]string{"/api/bare/fail": "a", "/api/bare/view": "a", "/api/b/fail": "b", "/api/none": "b"},
		},
		{
			name: "an app without settings on a domain",
			mount: func(app, _, _, bare *App) {
				app.Domain("example.com").Use("/", bare)
			},
			want: map[string]string{"/bare/fail": "root", "/bare/view": "root"},
		},
		{
			name: "two apps at the root of one without settings on a domain",
			mount: func(app, _, _, bare *App) {
				site := New()
				site.Use(bare)
				site.Use(New())
				app.Domain("example.com").Use("/", site)
			},
			want: map[string]string{"/bare/fail": "root", "/bare/view": "root"},
		},
		{
			name: "a domain mount below the path of another app",
			mount: func(app, a, _, bare *App) {
				app.Use("/api", a)
				app.Domain("example.com").Use("/api/v1", bare)
			},
			want: map[string]string{"/api/v1/bare/fail": "a"},
		},
		{
			name: "middleware goes on after a route of an app mounted later beside it",
			mount: func(app, a, b, bare *App) {
				a.Use(func(c Ctx) error {
					if err := c.Next(); err != nil {
						return err
					}
					return c.Render("page", nil)
				})
				app.Use("/api", a)
				app.Use(bare)
				bare.Use("/api", b)
			},
			want: map[string]string{"/api/b/view": "a", "/api/b/fail": "b"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// What depends on the iteration order of a map goes wrong once in a few starts.
			for range 50 {
				app := sharedPathApp("root")
				tc.mount(app, sharedPathApp("a"), sharedPathApp("b"), sharedPathApp("bare"))
				for target, name := range tc.want {
					resp := apptest.Do(t, app, apptest.Req(MethodGet, target, apptest.WithHost("example.com")))
					require.Equal(t, name, apptest.Body(t, resp), target)
					if !strings.HasSuffix(target, "/view") {
						require.Equal(t, name, resp.Header.Get("X-Handler"), target)
					}
				}
			}
		})
	}
}

// Test_App_Mount_SharedPath_AfterNext verifies that middleware which goes on after Next gets the settings of the app
// mounted last, as it did before, and that an error keeps those of the app its route is in.
func Test_App_Mount_SharedPath_AfterNext(t *testing.T) {
	t.Parallel()
	page := func(c Ctx) error { return c.Render("page", nil) }
	twice := func(c Ctx) error { return errors.Join(c.Next(), c.Next()) }
	restart := func(c Ctx) error {
		err := c.Next()
		if to := c.Query("to"); c.Path() != to {
			c.Path(to)
			return c.RestartRouting()
		}
		return err
	}
	for _, tc := range []struct {
		middleware Handler // of the top-level app, if any: a answers, and an app without settings is mounted last
		inner      Handler // one more handler of the route of middleware, if any
		name       string
		target     string
		handler    string // the app whose ErrorHandler answers, if any
		views      string // the app whose Views render the answer
	}{
		{name: "renders", target: "/api/a/ok", views: "root", middleware: func(c Ctx) error { return errors.Join(c.Next(), page(c)) }},
		{name: "fails", target: "/api/a/ok", handler: "root", views: "root", middleware: func(c Ctx) error { return errors.Join(c.Next(), ErrConflict) }},
		{name: "fails after a route that abandoned the context", target: "/api/a/abandon", handler: "root", views: "root", middleware: func(c Ctx) error { return errors.Join(c.Next(), ErrConflict) }},
		{name: "renders after a route that abandoned the context", target: "/api/a/abandon", views: "root", middleware: func(c Ctx) error { return errors.Join(c.Next(), page(c)) }},
		{
			name: "fails after the next handler of its route had an error handled", target: "/api/a/fail", handler: "root", views: "root",
			middleware: func(c Ctx) error { return errors.Join(c.Next(), ErrConflict) },
			inner:      func(c Ctx) error { return c.App().ErrorHandler(c, c.Next()) },
		},
		{name: "is a route that restarts the routing", target: "/restart", views: "root"},
		{name: "is a route that restarts the routing to a 404", target: "/api/a/restart", handler: "root", views: "root"},
		{name: "is a route that goes on after a restart", target: "/api/a/resume", handler: "a", views: "a"},
		{name: "is a handler of the route itself", target: "/api/a/two", views: "a"},
		{name: "restarts the routing after a 404", target: "/api/none?to=/api/a/view", views: "a", middleware: restart},
		{name: "restarts the routing after an answer", target: "/api/a/ok?to=/api/a/fail", handler: "a", views: "a", middleware: restart},
		{name: "passes an error on", target: "/api/a/fail", handler: "a", views: "a", middleware: Ctx.Next},
		{name: "goes on again to a route that fails", target: "/api/a/again/fail", handler: "a", views: "a", middleware: twice},
		{name: "goes on again to a route that renders", target: "/api/a/again/view", views: "a", middleware: twice},
		{
			name: "replaces an error", target: "/api/a/fail", handler: "a", views: "a",
			middleware: func(c Ctx) error {
				if c.Next() != nil {
					return ErrConflict
				}
				return nil
			},
		},
		{
			name: "renders after an error", target: "/api/a/fail", views: "root",
			middleware: func(c Ctx) error {
				if c.Next() != nil {
					return page(c)
				}
				return nil
			},
		},
		{
			name: "renders after it had an error handled", target: "/api/a/fail", handler: "a", views: "root",
			middleware: func(c Ctx) error { return errors.Join(c.App().ErrorHandler(c, c.Next()), page(c)) },
		},
		{
			name: "renders after a panic", target: "/api/a/panic", views: "root",
			middleware: func(c Ctx) (err error) { //nolint:nonamedreturns // recover sets it
				defer func() {
					if recover() != nil {
						err = page(c)
					}
				}()
				return c.Next()
			},
		},
		{
			name: "recovers from a panic", target: "/api/a/panic", handler: "a", views: "a",
			middleware: func(c Ctx) (err error) { //nolint:nonamedreturns // recover sets it
				defer func() {
					if recover() != nil {
						err = ErrConflict
					}
				}()
				return c.Next()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := sharedPathApp("root").config
			for i, app := range []*App{New(root), ctxTestACustomApp(root), New(root), ctxTestACustomApp(root)} {
				if i > 1 {
					requestwatch.Attach[Ctx](app, &watchLog{}) // Next then does more
				}
				a := sharedPathApp("a")
				a.Get("/a/ok", testEmptyHandler)
				a.Get("/a/two", func(c Ctx) error { return errors.Join(c.Next(), page(c)) }, testEmptyHandler)
				a.Get("/a/panic", func(Ctx) error { panic("boom") })
				a.Get("/a/abandon", func(c Ctx) error {
					c.Abandon()
					return nil
				})
				a.Get("/a/restart", func(c Ctx) error {
					c.Path("/api/none")
					return c.RestartRouting()
				})
				a.Get("/a/resume", func(c Ctx) error {
					c.Path("/api/none")
					if c.RestartRouting() == nil {
						return nil
					}
					c.Path("/api/a/resume")
					return c.Next()
				}, domainTestBoom)
				a.Get("/a/again/:to", testEmptyHandler)
				a.Get("/a/again/fail", domainTestBoom)
				a.Get("/a/again/view", page)
				if tc.middleware != nil {
					app.Use(tc.middleware)
				}
				if tc.inner != nil {
					app.Use(tc.inner)
				}
				app.Get("/restart", func(c Ctx) error {
					c.Path("/api/a/ok")
					return errors.Join(c.RestartRouting(), page(c))
				})
				app.Use("/api", a)
				app.Use("/api", New())

				resp := apptest.Do(t, app, tc.target)
				require.Equal(t, tc.views, apptest.Body(t, resp))
				require.Equal(t, tc.handler, resp.Header.Get("X-Handler"))
			}
		})
	}
}

// Test_App_Mount_SharedPath_RefusedRequest verifies that a request the server refuses is not answered in place when the
// error handler for it is the one of an app around the one that is listed for the path. The error is not one of the
// middleware that ended the chain, so the app mounted last answers.
func Test_App_Mount_SharedPath_RefusedRequest(t *testing.T) {
	t.Parallel()
	app, a := New(), sharedPathApp("a")
	a.Use(New())
	app.Use(a)
	app.Handler()
	require.True(t, app.hasCustomErrorHandler())

	app = New(Config{BodyLimit: 8})
	handler := make(chan string, 1)
	for _, name := range []string{"a", "b"} {
		sub := New(Config{ErrorHandler: func(Ctx, error) error {
			handler <- name
			return nil
		}})
		sub.Use(func(Ctx) error { return ErrUnauthorized })
		app.Use("/api", sub)
	}
	_, err := app.Test(httptest.NewRequest(MethodPost, "/api", strings.NewReader(strings.Repeat("x", 64))))
	require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge)
	require.Equal(t, "b", apptest.Recv(t, handler, 5*time.Second))
}

// Test_Ctx_Next_Abandoned verifies that Next notes nothing on a context whose handler a timeout gave up on, as that one
// may still call Next: with -race, the race detector tells.
func Test_Ctx_Next_Abandoned(t *testing.T) {
	t.Parallel()
	for name, returned := range map[string]error{"error": ErrServiceUnavailable, "success": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := New()
			done := make(chan error, 1)
			app.Use("/", Ctx.Next, Ctx.Next)
			app.Get("/", func(c Ctx) error {
				c.Abandon()
				c.RequestCtx().TimeoutError("late")
				go func() { done <- c.Next() }()
				return returned
			})

			apptest.ExpectBody(t, app, "/", StatusRequestTimeout, "late")
			require.ErrorIs(t, apptest.Recv(t, done, 5*time.Second), ErrNotFound)
		})
	}
}

// Test_App_Mount_AfterStart verifies that an app takes in what is mounted on it after it was started, by itself or by
// an app it is mounted on. A start used to take the mounts in once: a later one stayed in the stack as a mount, its
// routes were not served, and the next app to mount this one copied it without the app behind it and failed with a
// nil pointer dereference when it started.
func Test_App_Mount_AfterStart(t *testing.T) {
	t.Parallel()
	host := apptest.WithHost("example.com")
	tests := []struct {
		// build starts mid with start, mounts late on it and returns the app that serves the two.
		build  func(mid, late *App, start func(*App)) *App
		name   string
		prefix string // where the app that serves has the routes of mid
		late   string // where mid has the routes of late
	}{
		{
			name: "and is then mounted", prefix: "/mid", late: "/late",
			build: func(mid, late *App, start func(*App)) *App {
				start(mid)
				mid.Use("/late", late)
				return routerDomainWith("/mid", mid)
			},
		},
		{
			name: "started by an app it is mounted on", prefix: "/mid", late: "/late",
			build: func(mid, late *App, start func(*App)) *App {
				start(routerDomainWith("/first", mid))
				mid.Use("/late", late)
				return routerDomainWith("/mid", mid)
			},
		},
		{
			name: "the mount on a group", prefix: "/mid", late: "/v1/late",
			build: func(mid, late *App, start func(*App)) *App {
				start(mid)
				mid.Group("/v1").Use("/late", late)
				return routerDomainWith("/mid", mid)
			},
		},
		{
			name: "the mount behind a domain", prefix: "/mid", late: "/late",
			build: func(mid, late *App, start func(*App)) *App {
				start(mid)
				mid.Domain("example.com").Use("/late", late)
				return routerDomainWith("/mid", mid)
			},
		},
		{
			name: "and is then mounted behind a domain", prefix: "/mid", late: "/late",
			build: func(mid, late *App, start func(*App)) *App {
				start(mid)
				mid.Use("/late", late)
				app := New()
				app.Domain("example.com").Use("/mid", mid)
				return app
			},
		},
		{
			name: "started more than once", prefix: "/mid", late: "/late",
			build: func(mid, late *App, start func(*App)) *App {
				start(mid)
				mid.Use("/other", domainTestApp("/x", "other"))
				start(mid)
				mid.Use("/late", late)
				return routerDomainWith("/mid", mid)
			},
		},
		{
			name: "and serves the mount itself", late: "/late",
			build: func(mid, late *App, start func(*App)) *App {
				start(mid)
				mid.Use("/late", late)
				return mid
			},
		},
		{
			name: "and serves the mount behind a domain itself", late: "/late",
			build: func(mid, late *App, start func(*App)) *App {
				start(mid)
				mid.Domain("example.com").Use("/late", late)
				return mid
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			build := func(start func(*App)) *App {
				mid := routerDomainWith("/early", domainTestApp("/x", "early"))
				mid.Get("/own", func(c Ctx) error { return c.SendString("own") })
				return tc.build(mid, mountTestApp(t, "late"), start)
			}

			app := build(func(started *App) { started.Handler() })
			target := tc.prefix + tc.late
			// Twice: app.Test runs the startup process on every call, and the second pass sees the mount expanded.
			for range 2 {
				apptest.ExpectBody(t, app, apptest.Req(MethodGet, target+"/x", host), StatusOK, "late")
				apptest.ExpectBody(t, app, apptest.Req(MethodGet, tc.prefix+"/early/x", host), StatusOK, "early")
				apptest.ExpectBody(t, app, apptest.Req(MethodGet, tc.prefix+"/own", host), StatusOK, "own")
			}
			// All of it: the automatic HEAD route, the error handler and the views of the app mounted later.
			apptest.Expect(t, app, apptest.Req(MethodHead, target+"/x", host), StatusOK)
			apptest.ExpectBody(t, app, apptest.Req(MethodGet, target+"/fail", host), StatusTeapot, "late failed")
			apptest.ExpectBody(t, app, apptest.Req(MethodGet, target+"/view", host), StatusOK, "<h1>I'm Bruh</h1>")

			// The routes of an app that had everything mounted on it before anything was started.
			before := build(func(*App) {})
			before.Handler()
			require.Equal(t, routesText(before), routesText(app))
		})
	}
}

// Test_App_Mount_AfterFailedStart verifies that a start which failed while the routes of the mounts were put in is
// finished by the next one, also when a route was registered in between. It used to count as done, and left the app
// with the mounts it had not reached. A start that left them half in had the next one give the GET routes it had put
// in automatic HEAD routes of their own, beside the HEAD routes of their app, which ran a handler twice.
func Test_App_Mount_AfterFailedStart(t *testing.T) {
	t.Parallel()
	for _, registered := range []bool{false, true} {
		t.Run(fmt.Sprintf("a route registered before the retry: %t", registered), func(t *testing.T) {
			t.Parallel()
			// early is reached before first, whose automatic HEAD route is refused once. The app lists one app for a
			// prefix, which is second, so it only makes that route where it puts the routes of first in.
			early := domainTestApp("/x", "early")
			first, second := domainTestApp("/first", "first"), domainTestApp("/second", "second")
			refused := false
			first.Hooks().OnRoute(func(Route) error {
				if refused {
					return nil
				}
				refused = true
				return errors.New("refused")
			})
			app := New()
			app.Use("/early", early)
			app.Use("/api", first)
			app.Use("/api", second)

			require.Panics(t, func() { app.Handler() })
			if registered {
				app.Get("/late", func(c Ctx) error { return c.SendString("late") })
			}
			apptest.ExpectBody(t, app, "/api/first", StatusOK, "first")
			apptest.ExpectBody(t, app, "/api/second", StatusOK, "second")
			apptest.ExpectBody(t, app, "/early/x", StatusOK, "early")
			apptest.Expect(t, app, apptest.Req(MethodHead, "/api/first"), StatusOK)
			apptest.Expect(t, app, apptest.Req(MethodHead, "/early/x"), StatusOK)
			heads := slices.DeleteFunc(slices.Clone(app.stack[app.methodInt(MethodHead)]), func(route *Route) bool {
				return route.Path != "/early/x"
			})
			require.Len(t, heads, 1, "one HEAD route for /early/x")
		})
	}
}

// Test_App_Mount_AnyOrder verifies that an app set up in any order, its apps started and mounted on in between, starts
// with every mount taken in: none is left in its stack for the next app to copy.
func Test_App_Mount_AnyOrder(t *testing.T) {
	t.Parallel()
	for seed := range uint64(400) {
		app := headSetup(headSetupSteps(seed), false).apps[0]
		for _, routes := range app.stack {
			left := slices.ContainsFunc(routes, func(route *Route) bool { return route.mount })
			require.False(t, left, "seed %d: a mount is left in the stack", seed)
		}
	}
}

// Test_App_Mount_AfterRender verifies that an app which rendered a view before an app was mounted on it uses the
// views and the error handler of that app under its prefix: the first Render used to settle which prefixes have any.
func Test_App_Mount_AfterRender(t *testing.T) {
	t.Parallel()
	app := New(Config{Views: domainTestEngine(t, "")})
	app.Get("/test", func(c Ctx) error { return c.Render("index.tmpl", Map{"Title": "Hello, World!"}) })
	apptest.ExpectBody(t, app, "/test", StatusOK, "<h1>Hello, World!</h1>")

	app.Use("/sub", mountTestApp(t, "sub"))

	apptest.ExpectBody(t, app, "/sub/view", StatusOK, "<h1>I'm Bruh</h1>")
	apptest.ExpectBody(t, app, "/sub/fail", StatusTeapot, "sub failed")
	apptest.ExpectBody(t, app, "/test", StatusOK, "<h1>Hello, World!</h1>")
}

// Test_App_Mount_ParametricPrefix verifies that a mount prefix carrying a
// parameter is matched as a pattern, also when an outer mount applies the
// prefix a second time. The prefix rewrites every route of the mounted app, so
// the parameters it introduces have to be rebuilt onto them.
func Test_App_Mount_ParametricPrefix(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, param, path string
		nested            bool // micro is mounted under the prefix by an app that is mounted itself
	}{
		{name: "direct", param: "Version", path: "/v1/42/doe"},
		{name: "nested", param: "version", path: "/john/v1/42/doe", nested: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			micro := New()
			micro.Get("/doe", func(c Ctx) error { return c.SendString("version=" + c.Params(tc.param)) })
			app := New()
			if tc.nested {
				sub := New()
				sub.Use("/v1/:"+tc.param, micro)
				app.Use("/john", sub)
			} else {
				app.Use("/v1/:"+tc.param, micro)
			}
			apptest.ExpectBody(t, app, tc.path, StatusOK, "version=42")
		})
	}
}

// Test_App_Mount_CaseInsensitivePath verifies that a mount path is matched by
// the app's own routing rules when its config is resolved: a case-insensitive
// app serves "/api/doe" from a mount registered as "/API", so the mounted app's
// error handler has to answer for it too.
func Test_App_Mount_CaseInsensitivePath(t *testing.T) {
	t.Parallel()
	micro := domainTestFailingApp(599, "micro error", "/doe")

	app := New()
	app.Use("/API", micro)

	apptest.Expect(t, app, "/api/doe", 599)

	// A case-sensitive app keeps the two apart.
	strict := New(Config{CaseSensitive: true})
	strict.Use("/API", micro)

	apptest.Expect(t, strict, "/API/doe", 599)

	apptest.Expect(t, strict, "/api/doe", StatusNotFound)
}

// Test_App_Mount_ViewsPathOnly verifies that a mounted app's views are chosen
// by the request path, not by its mount path appearing anywhere in the URL — a
// query string carrying it must not select them.
// Neither side of the mount lookup is read as the other: a backslash in the request path is a byte, so `/ad\min` is
// not below "/admin", and a path that spells a parametric mount pattern is not below that mount. Such a request runs
// none of the mounted app's routes, so it gets neither its error handler nor its views.
func Test_App_Mount_PathReadAsPattern(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mount   string
		path    string
		covered bool
	}{
		{mount: "/admin", path: "/admin/doe", covered: true},
		{mount: "/admin", path: "/ADMIN/doe/", covered: true},
		{mount: "/admin", path: `/ad\min`},
		{mount: "/admin", path: `/\admin`},
		{mount: "/admin", path: `/admin\`},
		{mount: "/admin", path: `/ad\min/doe`},
		{mount: `/v1\:admin`, path: "/v1:admin/doe", covered: true},
		{mount: `/v1\:admin`, path: `/v1\:admin/doe`},
		{mount: "/:id<int>", path: "/:id<int>/doe"},
	} {
		t.Run(tc.mount+" "+tc.path, func(t *testing.T) {
			t.Parallel()
			// no route answers the path, so its error handler is looked up by the path alone
			app := New(Config{ErrorHandler: domainTestErrorHandler(598, "parent")})
			app.Use(tc.mount, domainTestFailingApp(599, "sub", "/doe"))
			if tc.covered {
				require.Equal(t, 599, serveRawTarget(t, app, tc.path).StatusCode())
				return
			}
			require.Equal(t, 598, serveRawTarget(t, app, tc.path).StatusCode())

			// a route of the parent answers it, and renders with the parent's views
			app = New(Config{Views: domainTestEngine(t, "")})
			app.Use(tc.mount, New(Config{Views: domainTestEngine(t, "testdata2")}))
			app.Get("/*", func(c Ctx) error { return c.Render("index.tmpl", Map{"Title": "parent"}) })
			resp := serveRawTarget(t, app, tc.path)
			require.Equal(t, StatusOK, resp.StatusCode())
			require.Equal(t, "<h1>parent</h1>", string(resp.Body()))
		})
	}
}

func Test_App_Mount_ViewsPathOnly(t *testing.T) {
	t.Parallel()
	for _, tc := range routerMountVariants {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			micro := New(Config{Views: domainTestEngine(t, "testdata2")})
			micro.Get("/view", func(c Ctx) error { return c.Render("bruh.tmpl", Map{}) })

			app := New(Config{Views: domainTestEngine(t, "")})
			tc.mount(app, micro)
			app.Get("/elsewhere", func(c Ctx) error { return c.Render("index.tmpl", Map{"Title": "parent"}) })

			req := apptest.Req(MethodGet, "/elsewhere?next="+tc.prefix+"/view", tc.host)
			apptest.ExpectBody(t, app, req, StatusOK, "<h1>parent</h1>")
		})
	}
}

// Test_App_Mount_ParametricPrefixConstraint verifies that a constraint named in
// a mount prefix is enforced. The prefix belongs to the app doing the mounting,
// so its constraints have to reach the re-parse of the mounted routes.
func Test_App_Mount_ParametricPrefixConstraint(t *testing.T) {
	t.Parallel()
	micro := New()
	micro.Get("/doe", func(c Ctx) error { return c.SendString("name=" + c.Params("name")) })

	app := New()
	app.RegisterCustomConstraint(&onlyFooConstraint{})
	app.Use("/:name<onlyfoo>", micro)

	apptest.Expect(t, app, "/foo/doe", StatusOK)
	// the prefix constraint still rejects
	apptest.Expect(t, app, "/bar/doe", StatusNotFound)
}

// routerPrefixSpellings are mount prefixes whose syntax the router has to take as written: an escaped colon or
// asterisk, a custom constraint and regular expression constraints. covered is a path the prefix names and outside
// are paths it does not.
var routerPrefixSpellings = []struct {
	prefix, covered string
	outside         []string
}{
	{prefix: `/v1\:internal`, covered: "/v1:internal", outside: []string{"/v1foo", "/v1"}},
	{prefix: `/a\*`, covered: "/a*", outside: []string{"/a", "/a/b"}},
	{prefix: "/even/:n<isEven>", covered: "/even/4", outside: []string{"/even/3", "/even/abc"}},
	{prefix: "/code/:code<regex(^[A-Z]{2}$)>", covered: "/code/US", outside: []string{"/code/us"}},
	{prefix: `/num/:n<regex(^\d+$)>`, covered: "/num/12", outside: []string{"/num/dd"}},
}

// Test_App_Mount_PrefixAsWritten verifies that mounted routes are re-parsed with
// the mount prefix as written, so they answer only where middleware on it runs.
func Test_App_Mount_PrefixAsWritten(t *testing.T) {
	t.Parallel()
	mounts := map[string]func(app *App, prefix string, guard Handler, micro *App){
		"app": func(app *App, prefix string, guard Handler, micro *App) {
			app.Use(prefix, guard)
			app.Use(prefix, micro)
		},
		"group": func(app *App, prefix string, guard Handler, micro *App) {
			grp := app.Group("/")
			grp.Use(prefix, guard)
			grp.Use(prefix, micro)
		},
		"domain": func(app *App, prefix string, guard Handler, micro *App) {
			app.Use(prefix, guard)
			app.Domain("example.com").Use(prefix, micro)
		},
		"nested in domain": func(app *App, prefix string, guard Handler, micro *App) {
			mid := New()
			mid.RegisterCustomConstraint(&evenConstraint{})
			mid.Use(prefix, guard)
			mid.Use(prefix, micro)
			app.Domain("example.com").Use("/", mid)
		},
	}

	for name, mount := range mounts {
		for _, tc := range routerPrefixSpellings {
			t.Run(name+" "+tc.prefix, func(t *testing.T) {
				t.Parallel()
				micro := New()
				micro.Get("/doe", func(c Ctx) error { return c.SendString("doe") })

				app := New()
				app.RegisterCustomConstraint(&evenConstraint{})
				mount(app, tc.prefix, func(c Ctx) error { return c.SendStatus(StatusUnauthorized) }, micro)

				routerTestExpect(t, app, tc.covered+"/doe", StatusUnauthorized)
				for _, outside := range tc.outside {
					routerTestExpect(t, app, outside+"/doe", StatusNotFound)
				}
			})
		}
	}
}

// Test_App_Mount_NestedPrefixKeepsCase verifies that a nested mount keeps the
// case of its prefix when only the top-level app is case-sensitive.
func Test_App_Mount_NestedPrefixKeepsCase(t *testing.T) {
	t.Parallel()
	sub := New()
	sub.Get("/secret", func(c Ctx) error { return c.SendString("secret") })
	mid := New()
	mid.Use("/Admin", sub)

	app := New(Config{CaseSensitive: true})
	app.Use("/v1/Admin", func(c Ctx) error { return c.SendStatus(StatusUnauthorized) })
	app.Use("/v1", mid)

	apptest.Expect(t, app, "/v1/Admin/secret", StatusUnauthorized)
	apptest.Expect(t, app, "/v1/admin/secret", StatusNotFound)
}

func Test_App_Mount_StrictRouting(t *testing.T) {
	t.Parallel()
	tests := []struct {
		path   string
		strict int
		loose  int
	}{
		{path: "/api/sub", strict: StatusOK, loose: StatusOK},
		{path: "/api/sub/", strict: StatusNotFound, loose: StatusOK},
		{path: "/api/p/7", strict: StatusOK, loose: StatusOK},
		{path: "/api/p/7/", strict: StatusNotFound, loose: StatusOK},
	}

	for _, strict := range []bool{false, true} {
		app := New(Config{StrictRouting: strict})
		sub := New()
		sub.Get("/sub", func(c Ctx) error { return c.SendString("plain") })
		sub.Get("/p/:id", func(c Ctx) error { return c.SendString("param") })
		app.Use("/api", sub)

		for _, tc := range tests {
			want := tc.loose
			if strict {
				want = tc.strict
			}
			resp := apptest.Do(t, app, tc.path)
			require.Equal(t, want, resp.StatusCode, "strict=%v path=%q", strict, tc.path)
		}
	}
}

// Test_App_Mount_StrictRouting_RootMiddleware pins that a mounted app's root
// middleware runs for "/users", which "/users/:id?" answers under StrictRouting too.
func Test_App_Mount_StrictRouting_RootMiddleware(t *testing.T) {
	t.Parallel()
	for _, strict := range []bool{false, true} {
		// "/u/" is as long as a tree hash, which "/u" is too short to carry
		for prefix, mounted := range map[string]string{"/users": "/users", "/u": "/u", "/t/:tenant": "/t/acme"} {
			for _, pattern := range []string{"/:id?", "/*"} {
				t.Run(fmt.Sprintf("strict=%v/%s/%s", strict, prefix, pattern), func(t *testing.T) {
					t.Parallel()
					users := New()
					users.Use(func(c Ctx) error { return c.SendStatus(StatusUnauthorized) })
					users.Get(pattern, func(c Ctx) error { return c.SendString("users") })
					app := New(Config{StrictRouting: strict})
					app.Use(prefix, users)

					routerTestExpectStatus(t, app, MethodGet, StatusUnauthorized, mounted, mounted+"/", mounted+"/7")
					routerTestExpect(t, app, "/other", StatusNotFound)
				})
			}
		}
	}
}

func Test_App_Mount_RootWildcardKeepsTrailingSlash(t *testing.T) {
	t.Parallel()
	mounts := map[string]func(app, sub *App){
		"mount":        func(app, sub *App) { app.Use("/", sub) },
		"group mount":  func(app, sub *App) { app.Group("/").Use(sub) },
		"nested mount": func(app, sub *App) { app.Use(New().Use(sub)) },
		"domain mount": func(app, sub *App) { app.Domain("example.com").Use(sub) },
	}
	for name, mount := range mounts {
		for _, pattern := range []string{"/*", "*"} {
			t.Run(name+" "+pattern, func(t *testing.T) {
				t.Parallel()
				handler := func(c Ctx) error { return c.SendString(c.Params("*")) }
				direct := New()
				direct.Get(pattern, handler)
				sub := New()
				sub.Get(pattern, handler)
				app := New()
				mount(app, sub)

				for target, want := range map[string]string{"/": "", "/docs": "docs", "/docs/": "docs/", "/docs/Guide/": "docs/Guide/"} {
					apptest.ExpectBody(t, direct, target, StatusOK, want)
					apptest.ExpectBody(t, app, target, StatusOK, want)
				}
			})
		}
	}
}

// Test_Mount_RegexHandlerMayCallTheParent checks that the RegexHandler of a mounted app runs outside the parent's
// router lock when the parent expands the mount, so it may call GetRoutes or RegisterCustomConstraint on it.
func Test_Mount_RegexHandlerMayCallTheParent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, prefix string
		nested       bool
	}{
		{name: "plain mount", prefix: "/api"},
		{name: "regex in the prefix", prefix: "/:v<regex(^v[0-9]$)>"},
		{name: "nested mount", prefix: "/api", nested: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parent := New()
			var calls atomic.Int32
			handler := func(pattern string) *regexp.Regexp {
				if calls.Add(1) > 2 { // the child's own registration compiles first; later calls come from the parent
					_ = parent.GetRoutes() // the call must not block
					parent.RegisterCustomConstraint(&customConstraint{})
				}
				return regexp.MustCompile(pattern)
			}
			child := New(Config{RegexHandler: handler})
			child.Get("/items/:id<regex(^[0-9]+$)>", func(c Ctx) error { return c.SendString(c.Params("id")) })
			if tc.nested {
				middle := New(Config{RegexHandler: handler})
				middle.Use("/mid", child)
				parent.Use(tc.prefix, middle)
			} else {
				parent.Use(tc.prefix, child)
			}
			base := strings.Replace(tc.prefix, "/:v<regex(^v[0-9]$)>", "/v1", 1)
			if tc.nested {
				base += "/mid"
			}
			apptest.Bounded(t, boundedTimeout, "starting the parent", func() {
				apptest.ExpectBody(t, parent, base+"/items/42", StatusOK, "42")
			})
			apptest.Expect(t, parent, base+"/items/x", StatusNotFound)
			require.Positive(t, calls.Load())
			for _, route := range parent.GetRoutes(true) {
				for _, constraints := range route.routeParser.constraints {
					for _, c := range constraints {
						if c.Name == ConstraintRegex {
							require.NotNil(t, c.RegexCompiler, "the deprecated field is still set for %s", route.Path)
						}
					}
				}
			}
		})
	}
}

func Test_Mount_DeferredRegexHandlerPanicFailsTheStart(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	child := New(Config{RegexHandler: func(pattern string) *regexp.Regexp {
		if calls.Add(1) > 2 {
			panic("bad pattern " + pattern)
		}
		return regexp.MustCompile(pattern)
	}})
	child.Get("/:id<regex(^[0-9]+$)>", testEmptyHandler)
	parent := New()
	parent.Use("/api", child)
	require.PanicsWithValue(t, "bad pattern ^[0-9]+$", func() { parent.startupProcess() })
	require.PanicsWithValue(t, "bad pattern ^[0-9]+$", func() { parent.startupProcess() }, "the next start fails on it again")
	stub := &deferredConstraint{handler: child.config.RegexHandler, pattern: "x"}
	require.Panics(t, func() { stub.MatchString("x") })
	require.Panics(t, func() { stub.MatchString("x") }, "the panic is kept for every later use")
}

func Test_Mount_DomainRegexHandlerMayCallTheParent(t *testing.T) {
	t.Parallel()
	parent := New()
	child := New(Config{RegexHandler: func(pattern string) *regexp.Regexp {
		_ = parent.GetRoutes() // the call must not block
		return regexp.MustCompile(pattern)
	}})
	child.Get("/items/:id<regex(^[0-9]+$)>", func(c Ctx) error { return c.SendString(c.Params("id")) })
	parent.Domain("api.example.com").Use("/v1", child)
	apptest.Bounded(t, boundedTimeout, "starting the parent", func() {
		apptest.ExpectBody(t, parent, apptest.Req(MethodGet, "/v1/items/42", apptest.WithHost("api.example.com")), StatusOK, "42")
	})
	apptest.Expect(t, parent, apptest.Req(MethodGet, "/v1/items/x", apptest.WithHost("api.example.com")), StatusNotFound)
}

func Test_Mount_StartupConcurrentSubAppDocHelpers(t *testing.T) {
	t.Parallel()
	sub := New()
	sub.Get("/x", testHandlerOK)

	app := New()
	app.Use("/api", sub)

	workUntilCleanup(t, func(i int) { annotate(t, sub.Get(fmt.Sprintf("/x%d", i), testHandlerOK), "ok") })

	apptest.Expect(t, app, "/api/x", StatusOK)
}

// workUntilCleanup calls work with 0, 1, 2, ... on another goroutine until the test ends, even when it fails,
// and then waits a bounded time for the goroutine to stop.
func workUntilCleanup(t *testing.T, work func(i int)) {
	t.Helper()
	stop, done := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		apptest.Recv(t, done, boundedTimeout, "the worker goroutine did not stop")
	})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			work(i)
		}
	}()
}

func Test_Mount_StartupConcurrentWithNestedSubApp(t *testing.T) {
	t.Parallel()
	inner := New()
	inner.Get("/leaf", testHandlerOK)
	sub := New()
	sub.Get("/x", testHandlerOK)
	sub.Use("/inner", inner)

	app := New()
	app.Use("/api", sub)

	workUntilCleanup(t, func(i int) {
		annotate(t, sub.Get(fmt.Sprintf("/y%d", i), testHandlerOK), "ok")
		_ = sub.GetRoutes()
	})

	apptest.Bounded(t, boundedTimeout, "startup with a nested mount", func() {
		resp, err := app.Test(httptest.NewRequest(MethodGet, "/api/inner/leaf", http.NoBody))
		if assert.NoError(t, err) {
			assert.Equal(t, StatusOK, resp.StatusCode)
		}
	})
}

func Test_Mount_DomainPrefixRegexHandlerMayCallTheApp(t *testing.T) {
	t.Parallel()
	for _, nested := range []bool{false, true} {
		t.Run(fmt.Sprintf("nested=%v", nested), func(t *testing.T) {
			t.Parallel()
			// Every app's RegexHandler calls GetRoutes on the apps, while each parses a domain mount's path.
			var apps []*App
			handler := func(pattern string) *regexp.Regexp {
				for _, app := range apps {
					_ = app.GetRoutes() // the call must not block
				}
				return regexp.MustCompile(pattern)
			}
			parent, middle, child := New(Config{RegexHandler: handler}), New(Config{RegexHandler: handler}), New()
			apps = []*App{parent, middle}
			child.Get("/x", func(c Ctx) error { return c.SendString(c.Params("v")) })
			path := "/v1/x"
			apptest.Bounded(t, boundedTimeout, "registering and starting", func() {
				if nested {
					middle.Domain("api.example.com").Use("/:v<regex(^v[0-9]$)>", child)
					parent.Use("/api", middle)
					path = "/api/v1/x"
				} else {
					parent.Domain("api.example.com").Use("/:v<regex(^v[0-9]$)>", child)
				}
				apptest.Expect(t, parent, apptest.Req(MethodGet, path, apptest.WithHost("api.example.com")), StatusOK)
			})
			apptest.Expect(t, parent, apptest.Req(MethodGet, strings.Replace(path, "v1", "x1", 1), apptest.WithHost("api.example.com")), StatusNotFound)
		})
	}
}

// lockProbeConstraint is a custom constraint whose Analyze calls a locking method of an app, and rejects "bad".
type lockProbeConstraint struct {
	app *atomic.Pointer[App]
}

func (lockProbeConstraint) Name() string { return "probe" }

func (lockProbeConstraint) Execute(param string, args ...string) bool {
	return len(args) == 1 && strings.HasPrefix(param, args[0])
}

func (p lockProbeConstraint) Analyze(args []string) ([]any, error) {
	if app := p.app.Load(); app != nil {
		_ = app.GetRoutes() // the call must not block
	}
	if len(args) == 1 && args[0] == "bad" {
		return nil, errors.New("bad argument")
	}
	return nil, nil
}

func Test_Mount_CustomConstraintAnalyzeMayCallTheParent(t *testing.T) {
	t.Parallel()
	var target atomic.Pointer[App]
	child := New()
	child.RegisterCustomConstraint(lockProbeConstraint{app: &target})
	child.Get("/items/:id<probe(a)>", func(c Ctx) error { return c.SendString(c.Params("id")) })
	child.Get("/other/:id<probe(bad)>", func(c Ctx) error { return c.SendString("other") })
	parent := New()
	target.Store(parent)
	parent.Use("/api", child)
	apptest.Bounded(t, boundedTimeout, "starting the parent", func() {
		apptest.ExpectBody(t, parent, "/api/items/abc", StatusOK, "abc")
	})
	apptest.Expect(t, parent, "/api/items/xyz", StatusNotFound)

	// A failing Analyze leaves the constraint as it is at registration, on the child itself.
	direct := apptest.Do(t, child, "/other/bad1")
	apptest.Expect(t, parent, "/api/other/bad1", direct.StatusCode)
}

func Test_Mount_ConcurrentFirstStartsSettleTheConstraints(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	child := New(Config{RegexHandler: func(pattern string) *regexp.Regexp {
		if calls.Add(1) > 2 {
			time.Sleep(20 * time.Millisecond) // the parent's compile, after its lock is released: a window for the other start
		}
		return regexp.MustCompile(pattern)
	}})
	child.Get("/:id<regex(^[0-9]+$)>", testEmptyHandler)
	parent := New()
	parent.Use("/api", child)

	// unsettled reports whether a route still holds a constraint waiting for its deferred compile.
	unsettled := func() bool {
		parent.mutex.Lock()
		defer parent.mutex.Unlock()
		for _, routes := range parent.stack {
			for _, route := range routes {
				for _, constraints := range route.routeParser.constraints {
					for _, c := range constraints {
						if len(c.typedData) > 0 {
							if _, deferred := c.typedData[0].(*deferredConstraint); deferred {
								return true
							}
						}
					}
				}
			}
		}
		return false
	}
	results := make(chan bool, 2)
	for range 2 {
		go func() {
			parent.startupProcess()
			results <- unsettled()
		}()
	}
	for range 2 {
		require.False(t, apptest.Recv(t, results, boundedTimeout, "a start"), "a start returned before the constraints were settled")
	}
	apptest.Expect(t, parent, "/api/7", StatusOK)
}

func Test_Group_Mount_SelfPanics(t *testing.T) {
	t.Parallel()
	app := New()
	require.PanicsWithValue(t, "fiber: an app cannot be mounted onto itself", func() {
		app.Group("/api").Use("/sub", app)
	})
}

// Test_Mount_StartedTogether pins, under the race detector, that apps which take in the mounts of one app may do so at
// the same time, and while that app starts by itself.
func Test_Mount_StartedTogether(t *testing.T) {
	t.Parallel()
	for range 20 {
		leaf, shared := New(), New()
		leaf.Get("/", func(c Ctx) error { return c.SendString("leaf") })
		mid := New()
		mid.Use("/leaf", leaf)
		mid.Domain("example.com").Use("/host", leaf)
		shared.Use("/mid", mid)
		first, second := New(), New()
		first.Use("/shared", shared)
		second.Domain("example.com").Use("/other", New())

		var wg sync.WaitGroup
		for _, app := range []*App{mid, shared, first} {
			wg.Go(func() { app.Handler() })
		}
		wg.Go(func() {
			second.Use("/shared", shared)
			second.Handler()
		})
		wg.Wait()

		for app, path := range map[*App]string{mid: "/leaf", shared: "/mid/leaf", first: "/shared/mid/leaf", second: "/shared/mid/leaf"} {
			resp, err := app.Test(httptest.NewRequest(MethodGet, path, http.NoBody))
			require.NoError(t, err)
			require.Equal(t, StatusOK, resp.StatusCode, path)
		}
	}
}

func Test_Mount_CyclePanicsAtStart(t *testing.T) {
	t.Parallel()
	const msg = "fiber: an app cannot be mounted inside an app it mounts"

	t.Run("two apps starting together", func(t *testing.T) {
		t.Parallel()
		a, b := New(), New()
		a.Use("/b", b)
		b.Use("/a", a)
		var wg sync.WaitGroup
		for _, app := range []*App{a, b} {
			wg.Go(func() { assert.PanicsWithValue(t, msg, app.startupProcess) })
		}
		wg.Wait()
	})

	t.Run("two apps", func(t *testing.T) {
		t.Parallel()
		a, b := New(), New()
		a.Use("/b", b)
		b.Use("/a", a)
		require.PanicsWithValue(t, msg, a.startupProcess)
	})

	t.Run("through groups", func(t *testing.T) {
		t.Parallel()
		a, b := New(), New()
		a.Group("/x").Use("/b", b)
		b.Group("/y").Use("/a", a)
		require.PanicsWithValue(t, msg, a.startupProcess)
	})

	t.Run("closed by a mount the lists do not show yet", func(t *testing.T) {
		t.Parallel()
		a, b, c := New(), New(), New()
		b.Use("/c", c)
		c.Use("/a", a)
		a.Use("/b", b)
		require.PanicsWithValue(t, msg, a.startupProcess)
	})

	t.Run("below the app that starts", func(t *testing.T) {
		t.Parallel()
		root, a, b := New(), New(), New()
		a.Use("/b", b)
		b.Use("/a", a)
		root.Use("/a", a)
		require.PanicsWithValue(t, msg, root.startupProcess)
	})

	t.Run("through a prefix mounted over", func(t *testing.T) {
		t.Parallel()
		a, b, c := New(), New(), New()
		a.Use("/b", b)
		b.Use("/a", a)
		a.Use("/b", c)
		require.PanicsWithValue(t, msg, a.startupProcess)
		// The locks the panic unwound through were released.
		require.PanicsWithValue(t, msg, a.startupProcess)

		root := New()
		root.Use("/a", a)
		require.PanicsWithValue(t, msg, root.startupProcess)
	})
}

func Test_Mount_SharedAppStarts(t *testing.T) {
	t.Parallel()
	shared := New()
	shared.Get("/ping", testEmptyHandler)
	left, right := New(), New()
	left.Use("/shared", shared)
	right.Use("/shared", shared)

	app := New()
	app.Use("/left", left)
	app.Use("/right", right)
	app.Use("/again", left)

	for _, path := range []string{"/left/shared/ping", "/right/shared/ping", "/again/shared/ping"} {
		apptest.Expect(t, app, path, StatusOK)
	}
}

// Test_Mount_SharedAppMergesApart verifies that a handler one app registers at the path of a shared sub-app's route
// stays out of its copy of that route, and of the copy of another app.
func Test_Mount_SharedAppMergesApart(t *testing.T) {
	t.Parallel()
	const host = "api.example.com"
	onApp := func(app *App) Router { return app }
	onDomain := func(app *App) Router { return app.Domain(host) }

	for _, tc := range []struct {
		register, mount, merge func(app *App) Router
		name                   string
	}{
		{name: "plain mount", register: onApp, mount: onApp, merge: onApp},
		{name: "plain mount of Domain routes", register: onDomain, mount: onApp, merge: onDomain},
		{name: "Domain mount", register: onApp, mount: onDomain, merge: onDomain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sub := New()
			for range 3 {
				tc.register(sub).Get("/p", func(c Ctx) error { return c.Next() })
			}

			one, two := New(), New()
			for _, app := range []*App{one, two} {
				tc.mount(app).Use(sub)
				app.Handler()
			}
			guard := func(c Ctx) error { return c.SendStatus(StatusForbidden) }
			open := func(c Ctx) error { return c.SendStatus(StatusOK) }
			tc.merge(one).Get("/p", guard)
			tc.merge(two).Get("/p", open)

			apptest.Expect(t, one, apptest.Req(MethodGet, "/p", apptest.WithHost(host)), StatusForbidden)
			apptest.Expect(t, two, apptest.Req(MethodGet, "/p", apptest.WithHost(host)), StatusOK)

			routes := one.stack[one.methodInt(MethodGet)]
			require.Len(t, routes, 2)
			require.Len(t, routes[0].InnerHandlers(), 3)
			inner := routes[1].InnerHandlers()
			require.Len(t, inner, 1)
			require.Equal(t, handlerPointer(guard), handlerPointer(inner[0]))
		})
	}
}

// Test_App_Mount_ParentRouteAfterStart verifies that a route an app registers at the path of a mounted route runs as
// its own, also after the start put the mounted routes in its stack: it was merged into the mounted one then.
func Test_App_Mount_ParentRouteAfterStart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		handler Handler
		name    string
		want    string
	}{
		{name: "MountPath", handler: func(c Ctx) error { return c.SendString(c.MountPath()) }},
		// Not the settings of the app the mounted route is in, but of the one mounted last at the path.
		{name: "ErrorHandler", want: "b", handler: domainTestBoom},
		{name: "Views", want: "b", handler: func(c Ctx) error { return c.Render("page", nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, started := range []bool{false, true} {
				app, a := New(), sharedPathApp("a")
				a.Post("/x", func(c Ctx) error { return c.Next() })
				app.Use("/api", a)
				app.Use("/api", sharedPathApp("b"))
				if started {
					app.startupProcess()
				}
				app.Post("/api/x", tc.handler)
				resp := apptest.Do(t, app, apptest.Req(MethodPost, "/api/x"))
				require.Equal(t, tc.want, apptest.Body(t, resp), "started: %t", started)
			}
		})
	}
}

// The leading slash of a mount prefix is optional, so leaving it out changes neither the sub-app that answers nor the
// mount path that sub-app reports.
func Test_App_Mount_PrefixWithoutLeadingSlash(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mount func(app, first, last *App)
		name  string
		path  string
	}{
		{name: "app", path: "/api", mount: func(app, first, last *App) {
			app.Use("/api", first)
			app.Use("api", last)
		}},
		{name: "group", path: "/api/v1", mount: func(app, first, last *App) {
			app.Use("/api/v1", first)
			app.Group("api").Use("/v1", last)
		}},
		{name: "domain", path: "/api", mount: func(app, first, last *App) {
			app.Use("/api", first)
			app.Domain("example.com").Use("api", last)
		}},
		{name: "app below a domain", path: "/api", mount: func(app, first, last *App) {
			app.Domain("example.com").Use("/", first)
			app.Use("api", last)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			newSub := func(name, views string) *App {
				return New(Config{
					Views:        domainTestEngine(t, views),
					ErrorHandler: func(c Ctx, err error) error { return c.SendString(name + ": " + err.Error()) },
				})
			}
			app, first, last := New(), newSub("first", ""), newSub("last", "testdata2")
			last.Get("/fail", func(_ Ctx) error { return errors.New("failed") })
			last.Get("/page", func(c Ctx) error { return c.Render("bruh.tmpl", Map{}) })
			last.Get("/path", func(c Ctx) error { return c.SendString(c.MountPath()) })
			tc.mount(app, first, last)

			assert.Equal(t, tc.path, last.MountPath())
			domainTestExpectBody(t, app, "example.com", tc.path+"/path", StatusOK, tc.path)
			domainTestExpectBody(t, app, "example.com", tc.path+"/fail", StatusOK, "last: failed")
			domainTestExpectBody(t, app, "example.com", tc.path+"/page", StatusOK, "<h1>I'm Bruh</h1>")
			domainTestExpectBody(t, app, "example.com", tc.path+"/missing", StatusOK, "last: Not Found")
		})
	}
}

// Test_Mount_TwiceResumesInItsOwnCopy pins that Next goes on behind the handler that changed the method in the mount that
// serves the request, not behind its copy in another mount of the same app.
func Test_Mount_TwiceResumesInItsOwnCopy(t *testing.T) {
	t.Parallel()
	var ran []string
	api := New()
	api.Use(func(c Ctx) error {
		ran = append(ran, "override")
		if c.Query("as") != "" {
			c.Method(c.Query("as"))
		}
		return c.Next()
	})
	api.Use("/item", func(c Ctx) error {
		ran = append(ran, "guard")
		return c.Next()
	})
	api.Get("/item", func(c Ctx) error { return c.SendString("get") })
	api.Delete("/item", func(c Ctx) error { return c.SendString("delete") })
	app := New()
	app.Use([]string{"/v1", "/v2"}, api)
	app.Domain("example.com").Use("/v3", api)
	handler := app.Handler()

	for _, prefix := range []string{"/v1", "/v2", "/v3"} {
		for _, methods := range [][2]string{{MethodGet, MethodDelete}, {MethodPost, MethodDelete}, {MethodHead, MethodDelete}, {MethodPost, MethodGet}} {
			fctx := routerTestRequestCtx(methods[0], "http://example.com"+prefix+"/item?as="+methods[1])
			ran = nil
			handler(fctx)
			require.Equal(t, []string{"override", "guard"}, ran, "%s %v", prefix, methods)
			require.Equal(t, strings.ToLower(methods[1]), string(fctx.Response.Body()), "%s %v", prefix, methods)
		}
	}
}

// Test_Mount_TwiceAutoHeadResumes pins the same for an automatic HEAD route, whose place is that of its GET route.
func Test_Mount_TwiceAutoHeadResumes(t *testing.T) {
	t.Parallel()
	var ran []string
	api := New()
	api.Get("/item", func(c Ctx) error {
		ran = append(ran, "override")
		c.Method(MethodGet)
		return c.Next()
	})
	api.Get("/item/", func(c Ctx) error {
		ran = append(ran, "next")
		return c.SendStatus(StatusAccepted)
	})
	api.Get("/:id", func(c Ctx) error { return c.SendStatus(StatusAccepted) })
	app := New()
	app.Use([]string{"/v1", "/v2"}, api)
	handler := app.Handler()
	for _, path := range []string{"/v1/item", "/v2/item"} {
		fctx := routerTestRequestCtx(MethodHead, path)
		ran = nil
		handler(fctx)
		require.Equal(t, StatusAccepted, fctx.Response.StatusCode(), path)
		require.Equal(t, []string{"override", "next"}, ran, path)
	}
}

// Test_Mount_SharedResumesAsSeparate pins that changing the method in an app mounted several times goes on as in a copy
// of the app of its own at each place, also if the stacks of two methods do not hold the same mounts.
func Test_Mount_SharedResumesAsSeparate(t *testing.T) {
	t.Parallel()
	newAPI := func(ran *[]string) *App {
		note := func(name string) Handler {
			return func(c Ctx) error {
				*ran = append(*ran, c.Method()+" "+name)
				if to := c.Query("as"); to != "" && name == "override" {
					c.Method(to)
				}
				return c.Next()
			}
		}
		api := New()
		api.Use(note("first"))
		api.Post("/*", note("override"))
		api.Use(note("override"))
		api.Get("/item", note("get guard"))
		api.Use("/item", note("guard"))
		api.Get("/item", func(c Ctx) error { return c.SendString("get") })
		api.Delete("/item", func(c Ctx) error { return c.SendString("delete") })
		return api
	}
	prefixes := []string{"/a", "/b", "/mid/c", "/d", "/host"}

	remove := func(prefix, method string) func(app *App) {
		return func(app *App) {
			count := len(app.stack[app.methodInt(method)])
			app.RemoveRouteFunc(func(route *Route) bool { return strings.HasPrefix(route.Path+"/", prefix+"/") }, method)
			require.Less(t, len(app.stack[app.methodInt(method)]), count)
		}
	}

	for name, change := range map[string]func(app *App){
		"as mounted":                   func(*App) {},
		"GET removed at the first":     remove("/a", MethodGet),
		"DELETE removed at the second": remove("/b", MethodDelete),
		"POST removed at the first":    remove("/a", MethodPost),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var ran []string
			build := func(next func() *App) fasthttp.RequestHandler {
				app := New()
				app.Use("/a", next())
				app.Use("/b", next())
				// An app that serves no DELETE takes that stack's copies away from this mount.
				mid := New(Config{RequestMethods: []string{MethodGet, MethodHead, MethodPost}})
				mid.Use("/c", next())
				app.Use("/mid", mid)
				app.Use("/d", next())
				app.Domain("example.com").Use("/host", next())
				app.Handler()
				change(app)
				app.RebuildTree()
				return app.Handler()
			}
			api := newAPI(&ran)
			shared := build(func() *App { return api })
			separate := build(func() *App { return newAPI(&ran) })

			serve := func(handler fasthttp.RequestHandler, method, target string) string {
				ran = nil
				fctx := routerTestRequestCtx(method, "http://example.com"+target)
				handler(fctx)
				return fmt.Sprint(fctx.Response.StatusCode(), " ", ran, " ", string(fctx.Response.Body()))
			}
			for _, prefix := range prefixes {
				for _, method := range []string{MethodGet, MethodHead, MethodPost, MethodDelete} {
					for _, to := range []string{"", MethodGet, MethodHead, MethodPost, MethodDelete} {
						target := prefix + "/item?as=" + to
						require.Equal(t, serve(separate, method, target), serve(shared, method, target), "%s %s", method, target)
					}
				}
			}
		})
	}
}

// prefixConstraint is a custom constraint that takes the values with a prefix which its Analyze has seen.
type prefixConstraint struct {
	analyze func() // runs ahead of Analyze, once armed
	known   sync.Map
	armed   atomic.Bool
}

func (*prefixConstraint) Name() string { return "prefixed" }

func (p *prefixConstraint) Analyze(args []string) ([]any, error) {
	if p.armed.CompareAndSwap(true, false) {
		p.analyze()
	}
	p.known.Store(args[0], true)
	return nil, nil
}

func (p *prefixConstraint) Execute(value string, args ...string) bool {
	_, known := p.known.Load(args[0])
	return known && strings.HasPrefix(value, args[0])
}

// reachedConstraint matches every value and tells the test that a request got to it.
type reachedConstraint struct{ reached chan struct{} }

func (*reachedConstraint) Name() string { return "reached" }

func (r *reachedConstraint) Execute(string, ...string) bool {
	select {
	case r.reached <- struct{}{}:
	default:
	}
	return true
}

// Test_Mount_ConstraintSettlesBeforeItsFirstUse pins that an app which serves by itself while the app it is mounted on
// starts does not pass over middleware whose custom constraint the other one has yet to analyze.
func Test_Mount_ConstraintSettlesBeforeItsFirstUse(t *testing.T) {
	t.Parallel()
	setup := func(analyze func(api *App), reached chan struct{}) (site, api *App) { //nolint:nonamedreturns // two apps of one type
		records := New()
		records.Use("/:id<reached;prefixed(staff)>", func(c Ctx) error { return c.SendStatus(StatusUnauthorized) })
		records.Get("/:id", func(c Ctx) error { return c.SendString("record") })
		api = New()
		api.RegisterCustomConstraint(&reachedConstraint{reached: reached})
		constraint := &prefixConstraint{analyze: func() { analyze(api) }}
		constraint.armed.Store(true)
		api.RegisterCustomConstraint(constraint)
		api.Use("/records", records)
		site = New()
		site.Use("/api", api)
		return site, api
	}
	status := func(app *App, path string) int {
		fctx := routerTestRequestCtx(MethodGet, path)
		app.Handler()(fctx)
		return fctx.Response.StatusCode()
	}

	t.Run("a request waits", func(t *testing.T) {
		t.Parallel()
		analyzing, goOn, reached := make(chan struct{}), make(chan struct{}), make(chan struct{}, 1)
		site, api := setup(func(*App) {
			close(analyzing)
			<-goOn
		}, reached)
		var wg sync.WaitGroup
		wg.Go(func() { site.Handler() })
		<-analyzing
		handler := api.Handler() // the start does not wait
		answered := make(chan int, 1)
		wg.Go(func() {
			fctx := routerTestRequestCtx(MethodGet, "/records/staff-1")
			handler(fctx)
			answered <- fctx.Response.StatusCode()
		})
		apptest.Recv(t, reached, boundedTimeout)
		select {
		case got := <-answered:
			answered <- got
		case <-time.After(100 * time.Millisecond): // it waits
		}
		close(goOn)
		wg.Wait()
		require.Equal(t, StatusUnauthorized, <-answered)
		require.Equal(t, StatusUnauthorized, status(site, "/api/records/staff-1"))
		require.Equal(t, StatusOK, status(api, "/records/public-1"))
	})

	t.Run("Analyze may start the mounted app", func(t *testing.T) {
		t.Parallel()
		site, api := setup(func(api *App) { api.Handler() }, nil)
		apptest.Bounded(t, boundedTimeout, "the start", func() { site.Handler() })
		require.Equal(t, StatusUnauthorized, status(api, "/records/staff-1"))
	})
}
