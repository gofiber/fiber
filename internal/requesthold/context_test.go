package requesthold

import (
	"bytes"
	"context"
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

// Test_Offer_ContextThatReadsTheLocals pins that a c.Context() that ends in the user values of the request, as one
// derived from c or from its RequestCtx does, answers with none of its values: the locals are read as copied, while
// its cancellation still counts.
func Test_Offer_ContextThatReadsTheLocals(t *testing.T) {
	t.Parallel()
	// Init gives the RequestCtx a server, whose Done a context derived from it reads.
	var req fasthttp.Request
	req.SetRequestURI("http://example.com/")
	ctx := new(fasthttp.RequestCtx)
	ctx.Init(&req, nil, nil)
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
	require.Equal(t, []any{"copied", nil, nil, context.Canceled}, got)
}

// Test_Context_Canceler pins which context answers Deadline, Done and Err: c.Context() when it can be canceled,
// else the RequestCtx, else none.
func Test_Context_Canceler(t *testing.T) {
	t.Parallel()
	deadline := time.Now().Add(-time.Second)
	canceled, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	rctx := new(fasthttp.RequestCtx)
	rctx.Init(&fasthttp.Request{}, nil, nil)

	got, ok := (&Context{user: canceled, rctx: rctx}).Deadline()
	require.True(t, ok)
	require.Equal(t, deadline, got)
	require.Equal(t, canceled.Done(), (&Context{user: canceled, rctx: rctx}).Done())
	require.ErrorIs(t, (&Context{user: canceled, rctx: rctx}).Err(), context.DeadlineExceeded)

	// a context that cannot be canceled leaves it to the RequestCtx, whose Done the server closes as it shuts down
	values := context.WithValue(context.Background(), ctxKey("k"), "v")
	require.Equal(t, rctx.Done(), (&Context{user: values, rctx: rctx}).Done())
	require.NotNil(t, (&Context{user: values, rctx: rctx}).Done())
	require.NoError(t, (&Context{user: values, rctx: rctx}).Err())
	_, ok = (&Context{user: values, rctx: rctx}).Deadline()
	require.False(t, ok)

	require.Nil(t, (&Context{}).Done(), "nothing to answer for: a context that is never done")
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
