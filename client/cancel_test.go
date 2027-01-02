package client

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/tlstest"
)

// connFaults are the errors a faultConn answers with: its deadline setters and its writes fail as set.
type connFaults struct {
	deadline, writeDeadline, readDeadline, write error
}

// faultConn is a connection that fails as its faults say and sends on closed once when it is closed.
type faultConn struct {
	net.Conn
	closed chan<- struct{}
	faults connFaults
	once   sync.Once
}

func (c *faultConn) SetDeadline(t time.Time) error {
	if c.faults.deadline != nil {
		return c.faults.deadline
	}
	return c.Conn.SetDeadline(t) //nolint:wrapcheck // a transparent wrapper
}

func (c *faultConn) SetWriteDeadline(t time.Time) error {
	if c.faults.writeDeadline != nil {
		return c.faults.writeDeadline
	}
	return c.Conn.SetWriteDeadline(t) //nolint:wrapcheck // a transparent wrapper
}

func (c *faultConn) SetReadDeadline(t time.Time) error {
	if c.faults.readDeadline != nil {
		return c.faults.readDeadline
	}
	return c.Conn.SetReadDeadline(t) //nolint:wrapcheck // a transparent wrapper
}

func (c *faultConn) Write(p []byte) (int, error) {
	if c.faults.write != nil {
		return 0, c.faults.write
	}
	return c.Conn.Write(p) //nolint:wrapcheck // a transparent wrapper
}

func (c *faultConn) Close() error {
	c.once.Do(func() { c.closed <- struct{}{} })
	return c.Conn.Close() //nolint:wrapcheck // a transparent wrapper
}

// timeoutError is a write error that reports a timeout, as a passed deadline does.
type timeoutError struct{}

func (timeoutError) Error() string { return "write timed out" }
func (timeoutError) Timeout() bool { return true }

// faultDial dials ts through a faultConn with faults, sending on closed when the connection is closed.
func faultDial(ts *testServer, faults connFaults, closed chan<- struct{}) fasthttp.DialFunc {
	return func(addr string) (net.Conn, error) {
		conn, err := ts.dial()(addr)
		if err != nil {
			return nil, err
		}
		return &faultConn{Conn: conn, closed: closed, faults: faults}, nil
	}
}

// okServer serves "ok" at / and stops when the test ends.
func okServer(t *testing.T) *testServer {
	t.Helper()
	ts := startTestServer(t, func(app *fiber.App) {
		app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
	})
	t.Cleanup(ts.stop)
	return ts
}

// Test_RoundTripCancelable_Faults checks the exchange of a client made by New under a context that can
// be canceled, which the client's own transport round-trips: the connection is closed, never pooled,
// when a deadline cannot be set or the write fails, a write that times out reports fasthttp's timeout,
// the host client's read and write timeouts bound the exchange as under fasthttp's transport, and
// unnormalized header names and a streamed response go through as usual.
func Test_RoundTripCancelable_Faults(t *testing.T) {
	t.Parallel()
	errDeadline := errors.New("deadline refused")
	errWrite := errors.New("write refused")
	for _, tc := range []struct {
		faults   connFaults
		err      error
		setup    func(c *fasthttp.Client)
		name     string
		timeouts bool // the host client's read and write timeouts are set
	}{
		{name: "a failing deadline ends the attempt", faults: connFaults{deadline: errDeadline}, err: errDeadline},
		{name: "a failing write deadline ends the attempt", faults: connFaults{writeDeadline: errDeadline}, timeouts: true, err: errDeadline},
		{name: "a failing read deadline ends the attempt", faults: connFaults{readDeadline: errDeadline}, timeouts: true, err: errDeadline},
		{name: "a failing write ends the attempt", faults: connFaults{write: errWrite}, err: errWrite},
		{name: "a write that times out reports the timeout", faults: connFaults{write: timeoutError{}}, err: fasthttp.ErrTimeout},
		{name: "the host client's timeouts bound the exchange", timeouts: true},
		{name: "unnormalized header names go through", setup: func(c *fasthttp.Client) { c.DisableHeaderNamesNormalizing = true }},
		{name: "a streamed response keeps fasthttp's transport", setup: func(c *fasthttp.Client) { c.StreamResponseBody = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			closed := make(chan struct{}, 16)
			client := New().SetDial(faultDial(okServer(t), tc.faults, closed))
			hc := client.FasthttpClient()
			hc.MaxIdemponentCallAttempts = 1 // the error reported is the attempt's own
			if tc.timeouts {
				hc.ReadTimeout, hc.WriteTimeout = time.Second, time.Second
			}
			if tc.setup != nil {
				tc.setup(hc)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			resp, err := client.R().SetContext(ctx).Get("http://example.com/")
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				apptest.Recv(t, closed, 2*time.Second, "the connection of the failed attempt was not closed")
				return
			}
			require.NoError(t, err)
			require.Equal(t, "ok", resp.String())
			resp.Close()
		})
	}
}

