// Package xmlcycle finds the types that encoding/xml follows until the stack overflows, which no recover stops.
package xmlcycle

import (
	"encoding"
	"encoding/xml"
	"reflect"
	"slices"
	"sync"
)

// codec is one direction of encoding/xml.
type codec struct {
	types sync.Map       // map[reflect.Type]error, what check has found
	whole []reflect.Type // the interfaces through which a type takes care of itself
}

var (
	decoder = codec{whole: []reflect.Type{reflect.TypeFor[xml.Unmarshaler](), reflect.TypeFor[encoding.TextUnmarshaler]()}}
	encoder = codec{whole: []reflect.Type{reflect.TypeFor[xml.Marshaler](), reflect.TypeFor[encoding.TextMarshaler]()}}
)

// CheckUnmarshal returns an *xml.UnsupportedTypeError if decoding into v can reach a type that xml.Unmarshal never gets
// through: a struct that embeds itself, or a slice of itself.
func CheckUnmarshal(v any) error { return decoder.check(reflect.TypeOf(v)) }

// CheckMarshal is CheckUnmarshal for the encoding of v.
func CheckMarshal(v any) error { return encoder.check(reflect.TypeOf(v)) }

func (c *codec) check(t reflect.Type) error {
	if t == nil {
		return nil
	}
	if found, ok := c.types.Load(t); ok {
		err, _ := found.(error) //nolint:errcheck // nil for most types
		return err
	}
	w := walk{codec: c, seen: make(map[reflect.Type]bool), onPath: make(map[reflect.Type]bool)}
	var err error
	if cyclic := w.find(t); cyclic != nil {
		err = &xml.UnsupportedTypeError{Type: cyclic}
	}
	c.types.Store(t, err)
	return err
}

// walk visits the types encoding/xml can reach from a root.
type walk struct {
	*codec
	seen   map[reflect.Type]bool
	onPath map[reflect.Type]bool // the types loops has visited: true while on the path
}

// find returns a type below t that loops, or nil.
func (w *walk) find(t reflect.Type) reflect.Type {
	if w.seen[t] || w.isWhole(t) {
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
			if f := t.Field(i); isRead(&f) {
				if cyclic := w.find(f.Type); cyclic != nil {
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
		if !w.isWhole(t.Elem()) && w.loops(t.Elem()) {
			return true
		}
	case reflect.Struct:
		for i := range t.NumField() {
			f := t.Field(i)
			embedded := f.Type
			if embedded.Kind() == reflect.Pointer {
				embedded = embedded.Elem()
			}
			// Its own methods do not count: the fields of an embedded struct are those of t.
			if f.Anonymous && isRead(&f) && embedded.Kind() == reflect.Struct && w.loops(embedded) {
				return true
			}
		}
	default:
	}
	w.onPath[t] = false
	return false
}

func (c *codec) isWhole(t reflect.Type) bool {
	return slices.ContainsFunc(c.whole, func(i reflect.Type) bool { return t.Implements(i) || reflect.PointerTo(t).Implements(i) })
}

// isRead reports whether encoding/xml looks at the field f.
func isRead(f *reflect.StructField) bool {
	return (f.IsExported() || f.Anonymous) && f.Tag.Get("xml") != "-"
}
