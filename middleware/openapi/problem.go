package openapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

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

// locationBody is the location of a field read from the request body.
const locationBody = "body"

// maxFieldErrors is how many of the fields that failed are listed. A request can fail in millions of them, such as one
// per item of a list, or per level of a type that contains itself, each with a longer path than the one before.
const maxFieldErrors = 100

// FieldError is one field that failed validation, as [ProblemErrorHandler] lists it under "errors".
type FieldError struct {
	// Field is the field's name as the client sends it: its path in the body (address.street, items[0].name)
	// or the name of the parameter, with the path to a field nested in it (filter[min] in the query, filter.min in
	// a header or a cookie).
	Field string `json:"field"`
	// In is where the field is read from: body, path, query, header or cookie; empty when unknown.
	In string `json:"in,omitempty"`
	// Rule is the validation rule that failed, such as required or min.
	Rule string `json:"rule,omitempty"`
	// Param is the rule's parameter, such as 3 for min=3.
	Param string `json:"param,omitempty"`
	// Detail says what the field must be.
	Detail string `json:"detail"`
}

// ValidationError is the error a typed route returns for a request that fails validation: a 400 that lists
// each field that failed. A handler may return one of its own, such as &ValidationError{Fields: fields}. It wraps the *fiber.Error the route answered with before, so an error handler that
// knows nothing of it, such as fiber's default one, answers the same 400 with the same message, and it wraps
// the validator's own error, for errors.As.
type ValidationError struct {
	cause      error
	badRequest *fiber.Error
	// Fields are the fields that failed, in the order the validator reported them: the first 100 of them.
	Fields []FieldError
}

// Error returns the message of the 400: "Bad request: " and the validator's message.
func (e *ValidationError) Error() string {
	return e.fiberError().Message
}

// Unwrap returns the 400 *fiber.Error and the validator's error.
func (e *ValidationError) Unwrap() []error {
	if e.cause == nil {
		return []error{e.fiberError()}
	}
	return []error{e.fiberError(), e.cause}
}

// fiberError is the 400 the error stands for; one built by hand, without it, is a generic 400.
func (e *ValidationError) fiberError() *fiber.Error {
	if e.badRequest == nil {
		return fiber.NewError(fiber.StatusBadRequest, "Bad request: the request failed validation")
	}
	return e.badRequest
}

// validatorFieldError is the part of a field error of github.com/go-playground/validator, read without
// depending on it: its ValidationErrors is a slice of values with these methods.
type validatorFieldError interface {
	Tag() string
	Param() string
	Field() string
	StructNamespace() string
}

// validatorFieldErrors returns the first field errors err holds, in the shape of go-playground/validator's
// ValidationErrors (a slice whose elements are field errors), searching what it wraps; nil when it holds none.
func validatorFieldErrors(err error) []validatorFieldError {
	for depth := 0; err != nil && depth < 32; depth++ {
		if fields := fieldErrorSlice(err); fields != nil {
			return fields
		}
		switch wrapped := err.(type) { //nolint:errorlint // walks the chain by hand, as the slice type is not known
		case interface{ Unwrap() error }:
			err = wrapped.Unwrap()
		case interface{ Unwrap() []error }:
			for _, inner := range wrapped.Unwrap() {
				if fields := validatorFieldErrors(inner); fields != nil {
					return fields
				}
			}
			return nil
		default:
			return nil
		}
	}
	return nil
}

func fieldErrorSlice(err error) []validatorFieldError {
	v := reflect.ValueOf(err)
	if v.Kind() != reflect.Slice || v.Len() == 0 {
		return nil
	}
	count := min(v.Len(), maxFieldErrors)
	fields := make([]validatorFieldError, 0, count)
	for i := range count {
		field, ok := reflect.TypeAssert[validatorFieldError](v.Index(i))
		if !ok {
			return nil
		}
		fields = append(fields, field)
	}
	return fields
}

// fieldDetail says what a field must be to pass rule.
func fieldDetail(rule, param string) string {
	switch rule {
	case "required":
		return "is required"
	case ruleMin, ruleGTE:
		return "must be at least " + param
	case "max", "lte":
		return "must be at most " + param
	case "gt":
		return "must be greater than " + param
	case "lt":
		return "must be less than " + param
	case ruleLen:
		return "must have length " + param
	case "eq":
		return "must equal " + param
	case "ne":
		return "must not equal " + param
	case ruleOneOf:
		return "must be one of: " + param
	}
	if _, isFormat := validateFormats[rule]; isFormat {
		return "must be a valid " + rule
	}
	if _, isPattern := validatePatterns[rule]; isPattern {
		return "must match the " + rule + " pattern"
	}
	return "failed the " + rule + " rule"
}

