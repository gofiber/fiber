package fiber

// Tests for openapi.go: annotations and the registration each router targets, the routes revision, the route
// accessors and route copies.

import (
	"encoding/json"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3/internal/apptest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testAnnotation is the key annotate stores its probe value under.
type testAnnotation struct{}

// otherAnnotation is a second key, for tests that need two values on one route.
type otherAnnotation struct{}

// annotator is what App, Group, the Domain router and a RouteChain registration share: Annotate on the
// routes they registered last.
type annotator interface {
	Annotate(key any, update func(current any) any)
}

// annotate stores value under testAnnotation on the routes target registered last; target is the App, Group,
// Domain router or RouteChain registration a registration returned. It reports a target without Annotate
// through assert, not require, so a goroutine may call it.
func annotate(tb testing.TB, target any, value string) {
	tb.Helper()
	a, ok := target.(annotator)
	if !assert.Truef(tb, ok, "%T has no Annotate", target) {
		return
	}
	a.Annotate(testAnnotation{}, func(any) any { return value })
}

// annotationOf returns the value annotate stored on route, or "" when it has none.
func annotationOf(route *Route) string {
	value, ok := route.Annotation(testAnnotation{}).(string)
	if !ok {
		return ""
	}
	return value
}

func Test_Route_Annotations(t *testing.T) {
	t.Parallel()
	t.Run("every kind of registration", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			register func(app *App) any
			name     string
			path     string
		}{
			{name: "app", path: "/a", register: func(app *App) any { return app.Get("/a", testHandlerOK) }},
			{name: "group", path: "/g/a", register: func(app *App) any { return app.Group("/g").Get("/a", testHandlerOK) }},
			{name: "domain", path: "/a", register: func(app *App) any { return app.Domain("api.example.com").Get("/a", testHandlerOK) }},
			{name: "route chain", path: "/a", register: func(app *App) any { return app.RouteChain("/a").Get(testHandlerOK) }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				app := New()
				annotate(t, tc.register(app), tc.name)
				route := findRoute(t, app, MethodGet, tc.path)
				require.Equal(t, tc.name, annotationOf(&route))
			})
		}
	})

	t.Run("a mounted sub app keeps what it was annotated with", func(t *testing.T) {
		t.Parallel()
		sub := New()
		annotate(t, sub.Get("/leaf", testHandlerOK), "sub")
		app := New()
		app.Use("/api", sub)
		app.Handler()
		route := findRoute(t, app, MethodGet, "/api/leaf")
		require.Equal(t, "sub", annotationOf(&route))
	})

	t.Run("update receives the current value and copies keep theirs", func(t *testing.T) {
		t.Parallel()
		app := New()
		a, ok := app.Get("/a", testHandlerOK).(annotator)
		require.True(t, ok)
		var first, other any = "unset", "unset"
		a.Annotate(testAnnotation{}, func(current any) any { first = current; return "first" })
		require.Nil(t, first, "a key never stored reads as nil")
		snapshot := findRoute(t, app, MethodGet, "/a")

		rev := app.RoutesRevision()
		a.Annotate(testAnnotation{}, func(current any) any { first = current; return "second" })
		a.Annotate(otherAnnotation{}, func(current any) any { other = current; return "other" })
		require.Equal(t, "first", first)
		require.Nil(t, other)
		require.Greater(t, app.RoutesRevision(), rev)

		route := findRoute(t, app, MethodGet, "/a")
		require.Equal(t, "second", annotationOf(&route))
		require.Equal(t, "other", route.Annotation(otherAnnotation{}), "another key keeps the earlier ones")
		require.Equal(t, "first", annotationOf(&snapshot), "a copy taken earlier keeps its value")
		require.Nil(t, snapshot.Annotation(otherAnnotation{}))
	})

	t.Run("a router without a registration changes nothing", func(t *testing.T) {
		t.Parallel()
		require.NotPanics(t, func() { annotate(t, New(), "nothing registered") })
		app := New()
		app.Get("/a", testHandlerOK)
		rev := app.RoutesRevision()
		annotate(t, app.Group("/g"), "group")
		annotate(t, app.Domain("d.example.com"), "domain")
		annotate(t, app.RouteChain("/c"), "chain")
		route := findRoute(t, app, MethodGet, "/a")
		require.Empty(t, annotationOf(&route))
		require.Equal(t, rev, app.RoutesRevision())
	})

	t.Run("auto-HEAD twins carry no annotation", func(t *testing.T) {
		t.Parallel()
		for name, beforeTwin := range map[string]bool{"annotated before the twin exists": true, "annotated after": false} {
			app := New()
			route := app.Get("/h", testHandlerOK)
			if beforeTwin {
				annotate(t, route, "get")
			}
			app.RebuildTree()
			if !beforeTwin {
				annotate(t, route, "get")
			}
			get := findRoute(t, app, MethodGet, "/h")
			require.Equal(t, "get", annotationOf(&get), name)
			head := findRoute(t, app, MethodHead, "/h")
			require.True(t, head.IsAutoHead(), name)
			require.Empty(t, annotationOf(&head), name)
		}
	})
}

