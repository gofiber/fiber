package openapi

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type modelAddress struct {
	City string `json:"city" validate:"required"`
	Zip  string `json:"zip,omitempty" validate:"len=5"`
}

type modelUser struct {
	Boss  *modelUser   `json:"boss,omitempty"`
	Home  modelAddress `json:"home"`
	Email string       `json:"email" validate:"required,email"`
	Role  string       `json:"role" validate:"oneof=admin user"`
	Tags  []string     `json:"tags" validate:"max=5"`
	ID    int          `json:"id"`
	Age   int          `json:"age" validate:"gte=18,lte=120"`
	Score float64      `json:"score" validate:"min=0.5"`
}

type modelPaging struct {
	Page    int `query:"page" validate:"gte=1" openapi:"description:Page number,example:2"`
	PerPage int `query:"per_page,omitempty"`
}

type modelFilter struct {
	Q      string
	Sort   string `query:"-"`
	hidden string //nolint:unused // exercises the unexported-field skip
	modelPaging
}

type modelHeaders struct {
	TraceID string `header:"X-Trace-Id" validate:"required"`
}

type modelPathIDs struct {
	ID int `uri:"id" openapi:"description:User identifier"`
}

// fetchSpecBody requests the spec from an app that mounts the middleware and returns the raw document.
func fetchSpecBody(t *testing.T, app *fiber.App) []byte {
	t.Helper()
	resp := apptest.Expect(t, app, "/openapi.json", fiber.StatusOK)
	body := apptest.BodyBytes(t, resp)
	require.NoError(t, resp.Body.Close())
	return body
}

// fetchJSON decodes the spec of an app that already mounts the middleware.
func fetchJSON(t *testing.T, app *fiber.App) map[string]any {
	t.Helper()
	var spec map[string]any
	require.NoError(t, json.Unmarshal(fetchSpecBody(t, app), &spec))
	return spec
}

// modelSpec mounts the middleware on app, fetches the spec and checks the document is a valid one.
func modelSpec(t *testing.T, app *fiber.App, cfg ...Config) map[string]any {
	t.Helper()
	app.Use(New(cfg...))
	return mountedSpec(t, app)
}

// mountedSpec fetches and validates the document of an app that already mounts the middleware.
func mountedSpec(t *testing.T, app *fiber.App) map[string]any {
	t.Helper()
	body := fetchSpecBody(t, app)
	validateOpenAPIDocument(t, body)
	var spec map[string]any
	require.NoError(t, json.Unmarshal(body, &spec))
	return spec
}

// rfSpec registers routes on a fresh app and returns its validated document.
func rfSpec(t *testing.T, register func(app *fiber.App), cfg ...Config) map[string]any {
	t.Helper()
	app := fiber.New()
	register(app)
	return modelSpec(t, app, cfg...)
}

func modelOperation(t *testing.T, spec map[string]any, path, method string) map[string]any {
	t.Helper()
	return requireMap(t, requireMap(t, requireMap(t, spec["paths"])[path])[method])
}

// rfResp returns the response an operation documents for status.
func rfResp(t *testing.T, spec map[string]any, path, method, status string) map[string]any {
	t.Helper()
	return requireMap(t, chainResponses(t, modelOperation(t, spec, path, method))[status])
}

func modelSchemas(t *testing.T, spec map[string]any) map[string]any {
	t.Helper()
	return requireMap(t, requireMap(t, spec["components"])["schemas"])
}

func contentSchema(t *testing.T, holder map[string]any) map[string]any {
	t.Helper()
	return requireMap(t, requireMap(t, requireMap(t, holder["content"])[fiber.MIMEApplicationJSON])["schema"])
}

// rfKeys returns the keys of m, for comparing the exact set a document holds.
func rfKeys[V any](m map[string]V) []string { return slices.Collect(maps.Keys(m)) }

// componentRef is the Reference Object that points at a registered component schema.
func componentRef(name string) map[string]any {
	return map[string]any{"$ref": "#/components/schemas/" + name}
}

func Test_OpenAPI_ModelsBecomeComponents(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/users", listUsers)).Accepts(modelUser{}).Returns(fiber.StatusCreated, modelUser{})
	})
	body := requireMap(t, modelOperation(t, spec, "/users", "post")["requestBody"])
	require.Equal(t, true, body["required"])
	require.Equal(t, componentRef("modelUser"), contentSchema(t, body))
	created := rfResp(t, spec, "/users", "post", "201")
	require.Equal(t, "Created", created["description"])
	require.Equal(t, componentRef("modelUser"), contentSchema(t, created))

	schemas := modelSchemas(t, spec)
	user := requireMap(t, schemas["modelUser"])
	props := requireMap(t, user["properties"])
	require.Equal(t, componentRef("modelAddress"), props["home"])
	require.Equal(t, map[string]any{"anyOf": []any{componentRef("modelUser"), map[string]any{"type": "null"}}}, props["boss"], "a pointer may be null")
	require.ElementsMatch(t, []any{"email", "role", "tags", "home", "id", "age", "score"}, user["required"])
	require.Equal(t, "email", requireMap(t, props["email"])["format"])
	require.Equal(t, map[string]any{"type": "integer", "minimum": 18.0, "maximum": 120.0}, props["age"])
	require.InDelta(t, 0.5, requireMap(t, props["score"])["minimum"], 0)
	require.InDelta(t, 5, requireMap(t, props["tags"])["maxItems"], 0)
	require.Equal(t, []any{"admin", "user"}, requireMap(t, props["role"])["enum"])

	address := requireMap(t, schemas["modelAddress"])
	require.Equal(t, []any{"city"}, address["required"])
	require.Equal(t, map[string]any{"type": "string", "minLength": 5.0, "maxLength": 5.0}, requireMap(t, address["properties"])["zip"])
}

func Test_OpenAPI_ReturnsSliceNilAndAnonymous(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Get("/users", listUsers)).Returns(fiber.StatusOK, []modelUser{})
		Doc(app.Delete("/users/:id", listUsers)).Returns(fiber.StatusNoContent, nil)
		Doc(app.Get("/health", listUsers)).Returns(fiber.StatusOK, struct {
			OK bool `json:"ok"`
		}{})
	})
	require.Equal(t, map[string]any{"type": "array", "items": componentRef("modelUser")}, contentSchema(t, rfResp(t, spec, "/users", "get", "200")))
	gone := rfResp(t, spec, "/users/{id}", "delete", "204")
	require.Equal(t, "No Content", gone["description"])
	require.NotContains(t, gone, "content")
	require.Equal(t, map[string]any{
		"type":       "object",
		"properties": map[string]any{"ok": map[string]any{"type": "boolean"}},
		"required":   []any{"ok"},
	}, contentSchema(t, rfResp(t, spec, "/health", "get", "200")))
	require.NotContains(t, modelSchemas(t, spec), "")
	require.Len(t, modelSchemas(t, spec), 2)
}

func Test_OpenAPI_ComponentsKeepUserSchemas(t *testing.T) {
	t.Parallel()
	accepts := func(app *fiber.App) { Doc(app.Post("/users", listUsers)).Accepts(modelAddress{}) }
	t.Run("a taken name is qualified by package", func(t *testing.T) {
		t.Parallel()
		spec := rfSpec(t, accepts, Config{Components: map[string]any{"schemas": map[string]any{"modelAddress": map[string]any{"type": "string"}}}})
		schemas := modelSchemas(t, spec)
		require.Equal(t, map[string]any{"type": "string"}, schemas["modelAddress"])
		require.Equal(t, "object", requireMap(t, schemas["openapi.modelAddress"])["type"])
		body := requireMap(t, modelOperation(t, spec, "/users", "post")["requestBody"])
		require.Equal(t, componentRef("openapi.modelAddress"), contentSchema(t, body))
	})

	t.Run("a taken qualified name is numbered", func(t *testing.T) {
		t.Parallel()
		spec := rfSpec(t, accepts, Config{Components: map[string]any{"schemas": map[string]any{
			"modelAddress":         map[string]any{"type": "string"},
			"openapi.modelAddress": map[string]any{"type": "integer"},
		}}})
		require.Contains(t, modelSchemas(t, spec), "modelAddress_2")
	})
}

func Test_OpenAPI_ParamsFromModel(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Get("/users/:id", listUsers)).Params("query", modelFilter{}).Params("header", &modelHeaders{}).Params("path", modelPathIDs{})
	})
	params := chainParams(t, modelOperation(t, spec, "/users/{id}", "get"))
	require.Len(t, params, 5)

	require.Equal(t, map[string]any{
		"name": "page", "in": "query", "description": "Page number", "example": 2.0, "required": false,
		"schema": map[string]any{"type": "integer", "minimum": 1.0},
	}, params["query:page"])
	require.Equal(t, "integer", requireMap(t, params["query:per_page"]["schema"])["type"])
	require.Equal(t, "string", requireMap(t, params["query:Q"]["schema"])["type"])
	require.Equal(t, true, params["header:X-Trace-Id"]["required"])
	require.Equal(t, map[string]any{"name": "id", "in": "path", "required": true, "description": "User identifier", "schema": map[string]any{"type": "integer"}}, params["path:id"])
}

func Test_OpenAPI_ParamsExplicitOverride(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Get("/users", listUsers)).Params("query", modelPaging{}).Parameter("page", "query", true, map[string]any{"type": "string"}, "Override")
	})
	var pages []map[string]any
	for _, raw := range requireSlice(t, modelOperation(t, spec, "/users", "get")["parameters"]) {
		if p := requireMap(t, raw); p["name"] == "page" {
			pages = append(pages, p)
		}
	}
	require.Equal(t, []map[string]any{{"name": "page", "in": "query", "required": true, "description": "Override", "schema": map[string]any{"type": "string"}}}, pages)
}

