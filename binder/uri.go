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
		// Params reads the first wildcard as "*" and the first plus parameter
		// as "+", so a struct field may be tagged with either alias instead of
		// the internal "*1"/"+1" names. Submit only the name(s) the
		// destination actually uses: the other spelling names no field and
		// strict unknown-key decoding would reject the bind. A map
		// destination keeps only the canonical name, without a duplicate key.
		if data.mode == bindPairs {
			switch param {
			case "*1":
				if hasURIField(out, "*") {
					data.add("*", value)
					if !hasURIField(out, "*1") {
						continue
					}
				}
			case "+1":
				if hasURIField(out, "+") {
					data.add("+", value)
					if !hasURIField(out, "+1") {
						continue
					}
				}
			}
		}
		data.add(param, value)
	}

	return data.parse(b.Name(), out)
}

// hasURIField reports whether the struct destination out has a field the uri
// tag names name, promoted embedded fields included.
func hasURIField(out any, name string) bool {
	t := reflect.TypeOf(out)
	if t == nil {
		return false
	}
	t = unwrapType(t)
	if t.Kind() != reflect.Struct {
		return false
	}
	info, found := getFieldCache(bindingURI).get(t, bindingURI)
	if !found {
		return false
	}
	if _, ok := info.fields[name]; ok {
		return true
	}
	p, ok := info.promoted[name]
	return ok && p.typ != nil
}

// Reset resets URIBinding binder.
func (*URIBinding) Reset() {
	// Nothing to reset
}
