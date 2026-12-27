package openapi

import (
	"encoding"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"iter"
	"maps"
	"math"
	"math/big"
	"mime/multipart"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

const maxPointerDepth = 32

const (
	formatEmail    = "email"
	formatDateTime = "date-time"
	formatUUID     = "uuid"
	formatURI      = "uri"
	formatIPv4     = "ipv4"
	formatIPv6     = "ipv6"
	formatHostname = "hostname"
	formatByte     = "byte"
)

const (
	lowerBound boundSide = iota
	upperBound
)

var (
	timeType            = reflect.TypeFor[time.Time]()
	fileHeaderType      = reflect.TypeFor[multipart.FileHeader]()
	jsonNumberType      = reflect.TypeFor[json.Number]()
	xmlNameType         = reflect.TypeFor[xml.Name]()
	jsonMarshalerType   = reflect.TypeFor[json.Marshaler]()
	jsonUnmarshalerType = reflect.TypeFor[json.Unmarshaler]()
	textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()
	textMarshalerType   = reflect.TypeFor[encoding.TextMarshaler]()
	binaryMarshalerType = reflect.TypeFor[encoding.BinaryMarshaler]()
	cborMarshalerType   = reflect.TypeFor[interface{ MarshalCBOR() ([]byte, error) }]()
	xmlMarshalerType    = reflect.TypeFor[xml.Marshaler]()
	xmlAttrType         = reflect.TypeFor[xml.MarshalerAttr]()
	bigIntType          = reflect.TypeFor[big.Int]()
	// validatorValuerType is the Valuer interface of go-playground/validator, which compares what the method returns.
	validatorValuerType = reflect.TypeFor[interface{ ValidatorValue() any }]()
)

// openapiDirectiveRe finds each directive's start; a value runs to the next one.
var openapiDirectiveRe = regexp.MustCompile(`(?:^|,)\s*(description|example|format|enum|default|pattern|title|multipleOf|x-[A-Za-z0-9_.-]+):|(?:^|,)\s*(readOnly|readonly|writeOnly|writeonly|deprecated|uniqueItems|uniqueitems|nullable)\s*`)

// validatePatterns are the validator's string rules that are a regular expression, with its expressions.
var validatePatterns = map[string]string{
	"alpha":       `^[a-zA-Z]+$`,
	"alphanum":    `^[a-zA-Z0-9]+$`,
	"numeric":     `^[-+]?[0-9]+(?:\.[0-9]+)?$`,
	"number":      `^[0-9]+$`,
	"hexadecimal": `^(0[xX])?[0-9a-fA-F]+$`,
	"hexcolor":    `^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$`,
	"e164":        `^\+?[1-9]\d{7,14}$`,
	"ascii":       `^[\x00-\x7F]*$`,
	"jwt":         `^[A-Za-z0-9-_]+\.[A-Za-z0-9-_]+\.[A-Za-z0-9-_]*$`,
}

var validateFormats = map[string]string{
	formatEmail:        formatEmail,
	formatUUID:         formatUUID,
	"uuid3":            formatUUID,
	"uuid4":            formatUUID,
	"uuid5":            formatUUID,
	"url":              formatURI,
	formatURI:          formatURI,
	formatIPv4:         formatIPv4,
	formatIPv6:         formatIPv6,
	formatHostname:     formatHostname,
	"hostname_rfc1123": formatHostname,
	"fqdn":             formatHostname,
	"base64":           formatByte,
}

var boundKeywords = map[string][2]string{
	schemaTypeString:  {"minLength", "maxLength"},
	schemaTypeArray:   {"minItems", "maxItems"},
	schemaTypeObject:  {"minProperties", "maxProperties"},
	schemaTypeInteger: {schemaKeyMinimum, schemaKeyMaximum},
	schemaTypeNumber:  {schemaKeyMinimum, schemaKeyMaximum},
}

// SchemaOf generates an OpenAPI JSON Schema from a Go value by reflection.
// Embedded structs are flattened as in encoding/json; fields with no JSON form are skipped.
//
// Recognized tags: `json`, `openapi` (description, example, format, enum with "|",
// readOnly, writeOnly, deprecated) and `validate` (required, min, max, len, gte, lte,
// oneof, common formats). Nested structs are inlined here, unlike in the route helpers.
//
// The schema describes the JSON the server writes, except that it does not allow the null written for a nil pointer,
// slice or map. For a request body, pass the model itself to the route helper: SchemaOf also lists the fields a request
// carries elsewhere, such as one tagged `uri:"id"`. Use SchemaOf when you want the schema as a map, for example to
// edit it.
func SchemaOf(v any) map[string]any {
	t := reflect.TypeOf(v)
	if t == nil {
		return nil
	}
	return typeSchema(t, nil, nil)
}

func implementsMarshaler(t, iface reflect.Type) bool {
	return t.Implements(iface) || reflect.PointerTo(t).Implements(iface)
}

func markVisited(visited map[reflect.Type]bool, t reflect.Type) map[reflect.Type]bool {
	if visited == nil {
		visited = make(map[reflect.Type]bool)
	}
	visited[t] = true
	return visited
}

// derefType strips pointers; a self-referential pointer type stays a pointer.
func derefType(t reflect.Type) reflect.Type {
	for range maxPointerDepth {
		if t.Kind() != reflect.Pointer {
			break
		}
		t = t.Elem()
	}
	return t
}

func typeSchema(t reflect.Type, visited map[reflect.Type]bool, reg *schemaRegistry) map[string]any {
	t = derefType(t)
	if t.Kind() == reflect.Pointer {
		return map[string]any{}
	}

	// A type that describes itself: a named struct becomes a component, anything else is inline.
	if hasCustomSchema(t, reg) {
		if reg != nil && t.Kind() == reflect.Struct && t.Name() != "" && !reg.configured(t) {
			return reg.ref(t)
		}
		if visited[t] {
			return map[string]any{}
		}
		visited = markVisited(visited, t)
		defer delete(visited, t)
		return reg.customSchemaNotStrict(t, visited)
	}

	if schema := formatSchema(t, reg.tagKey()); schema != nil {
		if _, isList := schema[schemaKeyItems]; isList {
			schema[schemaKeyItems] = typeSchema(t.Elem(), visited, reg) // the element may have a schema of its own
		}
		return schema
	}

	if t == timeType {
		return map[string]any{schemaKeyType: schemaTypeString, schemaKeyFormat: formatDateTime}
	}

	if t == fileHeaderType {
		return map[string]any{schemaKeyType: schemaTypeString, schemaKeyFormat: "binary"}
	}

	if t == jsonNumberType {
		return map[string]any{schemaKeyType: schemaTypeNumber}
	}

	switch {
	case hasOwnRules(reg.tagKey()): // the kind decides
	case reg.bindersDecode():
		// The binders look only for an UnmarshalText.
		if readsText(t) {
			return map[string]any{schemaKeyType: schemaTypeString}
		}
	case implementsMarshaler(t, jsonMarshalerType):
		return map[string]any{}
	case t.Implements(textMarshalerType):
		// Only a value-receiver text marshaler is certain to yield a string.
		return map[string]any{schemaKeyType: schemaTypeString}
	case reflect.PointerTo(t).Implements(textMarshalerType):
		return map[string]any{}
	default:
	}

	switch t.Kind() {
	case reflect.String:
		return map[string]any{schemaKeyType: schemaTypeString}
	case reflect.Bool:
		return map[string]any{schemaKeyType: schemaTypeBoolean}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Uintptr:
		return map[string]any{schemaKeyType: schemaTypeInteger}
	case reflect.Float32, reflect.Float64:
		return map[string]any{schemaKeyType: schemaTypeNumber}
	case reflect.Slice, reflect.Array:
		// []byte marshals as base64; byte arrays marshal as number arrays. The binders read a number for each byte.
		// encoding/json calls the method of a byte type that marshals itself and writes a list; other encoders do not.
		listed := reg.tagKey() == tagJSON && marshalsItself(t.Elem()) && (reg == nil || !reg.request || !writeOnlyByteList(t))
		if t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 && !listed && !reg.bindersDecode() {
			return map[string]any{schemaKeyType: schemaTypeString, schemaKeyFormat: "byte"}
		}
		if visited[t] {
			return map[string]any{schemaKeyType: schemaTypeArray}
		}
		visited = markVisited(visited, t)
		items := typeSchema(t.Elem(), visited, reg)
		delete(visited, t)
		if items == nil {
			return nil
		}
		return map[string]any{schemaKeyType: schemaTypeArray, schemaKeyItems: items}
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			return map[string]any{schemaKeyType: schemaTypeObject}
		}
		if visited[t] {
			return map[string]any{schemaKeyType: schemaTypeObject}
		}
		visited = markVisited(visited, t)
		additional := typeSchema(t.Elem(), visited, reg)
		delete(visited, t)
		if additional == nil {
			return nil
		}
		return map[string]any{schemaKeyType: schemaTypeObject, schemaKeyAdditional: additional}
	case reflect.Struct:
		if reg != nil && t.Name() != "" {
			return reg.ref(t)
		}
		return reg.strictSchema(t, structSchema(t, visited, reg))
	case reflect.Interface:
		return map[string]any{}
	default:
		return nil
	}
}

// hasOwnRules reports whether tag names the fields of a format whose encoder has other rules for types than JSON's.
func hasOwnRules(tag string) bool { return tag == tagCBOR || tag == tagMsgPack || tag == tagXML }

