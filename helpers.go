// ⚡️ Fiber is an Express inspired web framework written in Go with ☕️
// 🤖 GitHub Repository: https://github.com/gofiber/fiber
// 📌 API Documentation: https://docs.gofiber.io

package fiber

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
	"github.com/gofiber/utils/v2/swar"

	"github.com/gofiber/fiber/v3/binder"
	"github.com/gofiber/fiber/v3/internal/contextvalue"
	etagpkg "github.com/gofiber/fiber/v3/internal/etag"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/fiber/v3/internal/mediatype"
	"github.com/gofiber/fiber/v3/internal/memconn"
	"github.com/gofiber/fiber/v3/log"

	"github.com/valyala/fasthttp"
)

// acceptedType is a struct that holds the parsed value of an Accept header
// along with quality, specificity, parameters, and order.
// Used for sorting accept headers.
type acceptedType struct {
	params      headerParams
	spec        string
	quality     float64
	specificity int
	order       int
}

const noCacheValue = "no-cache"

// Pre-allocated byte slices for accept header parsing
var (
	semicolonQEquals = []byte(";q=")
	wildcardAll      = []byte("*/*")
	wildcardSuffix   = []byte("/*")
)

type headerParams map[string][]byte

// ValueFromContext retrieves a value stored under key from supported context types.
//
// Supported context types:
//   - Ctx (including CustomCtx implementations)
//   - *fasthttp.RequestCtx
//   - context.Context
//   - any value exposing UserValue(key any) any or Value(key any) any
func ValueFromContext[T any](ctx, key any) (T, bool) {
	return contextvalue.Value[T](ctx, key)
}

// StoreInContext stores key/value in both Fiber locals and request context.
//
// This is useful when values need to be available via both c.Locals() and
// context.Context lookups throughout middleware and handlers.
func StoreInContext(c Ctx, key, value any) {
	setLocal(c, key, value)

	if c.App().config.PassLocalsToContext {
		// The context can outlive the request, whose memory a string read of it points into.
		if s, ok := value.(string); ok {
			value = strings.Clone(s)
		}
		c.SetContext(context.WithValue(c.Context(), key, value))
	}
}

// setLocal stores key/value on c, preferring the concrete context, and
// returns what Locals returned so callers keep its result.
//
// Locals takes its value variadically, and reached through the Ctx interface
// the compiler cannot see that it only reads that argument, so the
// one-element "..." slice is heap-allocated on every call. Calling the
// concrete method lets it inline and keeps the slice in the frame: 50ns with
// an allocation becomes 11ns without, on every request that stores a request
// ID, a session, a CSRF token or an authenticated user.
//
// A custom Ctx fails the assertion and keeps the interface call, so an
// overridden Locals is still the one that runs. internal/ctxlocal.Set is the
// same function for the packages that cannot reach this one.
func setLocal(c Ctx, key, value any) any {
	if dc, ok := c.(*DefaultCtx); ok {
		return dc.Locals(key, value)
	}
	return c.Locals(key, value)
}

// getTLSConfig returns a net listener's tls config
func getTLSConfig(ln net.Listener) *tls.Config {
	if ln == nil {
		return nil
	}

	type tlsConfigProvider interface {
		TLSConfig() *tls.Config
	}

	type configProvider interface {
		Config() *tls.Config
	}

	if provider, ok := ln.(tlsConfigProvider); ok {
		return provider.TLSConfig()
	}

	if provider, ok := ln.(configProvider); ok {
		return provider.Config()
	}

	pointer := reflect.ValueOf(ln)
	if !pointer.IsValid() {
		return nil
	}

	// Reflection fallback for listeners that do not expose a TLS config method.
	val := reflect.Indirect(pointer)
	if !val.IsValid() {
		return nil
	}
	if val.Kind() != reflect.Struct {
		return nil
	}

	field := val.FieldByName("config")
	if !field.IsValid() {
		return nil
	}

	if field.Type() != reflect.TypeFor[*tls.Config]() {
		return nil
	}

	if field.CanInterface() {
		if cfg, ok := reflect.TypeAssert[*tls.Config](field); ok {
			return cfg
		}
		return nil
	}

	if !field.CanAddr() {
		return nil
	}

	value := reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem() //nolint:gosec // Access to unexported field is required for listeners that don't expose TLS config methods.
	if !value.IsValid() {
		return nil
	}

	cfg, ok := reflect.TypeAssert[*tls.Config](value)
	if !ok {
		return nil
	}

	return cfg
}

// readContent opens a named file and read content from it
func readContent(rf io.ReaderFrom, name string) (int64, error) {
	// Read file
	f, err := os.Open(filepath.Clean(name))
	if err != nil {
		return 0, fmt.Errorf("failed to open: %w", err)
	}
	defer func() {
		if err = f.Close(); err != nil {
			log.Errorf("Error closing file: %s", err)
		}
	}()
	n, readErr := rf.ReadFrom(f)
	if readErr != nil {
		return n, fmt.Errorf("failed to read: %w", readErr)
	}
	return n, nil
}

// appendLowerASCII writes the ASCII-lowercased bytes of src into dst[:0],
// growing dst as needed, in a single pass over src (instead of a copy
// followed by an in-place case fold). Bytes outside 'A'..'Z', including
// non-ASCII, are copied unchanged. src and dst must not overlap.
func appendLowerASCII(dst, src []byte) []byte {
	n := len(src)
	// Amortized growth like append: every byte of dst[:n] is overwritten
	// below, so the grown slice's contents don't matter.
	dst = slices.Grow(dst[:0], n)[:n]
	i := 0
	for ; i+swar.WordLen <= n; i += swar.WordLen {
		swar.Store8(dst, i, swar.ToLowerWord(swar.Load8(src, i)))
	}
	if i == n {
		return dst
	}
	if n >= swar.WordLen {
		// Finish with one overlapping word; the overlapped bytes are
		// rewritten with the same values.
		swar.Store8(dst, n-swar.WordLen, swar.ToLowerWord(swar.Load8(src, n-swar.WordLen)))
		return dst
	}
	for ; i < n; i++ {
		c := src[i]
		if c-'A' <= 'Z'-'A' {
			c |= 0x20
		}
		dst[i] = c
	}
	return dst
}

