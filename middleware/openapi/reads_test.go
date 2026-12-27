package openapi

import (
	"fmt"
	"io"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/csrf"
	"github.com/gofiber/fiber/v3/middleware/logger"
	"github.com/gofiber/fiber/v3/middleware/paginate"
	"github.com/gofiber/fiber/v3/middleware/requestid"
	"github.com/gofiber/fiber/v3/middleware/skip"
	"github.com/gofiber/fiber/v3/middleware/sse"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// learnReading is a handler that reads and answers.
func learnReading(read func(c fiber.Ctx)) fiber.Handler {
	return func(c fiber.Ctx) error { read(c); return c.SendStatus(fiber.StatusOK) }
}

// paramSchemas returns the schemas of the parameters of an operation, by location and name.
func paramSchemas(t *testing.T, op map[string]any) map[string]map[string]any {
	t.Helper()
	schemas := map[string]map[string]any{}
	for key, param := range chainParams(t, op) {
		schemas[key] = requireMap(t, param["schema"])
		in, _, _ := strings.Cut(key, ":")
		require.Equal(t, in == "path", param["required"], key)
	}
	return schemas
}

// Test_OpenAPI_LearnReads pins what the reads of a handler document: one optional parameter for each name, with the
// type it is parsed into.
func Test_OpenAPI_LearnReads(t *testing.T) {
	t.Parallel()
	typed := func(name string) map[string]any { return map[string]any{"type": name} }
	only := func(key string, schema map[string]any) map[string]map[string]any {
		return map[string]map[string]any{key: schema}
	}
	for _, tc := range []struct {
		read    func(c fiber.Ctx)
		declare func(doc *RouteDoc)
		// middleware is in front of the handler, passThrough when nil
		middleware fiber.Handler
		want       map[string]map[string]any
		name       string
		path       string // the route, /x when empty
		target     string // /x when empty
		published  string // the path in the document
		cfg        Config
	}{
		{name: "a query parameter", read: func(c fiber.Ctx) { c.Query("page") }, want: only("query:page", stringSchema)},
		{name: "a typed query parameter", read: func(c fiber.Ctx) { fiber.Query[int](c, "page") }, want: only("query:page", typed("integer"))},
		{name: "a flag", read: func(c fiber.Ctx) { fiber.Query(c, "all", true) }, want: only("query:all", typed("boolean"))},
		{name: "bytes, which are text here", read: func(c fiber.Ctx) { fiber.Query[[]byte](c, "q") }, want: only("query:q", stringSchema)},
		{name: "a typed read after one of text", read: func(c fiber.Ctx) { c.Query("page"); fiber.Query[int](c, "page") }, want: only("query:page", typed("integer"))},
		{name: "a typed read before one of text", read: func(c fiber.Ctx) { fiber.Query[int](c, "page"); c.Query("page") }, want: only("query:page", typed("integer"))},
		{name: "a header", read: func(c fiber.Ctx) { c.Get("X-Tenant"); c.Get("x-tenant") }, want: only("header:X-Tenant", stringSchema)},
		{name: "a typed header", read: func(c fiber.Ctx) { fiber.GetReqHeader[float64](c, "X-Rate") }, want: only("header:X-Rate", typed("number"))},
		{name: "a cookie", read: func(c fiber.Ctx) { c.Cookies("theme") }, want: only("cookie:theme", stringSchema)},
		{name: "a form value on a method without a body, which is looked for in the query", read: func(c fiber.Ctx) { c.FormValue("q") }, want: only("query:q", stringSchema)},
		{name: "a file on a method without a body", read: func(c fiber.Ctx) { _, _ = c.FormFile("f") }}, //nolint:errcheck // the request has no file
		{name: "a path parameter", path: "/x/:id", target: "/x/7", read: func(c fiber.Ctx) { c.Params("id") }, want: only("path:id", stringSchema)},
		{name: "a typed path parameter", path: "/x/:id", target: "/x/7", read: func(c fiber.Ctx) { fiber.Params[int](c, "ID") }, want: only("path:id", typed("integer"))},
		{name: "a path parameter the route constrains", path: "/x/:id<minLen(2)>", target: "/x/77", read: func(c fiber.Ctx) { fiber.Params[int](c, "id") }, want: only("path:id", map[string]any{"type": "string", "minLength": 2.0})},
		{name: "a path parameter the route does not have", read: func(c fiber.Ctx) { fiber.Params[int](c, "id") }},
		{name: "headers any client or proxy sends", read: func(c fiber.Ctx) {
			for _, name := range []string{
				"User-Agent", "user-agent", "Referer", "Host", "Origin", "Range", "If-None-Match", "If-Modified-Since", "X-Forwarded-For", "x-forwarded-proto", "Accept",
				"Accept-Language", "Content-Type", "Authorization", "Cookie", "Sec-Fetch-Site", "X-Requested-With", "X-Real-Ip", "X-Request-ID", "Traceparent", "CF-Connecting-IP",
			} {
				c.Get(name)
			}
		}},
		{name: "names that are data", read: func(c fiber.Ctx) {
			c.Query("john@example.com")
			c.Query("7f3c2a90-1111-2222")
			c.Query("")
			c.Get("X-2026-12-22")
			c.Get("bad name")
			c.Cookies("a=b")
			c.Query(strings.Repeat("a", maxFieldName+1))
		}},
		{name: "names with brackets", read: func(c fiber.Ctx) {
			for _, name := range []string{"filter[status]", "ids[]", "price[eur][min]", "filter[john@example.com]", "filter[status", "filter[status]x", "price[eur][1 2]"} {
				c.Query(name)
			}
		}, want: map[string]map[string]any{
			"query:filter[status]": stringSchema, "query:ids[]": stringSchema, "query:price[eur][min]": stringSchema,
		}},
		{
			name: "not what the route declares", declare: func(doc *RouteDoc) { doc.Parameter("page", ParamInQuery, false, typed("integer"), "The page") },
			read: func(c fiber.Ctx) { c.Query("page") }, want: only("query:page", typed("integer")),
		},
		{
			name: "not what Defaults document", cfg: Config{Defaults: []Defaults{{PathPrefix: "/", Parameters: []RouteParameter{{Name: "X-Tenant", In: ParamInHeader, Schema: typed("integer")}}}}},
			read: func(c fiber.Ctx) { c.Get("x-tenant") }, want: only("header:X-Tenant", typed("integer")),
		},
		{name: "not what a bound struct has", read: func(c fiber.Ctx) {
			var filter struct {
				Page int `query:"page"`
			}
			_ = c.Bind().Query(&filter) //nolint:errcheck // learned, not checked
			c.Query("page")
		}, want: only("query:page", typed("integer"))},
		{name: "not what a path item has", cfg: Config{PathItems: map[string]PathItem{"/x": {Parameters: []RouteParameter{
			{Name: "page", In: ParamInQuery, Required: true, Description: "The page", Schema: typed("integer")}, {Name: "X-Tenant", In: ParamInHeader},
		}}}}, read: func(c fiber.Ctx) {
			var h tenantOnly
			_ = c.Bind().Header(&h) //nolint:errcheck // learned, not checked
			c.Query("page")
		}},
		{name: "not a key of an object, or of a list, that is known", declare: func(doc *RouteDoc) {
			doc.Parameter("filter", ParamInQuery, false, typed("object"), "").Parameter("ids", ParamInQuery, false, typed("array"), "")
		}, read: func(c fiber.Ctx) { c.Query("filter[status]"); c.Query("ids[]") }, want: map[string]map[string]any{"query:filter": typed("object"), "query:ids": typed("array")}},
		{name: "a wildcard", path: "/x/*", target: "/x/7", published: "/x/{wildcard1}", read: func(c fiber.Ctx) { fiber.Params[int](c, "*") }, want: only("path:wildcard1", typed("integer"))},
		{name: "names of parameters that are data", path: "/x/:id", target: "/x/7", read: func(c fiber.Ctx) {
			for i := range 2 * maxLearnedReads {
				fiber.Params[int](c, "n"+string(rune('a'+i/26))+string(rune('a'+i%26)))
			}
			fiber.Params[int](c, "id")
		}, want: only("path:id", typed("integer"))},
		{name: "not what InferParameter leaves out", cfg: Config{InferParameter: func(route *fiber.Route, in ParamLocation, name string) bool {
			return route.Path != "/x" || in != ParamInHeader || name != "X-Debug"
		}}, read: func(c fiber.Ctx) { c.Get("X-Debug"); c.Query("page") }, want: only("query:page", stringSchema)},
		{
			name: "not the key of a scheme the route asks for", read: func(c fiber.Ctx) { c.Get("X-Api-Key"); c.Query("page") }, want: only("query:page", stringSchema),
			cfg: Config{SecuritySchemes: map[string]any{"key": map[string]any{"type": "apiKey", "in": "header", "name": "X-API-Key"}}, Security: []map[string][]string{{"key": {}}}},
		},
		{
			name: "the key of a scheme that the route does not ask for", read: func(c fiber.Ctx) { c.Get("X-Api-Key") }, want: only("header:X-Api-Key", stringSchema),
			cfg: Config{SecuritySchemes: map[string]any{"key": map[string]any{"type": "apiKey", "in": "header", "name": "X-API-Key"}}},
		},
		{
			name: "not the key that keyauth reads", middleware: keyAuthFrom(extractors.FromCustom("X-Key", func(fiber.Ctx) (string, error) { return "k", nil })),
			cfg:  Config{KeyAuthLookup: &APIKeyLookup{In: "header", Name: "X-Key"}},
			read: func(c fiber.Ctx) { c.Get("X-Key"); c.Query("page") }, want: only("query:page", stringSchema),
		},
		{name: "the cookie that csrf reads for the handler", middleware: csrf.New(csrf.Config{CookieName: "token"}), read: func(c fiber.Ctx) {
			_ = csrf.HandlerFromContext(c).DeleteToken(c) //nolint:errcheck // the request has no token
			c.Cookies("theme")
		}, want: only("cookie:theme", stringSchema)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path, target := "/x", "/x"
			if tc.path != "" {
				path, target = tc.path, tc.target
			}
			app := fiber.New()
			Learn(app)
			if tc.middleware == nil {
				tc.middleware = passThrough
			}
			route := app.Get(path, tc.middleware, learnReading(tc.read))
			if tc.declare != nil {
				tc.declare(Doc(route))
			}
			app.Use(New(tc.cfg))
			apptest.Expect(t, app, target, fiber.StatusOK)
			learned := learnedRevision(app)
			apptest.Expect(t, app, target, fiber.StatusOK)
			require.Equal(t, learned, learnedRevision(app), "what a second request shows is known")
			if tc.want == nil {
				tc.want = map[string]map[string]any{}
			}
			if tc.published == "" {
				tc.published = "/x"
				if tc.path != "" {
					tc.published = "/x/{id}"
				}
			}
			op := modelOperation(t, mountedSpec(t, app), tc.published, "get")
			require.Equal(t, tc.want, paramSchemas(t, op))
			require.NotContains(t, op, "requestBody")
		})
	}
}

