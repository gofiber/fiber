// The code was originally taken from https://github.com/valyala/fasthttp/pull/526.
package client

import (
	"bytes"
	"cmp"
	"hash/maphash"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3/internal/ipv6host"
	"github.com/gofiber/utils/v2"
	utilsbytes "github.com/gofiber/utils/v2/bytes"
	utilsstrings "github.com/gofiber/utils/v2/strings"
	"github.com/valyala/fasthttp"
	"golang.org/x/net/publicsuffix"
)

const (
	maxCookieJarHosts = 1024

	// maxCookiesPerHost bounds the cookies stored under one storage key.
	// Scoping path-less cookies to their default-path (RFC 6265 Section
	// 5.1.4) means one origin can mint a distinct entry per directory it
	// serves, so the per-host count needs its own ceiling — the host cap
	// alone no longer bounds the jar. RFC 6265 Section 5.3 suggests evicting
	// when a domain exceeds a limit; 64 is comfortably above what real sites
	// use.
	maxCookiesPerHost = 64

	// maxCookiesPerRequest bounds how many cookies one request may carry. The
	// per-key cap alone does not bound this: a host-only cookie and one
	// Domain= cookie per parent label are stored under different keys and all
	// domain-match the same request, so a host deep in a DNS tree can multiply
	// its allowance by its label count and inflate the Cookie header it makes
	// the client send. RFC 6265 Section 5.3 asks for at least 50 cookies per
	// domain; this sits above that floor, and the most specific cookies are
	// kept because the list is already sorted longest-path-first.
	//
	// It is applied in dumpCookiesToReq rather than in cookiesForRequest: the
	// limit is about what goes on the wire, and cookiesForRequest also backs the
	// exported Get, which promises every stored cookie matching the URI.
	maxCookiesPerRequest = 64

	// maxCookieScopeLen bounds, in bytes, the host and the default-path a cookie is stored for. Each cookie
	// holds a copy of both, and as they come from the URL, no header size limit applies to them. It is the
	// length RFC 6265bis Section 5.6 grants the Domain and Path attributes.
	maxCookieScopeLen = 1024

	// maxSecureChecks bounds the stored cookies one plain-HTTP response is compared with, which takes place
	// under the lock: a full jar four times over. A response that needs more sets no further cookies.
	maxSecureChecks = 4 * maxCookieJarHosts * maxCookiesPerHost

	// defaultCookiePathStr is the path assumed for a cookie that carries no
	// usable Path attribute and for a request with no path
	// (RFC 6265 Section 5.1.4).
	defaultCookiePathStr = "/"

	// Cookie name prefixes of RFC 6265bis Section 4.1.3, matched without regard to case.
	cookiePrefixSecure = "__Secure-"
	cookiePrefixHost   = "__Host-"
)

// defaultCookiePath is the byte form of defaultCookiePathStr. Every use is
// read-only — it is only ever compared against or copied out of — so the one
// shared backing array is safe and avoids a per-call []byte conversion, which
// escapes to the heap on this path.
var defaultCookiePath = []byte(defaultCookiePathStr)

// Replacement pair for escapePercent, hoisted so it is not rebuilt per call.
var (
	percentByte    = []byte("%")
	percentEscaped = []byte("%25")
)

var cookieJarPool = sync.Pool{
	New: func() any {
		return &CookieJar{}
	},
}

// AcquireCookieJar returns an empty CookieJar object from the pool.
func AcquireCookieJar() *CookieJar {
	jar, ok := cookieJarPool.Get().(*CookieJar)
	if !ok {
		panic(errCookieJarTypeAssertion)
	}

	return jar
}

// ReleaseCookieJar returns a CookieJar object to the pool.
func ReleaseCookieJar(c *CookieJar) {
	c.Release()
	cookieJarPool.Put(c)
}

// CookieJar manages cookie storage for the client.
// CookieJar is safe for concurrent use, except Release. Release must not run
// concurrently with other methods, and the jar must not be used after Release.
type CookieJar struct {
	// hostCookies stores wrapped cookies keyed by storage scope:
	// host-only cookies use the request host, while domain cookies use the
	// accepted Domain attribute.
	// If release logic is re-enabled for these entries, iterate as storedCookie
	// values and call fasthttp.ReleaseCookie(stored.cookie) on the wrapped cookie.
	hostCookies map[string][]storedCookie
	// hostSeq is the seq of the last write per key of hostCookies; keys leave both maps through deleteHostLocked.
	hostSeq   map[string]uint64
	lastSweep time.Time // clock reading of the last expiry sweep in ensureHostCapacityLocked
	seq       uint64
	mu        sync.Mutex
	// hadSecure is set once a Secure cookie was stored; until then a response has none to overlay.
	hadSecure bool
}

// nextSeqLocked returns the next write sequence number.
func (cj *CookieJar) nextSeqLocked() uint64 {
	cj.seq++
	return cj.seq
}

// dropCookieLocked removes the entry under key that a cookie with name and path would replace.
func (cj *CookieJar) dropCookieLocked(key string, name, path []byte) {
	cookies := cj.hostCookies[key]
	c := searchCookieByKeyAndPath(name, path, cookies)
	if c == nil {
		return
	}
	kept := cookies[:0]
	for _, v := range cookies {
		if v.cookie != c {
			kept = append(kept, v)
		}
	}
	if len(kept) == 0 {
		cj.deleteHostLocked(key)
	} else {
		clearVacated(cookies, kept)
		cj.hostCookies[key] = kept
	}
	fasthttp.ReleaseCookie(c)
}

// touchHostLocked records seq as the last write under key.
func (cj *CookieJar) touchHostLocked(key string, seq uint64) {
	if cj.hostSeq == nil {
		cj.hostSeq = make(map[string]uint64)
	}
	cj.hostSeq[key] = seq
}

// deleteHostLocked removes a storage key along with its last-write record.
func (cj *CookieJar) deleteHostLocked(key string) {
	delete(cj.hostCookies, key)
	delete(cj.hostSeq, key)
}

type storedCookie struct {
	cookie *fasthttp.Cookie
	// seq is the jar-wide sequence number of the write that last stored this
	// cookie. It picks the eviction victim in enforceHostCookieLimitLocked.
	// Refreshing it on every write is what keeps a session cookie the server
	// re-sends on each response from aging out behind a flood of one-off cookies.
	seq uint64
	// creationSeq is the jar-wide sequence number of the write that first
	// stored this cookie. RFC 6265 Section 5.4 uses creation time to break
	// equal-length path ties, and replacing a cookie preserves that time.
	creationSeq uint64
	isHostOnly  bool
}

// rewrite records write seq, which replaces the cookie, before its new value is copied in. RFC 6265 Section 5.3 evicts
// an expired cookie, so what replaces one is a new cookie.
func (sc *storedCookie) rewrite(seq uint64, isHostOnly bool, now time.Time) {
	if expire := sc.cookie.Expire(); !expire.Equal(fasthttp.CookieExpireUnlimited) && expire.Before(now) {
		sc.creationSeq = seq
	}
	sc.seq, sc.isHostOnly = seq, isHostOnly
}

type cookieDomainAcceptance struct {
	domain     string
	isHostOnly bool
	isOk       bool
}

