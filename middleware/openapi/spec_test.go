package openapi

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/limiter"
	"github.com/gofiber/fiber/v3/middleware/requestid"
	"github.com/stretchr/testify/require"
)

//nolint:gocritic // unnamedResult: nonamedreturns forbids naming these
func specBodyOf(t *testing.T, app *fiber.App, path string) (int, string) {
	t.Helper()
	resp := apptest.Do(t, app, path)
	b := apptest.BodyBytes(t, resp)
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode, string(b)
}

// hostGet requests path on host and returns the status and body.
//
//nolint:gocritic // unnamedResult: named results conflict with nonamedreturns
func hostGet(t *testing.T, app *fiber.App, host, path string) (int, string) {
	t.Helper()
	resp := apptest.Do(t, app, apptest.Req(fiber.MethodGet, path, apptest.WithHost(host)))
	body := apptest.BodyBytes(t, resp)
	return resp.StatusCode, string(body)
}

// rfHostSpec requests the document at /openapi.json on host and decodes it.
func rfHostSpec(t *testing.T, app *fiber.App, host string) map[string]any {
	t.Helper()
	status, body := hostGet(t, app, host, "/openapi.json")
	require.Equal(t, fiber.StatusOK, status)
	var spec map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &spec))
	return spec
}

// rfServerURLs lists the server URLs an operation names; an operation for every host names none.
func rfServerURLs(t *testing.T, spec map[string]any, path string) []string {
	t.Helper()
	raw, ok := modelOperation(t, spec, path, "get")["servers"]
	if !ok {
		return nil
	}
	var urls []string
	for _, server := range requireSlice(t, raw) {
		urls = append(urls, requireString(t, requireMap(t, server)["url"]))
	}
	return urls
}

func Test_OpenAPI_GenerationEdgeCases(t *testing.T) {
	t.Parallel()
	t.Run("UIMountServesSpecUnderMount", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		app.Get("/u", listUsers)
		app.Use("/swagger", New())
		apptest.Expect(t, app, "/swagger", fiber.StatusOK)
		require.Contains(t, apptest.Body(t, apptest.Expect(t, app, "/swagger/openapi.json", fiber.StatusOK)), "/u")
	})

	t.Run("WildcardDoesNotLeakSpec", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		app.Get("/secret", listUsers)
		app.Get("/docs/*", New())
		apptest.Expect(t, app, "/docs/anything", fiber.StatusNotFound)
		require.Contains(t, apptest.Body(t, apptest.Expect(t, app, "/docs/openapi.json", fiber.StatusOK)), "/secret")
	})

	t.Run("MidPathOptionalNotDocumented", func(t *testing.T) {
		t.Parallel()
		paths := requireMap(t, rfSpec(t, func(app *fiber.App) { app.Get("/api/:ver?/users/:id", listUsers) })["paths"])
		require.NotContains(t, paths, "/api/users/{id}")
		require.Contains(t, paths, "/api/{ver}/users/{id}")
	})

	t.Run("HierarchyDedupAcrossMethods", func(t *testing.T) {
		t.Parallel()
		paths := requireMap(t, rfSpec(t, func(app *fiber.App) {
			app.Get("/users/:id", listUsers)
			app.Post("/users/:userID", listUsers)
		})["paths"])
		require.Len(t, paths, 1)
		require.Contains(t, requireMap(t, paths["/users/{id}"]), "get")
		require.Contains(t, requireMap(t, paths["/users/{id}"]), "post")
	})

	for _, tc := range []struct {
		register func(app *fiber.App)
		name     string
		contains []string
	}{
		{name: "ResponseSchemaWithoutProducesKept", contains: []string{"application/json", `"type":"object"`}, register: func(app *fiber.App) {
			Doc(app.Get("/x", listUsers)).ResponseWithExample(200, "OK", map[string]any{"type": "object"}, "", map[string]any{"id": 1}, nil)
		}},
		{name: "BigIntSurvivesExtensions", contains: []string{"1234567890123456789", "x-owner"}, register: func(app *fiber.App) {
			Doc(app.Get("/big", listUsers)).ResponseWithExample(200, "ok", nil, "", map[string]any{"id": int64(1234567890123456789)}, nil, fiber.MIMEApplicationJSON).
				OperationExtension(map[string]any{"x-owner": "team"})
		}},
		{name: "ResponseContentKeepsDescription", contains: []string{"My custom description"}, register: func(app *fiber.App) {
			Doc(app.Get("/y", listUsers)).Response(201, "My custom description", fiber.MIMEApplicationJSON).
				ResponseContent(201, "", map[string]RouteMediaType{fiber.MIMEApplicationJSON: {Schema: map[string]any{"type": "object"}}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			tc.register(app)
			app.Use(New())
			_, body := specBodyOf(t, app, "/openapi.json")
			for _, want := range tc.contains {
				require.Contains(t, body, want)
			}
		})
	}

	t.Run("CustomMethodNotEmitted", func(t *testing.T) {
		t.Parallel()
		app := fiber.New(fiber.Config{RequestMethods: append(append([]string{}, fiber.DefaultMethods...), "PROPFIND")})
		app.Add([]string{"PROPFIND"}, "/res", listUsers)
		app.Use(New())
		var spec map[string]any
		require.NoError(t, json.Unmarshal(fetchSpecBody(t, app), &spec))
		require.NotContains(t, spec["paths"], "/res", "the default dialect has no field for a custom method")
	})

	t.Run("HeadDefaultMirrorsGet", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		app.Get("/mirror", listUsers)
		app.Head("/mirror", listUsers)
		app.Use(New())
		ops := fetchSpec(t, app).Paths["/mirror"]
		require.Contains(t, ops, "head")
		require.Equal(t, ops["get"].Responses, ops["head"].Responses)
		require.Contains(t, ops["head"].Responses, "200")
		require.NotContains(t, ops["head"].Responses, "204")
	})
}

func Test_OpenAPI_DomainRoutesCarryTheirHost(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		app.Domain("api.example.com").Get("/pets", listUsers)
		app.Domain(":tenant.example.com").Get("/orgs", listUsers)
		app.Get("/open", listUsers)
		sub := fiber.New()
		sub.Get("/s", listUsers)
		app.Domain("api.example.com").Use("/dm", sub)
	})
	servers := func(path string) []any {
		list := requireSlice(t, modelOperation(t, spec, path, "get")["servers"])
		require.Len(t, list, 1, path)
		return list
	}
	pets := requireMap(t, servers("/pets")[0])
	require.Equal(t, "//api.example.com", pets["url"])
	require.NotContains(t, pets, "variables")
	org := requireMap(t, servers("/orgs")[0])
	require.Equal(t, "//{tenant}.example.com", org["url"])
	require.Equal(t, "tenant", requireMap(t, requireMap(t, org["variables"])["tenant"])["default"])
	require.Equal(t, "//api.example.com", requireMap(t, servers("/dm/s")[0])["url"], "a domain-mounted sub app carries the host")
	require.NotContains(t, modelOperation(t, spec, "/open", "get"), "servers")
}

func Test_RouteLexers_Agree(t *testing.T) {
	t.Parallel()
	// routeTokens and buildOpenAPIPathVariants lex the route grammar separately; both must find the same parameter count.
	for _, pattern := range []string{
		"/users", "/users/:id", "/users/:id<int>/posts/:post?", "/files/*", "/files/+", "/a/:x-:y/b",
		`/lit\:eral/:id`, `/esc\*aped/*`, "/:lang<regex(en|de)>?/docs", "/:a?/:b?/:c", "/v:ver/api", "/p/:id<range(1,10)>",
	} {
		want := 0
		for seg := range strings.SplitSeq(strings.TrimPrefix(pattern, "/"), "/") {
			_, tokens := classifySegment(seg)
			want += strings.Count(tokens, ":") + strings.Count(tokens, "*") + strings.Count(tokens, "+")
		}
		got := 0
		for _, variant := range buildOpenAPIPathVariants(pattern, nil, false) {
			got = max(got, len(variant.ParamNames))
		}
		require.Equal(t, want, got, pattern)
	}
}

func Test_OpenAPI_OperationIDFromName(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		"listUsers":      "listUsers",
		"users.list":     "users.list",
		"users_list-v2":  "users_list-v2",
		"users list":     "users_list",
		"  list  users ": "list_users",
		"GET /users/:id": "GET_users_id",
		"üñï":            "",
		"":               "",
	} {
		require.Equal(t, want, operationIDFromName(name), name)
	}
	spec := rfSpec(t, func(app *fiber.App) {
		app.Get("/users", listUsers).Name("list all users")
		app.Get("/users/:id", listUsers).Name("")
	})
	require.Equal(t, "list_all_users", modelOperation(t, spec, "/users", "get")["operationId"])
}

func Test_OpenAPI_StrictRoutingKeepsTrailingSlash(t *testing.T) {
	t.Parallel()
	strict := fiber.New(fiber.Config{StrictRouting: true})
	strict.Get("/a", listUsers)
	strict.Get("/a/", listUsers)
	paths := requireMap(t, modelSpec(t, strict)["paths"])
	require.Contains(t, paths, "/a")
	require.Contains(t, paths, "/a/")
	require.Contains(t, requireMap(t, rfSpec(t, func(app *fiber.App) { app.Get("/a/", listUsers) })["paths"]), "/a")

	// A mounted route is served under the parent's routing settings, so the parent's
	// StrictRouting decides whether the trailing slash is part of the published path.
	for _, tt := range []struct {
		want                    string
		parentStrict, subStrict bool
	}{
		{parentStrict: false, subStrict: true, want: "/m/x"},
		{parentStrict: true, subStrict: false, want: "/m/x/"},
		{parentStrict: true, subStrict: true, want: "/m/x/"},
		{parentStrict: false, subStrict: false, want: "/m/x"},
	} {
		parent := fiber.New(fiber.Config{StrictRouting: tt.parentStrict})
		sub := fiber.New(fiber.Config{StrictRouting: tt.subStrict})
		sub.Get("/x/", listUsers)
		parent.Use("/m", sub)
		require.Contains(t, requireMap(t, modelSpec(t, parent)["paths"]), tt.want, "%+v", tt)
	}
}

func Test_OpenAPI_DocumentLevelEmptySecurity(t *testing.T) {
	t.Parallel()
	register := func(app *fiber.App) { app.Get("/x", listUsers) }
	require.Equal(t, []any{}, rfSpec(t, register, Config{Security: []map[string][]string{}})["security"])
	require.NotContains(t, rfSpec(t, register), "security")
}