func Test_RouteDocs_MultiMethodRegistration(t *testing.T) {
	t.Parallel()
	app := New()
	annotate(t, app.Add([]string{MethodPut, MethodPost}, "/multi", testHandlerOK), "multi")

	routes := routesFor(app, "/multi")
	require.Len(t, routes, 2)
	for method, route := range routes {
		require.Equal(t, "multi", annotationOf(&route), "method %s missing the annotation", method)
	}
}

func Test_RouteDocs_AllMethodsRegistration(t *testing.T) {
	t.Parallel()
	app := New()
	annotate(t, app.All("/everything", testHandlerOK), "all")

	annotated := 0
	routes := app.GetRoutes()
	for i := range routes {
		if routes[i].Path == "/everything" && annotationOf(&routes[i]) == "all" {
			annotated++
		}
	}
	require.Equal(t, len(DefaultMethods), annotated)
}

func Test_RouteDocs_UseDoesNotLeakToEndpoints(t *testing.T) {
	t.Parallel()
	app := New()
	app.Post("/shared", testHandlerOK)
	app.Use("/shared", func(c Ctx) error { return c.Next() })
	annotate(t, app, "middleware")

	routes := app.GetRoutes()
	for i := range routes {
		route := &routes[i]
		if route.Path != "/shared" {
			continue
		}
		if route.IsMiddleware() {
			require.Equal(t, "middleware", annotationOf(route), "middleware route should carry the annotation")
		} else {
			require.Empty(t, annotationOf(route), "annotation leaked onto %s %s", route.Method, route.Path)
		}
	}
}

func Test_RoutesRevision_Bumps(t *testing.T) {
	t.Parallel()
	app := New()
	before := app.RoutesRevision()
	app.Get("/rev", testHandlerOK)
	afterRegister := app.RoutesRevision()
	require.Greater(t, afterRegister, before, "registration must bump the revision")

	annotate(t, app, "rev")
	afterAnnotate := app.RoutesRevision()
	require.Greater(t, afterAnnotate, afterRegister, "an annotation must bump the revision")

	app.RemoveRoute("/rev", MethodGet)
	require.Greater(t, app.RoutesRevision(), afterAnnotate, "removal must bump the revision")
}

func Test_ScopedDocHelpers_TargetOwnRegistration(t *testing.T) {
	t.Parallel()
	// Each scope registers one route, the app registers "/other" after it, and the scope then annotates its own.
	scopes := map[string]func(t *testing.T, app *App) string{
		"RouteChain": func(t *testing.T, app *App) string {
			t.Helper()
			chain := app.RouteChain("/users")
			chain.Get(testHandlerOK)
			app.Get("/other", testHandlerOK)
			annotate(t, chain.Name("own"), "mine")
			return "/users"
		},
		"Group": func(t *testing.T, app *App) string {
			t.Helper()
			api := app.Group("/api")
			api.Get("/a", testHandlerOK)
			app.Get("/other", testHandlerOK)
			annotate(t, api.Name("own"), "mine")
			return "/api/a"
		},
		"Domain": func(t *testing.T, app *App) string {
			t.Helper()
			d := app.Domain("api.example.com")
			d.Get("/a", testHandlerOK)
			app.Get("/other", testHandlerOK)
			annotate(t, d.Name("own"), "mine")
			return "/a"
		},
	}
	for name, register := range scopes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := New()
			path := register(t, app)
			own := findRoute(t, app, MethodGet, path)
			require.Equal(t, "own", own.Name)
			require.Equal(t, "mine", annotationOf(&own))
			other := findRoute(t, app, MethodGet, "/other")
			require.Empty(t, other.Name)
			require.Empty(t, annotationOf(&other))
			require.Equal(t, path, app.GetRoute("own").Path)
		})
	}
}

