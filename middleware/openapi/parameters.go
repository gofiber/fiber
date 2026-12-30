package openapi

import (
	"reflect"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

type parameterKey struct {
	in   ParamLocation
	name string
}

// parameterIdentity is the key that tells parameters apart: their location and their name, a header's name in any
// case, as HTTP compares field names without regard to case (RFC 9110, Section 5.1).
func parameterIdentity(in ParamLocation, name string) parameterKey {
	if in == ParamInHeader {
		name = utilsstrings.ToLower(name)
	}
	return parameterKey{in, name}
}

// effectiveLocation is where a parameter is documented: an omitted location is a query parameter.
func effectiveLocation(in ParamLocation) ParamLocation {
	location := in.Normalize()
	if location == "" {
		return ParamInQuery
	}
	return location
}

// filterParams returns extras without the parameters drop reports true for.
func filterParams(extras []RouteParameter, drop func(p *RouteParameter) bool) []RouteParameter {
	for i := range extras {
		if !drop(&extras[i]) {
			continue
		}
		filtered := append([]RouteParameter(nil), extras[:i]...)
		for j := i + 1; j < len(extras); j++ {
			if !drop(&extras[j]) {
				filtered = append(filtered, extras[j])
			}
		}
		return filtered
	}
	return extras
}

// settleCookieStyle leaves out the cookie style before OpenAPI 3.2, which does not have it: such a parameter has the
// form style, the default for a cookie, which explodes by default as the cookie style does. The parameters are
// copied before one is changed, since they belong to the route or the configuration.
func settleCookieStyle(params []RouteParameter, d dialect) []RouteParameter {
	if d.hasCookieStyle() || !slices.ContainsFunc(params, func(p RouteParameter) bool { return p.Style == paramStyleCookie }) {
		return params
	}
	params = slices.Clone(params)
	for i := range params {
		if params[i].Style == paramStyleCookie {
			params[i].Style = ""
		}
	}
	return params
}

func dropQuerystringParameters(extras []RouteParameter) []RouteParameter {
	return filterParams(extras, func(p *RouteParameter) bool { return effectiveLocation(p.In) == ParamInQuerystring })
}

func isReservedHeader(name string) bool {
	name = utils.TrimSpace(name)
	return utils.EqualFold(name, fiber.HeaderAccept) ||
		utils.EqualFold(name, fiber.HeaderContentType) ||
		utils.EqualFold(name, fiber.HeaderAuthorization)
}

// dropQueryAlongsideQuerystring applies the OpenAPI 3.2 rules for a "querystring" parameter, which must be the only one
// of its location and may not appear beside "query" parameters: when one is present, the last one declared wins (with
// the earlier declarations of the same name, which it replaces in the merge) and every "query" parameter is dropped.
func dropQueryAlongsideQuerystring(extras []RouteParameter) []RouteParameter {
	last := -1
	for i := range extras {
		if effectiveLocation(extras[i].In) == ParamInQuerystring && utils.TrimSpace(extras[i].Name) != "" {
			last = i
		}
	}
	if last < 0 {
		return extras
	}
	name := extras[last].Name
	return filterParams(extras, func(p *RouteParameter) bool {
		switch effectiveLocation(p.In) {
		case ParamInQuery:
			return true
		case ParamInQuerystring:
			return p.Name != name
		default:
			return false
		}
	})
}

// settleQuerystring applies the rules of dropQueryAlongsideQuerystring to merged parameters, where a later one is
// declared later.
func settleQuerystring(params []parameter) []parameter {
	last := -1
	for i := range params {
		if params[i].In == ParamInQuerystring {
			last = i
		}
	}
	if last < 0 {
		return params
	}
	settled := make([]parameter, 0, len(params))
	for i := range params {
		if params[i].In == ParamInQuery || (params[i].In == ParamInQuerystring && i != last) {
			continue
		}
		settled = append(settled, params[i])
	}
	return settled
}

// settlePathQuerystring keeps the OpenAPI 3.2 querystring rules for the operations of a Path Item, which inherit its
// parameters: an operation's own parameters come after the inherited ones, and a Path Item parameter the rules drop
// for some operation moves down into the operations that keep it. It returns the Path Item's parameters.
func settlePathQuerystring(shared []parameter, ops []*operation) []parameter {
	if !slices.ContainsFunc(shared, func(p parameter) bool { return p.In == ParamInQuery || p.In == ParamInQuerystring }) {
		return shared
	}
	declares := func(params []parameter, p *parameter) bool {
		return slices.ContainsFunc(params, func(own parameter) bool { return own.In == p.In && own.Name == p.Name })
	}
	effective := make([][]parameter, len(ops))
	for i, op := range ops {
		combined := make([]parameter, 0, len(shared)+len(op.Parameters))
		for j := range shared {
			if !declares(op.Parameters, &shared[j]) {
				combined = append(combined, shared[j])
			}
		}
		effective[i] = settleQuerystring(append(combined, op.Parameters...))
	}
	var kept, moved []parameter
	for j := range shared {
		everywhere := true
		for i := range ops {
			everywhere = everywhere && declares(effective[i], &shared[j])
		}
		if everywhere {
			kept = append(kept, shared[j])
		} else {
			moved = append(moved, shared[j])
		}
	}
	for i, op := range ops {
		own := make([]parameter, 0, len(op.Parameters)+len(moved))
		for j := range op.Parameters {
			if declares(effective[i], &op.Parameters[j]) {
				own = append(own, op.Parameters[j])
			}
		}
		for j := range moved {
			if declares(effective[i], &moved[j]) && !declares(op.Parameters, &moved[j]) {
				own = append(own, moved[j])
			}
		}
		op.Parameters = own
	}
	return kept
}

func mergeRouteParameters(params []parameter, index map[parameterKey]int, extras []RouteParameter, reg *schemaRegistry) []parameter {
	if len(extras) == 0 {
		return params
	}
	for i := range extras {
		extra := &extras[i]
		if utils.TrimSpace(extra.Name) == "" {
			continue
		}
		location := effectiveLocation(extra.In)
		if location == ParamInHeader && isReservedHeader(extra.Name) {
			continue
		}
		var paramExample any
		var paramExamples map[string]any
		if len(extra.Examples) > 0 {
			paramExamples = reg.exampleObjects(extra.Examples)
		} else {
			paramExample = extra.Example
		}
		param := parameter{
			Name:            extra.Name,
			In:              location,
			Description:     extra.Description,
			Required:        extra.Required,
			Example:         paramExample,
			Examples:        paramExamples,
			Deprecated:      extra.Deprecated,
			Style:           extra.Style,
			AllowEmptyValue: extra.AllowEmptyValue,
			AllowReserved:   extra.AllowReserved,
		}
		switch content := parameterContent(extra.Content, reg); {
		case content != nil:
			param.Content = content
			param.Example = nil
			param.Examples = nil
		case location == ParamInQuerystring:
			param.Content = map[string]map[string]any{
				querystringMediaType: contentEntry(&RouteMediaType{
					Schema:   schemaFrom(extra.Schema, extra.SchemaRef, schemaTypeString, reg),
					Example:  paramExample,
					Examples: paramExamples,
				}, reg),
			}
			param.Example = nil
			param.Examples = nil
		default:
			param.Schema = schemaFrom(extra.Schema, extra.SchemaRef, schemaTypeString, reg)
		}
		if extra.Explode != nil {
			explode := *extra.Explode
			param.Explode = &explode
		}
		if extra.conditional {
			idx, ok := index[parameterIdentity(param.In, param.Name)]
			param.Required = ok && params[idx].Required
		}
		if param.In == ParamInPath {
			param.Required = true
			// A schema the caller left out must not replace one derived from the route constraint; one they gave does.
			if idx, ok := index[parameterKey{param.In, param.Name}]; ok && extra.SchemaRef == "" && param.Content == nil && (extra.Schema == nil || extra.schemaDefaulted) {
				param.Schema = params[idx].Schema
			}
		}
		params = appendOrReplaceParameter(params, index, &param)
	}
	return params
}

// parameterContent converts the content of a parameter. The server reads it, so its models are described as in a request
// body, but with the fields tagged for another location, which JSON reads there.
func parameterContent(content map[string]RouteMediaType, reg *schemaRegistry) map[string]map[string]any {
	if reg != nil && !reg.request {
		reg.request, reg.parameter = true, true
		defer func() { reg.request, reg.parameter = false, false }()
	}
	return routeMediaTypeContent(content, reg)
}

func appendOrReplaceParameter(params []parameter, index map[parameterKey]int, p *parameter) []parameter {
	if p == nil || p.Name == "" || p.In == "" {
		return params
	}
	key := parameterIdentity(p.In, p.Name)
	if idx, ok := index[key]; ok {
		params[idx] = *p
		return params
	}
	index[key] = len(params)
	return append(params, *p)
}

func schemaFrom(schema any, schemaRef, defaultType string, reg *schemaRegistry) map[string]any {
	if schemaRef != "" {
		return map[string]any{schemaKeyRef: schemaRef}
	}

	copied := reg.resolve(schema)
	if copied == nil {
		copied = map[string]any{}
	}
	// A reference, composition or const describes its type elsewhere; an enum takes its values' type.
	if defaultType != "" {
		if typ, ok := defaultSchemaType(copied, defaultType); ok {
			copied[schemaKeyType] = typ
		}
	}
	if len(copied) == 0 {
		return nil
	}
	return copied
}

// adoptCanonicalParamNames renames a variant's path parameters to the canonical template's.
func adoptCanonicalParamNames(variant *pathVariant, canonical []string) {
	if len(canonical) != len(variant.ParamNames) {
		return
	}

	renamed := make(map[string]string, len(canonical))
	for i, old := range variant.ParamNames {
		renamed[old] = canonical[i] //nolint:gosec // G602: the guard above makes the two slices the same length
	}

	if len(variant.ParamConstraints) > 0 {
		constraints := make(map[string]string, len(variant.ParamConstraints))
		for name, raw := range variant.ParamConstraints {
			if newName, ok := renamed[name]; ok {
				name = newName
			}
			constraints[name] = raw
		}
		variant.ParamConstraints = constraints
	}

	if len(variant.PathParamAliases) > 0 {
		aliases := make(map[string]string, len(variant.PathParamAliases))
		for raw, emitted := range variant.PathParamAliases {
			if newName, ok := renamed[emitted]; ok {
				emitted = newName
			}
			aliases[raw] = emitted
		}
		variant.PathParamAliases = aliases
	}

	variant.ParamNames = append([]string(nil), canonical...)
}

// remapRouteParameters gives the path parameters of extras the names the path is published with, and leaves out those
// the path does not have. A name the route declares matches as written. One from a model that has no such match matches
// in any case, as it does for the binder.
func remapRouteParameters(extras []RouteParameter, aliases map[string]string, pathParams []string) []RouteParameter {
	if len(extras) == 0 {
		return nil
	}
	out := make([]RouteParameter, 0, len(extras))
	for i := range extras {
		copyExtra := extras[i]
		if copyExtra.In.Normalize() == ParamInPath {
			declared := copyExtra.Name
			if copyExtra.fromModel && (declared == "*" || declared == "+") {
				// The binder reads the first wildcard/plus parameter under the
				// bare alias too; the route only knows it as *1/+1.
				declared += "1"
			}
			if mapped, ok := aliases[declared]; ok {
				copyExtra.Name = mapped
			}
			if !slices.Contains(pathParams, copyExtra.Name) {
				name, ok := publishedInAnyCase(declared, aliases, pathParams)
				if !ok || !copyExtra.fromModel {
					continue
				}
				copyExtra.Name = name
			}
		}
		out = append(out, copyExtra)
	}
	return out
}

// publishedInAnyCase returns the published name of the path parameter called name in any case.
func publishedInAnyCase(name string, aliases map[string]string, pathParams []string) (string, bool) {
	for _, raw := range sortedKeys(aliases) {
		if utils.EqualFold(raw, name) && slices.Contains(pathParams, aliases[raw]) {
			return aliases[raw], true
		}
	}
	return "", false
}

var modelTagByLocation = map[ParamLocation]string{
	ParamInQuery:  fiber.BindSourceQuery,
	ParamInHeader: fiber.BindSourceHeader,
	ParamInCookie: fiber.BindSourceCookie,
	ParamInPath:   fiber.BindSourceURI,
}

func expandParameterModels(models []RouteParameterModel, reg *schemaRegistry) []RouteParameter {
	var params []RouteParameter
	for i := range models {
		model := &models[i]
		if model.Model == nil {
			continue
		}
		t := derefType(reflect.TypeOf(model.Model))
		if t.Kind() != reflect.Struct {
			continue
		}
		// Only the field the binder fills under a name is documented.
		tagKey := modelTagByLocation[model.In]
		var fields []reflect.StructField
		if model.taggedOnly {
			fields = reg.viewFieldsOf(t, newLocationView(t, model.In), tagKey)
			slices.SortStableFunc(fields, func(a, b reflect.StructField) int { return len(a.Index) - len(b.Index) }) // as the view declares them
		} else {
			fields = reg.binderFieldsOf(t, tagKey)
		}
		var own []RouteParameter
		for i := range fields {
			own = appendParameter(own, &fields[i], model.In, nesting{}, reg)
		}
		if model.In == ParamInPath {
			for name := range strings.SplitSeq(model.elsewhere, "/") {
				own = slices.DeleteFunc(own, func(p RouteParameter) bool { return utils.EqualFold(p.Name, name) })
			}
		}
		params = append(params, own...)
	}
	return params
}

// pathHas reports whether the field at path in struct t, or an embedded struct on the way to it, is one that is accepts.
func pathHas(t reflect.Type, path []int, is func(*reflect.StructField) bool) bool {
	for _, index := range path {
		field := derefType(t).Field(index)
		if is(&field) {
			return true
		}
		t = field.Type
	}
	return false
}

func taggedForAnotherLocation(field *reflect.StructField, tagKey string) bool {
	for _, key := range modelTagByLocation {
		if key != tagKey && field.Tag.Get(key) != "" {
			return true
		}
	}
	return false
}

// locationOnlyKey is what the answer of hasLocationOnlyFields depends on: a field tagged both for the body and for
// a parameter is a body field under that body tag, and a parameter-only field under another.
type locationOnlyKey struct {
	t         reflect.Type
	tag       string
	parameter bool // in the content of a parameter, where both are described
}

// hasLocationOnlyFields reports whether the schema of a struct has a field bound only from the query, the path,
// the headers or the cookies, one no decoder can fill (see unfillableEmbed), or one JSON reads in another form than it
// writes (see writeOnlyByteList), which makes it describe a request body differently from a response. Fields the schema leaves out (a "-" tag, an unexported field) and types with a
// schema of their own do not count. A named struct the schema references counts too: its request component differs,
// so the reference to it does. The answer is remembered per registry, by type and body tag.
func (reg *schemaRegistry) hasLocationOnlyFields(t reflect.Type) bool {
	key := locationOnlyKey{t: t, tag: reg.tagKey(), parameter: reg.parameter}
	if answer, known := reg.locationOnly[key]; known {
		return answer
	}
	answer := !hasCustomSchema(t, reg) && locationOnlyIn(t, key.tag, reg, map[reflect.Type]bool{})
	if reg.locationOnly == nil {
		reg.locationOnly = make(map[locationOnlyKey]bool)
	}
	reg.locationOnly[key] = answer
	return answer
}

func locationOnlyIn(t reflect.Type, tagKey string, reg *schemaRegistry, seen map[reflect.Type]bool) bool {
	if t.Kind() != reflect.Struct || seen[t] || t == timeType {
		return false
	}
	seen[t] = true
	for i := range t.NumField() {
		field := t.Field(i)
		if parseJSONTag(&field, tagKey).skip {
			continue
		}
		elem := derefElem(field.Type)
		if !field.IsExported() && (!field.Anonymous || elem.Kind() != reflect.Struct) {
			continue
		}
		if !reg.parameter && !taggedForBody(&field, tagKey) && taggedForAnotherLocation(&field, tagKey) {
			return true
		}
		// The schemas of forms and MessagePack leave these fields out of a response too.
		if unfillableEmbed(&field) && !isBinderTag(tagKey) && tagKey != tagMsgPack &&
			anyField(elem, map[reflect.Type]bool{}, embedsStruct, func(inner *reflect.StructField) bool { return !parseJSONTag(inner, tagKey).skip }) {
			return true
		}
		if tagKey == tagJSON && holdsWriteOnlyByteList(field.Type, reg) {
			return true
		}
		// An embedded or unnamed struct is written into this schema; a named one becomes its own component,
		// whose request variant this schema then references instead.
		if (promotesFields(&field, tagKey) || !hasCustomSchema(elem, reg)) && locationOnlyIn(elem, tagKey, reg, seen) {
			return true
		}
	}
	return false
}

// promotesFields reports whether field embeds a struct whose fields are written into the schema of the outer one, even
// if the embedded struct has a schema of its own.
func promotesFields(field *reflect.StructField, tagKey string) bool {
	tag := parseJSONTag(field, tagKey)
	return embedsStruct(field) && derefType(field.Type) != timeType && tag.name == "" && !tag.skip
}

// holdsWriteOnlyByteList reports whether t is, points to or lists a writeOnlyByteList. A type on the way there whose
// schema does not follow its Go kind hides what it holds.
func holdsWriteOnlyByteList(t reflect.Type, reg *schemaRegistry) bool {
	for range maxPointerDepth {
		if t.Kind() != reflect.Pointer && (hasCustomSchema(t, reg) || marshalsItself(t)) {
			return false
		}
		switch t.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
			if writeOnlyByteList(t) {
				return true
			}
			t = t.Elem()
		default:
			return false
		}
	}
	return false
}

