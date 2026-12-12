package openapi

// Tests for schemavalidation.go: requests validated against the schemas their route documents.

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/sse"

	"github.com/stretchr/testify/require"
)

type svAddress struct {
	Street string `json:"street" validate:"required,min=3"`
	Zip    string `json:"zip,omitempty" validate:"omitempty,len=5"`
}

type svItem struct {
	SKU string `json:"sku" validate:"required"`
	Qty int    `json:"qty" validate:"gte=1,lte=10"`
}

type svOrder struct {
	Note     *string   `json:"note"`
	Token    string    `header:"X-Token" validate:"omitempty,uuid"`
	Email    string    `json:"email" validate:"required,email"`
	Kind     string    `json:"kind" validate:"oneof=a b"`
	ServerID string    `json:"server_id" openapi:"readOnly"`
	Address  svAddress `json:"address"`
	Tags     []string  `query:"tags"`
	Items    []svItem  `json:"items" validate:"min=1,dive"`
	ID       int       `uri:"id" validate:"gte=1"`
	Page     int       `query:"page,required" validate:"lte=100"`
	Debug    bool      `query:"debug"`
}

const svValidBody = `{"email":"a@b.co","kind":"a","note":null,"address":{"street":"Main"},"items":[{"sku":"x","qty":2}]}`

// svApp registers PUT /orders/:id with schema validation, and the same route with a strict body.
func svApp() *fiber.App {
	app := fiber.New(fiber.Config{ErrorHandler: ProblemErrorHandler})
	echo := func(_ fiber.Ctx, req *svOrder) (*userResponse, error) { return &userResponse{Echo: req.Email}, nil }
	Typed(app, fiber.MethodPut, "/orders/:id", echo, WithSchemaValidation())
	Typed(app, fiber.MethodPut, "/strict/:id", echo, WithSchemaValidation(), WithStrictBody())
	return app
}

func svPut(target, body string, opts ...func(*http.Request)) *http.Request {
	req := strictPost(target, fiber.MIMEApplicationJSON, body)
	req.Method = fiber.MethodPut
	for _, opt := range opts {
		opt(req)
	}
	return req
}

// svErrors sends req and returns the errors of the 400 it is answered with.
func svErrors(t *testing.T, app *fiber.App, req *http.Request) []FieldError {
	t.Helper()
	var problem struct {
		Errors []FieldError `json:"errors"`
	}
	require.NoError(t, json.Unmarshal([]byte(apptest.Body(t, apptest.Expect(t, app, req, fiber.StatusBadRequest))), &problem))
	return problem.Errors
}

func Test_OpenAPI_SchemaValidationAcceptsAValidRequest(t *testing.T) {
	t.Parallel()
	app := svApp()
	apptest.ExpectBody(t, app, svPut("/orders/3?page=2&tags=a,b&debug=1&PAGE=2", svValidBody), fiber.StatusOK, `{"echo":"a@b.co"}`)
	apptest.ExpectBody(t, app, svPut("/orders/3?page=2&tags[]=a", svValidBody, func(r *http.Request) {
		r.Header.Set("X-Token", "0b7f7fd8-6b1c-4f8e-9c55-2a6a39e8a1c0")
	}), fiber.StatusOK, `{"echo":"a@b.co"}`)
}

func Test_OpenAPI_SchemaValidationListsEachFailure(t *testing.T) {
	t.Parallel()
	app := svApp()
	for _, tc := range []struct {
		req  *http.Request
		name string
		want []FieldError
	}{
		{name: "parameters", req: svPut("/orders/0?page=abc&debug=yes", svValidBody, func(r *http.Request) { r.Header.Set("X-Token", "nope") }), want: []FieldError{
			{Field: "id", In: "path", Rule: "minimum", Param: "1", Detail: "must be at least 1"},
			{Field: "page", In: "query", Rule: "type", Param: "integer", Detail: "must be an integer"},
			{Field: "debug", In: "query", Rule: "type", Param: "boolean", Detail: "must be a boolean"},
			{Field: "X-Token", In: "header", Rule: "format", Param: "uuid", Detail: "must be a valid uuid"},
		}},
		{name: "missing and empty parameters", req: svPut("/orders/1?page=", svValidBody), want: []FieldError{
			{Field: "page", In: "query", Rule: "type", Param: "integer", Detail: "must be an integer"},
		}},
		{name: "required parameter", req: svPut("/orders/1", svValidBody), want: []FieldError{
			{Field: "page", In: "query", Rule: "required", Detail: "is required"},
		}},
		{name: "bounds", req: svPut("/orders/1?page=101", svValidBody), want: []FieldError{
			{Field: "page", In: "query", Rule: "maximum", Param: "100", Detail: "must be at most 100"},
		}},
		{name: "body", req: svPut("/orders/1?page=1", `{"email":"nope","kind":"c","note":3,"server_id":"s","address":{"street":"ab","zip":"1"},"items":[{"qty":11},{"sku":"y","qty":1.5}]}`), want: []FieldError{
			{Field: "address.street", In: "body", Rule: "minLength", Param: "3", Detail: "must have at least 3 characters"},
			{Field: "email", In: "body", Rule: "format", Param: "email", Detail: "must be a valid email"},
			{Field: "items[0].sku", In: "body", Rule: "required", Detail: "is required"},
			{Field: "items[0].qty", In: "body", Rule: "maximum", Param: "10", Detail: "must be at most 10"},
			{Field: "items[1].qty", In: "body", Rule: "type", Param: "integer", Detail: "must be an integer"},
			{Field: "kind", In: "body", Rule: "enum", Param: "a,b", Detail: "must be one of: a, b"},
			{Field: "note", In: "body", Rule: "type", Param: "string", Detail: "must be a string"},
			{Field: "server_id", In: "body", Rule: "readOnly", Detail: "is read-only and must not be sent"},
		}},
		{name: "keys match exactly", req: svPut("/orders/1?page=1", `{"EMAIL":"a@b.co","kind":"a","note":null,"address":{"street":"Main"},"items":[{"sku":"x","qty":2}]}`), want: []FieldError{
			{Field: "email", In: "body", Rule: "required", Detail: "is required"},
		}},
		{name: "empty body", req: svPut("/orders/1?page=1", ""), want: []FieldError{
			{In: "body", Rule: "required", Detail: "a body is required"},
		}},
		{name: "strict body", req: svPut("/strict/1?page=1", `{"email":"a@b.co","kind":"a","note":null,"address":{"street":"Main","zip2":"x"},"items":[{"sku":"x","qty":2}]}`), want: []FieldError{
			{Field: "address.zip2", In: "body", Rule: "unknown", Detail: "is not a known field"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, svErrors(t, app, tc.req))
		})
	}
}

