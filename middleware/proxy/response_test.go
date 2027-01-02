package proxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/fiber/v3/middleware/idempotency"
)

// Test_Proxy_UpstreamBodyLimit checks that a streamed body delivers what its limit allows and fails with
// fasthttp.ErrBodyTooLarge in place of the byte past it, however the reads cut the body up, and keeps failing.
func Test_Proxy_UpstreamBodyLimit(t *testing.T) {
	t.Parallel()
	const limit = 10
	for _, tc := range []struct {
		name  string
		limit int64
		size  int
		over  bool
	}{
		{name: "under the limit", limit: limit, size: limit - 1},
		{name: "at the limit", limit: limit, size: limit},
		{name: "one past the limit", limit: limit, size: limit + 1, over: true},
		{name: "far past the limit", limit: limit, size: 10 * limit, over: true},
		{name: "empty", limit: limit},
		{name: "no limit", size: 10 * limit},
		{name: "negative limit", limit: -1, size: 10 * limit},
		{name: "the largest limit", limit: math.MaxInt64, size: 10 * limit},
	} {
		for reads, wrap := range map[string]func(io.Reader) io.Reader{
			"whole":         func(r io.Reader) io.Reader { return r },
			"byte by byte":  iotest.OneByteReader,
			"data with EOF": iotest.DataErrReader,
		} {
			t.Run(tc.name+", "+reads, func(t *testing.T) {
				t.Parallel()
				body := &upstreamBody{Reader: wrap(strings.NewReader(strings.Repeat("x", tc.size))), limit: tc.limit}

				got, err := io.ReadAll(body)
				if !tc.over {
					require.NoError(t, err)
					require.Len(t, got, tc.size)
					return
				}
				require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge)
				require.Len(t, got, int(tc.limit), "what the limit allows, and no byte more")
				n, again := body.Read(make([]byte, 8))
				require.Zero(t, n)
				require.ErrorIs(t, again, fasthttp.ErrBodyTooLarge, "the failure is kept")
			})
		}
	}
}

// Test_Proxy_UpstreamBodyReadFailure checks that a streamed body keeps the failure of a read of the upstream,
// with a limit and without one, and that the end of a body is none.
func Test_Proxy_UpstreamBodyReadFailure(t *testing.T) {
	t.Parallel()
	for name, limit := range map[string]int64{"limit": 64, "no limit": 0} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Fails on the second read only, as a read that ran into its deadline does.
			body := &upstreamBody{Reader: iotest.TimeoutReader(iotest.OneByteReader(strings.NewReader("hello"))), limit: limit}
			got, err := io.ReadAll(body)
			require.ErrorIs(t, err, iotest.ErrTimeout)
			require.Equal(t, "h", string(got))
			n, again := body.Read(make([]byte, 8))
			require.Zero(t, n)
			require.ErrorIs(t, again, iotest.ErrTimeout, "the failure is kept")

			var res fasthttp.Response
			res.SetBodyString(iotest.ErrTimeout.Error())
			require.True(t, body.failureStands(&res), "what fasthttp's Body leaves of a read that failed")

			whole := &upstreamBody{Reader: strings.NewReader("hello"), limit: limit}
			got, err = io.ReadAll(whole)
			require.NoError(t, err)
			require.Equal(t, "hello", string(got))
			res.SetBodyString(io.EOF.Error())
			require.False(t, whole.failureStands(&res), "the end of a body is no failure")

			// As a client of the caller's own can stream it.
			_, err = (&upstreamBody{Reader: iotest.ErrReader(io.ErrClosedPipe), limit: limit}).Read(make([]byte, 8))
			require.ErrorIs(t, err, io.ErrClosedPipe, "the time of the exchange did not close it")
		})
	}
}

// Test_Proxy_UpstreamBody_ReleasedOnce checks that a streamed body gives the upstream's response back to the pool on the
// first Close only, and is not read after it: an HTTP client that is handed the body closes it, and so does fasthttp.
func Test_Proxy_UpstreamBody_ReleasedOnce(t *testing.T) {
	t.Parallel()
	upstream := fasthttp.AcquireResponse()
	upstream.SetBodyString("pooled")
	body := &upstreamBody{Reader: bytes.NewReader(upstream.Body()), upstream: upstream, closed: make(chan struct{})}
	require.NoError(t, body.Close())

	again := false
	body.upstream = new(fasthttp.Response) // another test may hold the pooled one by now
	body.upstream.SetCompletionCallback(func() { again = true })
	require.NoError(t, body.Close())
	require.False(t, again)

	_, err := body.Read(make([]byte, 8))
	require.ErrorIs(t, err, io.ErrClosedPipe)
}

// busyStream is read once, by a Read that lingers for a moment after end was closed.
type busyStream struct {
	started, end chan struct{}
	reading      atomic.Bool
}

func (s *busyStream) Read([]byte) (int, error) {
	s.reading.Store(true)
	defer s.reading.Store(false)
	close(s.started)
	<-s.end
	time.Sleep(20 * time.Millisecond)
	return 0, io.EOF
}

// closableStream is a busyStream that Close ends.
type closableStream struct{ *busyStream }

func (s closableStream) Close() error { close(s.end); return nil }

