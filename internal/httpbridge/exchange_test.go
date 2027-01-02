package httpbridge

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/apptest"
)

// resetValue is a request value that notes that it was closed, and what its request still held then.
type resetValue struct {
	fctx                          *fasthttp.RequestCtx
	closed, sawResponse, sawState bool
}

func (v *resetValue) Close() error {
	v.closed = true
	v.sawResponse = string(v.fctx.Response.Body()) == "response"
	state := v.fctx.TLSConnectionState()
	v.sawState = state != nil && state.ServerName == "example.com"
	return nil
}

// Test_Exchange_reset pins what is left of a request on the context that goes back to the pool: nothing. Its values
// are closed while its response and its connection are still there, and then its bodies and its headers are let go of. The
// connection, which a handler can have kept, lets go of the request, and still tells the addresses.
func Test_Exchange_reset(t *testing.T) {
	t.Parallel()
	for name, overTLS := range map[string]bool{"plain": false, "over TLS": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x, r := new(Exchange), httptest.NewRequest(http.MethodGet, "/", http.NoBody)
			if overTLS {
				r.TLS = &tls.ConnectionState{ServerName: "example.com"}
			}
			local := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 2), Port: 80}
			x.Begin(httptest.NewRecorder(), r.WithContext(context.WithValue(t.Context(), http.LocalAddrContextKey, local)), new(fasthttp.Server))
			used, conn := x.conn, x.Ctx.Conn()
			x.Ctx.Request.KeepBodyBuffer, x.Ctx.Response.KeepBodyBuffer = true, true // as a Fiber context sets them
			value := &resetValue{fctx: &x.Ctx}
			x.Ctx.SetUserValue("value", value)
			x.Ctx.Request.SetBodyString("request")
			x.Ctx.Request.Header.Set("X-Request", "1")
			x.Ctx.Response.SetBodyString("response")
			x.Ctx.Response.Header.Set("X-Response", "1")

			x.reset()

			require.True(t, value.closed)
			require.True(t, value.sawResponse, "the response was reset before the values of its request were closed")
			require.Equal(t, overTLS, value.sawState)
			require.Nil(t, x.Ctx.UserValue("value"))
			require.Nil(t, x.Ctx.Request.Body(), "it keeps the buffer")
			require.Zero(t, x.Ctx.Request.Header.Len())
			require.Nil(t, x.Ctx.Response.Body(), "it keeps the buffer")
			require.Empty(t, x.Ctx.Response.Header.Peek("X-Response"))
			require.Nil(t, used.request)
			require.Equal(t, r.RemoteAddr, conn.RemoteAddr().String())
			require.Equal(t, local, conn.LocalAddr())
		})
	}
}

// brokenWriter is the ResponseWriter of a client that has left.
type brokenWriter struct{ http.ResponseWriter }

func (brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// Test_Exchange_Release pins that a context goes back to the pool once the body stream of its response has ended, but not
// if the client left before that, or if the response was not sent at all: what produces the stream may go on, and set a
// field of the response as it ends.
func Test_Exchange_Release(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		answer   func(x *Exchange)
		isReused bool
	}{
		"sent": {isReused: true, answer: (*Exchange).Answer},
		"cut short": {answer: func(x *Exchange) {
			x.conn.writer = brokenWriter{x.conn.writer}
			x.Answer()
		}},
		"dropped": {answer: func(x *Exchange) {
			_ = x.Ctx.Conn().Close() //nolint:errcheck // as c.Drop
			require.PanicsWithValue(t, http.ErrAbortHandler, x.Answer)
		}},
		"no answer": {answer: func(*Exchange) {}}, // as after a panic
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			isReused := false
			for range 100 { // the pool may drop what it is given, or have another one
				x, r := Acquire(), httptest.NewRequest(http.MethodGet, "/", http.NoBody)
				x.Begin(httptest.NewRecorder(), r, new(fasthttp.Server))
				x.Ctx.Response.SetBodyStream(strings.NewReader("body"), -1)
				tc.answer(x)
				x.Release(nil)
				isReused = isReused || Acquire() == x
			}
			require.Equal(t, tc.isReused, isReused)
		})
	}
}

// Test_Exchange_Release_Values pins that the values of a request are closed, and with them its temporary files removed, also
// where the context is not used again: after a hijack, and once a handler that a fasthttp.TimeoutHandler gave up on is done.
// They stay open if that one called ctx.TimeoutError, as what it left running can go on for any time. A panic of one as it
// is closed does not end the process.
func Test_Exchange_Release_Values(t *testing.T) {
	t.Parallel()
	gaveUpOn := func(then fasthttp.RequestHandler) fasthttp.RequestHandler {
		return fasthttp.TimeoutHandler(func(ctx *fasthttp.RequestCtx) {
			time.Sleep(50 * time.Millisecond)
			then(ctx)
		}, time.Millisecond, "late")
	}
	for name, tc := range map[string]struct {
		handler fasthttp.RequestHandler
		stay    bool
		left    bool // the client of a server of the app
	}{
		"hijacked and left":  {handler: func(ctx *fasthttp.RequestCtx) { ctx.Hijack(func(net.Conn) {}) }, left: true},
		"hijacked":           {handler: func(ctx *fasthttp.RequestCtx) { ctx.Hijack(func(net.Conn) {}) }},
		"timed out":          {handler: gaveUpOn(func(*fasthttp.RequestCtx) {})},
		"timed out in there": {handler: gaveUpOn(func(ctx *fasthttp.RequestCtx) { ctx.TimeoutError("later") }), stay: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var isClosed atomic.Bool
			x := Acquire()
			w, r := httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", http.NoBody)
			if tc.left {
				left, leave := context.WithCancel(t.Context())
				leave()
				client, conn := net.Pipe()
				t.Cleanup(func() { require.NoError(t, errors.Join(client.Close(), conn.Close())) })
				x.BeginStream(w, r.WithContext(left), conn, new(fasthttp.Server), nil)
			} else {
				x.Begin(w, r, new(fasthttp.Server))
			}
			x.Ctx.SetUserValue("value", apptest.Closer(func() { isClosed.Store(true); panic("in Close") }))
			tc.handler(&x.Ctx)
			x.Release(nil)
			if tc.stay {
				require.Never(t, isClosed.Load, 300*time.Millisecond, 10*time.Millisecond)
				return
			}
			require.Eventually(t, isClosed.Load, 5*time.Second, 5*time.Millisecond)
		})
	}
}
