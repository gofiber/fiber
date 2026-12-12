package openapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/mail"
	"net/netip"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

// validationVersion is the OpenAPI version the schemas a request is validated against are written for: its JSON
// Schema dialect has every keyword the middleware generates, the conditional rules included.
const validationVersion = "3.1.0"

// WithSchemaValidation makes a typed route validate each request against the schemas it documents, before the
// request is bound: the value of each parameter its request type declares, and a JSON body. A request that breaks
// them is answered with 400, each failure listed under "errors" (see [ValidationError]), so the document and what
// the route accepts cannot drift apart. The app's StructValidator, when set, still runs after binding.
//
// The schemas are built when the route is registered, with the same reflection that documents it, in the JSON
// Schema dialect of OpenAPI 3.1. What a schema says is what is enforced: a field without omitempty is required, a
// null is rejected for a field that is not a pointer, and a validate rule the reflection does not map (see the
// middleware's documentation) is not checked, which a StructValidator still can. It does not see what is added to
// the route's documentation after Typed returns, the parameters of Config.Defaults, Config.PathItems or recognized
// middleware, or Config.TypeSchemas (a SchemaProvider on the type is seen).
//
// A body is matched by its exact keys, unlike encoding/json, which also binds a key that differs only in case. A
// route with a JSON body answers 415 to a body of another media type. Typed panics on a route whose body is bound
// from a form or XML, and on a pattern Go's regexp package cannot compile.
func WithSchemaValidation() TypedOption {
	return func(c *typedConfig) { c.schemaValidation = true }
}

// requestSchema is what a typed route's requests are validated against.
type requestSchema struct {
	checker *schemaChecker
	body    map[string]any // the JSON body's schema, or nil for a route without one
	params  []parameter
	// bodyRequired reports whether the body is documented as required.
	bodyRequired bool
}

// newRequestSchema builds the schemas of a typed route's request as the document does: the body through the
// request body a Typed route documents, and the parameters through the parameter models it adds.
func newRequestSchema(reqType reflect.Type, method, path string, strictBody bool, bodyTag string) *requestSchema {
	owner := method + " " + path
	t := derefType(reqType)
	hasBody := t.Kind() == reflect.Struct && hasBodyFields(t) && !isBodylessMethod(method)
	if hasBody && bodyTag != tagJSON {
		panic("openapi: WithSchemaValidation validates a JSON body, and " + owner + " binds its body from a form or XML")
	}
	reg := newSchemaRegistry(&Config{}, newDialect(validationVersion))
	rs := &requestSchema{}
	if t.Kind() != reflect.Struct {
		rs.checker = newSchemaChecker(owner, nil)
		return rs
	}
	model := reflect.New(t).Interface()
	var schemas []map[string]any
	if hasBody {
		op := &Operation{}
		docAccepts(model, fiber.MIMEApplicationJSON)(op)
		reg.request, reg.strict = true, strictBody
		body := buildRequestBody(op.RequestBody, fiber.MIMEApplicationJSON, reg)
		reg.request, reg.strict = false, false
		if body != nil {
			if schema, ok := body.Content[fiber.MIMEApplicationJSON]["schema"].(map[string]any); ok {
				rs.body, rs.bodyRequired = schema, body.Required
				schemas = append(schemas, schema)
			}
		}
	}
	var models []RouteParameterModel
	for _, location := range typedLocations {
		if hasTaggedField(t, modelTagByLocation[location]) {
			models = append(models, RouteParameterModel{In: location, Model: model, taggedOnly: true})
		}
	}
	for _, param := range mergeRouteParameters(nil, map[parameterKey]int{}, expandParameterModels(models, reg), reg) {
		if param.Schema == nil {
			continue // described by content, which a parameter of a typed route never is
		}
		rs.params = append(rs.params, param)
		schemas = append(schemas, param.Schema)
	}
	rs.checker = newSchemaChecker(owner, reg.schemas, schemas...)
	return rs
}

// validate checks the parameters and the body of c, answering 400 with every failure, or 415 for a body that is
// not JSON.
func (rs *requestSchema) validate(c fiber.Ctx) error {
	state := checkState{limit: maxSchemaErrors}
	for i := range rs.params {
		rs.checkParam(c, &rs.params[i], &state)
	}
	if rs.body != nil {
		if err := rs.checkBody(c, &state); err != nil {
			return err
		}
	}
	if len(state.errs) == 0 {
		return nil
	}
	return &ValidationError{
		badRequest: fiber.NewError(fiber.StatusBadRequest, "Bad request: the request does not match its schema"),
		Fields:     state.errs,
	}
}

// checkParam checks the value of a parameter, read as the binder reads it.
func (rs *requestSchema) checkParam(c fiber.Ctx, param *parameter, state *checkState) {
	state.in = string(param.In)
	if primaryType(rs.checker.deref(param.Schema)) == schemaTypeObject {
		// The binder fills an object from nested keys (filter[name], filter.name), which are not checked; a
		// required one is present when any of them is sent.
		if param.Required && !hasNestedQueryKeys(c, param) {
			state.fail(param.Name, schemaKeyRequired, "", "is required")
		}
		return
	}
	raw := paramValues(c, param)
	if raw == nil {
		// The router answers a request without a path parameter of the route, and one the route does not carry
		// is no parameter of it.
		if param.Required && param.In != ParamInPath {
			state.fail(param.Name, schemaKeyRequired, "", "is required")
		}
		return
	}
	value, checkable := rs.paramValue(raw, param.Schema, c.App().Config().EnableSplittingOnParsers)
	if checkable {
		rs.checker.check(param.Schema, value, param.Name, state, 0)
	}
}

