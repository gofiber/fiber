package fiber

import (
	"bytes"
	"errors"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/netip"
	"reflect"
	"strings"
	"time"

	"github.com/gofiber/utils/v2"
	utilsbytes "github.com/gofiber/utils/v2/bytes"
	utilsstrings "github.com/gofiber/utils/v2/strings"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/bodystream"
	"github.com/gofiber/fiber/v3/internal/clientip"
	etagpkg "github.com/gofiber/fiber/v3/internal/etag"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/freshness"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/fiber/v3/internal/hostname"
	"github.com/gofiber/fiber/v3/internal/mediatype"
	"github.com/gofiber/fiber/v3/internal/requestwatch"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
)

// Pre-allocated for the charset parameter comparison to avoid allocations
var charsetBytes = []byte("charset")

// acceptedContentCodings names the content codings Body undoes, which decodeContentCoding decides, as the
// Accept-Encoding of a response that refuses a request for its coding (RFC 9110 Section 12.5.3).
const acceptedContentCodings = StrGzip + ", " + StrDeflate + ", " + StrBr + ", " + StrZstd

// acceptsContentCodings is acceptedContentCodings, unless the app takes no compressed body.
func (app *App) acceptsContentCodings() string {
	if app.config.DecompressedBodyLimit < 0 {
		return StrIdentity
	}
	return acceptedContentCodings
}

// isCompressed reports whether the Content-Encoding of a request names any coding but identity.
func isCompressed(header *fasthttp.RequestHeader) bool {
	for coding := range headerlist.All(utils.UnsafeString(peekJoinedRequestHeader(header, HeaderContentEncoding))) {
		if !utils.EqualFold(coding, StrIdentity) {
			return true
		}
	}
	return false
}

// Ranks of the headers Scheme reads, lowest first.
const (
	schemeRankNone = iota
	schemeRankXURLScheme
	schemeRankXForwardedSsl
	schemeRankXForwardedProtocol
	schemeRankXForwardedProto
)

var schemeHeaders = [...]string{
	schemeRankXURLScheme:         HeaderXUrlScheme,
	schemeRankXForwardedSsl:      HeaderXForwardedSsl,
	schemeRankXForwardedProtocol: HeaderXForwardedProtocol,
	schemeRankXForwardedProto:    HeaderXForwardedProto,
}

// Range represents the parsed HTTP Range header extracted by DefaultReq.Range.
type Range struct {
	Type   string
	Ranges []RangeSet
}

// RangeSet represents a single content range from a request.
type RangeSet struct {
	Start int64
	End   int64
}

// DefaultReq is the default implementation of Req used by DefaultCtx.
//
//go:generate ifacemaker --file req.go --struct DefaultReq --iface Req --pkg fiber --output req_interface_gen.go --not-exported true --iface-comment "Req is an interface for request-related Ctx methods."
type DefaultReq struct {
	c *DefaultCtx
}

// Accepts checks if the specified extensions or content types are acceptable.
func (r *DefaultReq) Accepts(offers ...string) string {
	header := peekJoinedRequestHeader(&r.c.fasthttp.Request.Header, HeaderAccept)
	return getOffer(header, acceptsOfferType, offers...)
}

// AcceptsCharsets checks if the specified charset is acceptable.
func (r *DefaultReq) AcceptsCharsets(offers ...string) string {
	header := peekJoinedRequestHeader(&r.c.fasthttp.Request.Header, HeaderAcceptCharset)
	return getOffer(header, acceptsOffer, offers...)
}

// AcceptsEncodings checks if the specified encoding is acceptable.
//
// Per RFC 9110 §12.5.3, a missing Accept-Encoding accepts any coding (the first
// offer wins), an empty one only "identity", and "identity" is acceptable unless
// the field excludes it with q=0.
func (r *DefaultReq) AcceptsEncodings(offers ...string) string {
	header, present := lookupJoinedRequestHeader(&r.c.fasthttp.Request.Header, HeaderAcceptEncoding)
	if len(header) == 0 && len(offers) > 0 {
		// Nothing to weigh, but an absent field and a present, empty one differ.
		if !present {
			return offers[0]
		}
		return identityOffer(offers)
	}
	return getEncodingOffer(header, offers)
}

// AcceptsLanguages checks if the specified language is acceptable using
// RFC 4647 Basic Filtering.
func (r *DefaultReq) AcceptsLanguages(offers ...string) string {
	header := peekJoinedRequestHeader(&r.c.fasthttp.Request.Header, HeaderAcceptLanguage)
	return getOffer(header, acceptsLanguageOfferBasic, offers...)
}

// AcceptsLanguagesExtended checks if the specified language is acceptable using
// RFC 4647 Extended Filtering.
func (r *DefaultReq) AcceptsLanguagesExtended(offers ...string) string {
	header := peekJoinedRequestHeader(&r.c.fasthttp.Request.Header, HeaderAcceptLanguage)
	return getOffer(header, acceptsLanguageOfferExtended, offers...)
}

// App returns the *App reference to the instance of the Fiber application
func (r *DefaultReq) App() *App {
	return r.c.app
}

// BaseURL returns (protocol + host), such as "https://example.com". It carries no path.
func (r *DefaultReq) BaseURL() string {
	return r.c.BaseURL()
}

// BodyRaw contains the raw body submitted in a POST request.
// Returned value is only valid within the handler. Do not store any references.
// Make copies or use the Immutable setting instead.
func (r *DefaultReq) BodyRaw() []byte {
	return r.getBody()
}

// decodeContentCoding undoes one content coding of src's body within DecompressedBodyLimit.
func (r *DefaultReq) decodeContentCoding(src *fasthttp.Request, encoding string) ([]byte, error) {
	maxBodySize := r.c.app.config.DecompressedBodyLimit
	if maxBodySize < 0 {
		return nil, ErrUnsupportedMediaType
	}
	switch encoding {
	case StrGzip, "x-gzip":
		return src.BodyGunzipWithLimit(maxBodySize)
	case StrBr, StrBrotli:
		return src.BodyUnbrotliWithLimit(maxBodySize)
	case StrDeflate:
		return src.BodyInflateWithLimit(maxBodySize)
	case StrZstd:
		return src.BodyUnzstdWithLimit(maxBodySize)
	case StrCompress, "x-compress":
		return nil, ErrNotImplemented
	default:
		return nil, ErrUnsupportedMediaType
	}
}

// Body contains the raw body submitted in a POST request.
// This method will decompress the body if the 'Content-Encoding' header is provided.
// It returns the original (or decompressed) body data which is valid only within the handler.
// Don't store direct references to the returned data.
// If you need to keep the body's data later, make a copy or use the Immutable option.
func (r *DefaultReq) Body() []byte {
	// Fast path: no Content-Encoding header at all. PeekAll matches the stored
	// key byte-exactly, which is decisive only while fasthttp normalized the
	// names on the way in — under DisableHeaderNormalizing a lower-case
	// spelling would read as absent here and skip decompression entirely.
	// An empty value is still a present field line and must be joined with
	// duplicates below before RFC 9110 empty-list elements are ignored. Counted,
	// since fasthttp stores an empty first line as nil in a slot that never held one.
	if !r.c.app.config.DisableHeaderNormalizing && len(r.c.fasthttp.Request.Header.PeekAll(HeaderContentEncoding)) == 0 {
		return r.getBody()
	}

	body, err := r.decodeBody()
	if err != nil {
		switch {
		case r.c.Written():
			// a response already written stays as the handler left it
		case errors.Is(err, ErrUnsupportedMediaType):
			// The codings that would have been accepted tell the client that the coding was refused, not the media type.
			r.c.setCanonical(HeaderAcceptEncoding, r.c.app.acceptsContentCodings())
			_ = r.c.DefaultRes.SendStatus(StatusUnsupportedMediaType) //nolint:errcheck,staticcheck // It is fine to ignore the error and the static check
		case errors.Is(err, ErrNotImplemented):
			r.c.setCanonical(HeaderAcceptEncoding, r.c.app.acceptsContentCodings())
			_ = r.c.DefaultRes.SendStatus(StatusNotImplemented) //nolint:errcheck,staticcheck // It is fine to ignore the error and the static check
		case errors.Is(err, fasthttp.ErrBodyTooLarge):
			_ = r.c.DefaultRes.SendStatus(StatusRequestEntityTooLarge) //nolint:errcheck,staticcheck // It is fine to ignore the error and the static check
		default:
			// do nothing
		}
		return []byte(err.Error())
	}

	return body
}

// decodeBody returns the body with the coding its Content-Encoding names undone, as Body returns it, or the error
// that kept it from being read or decoded. It answers nothing.
func (r *DefaultReq) decodeBody() ([]byte, error) {
	request := &r.c.fasthttp.Request
	// A copy keeps the Content-Encoding of its request but not the body, so there is nothing to decode.
	if isCopied(r.c.fasthttp) && !request.IsBodyStream() && len(request.Body()) == 0 {
		return nil, nil
	}

	// Multiple field lines form one list (RFC 9110 §5.2), so join before splitting.
	// The result aliases the header storage, so fold into a new string; ToLower
	// returns its input unchanged without an uppercase byte, so this stays free.
	encodedBytes := peekJoinedRequestHeader(&request.Header, HeaderContentEncoding)
	headerEncoding := utilsstrings.ToLower(utils.UnsafeString(encodedBytes))

	// The splitter drops empty list elements (RFC 9110 Section 5.6.1.2), and
	// headerEncoding was already lowercased wholesale above.
	coding := ""
	for member := range headerlist.All(headerEncoding) {
		if member == StrIdentity {
			continue
		}
		// A decoder's work grows with what it reads, and only the first one reads no more than was received.
		if coding != "" {
			return nil, ErrUnsupportedMediaType
		}
		coding = member
	}
	if coding == "" {
		return r.rawBody()
	}

	// The decoders bound what they write, not the stream they read.
	if err := bodystream.Buffer(request, r.c.app.config.BodyLimit); err != nil {
		return nil, err
	}
	keepBody(r.c)
	body, err := r.decodeContentCoding(request, coding)
	if err != nil {
		return nil, err
	}
	return r.c.app.GetBytes(body), nil
}