// appendCopyLowerASCII writes src into dst and its ASCII lower-case form into
// low, reading src once and returning both, together with the number of '/'
// bytes in src. It backs the default configuration of configDependentPaths,
// where the detection path is exactly the case fold of the path: doing it as a
// copy followed by appendLowerASCII reads every byte twice and pays two
// capacity checks and two loop set-ups, which for the path lengths routers see
// is most of the cost. Fusing them measured 19-46% faster across 5- to 70-byte
// paths. The slash count rides along for the same reason: the router needs it
// for nearly every request, and a separate bytes.Count call cost more than the
// few instructions it takes per word here.
//
// lowerBuf must not alias src.
func appendCopyLowerASCII(dstBuf, lowerBuf []byte, src string) (dst, lower []byte, slashes int) { //nolint:nonamedreturns // gocritic unnamedResult requires naming the two same-typed slices
	n := len(src)
	// Amortized growth like append: every byte of both slices is overwritten
	// below, so the grown slices' contents don't matter.
	dst = slices.Grow(dstBuf[:0], n)[:n]
	lower = slices.Grow(lowerBuf[:0], n)[:n]
	// Load the overlapping tail before writing dst. If src is a substring of
	// dstBuf, an earlier store may otherwise overwrite bytes in this word.
	var tail uint64
	if n >= swar.WordLen && n%swar.WordLen != 0 {
		tail = swar.Load8(src, n-swar.WordLen)
	}
	i := 0
	for ; i+swar.WordLen <= n; i += swar.WordLen {
		w := swar.Load8(src, i)
		swar.Store8(dst, i, w)
		swar.Store8(lower, i, swar.ToLowerWord(w))
		slashes += bits.OnesCount64(swar.MatchByteMask(w, '/'))
	}
	if i == n {
		return dst, lower, slashes
	}
	if n >= swar.WordLen {
		// Finish with one overlapping word; the overlapped bytes are
		// rewritten with the same values, and shifted out of the count.
		swar.Store8(dst, n-swar.WordLen, tail)
		swar.Store8(lower, n-swar.WordLen, swar.ToLowerWord(tail))
		slashes += bits.OnesCount64(swar.MatchByteMask(tail, '/') >> (8 * (i - (n - swar.WordLen))))
		return dst, lower, slashes
	}
	for ; i < n; i++ {
		c := src[i]
		dst[i] = c
		if c == '/' {
			slashes++
		}
		if c-'A' <= 'Z'-'A' {
			c |= 0x20
		}
		lower[i] = c
	}
	return dst, lower, slashes
}

// defaultString returns the value or a default value if it is set
func defaultString(value string, defaultValue []string) string {
	if value == "" && len(defaultValue) > 0 {
		return defaultValue[0]
	}
	return value
}

func getGroupPath(prefix, path string) string {
	if path == "" {
		return prefix
	}

	if path[0] != '/' {
		path = "/" + path
	}

	return utils.TrimRight(prefix, '/') + path
}

// Match specificity levels returned by the acceptsX helpers. A higher value
// means the range matched the offer more specifically. They only need to be
// ordered consistently within a single helper (each getOffer call uses one
// helper), so an explicit q=0 rejection can override a positive match of the
// same or lower specificity per RFC 9110 §12.5.1.
const (
	matchWildcard = 1 // "*" / trailing-"*" prefix / language "*"
	matchExact    = 3 // exact, case-insensitive match

	// Media ranges rank by their coarse class first and by the number of
	// matched media-type parameters second, so "text/html;level=1" outranks
	// "text/html", which outranks "text/*", which outranks "*/*".
	matchMediaAny         = 1 // "*/*"
	matchMediaTypeAny     = 2 // "type/*"
	matchMediaTypeSubtype = 3 // "type/subtype"
	mediaSpecificityScale = 100
)

// acceptsOffer determines if an offer matches a given specification.
// It supports a trailing '*' wildcard and performs case-insensitive exact matching.
// It returns the match specificity (0 = no match, higher = more specific): a
// wildcard/prefix match is less specific than an exact match. The specificity is
// used to let an explicit q=0 rejection override a less specific positive match
// of the same coarse class (RFC 9110 §12.5.1).
func acceptsOffer(spec, offer string, _ headerParams) int {
	if len(spec) >= 1 && spec[len(spec)-1] == '*' {
		if utils.HasPrefixFold(offer, spec[:len(spec)-1]) {
			return matchWildcard
		}
		return 0
	}

	if utils.EqualFold(spec, offer) {
		return matchExact
	}
	return 0
}

// acceptsLanguageOfferBasic determines if a language tag offer matches a range
// according to RFC 4647 Basic Filtering.
// A match occurs if the range exactly equals the tag or is a prefix of the tag
// followed by a hyphen. The comparison is case-insensitive. Only a single "*"
// as the entire range is allowed. Any "*" appearing after a hyphen renders the
// range invalid and will not match.
// It returns the match specificity (0 = no match): "*" is least specific, and
// otherwise the specificity grows with the number of range subtags, so "zh-Hant"
// outranks "zh" for "zh-Hant-TW" and an explicit "en-US;q=0" can override a
// positive "en". An exact match is the deepest range that can match.
func acceptsLanguageOfferBasic(spec, offer string, _ headerParams) int {
	if spec == "*" {
		return matchWildcard
	}
	if strings.IndexByte(spec, '*') >= 0 {
		return 0
	}
	if utils.EqualFold(spec, offer) ||
		(len(offer) > len(spec) && utils.HasPrefixFold(offer, spec) && offer[len(spec)] == '-') {
		return matchWildcard + 1 + strings.Count(spec, "-")
	}
	return 0
}

