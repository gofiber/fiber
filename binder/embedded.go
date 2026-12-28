package binder

import (
	"reflect"
	"strings"
	"sync"

	utilsstrings "github.com/gofiber/utils/v2/strings"
)

// nestedNames caches what nestedIn returns for a type and an alias tag.
var nestedNames sync.Map // nestedKey -> map[string]reflect.Type

type nestedKey struct {
	t        reflect.Type
	aliasTag string
}

// throughEmbedded reports whether key leads through the name of an embedded struct, which schema takes next to the own
// name of each field the struct promotes: "Auth.X-Token" for the X-Token of an embedded Auth. A header has one name.
func throughEmbedded(out any, key, aliasTag string) bool {
	if strings.IndexByte(key, '.') < 0 || out == nil {
		return false
	}
	key = utilsstrings.ToLower(key)
	for t := unwrapType(reflect.TypeOf(out)); t.Kind() == reflect.Struct; {
		segment, rest, more := strings.Cut(key, ".")
		field, ok := nestedIn(t, aliasTag)[segment]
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

// nestedIn returns the types of the fields of struct t by the names schema finds them under, in lower case, and nil for
// an embedded struct. The first field that has a name takes it, one of t itself before one that is promoted.
func nestedIn(t reflect.Type, aliasTag string) map[string]reflect.Type {
	if names, ok := nestedNames.Load(nestedKey{t, aliasTag}); ok {
		return names.(map[string]reflect.Type) //nolint:errcheck,forcetypeassert // nothing else is stored
	}
	names := make(map[string]reflect.Type)
	for level := []reflect.Type{t}; len(level) > 0; {
		var embedded []reflect.Type
		for _, holder := range level {
			for i := range holder.NumField() {
				f := holder.Field(i)
				name, field := fieldName(&f, aliasTag), unwrapType(f.Type)
				if name == "-" {
					continue
				}
				if f.Anonymous && field.Kind() == reflect.Struct && !decodesWhole(field) &&
					(f.Type.Kind() != reflect.Pointer || !leadsTo(field, holder, aliasTag, make(map[reflect.Type]bool))) {
					embedded = append(embedded, field)
					field = nil
				}
				if _, taken := names[name]; !taken {
					names[name] = field
				}
			}
		}
		level = embedded
	}
	nestedNames.Store(nestedKey{t, aliasTag}, names)
	return names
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
		if fieldName(&f, aliasTag) != "-" && leadsTo(field, target, aliasTag, seen) {
			return true
		}
	}
	return false
}
