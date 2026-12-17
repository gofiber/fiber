package openapi

import (
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/stretchr/testify/require"
)

// tagFilter has a slice field, so two values of it cannot be compared with ==.
type tagFilter struct {
	Tags []string `query:"tags"`
}

func Test_OpenAPI_LearnBindingsDocumentsWhatRan(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	LearnBindings(app)
	app.Use("/api", func(c fiber.Ctx) error { var h tenantOnly; _ = c.Bind().Header(&h); return c.Next() }) //nolint:errcheck // learned, not checked
	orders := func(c fiber.Ctx) error { var h orderHeaders; return c.Bind().WithAutoHandling().Header(&h) }
	app.Post("/api/orders", orders)
	app.Post("/api/other", orders) // same handler, never requested
	app.Use(New())
	rev := app.RoutesRevision()
	require.NotContains(t, chainParams(t, modelOperation(t, mountedSpec(t, app), "/api/orders", "post")), "header:X-Region", "nothing ran yet")
	apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/api/orders", apptest.WithHeader("X-Tenant", "a")), fiber.StatusOK)
	spec := mountedSpec(t, app)
	op := modelOperation(t, spec, "/api/orders", "post")
	require.Contains(t, chainParams(t, op), "header:X-Region")
	require.Equal(t, true, chainParams(t, op)["header:X-Tenant"]["required"], "the route's bind outranks the Use bind of the same name")
	require.Contains(t, chainResponses(t, op), "400", "auto handling")
	other := chainParams(t, modelOperation(t, spec, "/api/other", "post"))
	require.NotContains(t, other, "header:X-Region", "learned per route")
	require.Equal(t, false, other["header:X-Tenant"]["required"], "the Use bind covers the routes under its prefix")
	require.Equal(t, rev, app.RoutesRevision(), "learning leaves the routes revision alone")
	generated, err := Generate(app)
	require.NoError(t, err)
	require.NotContains(t, string(generated), "X-Region", "Generate ignores learned binds")
	require.NotContains(t, string(generated), "X-Tenant", "Generate ignores learned binds")
}

func Test_OpenAPI_LearnBindingsSkipsTypedRoutes(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	LearnBindings(app)
	Typed(app, fiber.MethodPost, "/t/:id", func(_ fiber.Ctx, _ *userRequest) (*Empty, error) { return &Empty{}, nil },
		WithMiddleware(headersThenNext[tenantOnly]))
	Typed(app, fiber.MethodGet, "/g", func(_ fiber.Ctx, _ *searchRequest) (*Empty, error) { return &Empty{}, nil })
	apptest.Expect(t, app, rfJSONPost("/t/1?q=x", `{"name":"a"}`), fiber.StatusNoContent)
	apptest.Expect(t, app, "/g?q=x", fiber.StatusNoContent)
	// The automatic HEAD route of /g carries no documentation, so only its being automatic keeps it out.
	apptest.Expect(t, app, apptest.Req(fiber.MethodHead, "/g?q=x"), fiber.StatusNoContent)
	require.Equal(t, uint64(0), learnedRevision(app), "neither Typed's own binds nor its middleware's are stored")
}

func Test_OpenAPI_LearnBindingsCoverTypedRoutes(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	LearnBindings(app)
	app.Use("/t", func(c fiber.Ctx) error { var h tenantOnly; _ = c.Bind().Header(&h); return c.Next() }) //nolint:errcheck // learned, not checked
	Typed(app, fiber.MethodPost, "/t/:id", func(_ fiber.Ctx, _ *userRequest) (*Empty, error) { return &Empty{}, nil })
	app.Use(New())
	apptest.Expect(t, app, rfJSONPost("/t/1?q=x", `{"name":"a"}`), fiber.StatusNoContent)
	require.Equal(t, uint64(1), learnedRevision(app), "the Use bind, and none of the typed route's own")
	require.Contains(t, chainParams(t, modelOperation(t, mountedSpec(t, app), "/t/{id}", "post")), "header:X-Tenant")
}

func Test_OpenAPI_LearnBindingsOnAMountedSubApp(t *testing.T) {
	t.Parallel()
	app, sub := fiber.New(), fiber.New()
	// On the root: the binder reports the root app's context, also in the handlers of a mounted app.
	LearnBindings(app)
	sub.Get("/orders", func(c fiber.Ctx) error { var h orderHeaders; _ = c.Bind().Header(&h); return nil }) //nolint:errcheck // learned, not checked
	app.Use("/v1", sub)
	app.Use(New())
	apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/v1/orders"))
	require.Contains(t, chainParams(t, modelOperation(t, mountedSpec(t, app), "/v1/orders", "get")), "header:X-Region")
}

