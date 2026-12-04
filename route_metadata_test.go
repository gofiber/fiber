package fiber

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3/internal/apptest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

func testHandlerOK(c Ctx) error { return c.SendStatus(StatusOK) }

func routesFor(app *App, path string) map[string]Route {
	out := make(map[string]Route)
	routes := app.GetRoutes()
	for i := range routes {
		if routes[i].Path == path && !routes[i].IsMiddleware() {
			out[routes[i].Method] = routes[i]
		}
	}
	return out
}

// boundedTimeout is how long apptest.Bounded waits before calling a deadlock.
const boundedTimeout = 10 * time.Second

func Test_Shutdown_WithInflightGetRoutes(t *testing.T) {
	t.Parallel()
	app := New()

	started := make(chan struct{})
	proceed := make(chan struct{})
	var once sync.Once
	app.Get("/routes", func(c Ctx) error {
		once.Do(func() { close(started) })
		<-proceed
		return c.SendString(strconv.Itoa(len(c.App().GetRoutes())))
	})

	ln := fasthttputil.NewInmemoryListener()
	go func() {
		assert.NoError(t, app.Listener(ln, ListenConfig{DisableStartupMessage: true}))
	}()

	conn, err := ln.Dial()
	require.NoError(t, err)
	defer func() { assert.NoError(t, conn.Close()) }()
	_, err = conn.Write([]byte("GET /routes HTTP/1.1\r\nHost: example.com\r\n\r\n"))
	require.NoError(t, err)

	apptest.Recv(t, started, boundedTimeout, "the request never reached the handler")

	shuttingDown := make(chan struct{})
	app.Hooks().OnPreShutdown(func() error { close(shuttingDown); return nil })
	done := make(chan error, 1)
	go func() { done <- app.Shutdown() }()

	// Shutdown is now running while the handler is still in flight.
	apptest.Recv(t, shuttingDown, boundedTimeout, "shutdown never started")
	close(proceed)
	require.NoError(t, apptest.Recv(t, done, boundedTimeout, "shutdown deadlocked on in-flight GetRoutes call"))
}