func Test_OpenAPI_HeaderSchemaModel(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Get("/users", listUsers)).ResponseHeader(fiber.StatusOK, "X-Meta", "Meta", modelAddress{})
	})
	header := requireMap(t, chainHeaders(t, rfResp(t, spec, "/users", "get", "200"))["X-Meta"])
	require.Equal(t, componentRef("modelAddress"), header["schema"])
	require.Contains(t, modelSchemas(t, spec), "modelAddress")
}

func Test_SchemaOf_ValidateTags(t *testing.T) {
	t.Parallel()
	props := requireMap(t, SchemaOf(modelUser{})["properties"])
	require.Equal(t, "object", requireMap(t, props["home"])["type"])
	require.Equal(t, "email", requireMap(t, props["email"])["format"])
	require.Equal(t, int64(18), requireMap(t, props["age"])["minimum"])
	require.InDelta(t, 0.5, requireMap(t, props["score"])["minimum"], 0)
	require.Equal(t, int64(5), requireMap(t, props["tags"])["maxItems"])

	type formats struct {
		J *string `json:"j" validate:"required"`
		A string  `json:"a" validate:"uuid4"`
		B string  `json:"b" validate:"url"`
		C string  `json:"c" validate:"ipv6"`
		D string  `json:"d" validate:"base64"`
		E string  `json:"e" validate:"datetime=2006-01-02T15:04:05Z07:00"`
		F string  `json:"f" validate:"datetime=2006-01-02"`
		G string  `json:"g" validate:"email" openapi:"format:idn-email"`
		H string  `json:"h" validate:"min=abc"`
		K string  `json:"k,omitempty" validate:"required"`
		I bool    `json:"i" validate:"min=1"`
	}
	props = requireMap(t, SchemaOf(formats{})["properties"])
	for name, want := range map[string]string{"a": "uuid", "b": "uri", "c": "ipv6", "d": "byte", "e": "date-time", "g": "idn-email"} {
		require.Equal(t, want, requireMap(t, props[name])["format"], name)
	}
	require.NotContains(t, requireMap(t, props["f"]), "format")
	require.NotContains(t, requireMap(t, props["h"]), "minLength")
	require.NotContains(t, requireMap(t, props["i"]), "minimum")
	require.ElementsMatch(t, []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"}, SchemaOf(formats{})["required"])
}

func Test_componentName(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"Page[github.com/x/y.User]":      "Page_User",
		"Pair[main.A,main.B]":            "Pair_A_B",
		"Page[[]main.User]":              "Page_Array_User", // a slice argument keeps its shape
		"Page[main.Pair[main.A,main.B]]": "Page_Pair_A_B",
		"Plain":                          "Plain",
		"User":                           "User",
		"":                               "_",
	} {
		require.Equal(t, want, componentName(in), in)
	}
}

func Test_keyName(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{"Page[pkg.User]": "Page_pkg.User_", "a-b_c.d": "a-b_c.d", "é": "_", "": "", "日本語": "___"} {
		require.Equal(t, want, keyName(in), in)
	}
}

func Test_schemaRegistry_NilResolvesInline(t *testing.T) {
	t.Parallel()
	var reg *schemaRegistry
	require.Nil(t, reg.resolve(nil))
	require.Nil(t, reg.resolve(map[string]any{}))
	require.Equal(t, map[string]any{"type": "string"}, reg.resolve(map[string]any{"type": "string"}))
	require.Equal(t, "object", reg.resolve(modelAddress{})["type"])
	require.Nil(t, reg.componentSchemas())
}

func Test_expandParameterModels_SkipsWhatIsNotAStruct(t *testing.T) {
	t.Parallel()
	require.Empty(t, expandParameterModels([]RouteParameterModel{{In: "query", Model: nil}, {In: "query", Model: 42}, {In: "query", Model: "text"}}, nil))
	require.Len(t, expandParameterModels([]RouteParameterModel{{In: "query", Model: &modelPaging{}}}, nil), 2)
}

func Test_resolveHeaderSchemas(t *testing.T) {
	t.Parallel()
	require.Nil(t, resolveHeaderSchemas(nil, nil))
	headers := map[string]any{
		"plain":  "not an object",
		"mapped": map[string]any{"schema": map[string]any{"type": "string"}},
		"model":  map[string]any{"description": "d", "schema": modelAddress{}},
	}
	resolved := resolveHeaderSchemas(headers, nil)
	require.Equal(t, "not an object", resolved["plain"])
	require.Equal(t, headers["mapped"], resolved["mapped"])
	model := requireMap(t, resolved["model"])
	require.Equal(t, "d", model["description"])
	require.Equal(t, "object", requireMap(t, model["schema"])["type"])
	require.Equal(t, modelAddress{}, requireMap(t, headers["model"])["schema"], "the caller's map still holds the Go value")
}

type orderNode struct {
	Name string      `json:"name"`
	Kids []orderNode `json:"kids"`
}

type orderPage[T any] struct {
	Items []T `json:"items"`
}

func Test_OpenAPI_ComponentsDoNotDependOnRegistrationOrder(t *testing.T) {
	t.Parallel()
	build := func(first, second any) map[string]any {
		spec := rfSpec(t, func(app *fiber.App) {
			Doc(app.Post("/a", listUsers)).Accepts(first)
			Doc(app.Post("/b", listUsers)).Accepts(second)
		})
		return requireMap(t, modelSchemas(t, spec)["orderNode"])
	}
	pageFirst := build(orderPage[orderNode]{}, orderNode{})
	require.Equal(t, build(orderNode{}, orderPage[orderNode]{}), pageFirst)
	require.Equal(t, map[string]any{"type": "array", "items": componentRef("orderNode")}, requireMap(t, requireMap(t, pageFirst["properties"])["kids"]))
}

type refSiblingInner struct {
	ID int `json:"id" openapi:"example:7"`
}

type refSiblingOuter struct {
	Inner refSiblingInner `json:"inner" openapi:"description:the inner,readOnly"`
}

func Test_OpenAPI_RefSiblingsAreWrappedBefore31(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"3.0.0", "3.0.3", "3.1.0", "3.2.0"} {
		spec := rfSpec(t, func(app *fiber.App) { Doc(app.Post("/x", listUsers)).Accepts(refSiblingOuter{}) }, Config{OpenAPIVersion: version})
		got := requireMap(t, requireMap(t, requireMap(t, modelSchemas(t, spec)["refSiblingOuter"])["properties"])["inner"])
		require.Equal(t, "the inner", got["description"], version)
		if strings.HasPrefix(version, "3.0") {
			require.NotContains(t, got, "$ref", version)
			require.Equal(t, []any{componentRef("refSiblingInner")}, got["allOf"], version)
			require.Equal(t, true, got["readOnly"], version)
		} else {
			require.Equal(t, "#/components/schemas/refSiblingInner", got["$ref"], version)
		}
	}
}

type uploadForm struct {
	Name  string `json:"name" form:"display_name"`
	Skip  string `json:"skip" form:"-"`
	Plain string
	Count int `json:"count" form:"count" validate:"required"`
}

func Test_OpenAPI_FormBodiesReadFormTags(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/json", listUsers)).Accepts(uploadForm{}, fiber.MIMEApplicationJSON)
		Doc(app.Post("/form", listUsers)).Accepts(uploadForm{}, fiber.MIMEMultipartForm, fiber.MIMEApplicationForm)
	})
	body := func(path, mediaType string) map[string]any {
		content := requireMap(t, requireMap(t, modelOperation(t, spec, path, "post")["requestBody"])["content"])
		return requireMap(t, requireMap(t, content[mediaType])["schema"])
	}
	schemas := modelSchemas(t, spec)
	require.Equal(t, componentRef("uploadForm"), body("/json", fiber.MIMEApplicationJSON))
	require.Equal(t, componentRef("uploadForm_form"), body("/form", fiber.MIMEMultipartForm))
	require.Equal(t, componentRef("uploadForm_form"), body("/form", fiber.MIMEApplicationForm))

	require.ElementsMatch(t, []string{"name", "skip", "Plain", "count"}, rfKeys(requireMap(t, requireMap(t, schemas["uploadForm"])["properties"])))
	formProps := requireMap(t, requireMap(t, schemas["uploadForm_form"])["properties"])
	require.ElementsMatch(t, []string{"display_name", "count", "Plain"}, rfKeys(formProps), "a field with no form tag binds by its Go name")
	require.Equal(t, []any{"count"}, requireMap(t, schemas["uploadForm_form"])["required"])
}

func Test_OpenAPI_BodylessStatusesCarryNoContent(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Get("/g", listUsers)).Returns(fiber.StatusNoContent, uploadForm{}).
			Response(fiber.StatusNotModified, "unchanged", fiber.MIMEApplicationJSON).Returns(fiber.StatusOK, uploadForm{})
	})
	require.NotContains(t, rfResp(t, spec, "/g", "get", "204"), "content")
	require.NotContains(t, rfResp(t, spec, "/g", "get", "304"), "content")
	require.Contains(t, rfResp(t, spec, "/g", "get", "200"), "content")
}

type nullableModel struct {
	Count  *int            `json:"count"`
	Name   *string         `json:"name" openapi:"description:optional name"`
	Kind   *string         `json:"kind" validate:"oneof=a b"`
	Inner  *nullableInner  `json:"inner" openapi:"description:the inner"`
	Quoted *int            `json:"quoted,string"`
	Items  []nullableInner `json:"items"`
	Plain  int             `json:"plain"`
}

type nullableInner struct {
	ID int `json:"id"`
}

