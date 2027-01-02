// Transport adapters unify fasthttp clients behind a shared interface so the
// Fiber client can coordinate behavior like redirects, TLS overrides, and
// dial customizations regardless of the underlying transport type.
package client

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3/internal/crosshost"
	"github.com/gofiber/fiber/v3/internal/escapedpath"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/redirectbody"
	"github.com/gofiber/fiber/v3/internal/tlshandshake"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttpproxy"
	"golang.org/x/net/http/httpproxy"
	"golang.org/x/net/proxy"
)

// defaultRedirectLimit is fasthttp's default, for callers that supply a negative redirect cap.
const defaultRedirectLimit = fasthttp.DefaultMaxRedirectsCount

// defaultMaxResponseBodySize bounds the memory a buffered response body can take.
const defaultMaxResponseBodySize = 100 << 20

var (
	// Pre-allocated byte slice for http/https scheme comparison
	httpScheme  = []byte("http")
	httpsScheme = []byte("https")
)

// redirectOptions is passed by pointer: by value it widens the frames of every transport.
type redirectOptions struct {
	deadline time.Time // zero: each hop keeps the request's own timeout
	// jar reads the Set-Cookie of the redirects of the chain and sets the cookies they changed on the
	// hops after them. nil: the chain goes without a jar, as that of Client.DoRedirects does.
	jar *CookieJar
	// call is the watch of the call the chain belongs to, which the transport goroutine can outlive:
	// the jar is used under it, so not once the caller, who may release the jar, has its answer.
	call *cancelContext
	// caller tells the cookies the caller gave the request from the jar's, of which a hop carries at
	// most maxCookiesPerRequest, as the first one does. nil: they cannot be told apart, and none is dropped.
	caller cookieCaller
	// ownHost and ownHTTPS are the origin the call was made for, set with ownAddr.
	ownHost          string
	sensitiveHeaders crosshost.HeaderNames
	maxRedirects     int
	// ownAddr marks a transport that dials addresses of its own, not the host a URL names.
	ownAddr  bool
	ownHTTPS bool
}

// dialsOwnAddr marks the transport as one that dials its own address for uri, whatever a redirect names.
// A retry can start on the hop the attempt before it reached, so only the first one sets the origin.
func (o *redirectOptions) dialsOwnAddr(uri *fasthttp.URI) {
	if o.ownAddr || o.jar == nil {
		return
	}
	o.ownAddr = true
	o.ownHost = normalizeCookieHost(string(uri.Host()))
	o.ownHTTPS = utils.EqualFold(uri.Scheme(), httpsScheme)
}

// jarSitsOut reports whether the jar takes no part in the exchange for uri: it goes by the URL, and the
// server at a fixed address would get, and could set, the cookies of any origin it redirects to.
func (o *redirectOptions) jarSitsOut(uri *fasthttp.URI) bool {
	return o.ownAddr && (normalizeCookieHost(string(uri.Host())) != o.ownHost ||
		utils.EqualFold(uri.Scheme(), httpsScheme) != o.ownHTTPS)
}

// readCookies hands resp, a redirect that answered req and that the chain will not return, to the jar.
func (o *redirectOptions) readCookies(req *fasthttp.Request, resp *fasthttp.Response) {
	if o.jar == nil || o.jarSitsOut(req.URI()) || !o.call.hold() {
		return
	}
	o.jar.readRedirect(req, resp)
	o.call.release()
}

// writeCookies has the jar set, for req's URI, the cookies the redirects before req set or expired.
// It reports false when there are such cookies and the call is over: the jar can no longer say where
// they go, and the hop would carry them as the one before it did.
func (o *redirectOptions) writeCookies(req *fasthttp.Request) bool {
	if o.jar == nil || req.UserValue(redirectCookiesKey{}) == nil {
		return true
	}
	if !o.call.hold() {
		return false
	}
	var cookies []*fasthttp.Cookie
	if uri := req.URI(); !o.jarSitsOut(uri) {
		cookies = o.jar.getByHostAndPath(uri.Host(), uri.Path(), utils.EqualFold(uri.Scheme(), httpsScheme))
	}
	writeRedirectCookies(req, cookies, o.caller)
	o.call.release()
	return true
}

// httpClientTransport unifies the operations exposed by the Fiber client across
// the fasthttp.Client, fasthttp.HostClient, and fasthttp.LBClient adapters so
// helper logic can treat the concrete transports uniformly.
type httpClientTransport interface {
	Do(req *fasthttp.Request, resp *fasthttp.Response) error
	DoTimeout(req *fasthttp.Request, resp *fasthttp.Response, timeout time.Duration) error
	DoDeadline(req *fasthttp.Request, resp *fasthttp.Response, deadline time.Time) error
	DoRedirects(req *fasthttp.Request, resp *fasthttp.Response, opts *redirectOptions) error
	CloseIdleConnections()
	TLSConfig() *tls.Config
	SetTLSConfig(config *tls.Config)
	SetDial(dial fasthttp.DialFunc)
	// SetDialTimeout sets the dial function fasthttp prefers to Dial; nil removes it.
	SetDialTimeout(dial fasthttp.DialFuncWithTimeout)
	Client() any
	StreamResponseBody() bool
	SetStreamResponseBody(enable bool)
	MaxResponseBodySize() int
	SetMaxResponseBodySize(size int)
}

