package proxy

import (
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/byterange"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/fiber/v3/internal/headerlookup"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// hopByHopHeaders are the RFC 9110 §7.6.1 connection-level headers that
// intermediaries must not forward. Stripping these prevents request
// smuggling (Transfer-Encoding/TE), proxy-credential forwarding
// (Proxy-Authorization), and protocol-upgrade leaks.
//
// Proxy-Connection is one of the five the section has an intermediary remove
// whether or not Connection lists them, with Keep-Alive, TE, Transfer-Encoding
// and Upgrade: what a client sends a proxy in place of Connection (RFC 9112
// Appendix C.2.2) is about its connection to this hop, not to the next.
var hopByHopHeaders = []string{
	fiber.HeaderConnection,
	fiber.HeaderKeepAlive,
	fiber.HeaderProxyAuthenticate,
	fiber.HeaderProxyAuthorization,
	fasthttp.HeaderProxyConnection, // fiber has no constant for it
	fiber.HeaderTE,
	fiber.HeaderTrailer,
	fiber.HeaderTransferEncoding,
	fiber.HeaderUpgrade,
}

// forwardedPrefix opens the X-Forwarded-* fields (For, Host, Proto, Port and
// the rest), which an app behind a trusted proxy reads for the client's
// address, host and scheme, as Fiber's own Ctx does.
const forwardedPrefix = "X-Forwarded-"

// isForwardingHeader reports whether name is a field that tells the upstream
// about the client as this hop saw it: X-Real-IP, which the forwarding
// helpers write, Forwarded (RFC 7239) and every X-Forwarded-* field.
//
// A client listing one of these in Connection does not have it removed. RFC
// 9110 §7.6.1 has an intermediary take the listed fields out of the message
// it received and then replace Connection with options of its own; the fields
// it writes for the next hop are its own, not the client's to name. The
// helpers write X-Real-IP once the listing has been applied, but X-Forwarded-*
// set by the application, and the X-Real-IP it sets by hand before Do, are
// written before it and cannot be told from a line the client sent. Leaving
// the family alone keeps the upstream's view of the client with this hop. The
// client gives up nothing: a forwarding field it sends is forwarded whenever
// Connection does not name it, so the listing could only ever take away a
// line this hop or the application wrote.
func isForwardingHeader(name string) bool {
	return utils.HasPrefixFold(name, forwardedPrefix) ||
		utils.EqualFold(name, realIPHeader) ||
		utils.EqualFold(name, fiber.HeaderForwarded)
}

// maxConnectionOptions bounds the names a message may list in Connection plus
// the other spellings of a removed name that a raw store holds, here, in
// setRealIP and on a redirect: each costs a scan of every header and trailer line.
const maxConnectionOptions = 32

// stripHopByHopRequestHeaders removes RFC 9110 §7.6.1 hop-by-hop headers
// from req. Callers can pass header names in except to preserve specific
// headers — used by the legacy KeepConnectionHeader option to retain the
// literal Connection header while still dropping the other hop-by-hop
// headers. It reports false, for the caller to refuse the request, when
// that takes more than maxConnectionOptions names and spellings.
func stripHopByHopRequestHeaders(req *fasthttp.Request, normalized bool, except ...string) bool { //nolint:revive // flag-parameter: normalized is a property of the header store
	// Headers listed in Connection must be removed first so the listing is
	// honored before the Connection field itself is dropped. A walk of its
	// own rather than delConnectionListedHeaders, which the response keeps:
	// the forwarding fields are not the client's to remove (see
	// isForwardingHeader). The names alias the Connection value buffers,
	// which is sound for the reason given there.
	budget := maxConnectionOptions
	for name := range headerlist.AllLines(fieldname.Lines(&req.Header, fiber.HeaderConnection, normalized)) {
		budget--
		if budget < 0 {
			return false
		}
		// Nor is Host, which the request cannot be sent without, or Early-Data, which an intermediary MUST NOT remove
		// and MUST NOT be listed here (RFC 8470 Section 5.1).
		if isForwardingHeader(name) || utils.EqualFold(name, fiber.HeaderHost) || utils.EqualFold(name, fiber.HeaderEarlyData) {
			continue
		}
		if budget = fieldname.DelWithin(&req.Header, name, normalized, budget); budget < 0 {
			return false
		}
	}
	for _, h := range hopByHopHeaders {
		if fieldname.ContainsFold(except, h) {
			continue
		}
		if budget = fieldname.DelWithin(&req.Header, h, normalized, budget); budget < 0 {
			return false
		}
	}
	return true
}

const maxStatusCode = 599

// sanitizeUpstreamResponse readies an upstream response for the client, before a
// ModifyResponse hook or a Do caller sees it: its trailer section is discarded
// whatever the hop-by-hop policy, since the proxy answers with a sized body, which
// has no trailer section, and deleting Trailer alone would have fasthttp return the
// received fields to the header section, where a recipient must not merge them
// (RFC 9110 §6.5.1); then the hop-by-hop fields are stripped unless the policy keeps
// them, except naming the ones to keep. On either failure, more trailer names than
// fieldname.MaxTrailers (each costs a scan of the header) or the strip's budget running
// out, res is reset so none of the upstream's fields go out with the 502 Bad Gateway
// returned. A response that is not final, or whose status is past 599 (RFC 9110 §15), is
// refused the same way, whatever the policy, as is a 2xx when connect says that it answers a
// CONNECT request.
//
// The HTTP version of the upstream's status line is dropped, so that the response goes out in the
// proxy's own: an intermediary MUST send its own HTTP-version in what it forwards (RFC 9112 §2.3).
// Under the status line of an HTTP/1.0 upstream the client took the connection for closed and
// read a body the proxy sends chunked as it stood.
func sanitizeUpstreamResponse(res *fasthttp.Response, connect bool, policy SecurityPolicy, except ...string) error { //nolint:revive // flag-parameter: connect is the method of the request answered
	// fasthttp hands over a 101 and a status below 100 as the result. The proxy does not tunnel, and a front end
	// that starts relaying bytes on a 101 would hand its client a raw connection to this server. A 2xx to CONNECT
	// announces a tunnel as well (RFC 9110 §9.3.6): a front end has to relay bytes from there on, and what the
	// client sends next would be read here as requests that front end never saw.
	status := res.StatusCode()
	if status < fasthttp.StatusOK || status > maxStatusCode || (connect && status < fasthttp.StatusMultipleChoices) {
		resetUpstreamResponse(res)
		return fiber.ErrBadGateway
	}
	if !fieldname.DropResponseTrailers(&res.Header) || !policy.KeepHopByHopHeaders && !stripHopByHopResponseHeaders(res, except...) {
		resetUpstreamResponse(res)
		return fiber.ErrBadGateway
	}
	res.Header.SetProtocol(nil)
	return nil
}

// stripHopByHopResponseHeaders applies the same filtering on the way back.
// It reports false when the same budget runs out.
//
// It takes no normalized argument: a proxied response is parsed by the outbound
// fasthttp.Client, whose own setting is independent of the app's, so ask the
// header. One pass finds every spelling, cheaper than the per-name scan.
func stripHopByHopResponseHeaders(res *fasthttp.Response, except ...string) bool {
	// Headers listed in Connection must be removed first so the listing is
	// honored before the Connection field itself is dropped.
	budget := delConnectionListedHeaders(&res.Header, fieldname.Lines(&res.Header, fiber.HeaderConnection, false))

	names := hopByHopHeaders
	if len(except) > 0 {
		names = make([]string, 0, len(hopByHopHeaders))
		for _, h := range hopByHopHeaders {
			if !fieldname.ContainsFold(except, h) {
				names = append(names, h)
			}
		}
	}
	return budget >= 0 && fieldname.DelSetWithin(&res.Header, names, budget)
}

// delConnectionListedHeaders deletes every comma-separated header name
// listed inside one or more Connection header fields, per RFC 9110 §7.6.1,
// without copying the values or collecting the names into a slice. The
// names handed to Del alias the Connection value buffers; that is sound
// because fasthttp's Del only re-slices the header's entry list — it never
// rewrites other entries' key/value buffers — and Del does not retain the
// name after returning. It returns what is left of maxConnectionOptions, or
// -1 once the names and their spellings need more.
//
// This is the response's walk. The request has one of its own in
// stripHopByHopRequestHeaders, which leaves the forwarding fields alone.
func delConnectionListedHeaders(h fieldname.Deleter, values [][]byte) int {
	budget := maxConnectionOptions
	for name := range headerlist.AllLines(values) {
		budget--
		if budget < 0 {
			return -1
		}
		if budget = fieldname.DelWithin(h, name, false, budget); budget < 0 {
			return -1
		}
	}
	return budget
}

// realIPHeader is the field the proxy overwrites with the peer address Fiber
// derived, so an upstream reading it sees this hop's view rather than the
// client's claim.
const realIPHeader = "X-Real-IP"

// setRealIP replaces every inbound X-Real-IP field line with ip, the peer
// address Fiber derived. Set alone overwrites the first and leaves the rest, so
// a client sending it twice kept a value of its own on the wire.
//
// The caller reads ip with realIP, from the request as received and before
// any field is removed: with ProxyHeader set to "X-Real-IP", c.IP() reads the
// very header being replaced, and deleting first handed the upstream an empty
// value; set to another name, it may read one the client listed in Connection.
// It reports false, for the caller to refuse the request, when the field is
// spelled in more than maxConnectionOptions other ways.
func setRealIP(c fiber.Ctx, ip []byte) bool {
	// Add, not Set: nothing is left to replace, and Add says what is meant.
	// fieldname.DelWithin rather than Del so a differently-spelled line does not
	// survive beside it.
	if fieldname.DelWithin(&c.Request().Header, realIPHeader, headerlookup.Canonical(c), maxConnectionOptions) < 0 {
		return false
	}
	c.Request().Header.AddBytesV(realIPHeader, ip)
	return true
}

// screenFieldNames refuses a field name that is not a token, which fasthttp forwards as sent and an upstream may end
// the header section at, hiding the lines written behind it. With realIP it removes the names a CGI upstream reads as
// X-Real-IP, within maxConnectionOptions: "_" stands for "-" there (RFC 3875 Section 4.1.18), in some for any punctuation.
func screenFieldNames(h *fasthttp.RequestHeader, realIP bool) error { //nolint:revive // flag-parameter: realIP says whether the caller writes X-Real-IP
	var err error
	var aliases []string
	h.All()(func(k, _ []byte) bool { // called, not ranged, which heap-allocates the loop state
		if !fieldname.IsToken(k) {
			err = fiber.ErrBadRequest
			return false
		}
		if realIP && isRealIPAlias(k) && !slices.Contains(aliases, utils.UnsafeString(k)) {
			if len(aliases) == maxConnectionOptions {
				err = fiber.ErrRequestHeaderFieldsTooLarge
				return false
			}
			aliases = append(aliases, string(k))
		}
		return true
	})
	if err != nil {
		return err
	}
	for _, alias := range aliases {
		h.Del(alias)
	}
	return nil
}

// isRealIPAlias reports whether name is X-Real-IP, in any case, with other punctuation in place of at least one "-".
func isRealIPAlias(name []byte) bool {
	if len(name) != len(realIPHeader) {
		return false
	}
	for i, c := range name {
		if want := realIPHeader[i]; want == '-' && isAlnum(c) || want != '-' && c|0x20 != want|0x20 {
			return false
		}
	}
	return !utils.EqualFold(utils.UnsafeString(name), realIPHeader)
}

// lastHop applies Max-Forwards to a TRACE or an OPTIONS, the two methods an intermediary MUST check and update it
// for (RFC 9110 Section 7.6.2), and counts the value down for the next hop. It reports true for a request that ends
// at this hop, with the error to answer it with, if any: at zero the request MUST NOT be forwarded and this hop
// MUST respond as the final recipient, which the proxy cannot do for a TRACE, as it reflects no request, and does
// for an OPTIONS, see answerOptions. A TRACE that carries content ends here with a 400: a client MUST NOT send content
// in one (RFC 9110 Section 9.3.8), and toward the upstream this hop is the client.
//
// For a request it counted down, it also returns the func that puts the lines of the field back as they were
// received, for the caller to run once the exchange is over, as it puts back the Host and the URI: a handler that
// tries another upstream after an error then forwards the value counted down once, not twice, and the middleware
// after the proxy sees the request as it came.
func lastHop(c fiber.Ctx, req *fasthttp.Request, normalized bool) (last bool, restore func(), err error) { //nolint:revive,nonamedreturns // flag-parameter: normalized is a property of the header store; gocritic unnamedResult requires naming the three results
	options := req.Header.IsOptions()
	if !options && !req.Header.IsTrace() {
		return false, nil, nil
	}
	if !options && hasContent(req) {
		return true, nil, fiber.ErrBadRequest
	}
	value := fieldname.First(&req.Header, fiber.HeaderMaxForwards, normalized)
	n, parseErr := fasthttp.ParseUint(value)
	if parseErr != nil && len(value) > 0 && strings.Trim(utils.UnsafeString(value), "0123456789") == "" {
		// A count past any int goes out as the largest value this hop supports, as the section has it.
		n, parseErr = math.MaxInt, nil
	}
	// A value that is not a count is forwarded as received.
	if parseErr == nil {
		switch {
		case n == 0 && options:
			answerOptions(c)
			return true, nil, nil
		case n == 0:
			return true, nil, fiber.ErrNotImplemented
		}
		restore = restoreLines(&req.Header, normalized, fiber.HeaderMaxForwards)
		if fieldname.DelWithin(&req.Header, fiber.HeaderMaxForwards, normalized, maxConnectionOptions) < 0 {
			return true, nil, fiber.ErrRequestHeaderFieldsTooLarge
		}
		req.Header.Set(fiber.HeaderMaxForwards, strconv.Itoa(n-1))
		return false, restore, nil
	}
	return false, nil, nil
}

// dropDatedRange keeps a Range that goes by a date from the upstream when a middleware in front of the proxy encodes
// what the upstream sends, as compress does: the date is that of both forms of a file then, and a client that holds a
// part of the encoded one would be sent the rest of the other (RFC 9110 Section 13.1.5). It returns the func that puts
// the fields back, for the caller to run once the exchange is over, as lastHop does, or nil.
func dropDatedRange(c fiber.Ctx, req *fasthttp.Request, normalized bool) (restore func()) { //nolint:revive,nonamedreturns // flag-parameter: normalized is a property of the header store; the name tells what the func does
	if !byterange.DateIsWeak(c.RequestCtx()) || !byterange.IsDate(fieldname.First(&req.Header, fiber.HeaderIfRange, normalized)) {
		return nil
	}
	restore = restoreLines(&req.Header, normalized, fiber.HeaderRange, fiber.HeaderIfRange)
	fieldname.Del(&req.Header, fiber.HeaderRange, normalized)
	fieldname.Del(&req.Header, fiber.HeaderIfRange, normalized)
	return restore
}

// markEarly has the upstream know that the client has sent the request before its TLS handshake was complete, so that it can
// refuse one that may be replayed (RFC 8470 Section 5.1). It returns the func that puts the field back, as dropDatedRange does.
func markEarly(c fiber.Ctx, req *fasthttp.Request, normalized bool) (restore func()) { //nolint:revive,nonamedreturns // as for dropDatedRange
	if !requesthold.IsEarly(c.RequestCtx()) {
		return nil
	}
	restore = restoreLines(&req.Header, normalized, fiber.HeaderEarlyData)
	fieldname.Del(&req.Header, fiber.HeaderEarlyData, normalized)
	req.Header.Set(fiber.HeaderEarlyData, "1")
	return restore
}

// restoreLines returns the func that puts the lines of h under names, in any spelling, back as they are now.
func restoreLines(h *fasthttp.RequestHeader, normalized bool, names ...string) func() { //nolint:revive // flag-parameter: normalized is a property of the header store
	var received [][2]string
	for _, name := range names {
		received = append(received, receivedLines(h, name)...)
	}
	return func() {
		for _, name := range names {
			fieldname.Del(h, name, normalized)
		}
		for _, line := range received {
			h.Add(line[0], line[1])
		}
	}
}

// hasContent reports whether req carries content. A chunked body the server streams counts as content, since only
// reading it would tell whether it is empty.
func hasContent(req *fasthttp.Request) bool {
	if req.IsBodyStream() {
		return req.Header.ContentLength() != 0
	}
	return len(req.Body()) > 0
}

// receivedLines returns a copy of the lines of h named name, in any spelling, each as its name and value.
func receivedLines(h *fasthttp.RequestHeader, name string) [][2]string {
	var lines [][2]string
	for k, v := range h.All() {
		if utils.EqualFold(utils.UnsafeString(k), name) {
			lines = append(lines, [2]string{string(k), string(v)})
		}
	}
	return lines
}

// answerOptions answers an OPTIONS request as its final recipient: 200 without content, for which a server MUST
// send Content-Length: 0 (RFC 9110 Section 9.3.7), as fasthttp does for an empty body, and in Allow the app's
// RequestMethods, whatever routes are registered. Those are the methods that reach a proxy mounted with Use or All;
// a route does not tell which other methods lead to its handler.
func answerOptions(c fiber.Ctx) {
	c.Response().ResetBody()
	c.Status(fiber.StatusOK)
	c.Append(fiber.HeaderAllow, c.App().Config().RequestMethods...)
}

// keepForwardingOrder puts the forwarding fields sent on several lines back in the order they were received,
// as the last header step before a request goes out: fasthttp moves the last line into the slot of each one
// it removes. It reports false for more forwarding lines than fieldname.MaxOrderedLines.
func keepForwardingOrder(req *fasthttp.Request) bool {
	return fieldname.KeepReceivedOrder(&req.Header, fieldname.Received(req), isOrderedForwardingHeader)
}

// isOrderedForwardingHeader reports whether name is a forwarding field, or X-Url-Scheme, which Ctx.Scheme reads too.
func isOrderedForwardingHeader(name []byte) bool {
	// Each of them starts with X or F, which settles most lines at the first byte.
	if len(name) == 0 || (name[0]|0x20 != 'x' && name[0]|0x20 != 'f') {
		return false
	}
	s := utils.UnsafeString(name)
	return isForwardingHeader(s) || utils.EqualFold(s, fiber.HeaderXUrlScheme)
}

// realIPScratch is the stack room for an address copied out of the request:
// the longest IPv6 text form is 45 bytes, and a zone may follow it. A longer
// value, such as a whole forwarding chain read without validation, spills to
// the heap and is still correct.
const realIPScratch = 64

// realIP copies the peer address Fiber derived into buf, which the caller
// keeps for as long as the address is needed. A copy rather than the string
// itself: with ProxyHeader set, c.IP() aliases that header's own buffer, which
// fasthttp reuses in place for a line added once that header is deleted.
func realIP(c fiber.Ctx, buf []byte) []byte {
	return append(buf[:0], c.IP()...)
}