func Test_OpenAPI_StrictRoutingDropsUnreachableVariants(t *testing.T) {
	t.Parallel()
	for pattern, want := range map[string][]string{
		"/a/:id?/":    {"/a/{id}/"},
		"/:x?/:y?/":   {"/{x}/{y}/"},
		"/a/*/":       {"/a/{wildcard}/"},
		"/a/:id?":     {"/a", "/a/{id}"},
		"/plain/":     {"/plain/"},
		"/plain":      {"/plain"},
		"/a/:id?/end": {"/a/{id}/end"},
	} {
		var got []string
		for _, variant := range buildOpenAPIPathVariants(pattern, nil, true) {
			got = append(got, variant.Path)
		}
		require.ElementsMatch(t, want, got, pattern)
	}
}

func Test_OpenAPI_VersionPatchReleases(t *testing.T) {
	t.Parallel()
	for version, want := range map[string]string{"3.0.3": "3.0.3", "3.1.1": "3.1.1", "3.2.0": "3.2.0", "3.1.0": "3.1.0", "": "3.1.0"} {
		require.Equal(t, want, rfSpec(t, func(app *fiber.App) { app.Get("/x", listUsers) }, Config{OpenAPIVersion: version})["openapi"], version)
	}
	for _, version := range []string{"3.2", "3.3.0", "2.0.0", "3.1.x", "garbage", " 3.1.0"} {
		require.PanicsWithValue(t, `openapi: OpenAPIVersion must be a 3.0.x, 3.1.x or 3.2.x release, got "`+version+`"`, func() {
			New(Config{OpenAPIVersion: version})
		}, version)
	}
	for version, want := range map[string]int{"3.0.0": 0, "3.0.3": 0, "3.1.10": 1, "3.1.01": 1, "3.2.0": 2} {
		minor, ok := parseVersion(version)
		require.True(t, ok, version)
		require.Equal(t, want, minor, version)
	}
	for _, version := range []string{"", "3", "3.1", "3.1.", "03.1.0", " 3.1.0", "3.1.0-rc1", "3.3.0", "4.0.0", "3.10.0"} {
		_, ok := parseVersion(version)
		require.False(t, ok, version)
	}
}

func Test_OpenAPI_ReservedHeaderParametersAreIgnored(t *testing.T) {
	t.Parallel()
	str := map[string]any{"type": "string"}
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Get("/x", listUsers)).
			Parameter("Accept", ParamInHeader, false, str, "ignored").
			Parameter("content-type", ParamInHeader, false, str, "ignored").
			Parameter("Authorization", ParamInHeader, false, str, "ignored").
			Parameter("X-Trace", ParamInHeader, false, str, "kept").
			Parameter("Accept", ParamInQuery, false, str, "a query parameter named Accept stays")
	})
	require.ElementsMatch(t, []string{"header:X-Trace", "query:Accept"}, rfKeys(chainParams(t, modelOperation(t, spec, "/x", "get"))))
}

func Test_OpenAPI_QuerystringExcludesQueryParameters(t *testing.T) {
	t.Parallel()
	params := func(version string) map[string]map[string]any {
		spec := rfSpec(t, func(app *fiber.App) {
			Doc(app.Get("/x", listUsers)).
				Parameter("page", ParamInQuery, false, map[string]any{"type": "integer"}, "p").
				AddParameter(RouteParameter{Name: "qs", In: ParamInQuerystring, Content: map[string]RouteMediaType{"application/x-www-form-urlencoded": {Schema: map[string]any{"type": "object"}}}}).
				Parameter("X-Trace", ParamInHeader, false, map[string]any{"type": "string"}, "h")
		}, Config{OpenAPIVersion: version})
		return chainParams(t, modelOperation(t, spec, "/x", "get"))
	}
	require.ElementsMatch(t, []string{"querystring:qs", "header:X-Trace"}, rfKeys(params("3.2.0")))
	// Before 3.2 there is no querystring location, so the query parameter stays.
	require.ElementsMatch(t, []string{"query:page", "header:X-Trace"}, rfKeys(params("3.1.0")))
}

func Test_OpenAPI_SpecDoesNotAliasRouteSecurity(t *testing.T) {
	t.Parallel()
	requirements := []map[string][]string{{"oauth": {"read"}}}
	app := fiber.New()
	Doc(app.Get("/x", listUsers)).Security(requirements...)
	// Changing what the caller passed afterwards must not change the route or the document.
	requirements[0]["oauth"][0] = "changed"
	requirements[0]["other"] = []string{"x"}
	scheme := map[string]any{"type": "http", "scheme": "bearer"}
	spec := modelSpec(t, app, Config{SecuritySchemes: map[string]any{"oauth": scheme, "other": scheme}})
	require.Equal(t, []any{map[string]any{"oauth": []any{"read"}}}, rfSecurity(t, spec, "/x"))
}

func Test_Dialect_Capabilities(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		version                                                 string
		query, querystring, serverName, self, jsonSchemaDialect bool
	}{
		{"3.0.0", false, false, false, false, false},
		{"3.0.3", false, false, false, false, false},
		{"3.1.0", false, false, false, false, true},
		{"3.1.1", false, false, false, false, true},
		{"3.2.0", true, true, true, true, true},
		{"3.2.4", true, true, true, true, true},
		{"garbage", false, false, false, false, false},
	} {
		d := newDialect(tc.version)
		require.Equal(t, tc.query, d.hasQueryMethod(), tc.version)
		require.Equal(t, tc.querystring, d.hasQuerystringLocation(), tc.version)
		require.Equal(t, tc.serverName, d.hasServerName(), tc.version)
		require.Equal(t, tc.self, d.hasSelf(), tc.version)
		require.Equal(t, tc.jsonSchemaDialect, d.hasJSONSchemaDialect(), tc.version)
	}
	both := License{Name: "MIT", URL: "https://x", Identifier: "MIT"}
	require.Equal(t, License{Name: "MIT", Identifier: "MIT"}, newDialect("3.1.0").license(both))
	require.Equal(t, License{Name: "MIT", URL: "https://x"}, newDialect("3.0.3").license(both))
	urlOnly := License{Name: "MIT", URL: "https://x"}
	require.Equal(t, urlOnly, newDialect("3.1.0").license(urlOnly), "3.1 keeps a url given without an identifier")
	require.Equal(t, urlOnly, newDialect("3.2.0").license(urlOnly))
}

func Test_Dialect_Nullable(t *testing.T) {
	t.Parallel()
	ref := map[string]any{"$ref": "#/components/schemas/A"}
	composed := map[string]any{"oneOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "integer"}}}
	// 3.0 defines nullable only next to a type, so a reference or composition gets a branch that holds only null.
	nullOnly := map[string]any{"type": "object", "nullable": true, "enum": []any{nil}}
	old, modern := newDialect("3.0.3"), newDialect("3.1.0")
	for _, tc := range []struct {
		in   map[string]any
		want map[string]any
		name string
		d    dialect
	}{
		{name: "3.0 typed", d: old, in: map[string]any{"type": "string", "enum": []any{"a"}}, want: map[string]any{"type": "string", "enum": []any{"a", nil}, "nullable": true}},
		{name: "3.0 ref", d: old, in: ref, want: map[string]any{"anyOf": []any{ref, nullOnly}}},
		{name: "3.0 composition", d: old, in: composed, want: map[string]any{"anyOf": []any{composed, nullOnly}}},
		{name: "3.0 typed enum", d: old, in: map[string]any{"type": "integer", "enum": []int{1, 2}}, want: map[string]any{"type": "integer", "enum": []any{1, 2, nil}, "nullable": true}},
		{name: "3.1 typed", d: modern, in: map[string]any{"type": "string", "enum": []any{"a"}}, want: map[string]any{"type": []any{"string", "null"}, "enum": []any{"a", nil}}},
		{name: "3.1 ref", d: modern, in: ref, want: map[string]any{"anyOf": []any{ref, map[string]any{"type": "null"}}}},
		{name: "3.1 composition", d: modern, in: composed, want: map[string]any{"anyOf": []any{composed, map[string]any{"type": "null"}}}},
		{name: "3.1 accepts anything already", d: modern, in: map[string]any{}, want: map[string]any{}},
		{name: "3.1 list type", d: modern, in: map[string]any{"type": []string{"string", "integer"}, "enum": []string{"a"}}, want: map[string]any{"type": []any{"string", "integer", "null"}, "enum": []any{"a", nil}}},
		{name: "3.1 list type as an array", d: modern, in: map[string]any{"type": [2]string{"string", "integer"}}, want: map[string]any{"type": []any{"string", "integer", "null"}}},
		{name: "3.1 null not added twice", d: modern, in: map[string]any{"type": []any{"string", "null"}}, want: map[string]any{"type": []any{"string", "null"}}},
		{name: "3.1 list type and typed enum", d: modern, in: map[string]any{"type": []any{"string"}, "enum": []int{1}}, want: map[string]any{"type": []any{"string", "null"}, "enum": []any{1, nil}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			before, err := json.Marshal(tc.in)
			require.NoError(t, err)
			typ, enum := tc.in["type"], tc.in["enum"]
			require.Equal(t, tc.want, tc.d.nullable(tc.in))
			after, err := json.Marshal(tc.in)
			require.NoError(t, err)
			require.JSONEq(t, string(before), string(after), "the input is left alone")
			require.Equal(t, typ, tc.in["type"])
			require.Equal(t, enum, tc.in["enum"])
		})
	}
}

func Test_OpenAPI_ConfigRejectsInvalidServersAndPaths(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]Config{
		"variable without default": {Servers: []Server{{URL: "https://{r}.x", Variables: map[string]ServerVariable{"r": {}}}}},
		"default outside enum":     {Servers: []Server{{URL: "https://{r}.x", Variables: map[string]ServerVariable{"r": {Default: "eu", Enum: []string{"us"}}}}}},
		"undeclared placeholder":   {Servers: []Server{{URL: "https://{region}.x"}}},
		"path equals ui path":      {Path: "/docs", UIPath: "/docs/"},
		"path equals ui path case": {Path: "/Docs", UIPath: "/docs"},
	} {
		require.Panics(t, func() { _ = configDefault(cfg) }, name)
	}
	require.NotPanics(t, func() {
		_ = configDefault(Config{
			Servers: []Server{
				{URL: ""},
				{URL: "https://{r}.x/{v}", Variables: map[string]ServerVariable{"r": {Default: "eu", Enum: []string{"eu", "us"}}, "v": {Default: "v1"}}},
				{URL: "https://plain.example.com"},
			},
			Path: "/a.json", UIPath: "/a",
		})
	})
}