func Test_OpenAPI_PointerFieldsAreNullable(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"3.1.0", "3.2.0", "3.0.0", "3.0.3"} {
		spec := rfSpec(t, func(app *fiber.App) { Doc(app.Post("/x", listUsers)).Accepts(nullableModel{}) }, Config{OpenAPIVersion: version})
		got := requireMap(t, requireMap(t, modelSchemas(t, spec)["nullableModel"])["properties"])
		prop := func(name string) map[string]any { return requireMap(t, got[name]) }
		inner := prop("inner")
		require.Equal(t, []any{"a", "b", nil}, prop("kind")["enum"], version)
		require.Equal(t, "the inner", inner["description"], version)
		if strings.HasPrefix(version, "3.0") {
			require.Equal(t, "integer", prop("count")["type"], version)
			require.Equal(t, true, prop("count")["nullable"], version)
			require.Equal(t, "string", prop("quoted")["type"], version)
			require.Equal(t, true, prop("quoted")["nullable"], version)
			require.Equal(t, []any{componentRef("nullableInner"), map[string]any{"type": "object", "nullable": true, "enum": []any{nil}}}, inner["anyOf"], version)
			require.NotContains(t, inner, "nullable", version, "3.0 defines nullable only next to a type")
			require.NotContains(t, prop("plain"), "nullable", version)
			continue
		}
		require.Equal(t, []any{"integer", "null"}, prop("count")["type"], version)
		require.Equal(t, []any{"string", "null"}, prop("name")["type"], version)
		require.Equal(t, "optional name", prop("name")["description"], version)
		require.Equal(t, []any{componentRef("nullableInner"), map[string]any{"type": "null"}}, inner["anyOf"], version)
		require.Equal(t, "integer", prop("plain")["type"], version, "a non-pointer is never null")
		require.Equal(t, []any{"string", "null"}, prop("quoted")["type"], version, "a quoted number is written as a string, null when nil")
		require.Equal(t, "array", prop("items")["type"], version, "a slice is not made nullable")
	}
}

type nullableElementsModel struct {
	ByKey  map[string]*int  `json:"by_key"`
	Names  []*string        `json:"names"`
	Inners []*nullableInner `json:"inners"`
	Nested [][]*int         `json:"nested"`
	Nicks  []*string        `json:"nicks" validate:"dive,omitempty,min=3"`
	Kinds  []*string        `json:"kinds" validate:"dive,oneof=a b"`
	Plain  []string         `json:"plain"`
}

type nullableElementsForm struct {
	Files []*multipart.FileHeader `form:"files"`
}

type nullableElementsEither string

func (nullableElementsEither) OpenAPISchema() map[string]any {
	return AnyOf([]*int{}, map[string]any{"type": "string"})
}

type nullableElementsQuery struct {
	Either nullableElementsEither `query:"either"`
	IDs    []*int                 `query:"ids"`
}

func Test_OpenAPI_PointerElementsAreNullable(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		null    func(typ string, extra map[string]any) map[string]any
		inner   map[string]any
		version string
	}{
		{
			version: "3.1.0",
			null: func(typ string, extra map[string]any) map[string]any {
				schema := map[string]any{"type": []any{typ, "null"}}
				maps.Copy(schema, extra)
				return schema
			},
			inner: map[string]any{"anyOf": []any{componentRef("nullableInner"), map[string]any{"type": "null"}}},
		},
		{
			version: "3.0.3",
			null: func(typ string, extra map[string]any) map[string]any {
				schema := map[string]any{"type": typ, "nullable": true}
				maps.Copy(schema, extra)
				return schema
			},
			inner: map[string]any{"anyOf": []any{componentRef("nullableInner"), map[string]any{"type": "object", "nullable": true, "enum": []any{nil}}}},
		},
	} {
		spec := rfSpec(t, func(app *fiber.App) {
			Doc(app.Post("/x", listUsers)).Accepts(nullableElementsModel{})
			Doc(app.Post("/list", listUsers)).Accepts([]*nullableInner{})
			TypedSSE(app, "/sse", map[string]any{"ids": []*int{}}, func(_ fiber.Ctx, _ *Empty, _ *SSESender) error { return nil })
			Doc(app.Post("/form", listUsers)).Accepts(nullableElementsForm{}, fiber.MIMEMultipartForm)
			Doc(app.Get("/q", listUsers)).Params(ParamInQuery, nullableElementsQuery{}).
				Parameter("tags", ParamInQuery, false, []*string{}, "").
				ResponseHeader(fiber.StatusOK, "X-Tags", "", []*string{}).
				ResponseHeader(fiber.StatusOK, "X-Either", "", nullableElementsEither(""))
		}, Config{OpenAPIVersion: tc.version})
		schemas := modelSchemas(t, spec)
		prop := func(name string) map[string]any {
			return requireMap(t, requireMap(t, requireMap(t, schemas["nullableElementsModel"])["properties"])[name])
		}

		require.Equal(t, tc.null("string", nil), prop("names")["items"], tc.version)
		require.Equal(t, tc.inner, prop("inners")["items"], tc.version)
		require.Equal(t, tc.null("integer", nil), prop("by_key")["additionalProperties"], tc.version)
		require.Equal(t, map[string]any{"type": "array", "items": tc.null("integer", nil)}, prop("nested")["items"], tc.version)
		// The rules after dive are read before null is let in, and oneof gains it like a pointer field's does.
		require.Equal(t, tc.null("string", map[string]any{"minLength": 3.0}), prop("nicks")["items"], tc.version)
		require.Equal(t, tc.null("string", map[string]any{"enum": []any{"a", "b", nil}}), prop("kinds")["items"], tc.version)
		require.Equal(t, map[string]any{"type": "string"}, prop("plain")["items"], tc.version)

		body := contentSchema(t, requireMap(t, modelOperation(t, spec, "/list", "post")["requestBody"]))
		require.Equal(t, map[string]any{"type": "array", "items": tc.inner}, body, tc.version)
		stream := requireMap(t, requireMap(t, requireMap(t, requireMap(t, modelOperation(t, spec, "/sse", "get")["responses"])["200"])["content"])["text/event-stream"])
		event := requireMap(t, requireMap(t, stream["schema"])["items"])
		require.Equal(t, map[string]any{"type": "array", "items": tc.null("integer", nil)}, requireMap(t, event["properties"])["data"], tc.version)

		// An uploaded file part is never null, and neither a parameter nor a header carries one.
		formContent := requireMap(t, requireMap(t, modelOperation(t, spec, "/form", "post")["requestBody"])["content"])
		formRef := requireMap(t, requireMap(t, formContent[fiber.MIMEMultipartForm])["schema"])["$ref"]
		require.Equal(t, componentRef("nullableElementsForm_form")["$ref"], formRef, tc.version)
		form := requireMap(t, requireMap(t, schemas["nullableElementsForm_form"])["properties"])
		require.Equal(t, map[string]any{"type": "string", "format": "binary"}, requireMap(t, form["files"])["items"], tc.version)
		params := chainParams(t, modelOperation(t, spec, "/q", "get"))
		require.Equal(t, map[string]any{"type": "integer"}, requireMap(t, params["query:ids"]["schema"])["items"], tc.version)
		require.Equal(t, map[string]any{"type": "string"}, requireMap(t, params["query:tags"]["schema"])["items"], tc.version)
		headers := requireMap(t, requireMap(t, requireMap(t, modelOperation(t, spec, "/q", "get")["responses"])["200"])["headers"])
		require.Equal(t, map[string]any{"type": "string"}, requireMap(t, requireMap(t, headers["X-Tags"])["schema"])["items"], tc.version)
		either := map[string]any{"anyOf": []any{map[string]any{"type": "array", "items": map[string]any{"type": "integer"}}, map[string]any{"type": "string"}}}
		require.Equal(t, either, params["query:either"]["schema"], tc.version)
		require.Equal(t, either, requireMap(t, headers["X-Either"])["schema"], tc.version)
	}
}

type exampleInner struct {
	Name string `json:"name" openapi:"example:bob"`
}

type exampleOuter struct {
	Pointer *exampleInner `json:"pointer"`
	Plain   exampleInner  `json:"plain" openapi:"description:the plain one"`
}

// Test_OpenAPI_NullableReferenceKeepsNestedExample checks that a struct pointer, whose reference nullable wraps
// in an anyOf, still lends its model's example to the object example in every dialect.
func Test_OpenAPI_NullableReferenceKeepsNestedExample(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"3.0.3", "3.1.0", "3.2.0"} {
		spec := rfSpec(t, func(app *fiber.App) { Doc(app.Post("/x", listUsers)).Accepts(exampleOuter{}) }, Config{OpenAPIVersion: version})
		want := map[string]any{"name": "bob"}
		require.Equal(t, map[string]any{"pointer": want, "plain": want}, requireMap(t, modelSchemas(t, spec)["exampleOuter"])["example"], version)
	}
}

func sameNamedOK() any {
	type Response struct {
		Data string `json:"data"`
	}
	return Response{}
}

func sameNamedError() any {
	type Response struct {
		Message string `json:"message"`
	}
	return Response{}
}

// Test_OpenAPI_SameNamedModelsKeepTheirNames checks that two models sharing a type name get the same component
// names in every generation: responses are walked in order, so map order cannot hand the bare name to either.
func Test_OpenAPI_SameNamedModelsKeepTheirNames(t *testing.T) {
	t.Parallel()
	for range 50 {
		spec := rfSpec(t, func(app *fiber.App) {
			Doc(app.Get("/x", listUsers)).Returns(fiber.StatusOK, sameNamedOK()).Returns(fiber.StatusBadRequest, sameNamedError())
		})
		require.Equal(t, componentRef("Response"), contentSchema(t, rfResp(t, spec, "/x", "get", "200")))
		require.Equal(t, componentRef("openapi.Response"), contentSchema(t, rfResp(t, spec, "/x", "get", "400")))
	}
}