// Test_Proxy_UpstreamBody_CloseDuringRead checks that the response is released only once a running Read has returned, which
// Close cuts short for a stream that can be closed.
func Test_Proxy_UpstreamBody_CloseDuringRead(t *testing.T) {
	t.Parallel()
	for name, closable := range map[string]bool{"closable stream": true, "stream without a Close": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			busy := &busyStream{started: make(chan struct{}), end: make(chan struct{})}
			var stream io.Reader = busy
			if closable {
				stream = closableStream{busy}
			}
			released := make(chan bool, 1)
			upstream := new(fasthttp.Response)
			upstream.SetBodyStream(stream, -1)
			upstream.SetCompletionCallback(func() { released <- busy.reading.Load() })
			body := &upstreamBody{Reader: stream, upstream: upstream}

			go func() { _, err := body.Read(nil); assert.ErrorIs(t, err, io.EOF) }()
			apptest.Recv(t, busy.started, 5*time.Second)
			if !closable {
				time.AfterFunc(20*time.Millisecond, func() { close(busy.end) })
			}
			require.NoError(t, body.Close())
			require.False(t, apptest.Recv(t, released, 5*time.Second), "released during the read")
		})
	}
}

// Test_Proxy_StreamedBodyLimit pins the size a body that Balancer streams is held to.
func Test_Proxy_StreamedBodyLimit(t *testing.T) {
	t.Parallel()
	custom := &fasthttp.LBClient{}
	for name, tc := range map[string]struct {
		config Config
		want   int
	}{
		"servers, size left out":           {config: Config{Servers: []string{"http://upstream.example"}}, want: defaultMaxResponseBodySize},
		"servers, size set":                {config: Config{Servers: []string{"http://upstream.example"}, MaxResponseBodySize: 4096}, want: 4096},
		"servers, no bound":                {config: Config{Servers: []string{"http://upstream.example"}, MaxResponseBodySize: -1}},
		"client of the caller's, left out": {config: Config{Client: custom}},
		"client of the caller's, set":      {config: Config{Client: custom, MaxResponseBodySize: 4096}, want: 4096},
		"client of the caller's, no bound": {config: Config{Client: custom, MaxResponseBodySize: -1}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := configDefault(tc.config)
			require.Equal(t, tc.want, streamedBodyLimit(&cfg, tc.config.MaxResponseBodySize))
		})
	}
}

// proxyTestSizedUpstream serves a body of the size the request names in X-Size, declaring its length unless it
// sends X-Chunked, and returns its address.
func proxyTestSizedUpstream(t *testing.T) string {
	t.Helper()

	upstream := fiber.New()
	upstream.Get("/", func(c fiber.Ctx) error {
		size, err := strconv.Atoi(c.Get("X-Size"))
		if err != nil {
			return fiber.NewError(fiber.StatusBadRequest, "X-Size: "+err.Error())
		}
		if c.Get("X-Chunked") == "" {
			return c.SendStream(strings.NewReader(strings.Repeat("x", size)), size)
		}
		return c.SendStreamWriter(func(w *bufio.Writer) {
			for left := size; left > 0; {
				n := min(left, 1024)
				if _, err := w.WriteString(strings.Repeat("x", n)); err != nil || w.Flush() != nil {
					return
				}
				left -= n
			}
		})
	})
	return listenUpstream(t, upstream)
}

// proxyTestStreamedHandlers returns every way a response reaches the proxy as a stream, each holding it to bound
// bytes, none when that is zero: Balancer with a response set to stream, Balancer with a client of the caller's
// that streams, Do with a client that streams, by its own setting or without saying so
// (proxyTestUnsaidStreamingClients), or a response set to stream, and Forward with a client that streams.
func proxyTestStreamedHandlers(addr string, bound int) map[string]fiber.Handler {
	policy := proxyTestAllowPrivatePolicy()
	configured := bound // Config's way to say none
	if bound == 0 {
		configured = -1
	}
	send := func(cli *fasthttp.Client, req *fasthttp.Request, res *fasthttp.Response, _ *url.URL) error {
		return cli.Do(req, res)
	}
	do := func(streamed bool, cli *fasthttp.Client) fiber.Handler {
		return func(c fiber.Ctx) error {
			c.Response().StreamBody = streamed
			return doActionWithPolicy(c, "http://"+addr, normalizePolicy(policy), nil, send, cli)
		}
	}
	handlers := map[string]fiber.Handler{
		"Balancer, response streamed": Balancer(Config{
			Servers: []string{addr}, SecurityPolicy: &policy, MaxResponseBodySize: configured,
			ModifyRequest: func(c fiber.Ctx) error { c.Response().StreamBody = true; return nil },
		}),
		"Balancer, streaming client": Balancer(Config{
			Client:         &fasthttp.LBClient{Clients: []fasthttp.BalancingClient{&fasthttp.HostClient{Addr: addr, StreamResponseBody: true}}},
			SecurityPolicy: &policy, MaxResponseBodySize: configured,
		}),
		"Do, streaming client":  do(false, &fasthttp.Client{StreamResponseBody: true, MaxResponseBodySize: bound}),
		"Do, response streamed": do(true, &fasthttp.Client{MaxResponseBodySize: bound}),
		"Forward, streaming client": func(c fiber.Ctx) error {
			return forwardWithRealIP(c, "http://"+addr, normalizePolicy(policy), &fasthttp.Client{StreamResponseBody: true, MaxResponseBodySize: bound})
		},
	}
	for by, cli := range proxyTestUnsaidStreamingClients(bound) {
		handlers["Do, client streaming by "+by] = do(false, cli)
	}
	return handlers
}