func Test_Domain_SamePathKeepsSeparateRoutes(t *testing.T) {
	t.Parallel()
	app := New()
	annotate(t, app.Domain("a.example.com").Get("/x", func(c Ctx) error { return c.SendString("host a") }), "A docs")
	annotate(t, app.Domain("b.example.com").Get("/x", func(c Ctx) error { return c.SendString("host b") }), "B docs")

	var annotations []string
	for _, route := range app.GetRoutes() {
		if route.Path == "/x" && route.Method == MethodGet && !route.IsAutoHead() {
			annotations = append(annotations, annotationOf(&route))
		}
	}
	require.ElementsMatch(t, []string{"A docs", "B docs"}, annotations)

	for host, want := range map[string]string{"a.example.com": "host a", "b.example.com": "host b"} {
		apptest.ExpectBody(t, app, apptest.Req(MethodGet, "/x", apptest.WithHost(host)), StatusOK, want)
	}
}

func Test_DocCursor_InvalidatedByRemovalAndStartup(t *testing.T) {
	t.Parallel()
	t.Run("RemoveRoute", func(t *testing.T) {
		t.Parallel()
		app := New()
		app.Get("/a", testHandlerOK)
		app.RemoveRoute("/a", MethodGet)
		rev := app.RoutesRevision()

		annotate(t, app, "dangling")
		require.Equal(t, rev, app.RoutesRevision())
	})

	t.Run("AfterStartup", func(t *testing.T) {
		t.Parallel()
		app := New()
		annotate(t, app.Get("/a", testHandlerOK), "sum-a")
		app.Post("/c", testHandlerOK)

		apptest.Expect(t, app, "/a", StatusOK)

		annotate(t, app, "late")
		a, c := routesFor(app, "/a")[MethodGet], routesFor(app, "/c")[MethodPost]
		require.Equal(t, "sum-a", annotationOf(&a))
		require.Equal(t, "late", annotationOf(&c))
	})
}

func Test_MountRegistration_DocHelpersAreNoOps(t *testing.T) {
	t.Parallel()
	sub := New()
	sub.Get("/x", testHandlerOK)

	app := New()
	rev := app.RoutesRevision()
	annotate(t, app.Use("/api", sub), "mount")
	require.Greater(t, app.RoutesRevision(), rev)

	for _, route := range app.GetRoutes() {
		require.NotEqual(t, "mount", annotationOf(&route), route.Path)
	}

	apptest.Expect(t, app, "/api/x", StatusOK)

	for _, route := range app.GetRoutes() {
		require.NotEqual(t, "mount", annotationOf(&route), route.Path)
	}
}

func Test_AutoHeadTwins_CarryNoDocumentation(t *testing.T) {
	t.Parallel()
	app := New()
	annotate(t, app.Get("/doc", testHandlerOK), "get")

	apptest.Expect(t, app, apptest.Req(MethodHead, "/doc"), StatusOK)

	twin, found := Route{}, false
	for _, route := range app.GetRoutes() {
		if route.Method == MethodHead && route.Path == "/doc" && route.IsAutoHead() {
			twin, found = route, true
		}
	}
	require.True(t, found)
	require.Nil(t, twin.annotations)
}

func Test_ScopedHelpers_AfterMergedRegistration(t *testing.T) {
	t.Parallel()
	app := New()
	api := app.Group("/api")
	api.Get("/users", testHandlerOK)
	api.Get("/users", testHandlerOK)
	app.Get("/health", testHandlerOK)

	rev := app.RoutesRevision()
	annotate(t, api, "list users")

	route := routesFor(app, "/api/users")[MethodGet]
	require.Equal(t, "list users", annotationOf(&route))
	require.Greater(t, app.RoutesRevision(), rev)
}

func Test_Group_SubGroupDoesNotStealParentCursor(t *testing.T) {
	t.Parallel()
	app := New()
	v1 := app.Group("/v1")
	v1.Get("/users", testHandlerOK)
	v1.Group("/sub", func(c Ctx) error { return c.Next() })
	annotate(t, v1, "list users")

	route := routesFor(app, "/v1/users")[MethodGet]
	require.Equal(t, "list users", annotationOf(&route))
}

