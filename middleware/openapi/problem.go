package openapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

// MIMEApplicationProblemJSON is the media type of an RFC 9457 problem details document.
const MIMEApplicationProblemJSON = "application/problem+json"

// Problem is an RFC 9457 problem details object. [ProblemErrorHandler] writes one for every error, and
// Config.ProblemDetails documents error responses with its schema.
//
// Extensions holds extension members, written beside the standard ones; a key that names a standard member
// (type, title, status, detail or instance) is left out, so an extension cannot change what the standard
// members say.
type Problem struct {
	// Extensions are extension members, such as the fields of a validation error.
	Extensions map[string]any `json:"-"`
	// Type is a URI reference that identifies the problem type; empty means "about:blank".
	Type string `json:"type,omitempty"`
	// Title is a short, human-readable summary of the problem type.
	Title string `json:"title,omitempty"`
	// Detail is a human-readable explanation specific to this occurrence of the problem.
	Detail string `json:"detail,omitempty"`
	// Instance is a URI reference that identifies this occurrence of the problem.
	Instance string `json:"instance,omitempty"`
	// Status is the HTTP status code of the response the problem is written in.
	Status int `json:"status,omitempty"`
}

// The standard members of a problem details object, and the schema keywords its schema uses.
const (
	memberType     = "type"
	memberTitle    = "title"
	memberStatus   = "status"
	memberDetail   = "detail"
	memberInstance = "instance"
	keyDescription = "description"
	// memberErrors is the extension member that lists the fields of a request that failed validation.
	memberErrors = "errors"
)

// problemMembers are the standard members of a problem details object, which an extension cannot replace.
var problemMembers = [...]string{memberType, memberTitle, memberStatus, memberDetail, memberInstance}

// MarshalJSON writes the standard members that are set and the extension members.
//
//nolint:gocritic // hugeParam: a value receiver (revive marshal-receiver) also marshals a Problem value.
func (p Problem) MarshalJSON() ([]byte, error) {
	out := make(map[string]any, len(p.Extensions)+len(problemMembers))
	maps.Copy(out, p.Extensions)
	for _, member := range problemMembers {
		delete(out, member)
	}
	for member, value := range map[string]string{memberType: p.Type, memberTitle: p.Title, memberDetail: p.Detail, memberInstance: p.Instance} {
		if value != "" {
			out[member] = value
		}
	}
	if p.Status != 0 {
		out[memberStatus] = p.Status
	}
	data, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("openapi: marshal problem: %w", err)
	}
	return data, nil
}

// OpenAPISchema describes a problem details object, extension members included.
func (Problem) OpenAPISchema() map[string]any {
	property := func(typ, description string) map[string]any {
		return map[string]any{schemaKeyType: typ, keyDescription: description}
	}
	uriReference := func(description string) map[string]any {
		schema := property(schemaTypeString, description)
		schema[schemaKeyFormat] = "uri-reference"
		return schema
	}
	status := property(schemaTypeInteger, "The HTTP status code of the response.")
	status[schemaKeyMinimum], status[schemaKeyMaximum] = 100, 599
	return map[string]any{
		schemaKeyType:  schemaTypeObject,
		keyDescription: "An RFC 9457 problem details object.",
		schemaKeyProperties: map[string]any{
			memberType:     uriReference(`A URI reference that identifies the problem type; "about:blank" when absent.`),
			memberTitle:    property(schemaTypeString, "A short, human-readable summary of the problem type."),
			memberStatus:   status,
			memberDetail:   property(schemaTypeString, "A human-readable explanation specific to this occurrence of the problem."),
			memberInstance: uriReference("A URI reference that identifies this occurrence of the problem."),
			memberErrors: map[string]any{
				schemaKeyType:  schemaTypeArray,
				keyDescription: "The fields of a request that failed validation.",
				schemaKeyItems: map[string]any{
					schemaKeyType: schemaTypeObject,
					schemaKeyProperties: map[string]any{
						"field":      property(schemaTypeString, "The field's path in the body, or the parameter's name."),
						"in":         map[string]any{schemaKeyType: schemaTypeString, schemaKeyEnum: []any{locationBody, "path", "query", "header", "cookie"}},
						"rule":       property(schemaTypeString, "The validation rule that failed."),
						"param":      property(schemaTypeString, "The rule's parameter."),
						memberDetail: property(schemaTypeString, "What the field must be."),
					},
					schemaKeyRequired: []any{"field", memberDetail},
				},
			},
		},
		schemaKeyAdditional: true,
	}
}