// hasNestedQueryKeys reports whether the request sends a key the binder fills an object parameter from: its name, or
// its name followed by "[" or ".", case-insensitively.
func hasNestedQueryKeys(c fiber.Ctx, param *parameter) bool {
	if param.In != ParamInQuery {
		return paramValues(c, param) != nil
	}
	for key := range c.RequestCtx().QueryArgs().All() {
		name, wellFormed := bracketKey(utils.UnsafeString(key))
		if cut := strings.IndexByte(name, '.'); cut > 0 {
			name = name[:cut]
		}
		if wellFormed && utils.EqualFold(name, param.Name) {
			return true
		}
	}
	return false
}

// paramValues returns the raw values of a parameter, or nil when the request does not send it. A query parameter is
// matched as the binder matches it: case-insensitively, its key read by bracketKey, so ids[] and i[]ds are ids too.
// The binder groups the values by the exact spelling of their key once read so, in the order each spelling first
// appears, and the group it reads last replaces the others: for ?page=1&Page=2&page=3 it binds 2, from Page's group.
func paramValues(c fiber.Ctx, param *parameter) []string {
	switch param.In {
	case ParamInPath:
		if value := c.Params(param.Name); value != "" {
			return []string{value}
		}
	case ParamInQuery:
		var (
			groups [][]string
			index  map[string]int
		)
		for key, value := range c.RequestCtx().QueryArgs().All() {
			name, wellFormed := bracketKey(utils.UnsafeString(key))
			if !wellFormed || !utils.EqualFold(name, param.Name) {
				continue
			}
			if index == nil {
				index = map[string]int{}
			}
			i, seen := index[name]
			if !seen {
				i = len(groups)
				index[strings.Clone(name)] = i
				groups = append(groups, nil)
			}
			groups[i] = append(groups[i], string(value))
		}
		if len(groups) == 0 {
			return nil
		}
		return groups[len(groups)-1]
	case ParamInHeader:
		if isReservedHeader(param.Name) {
			return nil
		}
		var values []string
		for _, value := range c.Request().Header.PeekAll(param.Name) {
			values = append(values, string(value))
		}
		return values
	case ParamInCookie:
		if value := c.Request().Header.Cookie(param.Name); value != nil {
			return []string{string(value)}
		}
	default:
	}
	return nil
}

// paramValue converts the raw values of a parameter to the JSON value its schema describes: a number or a boolean
// that parses as the binder parses it, and a string otherwise, which then fails the type of a schema that is not
// one. A list holds every value, split at commas as the binder splits them: always for items that are not strings,
// and for strings when the app enables splitting. checkable is false for an object, which the binder fills from
// nested keys.
func (rs *requestSchema) paramValue(raw []string, schema map[string]any, splitStrings bool) (value any, checkable bool) { //nolint:nonamedreturns // the value and whether to check it read better named
	resolved := rs.checker.deref(schema)
	switch primaryType(resolved) {
	case schemaTypeObject:
		return nil, false
	case schemaTypeArray:
		items, _ := resolved[schemaKeyItems].(map[string]any) //nolint:errcheck // no items leaves strings
		itemType := primaryType(rs.checker.deref(items))
		split := splitStrings || (itemType != schemaTypeString && itemType != "")
		var list []any
		for _, entry := range raw {
			if !split {
				list = append(list, scalarParam(entry, itemType))
				continue
			}
			for part := range strings.SplitSeq(entry, ",") {
				list = append(list, scalarParam(part, itemType))
			}
		}
		return list, true
	default:
		// The binder keeps the last of several values for a scalar.
		return scalarParam(raw[len(raw)-1], primaryType(resolved)), true
	}
}

// primaryType is the type of a schema other than null, or "" when it names none.
func primaryType(schema map[string]any) string {
	for _, name := range typeNames(schema[schemaKeyType]) {
		if name != schemaTypeNull {
			return name
		}
	}
	return ""
}

// scalarParam converts one raw value to a JSON value of the type, keeping the string when it does not parse.
func scalarParam(raw, typeName string) any {
	switch typeName {
	case schemaTypeInteger:
		if integerPattern.MatchString(raw) {
			return json.Number(strings.TrimPrefix(raw, "+")) // the binder reads +2 as 2; JSON has no leading +
		}
	case schemaTypeNumber:
		if _, err := strconv.ParseFloat(raw, 64); err == nil && !strings.ContainsAny(raw, "xXpPiInN_") {
			return json.Number(strings.TrimPrefix(raw, "+"))
		}
	case schemaTypeBoolean:
		if parsed, err := strconv.ParseBool(raw); err == nil {
			return parsed
		}
	default:
	}
	return raw
}

