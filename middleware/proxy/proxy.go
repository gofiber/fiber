package proxy

import (
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/errorreplay"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/headerlookup"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// segmentsAsRouted reports whether a forwarding handler may hand target on
// under policy: wiretarget.SegmentsAsRouted, with escaped slashes and empty
// segments let through when policy.AllowAmbiguousSlashes is set and path
// parameters when policy.AllowPathParameters is.
func segmentsAsRouted(target string, policy SecurityPolicy) bool {
	var allow wiretarget.Allowance
	if policy.AllowAmbiguousSlashes {
		allow |= wiretarget.AllowSlashes
	}
	if policy.AllowPathParameters {
		allow |= wiretarget.AllowParameters
	}
	return wiretarget.SegmentsAsRouted(target, allow)
}

// ambiguousDotSegment reports whether the path of u, as it is sent, holds a dot segment that a servlet container
// resolves into another path than the router: a "." or ".." segment that carries parameters
// (wiretarget.HasDotSegmentParameters), or a ".." after an empty segment or one of parameters alone
// (wiretarget.HasDotSegmentAfterEmptySegment). Do and Forward refuse it in the address they are given and
// DoRedirects in every redirect target, whoever wrote the address.
//
// EscapedPath, the path as it is sent, is only spelled out for a path that can hold one. A dot, raw or escaped, is a
// dot in Path, which has the escapes decoded, so the first kind holds ".;" there and the second "..". Path also holds
// every "/" and ";" of the path as sent, and the escaped ones besides, so the empty segment or the one of parameters
// alone before such a ".." opens with a "//" or a "/;" there: u has a host, so its path begins with a slash. A path
// with no dot at all, as most are, is left after one scan for the byte, and the rest are searched from their first
// dot; one with a ".." but no "//" or "/;", as a client that does not resolve dot segments sends, after two more.
func ambiguousDotSegment(u *url.URL) bool {
	dot := strings.IndexByte(u.Path, '.')
	if dot < 0 {
		return false
	}
	rest := u.Path[dot:]
	parameters := strings.IndexByte(rest, ';') >= 0 && strings.Contains(rest, ".;")
	climbs := strings.Contains(rest, "..") && (strings.Contains(u.Path, "//") || strings.Contains(u.Path, "/;"))
	if !parameters && !climbs {
		return false
	}
	path := escapedPath(u)
	return (parameters && wiretarget.HasDotSegmentParameters(path)) ||
		(climbs && wiretarget.HasDotSegmentAfterEmptySegment(path))
}

// forwardWithRealIP is what Forward, DomainForward and BalancerForward share:
// the request goes to addr under policy, carrying this hop's X-Real-IP. The
// address is read from the request as received and written once the client's
// Connection listing has been applied to it, which is the order RFC 9110
// §7.6.1 gives an intermediary: the received message loses the fields it
// lists, then this hop adds its own. The policy is the caller's snapshot, so
// the target it checked and the dispatch are judged by the same one.
func forwardWithRealIP(c fiber.Ctx, addr string, policy SecurityPolicy, clients ...*fasthttp.Client) error {
	var scratch [realIPScratch]byte
	ip := realIP(c, scratch[:0])
	return doActionWithPolicy(c, addr, policy, ip, func(cli *fasthttp.Client, req *fasthttp.Request, resp *fasthttp.Response, _ *url.URL) error {
		return cli.Do(req, resp)
	}, clients...)
}

// Forward performs the given http request and fills the given http response.
// This method will return a fiber.Handler
//
// SSRF note: Forward validates the upstream host against the active
// SecurityPolicy up front and, when AllowPrivateIPs is false, re-validates
// the resolved IP at dial time via the guard installed on the dispatching
// client, so a rebinding-capable resolver cannot swap a public answer for
// a private one between validation and connection. The policy is read on
// every request, so keep it installed while the handler serves.
//
// Path note: addr is sent as given, as Do sends it, and Forward returns
// fiber.ErrBadRequest for an addr whose path Do refuses.
//
// The default client gives each request 30 seconds for the whole exchange and
// takes at most 100 MiB of a response; WithClient replaces both bounds. A client
// of your own that streams response bodies is held to its MaxResponseBodySize as
// well, which fasthttp does not do for a stream.
func Forward(addr string, clients ...*fasthttp.Client) fiber.Handler {
	return func(c fiber.Ctx) error {
		// See Balancer: a refused request is not forwarded.
		if errorreplay.Active(c.RequestCtx()) {
			return c.Next()
		}
		return forwardWithRealIP(c, addr, currentSecurityPolicy(), clients...)
	}
}

// Do performs the given http request and fills the given http response.
// This method can be used within a fiber.Handler
//
// SSRF note: the upstream host is validated against the active
// SecurityPolicy before the request is sent, and when AllowPrivateIPs is
// false the resolved IP is re-validated at dial time by the guard
// installed on the dispatching *fasthttp.Client. The connection therefore
// targets exactly the address that passed the blocklist, so a
// rebinding-capable resolver cannot slip a private IP past the check.
//
// The guard is installed via the client's ConfigureClient hook, which only
// affects HostClients created after installation. The default client and
// WithClient clients are guarded before first use; a client supplied as a
// per-call variadic override is guarded on first use, so a host it had
// already dialed keeps a cached, pre-guard HostClient. For a full guarantee
// with a custom client, register it via WithClient (or pass a dedicated,
// unused client) before first use.
//
// Path note: the path of addr is sent as given, every escape kept, so a
// handler that builds addr from the request checks that path first, or uses
// BalancerForward or DomainForward, which forward the path the router matched
// and refuse a spelling an upstream could read as another path. Do refuses,
// with fiber.ErrBadRequest, the dot segments a servlet container can resolve
// into another path than the router: a "." or ".." segment that carries
// parameters, such as "..;x" or "%2e%2e;x", and a ".." anywhere after an empty
// segment or one of parameters alone, such as "//.." or "/;x/..", which takes
// in a ".." that does not climb past that segment, as in "/a//b/c/../d", too. The
// container strips the parameters and merges the empty segment before it
// resolves dot segments, so "/public/..;/admin" and "/public//../admin",
// matched by a route on "/public", would reach "/admin" there. A parameter on
// a name ("/admin;x"), "%2F", "//" and a backslash are otherwise sent as
// given. DoTimeout and DoDeadline judge the path of addr the same way, and
// DoRedirects that of every redirect target too (see DoRedirects).
//
// A client passed per call that had already reached the upstream before Do
// was given it keeps the host client it made then, and that one normalizes
// the path unless the client was created with DisablePathNormalizing: it
// decodes "%2F" and "%3B", merges "//" and resolves dot segments on the way
// out, so "/public/..%2Fadmin/secret" would leave it as "/admin/secret" and
// "/public/..%3B/admin/secret" as "/public/..;/admin/secret". Register
// such a client with WithClient before it serves requests, or hand Do a
// client used for nothing else.
//
// The request reaches the upstream as HTTP/1.1. As with Forward, the default
// client bounds the exchange at 30 seconds and the response at 100 MiB, buffered
// or streamed; DoTimeout and DoDeadline set the bound of their own request.
func Do(c fiber.Ctx, addr string, clients ...*fasthttp.Client) error {
	return doAction(c, addr, func(cli *fasthttp.Client, req *fasthttp.Request, resp *fasthttp.Response, _ *url.URL) error {
		return cli.Do(req, resp)
	}, clients...)
}

// DoRedirects performs the given http request and fills the given http response, following up to maxRedirectsCount redirects.
// When the redirect count exceeds maxRedirectsCount, ErrTooManyRedirects is returned.
// An error while following the chain resets the response, so no upstream answer goes out with it.
// The response the chain ends with also gets the bare no-store, private and no-cache and the Vary names of the redirects followed,
// and loses Access-Control-Allow-Credentials unless each of them sent it for the same origin.
// This method can be used within a fiber.Handler
//
// Each redirect target is re-validated against the active SecurityPolicy.
// Unless AllowHTTPSDowngrade is enabled, redirects from an HTTPS origin
// to a plaintext HTTP target are rejected with ErrRedirectDowngrade.
//
// When a redirect changes the origin (scheme, host or port), Authorization, Proxy-Authorization,
// Proxy-Authenticate, WWW-Authenticate, Cookie and Cookie2 are dropped from that hop on. Other headers,
// such as an X-Api-Key, are forwarded unless named in SecurityPolicy.RedirectSensitiveHeaders.
//
// SSRF note: every hop's host is validated against the policy, and when
// AllowPrivateIPs is false each dial is re-validated by the guard on the
// dispatching client — so per-hop redirects (including cross-host ones)
// cannot be rebound to a private IP between validation and connection.
//
// Path note: a redirect to a path holding a dot segment Do refuses, such as
// "/public/..;/admin" or "/public//%2e%2e/admin", is not followed: the
// Location is the upstream's, so DoRedirects returns fiber.ErrBadGateway for
// it, where Do returns fiber.ErrBadRequest for the same spelling in addr (see
// Do). The raw dot segments of a Location are resolved first, as RFC 3986 has
// it, so "/public//../admin" is followed as "/public/admin".
func DoRedirects(c fiber.Ctx, addr string, maxRedirectsCount int, clients ...*fasthttp.Client) error {
	policy := currentSecurityPolicy()
	var carried hopCaching
	err := doActionWithPolicy(c, addr, policy, nil, func(cli *fasthttp.Client, req *fasthttp.Request, resp *fasthttp.Response, u *url.URL) error {
		err := followRedirects(cli, req, resp, maxRedirectsCount, u, policy, &carried)
		if err != nil {
			// resp holds the hop the loop stopped at, unstripped: none of it is the client's.
			resetUpstreamResponse(resp)
		}
		return err
	}, clients...)
	if err == nil {
		// Once the upstream's hop-by-hop fields are gone: the strip would take a field it listed in Connection.
		carried.apply(&c.Response().Header)
	}
	return err
}

// DoDeadline performs the given request and waits for response until the given deadline.
// This method can be used within a fiber.Handler
//
// SSRF note: same protection as Do — up-front host validation plus the
// dial-time validated-IP guard when AllowPrivateIPs is false. The deadline bounds its lookup too, which then fails with fasthttp.ErrTimeout.
func DoDeadline(c fiber.Ctx, addr string, deadline time.Time, clients ...*fasthttp.Client) error {
	send := func(cli *fasthttp.Client, req *fasthttp.Request, resp *fasthttp.Response, _ *url.URL) error {
		return cli.DoDeadline(req, resp, deadline)
	}
	return doActionBy(c, addr, currentSecurityPolicy(), nil, deadline, send, clients...)
}

// DoTimeout performs the given request and waits for response during the given timeout duration.
// This method can be used within a fiber.Handler
//
// SSRF note: same protection as Do — up-front host validation plus the
// dial-time validated-IP guard when AllowPrivateIPs is false. The timeout bounds its lookup too, which then fails with fasthttp.ErrTimeout.
func DoTimeout(c fiber.Ctx, addr string, timeout time.Duration, clients ...*fasthttp.Client) error {
	return DoDeadline(c, addr, time.Now().Add(timeout), clients...)
}

// doActionFunc is the per-method callback driven by doActionWithPolicy.
// Receivers are handed the validated *url.URL alongside the request so
// they can avoid re-parsing or re-validating the upstream addr.
type doActionFunc func(cli *fasthttp.Client, req *fasthttp.Request, resp *fasthttp.Response, u *url.URL) error

func doAction(
	c fiber.Ctx,
	addr string,
	action doActionFunc,
	clients ...*fasthttp.Client,
) error {
	return doActionWithPolicy(c, addr, currentSecurityPolicy(), nil, action, clients...)
}

// doActionWithPolicy writes ip, unless nil, as X-Real-IP once the hop-by-hop fields are gone.
func doActionWithPolicy(
	c fiber.Ctx,
	addr string,
	policy SecurityPolicy,
	ip []byte,
	action doActionFunc,
	clients ...*fasthttp.Client,
) error {
	return doActionBy(c, addr, policy, ip, time.Time{}, action, clients...)
}

// doActionBy is doActionWithPolicy whose up-front lookup ends at deadline, unless zero.
func doActionBy(
	c fiber.Ctx,
	addr string,
	policy SecurityPolicy,
	ip []byte,
	deadline time.Time,
	action doActionFunc,
	clients ...*fasthttp.Client,
) error {
	globalClient := sharedClient.Load()

	cli, err := selectClient(globalClient, clients...)
	if err != nil {
		return err
	}

	// The global client (default or WithClient) is guarded at registration,
	// so only a per-call variadic override needs guarding here. Skipping the
	// global client keeps the common request path free of the guard lock.
	// The guard re-validates the resolved IP at dial time; the
	// validateUpstream call below is only the up-front host check.
	if len(clients) != 0 {
		ensureClientGuarded(cli)
	}

	// Clone addr once at the parse boundary instead of cloning u.Scheme
	// and u.String() individually after the fact. url.Parse fills u's
	// field slices (Scheme/Host/Path/...) with substrings of the input,
	// so if addr is itself a slice of the request buffer (e.g. a caller
	// derived it from c.OriginalURL()), every field in u aliases the
	// same backing array — and SetRequestURI below will overwrite it
	// mid-request. Decoupling u from the request buffer with one clone
	// here covers SetRequestURI/SetSchemeBytes and also the action
	// callback in followRedirects, which inspects u.Host after the
	// SetRequestURI write.
	addrCopy := utils.CopyString(addr)
	u, err := validateUpstreamBy(addrCopy, policy, lookupsFor(cli), deadline)
	if err != nil {
		return err
	}
	// A dot segment a servlet container resolves into another path, such as "..;" or "//..", is one no name needs:
	// refused in any address, as the routed helpers never forward one.
	if ambiguousDotSegment(u) {
		return fiber.ErrBadRequest
	}

	req := c.Request()
	res := c.Response()
	normalized := headerlookup.Canonical(c)
	originalURL := utils.CopyString(c.OriginalURL())
	// fasthttp rewrote the Host header to the upstream's; put the client's back for later middleware.
	originalHost := utils.CopyBytes(req.Header.Host())
	// The URI goes back as it is now: parsed from the line again, it would lose what a handler set in the query.
	originalURI := wiretarget.SaveURI(c.RequestCtx())
	defer func() {
		req.Header.SetHostBytes(originalHost)
		wiretarget.RestoreURI(c.RequestCtx(), originalURL, originalURI)
	}()

	// The request is rewritten for the upstream from here on: a value a handler read before keeps its bytes.
	fieldname.Detach(&req.Header)
	req.SetRequestURI(u.String())
	// SetScheme takes the string directly (fasthttp appends its bytes),
	// avoiding the per-request []byte(u.Scheme) allocation. Re-applying
	// the scheme is required because SetRequestURI keeps the previous
	// scheme when req.isTLS is set — see
	// https://github.com/gofiber/fiber/issues/1762.
	req.URI().SetScheme(u.Scheme)

	// Whatever the policy: the section is not forwarded, and no header is read under a name it holds.
	if !fieldname.DropTrailers(&req.Header) {
		return fiber.ErrRequestHeaderFieldsTooLarge
	}
	if err := screenFieldNames(&req.Header, ip != nil); err != nil {
		return err
	}
	last, restore, hopErr := lastHop(c, req, normalized)
	if last {
		return hopErr
	}
	if restore != nil {
		defer restore()
	}
	if restoreRange := dropDatedRange(c, req, normalized); restoreRange != nil {
		defer restoreRange()
	}
	if restoreEarly := markEarly(c, req, normalized); restoreEarly != nil {
		defer restoreEarly()
	}
	if !policy.KeepHopByHopHeaders && !stripHopByHopRequestHeaders(req, normalized) {
		return fiber.ErrRequestHeaderFieldsTooLarge
	}
	if ip != nil && !setRealIP(c, ip) {
		return fiber.ErrRequestHeaderFieldsTooLarge
	}
	if !keepForwardingOrder(req) {
		return fiber.ErrRequestHeaderFieldsTooLarge
	}
	if !sendable(c) {
		return fiber.ErrBadRequest
	}
	// The upstream connection speaks HTTP/1.1: reset a protocol token
	// inherited from the inbound request (e.g. "HTTP/2" propagated by the
	// net/http adaptor) so the serialized request line stays valid, and put it
	// back for later middleware, as the URI and the Host.
	if !req.Header.IsHTTP11() {
		defer req.Header.SetProtocolBytes(utils.CopyBytes(req.Header.Protocol()))
		req.Header.SetProtocol("HTTP/1.1")
	}
	// The default client bounds the request as a whole, connect and body included,
	// unless the request has a bound of its own: DoTimeout and DoDeadline set theirs
	// over this one, and a redirect hop takes the request's along.
	if cli == defaultClient && req.GetTimeOut() == 0 {
		req.SetTimeout(time.Duration(defaultRequestTimeout.Load()))
		defer req.SetTimeout(0)
	}
	// fasthttp derives Authorization from the user info of the address, as net/http does, only when the request
	// has none: take that off again, and only that. Taken after the strip, so a field it removed stays removed.
	if u.User != nil && len(req.Header.Peek(fiber.HeaderAuthorization)) == 0 {
		defer req.Header.Del(fiber.HeaderAuthorization)
	}
	// fasthttp gives a request without a User-Agent the client's Name, or "fasthttp" unless the client turns that
	// off, and ConfigureClient can name a host client the Client does not: take it off again, so that a later hop
	// and the middleware after this one see the request as received. Taken after the strip too, so a field it
	// removed stays removed.
	if len(req.Header.UserAgent()) == 0 {
		defer req.Header.Del(fiber.HeaderUserAgent)
	}
	// A client that streams response bodies hands the upstream's trailer section to the response after
	// the action returned: such a response is read into one of the proxy's own, see upstreamResponse.
	upstream := upstreamResponse(streamsResponses(cli), res)
	// Read before the action: the client and whatever is in front of it go by the method the proxy was handed,
	// and a redirect may send a hop with another one.
	connect := req.Header.IsConnect()
	// The time the exchange has, for a body the server streams and for one the proxy does: what DoTimeout or
	// DoDeadline allow, or else the request's own bound, the default client's unless the caller set one. A client
	// of the caller's with neither gives the exchange no bound, whatever its read and write timeouts.
	bound := req.GetTimeOut()
	if !deadline.IsZero() {
		bound = time.Until(deadline)
	}
	hold := holdUpload(c.RequestCtx(), bound)
	defer hold.end()
	sent := sendUpload(req, func() error { return action(cli, req, upstream, u) })
	hold.release()
	return adoptUpstreamResponse(c.RequestCtx(), upstream, hideAddresses(sent), connect, policy, cli.MaxResponseBodySize, bound)
}

// forwardRouted forwards the routed path to base for DomainForward and BalancerForward. A path
// an upstream could read as another (wiretarget.SegmentsAsRouted) is a 400 unless the policy
// allows that spelling (AllowAmbiguousSlashes, AllowPathParameters). So is one the target could only
// spell as another path (wiretarget.RoutedAsMatched), whatever the policy.
func forwardRouted(c fiber.Ctx, base *url.URL, clients ...*fasthttp.Client) error {
	target, ok := wiretarget.RoutedAsMatched(c)
	active := currentSecurityPolicy()
	if !ok || !segmentsAsRouted(target, active) {
		return fiber.ErrBadRequest
	}
	return forwardWithRealIP(c, joinUpstreamPathWithPolicy(base, target, active.AllowQueryMerge), active, clients...)
}

// urlRoundrobin is the *url.URL-typed equivalent of the legacy
// string-based round-robin. Storing parsed URLs lets BalancerForward
// skip per-request url.Parse on its configured upstream list.
type urlRoundrobin struct {
	pool []*url.URL

	next atomic.Uint64
}

// get picks the next upstream with one Add. The counter wraps after 2^64 picks, where the cycle
// takes one uneven step.
func (r *urlRoundrobin) get() *url.URL {
	return r.pool[(r.next.Add(1)-1)%uint64(len(r.pool))]
}

// BalancerForward Forward performs the given http request with round robin algorithm to server and fills the given http response.
// This method will return a fiber.Handler.
//
// As with DomainForward, every server is parsed and policy-checked at
// handler construction. A misconfigured entry panics at startup.
//
// SSRF note: despite the name, this helper dispatches through the
// shared/user-supplied client rather than a Balancer HostClient, but it
// gets the same protection as Do — up-front host validation plus the
// dial-time validated-IP guard on the dispatching client when
// AllowPrivateIPs is false.
func BalancerForward(servers []string, clients ...*fasthttp.Client) fiber.Handler {
	if len(servers) == 0 {
		panic("Servers cannot be empty")
	}
	policy := currentSecurityPolicy()
	bases := make([]*url.URL, len(servers))
	for i, s := range servers {
		base, err := validateUpstream(s, policy, nil)
		if err != nil {
			panic(err)
		}
		if base.RawQuery != "" {
			base.RawQuery = escapeRawQuery(base.RawQuery)
		}
		bases[i] = base
	}
	r := &urlRoundrobin{pool: bases}
	return func(c fiber.Ctx) error {
		// See Balancer: a refused request is not forwarded.
		if errorreplay.Active(c.RequestCtx()) {
			return c.Next()
		}
		return forwardRouted(c, r.get(), clients...)
	}
}
