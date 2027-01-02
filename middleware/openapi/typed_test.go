package openapi

// Tests for typed.go: response negotiation (WithProduces), the request and response transforms, and TypedSSE, a
// typed stream of Server-Sent Events, and its documentation.

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/fxamacker/cbor/v2"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/binder"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/sse"

	"github.com/shamaton/msgpack/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// negotiatedPet has only json tags, so XML names its elements after the Go fields, as the _xml component does.
type negotiatedPet struct {
	Name string `json:"name"`
	Age  int    `json:"age"`
}

// negotiatedApp registers GET /pet, which produces JSON and XML, and counts the handler's calls.
func negotiatedApp(calls *int) *fiber.App {
	app := fiber.New()
	Typed(app, fiber.MethodGet, "/pet", func(_ fiber.Ctx, _ *Empty) (*negotiatedPet, error) {
		*calls++
		return &negotiatedPet{Name: "rex", Age: 3}, nil
	}, WithProduces(fiber.MIMEApplicationJSON, fiber.MIMEApplicationXML))
	return app
}

func Test_OpenAPI_TypedNegotiatesTheResponseMediaType(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, accept, contentType, body string
	}{
		{name: "no accept", contentType: fiber.MIMEApplicationJSONCharsetUTF8, body: `{"name":"rex","age":3}`},
		{name: "any", accept: "*/*", contentType: fiber.MIMEApplicationJSONCharsetUTF8, body: `{"name":"rex","age":3}`},
		{name: "json", accept: fiber.MIMEApplicationJSON, contentType: fiber.MIMEApplicationJSONCharsetUTF8, body: `{"name":"rex","age":3}`},
		{name: "xml", accept: fiber.MIMEApplicationXML, contentType: fiber.MIMEApplicationXMLCharsetUTF8, body: "<negotiatedPet><Name>rex</Name><Age>3</Age></negotiatedPet>"},
		{name: "json with charset", accept: fiber.MIMEApplicationJSONCharsetUTF8, contentType: fiber.MIMEApplicationJSONCharsetUTF8, body: `{"name":"rex","age":3}`},
		{name: "xml with charset", accept: fiber.MIMEApplicationXMLCharsetUTF8, contentType: fiber.MIMEApplicationXMLCharsetUTF8, body: "<negotiatedPet><Name>rex</Name><Age>3</Age></negotiatedPet>"},
		{name: "xml preferred", accept: "application/json;q=0.5, application/xml", contentType: fiber.MIMEApplicationXMLCharsetUTF8, body: "<negotiatedPet><Name>rex</Name><Age>3</Age></negotiatedPet>"},
		{
			name: "json with charset excluded", accept: "application/json;charset=utf-8;q=0, */*;q=1",
			contentType: fiber.MIMEApplicationXMLCharsetUTF8, body: "<negotiatedPet><Name>rex</Name><Age>3</Age></negotiatedPet>",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			resp := apptest.Expect(t, negotiatedApp(&calls), apptest.Req(fiber.MethodGet, "/pet", apptest.WithHeaderIf(fiber.HeaderAccept, tc.accept)), fiber.StatusOK)
			require.Equal(t, tc.contentType, resp.Header.Get(fiber.HeaderContentType))
			require.Equal(t, fiber.HeaderAccept, resp.Header.Get(fiber.HeaderVary))
			require.Equal(t, tc.body, apptest.Body(t, resp))
			require.Equal(t, 1, calls)
		})
	}
}

func Test_OpenAPI_TypedRegistersAMixedCaseCustomMethodAsListed(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{RequestMethods: append(append([]string{}, fiber.DefaultMethods...), "Purge")})
	Typed(app, "Purge", "/pet", func(_ fiber.Ctx, _ *Empty) (*negotiatedPet, error) {
		return &negotiatedPet{Name: "rex", Age: 3}, nil
	})
	apptest.Expect(t, app, apptest.Req("Purge", "/pet"), fiber.StatusOK)
}

func Test_OpenAPI_TypedAnswersNotAcceptableBeforeTheHandlerRuns(t *testing.T) {
	t.Parallel()
	calls := 0
	app := negotiatedApp(&calls)
	resp := apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/pet", apptest.WithHeader(fiber.HeaderAccept, "text/html")), fiber.StatusNotAcceptable)
	require.Equal(t, fiber.HeaderAccept, resp.Header.Get(fiber.HeaderVary))
	require.Zero(t, calls)
}

func Test_OpenAPI_TypedSingleMediaTypeIgnoresAccept(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	pet := func(_ fiber.Ctx, _ *Empty) (*negotiatedPet, error) { return &negotiatedPet{Name: "rex"}, nil }
	Typed(app, fiber.MethodGet, "/json", pet)
	Typed(app, fiber.MethodGet, "/xml", pet, WithProduces(fiber.MIMEApplicationXML))
	Typed(app, fiber.MethodGet, "/vendor", pet, WithProduces("application/vnd.pets+json; version=2"))
	for path, contentType := range map[string]string{
		"/json":   fiber.MIMEApplicationJSONCharsetUTF8,
		"/xml":    fiber.MIMEApplicationXMLCharsetUTF8,
		"/vendor": "application/vnd.pets+json; version=2",
	} {
		resp := apptest.Expect(t, app, apptest.Req(fiber.MethodGet, path, apptest.WithHeader(fiber.HeaderAccept, "text/html")), fiber.StatusOK)
		require.Equal(t, contentType, resp.Header.Get(fiber.HeaderContentType), path)
		require.Empty(t, resp.Header.Get(fiber.HeaderVary), path)
	}
}

func Test_OpenAPI_TypedEmptyResponseDoesNotNegotiate(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodDelete, "/pet", func(_ fiber.Ctx, _ *Empty) (*Empty, error) { return &Empty{}, nil },
		WithProduces(fiber.MIMEApplicationJSON, fiber.MIMEApplicationXML))
	apptest.Expect(t, app, apptest.Req(fiber.MethodDelete, "/pet", apptest.WithHeader(fiber.HeaderAccept, "text/html")), fiber.StatusNoContent)
	require.NotContains(t, chainResponses(t, modelOperation(t, modelSpec(t, app), "/pet", "delete")), "406")
}

func Test_OpenAPI_TypedEncodesCBORAndMsgPackWithTheAppEncoders(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{
		CBOREncoder:    func(any) ([]byte, error) { return []byte("cbor"), nil },
		MsgPackEncoder: func(any) ([]byte, error) { return []byte("msgpack"), nil },
	})
	Typed(app, fiber.MethodGet, "/pet", func(_ fiber.Ctx, _ *Empty) (*negotiatedPet, error) { return &negotiatedPet{}, nil },
		WithProduces(fiber.MIMEApplicationCBOR, "application/msgpack"))
	for accept, body := range map[string]string{fiber.MIMEApplicationCBOR: "cbor", "application/msgpack": "msgpack"} {
		resp := apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/pet", apptest.WithHeader(fiber.HeaderAccept, accept)), fiber.StatusOK)
		require.Equal(t, accept, resp.Header.Get(fiber.HeaderContentType))
		require.Equal(t, body, apptest.Body(t, resp))
	}
}

func Test_OpenAPI_TypedDocumentsEveryProducedMediaTypeAndTheNotAcceptable(t *testing.T) {
	t.Parallel()
	calls := 0
	app := negotiatedApp(&calls)
	spec := modelSpec(t, app)
	content := requireMap(t, rfResp(t, spec, "/pet", "get", "200")["content"])
	require.ElementsMatch(t, []string{fiber.MIMEApplicationJSON, fiber.MIMEApplicationXML}, rfKeys(content))
	require.Equal(t, componentRef("negotiatedPet_xml"), requireMap(t, requireMap(t, content[fiber.MIMEApplicationXML])["schema"]))
	// The documented element names are the ones encoding/xml writes.
	xmlProps := requireMap(t, requireMap(t, modelSchemas(t, spec)["negotiatedPet_xml"])["properties"])
	require.ElementsMatch(t, []string{"Name", "Age"}, rfKeys(xmlProps))
	encoded, err := xml.Marshal(negotiatedPet{}) //nolint:musttag // only json tags: the elements are named after the Go fields

	require.NoError(t, err)
	for name := range xmlProps {
		require.Contains(t, string(encoded), "<"+name+">")
	}
	notAcceptable := rfResp(t, spec, "/pet", "get", "406")
	require.Equal(t, "Not Acceptable", notAcceptable["description"])
	require.Contains(t, requireMap(t, notAcceptable["content"]), fiber.MIMETextPlainCharsetUTF8, "the default error handler writes text")
}

func Test_OpenAPI_TypedRejectsMediaTypesItCannotEncode(t *testing.T) {
	t.Parallel()
	pets := func(_ fiber.Ctx, _ *Empty) (*[]negotiatedPet, error) { return &[]negotiatedPet{}, nil }
	pet := func(_ fiber.Ctx, _ *Empty) (*negotiatedPet, error) { return &negotiatedPet{}, nil }
	require.PanicsWithValue(t, `openapi: WithProduces has no encoder for media type "text/html"; use a JSON, XML, CBOR or MessagePack media type`,
		func() { Typed(fiber.New(), fiber.MethodGet, "/", pet, WithProduces("text/html")) })
	require.PanicsWithValue(t, "openapi: WithProduces cannot encode []openapi.negotiatedPet as XML, which needs a struct for its root element",
		func() { Typed(fiber.New(), fiber.MethodGet, "/", pets, WithProduces(fiber.MIMEApplicationXML)) })
	require.PanicsWithValue(t, `openapi: WithProduces lists media type "application/json" twice`,
		func() {
			Typed(fiber.New(), fiber.MethodGet, "/", pet, WithProduces(fiber.MIMEApplicationJSON, "Application/JSON; charset=utf-8"))
		})
	require.NotPanics(t, func() {
		Typed(fiber.New(), fiber.MethodGet, "/", pets, WithProduces(fiber.MIMEApplicationJSON, "application/problem+json"))
	})
}

// transformedUser trims and lower-cases its email before validation, and masks it in a response.
type transformedUser struct {
	Email string `json:"email"`
}

func (u *transformedUser) TransformRequest(fiber.Ctx) error {
	u.Email = strings.ToLower(strings.TrimSpace(u.Email))
	if u.Email == "" {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "email is required")
	}
	return nil
}

func (u *transformedUser) TransformResponse(fiber.Ctx) error {
	if at := strings.IndexByte(u.Email, '@'); at > 0 {
		u.Email = u.Email[:1] + "***" + u.Email[at:]
	}
	return nil
}

// recordingValidator records the requests it validated.
type recordingValidator struct{ seen *[]string }

func (v recordingValidator) Validate(out any) error {
	if user, ok := out.(*transformedUser); ok {
		*v.seen = append(*v.seen, "validate:"+user.Email)
	}
	return nil
}

func Test_OpenAPI_TypedTransformsTheRequestBeforeValidationAndTheResponseBeforeEncoding(t *testing.T) {
	t.Parallel()
	var seen []string
	app := fiber.New(fiber.Config{StructValidator: recordingValidator{seen: &seen}})
	Typed(app, fiber.MethodPost, "/users", func(_ fiber.Ctx, req *transformedUser) (*transformedUser, error) {
		seen = append(seen, "handler:"+req.Email)
		return &transformedUser{Email: req.Email}, nil
	},
		WithRequestTransform(func(_ fiber.Ctx, req *transformedUser) error {
			seen = append(seen, "option:"+req.Email)
			return nil
		}),
		WithResponseTransform(func(_ fiber.Ctx, res *transformedUser) error {
			seen = append(seen, "response:"+res.Email)
			return nil
		}))
	resp := apptest.Expect(t, app, rfJSONPost("/users", `{"email":"  Ann@Example.com "}`), fiber.StatusOK)
	require.JSONEq(t, `{"email":"a***@example.com"}`, apptest.Body(t, resp))
	require.Equal(t, []string{"option:ann@example.com", "validate:ann@example.com", "handler:ann@example.com", "response:a***@example.com"}, seen)

	seen = nil
	apptest.Expect(t, app, rfJSONPost("/users", `{"email":"  "}`), fiber.StatusUnprocessableEntity)
	require.Empty(t, seen, "a failed request transform stops the request")
}

func Test_OpenAPI_TypedTransformErrorsAreReturnedAsTheyAre(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	handler := func(_ fiber.Ctx, _ *searchRequest) (*userResponse, error) { return &userResponse{}, nil }
	Typed(app, fiber.MethodGet, "/request", handler,
		WithRequestTransform(func(fiber.Ctx, *searchRequest) error { return errors.New("internal") }))
	Typed(app, fiber.MethodGet, "/response", handler,
		WithResponseTransform(func(fiber.Ctx, *userResponse) error { return fiber.ErrTeapot }))
	Typed(app, fiber.MethodGet, "/nil", func(_ fiber.Ctx, _ *searchRequest) (*userResponse, error) {
		return nil, nil //nolint:nilnil // a nil response is the case under test
	}, WithResponseTransform(func(fiber.Ctx, *userResponse) error { return fiber.ErrTeapot }))
	apptest.Expect(t, app, "/request", fiber.StatusInternalServerError)
	apptest.Expect(t, app, "/response", fiber.StatusTeapot)
	apptest.Expect(t, app, "/nil", fiber.StatusOK) // nothing to transform
}

func Test_OpenAPI_TypedTransformForAnotherTypePanics(t *testing.T) {
	t.Parallel()
	handler := func(_ fiber.Ctx, _ *searchRequest) (*userResponse, error) { return &userResponse{}, nil }
	require.PanicsWithValue(t, "openapi: WithRequestTransform takes a func(fiber.Ctx, *openapi.searchRequest) error for this route, got func(fiber.Ctx, *openapi.userResponse) error",
		func() {
			Typed(fiber.New(), fiber.MethodGet, "/", handler, WithRequestTransform(func(fiber.Ctx, *userResponse) error { return nil }))
		})
	require.PanicsWithValue(t, "openapi: WithResponseTransform takes a func(fiber.Ctx, *openapi.userResponse) error for this route, got func(fiber.Ctx, *openapi.searchRequest) error",
		func() {
			Typed(fiber.New(), fiber.MethodGet, "/", handler, WithResponseTransform(func(fiber.Ctx, *searchRequest) error { return nil }))
		})
}

func Test_OpenAPI_TypedRequestTransformerAloneRuns(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/users", func(_ fiber.Ctx, req *transformedUser) (*userResponse, error) {
		return &userResponse{Echo: req.Email}, nil
	})
	require.JSONEq(t, `{"echo":"b@x.io"}`, apptest.Body(t, apptest.Expect(t, app, rfJSONPost("/users", `{"email":" B@X.io"}`), fiber.StatusOK)))
}

type strictAddress struct {
	Street string `json:"street"`
}

// strictMoney decodes itself, so a strict body cannot reject its unknown fields.
type strictMoney struct {
	Amount string `json:"amount"`
}

func (m *strictMoney) UnmarshalJSON(data []byte) error {
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("money: %w", err)
	}
	m.Amount = fmt.Sprint(raw["amount"])
	return nil
}

type strictOrder struct {
	Meta *struct {
		Note string `json:"note"`
	} `json:"meta,omitempty"`
	Price   strictMoney   `json:"price"`
	Name    string        `json:"name"`
	Address strictAddress `json:"address"`
	Pet     Problem       `json:"pet"` // a type with a schema of its own
	ID      int           `uri:"id"`
}

// strictApp registers POST /orders/:id with a strict body, and a lenient route with the same types.
func strictApp() *fiber.App {
	app := fiber.New(fiber.Config{ErrorHandler: ProblemErrorHandler})
	echo := func(_ fiber.Ctx, req *strictOrder) (*strictOrder, error) { return req, nil }
	Typed(app, fiber.MethodPost, "/orders/:id", echo, WithStrictBody())
	Typed(app, fiber.MethodPost, "/lenient/:id", echo)
	return app
}

func strictPost(target, contentType, body string) *http.Request {
	req := httptest.NewRequest(fiber.MethodPost, target, strings.NewReader(body))
	req.Header.Set(fiber.HeaderContentType, contentType)
	return req
}

func Test_OpenAPI_TypedStrictBodyRejectsUnknownFields(t *testing.T) {
	t.Parallel()
	app := strictApp()
	for _, tc := range []struct {
		name, target, contentType, body, want string
		status                                int
	}{
		{name: "known fields", target: "/orders/7", contentType: fiber.MIMEApplicationJSON, body: `{"name":"a","address":{"street":"b"}}`, status: fiber.StatusOK},
		{name: "vendor json", target: "/orders/7", contentType: "application/vnd.shop+json; charset=utf-8", body: `{"name":"a"}`, status: fiber.StatusOK},
		{name: "own unmarshaler", target: "/orders/7", contentType: fiber.MIMEApplicationJSON, body: `{"price":{"amount":3,"extra":1}}`, status: fiber.StatusOK},
		{name: "empty body", target: "/orders/7", contentType: fiber.MIMEApplicationJSON, status: fiber.StatusOK},
		{
			name: "unknown field", target: "/orders/7", contentType: fiber.MIMEApplicationJSON, body: `{"name":"a","admin":true}`, status: fiber.StatusBadRequest,
			want: `{"title":"Bad Request","status":400,"detail":"The request failed validation.","errors":[{"field":"admin","in":"body","rule":"unknown","detail":"is not a field of the body"}]}`,
		},
		{name: "nested unknown field", target: "/orders/7", contentType: fiber.MIMEApplicationJSON, body: `{"address":{"zip":"1"}}`, status: fiber.StatusBadRequest},
		{name: "parameter key", target: "/orders/7", contentType: fiber.MIMEApplicationJSON, body: `{"ID":9}`, status: fiber.StatusBadRequest},
		{
			name: "trailing data", target: "/orders/7", contentType: fiber.MIMEApplicationJSON, body: `{"name":"a"} {}`, status: fiber.StatusBadRequest,
			want: `{"title":"Bad Request","status":400,"detail":"Bad request: data after the JSON body"}`,
		},
		{name: "malformed", target: "/orders/7", contentType: fiber.MIMEApplicationJSON, body: `{"name":`, status: fiber.StatusBadRequest},
		{name: "form body", target: "/orders/7", contentType: fiber.MIMEApplicationForm, body: "name=a&admin=1", status: fiber.StatusUnsupportedMediaType},
		{name: "lenient route", target: "/lenient/7", contentType: fiber.MIMEApplicationJSON, body: `{"name":"a","admin":true,"ID":9}`, status: fiber.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := apptest.Body(t, apptest.Expect(t, app, strictPost(tc.target, tc.contentType, tc.body), tc.status))
			if tc.want != "" {
				require.JSONEq(t, tc.want, body)
			}
		})
	}
	var order struct {
		Address strictAddress `json:"address"`
	}
	require.NoError(t, json.Unmarshal([]byte(apptest.Body(t, apptest.Expect(t, app,
		strictPost("/orders/7", fiber.MIMEApplicationJSON, `{"name":"a","address":{"street":"b"}}`), fiber.StatusOK))), &order))
	require.Equal(t, "b", order.Address.Street)
}

