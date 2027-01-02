package client

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"io"
	"mime/multipart"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3/internal/paramdelim"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

var protocolCheck = regexp.MustCompile(`(?i)^https?://.*$`)

var fileBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 1<<20) // 1MB buffer
		return &b
	},
}

const (
	headerAccept    = "Accept"
	applicationJSON = "application/json"
	applicationCBOR = "application/cbor"
	applicationXML  = "application/xml"
	applicationForm = "application/x-www-form-urlencoded"

	letterBytes = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
)

// unsafeRandString returns a random string of length n.
// An error is returned if the random source fails.
func unsafeRandString(n int) (string, error) {
	inputLength := byte(len(letterBytes))

	// Compute the largest multiple of inputLength ≤ 256 to avoid modulo bias.
	// Any byte ≥ max will be rejected and re‑read.
	maxLength := byte(256 - (256 % int(inputLength))) //nolint:gosec // G115: integer overflow conversion int -> byte

	out := make([]byte, n)
	buf := make([]byte, n)

	// Read n raw bytes in one shot
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("rand.Read failed: %w", err)
	}

	for i, b := range buf {
		// Reject values ≥ maxLength
		for b >= maxLength {
			if _, err := rand.Read(buf[i : i+1]); err != nil {
				return "", fmt.Errorf("rand.Read failed: %w", err)
			}
			b = buf[i]
		}
		out[i] = letterBytes[b%inputLength]
	}

	return utils.UnsafeString(out), nil
}

// parserRequestURL sets options for the hostclient and normalizes the URL.
// It merges the baseURL with the request URI if needed and applies query and path parameters.
func parserRequestURL(c *Client, req *Request) error {
	// Split URL into path, query and fragment parts using Cut (avoids allocation).
	// The fragment goes first: a '?' after the '#' belongs to it (RFC 3986 Section 3.5).
	uri, hashPart, _ := utils.CutByte(req.url, '#')
	uri, queryOnly, _ := utils.CutByte(uri, '?')

	// If the URL doesn't start with http/https, prepend the baseURL.
	if !protocolCheck.MatchString(uri) {
		base := c.baseURL
		if i := strings.IndexAny(base, "?#"); i >= 0 {
			// Only the request supplies the URL query and fragment.
			base = base[:i]
		}
		start, end := authorityBounds(base)
		if start == end {
			return ErrURLFormat
		}
		// A relative request path must not extend the base URL's host, port, or userinfo.
		sep := ""
		if end == len(base) && uri != "" && uri[0] != '/' {
			sep = "/"
		}
		uri = base + sep + uri
		if !protocolCheck.MatchString(uri) {
			return ErrURLFormat
		}
	}

	// Set path parameters from the request and the client. Request values are
	// looked up first, so they keep overriding the client's for the same name.
	disablePathNormalizing := c.isPathNormalizingDisabled || req.DisablePathNormalizing()

	// The Fiber setting only says how this URL is built. Whether the path is
	// normalized when it is written is up to the wrapped fasthttp client, which
	// stamps its own setting on the request just before that, so the check that
	// keeps a value inside its segment may be lifted only for a client that
	// really leaves the path alone. Anything else would let "x/../../admin"
	// change the path that is sent.
	pathSentAsBuilt := disablePathNormalizing && c.writesPathAsBuilt()

	uri, err := substitutePathParams(uri, pathSentAsBuilt, req.path, *c.path)
	if err != nil {
		return err
	}

	// Set the URI in the raw request.
	req.RawRequest.SetRequestURI(uri)
	req.RawRequest.URI().DisablePathNormalizing = disablePathNormalizing
	if disablePathNormalizing {
		req.RawRequest.URI().SetPathBytes(req.RawRequest.URI().PathOriginal())
	}

	// Merge query parameters.
	args := fasthttp.AcquireArgs()
	defer fasthttp.ReleaseArgs(args)

	args.Parse(queryOnly)

	for key, value := range c.params.All() {
		args.AddBytesKV(key, value)
	}
	for key, value := range req.params.All() {
		args.AddBytesKV(key, value)
	}

	req.RawRequest.URI().SetQueryStringBytes(utils.CopyBytes(args.QueryString()))
	req.RawRequest.URI().SetHash(hashPart)

	return nil
}

