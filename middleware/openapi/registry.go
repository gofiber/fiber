package openapi

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

const componentsSchemasRef = "#/components/schemas/"

// schemaRegistry collects named struct types so each is emitted once under components.schemas.
// schemaKey identifies a component: JSON and form bodies read different struct tags.
type schemaKey struct {
	t   reflect.Type
	tag string
	// request is set for a struct that has fields bound from elsewhere than the body, which a request body leaves out.
	request bool
	// parameter is set beside request for a struct in the content of a parameter, which keeps those fields.
	parameter bool
	// strict is set for a struct of the JSON body of a strict typed route, which rejects unknown fields.
	strict bool
	// typed is set for the form body of a typed route whose fields differ from those the binder fills.
	typed bool
}

const (
	tagJSON    = "json"
	tagForm    = "form"
	tagXML     = "xml"
	tagCBOR    = "cbor"
	tagMsgPack = "msgpack"
)

// xmlRootField is the name of the field that encoding/xml takes the name of a struct's element from.
const xmlRootField = "XMLName"

// cborKeyAsInt ends the name that cborFieldName gives a field with an integer key.
const cborKeyAsInt = ",keyasint"

type schemaRegistry struct {
	// typedBody is the request type of a typed route while its request body is converted, nil otherwise.
	typedBody reflect.Type
	schemas   map[string]map[string]any
	names     map[schemaKey]string
	// taken maps a component name to the type that owns it; a user-defined name is taken by nil.
	taken map[string]reflect.Type
	// configSchemas holds the schemas of Config.Components.
	configSchemas map[string]any
	// typeSchemas and naming come from Config.TypeSchemas and Config.SchemaName.
	typeSchemas map[reflect.Type]any
	// locationOnly remembers hasLocationOnlyFields per type and body tag.
	locationOnly map[locationOnlyKey]bool
	// customRequest remembers what customRequestIn found for the types hasLocationOnlyFields answers false for.
	customRequest map[locationOnlyKey]bool
	// bound remembers the fields a binder fills, per type and tag, and those of the form body of a typed route.
	bound  map[schemaKey][]reflect.StructField
	naming func(reflect.Type) string
	// publishesKey is Config.InferKey for the route whose learned answers are described, or nil.
	publishesKey func(key string) bool
	// tag is the struct tag that names the fields being described, of a parameter location or a body format. It is
	// empty for JSON.
	tag string
	// undecided holds the checks of examples that need a component which is not built yet; unbuilt counts those.
	undecided []func() bool
	unbuilt   int
	dialect   dialect
	// request is set while a request body is converted: its structs leave out the fields bound from the query,
	// the path, the headers and the cookies, which are parameters.
	request bool
	// parameter is set beside request while the content of a parameter is converted: its structs keep those fields, as
	// JSON reads them there.
	parameter bool
	// strict is set while the request body of a strict typed route is converted: its JSON structs reject
	// unknown fields, documented as additionalProperties: false.
	strict bool
}

// configured reports whether Config.TypeSchemas gives t its schema, which is then written inline.
func (reg *schemaRegistry) configured(t reflect.Type) bool {
	_, ok := reg.typeSchemas[t]
	return ok
}

// newSchemaRegistry starts a registry that never reuses names in Components.schemas.
func newSchemaRegistry(cfg *Config, d dialect) *schemaRegistry {
	reg := &schemaRegistry{
		schemas: make(map[string]map[string]any),
		names:   make(map[schemaKey]string),
		taken:   make(map[string]reflect.Type),
		bound:   make(map[schemaKey][]reflect.StructField),
		dialect: d,

		configSchemas: stringKeyedEntries(cfg.Components["schemas"]),
		typeSchemas:   cfg.TypeSchemas,
		naming:        cfg.SchemaName,
	}
	for name := range reg.configSchemas {
		reg.taken[name] = nil
	}
	return reg
}

// remember returns the value known has for key, and finds it on the first call.
func remember[K comparable, V any](known map[K]V, key K, find func() V) V {
	value, ok := known[key]
	if !ok {
		value = find()
		known[key] = value
	}
	return value
}

func (reg *schemaRegistry) resolve(schema any) map[string]any {
	if schema == nil {
		return nil
	}
	if models, ok := schema.(modelSchema); ok {
		return schemaMap(schemaValue(map[string]any(models), nil, reg))
	}
	if value, ok := asMap(schema); ok {
		if len(value) == 0 {
			return nil
		}
		return maps.Clone(value)
	}
	return typeSchema(reflect.TypeOf(schema), nil, reg)
}

