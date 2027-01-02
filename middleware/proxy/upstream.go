package proxy

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3/internal/escapedpath"
	"github.com/gofiber/fiber/v3/internal/redact"
	"github.com/gofiber/utils/v2"
	"github.com/gofiber/utils/v2/simd"
	"github.com/valyala/fasthttp"
)

var errMalformedAddress = errors.New("malformed address")

// parseUpstream returns the parsed url.URL for raw. Hosts without an
// explicit scheme default to http:// to match the historical Balancer
// behavior where bare "host:port" entries were accepted. A parse failure is
// ErrUpstreamHostInvalid wrapping the *url.Error, without the address in it.
func parseUpstream(raw string) (*url.URL, error) {
	raw = utils.TrimSpace(raw)
	if raw == "" {
		return nil, ErrUpstreamHostInvalid
	}
	// A "://" in the path or the query, which can be the client's, ends no scheme: net/url would read the user name or
	// the host in front of it as one, and the error for a scheme quotes it.
	if scheme, _, found := strings.Cut(raw, "://"); !found || utils.IndexAny3(scheme, '/', '?', '#') >= 0 {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		// The address may hold credentials, and the default error handler answers with this text. The cause
		// can quote a part of it, as `invalid port ":s3cret"` for a password before a "/".
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			urlErr.URL, urlErr.Err = redact.Placeholder, errMalformedAddress
		}
		return nil, fmt.Errorf("%w: %w", ErrUpstreamHostInvalid, err)
	}
	if u.Opaque != "" { // "user:pass@host" with a "://" right behind it: no host, and the user for a scheme
		return nil, ErrUpstreamHostInvalid
	}
	// net/url ignores a RawPath it would not write ("/café") and writes Path again, which turns a
	// "%2F" into a separator. Escaping only the bytes a path cannot hold keeps every escape the
	// address had, and gives EscapedPath, and so String, a RawPath it writes as it is.
	if !escapedpath.RawPathValid(u.RawPath) {
		u.RawPath = escapedpath.RepairRawPath(u.RawPath, u.Path)
	}
	return u, nil
}

// escapeRawQuery percent-escapes bytes that RFC 3986 Section 3.4 does not allow
// raw in a query string (such as spaces, control bytes, non-ASCII bytes, or a
// stray "%" not followed by two hex digits) while keeping valid percent-escapes
// and valid query characters untouched.
func escapeRawQuery(raw string) string {
	const upperHex = "0123456789ABCDEF"
	var b []byte
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		valid := isValidRawQueryByte(c) || (c == '%' && i+2 < len(raw) && isHexDigit(raw[i+1]) && isHexDigit(raw[i+2]))
		if valid {
			if b != nil {
				b = append(b, c)
			}
			continue
		}
		if b == nil {
			b = make([]byte, 0, len(raw)+8)
			b = append(b, raw[:i]...)
		}
		b = append(b, '%', upperHex[c>>4], upperHex[c&0x0f])
	}
	if b == nil {
		return raw
	}
	return string(b)
}

// targetBytes are those that do not end the target in a request line (RFC 9112 Section 3.2).
var targetBytes = simd.NewByteSet(func(c byte) bool { return c > ' ' && c != 0x7f })

// escapeTarget escapes the spaces and control bytes in the path and the query of uri, which a handler can have written there
// from what c.Query returned. The rest goes on byte for byte, so that a signed URL keeps its signature.
func escapeTarget(uri *fasthttp.URI) {
	escape := func(part []byte) []byte {
		var escaped []byte
		for _, c := range part {
			if targetBytes.Contains(c) {
				escaped = append(escaped, c)
			} else {
				escaped = fmt.Appendf(escaped, "%%%02X", c)
			}
		}
		return escaped
	}
	if path := uri.PathOriginal(); utils.IndexNotIn(path, targetBytes) >= 0 {
		uri.SetPathBytes(escape(path))
	}
	// Arguments that were changed through QueryArgs are sent in place of the query, and escaped.
	if query := uri.QueryString(); utils.IndexNotIn(query, targetBytes) >= 0 && bytes.HasSuffix(uri.RequestURI(), query) {
		uri.SetQueryStringBytes(escape(query))
	}
}

