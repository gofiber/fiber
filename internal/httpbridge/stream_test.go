package httpbridge

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/apptest"
)

// beginStream begins a request over HTTP/2 on x, and returns what the response is written to.
func beginStream(t *testing.T, x *Exchange) *httptest.ResponseRecorder {
	t.Helper()
	conn, other := net.Pipe()
	t.Cleanup(func() { require.NoError(t, conn.Close()); require.NoError(t, other.Close()) })
	w := httptest.NewRecorder()
	x.BeginStream(w, httptest.NewRequest(http.MethodGet, "/", http.NoBody), conn, new(fasthttp.Server), nil)
	return w
}

// Test_Answer_ConnectionFields pins that a response over HTTP/2 has no field about the connection, however it is spelled.
// Go's client drops them, but others take the response for malformed.
func Test_Answer_ConnectionFields(t *testing.T) {
	t.Parallel()
	x := new(Exchange)
	w := beginStream(t, x)
	x.Ctx.Response.Header.DisableNormalizing()
	for _, name := range []string{"connection", "Keep-Alive", "keep-alive", "proxy-connection", "UPGRADE", "x-other"} {
		x.Ctx.Response.Header.Set(name, "close")
	}
	x.Answer(w, x.stream.request)
	require.Equal(t, http.Header{"Content-Length": {"0"}, "X-Other": {"close"}}, w.Header())
}

// Test_Answer_LateEnd pins that a handler that timed out can call End while the response is sent.
func Test_Answer_LateEnd(t *testing.T) {
	t.Parallel()
	for range 50 { // either comes first
		x, ended := new(Exchange), make(chan error, 1)
		w, late := beginStream(t, x), x.stream
		go func() {
			_, err := late.End(new(fasthttp.Response))
			ended <- err
		}()
		x.Answer(w, late.request)
		late.detach()
		if err := apptest.Recv(t, ended, 5*time.Second, "End did not return"); err != nil {
			require.ErrorIs(t, err, net.ErrClosed)
		}
	}
}

// Test_StreamConn_Kept pins that a connection which is kept past its request, as by a handler that timed out, reaches
// neither the stream nor a later request.
func Test_StreamConn_Kept(t *testing.T) {
	t.Parallel()
	x := new(Exchange)
	w := beginStream(t, x)
	kept := x.stream
	require.Equal(t, kept.conn, kept.NetConn())
	require.NoError(t, kept.EarlyHints([][]byte{[]byte(" ")}), "there is no hint to send")

	x.Answer(w, kept.request)
	require.ErrorIs(t, kept.EarlyHints([][]byte{[]byte("</a.css>")}), fasthttp.ErrTimeout)
	isSent, err := kept.End(&x.Ctx.Response)
	require.ErrorIs(t, err, net.ErrClosed)
	require.False(t, isSent)
	kept.detach()
	require.ErrorIs(t, kept.SetDeadline(time.Now()), net.ErrClosed)
	x.reset()

	beginStream(t, x)
	require.NoError(t, kept.Close())
	require.False(t, x.used.dropped(), "the later request was dropped")
}