// bodyOrError returns the request body as Body does, and the error itself where Body returns the text of one. It
// answers nothing: Body sets a status for such an error, and the body binders return it to the handler.
func (r *DefaultReq) bodyOrError() ([]byte, error) {
	// As in Body.
	if !r.c.app.config.DisableHeaderNormalizing && len(r.c.fasthttp.Request.Header.PeekAll(HeaderContentEncoding)) == 0 {
		return r.rawBody()
	}
	return r.decodeBody()
}

// BodyStream returns the request body as a stream, non-nil only when
// Config.StreamRequestBody is enabled and the body is not already buffered.
// Reading it consumes the body, so a later Body call will not see it.
func (r *DefaultReq) BodyStream() io.Reader {
	return r.c.fasthttp.Request.BodyStream()
}

// ContentLength returns the value of the Content-Length request header. A
// negative result is not a length: -1 is chunked and -2 is identity, which is
// what a bodyless GET reports. Use HasBody to test for a body at all.
func (r *DefaultReq) ContentLength() int {
	return r.c.fasthttp.Request.Header.ContentLength()
}

// RequestCtx returns *fasthttp.RequestCtx that carries a deadline
// a cancellation signal, and other values across API boundaries.
func (r *DefaultReq) RequestCtx() *fasthttp.RequestCtx {
	return r.c.fasthttp
}

// FullURL returns the full request URL (protocol + host + original URL). Of an absolute-form
// request target ("GET http://example.com/search") only the path and query follow the host.
func (r *DefaultReq) FullURL() string {
	return r.Scheme() + "://" + r.Host() + afterAuthority(r.OriginalURL())
}

// afterAuthority returns what follows the authority in target as it arrived: all of an origin-form target, the path
// and query of an absolute-form one, nothing of an asterisk- or authority-form one (RFC 9112 Section 3.3).
func afterAuthority(target string) string {
	if target == "" || target[0] == '/' {
		return target
	}
	scheme, rest, found := strings.Cut(target, "://")
	if !found || strings.ContainsAny(scheme, "/?#") {
		return ""
	}
	if i := utils.IndexAny3(rest, '/', '?', '#'); i >= 0 {
		return rest[i:]
	}
	return ""
}

// UserAgent returns the User-Agent request header.
func (r *DefaultReq) UserAgent() string {
	h := &r.c.fasthttp.Request.Header
	// fasthttp's accessors fall through to the trailer section.
	if fieldname.HasTrailers(h) {
		return r.c.app.toString(r.headerField(HeaderUserAgent))
	}
	return r.c.app.toString(h.UserAgent())
}

// Referer returns the Referer request header.
func (r *DefaultReq) Referer() string {
	h := &r.c.fasthttp.Request.Header
	// fasthttp's accessor falls through to the trailer section and matches the stored name byte-exactly.
	if fieldname.HasTrailers(h) || r.c.app.config.DisableHeaderNormalizing {
		return r.c.app.toString(r.headerField(HeaderReferer))
	}
	return r.c.app.toString(h.Referer())
}

// Origin returns the Origin request header.
// Returned value is only valid within the handler. Do not store any references.
// Make copies or use the Immutable setting to use the value outside the Handler.
func (r *DefaultReq) Origin() string {
	return r.c.app.toString(r.headerField(HeaderOrigin))
}

// headerField returns a request header's first non-empty field value, matching
// the field name case-insensitively (RFC 9110 Section 5.1). fieldname.First
// also steps over a present-but-empty first line, so a value on a later line
// is found and this agrees with GetAll on whether the field is there.
func (r *DefaultReq) headerField(name string) []byte {
	return fieldname.First(&r.c.fasthttp.Request.Header, name, !r.c.app.config.DisableHeaderNormalizing)
}

// AcceptLanguage returns the Accept-Language request header.
// Repeated field lines are combined into one comma-joined list (RFC 9110
// Section 5.2) and the field name matches case-insensitively (Section 5.1),
// matching what AcceptsLanguages negotiates on.
func (r *DefaultReq) AcceptLanguage() string {
	return r.c.app.toString(peekJoinedRequestHeader(&r.c.fasthttp.Request.Header, HeaderAcceptLanguage))
}

// AcceptEncoding returns the Accept-Encoding request header.
// Repeated field lines are combined into one comma-joined list (RFC 9110
// Section 5.2) and the field name matches case-insensitively (Section 5.1),
// matching what AcceptsEncodings negotiates on.
func (r *DefaultReq) AcceptEncoding() string {
	return r.c.app.toString(peekJoinedRequestHeader(&r.c.fasthttp.Request.Header, HeaderAcceptEncoding))
}

// HasHeader reports whether the request includes a header with the given key.
// The field name matches case-insensitively (RFC 9110 Section 5.1), so this
// agrees with GetAll on whether the field is there.
func (r *DefaultReq) HasHeader(key string) bool {
	return len(r.headerField(key)) > 0
}

// HasHeaderValue reports whether the request header key lists value as one of
// its comma-separated members, on any of its field lines. Repeated field lines
// are one list (RFC 9110 Section 5.3) and the member matches under ASCII case
// folding, so it fits directive-style headers such as Cache-Control or
// Connection. A comma inside a quoted argument does not end a member, so
// `ext="a,no-transform,b"` is one member and does not list no-transform
// (RFC 9111 permits quoted directive arguments, escaped quotes included). An
// empty value is never present. Only valid within the handler.
func (r *DefaultReq) HasHeaderValue(key, value string) bool {
	// One lookup settles the common case of a header that is not there at all.
	if value == "" || len(r.headerField(key)) == 0 {
		return false
	}
	app := r.c.app
	for _, line := range fieldname.Lines(&r.c.fasthttp.Request.Header, key, !app.config.DisableHeaderNormalizing) {
		for member := range headerlist.AllQuotedPairs(app.toString(line)) {
			if utils.EqualFold(member, value) {
				return true
			}
		}
	}
	return false
}

// ContentType returns the Content-Type request header, parameters included;
// MediaType strips them and Charset returns just the charset. On Ctx the request
// wins over Res. Only valid within the handler unless Immutable is set.
func (r *DefaultReq) ContentType() string {
	return r.c.app.toString(r.c.fasthttp.Request.Header.ContentType())
}

// MediaType returns the MIME type from the Content-Type header without parameters.
func (r *DefaultReq) MediaType() string {
	return r.c.app.toString(mediatype.StripParams(r.c.fasthttp.Request.Header.ContentType()))
}

// Charset returns the charset parameter from the Content-Type header.
func (r *DefaultReq) Charset() string {
	for name, v := range mediatype.Params(r.c.fasthttp.Request.Header.ContentType()) {
		if !utils.EqualFold(name, charsetBytes) {
			continue
		}
		if len(v) > 0 && v[0] == '"' {
			// A quoted value must be a complete quoted-string, and its
			// quoted-pairs must be replaced with the escaped octet
			// (RFC 9110 Section 5.6.4).
			if len(v) < 2 || v[len(v)-1] != '"' {
				return ""
			}
			unescaped, ok := mediatype.Unescape(v[1 : len(v)-1])
			if !ok {
				return ""
			}
			v = unescaped
		}
		// A charset is a token, quoted or not (RFC 9110 Section 8.3.2). The first
		// charset parameter decides, so a malformed one is not skipped.
		if !mediatype.IsToken(v) {
			return ""
		}
		return r.c.app.toString(v)
	}
	return ""
}

// IsJSON reports whether the Content-Type header is JSON.
func (r *DefaultReq) IsJSON() bool {
	return utils.EqualFold(r.MediaType(), MIMEApplicationJSON)
}

// IsForm reports whether the Content-Type header is form-encoded.
func (r *DefaultReq) IsForm() bool {
	return utils.EqualFold(r.MediaType(), MIMEApplicationForm)
}

// IsMultipart reports whether the Content-Type header is multipart form data.
func (r *DefaultReq) IsMultipart() bool {
	return utils.EqualFold(r.MediaType(), MIMEMultipartForm)
}

// AcceptsJSON reports whether the Accept header allows JSON.
// The charset-carrying offer is included because the server answers JSON
// with charset=utf-8; a range such as "application/json; charset=utf-8"
// only matches an offer that carries that parameter.
func (r *DefaultReq) AcceptsJSON() bool {
	return r.Accepts(MIMEApplicationJSON, MIMEApplicationJSONCharsetUTF8) != ""
}

// AcceptsHTML reports whether the Accept header allows HTML.
// The charset-carrying offer is included for the same reason as AcceptsJSON.
func (r *DefaultReq) AcceptsHTML() bool {
	return r.Accepts(MIMETextHTML, MIMETextHTMLCharsetUTF8) != ""
}

// AcceptsXML reports whether the Accept header allows XML.
// The charset-carrying offers are included for the same reason as AcceptsJSON.
func (r *DefaultReq) AcceptsXML() bool {
	return r.Accepts(MIMEApplicationXML, MIMETextXML, MIMEApplicationXMLCharsetUTF8, MIMETextXMLCharsetUTF8) != ""
}

// AcceptsEventStream reports whether the Accept header allows text/event-stream.
func (r *DefaultReq) AcceptsEventStream() bool {
	return r.Accepts(MIMETextEventStream) != ""
}

// Cookies are used for getting a cookie value by key.
// Defaults to the empty string "" if the cookie doesn't exist.
// If a default value is given, it will return that value if the cookie doesn't exist.
// The returned value is only valid within the handler. Do not store any references.
// Make copies or use the Immutable setting to use the value outside the Handler.
func (r *DefaultReq) Cookies(key string, defaultValue ...string) string {
	if watching.Load() {
		watchRead(r.c, BindSourceCookie, key, reflect.TypeFor[string]())
	}
	return defaultString(r.c.app.toString(r.c.fasthttp.Request.Header.Cookie(key)), defaultValue)
}

// CookieNames returns the request cookie names in header order, or nil when
// there are none. A repeated name appears once per occurrence, which is how the
// shadowing AllCookies collapses is detected. The strings are copies.
func (r *DefaultReq) CookieNames() []string {
	var names []string
	for key := range r.c.fasthttp.Request.Header.Cookies() {
		names = append(names, string(key))
	}
	return names
}