func Test_Hooks_MayCallLockingAppMethods(t *testing.T) {
	t.Parallel()
	app := New()

	var onRouteSaw, onNameSaw int
	app.Hooks().OnRoute(func(Route) error {
		onRouteSaw = len(app.GetRoutes())
		return nil
	})
	app.Hooks().OnName(func(Route) error {
		onNameSaw = len(app.GetRoutes())
		return nil
	})

	apptest.Bounded(t, boundedTimeout, "route registration with hooks that call GetRoutes", func() {
		app.Get("/x", testHandlerOK).Name("x")
	})
	require.Equal(t, 1, onRouteSaw, "the hook saw the one registered route")
	require.Equal(t, 1, onNameSaw)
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

func Test_Hooks_OutsideRouterLock(t *testing.T) {
	t.Parallel()
	t.Run("OnGroupName", func(t *testing.T) {
		t.Parallel()
		app := New()
		app.Hooks().OnGroupName(func(Group) error { _ = app.GetRoutes(); return nil })
		apptest.Bounded(t, boundedTimeout, "OnGroupName", func() { app.Group("/x").Name("grp") })
	})

	t.Run("OnMountThroughDomain", func(t *testing.T) {
		t.Parallel()
		app := New()
		sub := New()
		sub.Get("/a", testHandlerOK)
		sub.Hooks().OnMount(func(*App) error { _ = sub.GetRoutes(); return nil })
		apptest.Bounded(t, boundedTimeout, "OnMount", func() { app.Domain("api.example.com").Use("/s", sub) })
	})

	t.Run("OnPreShutdown", func(t *testing.T) {
		t.Parallel()
		app := New()
		app.Get("/a", testHandlerOK)
		app.Hooks().OnPreShutdown(func() error { _ = app.GetRoutes(); return nil })

		listening := make(chan struct{})
		app.Hooks().OnListen(func(ListenData) error { close(listening); return nil })
		ln := fasthttputil.NewInmemoryListener()
		go func() {
			if err := app.Listener(ln, ListenConfig{DisableStartupMessage: true}); err != nil {
				panic(err)
			}
		}()
		<-listening
		apptest.Bounded(t, boundedTimeout, "OnPreShutdown", func() { require.NoError(t, app.Shutdown()) })
	})
}

func Test_RemoveRoute_HandlerCountPerDomain(t *testing.T) {
	t.Parallel()
	app := New()
	app.Domain("a.example").Use("/x", func(c Ctx) error { return c.Next() })
	app.Domain("b.example").Use("/x", func(c Ctx) error { return c.Next() })
	require.Equal(t, uint32(2), app.HandlersCount())

	app.RemoveRoute("/x")
	require.Equal(t, uint32(0), app.HandlersCount())
}

func findRoute(t *testing.T, app *App, method, path string) Route {
	t.Helper()
	routes := app.GetRoutes()
	for i := range routes {
		if routes[i].Method == method && routes[i].Path == path {
			return routes[i]
		}
	}
	require.Failf(t, "route not found", "%s %s", method, path)
	return Route{}
}

func Test_Name_ReachesAutoHeadTwin(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/a", testHandlerOK)
	apptest.Do(t, app, "/a")

	app.Name("users")
	require.Equal(t, "users", findRoute(t, app, MethodGet, "/a").Name)
	require.Equal(t, "users", findRoute(t, app, MethodHead, "/a").Name)

	grp := app.Group("/g")
	grp.Get("/b", testHandlerOK)
	apptest.Do(t, app, "/g/b")
	grp.Name("things")
	require.Equal(t, "things", findRoute(t, app, MethodHead, "/g/b").Name)
}

func Test_Name_NoHookForMountPlaceholder(t *testing.T) {
	t.Parallel()
	app := New()
	var fired []string
	app.Hooks().OnName(func(r Route) error {
		fired = append(fired, r.Method+" "+r.Path+" "+r.Name)
		return nil
	})
	app.Get("/a", testHandlerOK)
	app.Use("/sub", New()).Name("sub")

	require.Empty(t, fired)
	require.Empty(t, findRoute(t, app, MethodGet, "/a").Name)

	app.Get("/c", testHandlerOK).Name("c")
	require.Equal(t, []string{"GET /c c"}, fired)
}

func Test_LockingLookups_FromCallbacks(t *testing.T) {
	t.Parallel()
	t.Run("RemoveRouteFunc matcher", func(t *testing.T) {
		t.Parallel()
		app := New()
		app.Get("/old", testHandlerOK).Name("old")
		app.Get("/keep", testHandlerOK)

		apptest.Bounded(t, boundedTimeout, "RemoveRouteFunc with a matcher that calls GetRoute", func() {
			app.RemoveRouteFunc(func(r *Route) bool { return r.Path == app.GetRoute("old").Path })
		})
		require.Len(t, app.GetRoutes(true), 1)
	})

	t.Run("sub-app OnRoute hook during parent startup", func(t *testing.T) {
		t.Parallel()
		parent := New()
		sub := New()
		sub.Get("/x", testHandlerOK)
		var seen int
		sub.Hooks().OnRoute(func(Route) error {
			seen = len(parent.GetRoutes())
			return nil
		})
		parent.Use("/api", sub)

		apptest.Bounded(t, boundedTimeout, "startup with a sub-app hook that calls the parent's GetRoutes", func() {
			resp, err := parent.Test(httptest.NewRequest(MethodHead, "/api/x", http.NoBody))
			if assert.NoError(t, err) {
				assert.Equal(t, StatusOK, resp.StatusCode)
			}
		})
		require.Positive(t, seen)
	})
}

func Test_NamedRoute_SharesSnapshotForURLs(t *testing.T) {
	t.Parallel()
	app := New()
	annotate(t, app.Get("/users/:id", testHandlerOK).Name("user"), "user")

	route := app.namedRoute("user")
	require.NotNil(t, route)
	require.Equal(t, "/users/:id", route.Path)
	require.Equal(t, "user", annotationOf(route))
	require.Nil(t, app.namedRoute("missing"))

	app.Get("/go", func(c Ctx) error { return c.Redirect().Route("user", RedirectConfig{Params: Map{"id": "7"}}) })
	resp := apptest.Do(t, app, "/go")
	require.Equal(t, "/users/7", resp.Header.Get(HeaderLocation))
}

func Test_RemoveRouteFunc_MatchesAgainstSnapshot(t *testing.T) {
	t.Parallel()
	app := New()
	annotate(t, app.Get("/a", testHandlerOK).Name("keep"), "original")

	app.RemoveRouteFunc(func(r *Route) bool {
		r.annotations = nil
		r.Name = "renamed"
		return false
	})

	route := findRoute(t, app, MethodGet, "/a")
	require.Equal(t, "original", annotationOf(&route))
	require.Equal(t, "keep", route.Name)
}

func Test_AutoHeadPrune_IsDomainScoped(t *testing.T) {
	t.Parallel()
	app := New()
	app.Domain("a.example").Get("/x", testHandlerOK)
	app.Domain("b.example").Get("/x", testHandlerOK)
	app.RebuildTree()

	app.Domain("a.example").Head("/x", testHandlerOK)
	app.RebuildTree()

	twins := map[string]int{}
	explicit := map[string]int{}
	for _, route := range app.stack[app.methodInt(MethodHead)] {
		if route.path != "/x" {
			continue
		}
		if route.IsAutoHead() {
			twins[firstOrEmpty(route.Domains())]++
			continue
		}
		explicit[firstOrEmpty(route.Domains())]++
	}
	require.Equal(t, map[string]int{"b.example": 1}, twins)
	require.Equal(t, map[string]int{"a.example": 1}, explicit)
}

func Test_Domain_UseRejectsInvalidHandler(t *testing.T) {
	t.Parallel()
	require.Panics(t, func() { New().Domain("api.example.com").Use(12345) })
}

const benchRouteCount = 100

func benchRoutes(b *testing.B) *App {
	b.Helper()
	app := New()
	for i := range benchRouteCount {
		path := "/bench/" + strconv.Itoa(i) + "/:id"
		route := app.Get(path, testHandlerOK).Name("bench" + strconv.Itoa(i))
		if i%4 == 0 {
			annotate(b, route, "summary")
		}
	}
	return app
}

func Benchmark_App_GetRoute_Undocumented(b *testing.B) {
	app := benchRoutes(b)
	b.ReportAllocs()

	var route Route
	for b.Loop() {
		route = app.GetRoute("bench99")
	}
	require.Equal(b, "/bench/99/:id", route.Path)
}

func Benchmark_App_GetRoute_Documented(b *testing.B) {
	app := benchRoutes(b)
	b.ReportAllocs()

	var route Route
	for b.Loop() {
		route = app.GetRoute("bench96")
	}
	require.Equal(b, "summary", annotationOf(&route))
}

func Benchmark_App_GetRoutes(b *testing.B) {
	app := benchRoutes(b)
	b.ReportAllocs()

	var routes []Route
	for b.Loop() {
		routes = app.GetRoutes(true)
	}
	require.NotEmpty(b, routes)
}

func Benchmark_App_namedRoute(b *testing.B) {
	app := benchRoutes(b)
	b.ReportAllocs()

	var route *Route
	for b.Loop() {
		route = app.namedRoute("bench96")
	}
	require.Equal(b, "/bench/96/:id", route.Path)
}

func Benchmark_Route_Domain_Dispatch(b *testing.B) {
	app := New()
	app.Domain("api.example").Get("/x", func(c Ctx) error { return c.SendStatus(StatusNoContent) })
	app.startupProcess()
	h := app.Handler()
	b.ReportAllocs()

	fctx := &fasthttp.RequestCtx{}
	fctx.Request.Header.SetMethod(MethodGet)
	fctx.Request.SetRequestURI("/x")
	fctx.Request.Header.SetHost("api.example")

	for b.Loop() {
		h(fctx)
	}
	require.Equal(b, StatusNoContent, fctx.Response.StatusCode())
}

// scanNamedRoute is the linear-scan reference the name index must agree with.
func scanNamedRoute(app *App, name string) (Route, bool) {
	app.mutex.Lock()
	defer app.mutex.Unlock()
	for _, routes := range app.stack {
		for _, route := range routes {
			if route.Name == name {
				var found Route
				app.copyRouteInto(&found, route)
				return found, true
			}
		}
	}
	return Route{}, false
}

func requireNamedRoutesMatchScan(t *testing.T, app *App, names []string) {
	t.Helper()
	for _, name := range names {
		want, ok := scanNamedRoute(app, name)
		got := app.GetRoute(name)
		require.Equal(t, want.Path, got.Path, "name %q", name)
		require.Equal(t, want.Method, got.Method, "name %q", name)
		require.Equal(t, want.Name, got.Name, "name %q", name)
		require.Equal(t, annotationOf(&want), annotationOf(&got), "name %q", name)
		if !ok {
			require.Empty(t, got.Path, "name %q", name)
		}
		if ok {
			require.Equal(t, want.Path, app.namedRoute(name).Path, "name %q", name)
		} else {
			require.Nil(t, app.namedRoute(name), "name %q", name)
		}
	}
}

func Test_NamedRouteIndex_TracksTableChanges(t *testing.T) {
	t.Parallel()
	app := New()
	names := []string{"", "a", "b", "c", "renamed", "grouped.x", "missing"}
	h := func(c Ctx) error { return c.SendStatus(StatusOK) }

	app.Get("/a", h).Name("a")
	annotate(t, app.Get("/b", h).Name("b"), "first b")
	requireNamedRoutesMatchScan(t, app, names)

	// Same name twice: the earlier route in stack order wins.
	app.Post("/b2", h).Name("b")
	requireNamedRoutesMatchScan(t, app, names)

	app.Get("/c", h).Name("c")
	require.Equal(t, "/c", app.GetRoute("c").Path)
	app.Name("renamed")
	requireNamedRoutesMatchScan(t, app, names)
	annotated := app.Get("/a2", h).Name("a2")
	got := app.GetRoute("a2")
	require.Empty(t, annotationOf(&got))
	annotate(t, annotated, "annotated after index")
	requireNamedRoutesMatchScan(t, app, append(names, "a2"))
	got = app.GetRoute("a2")
	require.Equal(t, "annotated after index", annotationOf(&got))

	g := app.Group("/g").Name("grouped.")
	g.Get("/x", h).Name("x")
	requireNamedRoutesMatchScan(t, app, names)
	require.Equal(t, "/g/x", app.GetRoute("grouped.x").Path)

	app.RemoveRouteByName("b", MethodGet)
	requireNamedRoutesMatchScan(t, app, names)
	app.RemoveRoute("/a", MethodGet)
	requireNamedRoutesMatchScan(t, app, names)
	app.RemoveRouteFunc(func(r *Route) bool { return r.Name == "c" })
	requireNamedRoutesMatchScan(t, app, names)
	require.Empty(t, app.GetRoute("c").Path)

	apptest.Do(t, app, "/g/x")
	app.Get("/late", h).Name("late")
	require.Equal(t, "/late", app.GetRoute("late").Path)
}

func Test_NamedRouteIndex_ReturnsIndependentCopies(t *testing.T) {
	t.Parallel()
	app := New()
	annotate(t, app.Get("/a", func(Ctx) error { return nil }).Name("a"), "s")

	got := app.GetRoute("a")
	got.annotations = nil
	got.Path = "/changed"
	fresh := app.GetRoute("a")
	require.Equal(t, "s", annotationOf(&fresh))
	require.Equal(t, "/a", fresh.Path)
}

func Test_NamedRouteIndex_ConcurrentWithRegistration(t *testing.T) {
	t.Parallel()
	app := New()
	h := func(Ctx) error { return nil }
	app.Get("/base", h).Name("base")

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 200 {
				if app.GetRoute("base").Path != "/base" || app.namedRoute("base").Path != "/base" {
					t.Error("base route lost")
					return
				}
			}
		})
	}
	for i := range 50 {
		annotate(t, app.Get("/r"+strconv.Itoa(i), h).Name("r"+strconv.Itoa(i)), "x")
	}
	wg.Wait()
	for i := range 50 {
		require.Equal(t, "/r"+strconv.Itoa(i), app.GetRoute("r"+strconv.Itoa(i)).Path)
	}
}