// Test_OpenAPI_LearnReadsLeavePathItems pins that a path parameter that Config.PathItems declares does not get the type
// that a handler parses it into.
func Test_OpenAPI_LearnReadsLeavePathItems(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Get("/x/:id/:page", learnReading(func(c fiber.Ctx) { fiber.Params[int](c, "id"); fiber.Params[int](c, "page") }))
	app.Use(New(Config{PathItems: map[string]PathItem{"/x/{id}/{page}": {Parameters: []RouteParameter{
		{Name: "id", In: ParamInPath, Schema: map[string]any{"type": "string", "pattern": "^[0-9]+$"}},
	}}}}))
	apptest.Expect(t, app, "/x/7/1", fiber.StatusOK)
	require.Equal(t, map[string]map[string]any{"path:id": stringSchema, "path:page": {"type": "integer"}},
		paramSchemas(t, modelOperation(t, mountedSpec(t, app), "/x/{id}/{page}", "get")))
}

// Test_OpenAPI_LearnReadsStayOutOfGenerate pins that the result of Generate does not depend on the requests the app has
// served.
func Test_OpenAPI_LearnReadsStayOutOfGenerate(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Get("/x/:id", learnReading(func(c fiber.Ctx) { c.Query("page"); fiber.Params[int](c, "id") }))
	before, err := Generate(app)
	require.NoError(t, err)
	apptest.Expect(t, app, "/x/7", fiber.StatusOK)
	after, err := Generate(app)
	require.NoError(t, err)
	require.JSONEq(t, string(before), string(after))
}