// acceptsLanguageOfferExtended determines if a language tag offer matches a
// range according to RFC 4647 Extended Filtering (§3.3.2).
// - Case-insensitive comparisons
// - '*' matches zero or more subtags (can "slide")
// - Unspecified subtags are treated like '*' (so trailing/extraneous tag subtags are fine)
// - Matching fails if sliding encounters a singleton (incl. 'x')
// It returns the match specificity (0 = no match): a bare "*" is least specific,
// and otherwise the specificity grows with the number of concrete range subtags
// that had to match, so a deeper range (e.g. "en-US") outranks a shorter one
// ("en") and an explicit "en-US;q=0" can override a positive "en".
func acceptsLanguageOfferExtended(spec, offer string, _ headerParams) int {
	if spec == "*" {
		return matchWildcard
	}
	if spec == "" || offer == "" {
		return 0
	}

	// Use stack-allocated arrays to avoid heap allocations for typical language tags
	var rsBuf, tsBuf [8]string
	rs := rsBuf[:0]
	ts := tsBuf[:0]

	// Parse spec subtags without allocation for typical cases
	for s := range strings.SplitSeq(spec, "-") {
		rs = append(rs, s)
	}
	// Parse offer subtags without allocation for typical cases
	for s := range strings.SplitSeq(offer, "-") {
		ts = append(ts, s)
	}

	// Step 2: first subtag must match (or be '*')
	if rs[0] != "*" && !utils.EqualFold(rs[0], ts[0]) {
		return 0
	}

	i, j := 1, 1 // i = range index, j = tag index
	for i < len(rs) {
		if rs[i] == "*" { // 3.A: '*' matches zero or more subtags
			i++
			continue
		}
		if j >= len(ts) { // 3.B: ran out of tag subtags
			return 0
		}
		if utils.EqualFold(rs[i], ts[j]) { // 3.C: exact subtag match
			i++
			j++
			continue
		}
		// 3.D: singleton barrier (one letter or digit, incl. 'x')
		if len(ts[j]) == 1 {
			return 0
		}
		// 3.E: slide forward in the tag and try again
		j++
	}

	// 4: matched all range subtags. Rank by the number of concrete (non-"*")
	// range subtags so a more specific range wins the specificity comparison.
	specificity := matchWildcard
	for _, sub := range rs {
		if sub != "*" {
			specificity++
		}
	}
	return specificity
}

// splitOffer splits an offer into its media type or file extension, and its
// parameters starting at the first semicolon. RFC 9110 Section 5.6.6 allows
// whitespace before the semicolon, which belongs to neither.
func splitOffer(offer string) (name, params string) { //nolint:nonamedreturns // gocritic's unnamedResult asks for names
	if i := strings.IndexByte(offer, ';'); i != -1 {
		return utils.TrimSpace(offer[:i]), offer[i:]
	}
	return utils.TrimSpace(offer), ""
}

// acceptsOfferType This function determines if an offer type matches a given specification.
// It checks if the specification is equal to */* (i.e., all types are accepted).
// It gets the MIME type of the offer (either from the offer itself or by its file extension).
// It checks if the offer MIME type matches the specification MIME type or if the specification is of the form <MIME_type>/* and the offer MIME type has the same MIME type.
// It checks if the offer contains every parameter present in the specification.
// It returns the match specificity (0 = no match): "*/*" is least specific,
// then "type/*", then "type/subtype", and matched media-type parameters break
// ties so "text/html;level=1" outranks "text/html" (letting "text/html;level=1;q=0"
// override a positive "text/html").
func acceptsOfferType(spec, offerType string, specParams headerParams) int {
	offerMime, offerParams := splitOffer(offerType)

	// Accept: */*
	if spec == "*/*" {
		return mediaMatchSpecificity(matchMediaAny, specParams, offerParams)
	}

	var mimetype string
	if strings.IndexByte(offerMime, '/') != -1 {
		mimetype = offerMime // MIME type
	} else {
		mimetype = utils.GetMIME(offerMime) // extension
	}

	if utils.EqualFold(spec, mimetype) {
		// Accept: <MIME_type>/<MIME_subtype>
		return mediaMatchSpecificity(matchMediaTypeSubtype, specParams, offerParams)
	}

	s := strings.IndexByte(mimetype, '/')
	specSlash := strings.IndexByte(spec, '/')
	// Accept: <MIME_type>/*
	if s != -1 && specSlash != -1 {
		if utils.EqualFold(spec[:specSlash], mimetype[:s]) && (spec[specSlash:] == "/*" || mimetype[s:] == "/*") {
			return mediaMatchSpecificity(matchMediaTypeAny, specParams, offerParams)
		}
	}

	return 0
}

// mediaMatchSpecificity returns the specificity of a media range that matched an
// offer's type/subtype, or 0 when the media-type parameters don't match. The
// coarse class dominates; the count of matched parameters breaks ties.
func mediaMatchSpecificity(base int, specParams headerParams, offerParams string) int {
	if !paramsMatch(specParams, offerParams) {
		return 0
	}
	return base*mediaSpecificityScale + len(specParams)
}

// paramsMatch returns whether offerParams contains all parameters present in specParams.
// Matching is case-insensitive, and surrounding quotes are stripped.
// To align with the behavior of res.format from Express, the order of parameters is
// ignored, and if a parameter is specified twice in the incoming Accept, the last
// provided value is given precedence.
// In the case of quoted values, RFC 9110 says that we must treat any character escaped
// by a backslash as equivalent to the character itself (e.g., "a\aa" is equivalent to "aaa").
// For the sake of simplicity, we forgo this and compare the value as-is. Besides, it would
// be highly unusual for a client to escape something other than a double quote or backslash.
// See https://www.rfc-editor.org/rfc/rfc9110#name-parameters
func paramsMatch(specParamStr headerParams, offerParams string) bool {
	if len(specParamStr) == 0 {
		return true
	}

	allSpecParamsMatch := true
	for specParam, specVal := range specParamStr {
		foundParam := false
		fasthttp.VisitHeaderParams(utils.UnsafeBytes(offerParams), func(key, value []byte) bool {
			if utils.EqualFold(specParam, utils.UnsafeString(key)) {
				foundParam = true
				unescaped, ok := mediatype.Unescape(value)
				if !ok {
					allSpecParamsMatch = false
					return false
				}
				allSpecParamsMatch = utils.EqualFold(specVal, unescaped)
				return false
			}
			return true
		})
		if !foundParam || !allSpecParamsMatch {
			return false
		}
	}

	return allSpecParamsMatch
}

// joinedHeaderValue accumulates the combined value of a header's field lines
// (RFC 9110 Section 5.2). It allocates only in the rare multi-line case; the
// single-line result aliases the header storage.
type joinedHeaderValue struct {
	key      string
	combined []byte
	multi    bool
	seen     bool
}

func (j *joinedHeaderValue) visit(k, v []byte) {
	if len(k) != len(j.key) || !utils.EqualFold(utils.UnsafeString(k), j.key) {
		return
	}
	j.seen = true
	j.combined, j.multi = headerlist.JoinNext(j.combined, v, j.multi)
}

