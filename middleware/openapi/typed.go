package openapi

import (
	"bytes"
	"cmp"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/binder"
	"github.com/gofiber/fiber/v3/internal/bodystream"
	"github.com/gofiber/fiber/v3/middleware/sse"
	"github.com/gofiber/schema"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
	"github.com/valyala/fasthttp"
)

// Empty is the response type of a typed route that answers with no body.
type Empty struct{}

// RequestTransformer is implemented by a typed route's request type to change the request once it is bound and
// before it is validated, such as to trim or lower-case fields. An error is returned as it is, so return a
// *fiber.Error (or a [*ProblemError]) to choose the status; any other error is the app's 500.
type RequestTransformer interface {
	TransformRequest(c fiber.Ctx) error
}

// ResponseTransformer is implemented by a typed route's response type to change the response the handler
// returned before it is encoded, such as to mask fields. An error is returned as it is.
type ResponseTransformer interface {
	TransformResponse(c fiber.Ctx) error
}

var (
	requestTransformerType  = reflect.TypeFor[RequestTransformer]()
	responseTransformerType = reflect.TypeFor[ResponseTransformer]()
	xmlUnmarshalerType      = reflect.TypeFor[xml.Unmarshaler]()
	msgpackUnmarshalerType  = reflect.TypeFor[interface{ UnmarshalMsgpack([]byte) error }]()
	msgpUnmarshalerType     = reflect.TypeFor[interface{ UnmarshalMsg([]byte) ([]byte, error) }]()
)

// TypedOption configures [Typed].
type TypedOption func(*typedConfig)

type typedConfig struct {
	requestTransform  any
	responseTransform any
	sse               *sse.Config
	middleware        []any
	produces          []string
	errors            []ErrorDoc
	statuses          []int
	strict            bool // WithStrictBody: the route must have a JSON body, which rejects unknown fields
	strictAll         bool // WithStrict: unknown query parameters are rejected, and unknown fields of a JSON body
}

// WithStatus sets the statuses a typed route answers with, each documented with the response type: the first is
// the default, and a response that implements [StatusCoder] picks another per request. A status with no body
// (1xx, 204, 205, 304) is answered without one. Typed panics on a status outside 100–599, or on WithStatus with
// none. Default: 200, or 204 for an [Empty] response.
func WithStatus(statuses ...int) TypedOption {
	return func(c *typedConfig) {
		if len(statuses) == 0 {
			c.statuses = append(c.statuses, 0) // reported by Typed
		}
		c.statuses = append(c.statuses, statuses...)
	}
}

var statusCoderType = reflect.TypeFor[StatusCoder]()

// StatusCoder is implemented by the response type of a typed route that picks its status per request, such as
// 201 for a resource it created and 200 for one that existed: StatusCode returns it, or 0 for the default status
// of [WithStatus]. A status WithStatus does not list is sent all the same, but is not documented.
type StatusCoder interface {
	StatusCode() int
}

// WithMiddleware runs handlers before a typed route's handler, in order.
func WithMiddleware(handlers ...any) TypedOption {
	return func(c *typedConfig) { c.middleware = append(c.middleware, handlers...) }
}

// WithProduces sets the media types a typed route can answer with, in order of preference, and documents the
// response under each. With more than one, the route picks the first the Accept header accepts (the first when
// there is none), answers 406 Not Acceptable when it accepts none, before the request is bound or the handler
// runs, and sets Vary: Accept. A media type is encoded with the app's encoder for its format: JSON
// (application/json or a +json type), XML (application/xml, text/xml or a +xml type), CBOR (application/cbor
// or a +cbor type) or MessagePack (application/msgpack, application/vnd.msgpack or application/x-msgpack). CBOR
// and MessagePack need the app's CBOREncoder or MsgPackEncoder configured. Typed panics on another media type,
// and on XML for a response that is not a struct, which has no root element. Default: application/json.
func WithProduces(mediaTypes ...string) TypedOption {
	return func(c *typedConfig) { c.produces = append(c.produces, mediaTypes...) }
}

// WithStrictBody makes a typed route reject a JSON body with a field its request type does not have, or with data
// after the JSON value, answering 400, and documents its body schemas with additionalProperties: false. The body
// is decoded with encoding/json (with DisallowUnknownFields) instead of the app's JSONDecoder, and a body that is
// not JSON is answered with 415. A key named after a parameter field, which a typed route otherwise ignores, is
// an unknown field too. Typed panics when the route has no JSON body: a GET, HEAD, TRACE, OPTIONS or CONNECT
// route, a request type without body fields, or one bound from a form or XML.
func WithStrictBody() TypedOption {
	return func(c *typedConfig) { c.strict = true }
}

// WithStrict makes a typed route reject what its request type does not declare: a query parameter it has no
// field for answers 400, and, on a route with a JSON body, the body is strict as [WithStrictBody] makes it. Query
// names are matched as the binder matches them, case-insensitively, and by the name before a "[" or a ".", so
// ids[]=1 and filter[name]=x reach the fields ids and filter. Unlike WithStrictBody, it does not need a body, so
// it suits a GET route.
func WithStrict() TypedOption {
	return func(c *typedConfig) { c.strictAll = true }
}

// WithRequestTransform runs transform on a typed route's request once it is bound, after the request type's own
// [RequestTransformer] and before validation. Req must be the route's request type: Typed panics otherwise. An
// error is returned as it is.
func WithRequestTransform[Req any](transform func(c fiber.Ctx, req *Req) error) TypedOption {
	return func(c *typedConfig) { c.requestTransform = transform }
}

// WithResponseTransform runs transform on the response a typed route's handler returned, after the response
// type's own [ResponseTransformer] and before it is encoded. Res must be the route's response type: Typed panics
// otherwise. An error is returned as it is.
func WithResponseTransform[Res any](transform func(c fiber.Ctx, res *Res) error) TypedOption {
	return func(c *typedConfig) { c.responseTransform = transform }
}

// Typed registers a route whose handler takes its request as a struct and returns its response as a struct, and
// documents the route from those two types instead of from calls you repeat for each route: the parameters
// from the fields tagged `uri`, `query`, `header` and `cookie`, the request body from the fields bound from the
// body (`json`, `form`, `xml` or untagged), and the success response from Res. The request is bound as it is
// documented: a field is filled from the query, the path, a header or a cookie only when it carries that tag, and
// a field tagged only for a parameter is neither part of the body schema nor filled from the body. That is
// stricter than c.Bind().All, which also matches a field by its Go name in every source. Each source is decoded
// with only its own fields, so a key named after a field of another source is ignored, not rejected. A field tagged
// for the path and for another source has the path's value on a route with that parameter, so the handler gets the
// value a middleware checked with c.Params. A request that does not bind or validate is answered with 400, which a
// route that binds a body or parameters documents with or without a StructValidator.
//
// A request is bound, transformed ([RequestTransformer], then [WithRequestTransform]) and validated with the
// app's StructValidator; the handler's response is transformed ([ResponseTransformer], then
// [WithResponseTransform]) and encoded as JSON, or as the media type [WithProduces] negotiates.
//
// Handlers are not inspected for their types, so a plain handler has to be documented with Accepts, Returns and
// Params; Typed is the registration that does it for you. It returns the route's [RouteDoc], to document it
// further:
//
//	openapi.Typed(app, fiber.MethodPost, "/users", createUser, openapi.WithStatus(fiber.StatusCreated)).
//	    Summary("Create a user")
func Typed[Req, Res any](router fiber.Router, method, path string, handler func(c fiber.Ctx, req *Req) (*Res, error), options ...TypedOption) *RouteDoc {
	// The router keeps a method that RequestMethods lists as written ("Purge"); the checks below compare
	// with the uppercase names.
	registered := method
	method = utilsstrings.ToUpper(method)
	cfg := typedConfig{}
	for _, option := range options {
		option(&cfg)
	}
	// Checked now: a route the call panics for is not left registered.
	addErrors := docAddErrors(cfg.errors)
	empty := reflect.TypeFor[Res]() == reflect.TypeFor[Empty]()
	if len(cfg.statuses) == 0 {
		cfg.statuses = []int{fiber.StatusOK}
		if empty {
			cfg.statuses = []int{fiber.StatusNoContent}
		}
	}
	for _, status := range cfg.statuses {
		if status < 100 || status > 599 {
			panic("openapi: WithStatus needs statuses from 100 to 599, got " + strconv.Itoa(status) + " for " + method + " " + path)
		}
	}
	var bodyType reflect.Type // nil for an Empty response, which writes no body
	if !empty {
		bodyType = reflect.TypeFor[Res]()
	}
	encoders := newTypedEncoders(cfg.produces, bodyType)
	// A response that can never carry a body has nothing to negotiate: an Empty one, or one without a StatusCoder whose
	// first status, the one it always answers with, has none. A StatusCoder may pick any status, one with a body too.
	canHaveBody := !empty && (reflect.PointerTo(reflect.TypeFor[Res]()).Implements(statusCoderType) || !bodylessStatus(cfg.statuses[0]))
	negotiates := len(encoders) > 1 && canHaveBody
	// Each encoder offers the Content-Type it sends, parameters included: a plain range such as "application/json"
	// still matches it, and a range that excludes it ("application/json;charset=utf-8;q=0") excludes it.
	offers := make([]string, len(encoders))
	for i := range encoders {
		offers[i] = encoders[i].contentType
	}
	request := newTypedRequest[Req](method, path, &cfg)
	transformResponse := typedResponseTransform[Res](cfg.responseTransform)

	wrapped := func(c fiber.Ctx) error {
		encoder := &encoders[0]
		if negotiates {
			// Before the request is bound and the handler runs: a request that cannot be answered changes nothing.
			c.Vary(fiber.HeaderAccept)
			index := slices.Index(offers, c.Accepts(offers...))
			if index < 0 {
				return fiber.ErrNotAcceptable
			}
			encoder = &encoders[index]
		}
		req, err := request.read(c)
		if err != nil {
			return err
		}
		res, err := handler(c, req)
		if err != nil {
			return err
		}
		if res != nil {
			if err := transformResponse(c, res); err != nil {
				return err
			}
		}
		status := cfg.statuses[0]
		if coder, ok := any(res).(StatusCoder); ok && res != nil {
			if picked := coder.StatusCode(); picked != 0 {
				if picked < 100 || picked > 599 {
					return fmt.Errorf("openapi: %T.StatusCode returned %d, which is no HTTP status", res, picked)
				}
				status = picked
			}
		}
		if empty || res == nil || bodylessStatus(status) {
			// Send, not SendStatus: SendStatus writes the status text as the body of a status that allows one.
			return c.Status(status).Send(nil)
		}
		return encoder.encode(c.Status(status), res)
	}

	handlers := append(slices.Clone(cfg.middleware), wrapped)
	doc := Doc(router.Add([]string{registered}, path, handlers[0], handlers[1:]...))
	var consumes []string
	if request.binding.strict {
		// A strict route answers 415 to anything but JSON, whatever Config.DefaultConsumes says.
		consumes = []string{fiber.MIMEApplicationJSON}
	}
	documentTyped(doc, method, reflect.TypeFor[Req](), reflect.TypeFor[Res](), cfg.statuses, cfg.produces, consumes)
	handlerName := funcName(handler)
	doc.apply(func(op *Operation) {
		op.negotiates, op.handlerName, op.bindsRequest = negotiates, handlerName, request.binding.binds()
		op.strictBody, op.strictQuery = request.binding.strict, request.strictQuery != nil
		op.formBody = request.binding.formOnly
	})
	doc.apply(addErrors)
	return doc
}

// typedRequestTransform is the request transform of a typed route: the request type's RequestTransformer, then
// the one of WithRequestTransform. It panics when that one is for another request type.
func typedRequestTransform[Req any](option any) func(fiber.Ctx, *Req) error {
	return typedTransform[Req](option, requestTransformerType, "WithRequestTransform", func(c fiber.Ctx, v any) error {
		transformer, ok := v.(RequestTransformer)
		if !ok {
			return nil
		}
		return transformer.TransformRequest(c)
	})
}

// typedResponseTransform is the response transform of a typed route: the response type's ResponseTransformer,
// then the one of WithResponseTransform. It panics when that one is for another response type.
func typedResponseTransform[Res any](option any) func(fiber.Ctx, *Res) error {
	return typedTransform[Res](option, responseTransformerType, "WithResponseTransform", func(c fiber.Ctx, v any) error {
		transformer, ok := v.(ResponseTransformer)
		if !ok {
			return nil
		}
		return transformer.TransformResponse(c)
	})
}