// Test_OpenAPI_LearnReadsKeepsABoundedNumber pins that a route only keeps a limited number of names, because a handler
// can take them from the request, and that a name that the config of Learn refuses is not one of them.
func Test_OpenAPI_LearnReadsKeepsABoundedNumber(t *testing.T) {
	t.Parallel()
	name := func(i int) string { return "n" + string(rune('a'+i/26)) + string(rune('a'+i%26)) }
	last := name(maxLearnedReads + 9)
	params := func(config ...Config) []string {
		app := fiber.New()
		Learn(app, config...)
		app.Get("/x", learnReading(func(c fiber.Ctx) {
			for i := range maxLearnedReads + 10 {
				c.Query(name(i))
			}
		}))
		app.Use(New())
		apptest.Expect(t, app, "/x", fiber.StatusOK)
		return rfKeys(chainParams(t, modelOperation(t, mountedSpec(t, app), "/x", "get")))
	}
	require.Len(t, params(), maxLearnedReads)
	require.NotContains(t, params(), "query:"+last)
	require.Equal(t, []string{"query:" + last}, params(Config{InferParameter: func(_ *fiber.Route, in ParamLocation, key string) bool {
		return in == ParamInQuery && key == last
	}}))
}

// Test_OpenAPI_InferParameter pins that InferParameter is asked about the route that is documented, also for what a Use
// handler reads. So it makes no difference whether Learn or New has it. If both have one, a name needs both.
func Test_OpenAPI_InferParameter(t *testing.T) {
	t.Parallel()
	debug := func(route *fiber.Route, _ ParamLocation, name string) bool {
		return name != "X-Debug" || route.Path == "/stats"
	}
	trace := func(_ *fiber.Route, _ ParamLocation, name string) bool { return name != "X-Trace" }
	both := func(route *fiber.Route, in ParamLocation, name string) bool {
		return debug(route, in, name) && trace(route, in, name)
	}
	for name, configs := range map[string][2]Config{
		"in Learn":    {{InferParameter: both}},
		"in New":      {1: {InferParameter: both}},
		"one in each": {{InferParameter: debug}, {InferParameter: trace}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			Learn(app, configs[0])
			app.Use(func(c fiber.Ctx) error { c.Get("X-Debug"); c.Get("X-Tenant"); c.Get("X-Trace"); return c.Next() })
			app.Get("/x", listUsers)
			app.Get("/stats", listUsers)
			app.Use(New(configs[1]))
			apptest.Expect(t, app, "/nope", fiber.StatusNotFound)
			apptest.Expect(t, app, "/x", fiber.StatusOK)
			apptest.Expect(t, app, "/stats", fiber.StatusOK)
			spec := mountedSpec(t, app)
			require.Equal(t, []string{"header:X-Tenant"}, rfKeys(chainParams(t, modelOperation(t, spec, "/x", "get"))))
			require.ElementsMatch(t, []string{"header:X-Debug", "header:X-Tenant"}, rfKeys(chainParams(t, modelOperation(t, spec, "/stats", "get"))))
		})
	}
}