func Test_OpenAPI_TypedStrictBodyDocumentsAdditionalPropertiesFalse(t *testing.T) {
	t.Parallel()
	spec := modelSpec(t, strictApp())
	schemas := modelSchemas(t, spec)
	strictBody := contentSchema(t, requireMap(t, modelOperation(t, spec, "/orders/{id}", "post")["requestBody"]))
	require.Equal(t, componentRef("strictOrder_request_strict"), strictBody)
	order := requireMap(t, schemas["strictOrder_request_strict"])
	require.Equal(t, false, order["additionalProperties"])
	props := requireMap(t, order["properties"])
	require.Equal(t, componentRef("strictAddress_strict"), props["address"])
	require.Equal(t, false, requireMap(t, schemas["strictAddress_strict"])["additionalProperties"])
	meta := requireMap(t, props["meta"])
	require.Contains(t, fmt.Sprint(meta), "additionalProperties:false", "an anonymous struct is strict too")
	require.Equal(t, componentRef("strictMoney"), props["price"], "a type that decodes itself is not strict")
	require.Equal(t, componentRef("Problem"), props["pet"], "a type with a schema of its own is not strict")
	require.Equal(t, true, requireMap(t, schemas["Problem"])["additionalProperties"])

	// The same types elsewhere are not strict.
	require.Equal(t, componentRef("strictOrder_request"), contentSchema(t, requireMap(t, modelOperation(t, spec, "/lenient/{id}", "post")["requestBody"])))
	require.NotContains(t, requireMap(t, schemas["strictOrder_request"]), "additionalProperties")
	require.Equal(t, componentRef("strictOrder"), contentSchema(t, rfResp(t, spec, "/orders/{id}", "post", "200")))
	require.NotContains(t, requireMap(t, schemas["strictAddress"]), "additionalProperties")

	responses := chainResponses(t, modelOperation(t, spec, "/orders/{id}", "post"))
	require.Contains(t, responses, "400", "without a validator")
	require.Contains(t, responses, "415")
	require.NotContains(t, chainResponses(t, modelOperation(t, spec, "/lenient/{id}", "post")), "415")
}

func Test_OpenAPI_TypedStrictBodyNeedsAJSONBody(t *testing.T) {
	t.Parallel()
	empty := func(_ fiber.Ctx, _ *Empty) (*Empty, error) { return &Empty{}, nil }
	search := func(_ fiber.Ctx, _ *searchRequest) (*Empty, error) { return &Empty{}, nil }
	form := func(_ fiber.Ctx, _ *validatedForm) (*Empty, error) { return &Empty{}, nil }
	body := func(_ fiber.Ctx, _ *plainBody) (*Empty, error) { return &Empty{}, nil }
	require.PanicsWithValue(t, "openapi: WithStrictBody needs a route with a JSON body, which GET /a has not",
		func() { Typed(fiber.New(), fiber.MethodGet, "/a", body, WithStrictBody()) })
	require.PanicsWithValue(t, "openapi: WithStrictBody needs a route with a JSON body, which POST /b has not",
		func() { Typed(fiber.New(), fiber.MethodPost, "/b", search, WithStrictBody()) })
	require.PanicsWithValue(t, "openapi: WithStrictBody needs a route with a JSON body, which POST /c has not",
		func() { Typed(fiber.New(), fiber.MethodPost, "/c", form, WithStrictBody()) })
	require.Panics(t, func() { Typed(fiber.New(), fiber.MethodPost, "/d", empty, WithStrictBody()) })
}

func Test_OpenAPI_TypedStrictBodyStillBindsParameters(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/users/:id", func(_ fiber.Ctx, req *userRequest) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprint(req.ID, req.Q, req.Name)}, nil
	}, WithStrictBody())
	resp := apptest.Expect(t, app, strictPost("/users/7?q=x", fiber.MIMEApplicationJSON, `{"name":"ann"}`), fiber.StatusOK)
	require.JSONEq(t, `{"echo":"7xann"}`, apptest.Body(t, resp))
}

func Test_OpenAPI_TypedStrictBodyIsDocumentedAsJSON(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/users", func(_ fiber.Ctx, _ *plainBody) (*Empty, error) { return &Empty{}, nil }, WithStrictBody())
	body := requireMap(t, modelOperation(t, modelSpec(t, app, Config{DefaultConsumes: fiber.MIMEApplicationXML}), "/users", "post")["requestBody"])
	require.Equal(t, []string{fiber.MIMEApplicationJSON}, rfKeys(requireMap(t, body["content"])), "whatever DefaultConsumes says")
	require.Equal(t, componentRef("plainBody_strict"), contentSchema(t, body))
}

type strictSearch struct {
	Filter map[string]string `query:"filter"`
	Q      string            `query:"q"`
	IDs    []int             `query:"ids"`
	validatedPaging
}

// recursiveQuery has a query field of a type that holds itself.
type recursiveQuery struct {
	Nodes recursiveNodes `query:"nodes"`
}

// Test_OpenAPI_BracketKeyMatchesTheBinder runs each key through the query binder, which files a value under the key
// as it reads it, and through bracketKey.
func Test_OpenAPI_BracketKeyMatchesTheBinder(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"page", "ids[]", "pa[]ge", "filter[name]", "a[b][c]", "a[]b[]", "a[][]", "a[][b]", "limit[", "limit]", "a]b[", "q[a", "[]", "x[[y]]"} {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			var req fasthttp.Request
			req.URI().QueryArgs().Add(key, "1")
			out := map[string][]string{}
			err := (&binder.QueryBinding{}).Bind(&req, &out)
			got, ok := bracketKey(key)
			require.Equal(t, err == nil, ok)
			if ok {
				require.Equal(t, map[string][]string{got: {"1"}}, out)
			}
		})
	}
}

