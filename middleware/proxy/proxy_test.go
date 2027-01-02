package proxy

import (
	"bufio"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	clientpkg "github.com/gofiber/fiber/v3/client"
	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/tlstest"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/fiber/v3/middleware/compress"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/valyala/fasthttp"
)

// TestMain relaxes the proxy security policy for the whole suite so the
// existing loopback-based tests continue to work. Tests that exercise
// the secure defaults install their own policy in their own scope.
func TestMain(m *testing.M) {
	WithSecurityPolicy(proxyTestAllowPrivatePolicy())
	m.Run()
}

func startServer(app *fiber.App, ln net.Listener) {
	go func() {
		err := app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true})
		if err != nil {
			panic(err)
		}
	}()
}

func createProxyTestServer(t *testing.T, handler fiber.Handler, network, address string) (target *fiber.App, addr string) { //nolint:nonamedreturns // gocritic unnamedResult prefers naming returned target app and address for readability
	t.Helper()

	target = fiber.New()
	target.Get("/", handler)

	ln, err := net.Listen(network, address)
	require.NoError(t, err)

	addr = ln.Addr().String()

	startServer(target, ln)

	return target, addr
}

func createProxyTestServerIPv4(t *testing.T, handler fiber.Handler) (target *fiber.App, addr string) { //nolint:nonamedreturns // gocritic unnamedResult prefers naming returned target app and address for readability
	t.Helper()
	return createProxyTestServer(t, handler, fiber.NetworkTCP4, "127.0.0.1:0")
}

func createProxyTestServerIPv6(t *testing.T, handler fiber.Handler) (target *fiber.App, addr string) { //nolint:nonamedreturns // gocritic unnamedResult prefers naming returned target app and address for readability
	t.Helper()

	// Skip instead of failing on hosts without IPv6 support (e.g. some CI containers).
	probe, err := net.Listen(fiber.NetworkTCP6, "[::1]:0")
	if err != nil {
		t.Skipf("skipping: IPv6 is not available: %v", err)
	}
	require.NoError(t, probe.Close())

	return createProxyTestServer(t, handler, fiber.NetworkTCP6, "[::1]:0")
}

// proxyTestListen returns a loopback TCP listener on a free port, for a server the test starts.
func proxyTestListen(t *testing.T) net.Listener {
	t.Helper()

	ln, err := net.Listen(fiber.NetworkTCP4, "127.0.0.1:0")
	require.NoError(t, err)
	return ln
}

func createRedirectServer(t *testing.T) string {
	t.Helper()
	app := fiber.New()

	var addr string
	app.Get("/", func(c fiber.Ctx) error {
		c.Location("http://" + addr + "/final")
		return c.Status(fiber.StatusMovedPermanently).SendString("redirect")
	})
	app.Get("/final", func(c fiber.Ctx) error { return c.SendString("final") })

	ln := proxyTestListen(t)
	t.Cleanup(func() {
		ln.Close() //nolint:errcheck // It is fine to ignore the error here
	})
	addr = ln.Addr().String()

	startServer(app, ln)

	return addr
}

func restoreGlobalProxyClient(tb testing.TB) {
	tb.Helper()

	prev := sharedClient.Load()
	tb.Cleanup(func() { WithClient(prev) })
}

// proxyTestAllowPrivatePolicy returns the default security policy with private
// upstream addresses allowed, which the loopback servers of the tests need.
func proxyTestAllowPrivatePolicy() SecurityPolicy {
	policy := DefaultSecurityPolicy()
	policy.AllowPrivateIPs = true
	return policy
}

// proxyTestTLSListener returns a loopback TCP listener that speaks TLS with the
// test certificate, to serve an app behind.
func proxyTestTLSListener(t *testing.T) net.Listener {
	t.Helper()

	tlsConf, _, err := tlstest.GetTLSConfigs()
	require.NoError(t, err)
	return tls.NewListener(proxyTestListen(t), tlsConf)
}

// proxyTestTLSClient returns a client that reaches a server presenting the test
// certificate, which it does not verify.
func proxyTestTLSClient() *clientpkg.Client {
	client := clientpkg.New()
	client.SetTimeout(5 * time.Second)
	client.TLSConfig().InsecureSkipVerify = true
	return client
}

// proxyTestExpectGet gets target with client and requires the status 200 and
// the given body.
func proxyTestExpectGet(t *testing.T, client *clientpkg.Client, target, body string) {
	t.Helper()

	resp, err := client.Get(target)
	require.NoError(t, err)
	defer resp.Close()
	require.Equal(t, fiber.StatusOK, resp.StatusCode(), string(resp.Body()))
	require.Equal(t, body, string(resp.Body()))
}

// proxyTestExpectGetOverTLS serves app behind a TLS listener and requires a GET of it, from a client
// that trusts the test certificate, to answer 200 with the given body.
func proxyTestExpectGetOverTLS(t *testing.T, app *fiber.App, body string) {
	t.Helper()

	ln := proxyTestTLSListener(t)
	startServer(app, ln)
	proxyTestExpectGet(t, proxyTestTLSClient(), "https://"+ln.Addr().String(), body)
}

// proxyTestRedirectUpstream starts an upstream that answers every request with a 302 to location and
// returns its address.
func proxyTestRedirectUpstream(t *testing.T, location string) string {
	t.Helper()

	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
		c.Location(location)
		return c.SendStatus(fiber.StatusFound)
	})
	return addr
}

// proxyTestFieldLinesUpstream starts an upstream that answers body and hands
// the field lines of the request that match names (see matchingFieldLines) to
// the returned channel, which holds the one request a test sends it.
func proxyTestFieldLinesUpstream(t *testing.T, body string, names ...string) (addr string, seen <-chan []string) { //nolint:nonamedreturns // gocritic unnamedResult prefers naming the returned address and channel for readability
	t.Helper()

	lines := make(chan []string, 1)
	_, addr = createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
		lines <- matchingFieldLines(c, names...)
		return c.SendString(body)
	})
	return addr, lines
}

// rawGet starts the request of a client that GETs "/" from example.com, which the header lines of a test follow.
const rawGet = "GET / HTTP/1.1\r\nHost: example.com\r\n"

// connectionNames returns a Connection value of n names.
func connectionNames(n int) string { return utils.TrimRight(strings.Repeat("a,", n), ',') }

func Test_Proxy_DefaultClient_MaxConnsPerHost(t *testing.T) {
	t.Parallel()
	require.Equal(t, defaultMaxConnsPerHost, sharedClient.Load().MaxConnsPerHost)
}

// Test_Proxy_Balancer_LeavesConfiguredClientAlone pins that Balancer does not write to a host client
// that already has DisablePathNormalizing: another goroutine may be reading it (run under -race).
func Test_Proxy_Balancer_LeavesConfiguredClientAlone(t *testing.T) {
	t.Parallel()
	hc := &fasthttp.HostClient{Addr: "127.0.0.1:1", DisablePathNormalizing: true}
	var reads atomic.Int64
	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Go(func() {
		for !stop.Load() {
			if hc.DisablePathNormalizing {
				reads.Add(1)
			}
		}
	})
	t.Cleanup(func() {
		stop.Store(true)
		wg.Wait()
	})
	readsMoreThan := func(n int64) func() bool { return func() bool { return reads.Load() > n } }

	require.Eventually(t, readsMoreThan(0), 5*time.Second, time.Millisecond, "the reader is running before the build")

	Balancer(Config{Client: &fasthttp.LBClient{Clients: []fasthttp.BalancingClient{hc}}})

	require.Eventually(t, readsMoreThan(reads.Load()+1000), 5*time.Second, time.Millisecond, "and is still reading after it")
}

func Test_Proxy_ConfigDefault_MaxConnsPerHost(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		set  int // Config.MaxConnsPerHost, 0 to leave it unset
		want int
	}{
		{name: "default", want: defaultMaxConnsPerHost},
		{name: "override", set: 2048, want: 2048},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := configDefault(Config{Servers: []string{"127.0.0.1"}, MaxConnsPerHost: tc.set})
			require.Equal(t, tc.want, cfg.MaxConnsPerHost)
		})
	}
}

// Without a server to forward to there is nothing a request could be sent to, so
// the constructors stop at startup.
func Test_Proxy_EmptyServersPanic(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		build func()
		name  string
	}{
		{name: "Balancer with empty Servers", build: func() { Balancer(Config{Servers: []string{}}) }},
		{name: "Balancer with empty Config", build: func() { Balancer(Config{}) }},
		// No default upstream exists, so Balancer() stops at startup, as Balancer(Config{}) does.
		{name: "Balancer without arguments", build: func() { Balancer() }},
		{name: "BalancerForward with empty servers", build: func() { BalancerForward([]string{}) }},
		// Neither Servers nor a Client override is supplied.
		{name: "configDefault with neither Servers nor Client", build: func() { configDefault(Config{}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.PanicsWithValue(t, "Servers cannot be empty", tc.build)
		})
	}
}

func Test_Proxy_Next(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(Balancer(Config{Servers: []string{"127.0.0.1"}, Next: func(_ fiber.Ctx) bool { return true }}))

	apptest.Expect(t, app, "/", fiber.StatusNotFound)
}

// Each row starts an upstream that answers 418, checks that it does, and has a
// Balancer reach it from an app of its own.
func Test_Proxy_Balancer_Upstream(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		server    func(*testing.T, fiber.Handler) (*fiber.App, string)
		client    func(addr string) *fasthttp.LBClient // the Balancer's Client, which replaces Servers, when set
		name      string
		appCfg    []fiber.Config
		status    int
		dualStack bool // Config.DialDualStack
	}{
		{name: "IPv4", server: createProxyTestServerIPv4, status: fiber.StatusTeapot},
		{name: "IPv6", server: createProxyTestServerIPv6, status: fiber.StatusInternalServerError},
		{
			name: "IPv6 with DialDualStack", server: createProxyTestServerIPv6, dualStack: true,
			status: fiber.StatusTeapot,
		},
		{
			name: "IPv4 with DialDualStack", server: createProxyTestServerIPv4, dualStack: true,
			status: fiber.StatusTeapot,
		},
		{
			name:   "custom LBClient",
			server: createProxyTestServerIPv4,
			client: func(addr string) *fasthttp.LBClient {
				return &fasthttp.LBClient{
					Clients: []fasthttp.BalancingClient{
						&fasthttp.HostClient{NoDefaultUserAgentHeader: true, DisablePathNormalizing: true, Addr: addr},
					},
					Timeout: time.Second,
				}
			},
			status: fiber.StatusTeapot,
		},
		{
			name: "immutable app", server: createProxyTestServerIPv4, appCfg: []fiber.Config{{Immutable: true}},
			status: fiber.StatusTeapot,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			target, addr := tc.server(t, func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusTeapot) })

			resp := apptest.Do(t, target, "/", fiber.TestConfig{Timeout: 2 * time.Second, FailOnTimeout: true})
			require.Equal(t, fiber.StatusTeapot, resp.StatusCode)

			cfg := Config{Servers: []string{addr}, DialDualStack: tc.dualStack}
			if tc.client != nil {
				cfg = Config{Client: tc.client(addr)}
			}
			app := fiber.New(tc.appCfg...)
			app.Use(Balancer(cfg))

			apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHost(addr)), tc.status)
		})
	}
}

// The balancer does not speak TLS itself, but the request must still reach the upstream as https.
func Test_Proxy_Balancer_WithTlsConfig(t *testing.T) {
	t.Parallel()
	ln := proxyTestTLSListener(t)

	upstream := fiber.New()
	upstream.Get("/tlsbalancer", func(c fiber.Ctx) error { return c.SendString("tls balancer") })
	startServer(upstream, ln)

	app := fiber.New()
	// disable certificate verification in Balancer
	app.Use(Balancer(Config{
		Servers:   []string{"https://" + ln.Addr().String()},
		TLSConfig: &tls.Config{InsecureSkipVerify: true},
	}))

	resp := apptest.Do(t, app, "/tlsbalancer", fiber.TestConfig{Timeout: 5 * time.Second, FailOnTimeout: true})
	body := apptest.Body(t, resp)
	require.Equal(t, fiber.StatusOK, resp.StatusCode, body)
	require.Equal(t, "tls balancer", body)
}

// The other way round: the balancer sits behind a TLS listener and its upstream is plain HTTP.
func Test_Proxy_Balancer_PlainUpstreamBehindTLS(t *testing.T) {
	t.Parallel()
	_, upstreamAddr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error { return c.SendString("plain upstream") })

	app := fiber.New()
	app.Use(Balancer(Config{Servers: []string{"http://" + upstreamAddr}}))

	proxyTestExpectGetOverTLS(t, app, "plain upstream")
}

// Each upstream of a mixed list is reached with its own scheme, whichever one the request arrived on.
func Test_Proxy_Balancer_MixedSchemes(t *testing.T) {
	t.Parallel()
	_, plainAddr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error { return c.SendString("plain") })
	ln := proxyTestTLSListener(t)
	secure := fiber.New()
	secure.Get("/", func(c fiber.Ctx) error { return c.SendString("secure") })
	startServer(secure, ln)

	app := fiber.New()
	app.Use(Balancer(Config{
		Servers:   []string{"http://" + plainAddr, "https://" + ln.Addr().String()},
		TLSConfig: &tls.Config{InsecureSkipVerify: true},
	}))

	seen := map[string]int{}
	for range 6 {
		resp := apptest.Do(t, app, "/", fiber.TestConfig{Timeout: 5 * time.Second, FailOnTimeout: true})
		body := apptest.Body(t, resp)
		require.Equal(t, fiber.StatusOK, resp.StatusCode, body)
		seen[body]++
	}
	require.Equal(t, map[string]int{"plain": 3, "secure": 3}, seen)
}

func Test_Proxy_Balancer_EmptyClientPanicsAtStartup(t *testing.T) {
	t.Parallel()
	// fasthttp would panic on the first request, and nothing above the handler recovers it.
	require.PanicsWithValue(t, "Client.Clients cannot be empty", func() {
		Balancer(Config{Client: &fasthttp.LBClient{}})
	})
}

func Test_Proxy_Forward_WithTlsConfig_To_Http(t *testing.T) {
	t.Parallel()
	_, targetAddr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error { return c.SendString("hello from target") })

	app := fiber.New()
	app.Use(Forward("http://" + targetAddr))

	proxyTestExpectGetOverTLS(t, app, "hello from target")
}

// Test_Proxy_DoRedirects_AppliesSchemePerHopBehindTLS pins that every hop is sent with the scheme of
// its own URL: a copied hop would keep the TLS mark of the gateway's request and speak TLS to plain HTTP.
func Test_Proxy_DoRedirects_AppliesSchemePerHopBehindTLS(t *testing.T) {
	t.Parallel()
	_, finalAddr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error { return c.SendString("final") })
	redirectAddr := proxyTestRedirectUpstream(t, "http://"+finalAddr+"/")

	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error { return DoRedirects(c, "http://"+redirectAddr+"/", 3) })

	proxyTestExpectGetOverTLS(t, app, "final")
}

// Test_Proxy_DoRedirects_StreamedRequestBody pins that a method-keeping redirect of a streamed
// request (StreamRequestBody) is followed when the first hop left the whole body in memory.
func Test_Proxy_DoRedirects_StreamedRequestBody(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		body       string
		wantBody   string
		wantStatus int
		wantFinals int32
	}{
		{name: "empty", wantStatus: fiber.StatusOK, wantBody: "POST:0", wantFinals: 1},
		{name: "small", body: "payload", wantStatus: fiber.StatusOK, wantBody: "POST:7", wantFinals: 1},
		{name: "more than is read ahead", body: strings.Repeat("a", 8*1024+1), wantStatus: fiber.StatusInternalServerError, wantBody: fasthttp.ErrRedirectBodyStream.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var finals atomic.Int32 // requests that reached the target of the redirect
			upstream := fiber.New()
			ln := proxyTestListen(t)
			addr := ln.Addr().String()
			upstream.Post("/start", func(c fiber.Ctx) error {
				return c.Redirect().Status(fiber.StatusTemporaryRedirect).To("http://" + addr + "/final")
			})
			upstream.Post("/final", func(c fiber.Ctx) error {
				finals.Add(1)
				return c.SendString(c.Method() + ":" + strconv.Itoa(len(c.Body())))
			})
			startServer(upstream, ln)

			app := fiber.New(fiber.Config{StreamRequestBody: true})
			app.Post("/", func(c fiber.Ctx) error { return DoRedirects(c, "http://"+addr+"/start", 3) })

			req := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader(tc.body))
			req.Header.Set(fiber.HeaderContentLength, strconv.Itoa(len(tc.body)))
			resp := apptest.Do(t, app, req, fiber.TestConfig{Timeout: 5 * time.Second, FailOnTimeout: true})
			defer func() { require.NoError(t, resp.Body.Close()) }()

			body := apptest.Body(t, resp)
			require.Equal(t, tc.wantStatus, resp.StatusCode)
			require.Equal(t, tc.wantBody, body)
			require.Equal(t, tc.wantFinals, finals.Load(), "requests that reached the target of the redirect")
		})
	}
}

// Test_Proxy_StreamedRequestBodyIsSentWholeOrNot pins what a handler that tries another upstream sends of a body which the
// server streams (StreamRequestBody): all of it if the server had read it ahead, or nothing, and not the part of it that
// the first upstream left behind.
func Test_Proxy_StreamedRequestBodyIsSentWholeOrNot(t *testing.T) {
	t.Parallel()
	failing := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) //nolint:errcheck // it fails in any case
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(failing.Close)
	upstream := fiber.New()
	upstream.Use(func(c fiber.Ctx) error { return c.SendString(strconv.Itoa(len(c.Body()))) })
	working := listenUpstream(t, upstream)
	small, large := strings.Repeat("a", 100), strings.Repeat("a", 50_000)
	for name, tc := range map[string]struct {
		change func(c fiber.Ctx)
		body   string
		want   string
		status int
		chunks bool
	}{
		"small":    {body: small, want: "100", status: fiber.StatusOK},
		"large":    {body: large, want: errUploadSent.Error(), status: fiber.StatusInternalServerError},
		"chunked":  {body: small, chunks: true, want: errUploadSent.Error(), status: fiber.StatusInternalServerError},
		"replaced": {body: large, want: "3", status: fiber.StatusOK, change: func(c fiber.Ctx) { c.Request().SetBodyString("new") }},
	} {
		for helper, send := range map[string]func(addr string) fiber.Handler{
			"Do":       func(addr string) fiber.Handler { return func(c fiber.Ctx) error { return Do(c, "http://"+addr) } },
			"Balancer": func(addr string) fiber.Handler { return Balancer(Config{Servers: []string{addr}}) },
		} {
			t.Run(name+"/"+helper, func(t *testing.T) {
				t.Parallel()
				first, second := send(failing.Listener.Addr().String()), send(working)
				app := fiber.New(fiber.Config{StreamRequestBody: true})
				app.Post("/", func(c fiber.Ctx) error {
					require.Error(t, first(c))
					if tc.change != nil {
						tc.change(c)
					}
					return second(c)
				})
				req := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader(tc.body))
				if tc.chunks {
					req.ContentLength, req.TransferEncoding = -1, []string{"chunked"}
				}
				resp := apptest.Do(t, app, req, fiber.TestConfig{Timeout: 5 * time.Second, FailOnTimeout: true})
				require.Equal(t, tc.want, apptest.Body(t, resp))
				require.Equal(t, tc.status, resp.StatusCode)
			})
		}
	}
}

// Test_Proxy_ModifyResponseSetsTheNextRequestBody pins that another exchange sends the body that ModifyResponse has set on
// the request, although the first one has read the streamed body.
func Test_Proxy_ModifyResponseSetsTheNextRequestBody(t *testing.T) {
	t.Parallel()
	upstream := fiber.New()
	upstream.Use(func(c fiber.Ctx) error { return c.SendString(strconv.Itoa(len(c.Body()))) })
	addr := listenUpstream(t, upstream)
	app := fiber.New(fiber.Config{StreamRequestBody: true})
	first := Balancer(Config{Servers: []string{addr}, ModifyResponse: func(c fiber.Ctx) error {
		c.Request().SetBodyString("new")
		return nil
	}})
	app.Post("/", func(c fiber.Ctx) error { return errors.Join(first(c), Do(c, "http://"+addr)) })
	apptest.ExpectBody(t, app, httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader(strings.Repeat("a", 50_000))), fiber.StatusOK, "3")
}

// A small streamed upload is still the body of the request for the middleware in front once it was forwarded.
func Test_Proxy_KeepsSmallStreamedBody(t *testing.T) {
	t.Parallel()
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error { return c.SendString("forwarded") })
	for name, handler := range map[string]fiber.Handler{
		"Forward": Forward("http://" + addr), "Balancer": Balancer(Config{Servers: []string{addr}}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{StreamRequestBody: true})
			app.Post("/", func(c fiber.Ctx) error {
				if err := c.Next(); err != nil {
					return err
				}
				return c.Status(fiber.StatusOK).Send(c.Request().Body())
			}, handler)
			req := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader("payload"))
			apptest.ExpectBody(t, app, req, fiber.StatusOK, "payload")
		})
	}
}

func Test_Proxy_Forward(t *testing.T) {
	t.Parallel()
	for _, tc := range []realIPHandler{
		{name: "Forward", build: func(addr string) fiber.Handler { return Forward("http://" + addr) }},
		{name: "BalancerForward", build: func(addr string) fiber.Handler { return BalancerForward([]string{addr}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error { return c.SendString("forwarded") })
			app.Use(tc.build(addr))

			apptest.ExpectBody(t, app, "/", fiber.StatusOK, "forwarded")
		})
	}
}

func Test_Proxy_SendsOverriddenMethod(t *testing.T) {
	t.Parallel()
	for _, tc := range realIPHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			upstream := fiber.New()
			upstream.Use(func(c fiber.Ctx) error { return c.SendString(c.Method()) })

			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Method(c.Get("X-HTTP-Method-Override"))
				return c.Next()
			})
			app.Post("/articles", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusUnauthorized) })
			app.Get("/articles", tc.build(listenUpstream(t, upstream)))

			req := httptest.NewRequest(fiber.MethodPost, "http://example.com/articles", strings.NewReader("text"))
			apptest.Expect(t, app, req, fiber.StatusUnauthorized)

			req = httptest.NewRequest(fiber.MethodPost, "http://example.com/articles", strings.NewReader("text"))
			req.Header.Set("X-HTTP-Method-Override", fiber.MethodGet)
			apptest.ExpectBody(t, app, req, fiber.StatusOK, fiber.MethodGet)
		})
	}
}

