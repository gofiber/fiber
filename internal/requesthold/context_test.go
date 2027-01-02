package requesthold

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

type ctxKey string

// offerCtx is the part of a fiber.Ctx Offer reads, with the params a route of names would hold.
type offerCtx struct {
	user   context.Context //nolint:containedctx // what Context returns, as a fiber.Ctx holds it
	rctx   *fasthttp.RequestCtx
	params map[string]string
}

func (c *offerCtx) Context() context.Context         { return c.user }
func (c *offerCtx) RequestCtx() *fasthttp.RequestCtx { return c.rctx }

func (c *offerCtx) Params(key string, _ ...string) string { return c.params[key] }

// servedCtx returns a RequestCtx for a GET request as a server hands it over: with a server, whose Done a context
// derived from it reads and whose logger fasthttpadaptor writes a handler's panic to.
func servedCtx() *fasthttp.RequestCtx {
	var req fasthttp.Request
	req.SetRequestURI("http://example.com/")
	ctx := new(fasthttp.RequestCtx)
	ctx.Init(&req, nil, nil)
	return ctx
}

// serve runs h adapted on ctx and returns once h has.
func serve(ctx *fasthttp.RequestCtx, h http.HandlerFunc) {
	NewFastHTTPHandler(h)(ctx)
}

// Test_Context_Value pins the order the request context answers in: the user values as the handler found them, a
// []byte key reading the string one as fasthttp's do, then c.Context(), then http.LocalAddrContextKey.
func Test_Context_Value(t *testing.T) {
	t.Parallel()
	ctx := newCtx()
	ctx.SetUserValue(ctxKey("local"), "from-locals")
	ctx.SetUserValue("name", "string key")
	user := context.WithValue(context.WithValue(context.Background(), ctxKey("local"), "shadowed"), ctxKey("user"), "from-context")
	Offer(&offerCtx{user: user, rctx: ctx}, nil, "", nil, false)

	var got []any
	serve(ctx, func(_ http.ResponseWriter, r *http.Request) {
		c := r.Context()
		got = []any{
			c.Value(ctxKey("local")), c.Value([]byte("name")), c.Value(ctxKey("user")), c.Value(http.LocalAddrContextKey),
			c.Value(holdKey{}), c.Value(handoffKey{}), c.Value(ctxKey("none")), IsContext(c),
		}
	})
	require.Equal(t, []any{"from-locals", "string key", "from-context", net.Addr(&net.TCPAddr{IP: net.IPv4zero}), nil, nil, nil, true}, got)
	require.Nil(t, ctx.UserValue(handoffKey{}), "the handler takes the offer")
}

// Test_Context_Value_CopiesStrings pins that a string is copied: a handler behind a bridge that gave up on it still reads it once
// another request is in the memory of this one.
func Test_Context_Value_CopiesStrings(t *testing.T) {
	t.Parallel()
	buf := []byte("request-a")
	ctx := newCtx()
	ctx.SetUserValue("id", utils.UnsafeString(buf))
	var id any
	serve(ctx, func(_ http.ResponseWriter, r *http.Request) {
		copy(buf, "request-b")
		id = r.Context().Value("id")
	})
	require.Equal(t, "request-a", id)
}

// Test_Offer_ContextThatReadsTheLocals pins that a c.Context() that ends in the user values of the request, as one
// derived from c or from its RequestCtx does, answers with none of its values: the locals are read as copied.
func Test_Offer_ContextThatReadsTheLocals(t *testing.T) {
	t.Parallel()
	ctx := servedCtx()
	ctx.SetUserValue(ctxKey("local"), "copied")
	user, cancel := context.WithCancel(context.WithValue(ctx, ctxKey("derived"), "v"))
	cancel()
	Offer(&offerCtx{user: user, rctx: ctx}, nil, "", nil, false)

	var got []any
	serve(ctx, func(_ http.ResponseWriter, r *http.Request) {
		ctx.SetUserValue(ctxKey("later"), "live") // as the goroutine that ran the adaptor may once the handler flushed
		c := r.Context()
		got = []any{c.Value(ctxKey("local")), c.Value(ctxKey("derived")), c.Value(ctxKey("later")), c.Err()}
	})
	require.Equal(t, []any{"copied", nil, nil, nil}, got)
}

