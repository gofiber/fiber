package httpbridge

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Test_StreamConn_cut_SlowClient pins that a client which takes what is sent, if slowly, keeps its connection past a write
// deadline, and with it its other requests, but not without end. One that takes nothing loses it.
func Test_StreamConn_cut_SlowClient(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		looks        int // before
		takes, isCut bool
	}{
		"takes": {takes: true}, "takes nothing": {isCut: true}, "takes for too long": {takes: true, looks: maxLooks, isCut: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // it opens at once
			require.NoError(t, err)
			defer ln.Close()                                   //nolint:errcheck // the test is over
			client, err := net.Dial("tcp", ln.Addr().String()) //nolint:noctx // as above
			require.NoError(t, err)
			defer client.Close() //nolint:errcheck // the test is over
			server, err := ln.Accept()
			require.NoError(t, err)
			defer server.Close() //nolint:errcheck // cut has done so
			for err == nil {     // until there is room on neither side
				require.NoError(t, server.SetWriteDeadline(time.Now().Add(100*time.Millisecond)))
				_, err = server.Write(make([]byte, 1<<20))
			}

			c := &StreamConn{conn: tls.Server(server, new(tls.Config))}
			c.writer, c.request = httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", http.NoBody)
			c.stall = time.NewTimer(time.Hour) // the test looks itself
			look := func() {
				c.cutAt = time.Now()
				c.cut()
			}
			c.cutLater(time.Now())
			look()
			require.NoError(t, server.SetDeadline(time.Time{}), "cut at the first look")
			c.looks += tc.looks
			for before := unsent(server); tc.takes && unsent(server) == before; {
				_, err = io.CopyN(io.Discard, client, 1<<16)
				require.NoError(t, err)
			}
			look()
			require.Equal(t, tc.isCut, server.SetDeadline(time.Time{}) != nil)
		})
	}
}
