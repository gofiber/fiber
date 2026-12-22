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
	formObject                      // a map of interface values, by its keys: they are the fields of an object
	formPlainObject                 // such a map whose keys are data, or too many
	formDictionary                  // a map of one Go type that is untyped, whose keys are data
)

// shapeForm is one of the forms the values at a position took.
type shapeForm struct {
	typ      reflect.Type        // the type of a formType or a formStruct; of the others, a defined type, or nil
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
	case t.Kind() == reflect.Map && v.IsNil():
		return shape.withNull()
	case t.Kind() == reflect.Map && t.Elem().Kind() == reflect.Interface:
		return observeMap(shape, v, tag, depth)
	case t.Kind() == reflect.Map:
		return observeDictionary(shape, v, tag, depth)
	default:
		return observeList(shape, v, tag, depth)
	}
}

func observeStruct(shape *valueShape, v reflect.Value, tag string, depth int) *valueShape {
	t := v.Type()
	at, form := shape.formOf(formStruct, t)
	if at < 0 {
		if form.fields = untypedFields(t, tag); len(form.fields) == 0 {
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
	at, form := shape.formOf(formList, definedType(v.Type()))
	elem := form.elem
	for i := range min(v.Len(), maxShapeElements) {
		elem = observeAt(elem, v.Index(i), tag, depth+1)
	}
	return shape.withElem(at, &form, elem)
}

// observeDictionary reads a map of one Go type, which holds entries of a kind under keys that tell them apart, such as
// accounts by name: the keys are data, and are not kept.
func observeDictionary(shape *valueShape, v reflect.Value, tag string, depth int) *valueShape {
	at, form := shape.formOf(formDictionary, definedType(v.Type()))
	elem, read := form.elem, 0
	for entry := v.MapRange(); read < maxShapeElements && entry.Next(); read++ {
		elem = observeAt(elem, entry.Value(), tag, depth+1)
	}
	return shape.withElem(at, &form, elem)
}

func observeMap(shape *valueShape, v reflect.Value, tag string, depth int) *valueShape {
	typ := definedType(v.Type())
	if shape.find(formPlainObject, typ) >= 0 {
		return shape
	}
	at, form := shape.formOf(formObject, typ)
	merge := mapMerge{tag: tag, depth: depth, known: form.keys, later: at >= 0}
	if v.Len() > maxShapeKeys || !merge.addAll(v) {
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
// stored under: an email, a date, an ID. A name has few digits, all in one place, as in sha256; those of an ID are
// scattered.
func namesField(key string) bool {
	if key == "" || len(key) > maxFieldName || isASCIIDigit(key[0]) {
		return false
	}
	digits, places := 0, 0
	for i := range len(key) {
		switch c := key[i]; {
		case isASCIIDigit(c):
			digits++
			if !isASCIIDigit(key[i-1]) { // the first byte is no digit
				places++
			}
		case isUpper(c), isLower(c), c == '_', c == '-', c == '.', c == '$':
		default:
			return false
		}
	}
	return digits <= maxFieldDigits && places <= 1
}

// definedType returns t for a map or list type with a name of its own, whose schema Config.TypeSchemas may give, and
// nil for the others, which share a form.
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

// withElem returns the shape with elem as the element of form, which is the one at index at, or a new one for -1.
func (s *valueShape) withElem(at int, form *shapeForm, elem *valueShape) *valueShape {
	if at >= 0 && elem == form.elem {
		return s
	}
	form.elem = elem
	return s.with(at, form)
}

// withKeys returns the shape with keys as the keys of form, which is the object form at index at, or a new one for -1.
// Too many make it a plain object.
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

// combine adds what other shows to s, as observe adds what a value shows: the shapes of single values combine into the
// shape of all of them. It returns s itself when other shows nothing new, and changes neither.
func (s *valueShape) combine(other *valueShape) *valueShape {
	if s != nil && s.closed {
		return s
	}
	next := s.join(other)
	if next != s && next != other && (other.closed || next.size() > maxShapeParts) {
		return next.outline()
	}
	return next
}

// join is combine for one position, whatever it adds up to.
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
			break // more forms than a position keeps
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
		return s.with(s.find(formObject, form.typ), form) // in place of the keys kept so far
	case at < 0:
		return s.with(-1, form)
	}
	switch form.kind {
	case formList, formDictionary:
		return s.withElem(at, &own, own.elem.join(form.elem))
	case formStruct:
		changed := false
		for i := range form.fields { // of one type and format, so the same fields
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
		return s // a type or a plain object, which says all it can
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
		case formList, formDictionary:
			form.elem = form.elem.withUnknown()
		case formObject:
			*form = shapeForm{kind: formPlainObject, typ: form.typ}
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
		if kind == formStruct {
			return reg.narrowed(schema, form)
		}
		return schema
	}
}

// heldField is what an untyped field of a struct held. tagged is set when its tags describe it too.
type heldField struct {
	schema map[string]any
	tagged bool
}

// narrowed adds to the schema of a struct what its untyped fields held. The component of a named struct is shared by
// every route that sends it, so what the fields held on one route goes beside the reference.
func (reg *schemaRegistry) narrowed(schema map[string]any, form *shapeForm) map[string]any {
	held := make(map[string]heldField)
	reg.addHeld(held, propertyNames(form.typ, reg.tagKey()), form, nil)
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

// addHeld adds the schema of each untyped field of form under its property name, those of embedded structs included.
// names are the properties of the outermost struct by the index paths of their fields, and path leads to form in it.
func (reg *schemaRegistry) addHeld(held map[string]heldField, names map[string]string, form *shapeForm, path []int) {
	for i := range form.fields {
		at := append(slices.Clip(path), form.fields[i].index)
		field, shape := form.typ.Field(form.fields[i].index), form.fields[i].shape
		if name, ok := names[fieldPathKey(at)]; ok {
			if hasCustomSchema(derefType(field.Type), reg) {
				continue // the component has the schema its type describes itself with
			}
			if field.Type.Kind() == reflect.Pointer || applyOpenAPITag(&field, map[string]any{}) {
				shape = shape.withNull() // the type or the tag allows a null that was not seen yet
			}
			if schema := reg.shapeSchema(shape); len(schema) > 0 {
				held[name] = heldField{schema: schema, tagged: field.Tag.Get("openapi") != "" || field.Tag.Get("validate") != ""}
			}
			continue
		}
		if shape == nil || !promotes(&field, reg.tagKey()) {
			continue
		}
		for k := range shape.forms {
			if shape.forms[k].kind == formStruct {
				reg.addHeld(held, names, &shape.forms[k], at)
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