func Test_OpenAPI_UsedTagsAreDeclaredAtTheTop(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		app.Group("/users").Get("/", listUsers)
		Doc(app.Get("/items", listUsers)).Tags("zeta", "described")
		app.Get("/plain-root", listUsers)
	}, Config{Tags: []Tag{{Name: "described", Description: "kept as written"}}})
	require.Equal(t, []any{
		map[string]any{"name": "described", "description": "kept as written"},
		map[string]any{"name": "users"},
		map[string]any{"name": "zeta"},
	}, spec["tags"], "declared tags first, then the rest sorted")
	require.NotContains(t, rfSpec(t, func(app *fiber.App) { app.Get("/x", listUsers) }, Config{DisableGroupTags: true}), "tags")
}

func Test_OpenAPI_LicenseIsNotShared(t *testing.T) {
	t.Parallel()
	license := &License{Name: "MIT", URL: "https://x"}
	app := fiber.New()
	app.Get("/x", listUsers)
	app.Use(New(Config{License: license}))
	_ = fetchSpec(t, app)
	require.Equal(t, License{Name: "MIT", URL: "https://x"}, *license)
}

func Test_PathLexer_AgreesWithTheRouter(t *testing.T) {
	t.Parallel()
	for _, pattern := range []string{
		"/users/:id", "/users/:id<int>/posts/:post", "/x/:date<regex([^>]+)>", "/api/v1/:param<regex(^[^>]+$)>",
		"/shop/product/color::color/size::size", "/a:b/c", "/files/*", "/files/+/x", "/a/:x-:y/b", `/lit\:eral/:id`,
	} {
		app := fiber.New()
		app.Get(pattern, listUsers)
		var params []string
		for _, route := range app.GetRoutes(true) {
			if route.Path == pattern || route.Method == fiber.MethodGet {
				params = route.Params
				break
			}
		}
		var got []string
		for _, variant := range buildOpenAPIPathVariants(pattern, params, false) {
			if len(variant.ParamNames) > len(got) {
				got = variant.ParamNames
			}
		}
		require.Len(t, got, len(params), "%s: router params %v, lexer params %v", pattern, params, got)
	}

	variants := buildOpenAPIPathVariants(`/e/a\{b\}`, nil, false)
	require.Len(t, variants, 1)
	require.Equal(t, "/e/a%7Bb%7D", variants[0].Path, "escaped braces are encoded")
}

func Test_OpenAPI_PathsMatchServedRoutes(t *testing.T) {
	t.Parallel()
	paths := requireMap(t, rfSpec(t, func(app *fiber.App) {
		app.Get("/x/:date<regex([^>]+)>", listUsers)
		app.Get("/shop/product/color::color/size::size", listUsers)
	})["paths"])
	require.Contains(t, paths, "/x/{date}")
	require.NotContains(t, paths, "/x/{date}]{wildcard})>")
	require.Contains(t, paths, "/shop/product/color:{color}/size:{size}")
}

func Test_OpenAPI_GroupTagSkipsVersionMarkersInNamesToo(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	api, ok := app.Group("/api").Name("api.").(*fiber.Group)
	require.True(t, ok)
	v1, ok := api.Group("/v1").Name("v1.").(*fiber.Group)
	require.True(t, ok)
	v1.Get("/users", listUsers)
	app.Group("/api").Group("/v1").Get("/items", listUsers)
	spec := modelSpec(t, app)
	require.Equal(t, []any{"api"}, modelOperation(t, spec, "/api/v1/users", "get")["tags"])
	require.Equal(t, []any{"api"}, modelOperation(t, spec, "/api/v1/items", "get")["tags"])
}

func Test_OpenAPI_SamePathOnSeveralDomainsListsEveryHost(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Domain("a.example.com").Get("/pets", listUsers)).Summary("A pets")
		Doc(app.Domain("b.example.com").Get("/pets", listUsers)).Summary("B pets")
		app.Domain("b.example.com").Get("/pets", listUsers) // a repeated host adds nothing
		app.Domain("a.example.com").Get("/pets/:id", listUsers)
		app.Domain(":tenant.example.org").Get("/pets/:name", listUsers) // same template up to the parameter name
		app.Get("/shared", listUsers)
		app.Domain("a.example.com").Get("/shared", listUsers) // the route for every host already covers it
		app.Domain("c.example.com").Get("/only", listUsers)
		app.Get("/only", listUsers)
	})
	require.Equal(t, "A pets", modelOperation(t, spec, "/pets", "get")["summary"], "the first registration is the one described")
	require.Equal(t, []string{"//a.example.com", "//b.example.com"}, rfServerURLs(t, spec, "/pets"))
	require.Equal(t, []string{"//a.example.com", "//{tenant}.example.org"}, rfServerURLs(t, spec, "/pets/{id}"))
	require.Empty(t, rfServerURLs(t, spec, "/shared"))
	require.Empty(t, rfServerURLs(t, spec, "/only"), "a route registered for every host later makes the operation one for every host")
}

func Test_OpenAPI_EffectiveHost(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		want     string
		patterns []string
		ok       bool
	}{
		{"any host", "", nil, true},
		{"one pattern", "api.example.com", []string{"api.example.com"}, true},
		{"equal literals", "api.example.com", []string{"api.example.com", "api.example.com"}, true},
		{"a literal beats a parameter", "api.example.com", []string{":tenant.example.com", "api.example.com"}, true},
		{"either order", "api.example.com", []string{"api.example.com", ":tenant.example.com"}, true},
		{"parameters keep the innermost name", ":a.example.com", []string{":a.example.com", ":b.example.com"}, true},
		{"different literals", "", []string{"a.example.com", "b.example.com"}, false},
		{"different label counts", "", []string{"example.com", "api.example.com"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := effectiveHost(tc.patterns)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.want, got)
		})
	}
}

func Test_OpenAPI_HostCovers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, cover, route string
		want               bool
	}{
		{"any host covers every host", "", "api.example.com", true},
		{"any host covers any host", "", "", true},
		{"a host never covers every host", "api.example.com", "", false},
		{"equal hosts", "api.example.com", "api.example.com", true},
		{"a parameter covers a literal", ":tenant.example.com", "api.example.com", true},
		{"a literal does not cover a parameter", "api.example.com", ":tenant.example.com", false},
		{"different hosts", "a.example.com", "b.example.com", false},
		{"different label counts", "example.com", "api.example.com", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, hostCovers(tc.cover, tc.route))
		})
	}
}

func Test_OpenAPI_AnyHostRouteAndADomainRoute(t *testing.T) {
	t.Parallel()
	t.Run("an any-host route after a domain route widens the operation", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		app.Domain("a.example.com").Get("/x", func(c fiber.Ctx) error { return c.SendString("domain") })
		app.Get("/x", func(c fiber.Ctx) error { return c.SendString("any") })
		_, body := hostGet(t, app, "a.example.com", "/x")
		require.Equal(t, "domain", body)
		_, body = hostGet(t, app, "b.example.com", "/x")
		require.Equal(t, "any", body, "both routes answer, each on its own hosts")
		require.NotContains(t, modelOperation(t, modelSpec(t, app), "/x", "get"), "servers", "the operation no longer claims one host")
	})

	t.Run("an any-host route before a domain route shadows it", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		Doc(app.Get("/x", func(c fiber.Ctx) error { return c.SendString("any") })).Summary("any host")
		Doc(app.Domain("a.example.com").Get("/x", func(c fiber.Ctx) error { return c.SendString("domain") })).Summary("a.example.com")
		_, body := hostGet(t, app, "a.example.com", "/x")
		require.Equal(t, "any", body, "the route for every host answers first")
		op := modelOperation(t, modelSpec(t, app), "/x", "get")
		require.Equal(t, "any host", op["summary"])
		require.NotContains(t, op, "servers")
	})
}

func Test_OpenAPI_NestedDomainPatternsDocumentTheirIntersection(t *testing.T) {
	t.Parallel()
	sub := fiber.New()
	sub.Domain(":tenant.example.com").Get("/pets", listUsers)
	sub.Domain("other.example.org").Get("/never", listUsers)
	app := fiber.New()
	app.Domain("api.example.com").Use("/v1", sub)

	status, _ := hostGet(t, app, "api.example.com", "/v1/pets")
	require.Equal(t, fiber.StatusOK, status)
	for _, host := range []string{"api.example.com", "other.example.org"} {
		status, _ = hostGet(t, app, host, "/v1/never")
		require.Equal(t, fiber.StatusNotFound, status, "no hostname matches both patterns: %s", host)
	}
	spec := modelSpec(t, app)
	require.NotContains(t, requireMap(t, spec["paths"]), "/v1/never", "a route no host reaches is not documented")
	servers := requireSlice(t, modelOperation(t, spec, "/v1/pets", "get")["servers"])
	require.Equal(t, []any{map[string]any{"url": "//api.example.com"}}, servers, "the literal replaced the parameter")
}

func Test_OpenAPI_MiddlewareCoversRoutesByHost(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, guard, route string
		want               bool
	}{
		{"a parameter host covers a literal one", ":tenant.example.com", "api.example.com", true},
		{"a literal host covers itself", "api.example.com", "api.example.com", true},
		{"a literal host does not cover a parameter one", "api.example.com", ":other.example.com", false},
		{"another host is not covered", "a.example.com", "b.example.com", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New())
			app.Domain(tc.guard).Use(chainKeyAuth())
			app.Domain(tc.route).Get("/x", listUsers)
			_, secured := modelOperation(t, rfHostSpec(t, app, "unrelated.example.net"), "/x", "get")["security"]
			require.Equal(t, tc.want, secured)
		})
	}
}