func Test_OpenAPI_SchemaValidationAnswersOtherBodies(t *testing.T) {
	t.Parallel()
	app := svApp()
	form := strictPost("/orders/1?page=1", fiber.MIMEApplicationForm, "email=a")
	form.Method = fiber.MethodPut
	apptest.Expect(t, app, form, fiber.StatusUnsupportedMediaType)
	apptest.Expect(t, app, svPut("/orders/1?page=1", `{"email":`), fiber.StatusBadRequest)

	var captured error
	plain := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
		captured = err
		return fiber.DefaultErrorHandler(c, err)
	}})
	Typed(plain, fiber.MethodGet, "/", func(_ fiber.Ctx, _ *svOrder) (*Empty, error) { return &Empty{}, nil }, WithSchemaValidation())
	apptest.ExpectBody(t, plain, "/", fiber.StatusBadRequest, "Bad request: the request does not match its schema")
	ve, ok := captured.(*ValidationError) //nolint:errorlint // the route returns it unwrapped
	require.True(t, ok)
	require.Equal(t, []FieldError{{Field: "page", In: "query", Rule: "required", Detail: "is required"}}, ve.Fields, "a GET has no body to check")
}

func Test_OpenAPI_SchemaValidationCapsTheErrors(t *testing.T) {
	t.Parallel()
	items := make([]string, 100)
	for i := range items {
		items[i] = `{"qty":0}`
	}
	body := `{"email":"a@b.co","kind":"a","note":null,"address":{"street":"Main"},"items":[` + strings.Join(items, ",") + `]}`
	require.Len(t, svErrors(t, svApp(), svPut("/orders/1?page=1", body)), maxSchemaErrors)
}

type svConditional struct {
	A string `json:"a,omitempty"`
	B string `json:"b,omitempty" validate:"required_with=A"`
}

func Test_OpenAPI_SchemaValidationEnforcesConditionalRules(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{ErrorHandler: ProblemErrorHandler})
	Typed(app, fiber.MethodPost, "/", func(_ fiber.Ctx, _ *svConditional) (*Empty, error) { return &Empty{}, nil }, WithSchemaValidation())
	apptest.Expect(t, app, rfJSONPost("/", `{}`), fiber.StatusNoContent)
	apptest.Expect(t, app, rfJSONPost("/", `{"a":"x","b":"y"}`), fiber.StatusNoContent)
	require.Equal(t, []FieldError{{Field: "b", In: "body", Rule: "required", Detail: "is required"}}, svErrors(t, app, rfJSONPost("/", `{"a":"x"}`)))
}

func Test_OpenAPI_SchemaValidationDocumentsItsAnswers(t *testing.T) {
	t.Parallel()
	app := svApp()
	Typed(app, fiber.MethodGet, "/search", func(_ fiber.Ctx, _ *searchRequest) (*Empty, error) { return &Empty{}, nil }, WithSchemaValidation())
	spec := modelSpec(t, app, Config{DefaultConsumes: fiber.MIMEApplicationXML})
	put := modelOperation(t, spec, "/orders/{id}", "put")
	require.Contains(t, chainResponses(t, put), "400", "without a StructValidator")
	require.Contains(t, chainResponses(t, put), "415")
	require.Equal(t, []string{fiber.MIMEApplicationJSON}, rfKeys(requireMap(t, requireMap(t, put["requestBody"])["content"])))
	search := chainResponses(t, modelOperation(t, spec, "/search", "get"))
	require.Contains(t, search, "400")
	require.NotContains(t, search, "415")
}

// Test_OpenAPI_SchemaValidationMatchesTheDocument checks that a route validates against exactly what a 3.1 document
// publishes for it: the body schema, the components it references and the parameter schemas.
func Test_OpenAPI_SchemaValidationMatchesTheDocument(t *testing.T) {
	t.Parallel()
	for _, strict := range []bool{false, true} {
		app := fiber.New()
		var options []TypedOption
		if strict {
			options = append(options, WithStrictBody())
		}
		Typed(app, fiber.MethodPut, "/orders/:id", func(_ fiber.Ctx, _ *svOrder) (*Empty, error) { return &Empty{}, nil }, options...)
		spec := modelSpec(t, app, Config{OpenAPIVersion: validationVersion})
		rs := newRequestSchema(reflect.TypeFor[svOrder](), fiber.MethodPut, "/orders/:id", strict, tagJSON)

		op := modelOperation(t, spec, "/orders/{id}", "put")
		require.Equal(t, normalizeJSON(t, contentSchema(t, requireMap(t, op["requestBody"]))), normalizeJSON(t, rs.body), "strict=%v", strict)
		components := modelSchemas(t, spec)
		for name, schema := range rs.checker.components {
			require.Equal(t, normalizeJSON(t, components[name]), normalizeJSON(t, schema), "strict=%v: component %s", strict, name)
		}
		params := chainParams(t, op)
		require.Len(t, rs.params, len(params))
		for i := range rs.params {
			key := string(rs.params[i].In) + ":" + rs.params[i].Name
			require.Equal(t, normalizeJSON(t, params[key]["schema"]), normalizeJSON(t, rs.params[i].Schema), key)
			require.Equal(t, params[key]["required"], rs.params[i].Required, key)
		}
	}
}