// Test_OpenAPI_LearnReadsClonesTheName pins that a name is copied, because a handler can take one from the request's
// buffer. That also goes for the names and keys that the config of Learn is asked about, which it may remember.
func Test_OpenAPI_LearnReadsClonesTheName(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	names, keys := make(map[string]bool), make(map[string]bool)
	Learn(app, Config{
		InferParameter: func(_ *fiber.Route, _ ParamLocation, name string) bool { names[name] = true; return true },
		InferKey:       func(_ *fiber.Route, key string) bool { keys[key] = true; return true },
	})
	app.Get("/x", func(c fiber.Ctx) error { by := c.Query("by"); c.Query(by); return c.JSON(fiber.Map{by: 1}) })
	app.Use(New())
	handler, fctx := app.Handler(), &fasthttp.RequestCtx{}
	for _, target := range []string{"/x?by=color", "/x?by=price"} {
		fctx.Request.Reset()
		fctx.Request.SetRequestURI(target)
		handler(fctx)
	}
	require.ElementsMatch(t, []string{"query:by", "query:color", "query:price"}, rfKeys(chainParams(t, modelOperation(t, mountedSpec(t, app), "/x", "get"))))
	require.Equal(t, map[string]bool{"by": true, "color": true, "price": true}, names)
	require.Equal(t, map[string]bool{"color": true, "price": true}, keys)
}

