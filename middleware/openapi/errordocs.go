package openapi

import (
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

// ErrorDoc documents an error response a route can answer with.
type ErrorDoc struct {
	// Description says when the route answers with it; empty uses the text of the status.
	Description string
	// Status is the response's status code, from 400 to 599.
	Status int
	// validation marks a validator's own error, which ProblemErrorHandler answers with 400 and any other error
	// handler, which knows nothing of it, with 500: the document picks by Config.ProblemDetails.
	validation bool
}

// ErrorDocProvider is implemented by an error that documents the error responses it is answered with, for
// [RouteDoc.ErrorsFrom] and [WithErrorsFrom]: a domain error that stands for several statuses, or one whose
// error handler writes a status the error does not carry.
type ErrorDocProvider interface {
	ErrorDocs() []ErrorDoc
}

// Errors documents error responses of the route by status, each with the text of its status as the
// description and the error media type and schema of the config (ErrorProduces, ErrorSchema). A response the
// route documents itself for a status wins. It panics on a status outside 400–599.
func (d *RouteDoc) Errors(statuses ...int) *RouteDoc {
	docs := make([]ErrorDoc, len(statuses))
	for i, status := range statuses {
		docs[i] = ErrorDoc{Status: status}
	}
	return d.apply(docAddErrors(docs))
}

// ErrorsFrom documents the error responses the route answers with when it returns errs, as [RouteDoc.Errors]
// does: an [ErrorDocProvider] documents what it lists, a [*ProblemError] its status and title, a [*fiber.Error]
// its code and message, and any other error a 500, which is what an error handler answers it with. It panics
// on a nil error, and on a status outside 400–599.
func (d *RouteDoc) ErrorsFrom(errs ...error) *RouteDoc {
	var docs []ErrorDoc
	for _, err := range errs {
		docs = append(docs, errorDocsOf(err)...)
	}
	return d.apply(docAddErrors(docs))
}

// WithErrors documents error responses of a typed route by status, as [RouteDoc.Errors] does.
func WithErrors(statuses ...int) TypedOption {
	return func(c *typedConfig) {
		for _, status := range statuses {
			c.errors = append(c.errors, ErrorDoc{Status: status})
		}
	}
}

// WithErrorsFrom documents the error responses a typed route answers with when its handler returns errs, as
// [RouteDoc.ErrorsFrom] does:
//
//	var ErrUserNotFound = fiber.NewError(fiber.StatusNotFound, "No user has this ID")
//
//	openapi.Typed(app, fiber.MethodGet, "/users/:id", getUser, openapi.WithErrorsFrom(ErrUserNotFound))
func WithErrorsFrom(errs ...error) TypedOption {
	return func(c *typedConfig) {
		for _, err := range errs {
			c.errors = append(c.errors, errorDocsOf(err)...)
		}
	}
}

// errorDocsOf is what an error documents. It panics on a nil error.
func errorDocsOf(err error) []ErrorDoc {
	if err == nil {
		panic("openapi: ErrorsFrom got a nil error")
	}
	var provider ErrorDocProvider
	if errors.As(err, &provider) {
		return slices.Clone(provider.ErrorDocs())
	}
	if pe, ok := errors.AsType[*ProblemError](err); ok && pe != nil {
		status := problemStatus(pe.Status)
		return []ErrorDoc{{Status: status, Description: pe.Title}}
	}
	if fe, ok := errors.AsType[*fiber.Error](err); ok && fe != nil {
		status := problemStatus(fe.Code)
		description := fe.Message
		if description == utils.StatusMessage(status) {
			description = ""
		}
		return []ErrorDoc{{Status: status, Description: description}}
	}
	if validatorFieldErrors(err) != nil {
		return []ErrorDoc{{Status: fiber.StatusBadRequest, Description: "The request failed validation.", validation: true}}
	}
	// The message of any other error is internal: an error handler answers it with a 500 that does not show it.
	return []ErrorDoc{{Status: fiber.StatusInternalServerError}}
}

func docAddErrors(docs []ErrorDoc) func(op *Operation) {
	for _, doc := range docs {
		if doc.Status < 400 || doc.Status > 599 {
			panic("openapi: an error response needs a status from 400 to 599, got " + strconv.Itoa(doc.Status))
		}
	}
	return func(op *Operation) {
		op.Errors = append(op.Errors, docs...)
	}
}

// errorDescriptions merges error docs by status, a validator's error as validationStatus, the status the documented
// error handler answers it with (see ErrorDoc): the distinct descriptions of a status are joined, in the order
// they were documented, and a status with none gets its status text.
func errorDescriptions(docs []ErrorDoc, validationStatus int) map[string]string {
	if len(docs) == 0 {
		return nil
	}
	byStatus := make(map[int][]string, len(docs))
	for _, doc := range docs {
		if doc.validation && validationStatus != doc.Status {
			doc = ErrorDoc{Status: validationStatus}
		}
		descriptions := byStatus[doc.Status]
		if doc.Description != "" && !slices.Contains(descriptions, doc.Description) {
			descriptions = append(descriptions, doc.Description)
		}
		byStatus[doc.Status] = descriptions
	}
	out := make(map[string]string, len(byStatus))
	for status, descriptions := range byStatus {
		description := strings.Join(descriptions, "; ")
		if description == "" {
			description = utils.StatusMessage(status)
		}
		out[strconv.Itoa(status)] = description
	}
	return out
}