// pathParamEndChars marks the bytes that terminate a ":name" placeholder in a
// request URL. The shared path delimiters live in internal/paramdelim; '#'
// additionally ends the path client-side.
var pathParamEndChars = func() [256]bool {
	s := paramdelim.PathEndChars()
	s['#'] = true
	return s
}()

// substitutePathParams replaces every ":name" placeholder in uri with the value
// found in sources, searched in order. A placeholder ends at a path-segment
// boundary, so ":id" no longer also matches the head of ":idx"; the scan is a
// single left-to-right pass, so a substituted value is never rescanned for
// placeholders; and each value is percent-encoded with path-segment rules, so
// a "?" or "#" inside a value cannot restructure the request target.
// A placeholder with no matching value is left untouched.
//
// With path normalizing left on, escaping alone cannot hold a value inside its
// segment — normalizing decodes the path before it collapses "." and ".." — so
// a value that would break out is rejected with ErrPathParamInPath.
// disablePathNormalizing must therefore be true only when nothing normalizes the
// path after this point; parserRequestURL passes it that way. An empty value, "."
// and ".." are rejected either way, see cannotFillSegment. A placeholder in the
// authority is filled verbatim and checked against isHostSafe, returning
// ErrPathParamInHost.
//
//nolint:revive // flag-parameter: disablePathNormalizing is the request setting, as in composeRedirectURL
func substitutePathParams(uri string, disablePathNormalizing bool, sources ...PathParam) (string, error) {
	if !strings.ContainsRune(uri, ':') || !slices.ContainsFunc(sources, func(p PathParam) bool { return len(p) > 0 }) {
		return uri, nil
	}

	authStart, authEnd := authorityBounds(uri)

	var (
		buf    []byte
		last   int
		segEnd int // where the segment of the current ":" ends, kept for the colons after it

		// Only the lengths of the names set are tried where a name may end inside its segment, so a run of
		// colons costs one lookup per length. Collected on first use.
		lengths    []int
		lengthsBuf [8]int

		inLiteral bool // uri[:scanned] ends inside an IPv6 literal; carried from one ":" to the next
		scanned   int
	)

	// From the authority on: the scheme's ":" is followed by "//" and spells no name.
	for i := authStart; i < len(uri); i++ {
		if uri[i] != ':' {
			continue
		}

		// The colons inside an IPv6 literal belong to the address, so
		// "http://[2001:db8::1]/x" must not be rewritten by a "db8" parameter.
		if i < authEnd {
			inLiteral = inIPv6Literal(uri[scanned:i], inLiteral)
			scanned = i
			if inLiteral {
				continue
			}
		}

		nameEnd := i + 1
		for nameEnd < len(uri) && !pathParamEndChars[uri[nameEnd]] {
			nameEnd++
		}
		var ph placeholder
		var ok bool
		if nameEnd == len(uri) || pathParamSegmentEndChars[uri[nameEnd]] {
			// The name runs to the end of its segment, the one place it can end.
			ph, ok = resolvePlaceholder(uri, i, nameEnd, i < authEnd, sources)
		} else {
			if segEnd <= i {
				segEnd = nameEnd
				for segEnd < len(uri) && !pathParamSegmentEndChars[uri[segEnd]] {
					segEnd++
				}
			}
			if lengths == nil {
				lengths = pathParamNameLengths(lengthsBuf[:0], sources)
			}
			ph, ok = lookupPlaceholder(uri, i, segEnd, lengths, i < authEnd, sources)
		}
		if !ok {
			continue
		}

		if buf == nil {
			// One growth for the common case: the substituted values are
			// usually shorter than the placeholders plus a little slack.
			buf = make([]byte, 0, len(uri)+16)
		}

		buf = append(buf, uri[last:i]...)
		if i < authEnd {
			if !isHostSafe(ph.value) {
				return "", fmt.Errorf("%w: %q", ErrPathParamInHost, ph.name)
			}
			buf = append(buf, ph.value...)
		} else {
			if cannotFillSegment(ph.value) || (!disablePathNormalizing && hasSeparator(ph.value)) {
				return "", fmt.Errorf("%w: %q", ErrPathParamInPath, ph.name)
			}
			buf = utils.AppendPathEscape(buf, ph.value)
		}
		last = ph.end
		i = ph.end - 1
	}

	if buf == nil {
		return uri, nil
	}

	return string(append(buf, uri[last:]...)), nil
}