// Test_RoundTripCancelable_CanceledBeforeAttach checks that a connection dialed for a call whose context
// was canceled during the dial is closed rather than used or pooled.
func Test_RoundTripCancelable_CanceledBeforeAttach(t *testing.T) {
	t.Parallel()
	ts := okServer(t)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	closed := make(chan struct{}, 1)
	proceed := make(chan struct{})
	client := New().SetDial(func(addr string) (net.Conn, error) {
		conn, err := ts.dial()(addr)
		if err != nil {
			return nil, err
		}
		// The call ends while the dial is in progress; the dial returns once it has.
		cancel()
		<-proceed
		return &faultConn{Conn: conn, closed: closed}, nil
	})

	_, err := client.R().SetContext(ctx).Get("http://example.com/")
	require.ErrorIs(t, err, ErrTimeoutOrCancel)
	close(proceed)
	apptest.Recv(t, closed, 2*time.Second, "the connection dialed for the canceled call was not closed")
}

// Test_RoundTripCancelable_MaxConnDuration checks that a connection older than the host client's
// MaxConnDuration is sent its last request with Connection: close and closed after the response.
func Test_RoundTripCancelable_MaxConnDuration(t *testing.T) {
	t.Parallel()
	var closeAsked atomic.Bool
	ts := startTestServer(t, func(app *fiber.App) {
		app.Get("/", func(c fiber.Ctx) error {
			closeAsked.Store(c.Request().Header.ConnectionClose())
			return c.SendString("ok")
		})
	})
	t.Cleanup(ts.stop)
	closed := make(chan struct{}, 16)
	client := New().SetDial(faultDial(ts, connFaults{}, closed))
	client.FasthttpClient().MaxConnDuration = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// The pooled connection ages past MaxConnDuration between two requests. A slow run may age the
	// first one before its own check, which starts the next request on a fresh connection.
	for range 4 {
		resp, err := client.R().SetContext(ctx).Get("http://example.com/")
		require.NoError(t, err)
		require.Equal(t, "ok", resp.String())
		resp.Close()
		if closeAsked.Load() {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	require.True(t, closeAsked.Load(), "no request asked the server to close the aged connection")
	apptest.Recv(t, closed, 2*time.Second, "the aged connection was not closed")
}

func Test_RoundTripCancelable_ClosesTunnel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, method string
		status       int
	}{
		{name: "switching protocols", method: fiber.MethodGet, status: fiber.StatusSwitchingProtocols},
		{name: "connect 2xx", method: fiber.MethodConnect, status: fiber.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := startTestServer(t, func(app *fiber.App) {
				app.Add([]string{tc.method}, "/", func(c fiber.Ctx) error { return c.SendStatus(tc.status) })
			})
			t.Cleanup(ts.stop)
			closed := make(chan struct{}, 1)
			client := New().SetDial(faultDial(ts, connFaults{}, closed))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			resp, err := client.R().SetContext(ctx).SetMethod(tc.method).SetURL("http://example.com/").Send()
			require.NoError(t, err)
			require.Equal(t, tc.status, resp.StatusCode())
			resp.Close()
			apptest.Recv(t, closed, 2*time.Second, "the tunneled connection was not closed")
		})
	}
}