// Get returns all cookies stored for a given URI. If there are no cookies for the
// provided host, the returned slice will be nil.
//
// A host-only cookie is returned without a Domain attribute, so it stays
// host-only when it is passed back to Set or SetByHost.
//
// The CookieJar keeps its own copies of cookies, so it is safe to release the returned
// cookies after use.
func (cj *CookieJar) Get(uri *fasthttp.URI) []*fasthttp.Cookie {
	if uri == nil {
		return nil
	}

	secure := bytes.Equal(uri.Scheme(), httpsScheme)
	return cj.getByHostAndPath(uri.Host(), uri.Path(), secure)
}

// getByHostAndPath returns cookies stored for a specific host and path.
func (cj *CookieJar) getByHostAndPath(host, path []byte, secure bool) []*fasthttp.Cookie {
	hostStr := utils.UnsafeString(host)
	return cj.cookiesForRequest(normalizeCookieHost(hostStr), path, secure)
}

// normalizeCookieHost removes an optional port, unbrackets and canonicalizes
// IPv6 literals, and folds ASCII case for cookie storage and lookup.
func normalizeCookieHost(host string) string {
	if h, _, ok := utils.SplitHostPort(host); ok {
		host = h
	} else if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
		host = host[1 : len(host)-1]
	}
	return canonicalizeIPv6Host(utilsstrings.ToLower(host))
}

// canonicalizeIPv6Host rewrites an IPv6 literal (with or without surrounding
// brackets) into RFC 5952 / WHATWG canonical form, and returns anything else
// unchanged. Non-IPv6 hosts return immediately without allocating.
func canonicalizeIPv6Host(host string) string {
	if strings.IndexByte(host, ':') < 0 {
		return host
	}
	raw := host
	if len(raw) >= 2 && raw[0] == '[' && raw[len(raw)-1] == ']' {
		raw = raw[1 : len(raw)-1]
	}
	if addr, ok := ipv6host.Parse(raw); ok {
		return ipv6host.String(addr, raw)
	}
	return host
}

// getCookiesByHost returns cookies stored for a specific host, removing any that have expired.
func (cj *CookieJar) getCookiesByHost(host string) []*fasthttp.Cookie {
	cj.mu.Lock()
	defer cj.mu.Unlock()

	now := time.Now()
	stored := cj.hostCookies[host]

	kept := stored[:0]
	for _, sc := range stored {
		c := sc.cookie
		// Remove expired cookies.
		if !c.Expire().Equal(fasthttp.CookieExpireUnlimited) && c.Expire().Before(now) {
			fasthttp.ReleaseCookie(c)
			continue
		}
		kept = append(kept, sc)
	}
	if len(kept) == 0 {
		cj.deleteHostLocked(host)
	} else {
		clearVacated(stored, kept)
		cj.hostCookies[host] = kept
	}

	out := make([]*fasthttp.Cookie, 0, len(kept))
	for _, sc := range kept {
		out = append(out, sc.cookie)
	}
	return out
}

// cookiesForRequest returns cookies that match the given host, path and security settings.
func (cj *CookieJar) cookiesForRequest(host string, path []byte, secure bool) []*fasthttp.Cookie { //nolint:revive // secure is a deliberate scheme filter, not a control-flow flag
	cj.mu.Lock()
	defer cj.mu.Unlock()

	if len(cj.hostCookies) == 0 {
		return nil
	}

	now := time.Now()
	var matched []matchedCookie
	site, siteKnown := "", false // host's registrable domain, looked up for the first parent-domain key

	for domain, cookies := range cj.hostCookies {
		if len(cookies) == 0 {
			continue
		}
		if !domainMatch(host, domain) {
			continue
		}
		if host != domain {
			if !siteKnown {
				site, siteKnown = registrableDomain(host), true
			}
			// A public suffix between host and domain makes host a site of its own.
			if site == "" || !domainMatch(domain, site) {
				continue
			}
		}

		kept := cookies[:0]
		for _, sc := range cookies {
			c := sc.cookie
			if !c.Expire().Equal(fasthttp.CookieExpireUnlimited) && c.Expire().Before(now) {
				fasthttp.ReleaseCookie(c)
				continue
			}
			kept = append(kept, sc)

			if sc.isHostOnly && host != domain {
				continue
			}
			if !pathMatch(path, c.Path()) {
				continue
			}
			if c.Secure() && !secure {
				continue
			}
			nc := fasthttp.AcquireCookie()
			nc.CopyTo(c)
			if sc.isHostOnly {
				// fasthttp.Cookie has no host-only flag: a copy keeping Domain would come back through Set for every subdomain.
				nc.SetDomain("")
			}
			matched = append(matched, matchedCookie{cookie: nc, creationSeq: sc.creationSeq})
		}
		if len(kept) == 0 {
			cj.deleteHostLocked(domain)
		} else {
			clearVacated(cookies, kept)
			cj.hostCookies[domain] = kept
		}
	}

	// RFC 6265 Section 5.4 step 2: cookies with a longer path sort first,
	// ties broken by creation order. Both halves matter — matched is assembled
	// by ranging over hostCookies, so without an explicit tiebreak two
	// equal-length paths stored under different keys (a host-only cookie and a
	// Domain= cookie of the same name) would order randomly and the value put
	// on the wire would change run to run.
	if len(matched) > 1 {
		slices.SortStableFunc(matched, func(a, b matchedCookie) int {
			if d := len(b.cookie.Path()) - len(a.cookie.Path()); d != 0 {
				return d
			}
			return cmp.Compare(a.creationSeq, b.creationSeq)
		})
	}

	if len(matched) == 0 {
		// Get documents a nil result when nothing matches, and a caller may be
		// testing for exactly that; make([]T, 0) is not nil.
		return nil
	}

	out := make([]*fasthttp.Cookie, len(matched))
	for i, m := range matched {
		out[i] = m.cookie
	}
	return out
}

// matchedCookie pairs a cookie copy with the creation sequence of the entry it
// came from, so cookiesForRequest can apply RFC 6265 Section 5.4 ordering.
type matchedCookie struct {
	cookie      *fasthttp.Cookie
	creationSeq uint64
}

// Set stores the given cookies for the specified URI host. A stored cookie is
// replaced only when it matches on both key and normalized path within the same
// storage scope; cookies sharing a key at different paths coexist, and the most
// specific one is sent first (RFC 6265 Section 5.4).
//
// A cookie with no usable Path attribute is scoped to the URI's default-path
// (RFC 6265 Section 5.1.4), the same rule applied to a Set-Cookie received for
// that URI: cookies set against "/a/b" are scoped to "/a", not to the whole
// host. Set an explicit Path on the cookie to widen it. A cookie without one is
// skipped when the default-path exceeds 1024 bytes, and every cookie is when the host does.
//
// A Max-Age on the cookie counts from this call and wins over Expires, and a
// negative one deletes the stored cookie (RFC 6265 Section 5.3). The jar keeps the
// date it stands for, so the cookies Get returns carry Expires and no Max-Age.
//
// CookieJar stores copies of the provided cookies, so they may be safely released after use.
func (cj *CookieJar) Set(uri *fasthttp.URI, cookies ...*fasthttp.Cookie) {
	if uri == nil {
		return
	}
	cj.setByHostAndPath(uri.Host(), uri.Path(), cookies...)
}