func Test_ScopedHelpers_SurviveCompression(t *testing.T) {
	t.Parallel()
	app := New()
	g1 := app.Group("/g")
	g2 := app.Group("/g")
	g1.Get("/same", testHandlerOK)
	g2.Get("/same", testHandlerOK)

	annotate(t, g1, "from-g1")
	a, ok := g2.(annotator)
	require.True(t, ok)
	a.Annotate(otherAnnotation{}, func(any) any { return "from-g2" })

	var found *Route
	for _, r := range app.GetRoutes() {
		if r.Path == "/g/same" && r.Method == MethodGet {
			route := r
			found = &route
		}
	}
	require.NotNil(t, found)
	require.Equal(t, "from-g1", annotationOf(found), "the merged-away scope's annotation was dropped")
	require.Equal(t, "from-g2", found.Annotation(otherAnnotation{}))
}

func Test_GroupMount_DoesNotRetargetPreviousRoute(t *testing.T) {
	t.Parallel()
	app := New()
	grp := app.Group("/v1")
	annotate(t, grp.Get("/health", testHandlerOK), "health")

	sub := New()
	sub.Get("/x", testHandlerOK)
	grp.Use("/api", sub)
	annotate(t, grp, "mounted")

	for _, r := range app.GetRoutes() {
		if r.Path == "/v1/health" {
			require.Equal(t, "health", annotationOf(&r), "the mount retargeted the previous route")
		}
	}
}

func Test_ScopedHelpers_MergeReachesOnlyOwnEntries(t *testing.T) {
	t.Parallel()
	t.Run("earlier scope keeps its unmerged entries", func(t *testing.T) {
		t.Parallel()
		app := New()
		api := app.Group("/api")
		api.Add([]string{MethodGet, MethodPost}, "/items", testHandlerOK)
		app.Post("/api/items", testHandlerOK)
		annotate(t, api, "Items")

		get, post := findRoute(t, app, MethodGet, "/api/items"), findRoute(t, app, MethodPost, "/api/items")
		require.Equal(t, "Items", annotationOf(&get))
		require.Equal(t, "Items", annotationOf(&post))
	})

	t.Run("earlier scope never reaches the later registration", func(t *testing.T) {
		t.Parallel()
		app := New()
		api := app.Group("/api")
		api.Get("/a", testHandlerOK)
		app.Add([]string{MethodGet, MethodPost}, "/api/a", testHandlerOK)
		annotate(t, api, "list")

		get, post := findRoute(t, app, MethodGet, "/api/a"), findRoute(t, app, MethodPost, "/api/a")
		require.Equal(t, "list", annotationOf(&get))
		require.Empty(t, annotationOf(&post), "the POST route was never registered by the group")
	})

	t.Run("removed entries are forgotten", func(t *testing.T) {
		t.Parallel()
		app := New()
		g1 := app.Group("/g")
		g2 := app.Group("/g")
		g1.Get("/same", testHandlerOK)
		g2.Get("/same", testHandlerOK)
		app.RemoveRoute("/g/same", MethodGet)
		require.NotPanics(t, func() { annotate(t, g1, "gone") })
		app.mutex.Lock()
		defer app.mutex.Unlock()
		require.Empty(t, app.regEntries)
	})
}

func Test_GroupMiddleware_ReachableFromGroup(t *testing.T) {
	t.Parallel()
	app := New()
	annotate(t, app.Group("/api", testHandlerOK), "group middleware")
	mw := findRoute(t, app, MethodGet, "/api")
	require.Equal(t, "group middleware", annotationOf(&mw))

	d := app.Domain("api.example.com")
	d.Get("/a", testHandlerOK)
	sub := d.Group("/v1", testHandlerOK)
	annotate(t, d, "list")
	annotate(t, sub, "mw")

	list, subMW := findRoute(t, app, MethodGet, "/a"), findRoute(t, app, MethodPost, "/v1")
	require.Equal(t, "list", annotationOf(&list))
	require.Equal(t, "mw", annotationOf(&subMW))
}

func Test_DuplicateMethodRegistration_IndexedOnce(t *testing.T) {
	t.Parallel()
	app := New()
	a, ok := app.Add([]string{MethodGet, MethodGet}, "/d", testHandlerOK).(annotator)
	require.True(t, ok)
	a.Annotate(testAnnotation{}, func(current any) any {
		count, isCount := current.(int)
		if !isCount {
			count = 0
		}
		return count + 1
	})

	route := findRoute(t, app, MethodGet, "/d")
	require.Equal(t, 1, route.Annotation(testAnnotation{}), "the update ran once for the one route")
}

