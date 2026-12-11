package openapi

// Tests for errordocs.go: error responses documented by status, from errors and through Typed.

import (
	"errors"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/keyauth"

	"github.com/stretchr/testify/require"
)

// stockError documents the two statuses its error handler answers it with.
type stockError struct{}

func (stockError) Error() string { return "out of stock" }

func (stockError) ErrorDocs() []ErrorDoc {
	return []ErrorDoc{{Status: fiber.StatusConflict, Description: "The item is out of stock"}, {Status: fiber.StatusGone}}
}

var errUserNotFound = fiber.NewError(fiber.StatusNotFound, "No user has this ID")

func Test_OpenAPI_ErrorsDocumentErrorResponses(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Doc(app.Get("/users/:id", listUsers)).Errors(fiber.StatusNotFound, fiber.StatusConflict)
	Doc(app.Post("/orders", listUsers)).
		Returns(fiber.StatusCreated, negotiatedPet{}).
		Response(fiber.StatusConflict, "Declared by the route").
		ErrorsFrom(
			errUserNotFound,
			fiber.ErrNotFound, // the same status: its message is the status text, so it adds nothing
			stockError{},
			&ProblemError{Problem: Problem{Status: fiber.StatusPaymentRequired, Title: "Payment required"}},
			&ProblemError{}, // no status: answered as a 500
			errors.New("db down"),
		)
	spec := modelSpec(t, app)

	get := chainResponses(t, modelOperation(t, spec, "/users/{id}", "get"))
	require.ElementsMatch(t, []string{"200", "404", "409"}, rfKeys(get), "the default 200 stays")
	require.Equal(t, "Not Found", requireMap(t, get["404"])["description"])
	require.Contains(t, requireMap(t, requireMap(t, get["404"])["content"]), fiber.MIMETextPlainCharsetUTF8, "the error media type")

	post := chainResponses(t, modelOperation(t, spec, "/orders", "post"))
	require.ElementsMatch(t, []string{"201", "402", "404", "409", "410", "500"}, rfKeys(post))
	for status, description := range map[string]string{
		"402": "Payment required",
		"404": "No user has this ID",
		"409": "Declared by the route",
		"410": "Gone",
		"500": "Internal Server Error", // never the message of a plain error
	} {
		require.Equal(t, description, requireMap(t, post[status])["description"], status)
	}
}

func Test_OpenAPI_ErrorsUseTheProblemSchemaAndKeepMiddlewareHeaders(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Doc(app.Get("/users", keyauth.New(keyauth.Config{Validator: func(fiber.Ctx, string) (bool, error) { return true, nil }}), listUsers)).
		ErrorsFrom(&ProblemError{Problem: Problem{Status: fiber.StatusUnauthorized, Title: "Unknown key"}})
	resp := rfResp(t, modelSpec(t, app, Config{ProblemDetails: true}), "/users", "get", "401")
	require.Equal(t, "Unknown key", resp["description"], "the route's description wins over the middleware's")
	require.Contains(t, chainHeaders(t, resp), "WWW-Authenticate", "the middleware still adds its header")
	require.Equal(t, componentRef("Problem"), requireMap(t, requireMap(t, requireMap(t, resp["content"])[MIMEApplicationProblemJSON])["schema"]))
}

func Test_OpenAPI_TypedWithErrors(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodGet, "/users/:id", func(_ fiber.Ctx, _ *searchRequest) (*userResponse, error) { return nil, errUserNotFound },
		WithErrors(fiber.StatusForbidden), WithErrorsFrom(errUserNotFound, stockError{}))
	responses := chainResponses(t, modelOperation(t, modelSpec(t, app), "/users/{id}", "get"))
	require.ElementsMatch(t, []string{"200", "403", "404", "409", "410"}, rfKeys(responses))
	require.Equal(t, "No user has this ID", requireMap(t, responses["404"])["description"])
	for _, route := range app.GetRoutes() {
		if route.Method == fiber.MethodGet && route.Path == "/users/:id" {
			require.Len(t, OperationOf(&route).Errors, 4)
		}
	}
}

func Test_OpenAPI_ErrorDescriptionsJoinDistinctOnes(t *testing.T) {
	t.Parallel()
	require.Nil(t, errorDescriptions(nil, 500))
	require.Equal(t, map[string]string{"404": "No user; No order", "500": "Internal Server Error"}, errorDescriptions([]ErrorDoc{
		{Status: 404, Description: "No user"}, {Status: 404}, {Status: 404, Description: "No order"}, {Status: 404, Description: "No user"}, {Status: 500},
	}, 500))
}

func Test_OpenAPI_ErrorsRejectStatusesThatAreNoErrors(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	require.PanicsWithValue(t, "openapi: an error response needs a status from 400 to 599, got 200",
		func() { Doc(app.Get("/a", listUsers)).Errors(fiber.StatusOK) })
	require.PanicsWithValue(t, "openapi: an error response needs a status from 400 to 599, got 302",
		func() { Doc(app.Get("/b", listUsers)).ErrorsFrom(fiber.NewError(fiber.StatusFound)) })
	require.PanicsWithValue(t, "openapi: an error response needs a status from 400 to 599, got 600",
		func() {
			Typed(app, fiber.MethodGet, "/c", func(_ fiber.Ctx, _ *Empty) (*Empty, error) { return &Empty{}, nil }, WithErrors(600))
		})
	require.PanicsWithValue(t, "openapi: ErrorsFrom got a nil error", func() { Doc(app.Get("/d", listUsers)).ErrorsFrom(nil) })
}

// rawValidationErrors has the shape of go-playground/validator's ValidationErrors, without wrapping a *fiber.Error.
type rawValidationErrors []fieldErrorLike

func (rawValidationErrors) Error() string { return "invalid" }

func Test_OpenAPI_ErrorsFromAValidatorErrorFollowTheErrorHandler(t *testing.T) {
	t.Parallel()
	raw := rawValidationErrors{fakeFieldError{namespace: "R.Name", field: "Name", tag: "required"}}
	for problemDetails, status := range map[bool]string{true: "400", false: "500"} {
		app := fiber.New()
		Doc(app.Post("/", listUsers)).ErrorsFrom(raw)
		responses := chainResponses(t, modelOperation(t, modelSpec(t, app, Config{ProblemDetails: problemDetails}), "/", "post"))
		require.Contains(t, responses, status, "ProblemDetails=%v", problemDetails)
	}
}