// Test_Context_DoesNotEndWithTheUserContext pins that the request context does not end with c.Context(): a middleware
// cancels that once c.Next() returns to it, while a handler that flushed still runs. Its values are handed on, but not
// its deadline or its cancellation, which context.Cause would otherwise report although Err does not.
func Test_Context_DoesNotEndWithTheUserContext(t *testing.T) {
	t.Parallel()
	ctx := servedCtx()
	deadline := time.Now().Add(-time.Second)
	user, cancel := context.WithDeadline(context.WithValue(context.Background(), ctxKey("k"), "v"), deadline)
	defer cancel()
	Offer(&offerCtx{user: user, rctx: ctx}, nil, "", nil, false)

	var got []any
	serve(ctx, func(_ http.ResponseWriter, r *http.Request) {
		c := r.Context()
		_, hasDeadline := c.Deadline()
		got = []any{c.Value(ctxKey("k")), hasDeadline, isClosed(c.Done()), c.Err(), context.Cause(c)}
	})
	require.Equal(t, []any{"v", false, false, nil, nil}, got)

	require.Nil(t, (&Context{}).Done(), "nothing handed over: a context that never ends")
	require.NoError(t, (&Context{}).Err())
}

// detached hides the cancellation of a context, as code from before context.WithoutCancel does: context.Cause still
// reports it.
type detached struct {
	context.Context //nolint:containedctx // what it hides the cancellation of
}

func (detached) Done() <-chan struct{} { return nil }
func (detached) Err() error            { return nil }

func newDetached() detached {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(errors.New("client left"))
	return detached{ctx}
}

// Test_Context_EndsWithTheHandler pins that the request context has ended by the time the adaptor returns, however the
// handler did, and with it a context derived from it, for which nothing waits on a goroutine that would hand the end
// on. Its values stay readable, and its cause is its own, whatever c.Context() holds.
func Test_Context_EndsWithTheHandler(t *testing.T) {
	t.Parallel()
	for name, leave := range map[string]func(){
		"returns": func() {},
		"panics":  func() { panic("boom") },
		"aborts":  func() { panic(http.ErrAbortHandler) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := servedCtx()
			ctx.SetUserValue(ctxKey("k"), "v")
			Offer(&offerCtx{user: newDetached(), rctx: ctx}, nil, "", nil, false)
			var (
				c, derived context.Context
				cancel     context.CancelFunc
				running    []any
			)
			serve(ctx, func(_ http.ResponseWriter, r *http.Request) {
				c = r.Context()
				derived, cancel = context.WithCancel(context.WithValue(c, ctxKey("derived"), "d"))
				running = []any{isClosed(c.Done()), c.Err(), derived.Err()}
				leave()
			})
			defer cancel()
			require.Equal(t, []any{false, nil, nil}, running)
			require.ErrorIs(t, derived.Err(), context.Canceled)
			require.True(t, isClosed(c.Done()))
			require.ErrorIs(t, c.Err(), context.Canceled)
			require.ErrorIs(t, context.Cause(c), context.Canceled)
			require.Equal(t, "v", c.Value(ctxKey("k")))
		})
	}
}

// Test_Context_EndsWithAHandlerTheAdaptorLeft pins that the request context of a handler that still runs once the
// adaptor returned, as one that flushed or hijacked the connection does, ends when that handler returns and not before.
func Test_Context_EndsWithAHandlerTheAdaptorLeft(t *testing.T) {
	t.Parallel()
	for name, hijacks := range map[string]bool{"flushed": false, "hijacked": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server, client := net.Pipe()
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			ctx := new(fasthttp.RequestCtx)
			ctx.Init2(server, nil, false)
			contexts, release := make(chan context.Context, 1), make(chan struct{})
			serve(ctx, func(w http.ResponseWriter, r *http.Request) {
				if rc := http.NewResponseController(w); hijacks {
					_, _, err := rc.Hijack()
					assert.NoError(t, err)
				} else {
					assert.NoError(t, rc.Flush())
				}
				contexts <- r.Context()
				<-release
			})
			c := apptest.Recv(t, contexts, 10*time.Second, "the handler did not go on")
			derived, cancel := context.WithCancel(c)
			defer cancel()
			require.NoError(t, c.Err())
			require.NoError(t, derived.Err())
			close(release)
			apptest.Recv(t, derived.Done(), 10*time.Second, "the context outlived the handler")
			require.ErrorIs(t, c.Err(), context.Canceled)
		})
	}
}

// Test_Context_AskedOnceTheHandlerReturned pins that the request context has ended for what asks it only once the
// handler returned, also where no server set the RequestCtx up, whose own Done panics then.
func Test_Context_AskedOnceTheHandlerReturned(t *testing.T) {
	t.Parallel()
	for name, ctx := range map[string]*fasthttp.RequestCtx{"with a server": servedCtx(), "without a server": newCtx()} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var c context.Context
			serve(ctx, func(_ http.ResponseWriter, r *http.Request) { c = r.Context() })
			require.ErrorIs(t, c.Err(), context.Canceled)
			require.True(t, isClosed(c.Done()))
			require.ErrorIs(t, context.Cause(c), context.Canceled)
			derived, cancel := context.WithCancel(c)
			defer cancel()
			require.ErrorIs(t, derived.Err(), context.Canceled)
		})
	}
}