// AllCookies returns the request cookies as a name/value map, or nil when there
// are none. A repeated name resolves to its first occurrence, as Cookies does,
// so a shadowed cookie cannot be validated in one and consumed in the other.
func (r *DefaultReq) AllCookies() map[string]string {
	var cookies map[string]string
	for key, value := range r.c.fasthttp.Request.Header.Cookies() {
		name := string(key)
		if _, seen := cookies[name]; seen {
			continue
		}
		if cookies == nil {
			cookies = make(map[string]string)
		}
		cookies[name] = string(value)
	}
	return cookies
}

// Request return the *fasthttp.Request object
// This allows you to use all fasthttp request methods
// https://godoc.org/github.com/valyala/fasthttp#Request
func (r *DefaultReq) Request() *fasthttp.Request {
	return &r.c.fasthttp.Request
}

// FormFile returns the first file by key from a MultipartForm.
// The multipart form is parsed using the application's BodyLimit to prevent
// unbounded memory usage.
func (r *DefaultReq) FormFile(key string) (*multipart.FileHeader, error) {
	if watching.Load() {
		watchRead(r.c, requestwatch.SourceFile, key, reflect.TypeFor[*multipart.FileHeader]())
	}
	if _, err := r.MultipartForm(); err != nil {
		return nil, err
	}
	return r.c.fasthttp.FormFile(key)
}

// FormValue returns the first value by key from a MultipartForm.
// Search is performed in QueryArgs, PostArgs, MultipartForm and FormFile in this particular order.
// Defaults to the empty string "" if the form value doesn't exist.
// If a default value is given, it will return that value if the form value does not exist.
// Returned value is only valid within the handler. Do not store any references.
// Make copies or use the Immutable setting instead.
// When the request is a multipart form, it is parsed using the application's
// BodyLimit so the configured limit is consistently enforced.
//
// On a form request this lowercases the case-insensitive parts of the request's
// own Content-Type, so a value obtained earlier from Get(HeaderContentType) —
// which aliases those bytes unless Immutable is set — can change during the
// call. Copy it first if you need it to outlive one.
func (r *DefaultReq) FormValue(key string, defaultValue ...string) string {
	if watching.Load() {
		watchRead(r.c, requestwatch.SourceForm, key, reflect.TypeFor[string]())
	}
	// fasthttp locates the urlencoded body and multipart boundary
	// case-sensitively, so a legal "Multipart/Form-Data" yielded nothing here.
	// Guarded, because the fold rewrites the request's own bytes.
	if mediatype.IsForm(r.c.fasthttp.Request.Header.ContentType()) {
		mediatype.NormalizeRequestContentType(&r.c.fasthttp.Request.Header)
	}

	if r.c.IsMultipart() {
		// For multipart requests, parse the form using the application's BodyLimit.
		// fasthttp's FormValue would otherwise re-parse with its default 8 MiB limit,
		// effectively bypassing the configured BodyLimit.
		//
		// Preserve the original search order: QueryArgs → PostArgs → MultipartForm.
		if v := r.c.fasthttp.QueryArgs().Peek(key); len(v) > 0 {
			return r.c.app.toString(v)
		}
		if v := r.c.fasthttp.PostArgs().Peek(key); len(v) > 0 {
			return r.c.app.toString(v)
		}
		mf, err := r.MultipartForm()
		if err != nil {
			return defaultString("", defaultValue)
		}
		if vals := mf.Value[key]; len(vals) > 0 {
			return vals[0]
		}
		return defaultString("", defaultValue)
	}
	// PostArgs parses the body as sent, so a form under a coding Body undoes is not read.
	if !mediatype.FormCodingAgrees(&r.c.fasthttp.Request.Header) {
		return defaultString(r.c.app.toString(r.c.fasthttp.QueryArgs().Peek(key)), defaultValue)
	}
	// PostArgs drains a streamed urlencoded body whatever its size.
	if r.c.fasthttp.Request.IsBodyStream() && mediatype.ParsesPostArgs(r.c.fasthttp.Request.Header.ContentType()) {
		if v := r.c.fasthttp.QueryArgs().Peek(key); len(v) > 0 {
			return r.c.app.toString(v)
		}
		if err := r.bufferBodyStream(); err != nil {
			return defaultString("", defaultValue)
		}
	}
	return defaultString(r.c.app.toString(r.c.fasthttp.FormValue(key)), defaultValue)
}

// Fresh returns true when the response is still “fresh” in the client's cache,
// otherwise false is returned to indicate that the client cache is now stale
// and the full response should be sent.
// Freshness only applies to GET and HEAD requests; for any other method false is
// returned, as RFC 9110 defines 304 Not Modified only for those methods and
// requires If-Modified-Since to be ignored otherwise.
// The response status must be 2xx or 304; redirects and errors are never fresh.
// When a client sends the Cache-Control: no-cache request header to indicate an end-to-end
// reload request, this module will return false to make handling these requests transparent.
// https://github.com/jshttp/fresh/blob/master/index.js#L33
func (r *DefaultReq) Fresh() bool {
	// Freshness only applies to GET and HEAD requests: a 304 Not Modified
	// response is defined for those methods only, and RFC 9110 Section 13.1.3
	// requires If-Modified-Since to be ignored for any other method.
	// A negative methodInt means the method is not registered at all, so it
	// cannot be GET or HEAD (and must not be used to index RequestMethods).
	if r.c.methodInt < 0 {
		return false
	}
	if method := r.c.app.method(r.c.methodInt); method != MethodGet && method != MethodHead {
		return false
	}

	// Redirects and errors take precedence over request preconditions (RFC
	// 9110 Section 13.2.1). Like Express, an existing 304 can remain fresh.
	status := r.c.fasthttp.Response.StatusCode()
	if (status < StatusOK || status >= StatusMultipleChoices) && status != StatusNotModified {
		return false
	}

	header := &r.c.fasthttp.Request.Header

	// fields
	// List-based fields may be split across multiple field lines, which are
	// semantically one comma-joined list (RFC 9110 Section 5.2). Field names
	// match case-insensitively, so the lower-case spellings HTTP/2 and 3 send
	// are not read as an unconditional request.
	modifiedSince := r.headerField(HeaderIfModifiedSince)
	noneMatch := peekJoinedRequestHeader(header, HeaderIfNoneMatch)

	// unconditional request
	if len(modifiedSince) == 0 && len(noneMatch) == 0 {
		return false
	}

	// Always return stale when Cache-Control: no-cache
	// to support end-to-end reload requests
	// https://www.rfc-editor.org/rfc/rfc9111#section-5.2.1.4
	cacheControl := peekJoinedRequestHeader(header, HeaderCacheControl)
	if len(cacheControl) > 0 && isNoCache(utils.UnsafeString(cacheControl)) {
		return false
	}

	// if-none-match takes precedence over if-modified-since (RFC 9110)
	if len(noneMatch) > 0 {
		if len(noneMatch) == 1 && noneMatch[0] == '*' {
			return true
		}
		app := r.c.app
		response := &r.c.fasthttp.Response
		// Read whatever case the name was set in under DisableHeaderNormalizing, as Last-Modified below.
		etag := app.toString(fieldname.First(&response.Header, HeaderETag, !app.config.DisableHeaderNormalizing))
		if etag == "" {
			return false
		}
		if app.isEtagStale(etag, noneMatch) {
			return false
		}
		return true
	}

	// if-modified-since (only reached when if-none-match is absent)
	if len(modifiedSince) > 0 {
		response := &r.c.fasthttp.Response
		// Read whatever case the name was set in under DisableHeaderNormalizing, as the cache replays a stored one.
		lastModified := fieldname.First(&response.Header, HeaderLastModified, !r.c.app.config.DisableHeaderNormalizing)
		if len(lastModified) == 0 {
			return false
		}
		lastModifiedTime, err := parseHTTPDate(lastModified)
		if err != nil {
			return false
		}
		// Common conditional request: the client echoes back the exact
		// Last-Modified it was given. Identical, already-validated dates are
		// equal, so skip the second parse and comparison.
		if !bytes.Equal(lastModified, modifiedSince) {
			modifiedSinceTime, err := parseHTTPDate(modifiedSince)
			if err != nil {
				return false
			}
			if lastModifiedTime.Compare(modifiedSinceTime) == 1 {
				return false
			}
		}
	}
	return true
}

// parseHTTPDate parses an HTTP-date field value. RFC 9110 Section 5.6.7
// requires recipients to accept the obsolete RFC 850 and ANSI C asctime()
// formats in addition to the preferred IMF-fixdate; utils.ParseHTTPDate
// covers all three with net/http.ParseTime semantics, taking an
// allocation-free fast path for canonical IMF-fixdate input. Unlike
// net/http.ParseTime it also tolerates surrounding ASCII whitespace —
// deliberate here, matching RFC 9110 §5.5's exclusion of leading and
// trailing OWS from field values.
func parseHTTPDate(date []byte) (time.Time, error) {
	t, err := utils.ParseHTTPDate(date)
	if err != nil {
		// Callers only nil-check the error; skip wrapping to avoid an
		// allocation for every malformed client-supplied date.
		return time.Time{}, err //nolint:wrapcheck // see above
	}
	return t, nil
}

// IfNoneMatch returns the entity tags in the If-None-Match request header,
// verbatim and unvalidated; a comma inside a quoted opaque-tag does not split
// one. Fresh already compares them. Only valid within the handler.
func (r *DefaultReq) IfNoneMatch() []string {
	header := peekJoinedRequestHeader(&r.c.fasthttp.Request.Header, HeaderIfNoneMatch)
	if len(header) == 0 {
		return nil
	}
	return etagpkg.Split(r.c.app.toString(header))
}

// IfModifiedSince returns the time carried by the If-Modified-Since request
// header, ErrHeaderNotFound when it is absent or empty, and a parse error when
// it is none of the HTTP-date formats RFC 9110 Section 5.6.7 requires.
func (r *DefaultReq) IfModifiedSince() (time.Time, error) {
	value := r.headerField(HeaderIfModifiedSince)
	if len(value) == 0 {
		return time.Time{}, ErrHeaderNotFound
	}
	return parseHTTPDate(value)
}