func Test_OpenAPI_LearnBindingsBehindADomain(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	// The route's handlers are wrapped in a host check, which its copies share too.
	LearnBindings(app)
	app.Domain("api.example.com").Get("/d", func(c fiber.Ctx) error { var h orderHeaders; _ = c.Bind().Header(&h); return nil }) //nolint:errcheck // learned, not checked
	app.Use(New())
	apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/d", apptest.WithHost("api.example.com")), fiber.StatusOK)
	require.Contains(t, chainParams(t, modelOperation(t, mountedSpec(t, app), "/d", "get")), "header:X-Region")
}

func Test_OpenAPI_LearnBindingsStoresATripleOnce(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	LearnBindings(app)
	app.Get("/x", func(c fiber.Ctx) error { var h orderHeaders; _ = c.Bind().Header(&h); return nil }) //nolint:errcheck // learned, not checked
	app.Use(New())
	start := make(chan struct{})
	errs := make([]error, 36)
	var wg sync.WaitGroup
	for i := range errs {
		target := "/x"
		if i%9 == 0 {
			target = "/openapi.json" // the document is built while the binds are learned
		}
		wg.Go(func() {
			<-start
			resp, err := app.Test(apptest.Req(fiber.MethodGet, target))
			if err != nil {
				errs[i] = err
				return
			}
			if resp.StatusCode != fiber.StatusOK {
				errs[i] = fmt.Errorf("GET %s: status %d", target, resp.StatusCode)
			}
			if err := resp.Body.Close(); err != nil && errs[i] == nil {
				errs[i] = err
			}
		})
	}
	close(start)
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, uint64(1), learnedRevision(app), "one new triple, one bump")
	require.Contains(t, chainParams(t, modelOperation(t, mountedSpec(t, app), "/x", "get")), "header:X-Region")
}

func Test_OpenAPI_LearnBindingsKeepRoutesApart(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	LearnBindings(app)
	app.Use(func(c fiber.Ctx) error { return c.Next() })
	app.Get("/public", listUsers)
	app.Use(func(c fiber.Ctx) error { var h tenantOnly; _ = c.Bind().Header(&h); return c.Next() }) //nolint:errcheck // learned, not checked
	app.Use("/api", func(c fiber.Ctx) error { return c.Next() })
	app.Get("/api", func(c fiber.Ctx) error { var h orderHeaders; _ = c.Bind().Header(&h); return nil }) //nolint:errcheck // learned, not checked
	app.Get("/api/orders", listUsers)
	app.Use(New())
	apptest.Expect(t, app, "/api", fiber.StatusOK)
	spec := mountedSpec(t, app)
	require.Contains(t, chainParams(t, modelOperation(t, spec, "/api", "get")), "header:X-Region")
	orders := chainParams(t, modelOperation(t, spec, "/api/orders", "get"))
	require.NotContains(t, orders, "header:X-Region", "what GET /api binds is not what the Use route of /api binds")
	require.Contains(t, orders, "header:X-Tenant", "the second Use route of / covers /api/orders")
	require.NotContains(t, chainParams(t, modelOperation(t, spec, "/public", "get")), "header:X-Tenant",
		"the Use route of / in front of /public never bound it")
}

func Test_OpenAPI_LearnBindingsSurviveAMergedRegistration(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	LearnBindings(app)
	app.Use(New()) // first, so that POST /orders stays the last route of its stack, which a registration merges into
	app.Post("/orders", func(c fiber.Ctx) error { var h tenantOnly; return c.Bind().Header(&h) })
	apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/orders"), fiber.StatusOK)
	app.Post("/orders", listUsers)
	routes := app.GetRoutes(true)
	require.Len(t, routes, 1)
	require.Len(t, routes[0].Handlers, 2, "the registration merged into the route, which moved its handlers")
	require.Contains(t, chainParams(t, modelOperation(t, mountedSpec(t, app), "/orders", "post")), "header:X-Tenant")
}

func Test_OpenAPI_LearnBindingsDocumentBodies(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	LearnBindings(app)
	app.Post("/learned", func(c fiber.Ctx) error { var v modelUser; return c.Bind().JSON(&v) })
	app.Use(New())
	apptest.Expect(t, app, rfJSONPost("/learned", `{}`), fiber.StatusOK)
	op := modelOperation(t, mountedSpec(t, app), "/learned", "post")
	require.Equal(t, componentRef("modelUser"), contentSchema(t, requireMap(t, op["requestBody"])), "a learned body")
}

