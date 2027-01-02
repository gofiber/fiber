package client

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
	"golang.org/x/net/http/httpproxy"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
)

// clientTestCCore returns a core that sends a fresh request through client. It
// has no context yet; the tests that run the request set one. The caller
// releases the request.
func clientTestCCore(client *Client) *core {
	c := newCore()
	c.client = client
	c.req = AcquireRequest()

	return c
}

// clientBCore is clientTestCCore with its request released when the test ends.
func clientBCore(t *testing.T, client *Client) *core {
	t.Helper()

	c := clientTestCCore(client)
	t.Cleanup(func() { ReleaseRequest(c.req) })

	return c
}

// clientTestCExecServer starts an app on an in-memory listener and returns the
// listener. The app serves the routes the execution tests send requests to: one
// that answers with the host it was asked for, one that fails, and one that
// answers only after a second. extra adds the routes a test needs besides.
func clientTestCExecServer(t *testing.T, extra func(app *fiber.App)) *fasthttputil.InmemoryListener {
	t.Helper()

	ln := fasthttputil.NewInmemoryListener()
	app := fiber.New()

	app.Get("/normal", func(c fiber.Ctx) error { return c.SendString(c.Hostname()) })

	app.Get("/return-error", func(_ fiber.Ctx) error { return errors.New("the request is error") })

	app.Get("/hang-up", func(c fiber.Ctx) error {
		time.Sleep(time.Second)
		return c.SendString(c.Hostname() + " hang up")
	})

	if extra != nil {
		extra(app)
	}

	go func() { assert.NoError(t, app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true})) }()

	return ln
}

func Test_Exec_Func(t *testing.T) {
	t.Parallel()
	ln := clientTestCExecServer(t, func(app *fiber.App) {
		app.Get("/redirect", func(c fiber.Ctx) error { return c.Redirect().Status(fiber.StatusFound).To("/normal") })
	})

	time.Sleep(300 * time.Millisecond)

	// coreFor returns a core under ctx whose client dials the server above and
	// whose request asks for path on it.
	coreFor := func(ctx context.Context, path string) *core {
		c := clientTestCCore(New())
		c.ctx = ctx
		c.client.SetDial(func(_ string) (net.Conn, error) { return ln.Dial() })
		c.req.RawRequest.SetRequestURI("http://example.com" + path)

		return c
	}

	for _, tc := range []struct {
		tune   func(c *core) // adjusts the client or the request; nil for none
		name   string
		path   string
		body   string
		status int
	}{
		{name: "normal request", path: "/normal", status: 200, body: "example.com"},
		{
			name: "follow redirect with retry config", path: "/redirect", status: 200, body: "example.com",
			tune: func(c *core) {
				c.client.SetRetryConfig(&RetryConfig{MaxRetryCount: 1})
				c.req.SetMaxRedirects(1)
				c.req.RawRequest.Header.SetMethod(fiber.MethodGet)
			},
		},
		{name: "the request return an error", path: "/return-error", status: 500, body: "the request is error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			core := coreFor(context.Background(), tc.path)
			if tc.tune != nil {
				tc.tune(core)
			}

			resp, err := core.execFunc()
			require.NoError(t, err)
			require.Equal(t, tc.status, resp.RawResponse.StatusCode())
			require.Equal(t, tc.body, string(resp.RawResponse.Body()))
		})
	}

	t.Run("the request timeout", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		_, err := coreFor(ctx, "/hang-up").execFunc()

		require.Equal(t, ErrTimeoutOrCancel, err)
	})

	t.Run("cancel drains errChan", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		core := clientTestCCore(New())
		core.ctx = ctx
		core.req.RawRequest.SetRequestURI("http://example.com/drain-err")

		blockingTransport := newBlockingErrTransport(errors.New("upstream failure"))
		core.client.transport = blockingTransport
		defer blockingTransport.release()

		type execResult struct {
			resp *Response
			err  error
		}

		resultCh := make(chan execResult, 1)
		go func() {
			resp, err := core.execFunc()
			resultCh <- execResult{resp: resp, err: err}
		}()

		apptest.Recv(t, blockingTransport.called, time.Second, "transport Do was not invoked")

		cancel()

		result := apptest.Recv(t, resultCh, time.Second, "execFunc did not return")
		require.Nil(t, result.resp)
		require.ErrorIs(t, result.err, ErrTimeoutOrCancel)

		blockingTransport.release()

		apptest.Recv(t, blockingTransport.finished, time.Second, "transport Do did not finish")
	})

	t.Run("cancel snapshots ownership before transport", func(t *testing.T) {
		t.Parallel()
		core, client, req := newCore(), New(), AcquireRequest()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// A helper-owned request: execute releases it as soon as the caller
		// gives up, while the transport goroutine is still completing on its
		// own clock. Nothing orders that release before the goroutine builds
		// its response, so any read of req there is a data race.
		req.clientOwned = true
		req.SetURL("http://example.com/owned-cancel")

		// Canceled from within the transport: a deadline can pass before the
		// transport is reached, and then the request is never sent.
		transport := newDelayedTransport(150 * time.Millisecond)
		answer := transport.do
		transport.do = func(sent *fasthttp.Request, resp *fasthttp.Response) error {
			cancel()
			return answer(sent, resp)
		}
		client.transport = transport

		// Once execute returns, req is back in the pool, so the test must not
		// touch it again either: another test may already own the same object.
		resp, err := core.execute(ctx, client, req)
		require.Nil(t, resp)
		require.ErrorIs(t, err, ErrTimeoutOrCancel)

		apptest.Recv(t, transport.finished, time.Second, "transport Do did not finish")

		// Let the goroutine build and hand off its response after Do returned.
		time.Sleep(50 * time.Millisecond)
	})

	t.Run("panic in transport returns error", func(t *testing.T) {
		t.Parallel()
		core := clientTestCCore(New())
		core.ctx = context.Background()

		core.req.RawRequest.SetRequestURI("http://example.com/panic")
		core.client.transport = &clientTestCStubTransport{
			do: func(*fasthttp.Request, *fasthttp.Response) error { panic("boom") },
		}

		resp, err := core.execFunc()

		require.Nil(t, resp)
		require.EqualError(t, err, "client panic: boom")
	})
}

func Test_Execute(t *testing.T) {
	t.Parallel()
	ln := clientTestCExecServer(t, nil)

	// newClient returns a client that dials the server above.
	newClient := func() *Client { return New().SetDial(func(_ string) (net.Conn, error) { return ln.Dial() }) }

	t.Run("add user request hooks", func(t *testing.T) {
		t.Parallel()
		core, client, req := newCore(), newClient(), AcquireRequest()
		client.AddRequestHook(func(_ *Client, _ *Request) error {
			require.Equal(t, "http://example.com", req.URL())
			return nil
		})
		req.SetURL("http://example.com")

		resp, err := core.execute(context.Background(), client, req)
		require.NoError(t, err)
		require.Equal(t, "Not Found", string(resp.RawResponse.Body()))
	})

	t.Run("add user response hooks", func(t *testing.T) {
		t.Parallel()
		core, client, req := newCore(), newClient(), AcquireRequest()
		client.AddResponseHook(func(_ *Client, _ *Response, req *Request) error {
			require.Equal(t, "http://example.com", req.URL())
			return nil
		})
		req.SetURL("http://example.com")

		resp, err := core.execute(context.Background(), client, req)
		require.NoError(t, err)
		require.Equal(t, "Not Found", string(resp.RawResponse.Body()))
	})

	// The slow route answers after a second, so the timeouts set below decide
	// whether the request gets its answer.
	for _, tc := range []struct {
		wantErr        error
		name           string
		body           string
		clientTimeout  time.Duration
		requestTimeout time.Duration
	}{
		{name: "no timeout", body: "example.com hang up"},
		{name: "client timeout", clientTimeout: 500 * time.Millisecond, wantErr: ErrTimeoutOrCancel},
		{name: "request timeout", requestTimeout: 300 * time.Millisecond, wantErr: ErrTimeoutOrCancel},
		{
			name:          "request timeout has higher level",
			clientTimeout: 30 * time.Millisecond, requestTimeout: 3000 * time.Millisecond,
			body: "example.com hang up",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			core, client, req := newCore(), newClient(), AcquireRequest()
			client.SetTimeout(tc.clientTimeout)
			req.SetURL("http://example.com/hang-up").SetTimeout(tc.requestTimeout)

			resp, err := core.execute(context.Background(), client, req)
			if tc.wantErr != nil {
				require.Equal(t, tc.wantErr, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.body, string(resp.RawResponse.Body()))
		})
	}
}

// clientTestCConcurrentHooks runs the hook phase of two requests that share a
// client and requires both hooks to be inside it at the same time: a hook run
// under the client lock would hold the second request back. kind names the hook
// in the failure messages. addHook registers hook, which blocks until released,
// as a hook of that kind; invoke runs the phase for one core.
func clientTestCConcurrentHooks(t *testing.T, kind string, addHook func(client *Client, hook func()), invoke func(core *core) error) {
	t.Helper()

	client := New()
	entered := make(chan struct{}, 2)
	release := make(chan struct{})

	addHook(client, func() {
		entered <- struct{}{}
		<-release
	})

	run := func() <-chan error {
		done := make(chan error, 1)

		go func() {
			core := clientTestCCore(client)
			defer ReleaseRequest(core.req)
			core.req.SetURL("http://example.com")

			done <- invoke(core)
		}()

		return done
	}

	firstDone := run()

	apptest.Recv(t, entered, time.Second, "first "+kind+" hook was not invoked")

	secondDone := run()

	apptest.Recv(t, entered, time.Second, "second "+kind+" hook execution was serialized by the client lock")

	close(release)

	require.NoError(t, <-firstDone)
	require.NoError(t, <-secondDone)
}