// A refused request replays the Use chain; forwarded, the upstream ran it with
// an empty body while the client was told 413.
func Test_Proxy_RefusedRequestIsNotForwarded(t *testing.T) {
	t.Parallel()
	for _, tc := range realIPHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var executed atomic.Int32
			upstream := fiber.New()
			upstream.Use(func(c fiber.Ctx) error {
				executed.Add(1)
				return c.SendString("executed")
			})
			app := fiber.New(fiber.Config{BodyLimit: 8})
			app.Use(tc.build(listenUpstream(t, upstream)))

			refused := httptest.NewRequest(fiber.MethodPost, "http://example.com/transfer", strings.NewReader(strings.Repeat("x", 64)))
			_, err := app.Test(refused)
			require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge)
			require.Zero(t, executed.Load())

			accepted := httptest.NewRequest(fiber.MethodPost, "http://example.com/transfer", strings.NewReader("ok"))
			apptest.Expect(t, app, accepted, fiber.StatusOK)
			require.Equal(t, int32(1), executed.Load())
		})
	}
}

// A helper that an ErrorHandler calls, or that runs on a copy of a request, is in no chain it could pass the request on in.
func Test_Proxy_RefusedRequestOutsideAChain(t *testing.T) {
	t.Parallel()
	for _, tc := range realIPHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var executed atomic.Int32
			upstream := fiber.New()
			upstream.Use(func(c fiber.Ctx) error {
				executed.Add(1)
				return c.SendString("forwarded")
			})
			forward := tc.build(listenUpstream(t, upstream))

			app := fiber.New(fiber.Config{
				BodyLimit:    8,
				ErrorHandler: func(c fiber.Ctx, _ error) error { return forward(c) },
			})
			raw := "POST /x HTTP/1.1\r\nHost: example.com\r\nContent-Length: 64\r\n\r\n"
			require.NotContains(t, sendRefused(t, app, raw), "forwarded")

			app = fiber.New(fiber.Config{BodyLimit: 8})
			results := make(chan error, 1)
			app.Use(func(c fiber.Ctx) error {
				kept := fiber.CopyCtx(c)
				defer kept.Release()
				cc, done := kept.Ctx()
				defer done()
				results <- forward(cc)
				return c.Next()
			})
			require.NotContains(t, sendRefused(t, app, raw), "forwarded")
			require.ErrorIs(t, apptest.Recv(t, results, 5*time.Second), fiber.ErrNotFound)
			require.Zero(t, executed.Load())
		})
	}
}

// sendRefused sends raw over a connection to app and returns what the client reads until the server closes it.
func sendRefused(t *testing.T, app *fiber.App, raw string) string {
	t.Helper()
	conn, err := net.Dial("tcp", listenUpstream(t, app))
	require.NoError(t, err)
	defer conn.Close() //nolint:errcheck // best-effort close
	_, err = io.WriteString(conn, raw)
	require.NoError(t, err)
	answer, err := io.ReadAll(conn)
	require.NoError(t, err)
	return string(answer)
}

// Test_Proxy_RealIPOverwritesClientClaims checks that every helper that writes
// X-Real-IP leaves the upstream exactly one line, the address Fiber saw, however
// many lines the client sent.
//
// The forwarders overwrite X-Real-IP so the upstream can attribute the request to
// the peer Fiber actually saw. Header.Set replaces the first field line with a
// given name and leaves any others in place, so a client that sends the header
// twice used to keep one of its own values on the wire — and the upstream, which
// may read the last line or join the pair per RFC 9110 Section 5.2, would
// attribute the request to an address the client chose.
func Test_Proxy_RealIPOverwritesClientClaims(t *testing.T) {
	t.Parallel()
	for _, handler := range realIPHandlers() {
		for _, claim := range []struct {
			name       string
			connection string // the Connection header, not sent when empty
			values     []string
		}{
			{name: "one spoofed line", values: []string{"10.0.0.1"}},
			{name: "two spoofed lines", values: []string{"7.7.7.7", "8.8.8.8"}},
			// A client naming X-Real-IP in Connection does not have the line this
			// hop writes removed: the listing is applied to the request as
			// received, and X-Real-IP is this hop's to write.
			{name: "named in Connection", connection: "X-Real-IP", values: []string{"7.7.7.7"}},
		} {
			t.Run(handler.name+" "+claim.name, func(t *testing.T) {
				t.Parallel()
				addr, seen := proxyTestFieldLinesUpstream(t, "OK", realIPHeader)

				app := fiber.New()
				app.Use(handler.build(addr))

				req := apptest.Req(fiber.MethodGet, "/", apptest.WithHost("example.com"))
				for _, value := range claim.values {
					req.Header.Add("X-Real-IP", value)
				}
				if claim.connection != "" {
					req.Header.Set(fiber.HeaderConnection, claim.connection)
				}

				apptest.Expect(t, app, req, fiber.StatusOK)
				// app.Test injects 0.0.0.0 as the remote address.
				require.Equal(t, []string{"X-Real-Ip=0.0.0.0"}, <-seen)
			})
		}
	}
}

// Test_Proxy_Forward_RealIPFromProxyHeader pins that replacing X-Real-IP does
// not destroy the value it is derived from.
//
// With Config.ProxyHeader set to "X-Real-IP", c.IP() reads that very header, so
// deleting it before resolving the address left the upstream with an empty
// X-Real-IP instead of the client's.
func Test_Proxy_Forward_RealIPFromProxyHeader(t *testing.T) {
	t.Parallel()
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
		seen := c.Request().Header.PeekAll("X-Real-IP")
		out := make([]string, 0, len(seen))
		for _, v := range seen {
			out = append(out, string(v))
		}
		return c.SendString(strings.Join(out, "|"))
	})

	app := fiber.New(fiber.Config{
		TrustProxy:       true,
		TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0/0"}},
		ProxyHeader:      "X-Real-IP",
	})
	app.Use(Forward("http://" + addr))

	req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Real-IP", "203.0.113.9"))

	apptest.ExpectBody(t, app, req, fiber.StatusOK, "203.0.113.9")
}

// realIPHandler names one of the helpers that write X-Real-IP, with a
// constructor taking the upstream address.
type realIPHandler struct {
	build func(addr string) fiber.Handler
	name  string
}

// realIPHandlers returns every helper that writes X-Real-IP. DomainForward is
// built for example.com, so requests carry that Host.
func realIPHandlers() []realIPHandler {
	return []realIPHandler{
		{name: "Forward", build: func(addr string) fiber.Handler { return Forward("http://" + addr) }},
		{name: "DomainForward", build: func(addr string) fiber.Handler { return DomainForward("example.com", "http://"+addr) }},
		{name: "BalancerForward", build: func(addr string) fiber.Handler { return BalancerForward([]string{"http://" + addr}) }},
		{name: "Balancer", build: func(addr string) fiber.Handler { return Balancer(Config{Servers: []string{addr}}) }},
	}
}

// Test_Proxy_ConnectionCannotRemoveRealIPWhateverTheCase is the same under
// DisableHeaderNormalizing, where the listing and the field arrive spelled as
// the client sent them.
func Test_Proxy_ConnectionCannotRemoveRealIPWhateverTheCase(t *testing.T) {
	t.Parallel()
	for _, tc := range realIPHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			addr, seen := proxyTestFieldLinesUpstream(t, "upstream", realIPHeader)

			app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
			app.Use(tc.build(addr))

			body := sendRawUnnormalized(t, app, "GET / HTTP/1.1\r\nHost: example.com\r\n"+
				"connection: x-real-ip\r\n"+
				"x-real-ip: 7.7.7.7\r\n\r\n")
			require.Equal(t, "upstream", body)

			lines := <-seen
			require.Len(t, lines, 1, "exactly one X-Real-IP reaches the upstream: %v", lines)
			require.NotContains(t, lines[0], "7.7.7.7")
		})
	}
}

// Test_Proxy_ConnectionCannotRemoveForwardingHeaders checks that the fields an
// application writes about the client before the proxy runs are not the
// client's to remove by naming them in Connection, while any other field it
// names there still is, as RFC 9110 §7.6.1 asks.
func Test_Proxy_ConnectionCannotRemoveForwardingHeaders(t *testing.T) {
	t.Parallel()
	const (
		clientIP  = "203.0.113.9"
		forwarded = "for=203.0.113.9;proto=https"
	)

	for _, tc := range realIPHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			addr, seen := proxyTestFieldLinesUpstream(t, "OK", fiber.HeaderXForwardedFor, fiber.HeaderXForwardedHost,
				fiber.HeaderXForwardedProto, fiber.HeaderForwarded, "X-Gateway-Policy")

			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				h := &c.Request().Header
				h.Set(fiber.HeaderXForwardedFor, clientIP)
				h.Set(fiber.HeaderXForwardedHost, "app.example")
				h.Set(fiber.HeaderXForwardedProto, "https")
				h.Set(fiber.HeaderForwarded, forwarded)
				h.Set("X-Gateway-Policy", "read-only")
				return c.Next()
			})
			app.Use(tc.build(addr))

			req := apptest.Req(fiber.MethodGet, "/", apptest.WithHost("example.com"),
				apptest.WithHeader(fiber.HeaderConnection,
					"X-Forwarded-For, X-Forwarded-Host, X-Forwarded-Proto, Forwarded, X-Gateway-Policy"))

			apptest.Expect(t, app, req, fiber.StatusOK)
			require.ElementsMatch(t, []string{
				"X-Forwarded-For=" + clientIP,
				"X-Forwarded-Host=app.example",
				"X-Forwarded-Proto=https",
				"Forwarded=" + forwarded,
			}, <-seen, "the forwarding fields reach the upstream; X-Gateway-Policy, which the listing may remove, does not")
		})
	}
}

// Test_Proxy_MarksEarlyData pins that the upstream is told of a request which an HTTP/3 server in front of FiberApp has got as
// early data, so that it can refuse one that may be replayed (RFC 8470 Section 5.1), and that the request stays as it came.
func Test_Proxy_MarksEarlyData(t *testing.T) {
	t.Parallel()
	for _, tc := range trailerHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			addr, seen := proxyTestFieldLinesUpstream(t, "OK", fiber.HeaderEarlyData)
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				require.Empty(t, c.Get(fiber.HeaderEarlyData))
				return err
			}, tc.build(addr))
			r := apptest.Req(fiber.MethodGet, "https://example.com/")
			r.ProtoMajor, r.TLS = 3, new(tls.ConnectionState)
			adaptor.FiberApp(app)(httptest.NewRecorder(), r)
			require.Equal(t, []string{"Early-Data=1"}, apptest.Recv(t, seen, 5*time.Second, "nothing was forwarded"))
		})
	}
}

// Test_Proxy_ConnectionCannotRemoveEarlyData checks that Early-Data reaches the upstream although the client lists it in
// Connection: an intermediary MUST NOT remove it, and it MUST NOT be listed there (RFC 8470 Section 5.1).
func Test_Proxy_ConnectionCannotRemoveEarlyData(t *testing.T) {
	t.Parallel()
	for _, tc := range trailerHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			addr, seen := proxyTestFieldLinesUpstream(t, "OK", fiber.HeaderEarlyData)
			app := fiber.New()
			app.Use(tc.build(addr))
			req := apptest.Req(fiber.MethodGet, "/", apptest.WithHost("example.com"),
				apptest.WithHeader(fiber.HeaderEarlyData, "1"), apptest.WithHeader(fiber.HeaderConnection, "early-data"))
			apptest.Expect(t, app, req, fiber.StatusOK)
			require.Equal(t, []string{"Early-Data=1"}, <-seen)
		})
	}
}

// Test_Proxy_ConnectionListLimit checks that a request listing more names in
// Connection than the proxy removes one by one is refused, not forwarded.
func Test_Proxy_ConnectionListLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range realIPHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var forwarded atomic.Int32
			_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
				forwarded.Add(1)
				return c.SendStatus(fiber.StatusOK)
			})

			app := fiber.New()
			app.Use(tc.build(addr))

			const tooLarge = fiber.StatusRequestHeaderFieldsTooLarge
			for _, tt := range []struct {
				lines  []string
				status int
			}{
				{lines: []string{connectionNames(maxConnectionOptions)}, status: fiber.StatusOK},
				{lines: []string{connectionNames(maxConnectionOptions + 1)}, status: tooLarge},
				{lines: []string{connectionNames(maxConnectionOptions), "a"}, status: tooLarge},
			} {
				req := apptest.Req(fiber.MethodGet, "/", apptest.WithHost("example.com"))
				for _, line := range tt.lines {
					req.Header.Add(fiber.HeaderConnection, line)
				}
				apptest.Expect(t, app, req, tt.status)
			}
			require.Equal(t, int32(1), forwarded.Load())
		})
	}
}

// caseSpellings returns n spellings of name, a lower-case token, that differ
// from it and from each other only in case.
func caseSpellings(name string, n int) []string {
	var out []string
	for mask := 1; len(out) < n && mask < 1<<len(name); mask++ {
		b := []byte(name)
		for i := range b {
			if mask&(1<<i) != 0 && b[i] >= 'a' && b[i] <= 'z' {
				b[i] -= 'a' - 'A'
			}
		}
		if s := string(b); s != name && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// Test_Proxy_ConnectionListLimitCountsSpellings checks that under
// DisableHeaderNormalizing each other spelling of a removed name counts against
// the limit like a listed name, as each costs another scan, while a name
// repeated in one spelling costs once.
func Test_Proxy_ConnectionListLimitCountsSpellings(t *testing.T) {
	t.Parallel()
	addr, seen := proxyTestFieldLinesUpstream(t, "", "X-Abcdef", fiber.HeaderUpgrade)

	app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
	app.Use(Forward("http://" + addr))

	repeated := slices.Repeat([]string{"X-ABCDEF"}, 200)
	for _, tt := range []struct {
		name       string
		connection string
		lines      []string
		status     int
	}{
		// The listed name takes one of the budget.
		{name: "within", connection: "x-abcdef", lines: caseSpellings("x-abcdef", maxConnectionOptions-1), status: fiber.StatusOK},
		{name: "beyond", connection: "x-abcdef", lines: caseSpellings("x-abcdef", maxConnectionOptions), status: fiber.StatusRequestHeaderFieldsTooLarge},
		{name: "repeated", connection: "x-abcdef", lines: repeated, status: fiber.StatusOK},
		{name: "hop-by-hop", lines: caseSpellings("upgrade", 2*maxConnectionOptions), status: fiber.StatusRequestHeaderFieldsTooLarge},
	} {
		req := apptest.Req(fiber.MethodGet, "/")
		if tt.connection != "" {
			req.Header[fiber.HeaderConnection] = []string{tt.connection}
		}
		for _, k := range tt.lines {
			// Assigned rather than added, which would canonicalize the key.
			req.Header[k] = append(req.Header[k], "v")
		}
		resp := apptest.Do(t, app, req)
		require.Equal(t, tt.status, resp.StatusCode, tt.name)
		if tt.status == fiber.StatusOK {
			require.Empty(t, <-seen, tt.name)
		}
	}
}

// Test_Proxy_RealIPSpellingLimit checks that under DisableHeaderNormalizing a
// request spelling X-Real-IP in more ways than the proxy removes one by one is
// refused, not forwarded.
func Test_Proxy_RealIPSpellingLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range realIPHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			addr, seen := proxyTestFieldLinesUpstream(t, "", realIPHeader)

			app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
			app.Use(tc.build(addr))

			for n, status := range map[int]int{
				maxConnectionOptions:     fiber.StatusOK,
				maxConnectionOptions + 1: fiber.StatusRequestHeaderFieldsTooLarge,
			} {
				spellings := caseSpellings("x-real-ip", n)
				require.NotContains(t, spellings, realIPHeader, "every spelling counts")
				req := apptest.Req(fiber.MethodGet, "/", apptest.WithHost("example.com"))
				for _, k := range spellings {
					// Assigned rather than added, which would canonicalize the key.
					req.Header[k] = []string{"6.6.6.6"}
				}
				apptest.Expect(t, app, req, status)
				if status == fiber.StatusOK {
					require.Len(t, <-seen, 1)
				}
			}
		})
	}
}

// Test_Proxy_ResponseConnectionListLimit checks that a response listing more
// names in Connection than the request may is answered with 502, and that none
// of the upstream's fields go out with it.
func Test_Proxy_ResponseConnectionListLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range realIPHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
				n, err := strconv.Atoi(c.Get("X-Count"))
				if err != nil {
					return fiber.ErrBadRequest
				}
				c.Set(fiber.HeaderConnection, connectionNames(n))
				c.Set("X-Upstream", "1")
				return c.SendString("upstream")
			})

			app := fiber.New()
			app.Use(tc.build(addr))

			for n, status := range map[int]int{
				maxConnectionOptions:     fiber.StatusOK,
				maxConnectionOptions + 1: fiber.StatusBadGateway,
			} {
				req := apptest.Req(fiber.MethodGet, "/", apptest.WithHost("example.com"),
					apptest.WithHeader("X-Count", strconv.Itoa(n)))
				resp := apptest.Expect(t, app, req, status)
				require.Equal(t, status == fiber.StatusOK, resp.Header.Get("X-Upstream") == "1")
			}
		})
	}
}

// Test_Proxy_ResponseSpellingLimit checks the same budget against an upstream
// whose fields the client keeps as sent: each other spelling of a hop-by-hop
// name costs a scan, a name repeated in one spelling costs once.
func Test_Proxy_ResponseSpellingLimit(t *testing.T) {
	t.Parallel()
	upstream := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
	upstream.Get("/", func(c fiber.Ctx) error {
		n, err := strconv.Atoi(c.Get("X-Count"))
		if err != nil {
			return fiber.ErrBadRequest
		}
		for _, k := range caseSpellings("upgrade", n) {
			c.Response().Header.Add(k, "v")
		}
		for range 100 {
			c.Response().Header.Add("keep-alive", "v")
		}
		return c.SendString("upstream")
	})

	app := fiber.New()
	app.Use(Forward("http://"+listenUpstream(t, upstream), &fasthttp.Client{DisableHeaderNamesNormalizing: true}))

	for n, status := range map[int]int{3: fiber.StatusOK, 2*maxConnectionOptions + 1: fiber.StatusBadGateway} {
		req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Count", strconv.Itoa(n)))
		resp := apptest.Expect(t, app, req, status)
		require.Empty(t, resp.Header.Values(fiber.HeaderUpgrade))
		require.Empty(t, resp.Header.Values(fiber.HeaderKeepAlive))
	}
}

// Test_Proxy_RealIPOutlivesTheTrailerReturn checks that the address written
// into X-Real-IP is the one the request carried when the field it was read
// from is deleted before the write. Removing Trailer returned the received
// trailer fields to the header section, where fasthttp reuses the buffers of
// the lines deleted before them, so an address still aliasing such a buffer
// read as whatever trailer landed on it.
func Test_Proxy_RealIPOutlivesTheTrailerReturn(t *testing.T) {
	t.Parallel()
	for _, tc := range realIPHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			addr, seen := proxyTestFieldLinesUpstream(t, "upstream", realIPHeader)

			app := fiber.New(fiber.Config{
				TrustProxy:       true,
				TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0/0"}},
				ProxyHeader:      "CF-Connecting-IP",
			})
			app.Use(tc.build(addr))

			// The peer names the proxy header in Connection, so that field is
			// deleted before Trailer is, and sends enough trailer fields for
			// one of them to land on its buffer. A GET, since that is the
			// route the upstream serves; a body on it is framed all the same.
			body := sendRaw(t, app, "GET / HTTP/1.1\r\nHost: example.com\r\n"+
				"CF-Connecting-IP: 203.0.113.5\r\n"+
				"Connection: CF-Connecting-IP\r\n"+
				"Transfer-Encoding: chunked\r\n\r\n"+
				"5\r\nhello\r\n0\r\n"+
				"X-A: 192.168.1.1\r\nX-B: 192.168.1.1\r\nX-C: 192.168.1.1\r\n\r\n")
			require.Equal(t, "upstream", body)
			require.Equal(t, []string{"X-Real-Ip=203.0.113.5"}, <-seen)
		})
	}
}

// trailerHandlers returns every helper that strips the hop-by-hop fields.
func trailerHandlers() []realIPHandler {
	return append(realIPHandlers(), realIPHandler{name: "Do", build: func(addr string) fiber.Handler {
		return func(c fiber.Ctx) error { return Do(c, "http://"+addr) }
	}})
}

// Test_Proxy_TrailerDoesNotBecomeHeader checks that a field sent after the last
// chunk does not reach the upstream as a header line, which removing Trailer
// alone made it.
func Test_Proxy_TrailerDoesNotBecomeHeader(t *testing.T) {
	t.Parallel()
	const owned = "X-Remote-User"

	for _, tc := range trailerHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			seen := make(chan []string, 1)
			_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
				lines := matchingFieldLines(c, owned, fiber.HeaderUserAgent, fiber.HeaderTrailer, "X-Kept")
				for _, key := range c.Request().Header.PeekTrailerKeys() {
					lines = append(lines, "trailer "+string(key))
				}
				seen <- append(lines, string(c.Body()))
				return c.SendString("upstream")
			})

			app := fiber.New()
			app.Use(tc.build(addr))

			for _, tt := range []struct {
				send    func(*testing.T, *fiber.App, string) string
				name    string
				head    string
				trailer string
			}{
				{name: "unannounced", trailer: owned + ": admin"},
				{name: "announced", head: "Trailer: " + owned + "\r\n", trailer: owned + ": admin"},
				{name: "listed", head: "Connection: Trailer\r\n", trailer: owned + ": admin"},
				{name: "repeated", trailer: owned + ": admin\r\n" + owned + ": root"},
				{name: "own slot", trailer: "User-Agent: late"},
				{name: "as spelled", send: sendRawUnnormalized, head: "trailer: x-remote-user\r\n", trailer: "x-remote-user: admin"},
			} {
				send := tt.send
				if send == nil {
					send = sendRaw
				}
				body := send(t, app, rawGet+"X-Kept: early\r\n"+tt.head+
					"Transfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n"+tt.trailer+"\r\n\r\n")
				require.Equal(t, "upstream", body, tt.name)
				require.ElementsMatch(t, []string{"X-Kept=early", "hello"}, <-seen, tt.name)
			}
		})
	}
}