func Benchmark_Ctx_GetRouteURL(b *testing.B) {
	app := New()
	c := app.AcquireCtx(&fasthttp.RequestCtx{}).(*DefaultCtx) //nolint:errcheck,forcetypeassert // not needed
	app.Get("/user/:name", testHandlerOK).Name("User")
	b.ReportAllocs()

	var location string
	var err error
	for b.Loop() {
		location, err = c.GetRouteURL("User", Map{"name": "fiber"})
	}
	require.NoError(b, err)
	require.Equal(b, "/user/fiber", location)
}

func Test_NamedRouteIndex_SmallAndLargeTables(t *testing.T) {
	t.Parallel()
	for _, count := range []int{1, smallIndexMax, smallIndexMax + 1, 40} {
		app := New()
		for i := range count {
			app.Get("/r"+strconv.Itoa(i), testHandlerOK).Name("n" + strconv.Itoa(i))
		}
		for i := range count {
			require.Equal(t, "/r"+strconv.Itoa(i), app.namedRoute("n"+strconv.Itoa(i)).Path, "count %d", count)
		}
		require.Nil(t, app.namedRoute("absent"), "count %d", count)
	}
}

func Test_NamedRouteIndex_SmallScanKeepsRegistrationOrder(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/first", testHandlerOK).Name("dup")
	app.Get("/second", testHandlerOK).Name("dup")
	app.Get("/third", testHandlerOK).Name("other")
	require.Equal(t, "/first", app.GetRoute("dup").Path)
	index := app.namedRoutes.Load()
	require.Equal(t, []string{"dup", "other"}, []string{index.small[0].Name, index.small[1].Name})
}