type mixedLocations struct {
	Trace  string `header:"X-Trace" validate:"required"`
	Cookie string `cookie:"sid"`
	Free   string
	Page   int `query:"page"`
	ID     int `uri:"id"`
}

func Test_OpenAPI_ParamsSkipFieldsTaggedForOtherLocations(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Get("/q/:id", listUsers)).Params(ParamInQuery, mixedLocations{}).Params(ParamInHeader, mixedLocations{}).Params(ParamInCookie, mixedLocations{})
	})
	params := chainParams(t, modelOperation(t, spec, "/q/{id}", "get"))
	// An untagged field binds by name from any source.
	require.ElementsMatch(t, []string{"path:id", "query:page", "query:Free", "header:X-Trace", "header:Free", "cookie:sid", "cookie:Free"}, rfKeys(params))
	require.Equal(t, true, params["header:X-Trace"]["required"])
}

// boundedTimeout is how long apptest.Bounded waits before calling a deadlock.
const boundedTimeout = 10 * time.Second

type exclusiveBounds struct {
	Name  string  `json:"name" validate:"gt=2,lt=9"`
	Items []int   `json:"items" validate:"gt=1"`
	Count int     `json:"count" validate:"gt=0,lt=10"`
	Price float64 `json:"price" validate:"gt=0,lt=10"`
}

func Test_SchemaOf_ExclusiveBounds(t *testing.T) {
	t.Parallel()
	props := requireMap(t, SchemaOf(exclusiveBounds{})["properties"])
	require.Equal(t, map[string]any{"type": "string", "minLength": int64(3), "maxLength": int64(8)}, props["name"])
	require.Equal(t, map[string]any{"type": "integer", "minimum": int64(1), "maximum": int64(9)}, props["count"])
	require.Equal(t, map[string]any{"type": "number"}, props["price"])
	require.EqualValues(t, 2, requireMap(t, props["items"])["minItems"])
}

func Test_OpenAPI_EmptyResponseDescriptionFallsBack(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Doc(app.Get("/x", func(c fiber.Ctx) error { return c.SendString("x") })).
		Response(fiber.StatusNotFound, "", fiber.MIMEApplicationJSON).
		Response(0, "", fiber.MIMEApplicationJSON)
	app.Use(New())
	responses := fetchSpec(t, app).Paths["/x"]["get"].Responses
	require.Equal(t, "Not Found", responses["404"].Description)
	for code, resp := range responses {
		require.NotEmpty(t, resp.Description, code)
	}
}

type quotedJSONParams struct {
	Level int `query:"lvl" json:"lvl,string" validate:"oneof=1 2"`
	Page  int `query:"page" json:"page,string" validate:"gte=1"`
	Mode  int `query:"mode" json:"mode,string" validate:"eq=3"`
}

func Test_OpenAPI_ParamsKeepRulesOfQuotedJSONFields(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) { Doc(app.Get("/p", listUsers)).Params(ParamInQuery, quotedJSONParams{}) })
	params := chainParams(t, modelOperation(t, spec, "/p", "get"))
	// The json ,string option quotes the number only in a JSON body, so a query integer keeps its rules.
	require.Equal(t, map[string]any{"type": "integer", "enum": []any{1.0, 2.0}}, params["query:lvl"]["schema"])
	require.Equal(t, map[string]any{"type": "integer", "minimum": 1.0}, params["query:page"]["schema"])
	require.Equal(t, map[string]any{"type": "integer", "enum": []any{3.0}}, params["query:mode"]["schema"])
}

func Test_OpenAPI_ParameterSchemaKeepsItsOwnType(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Get("/p", listUsers)).
			AddParameter(RouteParameter{Name: "either", In: ParamInQuery, Schema: map[string]any{
				"oneOf": []any{map[string]any{"type": "integer"}, map[string]any{"type": "string"}},
			}}).
			AddParameter(RouteParameter{Name: "ints", In: ParamInQuery, Schema: map[string]any{"enum": []int{1, 2}}})
	})
	params := chainParams(t, modelOperation(t, spec, "/p", "get"))
	require.NotContains(t, requireMap(t, params["query:either"]["schema"]), "type")
	require.Equal(t, "integer", requireMap(t, params["query:ints"]["schema"])["type"])
}

type refParamAddress struct {
	City string `json:"city"`
}

type refParamModel struct {
	Home refParamAddress `query:"home" openapi:"format:custom"`
}

func Test_OpenAPI_ParamsModelRefSiblings(t *testing.T) {
	t.Parallel()
	for version, wrapped := range map[string]bool{"3.0.3": true, "3.1.0": false} {
		spec := rfSpec(t, func(app *fiber.App) { Doc(app.Get("/p", listUsers)).Params(ParamInQuery, refParamModel{}) }, Config{OpenAPIVersion: version})
		params := requireSlice(t, modelOperation(t, spec, "/p", "get")["parameters"])
		require.Len(t, params, 1, version)
		schema := requireMap(t, requireMap(t, params[0])["schema"])
		require.Equal(t, !wrapped, schema["$ref"] != nil, version)
		require.Equal(t, wrapped, schema["allOf"] != nil, version)
		require.Equal(t, "custom", schema["format"], version)
	}
}

func Test_OpenAPI_DefinedMapTypesAreRawSchemas(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Get("/x", listUsers)).
			Returns(fiber.StatusOK, fiber.Map{"type": "object", "properties": fiber.Map{"id": fiber.Map{"type": "integer"}}}).
			Parameter("q", ParamInQuery, false, fiber.Map{"type": "integer"}, "")
	}, Config{ErrorSchema: fiber.Map{"type": "object", "properties": fiber.Map{"error": fiber.Map{"type": "string"}}}})
	schema := contentSchema(t, rfResp(t, spec, "/x", "get", "200"))
	require.Equal(t, "object", schema["type"])
	require.NotContains(t, schema, "additionalProperties", "the map's Go type must not be reflected")
	require.Contains(t, requireMap(t, schema["properties"]), "id")
	require.Equal(t, "integer", requireMap(t, chainParams(t, modelOperation(t, spec, "/x", "get"))["query:q"]["schema"])["type"])
}

type orphanInner struct {
	V string `json:"v"`
}

type orphanFilter struct {
	Inner orphanInner `query:"inner"`
}

// Test_OpenAPI_DroppedDuplicatesRegisterNothing checks that a route dropped as a duplicate (the same template up to
// parameter names, so the first registration wins) leaves no component schema or security scheme behind.
func Test_OpenAPI_DroppedDuplicatesRegisterNothing(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		app.Get("/a/:id", listUsers)
		Doc(app.Get("/a/:name", listUsers)).Params(ParamInQuery, orphanFilter{})
	})
	if components, ok := spec["components"].(map[string]any); ok {
		require.NotContains(t, components, "schemas")
	}

	spec = rfSpec(t, func(app *fiber.App) {
		app.Get("/a/:id", chainBasicAuth(), listUsers)
		app.Get("/a/:name", chainKeyAuth(), listUsers)
	})
	schemes := requireMap(t, requireMap(t, spec["components"])["securitySchemes"])
	require.Contains(t, schemes, securitySchemeBasic)
	require.NotContains(t, schemes, securitySchemeBearer)
}

type userRequest struct {
	Q     string `query:"q"`
	Token string `header:"X-Token"`
	Name  string `json:"name" validate:"required"`
	ID    int    `uri:"id"`
}

type userResponse struct {
	Echo string `json:"echo"`
}

type searchRequest struct {
	Q string `query:"q"`
}

// rfJSONPost builds a JSON POST request to target.
func rfJSONPost(target, body string) *http.Request {
	req := httptest.NewRequest(fiber.MethodPost, target, strings.NewReader(body))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	return req
}

func Test_OpenAPI_TypedRegistersAndDocuments(t *testing.T) {
	t.Parallel()
	var order []string
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/users/:id", func(c fiber.Ctx, req *userRequest) (*userResponse, error) {
		order = append(order, "handler")
		return &userResponse{Echo: strings.Join([]string{c.Params("id"), req.Q, req.Token, req.Name}, "|")}, nil
	}, WithStatus(fiber.StatusCreated), WithMiddleware(func(c fiber.Ctx) error {
		order = append(order, "middleware")
		return c.Next()
	})).Summary("Create a user")
	Typed(app, fiber.MethodGet, "/search", func(_ fiber.Ctx, req *searchRequest) (*Empty, error) {
		if req.Q == "boom" {
			return nil, errors.New("boom")
		}
		return &Empty{}, nil
	})
	Typed(app, fiber.MethodGet, "/nothing", func(_ fiber.Ctx, _ *searchRequest) (*userResponse, error) {
		return nil, nil //nolint:nilnil // a nil response is the case under test
	})

	req := rfJSONPost("/users/7?q=x", `{"name":"ann"}`)
	req.Header.Set("X-Token", "tok")
	require.JSONEq(t, `{"echo":"7|x|tok|ann"}`, apptest.Body(t, apptest.Expect(t, app, req, fiber.StatusCreated)))
	require.Equal(t, []string{"middleware", "handler"}, order)
	apptest.Expect(t, app, "/search?q=ok", fiber.StatusNoContent)
	apptest.Expect(t, app, "/search?q=boom", fiber.StatusInternalServerError)
	apptest.Expect(t, app, "/nothing", fiber.StatusOK)

	spec := modelSpec(t, app)
	post := modelOperation(t, spec, "/users/{id}", "post")
	require.Equal(t, "Create a user", post["summary"])
	params := chainParams(t, post)
	for _, key := range []string{"path:id", "query:q", "header:X-Token"} {
		require.Contains(t, params, key)
	}
	require.Equal(t, componentRef("userRequest_request"), contentSchema(t, requireMap(t, post["requestBody"])))
	bodySchema := requireMap(t, modelSchemas(t, spec)["userRequest_request"])
	require.Equal(t, map[string]any{"name": map[string]any{"type": "string"}}, bodySchema["properties"], "a parameter is not part of the body")
	require.Equal(t, []any{"name"}, bodySchema["required"])
	require.Equal(t, componentRef("userResponse"), contentSchema(t, rfResp(t, spec, "/users/{id}", "post", "201")))

	search := modelOperation(t, spec, "/search", "get")
	require.Contains(t, chainParams(t, search), "query:q")
	require.NotContains(t, search, "requestBody", "a request with no body fields has no body")
	require.NotContains(t, rfResp(t, spec, "/search", "get", "204"), "content")
}

