package httpbridge

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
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
// are closed while its response and the state of its connection are still there, and then its bodies, its headers,
// its addresses and that state are let go of.
func Test_Exchange_reset(t *testing.T) {
	t.Parallel()
	for name, overTLS := range map[string]bool{"plain": false, "over TLS": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x := new(Exchange)
			noop, conn := &x.conn, net.Conn(&x.conn)
			if overTLS {
				noop, conn = &x.tlsConn.noopConn, &x.tlsConn
				x.tlsConn.state.ServerName = "example.com"
				x.tlsConn.state.PeerCertificates = []*x509.Certificate{{}}
			}
			remote := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1234}
			local := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 2), Port: 80}
			noop.reset(remote, local)
			require.Equal(t, local, conn.LocalAddr())
			x.Ctx.Init2(conn, disabledLogger, true)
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
			require.Nil(t, noop.remoteAddr)
			require.Nil(t, noop.localAddr)
			require.Equal(t, &net.TCPAddr{}, conn.LocalAddr(), "without a local address, an empty one")
			require.Equal(t, tls.ConnectionState{}, x.tlsConn.state)
		})
	}
}
