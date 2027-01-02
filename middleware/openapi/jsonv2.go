//go:build go1.27 && goexperiment.jsonv2

package openapi

import (
	"encoding/json/v2"
	"reflect"
)

// unmarshalsJSONFrom reports whether t has an UnmarshalJSONFrom, which this encoding/json calls before UnmarshalJSON.
func unmarshalsJSONFrom(t reflect.Type) bool {
	return implementsMarshaler(t, reflect.TypeFor[json.UnmarshalerFrom]())
}
