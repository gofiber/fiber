package openapi

import (
	"cmp"
	"errors"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/requestwatch"
	"github.com/stretchr/testify/require"
)

// tenantMiddleware is a middleware Config.Middleware documents with an X-Tenant parameter.
func tenantMiddleware(c fiber.Ctx) error { return c.Next() }

// bindHeaders is a handler that binds the headers of H without auto handling.
func bindHeaders[H any](c fiber.Ctx) error { var h H; return c.Bind().Header(&h) }

// headersThenNext is a middleware that binds the headers of H and passes the request on.
func headersThenNext[H any](c fiber.Ctx) error {
	var h H
	if err := c.Bind().Header(&h); err != nil {
		return err
	}
	return c.Next()
}

// orderHeaders requires X-Tenant, which the header binder enforces, and reads an optional X-Region.
type orderHeaders struct {
	Tenant string `header:"X-Tenant,required"`
	Region string `header:"X-Region"`
}

// tenantHeader documents the header orderHeaders requires as an optional one.
type tenantHeader struct {
	Tenant string `header:"X-Tenant" openapi:"description:Optional here"`
}

// tokenHeaders requires the header userRequest binds as an optional one.
type tokenHeaders struct {
	Token  string `header:"X-Token,required"`
	Region string `header:"X-Region"`
}

// tenantOnly reads an optional X-Tenant.
type tenantOnly struct {
	Tenant string `header:"X-Tenant"`
}