// pathNormalizingTransport is implemented by the transports whose wrapped client
// has a path normalizing setting that can be read and written. It is kept apart
// from httpClientTransport so that a transport without one still satisfies that
// interface; such a transport counts as one that normalizes.
//
// The setting that reaches the wire is the wrapped client's own field, which
// fasthttp stamps on every request just before it writes it, whatever the URI
// of the request said.
type pathNormalizingTransport interface {
	// DisablePathNormalizing reports whether the wrapped client writes the
	// request path as built. A balancer that holds a client this cannot inspect,
	// or none at all, reports false, and so does a fasthttp.Client handed over
	// normalizing, which may have served hosts already.
	DisablePathNormalizing() bool
	// SetDisablePathNormalizing sets that field on the wrapped client, and on
	// every host client behind a balancer.
	SetDisablePathNormalizing(disable bool)
}

var (
	_ pathNormalizingTransport = (*standardClientTransport)(nil)
	_ pathNormalizingTransport = (*hostClientTransport)(nil)
	_ pathNormalizingTransport = (*lbClientTransport)(nil)
	_ tlsConfigUpdater         = (*lbClientTransport)(nil)
)

// tlsConfigUpdater is implemented by transports that can hold multiple TLS
// configurations (such as lbClientTransport) so incremental TLS setters apply
// to every underlying host client without duplicating mutations on shared configs.
type tlsConfigUpdater interface {
	UpdateTLSConfigs(fn func(*tls.Config))
}

// standardClientTransport adapts fasthttp.Client to the httpClientTransport
// interface used by Fiber's client helpers.
type standardClientTransport struct {
	client *fasthttp.Client
	// sentNormalized is set once a request has gone out while the client
	// normalized paths. A fasthttp.Client gives each host the setting it has when
	// that host's client is first created and never updates it, so after that
	// turning normalizing off no longer reaches the hosts already served: the
	// path would still be normalized for them.
	sentNormalized atomic.Bool
	// settingKnown is set when the transport can account for every host client
	// the wrapped client has made: it is a client the Fiber client created
	// itself, so no host client exists before this transport's first request, or
	// it was handed over with the setting already on, so each host client took
	// that value. A client handed over normalizing may have served hosts through
	// someone else, and their host clients keep normalizing whatever its field
	// says later; nothing public tells a fresh client from such a one.
	settingKnown bool
}

// newStandardClientTransport wraps a fasthttp.Client the caller supplied. Its
// path normalizing field counts only when the caller created it with the
// setting on.
func newStandardClientTransport(client *fasthttp.Client) *standardClientTransport {
	return &standardClientTransport{client: client, settingKnown: client.DisablePathNormalizing}
}

// newOwnedStandardClientTransport wraps a new fasthttp.Client that nothing else
// holds yet: its exchanges end when a cancel-only context is canceled, and its TLS
// handshakes are bounded.
func newOwnedStandardClientTransport() *standardClientTransport {
	return &standardClientTransport{
		client: &fasthttp.Client{
			MaxResponseBodySize: defaultMaxResponseBodySize,
			// On the client, which fasthttp gives every host client before the hook
			// runs, so a hook of the caller's own in place of this one does not lose it.
			Transport:       cancelTransport{},
			ConfigureClient: boundTLSHandshake,
		},
		settingKnown: true,
	}
}

// boundTLSHandshake bounds what a new connection may take of the request timeout: the dial and the TLS handshake.
func boundTLSHandshake(hc *fasthttp.HostClient) error {
	if hc.DialTimeout == nil {
		hc.DialTimeout = func(addr string, timeout time.Duration) (net.Conn, error) {
			// Read when dialing: fasthttp prefers DialTimeout, so a Dial a later hook sets would be passed over.
			if dial := hc.Dial; dial != nil {
				return dial(addr)
			}
			// fasthttp's own dialer allows 1000 connects in progress per process: hold a slot no longer than its default.
			if timeout <= 0 || timeout > fasthttp.DefaultDialTimeout {
				timeout = fasthttp.DefaultDialTimeout
			}
			if hc.DialDualStack {
				return fasthttp.DialDualStackTimeout(addr, timeout)
			}
			return fasthttp.DialTimeout(addr, timeout)
		}
	}
	tlshandshake.Bound(hc)
	return nil
}

