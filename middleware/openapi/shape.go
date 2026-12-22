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

// The bounds of a learned shape. What a handler sends can follow what a client sent, so nothing that is stored may
// grow with the traffic: past a bound the shape says less, and keeps saying it.
const (
	maxShapeForms    = 8   // the types kept at one position; a position with more holds any value
	maxShapeKeys     = 64  // the keys kept of an object; one with more is a plain object
	maxShapeElements = 32  // the elements read of a list
	maxShapeDepth    = 8   // the depth untyped data is described to; deeper it is any value
	maxShapeParts    = 512 // the positions and forms kept of a response; one with more keeps only its outermost form
	maxFieldName     = 64  // the length of a key that names a field
	maxFieldDigits   = 4   // the digits in a key that names a field
)

// valueShape is what the values at one position of a response were: the response itself, an untyped field, the value
// of a key or the elements of a list. It holds types and key names, never a value, and is never changed: a value that
// shows something new makes another shape.
type valueShape struct {
	forms   []shapeForm // in the order they were first seen
	null    bool        // a nil was seen
	unknown bool        // the position holds any value: it held more than a shape keeps
	closed  bool        // the response reached maxShapeParts and learns nothing more
}

type formKind uint8

const (
	formType        formKind = iota // a Go type that describes its values
	formStruct                      // a struct with fields that hold untyped data
	formList                        // a list whose element type is untyped
	formObject                      // a map with string keys whose element type is untyped, by its keys
	formPlainObject                 // such a map whose keys are data, or too many
)

// shapeForm is one of the forms the values at a position took.
type shapeForm struct {
	typ      reflect.Type        // of a formType or a formStruct
	elem     *valueShape         // of a formList; nil until an element was seen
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
	shape *valueShape
	index int
}

// observe adds what value shows to the shape of the values seen before it, nil for none. It returns shape itself when
// value shows nothing new, which allocates nothing for the types and maps handlers usually send. tag is the struct tag
// that names the fields in the format value was encoded in, "" when the format is not known: only fields the encoder
// read are read, since another goroutine may be writing the others.
func observe(shape *valueShape, value any, tag string) *valueShape {
	if shape != nil && shape.closed {
		return shape
	}
	next := observeAt(shape, reflect.ValueOf(value), tag, 0)
	if next != shape && next.size() > maxShapeParts {
		return next.outline()
	}
	return next
}

func observeAt(shape *valueShape, v reflect.Value, tag string, depth int) *valueShape {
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
		return shape.withUnknown() // a pointer that leads back to itself
	case tag == tagXML || !untyped(t):
		return shape.withType(t) // encoding/xml cannot write a map, so a type says all there is to say
	case depth >= maxShapeDepth:
		return shape.withUnknown()
	case t.Kind() == reflect.Struct:
		return observeStruct(shape, v, tag, depth)
	case t.Kind() == reflect.Map:
		return observeMap(shape, v, tag, depth)
	default:
		return observeList(shape, v, tag, depth)
	}
}

func observeStruct(shape *valueShape, v reflect.Value, tag string, depth int) *valueShape {
	t := v.Type()
	at := shape.find(formStruct, t)
	var form shapeForm
	if at >= 0 {
		form = shape.forms[at]
	} else {
		form = shapeForm{kind: formStruct, typ: t, fields: untypedFields(t, tag)}
		if len(form.fields) == 0 {
			return shape.withType(t)
		}
	}
	changed := at < 0 // the fields are this call's own
	for i := range form.fields {
		field := form.fields[i]
		seen := observeAt(field.shape, v.Field(field.index), tag, depth+1)
		if seen == field.shape {
			continue
		}
		if !changed {
			form.fields, changed = slices.Clone(form.fields), true
		}
		form.fields[i].shape = seen
	}
	if !changed {
		return shape
	}
	return shape.with(at, &form)
}

func observeList(shape *valueShape, v reflect.Value, tag string, depth int) *valueShape {
	at := shape.find(formList, nil)
	form := shapeForm{kind: formList}
	if at >= 0 {
		form = shape.forms[at]
	}
	elem := form.elem
	for i := range min(v.Len(), maxShapeElements) {
		elem = observeAt(elem, v.Index(i), tag, depth+1)
	}
	if at >= 0 && elem == form.elem {
		return shape
	}
	form.elem = elem
	return shape.with(at, &form)
}