// typedTransform combines the transform a type implements through iface, which own calls, with the one an option
// set, resolving both when the route is registered.
func typedTransform[T any](option any, iface reflect.Type, name string, own func(fiber.Ctx, any) error) func(fiber.Ctx, *T) error {
	var fn func(fiber.Ctx, *T) error
	if option != nil {
		var ok bool
		if fn, ok = option.(func(fiber.Ctx, *T) error); !ok {
			panic("openapi: " + name + " takes a func(fiber.Ctx, *" + reflect.TypeFor[T]().String() + ") error for this route, got " + reflect.TypeOf(option).String())
		}
	}
	implements := reflect.PointerTo(reflect.TypeFor[T]()).Implements(iface)
	if reflect.TypeFor[T]().Implements(iface) { // else the pointer declares it, which no embedded pointer promotes
		direct := own
		own = func(c fiber.Ctx, v any) error {
			var err error
			if nilErr := callPromoted(reflect.ValueOf(v).Elem(), iface, func() { err = direct(c, v) }); nilErr != nil {
				return nilErr
			}
			return err
		}
	}
	switch {
	case implements && fn != nil:
		return func(c fiber.Ctx, v *T) error {
			if err := own(c, v); err != nil {
				return err
			}
			return fn(c, v)
		}
	case implements:
		return func(c fiber.Ctx, v *T) error { return own(c, v) }
	case fn != nil:
		return fn
	default:
		return func(fiber.Ctx, *T) error { return nil }
	}
}

// callPromoted runs call, which calls the method of iface on v. If v has an embedded pointer or interface that is nil and
// has the method too, the method may be the promoted one, and its nil dereference becomes an error instead of a panic.
func callPromoted(v reflect.Value, iface reflect.Type, call func()) (err error) { //nolint:nonamedreturns // set by the deferred function
	if promotesThroughNil(v, iface, map[uintptr]bool{}) {
		defer func() {
			recovered := recover()
			if recovered == nil {
				return
			}
			cause, ok := recovered.(runtime.Error)
			if !ok || !strings.Contains(cause.Error(), "nil pointer") && !strings.Contains(cause.Error(), "using nil *") {
				panic(recovered)
			}
			err = fmt.Errorf("openapi: call the %s method of %s with a nil embedded field: %w", iface.Name(), v.Type(), cause)
		}()
	}
	call()
	return nil
}

// promotesThroughNil reports whether v embeds, at any depth, a nil pointer or interface that has the method of iface. It
// follows each pointer once, as embedded pointers can lead back.
func promotesThroughNil(v reflect.Value, iface reflect.Type, followed map[uintptr]bool) bool {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return true
		}
		if followed[v.Pointer()] {
			return false
		}
		followed[v.Pointer()] = true
		return promotesThroughNil(v.Elem(), iface, followed)
	case reflect.Interface:
		return v.IsNil() || promotesThroughNil(v.Elem(), iface, followed)
	case reflect.Struct:
		for i := range v.NumField() {
			field := v.Type().Field(i)
			if field.Anonymous && field.Type.Implements(iface) && promotesThroughNil(v.Field(i), iface, followed) {
				return true
			}
		}
	default:
	}
	return false
}

// validateTyped validates a bound request with the app's StructValidator, answering 400 when it fails: a
// [ValidationError] that names each field as the client sends it when the validator reports its fields.
func validateTyped(c fiber.Ctx, req any, reqType reflect.Type, bodyTag string, sources fieldSources) error {
	if reflect.ValueOf(req).Elem().Kind() != reflect.Struct {
		return nil
	}
	if validator := c.App().Config().StructValidator; validator != nil {
		if err := validator.Validate(req); err != nil {
			return validationFailed(err, reqType, bodyTag, sources, c.Route().Params)
		}
	}
	return nil
}

// typedEncoding is the format a typed route encodes its response in.
type typedEncoding uint8

const (
	encodeJSON typedEncoding = iota
	encodeXML
	encodeCBOR
	encodeMsgPack
)

// typedEncoder encodes a typed route's response as one media type.
type typedEncoder struct {
	offer       string // the media type without parameters, which Accept is matched against
	contentType string // the Content-Type sent
	encoding    typedEncoding
}

// newTypedEncoders returns the encoders of the media types a typed route produces, JSON when there are none. It
// panics on a media type no encoder handles, and on XML when res, the response type of a route that writes a body
// (nil for one that writes none), is not a struct.
func newTypedEncoders(mediaTypes []string, res reflect.Type) []typedEncoder {
	if len(mediaTypes) == 0 {
		return []typedEncoder{{offer: fiber.MIMEApplicationJSON, contentType: fiber.MIMEApplicationJSONCharsetUTF8, encoding: encodeJSON}}
	}
	encoders := make([]typedEncoder, 0, len(mediaTypes))
	for _, mediaType := range mediaTypes {
		mediaType = utils.TrimSpace(mediaType)
		base, _, _ := utils.CutByte(mediaType, ';')
		base = utilsstrings.ToLower(utils.TrimSpace(base))
		encoding, ok := encodingOf(base)
		if !ok {
			panic("openapi: WithProduces has no encoder for media type " + strconv.Quote(mediaType) + "; use a JSON, XML, CBOR or MessagePack media type")
		}
		if encoding == encodeXML && res != nil && derefType(res).Kind() != reflect.Struct {
			panic("openapi: WithProduces cannot encode " + res.String() + " as XML, which needs a struct for its root element")
		}
		if slices.ContainsFunc(encoders, func(e typedEncoder) bool { return e.offer == base }) {
			panic("openapi: WithProduces lists media type " + strconv.Quote(base) + " twice")
		}
		// A plain JSON or XML media type gets the charset fiber writes for it; one with parameters is sent as written.
		contentType := mediaType
		switch mediaType {
		case fiber.MIMEApplicationJSON:
			contentType = fiber.MIMEApplicationJSONCharsetUTF8
		case fiber.MIMEApplicationXML:
			contentType = fiber.MIMEApplicationXMLCharsetUTF8
		default:
		}
		encoders = append(encoders, typedEncoder{offer: base, contentType: contentType, encoding: encoding})
	}
	return encoders
}

// encodingOf is the format a media type, lower-cased and without parameters, is encoded in.
func encodingOf(base string) (typedEncoding, bool) {
	switch {
	case base == fiber.MIMEApplicationJSON || strings.HasSuffix(base, "+json"):
		return encodeJSON, true
	case base == fiber.MIMEApplicationXML || base == fiber.MIMETextXML || strings.HasSuffix(base, "+xml"):
		return encodeXML, true
	case base == fiber.MIMEApplicationCBOR || strings.HasSuffix(base, "+cbor"):
		return encodeCBOR, true
	case base == "application/msgpack" || base == fiber.MIMEApplicationMsgPack || base == "application/x-msgpack":
		return encodeMsgPack, true
	default:
		return 0, false
	}
}

// encode writes res as the encoder's media type.
func (e *typedEncoder) encode(c fiber.Ctx, res any) error {
	switch e.encoding {
	case encodeXML:
		if err := c.XML(res); err != nil {
			return err
		}
		c.Set(fiber.HeaderContentType, e.contentType)
		return nil
	case encodeCBOR:
		return c.CBOR(res, e.contentType)
	case encodeMsgPack:
		return c.MsgPack(res, e.contentType)
	default:
		return c.JSON(res, e.contentType)
	}
}

// documentTyped documents a route from its request and response types; consumes, when set, are the media types
// of the request body, which are otherwise picked from its tags.
func documentTyped(route *RouteDoc, method string, req, res reflect.Type, statuses []int, produces, consumes []string) {
	documentTypedRequest(route, method, req, consumes)
	if res == reflect.TypeFor[Empty]() {
		for _, status := range statuses {
			route.Response(status, "")
		}
		return
	}
	model := reflect.New(derefType(res)).Interface()
	for _, status := range statuses {
		route.Returns(status, model, produces...)
	}
}

// documentTypedRequest documents the parameters and the body of a typed route's request type; consumes, when set,
// replace the media types its tags pick for the body.
func documentTypedRequest(route *RouteDoc, method string, req reflect.Type, consumes []string) {
	models, body, media := typedRequestParts(method, req)
	if len(models) > 0 {
		route.apply(func(op *Operation) { op.ParameterModels = append(op.ParameterModels, models...) })
	}
	if body != nil {
		if consumes == nil {
			consumes = media
		}
		route.Accepts(body, consumes...)
		route.apply(func(op *Operation) { op.typedBody = derefType(req) })
	}
}

// typedRequestParts splits a request type as a typed route binds it: a parameter model for each location it has
// tagged fields for, and the body, with the media types its tags bind it from (none for JSON), unless method takes
// no body. A type that is not a struct has no parts.
func typedRequestParts(method string, req reflect.Type) (models []RouteParameterModel, body any, media []string) { //nolint:nonamedreturns // three results read better named
	reqType := derefType(req)
	if reqType.Kind() != reflect.Struct {
		return nil, nil, nil
	}
	model := reflect.New(reqType).Interface()
	for _, location := range [...]ParamLocation{ParamInPath, ParamInQuery, ParamInHeader, ParamInCookie} {
		if hasTaggedField(reqType, modelTagByLocation[location]) {
			// Only the fields tagged for the location: Typed binds nothing else from it, unlike Params,
			// which also documents an untagged field under its Go name.
			models = append(models, RouteParameterModel{In: location, Model: model, taggedOnly: true})
		}
	}
	if hasBodyFields(reqType) && !isBodylessMethod(method) {
		body, media = model, bodyMediaTypes(reqType)
	}
	return models, body, media
}

// bodyMediaTypes picks the media types a typed request body is documented under: the default (JSON) while a field
// is bound from a JSON body, otherwise the form or XML media types its tags bind it from.
func bodyMediaTypes(t reflect.Type) []string {
	tagged := func(tag string) func(*reflect.StructField) bool {
		return func(field *reflect.StructField) bool {
			value := field.Tag.Get(tag)
			return value != "" && value != "-"
		}
	}
	// A field with no json tag is bound from JSON by its Go name, unless a form or XML tag says where it comes from.
	jsonField := func(field *reflect.StructField) bool {
		switch field.Tag.Get(tagJSON) {
		case "-":
			return false
		case "":
			return !tagged(tagForm)(field) && !tagged(tagXML)(field) && !taggedForAnotherLocation(field, tagJSON)
		default:
			return true
		}
	}
	switch {
	case anyBodyField(t, jsonField):
		return nil
	case anyBodyField(t, tagged(tagForm)):
		return []string{fiber.MIMEApplicationForm, fiber.MIMEMultipartForm}
	case anyBodyField(t, tagged(tagXML)):
		return []string{fiber.MIMEApplicationXML}
	default:
		return nil
	}
}

// bodylessStatus reports whether a response with status has no body (RFC 9110: 1xx, 204, 205 and 304).
func bodylessStatus(status int) bool {
	return status < 200 || status == fiber.StatusNoContent || status == fiber.StatusResetContent || status == fiber.StatusNotModified
}

func isBodylessMethod(method string) bool {
	switch method {
	case fiber.MethodGet, fiber.MethodHead, fiber.MethodTrace, fiber.MethodOptions, fiber.MethodConnect:
		return true
	default:
		return false
	}
}

// hasTaggedField reports whether a struct, or one it embeds, has an exported field with the tag. An embedded
// struct is searched whatever its json tag: json:"-" hides it from a JSON body, not from the parameter binders.
func hasTaggedField(t reflect.Type, tag string) bool {
	descend := func(field *reflect.StructField) bool { return embedsParamStruct(field, tag) }
	return anyField(t, map[reflect.Type]bool{}, descend, func(field *reflect.StructField) bool { return field.Tag.Get(tag) != "" })
}

// hasBodyFields reports whether a struct has a field bound from the body: one with a body tag, or one with no
// tag for another location.
func hasBodyFields(t reflect.Type) bool { return anyBodyField(t, isBodyField) }

// anyBodyField reports whether a body can fill a field of t that matches. Only the UnmarshalJSON of t itself can fill
// one behind an unfillable embedded pointer.
func anyBodyField(t reflect.Type, match func(*reflect.StructField) bool) bool {
	decodesItself := unmarshalsJSON(t)
	descend := func(field *reflect.StructField) bool {
		return embedsBodyStruct(field) && (decodesItself || !unfillableEmbed(field))
	}
	return anyField(t, map[reflect.Type]bool{}, descend, match)
}

// isBodyField reports whether a field is bound from the body: it has a body tag other than "-", or no tag at all
// for another location. json:"-" only keeps a field out of a JSON body.
func isBodyField(field *reflect.StructField) bool {
	if hasBodyTag(field) {
		return true
	}
	if field.Tag.Get(tagJSON) == "-" {
		return false
	}
	return !taggedForAnotherLocation(field, tagJSON)
}

// embedsStruct reports whether a field embeds a struct whose fields are promoted to the parameter binders.
func embedsStruct(field *reflect.StructField) bool {
	return field.Anonymous && derefType(field.Type).Kind() == reflect.Struct
}

// unfillableEmbed reports whether a field embeds a pointer to an unexported struct. Encoders write the fields it
// promotes, but no decoder can allocate the struct, so a request cannot fill them: the binder ignores them, and
// encoding/json refuses them. They take their names from other fields all the same.
func unfillableEmbed(field *reflect.StructField) bool {
	return embedsStruct(field) && !field.IsExported() && field.Type.Kind() == reflect.Pointer
}

