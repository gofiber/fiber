package openapi

import (
	"reflect"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

var modelTagByLocation = map[ParamLocation]string{
	ParamInQuery:  fiber.BindSourceQuery,
	ParamInHeader: fiber.BindSourceHeader,
	ParamInCookie: fiber.BindSourceCookie,
	ParamInPath:   fiber.BindSourceURI,
}

func expandParameterModels(models []RouteParameterModel, reg *schemaRegistry) []RouteParameter {
	var params []RouteParameter
	for i := range models {
		model := &models[i]
		if model.Model == nil {
			continue
		}
		t := derefType(reflect.TypeOf(model.Model))
		if t.Kind() != reflect.Struct {
			continue
		}
		params = appendModelFields(params, t, model.In, modelTagByLocation[model.In], model.taggedOnly, reg, map[reflect.Type]bool{t: true})
	}
	return params
}

func taggedForAnotherLocation(field *reflect.StructField, tagKey string) bool {
	for _, key := range modelTagByLocation {
		if key != tagKey && field.Tag.Get(key) != "" {
			return true
		}
	}
	return false
}

// locationOnlyKey is what the answer of hasLocationOnlyFields depends on: a field tagged both for the body and for
// a parameter is a body field under that body tag, and a parameter-only field under another.
type locationOnlyKey struct {
	t   reflect.Type
	tag string
}

// hasLocationOnlyFields reports whether the schema of a struct has a field bound only from the query, the path,
// the headers or the cookies, which makes it describe a request body differently from a response. Fields the
// schema leaves out (a "-" tag, an unexported field) and types with a schema of their own do not count. A named
// struct the schema references counts too: its request component differs, so the reference to it does. The answer
// is remembered per registry, by type and body tag.
func (reg *schemaRegistry) hasLocationOnlyFields(t reflect.Type) bool {
	key := locationOnlyKey{t: t, tag: reg.tagKey()}
	if answer, known := reg.locationOnly[key]; known {
		return answer
	}
	answer := locationOnlyIn(t, key.tag, reg, map[reflect.Type]bool{})
	if reg.locationOnly == nil {
		reg.locationOnly = make(map[locationOnlyKey]bool)
	}
	reg.locationOnly[key] = answer
	return answer
}

func locationOnlyIn(t reflect.Type, tagKey string, reg *schemaRegistry, seen map[reflect.Type]bool) bool {
	if t.Kind() != reflect.Struct || seen[t] || t == timeType || hasCustomSchema(t, reg) {
		return false
	}
	seen[t] = true
	for i := range t.NumField() {
		field := t.Field(i)
		if parseJSONTag(&field, tagKey).skip {
			continue
		}
		elem := derefElem(field.Type)
		if !field.IsExported() && (!field.Anonymous || elem.Kind() != reflect.Struct) {
			continue
		}
		if field.Tag.Get(tagKey) == "" && taggedForAnotherLocation(&field, tagKey) {
			return true
		}
		// An embedded or unnamed struct is written into this schema; a named one becomes its own component,
		// whose request variant this schema then references instead.
		if locationOnlyIn(elem, tagKey, reg, seen) {
			return true
		}
	}
	return false
}

// appendModelFields appends the parameters of struct t for location in. An untagged field is one under its Go
// name, unless it is tagged for another location or taggedOnly is set.
func appendModelFields(params []RouteParameter, t reflect.Type, in ParamLocation, tagKey string, taggedOnly bool, reg *schemaRegistry, expanded map[reflect.Type]bool) []RouteParameter { //nolint:revive // flag-parameter: taggedOnly is a property of the model, not control flow
	for i := range t.NumField() {
		field := t.Field(i)
		name, _, _ := utils.CutByte(field.Tag.Get(tagKey), ',')
		if name == "-" {
			continue
		}

		fieldType := derefType(field.Type)
		if field.Anonymous && fieldType.Kind() == reflect.Struct && fieldType != timeType && name == "" {
			if !expanded[fieldType] {
				expanded[fieldType] = true
				params = appendModelFields(params, fieldType, in, tagKey, taggedOnly, reg, expanded)
			}
			continue
		}
		if !field.IsExported() {
			continue
		}
		if name == "" {
			if taggedOnly || taggedForAnotherLocation(&field, tagKey) {
				continue
			}
			name = field.Name
		}

		schema := typeSchema(field.Type, nil, reg)
		if schema == nil {
			continue
		}
		applyOpenAPITag(&field, schema)
		required := applyValidateTag(&field, schema)

		param := RouteParameter{
			Name:     name,
			In:       in,
			Schema:   schema,
			Required: required || in == ParamInPath,
		}
		if description, ok := schema["description"].(string); ok {
			param.Description = description
			delete(schema, "description")
		}
		if example, ok := schema["example"]; ok {
			param.Example = example
			delete(schema, "example")
		}
		param.Schema = reg.withRefSiblings(schema)
		params = append(params, param)
	}
	return params
}

// derefElem strips pointers, slices, arrays and maps from a type, down to what a field holds.
func derefElem(t reflect.Type) reflect.Type {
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