func Test_PreHooks_DoesNotSerializeConcurrentRequests(t *testing.T) {
	t.Parallel()
	clientTestCConcurrentHooks(t, "request",
		func(client *Client, hook func()) {
			client.AddRequestHook(func(_ *Client, _ *Request) error {
				hook()
				return nil
			})
		},
		func(core *core) error { return core.preHooks() })
}

func Test_AfterHooks_DoesNotSerializeConcurrentRequests(t *testing.T) {
	t.Parallel()
	clientTestCConcurrentHooks(t, "response",
		func(client *Client, hook func()) {
			client.AddResponseHook(func(_ *Client, _ *Response, _ *Request) error {
				hook()
				return nil
			})
		},
		func(core *core) error {
			resp := AcquireResponse()
			defer ReleaseResponse(resp)

			return core.afterHooks(resp)
		})
}

// Test_PreHooks_ReturnsHookError verifies a failing request hook aborts
// preHooks and its error is propagated (and the client lock is released).
func Test_PreHooks_ReturnsHookError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		add  func(client *Client, hooks ...RequestHook) *Client
		name string
		msg  string
	}{
		{name: "user request hook", add: (*Client).AddRequestHook, msg: "request hook failed"},
		{name: "final request hook", add: (*Client).AddFinalRequestHook, msg: "final request hook failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := New()
			wantErr := errors.New(tc.msg)
			tc.add(client, func(_ *Client, _ *Request) error { return wantErr })

			core := clientBCore(t, client)
			core.req.SetURL("http://example.com")

			require.ErrorIs(t, core.preHooks(), wantErr)
		})
	}
}

func Test_PreHooks_AllowsUserHookClientConfigMutation(t *testing.T) {
	t.Parallel()
	client := New()
	client.AddRequestHook(func(c *Client, _ *Request) error {
		c.SetBaseURL("http://example.com")
		c.SetPathParam("resource", "users")
		c.SetParam("page", "1")
		c.SetHeader("x-fiber-test", "ok")
		c.SetCookie("session", "abc")
		return nil
	})

	core := clientBCore(t, client)
	core.req.SetURL("/:resource")

	require.NoError(t, core.preHooks())
	require.Equal(t, "http://example.com/users?page=1", core.req.RawRequest.URI().String())
	require.Equal(t, "ok", string(core.req.RawRequest.Header.Peek("x-fiber-test")))
	require.Contains(t, string(core.req.RawRequest.Header.Cookie("session")), "abc")
}

func Test_PreHooks_FinalRequestHookSeesSerializedRequest(t *testing.T) {
	t.Parallel()
	client := New()
	client.AddFinalRequestHook(func(_ *Client, req *Request) error {
		require.Equal(t, "POST", string(req.RawRequest.Header.Method()))
		require.Equal(t, "application/json", string(req.RawRequest.Header.ContentType()))
		require.JSONEq(t, `{"name":"fiber"}`, string(req.RawRequest.Body()))
		req.RawRequest.Header.Set("X-Signature", "signed")
		return nil
	})

	core := clientBCore(t, client)
	core.req.SetMethod("POST").SetURL("http://example.com").SetJSON(map[string]string{"name": "fiber"})

	require.NoError(t, core.preHooks())
	require.Equal(t, "signed", string(core.req.RawRequest.Header.Peek("X-Signature")))
}

func Test_PreHooks_ReleasesClientLockWhenBuiltinHookPanics(t *testing.T) {
	t.Parallel()
	client := New()
	callCount := 0
	client.builtinRequestHooks = []RequestHook{func(_ *Client, _ *Request) error {
		callCount++
		if callCount == 1 {
			panic("built-in request hook panic")
		}
		return nil
	}}

	firstCore := clientBCore(t, client)

	require.PanicsWithValue(t, "built-in request hook panic", func() { require.NoError(t, firstCore.preHooks()) })

	secondCore := clientBCore(t, client)

	require.NoError(t, secondCore.preHooks())
	require.Equal(t, 2, callCount)
}

func Test_PreHooks_RunsFinalRequestHooksOutsideClientLock(t *testing.T) {
	t.Parallel()
	client := New()
	hookCount := 0
	client.AddFinalRequestHook(func(c *Client, _ *Request) error {
		hookCount = len(c.FinalRequestHook())
		return nil
	})

	core := clientBCore(t, client)
	core.req.SetURL("http://example.com")

	require.NoError(t, core.preHooks())
	require.Equal(t, 1, hookCount)
}

// Test_AfterHooks_ReturnsUserHookError verifies a failing user response hook
// aborts afterHooks and its error is propagated.
func Test_AfterHooks_ReturnsUserHookError(t *testing.T) {
	t.Parallel()
	client := New()
	wantErr := errors.New("response hook failed")
	client.AddResponseHook(func(_ *Client, _ *Response, _ *Request) error { return wantErr })

	core := clientBCore(t, client)

	resp := clientTestBResponse(t)

	require.ErrorIs(t, core.afterHooks(resp), wantErr)
}

// clientTestCStubTransport is an httpClientTransport that hands every send, by
// whichever method, to do, and does nothing for the rest of the interface. A test
// that wants the options of a redirect chain sets redirects, which then answers
// DoRedirects in place of do. The stub transports below are built on it.
type clientTestCStubTransport struct {
	do        func(req *fasthttp.Request, resp *fasthttp.Response) error
	redirects func(req *fasthttp.Request, resp *fasthttp.Response, opts *redirectOptions) error
}

func (s *clientTestCStubTransport) Do(req *fasthttp.Request, resp *fasthttp.Response) error {
	return s.do(req, resp)
}

func (s *clientTestCStubTransport) DoTimeout(req *fasthttp.Request, resp *fasthttp.Response, _ time.Duration) error {
	return s.do(req, resp)
}

func (s *clientTestCStubTransport) DoDeadline(req *fasthttp.Request, resp *fasthttp.Response, _ time.Time) error {
	return s.do(req, resp)
}

func (s *clientTestCStubTransport) DoRedirects(
	req *fasthttp.Request, resp *fasthttp.Response, opts *redirectOptions,
) error {
	if s.redirects != nil {
		return s.redirects(req, resp, opts)
	}
	return s.do(req, resp)
}

func (*clientTestCStubTransport) CloseIdleConnections()      {}
func (*clientTestCStubTransport) TLSConfig() *tls.Config     { return nil }
func (*clientTestCStubTransport) SetTLSConfig(*tls.Config)   {}
func (*clientTestCStubTransport) SetDial(fasthttp.DialFunc)  {}
func (*clientTestCStubTransport) Client() any                { return nil }
func (*clientTestCStubTransport) StreamResponseBody() bool   { return false }
func (*clientTestCStubTransport) SetStreamResponseBody(bool) {}
func (*clientTestCStubTransport) MaxResponseBodySize() int   { return 0 }
func (*clientTestCStubTransport) SetMaxResponseBodySize(int) {}

func (*clientTestCStubTransport) SetDialTimeout(fasthttp.DialFuncWithTimeout) {}

// delayedTransport completes successfully after a fixed delay, without any
// synchronization with the caller, mirroring a slow upstream that answers after
// the client has already given up.
type delayedTransport struct {
	clientTestCStubTransport
	finished chan struct{}
}

func newDelayedTransport(delay time.Duration) *delayedTransport {
	d := &delayedTransport{finished: make(chan struct{})}
	d.do = func(_ *fasthttp.Request, resp *fasthttp.Response) error {
		time.Sleep(delay)
		resp.SetStatusCode(fasthttp.StatusOK)
		close(d.finished)
		return nil
	}
	return d
}

// blockingErrTransport fails every send with its error, once release lets it.
type blockingErrTransport struct {
	clientTestCStubTransport

	called   chan struct{}
	unblock  chan struct{}
	finished chan struct{}

	calledOnce   sync.Once
	releaseOnce  sync.Once
	finishedOnce sync.Once
}

func newBlockingErrTransport(err error) *blockingErrTransport {
	b := &blockingErrTransport{called: make(chan struct{}), unblock: make(chan struct{}), finished: make(chan struct{})}
	b.do = func(_ *fasthttp.Request, _ *fasthttp.Response) error {
		b.calledOnce.Do(func() { close(b.called) })
		<-b.unblock
		b.finishedOnce.Do(func() { close(b.finished) })
		return err
	}
	return b
}

func (b *blockingErrTransport) release() {
	b.releaseOnce.Do(func() { close(b.unblock) })
}