// proxyDialTimeout is the SetProxyURL dialer in the form fasthttp hands the request timeout, so a
// proxy that leaves a CONNECT or SOCKS request unanswered does not outlive the call.
func proxyDialTimeout(config httpproxy.Config) fasthttp.DialFuncWithTimeout {
	socks := socksProxyDialer(&config)
	return func(addr string, timeout time.Duration) (net.Conn, error) {
		if timeout <= 0 {
			// fasthttp passes none for a request without a timeout or one waiting on a busy host.
			timeout = fasthttp.DefaultDialTimeout
		}
		if socks != nil {
			// fasthttpproxy has no timeout for the SOCKS negotiation; DialContext keeps one for both phases.
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			conn, err := socks.DialContext(ctx, "tcp4", addr)
			if err != nil {
				return nil, fmt.Errorf("client: dial through proxy: %w", err)
			}
			return conn, nil
		}
		// A dialer per dial, as fasthttpproxy reads its timeouts off the dialer; DNS is left to net,
		// so no cache goroutine is started per dial.
		dialer := fasthttpproxy.Dialer{
			TCPDialer:      fasthttp.TCPDialer{DisableDNSResolution: true},
			Config:         config,
			Timeout:        timeout,
			ConnectTimeout: timeout,
		}
		dial, err := dialer.GetDialFunc(false)
		if err != nil {
			return nil, fmt.Errorf("client: invalid proxy URL: %w", err)
		}
		return dial(addr)
	}
}

// socksProxyDialer returns a dialer that takes a deadline for a SOCKS proxy in config, or nil for any
// other proxy. The proxy is looked up as fasthttpproxy looks up one that is the same for every request.
func socksProxyDialer(config *httpproxy.Config) proxy.ContextDialer {
	proxyURL, err := config.ProxyFunc()(&url.URL{Scheme: "https", Host: "example.com"})
	if err != nil || proxyURL == nil || (proxyURL.Scheme != "socks5" && proxyURL.Scheme != "socks5h") {
		return nil
	}
	dialer, err := proxy.FromURL(proxyURL, &net.Dialer{})
	if err != nil {
		return nil
	}
	bounded, ok := dialer.(proxy.ContextDialer)
	if !ok {
		return nil
	}
	return bounded
}

// noteSend records a request about to be sent through a client that normalizes.
// It stores once, so the common case of a client left as it is costs one load.
func (s *standardClientTransport) noteSend() {
	if !s.client.DisablePathNormalizing && !s.sentNormalized.Load() {
		s.sentNormalized.Store(true)
	}
}

func (s *standardClientTransport) Do(req *fasthttp.Request, resp *fasthttp.Response) error {
	s.noteSend()
	return s.client.Do(req, resp)
}

func (s *standardClientTransport) DoTimeout(req *fasthttp.Request, resp *fasthttp.Response, timeout time.Duration) error {
	s.noteSend()
	return s.client.DoTimeout(req, resp, timeout)
}

func (s *standardClientTransport) DoDeadline(req *fasthttp.Request, resp *fasthttp.Response, deadline time.Time) error {
	s.noteSend()
	return s.client.DoDeadline(req, resp, deadline)
}

// DoRedirects follows redirects through doRedirectsWithClient rather than
// fasthttp's own loop, so every transport applies the same target validation.
// fasthttp's loop takes an HTTPS-to-HTTP hop; this one refuses it.
func (s *standardClientTransport) DoRedirects(req *fasthttp.Request, resp *fasthttp.Response, opts *redirectOptions) error {
	s.noteSend()
	// Before the loop serializes the URI, as fasthttp's own DoRedirects does:
	// the setting has to reach req.URI() first or "/a//b" is normalized away on
	// the very request the transport was configured to leave alone.
	if s.client.DisablePathNormalizing {
		req.URI().DisablePathNormalizing = true
	}
	return doRedirectsWithClient(req, resp, opts, s.client)
}

func (s *standardClientTransport) CloseIdleConnections() {
	s.client.CloseIdleConnections()
}

func (s *standardClientTransport) TLSConfig() *tls.Config {
	return s.client.TLSConfig
}

func (s *standardClientTransport) SetTLSConfig(config *tls.Config) {
	s.client.TLSConfig = config
}

func (s *standardClientTransport) SetDial(dial fasthttp.DialFunc) {
	s.client.Dial = dial
}

func (s *standardClientTransport) SetDialTimeout(dial fasthttp.DialFuncWithTimeout) {
	s.client.DialTimeout = dial
}

func (s *standardClientTransport) Client() any {
	return s.client
}

func (s *standardClientTransport) StreamResponseBody() bool {
	return s.client.StreamResponseBody
}

func (s *standardClientTransport) SetStreamResponseBody(enable bool) {
	s.client.StreamResponseBody = enable
}

func (s *standardClientTransport) MaxResponseBodySize() int {
	return s.client.MaxResponseBodySize
}

func (s *standardClientTransport) SetMaxResponseBodySize(size int) {
	s.client.MaxResponseBodySize = size
}

// DisablePathNormalizing is false once a request has gone out while the client
// normalized, because the host clients fasthttp created for it then keep doing
// so whatever the field says now, and it is false for a client the transport
// cannot vouch for, see settingKnown. Reporting true would let a path parameter
// change the path for those hosts.
func (s *standardClientTransport) DisablePathNormalizing() bool {
	return s.settingKnown && s.client.DisablePathNormalizing && !s.sentNormalized.Load()
}

func (s *standardClientTransport) SetDisablePathNormalizing(disable bool) {
	s.client.DisablePathNormalizing = disable
}