// cannotFillSegment reports whether val cannot stand for a path segment however
// the path is sent. An empty value leaves a "//" that normalizing collapses and
// that a server merging slashes drops even from a path sent as written, so the
// segment is gone. "." and ".." are dot segments: whoever receives one removes
// it or resolves it against the segment before, and no escape hides it.
// Only the part before ";" counts: normalizing writes "..%3B" as "..;", and
// servlet containers such as Tomcat strip ";" parameters before resolving dots.
func cannotFillSegment(val string) bool {
	name, _, _ := strings.Cut(val, ";")
	return name == "" || name == "." || name == ".."
}

// hasSeparator reports whether val holds a byte that ends its segment once
// fasthttp has normalized the path. Normalizing percent-decodes the path before
// it collapses "//", "/./" and "/x/../", so an escaped "/" turns back into a
// real separator and a value of "../../admin" walks out of the path the template
// set. Only the raw bytes matter: a "%2F" typed by the caller is written as
// "%252F" and decodes to a literal "%2F", not to a separator.
func hasSeparator(val string) bool {
	return utils.IndexAny2(val, '/', '\\') != -1
}

// isHostSafe reports whether val may be substituted into a URI authority
// verbatim. Percent-encoding is not an option there: fasthttp rejects a "%XX"
// below 0x80 inside a host, and it then abandons the rest of the URI, so a
// value that would need escaping has to fail the request instead. The set is
// RFC 3986's unreserved characters plus the sub-delims a host parse keeps, and
// the bytes of a valid UTF-8 sequence, which fasthttp passes through so an IDN
// label can be templated. ":" and "@" are excluded deliberately: they would add
// a port or a userinfo section, and a value of "x@evil.com" in
// "http://:host/api" would send the request to evil.com. Malformed UTF-8 is
// excluded for the same reason one step removed: the bytes reach the Host
// header verbatim, and an overlong sequence such as "\xc0\xaf" is a "/" to a
// lenient decoder somewhere downstream.
func isHostSafe(val string) bool {
	for i := range len(val) {
		switch c := val[i]; {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-', c == '.', c == '_', c == '~':
		case c == '$', c == '&', c == '+', c == '=':
		case c >= utf8.RuneSelf:
		default:
			return false
		}
	}

	// An empty value would build "http:///api", which fails later at dial with
	// a message that says nothing about the parameter.
	return val != "" && utf8.ValidString(val)
}

// inIPv6Literal reports whether the authority is inside a "[...]" IPv6 literal
// at the end of part, given whether it was at the start of it.
func inIPv6Literal(part string, inLiteral bool) bool {
	opened, closed := strings.LastIndexByte(part, '['), strings.LastIndexByte(part, ']')
	if opened == closed {
		return inLiteral
	}
	return opened > closed
}

// authorityBounds returns where uri's authority starts and ends, or 0, 0 when uri
// has none. Everything from "://" up to the first "/", "?" or "#" is authority.
func authorityBounds(uri string) (start, end int) { //nolint:nonamedreturns // gocritic unnamedResult requires result names
	start = strings.Index(uri, "://")
	if start < 0 {
		return 0, 0
	}
	start += len("://")

	for i := start; i < len(uri); i++ {
		switch uri[i] {
		case '/', '?', '#':
			return start, i
		}
	}

	return start, len(uri)
}

// isAllDigits reports whether s is a non-empty run of ASCII digits.
func isAllDigits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}

	return s != ""
}

// pathParamSegmentEndChars marks the bytes that end the segment a ":name" lives
// in, which is as far as a placeholder name can reach.
var pathParamSegmentEndChars = [256]bool{
	'/':  true,
	'\\': true,
	'?':  true,
	'#':  true,
}