// normalizeJSON round-trips a value through JSON, so a schema built in Go compares with one read from a document.
func normalizeJSON(t *testing.T, v any) any {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	var out any
	require.NoError(t, json.Unmarshal(data, &out))
	return out
}

type svBadPattern struct {
	Code string `json:"code" openapi:"pattern:(?<=x)y"`
}

func Test_OpenAPI_SchemaValidationRejectsWhatItCannotCheck(t *testing.T) {
	t.Parallel()
	require.PanicsWithValue(t, "openapi: WithSchemaValidation validates a JSON body, and POST /f binds its body from a form or XML",
		func() {
			Typed(fiber.New(), fiber.MethodPost, "/f", func(_ fiber.Ctx, _ *validatedForm) (*Empty, error) { return &Empty{}, nil }, WithSchemaValidation())
		})
	require.Panics(t, func() {
		Typed(fiber.New(), fiber.MethodPost, "/p", func(_ fiber.Ctx, _ *svBadPattern) (*Empty, error) { return &Empty{}, nil }, WithSchemaValidation())
	})
	require.NotPanics(t, func() {
		Typed(fiber.New(), fiber.MethodGet, "/s", func(_ fiber.Ctx, _ *string) (*Empty, error) { return &Empty{}, nil }, WithSchemaValidation())
	})
}

func Test_OpenAPI_SchemaValidationOfAnEventStream(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	TypedSSE(app, "/events/:id", map[string]any{"status": orderStatus{}}, func(_ fiber.Ctx, _ *svOrder, send *SSESender) error {
		return send.Send(orderStatus{State: "ok"})
	}, WithSchemaValidation(), WithSSEConfig(sse.Config{DisableHeartbeat: true}))
	apptest.Expect(t, app, "/events/1", fiber.StatusBadRequest)
	apptest.ExpectBody(t, app, "/events/1?page=1", fiber.StatusOK, ":\n\nevent: status\ndata: {\"state\":\"ok\"}\n\n")
	require.Contains(t, chainResponses(t, modelOperation(t, modelSpec(t, app), "/events/{id}", "get")), "400")
}

// checkValue checks a JSON document against a schema with components, returning the rules that failed.
func checkValue(t *testing.T, schema map[string]any, document string, components ...map[string]map[string]any) []string {
	t.Helper()
	rules, err := checkRules(schema, document, components...)
	require.NoError(t, err)
	return rules
}

// checkRules is checkValue without assertions, for a check run off the test goroutine: it returns the rules the
// document breaks, or the error decoding it.
func checkRules(schema map[string]any, document string, components ...map[string]map[string]any) ([]string, error) {
	var all map[string]map[string]any
	if len(components) > 0 {
		all = components[0]
	}
	checker := newSchemaChecker("test", all, schema)
	decoder := json.NewDecoder(strings.NewReader(document))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, fmt.Errorf("decode %q: %w", document, err)
	}
	state := checkState{limit: maxSchemaErrors}
	checker.check(schema, value, "", &state, 0)
	rules := make([]string, len(state.errs))
	for i, e := range state.errs {
		rules[i] = e.Rule
	}
	return rules, nil
}

func Test_OpenAPI_SchemaCheckKeywords(t *testing.T) {
	t.Parallel()
	str := map[string]any{"type": "string"}
	integer := map[string]any{"type": "integer"}
	for _, tc := range []struct {
		schema   map[string]any
		document string
		want     []string
	}{
		{schema: map[string]any{"type": "number", "multipleOf": 0.5}, document: `1.5`},
		{schema: map[string]any{"type": "number", "multipleOf": 0.5}, document: `1.2`, want: []string{"multipleOf"}},
		{schema: map[string]any{"type": "number", "exclusiveMinimum": 0, "exclusiveMaximum": 1}, document: `0`, want: []string{"exclusiveMinimum"}},
		{schema: map[string]any{"type": "number", "exclusiveMinimum": 0, "exclusiveMaximum": 1}, document: `1`, want: []string{"exclusiveMaximum"}},
		{schema: map[string]any{"type": "integer", "exclusiveMinimum": true, "minimum": 0}, document: `0`},
		{schema: map[string]any{"type": "integer", "format": "int32"}, document: `4294967296`, want: []string{"format"}},
		{schema: map[string]any{"type": "integer", "enum": []any{int64(1), 2.0}}, document: `2`},
		{schema: map[string]any{"type": "string", "nullable": true}, document: `null`},
		{schema: map[string]any{"type": []any{"string", "null"}}, document: `null`},
		{schema: map[string]any{"type": "string"}, document: `null`, want: []string{"type"}},
		{schema: map[string]any{"const": "x"}, document: `"y"`, want: []string{"const"}},
		{schema: map[string]any{"type": "array", "items": integer, "minItems": 2, "uniqueItems": true}, document: `[1,1]`, want: []string{"uniqueItems"}},
		{schema: map[string]any{"type": "array", "maxItems": 1}, document: `[1,2]`, want: []string{"maxItems"}},
		{schema: map[string]any{"enum": []any{[]any{1, 2}, map[string]any{"a": 1}}}, document: `{"a":1}`},
		{schema: map[string]any{"enum": []any{[]any{1, 2}}}, document: `[1,3]`, want: []string{"enum"}},
		{schema: map[string]any{"type": "object", "additionalProperties": integer, "minProperties": 1, "maxProperties": 1}, document: `{"a":"x","b":1}`, want: []string{"type", "maxProperties"}},
		{schema: map[string]any{"type": "object", "minProperties": 1}, document: `{}`, want: []string{"minProperties"}},
		{schema: map[string]any{"oneOf": []any{str, integer}}, document: `1`},
		{schema: map[string]any{"oneOf": []any{str, map[string]any{}}}, document: `"x"`, want: []string{"oneOf"}},
		{schema: map[string]any{"anyOf": []any{str, integer}}, document: `true`, want: []string{"anyOf"}},
		{schema: map[string]any{"not": str}, document: `"x"`, want: []string{"not"}},
		{schema: map[string]any{"if": map[string]any{"required": []any{"a"}}, "then": map[string]any{"required": []any{"b"}}, "else": map[string]any{"required": []any{"c"}}}, document: `{}`, want: []string{"required"}},
		{schema: map[string]any{"type": "string", "maxLength": 2, "pattern": "^a"}, document: `"bcd"`, want: []string{"maxLength", "pattern"}},
		{schema: map[string]any{"$ref": "#/components/schemas/Missing"}, document: `1`},
		{schema: map[string]any{"type": "string", "format": "unknown-format"}, document: `"x"`},
	} {
		got := checkValue(t, tc.schema, tc.document)
		if tc.want == nil {
			tc.want = []string{}
		}
		require.Equal(t, tc.want, got, "%v against %s", tc.schema, tc.document)
	}
	loop := map[string]map[string]any{"A": {"$ref": "#/components/schemas/A"}}
	require.Equal(t, []string{"depth"}, checkValue(t, map[string]any{"$ref": "#/components/schemas/A"}, `1`, loop), "a reference loop ends, unaccepted")
}