// resolveContent resolves the schema of a media type, whose JSON holds the null a nil element of a list or map is
// written as. A parameter or header value never does, so those resolve without it.
func (reg *schemaRegistry) resolveContent(schema any) map[string]any {
	if shape, ok := schema.(*valueShape); ok {
		return reg.shapeSchema(shape)
	}
	if t, ok := reg.formModel(schema); ok {
		return reg.formSchema(t)
	}
	resolved := reg.resolve(schema)
	if _, isSchema := asMap(schema); !isSchema && len(resolved) > 0 {
		reg.nullableElements(reflect.TypeOf(schema), resolved)
	}
	return resolved
}

// modelSchema is a schema built by the middleware whose schema positions may hold Go models (values or
// reflect.Types), which are replaced by their types' schemas when the document is built, as in the schema of a
// SchemaProvider.
type modelSchema map[string]any

// typeModel stands for a Go type in a modelSchema, with what a reflect.Type alone cannot say about it.
type typeModel struct {
	t reflect.Type
	// content marks a value written as JSON, such as an SSE event's data, where a nil element is null.
	content bool
}

// itemSchemas reports whether the document may carry itemSchema in a media type.
func (reg *schemaRegistry) itemSchemas() bool {
	return reg != nil && reg.dialect.hasItemSchema()
}

// ref registers a named struct type and returns a reference to it. The name is claimed first so
// self-referencing types do not recurse; the component is built independent of registration order.
func (reg *schemaRegistry) ref(t reflect.Type) map[string]any {
	key := schemaKey{t: t, tag: reg.tagKey(), request: reg.request && reg.requestSpecific(t), strict: reg.strictFor(t), typed: reg.hidesFields(t)}
	key.parameter = key.request && reg.parameter
	if hasCustomSchema(t, reg) && len(customSchemaModels(t, reg)) == 0 {
		key.tag, key.typed = tagJSON, false // the same schema under every tag
	}
	return reg.component(&key, func() map[string]any {
		if hasCustomSchema(t, reg) {
			return reg.customSchemaNotStrict(t, nil)
		}
		return reg.strictSchema(t, structSchema(t, nil, reg))
	})
}

// hidesFields reports whether t reaches a field that the body of a typed route never fills, but the binder does
// elsewhere: one with json:"-", or a file.
func (reg *schemaRegistry) hidesFields(t reflect.Type) bool {
	return reg.request && reg.typedBody != nil && ((reg.tagKey() != tagJSON && newHiddenJSONTypes(t).reaches[t]) ||
		(reg.tagKey() != tagForm && newClearedTypes(isFileField, t).reaches[t]))
}

// component returns a reference to the component of key. The first reference calls describe for the schema.
func (reg *schemaRegistry) component(key *schemaKey, describe func() map[string]any) map[string]any {
	name, ok := reg.names[*key]
	if !ok {
		name = reg.claimName(key.t, key)
		reg.names[*key] = name
		reg.schemas[name] = nil // reserve the entry so a recursive reference finds the name taken
		reg.unbuilt++
		reg.schemas[name] = describe()
		reg.unbuilt--
		if reg.unbuilt == 0 {
			for _, drop := range reg.undecided {
				drop()
			}
			reg.undecided = nil
		}
	}
	return map[string]any{schemaKeyRef: componentsSchemasRef + name}
}

// strictFor reports whether a struct is described as rejecting unknown fields: it is part of the JSON body of a
// strict typed route and is decoded by encoding/json itself, which rejects them; a type with its own UnmarshalJSON
// decodes its own fields, and a type with a schema of its own describes itself.
func (reg *schemaRegistry) strictFor(t reflect.Type) bool {
	return reg != nil && reg.strict && reg.request && reg.tagKey() == tagJSON && t.Kind() == reflect.Struct &&
		!hasCustomSchema(t, reg) && !unmarshalsJSON(t)
}

// strictSchema adds additionalProperties: false to the schema of a struct strictFor accepts.
func (reg *schemaRegistry) strictSchema(t reflect.Type, schema map[string]any) map[string]any {
	if schema != nil && reg.strictFor(t) {
		schema[schemaKeyAdditional] = false
	}
	return schema
}

// customSchemaNotStrict is the schema a type describes itself with. The models it names are not strict: a
// strict schema combined with allOf would reject the fields of the other parts.
func (reg *schemaRegistry) customSchemaNotStrict(t reflect.Type, visited map[reflect.Type]bool) map[string]any {
	if reg == nil || !reg.strict {
		return customSchema(t, visited, reg)
	}
	reg.strict = false
	defer func() { reg.strict = true }()
	return customSchema(t, visited, reg)
}