// embedsParamStruct reports whether a field embeds a struct whose fields are promoted to the binder of the tag:
// an embed tagged for it is a parameter of its own, as the document has it.
func embedsParamStruct(field *reflect.StructField, tag string) bool {
	return embedsStruct(field) && field.Tag.Get(tag) == ""
}

// embedsBodyStruct reports whether a field embeds a struct whose fields are promoted into a JSON body: a json
// tag with a name either hides it ("-") or makes it a nested object, and one of options only (",omitempty")
// promotes as no tag does.
func embedsBodyStruct(field *reflect.StructField) bool {
	name, _, _ := strings.Cut(field.Tag.Get(tagJSON), ",")
	return embedsStruct(field) && name == "" && !isParamEmbed(field) && !isFileField(field)
}

// isParamEmbed reports whether a field embeds a struct that is itself a parameter, which the body must not fill.
func isParamEmbed(field *reflect.StructField) bool {
	location, _ := parameterOf(field)
	return embedsStruct(field) && location != "" && !hasBodyTag(field)
}

// anyField reports whether a struct has an exported field that matches, searching the embedded structs descend accepts.
func anyField(t reflect.Type, seen map[reflect.Type]bool, descend, match func(*reflect.StructField) bool) bool {
	if t.Kind() != reflect.Struct || seen[t] {
		return false
	}
	seen[t] = true
	for i := range t.NumField() {
		field := t.Field(i)
		if descend(&field) {
			if anyField(derefType(field.Type), seen, descend, match) {
				return true
			}
			continue
		}
		if field.IsExported() && match(&field) {
			return true
		}
	}
	return false
}

// typedBinding is how a typed route fills its request: a view for the body and one for each location that has
// tagged fields.
type typedBinding struct {
	body *sourceView
	// paramOnly lists the types whose values the body decodes with their parameter-only fields still settable: a
	// type that decodes itself, or one a cycle kept from being rebuilt. Those fields are cleared after decoding.
	paramOnly  clearedTypes
	hiddenJSON hiddenJSONTypes
	files      clearedTypes  // the file fields, which only a form has content for
	root       reflect.Type  // the request type, when it decodes its own JSON (json.Unmarshaler); nil otherwise
	array      *typedBinding // reads a CBOR array into the request type, when cbor writes it as one; nil otherwise
	object     *typedBinding // reads any other CBOR body, when a struct in the request type is written as an array; nil otherwise
	form       *typedBinding // reads a form, when root decodes its own JSON; nil otherwise
	locations  []*locationView
	formOnly   bool // a form field is required, so a body in another format is refused and an empty one read as a form
	strict     bool // the JSON body rejects unknown fields
}

type locationView struct {
	view     *sourceView
	marks    func() reflect.Type       // of a path view: its markedView, made for the first request, once converters are set
	filled   atomic.Pointer[pathFills] // of a path view: what pathFields found last, nearly always for the one route
	location ParamLocation
}

// pathFills are the fields of a path view, by index, that the binder fills on a route with params.
type pathFills struct {
	params []string
	fields []int
}

// pathMark is the type of the fields of a markedView, and what the binder writes to those it fills. It is a type of its
// own so that no converter for strings (see binder.SetParserDecoder) applies.
type pathMark string

const pathFilled pathMark = "\x00path" // which no default in a tag equals

var pathMarkType = reflect.TypeFor[pathMark]()

func newTypedBinding(t reflect.Type, method string) *typedBinding {
	binding := &typedBinding{}
	t = derefType(t)
	if t.Kind() != reflect.Struct {
		return binding
	}
	for _, location := range typedLocations {
		if view := newLocationView(t, location); view != nil {
			source := &locationView{location: location, view: view}
			if location == ParamInPath {
				source.marks = sync.OnceValue(func() reflect.Type { return markedView(view.typ) })
			}
			binding.locations = append(binding.locations, source)
		}
	}
	if isBodylessMethod(method) || !hasBodyFields(t) {
		return binding
	}
	binding.body = newBodyView(t)
	if binding.body == nil && writtenAsArray(t) {
		binding.body = &sourceView{typ: reflect.TypeFor[struct{}]()} // only the array may have a field to read
	}
	switch {
	case unmarshalsJSON(t):
		// Its own UnmarshalJSON decides which keys mean what, so the body is decoded into the type itself.
		binding.decodeInto(t)
		if view := newBodyView(t); view != nil {
			binding.form = &typedBinding{body: view} // the form binder would ask for the fields of the parameters too
			binding.form.decodeView(false)
		}
		if binding.body == nil {
			binding.body = &sourceView{} // each field is behind an unfillable embedded pointer, so none is copied
		}
	case binding.body != nil:
		if arrays := binding.decodeView(false); arrays {
			binding.object = &typedBinding{body: newBodyView(t)}
			binding.object.decodeView(true)
		}
		if writtenAsArray(t) {
			// The items of the array are told apart by their place, which a view without some of the fields changes.
			binding.array = &typedBinding{body: newArrayView(t)}
			binding.array.decodeInto(t)
		}
	default:
	}
	return binding
}

// readForm has the required fields of a form required of any body. Only the form binder knows them, so it is asked which
// it misses in an empty form.
func (b *typedBinding) readForm() {
	view := cmp.Or(b.form, b).body
	if view.typ == nil { // no field that a form can fill
		return
	}
	var errs schema.MultiError
	if !errors.As(new(binder.FormBinding).Bind(&fasthttp.Request{}, reflect.New(view.typ).Interface()), &errs) {
		return
	}
	for _, err := range errs { // a default that the field cannot have is an error too
		if _, b.formOnly = err.(schema.EmptyFieldError); b.formOnly { //nolint:errorlint // schema returns it unwrapped
			return
		}
	}
}

// readStrict has the JSON body reject unknown fields. Files, which only a form fills, are among them, unless a type that
// is kept has them (isolateNested).
func (b *typedBinding) readStrict(t reflect.Type) {
	b.strict = true
	if b.root != nil {
		return
	}
	keep := func(field *reflect.StructField) bool { return isBodyField(field) && !isFileField(field) }
	b.body = cmp.Or(newSourceView(t, embedsBodyStruct, keep, bodyDecoders[:]), &sourceView{typ: reflect.TypeFor[struct{}]()})
	b.decodeView(false)
}

// decodeInto has the body decoded into the request type t itself, whose parameter-only fields are cleared after.
func (b *typedBinding) decodeInto(t reflect.Type) {
	b.root = t
	b.paramOnly = newClearedTypes(isParamOnlyField, t)
	b.hiddenJSON = newHiddenJSONTypes(t)
	b.files = newClearedTypes(isFileField, t)
}

// decodeView has the body decoded into the view, and reports whether that rebuilt a struct that cbor writes as an array
// (isolateNested).
func (b *typedBinding) decodeView(keepArrays bool) bool { //nolint:revive // flag-parameter: see isolateNested
	var arrays bool
	drops := isParamOnlyField
	if b.strict {
		drops = func(field *reflect.StructField) bool { return isParamOnlyField(field) || isFileField(field) }
	}
	b.paramOnly, arrays = b.body.isolateNested(drops, keepArrays)
	b.hiddenJSON = newHiddenJSONTypes(b.body.typ)
	b.files = newClearedTypes(isFileField, b.body.typ)
	return arrays
}

// clearIn clears what the decoder of mediaType set in v that the body must not fill.
func (b *typedBinding) clearIn(v reflect.Value, mediaType string) {
	b.paramOnly.clearIn(v)
	b.hiddenJSON.clearIn(v, mediaType)
	if tag := bodyTagOf(mediaType); tag != "" && tag != tagForm {
		b.files.clearIn(v)
	}
}

// forBody is the binding that decodes the body: that of a form, if JSON has its own; that of the CBOR array for any CBOR body but an object, which a view
// reads.
func (b *typedBinding) forBody(bind *fiber.Bind) *typedBinding {
	if b.form != nil && !b.strict && bodyTagOf(bind.DecoderMediaType()) == tagForm {
		return b.form
	}
	if (b.array == nil && b.object == nil) || b.strict || bind.DecoderMediaType() != fiber.MIMEApplicationCBOR {
		return b
	}
	object := cmp.Or(b.object, b)
	if b.array == nil {
		return object
	}
	body, err := bind.BodyBytes()
	if err != nil {
		return object
	}
	const majorTypeMap, majorTypeTag = 5, 6
	for len(body) > 0 && body[0]>>5 == majorTypeTag { // the decoder skips the tags in front of the body
		head := 1
		if size := body[0] & 0x1f; size >= 24 && size <= 27 { // the number of the tag is in the next 1, 2, 4 or 8 bytes
			head += 1 << (size - 24)
		}
		body = body[min(head, len(body)):]
	}
	if len(body) == 0 || body[0]>>5 == majorTypeMap {
		return object
	}
	return b.array
}

// readsFields reports whether the binding, which has a body, reads a field from it. That of a type whose fields only a
// CBOR array has does not, and any other body is ignored.
func (b *typedBinding) readsFields() bool {
	return b.root != nil || b.body.typ.NumField() > 0
}

// binds reports whether the route binds anything from the request, and so documents the 400 it answers to a request
// that does not bind. Even a field that is a plain string can fail: the decoder refuses a malformed query key and a
// header or cookie name too deep to decode, whichever field it names, and a path parameter under the settings of
// binder.SetParserDecoder, which can change after the route is registered.
func (b *typedBinding) binds() bool {
	return b.body != nil || len(b.locations) > 0
}

var typedLocations = [...]ParamLocation{ParamInPath, ParamInQuery, ParamInHeader, ParamInCookie}

// newLocationView is the view of the fields a typed route binds from a parameter location: those tagged for it,
// searching the embedded structs not tagged for it; nil when there are none.
func newLocationView(t reflect.Type, location ParamLocation) *sourceView {
	tag := modelTagByLocation[location]
	// The path fills the first field of a parameter whatever else names it, so no field it cannot fill takes its place.
	inPath := location == ParamInPath
	descend := func(field *reflect.StructField) bool {
		return embedsParamStruct(field, tag) && (!inPath || !unfillableEmbed(field))
	}
	keep := func(field *reflect.StructField) bool { return taggedFor(field, tag) }
	// The binder tells fields apart by their keys, so two of one Go name are both kept. Two of one key are as well,
	// unless they share the Go name and the type too: the binder fills the first of a type that it decodes.
	types := map[reflect.Type]int{} // a number for each, as two types can print the same name
	return newSourceView(t, descend, keep, []viewDecoder{{tag: tag, first: inPath, name: func(field *reflect.StructField) viewName {
		if _, ok := types[field.Type]; !ok {
			types[field.Type] = len(types)
		}
		return viewName{name: bindKey(field, tag) + "\x00" + field.Name + "\x00" + strconv.Itoa(types[field.Type])}
	}}})
}

// newBodyView is the view of the fields a typed route binds from the body; nil when there are none.
func newBodyView(t reflect.Type) *sourceView {
	return newSourceView(t, embedsBodyStruct, isBodyField, bodyDecoders[:])
}

// newArrayView is the view of the body fields that cbor reads from the items of an array, by the rules of cbor alone.
func newArrayView(t reflect.Type) *sourceView {
	descend := func(field *reflect.StructField) bool {
		name, _, _ := strings.Cut(fieldTag(field, tagCBOR), ",")
		return embedsStruct(field) && name == "" && !isParamEmbed(field)
	}
	return cmp.Or(newSourceView(t, descend, isBodyField, []viewDecoder{{tag: tagCBOR, name: cborFieldName}}), &sourceView{})
}

// viewDecoder is a decoder that fills a view, with the tag it names fields by and the name it reads each one under.
type viewDecoder struct {
	name   func(*reflect.StructField) viewName
	tag    string
	writes bool // it is an encoder, for which no embedded pointer is unfillable
	first  bool // of several fields at one depth, the first takes the name
}

// viewName is the name a decoder reads a field under, and whether a tag gave it. The name is "" for a field the decoder
// leaves out.
type viewName struct {
	name   string
	tagged bool
}

// bodyDecoders are the decoders that fill the view of the body, whose fields have a name for each of them. The first is
// JSON's.
var bodyDecoders = [...]viewDecoder{
	{tag: tagJSON, name: jsonFieldName},
	{tag: tagForm, name: formFieldName},
	{tag: tagXML, name: xmlFieldName},
	{tag: tagCBOR, name: cborFieldName},
	{tag: tagMsgPack, name: msgpackFieldName},
}

// cborFieldName names a field as github.com/fxamacker/cbor does: by its cbor tag, else by its json tag, else by its Go
// name. A tag that has only options counts as well when two fields share a name. An integer key (keyasint) is not the
// text key of the same digits, and has one name however it is written.
func cborFieldName(field *reflect.StructField) viewName {
	tag := fieldTag(field, tagCBOR)
	if tag == "-" {
		return viewName{}
	}
	name, options, _ := strings.Cut(tag, ",")
	if name == "" {
		name = field.Name
	}
	if slices.Contains(strings.Split(options, ","), "keyasint") {
		if key, err := strconv.Atoi(name); err == nil {
			name = strconv.Itoa(key)
		}
		name += cborKeyAsInt // no text key has a comma
	}
	return viewName{name: name, tagged: tag != ""}
}