// ProblemError is an error that [ProblemErrorHandler] answers with its Problem, for a handler that sets the
// type, the detail or extension members itself:
//
//	return &openapi.ProblemError{Problem: openapi.Problem{
//	    Type:   "https://example.com/problems/out-of-stock",
//	    Title:  "Out of stock",
//	    Status: fiber.StatusConflict,
//	}}
type ProblemError struct {
	Problem
}

// Error returns the problem's detail, or else its title, or else the text of its status.
func (e *ProblemError) Error() string {
	switch {
	case e.Detail != "":
		return e.Detail
	case e.Title != "":
		return e.Title
	default:
		return utils.StatusMessage(problemStatus(e.Status))
	}
}

// ProblemErrorHandler is a fiber.ErrorHandler that answers every error with an RFC 9457 problem details
// document (application/problem+json):
//
//   - a [*ValidationError] is a 400 that lists the fields that failed under "errors" (field, in, rule, param and
//     detail), as is an error in the shape of go-playground/validator's ValidationErrors, which c.Bind()
//     returns as it is; the values of the fields are never written;
//   - a [*ProblemError] is written as its Problem; an unset title becomes the text of its status;
//   - a [*fiber.Error] gets its code as the status, the status text as the title, and its message as the
//     detail when it says more than the title;
//   - any other error is a 500 whose message is not written, as it may hold internal details.
//
// A status outside 100–599 is answered as 500, and the status member always equals the status sent; a status that
// has no body (1xx, 204, 205, 304) is sent without the document. Install it
// with fiber.Config{ErrorHandler: openapi.ProblemErrorHandler}, and set Config.ProblemDetails to document it.
func ProblemErrorHandler(c fiber.Ctx, err error) error {
	problem := problemFor(err)
	if bodylessStatus(problem.Status) {
		// A 1xx, 204, 205 or 304 cannot carry the document (RFC 9110), so it is sent as the bare status.
		return c.Status(problem.Status).Send(nil)
	}
	return c.Status(problem.Status).JSON(&problem, MIMEApplicationProblemJSON)
}

// problemFor is the problem ProblemErrorHandler writes for err.
func problemFor(err error) Problem {
	// Before *fiber.Error, which a ValidationError wraps.
	if ve, ok := errors.AsType[*ValidationError](err); ok && ve != nil {
		return validationProblem(ve.Fields)
	}
	if pe, ok := errors.AsType[*ProblemError](err); ok && pe != nil {
		problem := pe.Problem
		problem.Status = problemStatus(problem.Status)
		if problem.Title == "" {
			problem.Title = utils.StatusMessage(problem.Status)
		}
		return problem
	}
	if fe, ok := errors.AsType[*fiber.Error](err); ok && fe != nil {
		problem := Problem{Status: problemStatus(fe.Code)}
		problem.Title = utils.StatusMessage(problem.Status)
		if fe.Message != problem.Title {
			problem.Detail = fe.Message
		}
		return problem
	}
	// A validator's error returned as it is, as c.Bind() does: a client error, described without the values.
	if fields := validatorFieldErrors(err); fields != nil {
		return validationProblem(fieldErrorsFor(fields, nil, "", nil))
	}
	return Problem{Status: fiber.StatusInternalServerError, Title: utils.StatusMessage(fiber.StatusInternalServerError)}
}

// validationProblem is the 400 problem of a request whose fields failed validation, listed under "errors".
func validationProblem(fields []FieldError) Problem {
	problem := Problem{
		Status: fiber.StatusBadRequest,
		Title:  utils.StatusMessage(fiber.StatusBadRequest),
		Detail: "The request failed validation.",
	}
	if len(fields) > 0 {
		problem.Extensions = map[string]any{memberErrors: fields}
	}
	return problem
}

// problemStatus is the status a problem is sent with: status itself, or 500 when it is no HTTP status code.
func problemStatus(status int) int {
	if status < 100 || status > 599 {
		return fiber.StatusInternalServerError
	}
	return status
}
