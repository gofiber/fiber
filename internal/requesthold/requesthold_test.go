package requesthold

import (
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/ctxcopy"
	"github.com/gofiber/fiber/v3/internal/loggertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// newCtx returns a RequestCtx that holds a plain GET request.
func newCtx() *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/")
	ctx.Request.Header.SetHost("example.com")
	return ctx
}

// streaming flushes, then keeps running until release is closed; started reports that it has flushed.
func streaming(started chan<- struct{}, release <-chan struct{}) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("first")) //nolint:errcheck // nothing to do with a failing write here
		w.(http.Flusher).Flush()        //nolint:errcheck,forcetypeassert // the adaptor's writer flushes
		started <- struct{}{}
		<-release
	})
}

// buffered answers at once.
func buffered(body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }) //nolint:errcheck // see above
}

// requireResetWaits resets the user values of ctx as fasthttp does when it resets the request, which closes the hold
// and waits for the handler, and pins that the reset returns only once release is closed.
func requireResetWaits(t *testing.T, ctx *fasthttp.RequestCtx, release chan struct{}) {
	t.Helper()

	reset := make(chan struct{})
	go func() {
		ctx.ResetUserValues()
		close(reset)
	}()
	select {
	case <-reset:
		t.Fatal("the reset did not wait for the running handler")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	apptest.Recv(t, reset, 10*time.Second, "the reset did not return once the handler had")
}

// Test_NewFastHTTPHandler_HoldsWhileTheHandlerRuns pins that the request stays pending while a flushed handler
// runs, is released by the reset once it returned, and that a handler that answers at once leaves no hold.
func Test_NewFastHTTPHandler_HoldsWhileTheHandlerRuns(t *testing.T) {
	t.Parallel()
	t.Run("buffered", func(t *testing.T) {
		t.Parallel()
		ctx := newCtx()
		NewFastHTTPHandler(buffered("plain"))(ctx)
		require.False(t, Pending(ctx))
		require.Nil(t, ctx.UserValue(holdKey{}))
		require.Equal(t, "plain", string(ctx.Response.Body()))
	})

	t.Run("flushed", func(t *testing.T) {
		t.Parallel()
		ctx := newCtx()
		started, release := make(chan struct{}, 1), make(chan struct{})
		NewFastHTTPHandler(streaming(started, release))(ctx)
		apptest.Recv(t, started, 10*time.Second, "the handler did not flush")
		require.True(t, Pending(ctx))
		requireResetWaits(t, ctx, release)
		require.False(t, Pending(ctx))
	})
}

// Test_NewFastHTTPHandler_Whole pins that a response is held in memory for a middleware that asked for all of it, but one
// that declares to be longer than that middleware can use is streamed as without it.
func Test_NewFastHTTPHandler_Whole(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		whole      Whole
		declares   int
		isStreamed bool
	}{
		"not asked for": {declares: 100 << 10, isStreamed: true},
		"asked for":     {whole: 1 << 20, declares: 100 << 10},
		"too long":      {whole: 1 << 20, declares: 2 << 20, isStreamed: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := newCtx()
			tc.whole.Ask(ctx)
			NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(fasthttp.HeaderContentLength, strconv.Itoa(tc.declares))
				_, _ = w.Write(make([]byte, 100<<10)) //nolint:errcheck // nothing to do with a failing write here
			}))(ctx)
			require.Equal(t, tc.isStreamed, ctx.Response.IsBodyStream())
			ctx.ResetUserValues() // ends the handler
		})
	}
}

// Test_NewFastHTTPHandler_SecondAdapterLeavesTheHold pins that an adapter that finds the hold of an earlier
// adaptation of the same request registered neither removes nor pools it, although it answers with a buffered
// body (which ends the stream of the first): the handler of the earlier one still runs, and the reset has to
// wait for it.
func Test_NewFastHTTPHandler_SecondAdapterLeavesTheHold(t *testing.T) {
	t.Parallel()
	ctx := newCtx()
	started, release := make(chan struct{}, 1), make(chan struct{})
	NewFastHTTPHandler(streaming(started, release))(ctx)
	apptest.Recv(t, started, 10*time.Second, "the first handler did not flush")
	hold := ctx.UserValue(holdKey{})
	require.NotNil(t, hold)

	NewFastHTTPHandler(buffered("second"))(ctx)
	require.False(t, ctx.Response.IsBodyStream(), "the buffered answer should have ended the stream of the first handler")
	require.True(t, Pending(ctx), "the second adapter let go of the hold of the handler that still runs")
	require.Same(t, hold, ctx.UserValue(holdKey{}))
	requireResetWaits(t, ctx, release)
	require.False(t, Pending(ctx))
}

