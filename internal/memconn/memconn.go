// Package memconn holds what App.Test and fibertest.Benchmark share to serve a
// net/http request to an app over an in-memory connection: the request as the raw
// bytes the app reads, the TLS state it is served with, and the address and TLS
// wrapper of the connection that carries it.
package memconn

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"

	"github.com/gofiber/utils/v2"
)

// Addr is the address both ends of an in-memory connection report. It is shared,
// so asking for it allocates nothing; nothing may change it.
var Addr net.Addr = &net.TCPAddr{Port: 0, Zone: "", IP: net.IPv4zero}

// Dump gives req what the app is sent it with, a Content-Length for its body, a Host
// and an origin-form request line, and returns it as raw bytes.
func Dump(req *http.Request) ([]byte, error) {
	// Add Content-Length if not provided with body
	if req.Body != http.NoBody && req.Header.Get("Content-Length") == "" {
		// net/http reports a body it cannot size as -1, or as 0 with a body
		if req.Body != nil && req.ContentLength <= 0 {
			body, err := io.ReadAll(req.Body)
			if closeErr := req.Body.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				return nil, fmt.Errorf("failed to read request body: %w", err)
			}
			req.Body = io.NopCloser(bytes.NewReader(body))
			req.ContentLength = int64(len(body))
		}
		req.Header.Add("Content-Length", utils.FormatInt(req.ContentLength))
	}

	// Ensure Host header is present in the dump (required by fasthttp)
	if req.Host == "" {
		if req.URL != nil && req.URL.Host != "" {
			req.Host = req.URL.Host
		} else {
			req.Host = "localhost"
		}
	}

	// Clear RequestURI so DumpRequest writes origin-form request line with
	// Host header instead of absolute-form URI without Host header.
	req.RequestURI = ""

	// Dump raw http request
	dump, err := httputil.DumpRequest(req, true)
	if err != nil {
		return nil, fmt.Errorf("failed to dump request: %w", err)
	}
	return dump, nil
}

// TLSState returns the TLS state req is served with, or nil when req has none.
// httptest.NewRequest sets one for an https target.
func TLSState(req *http.Request) *tls.ConnectionState {
	if req.TLS == nil {
		return nil
	}
	state := *req.TLS
	state.HandshakeComplete = true // a request arrives only after the handshake, whatever a hand-built state says
	return &state
}

// TLSConn is the connection a request with a TLS state is served on; fasthttp
// detects TLS by its Handshake and ConnectionState methods.
type TLSConn struct {
	net.Conn
	State tls.ConnectionState
}

// errNoHandshake keeps fasthttp from passing the connection to a NextProto handler.
var errNoHandshake = errors.New("memconn: the connection has no TLS handshake")

// ConnectionState returns the TLS state of the request being served.
func (c *TLSConn) ConnectionState() tls.ConnectionState { return c.State }

// Handshake fails, so fasthttp serves the dumped request even when the state names a
// negotiated protocol such as h2.
func (*TLSConn) Handshake() error { return errNoHandshake }
