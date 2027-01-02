package openapi

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/mediatype"
	"github.com/gofiber/fiber/v3/internal/requestwatch"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
	"github.com/valyala/fasthttp"
)

// Limits on what is kept and documented of the answers of a route. A handler can take the status and the media type of
// an answer from the request.
const (
	maxLearnedResponses = 64  // combinations of a status and a media type per route
	maxMediaTypes       = 8   // media types per status for values that Fiber encoded, and as many for other bodies
	maxMediaTypeLength  = 255 // a type and a subtype of up to 127 characters each (RFC 6838 Section 4.2)
	maxMediaTypeDigits  = 8   // a version or a date has no more digits, an ID nearly always does
)

// anyMediaType stands in for the media types of a status that are not kept: those beyond the limit, and those of bodies
// that were sent without a valid media type.
const anyMediaType = "*/*"

// learnedResponse is what a route answered with one status and media type.
type learnedResponse struct {
	shape     *valueShape // of the values sent; nil for a body that Fiber did not encode
	mediaType string      // lower-cased, without parameters; "" for an answer without a body
	status    int
	location  bool // a Location header was sent
	own       bool // the route itself answered, not only a Use handler in front of it
}

// Encode notes the shape and the media type of a value that c encoded. It compares the value with what the route has
// answered under the current status and media type. These are nearly always the final ones, so a known answer allocates
// nothing. The value itself is not kept, because its handler may change it or use it for another request after it
// returns.
func (s *learnedStore) Encode(c fiber.Ctx, value any, note *requestwatch.Note) {
	*note = requestwatch.Note{}
	entry, resp := s.answering(c), c.Response()
	if entry == nil || len(resp.Body()) == 0 {
		return
	}
	mediaType := baseMediaType(utils.UnsafeString(resp.Header.ContentType()))
	values := observer{inferKey: s.inferKey, route: entry.route, tag: formatTag(mediaType)}
	note.SetBody(resp.Body())
	responses := loaded(&entry.responses)
	if i := findResponse(responses, resp.StatusCode(), mediaType); i >= 0 && responses[i].shape != nil && !entry.restates.Load() {
		if known := &responses[i]; values.observe(known.shape, value) == known.shape {
			note.Value = known // never changed once it is stored
			return
		}
	}
	note.Value = &learnedResponse{shape: values.observe(nil, value), mediaType: strings.Clone(mediaType)}
}

// sentValue returns what was noted about the value that resp finally has as its body, or nil.
func sentValue(resp *fasthttp.Response, note *requestwatch.Note) *learnedResponse {
	if resp.IsBodyStream() || !note.HasBody(resp.Body()) {
		return nil
	}
	encoded, ok := note.Value.(*learnedResponse)
	if !ok {
		return nil
	}
	return encoded
}

// Respond stores what the complete response of c adds to the earlier answers of its route.
func (s *learnedStore) Respond(c fiber.Ctx, note *requestwatch.Note) {
	entry := s.answering(c)
	if entry == nil {
		return
	}
	after := answer.Of(c.IsAbandoned(), c.RequestCtx())
	resp := after.Response()
	seen := learnedResponse{status: resp.StatusCode(), own: c.Route() == entry.route}
	switch {
	case seen.status < 100 || seen.status > 599:
		return
	case after.Unsent() && seen.status != fiber.StatusSwitchingProtocols:
		return // the answer of a handler that took over the connection is unknown, except for an upgrade, such as to a WebSocket
	case !seen.own && (seen.status < 300 || seen.status == fiber.StatusNotModified):
		return // the Use handler sent a file or a page of its own, or a copy of an earlier answer of the route
	default:
	}
	hasContent := resp.IsBodyStream() || len(resp.Body()) > 0 || (!after.TimedOut() && after.Gone())
	if hasContent && !bodylessStatus(seen.status) && c.Method() != fiber.MethodHead {
		seen.mediaType = cmp.Or(baseMediaType(utils.UnsafeString(resp.Header.ContentType())), anyMediaType)
		encoded := sentValue(resp, note)
		retyped := encoded != nil && !utils.EqualFold(encoded.mediaType, seen.mediaType)
		switch {
		case encoded == nil || (retyped && !sameFormat(encoded.mediaType, seen.mediaType)):
		case encoded.status != 0 && (retyped || encoded.status != seen.status):
			// The handler set the status or the media type after encoding the value. The note then describes what the
			// route sends with the earlier ones, which can be more than this value, so from now on the values of this
			// route are described on their own.
			entry.restates.Store(true)
		default:
			seen.shape = encoded.shape
		}
	}
	// A Location has no meaning on a 200 (RFC 9110 Section 10.2.2), and a 200 has to stay the cheapest answer to learn.
	seen.location = seen.status != fiber.StatusOK && len(resp.Header.Peek(fiber.HeaderLocation)) > 0
	s.learnResponse(entry, seen)
}