// Test_Proxy_TrailerDropKeepsHeaderLines checks that dropping the trailer section
// keeps the header lines that share its names, and a header the application
// writes under a name the client announced.
func Test_Proxy_TrailerDropKeepsHeaderLines(t *testing.T) {
	t.Parallel()
	for _, tc := range trailerHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
				lines := matchingFieldLines(c, fiber.HeaderForwarded, "X-Remote-User", fiber.HeaderUserAgent)
				slices.Sort(lines)
				return c.SendString(strings.Join(lines, ","))
			})

			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Request().Header.Set(fiber.HeaderForwarded, "for=192.0.2.1")
				return c.Next()
			})
			app.Use(tc.build(addr))

			const (
				chunked = "Transfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n"
				written = "Forwarded=for=192.0.2.1"
			)
			for raw, want := range map[string]string{
				rawGet + "\r\n":                                       written,
				rawGet + "Trailer: Forwarded\r\n\r\n":                 written,
				rawGet + chunked + "Forwarded: for=127.0.0.1\r\n\r\n": written,
				rawGet + "X-Remote-User: alice\r\n" + chunked +
					"X-Remote-User: admin\r\n\r\n": written + ",X-Remote-User=alice",
				rawGet + "User-Agent: early\r\n" + chunked +
					"User-Agent: late\r\n\r\n": written + ",User-Agent=early",
			} {
				require.Equal(t, want, sendRaw(t, app, raw), raw)
			}
		})
	}
}

// Test_Proxy_TrailerSectionWhateverThePolicy checks that a trailer section the request still holds is dropped
// before it goes upstream, or refused above fieldname.MaxTrailers names, with the hop-by-hop fields kept too.
func Test_Proxy_TrailerSectionWhateverThePolicy(t *testing.T) {
	t.Parallel()
	// Not a Fiber app, which would drop the section or refuse the request itself.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "header=%q trailer=%d", r.Header.Values(fiber.HeaderTrailer), len(r.Trailer))
	}))
	t.Cleanup(upstream.Close)
	addr := upstream.Listener.Addr().String()
	announced := make([]string, fieldname.MaxTrailers+1)
	for i := range announced {
		announced[i] = "X-" + strconv.Itoa(i)
	}
	names := strings.Join(announced, ", ")

	for _, keep := range []bool{false, true} {
		t.Run(fmt.Sprintf("keep=%v", keep), func(t *testing.T) {
			t.Parallel()
			policy := proxyTestAllowPrivatePolicy()
			policy.KeepHopByHopHeaders = keep
			for name, handler := range proxyTestHandlersUnder(addr, policy, nil) {
				app := fiber.New()
				app.Use(func(c fiber.Ctx) error {
					// Announced after the router dropped the client's, as only the application can.
					if err := c.Request().Header.AddTrailer(c.Get("X-Announce")); err != nil {
						return err
					}
					return c.Next()
				})
				app.Get("/", handler)

				for announce, want := range map[string]int{"X-T": fiber.StatusOK, names: fiber.StatusRequestHeaderFieldsTooLarge} {
					req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Announce", announce))
					resp := apptest.Do(t, app, req)
					body := apptest.Body(t, resp)
					require.Equal(t, want, resp.StatusCode, name+" "+body)
					if want == fiber.StatusOK {
						require.Equal(t, "header=[] trailer=0", body, name)
					}
				}
			}
		})
	}
}

// proxyTestHandlersUnder returns the Balancer and the Forward handler proxying to addr under
// policy, each running after, when given, once the upstream answered: as Balancer's
// ModifyResponse, and after Forward returns.
func proxyTestHandlersUnder(addr string, policy SecurityPolicy, after fiber.Handler) map[string]fiber.Handler {
	return map[string]fiber.Handler{
		"Balancer": Balancer(Config{Servers: []string{addr}, SecurityPolicy: &policy, ModifyResponse: after}),
		"Forward": func(c fiber.Ctx) error {
			if err := forwardWithRealIP(c, "http://"+addr, normalizePolicy(policy)); err != nil || after == nil {
				return err
			}
			return after(c)
		},
	}
}

// proxyTestBalancingClient is a BalancingClient of the caller's own type, which Balancer cannot ask whether it
// streams response bodies.
type proxyTestBalancingClient struct {
	*fasthttp.HostClient
}

// proxyTestMemoryClient is a BalancingClient of the caller's own type that answers from memory, through the
// response's buffer or with a raw body, and sends the body as the response holds it.
type proxyTestMemoryClient struct {
	sent chan<- []byte
	body []byte
	raw  bool
}

func (c proxyTestMemoryClient) DoDeadline(_ *fasthttp.Request, resp *fasthttp.Response, _ time.Time) error {
	resp.SetStatusCode(fiber.StatusOK)
	if c.raw {
		resp.SetBodyRaw(c.body)
	} else {
		resp.SetBody(c.body)
	}
	c.sent <- resp.Body()
	return nil
}

func (proxyTestMemoryClient) PendingRequests() int { return 0 }

// Test_Proxy_Balancer_CustomClientBodyMoved checks that a body a client of the caller's own type buffers reaches
// the response whole and in place: the buffer moves over rather than being copied. A raw body arrives whole too,
// copied by fasthttp's SwapBody.
func Test_Proxy_Balancer_CustomClientBodyMoved(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		raw  bool
	}{{name: "buffered"}, {name: "raw", raw: true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := []byte(strings.Repeat("upstream ", 1024))
			sent, adopted := make(chan []byte, 1), make(chan []byte, 1)
			app := fiber.New()
			app.Use(Balancer(Config{
				Client: &fasthttp.LBClient{Clients: []fasthttp.BalancingClient{
					proxyTestMemoryClient{sent: sent, body: body, raw: tc.raw},
				}},
				ModifyResponse: func(c fiber.Ctx) error { adopted <- c.Response().Body(); return nil },
			}))

			apptest.ExpectBody(t, app, "/", fiber.StatusOK, string(body))
			set, got := apptest.Recv(t, sent, time.Second), apptest.Recv(t, adopted, time.Second)
			if tc.raw {
				require.Equal(t, body, got)
				return
			}
			require.Same(t, &set[0], &got[0], "the body was copied")
		})
	}
}

// proxyTestStreamingTransport is a Transport that has every response body streamed, whatever its Client says.
type proxyTestStreamingTransport struct{}

func (proxyTestStreamingTransport) RoundTrip(hc *fasthttp.HostClient, req *fasthttp.Request, resp *fasthttp.Response) (bool, error) {
	resp.StreamBody = true
	return fasthttp.DefaultTransport.RoundTrip(hc, req, resp)
}

// proxyTestUnsaidStreamingClients returns clients that stream through their ConfigureClient hook or Transport while
// their StreamResponseBody says they do not.
func proxyTestUnsaidStreamingClients(bound int) map[string]*fasthttp.Client {
	return map[string]*fasthttp.Client{
		"its ConfigureClient hook": {
			MaxResponseBodySize: bound,
			ConfigureClient:     func(hc *fasthttp.HostClient) error { hc.StreamResponseBody = true; return nil },
		},
		"its Transport": {MaxResponseBodySize: bound, Transport: proxyTestStreamingTransport{}},
	}
}

// Test_Proxy_StreamsResponses pins which clients have their responses read into one of the proxy's own: one that
// streams, saying so or not, guarded or not, and not a plain one, which fills the response directly.
func Test_Proxy_StreamsResponses(t *testing.T) {
	t.Parallel()
	clients := proxyTestUnsaidStreamingClients(0)
	clients["its field"] = &fasthttp.Client{StreamResponseBody: true}
	for name, cli := range clients {
		require.True(t, streamsResponses(cli), name)
		ensureClientGuarded(cli)
		require.True(t, streamsResponses(cli), name+", guarded")
	}
	plain := &fasthttp.Client{ReadTimeout: time.Second}
	require.False(t, streamsResponses(plain))
	ensureClientGuarded(plain)
	require.False(t, streamsResponses(plain), "guarded")
	require.False(t, streamsResponses(defaultClient))
}

// proxyTestStreamingHandlersUnder is proxyTestHandlersUnder for clients that stream response bodies: Balancer
// with a HostClient of its own, bare or behind a type of the caller's, Forward and Do with a Client, Do with a
// Client that streams without saying so (proxyTestUnsaidStreamingClients), and Do with the response set to stream.
func proxyTestStreamingHandlersUnder(addr string, policy SecurityPolicy, after fiber.Handler) map[string]fiber.Handler {
	streaming := &fasthttp.Client{StreamResponseBody: true}
	do := func(c fiber.Ctx, cli *fasthttp.Client) error {
		send := func(cli *fasthttp.Client, req *fasthttp.Request, res *fasthttp.Response, _ *url.URL) error {
			return cli.Do(req, res)
		}
		if err := doActionWithPolicy(c, "http://"+addr, normalizePolicy(policy), nil, send, cli); err != nil || after == nil {
			return err
		}
		return after(c)
	}
	handlers := map[string]fiber.Handler{
		"Balancer streaming": Balancer(Config{
			Client:         &fasthttp.LBClient{Clients: []fasthttp.BalancingClient{&fasthttp.HostClient{Addr: addr, StreamResponseBody: true}}},
			SecurityPolicy: &policy,
			ModifyResponse: after,
		}),
		"Balancer streaming behind a custom client": Balancer(Config{
			Client: &fasthttp.LBClient{Clients: []fasthttp.BalancingClient{
				proxyTestBalancingClient{&fasthttp.HostClient{Addr: addr, StreamResponseBody: true}},
			}},
			SecurityPolicy: &policy,
			ModifyResponse: after,
		}),
		"Forward streaming": func(c fiber.Ctx) error {
			if err := forwardWithRealIP(c, "http://"+addr, normalizePolicy(policy), streaming); err != nil || after == nil {
				return err
			}
			return after(c)
		},
		"Do streaming": func(c fiber.Ctx) error { return do(c, streaming) },
		"Do with a streamed response": func(c fiber.Ctx) error {
			c.Response().StreamBody = true
			return do(c, &fasthttp.Client{})
		},
	}
	for by, cli := range proxyTestUnsaidStreamingClients(0) {
		handlers["Do streaming by "+by] = func(c fiber.Ctx) error { return do(c, cli) }
	}
	return handlers
}

func Test_Proxy_UpstreamNonFinalResponseRefused(t *testing.T) {
	t.Parallel()
	// Not a Fiber app: the status line goes out as the request names it, which no server writes for a status below 100.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer conn.Close() //nolint:errcheck // It is fine to ignore the error here
		fmt.Fprintf(conn, "HTTP/1.1 %s\r\nX-Kept: header\r\nUpgrade: websocket\r\nConnection: close\r\nContent-Length: 2\r\n\r\nok", r.Header.Get("X-Status"))
	}))
	t.Cleanup(upstream.Close)
	addr := upstream.Listener.Addr().String()

	for _, keep := range []bool{false, true} {
		t.Run(fmt.Sprintf("keep=%v", keep), func(t *testing.T) {
			t.Parallel()
			policy := proxyTestAllowPrivatePolicy()
			policy.KeepHopByHopHeaders = keep
			hookRan := func(c fiber.Ctx) error { c.Set("X-Hook", "ran"); return nil }
			handlers := proxyTestHandlersUnder(addr, policy, hookRan)
			maps.Copy(handlers, proxyTestStreamingHandlersUnder(addr, policy, hookRan))
			for name, handler := range handlers {
				app := fiber.New()
				app.Get("/", handler)
				// With Upgrade, which the upstream is sent when the policy keeps the hop-by-hop headers.
				get := func(status string) *http.Request {
					return apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Status", status),
						apptest.WithHeader(fiber.HeaderUpgrade, "websocket"), apptest.WithHeader(fiber.HeaderConnection, "Upgrade"))
				}

				resp := apptest.ExpectBody(t, app, get("200 OK"), fiber.StatusOK, "ok")
				require.Equal(t, "header", resp.Header.Get("X-Kept"), name)
				require.Equal(t, "ran", resp.Header.Get("X-Hook"), name)

				apptest.ExpectBody(t, app, get("599 Top Of The Range"), 599, "ok")
				for _, status := range []string{"101 Switching Protocols", "099 Below The Range", "600 Past The Range"} {
					resp = apptest.Expect(t, app, get(status), fiber.StatusBadGateway)
					for _, dropped := range []string{"X-Kept", "X-Hook", fiber.HeaderUpgrade} {
						require.Empty(t, resp.Header.Values(dropped), name+" "+status+" "+dropped)
					}
				}
			}
		})
	}
}

// A 2xx answer to CONNECT says that the connection is a tunnel from there on (RFC 9110 §9.3.6). The proxy does not
// tunnel, and a front end that starts relaying bytes on such an answer would hand its client a raw connection to
// this server: it is refused as a 101 is, with none of the upstream's fields, while any other answer to CONNECT and
// a 2xx to another method are relayed.
func Test_Proxy_UpstreamTunnelAnswerRefused(t *testing.T) {
	t.Parallel()
	// Not a Fiber app: net/http answers a CONNECT with a path as it does any request, with the status asked for.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, err := strconv.Atoi(r.Header.Get("X-Status"))
		if err != nil {
			status = http.StatusInternalServerError
		}
		w.Header().Set("X-Kept", "header")
		w.Header().Set("X-Method", r.Method)
		switch r.URL.Path {
		case "/moved":
			w.Header().Set(fiber.HeaderLocation, "/landed")
			status = http.StatusSeeOther
		case "/landed":
			status = http.StatusOK
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(upstream.Close)
	addr := upstream.Listener.Addr().String()
	const authority, refused = "example.com:443", fiber.StatusBadGateway
	// the method, the target and the status the upstream is to answer with
	const request = "%s %s HTTP/1.1\r\nHost: example.com:443\r\nX-Status: %d\r\nContent-Length: 0\r\n\r\n"

	// A 303 sends the next hop as a GET, whose 200 would still answer the CONNECT that arrived.
	t.Run("redirected", func(t *testing.T) {
		t.Parallel()
		policy := normalizePolicy(proxyTestAllowPrivatePolicy())
		app := fiber.New()
		app.Use(func(c fiber.Ctx) error {
			var carried hopCaching
			return doActionWithPolicy(c, "http://"+addr+"/moved", policy, nil,
				func(cli *fasthttp.Client, req *fasthttp.Request, resp *fasthttp.Response, u *url.URL) error {
					return followRedirects(cli, req, resp, 3, u, policy, &carried)
				})
		})
		// the POST is the control: its hop is a GET too, and the 200 that answers it is relayed
		for method, want := range map[string]int{fiber.MethodConnect: refused, fiber.MethodPost: fiber.StatusOK} {
			resp := serveParsed(t, app, proxyTestRequest(t), fmt.Sprintf(request, method, "/rpc", 0))
			require.Equal(t, want, resp.StatusCode(), method)
			require.Equal(t, want == fiber.StatusOK, string(resp.Header.Peek("X-Method")) == fiber.MethodGet, method)
		}
	})

	// A request ModifyRequest sends as a CONNECT is one for the upstream. fasthttp's client takes a 2xx to it for a
	// tunnel and leaves the body unread: relayed, the answer would promise the client a body that never comes.
	t.Run("sent as CONNECT by ModifyRequest", func(t *testing.T) {
		t.Parallel()
		policy := proxyTestAllowPrivatePolicy()
		asConnect := func(c fiber.Ctx) error { c.Request().Header.SetMethod(fiber.MethodConnect); return nil }
		app := fiber.New()
		app.Use(Balancer(Config{Servers: []string{addr}, SecurityPolicy: &policy, ModifyRequest: asConnect}))
		for status, want := range map[int]int{200: refused, 404: 404} {
			resp := serveParsed(t, app, proxyTestRequest(t), fmt.Sprintf(request, fiber.MethodGet, "/rpc", status))
			require.Equal(t, want, resp.StatusCode(), status)
			require.Equal(t, want == status, string(resp.Header.Peek("X-Method")) == fiber.MethodConnect, status)
		}
	})

	rows := []struct {
		name, method, target string
		status, want         int
	}{
		{name: "CONNECT answered 200", method: fiber.MethodConnect, target: authority, status: 200, want: refused},
		{name: "CONNECT answered 204", method: fiber.MethodConnect, target: authority, status: 204, want: refused},
		{name: "CONNECT answered 299", method: fiber.MethodConnect, target: authority, status: 299, want: refused},
		{name: "CONNECT /rpc answered 200", method: fiber.MethodConnect, target: "/rpc", status: 200, want: refused},
		{name: "CONNECT answered 302", method: fiber.MethodConnect, target: authority, status: 302, want: 302},
		{name: "CONNECT answered 405", method: fiber.MethodConnect, target: authority, status: 405, want: 405},
		{name: "GET answered 200", method: fiber.MethodGet, target: "/" + authority, status: 200, want: 200},
		{name: "POST answered 204", method: fiber.MethodPost, target: "/" + authority, status: 204, want: 204},
	}

	for _, keep := range []bool{false, true} {
		policy := proxyTestAllowPrivatePolicy()
		policy.KeepHopByHopHeaders = keep
		hookRan := func(c fiber.Ctx) error { c.Set("X-Hook", "ran"); return nil }
		handlers := proxyTestHandlersUnder(addr, policy, hookRan)
		maps.Copy(handlers, proxyTestStreamingHandlersUnder(addr, policy, hookRan))
		for name, handler := range handlers {
			app := fiber.New()
			app.Use(handler)
			for _, row := range rows {
				t.Run(fmt.Sprintf("keep=%v/%s/%s", keep, name, row.name), func(t *testing.T) {
					t.Parallel()
					raw := fmt.Sprintf(request, row.method, row.target, row.status)
					resp := serveParsed(t, app, proxyTestRequest(t), raw)
					require.Equal(t, row.want, resp.StatusCode())
					// relayed, the answer has the upstream's fields and went through the hook; refused, neither
					kept, hook, method := "", "", ""
					if row.want == row.status {
						kept, hook, method = "header", "ran", row.method
					}
					require.Equal(t, kept, string(resp.Header.Peek("X-Kept")))
					require.Equal(t, hook, string(resp.Header.Peek("X-Hook")))
					require.Equal(t, method, string(resp.Header.Peek("X-Method")))
				})
			}
		}
	}
}

// Test_Proxy_UpstreamTrailerSectionDropped checks that the trailer section of an upstream response reaches the
// client neither as trailers nor as header lines, announced or not, whatever the hop-by-hop policy and whether
// the client buffers the response or streams it, and that a section naming more than fieldname.MaxTrailers
// fields is a 502 carrying none of the upstream's fields.
func Test_Proxy_UpstreamTrailerSectionDropped(t *testing.T) {
	t.Parallel()
	// Not a Fiber app: net/http writes the trailer section of a chunked response.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Kept", "header")
		if r.Header.Get("X-Sized") != "" {
			// A body of known size, which a client that streams response bodies buffers all the same.
			w.Header().Set("Content-Length", "2")
			fmt.Fprint(w, "ok")
			return
		}
		if r.Header.Get("X-No-Type") != "" {
			// No Content-Type, which the app is set not to add one for.
			w.Header()["Content-Type"] = nil
			fmt.Fprint(w, "ok")
			return
		}
		w.Header().Set(fiber.HeaderTrailer, "X-Trail")
		// X-Many asks for fieldname.MaxTrailers more fields, announced in Trailer or not.
		many := r.Header.Get("X-Many")
		if many == "announced" {
			for i := range fieldname.MaxTrailers {
				w.Header().Add(fiber.HeaderTrailer, "X-"+strconv.Itoa(i))
			}
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "ok")
		w.Header().Set("X-Trail", "promoted")
		w.Header().Set(http.TrailerPrefix+"X-Unannounced", "u2")
		for i := 0; many != "" && i < fieldname.MaxTrailers; i++ {
			name := "X-" + strconv.Itoa(i)
			if many == "unannounced" {
				name = http.TrailerPrefix + name
			}
			w.Header().Set(name, "v")
		}
	}))
	t.Cleanup(upstream.Close)
	addr := upstream.Listener.Addr().String()

	for _, keep := range []bool{false, true} {
		t.Run(fmt.Sprintf("keep=%v", keep), func(t *testing.T) {
			t.Parallel()
			policy := proxyTestAllowPrivatePolicy()
			policy.KeepHopByHopHeaders = keep
			// A hook, like a Do caller, sees the response without its trailer section.
			hookSaw := func(c fiber.Ctx) error {
				c.Set("X-Hook", fmt.Sprintf("%d:%s", len(c.Response().Header.PeekTrailerKeys()), c.Response().Header.Peek("X-Trail")))
				return nil
			}
			handlers := map[string]fiber.Handler{}
			streaming := proxyTestStreamingHandlersUnder(addr, policy, hookSaw)
			maps.Copy(handlers, proxyTestHandlersUnder(addr, policy, hookSaw))
			maps.Copy(handlers, streaming)
			for name, handler := range handlers {
				app := fiber.New(fiber.Config{DisableDefaultContentType: true})
				app.Get("/", handler)

				resp := apptest.ExpectBody(t, app, "/", fiber.StatusOK, "ok")
				require.Equal(t, "header", resp.Header.Get("X-Kept"), name)
				require.Equal(t, "0:", resp.Header.Get("X-Hook"), name)
				for _, dropped := range []string{"X-Trail", "X-Unannounced", fiber.HeaderTrailer} {
					require.Empty(t, resp.Header.Values(dropped), name+" "+dropped)
				}
				require.Empty(t, resp.Trailer, name)

				for _, many := range []string{"announced", "unannounced"} {
					req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Many", many))
					if _, streams := streaming[name]; streams && many == "unannounced" {
						// Received once the body has been read, with the response of the proxy's own.
						resp = apptest.ExpectBody(t, app, req, fiber.StatusOK, "ok")
						require.Equal(t, "0:", resp.Header.Get("X-Hook"), name+" "+many)
						require.Empty(t, resp.Trailer, name+" "+many)
						continue
					}
					resp = apptest.Expect(t, app, req, fiber.StatusBadGateway)
					require.Empty(t, resp.Header.Values("X-Kept"), name+" "+many)
				}

				resp = apptest.ExpectBody(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Sized", "1")), fiber.StatusOK, "ok")
				require.Equal(t, "header", resp.Header.Get("X-Kept"), name)
				require.Equal(t, "0:", resp.Header.Get("X-Hook"), name)

				// No body to stream: the response is buffered, by a client that streams as well.
				resp = apptest.ExpectBody(t, app, apptest.Req(fiber.MethodHead, "/"), fiber.StatusOK, "")
				require.Equal(t, "header", resp.Header.Get("X-Kept"), name)
				require.Equal(t, "0:", resp.Header.Get("X-Hook"), name)

				// The app's choice of no default Content-Type holds for a response read into one of the proxy's own.
				resp = apptest.ExpectBody(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-No-Type", "1")), fiber.StatusOK, "ok")
				require.Empty(t, resp.Header.Values(fiber.HeaderContentType), name)
			}
		})
	}
}

// Test_Proxy_StreamedBodyTrailerSection checks that the trailer section of a streamed body
// reaches the upstream neither as header lines nor as trailers, and does not take the
// place of a header written once the body has been read, whatever the hop-by-hop policy.
func Test_Proxy_StreamedBodyTrailerSection(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, "body=%s header=%q trailer=%q", body, r.Header.Values("X-User"), r.Trailer.Values("X-User"))
	}))
	t.Cleanup(upstream.Close)

	var many strings.Builder
	for i := range fieldname.MaxTrailers - 1 {
		fmt.Fprintf(&many, "X-T%d: v\r\n", i)
	}

	for _, keep := range []bool{false, true} {
		t.Run(fmt.Sprintf("keep=%v", keep), func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{StreamRequestBody: true})
			balancer := Balancer(Config{
				Servers:        []string{upstream.Listener.Addr().String()},
				SecurityPolicy: &SecurityPolicy{AllowPrivateIPs: true, KeepHopByHopHeaders: keep},
			})
			app.Post("/forward", balancer)
			app.Post("/read", func(c fiber.Ctx) error {
				c.Body()
				c.Request().Header.Set("X-User", "alice")
				return c.Next()
			}, balancer)
			appAddr := listenUpstream(t, app)

			exchange := func(path, head, trailers string) (int, string) {
				conn, err := net.Dial(fiber.NetworkTCP4, appAddr)
				require.NoError(t, err)
				require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
				_, err = conn.Write([]byte("POST " + path + " HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n" + head +
					"Transfer-Encoding: chunked\r\n\r\n2\r\nhi\r\n0\r\n" + trailers + "X-User: x\r\n\r\n"))
				require.NoError(t, err)
				resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
				require.NoError(t, err)
				body := apptest.Body(t, resp)
				require.NoError(t, resp.Body.Close())
				require.NoError(t, conn.Close())
				return resp.StatusCode, body
			}

			for _, tc := range []struct{ head, forwarded, trailers string }{
				{head: "", forwarded: `[]`},
				{head: "X-User: admin\r\n", forwarded: `["admin"]`},
				{head: "X-User: admin\r\nTrailer: X-User\r\n", forwarded: `["admin"]`},
				{head: "X-User: admin\r\n", forwarded: `["admin"]`, trailers: many.String()},
			} {
				for path, want := range map[string]string{
					"/forward": "body=hi header=" + tc.forwarded + " trailer=[]",
					"/read":    `body=hi header=["alice"] trailer=[]`,
				} {
					_, body := exchange(path, tc.head, tc.trailers)
					require.Equal(t, want, body, path+" "+tc.head)
				}
			}

			// One name past the cap fails the body read and drops the section all the same: the proxy answers 431,
			// also after a handler that read the body and went on, since the failed read sticks to the stream.
			over := many.String() + "X-T15: v\r\n"
			for _, path := range []string{"/forward", "/read"} {
				status, body := exchange(path, "X-User: admin\r\n", over)
				require.Equal(t, fiber.StatusRequestHeaderFieldsTooLarge, status, path+" "+body)
			}
		})
	}
}

