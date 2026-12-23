package unsent

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func Test_Is(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		run  func(*fasthttp.RequestCtx)
		name string
		want bool
	}{
		{name: "untouched", run: func(*fasthttp.RequestCtx) {}},
		{name: "marked", run: Mark, want: true},
		{name: "hijacked with no response", want: true, run: func(ctx *fasthttp.RequestCtx) {
			ctx.HijackSetNoResponse(true)
			ctx.Hijack(func(net.Conn) {})
		}},
		// What the hijack handler writes is not in the response, so a hijack fasthttp answers first counts as well.
		{name: "hijacked after the response", want: true, run: func(ctx *fasthttp.RequestCtx) { ctx.Hijack(func(net.Conn) {}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := &fasthttp.RequestCtx{}
			tc.run(ctx)
			require.Equal(t, tc.want, Is(ctx))
		})
	}
}

func Test_Ended(t *testing.T) {
	t.Parallel()
	ctx := &fasthttp.RequestCtx{}
	require.False(t, Ended(ctx))
	Mark(ctx)
	require.False(t, Ended(ctx), "closed without a response")

	ctx = &fasthttp.RequestCtx{}
	MarkEnded(ctx)
	require.True(t, Ended(ctx))
	require.False(t, Is(ctx), "the response was sent")
	require.False(t, NoFinal(ctx, fasthttp.StatusOK), "the response was sent")
}

func Test_NoFinal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		run  func(*fasthttp.RequestCtx)
		name string
		want bool
	}{
		{name: "untouched", run: func(*fasthttp.RequestCtx) {}},
		{name: "marked", run: Mark, want: true},
		{name: "hijacked with no response", want: true, run: func(ctx *fasthttp.RequestCtx) {
			ctx.HijackSetNoResponse(true)
			ctx.Hijack(func(net.Conn) {})
		}},
		{name: "hijacked after the response", run: func(ctx *fasthttp.RequestCtx) { ctx.Hijack(func(net.Conn) {}) }},
		{name: "hijacked after MarkHijack", want: true, run: func(ctx *fasthttp.RequestCtx) {
			MarkHijack(ctx)
			ctx.HijackSetNoResponse(false)
			ctx.Hijack(func(net.Conn) {})
		}},
		{name: "MarkHijack without a hijack", run: MarkHijack},
		{name: "hijacked after a 101", want: true, run: func(ctx *fasthttp.RequestCtx) {
			ctx.SetStatusCode(fasthttp.StatusSwitchingProtocols)
			ctx.Hijack(func(net.Conn) {})
		}},
		{name: "CONNECT hijacked after a 200", want: true, run: func(ctx *fasthttp.RequestCtx) {
			ctx.Request.Header.SetMethod(fasthttp.MethodConnect)
			ctx.Hijack(func(net.Conn) {})
		}},
		{name: "CONNECT hijacked after a 407", run: func(ctx *fasthttp.RequestCtx) {
			ctx.Request.Header.SetMethod(fasthttp.MethodConnect)
			ctx.SetStatusCode(fasthttp.StatusProxyAuthRequired)
			ctx.Hijack(func(net.Conn) {})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := &fasthttp.RequestCtx{}
			tc.run(ctx)
			require.Equal(t, tc.want, NoFinal(ctx, ctx.Response.StatusCode()))
		})
	}
}