// hostClientTransport adapts fasthttp.HostClient to the httpClientTransport
// interface used by Fiber's client helpers.
type hostClientTransport struct {
	client *fasthttp.HostClient
}

func newHostClientTransport(client *fasthttp.HostClient) *hostClientTransport {
	return &hostClientTransport{client: client}
}

func (h *hostClientTransport) Do(req *fasthttp.Request, resp *fasthttp.Response) error {
	return h.client.Do(req, resp)
}

func (h *hostClientTransport) DoTimeout(req *fasthttp.Request, resp *fasthttp.Response, timeout time.Duration) error {
	return h.client.DoTimeout(req, resp, timeout)
}

func (h *hostClientTransport) DoDeadline(req *fasthttp.Request, resp *fasthttp.Response, deadline time.Time) error {
	return h.client.DoDeadline(req, resp, deadline)
}

// DoRedirects uses the shared loop for the same reasons as
// standardClientTransport.DoRedirects.
func (h *hostClientTransport) DoRedirects(req *fasthttp.Request, resp *fasthttp.Response, opts *redirectOptions) error {
	// See standardClientTransport.DoRedirects.
	if h.client.DisablePathNormalizing {
		req.URI().DisablePathNormalizing = true
	}
	opts.dialsOwnAddr(req.URI())
	return doRedirectsWithClient(req, resp, opts, h.client)
}

func (h *hostClientTransport) CloseIdleConnections() {
	h.client.CloseIdleConnections()
}

func (h *hostClientTransport) TLSConfig() *tls.Config {
	return h.client.TLSConfig
}

func (h *hostClientTransport) SetTLSConfig(config *tls.Config) {
	h.client.TLSConfig = config
}

func (h *hostClientTransport) SetDial(dial fasthttp.DialFunc) {
	h.client.Dial = dial
}

func (h *hostClientTransport) SetDialTimeout(dial fasthttp.DialFuncWithTimeout) {
	h.client.DialTimeout = dial
}

func (h *hostClientTransport) Client() any {
	return h.client
}

func (h *hostClientTransport) StreamResponseBody() bool {
	return h.client.StreamResponseBody
}

func (h *hostClientTransport) SetStreamResponseBody(enable bool) {
	h.client.StreamResponseBody = enable
}

func (h *hostClientTransport) MaxResponseBodySize() int {
	return h.client.MaxResponseBodySize
}

func (h *hostClientTransport) SetMaxResponseBodySize(size int) {
	h.client.MaxResponseBodySize = size
}

func (h *hostClientTransport) DisablePathNormalizing() bool {
	return h.client.DisablePathNormalizing
}

func (h *hostClientTransport) SetDisablePathNormalizing(disable bool) {
	h.client.DisablePathNormalizing = disable
}

// lbClientTransport adapts fasthttp.LBClient to the httpClientTransport
// interface used by Fiber's client helpers.
type lbClientTransport struct {
	client *fasthttp.LBClient
	// defaultTLSConfig is what UpdateTLSConfigs gave the hosts without a configuration, next to hosts that have one.
	// TLSConfig prefers those, so a setter does not change which configuration it returns.
	defaultTLSConfig *tls.Config
}

func newLBClientTransport(client *fasthttp.LBClient) *lbClientTransport {
	return &lbClientTransport{client: client}
}

func (l *lbClientTransport) Do(req *fasthttp.Request, resp *fasthttp.Response) error {
	return l.client.Do(req, resp)
}

func (l *lbClientTransport) DoTimeout(req *fasthttp.Request, resp *fasthttp.Response, timeout time.Duration) error {
	return l.client.DoTimeout(req, resp, timeout)
}

func (l *lbClientTransport) DoDeadline(req *fasthttp.Request, resp *fasthttp.Response, deadline time.Time) error {
	return l.client.DoDeadline(req, resp, deadline)
}

// DoRedirects proxies redirect handling through doRedirectsWithClient so the
// load-balanced transport mirrors fasthttp.Client semantics despite
// fasthttp.LBClient not exposing DoRedirects directly.
func (l *lbClientTransport) DoRedirects(req *fasthttp.Request, resp *fasthttp.Response, opts *redirectOptions) error {
	// See standardClientTransport.DoRedirects.
	if l.DisablePathNormalizing() {
		req.URI().DisablePathNormalizing = true
	}
	opts.dialsOwnAddr(req.URI())
	return doRedirectsWithClient(req, resp, opts, l.client)
}

func (l *lbClientTransport) CloseIdleConnections() {
	forEachHostClient(l.client, func(hc *fasthttp.HostClient) {
		hc.CloseIdleConnections()
	})
}

func (l *lbClientTransport) TLSConfig() *tls.Config {
	if len(l.client.Clients) == 0 {
		return nil
	}
	if l.defaultTLSConfig == nil {
		return extractTLSConfig(l.client.Clients)
	}
	var fallback *tls.Config
	for _, c := range l.client.Clients {
		var explicit *tls.Config
		if walkBalancingClientWithBreak(c, func(hc *fasthttp.HostClient) bool {
			if hc.TLSConfig == nil {
				return false
			}
			if hc.TLSConfig == l.defaultTLSConfig {
				fallback = hc.TLSConfig
				return false
			}
			explicit = hc.TLSConfig
			return true
		}) {
			return explicit
		}
	}
	return fallback
}

