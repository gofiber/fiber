package openapi

// Tests for problem.go: the Problem type, ProblemErrorHandler and Config.ProblemDetails.

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"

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