// Test_Proxy_ForwardingLinesKeepReceivedOrder checks that a client's forwarding line and the one a front
// proxy appended reach the upstream in the order received: after fasthttp removed a line in front of them,
// after the application added a forwarding line before the proxy, or removed a line in ModifyRequest. A
// request with more forwarding lines than the order is kept for is refused.
func Test_Proxy_ForwardingLinesKeepReceivedOrder(t *testing.T) {
	t.Parallel()
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error { return c.SendString(forwardingLinesByName(c)) })
	// The edits of the application are tried with the first two heads.
	heads := []struct{ name, head string }{
		{"empty chunked body", "Transfer-Encoding: chunked\r\n" + forwardingLines + "\r\n0\r\n\r\n"},
		{"connection listed", "X-Junk: 1\r\nConnection: X-Junk\r\n" + forwardingLines + "\r\n"},
		{"hop-by-hop", "Keep-Alive: timeout=5\r\n" + forwardingLines + "\r\n"},
		{"real ip", "X-Real-IP: 192.0.2.1\r\n" + forwardingLines + "\r\n"},
	}
	const added = "X-Forwarded-For=6.6.6.6,X-Forwarded-For=203.0.113.7,X-Forwarded-For=127.0.0.1," +
		"X-Forwarded-Proto=http,X-Forwarded-Proto=https,X-Url-Scheme=http,X-Url-Scheme=https"
	var tooMany strings.Builder
	for i := range fieldname.MaxOrderedLines + 1 {
		fmt.Fprintf(&tooMany, "X-Forwarded-%d: v\r\n", i)
	}

	for _, tc := range trailerHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(tc.build(addr))
			for _, h := range heads {
				require.Equal(t, forwardingLinesWant, sendRaw(t, app, rawGet+h.head), h.name)
			}
		})

		t.Run("added before "+tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Request().Header.Add(fiber.HeaderXForwardedFor, "127.0.0.1")
				return c.Next()
			}, tc.build(addr))
			for _, h := range heads[:2] {
				require.Equal(t, added, sendRaw(t, app, rawGet+h.head), h.name)
			}
		})

		t.Run("rewritten before "+tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Request().Header.Set(fiber.HeaderXForwardedFor, "127.0.0.9, 6.6.6.6")
				c.Request().Header.Add(fiber.HeaderXForwardedFor, "127.0.0.9")
				return c.Next()
			}, tc.build(addr))
			require.Equal(t, "X-Forwarded-For=127.0.0.9, 6.6.6.6,X-Forwarded-For=127.0.0.9",
				sendRaw(t, app, rawGet+"X-Forwarded-For: 127.0.0.9\r\nX-Forwarded-For: 6.6.6.6\r\n\r\n"))
		})

		t.Run("too many lines "+tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(tc.build(addr))
			require.Equal(t, utils.StatusMessage(fiber.StatusRequestHeaderFieldsTooLarge),
				sendRaw(t, app, rawGet+tooMany.String()+"\r\n"))
		})
	}

	t.Run("removed in ModifyRequest", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		app.Use(Balancer(Config{Servers: []string{addr}, ModifyRequest: func(c fiber.Ctx) error {
			c.Request().Header.Del(fiber.HeaderAuthorization)
			c.Request().Header.Del("X-Api-Key")
			return nil
		}}))
		for _, h := range heads[:2] {
			head := "Authorization: Bearer x\r\nX-Api-Key: k\r\n" + h.head
			require.Equal(t, forwardingLinesWant, sendRaw(t, app, rawGet+head), h.name)
		}
	})
}

func Test_Proxy_RewriteKeepsEarlierViews(t *testing.T) {
	t.Parallel()
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
	long, other := strings.Repeat(".", 100), strings.Repeat("#", 100)

	for name, handler := range map[string]fiber.Handler{
		"user info in the address": BalancerForward([]string{"http://svc:s3cr3t@" + addr}),
		"Do":                       func(c fiber.Ctx) error { return Do(c, "http://svc:s3cr3t@"+addr) },
		"ModifyRequest": Balancer(Config{Servers: []string{addr}, ModifyRequest: func(c fiber.Ctx) error {
			c.Request().Header.Set("X-Api-Key", "s3cr3t")
			return nil
		}}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, tc := range []struct{ field, want, head string }{
				{"X-Correlation-ID", long, "Connection: X-Correlation-ID\r\nX-Correlation-ID: " + long + "\r\n"},
				{"X-Correlation-ID", long, "Connection: Connection, X-Correlation-ID\r\nX-Correlation-ID: " + long + "\r\n"},
				{"X-Correlation-ID", long, "Connection: X-Correlation-ID, Connection\r\nX-Correlation-ID: " + long + "\r\n"},
				{fiber.HeaderConnection, long, "Connection: " + long + "\r\n"},
				{fiber.HeaderKeepAlive, long, "Keep-Alive: " + long + "\r\n"},
				{realIPHeader, long, "X-Real-IP: " + long + "\r\n"},
				{realIPHeader, long, "X-Real-IP: " + long + "\r\nX-Real-IP: " + other + "\r\n"},
				// The cookie parser takes the line out of the list as Del does.
				{fiber.HeaderCookie, "session=" + long, "Cookie: session=" + long + "\r\n"},
			} {
				app := fiber.New()
				app.Use(func(c fiber.Ctx) error {
					held := c.Get(tc.field)
					if err := c.Next(); err != nil {
						return err
					}
					return c.SendString(held)
				}, handler)
				require.Equal(t, tc.want, sendRaw(t, app, rawGet+tc.head+"\r\n"), tc.head)
			}
		})
	}
}

// A client's forwarding lines followed by the ones a front proxy appended.
const (
	forwardingLines = "X-Forwarded-For: 6.6.6.6\r\nX-Forwarded-Proto: http\r\nX-Url-Scheme: http\r\n" +
		"X-Forwarded-For: 203.0.113.7\r\nX-Forwarded-Proto: https\r\nX-Url-Scheme: https\r\n"
	forwardingLinesWant = "X-Forwarded-For=6.6.6.6,X-Forwarded-For=203.0.113.7,X-Forwarded-Proto=http," +
		"X-Forwarded-Proto=https,X-Url-Scheme=http,X-Url-Scheme=https"
)

// forwardingLinesByName reports the forwarding lines of c, see fieldLinesByName.
func forwardingLinesByName(c fiber.Ctx) string {
	return fieldLinesByName(c, fiber.HeaderXForwardedFor, fiber.HeaderXForwardedProto, fiber.HeaderXUrlScheme)
}

// fieldLinesByName reports the lines of c named one of names grouped by name, since only the order within a name
// counts (RFC 9110 Section 5.3).
func fieldLinesByName(c fiber.Ctx, names ...string) string {
	lines := matchingFieldLines(c, names...)
	slices.SortStableFunc(lines, func(a, b string) int {
		return strings.Compare(strings.Split(a, "=")[0], strings.Split(b, "=")[0])
	})
	return strings.Join(lines, ",")
}

// Test_Proxy_ForwardingLinesKeepReceivedOrderBehindAdaptor checks the order for a request net/http read, for
// which fasthttp holds no received block: the strip's Del can move a forwarding line all the same.
func Test_Proxy_ForwardingLinesKeepReceivedOrderBehindAdaptor(t *testing.T) {
	t.Parallel()
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error { return c.SendString(forwardingLinesByName(c)) })
	app := fiber.New()
	app.Use(Balancer(Config{Servers: []string{addr}}))
	h := adaptor.FiberApp(app)

	// r.Header's map order decides which line is stored last, so several rounds. HTTP/2 keeps a value's edge
	// whitespace, which a received line drops.
	for _, client := range []string{"6.6.6.6", "6.6.6.6 "} {
		for range 32 {
			for name, value := range map[string]string{"X-Junk": "1", fiber.HeaderKeepAlive: "timeout=5"} {
				r := apptest.Req(http.MethodGet, "/")
				r.Header.Set(name, value)
				r.Header.Set(fiber.HeaderConnection, "X-Junk")
				r.Header.Add(fiber.HeaderXForwardedFor, client)
				r.Header.Add(fiber.HeaderXForwardedFor, "203.0.113.7")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				require.Equal(t, "X-Forwarded-For=6.6.6.6,X-Forwarded-For=203.0.113.7", w.Body.String(), "%s %q", name, client)
			}
		}
	}
}

// Test_Proxy_DoRedirects_ForwardingLinesKeepReceivedOrder checks a redirect hop, from which fields are removed
// after the first hop went out: the body fields when the method changes, the credentials off the origin.
func Test_Proxy_DoRedirects_ForwardingLinesKeepReceivedOrder(t *testing.T) {
	t.Parallel()
	target := fiber.New()
	target.Post("/303", func(c fiber.Ctx) error {
		c.Location("/final")
		return c.SendStatus(fiber.StatusSeeOther)
	})
	target.Post("/307", func(c fiber.Ctx) error {
		c.Location("http://" + loopbackAlias(t, string(c.Request().Host())) + "/final")
		return c.SendStatus(fiber.StatusTemporaryRedirect)
	})
	target.All("/final", func(c fiber.Ctx) error { return c.SendString(forwardingLinesByName(c)) })
	addr := listenUpstream(t, target)

	for path, first := range map[string]string{
		"/303": "Content-Language: de\r\n",
		"/307": "Authorization: Bearer x\r\n",
	} {
		app := fiber.New()
		app.Use(func(c fiber.Ctx) error { return DoRedirects(c, "http://"+addr+path, 1) })
		body := sendRaw(t, app, "POST / HTTP/1.1\r\nHost: example.com\r\n"+first+forwardingLines+"Content-Length: 2\r\n\r\nhi")
		require.Equal(t, forwardingLinesWant, body, path)
	}
}

// Test_Proxy_RepeatedLinesKeepReceivedOrder checks that the lines of any field a client sent on several lines reach
// the upstream in the order they were received, which a proxy must not change (RFC 9110 Section 5.3), also once the
// proxy has removed lines between them. A line the application added follows the received ones, and a request that
// repeats more lines than the forwarding lines are ordered for is forwarded all the same.
func Test_Proxy_RepeatedLinesKeepReceivedOrder(t *testing.T) {
	t.Parallel()
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
		return c.SendString(fieldLinesByName(c, fiber.HeaderCacheControl, fiber.HeaderVia, "X-List"))
	})
	// Hop-by-hop lines among them, each of which the strip removes.
	const (
		lines = "X-List: 1\r\nKeep-Alive: timeout=5\r\nX-List: 2\r\nUpgrade: foo\r\nX-List: 3\r\nVia: 1.0 a\r\n" +
			"TE: trailers\r\nVia: 1.1 b\r\nCache-Control: no-cache\r\nVia: 1.1 c\r\nCache-Control: no-store\r\n"
		cacheControl = "Cache-Control=no-cache,Cache-Control=no-store,"
		want         = cacheControl + "Via=1.0 a,Via=1.1 b,Via=1.1 c,X-List=1,X-List=2,X-List=3"
		added        = cacheControl + "Via=1.0 a,Via=1.1 b,Via=1.1 c,Via=1.1 app,X-List=1,X-List=2,X-List=3"
	)
	items := strings.Repeat("X-Item: i\r\n", fieldname.MaxOrderedLines+1)

	handlers := append(trailerHandlers(), realIPHandler{name: "DoRedirects", build: func(addr string) fiber.Handler {
		return func(c fiber.Ctx) error { return DoRedirects(c, "http://"+addr, 1) }
	}})
	for _, tc := range handlers {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(tc.build(addr))
			require.Equal(t, want, sendRaw(t, app, rawGet+lines+"\r\n"))
			// What a browser sends ahead of its other lines is removed without moving them.
			browser := "Connection: keep-alive\r\nVia: 1.0 a\r\nVia: 1.1 b\r\n"
			require.Equal(t, "Via=1.0 a,Via=1.1 b", sendRaw(t, app, rawGet+browser+"\r\n"))
			many := "Connection: keep-alive\r\n" + items + "Via: 1.0 a\r\n"
			require.Equal(t, "Via=1.0 a", sendRaw(t, app, rawGet+many+"\r\n"), "forwarded, not refused")
		})

		t.Run("added before "+tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Request().Header.Add(fiber.HeaderVia, "1.1 app")
				return c.Next()
			}, tc.build(addr))
			require.Equal(t, added, sendRaw(t, app, rawGet+lines+"\r\n"))
		})
	}
}

// Test_Proxy_RepeatedLinesKeepReceivedOrderBehindAdaptor checks the order for a request net/http read, whose
// received lines the adaptor records, as Test_Proxy_ForwardingLinesKeepReceivedOrderBehindAdaptor does.
func Test_Proxy_RepeatedLinesKeepReceivedOrderBehindAdaptor(t *testing.T) {
	t.Parallel()
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
		return c.SendString(fieldLinesByName(c, fiber.HeaderVia))
	})
	app := fiber.New()
	app.Use(Balancer(Config{Servers: []string{addr}}))
	h := adaptor.FiberApp(app)

	// r.Header's map order decides which line is stored last, so several rounds.
	for range 32 {
		r := apptest.Req(http.MethodGet, "/", apptest.WithHeader(fiber.HeaderKeepAlive, "timeout=5"),
			apptest.WithHeader("X-Junk", "1"), apptest.WithHeader(fiber.HeaderConnection, "X-Junk"))
		r.Header[fiber.HeaderVia] = []string{"1.0 a", "1.1 b", "1.1 c"}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		require.Equal(t, "Via=1.0 a,Via=1.1 b,Via=1.1 c", w.Body.String())
	}
}

// Test_Proxy_DoRedirects_RepeatedLinesKeepReceivedOrder checks a redirect hop that goes out as a copy with fields
// removed from it, as Test_Proxy_DoRedirects_ForwardingLinesKeepReceivedOrder does for the forwarding lines.
func Test_Proxy_DoRedirects_RepeatedLinesKeepReceivedOrder(t *testing.T) {
	t.Parallel()
	target := fiber.New()
	target.Post("/303", func(c fiber.Ctx) error {
		c.Location("/final")
		return c.SendStatus(fiber.StatusSeeOther)
	})
	target.Post("/307", func(c fiber.Ctx) error {
		c.Location("http://" + loopbackAlias(t, string(c.Request().Host())) + "/final")
		return c.SendStatus(fiber.StatusTemporaryRedirect)
	})
	target.All("/final", func(c fiber.Ctx) error { return c.SendString(fieldLinesByName(c, fiber.HeaderVia)) })
	addr := listenUpstream(t, target)

	for path, first := range map[string]string{
		"/303": "Content-Language: de\r\n",
		"/307": "Authorization: Bearer x\r\n",
	} {
		app := fiber.New()
		app.Use(func(c fiber.Ctx) error { return DoRedirects(c, "http://"+addr+path, 1) })
		body := sendRaw(t, app, "POST / HTTP/1.1\r\nHost: example.com\r\n"+first+
			"Via: 1.0 a\r\nVia: 1.1 b\r\nVia: 1.1 c\r\nContent-Length: 2\r\n\r\nhi")
		require.Equal(t, "Via=1.0 a,Via=1.1 b,Via=1.1 c", body, path)
	}
}

// Test_Proxy_ResponseLinesKeepTheirOrder checks that the lines of a field an upstream sent on several lines reach the
// client in the order it sent them (RFC 9110 Section 5.3) once the proxy has removed the hop-by-hop fields ahead of
// them, whichever helper forwards and whether the client buffers the response or streams it.
func Test_Proxy_ResponseLinesKeepTheirOrder(t *testing.T) {
	t.Parallel()
	challenges := []string{"Negotiate", `Basic realm="x"`}
	links := []string{"</a>; rel=preload", "</b>; rel=preload", "</c>; rel=preload"}
	cookies := []string{"a=1", "b=2"}
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
		h := &c.Response().Header
		h.Set(fiber.HeaderConnection, "keep-alive, X-Hop")
		h.Set(fiber.HeaderKeepAlive, "timeout=5")
		h.Add(fiber.HeaderWWWAuthenticate, challenges[0])
		h.Set("X-Hop", "1")
		h.Add(fiber.HeaderLink, links[0])
		h.Add(fiber.HeaderSetCookie, cookies[0])
		h.Add(fiber.HeaderWWWAuthenticate, challenges[1])
		h.Add(fiber.HeaderLink, links[1])
		h.Add(fiber.HeaderSetCookie, cookies[1])
		h.Add(fiber.HeaderLink, links[2])
		return c.Status(fiber.StatusUnauthorized).SendString("upstream")
	})

	handlers := proxyTestStreamingHandlersUnder(addr, proxyTestAllowPrivatePolicy(), nil)
	for _, tc := range trailerHandlers() {
		handlers[tc.name] = tc.build(addr)
	}
	handlers["DoRedirects"] = func(c fiber.Ctx) error { return DoRedirects(c, "http://"+addr, 1) }
	for name, handler := range handlers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(handler)
			resp := apptest.ExpectBody(t, app, "/", fiber.StatusUnauthorized, "upstream")
			require.Equal(t, challenges, resp.Header.Values(fiber.HeaderWWWAuthenticate))
			require.Equal(t, links, resp.Header.Values(fiber.HeaderLink))
			require.Equal(t, cookies, resp.Header.Values(fiber.HeaderSetCookie))
			require.Empty(t, resp.Header.Values("X-Hop"))
		})
	}
}