func Test_OpenAPI_ServedFromADomainRouter(t *testing.T) {
	t.Parallel()
	const host = "api.example.com"
	for _, tc := range []struct {
		register                      func(app *fiber.App)
		name, specPath, uiPath, reqTo string
	}{
		{name: "Use", register: func(app *fiber.App) { app.Domain(host).Use(New()) }, specPath: "/openapi.json", uiPath: "/swagger"},
		{name: "Use with a prefix", register: func(app *fiber.App) { app.Domain(host).Use("/docs", New()) }, specPath: "/docs/openapi.json", uiPath: "/docs/swagger"},
		{name: "Get", register: func(app *fiber.App) { app.Domain(host).Get("/openapi.json", New()) }, specPath: "/openapi.json"},
		{name: "RouteChain", register: func(app *fiber.App) { app.Domain(host).RouteChain("/openapi.json").Get(New()) }, specPath: "/openapi.json"},
		{name: "a group of the domain router", register: func(app *fiber.App) { app.Domain(host).Group("/api").Use(New()) }, specPath: "/api/openapi.json", uiPath: "/api/swagger"},
		{name: "the domain router of a group", register: func(app *fiber.App) { app.Group("/v1").Domain(host).Use(New()) }, specPath: "/v1/openapi.json", uiPath: "/v1/swagger"},
		{name: "a host with a parameter", register: func(app *fiber.App) { app.Domain(":tenant.example.com").Use(New()) }, specPath: "/openapi.json", uiPath: "/swagger", reqTo: "acme.example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/public", listUsers)
			app.Domain(host).Get("/pets", listUsers)
			tc.register(app)
			requestHost := host
			if tc.reqTo != "" {
				requestHost = tc.reqTo
			}

			status, body := hostGet(t, app, requestHost, tc.specPath)
			require.Equal(t, fiber.StatusOK, status)
			require.Contains(t, body, `"/pets"`, "the domain's routes are documented")
			require.Contains(t, body, `"//api.example.com"`, "a domain route names its host")
			require.Contains(t, body, `"/public"`, "the document describes the whole application")
			status, _ = hostGet(t, app, requestHost+":8080", tc.specPath)
			require.Equal(t, fiber.StatusOK, status, "a port in the Host header does not matter")
			if tc.uiPath != "" {
				uiStatus, page := hostGet(t, app, requestHost, tc.uiPath)
				require.Equal(t, fiber.StatusOK, uiStatus)
				require.Contains(t, page, `data-url="`+tc.specPath+`"`, "the page loads the spec from the same mount")
			}
			status, _ = hostGet(t, app, "other.example.org", tc.specPath)
			require.Equal(t, fiber.StatusNotFound, status, "another host does not get the document")
		})
	}
}

func Test_OpenAPI_DomainSubAppServesItsOwnDocument(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	sub := fiber.New()
	sub.Get("/pets", listUsers)
	sub.Use(New())
	app.Domain("api.example.com").Use("/api", sub)
	status, body := hostGet(t, app, "api.example.com", "/api/openapi.json")
	require.Equal(t, fiber.StatusOK, status)
	require.Contains(t, body, `"/api/pets"`)
	require.Contains(t, body, `"//api.example.com"`)
	status, _ = hostGet(t, app, "other.example.org", "/api/openapi.json")
	require.Equal(t, fiber.StatusNotFound, status)
}

func Test_OpenAPI_OneDocumentPerDomainRouter(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	a := app.Domain("a.example.com")
	a.Get("/x", listUsers)
	a.Use(New(Config{Title: "A"}))
	b := app.Domain("b.example.com")
	b.Get("/y", listUsers)
	b.Use(New(Config{Title: "B"}))
	for host, title := range map[string]string{"a.example.com": "A", "b.example.com": "B"} {
		require.Equal(t, title, requireMap(t, rfHostSpec(t, app, host)["info"])["title"], host)
	}
}

func Test_OpenAPI_DomainRouterAuthIsDocumented(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	d := app.Domain("api.example.com")
	d.Get("/pets", chainKeyAuth(), listUsers)
	d.Get("/health", listUsers)
	Doc(d.Get("/secret", listUsers)).Hidden()
	guarded := app.Domain("guarded.example.com")
	guarded.Use(chainKeyAuth())
	guarded.Get("/inner", listUsers)
	d.Use(New())

	spec := rfHostSpec(t, app, "api.example.com")
	require.NotNil(t, rfSecurity(t, spec, "/pets"))
	require.Nil(t, rfSecurity(t, spec, "/health"))
	require.NotContains(t, requireMap(t, spec["paths"]), "/secret", "Hidden works on a domain route")
	require.NotNil(t, rfSecurity(t, spec, "/inner"), "keyauth on the domain router covers its routes")
}

func fullPolicy() *routePolicy {
	return &routePolicy{
		equal:               func(a, b string) bool { return a == b },
		defaultProduces:     fiber.MIMEApplicationJSON,
		defaultConsumes:     fiber.MIMEApplicationJSON,
		handlerSummaries:    true,
		groupTags:           true,
		middlewareInference: true,
		validates:           true,
	}
}

// documentedRoute registers one route on a fresh app, documents it with doc and returns the copy GetRoutes gives.
func documentedRoute(t *testing.T, method, path string, handler fiber.Handler, doc func(d *RouteDoc)) *fiber.Route {
	t.Helper()
	app := fiber.New()
	registered := app.Add([]string{method}, path, handler)
	if doc != nil {
		doc(Doc(registered))
	}
	routes := app.GetRoutes(true)
	for i := range routes {
		if routes[i].Method == method && routes[i].Path == path {
			return &routes[i]
		}
	}
	t.Fatalf("no %s %s route", method, path)
	return nil
}

func Test_resolveRoute(t *testing.T) {
	t.Parallel()
	without := func(change func(p *routePolicy)) *routePolicy {
		policy := fullPolicy()
		change(policy)
		return policy
	}

	route := documentedRoute(t, fiber.MethodGet, "/users", listUsers, nil)
	require.Equal(t, "List users", resolveRoute(route, nil, fullPolicy()).summary)
	require.Empty(t, resolveRoute(route, nil, without(func(p *routePolicy) { p.handlerSummaries = false })).summary)
	route = documentedRoute(t, fiber.MethodGet, "/users", listUsers, func(d *RouteDoc) { d.Summary("Explicit") })
	require.Equal(t, "Explicit", resolveRoute(route, nil, fullPolicy()).summary)

	route = documentedRoute(t, fiber.MethodPost, "/x", omOK, nil)
	facts := resolveRoute(route, nil, fullPolicy())
	require.Equal(t, fiber.MIMEApplicationJSON, facts.respType)
	require.Equal(t, fiber.MIMEApplicationJSON, facts.bodyType)
	require.Empty(t, facts.ownConsumes, "a default is not a statement by the route")
	route = documentedRoute(t, fiber.MethodPost, "/x", omOK, func(d *RouteDoc) {
		d.Produces(fiber.MIMETextPlain).Consumes(fiber.MIMEApplicationForm)
	})
	facts = resolveRoute(route, nil, fullPolicy())
	require.Equal(t, fiber.MIMETextPlain, facts.respType)
	require.Equal(t, fiber.MIMEApplicationForm, facts.bodyType)
	require.Equal(t, fiber.MIMEApplicationForm, facts.ownConsumes)

	declares := documentedRoute(t, fiber.MethodPost, "/x", omOK, func(d *RouteDoc) { d.Parameter("q", ParamInQuery, false, nil, "") })
	require.True(t, resolveRoute(declares, nil, fullPolicy()).badRequest)
	require.False(t, resolveRoute(documentedRoute(t, fiber.MethodGet, "/x", omOK, nil), nil, fullPolicy()).badRequest, "nothing to reject")
	require.False(t, resolveRoute(declares, nil, without(func(p *routePolicy) { p.validates = false })).badRequest, "no validator")

	covering := []coveringMiddleware{{prefix: "/", chain: middlewareChain{set: 1 << kindBasicAuth}}}
	route = documentedRoute(t, fiber.MethodGet, "/x", omOK, nil)
	facts = resolveRoute(route, covering, fullPolicy())
	require.True(t, facts.chain.has(kindBasicAuth))
	require.Nil(t, facts.security, "the requirement is registered later")
	noAuth := documentedRoute(t, fiber.MethodGet, "/x", omOK, func(d *RouteDoc) { d.Security() })
	facts = resolveRoute(noAuth, covering, fullPolicy())
	require.False(t, facts.chain.has(kindBasicAuth), "documented security suppresses inference")
	require.NotNil(t, facts.security)
	require.Empty(t, *facts.security)
	require.Zero(t, resolveRoute(route, covering, without(func(p *routePolicy) { p.middlewareInference = false })).chain)
}

var validOperationMethods = map[string]struct{}{
	"get": {}, "put": {}, "post": {}, "delete": {},
	"options": {}, "head": {}, "patch": {}, "trace": {}, "query": {},
}

var validParameterLocations = map[string]struct{}{
	"path": {}, "query": {}, "header": {}, "cookie": {}, "querystring": {},
}

var pathTemplateRe = regexp.MustCompile(`\{([^}]+)\}`)

func validateOpenAPIDocument(tb testing.TB, raw []byte) {
	tb.Helper()
	var doc map[string]any
	require.NoError(tb, json.Unmarshal(raw, &doc))

	version, ok := doc["openapi"].(string)
	require.True(tb, ok, "openapi version must be a string")
	minor, supported := parseVersion(version)
	require.True(tb, supported, "unsupported openapi version %q", version)
	v := docValidator{minor: minor}
	info, ok := doc["info"].(map[string]any)
	require.True(tb, ok, "info must be an object")
	title, ok := info["title"].(string)
	require.True(tb, ok && title != "", "info.title must be a non-empty string")
	infoVersion, ok := info["version"].(string)
	require.True(tb, ok && infoVersion != "", "info.version must be a non-empty string")
	v.servers(tb, doc["servers"], "document")
	v.securitySchemes = documentSecuritySchemes(tb, doc)
	validateSecurityRequirements(tb, doc["security"], v.securitySchemes, "document")
	paths, ok := doc["paths"].(map[string]any)
	require.True(tb, ok, "paths must be an object")

	v.operationIDs = make(map[string]struct{})
	for pathKey, rawItem := range paths {
		require.Truef(tb, strings.HasPrefix(pathKey, "/"), "path %q must start with /", pathKey)
		item, ok := rawItem.(map[string]any)
		require.Truef(tb, ok, "path item %q must be an object", pathKey)
		v.pathItem(tb, pathKey, item)
	}
}

// docValidator checks the parts of a document whose rules depend on its OpenAPI version.
type docValidator struct {
	securitySchemes map[string]struct{}
	operationIDs    map[string]struct{}
	minor           int
}

func (v docValidator) is32() bool { return v.minor >= release32 }