// Get returns the HTTP request header specified by field.
// Field names are case-insensitive
// Returned value is only valid within the handler. Do not store any references.
// Make copies or use the Immutable setting instead.
func (r *DefaultReq) Get(key string, defaultValue ...string) string {
	if watching.Load() {
		watchRead(r.c, BindSourceHeader, key, reflect.TypeFor[string]())
	}
	return defaultString(r.c.app.toString(r.headerField(key)), defaultValue)
}

// GetReqHeader returns the HTTP request header specified by filed.
// This function is generic and can handle different headers type values.
// If the generic type cannot be matched to a supported type, the function
// returns the default value (if provided) or the zero value of type V.
func GetReqHeader[V GenericType](c Ctx, key string, defaultValue ...V) V {
	if watching.Load() {
		watchRead(c, BindSourceHeader, key, reflect.TypeFor[V]())
	}
	v, err := genericParseType[V](c.App().toString(c.Req().headerField(key)))
	if err != nil && len(defaultValue) > 0 {
		return defaultValue[0]
	}
	return v
}

// GetAll returns every field line stored under key, where Get returns only the
// first, or nil when the header is absent. Empty lines are skipped, so its
// presence answers as HasHeader does. Only valid within the handler.
func (r *DefaultReq) GetAll(key string) []string {
	app := r.c.app
	lines := fieldname.Lines(&r.c.fasthttp.Request.Header, key, !app.config.DisableHeaderNormalizing)

	var values []string
	for _, line := range lines {
		if len(line) == 0 {
			continue
		}
		values = append(values, app.toString(line))
	}
	return values
}

// Authorization splits the Authorization header into auth-scheme and credentials
// (RFC 9110 Section 11.6.2), neither decoded nor validated. They view the request
// buffer: a credential kept past the handler becomes another request's.
func (r *DefaultReq) Authorization() (scheme, credentials string) { //nolint:nonamedreturns // gocritic unnamedResult requires naming the two halves for clarity
	rawScheme, rawCredentials := r.authorizationParts()
	app := r.c.app
	return app.toString(rawScheme), app.toString(rawCredentials)
}

// authorizationParts splits the Authorization header at the first space or tab
// (RFC 9110 Section 11.4), on raw bytes so each caller materializes only the
// strings it needs. A lone token is a scheme without credentials.
func (r *DefaultReq) authorizationParts() (scheme, credentials []byte) { //nolint:nonamedreturns // the two halves need naming for clarity
	raw := utils.TrimSpace(r.headerField(HeaderAuthorization))
	if len(raw) == 0 {
		return nil, nil
	}
	i := utils.IndexAny2(raw, ' ', '\t')
	if i < 0 {
		return raw, nil
	}
	return raw[:i], utils.TrimSpace(raw[i+1:])
}

// Bearer returns the credentials of a Bearer Authorization header (RFC 6750
// Section 2.1), unverified, or "" for another scheme. It views the request
// buffer: a token kept past the handler becomes another request's.
func (r *DefaultReq) Bearer() string {
	// The scheme is compared on the raw bytes rather than through Authorization,
	// so a header naming another scheme costs no string at all and a Bearer one
	// materializes only the token.
	scheme, credentials := r.authorizationParts()
	if len(credentials) == 0 || !utils.EqualFold(utils.UnsafeString(scheme), "Bearer") {
		return ""
	}
	return r.c.app.toString(credentials)
}

func (app *App) headerSlots(n int) []string {
	if app.config.Immutable { // retaining one field must not keep the other values alive
		return nil
	}
	return make([]string, n)
}

func (app *App) headerString(b []byte) string {
	if app.config.Immutable {
		return toStringImmutable(b)
	}
	return utils.UnsafeString(b)
}

// Each shared slot has capacity one, so a second value moves the first into its own slice.
func appendSharedHeader(headers map[string][]string, slots []string, key, val string) {
	if i := len(headers); i < len(slots) {
		if _, ok := headers[key]; !ok {
			slots[i] = val
			headers[key] = slots[i : i+1 : i+1]
			return
		}
	}
	headers[key] = append(headers[key], val)
}

// GetHeaders (a.k.a GetReqHeaders) returns the HTTP request headers.
// Returned value is only valid within the handler. Do not store any references.
// Make copies or use the Immutable setting instead.
func (r *DefaultReq) GetHeaders() map[string][]string {
	app := r.c.app
	reqHeader := &r.c.fasthttp.Request.Header
	n := reqHeader.Len()
	// Pre-allocate map with known header count to avoid reallocations
	headers, slots := make(map[string][]string, n), app.headerSlots(n)
	// Lines under a trailer name are left out, as c.Get leaves them; one set, not InTrailer per line, keeps it linear.
	var (
		trailers map[string]struct{}
		lower    []byte
	)
	if keys := reqHeader.PeekTrailerKeys(); len(keys) > 0 {
		trailers = make(map[string]struct{}, len(keys))
		for _, key := range keys {
			lower = utilsbytes.UnsafeToLower(append(lower[:0], key...))
			trailers[string(lower)] = struct{}{}
		}
	}
	for k, v := range reqHeader.All() {
		if trailers != nil {
			lower = utilsbytes.UnsafeToLower(append(lower[:0], k...))
			if _, ok := trailers[string(lower)]; ok {
				continue
			}
		}
		appendSharedHeader(headers, slots, app.headerString(k), app.headerString(fieldname.Retain(k, v)))
	}
	return headers
}

// Host contains the host derived from the X-Forwarded-Host or Host HTTP header.
// Returned value is only valid within the handler. Do not store any references.
// In a network context, `Host` refers to the combination of a hostname and potentially a port number used for connecting,
// while `Hostname` refers specifically to the name assigned to a device on a network, excluding any port information.
// Example: URL: https://example.com:8080 -> Host: example.com:8080
// Make copies or use the Immutable setting instead.
// Please use Config.TrustProxy to prevent header spoofing if your app is behind a proxy.
// Behind a trusted proxy it is the first non-empty X-Forwarded-Host element when there is one, trimmed but neither validated nor case-folded.
// For a CONNECT request it is otherwise the authority of the request target (RFC 9112 Section 3.3), unless that is a path.
func (r *DefaultReq) Host() string {
	if r.IsProxyTrusted() {
		// Received order, as for X-Forwarded-For: fasthttp reorders repeated lines when it deletes a header.
		if host := headerlist.First(proxyHeaderValue(r, HeaderXForwardedHost)); host != "" {
			return host
		}
	}
	return r.c.app.toString(r.c.fasthttp.Request.URI().Host())
}

// Hostname contains the hostname derived from the X-Forwarded-Host or Host HTTP header using the c.Host() method.
// Returned value is only valid within the handler. Do not store any references.
// Example: URL: https://example.com:8080 -> Hostname: example.com
// Make copies or use the Immutable setting instead.
// Please use Config.TrustProxy to prevent header spoofing if your app is behind a proxy.
func (r *DefaultReq) Hostname() string {
	addr, _ := hostname.SplitPort(utils.TrimSpace(r.Host()))

	return addr
}

// Port returns the remote port of the request.
func (r *DefaultReq) Port() string {
	addr := r.c.fasthttp.RemoteAddr()
	if addr == nil {
		return "0"
	}
	switch typedAddr := addr.(type) {
	case *net.TCPAddr:
		return utils.FormatInt(int64(typedAddr.Port))
	case *net.UnixAddr:
		return ""
	}

	// utils.SplitHostPort applies net.SplitHostPort's rules but reports a
	// miss as ok == false, so an address without a port costs no *net.AddrError.
	_, port, ok := utils.SplitHostPort(addr.String())
	if !ok {
		return ""
	}

	return port
}

// IP returns the client's IP address. When the request comes from a trusted proxy (see
// [TrustProxyConfig]) and Config.ProxyHeader is set, the value is taken from that header.
// With Config.EnableIPValidation enabled, the X-Forwarded-For chain is walked right-to-left,
// every trusted proxy IP (Proxies, Loopback, Private or LinkLocal) is skipped and the first
// non-trusted IP is returned; with only UnixSocket trusted there is nothing to skip, so it is
// the rightmost entry, the one the proxy on the socket appended. With
// validation disabled (the default), the raw header value is returned as-is, which for
// X-Forwarded-For may be the whole comma-separated chain. Enable validation whenever the
// result is used as a single client identifier and the header can carry a chain, for example
// by the limiter middleware or an allowlist; a proxy that overwrites the header with one
// address, or a single-IP header, does not need it. Please use Config.TrustProxy to prevent
// header spoofing if your app is behind a proxy.
func (r *DefaultReq) IP() string {
	app := r.c.app
	if !r.c.isIPAsked.Load() {
		r.c.isIPAsked.Store(true)
	}
	if r.IsProxyTrusted() && app.config.ProxyHeader != "" {
		if !app.config.EnableIPValidation {
			// Without validation c.IP() is the header as sent, which is what clientip.Raw answers. Reading it here
			// skips the peer, which only the walk needs; it is the default path for a request from a trusted proxy.
			return proxyHeaderValue(r, app.config.ProxyHeader)
		}
		return r.headerAddress(app.config.ProxyHeader).IP
	}

	// Written out rather than through clientAddress, which cannot inline: this is the path of every request that
	// trusts no proxy.
	return clientip.PeerString(clientip.PeerIP(r.c.fasthttp.RemoteAddr()))
}

// extractIPsFromHeader will return a slice of IPs it found given a header name in the order they appear.
// Empty elements are ignored after trimming optional whitespace.
// When IP validation is enabled, any invalid IPs will be omitted.
func (r *DefaultReq) extractIPsFromHeader(header string) []string {
	headerValue := proxyHeaderValue(r, header)

	// We can't know how many IPs we will return, but we will try to guess with this constant division.
	// Counting ',' makes function slower for about 50ns in general case.
	const maxEstimatedCount = 8
	estimatedCount := min(len(headerValue)/maxEstimatedCount,
		// Avoid big allocation on big header
		maxEstimatedCount)

	ipsFound := make([]string, 0, estimatedCount)
	validate := r.c.app.config.EnableIPValidation

	for start := 0; start < len(headerValue); {
		var s string
		s, start = headerlist.Next(headerValue, start)
		s = headerlist.TrimOWS(s)
		// RFC 9110 Section 5.6.1.2: recipients ignore empty list elements.
		if s == "" {
			continue
		}
		if validate && !utils.IsIPv4(s) && !utils.IsIPv6(s) {
			continue
		}

		ipsFound = append(ipsFound, s)
	}

	return ipsFound
}

