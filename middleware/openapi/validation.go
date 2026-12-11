package openapi

import (
	"errors"
	"reflect"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

// locationBody is the location of a field read from the request body.
const locationBody = "body"

// FieldError is one field that failed validation, as [ProblemErrorHandler] lists it under "errors".
type FieldError struct {
	// Field is the field's name as the client sends it: its path in the body (address.street, items[0].name)
	// or the name of the parameter.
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
	// Fields are the fields that failed, in the order the validator reported them.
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

// validatorFieldErrors returns the field errors err holds, in the shape of go-playground/validator's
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
	fields := make([]validatorFieldError, 0, v.Len())
	for i := range v.Len() {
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
func fieldErrorsFor(fields []validatorFieldError, req reflect.Type, bodyTag string, fromBody map[string]bool) []FieldError {
	out := make([]FieldError, 0, len(fields))
	for _, field := range fields {
		fe := FieldError{Rule: field.Tag(), Param: field.Param(), Detail: fieldDetail(field.Tag(), field.Param())}
		if req != nil {
			fe.Field, fe.In = clientFieldPath(field.StructNamespace(), req, bodyTag, fromBody)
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
// A field bound both from the body and from a parameter is reported where its value came from: the body when
// fromBody holds its Go name, as the body's value then wins, and the parameter otherwise.
func clientFieldPath(namespace string, req reflect.Type, bodyTag string, fromBody map[string]bool) (path, in string) { //nolint:nonamedreturns // two strings read better named
	segments := namespaceSegments(namespace)
	if len(segments) < 2 {
		return "", ""
	}
	segments = segments[1:]
	t := derefType(req)
	names := make([]string, 0, len(segments))
	top := true // no segment named yet, so a field here is promoted to the request struct itself
	for _, segment := range segments {
		goName, index, _ := strings.Cut(segment, "[")
		if index != "" {
			index = "[" + index
		}
		field, ok := structField(t, goName)
		if !ok {
			names = append(names, segment)
			t = nil
			continue
		}
		t = elemType(field.Type)
		if top && (!fromBody[field.Name] || !isBodyField(&field)) {
			if location, name := parameterOf(&field); location != "" {
				in = location
				names = append(names, name+index)
				top = false
				continue
			}
		}
		if embedsStruct(&field) && field.Tag.Get(bodyTag) == "" && index == "" {
			continue // its fields are promoted, so it is no segment of the path
		}
		if top {
			in = locationBody
			top = false
		}
		names = append(names, tagName(&field, bodyTag)+index)
	}
	return strings.Join(names, "."), in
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
		value := field.Tag.Get(modelTagByLocation[loc])
		if value == "" {
			continue
		}
		name, _, _ := utils.CutByte(value, ',')
		if name == "-" {
			continue
		}
		if name == "" {
			name = field.Name // a tag with options only binds the Go name
		}
		return string(loc), name
	}
	return "", ""
}

// tagName is the name a field has under tag: the tag's name, or the Go name when the tag names none.
func tagName(field *reflect.StructField, tag string) string {
	name, _, _ := utils.CutByte(field.Tag.Get(tag), ',')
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
func validationFailed(err error, req reflect.Type, bodyTag string, fromBody map[string]bool) error {
	badRequest := typedBadRequest(err)
	fe, ok := errors.AsType[*fiber.Error](badRequest)
	if !ok || fe.Code != fiber.StatusBadRequest {
		return badRequest
	}
	fields := validatorFieldErrors(err)
	if fields == nil {
		return badRequest
	}
	return &ValidationError{cause: err, badRequest: fe, Fields: fieldErrorsFor(fields, req, bodyTag, fromBody)}
}