// checkBody checks a JSON body against its schema, answering 415 for a body of another media type.
func (rs *requestSchema) checkBody(c fiber.Ctx, state *checkState) error {
	state.in = locationBody
	present, err := hasRequestBody(c)
	if err != nil {
		return err
	}
	if !present {
		if rs.bodyRequired {
			state.fail("", schemaKeyRequired, "", "a body is required")
		}
		return nil
	}
	body, err := readJSONBody(c)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var value any
	if err := decodeOneJSON(decoder, &value); err != nil {
		return typedBadRequest(err)
	}
	rs.checker.check(rs.body, value, "", state, 0)
	return nil
}

// The limits of a schema check, so that a large invalid request cannot make an equally large answer or a deep
// one exhaust the stack.
const (
	maxSchemaErrors = 32
	maxSchemaDepth  = 64
)

var (
	uuidPattern     = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	hostnamePattern = regexp.MustCompile(`^(?i:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)(?:\.(?i:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?))*$`)
	integerPattern  = regexp.MustCompile(`^[+-]?\d+$`)
)

// schemaChecker checks JSON values against the schemas the middleware generates: the keywords its reflector
// writes, with references into the components it registered. A keyword or format it does not know is ignored.
type schemaChecker struct {
	components map[string]map[string]any
	patterns   map[string]*regexp.Regexp
	// literals are the enum and const of each schema node, keyed by the node's map, as the JSON they encode to:
	// worked out at registration, so a request never encodes them.
	literals map[uintptr]schemaLiterals
}

// schemaLiterals are the enum and const of a schema node as plain JSON values (jsonLiteral).
type schemaLiterals struct {
	constant any
	enum     []any
	hasEnum  bool
	hasConst bool
}

// literalsOf reads the enum and const of schema as plain JSON values.
func literalsOf(schema map[string]any) schemaLiterals {
	var out schemaLiterals
	if enum, ok := listOf(schema[schemaKeyEnum]); ok {
		out.enum, out.hasEnum = make([]any, len(enum)), true
		for i := range enum {
			out.enum[i] = jsonLiteral(enum[i])
		}
	}
	if constant, ok := schema[schemaKeyConst]; ok {
		out.constant, out.hasConst = jsonLiteral(constant), true
	}
	return out
}

// jsonLiteral is v as the JSON it encodes to, decoded back into plain values (json.Number for numbers): a []byte
// is its base64 text, a named string its string, and a type with its own MarshalJSON what that writes. A value
// that does not encode is kept as it is, and matches no request value but itself.
func jsonLiteral(v any) any {
	switch v.(type) {
	case nil, bool, string, json.Number, float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return v
	}
	data, err := json.Marshal(v)
	if err != nil {
		return v
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var out any
	if err := decoder.Decode(&out); err != nil {
		return v
	}
	return out
}

// newSchemaChecker prepares the checking of values against schemas that reference components, compiling every
// pattern they hold. It panics on a pattern Go's regexp package cannot compile, naming owner.
func newSchemaChecker(owner string, components map[string]map[string]any, schemas ...map[string]any) *schemaChecker {
	c := &schemaChecker{components: components, patterns: map[string]*regexp.Regexp{}, literals: map[uintptr]schemaLiterals{}}
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		node, ok := v.(map[string]any)
		if !ok || depth > maxSchemaDepth {
			return // a Boolean schema, or a value that is no schema
		}
		for _, key := range [...]string{schemaKeyMinimum, schemaKeyMaximum, "exclusiveMinimum", "exclusiveMaximum", "multipleOf"} {
			// A bound the checker cannot hold exactly would be skipped on every request; a 3.0 exclusive bound is a
			// Boolean, not a number.
			if raw, found := node[key]; found {
				if _, flag := raw.(bool); flag {
					continue
				}
				if _, known := schemaDecimal(raw); !known {
					panic(fmt.Sprintf("openapi: WithSchemaValidation on %s cannot hold the %s %v exactly", owner, key, raw))
				}
			}
		}
		_, enum := node[schemaKeyEnum]
		if _, constant := node[schemaKeyConst]; enum || constant {
			c.literals[reflect.ValueOf(node).Pointer()] = literalsOf(node)
		}
		if pattern, ok := node["pattern"].(string); ok {
			if _, known := c.patterns[pattern]; !known {
				compiled, err := regexp.Compile(pattern)
				if err != nil {
					panic(fmt.Sprintf("openapi: WithSchemaValidation on %s cannot compile the pattern %q: %v", owner, pattern, err))
				}
				c.patterns[pattern] = compiled
			}
		}
		// Only the keywords that hold subschemas: an example or a default can hold a "pattern" key that is data.
		for _, key := range [...]string{schemaKeyItems, schemaKeyAdditional, schemaKeyNot, "if", schemaKeyThen, schemaKeyElse, ruleContains, "propertyNames"} {
			walk(node[key], depth+1)
		}
		for _, key := range [...]string{schemaKeyAllOf, schemaKeyAnyOf, schemaKeyOneOf, "prefixItems"} {
			if list, ok := node[key].([]any); ok {
				for _, sub := range list {
					walk(sub, depth+1)
				}
			}
		}
		for _, key := range [...]string{schemaKeyProperties, "patternProperties", "$defs", "definitions", "dependentSchemas"} {
			if subs, ok := node[key].(map[string]any); ok {
				for _, sub := range subs {
					walk(sub, depth+1)
				}
			}
		}
	}
	for _, schema := range schemas {
		walk(schema, 0)
	}
	for _, schema := range components {
		walk(schema, 0)
	}
	return c
}