// clientAddress is IP together with where the address came from and how the peer is connected. The clientip reader
// answers with it, so a middleware learns how the walk ended without walking the header again.
func (r *DefaultReq) clientAddress() clientip.Address {
	if r.IsProxyTrusted() && r.c.app.config.ProxyHeader != "" {
		return r.headerAddress(r.c.app.config.ProxyHeader)
	}
	return clientip.FromPeer(clientip.PeerIP(clientip.RemoteAddr(r.c.fasthttp)))
}

// askedIP reports whether IP was called for this request. The clientip reader tells by it whether a context's own IP()
// may have its address from Fiber.
func (r *DefaultReq) askedIP() bool {
	return r.c.isIPAsked.Load()
}

// headerAddress is clientAddress for a request whose peer is a trusted proxy: the client address named by header, the
// ProxyHeader. It joins the header's field lines in the order received and reads them as sent or, with
// EnableIPValidation, walks them.
func (r *DefaultReq) headerAddress(header string) clientip.Address {
	config := &r.c.app.config
	value := proxyHeaderValue(r, header)
	ip, transport := clientip.PeerIP(clientip.RemoteAddr(r.c.fasthttp))
	if !config.EnableIPValidation {
		return clientip.Raw(value, transport)
	}
	trust := config.TrustProxyConfig.trust()
	return clientip.Walk(value, &trust, ip, transport)
}

// proxyHeaderValue combines repeated proxy header field lines as required by
// RFC 9110 Section 5.2. This ensures security-sensitive IP extraction sees the
// complete chain when an adapter or proxy preserves separate field lines.
func proxyHeaderValue(r *DefaultReq, header string) string {
	value := peekReceivedRequestHeader(&r.c.fasthttp.Request, header)
	return r.c.app.toString(value)
}

// trust returns the settings as client-address resolution judges the entries of the ProxyHeader by them.
func (c *TrustProxyConfig) trust() clientip.Trust {
	return clientip.Trust{Proxies: &c.trusted, Loopback: c.Loopback, Private: c.Private, LinkLocal: c.LinkLocal}
}

// IPs returns a string slice of IP addresses specified in the X-Forwarded-For request header.
// When IP validation is enabled, only valid IPs are returned.
func (r *DefaultReq) IPs() []string {
	return r.extractIPsFromHeader(HeaderXForwardedFor)
}

// Is reports whether the request's Content-Type is the given media type ("application/json") or the media type of the
// given file extension ("json", ".json"). Parameters and case are ignored.
func (r *DefaultReq) Is(extension string) bool {
	ct := mediatype.StripParams(r.c.fasthttp.Request.Header.ContentType())

	// A media type is compared as it is: GetMIME reads it as an unknown file extension, which is
	// application/octet-stream.
	if strings.IndexByte(extension, '/') >= 0 {
		want := mediatype.StripParams(utils.UnsafeBytes(extension))
		return len(ct) > 0 && utils.EqualFold(utils.UnsafeString(ct), utils.UnsafeString(want))
	}

	extensionHeader := utils.GetMIME(extension)
	if extensionHeader == "" {
		return false
	}

	return utils.EqualFold(utils.UnsafeString(ct), extensionHeader)
}

// HasBody returns true if the request declares a body via Content-Length, Transfer-Encoding, or already buffered payload data.
func (r *DefaultReq) HasBody() bool {
	hdr := &r.c.fasthttp.Request.Header

	switch cl := hdr.ContentLength(); {
	case cl > 0:
		return true
	case cl == -1:
		// fasthttp reports -1 for Transfer-Encoding: chunked bodies.
		return true
	case cl == 0:
		if hasTransferEncodingBody(hdr) {
			return true
		}
	}

	return len(r.c.fasthttp.Request.Body()) > 0
}

func hasTransferEncodingBody(hdr *fasthttp.RequestHeader) bool {
	// Repeated field lines form one combined list (RFC 9110 Section 5.2),
	// so every Transfer-Encoding line must be inspected, not just the first.
	if lines := hdr.PeekAll(HeaderTransferEncoding); len(lines) > 0 {
		for _, line := range lines {
			if transferEncodingLineHasBody(utils.UnsafeString(line)) {
				return true
			}
		}
		return false
	}

	// Fallback scan for non-normalized header keys.
	for key, value := range hdr.All() {
		if !utils.EqualFold(utils.UnsafeString(key), HeaderTransferEncoding) {
			continue
		}
		if transferEncodingLineHasBody(utils.UnsafeString(value)) {
			return true
		}
	}

	return false
}

// transferEncodingLineHasBody reports whether a single Transfer-Encoding
// field line contains a transfer coding other than "identity".
func transferEncodingLineHasBody(te string) bool {
	for token := range headerlist.All(te) {
		// A transfer coding may carry parameters ("chunked;q=1"), which name the
		// coding no more than the bare token does (RFC 9110 Section 10.1.4).
		if idx := strings.IndexByte(token, ';'); idx >= 0 {
			token = utils.TrimSpace(token[:idx])
		}
		if token == "" || utils.EqualFold(token, "identity") {
			continue
		}
		return true
	}
	return false
}

// IsWebSocket returns true if the request includes a WebSocket upgrade handshake.
func (r *DefaultReq) IsWebSocket() bool {
	// Repeated field lines are equivalent to one combined comma-separated
	// list (RFC 9110 Section 5.2), so inspect every Connection and Upgrade
	// field line, not just the first.
	hdr := &r.c.fasthttp.Request.Header
	canonical := !r.c.app.config.DisableHeaderNormalizing
	// Upgrade is a list of protocols, each optionally carrying a "/version"
	// suffix (RFC 9110 Section 7.8), e.g. "Upgrade: websocket, h2c".
	return fieldname.AnyLine(hdr, HeaderConnection, canonical, func(line []byte) bool { return lineContainsToken(line, "upgrade") }) &&
		fieldname.AnyLine(hdr, HeaderUpgrade, canonical, func(line []byte) bool { return lineContainsToken(line, "websocket") })
}

// lineContainsToken reports whether any comma-separated element of the given
// field line equals token case-insensitively. An optional "/version" suffix
// (Upgrade protocol syntax, RFC 9110 Section 7.8) is ignored when comparing;
// valid Connection members never contain "/", so this is safe for both headers.
func lineContainsToken(line []byte, token string) bool {
	for element := range headerlist.All(utils.UnsafeString(line)) {
		// Connection and Upgrade carry protocol names, which may name a version
		// after a slash ("HTTP/2.0"). Match on the name alone.
		if i := strings.IndexByte(element, '/'); i >= 0 {
			element = element[:i]
		}
		if utils.EqualFold(element, token) {
			return true
		}
	}
	return false
}

// IsPreflight returns true if the request is a CORS preflight.
func (r *DefaultReq) IsPreflight() bool {
	if r.Method() != MethodOptions {
		return false
	}
	// One line of each, as cors answers only such a request: a guard that lets preflights pass leaves the rest to the route.
	return r.isSentOnce(HeaderAccessControlRequestMethod) && r.isSentOnce(HeaderOrigin)
}

// isSentOnce reports whether the request has one field line of name, which is not empty.
func (r *DefaultReq) isSentOnce(name string) bool {
	lines := fieldname.Lines(&r.c.fasthttp.Request.Header, name, !r.c.app.config.DisableHeaderNormalizing)
	return len(lines) == 1 && len(lines[0]) > 0
}

// Secure returns whether a secure connection was established.
func (r *DefaultReq) Secure() bool {
	return r.Scheme() == schemeHTTPS
}

// xmlHTTPRequestBytes is precomputed for XHR detection
var xmlHTTPRequestBytes = []byte("xmlhttprequest")

// XHR returns a Boolean property, that is true, if the request's X-Requested-With header field is XMLHttpRequest,
// indicating that the request was issued by a client library (such as jQuery).
func (r *DefaultReq) XHR() bool {
	return utils.EqualFold(r.headerField(HeaderXRequestedWith), xmlHTTPRequestBytes)
}

// Locals makes it possible to pass any values under keys scoped to the request
// and therefore available to all following routes that match the request.
//
// All the values are removed from ctx after returning from the top
// RequestHandler. Additionally, Close method is called on each value
// implementing io.Closer before removing the value from ctx.
//
// Storing through the Ctx interface heap-allocates the one-element slice the
// variadic value is packed into; SetLocal stores the same value without it.
func (r *DefaultReq) Locals(key any, value ...any) any {
	if r.c.fasthttp == nil {
		if len(value) > 0 {
			return value[0]
		}
		return nil
	}
	if len(value) == 0 {
		if wiretarget.UsesTimeouts() {
			return r.c.fasthttp.Value(key)
		}
		return r.c.fasthttp.UserValue(key)
	}
	r.c.fasthttp.SetUserValue(key, value[0])
	return value[0]
}

// SetLocal stores value under key scoped to the request, exactly as
// Locals(key, value) does: the value is available to all following routes that
// match the request, removed after the top RequestHandler returns, and its
// Close method is called first if it implements io.Closer. Like Locals, it
// stores nothing while the context is released. A Ctx must not be used past
// its handler either way, because the pool hands the same one to the next
// request.
//
// Locals takes its value variadically, and reached through the Ctx interface
// the compiler cannot see that the callee only reads that argument, so the
// one-element "..." slice is heap-allocated on every call. SetLocal takes the
// value directly, so that slice is never built. Boxing a value that is not
// already an interface still allocates, exactly as it does for Locals.
func (r *DefaultReq) SetLocal(key, value any) {
	c := r.c
	if c.fasthttp == nil {
		return
	}
	// A custom Ctx is entitled to override Locals, and this stores what
	// Locals(key, value) stores, so the override is the one that must run.
	// It pays the slice the default path exists to avoid, as setLocal does.
	if handlerCtx := c.handlerCtx; handlerCtx != nil {
		handlerCtx.Locals(key, value)
		return
	}
	c.fasthttp.SetUserValue(key, value)
}

