//go:build !go1.27 || !goexperiment.jsonv2

package openapi

import (
	"reflect"
)

// unmarshalsJSONFrom reports false: this encoding/json does not call UnmarshalJSONFrom.
func unmarshalsJSONFrom(reflect.Type) bool { return false }