func (v docValidator) servers(tb testing.TB, rawServers any, where string) {
	tb.Helper()
	if rawServers == nil {
		return
	}
	servers, ok := rawServers.([]any)
	require.Truef(tb, ok, "%s servers must be an array", where)
	for _, rawServer := range servers {
		server, ok := rawServer.(map[string]any)
		require.Truef(tb, ok, "%s server must be an object", where)
		url, ok := server["url"].(string)
		require.Truef(tb, ok && url != "", "%s server needs a url", where)
		_, named := server["name"]
		require.Falsef(tb, named && !v.is32(), "%s server name needs OpenAPI 3.2", where)
	}
}

func (v docValidator) pathItem(tb testing.TB, pathKey string, item map[string]any) {
	tb.Helper()
	templateParams := pathTemplateNames(pathKey)
	inherited := parameterKeys(tb, "path item", pathKey, item["parameters"])
	v.querystringRule(tb, "path item", pathKey, inherited, nil)
	v.cookieStyleRule(tb, "path item", pathKey, item["parameters"])
	v.servers(tb, item["servers"], "path "+pathKey)
	for method, rawOp := range item {
		switch method {
		case "summary", "description":
			_, isString := rawOp.(string)
			require.Truef(tb, isString, "path %q %s must be a string", pathKey, method)
			continue
		case "parameters":
			_, isList := rawOp.([]any)
			require.Truef(tb, isList, "path %q parameters must be an array", pathKey)
			continue
		case "servers":
			continue
		case "additionalOperations":
			require.Truef(tb, v.is32(), "path %q additionalOperations needs OpenAPI 3.2", pathKey)
			additional, isObject := rawOp.(map[string]any)
			require.Truef(tb, isObject, "path %q additionalOperations must be an object", pathKey)
			for custom, rawCustom := range additional {
				_, fixed := validOperationMethods[strings.ToLower(custom)]
				require.Falsef(tb, fixed, "path %q additionalOperations must not repeat the %q field", pathKey, custom)
				op, isOp := rawCustom.(map[string]any)
				require.Truef(tb, isOp, "operation %s %s must be an object", custom, pathKey)
				v.operation(tb, custom, pathKey, op, templateParams, inherited)
			}
			continue
		}
		_, known := validOperationMethods[method]
		require.Truef(tb, known, "path %q has invalid operation %q", pathKey, method)
		require.Falsef(tb, method == "query" && !v.is32(), "path %q query operation needs OpenAPI 3.2", pathKey)
		op, ok := rawOp.(map[string]any)
		require.Truef(tb, ok, "operation %s %s must be an object", method, pathKey)
		v.operation(tb, method, pathKey, op, templateParams, inherited)
	}
}

// parameterKeys lists the "in:name" keys of a parameter list.
func parameterKeys(tb testing.TB, method, pathKey string, rawParams any) map[string]string {
	tb.Helper()
	keys := make(map[string]string)
	params, ok := rawParams.([]any)
	if !ok {
		return keys
	}
	for _, rawParam := range params {
		param, ok := rawParam.(map[string]any)
		require.Truef(tb, ok, "%s %s parameter must be an object", method, pathKey)
		in, ok := param["in"].(string)
		require.Truef(tb, ok, "%s %s parameter needs an 'in'", method, pathKey)
		name, ok := param["name"].(string)
		require.Truef(tb, ok, "%s %s parameter needs a name", method, pathKey)
		keys[in+":"+name] = in
	}
	return keys
}

// cookieStyleRule enforces the cookie style of OpenAPI 3.2: it exists only from 3.2, and only for a cookie.
func (v docValidator) cookieStyleRule(tb testing.TB, method, pathKey string, rawParams any) {
	tb.Helper()
	params, ok := rawParams.([]any)
	if !ok {
		return
	}
	for _, rawParam := range params {
		if param, isObject := rawParam.(map[string]any); isObject && param["style"] == "cookie" {
			require.Truef(tb, v.is32(), "%s %s cookie style needs OpenAPI 3.2", method, pathKey)
			require.Equalf(tb, "cookie", param["in"], "%s %s cookie style is only for a cookie", method, pathKey)
		}
	}
}

// querystringRule enforces OpenAPI 3.2: the querystring location exists only from 3.2, at most one querystring
// parameter, and none beside a query parameter, counting what an operation inherits from its path item (an own
// parameter overrides an inherited one of the same name).
func (v docValidator) querystringRule(tb testing.TB, method, pathKey string, own, inherited map[string]string) {
	tb.Helper()
	effective := make(map[string]string, len(inherited)+len(own))
	maps.Copy(effective, inherited)
	maps.Copy(effective, own)
	counts := make(map[string]int)
	for _, in := range effective {
		counts[in]++
	}
	require.Falsef(tb, counts["querystring"] > 0 && !v.is32(), "%s %s querystring parameter needs OpenAPI 3.2", method, pathKey)
	require.LessOrEqualf(tb, counts["querystring"], 1, "%s %s has more than one querystring parameter", method, pathKey)
	require.Falsef(tb, counts["querystring"] > 0 && counts["query"] > 0, "%s %s has querystring and query parameters", method, pathKey)
}

func (v docValidator) operation(tb testing.TB, method, pathKey string, op map[string]any, templateParams map[string]struct{}, inherited map[string]string) {
	tb.Helper()
	if rawID, present := op["operationId"]; present {
		id, ok := rawID.(string)
		require.Truef(tb, ok && id != "", "%s %s operationId must be a non-empty string", method, pathKey)
		_, dup := v.operationIDs[id]
		require.Falsef(tb, dup, "duplicate operationId %q", id)
		v.operationIDs[id] = struct{}{}
	}
	responses, ok := op["responses"].(map[string]any)
	require.Truef(tb, ok, "%s %s must have a responses object", method, pathKey)
	require.NotEmptyf(tb, responses, "%s %s responses must not be empty", method, pathKey)
	for code, rawResp := range responses {
		require.Truef(tb, code == "default" || isThreeDigitStatus(code), "%s %s invalid response key %q", method, pathKey, code)
		resp, ok := rawResp.(map[string]any)
		require.Truef(tb, ok, "%s %s response %q must be an object", method, pathKey, code)
		desc, ok := resp["description"].(string)
		require.Truef(tb, ok && desc != "", "%s %s response %q needs a description", method, pathKey, code)
	}

	declaredPathParams := validateParameters(tb, method, pathKey, op)
	v.querystringRule(tb, method, pathKey, parameterKeys(tb, method, pathKey, op["parameters"]), inherited)
	v.cookieStyleRule(tb, method, pathKey, op["parameters"])
	for name := range templateParams {
		_, declared := declaredPathParams[name]
		require.Truef(tb, declared, "%s %s missing path parameter %q for template", method, pathKey, name)
	}
	if rawBody, present := op["requestBody"]; present {
		require.NotEqualf(tb, "trace", method, "%s %s must not have a requestBody", method, pathKey)
		body, ok := rawBody.(map[string]any)
		require.Truef(tb, ok, "%s %s requestBody must be an object", method, pathKey)
		content, ok := body["content"].(map[string]any)
		require.Truef(tb, ok && len(content) > 0, "%s %s requestBody.content must be a non-empty object", method, pathKey)
	}
	v.servers(tb, op["servers"], method+" "+pathKey)
	validateSecurityRequirements(tb, op["security"], v.securitySchemes, method+" "+pathKey)
}

func validateParameters(tb testing.TB, method, pathKey string, op map[string]any) map[string]struct{} {
	tb.Helper()
	declaredPathParams := make(map[string]struct{})
	rawParams, present := op["parameters"]
	if !present {
		return declaredPathParams
	}
	params, ok := rawParams.([]any)
	require.Truef(tb, ok, "%s %s parameters must be an array", method, pathKey)
	seen := make(map[string]struct{})
	for _, rawParam := range params {
		param, ok := rawParam.(map[string]any)
		require.Truef(tb, ok, "%s %s parameter must be an object", method, pathKey)
		name, ok := param["name"].(string)
		require.Truef(tb, ok && name != "", "%s %s parameter needs a name", method, pathKey)
		in, ok := param["in"].(string)
		require.Truef(tb, ok, "%s %s parameter %q needs an 'in'", method, pathKey, name)
		_, validIn := validParameterLocations[in]
		require.Truef(tb, validIn, "%s %s parameter %q has invalid 'in' %q", method, pathKey, name, in)

		key := in + ":" + name
		_, dup := seen[key]
		require.Falsef(tb, dup, "%s %s duplicate parameter %s", method, pathKey, key)
		seen[key] = struct{}{}
		_, hasSchema := param["schema"]
		rawContent, hasContent := param["content"]
		require.NotEqualf(tb, hasSchema, hasContent,
			"%s %s parameter %q must have exactly one of schema/content", method, pathKey, name)
		if hasContent {
			content, ok := rawContent.(map[string]any)
			require.Truef(tb, ok && len(content) == 1,
				"%s %s parameter %q content must hold exactly one media type", method, pathKey, name)
		}
		if in == "querystring" {
			require.Truef(tb, hasContent,
				"%s %s querystring parameter %q must use content", method, pathKey, name)
		}
		if in == "path" {
			required, ok := param["required"].(bool)
			require.Truef(tb, ok && required, "%s %s path parameter %q must be required", method, pathKey, name)
			declaredPathParams[name] = struct{}{}
		}
	}
	return declaredPathParams
}

func documentSecuritySchemes(tb testing.TB, doc map[string]any) map[string]struct{} {
	tb.Helper()
	schemes := make(map[string]struct{})
	components, ok := doc["components"].(map[string]any)
	if !ok {
		return schemes
	}
	rawSchemes, ok := components["securitySchemes"].(map[string]any)
	if !ok {
		return schemes
	}
	for name := range rawSchemes {
		schemes[name] = struct{}{}
	}
	return schemes
}

func validateSecurityRequirements(tb testing.TB, rawSecurity any, schemes map[string]struct{}, where string) {
	tb.Helper()
	if rawSecurity == nil {
		return
	}
	requirements, ok := rawSecurity.([]any)
	require.Truef(tb, ok, "%s security must be an array", where)
	for _, rawReq := range requirements {
		req, ok := rawReq.(map[string]any)
		require.Truef(tb, ok, "%s security requirement must be an object", where)
		for scheme := range req {
			_, defined := schemes[scheme]
			require.Truef(tb, defined, "%s security references undefined scheme %q", where, scheme)
		}
	}
}

func pathTemplateNames(pathKey string) map[string]struct{} {
	names := make(map[string]struct{})
	for _, match := range pathTemplateRe.FindAllStringSubmatch(pathKey, -1) {
		names[match[1]] = struct{}{}
	}
	return names
}

func isThreeDigitStatus(code string) bool {
	if len(code) != 3 {
		return false
	}
	n, err := strconv.Atoi(code)
	return err == nil && n >= 100 && n <= 599
}