func Test_RemoveRoute_ClearsBothRegistrationIndexes(t *testing.T) {
	t.Parallel()
	app := New()
	// Two registrations of one path merge into one entry that is indexed under both ids.
	app.Get("/a", testHandlerOK).Name("a")
	app.Get("/a", testHandlerOK)
	app.Get("/b", testHandlerOK).Name("b")
	app.mutex.Lock()
	merged := len(app.entryRegs)
	app.mutex.Unlock()
	require.Equal(t, 1, merged, "only the merge is in the reverse index: a route holds the id that filed it")

	app.RemoveRoute("/a", MethodGet)
	app.mutex.Lock()
	remaining := len(app.regEntries)
	reverse := len(app.entryRegs)
	app.mutex.Unlock()
	require.Equal(t, 1, remaining, "only /b stays indexed")
	require.Zero(t, reverse)
	require.Empty(t, app.GetRoute("a").Path)
	require.Equal(t, "/b", app.GetRoute("b").Path)

	app.RemoveRouteByName("b", MethodGet)
	app.mutex.Lock()
	require.Empty(t, app.regEntries)
	require.Empty(t, app.entryRegs)
	app.mutex.Unlock()
}

func Test_RegistrationCursors_AreAtomicValues(t *testing.T) {
	t.Parallel()
	// The cursor is an atomic.Uint64 behind a pointer, which every platform aligns; a copy of a Group, as
	// hooks receive, shares it.
	app := New()
	grp, ok := app.Group("/g").(*Group)
	require.True(t, ok)
	grp.Get("/a", testHandlerOK)
	cp := *grp
	require.Equal(t, grp.cursor.Load(), cp.cursor.Load())
	require.NotZero(t, grp.cursor.Load())
}

func Test_DocHelpers_OnARouterWithoutRoutesChangeNothing(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/a", testHandlerOK)
	annotate(t, app.Group("/g"), "group")
	annotate(t, app.Domain("x.example.com"), "domain")
	annotate(t, app.Group("/h").Domain("y.example.com"), "both")

	route := app.GetRoutes(true)[0]
	require.Nil(t, route.annotations)
}

func Test_Route_GroupIdentity(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/plain", testHandlerOK)
	app.Group("/api").Name("api.").Group("/users").Name("users.").Get("/:id", testHandlerOK)
	app.Group("/anon").Get("/x", testHandlerOK)

	plain := findRoute(t, app, MethodGet, "/plain")
	require.Empty(t, plain.GroupPrefix())
	require.Empty(t, plain.GroupName())

	user := findRoute(t, app, MethodGet, "/api/users/:id")
	require.Equal(t, "/api/users", user.GroupPrefix())
	require.Equal(t, "api.users.", user.GroupName())

	anon := findRoute(t, app, MethodGet, "/anon/x")
	require.Equal(t, "/anon", anon.GroupPrefix())
	require.Empty(t, anon.GroupName())
}

func Test_Route_GroupIdentity_MergedRegistrationTakesLatestGroup(t *testing.T) {
	t.Parallel()
	app := New()
	app.Group("/x").Name("first.").Get("/y", testHandlerOK)
	app.Group("/x").Name("second.").Get("/y", testHandlerOK)

	routes := app.GetRoutes()
	var merged []Route
	for i := range routes {
		if routes[i].Method == MethodGet && routes[i].Path == "/x/y" {
			merged = append(merged, routes[i])
		}
	}
	require.Len(t, merged, 1)
	require.Equal(t, "second.", merged[0].GroupName())
	require.Equal(t, "/x", merged[0].GroupPrefix())
}

func handlerPointer(h Handler) uintptr { return reflect.ValueOf(h).Pointer() }