// SetByHost stores the given cookies for the specified host. A stored cookie is
// replaced only when it matches on both key and normalized path within the same
// storage scope; cookies sharing a key at different paths coexist.
//
// There is no request path to derive a default-path from, so a cookie with no
// usable Path attribute is scoped to "/". Use Set when a URI is available and
// the RFC 6265 Section 5.1.4 scoping is wanted.
//
// CookieJar stores copies of the provided cookies, so they may be safely released after use.
func (cj *CookieJar) SetByHost(host []byte, cookies ...*fasthttp.Cookie) {
	cj.setByHostAndPath(host, nil, cookies...)
}

// setByHostAndPath backs Set and SetByHost. requestPath is the path of the URI
// the cookies were set against, used to derive the default-path for cookies
// that carry no usable Path attribute; a nil requestPath yields "/".
func (cj *CookieJar) setByHostAndPath(host, requestPath []byte, cookies ...*fasthttp.Cookie) {
	hostStr := normalizeCookieHost(utils.UnsafeString(host))
	if len(hostStr) > maxCookieScopeLen {
		return
	}
	hostKey := utils.CopyString(hostStr)

	cj.mu.Lock()
	defer cj.mu.Unlock()

	if cj.hostCookies == nil {
		cj.hostCookies = make(map[string][]storedCookie)
	}

	// One scratch cookie for the whole call, used only to learn what path
	// fasthttp will actually persist. Acquired outside the loop so a caller
	// passing many cookies still pays a single pooled get.
	scratch := fasthttp.AcquireCookie()
	defer fasthttp.ReleaseCookie(scratch)

	defaultPath := defaultCookiePathFor(requestPath)

	// One clock reading for the whole call, as parseCookiesFromResp already does:
	// ensureHostCapacityLocked sweeps a full jar for expired entries once per reading.
	now := time.Now()

	for _, cookie := range cookies {
		name := cookieName(cookie)
		if len(name) == 0 {
			continue
		}

		// Fold with utilsstrings.ToLower rather than in place: the cookie
		// belongs to the caller, and the jar documents that it only stores
		// copies. ToLower returns its input unchanged when there is nothing to
		// fold, so `domain` may alias the caller's cookie buffer — every
		// retained use below copies (utils.CopyString for the map key,
		// Cookie.SetDomain for the stored value), and it must stay that way.
		domain := utilsstrings.ToLower(utils.UnsafeString(utils.TrimLeft(cookie.Domain(), '.')))
		key := hostKey
		storedDomain := hostStr
		isHostOnly := domain == ""
		if !isHostOnly {
			acceptance := acceptCookieDomain(hostStr, domain)
			if !acceptance.isOk {
				continue
			}
			isHostOnly = acceptance.isHostOnly
			if !isHostOnly {
				key = utils.CopyString(acceptance.domain)
				storedDomain = acceptance.domain
			}
		}

		// Normalize the path up front so an entry stored through this API is
		// identified — and ordered — exactly like one parsed from a response.
		// Storing "" verbatim would make searchCookieByKeyAndPath miss the
		// response-stored twin (breaking this method's documented replace
		// semantics) and would always lose the specificity sort.
		//
		// A missing Path — or one that does not begin with '/', which fasthttp's
		// ParseBytes stores verbatim — falls back to the caller's default-path,
		// matching parseCookiesFromResp (RFC 6265 Sections 5.1.4 and 5.2.4).
		rawPath := cookie.Path()
		if len(rawPath) == 0 || rawPath[0] != '/' {
			if len(defaultPath) > maxCookieScopeLen {
				continue
			}
			rawPath = defaultPath
		}

		// Search on the path the entry will actually carry, not the one the
		// caller handed us. SetPathBytes runs the value through normalizePath,
		// which percent-decodes and rewrites ';', so for a cookie built by
		// ParseBytes the two can differ. Looking up the raw form would miss the
		// entry an earlier identical call created and append a duplicate
		// instead of replacing it, consuming per-host slots until eviction drops
		// a legitimate cookie. setDefaultCookiePath applies the same
		// escape-and-verify round trip used for response-parsed cookies, so
		// both entry points agree on the stored form.
		setDefaultCookiePath(scratch, rawPath)
		lookupPath := scratch.Path()

		expire := cookie.Expire()
		if maxAge := cookie.MaxAge(); maxAge != 0 {
			expire = maxAgeExpiry(now, int64(maxAge))
		}
		if !expire.Equal(fasthttp.CookieExpireUnlimited) && !expire.After(now) {
			cj.dropCookieLocked(key, name, lookupPath)
			continue
		}
		cj.ensureHostCapacityLocked(key, now)
		hostCookies := cj.hostCookies[key]

		seq := cj.nextSeqLocked()
		cj.touchHostLocked(key, seq)
		existing := searchCookieByKeyAndPath(name, lookupPath, hostCookies)
		if existing == nil {
			existing = fasthttp.AcquireCookie()
			hostCookies = append(hostCookies, storedCookie{cookie: existing, seq: seq, creationSeq: seq, isHostOnly: isHostOnly})
		} else {
			for i := range hostCookies {
				if hostCookies[i].cookie == existing {
					hostCookies[i].rewrite(seq, isHostOnly, now)
					break
				}
			}
		}
		existing.CopyTo(cookie)
		cj.hadSecure = cj.hadSecure || cookie.Secure()
		// The date alone: a Max-Age kept beside it would start the lifetime over when Get's cookie is stored again.
		existing.SetExpire(expire)
		existing.SetMaxAge(0)
		existing.SetKeyBytes(name)
		// Store through the same setter the lookup path came out of, so the
		// entry carries exactly the bytes the next lookup will search for.
		setDefaultCookiePath(existing, lookupPath)
		existing.SetDomain(storedDomain)
		cj.hostCookies[key] = hostCookies
		cj.enforceHostCookieLimitLocked(key)
	}
}

// SetKeyValue sets a cookie for the specified host with the given key and value.
//
// This function helps prevent extra allocations by avoiding duplication of repeated cookies.
func (cj *CookieJar) SetKeyValue(host, key, value string) {
	c := fasthttp.AcquireCookie()
	defer fasthttp.ReleaseCookie(c)
	c.SetKey(key)
	c.SetValue(value)

	cj.SetByHost(utils.UnsafeBytes(host), c)
}

// SetKeyValueBytes sets a cookie for the specified host using byte slices for the key and value.
//
// This function helps prevent extra allocations by avoiding duplication of repeated cookies.
func (cj *CookieJar) SetKeyValueBytes(host string, key, value []byte) {
	c := fasthttp.AcquireCookie()
	defer fasthttp.ReleaseCookie(c)
	c.SetKeyBytes(key)
	c.SetValueBytes(value)

	cj.SetByHost(utils.UnsafeBytes(host), c)
}