// peekJoinedRequestHeader returns the combined value of every field line for
// key in a single pass over the request headers. Unlike PeekAll it performs no
// per-call key normalization. Concrete (non-generic) so the visitor stays on
// the stack.
func peekJoinedRequestHeader(h *fasthttp.RequestHeader, key string) []byte {
	value, _ := lookupJoinedRequestHeader(h, key)
	return value
}

// lookupJoinedRequestHeader is peekJoinedRequestHeader that also reports whether
// the request has a field line for key, which an empty value does not tell.
func lookupJoinedRequestHeader(h *fasthttp.RequestHeader, key string) ([]byte, bool) {
	j := joinedHeaderValue{key: key}
	// VisitAll (not the replacement All) keeps this zero-alloc: All returns
	// an iterator closure that escapes to the heap on every call. The SA1019
	// deprecation is suppressed for helpers.go in .golangci.yml.
	//
	// VisitAllInOrder is deliberately not used: it reparses rawHeaders, which
	// only holds headers read off the wire, so headers set programmatically
	// (e.g. by net/http adaptors) would be missed entirely. VisitAll keeps
	// repeated field lines in received order only until a line is removed,
	// see fieldname.ReceivedOrder.
	h.VisitAll(j.visit)
	return j.combined, j.seen
}

// peekReceivedRequestHeader is peekJoinedRequestHeader for a chain whose line
// order decides whom to trust, such as X-Forwarded-For.
func peekReceivedRequestHeader(req *fasthttp.Request, key string) []byte {
	j := joinedHeaderValue{key: key}
	req.Header.VisitAll(j.visit)
	if !j.multi {
		return j.combined
	}
	raw := fieldname.Received(req)
	if len(raw) == 0 || fieldname.JoinedInReceivedOrder(raw, key, j.combined) {
		return j.combined
	}
	// Rejoined in the buffer JoinNext allocated, which the lines do not alias.
	joined, n := j.combined[:0], 0
	fieldname.ReceivedOrder(&req.Header, raw, key, func(v []byte) {
		if n > 0 {
			joined = append(joined, ',')
		}
		joined = append(joined, v...)
		n++
	})
	return joined
}

// peekJoinedResponseHeader is peekJoinedRequestHeader for response headers.
func peekJoinedResponseHeader(h *fasthttp.ResponseHeader, key string) ([]byte, bool) {
	j := joinedHeaderValue{key: key}
	// VisitAll (not the replacement All) keeps this zero-alloc: All returns
	// an iterator closure that escapes to the heap on every call. The SA1019
	// deprecation is suppressed for helpers.go in .golangci.yml.
	h.VisitAll(j.visit)
	return j.combined, j.multi
}

// forEachMediaRange walks an Accept-family list, passing slices that alias header.
// Only leading SP is trimmed; empty elements and trailing whitespace are preserved.
// A bare trailing comma adds no element, but spaces after it yield an empty one.
// Inside quotes, commas do not split and backslashes escape the next byte.
// Outside quotes, backslashes are ordinary bytes; an unterminated quote consumes the rest.
// See: https://www.rfc-editor.org/rfc/rfc9110#name-content-negotiation-fields
func forEachMediaRange(header []byte, functor func([]byte)) {
	if len(header) == 0 {
		return
	}
	// Select the scanner once; most headers need only a comma search.
	if bytes.IndexByte(header, '"') == -1 {
		for len(header) > 0 {
			header = utils.TrimLeft(header, ' ')
			n := bytes.IndexByte(header, ',')
			if n == -1 {
				functor(header)
				return
			}
			functor(header[:n])
			header = header[n+1:]
		}
		return
	}

	for {
		header = utils.TrimLeft(header, ' ')
		mediaRange, next := headerlist.NextQuoted(header, 0)
		functor(mediaRange)
		if next >= len(header) {
			return
		}
		header = header[next:]
	}
}

// Pool for headerParams instances. The headerParams object *must*
// be cleared before being returned to the pool: use releaseHeaderParams.
var headerParamPool = sync.Pool{
	New: func() any {
		return make(headerParams)
	},
}

// maxPoolableHeaderParams is the largest headerParams map that goes back to headerParamPool: far above any real
// media range, so only maps a client grew stay out of the pool.
const maxPoolableHeaderParams = 64

// releaseHeaderParams clears params and pools it, unless the client grew it: clearing keeps the capacity.
func releaseHeaderParams(params headerParams) {
	if params == nil || len(params) > maxPoolableHeaderParams {
		return
	}

	clear(params)
	headerParamPool.Put(params)
}