func Test_Core_RedirectSensitiveHeadersSurviveRequestReuse(t *testing.T) {
	t.Parallel()
	client := New().SetRedirectSensitiveHeaders("X-Client")
	entered, proceed := make(chan struct{}), make(chan struct{})
	var names []string // written before finished closes
	transport := newDelayedTransport(0)
	transport.redirects = func(req *fasthttp.Request, resp *fasthttp.Response, opts *redirectOptions) error {
		close(entered)
		<-proceed
		names = opts.sensitiveHeaders.List()
		return transport.do(req, resp)
	}
	client.transport = transport

	req := clientTestBRequest(t)
	req.SetURL("http://example.com/redirect-names")
	req.SetMaxRedirects(3)
	req.SetRedirectSensitiveHeaders("X-Request")

	// Canceled once the transport holds the options, so execute returns without
	// waiting on it and a late read still races the writes below.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-entered
		cancel()
	}()

	resp, err := newCore().execute(ctx, client, req)
	require.Nil(t, resp)
	require.ErrorIs(t, err, ErrTimeoutOrCancel)

	req.Reset()
	req.SetRedirectSensitiveHeaders("X-Reused")
	client.SetRedirectSensitiveHeaders("X-Reconfigured")
	close(proceed)

	apptest.Recv(t, transport.finished, time.Second, "transport Do did not finish")
	require.ElementsMatch(t, []string{"X-Client", "X-Request"}, names)
}

// rewritingTransport rewrites the request as a cross-host redirect would, then fails its first attempt.
type rewritingTransport struct {
	*delayedTransport

	starts  []string // target and X-Api-Key of each attempt
	streams []bool
	names   [][]string
}

// newRewritingTransport returns a rewritingTransport that records every attempt of the chain.
func newRewritingTransport() *rewritingTransport {
	r := &rewritingTransport{delayedTransport: newDelayedTransport(0)}
	r.redirects = func(req *fasthttp.Request, resp *fasthttp.Response, opts *redirectOptions) error {
		r.starts = append(r.starts, req.URI().String()+"|"+string(req.Header.Peek("X-Api-Key")))
		r.streams = append(r.streams, req.IsBodyStream())
		r.names = append(r.names, opts.sensitiveHeaders.List())
		if len(r.starts) > 1 {
			req.SetRequestURI("http://final.example/done")
			resp.SetStatusCode(fasthttp.StatusOK)
			return nil
		}
		req.SetRequestURI("http://attacker.example/collect")
		req.Header.Del("X-Api-Key")
		return errors.New("connection reset")
	}

	return r
}

func Test_Core_RetryRestartsRedirects(t *testing.T) {
	t.Parallel()
	// run returns the transport and the last hop's host, which a cookie jar reads after the chain.
	run := func(t *testing.T, prepare func(req *Request)) (*rewritingTransport, string) {
		t.Helper()

		transport := newRewritingTransport()
		client := New().
			SetRetryConfig(&RetryConfig{InitialInterval: time.Millisecond, MaxBackoffTime: 2 * time.Millisecond, MaxRetryCount: 2}).
			SetCookieJar(clientTestCJar(t)).
			SetRedirectSensitiveHeaders("X-Client")
		client.transport = transport

		req := client.R().SetHeader("X-Api-Key", "key").SetMaxRedirects(3).SetRedirectSensitiveHeaders("X-Request")
		prepare(req)
		resp, err := req.Get("http://example.com/start")
		require.NoError(t, err)
		host := string(resp.respondedHost)
		resp.Close()
		return transport, host
	}

	t.Run("from the request as it was sent", func(t *testing.T) {
		t.Parallel()
		transport, host := run(t, func(*Request) {})
		require.Equal(t, []string{"http://example.com/start|key", "http://example.com/start|key"}, transport.starts)
		require.Equal(t, "final.example", host)

		require.Len(t, transport.names, 2)
		for _, names := range transport.names {
			require.ElementsMatch(t, []string{"X-Client", "X-Request"}, names)
		}
	})

	t.Run("a streamed body is left alone", func(t *testing.T) {
		t.Parallel()
		transport, _ := run(t, func(req *Request) {
			req.RawRequest.SetBodyStream(bytes.NewBufferString("payload"), len("payload"))
		})
		require.Equal(t, []bool{true, true}, transport.streams)
	})

	t.Run("a request that follows no redirects is sent as is", func(t *testing.T) {
		t.Parallel()
		transport := newRewritingTransport()
		client := New().SetRetryConfig(&RetryConfig{MaxRetryCount: 2})
		client.transport = transport

		resp, err := client.Get("http://example.com/start")
		require.NoError(t, err)
		resp.Close()
		require.Empty(t, transport.starts)
	})
}

