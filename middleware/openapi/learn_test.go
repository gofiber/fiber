package openapi

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/requestwatch"
	"github.com/gofiber/fiber/v3/middleware/healthcheck"
	"github.com/gofiber/fiber/v3/middleware/keyauth"
	"github.com/gofiber/fiber/v3/middleware/requestid"
	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// tagFilter has a slice field, so two values of it cannot be compared with ==.
type tagFilter struct {
	Tags []string `query:"tags"`
}

// learnedBindCount counts the binds learned for the routes of app.
func learnedBindCount(app *fiber.App) int {
	count := 0
	for _, docs := range learnedSnapshot(app) {
		count += len(docs.binds)
	}
	return count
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
	require.Zero(t, learnedBindCount(app), "neither Typed's own binds nor its middleware's are stored")
}

func Test_OpenAPI_LearnBindingsCoverTypedRoutes(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Use("/t", func(c fiber.Ctx) error { var h tenantOnly; _ = c.Bind().Header(&h); return c.Next() }) //nolint:errcheck // learned, not checked
	Typed(app, fiber.MethodPost, "/t/:id", func(_ fiber.Ctx, _ *userRequest) (*Empty, error) { return &Empty{}, nil })
	app.Use(New())
	apptest.Expect(t, app, rfJSONPost("/t/1?q=x", `{"name":"a"}`), fiber.StatusNoContent)
	require.Equal(t, 1, learnedBindCount(app), "the Use bind, and none of the typed route's own")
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
	require.Equal(t, 1, learnedBindCount(app), "one new triple, stored once")
	require.Equal(t, uint64(2), learnedRevision(app), "one bump for the bind and one for the answer")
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

// Test_OpenAPI_LearnInAnyOrder pins that the document only depends on what the requests showed and not on their order,
// so that the instances of an app agree. The last handler of a route wins if two bind the same parameter.
func Test_OpenAPI_LearnInAnyOrder(t *testing.T) {
	t.Parallel()
	document := func(targets ...string) string {
		app := fiber.New()
		Learn(app)
		app.Get("/x", func(c fiber.Ctx) error {
			if c.Query("orders") != "" {
				return headersThenNext[orderHeaders](c)
			}
			return c.Next()
		}, headersThenNext[tenantHeader], func(c fiber.Ctx) error {
			switch c.Query("kind") {
			case "text":
				fiber.Query[int](c, "limit")
				c.Get("X-Trace")
				return c.JSON("a")
			case "one":
				type part struct{ One int }
				type item struct{ Parts []part }
				fiber.Query[bool](c, "limit")
				c.Get("x-trace")
				return c.JSON(item{})
			case "two":
				type part struct{ Two int }
				type item struct{ Parts []part }
				c.Cookies("theme")
				return c.JSON(item{})
			case "both":
				type part struct{ One, Two int }
				type item struct{ Parts []part }
				return c.JSON(item{})
			case "number":
				type code int
				return c.JSON(code(1))
			case "word":
				type code string
				return c.JSON(code("a"))
			case "embedded":
				type Inner struct{ A int }
				type outer struct{ Inner }
				return c.JSON(fiber.Map{"outer": outer{}})
			case "nested":
				type Inner struct{ A int }
				type outer struct{ Inner Inner }
				return c.JSON(fiber.Map{"outer": outer{}})
			case "names":
				type table map[string]int
				return c.JSON(fiber.Map{"table": table{}})
			case "numbers":
				type table map[int]int
				return c.JSON(fiber.Map{"table": table{}})
			case "v1":
				type user struct{ One int }
				return c.JSON(user{}, "application/vnd.acme.v1+json")
			case "v2":
				type user struct{ Two int }
				return c.JSON(user{}, "application/vnd.acme.v2+json")
			default:
				return c.JSON(fiber.Map{"n": 1})
			}
		})
		app.Use(New())
		for _, target := range targets {
			apptest.Expect(t, app, apptest.Req(fiber.MethodGet, target, apptest.WithHeader("X-Tenant", "acme")), fiber.StatusOK)
		}
		return string(fetchSpecBody(t, app))
	}
	targets := []string{"/x", "/x?orders=1"}
	for _, kind := range []string{"text", "one", "two", "both", "number", "word", "embedded", "nested", "names", "numbers", "v1", "v2"} {
		targets = append(targets, "/x?kind="+kind)
	}
	want := document(targets...)
	require.Contains(t, want, "Optional here", "the later handler binds X-Tenant as tenantHeader does")
	require.Contains(t, want, `"table":{"anyOf":[`, "the responses stay within the limits, so the order of their types shows")
	for range targets {
		targets = append(targets[1:], targets[0])
		require.JSONEq(t, want, document(targets...), targets)
	}
	slices.Reverse(targets)
	require.JSONEq(t, want, document(targets...), targets)
}

func Test_OpenAPI_LearnBindingsOncePerApp(t *testing.T) {
	t.Parallel()
	require.PanicsWithValue(t, "openapi: Learn needs an app", func() { Learn(nil) })
	app := fiber.New()
	Learn(app)
	app.Get("/x", bindHeaders[tenantOnly])
	apptest.Expect(t, app, "/x", fiber.StatusOK)
	Learn(app)
	require.Equal(t, 1, learnedBindCount(app), "the second call keeps what the first one learned")
}

func Test_OpenAPI_LearnBindingsNeedsAMatchedRoute(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	// A context with no route answers c.Route() with a route made anew for each call, from the request's path.
	require.NoError(t, apptest.Ctx(t, app).Bind().Header(&tenantOnly{}))
	require.Equal(t, uint64(0), learnedRevision(app))
}

// serveRoute runs handler as the handler of GET /x, so that its context has a route.
func serveRoute(app *fiber.App, handler func(c fiber.Ctx)) {
	app.Get("/x", func(c fiber.Ctx) error { handler(c); return nil })
	fctx := &fasthttp.RequestCtx{}
	fctx.Request.SetRequestURI("/x")
	app.Handler()(fctx)
}

func Test_learnedStore_IgnoresWhatNoStructDocuments(t *testing.T) {
	t.Parallel()
	for name, out := range map[string]any{
		"a map, as the logger's ${reqHeaders} binds": &map[string][]string{},
		"nil":                            nil,
		"a struct, not a pointer to one": tenantOnly{},
		"a pointer to a string":          new(string),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			var store learnedStore
			serveRoute(app, func(c fiber.Ctx) { store.Bind(c, 0, requestwatch.Bind{Out: out, Source: fiber.BindSourceHeader}) })
			require.Zero(t, store.revision.Load())
			require.Empty(t, store.snapshot())
		})
	}
}