// Test_Proxy_StreamedBodyBound checks that a body the proxy streams is held to the bound its client was given,
// which fasthttp ignores for a body it hands over as a stream: one whose declared length is past it is refused
// before any of it is sent, as a body read into memory would be, one that goes past it without declaring its
// length is aborted, and a body within the bound, or any body when there is none, arrives whole.
func Test_Proxy_StreamedBodyBound(t *testing.T) {
	t.Parallel()
	const bound = 4096
	addr := proxyTestSizedUpstream(t)

	const (
		delivered = iota
		refused
		aborted
	)
	for _, tc := range []struct {
		name    string
		bound   int
		size    int
		want    int
		chunked bool
	}{
		{name: "declared, at the bound", bound: bound, size: bound, want: delivered},
		{name: "declared, past the bound", bound: bound, size: bound + 1, want: refused},
		{name: "chunked, at the bound", bound: bound, size: bound, chunked: true, want: delivered},
		{name: "chunked, past the bound", bound: bound, size: bound + 1, chunked: true, want: aborted},
		{name: "declared, no bound", size: 4 * bound, want: delivered},
		{name: "chunked, no bound", size: 4 * bound, chunked: true, want: delivered},
	} {
		for name, handler := range proxyTestStreamedHandlers(addr, tc.bound) {
			t.Run(tc.name+", "+name, func(t *testing.T) {
				t.Parallel()
				var handled error
				app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
					handled = err
					return c.SendStatus(fiber.StatusBadGateway)
				}})
				app.Get("/", handler)
				chunked := ""
				if tc.chunked {
					chunked = "1"
				}
				req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Size", strconv.Itoa(tc.size)), apptest.WithHeaderIf("X-Chunked", chunked))

				switch tc.want {
				case delivered:
					apptest.ExpectBody(t, app, req, fiber.StatusOK, strings.Repeat("x", tc.size))
					require.NoError(t, handled)
				case refused:
					require.NotContains(t, apptest.Body(t, apptest.Expect(t, app, req, fiber.StatusBadGateway)), "x", "none of the body was sent")
					require.ErrorIs(t, handled, fasthttp.ErrBodyTooLarge)
				case aborted:
					_, err := app.Test(req)
					require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge)
					require.NoError(t, handled, "the response had started")
				}
			})
		}
	}
}

// The buffer of an upstream's body grows with what has arrived, so a length it only announces takes no memory.
func Test_Proxy_ResponseBuffer_GrowsWithData(t *testing.T) {
	t.Parallel()
	const target = "http://203.0.113.5/"
	policy := normalizePolicy(proxyTestAllowPrivatePolicy())
	for name, send := range map[string]func(fctx *fasthttp.RequestCtx, dial fasthttp.DialFunc) error{
		"Do": func(fctx *fasthttp.RequestCtx, dial fasthttp.DialFunc) error {
			action := func(cli *fasthttp.Client, req *fasthttp.Request, resp *fasthttp.Response, _ *url.URL) error {
				return cli.Do(req, resp)
			}
			return doActionWithPolicy(apptest.CtxFor(t, fiber.New(), fctx), target, policy, nil, action, &fasthttp.Client{Dial: dial})
		},
		"Balancer": func(fctx *fasthttp.RequestCtx, dial fasthttp.DialFunc) error {
			cfg := configDefault(Config{Servers: []string{target}})
			hc := newHostClient(&url.URL{Scheme: "http", Host: "203.0.113.5"}, &cfg, policy)
			hc.Dial = dial
			return hc.Do(&fctx.Request, &fctx.Response)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fctx := &fasthttp.RequestCtx{}
			fctx.Request.Header.SetMethod(fiber.MethodPost)
			fctx.Request.SetRequestURI(target)
			conn := apptest.NewSlowConn("HTTP/1.1 200 OK\r\nContent-Length: 4194304\r\n\r\n" + strings.Repeat("a", 20<<10))
			require.ErrorIs(t, send(fctx, func(string) (net.Conn, error) { return conn, nil }), io.ErrUnexpectedEOF)
			require.LessOrEqual(t, conn.MaxRead(), 64<<10)
		})
	}
}

// Test_Proxy_StreamedBodyBound_ModifyResponse checks that a hook that reads the body of a streamed response,
// as ModifyResponse may, never takes in more than the bound, and that a read that goes past it fails the request
// unless the hook sets a response of its own after it: the stream left as it is would end the response early,
// and fasthttp's Body puts the error's text in the body in place of one it could not read, which would go out as
// the upstream's response.
func Test_Proxy_StreamedBodyBound_ModifyResponse(t *testing.T) {
	t.Parallel()
	const bound = 4096
	addr := proxyTestSizedUpstream(t)
	policy := proxyTestAllowPrivatePolicy()
	failure := fasthttp.ErrBodyTooLarge.Error()

	// read takes the body in through Body, which leaves the error's text in its place when the read fails.
	read := func(c fiber.Ctx) (int, error) { return len(c.Response().Body()), nil }
	// answering reads the stream itself, as a hook does that tells the failure from a body, and ends the hook
	// with answer when the read went past the bound.
	answering := func(answer func(c fiber.Ctx) error) func(c fiber.Ctx) (int, error) {
		return func(c fiber.Ctx) (int, error) {
			got, err := io.ReadAll(c.Response().BodyStream())
			if !errors.Is(err, fasthttp.ErrBodyTooLarge) {
				return len(got), err
			}
			return len(got), answer(c)
		}
	}
	for _, tc := range []struct {
		hook   func(c fiber.Ctx) (int, error) // how much of the body it took in, and what it returns
		name   string
		body   string
		size   int
		status int
	}{
		{name: "within the bound", size: bound, hook: read, status: fiber.StatusOK, body: strings.Repeat("x", bound)},
		{name: "Body read", size: 8 * bound, hook: read, status: fiber.StatusInternalServerError, body: failure},
		{
			name: "stream read, failure not answered", size: 8 * bound, status: fiber.StatusInternalServerError, body: failure,
			hook: answering(func(fiber.Ctx) error { return nil }),
		},
		{
			name: "stream read, error returned", size: 8 * bound, status: fiber.StatusRequestEntityTooLarge, body: "Request Entity Too Large",
			hook: answering(func(fiber.Ctx) error { return fiber.ErrRequestEntityTooLarge }),
		},
		{
			// Not told from the failure Body leaves, so the request fails; a status of the hook's own takes an error.
			name: "stream read, the error's text set", size: 8 * bound, status: fiber.StatusInternalServerError, body: failure,
			hook: answering(func(c fiber.Ctx) error { return c.Status(fiber.StatusRequestEntityTooLarge).SendString(failure) }),
		},
		{
			name: "stream read, status and body set", size: 8 * bound, status: fiber.StatusRequestEntityTooLarge, body: "too large",
			hook: answering(func(c fiber.Ctx) error { return c.Status(fiber.StatusRequestEntityTooLarge).SendString("too large") }),
		},
		{
			name: "stream read, stream set", size: 8 * bound, status: fiber.StatusOK, body: "replaced",
			hook: answering(func(c fiber.Ctx) error { c.Response().SetBodyStream(strings.NewReader("replaced"), -1); return nil }),
		},
		{
			name: "Body read, body set", size: 8 * bound, status: fiber.StatusOK, body: "replaced",
			hook: func(c fiber.Ctx) (int, error) {
				n := len(c.Response().Body())
				c.Response().SetBodyString("replaced")
				return n, nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			taken := make(chan int, 1)
			app := fiber.New()
			app.Get("/", Balancer(Config{
				Servers: []string{addr}, SecurityPolicy: &policy, MaxResponseBodySize: bound,
				ModifyRequest: func(c fiber.Ctx) error { c.Response().StreamBody = true; return nil },
				ModifyResponse: func(c fiber.Ctx) error {
					n, err := tc.hook(c)
					taken <- n
					return err
				},
			}))

			req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Size", strconv.Itoa(tc.size)), apptest.WithHeader("X-Chunked", "1"))
			apptest.ExpectBody(t, app, req, tc.status, tc.body)
			require.LessOrEqual(t, apptest.Recv(t, taken, time.Second), bound)
		})
	}
}