func Test_OpenAPI_GeneratedSpecIsValid(t *testing.T) {
	t.Parallel()
	type User struct {
		Name  string `json:"name"`
		Email string `json:"email" openapi:"format:email,description:User email"`
		ID    int    `json:"id"`
	}
	build := func(version string) []byte {
		app := fiber.New()

		Doc(app.Get("/users", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })).
			Summary("List users").
			Parameter("page", "query", false, map[string]any{"type": "integer"}, "Page number").
			Parameter("X-Trace", "header", false, nil, "Trace id").
			Parameter("session", "cookie", false, nil, "Session cookie").
			Response(fiber.StatusOK, "OK", fiber.MIMEApplicationJSON).
			ResponseHeader(fiber.StatusOK, "X-Rate-Limit", "Requests left", map[string]any{"type": "integer"}).
			Tags("users")
		Doc(app.Post("/users", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusCreated) })).
			RequestBodyContent("Create user", true, map[string]RouteMediaType{
				fiber.MIMEApplicationJSON: {Schema: SchemaOf(User{})},
				fiber.MIMEApplicationXML:  {SchemaRef: "#/components/schemas/User"},
			}).
			ResponseContent(fiber.StatusCreated, "Created", map[string]RouteMediaType{
				fiber.MIMEApplicationJSON: {Schema: SchemaOf(User{}), Encoding: map[string]any{"id": map[string]any{"contentType": "text/plain"}}},
			}).
			ResponseHeader(fiber.StatusCreated, "Location", "Created URL", map[string]any{"type": "string"}).
			ResponseLink(fiber.StatusCreated, "self", map[string]any{"operationId": "getUsersId"}).
			OperationExternalDocs("docs", "https://docs.example.com/create").
			OperationExtension(map[string]any{"servers": []any{map[string]any{"url": "https://op.example.com"}}}).
			Security(map[string][]string{"bearerAuth": {}})
		Doc(app.Get("/users/:id", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })).
			AddParameter(RouteParameter{
				Name: "fields", In: "query", Style: "form", Explode: new(true),
				Deprecated: true, AllowEmptyValue: true, AllowReserved: true,
				Schema: map[string]any{"type": "array"},
			}).
			AddParameter(RouteParameter{Name: "prefs", In: ParamInCookie, Style: "cookie"})
		app.Get("/files/*", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
		app.Get("/items/:id?", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
		Doc(app.Query("/search", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })).
			RequestBody("Query payload", true, fiber.MIMEApplicationJSON)
		Doc(app.Delete("/users/:id", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) })).Deprecated()
		Doc(app.Get("/internal", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })).Hidden()
		app.Use(New(Config{
			OpenAPIVersion:    version,
			Title:             "Validation API",
			Version:           "1.2.3",
			Summary:           "Validation API summary",
			JSONSchemaDialect: "https://spec.openapis.org/oas/3.1/dialect/base",
			Servers: []Server{
				{URL: "https://{region}.example.com", Description: "prod", Variables: map[string]ServerVariable{
					"region": {Default: "us", Enum: []string{"us", "eu"}},
				}},
			},
			Tags:         []Tag{{Name: "users", Description: "User ops", ExternalDocs: &ExternalDocs{URL: "https://docs.example.com/users"}}},
			ExternalDocs: &ExternalDocs{Description: "docs", URL: "https://docs.example.com"},
			Webhooks: map[string]any{
				"ping": map[string]any{"post": map[string]any{"responses": map[string]any{"200": map[string]any{"description": "ok"}}}},
			},
			Components: map[string]any{
				"schemas": map[string]any{"User": SchemaOf(User{})},
			},
			SecuritySchemes: map[string]any{
				"bearerAuth": map[string]any{"type": "http", "scheme": "bearer"},
			},
			Security: []map[string][]string{{"bearerAuth": {}}},
		}))

		return fetchSpecBody(t, app)
	}
	for _, version := range []string{"3.0.0", "3.1.0", "3.2.0"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			validateOpenAPIDocument(t, build(version))
		})
	}
}

// failRecorder notes a failed assertion instead of failing the test, so a test can check that a validator rejects input.
type failRecorder struct {
	testing.TB
	failed bool
}

func (*failRecorder) Helper() {}

func (r *failRecorder) Errorf(string, ...any) { r.failed = true }

func (r *failRecorder) FailNow() {
	r.failed = true
	runtime.Goexit()
}

// rejectsDocument reports whether validateOpenAPIDocument fails on raw.
func rejectsDocument(t *testing.T, raw string) bool {
	t.Helper()
	recorder := &failRecorder{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		validateOpenAPIDocument(recorder, []byte(raw)) //nolint:testifylint // go-require: recorder fails no test, its FailNow ends only this goroutine
	}()
	apptest.Recv(t, done, 5*time.Second, "validator")
	return recorder.failed
}

func Test_validateOpenAPIDocument_VersionRules(t *testing.T) {
	t.Parallel()
	const (
		ok     = `"responses":{"200":{"description":"ok"}}`
		query  = `{"name":"page","in":"query","schema":{}}`
		qs     = `{"name":"qs","in":"querystring","content":{"application/x-www-form-urlencoded":{}}}`
		qsB    = `{"name":"other","in":"querystring","content":{"application/x-www-form-urlencoded":{}}}`
		server = `[{"url":"https://example.com","name":"prod"}]`
		// cookieStyle uses the cookie style OpenAPI 3.2 adds.
		cookieStyle = `{"name":"prefs","in":"cookie","style":"cookie","schema":{}}`
	)
	doc := func(version, top, item string) string {
		return `{"openapi":"` + version + `","info":{"title":"t","version":"1"}` + top + `,"paths":{"/x":{` + item + `}}}`
	}
	op := func(params ...string) string {
		return `"get":{` + ok + `,"parameters":[` + strings.Join(params, ",") + `]}`
	}
	cases := []struct {
		name, raw string
		reject    bool
	}{
		{name: "query operation on 3.1", raw: doc("3.1.0", "", `"query":{`+ok+`}`), reject: true},
		{name: "query operation on 3.2", raw: doc("3.2.0", "", `"query":{`+ok+`}`)},
		{name: "additionalOperations on 3.1", raw: doc("3.1.0", "", `"additionalOperations":{"COPY":{`+ok+`}}`), reject: true},
		{name: "additionalOperations on 3.2", raw: doc("3.2.0", "", `"additionalOperations":{"COPY":{`+ok+`}}`)},
		{name: "server name on 3.1", raw: doc("3.1.0", `,"servers":`+server, `"get":{`+ok+`}`), reject: true},
		{name: "operation server name on 3.1", raw: doc("3.1.0", "", `"get":{`+ok+`,"servers":`+server+`}`), reject: true},
		{name: "path item server name on 3.1", raw: doc("3.1.0", "", `"servers":`+server+`,"get":{`+ok+`}`), reject: true},
		{name: "server names on 3.2", raw: doc("3.2.0", `,"servers":`+server, `"get":{`+ok+`,"servers":`+server+`}`)},
		{name: "two querystrings", raw: doc("3.2.0", "", op(qs, qsB)), reject: true},
		{name: "querystring and query", raw: doc("3.2.0", "", op(qs, query)), reject: true},
		{name: "path item querystrings", raw: doc("3.2.0", "", `"parameters":[`+qs+`,`+qsB+`],"get":{`+ok+`}`), reject: true},
		{name: "inherited query", raw: doc("3.2.0", "", `"parameters":[`+query+`],`+op(qs)), reject: true},
		{name: "inherited querystring", raw: doc("3.2.0", "", `"parameters":[`+qs+`],`+op(query)), reject: true},
		{name: "inherited other querystring", raw: doc("3.2.0", "", `"parameters":[`+qs+`],`+op(qsB)), reject: true},
		{name: "overridden querystring", raw: doc("3.2.0", "", `"parameters":[`+qs+`],`+op(qs))},
		{name: "one querystring", raw: doc("3.2.0", "", op(qs))},
		{name: "querystring on 3.1", raw: doc("3.1.0", "", op(qs)), reject: true},
		{name: "path item querystring on 3.1", raw: doc("3.1.0", "", `"parameters":[`+qs+`],"get":{`+ok+`}`), reject: true},
		{name: "path item querystring on 3.2", raw: doc("3.2.0", "", `"parameters":[`+qs+`],"get":{`+ok+`}`)},
		{name: "cookie style on 3.1", raw: doc("3.1.0", "", op(cookieStyle)), reject: true},
		{name: "path item cookie style on 3.1", raw: doc("3.1.0", "", `"parameters":[`+cookieStyle+`],"get":{`+ok+`}`), reject: true},
		{name: "cookie style on 3.2", raw: doc("3.2.0", "", op(cookieStyle))},
		{name: "cookie style on a query", raw: doc("3.2.0", "", op(`{"name":"q","in":"query","style":"cookie","schema":{}}`)), reject: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.reject, rejectsDocument(t, tc.raw))
		})
	}
}

func Test_OpenAPI_CookieStyleNeedsOpenAPI32(t *testing.T) {
	t.Parallel()
	for version, want := range map[string]any{"3.2.0": "cookie", "3.1.1": nil, "3.0.3": nil} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			consent := func(c fiber.Ctx) error { return c.Next() }
			app.Use(consent)
			Doc(app.Get("/a", omOK)).AddParameter(RouteParameter{Name: "prefs", In: ParamInCookie, Style: "cookie"})
			cookie := []RouteParameter{{Name: "theme", In: ParamInCookie, Style: "cookie"}}
			spec := modelSpec(t, app, Config{
				OpenAPIVersion: version, PathItems: map[string]PathItem{"/a": {Parameters: cookie}},
				Defaults:   []Defaults{{Parameters: []RouteParameter{{Name: "lang", In: ParamInCookie, Style: "cookie"}}}},
				Middleware: []MiddlewareDoc{{Handler: consent, Parameters: []RouteParameter{{Name: "consent", In: ParamInCookie, Style: "cookie"}}}},
			})
			// Before 3.2 the style is left out: form, the default there, explodes by default as cookie does.
			params := chainParams(t, modelOperation(t, spec, "/a", "get"))
			require.Equal(t, want, params["cookie:prefs"]["style"])
			require.Equal(t, want, params["cookie:lang"]["style"])
			require.Equal(t, want, params["cookie:consent"]["style"])
			require.Equal(t, want, chainParams(t, pathItem(t, spec, "/a"))["cookie:theme"]["style"])
			require.Equal(t, "cookie", cookie[0].Style, "the configuration is not changed")
		})
	}
}