func Test_OpenAPI_LearnedBindsDocumentTheRoute(t *testing.T) {
	t.Parallel()
	orders := bindHeaders[orderHeaders]
	autoHeaders := func(c fiber.Ctx) error { var h orderHeaders; return c.Bind().WithAutoHandling().Header(&h) }
	jsonAddress := func(c fiber.Ctx) error { var v modelAddress; return c.Bind().JSON(&v) }
	formAddress := func(c fiber.Ctx) error { var v modelAddress; return c.Bind().Form(&v) }
	plainAddress := func(c fiber.Ctx) error { var v modelAddress; return c.Bind().Body(&v) }
	typedUser := func(fiber.Ctx, *userRequest) (*userResponse, error) { return &userResponse{}, nil }
	bodySchema := func(t *testing.T, op map[string]any) map[string]any {
		t.Helper()
		return contentSchema(t, requireMap(t, op["requestBody"]))
	}
	optionalTenant := func(t *testing.T, op map[string]any) {
		t.Helper()
		require.Equal(t, "Optional here", chainParams(t, op)["header:X-Tenant"]["description"])
		require.Equal(t, false, chainParams(t, op)["header:X-Tenant"]["required"])
		require.Contains(t, chainParams(t, op), "header:X-Region", "the declarations add up")
	}
	has400 := func(t *testing.T, op map[string]any) {
		t.Helper()
		require.Contains(t, chainResponses(t, op), "400")
	}
	for _, tc := range []struct {
		validator fiber.StructValidator
		register  func(app *fiber.App)
		check     func(t *testing.T, op map[string]any)
		name      string
		method    string // the route's method; POST when empty
		path      string // the route's path in the document; "/o" when empty
		target    string // the target of the request that reaches the binds; path when empty
		cfg       []Config
	}{
		{
			name:     "header params, required from the tag",
			register: func(app *fiber.App) { app.Post("/o", orders) },
			check: func(t *testing.T, op map[string]any) {
				t.Helper()
				require.Equal(t, true, chainParams(t, op)["header:X-Tenant"]["required"])
				require.Equal(t, false, chainParams(t, op)["header:X-Region"]["required"])
				require.NotContains(t, chainResponses(t, op), "400", "no auto handling, no validator")
			},
		},
		{
			name:     "auto handling documents the 400",
			register: func(app *fiber.App) { app.Post("/o", autoHeaders) },
			check:    has400,
		},
		{
			name: "the route's own parameter wins a clash",
			register: func(app *fiber.App) {
				Doc(app.Post("/o", orders)).Parameter("X-Tenant", ParamInHeader, false, "", "route says")
			},
			check: func(t *testing.T, op map[string]any) {
				t.Helper()
				require.Equal(t, "route says", chainParams(t, op)["header:X-Tenant"]["description"])
				require.Contains(t, chainParams(t, op), "header:X-Region", "the declarations add up")
			},
		},
		{
			name: "the last bind of a header wins, also if an earlier handler makes it too",
			register: func(app *fiber.App) {
				app.Post("/o", headersThenNext[tenantHeader], headersThenNext[orderHeaders], bindHeaders[tenantHeader])
			},
			check: optionalTenant,
		},
		{
			name: "a header clashes in any case",
			register: func(app *fiber.App) {
				Doc(app.Post("/o", orders)).Parameter("x-tenant", ParamInHeader, false, "", "route says").
					Parameter("id", ParamInQuery, false, "", "").Parameter("ID", ParamInQuery, false, "", "")
			},
			check: func(t *testing.T, op map[string]any) {
				t.Helper()
				params := chainParams(t, op)
				require.NotContains(t, params, "header:X-Tenant", "one header, as HTTP compares header names")
				require.Equal(t, "route says", params["header:x-tenant"]["description"], "the route's, as it spells it")
				require.Contains(t, params, "query:id")
				require.Contains(t, params, "query:ID", "a query parameter's name keeps its case")
			},
		},
		{
			name:     "JSON body",
			register: func(app *fiber.App) { app.Post("/o", jsonAddress) },
			check: func(t *testing.T, op map[string]any) {
				t.Helper()
				require.Equal(t, componentRef("modelAddress"), bodySchema(t, op))
			},
		},
		{
			name: "a GET documents no bound body", method: fiber.MethodGet,
			register: func(app *fiber.App) { app.Get("/o", plainAddress) },
			check: func(t *testing.T, op map[string]any) {
				t.Helper()
				require.NotContains(t, op, "requestBody")
			},
		},
		{
			name: "All splits by tags", path: "/o/{id}", target: "/o/1",
			register: func(app *fiber.App) {
				app.Post("/o/:id", func(c fiber.Ctx) error { var req userRequest; return c.Bind().All(&req) })
			},
			check: func(t *testing.T, op map[string]any) {
				t.Helper()
				require.Contains(t, chainParams(t, op), "query:q")
				require.Contains(t, chainParams(t, op), "header:X-Token")
				require.Contains(t, op, "requestBody")
			},
		},
		{
			name: "path, query and cookie params", method: fiber.MethodGet, path: "/o/{id}", target: "/o/1",
			register: func(app *fiber.App) {
				app.Get("/o/:id", func(c fiber.Ctx) error {
					var (
						ids    modelPathIDs
						paging modelPaging
						input  typedBadInput
					)
					return errors.Join(c.Bind().URI(&ids), c.Bind().Query(&paging), c.Bind().Cookie(&input))
				})
			},
			check: func(t *testing.T, op map[string]any) {
				t.Helper()
				params := chainParams(t, op)
				require.Equal(t, "User identifier", params["path:id"]["description"])
				require.Equal(t, "integer", requireMap(t, params["path:id"]["schema"])["type"])
				require.ElementsMatch(t, []string{"cookie:session", "path:id", "query:page", "query:per_page"}, rfKeys(params))
			},
		},
		{
			name: "a typed route's own parameter wins over the bind of a Use handler in front of it",
			path: "/t/{id}", target: "/t/1",
			register: func(app *fiber.App) {
				app.Use("/t", headersThenNext[tokenHeaders])
				Typed(app, fiber.MethodPost, "/t/:id", typedUser)
			},
			check: func(t *testing.T, op map[string]any) {
				t.Helper()
				require.Equal(t, false, chainParams(t, op)["header:X-Token"]["required"])
				require.Contains(t, chainParams(t, op), "header:X-Region", "the Use handler's bind adds its own header")
			},
		},
		{
			name: "DocumentGetBodies shows a GET's bound body", method: fiber.MethodGet,
			cfg:      []Config{{DocumentGetBodies: true}},
			register: func(app *fiber.App) { app.Get("/o", plainAddress) },
			check: func(t *testing.T, op map[string]any) {
				t.Helper()
				require.Equal(t, componentRef("modelAddress"), bodySchema(t, op))
			},
		},
		{
			name:     "a form body is both form media types",
			register: func(app *fiber.App) { app.Post("/o", formAddress) },
			check: func(t *testing.T, op map[string]any) {
				t.Helper()
				content := requireMap(t, requireMap(t, op["requestBody"])["content"])
				require.ElementsMatch(t, []string{fiber.MIMEApplicationForm, fiber.MIMEMultipartForm}, rfKeys(content))
			},
		},
		{
			name:     "a plain body takes the route's media type",
			register: func(app *fiber.App) { Doc(app.Post("/o", plainAddress)).Consumes(fiber.MIMEApplicationXML) },
			check: func(t *testing.T, op map[string]any) {
				t.Helper()
				content := requireMap(t, requireMap(t, op["requestBody"])["content"])
				require.Equal(t, []string{fiber.MIMEApplicationXML}, rfKeys(content))
				require.Equal(t, componentRef("modelAddress_xml"), requireMap(t, content[fiber.MIMEApplicationXML])["schema"])
			},
		},
		{
			name: "of the bodies of one handler, JSON comes first",
			register: func(app *fiber.App) {
				app.Post("/o", func(c fiber.Ctx) error {
					var (
						address modelAddress
						user    modelUser
					)
					return errors.Join(c.Bind().Body(&address), c.Bind().JSON(&user))
				})
			},
			check: func(t *testing.T, op map[string]any) {
				t.Helper()
				require.Equal(t, componentRef("modelUser"), bodySchema(t, op))
			},
		},
		{
			name:     "the route's own body wins",
			register: func(app *fiber.App) { Doc(app.Post("/o", jsonAddress)).Accepts(modelUser{}) },
			check: func(t *testing.T, op map[string]any) {
				t.Helper()
				require.Equal(t, componentRef("modelUser"), bodySchema(t, op))
			},
		},
		{
			name:     "a later handler's bind replaces an earlier one's",
			register: func(app *fiber.App) { app.Post("/o", headersThenNext[orderHeaders], bindHeaders[tenantHeader]) },
			check:    optionalTenant,
		},
		{
			name:     "the route's parameter model wins a clash",
			register: func(app *fiber.App) { Doc(app.Post("/o", orders)).Params(ParamInHeader, tenantHeader{}) },
			check:    optionalTenant,
		},
		{
			name: "a recognized middleware's parameter wins a clash",
			cfg: []Config{{Middleware: []MiddlewareDoc{{Handler: tenantMiddleware, Parameters: []RouteParameter{
				{Name: "X-Tenant", In: ParamInHeader, Description: "middleware says"},
			}}}}},
			register: func(app *fiber.App) { app.Post("/o", tenantMiddleware, orders) },
			check: func(t *testing.T, op map[string]any) {
				t.Helper()
				require.Equal(t, "middleware says", chainParams(t, op)["header:X-Tenant"]["description"])
				require.Contains(t, chainParams(t, op), "header:X-Region", "the declarations add up")
			},
		},
		{
			name: "with a validator, bound input documents the 400", validator: stubValidator{},
			register: func(app *fiber.App) { app.Post("/o", orders) },
			check:    has400,
		},
		{
			name: "DisableValidationResponses keeps the 400 of auto handling", validator: stubValidator{},
			cfg:      []Config{{DisableValidationResponses: true}},
			register: func(app *fiber.App) { app.Post("/o", autoHeaders) },
			check:    has400,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			method, path := cmp.Or(tc.method, fiber.MethodPost), cmp.Or(tc.path, "/o")
			app := fiber.New(fiber.Config{StructValidator: tc.validator})
			Learn(app)
			tc.register(app)
			app.Use(New(tc.cfg...))
			// A bind is learned before it decodes anything, so the request need not bind; it carries the X-Tenant that
			// orderHeaders requires only so that a middleware binding it passes the request on.
			apptest.Do(t, app, apptest.Req(method, cmp.Or(tc.target, path), apptest.WithHeader("X-Tenant", "acme")))
			require.NotZero(t, learnedRevision(app), "the request reached a bind")
			tc.check(t, modelOperation(t, mountedSpec(t, app), path, strings.ToLower(method)))
		})
	}
}