// fieldErrorsFor turns validator field errors into FieldErrors. With a request type it names each field as the
// client sends it, from the struct path the validator reports; without one, it uses the validator's field name.
func fieldErrorsFor(fields []validatorFieldError, req reflect.Type, bodyTag string, sources fieldSources) []FieldError {
	out := make([]FieldError, 0, len(fields))
	for _, field := range fields {
		fe := FieldError{Rule: field.Tag(), Param: field.Param(), Detail: fieldDetail(field.Tag(), field.Param())}
		if req != nil {
			fe.Field, fe.In = clientFieldPath(field.StructNamespace(), req, bodyTag, sources)
		}
		if fe.Field == "" {
			fe.Field = field.Field()
		}
		out = append(out, fe)
	}
	return out
}

// clientFieldPath maps a validator struct namespace (Request.Address.Street, Request.Items[0].Name) to the path
// the client sends the field under and where it is read from. The first segment names the struct, and is dropped;
// a segment the type does not have keeps its Go name.
//
// A field bound from several sources is reported where its value came from, as sources records it: the body, or
// the parameter location that supplied it. A field no source set (a missing required one) is reported as its first
// parameter tag declares it, else as a body field.
func clientFieldPath(namespace string, req reflect.Type, bodyTag string, sources fieldSources) (path, in string) { //nolint:nonamedreturns // two strings read better named
	segments := namespaceSegments(namespace)
	if len(segments) < 2 {
		return "", ""
	}
	segments = segments[1:]
	t := derefType(req)
	names := make([]pathSegment, 0, len(segments))
	tag := bodyTag // the tag that names the fields: the body's, then the location's once it is known
	top := true    // no segment named yet, so a field here is promoted to the request struct itself
	var at []int   // the index path from the request struct, while the path is still at its top
	for _, segment := range segments {
		goName, index, _ := strings.Cut(segment, "[")
		if index != "" {
			index = "[" + index
		}
		field, ok := structField(t, goName)
		if !ok {
			names = append(names, pathSegment{name: goName, index: index})
			t = nil
			continue
		}
		// Below the request struct, whose view promotes every field, the binder reads such a pointer by its name.
		byName := !top && isBinderTag(tag) && leadsBack(t, &field, tag)
		t = elemType(field.Type)
		keyed := derefType(field.Type).Kind() == reflect.Map
		var source string
		if top {
			at = append(at, field.Index...)
			source = sources[fieldPathKey(at)]
		}
		if top && (source != locationBody || !isBodyField(&field)) {
			location, name := parameterOf(&field)
			if source != "" && source != locationBody {
				if named, ok := parameterNameIn(&field, ParamLocation(source)); ok {
					location, name = source, named
				}
			}
			if location != "" {
				in, tag = location, modelTagByLocation[ParamLocation(location)]
				names = append(names, pathSegment{name: name, index: index, keyed: keyed})
				top = false
				continue
			}
		}
		promoted := fieldTag(&field, tag) == "" || (!readsEmbedded(tag) && !readsText(t))
		if embedsStruct(&field) && promoted && index == "" && !byName {
			continue // its fields are promoted, so it is no segment of the path
		}
		if top {
			in = locationBody
			top = false
		}
		names = append(names, pathSegment{name: tagName(&field, tag), index: index, keyed: keyed})
	}
	return joinFieldPath(names, in), in
}

// pathSegment is one field on the path to the field that failed validation, with the index into it the validator
// reports.
type pathSegment struct {
	name, index string
	keyed       bool // the index is the key of a map
}

// joinFieldPath writes the path to a field as the client sends it: filter[min_price] and items[0][name] in the query,
// filter.min_price and items.0.name in a header or a cookie, address.street and items[0].name in a body.
func joinFieldPath(segments []pathSegment, in string) string {
	var path strings.Builder
	for i, segment := range segments {
		name, index := segment.name, segment.index
		switch ParamLocation(in) {
		case ParamInQuery:
			if i > 0 {
				name = "[" + name + "]"
			}
		case ParamInHeader, ParamInCookie:
			// The last index into a list keeps its brackets: it is no part of the name, as each value is sent under the
			// name of the list.
			if first, rest, found := strings.Cut(strings.TrimPrefix(index, "["), "]"); found && (segment.keyed || i < len(segments)-1) {
				index = "." + first + rest
			}
			fallthrough
		default:
			if i > 0 {
				name = "." + name
			}
		}
		path.WriteString(name + index) //nolint:errcheck // strings.Builder.WriteString never returns an error
	}
	return path.String()
}