// formatSchema is the schema of a type that the encoder of such a format writes by a rule of its own. It is nil for one
// it writes by its kind and for the other formats.
func formatSchema(t reflect.Type, tag string) map[string]any {
	switch tag {
	case tagCBOR:
		return cborSchema(t)
	case tagMsgPack:
		return msgpackSchema(t)
	case tagXML:
		return xmlSchema(t)
	default:
		return nil
	}
}

// xmlSchema is the schema of a type that encoding/xml writes by a rule of its own, or nil for one it writes by its kind.
// It calls MarshalXML and MarshalText, and writes bytes as the text they are.
func xmlSchema(t reflect.Type) map[string]any {
	isList := t.Kind() == reflect.Slice || t.Kind() == reflect.Array
	switch {
	case t == timeType:
		return map[string]any{schemaKeyType: schemaTypeString, schemaKeyFormat: formatDateTime}
	case t == xmlNameType:
		return map[string]any{schemaKeyType: schemaTypeObject} // an element without content
	case implementsMarshaler(t, xmlMarshalerType):
		return map[string]any{}
	case t.Implements(textMarshalerType):
		return map[string]any{schemaKeyType: schemaTypeString}
	case reflect.PointerTo(t).Implements(textMarshalerType): // not called for every value, as in JSON
		return map[string]any{}
	case t.Kind() == reflect.String, isList && t.Elem().Kind() == reflect.Uint8:
		return map[string]any{schemaKeyType: schemaTypeString}
	default:
		return nil
	}
}

// xmlRootName returns the name that the XMLName field of a struct gives its element, which is "" for one without a name,
// and whether there is such a field. As in encoding/xml, the struct's own comes first, then that of the first embedded
// struct that has one at any depth.
func xmlRootName(t reflect.Type, seen map[reflect.Type]bool) (string, bool) {
	if seen[t] {
		return "", false
	}
	seen[t] = true
	if field, ok := t.FieldByName(xmlRootField); ok && len(field.Index) == 1 && !field.Anonymous && field.Tag.Get(tagXML) != "-" {
		if hiddenField(&field) {
			return "", true
		}
		name, _, _ := utils.CutByte(field.Tag.Get(tagXML), ',')
		return name, true
	}
	for i := range t.NumField() {
		field := t.Field(i)
		embedded := derefType(field.Type)
		if !field.Anonymous || embedded.Kind() != reflect.Struct || field.Tag.Get(tagXML) == "-" {
			continue
		}
		if name, ok := xmlRootName(embedded, seen); ok {
			if hiddenField(&field) {
				name = ""
			}
			return name, true
		}
	}
	return "", false
}

// msgpackSchema is the schema of a type that github.com/shamaton/msgpack writes by a rule of its own, or nil for one it
// writes by its kind. It calls no method of a type.
func msgpackSchema(t reflect.Type) map[string]any {
	isList := t.Kind() == reflect.Slice || t.Kind() == reflect.Array
	switch {
	case t == timeType:
		return map[string]any{} // the timestamp extension, which no JSON type stands for
	case isList && t.Elem() == reflect.TypeFor[byte]():
		return map[string]any{schemaKeyType: schemaTypeString, schemaKeyFormat: formatByte}
	case isList && t.Elem().Kind() == reflect.Uint8: // only byte itself makes a binary
		return map[string]any{schemaKeyType: schemaTypeArray, schemaKeyItems: map[string]any{schemaKeyType: schemaTypeInteger}}
	case t.Kind() == reflect.String: // a json.Number too
		return map[string]any{schemaKeyType: schemaTypeString}
	default:
		return nil
	}
}

// cborSchema is the schema of a type that github.com/fxamacker/cbor, with its default options, writes by a rule of its
// own, or nil for one it writes by its kind, as encoding/json does. A byte string has the schema of a []byte.
func cborSchema(t reflect.Type) map[string]any {
	switch {
	case t == timeType, t == bigIntType: // a time is written as Unix time
		return map[string]any{schemaKeyType: schemaTypeInteger}
	case reflect.PointerTo(t).Implements(cborMarshalerType):
		return map[string]any{}
	case reflect.PointerTo(t).Implements(binaryMarshalerType),
		(t.Kind() == reflect.Slice || t.Kind() == reflect.Array) && t.Elem().Kind() == reflect.Uint8:
		return map[string]any{schemaKeyType: schemaTypeString, schemaKeyFormat: formatByte}
	case t.Kind() == reflect.String: // a json.Number too
		return map[string]any{schemaKeyType: schemaTypeString}
	default:
		return nil
	}
}

func structSchema(t reflect.Type, visited map[reflect.Type]bool, reg *schemaRegistry) map[string]any {
	var fields []reflect.StructField
	if reg.bindersDecode() {
		fields = reg.binderFieldsOf(t, reg.tagKey())
	}
	return structSchemaOf(t, visited, reg, fields)
}