// checkState collects the errors of a check, where the values are read from.
type checkState struct {
	in   string
	errs []FieldError
	// limit stops the check at that many errors; a branch that only needs to know whether it passes uses 1.
	limit int
}

func (s *checkState) full() bool { return len(s.errs) >= s.limit }

func (s *checkState) fail(path, rule, param, detail string) {
	if !s.full() {
		s.errs = append(s.errs, FieldError{Field: path, In: s.in, Rule: rule, Param: param, Detail: detail})
	}
}

// valid reports whether value passes schema, without recording why not, for the branches of if, not, anyOf and oneOf.
func (c *schemaChecker) valid(schema map[string]any, value any, depth int) bool {
	scratch := checkState{limit: 1}
	c.check(schema, value, "", &scratch, depth)
	return len(scratch.errs) == 0
}

// validSub reports whether value matches a subschema, which JSON Schema allows to be a Boolean: true matches every
// value and false none. Anything else is no schema and constrains nothing.
func (c *schemaChecker) validSub(sub, value any, depth int) bool {
	switch schema := sub.(type) {
	case bool:
		return schema
	case map[string]any:
		return c.valid(schema, value, depth)
	default:
		return true
	}
}

// checkSub checks value against a subschema, recording its errors: a false subschema rejects every value.
func (c *schemaChecker) checkSub(sub, value any, path string, s *checkState, depth int) {
	switch schema := sub.(type) {
	case bool:
		if !schema {
			s.fail(path, "false", "", "is not allowed")
		}
	case map[string]any:
		c.check(schema, value, path, s, depth)
	default:
	}
}

// deref follows the references of a schema to the one that holds its keywords.
func (c *schemaChecker) deref(schema map[string]any) map[string]any {
	for range maxSchemaDepth {
		ref, ok := schema[schemaKeyRef].(string)
		if !ok {
			return schema
		}
		target, found := c.components[strings.TrimPrefix(ref, componentsSchemasRef)]
		if !found {
			return schema
		}
		schema = target
	}
	return schema
}

// check records in s each way value breaks schema, under path.
func (c *schemaChecker) check(schema map[string]any, value any, path string, s *checkState, depth int) {
	if schema == nil || s.full() {
		return
	}
	if depth > maxSchemaDepth {
		// Deeper than any schema of the middleware nests: what lies below is not checked, so it is not accepted.
		s.fail(path, "depth", strconv.Itoa(maxSchemaDepth), "is nested too deeply")
		return
	}
	if ref, ok := schema[schemaKeyRef].(string); ok {
		if target, found := c.components[strings.TrimPrefix(ref, componentsSchemasRef)]; found {
			c.check(target, value, path, s, depth+1)
		}
	}
	if !c.checkType(schema, value, path, s) {
		return
	}
	// A null that passed the type still meets enum, const and the composition keywords: a schema without a type
	// accepts null only as far as they allow.
	c.checkValues(schema, value, path, s)
	switch v := value.(type) {
	case json.Number:
		c.checkNumber(schema, v, path, s)
	case string:
		c.checkString(schema, v, path, s)
	case []any:
		c.checkArray(schema, v, path, s, depth)
	case map[string]any:
		c.checkObject(schema, v, path, s, depth)
	}
	c.checkComposition(schema, value, path, s, depth)
}

// checkType reports whether value has a type the schema allows, recording when it has not.
func (*schemaChecker) checkType(schema map[string]any, value any, path string, s *checkState) bool {
	types := typeNames(schema[schemaKeyType])
	if value == nil {
		if nullable, ok := schema["nullable"].(bool); ok && nullable {
			return true
		}
	}
	if len(types) == 0 || slices.ContainsFunc(types, func(name string) bool { return hasJSONType(value, name) }) {
		return true
	}
	allowed := slices.DeleteFunc(slices.Clone(types), func(name string) bool { return name == schemaTypeNull })
	switch {
	case value == nil:
		s.fail(path, schemaKeyType, strings.Join(types, ","), "must not be null")
	case len(allowed) == 1:
		s.fail(path, schemaKeyType, allowed[0], "must be "+article(allowed[0])+" "+allowed[0])
	default:
		s.fail(path, schemaKeyType, strings.Join(allowed, ","), "must be one of the types "+strings.Join(allowed, ", "))
	}
	return false
}

// typeNames reads a type keyword: one name, or a list of them as []any or []string.
func typeNames(v any) []string {
	switch t := v.(type) {
	case string:
		return []string{t}
	default:
		return stringList(t)
	}
}

func article(typeName string) string {
	if typeName == schemaTypeInteger || typeName == schemaTypeObject || typeName == schemaTypeArray {
		return "an"
	}
	return "a"
}