func Test_Route_InnerHandlers(t *testing.T) {
	t.Parallel()
	other := func(c Ctx) error { return c.Next() }

	t.Run("a plain route has one chain", func(t *testing.T) {
		t.Parallel()
		app := New()
		app.Get("/plain", testHandlerOK)
		route := findRoute(t, app, MethodGet, "/plain")
		require.Len(t, route.InnerHandlers(), len(route.Handlers))
		require.Equal(t, handlerPointer(testHandlerOK), handlerPointer(route.InnerHandlers()[0]))
	})

	t.Run("a domain route keeps the registered handlers", func(t *testing.T) {
		t.Parallel()
		app := New()
		app.Domain("api.example").Get("/x", other, testHandlerOK)
		route := findRoute(t, app, MethodGet, "/x")
		require.Len(t, route.Handlers, 2)
		inner := route.InnerHandlers()
		require.Len(t, inner, 2)
		require.Equal(t, handlerPointer(other), handlerPointer(inner[0]))
		require.Equal(t, handlerPointer(testHandlerOK), handlerPointer(inner[1]))
		require.NotEqual(t, handlerPointer(testHandlerOK), handlerPointer(route.Handlers[1]))
	})

	t.Run("a route chain, middleware and a group on a domain", func(t *testing.T) {
		t.Parallel()
		app := New()
		api := app.Domain("api.example")
		api.RouteChain("/chain").Get(testHandlerOK)
		api.Use("/mw", other)
		api.Group("/g", other)

		chain := findRoute(t, app, MethodGet, "/chain")
		require.Equal(t, handlerPointer(testHandlerOK), handlerPointer(chain.InnerHandlers()[0]))
		var use, group int
		for _, route := range app.GetRoutes() {
			if route.Method != MethodGet || !route.IsMiddleware() {
				continue
			}
			switch route.Path {
			case "/mw":
				use++
				require.Equal(t, handlerPointer(other), handlerPointer(route.InnerHandlers()[0]))
			case "/g":
				group++
				require.Equal(t, handlerPointer(other), handlerPointer(route.InnerHandlers()[0]))
			}
		}
		require.Equal(t, 1, use)
		require.Equal(t, 1, group)
	})

	t.Run("merged registrations append to both chains", func(t *testing.T) {
		t.Parallel()
		app := New()
		api := app.Domain("api.example")
		api.Get("/m", other)
		api.Get("/m", testHandlerOK)
		route := findRoute(t, app, MethodGet, "/m")
		require.Len(t, route.Handlers, 2)
		require.Len(t, route.InnerHandlers(), 2)
		require.Equal(t, handlerPointer(other), handlerPointer(route.InnerHandlers()[0]))
		require.Equal(t, handlerPointer(testHandlerOK), handlerPointer(route.InnerHandlers()[1]))
	})

	t.Run("an OnRoute hook sees the registered handlers", func(t *testing.T) {
		t.Parallel()
		app := New()
		var seen [][]uintptr
		app.Hooks().OnRoute(func(r Route) error {
			pointers := make([]uintptr, 0, len(r.InnerHandlers()))
			for _, h := range r.InnerHandlers() {
				pointers = append(pointers, handlerPointer(h))
			}
			seen = append(seen, pointers)
			return nil
		})
		api := app.Domain("api.example")
		api.Get("/h", other)
		// The second registration merges into the first, so its hook sees both chains.
		api.Get("/h", testHandlerOK)
		api.RouteChain("/c").Get(testHandlerOK)
		require.Equal(t, [][]uintptr{
			{handlerPointer(other)},
			{handlerPointer(other), handlerPointer(testHandlerOK)},
			{handlerPointer(testHandlerOK)},
		}, seen)
	})

	t.Run("a mounted sub app keeps its own handlers", func(t *testing.T) {
		t.Parallel()
		sub := New()
		sub.Get("/leaf", testHandlerOK)
		app := New()
		app.Domain("api.example").Use("/api", sub)
		apptest.Do(t, app, "/api/leaf")
		route := findRoute(t, app, MethodGet, "/api/leaf")
		require.Equal(t, handlerPointer(testHandlerOK), handlerPointer(route.InnerHandlers()[0]))
		require.NotEqual(t, handlerPointer(testHandlerOK), handlerPointer(route.Handlers[0]))
	})
}

func Test_Route_Domains(t *testing.T) {
	t.Parallel()
	sub := New()
	sub.Domain(":tenant.example.com").Get("/pets", testHandlerOK)
	sub.Get("/plain", testHandlerOK)
	app := New()
	app.Domain("a.example.com").Get("/a", testHandlerOK)
	app.Domain("api.example.com").Use("/v1", sub)
	app.Get("/any", testHandlerOK)
	app.Handler()

	domains := map[string][]string{}
	for _, route := range app.GetRoutes(true) {
		if route.Method == MethodGet && !route.IsAutoHead() {
			domains[route.Path] = route.Domains()
		}
	}
	require.Equal(t, []string{"a.example.com"}, domains["/a"])
	require.Equal(t, []string{":tenant.example.com", "api.example.com"}, domains["/v1/pets"], "innermost first")
	require.Equal(t, []string{"api.example.com"}, domains["/v1/plain"])
	require.Nil(t, domains["/any"])
}

func firstOrEmpty(list []string) string {
	if len(list) == 0 {
		return ""
	}
	return list[0]
}