// Test_Proxy_DoRedirects_CarriedCachingKeepsLineOrder checks the response a chain ends with when the caching of a
// followed redirect is added to it, which removes its Cache-Control and Vary lines to write them as one.
func Test_Proxy_DoRedirects_CarriedCachingKeepsLineOrder(t *testing.T) {
	t.Parallel()
	links := []string{"</a>; rel=preload", "</b>; rel=preload"}
	target := fiber.New()
	target.Get("/", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderCacheControl, "no-store")
		c.Set(fiber.HeaderVary, fiber.HeaderAccept)
		c.Location("/final")
		return c.SendStatus(fiber.StatusFound)
	})
	target.Get("/final", func(c fiber.Ctx) error {
		h := &c.Response().Header
		h.Set(fiber.HeaderCacheControl, "max-age=60")
		h.Set(fiber.HeaderVary, fiber.HeaderOrigin)
		h.Add(fiber.HeaderLink, links[0])
		h.Add(fiber.HeaderLink, links[1])
		return c.SendString("final")
	})
	addr := listenUpstream(t, target)

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { return DoRedirects(c, "http://"+addr, 1) })
	resp := apptest.ExpectBody(t, app, "/", fiber.StatusOK, "final")
	require.Equal(t, "max-age=60, no-store", resp.Header.Get(fiber.HeaderCacheControl))
	require.Equal(t, links, resp.Header.Values(fiber.HeaderLink))
}

// Test_Proxy_ForwardingOrderInOrderDoesNotAllocate pins that the order check adds no allocation for the common
// shape, a client's line and the one a front proxy appended, already in received order.
// Not parallel: AllocsPerRun panics in a parallel test.
func Test_Proxy_ForwardingOrderInOrderDoesNotAllocate(t *testing.T) {
	const raw = "GET / HTTP/1.1\r\nHost: example.com\r\nX-Forwarded-For: 6.6.6.6\r\nAccept: */*\r\n" +
		"X-Forwarded-For: 203.0.113.7\r\nX-Forwarded-Proto: https\r\n\r\n"
	req := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(req)
	proxyTestReadRequest(t, req, raw)

	strip := testing.AllocsPerRun(100, func() { stripHopByHopRequestHeaders(req, true) })
	both := testing.AllocsPerRun(100, func() {
		stripHopByHopRequestHeaders(req, true)
		if !keepForwardingOrder(req) {
			t.Fatal("refused")
		}
	})
	require.InDelta(t, strip, both, 0)
}

// Test_Proxy_Do_ConnectionCannotRemoveRealIP checks that the X-Real-IP written
// by hand before Do, as the docs show, is not the client's to remove either.
func Test_Proxy_Do_ConnectionCannotRemoveRealIP(t *testing.T) {
	t.Parallel()
	addr, seen := proxyTestFieldLinesUpstream(t, "OK", realIPHeader)

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		ip := c.IP()
		c.Request().Header.Del(realIPHeader)
		c.Request().Header.Add(realIPHeader, ip)
		return Do(c, "http://"+addr)
	})

	req := apptest.Req(fiber.MethodGet, "/",
		apptest.WithHeader(fiber.HeaderConnection, "X-Real-IP"),
		apptest.WithHeader(realIPHeader, "7.7.7.7"))

	apptest.Expect(t, app, req, fiber.StatusOK)
	require.Equal(t, []string{"X-Real-Ip=0.0.0.0"}, <-seen)
}

// conventions:ignore parallel: legacy, sequential before the rule; make it parallel and delete this line
func Test_Proxy_Forward_WithClient_TLSConfig(t *testing.T) {
	// Intentionally not parallel: WithClient replaces the process-wide shared client.
	restoreGlobalProxyClient(t)

	ln := proxyTestTLSListener(t)

	app := fiber.New()

	app.Get("/tlsfwd", func(c fiber.Ctx) error { return c.SendString("tls forward") })

	addr := ln.Addr().String()
	clientTLSConf := &tls.Config{InsecureSkipVerify: true}

	// disable certificate verification
	WithClient(&fasthttp.Client{TLSConfig: clientTLSConf})
	app.Use(Forward("https://" + addr + "/tlsfwd"))

	startServer(app, ln)

	client := clientpkg.New()
	client.SetTLSConfig(clientTLSConf)

	proxyTestExpectGet(t, client, "https://"+addr, "tls forward")
}

// Test_Proxy_Balancer_Modify runs the ModifyRequest and ModifyResponse hooks of a Balancer: what they change
// reaches the upstream or the client, and an error either returns ends in a 500.
func Test_Proxy_Balancer_Modify(t *testing.T) {
	t.Parallel()
	failed := errors.New("modify failed")
	for _, tc := range []struct {
		upstream fiber.Handler
		name     string
		body     string // the body the client gets back, unchecked when empty
		cfg      Config
		status   int
	}{
		{
			name:     "ModifyResponse",
			upstream: func(c fiber.Ctx) error { return c.Status(500).SendString("not modified") },
			cfg: Config{ModifyResponse: func(c fiber.Ctx) error {
				c.Response().SetStatusCode(fiber.StatusOK)
				return c.SendString("modified response")
			}},
			status: fiber.StatusOK, body: "modified response",
		},
		{
			name:     "ModifyRequest",
			upstream: func(c fiber.Ctx) error { return c.SendString(string(c.Request().Body())) },
			cfg: Config{ModifyRequest: func(c fiber.Ctx) error {
				c.Request().SetBody([]byte("modified request"))
				return nil
			}},
			status: fiber.StatusOK, body: "modified request",
		},
		{
			name:     "ModifyRequest error",
			upstream: func(c fiber.Ctx) error { return c.SendString("ok") },
			cfg:      Config{ModifyRequest: func(fiber.Ctx) error { return failed }},
			status:   fiber.StatusInternalServerError,
		},
		{
			name:     "ModifyResponse error",
			upstream: func(c fiber.Ctx) error { return c.SendString("ok") },
			cfg:      Config{ModifyResponse: func(fiber.Ctx) error { return failed }},
			status:   fiber.StatusInternalServerError,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, addr := createProxyTestServerIPv4(t, tc.upstream)

			cfg := tc.cfg
			cfg.Servers = []string{addr}
			app := fiber.New()
			app.Use(Balancer(cfg))

			if tc.body == "" {
				apptest.Expect(t, app, "/", tc.status)
				return
			}
			apptest.ExpectBody(t, app, "/", tc.status, tc.body)
		})
	}
}

func Test_Proxy_Timeout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		body    string
		delay   time.Duration // how long the upstream takes to answer
		timeout time.Duration // Config.Timeout
		status  int
	}{
		{name: "slow server within the timeout", delay: 300 * time.Millisecond, timeout: 600 * time.Millisecond, status: fiber.StatusOK, body: "fiber is awesome"},
		{name: "server slower than the timeout", delay: time.Second, timeout: 100 * time.Millisecond, status: fiber.StatusInternalServerError, body: fasthttp.ErrTimeout.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
				time.Sleep(tc.delay)
				return c.SendString("fiber is awesome")
			})

			app := fiber.New()
			app.Use(Balancer(Config{Servers: []string{addr}, Timeout: tc.timeout}))

			resp := apptest.Do(t, app, "/", fiber.TestConfig{Timeout: 2 * time.Second, FailOnTimeout: true})
			require.Equal(t, tc.status, resp.StatusCode)

			require.Equal(t, tc.body, apptest.Body(t, resp))
		})
	}
}

func Test_Proxy_Buffer_Size_Response(t *testing.T) {
	t.Parallel()
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
		long := strings.Join(make([]string, 5000), "-")
		c.Set("Very-Long-Header", long)
		return c.SendString("ok")
	})

	app := fiber.New()
	app.Use(Balancer(Config{Servers: []string{addr}, KeepConnectionHeader: true}))

	apptest.Expect(t, app, "/", fiber.StatusInternalServerError)

	app = fiber.New()
	app.Use(Balancer(Config{Servers: []string{addr}, ReadBufferSize: 1024 * 8}))

	apptest.Expect(t, app, "/", fiber.StatusOK)
}

// Every Do helper answers with what its upstream sent, or the error it ended in,
// and leaves the request URL of the app's own request as it was.
func Test_Proxy_DoHelpers(t *testing.T) {
	t.Parallel()
	do := func(c fiber.Ctx, target string) error { return Do(c, target) }
	doRedirects := func(maxRedirects int) func(c fiber.Ctx, target string) error {
		return func(c fiber.Ctx, target string) error { return DoRedirects(c, target, maxRedirects) }
	}

	for _, tc := range []struct {
		do       func(c fiber.Ctx, target string) error
		name     string
		body     string // what the helper has to answer with, which the upstream says too unless it redirects
		status   int
		redirect bool // whether the upstream redirects to a page of its own instead of answering
	}{
		{name: "Do", do: do, status: fiber.StatusOK, body: "proxied"},
		{name: "Do with the real URL", do: do, status: fiber.StatusOK, body: "real url"},
		{
			name: "Do does not follow a redirect", do: do, redirect: true, status: fiber.StatusMovedPermanently,
			body: "redirect",
		},
		{name: "DoRedirects", do: doRedirects(1), redirect: true, status: fiber.StatusOK, body: "final"},
		{
			name: "DoRedirects with too many redirects", do: doRedirects(0), redirect: true,
			status: fiber.StatusInternalServerError, body: fasthttp.ErrTooManyRedirects.Error(),
		},
		{
			name: "DoTimeout", do: func(c fiber.Ctx, target string) error { return DoTimeout(c, target, time.Second) },
			status: fiber.StatusOK, body: "proxied",
		},
		{
			name:   "DoDeadline",
			do:     func(c fiber.Ctx, target string) error { return DoDeadline(c, target, time.Now().Add(time.Second)) },
			status: fiber.StatusOK,
			body:   "proxied",
		},
		{
			name: "Do with a client of its own",
			do: func(c fiber.Ctx, target string) error {
				return Do(c, target, &fasthttp.Client{NoDefaultUserAgentHeader: true, DisablePathNormalizing: true})
			},
			status: fiber.StatusOK,
			body:   "proxied",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var addr string
			if tc.redirect {
				addr = createRedirectServer(t)
			} else {
				_, addr = createProxyTestServerIPv4(t, func(c fiber.Ctx) error { return c.SendString(tc.body) })
			}

			app := fiber.New()
			app.Get("/test", func(c fiber.Ctx) error { return tc.do(c, "http://"+addr) })

			resp := apptest.Do(t, app, "/test", fiber.TestConfig{Timeout: 2 * time.Second, FailOnTimeout: true})
			require.Equal(t, tc.body, apptest.Body(t, resp))
			require.Equal(t, tc.status, resp.StatusCode)
			require.Equal(t, "/test", resp.Request.URL.String())
		})
	}
}

// Test_Proxy_DoRedirects_AliasedAddr covers an addr that aliases the request buffer (c.OriginalURL()):
// doActionWithPolicy clones it once, or SetRequestURI would corrupt a *url.URL still pointing into it.
func Test_Proxy_DoRedirects_AliasedAddr(t *testing.T) {
	t.Parallel()
	addr := createRedirectServer(t)
	app := fiber.New()
	// Routing the upstream through the request path forces addr to alias
	// req.Header.requestURI, exercising the aliasing case directly.
	app.Get("/*", func(c fiber.Ctx) error {
		aliased := strings.TrimPrefix(c.OriginalURL(), "/")
		return DoRedirects(c, aliased, 1)
	})

	resp := apptest.Do(t, app, "/http://"+addr, fiber.TestConfig{Timeout: 2 * time.Second, FailOnTimeout: true})
	require.Equal(t, "final", apptest.Body(t, resp))
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
}

// conventions:ignore parallel: legacy, sequential before the rule; make it parallel and delete this line
func Test_Proxy_DoTimeout_Timeout(t *testing.T) {
	// Intentionally not parallel: it measures a timeout, so it must not compete for CPU.
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
		time.Sleep(time.Second * 5)
		return c.SendString("proxied")
	})

	app := fiber.New()
	app.Get("/test", func(c fiber.Ctx) error { return DoTimeout(c, "http://"+addr, time.Second) })

	resp := apptest.Do(t, app, "/test", fiber.TestConfig{Timeout: 2 * time.Second, FailOnTimeout: true})
	require.Equal(t, fasthttp.ErrTimeout.Error(), apptest.Body(t, resp))
	require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
	require.Equal(t, "/test", resp.Request.URL.String())
}

// conventions:ignore parallel: legacy, sequential before the rule; make it parallel and delete this line
func Test_Proxy_DoDeadline_PastDeadline(t *testing.T) {
	// Intentionally not parallel: it measures a deadline, so it must not compete for CPU.
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
		time.Sleep(time.Second * 5)
		return c.SendString("proxied")
	})

	app := fiber.New()
	app.Get("/test", func(c fiber.Ctx) error { return DoDeadline(c, "http://"+addr, time.Now().Add(2*time.Second)) })

	cfg := fiber.TestConfig{Timeout: time.Second, FailOnTimeout: true}
	_, err := app.Test(apptest.Req(fiber.MethodGet, "/test"), cfg)
	require.Equal(t, os.ErrDeadlineExceeded, err)
}

func Test_Proxy_Do_HTTP_Prefix_URL(t *testing.T) {
	t.Parallel()
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error { return c.SendString("hello world") })

	app := fiber.New()
	app.Get("/*", func(c fiber.Ctx) error {
		path := c.OriginalURL()
		target := strings.TrimPrefix(path, "/")

		require.Equal(t, "http://"+addr, target)
		if err := Do(c, target); err != nil {
			return err
		}
		c.Response().Header.Del(fiber.HeaderServer)
		return nil
	})

	apptest.ExpectBody(t, app, "/http://"+addr, fiber.StatusOK, "hello world")
}

// conventions:ignore parallel: legacy, sequential before the rule; make it parallel and delete this line
func Test_Proxy_Forward_Global_Client(t *testing.T) {
	// Intentionally not parallel: WithClient replaces the process-wide shared client.
	restoreGlobalProxyClient(t)
	ln := proxyTestListen(t)
	WithClient(&fasthttp.Client{NoDefaultUserAgentHeader: true, DisablePathNormalizing: true, MaxConnsPerHost: 123})
	loadedClient := sharedClient.Load()
	require.NotNil(t, loadedClient)
	require.Equal(t, 123, loadedClient.MaxConnsPerHost)

	app := fiber.New()
	app.Get("/test_global_client", func(c fiber.Ctx) error { return c.SendString("test_global_client") })

	addr := ln.Addr().String()
	app.Use(Forward("http://" + addr + "/test_global_client"))
	startServer(app, ln)

	proxyTestExpectGet(t, clientpkg.New(), "http://"+addr, "test_global_client")
}

func Test_Proxy_Forward_Local_Client(t *testing.T) {
	t.Parallel()
	ln := proxyTestListen(t)
	app := fiber.New()
	app.Get("/test_local_client", func(c fiber.Ctx) error { return c.SendString("test_local_client") })

	addr := ln.Addr().String()
	app.Use(Forward("http://"+addr+"/test_local_client", &fasthttp.Client{
		NoDefaultUserAgentHeader: true,
		DisablePathNormalizing:   true,
		Dial:                     fasthttp.Dial,
	}))
	startServer(app, ln)

	proxyTestExpectGet(t, clientpkg.New(), "http://"+addr, "test_local_client")
}

func Test_Proxy_WithClient_Nil_Panics(t *testing.T) {
	t.Parallel()
	require.PanicsWithValue(t, "proxy: WithClient requires a non-nil *fasthttp.Client", func() { WithClient(nil) })
}

func Test_Proxy_SelectClient_NilGlobal(t *testing.T) {
	t.Parallel()
	selectedClient, err := selectClient(nil)
	require.ErrorIs(t, err, errNilGlobalProxyClient)
	require.Nil(t, selectedClient)
}

func Test_Proxy_NilClientOverride_AcrossHelpers(t *testing.T) {
	t.Parallel()
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error { return c.SendString("proxied") })

	tests := map[string]func(c fiber.Ctx) error{
		"Do":          func(c fiber.Ctx) error { return Do(c, "http://"+addr, nil) },
		"DoRedirects": func(c fiber.Ctx) error { return DoRedirects(c, "http://"+addr, 1, nil) },
		"DoDeadline": func(c fiber.Ctx) error {
			return DoDeadline(c, "http://"+addr, time.Now().Add(time.Second), nil)
		},
		"DoTimeout": func(c fiber.Ctx) error { return DoTimeout(c, "http://"+addr, time.Second, nil) },
	}

	for name, run := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/test", run)

			apptest.ExpectBody(t, app, "/test", fiber.StatusInternalServerError, errNilProxyClientOverride.Error())
		})
	}
}

func Test_Proxy_Domain_Forward_Local(t *testing.T) {
	t.Parallel()
	ln := proxyTestListen(t)
	app := fiber.New()

	ln1 := proxyTestListen(t) // the target server
	app1 := fiber.New()

	app1.Get("/test", func(c fiber.Ctx) error { return c.SendString("test_local_client:" + c.Query("query_test")) })

	proxyAddr := ln.Addr().String()
	targetAddr := ln1.Addr().String()
	localDomain := strings.Replace(proxyAddr, "127.0.0.1", "localhost", 1)
	app.Use(DomainForward(localDomain, "http://"+targetAddr, &fasthttp.Client{
		NoDefaultUserAgentHeader: true,
		DisablePathNormalizing:   true,
		Dial:                     fasthttp.Dial,
	}))
	startServer(app, ln)
	startServer(app1, ln1)

	proxyTestExpectGet(t, clientpkg.New(), "http://"+localDomain+"/test?query_test=true", "test_local_client:true")
}

func Test_Proxy_Balancer_ModifyRequestCanSetXRealIP(t *testing.T) {
	t.Parallel()
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error { return c.SendString(c.Get("X-Real-IP")) })

	app := fiber.New()
	app.Use(Balancer(Config{
		Servers: []string{addr},
		ModifyRequest: func(c fiber.Ctx) error {
			c.Request().Header.Set("X-Real-IP", "203.0.113.7")
			return nil
		},
	}))

	req := apptest.Req(fiber.MethodGet, "/", apptest.WithHost(addr), apptest.WithHeader("X-Real-IP", "6.6.6.6"))

	apptest.ExpectBody(t, app, req, fiber.StatusOK, "203.0.113.7")
}

func Test_Proxy_ConnectionHeader(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		want string // the Connection header the client gets back
		keep bool   // Config.KeepConnectionHeader
	}{
		{name: "KeepConnectionHeader passes the upstream's through", want: "backend", keep: true},
		{name: "dropped by default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
				c.Set(fiber.HeaderConnection, "backend")
				return c.SendString("ok")
			})

			app := fiber.New()
			app.Use(Balancer(Config{Servers: []string{addr}, KeepConnectionHeader: tc.keep}))

			resp := apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHost(addr),
				apptest.WithHeader(fiber.HeaderConnection, "keep-alive")))
			require.Equal(t, tc.want, resp.Header.Get(fiber.HeaderConnection))
		})
	}
}

// Test_Proxy_DomainForward_HostMatch pins which Host headers a DomainForward
// proxies, which it refuses and which it leaves to the handlers behind it. The upstream answers
// "proxied"; the route behind, when a row has one, answers its fallback.
func Test_Proxy_DomainForward_HostMatch(t *testing.T) {
	t.Parallel()
	type request struct {
		host   string
		body   string // not checked when empty
		status int
	}

	for _, tc := range []struct {
		name     string
		domain   string // the hostname the handler is configured with
		fallback string // what the route behind the handler answers; none is registered when empty
		requests []request
	}{
		// The host gate folds case per RFC 9110 §4.2.3 — an inbound Host header
		// with different casing than the configured hostname must still be
		// proxied, not silently passed through.
		{
			name:     "mixed-case Host is still proxied",
			domain:   "api.example.com",
			requests: []request{{host: "API.Example.com", status: fiber.StatusOK, body: "proxied"}},
		},
		// A Unicode hostname literal — the natural way to write a non-ASCII
		// domain in Go source — still matches the request a real client sends,
		// which is always the Punycode form (RFC 5891). Before this was fixed,
		// the rule silently never matched: every real request for the configured
		// domain fell through unproxied.
		{
			name:     "a Unicode-literal hostname matches the Punycode form on the wire",
			domain:   "münchen.example.com",
			requests: []request{{host: "xn--mnchen-3ya.example.com", status: fiber.StatusOK, body: "proxied"}},
		},
		// Folding preserves an explicit port on the configured hostname, so
		// DomainForward("münchen.example.com:8080", ...) keeps requiring that port
		// rather than silently dropping the restriction.
		{
			name:   "a folded hostname keeps its port",
			domain: "münchen.example.com:8080",
			requests: []request{
				{host: "xn--mnchen-3ya.example.com:8080", status: fiber.StatusOK, body: "proxied"},
				// a different port must still fall through unproxied
				{host: "xn--mnchen-3ya.example.com:9090", status: fiber.StatusNotFound},
			},
		},
		// Construction-time hostname folding keeps the brackets required around an
		// IPv6 literal when it has an explicit port (RFC 3986, section 3.2.2).
		{
			name:     "an IPv6 literal keeps its brackets",
			domain:   "[::1]:8080",
			fallback: "fallthrough",
			requests: []request{{host: "[::1]:8080", status: fiber.StatusOK, body: "proxied"}},
		},
		{
			name:     "a port-less IPv6 domain matches a Host with a port",
			domain:   "[::1]",
			requests: []request{{host: "[::1]:8080", status: fiber.StatusOK, body: "proxied"}},
		},
		{
			name:     "another spelling of a name is refused",
			domain:   "münchen.example.com",
			fallback: "local",
			requests: []request{
				{host: "xn--mnchen-3ya.example.com.", status: fiber.StatusMisdirectedRequest},
				{host: "XN--mnchen-3ya.Example.com.:8080", status: fiber.StatusMisdirectedRequest},
				{host: "m%C3%BCnchen.example.com", status: fiber.StatusMisdirectedRequest},

				{host: "www.example.com.", status: fiber.StatusOK, body: "local"},
			},
		},
		{
			name:     "another spelling of a name with a port is refused on that port",
			domain:   "api.example.com:8080",
			fallback: "local",
			requests: []request{
				{host: "api.example.com:08080", status: fiber.StatusMisdirectedRequest},
				{host: "api.example.com.:8080", status: fiber.StatusMisdirectedRequest},
				{host: "api.example.com.:9090", status: fiber.StatusOK, body: "local"},
				{host: "api.example.com.", status: fiber.StatusOK, body: "local"},
			},
		},
		{
			name:     "port zero is a port",
			domain:   "api.example.com:0",
			fallback: "local",
			requests: []request{
				{host: "api.example.com:00", status: fiber.StatusMisdirectedRequest},
				{host: "api.example.com:8080", status: fiber.StatusOK, body: "local"},
				{host: "api.example.com", status: fiber.StatusOK, body: "local"},
			},
		},
		{
			name:     "another spelling of an IPv6 literal is refused",
			domain:   "[2001:DB8::1:0:0:10]",
			fallback: "local",
			requests: []request{
				{host: "[2001:db8::1:0:0:10]:8080", status: fiber.StatusOK, body: "proxied"},
				{host: "[2001:db8:0:0:1::10]:8080", status: fiber.StatusMisdirectedRequest},
				{host: "[2001:db8::1:0:0:11]", status: fiber.StatusOK, body: "local"},
			},
		},
		{
			name:     "an IPv4-mapped spelling of an IPv4 host is refused",
			domain:   "10.0.0.5",
			fallback: "local",
			requests: []request{
				{host: "[::ffff:10.0.0.5]", status: fiber.StatusMisdirectedRequest},
				{host: "[::ffff:10.0.0.6]", status: fiber.StatusOK, body: "local"},
			},
		},
		{
			name:     "a Host that does not match continues to the next handler",
			domain:   "api.example.com",
			fallback: "local",
			requests: []request{
				{host: "api.example.com", status: fiber.StatusOK, body: "proxied"},
				{host: "API.Example.com:8080", status: fiber.StatusOK, body: "proxied"},
				{host: "www.example.com", status: fiber.StatusOK, body: "local"},
				{host: "www.example.com:8080", status: fiber.StatusOK, body: "local"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error { return c.SendString("proxied") })

			app := fiber.New()
			app.Use(DomainForward(tc.domain, "http://"+addr))
			if tc.fallback != "" {
				app.Use(func(c fiber.Ctx) error { return c.SendString(tc.fallback) })
			}

			for _, r := range tc.requests {
				resp := apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHost(r.host)))
				require.Equal(t, r.status, resp.StatusCode, "Host %s", r.host)
				if r.body != "" {
					require.Equal(t, r.body, apptest.Body(t, resp), "Host %s", r.host)
				}
			}
		})
	}
}