// Test_NewFastHTTPHandler_HijackedHandlerPanics pins that the panic of a handler that hijacked the connection ends with
// the handler. fasthttpadaptor logs a panic it is handed through the RequestCtx once the hold has let go of it, when
// the server may already have reset it and read the next request of another connection into it: that request then
// skipped parsing its target, and was routed as "/".
func Test_NewFastHTTPHandler_HijackedHandlerPanics(t *testing.T) {
	t.Parallel()
	server, client := net.Pipe()
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	var logged atomic.Int32
	ctx := new(fasthttp.RequestCtx)
	ctx.Init2(server, loggertest.PrintfFunc(func(string, ...any) { logged.Add(1) }), false)
	ctx.Request.SetRequestURI("/ws")
	ctx.Request.Header.SetHost("example.com")

	hijacked := make(chan error, 1)
	NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			err = conn.Close()
		}
		hijacked <- err
		panic("after the hijack")
	}))(ctx)
	require.NoError(t, apptest.Recv(t, hijacked, 10*time.Second, "the handler did not hijack"))
	require.True(t, ctx.Hijacked())

	// The server lets go of the RequestCtx once the handler closed the connection: it resets the request, which waits
	// for the hold.
	ctx.ResetUserValues()
	require.Never(t, func() bool { return logged.Load() > 0 }, 100*time.Millisecond, time.Millisecond,
		"fasthttpadaptor logged the panic through the RequestCtx the hold no longer kept")
}

// fasthttpadaptor logs a panic through the RequestCtx, which writes to the URI the Fiber handlers in front may be using.
func Test_NewFastHTTPHandler_FlushedHandlerPanics(t *testing.T) {
	t.Parallel()
	var logged atomic.Int32
	ctx := new(fasthttp.RequestCtx)
	ctx.Init(new(fasthttp.Request), nil, loggertest.PrintfFunc(func(string, ...any) { logged.Add(1) }))
	ctx.Request.SetRequestURI("/stream")
	ctx.Request.Header.SetHost("example.com")

	serve(ctx, func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, http.NewResponseController(w).Flush())
		panic("boom")
	})
	require.Equal(t, "http://example.com/stream", ctx.URI().String())

	_, err := io.ReadAll(ctx.Response.BodyStream()) // ends once the panic was dealt with
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Zero(t, logged.Load())
}

// Test_NewFastHTTPHandler_FlushedHandlerCannotHijack pins that a handler that flushed is refused the connection, with
// http.ErrNotSupported, as fasthttpadaptor's writer refuses it once the server took the response stream over, and has
// its stream cut when it panics after, as one that only flushed has.
func Test_NewFastHTTPHandler_FlushedHandlerCannotHijack(t *testing.T) {
	t.Parallel()
	server, client := net.Pipe()
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	ctx := new(fasthttp.RequestCtx)
	ctx.Init2(server, loggertest.PrintfFunc(func(string, ...any) {}), false)
	ctx.Request.SetRequestURI("/")
	ctx.Request.Header.SetHost("example.com")

	hijack := make(chan error, 1)
	NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write([]byte("first"))
		rc := http.NewResponseController(w)
		if err == nil {
			err = rc.Flush()
		}
		if err == nil {
			_, _, err = rc.Hijack()
		}
		hijack <- err
		panic("after the flush and the refused hijack")
	}))(ctx)
	require.True(t, ctx.Response.IsBodyStream())
	require.ErrorIs(t, apptest.Recv(t, hijack, 10*time.Second, "the handler did not flush"), http.ErrNotSupported)
	require.False(t, ctx.Hijacked())

	body, err := io.ReadAll(ctx.Response.BodyStream())
	require.ErrorIs(t, err, io.ErrUnexpectedEOF, "the stream ended as a whole response")
	require.Equal(t, "first", string(body))
}

