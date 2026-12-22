package openapi

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/healthcheck"
	"github.com/gofiber/fiber/v3/middleware/keyauth"
	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/require"
)

// tagFilter has a slice field, so two values of it cannot be compared with ==.
type tagFilter struct {
	Tags []string `query:"tags"`
}

func Test_OpenAPI_LearnBindingsDocumentsWhatRan(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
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
	Learn(app)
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
	Learn(app)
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
	Learn(app)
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
	Learn(app)
	app.Domain("api.example.com").Get("/d", func(c fiber.Ctx) error { var h orderHeaders; _ = c.Bind().Header(&h); return nil }) //nolint:errcheck // learned, not checked
	app.Use(New())
	apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/d", apptest.WithHost("api.example.com")), fiber.StatusOK)
	require.Contains(t, chainParams(t, modelOperation(t, mountedSpec(t, app), "/d", "get")), "header:X-Region")
}

func Test_OpenAPI_LearnBindingsStoresATripleOnce(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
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
	Learn(app)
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
	Learn(app)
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
	Learn(app)
	app.Post("/learned", func(c fiber.Ctx) error { var v modelUser; return c.Bind().JSON(&v) })
	app.Use(New())
	apptest.Expect(t, app, rfJSONPost("/learned", `{}`), fiber.StatusOK)
	op := modelOperation(t, mountedSpec(t, app), "/learned", "post")
	require.Equal(t, componentRef("modelUser"), contentSchema(t, requireMap(t, op["requestBody"])), "a learned body")
}

func Test_OpenAPI_LearnBindingsPerMethod(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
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
			Learn(app)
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
			Learn(app)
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
	require.PanicsWithValue(t, "openapi: Learn needs an app", func() { Learn(nil) })
	app := fiber.New()
	Learn(app)
	app.Get("/x", bindHeaders[tenantOnly])
	apptest.Expect(t, app, "/x", fiber.StatusOK)
	Learn(app)
	require.Equal(t, uint64(1), learnedRevision(app), "the second call keeps what the first one learned")
}

func Test_OpenAPI_LearnBindingsNeedsAMatchedRoute(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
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
	want := map[learnedKey]learnedDocs{learnedKeyOf(route): {binds: []bindDoc{
		{model: orderHeaders{}, source: fiber.BindSourceHeader}, {model: tagFilter{}, source: fiber.BindSourceQuery},
	}}}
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
	want := map[learnedKey]learnedDocs{learnedKeyOf(route): {binds: []bindDoc{{model: tagFilter{}, source: fiber.BindSourceQuery}}}}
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

// learnUser is what the handlers of the tests of learned responses send.
type learnUser struct {
	Name string `json:"name"`
}

type learnOther struct {
	ID int `json:"id"`
}

// learnErrorHandler answers every error as JSON, with the status of a *fiber.Error.
func learnErrorHandler(c fiber.Ctx, err error) error {
	status := fiber.StatusInternalServerError
	if failed, ok := errors.AsType[*fiber.Error](err); ok {
		status = failed.Code
	}
	return c.Status(status).JSON(fiber.Map{"error": err.Error()})
}

// createLearnUser answers 201 with a user, 409 for ?taken=1 and 400 for ?bad=1.
func createLearnUser(c fiber.Ctx) error {
	switch {
	case fiber.Query[bool](c, "taken"):
		return fiber.NewError(fiber.StatusConflict, "name taken")
	case fiber.Query[bool](c, "bad"):
		return fiber.ErrBadRequest
	default:
		return c.Status(fiber.StatusCreated).JSON(&learnUser{Name: "john"})
	}
}

// learnedError is the schema of what learnErrorHandler sends.
func learnedError() map[string]any {
	return map[string]any{
		"type": "object", "properties": map[string]any{"error": map[string]any{"type": "string"}}, "required": []any{"error"},
	}
}

func Test_OpenAPI_LearnDocumentsResponses(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{ErrorHandler: learnErrorHandler})
	Learn(app)
	app.Post("/users", createLearnUser)
	app.Post("/other", createLearnUser) // same handler, never requested
	app.Use(New())
	statuses := func(path string) []string {
		return rfKeys(chainResponses(t, modelOperation(t, mountedSpec(t, app), path, "post")))
	}
	rev := app.RoutesRevision()
	require.ElementsMatch(t, []string{"200"}, statuses("/users"), "nothing ran yet")
	apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/users?taken=1"), fiber.StatusConflict)
	require.ElementsMatch(t, []string{"200", "409"}, statuses("/users"), "an error does not tell what a success is")
	apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/users"), fiber.StatusCreated)
	require.ElementsMatch(t, []string{"201", "409"}, statuses("/users"), "the 200 was a guess")
	require.ElementsMatch(t, []string{"200"}, statuses("/other"), "learned per route")
	require.Equal(t, rev, app.RoutesRevision(), "learning leaves the routes revision alone")

	spec := mountedSpec(t, app)
	created := rfResp(t, spec, "/users", "post", "201")
	require.Equal(t, "Created", created["description"])
	require.Equal(t, []string{fiber.MIMEApplicationJSON}, rfKeys(requireMap(t, created["content"])), "without the charset")
	require.Equal(t, componentRef("learnUser"), contentSchema(t, created))
	require.Contains(t, modelSchemas(t, spec), "learnUser")
	require.Equal(t, learnedError(), contentSchema(t, rfResp(t, spec, "/users", "post", "409")))

	generated, err := Generate(app)
	require.NoError(t, err)
	require.NotContains(t, string(generated), "learnUser", "Generate leaves out what was learned")
}

