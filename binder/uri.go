package binder

import (
	"reflect"
)

// URIBinding is the binder implementation for populating values from route parameters.
type URIBinding struct{}

// Name returns the binding name.
func (*URIBinding) Name() string {
	return bindingURI
}

// Bind parses the URI parameters and returns the result.
func (b *URIBinding) Bind(params []string, paramsFunc func(key string, defaultValue ...string) string, out any) error {
	data := acquireBindData(out, len(params))
	defer releaseBindData(data)

	for _, param := range params {
		value := paramsFunc(param)
		// Params reads "*1" and "+1" as "*" and "+" too. Only the names the struct has are filed: a strict decoder
		// rejects the other one as unknown.
		if data.mode == bindPairs && (param == "*1" || param == "+1") && hasURIField(out, param[:1]) {
			data.add(param[:1], value)
			if !hasURIField(out, param) {
				continue
			}
		}
		data.add(param, value)
	}

	return data.parse(b.Name(), out)
}

// hasURIField reports whether the struct out points to has a field for the route parameter name.
func hasURIField(out any, name string) bool {
	t := reflect.TypeOf(out)
	if t == nil {
		return false
	}
	t = unwrapType(t)
	if t.Kind() != reflect.Struct {
		return false
	}
	info, ok := getFieldCache(bindingURI).get(t, bindingURI)
	if !ok {
		return false
	}
	_, ok = info.resolve(name, false)
	return ok
}

// Reset resets URIBinding binder.
func (*URIBinding) Reset() {
	// Nothing to reset
}