// Test_Core_RedirectCookies covers the cookies the redirects of a chain set, for a chain that is retried
// and for one sent with Client.DoRedirects.
func Test_Core_RedirectCookies(t *testing.T) {
	t.Parallel()
	const site, sub = "http://example.com", "http://sub.example.com"
	// chain returns a client with jar whose requests get the answers of calls, 200 after the last, and
	// the URL and the Cookie header of each request it sent, which are read once a call has returned.
	chain := func(jar *CookieJar, calls ...stubRedirectCall) (*Client, *[]string) {
		sent := new([]string)
		stub := &stubRedirectClient{calls: calls, onRequest: func(req *fasthttp.Request) {
			*sent = append(*sent, req.URI().String()+"|"+string(req.Header.Peek(fasthttp.HeaderCookie)))
		}}
		client := New().SetCookieJar(jar).SetRetryConfig(&RetryConfig{
			InitialInterval: time.Millisecond, MaxBackoffTime: 2 * time.Millisecond, MaxRetryCount: 2,
		})
		client.transport = &clientTestCStubTransport{
			do: stub.Do,
			redirects: func(req *fasthttp.Request, resp *fasthttp.Response, opts *redirectOptions) error {
				return doRedirectsWithClient(req, resp, opts, stub)
			},
		}
		return client, sent
	}
	reset := stubRedirectCall{err: errors.New("connection reset")}

	t.Run("a retried chain starts from the request as it was sent", func(t *testing.T) {
		t.Parallel()
		jar := clientTestCJar(t)
		clientTestCReceive(jar, "example.com", "/", "keep=1; Path=/")
		login := clientTestCFoundWith("/home", "sid=abc; Path=/")
		client, sent := chain(jar, login, reset, login)

		resp, err := clientTestBRequest(t).SetClient(client).SetMaxRedirects(5).Get(site + "/login")
		require.NoError(t, err)
		resp.Close()
		require.Equal(t, []string{
			site + "/login|keep=1", site + "/home|keep=1; sid=abc",
			site + "/login|keep=1", site + "/home|keep=1; sid=abc",
		}, *sent)
	})

	// A streamed body cannot be copied, so the retry goes on from the hop the chain reached, with the cookies
	// its redirects put on the request: the jar still decides where those go.
	t.Run("a chain retried from the hop it reached", func(t *testing.T) {
		t.Parallel()
		client, sent := chain(clientTestCJar(t),
			stubRedirectCall{status: new(fasthttp.StatusSeeOther), location: new(sub + "/1")},
			clientTestCFoundWith("/2", "x=1; Path=/"), reset, clientTestCFoundWith("http://deep.sub.example.com/3"))

		req := clientTestBRequest(t).SetClient(client).SetMaxRedirects(5)
		req.RawRequest.SetBodyStream(strings.NewReader("q"), 1)
		resp, err := req.Query(site + "/start")
		require.NoError(t, err)
		resp.Close()
		require.Equal(t, []string{
			site + "/start|", sub + "/1|", sub + "/2|x=1", sub + "/2|x=1", "http://deep.sub.example.com/3|",
		}, *sent)
	})

	t.Run("Client.DoRedirects goes without the jar", func(t *testing.T) {
		t.Parallel()
		jar := clientTestCJar(t)
		client, sent := chain(jar, clientTestCFoundWith("/home", "sid=abc; Path=/"))

		req, resp := clientTestCReqResp(t)
		req.SetRequestURI(site + "/login")
		require.NoError(t, client.DoRedirects(req, resp, 5))
		require.Equal(t, []string{site + "/login|", site + "/home|"}, *sent)
		require.Empty(t, jar.hostCookies)
	})

	// A hop carries at most maxCookiesPerRequest cookies of the jar, as the first one does: past them, a redirect that
	// sets cookies leaves those the jar sends to the hop, the most specific first. The cookies the caller gave the
	// request stay. A final request hook can set cookies that cannot be told from the jar's, so with one all stay.
	t.Run("a hop carries at most 64 cookies of the jar", func(t *testing.T) {
		t.Parallel()
		// numbered returns n cookies named prefix and a number from 00, each followed by rest.
		numbered := func(prefix string, n int, rest string) []string {
			list := make([]string, n)
			for i := range list {
				list[i] = fmt.Sprintf("%s%02d%s", prefix, i, rest)
			}
			return list
		}
		header := func(cookies ...[]string) string { return strings.Join(slices.Concat(cookies...), "; ") }
		stored := numbered("c", maxCookiesPerRequest, "=v")
		for _, tc := range []struct {
			setup      func(client *Client, req *Request)
			name       string
			first      string   // the Cookie header of the request for /start
			want       string   // the Cookie header of the request for /next
			setCookies []string // the Set-Cookie lines of the redirect to /next
		}{
			{
				name: "one cookie past them", setCookies: []string{"new=1; Path=/next"},
				first: header(stored), want: header(stored[1:], []string{"new=1"}),
			},
			{
				name: "as many past them", setCookies: numbered("new", maxCookiesPerRequest, "=1; Path=/next"),
				first: header(stored), want: header(numbered("new", maxCookiesPerRequest, "=1")),
			},
			{
				name: "with the cookies of the caller", setCookies: []string{"new=1; Path=/next"},
				setup: func(client *Client, req *Request) {
					client.SetCookie("cli", "1")
					req.SetHeader(fasthttp.HeaderCookie, "hdr=1").SetCookie("own", "1")
				},
				first: header([]string{"hdr=1"}, stored, []string{"cli=1", "own=1"}),
				want:  header([]string{"hdr=1"}, stored[1:], []string{"cli=1", "own=1", "new=1"}),
			},
			{
				name: "a cookie set again beside one of the caller", setCookies: []string{"c05=w; Path=/"},
				setup: func(_ *Client, req *Request) { req.SetCookie("own", "1") },
				first: header(stored, []string{"own=1"}),
				want:  header(stored[:5], []string{"c05=w"}, stored[6:], []string{"own=1"}),
			},
			{
				name: "with the Cookie header of the client", setCookies: []string{"new=1; Path=/next"},
				setup: func(client *Client, _ *Request) { client.SetHeader(fasthttp.HeaderCookie, "hdr=1") },
				first: header([]string{"hdr=1"}, stored), want: header([]string{"hdr=1"}, stored[1:], []string{"new=1"}),
			},
			{
				name: "with a final request hook", setCookies: []string{"new=1; Path=/next"},
				setup: func(client *Client, _ *Request) {
					client.AddFinalRequestHook(func(_ *Client, req *Request) error {
						req.RawRequest.Header.SetCookie("hook", "1")
						return nil
					})
				},
				first: header(stored, []string{"hook=1"}), want: header(stored, []string{"hook=1", "new=1"}),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				jar := clientTestCJar(t)
				for _, c := range numbered("c", maxCookiesPerRequest, "=v; Path=/") {
					clientTestCReceive(jar, "example.com", "/", c)
				}
				client, sent := chain(jar, clientTestCFoundWith("/next", tc.setCookies...))
				req := clientTestBRequest(t).SetClient(client).SetMaxRedirects(5)
				if tc.setup != nil {
					tc.setup(client, req)
				}

				resp, err := req.Get(site + "/start")
				require.NoError(t, err)
				resp.Close()
				require.Equal(t, []string{site + "/start|" + tc.first, site + "/next|" + tc.want}, *sent)
			})
		}
	})

	// The cookie the caller set wins over the jar's on every hop that still carries it, as on the first one. Once a
	// hop to another host has dropped it, the jar decides under its name as well.
	t.Run("the cookie of the caller", func(t *testing.T) {
		t.Parallel()
		const other = "http://other.test"
		pin := func(_ *Client, req *Request) { req.SetCookie("sid", "mine") }
		for _, tc := range []struct {
			setup func(client *Client, req *Request)
			name  string
			calls []stubRedirectCall
			want  []string // the URL and Cookie header of each request after the one for /start
		}{
			{name: "set again", setup: pin, calls: []stubRedirectCall{clientTestCFoundWith("/home", "sid=srv; Path=/")}},
			{name: "set for another path", setup: pin, calls: []stubRedirectCall{clientTestCFoundWith("/home", "sid=srv; Path=/auth")}},
			{name: "expired", setup: pin, calls: []stubRedirectCall{clientTestCFoundWith("/home", "sid=gone; Path=/; Max-Age=0")}},
			{
				name: "set on the client", calls: []stubRedirectCall{clientTestCFoundWith("/home", "sid=srv; Path=/")},
				setup: func(client *Client, _ *Request) { client.SetCookie("sid", "mine") },
			},
			{
				name: "in a Cookie header", calls: []stubRedirectCall{clientTestCFoundWith("/home", "sid=srv; Path=/")},
				setup: func(_ *Client, req *Request) { req.SetHeader(fasthttp.HeaderCookie, "sid=mine") },
			},
			{
				name: "with a final request hook", calls: []stubRedirectCall{clientTestCFoundWith("/home", "sid=srv; Path=/")},
				setup: func(client *Client, req *Request) {
					pin(client, req)
					client.AddFinalRequestHook(func(*Client, *Request) error { return nil })
				},
			},
			{
				name: "set by a subdomain for its parent", setup: pin, want: []string{sub + "/1|sid=mine", site + "/home|sid=mine"},
				calls: []stubRedirectCall{
					clientTestCFoundWith(sub + "/1"), clientTestCFoundWith(site+"/home", "sid=x; Domain=example.com; Path=/"),
				},
			},
			{
				name: "set on the way back from another host", setup: pin,
				want: []string{other + "/authorize|", site + "/callback|", site + "/home|sid=new"},
				calls: []stubRedirectCall{
					clientTestCFoundWith(other + "/authorize"), clientTestCFoundWith(site + "/callback"),
					clientTestCFoundWith("/home", "sid=new; Path=/"),
				},
			},
			{
				name: "set by another host", setup: pin, want: []string{other + "/1|", other + "/2|sid=planted", site + "/back|"},
				calls: []stubRedirectCall{
					clientTestCFoundWith(other + "/1"), clientTestCFoundWith("/2", "sid=planted; Path=/"),
					clientTestCFoundWith(site + "/back"),
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				client, sent := chain(clientTestCJar(t), tc.calls...)
				req := clientTestBRequest(t).SetClient(client).SetMaxRedirects(5)
				tc.setup(client, req)

				resp, err := req.Get(site + "/start")
				require.NoError(t, err)
				resp.Close()
				want := tc.want
				if want == nil {
					want = []string{site + "/home|sid=mine"}
				}
				require.Equal(t, append([]string{site + "/start|sid=mine"}, want...), *sent)
			})
		}
	})

	// The transport goroutine can outlive its call, and the caller may release the jar once it has its answer.
	// The second request is in flight when the call is canceled, and is answered with a redirect after it.
	for _, tc := range []struct {
		name     string
		wantHeld string
		first    []string // the Set-Cookie lines of the redirect that answers the first request
		wantSent []string // a chain with cookies of its redirects to keep ends; any other goes on as before
	}{
		{
			name: "a chain whose call is over ends", first: []string{"sid=abc; Path=/"},
			wantSent: []string{site + "/login|", site + "/home|sid=abc"}, wantHeld: "sid=abc",
		},
		{
			name:     "a chain whose call is over leaves the jar alone",
			wantSent: []string{site + "/login|", site + "/home|", site + "/next|"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)
			inFlight, answer, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var sent []string // written before ended closes
			stub := &stubRedirectClient{
				calls: []stubRedirectCall{
					clientTestCFoundWith("/home", tc.first...), clientTestCFoundWith("/next", "late=1; Path=/"),
				},
				onRequest: func(req *fasthttp.Request) {
					sent = append(sent, req.URI().String()+"|"+string(req.Header.Peek(fasthttp.HeaderCookie)))
					if len(sent) == 2 {
						close(inFlight)
						<-answer
					}
				},
			}
			client := New().SetCookieJar(jar)
			client.transport = &clientTestCStubTransport{
				redirects: func(req *fasthttp.Request, resp *fasthttp.Response, opts *redirectOptions) error {
					defer close(ended)
					return doRedirectsWithClient(req, resp, opts, stub)
				},
			}

			ctx, cancel := context.WithCancel(context.Background())
			go func() {
				<-inFlight
				cancel()
			}()
			_, err := clientTestBRequest(t).SetClient(client).SetContext(ctx).SetMaxRedirects(5).Get(site + "/login")
			require.ErrorIs(t, err, ErrTimeoutOrCancel)

			close(answer)
			apptest.Recv(t, ended, time.Second, "the chain did not end")
			require.Equal(t, tc.wantSent, sent)
			require.Equal(t, tc.wantHeld, cookieHeaderFor(jar, site+"/"), "the redirect that answered late sets no cookie")
		})
	}
}