// hasJSONType reports whether a decoded JSON value has a JSON Schema type.
func hasJSONType(value any, name string) bool {
	switch v := value.(type) {
	case nil:
		return name == schemaTypeNull
	case bool:
		return name == schemaTypeBoolean
	case json.Number:
		if name == schemaTypeNumber {
			return true
		}
		if name != schemaTypeInteger {
			return false
		}
		d, ok := parseDecimal(string(v))
		return ok && d.isInt()
	case string:
		return name == schemaTypeString
	case []any:
		return name == schemaTypeArray
	case map[string]any:
		return name == schemaTypeObject
	default:
		return false
	}
}

// checkValues checks enum and const, compared as the JSON their literals encode to.
func (c *schemaChecker) checkValues(schema map[string]any, value any, path string, s *checkState) {
	literals, prepared := c.literals[reflect.ValueOf(schema).Pointer()]
	if !prepared {
		literals = literalsOf(schema) // a node the registration walk did not reach
	}
	if literals.hasEnum && !slices.ContainsFunc(literals.enum, func(allowed any) bool { return jsonEqual(allowed, value) }) {
		names := make([]string, len(literals.enum))
		for i, allowed := range literals.enum {
			names[i] = displayValue(allowed)
		}
		s.fail(path, schemaKeyEnum, strings.Join(names, ","), "must be one of: "+strings.Join(names, ", "))
	}
	if literals.hasConst && !jsonEqual(literals.constant, value) {
		s.fail(path, schemaKeyConst, displayValue(literals.constant), "must be "+displayValue(literals.constant))
	}
}

// canonicalJSON is a key that two decoded JSON values share exactly when JSON Schema calls them equal: numbers by
// value (1 and 1.0 alike), strings apart from numbers, objects whatever their key order.
func canonicalJSON(v any) string {
	return string(appendCanonical(nil, v))
}

func appendCanonical(dst []byte, v any) []byte {
	switch value := v.(type) {
	case nil:
		return append(dst, "null"...)
	case bool:
		return strconv.AppendBool(dst, value)
	case json.Number:
		// The compact form: 1, 1.0 and 10e-1 share a key, and 1e1000000 stays a few bytes long.
		if d, ok := parseDecimal(string(value)); ok {
			return d.appendKey(append(dst, 'n'))
		}
		return append(append(dst, 'N'), value...)
	case string:
		return strconv.AppendQuote(append(dst, 's'), value)
	case []any:
		dst = append(dst, '[')
		for _, item := range value {
			dst = append(appendCanonical(dst, item), ',')
		}
		return append(dst, ']')
	case map[string]any:
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		dst = append(dst, '{')
		for _, key := range keys {
			dst = append(strconv.AppendQuote(dst, key), ':')
			dst = append(appendCanonical(dst, value[key]), ',')
		}
		return append(dst, '}')
	default:
		return fmt.Appendf(dst, "?%v", value)
	}
}

// displayValue writes a value of a schema for a message: null as null, the rest as fmt prints it.
func displayValue(v any) string {
	if v == nil {
		return schemaTypeNull
	}
	return fmt.Sprint(v)
}

