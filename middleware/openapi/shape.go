package openapi

import (
	"cmp"
	"encoding"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

// Limits of a learned shape. What a handler sends can depend on what a client sent, so nothing that is stored may grow
// with the traffic. Beyond a limit the shape says less, and it stays that way.
const (
	maxShapeForms    = 8   // types at one position; with more, the position holds any value
	maxShapeKeys     = 64  // keys of an object; with more, it is a plain object
	maxShapeElements = 32  // elements of a list that are looked at
	maxShapeDepth    = 8   // levels of untyped data; anything deeper is any value
	maxShapeParts    = 512 // positions and forms of a response; with more, only its outermost forms are kept
	maxFieldName     = 64  // length of a key that names a field
	maxFieldDigits   = 4   // digits in a key that names a field
)

// valueShape describes the values at one position of a response: the response itself, an untyped field, the value of a
// key or the elements of a list. It holds types and key names, but no values. A shape never changes. A value that adds
// something results in a new shape.
type valueShape struct {
	forms   []shapeForm // in the order they were first seen
	null    bool        // a nil was seen
	unknown bool        // the position held more than a shape keeps, so it can hold any value
	closed  bool        // the response reached maxShapeParts and only learns more outermost forms
}

type formKind uint8

const (
	formType        formKind = iota // a Go type that describes its values
	formStruct                      // a struct with fields that hold untyped data
	formList                        // a list whose element type is untyped
	formObject                      // a map of interface values, whose keys are the fields of an object
	formPlainObject                 // such a map with too many keys, or with keys that are data
	formDictionary                  // a map of one untyped Go type, whose keys are data
)

// shapeForm is one of the forms that the values at a position had.
type shapeForm struct {
	typ      reflect.Type        // the type of a formType or a formStruct; for the others, a defined type or nil
	elem     *valueShape         // of a formList and a formDictionary; nil until an element was seen
	keys     map[string]shapeKey // of a formObject
	fields   []shapeField        // of a formStruct, the fields that hold untyped data
	required int                 // of a formObject, the keys every value had
	kind     formKind
}

type shapeKey struct {
	shape    *valueShape
	optional bool // a value was seen without the key
}

type shapeField struct {
	shape     *valueShape
	path      []int   // its index path, because it can be a field of an embedded struct
	parents   [][]int // the embedded structs around it that are left out with it if they are zero
	omitEmpty bool    // the options of its tag
	omitZero  bool
}

// omitted reports whether the encoder leaves the field out if it has this value.
func (f *shapeField) omitted(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Map, reflect.Slice:
		return (f.omitEmpty && v.Len() == 0) || (f.omitZero && v.IsNil())
	case reflect.Interface, reflect.Pointer:
		return (f.omitEmpty || f.omitZero) && v.IsNil()
	default:
		return f.omitZero && v.IsZero() // a struct is never empty
	}
}

// parentOmitted reports whether the encoder leaves the field out of struct v with an embedded one around it.
func (f *shapeField) parentOmitted(v reflect.Value) bool {
	for _, path := range f.parents {
		if parent, ok := fieldAt(v, path); !ok || parent.IsZero() {
			return true
		}
	}
	return false
}

// observer adds encoded values to shapes.
type observer struct {
	// inferKey is Config.InferKey, or nil. A key that it refuses for route is treated as if the map did not have it.
	inferKey func(route *fiber.Route, key string) bool
	route    *fiber.Route
	// tag is the struct tag that names the fields in the format of the values, or "" if the format is not known.
	tag string
}

// observe adds value to the shape of the values seen before it, which is nil for the first one. If value adds nothing,
// observe returns shape itself, and allocates nothing for the types and maps that handlers usually send. It only reads
// the fields that the encoder has read, because another goroutine may be writing the others.
func (o observer) observe(shape *valueShape, value any) *valueShape {
	next := o.at(shape, reflect.ValueOf(value), 0)
	if next != shape && next.size() > maxShapeParts {
		return next.outline()
	}
	return next
}