// structSchemaOf is the schema of struct t. Where a binder decodes it, its properties are the given fields. Elsewhere
// they are the ones an encoder of the format writes, with names resolved as in encoding/json.
func structSchemaOf(t reflect.Type, visited map[reflect.Type]bool, reg *schemaRegistry, fields []reflect.StructField) map[string]any {
	if visited[t] {
		return map[string]any{schemaKeyType: schemaTypeObject}
	}
	visited = markVisited(visited, t)
	defer delete(visited, t)
	tagKey, decoded := reg.tagKey(), reg.bindersDecode()
	asArray := tagKey == tagCBOR && writtenAsArray(t)
	// A type with its own UnmarshalJSON can fill what the decoders cannot.
	hideUnfillable := reg != nil && reg.request && !implementsMarshaler(t, jsonUnmarshalerType)

	properties := make(map[string]any)
	objectExample := make(map[string]any)
	var required []string

	type fieldCandidate struct {
		index []int // the path to the field, which orders the items of a CBOR array
		// example is what the property adds to the object's example, read before a wrapper hides its $ref.
		example    any
		schema     map[string]any
		goType     reflect.Type
		fallback   any // the default of the binder, nil for none
		goName     string
		conditions []conditionalRule
		hasExample bool
		required   bool
		tagged     bool
		quoted     bool // json:",string" writes the number or boolean as a string
		nullable   bool
		// hidden marks a field openapi:"-" hides, or one no request fills: never documented itself, it keeps the
		// deeper fields of its name out of the schema.
		hidden bool
	}
	type embedRef struct {
		t        reflect.Type
		index    []int
		count    int // the paths that reach t at this depth, up to 2: a field reached twice is ambiguous
		optional bool
		hidden   bool // reached through an embedded struct openapi:"-" hides, or one no request fills
	}

	// The object's own title, description and extensions, from a blank field tagged openapi, and its XML name.
	objectMeta := map[string]any{}
	for i := range t.NumField() {
		if field := t.Field(i); field.Name == "_" && !hiddenField(&field) {
			applyOpenAPITag(&field, objectMeta, reg)
		}
	}

	goNames := make(map[string]string)
	ruleFields := make(map[string]conditionalField) // by property
	var conditions []fieldConditions

	// describe returns the candidate for a field, and false when no schema describes the field. optional marks a field
	// of an embedded struct that is written only when it is set.
	describe := func(field *reflect.StructField, tagInfo *jsonTagInfo, optional bool) (fieldCandidate, bool) { //nolint:revive // flag-parameter: optional is a property of the field
		// Only an attribute is written by a MarshalXMLAttr.
		ownAttr := tagInfo.attr && implementsMarshaler(derefType(field.Type), xmlAttrType) && !hasCustomSchema(derefType(field.Type), reg)
		fieldSchema := map[string]any{}
		if !ownAttr {
			fieldSchema = typeSchema(field.Type, visited, reg)
		}
		if fieldSchema == nil {
			return fieldCandidate{}, false
		}
		quoted := false
		if tagInfo.asString {
			switch fieldSchema[schemaKeyType] {
			case schemaTypeInteger, schemaTypeNumber, schemaTypeBoolean:
				fieldSchema[schemaKeyType], quoted = schemaTypeString, true
			default:
			}
		}
		if decoded {
			applyBinderDefault(field, tagKey, fieldSchema)
		}
		var skipped []string
		if ownAttr || hasOwnRules(tagKey) && field.Tag.Get("openapi") != "" && reg.differsFromJSON(field.Type, tagKey) {
			skipped = jsonFormDirectives
		}
		nullable := applyOpenAPITag(field, fieldSchema, reg, skipped...)
		applyValidateTag(field, fieldSchema, tagKey)
		applyXMLTag(fieldSchema, tagInfo, reg)
		fieldExample, hasExample := propertyExample(fieldSchema, reg)
		// A nil pointer is written as null; an uploaded file part is never null, and no parameter carries a null.
		if bindLocations[reg.tagKey()] == "" {
			reg.nullableElements(field.Type, fieldSchema)
			nullable = nullable || (field.Type.Kind() == reflect.Pointer && !holdsFileHeaders(field.Type))
		}
		if nullable || (asArray && optional) { // the array has a null for each field of a nil embedded pointer
			fieldSchema = reg.nullable(fieldSchema)
		}
		candidate := fieldCandidate{
			schema:     reg.withRefSiblings(fieldSchema),
			example:    fieldExample,
			hasExample: hasExample,
			goType:     field.Type,
			goName:     field.Name,
			conditions: conditionalRules(field),
			quoted:     quoted,
			nullable:   nullable,
		}
		if decoded {
			candidate.required = reg.binderRequires(field, tagKey)
			if value, ok := binderDefault(field, tagKey); ok {
				candidate.fallback = value
			}
		} else {
			// An encoder always writes a field that is not omitempty, so it is required.
			candidate.required = validateRequires(field) || (!tagInfo.omit && field.Type.Kind() != reflect.Pointer && !optional)
		}
		return candidate, true
	}
	// document adds a field to the schema under name.
	document := func(name string, field *fieldCandidate) {
		properties[name] = field.schema
		ruleFields[name] = conditionalField{
			schema: field.schema, goType: field.goType, fallback: field.fallback,
			quoted: field.quoted, nullable: field.nullable,
		}
		if _, taken := goNames[field.goName]; !taken {
			goNames[field.goName] = name
		}
		if len(field.conditions) > 0 {
			conditions = append(conditions, fieldConditions{property: name, rules: field.conditions})
		}
		if field.hasExample {
			objectExample[name] = field.example
		}
		if field.required {
			required = append(required, name)
		}
	}

	var items []fieldCandidate // those of a CBOR array
	level := []embedRef{{t: t, count: 1}}
	if decoded {
		level = nil // the binder resolved the names already
		for i := range fields {
			if reg.request && reg.typedBody != nil && !isBodyField(&fields[i]) {
				continue
			}
			if candidate, ok := describe(&fields[i], &jsonTagInfo{}, false); ok {
				document(tagName(&fields[i], tagKey), &candidate)
			}
		}
	} else if tagKey == tagXML {
		if name, _ := xmlRootName(t, map[reflect.Type]bool{}); name != "" {
			objectMeta["xml"] = map[string]any{keyNameField: name}
		}
	}

	// Names resolve like encoding/json: the shallowest depth wins.
	expanded := map[reflect.Type]bool{t: true}
	dropped := make(map[string]bool)
	for len(level) > 0 {
		var nextLevel []embedRef
		queued := make(map[reflect.Type]int) // the index in nextLevel of each type already queued
		candidates := make(map[string][]fieldCandidate)
		var order []string

		for _, ref := range level {
			for i := range ref.t.NumField() {
				field := ref.t.Field(i)
				// A hidden field is left out of the schema, but encoding/json still fills it under its name, so it
				// still shadows the deeper fields of that name: it stays a candidate that is never documented. So do,
				// in a request, the fields no decoder can fill.
				hidden := ref.hidden || hiddenField(&field) || (hideUnfillable && unfillableEmbed(&field))

				if field.Name == "_" {
					continue
				}
				if field.Name == xmlRootField && !field.Anonymous && reg.tagKey() == tagXML {
					continue // names the element
				}

				if reg.outsideBody(&field) {
					if !asArray {
						continue // a parameter or json:"-" hidden field, not a part of the body
					}
					hidden = true // it has a place in the array all the same
				}

				tagInfo, embeddedType := parseJSONTag(&field, reg.tagKey()), derefType(field.Type)
				index := append(slices.Clip(ref.index), i)
				embedded := field.Anonymous && embeddedType.Kind() == reflect.Struct
				if tagInfo.skip {
					continue
				}
				name := tagInfo.name

				isEmbeddedStruct := embedded && name == "" &&
					(embeddedType != timeType || asArray || tagKey == tagMsgPack || tagKey == tagXML)

				// encoding/json still promotes fields of an embedded unexported struct.
				if !field.IsExported() && !isEmbeddedStruct {
					continue
				}

				if isEmbeddedStruct {
					// github.com/shamaton/msgpack skips an unexported embedded struct with all its fields.
					if expanded[embeddedType] || (reg.tagKey() == tagMsgPack && !field.IsExported()) {
						continue
					}
					// An array has the items of an embedded struct whatever its options, as null behind a nil pointer.
					optional := ref.optional || (tagInfo.omit && !asArray) || field.Type.Kind() == reflect.Pointer
					// A type two embeds reach at one depth is expanded once, counted twice, so the next level does
					// not grow with every diamond.
					if k, ok := queued[embeddedType]; ok {
						nextLevel[k].count = min(nextLevel[k].count+ref.count, 2)
						nextLevel[k].optional = nextLevel[k].optional || optional
						continue
					}
					queued[embeddedType] = len(nextLevel)
					nextLevel = append(nextLevel, embedRef{t: embeddedType, index: index, count: ref.count, optional: optional, hidden: hidden})
					continue
				}

				if name == "" {
					name = field.Name
				}
				tagged := tagInfo.name != ""
				if tagKey == tagCBOR {
					view := cborFieldName(&field)
					tagged = view.tagged
					if asArray {
						name = view.name // tells an integer key from a text key
					}
				}

				if hidden {
					// No schema is built for it, so its type adds no component either.
					if _, ok := candidates[name]; !ok {
						order = append(order, name)
					}
					for range ref.count {
						candidates[name] = append(candidates[name], fieldCandidate{index: index, tagged: tagged, hidden: true})
					}
					continue
				}

				candidate, ok := describe(&field, &tagInfo, ref.optional)
				if !ok {
					continue
				}
				candidate.index, candidate.tagged = index, tagged
				if _, ok := candidates[name]; !ok {
					order = append(order, name)
				}
				for range ref.count {
					candidates[name] = append(candidates[name], candidate)
				}
			}
		}

		for _, name := range order {
			if dropped[name] {
				continue
			}
			if _, exists := properties[name]; exists {
				continue
			}
			cands := candidates[name]
			chosen := 0
			if len(cands) > 1 {
				taggedIdx, taggedCount := -1, 0
				for i := range cands {
					if cands[i].tagged {
						taggedIdx = i
						taggedCount++
					}
				}
				if taggedCount != 1 {
					dropped[name] = true
					continue
				}
				chosen = taggedIdx
			}
			if asArray {
				items = append(items, cands[chosen])
				if !cands[chosen].hidden {
					title := map[string]any{memberTitle: strings.TrimSuffix(name, cborKeyAsInt)}
					maps.Copy(title, cands[chosen].schema)
					items[len(items)-1].schema = reg.withRefSiblings(title)
				}
			}
			if cands[chosen].hidden {
				dropped[name] = true // the hidden field takes the name: no deeper field is documented under it
				continue
			}
			document(name, &cands[chosen])
		}

		if asArray { // cbor writes an item for a type below the depth where it reaches it twice, unlike encoding/json
			nextLevel = slices.DeleteFunc(nextLevel, func(ref embedRef) bool { return ref.count > 1 })
		}
		for _, ref := range nextLevel {
			expanded[ref.t] = true
		}
		level = nextLevel
	}

	if asArray {
		slices.SortFunc(items, func(a, b fieldCandidate) int { return slices.Compare(a.index, b.index) })
		schemas := make([]any, len(items))
		for i := range items {
			schemas[i] = map[string]any{} // a hidden field is an item too
			if !items[i].hidden {
				schemas[i] = items[i].schema
			}
		}
		schema := reg.tupleSchema(schemas)
		reg.dropMisfit(objectMeta, schema)
		applyObjectMeta(schema, objectMeta)
		return schema
	}

	schema := map[string]any{
		schemaKeyType:       schemaTypeObject,
		schemaKeyProperties: properties,
	}
	if len(required) > 0 {
		schema[schemaKeyRequired] = required
	}
	if reg != nil && reg.dialect.hasJSONSchemaDialect() {
		if entries := conditionalSchemas(conditions, goNames, ruleFields); len(entries) > 0 {
			schema[schemaKeyAllOf] = entries
		}
	}
	if len(objectExample) > 0 {
		schema["example"] = objectExample
	}
	reg.dropMisfit(objectMeta, schema)
	applyObjectMeta(schema, objectMeta)
	return schema
}

// dropMisfit removes the example the struct gives for itself when schema does not accept it: it is written once, mostly
// for JSON, and another format can have other names and types.
func (reg *schemaRegistry) dropMisfit(meta, schema map[string]any) {
	text, isText := meta[schemaKeyExample].(string)
	var example any
	if reg.tagKey() != tagJSON && isText && json.Unmarshal([]byte(text), &example) == nil && !reg.fits(example, schema, false) {
		delete(meta, schemaKeyExample)
	}
}

// fits reports whether schema has the names and types of value, decoded JSON. A reference to a component that is still
// being built fits anything, as does one of refs, which were followed with the same value before. With isPart, schema is
// one of several that describe value together: the caller checks that one of them has each name of value.
func (reg *schemaRegistry) fits(value any, schema map[string]any, isPart bool, refs ...string) bool { //nolint:revive // isPart is a property of schema, not a mode
	if ref, isRef := schema[schemaKeyRef].(string); isRef && !slices.Contains(refs, ref) {
		refs = append(slices.Clone(refs), ref)
		if !reg.fits(value, reg.schemas[strings.TrimPrefix(ref, componentsSchemasRef)], isPart, refs...) {
			return false
		}
	}
	parts, _ := listOf(schema[schemaKeyAllOf])
	properties, isStruct := schema[schemaKeyProperties].(map[string]any)
	hasParts := isPart || isStruct || len(parts) > 1
	accepts := func(option any) bool { return reg.fits(value, schemaMap(option), hasParts, refs...) }
	for _, keyword := range [...]string{schemaKeyAnyOf, schemaKeyOneOf} {
		if options, has := listOf(schema[keyword]); has && !slices.ContainsFunc(options, accepts) {
			return false
		}
	}
	// OpenAPI 3.0 wraps a reference that has siblings in allOf, and writes the null of a nullable one as enum [null].
	if slices.ContainsFunc(parts, func(part any) bool { return !accepts(part) }) {
		return false
	}
	if values, has := listOf(schema[schemaKeyEnum]); has && len(values) == 1 && values[0] == nil && value != nil {
		return false
	}
	types, _ := listOf(schema[schemaKeyType])
	allows := func(name string) bool {
		typ := schema[schemaKeyType]
		return typ == nil || typ == name || slices.Contains(types, any(name))
	}
	switch value := value.(type) {
	case nil:
		return allows(schemaTypeNull) || schema["nullable"] != nil // the keyword is of 3.0
	case float64:
		return allows(schemaTypeNumber) || (allows(schemaTypeInteger) && value == math.Trunc(value))
	case string:
		if schema[schemaKeyFormat] == formatByte {
			_, err := base64.StdEncoding.DecodeString(value)
			return err == nil && allows(schemaTypeString)
		}
		return allows(schemaTypeString)
	case []any:
		first, _ := listOf(schema["prefixItems"])
		for i, item := range value {
			itemSchema := schema[schemaKeyItems]
			if i < len(first) {
				itemSchema = first[i]
			}
			if !reg.fits(item, schemaMap(itemSchema), false) {
				return false
			}
		}
		return allows(schemaTypeArray)
	case map[string]any:
		var names propertyNames
		if !isPart {
			names.add(reg, schema)
		}
		if !allows(schemaTypeObject) || !names.haveAll(value) {
			return false
		}
		for name, item := range value {
			property, known := properties[name]
			if !known {
				property = schema[schemaKeyAdditional]
				if allowed, isBool := property.(bool); isBool && !allowed {
					return false
				}
			}
			if !reg.fits(item, schemaMap(property), false) {
				return false
			}
		}
		return true
	default: // the only other value is a boolean
		return allows(schemaTypeBoolean)
	}
}

