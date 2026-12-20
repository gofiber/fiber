package requesthold

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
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
	Offer(&offerCtx{user: user, rctx: ctx}, "", nil, false)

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

// Test_Context_VisitLocals visits the user values of the request as the handler found them, which its request context
// answers with first: not the hold, nor a value stored once the handler started. LocalAddr is the address it answers
// http.LocalAddrContextKey with.
func Test_Context_VisitLocals(t *testing.T) {
	t.Parallel()
	ctx := newCtx()
	ctx.SetUserValue(ctxKey("local"), "from-locals")
	ctx.SetUserValue("name", "string key")
	Offer(&offerCtx{rctx: ctx}, "", nil, false)

	var hc *Context
	serve(ctx, func(_ http.ResponseWriter, r *http.Request) {
		if c, ok := r.Context().(*Context); ok {
			hc = c
		}
		ctx.SetUserValue(ctxKey("late"), "after the start")
	})
	require.NotNil(t, hc, "the handler's request context is not a Context")
	require.Equal(t, hc.Value(http.LocalAddrContextKey), hc.LocalAddr())
	require.Equal(t, net.Addr(&net.TCPAddr{IP: net.IPv4zero}), hc.LocalAddr())
	got := map[any]any{}
	hc.VisitLocals(func(key, value any) { got[key] = value })
	require.Equal(t, map[any]any{ctxKey("local"): "from-locals", "name": "string key"}, got)
}

// Test_Offer_ContextThatReadsTheLocals pins that a c.Context() that ends in the user values of the request, as one
// derived from c or from its RequestCtx does, answers with none of its values: the locals are read as copied.
func Test_Offer_ContextThatReadsTheLocals(t *testing.T) {
	t.Parallel()
	ctx := servedCtx()
	ctx.SetUserValue(ctxKey("local"), "copied")
	user, cancel := context.WithCancel(context.WithValue(ctx, ctxKey("derived"), "v"))
	cancel()
	Offer(&offerCtx{user: user, rctx: ctx}, "", nil, false)

	var got []any
	serve(ctx, func(_ http.ResponseWriter, r *http.Request) {
		ctx.SetUserValue(ctxKey("later"), "live") // as the goroutine that ran the adaptor may once the handler flushed
		c := r.Context()
		got = []any{c.Value(ctxKey("local")), c.Value(ctxKey("derived")), c.Value(ctxKey("later")), c.Err()}
	})
	require.Equal(t, []any{"copied", nil, nil, nil}, got)
}

// Test_Context_EndsWithTheRequestCtx pins that the request context ends as the RequestCtx does, whose Done the
// server closes as it shuts down, and not with c.Context(): a middleware cancels that once c.Next() returns to it,
// while a handler that flushed still runs. Its values are handed on, but not its cancellation, which context.Cause
// would otherwise report although Err does not.
func Test_Context_EndsWithTheRequestCtx(t *testing.T) {
	t.Parallel()
	ctx := servedCtx()
	deadline := time.Now().Add(-time.Second)
	user, cancel := context.WithDeadline(context.WithValue(context.Background(), ctxKey("k"), "v"), deadline)
	defer cancel()
	Offer(&offerCtx{user: user, rctx: ctx}, "", nil, false)

	var got []any
	serve(ctx, func(_ http.ResponseWriter, r *http.Request) {
		c := r.Context()
		_, hasDeadline := c.Deadline()
		got = []any{c.Value(ctxKey("k")), hasDeadline, c.Done() == ctx.Done(), c.Err(), context.Cause(c)}
	})
	require.Equal(t, []any{"v", false, true, nil, nil}, got)

	require.Nil(t, (&Context{}).Done(), "nothing handed over: a context that never ends")
	require.NoError(t, (&Context{}).Err())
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
			}}, "/users/:id/files/*", []string{"id", "*1", "opt"}, false)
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
			Offer(&offerCtx{user: context.Background(), rctx: ctx, params: tc.params}, "/pattern", tc.names, tc.unescape)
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
	offer := Offer(&offerCtx{user: context.Background(), rctx: ctx}, "", nil, false)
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