// msgpackFieldName names a field as github.com/shamaton/msgpack does: by its msgpack tag, else by its Go name.
func msgpackFieldName(field *reflect.StructField) viewName {
	switch name, _, _ := strings.Cut(field.Tag.Get(tagMsgPack), ","); name {
	case "-":
		return viewName{}
	case "":
		return viewName{name: field.Name}
	default:
		return viewName{name: name, tagged: true}
	}
}

// jsonFieldName names a field as encoding/json does: by the name of its json tag, else by its Go name. A field
// json:"-" hides from JSON, read only from another body such as a form, so no JSON name can collide with it: it
// is told apart by its Go name, in a space of names of its own.
func jsonFieldName(field *reflect.StructField) viewName {
	tagName, _, _ := strings.Cut(field.Tag.Get(tagJSON), ",")
	switch tagName {
	case "-":
		return viewName{name: "\x00" + field.Name}
	case "":
		return viewName{name: field.Name}
	default:
		return viewName{name: tagName, tagged: true}
	}
}

// formFieldName names a field as the form binder does: by the key it reads the field under, which has no case.
func formFieldName(field *reflect.StructField) viewName {
	return viewName{name: bindKey(field, tagForm)}
}

// xmlFieldName names a field as encoding/xml tells fields apart. An attribute, the text and an element can share a
// name, so the kind of the field comes first, before a comma. The name of a wrapped element is its whole path, as in
// "list>item". No tag settles which of two fields takes a name, as encoding/xml refuses both. It leaves out the XMLName
// that names the element itself.
func xmlFieldName(field *reflect.StructField) viewName {
	if parseJSONTag(field, tagXML).skip || field.Type == xmlNameType {
		return viewName{}
	}
	name, options, _ := strings.Cut(field.Tag.Get(tagXML), ",")
	kind := ""
	for option := range strings.SplitSeq(options, ",") {
		switch option {
		case "attr", "chardata", "cdata":
			kind = option
		default:
		}
	}
	if strings.HasPrefix(name, ">") {
		name = field.Name + name // the wrapper is called like the field
	}
	if name == "" {
		name = untaggedName(field, tagXML)
	}
	if name == "" {
		name = field.Name
	}
	return viewName{name: kind + "," + name}
}

// bodyTags are the tags of the body decoders.
var bodyTags = [...]string{tagJSON, tagForm, tagXML, tagCBOR, tagMsgPack}

// bind fills req from the request. Fiber's binders match an untagged field by its Go name, in every source, so each
// source is decoded into a view that holds only the fields bound from it, and the view is copied into req: a
// client cannot set a body field from a header, a cookie or the query, nor a parameter from the body, and a key
// named after a field of another source is ignored instead of failing the request. A field tagged for several
// sources has the value of the path on a route with that parameter, and otherwise the first one that is not zero of
// the body, the path (a default of its tag), the query, a header and a cookie. It returns where the value of each
// field it set came from.
func (b *typedBinding) bind(c fiber.Ctx, req any) (fieldSources, error) {
	sources := fieldSources{}
	dst := reflect.ValueOf(req).Elem()
	if dst.Kind() != reflect.Struct {
		return sources, nil
	}
	// The views are validated as the whole request once bound; the setting a caller chose is put back after.
	bind := c.Bind()
	skipped := bind.ValidationSkipped()
	bind.SkipValidation(true)
	defer bind.SkipValidation(skipped)

	hasBody := false
	if b.body != nil {
		present, err := hasRequestBody(c)
		if err != nil {
			return nil, err
		}
		hasBody = present
	}
	decoder, decode := b, bind.Body
	switch {
	case hasBody:
		if tag := bodyTagOf(bind.DecoderMediaType()); b.formOnly && tag != "" && tag != tagForm {
			return nil, fiber.ErrUnsupportedMediaType
		}
		decoder = b.forBody(bind)
		hasBody = decoder.strict || decoder.readsFields() // without a field, a strict body rejects each
	case b.formOnly:
		decoder, hasBody, decode = cmp.Or(b.form, b), true, bind.Form
	default:
	}
	if hasBody && decoder.root != nil {
		decoded := reflect.New(decoder.root)
		mediaType := fiber.MIMEApplicationJSON
		if decoder.strict {
			body, err := readJSONBody(c)
			if err != nil {
				return nil, err
			}
			if err := decodeOneJSON(json.NewDecoder(bytes.NewReader(body)), decoded.Interface()); err != nil {
				return nil, typedBadRequest(err)
			}
		} else {
			if err := decode(decoded.Interface()); err != nil {
				return nil, typedBadRequest(err)
			}
			mediaType = bind.DecoderMediaType()
		}
		decoder.clearIn(decoded.Elem(), mediaType)
		// Only the body's fields: a parameter field its UnmarshalJSON set is left to the parameter's source.
		decoder.body.copyFieldsInto(dst, decoded.Elem(), sources)
	} else if hasBody {
		view := reflect.New(decoder.body.typ)
		mediaType := fiber.MIMEApplicationJSON
		if decoder.strict {
			if err := decodeStrictJSON(c, view.Interface()); err != nil {
				return nil, err
			}
		} else {
			if err := decode(view.Interface()); err != nil {
				return nil, typedBadRequest(err)
			}
			mediaType = bind.DecoderMediaType()
		}
		decoder.clearIn(view.Elem(), mediaType)
		decoder.body.copyInto(dst, view.Elem(), sources, locationBody)
	}
	for _, source := range b.locations {
		view := reflect.New(source.view.typ)
		var err error
		switch source.location {
		case ParamInPath:
			err = bind.URI(view.Interface())
		case ParamInQuery:
			err = bind.Query(view.Interface())
		case ParamInHeader:
			err = bind.Header(view.Interface())
		case ParamInCookie:
			err = bind.Cookie(view.Interface())
		default:
		}
		if err != nil {
			return nil, typedBadRequest(err)
		}
		if source.location == ParamInPath {
			if err := source.copyParams(dst, view.Elem(), sources, c.Route().Params); err != nil {
				return nil, err
			}
		}
		source.view.copyInto(dst, view.Elem(), sources, string(source.location))
	}
	return sources, nil
}

// copyParams copies the fields that the binder filled from params, the parameters of the route, into dst, over what the
// body set: a handler before the typed one may have checked the parameter with c.Params, and the request must hold the
// value it checked. That goes for a zero value too, and recording its source keeps the later sources from filling it.
func (l *locationView) copyParams(dst, view reflect.Value, sources fieldSources, params []string) error {
	fields, err := l.pathFields(params)
	if err != nil {
		return err
	}
	for _, i := range fields {
		path := l.view.paths[i]
		allocatedField(dst, path).Set(view.Field(i))
		sources[fieldPathKey(path)] = string(ParamInPath)
	}
	return nil
}

// pathFields returns the fields that the binder fills from params. It has the binder say so, which alone knows the
// field of a parameter that several fields name, or that names a field of a type it does not decode.
func (l *locationView) pathFields(params []string) ([]int, error) {
	if last := l.filled.Load(); last != nil && slices.Equal(last.params, params) {
		return last.fields, nil
	}
	marks := reflect.New(l.marks())
	filled := func(string, ...string) string { return string(pathFilled) }
	if err := new(binder.URIBinding).Bind(params, filled, marks.Interface()); err != nil {
		return nil, fmt.Errorf("openapi: find the fields of the path parameters: %w", err)
	}
	var fields []int
	for i := range l.view.paths {
		if mark, ok := reflect.TypeAssert[pathMark](marks.Elem().Field(i)); ok && mark == pathFilled {
			fields = append(fields, i)
		}
	}
	l.filled.Store(&pathFills{params: params, fields: fields})
	return fields, nil
}

// markedView returns view, the type of a path view, with a pathMark in place of each field that the binder can fill. It
// can when it reports a required field of that type as missing, as it does not know of any other.
func markedView(view reflect.Type) reflect.Type {
	fields := make([]reflect.StructField, view.NumField())
	for i := range fields {
		fields[i] = view.Field(i)
		probe := reflect.StructOf([]reflect.StructField{{Name: "F", Type: fields[i].Type, Tag: `uri:"f,required"`}})
		if new(binder.URIBinding).Bind(nil, nil, reflect.New(probe).Interface()) != nil {
			fields[i].Type = pathMarkType
		}
	}
	return reflect.StructOf(fields)
}

// sourceView is a struct type that holds only the fields one source binds, with the fields of embedded structs
// promoted to the top as the decoders promote them, and the index path of each field in the request struct.
type sourceView struct {
	typ   reflect.Type
	paths [][]int
}

// newSourceView builds the view of the fields of t that keep accepts, searching the embedded structs descend accepts;
// nil when no field is kept. Each decoder tells the fields apart by the name it reads them under (dominantFields), and
// a field is in the view when at least one decoder reads it. A "-" in its tag keeps the other decoders from it. For
// example, a form fills two fields that share a JSON name but have different form names, and JSON fills neither. A field
// behind an unfillable embedded pointer is not in the view, but keeps the decoders from the fields it hides.
func newSourceView(t reflect.Type, descend, keep func(*reflect.StructField) bool, decoders []viewDecoder) *sourceView {
	var candidates []viewCandidate
	// Breadth first, a level per depth. A type two embeds reach at one depth is walked once and counted twice, so
	// each of its fields is a candidate twice and ambiguous, as for encoding/json, and a chain of diamonds stays
	// linear; a type reached at a shallower depth already is not walked again, as its fields there hide these.
	type node struct {
		t      reflect.Type
		prefix []int
		count  int
	}
	level := []node{{t: t, count: 1}}
	expanded := map[reflect.Type]bool{t: true}
	for depth := 0; len(level) > 0; depth++ {
		var next []node
		queued := make(map[reflect.Type]int)
		for _, n := range level {
			for i := range n.t.NumField() {
				field := n.t.Field(i)
				path := append(slices.Clip(n.prefix), i)
				if descend(&field) {
					embedded := derefType(field.Type)
					if expanded[embedded] {
						continue
					}
					if k, ok := queued[embedded]; ok {
						next[k].count = min(next[k].count+n.count, 2)
						continue
					}
					queued[embedded] = len(next)
					next = append(next, node{t: embedded, prefix: path, count: n.count})
					continue
				}
				if field.IsExported() && keep(&field) {
					for range n.count {
						candidates = append(candidates, viewCandidate{field: field, path: path, depth: depth})
					}
				}
			}
		}
		if len(decoders) == 1 && decoders[0].tag == tagCBOR { // it ignores a type reached twice, but not the same one below
			next = slices.DeleteFunc(next, func(n node) bool { return n.count > 1 })
		}
		for _, n := range next {
			expanded[n.t] = true
		}
		level = next
	}

	dominant := make([]map[string]int, len(decoders))
	// reads reports whether decoder d reads candidate i: no other candidate takes its name.
	reads := func(d, i int) bool {
		winner, ok := dominant[d][decoders[d].name(&candidates[i].field).name]
		return ok && winner == i
	}
	for d := range decoders {
		dominant[d] = dominantFields(candidates, &decoders[d])
		switch decoders[d].tag {
		case tagXML:
			hideOverlappingElements(candidates, dominant[d])
		case tagMsgPack:
			keepGoNames(candidates, dominant[d], func(i int) bool { return reads(0, i) })
		default:
		}
	}
	// hides reports whether decoder d is kept from candidate i, because another candidate takes its name or because the
	// field is in the view only for another decoder. When fields the first decoder reads share a name of decoder d and
	// none of them takes it, d is left to pick, as it does in a struct that declares them side by side: the form binder
	// reads the first, and encoding/xml refuses them.
	hides := func(d, i int) bool {
		if reads(d, i) {
			return false
		}
		winner, ok := dominant[d][decoders[d].name(&candidates[i].field).name]
		return !reads(0, i) || (ok && winner != noField)
	}
	var kept []int
	reserved := map[string]bool{}
	for i := range candidates {
		if !decoders[0].writes && pathHas(t, candidates[i].path, unfillableEmbed) {
			continue
		}
		for d := range decoders {
			if reads(d, i) {
				kept = append(kept, i)
				reserved[candidates[i].field.Name] = true
				break
			}
		}
	}
	view := &sourceView{}
	fields := make([]reflect.StructField, 0, len(kept))
	used := map[string]bool{}
	for _, i := range kept {
		field := candidates[i].field
		viewField := reflect.StructField{Name: field.Name, Type: field.Type, Tag: field.Tag}
		var hidden []string
		for d := range decoders {
			if hides(d, i) {
				hidden = append(hidden, decoders[d].tag)
			}
		}
		if used[field.Name] {
			// Two kept fields share a Go name under different decoded names (Left.ID as "left", Right.ID as
			// "right"): this one takes a Go name no kept field has, and its tags keep the decoded name.
			for n := 1; ; n++ {
				if name := field.Name + "_" + strconv.Itoa(n); !reserved[name] && !used[name] {
					viewField.Name = name
					break
				}
			}
		}
		if len(hidden) > 0 || viewField.Name != field.Name {
			viewField.Tag = viewTag(&field, decoders, hidden)
		}
		used[viewField.Name] = true
		fields = append(fields, viewField)
		view.paths = append(view.paths, candidates[i].path)
	}
	if len(fields) == 0 {
		return nil
	}
	view.typ = reflect.StructOf(fields)
	return view
}