func Test_OpenAPI_LearnBindingsPerMethod(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	LearnBindings(app)
	app.Use("/o", headersThenNext[tenantOnly])
	app.Add([]string{fiber.MethodPost, fiber.MethodPut}, "/o", bindHeaders[modelHeaders])
	app.Use(New())
	apptest.Expect(t, app, apptest.Req(fiber.MethodPut, "/o"), fiber.StatusOK)
	spec := mountedSpec(t, app)
	put := chainParams(t, modelOperation(t, spec, "/o", "put"))
	require.Contains(t, put, "header:X-Trace-Id", "the method requested")
	require.Contains(t, put, "header:X-Tenant")
	post := chainParams(t, modelOperation(t, spec, "/o", "post"))
	require.NotContains(t, post, "header:X-Trace-Id", "each method of a route is a route of its own")
	require.NotContains(t, post, "header:X-Tenant", "a Use handler's bind covers only the methods it ran for")
}

// Test_OpenAPI_LearnBindingsKeepTheOrderFirstLearned pins the order a route keeps its learned binds in, which
// decides a parameter clash: the order they were first made, a struct bound twice the same way in its first place.
func Test_OpenAPI_LearnBindingsKeepTheOrderFirstLearned(t *testing.T) {
	t.Parallel()
	ordersOnDemand := func(c fiber.Ctx) error {
		if fiber.Query[string](c, "orders") != "" {
			return headersThenNext[orderHeaders](c)
		}
		return c.Next()
	}
	for _, tc := range []struct {
		register func(app *fiber.App)
		name     string
		targets  []string // the requests made, in order
	}{
		{
			// tenantHeader's second bind is its first: orderHeaders, bound in between, comes after it.
			name: "a struct bound twice",
			register: func(app *fiber.App) {
				app.Get("/x", headersThenNext[tenantHeader], headersThenNext[orderHeaders], bindHeaders[tenantHeader])
			},
			targets: []string{"/x"},
		},
		{
			// orderHeaders' handler runs first, but its bind is learned after tenantHeader's.
			name:     "a bind a later request makes",
			register: func(app *fiber.App) { app.Get("/x", ordersOnDemand, bindHeaders[tenantHeader]) },
			targets:  []string{"/x", "/x?orders=1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			LearnBindings(app)
			tc.register(app)
			app.Use(New())
			for _, target := range tc.targets {
				apptest.Expect(t, app, apptest.Req(fiber.MethodGet, target, apptest.WithHeader("X-Tenant", "acme")), fiber.StatusOK)
			}
			tenant := chainParams(t, modelOperation(t, mountedSpec(t, app), "/x", "get"))["header:X-Tenant"]
			require.Equal(t, true, tenant["required"], "orderHeaders' X-Tenant, learned last, wins the clash")
			require.NotContains(t, tenant, "description", "not tenantHeader's")
		})
	}
}

func Test_OpenAPI_LearnBindingsUnderTheRouteMatchedLast(t *testing.T) {
	t.Parallel()
	bindAfterNext := func(c fiber.Ctx) error { err := c.Next(); var h orderHeaders; _ = c.Bind().Header(&h); return err } //nolint:errcheck // learned, not checked
	for _, tc := range []struct {
		register func(app *fiber.App)
		want     map[string]bool // whether each route documents what was bound
		name     string
		target   string
		status   int
	}{
		{
			name: "a 404 with openapi.New after the routes, whose route covers nothing", target: "/api/nope", status: fiber.StatusNotFound,
			register: func(app *fiber.App) {
				app.Use("/api", passThrough)
				app.Get("/api/orders", listUsers)
				app.Get("/api/users", listUsers)
				app.Use(New())
			},
			want: map[string]bool{"/api/orders": false, "/api/users": false},
		},
		{
			name: "a 404 with openapi.New before the routes: the last Use route passed covers its prefix", target: "/api/nope", status: fiber.StatusNotFound,
			register: func(app *fiber.App) {
				app.Use(New())
				app.Use("/api", passThrough)
				app.Get("/api/orders", listUsers)
				app.Get("/api/users", listUsers)
			},
			want: map[string]bool{"/api/orders": true, "/api/users": true},
		},
		{
			name: "a Use handler's bind after c.Next() returns, under the route c.Next() reached", target: "/api/orders", status: fiber.StatusOK,
			register: func(app *fiber.App) {
				app.Use("/api", bindAfterNext)
				app.Get("/api/orders", listUsers)
				app.Get("/api/users", listUsers)
				app.Use(New())
			},
			want: map[string]bool{"/api/orders": true, "/api/users": false},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
				var h orderHeaders
				_ = c.Bind().Header(&h) //nolint:errcheck // learned, not checked
				return fiber.DefaultErrorHandler(c, err)
			}})
			LearnBindings(app)
			tc.register(app)
			apptest.Expect(t, app, tc.target, tc.status)
			require.Equal(t, uint64(1), learnedRevision(app), "stored in every case; only the route differs")
			spec := mountedSpec(t, app)
			for path, documents := range tc.want {
				require.Equal(t, documents, chainParams(t, modelOperation(t, spec, path, "get"))["header:X-Region"] != nil, path)
			}
		})
	}
}