func Test_LockIsFreeAfterStartupAndRebuild(t *testing.T) {
	t.Parallel()
	app := New()
	sub := New()
	sub.Get("/s", testHandlerOK)
	app.Use("/m", sub)
	app.Get("/x", testHandlerOK)

	apptest.Do(t, app, "/m/s")
	app.RebuildTree()

	apptest.Bounded(t, boundedTimeout, "GetRoutes after startup and rebuild", func() { _ = app.GetRoutes() })
}

func Test_Name_ReachesRoutesRegisteredThroughDomainRouters(t *testing.T) {
	t.Parallel()
	t.Run("group name after a domain route", func(t *testing.T) {
		t.Parallel()
		app := New()
		api := app.Group("/api")
		api.Domain("a.example.com").Get("/x", testHandlerOK)
		api.Name("foo")

		require.Equal(t, "/api/x", app.GetRoute("foo").Path)
	})

	t.Run("domain name from a group that has routes", func(t *testing.T) {
		t.Parallel()
		app := New()
		api := app.Group("/api")
		api.Get("/y", testHandlerOK)
		domain := api.Domain("b.example.com")
		domain.Name("bar")
		require.Empty(t, app.GetRoute("bar").Path, "Name does nothing before the domain router's first registration")

		domain.Get("/z", testHandlerOK).Name("baz")
		require.Equal(t, "/api/z", app.GetRoute("baz").Path)
	})
}