func Test_Route_MarshalsWithoutAnnotations(t *testing.T) {
	t.Parallel()
	app := New()
	annotate(t, app.Get("/annotated", testHandlerOK), "annotated")
	app.Get("/plain", testHandlerOK)

	data, err := json.Marshal(app.GetRoutes(true))
	require.NoError(t, err)
	var routes []map[string]any
	require.NoError(t, json.Unmarshal(data, &routes))
	byPath := map[string]map[string]any{}
	for _, route := range routes {
		if route["method"] == MethodGet {
			byPath[route["path"].(string)] = route //nolint:errcheck,forcetypeassert // the path is always a string
		}
	}
	for _, path := range []string{"/plain", "/annotated"} {
		require.Equal(t, map[string]any{"method": MethodGet, "name": "", "params": nil, "path": path}, byPath[path])
	}
}

func fullyPopulatedRoute() *Route {
	return &Route{
		Method:      MethodPost,
		Name:        "name",
		Path:        "/full/:id",
		Handlers:    []Handler{testHandlerOK},
		Params:      []string{"id"},
		group:       &Group{Prefix: "/full"},
		annotations: map[any]any{testAnnotation{}: "annotated"},
	}
}

func Test_CopyRoute_Complete(t *testing.T) {
	t.Parallel()
	app := New()
	original := fullyPopulatedRoute()

	value := reflect.ValueOf(*original)
	typ := value.Type()
	for i := range typ.NumField() {
		field := typ.Field(i)
		if !field.IsExported() {
			continue
		}
		require.Falsef(t, value.Field(i).IsZero(),
			"Route field %q is zero in fullyPopulatedRoute(); update the fixture AND copyRoute", field.Name)
	}

	clone := app.copyRoute(original)
	require.Nil(t, clone.group, "copyRoute drops the group")
	require.Equal(t, "annotated", annotationOf(clone))
	require.Len(t, clone.Handlers, len(original.Handlers))
	origCmp, cloneCmp := *original, *clone
	origCmp.Handlers, cloneCmp.Handlers = nil, nil
	origCmp.group = nil
	require.Equal(t, origCmp, cloneCmp)

	base := app.copyRouteBase(original)
	require.Nil(t, base.Annotation(testAnnotation{}), "copyRouteBase drops the annotations")
	require.Equal(t, original.Path, base.Path)
}

func Benchmark_App_copyRoute_Documented(b *testing.B) {
	app := New()
	original := fullyPopulatedRoute()
	b.ReportAllocs()

	var copied Route
	for b.Loop() {
		app.copyRouteInto(&copied, original)
	}
	require.Equal(b, "annotated", annotationOf(&copied))
}

func Test_App_MetadataUseDoesNotClobberConcreteRoutes(t *testing.T) {
	t.Parallel()
	app := New()
	annotate(t, app.Get("/api", testEmptyHandler), "Real endpoint")
	annotate(t, app.Use("/api", func(c Ctx) error { return c.Next() }), "middleware")

	route := app.stack[app.methodInt(MethodGet)][0]
	require.False(t, route.use)
	require.Equal(t, "Real endpoint", annotationOf(route))
}

func Test_App_MetadataDoesNotClobberExplicitHead(t *testing.T) {
	t.Parallel()
	app := New()
	annotate(t, app.Head("/file", testEmptyHandler), "Probe")
	annotate(t, app.Get("/file", testEmptyHandler), "Download")

	require.Equal(t, "Probe", annotationOf(app.stack[app.methodInt(MethodHead)][0]))
	require.Equal(t, "Download", annotationOf(app.stack[app.methodInt(MethodGet)][0]))
}

func Test_App_MetadataDoesNotClobberShadowedRoute(t *testing.T) {
	t.Parallel()
	app := New()
	annotate(t, app.Get("/a", testEmptyHandler), "first")
	app.Get("/b", testEmptyHandler)
	annotate(t, app.Get("/a", testEmptyHandler), "second")

	getStack := app.stack[app.methodInt(MethodGet)]
	require.Equal(t, "first", annotationOf(getStack[0]))
	require.Equal(t, "second", annotationOf(getStack[2]))
}