// isValidRawQueryByte reports whether c is permitted raw in an RFC 3986
// Section 3.4 query (pchar / "/" / "?", excluding "%" which is checked for
// two following hex digits by escapeRawQuery).
func isValidRawQueryByte(c byte) bool {
	if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
		return true
	}
	switch c {
	case '-', '.', '_', '~', '!', '$', '&', '\'', '(', ')', '*', '+', ',', ';', '=', ':', '@', '/', '?':
		return true
	default:
		return false
	}
}

// validateUpstream parses raw, enforces the scheme allowlist, and unless
// the policy permits private addresses, resolves the hostname and
// rejects responses that include any blocked address. Rejecting on a
// single blocked answer mitigates DNS rebinding attempts in which the
// resolver returns a mix of public and private IPs. A non-nil lookups may answer for the
// hostname from a recent lookup; see validateHostForSSRF.
func validateUpstream(raw string, policy SecurityPolicy, lookups *lookupCache) (*url.URL, error) {
	return validateUpstreamBy(raw, policy, lookups, time.Time{})
}

// validateUpstreamBy is validateUpstream whose lookup ends at deadline, unless zero.
func validateUpstreamBy(raw string, policy SecurityPolicy, lookups *lookupCache, deadline time.Time) (*url.URL, error) {
	u, err := parseAllowedUpstream(raw, policy)
	if err != nil {
		return nil, err
	}
	if policy.AllowPrivateIPs {
		return u, nil
	}
	if err := validateHostBy(u.Hostname(), lookups, deadline); err != nil {
		return nil, err
	}
	return u, nil
}

// parseAllowedUpstream parses raw and enforces the scheme allowlist and
// host presence without performing any DNS resolution. url.Parse can
// leave Host set while Hostname() is empty (e.g. "http://:8080"), so the
// presence check uses Hostname. fasthttp keeps the address it dials as
// written, so the host and the port are held to the length they can have.
func parseAllowedUpstream(raw string, policy SecurityPolicy) (*url.URL, error) {
	u, err := parseUpstream(raw)
	if err != nil {
		return nil, err
	}
	if !schemeAllowed(u.Scheme, policy.AllowedSchemes) {
		return nil, fmt.Errorf("%w: %q", ErrUpstreamSchemeNotAllowed, u.Scheme)
	}
	if host := u.Hostname(); host == "" || len(host) > lookupCacheMaxHost {
		return nil, ErrUpstreamHostInvalid
	}
	if port := u.Port(); port != "" && !validPort(port) {
		return nil, ErrUpstreamHostInvalid
	}
	// net/url keeps a space in the query, which would end the target in the request line (RFC 9112 Section 3.2). The query of
	// a client has none, and goes on byte for byte: unlike escapeRawQuery, this leaves a signed URL its signature.
	u.RawQuery = strings.ReplaceAll(u.RawQuery, " ", "%20")
	return u, nil
}

// validPort reports whether port is a TCP port of at most five digits: a URL allows any number of leading zeros.
func validPort(port string) bool {
	_, err := utils.ParseUint16(port)
	return err == nil && len(port) <= len("65535")
}

// validateUpstreamForBalancer validates a statically configured Balancer
// upstream. It enforces the scheme allowlist, requires the entry to be an
// origin (the balancer dials the host and forwards the request target as
// is, so a path, userinfo, query or fragment would be dropped silently) and
// rejects IP-literal hosts in blocked ranges, but defers hostname resolution
// to the SSRF-guarded dialer (see dialGuard.dialChecked). Deferring DNS keeps
// a transient resolver failure at startup from panicking the application
// (e.g. crash loops in container orchestrators) and re-checks the resolved
// IP on every dial, which also defeats DNS-rebinding. A lone trailing slash is
// accepted.
func validateUpstreamForBalancer(raw string, policy SecurityPolicy) (*url.URL, error) {
	u, err := parseAllowedUpstream(raw, policy)
	if err != nil {
		return nil, err
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, fmt.Errorf("%w: %q", ErrUpstreamNotOrigin, raw)
	}
	if policy.AllowPrivateIPs {
		return u, nil
	}
	if ip := net.ParseIP(trimBrackets(u.Hostname())); ip != nil && isBlockedIP(ip) {
		return nil, fmt.Errorf("%w: %s", ErrUpstreamHostBlocked, ip)
	}
	return u, nil
}

// trimBrackets removes the surrounding "[" / "]" from an IPv6 literal
// (defensive — url.Hostname() typically does this already). The fiber
// utils Trim helpers only accept a single byte cutset, so we apply
// TrimLeft + TrimRight to handle the bracket pair.
func trimBrackets(host string) string {
	return utils.TrimRight(utils.TrimLeft(host, '['), ']')
}