func (o observer) at(shape *valueShape, v reflect.Value, depth int) *valueShape {
	if shape != nil && shape.unknown {
		return shape
	}
	for range maxPointerDepth {
		if v.Kind() != reflect.Pointer && v.Kind() != reflect.Interface {
			break
		}
		if v.Kind() == reflect.Pointer && v.IsNil() {
			shape = shape.withNull()
			if t := derefType(v.Type()); t.Kind() != reflect.Pointer && !untyped(t) {
				shape = shape.withType(t)
			}
			return shape
		}
		v = v.Elem()
	}
	if !v.IsValid() {
		return shape.withNull()
	}
	t := v.Type()
	if shape.find(formType, t) >= 0 {
		return shape
	}
	switch {
	case t.Kind() == reflect.Pointer || t.Kind() == reflect.Interface:
		return shape.withUnknown() // a pointer that points to itself
	case o.tag == tagXML || !untyped(t):
		return shape.withType(t) // encoding/xml cannot write a map, so the type says everything
	case depth >= maxShapeDepth:
		return shape.withUnknown()
	case t.Kind() == reflect.Map && v.IsNil():
		return shape.withNull()
	case shape != nil && shape.closed:
		form := outlineOf(t)
		return shape.joinForm(&form)
	case t.Kind() == reflect.Struct:
		return o.atStruct(shape, v, depth)
	case t.Kind() == reflect.Map && t.Elem().Kind() == reflect.Interface:
		return o.atMap(shape, v, depth)
	case t.Kind() == reflect.Map:
		return o.atDictionary(shape, v, depth)
	default:
		return o.atList(shape, v, depth)
	}
}

func (o observer) atStruct(shape *valueShape, v reflect.Value, depth int) *valueShape {
	t := v.Type()
	at, form := shape.formOf(formStruct, t)
	if at < 0 {
		if form.fields = untypedFields(t, o.tag); len(form.fields) == 0 {
			return shape.withType(t)
		}
	}
	changed := false
	for i := range form.fields {
		field := form.fields[i]
		value, ok := fieldAt(v, field.path)
		if !ok || field.omitted(value) || field.parentOmitted(v) {
			continue
		}
		seen := o.at(field.shape, value, depth+1)
		if seen == field.shape {
			continue
		}
		if !changed {
			form.fields, changed = slices.Clone(form.fields), true
		}
		form.fields[i].shape = seen
	}
	if at >= 0 && !changed {
		return shape
	}
	return shape.with(at, &form)
}

func (o observer) atList(shape *valueShape, v reflect.Value, depth int) *valueShape {
	at, form := shape.formOf(formList, definedType(v.Type()))
	elem := form.elem
	for i := range min(v.Len(), maxShapeElements) {
		elem = o.at(elem, v.Index(i), depth+1)
	}
	return shape.withElem(at, &form, elem)
}

// atDictionary reads a map whose entries have one Go type and are stored under keys that tell them apart, such as
// accounts by name. The keys are data and are not kept. It looks at every entry, because a map is ranged over in a
// random order, and a part of it would show something else each time.
func (o observer) atDictionary(shape *valueShape, v reflect.Value, depth int) *valueShape {
	at, form := shape.formOf(formDictionary, definedType(v.Type()))
	elem, value := form.elem, reflect.New(v.Type().Elem()).Elem()
	for entry := v.MapRange(); entry.Next(); {
		value.SetIterValue(entry) // without a copy of its own for each entry
		elem = o.at(elem, value, depth+1)
	}
	return shape.withElem(at, &form, elem)
}

func (o observer) atMap(shape *valueShape, v reflect.Value, depth int) *valueShape {
	typ := definedType(v.Type())
	if shape.find(formPlainObject, typ) >= 0 {
		return shape
	}
	at, form := shape.formOf(formObject, typ)
	merge := mapMerge{observer: o, depth: depth, known: form.keys, later: at >= 0}
	if !merge.addAll(v) {
		return shape.with(at, &shapeForm{kind: formPlainObject, typ: typ})
	}
	if merge.required < form.required {
		merge.markMissing(v)
	}
	if at >= 0 && merge.keys == nil {
		return shape
	}
	return shape.withKeys(at, &form, merge.keys)
}

// mapMerge adds the entries of a map to the keys that are known from earlier maps.
type mapMerge struct {
	known    map[string]shapeKey // the keys known so far, never changed
	keys     map[string]shapeKey // known plus what the map adds; nil as long as it adds nothing
	observer observer
	depth    int
	required int  // how many keys every earlier map had and this one has too
	later    bool // there was an earlier map, so a key that this one adds is optional
}