// lookupPlaceholder resolves the ":name" starting at i, returning the value and
// the index just past the name. Candidates take the lengths of the names set,
// longest first, and end at segEnd or at a terminator, so a name holding a "-",
// "." or ":" still resolves. ":idx" never offers "id", because "x" does not
// terminate a name and the shorter run is therefore not a candidate at all.
// placeholder is a resolved ":name" in a request URL: the parameter name, the
// value found for it, and the index just past the name in the URL.
type placeholder struct {
	name  string
	value string
	end   int
}

//nolint:revive // flag-parameter: inAuthority selects the port rule, as in substitutePathParams
func lookupPlaceholder(uri string, i, segEnd int, lengths []int, inAuthority bool, sources []PathParam) (placeholder, bool) {
	for _, n := range lengths {
		end := i + 1 + n
		if end > segEnd || (end < segEnd && !pathParamEndChars[uri[end]]) {
			continue
		}
		if ph, ok := resolvePlaceholder(uri, i, end, inAuthority, sources); ok {
			return ph, true
		}
	}

	return placeholder{}, false
}

// resolvePlaceholder looks up the name uri[i+1:end] that the ":" at i spells.
//
//nolint:revive // flag-parameter: inAuthority selects the port rule, as in substitutePathParams
func resolvePlaceholder(uri string, i, end int, inAuthority bool, sources []PathParam) (placeholder, bool) {
	name := uri[i+1 : end]

	// A host may be templated ("http://:tenant.example.com"), so the
	// authority is scanned too, but a digits-only name there is the port,
	// and substituting it would eat the ":" that separates it from the host.
	if name == "" || inAuthority && isAllDigits(name) {
		return placeholder{}, false
	}

	if val, ok := lookupPathParam(name, sources); ok {
		return placeholder{name: name, value: val, end: end}, true
	}

	return placeholder{}, false
}

// pathParamNameLengths appends the distinct lengths of the names in sources a
// placeholder could spell to dst, longest first.
func pathParamNameLengths(dst []int, sources []PathParam) []int {
	for _, source := range sources {
		for name := range source {
			if name != "" {
				dst = append(dst, len(name))
			}
		}
	}
	slices.Sort(dst)
	slices.Reverse(dst)
	return slices.Compact(dst)
}

// lookupPathParam returns the first value stored under name, searching sources
// in order.
func lookupPathParam(name string, sources []PathParam) (string, bool) {
	for _, source := range sources {
		if val, ok := source[name]; ok {
			return val, true
		}
	}

	return "", false
}