// Test_Proxy_Do_StreamedResponseDefaultBound checks that the default client holds a response set to stream to its
// 100 MiB bound as well: one that declares more is refused as soon as its header is read, without waiting for a
// body that never comes.
func Test_Proxy_Do_StreamedResponseDefaultBound(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(fiber.HeaderContentLength, strconv.Itoa(2*defaultMaxResponseBodySize))
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "start")
		if http.NewResponseController(w).Flush() == nil {
			<-release
		}
	}))
	t.Cleanup(upstream.Close)
	t.Cleanup(func() { close(release) })

	var handled error
	app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
		handled = err
		return c.SendStatus(fiber.StatusBadGateway)
	}})
	app.Get("/", func(c fiber.Ctx) error {
		c.Response().StreamBody = true
		return Do(c, upstream.URL)
	})

	apptest.Expect(t, app, "/", fiber.StatusBadGateway)
	require.ErrorIs(t, handled, fasthttp.ErrBodyTooLarge)
}

// Test_Proxy_StreamEndsWithClient pins that the proxy lets go of a streamed response once its client has left over HTTP/2: until
// then the request counts for those that the client, or a front proxy with many of them, can run at once.
func Test_Proxy_StreamEndsWithClient(t *testing.T) {
	t.Parallel()
	ended := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.WriteString(w, "event")
		assert.NoError(t, errors.Join(err, http.NewResponseController(w).Flush()))
		<-r.Context().Done()
		close(ended)
	}))
	t.Cleanup(upstream.Close)
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		c.Response().StreamBody = true
		return Do(c, upstream.URL)
	})
	target, client := apptest.ServeHTTP2(t, app, fiber.ListenConfig{HTTP2: true, DisableStartupMessage: true})
	resp, err := client.Get(target) //nolint:noctx // the client has a timeout
	require.NoError(t, err)
	_, err = io.ReadFull(resp.Body, make([]byte, len("event")))
	require.NoError(t, errors.Join(err, resp.Body.Close()))
	apptest.Recv(t, ended, 5*time.Second, "the proxy goes on for nobody")
}

// stayingConn is the connection of a request over HTTP/2 whose client has not left, and stayingStream the body of a response for it.
type (
	stayingConn   struct{ net.Conn }
	stayingStream struct{ io.Reader }
)

func (stayingConn) ClientLeft() <-chan struct{} { return nil }
func (stayingConn) IsShared() bool              { return true }

func (stayingStream) CloseWithError(error) error { return nil }

// Test_Proxy_StreamEndsWithItsBody pins that nothing waits for the client once a streamed response was sent.
func Test_Proxy_StreamEndsWithItsBody(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) { // fails if a goroutine goes on
		ctx := new(fasthttp.RequestCtx)
		ctx.Init2(stayingConn{}, nil, true)
		body := &upstreamBody{Reader: stayingStream{}, upstream: fasthttp.AcquireResponse()}
		body.endWithClient(ctx)
		require.NoError(t, body.Close())
	})
}