func (l *lbClientTransport) SetTLSConfig(config *tls.Config) {
	l.defaultTLSConfig = nil
	forEachHostClient(l.client, func(hc *fasthttp.HostClient) {
		hc.TLSConfig = config
	})
}

func (l *lbClientTransport) UpdateTLSConfigs(fn func(*tls.Config)) {
	var seen map[*tls.Config]struct{}
	forEachHostClient(l.client, func(hc *fasthttp.HostClient) {
		if hc.TLSConfig == nil {
			if l.defaultTLSConfig == nil {
				l.defaultTLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
			}
			hc.TLSConfig = l.defaultTLSConfig
		}
		if seen == nil {
			seen = make(map[*tls.Config]struct{})
		}
		if _, ok := seen[hc.TLSConfig]; ok {
			return
		}
		seen[hc.TLSConfig] = struct{}{}
		fn(hc.TLSConfig)
	})
}

func (l *lbClientTransport) SetDial(dial fasthttp.DialFunc) {
	forEachHostClient(l.client, func(hc *fasthttp.HostClient) {
		hc.Dial = dial
	})
}

func (l *lbClientTransport) SetDialTimeout(dial fasthttp.DialFuncWithTimeout) {
	forEachHostClient(l.client, func(hc *fasthttp.HostClient) {
		hc.DialTimeout = dial
	})
}

func (l *lbClientTransport) Client() any {
	return l.client
}

func (l *lbClientTransport) StreamResponseBody() bool {
	if len(l.client.Clients) == 0 {
		return false
	}
	// Return the StreamResponseBody setting from the first HostClient
	var streamEnabled bool
	for _, c := range l.client.Clients {
		if walkBalancingClientWithBreak(c, func(hc *fasthttp.HostClient) bool {
			streamEnabled = hc.StreamResponseBody
			return true
		}) {
			break
		}
	}
	return streamEnabled
}

func (l *lbClientTransport) SetStreamResponseBody(enable bool) {
	forEachHostClient(l.client, func(hc *fasthttp.HostClient) {
		hc.StreamResponseBody = enable
	})
}

// MaxResponseBodySize returns the limit of the first host client, as StreamResponseBody does.
func (l *lbClientTransport) MaxResponseBodySize() int {
	var size int
	for _, c := range l.client.Clients {
		if walkBalancingClientWithBreak(c, func(hc *fasthttp.HostClient) bool {
			size = hc.MaxResponseBodySize
			return true
		}) {
			break
		}
	}
	return size
}

func (l *lbClientTransport) SetMaxResponseBodySize(size int) {
	forEachHostClient(l.client, func(hc *fasthttp.HostClient) {
		hc.MaxResponseBodySize = size
	})
}

func (l *lbClientTransport) DisablePathNormalizing() bool {
	return balancerLeavesPathAlone(l.client.Clients)
}

func (l *lbClientTransport) SetDisablePathNormalizing(disable bool) {
	forEachHostClient(l.client, func(hc *fasthttp.HostClient) {
		hc.DisablePathNormalizing = disable
	})
}

// balancerLeavesPathAlone reports whether every client in clients is a host
// client that writes the path as built, looking through nested balancers. One
// that normalizes decides for the whole balancer, since any request may be
// routed to it, and so does a client of a kind that cannot be inspected.
func balancerLeavesPathAlone(clients []fasthttp.BalancingClient) bool {
	if len(clients) == 0 {
		return false
	}
	for _, c := range clients {
		if !balancingClientLeavesPathAlone(c) {
			return false
		}
	}
	return true
}

// balancingClientLeavesPathAlone is balancerLeavesPathAlone for one client: a
// host client, or a wrapper that exposes a nested balancer through LBClient,
// the two kinds walkBalancingClientWithBreak looks through as well.
func balancingClientLeavesPathAlone(client fasthttp.BalancingClient) bool {
	switch c := client.(type) {
	case *fasthttp.HostClient:
		return c.DisablePathNormalizing
	case interface{ LBClient() *fasthttp.LBClient }:
		nested := c.LBClient()
		return nested != nil && balancerLeavesPathAlone(nested.Clients)
	default:
		return false
	}
}

// forEachHostClient applies fn to every host client reachable from the provided
// load balancer by recursively following nested balancers and wrapper types.
func forEachHostClient(lb *fasthttp.LBClient, fn func(*fasthttp.HostClient)) {
	for _, c := range lb.Clients {
		walkBalancingClient(c, fn)
	}
}

// walkBalancingClient traverses balancing clients recursively, invoking fn for
// every host client discovered beneath the current node.
func walkBalancingClient(client any, fn func(*fasthttp.HostClient)) {
	walkBalancingClientWithBreak(client, func(hc *fasthttp.HostClient) bool {
		fn(hc)
		return false
	})
}