func Test_bindParts(t *testing.T) {
	t.Parallel()
	models, body, badRequest := bindParts(fiber.MethodPost, []bindDoc{
		{source: fiber.BindSourceHeader, autoHandling: true},
		{model: "text", source: fiber.BindSourceQuery},
		{model: modelAddress{}, source: fiber.BindSourceBody, mediaType: "json"},
		{model: orderHeaders{}, source: fiber.BindSourceRespHeader},
	})
	require.Empty(t, models, "no struct, or no request input")
	require.Nil(t, body, "a media type that does not parse documents no body rather than panic")
	require.True(t, badRequest, "a bind that answers its own 400 says so whatever it binds")
	models, body, badRequest = bindParts(fiber.MethodGet, []bindDoc{
		{model: userRequest{}, source: requestwatch.SourceAll},
		{model: &modelAddress{}, source: fiber.BindSourceBody},
	})
	require.Len(t, models, 3, "All on a GET splits off its path, query and header fields but no body, as Typed does")
	require.Equal(t, &RouteRequestBody{Schema: &modelAddress{}, Required: true}, body, "kept for DocumentGetBodies")
	require.False(t, badRequest)
}

func Test_bindParts_AllBindsTheSourcesItsTagLists(t *testing.T) {
	t.Parallel()
	type onlyQuery struct {
		Name   string `binding_source:"query" query:"name" json:"name"`
		Tenant string `header:"X-Tenant"`
	}
	type queryAndBody struct {
		Name   string `binding_source:"body, query" query:"name"`
		Tenant string `header:"X-Tenant"`
		Note   string `json:"note"`
	}
	type noSource struct {
		Name   string `binding_source:"," query:"name" json:"name"`
		Tenant string `header:"X-Tenant"`
	}
	type unknownSource struct {
		Name string `binding_source:"query,form" query:"name" json:"name"`
	}
	type twoTags struct {
		Name   string `binding_source:"query" query:"name"`
		Tenant string `binding_source:"header" header:"X-Tenant"`
	}
	for _, tc := range []struct {
		model any
		name  string
		in    []ParamLocation
		body  bool
	}{
		{name: "only the sources it lists", model: onlyQuery{}, in: []ParamLocation{ParamInQuery}},
		{name: "the body once listed", model: queryAndBody{}, in: []ParamLocation{ParamInQuery}, body: true},
		{
			name: "every source for a tag that lists none", model: noSource{}, body: true,
			in: []ParamLocation{ParamInQuery, ParamInHeader},
		},
		{name: "nothing for an unknown source, which fails every request", model: unknownSource{}},
		{name: "nothing for a second tag, which fails every request", model: twoTags{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			models, body, _ := bindParts(fiber.MethodPost, []bindDoc{{model: tc.model, source: requestwatch.SourceAll}})
			var in []ParamLocation
			for _, model := range models {
				in = append(in, model.In)
			}
			require.Equal(t, tc.in, in)
			require.Equal(t, tc.body, body != nil, "a body")
		})
	}
}

func Test_OpenAPI_UseBindsCoverTheirRoutes(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Use("/api", headersThenNext[tenantOnly])
	app.Get("/api/orders", listUsers)
	app.Get("/apiary", listUsers)
	app.Use(New(Config{DisableMiddlewareInference: true}))
	apptest.Expect(t, app, "/api/orders", fiber.StatusOK)
	spec := mountedSpec(t, app)
	require.Contains(t, chainParams(t, modelOperation(t, spec, "/api/orders", "get")), "header:X-Tenant")
	require.NotContains(t, chainParams(t, modelOperation(t, spec, "/apiary", "get")), "header:X-Tenant", "a prefix covers at a segment boundary")
}
