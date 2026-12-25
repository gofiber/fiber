package binder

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
		data.add(param, value)
		// Params reads the first wildcard as "*" and the first plus parameter as "+", so a
		// struct field may be tagged with either alias instead of the internal "*1"/"+1"
		// names. A map destination keeps only the canonical name, without a duplicate key.
		if data.mode == bindPairs {
			switch param {
			case "*1":
				data.add("*", value)
			case "+1":
				data.add("+", value)
			}
		}
	}

	return data.parse(b.Name(), out)
}

// Reset resets URIBinding binder.
func (*URIBinding) Reset() {
	// Nothing to reset
}