// dumpCookiesToReq writes the stored cookies to the given request.
//
// cookiesForRequest returns them in RFC 6265 Section 5.4 order (longest path
// first). fasthttp keys request cookies by name and cannot represent the same
// name twice, so where several stored cookies share a name only the first —
// the most specific — is written; writing them all would let the least
// specific overwrite the most specific.
//
// A cookie the request already carries, from a Cookie header the caller set, is kept:
// what the caller wrote wins over what a server, a sibling subdomain included, stored.
func (cj *CookieJar) dumpCookiesToReq(req *fasthttp.Request) {
	uri := req.URI()
	secure := bytes.Equal(uri.Scheme(), httpsScheme)
	cookies := cj.getByHostAndPath(uri.Host(), uri.Path(), secure)

	// Bound what reaches the wire (see maxCookiesPerRequest). Truncating here
	// rather than in cookiesForRequest keeps the cap off Get, which promises
	// every stored cookie matching the URI. The list is already sorted
	// longest-path-first, so the cookies dropped are the least specific.
	writable := cookies
	if len(writable) > maxCookiesPerRequest {
		writable = writable[:maxCookiesPerRequest]
	}

	for i, cookie := range writable {
		// Linear scan rather than a set: the list is bounded by
		// maxCookiesPerRequest and is typically a handful, so this stays
		// allocation-free where a map would cost one alloc per request.
		if !containsCookieName(writable[:i], cookie.Key()) && !requestHasCookie(req, cookie.Key()) {
			req.Header.SetCookieBytesKV(cookie.Key(), cookie.Value())
		}
	}

	// Release only after the scan: ReleaseCookie resets the cookie, so
	// freeing as we go would blank the names the dedupe compares against and
	// let a less specific cookie overwrite a more specific one.
	for _, cookie := range cookies {
		fasthttp.ReleaseCookie(cookie)
	}
}

// containsCookieName reports whether any cookie in cookies carries name.
func containsCookieName(cookies []*fasthttp.Cookie, name []byte) bool {
	return cookieNamed(cookies, name) != nil
}

// cookieNamed returns the first cookie in cookies that carries name, or nil.
func cookieNamed(cookies []*fasthttp.Cookie, name []byte) *fasthttp.Cookie {
	for _, c := range cookies {
		if bytes.Equal(c.Key(), name) {
			return c
		}
	}
	return nil
}

// maxRedirectCookieNames bounds the names a chain of redirects keeps in cookieNames. A chain sets a
// handful of cookies, while a response can name as many as its header section has room for.
const maxRedirectCookieNames = 256

// cookieNames lists, each once, the names of the cookies the redirects of a chain set or expired.
type cookieNames [][]byte

// add notes a copy of name unless it is noted already. A nil list notes nothing, and neither does a
// full one. writeRedirectCookies never writes a name left out: the later hops carry the cookie the
// request carried under it, if any, even one the redirect expired, unless limitRedirectCookies drops it.
func (n *cookieNames) add(name []byte) {
	if n == nil || len(*n) >= maxRedirectCookieNames {
		return
	}
	for _, noted := range *n {
		if bytes.Equal(noted, name) {
			return
		}
	}
	*n = append(*n, bytes.Clone(name))
}

// redirectCookiesKey is the user value under which a request carries the *cookieNames of its chain.
// They ride on the request whose Cookie header they describe: a retry that copies the request as it
// was sent over it drops them with that header, and one that goes on from the hop it reached keeps both.
type redirectCookiesKey struct{}

// readRedirect stores the cookies of resp, a redirect that answered req, as parserResponseCookie
// stores those of the response a chain ends with: a user agent processes Set-Cookie in every response
// but a 1xx (RFC 6265 Section 3), and no response hook sees this one. The cookies are filed under the
// host, path and scheme of the hop that set them, and their names are noted on req for
// writeRedirectCookies.
func (cj *CookieJar) readRedirect(req *fasthttp.Request, resp *fasthttp.Response) {
	names, noted := req.UserValue(redirectCookiesKey{}).(*cookieNames)
	if !noted {
		names = &cookieNames{}
	}

	uri := req.URI()
	cj.storeCookiesFromResp(uri.Host(), uri.Path(), bytes.Equal(uri.Scheme(), httpsScheme), resp, names)

	if !noted && len(*names) > 0 {
		req.SetUserValue(redirectCookiesKey{}, names)
	}
}

// writeRedirectCookies brings the Cookie header of req, about to be sent to the URI a redirect led
// to, in line with what the redirects before it did to the jar (RFC 6265 Section 5.4): under each
// name one of them set or expired, req carries the cookie the jar sends to that URI, in place of
// one it carried under that name, or none. The cookie a redirect sets so reaches the hops the jar
// sends it to and no other, whatever host the chain started on, and the one it expires goes.
//
// A cookie the caller gave the request wins over the jar's on every hop that still carries it, as on
// the first one (dumpCookiesToReq), so no hop can replace it. Once a hop to another host has dropped
// it, the jar decides under its name as well.
//
// The cookies req was given before the first hop are left as they are under every other name:
// a chain does not pick its cookies anew for each hop. A hop carries at most maxCookiesPerRequest
// cookies of the jar all the same, as the first one does (limitRedirectCookies): caller tells the
// cookies the caller gave the request, which it keeps, from the jar's.
func (cj *CookieJar) writeRedirectCookies(req *fasthttp.Request, caller cookieCaller) {
	names, noted := req.UserValue(redirectCookiesKey{}).(*cookieNames)
	if !noted {
		return
	}

	own := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(own)
	complete := caller != nil && caller.callerCookies(own)

	uri := req.URI()
	cookies := cj.getByHostAndPath(uri.Host(), uri.Path(), bytes.Equal(uri.Scheme(), httpsScheme))
	// As in dumpCookiesToReq: the most specific cookie of a name, and no cookie past maxCookiesPerRequest.
	sent := cookies[:min(len(cookies), maxCookiesPerRequest)]
	for _, name := range *names {
		if carriesCallerCookie(req, own, name) {
			continue
		}
		if c := cookieNamed(sent, name); c != nil {
			req.Header.SetCookieBytesKV(name, c.Value())
		} else {
			req.Header.DelCookieBytes(name)
		}
	}
	if complete {
		limitRedirectCookies(req, cookies, own)
	}

	for _, c := range cookies {
		fasthttp.ReleaseCookie(c)
	}
}

// carriesCallerCookie reports whether req carries under name the cookie of the caller that own holds.
func carriesCallerCookie(req, own *fasthttp.Request, name []byte) bool {
	return requestHasCookie(own, name) && requestHasCookie(req, name) &&
		bytes.Equal(req.Header.CookieBytes(name), own.Header.CookieBytes(name))
}

// cookieCaller tells the cookies the caller gave a request from those its jar gave it.
type cookieCaller interface {
	// callerCookies sets on the header of own the cookies the caller gave the request and reports
	// whether those are all the request carries beside the jar's: false when others may have been set.
	callerCookies(own *fasthttp.Request) bool
}

// limitRedirectCookies holds req, whose Cookie header writeRedirectCookies has brought in line, to
// maxCookiesPerRequest cookies of the jar, as dumpCookiesToReq holds the first hop: the cookies the
// redirects set, of up to maxRedirectCookieNames names, were added to those req started with.
// cookies are those the jar sends to the URI of req, the most specific first. Over the limit, req
// keeps those of its cookies that come first in that order, a cookie the jar does not send there
// coming after them all. The cookies of the caller, which own holds, are kept and not counted. It is
// not run when a final request hook may have set cookies that cannot be told from the jar's.
func limitRedirectCookies(req *fasthttp.Request, cookies []*fasthttp.Cookie, own *fasthttp.Request) {
	carried := 0
	for range req.Header.Cookies() {
		carried++
	}
	if carried <= maxCookiesPerRequest {
		return
	}

	type rankedCookie struct {
		name []byte
		rank int // the place of the jar's cookie of name in cookies; past them all for one it does not send
	}
	jar := make([]rankedCookie, 0, carried)
	for name := range req.Header.Cookies() {
		if requestHasCookie(own, name) {
			continue
		}
		rank := len(cookies) + len(jar)
		for i, c := range cookies {
			if bytes.Equal(c.Key(), name) {
				rank = i
				break
			}
		}
		// A copy: deleting a cookie moves the others, names included.
		jar = append(jar, rankedCookie{name: bytes.Clone(name), rank: rank})
	}
	if len(jar) <= maxCookiesPerRequest {
		return
	}
	slices.SortStableFunc(jar, func(a, b rankedCookie) int { return cmp.Compare(a.rank, b.rank) })
	for _, c := range jar[maxCookiesPerRequest:] {
		req.Header.DelCookieBytes(c.name)
	}
}