// propertyNames are the names of the properties an object can have by a schema and those it refers to or is composed of.
type propertyNames struct {
	names  map[string]bool // nil when no schema lists its properties
	refs   []string        // the references that were followed
	isOpen bool            // other names are allowed, or a component is still being built
}

func (n *propertyNames) add(reg *schemaRegistry, schema map[string]any) {
	if ref, isRef := schema[schemaKeyRef].(string); isRef && !slices.Contains(n.refs, ref) {
		n.refs = append(n.refs, ref)
		component := reg.schemas[strings.TrimPrefix(ref, componentsSchemasRef)]
		n.isOpen = n.isOpen || len(component) == 0
		n.add(reg, component)
	}
	if properties, isStruct := schema[schemaKeyProperties].(map[string]any); isStruct {
		if n.names == nil {
			n.names = make(map[string]bool, len(properties))
		}
		for name := range properties {
			n.names[name] = true
		}
	}
	if additional, has := schema[schemaKeyAdditional]; has {
		allowed, isBool := additional.(bool)
		n.isOpen = n.isOpen || allowed || !isBool
	}
	for _, keyword := range [...]string{schemaKeyAllOf, schemaKeyAnyOf, schemaKeyOneOf} {
		parts, _ := listOf(schema[keyword])
		for _, part := range parts {
			n.add(reg, schemaMap(part))
		}
	}
}

// haveAll reports whether object has no other names than these.
func (n *propertyNames) haveAll(object map[string]any) bool {
	if n.isOpen || n.names == nil {
		return true
	}
	for name := range object {
		if !n.names[name] {
			return false
		}
	}
	return true
}

// writtenAsArray reports whether github.com/fxamacker/cbor writes struct t as an array of its fields: the blank field of t, or
// of a struct it embeds, has the option toarray or toindefarray.
func writtenAsArray(t reflect.Type) bool {
	field, ok := t.FieldByName("_")
	if !ok {
		return false
	}
	_, options, _ := strings.Cut(field.Tag.Get(tagCBOR), ",")
	return slices.ContainsFunc(strings.Split(options, ","), func(option string) bool {
		return option == "toarray" || option == "toindefarray"
	})
}

// tupleSchema is the schema of an array with exactly the given items.
func (reg *schemaRegistry) tupleSchema(items []any) map[string]any {
	schema := map[string]any{schemaKeyType: schemaTypeArray, "minItems": len(items), "maxItems": len(items)}
	switch {
	case len(items) == 0:
		schema[schemaKeyItems] = map[string]any{}
	case reg.dialect.hasJSONSchemaDialect():
		schema["prefixItems"] = items
	default: // OpenAPI 3.0 cannot tell the items apart by their place
		schema[schemaKeyItems] = anyOfSchemas(items)
	}
	return schema
}

// applyObjectMeta adds what the blank field of a struct (and its XML name) says about the object itself. An
// example given there is JSON and replaces the one assembled from the fields.
func applyObjectMeta(schema, meta map[string]any) {
	for key, value := range meta {
		if key == "example" {
			if text, isText := value.(string); isText {
				var decoded any
				if json.Unmarshal([]byte(text), &decoded) == nil {
					schema[key] = decoded
				}
			}
			continue
		}
		schema[key] = value
	}
}

// applyXMLTag adds the XML object an xml tag implies: an attribute, or a wrapped list with its item name.
func applyXMLTag(fieldSchema map[string]any, info *jsonTagInfo, reg *schemaRegistry) {
	if reg.tagKey() != tagXML {
		return
	}
	switch {
	case info.attr:
		fieldSchema["xml"] = map[string]any{"attribute": true}
	case info.itemName != "" && fieldSchema[schemaKeyType] == schemaTypeArray:
		fieldSchema["xml"] = map[string]any{"wrapped": true}
		if items, isMap := fieldSchema[schemaKeyItems].(map[string]any); isMap {
			items["xml"] = map[string]any{keyNameField: info.itemName}
			fieldSchema[schemaKeyItems] = reg.withRefSiblings(items)
		}
	}
}

// propertyExample returns what a property adds to its object's example, read before wrapping hides its $ref.
func propertyExample(prop map[string]any, reg *schemaRegistry) (any, bool) {
	if value, found := prop["example"]; found {
		return value, true
	}
	ref, isRef := prop[schemaKeyRef].(string)
	if !isRef || reg == nil {
		return nil, false
	}
	value, found := reg.schemas[strings.TrimPrefix(ref, componentsSchemasRef)]["example"]
	return value, found
}

type jsonTagInfo struct {
	name     string
	itemName string // the element name of a list an xml tag wraps ("items>item")
	omit     bool
	skip     bool
	asString bool
	attr     bool // an xml attribute
}

// fieldTag is the tag the decoder of key reads a field by. github.com/fxamacker/cbor takes the json tag of a field
// without a cbor one.
func fieldTag(field *reflect.StructField, key string) string {
	tag := field.Tag.Get(key)
	if tag == "" && key == tagCBOR {
		tag = field.Tag.Get(tagJSON)
	}
	return tag
}

// taggedForBody reports whether a tag puts a field in a body read by key: the tag of key itself, or for CBOR and
// MsgPack also the json tag, as few fields have a tag for those.
func taggedForBody(field *reflect.StructField, key string) bool {
	if field.Tag.Get(key) != "" {
		return true
	}
	jsonTag := field.Tag.Get(tagJSON)
	return (key == tagCBOR || key == tagMsgPack) && jsonTag != "" && jsonTag != "-"
}

func parseJSONTag(field *reflect.StructField, key string) jsonTagInfo {
	tag := fieldTag(field, key)
	if tag == "" {
		return jsonTagInfo{}
	}
	if tag == "-" {
		return jsonTagInfo{skip: true}
	}
	if key == tagXML && embedsStruct(field) {
		return jsonTagInfo{} // encoding/xml flattens an embedded struct whatever its tag says
	}
	name, opts, _ := utils.CutByte(tag, ',')
	// Unusual names are resolved against the running encoding/json.
	if key == tagJSON && name != "" && !isPlainJSONTagName(name) {
		name = effectiveJSONTagName(name)
	}
	info := jsonTagInfo{name: name}
	if key == tagXML {
		// "wrapper>item" names the element of a list and the element wrapped around its items.
		if first, _, found := strings.Cut(name, ">"); found {
			info.name, info.itemName = first, name[strings.LastIndexByte(name, '>')+1:]
		}
	}
	for opts != "" {
		var opt string
		opt, opts, _ = utils.CutByte(opts, ',')
		switch opt {
		case tagOmitEmpty, "omitzero":
			info.omit = true
		case "string":
			info.asString = key == tagJSON
		case "attr":
			info.attr = key == tagXML
		case "any", "comment", "innerxml":
			// Not an element of its own: the content XML collects, or a comment.
			info.skip = key == tagXML
		default:
		}
	}
	return info
}

// isPlainJSONTagName reports whether every encoding/json release takes name as written.
func isPlainJSONTagName(name string) bool {
	if name == "" {
		return false
	}
	for _, c := range name {
		switch {
		case strings.ContainsRune("!#$%&()*+-./:;<=>?@[]^_{|}~ ", c):
		case !unicode.IsLetter(c) && !unicode.IsDigit(c):
			return false
		}
	}
	return true
}

// effectiveJSONTagName returns the property name encoding/json gives a field tagged name, or "" if ignored.
// Rules for unusual names changed in Go 1.27, so it asks the toolchain.
func effectiveJSONTagName(name string) string {
	probe := reflect.StructOf([]reflect.StructField{{
		Name: "Probe",
		Type: reflect.TypeFor[string](),
		Tag:  reflect.StructTag("json:" + strconv.Quote(name)),
	}})

	encoded, err := json.Marshal(reflect.New(probe).Elem().Interface())
	if err != nil {
		return ""
	}

	var decoded map[string]string
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return ""
	}
	for key := range decoded {
		if key == "Probe" {
			return ""
		}
		return key
	}
	return ""
}

// hiddenField reports whether a field is tagged `openapi:"-"`: documentation walks leave it out, while binding and
// validation treat it as any other field.
func hiddenField(field *reflect.StructField) bool {
	return field.Tag.Get("openapi") == "-"
}