// Test_Core_BodyStreamIsSentOnce covers a request whose body is a stream, which the transport reads as
// it sends the request and cannot send again. A 307 or 308, which repeats the request with its content
// (RFC 9110 Sections 15.4.8 and 15.4.9), and a retry both sent it again with "Content-Length: 0" and no
// content, and the call reported the answer to that other request as its success.
func Test_Core_BodyStreamIsSentOnce(t *testing.T) {
	t.Parallel()
	const site = "http://example.com"
	// serve hands the requests of a new server to answer, numbered from 0, and returns the dial function
	// that reaches the server and what it has received, each request as "METHOD /path body".
	serve := func(t *testing.T, answer func(n int, ctx *fasthttp.RequestCtx)) (fasthttp.DialFunc, func() []string) {
		t.Helper()

		var (
			mu   sync.Mutex
			seen []string
		)
		dial := clientTestCServe(t, func(ctx *fasthttp.RequestCtx) {
			mu.Lock()
			n := len(seen)
			seen = append(seen, string(ctx.Method())+" "+string(ctx.Path())+" "+string(ctx.PostBody()))
			mu.Unlock()
			answer(n, ctx)
		})
		return dial, func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(seen)
		}
	}
	// first answers the first request with answer and every other with 200.
	first := func(answer func(ctx *fasthttp.RequestCtx)) func(n int, ctx *fasthttp.RequestCtx) {
		return func(n int, ctx *fasthttp.RequestCtx) {
			if n == 0 {
				answer(ctx)
			}
		}
	}
	redirect := func(status int, location string) func(ctx *fasthttp.RequestCtx) {
		return func(ctx *fasthttp.RequestCtx) { ctx.Redirect(location, status) }
	}
	// hangUp closes the connection of a request once it has been read, without an answer.
	hangUp := func(ctx *fasthttp.RequestCtx) {
		ctx.HijackSetNoResponse(true)
		ctx.Hijack(func(net.Conn) {})
	}
	retrying := &RetryConfig{InitialInterval: time.Millisecond, MaxBackoffTime: 2 * time.Millisecond, MaxRetryCount: 3}
	// A call that waited before giving up would run into the timeout of its request and fail with that.
	patient := &RetryConfig{InitialInterval: time.Minute, MaxRetryCount: 3}
	// streamed returns a request of client that follows redirects and has body as a stream.
	streamed := func(t *testing.T, client *Client, body string) *Request {
		t.Helper()

		req := clientTestBRequest(t).SetClient(client).SetMaxRedirects(3).SetTimeout(10 * time.Second)
		req.RawRequest.SetBodyStream(strings.NewReader(body), len(body))
		return req
	}

	for _, tc := range []struct {
		retry  *RetryConfig
		name   string
		status int
	}{
		{name: "307 fails the chain", status: fasthttp.StatusTemporaryRedirect},
		{name: "308 fails the chain", status: fasthttp.StatusPermanentRedirect},
		{name: "and no retry follows", status: fasthttp.StatusTemporaryRedirect, retry: patient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dial, seen := serve(t, first(redirect(tc.status, "/v2/search")))

			_, err := streamed(t, New().SetDial(dial).SetRetryConfig(tc.retry), "select 1").Query(site + "/search")
			require.ErrorIs(t, err, fasthttp.ErrRedirectBodyStream)
			require.Equal(t, []string{"QUERY /search select 1"}, seen(), "the target is not asked without the content")
		})
	}

	t.Run("Client.DoRedirects fails the chain as well", func(t *testing.T) {
		t.Parallel()
		dial, seen := serve(t, first(redirect(fasthttp.StatusPermanentRedirect, "/v2")))

		req, resp := clientTestCReqResp(t)
		req.SetRequestURI(site + "/upload")
		req.Header.SetMethod(fasthttp.MethodPost)
		req.SetBodyStream(strings.NewReader("payload"), -1)
		require.ErrorIs(t, New().SetDial(dial).DoRedirects(req, resp, 3), fasthttp.ErrRedirectBodyStream)
		require.Equal(t, []string{"POST /upload payload"}, seen())
	})

	t.Run("303 goes on without the content, and a 307 after it", func(t *testing.T) {
		t.Parallel()
		dial, seen := serve(t, func(n int, ctx *fasthttp.RequestCtx) {
			switch n {
			case 0:
				redirect(fasthttp.StatusSeeOther, "/result")(ctx)
			case 1:
				redirect(fasthttp.StatusTemporaryRedirect, "/result/1")(ctx)
			}
		})

		resp, err := streamed(t, New().SetDial(dial), "select 1").Query(site + "/search")
		require.NoError(t, err)
		resp.Close()
		require.Equal(t, []string{"QUERY /search select 1", "GET /result ", "GET /result/1 "}, seen())
	})

	t.Run("a retry does not send the request without its content", func(t *testing.T) {
		t.Parallel()
		dial, seen := serve(t, first(hangUp))

		_, err := streamed(t, New().SetDial(dial).SetRetryConfig(patient), "payload").Patch(site + "/doc")
		require.ErrorIs(t, err, fasthttp.ErrConnectionClosed, "the error of the attempt that read the stream")
		require.Equal(t, []string{"PATCH /doc payload"}, seen())
	})

	// The documented exception: a 301, 302 or 303 has made the request one without content.
	t.Run("a retry goes on from a hop that needs no content", func(t *testing.T) {
		t.Parallel()
		dial, seen := serve(t, func(n int, ctx *fasthttp.RequestCtx) {
			switch n {
			case 0:
				redirect(fasthttp.StatusSeeOther, "/result")(ctx)
			case 1:
				hangUp(ctx)
			}
		})

		resp, err := streamed(t, New().SetDial(dial).SetRetryConfig(retrying), "select 1").Query(site + "/search")
		require.NoError(t, err)
		resp.Close()
		require.Equal(t, []string{"QUERY /search select 1", "GET /result ", "GET /result "}, seen())
	})

	t.Run("a retry sends a stream the transport has not read", func(t *testing.T) {
		t.Parallel()
		dial, seen := serve(t, func(int, *fasthttp.RequestCtx) {})
		var dials atomic.Int32
		client := New().SetRetryConfig(retrying).SetDial(func(addr string) (net.Conn, error) {
			if dials.Add(1) == 1 {
				return nil, errors.New("connection refused")
			}
			return dial(addr)
		})

		resp, err := streamed(t, client, "payload").Patch(site + "/doc")
		require.NoError(t, err)
		resp.Close()
		require.Equal(t, []string{"PATCH /doc payload"}, seen())
	})
}

func Test_Core_RedirectSensitiveHeadersConcurrentSet(t *testing.T) {
	t.Parallel()
	server := startRedirectServer(t, func(c fiber.Ctx) error { return c.SendString(c.Get("X-Api-Key")) })

	client := New().SetDial(server.dial())

	const workers, rounds = 4, 25
	bodies := make(chan string, workers*rounds)
	errs := make(chan error, workers)

	// Workers only report; the assertions run on the test goroutine.
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range rounds {
				resp, err := client.R().SetHeader("X-Api-Key", "key").SetMaxRedirects(3).
					SetRedirectSensitiveHeaders("X-Request").
					Get("http://example.com/start")
				if err != nil {
					errs <- err
					return
				}
				bodies <- resp.String()
				resp.Close()
			}
		})
		wg.Go(func() {
			for range rounds {
				client.SetRedirectSensitiveHeaders("X-Api-Key")
				client.RedirectSensitiveHeaders()
				client.SetRedirectSensitiveHeaders()
			}
		})
	}
	wg.Wait()
	close(bodies)
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}
	for body := range bodies {
		require.Contains(t, []string{"", "key"}, body)
	}
}

func Test_Core_RequestBodyStream(t *testing.T) {
	t.Parallel()
	// received is what the server saw of a request body.
	type received struct {
		body   string
		length int
	}

	for _, tc := range []struct{ name, path, content string }{
		{name: "request with body stream is properly copied", path: "/echo", content: "this is streamed body content"},
		{name: "request body stream with content length", path: "/check-length", content: "body with known length"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resultCh := make(chan received, 1)
			client := clientTestAClient(t, func(app *fiber.App) {
				app.Post(tc.path, func(c fiber.Ctx) error {
					resultCh <- received{body: string(c.Body()), length: c.Request().Header.ContentLength()}
					return c.Send(c.Body())
				})
			})

			req := AcquireRequest().SetClient(client).SetURL("http://example.com" + tc.path).
				SetMethod(fiber.MethodPost).SetRawBody([]byte(tc.content))

			resp, err := req.Send()
			require.NoError(t, err)
			defer resp.Close()

			result := <-resultCh
			require.Equal(t, tc.content, string(resp.Body()))
			require.Equal(t, tc.content, result.body)
			require.Equal(t, len(tc.content), result.length)
		})
	}

	t.Run("raw body stream survives CopyTo", func(t *testing.T) {
		t.Parallel()
		const streamContent = "streaming raw request body"

		resultCh := make(chan received, 1)
		client := clientTestAClient(t, func(app *fiber.App) {
			app.Post("/copy-to-body-stream", func(c fiber.Ctx) error {
				body := string(c.Body())
				resultCh <- received{body: body, length: c.Request().Header.ContentLength()}
				return c.SendString(body)
			})
		})

		core := clientTestCCore(client)
		core.ctx = context.Background()

		core.req.RawRequest.SetRequestURI("http://example.com/copy-to-body-stream")
		core.req.RawRequest.Header.SetMethod(fiber.MethodPost)
		core.req.RawRequest.SetBodyStream(bytes.NewBufferString(streamContent), len(streamContent))

		resp, err := core.execFunc()
		require.NoError(t, err)
		defer resp.Close()

		result := <-resultCh
		require.Equal(t, streamContent, string(resp.Body()))
		require.Equal(t, streamContent, result.body)
		require.Equal(t, len(streamContent), result.length)
	})
}