// parserRequestHeader merges client and request headers, and sets headers automatically based on the request data.
// It also sets the User-Agent and Referer headers, and applies any cookies from the cookie jar.
func parserRequestHeader(c *Client, req *Request) error {
	// Set HTTP method.
	req.RawRequest.Header.SetMethod(req.Method())

	// RawRequest outlives a send: the jar's cookies for the previous URL must not
	// follow it to another host. A Cookie header from SetHeader is merged below.
	req.RawRequest.Header.DelAllCookies()

	// Merge headers from the client, clearing each key first so a resend does not accumulate values.
	keys := req.clientHeaderKeys[:0]
	for key := range c.header.All() {
		req.RawRequest.Header.DelBytes(key)
		n := len(keys)
		keys = slices.Grow(keys, 1)[:n+1]
		keys[n] = append(keys[n][:0], key...) // reuses the buffer of an earlier send's key
	}
	req.clientHeaderKeys = keys
	for key, value := range c.header.All() {
		req.RawRequest.Header.AddBytesKV(key, value)
	}

	// Merge headers from the request; they override the client's for the same key.
	for key := range req.header.All() {
		req.RawRequest.Header.DelBytes(key)
	}
	for key, value := range req.header.All() {
		req.RawRequest.Header.AddBytesKV(key, value)
	}

	// fasthttp writes the URL's host over a Host header unless UseHostHeader is set. RawRequest
	// outlives a send: dropSentHeaders clears the flag before the next one. Without a configured
	// Host header, leave the flag alone, as a user hook may have set it.
	hostHeader := len(c.header.Host()) > 0 || len(req.header.Host()) > 0
	if hostHeader {
		req.RawRequest.UseHostHeader = true
		req.hostHeaderSent = true
	}

	// Track generated headers so they can be cleared before the next send.
	var contentType string
	switch req.bodyType {
	case jsonBody:
		contentType = applicationJSON
		req.RawRequest.Header.Set(headerAccept, applicationJSON)
	case xmlBody:
		contentType = applicationXML
	case cborBody:
		contentType = applicationCBOR
	case formBody:
		contentType = applicationForm
	case filesBody:
		// Generated anew for every send: whoever received the last one knows its boundary.
		if req.boundary == boundary || req.boundaryGenerated {
			randStr, err := unsafeRandString(16)
			if err != nil {
				return fmt.Errorf("boundary generation: %w", err)
			}
			req.boundary, req.boundaryGenerated = boundary+randStr, true
		}
		// fasthttp writes a boundary that is not a token as a quoted-string (RFC 9110 Section 5.6.6).
		req.RawRequest.Header.SetMultipartFormBoundary(req.boundary)
		// Copy the full value. The header's buffer can change before a resend.
		req.generatedContentType = string(req.RawRequest.Header.ContentType())
	default:
		// noBody or rawBody do not require special handling here.
	}
	if contentType != "" {
		req.RawRequest.Header.SetContentType(contentType)
		req.generatedContentType = contentType
	}

	// Set User-Agent header.
	req.RawRequest.Header.SetUserAgent(defaultUserAgent)
	if c.userAgent != "" {
		req.RawRequest.Header.SetUserAgent(c.userAgent)
	}
	if req.userAgent != "" {
		req.RawRequest.Header.SetUserAgent(req.userAgent)
	}

	// Set Referer header. It comes from SetReferer alone, the request's value
	// first, and without one the header is removed: it used to be set to an
	// empty value, which put a "Referer:" line on every request.
	referer := c.referer
	if req.referer != "" {
		referer = req.referer
	}
	if referer != "" {
		req.RawRequest.Header.SetReferer(referer)
	} else {
		req.RawRequest.Header.Del(fasthttp.HeaderReferer)
	}

	// Set cookies from the cookie jar if available; a cookie of the Cookie header merged above is kept.
	if c.cookieJar != nil {
		c.cookieJar.dumpCookiesToReq(req.RawRequest)
	}

	// Set cookies from the client.
	for key, val := range c.cookies.All() {
		req.RawRequest.Header.SetCookie(key, val)
	}

	// Set cookies from the request.
	for key, val := range req.cookies.All() {
		req.RawRequest.Header.SetCookie(key, val)
	}

	return nil
}

// callerCookies sets on the header of own the cookies the caller gave c.req, which parserRequestHeader
// merged with the jar's: those of the Cookie header of the request, or of the client's where the request
// has none, and those set with SetCookie on either. It reports false when the client has final request
// hooks, which may have set cookies of their own on the request after that merge; own holds the caller's
// either way.
func (c *core) callerCookies(own *fasthttp.Request) bool {
	// The write lock, as for parserRequestHeader: Cookies parses the Cookie lines of a header in place.
	c.client.mu.Lock()
	defer c.client.mu.Unlock()

	header := c.req.header.RequestHeader
	if !hasCookies(header) {
		header = c.client.header.RequestHeader
	}
	for key, val := range header.Cookies() {
		own.Header.SetCookieBytesKV(key, val)
	}
	for key, val := range c.client.cookies.All() {
		own.Header.SetCookie(key, val)
	}
	for key, val := range c.req.cookies.All() {
		own.Header.SetCookie(key, val)
	}

	return len(c.client.finalRequestHooks) == 0
}

// hasCookies reports whether h carries a cookie.
func hasCookies(h *fasthttp.RequestHeader) bool {
	for range h.Cookies() {
		return true
	}
	return false
}