// extractTLSConfig returns the first TLS configuration discovered while walking
// the provided balancing clients so cached settings flow through nested load
// balancers without redundant traversal.
func extractTLSConfig(clients []fasthttp.BalancingClient) *tls.Config {
	var cfg *tls.Config
	for _, c := range clients {
		if walkBalancingClientWithBreak(c, func(hc *fasthttp.HostClient) bool {
			if hc.TLSConfig != nil {
				cfg = hc.TLSConfig
				return true
			}
			return false
		}) {
			break
		}
	}
	return cfg
}

// walkBalancingClientWithBreak traverses balancing clients recursively and
// invokes fn for each host client until fn signals success, enabling early
// termination once a match is found.
func walkBalancingClientWithBreak(client any, fn func(*fasthttp.HostClient) bool) bool {
	switch c := client.(type) {
	case *fasthttp.HostClient:
		return fn(c)
	case *fasthttp.LBClient:
		for _, nestedClient := range c.Clients {
			if walkBalancingClientWithBreak(nestedClient, fn) {
				return true
			}
		}
	case interface{ LBClient() *fasthttp.LBClient }:
		if nested := c.LBClient(); nested != nil {
			if walkBalancingClientWithBreak(nested, fn) {
				return true
			}
		}
	}
	return false
}

// redirectClient describes the minimal Do-capable surface needed by
// doRedirectsWithClient, which every transport satisfies including
// fasthttp.LBClient, the one that exposes no DoRedirects of its own.
type redirectClient interface {
	Do(req *fasthttp.Request, resp *fasthttp.Response) error
}

// doRedirectsWithClient is the redirect loop behind every transport, so target
// validation does not depend on which one a caller built. It always issues the
// initial request, falls back to the default cap for a negative limit, and
// validates a redirect target before following one.
//
// A limit of zero is counted the way fasthttp counts it — the first redirect is
// the first one counted, so it returns ErrTooManyRedirects. Returning the
// redirect response instead left a caller unable to tell a request that finished
// from one that stopped at a hop, and it is what the DoRedirects this stands in
// for does.
func doRedirectsWithClient(req *fasthttp.Request, resp *fasthttp.Response, opts *redirectOptions, client redirectClient) (err error) { //nolint:nonamedreturns // the deferred close needs the error
	if resp == nil {
		// "Response is ignored if resp is nil", per fasthttp's own DoRedirects
		// doc. Its loop reads resp.Header regardless and panics, so honor the
		// documented contract here rather than inherit that.
		resp = fasthttp.AcquireResponse()
		defer fasthttp.ReleaseResponse(resp)
	}
	// An open stream holds its connection, and a caller that gets an error has no response to close.
	defer func() {
		if err != nil {
			_ = resp.CloseBodyStream() //nolint:errcheck // the chain reports its own error
		}
	}()

	currentURL := req.URI().String()
	// Read before the loop: every SetRequestURI parses the URI anew, which resets the flag.
	asBuilt := req.URI().DisablePathNormalizing
	initialHost := string(req.URI().Host())
	initialHostname := hostnameWithoutPort(initialHost)
	initialAddr := fasthttp.AddMissingPort(initialHost, utils.EqualFold(req.URI().Scheme(), httpsScheme))
	// Asked before the first hop: sending the request reads its body stream, and fasthttp drops it then.
	streamed := req.IsBodyStream()
	redirects := 0

	maxRedirects := opts.maxRedirects
	if maxRedirects < 0 {
		maxRedirects = defaultRedirectLimit
	}

	for {
		req.SetRequestURI(currentURL)

		// Where fasthttp's own loop calls the error-returning req.parseURI, and
		// for the same reason: Request.URI swallows the error and hands back a
		// half-parsed URI, so "http://example.com:abc/x" keeps the malformed
		// authority as its host and loses the path. A HostClient dials its fixed
		// Addr regardless, so that host went out as the Host header of a request
		// the caller never wrote. The redirect targets below are checked as they
		// are composed; this is the same check for the URI the caller supplied.
		if err := parsesAsURI([]byte(currentURL)); err != nil {
			return err
		}

		// One deadline for the chain, or every hop would get the full timeout again.
		if !opts.deadline.IsZero() {
			remaining := time.Until(opts.deadline)
			if remaining <= 0 {
				return fasthttp.ErrTimeout
			}
			req.SetTimeout(remaining)
		}

		// The cookies the redirects before this hop set or expired, as the jar sends them to it. They
		// are set after the request lost its own for a hop off the initial host, which so carries them.
		if !opts.writeCookies(req) {
			return errExchangeCanceled
		}

		// A 307 or 308 sends the body again, and a PipelineClient takes that of a request that does not keep it.
		keepBody := req.KeepBodyBuffer
		req.KeepBodyBuffer = true
		err := client.Do(req, resp)
		req.KeepBodyBuffer = keepBody
		if err != nil {
			return err
		}

		statusCode := resp.Header.StatusCode()
		if !fasthttp.StatusCodeIsRedirect(statusCode) {
			return nil
		}

		// From here on the jar reads a redirect before the chain ends on it or goes on: the caller, whose
		// response hooks read the cookies of a response, sees neither kind.
		redirects++
		if redirects > maxRedirects {
			opts.readCookies(req, resp)
			return fasthttp.ErrTooManyRedirects
		}

		location := fieldname.First(&resp.Header, fasthttp.HeaderLocation, !resp.Header.NormalizingDisabled())
		if len(location) == 0 {
			opts.readCookies(req, resp)
			return fasthttp.ErrMissingLocation
		}
		// mailto:, tel: or an app callback has nothing to fetch, and UpdateBytes
		// would resolve it as a path on this host: the redirect is the answer.
		if fasthttp.HasNonHTTPSchemeWithoutAuthority(location) {
			if utils.IndexControl(location) != -1 {
				opts.readCookies(req, resp)
				return fasthttp.ErrorInvalidURI
			}
			return nil
		}
		opts.readCookies(req, resp)

		nextURL, nextHost, err := composeRedirectURL(currentURL, location, asBuilt)
		if err != nil {
			return err
		}
		currentURL = nextURL

		// 301, 302 and 303 retry as a GET without the body: net/http's
		// redirectBehavior. The body goes even when the method already was GET or
		// HEAD, or it would be replayed to the target, possibly a different host.
		switch statusCode {
		case fasthttp.StatusMovedPermanently, fasthttp.StatusFound, fasthttp.StatusSeeOther:
			if !req.Header.IsGet() && !req.Header.IsHead() {
				req.Header.SetMethod(fasthttp.MethodGet)
			}
			if !redirectbody.Drop(req) {
				return ErrRedirectTrailers
			}
			streamed = false
		default:
			// A 307 or 308 repeats the request with its content (RFC 9110 Sections 15.4.8 and 15.4.9),
			// and the hop it answers has read the stream that content was. Sent again, the request
			// would go out with "Content-Length: 0", another request than the one redirected, so
			// the chain ends here, as fasthttp's own loop does.
			if streamed {
				return fasthttp.ErrRedirectBodyStream
			}
		}

		// Credentials are scoped to the origin that issued them, so drop them once
		// the chain leaves it. net/http's boundary, which fasthttp also implements:
		// against the initial host, ignoring the port, subdomains still trusted.
		// In place, so dropped headers stay gone if a later hop returns to the initial host.
		if !trustedRedirectTarget(nextHost, initialHostname) {
			crosshost.Strip(&req.Header, opts.sensitiveHeaders)
		}
		// A Host header of the caller's belongs to the initial URL: a hop whose URL names another
		// host or port takes its own, subdomains included. A port the URL leaves out is the default
		// of its scheme. nextURL is absolute, and fasthttp writes its scheme in lowercase.
		nextAddr := fasthttp.AddMissingPort(nextHost, strings.HasPrefix(nextURL, "https:"))
		if !utils.EqualFold(nextAddr, initialAddr) {
			req.UseHostHeader = false
		}
	}
}