// Test_learnedStore_KnownBindAllocatesNothing stays sequential: testing.AllocsPerRun panics in a parallel test.
func Test_learnedStore_KnownBindAllocatesNothing(t *testing.T) {
	app := fiber.New()
	var store learnedStore
	data := requestwatch.Bind{Out: &tagFilter{}, Source: fiber.BindSourceQuery}
	serveRoute(app, func(c fiber.Ctx) {
		store.Bind(c, 1, data)
		require.Zero(t, apptest.FewestAllocs(3, 100, func() { store.Bind(c, 1, data) }), "a known bind is a lookup")
		require.Equal(t, uint64(1), store.revision.Load())
		store.Bind(c, 0, data)
		require.Equal(t, uint64(2), store.revision.Load(), "another handler makes it too")
		bind := bindDoc{model: tagFilter{}, source: fiber.BindSourceQuery}
		second := bind
		second.handler = 1
		want := map[learnedKey]learnedDocs{learnedKeyOf(c.Route()): {binds: []bindDoc{bind, second}}}
		require.Equal(t, want, store.snapshot(), "the model is a zero value of the struct")
	})
}

func Benchmark_OpenAPI_LearnBindings(b *testing.B) {
	app := fiber.New()
	var store learnedStore
	data := requestwatch.Bind{Out: &orderHeaders{}, Source: fiber.BindSourceHeader}
	serveRoute(app, func(c fiber.Ctx) {
		store.Bind(c, 0, data)
		b.ReportAllocs()
		for b.Loop() {
			store.Bind(c, 0, data)
		}
	})
}