// jsonFormDirectives are the directives of the openapi tag that give the JSON form of the value.
var jsonFormDirectives = []string{schemaKeyFormat, schemaKeyExample, schemaKeyEnum, keyDefault, schemaKeyPattern}

// applyOpenAPITag applies the openapi tag of field to its schema, without the skipped directives, and reports whether it
// asked for null.
func applyOpenAPITag(field *reflect.StructField, schema map[string]any, reg *schemaRegistry, skipped ...string) bool {
	tag := field.Tag.Get("openapi")
	if tag == "" {
		return false
	}
	nullable := false
	valueSchema := referencedSchema(schema, reg)

	// A flag counts only when a comma or the end follows it.
	locs := openapiDirectiveRe.FindAllStringSubmatchIndex(tag, -1)
	locs = slices.DeleteFunc(locs, func(loc []int) bool {
		return loc[2] < 0 && loc[1] < len(tag) && tag[loc[1]] != ','
	})
	for i, loc := range locs {
		if loc[2] < 0 {
			switch utilsstrings.ToLower(tag[loc[4]:loc[5]]) {
			case "readonly":
				schema["readOnly"] = true
			case "writeonly":
				schema["writeOnly"] = true
			case "deprecated":
				schema["deprecated"] = true
			case "uniqueitems":
				schema["uniqueItems"] = true
			case "nullable":
				nullable = true
			default:
			}
			continue
		}
		key := tag[loc[2]:loc[3]]
		if slices.Contains(skipped, key) {
			continue
		}
		valStart := loc[1]
		valEnd := len(tag)
		if i+1 < len(locs) {
			valEnd = locs[i+1][0]
		}
		val := utils.TrimSpace(tag[valStart:valEnd])

		switch key {
		case "description":
			schema["description"] = val
		case schemaKeyExample:
			schema["example"] = inferExampleValue(val, valueSchema)
		case "format":
			schema["format"] = val
		case schemaKeyEnum:
			// The values are those of the elements of a list or map, which never equals one of them itself.
			target := validateTarget{schema: schema}
			for element := target.dive(); element.schema != nil; element = target.dive() {
				target = element
			}
			var enumSlice []any
			for v := range utils.SplitTrimSeq(val, '|') {
				enumSlice = append(enumSlice, inferExampleValue(v, target.schema))
			}
			target.schema[schemaKeyEnum] = enumSlice
		case keyDefault:
			schema[keyDefault] = inferExampleValue(val, valueSchema)
		case schemaKeyPattern:
			schema[schemaKeyPattern] = val
		case "title":
			schema["title"] = val
		case "multipleOf":
			if f, err := parseFloat(val); err == nil && f > 0 {
				schema["multipleOf"] = f
			}
		default:
			// An "x-" extension: a value that is JSON (5, true, {"a":1}) is kept as such, anything else as text.
			var decoded any
			if err := json.Unmarshal([]byte(val), &decoded); err == nil {
				schema[key] = decoded
			} else {
				schema[key] = val
			}
		}
	}
	return nullable
}

// referencedSchema returns the component a $ref in schema names, and a schema without one or with a type of its own
// as it is.
func referencedSchema(schema map[string]any, reg *schemaRegistry) map[string]any {
	ref, isRef := schema[schemaKeyRef].(string)
	if _, typed := schema[schemaKeyType].(string); typed || !isRef || reg == nil {
		return schema
	}
	name := strings.TrimPrefix(ref, componentsSchemasRef)
	if configured := stringKeyedEntries(reg.configSchemas[name]); configured != nil {
		return configured
	}
	component, found := reg.schemas[name]
	if !found || component != nil {
		return component
	}
	// The component is still being described.
	if custom, ok := customSchemaValue(reg.taken[name], reg); ok {
		return schemaMap(custom)
	}
	return map[string]any{schemaKeyType: schemaTypeObject}
}

// inferExampleValue converts the text of a tag to the type of schema; text that is not of that type stays text.
func inferExampleValue(val string, schema map[string]any) any {
	schemaType, ok := schema[schemaKeyType].(string)
	if !ok {
		return val
	}
	switch schemaType {
	case schemaTypeInteger:
		if n, err := utils.ParseInt(val); err == nil {
			return n
		}
	case schemaTypeNumber:
		if f, err := parseFloat(val); err == nil {
			return f
		}
	case schemaTypeBoolean:
		if b, err := strconv.ParseBool(val); err == nil {
			return b
		}
	case schemaTypeArray:
		if list, isList := decodeExample(val).([]any); isList {
			return list
		}
	case schemaTypeObject:
		if object, isObject := decodeExample(val).(map[string]any); isObject {
			return object
		}
	default:
	}
	return val
}

// decodeExample decodes val with the digits of its numbers as written, or returns nil when it is not JSON.
func decodeExample(val string) any {
	if !json.Valid([]byte(val)) {
		return nil
	}
	decoder := json.NewDecoder(strings.NewReader(val))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return nil
	}
	return decoded
}

// validateRules yields the name and the parameter of each rule in a validate tag, read as the validator reads them:
// 0x2C and 0x7C in a parameter stand for a comma and a pipe, which would end it. A rule with alternatives, such as
// "eq=a|eq=b", is left out: it holds when any of them does, so none of them constrains the value.
func validateRules(tag string) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		for rule := range utils.SplitTrimSeq(tag, ',') {
			if strings.IndexByte(rule, '|') >= 0 {
				continue
			}
			name, param, _ := utils.CutByte(rule, '=')
			if !yield(name, strings.ReplaceAll(strings.ReplaceAll(param, "0x2C", ","), "0x7C", "|")) {
				return
			}
		}
	}
}

// applyValidateTag translates validate rules into schema constraints, except "required" (validateRequires).
// It follows the validator: rules after "dive" go to the elements, "keys"…"endkeys" is skipped, and
// after "omitempty" the rules an empty value would break are skipped.
func applyValidateTag(field *reflect.StructField, schema map[string]any, tagKey string) {
	tag := field.Tag.Get("validate")
	if tag == "" {
		return
	}

	rules := newValidateTarget(schema, field.Type, parseJSONTag(field, tagKey).asString)
	inKeys := false
	for key, value := range validateRules(tag) {
		switch key {
		case "keys":
			inKeys = true
			continue
		case "endkeys":
			inKeys = false
			continue
		}
		if inKeys {
			continue
		}
		if key == ruleDive {
			rules = rules.dive()
			continue
		}
		if rules.schema != nil && (tagKey != tagCBOR || !rules.marshalsBinary()) {
			rules.apply(key, value)
		}
	}
}

// validateTarget is the schema a run of validate rules constrains.
type validateTarget struct {
	schema map[string]any
	// typ is the Go type of the value the schema describes.
	typ reflect.Type
	// bytes: byte slice value; base64: one written as base64; ownForm: see hasOwnForm; quoted: see isQuoted;
	// pointer: pointer value.
	bytes, base64, ownForm, quoted, pointer bool
	omitted                                 bool
}

// newValidateTarget is the target for a value of type typ described by schema.
func newValidateTarget(schema map[string]any, typ reflect.Type, asString bool) validateTarget {
	// The binders read a byte slice as a list of numbers, whose items the validator counts.
	bytes := isByteSlice(typ) && schema[schemaKeyType] != schemaTypeArray
	// JSON writes a byte array as a list, and the other formats as a byte string or a text.
	bytes = bytes || (isByteArray(typ) && schema[schemaKeyType] == schemaTypeString && !marshalsItself(derefType(typ)))
	quoted := asString && isQuoted(derefType(typ))
	target := validateTarget{
		schema:  schema,
		typ:     typ,
		bytes:   bytes,
		base64:  bytes && !marshalsItself(derefType(typ)),
		ownForm: !bytes && hasOwnForm(schema, derefType(typ)) && (quoted || !handsValue(typ)),
		quoted:  quoted,
		pointer: typ.Kind() == reflect.Pointer,
	}
	// XML has the bytes as they are, in a schema without a format.
	target.base64 = target.base64 && schema[schemaKeyFormat] != nil
	return target
}

// hasOwnForm reports whether a number, a boolean, a list or a map is written in another form than its Go kind has: as
// a text, by json:",string" or a MarshalText, or in one the schema does not tell, by a MarshalJSON. The validator
// compares the Go value, or its length, which says nothing about that form.
func hasOwnForm(schema map[string]any, t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Bool, reflect.Float32, reflect.Float64,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Slice, reflect.Array, reflect.Map:
		typ, typed := schema[schemaKeyType]
		return !typed || typ == schemaTypeString
	default:
		return false
	}
}

// isQuoted reports whether json:",string" writes a t as its number or boolean in quotes, whatever text the validator is
// handed for it. A type that marshals itself keeps its own form, and the option does nothing for a list or a map.
func isQuoted(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Slice, reflect.Array, reflect.Map:
		return false
	default:
		return !marshalsItself(t)
	}
}

// handsValue reports whether the validator asks a typ for the value to compare, which is taken to be the form it is
// written in. As in the validator, every pointer level counts, and a method of the pointer only behind a pointer.
func handsValue(typ reflect.Type) bool {
	for range maxPointerDepth {
		if typ.Implements(validatorValuerType) {
			return true
		}
		if typ.Kind() != reflect.Pointer {
			break
		}
		typ = typ.Elem()
	}
	return false
}