func Test_OpenAPI_SchemaCheckFormats(t *testing.T) {
	t.Parallel()
	for format, cases := range map[string][2]string{
		"date-time":     {"2026-12-11T10:00:00Z", "2026-12-11"},
		"date":          {"2026-12-11", "11/12/2026"},
		"time":          {"10:00:00", "10h"},
		"email":         {"a@b.co", "Ann <a@b.co>"},
		"uuid":          {"0b7f7fd8-6b1c-4f8e-9c55-2a6a39e8a1c0", "0b7f7fd8"},
		"uri":           {"https://x.io/a", "/a"},
		"uri-reference": {"/a", "%zz"},
		"ipv4":          {"10.0.0.1", "::1"},
		"ipv6":          {"::1", "10.0.0.1"},
		"hostname":      {"api.example.com", "-bad-.com"},
		"byte":          {"aGk=", "!!"},
	} {
		require.Empty(t, checkValue(t, map[string]any{"type": "string", "format": format}, fmt.Sprintf("%q", cases[0])), format)
		require.Equal(t, []string{"format"}, checkValue(t, map[string]any{"type": "string", "format": format}, fmt.Sprintf("%q", cases[1])), format)
	}
}

func Test_OpenAPI_ScalarParam(t *testing.T) {
	t.Parallel()
	require.Equal(t, json.Number("-3"), scalarParam("-3", "integer"))
	require.Equal(t, "1.5", scalarParam("1.5", "integer"))
	require.Equal(t, json.Number("1.5"), scalarParam("1.5", "number"))
	require.Equal(t, "NaN", scalarParam("NaN", "number"))
	require.Equal(t, true, scalarParam("T", "boolean"))
	require.Equal(t, "x", scalarParam("x", ""))
	require.Empty(t, primaryType(map[string]any{"type": []any{"null"}}))
}

type svLists struct {
	Tags []string `query:"tags" validate:"dive,min=2"`
	IDs  []int    `query:"ids"`
}

func Test_OpenAPI_SchemaValidationSplitsListsAsTheBinder(t *testing.T) {
	t.Parallel()
	for _, split := range []bool{false, true} {
		app := fiber.New(fiber.Config{EnableSplittingOnParsers: split, ErrorHandler: ProblemErrorHandler})
		Typed(app, fiber.MethodGet, "/", func(_ fiber.Ctx, _ *svLists) (*Empty, error) { return &Empty{}, nil }, WithSchemaValidation())
		// Integers are split at commas whatever the setting, strings only when splitting is on.
		require.Equal(t, []FieldError{{Field: "ids[1]", In: "query", Rule: "type", Param: "integer", Detail: "must be an integer"}},
			svErrors(t, app, apptest.Req(fiber.MethodGet, "/?ids=1,x")), "split=%v", split)
		if split {
			require.Equal(t, []FieldError{{Field: "tags[0]", In: "query", Rule: "minLength", Param: "2", Detail: "must have at least 2 characters"}},
				svErrors(t, app, apptest.Req(fiber.MethodGet, "/?tags=a,bb")))
		} else {
			apptest.Expect(t, app, "/?tags=a,bb", fiber.StatusNoContent) // one value, "a,bb", as the binder binds it
		}
		apptest.Expect(t, app, "/?tags[0]=a", fiber.StatusNoContent) // a key the binder does not bind either
	}
}

type svNode struct {
	Child *svNode `json:"child,omitempty"`
	Name  string  `json:"name"`
}

func Test_OpenAPI_SchemaValidationRejectsWhatIsNestedTooDeeply(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{ErrorHandler: ProblemErrorHandler})
	Typed(app, fiber.MethodPost, "/", func(_ fiber.Ctx, _ *svNode) (*Empty, error) { return &Empty{}, nil }, WithSchemaValidation())
	nested := func(levels int) string {
		return strings.Repeat(`{"name":"n","child":`, levels) + `{"name":"leaf"}` + strings.Repeat("}", levels)
	}
	apptest.Expect(t, app, rfJSONPost("/", nested(5)), fiber.StatusNoContent)
	// The cap is reached inside the anyOf that makes the pointer field nullable, so it fails that schema.
	errs := svErrors(t, app, rfJSONPost("/", nested(40)))
	require.Equal(t, []FieldError{{Field: "child", In: "body", Rule: "anyOf", Detail: "must match at least one of the allowed schemas"}}, errs)
}