// Test_Context_AskedAsTheHandlerReturns pins that the goroutines a handler left are all told of the end of its context
// when they ask for it at the moment the handler returns, each before the others, before the end or after it.
func Test_Context_AskedAsTheHandlerReturns(t *testing.T) {
	t.Parallel()
	const asking = 2
	for range 500 {
		told := make(chan error, asking)
		var missing atomic.Int32
		missing.Store(asking + 1)
		meet := func() { // spins, so that the goroutines and the handler go on together
			for missing.Add(-1); missing.Load() > 0; {
				runtime.Gosched()
			}
		}
		serve(servedCtx(), func(_ http.ResponseWriter, r *http.Request) {
			for range asking {
				go func() {
					meet()
					ctx, cancel := context.WithCancel(r.Context())
					defer cancel()
					<-ctx.Done()
					told <- r.Context().Err()
				}()
			}
			meet()
		})
		for range asking {
			require.ErrorIs(t, apptest.Recv(t, told, 10*time.Second, "a goroutine still waits"), context.Canceled)
		}
	}
}

// shutdownSignal is an app of which Offer reads the shutdown signal.
type shutdownSignal chan struct{}

func (s shutdownSignal) ShutdownSignal() <-chan struct{} { return s }

// Test_Context_EndsOnShutdown pins what ends the request context of a handler that still runs: the shutdown of the
// server, or, once such a shutdown gave up waiting, after which the server leaves its channel closed and goes on
// serving the connection, the next shutdown of the app. While that one runs, the context has ended from the start.
func Test_Context_EndsOnShutdown(t *testing.T) {
	t.Parallel()
	app := make(shutdownSignal)
	started, ended, answer := make(chan error, 1), make(chan error, 1), make(chan struct{})
	adapted := NewFastHTTPHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		started <- r.Context().Err()
		<-r.Context().Done()
		ended <- r.Context().Err()
		<-answer
	}))
	server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		Offer(&offerCtx{user: context.Background(), rctx: ctx}, app, "", nil, false)
		adapted(ctx)
	}}
	ln := fasthttputil.NewInmemoryListener()
	served := make(chan error, 1)
	go func() { served <- server.Serve(ln) }()
	conn, err := ln.Dial()
	require.NoError(t, err)
	reader := bufio.NewReader(conn)

	for _, tc := range []struct {
		shutdown func()
		atStart  error
		name     string
	}{
		{name: "the server shuts down", shutdown: func() {
			gaveUp, cancel := context.WithCancel(context.Background())
			cancel()
			assert.ErrorIs(t, server.ShutdownWithContext(gaveUp), context.Canceled)
		}},
		{name: "the app shuts down after a shutdown that gave up", shutdown: func() { close(app) }},
		{name: "the app is shutting down", shutdown: func() {}, atStart: context.Canceled},
	} {
		_, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
		require.NoError(t, err, tc.name)
		require.Equal(t, tc.atStart, apptest.Recv(t, started, 10*time.Second, tc.name), tc.name)
		tc.shutdown()
		require.ErrorIs(t, apptest.Recv(t, ended, 10*time.Second, tc.name), context.Canceled, tc.name)
		answer <- struct{}{}
		resp, err := http.ReadResponse(reader, nil)
		require.NoError(t, err, tc.name)
		require.Equal(t, http.StatusOK, resp.StatusCode, tc.name)
		require.Empty(t, apptest.Body(t, resp), tc.name)
	}
	require.NoError(t, conn.Close())
	require.NoError(t, server.Shutdown())
	require.NoError(t, apptest.Recv(t, served, 10*time.Second))
}

// Test_Offer_CopiesValues pins that the offered values do not change with the buffer of the Fiber context they
// were read from, which goes back to the pool before a handler that flushed returns: short ones copied into the
// Context, longer ones into a buffer of their own.
func Test_Offer_CopiesValues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, file string }{
		{name: "inline", file: "a/b"},
		{name: "own buffer", file: "a/very/long/path/to/a/file/in/a/deep/tree.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := []byte("/users/42/files/" + tc.file)
			ctx := newCtx()
			Offer(&offerCtx{user: context.Background(), rctx: ctx, params: map[string]string{
				"id": utils.UnsafeString(path[7:9]), "*1": utils.UnsafeString(path[16:]), "opt": "",
			}}, nil, "/users/:id/files/*", []string{"id", "*1", "opt"}, false)
			copy(path, bytes.Repeat([]byte{'X'}, len(path)))

			offered, ok := ctx.UserValue(handoffKey{}).(*Context)
			require.True(t, ok)
			require.Equal(t, []string{"42", tc.file, ""}, offered.values)

			Withdraw(ctx)
			require.Nil(t, ctx.UserValue(handoffKey{}))
		})
	}
}