// Test_OpenAPI_LearnReadsOfWhom pins whose reads document a route: those of its own handlers and of the Use handlers in
// front of it, but not those of Fiber's own middleware, unless it runs a handler of the application.
func Test_OpenAPI_LearnReadsOfWhom(t *testing.T) {
	t.Parallel()
	tenant := func(c fiber.Ctx) error { c.Get("X-Tenant"); return c.Next() }
	page := learnReading(func(c fiber.Ctx) { c.Query("page") })
	streams := sse.New(sse.Config{Handler: func(c fiber.Ctx, _ *sse.Stream) error { c.Query("topic"); return nil }})
	for _, tc := range []struct {
		register func(app *fiber.App)
		want     map[string][]string // the parameters of each route once GET /api/x was requested
		name     string
	}{
		{name: "handlers of a mounted app", register: func(app *fiber.App) {
			sub := fiber.New()
			sub.Use(tenant)
			sub.Get("/x", page)
			app.Get("/x", page)
			app.Use("/api", sub)
		}, want: map[string][]string{"/api/x": {"header:X-Tenant", "query:page"}, "/x": {}}},
		{name: "handlers of a domain", register: func(app *fiber.App) {
			domain := app.Domain("example.com")
			domain.Use(tenant, logger.New(logger.Config{Stream: io.Discard, Format: "${query:debug}"}))
			domain.Get("/api/x", page)
			app.Get("/api/y", page)
		}, want: map[string][]string{"/api/x": {"header:X-Tenant", "query:page"}, "/api/y": {}}},
		{name: "handlers of the route", register: func(app *fiber.App) { app.Get("/api/x", tenant, page) }, want: map[string][]string{"/api/x": {"header:X-Tenant", "query:page"}}},
		{name: "a Use handler, on the routes it covers", register: func(app *fiber.App) {
			app.Use("/api", tenant)
			app.Get("/api/x", page)
			app.Get("/api/y", page)
			app.Get("/other", page)
		}, want: map[string][]string{"/api/x": {"header:X-Tenant", "query:page"}, "/api/y": {"header:X-Tenant"}, "/other": {}}},
		{name: "a Use handler, on the routes whose parameter is the one it reads", register: func(app *fiber.App) {
			app.Use("/:scope", func(c fiber.Ctx) error {
				var p struct {
					Scope int `uri:"scope"`
				}
				_ = c.Bind().URI(&p) //nolint:errcheck // learned, not checked
				fiber.Params[int](c, "scope")
				return c.Next()
			})
			app.Get("/api/x", page)
			app.Get("/:scope/y", page)
			app.Get("/:org/z/:scope", page)
		}, want: map[string][]string{"/api/x": {"query:page"}, "/{scope}/y": {"path:scope=integer"}, "/{org}/z/{scope}": {"path:org=string", "path:scope=string"}}},
		{name: "a Use handler, for the parameters that are the ones it binds", register: func(app *fiber.App) {
			app.Use("/:scope/:id", func(c fiber.Ctx) error {
				var p struct {
					Scope int `uri:"scope"`
					ID    int `uri:"id"`
				}
				_, _ = c.Bind().URI(&p), c.Bind().All(&p) //nolint:errcheck // learned, not checked
				return c.Next()
			})
			app.Get("/api/x", page)
			app.Get("/:scope/:other/:id", page)
		}, want: map[string][]string{"/api/x": {"query:page"}, "/{scope}/{other}/{id}": {"path:scope=integer", "path:other=string", "path:id=string"}}},
		{name: "a middleware that recovers", register: func(app *fiber.App) {
			app.Use(func(c fiber.Ctx) (err error) { //nolint:nonamedreturns // set once a handler panicked
				defer func() {
					if recover() != nil {
						c.Get("X-Trace")
						err = c.SendStatus(fiber.StatusOK)
					}
				}()
				return c.Next()
			})
			app.Get("/api/x", func(c fiber.Ctx) error { c.Query("page"); panic("x") })
		}, want: map[string][]string{"/api/x": {"query:page"}}},
		{name: "the Next function of openapi.New", register: func(app *fiber.App) {
			app.Use(New(Config{Next: func(c fiber.Ctx) bool { return c.Get("X-Docs") == "off" }}))
			app.Get("/api/x", page)
		}, want: map[string][]string{"/api/x": {"query:page"}}},
		{name: "a handler after c.Next()", register: func(app *fiber.App) {
			app.Use(func(c fiber.Ctx) error { err := c.Next(); c.Get("X-After"); return err })
			app.Get("/api/x", page)
		}, want: map[string][]string{"/api/x": {"query:page"}}},
		{name: "a handler that has restarted the routing", register: func(app *fiber.App) {
			app.Get("/api/x", func(c fiber.Ctx) error { c.Path("/y"); err := c.RestartRouting(); c.Query("late"); return err })
			app.Get("/y", page)
		}, want: map[string][]string{"/api/x": {}, "/y": {"query:page"}}},
		{name: "a logger", register: func(app *fiber.App) {
			app.Use(logger.New(logger.Config{Stream: io.Discard, Format: "${reqHeader:X-Trace} ${query:debug} ${cookie:who}"}))
			app.Get("/api/x", page)
		}, want: map[string][]string{"/api/x": {"query:page"}}},
		{name: "middleware that documents what it reads", register: func(app *fiber.App) {
			app.Use(requestid.New(requestid.Config{Header: "X-Trace"}))
			app.Get("/api/x", paginate.New(paginate.Config{SortKey: "sort", AllowedSorts: []string{"id"}}), learnReading(func(fiber.Ctx) {}))
		}, want: map[string][]string{"/api/x": {"query:page", "query:limit", "query:offset", "query:cursor", "query:sort"}}},
		{name: "an extractor in a middleware of the application", register: func(app *fiber.App) {
			token := extractors.FromCookie("token")
			app.Use(func(c fiber.Ctx) error { _, _ = token.Extract(c); return c.Next() }) //nolint:errcheck // learned, not checked
			app.Get("/api/x", page)
		}, want: map[string][]string{"/api/x": {"cookie:token", "query:page"}}},
		{name: "a handler in timeout", register: func(app *fiber.App) { app.Get("/api/x", timeout.New(page, timeout.Config{Timeout: time.Minute})) }, want: map[string][]string{"/api/x": {"query:page"}}},
		{name: "a handler in skip", register: func(app *fiber.App) {
			app.Use(skip.New(tenant, func(fiber.Ctx) bool { return false }))
			app.Get("/api/x", page)
		}, want: map[string][]string{"/api/x": {"header:X-Tenant", "query:page"}}},
		{name: "a handler of events", register: func(app *fiber.App) {
			app.Use(passThrough)
			app.Get("/api/x", streams)
		}, want: map[string][]string{"/api/x": {"query:topic"}}},
		{name: "a logger in front of a handler of events", register: func(app *fiber.App) {
			app.Use(logger.New(logger.Config{Stream: io.Discard, Format: "${query:debug}"}))
			app.Use(func(c fiber.Ctx) error { err := c.Next(); c.Get("X-After"); return err })
			app.Get("/api/x", streams)
		}, want: map[string][]string{"/api/x": {"query:topic"}}},
		{name: "a logger beside a handler that refuses the request", register: func(app *fiber.App) {
			app.Use("/api", logger.New(logger.Config{Stream: io.Discard, Format: "${query:debug}"}))
			app.Use("/api", func(c fiber.Ctx) error { c.Get("X-Key"); return c.SendStatus(fiber.StatusOK) })
			app.Get("/api/x", page)
		}, want: map[string][]string{"/api/x": {"header:X-Key"}}},
		{name: "a logger of the route", register: func(app *fiber.App) {
			app.Get("/api/x", logger.New(logger.Config{Stream: io.Discard, Format: "${query:debug}"}), page)
		}, want: map[string][]string{"/api/x": {"query:page"}}},
	} {
		for kind, newApp := range map[string]func(config ...fiber.Config) *fiber.App{"default context": fiber.New, "custom context": learnCustomCtxApp} {
			t.Run(tc.name+", "+kind, func(t *testing.T) {
				t.Parallel()
				app := newApp()
				Learn(app)
				tc.register(app)
				app.Use(New())
				apptest.Expect(t, app, "/api/x", fiber.StatusOK)
				spec := mountedSpec(t, app)
				for path, want := range tc.want {
					var got []string
					for key, schema := range paramSchemas(t, modelOperation(t, spec, path, "get")) {
						if strings.HasPrefix(key, "path:") {
							key += "=" + requireString(t, schema["type"])
						}
						got = append(got, key)
					}
					require.ElementsMatch(t, want, got, path)
				}
			})
		}
	}
}