func Test_OpenAPI_SchemaCheckNullMeetsValueConstraints(t *testing.T) {
	t.Parallel()
	require.Equal(t, []string{"not"}, checkValue(t, map[string]any{"not": map[string]any{"type": "null"}}, `null`))
	require.Equal(t, []string{"enum"}, checkValue(t, map[string]any{"enum": []any{"a"}}, `null`))
	require.Equal(t, []string{"const"}, checkValue(t, map[string]any{"const": "x"}, `null`))
	require.Empty(t, checkValue(t, map[string]any{"type": []any{"string", "null"}, "enum": []any{"a", nil}}, `null`))
	require.Equal(t, []string{"type"}, checkValue(t, map[string]any{"type": []string{"string", "null"}}, `1`), "a []string type union")
	require.Empty(t, checkValue(t, map[string]any{"type": []string{"string", "null"}}, `null`))
}

type svNullable struct {
	Kind  *string  `json:"kind" validate:"omitempty,oneof=a b"`
	Step  *float64 `json:"step,omitempty" openapi:"multipleOf:0.1"`
	Price float64  `json:"price" validate:"min=0.1"`
}

func Test_OpenAPI_SchemaValidationOfNullablesAndDecimals(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{ErrorHandler: ProblemErrorHandler})
	Typed(app, fiber.MethodPost, "/", func(_ fiber.Ctx, _ *svNullable) (*Empty, error) { return &Empty{}, nil }, WithSchemaValidation())
	apptest.Expect(t, app, rfJSONPost("/", `{"kind":null,"price":0.1,"step":0.3}`), fiber.StatusNoContent) // the documented boundary passes
	apptest.Expect(t, app, rfJSONPost("/", `{"kind":"a","price":1}`), fiber.StatusNoContent)
	require.Equal(t, []FieldError{
		{Field: "kind", In: "body", Rule: "enum", Param: "a,b,null", Detail: "must be one of: a, b, null"},
		{Field: "price", In: "body", Rule: "minimum", Param: "1/10", Detail: "must be at least 1/10"},
	}, svErrors(t, app, rfJSONPost("/", `{"kind":"c","price":0.09}`)))
}

func Test_OpenAPI_SchemaCheckUniqueItems(t *testing.T) {
	t.Parallel()
	unique := map[string]any{"type": "array", "uniqueItems": true}
	require.Empty(t, checkValue(t, unique, `["1",1]`), "a string is not a number")
	require.Empty(t, checkValue(t, unique, `[1,"1"]`))
	require.Equal(t, []string{"uniqueItems"}, checkValue(t, unique, `[1,1.0]`))
	require.Equal(t, []string{"uniqueItems"}, checkValue(t, unique, `[{"a":1,"b":[true,null]},{"b":[true,null],"a":1}]`))
	items := make([]string, 20000)
	for i := range items {
		items[i] = fmt.Sprintf("%q", fmt.Sprint("item", i))
	}
	require.Empty(t, checkValue(t, unique, "["+strings.Join(items, ",")+"]"), "linear in the items")
	require.False(t, jsonEqual("1", json.Number("1")))
}

func Test_OpenAPI_SchemaCheckBooleanSubschemasAndTypedEnums(t *testing.T) {
	t.Parallel()
	require.Equal(t, []string{"not"}, checkValue(t, map[string]any{"not": true}, `1`), "not: true excludes every value")
	require.Empty(t, checkValue(t, map[string]any{"not": false}, `1`))
	require.Empty(t, checkValue(t, map[string]any{"anyOf": []any{true}}, `1`), "anyOf: [true] matches every value")
	require.Equal(t, []string{"anyOf"}, checkValue(t, map[string]any{"anyOf": []any{false}}, `1`))
	require.Equal(t, []string{"oneOf"}, checkValue(t, map[string]any{"oneOf": []any{true, true}}, `1`))
	require.Empty(t, checkValue(t, map[string]any{"oneOf": []any{true, false}}, `1`))
	require.Equal(t, []string{"false"}, checkValue(t, map[string]any{"allOf": []any{false}}, `1`))
	require.Equal(t, []string{"false"}, checkValue(t, map[string]any{"if": true, "then": false}, `1`))
	require.Empty(t, checkValue(t, map[string]any{"if": false, "then": false}, `1`))
	require.Equal(t, []string{"false"}, checkValue(t, map[string]any{"type": "array", "items": false}, `[1]`))
	require.Equal(t, []string{"false"}, checkValue(t, map[string]any{"type": "object", "properties": map[string]any{"a": false}}, `{"a":1}`))

	typed := map[string]any{"type": "string", "enum": []string{"ok"}}
	require.Empty(t, checkValue(t, typed, `"ok"`))
	require.Equal(t, []string{"enum"}, checkValue(t, typed, `"other"`), "an enum written as []string is enforced")
	nested := map[string]any{"enum": [][]string{{"a"}}}
	require.Empty(t, checkValue(t, nested, `["a"]`), "a typed entry compares as the JSON it publishes")
	require.Equal(t, []string{"enum"}, checkValue(t, nested, `["b"]`))
	require.Empty(t, checkValue(t, map[string]any{"enum": []svColor{"red"}}, `"red"`), "a named string type compares as its string")
	require.Equal(t, []string{"enum"}, checkValue(t, map[string]any{"enum": []svColor{"red"}}, `"blue"`))
	require.Empty(t, checkValue(t, map[string]any{"const": svColor("red")}, `"red"`))
	require.Empty(t, checkValue(t, map[string]any{"const": svFlag(true)}, `true`))
	require.Empty(t, checkValue(t, map[string]any{"const": map[string]int{"a": 1}}, `{"a":1}`))
	require.Equal(t, []string{"const"}, checkValue(t, map[string]any{"const": map[string]int{"a": 1}}, `{"a":2}`))
	require.Empty(t, checkValue(t, map[string]any{"const": [2]int{1, 2}}, `[1,2]`))
	require.Equal(t, []string{"const"}, checkValue(t, map[string]any{"const": json.Number("1")}, `"1"`), "a json.Number is a number, not a string")
	require.Empty(t, checkValue(t, map[string]any{"const": json.Number("1")}, `1`))
	// Literals compare as they encode: a []byte is base64 text, and a type's own MarshalJSON decides its form.
	bytesEnum := map[string]any{"enum": []any{[]byte("a")}}
	require.Empty(t, checkValue(t, bytesEnum, `"YQ=="`))
	require.Equal(t, []string{"enum"}, checkValue(t, bytesEnum, `[97]`))
	require.Empty(t, checkValue(t, map[string]any{"const": svLevel(2)}, `"high"`))
	require.Equal(t, []string{"const"}, checkValue(t, map[string]any{"const": svLevel(2)}, `2`))
	require.Empty(t, checkValue(t, map[string]any{"enum": []any{[]svColor{"red"}}}, `["red"]`), "a typed value inside a plain list")

	require.NotPanics(t, func() {
		newSchemaChecker("test", nil, map[string]any{"type": "object", "example": map[string]any{"pattern": "["}, "default": map[string]any{"pattern": "("}})
	}, "a pattern key inside an example or a default is data, not a schema")
	require.Panics(t, func() {
		newSchemaChecker("test", nil, map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"pattern": "["}}})
	})
	require.Panics(t, func() {
		newSchemaChecker("test", nil, map[string]any{"allOf": []any{map[string]any{"items": map[string]any{"pattern": "["}}}})
	})
}