// paramKeys lists the sorted "in:name" keys of the parameters a Path Item or operation declares, nil for none.
func paramKeys(t *testing.T, holder map[string]any) []string {
	t.Helper()
	keys := slices.Sorted(maps.Keys(chainParams(t, holder)))
	if len(keys) == 0 {
		return nil
	}
	return keys
}

// pathItem returns the Path Item a document holds for path.
func pathItem(t *testing.T, spec map[string]any, path string) map[string]any {
	t.Helper()
	return requireMap(t, requireMap(t, spec["paths"])[path])
}

func Test_OpenAPI_KeepsLastQuerystring(t *testing.T) {
	t.Parallel()
	qs := func(name, desc string) RouteParameter {
		return RouteParameter{Name: name, In: ParamInQuerystring, Description: desc}
	}
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Get("/op", listUsers)).AddParameter(qs("a", "first")).AddParameter(qs("b", "second")).
			AddParameter(RouteParameter{Name: "page", In: ParamInQuery})
		app.Get("/path", listUsers)
	}, Config{OpenAPIVersion: "3.2.0", PathItems: map[string]PathItem{
		"/path": {Parameters: []RouteParameter{qs("a", ""), qs("b", ""), {Name: "q", In: ParamInQuery}}},
	}})
	op := modelOperation(t, spec, "/op", "get")
	require.Equal(t, []string{"querystring:b"}, paramKeys(t, op))
	require.Equal(t, "second", chainParams(t, op)["querystring:b"]["description"])
	require.Equal(t, []string{"querystring:b"}, paramKeys(t, pathItem(t, spec, "/path")))
}

func Test_OpenAPI_QuerystringBesideInheritedQuery(t *testing.T) {
	t.Parallel()
	query := RouteParameter{Name: "page", In: ParamInQuery}
	qsA := RouteParameter{Name: "a", In: ParamInQuerystring}
	qsB := RouteParameter{Name: "b", In: ParamInQuerystring}
	header := RouteParameter{Name: "X-Region", In: ParamInHeader}
	cases := []struct {
		name                  string
		shared, own           []RouteParameter
		item, withOwn, others []string
	}{
		{
			name: "inherited query moves down", shared: []RouteParameter{query, header}, own: []RouteParameter{qsA},
			item: []string{"header:X-Region"}, withOwn: []string{"querystring:a"}, others: []string{"query:page"},
		},
		{
			name: "inherited querystring drops own query", shared: []RouteParameter{qsA}, own: []RouteParameter{query},
			item: []string{"querystring:a"},
		},
		{
			name: "own querystring replaces inherited one", shared: []RouteParameter{qsA}, own: []RouteParameter{qsB},
			withOwn: []string{"querystring:b"}, others: []string{"querystring:a"},
		},
		{
			name: "no conflict", shared: []RouteParameter{query}, own: []RouteParameter{header},
			item: []string{"query:page"}, withOwn: []string{"header:X-Region"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := rfSpec(t, func(app *fiber.App) {
				doc := Doc(app.Get("/items", listUsers))
				for _, p := range tc.own {
					doc.AddParameter(p)
				}
				app.Post("/items", listUsers)
				app.Connect("/items", listUsers)
			}, Config{OpenAPIVersion: "3.2.0", PathItems: map[string]PathItem{"/items": {Parameters: tc.shared}}})
			item := pathItem(t, spec, "/items")
			require.Equal(t, tc.item, paramKeys(t, item))
			require.Equal(t, tc.withOwn, paramKeys(t, modelOperation(t, spec, "/items", "get")))
			require.Equal(t, tc.others, paramKeys(t, modelOperation(t, spec, "/items", "post")))
			require.Equal(t, tc.others, paramKeys(t, requireMap(t, requireMap(t, item["additionalOperations"])[fiber.MethodConnect])))
		})
	}
}

func Test_OpenAPI_QuerystringBesideDefaultLocation(t *testing.T) {
	t.Parallel()
	shared := []RouteParameter{{Name: "q"}, {Name: "search", In: ParamInQuerystring}}
	spec := rfSpec(t, func(app *fiber.App) {
		app.Get("/path", listUsers)
		Doc(app.Get("/op", listUsers)).AddParameter(RouteParameter{Name: "search", In: ParamInQuerystring})
	}, Config{
		OpenAPIVersion: "3.2.0",
		PathItems:      map[string]PathItem{"/path": {Parameters: shared}},
		Defaults:       []Defaults{{PathPrefix: "/op", Parameters: []RouteParameter{{Name: "q"}}}},
	})
	require.Equal(t, []string{"querystring:search"}, paramKeys(t, pathItem(t, spec, "/path")))
	require.Equal(t, []string{"querystring:search"}, paramKeys(t, modelOperation(t, spec, "/op", "get")))
	// Without a querystring parameter an omitted location is still a query parameter.
	spec = rfSpec(t, func(app *fiber.App) { app.Get("/path", listUsers) },
		Config{OpenAPIVersion: "3.2.0", PathItems: map[string]PathItem{"/path": {Parameters: shared[:1]}}})
	require.Equal(t, []string{"query:q"}, paramKeys(t, pathItem(t, spec, "/path")))
}

type requiredTagParams struct {
	Sort  string `query:",required"`
	Page  int    `query:"page,required"`
	Limit int    `query:"limit"`
}

func Test_OpenAPI_RequiredLocationTag(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Typed(app, fiber.MethodGet, "/typed", func(_ fiber.Ctx, _ *requiredTagParams) (*Empty, error) { return &Empty{}, nil })
		Doc(app.Get("/doc", listUsers)).Params(ParamInQuery, requiredTagParams{})
	})
	for _, path := range []string{"/typed", "/doc"} {
		params := chainParams(t, modelOperation(t, spec, path, "get"))
		require.Equal(t, true, params["query:page"]["required"], path)
		require.Equal(t, true, params["query:Sort"]["required"], path)
		require.NotEqual(t, true, params["query:limit"]["required"], path)
	}
}

func Test_OpenAPI_MiddlewareHeadersOnDefaultResponses(t *testing.T) {
	t.Parallel()
	mine := map[string]any{"description": "mine", "schema": map[string]any{"type": "string"}}
	spec := rfSpec(t, func(app *fiber.App) {
		app.Use(requestid.New())
		app.Get("/open", listUsers)
		app.Get("/locked", chainKeyAuth(), listUsers)
	}, Config{Defaults: []Defaults{{Responses: map[int]RouteResponse{
		fiber.StatusNotFound:     {Description: "Not here"},
		fiber.StatusUnauthorized: {Description: "Default unauthorized"},
		fiber.StatusConflict:     {Description: "Conflict", Headers: map[string]any{fiber.HeaderXRequestID: mine}},
	}}}})
	require.Contains(t, chainHeaders(t, rfResp(t, spec, "/open", "get", "404")), fiber.HeaderXRequestID)
	require.Contains(t, chainHeaders(t, rfResp(t, spec, "/open", "get", "401")), fiber.HeaderXRequestID)
	conflict := chainHeaders(t, rfResp(t, spec, "/open", "get", "409"))
	require.Equal(t, "mine", requireMap(t, conflict[fiber.HeaderXRequestID])["description"])
	unauthorized := rfResp(t, spec, "/locked", "get", "401")
	require.Equal(t, "Unauthorized", unauthorized["description"], "the inferred 401 wins over the default one")
	require.Contains(t, chainHeaders(t, unauthorized), fiber.HeaderWWWAuthenticate)
	require.Contains(t, chainHeaders(t, unauthorized), fiber.HeaderXRequestID)
}

type getBodyOnlyModel struct {
	Payload string `json:"payload"`
}

func Test_OpenAPI_DroppedGetBodyPublishesNoSchema(t *testing.T) {
	t.Parallel()
	register := func(app *fiber.App) { Doc(app.Get("/search", listUsers)).Accepts(getBodyOnlyModel{}) }
	spec := rfSpec(t, register)
	require.NotContains(t, modelOperation(t, spec, "/search", "get"), "requestBody")
	if components, ok := spec["components"].(map[string]any); ok {
		require.NotContains(t, components["schemas"], "getBodyOnlyModel")
	}
	spec = rfSpec(t, register, Config{DocumentGetBodies: true})
	require.Contains(t, modelOperation(t, spec, "/search", "get"), "requestBody")
	require.Contains(t, modelSchemas(t, spec), "getBodyOnlyModel")
}

func Test_OpenAPI_DataValueExamples(t *testing.T) {
	t.Parallel()
	example := map[string]any{"dataValue": map[string]any{"a": 1.0}, "serializedValue": `{"a":1}`, "summary": "s"}
	for _, version := range []string{"3.1.0", "3.2.0"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			spec := rfSpec(t, func(app *fiber.App) {
				Doc(app.Post("/x", listUsers)).
					RequestBodyContent("body", true, map[string]RouteMediaType{
						fiber.MIMEApplicationJSON: {Examples: map[string]any{"one": example}},
					}).
					AddParameter(RouteParameter{Name: "q", In: ParamInQuery, Examples: map[string]any{"one": example}})
			}, Config{OpenAPIVersion: version})
			op := modelOperation(t, spec, "/x", "post")
			want := example
			if version == "3.1.0" {
				want = map[string]any{"value": example}
			}
			require.Equal(t, want, omMap(t, op, "requestBody", "content", fiber.MIMEApplicationJSON, "examples", "one"))
			require.Equal(t, want, omMap(t, chainParams(t, op)["query:q"], "examples", "one"))
		})
	}
}

func Test_OpenAPI_OperationServerName(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"3.1.0", "3.2.0"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			spec := rfSpec(t, func(app *fiber.App) {
				Doc(app.Get("/x", listUsers)).OperationServer(map[string]any{"url": "https://op.example.com", "name": "op"})
			}, Config{OpenAPIVersion: version})
			server := requireMap(t, requireSlice(t, modelOperation(t, spec, "/x", "get")["servers"])[0])
			require.Equal(t, "https://op.example.com", server["url"])
			if version == "3.1.0" {
				require.NotContains(t, server, "name")
			} else {
				require.Equal(t, "op", server["name"])
			}
		})
	}
}