// Test_OpenAPI_LearnReadsOfTypedRoutes pins that a typed route also documents what its handler reads in addition to its
// request. A strict one does not, because it would refuse such a parameter.
func Test_OpenAPI_LearnReadsOfTypedRoutes(t *testing.T) {
	t.Parallel()
	type filter struct {
		Page int `query:"page"`
	}
	list := func(c fiber.Ctx, in *filter) (*filter, error) {
		c.Query("debug")
		c.Query("page")
		c.Get("X-Tenant")
		return in, nil
	}
	app := fiber.New()
	Learn(app)
	Typed(app, fiber.MethodGet, "/typed", list)
	Typed(app, fiber.MethodGet, "/strict", list, WithStrict())
	app.Use(New())
	apptest.Expect(t, app, "/typed", fiber.StatusOK)
	apptest.Expect(t, app, "/strict", fiber.StatusOK)
	spec := mountedSpec(t, app)
	typed := paramSchemas(t, modelOperation(t, spec, "/typed", "get"))
	require.Equal(t, map[string]map[string]any{"query:page": {"type": "integer"}, "query:debug": stringSchema, "header:X-Tenant": stringSchema}, typed)
	require.ElementsMatch(t, []string{"query:page", "header:X-Tenant"}, rfKeys(chainParams(t, modelOperation(t, spec, "/strict", "get"))))
}

