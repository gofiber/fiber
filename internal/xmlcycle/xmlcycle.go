// Package xmlcycle finds the types that encoding/xml follows until the stack overflows, which no recover stops.
package xmlcycle

import (
	"encoding"
	"encoding/xml"
	"reflect"
	"sync"
)

// types caches what Check has found: map[reflect.Type]error.
var types sync.Map

// Check returns an *xml.UnsupportedTypeError if decoding into v can reach a type that xml.Unmarshal never gets through:
// a struct that embeds itself, or a slice of itself.
func Check(v any) error {
	t := reflect.TypeOf(v)
	if t == nil {
		return nil
	}
	if found, ok := types.Load(t); ok {
		err, _ := found.(error) //nolint:errcheck // nil for most types
		return err
	}
	w := walk{seen: make(map[reflect.Type]bool), onPath: make(map[reflect.Type]bool)}
	var err error
	if cyclic := w.find(t, false); cyclic != nil {
		err = &xml.UnsupportedTypeError{Type: cyclic}
	}
	types.Store(t, err)
	return err
}

// walk visits the types encoding/xml can reach from a root.
type walk struct {
	seen   map[reflect.Type]bool
	onPath map[reflect.Type]bool // the types loops has visited: true while on the path
}

// find returns a type below t that loops, or nil. The own methods of an embedded struct do not count: its fields are
// those of the struct around it.
func (w *walk) find(t reflect.Type, embedded bool) reflect.Type {
	if w.seen[t] || (!embedded && isWhole(t)) {
		return nil
	}
	w.seen[t] = true
	if w.loops(t) {
		return t
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array:
		return w.find(t.Elem(), embedded)
	case reflect.Struct:
		for i := range t.NumField() {
			if f := t.Field(i); isRead(&f) {
				if cyclic := w.find(f.Type, f.Anonymous); cyclic != nil {
					return cyclic
				}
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
			embedded := f.Type
			if embedded.Kind() == reflect.Pointer {
				embedded = embedded.Elem()
			}
			if f.Anonymous && isRead(&f) && embedded.Kind() == reflect.Struct && w.loops(embedded) {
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

// isRead reports whether encoding/xml looks at the field f.
func isRead(f *reflect.StructField) bool {
	return (f.IsExported() || f.Anonymous) && f.Tag.Get("xml") != "-"
}
