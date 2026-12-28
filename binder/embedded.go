package binder

import (
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/gofiber/utils/v2"
)

// nestedFields caches what nestedIn returns for a type and an alias tag.
var nestedFields sync.Map // nestedKey -> []nestedField

type nestedKey struct {
	t        reflect.Type
	aliasTag string
}

// nestedField is a field that a key may lead through, by the name schema has for it. An embedded struct has no type here.
type nestedField struct {
	t    reflect.Type
	name string
}

// throughEmbedded reports whether key leads through the name of an embedded struct, which schema takes next to the own
// name of each field the struct promotes: "Auth.X-Token" for the X-Token of an embedded Auth. A header has one name.
func throughEmbedded(out any, key, aliasTag string) bool {
	if strings.IndexByte(key, '.') < 0 || out == nil {
		return false
	}
	for t := unwrapType(reflect.TypeOf(out)); t.Kind() == reflect.Struct; {
		segment, rest, more := strings.Cut(key, ".")
		field, ok := nestedByName(nestedIn(t, aliasTag), segment)
		if !ok || !more {
			return false
		}
		if field == nil {
			return true
		}
		if field.Kind() == reflect.Slice || field.Kind() == reflect.Array {
			field = unwrapType(field.Elem())
			_, rest, _ = strings.Cut(rest, ".") // the index
		}
		t, key = field, rest
	}
	return false
}

// nestedByName returns the type of the field that schema finds under name: the first one with that name in any case. If
// that is no embedded struct, one whose name is spelled the same comes before it.
func nestedByName(fields []nestedField, name string) (reflect.Type, bool) {
	var (
		first reflect.Type
		found bool
	)
	for _, f := range fields {
		switch {
		case !utils.EqualFold(f.name, name), found && (f.t == nil || f.name != name):
			// another name, or a later field that does not come before the first
		case f.t == nil || f.name == name:
			return f.t, true
		default:
			first, found = f.t, true
		}
	}
	return first, found
}

// nestedIn returns the fields of struct t, those of t itself before the ones that are promoted. A promoted field gives
// way to one above it that has its name in any case.
func nestedIn(t reflect.Type, aliasTag string) []nestedField {
	if fields, ok := nestedFields.Load(nestedKey{t, aliasTag}); ok {
		return fields.([]nestedField) //nolint:errcheck,forcetypeassert // nothing else is stored
	}
	var fields []nestedField
	for level := []reflect.Type{t}; len(level) > 0; {
		var embedded []reflect.Type
		above := fields
		for _, holder := range level {
			for i := range holder.NumField() {
				f := holder.Field(i)
				name, field := fieldAlias(&f, aliasTag), unwrapType(f.Type)
				if name == "-" || !takesName(f.Type) {
					continue
				}
				if f.Anonymous && field.Kind() == reflect.Struct && !decodesWhole(field) &&
					(f.Type.Kind() != reflect.Pointer || !leadsTo(field, holder, aliasTag, make(map[reflect.Type]bool))) {
					embedded = append(embedded, field)
					field = nil
				}
				if !slices.ContainsFunc(above, func(f nestedField) bool { return utils.EqualFold(f.name, name) }) {
					fields = append(fields, nestedField{t: field, name: name})
				}
			}
		}
		level = embedded
	}
	nestedFields.Store(nestedKey{t, aliasTag}, fields)
	return fields
}

// takesName reports whether schema gives a field of type t its name. One of a kind it never decodes hides no other field.
func takesName(t reflect.Type) bool {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Func, reflect.Chan, reflect.Interface, reflect.Complex64, reflect.Complex128, reflect.UnsafePointer:
		return false
	case reflect.Map:
		return t.Key().Kind() == reflect.String
	default:
		return true
	}
}

// leadsTo reports whether a struct of type t holds one of type target. Through an embedded pointer that leads back to
// the struct it is in, schema promotes nothing: the name of the pointer is the only one of what is behind it.
func leadsTo(t, target reflect.Type, aliasTag string, seen map[reflect.Type]bool) bool {
	if t == target {
		return true
	}
	if t.Kind() != reflect.Struct || seen[t] {
		return false
	}
	seen[t] = true
	for i := range t.NumField() {
		f := t.Field(i)
		field := f.Type
		if f.Anonymous {
			field = unwrapType(field)
		}
		if fieldAlias(&f, aliasTag) != "-" && leadsTo(field, target, aliasTag, seen) {
			return true
		}
	}
	return false
}