func Test_OpenAPI_LearnedResponsePrecedence(t *testing.T) {
	t.Parallel()
	declared := map[string]any{"type": "string"}
	other := map[int]RouteResponse{fiber.StatusConflict: {Description: "Configured", Schema: declared}}
	marker := func(c fiber.Ctx) error { return c.Next() }
	autoTenant := func(c fiber.Ctx) error { var h orderHeaders; return c.Bind().WithAutoHandling().Header(&h) }
	auth := keyauth.New(keyauth.Config{
		Validator:    func(fiber.Ctx, string) (bool, error) { return true, nil },
		ErrorHandler: func(c fiber.Ctx, _ error) error { return learnErrorHandler(c, fiber.ErrUnauthorized) },
	})
	for _, tc := range []struct {
		register func(app *fiber.App)
		check    func(t *testing.T, resp map[string]any)
		name     string
		method   string // POST when empty
		target   string
		status   string
		cfg      Config
	}{
		{
			name: "Returns wins", target: "/users", status: "201",
			register: func(app *fiber.App) {
				Doc(app.Post("/users", createLearnUser)).Returns(fiber.StatusCreated, learnOther{})
			},
			check: func(t *testing.T, resp map[string]any) {
				t.Helper()
				require.Equal(t, componentRef("learnOther"), contentSchema(t, resp))
			},
		},
		{
			name: "ErrorsFrom wins", target: "/users?taken=1", status: "409",
			register: func(app *fiber.App) {
				Doc(app.Post("/users", createLearnUser)).ErrorsFrom(fiber.NewError(fiber.StatusConflict, "Declared"))
			},
			check: func(t *testing.T, resp map[string]any) {
				t.Helper()
				require.Equal(t, "Declared", resp["description"])
			},
		},
		{
			name: "beside what the route declares for another status", target: "/users?taken=1", status: "409",
			register: func(app *fiber.App) {
				Doc(app.Post("/users", createLearnUser)).Returns(fiber.StatusCreated, learnOther{})
			},
		},
		{
			name: "over Defaults", target: "/users?taken=1", status: "409",
			register: func(app *fiber.App) { app.Post("/users", createLearnUser) },
			cfg:      Config{Defaults: []Defaults{{PathPrefix: "/", Responses: other}}},
		},
		{
			name: "over Config.Middleware", target: "/users?taken=1", status: "409",
			register: func(app *fiber.App) { app.Post("/users", marker, createLearnUser) },
			cfg:      Config{Middleware: []MiddlewareDoc{{Name: "marker", Handler: marker, Responses: other}}},
		},
		{
			name: "over the 400 of a failed bind", target: "/users", status: "400",
			register: func(app *fiber.App) { app.Post("/users", autoTenant) },
		},
		{
			name: "over what a healthcheck route is known to answer", method: fiber.MethodGet, target: "/users", status: "200",
			register: func(app *fiber.App) {
				app.Get("/users", healthcheck.New(healthcheck.Config{ResponseFormat: healthcheck.FormatJSON}))
			},
			check: func(t *testing.T, resp map[string]any) {
				t.Helper()
				require.Equal(t, []string{fiber.MIMEApplicationJSON}, rfKeys(requireMap(t, resp["content"])))
			},
		},
		{
			name: "over the 401 of keyauth, which keeps its challenge", target: "/users", status: "401",
			register: func(app *fiber.App) { app.Post("/users", auth, createLearnUser) },
			check: func(t *testing.T, resp map[string]any) {
				t.Helper()
				require.Equal(t, learnedError(), contentSchema(t, resp))
				require.Contains(t, chainHeaders(t, resp), fiber.HeaderWWWAuthenticate)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{ErrorHandler: learnErrorHandler})
			Learn(app)
			tc.register(app)
			app.Use(New(tc.cfg))
			method := cmp.Or(tc.method, fiber.MethodPost)
			apptest.Do(t, app, apptest.Req(method, tc.target))
			require.NotZero(t, learnedRevision(app))
			spec := mountedSpec(t, app)
			resp := rfResp(t, spec, "/users", strings.ToLower(method), tc.status)
			if tc.check == nil {
				require.Equal(t, learnedError(), contentSchema(t, resp))
				return
			}
			tc.check(t, resp)
			document, err := json.Marshal(spec)
			require.NoError(t, err)
			require.NotContains(t, string(document), "learnUser", "what loses leaves no schema")
		})
	}
}