// dive is the target for the elements of a list or the values of a map, which the rules after
// "dive" constrain as they would a field of the element type.
func (t validateTarget) dive() validateTarget {
	var element map[string]any
	for _, keyword := range [...]string{"items", schemaKeyAdditional} {
		child, ok := t.schema[keyword].(map[string]any)
		if !ok {
			continue
		}
		// A $ref takes no sibling keys under 3.0.
		if _, isRef := child[schemaKeyRef]; !isRef {
			element = child
		}
		break
	}
	if t.typ != nil {
		switch typ := derefType(t.typ); typ.Kind() {
		case reflect.Slice, reflect.Array, reflect.Map:
			return newValidateTarget(element, typ.Elem(), false)
		default:
		}
	}
	return validateTarget{schema: element}
}

// marshalsBinary reports whether the target is the bytes a MarshalBinary returns. The rules check the Go value, which
// says nothing about them.
func (t *validateTarget) marshalsBinary() bool {
	return t.typ != nil && t.schema[schemaKeyFormat] == formatByte && implementsMarshaler(derefType(t.typ), binaryMarshalerType)
}

func (t *validateTarget) apply(key, value string) {
	if key == tagOmitEmpty {
		t.omitted = !t.pointer
		return
	}
	// An empty value is allowed after omitempty.
	if t.omitted {
		switch key {
		case ruleMin, ruleGTE, "gt", ruleLen, ruleOneOf, "eq", "port", "startswith", "endswith", ruleContains:
			return
		}
		if _, isPattern := validatePatterns[key]; isPattern && key != "ascii" {
			return
		}
	}
	switch key {
	case ruleMin, ruleGTE:
		t.bound(value, lowerBound)
	case "max", "lte":
		t.bound(value, upperBound)
	case "gt":
		t.exclusiveBound(value, lowerBound)
	case "lt":
		t.exclusiveBound(value, upperBound)
	case ruleLen:
		t.bound(value, lowerBound)
		t.bound(value, upperBound)
	case ruleOneOf:
		values := splitRuleParams(value)
		if !t.comparedWith(t.holdsOneOf, values...) {
			return
		}
		enum := make([]any, len(values))
		for i, v := range values {
			enum[i] = inferExampleValue(v, t.schema)
			// The validator compares an integer as text, and none is written 01, +1 or -0. Left as text, they match no
			// integer here either.
			if n, ok := enum[i].(int64); ok && strconv.FormatInt(n, 10) != v {
				enum[i] = v
			}
		}
		if len(enum) > 0 {
			t.schema[schemaKeyEnum] = enum
		}
	case "datetime":
		if value == time.RFC3339 {
			setFormat(t.schema, formatDateTime)
		}
	case "eq":
		t.equal(value)
	case "ne":
		if enum := t.single(value); enum != nil {
			t.schema["not"] = map[string]any{schemaKeyEnum: enum}
		}
	case "unique":
		// A parameter names the field of the elements that must differ, which a schema cannot say.
		if value == "" && t.schema[schemaKeyType] == schemaTypeArray {
			t.schema["uniqueItems"] = true
		}
	case "port":
		if t.schema[schemaKeyType] == schemaTypeInteger {
			t.schema[schemaKeyMinimum], t.schema[schemaKeyMaximum] = 1, 65535
		}
	case "startswith":
		t.pattern("^" + regexp.QuoteMeta(value))
	case "endswith":
		t.pattern(regexp.QuoteMeta(value) + "$")
	case ruleContains:
		t.pattern(regexp.QuoteMeta(value))
	default:
		if format, ok := validateFormats[key]; ok {
			setFormat(t.schema, format)
		} else if expression, ok := validatePatterns[key]; ok {
			t.pattern(expression)
		}
	}
}

// comparedAsJSON reports whether the validator compares the value the schema describes: it compares a byte slice by
// its length, whatever text it is written as, and a value with a form of its own as its Go kind.
func (t *validateTarget) comparedAsJSON() bool {
	return !t.bytes && !t.ownForm
}

// comparedWith reports whether the values of a oneof, eq or ne rule are compared with the value the schema describes.
// One that holds refuses, such as "debug" for a number, can only be meant for the text that a function given to the
// validator's RegisterCustomTypeFunc makes of the Go value: without one the validator panics on it or never matches.
func (t *validateTarget) comparedWith(holds func(string) bool, values ...string) bool {
	if t.comparedAsJSON() {
		return true
	}
	return t.ownForm && !t.quoted && slices.ContainsFunc(values, func(value string) bool { return !holds(value) })
}

// holdsOperand reports whether the validator can read value for eq and ne on a number, a boolean, a list or a map.
func (t *validateTarget) holdsOperand(value string) bool {
	var err error
	switch typ := derefType(t.typ); typ.Kind() {
	case reflect.Bool:
		_, err = strconv.ParseBool(value)
	case reflect.Array:
		_, err = strconv.ParseInt(value, 0, 64)
	default:
		_, ok := ruleOperand(value, typ)
		return ok
	}
	return err == nil
}

// holdsOneOf is holdsOperand for oneof, which compares an integer with its plain decimal text and panics on the other
// kinds. A schema without a type may stand for a number, which no text describes, so it is read as for eq.
func (t *validateTarget) holdsOneOf(value string) bool {
	if t.schema[schemaKeyType] != schemaTypeString {
		return t.holdsOperand(value)
	}
	switch derefType(t.typ).Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := strconv.ParseInt(value, 10, 64)
		return err == nil && strconv.FormatInt(n, 10) == value
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := strconv.ParseUint(value, 10, 64)
		return err == nil && strconv.FormatUint(n, 10) == value
	default:
		return false
	}
}

// pattern adds a regular expression to a string, unless it has one: a schema holds a single pattern.
func (t *validateTarget) pattern(expression string) {
	if t.schema[schemaKeyType] != schemaTypeString || !t.comparedAsJSON() {
		return
	}
	if _, has := t.schema[schemaKeyPattern]; !has {
		t.schema[schemaKeyPattern] = expression
	}
}

// single is the one-value enum a scalar must equal, or nil for a schema that is not a scalar
// or whose JSON form is not the value compared ([]byte lengths and values with a form of their own).
func (t *validateTarget) single(value string) []any {
	if !t.comparedWith(t.holdsOperand, value) {
		return nil
	}
	switch t.schema[schemaKeyType] {
	case schemaTypeString, schemaTypeInteger, schemaTypeNumber, schemaTypeBoolean:
		return []any{inferExampleValue(value, t.schema)}
	default:
		return nil
	}
}

// equal is the validator's eq: a scalar equals the value, and a list or map has that length.
func (t *validateTarget) equal(value string) {
	switch t.schema[schemaKeyType] {
	case schemaTypeArray, schemaTypeObject:
		t.bound(value, lowerBound)
		t.bound(value, upperBound)
	default:
		if enum := t.single(value); enum != nil {
			t.schema[schemaKeyEnum] = enum
		}
	}
}

func (t *validateTarget) bound(value string, side boundSide) {
	switch {
	case t.ownForm:
	case t.base64:
		if n, ok := byteCount(value, 0); ok {
			setBound(t.schema, strconv.FormatInt(encodedLength(n), 10), side)
		}
	case t.bytes:
		// The validator counts the bytes of a slice that marshals itself, its text can be any length.
	default:
		setBound(t.schema, value, side)
	}
}

func (t *validateTarget) exclusiveBound(value string, side boundSide) {
	switch {
	case t.ownForm:
	case t.base64:
		step := int64(-1)
		if side == lowerBound {
			step = 1
		}
		if n, ok := byteCount(value, step); ok {
			setBound(t.schema, strconv.FormatInt(encodedLength(n), 10), side)
		}
	case t.bytes:
	default:
		setExclusiveBound(t.schema, value, side)
	}
}

func byteCount(value string, step int64) (int64, bool) {
	n, err := utils.ParseInt(value)
	n += step
	return n, err == nil && n >= 0
}

func encodedLength(n int64) int64 {
	return 4 * ((n + 2) / 3)
}

// splitRuleParams splits on whitespace except inside single quotes, as the validator does with '[^']*'|\S+, whose
// whitespace has no vertical tab.
func splitRuleParams(value string) []string {
	var params []string
	isSpace := func(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' }
	for i := 0; i < len(value); {
		if isSpace(value[i]) {
			i++
			continue
		}
		if value[i] == '\'' {
			if end := strings.IndexByte(value[i+1:], '\''); end >= 0 {
				params = append(params, value[i+1:i+1+end])
				i += end + 2
				continue
			}
		}
		end := i
		for end < len(value) && !isSpace(value[end]) {
			end++
		}
		params = append(params, strings.ReplaceAll(value[i:end], "'", ""))
		i = end
	}
	return params
}

func holdsFileHeaders(t reflect.Type) bool {
	t = derefType(t)
	if t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
		t = derefType(t.Elem())
	}
	return t == fileHeaderType
}

func isByteArray(t reflect.Type) bool {
	t = derefType(t)
	return t.Kind() == reflect.Array && t.Elem().Kind() == reflect.Uint8
}

func isByteSlice(t reflect.Type) bool {
	t = derefType(t)
	return t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8
}

func parseFloat(value string) (float64, error) {
	f, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, err //nolint:wrapcheck // the caller only tests for failure
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, strconv.ErrRange
	}
	return f, nil
}

func setFormat(schema map[string]any, format string) {
	if _, ok := schema[schemaKeyFormat]; !ok {
		schema[schemaKeyFormat] = format
	}
}

type boundSide uint8

// setExclusiveBound writes gt/lt as the inclusive bound; floats have no equivalent and stay unbounded.
func setExclusiveBound(schema map[string]any, value string, side boundSide) {
	if schema[schemaKeyType] == schemaTypeNumber {
		return
	}
	n, err := utils.ParseInt(value)
	if err != nil {
		return
	}
	if side == lowerBound {
		n++
	} else {
		n--
	}
	setBound(schema, strconv.FormatInt(n, 10), side)
}

