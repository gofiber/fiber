package proxy

import (
	"bytes"
	"net/url"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/errorreplay"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/headerlookup"
	"github.com/gofiber/fiber/v3/internal/schemehost"
	"github.com/gofiber/fiber/v3/internal/sizedstream"
	"github.com/gofiber/fiber/v3/internal/tlshandshake"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// readsAs reports whether host is what fasthttp reads the Host field as in a URI, in lower case and percent-decoded.
func readsAs(host, field []byte) bool {
	uri := fasthttp.AcquireURI()
	defer fasthttp.ReleaseURI(uri)
	return uri.Parse(field, nil) == nil && bytes.Equal(uri.Host(), host)
}

// Balancer creates a load balancer among multiple upstream servers.
// Servers (or a Client with Clients) is required: without one Balancer panics at startup.
func Balancer(config ...Config) fiber.Handler {
	// Set default config
	cfg := configDefault(config...)
	policy := resolvePolicy(cfg.SecurityPolicy)

	// Load balanced client
	lbc := &fasthttp.LBClient{}
	opaqueClient := false
	// Servers and the per-host options are not used when Client is set.
	if cfg.Client == nil {
		// Set timeout
		lbc.Timeout = cfg.Timeout
		// Validate each upstream against the configured policy and build
		// a HostClient per server.
		for _, server := range cfg.Servers {
			u, err := validateUpstreamForBalancer(server, policy)
			if err != nil {
				panic(err)
			}

			lbc.Clients = append(lbc.Clients, schemeClient{newHostClient(u, &cfg, policy)})
		}
	} else {
		// Set custom client
		lbc = cfg.Client
		// fasthttp panics on the first request of an LBClient with no clients.
		if len(lbc.Clients) == 0 {
			panic("Client.Clients cannot be empty")
		}
		// A host client the caller built normalizes the request line on the way
		// out unless told otherwise, which would decode "%2F" into a separator and
		// merge "//" and so undo the routed target forwarded below. Any other
		// BalancingClient cannot be told, so with one present a target its
		// normalization could change is refused per request.
		for _, bc := range lbc.Clients {
			if hc, ok := bc.(*fasthttp.HostClient); ok {
				// Written only when unset: a client that already has it, as one in use must (see
				// Config.Client), is not written to while another goroutine may be reading it.
				if !hc.DisablePathNormalizing {
					hc.DisablePathNormalizing = true
				}
				continue
			}
			opaqueClient = true
		}
	}

	// KeepConnectionHeader exempts Connection from the hop-by-hop strip.
	var keepHeaders []string
	if cfg.KeepConnectionHeader {
		keepHeaders = []string{fiber.HeaderConnection}
	}

	// Return new handler
	// A client of the caller's may stream response bodies, now or once a client is added to it, and
	// the proxy can ask neither: its responses are read into one of the proxy's own either way. The
	// host clients the proxy builds for Servers never stream.
	streams := cfg.Client != nil
	set := 0 // the size the caller put in the config, before the default took the place of none
	if len(config) > 0 {
		set = config[0].MaxResponseBodySize
	}
	streamLimit := streamedBodyLimit(&cfg, set)

	return func(c fiber.Ctx) error {
		// Don't execute middleware if Next returns true
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}
		// The client is told the request was refused, so the upstream must not run it.
		if errorreplay.Active(c.RequestCtx()) {
			return c.Next()
		}

		// Set request and response
		req := c.Request()
		res := c.Response()
		normalized := headerlookup.Canonical(c)

		// Read before the hop-by-hop fields go: Config.ProxyHeader may name
		// one the client listed in Connection, and the address is this hop's
		// view of the request as received.
		var scratch [realIPScratch]byte
		ip := realIP(c, scratch[:0])

		// The request is rewritten for the upstream from here on: a value a handler read before keeps its bytes.
		fieldname.Detach(&req.Header)
		// Whatever the policy, as in doActionWithPolicy.
		if !fieldname.DropTrailers(&req.Header) {
			return fiber.ErrRequestHeaderFieldsTooLarge
		}
		if err := screenFieldNames(&req.Header, true); err != nil {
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
		if !policy.KeepHopByHopHeaders && !stripHopByHopRequestHeaders(req, normalized, keepHeaders...) {
			return fiber.ErrRequestHeaderFieldsTooLarge
		}

		// c.Host() and the host checks went by an absolute-form line's host (RFC 9112 Section 3.2.2), the upstream goes by
		// the Host field: refuse a mismatch, as overwriting the field would replace an app's pin. "*" names no host.
		line := utils.UnsafeString(req.Header.RequestURI()) // c.OriginalURL() copies under Immutable
		if line != "*" && !wiretarget.ParsesAsPath(line, req.Header.Host()) {
			scheme := utils.UnsafeString(req.URI().Scheme())
			if !schemehost.MatchStrict(scheme, utils.UnsafeString(req.URI().Host()), utils.UnsafeString(req.Header.Host())) {
				return fiber.ErrBadRequest
			}
		}

		// The Host field holds no userinfo (RFC 9112 Section 3.2). fasthttp
		// reads "svc:pw@backend" as one when it parses the origin-form
		// target below, and writes it upstream as a Basic Authorization
		// header, over any the application had pinned.
		if bytes.IndexByte(req.Header.Host(), '@') >= 0 {
			return fiber.ErrBadRequest
		}

		// Forward the path the router matched (see wiretarget.Routed), and
		// refuse one the upstream could read as another path. A target
		// fasthttp would read as an authority (see wiretarget.ParsesAsPath),
		// set as the request line, would hand the upstream a Host, and
		// credentials, taken from the path. One holding an escaped slash, an
		// empty segment or a forged escape (see wiretarget.SegmentsAsRouted)
		// would be served by an upstream that decodes "%2F", merges "//" or
		// decodes the forged escape as a path no middleware here matched.
		// Behind a BalancingClient the proxy cannot configure, one that
		// normalization would change (see wiretarget.SurvivesNormalization)
		// is refused too, as is a path the target could only spell as another
		// one the router keeps apart (see wiretarget.RoutedAsMatched).
		target, ok := wiretarget.RoutedAsMatched(c)
		if !ok || !wiretarget.ParsesAsPath(target, req.Header.Host()) || !segmentsAsRouted(target, policy) ||
			(opaqueClient && !wiretarget.SurvivesNormalization(target)) {
			return fiber.ErrBadRequest
		}
		originalURL := utils.CopyString(line)
		// With the URI as it is now: parsed from the line again, it would lose what a handler set in the query.
		defer wiretarget.RestoreURI(c.RequestCtx(), originalURL, wiretarget.SaveURI(c.RequestCtx()))
		// fasthttp writes the host of the URI it parsed, in lower case, into the Host field when it sends the
		// request: put the field back as received, as doActionWithPolicy does.
		var hostBuf [64]byte
		originalHost := append(hostBuf[:0], req.Header.Host()...)
		defer func() { req.Header.SetHostBytes(originalHost) }()
		req.SetRequestURI(target)

		// After the Connection listing has been applied, so the line is this
		// hop's and not one the client named there; before ModifyRequest, so
		// the application still has the last word.
		if !setRealIP(c, ip) {
			return fiber.ErrRequestHeaderFieldsTooLarge
		}

		// Modify request. The client and whatever is in front of it go by the method that arrived, so a CONNECT
		// stays one for the answer even if the hook sends the upstream another method.
		connect := req.Header.IsConnect()
		// What the hook chooses to stream is for this exchange, not for one the handler tries after it failed.
		streamBody, streamBodyIf := res.StreamBody, res.StreamBodyIf
		if cfg.ModifyRequest != nil {
			before := answer.Of(false, c.RequestCtx()) // what the hook did counts, even if a timeout has answered since
			dropped, ended := before.Dropped(), before.Ended()
			if err := cfg.ModifyRequest(c); err != nil {
				return err
			}
			// A hook that dropped the request, or ended it with an answer of its own, has refused it.
			if after := answer.Of(false, c.RequestCtx()); after.Dropped() != dropped || after.Ended() != ended {
				return nil
			}
			// fasthttp sends the host of a parsed URI, which is still the client's if the hook read the URI before it set the field.
			if host := req.Header.Host(); len(host) > 0 && !bytes.Equal(host, originalHost) && readsAs(req.URI().Host(), originalHost) {
				req.URI().SetHostBytes(host[bytes.LastIndexByte(host, '@')+1:])
			}
		}
		escapeTarget(req.URI())
		// Last: a Del in ModifyRequest can move a forwarding line as the strip's can.
		if !keepForwardingOrder(req) {
			return fiber.ErrRequestHeaderFieldsTooLarge
		}

		// The upstream connection speaks HTTP/1.1: reset a protocol token
		// inherited from the inbound request (e.g. "HTTP/2" propagated by
		// the net/http adaptor) so the serialized request line stays valid, and put
		// it back for later middleware, as the request line.
		if !req.Header.IsHTTP11() {
			defer req.Header.SetProtocolBytes(utils.CopyBytes(req.Header.Protocol()))
			req.Header.SetProtocol("HTTP/1.1")
		}

		// A client of the caller's gives a request without a User-Agent its Name, or "fasthttp" unless it turns
		// that off, and does not take it off again: do that, so that a later hop and the middleware after this
		// one see the request as received, as doActionWithPolicy does. After ModifyRequest, so one it set stays.
		if streams && len(req.Header.UserAgent()) == 0 {
			defer req.Header.Del(fiber.HeaderUserAgent)
		}
		if !sendable(c) { // after ModifyRequest, which may set a Host
			return fiber.ErrBadRequest
		}

		// Forward request. A client that streams response bodies hands the upstream's trailer section
		// to the response after Do returned: such a response is read into one of the proxy's own, see
		// upstreamResponse.
		upstream := upstreamResponse(streams, res)
		if streams {
			streamPastLimit(upstream, streamLimit)
		}
		// A request the hook made a CONNECT of is one for the upstream: fasthttp's client takes a 2xx to it for a
		// tunnel, leaves the body unread and closes the connection, so there is no answer to relay either.
		connect = connect || req.Header.IsConnect()
		// The time LBClient.Do gives the exchange, for a body the server streams and for one the proxy does: that of
		// the request, which ModifyRequest may have set, before the client's.
		timeout := req.GetTimeOut()
		if timeout <= 0 {
			timeout = lbc.Timeout
		}
		if timeout <= 0 {
			timeout = fasthttp.DefaultLBClientTimeout
		}
		hold := holdUpload(c.RequestCtx(), timeout)
		defer hold.end()
		sent := sendUpload(req, func() error { return lbc.Do(req, upstream) })
		hold.release()
		if err := adoptUpstreamResponse(c.RequestCtx(), upstream, hideAddresses(sent), connect, policy, streamLimit, timeout, keepHeaders...); err != nil {
			res.StreamBody, res.StreamBodyIf = streamBody, streamBodyIf
			return err
		}

		// Modify response
		if cfg.ModifyResponse != nil {
			body, streamed := res.BodyStream().(*upstreamBody)
			err := cfg.ModifyResponse(c)
			// A hook whose read of the stream failed, past the bound or because the upstream broke off, fails
			// the request, unless it set a response of its own since: the stream would end the response early,
			// and fasthttp's Body replaces a body whose read failed with the error's text.
			if streamed && body.failureStands(res) {
				// As in adoptUpstreamResponse: the failed response's fields are not the error's.
				fieldname.DetachResponse(&res.Header) // the hook's error may quote a field
				resetUpstreamResponse(res)
				res.StreamBody, res.StreamBodyIf = streamBody, streamBodyIf
				if err == nil {
					err = body.err
				}
			}
			return err
		}

		// Return nil to end proxying if no error
		return nil
	}
}

// schemeClient sends every request with the scheme its HostClient speaks: a HostClient refuses a
// request of another scheme, and Balancer forwards the scheme of the connection it arrived on.
type schemeClient struct {
	*fasthttp.HostClient
}

func (c schemeClient) DoDeadline(req *fasthttp.Request, resp *fasthttp.Response, deadline time.Time) error {
	if c.IsTLS {
		req.URI().SetScheme(schemeHTTPS)
	} else {
		req.URI().SetScheme(schemeHTTP)
	}
	return c.HostClient.DoDeadline(req, resp, deadline)
}

// streamedBodyLimit is the size a body that Balancer streams is held to, which fasthttp does not do for
// one: the configured size, 100 MiB by default, behind the host clients Balancer builds, and behind a Client
// of the caller's only a size that was set: its clients keep their own bounds for the bodies they buffer, but
// fasthttp applies none to a body they stream, whatever their MaxResponseBodySize. set is the size as the
// caller configured it, cfg's being the default where it was left out. Zero is no bound.
func streamedBodyLimit(cfg *Config, set int) int {
	if cfg.Client != nil && set <= 0 {
		return 0
	}
	return max(cfg.MaxResponseBodySize, 0)
}

// newHostClient builds the client Balancer dials one validated upstream with.
func newHostClient(u *url.URL, cfg *Config, policy SecurityPolicy) *fasthttp.HostClient {
	isTLS := u.Scheme == schemeHTTPS
	// Add the scheme's default port: only fasthttp's own dialer does, not the guard's.
	addr := fasthttp.AddMissingPort(u.Host, isTLS)
	hc := &fasthttp.HostClient{
		NoDefaultUserAgentHeader: true,
		DisablePathNormalizing:   true,
		Addr:                     addr,
		IsTLS:                    isTLS,
		MaxConns:                 cfg.MaxConnsPerHost,
		RetryIfErr:               retryConnectionErrors,

		ReadBufferSize:  cfg.ReadBufferSize,
		WriteBufferSize: cfg.WriteBufferSize,

		TLSConfig: secureTLSConfig(cfg.TLSConfig),

		DialDualStack: cfg.DialDualStack,

		// A negative value is the caller's choice of no bound, which fasthttp reads as zero.
		MaxResponseBodySize: max(cfg.MaxResponseBodySize, 0),
		Transport:           sizedstream.Transport{},
	}
	// Validate the resolved IP at dial time so DNS rebinding cannot swap in a private address.
	// fasthttp dials through DialTimeout when it is set and Dial otherwise, so both are guarded.
	if !policy.AllowPrivateIPs {
		g := newDialGuard(cfg.DialDualStack)
		hc.Dial = g.dialChecked
		hc.DialTimeout = g.dialCheckedTimeout
	}
	tlshandshake.Bound(hc) // Config.Timeout covers the TLS handshake too
	return hc
}