// hostnameWithoutPort strips the port from a host[:port] value, leaving a
// bracketed IPv6 literal's own colons alone.
func hostnameWithoutPort(host string) string {
	// More than one colon without brackets is a bare IPv6 literal, where the last
	// colon belongs to the address: truncating there folds "fe80::1" and
	// "fe80::2" to one name, and a hop between them would keep its credentials.
	if strings.HasPrefix(host, "[") || strings.Count(host, ":") <= 1 {
		if i := strings.LastIndexByte(host, ':'); i >= 0 && strings.IndexByte(host[i:], ']') < 0 {
			host = host[:i]
		}
	}
	// Exactly one matched pair, not every bracket (strings.Trim folds "[[x]]"
	// to "x"). Two spellings must never fold to one name here.
	if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
		host = host[1 : len(host)-1]
	}
	return host
}

// trustedRedirectTarget reports whether credentials issued for initialHostname
// may still be sent to host, which may carry a port: trusted when it is that
// host or a subdomain — net/http's rule for forwarding sensitive headers.
func trustedRedirectTarget(host, initialHostname string) bool {
	target := hostnameWithoutPort(host)
	if utils.EqualFold(target, initialHostname) {
		return true
	}
	// No initial hostname means no origin to be a subdomain of, and the suffix
	// test degenerates: every host matches "", so a name ending in '.' would
	// back trusted and keep the credentials.
	if initialHostname == "" {
		return false
	}
	// The same bail-out net/http's isDomainOrSubdomain makes: a ':' or '%' means
	// this is no hostname, and the suffix test would match inside an IPv6 zone
	// identifier — "[::1%.example.com]" would come back a subdomain of it.
	if utils.IndexAny2(target, ':', '%') != -1 {
		return false
	}
	return len(target) > len(initialHostname) &&
		target[len(target)-len(initialHostname)-1] == '.' &&
		utils.HasSuffixFold(target, initialHostname)
}