func Test_OpenAPI_LearnSkipsResponses(t *testing.T) {
	t.Parallel()
	refuse := func(c fiber.Ctx) error { return c.Status(fiber.StatusForbidden).JSON(learnUser{}) }
	for _, tc := range []struct {
		register func(app *fiber.App)
		name     string
		method   string // GET when empty
		target   string
		status   int
	}{
		{name: "of a Use handler, whose refusals say nothing about one route", target: "/api/x", status: fiber.StatusForbidden, register: func(app *fiber.App) {
			app.Use("/api", refuse)
			app.Get("/api/x", listUsers)
		}},
		{name: "to a request no route matched", target: "/api/nope", status: fiber.StatusNotFound, register: func(app *fiber.App) {
			app.Use("/api", passThrough)
			app.Get("/api/x", listUsers)
		}},
		{name: "to a request no route matched, not even a Use route", target: "/nope", status: fiber.StatusNotFound, register: func(app *fiber.App) { app.Get("/x", listUsers) }},
		{name: "of a typed route", target: "/x", status: fiber.StatusOK, register: func(app *fiber.App) {
			Typed(app, fiber.MethodGet, "/x", func(fiber.Ctx, *Empty) (*learnUser, error) { return &learnUser{}, nil })
		}},
		{name: "of an automatic HEAD route", method: fiber.MethodHead, target: "/x", status: fiber.StatusOK, register: func(app *fiber.App) {
			app.Get("/x", func(c fiber.Ctx) error { return c.JSON(learnUser{}) })
		}},
		{name: "with a content type that is none", target: "/x", status: fiber.StatusOK, register: func(app *fiber.App) {
			app.Get("/x", func(c fiber.Ctx) error { return c.JSON(learnUser{}, "json") })
		}},
		{name: "that encode nothing", target: "/x", status: fiber.StatusOK, register: func(app *fiber.App) { app.Get("/x", func(c fiber.Ctx) error { return c.SendString("x") }) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{ErrorHandler: learnErrorHandler})
			Learn(app)
			tc.register(app)
			apptest.Expect(t, app, apptest.Req(cmp.Or(tc.method, fiber.MethodGet), tc.target), tc.status)
			require.Zero(t, learnedRevision(app))
		})
	}
}