// Locals function utilizing Go's generics feature.
// This function allows for manipulating and retrieving local values within a
// request context with a more specific data type.
//
// All the values are removed from ctx after returning from the top
// RequestHandler. Additionally, Close method is called on each value
// implementing io.Closer before removing the value from ctx.
func Locals[V any](c Ctx, key any, value ...V) V {
	var v V
	var ok bool
	if len(value) == 0 {
		v, ok = c.Locals(key).(V)
	} else {
		// Set through setLocal so the store does not pay for the
		// heap-allocated one-element slice an interface Locals call costs.
		v, ok = setLocal(c, key, value[0]).(V)
	}
	if !ok {
		return v // return zero of type V
	}
	return v
}

// Method returns the HTTP request method for the context, optionally overridden by the provided argument.
// If no override is given or if the provided override is not a valid HTTP method, it returns the current method from the context.
// Otherwise, it updates the context's method and returns the overridden method as a string.
func (r *DefaultReq) Method(override ...string) string {
	app := r.c.app
	if len(override) == 0 {
		// Nothing to override, just return current method from context
		return currentMethod(r.c)
	}

	// Method tokens are case-sensitive (RFC 9110 Section 9.1), so try the
	// override exactly as given first — this is what keeps mixed-case custom
	// methods registered via Config.RequestMethods working.
	method := override[0]
	methodInt := app.methodInt(method)
	if methodInt == -1 {
		// Fall back to the conventional uppercase form as a convenience for
		// the standard methods (e.g. "get" -> "GET").
		method = utilsstrings.ToUpper(method)
		methodInt = app.methodInt(method)
	}
	if methodInt == -1 {
		// Provided override is not a registered HTTP method; no override,
		// return current method
		return currentMethod(r.c)
	}
	if methodInt == r.c.methodInt {
		return method
	}
	// The old index is a position in another tree, so place this route in the
	// new one or Next would skip routes registered after it.
	r.c.methodInt = methodInt
	r.c.tree = nil
	r.c.indexRoute = app.routeIndexInTree(r.c)

	// On the request too: a net/http handler or an upstream runs the method the routes and csrf decided on.
	header := &r.c.fasthttp.Request.Header
	// Remembered for End, since the request no longer says so. Not Response.SkipBody: the proxy reads the
	// upstream's answer with it.
	r.c.sentHead = r.c.sentHead || header.IsHead()
	if method == MethodHead && !r.c.sentHead {
		// The client waits for the body an upstream leaves out for HEAD.
		header.SetMethod(MethodGet)
	} else {
		header.SetMethod(method)
	}
	return method
}

// currentMethod resolves the context's method, falling back to the raw
// request header value when the method is not registered in RequestMethods,
// so unregistered methods are reported instead of panicking.
// It is a package-level function (not a method) to stay off the generated
// Req/Ctx interfaces.
func currentMethod(c *DefaultCtx) string {
	// app.method owns the definition of "unregistered" (it bounds-checks
	// methodInt and returns "" for anything out of range).
	if m := c.app.method(c.methodInt); m != "" {
		return m
	}
	// Copy the raw header bytes: every other return path yields a stable
	// string from RequestMethods, so callers may retain the result beyond
	// the handler; an unsafe alias into the request buffer would be
	// silently corrupted on connection reuse.
	return string(c.fasthttp.Request.Header.Method())
}

// IsSafe reports whether the request method is safe, meaning it is not expected
// to change server state (RFC 9110 Section 9.2.1).
func (r *DefaultReq) IsSafe() bool {
	return IsMethodSafe(r.Method())
}

// IsIdempotent reports whether the request method is idempotent, meaning
// repeating it has the same intended effect as making it once (RFC 9110
// Section 9.2.2). Every safe method is also idempotent.
func (r *DefaultReq) IsIdempotent() bool {
	return IsMethodIdempotent(r.Method())
}

// MultipartForm parse form entries from binary.
// This returns a map[string][]string, so given a key, the value will be a string slice.
// A form past BodyLimit, or past DecompressedBodyLimit if it is sent compressed, fails with an error that wraps ErrRequestEntityTooLarge.
//
// On a form request this lowercases the case-insensitive parts of the request's
// own Content-Type, so a value obtained earlier from Get(HeaderContentType) —
// which aliases those bytes unless Immutable is set — can change during the
// call. Copy it first if you need it to outlive one.
func (r *DefaultReq) MultipartForm() (*multipart.Form, error) {
	// fasthttp matches both "multipart/form-data" and the "boundary=" parameter
	// name case-sensitively, so fold first. FormFile and SaveFile come through
	// here too. Guarded like FormValue: the fold writes.
	if mediatype.IsForm(r.c.fasthttp.Request.Header.ContentType()) {
		mediatype.NormalizeRequestContentType(&r.c.fasthttp.Request.Header)
	}
	if !mediatype.FormCodingAgrees(&r.c.fasthttp.Request.Header) {
		return nil, refuseForm(r.c)
	}

	limit := r.c.app.config.BodyLimit
	if mediatype.IsCompressedForm(&r.c.fasthttp.Request.Header) {
		limit = r.c.app.config.DecompressedBodyLimit
		if limit < 0 {
			return nil, refuseForm(r.c)
		}
	}
	form, err := bodystream.MultipartForm(&r.c.fasthttp.Request, limit)
	return form, clipError(formError(err))
}

// refuseForm returns the error for a form whose Content-Encoding is not undone. If the app takes no compressed body, it
// says so in the response.
func refuseForm(c *DefaultCtx) error {
	if c.app.config.DecompressedBodyLimit < 0 && isCompressed(&c.fasthttp.Request.Header) {
		c.Set(HeaderAcceptEncoding, c.app.acceptsContentCodings())
	}
	return ErrUnsupportedMediaType
}

// OriginalURL contains the original request URL.
// Returned value is only valid within the handler. Do not store any references.
// Make copies or use the Immutable setting to use the value outside the Handler.
func (r *DefaultReq) OriginalURL() string {
	return r.c.app.toString(r.c.fasthttp.Request.Header.RequestURI())
}

// URI returns the parsed *fasthttp.URI of the request, giving access to all
// fasthttp URI methods. It is owned by the request and rewritten by a Path
// override, so it is only valid within the handler.
func (r *DefaultReq) URI() *fasthttp.URI {
	return r.c.fasthttp.Request.URI()
}

// Path returns the path part of the request URL, normalized before routing
// (see Config.UnescapePath); OriginalURL returns the request target as sent.
// Optionally, you could override the path.
// Make copies or use the Immutable setting to use the value outside the Handler.
func (r *DefaultReq) Path(override ...string) string {
	if len(override) != 0 && string(r.c.path) != override[0] {
		// Set new path to context
		r.c.pathOriginal = override[0]

		// Set new path to request context
		r.c.fasthttp.Request.URI().SetPath(r.c.pathOriginal)
		// An override is off the request hot path, so scan the new path rather
		// than repeat the length comparison Reset makes.
		r.c.pathNeedsNorm = needsPathNormalization(r.c.pathOriginal)
		// A buffer of its own: earlier Path and Params results view the old one, as keyauth's key may.
		// The first override per request reuses the spare, which no live view holds; later ones allocate.
		if r.c.pathSwapped {
			r.c.path = nil
		} else {
			r.c.path, r.c.pathSpare = r.c.pathSpare[:0], r.c.path
			r.c.pathSwapped = true
		}
		// Prettify path
		r.c.configDependentPaths()
		if r.c.app.config.UnescapePath { // as it stands, a "?" that is part of a name would begin the query
			r.c.fasthttp.Request.URI().SetPathBytes(utils.AppendPathSegmentsEscape(nil, r.c.path))
		}
		// The new path may live in another bucket, so place this route there for
		// Next to resume after it.
		r.c.indexRoute = r.c.app.routeIndexInTree(r.c)
	}
	return r.c.app.toString(r.c.path)
}

// Params is used to get the route parameters.
// Defaults to empty string "" if the param doesn't exist.
// If a default value is given, it will return that value if the param doesn't exist.
// Returned value is only valid within the handler. Do not store any references.
// Make copies or use the Immutable setting to use the value outside the Handler.
func (r *DefaultReq) Params(key string, defaultValue ...string) string {
	if key == "*" || key == "+" {
		key += "1"
	}

	app := r.c.app
	route := r.c.Route()
	values := &r.c.values
	for i := range route.Params {
		if len(key) != len(route.Params[i]) {
			continue
		}
		if route.Params[i] == key || (!app.config.CaseSensitive && utils.EqualFold(route.Params[i], key)) {
			// if there is no value for the key
			if len(values) <= i || values[i] == "" {
				break
			}
			val := values[i]
			return r.c.app.GetString(val)
		}
	}
	return defaultString("", defaultValue)
}

// Params is used to get the route parameters.
// This function is generic and can handle different route parameters type values.
// If the generic type cannot be matched to a supported type, the function
// returns the default value (if provided) or the zero value of type V.
//
// Example:
//
// http://example.com/user/:user -> http://example.com/user/john
// Params[string](c, "user") -> returns john
//
// http://example.com/id/:id -> http://example.com/user/114
// Params[int](c, "id") ->  returns 114 as integer.
//
// http://example.com/id/:number -> http://example.com/id/john
// Params[int](c, "number", 0) -> returns 0 because can't parse 'john' as integer.
func Params[V GenericType](c Ctx, key string, defaultValue ...V) V {
	if watching.Load() {
		watchRead(c, BindSourceURI, key, reflect.TypeFor[V]())
	}
	v, err := genericParseType[V](c.Params(key))
	if err != nil && len(defaultValue) > 0 {
		return defaultValue[0]
	}
	return v
}