func Test_jsonDecimal(t *testing.T) {
	t.Parallel()
	parse := func(text string) jsonDecimal {
		t.Helper()
		d, ok := parseDecimal(text)
		require.True(t, ok, text)
		return d
	}
	for _, equal := range [][2]string{{"1", "1.0"}, {"10e-1", "1"}, {"100", "1e2"}, {"0", "-0.0"}, {"-2.50", "-25E-1"}, {"1e+2", "100"}} {
		require.Zero(t, parse(equal[0]).cmp(parse(equal[1])), equal)
		require.Equal(t, string(parse(equal[0]).appendKey(nil)), string(parse(equal[1]).appendKey(nil)), equal)
	}
	for _, ordered := range [][2]string{{"1", "2"}, {"0.12", "0.123"}, {"-3", "-2"}, {"-1", "0"}, {"9", "10"}, {"1e1000000", "1e1000001"}, {"-1e5", "1e-5"}} {
		require.Equal(t, -1, parse(ordered[0]).cmp(parse(ordered[1])), ordered)
		require.Equal(t, 1, parse(ordered[1]).cmp(parse(ordered[0])), ordered)
	}
	for _, bad := range []string{"", "-", "1e", "1e+", "a", "1.2.3", "1e1234567890123456", ".5"} {
		_, ok := parseDecimal(bad)
		require.False(t, ok, bad)
	}
	for _, zero := range []string{"0e1000000000000000", "-0.00E-99999999999999999999", "0e+1234567890123456789012"} {
		require.Zero(t, parse(zero).sign(), "a zero is zero whatever its exponent: %s", zero)
	}
	require.Equal(t, []string{"maximum"}, checkValue(t, map[string]any{"maximum": json.Number("0e1000000000000000")}, `1`))
	require.PanicsWithValue(t, `openapi: WithSchemaValidation on test cannot hold the maximum 1e1000000000000000 exactly`, func() {
		newSchemaChecker("test", nil, map[string]any{"properties": map[string]any{"n": map[string]any{"maximum": json.Number("1e1000000000000000")}}})
	})
	require.NotPanics(t, func() {
		newSchemaChecker("test", nil, map[string]any{"minimum": 1, "maximum": 2.5, "multipleOf": json.Number("0.5"), "exclusiveMinimum": true})
	}, "a 3.0 exclusiveMinimum is a Boolean, not a bound")
	require.True(t, parse("1e1000000").isInt())
	require.False(t, parse("1.5").isInt())
	require.True(t, parse("20").isInt())
	for _, tc := range []struct {
		value, divisor string
		want           bool
	}{
		{"10", "5", true},
		{"10", "3", false},
		{"0.3", "0.1", true},
		{"0.35", "0.1", false},
		{"1e1000000", "7", false},
		{"1e1000000", "5", true},
		{"7e999999999", "7", true},
		{"0", "0.7", true},
		{"1", "0.5", true},
	} {
		require.Equal(t, tc.want, parse(tc.value).multipleOf(parse(tc.divisor)), "%s multipleOf %s", tc.value, tc.divisor)
	}
}