// Test_OpenAPI_LearnEveryAnswer pins what several answers of one route add up to: each media type of a status has its
// own schema, a handler that encodes before it fails documents both answers, and the wrapper a Use handler encodes
// after the route ran counts for the route.
func Test_OpenAPI_LearnEveryAnswer(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{ErrorHandler: learnErrorHandler})
	Learn(app)
	app.Get("/formats", func(c fiber.Ctx) error { return c.AutoFormat(learnUser{}) })
	app.Get("/fails", func(c fiber.Ctx) error {
		if err := c.JSON(learnUser{}); err != nil {
			return err
		}
		return fiber.ErrTeapot
	})
	app.Use("/wrapped", func(c fiber.Ctx) error {
		if err := c.Next(); err != nil {
			return err
		}
		return c.JSON(fiber.Map{"data": json.RawMessage(c.Response().Body())})
	})
	app.Get("/wrapped/x", func(c fiber.Ctx) error { return c.SendString("1") })
	app.Use(New())
	for _, accept := range []string{fiber.MIMEApplicationJSON, fiber.MIMEApplicationXML} {
		apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/formats", apptest.WithHeader(fiber.HeaderAccept, accept)), fiber.StatusOK)
	}
	apptest.Expect(t, app, "/fails", fiber.StatusTeapot)
	apptest.Expect(t, app, "/wrapped/x", fiber.StatusOK)
	spec := mountedSpec(t, app)
	formats := requireMap(t, rfResp(t, spec, "/formats", "get", "200")["content"])
	require.Equal(t, map[string]any{"schema": componentRef("learnUser")}, formats[fiber.MIMEApplicationJSON])
	require.Equal(t, map[string]any{"schema": componentRef("learnUser_xml")}, formats[fiber.MIMEApplicationXML])
	require.Equal(t, learnedError(), contentSchema(t, rfResp(t, spec, "/fails", "get", "418")))
	require.Equal(t, componentRef("learnUser"), contentSchema(t, rfResp(t, spec, "/fails", "get", "200")))
	require.Contains(t, contentSchema(t, rfResp(t, spec, "/wrapped/x", "get", "200"))["properties"], "data")
}

func Test_OpenAPI_LearnResponsesOfMountedAndDomainRoutes(t *testing.T) {
	t.Parallel()
	app, sub := fiber.New(), fiber.New()
	Learn(app)
	answer := func(c fiber.Ctx) error { return c.JSON([]learnUser{}) }
	sub.Get("/users", answer)
	app.Use("/v1", sub)
	app.Domain("api.example.com").Get("/d", answer)
	app.Use(New())
	apptest.Expect(t, app, "/v1/users", fiber.StatusOK)
	apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/d", apptest.WithHost("api.example.com")), fiber.StatusOK)
	spec := mountedSpec(t, app)
	for _, path := range []string{"/v1/users", "/d"} {
		require.Equal(t, map[string]any{"type": "array", "items": componentRef("learnUser")}, contentSchema(t, rfResp(t, spec, path, "get", "200")), path)
	}
}

// Test_OpenAPI_LearnEchoedMap pins that a handler that answers with a map the client sent neither publishes the data
// it is keyed by nor lets the client grow the store: the document is built again a bounded number of times.
func Test_OpenAPI_LearnEchoedMap(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Post("/echo", func(c fiber.Ctx) error {
		var sent map[string]any
		if err := c.Bind().JSON(&sent); err != nil {
			return err
		}
		return c.JSON(sent)
	})
	app.Use(New())
	for i := range 200 {
		apptest.Expect(t, app, rfJSONPost("/echo", fmt.Sprintf(`{"key_%c%c": 1}`, 'a'+i%26, 'a'+i/26)), fiber.StatusOK)
	}
	apptest.Expect(t, app, rfJSONPost("/echo", `{"john@example.com": 1}`), fiber.StatusOK)
	require.LessOrEqual(t, learnedRevision(app), uint64(maxShapeKeys+2))
	require.Equal(t, map[string]any{"type": "object"}, contentSchema(t, rfResp(t, mountedSpec(t, app), "/echo", "post", "200")))
}

// Test_OpenAPI_LearnMapOfStructs pins that the keys of a map of a Go type stay out of the document, as the docs
// promise, also when the type has a field of untyped data.
func Test_OpenAPI_LearnMapOfStructs(t *testing.T) {
	t.Parallel()
	type account struct {
		Meta map[string]any `json:"meta"`
		Plan string         `json:"plan"`
	}
	app := fiber.New()
	Learn(app)
	app.Get("/x", func(c fiber.Ctx) error {
		return c.JSON(map[string]account{"alice.smith": {Meta: fiber.Map{"seats": 1}}, "bob_jones": {}})
	})
	app.Use(New())
	apptest.Expect(t, app, "/x", fiber.StatusOK)
	document := string(fetchSpecBody(t, app))
	require.NotContains(t, document, "alice")
	require.NotContains(t, document, "bob")
	require.Contains(t, document, "seats")
}