// Test_NewFastHTTPHandler_HoldsAcrossHijack pins that the reset of a request whose handler hijacked the connection
// still waits for every handler of the request, although fasthttpadaptor takes the hold off the RequestCtx with the
// connection, and that the hold, which fasthttpadaptor closes once the handler returned, leaves the next response
// alone.
func Test_NewFastHTTPHandler_HoldsAcrossHijack(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		previousStream bool
	}{
		{"plain", false},
		{"after another handler flushed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx := newCtx()
				server, client := net.Pipe()
				defer client.Close() //nolint:errcheck // the handler closes the other end
				ctx.Init2(server, nil, false)
				release := make(chan struct{})
				if tc.previousStream {
					started := make(chan struct{}, 1)
					NewFastHTTPHandler(streaming(started, release))(ctx)
					<-started
				}
				NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					conn, _, err := http.NewResponseController(w).Hijack()
					if err == nil {
						err = conn.Close()
					}
					if err != nil {
						t.Error(err)
					}
					<-release
				}))(ctx)
				synctest.Wait()
				require.True(t, ctx.Hijacked())
				require.True(t, Pending(ctx), "the hijack let go of the hold")
				require.False(t, ctx.Response.IsBodyStream())

				ctx.Response.SetBodyStream(strings.NewReader("second"), 6)
				requireResetWaits(t, ctx, release)
				synctest.Wait()
				require.False(t, Pending(ctx))
				require.True(t, ctx.Response.IsBodyStream())
			})
		})
	}
}

// Test_NewFastHTTPHandler_JoinsHoldAfterHijack pins that a handler adapted after another one hijacked joins the hold
// the reset waits for, while fasthttpadaptor still waits on that hold on the hijacking handler's goroutine (run with
// -race: a WaitGroup there was reused while its Wait had not returned).
func Test_NewFastHTTPHandler_JoinsHoldAfterHijack(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := newCtx()
		server, client := net.Pipe()
		defer client.Close() //nolint:errcheck // the handler closes the other end
		ctx.Init2(server, nil, false)
		started, releaseFirst := make(chan struct{}, 1), make(chan struct{})
		NewFastHTTPHandler(streaming(started, releaseFirst))(ctx)
		<-started
		NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				err = conn.Close()
			}
			if err != nil {
				t.Error(err)
			}
		}))(ctx)
		synctest.Wait() // the hijacking handler's goroutine now waits on the hold for the first one
		close(releaseFirst)

		releaseLast := make(chan struct{})
		NewFastHTTPHandler(streaming(started, releaseLast))(ctx)
		<-started
		require.True(t, Pending(ctx))
		requireResetWaits(t, ctx, releaseLast)
		synctest.Wait()
		require.False(t, Pending(ctx))
	})
}

// Test_NewFastHTTPHandler_HijackThenReturn pins that a handler that returns right after it hijacked leaves the
// response alone: the adaptor closes the hold on its goroutine once the handler returned, when the reset of the
// RequestCtx and the stream of the next request may be under way (run with -race).
func Test_NewFastHTTPHandler_HijackThenReturn(t *testing.T) {
	t.Parallel()
	h := NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			err = conn.Close()
		}
		if err != nil {
			t.Error(err)
		}
	}))
	for range 500 {
		ctx := newCtx()
		server, client := net.Pipe()
		ctx.Init2(server, nil, false)
		h(ctx)
		ctx.ResetUserValues()
		ctx.Response.SetBodyStream(strings.NewReader("second"), 6)
		require.NoError(t, client.Close())
	}
}

// Test_NewFastHTTPHandler_HoldsAcrossHijackAfterFlush pins that a hijack fasthttpadaptor refuses after a flush leaves
// the hold of the handler that streams on the request, whether it is tried at once or once the adaptor returned.
func Test_NewFastHTTPHandler_HoldsAcrossHijackAfterFlush(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		wait bool
	}{
		{"immediately", false},
		{"after the adaptor returned", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := newCtx()
			hijack, release := make(chan struct{}), make(chan struct{})
			result := make(chan error, 1)
			NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				rc := http.NewResponseController(w)
				if err := rc.Flush(); err != nil {
					result <- err
					return
				}
				if tc.wait {
					<-hijack
				}
				_, _, err := rc.Hijack()
				result <- err
				<-release
			}))(ctx)
			close(hijack)
			require.ErrorIs(t, apptest.Recv(t, result, 10*time.Second, "handler did not hijack"), http.ErrNotSupported)
			require.False(t, ctx.Hijacked())
			require.True(t, Pending(ctx))
			requireResetWaits(t, ctx, release)
			require.False(t, Pending(ctx))
		})
	}
}

// A handler adapted for a copy of a request (see fiber.CopyCtx) is not one the request waits for as it ends, so the
// copy does not get the hold.
func Test_Hold_LeftOutOfCopy(t *testing.T) {
	t.Parallel()
	require.True(t, ctxcopy.Omits(new(hold)))
}