// Test_OpenAPI_LearnReadForms pins the body that FormValue and FormFile document, alone and beside a bound form.
func Test_OpenAPI_LearnReadForms(t *testing.T) {
	t.Parallel()
	type profile struct {
		Name string `form:"name" json:"name"`
	}
	type search struct {
		Price struct {
			Min int `form:"min"`
		} `form:"price"`
	}
	object := func(properties map[string]any) map[string]any {
		return map[string]any{"type": "object", "properties": properties}
	}
	file := map[string]any{"type": "string", "format": "binary"}
	title, avatar := map[string]any{"title": stringSchema}, map[string]any{"avatar": file}
	both := maps.Clone(title)
	maps.Copy(both, avatar)
	forms := func(schema map[string]any) map[string]any {
		return map[string]any{fiber.MIMEApplicationForm: map[string]any{"schema": schema}, fiber.MIMEMultipartForm: map[string]any{"schema": schema}}
	}
	uploads := func(schema map[string]any) map[string]any {
		return map[string]any{fiber.MIMEMultipartForm: map[string]any{"schema": schema}}
	}
	readTitle := func(c fiber.Ctx) { c.FormValue("title") }
	readAvatar := func(c fiber.Ctx) { _, _ = c.FormFile("avatar") }                    //nolint:errcheck // learned, not checked
	bindForm := func(c fiber.Ctx) { var p profile; _ = c.Bind().Form(&p) }             //nolint:errcheck // learned, not checked
	bindBody := func(c fiber.Ctx) { var p profile; _ = c.Bind().Body(&p) }             //nolint:errcheck // learned, not checked
	bindFilter := func(c fiber.Ctx) { var s search; _ = c.Bind().Form(&s) }            //nolint:errcheck // learned, not checked
	bindAll := func(c fiber.Ctx) { var p profile; _ = c.Bind().All(&p) }               //nolint:errcheck // learned, not checked
	bindJSON := func(c fiber.Ctx) { var p profile; _ = c.Bind().JSON(&p) }             //nolint:errcheck // learned, not checked
	readName := func(c fiber.Ctx) { c.FormValue("name"); c.FormValue("me@home.test") } // a name that the struct has, and one that is data
	inForm := componentRef("profile_form")
	priceEncoding := map[string]any{"price": map[string]any{"style": "deepObject", "explode": true}}
	for _, tc := range []struct {
		declare func(doc *RouteDoc)
		want    map[string]any // the content of the body
		name    string
		reads   []func(c fiber.Ctx)
		cfg     Config
	}{
		{name: "a value", reads: []func(fiber.Ctx){readTitle}, want: forms(object(title))},
		{name: "a file", reads: []func(fiber.Ctx){readAvatar}, want: uploads(object(avatar))},
		{name: "a value and a file", reads: []func(fiber.Ctx){readTitle, readAvatar}, want: uploads(object(both))},
		{name: "a file beside a bound form", reads: []func(fiber.Ctx){bindForm, readName, readAvatar}, want: uploads(map[string]any{"allOf": []any{inForm, object(avatar)}})},
		{name: "a value beside a bound form", reads: []func(fiber.Ctx){readTitle, bindForm}, want: forms(map[string]any{"allOf": []any{inForm, object(title)}})},
		{name: "a file beside a bound body, which can be JSON as well", reads: []func(fiber.Ctx){bindBody, readAvatar}, want: map[string]any{
			fiber.MIMEApplicationJSON: map[string]any{"schema": componentRef("profile")},
			fiber.MIMEMultipartForm:   map[string]any{"schema": map[string]any{"allOf": []any{inForm, object(avatar)}}},
		}},
		{name: "a value beside a bound body that has it", reads: []func(fiber.Ctx){bindBody, readName}, want: map[string]any{
			fiber.MIMEApplicationJSON: map[string]any{"schema": componentRef("profile")},
			fiber.MIMEApplicationForm: map[string]any{"schema": inForm}, fiber.MIMEMultipartForm: map[string]any{"schema": inForm},
		}},
		{name: "a file beside all that is bound", reads: []func(fiber.Ctx){bindAll, readAvatar}, want: map[string]any{
			fiber.MIMEApplicationJSON: map[string]any{"schema": componentRef("profile")},
			fiber.MIMEMultipartForm:   map[string]any{"schema": map[string]any{"allOf": []any{inForm, object(avatar)}}},
		}},
		{name: "a file that is also read as a value", reads: []func(fiber.Ctx){readAvatar, func(c fiber.Ctx) { c.FormValue("avatar") }}, want: uploads(object(avatar))},
		{name: "a value that is also read as a file", reads: []func(fiber.Ctx){func(c fiber.Ctx) { c.FormValue("avatar") }, readAvatar}, want: uploads(object(avatar))},
		{name: "a key of a bound object", reads: []func(fiber.Ctx){bindFilter, func(c fiber.Ctx) { c.FormValue("price[min]") }}, want: map[string]any{
			fiber.MIMEApplicationForm: map[string]any{"schema": componentRef("search_form"), "encoding": priceEncoding}, fiber.MIMEMultipartForm: map[string]any{"schema": componentRef("search_form"), "encoding": priceEncoding},
		}},
		{name: "a file beside a bound form with a nested struct, which keeps its encoding", reads: []func(fiber.Ctx){bindFilter, readAvatar}, want: map[string]any{
			fiber.MIMEMultipartForm: map[string]any{
				"schema": map[string]any{"allOf": []any{componentRef("search_form"), object(avatar)}}, "encoding": priceEncoding,
			},
		}},
		{name: "a value beside a bound form that has it", reads: []func(fiber.Ctx){bindForm, readName}, want: forms(inForm)},
		{name: "a value beside bound JSON", reads: []func(fiber.Ctx){bindJSON, readTitle}, want: map[string]any{fiber.MIMEApplicationJSON: map[string]any{"schema": componentRef("profile")}}},
		{name: "not what InferParameter leaves out", reads: []func(fiber.Ctx){readTitle, readAvatar}, want: uploads(object(avatar)), cfg: Config{
			InferParameter: func(_ *fiber.Route, in ParamLocation, name string) bool { return in != "form" || name != "title" },
		}},
		{name: "a value under a declared form type", reads: []func(fiber.Ctx){readTitle}, declare: func(doc *RouteDoc) { doc.Consumes(fiber.MIMEMultipartForm) }, want: uploads(object(title))},
		{name: "a value under a declared type that is no form", reads: []func(fiber.Ctx){readTitle}, declare: func(doc *RouteDoc) { doc.Consumes(fiber.MIMEApplicationJSON) }, want: map[string]any{
			fiber.MIMEApplicationJSON: map[string]any{},
		}},
		{name: "a value of a declared body", reads: []func(fiber.Ctx){readTitle}, declare: func(doc *RouteDoc) { doc.Accepts(profile{}) }, want: map[string]any{
			fiber.MIMEApplicationJSON: map[string]any{"schema": componentRef("profile")},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			Learn(app)
			route := app.Post("/x", learnReading(func(c fiber.Ctx) {
				for _, read := range tc.reads {
					read(c)
				}
			}))
			if tc.declare != nil {
				tc.declare(Doc(route))
			}
			app.Use(New(tc.cfg))
			apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/x"), fiber.StatusOK)
			op := modelOperation(t, mountedSpec(t, app), "/x", "post")
			body := requireMap(t, op["requestBody"])
			require.Equal(t, tc.want, body["content"])
			require.Empty(t, chainParams(t, op))
		})
	}
}

// Test_OpenAPI_LearnReadsTakeTheType pins that if a Use handler reads a value as text and the route parses it, the type
// of the route is documented.
func Test_OpenAPI_LearnReadsTakeTheType(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Use(func(c fiber.Ctx) error { c.Query("page"); return c.Next() })
	app.Get("/x", learnReading(func(c fiber.Ctx) { fiber.Query[int](c, "page") }))
	app.Get("/y", listUsers)
	app.Use(New())
	for path, typ := range map[string]string{"/x": "integer", "/y": "string"} {
		apptest.Expect(t, app, path, fiber.StatusOK)
		want := map[string]map[string]any{"query:page": {"type": typ}}
		require.Equal(t, want, paramSchemas(t, modelOperation(t, mountedSpec(t, app), path, "get")), path)
	}
}