// The way out the docs give for clients that send a final dot.
func Test_Proxy_DomainForward_FinalDotTrimmedInFront(t *testing.T) {
	t.Parallel()
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error { return c.SendString("proxied") })
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		name, port, hasPort := strings.Cut(string(c.Request().Host()), ".:")
		if hasPort {
			name += ":" + port
		}
		c.Request().SetHost(strings.TrimSuffix(name, "."))
		return c.Next()
	}, DomainForward("example.com", "http://"+addr))
	for _, host := range []string{"example.com", "example.com.", "example.com:8080", "Example.com.:8080"} {
		apptest.ExpectBody(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHost(host)), fiber.StatusOK, "proxied")
	}
}

// A Host that does not parse reaches the gate as sent, so these rows pin the
// gate's own case fold and its split of an unclosed '['.
func Test_Proxy_DomainForward_UnparsedHost(t *testing.T) {
	t.Parallel()
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error { return c.SendString("proxied") })

	for _, tc := range []struct{ name, domain, host, want string }{
		{"case folds on the host without its port", "api.example.com", "API.Example.com:abc", "proxied"},
		{"case folds on the host with its port", "api.example.com:abc", "API.Example.com:abc", "proxied"},
		{"another host still continues", "api.example.com", "WWW.Example.com:abc", "local"},
		{"an unclosed [ splits at its colon", "[a", "[a:80", "proxied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(DomainForward(tc.domain, "http://"+addr))
			app.Use(func(c fiber.Ctx) error { return c.SendString("local") })
			require.Equal(t, tc.want, sendRaw(t, app, "GET / HTTP/1.1\r\nHost: "+tc.host+"\r\n\r\n"))
		})
	}
}

// sendRaw parses raw as the request a client put on the wire and runs app's
// handler on it, returning the response body. Reading from the wire is what
// lets a test send a chunked body with a trailer section, which the request
// setters cannot express.
func sendRaw(t *testing.T, app *fiber.App, raw string) string {
	t.Helper()

	return string(serveParsed(t, app, proxyTestRequest(t), raw).Body())
}

// sendRawUnnormalized is sendRaw with the header names kept exactly as
// written, the way a front end translating HTTP/2 down to HTTP/1.1 leaves them.
func sendRawUnnormalized(t *testing.T, app *fiber.App, raw string) string {
	t.Helper()

	req := proxyTestRequest(t)
	req.Header.DisableNormalizing()
	return string(serveParsed(t, app, req, raw).Body())
}

// serveParsed reads raw into req and runs app's handler on the result, returning the response.
func serveParsed(t *testing.T, app *fiber.App, req *fasthttp.Request, raw string) *fasthttp.Response {
	t.Helper()

	proxyTestReadRequest(t, req, raw)

	fctx := &fasthttp.RequestCtx{}
	fctx.Init(req, nil, nil)
	app.Handler()(fctx)

	return &fctx.Response
}

// loopbackAlias returns addr with its host rewritten to "localhost", naming the
// same listener under a different authority.
//
// A cross-host redirect is decided by comparing the authority as written, not
// by where it resolves, so this is enough to make the hop cross an origin
// without binding a second loopback address.
func loopbackAlias(t *testing.T, addr string) string {
	t.Helper()

	_, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	return net.JoinHostPort("localhost", port)
}

// matchingFieldLines reports every field line whose name matches one of names,
// in the spelling the header store holds.
func matchingFieldLines(c fiber.Ctx, names ...string) []string {
	var found []string
	for k, v := range c.Request().Header.All() {
		for _, name := range names {
			if utils.EqualFold(utils.UnsafeString(k), name) {
				found = append(found, string(k)+"="+string(v))
			}
		}
	}
	return found
}

// Test_Proxy_HopByHopHeadersStrippedWhateverTheirCase checks that the RFC 9110 §7.6.1 strip holds
// for names in lower case, as HTTP/2 and HTTP/3 require on the wire.
//
// Del matches the stored key byte for byte, so under DisableHeaderNormalizing
// it removed nothing: the hop-by-hop headers reached the upstream, and so did a
// field named in Connection, which is a peer smuggling a connection-scoped
// header through an intermediary required to drop it.
func Test_Proxy_HopByHopHeadersStrippedWhateverTheirCase(t *testing.T) {
	t.Parallel()
	addr, seen := proxyTestFieldLinesUpstream(t, "upstream",
		"Upgrade", "TE", "Keep-Alive", "Proxy-Connection", "Connection", "X-Smuggled")

	app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
	app.Use(Forward("http://" + addr))

	body := sendRawUnnormalized(t, app, "GET / HTTP/1.1\r\nHost: front\r\n"+
		"connection: x-smuggled\r\n"+
		"x-smuggled: through-the-proxy\r\n"+
		"upgrade: websocket\r\n"+
		"te: trailers\r\n"+
		"proxy-connection: keep-alive\r\n"+
		"keep-alive: timeout=5\r\n\r\n")
	require.Equal(t, "upstream", body)

	require.Empty(t, <-seen, "no hop-by-hop or Connection-listed header may reach the upstream")
}

// Test_Proxy_RealIPReplacedWhateverTheirCase checks that the client cannot keep
// a claim of its own beside the address this hop writes.
func Test_Proxy_RealIPReplacedWhateverTheirCase(t *testing.T) {
	t.Parallel()
	addr, seen := proxyTestFieldLinesUpstream(t, "upstream", realIPHeader)

	app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
	app.Use(Forward("http://" + addr))

	body := sendRawUnnormalized(t, app, "GET / HTTP/1.1\r\nHost: front\r\n"+
		"x-real-ip: 6.6.6.6\r\n"+
		"X-Real-IP: 7.7.7.7\r\n\r\n")
	require.Equal(t, "upstream", body)

	lines := <-seen
	require.Len(t, lines, 1, "exactly one X-Real-IP reaches the upstream: %v", lines)
	require.NotContains(t, lines[0], "6.6.6.6")
	require.NotContains(t, lines[0], "7.7.7.7")
}

// Test_Proxy_CrossHostCredentialsStrippedWhateverTheirCase checks that a
// redirect leaving the host the caller addressed does not carry the caller's
// credentials to wherever it points.
func Test_Proxy_CrossHostCredentialsStrippedWhateverTheirCase(t *testing.T) {
	t.Parallel()
	finalAddr, seen := proxyTestFieldLinesUpstream(t, "final", fiber.HeaderAuthorization, fiber.HeaderCookie)

	// The redirect has to cross to a different host, and that is decided by
	// comparing the authority as written rather than where it resolves — so
	// name the same listener "localhost" instead of binding a second loopback
	// address. 127.0.0.2 is bound by default only on Linux.
	redirectAddr := proxyTestRedirectUpstream(t, "http://"+loopbackAlias(t, finalAddr)+"/")

	app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
	app.Use(func(c fiber.Ctx) error { return DoRedirects(c, "http://"+redirectAddr, 3) })

	body := sendRawUnnormalized(t, app, "GET / HTTP/1.1\r\nHost: front\r\n"+
		"authorization: Bearer caller-token\r\n"+
		"cookie: session=caller\r\n\r\n")
	require.Equal(t, "final", body)

	require.Empty(t, <-seen, "credentials must not follow a redirect off the host they were sent to")
}

// Test_Proxy_CrossHostStripsEveryCredentialHeader checks that the set dropped on a redirect off the addressed
// host is the one the client package drops: Cookie2 carries a session exactly as Cookie does, and a list that
// covers one but not the other leaks through the gap. A header outside the set goes on.
func Test_Proxy_CrossHostStripsEveryCredentialHeader(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		headers map[string]string // what the caller sends
		name    string
		want    []string // what the target reports of them
	}{
		{
			name: "every credential header",
			headers: map[string]string{
				fiber.HeaderAuthorization: "Bearer caller-token", fiber.HeaderProxyAuthorization: "Basic proxy",
				fiber.HeaderProxyAuthenticate: "Basic realm=x", fiber.HeaderWWWAuthenticate: "Basic realm=y",
				fiber.HeaderCookie: "session=caller", "Cookie2": `$Version="1"`,
			},
		},
		{
			name:    "a header outside the set",
			headers: map[string]string{fiber.HeaderAuthorization: "Bearer caller-token", "X-Api-Key": "key"},
			want:    []string{"X-Api-Key=key"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			finalAddr, seen := proxyTestFieldLinesUpstream(t, "final",
				fiber.HeaderAuthorization, fiber.HeaderProxyAuthorization, fiber.HeaderProxyAuthenticate,
				fiber.HeaderWWWAuthenticate, fiber.HeaderCookie, "Cookie2", "X-Api-Key")
			redirectAddr := proxyTestRedirectUpstream(t, "http://"+loopbackAlias(t, finalAddr)+"/")

			app := fiber.New()
			app.Use(func(c fiber.Ctx) error { return DoRedirects(c, "http://"+redirectAddr, 3) })

			req := apptest.Req(fiber.MethodGet, "/")
			for name, value := range tc.headers {
				req.Header.Set(name, value)
			}
			apptest.Expect(t, app, req, fiber.StatusOK)

			require.ElementsMatch(t, tc.want, <-seen, "only the headers outside the set follow the redirect")
		})
	}
}

// conventions:ignore parallel: legacy, sequential before the rule; make it parallel and delete this line
func Test_Proxy_DoRedirects_DropsListedHeadersOffTheOrigin(t *testing.T) {
	// Intentionally not parallel: it sets a process-wide security policy.
	policy := proxyTestAllowPrivatePolicy() // replaces TestMain's relaxed policy
	policy.RedirectSensitiveHeaders = []string{"x-api-key"}
	withSecurityPolicyForTest(t, policy)

	finalAddr, seen := proxyTestFieldLinesUpstream(t, "final", "X-Api-Key", "X-Auth-Token", fiber.HeaderAuthorization)
	redirectAddr := proxyTestRedirectUpstream(t, "http://"+loopbackAlias(t, finalAddr)+"/")

	var own string
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		err := DoRedirects(c, "http://"+redirectAddr, 3)
		own = c.Get("X-Api-Key") + "|" + c.Get("X-Auth-Token") + "|" + c.Get(fiber.HeaderAuthorization)
		return err
	})

	req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderAuthorization, "Bearer caller-token"),
		apptest.WithHeader("X-Api-Key", "key"), apptest.WithHeader("X-Auth-Token", "tok"))
	apptest.Expect(t, app, req, fiber.StatusOK)

	require.Equal(t, []string{"X-Auth-Token=tok"}, <-seen, "only the header nobody named reaches the target")
	require.Equal(t, "key|tok|Bearer caller-token", own, "the handler's request is untouched")
}

// Test_Proxy_ResponseStripIgnoresTheAppsNormalizationSetting checks the
// response-side hop-by-hop strip against a proxy whose outbound client
// preserves upstream header casing while the app itself normalizes.
//
// The two settings are independent — the client stamps its own onto the
// response header on every hop — so reading the app's told the strip nothing
// about the keys it was about to match, and it removed nothing: the upstream's
// connection-scoped headers reached the client unchanged.
func Test_Proxy_ResponseStripIgnoresTheAppsNormalizationSetting(t *testing.T) {
	t.Parallel()
	// The upstream preserves the casing it writes, and writes its hop-by-hop
	// headers in lower case.
	upstream := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
	upstream.Get("/", func(c fiber.Ctx) error {
		c.Response().Header.Set("keep-alive", "timeout=5")
		c.Response().Header.Set("upgrade", "websocket")
		c.Response().Header.Set("te", "trailers")
		c.Response().Header.Set("proxy-connection", "keep-alive")
		return c.SendString("upstream")
	})
	addr := listenUpstream(t, upstream)

	cli := &fasthttp.Client{DisableHeaderNamesNormalizing: true}

	// ...while the app takes the default, so the two settings disagree.
	app := fiber.New()
	app.Use(Forward("http://"+addr, cli))

	resp := apptest.Expect(t, app, "/", fiber.StatusOK)

	stripped := []string{fiber.HeaderKeepAlive, fiber.HeaderUpgrade, fiber.HeaderTE, fasthttp.HeaderProxyConnection}
	for _, name := range stripped {
		require.Empty(t, resp.Header.Values(name),
			"%s must not reach the client whatever case the upstream wrote it in", name)
	}
}

func Test_Proxy_Forward_RestoresHost(t *testing.T) {
	t.Parallel()
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error { return c.SendString("forwarded") })

	app := fiber.New()
	seen := make(chan string, 1)
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		seen <- c.Hostname()
		return err
	})
	app.Use(Forward("http://" + addr))

	apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHost("public.example.com")), fiber.StatusOK)
	require.Equal(t, "public.example.com", <-seen)
}

func Test_Proxy_NewHostClient(t *testing.T) {
	t.Parallel()
	cfg := Config{
		MaxConnsPerHost:     7,
		ReadBufferSize:      2048,
		WriteBufferSize:     3072,
		MaxResponseBodySize: 4096,
		DialDualStack:       true,
	}
	strict := DefaultSecurityPolicy()
	relaxed := DefaultSecurityPolicy()
	relaxed.AllowPrivateIPs = true

	t.Run("carries the config", func(t *testing.T) {
		t.Parallel()
		hc := newHostClient(mustParseTestURL(t, "http://upstream.example:8080"), &cfg, strict)
		require.Equal(t, "upstream.example:8080", hc.Addr)
		require.False(t, hc.IsTLS)
		require.Equal(t, 7, hc.MaxConns)
		require.Equal(t, 2048, hc.ReadBufferSize)
		require.Equal(t, 3072, hc.WriteBufferSize)
		require.Equal(t, 4096, hc.MaxResponseBodySize)
		require.True(t, hc.DialDualStack)
		require.True(t, hc.DisablePathNormalizing)
		require.True(t, hc.NoDefaultUserAgentHeader)
	})

	t.Run("https gets TLS with a floor", func(t *testing.T) {
		t.Parallel()
		hc := newHostClient(mustParseTestURL(t, "https://upstream.example"), &cfg, strict)
		require.True(t, hc.IsTLS)
		require.NotNil(t, hc.TLSConfig)
		require.Equal(t, uint16(tls.VersionTLS12), hc.TLSConfig.MinVersion)
	})

	t.Run("guards the dial unless private IPs are allowed", func(t *testing.T) {
		t.Parallel()
		guarded := newHostClient(mustParseTestURL(t, "http://upstream.example"), &cfg, strict)
		require.NotNil(t, guarded.Dial)
		_, err := guarded.Dial("127.0.0.1:80")
		require.ErrorIs(t, err, ErrUpstreamHostBlocked)

		open := newHostClient(mustParseTestURL(t, "http://upstream.example"), &cfg, relaxed)
		require.Nil(t, open.Dial)
		require.Nil(t, open.DialTimeout)
	})

	// fasthttp hands the timeout a request leaves for the connect only to a DialTimeout.
	t.Run("guards the dial timeout too", func(t *testing.T) {
		t.Parallel()
		guarded := newHostClient(mustParseTestURL(t, "http://upstream.example"), &cfg, strict)
		require.NotNil(t, guarded.DialTimeout)
		for _, timeout := range []time.Duration{0, time.Second} {
			_, err := guarded.DialTimeout("127.0.0.1:80", timeout)
			require.ErrorIs(t, err, ErrUpstreamHostBlocked, "timeout %v", timeout)
		}
	})

	// Only fasthttp's own dialer adds the port, and the guard's does not.
	t.Run("adds the port its scheme defaults to", func(t *testing.T) {
		t.Parallel()
		for raw, want := range map[string]string{
			"http://upstream.example":           "upstream.example:80",
			"https://upstream.example":          "upstream.example:443",
			"http://upstream.example:8080":      "upstream.example:8080",
			"https://upstream.example:8443":     "upstream.example:8443",
			"http://[2001:db8::1]":              "[2001:db8::1]:80",
			"https://[2001:db8::1]":             "[2001:db8::1]:443",
			"http://[2001:db8::1]:8080":         "[2001:db8::1]:8080",
			"http://203.0.113.5":                "203.0.113.5:80",
			"https://upstream.example:443":      "upstream.example:443",
			"http://upstream.example:80":        "upstream.example:80",
			"https://[2001:db8::1]:8443":        "[2001:db8::1]:8443",
			"http://upstream.example.:8080":     "upstream.example.:8080",
			"http://xn--bcher-kva.example/":     "xn--bcher-kva.example:80",
			"https://xn--bcher-kva.example:444": "xn--bcher-kva.example:444",
		} {
			hc := newHostClient(mustParseTestURL(t, raw), &cfg, strict)
			require.Equal(t, want, hc.Addr, raw)
		}
	})
}

func Test_Proxy_Balancer_MaxResponseBodySize(t *testing.T) {
	t.Parallel()
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error { return c.SendString(strings.Repeat("x", 64)) })

	for name, tc := range map[string]struct {
		limit   int
		wantErr bool
	}{
		"over the limit":   {limit: 16, wantErr: true},
		"within the limit": {limit: 128},
		"default":          {limit: 0},
		"unbounded":        {limit: -1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var handled error
			app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
				handled = err
				return c.SendStatus(fiber.StatusBadGateway)
			}})
			app.Use(Balancer(Config{Servers: []string{addr}, MaxResponseBodySize: tc.limit}))

			resp := apptest.Do(t, app, "/")
			if tc.wantErr {
				require.ErrorIs(t, handled, fasthttp.ErrBodyTooLarge)
				require.Equal(t, fiber.StatusBadGateway, resp.StatusCode)
				return
			}
			require.NoError(t, handled)
			require.Equal(t, fiber.StatusOK, resp.StatusCode)
		})
	}
}

// withDefaultRequestTimeoutForTest shortens the default client's request bound until tb ends.
func withDefaultRequestTimeoutForTest(tb testing.TB, timeout time.Duration) {
	tb.Helper()
	prev := defaultRequestTimeout.Swap(int64(timeout))
	tb.Cleanup(func() { defaultRequestTimeout.Store(prev) })
}

// Test_Proxy_DefaultBounds pins the bounds of the default client: a request has defaultRequestTimeout for
// the whole exchange, in one attempt, unless DoTimeout or DoDeadline set the request's own bound, longer
// included, and a response body of at most defaultMaxResponseBodySize.
//
// conventions:ignore parallel: it shortens the package-level bound every default-client request reads, and measures it
func Test_Proxy_DefaultBounds(t *testing.T) {
	withDefaultRequestTimeoutForTest(t, 150*time.Millisecond)
	var hits atomic.Int32
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
		hits.Add(1)
		time.Sleep(400 * time.Millisecond)
		return c.SendString("proxied")
	})

	app := fiber.New()
	app.Get("/do", func(c fiber.Ctx) error { return Do(c, "http://"+addr) })
	app.Get("/timeout", func(c fiber.Ctx) error { return DoTimeout(c, "http://"+addr, time.Second) })
	app.Get("/deadline", func(c fiber.Ctx) error { return DoDeadline(c, "http://"+addr, time.Now().Add(time.Second)) })

	resp := apptest.Expect(t, app, "/do", fiber.StatusInternalServerError)
	require.Equal(t, fasthttp.ErrTimeout.Error(), apptest.Body(t, resp))
	require.Equal(t, int32(1), hits.Load(), "the bound is the request's: no second attempt at the upstream")
	for _, path := range []string{"/timeout", "/deadline"} {
		apptest.ExpectBody(t, app, path, fiber.StatusOK, "proxied")
	}
	require.Equal(t, int32(3), hits.Load())

	// The bound also holds the read of a body the server streams, which comes from the client meanwhile.
	silent, closed := proxyTestSilentUpstream(t)
	streaming := fiber.New(fiber.Config{StreamRequestBody: true})
	streaming.Post("/", func(c fiber.Ctx) error { return Do(c, "http://"+silent) })
	resp = proxyTestStalledUpload(t, streaming)
	require.Equal(t, fasthttp.ErrTimeout.Error(), apptest.Body(t, resp))
	apptest.Recv(t, closed, 5*time.Second, "the proxy kept the upstream connection")

	require.Zero(t, defaultClient.ReadTimeout, "a client timeout would cap DoTimeout and be set again per attempt")
	require.Zero(t, defaultClient.WriteTimeout)
	require.Equal(t, defaultMaxResponseBodySize, defaultClient.MaxResponseBodySize)
	require.Equal(t, defaultMaxResponseBodySize, configDefault(Config{Servers: []string{"http://upstream.example"}}).MaxResponseBodySize)
	cfg := configDefault(Config{Servers: []string{"http://upstream.example"}, MaxResponseBodySize: -1})
	require.Equal(t, -1, cfg.MaxResponseBodySize)
	hc := newHostClient(mustParseTestURL(t, "http://upstream.example:8080"), &cfg, DefaultSecurityPolicy())
	require.Equal(t, 0, hc.MaxResponseBodySize)
}