// addAll adds the entries of v. It returns false if a key does not name a field, or if there are too many. The maps that
// handlers usually send are ranged over without reflection, which would copy each entry.
func (m *mapMerge) addAll(v reflect.Value) bool {
	var entries map[string]any
	switch typed := v.Interface().(type) {
	case fiber.Map:
		entries = typed
	case map[string]any:
		entries = typed
	default:
		for entry := v.MapRange(); entry.Next(); { // v.Seq2 would move m to the heap for every map
			if !m.add(entry.Key().String(), entry.Value()) {
				return false
			}
		}
		return true
	}
	for name, value := range entries {
		if !m.add(name, reflect.ValueOf(value)) {
			return false
		}
	}
	return true
}

func (m *mapMerge) add(name string, value reflect.Value) bool {
	key, ok := m.known[name]
	if !ok {
		if m.observer.inferKey != nil && !m.observer.inferKey(m.observer.route, strings.Clone(name)) {
			return true
		}
		if !namesField(name) {
			return false
		}
		key.optional = m.later
	} else if !key.optional {
		m.required++
	}
	seen := m.observer.at(key.shape, value, m.depth+1)
	if ok && seen == key.shape {
		return true
	}
	key.shape = seen
	// The name can point into the request's buffer. This also matters for a known name, because the assignment replaces
	// its key.
	m.set(strings.Clone(name), key)
	return len(m.keys) <= maxShapeKeys
}

func (m *mapMerge) set(name string, key shapeKey) {
	if m.keys == nil {
		if m.keys = maps.Clone(m.known); m.keys == nil {
			m.keys = make(map[string]shapeKey)
		}
	}
	m.keys[name] = key
}

// markMissing makes the known keys that v does not have optional.
func (m *mapMerge) markMissing(v reflect.Value) {
	present := make(map[string]bool, v.Len())
	for _, key := range v.MapKeys() {
		present[key.String()] = true
	}
	for name, key := range m.known {
		if !key.optional && !present[name] {
			key.optional = true
			m.set(name, key)
		}
	}
}

// namesField reports whether the key of a map looks like the name of a field and not like data, such as an email, a
// date or an ID. A name has few digits, and they are all in one place, as in sha256. The digits of an ID are scattered.
func namesField(key string) bool {
	if key == "" || len(key) > maxFieldName || isASCIIDigit(key[0]) {
		return false
	}
	digits, places := 0, 0
	for i := range len(key) {
		switch c := key[i]; {
		case isASCIIDigit(c):
			digits++
			if !isASCIIDigit(key[i-1]) { // i is not 0, because the first byte is no digit
				places++
			}
		case isUpper(c), isLower(c), c == '_', c == '-', c == '.', c == '$':
		default:
			return false
		}
	}
	return digits <= maxFieldDigits && places <= 1
}

// definedType returns t for a map or list type with a name of its own, because Config.TypeSchemas may have a schema for
// it. It returns nil for the others, which share a form.
func definedType(t reflect.Type) reflect.Type {
	if t.Name() == "" || t == fiberMapType {
		return nil
	}
	return t
}

var fiberMapType = reflect.TypeFor[fiber.Map]()

// formOf returns the form of a kind and type with its index, or a new one with -1.
func (s *valueShape) formOf(kind formKind, t reflect.Type) (int, shapeForm) {
	if at := s.find(kind, t); at >= 0 {
		return at, s.forms[at]
	}
	return -1, shapeForm{kind: kind, typ: t}
}

// withElem returns the shape with elem as the element of form. at is the index of form, or -1 for a new one.
func (s *valueShape) withElem(at int, form *shapeForm, elem *valueShape) *valueShape {
	if at >= 0 && elem == form.elem {
		return s
	}
	form.elem = elem
	return s.with(at, form)
}

// withKeys returns the shape with keys as the keys of form, which is an object form. at is the index of form, or -1 for
// a new one. With too many keys, the form becomes a plain object.
func (s *valueShape) withKeys(at int, form *shapeForm, keys map[string]shapeKey) *valueShape {
	if len(keys) > maxShapeKeys {
		return s.with(at, &shapeForm{kind: formPlainObject, typ: form.typ})
	}
	form.keys, form.required = keys, 0
	for _, key := range keys {
		if !key.optional {
			form.required++
		}
	}
	return s.with(at, form)
}

// combine adds other to s, in the way that observe adds a value. The shapes of single values combine into the shape of
// all of them. If other adds nothing, combine returns s itself. It changes neither shape.
func (s *valueShape) combine(other *valueShape) *valueShape {
	if s != nil && other != nil && s != other && (s.closed || other.closed) {
		return s.outline().join(other.outline())
	}
	next := s.join(other)
	if next != s && next != other && next.size() > maxShapeParts {
		return next.outline()
	}
	return next
}