func setBound(schema map[string]any, value string, side boundSide) {
	schemaType, ok := schema[schemaKeyType].(string)
	if !ok {
		return
	}
	keywords, ok := boundKeywords[schemaType]
	if !ok {
		return
	}
	key := keywords[side]
	var bound any
	switch schemaType {
	case schemaTypeInteger:
		n, err := utils.ParseInt(value)
		if err != nil {
			return
		}
		bound = n
	case schemaTypeNumber:
		f, err := parseFloat(value)
		if err != nil {
			return
		}
		bound = f
	default:
	}
	if bound == nil {
		n, err := utils.ParseInt(value)
		if err != nil || n < 0 {
			return
		}
		bound = n
	}
	schema[key] = bound
}

// conditionalRule is a validate rule that makes a field required depending on other fields of the struct.
type conditionalRule struct {
	name string   // the rule: required_with, required_if, ...
	args []string // the Go field names, or the field name and value pairs
}

// fieldConditions is the conditional rules of the property a field became.
type fieldConditions struct {
	property string
	rules    []conditionalRule
}

// conditionalField is a property as the conditional rules see it. Its Go type decides what the validator counts as a
// value and how it compares the field with one.
type conditionalField struct {
	schema   map[string]any
	goType   reflect.Type
	fallback any  // what the binder gives the field when the property is missing, nil for its zero value
	quoted   bool // json:",string" writes the number or boolean as a string
	nullable bool // the property can be null
}

// null is the schema of a null for the property. A json:",string" one holds JSON in a text, which can be null as well.
func (field conditionalField) null() map[string]any {
	if field.quoted {
		return map[string]any{schemaKeyEnum: []any{"null", nil}}
	}
	return map[string]any{schemaKeyType: schemaTypeNull}
}

// conditionalRules reads the required_with, required_with_all, required_without, required_without_all, required_if
// and required_unless rules of a field's validate tag; the rules after "dive" belong to its elements.
func conditionalRules(field *reflect.StructField) []conditionalRule {
	tag := field.Tag.Get("validate")
	if tag == "" {
		return nil
	}
	var rules []conditionalRule
	for key, value := range validateRules(tag) {
		// The validator stops at omitempty for an empty value, the only one these rules refuse.
		if key == ruleDive || key == "keys" || key == tagOmitEmpty {
			break
		}
		switch key {
		case "required_with", "required_with_all", "required_without", "required_without_all", "required_if", "required_unless":
			rules = append(rules, conditionalRule{name: key, args: splitRuleParams(value)})
		default:
		}
	}
	return rules
}

// conditionalSchemas turns the conditional rules into allOf entries (JSON Schema 2020-12, so 3.1+): a rule whose
// fields are not properties of the object is left out.
func conditionalSchemas(conditions []fieldConditions, goNames map[string]string, fields map[string]conditionalField) []any {
	var out []any
	for i := range conditions {
		for _, rule := range conditions[i].rules {
			if entry := conditionalSchema(conditions[i].property, rule, goNames, fields); entry != nil {
				out = append(out, entry)
			}
		}
	}
	return out
}

// maybeZero matches the texts of a json:",string" float that can be 0 without looking like it: a hexadecimal number,
// one with underscores, and one that can be too small for its type, such as 1e-500.
const maybeZero = `[xX_]|[eE]-|0{40}`

func conditionalSchema(property string, rule conditionalRule, goNames map[string]string, fields map[string]conditionalField) map[string]any {
	// The validator's rules test what a field holds, not whether its property was sent: "" or 0 is as absent as a
	// missing property, and a default of the binder as present as a value that was sent.
	present := func(name string) map[string]any { return filled(name, fields[name]) }
	absent := func(name string) map[string]any { return map[string]any{schemaKeyNot: present(name)} }
	then := present(property)
	allOf := func(list []any) map[string]any {
		if len(list) == 1 {
			return list[0].(map[string]any) //nolint:errcheck,forcetypeassert // built just above
		}
		return map[string]any{schemaKeyAllOf: list}
	}
	var limits []any // keep the rule off a request with a text that maybeZero matches
	when := func(condition map[string]any) map[string]any {
		return map[string]any{"if": allOf(append(limits, condition)), schemaKeyThen: then}
	}

	names := make([]string, 0, len(rule.args))
	pairs := strings.HasSuffix(rule.name, "_if") || strings.HasSuffix(rule.name, "_unless")
	equal := make([]any, 0, len(rule.args)/2)
	for i := 0; i < len(rule.args); i++ {
		name, ok := goNames[rule.args[i]]
		if !ok {
			return nil
		}
		names = append(names, name)
		field := fields[name]
		t := field.goType
		if pairs {
			if i+1 >= len(rule.args) {
				return nil
			}
			i++
			condition := equalTo(name, field, rule.args[i])
			if condition == nil {
				return nil
			}
			equal = append(equal, condition)
			t = derefType(t) // the other rules only check a pointer for nil
		}
		if field.quoted && (t.Kind() == reflect.Float32 || t.Kind() == reflect.Float64) {
			unsure := map[string]any{schemaKeyType: schemaTypeString, schemaKeyPattern: maybeZero}
			sure := map[string]any{name: map[string]any{schemaKeyNot: unsure}}
			limits = append(limits, map[string]any{schemaKeyProperties: sure})
		}
	}
	if len(names) == 0 {
		return nil
	}
	each := func(build func(i int) any) []any {
		list := make([]any, len(names))
		for i := range names {
			list[i] = build(i)
		}
		return list
	}

	switch rule.name {
	case "required_with":
		return when(anyOfSchemas(each(func(i int) any { return present(names[i]) })))
	case "required_with_all":
		return when(allOf(each(func(i int) any { return present(names[i]) })))
	case "required_without":
		return when(anyOfSchemas(each(func(i int) any { return absent(names[i]) })))
	case "required_without_all":
		return when(map[string]any{schemaKeyAllOf: each(func(i int) any { return absent(names[i]) })})
	case "required_if":
		return when(map[string]any{schemaKeyAllOf: equal})
	case "required_unless":
		return when(map[string]any{schemaKeyNot: anyOfSchemas(equal)})
	default:
		return nil
	}
}

// anyOfSchemas accepts what one of the schemas in list does.
func anyOfSchemas(list []any) map[string]any {
	if len(list) == 1 {
		return list[0].(map[string]any) //nolint:errcheck,forcetypeassert // the callers build it
	}
	return map[string]any{schemaKeyAnyOf: list}
}

// filled is the condition that property name holds what the validator counts as a value for its field: a non-zero
// number, a non-empty string or true, an array with such an item, and for a pointer, interface, slice or map anything
// but null, since the validator only checks those for nil (an empty JSON array or object decodes to a non-nil one). A
// struct or an unknown type is only required to be present. A property with a default that is a value can be missing.
func filled(name string, field conditionalField) map[string]any {
	condition := map[string]any{}
	if value := nonEmptyValue(field); value != nil {
		condition[schemaKeyProperties] = map[string]any{name: value}
	}
	if !defaultMeetsRequired(field.goType, field.fallback) {
		condition[schemaKeyRequired] = []any{name}
	}
	return condition
}

func nonEmptyValue(field conditionalField) map[string]any {
	if field.goType == nil {
		return nil
	}
	value := map[string]any{}
	var empty []any // the schemas of what is no value
	canBeNull := field.nullable || field.quoted
	switch field.goType.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Map:
		canBeNull = true
	case reflect.String:
		value["minLength"] = 1
	case reflect.Bool:
		return equalValues(field, true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		zero := map[string]any{schemaKeyConst: 0}
		if field.quoted {
			zero = numberInText(0)
		}
		empty = append(empty, zero)
	case reflect.Array:
		if items, ok := field.schema[schemaKeyItems].(map[string]any); ok {
			item := nonEmptyValue(conditionalField{schema: items, goType: field.goType.Elem()})
			if item == nil {
				item = map[string]any{}
			}
			return map[string]any{schemaKeyType: schemaTypeArray, ruleContains: item}
		}
	default:
	}
	if canBeNull {
		empty = append(empty, field.null())
	}
	if len(empty) > 0 {
		value[schemaKeyNot] = anyOfSchemas(empty)
	}
	if len(value) == 0 {
		return nil
	}
	return value
}

// equalTo is the condition that property name equals text, a value of a required_if or required_unless rule, or nil
// when no schema can say so.
func equalTo(name string, field conditionalField, text string) map[string]any {
	t, isPointer := derefType(field.goType), field.goType.Kind() == reflect.Pointer
	if n, err := strconv.ParseInt(text, 0, 64); err == nil && t.Kind() == reflect.Array {
		// The validator compares the length of the type, whatever is sent or left out.
		switch {
		case n != int64(t.Len()):
			return map[string]any{schemaKeyNot: map[string]any{}}
		case isPointer:
			return filled(name, field)
		default:
			return map[string]any{}
		}
	}

	var values []any // the schemas of the values that equal text
	isNil := text == "nil" && (isPointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Map)
	missing := isNil && field.fallback == nil // whether a missing property equals it too
	// A pointer to a text or a boolean can also point to a value that equals nil: that text, or false.
	if operand, ok := ruleOperand(text, t); ok && (!isNil || t.Kind() == reflect.String || t.Kind() == reflect.Bool) {
		value := equalValues(field, operand)
		if value == nil {
			return nil
		}
		values, missing = append(values, value), missing || missingEquals(field, operand)
	}
	// Without a default, null leaves the field as a missing property does.
	if isNil || (missing && field.fallback == nil && (field.nullable || field.quoted)) {
		values = append(values, field.null())
	}
	if len(values) == 0 {
		return nil
	}
	condition := map[string]any{schemaKeyProperties: map[string]any{name: anyOfSchemas(values)}}
	if !missing {
		condition[schemaKeyRequired] = []any{name}
	}
	return condition
}

