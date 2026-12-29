package openapi

import (
	"encoding/base64"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
)

// dropMisfit replaces the example that meta gives for a struct by assembled, that of its fields, when schema does not
// accept it: it is written once, mostly for JSON, and another format can have other names and types. It checks again
// once the components that schema refers to are built.
func (reg *schemaRegistry) dropMisfit(meta, schema, assembled map[string]any) {
	text, isText := meta[schemaKeyExample].(string)
	var example any
	if reg.tagKey() == tagJSON || !isText || json.Unmarshal([]byte(text), &example) != nil {
		return
	}
	drop := func() bool { // reports whether to check again
		check := newExampleCheck(reg)
		if check.fits(example, schema, "") {
			return check.unfinished
		}
		switch own := schema[schemaKeyExample].(type) { // the example of a parent can have it too
		case map[string]any:
			clear(own)
			maps.Copy(own, assembled)
		case []any:
			for _, component := range reg.schemas {
				removeList(component[schemaKeyExample], own)
			}
		}
		if len(assembled) == 0 {
			delete(schema, schemaKeyExample)
		} else {
			schema[schemaKeyExample] = assembled
		}
		return false
	}
	if drop() {
		reg.undecided = append(reg.undecided, drop)
	}
}

// removeList removes list itself, but no equal one, from the objects in example.
func removeList(example any, list []any) {
	object, isObject := example.(map[string]any)
	if !isObject || len(list) == 0 {
		return
	}
	for name, value := range object {
		if other, isList := value.([]any); isList && len(other) > 0 && &other[0] == &list[0] {
			delete(object, name)
			continue
		}
		removeList(value, list)
	}
}

// exampleCheck checks one example against a schema. It looks at each component once for each place in the example.
type exampleCheck struct {
	reg        *schemaRegistry
	components map[exampleKey]exampleFit
	unfinished bool // a component that is still being built was taken to fit
}

type exampleKey struct{ ref, place string }

// exampleFit is what a schema says about a value.
type exampleFit struct {
	names     map[string]bool // the names of the value, an object, that the schema has
	fits      bool            // but for the names that it does not have, which another part of the schema can have
	hasNames  bool            // the schema lists names
	anyOthers bool            // the value can have names that the schema does not list
}

func newExampleCheck(reg *schemaRegistry) *exampleCheck {
	return &exampleCheck{reg: reg, components: make(map[exampleKey]exampleFit)}
}

// fits reports whether schema has the names and types of value, decoded JSON, which is at place in the example.
func (c *exampleCheck) fits(value any, schema map[string]any, place string) bool {
	fit := c.check(value, schema, place)
	if object, isObject := value.(map[string]any); isObject && fit.hasNames && !fit.anyOthers {
		for name := range object {
			if !fit.names[name] {
				return false
			}
		}
	}
	return fit.fits
}

func (c *exampleCheck) check(value any, schema map[string]any, place string) exampleFit {
	fit := exampleFit{names: make(map[string]bool), fits: hasTypeOf(value, schema)}
	add := func(part *exampleFit) {
		maps.Copy(fit.names, part.names)
		fit.hasNames = fit.hasNames || part.hasNames
		fit.anyOthers = fit.anyOthers || part.anyOthers
	}
	switch value := value.(type) {
	case []any:
		count := float64(len(value))
		fit.fits = fit.fits && count >= limitOf(schema["minItems"], count) && count <= limitOf(schema["maxItems"], count)
		first, _ := listOf(schema["prefixItems"])
		for i, item := range value {
			itemSchema := schema[schemaKeyItems]
			if i < len(first) {
				itemSchema = first[i]
			}
			fit.fits = fit.fits && c.fits(item, schemaMap(itemSchema), place+"/"+strconv.Itoa(i))
		}
	case map[string]any:
		properties, isStruct := schema[schemaKeyProperties].(map[string]any)
		fit.hasNames = isStruct
		for name, item := range value {
			property, has := properties[name]
			if !has {
				if property, has = schema[schemaKeyAdditional]; !has {
					continue
				}
				if allowed, isBool := property.(bool); isBool && !allowed {
					fit.fits = false
				}
			}
			fit.names[name] = true
			fit.fits = fit.fits && c.fits(item, schemaMap(property), place+"/"+strconv.Quote(name))
		}
	}
	if ref, isRef := schema[schemaKeyRef].(string); isRef {
		part := c.component(value, ref, place)
		fit.fits = fit.fits && part.fits
		add(&part)
	}
	parts, _ := listOf(schema[schemaKeyAllOf]) // OpenAPI 3.0 also wraps a reference that has siblings in one
	for _, item := range parts {
		part := c.check(value, schemaMap(item), place)
		fit.fits = fit.fits && part.fits
		add(&part)
	}
	hasNames := fit.hasNames
	for _, keyword := range [...]string{schemaKeyAnyOf, schemaKeyOneOf} {
		options, has := listOf(schema[keyword])
		anyFits := !has
		for _, item := range options {
			if option := c.check(value, schemaMap(item), place); option.fits {
				anyFits = true
				// An option without names allows any, unless it only adds a rule to the names of schema.
				option.anyOthers = option.anyOthers || (!option.hasNames && !hasNames)
				add(&option)
			}
		}
		fit.fits = fit.fits && anyFits
	}
	return fit
}

// component checks value against the component that ref refers to. One that is not built yet fits anything. One that
// leads back to itself with the same value, which JSON Schema leaves undefined, adds nothing there.
func (c *exampleCheck) component(value any, ref, place string) exampleFit {
	key := exampleKey{ref: ref, place: place}
	return remember(c.components, key, func() exampleFit {
		c.components[key] = exampleFit{fits: true}
		name := strings.TrimPrefix(ref, componentsSchemasRef)
		if configured := stringKeyedEntries(c.reg.configSchemas[name]); configured != nil {
			return c.check(value, configured, place)
		}
		schema, isKnown := c.reg.schemas[name]
		if schema == nil {
			c.unfinished = c.unfinished || isKnown
			return exampleFit{fits: true, anyOthers: true}
		}
		return c.check(value, schema, place)
	})
}

// limitOf returns the number in limit, or fallback without one.
func limitOf(limit any, fallback float64) float64 {
	switch limit := limit.(type) {
	case int:
		return float64(limit)
	case int64:
		return float64(limit)
	case float64:
		return limit
	default:
		return fallback
	}
}

// hasTypeOf reports whether schema itself allows the type of value.
func hasTypeOf(value any, schema map[string]any) bool {
	// OpenAPI 3.0 writes the null of a nullable reference as enum [null].
	if values, has := listOf(schema[schemaKeyEnum]); has && len(values) == 1 && values[0] == nil && value != nil {
		return false
	}
	types, _ := listOf(schema[schemaKeyType])
	allows := func(name string) bool {
		typ := schema[schemaKeyType]
		return typ == nil || typ == name || slices.Contains(types, any(name))
	}
	switch value := value.(type) {
	case nil:
		return allows(schemaTypeNull) || schema["nullable"] == any(true) // the keyword is of 3.0
	case float64:
		return allows(schemaTypeNumber) || (allows(schemaTypeInteger) && value == math.Trunc(value))
	case string:
		if schema[schemaKeyFormat] == formatByte {
			if _, err := base64.StdEncoding.DecodeString(value); err != nil {
				return false
			}
		}
		return allows(schemaTypeString)
	case []any:
		return allows(schemaTypeArray)
	case map[string]any:
		return allows(schemaTypeObject)
	default: // the only other value is a boolean
		return allows(schemaTypeBoolean)
	}
}