// proxyTestSilentUpstream starts an upstream that reads what the proxy sends it and never answers, or writes answer to
// each connection at once, if there is one. It returns its address and a channel that gets a value for each connection
// the proxy closed, which is how a test sees that the proxy gave the connection up.
func proxyTestSilentUpstream(t *testing.T, answer ...string) (addr string, closed <-chan struct{}) { //nolint:nonamedreturns // gocritic unnamedResult prefers naming the address and the channel
	t.Helper()

	ln := proxyTestListen(t)
	gone := make(chan struct{}, 8)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { gone <- struct{}{} }()
				defer conn.Close() //nolint:errcheck // the proxy closed it, with an answer it did not read to the end
				if _, err := io.WriteString(conn, strings.Join(answer, "")); err == nil {
					_, _ = io.Copy(io.Discard, conn) //nolint:errcheck // reads until the proxy gives up
				}
			}()
		}
	}()
	t.Cleanup(func() { require.NoError(t, ln.Close()) })
	return ln.Addr().String(), gone
}

// An upstream that accepts the connection and never answers the ClientHello holds neither the handler nor the
// connection past the request's bound.
func Test_Proxy_TLSHandshakeTimeout(t *testing.T) {
	t.Parallel()
	addr, closed := proxyTestSilentUpstream(t)

	upstream := "https://" + addr
	timeout := 200 * time.Millisecond
	dialing := &fasthttp.Client{Dial: func(addr string) (net.Conn, error) { return net.Dial(fiber.NetworkTCP4, addr) }}
	for name, handler := range map[string]fiber.Handler{
		"DoTimeout":            func(c fiber.Ctx) error { return DoTimeout(c, upstream, timeout) },
		"DoDeadline":           func(c fiber.Ctx) error { return DoDeadline(c, upstream, time.Now().Add(timeout)) },
		"client with a dialer": func(c fiber.Ctx) error { return DoTimeout(c, upstream, timeout, dialing) },
		"Balancer":             Balancer(Config{Servers: []string{upstream}, Timeout: timeout}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/", handler)
			resp := apptest.Do(t, app, "/", fiber.TestConfig{Timeout: 5 * time.Second, FailOnTimeout: true})
			require.Equal(t, fasthttp.ErrTimeout.Error(), apptest.Body(t, resp))
			apptest.Recv(t, closed, 5*time.Second, "the proxy kept the connection")
		})
	}
}

// proxyTestChunkedPost is the head of a chunked upload to the target it is formatted with, its chunks to follow.
const proxyTestChunkedPost = "POST %s HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: chunked\r\n\r\n"

// proxyTestStalledUpload sends app, which streams request bodies, the head of a chunked upload and its first chunk
// and then nothing, and returns the answer. The read fails the test when none comes within five seconds.
func proxyTestStalledUpload(t *testing.T, app *fiber.App) *http.Response {
	t.Helper()

	conn := apptest.Dial(t, apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true}))
	_, err := conn.Write([]byte(fmt.Sprintf(proxyTestChunkedPost, "/") + "5\r\nhello\r\n"))
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err, "the proxy is still waiting for the rest of the body")
	return resp
}

// A client that stops sending a body the server streams holds neither the handler nor the upstream connection past
// the request's bound. fasthttp reads such a body from the client's connection while it writes the request to the
// upstream, and its deadline is on the upstream's connection alone.
func Test_Proxy_StalledUploadEndsAtTheBound(t *testing.T) {
	t.Parallel()
	addr, closed := proxyTestSilentUpstream(t)

	upstream := "http://" + addr
	timeout := 200 * time.Millisecond
	for name, handler := range map[string]fiber.Handler{
		"DoTimeout":  func(c fiber.Ctx) error { return DoTimeout(c, upstream, timeout) },
		"DoDeadline": func(c fiber.Ctx) error { return DoDeadline(c, upstream, time.Now().Add(timeout)) },
		"Do with a bound on the request": func(c fiber.Ctx) error {
			c.Request().SetTimeout(timeout)
			return Do(c, upstream)
		},
		"Balancer": Balancer(Config{Servers: []string{upstream}, Timeout: timeout}),
		"Balancer with a client of the caller's": Balancer(Config{Client: &fasthttp.LBClient{
			Clients: []fasthttp.BalancingClient{&fasthttp.HostClient{Addr: addr}}, Timeout: timeout,
		}}),
		"Balancer whose ModifyRequest bounds the request": Balancer(Config{
			Servers: []string{upstream}, Timeout: time.Hour, ModifyRequest: func(c fiber.Ctx) error {
				c.Request().SetTimeout(timeout)
				return nil
			},
		}),
		// The deadline is on the connection, so it also ends a read that reaches the upload through another stream.
		"Balancer whose ModifyRequest wraps the upload": Balancer(Config{
			Servers: []string{upstream}, Timeout: timeout, ModifyRequest: func(c fiber.Ctx) error {
				c.Request().SetBodyStream(struct{ io.Reader }{c.Request().BodyStream()}, -1)
				return nil
			},
		}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{StreamRequestBody: true})
			app.Post("/", handler)
			resp := proxyTestStalledUpload(t, app)
			require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
			require.Equal(t, fasthttp.ErrTimeout.Error(), apptest.Body(t, resp))
			require.True(t, resp.Close, "the rest of the body is still to come on this connection")
			apptest.Recv(t, closed, 5*time.Second, "the proxy kept the upstream connection")
		})
	}
}

// A client that stops reading a response the proxy streams holds the upstream connection no longer than the exchange may
// take. The deadline of fasthttp's client is on that connection, and nothing reads there while the write to the client
// waits.
func Test_Proxy_StalledDownloadEndsAtTheBound(t *testing.T) {
	t.Parallel()
	const size, timeout = 1 << 20, time.Second
	answer := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", size) + strings.Repeat("x", size)
	for name, send := range map[string]func(c fiber.Ctx, upstream string) error{
		"DoTimeout": func(c fiber.Ctx, upstream string) error { return DoTimeout(c, upstream, timeout) },
		"Do with a bound on the request": func(c fiber.Ctx, upstream string) error {
			c.Request().SetTimeout(timeout)
			return Do(c, upstream)
		},
		"DoRedirects": func(c fiber.Ctx, upstream string) error {
			c.Request().SetTimeout(timeout)
			return DoRedirects(c, upstream, 1)
		},
		"Balancer": func(c fiber.Ctx, upstream string) error {
			return Balancer(Config{Servers: []string{upstream}, Timeout: timeout})(c)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			addr, closed := proxyTestSilentUpstream(t, answer)
			app := fiber.New()
			app.Get("/", func(c fiber.Ctx) error { c.Response().StreamBody = true; return send(c, "http://"+addr) })
			conn := apptest.Dial(t, apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true}))
			_, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
			require.NoError(t, err)
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err)
			require.Equal(t, fiber.StatusOK, resp.StatusCode)

			apptest.Recv(t, closed, 5*time.Second, "the proxy kept the upstream connection")
			got, err := io.Copy(io.Discard, resp.Body)
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			require.Less(t, got, int64(size))
		})
	}
}

// proxyTestPanicClient panics once it has waited, as a client of the caller's can.
type proxyTestPanicClient time.Duration

func (p proxyTestPanicClient) DoDeadline(*fasthttp.Request, *fasthttp.Response, time.Time) error {
	time.Sleep(time.Duration(p))
	panic("boom")
}

func (proxyTestPanicClient) PendingRequests() int { return 0 }

// An answer after a bound that passed, also when the exchange never got to the body or sent another one, either
// says it closes the connection or serves the next request on it. Runs on TCP, since the apptest.Serve pipes still
// read after a deadline.
func Test_Proxy_UploadBoundAnswerKeepsItsWord(t *testing.T) {
	t.Parallel()
	const bound = 100 * time.Millisecond
	failingDial := func(string) (net.Conn, error) {
		time.Sleep(4 * bound)
		return nil, errors.New("upstream unreachable")
	}
	lateDial := func(addr string) (net.Conn, error) {
		time.Sleep(4 * bound)
		return net.Dial(fiber.NetworkTCP4, addr)
	}
	lbc := func(cli fasthttp.BalancingClient) *fasthttp.LBClient {
		return &fasthttp.LBClient{Clients: []fasthttp.BalancingClient{cli}, Timeout: bound}
	}
	slow := fiber.New()
	slow.Post("/", func(c fiber.Ctx) error { time.Sleep(4 * bound); return c.SendString("late") })
	slowAddr := listenUpstream(t, slow)
	pipe, writer := io.Pipe() // no deadline of the client's connection reaches it
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	for name, handler := range map[string]fiber.Handler{
		"DoTimeout with a dial that fails": func(c fiber.Ctx) error {
			return DoTimeout(c, "http://127.0.0.1:9", bound, &fasthttp.Client{Dial: failingDial})
		},
		"DoTimeout with a dial that connects": func(c fiber.Ctx) error {
			return DoTimeout(c, "http://"+slowAddr, bound, &fasthttp.Client{Dial: lateDial})
		},
		"Balancer": Balancer(Config{Client: lbc(&fasthttp.HostClient{Addr: "127.0.0.1:9", Dial: failingDial})}),
		"Balancer with a body of ModifyRequest's never read": Balancer(Config{
			Client:        lbc(&fasthttp.HostClient{Addr: "127.0.0.1:9", Dial: failingDial}),
			ModifyRequest: func(c fiber.Ctx) error { c.Request().SetBodyStream(pipe, -1); return nil },
		}),
		"Balancer with a body of ModifyRequest's sent": Balancer(Config{
			Servers: []string{"http://" + slowAddr}, Timeout: bound,
			ModifyRequest: func(c fiber.Ctx) error {
				c.Request().SetBodyStream(strings.NewReader("replaced"), -1)
				return nil
			},
		}),
		"Balancer with a client that panics": Balancer(Config{Client: lbc(proxyTestPanicClient(4 * bound))}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{StreamRequestBody: true})
			app.Use(recoverer.New())
			app.Get("/ping", func(c fiber.Ctx) error { return c.SendString("pong") })
			app.Post("/", handler)
			conn, err := net.Dial(fiber.NetworkTCP4, listenUpstream(t, app))
			require.NoError(t, err)
			t.Cleanup(func() { conn.Close() }) //nolint:errcheck // closed by the server already when the test fails
			require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))

			body := strings.Repeat("x", 64<<10) // past what the server reads ahead of the handler
			_, err = fmt.Fprintf(conn, proxyTestChunkedPost+"%x\r\n%s\r\n0\r\n\r\n", "/", len(body), body)
			require.NoError(t, err)
			br := bufio.NewReader(conn)
			resp, err := http.ReadResponse(br, nil)
			require.NoError(t, err)
			require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode, apptest.Body(t, resp))
			if resp.Close {
				return
			}
			_, err = conn.Write([]byte("GET /ping HTTP/1.1\r\nHost: example.com\r\n\r\n"))
			require.NoError(t, err)
			resp, err = http.ReadResponse(br, nil)
			require.NoError(t, err, "the answer before went out keep-alive and the connection was dropped after it")
			require.Equal(t, "pong", apptest.Body(t, resp))
		})
	}
}

// A context fasthttp's server is not serving on a connection, as one a test or a server of the caller's builds with
// Init, is forwarded without a hold: setting a deadline on the connection Init leaves panics, and the bound would do
// so on its timer's goroutine, where nothing recovers it.
func Test_Proxy_UploadHoldNeedsAServedConnection(t *testing.T) {
	t.Parallel()
	fctx := &fasthttp.RequestCtx{}
	fctx.Init(&fasthttp.Request{}, nil, nil)
	fctx.Request.SetBodyStream(strings.NewReader("upload"), -1)
	hold := holdUpload(fctx, time.Hour)
	t.Cleanup(func() { hold.release() })
	require.Nil(t, hold)
}

// A client that stops sending is cut off once the bound has passed, whatever read deadline the server that serves
// the request armed: the app's, a server of the caller's, one a HeaderReceived hook sets, or none.
func Test_Proxy_UploadBoundCutsOffAStalledClient(t *testing.T) {
	t.Parallel()
	const bound = 100 * time.Millisecond
	ownServer := func(t *testing.T, app *fiber.App) string {
		t.Helper()
		ln := proxyTestListen(t)
		t.Cleanup(func() { ln.Close() }) //nolint:errcheck // It is fine to ignore the error here
		srv := &fasthttp.Server{Handler: app.Handler(), StreamRequestBody: true, ReadTimeout: 10 * bound}
		go srv.Serve(ln) //nolint:errcheck // ends with the listener
		return ln.Addr().String()
	}
	for name, serve := range map[string]func(t *testing.T, app *fiber.App) string{
		"without a ReadTimeout": listenUpstream,
		"with the app's ReadTimeout": func(t *testing.T, app *fiber.App) string {
			t.Helper()
			app.Server().ReadTimeout = 10 * bound
			return listenUpstream(t, app)
		},
		"on a server of the caller's": ownServer,
		"with a ReadTimeout of a HeaderReceived hook": func(t *testing.T, app *fiber.App) string {
			t.Helper()
			app.Server().HeaderReceived = func(*fasthttp.RequestHeader) fasthttp.RequestConfig {
				return fasthttp.RequestConfig{ReadTimeout: 10 * bound}
			}
			return listenUpstream(t, app)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{StreamRequestBody: true})
			app.Post("/", func(c fiber.Ctx) error {
				return DoTimeout(c, "http://127.0.0.1:9", bound, &fasthttp.Client{Dial: func(string) (net.Conn, error) {
					time.Sleep(4 * bound)
					return nil, errors.New("upstream unreachable")
				}})
			})
			conn, err := net.Dial(fiber.NetworkTCP4, serve(t, app))
			require.NoError(t, err)
			t.Cleanup(func() { conn.Close() }) //nolint:errcheck // closed by the server already
			require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))

			_, err = fmt.Fprintf(conn, proxyTestChunkedPost+"5\r\nhello\r\n", "/")
			require.NoError(t, err)
			br := bufio.NewReader(conn)
			resp, err := http.ReadResponse(br, nil)
			require.NoError(t, err)
			require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode, apptest.Body(t, resp))
			require.True(t, resp.Close, "the rest of the body cannot be read past the bound")
			_, err = br.ReadByte()
			require.ErrorIs(t, err, io.EOF, "the server still waits for the rest of the body")
		})
	}
}

// A body that arrives in pieces within the bound goes through as before, and no bound stays on the client's
// connection once it has passed. One that passes while the upstream is the slow side ends the connection with the
// answer, unless the client's own timeout came first.
func Test_Proxy_StreamedUploadKeepsTheConnection(t *testing.T) {
	t.Parallel()
	const bound, short = time.Second, 200 * time.Millisecond
	upstream := fiber.New()
	upstream.Post("/", func(c fiber.Ctx) error { return c.SendString(strconv.Itoa(len(c.Body()))) })
	upstream.Post("/slow", func(c fiber.Ctx) error {
		time.Sleep(2 * short)
		return c.SendString("late")
	})
	addr := listenUpstream(t, upstream)

	for name, build := range map[string]func(timeout time.Duration) fiber.Handler{
		"DoTimeout": func(timeout time.Duration) fiber.Handler {
			return func(c fiber.Ctx) error { return DoTimeout(c, "http://"+addr+c.Path(), timeout) }
		},
		"Balancer": func(timeout time.Duration) fiber.Handler {
			return Balancer(Config{Servers: []string{addr}, Timeout: timeout})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{StreamRequestBody: true})
			app.Post("/", build(bound))
			app.Post("/slow", build(short))
			ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})
			conn := apptest.Dial(t, ln)
			br := bufio.NewReader(conn)
			// upload sends a chunked body to target in pieces, 50ms apart, and returns the answer.
			upload := func(target string, pieces ...string) *http.Response {
				pieces[0] = fmt.Sprintf(proxyTestChunkedPost, target) + pieces[0]
				for i, piece := range pieces {
					if i > 0 {
						time.Sleep(50 * time.Millisecond)
					}
					_, err := conn.Write([]byte(piece))
					require.NoError(t, err)
				}
				resp, err := http.ReadResponse(br, nil)
				require.NoError(t, err, target)
				return resp
			}

			resp := upload("/", "5\r\nhello\r\n", "5\r\nworld\r\n0\r\n\r\n")
			require.Equal(t, fiber.StatusOK, resp.StatusCode)
			require.Equal(t, "10", apptest.Body(t, resp))

			// Idle until the bound of that exchange has passed: left on the connection, it would end the wait
			// for the next request.
			time.Sleep(bound + 100*time.Millisecond)
			resp = upload("/slow", "3\r\nabc\r\n0\r\n\r\n")
			require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
			require.Equal(t, fasthttp.ErrTimeout.Error(), apptest.Body(t, resp))
			if resp.Close {
				conn = apptest.Dial(t, ln)
				br = bufio.NewReader(conn)
			}

			resp = upload("/", "3\r\nabc\r\n0\r\n\r\n")
			require.Equal(t, fiber.StatusOK, resp.StatusCode)
			require.Equal(t, "3", apptest.Body(t, resp))
		})
	}
}

// Headers larger than WriteBufferSize must still arrive whole.
func Test_Proxy_Balancer_WriteBufferSize(t *testing.T) {
	t.Parallel()
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
		return c.SendString(strconv.Itoa(len(c.Get(fiber.HeaderCookie))))
	})

	app := fiber.New()
	app.Use(Balancer(Config{Servers: []string{addr}, WriteBufferSize: 256}))

	cookie := "session=" + strings.Repeat("a", 2000)
	req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderCookie, cookie))

	apptest.ExpectBody(t, app, req, fiber.StatusOK, strconv.Itoa(len(cookie)))
}

type proxyTestCountingListener struct {
	net.Listener
	accepted *atomic.Int32
}

func (l proxyTestCountingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return conn, err //nolint:wrapcheck // the listener's error, for the server
}

// A request fasthttp cannot write is refused before it takes a connection to the upstream.
func Test_Proxy_UnsendableRequest(t *testing.T) {
	t.Parallel()
	form := func(boundary string) string {
		return "--" + boundary + "\r\nContent-Disposition: form-data; name=\"x\"\r\n\r\nv\r\n--" + boundary + "--\r\n"
	}
	for _, tc := range []struct {
		name, boundary string
		status         int
	}{
		{name: "writable", boundary: "a-b", status: fiber.StatusOK},
		{name: "a boundary byte the writer refuses", boundary: "a@b", status: fiber.StatusBadRequest},
		{name: "a boundary too long to write", boundary: strings.Repeat("b", 71), status: fiber.StatusBadRequest},
	} {
		for _, method := range []string{fiber.MethodPut, fiber.MethodPost} {
			t.Run(tc.name+"/"+method, func(t *testing.T) {
				t.Parallel()
				var accepted atomic.Int32
				upstream := fiber.New()
				upstream.Use(func(c fiber.Ctx) error { return c.SendString(c.FormValue("x")) })
				ln := proxyTestCountingListener{Listener: proxyTestListen(t), accepted: &accepted}
				startServer(upstream, ln)
				for name, handler := range proxyTestHandlersUnder(ln.Addr().String(), proxyTestAllowPrivatePolicy(), nil) {
					app := fiber.New()
					app.Use(handler)
					before := accepted.Load()
					req := httptest.NewRequest(method, "/", strings.NewReader(form(tc.boundary)))
					req.Header.Set(fiber.HeaderContentType, "multipart/form-data; boundary="+tc.boundary)
					resp := apptest.Expect(t, app, req, tc.status)
					if tc.status == fiber.StatusOK {
						require.Equal(t, "v", apptest.Body(t, resp), name)
						continue
					}
					require.Equal(t, before, accepted.Load(), "%s took an upstream connection", name)
				}
			})
		}
	}

	t.Run("no Host", func(t *testing.T) {
		t.Parallel()
		var accepted atomic.Int32
		upstream := fiber.New()
		upstream.Use(func(c fiber.Ctx) error { return c.SendString(c.Host()) })
		ln := proxyTestCountingListener{Listener: proxyTestListen(t), accepted: &accepted}
		startServer(upstream, ln)
		app := fiber.New()
		app.Use(Balancer(Config{Servers: []string{ln.Addr().String()}}))
		for _, raw := range []string{"GET / HTTP/1.0\r\n\r\n", "GET / HTTP/1.1\r\nHost: example.com\r\nConnection: host\r\n\r\n"} {
			resp := serveParsed(t, app, proxyTestRequest(t), raw)
			if resp.StatusCode() == fiber.StatusOK {
				require.Equal(t, "example.com", string(resp.Body()), "Connection does not remove Host")
				continue
			}
			require.Equal(t, fiber.StatusBadRequest, resp.StatusCode())
		}
		require.Equal(t, int32(1), accepted.Load())

		// A Host that ModifyRequest sets is the one the request goes out with.
		named := fiber.New()
		named.Use(Balancer(Config{Servers: []string{ln.Addr().String()}, ModifyRequest: func(c fiber.Ctx) error {
			c.Request().Header.SetHost("backend.example")
			return nil
		}}))
		resp := serveParsed(t, named, proxyTestRequest(t), "GET / HTTP/1.0\r\n\r\n")
		require.Equal(t, fiber.StatusOK, resp.StatusCode())
		require.Equal(t, "backend.example", string(resp.Body()))
	})
}