// Test_Proxy_StreamOutlivesClient pins that the proxy reads a streamed response to its end, though net/http's server tells that
// the client has left, if a middleware in front stores it, so that a retry does not reach the upstream, and over HTTP/1.1, where
// the client may only have closed its own side of the connection.
func Test_Proxy_StreamOutlivesClient(t *testing.T) {
	t.Parallel()
	var runs atomic.Int32
	begun, left, ended := make(chan struct{}, 2), make(chan (<-chan struct{}), 2), make(chan error, 3)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		runs.Add(1)
		w.Header().Set(fiber.HeaderContentLength, "10")
		_, err := io.WriteString(w, "first")
		assert.NoError(t, errors.Join(err, http.NewResponseController(w).Flush()))
		begun <- struct{}{}
		<-<-left                          // the server has noticed that the client is gone
		time.Sleep(50 * time.Millisecond) // in which the proxy would break off
		_, err = io.WriteString(w, " last")
		assert.NoError(t, err)
	}))
	t.Cleanup(upstream.Close)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		ended <- err
		return err
	}, idempotency.New())
	app.All("/", func(c fiber.Ctx) error {
		c.Response().StreamBody = true
		left <- requesthold.ClientLeft(c.RequestCtx())
		return Do(c, upstream.URL)
	})

	target, client := apptest.ServeHTTP2(t, app, fiber.ListenConfig{HTTP2: true, DisableStartupMessage: true})
	post := func(ctx context.Context) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, http.NoBody)
		if err != nil {
			return nil, err //nolint:wrapcheck // the test compares it
		}
		req.Header.Set("X-Idempotency-Key", "00000000-0000-0000-0000-000000000000")
		return client.Do(req)
	}
	ctx, leave := context.WithCancel(t.Context())
	gone := make(chan error, 1)
	go func() {
		_, err := post(ctx)
		gone <- err
	}()
	apptest.Recv(t, begun, 5*time.Second, "the request did not reach the upstream")
	leave()
	require.ErrorIs(t, apptest.Recv(t, gone, 5*time.Second), context.Canceled)
	require.NoError(t, apptest.Recv(t, ended, 5*time.Second, "the request goes on"))
	resp, err := post(t.Context())
	require.NoError(t, err)
	require.Equal(t, "first last", apptest.Body(t, resp))
	require.EqualValues(t, 1, runs.Load())

	server := httptest.NewServer(adaptor.FiberApp(app))
	t.Cleanup(server.Close)
	conn := apptest.Dial(t, server.Listener)
	_, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: a\r\nConnection: close\r\n\r\n")
	require.NoError(t, err)
	halfCloser, ok := conn.(interface{ CloseWrite() error })
	require.True(t, ok)
	require.NoError(t, halfCloser.CloseWrite())
	all, err := io.ReadAll(conn)
	require.NoError(t, err)
	require.Contains(t, string(all), "first last")
}

// Test_Proxy_StreamBodyIf checks that the choice a response makes of the bodies to stream reaches the upstream's,
// which the proxy reads into a response of its own: the client's StreamBody alone would stream every one of them.
func Test_Proxy_StreamBodyIf(t *testing.T) {
	t.Parallel()
	addr := proxyTestSizedUpstream(t)
	policy := proxyTestAllowPrivatePolicy()

	choose := func(c fiber.Ctx) error {
		c.Response().StreamBody = true
		c.Response().StreamBodyIf = func(header *fasthttp.ResponseHeader) bool { return header.ContentLength() < 0 }
		return nil
	}
	report := func(c fiber.Ctx) error {
		c.Set("X-Streamed", strconv.FormatBool(c.Response().IsBodyStream()))
		return nil
	}
	for name, handler := range map[string]fiber.Handler{
		"Balancer": Balancer(Config{Servers: []string{addr}, SecurityPolicy: &policy, ModifyRequest: choose, ModifyResponse: report}),
		"Do": func(c fiber.Ctx) error {
			if err := choose(c); err != nil {
				return err
			}
			send := func(cli *fasthttp.Client, req *fasthttp.Request, res *fasthttp.Response, _ *url.URL) error {
				return cli.Do(req, res)
			}
			if err := doActionWithPolicy(c, "http://"+addr, normalizePolicy(policy), nil, send, &fasthttp.Client{}); err != nil {
				return err
			}
			return report(c)
		},
	} {
		for _, chunked := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, chunked=%t", name, chunked), func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				app.Get("/", handler)

				req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Size", "4096"))
				if chunked {
					req.Header.Set("X-Chunked", "1")
				}
				resp := apptest.Expect(t, app, req, fiber.StatusOK)
				require.Equal(t, strconv.FormatBool(chunked), resp.Header.Get("X-Streamed"))
				require.Len(t, apptest.BodyBytes(t, resp), 4096)
			})
		}
	}
}

// Test_Proxy_StreamBodyIf_KeepsBound checks that a response which refuses to stream does not take a body past
// Config.MaxResponseBodySize: a client of the caller's buffers within its own bound only, and has none here.
func Test_Proxy_StreamBodyIf_KeepsBound(t *testing.T) {
	t.Parallel()
	const bound = 4096
	addr := proxyTestSizedUpstream(t)
	policy := proxyTestAllowPrivatePolicy()

	for name, tc := range map[string]struct {
		size     int
		chunked  bool
		streamed bool
		refused  bool
	}{
		"declared, within the bound": {size: bound},
		"declared, past the bound":   {size: bound + 1, refused: true},
		"length not declared":        {size: bound, chunked: true, streamed: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var handled error
			app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
				handled = err
				return c.SendStatus(fiber.StatusBadGateway)
			}})
			app.Get("/", Balancer(Config{
				Client:         &fasthttp.LBClient{Clients: []fasthttp.BalancingClient{&fasthttp.HostClient{Addr: addr}}},
				SecurityPolicy: &policy, MaxResponseBodySize: bound,
				ModifyRequest: func(c fiber.Ctx) error {
					c.Response().StreamBody = true
					c.Response().StreamBodyIf = func(*fasthttp.ResponseHeader) bool { return false }
					return nil
				},
				ModifyResponse: func(c fiber.Ctx) error {
					c.Set("X-Streamed", strconv.FormatBool(c.Response().IsBodyStream()))
					return nil
				},
			}))

			req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Size", strconv.Itoa(tc.size)))
			if tc.chunked {
				req.Header.Set("X-Chunked", "1")
			}
			if tc.refused {
				apptest.Expect(t, app, req, fiber.StatusBadGateway)
				require.ErrorIs(t, handled, fasthttp.ErrBodyTooLarge)
				return
			}
			resp := apptest.Expect(t, app, req, fiber.StatusOK)
			require.Equal(t, strconv.FormatBool(tc.streamed), resp.Header.Get("X-Streamed"))
			require.Len(t, apptest.BodyBytes(t, resp), tc.size)
		})
	}
}