// itemCount is what a rule compares a list or a map with.
type itemCount int64

// ruleOperand reads text, a value of a required_if or required_unless rule, as the validator does for a field of type t:
// a number in any notation of Go, "true" as the only true, the item count of a list or a map, and the text itself for
// other types. It returns false when text is no number, which makes the validator panic.
func ruleOperand(text string, t reflect.Type) (any, bool) {
	var operand any
	var err error
	switch t.Kind() {
	case reflect.Bool:
		operand = text == "true"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		operand, err = strconv.ParseInt(text, 0, 64)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		operand, err = strconv.ParseUint(text, 0, 64)
	case reflect.Float32:
		var f float64
		f, err = strconv.ParseFloat(text, 32)
		operand = float32(f)
	case reflect.Float64:
		operand, err = strconv.ParseFloat(text, 64)
	case reflect.Slice, reflect.Map:
		var n int64
		n, err = strconv.ParseInt(text, 0, 64)
		operand = itemCount(n)
	default:
		operand = text
	}
	return operand, err == nil
}

// missingEquals reports whether a field whose property is missing equals operand. It holds the default of the binder
// then, or else its zero value. A nil pointer or interface, a struct and an array equal no operand.
func missingEquals(field conditionalField, operand any) bool {
	switch held := field.fallback.(type) {
	case nil:
	case []any:
		return operand == any(itemCount(len(held)))
	default:
		return operand == held
	}
	switch field.goType.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Struct, reflect.Array:
		return false
	default:
		return reflect.ValueOf(operand).IsZero()
	}
}

// equalValues is the schema of the values of a property that equal operand. It is nil for a number JSON cannot hold
// (NaN or an infinity), for a json:",string" one that numberInText cannot describe, and for the item count of a list
// written as a text, such as a []byte, unless it is 0.
func equalValues(field conditionalField, operand any) map[string]any {
	typ := scalarType(field.schema[schemaKeyType])
	switch operand := operand.(type) {
	case itemCount:
		switch n := int64(operand); {
		case n >= 0 && (typ == schemaTypeArray || typ == schemaTypeObject):
			bounds := boundKeywords[typ]
			return map[string]any{schemaKeyType: typ, bounds[lowerBound]: n, bounds[upperBound]: n}
		case n == 0 && typ == schemaTypeString:
			return map[string]any{schemaKeyConst: ""}
		default:
			return nil
		}
	case string:
		if constant, ok := constantFor(field.schema, operand); ok {
			return map[string]any{schemaKeyConst: constant}
		}
		return nil
	default:
		if _, isBool := operand.(bool); field.quoted && !isBool {
			return numberInText(operand)
		}
		data, err := json.Marshal(operand)
		if err != nil {
			return nil
		}
		if typ == schemaTypeString {
			// The text of a json:",string" boolean. As in eq, it stands for that of a type with its own text as well.
			return map[string]any{schemaKeyConst: string(data)}
		}
		return map[string]any{schemaKeyConst: operand}
	}
}

// numberInText is the schema of the texts that encoding/json reads as n for a json:",string" number, such as 2, 02 and
// +2. It is nil for a float other than 0, which an exponent spells in endless ways: 1.5, 15e-1, 150e-2 and so on.
func numberInText(n any) map[string]any {
	digits, negative := strings.CutPrefix(utils.ToString(n), "-")
	pattern := `^\+?0*` + digits + "$"
	switch {
	case digits == "0":
		pattern = `^[-+]?[0.]+([eE][-+]?[0-9]+)?$`
	case reflect.ValueOf(n).CanFloat():
		return nil
	case negative:
		pattern = "^-0*" + digits + "$"
	default:
	}
	return map[string]any{schemaKeyType: schemaTypeString, schemaKeyPattern: pattern}
}

// scalarType is the one type a schema's type keyword names besides null: a nullable property is ["integer",
// "null"] in 3.1 (3.0 keeps "integer" next to nullable: true). It is "" for none or several.
func scalarType(typ any) string {
	if name, isName := typ.(string); isName {
		return name
	}
	list, ok := listOf(typ)
	if !ok {
		return ""
	}
	single := ""
	for _, item := range list {
		name, isName := item.(string)
		switch {
		case isName && name == schemaTypeNull:
		case !isName || single != "":
			return ""
		default:
			single = name
		}
	}
	return single
}

// constantFor reads a rule's text as a value of the property's type; false for a number JSON cannot hold (NaN or
// an infinity).
func constantFor(schema any, text string) (any, bool) {
	typed, ok := schema.(map[string]any)
	if !ok {
		return text, true
	}
	switch scalarType(typed[schemaKeyType]) {
	case schemaTypeInteger:
		if n, err := strconv.ParseInt(text, 10, 64); err == nil {
			return n, true
		}
	case schemaTypeNumber:
		if f, err := strconv.ParseFloat(text, 64); err == nil {
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, false
			}
			return f, true
		}
	case schemaTypeBoolean:
		if b, err := strconv.ParseBool(text); err == nil {
			return b, true
		}
	default:
	}
	return text, true
}

// defaultSchemaType reports the type to add to a parameter schema that names none, or false if it already says what it is.
func defaultSchemaType(schema map[string]any, fallback string) (string, bool) {
	for _, keyword := range [...]string{"type", "$ref", "allOf", "anyOf", "oneOf", "not", "const"} {
		if _, has := schema[keyword]; has {
			return "", false
		}
	}
	values, hasEnum := schema["enum"]
	if !hasEnum {
		return fallback, fallback != ""
	}
	return enumType(values)
}

// marshalsItself reports whether values of t choose their own JSON form, which need not match their Go kind.
func marshalsItself(t reflect.Type) bool {
	for _, iface := range [...]reflect.Type{jsonMarshalerType, textMarshalerType} {
		if t.Implements(iface) || reflect.PointerTo(t).Implements(iface) {
			return true
		}
	}
	return false
}

// writeOnlyByteList reports whether t is a slice of a byte type that encoding/json writes with the method of each element
// but cannot read back that way, as the type has no UnmarshalJSON or UnmarshalText. A request body takes base64 there,
// unless the slice has an UnmarshalJSON of its own.
func writeOnlyByteList(t reflect.Type) bool {
	if t.Kind() != reflect.Slice || t.Elem().Kind() != reflect.Uint8 || implementsMarshaler(t, jsonUnmarshalerType) {
		return false
	}
	elem := t.Elem()
	return marshalsItself(elem) && !implementsMarshaler(elem, jsonUnmarshalerType) && !implementsMarshaler(elem, textUnmarshalerType)
}

// enumType names the JSON Schema type all the enum's values share. An enum that allows null names none: a
// single type would exclude the null value the enum explicitly permits, and neither does one with a value that
// marshals itself (a json.Marshaler or encoding.TextMarshaler), whose JSON type its Go kind does not tell, nor does a
// list that marshals itself.
func enumType(values any) (string, bool) {
	list := reflect.ValueOf(values)
	// A list that marshals itself is written as it says, whatever its elements' kinds.
	if list.Kind() != reflect.Slice || marshalsItself(list.Type()) {
		return "", false
	}
	shared := ""
	for i := range list.Len() {
		item := list.Index(i)
		if item.Kind() == reflect.Interface {
			item = item.Elem()
		}
		if !item.IsValid() || marshalsItself(item.Type()) {
			return "", false
		}
		var typ string
		switch {
		case item.Type() == jsonNumberType:
			typ = schemaTypeNumber
		case item.Kind() == reflect.String:
			typ = schemaTypeString
		case item.Kind() == reflect.Bool:
			typ = schemaTypeBoolean
		case item.CanInt() || item.CanUint():
			typ = schemaTypeInteger
		case item.CanFloat():
			typ = schemaTypeNumber
		default:
			return "", false
		}
		switch {
		case shared == "" || shared == typ:
			shared = typ
		case (shared == schemaTypeInteger && typ == schemaTypeNumber) || (shared == schemaTypeNumber && typ == schemaTypeInteger):
			shared = schemaTypeNumber
		default:
			return "", false
		}
	}
	return shared, shared != ""
}

// asMap returns v as a map[string]any when it is one, or a defined string-keyed map such as fiber.Map, copied.
func asMap(v any) (map[string]any, bool) {
	if plain, ok := v.(map[string]any); ok {
		return plain, true
	}
	value := reflect.ValueOf(v)
	if !value.IsValid() || value.Kind() != reflect.Map {
		return nil, false
	}
	typ := value.Type()
	if typ.Key().Kind() != reflect.String || typ.Elem().Kind() != reflect.Interface || typ.Elem().NumMethod() != 0 {
		return nil, false
	}
	out := make(map[string]any, value.Len())
	for entries := value.MapRange(); entries.Next(); {
		out[entries.Key().String()] = entries.Value().Interface()
	}
	return out, true
}

// responseDescription names a response given no description, as the Response Object requires one: the
// status text for a known status code, and a generic label for the "default" key, a range such as "4XX"
// or a code without text.
func responseDescription(code string) string {
	if code == "default" {
		return "Default response"
	}
	if status, err := strconv.Atoi(code); err == nil {
		if text := utils.StatusMessage(status); text != "" {
			return text
		}
	}
	return "Response"
}