func Test_App_MetadataSecondUseDoesNotClobberFirst(t *testing.T) {
	t.Parallel()
	app := New()
	annotate(t, app.Use("/api", func(c Ctx) error { return c.Next() }), "auth")
	app.Get("/api/x", testEmptyHandler)
	annotate(t, app.Use("/api", func(c Ctx) error { return c.Next() }), "rate")

	annotations := make(map[string]int)
	for _, route := range app.stack[app.methodInt(MethodGet)] {
		if route.use {
			annotations[annotationOf(route)]++
		}
	}
	require.Equal(t, 1, annotations["auth"])
	require.Equal(t, 1, annotations["rate"])
}

func Test_App_MetadataAfterMountDoesNotTouchPreviousRoute(t *testing.T) {
	t.Parallel()
	sub := New()
	sub.Get("/users", testEmptyHandler)

	app := New()
	annotate(t, app.Get("/health", testEmptyHandler), "Health")
	annotate(t, app.Use("/api", sub), "sub-app")

	for _, route := range app.stack[app.methodInt(MethodGet)] {
		if route.Path == "/health" {
			require.Equal(t, "Health", annotationOf(route))
		}
	}
}

func Test_App_MetadataNoCollisionWithMountedRoutes(t *testing.T) {
	t.Parallel()
	sub := New()
	sub.Get("/a", testEmptyHandler)
	annotate(t, sub.Get("/b", testEmptyHandler), "sub b")

	app := New()
	app.Use("/api", sub)

	apptest.Expect(t, app, "/api/a", StatusOK)

	annotate(t, app.Get("/new", testEmptyHandler).Name("newname"), "new annotation")

	for _, routes := range app.stack {
		for _, route := range routes {
			if route.Path == "/api/b" {
				if !route.IsAutoHead() {
					require.Equal(t, "sub b", annotationOf(route), route.Method)
				}
				require.NotEqual(t, "newname", route.Name, route.Method)
			}
		}
	}
}

func Test_AutoHeadTwin_OutsideRegistrations(t *testing.T) {
	t.Parallel()
	app := New()
	api := app.Group("/api")
	api.Get("/a", testHandlerOK)
	app.Get("/b", testHandlerOK)

	apptest.Do(t, app, "/api/a")

	annotate(t, api, "A")

	get := findRoute(t, app, MethodGet, "/api/a")
	require.Equal(t, "A", annotationOf(&get))
	head := findRoute(t, app, MethodHead, "/api/a")
	require.True(t, head.IsAutoHead())
	require.Empty(t, annotationOf(&head))
}

func Test_ConcurrentRegistrations_KeepBatchesWhole(t *testing.T) {
	t.Parallel()
	for range 50 {
		app := New()
		var wg sync.WaitGroup
		for _, prefix := range []string{"/a", "/b"} {
			wg.Go(func() {
				grp := app.Group(prefix)
				grp.Add([]string{MethodGet, MethodPost}, "/x", testHandlerOK)
				annotate(t, grp, prefix)
			})
		}
		wg.Wait()

		for _, prefix := range []string{"/a", "/b"} {
			get, post := findRoute(t, app, MethodGet, prefix+"/x"), findRoute(t, app, MethodPost, prefix+"/x")
			require.Equal(t, prefix, annotationOf(&get))
			require.Equal(t, prefix, annotationOf(&post))
		}
	}
}

// Test_RemoveRouteFunc_RacesWithDocHelpers checks that Annotate does not race with RemoveRouteFunc. GetRoute
// reads the stack without the lock, as it does for Name, so it is left out.
func Test_RemoveRouteFunc_RacesWithDocHelpers(t *testing.T) {
	t.Parallel()
	app := New()
	route := app.Get("/x", testHandlerOK).Name("x")
	app.Get("/y", testHandlerOK)

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			annotate(t, route, "t"+strconv.Itoa(i%3))
		}
	}()
	for range 200 {
		app.RemoveRouteFunc(func(r *Route) bool { return annotationOf(r) == "never" })
	}
	close(stop)
	apptest.Recv(t, done, 10*time.Second, "the annotating goroutine did not stop")
}

func Test_Annotation_InternalGuards(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/a", testHandlerOK)
	revision := app.RoutesRevision()
	app.applyToCursor(nil, nil)
	require.Equal(t, revision, app.RoutesRevision(), "no change, no new revision")

	route := app.stack[app.methodInt(MethodGet)][0]
	app.mutex.Lock()
	app.indexRouteLocked(route.id, route)
	app.indexRouteLocked(route.id, route)
	entries := len(app.regEntries[route.id])
	app.mutex.Unlock()
	require.Equal(t, 1, entries, "indexing the same entry twice records it once")
}