// parserRequestBody serializes the request body based on its type and sets it into the RawRequest.
// It runs outside the client lock (see runBuiltinRequestHooks), so it takes the marshalers through their getters.
func parserRequestBody(c *Client, req *Request) error {
	switch req.bodyType {
	case jsonBody:
		body, err := c.JSONMarshal()(req.body)
		if err != nil {
			return err
		}
		req.RawRequest.SetBody(body)
	case xmlBody:
		body, err := c.XMLMarshal()(req.body)
		if err != nil {
			return err
		}
		req.RawRequest.SetBody(body)
	case cborBody:
		body, err := c.CBORMarshal()(req.body)
		if err != nil {
			return err
		}
		req.RawRequest.SetBody(body)
	case formBody:
		req.RawRequest.SetBody(req.formData.QueryString())
	case filesBody:
		return parserRequestBodyFile(req)
	case rawBody:
		if body, ok := req.body.([]byte); ok { //nolint:revive // ignore simplicity
			req.RawRequest.SetBody(body)
		} else {
			return ErrBodyType
		}
	case noBody:
		// No body to set.
		return nil
	default:
		return ErrBodyTypeNotSupported
	}
	return nil
}

// parserRequestBodyFile handles the case where the request contains files to be uploaded.
func parserRequestBodyFile(req *Request) error {
	// A resent request still holds the previous multipart body.
	req.RawRequest.ResetBody()
	mw := multipart.NewWriter(req.RawRequest.BodyWriter())
	if err := mw.SetBoundary(req.boundary); err != nil {
		return fmt.Errorf("set boundary error: %w", err)
	}

	if err := writeMultipartBody(mw, req); err != nil {
		mw.Close() //nolint:errcheck // the body write already failed; surface that error instead
		return err
	}

	// Close writes the trailing boundary; if it fails the multipart body is
	// incomplete, so surface the error instead of sending a malformed request.
	if err := mw.Close(); err != nil {
		return fmt.Errorf("failed to close multipart writer: %w", err)
	}

	if !req.boundaryGenerated && boundaryInContent(req) {
		return ErrBoundaryInContent
	}
	return nil
}

// boundaryInContent reports whether a line of a form field or file starts with the delimiter, which would end
// its part there (RFC 2046 Section 5.1.1). Some receivers take a lone CR or LF for a line break as well.
func boundaryInContent(req *Request) bool {
	body, delimiter := req.RawRequest.Body(), "--"+req.boundary
	// The writer starts a line with it once per part, or once when there is no part.
	written := max(req.formData.Len()+len(req.files), 1)
	return bytes.Count(body, []byte("\n"+delimiter)) > written || bytes.Contains(body, []byte("\r"+delimiter))
}

// writeMultipartBody writes the form fields and files of req to mw.
func writeMultipartBody(mw *multipart.Writer, req *Request) error {
	// Add form data.
	var err error
	for key, value := range req.formData.All() {
		err = mw.WriteField(utils.UnsafeString(key), utils.UnsafeString(value))
		if err != nil {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("write formdata error: %w", err)
	}

	// Add files.
	fileBuf, ok := fileBufPool.Get().(*[]byte)
	if !ok {
		return errSyncPoolBuffer
	}

	defer fileBufPool.Put(fileBuf)

	for i, f := range req.files {
		if f.name == "" && f.path == "" {
			return ErrFileNoName
		}

		// Set the field name if not provided.
		if f.fieldName == "" {
			f.fieldName = "file" + strconv.Itoa(i+1)
		}

		if err := addFormFile(mw, f, fileBuf); err != nil {
			return err
		}
	}

	return nil
}

func addFormFile(mw *multipart.Writer, f *File, fileBuf *[]byte) error {
	// Once a send infers the name, keep opening the cleaned path even after SetName.
	// Otherwise leave symlinks and .. for the OS to resolve.
	path, name := f.path, f.name
	f.cleanPath = f.cleanPath || name == ""
	if f.cleanPath {
		path = filepath.Clean(path)
	}
	if name == "" {
		name = filepath.Base(path)
	}

	// If reader is not set, open the file. Keep it out of f.reader so a
	// resend opens the file again instead of reading a closed handle.
	reader := f.reader
	if reader == nil {
		file, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("open file error: %w", err)
		}
		defer file.Close() //nolint:errcheck // not needed
		reader = file
	} else {
		defer f.closeReader()
	}

	// Create form file and copy the content.
	w, err := mw.CreateFormFile(f.fieldName, name)
	if err != nil {
		return fmt.Errorf("create file error: %w", err)
	}

	if _, err := io.CopyBuffer(w, reader, *fileBuf); err != nil {
		return fmt.Errorf("failed to copy file data: %w", err)
	}

	return nil
}

