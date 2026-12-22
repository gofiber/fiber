package openapi

import (
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/unsent"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

// The bounds of what is kept, and documented, of the answers of a route. A handler can take the status and the media
// type of an answer from the request.
const (
	maxLearnedResponses = 64 // the pairs of a status and a media type kept of a route
	maxPlainMediaTypes  = 8  // the media types documented for the bodies of a status fiber did not encode, before "*/*"
)

// learnedResponse is what a route answered with one status and media type.
type learnedResponse struct {
	shape     *valueShape // of the values sent; nil for a body fiber did not encode
	mediaType string      // lower-cased, without parameters; "" for an answer without a body
	status    int
	location  bool // a Location header was sent
}

// answerKey is the key of the last value a request encoded among its user values: a *learnedResponse with the shape and
// the media type of the value. It is kept until the response is complete, as the status and the media type it goes out
// with, or whether it does, are not known before. The value itself is not kept: its handler may change it, or use it
// for another request, once it returns.
type answerKey struct{}

// noteAnswer notes what c encoded. It compares the value with what its route answered before under the status and media
// type of the moment, which are nearly always the final ones, so a known answer allocates nothing.
func (s *learnedStore) noteAnswer(c fiber.Ctx, data fiber.EncodeData) {
	entry := s.answering(c)
	if entry == nil {
		return
	}
	mediaType := baseMediaType(data.MediaType)
	tag := formatTag(mediaType)
	var note *learnedResponse
	responses := loaded(&entry.responses)
	if i := findResponse(responses, data.Status, mediaType); i >= 0 && responses[i].shape != nil {
		if known := &responses[i]; observe(known.shape, data.Value, tag) == known.shape {
			note = known // never changed once it is stored
		}
	}
	if note == nil {
		note = &learnedResponse{shape: observe(nil, data.Value, tag), mediaType: mediaType}
	}
	c.RequestCtx().SetUserValue(answerKey{}, note)
}

// learnAnswer stores what the complete response of c shows that the earlier ones of its route did not.
func (s *learnedStore) learnAnswer(c fiber.Ctx) {
	entry := s.answering(c)
	if entry == nil {
		return
	}
	resp := c.Response()
	seen := learnedResponse{status: resp.StatusCode()}
	// What a handler that took over the connection answers is not known, but for an upgrade, such as to a WebSocket.
	if seen.status < 100 || seen.status > 599 || (unsent.Is(c.RequestCtx()) && seen.status != fiber.StatusSwitchingProtocols) {
		return
	}
	if (resp.IsBodyStream() || len(resp.Body()) > 0) && !bodylessStatus(seen.status) && c.Method() != fiber.MethodHead {
		seen.mediaType = baseMediaType(utils.UnsafeString(resp.Header.ContentType()))
		note, ok := c.RequestCtx().UserValue(answerKey{}).(*learnedResponse)
		if ok && utils.EqualFold(note.mediaType, seen.mediaType) {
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
	if at < 0 {
		if seen.mediaType != "" && !isMediaType(seen.mediaType) {
			seen.mediaType, seen.shape = "", nil // a content type that is none describes no body
			return merged(responses, seen)
		}
		return at, seen, len(responses) < maxLearnedResponses
	}
	response = responses[at]
	response.shape = response.shape.combine(seen.shape)
	response.location = response.location || seen.location
	return at, response, response != responses[at]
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

// answeredSuccess reports whether one of the statuses a route answered with is not an error.
func answeredSuccess(answered map[string][]learnedResponse) bool {
	for status := range answered {
		if status < "4" {
			return true
		}
	}
	return false
}

// addAnswered adds what the route was seen to answer to its responses: a response for a status they do not have, and
// to a declared one what it leaves open, its body and the Location header.
func (b *specBuilder) addAnswered(responses map[string]response, doc *Operation, answered map[string][]learnedResponse) {
	for _, status := range sortedKeys(answered) {
		answers := answered[status]
		resp, documented := responses[status]
		if !documented {
			resp = response{Description: responseDescription(status)}
		}
		declared, isResponse := doc.Responses[status]
		switch {
		case isResponse && describesBody(&declared):
		case isResponse && len(declared.MediaTypes) > 0:
			for mediaType := range resp.Content {
				if i := findResponse(answers, answers[0].status, baseMediaType(mediaType)); i >= 0 && answers[i].shape != nil {
					resp.Content[mediaType] = contentEntryFor(mediaType, &RouteMediaType{Schema: answers[i].shape}, b.reg)
				}
			}
		case isResponse || !documented || b.cfg.ErrorSchema == nil: // the last for a declared error
			resp.Content = b.answeredContent(answers)
		default:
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

// describesBody reports whether a declared response says what its body holds.
func describesBody(resp *RouteResponse) bool {
	return resp.Schema != nil || resp.SchemaRef != "" || resp.Example != nil || len(resp.Examples) > 0 || len(resp.Content) > 0
}

// answeredContent is the content of the answers of one status, by media type; nil when none had a body. A route that
// sent many types of body fiber did not encode, such as one that serves files, documents any type for them.
func (b *specBuilder) answeredContent(answers []learnedResponse) map[string]map[string]any {
	content := make(map[string]map[string]any)
	var plain []string
	for i := range answers {
		mediaType := answers[i].mediaType
		if mediaType == "" {
			continue
		}
		media := RouteMediaType{}
		if answers[i].shape != nil {
			media.Schema = answers[i].shape
		} else {
			plain = append(plain, mediaType)
			if schema := unencodedSchema(mediaType); schema != nil {
				media.Schema = schema
			}
		}
		content[mediaType] = contentEntryFor(mediaType, &media, b.reg)
	}
	if len(plain) > maxPlainMediaTypes {
		for _, mediaType := range plain {
			delete(content, mediaType)
		}
		content["*/*"] = map[string]any{}
	}
	if len(content) == 0 {
		return nil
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
		return map[string]any{schemaKeyType: schemaTypeString, schemaKeyFormat: "binary"}
	}
}