// A multipart body the server did not parse into a form goes out as received, whatever its boundary: only a parsed
// form is written again, which mime/multipart refuses for a boundary RFC 2046 does not allow.
func Test_Proxy_UnparsedFormGoesAsReceived(t *testing.T) {
	t.Parallel()
	boundary := strings.Repeat("b", 71)
	form := "--" + boundary + "\r\nContent-Disposition: form-data; name=\"x\"\r\n\r\nv\r\n--" + boundary + "--\r\n"
	upstream := fiber.New()
	upstream.Use(func(c fiber.Ctx) error { return c.SendString(c.FormValue("x")) })
	ln := proxyTestListen(t)
	startServer(upstream, ln)
	for name, tc := range map[string]struct {
		cfg     fiber.Config
		chunked bool
		gzip    bool // under a name in lower case
		behind  bool // net/http's server, which parses none
	}{
		"a coded body":                 {gzip: true, cfg: fiber.Config{DisableHeaderNormalizing: true}},
		"DisablePreParseMultipartForm": {cfg: fiber.Config{DisablePreParseMultipartForm: true}},
		"StreamRequestBody":            {cfg: fiber.Config{StreamRequestBody: true}},
		"a body of no declared length": {chunked: true},
		"FiberApp":                     {behind: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for handler, h := range proxyTestHandlersUnder(ln.Addr().String(), proxyTestAllowPrivatePolicy(), nil) {
				app := fiber.New(tc.cfg)
				app.Use(h)
				body := form
				if tc.gzip {
					body = string(fasthttp.AppendGzipBytes(nil, []byte(form)))
				}
				req := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader(body))
				req.Header.Set(fiber.HeaderContentType, "multipart/form-data; boundary="+boundary)
				if tc.gzip {
					req.Header["content-encoding"] = []string{"gzip"}
				}
				if tc.chunked {
					req.ContentLength, req.TransferEncoding = -1, []string{"chunked"}
				}
				if tc.behind {
					rec := httptest.NewRecorder()
					adaptor.FiberApp(app)(rec, req)
					require.Equal(t, "v", rec.Body.String(), handler)
					continue
				}
				require.Equal(t, "v", apptest.Body(t, apptest.Expect(t, app, req, fiber.StatusOK)), handler)
			}
		})
	}
}

func Test_Proxy_RetryConnectionErrors(t *testing.T) {
	t.Parallel()
	unwritable := errors.New("error when marshaling multipart form")
	for _, tc := range []struct {
		err    error
		method string
		want   bool
	}{
		{method: fiber.MethodGet, err: io.EOF, want: true},
		{method: fiber.MethodHead, err: io.ErrUnexpectedEOF, want: true},
		{method: fiber.MethodPut, err: fmt.Errorf("read: %w", &net.OpError{Op: "read", Err: errors.New("reset")}), want: true},
		{method: fiber.MethodPost, err: io.EOF},
		{method: fiber.MethodGet, err: unwritable},
		{method: fiber.MethodPut, err: unwritable},
	} {
		req := proxyTestRequest(t)
		req.Header.SetMethod(tc.method)
		reset, retry := retryConnectionErrors(req, 1, tc.err)
		require.False(t, reset)
		require.Equal(t, tc.want, retry, "%s after %v", tc.method, tc.err)
	}
	require.NotNil(t, defaultClient.RetryIfErr)
	cfg := configDefault(Config{Servers: []string{"http://upstream.example"}})
	require.NotNil(t, newHostClient(mustParseTestURL(t, "http://upstream.example:8080"), &cfg, DefaultSecurityPolicy()).RetryIfErr)
}

// cgiVariable returns the name a CGI gateway hands name on under, less the HTTP_ in front (RFC 3875 Section 4.1.18), for
// one that reads any punctuation as "_".
func cgiVariable(name []byte) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune("!#$%&'*+-.^`|~", r) {
			return '_'
		}
		return r
	}, strings.ToUpper(string(name)))
}

func Test_Proxy_RealIPAliasesRemoved(t *testing.T) {
	t.Parallel()
	for _, tc := range realIPHandlers() {
		for _, normalizing := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s normalizing=%v", tc.name, normalizing), func(t *testing.T) {
				t.Parallel()
				seen := make(chan []string, 1)
				_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
					var lines []string
					for k, v := range c.Request().Header.All() {
						if name := cgiVariable(k); name == "X_REAL_IP" || name == "X_REAL_IPS" {
							lines = append(lines, name+"="+string(v))
						}
					}
					seen <- lines
					return c.SendString("upstream")
				})
				app := fiber.New(fiber.Config{DisableHeaderNormalizing: !normalizing})
				app.Use(tc.build(addr))
				send := sendRaw
				if !normalizing {
					send = sendRawUnnormalized
				}
				body := send(t, app, rawGet+"X_Real_IP: 6.6.6.6\r\nx_real-ip: 6.6.6.6\r\nX-REAL_IP: 6.6.6.6\r\n"+
					"X_Real_IP: 6.6.6.6\r\nX.Real.IP: 6.6.6.6\r\nx~real|ip: 6.6.6.6\r\nX-Real!IP: 6.6.6.6\r\n"+
					"X_Real_IPs: kept\r\nX-Real-IP: 6.6.6.6\r\n\r\n")
				require.Equal(t, "upstream", body)
				lines := apptest.Recv(t, seen, 5*time.Second)
				require.Len(t, lines, 2, "one X-Real-IP, and the field that is not one: %v", lines)
				require.Contains(t, lines, "X_REAL_IPS=kept")
				require.NotContains(t, lines, "X_REAL_IP=6.6.6.6")
			})
		}
	}
}

func Test_Proxy_IsRealIPAlias(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{
		"X_Real_IP": true, "x-real.ip": true, "X!Real-IP": true, "X~REAL|IP": true,
		"X-Real-IP": false, "x-real-ip": false, "XaReal-IP": false, "X-Real9IP": false, "X-Real-I_": false, "X_Real_IPs": false,
	} {
		require.Equal(t, want, isRealIPAlias([]byte(name)), name)
	}
}

func Test_Proxy_RealIPAliasLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range realIPHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			addr, seen := proxyTestFieldLinesUpstream(t, "", realIPHeader, "X_Real_IP")
			app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
			app.Use(tc.build(addr))
			for n, status := range map[int]int{
				maxConnectionOptions:     fiber.StatusOK,
				maxConnectionOptions + 1: fiber.StatusRequestHeaderFieldsTooLarge,
			} {
				req := apptest.Req(fiber.MethodGet, "/", apptest.WithHost("example.com"))
				for _, k := range caseSpellings("x_real_ip", n) {
					req.Header[k] = []string{"6.6.6.6"} // assigned, not added, which would canonicalize the key
				}
				apptest.Expect(t, app, req, status)
				if status == fiber.StatusOK {
					require.Equal(t, []string{"X-Real-Ip=0.0.0.0"}, apptest.Recv(t, seen, 5*time.Second))
				}
			}
		})
	}
}

// Sequential: AllocsPerRun panics in a parallel test.
func Test_Proxy_ScreenFieldNamesDoesNotAllocate(t *testing.T) {
	req := proxyTestRequest(t)
	proxyTestReadRequest(t, req, rawGet+"X-Real-IP: 6.6.6.6\r\nX_Request_ID: 1\r\nAccept: */*\r\n\r\n")
	require.Zero(t, testing.AllocsPerRun(100, func() {
		if screenFieldNames(&req.Header, true) != nil {
			t.Fatal("refused")
		}
	}))
}

func Test_Proxy_FieldNameNotATokenRefused(t *testing.T) {
	t.Parallel()
	handlers := trailerHandlers()
	keeping := proxyTestAllowPrivatePolicy()
	keeping.KeepHopByHopHeaders = true
	for _, name := range []string{"Balancer", "Forward"} {
		build := func(addr string) fiber.Handler { return proxyTestHandlersUnder(addr, keeping, nil)[name] }
		handlers = append(handlers, realIPHandler{name: name + " keeping hop-by-hop", build: build})
	}
	for _, tc := range handlers {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var forwarded atomic.Int32
			_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
				forwarded.Add(1)
				return c.SendString("upstream")
			})
			app := fiber.New()
			app.Use(tc.build(addr))
			for _, lines := range []string{"X Y: z", "X_Real_IP: 10.0.0.5\r\nX Y: z", "Connection: X Y\r\nX Y: z"} {
				resp := serveParsed(t, app, proxyTestRequest(t), rawGet+lines+"\r\n\r\n")
				require.Equal(t, fiber.StatusBadRequest, resp.StatusCode(), lines)
			}
			require.Zero(t, forwarded.Load(), "none of them may reach the upstream")
			require.Equal(t, "upstream", sendRaw(t, app, rawGet+"X-Y: z\r\n\r\n"))
			require.Equal(t, int32(1), forwarded.Load())
		})
	}
}

// Test_Proxy_MaxForwards checks that every helper applies Max-Forwards to a TRACE and to an OPTIONS (RFC 9110
// Section 7.6.2): the value is counted down for the upstream, one that is no count is forwarded as received, and a
// request with Max-Forwards: 0 is not forwarded. The proxy answers it as the final recipient, which it cannot do for
// a TRACE and does for an OPTIONS: 200 without content, the app's RequestMethods in Allow.
func Test_Proxy_MaxForwards(t *testing.T) {
	t.Parallel()
	handlers := append(trailerHandlers(), realIPHandler{name: "DoRedirects", build: func(addr string) fiber.Handler {
		return func(c fiber.Ctx) error { return DoRedirects(c, "http://"+addr, 1) }
	}})
	for _, tc := range handlers {
		for _, method := range []string{fiber.MethodTrace, fiber.MethodOptions} {
			t.Run(tc.name+" "+method, func(t *testing.T) {
				t.Parallel()
				var forwarded atomic.Int32
				upstream := fiber.New()
				upstream.Use(func(c fiber.Ctx) error {
					forwarded.Add(1)
					return c.SendString(c.Get(fiber.HeaderMaxForwards))
				})
				ln := proxyTestListen(t)
				startServer(upstream, ln)
				app := fiber.New()
				app.Use(tc.build(ln.Addr().String()))
				// The last one is past any int: the largest value the proxy supports goes out for it.
				for maxForwards, want := range map[string]string{
					"2": "1", "": "", "x": "x", "99999999999999999999": strconv.Itoa(math.MaxInt - 1),
				} {
					req := apptest.Req(method, "/", apptest.WithHeaderIf(fiber.HeaderMaxForwards, maxForwards))
					apptest.ExpectBody(t, app, req, fiber.StatusOK, want)
				}

				last := apptest.Req(method, "/", apptest.WithHeader(fiber.HeaderMaxForwards, "0"))
				if method == fiber.MethodTrace {
					apptest.Expect(t, app, last, fiber.StatusNotImplemented)
				} else {
					resp := apptest.ExpectBody(t, app, last, fiber.StatusOK, "")
					require.Equal(t, "0", resp.Header.Get(fiber.HeaderContentLength))
					require.Equal(t, strings.Join(fiber.DefaultMethods, ", "), resp.Header.Get(fiber.HeaderAllow))
				}
				require.Equal(t, int32(4), forwarded.Load(), "the request with Max-Forwards: 0 stays at this hop")
			})
		}
	}

	t.Run("methods of the app", func(t *testing.T) {
		t.Parallel()
		_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error { return c.SendString("upstream") })
		app := fiber.New(fiber.Config{RequestMethods: []string{fiber.MethodGet, fiber.MethodOptions, "PURGE"}})
		app.Use(func(c fiber.Ctx) error {
			c.Set(fiber.HeaderVary, fiber.HeaderOrigin)
			return c.Next()
		}, Balancer(Config{Servers: []string{addr}}))
		last := apptest.Req(fiber.MethodOptions, "/", apptest.WithHeader(fiber.HeaderMaxForwards, "0"))
		resp := apptest.ExpectBody(t, app, last, fiber.StatusOK, "")
		require.Equal(t, "GET, OPTIONS, PURGE", resp.Header.Get(fiber.HeaderAllow))
		require.Equal(t, fiber.HeaderOrigin, resp.Header.Get(fiber.HeaderVary), "the answer is the app's own")
	})
}

// Test_Proxy_TraceWithContent checks that no helper forwards a TRACE that carries content, which a client MUST NOT send
// (RFC 9110 Section 9.3.8), however it is framed and whether or not the server streams it.
func Test_Proxy_TraceWithContent(t *testing.T) {
	t.Parallel()
	for _, tc := range trailerHandlers() {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s stream=%t", tc.name, stream), func(t *testing.T) {
				t.Parallel()
				var forwarded atomic.Int32
				upstream := fiber.New()
				upstream.Use(func(fiber.Ctx) error {
					forwarded.Add(1)
					return nil
				})
				app := fiber.New(fiber.Config{StreamRequestBody: stream})
				app.Use(tc.build(listenUpstream(t, upstream)))
				apptest.Expect(t, app, apptest.Req(fiber.MethodTrace, "/"), fiber.StatusOK)
				for _, size := range []int64{2, -1} { // -1 is sent chunked
					req := httptest.NewRequest(fiber.MethodTrace, "/", strings.NewReader("hi"))
					req.ContentLength = size
					apptest.Expect(t, app, req, fiber.StatusBadRequest)
				}
				require.Equal(t, int32(1), forwarded.Load())
			})
		}
	}
}

// Test_Proxy_DoRedirects_MaxForwards checks that a redirect hop, sent as the request or as a copy of it, carries the
// value counted down once, as the first hop does.
func Test_Proxy_DoRedirects_MaxForwards(t *testing.T) {
	t.Parallel()
	target := fiber.New()
	target.All("/same", func(c fiber.Ctx) error {
		c.Location("/final")
		return c.SendStatus(fiber.StatusTemporaryRedirect)
	})
	target.All("/other", func(c fiber.Ctx) error {
		c.Location("http://" + loopbackAlias(t, string(c.Request().Host())) + "/final")
		return c.SendStatus(fiber.StatusTemporaryRedirect)
	})
	target.All("/final", func(c fiber.Ctx) error {
		return c.SendString(c.Method() + " " + c.Get(fiber.HeaderMaxForwards))
	})
	addr := listenUpstream(t, target)

	for _, method := range []string{fiber.MethodTrace, fiber.MethodOptions} {
		for _, path := range []string{"/same", "/other"} {
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error { return DoRedirects(c, "http://"+addr+path, 1) })
			req := apptest.Req(method, "/", apptest.WithHeader(fiber.HeaderMaxForwards, "2"))
			apptest.ExpectBody(t, app, req, fiber.StatusOK, method+" 1")
		}
	}
}

// Test_Proxy_MaxForwardsPutBack checks that the value counted down for the upstream goes back to the request as it
// was received once the exchange is over, as the Host and the URI do: a handler that tries another upstream after
// an error forwards it counted down once, not twice, and the middleware after the proxy reads it as it came, in the
// spelling it came in.
func Test_Proxy_MaxForwardsPutBack(t *testing.T) {
	t.Parallel()
	upstream := fiber.New()
	upstream.Use(func(c fiber.Ctx) error { return c.SendString(c.Get(fiber.HeaderMaxForwards)) })
	addr := listenUpstream(t, upstream)
	// An upstream that closes every connection it accepts, so a Do against it fails after the countdown.
	closing := proxyTestListen(t)
	t.Cleanup(func() { closing.Close() }) //nolint:errcheck // closed when the test ends
	go func() {
		for {
			conn, err := closing.Accept()
			if err != nil {
				return
			}
			conn.Close() //nolint:errcheck // the close is the only answer
		}
	}()
	failing := "http://" + closing.Addr().String()

	// retry tries the failing upstream first and reports whether that failed, then the one that answers.
	retry := func(failed *bool) fiber.Handler {
		return func(c fiber.Ctx) error {
			*failed = Do(c, failing) != nil
			return Do(c, "http://"+addr)
		}
	}
	// lines records the Max-Forwards lines the request carries after the handlers, as name and value.
	lines := func(seen *[]string) fiber.Handler {
		return func(c fiber.Ctx) error {
			err := c.Next()
			for k, v := range c.Request().Header.All() {
				if utils.EqualFold(string(k), fiber.HeaderMaxForwards) {
					*seen = append(*seen, string(k)+": "+string(v))
				}
			}
			return err
		}
	}

	for _, method := range []string{fiber.MethodTrace, fiber.MethodOptions} {
		t.Run("Do "+method, func(t *testing.T) {
			t.Parallel()
			var seen []string
			var failed bool
			app := fiber.New()
			app.Use(lines(&seen), retry(&failed))
			for received, forwarded := range map[string]string{"3": "2", "1": "0"} {
				seen, failed = nil, false
				req := apptest.Req(method, "/", apptest.WithHeader(fiber.HeaderMaxForwards, received))
				apptest.ExpectBody(t, app, req, fiber.StatusOK, forwarded)
				require.True(t, failed, "the first upstream closes the connection")
				require.Equal(t, []string{fiber.HeaderMaxForwards + ": " + received}, seen)
			}
		})
	}

	t.Run("names as the peer spelled them", func(t *testing.T) {
		t.Parallel()
		var seen []string
		var failed bool
		app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
		app.Use(lines(&seen), retry(&failed))
		req := apptest.Req(fiber.MethodOptions, "/")
		req.Header["max-forwards"] = []string{"3"}
		apptest.ExpectBody(t, app, req, fiber.StatusOK, "2")
		require.True(t, failed, "the first upstream closes the connection")
		require.Equal(t, []string{"max-forwards: 3"}, seen)
	})

	t.Run("Balancer", func(t *testing.T) {
		t.Parallel()
		var seen []string
		app := fiber.New()
		app.Use(lines(&seen), Balancer(Config{Servers: []string{addr}}))
		req := apptest.Req(fiber.MethodOptions, "/", apptest.WithHeader(fiber.HeaderMaxForwards, "3"))
		apptest.ExpectBody(t, app, req, fiber.StatusOK, "2")
		require.Equal(t, []string{fiber.HeaderMaxForwards + ": 3"}, seen)
	})
}

// Test_Proxy_MaxForwardsSpellingLimit checks that under DisableHeaderNormalizing a TRACE or an OPTIONS spelling
// Max-Forwards in more ways than the proxy removes is refused, not forwarded with the received lines beside the
// counted one.
func Test_Proxy_MaxForwardsSpellingLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range trailerHandlers() {
		for _, method := range []string{fiber.MethodTrace, fiber.MethodOptions} {
			t.Run(tc.name+" "+method, func(t *testing.T) {
				t.Parallel()
				var forwarded atomic.Int32
				upstream := fiber.New()
				upstream.Use(func(c fiber.Ctx) error {
					forwarded.Add(1)
					return c.SendStatus(fiber.StatusOK)
				})
				ln := proxyTestListen(t)
				startServer(upstream, ln)
				app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
				app.Use(tc.build(ln.Addr().String()))
				for n, status := range map[int]int{
					maxConnectionOptions:     fiber.StatusOK,
					2 * maxConnectionOptions: fiber.StatusRequestHeaderFieldsTooLarge,
				} {
					req := apptest.Req(method, "/")
					for _, k := range caseSpellings("max-forwards", n) {
						req.Header[k] = []string{"5"}
					}
					apptest.Expect(t, app, req, status)
				}
				require.Equal(t, int32(1), forwarded.Load())
			})
		}
	}
}

// Behind compress a date in If-Range names two forms of a file, the encoded one and the upstream's, so the upstream is
// given no Range that goes by it (RFC 9110 Section 13.1.5). A middleware in front of the proxy sees the request as it came.
func Test_Proxy_IfRangeBehindCompress(t *testing.T) {
	t.Parallel()
	const content = "0123456789"
	modified := time.Now().Add(-time.Hour)
	date := modified.UTC().Format(http.TimeFormat)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "f.txt", modified, strings.NewReader(content))
	}))
	t.Cleanup(upstream.Close)
	forward, balancer := Forward(upstream.URL), Balancer(Config{Servers: []string{upstream.URL}})
	for _, tc := range []struct {
		handler             fiber.Handler
		name, ifRange, want string
		disableNormalizing  bool
	}{
		{name: "Forward", handler: forward, ifRange: date, want: content},
		{name: "Forward, names not normalized", handler: forward, ifRange: date, want: content, disableNormalizing: true},
		{name: "Forward, no If-Range", handler: forward, want: content[5:]},
		{name: "Forward, If-Range removed ahead of it", ifRange: date, want: content[5:], handler: func(c fiber.Ctx) error {
			c.Request().Header.Del(fiber.HeaderIfRange)
			defer c.Request().Header.Set(fiber.HeaderIfRange, date)
			return forward(c)
		}},
		{name: "Balancer", handler: balancer, ifRange: date, want: content},
		{name: "Balancer, no If-Range", handler: balancer, want: content[5:]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			names := [2]string{fiber.HeaderRange, fiber.HeaderIfRange}
			if tc.disableNormalizing {
				names = [2]string{"range", "if-range"}
			}
			var after [2]string
			app := fiber.New(fiber.Config{DisableHeaderNormalizing: tc.disableNormalizing})
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				after = [2]string{c.Get(names[0]), c.Get(names[1])}
				return err
			}, compress.New(), tc.handler)
			req := apptest.Req(fiber.MethodGet, "/f.txt")
			req.Header[names[0]] = []string{"bytes=5-"}
			if tc.ifRange != "" {
				req.Header[names[1]] = []string{tc.ifRange}
			}
			require.Equal(t, tc.want, apptest.Body(t, apptest.Do(t, app, req)))
			require.Equal(t, [2]string{"bytes=5-", tc.ifRange}, after)
		})
	}
}

func Test_Proxy_DoRedirects_LowercaseLocationWithoutNormalizing(t *testing.T) {
	t.Parallel()
	upstream := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
	upstream.Get("/start", func(c fiber.Ctx) error {
		c.Response().Header.Set("location", "/final")
		return c.SendStatus(fiber.StatusFound)
	})
	upstream.Get("/final", func(c fiber.Ctx) error {
		return c.SendString("reached")
	})
	addr := listenUpstream(t, upstream)

	cli := &fasthttp.Client{DisableHeaderNamesNormalizing: true}
	app := fiber.New()
	app.Get("/go", func(c fiber.Ctx) error {
		return DoRedirects(c, "http://"+addr+"/start", 3, cli)
	})

	apptest.ExpectBody(t, app, "/go", fiber.StatusOK, "reached")
}
