package openapi

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/mediatype"
	"github.com/gofiber/fiber/v3/internal/unsent"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

// The bounds of what is kept, and documented, of the answers of a route. A handler can take the status and the media
// type of an answer from the request.
const (
	maxLearnedResponses = 64  // the pairs of a status and a media type kept of a route
	maxMediaTypes       = 8   // the media types kept of a status for the values fiber encoded, and as many for other bodies
	maxMediaTypeLength  = 255 // a type and a subtype of up to 127 characters (RFC 6838 Section 4.2)
	maxMediaTypeDigits  = 8   // a version or a date has no more, an ID nearly always
)

// anyMediaType stands for the media types of a status that are not kept: those past the bound, and those of the bodies
// that were sent without one, or with one that is none.
const anyMediaType = "*/*"

// learnedResponse is what a route answered with one status and media type.
type learnedResponse struct {
	shape     *valueShape // of the values sent; nil for a body fiber did not encode
	mediaType string      // lower-cased, without parameters; "" for an answer without a body
	status    int
	location  bool // a Location header was sent
	own       bool // the route itself answered, not only a Use handler in front of it
}

// answerKey is the key of the note of a value that a request encoded, among its user values: a *learnedResponse with
// the shape and the media type of the value. Its body is the first byte of the encoded value, which tells once the
// response is complete whether that is the body it goes out with; its status and its media type are not known before
// either. The value itself is not kept: its handler may change it, or use it for another request, once it returns.
type answerKey struct{ body *byte }

func answerKeyOf(body []byte) answerKey {
	if len(body) == 0 {
		return answerKey{}
	}
	return answerKey{&body[0]}
}

// noteAnswer notes what c encoded. It compares the value with what its route answered before under the status and media
// type of the moment, which are nearly always the final ones, so a known answer allocates nothing.
func (s *learnedStore) noteAnswer(c fiber.Ctx, data fiber.EncodeData) {
	if c.IsAbandoned() {
		return // what a handler encodes after a timeout answered is not sent
	}
	entry := s.answering(c)
	if entry == nil {
		return
	}
	mediaType := baseMediaType(data.MediaType)
	tag := formatTag(mediaType)
	var note *learnedResponse
	responses := loaded(&entry.responses)
	if i := findResponse(responses, data.Status, mediaType); i >= 0 && responses[i].shape != nil && !entry.restates.Load() {
		if known := &responses[i]; observe(known.shape, data.Value, tag) == known.shape {
			note = known // never changed once it is stored
		}
	}
	if note == nil {
		note = &learnedResponse{shape: observe(nil, data.Value, tag), mediaType: mediaType}
	}
	keepNote(c, answerKeyOf(c.Response().Body()), note)
}

// keepNote stores a note, unless a timeout has answered the request: the handlers in front of timeout.New go on then,
// and may be reading the user values. timeout.New holds the lock while it answers, as for abandonTimedOut in the core.
func keepNote(c fiber.Ctx, key answerKey, note *learnedResponse) {
	if mu, ok := c.Locals(wiretarget.TimeoutAnswerKey).(*sync.Mutex); ok {
		if !mu.TryLock() {
			return
		}
		defer mu.Unlock()
	}
	if !c.IsAbandoned() {
		c.RequestCtx().SetUserValue(key, note)
	}
}

// sentNote returns the note of the value that the body of the complete response of c holds, or nil. A body with a
// content coding is taken for that of the last value, as compressing a body replaces it.
func sentNote(c fiber.Ctx) *learnedResponse {
	ctx, resp := c.RequestCtx(), c.Response()
	if resp.IsBodyStream() {
		return nil
	}
	if note, ok := ctx.UserValue(answerKeyOf(resp.Body())).(*learnedResponse); ok {
		return note
	}
	if len(resp.Header.ContentEncoding()) == 0 {
		return nil
	}
	var last *learnedResponse
	ctx.VisitUserValuesAll(func(key, value any) {
		if _, ok := key.(answerKey); !ok {
			return
		}
		if note, ok := value.(*learnedResponse); ok {
			last = note
		}
	})
	return last
}

// learnAnswer stores what the complete response of c shows that the earlier ones of its route did not.
func (s *learnedStore) learnAnswer(c fiber.Ctx) {
	entry := s.answering(c)
	if entry == nil {
		return
	}
	resp := c.Response()
	seen := learnedResponse{status: resp.StatusCode(), own: c.Route() == entry.route}
	switch {
	case seen.status < 100 || seen.status > 599:
		return
	case unsent.Is(c.RequestCtx()) && seen.status != fiber.StatusSwitchingProtocols:
		return // what a handler that took over the connection answers is not known, but for an upgrade, as to a WebSocket
	case !seen.own && (seen.status < 300 || seen.status == fiber.StatusNotModified):
		return // a file or a page of the Use handler's own, or a copy of an answer the route gave before
	default:
	}
	if (resp.IsBodyStream() || len(resp.Body()) > 0) && !bodylessStatus(seen.status) && c.Method() != fiber.MethodHead {
		seen.mediaType = cmp.Or(baseMediaType(utils.UnsafeString(resp.Header.ContentType())), anyMediaType)
		note := sentNote(c)
		switch {
		case note == nil || !utils.EqualFold(note.mediaType, seen.mediaType):
		case note.status != 0 && note.status != seen.status:
			// It is what the route is known to send with another status, which can be more than this value. From now on
			// the route's values are described on their own.
			entry.restates.Store(true)
		default:
			seen.shape = note.shape
		}
	}
	// A 200 has no use for a Location (RFC 9110 Section 10.2.2), and is the answer that must cost the least.
	seen.location = seen.status != fiber.StatusOK && len(resp.Header.Peek(fiber.HeaderLocation)) > 0
	s.learnResponse(entry, seen)
}