func Test_OpenAPI_TypedStrictRejectsUnknownQueryParameters(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{ErrorHandler: ProblemErrorHandler})
	Typed(app, fiber.MethodGet, "/search", func(_ fiber.Ctx, req *strictSearch) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprint(req.Q, req.Limit, req.IDs)}, nil
	}, WithStrict())
	Typed(app, fiber.MethodGet, "/lenient", func(_ fiber.Ctx, _ *strictSearch) (*Empty, error) { return &Empty{}, nil })
	Typed(app, fiber.MethodPost, "/users/:id", func(_ fiber.Ctx, _ *userRequest) (*Empty, error) { return &Empty{}, nil }, WithStrict())

	for _, tc := range []struct {
		name, target, want string
		status             int
	}{
		{name: "declared", target: "/search?q=a&limit=5&ids=1&ids=2", status: fiber.StatusOK, want: `{"echo":"a5 [1 2]"}`},
		{name: "case-insensitive", target: "/search?Q=a&LIMIT=5", status: fiber.StatusOK, want: `{"echo":"a5 []"}`},
		{name: "brackets and dots", target: "/search?ids[]=1&filter[name]=x&filter.kind=y", status: fiber.StatusOK},
		{
			name: "unknown", target: "/search?q=a&admin=1&debug&admin=2", status: fiber.StatusBadRequest,
			want: `{"title":"Bad Request","status":400,"detail":"The request failed validation.","errors":[
				{"field":"admin","in":"query","rule":"unknown","detail":"is not a parameter of the route"},
				{"field":"debug","in":"query","rule":"unknown","detail":"is not a parameter of the route"}]}`,
		},
		{name: "lenient route", target: "/lenient?admin=1", status: fiber.StatusNoContent},
		{
			name: "suffix a field cannot bind", target: "/search?q.typo=x&q[k]=y&ids[0]=1", status: fiber.StatusBadRequest,
			want: `{"title":"Bad Request","status":400,"detail":"The request failed validation.","errors":[
				{"field":"q.typo","in":"query","rule":"unknown","detail":"is not a parameter of the route"},
				{"field":"q[k]","in":"query","rule":"unknown","detail":"is not a parameter of the route"},
				{"field":"ids[0]","in":"query","rule":"unknown","detail":"is not a parameter of the route"}]}`,
		},
		// The binder drops an empty pair of brackets at the end, so limit[] is limit, a scalar too.
		{name: "empty brackets on a scalar", target: "/search?limit[]=7", status: fiber.StatusOK, want: `{"echo":"7 []"}`},
		{
			name: "empty brackets inside a name", target: "/search?li[]mit=7", status: fiber.StatusBadRequest,
			want: `{"title":"Bad Request","status":400,"detail":"The request failed validation.","errors":[
				{"field":"li[]mit","in":"query","rule":"unknown","detail":"is not a parameter of the route"}]}`,
		},
		{
			name: "unmatched brackets", target: "/search?limit%5B=7&limit%5D=8&q[a=1", status: fiber.StatusBadRequest,
			want: `{"title":"Bad Request","status":400,"detail":"The request failed validation.","errors":[
				{"field":"limit[","in":"query","rule":"unknown","detail":"is not a parameter of the route"},
				{"field":"limit]","in":"query","rule":"unknown","detail":"is not a parameter of the route"},
				{"field":"q[a","in":"query","rule":"unknown","detail":"is not a parameter of the route"}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := apptest.Body(t, apptest.Expect(t, app, tc.target, tc.status))
			if tc.want != "" {
				require.JSONEq(t, tc.want, body)
			}
		})
	}
	// With a JSON body, WithStrict also makes the body strict.
	apptest.Expect(t, app, strictPost("/users/1?q=x", fiber.MIMEApplicationJSON, `{"name":"a"}`), fiber.StatusNoContent)
	apptest.Expect(t, app, strictPost("/users/1", fiber.MIMEApplicationJSON, `{"name":"a","admin":true}`), fiber.StatusBadRequest)
	apptest.Expect(t, app, strictPost("/users/1?admin=1", fiber.MIMEApplicationJSON, `{"name":"a"}`), fiber.StatusBadRequest)

	apptest.Bounded(t, boundedTimeout, "a strict route with a query field that holds itself", func() {
		Typed(app, fiber.MethodGet, "/nodes", func(_ fiber.Ctx, _ *recursiveQuery) (*Empty, error) { return &Empty{}, nil }, WithStrict())
	})
	apptest.Expect(t, app, "/nodes?nodes=1", fiber.StatusNoContent)
	apptest.Expect(t, app, "/nodes?nodes.x=1", fiber.StatusBadRequest)

	var captured error
	plain := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
		captured = err
		return fiber.DefaultErrorHandler(c, err)
	}})
	Typed(plain, fiber.MethodGet, "/", func(_ fiber.Ctx, _ *searchRequest) (*Empty, error) { return &Empty{}, nil }, WithStrict())
	apptest.ExpectBody(t, plain, "/?x=1&y=2", fiber.StatusBadRequest, `Bad request: unknown query parameter "x", "y"`)
	_, ok := errors.AsType[*ValidationError](captured)
	require.True(t, ok)
}

func Test_OpenAPI_TypedStrictDocumentsTheBadRequest(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodGet, "/search", func(_ fiber.Ctx, _ *strictSearch) (*Empty, error) { return &Empty{}, nil }, WithStrict())
	Typed(app, fiber.MethodPost, "/users/:id", func(_ fiber.Ctx, _ *userRequest) (*Empty, error) { return &Empty{}, nil }, WithStrict())
	spec := modelSpec(t, app)
	search := chainResponses(t, modelOperation(t, spec, "/search", "get"))
	require.Contains(t, search, "400")
	require.NotContains(t, search, "415", "a route without a body does not check its media type")
	post := modelOperation(t, spec, "/users/{id}", "post")
	require.Contains(t, chainResponses(t, post), "415")
	require.Equal(t, componentRef("userRequest_request_strict"), contentSchema(t, requireMap(t, post["requestBody"])))
}

// requiredTenant is bound from a header the binder requires, and from nothing else.
type requiredTenant struct {
	Tenant string `header:"X-Tenant,required"`
}

// optionalTenant is bound from a header that may be absent, and from nothing else.
type optionalTenant struct {
	Tenant string `header:"X-Tenant"`
}

// Test_OpenAPI_TypedDocumentsTheBadRequestOfItsBinding checks that a typed route documents the 400 it answers to a
// request that does not bind, without a StructValidator, and only when it binds something.
func Test_OpenAPI_TypedDocumentsTheBadRequestOfItsBinding(t *testing.T) {
	t.Parallel()
	register := func(app *fiber.App) {
		tenant := func(_ fiber.Ctx, _ *requiredTenant) (*Empty, error) { return &Empty{}, nil }
		Typed(app, fiber.MethodPost, "/tenants", tenant)
		Typed(app, fiber.MethodPost, "/declared", tenant).Response(fiber.StatusBadRequest, "Unknown tenant")
		Typed(app, fiber.MethodGet, "/optional", func(_ fiber.Ctx, _ *optionalTenant) (*Empty, error) { return &Empty{}, nil })
		Typed(app, fiber.MethodGet, "/search", func(_ fiber.Ctx, _ *searchRequest) (*Empty, error) { return &Empty{}, nil })
		address := func(_ fiber.Ctx, _ *modelAddress) (*Empty, error) { return &Empty{}, nil }
		Typed(app, fiber.MethodPost, "/addresses", address)
		Typed(app, fiber.MethodGet, "/addresses", address)
		Typed(app, fiber.MethodPost, "/ping", func(_ fiber.Ctx, _ *Empty) (*Empty, error) { return &Empty{}, nil })
		events := map[string]any{"status": orderStatus{}}
		TypedSSE(app, "/orders/:id/events", events, func(_ fiber.Ctx, _ *orderRef, _ *SSESender) error { return nil })
	}
	for _, tc := range []struct {
		req                      *http.Request // a request the route answers with 400, or nil
		name, path, method, want string        // want is the description of the documented 400, "" for none
		cfg                      Config
	}{
		{
			name: "a header the binder requires", path: "/tenants", method: "post", want: "Bad Request",
			req: apptest.Req(fiber.MethodPost, "/tenants"),
		},
		{
			// A plain string header still binds through the decoder, which refuses a key too deep to decode.
			name: "an optional header", path: "/optional", method: "get", want: "Bad Request",
			req: apptest.Req(fiber.MethodGet, "/optional", apptest.WithHeader(strings.Repeat("a.", 64)+"a", "x")),
		},
		{
			name: "a query parameter", path: "/search", method: "get", want: "Bad Request",
			req: apptest.Req(fiber.MethodGet, "/search?q[=1"),
		},
		{
			name: "a JSON body", path: "/addresses", method: "post", want: "Bad Request",
			req: rfJSONPost("/addresses", `{"city":`),
		},
		{
			name: "the parameters of an event stream", path: "/orders/{id}/events", method: "get", want: "Bad Request",
			req: apptest.Req(fiber.MethodGet, "/orders/x/events"),
		},
		{
			name: "validation responses disabled", path: "/tenants", method: "post", want: "Bad Request",
			cfg: Config{DisableValidationResponses: true},
		},
		{name: "a 400 the route declares", path: "/declared", method: "post", want: "Unknown tenant"},
		{name: "nothing to bind", path: "/ping", method: "post"},
		{name: "a body a GET does not bind", path: "/addresses", method: "get"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			register(app)
			responses := chainResponses(t, modelOperation(t, modelSpec(t, app, tc.cfg), tc.path, tc.method))
			if tc.want == "" {
				require.NotContains(t, responses, "400")
				return
			}
			require.Contains(t, responses, "400")
			require.Equal(t, tc.want, requireMap(t, responses["400"])["description"])
			if tc.req != nil {
				apptest.Expect(t, app, tc.req, fiber.StatusBadRequest)
			}
		})
	}
}

// upserted picks 201 for a created user and the default status for an existing one.
type upserted struct {
	Name    string `json:"name"`
	created bool
	status  int
}

func (u *upserted) StatusCode() int {
	switch {
	case u.status != 0:
		return u.status
	case u.created:
		return fiber.StatusCreated
	default:
		return 0
	}
}

func Test_OpenAPI_TypedPicksTheStatusPerRequest(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodPut, "/users", func(c fiber.Ctx, _ *Empty) (*upserted, error) {
		switch c.Query("case") {
		case "created":
			return &upserted{Name: "new", created: true}, nil
		case "unchanged":
			return &upserted{status: fiber.StatusNotModified}, nil
		case "invalid":
			return &upserted{status: 42}, nil
		case "nil":
			return nil, nil //nolint:nilnil // a nil response is the case under test
		default:
			return &upserted{Name: "old"}, nil
		}
	}, WithStatus(fiber.StatusOK, fiber.StatusCreated, fiber.StatusNotModified))
	apptest.ExpectBody(t, app, apptest.Req(fiber.MethodPut, "/users"), fiber.StatusOK, `{"name":"old"}`)
	apptest.ExpectBody(t, app, apptest.Req(fiber.MethodPut, "/users?case=created"), fiber.StatusCreated, `{"name":"new"}`)
	apptest.ExpectBody(t, app, apptest.Req(fiber.MethodPut, "/users?case=unchanged"), fiber.StatusNotModified, "")
	apptest.ExpectBody(t, app, apptest.Req(fiber.MethodPut, "/users?case=nil"), fiber.StatusOK, "")
	resp := apptest.Expect(t, app, apptest.Req(fiber.MethodPut, "/users?case=invalid"), fiber.StatusInternalServerError)
	require.Contains(t, apptest.Body(t, resp), "openapi: *openapi.upserted.StatusCode returned 42, which is no HTTP status")

	responses := chainResponses(t, modelOperation(t, modelSpec(t, app), "/users", "put"))
	require.ElementsMatch(t, []string{"200", "201", "304"}, rfKeys(responses))
	require.Equal(t, componentRef("upserted"), contentSchema(t, requireMap(t, responses["201"])))
	require.NotContains(t, requireMap(t, responses["304"]), "content", "a status without a body")
}

func Test_OpenAPI_TypedStatusesOfAnEmptyResponse(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/jobs", func(_ fiber.Ctx, _ *Empty) (*Empty, error) { return &Empty{}, nil },
		WithStatus(fiber.StatusAccepted, fiber.StatusNoContent))
	apptest.ExpectBody(t, app, apptest.Req(fiber.MethodPost, "/jobs"), fiber.StatusAccepted, "")
	require.ElementsMatch(t, []string{"202", "204"}, rfKeys(chainResponses(t, modelOperation(t, modelSpec(t, app), "/jobs", "post"))))
}

func Test_OpenAPI_TypedRejectsInvalidStatuses(t *testing.T) {
	t.Parallel()
	ok := func(_ fiber.Ctx, _ *Empty) (*Empty, error) { return &Empty{}, nil }
	require.PanicsWithValue(t, "openapi: WithStatus needs statuses from 100 to 599, got 600 for GET /a",
		func() { Typed(fiber.New(), fiber.MethodGet, "/a", ok, WithStatus(fiber.StatusOK, 600)) })
	require.PanicsWithValue(t, "openapi: WithStatus needs statuses from 100 to 599, got 0 for GET /b",
		func() { Typed(fiber.New(), fiber.MethodGet, "/b", ok, WithStatus()) })
}

type nestedMeta struct {
	Note string `json:"note"`
	ID   int    `query:"id"`
}

type nestedBody struct {
	Items []nestedMeta `json:"items"`
	Meta  nestedMeta   `json:"meta"`
	ID    int          `query:"id"`
}

func Test_OpenAPI_TypedKeepsParameterFieldsOutOfNestedBodies(t *testing.T) {
	t.Parallel()
	for _, strict := range []bool{false, true} {
		app := fiber.New()
		var options []TypedOption
		if strict {
			options = append(options, WithStrictBody())
		}
		Typed(app, fiber.MethodPost, "/", func(_ fiber.Ctx, req *nestedBody) (*userResponse, error) {
			return &userResponse{Echo: fmt.Sprintf("%d %d %s %d %s %d", req.ID, req.Meta.ID, req.Meta.Note, len(req.Items), req.Items[0].Note, req.Items[0].ID)}, nil
		}, options...)
		resp := apptest.Expect(t, app, rfJSONPost("/?id=3", `{"meta":{"note":"x"},"items":[{"note":"y"}]}`), fiber.StatusOK)
		require.JSONEq(t, `{"echo":"3 0 x 1 y 0"}`, apptest.Body(t, resp), "strict=%v", strict)
		smuggled := rfJSONPost("/?id=3", `{"meta":{"note":"x","id":7},"items":[{"note":"y","id":8}]}`)
		if strict {
			apptest.Expect(t, app, smuggled, fiber.StatusBadRequest)
		} else {
			require.JSONEq(t, `{"echo":"3 0 x 1 y 0"}`, apptest.Body(t, apptest.Expect(t, app, smuggled, fiber.StatusOK)), "the nested id is not bound")
		}
	}
}

// recursiveNodes is a container type that holds itself.
type recursiveNodes []recursiveNodes

type recursiveBody struct {
	Nodes recursiveNodes `json:"nodes"`
}

// csvTags is a named slice that decodes itself from "a,b", and whose elements have a query-only field.
type csvTags []csvTag

type csvTag struct {
	Name string `json:"name"`
	Page int    `query:"page"`
}

func (t *csvTags) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		var tags []csvTag
		if err := json.Unmarshal(data, &tags); err != nil { //nolint:musttag // Page is a query parameter, untagged for JSON on purpose
			return fmt.Errorf("csv tags: %w", err)
		}
		*t = tags
		return nil
	}
	for name := range strings.SplitSeq(raw, ",") {
		*t = append(*t, csvTag{Name: name, Page: 9}) // a query-only field the decoder sets
	}
	return nil
}

type csvBody struct {
	Tags csvTags `json:"tags"`
}

// cyclicNode reaches itself, with a query-only field at every level.
type cyclicNode struct {
	Next *cyclicNode `json:"next"`
	Name string      `json:"name"`
	Page int         `query:"page"`
}

type cyclicBody struct {
	Root cyclicNode `json:"root"`
}

func Test_OpenAPI_TypedNestedBodiesOfEveryShape(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	apptest.Bounded(t, boundedTimeout, "registering a container that holds itself", func() {
		Typed(app, fiber.MethodPost, "/nodes", func(_ fiber.Ctx, req *recursiveBody) (*userResponse, error) {
			return &userResponse{Echo: fmt.Sprint(len(req.Nodes), len(req.Nodes[0]))}, nil
		})
	})
	require.JSONEq(t, `{"echo":"1 2"}`, apptest.Body(t, apptest.Expect(t, app, rfJSONPost("/nodes", `{"nodes":[[[],[]]]}`), fiber.StatusOK)))

	Typed(app, fiber.MethodPost, "/tags", func(_ fiber.Ctx, req *csvBody) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprintf("%d %s %d", len(req.Tags), req.Tags[0].Name, req.Tags[0].Page)}, nil
	})
	require.JSONEq(t, `{"echo":"2 a 0"}`, apptest.Body(t, apptest.Expect(t, app, rfJSONPost("/tags", `{"tags":"a,b"}`), fiber.StatusOK)),
		"the named slice keeps its own decoder, and the query-only field it set is cleared")
	require.JSONEq(t, `{"echo":"1 a 0"}`, apptest.Body(t, apptest.Expect(t, app, rfJSONPost("/tags", `{"tags":[{"name":"a","page":5}]}`), fiber.StatusOK)))

	Typed(app, fiber.MethodPost, "/cycle", func(_ fiber.Ctx, req *cyclicBody) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprintf("%s %d %s %d %d", req.Root.Name, req.Root.Page, req.Root.Next.Name, req.Root.Next.Page, req.Root.Next.Next.Page)}, nil
	})
	body := `{"root":{"name":"a","page":1,"next":{"name":"b","page":2,"next":{"page":3}}}}`
	require.JSONEq(t, `{"echo":"a 0 b 0 0"}`, apptest.Body(t, apptest.Expect(t, app, rfJSONPost("/cycle", body), fiber.StatusOK)),
		"a query-only field is not bound from the body at any depth of a recursive type")
}

// wideLevel0 is the deepest level of the type Test_OpenAPI_TypedAnalysesEachNestedTypeOnce builds.
type wideLevel0 struct {
	Page int `query:"page"`
}

func Test_OpenAPI_TypedAnalysesEachNestedTypeOnce(t *testing.T) {
	t.Parallel()
	// Built with reflect: 12 levels, each holding the level below twice, so 4096 paths reach the deepest level.
	level := reflect.TypeFor[wideLevel0]()
	for i := range 12 {
		level = reflect.StructOf([]reflect.StructField{
			{Name: "A", Type: reflect.PointerTo(level), Tag: reflect.StructTag(fmt.Sprintf(`json:"a%d"`, i))},
			{Name: "B", Type: reflect.PointerTo(level), Tag: reflect.StructTag(fmt.Sprintf(`json:"b%d"`, i))},
		})
	}
	var b *bodyTypes
	var changed bool
	apptest.Bounded(t, boundedTimeout, "rebuilding a type with many paths", func() {
		b = newBodyTypes(isParamOnlyField)
		_, changed = b.rebuild(level)
	})
	require.True(t, changed)
	require.Equal(t, 13+12, len(b.done), "each of the 13 structs and 12 pointers is analyzed once") //nolint:testifylint // len, so a failure does not print the types

	// The same shape over a recursive leaf: the leaf is kept and cleared, and the levels above it are still analyzed
	// once each, not once per path.
	level = reflect.TypeFor[cyclicNode]()
	for i := range 12 {
		level = reflect.StructOf([]reflect.StructField{
			{Name: "A", Type: reflect.PointerTo(level), Tag: reflect.StructTag(fmt.Sprintf(`json:"a%d"`, i))},
			{Name: "B", Type: reflect.PointerTo(level), Tag: reflect.StructTag(fmt.Sprintf(`json:"b%d"`, i))},
		})
	}
	apptest.Bounded(t, boundedTimeout, "rebuilding a type with many paths to a recursive leaf", func() {
		b = newBodyTypes(isParamOnlyField)
		_, changed = b.rebuild(level)
	})
	require.False(t, changed, "nothing above the recursive leaf needs rebuilding")
	require.True(t, b.dropped.marked[reflect.TypeFor[*cyclicNode]()], "the recursive leaf, reached through its pointer, is cleared after decoding")
	require.Equal(t, 12+12, len(b.done), "each of the 12 levels and 12 pointers is analyzed once") //nolint:testifylint // len, so a failure does not print the types
}

// embeddedHidden embeds an unexported struct, so it cannot be rebuilt, and has a query-only field.
type embeddedHidden struct {
	hiddenPart
	Name string `json:"name"`
	Page int    `query:"page"`
}

type hiddenPart struct {
	Note string `json:"note"`
}

type hiddenBody struct {
	Inner embeddedHidden `json:"inner"`
}

// hiddenQueryPart is an unexported embed whose promoted Limit is query-only, beside a promoted body field.
type hiddenQueryPart struct {
	Note  string `json:"note"`
	Limit int    `query:"limit"`
}

type embedsHiddenQuery struct {
	Name string `json:"name"`
	hiddenQueryPart
}

type hiddenQueryBody struct {
	Inner embedsHiddenQuery `json:"inner"`
}

// namesHiddenQuery embeds hiddenQueryPart under a json name, which encoding/json decodes as a nested object.
type namesHiddenQuery struct {
	hiddenQueryPart `json:"part"`
}

type namedHiddenQueryBody struct {
	Inner namesHiddenQuery `json:"inner"`
}

func Test_OpenAPI_TypedClearsFieldsPromotedFromUnexportedEmbeds(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/nested", func(_ fiber.Ctx, req *hiddenQueryBody) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprintf("%s %s %d", req.Inner.Name, req.Inner.Note, req.Inner.Limit)}, nil
	})
	Typed(app, fiber.MethodPost, "/top", func(_ fiber.Ctx, req *embedsHiddenQuery) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprintf("%s %s %d", req.Name, req.Note, req.Limit)}, nil
	})
	require.JSONEq(t, `{"echo":"a n 0"}`, apptest.Body(t, apptest.Expect(t, app,
		rfJSONPost("/nested", `{"inner":{"name":"a","note":"n","limit":5}}`), fiber.StatusOK)), "the body cannot set a promoted query-only field")
	require.JSONEq(t, `{"echo":"a n 0"}`, apptest.Body(t, apptest.Expect(t, app,
		rfJSONPost("/top", `{"name":"a","note":"n","limit":5}`), fiber.StatusOK)), "nor at the top level")
	Typed(app, fiber.MethodPost, "/named", func(_ fiber.Ctx, req *namedHiddenQueryBody) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprintf("%s %d", req.Inner.Note, req.Inner.Limit)}, nil
	})
	require.JSONEq(t, `{"echo":"n 0"}`, apptest.Body(t, apptest.Expect(t, app,
		rfJSONPost("/named", `{"inner":{"part":{"note":"n","limit":5}}}`), fiber.StatusOK)), "nor through an embed decoded by its json name")
}

func Test_OpenAPI_TypedClearsWhatItCannotRebuild(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	echo := func(_ fiber.Ctx, req *hiddenBody) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprintf("%s %d", req.Inner.Name, req.Inner.Page)}, nil
	}
	Typed(app, fiber.MethodPost, "/", echo)
	Typed(app, fiber.MethodPost, "/strict", echo, WithStrictBody())
	Typed(app, fiber.MethodPost, "/fresh", echo)
	for _, path := range []string{"/", "/strict"} {
		require.JSONEq(t, `{"echo":"a 0"}`, apptest.Body(t, apptest.Expect(t, app, rfJSONPost(path, `{"inner":{"name":"a","page":5}}`), fiber.StatusOK)), path)
	}

	// Concurrent first requests to a route no request reached yet only read what registration prepared (run with
	// -race). The workers only send what they got: the assertions run here, on the test goroutine.
	type result struct {
		err  error
		resp *http.Response
	}
	start, results := make(chan struct{}), make(chan result, 8)
	for range 8 {
		go func() {
			<-start
			resp, err := app.Test(rfJSONPost("/fresh", `{"inner":{"name":"a","page":5}}`))
			results <- result{resp: resp, err: err}
		}()
	}
	close(start)
	for range 8 {
		got := apptest.Recv(t, results, boundedTimeout, "a request")
		require.NoError(t, got.err)
		require.Equal(t, fiber.StatusOK, got.resp.StatusCode)
		require.JSONEq(t, `{"echo":"a 0"}`, apptest.Body(t, got.resp))
	}
}

// legacyUser accepts the legacy key full_name for name; its UnmarshalJSON also sets the query-only Role.
type legacyUser struct {
	Name string `json:"name"`
	Role string `query:"role"`
}

func (u *legacyUser) UnmarshalJSON(data []byte) error {
	var raw map[string]string
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("legacy user: %w", err)
	}
	u.Name, u.Role = raw["name"], "from-body"
	if u.Name == "" {
		u.Name = raw["full_name"]
	}
	return nil
}

func Test_OpenAPI_TypedHonorsTheRequestsOwnUnmarshalJSON(t *testing.T) {
	t.Parallel()
	for _, strict := range []bool{false, true} {
		app := fiber.New()
		var options []TypedOption
		if strict {
			options = append(options, WithStrictBody())
		}
		Typed(app, fiber.MethodPost, "/", func(_ fiber.Ctx, req *legacyUser) (*userResponse, error) {
			return &userResponse{Echo: req.Name + "|" + req.Role}, nil
		}, options...)
		require.JSONEq(t, `{"echo":"ann|admin"}`, apptest.Body(t, apptest.Expect(t, app, rfJSONPost("/?role=admin", `{"full_name":"ann"}`), fiber.StatusOK)),
			"strict=%v: the legacy key is the type's own, and the query-only field stays the query's", strict)
		require.JSONEq(t, `{"echo":"ann|"}`, apptest.Body(t, apptest.Expect(t, app, rfJSONPost("/", `{"full_name":"ann"}`), fiber.StatusOK)))
	}
}

func Test_OpenAPI_TypedLeavesNoRouteBehindAPanic(t *testing.T) {
	t.Parallel()
	ok := func(_ fiber.Ctx, _ *plainBody) (*Empty, error) { return &Empty{}, nil }
	stream := func(_ fiber.Ctx, _ *Empty, _ *SSESender) error { return nil }
	for name, register := range map[string]func(app *fiber.App){
		"errors":   func(app *fiber.App) { Typed(app, fiber.MethodPost, "/", ok, WithErrors(302)) },
		"status":   func(app *fiber.App) { Typed(app, fiber.MethodPost, "/", ok, WithStatus(600)) },
		"produces": func(app *fiber.App) { Typed(app, fiber.MethodPost, "/", ok, WithProduces("text/html")) },
		"transform": func(app *fiber.App) {
			Typed(app, fiber.MethodPost, "/", ok, WithRequestTransform(func(fiber.Ctx, *Empty) error { return nil }))
		},
		"strict body": func(app *fiber.App) { Typed(app, fiber.MethodGet, "/", ok, WithStrictBody()) },
		"sse errors": func(app *fiber.App) {
			TypedSSE(app, "/", map[string]any{"tick": orderStatus{}}, stream, WithErrors(302))
		},
		"sse status": func(app *fiber.App) {
			TypedSSE(app, "/", map[string]any{"tick": orderStatus{}}, stream, WithStatus(201))
		},
		"sse no events": func(app *fiber.App) { TypedSSE(app, "/", map[string]any{}, stream) },
		"sse errors from": func(app *fiber.App) {
			TypedSSE(app, "/", map[string]any{"tick": orderStatus{}}, stream, WithErrorsFrom(nil))
		},
	} {
		app := fiber.New()
		require.Panics(t, func() { register(app) }, name)
		require.Empty(t, app.GetRoutes(), name)
	}
}

func Test_OpenAPI_TypedDoesNotNegotiateABodylessOnlyStatus(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodDelete, "/", func(_ fiber.Ctx, _ *Empty) (*negotiatedPet, error) { return &negotiatedPet{}, nil },
		WithStatus(fiber.StatusNoContent), WithProduces(fiber.MIMEApplicationJSON, fiber.MIMEApplicationXML))
	Typed(app, fiber.MethodPut, "/", func(_ fiber.Ctx, _ *Empty) (*upserted, error) { return &upserted{}, nil },
		WithStatus(fiber.StatusNoContent), WithProduces(fiber.MIMEApplicationJSON, fiber.MIMEApplicationXML))
	apptest.Expect(t, app, apptest.Req(fiber.MethodDelete, "/", apptest.WithHeader(fiber.HeaderAccept, "text/html")), fiber.StatusNoContent)
	apptest.Expect(t, app, apptest.Req(fiber.MethodPut, "/", apptest.WithHeader(fiber.HeaderAccept, "text/html")), fiber.StatusNotAcceptable) // a StatusCoder may pick a status with a body
	// Without a StatusCoder the first status is the only one answered, so a later status with a body changes nothing.
	Typed(app, fiber.MethodPatch, "/", func(_ fiber.Ctx, _ *Empty) (*negotiatedPet, error) { return &negotiatedPet{}, nil },
		WithStatus(fiber.StatusNoContent, fiber.StatusOK), WithProduces(fiber.MIMEApplicationJSON, fiber.MIMEApplicationXML))
	apptest.Expect(t, app, apptest.Req(fiber.MethodPatch, "/", apptest.WithHeader(fiber.HeaderAccept, "text/html")), fiber.StatusNoContent)
}

func Test_OpenAPI_TypedNormalizesTheMethod(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, "get", "/users", func(_ fiber.Ctx, _ *plainBody) (*Empty, error) { return &Empty{}, nil })
	apptest.Expect(t, app, "/users", fiber.StatusNoContent)
	require.NotContains(t, modelOperation(t, modelSpec(t, app), "/users", "get"), "requestBody", "a GET has no body, however it is spelled")
}

type orderStatus struct {
	State string `json:"state"`
}

type orderShipment struct {
	Carrier string `json:"carrier"`
}

type orderRef struct {
	Since string `query:"since"`
	ID    int    `uri:"id"`
}

// sseApp registers GET /orders/:id/events, which sends a status, a shipment by pointer and a plain string, and
// stores in sendErr what sending an unregistered type returned.
func sseApp(t *testing.T, sendErr *error) *fiber.App { //nolint:gocritic // ptrToRefParam: the stream writes the error back
	t.Helper()
	app := fiber.New(fiber.Config{StructValidator: fixedValidator{err: nil}, ErrorHandler: ProblemErrorHandler})
	TypedSSE(app, "/orders/:id/events", map[string]any{
		"status":  orderStatus{},
		"shipped": &orderShipment{},
		"note":    "",
	}, func(_ fiber.Ctx, req *orderRef, send *SSESender) error {
		if req.ID == 0 {
			return errors.New("unbound")
		}
		*sendErr = send.Send(42)
		if err := send.Send(orderStatus{State: "packed"}); err != nil {
			return err
		}
		if err := send.SendWithID("7", &orderShipment{Carrier: "post"}); err != nil {
			return err
		}
		return send.Send("since " + req.Since + " " + send.Stream().LastEventID())
	}, WithSSEConfig(sse.Config{DisableHeartbeat: true}), WithStrict())
	return app
}

func Test_OpenAPI_TypedSSESendsEventsNamedByType(t *testing.T) {
	t.Parallel()
	var sendErr error
	app := sseApp(t, &sendErr)
	req := apptest.Req(fiber.MethodGet, "/orders/3/events?since=today", apptest.WithHeader(fiber.HeaderLastEventID, "6"))
	resp := apptest.ExpectBody(t, app, req, fiber.StatusOK, ":\n\n"+
		"event: status\ndata: {\"state\":\"packed\"}\n\n"+
		"id: 7\nevent: shipped\ndata: {\"carrier\":\"post\"}\n\n"+
		"event: note\ndata: since today 6\n\n")
	require.Equal(t, fiber.MIMETextEventStream, resp.Header.Get(fiber.HeaderContentType))
	require.ErrorIs(t, sendErr, ErrUnknownEvent)
	require.ErrorContains(t, sendErr, "int")
	require.ErrorIs(t, (&SSESender{}).Send(nil), ErrUnknownEvent)
}

func Test_OpenAPI_TypedSSEReadsTheRequestBeforeTheStream(t *testing.T) {
	t.Parallel()
	var sendErr error
	app := sseApp(t, &sendErr)
	resp := apptest.Expect(t, app, "/orders/3/events?admin=1", fiber.StatusBadRequest)
	require.Equal(t, "application/problem+json", resp.Header.Get(fiber.HeaderContentType), "an answer, not a stream")
	apptest.Expect(t, app, "/orders/x/events", fiber.StatusBadRequest)
}

func Test_OpenAPI_TypedSSEDocumentsItsEvents(t *testing.T) {
	t.Parallel()
	var sendErr error
	for _, version := range []string{"3.1.0", "3.2.0"} {
		spec := modelSpec(t, sseApp(t, &sendErr), Config{OpenAPIVersion: version})
		op := modelOperation(t, spec, "/orders/{id}/events", "get")
		require.Contains(t, chainParams(t, op), "path:id")
		require.Contains(t, chainParams(t, op), "query:since")
		require.Contains(t, chainResponses(t, op), "400", "WithStrict")
		media := requireMap(t, requireMap(t, rfResp(t, spec, "/orders/{id}/events", "get", "200")["content"])[fiber.MIMETextEventStream])
		var item map[string]any
		if version == "3.2.0" {
			item = requireMap(t, media["itemSchema"])
		} else {
			item = requireMap(t, requireMap(t, media["schema"])["items"])
		}
		variants := requireSlice(t, item["oneOf"])
		require.Len(t, variants, 3)
		titles := make([]any, len(variants))
		for i, v := range variants {
			titles[i] = requireMap(t, v)["title"]
		}
		require.Equal(t, []any{"note", "shipped", "status"}, titles, "sorted by name")
		shipped := requireMap(t, requireMap(t, variants[1])["properties"])
		require.Equal(t, map[string]any{"type": "string", "enum": []any{"shipped"}}, shipped["event"])
		require.Equal(t, componentRef("orderShipment"), shipped["data"])
		require.Equal(t, map[string]any{"type": "string"}, requireMap(t, requireMap(t, variants[0])["properties"])["data"])
		require.Contains(t, modelSchemas(t, spec), "orderStatus")
	}
}

func Test_OpenAPI_TypedSSEWithOneEvent(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	TypedSSE(app, "/ticks", map[string]any{"tick": orderStatus{}}, func(_ fiber.Ctx, _ *Empty, send *SSESender) error {
		return send.Send(orderStatus{State: "1"})
	}, WithSSEConfig(sse.Config{DisableHeartbeat: true}), WithErrors(fiber.StatusServiceUnavailable))
	apptest.ExpectBody(t, app, "/ticks", fiber.StatusOK, ":\n\nevent: tick\ndata: {\"state\":\"1\"}\n\n")
	spec := modelSpec(t, app, Config{OpenAPIVersion: "3.2.0"})
	media := requireMap(t, requireMap(t, rfResp(t, spec, "/ticks", "get", "200")["content"])[fiber.MIMETextEventStream])
	require.Equal(t, "tick", requireMap(t, media["itemSchema"])["title"], "one event needs no oneOf")
	require.Contains(t, chainResponses(t, modelOperation(t, spec, "/ticks", "get")), "503")
}

func Test_OpenAPI_TypedSSERejectsWhatCannotStream(t *testing.T) {
	t.Parallel()
	handler := func(_ fiber.Ctx, _ *Empty, _ *SSESender) error { return nil }
	events := map[string]any{"tick": orderStatus{}}
	for want, register := range map[string]func(){
		"openapi: TypedSSE needs at least one event": func() { TypedSSE(fiber.New(), "/", map[string]any{}, handler) },
		`openapi: TypedSSE event name "" must be non-empty, without line breaks or surrounding spaces`: func() {
			TypedSSE(fiber.New(), "/", map[string]any{"": orderStatus{}}, handler)
		},
		`openapi: TypedSSE event name "a\nb" must be non-empty, without line breaks or surrounding spaces`: func() {
			TypedSSE(fiber.New(), "/", map[string]any{"a\nb": orderStatus{}}, handler)
		},
		"openapi: TypedSSE event tick needs a value of the type of its data": func() {
			TypedSSE(fiber.New(), "/", map[string]any{"tick": nil}, handler)
		},
		"openapi: TypedSSE events a and b have the same data type openapi.orderStatus, so a sent value cannot name its event": func() {
			TypedSSE(fiber.New(), "/", map[string]any{"a": orderStatus{}, "b": &orderStatus{}}, handler)
		},
		"openapi: TypedSSE takes no WithStatus, WithProduces, WithResponseTransform or WithStrictBody, which shape a response or a body": func() {
			TypedSSE(fiber.New(), "/", events, handler, WithStatus(fiber.StatusCreated))
		},
	} {
		require.PanicsWithValue(t, want, register)
	}
}

// sseSelfPointer never reaches a value.
type sseSelfPointer *sseSelfPointer

// pointerEncoded encodes itself only through a pointer receiver.
type pointerEncoded struct {
	V int
}

func (*pointerEncoded) MarshalJSON() ([]byte, error) { return []byte(`"ptr"`), nil } //nolint:revive // the pointer receiver is the case under test

func Test_OpenAPI_TypedSSEPointerData(t *testing.T) {
	t.Parallel()
	require.PanicsWithValue(t, "openapi: TypedSSE event loop has a pointer type that never reaches a value: openapi.sseSelfPointer", func() {
		TypedSSE(fiber.New(), "/", map[string]any{"loop": sseSelfPointer(nil)}, func(_ fiber.Ctx, _ *Empty, _ *SSESender) error { return nil })
	})
	app := fiber.New()
	TypedSSE(app, "/", map[string]any{"encoded": pointerEncoded{}}, func(_ fiber.Ctx, _ *Empty, send *SSESender) error {
		value := &pointerEncoded{V: 1}
		if err := send.Send(value); err != nil {
			return err
		}
		return send.Send(&value)
	}, WithSSEConfig(sse.Config{DisableHeartbeat: true}))
	apptest.ExpectBody(t, app, "/", fiber.StatusOK, ":\n\nevent: encoded\ndata: \"ptr\"\n\nevent: encoded\ndata: \"ptr\"\n\n")
}

func Test_OpenAPI_TypedSSEEventsAsTheyAreSent(t *testing.T) {
	t.Parallel()
	require.PanicsWithValue(t, `openapi: TypedSSE event name " note" must be non-empty, without line breaks or surrounding spaces`, func() {
		TypedSSE(fiber.New(), "/", map[string]any{" note": "", "note": orderStatus{}}, func(_ fiber.Ctx, _ *Empty, _ *SSESender) error { return nil }) //nolint:gocritic // mapKey: the spaces are the case under test
	})
	app := fiber.New()
	TypedSSE(app, "/", map[string]any{"note": "", "raw": []byte(nil), "json": json.RawMessage(nil)}, func(_ fiber.Ctx, _ *Empty, send *SSESender) error {
		note, raw, doc := "ready", []byte("hi"), json.RawMessage(`{"a":1}`)
		notePtr := &note
		var nilNote *string
		if err := send.Send(&nilNote); !errors.Is(err, ErrNilEventData) {
			return fmt.Errorf("a nil pointer at any depth sends nothing, got %w", err)
		}
		for _, data := range []any{&note, &notePtr, &raw, &doc} {
			if err := send.Send(data); err != nil {
				return err
			}
		}
		return nil
	}, WithSSEConfig(sse.Config{DisableHeartbeat: true}))
	apptest.ExpectBody(t, app, "/", fiber.StatusOK,
		":\n\nevent: note\ndata: ready\n\nevent: note\ndata: ready\n\nevent: raw\ndata: hi\n\nevent: json\ndata: {\"a\":1}\n\n")
	spec := modelSpec(t, app, Config{OpenAPIVersion: "3.2.0"})
	media := requireMap(t, requireMap(t, rfResp(t, spec, "/", "get", "200")["content"])[fiber.MIMETextEventStream])
	data := map[string]any{}
	for _, variant := range requireSlice(t, requireMap(t, media["itemSchema"])["oneOf"]) {
		v := requireMap(t, variant)
		data[v["title"].(string)] = requireMap(t, v["properties"])["data"] //nolint:errcheck,forcetypeassert // titles are strings
	}
	require.Equal(t, map[string]any{"type": "string"}, data["raw"], "a byte slice is sent as its text, not base64")
	require.Equal(t, map[string]any{}, data["json"], "raw JSON is any JSON value")
	require.Equal(t, map[string]any{"type": "string"}, data["note"])
}

func Test_OpenAPI_NullableKeepsNullAndConstSatisfiable(t *testing.T) {
	t.Parallel()
	d31 := newDialect("3.1.0")
	require.Equal(t, map[string]any{"type": "null"}, d31.nullable(map[string]any{"type": "null"}), "no duplicate null")
	constant := map[string]any{"type": "string", "const": "x"}
	require.Equal(t, map[string]any{"anyOf": []any{constant, map[string]any{"type": "null"}}}, d31.nullable(constant))
	d30 := newDialect("3.0.3")
	wrapped := d30.nullable(constant)
	require.Len(t, wrapped["anyOf"], 2)
}

func Test_OpenAPI_TypedBodyReadsKeepRefusals(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	ok := func(_ fiber.Ctx, _ *plainBody) (*Empty, error) { return &Empty{}, nil }
	Typed(app, fiber.MethodPost, "/strict", ok, WithStrictBody())
	Typed(app, fiber.MethodPost, "/plain", ok)
	for _, path := range []string{"/strict", "/plain"} {
		req := rfJSONPost(path, `{"name":"a"}`)
		req.Header.Set(fiber.HeaderContentEncoding, "x-unknown")
		resp := apptest.Expect(t, app, req, fiber.StatusUnsupportedMediaType)
		require.NotEmpty(t, resp.Header.Get(fiber.HeaderAcceptEncoding), path)
	}
	apptest.ExpectBody(t, app, rfJSONPost("/strict", `{"name":"a"} {"name":"b"}`), fiber.StatusBadRequest, "Bad request: data after the JSON body")
	apptest.Expect(t, app, rfJSONPost("/strict", "{\"name\":\"a\"}\n \t"), fiber.StatusNoContent)
}

func Test_OpenAPI_TypedBodyReadsRefuseWhateverStatusCameBefore(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	// An earlier handler that sets 415 itself must not hide the refusal of the body's coding.
	app.Use(func(c fiber.Ctx) error { c.Status(fiber.StatusUnsupportedMediaType); return c.Next() })
	Typed(app, fiber.MethodPost, "/strict", func(_ fiber.Ctx, _ *plainBody) (*Empty, error) { return &Empty{}, nil }, WithStrictBody())
	req := rfJSONPost("/strict", `{"name":"a"}`)
	req.Header.Set(fiber.HeaderContentEncoding, "x-unknown")
	resp := apptest.Expect(t, app, req, fiber.StatusUnsupportedMediaType)
	require.NotEmpty(t, resp.Header.Get(fiber.HeaderAcceptEncoding))
	apptest.Expect(t, app, rfJSONPost("/strict", `{"name":"a"}`), fiber.StatusNoContent)
}

func Test_OpenAPI_TypedStreamedBodyKeepsTheBodyLimit(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{StreamRequestBody: true, BodyLimit: 64})
	ok := func(_ fiber.Ctx, _ *plainBody) (*Empty, error) { return &Empty{}, nil }
	Typed(app, fiber.MethodPost, "/strict", ok, WithStrictBody())
	Typed(app, fiber.MethodPost, "/plain", ok)
	small := `{"name":"a"}`
	large := `{"name":"` + strings.Repeat("a", 4096) + `"}`
	// Behind a middleware that wrote a response body, Ctx.Body no longer answers 413 itself: the limit still holds.
	written := app.Group("/written", func(c fiber.Ctx) error {
		c.Response().SetBodyString("partial")
		return c.Next()
	})
	Typed(written, fiber.MethodPost, "/strict", ok, WithStrictBody())
	for _, path := range []string{"/strict", "/plain", "/written/strict"} {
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
	for coding, status := range map[string]int{"x-unknown": fiber.StatusUnsupportedMediaType, "compress": fiber.StatusNotImplemented} {
		req := rfJSONPost("/written/strict", small)
		req.Header.Set(fiber.HeaderContentEncoding, coding)
		resp := apptest.Expect(t, app, req, status)
		require.NotEmpty(t, resp.Header.Get(fiber.HeaderAcceptEncoding), coding)
	}
	// A gzip body that decodes to nothing is a body on the wire: it fails as a malformed JSON body, not as none.
	var empty bytes.Buffer
	zw := gzip.NewWriter(&empty)
	require.NoError(t, zw.Close())
	req := rfJSONPost("/strict", empty.String())
	req.Header.Set(fiber.HeaderContentEncoding, "gzip")
	apptest.Expect(t, app, req, fiber.StatusBadRequest)
}

// OptionsOnly is embedded with a json tag of options only, which promotes its fields as an untagged embed does.
type OptionsOnly struct {
	Name string `json:"name"`
}

type embedsWithOptions struct {
	OptionsOnly `json:",omitzero"` //nolint:tagliatelle // an embed of options only is promoted: it has no JSON name
}

// LeftID and RightID each declare ID, under different JSON names, so both are fields of the body.
type LeftID struct {
	ID int `json:"left"`
}

type RightID struct {
	ID int `json:"right"`
}

type twoIDs struct {
	LeftID
	RightID
}

// TaggedName and PlainName both reach the JSON name Name at one depth; the tagged one wins, as in encoding/json.
type TaggedName struct {
	Name string `json:"Name"` //nolint:tagliatelle // the tag must spell PlainName's Go name to share its JSON name
}

type PlainName struct {
	Name string
}

type taggedWins struct {
	TaggedName
	PlainName
}

func Test_OpenAPI_TypedBodyPromotesFieldsAsEncodingJSON(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	for _, strict := range []bool{false, true} {
		var options []TypedOption
		prefix := "/plain"
		if strict {
			options, prefix = append(options, WithStrictBody()), "/strict"
		}
		Typed(app, fiber.MethodPost, prefix+"/options", func(_ fiber.Ctx, req *embedsWithOptions) (*userResponse, error) {
			return &userResponse{Echo: req.Name}, nil
		}, options...)
		Typed(app, fiber.MethodPost, prefix+"/ids", func(_ fiber.Ctx, req *twoIDs) (*userResponse, error) {
			return &userResponse{Echo: fmt.Sprint(req.LeftID.ID, req.RightID.ID)}, nil
		}, options...)
		Typed(app, fiber.MethodPost, prefix+"/tagged", func(_ fiber.Ctx, req *taggedWins) (*userResponse, error) {
			return &userResponse{Echo: req.TaggedName.Name + "|" + req.PlainName.Name}, nil
		}, options...)
		require.JSONEq(t, `{"echo":"a"}`, apptest.Body(t, apptest.Expect(t, app, rfJSONPost(prefix+"/options", `{"name":"a"}`), fiber.StatusOK)), prefix)
		require.JSONEq(t, `{"echo":"1 2"}`, apptest.Body(t, apptest.Expect(t, app, rfJSONPost(prefix+"/ids", `{"left":1,"right":2}`), fiber.StatusOK)), prefix)
		require.JSONEq(t, `{"echo":"x|"}`, apptest.Body(t, apptest.Expect(t, app, rfJSONPost(prefix+"/tagged", `{"Name":"x"}`), fiber.StatusOK)), prefix)
	}
}

// formOnly has two fields read only from a form body; json:"-" must not make them one JSON name.
type formOnly struct {
	A string `json:"-" form:"a"`
	B string `json:"-" form:"b"`
}

// EscapedID spells its json tag with an escape, which a renamed copy must keep reading as ",omitempty" on "ID".
type EscapedID struct {
	ID int `json:"\x2comitempty"` //nolint:tagliatelle // the JSON name must be the Go name, as the escape spells no name
}

// OtherID holds the field whose Go name ID the view keeps, under the JSON name "other".
type OtherID struct {
	ID int `json:"other"`
}

type escapedTwoIDs struct {
	OtherID
	EscapedID
}

func Test_OpenAPI_TypedBodyViewKeepsDecoderNames(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/form", func(_ fiber.Ctx, req *formOnly) (*userResponse, error) {
		return &userResponse{Echo: req.A + req.B}, nil
	})
	req := httptest.NewRequest(fiber.MethodPost, "/form", strings.NewReader("a=x&b=y"))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationForm)
	require.JSONEq(t, `{"echo":"xy"}`, apptest.Body(t, apptest.Expect(t, app, req, fiber.StatusOK)), "fields hidden from JSON are no JSON name")

	for _, strict := range []bool{false, true} {
		var options []TypedOption
		path := "/escaped"
		if strict {
			options, path = append(options, WithStrictBody()), "/escaped-strict"
		}
		Typed(app, fiber.MethodPost, path, func(_ fiber.Ctx, req *escapedTwoIDs) (*userResponse, error) {
			return &userResponse{Echo: fmt.Sprint(req.OtherID.ID, req.EscapedID.ID)}, nil
		}, options...)
		require.JSONEq(t, `{"echo":"1 5"}`, apptest.Body(t, apptest.Expect(t, app, rfJSONPost(path, `{"other":1,"ID":5}`), fiber.StatusOK)), path)
	}
}

// renamedCollides keeps a field whose Go name is the one a renamed copy of RightID.ID would otherwise take.
type renamedCollides struct {
	ID_1 int `json:"z"` //nolint:revive,staticcheck // the Go name a renamed view field would take
	LeftID
	RightID
}

func Test_OpenAPI_TypedBodyViewRenamesToAnUnusedName(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	require.NotPanics(t, func() {
		Typed(app, fiber.MethodPost, "/", func(_ fiber.Ctx, req *renamedCollides) (*userResponse, error) {
			return &userResponse{Echo: fmt.Sprint(req.ID_1, req.LeftID.ID, req.RightID.ID)}, nil
		})
	})
	require.JSONEq(t, `{"echo":"9 1 2"}`, apptest.Body(t, apptest.Expect(t, app, rfJSONPost("/", `{"z":9,"left":1,"right":2}`), fiber.StatusOK)))
}

func Test_OpenAPI_TypedReadsTheBodyAsTheBinder(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	ok := func(_ fiber.Ctx, _ *plainBody) (*Empty, error) { return &Empty{}, nil }
	Typed(app, fiber.MethodPost, "/strict", ok, WithStrictBody())

	// A structured syntax suffix is read from its last "+", as the binder reads it.
	apptest.Expect(t, app, strictPost("/strict", "application/did+ld+json", `{"name":"a"}`), fiber.StatusNoContent)
	apptest.Expect(t, app, strictPost("/strict", fiber.MIMEApplicationForm, "name=a"), fiber.StatusUnsupportedMediaType)

	// Behind a middleware that installed a response stream, a refused coding is still answered 415.
	streamed := app.Group("/streamed", func(c fiber.Ctx) error {
		c.Response().SetBodyStream(strings.NewReader("partial"), -1)
		return c.Next()
	})
	Typed(streamed, fiber.MethodPost, "/", ok, WithStrictBody())
	req := rfJSONPost("/streamed/", `{"name":"a"}`)
	req.Header.Set(fiber.HeaderContentEncoding, "x-unknown")
	resp := apptest.Expect(t, app, req, fiber.StatusUnsupportedMediaType)
	require.NotEmpty(t, resp.Header.Get(fiber.HeaderAcceptEncoding))

	// The binder's validation setting a middleware chose holds after the typed route binds.
	skipping := app.Group("/skipping", func(c fiber.Ctx) error {
		c.Bind().SkipValidation(true)
		return c.Next()
	})
	Typed(skipping, fiber.MethodPost, "/", func(c fiber.Ctx, _ *plainBody) (*userResponse, error) {
		return &userResponse{Echo: strconv.FormatBool(c.Bind().ValidationSkipped())}, nil
	})
	require.JSONEq(t, `{"echo":"true"}`, apptest.Body(t, apptest.Expect(t, app, rfJSONPost("/skipping/", `{"name":"a"}`), fiber.StatusOK)))
}

func Test_OpenAPI_TypedHiddenFieldIsStillBound(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/t", func(_ fiber.Ctx, req *hiddenTenant) (*hiddenTenant, error) { return req, nil })
	require.NotContains(t, chainParams(t, modelOperation(t, modelSpec(t, app), "/t", "post")), "header:X-Tenant")
	req := rfJSONPost("/t", `{"name":"a"}`)
	req.Header.Set("X-Tenant", "acme")
	require.JSONEq(t, `{"tenant":"acme","name":"a"}`, apptest.Body(t, apptest.Expect(t, app, req, fiber.StatusOK)))
}

// HiddenScope is embedded under openapi:"-" by hiddenScopeRequest: the binders fill its field, and no document
// names it.
type HiddenScope struct {
	Secret string `query:"secret_inner_q" validate:"required"`
}

type hiddenScopeRequest struct {
	HiddenScope `openapi:"-"`
	Name        string `query:"name"`
}

func Test_OpenAPI_HiddenEmbedLeavesEveryParameterList(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	Doc(app.Get("/params", listUsers)).Params(ParamInQuery, hiddenScopeRequest{})
	Typed(app, fiber.MethodGet, "/typed", func(_ fiber.Ctx, req *hiddenScopeRequest) (*userResponse, error) {
		return &userResponse{Echo: req.Secret + "," + req.Name}, nil
	}, WithStrict())
	app.Get("/learned", func(c fiber.Ctx) error { var req hiddenScopeRequest; return c.Bind().All(&req) })
	app.Use(New())
	// Still bound, and accepted by a strict route, which takes the query names it allows from what it binds.
	apptest.ExpectBody(t, app, "/typed?secret_inner_q=s&name=n", fiber.StatusOK, `{"echo":"s,n"}`)
	apptest.Expect(t, app, "/learned?secret_inner_q=s&name=n", fiber.StatusOK)
	spec := mountedSpec(t, app)
	for _, path := range []string{"/params", "/typed", "/learned"} {
		params := chainParams(t, modelOperation(t, spec, path, "get"))
		require.NotContains(t, params, "query:secret_inner_q", path)
		require.Contains(t, params, "query:name", path)
	}
}

type nestedHiddenAccount struct {
	Name    string `json:"name" form:"name" xml:"Name"`
	Alias   string `json:"-" form:"alias"`
	IsAdmin bool   `json:"-"`
}

type nestedHiddenRequest struct {
	Account nestedHiddenAccount `json:"account" form:"account" xml:"Account"`
	IsAdmin bool                `json:"-"`
}

type recursiveHiddenNode struct {
	Next    *recursiveHiddenNode `json:"next" form:"next" xml:"Next"`
	Name    string               `json:"name" form:"name" xml:"Name"`
	IsAdmin bool                 `json:"-"`
}

type sealedEmbed struct {
	Label string `json:"label" form:"label" xml:"Label"`
}

func (sealedEmbed) sealed() {}

type nestedSealedEmbed struct {
	Name string `json:"name" form:"name" xml:"Name"`
	sealedEmbed
	IsAdmin bool `json:"-"`
}

type nestedSealedEmbedRequest struct {
	Account nestedSealedEmbed `json:"account" form:"account" xml:"Account"`
}

type pointerShapedMeta struct {
	Meta map[string]string `json:"meta"`
}

type nestedPointerShaped struct {
	pointerShapedMeta
	Name    string `json:"name" form:"name"`
	IsAdmin bool   `json:"-"`
}

type nestedPointerShapedRequest struct {
	Account nestedPointerShaped `json:"account" form:"account"`
}

type unexportedHiddenEmbed struct {
	Role    string
	IsAdmin bool `json:"-"`
}

type nestedUnexportedHidden struct {
	Name                  string `json:"name" form:"name" xml:"Name"`
	unexportedHiddenEmbed `json:"-"`
}

type nestedUnexportedHiddenRequest struct {
	Account nestedUnexportedHidden `json:"account" form:"account" xml:"Account"`
}

type customJSONShape struct {
	Kind   string  `json:"kind"`
	Radius float64 `json:"-"`
}

func (s *customJSONShape) UnmarshalJSON(data []byte) error {
	var raw struct {
		Kind string  `json:"kind"`
		R    float64 `json:"r"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("unmarshal customJSONShape: %w", err)
	}
	s.Kind = raw.Kind
	s.Radius = raw.R
	return nil
}

type nestedCustomJSONRequest struct {
	Shape customJSONShape `json:"shape" xml:"Shape"`
}

type rootCustomJSONRequest struct {
	Account nestedHiddenAccount `json:"account" xml:"Account"`
}

func (r *rootCustomJSONRequest) UnmarshalJSON(data []byte) error {
	type alias rootCustomJSONRequest
	var raw alias
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("unmarshal rootCustomJSONRequest: %w", err)
	}
	*r = rootCustomJSONRequest(raw)
	return nil
}

