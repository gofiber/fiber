package cache

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math"
	"math/bits"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/fiber/v3/internal/mediatype"
	"github.com/gofiber/fiber/v3/internal/personalheader"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
	"github.com/valyala/fasthttp"
)

func cachedResponseAge(e *item, now uint64) uint64 {
	clampedDate := clampDateSeconds(e.date, now)

	resident := uint64(0)
	if e.exp != 0 {
		switch {
		case e.exp <= now:
			resident = e.ttl + (now - e.exp)
		case e.exp-now < e.ttl:
			resident = e.ttl - (e.exp - now)
		default:
			// The clock stepped back past the receipt time: no resident time, not an underflow.
			resident = 0
		}
	}

	dateAge := uint64(0)
	if clampedDate != 0 && now > clampedDate {
		dateAge = now - clampedDate
	}

	currentAge := max(dateAge, max(resident, e.age))
	return currentAge
}

func appendWarningHeaders(h *fasthttp.ResponseHeader, servedStale, heuristicFreshness bool) { //nolint:revive // flags are intentional to represent Warning variants
	if servedStale {
		h.Add(fiber.HeaderWarning, `110 - "Response is stale"`)
	}
	if heuristicFreshness {
		h.Add(fiber.HeaderWarning, `113 - "Heuristic expiration"`)
	}
}

func remainingFreshness(e *item, now uint64) uint64 {
	if e == nil || e.exp == 0 || now >= e.exp {
		return 0
	}

	return e.exp - now
}

func isHeuristicFreshness(e *item, cfg *Config, entryAge uint64) bool {
	const heuristicAgeThresholdSeconds = uint64(24 * time.Hour / time.Second)
	if entryAge <= heuristicAgeThresholdSeconds {
		return false
	}

	if len(e.expires) > 0 {
		return false
	}

	cacheControl := utils.UnsafeString(e.cacheControl)
	if parsedCC := parseResponseCacheControl(utils.UnsafeBytes(cacheControl)); parsedCC.maxAgeSet || parsedCC.sMaxAgeSet {
		return false
	}

	return cfg.Expiration > 0
}

func lookupCachedHeader(headers []cachedHeader, name string) ([]byte, bool) {
	for i := range headers {
		if utils.EqualFold(utils.UnsafeString(headers[i].key), name) {
			return headers[i].value, true
		}
	}
	return nil, false
}

// copyLines returns lines with their keys and values copied into one buffer, nil for none. Each is capped at
// its own end, so an append to one cannot write into the next.
func copyLines(lines []cachedHeader) []cachedHeader {
	if len(lines) == 0 {
		return nil
	}
	size := 0
	for i := range lines {
		size += len(lines[i].key) + len(lines[i].value)
	}
	buf := make([]byte, 0, size)
	copied := make([]cachedHeader, len(lines))
	for i := range lines {
		k := len(buf)
		buf = append(buf, lines[i].key...)
		v := len(buf)
		buf = append(buf, lines[i].value...)
		copied[i] = cachedHeader{key: buf[k:v:v], value: buf[v:len(buf):len(buf)]}
	}
	return copied
}

// heldAsStored returns as bits the stored lines, of the first 64, that a replay would write back where they are:
// h already holds each as the only line of its name, spelled and valued as stored, and headers holds the name
// once. With helmet in front of this middleware every line it keeps is one. It walks h once, where a PeekAll per
// stored line normalized the name and searched for it, and returns 0 for a header announcing a trailer, whose
// lines the walk does not see.
func heldAsStored(h *fasthttp.ResponseHeader, headers []cachedHeader) uint64 {
	if len(headers) == 0 || len(headers) > 64 || fieldname.HasTrailers(h) {
		return 0
	}
	var held, many, repeated, same uint64
	for key, value := range h.All() {
		var named uint64 // the stored lines of this line's name
		for i := range headers {
			if len(headers[i].key) != len(key) || !utils.EqualFold(headers[i].key, key) {
				continue
			}
			named |= 1 << i
			if bytes.Equal(headers[i].key, key) && bytes.Equal(headers[i].value, value) {
				same |= 1 << i
			}
		}
		if named&(named-1) != 0 {
			repeated |= named // a name stored more than once: a later line is added after the first
		}
		many |= held & named // a name h holds more than once
		held |= named
	}
	return same &^ (many | repeated)
}