// getOffer return valid offer for header negotiation.
func getOffer(header []byte, isAccepted func(spec, offer string, specParams headerParams) int, offers ...string) string {
	if len(offers) == 0 {
		return ""
	}
	if len(header) == 0 {
		return offers[0]
	}

	acceptedTypes := make([]acceptedType, 0, 8)
	order := 0
	// Whether every range carries the same weight, in which case first-match selection is exact.
	uniformQuality := true
	var firstQuality float64

	// Parse header and get accepted types with their quality and specificity
	// See: https://www.rfc-editor.org/rfc/rfc9110#name-content-negotiation-fields
	forEachMediaRange(header, func(accept []byte) {
		order++
		spec, quality := accept, 1.0
		var params headerParams

		if i := bytes.IndexByte(accept, ';'); i != -1 {
			spec = accept[:i]

			// Optimized quality parsing
			qIndex := i + 3
			if bytes.HasPrefix(accept[i:], semicolonQEquals) && bytes.IndexByte(accept[qIndex:], ';') == -1 && (qIndex >= len(accept) || accept[qIndex] != '"') {
				// A list element may be followed by optional whitespace before
				// the comma (RFC 9110 §5.6.1.2), and forEachMediaRange only
				// trims the leading side. Trim the trailing side here so the
				// weight still parses; otherwise an explicit q=0 rejection
				// silently becomes q=1.
				quality = headerlist.Weight(utils.TrimSpace(accept[qIndex:]))
			} else {
				params, _ = headerParamPool.Get().(headerParams) //nolint:errcheck // only contains headerParams
				fasthttp.VisitHeaderParams(accept[i:], func(key, value []byte) bool {
					// The weight parameter name "q" is case-insensitive
					// (RFC 9110 §12.4.2).
					if len(key) == 1 && (key[0] == 'q' || key[0] == 'Q') {
						quality = headerlist.Weight(value)
						return false
					}
					// Do not fold key in place: header aliases the request buffer.
					// ToLower returns its input unchanged when already lowercase.
					lowerKey := utilsstrings.ToLower(utils.UnsafeString(key))
					val, ok := mediatype.Unescape(value)
					if !ok {
						return true
					}
					params[lowerKey] = val
					return true
				})
			}
		}

		spec = utils.TrimSpace(spec)

		// Determine specificity
		var specificity int

		// check for wildcard this could be a mime */* or a wildcard character *
		switch {
		case len(spec) == 1 && spec[0] == '*':
			specificity = 1
		case bytes.Equal(spec, wildcardAll):
			specificity = 1
		case bytes.HasSuffix(spec, wildcardSuffix):
			specificity = 2
		case bytes.IndexByte(spec, '/') != -1:
			specificity = 3
		default:
			specificity = 4
		}

		if order == 1 {
			firstQuality = quality
		} else if quality != firstQuality {
			uniformQuality = false
		}

		// Add to accepted types
		acceptedTypes = append(acceptedTypes, acceptedType{
			spec:        utils.UnsafeString(spec),
			quality:     quality,
			specificity: specificity,
			order:       order,
			params:      params,
		})
	})

	if len(acceptedTypes) > 1 {
		// Sort accepted types by quality and specificity, preserving order of equal elements
		sortAcceptedTypes(acceptedTypes)
	}

	// Find the best offer that matches the accepted types. Per RFC 9110 §12.5.1
	// the most specific matching range determines an offer's weight, and q=0 rejects it.
	result := ""
	switch {
	case uniformQuality && firstQuality == 0:
		// Every range rejects: nothing is acceptable.
	case uniformQuality:
		// Fast path: with equal weights the first matching range in preference order wins.
		result, _ = firstMatchingOffer(acceptedTypes, isAccepted, offers)
	default:
		// The first match stands unless a more specific range later demotes
		// that offer; only such a demotion can let another offer win.
		offer, rank := firstMatchingOffer(acceptedTypes, isAccepted, offers)
		if offer == "" {
			break
		}
		// The ranges before rank matched nothing, so only the rest can demote.
		if quality, _, ok := offerQuality(acceptedTypes[rank:], isAccepted, offer); ok && quality == acceptedTypes[rank].quality {
			result = offer
			break
		}

		// Resolve each offer from its most specific matching range and keep the heaviest.
		var bestQuality float64
		bestRank := 0
		for _, offer := range offers {
			if offer == "" {
				continue
			}
			quality, rank, ok := offerQuality(acceptedTypes, isAccepted, offer)
			if !ok {
				continue
			}
			if result == "" || quality > bestQuality || (quality == bestQuality && rank < bestRank) {
				result, bestQuality, bestRank = offer, quality, rank
			}
		}
	}

	for i := range acceptedTypes {
		releaseHeaderParams(acceptedTypes[i].params)
	}

	return result
}

// firstMatchingOffer returns the first offer matched by the first range that
// matches any offer, with that range's index; "" when nothing matches.
func firstMatchingOffer(types []acceptedType, isAccepted func(spec, offer string, specParams headerParams) int, offers []string) (offer string, rank int) { //nolint:nonamedreturns // gocritic unnamedResult requires naming the pair for clarity
	for i := range types {
		for _, candidate := range offers {
			if candidate != "" && isAccepted(types[i].spec, candidate, types[i].params) > 0 {
				return candidate, i
			}
		}
	}
	return "", 0
}

// offerQuality resolves an offer against the ranges, in preference order: the
// weight of the most specific matching range (RFC 9110 §12.5.1), an explicit
// q=0 winning among equally specific ones. rank is the first matching range's
// position; ok is false when nothing matches or the weight is 0.
func offerQuality(types []acceptedType, isAccepted func(spec, offer string, specParams headerParams) int, offer string) (quality float64, rank int, ok bool) { //nolint:nonamedreturns // gocritic unnamedResult requires naming the results for clarity
	bestSpecificity := 0
	for i := range types {
		specificity := isAccepted(types[i].spec, offer, types[i].params)
		if specificity == 0 {
			continue
		}
		if bestSpecificity == 0 {
			rank = i
		}
		if specificity > bestSpecificity || (specificity == bestSpecificity && types[i].quality == 0) {
			bestSpecificity = specificity
			quality = types[i].quality
		}
	}
	return quality, rank, bestSpecificity > 0 && quality > 0
}

// maxInsertionSortedTypes is the longest list sortAcceptedTypes sorts by insertion.
const maxInsertionSortedTypes = 32