func observeMap(shape *valueShape, v reflect.Value, tag string, depth int) *valueShape {
	if v.IsNil() {
		return shape.withNull()
	}
	if shape.find(formPlainObject, nil) >= 0 {
		return shape
	}
	at := shape.find(formObject, nil)
	merge := mapMerge{tag: tag, depth: depth}
	required := 0
	if at >= 0 {
		merge.known, merge.later = shape.forms[at].keys, true
		required = shape.forms[at].required
	}
	if v.Len() > maxShapeKeys || !merge.addAll(v) || len(merge.keys) > maxShapeKeys {
		return shape.with(at, &shapeForm{kind: formPlainObject})
	}
	if merge.required < required {
		merge.markMissing(v)
	}
	if at >= 0 && merge.keys == nil {
		return shape
	}
	form := shapeForm{kind: formObject, keys: merge.keys}
	for _, key := range form.keys {
		if !key.optional {
			form.required++
		}
	}
	return shape.with(at, &form)
}

// mapMerge adds the entries of a map to the keys kept of the maps seen before it.
type mapMerge struct {
	known    map[string]shapeKey // the keys kept so far, never changed
	keys     map[string]shapeKey // known with what the map shows; nil while that is nothing new
	tag      string
	depth    int
	required int  // the keys of known that every map had, and this one has
	later    bool // a map was seen before this one, so a key it adds is optional
}

// addAll adds the entries of v, and reports false when a key does not name a field. It ranges over the maps that
// handlers usually send without reflection, which would copy each entry.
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
		if !namesField(name) {
			return false
		}
		key.optional = m.later
	} else if !key.optional {
		m.required++
	}
	seen := observeAt(key.shape, value, m.tag, m.depth+1)
	if ok && seen == key.shape {
		return true
	}
	key.shape = seen
	// The name can point into the buffer of the request, and an assignment replaces the key of a known name too.
	m.set(strings.Clone(name), key)
	return true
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

// namesField reports whether a map's key looks like the name of a field, rather than like the data an entry is
// stored under: an email, a date, an ID.
func namesField(key string) bool {
	if key == "" || len(key) > maxFieldName || isASCIIDigit(key[0]) {
		return false
	}
	digits := 0
	for i := range len(key) {
		switch c := key[i]; {
		case isASCIIDigit(c):
			digits++
		case isUpper(c), isLower(c), c == '_', c == '-', c == '.', c == '$':
		default:
			return false
		}
	}
	return digits <= maxFieldDigits
}

// find returns the index of the form of a kind, and for a type or a struct of type t, or -1.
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

// with returns the shape with form in place of the one at index at, or after the others for -1.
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

func (*valueShape) withUnknown() *valueShape { return &valueShape{unknown: true} }

// clone returns a copy whose forms may be replaced; that of nil is empty.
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

// outline returns the shape without what its forms hold, closed to what later values show.
func (s *valueShape) outline() *valueShape {
	next := s.clone()
	next.closed = true
	for i := range next.forms {
		switch form := &next.forms[i]; form.kind {
		case formStruct:
			*form = shapeForm{kind: formType, typ: form.typ}
		case formList:
			form.elem = form.elem.withUnknown()
		case formObject:
			*form = shapeForm{kind: formPlainObject}
		default:
		}
	}
	return next
}

// untypedTypes remembers what untyped found for each type: the types of a program, never what a request holds.
var untypedTypes sync.Map

// untyped reports whether values of t can hold data that t does not describe: t is an interface, or has one in an
// element, in the value of a string-keyed map or in a field. A type that writes itself is described as such.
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
	untypedFormats = [...]string{tagJSON, tagCBOR, tagMsgPack}
)

// writesItself reports whether an encoder or the document takes a value of t, or its schema, from its methods.
func writesItself(t reflect.Type) bool {
	return marshalsItself(t) || slices.ContainsFunc(schemaWriterTypes[:], func(writer reflect.Type) bool {
		return implementsMarshaler(t, writer)
	})
}

// encodedField reports whether encoders look at a field: an exported one, or an embedded struct, whose own exported
// fields they write.
func encodedField(field *reflect.StructField) bool {
	return field.Name != "_" && (field.IsExported() || (field.Anonymous && derefType(field.Type).Kind() == reflect.Struct))
}

// untypedFields lists the fields of struct t that hold untyped data, without those the document hides and those the
// encoder of the format of tag does not read; for an unknown format, without those any encoder does not read.
func untypedFields(t reflect.Type, tag string) []shapeField {
	formats := untypedFormats[:]
	if tag != "" {
		formats = []string{tag}
	}
	var fields []shapeField
	for i := range t.NumField() {
		field := t.Field(i)
		if !encodedField(&field) || hiddenField(&field) || !untyped(field.Type) {
			continue
		}
		if slices.ContainsFunc(formats, func(format string) bool {
			// github.com/shamaton/msgpack skips an unexported embedded struct with all its fields.
			return parseJSONTag(&field, format).skip || (format == tagMsgPack && !field.IsExported())
		}) {
			continue
		}
		fields = append(fields, shapeField{index: i})
	}
	return fields
}

