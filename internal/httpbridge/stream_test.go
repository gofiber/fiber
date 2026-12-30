package httpbridge

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// Test_StreamConn_Kept pins that a connection which is kept past its request, as by a handler that timed out, reaches
// neither the stream nor a later request.
func Test_StreamConn_Kept(t *testing.T) {
	t.Parallel()
	conn, other := net.Pipe()
	t.Cleanup(func() { require.NoError(t, conn.Close()); require.NoError(t, other.Close()) })
	begin := func(x *Exchange) *StreamConn {
		x.BeginStream(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", http.NoBody), conn, new(fasthttp.Server), nil)
		kept, ok := x.Ctx.Conn().(*StreamConn)
		require.True(t, ok)
		return kept
	}
	x := new(Exchange)
	kept := begin(x)
	require.Equal(t, conn, kept.NetConn())
	require.NoError(t, kept.EarlyHints([][]byte{[]byte(" ")}), "there is no hint to send")

	require.True(t, x.stream.begin(true))
	require.ErrorIs(t, kept.EarlyHints([][]byte{[]byte("</a.css>")}), fasthttp.ErrTimeout)
	require.ErrorIs(t, kept.End(&x.Ctx.Response), net.ErrClosed)
	x.stream.detach()
	require.ErrorIs(t, kept.SetDeadline(time.Now()), net.ErrClosed)
	x.reset()

	begin(x)
	require.NoError(t, kept.Close())
	require.False(t, x.used.dropped(), "the later request was dropped")
}
