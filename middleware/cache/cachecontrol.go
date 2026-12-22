package cache

import (
	"bytes"
	"math"

	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/fiber/v3/internal/mediatype"
	"github.com/gofiber/utils/v2"
)

// hasDirective checks if a cache directive header value contains a directive (case-insensitive).
// A directive is considered matched when followed by end-of-string, ',', ' ', '\t', or '='
// per RFC 9111 §5.2. An empty directive never matches.
func hasDirective(cc, directive string) bool {
	dirLen := len(directive)
	if dirLen == 0 {
		return false
	}
	// Cheap first-byte fold filter before the full compare, the shape that
	// beat an IndexFold skip-scan for isNoCache on typical short values;
	// a rare false candidate (the fold is exact only for letters) just
	// costs one EqualFold.
	first := directive[0] | 0x20
	n := len(cc)
	for i := 0; i <= n-dirLen; i++ {
		if cc[i]|0x20 != first {
			continue
		}
		if !utils.EqualFold(cc[i:i+dirLen], directive) {
			continue
		}
		if i > 0 {
			prev := cc[i-1]
			if prev != ' ' && prev != ',' && prev != '\t' {
				continue
			}
		}
		end := i + dirLen
		if end == n {
			return true
		}
		next := cc[end]
		if next == ',' || next == ' ' || next == '\t' || next == '=' {
			return true
		}
	}
	return false
}

// maxDeltaSeconds is the greatest delta-seconds that becomes a stored lifetime:
// the ceiling of a response max-age and s-maxage. RFC 9111 Section 1.2.2
// allows 2^31 or the greatest integer that is convenient to represent; one less
// than 2^31 is used so that a lifetime still fits a storage driver that keeps
// its TTL as int32 seconds. Age is only subtracted from a lifetime and is not
// capped, so one above the ceiling leaves nothing of a lifetime cut to it.
// Request directives are only compared and keep the value they were sent with.
const maxDeltaSeconds = uint64(math.MaxInt32)

// parseUintDirective reads a delta-seconds. One too large to parse counts as
// math.MaxUint64, so a larger value never ends up smaller than a smaller one.
func parseUintDirective(val []byte) (uint64, bool) {
	if len(val) == 0 {
		return 0, false
	}
	// uint64 on every platform: fasthttp.ParseUint stops at math.MaxInt, which is 2^31-1 on 386.
	parsed, err := utils.ParseUint(val)
	if err != nil {
		if len(bytes.TrimLeft(val, "0123456789")) != 0 {
			return 0, false
		}
		return math.MaxUint64, true
	}
	return parsed, true
}

func parseCacheControlDirectives(cc []byte, fn func(key, value []byte)) {
	for start := 0; start < len(cc); {
		// Skip empty elements and leading OWS without invoking the scanner for
		// every separator. Only SP and HTAB are OWS (RFC 9110 Section 5.6.3).
		for start < len(cc) && (cc[start] == ' ' || cc[start] == '\t' || cc[start] == ',') {
			start++
		}
		if start >= len(cc) {
			break
		}
		// A directive value may be a quoted-string (RFC 9111 §5.2), and a comma
		// inside one is data rather than the end of the directive. Scanning past
		// it read the tokens in an extension value as directives of their own,
		// so `ext="a, public, b"` said public and authorized sharing.
		// Unterminated quotes swallow the rest of the field, which is the safe
		// way round: what follows is read as one value rather than as directives
		// a sender never separated.
		var part []byte
		part, start = headerlist.NextQuoted(cc, start)
		part = headerlist.TrimOWS(part)

		// A directive without "=" reports a nil value, one with an empty
		// argument an empty value.
		key, value, hasValue := utils.CutByte(part, '=')
		if hasValue {
			value = headerlist.TrimOWS(value)
			// Handle quoted-string values per RFC 9111 Section 5.2
			if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
				value, _ = mediatype.Unescape(value[1 : len(value)-1])
			}
		}

		fn(headerlist.TrimOWS(key), value)
	}
}

type responseCacheControl struct {
	maxAge          uint64
	sMaxAge         uint64
	maxAgeSet       bool
	sMaxAgeSet      bool
	hasNoCache      bool
	hasNoStore      bool
	hasPrivate      bool
	hasPublic       bool
	mustRevalidate  bool
	proxyRevalidate bool
}

