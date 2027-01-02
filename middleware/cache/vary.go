package cache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
	"github.com/valyala/fasthttp"
)

// maxVaryHeaders caps the number of Vary headers processed to prevent DoS.
const maxVaryHeaders = 32

// maxVaryLen caps the bytes of a Vary value an entry stores. It is the decode
// limit on item.vary, the msgp tag in manager.go, which the encoder does not
// enforce: a longer value would be written to an external Storage and then
// refused on every read until the entry expired. The two must agree.
const maxVaryLen = 2048

// defaultVaryNames is the capacity parseVary starts its name slice at, sized to
// hold what a real Vary field carries without regrowing.
const defaultVaryNames = 8

func parseVary(vary string) ([]string, bool) {
	// Asked of every response, and almost none carry the field. The scan below
	// would answer the same, after allocating the slice it never fills.
	if utils.TrimSpace(vary) == "" {
		return nil, false
	}

	// Longer than an entry can hold: uncacheable, like a list past
	// maxVaryHeaders, rather than stored once and unreadable after.
	if len(vary) > maxVaryLen {
		return nil, true
	}

	// Given a capacity up front, because appending into a nil slice regrows the
	// backing array as it goes — three allocations for a three-name manifest —
	// and this runs per lookup for every entry that varies.
	//
	// A fixed size rather than one counted off the separators: counting them
	// reads the whole field, while the walk below stops at the cap. That gave a
	// long list one full pass it is about to be rejected for, which is the work
	// maxVaryHeaders exists to refuse. Real fields carry a name or three, so the
	// exact size bought one allocation over this in a case that does not arise.
	names := make([]string, 0, defaultVaryNames)
	count := 0
	for part := range headerlist.All(vary) {
		name := utilsstrings.ToLower(part)
		if name == "*" {
			return nil, true
		}

		// Protect against DoS via excessive Vary headers
		count++
		if count > maxVaryHeaders {
			// Too many Vary headers, treat as uncacheable (same as Vary: *)
			return nil, true
		}

		names = append(names, name)
	}

	if len(names) == 0 {
		return nil, false
	}

	sort.Strings(names)
	return names, false
}

// appendVaryKey appends the variant suffix — "|vary|" and the digest of the
// Vary'd request headers — to dst.
//
// Appended rather than returned as a string so the whole cache key is built in
// one buffer: returning the suffix cost an allocation for it and another for the
// concatenation, on every request whose entry varies.
func appendVaryKey(dst []byte, names []string, hdr *fasthttp.RequestHeader, normalized bool) []byte { //nolint:revive // flag-parameter: normalized is a property of the header store
	sum := sha256.New()
	// Written inline rather than through a closure: capturing lenBuf would
	// force the array to the heap, adding two allocations to every request
	// that has a Vary manifest.
	var lenBuf [binary.MaxVarintLen64]byte
	for _, name := range names {
		_, _ = sum.Write(binary.AppendUvarint(lenBuf[:0], uint64(len(name)))) //nolint:errcheck // hash.Hash.Write for std hashes never errors
		_, _ = sum.Write(utils.UnsafeBytes(name))                             //nolint:errcheck // hash.Hash.Write for std hashes never errors

		// Every field line, not just the first: the split and comma-joined forms
		// are equivalent (RFC 9110 §5.2), so a request sending X-Tenant twice
		// hashed like one sending just the first value.
		values := keyFieldLines(hdr, name, normalized)
		_, _ = sum.Write(binary.AppendUvarint(lenBuf[:0], uint64(len(values)))) //nolint:errcheck // hash.Hash.Write for std hashes never errors
		for _, v := range values {
			// Length-prefixed so the framing stays injective: without it
			// two lines "a" and "b" would hash like a single line "a\x00b".
			_, _ = sum.Write(binary.AppendUvarint(lenBuf[:0], uint64(len(v)))) //nolint:errcheck // hash.Hash.Write for std hashes never errors
			_, _ = sum.Write(v)                                                //nolint:errcheck // hash.Hash.Write for std hashes never errors
		}
	}

	var hashBytes [sha256.Size]byte
	sum.Sum(hashBytes[:0])

	dst = append(dst, "|vary|"...)
	return hex.AppendEncode(dst, hashBytes[:])
}

// varyKey returns base with the variant suffix appended, assembled in a pooled
// buffer so the result costs one allocation rather than one for the suffix and
// another for the join.
func varyKey(base string, names []string, hdr *fasthttp.RequestHeader, normalized bool) string { //nolint:revive // flag-parameter: normalized is a property of the header store
	bufPtr := acquireKeyBuffer()
	buf := (*bufPtr)[:0]
	buf = append(buf, base...)
	buf = appendVaryKey(buf, names, hdr, normalized)
	key := string(buf)
	releaseKeyBuffer(bufPtr, buf)
	return key
}