// requestSpecific reports whether t describes a request body differently from a response, so it needs a component
// of its own for requests: it has a field bound only from the query, the path, the headers or the cookies, or its
// schema reaches a type with a schema of its own whose Go models do, as that schema then references the models'
// request components. The answer is remembered per registry, by type and body tag.
func (reg *schemaRegistry) requestSpecific(t reflect.Type) bool {
	if reg.hasLocationOnlyFields(t) {
		return true
	}
	key := locationOnlyKey{t: t, tag: reg.tagKey(), parameter: reg.parameter}
	if answer, known := reg.customRequest[key]; known {
		return answer
	}
	answer := reg.customRequestIn(t, map[reflect.Type]bool{})
	if reg.customRequest == nil {
		reg.customRequest = make(map[locationOnlyKey]bool)
	}
	reg.customRequest[key] = answer
	return answer
}

// customRequestIn reports whether the schema of t reaches a type with a schema of its own that references a Go model
// with a field bound only from elsewhere than the body, or one JSON reads in another form than it writes (see
// writeOnlyByteList), which hasLocationOnlyFields does not look into.
func (reg *schemaRegistry) customRequestIn(t reflect.Type, seen map[reflect.Type]bool) bool {
	if seen[t] {
		return false
	}
	seen[t] = true
	// Before the time.Time shortcut: Config.TypeSchemas may give time.Time a schema of its own with models in it.
	if hasCustomSchema(t, reg) {
		for _, model := range customSchemaModels(t, reg) {
			if model == nil {
				continue
			}
			elem := reg.derefToSchema(model)
			if (reg.tagKey() == tagJSON && holdsWriteOnlyByteList(model, reg)) || reg.hasLocationOnlyFields(elem) || reg.customRequestIn(elem, seen) {
				return true
			}
		}
		return false
	}
	if t.Kind() != reflect.Struct || t == timeType {
		return false
	}
	tagKey := reg.tagKey()
	return anyField(t, map[reflect.Type]bool{},
		func(field *reflect.StructField) bool { return promotesFields(field, tagKey) },
		func(field *reflect.StructField) bool {
			return !parseJSONTag(field, tagKey).skip && reg.customRequestIn(reg.derefToSchema(field.Type), seen)
		})
}

// derefToSchema is derefElem, but stops at a type with a schema of its own. Like typeSchema, it ignores one configured
// for a pointer.
func (reg *schemaRegistry) derefToSchema(t reflect.Type) reflect.Type {
	for range maxPointerDepth {
		if t.Kind() != reflect.Pointer && hasCustomSchema(t, reg) {
			return t
		}
		switch t.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
			t = t.Elem()
		default:
			return t
		}
	}
	return t
}

func (reg *schemaRegistry) claimName(t reflect.Type, key *schemaKey) string {
	suffix := ""
	if key.tag != tagJSON {
		suffix = "_" + key.tag
	}
	switch {
	case key.parameter:
		suffix += "_parameter"
	case key.request:
		suffix += "_request"
	default:
	}
	if key.strict {
		suffix += "_strict"
	}
	if key.typed {
		suffix += "_typed"
	}
	typeName := t.Name()
	custom := ""
	if reg.naming != nil {
		custom = reg.naming(t)
	}
	if custom != "" {
		typeName = custom
	}
	base := componentName(typeName) + suffix
	candidates := []string{base}
	// A name from Config.SchemaName is numbered on a clash; qualifying it by package would discard it.
	if pkg := t.PkgPath(); pkg != "" && custom == "" {
		if _, after, found := utils.LastCutByte(pkg, '/'); found {
			pkg = after
		}
		candidates = append(candidates, componentName(pkg+"."+t.Name())+suffix)
	}
	for _, candidate := range candidates {
		if _, exists := reg.taken[candidate]; !exists {
			reg.taken[candidate] = t
			return candidate
		}
	}
	for i := 2; ; i++ {
		candidate := base + "_" + utils.FormatInt(int64(i))
		if _, exists := reg.taken[candidate]; !exists {
			reg.taken[candidate] = t
			return candidate
		}
	}
}

// componentName restricts a name to ^[a-zA-Z0-9.\-_]+$; generic package qualifiers are dropped.
func componentName(name string) string {
	if open := strings.IndexByte(name, '['); open > 0 && strings.HasSuffix(name, "]") {
		args := splitTypeArguments(name[open+1 : len(name)-1])
		for i, arg := range args {
			args[i] = unqualified(arg)
		}
		name = name[:open] + "_" + strings.Join(args, "_")
	}
	if key := keyName(name); key != "" {
		return key
	}
	return "_"
}