// cachedHeadersSetCookie reports whether a stored entry carries a cookie. Only
// an entry written before Set-Cookie joined ignoreHeaders can, so this asks
// about a persisted store an older version filled, not about anything this one
// would write.
func cachedHeadersSetCookie(headers []cachedHeader) bool {
	if _, ok := lookupCachedHeader(headers, fiber.HeaderSetCookie); ok {
		return true
	}
	_, ok := lookupCachedHeader(headers, fiber.HeaderSetCookie2)
	return ok
}

// personalizedInFront reports whether middleware in front of the cache wrote this client's cookie or header on a hit, or
// may still do so.
func personalizedInFront(c fiber.Ctx, normalized bool) bool {
	return responseSetsCookie(&c.Response().Header, normalized) ||
		personalheader.ResponseMarked(c.RequestCtx()) || personalheader.Marked(c.RequestCtx()) != nil ||
		personalheader.Expected(c.RequestCtx())
}

// responseSetsCookie reports whether the response hands a cookie to the client
// that caused this miss.
func responseSetsCookie(h *fasthttp.ResponseHeader, normalized bool) bool { //nolint:revive // flag-parameter: normalized is a property of the header store
	for range h.Cookies() {
		return true
	}
	// Not PeekAll(Set-Cookie): fasthttp answers that from its cookie store and
	// returns one empty entry when there is none. The obsolete RFC 2965
	// Set-Cookie2 is an ordinary field to fasthttp, with no store, so it is
	// found only under the spelling the handler wrote.
	for _, v := range fieldname.Lines(h, fiber.HeaderSetCookie2, normalized) {
		if len(v) > 0 {
			return true
		}
	}
	return false
}

// collectKeyField readies h for reading the lines of name the way the key does, and
// reports whether name is Cookie, whose lines are then the collected cookies.
//
// Cookie is answered from fasthttp's store, which reports raw lines before
// collection and one merged entry after, so the collection is forced, the only
// representation both states agree on. Collecting is idempotent.
func collectKeyField(h *fasthttp.RequestHeader, name string) bool {
	switch {
	case utils.EqualFold(name, fiber.HeaderCookie):
		fieldname.CollectCookies(h)
		return true
	case utils.EqualFold(name, fiber.HeaderContentType) && mediatype.IsForm(h.ContentType()):
		// Fold here rather than read whatever arrived: the key is built once before
		// the handler and once after, and the form accessors lowercase this header
		// in between, so the entry landed under a key no lookup would produce.
		mediatype.NormalizeRequestContentType(h)
	}
	return false
}