// placeholderOrigin is the authority joinUpstreamPath parses a request target
// behind. Neither its scheme nor its host is what any request is sent to; it
// only keeps the parser from reading the target's own leading "//" as an
// authority.
const placeholderOrigin = "https://h"

// joinUpstreamPath returns a URL string formed by combining an already
// validated upstream base with the request target the proxy forwards (see
// wiretarget.Routed). The target can only ever be a path, a query and a
// fragment: crafted inputs like "//attacker.example/foo" or "@attacker"
// cannot change the host the proxy connects to, and a leading "//" stays the
// empty segment the router kept apart from "/foo" rather than being
// collapsed into a path the router never matched. By default any query on
// base is replaced by the client's query; use joinUpstreamPathWithPolicy with
// allowQueryMerge=true to prepend the base query instead.
func joinUpstreamPath(base *url.URL, requestPath string) string {
	return joinUpstreamPathWithPolicy(base, requestPath, false)
}

// joinUpstreamPathWithPolicy behaves like joinUpstreamPath, except that when
// allowQueryMerge is true any query configured on base is prepended to the
// client's query with "&". An empty requestPath returns base as is (including
// any base query).
func joinUpstreamPathWithPolicy(base *url.URL, requestPath string, allowQueryMerge bool) string { //nolint:revive // flag-parameter: allowQueryMerge is a SecurityPolicy toggle
	if base == nil {
		return ""
	}
	// Fast path: the common production case is a base with no path
	// prefix and a request path that's already in clean origin form. In
	// that case the slow path's url.Parse + URL.String() round-trip
	// produces a string identical to base.Scheme + "://" + base.Host +
	// requestPath, so build the result directly with one allocation.
	// canFastJoinPath rejects any input that could collide with the
	// security-relevant patterns the slow path handles
	// (//-authority injection, @-authority injection, :-scheme
	// injection, control bytes). Anything it rejects falls through to
	// the slow path; the FuzzJoinUpstreamPath suite guards the
	// boundary.
	if baseIsPlainOrigin(base) && canFastJoinPath(requestPath) {
		b := make([]byte, 0, len(base.Scheme)+len("://")+len(base.Host)+len(requestPath))
		b = append(b, base.Scheme...)
		b = append(b, "://"...)
		b = append(b, base.Host...)
		b = append(b, requestPath...)
		return utils.UnsafeString(b)
	}
	out := *base
	if requestPath == "" {
		return out.String()
	}
	if requestPath[0] != '/' && requestPath[0] != '?' && requestPath[0] != '#' {
		requestPath = "/" + requestPath
	}
	// Parse behind a placeholder authority, so that the target can only be a
	// path, a query and a fragment. Parsed on its own, a leading "//" would
	// be a network-path reference that moves the proxy to another host, and
	// collapsing it to one slash would forward a path the router never
	// matched: "//admin" is not "/admin" to the router, which keeps empty
	// segments, so no middleware mounted on "/admin" has run for it.
	parsed, err := url.Parse(placeholderOrigin + requestPath)
	if err != nil {
		// The target does not parse cleanly (a malformed escape, say).
		// Treat it as an opaque path, but preserve any path prefix
		// configured on the upstream base so a malformed request can't
		// silently bypass it (e.g. "http://upstream/api" + "/%zz" must stay
		// rooted at "/api").
		fallbackPath, fallbackQuery, _ := strings.Cut(requestPath, "?")
		if fallbackPath == "" || fallbackPath[0] != '/' {
			fallbackPath = "/" + fallbackPath
		}
		if fallbackQuery != "" {
			fallbackQuery = escapeRawQuery(fallbackQuery)
		}
		joinURLPath(&out, base, &url.URL{Path: fallbackPath})
		if allowQueryMerge {
			out.RawQuery = mergeUpstreamQuery(base.RawQuery, fallbackQuery)
		} else {
			out.RawQuery = fallbackQuery
		}
		out.Fragment = ""
		return out.String()
	}
	if parsed.Path != "" {
		// Preserve any path prefix configured on the upstream base (e.g.
		// "http://upstream/api" + "/foo" -> "http://upstream/api/foo")
		// rather than overwriting it with the request path alone.
		joinURLPath(&out, base, parsed)
	}
	if allowQueryMerge {
		out.RawQuery = mergeUpstreamQuery(base.RawQuery, parsed.RawQuery)
	} else {
		out.RawQuery = parsed.RawQuery
	}
	out.Fragment = parsed.Fragment
	return out.String()
}