func splitTypeArguments(list string) []string {
	var args []string
	depth, from := 0, 0
	for i := 0; i < len(list); i++ {
		switch list[i] {
		case '[':
			depth++
		case ']':
			depth--
		case ',':
			if depth == 0 {
				args = append(args, list[from:i])
				from = i + 1
			}
		}
	}
	return append(args, list[from:])
}

// unqualified drops the package path before every type name in a type-argument list element.
func unqualified(arg string) string {
	var b strings.Builder
	run := 0
	for i := 0; i <= len(arg); i++ {
		if i < len(arg) && (isASCIIAlphanumeric(arg[i]) || arg[i] == '_' || arg[i] == '.' || arg[i] == '/' || arg[i] == '-') {
			continue
		}
		token := arg[run:i]
		if cut := strings.LastIndexAny(token, "./"); cut >= 0 {
			token = token[cut+1:]
		}
		_, _ = b.WriteString(token) //nolint:errcheck // strings.Builder.WriteString never returns an error
		if i < len(arg) {
			_ = b.WriteByte(arg[i]) //nolint:errcheck // strings.Builder.WriteByte never returns an error
		}
		run = i + 1
	}
	return utils.Trim(strings.NewReplacer("[]", "Array_", "map[", "Map_", "[", "_", "]", "_", ",", "_", "*", "").Replace(b.String()), '_')
}

func (reg *schemaRegistry) componentSchemas() map[string]any {
	if reg == nil || len(reg.schemas) == 0 {
		return nil
	}
	out := make(map[string]any, len(reg.schemas))
	for name, schema := range reg.schemas {
		out[name] = schema
	}
	return out
}

// withRefSiblings returns schema ready to carry keys next to a "$ref"; 3.0 moves the reference into "allOf".
func (reg *schemaRegistry) withRefSiblings(schema map[string]any) map[string]any {
	target, isRef := schema[schemaKeyRef].(string)
	if reg == nil || reg.dialect.hasJSONSchemaDialect() || !isRef || len(schema) < 2 {
		return schema
	}
	wrapped := make(map[string]any, len(schema))
	for key, value := range schema {
		if key != schemaKeyRef {
			wrapped[key] = value
		}
	}
	reference := map[string]any{schemaKeyRef: target}
	if existing, ok := listOf(schema[schemaKeyAllOf]); ok {
		// The reference joins the schema's own allOf, whose constraints still apply.
		wrapped[schemaKeyAllOf] = append(existing, reference)
		return wrapped
	}
	wrapped[schemaKeyAllOf] = []any{reference}
	return wrapped
}

func (reg *schemaRegistry) tagKey() string {
	if reg == nil || reg.tag == "" {
		return tagJSON
	}
	return reg.tag
}

func isFormMediaType(mediaType string) bool {
	base, _, _ := utils.CutByte(mediaType, ';')
	base = utils.TrimSpace(base)
	return utils.EqualFold(base, fiber.MIMEMultipartForm) || utils.EqualFold(base, fiber.MIMEApplicationForm)
}

// isXMLMediaType reports whether a media type carries XML, which is described by `xml` tags.
func isXMLMediaType(mediaType string) bool {
	base, _, _ := utils.CutByte(mediaType, ';')
	base = utils.TrimSpace(base)
	return utils.EqualFold(base, fiber.MIMEApplicationXML) || utils.EqualFold(base, fiber.MIMETextXML) ||
		(len(base) > len("+xml") && utils.EqualFold(base[len(base)-len("+xml"):], "+xml"))
}

// contentEntryFor returns the media type entry of a body, with the field names the decoder of the media type reads.
func contentEntryFor(mediaType string, mt *RouteMediaType, reg *schemaRegistry) map[string]any {
	if reg == nil {
		return contentEntry(mt, reg)
	}
	base, _, _ := utils.CutByte(mediaType, ';')
	encoding, _ := encodingOf(utilsstrings.ToLower(utils.TrimSpace(base)))
	tag := reg.tag
	switch {
	case isFormMediaType(mediaType):
		tag = tagForm
	case isXMLMediaType(mediaType):
		tag = tagXML
	case encoding == encodeCBOR && (reg.needsCBOR(mt.Schema) || reg.needsCBOR(mt.ItemSchema)):
		tag = tagCBOR // otherwise the JSON component describes CBOR too
	case encoding == encodeMsgPack:
		tag = tagMsgPack
	default:
	}
	var entry map[string]any
	reg.withTag(tag, func() {
		entry = contentEntry(mt, reg)
		if reg.request {
			if encoding := reg.formEncoding(mt.Schema); len(encoding) > 0 {
				entry["encoding"] = encoding
			}
		}
	})
	return entry
}