func Test_Execute_CancelTakesBackBodyStream(t *testing.T) {
	t.Parallel()
	canceled := func(t *testing.T, body io.Reader, started <-chan struct{}, read func(io.Reader)) <-chan error {
		t.Helper()
		client := New()
		client.transport = &clientTestCStubTransport{do: func(req *fasthttp.Request, _ *fasthttp.Response) error {
			read(req.BodyStream())
			return errors.New("not sent")
		}}
		req := clientTestBRequest(t)
		req.SetURL("http://example.com/upload").SetMethod(fiber.MethodPost)
		req.RawRequest.SetBodyStream(body, -1)

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go func() {
			<-started
			cancel()
		}()
		result := make(chan error, 1)
		go func() {
			_, err := newCore().execute(ctx, client, req)
			result <- err
		}()
		return result
	}

	t.Run("not read after the call", func(t *testing.T) {
		t.Parallel()
		content := bytes.NewBufferString("payload")
		body := &closeSignal{Reader: content, closed: make(chan struct{})}
		started, proceed, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var n int64
		var readErr error
		result := canceled(t, body, started, func(stream io.Reader) {
			defer close(finished)
			close(started)
			<-proceed
			n, readErr = io.Copy(io.Discard, stream)
		})

		require.ErrorIs(t, apptest.Recv(t, result, time.Second, "the call did not return"), ErrTimeoutOrCancel)
		select {
		case <-body.closed:
		default:
			require.FailNow(t, "the body was not closed when the call returned")
		}

		close(proceed)
		apptest.Recv(t, finished, time.Second, "the transport did not finish")
		require.ErrorIs(t, readErr, ErrTimeoutOrCancel)
		require.Zero(t, n)
		require.Equal(t, "payload", content.String())
	})

	t.Run("waits for the read in progress", func(t *testing.T) {
		t.Parallel()
		body := &stalledBody{reading: make(chan struct{}), release: make(chan struct{})}
		finished := make(chan struct{})
		result := canceled(t, body, body.reading, func(stream io.Reader) {
			defer close(finished)
			_, _ = io.Copy(io.Discard, stream) //nolint:errcheck // ends with the loan, or with the body
		})

		select {
		case err := <-result:
			require.FailNow(t, "the call returned while its body was being read", "%v", err)
		case <-time.After(100 * time.Millisecond):
		}
		close(body.release)
		require.ErrorIs(t, apptest.Recv(t, result, time.Second, "the call did not return"), ErrTimeoutOrCancel)
		apptest.Recv(t, finished, time.Second, "the transport did not finish")
		require.Equal(t, int32(1), body.reads.Load(), "the body was read again")
		require.Equal(t, int32(1), body.closes.Load())
		require.False(t, body.closedMidRead.Load(), "the body was closed during its read")
	})

	t.Run("closing ends a blocked read", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			body func(t *testing.T) (io.Reader, <-chan struct{})
			name string
		}{
			{name: "conn", body: func(t *testing.T) (io.Reader, <-chan struct{}) {
				t.Helper()
				conn, peer := net.Pipe()
				t.Cleanup(func() { require.NoError(t, peer.Close()) })
				body := &readingConn{Conn: conn, reading: make(chan struct{})}
				return body, body.reading
			}},
			{name: "pipe", body: func(t *testing.T) (io.Reader, <-chan struct{}) {
				t.Helper()
				pr, pw := io.Pipe()
				t.Cleanup(func() { require.NoError(t, pw.Close()) })
				reading := make(chan struct{})
				go func() {
					// Write returns once the byte was read, so the next Read blocks.
					_, _ = pw.Write([]byte("x")) //nolint:errcheck // the read side ends the test
					close(reading)
				}()
				return pr, reading
			}},
			{name: "stream writer", body: func(t *testing.T) (io.Reader, <-chan struct{}) {
				t.Helper()
				done := make(chan struct{})
				t.Cleanup(func() { close(done) })
				conn, ok := fasthttp.NewStreamReader(func(*bufio.Writer) { <-done }).(net.Conn)
				require.True(t, ok)
				body := &readingConn{Conn: conn, reading: make(chan struct{})}
				return body, body.reading
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				body, reading := tc.body(t)
				finished := make(chan error, 1)
				result := canceled(t, body, reading, func(stream io.Reader) {
					_, err := io.Copy(io.Discard, stream)
					finished <- err
				})

				require.ErrorIs(t, apptest.Recv(t, result, time.Second, "the call did not return"), ErrTimeoutOrCancel)
				require.ErrorIs(t, apptest.Recv(t, finished, time.Second, "the transport did not finish"), ErrTimeoutOrCancel,
					"the transport took the body for a complete one")
			})
		}
	})

	t.Run("a writer that ends after the cancellation does not complete the body", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		body := lentBody{ctx: ctx, r: fasthttp.NewStreamReader(func(*bufio.Writer) { cancel() })}
		_, err := io.Copy(io.Discard, &body)
		require.ErrorIs(t, err, ErrTimeoutOrCancel)
		require.NoError(t, body.Close())
	})

	t.Run("a LimitedReader still gives the length", func(t *testing.T) {
		t.Parallel()
		client := clientTestAClient(t, func(app *fiber.App) {
			app.Post("/", func(c fiber.Ctx) error {
				return c.SendString(strconv.Itoa(c.Request().Header.ContentLength()) + " " + string(c.Body()))
			})
		})

		req := client.R().SetTimeout(time.Minute)
		defer ReleaseRequest(req)
		req.RawRequest.SetBodyStream(&io.LimitedReader{R: strings.NewReader("payload and more"), N: int64(len("payload"))}, -1)
		resp, err := req.Post("http://example.com/")
		require.NoError(t, err)
		defer resp.Close()
		require.Equal(t, "7 payload", resp.String())
	})

	t.Run("a file is still sent up to its size", func(t *testing.T) {
		t.Parallel()
		client := clientTestAClient(t, func(app *fiber.App) {
			app.Post("/", func(c fiber.Ctx) error {
				return c.SendString(strconv.Itoa(c.Request().Header.ContentLength()) + " " + string(c.Body()))
			})
		})
		name := filepath.Join(t.TempDir(), "body")
		require.NoError(t, os.WriteFile(name, []byte("payload and more"), 0o600))
		file, err := os.Open(filepath.Clean(name))
		require.NoError(t, err)

		req := client.R().SetTimeout(time.Minute)
		defer ReleaseRequest(req)
		req.RawRequest.SetBodyStream(file, len("payload"))
		resp, err := req.Post("http://example.com/")
		require.NoError(t, err)
		defer resp.Close()
		require.Equal(t, "7 payload", resp.String())
		require.ErrorIs(t, file.Close(), os.ErrClosed, "the body was not closed")
	})
}

func Test_Core_BodyStreamIsClosedOnce(t *testing.T) {
	t.Parallel()
	const site = "http://example.com/"
	refused := func(string) (net.Conn, error) { return nil, errors.New("connection refused") }

	for _, tc := range []struct {
		dial    fasthttp.DialFunc
		name    string
		timeout time.Duration
		size    int
	}{
		{name: "sent", size: 7},
		{name: "sent in chunks", size: -1},
		{name: "sent with a timeout", size: 7, timeout: time.Minute},
		{name: "not sent", size: 7, dial: refused},
		{name: "not sent with a timeout", size: -1, timeout: time.Minute, dial: refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := clientTestAClient(t, func(app *fiber.App) {
				app.Post("/", func(c fiber.Ctx) error { return c.Send(c.Body()) })
			})
			if tc.dial != nil {
				client.SetDial(tc.dial)
			}
			post := func(req *Request) (string, error) {
				resp, err := req.Post(site)
				if err != nil {
					return "", err
				}
				defer resp.Close()
				return resp.String(), nil
			}
			body := &countedBody{Reader: strings.NewReader("payload")}
			req := AcquireRequest().SetClient(client).SetTimeout(tc.timeout)
			req.RawRequest.SetBodyStream(body, tc.size)

			got, err := post(req)
			require.Equal(t, int32(1), body.closes.Load(), "the body was not closed when the call returned")
			_, resendErr := post(req)
			require.ErrorIs(t, resendErr, http.ErrBodyReadAfterClose)
			_, readErr := io.ReadAll(req.RawRequest.BodyStream())
			require.ErrorIs(t, readErr, http.ErrBodyReadAfterClose, "RawRequest can be sent by fasthttp, too")
			if tc.dial == nil {
				require.NoError(t, err)
				require.Equal(t, "payload", got)

				req.RawRequest.SetBodyStream(strings.NewReader("another"), 7)
				got, err = post(req)
				require.NoError(t, err)
				require.Equal(t, "another", got)
			} else {
				require.Error(t, err)
			}

			ReleaseRequest(req)
			require.Equal(t, int32(1), body.closes.Load())
		})
	}

	t.Run("a stream announced as empty can be sent again", func(t *testing.T) {
		t.Parallel()
		body := &countedBody{Reader: strings.NewReader("")}
		req := clientTestBRequest(t).SetClient(clientAOKClient(t))
		req.RawRequest.SetBodyStream(body, 0)
		for range 2 {
			resp, err := req.Get(site)
			require.NoError(t, err)
			resp.Close()
		}
		require.Equal(t, int32(1), body.closes.Load())
	})
}

// countedBody counts how often it is closed.
type countedBody struct {
	io.Reader
	closes atomic.Int32
}

func (b *countedBody) Close() error {
	b.closes.Add(1)
	return nil
}

// pipelineLBClient returns a client whose balancer sends through a PipelineClient.
func pipelineLBClient(dial fasthttp.DialFunc, timeout time.Duration) *Client {
	return NewWithLBClient(&fasthttp.LBClient{Timeout: timeout, Clients: []fasthttp.BalancingClient{
		&fasthttp.PipelineClient{Addr: "example.com:80", Dial: dial},
	}})
}

// The writer goroutine of a PipelineClient still has the body stream when the balancer's timeout ends the call.
func Test_LBClient_TakesBackBodyStream(t *testing.T) {
	t.Parallel()
	for _, redirects := range []int{0, 1} {
		t.Run(strconv.Itoa(redirects)+" redirects", func(t *testing.T) {
			t.Parallel()
			const timeout = 50 * time.Millisecond
			dial, hungUp := silentServer(t)
			body := &stalledBody{reading: make(chan struct{}), release: make(chan struct{})}
			req := clientTestBRequest(t).SetClient(pipelineLBClient(dial, timeout)).SetMaxRedirects(redirects)
			req.RawRequest.SetBodyStream(body, -1)

			result := make(chan error, 1)
			go func() {
				_, err := req.Query("http://example.com/upload")
				result <- err
			}()
			apptest.Recv(t, body.reading, time.Second, "the body was not read")
			select {
			case err := <-result:
				close(body.release)
				require.FailNow(t, "the call returned while its body was being read", "%v", err)
			case <-time.After(3 * timeout):
			}
			close(body.release)
			require.ErrorIs(t, apptest.Recv(t, result, time.Second, "the call did not return"), fasthttp.ErrTimeout)
			require.Equal(t, int32(1), body.closes.Load())
			require.False(t, body.closedMidRead.Load(), "the body was closed during its read")
			apptest.Recv(t, hungUp, time.Second, "the request was not given up")
			require.Equal(t, int32(1), body.reads.Load(), "the body was read again")
		})
	}
}

