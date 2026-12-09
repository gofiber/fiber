package proxy

import (
	"bufio"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// Test_Proxy_LeavesTheProtocolAsReceived pins that the request keeps its protocol after Do and Balancer spoke
// HTTP/1.1 to the upstream: c.SendEarlyHints (RFC 9110 Section 15.2 forbids a 1xx for an HTTP/1.0 client)
// and the logger read it after Next returns.
func Test_Proxy_LeavesTheProtocolAsReceived(t *testing.T) {
	t.Parallel()
	upstream := fiber.New()
	upstream.All("/*", func(c fiber.Ctx) error { return c.SendString(c.Protocol()) })
	addr := listenUpstream(t, upstream)
	for _, proto := range []string{"HTTP/2", "HTTP/1.0", "HTTP/1.1"} {
		for name, forward := range map[string]fiber.Handler{
			"Do":       func(c fiber.Ctx) error { return Do(c, "http://"+addr+"/") },
			"Balancer": Balancer(Config{Servers: []string{"http://" + addr}}),
		} {
			t.Run(name+"/"+proto, func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				var before, after string
				app.Use(func(c fiber.Ctx) error {
					c.Request().Header.SetProtocol(proto)
					before = strings.Clone(c.Protocol())
					err := c.Next()
					after = c.Protocol()
					return err
				})
				app.Use(forward)
				// the upstream is always spoken to in HTTP/1.1
				apptest.ExpectBody(t, app, "/", fiber.StatusOK, "HTTP/1.1")
				require.Equal(t, proto, before)
				require.Equal(t, proto, after)
			})
		}
	}
}

// Test_Proxy_SendsItsOwnVersion_CloseDelimitedBody pins the case that corrupted a body: an HTTP/1.0 upstream that
// ends its body by closing the connection, read by a client that streams. The proxy sends such a body chunked, which
// a client does not undo under an HTTP/1.0 status line (RFC 9112 Section 6.1): it took the chunk sizes for content.
func Test_Proxy_SendsItsOwnVersion_CloseDelimitedBody(t *testing.T) {
	t.Parallel()
	ln := proxyTestListen(t)
	t.Cleanup(func() { ln.Close() }) //nolint:errcheck // closed again when the test ends
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close() //nolint:errcheck // the close ends the body
				// The request has no body: its header section is all there is to read.
				reader := bufio.NewReader(conn)
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					if line == "\r\n" {
						break
					}
				}
				_, _ = conn.Write([]byte("HTTP/1.0 200 OK\r\nContent-Type: text/plain\r\n\r\nclose-delimited body")) //nolint:errcheck // the test reads what arrived
			}()
		}
	}()

	app := fiber.New()
	streaming := &fasthttp.Client{StreamResponseBody: true}
	app.Use(func(c fiber.Ctx) error { return Do(c, "http://"+ln.Addr().String()+"/", streaming) })
	served := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})

	conn := apptest.Dial(t, served)
	_, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"))
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	require.Equal(t, "HTTP/1.1", resp.Proto)
	require.Equal(t, "close-delimited body", apptest.Body(t, resp))
}

// Test_Proxy_Do_LeavesTheUserAgentAsReceived pins that the User-Agent fasthttp gives a request that has none,
// the name of the client or "fasthttp", does not stay on the request for a later hop or for the middleware
// that runs after Next.
func Test_Proxy_Do_LeavesTheUserAgentAsReceived(t *testing.T) {
	t.Parallel()
	echo := func() string {
		upstream := fiber.New()
		upstream.All("/*", func(c fiber.Ctx) error { return c.SendString("ua=" + c.Get(fiber.HeaderUserAgent)) })
		return listenUpstream(t, upstream)
	}
	checkAddr, nextAddr := echo(), echo()
	for _, tc := range []struct {
		client  *fasthttp.Client
		name    string
		inbound string
		doSees  string
	}{
		{name: "default fasthttp client", client: &fasthttp.Client{}, doSees: "ua=fasthttp"},
		{name: "named client", client: &fasthttp.Client{Name: "svc"}, doSees: "ua=svc"},
		{name: "client without a default", client: &fasthttp.Client{NoDefaultUserAgentHeader: true}, doSees: "ua="},
		{name: "User-Agent of the client kept", client: &fasthttp.Client{}, inbound: "curl/8", doSees: "ua=curl/8"},
		{
			name: "name set by ConfigureClient", doSees: "ua=svc",
			client: &fasthttp.Client{NoDefaultUserAgentHeader: true, ConfigureClient: func(hc *fasthttp.HostClient) error {
				hc.Name = "svc"
				return nil
			}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			var seen, after string
			app.Use(func(c fiber.Ctx) error {
				if err := Do(c, "http://"+checkAddr+"/", tc.client); err != nil {
					return err
				}
				seen, after = string(c.Response().Body()), c.Get(fiber.HeaderUserAgent)
				return c.Next()
			})
			app.Use(Forward("http://" + nextAddr))
			req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeaderIf(fiber.HeaderUserAgent, tc.inbound))
			resp := apptest.Expect(t, app, req, fiber.StatusOK)
			require.Equal(t, tc.doSees, seen)
			require.Equal(t, tc.inbound, after)
			require.Equal(t, "ua="+tc.inbound, apptest.Body(t, resp), "the next hop got what the client sent")
		})
	}
}