// outsideBody reports whether a request body is being described that field is no part of: a parameter, or on a typed
// route a field json:"-" hides, or a file if the body is no form.
func (reg *schemaRegistry) outsideBody(field *reflect.StructField) bool {
	return reg != nil && reg.request && ((reg.typedBody != nil && (!isBodyField(field) || (reg.tagKey() != tagForm && isFileField(field)))) ||
		(!reg.parameter && !taggedForBody(field, reg.tagKey()) && taggedForAnotherLocation(field, reg.tagKey())))
}

// needsCBOR reports whether CBOR writes a Go model in schema in another way than JSON.
func (reg *schemaRegistry) needsCBOR(schema any) bool {
	if containsCycle(schema) {
		return false // encoding the document reports the cycle
	}
	seen := map[reflect.Type]bool{}
	tagged := func(field *reflect.StructField) bool { return field.Tag.Get(tagCBOR) != "" } // also when it changes nothing
	return slices.ContainsFunc(appendSchemaModels(nil, schema), func(t reflect.Type) bool { return reg.anyDiffers(t, tagCBOR, tagged, seen) })
}

// differsFromJSON reports whether the format of tag writes t in another way than JSON: a field has another name
// in it, or a type or a json:",string" is one that only one of the two has a rule for, at any depth.
func (reg *schemaRegistry) differsFromJSON(t reflect.Type, tag string) bool {
	renamed := func(field *reflect.StructField) bool {
		if field.Name == "_" {
			return field.Tag.Get(tag) != "" // an option for the struct
		}
		inJSON, info := parseJSONTag(field, tagJSON), parseJSONTag(field, tag)
		if embedded := field.Anonymous && derefType(field.Type).Kind() == reflect.Struct; !embedded {
			inJSON.name, info.name = cmp.Or(inJSON.name, field.Name), cmp.Or(info.name, field.Name)
		}
		return field.IsExported() && (inJSON.skip != info.skip || inJSON.name != info.name)
	}
	return reg.anyDiffers(t, tag, renamed, map[reflect.Type]bool{})
}

// anyDiffers reports whether t reaches a field that other accepts, or a type or a json:",string" that the format of
// tag writes in another way than JSON.
func (reg *schemaRegistry) anyDiffers(t reflect.Type, tag string, other func(*reflect.StructField) bool, seen map[reflect.Type]bool) bool {
	t = derefType(t)
	if seen[t] {
		return false
	}
	seen[t] = true
	differs := func(t reflect.Type) bool { return reg.anyDiffers(t, tag, other, seen) }
	if hasCustomSchema(t, reg) {
		return slices.ContainsFunc(customSchemaModels(t, reg), differs)
	}
	if schema := formatSchema(t, tag); schema != nil {
		return !reflect.DeepEqual(schema, typeSchema(t, nil, nil))
	}
	if marshalsItself(t) {
		return true
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array, reflect.Map:
		return differs(t.Elem())
	case reflect.Struct:
		for i := range t.NumField() {
			field := t.Field(i)
			if other(&field) {
				return true
			}
			elem := derefType(field.Type)
			if parseJSONTag(&field, tag).skip || hiddenField(&field) || reg.outsideBody(&field) ||
				(!field.IsExported() && (!field.Anonymous || elem.Kind() != reflect.Struct)) {
				continue // in neither schema
			}
			quoted := parseJSONTag(&field, tagJSON).asString && elem.Kind() >= reflect.Bool && elem.Kind() <= reflect.Float64
			if quoted || differs(field.Type) {
				return true
			}
		}
	default:
	}
	return false
}

// nullable lets a property schema accept null in the document's dialect.
func (reg *schemaRegistry) nullable(schema map[string]any) map[string]any {
	if reg == nil {
		return schema
	}
	return reg.dialect.nullable(schema)
}

// nullableElements lets the pointer elements of a list or map, at any depth, accept the null a nil one is written
// as. It runs once the validate rules are in: they read an element schema the way it was before it was wrapped.
func (reg *schemaRegistry) nullableElements(t reflect.Type, schema map[string]any) {
	t = derefType(t)
	keyword := schemaKeyItems
	switch t.Kind() {
	case reflect.Slice, reflect.Array:
	case reflect.Map:
		keyword = schemaKeyAdditional
	default:
		return
	}
	element, ok := schema[keyword].(map[string]any)
	if reg == nil || !ok || hasCustomSchema(t, reg) {
		return
	}
	reg.nullableElements(t.Elem(), element)
	if t.Elem().Kind() == reflect.Pointer && !holdsFileHeaders(t.Elem()) {
		schema[keyword] = reg.nullable(element)
	}
}