// viewCandidate is a field a view may keep: its index path in the request struct, and how deep it is embedded.
type viewCandidate struct {
	path  []int
	field reflect.StructField
	depth int
}

// noField marks a name that no field takes.
const noField = -1

// dominantFields maps each name a decoder reads to the index of the candidate it reads under it. As in encoding/json, a
// shallower field hides a deeper one of the same name. Of several at one depth, the only one named by a tag wins;
// otherwise they hide each other and the name maps to noField. The form binder reads the first of those that one struct
// declares, so the others do not count, and the path view the first of all. The candidates are in the order of their depth.
func dominantFields(candidates []viewCandidate, decoder *viewDecoder) map[string]int {
	type rank struct {
		index  int
		tagged bool
	}
	leaders := make(map[string]rank, len(candidates))
	dominant := make(map[string]int, len(candidates))
	for i := range candidates {
		name := decoder.name(&candidates[i].field)
		if name.name == "" {
			continue
		}
		leader, seen := leaders[name.name]
		sameDepth := candidates[i].depth == candidates[leader.index].depth
		switch {
		case !seen || (sameDepth && name.tagged && !leader.tagged):
			leaders[name.name] = rank{index: i, tagged: name.tagged}
			dominant[name.name] = i
		case !sameDepth || name.tagged != leader.tagged:
		case decoder.first || (decoder.tag == tagForm && declaredBeside(candidates[leader.index].path, candidates[i].path)):
		default:
			dominant[name.name] = noField
		}
	}
	return dominant
}

// declaredBeside reports whether two index paths lead to two fields of the same struct.
func declaredBeside(a, b []int) bool {
	last := len(a) - 1
	return len(a) == len(b) && slices.Equal(a[:last], b[:last]) && a[last] != b[last]
}

// keepGoNames gives a name that several fields share, and none takes, to the first of them that the JSON decoder reads.
// It is for MessagePack, which reads an untagged field under its Go name. Only one field of the view can keep that name,
// so MessagePack would tell the fields apart where it cannot in t. Fields that share the name of a tag stay ambiguous.
func keepGoNames(candidates []viewCandidate, dominant map[string]int, readByJSON func(i int) bool) {
	tagged := map[string]bool{}
	for i := range candidates {
		if name := msgpackFieldName(&candidates[i].field); name.tagged {
			tagged[name.name] = true
		}
	}
	for i := range candidates {
		name := msgpackFieldName(&candidates[i].field).name
		if winner, ok := dominant[name]; ok && winner == noField && !tagged[name] && readByJSON(i) {
			dominant[name] = i
		}
	}
}

// hideOverlappingElements hides from XML each field whose element holds the one of a shallower field, or is held by it.
// For example, "list" and "list>item" both read the element list, which encoding/xml refuses in one struct. dominant
// maps the names of the fields, by xmlFieldName, and gets the shallower field for a hidden one.
func hideOverlappingElements(candidates []viewCandidate, dominant map[string]int) {
	type element struct {
		path  string
		index int
	}
	var read []element
	for i := range candidates {
		path := xmlFieldName(&candidates[i].field).name
		winner, ok := dominant[path]
		if !ok || (winner != i && winner != noField) {
			continue
		}
		over := slices.IndexFunc(read, func(other element) bool {
			return candidates[other.index].depth < candidates[i].depth &&
				(strings.HasPrefix(path, other.path+">") || strings.HasPrefix(other.path, path+">"))
		})
		switch {
		case over >= 0:
			dominant[path] = read[over].index
		case winner == i:
			read = append(read, element{path: path, index: i})
		default:
		}
	}
}

// untaggedName is the name the decoder of tag reads a field under when its tag gives none. That is its Go name, except
// that encoding/xml takes the name from the XMLName of the field's type. It is "" for an XML field without a name,
// which holds the text of the element or what no other field takes. Any other name in the xml tag of these fields fails
// every XML body.
func untaggedName(field *reflect.StructField, tag string) string {
	if tag != tagXML {
		return field.Name
	}
	_, options, _ := strings.Cut(field.Tag.Get(tagXML), ",")
	for option := range strings.SplitSeq(options, ",") {
		switch option {
		case "chardata", "cdata", "innerxml", "comment", "any":
			return ""
		default:
		}
	}
	if t := derefType(field.Type); t.Kind() == reflect.Struct {
		if xmlName, ok := t.FieldByName(xmlRootField); ok && len(xmlName.Index) == 1 {
			if name, _, _ := strings.Cut(xmlName.Tag.Get(tagXML), ","); name != "" {
				return name
			}
		}
	}
	return field.Name
}

// viewTag returns the tag of a field in a view that renames it or keeps a decoder from it. It is "-" for the decoders
// whose tags hidden lists. The others get the untaggedName where the tag has no name, so each still reads the field by
// the name it had. The tag is parsed into its entries, as reflect reads it, and written back, so an entry spelled with
// escapes ("\x2comitempty") is found by its value.
func viewTag(field *reflect.StructField, decoders []viewDecoder, hidden []string) reflect.StructTag {
	type entry struct{ key, value string }
	var entries []entry
	for rest := string(field.Tag); ; {
		rest = strings.TrimLeft(rest, " ")
		colon := strings.IndexByte(rest, ':')
		if colon <= 0 || colon+1 >= len(rest) || rest[colon+1] != '"' {
			break
		}
		quoted, err := strconv.QuotedPrefix(rest[colon+1:])
		if err != nil {
			break
		}
		value, err := strconv.Unquote(quoted)
		if err != nil {
			break
		}
		entries = append(entries, entry{key: rest[:colon], value: value})
		rest = rest[colon+1+len(quoted):]
	}
	for d := range decoders {
		key := decoders[d].tag
		i := slices.IndexFunc(entries, func(e entry) bool { return e.key == key })
		if i < 0 {
			i = len(entries)
			entries = append(entries, entry{key: key, value: fieldTag(field, key)})
		}
		name, options, hasOptions := strings.Cut(entries[i].value, ",")
		switch {
		case slices.Contains(hidden, key):
			entries[i].value = "-"
		case name == "":
			entries[i].value = untaggedName(field, key)
			if hasOptions {
				entries[i].value += "," + options
			}
		default:
		}
	}
	parts := make([]string, len(entries))
	for i, e := range entries {
		parts[i] = e.key + ":" + strconv.Quote(e.value)
	}
	return reflect.StructTag(strings.Join(parts, " "))
}

// copyFieldsInto copies the fields of the view's paths from src, a value of the request type, into dst, keeping a
// value dst already holds.
func (v *sourceView) copyFieldsInto(dst, src reflect.Value, sources fieldSources) {
	for _, path := range v.paths {
		value, ok := fieldAt(src, path)
		if !ok || value.IsZero() {
			continue
		}
		if target := allocatedField(dst, path); target.IsZero() {
			target.Set(value)
			sources[fieldPathKey(path)] = locationBody
		}
	}
}

// fieldAt returns the field at path in v, or false through a nil pointer.
func fieldAt(v reflect.Value, path []int) (reflect.Value, bool) {
	for depth, index := range path {
		if depth > 0 && v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return reflect.Value{}, false
			}
			v = v.Elem()
		}
		v = v.Field(index)
	}
	return v, true
}

// isolateNested rebuilds the type of each body field that holds, at any depth, a struct with a field that drops accepts,
// such as one bound only from a parameter, leaving that field out, so the body cannot set it inside a nested value
// either, as the body schema leaves it out. A type that cannot be rebuilt is kept: one that decodes itself keeps its
// decoder, one that is part of a recursive type is not rebuilt, and one with an unexported embedded struct keeps its
// promoted fields. It returns those of them that reach such a field, whose values have the field cleared once decoded,
// and whether it rebuilt a struct that cbor writes as an array. A rebuilt one has neither the option nor all the items of the array,
// so the view for a CBOR body keeps it with keepArrays.
func (v *sourceView) isolateNested(drops func(*reflect.StructField) bool, keepArrays bool) (clearedTypes, bool) { //nolint:revive // flag-parameter: the two views differ in this alone
	b := newBodyTypes(drops)
	b.keepArrays = keepArrays
	fields := make([]reflect.StructField, v.typ.NumField())
	changed := false
	for i := range fields {
		fields[i] = v.typ.Field(i)
		if rebuilt, ok := b.rebuild(fields[i].Type); ok {
			fields[i].Type = rebuilt
			changed = true
		}
	}
	if changed {
		v.typ = reflect.StructOf(fields)
	}
	b.dropped.prepare(v.typ)
	return b.dropped, b.arrays
}

// bodyTypes rebuilds the types of body values without the fields that drops accepts. Each type is analyzed once, and
// its result reused wherever it appears again, so a model that reuses a type in many fields costs its size, not the
// number of its paths. A type that is part of a recursive type is found before rebuilding (recursiveTypes) and kept.
type bodyTypes struct {
	done      map[reflect.Type]rebuiltType
	recursive map[reflect.Type]bool
	analyzed  map[reflect.Type]bool // the types recursiveTypes has looked at
	drops     func(*reflect.StructField) bool
	dropped   clearedTypes // the kept types that have such a field

	keepArrays bool // keep a struct that cbor writes as an array
	arrays     bool // such a struct was rebuilt
}

type rebuiltType struct {
	typ     reflect.Type
	changed bool
}

func newBodyTypes(drops func(*reflect.StructField) bool) *bodyTypes {
	return &bodyTypes{
		done:      map[reflect.Type]rebuiltType{},
		recursive: map[reflect.Type]bool{},
		analyzed:  map[reflect.Type]bool{},
		drops:     drops,
		dropped:   newClearedTypes(drops),
	}
}

// decodesItself reports whether a type decodes its own JSON or text, so its form is its own business.
func decodesItself(t reflect.Type) bool {
	return t == timeType || unmarshalsJSON(t) || implementsMarshaler(t, textUnmarshalerType)
}

// unmarshalsJSON reports whether encoding/json leaves the decoding of t to a method of t.
func unmarshalsJSON(t reflect.Type) bool {
	return implementsMarshaler(t, jsonUnmarshalerType) || unmarshalsJSONFrom(t)
}

// decodesFormat reports whether t implements its own decoder for the request's decoded body mediaType.
func decodesFormat(t reflect.Type, mediaType string) bool {
	switch mediaType {
	case fiber.MIMEApplicationXML, fiber.MIMETextXML:
		return implementsMarshaler(t, xmlUnmarshalerType) || implementsMarshaler(t, textUnmarshalerType)
	case fiber.MIMEApplicationMsgPack:
		return implementsMarshaler(t, msgpackUnmarshalerType) || implementsMarshaler(t, msgpUnmarshalerType)
	case fiber.MIMEApplicationForm, fiber.MIMEMultipartForm:
		return implementsMarshaler(t, textUnmarshalerType)
	default:
		return false
	}
}

// bodyTypeChildren are the types a value of t holds that a rebuild descends into.
func bodyTypeChildren(t reflect.Type) []reflect.Type {
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
		return []reflect.Type{t.Elem()}
	case reflect.Struct:
		children := make([]reflect.Type, 0, t.NumField())
		for i := range t.NumField() {
			if field := t.Field(i); field.IsExported() || promotedEmbed(&field) {
				children = append(children, field.Type)
			}
		}
		return children
	default:
		return nil
	}
}

// recursiveTypes marks the types reachable from t that are part of a cycle, with Tarjan's strongly connected
// components: a component of several types, or one type that holds itself. A type that decodes itself is a leaf.
func (b *bodyTypes) recursiveTypes(t reflect.Type) {
	if b.analyzed[t] {
		return
	}
	index := map[reflect.Type]int{}
	low := map[reflect.Type]int{}
	onStack := map[reflect.Type]bool{}
	var stack []reflect.Type
	var visit func(t reflect.Type)
	visit = func(t reflect.Type) {
		index[t], low[t] = len(index), len(index)
		stack = append(stack, t)
		onStack[t] = true
		selfLoop := false
		if !decodesItself(t) {
			for _, child := range bodyTypeChildren(t) {
				if child == t {
					selfLoop = true
				}
				if b.analyzed[child] {
					continue
				}
				if _, seen := index[child]; !seen {
					visit(child)
					low[t] = min(low[t], low[child])
				} else if onStack[child] {
					low[t] = min(low[t], index[child])
				}
			}
		}
		if low[t] != index[t] {
			return
		}
		var component []reflect.Type
		for {
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			onStack[top] = false
			component = append(component, top)
			if top == t {
				break
			}
		}
		for _, member := range component {
			b.analyzed[member] = true
			if len(component) > 1 || selfLoop {
				b.recursive[member] = true
			}
		}
	}
	visit(t)
}

