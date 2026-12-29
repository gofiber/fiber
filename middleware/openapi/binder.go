package openapi

import (
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

// This file describes how Fiber's binders fill a Go type. github.com/gofiber/schema decodes forms, the query, headers,
// cookies and the path, with its own rules for the names of fields, the types it reads and the keys of nested values.

// bindKind is how the binders' decoder fills a field. It follows from the field's type.
type bindKind uint8

const (
	// bindNever is a field the decoder skips. It reads no key and hides no other field of its name.
	bindNever bindKind = iota
	// bindFails is an array, or a list or map of them. It takes its key, and the bind fails whatever is sent for it.
	bindFails
	// bindFile is filled from an uploaded file part.
	bindFile
	// bindValue is read from the values of its own key: one value, or one per item of a list.
	bindValue
	// bindObject is a struct or a map, read from nested keys: filter[min] or filter.min.
	bindObject
	// bindList is a list of structs, read by index: items[0][name]. It is times[0] for structs that are read from a
	// text, such as time.Time.
	bindList
)

// styleDeepObject writes an object the way the binders read one from the query or a form: filter[min]=1&filter[max]=2.
const styleDeepObject = "deepObject"

// readsText reports whether the decoder reads a value of t from one text, through its UnmarshalText.
func readsText(t reflect.Type) bool {
	return t.Kind() != reflect.Interface && implementsMarshaler(t, textUnmarshalerType)
}

// indirectType strips one pointer, which is as far as the decoder follows.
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

// converted reports whether t has a schema of its own that says a converter (binder.SetParserDecoder) reads it from one
// value: a schema with a type other than object.
func (reg *schemaRegistry) converted(t reflect.Type) bool {
	raw, _ := customSchemaValue(t, reg)
	schema, isMap := asMap(raw)
	if !isMap {
		// No schema, or the one of another Go type, which is one value when the binder reads that type from one.
		model := reflect.TypeOf(raw)
		return model != nil && (readsText(model) || isBindScalar(model.Kind()))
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

// readsNestedKeys reports whether a field of type t is documented as an object, read from filter[min]. A type with a
// schema of its own is only when that schema is an object's: any other can stand for a converter.
func (reg *schemaRegistry) readsNestedKeys(t reflect.Type) bool {
	if reg.bindKindOf(t) != bindObject {
		return false
	}
	raw, custom := customSchemaValue(indirectType(t), reg)
	schema, _ := asMap(raw)
	types, isList := listOf(schema[schemaKeyType])
	if !isList {
		types = []any{schema[schemaKeyType]}
	}
	return !custom || slices.Contains(types, any(schemaTypeObject)) || schema[schemaKeyProperties] != nil ||
		slices.ContainsFunc(customSchemaModels(indirectType(t), reg), func(model reflect.Type) bool { return reg.bindKindOf(model) == bindObject })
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
			return bindObject // a map value is read whole, also when it is a list of texts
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

// promotesFields reports whether the decoder promotes the fields of an embedded field into struct t, which holds it.
// The name in the tag of the embedded field makes no difference.
func (reg *schemaRegistry) promotesFields(t reflect.Type, field *reflect.StructField, tagKey string) bool {
	return field.Anonymous && indirectType(field.Type).Kind() == reflect.Struct && !holdsFileHeaders(field.Type) &&
		reg.bindKindOf(field.Type) == bindObject && !leadsBack(t, field, tagKey)
}

// leadsBack reports whether a field embedded in struct t is a pointer to a struct that holds a t itself, by value or
// behind other embedded pointers. The decoder promotes nothing through such a pointer. It reads the pointer as a field
// called like its type, so the walk over promoted fields always ends.
//
// A struct the decoder reads from a text is on the way back only when the decoder has defaults to set in t, and not
// through a field that has a default itself.
func leadsBack(t reflect.Type, field *reflect.StructField, tagKey string) bool {
	if field.Type.Kind() != reflect.Pointer {
		return false
	}
	defaults := setsDefaults(t, tagKey, map[reflect.Type]bool{})
	seen := map[reflect.Type]bool{}
	var holds func(from reflect.Type) bool
	holds = func(from reflect.Type) bool {
		if from == t {
			return true
		}
		if from.Kind() != reflect.Struct || seen[from] {
			return false
		}
		seen[from] = true
		for i := range from.NumField() {
			inner := from.Field(i)
			held := inner.Type
			if inner.Anonymous {
				held = indirectType(held)
			}
			if bindKey(&inner, tagKey) == "" {
				continue
			}
			value, _ := binderOption(&inner, tagKey, keyDefault)
			if readsText(held) && (!defaults || (value != "" && !inner.Anonymous)) {
				continue
			}
			if holds(held) {
				return true
			}
		}
		return false
	}
	return holds(field.Type.Elem())
}

// setsDefaults reports whether the decoder has something to set in a struct t before it reads a request: a default, or
// an embedded pointer it allocates.
func setsDefaults(t reflect.Type, tagKey string, seen map[reflect.Type]bool) bool {
	t = indirectType(t)
	if t.Kind() != reflect.Struct || seen[t] {
		return false
	}
	seen[t] = true
	for i := range t.NumField() {
		field := t.Field(i)
		if field.Anonymous && field.IsExported() && field.Type.Kind() == reflect.Pointer {
			return true
		}
		if bindKey(&field, tagKey) == "" {
			continue
		}
		if value, _ := binderOption(&field, tagKey, keyDefault); value != "" || setsDefaults(field.Type, tagKey, seen) {
			return true
		}
	}
	return false
}

// reachableName reports whether a key can name a field called name. Keys are split at dots, and in the query and in
// forms at brackets too, so a name that holds one is never found.
func reachableName(name, tagKey string) bool {
	if tagKey == fiber.BindSourceQuery || tagKey == tagForm {
		return !strings.ContainsAny(name, ".[]")
	}
	return !strings.Contains(name, ".")
}

// readsEmbedded reports whether the binder of tagKey reads the fields of an embedded struct under its name as well.
func readsEmbedded(tagKey string) bool {
	return tagKey != fiber.BindSourceCookie && tagKey != fiber.BindSourceHeader
}

// bindKey is the key the binder of tagKey finds a field by: the name in its tag, else its Go name. Binders match a key
// in any case, so it is in lower case, except for a cookie's tag name, which matches as written. It is "" for a field
// tagged "-", which the binder does not see.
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

// boundFields maps each key the binder of tagKey finds in struct t to the path of the field that takes it, by the
// decoder's rules:
//   - A field of the struct itself comes first, and of several with one key the first declared.
//   - Otherwise the key goes to the field an embedded struct promotes. When two embedded structs promote it, at any
//     depth, no field takes it, so a struct embedded twice promotes nothing.
//   - An embedded struct is also a field, called like its type when no tag names it. It hides a field of that name that
//     it or another embedded struct promotes, except from the cookie binder.
//   - An embedded pointer that leads back to its struct is only a field. It promotes nothing.
//
// The field that takes a key is not always one the binder fills: it can be unexported, behind an embedded pointer the
// binder cannot allocate, of a type the binder does not read, or hidden by openapi:"-".
func (reg *schemaRegistry) boundFields(t reflect.Type, tagKey string) map[string][]int {
	bound := map[string][]int{}
	promoted := map[string][][]int{} // the fields the embedded structs promote, by key
	for i := range t.NumField() {
		field := t.Field(i)
		key := bindKey(&field, tagKey)
		if key == "" || reg.bindKindOf(field.Type) == bindNever {
			continue
		}
		if reg.promotesFields(t, &field, tagKey) {
			for key, path := range reg.boundFields(indirectType(field.Type), tagKey) {
				promoted[key] = append(promoted[key], append([]int{i}, path...))
			}
			if tagKey == fiber.BindSourceCookie {
				continue
			}
		}
		if _, taken := bound[key]; !taken {
			bound[key] = []int{i}
		}
	}
	for key, paths := range promoted {
		if _, taken := bound[key]; !taken && len(paths) == 1 {
			bound[key] = paths[0]
		}
	}
	return bound
}

// binderFieldsOf returns the fields of struct t to document that the binder of tagKey fills. The fields of an embedded
// struct are among them, unless its tag names it: it is then documented under that name, which the binder reads too.
// When no key can spell the name, or the binder is the one of cookies or headers, which does not read it, its fields
// are. The fields are remembered, so a caller must not change them.
func (reg *schemaRegistry) binderFieldsOf(t reflect.Type, tagKey string) []reflect.StructField {
	return remember(reg.bound, schemaKey{t: t, tag: tagKey}, func() []reflect.StructField { return reg.findBinderFields(t, tagKey) })
}

func (reg *schemaRegistry) findBinderFields(t reflect.Type, tagKey string) []reflect.StructField {
	expands := func(holder reflect.Type, field *reflect.StructField) bool {
		name, _, _ := utils.CutByte(field.Tag.Get(tagKey), ',')
		return reg.promotesFields(holder, field, tagKey) &&
			(name == "" || !reachableName(name, tagKey) || (!readsEmbedded(tagKey) && name != "-"))
	}
	return slices.DeleteFunc(reg.filledFields(t, tagKey, reg.boundFields(t, tagKey)), func(field reflect.StructField) bool {
		holder := t
		for _, index := range field.Index[:len(field.Index)-1] {
			embedded := holder.Field(index)
			if !expands(holder, &embedded) {
				return true
			}
			holder = indirectType(embedded.Type)
		}
		return expands(holder, &field)
	})
}

// viewFieldsOf returns the fields of struct t to document that a typed route binds through view with the binder of
// tagKey. The view declares each field directly, so names resolve among its fields: the first one with a key takes it.
func (reg *schemaRegistry) viewFieldsOf(t reflect.Type, view *sourceView, tagKey string) []reflect.StructField {
	if view == nil {
		return nil
	}
	bound := map[string][]int{}
	for i, path := range view.paths {
		field := view.typ.Field(i)
		key := bindKey(&field, tagKey)
		if _, taken := bound[key]; !taken && key != "" && reg.bindKindOf(field.Type) != bindNever {
			bound[key] = path
		}
	}
	return reg.filledFields(t, tagKey, bound)
}

// filledFields returns the fields of struct t the binder of tagKey fills from a request, in the order t declares them
// and with the path to each as its Index. bound maps each key to the path of the field that takes it. Fields that
// openapi:"-" hides, those behind an unfillable embedded pointer and those tagged only for another location are left out.
func (reg *schemaRegistry) filledFields(t reflect.Type, tagKey string, bound map[string][]int) []reflect.StructField {
	var fields []reflect.StructField
	for _, path := range bound {
		field := t.FieldByIndex(path)
		field.Index = path
		tag := field.Tag.Get(tagKey)
		name, _, _ := utils.CutByte(tag, ',')
		if !field.IsExported() || pathHas(t, path, hiddenField) || pathHas(t, path, unfillableEmbed) || !reachableName(name, tagKey) ||
			(tag == "" && taggedForAnotherLocation(&field, tagKey)) {
			continue
		}
		if name == "" && tagKey == fiber.BindSourceCookie {
			if named, taken := bound[field.Name]; taken && !slices.Equal(named, path) {
				continue // a cookie of this name fills the field tagged with it
			}
		}
		if kind := reg.bindKindOf(field.Type); kind == bindFails || (kind == bindFile && tagKey != tagForm) {
			continue // only a form carries files
		}
		fields = append(fields, field)
	}
	slices.SortFunc(fields, func(a, b reflect.StructField) int { return slices.Compare(a.Index, b.Index) })
	return fields
}

// bindersDecode reports whether the binders' decoder reads the values being described, as it does parameters and forms.
func (reg *schemaRegistry) bindersDecode() bool { return isBinderTag(reg.tagKey()) }

// isBinderTag reports whether tag names the fields of a form or of a parameter location.
func isBinderTag(tag string) bool { return tag == tagForm || bindLocations[tag] != "" }

// withTag calls describe while tag names the fields of what is described.
func (reg *schemaRegistry) withTag(tag string, describe func()) {
	previous := reg.tag
	reg.tag = tag
	defer func() { reg.tag = previous }()
	describe()
}

// binderOption returns the value of an option in the binder tag of a field, such as 3 for "default:3", and whether the
// tag has the option.
func binderOption(field *reflect.StructField, tagKey, option string) (string, bool) {
	_, options, _ := utils.CutByte(field.Tag.Get(tagKey), ',')
	for candidate := range strings.SplitSeq(options, ",") {
		if name, value, _ := strings.Cut(candidate, ":"); name == option {
			return value, true
		}
	}
	return "", false
}

// binderDefault returns the value the binder gives a field the request does not carry, from the default option of its
// tag. A "|" separates the items of a list. It returns false when the binder sets no default, because the type takes
// none or the text is no value of it.
func binderDefault(field *reflect.StructField, tagKey string) (any, bool) {
	text, _ := binderOption(field, tagKey, keyDefault)
	if text == "" {
		return nil, false
	}
	if field.Type.Kind() != reflect.Slice {
		return scalarDefault(text, indirectType(field.Type))
	}
	var list []any
	for item := range strings.SplitSeq(text, "|") {
		value, ok := scalarDefault(item, field.Type.Elem())
		if !ok {
			return nil, false
		}
		list = append(list, value)
	}
	return list, true
}

// applyBinderDefault adds the default the binder gives a field to its schema. It leaves out the default of a type with
// an UnmarshalText: the binder stores it without calling that, so it is no text a client could send.
func applyBinderDefault(field *reflect.StructField, tagKey string, schema map[string]any) {
	if readsText(field.Type) || (field.Type.Kind() == reflect.Slice && readsText(field.Type.Elem())) {
		return
	}
	if value, ok := binderDefault(field, tagKey); ok {
		schema[keyDefault] = value
	}
}

// defaultMeetsRequired reports whether value, the default of a field of type t or nil for none, satisfies a "required"
// rule. The validator refuses a zero value, such as the one default:0 leaves, but not a pointer to one.
func defaultMeetsRequired(t reflect.Type, value any) bool {
	return value != nil && (t.Kind() == reflect.Pointer || !reflect.ValueOf(value).IsZero())
}

// scalarDefault reads text as a value of type t, as the decoder does. It returns false when text is no such value.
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
	case reflect.Float32:
		value, err = utils.ParseFloat32(text)
	case reflect.Float64:
		value, err = utils.ParseFloat64(text)
	default:
		return nil, false
	}
	return value, err == nil
}

// requiredStruct is a struct binderRequires has looked into, and whether the validator looks into it too.
type requiredStruct struct {
	t         reflect.Type
	validated bool
}

// binderRequires reports whether a request that carries nothing for a field is refused. The binder refuses it when the
// tag has the required option. The validator does when its rules require the field and no default meets them. A struct
// held by value is required when one of its fields is; below a nil pointer the binder requires nothing.
func (reg *schemaRegistry) binderRequires(field *reflect.StructField, tagKey string) bool {
	seen := map[requiredStruct]bool{} // the structs that require nothing, or lead back here
	var requires func(field *reflect.StructField, validated bool) bool
	requires = func(field *reflect.StructField, validated bool) bool {
		if _, required := binderOption(field, tagKey, schemaKeyRequired); required {
			return true
		}
		if validated && validateRequires(field) {
			if value, ok := binderDefault(field, tagKey); !ok || !defaultMeetsRequired(field.Type, value) {
				return true
			}
		}
		// A validate tag on a field that holds a struct can keep the validator out of the struct, and of those in it.
		inside := requiredStruct{t: field.Type, validated: validated && field.Tag.Get("validate") == ""}
		if field.Type.Kind() != reflect.Struct || seen[inside] || reg.bindKindOf(field.Type) != bindObject {
			return false
		}
		seen[inside] = true
		return slices.ContainsFunc(reg.binderFieldsOf(field.Type, tagKey), func(inner reflect.StructField) bool {
			return requires(&inner, inside.validated)
		})
	}
	return requires(field, true)
}

// ruleDive is the validate rule that starts the rules for the elements of a list or a map.
const ruleDive = "dive"

// validateRequires reports whether the validate tag of a field requires the field itself. The rules after "dive" are
// for its elements.
func validateRequires(field *reflect.StructField) bool {
	for rule := range validateRules(field.Tag.Get("validate")) {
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

// formModel returns the struct a form is decoded into, when schema is a Go value of one. The binder decodes the body
// field by field even when the struct has an UnmarshalText, which it calls only on fields.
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

// formFieldsOf returns the fields the current route binds from a form into struct t. It also reports whether they
// differ from those the binder fills in t elsewhere, as they can on a typed route.
func (reg *schemaRegistry) formFieldsOf(t reflect.Type) ([]reflect.StructField, bool) {
	plain := reg.binderFieldsOf(t, tagForm)
	if reg.typedBody != t {
		return plain, false
	}
	typed := remember(reg.bound, schemaKey{t: t, tag: tagForm, typed: true}, func() []reflect.StructField {
		return reg.viewFieldsOf(t, newBodyView(t), tagForm)
	})
	return typed, !slices.EqualFunc(plain, typed, func(a, b reflect.StructField) bool {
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

// formEncoding returns the encoding of the form fields that are objects. Without it a client sends them as JSON, while
// the binder reads them from nested keys.
func (reg *schemaRegistry) formEncoding(schema any) map[string]any {
	t, ok := reg.formModel(schema)
	if !ok {
		return nil
	}
	encoding := map[string]any{}
	fields, _ := reg.formFieldsOf(t)
	for _, field := range fields {
		if reg.readsNestedKeys(field.Type) {
			encoding[tagName(&field, tagForm)] = map[string]any{"style": styleDeepObject, "explode": true}
		}
	}
	return encoding
}