// SchemaProvider is implemented by a type that describes its own schema, for what reflection cannot know: a
// decimal written as a string, an ID with a pattern, an enum of constants, or a value that is one of several
// types (see [OneOf]). The method may have a value or a pointer receiver and is called on a zero value, so it
// must not depend on one.
//
// The schema is a generic map. A Go value inside it (a struct, a pointer to one, a slice of them) or its
// reflect.Type, in a place that holds a schema, such as an item of oneOf, anyOf or allOf, `items`, a property
// or a discriminator mapping, is replaced by the schema of its type. A struct there is registered under
// components.schemas, like any model.
type SchemaProvider interface {
	OpenAPISchema() map[string]any
}

var schemaProviderType = reflect.TypeFor[SchemaProvider]()

// OneOf is a schema satisfied by exactly one of the models, for a SchemaProvider that stands for several types.
func OneOf(models ...any) map[string]any {
	return map[string]any{schemaKeyOneOf: slices.Clone(models)}
}

// AnyOf is a schema satisfied by at least one of the models.
func AnyOf(models ...any) map[string]any {
	return map[string]any{schemaKeyAnyOf: slices.Clone(models)}
}

// AllOf is a schema satisfied by all the models, for a type that extends others.
func AllOf(models ...any) map[string]any {
	return map[string]any{schemaKeyAllOf: slices.Clone(models)}
}

// WithDiscriminator adds a discriminator to a schema: property is the property whose value tells the models
// apart, and mapping names the model each value stands for. The models of the mapping must be structs, which
// the document references; a model that is not leaves its value out of the mapping.
func WithDiscriminator(schema map[string]any, property string, mapping map[string]any) map[string]any {
	out := maps.Clone(schema)
	if out == nil {
		out = map[string]any{}
	}
	discriminator := map[string]any{"propertyName": property}
	if len(mapping) > 0 {
		discriminator["mapping"] = maps.Clone(mapping)
	}
	out["discriminator"] = discriminator
	return out
}

// hasCustomSchema reports whether t has a schema of its own, from Config.TypeSchemas or a SchemaProvider.
func hasCustomSchema(t reflect.Type, reg *schemaRegistry) bool {
	if reg != nil {
		if _, ok := reg.typeSchemas[t]; ok {
			return true
		}
	}
	return reflect.PointerTo(t).Implements(schemaProviderType)
}

// customSchema is the schema t describes itself with. Go values in it are replaced by their types' schemas.
func customSchema(t reflect.Type, visited map[reflect.Type]bool, reg *schemaRegistry) map[string]any {
	raw, ok := customSchemaValue(t, reg)
	if !ok {
		return map[string]any{}
	}
	if containsCycle(raw) {
		// Resolving it would never end; the document fails to encode with this error instead.
		return map[string]any{"x-invalid": cyclicSchema{owner: t.String()}}
	}
	return schemaMap(schemaValue(raw, visited, reg))
}

// customSchemaValue is the schema a type describes itself with, from Config.TypeSchemas or a SchemaProvider.
func customSchemaValue(t reflect.Type, reg *schemaRegistry) (any, bool) {
	if reg != nil {
		if configured, ok := reg.typeSchemas[t]; ok {
			return configured, true
		}
	}
	model := reflect.New(t)
	provider, ok := reflect.TypeAssert[SchemaProvider](model)
	if !ok {
		return nil, false
	}
	var schema map[string]any
	call := func() { schema = provider.OpenAPISchema() }
	if callPromoted(model.Elem(), schemaProviderType, call) == nil {
		return schema, true
	}
	allocateEmbeds(model.Elem(), map[reflect.Type]bool{})
	return schema, callPromoted(model.Elem(), schemaProviderType, call) == nil
}

// allocateEmbeds points the embedded pointers of v, at any depth, to zero values, each type once. Those to unexported
// types cannot be set and stay nil.
func allocateEmbeds(v reflect.Value, seen map[reflect.Type]bool) {
	if v.Kind() != reflect.Struct || seen[v.Type()] {
		return
	}
	seen[v.Type()] = true
	for i := range v.NumField() {
		field := v.Type().Field(i)
		if !embedsStruct(&field) || unfillableEmbed(&field) {
			continue
		}
		embed := v.Field(i)
		if embed.Kind() == reflect.Pointer {
			embed.Set(reflect.New(field.Type.Elem()))
			embed = embed.Elem()
		}
		allocateEmbeds(embed, seen)
	}
}