func Test_Proxy_FailedResponseLeavesNothing(t *testing.T) {
	t.Parallel()
	const bound = 8
	policy := proxyTestAllowPrivatePolicy()
	cli := &fasthttp.Client{MaxResponseBodySize: bound}
	dropNode := func(c fiber.Ctx) error {
		c.Response().Header.Del("X-Node")
		return nil
	}

	for failure, respond := range map[string]func(w http.ResponseWriter){
		"past the bound": func(w http.ResponseWriter) {
			w.Header().Set(fiber.HeaderContentLength, strconv.Itoa(bound+1))
			fmt.Fprint(w, strings.Repeat("x", bound+1))
		},
		"cut short": func(w http.ResponseWriter) {
			// A declared length the body does not reach has net/http close the connection.
			w.Header().Set(fiber.HeaderContentLength, strconv.Itoa(bound))
			fmt.Fprint(w, "x")
		},
		"refused by the strip": func(w http.ResponseWriter) {
			w.Header().Set(fiber.HeaderConnection, "X-Hop"+strings.Repeat(", X-Hop", maxConnectionOptions))
			fmt.Fprint(w, "x")
		},
	} {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(fiber.HeaderConnection, "X-Hop")
			w.Header().Set("X-Hop", "1")
			w.Header().Set("X-Node", "n1")
			w.Header().Set(fiber.HeaderSetCookie, "a=b")
			w.Header().Set(fiber.HeaderCacheControl, "public, max-age=60")
			w.Header().Set(fiber.HeaderContentType, fiber.MIMEOctetStream)
			respond(w)
		}))
		t.Cleanup(upstream.Close)

		for name, handler := range map[string]fiber.Handler{
			"Balancer": Balancer(Config{
				Servers: []string{upstream.URL}, SecurityPolicy: &policy, MaxResponseBodySize: bound, ModifyResponse: dropNode,
			}),
			"Forward":         Forward(upstream.URL, cli),
			"DomainForward":   DomainForward("example.com", upstream.URL, cli),
			"BalancerForward": BalancerForward([]string{upstream.URL}, cli),
			"Do":              func(c fiber.Ctx) error { return Do(c, upstream.URL, cli) },
			"DoRedirects":     func(c fiber.Ctx) error { return DoRedirects(c, upstream.URL, 1, cli) },
			"DoTimeout":       func(c fiber.Ctx) error { return DoTimeout(c, upstream.URL, time.Minute, cli) },
			"DoDeadline":      func(c fiber.Ctx) error { return DoDeadline(c, upstream.URL, time.Now().Add(time.Minute), cli) },
		} {
			t.Run(name+", "+failure, func(t *testing.T) {
				t.Parallel()
				app := fiber.New(fiber.Config{DisableDefaultContentType: true, ErrorHandler: func(c fiber.Ctx, _ error) error {
					return c.SendStatus(fiber.StatusBadGateway) // keeps a body that is already there
				}})
				app.Get("/", handler)

				resp := apptest.ExpectBody(t, app, "/", fiber.StatusBadGateway, utils.StatusMessage(fiber.StatusBadGateway))
				for _, field := range []string{
					fiber.HeaderConnection, "X-Hop", "X-Node", fiber.HeaderSetCookie, fiber.HeaderCacheControl, fiber.HeaderContentType,
				} {
					require.Empty(t, resp.Header.Values(field), field)
				}
			})
		}
	}
}

func Test_Proxy_StreamedBody_ModifyResponse_UpstreamBreaksOff(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(fiber.HeaderContentLength, "500")
		fmt.Fprint(w, "hello") // 5 of 500 bytes: net/http closes the connection
	}))
	t.Cleanup(upstream.Close)
	policy := proxyTestAllowPrivatePolicy()
	failure := io.ErrUnexpectedEOF.Error()

	for _, tc := range []struct {
		hook   fiber.Handler
		name   string
		body   string
		status int
	}{
		{
			name: "Body read", status: fiber.StatusInternalServerError, body: failure,
			hook: func(c fiber.Ctx) error {
				c.Response().Body()
				return nil
			},
		},
		{
			name: "Body read, body rewritten", status: fiber.StatusInternalServerError, body: failure,
			hook: func(c fiber.Ctx) error {
				c.Response().SetBody([]byte(strings.ReplaceAll(string(c.Response().Body()), "hello", "bye")))
				return nil
			},
		},
		{
			name: "stream read, failure not answered", status: fiber.StatusInternalServerError, body: failure,
			hook: func(c fiber.Ctx) error {
				if _, err := io.ReadAll(c.Response().BodyStream()); err == nil {
					return errors.New("the body arrived whole")
				}
				return nil
			},
		},
		{
			name: "stream read, failure answered", status: fiber.StatusBadGateway, body: "fallback",
			hook: func(c fiber.Ctx) error {
				if _, err := io.ReadAll(c.Response().BodyStream()); err != nil {
					return c.Status(fiber.StatusBadGateway).SendString("fallback")
				}
				return nil
			},
		},
	} {
		for boundName, bound := range map[string]int{"bound": 4096, "no bound": -1} {
			t.Run(tc.name+", "+boundName, func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				app.Get("/", Balancer(Config{
					Servers: []string{upstream.URL}, SecurityPolicy: &policy, MaxResponseBodySize: bound,
					ModifyRequest:  func(c fiber.Ctx) error { c.Response().StreamBody = true; return nil },
					ModifyResponse: tc.hook,
				}))
				apptest.ExpectBody(t, app, "/", tc.status, tc.body)
			})
		}
	}
}