// varyHeadersChanged reports whether a request header the response varies on reads differently now
// than it did at lookup, the copy taken before the handler ran: a line or cookie an inner middleware
// added, as one deriving X-User-Id from the session cookie does, a value it rewrote, as encryptcookie
// does with the cookies it decrypts, or a header it removed.
//
// The entry is keyed by the header as the client sent it, which is all a later lookup has to select
// it by. A response built from anything else would be served to every client sending the same value,
// the first client's page to whoever sends the placeholder a middleware overwrote with its session's,
// and the cache cannot tell such a derivation from a rewrite that is a function of the value alone.
// What counts as a change is what would give the request another key, so the two are compared as the
// key is built (see cache.md).
func varyHeadersChanged(names []string, lookup, live *fasthttp.RequestHeader, normalized bool) bool { //nolint:revive // flag-parameter: normalized is a property of the header store
	var atLookup, now [len("|vary|") + 2*sha256.Size]byte
	return !bytes.Equal(appendVaryKey(atLookup[:0], names, lookup, normalized), appendVaryKey(now[:0], names, live, normalized))
}

// forwardedVary are the headers c.Host and c.Scheme read behind a trusted proxy, those that count most first.
var forwardedVary = []string{
	fiber.HeaderXForwardedHost, fiber.HeaderXForwardedProto, fiber.HeaderXForwardedProtocol,
	fiber.HeaderXForwardedSsl, fiber.HeaderXUrlScheme,
}

// forwardedVaryOf returns the ones that settle the host and the scheme of h. Any X-Forwarded-Proto that names a scheme
// outranks the rest, and nginx stores no response whose Vary is longer than 128 bytes. Without one, a missing header counts too.
func forwardedVaryOf(h *fasthttp.RequestHeader, normalized bool) []string { //nolint:revive // flag-parameter: normalized is a property of the header store
	for _, line := range fieldname.Lines(h, fiber.HeaderXForwardedProto, normalized) {
		scheme := utils.TrimSpace(headerlist.First(utils.UnsafeString(line)))
		if utils.EqualFold(scheme, "https") || utils.EqualFold(scheme, "http") {
			return forwardedVary[:2]
		}
	}
	return forwardedVary
}

// keyVaryFields returns the request headers the key splits by, leaving out Authorization, whose entries
// keep a Cache-Control of their own; with body, the fields appendBodyKey keys too.
func (cfg *Config) keyVaryFields(body bool) []string { //nolint:revive // flag-parameter: the two lists differ by the key segment it names
	names := cfg.KeyCredentialHeaders
	if cfg.usesDefaultKeyGenerator {
		names = cfg.KeyHeaders
		if len(cfg.KeyCookies) > 0 {
			names = append(slices.Clone(names), fiber.HeaderCookie)
		}
		if body {
			names = append(slices.Clone(names), fiber.HeaderContentEncoding, fiber.HeaderContentType,
				fiber.HeaderContentLanguage, fiber.HeaderContentLocation)
		}
	}
	var fields []string
	for _, name := range names {
		if !fieldname.ContainsFold(fields, name) {
			fields = append(fields, utils.CanonicalHeaderKey(name))
		}
	}
	return fields
}

func appendMissingFields(dst, list []byte, names []string) ([]byte, bool) {
	existing := utils.UnsafeString(list)
	if headerlist.Contains(existing, "*") {
		return dst, false
	}
	dst = append(dst, list...)
	added := false
	for _, name := range names {
		if headerlist.ContainsFold(existing, name) {
			continue
		}
		if len(dst) > 0 {
			dst = append(dst, ", "...)
		}
		dst = append(dst, name...)
		added = true
	}
	return dst, added
}

// extendVary sets the Vary of h to list and the names it lacks, and reports whether it lacked any.
func extendVary(h *fasthttp.ResponseHeader, list []byte, names []string, normalized bool) bool { //nolint:revive // flag-parameter: normalized is a property of the header store
	var buf [256]byte
	merged, added := appendMissingFields(buf[:0], list, names)
	if added {
		setFieldLine(h, fiber.HeaderVary, merged, normalized)
	}
	return added
}

// lookupHeaders pools the copies of the request headers a miss keeps while the handler runs.
var lookupHeaders = sync.Pool{New: func() any { return new(fasthttp.RequestHeader) }}

func acquireLookupHeader(src *fasthttp.RequestHeader) *fasthttp.RequestHeader {
	h, ok := lookupHeaders.Get().(*fasthttp.RequestHeader)
	if !ok {
		h = new(fasthttp.RequestHeader)
	}
	src.CopyTo(h)
	return h
}

func storeVaryManifest(ctx context.Context, manager *manager, manifestKey string, names []string, exp time.Duration) error {
	if len(names) == 0 {
		return nil
	}
	data := utils.UnsafeBytes(strings.Join(names, ","))
	// A lone lower-case name still views the response header, and a Storage may
	// keep the slice; the in-memory store copies on Set.
	if manager.storage != nil {
		data = utils.CopyBytes(data)
	}
	return manager.setRaw(ctx, manifestKey, data, exp)
}

//nolint:gocritic // returning explicit values keeps the signature concise while avoiding unnecessary named results
func loadVaryManifest(ctx context.Context, manager *manager, manifestKey string) ([]string, bool, error) {
	raw, err := manager.getRaw(ctx, manifestKey)
	if err != nil {
		if errors.Is(err, errCacheMiss) {
			return nil, false, nil
		}
		return nil, false, err
	}
	manifest := utils.UnsafeString(raw)
	names, hasStar := parseVary(manifest)
	if hasStar {
		return nil, false, nil
	}
	return names, len(names) > 0, nil
}
