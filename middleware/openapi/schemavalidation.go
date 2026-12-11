package openapi

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"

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
		name := utils.UnsafeString(key)
		if cut := strings.IndexAny(name, "[."); cut > 0 {
			name = name[:cut]
		}
		if utils.EqualFold(name, param.Name) {
			return true
		}
	}
	return false
}

// paramValues returns the raw values of a parameter, or nil when the request does not send it. A query parameter is
// matched as the binder matches it: case-insensitively, and named ids by ids[] too.
func paramValues(c fiber.Ctx, param *parameter) []string {
	switch param.In {
	case ParamInPath:
		if value := c.Params(param.Name); value != "" {
			return []string{value}
		}
	case ParamInQuery:
		var values []string
		for key, value := range c.RequestCtx().QueryArgs().All() {
			name := utils.UnsafeString(key)
			if base, found := strings.CutSuffix(name, "[]"); found {
				name = base
			}
			if utils.EqualFold(name, param.Name) {
				values = append(values, string(value))
			}
		}
		return values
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
			return json.Number(raw)
		}
	case schemaTypeNumber:
		if _, err := strconv.ParseFloat(raw, 64); err == nil && !strings.ContainsAny(raw, "xXpPiInN_") {
			return json.Number(raw)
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
	if len(c.Request().Body()) == 0 {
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