// rebuild returns t with every struct it reaches rebuilt without the fields that drops accepts, and true
// when that changed anything.
func (b *bodyTypes) rebuild(t reflect.Type) (reflect.Type, bool) {
	if done, ok := b.done[t]; ok {
		return done.typ, done.changed
	}
	b.recursiveTypes(t)
	result := rebuiltType{typ: t}
	switch {
	case decodesItself(t), b.recursive[t]:
		// A type that decodes itself keeps its decoder, and a recursive one cannot be rebuilt: such fields of
		// theirs are cleared after decoding instead.
		b.dropped.mark(t)
	default:
		result.typ, result.changed = b.rebuildKind(t)
	}
	b.done[t] = result
	return result.typ, result.changed
}

func (b *bodyTypes) rebuildKind(t reflect.Type) (reflect.Type, bool) {
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
		elem, changed := b.rebuild(t.Elem())
		if !changed {
			return t, false
		}
		switch t.Kind() {
		case reflect.Pointer:
			return reflect.PointerTo(elem), true
		case reflect.Slice:
			return reflect.SliceOf(elem), true
		case reflect.Array:
			return reflect.ArrayOf(t.Len(), elem), true
		default:
			return reflect.MapOf(t.Key(), elem), true
		}
	case reflect.Struct:
		return b.rebuildStruct(t)
	default:
		return t, false
	}
}

func (b *bodyTypes) rebuildStruct(t reflect.Type) (reflect.Type, bool) {
	asArray := writtenAsArray(t)
	if asArray && b.keepArrays {
		b.dropped.mark(t)
		return t, false
	}
	fields := make([]reflect.StructField, 0, t.NumField())
	changed := false
	for i := range t.NumField() {
		field := t.Field(i)
		if !field.IsExported() {
			if field.Anonymous {
				// Its promoted fields cannot be kept in a rebuilt struct, so the struct is kept, and those
				// fields are cleared after decoding.
				b.dropped.mark(t)
				return t, false
			}
			continue // encoding/json ignores it, so a rebuilt struct leaves it out
		}
		if b.drops(&field) {
			changed = true
			continue
		}
		if rebuilt, fieldChanged := b.rebuild(field.Type); fieldChanged {
			field.Type = rebuilt
			changed = true
		}
		fields = append(fields, reflect.StructField{Name: field.Name, Type: field.Type, Tag: field.Tag, Anonymous: field.Anonymous})
	}
	if !changed {
		return t, false
	}
	b.arrays = b.arrays || asArray
	return reflect.StructOf(fields), true
}

// promotedEmbed reports whether field is an unexported embedded struct whose exported fields encoding/json decodes:
// as the outer struct's own without a name in its json tag, and as a nested object under one. A pointer to an
// unexported struct is not, since the decoder cannot allocate one.
func promotedEmbed(field *reflect.StructField) bool {
	return !field.IsExported() && field.Anonymous && field.Type.Kind() == reflect.Struct && !isHiddenBodyField(field)
}

// isParamOnlyField reports whether a struct field is bound only from a parameter, never from the body.
func isParamOnlyField(field *reflect.StructField) bool {
	return field.Tag.Get(tagJSON) != "-" && !isBodyField(field)
}

// isHiddenBodyField reports whether a struct field is hidden from every body: tagged json:"-" with no other body tag.
func isHiddenBodyField(field *reflect.StructField) bool {
	return field.Tag.Get(tagJSON) == "-" && !isBodyField(field)
}

type hiddenStructPlan struct {
	hiddenFields []int // exported json:"-" fields to zero directly
	hiddenEmbeds []int // unexported anonymous struct embeds tagged json:"-"
	walkFields   []int // exported fields and promoted embeds to recurse into
}

// hiddenJSONTypes clears nested json:"-" fields (and unexported embeds tagged json:"-") after non-JSON body
// decoding, without rebuilding structs with reflect.StructOf. Types with their own custom body decoder for the
// decoded media type are skipped so derived fields they set themselves stay intact.
type hiddenJSONTypes struct {
	reaches map[reflect.Type]bool
	plans   map[reflect.Type]hiddenStructPlan
}

func newHiddenJSONTypes(root reflect.Type) hiddenJSONTypes {
	h := hiddenJSONTypes{
		reaches: map[reflect.Type]bool{},
		plans:   map[reflect.Type]hiddenStructPlan{},
	}
	seen := map[reflect.Type]bool{}
	var prepare func(t reflect.Type)
	prepare = func(t reflect.Type) {
		if seen[t] {
			return
		}
		seen[t] = true
		if h.reach(t) && t.Kind() == reflect.Struct {
			var plan hiddenStructPlan
			for i := range t.NumField() {
				field := t.Field(i)
				if !field.IsExported() {
					if field.Anonymous && field.Type.Kind() == reflect.Struct {
						if isHiddenBodyField(&field) {
							plan.hiddenEmbeds = append(plan.hiddenEmbeds, i)
						} else if promotedEmbed(&field) && h.reach(field.Type) {
							plan.walkFields = append(plan.walkFields, i)
						}
					}
					continue
				}
				if isHiddenBodyField(&field) {
					plan.hiddenFields = append(plan.hiddenFields, i)
					continue
				}
				if h.reach(field.Type) {
					plan.walkFields = append(plan.walkFields, i)
				}
			}
			h.plans[t] = plan
		}
		for _, child := range bodyTypeChildren(t) {
			prepare(child)
		}
	}
	prepare(root)
	if !h.reaches[root] {
		return hiddenJSONTypes{}
	}
	return h
}

func (h hiddenJSONTypes) reach(t reflect.Type) bool {
	if known, ok := h.reaches[t]; ok {
		return known
	}
	found := false
	visited := map[reflect.Type]bool{}
	var walk func(t reflect.Type)
	walk = func(t reflect.Type) {
		if found || visited[t] || t == timeType {
			return
		}
		visited[t] = true
		switch t.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
			walk(t.Elem())
		case reflect.Struct:
			for i := range t.NumField() {
				field := t.Field(i)
				if !field.IsExported() {
					if field.Anonymous && field.Type.Kind() == reflect.Struct {
						if isHiddenBodyField(&field) {
							found = true
							return
						}
						if promotedEmbed(&field) {
							walk(field.Type)
						}
					}
					continue
				}
				if isHiddenBodyField(&field) {
					found = true
					return
				}
				walk(field.Type)
			}
		default:
		}
	}
	walk(t)
	h.reaches[t] = found
	return found
}

func (h hiddenJSONTypes) clearIn(v reflect.Value, mediaType string) {
	if len(h.reaches) == 0 || mediaType == fiber.MIMEApplicationJSON || mediaType == fiber.MIMEApplicationCBOR {
		return // these decoders follow the json tag
	}
	visited := map[uintptr]bool{}
	if mediaType == fiber.MIMEApplicationForm || mediaType == fiber.MIMEMultipartForm {
		h.clearFields(v, mediaType, visited) // the binder calls UnmarshalText on fields only, not on the body itself
		return
	}
	h.clearValue(v, mediaType, visited)
}

func (h hiddenJSONTypes) clearValue(v reflect.Value, mediaType string, visited map[uintptr]bool) {
	t := v.Type()
	if !h.reaches[t] || decodesFormat(t, mediaType) {
		return
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() || visited[v.Pointer()] {
			return
		}
		visited[v.Pointer()] = true
		h.clearValue(v.Elem(), mediaType, visited)
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			h.clearValue(v.Index(i), mediaType, visited)
		}
	case reflect.Map:
		rewriteMap(v, func(elem reflect.Value) { h.clearValue(elem, mediaType, visited) })
	case reflect.Struct:
		h.clearFields(v, mediaType, visited)
	default:
	}
}

func (h hiddenJSONTypes) clearFields(v reflect.Value, mediaType string, visited map[uintptr]bool) {
	plan := h.plans[v.Type()]
	for _, i := range plan.hiddenFields {
		if fv := v.Field(i); fv.CanSet() {
			fv.SetZero()
		}
	}
	for _, i := range plan.hiddenEmbeds {
		zeroExportedFields(v.Field(i))
	}
	for _, i := range plan.walkFields {
		h.clearValue(v.Field(i), mediaType, visited)
	}
}

// rewriteMap runs rewrite on a settable copy of each value of m and writes the copies back. If a key can be a NaN, it
// empties m in between, as writing such a key adds an entry instead of replacing the one it was read from.
func rewriteMap(m reflect.Value, rewrite func(elem reflect.Value)) {
	switch kind := m.Type().Key().Kind(); {
	case kind == reflect.String || kind == reflect.Bool || (kind >= reflect.Int && kind <= reflect.Uintptr):
		for iter := m.MapRange(); iter.Next(); {
			elem := reflect.New(m.Type().Elem()).Elem()
			elem.Set(iter.Value())
			rewrite(elem)
			m.SetMapIndex(iter.Key(), elem)
		}
		return
	default:
	}
	keys := make([]reflect.Value, 0, m.Len())
	elems := make([]reflect.Value, 0, m.Len())
	for iter := m.MapRange(); iter.Next(); {
		elem := reflect.New(m.Type().Elem()).Elem()
		elem.Set(iter.Value())
		keys, elems = append(keys, iter.Key()), append(elems, elem)
	}
	for _, elem := range elems {
		rewrite(elem)
	}
	m.Clear()
	for i, key := range keys {
		m.SetMapIndex(key, elems[i])
	}
}

func zeroExportedFields(v reflect.Value) {
	t := v.Type()
	for i := range t.NumField() {
		field := t.Field(i)
		fv := v.Field(i)
		if field.IsExported() {
			if fv.CanSet() {
				fv.SetZero()
			}
			continue
		}
		if field.Anonymous && field.Type.Kind() == reflect.Struct {
			zeroExportedFields(fv)
		}
	}
}

// isFileField reports whether a struct field holds uploaded files: a multipart.FileHeader behind any pointers, slices and
// maps. Its exported fields are only what a client says about a file, so a decoder other than the form's makes one up.
func isFileField(field *reflect.StructField) bool { return derefElem(field.Type) == fileHeaderType }

// clearedTypes are the types whose decoded values have the fields that clears accepts cleared, and, for each type
// met while clearing, whether its values can reach such a field at all.
type clearedTypes struct {
	clears  func(*reflect.StructField) bool
	marked  map[reflect.Type]bool
	reaches map[reflect.Type]bool
}

// newClearedTypes returns the cleared types for clears, with roots marked and prepared.
func newClearedTypes(clears func(*reflect.StructField) bool, roots ...reflect.Type) clearedTypes {
	c := clearedTypes{clears: clears, marked: map[reflect.Type]bool{}, reaches: map[reflect.Type]bool{}}
	for _, root := range roots {
		c.mark(root)
		c.prepare(root)
	}
	return c
}

// mark records t when it reaches a cleared field.
func (p clearedTypes) mark(t reflect.Type) {
	if p.reach(t) {
		p.marked[t] = true
	}
}

// reach reports whether values of t can hold a cleared field, at any depth.
func (p clearedTypes) reach(t reflect.Type) bool {
	if known, ok := p.reaches[t]; ok {
		return known
	}
	found := false
	visited := map[reflect.Type]bool{}
	var walk func(t reflect.Type)
	walk = func(t reflect.Type) {
		if found || visited[t] || t == timeType {
			return
		}
		visited[t] = true
		switch t.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
			walk(t.Elem())
		case reflect.Struct:
			for i := range t.NumField() {
				field := t.Field(i)
				if !field.IsExported() && !promotedEmbed(&field) {
					continue
				}
				if p.clears(&field) {
					found = true
					return
				}
				walk(field.Type)
			}
		default:
		}
	}
	walk(t)
	p.reaches[t] = found
	return found
}

// prepare works out, for every type a value of t can hold, whether it reaches a cleared field, so clearing
// only reads the cache: it runs on requests, concurrently.
func (p clearedTypes) prepare(t reflect.Type) {
	seen := map[reflect.Type]bool{}
	var walk func(t reflect.Type)
	walk = func(t reflect.Type) {
		if seen[t] {
			return
		}
		seen[t] = true
		p.reach(t)
		for _, child := range bodyTypeChildren(t) {
			walk(child)
		}
	}
	walk(t)
}

// clearIn clears the fields of the values of the marked types that v holds, at any depth, v itself included. A body view
// is never marked for its parameter-only fields: its type is built from the body's fields alone.
func (p clearedTypes) clearIn(v reflect.Value) {
	if len(p.marked) == 0 {
		return
	}
	p.clearValue(v, 0, map[uintptr]bool{})
}