// jsonEqual compares a schema literal, as jsonLiteral reads it (Go numbers too), with a decoded JSON value.
func jsonEqual(schemaValue, value any) bool {
	if number, ok := value.(json.Number); ok {
		want, known := schemaDecimal(schemaValue)
		got, valid := parseDecimal(string(number))
		return known && valid && want.cmp(got) == 0
	}
	switch v := value.(type) {
	case []any:
		list, ok := schemaValue.([]any)
		if !ok || len(list) != len(v) {
			return false
		}
		for i := range list {
			if !jsonEqual(list[i], v[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		object, ok := schemaValue.(map[string]any)
		if !ok || len(object) != len(v) {
			return false
		}
		for key, item := range object {
			if other, found := v[key]; !found || !jsonEqual(item, other) {
				return false
			}
		}
		return true
	default:
		return schemaValue == value
	}
}

// maxDecimalExponentDigits bounds the exponent of a request number; a longer one is rejected, not computed with.
const maxDecimalExponentDigits = 15

// jsonDecimal is a JSON number as digits × 10^exp, its digits without leading or trailing zeros ("" for zero). It
// compares and tests numbers exactly without expanding them: 1e1000000 is the digit 1 and an exponent.
type jsonDecimal struct {
	digits string
	exp    int64
	neg    bool
}

// parseDecimal reads a number in JSON syntax; false for another syntax or, unless the number is zero, an exponent of
// more than maxDecimalExponentDigits digits.
func parseDecimal(text string) (jsonDecimal, bool) {
	var d jsonDecimal
	if strings.HasPrefix(text, "-") {
		d.neg, text = true, text[1:]
	}
	mantissa, exponent, hasExponent := strings.Cut(strings.ReplaceAll(text, "E", "e"), "e")
	whole, fraction, _ := strings.Cut(mantissa, ".")
	if whole == "" || strings.Trim(whole, "0123456789") != "" || strings.Trim(fraction, "0123456789") != "" {
		return jsonDecimal{}, false
	}
	if hasExponent {
		digits := strings.TrimLeft(strings.TrimPrefix(strings.TrimPrefix(exponent, "+"), "-"), "0")
		if strings.TrimLeft(exponent, "+-") == "" || strings.Trim(digits, "0123456789") != "" {
			return jsonDecimal{}, false
		}
		if strings.Trim(whole+fraction, "0") == "" {
			return jsonDecimal{}, true // zero, whatever its exponent
		}
		if len(digits) > maxDecimalExponentDigits {
			return jsonDecimal{}, false
		}
		if digits != "" {
			n, err := strconv.ParseInt(digits, 10, 64)
			if err != nil {
				return jsonDecimal{}, false
			}
			d.exp = n
			if strings.HasPrefix(exponent, "-") {
				d.exp = -n
			}
		}
	}
	d.digits = strings.TrimLeft(whole+fraction, "0")
	d.exp -= int64(len(fraction))
	trimmed := strings.TrimRight(d.digits, "0")
	d.exp += int64(len(d.digits) - len(trimmed))
	d.digits = trimmed
	if d.digits == "" {
		return jsonDecimal{}, true // zero, whatever its sign
	}
	return d, true
}

// schemaDecimal reads a number a schema holds, as numberRat does, straight into the compact form: a json.Number
// such as 1e-100000 is not expanded. A float is read from its shortest decimal form, so the bound 0.1 is exactly 1/10.
func schemaDecimal(v any) (jsonDecimal, bool) {
	switch n := v.(type) {
	case json.Number:
		return parseDecimal(string(n))
	case float64:
		return floatDecimal(n, 64)
	case float32:
		return floatDecimal(float64(n), 32)
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return parseDecimal(strconv.FormatInt(rv.Int(), 10))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return parseDecimal(strconv.FormatUint(rv.Uint(), 10))
	case reflect.Float32, reflect.Float64:
		return floatDecimal(rv.Float(), rv.Type().Bits())
	default:
		return jsonDecimal{}, false
	}
}

// floatDecimal is the shortest decimal that reads back as f; false for NaN and the infinities.
func floatDecimal(f float64, bits int) (jsonDecimal, bool) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return jsonDecimal{}, false
	}
	return parseDecimal(strconv.FormatFloat(f, 'g', -1, bits))
}

// shownNumber writes a number a schema holds for a message, only once a check failed against it.
func shownNumber(v any) string {
	if r, ok := numberRat(v); ok {
		return r.RatString()
	}
	return fmt.Sprint(v)
}

func (d jsonDecimal) sign() int {
	switch {
	case d.digits == "":
		return 0
	case d.neg:
		return -1
	default:
		return 1
	}
}

// cmp compares two decimals: -1, 0 or 1.
func (d jsonDecimal) cmp(o jsonDecimal) int {
	if a, b := d.sign(), o.sign(); a != b || a == 0 {
		return cmpInt(a, b)
	}
	// Same sign: compare the magnitudes by the position of the first digit, then digit by digit.
	magnitude := cmpInt64(int64(len(d.digits))+d.exp, int64(len(o.digits))+o.exp)
	if magnitude == 0 {
		magnitude = strings.Compare(d.digits, o.digits)
	}
	if d.neg {
		return -magnitude
	}
	return magnitude
}

func cmpInt(a, b int) int { return cmpInt64(int64(a), int64(b)) }

func cmpInt64(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func (d jsonDecimal) isInt() bool { return d.digits == "" || d.exp >= 0 }

// multipleOf reports whether d is an integer multiple of the non-zero m. With d = a × 10^p and m = b × 10^q, a and b
// without trailing zeros: for p < q, a would need a factor 10; else a × 10^(p-q) mod b is computed by modular
// exponentiation, so a large p costs its logarithm.
func (d jsonDecimal) multipleOf(m jsonDecimal) bool {
	if d.digits == "" {
		return true
	}
	if d.exp < m.exp {
		return false
	}
	a, okA := new(big.Int).SetString(d.digits, 10)
	b, okB := new(big.Int).SetString(m.digits, 10)
	if !okA || !okB {
		return false
	}
	power := new(big.Int).Exp(big.NewInt(10), big.NewInt(d.exp-m.exp), b)
	a.Mod(a, b).Mul(a, power).Mod(a, b)
	return a.Sign() == 0
}

// appendKey writes the decimal in a form two equal numbers share.
func (d jsonDecimal) appendKey(dst []byte) []byte {
	if d.neg {
		dst = append(dst, '-')
	}
	dst = append(append(dst, d.digits...), 'e')
	return strconv.AppendInt(dst, d.exp, 10)
}

// numberRat reads a number a schema holds, of any Go numeric type, or a json.Number; a string is no number. A float
// is read from its shortest decimal form, the one the document publishes, so the bound 0.1 is exactly 1/10.
func numberRat(v any) (*big.Rat, bool) {
	switch n := v.(type) {
	case json.Number:
		return new(big.Rat).SetString(string(n))
	case float64:
		return finiteRat(n, 64)
	case float32:
		return finiteRat(float64(n), 32)
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return new(big.Rat).SetInt64(rv.Int()), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return new(big.Rat).SetUint64(rv.Uint()), true
	case reflect.Float32, reflect.Float64:
		return finiteRat(rv.Float(), rv.Type().Bits())
	default:
		return nil, false
	}
}

// finiteRat is the exact value of the shortest decimal that reads back as f; false for NaN and the infinities.
func finiteRat(f float64, bits int) (*big.Rat, bool) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, false
	}
	return new(big.Rat).SetString(strconv.FormatFloat(f, 'g', -1, bits))
}