type customXMLAccount struct {
	Name    string `json:"name" xml:"Name"`
	IsAdmin bool   `json:"-"`
}

func (a *customXMLAccount) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	var raw struct {
		Legacy string `xml:"Legacy"`
	}
	if err := d.DecodeElement(&raw, &start); err != nil {
		return fmt.Errorf("unmarshal customXMLAccount: %w", err)
	}
	a.Name = raw.Legacy
	return nil
}

type nestedCustomXMLRequest struct {
	Account customXMLAccount `json:"account" xml:"Account"`
}

type xmlHiddenLeaf struct {
	Name    string `xml:"Name" form:"name"`
	IsAdmin bool   `json:"-"`
}

type xmlHiddenSchemaRequest struct {
	Account xmlHiddenLeaf `json:"-" xml:"Account"`
}

type formHiddenSchemaRequest struct {
	Account xmlHiddenLeaf `json:"-" form:"account"`
}

type pointWithHiddenCache struct {
	Cache string `json:"-"`
	X     int
	Y     int
}

type nestedPointRequest struct {
	Name  string               `json:"name" form:"name"`
	Point pointWithHiddenCache `json:"point" form:"point"`
}

type taggedHiddenMeta struct {
	Label   string `form:"label" xml:"Label"`
	IsAdmin bool   `json:"-"`
}