type plainBody struct {
	Name string `json:"name"`
}

func Test_OpenAPI_RequestBodiesLeaveOutParameters(t *testing.T) {
	t.Parallel()
	schemas := modelSchemas(t, rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/users/:id", listUsers)).Accepts(userRequest{}).Returns(fiber.StatusOK, userRequest{})
		Doc(app.Post("/plain", listUsers)).Accepts(plainBody{}).Returns(fiber.StatusOK, plainBody{})
	}))
	require.Contains(t, requireMap(t, requireMap(t, schemas["userRequest"])["properties"]), "ID", "a response keeps every field")
	require.NotContains(t, requireMap(t, requireMap(t, schemas["userRequest_request"])["properties"]), "ID")
	require.Contains(t, schemas, "plainBody")
	require.NotContains(t, schemas, "plainBody_request", "a struct without parameter fields is described once")
}

func Test_OpenAPI_TypedDocumentsAnEmptyRouteWithoutABody(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodDelete, "/things/:id", func(_ fiber.Ctx, _ *struct {
		ID int `uri:"id"`
	},
	) (*Empty, error) {
		return &Empty{}, nil
	})
	spec := modelSpec(t, app)
	op := modelOperation(t, spec, "/things/{id}", "delete")
	require.NotContains(t, op, "requestBody")
	require.Contains(t, chainResponses(t, op), "204")
	require.Contains(t, chainParams(t, op), "path:id")
	apptest.Expect(t, app, httptest.NewRequest(fiber.MethodDelete, "/things/3", http.NoBody), fiber.StatusNoContent)
	_, err := json.Marshal(spec)
	require.NoError(t, err)
}

func Test_OpenAPI_TypedDeclaresParametersInAFixedOrder(t *testing.T) {
	t.Parallel()
	for range 20 {
		app := fiber.New()
		Typed(app, fiber.MethodPost, "/users/:id", func(_ fiber.Ctx, _ *userRequest) (*userResponse, error) { return &userResponse{}, nil })
		var in []ParamLocation
		for _, route := range app.GetRoutes() {
			if route.Path != "/users/:id" {
				continue
			}
			op := OperationOf(&route)
			for i := range op.ParameterModels {
				in = append(in, op.ParameterModels[i].In)
			}
			break
		}
		require.Equal(t, []ParamLocation{ParamInPath, ParamInQuery, ParamInHeader}, in)
	}
}

type strictRequest struct {
	Name    string `json:"name"`
	Plain   string
	Token   string `header:"X-Token"`
	Page    int    `query:"page"`
	ID      int    `uri:"id"`
	IsAdmin bool   `json:"is_admin"`
}

type strictEcho struct {
	Name    string `json:"name"`
	Plain   string `json:"plain"`
	Token   string `json:"token"`
	Page    int    `json:"page"`
	ID      int    `json:"id"`
	IsAdmin bool   `json:"is_admin"`
}

func echoStrict(_ fiber.Ctx, req *strictRequest) (*strictEcho, error) {
	return &strictEcho{Name: req.Name, Plain: req.Plain, Token: req.Token, Page: req.Page, ID: req.ID, IsAdmin: req.IsAdmin}, nil
}

func Test_OpenAPI_TypedBindsEachFieldOnlyFromItsSource(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/u/:id", echoStrict)
	send := func(target, body string) *strictEcho {
		req := rfJSONPost(target, body)
		req.Header.Set("X-Token", "tok")
		req.Header.Set("IsAdmin", "true")
		req.Header.Set("Is_admin", "true")
		req.Header.Set(fiber.HeaderCookie, "IsAdmin=true; is_admin=true; Plain=cookie; Name=cookie")
		var got strictEcho
		require.NoError(t, json.Unmarshal(apptest.BodyBytes(t, apptest.Expect(t, app, req, fiber.StatusOK)), &got))
		return &got
	}
	got := send("/u/7?page=3&IsAdmin=true&is_admin=true&Plain=query&Name=query", `{"name":"ann"}`)
	require.Equal(t, &strictEcho{Name: "ann", Token: "tok", Page: 3, ID: 7}, got, "a body field is not filled from the query, a header or a cookie")
	got = send("/u/7", `{"name":"ann","is_admin":true,"Plain":"body","Token":"forged","Page":9,"ID":99}`)
	require.Equal(t, &strictEcho{Name: "ann", Plain: "body", Token: "tok", ID: 7, IsAdmin: true}, got, "a parameter is not filled from the body")
	apptest.Expect(t, app, rfJSONPost("/u/1", `{"name":`), fiber.StatusBadRequest)
}

func Test_OpenAPI_TypedEmptyResponseHasNoBodyAtAnyStatus(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/jobs", func(_ fiber.Ctx, _ *struct{}) (*Empty, error) { return &Empty{}, nil }, WithStatus(fiber.StatusAccepted))
	resp := apptest.Expect(t, app, rfJSONPost("/jobs", "{}"), fiber.StatusAccepted)
	require.Empty(t, apptest.Body(t, resp), "not the status text")
}

func Test_OpenAPI_TypedDocumentsOnlyTaggedParameters(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/u/:id", echoStrict)
	Doc(app.Get("/plain", listUsers)).Params(ParamInQuery, strictRequest{})
	spec := modelSpec(t, app)

	params := chainParams(t, modelOperation(t, spec, "/u/{id}", "post"))
	keys := make([]string, 0, len(params))
	for key := range params {
		keys = append(keys, key)
	}
	require.ElementsMatch(t, []string{"path:id", "query:page", "header:X-Token"}, keys, "body fields are not parameters")
	require.Contains(t, chainParams(t, modelOperation(t, spec, "/plain", "get")), "query:Plain", "Params still documents an untagged field")
}

type formOnlyRequest struct {
	Name string `json:"-" form:"name"`
}

func Test_OpenAPI_TypedBindsAFormFieldTheJSONTagIgnores(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/f", func(_ fiber.Ctx, req *formOnlyRequest) (*strictEcho, error) { return &strictEcho{Name: req.Name}, nil })
	req := httptest.NewRequest(fiber.MethodPost, "/f", strings.NewReader("name=ann"))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationForm)
	var got strictEcho
	require.NoError(t, json.Unmarshal(apptest.BodyBytes(t, apptest.Expect(t, app, req, fiber.StatusOK)), &got))
	require.Equal(t, "ann", got.Name)

	// It is documented as it is bound: as a form, not as a JSON object without properties.
	spec := modelSpec(t, app)
	content := requireMap(t, requireMap(t, modelOperation(t, spec, "/f", "post")["requestBody"])["content"])
	require.NotContains(t, content, fiber.MIMEApplicationJSON)
	require.Contains(t, content, fiber.MIMEMultipartForm)
	require.Equal(t, componentRef("formOnlyRequest_form"), requireMap(t, content[fiber.MIMEApplicationForm])["schema"])
	require.Contains(t, requireMap(t, requireMap(t, modelSchemas(t, spec)["formOnlyRequest_form"])["properties"]), "name")
}

func benchApp(routes int) *fiber.App {
	app := fiber.New(fiber.Config{StructValidator: stubValidator{}})
	users := app.Group("/users", chainKeyAuth())
	for i := range routes {
		path := "/r" + strconv.Itoa(i) + "/:id"
		route := users.Get(path, listUsers)
		if i%2 == 0 {
			Doc(route).Returns(fiber.StatusOK, modelUser{}).Params("query", modelPaging{})
		}
	}
	Doc(users.Post("/create", listUsers)).Accepts(modelUser{}).Returns(fiber.StatusCreated, modelUser{})
	return app
}

func Benchmark_OpenAPI_GenerateSpec(b *testing.B) {
	app := benchApp(200)
	cfg := configDefault()
	env := specEnv{validator: stubValidator{}, equal: stringsEqual}
	routes := app.GetRoutes(false)
	b.ReportAllocs()
	var spec openAPISpec
	for b.Loop() {
		spec = generateSpec(routes, &cfg, env)
	}
	require.NotEmpty(b, spec.Paths)
}

func Benchmark_OpenAPI_SchemaOf(b *testing.B) {
	b.ReportAllocs()
	var schema map[string]any
	for b.Loop() {
		schema = SchemaOf(modelUser{})
	}
	require.Equal(b, "object", schema["type"])
}

func Benchmark_OpenAPI_summaryFromFuncName(b *testing.B) {
	b.ReportAllocs()
	var summary string
	for b.Loop() {
		summary = summaryFromFuncName("github.com/acme/api/handlers.(*Server).GetUserByID-fm")
	}
	require.Equal(b, "Get user by ID", summary)
}