func Test_LBClient_SendsBufferedBodyAgain(t *testing.T) {
	t.Parallel()
	redirect := func(ctx *fasthttp.RequestCtx) { ctx.Redirect("/next", fasthttp.StatusTemporaryRedirect) }
	hangUp := func(ctx *fasthttp.RequestCtx) {
		ctx.HijackSetNoResponse(true)
		ctx.Hijack(func(net.Conn) {})
	}
	for _, tc := range []struct {
		first     func(ctx *fasthttp.RequestCtx)
		name      string
		redirects int
	}{
		{name: "after a 307", first: redirect, redirects: 3},
		{name: "on a retry", first: hangUp},
		{name: "on a retry that may redirect", first: hangUp, redirects: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			client := pipelineLBClient(clientTestCServe(t, func(ctx *fasthttp.RequestCtx) {
				if requests.Add(1) == 1 {
					tc.first(ctx)
					return
				}
				ctx.SetBody(ctx.PostBody())
			}), time.Second).SetRetryConfig(&RetryConfig{InitialInterval: time.Millisecond, MaxRetryCount: 3})

			resp, err := clientTestBRequest(t).SetClient(client).SetMaxRedirects(tc.redirects).
				SetRawBody([]byte("payload")).Query("http://example.com/")
			require.NoError(t, err)
			defer resp.Close()
			require.Equal(t, "payload", resp.String())
			require.Equal(t, int32(2), requests.Load())
		})
	}
}

// readingConn signals the first Read, which then blocks until the connection is closed.
type readingConn struct {
	net.Conn
	reading chan struct{}
	once    sync.Once
}

func (c *readingConn) Read(b []byte) (int, error) {
	c.once.Do(func() { close(c.reading) })
	return c.Conn.Read(b) //nolint:wrapcheck // the conn error is what the test waits for
}

// stalledBody blocks its first Read until release and ends the body on the second; it records a Close that
// lands during that Read.
type stalledBody struct {
	reading       chan struct{}
	release       chan struct{}
	reads         atomic.Int32
	closes        atomic.Int32
	closedMidRead atomic.Bool
}

func (b *stalledBody) Read(p []byte) (int, error) {
	if b.reads.Add(1) > 1 {
		return 0, io.EOF
	}
	close(b.reading)
	<-b.release
	return copy(p, "x"), nil
}

func (b *stalledBody) Close() error {
	b.closes.Add(1)
	select {
	case <-b.release:
	default:
		b.closedMidRead.Store(true)
	}
	return nil
}

// silentServer reads what it is sent and never answers; hungUp receives once per connection the client closes.
func silentServer(t *testing.T) (dial fasthttp.DialFunc, hungUp <-chan struct{}) { //nolint:nonamedreturns // gocritic unnamedResult requires result names
	t.Helper()

	ln := fasthttputil.NewInmemoryListener()
	return func(string) (net.Conn, error) { return ln.Dial() }, silentListener(t, ln)
}

// silentListener serves ln as silentServer does and closes it when the test ends.
func silentListener(t *testing.T, ln net.Listener) <-chan struct{} {
	t.Helper()
	t.Cleanup(func() { require.NoError(t, ln.Close()) })

	closed := make(chan struct{}, 16)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, err := io.Copy(io.Discard, conn)
				assert.NoError(t, err)
				assert.NoError(t, conn.Close())
				closed <- struct{}{}
			}()
		}
	}()
	return closed
}

// Test_Execute_CancelEndsTheExchange checks that an exchange with a server that never answers ends
// at the transport of a client made by New, the connection closed instead of waiting on the
// server, over a plain and over a TLS connection alike: when the context is canceled, with and
// without a deadline, also with a ConfigureClient hook of the caller's own in place of the
// client's, and when the client's timeout passes.
func Test_Execute_CancelEndsTheExchange(t *testing.T) {
	t.Parallel()
	// cancelOnceConnected cancels ctx once a connection is open, so the cancellation reaches an exchange in flight.
	cancelOnceConnected := func(dial fasthttp.DialFunc, cancel context.CancelFunc) fasthttp.DialFunc {
		return func(addr string) (net.Conn, error) {
			conn, err := dial(addr)
			if err == nil {
				cancel()
			}
			return conn, err
		}
	}
	for _, tc := range []struct {
		// setup returns the client and the context of the request, set up so the exchange ends.
		setup func(t *testing.T, dial fasthttp.DialFunc) (*Client, context.Context)
		name  string
	}{
		{name: "cancel-only", setup: func(t *testing.T, dial fasthttp.DialFunc) (*Client, context.Context) {
			t.Helper()
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			return New().SetDial(cancelOnceConnected(dial, cancel)), ctx
		}},
		{name: "deadline", setup: func(t *testing.T, dial fasthttp.DialFunc) (*Client, context.Context) {
			t.Helper()
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			t.Cleanup(cancel)
			return New().SetDial(cancelOnceConnected(dial, cancel)), ctx
		}},
		{name: "cancel-only with a replaced hook", setup: func(t *testing.T, dial fasthttp.DialFunc) (*Client, context.Context) {
			t.Helper()
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			client := New().SetDial(cancelOnceConnected(dial, cancel))
			client.FasthttpClient().ConfigureClient = func(hc *fasthttp.HostClient) error { hc.MaxConns = 8; return nil }
			return client, ctx
		}},
		{name: "client timeout", setup: func(t *testing.T, dial fasthttp.DialFunc) (*Client, context.Context) {
			t.Helper()
			return New().SetDial(dial).SetTimeout(50 * time.Millisecond), context.Background()
		}},
		{name: "client timeout under a cancel-only context", setup: func(t *testing.T, dial fasthttp.DialFunc) (*Client, context.Context) {
			t.Helper()
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			return New().SetDial(dial).SetTimeout(50 * time.Millisecond), ctx
		}},
	} {
		for _, url := range []string{"http://example.com/", "https://example.com/"} {
			t.Run(tc.name+" "+url, func(t *testing.T) {
				t.Parallel()
				dial, hungUp := silentServer(t)
				client, ctx := tc.setup(t, dial)

				_, err := client.R().SetContext(ctx).Get(url)
				require.ErrorIs(t, err, ErrTimeoutOrCancel)
				apptest.Recv(t, hungUp, 2*time.Second, "the connection is still open after the call ended")
			})
		}
	}
}

// Test_Execute_TimeoutEndsProxyDial checks that the call's timeout ends a dial through a proxy that
// never answers the CONNECT or SOCKS request, on every kind of transport.
func Test_Execute_TimeoutEndsProxyDial(t *testing.T) {
	t.Parallel()
	newHostClient := func() *Client { return NewWithHostClient(&fasthttp.HostClient{Addr: "example.com:80"}) }
	newBalancer := func() *Client {
		lb := &fasthttp.LBClient{Timeout: time.Hour}
		lb.Clients = append(lb.Clients, &fasthttp.HostClient{Addr: "example.com:80"})
		return NewWithLBClient(lb)
	}
	for _, tc := range []struct {
		newClient         func() *Client
		name, scheme, url string
	}{
		{name: "http proxy", scheme: "http", url: "http://example.com/", newClient: New},
		{name: "http proxy, TLS target", scheme: "http", url: "https://example.com/", newClient: New},
		{name: "http proxy, host client", scheme: "http", url: "http://example.com/", newClient: newHostClient},
		{name: "http proxy, balancer", scheme: "http", url: "http://example.com/", newClient: newBalancer},
		{name: "socks5 proxy", scheme: "socks5", url: "http://example.com/", newClient: New},
		{name: "socks5 proxy, TLS target", scheme: "socks5", url: "https://example.com/", newClient: New},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ln, err := net.Listen(fiber.NetworkTCP4, "127.0.0.1:0")
			require.NoError(t, err)
			hungUp := silentListener(t, ln)
			client := tc.newClient().SetTimeout(50 * time.Millisecond)
			require.NoError(t, client.SetProxyURL(tc.scheme+"://"+ln.Addr().String()))

			_, err = client.Get(tc.url)
			require.ErrorIs(t, err, ErrTimeoutOrCancel)
			apptest.Recv(t, hungUp, 2*time.Second, "the connection to the proxy is still open after the call ended")
		})
	}
}

// Test_ProxyDialTimeout_BoundsADialWithoutTimeout checks that a proxy dial fasthttp starts without a timeout,
// as for a request waiting on a busy host, still gives up on a proxy that never answers.
func Test_ProxyDialTimeout_BoundsADialWithoutTimeout(t *testing.T) {
	t.Parallel()
	for _, scheme := range []string{"http", "socks5"} {
		t.Run(scheme, func(t *testing.T) {
			t.Parallel()
			ln, err := net.Listen(fiber.NetworkTCP4, "127.0.0.1:0")
			require.NoError(t, err)
			hungUp := silentListener(t, ln)
			proxyURL := scheme + "://" + ln.Addr().String()
			dial := proxyDialTimeout(httpproxy.Config{HTTPProxy: proxyURL, HTTPSProxy: proxyURL})

			done := make(chan error, 1)
			go func() {
				conn, err := dial("example.com:80", 0)
				if conn != nil {
					assert.NoError(t, conn.Close())
				}
				done <- err
			}()
			require.Error(t, apptest.Recv(t, done, 2*fasthttp.DefaultDialTimeout, "the dial waited for the proxy"))
			apptest.Recv(t, hungUp, time.Second, "the connection to the proxy is still open")
		})
	}
}

