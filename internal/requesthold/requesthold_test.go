package requesthold

import (
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/loggertest"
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
// the handler. fasthttpadaptor logs a panic it is handed through the RequestCtx, which the server takes back once the
// handler closed the connection, and may already have reset and read the next request of another connection into:
// that request then skipped parsing its target, and was routed as "/".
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

	// The server takes the RequestCtx back once the handler closed the connection, and resets the request.
	ctx.ResetUserValues()
	require.Never(t, func() bool { return logged.Load() > 0 }, 100*time.Millisecond, time.Millisecond,
		"fasthttpadaptor logged the panic through the RequestCtx the hold no longer kept")
}

// closeSignal is a body stream or a user value that closes its channel when it is closed.
type closeSignal chan struct{}

func (closeSignal) Read([]byte) (int, error) { return 0, io.EOF }

func (s closeSignal) Close() error {
	close(s)
	return nil
}

// Test_NewFastHTTPHandler_HijackedHandlerLeavesTheResponse pins that the hold of a handler that hijacked the connection
// leaves the response of the RequestCtx alone. fasthttpadaptor takes the io.Closer values off the RequestCtx on a
// hijack, the hold among them, and closes them once the handler returns, when the server may already serve the next
// request of another connection on the RequestCtx: the hold ended the body stream of that request's response.
func Test_NewFastHTTPHandler_HijackedHandlerLeavesTheResponse(t *testing.T) {
	t.Parallel()
	server, client := net.Pipe()
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	ctx := new(fasthttp.RequestCtx)
	ctx.Init2(server, loggertest.PrintfFunc(func(string, ...any) {}), false)
	ctx.Request.SetRequestURI("/ws")
	ctx.Request.Header.SetHost("example.com")
	// Stored before the hold, so closed after it (see first).
	valuesClosed := make(closeSignal)
	ctx.SetUserValue(ctxKey("closer"), valuesClosed)

	hijacked, release := make(chan error, 1), make(chan struct{})
	NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			err = conn.Close()
		}
		hijacked <- err
		<-release
	}))(ctx)
	require.NoError(t, apptest.Recv(t, hijacked, 10*time.Second, "the handler did not hijack"))

	// The handler closed the connection, so the server may serve the next request on the RequestCtx meanwhile.
	next := make(closeSignal)
	ctx.Response.SetBodyStream(next, -1)
	close(release)
	apptest.Recv(t, valuesClosed, 10*time.Second, "the values of the hijacked request were not closed")
	select {
	case <-next:
		t.Fatal("the hold of the hijacked handler ended the stream of the next request's response")
	default:
	}
}

// Test_NewFastHTTPHandler_FlushedHandlerCannotHijack pins that a handler that flushed is refused the connection, with
// http.ErrNotSupported, as fasthttpadaptor's writer refuses it once the server took the response stream over, and has
// its stream cut when it panics after, as one that only flushed has: fasthttpadaptor reads the RequestCtx for the panic
// only while the server has not closed that stream.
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