// mergeUpstreamQuery combines the upstream base query and the client query
// using "&" (matching net/http/httputil.NewSingleHostReverseProxy).
func mergeUpstreamQuery(baseQuery, clientQuery string) string {
	if baseQuery == "" {
		return clientQuery
	}
	if clientQuery == "" {
		return baseQuery
	}
	return baseQuery + "&" + clientQuery
}

// joinURLPath sets out's Path and RawPath to base's path joined with target's, as net/http/httputil
// does: the RawPath from both EscapedPaths, since an empty RawPath stands for Path's default escaping.
func joinURLPath(out, base, target *url.URL) {
	if base.RawPath == "" && target.RawPath == "" {
		out.Path, out.RawPath = strings.TrimSuffix(base.Path, "/")+"/"+strings.TrimPrefix(target.Path, "/"), ""
		return
	}
	basePath, baseRaw := base.Path, escapedPath(base)
	// A trailing "%2F" belongs to the last segment and stays.
	if raw, ok := strings.CutSuffix(baseRaw, "/"); ok {
		basePath, baseRaw = strings.TrimSuffix(basePath, "/"), raw
	}
	out.Path = basePath + "/" + strings.TrimPrefix(target.Path, "/")
	out.RawPath = baseRaw + "/" + strings.TrimPrefix(escapedPath(target), "/")
}

// escapedPath is u.EscapedPath() without the unescape it checks RawPath with: url.Parse made sure
// RawPath decodes to Path, so only its bytes are left to check.
func escapedPath(u *url.URL) string {
	if u.RawPath != "" && escapedpath.RawPathValid(u.RawPath) {
		return u.RawPath
	}
	return u.EscapedPath()
}

// baseIsPlainOrigin reports whether base carries only a scheme + host
// — no path prefix, userinfo, query, fragment, or opaque component.
// Any of those forces the slow path because the splice cannot
// reproduce them with a simple concatenation.
func baseIsPlainOrigin(base *url.URL) bool {
	return base.Path == "" &&
		base.RawPath == "" &&
		base.User == nil &&
		base.RawQuery == "" &&
		!base.ForceQuery &&
		base.Fragment == "" &&
		base.Opaque == ""
}

// canFastJoinPath reports whether requestPath can be spliced onto an
// upstream base without going through url.Parse + URL.String.
//
// Allowed bytes match what url.URL.String() would emit unescaped:
//   - Alphanumeric and unreserved (-._~).
//   - '/' (never doubled in the path portion).
//   - '?' '#' as single separators between path / query / fragment.
//   - '%' only when followed by two valid hex digits.
//   - In the query and fragment portion: common sub-delims
//     (&=+,;!$*()'). Authority-injection markers ('@' ':') and any
//     other byte are rejected so the slow path can apply Go's stdlib
//     URL escaping rules.
//
// The FuzzJoinUpstreamPath suite covers each rejection boundary.
func canFastJoinPath(requestPath string) bool {
	if requestPath == "" || requestPath[0] != '/' {
		return false
	}
	inPath := true
	var prev byte
	for i := 0; i < len(requestPath); i++ {
		c := requestPath[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			prev = c
			continue
		}
		switch c {
		case '-', '.', '_', '~':
			// Unreserved — always safe.
		case '/':
			if inPath && prev == '/' {
				return false
			}
		case '?', '#':
			if !inPath {
				// Repeated path/query separator — let slow path handle.
				return false
			}
			if i == len(requestPath)-1 {
				// Empty query/fragment markers are not represented in the
				// slow path's output, so fall back to preserve behavior.
				return false
			}
			inPath = false
		case '%':
			if i+2 >= len(requestPath) || !isHexDigit(requestPath[i+1]) || !isHexDigit(requestPath[i+2]) {
				return false
			}
		case '&', '=', '+', ',', ';', '!', '$', '*', '(', ')', '\'':
			// Sub-delims — only safe inside query/fragment.
			if inPath {
				return false
			}
		default:
			// Everything else falls back to the slow path: authority /
			// scheme separators ('@', ':') we always refuse, plus any
			// byte (spaces, control bytes, brackets, quotes, multi-byte
			// UTF-8, etc.) that url.URL.String() would percent-encode.
			return false
		}
		prev = c
	}
	return true
}

func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}