// Test_Proxy_Balancer_LeavesTheUserAgentAndHostAsReceived pins what Do's tests above pin, for Balancer behind a host client of
// the caller's: such a client gives a request that has no User-Agent its name, or "fasthttp", and writes the host of the
// URI it parsed, in lower case, into the Host field. Neither stays on the request for the middleware that runs after Next
// or for a later hop.
func Test_Proxy_Balancer_LeavesTheUserAgentAndHostAsReceived(t *testing.T) {
	t.Parallel()
	upstream := fiber.New()
	upstream.All("/*", func(c fiber.Ctx) error { return c.SendString("ua=" + c.Get(fiber.HeaderUserAgent)) })
	addr := listenUpstream(t, upstream)
	for _, tc := range []struct {
		client  *fasthttp.HostClient
		name    string
		inbound string
		sees    string
	}{
		{name: "default host client", client: &fasthttp.HostClient{Addr: addr}, sees: "ua=fasthttp"},
		{name: "named host client", client: &fasthttp.HostClient{Addr: addr, Name: "svc"}, sees: "ua=svc"},
		{name: "host client without a default", client: &fasthttp.HostClient{Addr: addr, NoDefaultUserAgentHeader: true}, sees: "ua="},
		{name: "User-Agent of the client kept", client: &fasthttp.HostClient{Addr: addr}, inbound: "curl/8", sees: "ua=curl/8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			var userAgent, host string
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				userAgent, host = c.Get(fiber.HeaderUserAgent), string(c.Request().Header.Host())
				return err
			})
			app.Use(Balancer(Config{Client: &fasthttp.LBClient{Clients: []fasthttp.BalancingClient{tc.client}}}))
			req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeaderIf(fiber.HeaderUserAgent, tc.inbound), apptest.WithHost("Example.COM"))
			require.Equal(t, tc.sees, apptest.Body(t, apptest.Expect(t, app, req, fiber.StatusOK)))
			require.Equal(t, tc.inbound, userAgent)
			require.Equal(t, "Example.COM", host)
		})
	}
}

// Test_Proxy_SendsItsOwnVersion pins that the response goes out in the proxy's own HTTP version, whichever one the
// upstream answered in: an intermediary must not forward the start-line as it received it (RFC 9112 Section 2.3).
// Under an HTTP/1.0 status line a client reads the connection as closed and takes no chunked body.
func Test_Proxy_SendsItsOwnVersion(t *testing.T) {
	t.Parallel()
	upstreamIn := func(proto string) string {
		upstream := fiber.New()
		upstream.All("/*", func(c fiber.Ctx) error {
			c.Response().Header.SetProtocol([]byte(proto))
			c.Response().Header.SetStatusMessage([]byte("Fine"))
			return c.SendString("upstream")
		})
		return listenUpstream(t, upstream)
	}
	streaming := &fasthttp.Client{StreamResponseBody: true}

	for _, proto := range []string{"HTTP/1.0", "HTTP/1.1", "HTTP/1.2", "HTTP/2.0"} {
		addr := upstreamIn(proto)
		for name, forward := range map[string]fiber.Handler{
			"Do":              func(c fiber.Ctx) error { return Do(c, "http://"+addr+"/") },
			"Do, streamed":    func(c fiber.Ctx) error { return Do(c, "http://"+addr+"/", streaming) },
			"DoRedirects":     func(c fiber.Ctx) error { return DoRedirects(c, "http://"+addr+"/", 1) },
			"Forward":         Forward("http://" + addr + "/"),
			"Balancer":        Balancer(Config{Servers: []string{"http://" + addr}}),
			"BalancerForward": BalancerForward([]string{"http://" + addr}),
		} {
			t.Run(name+"/"+proto, func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				var seen string
				app.Use(func(c fiber.Ctx) error {
					err := c.Next()
					seen = string(c.Response().Header.Protocol())
					return err
				})
				app.Use(forward)
				ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})

				conn := apptest.Dial(t, ln)
				_, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n"))
				require.NoError(t, err)
				raw, err := io.ReadAll(conn)
				require.NoError(t, err)
				statusLine, _, found := strings.Cut(string(raw), "\r\n")
				require.True(t, found)
				// The reason phrase is the upstream's to choose.
				require.Equal(t, "HTTP/1.1 200 Fine", statusLine)
				require.True(t, strings.HasSuffix(string(raw), "upstream") || strings.HasSuffix(string(raw), "upstream\r\n0\r\n\r\n"), string(raw))
				require.Equal(t, "HTTP/1.1", seen, "what runs after the proxy reads the version that is sent")
			})
		}
	}
}