// nesting is the place of a nested field that is a parameter of its own: the names before its own, the struct types on
// the way to it, whether the binder can leave one of them out, and whether one is tagged for the location.
type nesting struct {
	prefix   string
	path     []reflect.Type
	optional bool
	named    bool
}

// appendParameter appends the parameters of one field of a parameter model. That is one parameter, except for a struct
// in a header or a cookie. No style there writes an object the way the binder reads it, so each field of the struct is a
// parameter under its dotted name (filter.min). A map or a list of structs is left out there, as its names depend on
// the value. The path follows the same rules, but has no parameter with a dot, so a struct documents none.
func appendParameter(params []RouteParameter, field *reflect.StructField, in ParamLocation, at nesting, reg *schemaRegistry) []RouteParameter {
	tagKey := modelTagByLocation[in]
	kind := reg.bindKindOf(field.Type)
	t := indirectType(field.Type)
	name := at.prefix + tagName(field, tagKey)
	if (kind == bindObject || kind == bindList) && in != ParamInQuery && !hasCustomSchema(t, reg) {
		if t.Kind() != reflect.Struct || slices.Contains(at.path, t) {
			return params // a recursive struct has no last level
		}
		named := at.named || taggedFor(field, tagKey)
		if !named && !holdsTaggedFor(t, tagKey) {
			return params // part of the body: every field of its tree would be a parameter
		}
		below := nesting{prefix: name + ".", path: append(slices.Clip(at.path), t), optional: at.optional || field.Type.Kind() == reflect.Pointer, named: named}
		for _, inner := range reg.binderFieldsOf(t, tagKey) {
			params = appendParameter(params, &inner, in, below, reg)
		}
		return params
	}

	var schema map[string]any
	reg.withTag(tagKey, func() { schema = typeSchema(field.Type, nil, reg) })
	if schema == nil {
		return params
	}
	applyBinderDefault(field, tagKey, schema)
	applyOpenAPITag(field, schema, reg)
	applyValidateTag(field, schema, tagKey)
	param := RouteParameter{
		Name:      name,
		In:        in,
		Required:  in == ParamInPath || (!at.optional && reg.binderRequires(field, tagKey)),
		fromModel: true,
	}
	if in == ParamInQuery && reg.readsNestedKeys(field.Type) {
		explode := true
		param.Style, param.Explode = styleDeepObject, &explode
	}
	if description, ok := schema["description"].(string); ok {
		param.Description = description
		delete(schema, "description")
	}
	if example, ok := schema["example"]; ok {
		param.Example = example
		delete(schema, "example")
	}
	param.Schema = reg.withRefSiblings(schema)
	return append(params, param)
}

// taggedFor reports whether a field has a name or options for the location of tagKey.
func taggedFor(field *reflect.StructField, tagKey string) bool {
	return field.Tag.Get(tagKey) != "" && bindKey(field, tagKey) != ""
}

// holdsTaggedFor reports whether struct t, or a struct below it, has a field tagged for the location of tagKey.
func holdsTaggedFor(t reflect.Type, tagKey string) bool {
	tagged := func(field *reflect.StructField) bool { return taggedFor(field, tagKey) }
	below := func(field *reflect.StructField) bool {
		return !tagged(field) && indirectType(field.Type).Kind() == reflect.Struct
	}
	return anyField(t, map[reflect.Type]bool{}, below, tagged)
}

// derefElem strips pointers, slices, arrays and maps from a type, down to what a field holds.
func derefElem(t reflect.Type) reflect.Type {
	for range maxPointerDepth {
		switch t.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
			t = t.Elem()
		default:
			return t
		}
	}
	return t
}