// join is combine for one position, without a limit on the size of the result.
func (s *valueShape) join(other *valueShape) *valueShape {
	switch {
	case other == nil || s == other || (s != nil && s.unknown):
		return s
	case s == nil || other.unknown:
		return other
	}
	next := s
	if other.null {
		next = next.withNull()
	}
	for i := range other.forms {
		if next = next.joinForm(&other.forms[i]); next.unknown {
			break // the position has too many forms
		}
	}
	return next
}

func (s *valueShape) joinForm(form *shapeForm) *valueShape {
	at, own := s.formOf(form.kind, form.typ)
	switch {
	case form.kind == formObject && s.find(formPlainObject, form.typ) >= 0:
		return s
	case form.kind == formPlainObject && at < 0:
		return s.with(s.find(formObject, form.typ), form) // it replaces the keys known so far
	case at < 0:
		return s.with(-1, form)
	}
	switch form.kind {
	case formList, formDictionary:
		return s.withElem(at, &own, own.elem.join(form.elem))
	case formStruct:
		changed := false
		for i := range form.fields { // both have the same type and format, and so the same fields
			seen := own.fields[i].shape.join(form.fields[i].shape)
			if seen == own.fields[i].shape {
				continue
			}
			if !changed {
				own.fields, changed = slices.Clone(own.fields), true
			}
			own.fields[i].shape = seen
		}
		if !changed {
			return s
		}
		return s.with(at, &own)
	case formObject:
		merge := mapMerge{known: own.keys}
		for name, key := range form.keys {
			known, ok := own.keys[name]
			joined := shapeKey{shape: known.shape.join(key.shape), optional: !ok || known.optional || key.optional}
			if !ok || joined != known {
				merge.set(name, joined)
			}
		}
		for name, key := range own.keys {
			if _, ok := form.keys[name]; !ok && !key.optional {
				merge.set(name, shapeKey{shape: key.shape, optional: true})
			}
		}
		if merge.keys == nil {
			return s
		}
		return s.withKeys(at, &own, merge.keys)
	default:
		return s // a type or a plain object, which cannot say more
	}
}

// find returns the index of the form of a kind and type, or -1.
func (s *valueShape) find(kind formKind, t reflect.Type) int {
	if s == nil {
		return -1
	}
	for i := range s.forms {
		if s.forms[i].kind == kind && s.forms[i].typ == t {
			return i
		}
	}
	return -1
}

// with returns the shape with form at index at, or appended to the others if at is -1.
func (s *valueShape) with(at int, form *shapeForm) *valueShape {
	next := s.clone()
	if at >= 0 {
		next.forms[at] = *form
		return next
	}
	if len(next.forms) == maxShapeForms {
		return s.withUnknown()
	}
	next.forms = append(next.forms, *form)
	return next
}

func (s *valueShape) withType(t reflect.Type) *valueShape {
	if s.find(formType, t) >= 0 {
		return s
	}
	return s.with(-1, &shapeForm{kind: formType, typ: t})
}

func (s *valueShape) withNull() *valueShape {
	if s != nil && s.null {
		return s
	}
	next := s.clone()
	next.null = true
	return next
}

func (*valueShape) withUnknown() *valueShape { return anyValue }

// anyValue is the shape of a position that can hold any value.
var anyValue = &valueShape{unknown: true}

// clone returns a copy whose forms can be replaced. The copy of nil is empty.
func (s *valueShape) clone() *valueShape {
	if s == nil {
		return &valueShape{}
	}
	next := *s
	next.forms = slices.Clone(s.forms)
	return &next
}

// size counts the positions and forms of the shape.
func (s *valueShape) size() int {
	if s == nil {
		return 0
	}
	size := 1
	for i := range s.forms {
		form := &s.forms[i]
		size += 1 + form.elem.size()
		for _, key := range form.keys {
			size += key.shape.size()
		}
		for _, field := range form.fields {
			size += field.shape.size()
		}
	}
	return size
}

// outline returns the shape without the contents of its forms. It is closed, so later values only add forms to it.
func (s *valueShape) outline() *valueShape {
	if s.closed {
		return s
	}
	next := s.clone()
	next.closed = true
	for i := range next.forms {
		next.forms[i] = next.forms[i].outline()
	}
	return next
}