// sortAcceptedTypes sorts accepted types by quality and specificity, preserving order of equal elements
// A type with parameters has higher priority than an equivalent one without parameters.
// e.g., text/html;a=1;b=2 comes before text/html;a=1
// See: https://www.rfc-editor.org/rfc/rfc9110#name-content-negotiation-fields
func sortAcceptedTypes(at []acceptedType) {
	// The insertion sort swaps once per inversion, quadratic in a list the client controls.
	if len(at) > maxInsertionSortedTypes {
		// order is unique, so no two elements tie and an unstable sort is exact.
		slices.SortFunc(at, func(a, b acceptedType) int {
			return cmp.Or(
				cmp.Compare(b.quality, a.quality),
				cmp.Compare(b.specificity, a.specificity),
				cmp.Compare(len(b.params), len(a.params)),
				cmp.Compare(a.order, b.order),
			)
		})
		return
	}

	for i := 1; i < len(at); i++ {
		lo, hi := 0, i-1
		for lo <= hi {
			mid := (lo + hi) / 2
			if at[i].quality < at[mid].quality ||
				(at[i].quality == at[mid].quality && at[i].specificity < at[mid].specificity) ||
				(at[i].quality == at[mid].quality && at[i].specificity == at[mid].specificity && len(at[i].params) < len(at[mid].params)) ||
				(at[i].quality == at[mid].quality && at[i].specificity == at[mid].specificity && len(at[i].params) == len(at[mid].params) && at[i].order > at[mid].order) {
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		for j := i; j > lo; j-- {
			at[j-1], at[j] = at[j], at[j-1]
		}
	}
}

// getEncodingOffer is getOffer for Accept-Encoding, where "identity" is also
// acceptable unless the field excludes it (RFC 9110 §12.5.3). An unlisted
// identity ranks below every coding the field lists.
func getEncodingOffer(header []byte, offers []string) string {
	if offer := getOffer(header, acceptsOffer, offers...); offer != "" {
		return offer
	}
	// getOffer has already weighed an identity the field mentions.
	if identity := identityOffer(offers); identity != "" && !identityListed(header) {
		return identity
	}
	return ""
}

// identityOffer returns the offer naming no content coding, or "".
func identityOffer(offers []string) string {
	for _, offer := range offers {
		// The length check first: EqualFold is a call, and most offers are not identity.
		if len(offer) == len(StrIdentity) && utils.EqualFold(offer, StrIdentity) {
			return offer
		}
	}
	return ""
}

// identityListed reports whether the field mentions identity or the "*" wildcard.
func identityListed(header []byte) bool {
	for element := range headerlist.All(utils.UnsafeString(header)) {
		coding, _, _ := utils.CutByte(element, ';')
		coding = utils.TrimSpace(coding)
		if coding == "*" || utils.EqualFold(coding, StrIdentity) {
			return true
		}
	}
	return false
}

// isEtagStale reports whether a response with the given ETag would be considered
// stale when presented with the raw If-None-Match header value. Comparison is
// weak as defined by RFC 9110 §8.8.3.2.
func (app *App) isEtagStale(etag string, noneMatchBytes []byte) bool {
	return !etagpkg.AnyMatch(app.toString(noneMatchBytes), etag)
}

// isNoCache checks if the cacheControl header value contains a `no-cache` directive.
// Per RFC 9111 §5.2.2.4, no-cache can appear as either:
// - "no-cache" (applies to entire response)
// - "no-cache=field-name" (applies to specific header field)
// Both forms indicate the response should not be served from cache without revalidation.
func isNoCache(cacheControl string) bool {
	n := len(cacheControl)
	if n < len(noCacheValue) {
		return false
	}

	const noCacheLen = len(noCacheValue)
	const asciiCaseFold = byte(0x20)
	for i := 0; i <= n-noCacheLen; i++ {
		if (cacheControl[i] | asciiCaseFold) != 'n' {
			continue
		}
		if !matchNoCacheToken(cacheControl, i) {
			continue
		}
		if i > 0 && !isNoCacheDelimiter(cacheControl[i-1]) {
			continue
		}

		// Handle: "no-cache", "no-cache, ...", "no-cache=...", "no-cache ,"
		if i+noCacheLen == n {
			return true
		}
		if isNoCacheDelimiter(cacheControl[i+noCacheLen]) || cacheControl[i+noCacheLen] == '=' {
			return true
		}
	}

	return false
}

func isNoCacheDelimiter(c byte) bool {
	return c == ' ' || c == '\t' || c == ','
}

func matchNoCacheToken(s string, i int) bool {
	// ASCII-only case-insensitive compare for "no-cache".
	const asciiCaseFold = byte(0x20)
	b := s[i:]

	return (b[0]|asciiCaseFold) == 'n' &&
		(b[1]|asciiCaseFold) == 'o' &&
		b[2] == '-' &&
		(b[3]|asciiCaseFold) == 'c' &&
		(b[4]|asciiCaseFold) == 'a' &&
		(b[5]|asciiCaseFold) == 'c' &&
		(b[6]|asciiCaseFold) == 'h' &&
		(b[7]|asciiCaseFold) == 'e'
}

// sameFunc reports whether a is the non-nil callback b, which == cannot say for
// funcs: it compares the closure each value points to.
func sameFunc[F any](a, b F) bool {
	closure := func(f *F) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(f)) } //nolint:gosec // funcs are only comparable to nil
	return closure(&a) != nil && closure(&a) == closure(&b)
}

// bothFramingFields reports whether a request carries Content-Length and
// Transfer-Encoding (RFC 9112 §6.1). fasthttp keeps no trace of the second one in
// the length it reports: chunked wins and the Content-Length value is dropped, and
// "identity" is ignored, leaving the Content-Length framing.
func bothFramingFields(h *fasthttp.RequestHeader) bool {
	switch length := h.ContentLength(); {
	case length == -1: // chunked
		return hasHeaderField(h.RawHeaders(), HeaderContentLength)
	case length >= 0: // framed by Content-Length
		return hasHeaderField(h.RawHeaders(), HeaderTransferEncoding)
	}
	return false // -2: neither field
}

// hasHeaderField reports whether raw, a request's header block, has a line for the
// field name, which is the only place left to look for what fasthttp drops or
// ignores. Whitespace before the colon is not matched: fasthttp rejects that
// request.
func hasHeaderField(raw []byte, name string) bool {
	for len(raw) > 0 {
		line := raw
		if i := bytes.IndexByte(raw, '\n'); i >= 0 {
			line, raw = raw[:i], raw[i+1:]
		} else {
			raw = nil
		}
		if len(line) > len(name) && line[len(name)] == ':' &&
			utils.EqualFold(utils.UnsafeString(line[:len(name)]), name) {
			return true
		}
	}
	return false
}

var errTestConnClosed = errors.New("testConn is closed")

type testConn struct {
	refused  error        // why the request was refused, see refuse
	addr     *net.TCPAddr // made on first use, see address
	r        bytes.Buffer
	w        bytes.Buffer
	isClosed bool
	sync.Mutex
}

// refuse keeps the error the app refused the request with, which App.Test returns as it returns the one of a request
// that the server refuses.
func (c *testConn) refuse(err error) {
	c.Lock()
	defer c.Unlock()
	c.refused = err
}

// refusal returns the error the app refused the request with, or nil.
func (c *testConn) refusal() error {
	c.Lock()
	defer c.Unlock()
	return c.refused
}

// address returns the address both ends of the connection report. It is the
// connection's own, so a handler that changes it changes no other connection's.
func (c *testConn) address() net.Addr {
	c.Lock()
	defer c.Unlock()
	if c.addr == nil {
		c.addr = memconn.NewAddr()
	}
	return c.addr
}

// Read implements net.Conn by reading from the buffered input.
func (c *testConn) Read(b []byte) (int, error) {
	c.Lock()
	defer c.Unlock()

	return c.r.Read(b) //nolint:wrapcheck // This must not be wrapped
}

