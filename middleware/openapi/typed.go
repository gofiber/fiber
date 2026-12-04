package openapi

import (
	"errors"
	"reflect"
	"slices"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

// Empty is the response type of a typed route that answers with no body.
type Empty struct{}

// TypedOption configures [Typed].
type TypedOption func(*typedConfig)

type typedConfig struct {
	middleware []any
	status     int
}

// WithStatus sets the status a typed route answers with and documents. Default: 200, or 204 for an [Empty] response.
func WithStatus(status int) TypedOption {
	return func(c *typedConfig) { c.status = status }
}

// WithMiddleware runs handlers before a typed route's handler, in order.
func WithMiddleware(handlers ...any) TypedOption {
	return func(c *typedConfig) { c.middleware = append(c.middleware, handlers...) }
}

// Typed registers a route whose handler takes its request as a struct and returns its response as a struct, and
// documents the route from those two types instead of from calls you repeat for each route: the parameters
// from the fields tagged `uri`, `query`, `header` and `cookie`, the request body from the fields bound from the
// body (`json`, `form`, `xml` or untagged), and the success response from Res. The request is bound as it is
// documented: a field is filled from the query, the path, a header or a cookie only when it carries that tag, and
// a field tagged only for a parameter is neither part of the body schema nor filled from the body. That is
// stricter than c.Bind().All, which also matches a field by its Go name in every source. Each source is decoded
// with only its own fields, so a key named after a field of another source is ignored, not rejected. A request
// that does not bind or validate is answered with 400. The result is written as JSON.
//
// Handlers are not inspected for their types, so a plain handler has to be documented with Accepts, Returns and
// Params; Typed is the registration that does it for you. It returns the route's [RouteDoc], to document it
// further:
//
//	openapi.Typed(app, fiber.MethodPost, "/users", createUser, openapi.WithStatus(fiber.StatusCreated)).
//	    Summary("Create a user")
func Typed[Req, Res any](router fiber.Router, method, path string, handler func(c fiber.Ctx, req *Req) (*Res, error), options ...TypedOption) *RouteDoc {
	cfg := typedConfig{}
	for _, option := range options {
		option(&cfg)
	}
	empty := reflect.TypeFor[Res]() == reflect.TypeFor[Empty]()
	if cfg.status == 0 {
		cfg.status = fiber.StatusOK
		if empty {
			cfg.status = fiber.StatusNoContent
		}
	}

	binding := newTypedBinding(reflect.TypeFor[Req](), method)
	wrapped := func(c fiber.Ctx) error {
		req := new(Req)
		if err := binding.bind(c, req); err != nil {
			return err
		}
		res, err := handler(c, req)
		if err != nil {
			return err
		}
		if empty || res == nil {
			// Send, not SendStatus: SendStatus writes the status text as the body of a status that allows one.
			return c.Status(cfg.status).Send(nil)
		}
		return c.Status(cfg.status).JSON(res)
	}

	handlers := append(slices.Clone(cfg.middleware), wrapped)
	doc := Doc(router.Add([]string{method}, path, handlers[0], handlers[1:]...))
	documentTyped(doc, method, reflect.TypeFor[Req](), reflect.TypeFor[Res](), cfg.status)
	return doc
}

// documentTyped documents a route from its request and response types.
func documentTyped(route *RouteDoc, method string, req, res reflect.Type, status int) {
	if reqType := derefType(req); reqType.Kind() == reflect.Struct {
		model := reflect.New(reqType).Interface()
		for _, location := range [...]ParamLocation{ParamInPath, ParamInQuery, ParamInHeader, ParamInCookie} {
			if hasTaggedField(reqType, modelTagByLocation[location]) {
				// Only the fields tagged for the location: Typed binds nothing else from it, unlike Params,
				// which also documents an untagged field under its Go name.
				route.apply(func(op *Operation) {
					op.ParameterModels = append(op.ParameterModels, RouteParameterModel{In: location, Model: model, taggedOnly: true})
				})
			}
		}
		if hasBodyFields(reqType) && !isBodylessMethod(method) {
			route.Accepts(model, bodyMediaTypes(reqType)...)
		}
	}
	if res == reflect.TypeFor[Empty]() {
		route.Response(status, "")
		return
	}
	route.Returns(status, reflect.New(derefType(res)).Interface())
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
	case anyField(t, map[reflect.Type]bool{}, embedsBodyStruct, jsonField):
		return nil
	case anyField(t, map[reflect.Type]bool{}, embedsBodyStruct, tagged(tagForm)):
		return []string{fiber.MIMEApplicationForm, fiber.MIMEMultipartForm}
	case anyField(t, map[reflect.Type]bool{}, embedsBodyStruct, tagged(tagXML)):
		return []string{fiber.MIMEApplicationXML}
	default:
		return nil
	}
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
func hasBodyFields(t reflect.Type) bool {
	return anyField(t, map[reflect.Type]bool{}, embedsBodyStruct, isBodyField)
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

// embedsParamStruct reports whether a field embeds a struct whose fields are promoted to the binder of the tag:
// an embed tagged for it is a parameter of its own, as appendModelFields documents it.
func embedsParamStruct(field *reflect.StructField, tag string) bool {
	return embedsStruct(field) && field.Tag.Get(tag) == ""
}

// embedsBodyStruct reports whether a field embeds a struct whose fields are promoted into a JSON body: a json
// tag either hides it ("-") or makes it a nested object.
func embedsBodyStruct(field *reflect.StructField) bool {
	return embedsStruct(field) && field.Tag.Get(tagJSON) == ""
}

// anyField reports whether a struct has an exported field that matches, searching the embedded structs descend
// accepts.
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
	body      *sourceView
	locations []locationView
}

type locationView struct {
	view     *sourceView
	location ParamLocation
}

func newTypedBinding(t reflect.Type, method string) *typedBinding {
	binding := &typedBinding{}
	t = derefType(t)
	if t.Kind() != reflect.Struct {
		return binding
	}
	for _, location := range typedLocations {
		tag := modelTagByLocation[location]
		descend := func(field *reflect.StructField) bool { return embedsParamStruct(field, tag) }
		taggedFor := func(field *reflect.StructField) bool {
			value := field.Tag.Get(tag)
			name, _, _ := utils.CutByte(value, ',')
			return value != "" && name != "-"
		}
		if view := newSourceView(t, descend, taggedFor); view != nil {
			binding.locations = append(binding.locations, locationView{location: location, view: view})
		}
	}
	if !isBodylessMethod(method) {
		binding.body = newSourceView(t, embedsBodyStruct, isBodyField)
	}
	return binding
}

var typedLocations = [...]ParamLocation{ParamInPath, ParamInQuery, ParamInHeader, ParamInCookie}

// bodyTags are the tags of the body decoders.
var bodyTags = [...]string{tagJSON, tagForm, tagXML, "cbor", "msgpack"}

// bind fills req from the request. Fiber's binders match an untagged field by its Go name, in every source, so each
// source is decoded into a view that holds only the fields bound from it, and the view is copied into req: a
// client cannot set a body field from a header, a cookie or the query, nor a parameter from the body, and a key
// named after a field of another source is ignored instead of failing the request.
func (b *typedBinding) bind(c fiber.Ctx, req any) error {
	dst := reflect.ValueOf(req).Elem()
	if dst.Kind() != reflect.Struct {
		return nil
	}
	binder := c.Bind().SkipValidation(true)
	defer binder.SkipValidation(false)

	if b.body != nil && len(c.Request().Body()) > 0 {
		view := reflect.New(b.body.typ)
		if err := binder.Body(view.Interface()); err != nil {
			return typedBadRequest(err)
		}
		b.body.copyInto(dst, view.Elem())
	}
	for _, source := range b.locations {
		view := reflect.New(source.view.typ)
		var err error
		switch source.location {
		case ParamInPath:
			err = binder.URI(view.Interface())
		case ParamInQuery:
			err = binder.Query(view.Interface())
		case ParamInHeader:
			err = binder.Header(view.Interface())
		case ParamInCookie:
			err = binder.Cookie(view.Interface())
		default:
		}
		if err != nil {
			return typedBadRequest(err)
		}
		source.view.copyInto(dst, view.Elem())
	}

	if validator := c.App().Config().StructValidator; validator != nil {
		if err := validator.Validate(req); err != nil {
			return typedBadRequest(err)
		}
	}
	return nil
}

// sourceView is a struct type that holds only the fields one source binds, with the fields of embedded structs
// promoted to the top as the decoders promote them, and the index path of each field in the request struct.
type sourceView struct {
	typ   reflect.Type
	paths [][]int
}

// newSourceView builds the view of the fields of t that keep accepts, searching the embedded structs descend
// accepts; nil when no field is kept. As in Go, a shallower field hides a deeper one of the same name, and two
// at the same depth hide each other.
func newSourceView(t reflect.Type, descend, keep func(*reflect.StructField) bool) *sourceView {
	type candidate struct {
		path  []int
		field reflect.StructField
		depth int
	}
	var candidates []candidate
	var walk func(t reflect.Type, prefix []int, depth int, seen map[reflect.Type]bool)
	walk = func(t reflect.Type, prefix []int, depth int, seen map[reflect.Type]bool) {
		if seen[t] {
			return
		}
		seen[t] = true
		defer delete(seen, t)
		for i := range t.NumField() {
			field := t.Field(i)
			path := append(slices.Clip(prefix), i)
			if descend(&field) {
				walk(derefType(field.Type), path, depth+1, seen)
				continue
			}
			if field.IsExported() && keep(&field) {
				candidates = append(candidates, candidate{field: field, path: path, depth: depth})
			}
		}
	}
	walk(t, nil, 0, map[reflect.Type]bool{})

	byName := make(map[string][]int, len(candidates))
	for i := range candidates {
		byName[candidates[i].field.Name] = append(byName[candidates[i].field.Name], i)
	}
	view := &sourceView{}
	var fields []reflect.StructField
	for i := range candidates {
		shallowest, count := candidates[i].depth, 0
		for _, j := range byName[candidates[i].field.Name] {
			shallowest = min(shallowest, candidates[j].depth)
		}
		for _, j := range byName[candidates[i].field.Name] {
			if candidates[j].depth == shallowest {
				count++
			}
		}
		if candidates[i].depth != shallowest || count > 1 {
			continue
		}
		field := candidates[i].field
		fields = append(fields, reflect.StructField{Name: field.Name, Type: field.Type, Tag: field.Tag})
		view.paths = append(view.paths, candidates[i].path)
	}
	if len(fields) == 0 {
		return nil
	}
	view.typ = reflect.StructOf(fields)
	return view
}

// copyInto copies the fields a source set in view into dst. A value already set, by the body or an earlier
// source, is kept; an embedded struct held by a nil pointer is allocated when one of its fields is set.
func (v *sourceView) copyInto(dst, view reflect.Value) {
	for i, path := range v.paths {
		value := view.Field(i)
		if value.IsZero() {
			continue
		}
		target, ok := settableField(dst, path)
		if ok && target.IsZero() {
			target.Set(value)
		}
	}
}

// settableField returns the field at path in v, allocating the embedded structs held by nil pointers on the way;
// false when it cannot be set, as through a nil pointer to an unexported struct.
func settableField(v reflect.Value, path []int) (reflect.Value, bool) {
	for depth, index := range path {
		if depth > 0 && v.Kind() == reflect.Pointer {
			if v.IsNil() {
				if !v.CanSet() {
					return reflect.Value{}, false
				}
				v.Set(reflect.New(v.Type().Elem()))
			}
			v = v.Elem()
		}
		v = v.Field(index)
	}
	return v, v.CanSet()
}

func typedBadRequest(err error) error {
	if _, ok := errors.AsType[*fiber.Error](err); ok {
		return err
	}
	return fiber.NewError(fiber.StatusBadRequest, "Bad request: "+err.Error())
}

func hasBodyTag(field *reflect.StructField) bool {
	for _, tag := range bodyTags {
		if value := field.Tag.Get(tag); value != "" && value != "-" {
			return true
		}
	}
	return false
}