func (f *shapeForm) outline() shapeForm {
	switch f.kind {
	case formStruct:
		return shapeForm{kind: formType, typ: f.typ}
	case formObject:
		return shapeForm{kind: formPlainObject, typ: f.typ}
	case formList, formDictionary:
		return shapeForm{kind: f.kind, typ: f.typ, elem: f.elem.withUnknown()}
	default:
		return *f
	}
}

// outlineOf returns the outline of the form that a value of the untyped type t has.
func outlineOf(t reflect.Type) shapeForm {
	form := shapeForm{kind: formList, typ: definedType(t)}
	switch {
	case t.Kind() == reflect.Struct:
		form = shapeForm{kind: formStruct, typ: t}
	case t.Kind() == reflect.Map && t.Elem().Kind() == reflect.Interface:
		form.kind = formObject
	case t.Kind() == reflect.Map:
		form.kind = formDictionary
	default:
	}
	return form.outline()
}

// untypedTypes caches the result of untyped for each type. It holds types of the program, and nothing that depends on a
// request.
var untypedTypes sync.Map

// untyped reports whether values of t can hold data that t does not describe. That is the case if t is an interface or
// contains one, as an element, as the value of a map with string keys or as a field. A type that writes itself is
// described as that type.
func untyped(t reflect.Type) bool {
	if known, ok := untypedTypes.Load(t); ok {
		holds, isBool := known.(bool)
		return isBool && holds
	}
	found := holdsUntyped(t, map[reflect.Type]bool{})
	untypedTypes.Store(t, found)
	return found
}

func holdsUntyped(t reflect.Type, seen map[reflect.Type]bool) bool {
	if seen[t] {
		return false
	}
	seen[t] = true
	if writesItself(t) {
		return false
	}
	switch t.Kind() {
	case reflect.Interface:
		return true
	case reflect.Pointer, reflect.Slice, reflect.Array:
		return holdsUntyped(t.Elem(), seen)
	case reflect.Map:
		return t.Key().Kind() == reflect.String && holdsUntyped(t.Elem(), seen)
	case reflect.Struct:
		for i := range t.NumField() {
			if field := t.Field(i); encodedField(&field) && holdsUntyped(field.Type, seen) {
				return true
			}
		}
	default:
	}
	return false
}

var (
	schemaWriterTypes = [...]reflect.Type{
		schemaProviderType,
		reflect.TypeFor[encoding.BinaryMarshaler](), // CBOR
		reflect.TypeFor[interface{ MarshalCBOR() ([]byte, error) }](),
	}
	zeroerType     = reflect.TypeFor[interface{ IsZero() bool }]()
	untypedFormats = [...]string{tagJSON, tagCBOR, tagMsgPack}
)

// writesItself reports whether t has methods that encode its values or describe its schema.
func writesItself(t reflect.Type) bool {
	return marshalsItself(t) || slices.ContainsFunc(schemaWriterTypes[:], func(writer reflect.Type) bool {
		return implementsMarshaler(t, writer)
	})
}

// encodedField reports whether encoders look at a field. They look at exported fields and at embedded structs, whose
// own exported fields they write.
func encodedField(field *reflect.StructField) bool {
	return field.Name != "_" && (field.IsExported() || (field.Anonymous && derefType(field.Type).Kind() == reflect.Struct))
}

// untypedFieldsOf caches the result of untypedFields for each type and format, as untypedTypes does for untyped.
var untypedFieldsOf sync.Map

type structFormat struct {
	typ reflect.Type
	tag string
}