type taggedHiddenEmbed struct {
	Name             string `form:"name" xml:"Name"`
	taggedHiddenMeta `json:"-" form:"meta" xml:"Meta"`
}

type taggedHiddenEmbedRequest struct {
	Account taggedHiddenEmbed `form:"account" xml:"Account"`
}

type rootTextRequest struct {
	Account nestedHiddenAccount `form:"account"`
}

func (*rootTextRequest) UnmarshalJSON([]byte) error { return nil }
func (*rootTextRequest) UnmarshalText([]byte) error { return nil }

type binaryHidden struct {
	Name    string `msgpack:"name"`
	IsAdmin bool   `json:"-"`
}

func (*binaryHidden) UnmarshalBinary([]byte) error { return nil }

type binaryHiddenRequest struct {
	Account binaryHidden `msgpack:"account"`
}

func Test_OpenAPI_NestedJSONDashFieldNotSetByBody(t *testing.T) {
	t.Parallel()
	sealedEmbed{}.sealed()
	app := fiber.New(fiber.Config{MsgPackEncoder: msgpack.Marshal, MsgPackDecoder: msgpack.Unmarshal})
	Typed(app, fiber.MethodPost, "/account", func(_ fiber.Ctx, req *nestedHiddenRequest) (*userResponse, error) {
		return &userResponse{
			Echo: fmt.Sprintf("%s|%s|%t|%t", req.Account.Name, req.Account.Alias, req.IsAdmin, req.Account.IsAdmin),
		}, nil
	})
	Typed(app, fiber.MethodPost, "/recursive", func(_ fiber.Ctx, req *recursiveHiddenNode) (*userResponse, error) {
		childName := ""
		childAdmin := false
		if req.Next != nil {
			childName = req.Next.Name
			childAdmin = req.Next.IsAdmin
		}
		return &userResponse{Echo: fmt.Sprintf("%s|%t|%s|%t", req.Name, req.IsAdmin, childName, childAdmin)}, nil
	})
	Typed(app, fiber.MethodPost, "/sealed", func(_ fiber.Ctx, req *nestedSealedEmbedRequest) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprintf("%s|%t", req.Account.Name, req.Account.IsAdmin)}, nil
	})
	Typed(app, fiber.MethodPost, "/ptr-shaped", func(_ fiber.Ctx, req *nestedPointerShapedRequest) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprintf("%s|%t", req.Account.Name, req.Account.IsAdmin)}, nil
	})
	Typed(app, fiber.MethodPost, "/unexported-embed", func(_ fiber.Ctx, req *nestedUnexportedHiddenRequest) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprintf("%s|%s|%t", req.Account.Name, req.Account.Role, req.Account.IsAdmin)}, nil
	})
	Typed(app, fiber.MethodPost, "/custom-json", func(_ fiber.Ctx, req *nestedCustomJSONRequest) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprintf("%s|%.1f", req.Shape.Kind, req.Shape.Radius)}, nil
	})
	Typed(app, fiber.MethodPost, "/root-custom-json", func(_ fiber.Ctx, req *rootCustomJSONRequest) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprintf("%s|%t", req.Account.Name, req.Account.IsAdmin)}, nil
	})
	Typed(app, fiber.MethodPost, "/custom-xml", func(_ fiber.Ctx, req *nestedCustomXMLRequest) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprintf("%s|%t", req.Account.Name, req.Account.IsAdmin)}, nil
	})
	Typed(app, fiber.MethodPost, "/tagged-embed", func(_ fiber.Ctx, req *taggedHiddenEmbedRequest) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprintf("%s|%s|%t", req.Account.Name, req.Account.Label, req.Account.IsAdmin)}, nil
	})
	Typed(app, fiber.MethodPost, "/root-text", func(_ fiber.Ctx, req *rootTextRequest) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprintf("%s|%t", req.Account.Name, req.Account.IsAdmin)}, nil
	})
	Typed(app, fiber.MethodPost, "/binary", func(_ fiber.Ctx, req *binaryHiddenRequest) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprintf("%s|%t", req.Account.Name, req.Account.IsAdmin)}, nil
	})
	Typed(app, fiber.MethodPost, "/xml-schema", func(_ fiber.Ctx, _ *xmlHiddenSchemaRequest) (*Empty, error) {
		return &Empty{}, nil
	})
	Typed(app, fiber.MethodPost, "/form-schema", func(_ fiber.Ctx, _ *formHiddenSchemaRequest) (*Empty, error) {
		return &Empty{}, nil
	})

	cases := []struct {
		name        string
		path        string
		contentType string
		body        string
		want        string
	}{
		{"json", "/account", fiber.MIMEApplicationJSON, `{"IsAdmin":true,"account":{"name":"alice","Alias":"a","IsAdmin":true}}`, `{"echo":"alice||false|false"}`},
		{"form", "/account", fiber.MIMEApplicationForm, "IsAdmin=true&account.name=alice&account.alias=a&account.IsAdmin=true", `{"echo":"alice|a|false|false"}`},
		{"xml", "/account", fiber.MIMEApplicationXML, `<nestedHiddenRequest><IsAdmin>true</IsAdmin><Account><Name>alice</Name><IsAdmin>true</IsAdmin></Account></nestedHiddenRequest>`, `{"echo":"alice||false|false"}`},
		{"recursive-form", "/recursive", fiber.MIMEApplicationForm, "name=root&IsAdmin=true&next.name=child&next.IsAdmin=true", `{"echo":"root|false|child|false"}`},
		{"recursive-xml", "/recursive", fiber.MIMEApplicationXML, `<recursiveHiddenNode><Name>root</Name><IsAdmin>true</IsAdmin><Next><Name>child</Name><IsAdmin>true</IsAdmin></Next></recursiveHiddenNode>`, `{"echo":"root|false|child|false"}`},
		{"sealed-form", "/sealed", fiber.MIMEApplicationForm, "account.name=alice&account.IsAdmin=true", `{"echo":"alice|false"}`},
		{"ptr-shaped-form", "/ptr-shaped", fiber.MIMEApplicationForm, "account.name=alice&account.IsAdmin=true", `{"echo":"alice|false"}`},
		{"unexported-embed-form", "/unexported-embed", fiber.MIMEApplicationForm, "account.name=alice&account.IsAdmin=true&account.Role=root", `{"echo":"alice||false"}`},
		{"unexported-embed-xml", "/unexported-embed", fiber.MIMEApplicationXML, `<nestedUnexportedHiddenRequest><Account><Name>alice</Name><IsAdmin>true</IsAdmin><Role>root</Role></Account></nestedUnexportedHiddenRequest>`, `{"echo":"alice||false"}`},
		{"custom-json-preserves-derived", "/custom-json", fiber.MIMEApplicationJSON, `{"shape":{"kind":"circle","r":2.5}}`, `{"echo":"circle|2.5"}`},
		{"custom-json-xml-clears-hidden", "/custom-json", fiber.MIMEApplicationXML, `<nestedCustomJSONRequest><Shape><Kind>circle</Kind><Radius>9.5</Radius></Shape></nestedCustomJSONRequest>`, `{"echo":"circle|0.0"}`},
		{"root-unmarshaler-xml-clears-hidden", "/root-custom-json", fiber.MIMEApplicationXML, `<rootCustomJSONRequest><Account><Name>alice</Name><IsAdmin>true</IsAdmin></Account></rootCustomJSONRequest>`, `{"echo":"alice|false"}`},
		{"tagged-embed-form", "/tagged-embed", fiber.MIMEApplicationForm, "account.name=alice&account.meta.label=l&account.meta.IsAdmin=true", `{"echo":"alice|l|false"}`},
		{"tagged-embed-xml", "/tagged-embed", fiber.MIMEApplicationXML, `<taggedHiddenEmbedRequest><Account><Name>alice</Name><IsAdmin>true</IsAdmin></Account></taggedHiddenEmbedRequest>`, `{"echo":"alice||false"}`},
		{"root-text-form", "/root-text", fiber.MIMEApplicationForm, "account.name=alice&account.IsAdmin=true", `{"echo":"alice|false"}`},
		{"binary-msgpack", "/binary", fiber.MIMEApplicationMsgPack, "\x81\xa7account\x82\xa4name\xa5alice\xa7IsAdmin\xc3", `{"echo":"alice|false"}`},
		{"custom-xml", "/custom-xml", fiber.MIMEApplicationXML, `<nestedCustomXMLRequest><Account><Legacy>alice</Legacy></Account></nestedCustomXMLRequest>`, `{"echo":"alice|false"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := apptest.Expect(t, app, strictPost(tc.path, tc.contentType, tc.body), fiber.StatusOK)
			require.JSONEq(t, tc.want, apptest.Body(t, res))
		})
	}

	// A nested type with only json:"-" fields keeps its named Go type so type-keyed binder converters keep matching.
	binding := newTypedBinding(reflect.TypeFor[nestedPointRequest](), fiber.MethodPost)
	pointField, ok := binding.body.typ.FieldByName("Point")
	require.True(t, ok)
	require.Equal(t, reflect.TypeFor[pointWithHiddenCache](), pointField.Type)

	// Form and XML request schemas omit nested json:"-" fields without a tag for that format.
	schemas := modelSchemas(t, modelSpec(t, app))
	for _, suffix := range []string{"_xml_typed", "_form_typed"} {
		props := requireMap(t, requireMap(t, schemas["xmlHiddenLeaf"+suffix])["properties"])
		require.NotContains(t, props, "IsAdmin", suffix)
	}

	// Cover slice, map, nested unexported embed, and decodesFormat branches directly.
	type deepInnerHidden struct {
		Secret string
	}
	type deepOuterHidden struct {
		deepInnerHidden
	}
	type hiddenCollections struct {
		ByKey           map[string]nestedHiddenAccount
		deepOuterHidden `json:"-"`
		Items           []nestedHiddenAccount
	}
	h := newHiddenJSONTypes(reflect.TypeFor[hiddenCollections]())
	val := hiddenCollections{
		Items:           []nestedHiddenAccount{{Name: "a", IsAdmin: true}},
		ByKey:           map[string]nestedHiddenAccount{"k": {Name: "b", IsAdmin: true}},
		deepOuterHidden: deepOuterHidden{deepInnerHidden: deepInnerHidden{Secret: "s"}},
	}
	h.clearIn(reflect.ValueOf(&val).Elem(), fiber.MIMEApplicationXML)
	require.False(t, val.Items[0].IsAdmin)
	require.Equal(t, "a", val.Items[0].Name)
	require.False(t, val.ByKey["k"].IsAdmin)
	require.Equal(t, "b", val.ByKey["k"].Name)
	require.Empty(t, val.Secret)

	require.False(t, decodesFormat(reflect.TypeFor[customJSONShape](), fiber.MIMEApplicationMsgPack))
	require.False(t, decodesFormat(reflect.TypeFor[customJSONShape](), "application/octet-stream"))
}

type plainHiddenForm struct {
	File  *multipart.FileHeader `json:"-"`
	Title string                `json:"title" form:"title"`
	Note  string                `json:"-"`
}

// Only Typed clears json:"-" fields. The binder fills them on any other route, so its document lists them.
func Test_OpenAPI_JSONDashFieldDocumentedOnPlainRoute(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Doc(app.Post("/plain", listUsers)).Accepts(plainHiddenForm{}, fiber.MIMEMultipartForm)
	Typed(app, fiber.MethodPost, "/typed", func(fiber.Ctx, *formHiddenSchemaRequest) (*Empty, error) { return &Empty{}, nil })
	props := requireMap(t, requireMap(t, modelSchemas(t, modelSpec(t, app))["plainHiddenForm_form"])["properties"])
	require.Contains(t, props, "File")
	require.Contains(t, props, "Note")
}

// pathAndBody declares ID for the path, for every body and for the other parameter locations.
type pathAndBody struct {
	Name string `json:"name" form:"name" xml:"name"`
	ID   int    `uri:"id" json:"id" form:"id" xml:"id" query:"id" header:"X-Id" cookie:"id"`
}

// defaultedPath gives the path parameter a default.
type defaultedPath struct {
	Name string `json:"name"`
	ID   int    `uri:"id,default:9" json:"id"`
}

// decodedPathAndBody is pathAndBody with a JSON decoder of its own, so the body is decoded straight into it.
type decodedPathAndBody struct{ pathAndBody }

func (r *decodedPathAndBody) UnmarshalJSON(data []byte) error {
	return json.Unmarshal(data, &r.pathAndBody) //nolint:wrapcheck // the decoder reports the error as its own
}

func Test_OpenAPI_TypedPathParameterWinsOverTheBody(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	echo := func(req *pathAndBody) *userResponse {
		return &userResponse{Echo: fmt.Sprintf("%d %s", req.ID, req.Name)}
	}
	handler := func(_ fiber.Ctx, req *pathAndBody) (*userResponse, error) { return echo(req), nil }
	for _, path := range []string{"/users/:id", "/cased/:ID", "/optional/:id?", "/none"} {
		Typed(app, fiber.MethodPost, path, handler)
	}
	Typed(app, fiber.MethodPost, "/strict/:id", handler, WithStrictBody())
	Typed(app, fiber.MethodPost, "/decoded/:id", func(_ fiber.Ctx, req *decodedPathAndBody) (*userResponse, error) {
		return echo(&req.pathAndBody), nil
	})
	for _, path := range []string{"/defaulted/:id", "/defaulted"} {
		Typed(app, fiber.MethodPost, path, func(_ fiber.Ctx, req *defaultedPath) (*userResponse, error) {
			return echo(&pathAndBody{Name: req.Name, ID: req.ID}), nil
		})
	}

	const jsonBody = `{"id":2,"name":"ann"}`
	tests := []struct{ name, target, contentType, body, want string }{
		{name: "json", target: "/users/1", contentType: fiber.MIMEApplicationJSON, body: jsonBody, want: "1 ann"},
		{name: "form", target: "/users/1", contentType: fiber.MIMEApplicationForm, body: "id=2&name=ann", want: "1 ann"},
		{name: "xml", target: "/users/1", contentType: fiber.MIMEApplicationXML, body: "<u><id>2</id><name>ann</name></u>", want: "1 ann"},
		{name: "strict", target: "/strict/1", contentType: fiber.MIMEApplicationJSON, body: jsonBody, want: "1 ann"},
		{name: "own decoder", target: "/decoded/1", contentType: fiber.MIMEApplicationJSON, body: jsonBody, want: "1 ann"},
		{name: "parameter in another case", target: "/cased/1", contentType: fiber.MIMEApplicationJSON, body: jsonBody, want: "1 ann"},
		{name: "zero value in the path", target: "/users/0", contentType: fiber.MIMEApplicationJSON, body: jsonBody, want: "0 ann"},
		{name: "zero value in the path and a query", target: "/users/0?id=3", contentType: fiber.MIMEApplicationJSON, body: jsonBody, want: "0 ann"},
		{name: "query without the parameter", target: "/none?id=3", contentType: fiber.MIMEApplicationJSON, body: `{"name":"ann"}`, want: "3 ann"},
		{name: "path over a default", target: "/defaulted/1", contentType: fiber.MIMEApplicationJSON, body: jsonBody, want: "1 ann"},
		{name: "body over a default", target: "/defaulted", contentType: fiber.MIMEApplicationJSON, body: jsonBody, want: "2 ann"},
		{name: "default of a field nothing sets", target: "/defaulted", contentType: fiber.MIMEApplicationJSON, body: `{"name":"ann"}`, want: "9 ann"},
		{name: "optional parameter left out", target: "/optional", contentType: fiber.MIMEApplicationJSON, body: jsonBody, want: "0 ann"},
		{name: "route without the parameter", target: "/none", contentType: fiber.MIMEApplicationJSON, body: jsonBody, want: "2 ann"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			apptest.ExpectBody(t, app, strictPost(tt.target, tt.contentType, tt.body), fiber.StatusOK, `{"echo":"`+tt.want+`"}`)
		})
	}
	req := strictPost("/users/0", "", "")
	req.Header.Set("X-Id", "4")
	req.Header.Set(fiber.HeaderCookie, "id=5")
	apptest.ExpectBody(t, app, req, fiber.StatusOK, `{"echo":"0 "}`)
}

func Test_OpenAPI_TypedValidationErrorNamesThePathThatWon(t *testing.T) {
	t.Parallel()
	errs := fakeValidationErrors{fakeFieldError{namespace: "pathAndBody.ID", field: "ID", tag: "gte", param: "5"}}
	app := fiber.New(fiber.Config{StructValidator: fixedValidator{err: errs}, ErrorHandler: ProblemErrorHandler})
	Typed(app, fiber.MethodPost, "/users/:id", func(_ fiber.Ctx, _ *pathAndBody) (*Empty, error) { return &Empty{}, nil })
	resp := apptest.Expect(t, app, rfJSONPost("/users/1", `{"id":2}`), fiber.StatusBadRequest)
	require.Contains(t, apptest.Body(t, resp), `"in":"path"`)
}

// PageBy and SortBy each declare By under a key of its own, so both are parameters.
type PageBy struct {
	By string `uri:"page_by" query:"page_by" header:"X-Page-By" cookie:"page_by"`
}

type SortBy struct {
	By string `uri:"sort_by" query:"sort_by" header:"X-Sort-By" cookie:"sort_by"`
}

type twoBys struct {
	PageBy
	SortBy
}

// RefID and OptionsID declare ID under the key ref_id and, with a tag of options only, under its Go name.
type RefID struct {
	ID string `query:"ref_id"`
}

type OptionsID struct {
	ID string `query:",required"`
}

type outerAndRefID struct {
	ID string `query:"id"`
	RefID
}

type refAndOptionsID struct {
	RefID
	OptionsID
}

func Test_OpenAPI_TypedBindsParametersThatShareAGoName(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	bys := func(_ fiber.Ctx, req *twoBys) (*userResponse, error) {
		return &userResponse{Echo: req.PageBy.By + "|" + req.SortBy.By}, nil
	}
	Typed(app, fiber.MethodGet, "/by", bys)
	Typed(app, fiber.MethodGet, "/by/:page_by/:sort_by", bys)
	Typed(app, fiber.MethodGet, "/strict", bys, WithStrict())
	Typed(app, fiber.MethodGet, "/outer", func(_ fiber.Ctx, req *outerAndRefID) (*userResponse, error) {
		return &userResponse{Echo: req.ID + "|" + req.RefID.ID}, nil
	})
	Typed(app, fiber.MethodGet, "/options", func(_ fiber.Ctx, req *refAndOptionsID) (*userResponse, error) {
		return &userResponse{Echo: req.OptionsID.ID + "|" + req.RefID.ID}, nil
	}, WithStrict())
	spec := modelSpec(t, app)

	tests := []struct {
		name, target, route string
		headers             []apptest.Option
		documented          []string
	}{
		{name: "query", target: "/by?page_by=a&sort_by=b", route: "/by", documented: []string{"query:page_by", "query:sort_by"}},
		{name: "header", target: "/by", headers: []apptest.Option{apptest.WithHeader("X-Page-By", "a"), apptest.WithHeader("X-Sort-By", "b")}, route: "/by", documented: []string{"header:X-Page-By", "header:X-Sort-By"}},
		{name: "cookie", target: "/by", headers: []apptest.Option{apptest.WithHeader(fiber.HeaderCookie, "page_by=a; sort_by=b")}, route: "/by", documented: []string{"cookie:page_by", "cookie:sort_by"}},
		{name: "path", target: "/by/a/b", route: "/by/{page_by}/{sort_by}", documented: []string{"path:page_by", "path:sort_by"}},
		{name: "strict query", target: "/strict?page_by=a&sort_by=b", route: "/strict", documented: []string{"query:page_by", "query:sort_by"}},
		{name: "embedded under an outer field", target: "/outer?id=a&ref_id=b", route: "/outer", documented: []string{"query:id", "query:ref_id"}},
		{name: "tag of options only", target: "/options?ID=a&ref_id=b", route: "/options", documented: []string{"query:ID", "query:ref_id"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			apptest.ExpectBody(t, app, apptest.Req(fiber.MethodGet, tt.target, tt.headers...), fiber.StatusOK, `{"echo":"a|b"}`)
			params := chainParams(t, modelOperation(t, spec, tt.route, "get"))
			for _, name := range tt.documented {
				require.Contains(t, params, name)
			}
		})
	}
}

// LeftBy and RightBy each declare By, one name for JSON, under names of their own for a form and for XML.
type LeftBy struct {
	By string `form:"left" xml:"left"`
}

type RightBy struct {
	By string `form:"right" xml:"right"`
}

type namedBys struct {
	LeftBy
	RightBy
	Name string `json:"name" form:"name" xml:"name"`
}

// DashLeft and DashRight hide By from JSON and name it only for a form, so XML has one name for both.
type DashLeft struct {
	By string `json:"-" form:"left"`
}

type DashRight struct {
	By string `json:"-" form:"right"`
}

type dashedBys struct {
	DashLeft
	DashRight
	Name string `json:"name" form:"name" xml:"name"`
}

// DeepBy declares By under the JSON name of the struct that embeds it, which JSON fills instead.
type DeepBy struct {
	By string `json:"by" form:"right" xml:"right"`
}

type shadowedBy struct {
	By string `json:"by" form:"left" xml:"left"`
	DeepBy
	Name string `json:"name" form:"name" xml:"name"`
}

func Test_OpenAPI_TypedBodyBindsFieldsThatShareAJSONName(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	echo := func(left, right, name string) (*userResponse, error) {
		return &userResponse{Echo: left + "|" + right + "|" + name}, nil
	}
	Typed(app, fiber.MethodPost, "/named", func(_ fiber.Ctx, req *namedBys) (*userResponse, error) {
		return echo(req.LeftBy.By, req.RightBy.By, req.Name)
	})
	Typed(app, fiber.MethodPost, "/dashed", func(_ fiber.Ctx, req *dashedBys) (*userResponse, error) {
		return echo(req.DashLeft.By, req.DashRight.By, req.Name)
	})
	shadowed := func(_ fiber.Ctx, req *shadowedBy) (*userResponse, error) {
		return echo(req.By, req.DeepBy.By, req.Name)
	}
	Typed(app, fiber.MethodPost, "/shadowed", shadowed)
	Typed(app, fiber.MethodPost, "/shadowed-strict", shadowed, WithStrictBody())

	const (
		formBody = "left=a&right=b&name=n"
		xmlBody  = "<r><left>a</left><right>b</right><name>n</name></r>"
	)
	tests := []struct{ name, target, contentType, body, want string }{
		{name: "form", target: "/named", contentType: fiber.MIMEApplicationForm, body: formBody, want: "a|b|n"},
		{name: "xml", target: "/named", contentType: fiber.MIMEApplicationXML, body: xmlBody, want: "a|b|n"},
		{name: "json fills neither of one name", target: "/named", contentType: fiber.MIMEApplicationJSON, body: `{"By":"x","name":"n"}`, want: "||n"},
		{name: "form of fields hidden from json", target: "/dashed", contentType: fiber.MIMEApplicationForm, body: formBody, want: "a|b|n"},
		{name: "json fills no hidden field", target: "/dashed", contentType: fiber.MIMEApplicationJSON, body: `{"By":"x","name":"n"}`, want: "||n"},
		{name: "xml fills neither of one name", target: "/dashed", contentType: fiber.MIMEApplicationXML, body: "<r><By>x</By><name>n</name></r>", want: "||n"},
		{name: "form of a shadowed field", target: "/shadowed", contentType: fiber.MIMEApplicationForm, body: formBody, want: "a|b|n"},
		{name: "xml of a shadowed field", target: "/shadowed", contentType: fiber.MIMEApplicationXML, body: xmlBody, want: "a|b|n"},
		{name: "json fills the shallower field", target: "/shadowed", contentType: fiber.MIMEApplicationJSON, body: `{"by":"x","name":"n"}`, want: "x||n"},
		{name: "strict json", target: "/shadowed-strict", contentType: fiber.MIMEApplicationJSON, body: `{"by":"x","name":"n"}`, want: "x||n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			apptest.ExpectBody(t, app, strictPost(tt.target, tt.contentType, tt.body), fiber.StatusOK, `{"echo":"`+tt.want+`"}`)
		})
	}
}

// selfNamed names itself in XML, whatever field holds it.
type selfNamed struct {
	XMLName xml.Name `json:"-" xml:"item"`
	Value   string   `json:"value" xml:",chardata"`
}

type TaggedItem struct {
	Item string `form:"left" xml:"left"`
	Text string `form:"left_text" xml:"text"`
}

// SelfNamedItem holds an Item whose type names it, and a Text that is the content of the element itself.
type SelfNamedItem struct {
	Text string    `form:"right_text" xml:",chardata"`
	Item selfNamed `form:"-"`
}

type selfNamedItems struct {
	TaggedItem
	SelfNamedItem
}

// DeepX declares Inner under the XML name of the struct that embeds it, which XML fills instead.
type DeepX struct {
	Inner string `json:"inner" xml:"x"`
}

type takenXMLName struct {
	Outer string `json:"outer" xml:"x"`
	DeepX
}

// xmlParts share the name x with fields of XMLParts that XML tells apart: an attribute, another element of a wrapper and
// the text. It also takes the element that holds Hidden.
type xmlParts struct {
	Element string `json:"element" xml:"x"`
	First   string `json:"first" xml:"list>first"`
	Text    string `json:"named" xml:"Text"`
	Taken   string `json:"taken" xml:"taken"`
	Inner   string `json:"inner" xml:"wrap>inner"`
	XMLParts
	Tags []string `json:"tags" xml:">tag"`
}

type XMLParts struct {
	Attribute string   `json:"attribute" xml:"x,attr"`
	Second    string   `json:"second" xml:"list>second"`
	Text      string   `json:"content" xml:",chardata"`
	Hidden    string   `json:"hidden" xml:"taken>hidden"`
	Wrap      string   `json:"wrap" xml:"wrap"`
	Labels    []string `json:"labels" xml:">tag"`
}

// overXMLParts reads an element inside the one that LeftPart and RightPart each read, so XML fills neither of them.
type overXMLParts struct {
	Item string `json:"item" xml:"Part>item"`
	LeftPart
	RightPart
}

type LeftPart struct {
	Part string `json:"left"`
}

type RightPart struct {
	Part string `json:"right"`
}

// overlappingParts declares elements that overlap side by side, which encoding/xml refuses.
type overlappingParts struct {
	Part string `json:"part" xml:"part"`
	Item string `json:"item" xml:"part>item"`
}

// LeftRoot and RightRoot each name the element they are read from. A struct that embeds both takes neither name.
type LeftRoot struct {
	XMLName xml.Name `json:"-" xml:"left_root"`
	Left    string   `json:"left" xml:"left"`
}

type RightRoot struct {
	XMLName xml.Name `json:"-" xml:"right_root"`
	Right   string   `json:"right" xml:"right"`
}

type twoRoots struct {
	LeftRoot
	RightRoot
}

func Test_OpenAPI_TypedXMLBodyNames(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	echo := func(parts ...string) (*userResponse, error) {
		return &userResponse{Echo: strings.Join(parts, "|")}, nil
	}
	Typed(app, fiber.MethodPost, "/self-named", func(_ fiber.Ctx, req *selfNamedItems) (*userResponse, error) {
		return echo(req.TaggedItem.Item, req.TaggedItem.Text, req.SelfNamedItem.Item.Value, req.SelfNamedItem.Text)
	})
	Typed(app, fiber.MethodPost, "/taken", func(_ fiber.Ctx, req *takenXMLName) (*userResponse, error) { return echo(req.Outer, req.Inner) })
	Typed(app, fiber.MethodPost, "/parts", func(_ fiber.Ctx, req *xmlParts) (*userResponse, error) {
		return echo(
			req.Element, req.First, req.Text, req.Taken, req.Inner, strings.Join(req.Tags, "+"),
			req.Attribute, req.Second, req.XMLParts.Text, req.Hidden, req.Wrap, strings.Join(req.Labels, "+"),
		)
	})
	Typed(app, fiber.MethodPost, "/over", func(_ fiber.Ctx, req *overXMLParts) (*userResponse, error) {
		return echo(req.Item, req.LeftPart.Part, req.RightPart.Part)
	})
	Typed(app, fiber.MethodPost, "/overlapping", func(_ fiber.Ctx, _ *overlappingParts) (*Empty, error) { return &Empty{}, nil })
	Typed(app, fiber.MethodPost, "/roots", func(_ fiber.Ctx, req *twoRoots) (*userResponse, error) { return echo(req.Left, req.Right) })

	tests := []struct{ name, target, body, want string }{
		// Any name in the tag of the text, or of an item whose type names it, would fail every XML body.
		{name: "fields that name themselves", target: "/self-named", body: "<r>free<left>a</left><text>b</text><item>c</item></r>", want: "a|b|c|free"},
		{name: "name a shallower field takes", target: "/taken", body: "<r><x>a</x></r>", want: "a|"},
		{
			name: "names of an attribute, a wrapped element and the text", target: "/parts",
			body: `<r x="a">c<x>e</x><list><first>1</first><second>2</second></list><Text>t</Text><taken>w</taken>` +
				`<wrap><inner>i</inner></wrap><Tags><tag>g</tag><tag>h</tag></Tags><Labels><tag>l</tag></Labels></r>`,
			want: "e|1|t|w|i|g+h|a|2|c|||l",
		},
		{name: "element inside that of two deeper fields", target: "/over", body: "<r><Part><item>i</item></Part></r>", want: "i||"},
		{name: "two embedded element names", target: "/roots", body: "<r><left>a</left><right>b</right></r>", want: "a|b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			apptest.ExpectBody(t, app, strictPost(tt.target, fiber.MIMEApplicationXML, tt.body), fiber.StatusOK, `{"echo":"`+tt.want+`"}`)
		})
	}
	const overlapping = "<r><part><item>i</item></part></r>"
	apptest.Expect(t, app, strictPost("/overlapping", fiber.MIMEApplicationXML, overlapping), fiber.StatusBadRequest)
	require.Error(t, xml.Unmarshal([]byte(overlapping), &overlappingParts{}))
}

// sameNames declares three fields side by side that a form reads under one name, in any case, and an XML body two.
type sameNames struct {
	Name  string `json:"name"`
	Exact string `json:"exact" form:"Name" xml:"Name"`
	Lower string `json:"lower" form:"name"`
}

// sharedGoName embeds two fields called Name. JSON reads only the one of RightName, as Clash takes the JSON name of the
// other, which a form reads. Size takes the names both have in CBOR and MessagePack.
type sharedGoName struct {
	LeftName
	RightName
	Clash string `json:"clash" form:"other"`
	Size  string `json:"size" cbor:"width" msgpack:"width"`
}

type LeftName struct {
	Name  string `json:"clash" form:"left"`
	Width string `json:"size" form:"width" cbor:"width" msgpack:"width"`
	Late  string `json:"late" form:"left"`
}

type RightName struct {
	Name string `json:"right"`
}

// twoGoNames embeds two fields called Name that JSON reads. MessagePack cannot tell which of the others takes a tag.
type twoGoNames struct {
	RightName
	OtherName
	First  string `json:"first" msgpack:"tag"`
	Second string `json:"second" msgpack:"tag"`
}

type OtherName struct {
	Name string `json:"other"`
}

// binaryNames has two CBOR keys written 1, a text and an integer, and two fields that share the Go name of a third in
// MessagePack.
type binaryNames struct {
	IntegerKey
	Text   string `json:"text" cbor:"1"` //nolint:revive // a text key of digits, beside the integer key
	Name   string `json:"name"`
	First  string `json:"first" msgpack:"Name"`
	Second string `json:"second" msgpack:"Name"`
}

type IntegerKey struct {
	Integer string `json:"integer" cbor:"1,keyasint"`
}

func Test_OpenAPI_TypedBodySharedNames(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{
		CBOREncoder: cbor.Marshal, CBORDecoder: cbor.Unmarshal, MsgPackEncoder: msgpack.Marshal, MsgPackDecoder: msgpack.Unmarshal,
	})
	echo := func(parts ...string) (*userResponse, error) {
		return &userResponse{Echo: strings.Join(parts, "|")}, nil
	}
	Typed(app, fiber.MethodPost, "/same", func(_ fiber.Ctx, req *sameNames) (*sameNames, error) { return req, nil })
	Typed(app, fiber.MethodPost, "/shared", func(_ fiber.Ctx, req *sharedGoName) (*userResponse, error) {
		return echo(req.LeftName.Name, req.Width, req.Late, req.Clash, req.RightName.Name, req.Size)
	})
	Typed(app, fiber.MethodPost, "/two", func(_ fiber.Ctx, req *twoGoNames) (*userResponse, error) {
		return echo(req.RightName.Name, req.OtherName.Name, req.First, req.Second)
	})
	Typed(app, fiber.MethodPost, "/binary", func(_ fiber.Ctx, req *binaryNames) (*userResponse, error) {
		return echo(req.Integer, req.Text, req.Name, req.First, req.Second)
	})

	// The form binder reads the first of several fields with a name, whether a tag names it or not, in any case.
	first := `{"name":"a","exact":"","lower":""}`
	apptest.ExpectBody(t, app, strictPost("/same", fiber.MIMEApplicationForm, "Name=a"), fiber.StatusOK, first)
	bound, err := bindFrom[sameNames](t, "form", "Name", "a")
	require.NoError(t, err)
	require.Equal(t, sameNames{Name: "a"}, bound)
	// encoding/xml refuses them.
	const element = "<r><Name>a</Name></r>"
	apptest.Expect(t, app, strictPost("/same", fiber.MIMEApplicationXML, element), fiber.StatusBadRequest)
	var target any = &sameNames{}
	require.Error(t, xml.Unmarshal([]byte(element), target))

	// A field that only a form reads takes no name from the others.
	names := map[string]string{"Name": "a", "Name_1": "b", "Clash": "c", "clash": "c", "right": "a", "width": "d", "tag": "e", "other": "f"}
	packed, err := msgpack.Marshal(names)
	require.NoError(t, err)
	binary, err := cbor.Marshal(names)
	require.NoError(t, err)
	keys, err := cbor.Marshal(map[any]string{1: "a", "1": "b", "name": "c"})
	require.NoError(t, err)
	for _, tc := range []struct{ path, mediaType, body, want string }{
		{path: "/shared", mediaType: fiber.MIMEApplicationMsgPack, body: string(packed), want: "|||c|a|d"},
		{path: "/shared", mediaType: fiber.MIMEApplicationCBOR, body: string(binary), want: "|||c|a|d"},
		{path: "/shared", mediaType: fiber.MIMEApplicationForm, body: "left=a&width=b&other=c&name=d&size=e", want: "a|b||c|d|e"},
		{path: "/two", mediaType: fiber.MIMEApplicationMsgPack, body: string(packed), want: "a|||"},
		{path: "/two", mediaType: fiber.MIMEApplicationCBOR, body: string(binary), want: "a|f||"},
		{path: "/binary", mediaType: fiber.MIMEApplicationCBOR, body: string(keys), want: "a|b|c||"},
		{path: "/binary", mediaType: fiber.MIMEApplicationMsgPack, body: string(packed), want: "||||"},
	} {
		apptest.ExpectBody(t, app, strictPost(tc.path, tc.mediaType, tc.body), fiber.StatusOK, `{"echo":"`+tc.want+`"}`)
	}
}

func Test_BinaryFieldNames(t *testing.T) {
	t.Parallel()
	for tag, want := range map[reflect.StructTag]struct{ cbor, msgpack viewName }{
		"":                               {cbor: viewName{name: "ID"}, msgpack: viewName{name: "ID"}},
		`json:"id"`:                      {cbor: viewName{name: "id", tagged: true}, msgpack: viewName{name: "ID"}},
		`json:"-"`:                       {msgpack: viewName{name: "ID"}},
		`cbor:"1" msgpack:"n"`:           {cbor: viewName{name: "1", tagged: true}, msgpack: viewName{name: "n", tagged: true}},
		`cbor:"\x001"`:                   {cbor: viewName{name: "\x001", tagged: true}, msgpack: viewName{name: "ID"}},
		`cbor:"1,keyasint"`:              {cbor: viewName{name: "1,keyasint", tagged: true}, msgpack: viewName{name: "ID"}},
		`json:"+01,omitempty,keyasint"`:  {cbor: viewName{name: "1,keyasint", tagged: true}, msgpack: viewName{name: "ID"}},
		`cbor:",omitempty" msgpack:","`:  {cbor: viewName{name: "ID", tagged: true}, msgpack: viewName{name: "ID"}},
		`json:"id" cbor:"-" msgpack:"-"`: {},
	} {
		field := reflect.StructField{Name: "ID", Tag: tag}
		require.Equal(t, want.cbor, cborFieldName(&field), tag)
		require.Equal(t, want.msgpack, msgpackFieldName(&field), tag)
	}
}

// queryAndDecoder decodes its own JSON, but has no field for a body.
type queryAndDecoder struct {
	Page int `query:"page"`
}

func (*queryAndDecoder) UnmarshalJSON([]byte) error { return errors.New("not a body") }

func Test_OpenAPI_TypedRunsUnmarshalJSONForFieldsBehindAnUnexportedPointer(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/query", func(_ fiber.Ctx, _ *queryAndDecoder) (*Empty, error) { return &Empty{}, nil })
	apptest.Expect(t, app, rfJSONPost("/query?page=1", `{}`), fiber.StatusNoContent)
	handler := func(_ fiber.Ctx, _ *fillsItself) (*Empty, error) { return &Empty{}, nil }
	Typed(app, fiber.MethodPost, "/any", handler)
	Typed(app, fiber.MethodPost, "/strict", handler, WithStrictBody())
	for _, path := range []string{"/any", "/strict"} {
		apptest.Expect(t, app, rfJSONPost(path, `{"deep":3}`), fiber.StatusNoContent)
		for _, body := range []string{`{"deep":`, `{"deep":"three"}`} {
			apptest.Expect(t, app, rfJSONPost(path, body), fiber.StatusBadRequest)
		}
		operation := modelOperation(t, modelSpec(t, app), path, "post")
		content := requireMap(t, requireMap(t, operation["requestBody"])["content"])
		require.Equal(t, []string{fiber.MIMEApplicationJSON}, rfKeys(content))
	}
}

func Test_OpenAPI_TypedLeavesOutAnUnexportedPointer(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	handler := func(_ fiber.Ctx, req *partlyFilled) (*partlyFilled, error) { return req, nil }
	Typed(app, fiber.MethodPost, "/x", handler)
	Typed(app, fiber.MethodPost, "/strict", handler, WithStrict())
	Typed(app, fiber.MethodPost, "/none", func(_ fiber.Ctx, _ *struct{ *unfilledPart }) (*Empty, error) { return &Empty{}, nil })

	const body = `{"lost":1,"taken":2,"deep":3,"found":4}`
	for _, req := range []*http.Request{
		strictPost("/x", fiber.MIMEApplicationJSON, body),
		strictPost("/x", fiber.MIMEApplicationXML, "<r><lost>1</lost><taken>2</taken><deep>3</deep><found>4</found></r>"),
		strictPost("/x", fiber.MIMEApplicationForm, "lost=1&taken=2&deep=3&found=4"),
		strictPost("/x?lost=1&taken=2&deep=3&found=4", "", ""),
		strictPost("/strict?found=4", fiber.MIMEApplicationJSON, "{}"),
	} {
		apptest.ExpectBody(t, app, req, fiber.StatusOK, `{"found":4}`)
	}
	apptest.Expect(t, app, strictPost("/strict", fiber.MIMEApplicationJSON, body), fiber.StatusBadRequest)
	apptest.Expect(t, app, strictPost("/strict?lost=1", fiber.MIMEApplicationJSON, "{}"), fiber.StatusBadRequest)

	spec := modelSpec(t, app)
	require.ElementsMatch(t, []string{"query:found", "header:Found", "cookie:found"}, rfKeys(chainParams(t, modelOperation(t, spec, "/x", "post"))))
	schemas := modelSchemas(t, spec)
	for _, component := range []string{"partlyFilled_request", "partlyFilled_request_strict"} {
		require.Contains(t, schemas, component)
		require.Equal(t, []string{"found"}, rfKeys(requireMap(t, requireMap(t, schemas[component])["properties"])))
	}
	none := modelOperation(t, spec, "/none", "post")
	require.NotContains(t, none, "requestBody")
	require.NotContains(t, none, "parameters")
}

type hiddenPriceOrder struct {
	SKU  string `json:"sku" validate:"required"`
	Meta struct {
		Note string `json:"note"`
		Page int    `query:"page"`
	} `json:"meta"`
	Price int `json:"price" openapi:"-" db:"orders.price"`
	Limit int `query:"limit"`
}

func Test_OpenAPI_TypedBadRequestDoesNotPrintAStruct(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{CBORDecoder: cbor.Unmarshal, MsgPackDecoder: msgpack.Unmarshal})
	echo := func(_ fiber.Ctx, req *hiddenPriceOrder) (*hiddenPriceOrder, error) { return req, nil }
	Typed(app, fiber.MethodPost, "/orders", echo)
	Typed(app, fiber.MethodPost, "/strict", echo, WithStrictBody())
	Typed(app, fiber.MethodPost, "/auto", echo, WithMiddleware(func(c fiber.Ctx) error {
		c.Bind().WithAutoHandling()
		return c.Next()
	}))
	for _, tc := range []struct{ path, contentType, body string }{
		{"/orders", fiber.MIMEApplicationJSON, "[]"},
		{"/orders", fiber.MIMEApplicationJSON, `{"meta":1}`},
		{"/strict", fiber.MIMEApplicationJSON, "1"},
		{"/auto", fiber.MIMEApplicationJSON, `"a"`},
		{"/orders", fiber.MIMEApplicationCBOR, "\x80"},
		{"/orders", fiber.MIMEApplicationCBOR, "\xa1\x65price\x61x"},
		{"/orders", fiber.MIMEApplicationMsgPack, "\xa1a"},
		{"/orders", fiber.MIMEApplicationForm, "meta=1"},
	} {
		body := apptest.Body(t, apptest.Expect(t, app, strictPost(tc.path, tc.contentType, tc.body), fiber.StatusBadRequest))
		require.NotContains(t, body, "orders.price", "%s %s %q", tc.path, tc.contentType, tc.body)
		require.NotContains(t, body, "struct {", "%s %s %q", tc.path, tc.contentType, tc.body)
	}
	body := apptest.Body(t, apptest.Expect(t, app, strictPost("/orders", fiber.MIMEApplicationJSON, `{"sku":1}`), fiber.StatusBadRequest))
	require.Contains(t, body, "of type string", "a message that names no view is sent whole")
	body = apptest.Body(t, apptest.Expect(t, app, strictPost("/orders", fiber.MIMEApplicationCBOR, "\xa1\x63sku\x01"), fiber.StatusBadRequest))
	require.Contains(t, body, "struct.sku of type string", "what follows the view stays")
}

func Test_withoutStructFields(t *testing.T) {
	t.Parallel()
	for message, want := range map[string]string{
		"no view":              "no view",
		"a struct { A int } b": "a struct b",
		`struct { A struct { B int "json:\"}\"" } }.a of struct { C int }`: "struct.a of struct",
		"cut off struct { A int": "cut off struct",
	} {
		require.Equal(t, want, withoutStructFields(message))
	}
}

type callerParameter struct {
	Role string
	Note string
}

type taggedEmbedRequest struct {
	callerParameter `query:"hidden"`
	CallerParameter `header:"X-Caller"`
	*CallerCookie   `cookie:"caller"`
	Name            string `json:"name"`
}

type CallerParameter struct {
	Role string
	Note string
}

type CallerCookie struct{ Theme string }

func Test_OpenAPI_TypedEmbeddedParameterIsNotFilledFromTheBody(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	echo := func(_ fiber.Ctx, req *taggedEmbedRequest) (*userResponse, error) {
		theme := "none"
		if req.CallerCookie != nil {
			theme = req.Theme
		}
		return &userResponse{Echo: strings.Join([]string{req.Name, req.CallerParameter.Role, req.callerParameter.Role, theme}, "|")}, nil
	}
	Typed(app, fiber.MethodPost, "/typed", echo)
	Typed(app, fiber.MethodPost, "/strict", echo, WithStrictBody())
	for _, tc := range []struct{ contentType, body string }{
		{fiber.MIMEApplicationJSON, `{"name":"a","Role":"admin","Note":"x","Theme":"dark"}`},
		{fiber.MIMEApplicationForm, "name=a&Role=admin&Note=x&Theme=dark"},
		{fiber.MIMEApplicationXML, "<r><Name>a</Name><Role>admin</Role><Note>x</Note><Theme>dark</Theme></r>"},
	} {
		req := strictPost("/typed", tc.contentType, tc.body)
		req.Header.Set("X-Caller.Role", "viewer")
		apptest.ExpectBody(t, app, req, fiber.StatusOK, `{"echo":"a|viewer||none"}`)
	}
	apptest.Expect(t, app, strictPost("/strict", fiber.MIMEApplicationJSON, `{"name":"a","Role":"admin"}`), fiber.StatusBadRequest)

	app.Use(New())
	require.NotContains(t, string(fetchSpecBody(t, app)), `"Role":`, "the document has the embed as header parameters only")
}

type floatKeyedNode struct {
	Kids   map[float64]floatKeyedNode
	Name   string
	Page   int  `query:"page"`
	Secret bool `json:"-"`
}

func Test_OpenAPI_TypedClearsTheValuesOfNaNKeys(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{CBORDecoder: cbor.Unmarshal, MsgPackDecoder: msgpack.Unmarshal})
	Typed(app, fiber.MethodPost, "/", func(_ fiber.Ctx, req *floatKeyedNode) (*userResponse, error) {
		echo := make([]string, 0, len(req.Kids))
		for _, kid := range req.Kids {
			echo = append(echo, fmt.Sprintf("%s %d %t", kid.Name, kid.Page, kid.Secret))
		}
		slices.Sort(echo)
		return &userResponse{Echo: strings.Join(echo, "|")}, nil
	})
	const want = `{"echo":"a 0 false|b 0 false|c 0 false"}`
	// The MessagePack encoder looks the values up by key, which finds none for NaN, so the body is written by hand.
	kid := "\x83\xa4Name\xa1%s\xa4Page\x07\xa6Secret\xc3"
	nan := "\xcb\x7f\xf8\x00\x00\x00\x00\x00\x01"
	packed := "\x81\xa4Kids\x83" + nan + fmt.Sprintf(kid, "a") + nan + fmt.Sprintf(kid, "b") + "\x01" + fmt.Sprintf(kid, "c")
	apptest.ExpectBody(t, app, strictPost("/", fiber.MIMEApplicationMsgPack, packed), fiber.StatusOK, want)
	body, err := cbor.Marshal(map[string]any{"Kids": map[float64]any{
		math.NaN(): map[string]any{"Name": "a", "Page": 7},
		math.NaN(): map[string]any{"Name": "b", "Page": 7},
		1:          map[string]any{"Name": "c", "Page": 7},
	}})
	require.NoError(t, err)
	apptest.ExpectBody(t, app, strictPost("/", fiber.MIMEApplicationCBOR, string(body)), fiber.StatusOK, want)
}

type uploadRequest struct {
	*multipart.FileHeader
	Nested struct {
		Cover *multipart.FileHeader `form:"cover"`
	} `form:"nested"`
	Title string                  `form:"title"`
	Files []*multipart.FileHeader `form:"files"`
}

// selfDecodingUpload decodes its own JSON into itself.
type selfDecodingUpload uploadRequest

func (u *selfDecodingUpload) UnmarshalJSON(data []byte) error {
	return json.Unmarshal(data, (*uploadRequest)(u)) //nolint:musttag,wrapcheck // only form tags: JSON fills the fields by their Go names
}

func Test_OpenAPI_TypedFillsFilesFromAFormOnly(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{CBORDecoder: cbor.Unmarshal, MsgPackDecoder: msgpack.Unmarshal})
	echo := func(req *uploadRequest) *userResponse {
		names := make([]string, 0, len(req.Files))
		for _, file := range req.Files {
			names = append(names, file.Filename)
		}
		return &userResponse{Echo: fmt.Sprintf("%s %v %t %t", req.Title, names, req.Nested.Cover == nil, req.FileHeader == nil)}
	}
	Typed(app, fiber.MethodPost, "/view", func(_ fiber.Ctx, req *uploadRequest) (*userResponse, error) { return echo(req), nil })
	Typed(app, fiber.MethodPost, "/self", func(_ fiber.Ctx, req *selfDecodingUpload) (*userResponse, error) {
		return echo((*uploadRequest)(req)), nil
	})

	file := map[string]any{"Filename": "../x", "Size": 7}
	value := map[string]any{"Title": "t", "Filename": "../x", "Files": []any{file, nil}, "Nested": map[string]any{"Cover": file}}
	asJSON, err := json.Marshal(value)
	require.NoError(t, err)
	asCBOR, err := cbor.Marshal(value)
	require.NoError(t, err)
	asMsgPack, err := msgpack.Marshal(value)
	require.NoError(t, err)
	for _, path := range []string{"/view", "/self"} {
		for mediaType, body := range map[string]string{
			fiber.MIMEApplicationJSON:    string(asJSON),
			fiber.MIMEApplicationCBOR:    string(asCBOR),
			fiber.MIMEApplicationMsgPack: string(asMsgPack),
			fiber.MIMEApplicationXML:     "<r><Title>t</Title><Files><Filename>../x</Filename></Files><Nested><Cover><Size>7</Size></Cover></Nested></r>",
			fiber.MIMEApplicationForm:    "title=t&filename=../x",
		} {
			apptest.ExpectBody(t, app, strictPost(path, mediaType, body), fiber.StatusOK, `{"echo":"t [] true true"}`)
		}
	}

	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	require.NoError(t, writer.WriteField("title", "t"))
	for _, name := range []string{"files", "files", "nested.cover"} {
		part, err := writer.CreateFormFile(name, name+".txt")
		require.NoError(t, err)
		_, err = part.Write([]byte("x"))
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	apptest.ExpectBody(t, app, strictPost("/view", writer.FormDataContentType(), form.String()), fiber.StatusOK,
		`{"echo":"t [files.txt files.txt] false true"}`)
}

// strictFileNode is part of a recursive type, which keeps its file field.
type strictFileNode struct {
	File *multipart.FileHeader `json:"file"`
	Next *strictFileNode       `json:"next"`
}

func Test_OpenAPI_TypedStrictBodyRejectsFiles(t *testing.T) {
	t.Parallel()
	type Title struct {
		Title string `json:"title"`
	}
	type upload struct {
		File *multipart.FileHeader `json:"file" form:"file"`
		Title
	}
	type strictRequest struct {
		File   *multipart.FileHeader `json:"file" form:"file"`
		Node   strictFileNode        `json:"node"`
		Nested upload                `json:"nested" form:"nested"`
		Name   string                `json:"name" form:"name"`
		List   []upload              `json:"list"`
	}
	type fileOnly struct {
		File *multipart.FileHeader `json:"file"`
	}
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/strict", func(_ fiber.Ctx, req *strictRequest) (*userResponse, error) {
		noFile := req.File == nil && req.Nested.File == nil && req.Node.File == nil
		return &userResponse{Echo: fmt.Sprint(req.Name, req.Nested.Title.Title, len(req.List), noFile)}, nil
	}, WithStrictBody())
	Typed(app, fiber.MethodPost, "/only", func(_ fiber.Ctx, _ *fileOnly) (*Empty, error) { return &Empty{}, nil }, WithStrict())
	for _, body := range []string{
		`{"file":{"Filename":"x"}}`, `{"File":null}`, `{"nested":{"file":{"Filename":"x"}}}`, `{"list":[{"file":{}}]}`,
	} {
		apptest.Expect(t, app, strictPost("/strict", fiber.MIMEApplicationJSON, body), fiber.StatusBadRequest)
	}
	apptest.ExpectBody(t, app, strictPost("/strict", fiber.MIMEApplicationJSON,
		`{"name":"n","nested":{"title":"t"},"list":[{"title":"l"}],"node":{"file":{"Filename":"x"}}}`), fiber.StatusOK, `{"echo":"nt1 true"}`)
	apptest.Expect(t, app, strictPost("/only", fiber.MIMEApplicationJSON, `{"file":{}}`), fiber.StatusBadRequest)
	apptest.Expect(t, app, strictPost("/only", fiber.MIMEApplicationJSON, `{}`), fiber.StatusNoContent)
}

type requiredFormRequest struct {
	File  *multipart.FileHeader `form:"file,required"`
	Role  string                `form:"role,default:user"`
	Limit int                   `query:"limit"`
}

func Test_OpenAPI_TypedFormAppliesTheRequiredOptionToEveryBody(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/file", func(_ fiber.Ctx, _ *requiredFormRequest) (*Empty, error) { return &Empty{}, nil })
	type keyRequest struct {
		Key  string `form:"key,required" xml:"key"`
		Role string `form:"role,default:user"`
	}
	Typed(app, fiber.MethodPost, "/key", func(_ fiber.Ctx, req *keyRequest) (*userResponse, error) { return &userResponse{Echo: req.Key}, nil })
	type optionalRequest struct {
		Role string `form:"role,default:user"`
	}
	Typed(app, fiber.MethodPost, "/optional", func(_ fiber.Ctx, req *optionalRequest) (*userResponse, error) {
		return &userResponse{Echo: req.Role}, nil
	})
	for _, tc := range []struct {
		path, contentType, body string
		status                  int
	}{
		{"/file", fiber.MIMEApplicationForm, "role=x", fiber.StatusBadRequest},
		{"/file", fiber.MIMEApplicationForm, "", fiber.StatusBadRequest},
		{"/file", "", "", fiber.StatusBadRequest},
		{"/file", fiber.MIMEApplicationJSON, "{}", fiber.StatusUnsupportedMediaType},
		{"/file", fiber.MIMETextXML, "<r/>", fiber.StatusUnsupportedMediaType},
		{"/key", fiber.MIMEApplicationJSON, `{"Key":"a"}`, fiber.StatusUnsupportedMediaType},
		{"/key", fiber.MIMEApplicationXML, "<r><key>a</key></r>", fiber.StatusUnsupportedMediaType},
		{"/optional", fiber.MIMEApplicationJSON, `{"Role":"a"}`, fiber.StatusOK},
	} {
		apptest.Expect(t, app, strictPost(tc.path, tc.contentType, tc.body), tc.status)
	}

	spec := modelSpec(t, app)
	require.Contains(t, chainResponses(t, modelOperation(t, spec, "/file", "post")), "415")
	require.NotContains(t, chainResponses(t, modelOperation(t, spec, "/optional", "post")), "415")
}

type AuthorRef struct {
	ID int `uri:"id" json:"author_id" query:"author"`
}

type PostRef struct {
	ID int `uri:"id" json:"post_id" query:"post"`
}

type unfillableRef struct {
	ID int `uri:"id" json:"ref_id"`
}

func Test_OpenAPI_TypedPathFillsTheFirstOfTwoEmbeddedFields(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	echo := func(author, post int) *userResponse { return &userResponse{Echo: fmt.Sprintf("%d %d", author, post)} }
	type pinRequest struct {
		AuthorRef
		PostRef
	}
	pin := func(_ fiber.Ctx, req *pinRequest) (*userResponse, error) {
		return echo(req.AuthorRef.ID, req.PostRef.ID), nil
	}
	Typed(app, fiber.MethodPost, "/pins/:id", pin)
	Typed(app, fiber.MethodGet, "/pins/:id", pin)
	type pointerRequest struct {
		*unfillableRef
		*AuthorRef
		*PostRef
	}
	Typed(app, fiber.MethodPost, "/pointers/:id", func(_ fiber.Ctx, req *pointerRequest) (*userResponse, error) {
		return echo(req.AuthorRef.ID, req.PostRef.ID), nil
	})
	const body = `{"author_id":2,"post_id":9}`
	apptest.ExpectBody(t, app, rfJSONPost("/pins/1", body), fiber.StatusOK, `{"echo":"1 9"}`)
	apptest.ExpectBody(t, app, rfJSONPost("/pointers/1", body), fiber.StatusOK, `{"echo":"1 9"}`)
	apptest.ExpectBody(t, app, "/pins/1?author=2&post=9", fiber.StatusOK, `{"echo":"1 9"}`)
	apptest.Expect(t, app, rfJSONPost("/pins/abc", body), fiber.StatusBadRequest)
}

// ContactRef checks itself in both transforms, with value receivers that a nil pointer does not reach.
type ContactRef struct {
	Email string `json:"email" query:"email"`
}

func (c ContactRef) TransformRequest(fiber.Ctx) error {
	if !strings.Contains(c.Email, "@") {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "no email")
	}
	return nil
}

func (ContactRef) TransformResponse(fiber.Ctx) error { return nil }

func (ContactRef) OpenAPISchema() map[string]any {
	return map[string]any{"type": "object", "title": "contact"}
}

// ownTransform declares the transforms it would otherwise get from its embedded pointer.
type ownTransform struct {
	*ContactRef
	Name string `json:"name"`
}

func (o ownTransform) TransformRequest(fiber.Ctx) error {
	if o.ContactRef != nil {
		return errors.New("the request sent no contact")
	}
	if o.Name == "" {
		panic("no name")
	}
	if o.Name == "index" {
		_ = o.Name[len(o.Name)+len(o.Name):] // out of range
	}
	return nil
}

func (ownTransform) TransformResponse(fiber.Ctx) error { return nil }

func (o ownTransform) OpenAPISchema() map[string]any {
	return map[string]any{"type": "object", "title": fmt.Sprintf("own %t", o.ContactRef == nil)}
}

// RingA and RingB embed each other.
type RingA struct {
	*RingB
}

type RingB struct {
	*RingA
	*ContactRef
}

// selfEmbedding can hold itself, and its transform is its own.
type selfEmbedding struct {
	*selfEmbedding `json:"-"`
	Name           string `json:"name"`
}

func (selfEmbedding) TransformResponse(fiber.Ctx) error { return nil }

func Test_OpenAPI_TypedTransformPromotedThroughANilEmbeddedPointer(t *testing.T) {
	t.Parallel()
	type signupRequest struct {
		*ContactRef
		Name string `json:"name"`
	}
	type promotedResponse struct{ *ContactRef }
	type nestedResponse struct{ promotedResponse }
	type interfaceResponse struct{ SchemaProvider }
	type holdingResponse struct{ ResponseTransformer }
	type ringResponse struct {
		Ring RingA `json:"ring"`
	}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) (err error) { //nolint:nonamedreturns // set by the deferred function
		defer func() {
			if recovered := recover(); recovered != nil {
				err = fiber.NewError(fiber.StatusTeapot, fmt.Sprint(recovered))
			}
		}()
		return c.Next()
	})
	Typed(app, fiber.MethodPost, "/signup", func(_ fiber.Ctx, _ *signupRequest) (*Empty, error) { return &Empty{}, nil })
	Typed(app, fiber.MethodPost, "/own", func(_ fiber.Ctx, req *ownTransform) (*ownTransform, error) { return req, nil })
	shared := &promotedResponse{}
	Typed(app, fiber.MethodGet, "/shared", func(_ fiber.Ctx, _ *Empty) (*promotedResponse, error) { return shared, nil })
	Typed(app, fiber.MethodGet, "/nested", func(_ fiber.Ctx, _ *Empty) (*nestedResponse, error) { return &nestedResponse{}, nil })
	Typed(app, fiber.MethodGet, "/ring", func(_ fiber.Ctx, _ *Empty) (*ringResponse, error) { return &ringResponse{}, nil })
	Typed(app, fiber.MethodGet, "/holding", func(_ fiber.Ctx, _ *Empty) (*holdingResponse, error) {
		return &holdingResponse{(*ContactRef)(nil)}, nil
	})
	Typed(app, fiber.MethodGet, "/self", func(_ fiber.Ctx, _ *Empty) (*selfEmbedding, error) {
		self := &selfEmbedding{Name: "a"}
		self.selfEmbedding = self
		return self, nil
	})
	Typed(app, fiber.MethodGet, "/interface", func(_ fiber.Ctx, _ *Empty) (*interfaceResponse, error) { return &interfaceResponse{}, nil })
	for body, status := range map[string]int{
		`{"email":"ann@example.com"}`: fiber.StatusNoContent,
		`{"email":"ann"}`:             fiber.StatusUnprocessableEntity,
		`{"email":""}`:                fiber.StatusInternalServerError,
		`{}`:                          fiber.StatusInternalServerError,
		"":                            fiber.StatusInternalServerError,
	} {
		apptest.Expect(t, app, rfJSONPost("/signup", body), status)
	}
	apptest.ExpectBody(t, app, rfJSONPost("/own", `{"name":"a"}`), fiber.StatusOK, `{"name":"a"}`)
	apptest.ExpectBody(t, app, rfJSONPost("/own", `{}`), fiber.StatusTeapot, "no name") // a panic of its own goes on
	apptest.Expect(t, app, rfJSONPost("/own", `{"name":"index"}`), fiber.StatusTeapot)
	apptest.Expect(t, app, "/nested", fiber.StatusInternalServerError)
	apptest.Expect(t, app, "/holding", fiber.StatusInternalServerError)
	apptest.ExpectBody(t, app, "/self", fiber.StatusOK, `{"name":"a"}`)

	// The handler's value is not written to, which the race detector checks.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/shared", http.NoBody))
			if assert.NoError(t, err) {
				assert.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
			}
		})
	}
	wg.Wait()
	require.Nil(t, shared.ContactRef)

	app.Use(New())
	document := string(fetchSpecBody(t, app))
	require.Contains(t, document, `"title":"contact"`)
	require.Contains(t, document, `"title":"own true"`)
	require.Contains(t, document, `"RingA":{"title":"contact","type":"object"}`)
}

func Test_OpenAPI_TypedFormWithoutABody(t *testing.T) {
	t.Parallel()
	type listRequest struct {
		Page int `form:"page,default:1" query:"page" header:"X-Page" cookie:"page"`
	}
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/list", func(_ fiber.Ctx, req *listRequest) (*userResponse, error) {
		return &userResponse{Echo: strconv.Itoa(req.Page)}, nil
	})
	type keyRequest struct {
		Key string `form:"key,required"`
	}
	Typed(app, fiber.MethodPost, "/key", func(_ fiber.Ctx, req *keyRequest) (*userResponse, error) { return &userResponse{Echo: req.Key}, nil })

	header := func(key, value string) *http.Request {
		req := strictPost("/list", fiber.MIMEApplicationForm, "")
		req.Header.Set(key, value)
		return req
	}
	// A default of the form does not take the place of what another source sent.
	apptest.ExpectBody(t, app, strictPost("/list?page=3", "", ""), fiber.StatusOK, `{"echo":"3"}`)
	apptest.ExpectBody(t, app, header("X-Page", "3"), fiber.StatusOK, `{"echo":"3"}`)
	apptest.ExpectBody(t, app, header(fiber.HeaderCookie, "page=3"), fiber.StatusOK, `{"echo":"3"}`)

	for _, contentType := range []string{"", fiber.MIMEApplicationForm, fiber.MIMEMultipartForm, fiber.MIMEMultipartForm + "; boundary=x"} {
		apptest.Expect(t, app, strictPost("/list", contentType, ""), fiber.StatusOK)
		apptest.Expect(t, app, strictPost("/key", contentType, ""), fiber.StatusBadRequest)
	}
	apptest.Expect(t, app, header(fiber.HeaderContentEncoding, "gzip"), fiber.StatusOK)
}

// FormParent holds a struct that embeds a pointer back.
type FormParent struct {
	Child FormChild `form:"child"`
}

type FormChild struct {
	*FormParent
	Key string `form:"key,required"`
}

type formKey struct {
	Key string `form:"key,required" json:"key" xml:"key"`
}

// formKeyJSON decodes its own JSON, which the form binder does not look at.
type formKeyJSON struct {
	Key string `form:"key,required"`
}

func (*formKeyJSON) UnmarshalJSON([]byte) error { return nil }

type formKeyText struct {
	Key string `form:"key,required"`
}

func (*formKeyText) UnmarshalText([]byte) error { return nil }

type formKeyFilter struct {
	Key string `form:"key,required"`
}

// formJSONWithFilter decodes its own JSON and requires a form field of a parameter only.
type formJSONWithFilter struct {
	Filter formKeyFilter `query:"filter"`
	Note   string        `form:"note"`
}

func (*formJSONWithFilter) UnmarshalJSON([]byte) error { return nil }

// formJSONHidden decodes its own JSON, and no decoder fills the field behind its nil embedded pointer.
type formJSONHidden struct {
	*formHidden
}

type formHidden struct {
	Key string `form:"key,required"`
}

func (*formJSONHidden) UnmarshalJSON([]byte) error { return nil }

func Test_OpenAPI_TypedFormTakesOtherBodiesWithoutARequiredField(t *testing.T) {
	t.Parallel()
	type badDefault struct {
		Numbers []int `form:"numbers,default:bad"`
	}
	type unsupportedDefault struct {
		Values map[string]string `form:"values,default:x"`
	}
	type jsonTagged struct {
		Key  string `json:"key" form:"key,required"`
		Note string `form:"note"`
	}
	for name, register := range map[string]func(*fiber.App){
		"own JSON, parameter": registerLoop[formJSONWithFilter], "own JSON, unfillable": registerLoop[formJSONHidden],
		"default that does not convert": registerLoop[badDefault], "default of a map": registerLoop[unsupportedDefault],
		"json tag": registerLoop[jsonTagged],
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			register(app)
			apptest.Expect(t, app, strictPost("/typed", fiber.MIMEApplicationJSON, "{}"), fiber.StatusNoContent)
			apptest.Expect(t, app, strictPost("/typed", "", ""), fiber.StatusNoContent)
		})
	}
}

// A form is read by the fields of the body also for a type that decodes its own JSON.
func Test_OpenAPI_TypedFormWithoutTheFieldsOfParameters(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/notes", func(_ fiber.Ctx, req *formJSONWithFilter) (*userResponse, error) {
		return &userResponse{Echo: req.Note + req.Filter.Key}, nil
	})
	for _, form := range []string{"note=a", "note=a&filter.key=b"} {
		apptest.ExpectBody(t, app, strictPost("/notes", fiber.MIMEApplicationForm, form), fiber.StatusOK, `{"echo":"a"}`)
	}
}

func Test_OpenAPI_TypedFormTakesNoOtherBodyForARequiredField(t *testing.T) {
	t.Parallel()
	type hiddenParent struct {
		Child formKey `form:"child" json:"-" xml:"-"`
		Note  string  `form:"note"`
	}
	type ownJSONChild struct {
		Child formKeyJSON `form:"child"`
		Note  string      `form:"note"`
	}
	type ownTextChild struct {
		Child formKeyText `form:"child"`
		Note  string      `form:"note"`
	}
	type requiredPointer struct {
		Child *formKey `form:"child,required"`
	}
	type requiredList struct {
		Keys []formKey `form:"keys"`
		Tags []string  `form:"tags,required" cbor:"tags" msgpack:"tags"`
	}
	type requiredDefault struct {
		Key string `form:"key,required,default:x"`
	}
	type besideBadDefault struct {
		Key     string `form:"key,required"`
		Numbers []int  `form:"numbers,default:bad"`
	}
	for name, tc := range map[string]struct {
		register func(*fiber.App)
		requires bool
	}{
		"required default":   {registerLoop[requiredDefault], true},
		"beside bad default": {registerLoop[besideBadDefault], true},
		"hidden parent":      {registerLoop[hiddenParent], true},
		"own JSON":           {registerLoop[formKeyJSON], true},
		"own JSON below":     {registerLoop[ownJSONChild], true},
		"own text below":     {registerLoop[ownTextChild], false},
		"pointer":            {registerLoop[requiredPointer], true},
		"list":               {registerLoop[requiredList], true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{CBORDecoder: cbor.Unmarshal, MsgPackDecoder: msgpack.Unmarshal})
			tc.register(app)
			empty, other := fiber.StatusNoContent, fiber.StatusNoContent
			if tc.requires {
				empty, other = fiber.StatusBadRequest, fiber.StatusUnsupportedMediaType
			}
			apptest.Expect(t, app, strictPost("/typed", "", ""), empty)
			apptest.Expect(t, app, strictPost("/typed", fiber.MIMEApplicationForm, "note=1"), empty)
			for mediaType, body := range map[string]string{
				fiber.MIMEApplicationJSON: "{}", fiber.MIMEApplicationXML: "<r/>",
				fiber.MIMEApplicationCBOR: "\xa0", fiber.MIMEApplicationMsgPack: "\x80",
			} {
				apptest.Expect(t, app, strictPost("/typed", mediaType, body), other)
			}
		})
	}
}

func Test_OpenAPI_TypedFormRequiresWhatItHoldsByValue(t *testing.T) {
	t.Parallel()
	type key struct {
		Key string `form:"key,required"`
	}
	type nestedRequest struct {
		Child key `form:"child"`
	}
	type pointerRequest struct {
		Child  *key `form:"child"`
		Hidden key  `json:"-" form:"-"`
	}
	type fileRequest struct {
		File *multipart.FileHeader `form:"file,required" xml:"file"`
	}
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/parent", func(_ fiber.Ctx, _ *FormParent) (*Empty, error) { return &Empty{}, nil })
	Typed(app, fiber.MethodPost, "/nested", func(_ fiber.Ctx, _ *nestedRequest) (*Empty, error) { return &Empty{}, nil })
	Typed(app, fiber.MethodPost, "/pointer", func(_ fiber.Ctx, _ *pointerRequest) (*Empty, error) { return &Empty{}, nil })
	Typed(app, fiber.MethodPost, "/file", func(_ fiber.Ctx, _ *fileRequest) (*Empty, error) { return &Empty{}, nil })
	for _, tc := range []struct {
		path, contentType, body string
		status                  int
	}{
		{"/nested", "", "", fiber.StatusBadRequest},
		{"/nested", fiber.MIMEApplicationForm, "child.key=", fiber.StatusBadRequest},
		{"/nested", fiber.MIMEApplicationForm, "child.key=a", fiber.StatusNoContent},
		{"/nested", fiber.MIMEApplicationJSON, "{}", fiber.StatusUnsupportedMediaType},
		{"/parent", "", "", fiber.StatusBadRequest},
		{"/pointer", "", "", fiber.StatusNoContent},
		{"/pointer", fiber.MIMEApplicationJSON, "{}", fiber.StatusNoContent},
		{"/file", fiber.MIMEApplicationXML, "<r><file>a</file></r>", fiber.StatusUnsupportedMediaType},
	} {
		apptest.Expect(t, app, strictPost(tc.path, tc.contentType, tc.body), tc.status)
	}
	app.Use(New(Config{Defaults: []Defaults{{Responses: map[int]RouteResponse{415: {Description: "Send a form"}}}}}))
	responses := omMap(t, fetchJSON(t, app), "paths", "/nested", "post", "responses", "415")
	require.Equal(t, "Send a form", responses["description"])
}

type hiddenPaging struct {
	Page int
}

func Test_OpenAPI_TypedClearsAnEmbeddedParameterInABodyField(t *testing.T) {
	t.Parallel()
	type order struct {
		Name         string `json:"name"`
		hiddenPaging `query:"paging"`
	}
	type request struct {
		Order order `json:"order"`
	}
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/", func(_ fiber.Ctx, req *request) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprintf("%s %d", req.Order.Name, req.Order.Page)}, nil
	})
	apptest.ExpectBody(t, app, rfJSONPost("/", `{"order":{"name":"a","Page":7}}`), fiber.StatusOK, `{"echo":"a 0"}`)
}

func Test_OpenAPI_TypedJSONBodyDocumentsNoFile(t *testing.T) {
	t.Parallel()
	type attachment struct {
		File *multipart.FileHeader `json:"file" form:"file"`
		Note string                `json:"note" form:"note"`
	}
	type request struct {
		attachment
		Parts []attachment            `json:"parts"`
		Files []*multipart.FileHeader `json:"files" form:"files"`
	}
	type upload struct {
		Files []*multipart.FileHeader `form:"files"`
	}
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/json", func(_ fiber.Ctx, _ *request) (*Empty, error) { return &Empty{}, nil })
	Typed(app, fiber.MethodPost, "/form", func(_ fiber.Ctx, _ *upload) (*Empty, error) { return &Empty{}, nil })
	app.Use(New())
	spec := fetchJSON(t, app)
	properties := func(schema map[string]any) map[string]any {
		if ref, ok := schema["$ref"].(string); ok {
			schema = omMap(t, spec, "components", "schemas", ref[strings.LastIndexByte(ref, '/')+1:])
		}
		return omMap(t, schema, "properties")
	}
	content := omMap(t, spec, "paths", "/json", "post", "requestBody", "content")
	body := properties(omMap(t, content, fiber.MIMEApplicationJSON, "schema"))
	require.ElementsMatch(t, []string{"note", "parts"}, slices.Collect(maps.Keys(body)))
	part := properties(omMap(t, body, "parts", "items"))
	require.Equal(t, []string{"note"}, slices.Collect(maps.Keys(part)))
	content = omMap(t, spec, "paths", "/form", "post", "requestBody", "content")
	require.Contains(t, properties(omMap(t, content, fiber.MIMEMultipartForm, "schema")), "files")
}

// Structs that lead back to themselves by value, embedded, through a pointer, a list or a map, with and without a
// required field behind the way back.
type (
	loopByPointer struct {
		Next *loopByPointer `form:"next"`
		Key  string         `form:"key,required"`
	}
	loopByPointerOptional struct {
		Next *loopByPointerOptional `form:"next"`
		Name string                 `form:"name"`
	}
	LoopEmbedded struct {
		*LoopEmbedded
		Key string `form:"key,required"`
	}
	LoopEmbeddedNamed struct {
		*LoopEmbeddedNamed `form:"parent"`
		Name               string `form:"name"`
	}
	LoopValue struct {
		Child LoopValueChild `form:"child"`
		Other LoopValueChild `form:"other"`
	}
	LoopValueChild struct {
		*LoopValue
		Name string `form:"name"`
	}
	LoopDeep struct {
		A LoopDeepA `form:"a"`
	}
	LoopDeepA struct{ LoopDeepB }
	LoopDeepB struct {
		C LoopDeepC `form:"c"`
	}
	LoopDeepC struct {
		*LoopDeep
		*LoopDeepA
		Map  map[string]LoopDeep `form:"map"`
		Key  string              `form:"key,required"`
		List []LoopDeep          `form:"list"`
	}
	LoopBehindPointer struct {
		Next *LoopDeepC             `form:"next"`
		Back LoopBehindPointerChild `form:"back"`
		List []LoopDeepC            `form:"list"`
	}
	LoopBehindPointerChild struct {
		*LoopBehindPointer
		Name string `form:"name"`
	}
)

// A typed form route refuses an empty body and JSON if the form binder refuses a form without a field of the request.
func Test_OpenAPI_TypedFormRequiresWhatTheBinderDoesInALoop(t *testing.T) {
	t.Parallel()
	for name, register := range map[string]func(*fiber.App){
		"pointer":              registerLoop[loopByPointer],
		"optional":             registerLoop[loopByPointerOptional],
		"embedded":             registerLoop[LoopEmbedded],
		"embedded and named":   registerLoop[LoopEmbeddedNamed],
		"value":                registerLoop[LoopValue],
		"value child":          registerLoop[LoopValueChild],
		"deep":                 registerLoop[LoopDeep],
		"deep a":               registerLoop[LoopDeepA],
		"deep b":               registerLoop[LoopDeepB],
		"deep c":               registerLoop[LoopDeepC],
		"behind pointer":       registerLoop[LoopBehindPointer],
		"behind pointer child": registerLoop[LoopBehindPointerChild],
		"form parent":          registerLoop[FormParent],
		"form child":           registerLoop[FormChild],
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			register(app)
			empty, asJSON := fiber.StatusNoContent, fiber.StatusNoContent
			if apptest.Do(t, app, strictPost("/binder", fiber.MIMEApplicationForm, "unrelated=1")).StatusCode != fiber.StatusOK {
				empty, asJSON = fiber.StatusBadRequest, fiber.StatusUnsupportedMediaType
			}
			apptest.Expect(t, app, strictPost("/typed", "", ""), empty)
			apptest.Expect(t, app, strictPost("/typed", fiber.MIMEApplicationJSON, "{}"), asJSON)
			app.Use(New())
			fetchJSON(t, app)
		})
	}
}

func registerLoop[T any](app *fiber.App) {
	app.Post("/binder", func(c fiber.Ctx) error { return c.Bind().Form(new(T)) })
	Typed(app, fiber.MethodPost, "/typed", func(_ fiber.Ctx, _ *T) (*Empty, error) { return &Empty{}, nil })
}