// answering returns the entry of the route the request of c was for, also when a Use handler answers in its place, and
// nil for a request no endpoint answers, such as an unmatched path, or one whose endpoint is not documented.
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

// learnResponse stores what an answer of a route shows that its earlier ones with this status and media type did not.
func (s *learnedStore) learnResponse(entry *learnedRoute, seen learnedResponse) {
	if _, _, changed := merged(loaded(&entry.responses), seen); !changed {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	responses := loaded(&entry.responses) // a concurrent request may have shown the same since
	at, response, changed := merged(responses, seen)
	if !changed {
		return
	}
	next := slices.Clone(responses) // a document may be reading the current array
	if at >= 0 {
		next[at] = response
	} else {
		// The media type can point into the buffer of the request.
		response.mediaType = utilsstrings.ToLower(strings.Clone(response.mediaType))
		next = append(next, response)
	}
	entry.responses.Store(&next)
	s.changed(entry)
}

// merged returns what the answers of a route add up to with one more: the index of the answers it belongs to, -1 for
// the first of its status and media type, what they are with it, and whether that is anything new.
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

// hasRoomFor reports whether one more media type is kept of the status of seen, for a value fiber encoded or another body.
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

// namesMediaType reports whether a content type without its parameters is a type and a subtype, and neither longer than
// one can be nor with the digits of an ID, which a handler can have taken from the request.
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

// answeredSuccess reports whether the route itself was seen to succeed. A 304 is no success of its own: it says that the
// client has the answer already.
func answeredSuccess(answered map[string][]learnedResponse) bool {
	for status, answers := range answered {
		if status < "4" && status != "304" && slices.ContainsFunc(answers, func(answer learnedResponse) bool { return answer.own }) {
			return true
		}
	}
	return false
}

// addAnswered adds what the route was seen to answer to its responses: a response for a status that neither the route
// nor the config documents, and to one that they do what it leaves open, its body and the Location header.
func (b *specBuilder) addAnswered(responses map[string]response, doc *Operation, facts *routeFacts) {
	for _, status := range sortedKeys(facts.answered) {
		answers := facts.answered[status]
		resp, documented := responses[status]
		declared, isDeclared := doc.Responses[status]
		produces := doc.Produces // the media type of what the route declares, or was seen to answer, without one
		if status >= "4" && b.cfg.errorsOfApp {
			produces = "" // errors have the format of the app, not that of the route's success
		}
		if !documented {
			configured, mediaType, ok := configuredResponse(facts, b.cfg, status)
			switch {
			case ok:
				declared, isDeclared = configured, true
				if status[0] != '2' || mediaType != produces {
					produces = "" // the route's media type is that of its success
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
			header := headerObject("Where the client is sent", schemaTypeString)
			if status[0] == '2' {
				header = headerObject("The address of what the request made", schemaTypeString)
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

// describeBodies gives each media type of a declared response that says nothing of its body the schema of what the
// route was seen to send with it.
func (b *specBuilder) describeBodies(content map[string]map[string]any, declared *RouteResponse, answers []learnedResponse) {
	for mediaType, entry := range content {
		if describesBody(declared, mediaType) {
			continue
		}
		if i := findResponse(answers, answers[0].status, baseMediaType(mediaType)); i >= 0 && answers[i].shape != nil {
			maps.Copy(entry, contentEntryFor(mediaType, &RouteMediaType{Schema: answers[i].shape}, b.reg))
		}
	}
}

// describesBody reports whether a declared response says what its body of a media type holds.
func describesBody(resp *RouteResponse, mediaType string) bool {
	if media, ok := resp.Content[mediaType]; ok {
		return media.Schema != nil || media.SchemaRef != "" || media.ItemSchema != nil || media.Example != nil || len(media.Examples) > 0
	}
	return resp.Schema != nil || resp.SchemaRef != "" || resp.Example != nil || len(resp.Examples) > 0
}

// answeredContent is the content of the answers of one status, by media type; nil when none had a body. A route that
// sent more types of body fiber did not encode than are kept, such as one that serves files, documents any type for them.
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

// unencodedSchema describes a body of a media type that fiber did not encode: text, a format whose content is not
// known, which has no schema, or bytes.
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
