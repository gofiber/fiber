package openapi

import (
	"maps"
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
		switch content := routeMediaTypeContent(extra.Content, reg); {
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

func remapRouteParameters(extras []RouteParameter, aliases map[string]string, pathParams []string) []RouteParameter {
	if len(extras) == 0 {
		return nil
	}
	pathSet := make(map[string]struct{}, len(pathParams))
	for _, name := range pathParams {
		pathSet[name] = struct{}{}
	}
	out := make([]RouteParameter, 0, len(extras))
	for i := range extras {
		copyExtra := extras[i]
		if copyExtra.In.Normalize() == ParamInPath {
			if mapped, ok := aliases[copyExtra.Name]; ok {
				copyExtra.Name = mapped
			}
			if _, ok := pathSet[copyExtra.Name]; !ok {
				continue
			}
		}
		out = append(out, copyExtra)
	}
	return out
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
		if model.taggedOnly {
			// A typed route documents what its binder binds: the fields of the location's view, which leaves out
			// a field two embeds promote at one depth, and of those the ones no openapi:"-" hides.
			if view := newLocationView(t, model.In); view != nil {
				params = appendViewFields(params, t, view, model.In, reg)
			}
			continue
		}
		tagKey := modelTagByLocation[model.In]
		params = appendModelFields(params, t, model.In, tagKey, model.taggedOnly, reg, map[reflect.Type]bool{t: true}, boundFields(t, tagKey))
	}
	return params
}

// hiddenPath reports whether the field at path in struct t, or an embedded struct on the way to it, is tagged
// openapi:"-". The view a typed route binds with keeps such a field, as a hidden field is still bound.
func hiddenPath(t reflect.Type, path []int) bool {
	for _, index := range path {
		field := derefType(t).Field(index)
		if hiddenField(&field) {
			return true
		}
		t = field.Type
	}
	return false
}

// appendViewFields appends the parameters of the view a typed route binds location in of struct t with. The view
// is one flat struct whose decoder fills, of its fields with one key by bindKey, the first, the shallowest of them in
// t: a later field of that key is filled by none, so none documents it, and nothing does when the first is hidden.
func appendViewFields(params []RouteParameter, t reflect.Type, view *sourceView, in ParamLocation, reg *schemaRegistry) []RouteParameter {
	tagKey := modelTagByLocation[in]
	keys := make(map[string]bool, len(view.paths))
	for _, path := range view.paths {
		field := t.FieldByIndex(path)
		key := bindKey(&field, tagKey)
		if keys[key] {
			continue
		}
		keys[key] = true
		if hiddenPath(t, path) {
			continue
		}
		if param, ok := modelParameter(&field, in, tagKey, true, reg); ok {
			params = append(params, param)
		}
	}
	return params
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
	t   reflect.Type
	tag string
}

// hasLocationOnlyFields reports whether the schema of a struct has a field bound only from the query, the path,
// the headers or the cookies, which makes it describe a request body differently from a response. Fields the
// schema leaves out (a "-" tag, an unexported field) and types with a schema of their own do not count. A named
// struct the schema references counts too: its request component differs, so the reference to it does. The answer
// is remembered per registry, by type and body tag.
func (reg *schemaRegistry) hasLocationOnlyFields(t reflect.Type) bool {
	key := locationOnlyKey{t: t, tag: reg.tagKey()}
	if answer, known := reg.locationOnly[key]; known {
		return answer
	}
	answer := locationOnlyIn(t, key.tag, reg, map[reflect.Type]bool{})
	if reg.locationOnly == nil {
		reg.locationOnly = make(map[locationOnlyKey]bool)
	}
	reg.locationOnly[key] = answer
	return answer
}

func locationOnlyIn(t reflect.Type, tagKey string, reg *schemaRegistry, seen map[reflect.Type]bool) bool {
	if t.Kind() != reflect.Struct || seen[t] || t == timeType || hasCustomSchema(t, reg) {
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
		if field.Tag.Get(tagKey) == "" && taggedForAnotherLocation(&field, tagKey) {
			return true
		}
		// An embedded or unnamed struct is written into this schema; a named one becomes its own component,
		// whose request variant this schema then references instead.
		if locationOnlyIn(elem, tagKey, reg, seen) {
			return true
		}
	}
	return false
}

// appendModelFields appends the parameters of struct t for location in. A field whose tag has options only
// (`query:",required"`) is one under its Go name, and so is an untagged field, unless it is tagged for another
// location or taggedOnly is set. Only the field bound maps its key to, by bindKey, is documented: another field of
// the key is one the binder does not fill.
func appendModelFields(params []RouteParameter, t reflect.Type, in ParamLocation, tagKey string, taggedOnly bool, reg *schemaRegistry, expanded map[reflect.Type]bool, bound map[string]fieldID) []RouteParameter { //nolint:revive // flag-parameter: taggedOnly is a property of the model, not control flow
	for i := range t.NumField() {
		field := t.Field(i)
		name, _, _ := utils.CutByte(field.Tag.Get(tagKey), ',')
		if name == "-" || hiddenField(&field) {
			continue
		}

		fieldType := derefType(field.Type)
		if field.Anonymous && fieldType.Kind() == reflect.Struct && fieldType != timeType && name == "" {
			if !expanded[fieldType] {
				expanded[fieldType] = true
				params = appendModelFields(params, fieldType, in, tagKey, taggedOnly, reg, expanded, bound)
			}
			continue
		}
		if bound[bindKey(&field, tagKey)] != (fieldID{t: t, index: i}) {
			continue // the binder fills another field of the key, or none
		}
		if param, ok := modelParameter(&field, in, tagKey, taggedOnly, reg); ok {
			params = append(params, param)
		}
	}
	return params
}

// bindKey is the key the parameter binder of tagKey finds a field by: its tag name, else its Go name, in lower case,
// as the binder matches a key in any case, except a cookie's tag name, which the cookie binder matches as written;
// "" for a field tagged "-", which the binder does not see.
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
// boundFields keeps one only when a single path reaches it, so the id is the same whichever path the walk of
// appendModelFields reaches the field by.
type fieldID struct {
	t     reflect.Type
	index int
}

// boundFields are, for each key the parameter binder of tagKey finds in struct t, the field it fills under that key,
// as the binders' decoder resolves keys: a struct's own field takes its key, the first of its own fields with the key;
// a key no own field has goes to the one embedded struct that promotes it, and to none when two of its embedded
// structs promote it, at any depth, so a struct embedded twice promotes nothing. The field it maps a key to can be
// hidden by openapi:"-". Only the embedded structs the tag gives no name are walked; a field tagged "-", which the
// binder does not see, and an unexported field that embeds nothing, which no parameter documents, are skipped. This
// is an approximation: a field of a type the binder leaves out, such as a func, still takes its key here.
func boundFields(t reflect.Type, tagKey string) map[string]fieldID {
	return structBoundFields(t, tagKey, map[reflect.Type]bool{t: true})
}

// structBoundFields is boundFields for struct t, reached by a path through the types in path, which an embedded
// struct leading back to one of them is not walked again for.
func structBoundFields(t reflect.Type, tagKey string, path map[reflect.Type]bool) map[string]fieldID {
	own := map[string]fieldID{}
	var promoted []map[string]fieldID // the keys each embedded struct promotes, and their fields
	for i := range t.NumField() {
		field := t.Field(i)
		name, _, _ := utils.CutByte(field.Tag.Get(tagKey), ',')
		if name == "-" || (!field.IsExported() && !field.Anonymous) {
			continue
		}
		fieldType := derefType(field.Type)
		if field.Anonymous && fieldType.Kind() == reflect.Struct && fieldType != timeType && name == "" {
			if !path[fieldType] {
				path[fieldType] = true
				promoted = append(promoted, structBoundFields(fieldType, tagKey, path))
				delete(path, fieldType)
			}
			continue
		}
		if key := bindKey(&field, tagKey); own[key] == (fieldID{}) {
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

// modelParameter documents a field of a parameter model as a parameter; false for a field that is none.
func modelParameter(field *reflect.StructField, in ParamLocation, tagKey string, taggedOnly bool, reg *schemaRegistry) (RouteParameter, bool) { //nolint:revive // flag-parameter: taggedOnly is a property of the model
	if !field.IsExported() || hiddenField(field) {
		return RouteParameter{}, false
	}
	name, _, _ := utils.CutByte(field.Tag.Get(tagKey), ',')
	if name == "-" {
		return RouteParameter{}, false
	}
	if name == "" {
		// A tag with options only, such as `query:",required"`, binds the field under its Go name.
		if field.Tag.Get(tagKey) == "" && (taggedOnly || taggedForAnotherLocation(field, tagKey)) {
			return RouteParameter{}, false
		}
		name = field.Name
	}

	schema := typeSchema(field.Type, nil, reg)
	if schema == nil {
		return RouteParameter{}, false
	}
	applyOpenAPITag(field, schema)
	required := applyValidateTag(field, schema)
	// The binder rejects a request that lacks a field whose location tag carries the required option.
	_, options, _ := utils.CutByte(field.Tag.Get(tagKey), ',')
	for option := range strings.SplitSeq(options, ",") {
		required = required || option == schemaKeyRequired
	}

	param := RouteParameter{
		Name:     name,
		In:       in,
		Schema:   schema,
		Required: required || in == ParamInPath,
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
	return param, true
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