// clearValue walks v, counting in entered the marked types it has entered on the way down; inside one, it clears
// the fields it meets that clears accepts.
func (p clearedTypes) clearValue(v reflect.Value, entered int, visited map[uintptr]bool) {
	t := v.Type()
	if p.marked[t] {
		entered++
	}
	if !p.reaches[t] { // read-only: prepare filled it at registration
		return
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() || visited[v.Pointer()] {
			return
		}
		visited[v.Pointer()] = true
		p.clearValue(v.Elem(), entered, visited)
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			p.clearValue(v.Index(i), entered, visited)
		}
	case reflect.Map:
		rewriteMap(v, func(elem reflect.Value) { p.clearValue(elem, entered, visited) })
	case reflect.Struct:
		for i := range t.NumField() {
			field := t.Field(i)
			if !field.IsExported() {
				// The embed itself cannot be set, but the exported fields it promotes can, as the decoder sets them.
				switch {
				case !promotedEmbed(&field):
				case entered > 0 && p.clears(&field):
					zeroExportedFields(v.Field(i))
				default:
					p.clearValue(v.Field(i), entered, visited)
				}
				continue
			}
			if entered > 0 && p.clears(&field) {
				if fv := v.Field(i); fv.CanSet() {
					fv.SetZero()
				}
				continue
			}
			if fv := v.Field(i); fv.CanSet() {
				p.clearValue(fv, entered, visited)
			}
		}
	default:
	}
}

// convertInto sets dst from src, a value of a type isolateNested rebuilt from dst's, field by field by name.
func convertInto(dst, src reflect.Value) {
	if src.Type() == dst.Type() {
		dst.Set(src)
		return
	}
	switch src.Kind() {
	case reflect.Pointer:
		if src.IsNil() {
			return
		}
		target := reflect.New(dst.Type().Elem())
		convertInto(target.Elem(), src.Elem())
		dst.Set(target)
	case reflect.Slice:
		if src.IsNil() {
			return
		}
		target := reflect.MakeSlice(dst.Type(), src.Len(), src.Len())
		for i := range src.Len() {
			convertInto(target.Index(i), src.Index(i))
		}
		dst.Set(target)
	case reflect.Array:
		for i := range src.Len() {
			convertInto(dst.Index(i), src.Index(i))
		}
	case reflect.Map:
		if src.IsNil() {
			return
		}
		target := reflect.MakeMapWithSize(dst.Type(), src.Len())
		iter := src.MapRange()
		for iter.Next() {
			elem := reflect.New(dst.Type().Elem()).Elem()
			convertInto(elem, iter.Value())
			target.SetMapIndex(iter.Key(), elem)
		}
		dst.Set(target)
	case reflect.Struct:
		for i := range src.NumField() {
			if field := dst.FieldByName(src.Type().Field(i).Name); field.IsValid() && field.CanSet() {
				convertInto(field, src.Field(i))
			}
		}
	default:
		dst.Set(src)
	}
}

// fieldSources records where the value of each field a typed request bound came from, locationBody or a parameter
// location, by the field's index path in the request struct (fieldPathKey): an embedded struct's field can share
// its Go name with another.
type fieldSources map[string]string

// fieldPathKey is the key of a field's index path in fieldSources.
func fieldPathKey(path []int) string {
	key := make([]byte, 0, 4*len(path))
	for i, index := range path {
		if i > 0 {
			key = append(key, '.')
		}
		key = strconv.AppendInt(key, int64(index), 10)
	}
	return string(key)
}

// copyInto copies the fields source set in view into dst. A value already set, by the body or an earlier source,
// is kept, and so is a zero one that the path set; an embedded struct held by a nil pointer is allocated when one of
// its fields is set. The fields it sets are recorded under source.
func (v *sourceView) copyInto(dst, view reflect.Value, sources fieldSources, source string) {
	for i, path := range v.paths {
		value := view.Field(i)
		if value.IsZero() {
			continue
		}
		target := allocatedField(dst, path)
		if !target.IsZero() {
			continue
		}
		key := fieldPathKey(path)
		if _, set := sources[key]; set {
			continue
		}
		convertInto(target, value)
		sources[key] = source
	}
}

// allocatedField returns the field at path in v, allocating the embedded structs held by nil pointers on the way. The
// path is one of a view, which has none through a pointer to an unexported struct.
func allocatedField(v reflect.Value, path []int) reflect.Value {
	for depth, index := range path {
		if depth > 0 && v.Kind() == reflect.Pointer {
			if v.IsNil() {
				v.Set(reflect.New(v.Type().Elem()))
			}
			v = v.Elem()
		}
		v = v.Field(index)
	}
	return v
}

// decodeStrictJSON decodes the JSON body of a strict typed route into out, rejecting a field out does not have and
// data after the JSON value with 400, and a body that is not JSON with 415.
func decodeStrictJSON(c fiber.Ctx, out any) error {
	body, err := readJSONBody(c)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decodeOneJSON(decoder, out); err != nil {
		if quoted, unknown := strings.CutPrefix(err.Error(), "json: unknown field "); unknown {
			name, unquoteErr := strconv.Unquote(quoted)
			if unquoteErr != nil {
				name = quoted
			}
			return &ValidationError{
				cause:      err,
				badRequest: fiber.NewError(fiber.StatusBadRequest, "Bad request: unknown field "+strconv.Quote(name)),
				Fields:     []FieldError{{Field: name, In: locationBody, Rule: "unknown", Detail: "is not a field of the body"}},
			}
		}
		return typedBadRequest(err)
	}
	return nil
}

// typedBadRequest returns the error of a request that does not bind: a *fiber.Error as it is, and a 400 otherwise. The
// message of a decoder can name the type of a view, which prints as the list of its fields with their tags: that is cut.
func typedBadRequest(err error) error {
	fe, ok := err.(*fiber.Error) //nolint:errorlint // one that is wrapped keeps its chain
	if !ok {
		if _, wrapped := errors.AsType[*fiber.Error](err); wrapped {
			return err
		}
		fe = fiber.NewError(fiber.StatusBadRequest, "Bad request: "+err.Error())
	}
	if fe == nil {
		return err
	}
	if message := withoutStructFields(fe.Message); message != fe.Message {
		return fiber.NewError(fe.Code, message)
	}
	return fe
}

// withoutStructFields returns message with each "struct { ... }" in it cut to "struct".
func withoutStructFields(message string) string {
	for from := 0; ; {
		i := strings.Index(message[from:], "struct { ")
		if i < 0 {
			return message
		}
		from += i + len("struct")
		message = message[:from] + message[from+blockEnd(message[from:]):]
	}
}

// blockEnd returns where the block that s starts with ends, past its closing brace. Those in quotes are in a tag.
func blockEnd(s string) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			if quoted, err := strconv.QuotedPrefix(s[i:]); err == nil {
				i += len(quoted) - 1
			}
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i + 1
			}
		default:
		}
	}
	return len(s)
}

func hasBodyTag(field *reflect.StructField) bool {
	for _, tag := range bodyTags {
		if value := field.Tag.Get(tag); value != "" && value != "-" {
			return true
		}
	}
	return false
}

// typedRequest reads the request of a typed route: it rejects undeclared query parameters when strict, binds the
// request, transforms it and validates it.
type typedRequest[Req any] struct {
	binding   *typedBinding
	transform func(fiber.Ctx, *Req) error
	reqType   reflect.Type
	// strictQuery holds the lower-cased names of the query parameters the request declares, with the key suffixes
	// each binds, when WithStrict rejects the others; nil otherwise.
	strictQuery map[string]querySuffixes
	bodyTag     string
}

// newTypedRequest prepares the reading of the request of a typed route. It panics when WithStrictBody is set on a
// route without a JSON body.
func newTypedRequest[Req any](method, path string, cfg *typedConfig) *typedRequest[Req] {
	reqType := reflect.TypeFor[Req]()
	r := &typedRequest[Req]{
		reqType:   reqType,
		bodyTag:   tagJSON,
		transform: typedRequestTransform[Req](cfg.requestTransform),
		binding:   newTypedBinding(reqType, method),
	}
	if derefType(reqType).Kind() == reflect.Struct {
		switch media := bodyMediaTypes(derefType(reqType)); {
		case slices.Contains(media, fiber.MIMEApplicationForm):
			r.bodyTag = tagForm
			if r.binding.body != nil {
				r.binding.readForm()
			}
		case slices.Contains(media, fiber.MIMEApplicationXML):
			r.bodyTag = tagXML
		default:
		}
	}
	jsonBody := r.binding.body != nil && r.binding.readsFields() && r.bodyTag == tagJSON
	if cfg.strict && !jsonBody {
		panic("openapi: WithStrictBody needs a route with a JSON body, which " + method + " " + path + " has not")
	}
	if cfg.strict || (cfg.strictAll && jsonBody) {
		r.binding.readStrict(derefType(reqType))
	}
	if cfg.strictAll {
		r.strictQuery = map[string]querySuffixes{}
		for _, source := range r.binding.locations {
			if source.location != ParamInQuery {
				continue
			}
			for i := range source.view.typ.NumField() {
				field := source.view.typ.Field(i)
				name, _, _ := utils.CutByte(field.Tag.Get(modelTagByLocation[ParamInQuery]), ',')
				if name == "" {
					name = field.Name // a tag with options only, such as query:",required", binds the Go name
				}
				r.strictQuery[utilsstrings.ToLower(name)] = querySuffixesOf(field.Type)
			}
		}
	}
	return r
}

// read returns the request of c, or the error to answer with.
func (r *typedRequest[Req]) read(c fiber.Ctx) (*Req, error) {
	if r.strictQuery != nil {
		if err := r.rejectUnknownQuery(c); err != nil {
			return nil, err
		}
	}
	req := new(Req)
	bodyTag := requestBodyTag(c, r.bodyTag) // as the binder reads it, before a transform can change the Content-Type
	sources, err := r.binding.bind(c, req)
	if err != nil {
		return nil, err
	}
	if err := r.transform(c, req); err != nil {
		return nil, err
	}
	if err := validateTyped(c, req, r.reqType, bodyTag, sources); err != nil {
		return nil, err
	}
	return req, nil
}

// querySuffixes says what may follow the name of a query parameter in a key, once the key is read as the binder
// reads it (bracketKey): nothing for a scalar or a list of scalars, and a nested key for a map, a struct or a list
// of them (filter.name, from filter[name] too).
type querySuffixes uint8

const (
	querySuffixNone querySuffixes = iota
	querySuffixNested
)

// querySuffixesOf is what the binder accepts after the name of a query field of type t. A type that holds itself
// (type Nodes []Nodes) is classified by what it is before it repeats.
func querySuffixesOf(t reflect.Type) querySuffixes {
	seen := map[reflect.Type]bool{}
	for {
		t = derefType(t)
		if seen[t] || reflect.PointerTo(t).Implements(textUnmarshalerType) {
			return querySuffixNone // read from the value as a whole
		}
		seen[t] = true
		switch t.Kind() {
		case reflect.Map, reflect.Struct:
			return querySuffixNested
		case reflect.Slice, reflect.Array:
			t = t.Elem()
			if derefType(t).Kind() == reflect.Struct {
				return querySuffixNested // by index, also when the structs are texts such as time.Time
			}
		default:
			return querySuffixNone
		}
	}
}

func (s querySuffixes) allow(suffix string) bool {
	return suffix == "" || s == querySuffixNested
}

// bracketKey reads a query key as the binder does (parseParamSquareBrackets): a bracketed part is a dotted one, and
// an empty pair of brackets is dropped at the end, so ids[] is ids and filter[name] is filter.name. It is false for
// a key whose brackets do not match, such as limit[, which the binder rejects; a key without "[" is read as is.
func bracketKey(key string) (string, bool) {
	if strings.IndexByte(key, '[') < 0 {
		return key, true
	}
	key = strings.TrimSuffix(key, "[]")
	out := make([]byte, 0, len(key))
	open := 0
	for i := 0; i < len(key); i++ {
		switch key[i] {
		case '[':
			if i+1 < len(key) && key[i+1] == ']' {
				out = append(out, "[]"...)
				i++
				continue
			}
			open++
			out = append(out, '.')
		case ']':
			open--
			if open < 0 {
				return "", false
			}
		default:
			out = append(out, key[i])
		}
	}
	return string(out), open == 0
}

// requestBodyTag is the tag the binder read the body of c by. The media type (Bind.DecoderMediaType) selects it: form
// for a form, xml for XML, and so on. An unknown one gives fallback, the tag the route documents.
func requestBodyTag(c fiber.Ctx, fallback string) string {
	return cmp.Or(bodyTagOf(c.Bind().DecoderMediaType()), fallback)
}

// bodyTagOf is the tag the decoder of a media type names fields by, "" for one without a decoder here.
func bodyTagOf(mediaType string) string {
	switch mediaType {
	case fiber.MIMEApplicationForm, fiber.MIMEMultipartForm:
		return tagForm
	case fiber.MIMEApplicationXML, fiber.MIMETextXML:
		return tagXML
	case fiber.MIMEApplicationJSON:
		return tagJSON
	case fiber.MIMEApplicationCBOR:
		return tagCBOR
	case fiber.MIMEApplicationMsgPack:
		return tagMsgPack
	default:
		return ""
	}
}