// Scheme contains the request protocol string: http or https for TLS requests.
// Please use Config.TrustProxy to prevent header spoofing if your app is behind a proxy.
func (r *DefaultReq) Scheme() string {
	ctx := r.c.fasthttp
	if ctx.IsTLS() {
		return schemeHTTPS
	}
	if !r.IsProxyTrusted() {
		return schemeHTTP
	}

	// Ranked, not read in wire order: a proxy sets X-Forwarded-Proto and usually relays the others from the client.
	header := &ctx.Request.Header
	scheme, rank, conflict := schemeHTTP, schemeRankNone, false
	for key, val := range header.All() {
		keyRank := schemeHeaderRank(key)
		if keyRank == schemeRankNone || keyRank < rank {
			continue
		}
		if announced, ok := announcedScheme(keyRank, val); ok {
			conflict = keyRank == rank && (conflict || announced != scheme)
			scheme, rank = announced, keyRank
		}
	}
	if !conflict {
		return scheme
	}
	// Repeats of one header keep the last line, so the order they were received in decides.
	fieldname.ReceivedOrder(header, fieldname.Received(&ctx.Request), schemeHeaders[rank], func(line []byte) {
		if announced, ok := announcedScheme(rank, line); ok {
			scheme = announced
		}
	})
	return scheme
}

func schemeHeaderRank(key []byte) int {
	// The four names differ in length, which the compiler checks through the case values.
	var rank int
	switch len(key) {
	case len(HeaderXForwardedProto):
		rank = schemeRankXForwardedProto
	case len(HeaderXForwardedProtocol):
		rank = schemeRankXForwardedProtocol
	case len(HeaderXForwardedSsl):
		rank = schemeRankXForwardedSsl
	case len(HeaderXUrlScheme):
		rank = schemeRankXURLScheme
	default:
		return schemeRankNone
	}
	if !utils.EqualFold(utils.UnsafeString(key), schemeHeaders[rank]) {
		return schemeRankNone
	}
	return rank
}

// announcedScheme returns the scheme a header of the given rank announces.
func announcedScheme(rank int, val []byte) (string, bool) {
	v := utils.UnsafeString(val)
	switch rank {
	case schemeRankXForwardedSsl:
		return schemeHTTPS, utils.EqualFold(v, "on")
	case schemeRankXForwardedProto, schemeRankXForwardedProtocol:
		v = headerlist.First(v)
	}
	return forwardedScheme(v)
}

// forwardedScheme canonicalizes a scheme announced by a proxy header. Only
// "http" and "https": the value is spliced into a URL (BaseURL) and compared for
// origin equality (CSRF, Redirect.Back). Rejecting leaves the prior scheme.
// "ws" and "wss" are those two, as Traefik names them for a WebSocket handshake:
// refused, a client could drop the proxy's value with an Upgrade header.
func forwardedScheme(value string) (string, bool) {
	value = utils.TrimSpace(value)
	switch {
	case utils.EqualFold(value, schemeHTTPS), utils.EqualFold(value, "wss"):
		return schemeHTTPS, true
	case utils.EqualFold(value, schemeHTTP), utils.EqualFold(value, "ws"):
		return schemeHTTP, true
	default:
		return "", false
	}
}

// Protocol returns the HTTP protocol of request: HTTP/1.1 and HTTP/2.
func (r *DefaultReq) Protocol() string {
	return r.c.app.toString(r.c.fasthttp.Request.Header.Protocol())
}

// Query returns the query string parameter in the url.
// Defaults to empty string "" if the query doesn't exist.
// If a default value is given, it will return that value if the query doesn't exist.
// Returned value is only valid within the handler. Do not store any references.
// Make copies or use the Immutable setting to use the value outside the Handler.
func (r *DefaultReq) Query(key string, defaultValue ...string) string {
	if watching.Load() {
		watchRead(r.c, BindSourceQuery, key, reflect.TypeFor[string]())
	}
	return defaultString(r.c.app.toString(r.c.fasthttp.QueryArgs().Peek(key)), defaultValue)
}

// Queries returns a map of query parameters and their values.
//
// GET /?name=alex&wanna_cake=2&id=
// Queries()["name"] == "alex"
// Queries()["wanna_cake"] == "2"
// Queries()["id"] == ""
//
// GET /?field1=value1&field1=value2&field2=value3
// Queries()["field1"] == "value2"
// Queries()["field2"] == "value3"
//
// GET /?list_a=1&list_a=2&list_a=3&list_b[]=1&list_b[]=2&list_b[]=3&list_c=1,2,3
// Queries()["list_a"] == "3"
// Queries()["list_b[]"] == "3"
// Queries()["list_c"] == "1,2,3"
//
// GET /api/search?filters.author.name=John&filters.category.name=Technology&filters[customer][name]=Alice&filters[status]=pending
// Queries()["filters.author.name"] == "John"
// Queries()["filters.category.name"] == "Technology"
// Queries()["filters[customer][name]"] == "Alice"
// Queries()["filters[status]"] == "pending"
func (r *DefaultReq) Queries() map[string]string {
	app := r.c.app
	queryArgs := r.c.fasthttp.QueryArgs()

	m := make(map[string]string, queryArgs.Len())
	for key, value := range queryArgs.All() {
		m[app.toString(key)] = app.toString(value)
	}
	return m
}

// Query Retrieves the value of a query parameter from the request's URI.
// The function is generic and can handle query parameter values of different types.
// It takes the following parameters:
// - c: The context object representing the current request.
// - key: The name of the query parameter.
// - defaultValue: (Optional) The default value to return if the query parameter is not found or cannot be parsed.
// The function performs the following steps:
//  1. Type-asserts the context object to *DefaultCtx.
//  2. Retrieves the raw query parameter value from the request's URI.
//  3. Parses the raw value into the appropriate type based on the generic type parameter V.
//     If parsing fails, the function checks if a default value is provided. If so, it returns the default value.
//  4. Returns the parsed value.
//
// If the generic type cannot be matched to a supported type, the function returns the default value (if provided) or the zero value of type V.
//
// Example usage:
//
//	GET /?search=john&age=8
//	name := Query[string](c, "search") // Returns "john"
//	age := Query[int](c, "age") // Returns 8
//	unknown := Query[string](c, "unknown", "default") // Returns "default" since the query parameter "unknown" is not found
func Query[V GenericType](c Ctx, key string, defaultValue ...V) V {
	if watching.Load() {
		watchRead(c, BindSourceQuery, key, reflect.TypeFor[V]())
	}
	q := c.App().toString(c.RequestCtx().QueryArgs().Peek(key))
	v, err := genericParseType[V](q)
	if err != nil && len(defaultValue) > 0 {
		return defaultValue[0]
	}
	return v
}

// Range returns a struct containing the type and a slice of ranges.
func (r *DefaultReq) Range(size int64) (Range, error) {
	ranges, err := r.parseRange(size)
	if err != nil {
		freshness.MarkRange(r.c.fasthttp)
	}
	return ranges, err
}

func (r *DefaultReq) parseRange(size int64) (Range, error) {
	var (
		rangeData Range
		ranges    string
	)
	rangeStr := utils.TrimSpace(r.Get(HeaderRange))
	maxRanges := r.c.app.config.MaxRanges
	const maxRangePrealloc = 8
	prealloc := min(maxRanges, maxRangePrealloc)
	if prealloc > 0 {
		rangeData.Ranges = make([]RangeSet, 0, prealloc)
	}

	// parseBound parses a present (non-empty) range bound. A bound that is
	// not a valid integer makes the range-spec, and therefore the whole
	// ranges-specifier, invalid (RFC 9110 Section 14.1.1). A number too large
	// for an int64 is valid, and larger than any size (Section 14.1.2).
	parseBound := func(value string) (int64, error) {
		parsed, err := utils.ParseUint(value)
		if err != nil {
			for i := range len(value) {
				if value[i] < '0' || value[i] > '9' {
					return 0, ErrRangeMalformed
				}
			}
			return math.MaxInt64, nil
		}
		return int64(min(parsed, math.MaxInt64)), nil
	}

	before, after, found := utils.CutByte(rangeStr, '=')
	if !found {
		return Range{}, ErrRangeMalformed
	}
	if !utils.EqualFold(utils.TrimSpace(before), "bytes") {
		// A range unit the server does not understand is not malformed: it
		// must be ignored (RFC 9110 Section 14.2), which only the caller can
		// do, so signal it distinctly. This check runs before any syntax
		// checks on the range-set, since the other-range grammar permits
		// characters (such as "=") that byte ranges do not.
		return Range{}, ErrRangeUnsupported
	}
	rangeData.Type = "bytes"
	if strings.IndexByte(after, '=') >= 0 {
		return Range{}, ErrRangeMalformed
	}
	ranges = utils.TrimSpace(after)

	var (
		singleRange  string
		moreRanges   = ranges
		elementCount int  // every list element, including empty ones (MaxRanges bound)
		sawRangeSpec bool // at least one non-empty range-spec was present
	)
	for moreRanges != "" {
		// Empty elements count toward MaxRanges too, so the cap bounds the
		// total parsing work per header, not just the accepted range-specs.
		elementCount++
		if elementCount > maxRanges {
			r.c.DefaultRes.Status(StatusRequestedRangeNotSatisfiable)
			r.c.DefaultRes.Set(HeaderContentRange, "bytes */"+utils.FormatInt(size)) //nolint:staticcheck // It is fine to ignore the static check
			return Range{}, ErrRangeTooLarge
		}

		singleRange = moreRanges
		if i := strings.IndexByte(moreRanges, ','); i >= 0 {
			singleRange = moreRanges[:i]
			moreRanges = utils.TrimSpace(moreRanges[i+1:])
		} else {
			moreRanges = ""
		}

		singleRange = utils.TrimSpace(singleRange)

		// RFC 9110 Section 5.6.1.2: recipients must parse and ignore a
		// reasonable number of empty list elements, e.g. "bytes=,0-5" is
		// equivalent to "bytes=0-5".
		if singleRange == "" {
			continue
		}
		sawRangeSpec = true

		var (
			startStr, endStr string
			i                int
		)
		if i = strings.IndexByte(singleRange, '-'); i == -1 {
			return Range{}, ErrRangeMalformed
		}
		startStr = utils.TrimSpace(singleRange[:i])
		endStr = utils.TrimSpace(singleRange[i+1:])

		var (
			start, end int64
			err        error
		)
		if startStr != "" {
			if start, err = parseBound(startStr); err != nil {
				return Range{}, err
			}
		}
		if endStr != "" {
			if end, err = parseBound(endStr); err != nil {
				return Range{}, err
			}
		}
		switch {
		case startStr == "" && endStr == "":
			// "-" carries neither a first-byte-pos nor a suffix-length and is
			// not a valid range-spec (RFC 9110 Section 14.1.1).
			return Range{}, ErrRangeMalformed
		case startStr == "": // -nnn (suffix range)
			start = max(size-end, 0)
			end = size - 1
		case endStr == "": // nnn- (open-ended range)
			end = size - 1
		default: // nnn-mmm
			// An int-range with a last-byte-pos less than its first-byte-pos
			// invalidates the whole ranges-specifier (RFC 9110 Section 14.1.1).
			// Bounds too large for an int64 are the same number by now.
			if end < start || (start == math.MaxInt64 && lessDecimal(endStr, startStr)) {
				return Range{}, ErrRangeMalformed
			}
			if end > size-1 { // limit last-byte-pos to current length
				end = size - 1
			}
		}
		if start > end {
			// Syntactically valid but does not overlap the representation
			// (e.g. first-byte-pos beyond EOF or a zero-length suffix); skip
			// it and let the satisfiability check below decide.
			continue
		}
		rangeData.Ranges = append(rangeData.Ranges, RangeSet{
			Start: start,
			End:   end,
		})
	}
	if len(rangeData.Ranges) < 1 {
		if !sawRangeSpec {
			// Only empty list elements: there was no range-spec at all, so
			// the ranges-specifier is invalid rather than unsatisfiable.
			return Range{}, ErrRangeMalformed
		}
		r.c.DefaultRes.Status(StatusRequestedRangeNotSatisfiable)
		r.c.DefaultRes.Set(HeaderContentRange, "bytes */"+utils.FormatInt(size)) //nolint:staticcheck // It is fine to ignore the static check
		return rangeData, ErrRequestedRangeNotSatisfiable
	}

	return rangeData, nil
}