// requestHasCookie reports whether req carries a cookie named name.
func requestHasCookie(req *fasthttp.Request, name []byte) bool {
	for key := range req.Header.Cookies() {
		if bytes.Equal(key, name) {
			return true
		}
	}
	return false
}

// cookieName is the name the jar stores c under, empty when c must be dropped (RFC 6265
// Section 5.2): fasthttp parses "=a=b" as name "" and would send it as a cookie named "a".
func cookieName(c *fasthttp.Cookie) []byte {
	return utils.TrimSpace(c.Key())
}

// defaultCookiePathFor implements the RFC 6265 Section 5.1.4 default-path
// algorithm. A cookie that arrives without a Path attribute is scoped to the
// directory of the request that set it, not to the whole host: a Set-Cookie on
// "/a/b" defaults to "/a", so the cookie is not returned for "/".
func defaultCookiePathFor(requestPath []byte) []byte {
	if len(requestPath) == 0 || requestPath[0] != '/' {
		return defaultCookiePath
	}
	i := bytes.LastIndexByte(requestPath, '/')
	if i <= 0 {
		return defaultCookiePath
	}
	return requestPath[:i]
}

// setDefaultCookiePath stores path as c's Path attribute.
//
// SetPathBytes percent-decodes the value, and the path came from URI.Path()
// already decoded once, so setting it naively decodes twice — "/a%2541b/c"
// stored "/aAb". A path holding ';' cannot round-trip and falls back to "/".
func setDefaultCookiePath(c *fasthttp.Cookie, path []byte) {
	c.SetPathBytes(escapePercent(path))
	if !bytes.Equal(c.Path(), path) {
		c.SetPathBytes(defaultCookiePath)
	}
}

// decodeCookiePath rewrites the Path attribute c was parsed with, one that holds a percent-escape, the
// way fasthttp reads the path of a request: decoded and normalized. A request path matches a cookie
// path as the two were sent (RFC 6265 Sections 5.1.4 and 5.4), and the jar is handed the request path
// in fasthttp's reading, so the attribute compares with it in that reading alone. As it was written,
// "/caf%C3%A9" never matched the request for "/caf%C3%A9/menu", whose path reads "/café/menu".
//
// An escape can stand for a ";" or a line break, which the path of a fasthttp.Cookie cannot hold.
// Such an attribute stays as it was written, as before, and its cookie is not sent to the path it
// names: stored without those bytes, it would be sent to one the server did not name.
func decodeCookiePath(c *fasthttp.Cookie) {
	uri := fasthttp.AcquireURI()
	defer fasthttp.ReleaseURI(uri)

	uri.SetPathBytes(c.Path())
	if path := uri.Path(); utils.IndexAny3(path, ';', '\r', '\n') == -1 {
		// SetPathBytes decodes once more, so a "%" the path has by now is written as its escape.
		c.SetPathBytes(escapePercent(path))
	}
}

// escapePercent returns p with every '%' rewritten as "%25", so one round of
// percent-decoding reproduces p exactly. It returns p unchanged when there is
// nothing to escape, keeping the common path allocation-free (bytes.ReplaceAll
// copies even when it replaces nothing).
func escapePercent(p []byte) []byte {
	if bytes.IndexByte(p, '%') == -1 {
		return p
	}
	return bytes.ReplaceAll(p, percentByte, percentEscaped)
}

// satisfiesNamePrefix reports whether c has the attributes its name prefix asks
// for (RFC 6265bis Section 5.7): Secure for __Secure-, and also Path=/ and no
// Domain for __Host-. It reads them as sent, before the jar fills any in.
func satisfiesNamePrefix(c *fasthttp.Cookie) bool {
	name := c.Key()
	switch {
	case utils.HasPrefixFold(name, cookiePrefixHost):
		return c.Secure() && len(c.Domain()) == 0 && bytes.Equal(c.Path(), defaultCookiePath)
	case utils.HasPrefixFold(name, cookiePrefixSecure):
		return c.Secure()
	default:
		return true
	}
}

var cookieNameSeed = maphash.MakeSeed()

// cookieNameFilter is a set of cookie names kept as hash bits: it may hold a name that was never added.
type cookieNameFilter [4]uint64

func (f *cookieNameFilter) add(name []byte) {
	h := maphash.Bytes(cookieNameSeed, name)
	f[h>>6&3] |= 1 << (h & 63)
}

func (f *cookieNameFilter) mayHold(name []byte) bool {
	h := maphash.Bytes(cookieNameSeed, name)
	return f[h>>6&3]&(1<<(h&63)) != 0
}

// secureGuard is what the cookies of a plain-HTTP response are checked against:
// the storage keys related to domain that hold a Secure cookie, and the names
// of those cookies. It is collected once per response, not per Set-Cookie line.
type secureGuard struct {
	domain string           // the domain keys were collected for
	keys   []string         // related storage keys that hold a Secure cookie
	names  cookieNameFilter // names of the Secure cookies under keys
	checks int              // stored cookies looked at for the response so far
	loaded bool
}

// covers reports whether g was collected for domain or a parent of it, whose related keys include domain's.
// An exhausted guard covers every domain, as it refuses every cookie.
func (g *secureGuard) covers(domain string) bool {
	return g.loaded && (g.exhausted() || domainMatch(domain, g.domain))
}

func (g *secureGuard) exhausted() bool {
	return g.checks > maxSecureChecks
}

// secureGuardLocked collects the guard for domain, appending its keys to keys and counting on from checks.
// Domains are compared by name alone, as in the draft: no public suffix lookup.
// The keys are taken by namesRelated, wider than domainsRelated, so that the
// guard holds every key a domain below this one is checked against.
func (cj *CookieJar) secureGuardLocked(keys []string, domain string, checks int) secureGuard {
	g := secureGuard{domain: domain, keys: keys, checks: checks, loaded: true}
	for key, cookies := range cj.hostCookies {
		if !namesRelated(domain, key) {
			continue
		}
		g.checks += len(cookies)
		held := false
		for _, sc := range cookies {
			if sc.cookie.Secure() {
				g.names.add(sc.cookie.Key())
				held = true
			}
		}
		if held {
			g.keys = append(g.keys, key)
		}
	}
	return g
}