func Benchmark_OpenAPI_coversRoute(b *testing.B) {
	b.ReportAllocs()
	var covered bool
	for b.Loop() {
		covered = coversRoute("/users/:id", "/users/:id/posts/:post", stringsEqual)
	}
	require.True(b, covered)
}

// Benchmark_OpenAPI_PassThrough measures a request the middleware lets through, the cost every route pays when
// it is registered with Use.
func Benchmark_OpenAPI_PassThrough(b *testing.B) {
	for name, cfg := range map[string]*Config{"prefixed": {}, "rootPath": {Path: "/", UIPath: "/swagger"}} {
		b.Run(name, func(b *testing.B) {
			app := fiber.New()
			app.Use(New(*cfg))
			app.Get("/users", listUsers)
			handler := app.Handler()
			fctx := &fasthttp.RequestCtx{}
			fctx.Request.Header.SetMethod(fiber.MethodGet)
			fctx.Request.SetRequestURI("/users")

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				handler(fctx)
			}
		})
	}
}

type TypedPage struct {
	Skip string `query:"-"`
	Page int    `query:"page"`
}

type TypedAuth struct {
	Token string `header:"X-Token"`
}

type typedEmbeddedRequest struct {
	*TypedAuth
	Name string `json:"name"`
	TypedPage
}

func Test_OpenAPI_TypedBindsEmbeddedStructs(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/e", func(_ fiber.Ctx, req *typedEmbeddedRequest) (*strictEcho, error) {
		echo := &strictEcho{Name: req.Name, Page: req.Page, Plain: req.Skip}
		if req.TypedAuth != nil {
			echo.Token = req.Token
		}
		return echo, nil
	})
	send := func(req *http.Request) *strictEcho {
		var got strictEcho
		require.NoError(t, json.Unmarshal(apptest.BodyBytes(t, apptest.Expect(t, app, req, fiber.StatusOK)), &got))
		return &got
	}

	req := rfJSONPost("/e?page=2&Skip=q", `{"name":"ann","Page":9,"Token":"forged"}`)
	req.Header.Set("X-Token", "tok")
	require.Equal(t, &strictEcho{Name: "ann", Page: 2, Token: "tok"}, send(req), "embedded parameters come from their sources only")
	require.Equal(t, &strictEcho{Name: "bob"}, send(rfJSONPost("/e", `{"name":"bob"}`)), "a nil embedded pointer is fine")
}

type typedBadInput struct {
	ID      int `uri:"id"`
	Page    int `query:"page"`
	Count   int `header:"X-Count"`
	Session int `cookie:"session"`
}

type rejectingValidator struct{}

func (rejectingValidator) Validate(any) error { return errors.New("rejected") }

func Test_OpenAPI_TypedRejectsWhatDoesNotBind(t *testing.T) {
	t.Parallel()
	ok := func(_ fiber.Ctx, _ *typedBadInput) (*Empty, error) { return &Empty{}, nil }
	app := fiber.New()
	Typed(app, fiber.MethodGet, "/b/:id", ok)
	Typed(app, fiber.MethodPost, "/body", echoStrict)
	Typed(app, fiber.MethodPost, "/scalar", func(_ fiber.Ctx, _ *string) (*Empty, error) { return &Empty{}, nil })

	header := func(name, value string) *http.Request {
		req := httptest.NewRequest(fiber.MethodGet, "/b/1", http.NoBody)
		req.Header.Set(name, value)
		return req
	}
	for name, req := range map[string]*http.Request{
		"path":   httptest.NewRequest(fiber.MethodGet, "/b/abc", http.NoBody),
		"query":  httptest.NewRequest(fiber.MethodGet, "/b/1?page=x", http.NoBody),
		"header": header("X-Count", "x"),
		"cookie": header(fiber.HeaderCookie, "session=x"),
	} {
		resp := apptest.Expect(t, app, req, fiber.StatusBadRequest)
		require.Contains(t, apptest.Body(t, resp), "Bad request", name)
	}
	apptest.Expect(t, app, httptest.NewRequest(fiber.MethodGet, "/b/1?page=2", http.NoBody), fiber.StatusNoContent)

	plain := httptest.NewRequest(fiber.MethodPost, "/body", strings.NewReader("x"))
	plain.Header.Set(fiber.HeaderContentType, "application/x-unknown")
	apptest.Expect(t, app, plain, fiber.StatusUnprocessableEntity) // a body the binder cannot read is refused

	// A non-struct request binds nothing.
	apptest.Expect(t, app, httptest.NewRequest(fiber.MethodPost, "/scalar", http.NoBody), fiber.StatusNoContent)

	strict := fiber.New(fiber.Config{StructValidator: rejectingValidator{}})
	Typed(strict, fiber.MethodGet, "/b/:id", ok)
	require.Contains(t, apptest.Body(t, apptest.Expect(t, strict, "/b/1", fiber.StatusBadRequest)), "rejected")
}

func Test_OpenAPI_TypedBadRequestKeepsFiberErrors(t *testing.T) {
	t.Parallel()
	require.Equal(t, fiber.ErrUnprocessableEntity, typedBadRequest(fiber.ErrUnprocessableEntity))
	var fiberErr *fiber.Error
	require.ErrorAs(t, typedBadRequest(errors.New("bad")), &fiberErr)
	require.Equal(t, fiber.StatusBadRequest, fiberErr.Code)
}

type TypedLeaf struct {
	X string `query:"x"`
}

type TypedMid struct{ TypedLeaf }

type TypedOther struct{ TypedLeaf }

type typedDiamond struct {
	TypedMid
	TypedOther
}

func Test_OpenAPI_TypedFieldWalkVisitsEachTypeOnce(t *testing.T) {
	t.Parallel()
	require.True(t, hasTaggedField(reflect.TypeFor[typedDiamond](), "query"))
	require.False(t, hasTaggedField(reflect.TypeFor[typedDiamond](), "header"), "a struct reached twice is searched once")
	require.False(t, hasTaggedField(reflect.TypeFor[int](), "query"))
	for _, method := range []string{fiber.MethodGet, fiber.MethodHead, fiber.MethodTrace, fiber.MethodOptions, fiber.MethodConnect} {
		require.True(t, isBodylessMethod(method), method)
	}
	require.False(t, isBodylessMethod(fiber.MethodPatch))
}

type notAProvider struct {
	Name string `json:"name"`
}

func Test_OpenAPI_CustomSchemaFallbacks(t *testing.T) {
	t.Parallel()
	reg := newSchemaRegistry(&Config{}, dialect{})
	require.Empty(t, customSchema(reflect.TypeFor[notAProvider](), nil, reg), "a type that describes nothing")
	require.Empty(t, schemaMap("text"))
	require.Equal(t, true, schemaValue(true, nil, reg))
	require.Nil(t, schemaValue(nil, nil, reg))
	require.Equal(t, "x", schemaValue("x", nil, reg))
	require.Equal(t, map[string]any{"type": "string"}, schemaValue(reflect.TypeFor[string](), nil, reg))
	require.Empty(t, typeSchemaOrAny(reflect.TypeFor[func()](), nil, reg), "a type without a schema stands for any value")

	resolved := resolveSchemaModels(map[string]any{"items": notAProvider{}}, nil, reg)
	require.Equal(t, componentRef("notAProvider"), resolved["items"])

	_, isList := listOf(42)
	require.False(t, isList)
	_, isList = listOf(nil)
	require.False(t, isList)

	plain := map[string]any{"propertyName": "kind"}
	require.Equal(t, plain, resolveDiscriminator(plain, nil, reg), "no mapping to resolve")
	unresolvable := resolveDiscriminator(map[string]any{"propertyName": "kind", "mapping": map[string]any{"a": 42}}, nil, reg)
	require.NotContains(t, unresolvable, "mapping", "a mapping that names no component is dropped")
}

type TypedHiddenParams struct {
	ID   int `uri:"id"`
	Page int `query:"page"`
}

type typedHiddenEmbedRequest struct {
	Name              string `json:"name"`
	TypedHiddenParams `json:"-"`
}

func Test_OpenAPI_TypedBindsParametersOfAJSONHiddenEmbed(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	handler := func(_ fiber.Ctx, req *typedHiddenEmbedRequest) (*strictEcho, error) {
		return &strictEcho{Name: req.Name, ID: req.ID, Page: req.Page}, nil
	}
	Typed(app, fiber.MethodGet, "/m5/:id", handler)
	Typed(app, fiber.MethodPost, "/m5/:id", handler)
	send := func(req *http.Request) *strictEcho {
		var got strictEcho
		require.NoError(t, json.Unmarshal(apptest.BodyBytes(t, apptest.Expect(t, app, req, fiber.StatusOK)), &got))
		return &got
	}

	got := send(httptest.NewRequest(fiber.MethodGet, "/m5/7?page=2", http.NoBody))
	require.Equal(t, &strictEcho{ID: 7, Page: 2}, got, "json:\"-\" hides the embed from the body, not from the binders")
	require.Equal(t, &strictEcho{Name: "ann", ID: 7}, send(rfJSONPost("/m5/7", `{"name":"ann","ID":9,"Page":3}`)))
	spec := modelSpec(t, app)
	for _, method := range []string{"get", "post"} {
		require.Contains(t, chainParams(t, modelOperation(t, spec, "/m5/{id}", method)), "query:page", method)
	}
}

type crossSourceRequest struct {
	XMLName xml.Name `json:"-" xml:"request"`
	Q       string   `query:"q"`
	Name    string   `json:"name" xml:"name"`
	Both    string   `json:"both" query:"both"`
	ID      int      `uri:"id"`
}