func Test_Proxy_Balancer_FailedStreamLeavesNoHeaders(t *testing.T) {
	t.Parallel()
	const bound = 8
	policy := proxyTestAllowPrivatePolicy()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(fiber.HeaderSetCookie, "a=b")
		w.Header().Set(fiber.HeaderCacheControl, "public, max-age=60")
		if http.NewResponseController(w).Flush() == nil { // chunked: no length is declared
			fmt.Fprint(w, strings.Repeat("x", bound+1))
		}
	}))
	t.Cleanup(upstream.Close)

	for name, tc := range map[string]struct {
		answer func(c fiber.Ctx) error
		body   string
		status int
	}{
		"no error returned": {
			answer: func(fiber.Ctx) error { return nil },
			status: fiber.StatusInternalServerError, body: fasthttp.ErrBodyTooLarge.Error(),
		},
		"error returned": {
			answer: func(c fiber.Ctx) error {
				return fiber.NewError(fiber.StatusBadGateway, c.GetRespHeader(fiber.HeaderCacheControl))
			},
			status: fiber.StatusBadGateway, body: "public, max-age=60",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
				c.Set("X-First", "the first line written")
				return fiber.DefaultErrorHandler(c, err)
			}})
			app.Get("/", Balancer(Config{
				Servers: []string{upstream.URL}, SecurityPolicy: &policy, MaxResponseBodySize: bound,
				ModifyRequest:  func(c fiber.Ctx) error { c.Response().StreamBody = true; return nil },
				ModifyResponse: func(c fiber.Ctx) error { c.Response().Body(); return tc.answer(c) },
			}))

			resp := apptest.ExpectBody(t, app, "/", tc.status, tc.body)
			for _, field := range []string{fiber.HeaderSetCookie, fiber.HeaderCacheControl} {
				require.Empty(t, resp.Header.Values(field), field)
			}
		})
	}
}

// An upstream response whose header or trailer section cannot be read fails with an error that does not quote its fields.
func Test_Proxy_UnreadableFieldsAreNotQuoted(t *testing.T) {
	t.Parallel()
	const hidden = "X-Hidden: hidden-value\r\n"
	long := "X-Long: " + strings.Repeat("a", 8192) + "\r\n"
	policy := normalizePolicy(proxyTestAllowPrivatePolicy())
	send := func(cli *fasthttp.Client, req *fasthttp.Request, res *fasthttp.Response, _ *url.URL) error {
		return cli.Do(req, res)
	}
	for name, response := range map[string]string{
		"header past the buffer":  "HTTP/1.1 200 OK\r\n" + hidden + long + "\r\n",
		"header cut short":        "HTTP/1.1 200 OK\r\n" + hidden,
		"invalid header value":    "HTTP/1.1 200 OK\r\n" + hidden + "X-Invalid: \x01\r\n\r\n",
		"trailer past the buffer": "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n" + hidden + long + "\r\n",
		"invalid trailer":         "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n" + hidden + "X-Invalid: \x01\r\n\r\n",
	} {
		for mode, streamed := range map[string]bool{"buffered": false, "streamed": true} {
			t.Run(name+", "+mode, func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				app.Post("/", func(c fiber.Ctx) error {
					c.Response().StreamBody = streamed
					err := doActionWithPolicy(c, "http://203.0.113.5/", policy, nil, send, &fasthttp.Client{
						Dial: func(string) (net.Conn, error) { return apptest.NewSlowConn(response), nil },
					})
					if stream := c.Response().BodyStream(); err == nil && stream != nil {
						_, err = io.ReadAll(stream)
					}
					var unreadable unreadableFieldsError
					if assert.ErrorAs(t, err, &unreadable) {
						assert.ErrorContains(t, unreadable.cause, unreadableFieldsMarker)
					}
					return err //nolint:wrapcheck // its text is what the client gets
				})
				want := "proxy: cannot read the header fields of the upstream response"
				if strings.HasSuffix(name, "past the buffer") {
					want += ": small read buffer, increase ReadBufferSize"
				}
				apptest.ExpectBody(t, app, apptest.Req(fiber.MethodPost, "/"), fiber.StatusInternalServerError, want)
			})
		}
	}
}

// Test_Proxy_FailedExchangeKeepsStreamChoice checks that a response set to stream stays so for the exchange a handler tries
// after one failed, and is then held to the same bound, and that a choice ModifyRequest made ends with its exchange.
func Test_Proxy_FailedExchangeKeepsStreamChoice(t *testing.T) {
	t.Parallel()
	const bound = 1024
	addr := proxyTestSizedUpstream(t)
	policy := proxyTestAllowPrivatePolicy()
	balancer := func(modify, answer fiber.Handler) fiber.Handler {
		return Balancer(Config{
			Client:         &fasthttp.LBClient{Clients: []fasthttp.BalancingClient{&fasthttp.HostClient{Addr: addr}}},
			SecurityPolicy: &policy, MaxResponseBodySize: bound, ModifyRequest: modify, ModifyResponse: answer,
		})
	}
	stream := func(c fiber.Ctx) error { c.Response().StreamBody = true; return nil }
	for name, tc := range map[string]struct {
		handler fiber.Handler
		chunked string
		chosen  bool // by the handler in front
	}{
		"Balancer":                      {handler: balancer(nil, nil), chosen: true},
		"Balancer, hook reads past":     {handler: balancer(nil, func(c fiber.Ctx) error { c.Response().Body(); return nil }), chunked: "1", chosen: true},
		"Balancer, chosen by the hook":  {handler: balancer(stream, nil)},
		"Balancer, hook chooses, reads": {handler: balancer(stream, func(c fiber.Ctx) error { c.Response().Body(); return nil }), chunked: "1"},
		"Do":                            {handler: proxyTestStreamedHandlers(addr, bound)["Do, response streamed"], chosen: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/", func(c fiber.Ctx) error {
				if tc.chosen {
					c.Response().StreamBody = true
					c.Response().StreamBodyIf = func(*fasthttp.ResponseHeader) bool { return true }
				}
				var err error
				for range 2 {
					err = tc.handler(c)
					assert.ErrorIs(t, err, fasthttp.ErrBodyTooLarge) //nolint:testifylint // in a handler
					assert.Equal(t, tc.chosen, c.Response().StreamBody)
					assert.Equal(t, tc.chosen, c.Response().StreamBodyIf != nil)
				}
				return err
			})
			req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Size", strconv.Itoa(4*bound)), apptest.WithHeaderIf("X-Chunked", tc.chunked))
			apptest.Expect(t, app, req, fiber.StatusInternalServerError)
		})
	}
}