// overlaysSecureLocked reports whether c, a cookie without Secure for domain,
// would overlay a Secure cookie the jar holds (RFC 6265bis Section 5.7): one of
// the same name, a related domain and a path that covers c's. An exhausted g reports that it would.
func (cj *CookieJar) overlaysSecureLocked(c *fasthttp.Cookie, domain string, g *secureGuard, now time.Time) bool {
	if g.exhausted() {
		return true
	}
	if !g.names.mayHold(c.Key()) {
		return false
	}
	for _, key := range g.keys {
		if !domainsRelated(domain, key) {
			continue
		}
		cookies := cj.hostCookies[key]
		g.checks += len(cookies)
		if g.exhausted() {
			return true
		}
		for _, sc := range cookies {
			held := sc.cookie
			if !held.Secure() || !bytes.Equal(held.Key(), c.Key()) || !pathMatch(c.Path(), held.Path()) {
				continue
			}
			if held.Expire().Equal(fasthttp.CookieExpireUnlimited) || !held.Expire().Before(now) {
				return true
			}
		}
	}
	return false
}

// parseCookiesFromResp parses the cookies from the response and stores them for the specified host and path.
// secure tells whether the response came over https: one that did not sets no
// Secure cookie and none that would overlay one (RFC 6265bis Section 5.7).
func (cj *CookieJar) parseCookiesFromResp(host, path []byte, secure bool, resp *fasthttp.Response) { //nolint:revive // secure is the scheme the response came over, not a control-flow flag
	cj.storeCookiesFromResp(host, path, secure, resp, nil)
}

// storeCookiesFromResp is parseCookiesFromResp for a redirect, which the requests after it go by: it
// notes in changed the names of the cookies the response set or expired. A Set-Cookie line the jar
// refuses notes none, so it changes neither the jar nor what those requests carry.
func (cj *CookieJar) storeCookiesFromResp(host, path []byte, secure bool, resp *fasthttp.Response, changed *cookieNames) { //nolint:revive // secure is the scheme the response came over, not a control-flow flag
	hostStr := normalizeCookieHost(utils.UnsafeString(host))
	if len(hostStr) > maxCookieScopeLen {
		return
	}
	hostKey := utils.CopyString(hostStr)

	cj.mu.Lock()
	defer cj.mu.Unlock()

	if cj.hostCookies == nil {
		cj.hostCookies = make(map[string][]storedCookie)
	}

	// Collected for the first cookie that needs it; the buffer keeps its keys off the heap.
	var (
		guard    secureGuard
		guardBuf [8]string
		noRoom   bool // a full jar had no key this response may evict: looked for once, not per Set-Cookie line
	)

	now := time.Now()
	defaultPath := defaultCookiePathFor(path)
	for _, value := range resp.Header.Cookies() {
		tmp := fasthttp.AcquireCookie()
		// An attribute fasthttp cannot parse is ignored (RFC 6265 Section 5.2),
		// and so is nothing else: a plain ParseBytes stops at it and loses every
		// attribute after it, Secure and Path included. A name and value that
		// will not parse leave nothing worth storing.
		if err := parseSetCookie(tmp, value); err != nil {
			fasthttp.ReleaseCookie(tmp)
			continue
		}
		tmp.SetKeyBytes(cookieName(tmp))
		if len(tmp.Key()) == 0 {
			fasthttp.ReleaseCookie(tmp)
			continue
		}
		if (tmp.Secure() && !secure) || !satisfiesNamePrefix(tmp) {
			fasthttp.ReleaseCookie(tmp)
			continue
		}
		applyMaxAge(tmp, now, value)

		// A Set-Cookie whose Path attribute is missing — or does not begin
		// with '/', which fasthttp's ParseBytes stores verbatim — is scoped to
		// the request's directory, not to the whole host
		// (RFC 6265 Sections 5.1.4 and 5.2.4). Without the second half a
		// relative "Path=admin" would be stored as-is and could never match a
		// request path, permanently occupying one of the per-host slots.
		if p := tmp.Path(); len(p) == 0 || p[0] != '/' {
			if len(defaultPath) > maxCookieScopeLen {
				fasthttp.ReleaseCookie(tmp)
				continue
			}
			setDefaultCookiePath(tmp, defaultPath)
		} else if bytes.IndexByte(p, '%') != -1 {
			decodeCookiePath(tmp)
		}

		domainBytes := utils.TrimLeft(tmp.Domain(), '.')
		utilsbytes.UnsafeToLower(domainBytes)
		key := hostKey
		isHostOnly := len(domainBytes) == 0
		if isHostOnly {
			tmp.SetDomain(hostStr)
		} else {
			domain := utils.UnsafeString(domainBytes)
			acceptance := acceptCookieDomain(hostStr, domain)
			if !acceptance.isOk {
				fasthttp.ReleaseCookie(tmp)
				continue
			}
			isHostOnly = acceptance.isHostOnly
			if isHostOnly {
				tmp.SetDomain(hostStr)
			} else {
				key = utils.CopyString(acceptance.domain)
				tmp.SetDomain(acceptance.domain)
			}
		}

		// Before the expiry check, so a plain-HTTP response cannot delete a Secure
		// cookie either. key is the cookie's domain.
		if !secure && cj.hadSecure {
			if !guard.covers(key) {
				guard = cj.secureGuardLocked(guardBuf[:0], key, guard.checks)
			}
			if cj.overlaysSecureLocked(tmp, key, &guard, now) {
				fasthttp.ReleaseCookie(tmp)
				continue
			}
		}

		// An expired cookie deletes the one it would replace and needs no room in the jar.
		if !tmp.Expire().Equal(fasthttp.CookieExpireUnlimited) && !tmp.Expire().After(now) {
			cj.dropCookieLocked(key, tmp.Key(), tmp.Path())
			changed.add(tmp.Key())
			fasthttp.ReleaseCookie(tmp)
			continue
		}
		// A plain-HTTP response makes room in a full jar only at the cost of keys without a Secure cookie.
		if noRoom && cj.hostCookies[key] == nil {
			fasthttp.ReleaseCookie(tmp)
			continue
		}
		if !cj.makeRoomForHostLocked(key, now, !secure && cj.hadSecure) {
			noRoom = true
			fasthttp.ReleaseCookie(tmp)
			continue
		}
		cookies := cj.hostCookies[key]
		seq := cj.nextSeqLocked()
		c := searchCookieByKeyAndPath(tmp.Key(), tmp.Path(), cookies)
		if c == nil {
			c = fasthttp.AcquireCookie()
			cookies = append(cookies, storedCookie{cookie: c, seq: seq, creationSeq: seq, isHostOnly: isHostOnly})
		} else {
			for i := range cookies {
				if cookies[i].cookie == c {
					cookies[i].rewrite(seq, isHostOnly, now)
					break
				}
			}
		}

		// The double quotes around a value are part of it, and fasthttp parsed the value without them.
		if quoted := quotedCookieValue(value); quoted != nil {
			tmp.SetValueBytes(quoted)
		}
		c.CopyTo(tmp)
		cj.hadSecure = cj.hadSecure || tmp.Secure()
		cj.hostCookies[key] = cookies
		cj.trimHostCookiesLocked(key, !secure)
		// A cookie the trim dropped again is no write: the key keeps the recency it had.
		if len(cookies) <= maxCookiesPerHost ||
			slices.ContainsFunc(cj.hostCookies[key], func(sc storedCookie) bool { return sc.cookie == c }) {
			cj.touchHostLocked(key, seq)
			changed.add(tmp.Key())
		}
		fasthttp.ReleaseCookie(tmp)
	}
}