func Test_OpenAPI_TypedIgnoresKeysNamedAfterAnotherSourcesField(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	echo := func(_ fiber.Ctx, req *crossSourceRequest) (*strictEcho, error) {
		return &strictEcho{ID: req.ID, Name: req.Name, Plain: req.Q, Token: req.Both}, nil
	}
	Typed(app, fiber.MethodPost, "/users/:id", echo)
	Typed(app, fiber.MethodGet, "/users/:id", echo)
	send := func(req *http.Request) *strictEcho {
		var got strictEcho
		require.NoError(t, json.Unmarshal(apptest.BodyBytes(t, apptest.Expect(t, app, req, fiber.StatusOK)), &got))
		return &got
	}

	// A body key named after a path parameter's Go name, with a value that is not even an int, is ignored.
	got := send(rfJSONPost("/users/7", `{"ID":"ignored","Q":"body","name":"ann"}`))
	require.Equal(t, &strictEcho{ID: 7, Name: "ann"}, got)
	// A query key named after a path parameter's Go name is ignored too.
	got = send(httptest.NewRequest(fiber.MethodGet, "/users/7?q=x&ID=ignored&Name=query", http.NoBody))
	require.Equal(t, &strictEcho{ID: 7, Plain: "x"}, got)

	// A field both the body and the query bind keeps the body's value, and takes the query's otherwise.
	require.Equal(t, "body", send(rfJSONPost("/users/7?both=query", `{"both":"body"}`)).Token)
	require.Equal(t, "query", send(rfJSONPost("/users/7?both=query", `{}`)).Token)

	xmlReq := httptest.NewRequest(fiber.MethodPost, "/users/7", strings.NewReader(`<request><name>ann</name><ID>x</ID></request>`))
	xmlReq.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationXML)
	require.Equal(t, &strictEcho{ID: 7, Name: "ann"}, send(xmlReq), "an XML body binds its own fields only")

	// A malformed value of a real body field still fails.
	apptest.Expect(t, app, rfJSONPost("/users/7", `{"name":1}`), fiber.StatusBadRequest)
}

// sharedRequest is one struct for several routes of a resource, those with the ID in the path and those without.
type sharedRequest struct {
	Name string `json:"name"`
	ID   int    `uri:"id" json:"id" query:"id" header:"X-Id" cookie:"id"`
}

type selfDecodedSharedRequest struct {
	sharedRequest
}

func (r *selfDecodedSharedRequest) UnmarshalJSON(data []byte) error {
	return json.Unmarshal(data, &r.sharedRequest) //nolint:wrapcheck // not needed in a test
}

// goNameRequest names its path parameter by its Go name: the tag has options only.
type goNameRequest struct {
	ID *int `uri:",required" json:"id"`
}

// twiceNamedRequest names one path parameter for two fields. The binder fills the first one, so the document has the
// second one in the body only.
type twiceNamedRequest struct {
	ID   int `uri:"id" json:"id"`
	Page int `uri:"ID" json:"page"`
}

// skippedFieldRequest names a parameter for a field of a type that the binder does not know, and so fills the next one.
type skippedFieldRequest struct {
	Skipped func() `uri:"id" json:"-"`
	ID      int    `uri:"id" json:"id"`
}

type untypedRequest struct {
	ID any `uri:"id" json:"id"`
}

// defaultRequest has a default for the path that equals the text of pathFilled but for its first byte.
type defaultRequest struct {
	Name string `uri:"name,default:path" json:"name"`
}

type orgRef struct {
	ID int `uri:"org" json:"org"`
}

type pageRef struct {
	ID int `uri:"page" json:"page"`
}

// refsRequest promotes two fields of one Go name, which the binder tells apart by their tags.
type refsRequest struct {
	orgRef
	pageRef
}

// A handler that runs before a typed route checks the parameter with c.Params, so the request must hold the same value.
func Test_OpenAPI_TypedTakesAPathParameterFromThePathOnly(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	echo := func(_ fiber.Ctx, req *sharedRequest) (*strictEcho, error) {
		return &strictEcho{Name: req.Name, ID: req.ID}, nil
	}
	Typed(app, fiber.MethodPost, "/users", echo)
	Typed(app, fiber.MethodPost, "/users/:id", echo)
	Typed(app, fiber.MethodPost, "/strict/:id", echo, WithStrictBody())
	Typed(app, fiber.MethodPost, "/upper/:ID", echo)
	Typed(app, fiber.MethodPost, "/optional/:id?", echo)
	Typed(app, fiber.MethodPost, "/other/:name", echo)
	Typed(app.Group("/group/:id"), fiber.MethodPost, "/users", echo)
	mounted := fiber.New() // twice, so that one handler serves routes with other parameters
	Typed(mounted, fiber.MethodPost, "/users", echo)
	app.Use("/by-id/:id", mounted).Use("/by-name/:name", mounted)
	Typed(app, fiber.MethodPost, "/own/:id", func(_ fiber.Ctx, req *selfDecodedSharedRequest) (*strictEcho, error) {
		return &strictEcho{Name: req.Name, ID: req.ID}, nil
	})
	Typed(app, fiber.MethodPost, "/go/:id", func(_ fiber.Ctx, req *goNameRequest) (*strictEcho, error) {
		return &strictEcho{ID: *req.ID}, nil
	})
	Typed(app, fiber.MethodPost, "/twice/:id", func(_ fiber.Ctx, req *twiceNamedRequest) (*strictEcho, error) {
		return &strictEcho{Page: req.Page, ID: req.ID}, nil
	})
	Typed(app, fiber.MethodPost, "/skipped/:id", func(_ fiber.Ctx, req *skippedFieldRequest) (*strictEcho, error) {
		return &strictEcho{ID: req.ID}, nil
	})
	Typed(app, fiber.MethodPost, "/untyped/:id", func(_ fiber.Ctx, req *untypedRequest) (*strictEcho, error) {
		id, ok := req.ID.(float64)
		require.True(t, ok)
		return &strictEcho{ID: int(id)}, nil
	})
	Typed(app, fiber.MethodPost, "/default/:id", func(_ fiber.Ctx, req *defaultRequest) (*strictEcho, error) {
		return &strictEcho{Name: req.Name}, nil
	})
	Typed(app, fiber.MethodPost, "/orgs/:org/:page", func(_ fiber.Ctx, req *refsRequest) (*strictEcho, error) {
		return &strictEcho{ID: req.orgRef.ID, Page: req.pageRef.ID}, nil
	})
	// A field of a type that the binder skips, before a promoted one with the same names. Even the types print the same
	// name, openapi.ID.
	type ID int
	type idRef struct {
		ID ID `uri:"org" json:"org"`
	}
	{
		type ID func()
		type hiddenFieldRequest struct {
			ID ID `uri:"org" json:"-"`
			idRef
		}
		Typed(app, fiber.MethodPost, "/hidden/:org", func(_ fiber.Ctx, req *hiddenFieldRequest) (*strictEcho, error) {
			return &strictEcho{ID: int(req.idRef.ID)}, nil
		})
	}

	for _, tc := range []struct {
		name, target, body, header, cookie string
		want                               strictEcho
	}{
		{name: "a value in the body", target: "/users/1", body: `{"id":2,"name":"ann"}`, want: strictEcho{Name: "ann", ID: 1}},
		{name: "a zero in the path", target: "/users/0", body: `{"id":2,"name":"ann"}`, want: strictEcho{Name: "ann"}},
		{name: "a value in the query", target: "/users/0?id=2", body: `{}`},
		{name: "a value in a header", target: "/users/0", body: `{}`, header: "2"},
		{name: "a value in a cookie", target: "/users/0", body: `{}`, cookie: "id=2"},
		{name: "a strict body", target: "/strict/1", body: `{"id":2}`, want: strictEcho{ID: 1}},
		{name: "a body that decodes itself", target: "/own/1", body: `{"id":2,"name":"ann"}`, want: strictEcho{Name: "ann", ID: 1}},
		{name: "a parameter in another case", target: "/upper/1", body: `{"id":2}`, want: strictEcho{ID: 1}},
		{name: "a parameter of the group", target: "/group/1/users", body: `{"id":2}`, want: strictEcho{ID: 1}},
		{name: "a parameter of the mount", target: "/by-id/1/users", body: `{"id":2}`, want: strictEcho{ID: 1}},
		{name: "a parameter named by the field", target: "/go/0", body: `{"id":2}`},
		{name: "an optional parameter left out", target: "/optional", body: `{"id":2}`},
		{name: "a parameter of two fields", target: "/twice/0", body: `{"id":2,"page":3}`, want: strictEcho{Page: 3}},
		{name: "a parameter after a field the binder skips", target: "/skipped/1", body: `{"id":2}`, want: strictEcho{ID: 1}},
		{name: "a zero after a field the binder skips", target: "/skipped/0", body: `{"id":2}`},
		{name: "only a field the binder skips", target: "/untyped/1", body: `{"id":2}`, want: strictEcho{ID: 2}},
		{name: "a default for the path", target: "/default/1", body: `{"name":"ann"}`, want: strictEcho{Name: "ann"}},
		{name: "two fields of one Go name", target: "/orgs/1/0", body: `{"org":8,"page":9}`, want: strictEcho{ID: 1}},
		{name: "behind a field the binder skips", target: "/hidden/1", body: `{"org":8}`, want: strictEcho{ID: 1}},
		// A route without the parameter still takes the field from the other sources, the body first.
		{name: "no parameter", target: "/users?id=3", body: `{"id":2}`, want: strictEcho{ID: 2}},
		{name: "no parameter and no value in the body", target: "/users?id=3", body: `{}`, want: strictEcho{ID: 3}},
		{name: "another parameter", target: "/other/x", body: `{"id":2}`, want: strictEcho{ID: 2}},
		{name: "another parameter of the mount", target: "/by-name/x/users", body: `{"id":2}`, want: strictEcho{ID: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := rfJSONPost(tc.target, tc.body)
			apptest.WithHeaderIf("X-Id", tc.header)(req)
			apptest.WithHeaderIf(fiber.HeaderCookie, tc.cookie)(req)
			var got strictEcho
			require.NoError(t, json.Unmarshal(apptest.BodyBytes(t, apptest.Expect(t, app, req, fiber.StatusOK)), &got))
			require.Equal(t, tc.want, got)
		})
	}
}