// Test_Execute_TimeoutEndsTheHandshakeOfAWaitingRequest checks that a request that waited for a free
// connection, which fasthttp dials without a timeout, still bounds the TLS handshake on it.
func Test_Execute_TimeoutEndsTheHandshakeOfAWaitingRequest(t *testing.T) {
	t.Parallel()
	dial, hungUp := silentServer(t)
	connected := make(chan struct{}, 16)
	client := New().SetDial(func(addr string) (net.Conn, error) {
		conn, err := dial(addr)
		connected <- struct{}{}
		return conn, err
	})
	client.FasthttpClient().MaxConnsPerHost = 1
	client.FasthttpClient().MaxConnWaitTimeout = time.Minute

	failed := make(chan error, 2)
	get := func(timeout time.Duration) {
		_, err := client.R().SetTimeout(timeout).Get("https://example.com/")
		failed <- err
	}
	go get(300 * time.Millisecond)
	apptest.Recv(t, connected, 2*time.Second, "the first request did not dial")
	go get(time.Second) // waits, and gets the connection dialed when the first one is closed
	for range 2 {
		require.ErrorIs(t, apptest.Recv(t, failed, 5*time.Second), ErrTimeoutOrCancel)
	}
	apptest.Recv(t, connected, 2*time.Second, "no connection was dialed for the waiting request")
	for range 2 {
		apptest.Recv(t, hungUp, 2*time.Second, "the connection is still open after the call ended")
	}
}

// Test_Execute_ConnectionDialedWithoutTimeoutStaysUsable checks that a TLS connection dialed without
// a timeout and pooled unused serves the requests that share it, with and without a timeout.
func Test_Execute_ConnectionDialedWithoutTimeoutStaysUsable(t *testing.T) {
	t.Parallel()
	app, addr, clientTLS := clientTestAStartTLSServer(t, "ok")
	t.Cleanup(func() { require.NoError(t, app.Shutdown()) })

	var dials atomic.Int32
	host := &fasthttp.HostClient{Addr: addr, IsTLS: true, TLSConfig: clientTLS, Dial: func(addr string) (net.Conn, error) {
		dials.Add(1)
		return net.Dial(fiber.NetworkTCP4, addr)
	}}
	require.NoError(t, boundTLSHandshake(host))
	cc, err := host.AcquireConn(0, false)
	require.NoError(t, err)
	host.ReleaseConn(cc)

	client := NewWithHostClient(host)
	for _, timeout := range []time.Duration{10 * time.Second, 0, 10 * time.Second, 0} {
		resp, err := client.R().SetTimeout(timeout).Get("https://" + addr + "/")
		clientTestARequireOK(t, resp, err, "ok")
		resp.Close()
	}
	require.Equal(t, int32(1), dials.Load(), "the requests share the connection dialed first")
}

// Test_Execute_CancelOnlyContextKeepsConnectionsUsable checks that requests under a context that can
// be canceled, but is not, share their connections and answer as usual, a HEAD included.
func Test_Execute_CancelOnlyContextKeepsConnectionsUsable(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t, func(app *fiber.App) {
		app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
	})
	t.Cleanup(ts.stop)
	client := New().SetDial(ts.dial())

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for range 2 {
		resp, err := client.R().SetContext(ctx).Get("http://example.com/")
		require.NoError(t, err)
		require.Equal(t, "ok", resp.String())
		resp.Close()
	}
	resp, err := client.R().SetContext(ctx).Head("http://example.com/")
	require.NoError(t, err)
	require.Equal(t, fiber.StatusOK, resp.StatusCode())
	require.Empty(t, resp.Body())
	resp.Close()
}

// Test_Execute_TimeoutEndsTheExchange checks what of the client's timeout reaches the redirect hops
// and the retries; Test_Execute_CancelEndsTheExchange covers the exchange itself.
func Test_Execute_TimeoutEndsTheExchange(t *testing.T) {
	t.Parallel()
	t.Run("redirects share the deadline", func(t *testing.T) {
		t.Parallel()
		var deadline time.Time
		transport := newDelayedTransport(0)
		transport.redirects = func(req *fasthttp.Request, resp *fasthttp.Response, opts *redirectOptions) error {
			deadline = opts.deadline
			return transport.do(req, resp)
		}
		client := New()
		client.transport = transport

		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		resp, err := client.R().SetContext(ctx).SetMaxRedirects(3).Get("http://example.com/")
		require.NoError(t, err)
		resp.Close()

		want, ok := ctx.Deadline()
		require.True(t, ok)
		require.Equal(t, want, deadline)
	})

	for _, tc := range []struct {
		newContext func() (context.Context, context.CancelFunc)
		name       string
		attempts   int32 // -1: any number
	}{
		{
			name: "retries stop at the deadline",
			newContext: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 50*time.Millisecond)
			},
			attempts: -1,
		},
		{
			name: "retries stop on cancel",
			newContext: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				time.AfterFunc(50*time.Millisecond, cancel)
				return ctx, cancel
			},
			attempts: -1,
		},
		{
			name: "a canceled call is not sent",
			newContext: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var attempts atomic.Int32
			client := New().
				SetDial(func(string) (net.Conn, error) {
					attempts.Add(1)
					return nil, errors.New("connection refused")
				}).
				SetRetryConfig(&RetryConfig{
					InitialInterval: 5 * time.Millisecond,
					MaxBackoffTime:  5 * time.Millisecond,
					Multiplier:      1,
					MaxRetryCount:   1000,
				})

			ctx, cancel := tc.newContext()
			defer cancel()

			body := &closeSignal{Reader: bytes.NewReader(nil), closed: make(chan struct{})}
			req := client.R().SetContext(ctx)
			req.RawRequest.SetBodyStream(body, 0)
			_, err := req.Get("http://example.com/")
			require.ErrorIs(t, err, ErrTimeoutOrCancel)

			apptest.Recv(t, body.closed, time.Second, "the body was not closed")
			made := attempts.Load()
			time.Sleep(100 * time.Millisecond) // twenty retry intervals
			require.LessOrEqual(t, attempts.Load(), made+1, "the call kept retrying after it was given up")
			if tc.attempts >= 0 {
				require.Equal(t, tc.attempts, attempts.Load())
			}
		})
	}
}

// closeSignal is a request body that reports being closed.
type closeSignal struct {
	io.Reader

	closed chan struct{}
	once   sync.Once
}

func (c *closeSignal) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

// clientTestCBlockedBody is a request body that waits in Read or MarshalJSON until freed; reading is
// closed once serializing starts.
type clientTestCBlockedBody struct {
	reading  chan struct{}
	freed    chan struct{}
	readOnce sync.Once
	freeOnce sync.Once
}

func (b *clientTestCBlockedBody) wait() {
	b.readOnce.Do(func() { close(b.reading) })
	<-b.freed
}

func (b *clientTestCBlockedBody) free() { b.freeOnce.Do(func() { close(b.freed) }) }

func (b *clientTestCBlockedBody) Read([]byte) (int, error) {
	b.wait()
	return 0, io.EOF
}

func (*clientTestCBlockedBody) Close() error { return nil }

//nolint:revive // marshal-receiver: the body holds sync.Once values, which a copy would not share
func (b *clientTestCBlockedBody) MarshalJSON() ([]byte, error) {
	b.wait()
	return []byte(`"marshaled"`), nil
}

// Test_Execute_BlockedBodyLeavesOtherRequestsAlone pins that a request body is serialized outside the
// client lock, so a blocked multipart reader or marshaler does not hold up the client's other requests.
func Test_Execute_BlockedBodyLeavesOtherRequestsAlone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		cfg  func(body *clientTestCBlockedBody) Config
		name string
		want string
	}{
		{
			name: "multipart file reader",
			cfg: func(body *clientTestCBlockedBody) Config {
				return Config{File: []*File{AcquireFile(SetFileName("upload.bin"), SetFileReader(body))}}
			},
			want: `filename="upload.bin"`,
		},
		{name: "JSON marshaler", cfg: func(body *clientTestCBlockedBody) Config { return Config{Body: body} }, want: `"marshaled"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := New().SetDial(clientTestCServe(t, func(ctx *fasthttp.RequestCtx) { ctx.SetBody(ctx.PostBody()) }))
			body := &clientTestCBlockedBody{reading: make(chan struct{}), freed: make(chan struct{})}

			sent, done := make(chan string, 1), make(chan struct{})
			go func() {
				defer close(done)
				resp, err := client.Post("http://example.com/upload", tc.cfg(body))
				if assert.NoError(t, err) {
					defer resp.Close()
					sent <- string(resp.Body())
				}
			}()
			t.Cleanup(func() {
				body.free()
				<-done
			})
			apptest.Recv(t, body.reading, time.Second, "the request body was not serialized")

			other := make(chan error, 1)
			go func() {
				resp, err := client.Get("http://example.com/")
				if err == nil {
					resp.Close()
				}
				other <- err
			}()
			require.NoError(t, apptest.Recv(t, other, 5*time.Second, "a request waited for the body of another request"))

			body.free()
			require.Contains(t, apptest.Recv(t, sent, 5*time.Second, "the request was not sent"), tc.want)
		})
	}
}