// Test_OpenAPI_LearnRenamedPathParameters pins that a type is documented for the parameter that has the name in the
// pattern of the route. The document can call another one so, because it has one path for both methods.
func Test_OpenAPI_LearnRenamedPathParameters(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Get("/read/:a/:b", listUsers)
	app.Post("/read/:b/:a", learnReading(func(c fiber.Ctx) { fiber.Params[int](c, "b"); fiber.Params[bool](c, "a") }))
	app.Use("/bound/:a", func(c fiber.Ctx) error {
		var p struct {
			A int `uri:"a"`
		}
		_ = c.Bind().URI(&p) //nolint:errcheck // learned, not checked
		return c.Next()
	})
	app.Get("/bound/:id/:a", listUsers)
	app.Post("/bound/:b/:c", listUsers)
	app.Use(New())
	for path, want := range map[string]map[string]map[string]any{
		"/read/{a}/{b}":   {"path:a": {"type": "integer"}, "path:b": {"type": "boolean"}},
		"/bound/{id}/{a}": {"path:id": {"type": "string"}, "path:a": {"type": "string"}},
	} {
		apptest.Expect(t, app, apptest.Req(fiber.MethodPost, strings.NewReplacer("{", "", "}", "").Replace(path)), fiber.StatusOK)
		require.Equal(t, want, paramSchemas(t, modelOperation(t, mountedSpec(t, app), path, "post")), path)
	}
}

// Test_OpenAPI_LearnReadFormOfAMiddleware pins that a form value that a Use handler reads, such as a method override,
// does not give every route behind it a form.
func Test_OpenAPI_LearnReadFormOfAMiddleware(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Use(func(c fiber.Ctx) error { c.FormValue("_method"); return c.Next() })
	app.Post("/x", listUsers)
	app.Use(New())
	apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/x"), fiber.StatusOK)
	op := modelOperation(t, mountedSpec(t, app), "/x", "post")
	require.NotContains(t, op, "requestBody")
	require.Empty(t, chainParams(t, op))
}

// Test_OpenAPI_LearnKnownReadAllocatesNothing stays sequential: testing.AllocsPerRun panics in a parallel test.
func Test_OpenAPI_LearnKnownReadAllocatesNothing(t *testing.T) {
	app := fiber.New()
	Learn(app)
	app.Get("/x/:id", learnReading(func(c fiber.Ctx) {
		c.Query("page")
		fiber.Params[int](c, "id")
		c.Get("X-Tenant")
		c.Get("User-Agent")
		c.Cookies("theme")
	}))
	handler, fctx := app.Handler(), &fasthttp.RequestCtx{}
	fctx.Request.SetRequestURI("/x/7?page=2")
	serve := func() { handler(fctx); fctx.ResetUserValues() }
	serve()
	require.Zero(t, apptest.FewestAllocs(200, 1, serve)) // an average would count what sync.Pool drops under the race detector
	require.NotZero(t, learnedRevision(app))
}

// Test_OpenAPI_LearnIgnoresWhatRunsAfterNext pins that nothing is documented for reads and binds after c.Next() has
// returned or in the app's error handler, because c.Route() may then return the route of another handler.
func Test_OpenAPI_LearnIgnoresWhatRunsAfterNext(t *testing.T) {
	t.Parallel()
	look := func(c fiber.Ctx) {
		var h orderHeaders
		_ = c.Bind().Header(&h) //nolint:errcheck // learned, not checked
		c.Get("X-Trace")
	}
	app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error { look(c); return fiber.DefaultErrorHandler(c, err) }})
	Learn(app)
	app.Use(New())
	app.Use("/api", func(c fiber.Ctx) error { err := c.Next(); look(c); return err })
	app.Get("/api/orders", listUsers)
	app.Get("/api/fails", func(fiber.Ctx) error { return fiber.ErrTeapot })
	for target, status := range map[string]int{"/api/orders": fiber.StatusOK, "/api/fails": fiber.StatusTeapot, "/api/nope": fiber.StatusNotFound, "/nope": fiber.StatusNotFound} {
		apptest.Expect(t, app, target, status)
	}
	require.Zero(t, learnedBindCount(app))
	spec := mountedSpec(t, app)
	for _, path := range []string{"/api/orders", "/api/fails"} {
		require.Empty(t, chainParams(t, modelOperation(t, spec, path, "get")), path)
	}
}

func Benchmark_OpenAPI_LearnReads(b *testing.B) {
	for _, learn := range []bool{false, true} {
		b.Run(fmt.Sprintf("learn=%t", learn), func(b *testing.B) {
			app := fiber.New()
			if learn {
				Learn(app)
			}
			app.Get("/x/:id", func(c fiber.Ctx) error { c.Query("page"); c.Get("X-Tenant"); fiber.Params[int](c, "id"); return nil })
			handler, fctx := app.Handler(), &fasthttp.RequestCtx{}
			fctx.Request.SetRequestURI("/x/7?page=2")
			b.ReportAllocs()
			for b.Loop() {
				handler(fctx)
				fctx.ResetUserValues()
			}
		})
	}
}