// If the binder cannot tell which fields it fills, one of them could hold the value of the body, so the request fails.
func Test_OpenAPI_TypedPathFieldsNotFound(t *testing.T) {
	t.Parallel()
	binding := newTypedBinding(reflect.TypeFor[sharedRequest](), fiber.MethodPost)
	require.Equal(t, ParamInPath, binding.locations[0].location)
	binding.locations[0].marks = func() reflect.Type {
		return reflect.TypeFor[struct {
			ID string `uri:"other,required"`
		}]()
	}
	var err error
	app := fiber.New()
	app.Post("/users/:id", func(c fiber.Ctx) error {
		_, err = binding.bind(c, &sharedRequest{})
		return err
	})
	apptest.Expect(t, app, rfJSONPost("/users/1", `{"id":2}`), fiber.StatusInternalServerError)
	require.ErrorContains(t, err, "openapi: find the fields of the path parameters")
}

type selfEmbedded struct {
	*selfEmbedded        //nolint:unused // only its type matters: the view walk must not loop on it
	Q             string `query:"q"`
}

type hiddenAuth struct {
	Token string `header:"X-Token"`
}

type hiddenAuthRequest struct {
	*hiddenAuth
	Q string `query:"q"`
}

func Test_OpenAPI_TypedSourceViewEdgeCases(t *testing.T) {
	t.Parallel()
	query := func(field *reflect.StructField) bool { return field.Tag.Get("query") != "" }
	embedded := func(field *reflect.StructField) bool { return embedsParamStruct(field, "query") }

	require.Nil(t, newSourceView(reflect.TypeFor[typedDiamond](), embedded, query, jsonFieldName), "a name at the same depth twice hides both")
	view := newSourceView(reflect.TypeFor[selfEmbedded](), embedded, query, jsonFieldName)
	require.NotNil(t, view, "a struct that embeds itself is walked once")
	require.Equal(t, 1, view.typ.NumField())

	// A nil pointer to an unexported embedded struct cannot be allocated, so its field is left unset.
	app := fiber.New()
	Typed(app, fiber.MethodGet, "/h", func(_ fiber.Ctx, req *hiddenAuthRequest) (*strictEcho, error) {
		return &strictEcho{Plain: req.Q, Token: func() string {
			if req.hiddenAuth == nil {
				return ""
			}
			return req.Token
		}()}, nil
	})
	var got strictEcho
	req := httptest.NewRequest(fiber.MethodGet, "/h?q=x", http.NoBody)
	req.Header.Set("X-Token", "tok")
	require.NoError(t, json.Unmarshal(apptest.BodyBytes(t, apptest.Expect(t, app, req, fiber.StatusOK)), &got))
	require.Equal(t, strictEcho{Plain: "x"}, got)
}

func Test_OpenAPI_TypedDocumentsOnlyTheParametersItBinds(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodGet, "/d", func(_ fiber.Ctx, _ *typedDiamond) (*Empty, error) { return &Empty{}, nil })
	require.NotContains(t, chainParams(t, modelOperation(t, modelSpec(t, app), "/d", "get")), "query:x",
		"two embeds promote X at one depth, so the binder drops it")
}

// cyclicProvider returns a schema map that holds itself.
type cyclicProvider struct{}

func (cyclicProvider) OpenAPISchema() map[string]any {
	schema := map[string]any{"type": "array"}
	schema["items"] = schema
	return schema
}

type cyclicHolder struct {
	Value cyclicProvider `json:"value"`
}

func Test_OpenAPI_CyclicSchemaMapFailsTheDocument(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Doc(app.Post("/c", listUsers)).Accepts(cyclicHolder{}).Returns(fiber.StatusOK, cyclicHolder{})
	_, err := Generate(app)
	require.ErrorIs(t, err, errCyclicSchema)
	require.ErrorContains(t, err, "openapi.cyclicProvider")
	require.False(t, containsCycle([]any{map[string]any{"a": []any{1}}, []any{}}))
}

func Test_containsCycle(t *testing.T) {
	t.Parallel()
	prefix := []any{"a", nil}
	prefix[1] = prefix[:1] // the same array, but a shorter slice: ["a",["a"]]
	require.False(t, containsCycle(prefix))

	self := []any{"a", nil}
	self[1] = self
	require.True(t, containsCycle(self))
	shortSelf := make([]any, 2)
	shortSelf[0] = shortSelf[:1]
	require.True(t, containsCycle(shortSelf))
	throughArray := map[string]any{}
	throughArray["allOf"] = [1]any{throughArray}
	require.True(t, containsCycle(throughArray), "an array holds what it refers to too")
	require.False(t, containsCycle(map[string]any{"enum": [2]any{"a", map[string]any{"b": [1]int{1}}}}))
	var selfPointer any
	selfPointer = &selfPointer
	apptest.Bounded(t, boundedTimeout, "a pointer to itself", func() { require.True(t, containsCycle(map[string]any{"x-value": selfPointer})) })
	finite := 1
	require.False(t, containsCycle(map[string]any{"x-value": &finite}), "a pointer chain that ends is walked")

	// Each level points twice to the one below, through an array: a walk that forgets pointees takes 2^depth steps.
	type pair [2]any
	level := pair{"leaf", "leaf"}
	for range 40 {
		child := level
		level = pair{&child, &child}
	}
	apptest.Bounded(t, boundedTimeout, "arrays that share their pointees", func() { require.False(t, containsCycle(map[string]any{"x-dag": level})) })

	// Each level holds the one below twice: a walk that forgets finished containers takes 2^depth steps.
	shared := []any{"leaf"}
	for range 40 {
		shared = []any{shared, shared}
	}
	apptest.Bounded(t, boundedTimeout, "a value that shares its containers", func() { require.False(t, containsCycle(shared)) })
}

type diamondLeaf struct {
	X int `json:"x" query:"x"`
}

// diamondChain builds a struct type of n nested diamonds: each level embeds two structs that both embed the
// previous level.
func diamondChain(n int) reflect.Type {
	prev := reflect.TypeFor[diamondLeaf]()
	for i := range n {
		left := reflect.StructOf([]reflect.StructField{{Name: fmt.Sprintf("L%d", i), Type: prev, Anonymous: true}})
		right := reflect.StructOf([]reflect.StructField{{Name: fmt.Sprintf("R%d", i), Type: prev, Anonymous: true}})
		prev = reflect.StructOf([]reflect.StructField{
			{Name: fmt.Sprintf("A%d", i), Type: left, Anonymous: true},
			{Name: fmt.Sprintf("B%d", i), Type: right, Anonymous: true},
			{Name: fmt.Sprintf("Own%d", i), Type: reflect.TypeFor[int](), Tag: reflect.StructTag(fmt.Sprintf(`json:"own%d" query:"own%d"`, i, i))},
		})
	}
	return prev
}

func Test_OpenAPI_DiamondEmbedsStayLinear(t *testing.T) {
	t.Parallel()
	// reflect.StructOf names a type by its whole definition, so the chain stays short; the expansion is linear in it.
	t30 := diamondChain(8)
	schema := typeSchema(t30, nil, nil)
	props := requireMap(t, schema["properties"])
	require.Contains(t, props, "own7")
	require.NotContains(t, props, "x", "reached through two embeds at one depth, so ambiguous")
	view := newLocationView(t30, ParamInQuery)
	require.NotNil(t, view)
	names := make([]string, view.typ.NumField())
	for i := range names {
		names[i] = view.typ.Field(i).Name
	}
	require.Contains(t, names, "Own7")
	require.NotContains(t, names, "X")
}

type nanRule struct {
	Note  string  `json:"note,omitempty" validate:"required_if=Price NaN"`
	Price float64 `json:"price"`
}

func Test_OpenAPI_ConditionalRuleWithANonFiniteNumberIsLeftOut(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Doc(app.Post("/n", listUsers)).Accepts(nanRule{})
	data, err := Generate(app)
	require.NoError(t, err)
	require.NotContains(t, string(data), "NaN")
}

type timeInner struct {
	Note string `json:"note"`
	Page int    `query:"page"`
}

type timeHolder struct {
	When time.Time `json:"when"`
}

func Test_OpenAPI_ConfiguredTimeSchemaCountsForRequestComponents(t *testing.T) {
	t.Parallel()
	cfg := Config{TypeSchemas: map[reflect.Type]any{reflect.TypeFor[time.Time](): OneOf(timeInner{})}}
	schemas := modelSchemas(t, rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/t", listUsers)).Returns(fiber.StatusOK, timeHolder{}).Accepts(timeHolder{})
	}, cfg))
	require.Contains(t, schemas, "timeHolder")
	require.Contains(t, schemas, "timeHolder_request", "its time.Time schema names a model with a query-only field")
	require.NotContains(t, requireMap(t, requireMap(t, schemas["timeInner_request"])["properties"]), "Page")
	require.Contains(t, requireMap(t, requireMap(t, schemas["timeInner"])["properties"]), "Page")
}
