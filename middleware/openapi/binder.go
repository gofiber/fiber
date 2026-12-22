package openapi

import (
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

// This file describes what Fiber's binders make of a Go type. A form, the query, the headers, the cookies and the path
// are not read by a decoder of a format such as encoding/json but by github.com/gofiber/schema, which has rules of its
// own for the names of the fields, the types it reads and how the keys below a nested value are spelled.

// bindKind is how the binders' decoder fills a field, which follows from the field's type.
type bindKind uint8

const (
	// bindNever is a field the decoder leaves out: it reads no key, nor hides another field of its name.
	bindNever bindKind = iota
	// bindFails is a field that has its key, yet fails the bind whatever is sent for it: an array.
	bindFails
	// bindFile is filled from an uploaded file part.
	bindFile
	// bindValue is read from the values of its own key: one value, or one per item of a list.
	bindValue
	// bindObject is a struct or a map, read from the keys below its own: filter[min], or filter.min.
	bindObject
	// bindList is a list of structs, read from the indexes below its key: items[0][name], or times[0] for one whose
	// items are texts, such as time.Time.
	bindList
)

// styleDeepObject serializes an object as the binders read one from the query or a form: filter[min]=1&filter[max]=2.
const styleDeepObject = "deepObject"

// readsText reports whether the decoder reads a value of t as one text, through its UnmarshalText.
func readsText(t reflect.Type) bool {
	return t.Kind() != reflect.Interface && implementsMarshaler(t, textUnmarshalerType)
}

// indirectType strips the one pointer the decoder follows.
func indirectType(t reflect.Type) reflect.Type {
	if t.Kind() == reflect.Pointer {
		return t.Elem()
	}
	return t
}

func isBindScalar(kind reflect.Kind) bool {
	switch kind {
	case reflect.String, reflect.Bool, reflect.Float32, reflect.Float64,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	default:
		return false
	}
}

// converted reports whether t has a schema of its own that says a converter (binder.SetParserDecoder) reads it from
// one value: a type the decoder reads in no other way, or a struct or map described as something else than an object.
func (reg *schemaRegistry) converted(t reflect.Type) bool {
	if !hasCustomSchema(t, reg) {
		return false
	}
	raw, _ := customSchemaValue(t, reg)
	schema, isMap := asMap(raw)
	if !isMap {
		return false // the schema of another Go type
	}
	typ, isName := schema[schemaKeyType].(string)
	return isName && typ != schemaTypeObject
}

// readsWhole reports whether the decoder reads a value of t, of any kind, from one text.
func (reg *schemaRegistry) readsWhole(t reflect.Type) bool {
	return readsText(t) || reg.converted(t)
}

// bindKindOf is how the decoder fills a field of type t.
func (reg *schemaRegistry) bindKindOf(t reflect.Type) bindKind {
	if holdsFileHeaders(t) {
		return bindFile
	}
	kind := reg.decoderKind(t)
	if (kind == bindNever || kind == bindFails) && hasCustomSchema(indirectType(t), reg) {
		return bindValue
	}
	return kind
}

func (reg *schemaRegistry) decoderKind(t reflect.Type) bindKind {
	isMap := t.Kind() == reflect.Map // the decoder follows no pointer to a map
	t = indirectType(t)
	if reg.readsWhole(t) {
		return bindValue
	}
	switch t.Kind() {
	case reflect.Struct:
		return bindObject
	case reflect.Map:
		if !isMap || t.Key().Kind() != reflect.String || t.Elem().Kind() == reflect.Map {
			return bindNever
		}
		switch kind := reg.bindKindOf(t.Elem()); {
		case kind == bindValue || (kind == bindList && reg.readsWhole(indirectType(indirectType(t.Elem()).Elem()))):
			return bindObject // the values of a map are read whole, a list of texts too
		case kind == bindFails:
			return bindFails
		default:
			return bindNever
		}
	case reflect.Slice:
		elem := indirectType(t.Elem())
		switch {
		case elem.Kind() == reflect.Struct:
			return bindList
		case reg.readsWhole(elem):
			return bindValue
		case elem.Kind() == reflect.Array:
			return reg.bindKindOf(elem)
		case isBindScalar(elem.Kind()):
			return bindValue
		default:
			return bindNever
		}
	case reflect.Array:
		elem := indirectType(t.Elem())
		if readsText(elem) || elem.Kind() == reflect.Struct || isBindScalar(elem.Kind()) {
			return bindFails
		}
		return bindNever
	default:
		if isBindScalar(t.Kind()) {
			return bindValue
		}
		return bindNever
	}
}

// promotesFields reports whether the decoder promotes the fields of an embedded field into the struct that holds it.
// It does whatever name the tag of the embedded field gives.
func (reg *schemaRegistry) promotesFields(field *reflect.StructField) bool {
	return field.Anonymous && indirectType(field.Type).Kind() == reflect.Struct && !holdsFileHeaders(field.Type) &&
		reg.bindKindOf(field.Type) == bindObject
}

// reachableName reports whether a key can name a field called name. A key splits at its dots, and one of the query or
// a form at its brackets too, so a name that holds one is never found.
func reachableName(name, tagKey string) bool {
	if tagKey == fiber.BindSourceQuery || tagKey == tagForm {
		return !strings.ContainsAny(name, ".[]")
	}
	return !strings.Contains(name, ".")
}

// bindKey is the key the binder of tagKey finds a field by: its tag name, else its Go name, in lower case, as the
// binder matches a key in any case, except a cookie's tag name, which the cookie binder matches as written; "" for a
// field tagged "-", which the binder does not see.
func bindKey(field *reflect.StructField, tagKey string) string {
	name, _, _ := utils.CutByte(field.Tag.Get(tagKey), ',')
	switch {
	case name == "-":
		return ""
	case name == "":
		name = field.Name
	case tagKey == fiber.BindSourceCookie:
		return name
	}
	return utilsstrings.ToLower(name)
}

// fieldID names a struct field by the struct type that declares it and its index there. Of the fields of one key,
// boundFields keeps one only when a single path reaches it, so the id is the same whichever path a walk of the struct
// reaches the field by.
type fieldID struct {
	t     reflect.Type
	index int
}

// boundFields are, for each key the binder of tagKey finds in struct t, the field that takes the key, as the decoder
// resolves keys: a struct's own field, the first of them; else the one of the one embedded struct that promotes it,
// and none when two embedded structs promote it, at any depth, so a struct embedded twice promotes nothing. An
// embedded struct is itself a field, called like its type when no tag names it, which hides a field of that name it
// or another embedded struct promotes, except from the cookie binder. The field that takes a key need not be one the
// binder fills: it can be unexported or of a type it does not read, and openapi:"-" can hide it.
func (reg *schemaRegistry) boundFields(t reflect.Type, tagKey string) map[string]fieldID {
	return reg.structBoundFields(t, tagKey, map[reflect.Type]bool{t: true})
}

// structBoundFields is boundFields for struct t, reached by a path through the types in path, which an embedded
// struct leading back to one of them is not walked again for.
func (reg *schemaRegistry) structBoundFields(t reflect.Type, tagKey string, path map[reflect.Type]bool) map[string]fieldID {
	own := map[string]fieldID{}
	var promoted []map[string]fieldID // the keys each embedded struct promotes, and their fields
	for i := range t.NumField() {
		field := t.Field(i)
		key := bindKey(&field, tagKey)
		if key == "" || reg.bindKindOf(field.Type) == bindNever {
			continue
		}
		if reg.promotesFields(&field) {
			embedded := indirectType(field.Type)
			if !path[embedded] {
				path[embedded] = true
				promoted = append(promoted, reg.structBoundFields(embedded, tagKey, path))
				delete(path, embedded)
				if tagKey == fiber.BindSourceCookie {
					continue
				}
			}
		}
		if _, taken := own[key]; !taken {
			own[key] = fieldID{t: t, index: i}
		}
	}
	bound := maps.Clone(own)
	for i, fields := range promoted {
		for key, id := range fields {
			if _, taken := own[key]; taken || promotedByAnother(promoted, i, key) {
				continue // the struct's own field takes the key, or two embedded structs promote it and none is filled
			}
			bound[key] = id
		}
	}
	return bound
}

// promotedByAnother reports whether an embedded struct other than promoted[i] promotes key.
func promotedByAnother(promoted []map[string]fieldID, i int, key string) bool {
	for j, fields := range promoted {
		if _, ok := fields[key]; ok && j != i {
			return true
		}
	}
	return false
}

// binderFields are the fields of a struct one of the binders fills, which its schema or its parameters document.
type binderFields struct {
	reg *schemaRegistry
	// bound maps each key to the field that takes it.
	bound map[string]fieldID
	// expands reports whether the fields of an embedded field are documented as fields of the struct itself.
	expands func(*reflect.StructField) bool
	tagKey  string
}

// binderFieldsOf are the fields of struct t the binder of tagKey fills.
func (reg *schemaRegistry) binderFieldsOf(t reflect.Type, tagKey string) *binderFields {
	return &binderFields{reg: reg, tagKey: tagKey, bound: reg.boundFields(t, tagKey), expands: func(field *reflect.StructField) bool {
		if !reg.promotesFields(field) {
			return false
		}
		// The binder reads a struct a tag names below that name too, which is how it is documented, unless no key can
		// spell the name. A cookie's binder does not.
		name, _, _ := utils.CutByte(field.Tag.Get(tagKey), ',')
		return name == "" || !reachableName(name, tagKey) || (tagKey == fiber.BindSourceCookie && name != "-")
	}}
}

// typedFormFieldsOf are the fields of struct t a typed route binds from a form. It decodes the body into a view of t
// that holds the fields each on its own, so the names resolve among the fields of the view.
func (reg *schemaRegistry) typedFormFieldsOf(t reflect.Type) *binderFields {
	fields := &binderFields{reg: reg, tagKey: tagForm, bound: map[string]fieldID{}, expands: embedsBodyStruct}
	view := newSourceView(t, embedsBodyStruct, isBodyField, bodyDecoders[:])
	if view == nil {
		return fields
	}
	for i, path := range view.paths {
		field := view.typ.Field(i)
		key := bindKey(&field, tagForm)
		if _, taken := fields.bound[key]; taken || key == "" || reg.bindKindOf(field.Type) == bindNever {
			continue
		}
		owner := t
		for _, index := range path[:len(path)-1] {
			owner = derefType(owner.Field(index).Type)
		}
		fields.bound[key] = fieldID{t: owner, index: path[len(path)-1]}
	}
	return fields
}

// fills reports whether the binder fills the field with index i of struct t, one of those the struct promotes the
// fields of, from the request.
func (f *binderFields) fills(t reflect.Type, i int, field *reflect.StructField) bool {
	key := bindKey(field, f.tagKey)
	if key == "" || !field.IsExported() || f.bound[key] != (fieldID{t: t, index: i}) {
		return false
	}
	name, _, _ := utils.CutByte(field.Tag.Get(f.tagKey), ',')
	if !reachableName(name, f.tagKey) {
		return false
	}
	if name == "" && f.tagKey == fiber.BindSourceCookie {
		if _, taken := f.bound[field.Name]; taken {
			return false // a cookie of the field's Go name fills the field that has it as its tag
		}
	}
	switch f.reg.bindKindOf(field.Type) {
	case bindNever, bindFails:
		return false
	case bindFile:
		return f.tagKey == tagForm // only the part of a form carries a file
	default:
		return true
	}
}

// list are the documented ones of the fields, in the order struct t declares them, with the fields of an embedded
// struct in its place: not those openapi:"-" hides, nor those tagged for another location and not for this one.
func (f *binderFields) list(t reflect.Type) []reflect.StructField {
	return f.appendList(nil, t, map[reflect.Type]bool{t: true})
}

func (f *binderFields) appendList(out []reflect.StructField, t reflect.Type, expanded map[reflect.Type]bool) []reflect.StructField {
	for i := range t.NumField() {
		field := t.Field(i)
		if hiddenField(&field) {
			continue
		}
		if f.expands(&field) {
			if embedded := derefType(field.Type); !expanded[embedded] {
				expanded[embedded] = true
				out = f.appendList(out, embedded, expanded)
			}
			continue
		}
		if f.fills(t, i, &field) && (field.Tag.Get(f.tagKey) != "" || !taggedForAnotherLocation(&field, f.tagKey)) {
			out = append(out, field)
		}
	}
	return out
}

// isParameterTag reports whether tag is the one of a parameter location, not of a body.
func isParameterTag(tag string) bool {
	switch tag {
	case fiber.BindSourceQuery, fiber.BindSourceHeader, fiber.BindSourceCookie, fiber.BindSourceURI:
		return true
	default:
		return false
	}
}

// bindersDecode reports whether the values being described are read by the binders' decoder: parameters and forms.
func (reg *schemaRegistry) bindersDecode() bool {
	return reg.tagKey() == tagForm || isParameterTag(reg.tagKey())
}

// withTag calls describe while the schemas are those of the values a decoder that reads tag fills.
func (reg *schemaRegistry) withTag(tag string, describe func()) {
	if reg == nil {
		describe()
		return
	}
	previous := reg.tag
	reg.tag = tag
	defer func() { reg.tag = previous }()
	describe()
}

// binderOption returns the value of an option of a field's tag that the binders read, such as 3 for "default:3", and
// whether the tag has the option.
func binderOption(field *reflect.StructField, tagKey, option string) (string, bool) {
	_, options, _ := utils.CutByte(field.Tag.Get(tagKey), ',')
	for candidate := range strings.SplitSeq(options, ",") {
		if name, value, _ := strings.Cut(candidate, ":"); name == option {
			return value, true
		}
	}
	return "", false
}

// binderDefault is the value the binder gives a field the request does not carry, from the default option of its tag,
// as its schema writes it: the items of a list are parted by "|". It is false for a default the binder does not set, as
// the type takes none or the text is no value of it, and nil for one of a type the binder reads from a text of its own,
// which the default is not.
func binderDefault(field *reflect.StructField, tagKey string) (any, bool) {
	text, _ := binderOption(field, tagKey, keyDefault)
	if text == "" {
		return nil, false
	}
	if field.Type.Kind() != reflect.Slice {
		value, ok := scalarDefault(text, indirectType(field.Type))
		if readsText(field.Type) {
			value = nil
		}
		return value, ok
	}
	var list []any
	for item := range strings.SplitSeq(text, "|") {
		value, ok := scalarDefault(item, field.Type.Elem())
		if !ok {
			return nil, false
		}
		list = append(list, value)
	}
	if readsText(field.Type) || readsText(field.Type.Elem()) {
		return nil, true
	}
	return list, true
}

// applyBinderDefault adds the default the binder gives a field to its schema, and reports whether it gives one.
func applyBinderDefault(field *reflect.StructField, tagKey string, schema map[string]any) bool {
	value, ok := binderDefault(field, tagKey)
	if ok && value != nil {
		schema[keyDefault] = value
	}
	return ok
}

// scalarDefault is text as a value of type t, read as the decoder reads one; false when it is none.
func scalarDefault(text string, t reflect.Type) (any, bool) {
	var value any
	var err error
	switch t.Kind() {
	case reflect.String:
		value = text
	case reflect.Bool:
		value, err = strconv.ParseBool(text)
		if text == "on" {
			value, err = true, nil
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		value, err = strconv.ParseInt(text, 10, t.Bits())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		value, err = strconv.ParseUint(text, 10, t.Bits())
	case reflect.Float32, reflect.Float64:
		value, err = parseFloat(text)
	default:
		return nil, false
	}
	return value, err == nil
}

// binderRequires reports whether a request that carries nothing for a field is refused: the binder misses a field whose
// tag has the required option, and the validator, whose rules validated says require it, one no default stands in for.
// A struct held by value is missed with the first field in it that is; the binder looks for none below a nil pointer.
func (reg *schemaRegistry) binderRequires(field *reflect.StructField, tagKey string, validated, defaulted bool) bool { //nolint:revive // flag-parameter: both are properties of the field
	if _, required := binderOption(field, tagKey, schemaKeyRequired); required || (validated && !defaulted) {
		return true
	}
	return field.Type.Kind() == reflect.Struct && reg.bindKindOf(field.Type) == bindObject &&
		reg.requiresInput(field.Type, tagKey, field.Tag.Get("validate") == "")
}

// requiresInput reports whether the binder of tagKey refuses a request with nothing for struct t, or, when validates
// is set, the validator does. A validate tag on the field that holds the struct can keep the validator out of it.
func (reg *schemaRegistry) requiresInput(t reflect.Type, tagKey string, validates bool) bool { //nolint:revive // flag-parameter: validates is a property of the field
	fields := reg.binderFieldsOf(t, tagKey).list(t)
	return slices.ContainsFunc(fields, func(field reflect.StructField) bool {
		_, defaulted := binderDefault(&field, tagKey)
		return reg.binderRequires(&field, tagKey, validates && validateRequires(&field), defaulted)
	})
}

// ruleDive is the validate rule after which the rules are those of the elements of a list or a map.
const ruleDive = "dive"

// validateRequires reports whether the validate tag of a field requires a value of the field itself, not of its
// elements, whose rules come after "dive".
func validateRequires(field *reflect.StructField) bool {
	for rule := range utils.SplitTrimSeq(field.Tag.Get("validate"), ',') {
		switch rule {
		case ruleDive:
			return false
		case schemaKeyRequired:
			return true
		default:
		}
	}
	return false
}

// formModel is the struct a form is decoded into, when schema is a Go value of one. The binder decodes the body itself
// field by field, also a struct with an UnmarshalText, which it reads as a text only in a field.
func (reg *schemaRegistry) formModel(schema any) (reflect.Type, bool) {
	if schema == nil || reg.tagKey() != tagForm {
		return nil, false
	}
	if _, isMap := asMap(schema); isMap {
		return nil, false
	}
	t := derefType(reflect.TypeOf(schema))
	return t, t.Kind() == reflect.Struct && !holdsFileHeaders(t) && !hasCustomSchema(t, reg)
}

// formFieldsOf are the fields the body of the current route binds from a form into struct t, and whether they differ
// from those the binder fills in a struct of its type elsewhere, as they can on a typed route.
func (reg *schemaRegistry) formFieldsOf(t reflect.Type) (*binderFields, bool) {
	plain := reg.binderFieldsOf(t, tagForm)
	if !reg.request || reg.typedBody != t {
		return plain, false
	}
	typed := reg.typedFormFieldsOf(t)
	return typed, !slices.EqualFunc(plain.list(t), typed.list(t), func(a, b reflect.StructField) bool {
		return a.Name == b.Name && a.Type == b.Type && a.Tag == b.Tag
	})
}

// formSchema is the schema of a form body decoded into struct t.
func (reg *schemaRegistry) formSchema(t reflect.Type) map[string]any {
	fields, differ := reg.formFieldsOf(t)
	switch {
	case t.Name() == "":
		return structSchemaOf(t, nil, reg, fields)
	case !differ:
		return reg.ref(t)
	default:
		key := schemaKey{t: t, tag: tagForm, request: true, typed: true}
		return reg.component(&key, func() map[string]any { return structSchemaOf(t, nil, reg, fields) })
	}
}

// formEncoding says how a form serializes the fields of its model that are objects, which it would otherwise do as
// JSON: by the keys below the field's own the binder reads.
func (reg *schemaRegistry) formEncoding(schema any) map[string]any {
	encoding := map[string]any{}
	reg.withTag(tagForm, func() {
		t, ok := reg.formModel(schema)
		if !ok {
			return
		}
		fields, _ := reg.formFieldsOf(t)
		for _, field := range fields.list(t) {
			if reg.bindKindOf(field.Type) == bindObject {
				encoding[tagName(&field, tagForm)] = map[string]any{"style": styleDeepObject, "explode": true}
			}
		}
	})
	return encoding
}
