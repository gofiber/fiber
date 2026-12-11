// Package schemautil holds the JSON Schema helpers the openapi middleware uses to read loosely typed schemas.
package schemautil

import (
	"encoding"
	"encoding/json"
	"reflect"
	"strconv"

	"github.com/gofiber/utils/v2"
)

// DefaultType reports the type to add to a parameter schema that names none, or false if it already says what it is.
func DefaultType(schema map[string]any, fallback string) (string, bool) {
	for _, keyword := range [...]string{"type", "$ref", "allOf", "anyOf", "oneOf", "not", "const"} {
		if _, has := schema[keyword]; has {
			return "", false
		}
	}
	values, hasEnum := schema["enum"]
	if !hasEnum {
		return fallback, fallback != ""
	}
	return enumType(values)
}

const (
	typeInteger = "integer"
	typeNumber  = "number"
)

var (
	jsonNumberType    = reflect.TypeFor[json.Number]()
	jsonMarshalerType = reflect.TypeFor[json.Marshaler]()
	textMarshalerType = reflect.TypeFor[encoding.TextMarshaler]()
)

// marshalsItself reports whether values of t choose their own JSON form, which need not match their Go kind.
func marshalsItself(t reflect.Type) bool {
	for _, iface := range [...]reflect.Type{jsonMarshalerType, textMarshalerType} {
		if t.Implements(iface) || reflect.PointerTo(t).Implements(iface) {
			return true
		}
	}
	return false
}

// enumType names the JSON Schema type all the enum's values share. An enum that allows null names none: a
// single type would exclude the null value the enum explicitly permits, and neither does one with a value that
// marshals itself (a json.Marshaler or encoding.TextMarshaler), whose JSON type its Go kind does not tell, nor does a
// list that marshals itself.
func enumType(values any) (string, bool) {
	list := reflect.ValueOf(values)
	// A list that marshals itself is written as it says, whatever its elements' kinds.
	if list.Kind() != reflect.Slice || marshalsItself(list.Type()) {
		return "", false
	}
	shared := ""
	for i := range list.Len() {
		item := list.Index(i)
		if item.Kind() == reflect.Interface {
			item = item.Elem()
		}
		if !item.IsValid() || marshalsItself(item.Type()) {
			return "", false
		}
		var typ string
		switch {
		case item.Type() == jsonNumberType:
			typ = typeNumber
		case item.Kind() == reflect.String:
			typ = "string"
		case item.Kind() == reflect.Bool:
			typ = "boolean"
		case item.CanInt() || item.CanUint():
			typ = typeInteger
		case item.CanFloat():
			typ = typeNumber
		default:
			return "", false
		}
		switch {
		case shared == "" || shared == typ:
			shared = typ
		case (shared == typeInteger && typ == typeNumber) || (shared == typeNumber && typ == typeInteger):
			shared = typeNumber
		default:
			return "", false
		}
	}
	return shared, shared != ""
}

// AsMap returns v as a map[string]any when it is one, or a defined string-keyed map such as fiber.Map, copied.
func AsMap(v any) (map[string]any, bool) {
	if plain, ok := v.(map[string]any); ok {
		return plain, true
	}
	value := reflect.ValueOf(v)
	if !value.IsValid() || value.Kind() != reflect.Map {
		return nil, false
	}
	typ := value.Type()
	if typ.Key().Kind() != reflect.String || typ.Elem().Kind() != reflect.Interface || typ.Elem().NumMethod() != 0 {
		return nil, false
	}
	out := make(map[string]any, value.Len())
	for iter := value.MapRange(); iter.Next(); {
		out[iter.Key().String()] = iter.Value().Interface()
	}
	return out, true
}

// ResponseDescription names a response given no description, as the Response Object requires one: the
// status text for a known status code, and a generic label for the "default" key, a range such as "4XX"
// or a code without text.
func ResponseDescription(code string) string {
	if code == "default" {
		return "Default response"
	}
	if status, err := strconv.Atoi(code); err == nil {
		if text := utils.StatusMessage(status); text != "" {
			return text
		}
	}
	return "Response"
}