func Test_OpenAPI_LearnWhileServing(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Get("/x/:key", func(c fiber.Ctx) error { return c.JSON(fiber.Map{c.Params("key"): learnUser{}, "n": []any{1}}) })
	app.Use(New())
	var wg sync.WaitGroup
	for i := range 32 {
		target := "/x/" + string(rune('a'+i%8))
		if i%4 == 0 {
			target = "/openapi.json"
		}
		wg.Go(func() {
			resp, err := app.Test(apptest.Req(fiber.MethodGet, target))
			if err != nil {
				t.Error(err)
				return
			}
			if err := resp.Body.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	properties := requireMap(t, contentSchema(t, rfResp(t, mountedSpec(t, app), "/x/{key}", "get", "200"))["properties"])
	require.ElementsMatch(t, []string{"n", "b", "c", "d", "f", "g", "h"}, rfKeys(properties), "a and e were document requests")
}

func Test_learnedStore_KeepsABoundedNumberOfResponses(t *testing.T) {
	t.Parallel()
	var store learnedStore
	route := &fiber.Route{Method: fiber.MethodGet, Path: "/", Handlers: []fiber.Handler{listUsers}}
	for i := range maxLearnedResponses + 1 {
		store.learnResponse(route, fiber.EncodeData{Value: 1, MediaType: fmt.Sprintf("application/a%d+json", i), Status: fiber.StatusOK})
	}
	require.Len(t, store.snapshot()[learnedKeyOf(route)].responses, maxLearnedResponses)
	require.Equal(t, uint64(maxLearnedResponses), store.revision.Load())
	for _, status := range []int{0, 99, 600} {
		store.learnResponse(route, fiber.EncodeData{Value: 1, MediaType: fiber.MIMEApplicationJSON, Status: status})
	}
	require.Equal(t, uint64(maxLearnedResponses), store.revision.Load(), "no status of a response")
}

// Test_learnedStore_ClonesTheMediaType pins that a content type is copied: a handler can pass one that points into
// the buffer of the request, such as a header it read.
func Test_learnedStore_ClonesTheMediaType(t *testing.T) {
	t.Parallel()
	var store learnedStore
	route := &fiber.Route{Method: fiber.MethodGet, Path: "/", Handlers: []fiber.Handler{listUsers}}
	buffer := []byte("application/a+json; charset=utf-8")
	store.learnResponse(route, fiber.EncodeData{Value: 1, MediaType: utils.UnsafeString(buffer), Status: fiber.StatusOK})
	copy(buffer, "XXXXXXXXXXXXXXXXXX")
	require.Equal(t, "application/a+json", store.snapshot()[learnedKeyOf(route)].responses[0].mediaType)
	store.learnResponse(route, fiber.EncodeData{Value: 1, MediaType: "Application/A+JSON", Status: fiber.StatusOK})
	require.Equal(t, uint64(1), store.revision.Load(), "a media type in another case is the same")
}

// Test_learnedStore_KnownResponseAllocatesNothing stays sequential: testing.AllocsPerRun panics in a parallel test.
func Test_learnedStore_KnownResponseAllocatesNothing(t *testing.T) {
	var store learnedStore
	route := &fiber.Route{Method: fiber.MethodGet, Path: "/", Handlers: []fiber.Handler{listUsers}}
	data := fiber.EncodeData{Value: &learnUser{}, MediaType: fiber.MIMEApplicationJSONCharsetUTF8, Status: fiber.StatusCreated}
	store.learnResponse(route, data)
	require.Zero(t, apptest.FewestAllocs(3, 100, func() { store.learnResponse(route, data) }))
	require.Equal(t, uint64(1), store.revision.Load())
}

func Benchmark_OpenAPI_LearnResponses(b *testing.B) {
	route := &fiber.Route{Method: fiber.MethodGet, Path: "/", Handlers: []fiber.Handler{listUsers}}
	for _, bc := range []struct {
		value any
		name  string
	}{
		{name: "struct", value: &learnUser{}},
		{name: "map", value: fiber.Map{"data": &learnUser{}, "count": 1, "next": nil}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			var store learnedStore
			data := fiber.EncodeData{Value: bc.value, MediaType: fiber.MIMEApplicationJSONCharsetUTF8, Status: fiber.StatusOK}
			store.learnResponse(route, data)
			b.ReportAllocs()
			for b.Loop() {
				store.learnResponse(route, data)
			}
		})
	}
}