// enforceHostCookieLimitLocked bounds the cookies stored under one key. It
// drops expired entries first and then the least recently written ones.
//
// Recency, not creation order, is the eviction key (RFC 6265 Section 5.3 step
// 12 asks for least-recently-used): storedCookie.seq is refreshed on every
// write, so a session cookie the server re-sends on each response survives a
// flood of one-off cookies from other directories, which is exactly the
// pressure default-path scoping creates.
func (cj *CookieJar) enforceHostCookieLimitLocked(key string) {
	cj.trimHostCookiesLocked(key, false)
}

// trimHostCookiesLocked is enforceHostCookieLimitLocked for the cookies of a response. With keepSecure, set for
// a plain-HTTP one, the cookies without Secure go before any Secure one (RFC 6265bis Section 5.7): such a
// response stores none, so recency alone would let it fill the key to push one out.
func (cj *CookieJar) trimHostCookiesLocked(key string, keepSecure bool) { //nolint:revive // keepSecure follows the scheme the response came over, not a control-flow flag
	cookies := cj.hostCookies[key]
	if len(cookies) <= maxCookiesPerHost {
		return
	}

	now := time.Now()
	kept := cookies[:0]
	for _, sc := range cookies {
		if !sc.cookie.Expire().Equal(fasthttp.CookieExpireUnlimited) && sc.cookie.Expire().Before(now) {
			fasthttp.ReleaseCookie(sc.cookie)
			continue
		}
		kept = append(kept, sc)
	}

	if overflow := len(kept) - maxCookiesPerHost; overflow > 0 {
		// Order a copy only to pick victims, so nothing else observes a reshuffle.
		victims := slices.Clone(kept)
		slices.SortFunc(victims, func(a, b storedCookie) int {
			if aSecure := a.cookie.Secure(); keepSecure && aSecure != b.cookie.Secure() {
				if aSecure {
					return 1
				}
				return -1
			}
			return cmp.Compare(a.seq, b.seq)
		})
		evicted := victims[:overflow]
		releaseStoredCookies(evicted)
		kept = slices.DeleteFunc(kept, func(sc storedCookie) bool {
			return slices.ContainsFunc(evicted, func(e storedCookie) bool { return e.cookie == sc.cookie })
		})
	}

	if len(kept) == 0 {
		cj.deleteHostLocked(key)
		return
	}
	clearVacated(cookies, kept)
	cj.hostCookies[key] = kept
}

// clearVacated zeroes the slots compaction left behind. kept aliases the front
// of original, so without this the tail still holds pointers to cookies that
// were handed back to fasthttp's pool — reachable from the jar's map, which
// keeps them alive and defeats the pool's GC handoff.
func clearVacated(original, kept []storedCookie) {
	clear(original[len(kept):])
}

// ensureHostCapacityLocked evicts expired entries once per clock reading, which no cookie stored since can add
// to as none is stored expired, and then the host written least recently, so no Set-Cookie line costs a pass over the jar.
func (cj *CookieJar) ensureHostCapacityLocked(key string, now time.Time) {
	cj.makeRoomForHostLocked(key, now, false)
}

// makeRoomForHostLocked is ensureHostCapacityLocked for the cookies of a response. With keepSecure, set for a
// plain-HTTP one, a key that holds a Secure cookie is no victim: evicting it would delete a cookie that response
// may not touch (RFC 6265bis Section 5.7). It reports whether key has room, which it lacks when every key holds one.
func (cj *CookieJar) makeRoomForHostLocked(key string, now time.Time, keepSecure bool) bool { //nolint:revive // keepSecure follows the scheme the response came over, not a control-flow flag
	if _, ok := cj.hostCookies[key]; ok || len(cj.hostCookies) < maxCookieJarHosts {
		return true
	}

	if !now.Equal(cj.lastSweep) {
		cj.lastSweep = now
		for host, cookies := range cj.hostCookies {
			kept := cookies[:0]
			for _, sc := range cookies {
				if !sc.cookie.Expire().Equal(fasthttp.CookieExpireUnlimited) && sc.cookie.Expire().Before(now) {
					fasthttp.ReleaseCookie(sc.cookie)
					continue
				}
				kept = append(kept, sc)
			}
			if len(kept) == 0 {
				cj.deleteHostLocked(host)
				continue
			}
			clearVacated(cookies, kept)
			cj.hostCookies[host] = kept
		}
		if len(cj.hostCookies) < maxCookieJarHosts {
			return true
		}
	}

	// The name only breaks ties between keys without a recorded write, independent of map order.
	var (
		evictHost string
		evictSeq  uint64
		found     bool
	)
	for host, cookies := range cj.hostCookies {
		seq := cj.hostSeq[host]
		if found && (seq > evictSeq || (seq == evictSeq && host >= evictHost)) {
			continue
		}
		// Only a key that would be the victim has its cookies looked at.
		if keepSecure && slices.ContainsFunc(cookies, func(sc storedCookie) bool { return sc.cookie.Secure() }) {
			continue
		}
		evictHost, evictSeq, found = host, seq, true
	}
	if !found {
		return false
	}
	releaseStoredCookies(cj.hostCookies[evictHost])
	cj.deleteHostLocked(evictHost)
	return true
}

// releaseStoredCookies releases pooled cookies for an evicted host entry.
func releaseStoredCookies(cookies []storedCookie) {
	for _, sc := range cookies {
		fasthttp.ReleaseCookie(sc.cookie)
	}
}

// Release releases all stored cookies. After this, the CookieJar is empty and
// must not be used again.
func (cj *CookieJar) Release() {
	// FOLLOW-UP performance optimization:
	// Currently, a race condition is found because the reset method modifies a value
	// that is not a copy but a reference. A solution would be to make a copy.
	// for _, v := range cj.hostCookies {
	//	  for _, c := range v {
	//		fasthttp.ReleaseCookie(c)
	//	  }
	// }
	cj.hostCookies = nil
	cj.hostSeq = nil
	cj.lastSweep = time.Time{}
	cj.hadSecure = false
}

// searchCookieByKeyAndPath looks up the stored cookie that a newly received
// cookie replaces. RFC 6265 Section 5.3 step 11 identifies a cookie by the
// triple (name, domain, path), and the caller has already selected the entry
// list for the domain — so the path must be *equal*, not merely path-matching.
// Using pathMatch here would let "a=2; Path=/admin" overwrite an existing
// "a=1; Path=/" instead of storing both.
func searchCookieByKeyAndPath(key, path []byte, cookies []storedCookie) *fasthttp.Cookie {
	for _, sc := range cookies {
		c := sc.cookie
		if bytes.Equal(key, c.Key()) && samePath(path, c.Path()) {
			return c
		}
	}
	return nil
}

// samePath compares two cookie paths, treating an empty path as the default
// "/" the same way pathMatch does.
func samePath(a, b []byte) bool {
	if len(a) == 0 {
		a = defaultCookiePath
	}
	if len(b) == 0 {
		b = defaultCookiePath
	}
	return bytes.Equal(a, b)
}

// pathMatch determines whether the request path matches the cookie path
// according to RFC 6265 section 5.1.4.
func pathMatch(reqPath, cookiePath []byte) bool {
	if len(reqPath) == 0 {
		reqPath = defaultCookiePath
	}
	if len(cookiePath) == 0 {
		cookiePath = defaultCookiePath
	}
	if bytes.Equal(reqPath, cookiePath) {
		return true
	}
	if !bytes.HasPrefix(reqPath, cookiePath) {
		return false
	}
	if cookiePath[len(cookiePath)-1] == '/' {
		return true
	}
	return len(reqPath) > len(cookiePath) && reqPath[len(cookiePath)] == '/'
}