// composeRedirectURL resolves a redirect target relative to the current request
// URL while rejecting suspicious payloads (e.g. control characters) and
// restricting schemes to HTTP/S so caller-provided Location headers cannot
// trigger arbitrary transports. Redirects from HTTPS to plaintext HTTP are
// rejected to prevent credentials from leaking after a TLS handshake.
//
// It returns the resolved URL along with its host, which the caller compares
// against the previous hop to decide whether origin-scoped credentials still
// apply.
// parsesAsURI reports whether fasthttp reads full as a URI at all, returning the
// reason it does not. Only Parse surfaces that; Update and UpdateBytes discard it.
func parsesAsURI(full []byte) error {
	check := fasthttp.AcquireURI()
	defer fasthttp.ReleaseURI(check)

	if err := check.Parse(nil, full); err != nil {
		return fmt.Errorf("%w: %w", fasthttp.ErrorInvalidURI, err)
	}
	return nil
}

func composeRedirectURL(base string, location []byte, disablePathNormalizing bool) (redirectURL, host string, err error) { //nolint:nonamedreturns,revive // names document the two string results; the flag is the client's path setting
	// Control bytes (C0 including HTAB, plus DEL) in a Location value are a
	// header-injection vector; utils.IndexControl scans for exactly that set
	// two words per branch instead of one byte at a time.
	if utils.IndexControl(location) != -1 {
		return "", "", fasthttp.ErrorInvalidURI
	}

	uri := fasthttp.AcquireURI()
	defer fasthttp.ReleaseURI(uri)

	uri.Update(base)
	wasHTTPS := utils.EqualFold(uri.Scheme(), httpsScheme)
	if disablePathNormalizing {
		// fasthttp.URI resolves on the decoded path, where a "%2F" the path was built with is a separator.
		next, err := escapedpath.Resolve(base, location)
		if err != nil {
			return "", "", err
		}
		uri.Update(next.String())
	} else {
		uri.UpdateBytes(location)
	}
	uri.DisablePathNormalizing = disablePathNormalizing

	// UpdateBytes resolves the reference but discards the parse error, leaving
	// whatever it had read behind: "http://example.com:abc/x" keeps the host
	// "example.com:abc" and loses the path. fasthttp's own redirect loop returned
	// that error rather than sending a second request, and a HostClient connects
	// to its fixed Addr, so following one carries the malformed Host to a server
	// that would otherwise never have been asked. Parse reports what UpdateBytes
	// swallowed, so ask it of the result.
	if err := parsesAsURI(uri.FullURI()); err != nil {
		return "", "", err
	}

	scheme := uri.Scheme()
	if len(scheme) > 0 && !utils.EqualFold(scheme, httpScheme) && !utils.EqualFold(scheme, httpsScheme) {
		return "", "", fasthttp.ErrorInvalidURI
	}

	if len(scheme) > 0 && len(uri.Host()) == 0 {
		return "", "", fasthttp.ErrorInvalidURI
	}

	if wasHTTPS && utils.EqualFold(scheme, httpScheme) {
		return "", "", ErrRedirectDowngrade
	}

	// The path was escaped as it was resolved; the query is still what the Location wrote, and it
	// goes onto the request line as it is, where "/p?x HTTP/1.1" would end the target early.
	if query := uri.QueryString(); indexQueryEscape(query, 0) < len(query) {
		uri.SetQueryStringBytes(escapeQuery(query))
	}

	return uri.String(), string(uri.Host()), nil
}

// queryEscapeTable marks the bytes a query cannot hold as they are (RFC 3986 Section 3.4): the
// space, the bytes outside ASCII and "<>\^`{|}, which are neither unreserved nor reserved
// (Section 2). The controls are marked with them, though a Location that holds one is refused.
var queryEscapeTable = func() [256]bool {
	var t [256]bool
	for c := range t {
		t[c] = c <= ' ' || c >= 0x7f
	}
	for _, c := range []byte("\"<>\\^`{|}") {
		t[c] = true
	}
	return t
}()

// indexQueryEscape returns the index of the first byte of query, from i on, that escapeQuery
// encodes, or len(query).
func indexQueryEscape(query []byte, i int) int {
	for i < len(query) && !queryEscapeTable[query[i]] {
		i++
	}
	return i
}

// escapeQuery returns a copy of query with the bytes a request-target cannot hold percent-encoded:
// no whitespace is allowed in one (RFC 9112 Section 3.2), and a sender must not generate what does
// not match the grammar (RFC 9110 Section 2.2). Every other byte stays as the Location wrote it:
// an escape is not encoded again, a reserved character keeps the meaning it has to the target, and
// a "%" that starts no escape is left to the server, as a browser leaves it.
func escapeQuery(query []byte) []byte {
	const upperHex = "0123456789ABCDEF"
	escaped := make([]byte, 0, len(query)+16)
	start := 0
	for i := indexQueryEscape(query, 0); i < len(query); i = indexQueryEscape(query, start) {
		c := query[i]
		escaped = append(escaped, query[start:i]...)
		escaped = append(escaped, '%', upperHex[c>>4], upperHex[c&0x0f])
		start = i + 1
	}
	return append(escaped, query[start:]...)
}