// Write implements net.Conn by appending to the buffered output.
func (c *testConn) Write(b []byte) (int, error) {
	c.Lock()
	defer c.Unlock()

	if c.isClosed {
		return 0, errTestConnClosed
	}
	return c.w.Write(b) //nolint:wrapcheck // This must not be wrapped
}

// Close marks the connection as closed and prevents further writes.
func (c *testConn) Close() error {
	c.Lock()
	defer c.Unlock()

	c.isClosed = true
	return nil
}

// LocalAddr implements net.Conn and returns a placeholder address.
func (c *testConn) LocalAddr() net.Addr { return c.address() }

// RemoteAddr implements net.Conn and returns a placeholder address.
func (c *testConn) RemoteAddr() net.Addr { return c.address() }

// SetDeadline implements net.Conn but is a no-op for the in-memory connection.
func (*testConn) SetDeadline(_ time.Time) error { return nil }

// SetReadDeadline implements net.Conn but is a no-op for the in-memory connection.
func (*testConn) SetReadDeadline(_ time.Time) error { return nil }

// SetWriteDeadline implements net.Conn but is a no-op for the in-memory connection.
func (*testConn) SetWriteDeadline(_ time.Time) error { return nil }

func toStringImmutable(b []byte) string {
	return string(b)
}

// routeMethod returns method as a route is registered under it: as given when
// RequestMethods lists it, since method tokens are case-sensitive (RFC 9110
// Section 9.1), and otherwise in upper case, so "get" still names GET.
func (app *App) routeMethod(method string) string {
	if app.methodInt(method) != -1 {
		return method
	}
	return utilsstrings.ToUpper(method)
}

// HTTP methods and their unique INTs
func (app *App) methodInt(s string) int {
	// For better performance
	if len(app.configured.RequestMethods) == 0 {
		switch s {
		case MethodGet:
			return methodGet
		case MethodHead:
			return methodHead
		case MethodPost:
			return methodPost
		case MethodPut:
			return methodPut
		case MethodDelete:
			return methodDelete
		case MethodConnect:
			return methodConnect
		case MethodOptions:
			return methodOptions
		case MethodTrace:
			return methodTrace
		case MethodPatch:
			return methodPatch
		case MethodQuery:
			return methodQuery
		default:
			return -1
		}
	}
	// For method customization
	return slices.Index(app.config.RequestMethods, s)
}

// routesForMethod returns the routes registered for an HTTP method, or nil if
// the app does not serve it. Use this instead of indexing another app's stack
// with your own method index: RequestMethods is configurable, so two apps'
// tables can differ in both order and length.
func (app *App) routesForMethod(method string) []*Route {
	m := app.methodInt(method)
	if m < 0 || m >= len(app.stack) {
		return nil
	}

	return app.stack[m]
}

func (app *App) method(methodInt int) string {
	// methodInt is -1 for methods not registered in RequestMethods (the
	// router responds 501 before dispatch, but contexts acquired directly
	// via AcquireCtx can still carry one); never index with it.
	if methodInt < 0 || methodInt >= len(app.config.RequestMethods) {
		return ""
	}
	return app.config.RequestMethods[methodInt]
}

// The status line carries three digits (RFC 9112 §4). RFC 9110 §15 only defines
// 100..599, but 600..999 is still well-formed, so it is let through.
const (
	minStatusCode = 100
	maxStatusCode = 999
)

// validStatus returns status if it fits a status line, else 500. fasthttp would
// write 99 or 1000 as a malformed line and 0 as a 200.
func validStatus(status int) int {
	if status < minStatusCode || status > maxStatusCode {
		return invalidStatus(status)
	}
	return status
}

// invalidStatus logs the status and returns the one sent instead. It stays out of
// line so that validStatus, and Status with it, can be inlined.
//
//go:noinline
func invalidStatus(status int) int {
	log.Errorf("fiber: status code %d is not a three-digit HTTP status, sending %d instead", status, StatusInternalServerError)
	return StatusInternalServerError
}

// invalidFieldName logs the key of a response header that Set, Add and Append leave unset because it is not a
// field name. It stays out of line so that the setters stay small.
//
//go:noinline
func invalidFieldName(key string) {
	log.Errorf("fiber: %q is not a header field name (RFC 9110 Section 5.1), the response header is not set", key)
}

// IsMethodSafe reports whether the HTTP method is considered safe.
// See https://datatracker.ietf.org/doc/html/rfc9110#section-9.2.1
func IsMethodSafe(m string) bool {
	switch m {
	case MethodGet,
		MethodHead,
		MethodOptions,
		MethodTrace,
		MethodQuery:
		return true
	default:
		return false
	}
}

// IsMethodIdempotent reports whether the HTTP method is considered idempotent.
// See https://datatracker.ietf.org/doc/html/rfc9110#section-9.2.2
func IsMethodIdempotent(m string) bool {
	if IsMethodSafe(m) {
		return true
	}

	switch m {
	case MethodPut, MethodDelete:
		return true
	default:
		return false
	}
}

// Convert a string value to a specified type, handling errors and optional default values.
func Convert[T any](value string, converter func(string) (T, error), defaultValue ...T) (T, error) {
	converted, err := converter(value)
	if err != nil {
		if len(defaultValue) > 0 {
			return defaultValue[0], nil
		}

		return converted, fmt.Errorf("failed to convert: %w", err)
	}

	return converted, nil
}

var (
	errParsedEmptyString = errors.New("parsed result is empty string")
	errParsedEmptyBytes  = errors.New("parsed result is empty bytes")
	errParsedType        = errors.New("unsupported generic type")
	// errParseValue flags a failed numeric/bool parse; callers only test err != nil.
	errParseValue = errors.New("failed to parse value")
)

