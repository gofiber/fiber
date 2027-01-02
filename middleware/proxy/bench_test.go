package proxy

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/valyala/fasthttp"
)

// These benchmarks are the performance baseline: each targets a hot path.
//
// All benchmarks call b.ReportAllocs() so allocation regressions are
// caught even when ns/op is noise. They use the testing.B.Loop form
// (https://go.dev/blog/testing-b-loop): the first b.Loop() call resets
// the timer, so per-benchmark setup before the loop is excluded from
// timing without an explicit b.ResetTimer, and the loop body is kept
// safe from dead-code elimination.

func BenchmarkCurrentSecurityPolicy(b *testing.B) {
	withSecurityPolicyForTest(b, DefaultSecurityPolicy())
	b.ReportAllocs()
	for b.Loop() {
		_ = currentSecurityPolicy()
	}
}

func BenchmarkResolvePolicy_Nil(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_ = resolvePolicy(nil)
	}
}

func BenchmarkResolvePolicy_Override(b *testing.B) {
	override := DefaultSecurityPolicy()
	b.ReportAllocs()
	for b.Loop() {
		_ = resolvePolicy(&override)
	}
}

func BenchmarkSchemeAllowed_HTTPS(b *testing.B) {
	allowed := []string{schemeHTTP, schemeHTTPS}
	b.ReportAllocs()
	for b.Loop() {
		_ = schemeAllowed(schemeHTTPS, allowed)
	}
}

func BenchmarkSchemeAllowed_EmptyAllowlist(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_ = schemeAllowed(schemeHTTPS, nil)
	}
}