// lessDecimal reports whether a is less than b, both decimal numbers of any length.
func lessDecimal(a, b string) bool {
	a, b = utils.TrimLeft(a, '0'), utils.TrimLeft(b, '0')
	return len(a) < len(b) || (len(a) == len(b) && a < b)
}

// Endpoint returns the route that will handle this request. See Ctx.Endpoint.
func (r *DefaultReq) Endpoint() *Route {
	return r.c.Endpoint()
}

// Route returns the matched Route struct.
func (r *DefaultReq) Route() *Route {
	return r.c.Route()
}

// Subdomains returns a slice of subdomains from the host, excluding the last `offset` components.
// If the offset is negative or exceeds the number of subdomains, an empty slice is returned.
// If the offset is zero every label (no trimming) is returned.
func (r *DefaultReq) Subdomains(offset ...int) []string {
	o := 2
	if len(offset) > 0 {
		o = offset[0]
	}

	// Negative offset, return nothing.
	if o < 0 {
		return []string{}
	}

	// Normalize host according to RFC 3986
	host := r.Hostname()
	// Trim the trailing dot of a fully-qualified domain
	if strings.HasSuffix(host, ".") {
		host = utils.TrimRight(host, '.')
	}
	host = hostname.ToUnicode(utilsstrings.ToLower(host))

	// Return nothing for IP addresses
	ip := host
	if strings.HasPrefix(ip, "[") && strings.HasSuffix(ip, "]") {
		ip = ip[1 : len(ip)-1]
	}
	if utils.IsIPv4(ip) || utils.IsIPv6(ip) {
		return []string{}
	}

	// Use stack-allocated array for typical domain names (up to 8 labels)
	// This avoids heap allocation for most common cases
	var partsBuf [8]string
	parts := partsBuf[:0]

	for part := range strings.SplitSeq(host, ".") {
		parts = append(parts, part)
	}

	// offset == 0, caller wants everything.
	if o == 0 {
		// Need to return a copy since partsBuf is on the stack
		result := make([]string, len(parts))
		copy(result, parts)
		return result
	}

	// If we trim away the whole slice (or more), nothing remains.
	if o >= len(parts) {
		return []string{}
	}

	// Return a heap-allocated copy of the relevant portion
	result := make([]string, len(parts)-o)
	copy(result, parts[:len(parts)-o])
	return result
}

// Stale returns the inverse of Fresh, indicating if the client's cached response is considered stale.
func (r *DefaultReq) Stale() bool {
	return !r.Fresh()
}

// IsProxyTrusted checks trustworthiness of remote ip.
// If Config.TrustProxy false, it returns false.
// IsProxyTrusted can check remote ip by proxy ranges and ip map.
func (r *DefaultReq) IsProxyTrusted() bool {
	// By pointer: Config is over 600 bytes, and copying it to read one bool cost
	// more than the rest of this function on every IP, Scheme, Host and BaseURL.
	config := &r.c.app.config
	if !config.TrustProxy {
		return false
	}

	ip, transport := clientip.PeerIP(r.c.fasthttp.RemoteAddr())
	switch transport {
	case clientip.OnIP:
		// A UDP peer is trusted by its own address, as c.IP() and IsFromLocal read it, and not by
		// the 0.0.0.0 fasthttp's RemoteIP reports for every peer that is not on TCP.
	case clientip.OnUnixSocket:
		return config.TrustProxyConfig.UnixSocket
	default:
		// Unknown address type: do not trust by default.
		return false
	}
	if ip == nil {
		return false
	}

	// The settings clientip.Trust judges the entries of the ProxyHeader by, checked here inline: a call into it would
	// cost this check more than the rest of it on the hot path. Their tests are separate, so change both together.
	if (config.TrustProxyConfig.Loopback && ip.IsLoopback()) ||
		(config.TrustProxyConfig.Private && ip.IsPrivate()) ||
		(config.TrustProxyConfig.LinkLocal && ip.IsLinkLocalUnicast()) {
		return true
	}

	proxies := &config.TrustProxyConfig.trusted
	if proxies.Empty() {
		return false
	}
	// The 16-byte form of an IPv4 peer is matched as IPv4: Contains unmaps it.
	addr, ok := netip.AddrFromSlice(ip)
	return ok && proxies.Contains(addr) && (!addr.Unmap().IsUnspecified() || !clientip.ReportsNone(r.c.fasthttp))
}

// IsFromLocal will return true if request came from a loopback IP.
func (r *DefaultReq) IsFromLocal() bool {
	// A peer without an address, on TCP or UDP or on any other transport, is not local.
	if ip, _ := clientip.PeerIP(r.c.fasthttp.RemoteAddr()); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// IsFromUnixSocket returns true if the request arrived over a Unix domain socket.
func (r *DefaultReq) IsFromUnixSocket() bool {
	_, transport := clientip.PeerIP(r.c.fasthttp.RemoteAddr())
	return transport == clientip.OnUnixSocket
}

// rawBody is getBody for a caller that takes the error of a streamed body, one past BodyLimit or one whose read
// failed, or of a multipart form that cannot be written back, where getBody returns its text. It answers nothing.
func (r *DefaultReq) rawBody() ([]byte, error) {
	if r.c.hadBodyStream || r.c.fasthttp.Request.IsBodyStream() {
		return r.streamedBody((*DefaultReq).bufferBody)
	}
	return bufferedBody(r.c)
}

// bufferedBody returns the body of a request that is no stream. Once fasthttp has parsed a multipart form, it writes the
// body from the form, which fails for a part with a line that starts with the delimiter, and returns the text of the error.
func bufferedBody(c *DefaultCtx) ([]byte, error) {
	req := &c.fasthttp.Request
	body := req.Body()
	// A form that could be written starts with its delimiter.
	if len(req.Header.MultipartFormBoundary()) > 0 && !bytes.HasPrefix(body, []byte("--")) {
		if err := req.BodyWriteTo(io.Discard); err != nil {
			return nil, err
		}
	}
	return c.app.GetBytes(body), nil
}

func (r *DefaultReq) getBody() []byte {
	if r.c.hadBodyStream || r.c.fasthttp.Request.IsBodyStream() {
		body, err := r.streamedBody((*DefaultReq).bufferBodyStream)
		if err != nil {
			return []byte(err.Error())
		}
		return body
	}
	return r.c.app.GetBytes(r.c.fasthttp.Request.Body())
}

// streamedBody returns a body that came as a stream, which buffer reads first if nobody has. Goroutines of a handler may
// ask for it at once. Any other body is spared the lock, as every app would pay for it.
func (r *DefaultReq) streamedBody(buffer func(*DefaultReq) error) ([]byte, error) {
	r.c.bodyMutex.Lock()
	defer r.c.bodyMutex.Unlock()
	if r.c.fasthttp.Request.IsBodyStream() {
		if err := buffer(r); err != nil {
			return nil, err
		}
	}
	keepBody(r.c)
	return bufferedBody(r.c)
}

// bufferBody reads a streamed body into memory, up to BodyLimit.
func (r *DefaultReq) bufferBody() error {
	return bodystream.Buffer(&r.c.fasthttp.Request, r.c.app.config.BodyLimit)
}

// keepBody has the buffer of the request's body, which is no stream, or none anymore, stay with the request from now on,
// see DefaultCtx.Reset. Goroutines of a handler may ask for the body at once, so only one of them sets the flag.
func keepBody(c *DefaultCtx) {
	if c.isBodyStreamed.Load() && c.isBodyStreamed.CompareAndSwap(true, false) {
		c.fasthttp.Request.KeepBodyBuffer = true
	}
}

// bufferBodyStream applies BodyLimit to a streamed body and answers a larger one 413 while no response body was written, as the server would.
func (r *DefaultReq) bufferBodyStream() error {
	err := r.bufferBody()
	if errors.Is(err, fasthttp.ErrBodyTooLarge) && !r.c.Written() {
		_ = r.c.DefaultRes.SendStatus(StatusRequestEntityTooLarge) //nolint:errcheck,staticcheck // It is fine to ignore the error and the static check
	}
	return err
}