func (*schemaChecker) checkNumber(schema map[string]any, value json.Number, path string, s *checkState) {
	got, ok := parseDecimal(string(value))
	if !ok {
		s.fail(path, schemaKeyType, schemaTypeNumber, "must be a number with an exponent of at most "+strconv.Itoa(maxDecimalExponentDigits)+" digits")
		return
	}
	bound := func(keyword string, violated func(cmp int) bool, detail string) {
		raw, present := schema[keyword]
		if !present {
			return
		}
		if _, isFlag := raw.(bool); isFlag {
			return // the OpenAPI 3.0 flag; the schemas checked are written for 3.1, where the bound is a number
		}
		if limit, known := schemaDecimal(raw); known && violated(got.cmp(limit)) {
			shown := shownNumber(raw)
			s.fail(path, keyword, shown, detail+" "+shown)
		}
	}
	bound(schemaKeyMinimum, func(cmp int) bool { return cmp < 0 }, "must be at least")
	bound(schemaKeyMaximum, func(cmp int) bool { return cmp > 0 }, "must be at most")
	bound("exclusiveMinimum", func(cmp int) bool { return cmp <= 0 }, "must be greater than")
	bound("exclusiveMaximum", func(cmp int) bool { return cmp >= 0 }, "must be less than")
	if raw, present := schema["multipleOf"]; present {
		if divisor, known := schemaDecimal(raw); known && divisor.digits != "" && !got.multipleOf(divisor) {
			shown := shownNumber(raw)
			s.fail(path, "multipleOf", shown, "must be a multiple of "+shown)
		}
	}
	if format, ok := schema[schemaKeyFormat].(string); ok {
		limits := map[string]int{"int32": 32, "int64": 64}
		if bits, sized := limits[format]; sized {
			if _, err := strconv.ParseInt(string(value), 10, bits); err != nil {
				s.fail(path, schemaKeyFormat, format, "must be a valid "+format)
			}
		}
	}
}

func (c *schemaChecker) checkString(schema map[string]any, value, path string, s *checkState) {
	length := utf8.RuneCountInString(value)
	if limit, ok := intKeyword(schema, "minLength"); ok && length < limit {
		s.fail(path, "minLength", strconv.Itoa(limit), "must have at least "+strconv.Itoa(limit)+" characters")
	}
	if limit, ok := intKeyword(schema, "maxLength"); ok && length > limit {
		s.fail(path, "maxLength", strconv.Itoa(limit), "must have at most "+strconv.Itoa(limit)+" characters")
	}
	if pattern, ok := schema["pattern"].(string); ok {
		if compiled := c.patterns[pattern]; compiled != nil && !compiled.MatchString(value) {
			s.fail(path, "pattern", pattern, "must match the pattern "+pattern)
		}
	}
	if format, ok := schema[schemaKeyFormat].(string); ok && !validFormat(format, value) {
		s.fail(path, schemaKeyFormat, format, "must be a valid "+format)
	}
}

// validFormat reports whether value has a format; a format it does not know is valid.
func validFormat(format, value string) bool {
	switch format {
	case formatDateTime:
		_, err := time.Parse(time.RFC3339, value)
		return err == nil
	case "date":
		_, err := time.Parse(time.DateOnly, value)
		return err == nil
	case "time":
		_, err := time.Parse("15:04:05Z07:00", value)
		if err != nil {
			_, err = time.Parse(time.TimeOnly, value)
		}
		return err == nil
	case formatEmail:
		address, err := mail.ParseAddress(value)
		return err == nil && address.Address == value
	case formatUUID:
		return uuidPattern.MatchString(value)
	case formatURI:
		parsed, err := url.Parse(value)
		return err == nil && parsed.Scheme != ""
	case "uri-reference":
		_, err := url.Parse(value)
		return err == nil
	case formatIPv4:
		addr, err := netip.ParseAddr(value)
		return err == nil && addr.Is4()
	case formatIPv6:
		addr, err := netip.ParseAddr(value)
		return err == nil && addr.Is6()
	case formatHostname:
		return len(value) <= 253 && hostnamePattern.MatchString(value)
	case formatByte:
		_, err := base64.StdEncoding.DecodeString(value)
		return err == nil
	default:
		return true
	}
}

// intKeyword reads a keyword whose value is a count.
func intKeyword(schema map[string]any, keyword string) (int, bool) {
	raw, present := schema[keyword]
	if !present {
		return 0, false
	}
	r, ok := numberRat(raw)
	if !ok || !r.IsInt() || !r.Num().IsInt64() {
		return 0, false
	}
	return int(r.Num().Int64()), true
}