// untypedFields lists the fields of struct t that hold untyped data, including those of embedded structs. It leaves out
// the fields that the document hides and those that the encoder of the format of tag does not read, for example because
// another field takes their name. If the format is not known, it leaves out every field that at least one encoder does
// not read. It also leaves out a field with omitzero whose type has an IsZero method, because only that method tells
// whether the encoder has read the value.
func untypedFields(t reflect.Type, tag string) []shapeField {
	key := structFormat{typ: t, tag: tag}
	if known, ok := untypedFieldsOf.Load(key); ok {
		if fields, isFields := known.([]shapeField); isFields {
			return fields
		}
	}
	formats := untypedFormats[:]
	if tag != "" {
		formats = []string{tag}
	}
	var fields []shapeField
	for _, written := range writtenFields(t, formats[0]) {
		field := t.FieldByIndex(written.path)
		info := parseJSONTag(&field, formats[0])
		asksIsZero := info.omitZero && implementsMarshaler(field.Type, zeroerType)
		if tag == tagMsgPack {
			// github.com/shamaton/msgpack has no omitzero, and its omitempty leaves out the zero value.
			info.omitEmpty, info.omitZero, asksIsZero = false, info.omitEmpty, false
		}
		if !untyped(field.Type) || pathHas(t, written.path, hiddenField) || asksIsZero {
			continue
		}
		shown := shapeField{path: written.path, omitEmpty: info.omitEmpty, omitZero: info.omitZero}
		if tag == tagMsgPack {
			for depth := 1; depth < len(written.path); depth++ {
				if parent := t.FieldByIndex(written.path[:depth]); parseJSONTag(&parent, tag).omitEmpty {
					shown.parents = append(shown.parents, written.path[:depth])
				}
			}
		}
		fields = append(fields, shown)
	}
	for _, format := range formats[1:] {
		others := writtenFields(t, format)
		fields = slices.DeleteFunc(fields, func(field shapeField) bool {
			return !slices.ContainsFunc(others, func(other writtenField) bool { return slices.Equal(other.path, field.path) })
		})
	}
	untypedFieldsOf.Store(key, fields)
	return fields
}

// formatTag returns the struct tag that names the fields in a body with this media type, or "" if the media type does
// not tell the format.
func formatTag(mediaType string) string {
	base, _, _ := strings.Cut(mediaType, ";")
	format, ok := encodingOf(utilsstrings.ToLower(utils.TrimSpace(base)))
	if !ok {
		return ""
	}
	switch format {
	case encodeXML:
		return tagXML
	case encodeCBOR:
		return tagCBOR
	case encodeMsgPack:
		return tagMsgPack
	default:
		return tagJSON
	}
}

// appendTypes appends the Go types of the forms of s, at any depth.
func (s *valueShape) appendTypes(types []reflect.Type) []reflect.Type {
	if s == nil {
		return types
	}
	for i := range s.forms {
		form := &s.forms[i]
		if form.typ != nil {
			types = append(types, form.typ)
		}
		types = form.elem.appendTypes(types)
		for _, key := range form.keys {
			types = key.shape.appendTypes(types)
		}
		for _, field := range form.fields {
			types = field.shape.appendTypes(types)
		}
	}
	return types
}

// shapeSchema returns the schema of the values of a shape: that of its only form, or anyOf over several. The schema is
// empty if the position can hold any value. It is also empty if only nil was seen, because that does not tell what else
// the position holds.
func (reg *schemaRegistry) shapeSchema(shape *valueShape) map[string]any {
	if shape == nil || shape.unknown {
		return map[string]any{}
	}
	var schemas []any
	forms := shape.forms
	if len(forms) > 1 {
		// The order of the forms, and with it the names of their components, must not depend on the requests.
		forms = slices.SortedFunc(slices.Values(forms), func(a, b shapeForm) int { return cmp.Or(cmp.Compare(a.kind, b.kind), compareTypes(a.typ, b.typ)) })
	}
	for i := range forms {
		schema := reg.formSchemaOf(&forms[i])
		if len(schema) == 0 {
			return map[string]any{} // it accepts what the other forms do
		}
		// Different Go types can share a schema, as the integer types do.
		if !slices.ContainsFunc(schemas, func(other any) bool { return reflect.DeepEqual(other, schema) }) {
			schemas = append(schemas, schema)
		}
	}
	var schema map[string]any
	switch len(schemas) {
	case 0:
		return map[string]any{}
	case 1:
		schema = schemaMap(schemas[0])
	default:
		schema = map[string]any{schemaKeyAnyOf: schemas}
	}
	if shape.null {
		schema = reg.nullable(schema)
	}
	return schema
}