// Test_NewFastHTTPHandler_PathValues pins the path values and the pattern the handler is given: values decoded once
// unless the router decoded them, the first wildcard and plus parameter under "*" and "+" as well, and a value that
// is no valid escape handed on as it is.
func Test_NewFastHTTPHandler_PathValues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		params   map[string]string
		want     map[string]string
		name     string
		names    []string
		unescape bool
	}{
		{
			name:   "escapes decoded, aliases",
			names:  []string{"id", "*1", "+1"},
			params: map[string]string{"id": "a%20b", "*1": "x%2Fy", "+1": "%C3%A9"},
			want:   map[string]string{"id": "a b", "*": "x/y", "*1": "x/y", "+": "é", "+1": "é"},
		},
		{
			name:     "decoded by the router",
			names:    []string{"id"},
			params:   map[string]string{"id": "%70"},
			unescape: true,
			want:     map[string]string{"id": "%70"},
		},
		{
			name:   "no valid escape",
			names:  []string{"id"},
			params: map[string]string{"id": "100%"},
			want:   map[string]string{"id": "100%"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := newCtx()
			Offer(&offerCtx{user: context.Background(), rctx: ctx, params: tc.params}, nil, "/pattern", tc.names, tc.unescape)
			got := map[string]string{}
			var pattern string
			serve(ctx, func(_ http.ResponseWriter, r *http.Request) {
				for name := range tc.want {
					got[name] = r.PathValue(name)
				}
				pattern = r.Pattern
			})
			require.Equal(t, tc.want, got)
			require.Equal(t, "/pattern", pattern)
		})
	}
}

// Test_NewFastHTTPHandler_WithoutOffer pins that a handler nothing was offered for still reads the user values as it
// found them, and no route.
func Test_NewFastHTTPHandler_WithoutOffer(t *testing.T) {
	t.Parallel()
	ctx := newCtx()
	ctx.SetUserValue(ctxKey("local"), "v")
	var got []any
	serve(ctx, func(_ http.ResponseWriter, r *http.Request) {
		got = []any{IsContext(r.Context()), r.Context().Value(ctxKey("local")), r.Pattern, r.PathValue("*")}
	})
	require.Equal(t, []any{true, "v", "", ""}, got)
}

// Test_NewFastHTTPHandler_ContainsPanic pins that the panic of a handler that did not flush is answered for with the
// error the offer's Failure returns, which keeps the panic value, and that a panic nothing was offered for goes on.
func Test_NewFastHTTPHandler_ContainsPanic(t *testing.T) {
	t.Parallel()
	panics := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })
	ctx := servedCtx()
	offer := Offer(&offerCtx{user: context.Background(), rctx: ctx}, nil, "", nil, false)
	NewFastHTTPHandler(panics)(ctx)
	require.EqualError(t, offer.Failure(), "net/http handler panicked")
	require.EqualError(t, errors.Unwrap(offer.Failure()), "boom")

	require.Panics(t, func() { NewFastHTTPHandler(panics)(servedCtx()) }, "a panic nothing was offered for goes on")
}

// Test_Attach pins what a request built outside an adapted handler is given, as adaptor.ConvertRequest builds one:
// the path values, decoded, and the pattern, and a context that answers with the user values as they were, then with
// c.Context(), that never ends, and that leaves no offer behind. A c.Context() that reads the user values is not read.
func Test_Attach(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		user func(ctx *fasthttp.RequestCtx) context.Context
		name string
		want []any
	}{
		{
			name: "values of c.Context()",
			user: func(*fasthttp.RequestCtx) context.Context {
				return context.WithValue(context.Background(), ctxKey("user"), "from-context")
			},
			want: []any{"a b", "/users/:id", "copied", "from-context", nil, true, nil, false},
		},
		{
			name: "c.Context() that reads the locals",
			user: func(ctx *fasthttp.RequestCtx) context.Context {
				return context.WithValue(ctx, ctxKey("user"), "from-context")
			},
			want: []any{"a b", "/users/:id", "copied", nil, nil, true, nil, false},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := servedCtx()
			ctx.SetUserValue(ctxKey("local"), "copied")
			r := new(http.Request)
			Attach(&offerCtx{user: tc.user(ctx), rctx: ctx, params: map[string]string{"id": "a%20b"}}, r, "/users/:id",
				[]string{"id"}, false)
			ctx.SetUserValue(ctxKey("local"), "changed")
			c := r.Context()
			got := []any{
				r.PathValue("id"), r.Pattern, c.Value(ctxKey("local")), c.Value(ctxKey("user")), c.Value(handoffKey{}),
				c.Done() == nil, c.Err(), ctx.UserValue(handoffKey{}) != nil,
			}
			require.Equal(t, tc.want, got)
		})
	}
}
