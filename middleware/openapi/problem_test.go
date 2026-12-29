package openapi

// Tests for problem.go: the Problem type, ProblemErrorHandler, Config.ProblemDetails and the fields of a failed
// validation, named as the client sends them.

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/fxamacker/cbor/v2"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/shamaton/msgpack/v3"

	"github.com/stretchr/testify/require"
)

func Test_OpenAPI_ProblemErrorHandler(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err    error
		name   string
		body   string
		status int
	}{
		{name: "fiber error", err: fiber.ErrNotFound, status: fiber.StatusNotFound, body: `{"title":"Not Found","status":404}`},
		{
			name: "fiber error with message", err: fiber.NewError(fiber.StatusBadRequest, "Bad request: name is required"), status: fiber.StatusBadRequest,
			body: `{"title":"Bad Request","status":400,"detail":"Bad request: name is required"}`,
		},
		{name: "wrapped fiber error", err: fmt.Errorf("lookup: %w", fiber.ErrConflict), status: fiber.StatusConflict, body: `{"title":"Conflict","status":409}`},
		{
			name: "internal error hides its message", err: errors.New("db password is hunter2"), status: fiber.StatusInternalServerError,
			body: `{"title":"Internal Server Error","status":500}`,
		},
		{
			name: "fiber error with an invalid code", err: fiber.NewError(42, "odd"), status: fiber.StatusInternalServerError,
			body: `{"title":"Internal Server Error","status":500,"detail":"odd"}`,
		},
		{
			name: "problem error", err: &ProblemError{Problem: Problem{
				Type: "https://example.com/problems/out-of-stock", Status: fiber.StatusConflict, Detail: "Item 7 is out of stock", Instance: "/orders/1",
				Extensions: map[string]any{"item": 7, "status": 200, "title": "overridden"},
			}}, status: fiber.StatusConflict,
			body: `{"type":"https://example.com/problems/out-of-stock","title":"Conflict","status":409,"detail":"Item 7 is out of stock","instance":"/orders/1","item":7}`,
		},
		{
			name: "problem error without a status", err: fmt.Errorf("wrapped: %w", &ProblemError{Problem: Problem{Title: "Broken"}}),
			status: fiber.StatusInternalServerError, body: `{"title":"Broken","status":500}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{ErrorHandler: ProblemErrorHandler})
			app.Get("/", func(fiber.Ctx) error { return tc.err })
			resp := apptest.Expect(t, app, "/", tc.status)
			require.Equal(t, "application/problem+json", resp.Header.Get(fiber.HeaderContentType))
			require.JSONEq(t, tc.body, apptest.Body(t, resp))
		})
	}
}

func Test_OpenAPI_ProblemErrorMessage(t *testing.T) {
	t.Parallel()
	require.Equal(t, "detail", (&ProblemError{Problem: Problem{Title: "title", Detail: "detail"}}).Error())
	require.Equal(t, "title", (&ProblemError{Problem: Problem{Title: "title"}}).Error())
	require.Equal(t, "Not Found", (&ProblemError{Problem: Problem{Status: fiber.StatusNotFound}}).Error())
	require.Equal(t, "Internal Server Error", (&ProblemError{}).Error())
}

func Test_OpenAPI_ProblemMarshalsOnlyWhatIsSet(t *testing.T) {
	t.Parallel()
	data, err := json.Marshal(&Problem{})
	require.NoError(t, err)
	require.JSONEq(t, `{}`, string(data))
	_, err = json.Marshal(&Problem{Extensions: map[string]any{"bad": func() {}}})
	require.ErrorContains(t, err, "openapi: marshal problem")
}

func Test_OpenAPI_ProblemDetailsDocumentsErrorResponses(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{ErrorHandler: ProblemErrorHandler})
	Doc(app.Get("/pets/:id", listUsers)).Returns(fiber.StatusOK, negotiatedPet{}).Response(fiber.StatusNotFound, "")
	Typed(app, fiber.MethodGet, "/pet", func(_ fiber.Ctx, _ *Empty) (*negotiatedPet, error) { return &negotiatedPet{}, nil },
		WithProduces(fiber.MIMEApplicationJSON, fiber.MIMEApplicationXML))
	spec := modelSpec(t, app, Config{ProblemDetails: true})

	for path, status := range map[string]string{"/pets/{id}": "404", "/pet": "406"} {
		content := requireMap(t, rfResp(t, spec, path, "get", status)["content"])
		require.Equal(t, []string{MIMEApplicationProblemJSON}, rfKeys(content), path)
		require.Equal(t, componentRef("Problem"), requireMap(t, requireMap(t, content[MIMEApplicationProblemJSON])["schema"]), path)
	}
	problem := requireMap(t, modelSchemas(t, spec)["Problem"])
	require.Equal(t, true, problem["additionalProperties"])
	require.ElementsMatch(t, []string{"type", "title", "status", "detail", "instance", "errors"}, rfKeys(requireMap(t, problem["properties"])),
		"the SchemaProvider wins over the json.Marshaler, which would leave the schema empty")

	// What the document says is what the handler writes.
	resp := apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/pet", apptest.WithHeader(fiber.HeaderAccept, "text/html")), fiber.StatusNotAcceptable)
	require.Equal(t, "application/problem+json", resp.Header.Get(fiber.HeaderContentType))
	require.JSONEq(t, `{"title":"Not Acceptable","status":406}`, apptest.Body(t, resp))
}

func Test_OpenAPI_ProblemDetailsKeepsAnExplicitErrorSchema(t *testing.T) {
	t.Parallel()
	cfg := configDefault(Config{ProblemDetails: true, ErrorSchema: negotiatedPet{}, ErrorProduces: fiber.MIMEApplicationJSON})
	require.Equal(t, negotiatedPet{}, cfg.ErrorSchema)
	require.Equal(t, fiber.MIMEApplicationJSON, cfg.ErrorProduces)
	cfg = configDefault(Config{ProblemDetails: true, DisableDefaultMediaTypes: true})
	require.Equal(t, Problem{}, cfg.ErrorSchema)
	require.Equal(t, "application/problem+json", cfg.ErrorProduces, "ProblemDetails is a choice of its own, not a default")
}

func Test_OpenAPI_ProblemErrorHandlerSendsBodylessStatusesBare(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{ErrorHandler: ProblemErrorHandler})
	app.Get("/", func(fiber.Ctx) error { return &ProblemError{Problem: Problem{Status: fiber.StatusNotModified}} })
	resp := apptest.ExpectBody(t, app, "/", fiber.StatusNotModified, "")
	require.NotEqual(t, MIMEApplicationProblemJSON, resp.Header.Get(fiber.HeaderContentType))
}

// fakeFieldError has the methods of a field error of go-playground/validator that the middleware reads.
type fakeFieldError struct{ namespace, field, tag, param string }

func (e fakeFieldError) Tag() string             { return e.tag }
func (e fakeFieldError) Param() string           { return e.param }
func (e fakeFieldError) Field() string           { return e.field }
func (e fakeFieldError) StructNamespace() string { return e.namespace }

// fieldErrorLike is the interface go-playground's ValidationErrors holds its elements as.
type fieldErrorLike interface {
	Tag() string
	Param() string
	Field() string
	StructNamespace() string
}

// fakeValidationErrors has the shape of go-playground/validator's ValidationErrors: a slice of field errors.
type fakeValidationErrors []fieldErrorLike

func (e fakeValidationErrors) Error() string {
	parts := make([]string, len(e))
	for i, field := range e {
		parts[i] = "Key: '" + field.StructNamespace() + "' failed on '" + field.Tag() + "'"
	}
	return strings.Join(parts, "\n")
}

// fixedValidator rejects every struct with its errors.
type fixedValidator struct{ err error }

func (v fixedValidator) Validate(any) error { return v.err }

type validatedAddress struct {
	Street string `json:"street"`
}

type validatedItem struct {
	SKU string `json:"sku"`
}

type validatedPaging struct {
	Limit int `query:"limit"`
}

type validatedMeta struct {
	Note string `json:"note"`
}

type validatedUser struct {
	validatedMeta
	Name    string           `json:"name"`
	Token   string           `header:"X-Token"`
	Address validatedAddress `json:"address"`
	Items   []validatedItem  `json:"items"`
	validatedPaging
	ID int `uri:"id"`
}

type validatedForm struct {
	Name string `form:"full_name"`
}

func Test_OpenAPI_ValidationErrorsNameFieldsAsTheClientSendsThem(t *testing.T) {
	t.Parallel()
	errs := fakeValidationErrors{
		fakeFieldError{namespace: "validatedUser.Name", field: "Name", tag: "required"},
		fakeFieldError{namespace: "validatedUser.Address.Street", field: "Street", tag: "min", param: "3"},
		fakeFieldError{namespace: "validatedUser.Items[1].SKU", field: "SKU", tag: "required"},
		fakeFieldError{namespace: "validatedUser.ID", field: "ID", tag: "gte", param: "1"},
		fakeFieldError{namespace: "validatedUser.Token", field: "Token", tag: "jwt"},
		fakeFieldError{namespace: "validatedUser.validatedPaging.Limit", field: "Limit", tag: "max", param: "100"},
		fakeFieldError{namespace: "validatedUser.validatedMeta.Note", field: "Note", tag: "ascii"},
		fakeFieldError{namespace: "validatedUser.Missing", field: "Missing", tag: "required"},
	}
	app := fiber.New(fiber.Config{StructValidator: fixedValidator{err: errs}, ErrorHandler: ProblemErrorHandler})
	Typed(app, fiber.MethodPost, "/users/:id", func(_ fiber.Ctx, _ *validatedUser) (*Empty, error) { return &Empty{}, nil })
	resp := apptest.Expect(t, app, rfJSONPost("/users/0", `{"name":""}`), fiber.StatusBadRequest)
	require.Equal(t, "application/problem+json", resp.Header.Get(fiber.HeaderContentType))
	require.JSONEq(t, `{"title":"Bad Request","status":400,"detail":"The request failed validation.","errors":[
		{"field":"name","in":"body","rule":"required","detail":"is required"},
		{"field":"address.street","in":"body","rule":"min","param":"3","detail":"must be at least 3"},
		{"field":"items[1].sku","in":"body","rule":"required","detail":"is required"},
		{"field":"id","in":"path","rule":"gte","param":"1","detail":"must be at least 1"},
		{"field":"X-Token","in":"header","rule":"jwt","detail":"must match the jwt pattern"},
		{"field":"limit","in":"query","rule":"max","param":"100","detail":"must be at most 100"},
		{"field":"note","in":"body","rule":"ascii","detail":"must match the ascii pattern"},
		{"field":"Missing","rule":"required","detail":"is required"}
	]}`, apptest.Body(t, resp))
}

func Test_OpenAPI_ValidationErrorsOfFormAndAnonymousRequests(t *testing.T) {
	t.Parallel()
	form := fakeValidationErrors{fakeFieldError{namespace: "validatedForm.Name", field: "Name", tag: "required"}}
	anonymous := fakeValidationErrors{
		fakeFieldError{namespace: ".Name", field: "Name", tag: "required"},
		fakeFieldError{namespace: "Name", field: "name", tag: "required"}, // no struct segment: the validator's name
	}
	for name, tc := range map[string]struct {
		register    func(app *fiber.App)
		want        string
		contentType string
		errs        fakeValidationErrors
	}{
		"form": {errs: form, contentType: fiber.MIMEApplicationForm, want: `[{"field":"full_name","in":"body","rule":"required","detail":"is required"}]`, register: func(app *fiber.App) {
			Typed(app, fiber.MethodPost, "/", func(_ fiber.Ctx, _ *validatedForm) (*Empty, error) { return &Empty{}, nil })
		}},
		"anonymous": {errs: anonymous, contentType: fiber.MIMEApplicationJSON, want: `[{"field":"title","in":"body","rule":"required","detail":"is required"},
			{"field":"name","rule":"required","detail":"is required"}]`, register: func(app *fiber.App) {
			Typed(app, fiber.MethodPost, "/", func(_ fiber.Ctx, _ *struct {
				Name string `json:"title"`
			},
			) (*Empty, error) {
				return &Empty{}, nil
			})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{StructValidator: fixedValidator{err: tc.errs}, ErrorHandler: ProblemErrorHandler})
			tc.register(app)
			var problem struct {
				Errors json.RawMessage `json:"errors"`
			}
			body := "{}"
			if tc.contentType == fiber.MIMEApplicationForm {
				body = "x=1"
			}
			require.NoError(t, json.Unmarshal([]byte(apptest.Body(t, apptest.Expect(t, app, strictPost("/", tc.contentType, body), fiber.StatusBadRequest))), &problem))
			require.JSONEq(t, tc.want, string(problem.Errors))
		})
	}
}

type jsonOrForm struct {
	Name string `json:"name" form:"full_name"`
}

func Test_OpenAPI_ValidationErrorsNameBodyFieldsByTheRequestsEncoding(t *testing.T) {
	t.Parallel()
	errs := fakeValidationErrors{fakeFieldError{namespace: "jsonOrForm.Name", field: "Name", tag: "required"}}
	app := fiber.New(fiber.Config{StructValidator: fixedValidator{err: errs}, ErrorHandler: ProblemErrorHandler})
	Typed(app, fiber.MethodPost, "/", func(_ fiber.Ctx, _ *jsonOrForm) (*Empty, error) { return &Empty{}, nil })
	for contentType, want := range map[string]string{
		fiber.MIMEApplicationJSON:            "name",
		fiber.MIMEApplicationForm:            "full_name",
		fiber.MIMEApplicationJSONCharsetUTF8: "name",
	} {
		body := "{}"
		if contentType == fiber.MIMEApplicationForm {
			body = "x=1"
		}
		var problem struct {
			Errors []FieldError `json:"errors"`
		}
		require.NoError(t, json.Unmarshal([]byte(apptest.Body(t, apptest.Expect(t, app, strictPost("/", contentType, body), fiber.StatusBadRequest))), &problem))
		require.Equal(t, want, problem.Errors[0].Field, contentType)
	}

	// The body was decoded as JSON before the transform changed the Content-Type, so the error names the JSON key.
	Typed(app, fiber.MethodPost, "/transformed", func(_ fiber.Ctx, _ *jsonOrForm) (*Empty, error) { return &Empty{}, nil },
		WithRequestTransform(func(c fiber.Ctx, _ *jsonOrForm) error {
			c.Request().Header.SetContentType(fiber.MIMEApplicationForm)
			return nil
		}))
	var problem struct {
		Errors []FieldError `json:"errors"`
	}
	require.NoError(t, json.Unmarshal([]byte(apptest.Body(t, apptest.Expect(t, app,
		strictPost("/transformed", fiber.MIMEApplicationJSON, "{}"), fiber.StatusBadRequest))), &problem))
	require.Equal(t, "name", problem.Errors[0].Field)
}

func Test_OpenAPI_ValidationErrorKeepsTheDefaultErrorHandlerAnswer(t *testing.T) {
	t.Parallel()
	errs := fakeValidationErrors{fakeFieldError{namespace: "searchRequest.Q", field: "Q", tag: "required"}}
	for answer, err := range map[string]error{
		"Bad request: Key: 'searchRequest.Q' failed on 'required'": errs,
		"check the query": errors.Join(fiber.NewError(fiber.StatusBadRequest, "check the query"), errs),
	} {
		app := fiber.New(fiber.Config{StructValidator: fixedValidator{err: err}})
		Typed(app, fiber.MethodGet, "/", func(_ fiber.Ctx, _ *searchRequest) (*Empty, error) { return &Empty{}, nil })
		apptest.ExpectBody(t, app, "/", fiber.StatusBadRequest, answer)
	}

	var captured error
	app := fiber.New(fiber.Config{StructValidator: fixedValidator{err: errs}, ErrorHandler: func(c fiber.Ctx, err error) error {
		captured = err
		return fiber.DefaultErrorHandler(c, err)
	}})
	Typed(app, fiber.MethodGet, "/", func(_ fiber.Ctx, _ *searchRequest) (*Empty, error) { return &Empty{}, nil })
	apptest.Expect(t, app, "/", fiber.StatusBadRequest)
	ve, ok := errors.AsType[*ValidationError](captured)
	require.True(t, ok)
	require.Equal(t, []FieldError{{Field: "q", In: "query", Rule: "required", Detail: "is required"}}, ve.Fields)
	_, ok = errors.AsType[fakeValidationErrors](captured)
	require.True(t, ok, "the validator's error is wrapped")
	fe, ok := errors.AsType[*fiber.Error](captured)
	require.True(t, ok)
	require.Equal(t, fiber.StatusBadRequest, fe.Code)
}

// A request can fail validation in any number of fields, such as one per item of a list. Its answer lists the first ones,
// and so does its text.
func Test_OpenAPI_ValidationErrorListsTheFirstFields(t *testing.T) {
	t.Parallel()
	errs := make(fakeValidationErrors, 5*maxFieldErrors)
	for i := range errs {
		errs[i] = fakeFieldError{namespace: fmt.Sprintf("validatedUser.Items[%d].SKU", i), field: "SKU", tag: "required"}
	}
	var text string
	app := fiber.New(fiber.Config{StructValidator: fixedValidator{err: errs}, ErrorHandler: func(c fiber.Ctx, err error) error {
		text = err.Error()
		return ProblemErrorHandler(c, err)
	}})
	Typed(app, fiber.MethodPost, "/typed/:id", func(_ fiber.Ctx, _ *validatedUser) (*Empty, error) { return &Empty{}, nil })
	app.Post("/plain", func(fiber.Ctx) error { return errs })

	for path, last := range map[string]string{"/typed/1": "items[99].sku", "/plain": "SKU"} {
		var problem struct {
			Errors []FieldError `json:"errors"`
		}
		body := apptest.BodyBytes(t, apptest.Expect(t, app, rfJSONPost(path, `{}`), fiber.StatusBadRequest))
		require.NoError(t, json.Unmarshal(body, &problem))
		require.Len(t, problem.Errors, maxFieldErrors, path)
		require.Equal(t, last, problem.Errors[maxFieldErrors-1].Field)
		if path == "/typed/1" {
			require.True(t, strings.HasPrefix(text, "Bad request: items[0].sku is required\nitems[1].sku is required\n"), text)
			require.Equal(t, maxFieldErrors-1, strings.Count(text, "\n"))
		}
	}
}

func Test_OpenAPI_ValidatorErrorsWithoutFieldsStayAPlainBadRequest(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{StructValidator: fixedValidator{err: errors.New("rejected")}, ErrorHandler: ProblemErrorHandler})
	Typed(app, fiber.MethodGet, "/", func(_ fiber.Ctx, _ *searchRequest) (*Empty, error) { return &Empty{}, nil })
	resp := apptest.Expect(t, app, "/", fiber.StatusBadRequest)
	require.JSONEq(t, `{"title":"Bad Request","status":400,"detail":"Bad request: rejected"}`, apptest.Body(t, resp))
}

func Test_OpenAPI_ProblemErrorHandlerListsAValidatorErrorOfAPlainHandler(t *testing.T) {
	t.Parallel()
	errs := fakeValidationErrors{fakeFieldError{namespace: "Login.Email", field: "email", tag: "email"}}
	app := fiber.New(fiber.Config{ErrorHandler: ProblemErrorHandler})
	app.Post("/login", func(fiber.Ctx) error { return fmt.Errorf("bind: %w", errs) })
	resp := apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/login"), fiber.StatusBadRequest)
	require.JSONEq(t, `{"title":"Bad Request","status":400,"detail":"The request failed validation.",
		"errors":[{"field":"email","rule":"email","detail":"must be a valid email"}]}`, apptest.Body(t, resp))
}

func Test_OpenAPI_FieldDetail(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ rule, param, want string }{
		{"required", "", "is required"},
		{"gt", "0", "must be greater than 0"},
		{"lt", "9", "must be less than 9"},
		{"len", "4", "must have length 4"},
		{"eq", "x", "must equal x"},
		{"ne", "x", "must not equal x"},
		{"oneof", "a b", "must be one of: a b"},
		{"uuid", "", "must be a valid uuid"},
		{"alphanum", "", "must match the alphanum pattern"},
		{"custom", "", "failed the custom rule"},
	} {
		require.Equal(t, tc.want, fieldDetail(tc.rule, tc.param), tc.rule)
	}
}

func Test_OpenAPI_ValidatorFieldErrorsSearchesWrappedErrors(t *testing.T) {
	t.Parallel()
	errs := fakeValidationErrors{fakeFieldError{tag: "required"}}
	require.Len(t, validatorFieldErrors(errors.Join(errors.New("other"), fmt.Errorf("w: %w", errs))), 1)
	require.Nil(t, validatorFieldErrors(errors.Join(errors.New("a"), errors.New("b"))))
	require.Nil(t, validatorFieldErrors(fakeValidationErrors{}), "an empty slice holds no fields")
	require.Nil(t, validatorFieldErrors(stringsError{"a"}), "a slice of something else is no field list")
}

// stringsError is an error that is a slice, but not of field errors.
type stringsError []string

func (e stringsError) Error() string { return strings.Join(e, ",") }

func Test_OpenAPI_HandBuiltValidationError(t *testing.T) {
	t.Parallel()
	fields := []FieldError{{Field: "name", In: "body", Rule: "required", Detail: "is required"}}
	handler := func(fiber.Ctx) error { return &ValidationError{Fields: fields} }

	app := fiber.New()
	app.Get("/", handler)
	apptest.ExpectBody(t, app, "/", fiber.StatusBadRequest, "Bad request: the request failed validation")

	app = fiber.New(fiber.Config{ErrorHandler: ProblemErrorHandler})
	app.Get("/", handler)
	require.JSONEq(t, `{"title":"Bad Request","status":400,"detail":"The request failed validation.",
		"errors":[{"field":"name","in":"body","rule":"required","detail":"is required"}]}`,
		apptest.Body(t, apptest.Expect(t, app, "/", fiber.StatusBadRequest)))
	require.Len(t, (&ValidationError{}).Unwrap(), 1, "no validator error to unwrap")
}

type sourcedEmail struct {
	Items map[string]validatedItem `json:"items"`
	Email string                   `json:"email" query:"e" header:"X-Email"`
}

func Test_OpenAPI_ValidationErrorsReportTheSuppliedSourceAndMapKeys(t *testing.T) {
	t.Parallel()
	errs := fakeValidationErrors{
		fakeFieldError{namespace: "sourcedEmail.Email", field: "Email", tag: "email"},
		fakeFieldError{namespace: "sourcedEmail.Items[a.b].SKU", field: "SKU", tag: "required"},
	}
	app := fiber.New(fiber.Config{StructValidator: fixedValidator{err: errs}, ErrorHandler: ProblemErrorHandler})
	Typed(app, fiber.MethodPost, "/", func(_ fiber.Ctx, _ *sourcedEmail) (*Empty, error) { return &Empty{}, nil })
	var problem struct {
		Errors []FieldError `json:"errors"`
	}
	body := apptest.Body(t, apptest.Expect(t, app, rfJSONPost("/?e=good", `{"email":"bad"}`), fiber.StatusBadRequest))
	require.NoError(t, json.Unmarshal([]byte(body), &problem))
	require.Equal(t, []FieldError{
		{Field: "email", In: "body", Rule: "email", Detail: "must be a valid email"},
		{Field: "items[a.b].sku", In: "body", Rule: "required", Detail: "is required"},
	}, problem.Errors, "the body supplied the rejected value, and a dot inside a map key is no separator")
	body = apptest.Body(t, apptest.Expect(t, app, rfJSONPost("/?e=bad", `{}`), fiber.StatusBadRequest))
	require.NoError(t, json.Unmarshal([]byte(body), &problem))
	require.Equal(t, FieldError{Field: "e", In: "query", Rule: "email", Detail: "must be a valid email"}, problem.Errors[0], "only the query supplied it")
	headerOnly := rfJSONPost("/", `{}`)
	headerOnly.Header.Set("X-Email", "bad")
	body = apptest.Body(t, apptest.Expect(t, app, headerOnly, fiber.StatusBadRequest))
	require.NoError(t, json.Unmarshal([]byte(body), &problem))
	require.Equal(t, FieldError{Field: "X-Email", In: "header", Rule: "email", Detail: "must be a valid email"}, problem.Errors[0],
		"the header supplied it, though the query tag comes first")
	body = apptest.Body(t, apptest.Expect(t, app, rfJSONPost("/", `{}`), fiber.StatusBadRequest))
	require.NoError(t, json.Unmarshal([]byte(body), &problem))
	require.Equal(t, FieldError{Field: "e", In: "query", Rule: "email", Detail: "must be a valid email"}, problem.Errors[0],
		"no source supplied it: the first parameter tag names it")
	require.Equal(t, []string{"A", "B[x.y]", "C"}, namespaceSegments("A.B[x.y].C"))

	app = fiber.New(fiber.Config{ErrorHandler: ProblemErrorHandler, StructValidator: fixedValidator{err: fakeValidationErrors{
		fakeFieldError{namespace: "sharedRequest.ID", field: "ID", tag: "gte", param: "1"},
	}}})
	Typed(app, fiber.MethodPost, "/users/:id", func(_ fiber.Ctx, _ *sharedRequest) (*Empty, error) { return &Empty{}, nil })
	body = apptest.Body(t, apptest.Expect(t, app, rfJSONPost("/users/0", `{"id":2}`), fiber.StatusBadRequest))
	require.NoError(t, json.Unmarshal([]byte(body), &problem))
	require.Equal(t, []FieldError{{Field: "id", In: "path", Rule: "gte", Param: "1", Detail: "must be at least 1"}}, problem.Errors,
		"the path supplied the zero, whatever the body says")
}

// SourcedInner is embedded in sourcedOuter, whose own Email shares its Go name.
type SourcedInner struct {
	Email string `query:"e" header:"X-E"`
}

type sourcedOuter struct {
	SourcedInner
	Email string `header:"X-E"`
}

func Test_OpenAPI_ValidationErrorsTellApartFieldsOfOneName(t *testing.T) {
	t.Parallel()
	errs := fakeValidationErrors{fakeFieldError{namespace: "sourcedOuter.SourcedInner.Email", field: "Email", tag: "email"}}
	app := fiber.New(fiber.Config{StructValidator: fixedValidator{err: errs}, ErrorHandler: ProblemErrorHandler})
	Typed(app, fiber.MethodGet, "/", func(_ fiber.Ctx, _ *sourcedOuter) (*Empty, error) { return &Empty{}, nil })
	req := apptest.Req(fiber.MethodGet, "/?e=bad", apptest.WithHeader("X-E", "good"))
	var problem struct {
		Errors []FieldError `json:"errors"`
	}
	require.NoError(t, json.Unmarshal([]byte(apptest.Body(t, apptest.Expect(t, app, req, fiber.StatusBadRequest))), &problem))
	require.Equal(t, FieldError{Field: "e", In: "query", Rule: "email", Detail: "must be a valid email"}, problem.Errors[0],
		"the embedded field was set from the query; the header set the outer field of the same name")
}

type validatedFilter struct {
	Limit    *validatedLimit   `query:"limit" header:"Limit" cookie:"limit"`
	Labels   map[string]string `query:"labels" header:"Labels" cookie:"labels"`
	Tags     []string          `query:"tags" header:"Tags" cookie:"tags"`
	MinPrice int               `json:"price" query:"min_price" header:"Min-Price" cookie:"min_price"`
	Untagged int               `json:"untagged"`
	ValidatedRange
	ValidatedPage `query:"page"`
}

// validatedSpan embeds two structs that are read from one text each, so the name in their tag is one of a field.
type validatedSpan struct {
	ValidatedFrom `query:"from" header:"From" cookie:"from"`
	ValidatedTo   `query:"to" header:"To" cookie:"to"`
}

type (
	ValidatedFrom struct{ validatedDay }
	ValidatedTo   struct{ validatedDay }
	validatedDay  struct{ day string }
)

func (d *validatedDay) UnmarshalText(text []byte) error {
	d.day = string(text)
	return nil
}

type ValidatedRange struct {
	From int `json:"from_json" query:"from" header:"From" cookie:"from"`
}

type validatedLimit struct {
	Max int `query:"max" header:"Max" cookie:"max"`
}

type validatedSearch struct {
	Items         []validatedFilter `query:"items"`
	Listed        []validatedFilter `header:"X-Listed"`
	QuerySpan     validatedSpan     `query:"span"`
	HeaderSpan    validatedSpan     `header:"X-Span"`
	CookieSpan    validatedSpan     `cookie:"span"`
	Query         validatedFilter   `query:"filter"`
	Header        validatedFilter   `header:"X-Filter"`
	Cookie        validatedFilter   `cookie:"filter"`
	ID            int               `uri:"ID"`
	ValidatedPage `query:"page"`
}

// ValidatedPage is embedded with a tag, and the binder reads its fields below that name.
type ValidatedPage struct {
	Size int `query:"size"`
}

// A nested parameter is named by the tags of its location, in the form the binder reads.
func Test_OpenAPI_ValidationErrorsNameNestedParameters(t *testing.T) {
	t.Parallel()
	fields := []struct{ namespace, in, name string }{
		{"Query.MinPrice", "query", "filter[min_price]"},
		{"Query.Untagged", "query", "filter[Untagged]"},
		{"Query.Limit.Max", "query", "filter[limit][max]"},
		{"Query.Labels[a.b]", "query", "filter[labels][a.b]"},
		{"Query.Tags[1]", "query", "filter[tags][1]"},
		{"Query.ValidatedRange.From", "query", "filter[from]"},
		{"Query.Gone", "query", "filter[Gone]"},
		{"Query", "query", "filter"},
		{"Items[2].MinPrice", "query", "items[2][min_price]"},
		{"Items[2]", "query", "items[2]"},
		{"Header.MinPrice", "header", "X-Filter.Min-Price"},
		{"Header.Limit.Max", "header", "X-Filter.Limit.Max"},
		{"Header.Labels[a]", "header", "X-Filter.Labels.a"},
		{"Header.Tags[1]", "header", "X-Filter.Tags[1]"},
		{"HeaderSpan.ValidatedFrom", "header", "X-Span.From"},
		{"Listed[0].ValidatedRange.From", "header", "X-Listed.0.From"},
		{"Cookie.MinPrice", "cookie", "filter.min_price"},
		{"Cookie.Limit.Max", "cookie", "filter.limit.max"},
		{"CookieSpan.ValidatedTo", "cookie", "span.to"},
		{"ValidatedPage.Size", "query", "page[size]"},
		{"Query.ValidatedPage.Size", "query", "filter[page][size]"},
		{"QuerySpan.ValidatedFrom", "query", "span[from]"},
		{"ID", "path", "id"},
	}
	errs := make(fakeValidationErrors, 0, len(fields))
	want := make([]FieldError, 0, len(fields))
	for _, field := range fields {
		errs = append(errs, fakeFieldError{namespace: "validatedSearch." + field.namespace, field: "x", tag: "required"})
		want = append(want, FieldError{Field: field.name, In: field.in, Rule: "required", Detail: "is required"})
	}
	var got []FieldError
	app := fiber.New(fiber.Config{StructValidator: fixedValidator{err: errs}, ErrorHandler: func(c fiber.Ctx, err error) error {
		ve, ok := errors.AsType[*ValidationError](err)
		if ok {
			got = ve.Fields
		}
		return c.SendStatus(fiber.StatusBadRequest)
	}})
	Typed(app, fiber.MethodGet, "/search/:id", func(_ fiber.Ctx, _ *validatedSearch) (*Empty, error) { return &Empty{}, nil })
	apptest.Expect(t, app, "/search/1", fiber.StatusBadRequest)
	require.Equal(t, want, got)

	// The binder reads these names.
	bound, err := bindFrom[validatedSearch](t, "query", "filter[limit][max]", "1", "filter[from]", "2", "items[1][min_price]", "3")
	require.NoError(t, err)
	require.Equal(t, 1, bound.Query.Limit.Max)
	require.Equal(t, 2, bound.Query.From)
	require.Equal(t, 3, bound.Items[1].MinPrice)
	bound, err = bindFrom[validatedSearch](t, "header", "X-Filter.Limit.Max", "1", "X-Listed.0.From", "2", "X-Span.From", "3")
	require.NoError(t, err)
	require.Equal(t, 1, bound.Header.Limit.Max)
	require.Equal(t, 2, bound.Listed[0].From)
	require.Equal(t, "3", bound.HeaderSpan.ValidatedFrom.day)
}

type WireAddress struct {
	Street string `json:"street" msgpack:"st"`
}

type wireNamed struct {
	WireAddress `json:"address"`

	Name string `json:"name" cbor:"n" msgpack:"m"`
	Kind string `json:"kind"`
}

func Test_OpenAPI_ValidationErrorsNameCBORAndMsgPackFields(t *testing.T) {
	t.Parallel()
	errs := fakeValidationErrors{
		fakeFieldError{namespace: "wireNamed.Name", field: "Name", tag: "required"},
		fakeFieldError{namespace: "wireNamed.Kind", field: "Kind", tag: "required"},
		fakeFieldError{namespace: "wireNamed.WireAddress.Street", field: "Street", tag: "required"},
	}
	for _, tc := range []struct {
		encode    func(any) ([]byte, error)
		mediaType string
		names     []string
	}{
		{mediaType: fiber.MIMEApplicationJSON, encode: json.Marshal, names: []string{"name", "kind", "address.street"}},
		{mediaType: fiber.MIMEApplicationCBOR, encode: cbor.Marshal, names: []string{"n", "kind", "address.street"}},
		{mediaType: fiber.MIMEApplicationMsgPack, encode: msgpack.Marshal, names: []string{"m", "Kind", "st"}},
	} {
		t.Run(tc.mediaType, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{
				StructValidator: fixedValidator{err: errs}, ErrorHandler: ProblemErrorHandler, CBORDecoder: cbor.Unmarshal, MsgPackDecoder: msgpack.Unmarshal,
			})
			Typed(app, fiber.MethodPost, "/x", func(_ fiber.Ctx, _ *wireNamed) (*Empty, error) { return &Empty{}, nil })
			data, err := tc.encode(wireNamed{Name: "a"})
			require.NoError(t, err)
			req := strictPost("/x", tc.mediaType, string(data))
			var problem struct {
				Errors []FieldError `json:"errors"`
			}
			require.NoError(t, json.Unmarshal([]byte(apptest.Body(t, apptest.Expect(t, app, req, fiber.StatusBadRequest))), &problem))
			names := make([]string, 0, len(problem.Errors))
			for i := range problem.Errors {
				names = append(names, problem.Errors[i].Field)
			}
			require.Equal(t, tc.names, names)
		})
	}
}