func Test_Name_ReachesRoutesRegisteredThroughRouteChain(t *testing.T) {
	t.Parallel()
	t.Run("group", func(t *testing.T) {
		t.Parallel()
		app := New()
		api := app.Group("/api")
		api.Get("/a", testHandlerOK)
		api.RouteChain("/b").Get(testHandlerOK)
		annotate(t, api.Name("x"), "S")

		route := app.GetRoute("x")
		require.Equal(t, "/api/b", route.Path)
		require.Equal(t, "S", annotationOf(&route))
	})

	t.Run("domain router", func(t *testing.T) {
		t.Parallel()
		app := New()
		d := app.Domain("x.example.com")
		d.RouteChain("/b").Get(testHandlerOK)
		d.Name("x")

		require.Equal(t, "/b", app.GetRoute("x").Path)
	})

	t.Run("group with middleware", func(t *testing.T) {
		t.Parallel()
		app := New()
		g := app.Group("/g")
		g.Use(testHandlerOK)
		g.RouteChain("/b").Get(testHandlerOK)
		g.Name("x")

		require.Equal(t, "/g/b", app.GetRoute("x").Path)
	})
}

func Test_ExplicitHead_WinsOverTwinOfAnotherDomain(t *testing.T) {
	t.Parallel()
	head := func(t *testing.T, app *App, host string) string {
		t.Helper()
		resp := apptest.Do(t, app, apptest.Req(MethodHead, "/a", apptest.WithHost(host)))
		return resp.Header.Get("X-Handler")
	}
	handler := func(name string) Handler {
		return func(c Ctx) error {
			c.Set("X-Handler", name)
			return c.SendStatus(StatusOK)
		}
	}

	t.Run("domain HEAD registered after a host-agnostic twin exists", func(t *testing.T) {
		t.Parallel()
		app := New()
		app.Get("/a", handler("get"))
		app.RebuildTree()
		app.Domain("x.com").Head("/a", handler("explicit"))

		require.Equal(t, "explicit", head(t, app, "x.com"))
		require.Equal(t, "get", head(t, app, "other.com"), "other hosts keep the generated twin")
	})

	t.Run("host-agnostic HEAD registered after a domain twin exists", func(t *testing.T) {
		t.Parallel()
		app := New()
		app.Domain("x.com").Get("/a", handler("get"))
		app.RebuildTree()
		app.Head("/a", handler("explicit"))

		require.Equal(t, "explicit", head(t, app, "x.com"))
		require.Equal(t, "explicit", head(t, app, "other.com"))
	})

	t.Run("middleware registered after the twin still runs before the explicit HEAD", func(t *testing.T) {
		t.Parallel()
		app := New()
		app.Domain("x.com").Get("/a", handler("get"))
		app.RebuildTree()
		app.Use(func(c Ctx) error { return c.SendStatus(StatusUnauthorized) })
		app.Head("/a", handler("explicit"))

		resp := apptest.Do(t, app, apptest.Req(MethodHead, "/a", apptest.WithHost("other.com")))
		require.Equal(t, StatusUnauthorized, resp.StatusCode)
		// The twin was registered before the middleware and keeps answering its own host ahead of both.
		require.Equal(t, "get", head(t, app, "x.com"))
	})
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

func Test_Name_AfterRepeatedUseNamesOnlyTheLatestRegistration(t *testing.T) {
	t.Parallel()
	app := New()
	app.Use("/a", testHandlerOK).Name("first")
	app.Get("/a/x", testHandlerOK)
	app.Use("/a", testHandlerOK).Name("second")

	var names []string
	for _, route := range app.GetRoutes() {
		if route.Path == "/a" && route.Method == MethodGet {
			names = append(names, route.Name)
		}
	}
	require.Equal(t, []string{"first", "second"}, names, "naming the second Use leaves the first one's name alone")
	require.Equal(t, "/a", app.GetRoute("first").Path)
	require.Empty(t, routesFor(app, "/a/x")[MethodGet].Name, "a route at another path is not renamed")
}

func Test_AutoHead_TwinsOfRepeatedPath(t *testing.T) {
	t.Parallel()
	// Two GET routes share "/a" without merging, so each has an automatic HEAD route of its own.
	newApp := func() *App {
		app := New()
		app.Get("/a", testHandlerOK).Name("first")
		app.Get("/b", testHandlerOK)
		app.Get("/a", testHandlerOK, testHandlerOK)
		app.RebuildTree()
		return app
	}
	headRoutes := func(app *App) []string {
		var routes []string
		for _, route := range app.stack[app.methodInt(MethodHead)] {
			if route.Path == "/a" {
				routes = append(routes, fmt.Sprintf("%s auto=%t handlers=%d", route.Name, route.autoHead, len(route.Handlers)))
			}
		}
		return routes
	}

	t.Run("an explicit HEAD replaces every twin", func(t *testing.T) {
		t.Parallel()
		app := newApp()
		app.Head("/a", testHandlerOK).Name("explicit")
		app.RebuildTree()
		require.Equal(t, []string{"explicit auto=false handlers=1"}, headRoutes(app))
		require.Equal(t, uint32(6), app.HandlersCount())
	})

	t.Run("removing a GET leaves no twin of it behind", func(t *testing.T) {
		t.Parallel()
		app := newApp()
		app.RemoveRouteFunc(func(r *Route) bool { return r.Path == "/a" && len(r.Handlers) == 2 }, MethodGet)
		app.RebuildTree()
		require.Equal(t, []string{"first auto=true handlers=1"}, headRoutes(app))
		require.Equal(t, uint32(4), app.HandlersCount())
	})

	t.Run("naming a GET names its own twin", func(t *testing.T) {
		t.Parallel()
		app := newApp()
		app.Name("second")
		require.Equal(t, []string{"first auto=true handlers=1", "second auto=true handlers=2"}, headRoutes(app))
	})
}

func Test_RemoveRoute_HandlerCountPerUseRegistration(t *testing.T) {
	t.Parallel()
	app := New()
	app.Use("/x", testHandlerOK)
	app.Post("/y", testHandlerOK)
	app.Use("/x", testHandlerOK, testHandlerOK)
	require.Equal(t, uint32(4), app.HandlersCount())

	app.RemoveRoute("/x")
	require.Equal(t, uint32(1), app.HandlersCount())
}

func Test_Name_EdgeCases(t *testing.T) {
	t.Parallel()
	t.Run("a chain with no route yet names nothing", func(t *testing.T) {
		t.Parallel()
		app := New()
		app.Get("/a", testHandlerOK)
		app.RouteChain("/b").Name("x")
		require.Empty(t, app.GetRoute("x").Path)
		require.Empty(t, routesFor(app, "/a")[MethodGet].Name, "the app's latest route is not renamed either")
	})

	t.Run("an app without HEAD names its GET route", func(t *testing.T) {
		t.Parallel()
		app := New(Config{RequestMethods: []string{MethodGet}})
		app.Get("/a", testHandlerOK).Name("a")
		require.Equal(t, "/a", app.GetRoute("a").Path)
	})

	t.Run("an app without routes has an empty index", func(t *testing.T) {
		t.Parallel()
		app := New()
		require.Empty(t, app.GetRoute("x").Path)
		index := app.namedRoutes.Load()
		require.NotNil(t, index.small, "an empty small index still answers by scanning")
		require.Empty(t, index.small)
	})

	t.Run("the index is reused at the same revision", func(t *testing.T) {
		t.Parallel()
		app := New()
		app.Get("/a", testHandlerOK).Name("a")
		app.mutex.Lock()
		first := app.indexNamedRoutesLocked()
		second := app.indexNamedRoutesLocked()
		app.mutex.Unlock()
		require.Same(t, first, second)
	})
}