// droppedReceivedCookie reports whether the request was received with a cookie fasthttp's collection
// leaves out, one whose value holds a quote or a backslash: code reading the Cookie field still sees it,
// a key read off the collected cookies does not. A folded Cookie field counts, as a value may go on across its lines.
func droppedReceivedCookie(req *fasthttp.Request) bool {
	cookie := false
	for line := range bytes.Lines(fieldname.Received(req)) {
		line = bytes.TrimRight(line, "\r\n")
		// A line opening with whitespace continues the field before it (obs-fold).
		if len(line) == 0 || (line[0] != ' ' && line[0] != '\t') {
			name, value, ok := bytes.Cut(line, []byte(":"))
			cookie = ok && utils.EqualFold(utils.UnsafeString(name), fiber.HeaderCookie)
			line = value
		} else if cookie {
			return true
		}
		if !cookie {
			continue
		}
		for pair := range bytes.SplitSeq(line, []byte(";")) {
			if _, value, ok := bytes.Cut(pair, []byte("=")); ok {
				pair = value
			}
			// Trimmed and unquoted as fasthttp parses a cookie value.
			pair = bytes.Trim(pair, " \t")
			if len(pair) > 1 && pair[0] == '"' && pair[len(pair)-1] == '"' {
				pair = pair[1 : len(pair)-1]
			}
			if bytes.ContainsAny(pair, `"\`) {
				return true
			}
		}
	}
	return false
}

// maxReadCookies is how many cookies net/http reads from a request; of more it reads none.
const maxReadCookies = 3000

// cookiesReadAlike reports whether any parser finds the same cookies in the request as fasthttp, which KeyCookies goes
// by: a cookie without "=" has the empty name here and its text as the name elsewhere, and some parsers end a cookie at a space.
func cookiesReadAlike(h *fasthttp.RequestHeader) bool {
	count := 0
	for name, value := range h.Cookies() {
		count++
		if count > maxReadCookies || (len(name) == 0 && len(value) > 0) || bytes.ContainsAny(name, " \t") || bytes.ContainsAny(value, " \t") {
			return false
		}
	}
	return true
}

// hopByHopNames are what a request may list in Connection without withholding a header the key can
// tell requests apart by: the options, the hop-by-hop fields a forwarding handler drops from every
// request alike, and HTTP2-Settings, which an h2c upgrade must list (RFC 7540 section 3.2.1).
var hopByHopNames = []string{
	fiber.HeaderKeepAlive,
	"close",
	fiber.HeaderUpgrade,
	fiber.HeaderTE,
	"HTTP2-Settings",
	fiber.HeaderConnection,
	fiber.HeaderProxyAuthenticate,
	fiber.HeaderProxyAuthorization,
	fiber.HeaderTrailer,
	fiber.HeaderTransferEncoding,
}

// connectionWithholdsHeader reports whether the request lists a name in Connection other than the hopByHopNames.
func connectionWithholdsHeader(h *fasthttp.RequestHeader, canonical bool) bool { //nolint:revive // flag-parameter: a property of the header store
	for name := range headerlist.AllLines(fieldname.Lines(h, fiber.HeaderConnection, canonical)) {
		if !fieldname.ContainsFold(hopByHopNames, name) {
			return true
		}
	}
	return false
}

// sendsValidator reports whether the request sends a validator of a response it holds, If-None-Match or
// If-Modified-Since. It runs on every hit, to keep Ctx.Fresh and its walks of the whole header for the requests
// that send one, and allocates nothing. Canonical names are read as they are stored: a keyed read that normalizes
// its key first costs several times as much, and a request this one misses, whose first line of the field is
// empty, is sent the whole response, which answers it as well. Names kept as they were sent take one walk.
func sendsValidator(h *fasthttp.RequestHeader, canonical bool) bool { //nolint:revive // flag-parameter: a property of the header store
	if canonical {
		return len(h.PeekCanonical(utils.UnsafeBytes(fiber.HeaderIfNoneMatch))) > 0 ||
			len(h.PeekCanonical(utils.UnsafeBytes(fiber.HeaderIfModifiedSince))) > 0
	}
	for k, v := range h.All() {
		if name := utils.UnsafeString(k); len(v) > 0 &&
			(utils.EqualFold(name, fiber.HeaderIfNoneMatch) || utils.EqualFold(name, fiber.HeaderIfModifiedSince)) {
			return true
		}
	}
	return false
}

// changesEntry reports whether h, the header of a 304, is about the response e holds, by its entity tag, and
// carries a Cache-Control or an Expires other than the stored one.
func changesEntry(h *fasthttp.ResponseHeader, e *item) bool {
	canonical := fieldname.Canonical(h)
	weak := []byte("W/")
	etag := fieldname.First(h, fiber.HeaderETag, canonical)
	if !bytes.Equal(bytes.TrimPrefix(etag, weak), bytes.TrimPrefix(e.etag, weak)) {
		return false
	}
	// An empty line counts: it takes the place of the stored directives, and as an Expires is an expired date.
	if lines := fieldname.Lines(h, fiber.HeaderCacheControl, canonical); len(lines) > 0 && !bytes.Equal(headerlist.Join(lines), e.cacheControl) {
		return true
	}
	expires := fieldname.Lines(h, fiber.HeaderExpires, canonical)
	return len(expires) > 0 && (len(expires[0]) == 0 || !bytes.Equal(expires[0], e.expires))
}

// storableFieldLines copies the lines of each field of h a stored entry can hold, by lower-cased name:
// under DisableHeaderNormalizing one field can be written under several spellings.
func storableFieldLines(h *fasthttp.ResponseHeader) map[string][]string {
	var fields map[string][]string
	for key, value := range h.All() {
		if isIgnoredHeader(key) {
			continue
		}
		if fields == nil {
			fields = make(map[string][]string)
		}
		name := utilsstrings.ToLower(string(key))
		fields[name] = append(fields[name], string(value))
	}
	return fields
}

// keyFieldLines returns the field lines of name to key a cache entry on.
func keyFieldLines(h *fasthttp.RequestHeader, name string, normalized bool) [][]byte { //nolint:revive // flag-parameter: normalized is a property of the header store
	collectKeyField(h, name)
	return fieldname.Lines(h, name, normalized)
}

// setFieldLine writes value as the field line for name, replacing whichever
// spelling the response carries. Set is byte-exact, so it otherwise left a
// differently-spelled line and nothing reconciles two Age or two Date lines.
func setFieldLine(h *fasthttp.ResponseHeader, name string, value []byte, normalized bool) { //nolint:revive // flag-parameter: normalized is a property of the header store
	if !normalized {
		fieldname.DelOthers(h, name)
	}

	// A canonical name skips the normalizing copy, as Res.Set does.
	if fieldname.IsCanonical(name) {
		h.SetCanonical(utils.UnsafeBytes(name), value)
		return
	}
	h.SetBytesV(name, value)
}

// ignoredHeaderNames is ignoreHeaders keyed the way a field name has to be
// matched, since the spellings reaching isIgnoredHeader are the ones a handler
// chose rather than the ones fasthttp canonicalized.
var ignoredHeaderNames = func() map[string]struct{} {
	folded := make(map[string]struct{}, len(ignoreHeaders))
	for name := range ignoreHeaders {
		folded[strings.ToLower(name)] = struct{}{}
	}
	return folded
}()

// maxIgnoredHeaderLen is the longest name in ignoredHeaderNames. Anything
// longer cannot be one of them, so it never needs folding.
const maxIgnoredHeaderLen = 32

// isIgnoredHeader reports whether key names a field this cache must not carry
// between requests. Matched case-insensitively (RFC 9110 §5.1): a byte-exact
// lookup missed a handler's lower-case "cache-control" and replayed it.
func isIgnoredHeader(key []byte) bool {
	if len(key) > maxIgnoredHeaderLen {
		return false
	}

	var buf [maxIgnoredHeaderLen]byte
	lower := buf[:len(key)]
	for i := range key {
		c := key[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		lower[i] = c
	}

	_, ok := ignoredHeaderNames[string(lower)]
	return ok
}

// entryFields are the response fields an entry keeps apart from its other headers.
var entryFields = []string{
	fiber.HeaderCacheControl, fiber.HeaderContentEncoding, fiber.HeaderContentType,
	fiber.HeaderETag, fiber.HeaderExpires, fiber.HeaderVary,
}

// namesEntryField reports whether a Connection value names one of entryFields or a kept header: an entry without
// such a line would label the body wrongly, or hand it over without the restriction it was sent with.
func namesEntryField(connection string) bool {
	for name := range headerlist.All(connection) {
		if fieldname.ContainsFold(entryFields, name) || isKeptHeader(utils.UnsafeBytes(name)) {
			return true
		}
	}
	return false
}

var keptHeaderNames = func() map[string]struct{} {
	folded := make(map[string]struct{}, len(keptHeaders))
	for name := range keptHeaders {
		folded[strings.ToLower(name)] = struct{}{}
	}
	return folded
}()

// maxKeptHeaderLen is the longest name in keptHeaderNames.
const maxKeptHeaderLen = 40

func isKeptHeader(key []byte) bool {
	if len(key) > maxKeptHeaderLen {
		return false
	}

	var buf [maxKeptHeaderLen]byte
	lower := buf[:len(key)]
	for i := range key {
		c := key[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		lower[i] = c
	}

	_, ok := keptHeaderNames[string(lower)]
	return ok
}

// joinedHeader returns every field line for key, comma-joined, since a recipient
// may combine them into that form (RFC 9110 §5.2). Peek returns only the first,
// so a second "Vary:" line was cached as if it had never been sent.
func joinedHeader(h fieldname.Peeker, key string, normalized bool) []byte {
	return headerlist.Join(fieldname.Lines(h, key, normalized))
}

func parseHTTPDate(dateBytes []byte) (uint64, bool) {
	if len(dateBytes) == 0 {
		return 0, false
	}
	// utils.ParseHTTPDate matches net/http.ParseTime semantics: the fast
	// scalar path covers IMF-fixdate and, per RFC 9110 §5.6.7, the obsolete
	// RFC 850 and asctime formats are still accepted via the fallback.
	parsedDate, err := utils.ParseHTTPDate(dateBytes)
	if err != nil {
		return 0, false
	}

	return safeUnixSeconds(parsedDate), true
}

func clampDateSeconds(dateSeconds, fallback uint64) uint64 {
	const maxUnixSeconds = uint64(math.MaxInt64)
	if dateSeconds == 0 || dateSeconds > maxUnixSeconds || dateSeconds > fallback {
		return fallback
	}

	return dateSeconds
}

func safeUnixSeconds(t time.Time) uint64 {
	sec := t.Unix()
	if sec < 0 {
		return 0
	}

	return uint64(sec)
}

func secondsToTime(sec uint64) time.Time {
	var clamped int64
	if sec > uint64(math.MaxInt64) {
		clamped = math.MaxInt64
	} else {
		clamped = int64(sec)
	}

	return time.Unix(clamped, 0).UTC()
}

func secondsToDuration(sec uint64) time.Duration {
	const maxSeconds = uint64(math.MaxInt64) / uint64(time.Second)
	if sec > maxSeconds {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(sec) * time.Second
}

// maxAuthScratch bounds the framing buffer kept between requests, so one
// oversized Authorization header does not pin a large allocation for the life of
// the process.
const maxAuthScratch = 8 * 1024

// authScratchPool holds the buffer the field lines are framed into. The framing
// has to exist somewhere before it is hashed, and a fresh buffer per request put
// an allocation on the cache path for every authenticated request.
var authScratchPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 256)
		return &b
	},
}

// maxStackFraming is the framing hashed from the stack: enough for a cookie, an API key or a token.
const maxStackFraming = 256

// framedLen is the length of the lines once each is preceded by its length as a uvarint.
func framedLen(lines [][]byte) int {
	n := 0
	for _, v := range lines {
		n += (bits.Len64(uint64(len(v))|1)+6)/7 + len(v)
	}
	return n
}

// appendAuthHash appends the hex digest of a credential's field lines (Authorization, a
// credential header or a cookie), each length-prefixed so that ["ab"] and ["a","b"] do not collide.
//
// Written into the caller's buffer rather than returned as a string: the digest
// only ever becomes part of a cache key, and handing one back cost an
// allocation per authenticated request on top of the key's own.
func appendAuthHash(dst []byte, lines [][]byte) []byte {
	if framedLen(lines) <= maxStackFraming {
		var stack [maxStackFraming]byte
		framed := stack[:0]
		for _, v := range lines {
			framed = binary.AppendUvarint(framed, uint64(len(v)))
			framed = append(framed, v...)
		}
		sum := sha256.Sum256(framed)
		return hex.AppendEncode(dst, sum[:])
	}

	scratchPtr, ok := authScratchPool.Get().(*[]byte)
	if !ok || scratchPtr == nil {
		b := make([]byte, 0, 256)
		scratchPtr = &b
	}
	framed := (*scratchPtr)[:0]
	for _, v := range lines {
		framed = binary.AppendUvarint(framed, uint64(len(v)))
		framed = append(framed, v...)
	}
	sum := sha256.Sum256(framed)
	if cap(framed) <= maxAuthScratch {
		*scratchPtr = framed
		authScratchPool.Put(scratchPtr)
	}

	return hex.AppendEncode(dst, sum[:])
}

// defaultContentType is what fasthttp returns for a response whose handler has set none.
var defaultContentType = new(fasthttp.ResponseHeader).ContentType()

// sentContentType returns the Content-Type that the response of c goes out with, where method is that of the request as it came.
// fasthttp leaves its default out if it sends no body, or for a HEAD no length of one, but not the same type set by the handler: only
// the default itself is in the same place in memory each time.
func sentContentType(c fiber.Ctx, method string) []byte {
	resp := c.Response()
	contentType := resp.Header.ContentType()
	if len(contentType) == 0 || &contentType[0] != &defaultContentType[0] {
		return contentType
	}
	switch isHead := method == fiber.MethodHead; {
	case resp.StatusCode() == fiber.StatusNoContent:
		return nil
	case len(resp.Body()) > 0, isHead && resp.Header.ContentLength() != 0:
		return contentType
	case !isHead && c.Request().Header.IsHTTP11() && len(resp.Header.PeekTrailerKeys()) > 0: // after a chunked body, also an empty one
		return contentType
	default:
		return nil
	}
}