// Test_RoundTripCancelable_ConnectEndsAtHeader checks that a 2xx to CONNECT is complete with its header, while the
// server keeps the tunnel open: it has no content, and a Content-Length or Transfer-Encoding in it is ignored (RFC 9110
// Section 9.3.6). The content of a refusal is read.
func Test_RoundTripCancelable_ConnectEndsAtHeader(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		reply, body string
		status      int
	}{
		"no length":         {reply: "HTTP/1.1 200 OK\r\n\r\n", status: fiber.StatusOK},
		"content length":    {reply: "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n", status: fiber.StatusOK},
		"transfer encoding": {reply: "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n", status: fiber.StatusOK},
		"refused":           {reply: "HTTP/1.1 403 Forbidden\r\nContent-Length: 2\r\n\r\nno", body: "no", status: fiber.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := New().SetDial(func(string) (net.Conn, error) {
				conn, server := net.Pipe()
				t.Cleanup(func() { require.NoError(t, server.Close()) })
				go func() {
					if _, err := http.ReadRequest(bufio.NewReader(server)); err == nil {
						_, _ = io.WriteString(server, tc.reply) //nolint:errcheck // the client reports what it does not get
					}
				}()
				return conn, nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			resp, err := client.R().SetContext(ctx).Custom("http://example.com/", fiber.MethodConnect)
			require.NoError(t, err)
			defer resp.Close()
			require.Equal(t, tc.status, resp.StatusCode())
			require.Equal(t, tc.body, resp.String())
		})
	}
}