// errCyclicSchema reports a schema a type describes itself with that contains itself.
var errCyclicSchema = errors.New("openapi: a schema contains itself")

// cyclicSchema stands for a schema that contains itself, and fails the encoding of the document that holds it.
type cyclicSchema struct{ owner string }

// MarshalJSON fails, naming the type whose schema contains itself.
func (c cyclicSchema) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("%w: the schema of %s (a map or slice of it refers back to itself; refer to a Go model instead, which becomes a component)", errCyclicSchema, c.owner)
}

// maxCycleWalkDepth is the nesting containsCycle follows a value to; a deeper one is treated as endless.
const maxCycleWalkDepth = 256

// containsCycle reports whether a value holds a map or slice inside itself. A container is identified by its
// type, address and, for a slice, length: a shorter slice of the same array ("s[:1]" inside "s") is another value.
// A container whose walk finished is not walked again, so a value that shares one many times is walked once.
func containsCycle(v any) bool {
	type container struct {
		typ  reflect.Type
		ptr  uintptr
		size int
	}
	active := map[container]bool{}
	done := map[container]bool{}
	var walk func(rv reflect.Value, depth int) bool
	walk = func(rv reflect.Value, depth int) bool {
		if depth > maxCycleWalkDepth {
			return true // deeper than any schema written by hand; treated as endless
		}
		// A pointer is followed once: one met again on the way down is a cycle (var p any; p = &p), and one walked
		// already is not walked again, as maps and slices are not.
		var pointers []container
		defer func() {
			for _, key := range pointers {
				delete(active, key)
				done[key] = true
			}
		}()
		for rv.Kind() == reflect.Interface || rv.Kind() == reflect.Pointer {
			if rv.IsNil() {
				return false
			}
			if rv.Kind() == reflect.Pointer {
				key := container{typ: rv.Type(), ptr: rv.Pointer()}
				if active[key] {
					return true
				}
				if done[key] {
					return false
				}
				active[key] = true
				pointers = append(pointers, key)
			}
			rv = rv.Elem()
		}
		switch rv.Kind() {
		case reflect.Map, reflect.Slice:
			if rv.IsNil() || (rv.Kind() == reflect.Slice && rv.Len() == 0) {
				return false
			}
			key := container{typ: rv.Type(), ptr: rv.Pointer()}
			if rv.Kind() == reflect.Slice {
				key.size = rv.Len()
			}
			if active[key] {
				return true
			}
			if done[key] {
				return false
			}
			active[key] = true
			defer func() {
				delete(active, key)
				done[key] = true
			}()
			if rv.Kind() == reflect.Map {
				iter := rv.MapRange()
				for iter.Next() {
					if walk(iter.Value(), depth+1) {
						return true
					}
				}
				return false
			}
			for i := range rv.Len() {
				if walk(rv.Index(i), depth+1) {
					return true
				}
			}
		case reflect.Array:
			// An array is a value, never shared, but what its elements refer to can be.
			for i := range rv.Len() {
				if walk(rv.Index(i), depth+1) {
					return true
				}
			}
		default:
		}
		return false
	}
	return walk(reflect.ValueOf(v), 0)
}

func schemaMap(v any) map[string]any {
	if schema, ok := v.(map[string]any); ok {
		return schema
	}
	return map[string]any{}
}

// customSchemaModels returns the types of the Go models in the schema positions of the schema t describes itself
// with, which that schema is resolved to references of.
func customSchemaModels(t reflect.Type, reg *schemaRegistry) []reflect.Type {
	raw, ok := customSchemaValue(t, reg)
	if !ok || containsCycle(raw) {
		return nil // a cyclic schema fails the document when it is encoded
	}
	return appendSchemaModels(nil, raw)
}

