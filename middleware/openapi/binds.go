package openapi

import (
	"reflect"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/requestwatch"
	"github.com/gofiber/utils/v2"
)

// bindLocations are the parameter locations of the bind sources that read one.
var bindLocations = map[string]ParamLocation{
	fiber.BindSourceURI:    ParamInPath,
	fiber.BindSourceQuery:  ParamInQuery,
	fiber.BindSourceHeader: ParamInHeader,
	fiber.BindSourceCookie: ParamInCookie,
}

// bindDoc is one bind a route's handlers make: the struct it fills and the source it reads.
type bindDoc struct {
	// model is a value of the bound struct: Learn stores its zero value.
	model any
	// source is fiber.BindSourceURI, BindSourceQuery, BindSourceHeader, BindSourceCookie, BindSourceBody, or
	// requestwatch.SourceAll for Bind().All.
	source string
	// mediaType is set for a body bound by JSON, XML, Form, CBOR or MsgPack: fiber.MIMEApplicationJSON,
	// MIMEApplicationXML, MIMEApplicationForm, MIMEApplicationCBOR or MIMEApplicationMsgPack; "" otherwise.
	mediaType string
	// elsewhere has the path parameters of a Use route that makes the bind which the documented route does not have in the
	// same place, joined by slashes. The bind says nothing about a parameter of that name there.
	elsewhere string
	// handler is the index of the handler that makes the bind, among those of its route.
	handler int
	// autoHandling is set when the bind answers its own 400 (WithAutoHandling).
	autoHandling bool
}

// bindParts documents binds as the route helpers would: a parameter source as Params documents its model, a body as
// Accepts does, and All split by tags as a typed request is, with no body for a method that takes none, and only
// from the sources its binding_source tag lets it bind. The first body is the one documented. badRequest is set when
// a bind answers its own 400 (auto handling). A bind with no struct to document, of another source, or of a body
// whose media type does not parse documents nothing.
func bindParts(method string, binds []bindDoc) (models []RouteParameterModel, body *RouteRequestBody, badRequest bool) { //nolint:nonamedreturns // three results read better named
	for i := range binds {
		bind := &binds[i]
		badRequest = badRequest || bind.autoHandling
		if bind.model == nil || derefType(reflect.TypeOf(bind.model)).Kind() != reflect.Struct {
			continue
		}
		switch bind.source {
		case fiber.BindSourceBody:
			if body == nil {
				body = bindBody(bind.model, bind.mediaType)
			}
		case requestwatch.SourceAll:
			parts, model, media := typedRequestParts(method, reflect.TypeOf(bind.model))
			if sources, restricted := allSources(derefType(reflect.TypeOf(bind.model))); restricted {
				parts = slices.DeleteFunc(parts, func(part RouteParameterModel) bool {
					return !sources[modelTagByLocation[part.In]]
				})
				if !sources[fiber.BindSourceBody] {
					model = nil
				}
			}
			for i := range parts {
				parts[i].elsewhere = bind.elsewhere
			}
			models = append(models, parts...)
			if body == nil && model != nil {
				body = acceptedBody(model, media...)
			}
		default:
			if location, ok := bindLocations[bind.source]; ok {
				models = append(models, RouteParameterModel{In: location, Model: bind.model, elsewhere: bind.elsewhere})
			}
		}
	}
	return models, body, badRequest
}

// allSources reads the binding_source tag that limits the sources Bind().All binds struct t from, as All reads it:
// one tag, on a top-level field, listing uri, body, query, header and cookie. It reports false when t has no such tag
// or one that lists no source, as All then binds every source, and no source for a tag that All rejects, with an
// unknown source or on a second field, as All then fails every request.
func allSources(t reflect.Type) (map[string]bool, bool) {
	var sources map[string]bool
	for i := range t.NumField() {
		tag := t.Field(i).Tag.Get("binding_source")
		if tag == "" {
			continue
		}
		if sources != nil {
			return nil, true // a second tag
		}
		sources = map[string]bool{}
		for name := range strings.SplitSeq(tag, ",") {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			if name != fiber.BindSourceBody && bindLocations[name] == "" {
				return nil, true // an unknown source
			}
			sources[name] = true
		}
	}
	return sources, len(sources) > 0
}

// bindBody is the request body a body bind documents: under the media type it binds, under both form media types
// for Form, which reads either, and under none for Body, which leaves it to the route's Consumes or DefaultConsumes.
// nil when the media type does not parse.
func bindBody(model any, mediaType string) *RouteRequestBody {
	switch mediaType = utils.TrimSpace(mediaType); mediaType {
	case "":
		return acceptedBody(model)
	case fiber.MIMEApplicationForm:
		return acceptedBody(model, fiber.MIMEApplicationForm, fiber.MIMEMultipartForm)
	default:
		if !isMediaType(mediaType) {
			return nil
		}
		return acceptedBody(model, mediaType)
	}
}

// acceptedBody is the request body Accepts(model, mediaTypes...) documents.
func acceptedBody(model any, mediaTypes ...string) *RouteRequestBody {
	var op Operation
	docAccepts(model, mediaTypes...)(&op)
	return op.RequestBody
}