// parserResponseCookie parses the Set-Cookie headers from the response and stores them.
func parserResponseCookie(c *Client, resp *Response, req *Request) error {
	for key, value := range resp.RawResponse.Header.Cookies() {
		cookie := fasthttp.AcquireCookie()
		if err := parseSetCookie(cookie, value); err != nil {
			fasthttp.ReleaseCookie(cookie)
			continue
		}
		cookie.SetKeyBytes(key)
		resp.cookie = append(resp.cookie, cookie)
	}

	// Store cookies in the jar if available, keyed by the responding URI rather
	// than the requested one — otherwise a redirect's last hop could plant cookies
	// for an unrelated origin. Only the final response reaches this hook.
	if c.cookieJar != nil && !resp.jarSitsOut {
		host, path, secure := resp.respondedOrigin(req.RawRequest.URI())
		c.cookieJar.parseCookiesFromResp(host, path, secure, resp.RawResponse)
	}

	return nil
}

// parseSetCookie parses a Set-Cookie value into cookie. A value fasthttp parses
// cleanly costs one pass; otherwise parseCookieIgnoringBadAttrs drops just the
// attributes fasthttp rejects instead of everything from the first one on. An
// error means the name/value pair itself is unusable and the cookie has to be
// discarded.
func parseSetCookie(cookie *fasthttp.Cookie, value []byte) error {
	if err := cookie.ParseBytes(value); err == nil {
		return nil
	}
	return parseCookieIgnoringBadAttrs(cookie, value)
}

// parseCookieIgnoringBadAttrs parses a Set-Cookie value, dropping only the
// attributes fasthttp cannot parse. RFC 6265 §5.2 has an unparsable attribute
// ignored, while fasthttp abandons the cookie at the first one — losing the
// name, the value, and every attribute it had already accepted. Each attribute
// is validated independently before the retained attributes are parsed once,
// keeping the fallback's work linear in the header length. Only a name/value
// pair that will not parse fails the cookie.
func parseCookieIgnoringBadAttrs(cookie *fasthttp.Cookie, value []byte) error {
	pair, rest, _ := utils.CutByte(value, ';')
	kept := make([]byte, len(pair), len(value))
	copy(kept, pair)

	trial := fasthttp.AcquireCookie()
	defer fasthttp.ReleaseCookie(trial)
	if err := trial.ParseBytes(kept); err != nil {
		return err
	}

	// A fixed valid pair lets fasthttp validate each attribute without repeatedly
	// copying and parsing the growing cookie. ParseBytes resets trial each time.
	const probePair = "_=_;"
	probe := make([]byte, len(probePair), len(probePair)+len(rest))
	copy(probe, probePair)
	for len(rest) > 0 {
		var attr []byte
		attr, rest, _ = utils.CutByte(rest, ';')
		probe = append(probe[:len(probePair)], attr...)
		if err := trial.ParseBytes(probe); err == nil {
			kept = append(kept, ';')
			kept = append(kept, attr...)
		}
	}

	return cookie.ParseBytes(kept)
}

// logger is a response hook that logs request and response data if debug mode is enabled.
func logger(c *Client, resp *Response, req *Request) error {
	if !c.isDebug || c.logger == nil {
		return nil
	}

	// A streamed body is consumed by its first reader, so only the headers are logged.
	if req.RawRequest.IsBodyStream() {
		c.logger.Debugf("%s\n", req.RawRequest.Header.String())
	} else {
		c.logger.Debugf("%s\n", req.RawRequest.String())
	}
	if resp.RawResponse.IsBodyStream() {
		c.logger.Debugf("%s\n", resp.RawResponse.Header.String())
	} else {
		c.logger.Debugf("%s\n", resp.RawResponse.String())
	}

	return nil
}