// appendSchemaModels appends the types of the Go models a value in a schema position holds, as schemaValue reads it.
func appendSchemaModels(models []reflect.Type, v any) []reflect.Type {
	switch value := v.(type) {
	case nil, bool, string:
		return models
	case reflect.Type:
		return append(models, value)
	case *valueShape:
		return value.appendTypes(models)
	}
	object, ok := asMap(v)
	if !ok {
		return append(models, reflect.TypeOf(v))
	}
	for _, key := range schemaKeywords {
		if value, has := object[key]; has {
			models = appendSchemaModels(models, value)
		}
	}
	for _, key := range schemaListKeyword {
		list, _ := listOf(object[key]) // a value that is not a list holds no models
		for _, item := range list {
			models = appendSchemaModels(models, item)
		}
	}
	for _, key := range schemaMapKeyword {
		entries, _ := asMap(object[key]) // a value that is not a map holds no models
		for _, item := range entries {
			models = appendSchemaModels(models, item)
		}
	}
	if discriminator, has := asMap(object["discriminator"]); has {
		mapping, _ := asMap(discriminator["mapping"]) // no mapping holds no models
		for _, target := range mapping {
			models = appendSchemaModels(models, target)
		}
	}
	return models
}

// schemaValue returns the schema a value in a schema position stands for: a schema map has the models inside it
// resolved, a boolean or nil is kept, and any other value is a Go model that is reflected.
func schemaValue(v any, visited map[reflect.Type]bool, reg *schemaRegistry) any {
	switch value := v.(type) {
	case nil, bool, string:
		return value
	case reflect.Type:
		return typeSchemaOrAny(value, visited, reg)
	case typeModel:
		schema := typeSchemaOrAny(value.t, visited, reg)
		if value.content {
			reg.nullableElements(value.t, schema)
		}
		return schema
	}
	if object, ok := asMap(v); ok {
		return resolveSchemaModels(object, visited, reg)
	}
	return typeSchemaOrAny(reflect.TypeOf(v), visited, reg)
}

func typeSchemaOrAny(t reflect.Type, visited map[reflect.Type]bool, reg *schemaRegistry) map[string]any {
	if schema := typeSchema(t, visited, reg); schema != nil {
		return schema
	}
	return map[string]any{}
}

// schemaPositions are the keywords whose value is a schema, or a list or map of schemas.
var (
	schemaKeywords    = []string{"items", schemaKeyAdditional, schemaKeyNot, "if", schemaKeyThen, schemaKeyElse, ruleContains, "propertyNames", "unevaluatedItems", "unevaluatedProperties"}
	schemaListKeyword = []string{schemaKeyOneOf, schemaKeyAnyOf, schemaKeyAllOf, "prefixItems"}
	schemaMapKeyword  = []string{schemaKeyProperties, "patternProperties", "$defs", "dependentSchemas"}
)

// resolveSchemaModels returns a copy of schema with the Go models in its schema positions replaced by schemas.
func resolveSchemaModels(schema map[string]any, visited map[reflect.Type]bool, reg *schemaRegistry) map[string]any {
	out := maps.Clone(schema)
	for _, key := range schemaKeywords {
		if value, ok := out[key]; ok {
			out[key] = schemaValue(value, visited, reg)
		}
	}
	for _, key := range schemaListKeyword {
		if list, ok := listOf(out[key]); ok {
			resolved := make([]any, len(list))
			for i := range list {
				resolved[i] = schemaValue(list[i], visited, reg)
			}
			out[key] = resolved
		}
	}
	for _, key := range schemaMapKeyword {
		if entries, ok := asMap(out[key]); ok {
			resolved := make(map[string]any, len(entries))
			for _, name := range sortedKeys(entries) {
				resolved[name] = schemaValue(entries[name], visited, reg)
			}
			out[key] = resolved
		}
	}
	if discriminator, ok := asMap(out["discriminator"]); ok {
		out["discriminator"] = resolveDiscriminator(discriminator, visited, reg)
	}
	return out
}

// listOf reads any slice or array as a list of values, as encoding/json publishes both.
func listOf(v any) ([]any, bool) {
	if v == nil {
		return nil, false
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return nil, false
	}
	list := make([]any, rv.Len())
	for i := range list {
		list[i] = rv.Index(i).Interface()
	}
	return list, true
}

// resolveDiscriminator turns the models of a discriminator mapping into the references that name them.
func resolveDiscriminator(discriminator map[string]any, visited map[reflect.Type]bool, reg *schemaRegistry) map[string]any {
	out := maps.Clone(discriminator)
	mapping, ok := asMap(out["mapping"])
	if !ok {
		return out
	}
	resolved := make(map[string]any, len(mapping))
	for _, value := range sortedKeys(mapping) {
		target := mapping[value]
		if reference, isText := target.(string); isText {
			resolved[value] = reference
			continue
		}
		if reference, isRef := schemaMap(schemaValue(target, visited, reg))[schemaKeyRef].(string); isRef {
			resolved[value] = reference
		}
	}
	if len(resolved) == 0 {
		delete(out, "mapping")
	} else {
		out["mapping"] = resolved
	}
	return out
}