func parseResponseCacheControl(cc []byte) responseCacheControl {
	parsed := responseCacheControl{}
	parseCacheControlDirectives(cc, func(key, value []byte) {
		switch {
		case utils.EqualFold(utils.UnsafeString(key), noStore):
			parsed.hasNoStore = true
		case utils.EqualFold(utils.UnsafeString(key), noCache):
			parsed.hasNoCache = true
		case utils.EqualFold(utils.UnsafeString(key), privateDirective):
			parsed.hasPrivate = true
		case utils.EqualFold(utils.UnsafeString(key), "public"):
			parsed.hasPublic = true
		case utils.EqualFold(utils.UnsafeString(key), "max-age"):
			// RFC 9111 §4.2.1 allows the first occurrence or a stale response; the smallest
			// valid value is never longer than the first. An invalid value is ignored.
			if v, ok := parseUintDirective(value); ok {
				v = min(v, maxDeltaSeconds)
				if parsed.maxAgeSet {
					v = min(v, parsed.maxAge)
				}
				parsed.maxAgeSet = true
				parsed.maxAge = v
			}
		case utils.EqualFold(utils.UnsafeString(key), "s-maxage"):
			// Same rule as max-age: keep the smallest valid occurrence.
			if v, ok := parseUintDirective(value); ok {
				v = min(v, maxDeltaSeconds)
				if parsed.sMaxAgeSet {
					v = min(v, parsed.sMaxAge)
				}
				parsed.sMaxAgeSet = true
				parsed.sMaxAge = v
			}
		case utils.EqualFold(utils.UnsafeString(key), "must-revalidate"):
			parsed.mustRevalidate = true
		case utils.EqualFold(utils.UnsafeString(key), "proxy-revalidate"):
			parsed.proxyRevalidate = true
		default:
			// ignore unknown directives
		}
	})
	return parsed
}

func parseRequestCacheControl(cc []byte) requestCacheDirectives {
	directives := requestCacheDirectives{}
	parseCacheControlDirectives(cc, func(key, value []byte) {
		switch {
		case utils.EqualFold(utils.UnsafeString(key), noStore):
			directives.noStore = true
		case utils.EqualFold(utils.UnsafeString(key), noCache):
			directives.noCache = true
		case utils.EqualFold(utils.UnsafeString(key), "only-if-cached"):
			directives.onlyIfCached = true
		case utils.EqualFold(utils.UnsafeString(key), "max-age"):
			if sec, ok := parseUintDirective(value); ok {
				directives.maxAgeSet = true
				directives.maxAge = sec
			}
		case utils.EqualFold(utils.UnsafeString(key), "max-stale"):
			// Only a bare max-stale (no "=") accepts any staleness (RFC 9111 Section 5.2.1.2);
			// an empty or non-numeric argument is invalid and ignored.
			if value == nil {
				directives.maxStaleSet = true
				directives.maxStaleAny = true
			} else if sec, ok := parseUintDirective(value); ok {
				directives.maxStaleSet = true
				directives.maxStaleAny = false
				directives.maxStale = sec
			}
		case utils.EqualFold(utils.UnsafeString(key), "min-fresh"):
			if sec, ok := parseUintDirective(value); ok {
				directives.minFreshSet = true
				directives.minFresh = sec
			}
		default:
			// ignore unknown directives
		}
	})
	return directives
}

func allowsSharedCacheDirectives(cc responseCacheControl) bool {
	if cc.hasPrivate {
		return false
	}
	// The three directives RFC 9111 Section 3.5 names. proxy-revalidate is not one of them: it says what a
	// shared cache does with a stale response, and on its own does not make one cacheable (Section 5.2.2.8).
	if cc.hasPublic || cc.sMaxAgeSet || cc.mustRevalidate {
		return true
	}

	// RFC 9111 §4.2.2 permits Expires as an absolute expiry for cacheable responses, but for
	// authenticated requests §3.6 requires an explicit shared-cache directive. Therefore,
	// an Expires header alone MUST NOT allow sharing when Authorization is present.
	return false
}

// allowsSharedCacheStorage reports whether a response says outright that a
// shared cache may hold it. Stricter than allowsSharedCacheDirectives, which
// accepts must-revalidate on a bargain this middleware never keeps.
func allowsSharedCacheStorage(cc responseCacheControl) bool {
	// The store path rejects private long before the cookie gate; this arm just
	// keeps the predicate self-contained.
	if cc.hasPrivate {
		return false
	}
	return cc.hasPublic || cc.sMaxAgeSet
}
