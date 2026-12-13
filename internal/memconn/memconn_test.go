package memconn

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

var errRead = errors.New("read failed")

// failingBody fails to read when readErr is set and to close when closeErr is set.
type failingBody struct {
	readErr  error
	closeErr error
	io.Reader
}

func (b *failingBody) Read(p []byte) (int, error) {
	if b.readErr != nil {
		return 0, b.readErr
	}
	return b.Reader.Read(p) //nolint:wrapcheck // the reader's own end of input
}

func (b *failingBody) Close() error { return b.closeErr }

// Dump gives a request the Content-Length, Host and origin-form request line the app
// reads, and leaves alone what the request already has.
func Test_Dump(t *testing.T) {
	t.Parallel()
	post := func(body io.Reader) *http.Request { return httptest.NewRequest(http.MethodPost, "/p", body) }
	bare := func(u *url.URL) *http.Request {
		return &http.Request{Method: http.MethodGet, URL: u, ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{}, Body: http.NoBody}
	}
	for _, tc := range []struct {
		req  func() *http.Request
		name string
		want string
	}{
		{
			name: "sized body",
			req:  func() *http.Request { return post(strings.NewReader("hello")) },
			want: "POST /p HTTP/1.1\r\nHost: example.com\r\nContent-Length: 5\r\n\r\nhello",
		},
		{
			name: "unsized body",
			req:  func() *http.Request { return post(io.MultiReader(strings.NewReader("hello"))) },
			want: "POST /p HTTP/1.1\r\nHost: example.com\r\nContent-Length: 5\r\n\r\nhello",
		},
		{
			name: "body with a length of 0",
			req: func() *http.Request {
				req := post(http.NoBody)
				req.Body, req.ContentLength = io.NopCloser(strings.NewReader("abc")), 0
				return req
			},
			want: "POST /p HTTP/1.1\r\nHost: example.com\r\nContent-Length: 3\r\n\r\nabc",
		},
		{
			name: "no body",
			req:  func() *http.Request { return httptest.NewRequest(http.MethodGet, "/p", http.NoBody) },
			want: "GET /p HTTP/1.1\r\nHost: example.com\r\n\r\n",
		},
		{
			name: "nil body",
			req: func() *http.Request {
				req := post(http.NoBody)
				req.Body, req.ContentLength = nil, 0
				return req
			},
			want: "POST /p HTTP/1.1\r\nHost: example.com\r\nContent-Length: 0\r\n\r\n",
		},
		{
			name: "length the caller set",
			req: func() *http.Request {
				req := post(strings.NewReader("hello"))
				req.Header.Set("Content-Length", "5")
				return req
			},
			want: "POST /p HTTP/1.1\r\nHost: example.com\r\nContent-Length: 5\r\n\r\nhello",
		},
		{
			name: "host only in the URL",
			req:  func() *http.Request { return bare(&url.URL{Scheme: "http", Host: "example.org", Path: "/u"}) },
			want: "GET /u HTTP/1.1\r\nHost: example.org\r\n\r\n",
		},
		{
			name: "no host",
			req:  func() *http.Request { return bare(&url.URL{Path: "/u"}) },
			want: "GET /u HTTP/1.1\r\nHost: localhost\r\n\r\n",
		},
		{
			name: "no header map",
			req: func() *http.Request {
				return &http.Request{Method: http.MethodGet, URL: &url.URL{Path: "/u"}, ProtoMajor: 1, ProtoMinor: 1}
			},
			want: "GET /u HTTP/1.1\r\nHost: localhost\r\nContent-Length: 0\r\n\r\n",
		},
		{
			name: "chunked body",
			req: func() *http.Request {
				req := post(strings.NewReader("hello"))
				req.TransferEncoding = []string{"chunked"}
				return req
			},
			want: "POST /p HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n",
		},
		{
			name: "absolute request URI",
			req: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "http://example.net/a?b=1", http.NoBody)
				req.RequestURI = "http://example.net/a?b=1"
				return req
			},
			want: "GET /a?b=1 HTTP/1.1\r\nHost: example.net\r\n\r\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dump, err := Dump(tc.req())
			require.NoError(t, err)
			require.Equal(t, tc.want, string(dump))
		})
	}
}

// Dump reports a body it cannot read, size or close.
func Test_Dump_Error(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		body   *failingBody
		name   string
		want   string
		length int64
	}{
		{name: "unsized body fails to read", body: &failingBody{readErr: errRead}, length: -1, want: "failed to read request body"},
		{name: "unsized body fails to close", body: &failingBody{Reader: strings.NewReader("x"), closeErr: errRead}, length: -1, want: "failed to read request body"},
		{name: "sized body fails to read", body: &failingBody{readErr: errRead}, length: 5, want: "failed to dump request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
			req.Body, req.ContentLength = tc.body, tc.length
			_, err := Dump(req)
			require.ErrorIs(t, err, errRead)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

// TLSState is nil for a request without TLS, and otherwise a copy of the request's
// state with the handshake complete.
func Test_TLSState(t *testing.T) {
	t.Parallel()
	require.Nil(t, TLSState(httptest.NewRequest(http.MethodGet, "http://example.com/", http.NoBody)))
	req := httptest.NewRequest(http.MethodGet, "https://example.com/", http.NoBody)
	req.TLS.HandshakeComplete = false
	state := TLSState(req)
	require.NotNil(t, state)
	require.True(t, state.HandshakeComplete)
	require.False(t, req.TLS.HandshakeComplete, "the request's own state")
}

// A TLSConn reports its state, refuses a handshake, and is otherwise the connection it
// wraps.
func Test_TLSConn(t *testing.T) {
	t.Parallel()
	client, server := net.Pipe()
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	conn := &TLSConn{Conn: server, State: tls.ConnectionState{ServerName: "example.com"}}
	require.Equal(t, "example.com", conn.ConnectionState().ServerName)
	require.ErrorIs(t, conn.Handshake(), errNoHandshake)
	require.Equal(t, server.LocalAddr(), conn.LocalAddr())
}

// NewAddr returns 0.0.0.0:0, a new one each time, so a connection that owns one shares
// none of it, its IP included, with another.
func Test_NewAddr(t *testing.T) {
	t.Parallel()
	a, b := NewAddr(), NewAddr()
	require.Equal(t, "0.0.0.0:0", a.String())
	require.NotSame(t, a, b)
	a.Port, a.IP[len(a.IP)-1] = 1, 1
	require.Equal(t, "0.0.0.0:0", b.String())
}
