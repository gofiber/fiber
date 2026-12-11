package openapi

import (
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/binder"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

// typedRequest reads the request of a typed route: it rejects undeclared query parameters when strict, binds the
// request, transforms it and validates it.
type typedRequest[Req any] struct {
	binding   *typedBinding
	transform func(fiber.Ctx, *Req) error
	reqType   reflect.Type
	// schema is what WithSchemaValidation validates the request against; nil without it.
	schema *requestSchema
	// strictQuery holds the lower-cased names of the query parameters the request declares, when WithStrict
	// rejects the others; nil otherwise.
	strictQuery map[string]struct{}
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
		case slices.Contains(media, fiber.MIMEApplicationXML):
			r.bodyTag = tagXML
		default:
		}
	}
	jsonBody := r.binding.body != nil && r.bodyTag == tagJSON
	if cfg.strict && !jsonBody {
		panic("openapi: WithStrictBody needs a route with a JSON body, which " + method + " " + path + " has not")
	}
	r.binding.strict = cfg.strict || (cfg.strictAll && jsonBody)
	if cfg.schemaValidation {
		r.schema = newRequestSchema(reqType, method, path, r.binding.strict, r.bodyTag)
	}
	if cfg.strictAll {
		r.strictQuery = map[string]struct{}{}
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
				r.strictQuery[utilsstrings.ToLower(name)] = struct{}{}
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
	if r.schema != nil {
		if err := r.schema.validate(c); err != nil {
			return nil, err
		}
	}
	req := new(Req)
	fromBody, err := r.binding.bind(c, req)
	if err != nil {
		return nil, err
	}
	if err := r.transform(c, req); err != nil {
		return nil, err
	}
	if err := validateTyped(c, req, r.reqType, r.bodyTag, fromBody); err != nil {
		return nil, err
	}
	return req, nil
}

// rejectUnknownQuery answers 400 for each query parameter the request declares no field for.
func (r *typedRequest[Req]) rejectUnknownQuery(c fiber.Ctx) error {
	var fields []FieldError
	var reported map[string]struct{}
	for key := range c.RequestCtx().QueryArgs().All() {
		name := utils.UnsafeString(key)
		if cut := strings.IndexAny(name, "[."); cut > 0 {
			name = name[:cut]
		}
		if _, known := r.strictQuery[utilsstrings.ToLower(name)]; known {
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

// readJSONBody returns the body of a JSON request with its content codings undone, as the binder reads it: 415 for
// another media type, and the status Ctx.Body answers a body it cannot read or decode with (415 for a coding it
// does not undo, 501 for one it does not implement, 413 past BodyLimit), with the Accept-Encoding it sets, where
// decoding the text Ctx.Body returns instead would make it a 400.
func readJSONBody(c fiber.Ctx) ([]byte, error) {
	contentType := utilsstrings.ToLower(utils.UnsafeString(c.Request().Header.ContentType()))
	if binder.FilterFlags(utils.ParseVendorSpecificContentType(contentType)) != fiber.MIMEApplicationJSON {
		return nil, fiber.ErrUnsupportedMediaType
	}
	before := c.Response().StatusCode()
	body := c.Body()
	if after := c.Response().StatusCode(); after != before &&
		(after == fiber.StatusUnsupportedMediaType || after == fiber.StatusNotImplemented || after == fiber.StatusRequestEntityTooLarge) {
		return nil, fiber.NewError(after)
	}
	return body, nil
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