// formatTag is the struct tag that names the fields of a body of a media type, or "" for a format it does not tell.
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

// shapeSchema describes the values of a shape: by the schema of its only form, or by anyOf over several. It is empty
// for a position that holds any value, also one where only nil was seen, as that does not tell what else it holds.
func (reg *schemaRegistry) shapeSchema(shape *valueShape) map[string]any {
	if shape == nil || shape.unknown {
		return map[string]any{}
	}
	var schemas []any
	for i := range shape.forms {
		schema := reg.formSchemaOf(&shape.forms[i])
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
	switch form.kind {
	case formList:
		return map[string]any{schemaKeyType: schemaTypeArray, schemaKeyItems: reg.shapeSchema(form.elem)}
	case formPlainObject:
		return map[string]any{schemaKeyType: schemaTypeObject}
	case formObject:
		schema := map[string]any{schemaKeyType: schemaTypeObject}
		if len(form.keys) == 0 {
			return schema
		}
		properties := make(map[string]any, len(form.keys))
		var required []string
		for _, name := range sortedKeys(form.keys) {
			properties[name] = reg.shapeSchema(form.keys[name].shape)
			if !form.keys[name].optional {
				required = append(required, name)
			}
		}
		schema[schemaKeyProperties] = properties
		if len(required) > 0 {
			schema[schemaKeyRequired] = required
		}
		return schema
	default:
		schema := typeSchema(form.typ, nil, reg)
		reg.nullableElements(form.typ, schema)
		if form.kind == formStruct && !hasCustomSchema(form.typ, reg) {
			return reg.narrowed(schema, form)
		}
		return schema
	}
}

// narrowed adds to the schema of a struct what its untyped fields held. The component of a named struct is shared by
// every route that sends it, so what the fields held on one route goes beside the reference.
func (reg *schemaRegistry) narrowed(schema map[string]any, form *shapeForm) map[string]any {
	held := make(map[string]any)
	reg.addHeld(held, propertyNames(form.typ, reg.tagKey()), form, nil)
	if len(held) == 0 {
		return schema
	}
	if properties, inline := schema[schemaKeyProperties].(map[string]any); inline {
		maps.Copy(properties, held)
		return schema
	}
	return map[string]any{schemaKeyAllOf: []any{schema, map[string]any{schemaKeyType: schemaTypeObject, schemaKeyProperties: held}}}
}

// addHeld adds the schema of each untyped field of form under its property name, those of embedded structs included.
// names are the properties of the outermost struct by the index paths of their fields, and path leads to form in it.
func (reg *schemaRegistry) addHeld(held map[string]any, names map[string]string, form *shapeForm, path []int) {
	for _, field := range form.fields {
		at := append(slices.Clip(path), field.index)
		if name, ok := names[fieldPathKey(at)]; ok {
			if schema := reg.shapeSchema(field.shape); len(schema) > 0 {
				held[name] = schema
			}
			continue
		}
		if embed := form.typ.Field(field.index); promotes(&embed, reg.tagKey()) && field.shape != nil {
			for i := range field.shape.forms {
				if inner := &field.shape.forms[i]; inner.kind == formStruct {
					reg.addHeld(held, names, inner, at)
				}
			}
		}
	}
}

// promotes reports whether an encoder writes the fields of an embedded struct as those of the struct around it.
func promotes(field *reflect.StructField, tag string) bool {
	info := parseJSONTag(field, tag)
	return embedsStruct(field) && derefType(field.Type) != timeType && !info.skip && info.name == ""
}

// propertyNames maps the index path of each field of struct t that an encoder writes, by fieldPathKey, to its name.
func propertyNames(t reflect.Type, tag string) map[string]string {
	candidates := viewCandidates(t,
		func(field *reflect.StructField) bool { return promotes(field, tag) },
		func(*reflect.StructField) bool { return true })
	names := make(map[string]string, len(candidates))
	for name, i := range dominantFields(candidates, &viewDecoder{tag: tag, name: func(field *reflect.StructField) viewName {
		info := parseJSONTag(field, tag)
		if info.skip {
			return viewName{}
		}
		return viewName{name: cmp.Or(info.name, field.Name), tagged: info.name != ""}
	}}) {
		if i != noField {
			names[fieldPathKey(candidates[i].path)] = name
		}
	}
	return names
}