// namePathParameters renames the path parameters among fields to the names the route has them under, params. They can
// differ in case, which the binder ignores in a uri tag.
func namePathParameters(fields []FieldError, params []string) {
	for i := range fields {
		if fields[i].In != string(ParamInPath) || slices.Contains(params, fields[i].Field) {
			continue
		}
		if j := slices.IndexFunc(params, func(param string) bool { return utils.EqualFold(param, fields[i].Field) }); j >= 0 {
			fields[i].Field = params[j]
		}
	}
}

// namespaceSegments splits a validator namespace at the dots outside brackets, so a map key such as Items[a.b] stays
// one segment.
func namespaceSegments(namespace string) []string {
	var segments []string
	depth, start := 0, 0
	for i := 0; i < len(namespace); i++ {
		switch namespace[i] {
		case '[':
			depth++
		case ']':
			if depth > 0 {
				depth--
			}
		case '.':
			if depth == 0 {
				segments = append(segments, namespace[start:i])
				start = i + 1
			}
		default:
		}
	}
	return append(segments, namespace[start:])
}

// structField returns the field of a struct type by Go name; false when t is no struct or has none.
func structField(t reflect.Type, name string) (reflect.StructField, bool) {
	if t == nil || t.Kind() != reflect.Struct {
		return reflect.StructField{}, false
	}
	return t.FieldByName(name)
}

// elemType is the struct a path continues into from a field of type t: through pointers, slices, arrays and maps.
func elemType(t reflect.Type) reflect.Type {
	for range maxPointerDepth {
		switch t.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
			t = t.Elem()
		default:
			return t
		}
	}
	return t
}

// parameterOf returns the location and name of a field a typed route binds as a parameter; "" for a body field.
func parameterOf(field *reflect.StructField) (location, name string) { //nolint:nonamedreturns // two strings read better named
	for _, loc := range typedLocations {
		if name, ok := parameterNameIn(field, loc); ok {
			return string(loc), name
		}
	}
	return "", ""
}

// parameterNameIn is the name a field is bound under from loc, and false when it is not bound from there.
func parameterNameIn(field *reflect.StructField, loc ParamLocation) (string, bool) {
	value := field.Tag.Get(modelTagByLocation[loc])
	if value == "" {
		return "", false
	}
	name, _, _ := utils.CutByte(value, ',')
	if name == "-" {
		return "", false
	}
	if name == "" {
		name = field.Name // a tag with options only binds the Go name
	}
	return name, true
}

// tagName is the name a field has under tag: the tag's name, or the Go name when the tag names none.
func tagName(field *reflect.StructField, tag string) string {
	name, _, _ := utils.CutByte(fieldTag(field, tag), ',')
	if tag == tagXML {
		if _, last, found := utils.LastCutByte(name, '>'); found {
			name = last
		}
	}
	if name == "" || name == "-" {
		return field.Name
	}
	return name
}

// validationFailed is the error a typed route returns when the validator rejects req: a ValidationError when the
// validator reports its fields in go-playground/validator's shape, else the plain 400.
func validationFailed(err error, req reflect.Type, bodyTag string, sources fieldSources, params []string) error {
	reported := validatorFieldErrors(err)
	fe, ok := errors.AsType[*fiber.Error](err)
	if reported == nil || (ok && fe.Code != fiber.StatusBadRequest) {
		return typedBadRequest(err)
	}
	fields := fieldErrorsFor(reported, req, bodyTag, sources)
	namePathParameters(fields, params)
	switch {
	case ok:
	case len(fields) < maxFieldErrors:
		fe = fiber.NewError(fiber.StatusBadRequest, "Bad request: "+err.Error())
	default: // the validator's message can have hundreds of megabytes
		lines := make([]string, len(fields))
		for i := range fields {
			lines[i] = fields[i].Field + " " + fields[i].Detail
		}
		fe = fiber.NewError(fiber.StatusBadRequest, "Bad request: "+strings.Join(lines, "\n"))
	}
	return &ValidationError{cause: err, badRequest: fe, Fields: fields}
}