func Test_OpenAPI_SchemaCheckLargeExponentsStayCheap(t *testing.T) {
	t.Parallel()
	huge := strings.Repeat("1e1000000,", 200) + "1e1000000"
	// The checks run within the deadline, and their results are asserted here, on the test goroutine.
	cases := []struct {
		err      error
		schema   map[string]any
		document string
		rules    []string
	}{
		{schema: map[string]any{"type": "array", "uniqueItems": true}, document: "[" + huge + "]"},
		{schema: map[string]any{"type": "array", "items": map[string]any{"type": "integer", "maximum": 10, "multipleOf": 3}}, document: "[" + huge + "]"},
		{schema: map[string]any{"type": "number", "maximum": 10}, document: "1e1000000"},
		{schema: map[string]any{"type": "number", "minimum": 0.1}, document: "1e-1000000"},
		{schema: map[string]any{"type": "number", "minimum": json.Number("1e-100000")}, document: "1"},
	}
	apptest.Bounded(t, boundedTimeout, "checking numbers with large exponents", func() {
		for i := range cases {
			cases[i].rules, cases[i].err = checkRules(cases[i].schema, cases[i].document)
		}
	})
	for _, tc := range cases {
		require.NoError(t, tc.err)
	}
	require.Equal(t, []string{"uniqueItems"}, cases[0].rules)
	require.Len(t, cases[1].rules, maxSchemaErrors)
	require.Equal(t, []string{"maximum"}, cases[2].rules)
	require.Equal(t, []string{"minimum"}, cases[3].rules)
	require.Empty(t, cases[4].rules, "a bound with a large exponent is compared without expanding it")
	require.Equal(t, []string{"type"}, checkValue(t, map[string]any{"type": "number"}, "1e1234567890123456"))
	require.Equal(t, []string{"type"}, checkValue(t, map[string]any{"type": "integer"}, "1e1234567890123456"))
	require.Empty(t, checkValue(t, map[string]any{"type": "number", "multipleOf": 0.1}, "0.3"), "0.1 is read as 1/10, not as its float")
}

func Test_OpenAPI_NullableKeepsNullAndConstSatisfiable(t *testing.T) {
	t.Parallel()
	d31 := newDialect("3.1.0")
	require.Equal(t, map[string]any{"type": "null"}, d31.nullable(map[string]any{"type": "null"}), "no duplicate null")
	constant := map[string]any{"type": "string", "const": "x"}
	require.Equal(t, map[string]any{"anyOf": []any{constant, map[string]any{"type": "null"}}}, d31.nullable(constant))
	require.Empty(t, checkValue(t, d31.nullable(constant), `null`))
	require.Empty(t, checkValue(t, d31.nullable(constant), `"x"`))
	d30 := newDialect("3.0.3")
	wrapped := d30.nullable(constant)
	require.Len(t, wrapped["anyOf"], 2)
}

func Test_OpenAPI_SchemaValidationAndStrictBodyKeepBodyReadRefusals(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	ok := func(_ fiber.Ctx, _ *plainBody) (*Empty, error) { return &Empty{}, nil }
	Typed(app, fiber.MethodPost, "/schema", ok, WithSchemaValidation())
	Typed(app, fiber.MethodPost, "/strict", ok, WithStrictBody())
	Typed(app, fiber.MethodPost, "/plain", ok)
	for _, path := range []string{"/schema", "/strict", "/plain"} {
		req := rfJSONPost(path, `{"name":"a"}`)
		req.Header.Set(fiber.HeaderContentEncoding, "x-unknown")
		resp := apptest.Expect(t, app, req, fiber.StatusUnsupportedMediaType)
		require.NotEmpty(t, resp.Header.Get(fiber.HeaderAcceptEncoding), path)
	}
	for _, path := range []string{"/schema", "/strict"} {
		apptest.ExpectBody(t, app, rfJSONPost(path, `{"name":"a"} {"name":"b"}`), fiber.StatusBadRequest, "Bad request: data after the JSON body")
		apptest.Expect(t, app, rfJSONPost(path, "{\"name\":\"a\"}\n \t"), fiber.StatusNoContent)
	}
}

func Test_OpenAPI_TypedBodyReadsRefuseWhateverStatusCameBefore(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	// An earlier handler that sets 415 itself must not hide the refusal of the body's coding.
	app.Use(func(c fiber.Ctx) error { c.Status(fiber.StatusUnsupportedMediaType); return c.Next() })
	ok := func(_ fiber.Ctx, _ *plainBody) (*Empty, error) { return &Empty{}, nil }
	Typed(app, fiber.MethodPost, "/schema", ok, WithSchemaValidation())
	Typed(app, fiber.MethodPost, "/strict", ok, WithStrictBody())
	for _, path := range []string{"/schema", "/strict"} {
		req := rfJSONPost(path, `{"name":"a"}`)
		req.Header.Set(fiber.HeaderContentEncoding, "x-unknown")
		resp := apptest.Expect(t, app, req, fiber.StatusUnsupportedMediaType)
		require.NotEmpty(t, resp.Header.Get(fiber.HeaderAcceptEncoding), path)
		apptest.Expect(t, app, rfJSONPost(path, `{"name":"a"}`), fiber.StatusNoContent)
	}
}