func Test_OpenAPI_LearnBindingsOncePerApp(t *testing.T) {
	t.Parallel()
	require.PanicsWithValue(t, "openapi: LearnBindings needs an app", func() { LearnBindings(nil) })
	app := fiber.New()
	LearnBindings(app)
	app.Get("/x", bindHeaders[tenantOnly])
	apptest.Expect(t, app, "/x", fiber.StatusOK)
	LearnBindings(app)
	require.Equal(t, uint64(1), learnedRevision(app), "the second call keeps what the first one learned")
}

func Test_OpenAPI_LearnBindingsNeedsAMatchedRoute(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	LearnBindings(app)
	// A context with no route answers c.Route() with a route made anew for each call, from the request's path.
	require.NoError(t, apptest.Ctx(t, app).Bind().Header(&tenantOnly{}))
	require.Equal(t, uint64(0), learnedRevision(app))
}

func Test_learnedStore_IgnoresWhatNoStructDocuments(t *testing.T) {
	t.Parallel()
	route := &fiber.Route{Method: fiber.MethodGet, Path: "/", Handlers: []fiber.Handler{listUsers}}
	for _, tc := range []struct {
		route *fiber.Route
		out   any
		name  string
	}{
		{name: "a map, as the logger's ${reqHeaders} binds", route: route, out: &map[string][]string{}},
		{name: "nil", route: route},
		{name: "a struct, not a pointer to one", route: route, out: tenantOnly{}},
		{name: "a pointer to a string", route: route, out: new(string)},
		{name: "no route", out: &tenantOnly{}},
		{name: "a route without handlers, as on a context with no route", route: &fiber.Route{Path: "/anything"}, out: &tenantOnly{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var store learnedStore
			store.learn(tc.route, fiber.BindData{Out: tc.out, Source: fiber.BindSourceHeader})
			require.Zero(t, store.revision.Load())
			require.Empty(t, store.snapshot())
		})
	}
}

func Test_learnedStore_StoresEachBindOfARouteOnce(t *testing.T) {
	t.Parallel()
	var store learnedStore
	route := &fiber.Route{Method: fiber.MethodGet, Path: "/", Handlers: []fiber.Handler{listUsers}}
	entry := store.route(route)
	header := learnedBind{typ: reflect.TypeFor[orderHeaders](), source: fiber.BindSourceHeader}
	query := learnedBind{typ: reflect.TypeFor[tagFilter](), source: fiber.BindSourceQuery}
	store.add(entry, header)
	store.add(entry, header) // as a concurrent request does that saw the bind before the first one stored it
	store.add(entry, query)
	require.Equal(t, uint64(2), store.revision.Load(), "only a bind stored moves the revision on")
	want := map[learnedKey][]bindDoc{learnedKeyOf(route): {
		{model: orderHeaders{}, source: fiber.BindSourceHeader}, {model: tagFilter{}, source: fiber.BindSourceQuery},
	}}
	require.Equal(t, want, store.snapshot())
}

// Test_learnedStore_KnownBindAllocatesNothing stays sequential: testing.AllocsPerRun panics in a parallel test.
func Test_learnedStore_KnownBindAllocatesNothing(t *testing.T) {
	var store learnedStore
	route := &fiber.Route{Method: fiber.MethodGet, Path: "/", Handlers: []fiber.Handler{listUsers}}
	data := fiber.BindData{Out: &tagFilter{}, Source: fiber.BindSourceQuery}
	store.learn(route, data)
	require.Zero(t, apptest.FewestAllocs(3, 100, func() { store.learn(route, data) }), "a known bind is a lookup")
	require.Equal(t, uint64(1), store.revision.Load())
	want := map[learnedKey][]bindDoc{learnedKeyOf(route): {{model: tagFilter{}, source: fiber.BindSourceQuery}}}
	require.Equal(t, want, store.snapshot(), "the model is a zero value of the struct")
}

func Benchmark_OpenAPI_LearnBindings(b *testing.B) {
	var store learnedStore
	route := &fiber.Route{Method: fiber.MethodGet, Path: "/", Handlers: []fiber.Handler{listUsers}}
	data := fiber.BindData{Out: &orderHeaders{}, Source: fiber.BindSourceHeader}
	store.learn(route, data)
	b.ReportAllocs()
	for b.Loop() {
		store.learn(route, data)
	}
}