// learnUser is the value that handlers send in the tests of learned responses.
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
	configured := func(t *testing.T, resp map[string]any) {
		t.Helper()
		require.Equal(t, "Configured", resp["description"])
		require.Equal(t, declared, contentSchema(t, resp))
	}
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
			name: "Defaults win", target: "/users?taken=1", status: "409",
			register: func(app *fiber.App) { app.Post("/users", createLearnUser) },
			cfg:      Config{Defaults: []Defaults{{PathPrefix: "/", Responses: other}}},
			check:    configured,
		},
		{
			name: "Config.Middleware wins", target: "/users?taken=1", status: "409",
			register: func(app *fiber.App) { app.Post("/users", marker, createLearnUser) },
			cfg:      Config{Middleware: []MiddlewareDoc{{Name: "marker", Handler: marker, Responses: other}}},
			check:    configured,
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

// Test_OpenAPI_LearnTheAnswerSent pins how several answers of one route are combined. Each media type of a status has
// its own schema. If a Use handler wraps an answer after the route ran, only the wrapper is documented.
func Test_OpenAPI_LearnTheAnswerSent(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Get("/formats", func(c fiber.Ctx) error { return c.AutoFormat(learnUser{}) })
	app.Use("/wrapped", func(c fiber.Ctx) error {
		if err := c.Next(); err != nil {
			return err
		}
		return c.JSON(fiber.Map{"data": json.RawMessage(c.Response().Body())})
	})
	app.Get("/wrapped/x", func(c fiber.Ctx) error { return c.JSON(learnUser{}) })
	app.Use(New())
	for _, accept := range []string{fiber.MIMEApplicationJSON, fiber.MIMEApplicationXML} {
		apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/formats", apptest.WithHeader(fiber.HeaderAccept, accept)), fiber.StatusOK)
	}
	for range 2 {
		apptest.Expect(t, app, "/wrapped/x", fiber.StatusOK)
	}
	require.Equal(t, uint64(3), learnedRevision(app), "two formats and a wrapper")
	spec := mountedSpec(t, app)
	formats := requireMap(t, rfResp(t, spec, "/formats", "get", "200")["content"])
	require.Equal(t, map[string]any{"schema": componentRef("learnUser")}, formats[fiber.MIMEApplicationJSON])
	require.Equal(t, map[string]any{"schema": componentRef("learnUser_xml")}, formats[fiber.MIMEApplicationXML])
	require.Equal(t, map[string]any{"type": "object", "properties": map[string]any{"data": map[string]any{}}, "required": []any{"data"}},
		contentSchema(t, rfResp(t, spec, "/wrapped/x", "get", "200")))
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

// echoMap sends back a map from the client.
func echoMap(c fiber.Ctx) error {
	var sent map[string]any
	if err := c.Bind().JSON(&sent); err != nil {
		return err
	}
	return c.JSON(sent)
}

// Test_OpenAPI_LearnEchoedMap pins that a handler that sends back a map from the client does not publish the data that
// the map uses as keys, and that the client cannot grow the store: the document is only rebuilt a limited number of
// times.
func Test_OpenAPI_LearnEchoedMap(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Post("/echo", echoMap)
	app.Use(New())
	for i := range 200 {
		apptest.Expect(t, app, rfJSONPost("/echo", fmt.Sprintf(`{"key_%c%c": 1}`, 'a'+i%26, 'a'+i/26)), fiber.StatusOK)
	}
	apptest.Expect(t, app, rfJSONPost("/echo", `{"john@example.com": 1}`), fiber.StatusOK)
	require.LessOrEqual(t, learnedRevision(app), uint64(maxShapeKeys+2))
	require.Equal(t, map[string]any{"type": "object"}, contentSchema(t, rfResp(t, mountedSpec(t, app), "/echo", "post", "200")))
}

// Test_OpenAPI_InferKey pins that Config.InferKey keeps the keys of a client out of a document at any depth. If Learn has
// the config as well, a client cannot turn the described object into a plain one either, whatever it sends.
func Test_OpenAPI_InferKey(t *testing.T) {
	t.Parallel()
	object := func(properties map[string]any, required ...any) map[string]any {
		return map[string]any{"type": "object", "properties": properties, "required": required}
	}
	number, text := map[string]any{"type": "number"}, map[string]any{"type": "string"}
	tags := map[string]any{"type": "array", "items": object(map[string]any{"id": number}, "id")}
	own := Config{InferKey: func(route *fiber.Route, key string) bool {
		return route.Path != "/echo" || slices.Contains([]string{"name", "tags", "id"}, key)
	}}
	many := numberedMap(maxShapeKeys + 1)
	many["name"] = "x"
	manyKeys, err := json.Marshal(many)
	require.NoError(t, err)
	for _, tc := range []struct {
		learn    []Config
		internal map[string]any // what a second document without the filter says
		name     string
		sent     []string
	}{
		{
			name: "given to Learn", learn: []Config{own}, internal: object(map[string]any{"name": text, "tags": tags}, "name"),
			sent: []string{`{"name": "x", "tags": [{"id": 1, "bob": 2}]}`, `{"name": "x", "alice": 1}`, `{"name": "x", "john@example.com": 1}`, string(manyKeys)},
		},
		{
			name: "of one document only", internal: object(map[string]any{"name": text, "alice": number, "tags": tags}, "name"),
			sent: []string{`{"name": "x", "tags": [{"id": 1}]}`, `{"name": "x", "alice": 1}`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			Learn(app, tc.learn...)
			app.Post("/echo", echoMap)
			app.Use(New(own))
			app.Use(New(Config{Path: "/internal.json"}))
			for _, sent := range tc.sent {
				apptest.Expect(t, app, rfJSONPost("/echo", sent), fiber.StatusOK)
			}
			require.Equal(t, uint64(2), learnedRevision(app))
			for path, want := range map[string]map[string]any{"/openapi.json": object(map[string]any{"name": text, "tags": tags}, "name"), "/internal.json": tc.internal} {
				var spec map[string]any
				require.NoError(t, json.Unmarshal([]byte(apptest.Body(t, apptest.Expect(t, app, path, fiber.StatusOK))), &spec))
				require.Equal(t, want, contentSchema(t, rfResp(t, spec, "/echo", "post", "200")), path)
			}
		})
	}
}

// Test_OpenAPI_LearnMapOfStructs pins that the keys of a map of a Go type stay out of the document, as the docs
// promise, even if the type has a field of untyped data.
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
	app.Get("/x/:key", func(c fiber.Ctx) error {
		c.Query(c.Params("key"))
		return c.JSON(fiber.Map{c.Params("key"): learnUser{}, "n": []any{1}})
	})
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
	spec := mountedSpec(t, app)
	properties := requireMap(t, contentSchema(t, rfResp(t, spec, "/x/{key}", "get", "200"))["properties"])
	require.ElementsMatch(t, []string{"n", "b", "c", "d", "f", "g", "h"}, rfKeys(properties), "a and e were document requests")
	params := rfKeys(chainParams(t, modelOperation(t, spec, "/x/{key}", "get")))
	require.ElementsMatch(t, []string{"path:key", "query:b", "query:c", "query:d", "query:f", "query:g", "query:h"}, params)
}

func Test_learnedStore_KeepsABoundedNumberOfResponses(t *testing.T) {
	t.Parallel()
	var store learnedStore
	route := &fiber.Route{Method: fiber.MethodGet, Path: "/", Handlers: []fiber.Handler{listUsers}}
	for i := range maxLearnedResponses + 1 {
		store.learnResponse(store.route(route), learnedResponse{mediaType: fmt.Sprintf("image/a%d", i%maxMediaTypes), status: fiber.StatusOK + i/maxMediaTypes})
	}
	require.Len(t, store.snapshot()[learnedKeyOf(route)].responses, maxLearnedResponses)
	require.Equal(t, uint64(maxLearnedResponses), store.revision.Load())
}

// Test_learnedStore_ClonesTheMediaType pins that a content type is copied, because a handler can pass one that points
// into the request's buffer, such as a header it read.
func Test_learnedStore_ClonesTheMediaType(t *testing.T) {
	t.Parallel()
	var store learnedStore
	route := &fiber.Route{Method: fiber.MethodGet, Path: "/", Handlers: []fiber.Handler{listUsers}}
	buffer := []byte("application/a+json")
	store.learnResponse(store.route(route), learnedResponse{mediaType: utils.UnsafeString(buffer), status: fiber.StatusOK})
	copy(buffer, "XXXXXXXXXXXXXXXXXX")
	require.Equal(t, "application/a+json", store.snapshot()[learnedKeyOf(route)].responses[0].mediaType)
	store.learnResponse(store.route(route), learnedResponse{mediaType: "Application/A+JSON", status: fiber.StatusOK})
	require.Equal(t, uint64(1), store.revision.Load(), "a media type in another case is the same")
}

// Test_OpenAPI_LearnKnownRequestAllocatesNothing compares a request that has nothing new to learn with and without Learn.
// It stays sequential: testing.AllocsPerRun panics in a parallel test.
func Test_OpenAPI_LearnKnownRequestAllocatesNothing(t *testing.T) {
	answer := func(value any) fiber.Handler {
		return func(c fiber.Ctx) error { return c.Status(fiber.StatusCreated).JSON(value) }
	}
	for _, tc := range []struct {
		handler fiber.Handler
		name    string
	}{
		{name: "answers a struct", handler: answer(&learnUser{})},
		{name: "answers a map", handler: answer(fiber.Map{"data": &learnUser{}, "n": 1})},
		{name: "reads", handler: learnReading(func(c fiber.Ctx) {
			c.Query("page")
			fiber.Params[int](c, "id")
			c.Get("X-Tenant")
			c.Get("User-Agent")
			c.Cookies("theme")
		})},
	} {
		allocs := func(app *fiber.App) float64 {
			app.Get("/x/:id", tc.handler)
			handler, fctx := app.Handler(), &fasthttp.RequestCtx{}
			fctx.Request.SetRequestURI("/x/7?page=2")
			serve := func() { handler(fctx); fctx.ResetUserValues() }
			serve()
			learned := learnedRevision(app)
			fewest := apptest.FewestAllocs(200, 1, serve) // an average would round what sync.Pool drops under the race detector
			require.Equal(t, learned, learnedRevision(app), tc.name)
			return fewest
		}
		plain, learning := fiber.New(), fiber.New()
		Learn(learning)
		require.InDelta(t, allocs(plain), allocs(learning), 0.5, tc.name)
		require.NotZero(t, learnedRevision(learning), tc.name)
	}
}

// Benchmark_OpenAPI_LearnResponses serves a request whose answer is known, with and without Learn.
func Benchmark_OpenAPI_LearnResponses(b *testing.B) {
	for _, bc := range []struct {
		value any
		name  string
		learn bool
	}{
		{name: "struct/off", value: &learnUser{}},
		{name: "struct/on", value: &learnUser{}, learn: true},
		{name: "map/off", value: fiber.Map{"data": &learnUser{}, "count": 1, "next": nil}},
		{name: "map/on", value: fiber.Map{"data": &learnUser{}, "count": 1, "next": nil}, learn: true},
	} {
		b.Run(bc.name, func(b *testing.B) {
			app := fiber.New()
			if bc.learn {
				Learn(app)
			}
			app.Get("/x", func(c fiber.Ctx) error { return c.JSON(bc.value) })
			handler, fctx := app.Handler(), &fasthttp.RequestCtx{}
			fctx.Request.SetRequestURI("/x")
			b.ReportAllocs()
			for b.Loop() {
				handler(fctx)
				fctx.ResetUserValues()
			}
		})
	}
}

// Test_OpenAPI_ServeMux pins that the document reads the net/http patterns of an app that routes with http.ServeMux,
// for its paths and their parameters, the Use routes that cover them and what Learn learned for either.
func Test_OpenAPI_ServeMux(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{Router: fiber.RouterServeMux})
	Learn(app)
	app.Use("/orgs/{org}", func(c fiber.Ctx) error { var h tenantOnly; _ = c.Bind().Header(&h); return c.Next() }) //nolint:errcheck // learned, not checked
	app.Get("/orgs/{name}/repos/{repo}", func(c fiber.Ctx) error { var h orderHeaders; return c.Bind().WithAutoHandling().Header(&h) })
	for _, path := range []string{"/files/{path...}", "/files/{$}", "/{$}", "/images/", "/v1/name:verb"} {
		app.Get(path, listUsers)
	}
	app.Group("/orgs/{org}").Get("/teams", listUsers)
	app.Use(New(Config{Defaults: []Defaults{
		{PathPrefix: "/{$}", Tags: []string{"home"}},
		{PathPrefix: "/files/{$}", Tags: []string{"index"}},
		{PathPrefix: "/orgs/{name}/repos", Tags: []string{"repos"}},
	}}))
	apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/orgs/acme/repos/fiber", apptest.WithHeader("X-Tenant", "a")), fiber.StatusOK)

	spec := mountedSpec(t, app)
	paths := slices.Sorted(maps.Keys(requireMap(t, spec["paths"])))
	require.Equal(t, []string{"/", "/files/", "/files/{path}", "/images/", "/orgs/{name}/repos/{repo}", "/orgs/{org}/teams", "/v1/name:verb"}, paths)
	repo := modelOperation(t, spec, "/orgs/{name}/repos/{repo}", "get")
	require.Equal(t, []string{"header:X-Region", "header:X-Tenant", "path:name", "path:repo"}, paramKeys(t, repo))
	require.Equal(t, []any{"repos"}, repo["tags"], "by the prefix of Defaults")
	require.Equal(t, []any{"orgs"}, modelOperation(t, spec, "/orgs/{org}/teams", "get")["tags"], "by its group")
	for path, tags := range map[string]any{"/": []any{"home"}, "/files/": []any{"index"}, "/files/{path}": []any{"files"}, "/images/": nil} {
		require.Equal(t, tags, modelOperation(t, spec, path, "get")["tags"], "%s: {$} selects one path", path)
	}
	require.Equal(t, []string{"path:path"}, paramKeys(t, modelOperation(t, spec, "/files/{path}", "get")))

	mounted := fiber.New(fiber.Config{Router: fiber.RouterServeMux})
	mounted.Use([]string{"/{org}/docs", "/v1%3Abeta", "/café"}, New())
	for _, prefix := range []string{"/acme/docs", "/v1:beta", "/v1%3Abeta", "/caf%C3%A9"} {
		apptest.Expect(t, mounted, prefix+"/openapi.json", fiber.StatusOK)
	}
}

// Test_OpenAPI_ServeMux_Callbacks pins that the callbacks of the config get a route with the path it was registered with,
// the one that Learn gives them for it.
func Test_OpenAPI_ServeMux_Callbacks(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{Router: fiber.RouterServeMux})
	Learn(app)
	app.Get("/users/{id}", requestid.New(), func(c fiber.Ctx) error { return c.JSON(fiber.Map{"debug": c.Get("X-Debug")}) })
	got := make(map[string]string)
	see := func(callback string, route *fiber.Route) bool { got[callback] = route.Path; return true }
	app.Use(New(Config{
		Filter:          func(route *fiber.Route) bool { return see("Filter", route) },
		InferMiddleware: func(route *fiber.Route, _ string) bool { return see("InferMiddleware", route) },
		InferParameter:  func(route *fiber.Route, _ ParamLocation, _ string) bool { return see("InferParameter", route) },
		InferKey:        func(route *fiber.Route, _ string) bool { return see("InferKey", route) },
	}))
	apptest.Expect(t, app, "/users/7", fiber.StatusOK)
	mountedSpec(t, app)
	const path = "/users/{id}"
	require.Equal(t, map[string]string{"Filter": path, "InferMiddleware": path, "InferParameter": path, "InferKey": path}, got)
}