func Test_OpenAPI_TypedStreamedBodyKeepsTheBodyLimit(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{StreamRequestBody: true, BodyLimit: 64})
	ok := func(_ fiber.Ctx, _ *plainBody) (*Empty, error) { return &Empty{}, nil }
	Typed(app, fiber.MethodPost, "/schema", ok, WithSchemaValidation())
	Typed(app, fiber.MethodPost, "/strict", ok, WithStrictBody())
	Typed(app, fiber.MethodPost, "/plain", ok)
	small := `{"name":"a"}`
	large := `{"name":"` + strings.Repeat("a", 4096) + `"}`
	// Behind a middleware that wrote a response body, Ctx.Body no longer answers 413 itself: the limit still holds.
	written := app.Group("/written", func(c fiber.Ctx) error {
		c.Response().SetBodyString("partial")
		return c.Next()
	})
	Typed(written, fiber.MethodPost, "/schema", ok, WithSchemaValidation())
	Typed(written, fiber.MethodPost, "/strict", ok, WithStrictBody())
	for _, path := range []string{"/schema", "/strict", "/plain", "/written/schema", "/written/strict"} {
		apptest.Expect(t, app, rfJSONPost(path, small), fiber.StatusNoContent)
		apptest.Expect(t, app, rfJSONPost(path, large), fiber.StatusRequestEntityTooLarge)
	}
	// Reading the body leaves what the middleware wrote as it was, by SetBodyString or by Send.
	for name, write := range map[string]func(c fiber.Ctx) error{
		"buffered": func(c fiber.Ctx) error { c.Response().SetBodyString("partial"); return nil },
		"raw":      func(c fiber.Ctx) error { return c.Send([]byte("partial")) },
	} {
		kept := app.Group("/kept/"+name, func(c fiber.Ctx) error {
			if err := write(c); err != nil {
				return err
			}
			return c.Next()
		})
		Typed(kept, fiber.MethodPost, "/", func(c fiber.Ctx, _ *plainBody) (*userResponse, error) {
			return &userResponse{Echo: string(c.Response().Body())}, nil
		}, WithStrictBody())
		require.JSONEq(t, `{"echo":"partial"}`, apptest.Body(t, apptest.Expect(t, app, rfJSONPost("/kept/"+name+"/", small), fiber.StatusOK)), name)
	}
	// Nor does it answer a coding it refuses: the route still does, with the codings it accepts.
	for _, path := range []string{"/written/schema", "/written/strict"} {
		for coding, status := range map[string]int{"x-unknown": fiber.StatusUnsupportedMediaType, "compress": fiber.StatusNotImplemented} {
			req := rfJSONPost(path, small)
			req.Header.Set(fiber.HeaderContentEncoding, coding)
			resp := apptest.Expect(t, app, req, status)
			require.NotEmpty(t, resp.Header.Get(fiber.HeaderAcceptEncoding), "%s %s", path, coding)
		}
	}
	// A gzip body that decodes to nothing is a body on the wire: it fails as a malformed JSON body, not as none.
	var empty bytes.Buffer
	zw := gzip.NewWriter(&empty)
	require.NoError(t, zw.Close())
	for _, path := range []string{"/schema", "/strict"} {
		req := rfJSONPost(path, empty.String())
		req.Header.Set(fiber.HeaderContentEncoding, "gzip")
		apptest.Expect(t, app, req, fiber.StatusBadRequest)
	}
}

// svColor and svFlag are named types a SchemaProvider can write an enum or a const with.
type (
	svColor string
	svFlag  bool
)

// svLevel encodes itself as a word, not as its number.
type svLevel int

func (l svLevel) MarshalJSON() ([]byte, error) {
	return []byte(strconv.Quote([...]string{"low", "mid", "high"}[l])), nil
}

type svParams struct {
	Filter map[string]string `query:"filter,required"`
	Sort   string            `query:",required" validate:"oneof=name age"`
	Page   int               `query:"page" validate:"lte=100"`
}

func Test_OpenAPI_SchemaValidationReadsParametersAsTheBinder(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{ErrorHandler: ProblemErrorHandler})
	Typed(app, fiber.MethodGet, "/", func(_ fiber.Ctx, _ *svParams) (*Empty, error) { return &Empty{}, nil }, WithSchemaValidation(), WithStrict())
	apptest.Expect(t, app, "/?filter[name]=x&Sort=name&page=101&page=2", fiber.StatusNoContent) // the last value is the one bound
	// The binder reads the values of each spelling of the key in turn, so Page's 102 is bound here, not the last 2.
	require.Equal(t, []FieldError{{Field: "page", In: "query", Rule: "maximum", Param: "100", Detail: "must be at most 100"}},
		svErrors(t, app, apptest.Req(fiber.MethodGet, "/?filter[name]=x&Sort=name&page=101&Page=102&page=2")))
	apptest.Expect(t, app, "/?filter[name]=x&Sort=name&Page=102&page=101&page=2", fiber.StatusNoContent)
	apptest.Expect(t, app, "/?filter[name]=x&Sort=name&page=%2B2", fiber.StatusNoContent) // the binder reads +2 as 2
	require.Equal(t, []FieldError{{Field: "page", In: "query", Rule: "maximum", Param: "100", Detail: "must be at most 100"}},
		svErrors(t, app, apptest.Req(fiber.MethodGet, "/?filter[name]=x&Sort=name&page=%2B101")))
	require.Equal(t, []FieldError{{Field: "page", In: "query", Rule: "maximum", Param: "100", Detail: "must be at most 100"}},
		svErrors(t, app, apptest.Req(fiber.MethodGet, "/?filter.name=x&Sort=name&page=2&page=101")))
	// The binder drops empty brackets inside a key too, so pa[]ge is page, read with it as one spelling.
	require.Equal(t, []FieldError{{Field: "page", In: "query", Rule: "maximum", Param: "100", Detail: "must be at most 100"}},
		svErrors(t, app, apptest.Req(fiber.MethodGet, "/?filter[name]=x&Sort=name&page=2&pa[]ge=101")))
	apptest.Expect(t, app, "/?fil[]ter[name]=x&Sort=name", fiber.StatusNoContent)
	require.Equal(t, []FieldError{{Field: "filter", In: "query", Rule: "required", Detail: "is required"}},
		svErrors(t, app, apptest.Req(fiber.MethodGet, "/?Sort=age")), "an object is present through any nested key")
	require.Equal(t, []FieldError{
		{Field: "x", In: "query", Rule: "unknown", Detail: "is not a parameter of the route"},
		{Field: "y", In: "query", Rule: "unknown", Detail: "is not a parameter of the route"},
	}, svErrors(t, app, apptest.Req(fiber.MethodGet, "/?filter.a=1&Sort=age&x=1&y=2&x=3")), "each unknown key once, in order")
}