func (c *schemaChecker) checkArray(schema map[string]any, value []any, path string, s *checkState, depth int) {
	if limit, ok := intKeyword(schema, "minItems"); ok && len(value) < limit {
		s.fail(path, "minItems", strconv.Itoa(limit), "must have at least "+strconv.Itoa(limit)+" items")
	}
	if limit, ok := intKeyword(schema, "maxItems"); ok && len(value) > limit {
		s.fail(path, "maxItems", strconv.Itoa(limit), "must have at most "+strconv.Itoa(limit)+" items")
	}
	if unique, ok := schema["uniqueItems"].(bool); ok && unique && !s.full() {
		seen := make(map[string]struct{}, len(value))
		for _, item := range value {
			key := canonicalJSON(item)
			if _, duplicate := seen[key]; duplicate {
				s.fail(path, "uniqueItems", "", "must not have duplicate items")
				break
			}
			seen[key] = struct{}{}
		}
	}
	if items, ok := schema[schemaKeyItems]; ok {
		for i, item := range value {
			c.checkSub(items, item, path+"["+strconv.Itoa(i)+"]", s, depth+1)
		}
	}
}

func (c *schemaChecker) checkObject(schema, value map[string]any, path string, s *checkState, depth int) {
	properties, _ := schema[schemaKeyProperties].(map[string]any) //nolint:errcheck // no properties is a nil map
	for _, name := range stringList(schema[schemaKeyRequired]) {
		if _, present := value[name]; present {
			continue
		}
		// A read-only property is never sent in a request, required or not.
		if property, known := properties[name].(map[string]any); known && c.readOnly(property) {
			continue
		}
		s.fail(joinPath(path, name), schemaKeyRequired, "", "is required")
	}
	names := make([]string, 0, len(value))
	for name := range value {
		names = append(names, name)
	}
	slices.Sort(names) // the errors come in a stable order
	additional, hasAdditional := schema[schemaKeyAdditional]
	for _, name := range names {
		item := value[name]
		if property, known := properties[name].(map[string]any); known {
			if c.readOnly(property) {
				s.fail(joinPath(path, name), "readOnly", "", "is read-only and must not be sent")
				continue
			}
			c.check(property, item, joinPath(path, name), s, depth+1)
			continue
		}
		if property, known := properties[name].(bool); known {
			c.checkSub(property, item, joinPath(path, name), s, depth+1)
			continue
		}
		switch extra := additional.(type) {
		case bool:
			if hasAdditional && !extra {
				s.fail(joinPath(path, name), "unknown", "", "is not a known field")
			}
		case map[string]any:
			c.check(extra, item, joinPath(path, name), s, depth+1)
		}
	}
	if limit, ok := intKeyword(schema, "minProperties"); ok && len(value) < limit {
		s.fail(path, "minProperties", strconv.Itoa(limit), "must have at least "+strconv.Itoa(limit)+" entries")
	}
	if limit, ok := intKeyword(schema, "maxProperties"); ok && len(value) > limit {
		s.fail(path, "maxProperties", strconv.Itoa(limit), "must have at most "+strconv.Itoa(limit)+" entries")
	}
}

// stringList reads a keyword whose value is a list of names, which the generator writes as []string and a
// SchemaProvider may write as []any.
func stringList(v any) []string {
	switch list := v.(type) {
	case []string:
		return list
	case []any:
		names := make([]string, 0, len(list))
		for _, entry := range list {
			if name, ok := entry.(string); ok {
				names = append(names, name)
			}
		}
		return names
	default:
		return nil
	}
}

// readOnly reports whether a property schema, or the one it references, is read-only.
func (c *schemaChecker) readOnly(property map[string]any) bool {
	if flag, ok := property["readOnly"].(bool); ok {
		return flag
	}
	flag, ok := c.deref(property)["readOnly"].(bool)
	return ok && flag
}

func joinPath(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

// checkComposition checks allOf, anyOf, oneOf, not and if/then/else; a failed branch records nothing itself.
func (c *schemaChecker) checkComposition(schema map[string]any, value any, path string, s *checkState, depth int) {
	// A subschema can be a Boolean as well as an object: validSub and checkSub read both.
	if all, ok := schema[schemaKeyAllOf].([]any); ok {
		for _, part := range all {
			c.checkSub(part, value, path, s, depth+1)
		}
	}
	if anyOf, ok := schema[schemaKeyAnyOf].([]any); ok {
		if !slices.ContainsFunc(anyOf, func(part any) bool { return c.validSub(part, value, depth+1) }) {
			s.fail(path, schemaKeyAnyOf, "", "must match at least one of the allowed schemas")
		}
	}
	if oneOf, ok := schema[schemaKeyOneOf].([]any); ok {
		matched := 0
		for _, part := range oneOf {
			if c.validSub(part, value, depth+1) {
				matched++
			}
		}
		if matched != 1 {
			s.fail(path, schemaKeyOneOf, "", "must match exactly one of the allowed schemas")
		}
	}
	if not, ok := schema[schemaKeyNot]; ok && c.validSub(not, value, depth+1) {
		s.fail(path, schemaKeyNot, "", "must not match the excluded schema")
	}
	if condition, ok := schema["if"]; ok {
		branch := schemaKeyElse
		if c.validSub(condition, value, depth+1) {
			branch = schemaKeyThen
		}
		if sub, present := schema[branch]; present {
			c.checkSub(sub, value, path, s, depth+1)
		}
	}
}
