package openapi

import (
	"errors"
	"fmt"
	"mime"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/openapi/internal/deepcopy"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

// annotator is what fiber's App, Group, Domain router and RouteChain registration have in common: they store a
// value on the route they registered last.
type annotator interface {
	Annotate(key any, update func(current any) any)
}

// RouteDoc documents the route a registration created; [Doc] returns it.
type RouteDoc struct {
	target annotator
}

// Doc documents the latest route registered through route. Pass it what a registration returned, such as
// app.Get(...), group.Post(...), app.Domain(...).Put(...) or app.RouteChain(...).Get(...).
//
//	openapi.Doc(app.Get("/users/:id", getUser)).
//		Summary("Get a user").
//		Returns(fiber.StatusOK, User{})
//
// Doc panics when route is not the result of a fiber registration.
func Doc(route any) *RouteDoc {
	target, ok := route.(annotator)
	if !ok {
		panic(fmt.Sprintf("openapi: Doc needs the router a route registration returned, got %T", route))
	}
	return &RouteDoc{target: target}
}

// apply stores change applied to a copy of the route's Operation; the stored one is never changed in place.
func (d *RouteDoc) apply(change func(op *Operation)) *RouteDoc {
	if change == nil {
		return d
	}
	d.target.Annotate(operationAnnotation{}, func(current any) any {
		op := cloneOperation(current)
		change(op)
		return op
	})
	return d
}

// Summary assigns a short summary to the route.
func (d *RouteDoc) Summary(sum string) *RouteDoc {
	return d.apply(docSetSummary(sum))
}

// Description assigns a description to the route.
func (d *RouteDoc) Description(desc string) *RouteDoc {
	return d.apply(docSetDescription(desc))
}

// Consumes assigns a request media type to the route.
func (d *RouteDoc) Consumes(typ string) *RouteDoc {
	return d.apply(docSetConsumes(typ))
}

// Produces assigns a response media type to the route.
func (d *RouteDoc) Produces(typ string) *RouteDoc {
	return d.apply(docSetProduces(typ))
}

// RequestBody documents the request payload for the route.
func (d *RouteDoc) RequestBody(description string, required bool, mediaTypes ...string) *RouteDoc {
	return d.RequestBodyWithExample(description, required, nil, "", nil, nil, mediaTypes...)
}

// RequestBodyWithExample documents the request payload for the route with schema references and examples.
func (d *RouteDoc) RequestBodyWithExample(description string, required bool, schema any, schemaRef string, example any, examples map[string]any, mediaTypes ...string) *RouteDoc {
	return d.apply(docRequestBodyWithExample(description, required, schema, schemaRef, example, examples, mediaTypes...))
}

// Parameter documents an input parameter for the route.
func (d *RouteDoc) Parameter(name string, in ParamLocation, required bool, schema any, description string) *RouteDoc {
	return d.ParameterWithExample(name, in, required, schema, "", description, nil, nil)
}

// ParameterWithExample documents an input parameter for the route with schema references and examples.
func (d *RouteDoc) ParameterWithExample(name string, in ParamLocation, required bool, schema any, schemaRef, description string, example any, examples map[string]any) *RouteDoc {
	return d.AddParameter(newRouteParameter(name, in, required, schema, schemaRef, description, example, examples))
}

// Response documents an HTTP response for the route.
func (d *RouteDoc) Response(status int, description string, mediaTypes ...string) *RouteDoc {
	return d.ResponseWithExample(status, description, nil, "", nil, nil, mediaTypes...)
}

// ResponseWithExample documents an HTTP response for the route with schema references and examples.
func (d *RouteDoc) ResponseWithExample(status int, description string, schema any, schemaRef string, example any, examples map[string]any, mediaTypes ...string) *RouteDoc {
	return d.apply(docAddResponse(status, description, schema, schemaRef, example, examples, mediaTypes...))
}

// Tags assigns tags to the route.
func (d *RouteDoc) Tags(tags ...string) *RouteDoc {
	return d.apply(docSetTags(tags...))
}

// Deprecated marks the route as deprecated.
func (d *RouteDoc) Deprecated() *RouteDoc {
	return d.apply(docSetDeprecated())
}

// Security sets the OpenAPI security requirements for the route.
func (d *RouteDoc) Security(requirements ...map[string][]string) *RouteDoc {
	return d.apply(docSetSecurity(requirements...))
}

// Hidden excludes the route from the generated OpenAPI specification.
func (d *RouteDoc) Hidden() *RouteDoc {
	return d.apply(docSetHidden())
}

// ResponseHeader documents a response header for the route.
func (d *RouteDoc) ResponseHeader(status int, name, description string, schema any) *RouteDoc {
	return d.apply(docResponseHeader(status, name, description, schema))
}

// Accepts documents a required request body reflected from model, under the given media types.
func (d *RouteDoc) Accepts(model any, mediaTypes ...string) *RouteDoc {
	return d.apply(docAccepts(model, mediaTypes...))
}

// Returns documents a response as the schema of model.
func (d *RouteDoc) Returns(status int, model any, mediaTypes ...string) *RouteDoc {
	return d.apply(docReturns(status, model, mediaTypes...))
}

// Params documents the fields of model as parameters.
func (d *RouteDoc) Params(in ParamLocation, model any) *RouteDoc {
	return d.apply(docAddParameterModel(in, model))
}

// AddParameter documents an input parameter using the full RouteParameter.
//
//nolint:gocritic // hugeParam: by-value keeps the chainable route-helper API ergonomic.
func (d *RouteDoc) AddParameter(param RouteParameter) *RouteDoc {
	return d.apply(docAddParameter(param))
}

// OperationExternalDocs sets the externalDocs of the route.
func (d *RouteDoc) OperationExternalDocs(description, url string) *RouteDoc {
	return d.apply(docOperationExternalDocs(description, url))
}

// OperationID sets the operationId of the route; it overrides the one derived from the
// route's name or path. An id another operation already uses gets a numeric suffix in the document.
func (d *RouteDoc) OperationID(id string) *RouteDoc {
	return d.apply(docOperationID(id))
}

// Callback documents a callback of the route: name identifies it and callback is a
// Callback Object, mapping each runtime expression to the Path Item that describes the request sent to it.
func (d *RouteDoc) Callback(name string, callback map[string]any) *RouteDoc {
	return d.apply(docCallback(name, callback))
}

// OperationServer adds a Server Object (a map with at least a "url") to the route,
// replacing the servers the document or a Domain router would give it.
func (d *RouteDoc) OperationServer(server map[string]any) *RouteDoc {
	return d.apply(docOperationServer(server))
}

// RequestBodyContent documents a per-media-type request body.
func (d *RouteDoc) RequestBodyContent(description string, required bool, content map[string]RouteMediaType) *RouteDoc {
	return d.apply(docRequestBodyContent(description, required, content))
}

// ResponseContent documents a per-media-type response.
func (d *RouteDoc) ResponseContent(status int, description string, content map[string]RouteMediaType) *RouteDoc {
	return d.apply(docResponseContent(status, description, content))
}

// ResponseLink documents a response link.
func (d *RouteDoc) ResponseLink(status int, name string, link map[string]any) *RouteDoc {
	return d.apply(docResponseLink(status, name, link))
}

// OperationExtension merges arbitrary operation-object fields.
func (d *RouteDoc) OperationExtension(fields map[string]any) *RouteDoc {
	return d.apply(docOperationExtension(fields))
}

// maxModelPointerDepth is how many pointers a parameter model is followed through to its struct.
const maxModelPointerDepth = 32

func docSetSummary(sum string) func(op *Operation) {
	return func(op *Operation) { op.Summary = sum }
}

func docSetDescription(desc string) func(op *Operation) {
	return func(op *Operation) { op.Description = desc }
}

func validateMediaType(typ string) string {
	if !isMediaType(typ) {
		panic("invalid media type: " + typ)
	}
	return typ
}

// isMediaType reports whether typ is a parseable type/subtype.
func isMediaType(typ string) bool {
	_, _, err := mime.ParseMediaType(typ)
	return err == nil && strings.Contains(typ, "/")
}

func optionalMediaType(typ string) string {
	typ = utils.TrimSpace(typ)
	if typ == "" {
		return ""
	}
	return validateMediaType(typ)
}

func docSetConsumes(typ string) func(op *Operation) {
	typ = optionalMediaType(typ)
	return func(op *Operation) { op.Consumes = typ }
}

func docSetProduces(typ string) func(op *Operation) {
	typ = optionalMediaType(typ)
	return func(op *Operation) { op.Produces = typ }
}

func hasSchema(schema any) bool {
	if schema == nil {
		return false
	}
	if value, ok := asMap(schema); ok {
		return len(value) > 0
	}
	return true
}

// copySchema detaches a schema from its caller; a Go model struct is kept as it is, since only its type is read.
func copySchema(schema any) any {
	if models, ok := schema.(modelSchema); ok {
		return modelSchema(deepcopy.Map(models)) // keeps the type, which tells the builder to resolve its models
	}
	if value, ok := asMap(schema); ok {
		if len(value) == 0 {
			return nil
		}
		return copyAnyMap(value)
	}
	switch reflect.ValueOf(schema).Kind() {
	case reflect.Map, reflect.Slice:
		return deepcopy.Value(schema)
	default:
		return schema
	}
}

func docRequestBodyWithExample(description string, required bool, schema any, schemaRef string, example any, examples map[string]any, mediaTypes ...string) func(op *Operation) {
	sanitized := sanitizeMediaTypes(mediaTypes)

	body := &RouteRequestBody{
		Description: description,
		Required:    required,
		MediaTypes:  sanitized,
		SchemaRef:   schemaRef,
		Example:     example,
		Examples:    examples,
	}
	if schemaRef != "" {
		body.Schema = map[string]any{schemaKeyRef: schemaRef}
	} else if hasSchema(schema) {
		body.Schema = schema
	}

	// A schema or example documented here replaces an earlier body; a description or media types alone keep it.
	definesBody := body.Schema != nil || example != nil || len(examples) > 0

	return func(op *Operation) {
		previous := op.RequestBody
		op.RequestBody = cloneRouteRequestBody(body)
		if previous != nil {
			if description == "" {
				op.RequestBody.Description = previous.Description
			}
			if !definesBody {
				carryEarlierRequestBody(op.RequestBody, previous)
			}
		}
		if len(sanitized) > 0 && op.Consumes == "" {
			op.Consumes = sanitized[0]
		}
	}
}

//nolint:gocritic // hugeParam: by-value keeps the chainable route-helper API ergonomic.
func docAddParameter(param RouteParameter) func(op *Operation) {
	if utils.TrimSpace(param.Name) == "" {
		panic("AddParameter: parameter name is required")
	}

	location := param.In.Normalize()
	if !validParamLocation(location, true) {
		panic("AddParameter: invalid parameter location: " + string(param.In))
	}
	param.In = location
	if !validParamStyle(location, param.Style) {
		panic("AddParameter: style " + strconv.Quote(param.Style) + " is not allowed for a " + string(location) + " parameter: " + param.Name)
	}

	injectType := false
	switch {
	case len(param.Content) > 0:
		if len(param.Content) > 1 {
			panic("AddParameter: parameter content must contain exactly one media type: " + param.Name)
		}
		param.Content = sanitizeContentMediaTypes(param.Content)
		param.Schema = nil
		param.SchemaRef = ""
	case param.SchemaRef != "":
		param.Schema = map[string]any{schemaKeyRef: param.SchemaRef}
	case location == ParamInQuerystring:
	default:
		injectType = true
	}

	if location == ParamInPath {
		param.Required = true
	}

	return func(op *Operation) {
		paramCopy := cloneRouteParameter(&param)
		if injectType {
			schema, ok := paramCopy.Schema.(map[string]any)
			if paramCopy.Schema == nil {
				schema, ok = map[string]any{}, true
			}
			if ok {
				paramCopy.schemaDefaulted = location == ParamInPath && len(schema) == 0
				if typ, ok := defaultSchemaType(schema, schemaTypeString); ok {
					schema["type"] = typ
				}
				paramCopy.Schema = schema
			}
		}
		op.Parameters = append(op.Parameters, paramCopy)
	}
}

func responseKey(status int) string {
	if status == 0 {
		return defaultResponseKey
	}
	if status < 100 || status > 599 {
		panic("invalid status code: " + utils.FormatInt(int64(status)))
	}
	return utils.FormatInt(int64(status))
}

func getOrCreateResponse(op *Operation, key string) RouteResponse {
	if op.Responses == nil {
		op.Responses = make(map[string]RouteResponse)
	}
	resp, ok := op.Responses[key]
	if !ok {
		resp = RouteResponse{Description: responseDescription(key)}
	}
	return resp
}

func docAddResponse(status int, description string, schema any, schemaRef string, example any, examples map[string]any, mediaTypes ...string) func(op *Operation) {
	sanitized := sanitizeMediaTypes(mediaTypes)

	key := responseKey(status)

	explicitDescription := description != ""
	if !explicitDescription {
		description = responseDescription(key)
	}

	resp := RouteResponse{Description: description, MediaTypes: sanitized, Example: example, Examples: examples}
	if schemaRef != "" {
		resp.SchemaRef = schemaRef
		resp.Schema = map[string]any{schemaKeyRef: schemaRef}
	} else if hasSchema(schema) {
		resp.Schema = schema
	}

	// A schema or example documented here replaces an earlier body; a description or media types alone keep it.
	definesBody := resp.Schema != nil || example != nil || len(examples) > 0

	return func(op *Operation) {
		if op.Responses == nil {
			op.Responses = make(map[string]RouteResponse)
		}
		copyResp := cloneRouteResponse(&resp)
		if existing, ok := op.Responses[key]; ok {
			copyResp.Headers = existing.Headers
			copyResp.Links = existing.Links
			if !explicitDescription && existing.Description != "" {
				copyResp.Description = existing.Description
			}
			if !definesBody {
				copyResp.Schema = existing.Schema
				copyResp.SchemaRef = existing.SchemaRef
				copyResp.Example = existing.Example
				copyResp.Examples = existing.Examples
				copyResp.Content = existing.Content
				if len(copyResp.MediaTypes) == 0 {
					copyResp.MediaTypes = existing.MediaTypes
				}
			}
		}
		op.Responses[key] = copyResp
		if status == fiber.StatusOK && len(copyResp.MediaTypes) > 0 && op.Produces == "" {
			op.Produces = copyResp.MediaTypes[0]
		}
	}
}

func sanitizeMediaTypes(mediaTypes []string) []string {
	if len(mediaTypes) == 0 {
		return nil
	}

	seen := make(map[string]struct{}, len(mediaTypes))
	sanitized := make([]string, 0, len(mediaTypes))
	for _, typ := range mediaTypes {
		trimmed := utils.TrimSpace(typ)
		if trimmed == "" {
			continue
		}
		validateMediaType(trimmed)
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		sanitized = append(sanitized, trimmed)
	}
	if len(sanitized) == 0 {
		return nil
	}
	return sanitized
}

func docSetTags(tags ...string) func(op *Operation) {
	return func(op *Operation) {
		op.Tags = append([]string(nil), tags...)
	}
}

func docSetDeprecated() func(op *Operation) {
	return func(op *Operation) { op.Deprecated = true }
}

func docSetSecurity(requirements ...map[string][]string) func(op *Operation) {
	return func(op *Operation) {
		if len(requirements) == 0 {
			// No requirement means no authentication, which differs from unset.
			op.Security = []map[string][]string{}
			return
		}
		op.Security = deepcopy.Security(requirements)
	}
}

func docSetHidden() func(op *Operation) {
	return func(op *Operation) { op.Hidden = true }
}

func docResponseHeader(status int, name, description string, schema any) func(op *Operation) {
	if utils.TrimSpace(name) == "" {
		panic("ResponseHeader: header name is required")
	}

	header := map[string]any{}
	if description != "" {
		header["description"] = description
	}
	if hasSchema(schema) {
		header["schema"] = schema
	} else {
		header["schema"] = map[string]any{"type": schemaTypeString}
	}

	return docSetResponseEntry(status, name, header, func(resp *RouteResponse) *map[string]any { return &resp.Headers })
}

func docOperationExternalDocs(description, url string) func(op *Operation) {
	if utils.TrimSpace(url) == "" {
		panic("OperationExternalDocs: url is required")
	}
	docs := map[string]any{"url": url}
	if description != "" {
		docs["description"] = description
	}
	return func(op *Operation) {
		op.ExternalDocs = copyAnyMap(docs)
	}
}

func docOperationExtension(fields map[string]any) func(op *Operation) {
	if len(fields) == 0 {
		return nil
	}
	return func(op *Operation) {
		if op.OperationExtensions == nil {
			op.OperationExtensions = make(map[string]any, len(fields))
		}
		for key, value := range fields {
			op.OperationExtensions[key] = deepcopy.Value(value)
		}
	}
}

func docOperationID(id string) func(op *Operation) {
	id = utils.TrimSpace(id)
	if id == "" {
		panic("OperationID: id is required")
	}
	return func(op *Operation) {
		op.OperationID = id
	}
}

func docCallback(name string, callback map[string]any) func(op *Operation) {
	name = utils.TrimSpace(name)
	if name == "" {
		panic("Callback: name is required")
	}
	if len(callback) == 0 {
		panic("Callback: " + name + " needs at least one expression")
	}
	return func(op *Operation) {
		if op.Callbacks == nil {
			op.Callbacks = make(map[string]any)
		}
		op.Callbacks[name] = deepcopy.Map(callback)
	}
}

func docOperationServer(server map[string]any) func(op *Operation) {
	if url, ok := server["url"].(string); !ok || utils.TrimSpace(url) == "" {
		panic("OperationServer: url is required")
	}
	return func(op *Operation) {
		op.Servers = append(op.Servers, deepcopy.Map(server))
	}
}

// sanitizeContentMediaTypes returns content keyed by trimmed, validated media types.
func sanitizeContentMediaTypes(content map[string]RouteMediaType) map[string]RouteMediaType {
	rekey := false
	for mediaType := range content {
		if validateMediaType(utils.TrimSpace(mediaType)) != mediaType {
			rekey = true
		}
	}
	if !rekey {
		return content
	}

	sanitized := make(map[string]RouteMediaType, len(content))
	for mediaType, entry := range content {
		trimmed := utils.TrimSpace(mediaType)
		if _, ok := sanitized[trimmed]; ok {
			panic("duplicate media type in content: " + trimmed)
		}
		sanitized[trimmed] = entry
	}
	return sanitized
}

func docRequestBodyContent(description string, required bool, content map[string]RouteMediaType) func(op *Operation) {
	content = sanitizeContentMediaTypes(content)

	body := &RouteRequestBody{
		Description: description,
		Required:    required,
		Content:     content,
	}
	return func(op *Operation) {
		previous := op.RequestBody
		op.RequestBody = cloneRouteRequestBody(body)
		if previous != nil && description == "" {
			op.RequestBody.Description = previous.Description
		}
	}
}

// carryEarlierRequestBody gives body the content of the body before it, for a call that documented none.
func carryEarlierRequestBody(body, previous *RouteRequestBody) {
	earlier := cloneRouteRequestBody(previous)
	body.Schema, body.SchemaRef = earlier.Schema, earlier.SchemaRef
	body.Example, body.Examples = earlier.Example, earlier.Examples
	body.Content = earlier.Content
	if len(body.MediaTypes) == 0 {
		body.MediaTypes = earlier.MediaTypes
	}
}

func docResponseContent(status int, description string, content map[string]RouteMediaType) func(op *Operation) {
	content = sanitizeContentMediaTypes(content)

	key := responseKey(status)
	return func(op *Operation) {
		resp := getOrCreateResponse(op, key)
		if description != "" {
			resp.Description = description
		}
		resp.Content = cloneRouteMediaTypeMap(content)
		op.Responses[key] = resp
	}
}

func docResponseLink(status int, name string, link map[string]any) func(op *Operation) {
	if utils.TrimSpace(name) == "" {
		panic("ResponseLink: link name is required")
	}
	return docSetResponseEntry(status, name, link, func(resp *RouteResponse) *map[string]any { return &resp.Links })
}

func docSetResponseEntry(status int, name string, entry map[string]any, pick func(*RouteResponse) *map[string]any) func(op *Operation) {
	key := responseKey(status)
	return func(op *Operation) {
		resp := getOrCreateResponse(op, key)
		entries := pick(&resp)
		if *entries == nil {
			*entries = make(map[string]any)
		}
		copied := copyAnyMap(entry)
		if copied == nil {
			copied = map[string]any{}
		}
		(*entries)[name] = copied
		op.Responses[key] = resp
	}
}

func newRouteParameter(name string, in ParamLocation, required bool, schema any, schemaRef, description string, example any, examples map[string]any) RouteParameter { //nolint:revive // flag-parameter: required is a Parameter Object field, not control flow
	return RouteParameter{
		Name:        name,
		In:          in,
		Required:    required,
		Schema:      schema,
		SchemaRef:   schemaRef,
		Description: description,
		Example:     example,
		Examples:    examples,
	}
}

func docAccepts(model any, mediaTypes ...string) func(op *Operation) {
	return docRequestBodyWithExample("", true, model, "", nil, nil, mediaTypes...)
}

func docReturns(status int, model any, mediaTypes ...string) func(op *Operation) {
	return docAddResponse(status, "", model, "", nil, nil, mediaTypes...)
}

// validParamLocation reports whether the normalized location is one a parameter may have; models cannot use "querystring".
// parameterStyles are the styles OpenAPI allows a parameter of each location (Parameter Object, style values). A
// querystring parameter is described by its content, and takes none. The cookie style is OpenAPI 3.2's: an older
// document leaves it out (settleCookieStyle).
var parameterStyles = map[ParamLocation][]string{
	ParamInPath:   {"matrix", "label", "simple"},
	ParamInQuery:  {"form", "spaceDelimited", "pipeDelimited", "deepObject"},
	ParamInHeader: {"simple"},
	ParamInCookie: {"form", paramStyleCookie},
}

// paramStyleCookie is the style OpenAPI 3.2 adds for a cookie parameter.
const paramStyleCookie = "cookie"

// validParamStyle reports whether a parameter of location may have style; no style is always valid.
func validParamStyle(location ParamLocation, style string) bool {
	return style == "" || slices.Contains(parameterStyles[location], style)
}

func validParamLocation(location ParamLocation, querystring bool) bool {
	switch location {
	case ParamInPath, ParamInQuery, ParamInHeader, ParamInCookie:
		return true
	case ParamInQuerystring:
		return querystring
	default:
		return false
	}
}

func docAddParameterModel(in ParamLocation, model any) func(op *Operation) {
	location := in.Normalize()
	if !validParamLocation(location, false) {
		panic("Params: invalid parameter location: " + string(in))
	}
	t := reflect.TypeOf(model)
	// Bounded: a self-referential pointer type ("type P *P") never reaches a struct.
	for range maxModelPointerDepth {
		if t == nil || t.Kind() != reflect.Pointer {
			break
		}
		t = t.Elem()
	}
	if t == nil || t.Kind() != reflect.Struct {
		panic(fmt.Sprintf("Params: parameter model must be a struct, got %T", model))
	}
	return func(op *Operation) {
		op.ParameterModels = append(op.ParameterModels, RouteParameterModel{In: location, Model: model})
	}
}

// Parameter locations accepted by the documentation helpers.
const (
	ParamInPath        ParamLocation = "path"
	ParamInQuery       ParamLocation = "query"
	ParamInHeader      ParamLocation = "header"
	ParamInCookie      ParamLocation = "cookie"
	ParamInQuerystring ParamLocation = "querystring"
)

const defaultResponseKey = "default"

// ParamLocation is where a documented parameter is read from. Use the ParamIn constants.
type ParamLocation string

// Normalize trims and lower-cases a location, so "Query " reads as "query".
func (l ParamLocation) Normalize() ParamLocation {
	return ParamLocation(utilsstrings.ToLower(utils.TrimSpace(string(l))))
}

// Operation is what a route is documented with: the helpers of [Doc] build it and the middleware reads it
// when it generates the specification. [OperationOf] returns the one a route carries.
type Operation struct {
	// typedBody is the request type of a typed route that binds a body.
	typedBody reflect.Type
	// Responses, RequestBody, Parameters and ParameterModels can hold the Go models a route is documented
	// from, which need not be marshalable.
	Responses   map[string]RouteResponse
	RequestBody *RouteRequestBody
	// ExternalDocs is the operation's externalDocs object.
	ExternalDocs map[string]any
	// OperationExtensions are extra operation-object fields, such as "x-" extensions.
	OperationExtensions map[string]any
	// Callbacks are the operation's callbacks by name: each a Callback Object, which maps an expression to a Path Item.
	Callbacks map[string]any
	Summary   string
	// OperationID is the operationId to document the route with; empty derives it from the route's name or path.
	OperationID string
	Description string
	Consumes    string
	Produces    string
	// handlerName is the runtime name of the handler Typed was given, which the route is documented from.
	handlerName string
	Parameters  []RouteParameter
	// ParameterModels are structs expanded into parameters when the spec is built.
	ParameterModels []RouteParameterModel
	// Errors are the error responses Errors and ErrorsFrom documented, written with the error media type and
	// schema of the config.
	Errors []ErrorDoc
	Tags   []string
	// Security holds the OpenAPI security requirements; a non-nil empty slice means none are needed.
	Security []map[string][]string
	// Servers are the operation's own Server Objects, which replace the ones a Domain router implies.
	Servers    []map[string]any
	Deprecated bool
	// Hidden excludes the route from the generated specification.
	Hidden bool
	// bindsRequest is set by Typed and TypedSSE on a route that binds a body or parameters, which answers 400 to a
	// request that does not bind, with or without a StructValidator.
	bindsRequest bool
	// negotiates is set by Typed on a route that picks its response media type from Accept and answers 406
	// when none is acceptable.
	negotiates bool
	// strictBody is set by Typed with WithStrictBody: the route's JSON body rejects unknown fields.
	strictBody bool
	// formBody is set by Typed for a form with a required field: the route takes no other body.
	formBody bool
	// strictQuery is set by Typed with WithStrict: the route rejects query parameters it does not declare.
	strictQuery bool
}

// operationAnnotation is the key the Operation of a route is stored under with fiber's Annotate.
type operationAnnotation struct{}

// OperationOf returns the Operation route was documented with, or nil. It is shared with every copy of the
// route and must not be modified.
func OperationOf(route *fiber.Route) *Operation {
	if route == nil {
		return nil
	}
	op, ok := route.Annotation(operationAnnotation{}).(*Operation)
	if !ok {
		return nil
	}
	return op
}

// cloneOperation returns a deep copy of current, which a documentation helper may change before it is stored;
// a stored Operation is never changed, since every copy of the route shares it.
func cloneOperation(current any) *Operation {
	src, ok := current.(*Operation)
	if !ok || src == nil {
		return &Operation{}
	}
	op := *src
	op.RequestBody = cloneRouteRequestBody(src.RequestBody)
	op.Parameters = cloneRouteParameters(src.Parameters)
	op.ParameterModels = slices.Clone(src.ParameterModels)
	op.Errors = slices.Clone(src.Errors)
	op.Responses = cloneRouteResponses(src.Responses)
	op.Tags = slices.Clone(src.Tags)
	op.Security = deepcopy.Security(src.Security)
	op.ExternalDocs = copyAnyMap(src.ExternalDocs)
	op.OperationExtensions = copyAnyMap(src.OperationExtensions)
	op.Callbacks = copyAnyMap(src.Callbacks)
	op.Servers = cloneMaps(src.Servers)
	return &op
}

// RouteParameter describes an input captured by a route. Content wins over Schema/SchemaRef.
type RouteParameter struct {
	Schema          any                       `json:"schema"`
	Content         map[string]RouteMediaType `json:"content,omitempty"`
	SchemaRef       string                    `json:"schemaRef,omitempty"` //nolint:tagliatelle // OpenAPI spec uses camelCase
	Example         any                       `json:"example,omitempty"`
	Examples        map[string]any            `json:"examples,omitempty"`
	Explode         *bool                     `json:"explode,omitempty"`
	Description     string                    `json:"description"`
	Name            string                    `json:"name"`
	In              ParamLocation             `json:"in"`
	Style           string                    `json:"style,omitempty"`
	Required        bool                      `json:"required"`
	Deprecated      bool                      `json:"deprecated,omitempty"`
	AllowEmptyValue bool                      `json:"allowEmptyValue,omitempty"` //nolint:tagliatelle // OpenAPI spec uses camelCase
	AllowReserved   bool                      `json:"allowReserved,omitempty"`   //nolint:tagliatelle // OpenAPI spec uses camelCase
	// schemaDefaulted marks a Schema AddParameter filled in because the caller gave none, so a schema
	// derived from the route constraint keeps precedence over it while an explicit one replaces it.
	schemaDefaulted bool
	// fromModel marks a parameter a field of a parameter model declares, whose name a binder matches in any case.
	fromModel bool
	// conditional marks a parameter of middleware that only some of the requests pass. It is optional, unless one
	// declared before it for every request is required.
	conditional bool
}

// RouteParameterModel declares parameters through a Go struct, expanded by the OpenAPI middleware.
type RouteParameterModel struct {
	Model any           `json:"model"`
	In    ParamLocation `json:"in"`
	// elsewhere has the path parameters that are left out (see bindDoc). A slice would make the struct incomparable.
	elsewhere string
	// taggedOnly expands only the fields tagged for In, as Typed binds them; Params also takes untagged fields.
	taggedOnly bool
}

// RouteMediaType describes one media type entry of a body or response.
type RouteMediaType struct {
	// ItemSchema describes each item of a sequential media type such as text/event-stream or
	// application/jsonl, for a stream the client reads item by item. OpenAPI 3.2 writes it as itemSchema;
	// earlier versions get the equivalent array schema when Schema is empty.
	ItemSchema any            `json:"itemSchema,omitempty"` //nolint:tagliatelle // OpenAPI spec uses camelCase
	Schema     any            `json:"schema,omitempty"`
	Example    any            `json:"example,omitempty"`
	Examples   map[string]any `json:"examples,omitempty"`
	Encoding   map[string]any `json:"encoding,omitempty"`
	SchemaRef  string         `json:"schemaRef,omitempty"` //nolint:tagliatelle // OpenAPI spec uses camelCase
}

// RouteResponse describes a response emitted by a route.
type RouteResponse struct {
	Example     any                       `json:"example,omitempty"`
	Schema      any                       `json:"schema,omitempty"`
	Examples    map[string]any            `json:"examples,omitempty"`
	Headers     map[string]any            `json:"headers,omitempty"`
	Links       map[string]any            `json:"links,omitempty"`
	Content     map[string]RouteMediaType `json:"content,omitempty"`
	SchemaRef   string                    `json:"schemaRef,omitempty"` //nolint:tagliatelle // OpenAPI spec uses camelCase
	Description string                    `json:"description"`
	MediaTypes  []string                  `json:"mediaTypes"` //nolint:tagliatelle // OpenAPI spec uses camelCase
}

// RouteRequestBody describes the request payload accepted by a route.
type RouteRequestBody struct {
	Example     any                       `json:"example,omitempty"`
	Schema      any                       `json:"schema,omitempty"`
	Examples    map[string]any            `json:"examples,omitempty"`
	Content     map[string]RouteMediaType `json:"content,omitempty"`
	SchemaRef   string                    `json:"schemaRef,omitempty"` //nolint:tagliatelle // OpenAPI spec uses camelCase
	Description string                    `json:"description"`
	MediaTypes  []string                  `json:"mediaTypes"` //nolint:tagliatelle // OpenAPI spec uses camelCase
	Required    bool                      `json:"required"`
}

func cloneMaps(list []map[string]any) []map[string]any {
	if len(list) == 0 {
		return nil
	}
	cloned := make([]map[string]any, len(list))
	for i := range list {
		cloned[i] = deepcopy.Map(list[i])
	}
	return cloned
}

func cloneRouteRequestBody(body *RouteRequestBody) *RouteRequestBody {
	if body == nil {
		return nil
	}
	clone := &RouteRequestBody{
		Description: body.Description,
		Required:    body.Required,
	}
	clone.Schema = copySchema(body.Schema)
	clone.SchemaRef = body.SchemaRef
	clone.Examples = copyAnyMap(body.Examples)
	clone.Example = deepcopy.Value(body.Example)
	if len(body.MediaTypes) > 0 {
		clone.MediaTypes = append([]string(nil), body.MediaTypes...)
	}
	clone.Content = cloneRouteMediaTypeMap(body.Content)
	return clone
}

func cloneRouteMediaTypeMap(content map[string]RouteMediaType) map[string]RouteMediaType {
	if len(content) == 0 {
		return nil
	}
	cloned := make(map[string]RouteMediaType, len(content))
	for mediaType, mt := range content {
		cloned[mediaType] = RouteMediaType{
			Schema:     copySchema(mt.Schema),
			ItemSchema: copySchema(mt.ItemSchema),
			SchemaRef:  mt.SchemaRef,
			Example:    deepcopy.Value(mt.Example),
			Examples:   copyAnyMap(mt.Examples),
			Encoding:   copyAnyMap(mt.Encoding),
		}
	}
	return cloned
}

func cloneRouteParameters(params []RouteParameter) []RouteParameter {
	if len(params) == 0 {
		return nil
	}
	cloned := make([]RouteParameter, len(params))
	for i := range params {
		cloned[i] = cloneRouteParameter(&params[i])
	}
	return cloned
}

func cloneRouteParameter(p *RouteParameter) RouteParameter {
	cloned := *p
	cloned.Schema = copySchema(p.Schema)
	cloned.Examples = copyAnyMap(p.Examples)
	cloned.Example = deepcopy.Value(p.Example)
	cloned.Content = cloneRouteMediaTypeMap(p.Content)
	if p.Explode != nil {
		explode := *p.Explode
		cloned.Explode = &explode
	}
	return cloned
}

func cloneRouteResponses(responses map[string]RouteResponse) map[string]RouteResponse {
	if len(responses) == 0 {
		return nil
	}
	cloned := make(map[string]RouteResponse, len(responses))
	for code := range responses {
		resp := responses[code]
		cloned[code] = cloneRouteResponse(&resp)
	}
	return cloned
}

func cloneRouteResponse(resp *RouteResponse) RouteResponse {
	cloned := *resp
	cloned.Schema = copySchema(resp.Schema)
	cloned.Examples = copyAnyMap(resp.Examples)
	cloned.Example = deepcopy.Value(resp.Example)
	cloned.Headers = copyAnyMap(resp.Headers)
	cloned.Links = copyAnyMap(resp.Links)
	cloned.Content = cloneRouteMediaTypeMap(resp.Content)
	cloned.MediaTypes = nil
	if len(resp.MediaTypes) > 0 {
		cloned.MediaTypes = append([]string(nil), resp.MediaTypes...)
	}
	return cloned
}

func copyAnyMap(src map[string]any) map[string]any {
	if len(src) == 0 {
		return nil
	}
	return deepcopy.Map(src)
}

// ErrorDoc documents an error response a route can answer with.
type ErrorDoc struct {
	// Description says when the route answers with it; empty uses the text of the status.
	Description string
	// Status is the response's status code, from 400 to 599.
	Status int
	// validation marks a validator's own error, which ProblemErrorHandler answers with 400 and any other error
	// handler, which knows nothing of it, with 500: the document picks by Config.ProblemDetails.
	validation bool
}

// ErrorDocProvider is implemented by an error that documents the error responses it is answered with, for
// [RouteDoc.ErrorsFrom] and [WithErrorsFrom]: a domain error that stands for several statuses, or one whose
// error handler writes a status the error does not carry.
type ErrorDocProvider interface {
	ErrorDocs() []ErrorDoc
}

// Errors documents error responses of the route by status, each with the text of its status as the
// description and the error media type and schema of the config (ErrorProduces, ErrorSchema). A response the
// route documents itself for a status wins. It panics on a status outside 400–599.
func (d *RouteDoc) Errors(statuses ...int) *RouteDoc {
	docs := make([]ErrorDoc, len(statuses))
	for i, status := range statuses {
		docs[i] = ErrorDoc{Status: status}
	}
	return d.apply(docAddErrors(docs))
}

// ErrorsFrom documents the error responses the route answers with when it returns errs, as [RouteDoc.Errors]
// does: an [ErrorDocProvider] documents what it lists, a [*ProblemError] its status and title, a [*fiber.Error]
// its code and message, and a validator's error (validator.ValidationErrors, as a StructValidator returns it)
// the validation failure: a 400 with Config.ProblemDetails, whose ProblemErrorHandler answers it so, and a 500
// without, as the default error handler answers it. Any other error documents a 500, which is what an error
// handler answers it with. It panics on a nil error, and on a status outside 400–599.
func (d *RouteDoc) ErrorsFrom(errs ...error) *RouteDoc {
	var docs []ErrorDoc
	for _, err := range errs {
		docs = append(docs, errorDocsOf(err)...)
	}
	return d.apply(docAddErrors(docs))
}

// WithErrors documents error responses of a typed route by status, as [RouteDoc.Errors] does.
func WithErrors(statuses ...int) TypedOption {
	return func(c *typedConfig) {
		for _, status := range statuses {
			c.errors = append(c.errors, ErrorDoc{Status: status})
		}
	}
}

// WithErrorsFrom documents the error responses a typed route answers with when its handler returns errs, as
// [RouteDoc.ErrorsFrom] does:
//
//	var ErrUserNotFound = fiber.NewError(fiber.StatusNotFound, "No user has this ID")
//
//	openapi.Typed(app, fiber.MethodGet, "/users/:id", getUser, openapi.WithErrorsFrom(ErrUserNotFound))
func WithErrorsFrom(errs ...error) TypedOption {
	return func(c *typedConfig) {
		for _, err := range errs {
			c.errors = append(c.errors, errorDocsOf(err)...)
		}
	}
}

// errorDocsOf is what an error documents. It panics on a nil error.
func errorDocsOf(err error) []ErrorDoc {
	if err == nil {
		panic("openapi: ErrorsFrom got a nil error")
	}
	var provider ErrorDocProvider
	if errors.As(err, &provider) {
		return slices.Clone(provider.ErrorDocs())
	}
	if pe, ok := errors.AsType[*ProblemError](err); ok && pe != nil {
		status := problemStatus(pe.Status)
		return []ErrorDoc{{Status: status, Description: pe.Title}}
	}
	if fe, ok := errors.AsType[*fiber.Error](err); ok && fe != nil {
		status := problemStatus(fe.Code)
		description := fe.Message
		if description == utils.StatusMessage(status) {
			description = ""
		}
		return []ErrorDoc{{Status: status, Description: description}}
	}
	if validatorFieldErrors(err) != nil {
		return []ErrorDoc{{Status: fiber.StatusBadRequest, Description: "The request failed validation.", validation: true}}
	}
	// The message of any other error is internal: an error handler answers it with a 500 that does not show it.
	return []ErrorDoc{{Status: fiber.StatusInternalServerError}}
}

func docAddErrors(docs []ErrorDoc) func(op *Operation) {
	for _, doc := range docs {
		if doc.Status < 400 || doc.Status > 599 {
			panic("openapi: an error response needs a status from 400 to 599, got " + strconv.Itoa(doc.Status))
		}
	}
	return func(op *Operation) {
		op.Errors = append(op.Errors, docs...)
	}
}

// errorDescriptions merges error docs by status, a validator's error as validationStatus, the status the documented
// error handler answers it with (see ErrorDoc): the distinct descriptions of a status are joined, in the order
// they were documented, and a status with none gets its status text.
func errorDescriptions(docs []ErrorDoc, validationStatus int) map[string]string {
	if len(docs) == 0 {
		return nil
	}
	byStatus := make(map[int][]string, len(docs))
	for _, doc := range docs {
		if doc.validation && validationStatus != doc.Status {
			doc = ErrorDoc{Status: validationStatus}
		}
		descriptions := byStatus[doc.Status]
		if doc.Description != "" && !slices.Contains(descriptions, doc.Description) {
			descriptions = append(descriptions, doc.Description)
		}
		byStatus[doc.Status] = descriptions
	}
	out := make(map[string]string, len(byStatus))
	for status, descriptions := range byStatus {
		description := strings.Join(descriptions, "; ")
		if description == "" {
			description = utils.StatusMessage(status)
		}
		out[strconv.Itoa(status)] = description
	}
	return out
}