// rejectUnknownQuery answers 400 for each query parameter the request declares no field for, or sends with a
// suffix its field cannot bind.
func (r *typedRequest[Req]) rejectUnknownQuery(c fiber.Ctx) error {
	var fields []FieldError
	var reported map[string]struct{}
	for key := range c.RequestCtx().QueryArgs().All() {
		name, wellFormed := bracketKey(utils.UnsafeString(key))
		suffix := ""
		if cut := strings.IndexByte(name, '.'); cut > 0 {
			name, suffix = name[:cut], name[cut:]
		}
		if accepts, known := r.strictQuery[utilsstrings.ToLower(name)]; wellFormed && known && accepts.allow(suffix) {
			continue
		}
		if reported == nil {
			reported = map[string]struct{}{}
		}
		if _, seen := reported[utils.UnsafeString(key)]; seen {
			continue
		}
		name = string(key)
		reported[name] = struct{}{}
		fields = append(fields, FieldError{Field: name, In: string(ParamInQuery), Rule: "unknown", Detail: "is not a parameter of the route"})
	}
	if len(fields) == 0 {
		return nil
	}
	names := make([]string, len(fields))
	for i := range fields {
		names[i] = strconv.Quote(fields[i].Field)
	}
	return &ValidationError{
		badRequest: fiber.NewError(fiber.StatusBadRequest, "Bad request: unknown query parameter "+strings.Join(names, ", ")),
		Fields:     fields,
	}
}

// errTrailingJSON is the 400 for a JSON body with data after its value.
var errTrailingJSON = fiber.NewError(fiber.StatusBadRequest, "Bad request: data after the JSON body")

// readJSONBody returns the body of a JSON request as the binder reads it, through Bind.BodyBytes: 415 for another
// media type (Bind.DecoderMediaType, so "application/vnd.api+json" is JSON), and the binder's own refusals of a body it
// cannot read or decode (415 or 501 for a coding, with the accepted codings, and 413 past BodyLimit), whatever
// the response already holds.
func readJSONBody(c fiber.Ctx) ([]byte, error) {
	bind := c.Bind()
	if bind.DecoderMediaType() != fiber.MIMEApplicationJSON {
		return nil, fiber.ErrUnsupportedMediaType
	}
	return bind.BodyBytes()
}

// hasRequestBody reports whether the request carries a body, by its bytes on the wire: a gzip body that decodes to
// nothing is still a body, which the decoder then rejects. A streamed body is buffered first, held to BodyLimit
// before anything else drains it (fasthttp's own read of a stream has no limit), and its failure is returned as the
// body binders return it, whatever the response holds: 413 past the limit, 400 for a read that failed.
func hasRequestBody(c fiber.Ctx) (bool, error) {
	req := c.Request()
	if req.IsBodyStream() {
		if err := bodystream.Buffer(req, c.App().Server().MaxRequestBodySize); err != nil {
			if errors.Is(err, fasthttp.ErrBodyTooLarge) {
				return false, fiber.ErrRequestEntityTooLarge
			}
			return false, fiber.NewError(fiber.StatusBadRequest, "Bad request: the body could not be read")
		}
	}
	return len(req.Body()) > 0, nil
}

// decodeOneJSON decodes the single JSON value a decoder reads into out, returning errTrailingJSON for anything but
// white space after it.
func decodeOneJSON(decoder *json.Decoder, out any) error {
	if err := decoder.Decode(out); err != nil {
		return err //nolint:wrapcheck // the caller classifies the decoder's own error
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errTrailingJSON
	}
	return nil
}

// ErrUnknownEvent is returned by [SSESender.Send] for data whose type no event of the route is registered for.
var ErrUnknownEvent = errors.New("openapi: no event of the route has the type of the data")

// ErrNilEventData is returned by [SSESender.Send] for a nil pointer, which has no data to send.
var ErrNilEventData = errors.New("openapi: the event data is a nil pointer")

// SSESender writes the events of a [TypedSSE] route, naming each by the type of its data.
type SSESender struct {
	stream *sse.Stream
	names  map[reflect.Type]string
}

// Send writes data as the event its type is registered under. Strings, byte slices and json.RawMessage are written
// as they are, other values as JSON; a pointer, at any depth, is sent as the value it points to. It returns
// ErrUnknownEvent for data of another type, ErrNilEventData for a nil pointer, and the stream's error once the
// stream has ended, such as when the client went away.
func (s *SSESender) Send(data any) error {
	return s.SendWithID("", data)
}

// SendWithID is Send with the event's id, which a reconnecting client sends back in Last-Event-ID.
func (s *SSESender) SendWithID(id string, data any) error {
	if data == nil {
		return fmt.Errorf("%w: <nil>", ErrUnknownEvent)
	}
	name, ok := s.names[derefType(reflect.TypeOf(data))]
	if !ok {
		return fmt.Errorf("%w: %T", ErrUnknownEvent, data)
	}
	// The event was found by the type behind every pointer; a nil pointer on the way has no value to send. The
	// registered types have a value within maxPointerDepth pointers, so the walk ends there.
	rv := reflect.ValueOf(data)
	for range maxPointerDepth {
		if rv.Kind() != reflect.Pointer {
			break
		}
		if rv.IsNil() {
			return fmt.Errorf("%w: event %q", ErrNilEventData, name)
		}
		rv = rv.Elem()
	}
	// The raw forms are written from the value; any other data is encoded as it was given, so a MarshalJSON on a
	// pointer receiver still applies.
	switch value := rv.Interface().(type) {
	case string, []byte, json.RawMessage:
		data = value
	default:
	}
	if err := s.stream.Event(sse.Event{Name: name, ID: id, Data: data}); err != nil {
		return fmt.Errorf("openapi: send event %q: %w", name, err)
	}
	return nil
}

// Stream returns the underlying stream, for comments, the retry delay, Last-Event-ID and the stream's context.
func (s *SSESender) Stream() *sse.Stream {
	return s.stream
}

// WithSSEConfig configures the stream of a [TypedSSE] route: its retry delay, heartbeat, write timeout, OnClose
// and the other fields of sse.Config, whose Handler TypedSSE sets.
func WithSSEConfig(cfg sse.Config) TypedOption {
	return func(c *typedConfig) { c.sse = &cfg }
}

// sseRequestKey is the key of the request a TypedSSE route read, in the Locals of the stream's request.
type sseRequestKey struct{}

// TypedSSE registers a GET route that streams Server-Sent Events, and documents its request from Req, as [Typed]
// does, and its events from events, which maps each event name to a value of the type of its data:
//
//	openapi.TypedSSE(app, "/orders/:id/events", map[string]any{
//	    "status":  OrderStatus{},
//	    "shipped": Shipment{},
//	}, func(c fiber.Ctx, req *OrderRef, send *openapi.SSESender) error {
//	    return send.Send(OrderStatus{State: "packed"}) // an event named status
//	})
//
// The request is read before the stream starts, so a request that does not bind or validate is answered with 400
// and documented as on a typed route; then handler writes the events through send, which names each by the type of
// its data.
// The stream is the one of the sse middleware: [WithSSEConfig] sets its retry delay, heartbeat and the rest.
//
// The response's status and headers are sent when the stream opens, before handler runs, so an error handler returns
// cannot become an HTTP error: WithSSEConfig's OnClose receives it. WithErrors and WithErrorsFrom document the
// answers given before the stream opens, by the request's reading or by middleware.
//
// The response is documented as text/event-stream whose items are one of the events: an object with the event's
// name, its data's schema, an id and a retry delay (itemSchema in OpenAPI 3.2, an array before). TypedSSE takes
// WithMiddleware, WithStrict, WithRequestTransform, WithErrors and WithErrorsFrom; it panics on the options that
// shape a response or a body, on an empty or invalid event name, on no events, and on two events of one type.
func TypedSSE[Req any](router fiber.Router, path string, events map[string]any, handler func(c fiber.Ctx, req *Req, send *SSESender) error, options ...TypedOption) *RouteDoc {
	cfg := typedConfig{}
	for _, option := range options {
		option(&cfg)
	}
	if len(cfg.statuses) > 0 || len(cfg.produces) > 0 || cfg.responseTransform != nil || cfg.strict {
		panic("openapi: TypedSSE takes no WithStatus, WithProduces, WithResponseTransform or WithStrictBody, which shape a response or a body")
	}
	names, eventSchema := sseEvents(events)
	addErrors := docAddErrors(cfg.errors) // checked now: a route the call panics for is not left registered
	request := newTypedRequest[Req](fiber.MethodGet, path, &cfg)

	streamConfig := sse.Config{}
	if cfg.sse != nil {
		streamConfig = *cfg.sse
	}
	streamConfig.Handler = func(c fiber.Ctx, stream *sse.Stream) error {
		req, ok := c.Locals(sseRequestKey{}).(*Req)
		if !ok {
			return errors.New("openapi: the stream's request is missing")
		}
		return handler(c, req, &SSESender{stream: stream, names: names})
	}
	stream := sse.New(streamConfig)
	wrapped := func(c fiber.Ctx) error {
		req, err := request.read(c)
		if err != nil {
			return err
		}
		c.Locals(sseRequestKey{}, req)
		return stream(c)
	}

	handlers := append(slices.Clone(cfg.middleware), wrapped)
	doc := Doc(router.Add([]string{fiber.MethodGet}, path, handlers[0], handlers[1:]...))
	documentTypedRequest(doc, fiber.MethodGet, reflect.TypeFor[Req](), nil)
	doc.ResponseContent(fiber.StatusOK, "A stream of events", map[string]RouteMediaType{
		fiber.MIMETextEventStream: {ItemSchema: eventSchema},
	})
	handlerName := funcName(handler)
	doc.apply(func(op *Operation) {
		op.handlerName, op.bindsRequest, op.strictQuery = handlerName, request.binding.binds(), request.strictQuery != nil
	})
	doc.apply(addErrors)
	return doc
}

// sseEvents returns the event name of each data type, and the schema of an event of the stream. It panics on no
// events, an empty name or one with a line break, a nil value, and two events of one type.
func sseEvents(events map[string]any) (map[reflect.Type]string, modelSchema) {
	if len(events) == 0 {
		panic("openapi: TypedSSE needs at least one event")
	}
	names := make(map[reflect.Type]string, len(events))
	ordered := make([]string, 0, len(events))
	for name, model := range events {
		// The stream trims the spaces around a name, so a name must be what is sent.
		if name == "" || strings.ContainsAny(name, "\r\n") || strings.Trim(name, " ") != name {
			panic(fmt.Sprintf("openapi: TypedSSE event name %q must be non-empty, without line breaks or surrounding spaces", name))
		}
		if model == nil {
			panic("openapi: TypedSSE event " + name + " needs a value of the type of its data")
		}
		t := derefType(reflect.TypeOf(model))
		if t.Kind() == reflect.Pointer {
			// type P *P never reaches a value: a sent one could only be followed without end.
			panic("openapi: TypedSSE event " + name + " has a pointer type that never reaches a value: " + reflect.TypeOf(model).String())
		}
		if other, taken := names[t]; taken {
			first, second := min(name, other), max(name, other)
			panic("openapi: TypedSSE events " + first + " and " + second + " have the same data type " + t.String() + ", so a sent value cannot name its event")
		}
		names[t] = name
		ordered = append(ordered, name)
	}
	slices.Sort(ordered)
	byName := make(map[string]reflect.Type, len(names))
	for t, name := range names {
		byName[name] = t
	}
	// The stream writes a byte slice as its text and raw JSON as itself, not as JSON base64 or a string.
	dataSchema := func(t reflect.Type) any {
		switch t {
		case reflect.TypeFor[[]byte]():
			return map[string]any{schemaKeyType: schemaTypeString}
		case reflect.TypeFor[json.RawMessage]():
			return map[string]any{}
		default:
			return typeModel{t: t, content: true}
		}
	}
	variant := func(name string) map[string]any {
		return map[string]any{
			"title":       name,
			schemaKeyType: schemaTypeObject,
			schemaKeyProperties: map[string]any{
				"event": map[string]any{schemaKeyType: schemaTypeString, schemaKeyEnum: []any{name}},
				"data":  dataSchema(byName[name]),
				"id":    map[string]any{schemaKeyType: schemaTypeString},
				"retry": map[string]any{schemaKeyType: schemaTypeInteger, schemaKeyMinimum: 0, keyDescription: "The reconnection delay, in milliseconds."},
			},
			schemaKeyRequired: []any{"event", "data"},
		}
	}
	if len(ordered) == 1 {
		return names, variant(ordered[0])
	}
	variants := make([]any, len(ordered))
	for i, name := range ordered {
		variants[i] = variant(name)
	}
	return names, modelSchema{schemaKeyOneOf: variants}
}