func BenchmarkValidateUpstream_IPLiteral(b *testing.B) {
	policy := DefaultSecurityPolicy()
	const addr = "http://203.0.113.5:8080/api/v1/widgets"
	b.ReportAllocs()
	for b.Loop() {
		if _, err := validateUpstream(addr, policy, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkValidateUpstreamForBalancer_IPLiteral(b *testing.B) {
	policy := DefaultSecurityPolicy()
	const addr = "http://203.0.113.5:8080"
	b.ReportAllocs()
	for b.Loop() {
		if _, err := validateUpstreamForBalancer(addr, policy); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkResolveRedirect_HTTPSDowngradeBlocked(b *testing.B) {
	policy := proxyTestAllowPrivatePolicy()
	location := []byte("http://example.com/landing")
	b.ReportAllocs()
	var err error
	for b.Loop() {
		_, err = resolveRedirect("https://example.com/", location, policy, nil)
	}
	// Anchor: the loop must have measured the blocked downgrade path.
	if !errors.Is(err, ErrRedirectDowngrade) {
		b.Fatalf("expected ErrRedirectDowngrade, got %v", err)
	}
}

func BenchmarkResolveRedirect_AllowedAcrossOrigin(b *testing.B) {
	policy := proxyTestAllowPrivatePolicy()
	location := []byte("https://other.example/landing")
	b.ReportAllocs()
	for b.Loop() {
		if _, err := resolveRedirect("https://example.com/", location, policy, nil); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkAmbiguousDotSegment is the judgement Do makes of every address it is given. A path is answered by a scan
// for ";" and one for "..", and spells out its escaped path only when it holds ".;" or "..".
func BenchmarkAmbiguousDotSegment(b *testing.B) {
	const base = "http://upstream.internal:8080"
	for _, tc := range []struct {
		name string
		path string
		want bool
	}{
		{"NoSemicolon", "/api/v1/users/42/orders/2024?page=2", false},
		{"SessionID", "/shop/cart/checkout;jsessionid=9F2D5E8C0A4B7D31E6C98A2B1F0D4E73", false},
		{"SessionIDEscapedPath", "/caf%C3%A9/menu%20items/page;jsessionid=9F2D5E8C0A4B7D31E6C98A2B1F0D4E73", false},
		{"SessionIDEscapedSlash", "/shop/a%2Fb/checkout;jsessionid=9F2D5E8C0A4B7D31E6C98A2B1F0D4E73", false},
		{"FileExtension", "/static/js/app.min.js", false},
		{"DotDot", "/assets/css/../img/logo.png", false},
		{"DotDotEmptySegmentAfter", "/assets/css/../img//logo.png", false},
		{"DotSegment", "/public/..;/admin/secret", true},
		{"EmptySegmentDotDot", "/public//../admin/secret", true},
	} {
		u, err := url.Parse(base + tc.path)
		if err != nil {
			b.Fatal(err)
		}
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			var got bool
			for b.Loop() {
				got = ambiguousDotSegment(u)
			}
			// Anchor: the loop must have measured the answer the case stands for.
			if got != tc.want {
				b.Fatalf("ambiguousDotSegment(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

// seedNoConnectionRequest installs the headers exercised by
// BenchmarkStripHopByHop_NoConnection. Kept as a tiny helper so the
// re-seed step inside the timed loop is a single call.
func seedNoConnectionRequest(req *fasthttp.Request) {
	req.Header.Set("X-Forwarded-For", "203.0.113.1")
	req.Header.Set("User-Agent", "bench/1.0")
}

// seedWithConnectionRequest installs the headers exercised by
// BenchmarkStripHopByHop_WithConnection, including a Connection field
// that lists a non-standard hop header so the stripping loop has real
// work to do.
func seedWithConnectionRequest(req *fasthttp.Request) {
	req.Header.Set(fiber.HeaderConnection, "X-Custom-Hop, Keep-Alive")
	req.Header.Set("X-Custom-Hop", "drop")
	req.Header.Set(fiber.HeaderProxyAuthorization, "Basic Zm9vOmJhcg==")
}

func BenchmarkStripHopByHop_NoConnection(b *testing.B) {
	req := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(req)
	b.ReportAllocs()
	for b.Loop() {
		// Re-seed outside the timed section every iteration: without
		// this, the first call removes the hop-by-hop headers and the
		// rest of the loop measures a near no-op.
		b.StopTimer()
		req.Reset()
		seedNoConnectionRequest(req)
		b.StartTimer()
		stripHopByHopRequestHeaders(req, true)
	}
}

func BenchmarkStripHopByHop_WithConnection(b *testing.B) {
	req := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(req)
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		req.Reset()
		seedWithConnectionRequest(req)
		b.StartTimer()
		stripHopByHopRequestHeaders(req, true)
	}
}

// BenchmarkKeepForwardingOrder_ManyRepeated measures the order step on the most forwarding lines it takes on,
// each name on two lines and moved by a removed line, copying the header included.
func BenchmarkKeepForwardingOrder_ManyRepeated(b *testing.B) {
	var raw strings.Builder
	fmt.Fprint(&raw, "GET / HTTP/1.1\r\nHost: example.com\r\nX-Junk: 1\r\n")
	for i := range fieldname.MaxOrderedLines {
		fmt.Fprintf(&raw, "X-Forwarded-%d: v%d\r\n", i%(fieldname.MaxOrderedLines/2), i)
	}
	var src, req fasthttp.Request
	proxyTestReadRequest(b, &src, raw.String()+"\r\n")
	src.Header.Del("X-Junk")
	b.ReportAllocs()
	for b.Loop() {
		src.Header.CopyTo(&req.Header)
		if !keepForwardingOrder(&req) {
			b.Fatal("refused")
		}
	}
}

func BenchmarkJoinUpstreamPath_RootBase(b *testing.B) {
	base := mustParseTestURL(b, "http://upstream.example")
	b.ReportAllocs()
	for b.Loop() {
		_ = joinUpstreamPath(base, "/api/v1/widgets?ids=1,2,3")
	}
}

func BenchmarkJoinUpstreamPath_PrefixBase(b *testing.B) {
	base := mustParseTestURL(b, "http://upstream.example/service")
	b.ReportAllocs()
	for b.Loop() {
		_ = joinUpstreamPath(base, "/api/v1/widgets")
	}
}

func BenchmarkJoinUpstreamPath_EscapedTarget(b *testing.B) {
	base := mustParseTestURL(b, "http://upstream.example/service")
	b.ReportAllocs()
	for b.Loop() {
		_ = joinUpstreamPath(base, "/api/a%3Bb/widgets")
	}
}

func BenchmarkJoinUpstreamPath_EscapedBase(b *testing.B) {
	base := mustParseTestURL(b, "http://upstream.example/a%3Bb")
	b.ReportAllocs()
	for b.Loop() {
		_ = joinUpstreamPath(base, "/api/c%3Bd")
	}
}

func BenchmarkIsBlockedIP_PublicV4(b *testing.B) {
	ip := net.ParseIP("203.0.113.5")
	b.ReportAllocs()
	for b.Loop() {
		_ = isBlockedIP(ip)
	}
}

// BenchmarkFollowRedirects_NoRedirect isolates the followRedirects entry
// cost — initial URL handling, request setup, and one cli.Do call that
// returns 204 (no Location). The URL arrives validated, so no validateUpstream is measured.
func BenchmarkFollowRedirects_NoRedirect(b *testing.B) {
	policy := proxyTestAllowPrivatePolicy()
	withSecurityPolicyForTest(b, policy)

	cli := &fasthttp.Client{Transport: noopRoundTripper{}}
	initialURL := mustParseTestURL(b, "http://203.0.113.5:8080/api/v1/widgets")

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	b.ReportAllocs()
	for b.Loop() {
		req.Reset()
		req.SetRequestURI(initialURL.String())
		req.Header.SetMethod(fasthttp.MethodGet)
		if err := followRedirects(cli, req, resp, 3, initialURL, policy, new(hopCaching)); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkDomainForward_HostMatchPath measures the per-request work
// that happens once DomainForward's host check matches: the handler
// closure executes from its first statement through the call into
// doActionWithPolicy. The action callback short-circuits so the
// downstream action work (cli.Do) is not measured — this isolates the
// per-request work from the one-time construction work.
func BenchmarkDomainForward_HostMatchPath(b *testing.B) {
	benchNoopUpstream(b)

	app := fiber.New()
	app.Use(DomainForward("api.example", "http://203.0.113.5:8080"))
	// The Host header set directly, so the host-match branch of DomainForward fires.
	req := apptest.Req(fiber.MethodGet, "/v1/widgets?q=1", apptest.WithHost("api.example"))
	b.ReportAllocs()
	for b.Loop() {
		resp, err := app.Test(req, fiber.TestConfig{Timeout: 1})
		if err != nil {
			b.Fatal(err)
		}
		// Close the body with the timer stopped: every iteration
		// allocates an *http.Response, and leaking the body retains
		// buffers that would skew B/op the benchmark is trying to
		// track.
		b.StopTimer()
		if cerr := resp.Body.Close(); cerr != nil {
			b.Fatal(cerr)
		}
		b.StartTimer()
	}
}

// BenchmarkDomainForward_HostMissPath measures a request DomainForward passes on to the next handler, which runs the
// host check to its end. Each host misses a different way, relative to the length of the configured domain.
func BenchmarkDomainForward_HostMissPath(b *testing.B) {
	benchNoopUpstream(b)

	app := fiber.New()
	app.Use(DomainForward("api.example.com", "http://203.0.113.5:8080"))
	app.Use(func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) })
	handler := app.Handler()
	remote := &net.TCPAddr{IP: net.IPv4(203, 0, 113, 9), Port: 40000}

	for _, bm := range []struct{ name, host string }{
		{"shorter", "example.com"},
		{"equal_length", "www.example.com"},
		{"longer", "www.api.example.com"},
		{"with_port", "www.example.com:8080"},
	} {
		b.Run(bm.name, func(b *testing.B) {
			req := benchGet(bm.host, "/v1/widgets?q=1")
			var fctx fasthttp.RequestCtx
			b.ReportAllocs()
			for b.Loop() {
				fctx.Init(req, remote, nil)
				handler(&fctx)
				if got := fctx.Response.StatusCode(); got != fasthttp.StatusNoContent {
					b.Fatalf("status = %d, want %d", got, fasthttp.StatusNoContent)
				}
			}
		})
	}
}

// benchNoopUpstream points the runtime helpers at an upstream that answers 204 without dialing.
func benchNoopUpstream(b *testing.B) {
	b.Helper()
	withSecurityPolicyForTest(b, proxyTestAllowPrivatePolicy())

	restoreGlobalProxyClient(b)
	sharedClient.Store(&fasthttp.Client{Transport: noopRoundTripper{}})
}

// benchGet returns a GET for target addressed to host.
func benchGet(host, target string) *fasthttp.Request {
	req := new(fasthttp.Request)
	req.SetRequestURI(target)
	req.Header.SetHost(host)
	return req
}

// benchProxyPath sends req through app per iteration on a bare fasthttp context; the upstream must answer 204.
// conventions:ignore bench-loop: helper inherited from main; new benchmarks keep their loop
func benchProxyPath(b *testing.B, app *fiber.App, req *fasthttp.Request) {
	b.Helper()
	handler := app.Handler()
	remote := &net.TCPAddr{IP: net.IPv4(203, 0, 113, 9), Port: 40000}

	var fctx fasthttp.RequestCtx
	b.ReportAllocs()
	for b.Loop() {
		fctx.Init(req, remote, nil)
		handler(&fctx)
		if got := fctx.Response.StatusCode(); got != fasthttp.StatusNoContent {
			b.Fatalf("status = %d, want %d", got, fasthttp.StatusNoContent)
		}
	}
}

// benchBalancer returns a Balancer to an upstream that never dials: its transport answers 204.
func benchBalancer() fiber.Handler {
	return Balancer(Config{Client: &fasthttp.LBClient{
		Timeout: time.Second,
		Clients: []fasthttp.BalancingClient{
			&fasthttp.HostClient{Addr: "203.0.113.5:8080", Transport: noopRoundTripper{}},
		},
	}})
}

// BenchmarkBalancer_ProxyPath measures a request through Balancer to an upstream that never dials.
func BenchmarkBalancer_ProxyPath(b *testing.B) {
	app := fiber.New()
	app.Use(benchBalancer())
	benchProxyPath(b, app, benchGet("api.example", "/v1/widgets?q=1"))
}

// BenchmarkBalancer_ProxyPath_ForwardingLines measures Balancer on a request off the wire whose strip moves a
// forwarding line, so the order step rewrites the lines.
func BenchmarkBalancer_ProxyPath_ForwardingLines(b *testing.B) {
	app := fiber.New(fiber.Config{
		ProxyHeader:        fiber.HeaderXForwardedFor,
		TrustProxy:         true,
		EnableIPValidation: true,
		TrustProxyConfig:   fiber.TrustProxyConfig{Proxies: []string{"203.0.113.9"}},
	})
	app.Use(benchBalancer())

	var req fasthttp.Request
	proxyTestReadRequest(b, &req, "GET /v1/widgets?q=1 HTTP/1.1\r\nHost: api.example\r\n"+
		"Connection: X-Junk\r\nX-Junk: 1\r\nX-Forwarded-For: 198.51.100.7\r\nX-Forwarded-Proto: http\r\n"+
		"X-Forwarded-For: 203.0.113.9\r\nX-Forwarded-Proto: https\r\n\r\n")
	handler := app.Handler()
	remote := &net.TCPAddr{IP: net.IPv4(203, 0, 113, 9), Port: 40000}

	var fctx fasthttp.RequestCtx
	b.ReportAllocs()
	for b.Loop() {
		fctx.Init(&req, remote, nil)
		handler(&fctx)
		if got := fctx.Response.StatusCode(); got != fasthttp.StatusNoContent {
			b.Fatalf("status = %d, want %d", got, fasthttp.StatusNoContent)
		}
	}
}

// BenchmarkBalancer_AbsoluteFormImmutable measures an absolute-form request, whose hosts Balancer compares,
// under Immutable, where reading the request line through c.OriginalURL() would copy it.
func BenchmarkBalancer_AbsoluteFormImmutable(b *testing.B) {
	app := fiber.New(fiber.Config{Immutable: true})
	app.Use(benchBalancer())
	benchProxyPath(b, app, benchGet("API.example", "http://api.example:80/v1/widgets?q=1"))
}

// BenchmarkForward_ProxyPath measures a request through Forward.
func BenchmarkForward_ProxyPath(b *testing.B) {
	benchNoopUpstream(b)

	app := fiber.New()
	app.Use(Forward("http://203.0.113.5:8080/v1/widgets"))
	benchProxyPath(b, app, benchGet("api.example", "/anything"))
}

// BenchmarkBalancerForward_ProxyPath measures a request through BalancerForward.
func BenchmarkBalancerForward_ProxyPath(b *testing.B) {
	benchNoopUpstream(b)

	app := fiber.New()
	app.Use(BalancerForward([]string{"http://203.0.113.5:8080", "http://203.0.113.6:8080"}))
	benchProxyPath(b, app, benchGet("api.example", "/v1/widgets?q=1"))
}

func BenchmarkURLRoundrobinGet(b *testing.B) {
	pool := []*url.URL{
		{Scheme: schemeHTTP, Host: "a.example"},
		{Scheme: schemeHTTP, Host: "b.example"},
		{Scheme: schemeHTTP, Host: "c.example"},
	}
	b.Run("atomic", func(b *testing.B) {
		r := &urlRoundrobin{pool: pool}
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				_ = r.get()
			}
		})
	})
	b.Run("mutex", func(b *testing.B) {
		r := &mutexURLRoundrobin{pool: pool}
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				_ = r.get()
			}
		})
	})
}

type mutexURLRoundrobin struct {
	pool []*url.URL

	current int
	sync.Mutex
}

func (r *mutexURLRoundrobin) get() *url.URL {
	r.Lock()
	defer r.Unlock()

	if r.current >= len(r.pool) {
		r.current %= len(r.pool)
	}
	result := r.pool[r.current]
	r.current++
	return result
}

// noopRoundTripper is the minimum surface for fasthttp.RoundTripper used
// by BenchmarkDomainForward_HostMatchPath. It returns 204 No Content
// without touching the network.
type noopRoundTripper struct{}

func (noopRoundTripper) RoundTrip(_ *fasthttp.HostClient, _ *fasthttp.Request, resp *fasthttp.Response) (bool, error) {
	resp.Reset()
	resp.Header.SetStatusCode(fasthttp.StatusNoContent)
	return false, nil
}

// BenchmarkForward_UpstreamHeaders forwards a response with a usual number of header lines. Only a response that holds
// header lines already needs buffers of its own for them.
func BenchmarkForward_UpstreamHeaders(b *testing.B) {
	policy := normalizePolicy(proxyTestAllowPrivatePolicy())
	cli := &fasthttp.Client{Transport: roundTripperFunc(func(_ *fasthttp.Request, res *fasthttp.Response) error {
		for _, name := range []string{
			"Cache-Control", "Etag", "Last-Modified", "Vary", "X-Content-Type-Options", "X-Frame-Options",
			"Referrer-Policy", "Strict-Transport-Security", "X-Request-Id", "X-Runtime", "Accept-Ranges", "Age",
		} {
			res.Header.Set(name, "upstream-value")
		}
		return nil
	})}
	send := func(cli *fasthttp.Client, req *fasthttp.Request, res *fasthttp.Response, _ *url.URL) error {
		return cli.Do(req, res)
	}
	for _, preset := range []bool{false, true} {
		b.Run(fmt.Sprintf("HeaderSetBefore=%t", preset), func(b *testing.B) {
			app := fiber.New()
			app.Get("/", func(c fiber.Ctx) error {
				if preset {
					c.Set("X-First", "first")
				}
				return doActionWithPolicy(c, "http://203.0.113.5/", policy, nil, send, cli)
			})
			handler := app.Handler()
			var ctx fasthttp.RequestCtx
			ctx.Request.Header.SetMethod(fiber.MethodGet)
			ctx.Request.SetRequestURI("/")
			b.ReportAllocs()
			for b.Loop() {
				ctx.Response.Reset()
				handler(&ctx)
			}
			if ctx.Response.StatusCode() != fiber.StatusOK || len(ctx.Response.Header.Peek("X-Runtime")) == 0 {
				b.Fatalf("unexpected response: %s", ctx.Response.String())
			}
		})
	}
}