// Test_RoundTripCancelable_ClosesOnSurplus checks that a connection the server sent more than the response on is not
// used again, as under fasthttp's transport: what is left would be read as the answer to the next request.
func Test_RoundTripCancelable_ClosesOnSurplus(t *testing.T) {
	t.Parallel()
	const reply = "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"
	for name, tc := range map[string]struct {
		surplus string
		dials   int32
	}{
		"nothing":          {dials: 1},
		"empty lines":      {surplus: "\r\n\r\n", dials: 1},
		"another response": {surplus: reply, dials: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var dials atomic.Int32
			client := New().SetDial(func(string) (net.Conn, error) {
				dials.Add(1)
				conn, server := net.Pipe()
				t.Cleanup(func() { require.NoError(t, server.Close()) })
				go func() {
					requests := bufio.NewReader(server)
					for {
						if _, err := http.ReadRequest(requests); err != nil {
							return
						}
						if _, err := io.WriteString(server, reply+tc.surplus); err != nil {
							return
						}
					}
				}()
				return conn, nil
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			for range 2 {
				resp, err := client.R().SetContext(ctx).Get("http://example.com/")
				require.NoError(t, err)
				require.Equal(t, "ok", resp.String())
				resp.Close()
			}
			require.Equal(t, tc.dials, dials.Load())
		})
	}
}

func Test_CancelContext_EndSkipsTLSCloseNotify(t *testing.T) {
	t.Parallel()
	serverTLS, clientTLS, err := tlstest.GetTLSConfigs()
	require.NoError(t, err)
	clientTLS.ServerName = "127.0.0.1"
	// net.Pipe has no buffer: a close_notify blocks until the server reads, which it never does again.
	clientSide, serverSide := net.Pipe()
	t.Cleanup(func() { require.NoError(t, serverSide.Close()) })
	handshake := make(chan error, 1)
	go func() { handshake <- tls.Server(serverSide, serverTLS).Handshake() }()
	conn := tls.Client(clientSide, clientTLS)
	require.NoError(t, conn.Handshake())
	require.NoError(t, apptest.Recv(t, handshake, time.Second, "the server handshake did not finish"))

	var watch cancelContext
	require.True(t, watch.attach(conn))
	ended := make(chan struct{})
	go func() { watch.end(); close(ended) }()
	apptest.Recv(t, ended, time.Second, "end waited for the server to read close_notify")
}

// Test_RoundTripCancelable_TLSHandshakeReadTimeout checks that a deferred TLS handshake under a
// cancelable context is bounded by HostClient.ReadTimeout when WriteTimeout is zero (matching
// fasthttp's transport), still honors context cancellation, and does not interfere with pooled
// TLS connections whose handshake is already complete.
func Test_RoundTripCancelable_TLSHandshakeReadTimeout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		requestTimeout time.Duration
	}{
		{name: "without request deadline"},
		{name: "request deadline longer than ReadTimeout", requestTimeout: 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			closed := make(chan struct{}, 1)
			client := New().SetDial(func(string) (net.Conn, error) {
				conn, server := net.Pipe()
				t.Cleanup(func() { _ = server.Close() }) //nolint:errcheck // best-effort cleanup after test
				// Drain ClientHello so tls.Conn.Handshake blocks reading ServerHello.
				go func() { _, _ = io.Copy(io.Discard, server) }() //nolint:errcheck // server never replies
				return &faultConn{Conn: conn, closed: closed}, nil
			})
			hc := client.FasthttpClient()
			hc.ReadTimeout = 50 * time.Millisecond
			hc.MaxIdemponentCallAttempts = 1

			var (
				ctx    context.Context
				cancel context.CancelFunc
			)
			if tc.requestTimeout > 0 {
				ctx, cancel = context.WithTimeout(t.Context(), tc.requestTimeout)
			} else {
				ctx, cancel = context.WithCancel(t.Context())
			}
			defer cancel()

			req := client.R().SetContext(ctx)
			done := make(chan error, 1)
			go func() {
				resp, err := req.Get("https://127.0.0.1/")
				if resp != nil {
					resp.Close()
				}
				done <- err
			}()

			err := apptest.Recv(t, done, time.Second, "TLS handshake did not time out under ReadTimeout")
			require.ErrorIs(t, err, fasthttp.ErrTimeout)
			apptest.Recv(t, closed, 2*time.Second, "the connection of the timed-out TLS handshake was not closed")
		})
	}

	t.Run("canceled context interrupts stalled handshake", func(t *testing.T) {
		t.Parallel()
		closed := make(chan struct{}, 1)
		helloSeen := make(chan struct{}, 1)
		client := New().SetDial(func(string) (net.Conn, error) {
			conn, server := net.Pipe()
			t.Cleanup(func() { _ = server.Close() }) //nolint:errcheck // best-effort cleanup after test
			go func() {
				var buf [1]byte
				if _, err := server.Read(buf[:]); err == nil {
					helloSeen <- struct{}{}
					_, _ = io.Copy(io.Discard, server) //nolint:errcheck // server never replies
				}
			}()
			return &faultConn{Conn: conn, closed: closed}, nil
		})
		hc := client.FasthttpClient()
		hc.ReadTimeout = 5 * time.Second
		hc.MaxIdemponentCallAttempts = 1

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		go func() {
			<-helloSeen
			cancel()
		}()

		resp, err := client.R().SetContext(ctx).Get("https://127.0.0.1/")
		if resp != nil {
			resp.Close()
		}
		require.ErrorIs(t, err, ErrTimeoutOrCancel)
		apptest.Recv(t, closed, 2*time.Second, "the connection of the canceled TLS handshake was not closed")
	})

	t.Run("pooled TLS connection is reused with ReadTimeout", func(t *testing.T) {
		t.Parallel()
		serverTLS, clientTLS, err := tlstest.GetTLSConfigs()
		require.NoError(t, err)
		clientTLS.ServerName = "127.0.0.1"

		var dials atomic.Int32
		client := New().SetTLSConfig(clientTLS).SetDial(func(string) (net.Conn, error) {
			dials.Add(1)
			conn, server := net.Pipe()
			t.Cleanup(func() { _ = server.Close() }) //nolint:errcheck // best-effort cleanup after test
			go func() {
				tlsServer := tls.Server(server, serverTLS)
				defer func() { _ = tlsServer.Close() }() //nolint:errcheck // best-effort cleanup
				requests := bufio.NewReader(tlsServer)
				for {
					if _, rErr := http.ReadRequest(requests); rErr != nil {
						return
					}
					if _, wErr := io.WriteString(tlsServer, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"); wErr != nil {
						return
					}
				}
			}()
			return conn, nil
		})
		client.FasthttpClient().ReadTimeout = time.Second

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		for range 2 {
			resp, rErr := client.R().SetContext(ctx).Get("https://127.0.0.1/")
			require.NoError(t, rErr)
			require.Equal(t, "ok", resp.String())
			resp.Close()
		}
		require.Equal(t, int32(1), dials.Load())
	})
}