// sameFormat reports whether two media types stand for the same format, as application/json and application/problem+json
// do.
func sameFormat(a, b string) bool {
	tag := formatTag(a)
	return tag != "" && tag == formatTag(b)
}

// answering returns the entry of the route that the request of c was for, even if a Use handler answered in its place.
// It returns nil if no endpoint answers the request, as with an unmatched path, or if the endpoint is not documented.
func (s *learnedStore) answering(c fiber.Ctx) *learnedRoute {
	route := c.Endpoint()
	if route == nil || len(route.Handlers) == 0 {
		return nil
	}
	if entry := s.route(route); !entry.undocumented {
		return entry
	}
	return nil
}

// learnResponse stores what an answer adds to the earlier answers of the route with the same status and media type.
func (s *learnedStore) learnResponse(entry *learnedRoute, seen learnedResponse) {
	if _, _, changed := merged(loaded(&entry.responses), seen); !changed {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	responses := loaded(&entry.responses) // another request may have stored the same in the meantime
	at, response, changed := merged(responses, seen)
	if !changed {
		return
	}
	next := slices.Clone(responses) // a document may be reading the current array
	if at >= 0 {
		next[at] = response
	} else {
		// The media type can point into the request's buffer.
		response.mediaType = utilsstrings.ToLower(strings.Clone(response.mediaType))
		next = append(next, response)
	}
	entry.responses.Store(&next)
	s.changed(entry)
}

// merged adds an answer to the known answers of a route. It returns the index of the entry the answer belongs to, or -1
// if it is the first with its status and media type, that entry with the answer merged in, and whether the answer added
// anything.
func merged(responses []learnedResponse, seen learnedResponse) (at int, response learnedResponse, changed bool) { //nolint:nonamedreturns // three results read better named
	at = findResponse(responses, seen.status, seen.mediaType)
	if at < 0 && seen.mediaType != "" && (!hasRoomFor(responses, &seen) || !namesMediaType(seen.mediaType)) {
		seen.mediaType, seen.shape = anyMediaType, nil
		at = findResponse(responses, seen.status, anyMediaType)
	}
	if at < 0 {
		return at, seen, len(responses) < maxLearnedResponses
	}
	response = responses[at]
	response.shape = response.shape.combine(seen.shape)
	response.location = response.location || seen.location
	response.own = response.own || seen.own
	return at, response, response != responses[at]
}

// hasRoomFor reports whether another media type can be kept for the status of seen. Values that Fiber encoded and other
// bodies are counted separately.
func hasRoomFor(responses []learnedResponse, seen *learnedResponse) bool {
	kept := 0
	for i := range responses {
		known := &responses[i]
		if known.status == seen.status && known.mediaType != "" && known.mediaType != anyMediaType && (known.shape == nil) == (seen.shape == nil) {
			kept++
		}
	}
	return kept < maxMediaTypes
}

// namesMediaType reports whether a content type without its parameters consists of a type and a subtype. A handler can
// take the content type from the request, so one that is too long or has as many digits as an ID is rejected.
func namesMediaType(mediaType string) bool {
	typ, subtype, ok := strings.Cut(mediaType, "/")
	if !ok || len(mediaType) > maxMediaTypeLength || !mediatype.IsToken(utils.UnsafeBytes(typ)) || !mediatype.IsToken(utils.UnsafeBytes(subtype)) {
		return false
	}
	digits := 0
	for i := range len(mediaType) {
		if c := mediaType[i]; c >= '0' && c <= '9' {
			digits++
		}
	}
	return digits <= maxMediaTypeDigits
}

// findResponse returns the index of the answers with a status and media type, or -1.
func findResponse(responses []learnedResponse, status int, mediaType string) int {
	return slices.IndexFunc(responses, func(r learnedResponse) bool {
		return r.status == status && utils.EqualFold(r.mediaType, mediaType)
	})
}

// baseMediaType is a content type without its parameters.
func baseMediaType(contentType string) string {
	base, _, _ := utils.CutByte(contentType, ';')
	return utils.TrimSpace(base)
}

// byStatus groups the answers of a route by the key of their status.
func byStatus(answers []learnedResponse) map[string][]learnedResponse {
	if len(answers) == 0 {
		return nil
	}
	grouped := make(map[string][]learnedResponse, len(answers))
	for i := range answers {
		key := responseKey(answers[i].status)
		grouped[key] = append(grouped[key], answers[i])
	}
	return grouped
}

// answeredSuccess reports whether the route itself was seen to succeed. A 304 does not count, because it only says that
// the client has the answer already.
func answeredSuccess(answered map[string][]learnedResponse) bool {
	for status, answers := range answered {
		if status < "4" && status != "304" && slices.ContainsFunc(answers, func(answer learnedResponse) bool { return answer.own }) {
			return true
		}
	}
	return false
}

// addAnswered adds the learned answers of the route to its responses. A status that neither the route nor the config
// documents gets a new response. An existing response only gets what it leaves open, which can be its body and the
// Location header.
func (b *specBuilder) addAnswered(r *fiber.Route, responses map[string]response, doc *Operation, facts *routeFacts) {
	if infer := b.cfg.InferKey; infer != nil {
		b.reg.publishesKey = func(key string) bool { return infer(r, key) }
	}
	for _, status := range sortedKeys(facts.answered) {
		answers := facts.answered[status]
		resp, documented := responses[status]
		declared, isDeclared := doc.Responses[status]
		produces := doc.Produces // the media type for responses that come without one
		if status >= "4" && b.cfg.errorsOfApp {
			produces = "" // errors have the format of the app; Produces is for the route's success
		}
		if !documented {
			configured, mediaType, ok := configuredResponse(facts, b.cfg, status)
			switch {
			case ok:
				declared, isDeclared = configured, true
				if status[0] != '2' || mediaType != produces {
					produces = "" // Produces only applies to the route's success
				}
				resp = convertRouteResponses(map[string]RouteResponse{status: configured}, mediaType, b.reg)[status]
			case produces != "" && status[0] == '2' && sentBody(answers):
				isDeclared = true
				resp = response{Description: responseDescription(status), Content: map[string]map[string]any{produces: {}}}
			default:
				resp = response{Description: responseDescription(status)}
			}
		}
		switch {
		case isDeclared && (produces != "" || len(declared.MediaTypes) > 0 || len(declared.Content) > 0 || describesBody(&declared, "")):
			b.describeBodies(resp.Content, &declared, answers)
		case documented && status >= "4" && b.cfg.ErrorSchema != nil && !b.cfg.errorsOfApp:
			// The config says what the errors of the document look like.
		default:
			resp.Content = b.answeredContent(answers)
		}
		if slices.ContainsFunc(answers, func(answer learnedResponse) bool { return answer.location }) {
			header := headerObject("The URL the client is redirected to", schemaTypeString)
			if status[0] == '2' {
				header = headerObject("The URL of the resource that the request created", schemaTypeString)
			}
			setFormat(schemaMap(header["schema"]), "uri-reference")
			addHeader(&resp, fiber.HeaderLocation, header)
		}
		responses[status] = resp
	}
}

// sentBody reports whether any of the answers had a body.
func sentBody(answers []learnedResponse) bool {
	return slices.ContainsFunc(answers, func(answer learnedResponse) bool { return answer.mediaType != "" })
}

// describeBodies fills in the bodies that a declared response does not describe. Each media type gets the schema of
// what the route was seen to send with it.
func (b *specBuilder) describeBodies(content map[string]map[string]any, declared *RouteResponse, answers []learnedResponse) {
	for _, mediaType := range sortedKeys(content) {
		if describesBody(declared, mediaType) {
			continue
		}
		if i := findResponse(answers, answers[0].status, baseMediaType(mediaType)); i >= 0 && answers[i].shape != nil {
			maps.Copy(content[mediaType], contentEntryFor(mediaType, &RouteMediaType{Schema: answers[i].shape}, b.reg))
		}
	}
}

// describesBody reports whether a declared response describes its body of a media type.
func describesBody(resp *RouteResponse, mediaType string) bool {
	if media, ok := resp.Content[mediaType]; ok {
		return media.Schema != nil || media.SchemaRef != "" || media.ItemSchema != nil || media.Example != nil || len(media.Examples) > 0
	}
	return resp.Schema != nil || resp.SchemaRef != "" || resp.Example != nil || len(resp.Examples) > 0
}

// answeredContent returns the content of the answers with one status by media type, or nil if none had a body. If the
// route sent bodies that Fiber did not encode with more media types than are kept, as one that serves files can, those
// bodies are documented as any type.
func (b *specBuilder) answeredContent(answers []learnedResponse) map[string]map[string]any {
	if !sentBody(answers) {
		return nil
	}
	sentAny := slices.ContainsFunc(answers, func(answer learnedResponse) bool { return answer.mediaType == anyMediaType })
	content := make(map[string]map[string]any)
	for i := range answers {
		mediaType := answers[i].mediaType
		switch {
		case mediaType == "":
		case answers[i].shape != nil:
			content[mediaType] = contentEntryFor(mediaType, &RouteMediaType{Schema: answers[i].shape}, b.reg)
		case sentAny:
			content[anyMediaType] = map[string]any{}
		default:
			content[mediaType] = map[string]any{}
			if schema := unencodedSchema(mediaType); schema != nil {
				content[mediaType]["schema"] = schema
			}
		}
	}
	return content
}

// unencodedSchema describes a body that Fiber did not encode, by its media type: a string for text, a binary string for
// bytes, and no schema for a format such as JSON, because its content is not known.
func unencodedSchema(mediaType string) map[string]any {
	switch {
	case formatTag(mediaType) != "":
		return nil
	case strings.HasPrefix(utilsstrings.ToLower(mediaType), "text/"):
		return map[string]any{schemaKeyType: schemaTypeString}
	default:
		return map[string]any{schemaKeyType: schemaTypeString, schemaKeyFormat: schemaFormatBinary}
	}
}