// genericParseType parses str into V. Parse failures return the static errParseValue
// sentinel: the error is never surfaced (callers only test err != nil), so a flat
// sentinel is enough and avoids a per-call fmt.Errorf alloc on the hot default path.
func genericParseType[V GenericType](str string) (V, error) {
	var v V
	// Empty numeric/bool inputs allocate parser errors that are discarded below.
	if str == "" {
		switch any(v).(type) {
		case string:
			return v, errParsedEmptyString
		case []byte:
			return v, errParsedEmptyBytes
		default:
			return v, errParseValue
		}
	}
	switch any(v).(type) {
	case int:
		result, err := utils.ParseInt(str)
		// int is 32 bits on 386 and arm: reject a value that does not fit
		// instead of wrapping it.
		if err != nil || int64(int(result)) != result {
			return v, errParseValue
		}
		return any(int(result)).(V), nil //nolint:errcheck,forcetypeassert // not needed
	case int8:
		result, err := utils.ParseInt8(str)
		if err != nil {
			return v, errParseValue
		}
		return any(result).(V), nil //nolint:errcheck,forcetypeassert // not needed
	case int16:
		result, err := utils.ParseInt16(str)
		if err != nil {
			return v, errParseValue
		}
		return any(result).(V), nil //nolint:errcheck,forcetypeassert // not needed
	case int32:
		result, err := utils.ParseInt32(str)
		if err != nil {
			return v, errParseValue
		}
		return any(result).(V), nil //nolint:errcheck,forcetypeassert // not needed
	case int64:
		result, err := utils.ParseInt(str)
		if err != nil {
			return v, errParseValue
		}
		return any(result).(V), nil //nolint:errcheck,forcetypeassert // not needed
	case uint:
		result, err := utils.ParseUint(str)
		// uint is 32 bits on 386 and arm, as int is above.
		if err != nil || uint64(uint(result)) != result {
			return v, errParseValue
		}
		return any(uint(result)).(V), nil //nolint:errcheck,forcetypeassert // not needed
	case uint8:
		result, err := utils.ParseUint8(str)
		if err != nil {
			return v, errParseValue
		}
		return any(result).(V), nil //nolint:errcheck,forcetypeassert // not needed
	case uint16:
		result, err := utils.ParseUint16(str)
		if err != nil {
			return v, errParseValue
		}
		return any(result).(V), nil //nolint:errcheck,forcetypeassert // not needed
	case uint32:
		result, err := utils.ParseUint32(str)
		if err != nil {
			return v, errParseValue
		}
		return any(result).(V), nil //nolint:errcheck,forcetypeassert // not needed
	case uint64:
		result, err := utils.ParseUint(str)
		if err != nil {
			return v, errParseValue
		}
		return any(result).(V), nil //nolint:errcheck,forcetypeassert // not needed
	case float32:
		result, err := utils.ParseFloat32(str)
		if err != nil {
			return v, errParseValue
		}
		return any(result).(V), nil //nolint:errcheck,forcetypeassert // not needed
	case float64:
		result, err := utils.ParseFloat64(str)
		if err != nil {
			return v, errParseValue
		}
		return any(result).(V), nil //nolint:errcheck,forcetypeassert // not needed
	case bool:
		result, err := strconv.ParseBool(str)
		if err != nil {
			return v, errParseValue
		}
		return any(result).(V), nil //nolint:errcheck,forcetypeassert // not needed
	case string:
		if str == "" {
			return v, errParsedEmptyString
		}
		return any(str).(V), nil //nolint:errcheck,forcetypeassert // not needed
	case []byte:
		if str == "" {
			return v, errParsedEmptyBytes
		}
		return any([]byte(str)).(V), nil //nolint:errcheck,forcetypeassert // not needed
	default:
		return v, errParsedType
	}
}

// GenericType enumerates the values that can be parsed from strings by the
// generic helper functions.
type GenericType interface {
	GenericTypeInteger | GenericTypeFloat | bool | string | []byte
}

// GenericTypeInteger is the union of all supported integer types.
type GenericTypeInteger interface {
	GenericTypeIntegerSigned | GenericTypeIntegerUnsigned
}

// GenericTypeIntegerSigned is the union of supported signed integer types.
type GenericTypeIntegerSigned interface {
	int | int8 | int16 | int32 | int64
}

// GenericTypeIntegerUnsigned is the union of supported unsigned integer types.
type GenericTypeIntegerUnsigned interface {
	uint | uint8 | uint16 | uint32 | uint64
}

// GenericTypeFloat is the union of supported floating-point types.
type GenericTypeFloat interface {
	float32 | float64
}

// hasMediaType reports whether ct names mime in its canonical spelling, alone
// or followed by parameters, which is what the folding below would produce.
func hasMediaType(ct []byte, mime string) bool {
	if len(ct) < len(mime) || string(ct[:len(mime)]) != mime {
		return false
	}
	return len(ct) == len(mime) || ct[len(mime)] == ';' || ct[len(mime)] == ' '
}

// bindMediaType returns the request's media type, lowered for comparison against
// the MIME constants. The request's own bytes are folded only for a form, the
// one case needing it in place; anything else is compared on a copy.
func bindMediaType(h *fasthttp.RequestHeader) string {
	ct := h.ContentType()

	// The canonical spellings need no folding or parsing, so they answer before
	// the case-insensitive walk below; every other spelling still takes it. The
	// form type is matched bare because its parameters are folded in place for
	// fasthttp's own parser, which the walk keeps doing.
	if hasMediaType(ct, MIMEApplicationJSON) {
		return MIMEApplicationJSON
	}
	if string(ct) == MIMEApplicationForm {
		return MIMEApplicationForm
	}

	if mediatype.IsForm(ct) {
		raw := utils.UnsafeString(mediatype.NormalizeRequestContentType(h))
		return binder.FilterFlags(utils.ParseVendorSpecificContentType(raw))
	}

	// ToLower returns its input unchanged when there is nothing to fold, so the
	// common path costs no allocation.
	lowered := utilsstrings.ToLower(utils.UnsafeString(ct))
	return binder.FilterFlags(utils.ParseVendorSpecificContentType(lastSuffix(lowered)))
}

// lastSuffix returns mediaType without the structured syntax suffixes that stand
// before the last one of its subtype. The characters after the last "+" always
// name the syntax (RFC 6838 Section 4.2), and utils.ParseVendorSpecificContentType
// reads the suffix from the first: "application/did+ld+json" is JSON, not
// "application/ld+json". A "+" among the parameters is none of the subtype's.
func lastSuffix(mediaType string) string {
	first := strings.IndexByte(mediaType, '+')
	if first < 0 {
		return mediaType
	}
	end := len(mediaType)
	if parameters := strings.IndexByte(mediaType, ';'); parameters >= 0 {
		end = parameters
	}
	if first >= end {
		return mediaType
	}
	last := strings.LastIndexByte(mediaType[:end], '+')
	if last == first {
		return mediaType
	}
	return mediaType[:first] + mediaType[last:]
}
