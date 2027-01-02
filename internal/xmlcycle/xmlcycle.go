// Package xmlcycle finds the types that encoding/xml follows until the stack overflows, which no recover stops.
package xmlcycle

import (
	"encoding"
	"encoding/xml"
	"reflect"
	"slices"
	"strings"
	"sync"
)

// types caches what Check has found: map[reflect.Type]error.
var types sync.Map

// Check returns an *xml.UnsupportedTypeError if decoding into v can reach a type that xml.Unmarshal never gets through:
// a struct that embeds itself, or a slice of itself. It does not see what an interface field of the destination holds.
func Check(v any) error {
	if v == nil {
		return nil
	}
	t := destination(reflect.ValueOf(v)).Type()
	if found, ok := types.Load(t); ok {
		err, _ := found.(error) //nolint:errcheck // nil for most types
		return err
	}
	w := walk{seen: make(map[reflect.Type]bool), onPath: make(map[reflect.Type]bool)}
	var err error
	if cyclic := w.find(t); cyclic != nil {
		err = &xml.UnsupportedTypeError{Type: cyclic}
	}
	types.Store(t, err)
	return err
}

// destination returns the pointer xml.Unmarshal decodes into: the one held by the interface v points to, if any.
func destination(v reflect.Value) reflect.Value {
	if v.Kind() == reflect.Pointer && v.Elem().Kind() == reflect.Interface {
		if held := v.Elem().Elem(); held.Kind() == reflect.Pointer && !held.IsNil() {
			return held
		}
	}
	return v
}

// walk visits the types encoding/xml can reach from a root.
type walk struct {
	seen   map[reflect.Type]bool
	onPath map[reflect.Type]bool // the types loops has visited: true while on the path
}

// find returns a type below t that loops, or nil.
func (w *walk) find(t reflect.Type) reflect.Type {
	if isWhole(t) {
		return nil
	}
	return w.findInside(t)
}

// findInside is find for a type whose own methods do not count, as those of an embedded struct: its fields are those of
// the struct around it.
func (w *walk) findInside(t reflect.Type) reflect.Type {
	if w.seen[t] {
		return nil
	}
	w.seen[t] = true
	if w.loops(t) {
		return t
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array:
		return w.find(t.Elem())
	case reflect.Struct:
		for i := range t.NumField() {
			f := t.Field(i)
			if !isRead(&f) {
				continue
			}
			find := w.find
			if embedded := embeddedStruct(&f); embedded != nil {
				find, f.Type = w.findInside, embedded
			} else if isAttr(&f) {
				find = findInAttr
			}
			if cyclic := find(f.Type); cyclic != nil {
				return cyclic
			}
		}
	default:
	}
	return nil
}

// loops reports whether t leads back to a type on its path by the steps encoding/xml takes within one element: from a
// pointer or a slice to what it holds, and from a struct to the ones it embeds.
func (w *walk) loops(t reflect.Type) bool {
	if onPath, ok := w.onPath[t]; ok {
		return onPath
	}
	w.onPath[t] = true
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice:
		if !isWhole(t.Elem()) && w.loops(t.Elem()) {
			return true
		}
	case reflect.Struct:
		for i := range t.NumField() {
			f := t.Field(i)
			if embedded := embeddedStruct(&f); embedded != nil && isRead(&f) && w.loops(embedded) {
				return true
			}
		}
	default:
	}
	w.onPath[t] = false
	return false
}

// isWhole reports whether a value of type t decodes itself. Every value xml.Unmarshal fills is addressable, so the
// methods of the pointer count.
func isWhole(t reflect.Type) bool {
	ptr := reflect.PointerTo(t)
	return ptr.Implements(reflect.TypeFor[xml.Unmarshaler]()) || ptr.Implements(reflect.TypeFor[encoding.TextUnmarshaler]())
}

// findInAttr is find for the type of an attribute, for which encoding/xml looks through slices but into no struct.
func findInAttr(t reflect.Type) reflect.Type {
	seen := make(map[reflect.Type]bool)
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
		ptr := reflect.PointerTo(t)
		if ptr.Implements(reflect.TypeFor[xml.UnmarshalerAttr]()) || ptr.Implements(reflect.TypeFor[encoding.TextUnmarshaler]()) {
			return nil
		}
		if seen[t] {
			return t
		}
		seen[t] = true
		t = t.Elem()
	}
	return nil
}

func isAttr(f *reflect.StructField) bool {
	return slices.Contains(strings.Split(f.Tag.Get("xml"), ",")[1:], "attr")
}

// embeddedStruct returns the struct that f embeds, itself or by a pointer, or nil.
func embeddedStruct(f *reflect.StructField) reflect.Type {
	t := f.Type
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if !f.Anonymous || t.Kind() != reflect.Struct {
		return nil
	}
	return t
}

// isRead reports whether encoding/xml looks at the field f.
func isRead(f *reflect.StructField) bool {
	return (f.IsExported() || f.Anonymous) && f.Tag.Get("xml") != "-"
}