func (reg *schemaRegistry) formSchemaOf(form *shapeForm) map[string]any {
	kind := form.kind
	if form.typ != nil && hasCustomSchema(form.typ, reg) {
		kind = formType // the type says itself what its values are
	}
	switch kind {
	case formList:
		return map[string]any{schemaKeyType: schemaTypeArray, schemaKeyItems: reg.shapeSchema(form.elem)}
	case formDictionary:
		return map[string]any{schemaKeyType: schemaTypeObject, schemaKeyAdditional: reg.shapeSchema(form.elem)}
	case formPlainObject:
		return map[string]any{schemaKeyType: schemaTypeObject}
	case formObject:
		schema := map[string]any{schemaKeyType: schemaTypeObject}
		properties := make(map[string]any, len(form.keys))
		var required []string
		for _, name := range sortedKeys(form.keys) {
			if reg.publishesKey != nil && !reg.publishesKey(name) {
				continue
			}
			properties[name] = reg.shapeSchema(form.keys[name].shape)
			if !form.keys[name].optional {
				required = append(required, name)
			}
		}
		if len(properties) > 0 {
			schema[schemaKeyProperties] = properties
		}
		if len(required) > 0 {
			schema[schemaKeyRequired] = required
		}
		return schema
	default:
		schema := typeSchema(form.typ, nil, reg)
		reg.nullableElements(form.typ, schema)
		if kind == formStruct {
			return reg.narrowed(schema, form)
		}
		return schema
	}
}

// heldField is what an untyped field of a struct held. tagged is set if the tags of the field describe it too.
type heldField struct {
	schema map[string]any
	tagged bool
}

// narrowed adds what the untyped fields of a struct held to its schema. The component of a named struct is shared by
// every route that sends it, so what its fields held on one route is added next to the reference.
func (reg *schemaRegistry) narrowed(schema map[string]any, form *shapeForm) map[string]any {
	if reg.tagKey() == tagCBOR && writtenAsArray(form.typ) {
		return schema // its items have no names
	}
	held := make(map[string]heldField)
	for _, written := range writtenFields(form.typ, reg.tagKey()) {
		i := slices.IndexFunc(form.fields, func(field shapeField) bool { return slices.Equal(field.path, written.path) })
		if i < 0 {
			continue
		}
		field, shape := form.typ.FieldByIndex(written.path), form.fields[i].shape
		if hasCustomSchema(derefType(field.Type), reg) {
			continue // the component has the schema that the type provides itself
		}
		if field.Type.Kind() == reflect.Pointer || applyOpenAPITag(&field, map[string]any{}, reg) {
			shape = shape.withNull() // the type or the tag allows null, even if none was seen yet
		}
		if own := reg.shapeSchema(shape); len(own) > 0 {
			held[written.name] = heldField{schema: own, tagged: field.Tag.Get("openapi") != "" || field.Tag.Get("validate") != ""}
		}
	}
	if len(held) == 0 {
		return schema
	}
	properties, inline := schema[schemaKeyProperties].(map[string]any)
	if !inline {
		properties = make(map[string]any, len(held))
		schema = map[string]any{schemaKeyAllOf: []any{schema, map[string]any{schemaKeyType: schemaTypeObject, schemaKeyProperties: properties}}}
	}
	for name, field := range held {
		if described := schemaMap(properties[name]); field.tagged && len(described) > 0 {
			properties[name] = map[string]any{schemaKeyAllOf: []any{described, field.schema}}
			continue
		}
		properties[name] = field.schema
	}
	return schema
}

// flattens reports whether an encoder writes the fields of an embedded struct as fields of the struct around it.
// github.com/shamaton/msgpack skips an unexported embedded struct with all its fields.
func flattens(field *reflect.StructField, tag string) bool {
	return promotesFields(field, tag) && (tag != tagMsgPack || field.IsExported())
}

// writtenField is a field that an encoder writes, with the name it has there.
type writtenField struct {
	name string
	path []int // its index path, because it can be a field of an embedded struct
}

// writtenFields returns the fields of struct t that the encoder of the format of tag writes. A field of an embedded
// struct is one of them, unless another field takes its name.
func writtenFields(t reflect.Type, tag string) []writtenField {
	encoder := viewDecoder{tag: tag, writes: true, name: func(field *reflect.StructField) viewName {
		info := parseJSONTag(field, tag)
		if info.skip {
			return viewName{}
		}
		return viewName{name: cmp.Or(info.name, field.Name), tagged: info.name != "" || (tag == tagCBOR && cborFieldName(field).tagged)}
	}}
	view := newSourceView(t, func(field *reflect.StructField) bool { return flattens(field, tag) },
		func(*reflect.StructField) bool { return true }, []viewDecoder{encoder})
	if view == nil {
		return nil
	}
	fields := make([]writtenField, len(view.paths))
	for i, path := range view.paths {
		field := t.FieldByIndex(path)
		fields[i] = writtenField{name: encoder.name(&field).name, path: path}
	}
	return fields
}