// domainMatch reports whether host domain-matches the given cookie domain
// (RFC 6265 Section 5.1.3). The comparison itself is ASCII case-insensitive
// and allocation-free, but callers still normalize hosts and domains to
// lowercase: the jar's map keys and its exact-match checks (e.g. the
// host-only comparison in cookiesForRequest) rely on it.
func domainMatch(host, domain string) bool {
	if utils.EqualFold(host, domain) {
		return true
	}
	if len(host) <= len(domain) ||
		host[len(host)-len(domain)-1] != '.' ||
		!utils.HasSuffixFold(host, domain) {
		return false
	}
	// Only a host name has parent domains. ':' or '%' marks an IPv6 address, zoned ones
	// included, whose free-text zone would make "::1%.example.com" a subdomain of example.com.
	if utils.IndexAny2(host, ':', '%') != -1 {
		return false
	}
	_, isIPv4 := utils.ParseIPv4(host)
	return !isIPv4
}

// domainsRelated reports whether a domain-matches b or b domain-matches a. Only the longer can match the shorter.
func domainsRelated(a, b string) bool {
	if len(a) < len(b) {
		a, b = b, a
	}
	return domainMatch(a, b)
}

// namesRelated is domainsRelated without the exception domainMatch makes for an IP address: the names are equal
// or one ends in the other at a label boundary. Unlike domainsRelated it carries over to the names below one of
// them: what domainsRelated relates to a name below a is namesRelated to a.
func namesRelated(a, b string) bool {
	if len(a) < len(b) {
		a, b = b, a
	}
	if len(a) == len(b) {
		return utils.EqualFold(a, b)
	}
	return a[len(a)-len(b)-1] == '.' && utils.HasSuffixFold(a, b)
}

// acceptCookieDomain enforces RFC 6265 response-domain acceptance. Trailing-dot,
// exact-match public-suffix, and exact-match IP-literal Domain attributes are
// downgraded to host-only so same-host behavior is preserved without storing
// cookies under shared suffixes or allowing IP suffix matching across
// unrelated hosts.
func acceptCookieDomain(host, domain string) cookieDomainAcceptance {
	if strings.HasSuffix(domain, ".") {
		return cookieDomainAcceptance{domain: host, isHostOnly: true, isOk: true}
	}

	domain = canonicalizeIPv6Host(domain)
	if host == domain {
		if isIPLiteral(domain) || isPublicSuffixDomain(domain) {
			return cookieDomainAcceptance{domain: host, isHostOnly: true, isOk: true}
		}
		return cookieDomainAcceptance{domain: domain, isOk: true}
	}

	if isIPLiteral(host) || isIPLiteral(domain) || isPublicSuffixDomain(domain) || !domainMatch(host, domain) {
		return cookieDomainAcceptance{}
	}

	// "amazonaws.com" is no public suffix, yet "execute-api.us-east-1.amazonaws.com" below it is one.
	if site := registrableDomain(host); site == "" || !domainMatch(domain, site) {
		return cookieDomainAcceptance{}
	}

	return cookieDomainAcceptance{domain: domain, isOk: true}
}

// registrableDomain returns host's public suffix plus one label, or "" when host is a public suffix itself.
func registrableDomain(host string) string {
	site, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return ""
	}
	return site
}

func isIPLiteral(host string) bool {
	if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
		host = host[1 : len(host)-1]
	}

	// Equivalent to net.ParseIP(host) != nil: utils.ParseIPv4/ParseIPv6
	// accept the same strings once zoned addresses (which net.ParseIP
	// rejects) are screened out, without allocating on either outcome.
	if strings.IndexByte(host, '%') >= 0 {
		return false
	}
	if _, ok := utils.ParseIPv4(host); ok {
		return true
	}
	_, ok := utils.ParseIPv6(host)
	return ok
}

func isPublicSuffixDomain(domain string) bool {
	suffix, _ := publicsuffix.PublicSuffix(domain)

	return suffix == domain
}

// quotedCookieValue returns the cookie-value of the Set-Cookie line setCookie, with its double quotes,
// when it stands in them, and nil when it does not. The value is all that follows the first "=" of the
// name-value pair, less the spaces and tabs around it (RFC 6265 Section 5.2): the quotes belong to it,
// and a server that set pref="dark mode" expects that back, not pref=dark mode. Of a line fasthttp
// parsed, what stands between the quotes is the value it read.
func quotedCookieValue(setCookie []byte) []byte {
	pair, _, _ := utils.CutByte(setCookie, ';')
	_, value, found := utils.CutByte(pair, '=')
	if !found {
		return nil
	}
	value = bytes.Trim(value, " \t")
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
		return nil
	}
	return value
}

// lastMaxAge returns the Max-Age a Set-Cookie value asks for: the last
// occurrence that is an integer, since a repeated attribute is resolved by the
// last one and a value that is not an integer is ignored (RFC 6265 §5.2.2).
// The raw value has to be read because fasthttp cannot answer this — it parses
// MaxAge as 0 whether the attribute is absent, zero or negative.
func lastMaxAge(value []byte) (int64, bool) {
	_, rest, found := utils.CutByte(value, ';')
	if !found {
		return 0, false
	}

	// Parsed at 64 bits: int is 32 bits on 386 and arm, where a Max-Age past
	// two billion would fail to parse and silently downgrade a persistent
	// cookie to a session one.
	seconds, ok := int64(0), false
	for len(rest) > 0 {
		var part []byte
		part, rest, _ = utils.CutByte(rest, ';')
		name, raw, hasValue := utils.CutByte(part, '=')
		if !hasValue || !utils.EqualFold(utils.UnsafeString(utils.TrimSpace(name)), "max-age") {
			continue
		}
		if n, err := utils.ParseInt(utils.TrimSpace(raw)); err == nil {
			seconds, ok = n, true
		}
	}

	return seconds, ok
}

// applyMaxAge turns the Max-Age of a Set-Cookie value into the absolute expiry
// the jar keeps in its place. It takes precedence over Expires (RFC 6265 §5.3).
func applyMaxAge(c *fasthttp.Cookie, now time.Time, value []byte) {
	if seconds, ok := lastMaxAge(value); ok {
		c.SetExpire(maxAgeExpiry(now, seconds))
	}
	c.SetMaxAge(0)
}

// maxAgeExpiry returns when a cookie stored at now with a Max-Age of seconds
// expires: at once for zero or less (RFC 6265 §5.2.2).
func maxAgeExpiry(now time.Time, seconds int64) time.Time {
	if seconds <= 0 {
		return now.Add(-time.Second)
	}
	return now.Add(maxAgeDuration(seconds))
}

// maxAgeDuration converts Max-Age seconds to a duration, saturating at the
// longest one a time.Duration holds: a lifetime too far out to express is still
// a lifetime, not the expiry in the past that overflowing would produce.
func maxAgeDuration(seconds int64) time.Duration {
	if seconds > int64(math.MaxInt64/time.Second) {
		return math.MaxInt64
	}
	return time.Duration(seconds) * time.Second
}