// Test_Proxy_ResponseHeaderReadBefore checks that a response header a handler read before the exchange keeps its value.
func Test_Proxy_ResponseHeaderReadBefore(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// No more lines than the handler set, which then fit the slots of those.
		w.Header()[fiber.HeaderDate] = nil
		w.Header()["X-Upstream"] = []string{"other", "others"}
		w.Header().Set(fiber.HeaderSetCookie, "k=o")
	}))
	t.Cleanup(upstream.Close)
	for name, handler := range proxyTestStreamedHandlers(strings.TrimPrefix(upstream.URL, "http://"), 0) {
		for mode, streamIf := range map[string]func(*fasthttp.ResponseHeader) bool{
			"streamed": nil,
			"buffered": func(*fasthttp.ResponseHeader) bool { return false },
		} {
			t.Run(name+", "+mode, func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				app.Get("/", func(c fiber.Ctx) error {
					c.Set("X-First", "first")
					c.Set("X-Second", "second")
					c.Response().Header.Set(fiber.HeaderSetCookie, "a=b")
					c.Response().StreamBodyIf = streamIf
					first, second, cookie := c.GetRespHeader("X-First"), c.GetRespHeader("X-Second"), c.GetRespHeader(fiber.HeaderSetCookie)
					err := handler(c)
					assert.Equal(t, []string{"first", "second", "a=b"}, []string{first, second, cookie})
					return err
				})
				apptest.Expect(t, app, "/", fiber.StatusOK)
			})
		}
	}
	t.Run("default client", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		app.Get("/", func(c fiber.Ctx) error {
			c.Set("X-First", "first")
			first := c.GetRespHeader("X-First")
			err := doActionWithPolicy(c, upstream.URL, normalizePolicy(proxyTestAllowPrivatePolicy()), nil,
				func(cli *fasthttp.Client, req *fasthttp.Request, res *fasthttp.Response, _ *url.URL) error {
					return cli.Do(req, res)
				})
			assert.Equal(t, "first", first)
			return err
		})
		apptest.Expect(t, app, "/", fiber.StatusOK)
	})
}

// A response with nothing a handler can have read keeps its buffers.
func Test_holdsFields(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		set  func(h *fasthttp.ResponseHeader)
		want bool
	}{
		"nothing set":              {set: func(*fasthttp.ResponseHeader) {}},
		"no default Content-Type":  {set: func(h *fasthttp.ResponseHeader) { h.SetNoDefaultContentType(true) }},
		"status":                   {set: func(h *fasthttp.ResponseHeader) { h.SetStatusCode(fiber.StatusTeapot) }},
		"Content-Type":             {set: func(h *fasthttp.ResponseHeader) { h.SetContentType("text/html") }, want: true},
		"Content-Type, as default": {set: func(h *fasthttp.ResponseHeader) { h.SetContentType(string(defaultContentType)) }, want: true},
		"Content-Length":           {set: func(h *fasthttp.ResponseHeader) { h.SetContentLength(5) }, want: true},
		"cookie":                   {set: func(h *fasthttp.ResponseHeader) { h.Set(fiber.HeaderSetCookie, "a=b") }, want: true},
		"another field":            {set: func(h *fasthttp.ResponseHeader) { h.Set("X-First", "1") }, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var h fasthttp.ResponseHeader
			tc.set(&h)
			require.Equal(t, tc.want, holdsFields(&h))
		})
	}
}

// A failed exchange leaves the response empty whichever response the client filled, as fasthttp does for its own.
func Test_Proxy_FailedExchangeEmptiesTheResponse(t *testing.T) {
	t.Parallel()
	policy := normalizePolicy(proxyTestAllowPrivatePolicy())
	send := func(cli *fasthttp.Client, req *fasthttp.Request, res *fasthttp.Response, _ *url.URL) error {
		return cli.Do(req, res)
	}
	failing := roundTripperFunc(func(*fasthttp.Request, *fasthttp.Response) error { return io.ErrUnexpectedEOF })
	clients := map[string]*fasthttp.Client{
		"default client":         defaultClient,
		"client of the caller's": {Transport: failing},
		"streaming client":       {Transport: failing, StreamResponseBody: true},
	}
	for name, cli := range clients {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/", func(c fiber.Ctx) error {
				c.Set("X-Before", "1")
				if err := c.SendString("previous"); err != nil {
					return err
				}
				if err := doActionWithPolicy(c, "http://127.0.0.1:1", policy, nil, send, cli); err == nil {
					return errors.New("the exchange did not fail")
				}
				return c.SendStatus(fiber.StatusBadGateway)
			})
			resp := apptest.ExpectBody(t, app, "/", fiber.StatusBadGateway, "Bad Gateway")
			require.Empty(t, resp.Header.Get("X-Before"))
		})
	}
}