func Test_OpenAPI_FirstDefaultParameterWins(t *testing.T) {
	t.Parallel()
	tenant := func(required bool, desc string) RouteParameter {
		return RouteParameter{Name: "X-Tenant", In: ParamInHeader, Required: required, Description: desc}
	}
	spec := rfSpec(t, func(app *fiber.App) {
		app.Get("/api/x", listUsers)
		Doc(app.Get("/api/own", listUsers)).AddParameter(tenant(false, "own"))
	}, Config{Defaults: []Defaults{
		{PathPrefix: "/api", Parameters: []RouteParameter{tenant(true, "first")}},
		{PathPrefix: "/", Parameters: []RouteParameter{tenant(false, "second"), {Name: "X-Extra", In: ParamInHeader}}},
		{PathPrefix: "/", Parameters: []RouteParameter{{Name: "x-tenant", In: ParamInHeader, Description: "third"}}},
	}})
	params := chainParams(t, modelOperation(t, spec, "/api/x", "get"))
	require.Equal(t, "first", params["header:X-Tenant"]["description"])
	require.Equal(t, true, params["header:X-Tenant"]["required"])
	require.NotContains(t, params, "header:x-tenant", "a header counts as set in any case")
	require.Contains(t, params, "header:X-Extra")
	require.Equal(t, "own", chainParams(t, modelOperation(t, spec, "/api/own", "get"))["header:X-Tenant"]["description"])
}

// exportVersions are the OpenAPI versions Test_OpenAPI_ExportDocuments writes a document for.
var exportVersions = []string{"3.0.3", "3.1.1", "3.2.0"}

// exportApp builds an app that uses most of what the middleware can document, for checking the generated
// documents against the OpenAPI specification with an external validator (see .github/workflows/openapi.yml).
func exportApp(version string) *fiber.App {
	app := fiber.New(fiber.Config{RequestMethods: append(slices.Clip(fiber.DefaultMethods), "PROPFIND")})
	app.Use(requestid.New(), limiter.New())
	app.Use(New(Config{
		OpenAPIVersion: version,
		Title:          "Export API",
		Version:        "1.0.0",
		Summary:        "Every documented feature",
		Contact:        &Contact{Name: "API team", Email: "api@example.com"},
		License:        &License{Name: "MIT", Identifier: "MIT", URL: "https://opensource.org/licenses/MIT"},
		Servers: []Server{{URL: "https://{region}.example.com", Name: "prod", Variables: map[string]ServerVariable{
			"region": {Default: "us", Enum: []string{"us", "eu"}},
		}}},
		Tags:         []Tag{{Name: "users", Description: "User operations", Summary: "Users", Kind: "nav"}},
		ExternalDocs: &ExternalDocs{URL: "https://docs.example.com"},
		Defaults: []Defaults{{
			PathPrefix: "/api",
			Tags:       []string{"api"},
			Responses:  map[int]RouteResponse{fiber.StatusNotFound: {Description: "Not found"}},
		}},
		PathItems:      map[string]PathItem{"/api/users": {Summary: "User collection"}},
		ProblemDetails: true,
	}))

	api := app.Group("/api", chainKeyAuth())
	Doc(api.Get("/users", listUsers)).
		Params(ParamInQuery, modelPaging{}).
		Returns(fiber.StatusOK, []modelUser{}).
		ResponseHeader(fiber.StatusOK, "X-Total", "Total users", map[string]any{"type": "integer"}).
		Tags("users")
	Doc(api.Post("/users", listUsers).Name("createUser")).
		Accepts(modelUser{}).
		Returns(fiber.StatusCreated, modelUser{}).
		ResponseLink(fiber.StatusCreated, "self", map[string]any{"operationId": "getApiUsersId"}).
		Callback("onCreated", map[string]any{"{$request.body#/callback}": map[string]any{
			"post": map[string]any{"responses": map[string]any{"200": map[string]any{"description": "Received"}}},
		}})
	Doc(api.Get("/users/:id<int;min(1)>", listUsers)).Params(ParamInPath, modelPathIDs{}).Params(ParamInHeader, modelHeaders{})
	Doc(api.Delete("/users/:id<int>", listUsers)).Deprecated().Security()

	Typed(app, fiber.MethodPost, "/typed/:id", func(_ fiber.Ctx, _ *userRequest) (*userResponse, error) { return &userResponse{}, nil }, WithStatus(fiber.StatusCreated))
	Typed(app, fiber.MethodGet, "/search", func(_ fiber.Ctx, _ *searchRequest) (*Empty, error) { return &Empty{}, nil })
	Typed(app, fiber.MethodGet, "/negotiated", func(_ fiber.Ctx, _ *searchRequest) (*userResponse, error) { return &userResponse{}, nil },
		WithProduces(fiber.MIMEApplicationJSON, fiber.MIMEApplicationXML))
	Typed(app, fiber.MethodPut, "/strict/:id", func(_ fiber.Ctx, _ *userRequest) (*userResponse, error) { return &userResponse{}, nil },
		WithStrictBody(), WithErrors(fiber.StatusConflict), WithErrorsFrom(fiber.NewError(fiber.StatusNotFound, "No such user")))
	TypedSSE(app, "/events/:id", map[string]any{"status": orderStatus{}, "shipped": orderShipment{}, "note": ""},
		func(_ fiber.Ctx, _ *orderRef, _ *SSESender) error { return nil }, WithStrict())
	Typed(app, fiber.MethodPut, "/upsert", func(_ fiber.Ctx, _ *Empty) (*upserted, error) { return &upserted{}, nil },
		WithStatus(fiber.StatusOK, fiber.StatusCreated, fiber.StatusNotModified))

	Doc(app.Get("/files/*", listUsers)).Produces(fiber.MIMEOctetStream)
	app.Get("/items/:id?", listUsers)
	Doc(app.Domain("tenant.example.com").Get("/tenant", listUsers)).OperationID("getTenant")
	Doc(app.Post("/upload", listUsers)).
		RequestBodyContent("Upload", true, map[string]RouteMediaType{fiber.MIMEMultipartForm: {Schema: map[string]any{
			"type": "object", "properties": map[string]any{"file": map[string]any{"type": "string", "format": "binary"}},
		}}}).
		OperationServer(map[string]any{"url": "https://uploads.example.com", "name": "uploads"})
	Doc(app.Get("/query", listUsers)).
		AddParameter(RouteParameter{Name: "filter", In: ParamInQuerystring, Content: map[string]RouteMediaType{
			fiber.MIMEApplicationForm: {Schema: map[string]any{"type": "object"}},
		}})
	Doc(app.Query("/search", listUsers)).RequestBody("Query payload", true, fiber.MIMEApplicationJSON)
	app.Add([]string{"PROPFIND"}, "/dav", listUsers)
	return app
}

func Test_OpenAPI_ExportDocuments(t *testing.T) {
	t.Parallel()
	dir := os.Getenv("OPENAPI_EXPORT_DIR")
	for _, version := range exportVersions {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			body := fetchSpecBody(t, exportApp(version))
			validateOpenAPIDocument(t, body)
			if dir != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "openapi-"+version+".json"), body, 0o600))
			}
		})
	}
}

func Test_OpenAPI_PathItemPathParametersNeedAPlaceholder(t *testing.T) {
	t.Parallel()
	spec := modelSpec(t, func() *fiber.App {
		app := fiber.New()
		app.Get("/x/:id", listUsers)
		return app
	}(), Config{PathItems: map[string]PathItem{"/x/{id}": {Parameters: []RouteParameter{
		{Name: "ghost", In: ParamInPath},
		{Name: "id", In: ParamInPath, Description: "The id"},
		{Name: "X-Region", In: ParamInHeader},
	}}}})
	item := requireMap(t, requireMap(t, spec["paths"])["/x/{id}"])
	var names []string
	for _, p := range requireSlice(t, item["parameters"]) {
		names = append(names, requireMap(t, p)["name"].(string)) //nolint:errcheck,forcetypeassert // names are strings
	}
	require.Equal(t, []string{"id", "X-Region"}, names)
}

func Test_OpenAPI_ConfiguredSuccessResponseReplacesTheSyntheticOne(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/d", listUsers)
	app.Get("/e", listUsers)
	spec := modelSpec(t, app, Config{Defaults: []Defaults{
		{PathPrefix: "/d", Responses: map[int]RouteResponse{fiber.StatusOK: {Description: "The pets", Schema: negotiatedPet{}}}},
		{PathPrefix: "/e", Responses: map[int]RouteResponse{fiber.StatusTeapot: {Description: "Tea"}}},
	}})
	ok := rfResp(t, spec, "/d", "get", "200")
	require.Equal(t, "The pets", ok["description"])
	require.Equal(t, componentRef("negotiatedPet"), contentSchema(t, ok))
	require.Equal(t, "OK", rfResp(t, spec, "/e", "get", "200")["description"], "configuration with only other statuses keeps it")
}

func Test_OpenAPI_DefaultsBadRequest(t *testing.T) {
	t.Parallel()
	handler := func(_ fiber.Ctx, _ *userRequest) (*Empty, error) { return &Empty{}, nil }
	typed := func(opts ...TypedOption) func(app *fiber.App) {
		return func(app *fiber.App) { Typed(app, fiber.MethodPost, "/api/o/:id", handler, opts...) }
	}
	autoTenant := func(c fiber.Ctx) error { var h tenantOnly; return c.Bind().WithAutoHandling().Header(&h) }
	learned := func(app *fiber.App) {
		LearnBindings(app)
		app.Post("/api/o/:id", autoTenant)
	}
	cfg := Config{Defaults: []Defaults{{
		PathPrefix: "/api", Responses: map[int]RouteResponse{fiber.StatusBadRequest: {Description: "Invalid input"}},
	}}}
	for _, tc := range []struct {
		validator fiber.StructValidator
		register  func(app *fiber.App)
		name      string
		want      string
	}{
		{name: "wins over a typed route's", register: typed(), want: "Invalid input"},
		{name: "wins over a bind's with auto handling", register: learned, want: "Invalid input"},
		// The 400 of a validator and of a strict route won before a typed route documented that of a failed bind,
		// and still do.
		{name: "loses to a validator's", register: typed(), validator: stubValidator{}, want: "Bad Request"},
		{name: "loses to a strict route's", register: typed(WithStrictBody()), want: "Bad Request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{StructValidator: tc.validator})
			tc.register(app)
			// A learned bind needs a request that reaches it.
			apptest.Do(t, app, apptest.Req(fiber.MethodPost, "/api/o/1"))
			require.Equal(t, tc.want, rfResp(t, modelSpec(t, app, cfg), "/api/o/{id}", "post", "400")["description"])
		})
	}
}
