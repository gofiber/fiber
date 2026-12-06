package httpbridge

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func Test_resolveRemoteAddr(t *testing.T) {
	t.Parallel()
	// A row expects an error when it names one in expectedErr or errorContains.
	tests := []struct {
		expectedErr   error
		localAddr     any
		name          string
		remoteAddr    string
		errorContains string
	}{
		{name: "valid TCP address with port", remoteAddr: "192.168.1.1:8080"},
		{name: "valid TCP address without port - should add default port 80", remoteAddr: "192.168.1.1"},
		{
			name: "unix socket - should return local addr", remoteAddr: "irrelevant",
			localAddr: &net.UnixAddr{Name: "/tmp/test.sock", Net: "unix"},
		},
		{
			name: "invalid address - should fail", remoteAddr: "[invalid:address:format",
			errorContains: "failed to resolve TCP address:",
		},
		{
			name: "invalid address after adding port - should fail", remoteAddr: "[invalid",
			errorContains: "failed to resolve TCP address after adding port:",
		},
		{name: "empty address - should fail", remoteAddr: "", expectedErr: ErrRemoteAddrEmpty},
		{name: "too long address - should fail", remoteAddr: strings.Repeat("a", 254), expectedErr: ErrRemoteAddrTooLong},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			addr, err := resolveRemoteAddr(tt.remoteAddr, tt.localAddr)

			expectError := tt.expectedErr != nil || tt.errorContains != ""
			if expectError {
				require.Error(t, err)
				if tt.expectedErr != nil {
					require.ErrorIs(t, err, tt.expectedErr)
				}
				if tt.errorContains != "" {
					require.Contains(t, err.Error(), tt.errorContains)
				}
				require.Nil(t, addr)
			} else {
				require.NoError(t, err)
				require.NotNil(t, addr)
			}
		})
	}
}

func Test_isUnixNetwork(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		network  string
		expected bool
	}{
		{"unix", "unix", true},
		{"unixgram", "unixgram", true},
		{"unixpacket", "unixpacket", true},
		{"tcp", "tcp", false},
		{"tcp4", "tcp4", false},
		{"tcp6", "tcp6", false},
		{"udp", "udp", false},
		{"empty", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := isUnixNetwork(tt.network)
			require.Equal(t, tt.expected, result)
		})
	}
}

// Test_ResolveRemoteAddr_FastPathEquivalence pins the ip:port fast path to
// net.ResolveTCPAddr: for every literal form the fast path accepts, both
// must produce the same address, and inputs the fast path rejects must
// still resolve identically through the fallback.
func Test_ResolveRemoteAddr_FastPathEquivalence(t *testing.T) {
	t.Parallel()
	addrs := []string{
		"1.2.3.4:6789",
		"127.0.0.1:80",
		"255.255.255.255:65535",
		"[::1]:8080",
		"[2001:db8::1]:443",
		"[::ffff:1.2.3.4]:80",
		"[fe80::1%eth0]:80",
		"1.2.3.4:0",
	}
	for _, addr := range addrs {
		got, err := resolveRemoteAddr(addr, nil)
		require.NoError(t, err, "resolveRemoteAddr(%q)", addr)
		want, err := net.ResolveTCPAddr("tcp", addr)
		require.NoError(t, err, "ResolveTCPAddr(%q)", addr)
		gotTCP, ok := got.(*net.TCPAddr)
		require.True(t, ok, "resolveRemoteAddr(%q) type", addr)
		require.True(t, want.IP.Equal(gotTCP.IP), "IP for %q: got %v want %v", addr, gotTCP.IP, want.IP)
		require.Equal(t, want.Port, gotTCP.Port, "port for %q", addr)
		require.Equal(t, want.Zone, gotTCP.Zone, "zone for %q", addr)
		require.Equal(t, want.String(), gotTCP.String(), "String() for %q", addr)
	}

	// Rejected by the fast path, resolved by the fallback: identical results.
	fallbackAddrs := []string{
		"localhost:80",   // hostname
		"1.2.3.4:0080",   // leading-zero port (fast path parses digits only, both accept)
		"1.2.3.4",        // missing port -> :80 default via fallback
		"01.2.3.4:80",    // leading-zero octet (rejected by ParseIPv4, accepted by resolver)
		"1.2.3.4:99999",  // port out of range -> error from both? fallback errors
		"1.2.3.4:",       // empty port -> fast path rejects, resolver yields port 0
		"1.2.3.4:123456", // six digits -> fast path length guard, resolver errors
		"1.2.3.4:8a",     // non-digit port -> fast path rejects, resolver service lookup fails
	}
	for _, addr := range fallbackAddrs {
		got, gotErr := resolveRemoteAddr(addr, nil)
		want, wantErr := net.ResolveTCPAddr("tcp", addr)
		if addr == "1.2.3.4" {
			// resolveRemoteAddr appends :80 for missing ports; ResolveTCPAddr errors.
			require.NoError(t, gotErr)
			require.Equal(t, "1.2.3.4:80", got.String())
			continue
		}
		if wantErr != nil {
			require.Error(t, gotErr, "addr %q", addr)
			continue
		}
		require.NoError(t, gotErr, "addr %q", addr)
		require.Equal(t, want.String(), got.String(), "String() for %q", addr)
	}
}

func Test_copyResponseHeaders(t *testing.T) {
	t.Parallel()
	t.Run("packs keys and values without losing any", func(t *testing.T) {
		t.Parallel()
		var src fasthttp.ResponseHeader
		src.SetContentType("text/plain")
		src.Set("X-One", "1")
		src.Add("X-Multi", "a")
		src.Add("X-Multi", "b")
		src.SetCookie(&fasthttp.Cookie{})

		dst := make(http.Header)
		copyResponseHeaders(dst, &src)

		require.Equal(t, []string{"text/plain"}, dst["Content-Type"])
		require.Equal(t, []string{"1"}, dst["X-One"])
		require.Equal(t, []string{"a", "b"}, dst["X-Multi"])
	})

	t.Run("keys are canonicalized like Header.Add", func(t *testing.T) {
		t.Parallel()
		var src fasthttp.ResponseHeader
		src.DisableNormalizing()
		src.Set("x-lower-case", "value")

		dst := make(http.Header)
		copyResponseHeaders(dst, &src)

		require.Equal(t, "value", dst.Get("X-Lower-Case"))
	})

	t.Run("appends to values already present on the destination", func(t *testing.T) {
		t.Parallel()
		var src fasthttp.ResponseHeader
		src.Set("X-One", "from-fasthttp")

		dst := make(http.Header)
		dst.Add("X-One", "preexisting")
		copyResponseHeaders(dst, &src)

		require.Equal(t, []string{"preexisting", "from-fasthttp"}, dst["X-One"])
	})

	t.Run("entries sharing a backing array stay independent", func(t *testing.T) {
		t.Parallel()
		var src fasthttp.ResponseHeader
		src.Set("X-One", "1")
		src.Set("X-Two", "2")
		src.Set("X-Three", "3")

		dst := make(http.Header)
		copyResponseHeaders(dst, &src)

		// Growing one entry must not overwrite the neighboring entries even
		// though they were carved out of a single []string allocation.
		dst.Add("X-One", "extra")

		require.Equal(t, []string{"1", "extra"}, dst["X-One"])
		require.Equal(t, []string{"2"}, dst["X-Two"])
		require.Equal(t, []string{"3"}, dst["X-Three"])
	})

	t.Run("empty header set leaves the destination untouched", func(t *testing.T) {
		t.Parallel()
		var src fasthttp.ResponseHeader
		src.SetNoDefaultContentType(true)

		dst := make(http.Header)
		copyResponseHeaders(dst, &src)

		require.Empty(t, dst)
	})

	t.Run("values do not alias the pooled scratch buffer", func(t *testing.T) {
		t.Parallel()
		var first fasthttp.ResponseHeader
		first.SetNoDefaultContentType(true)
		first.Set("X-Value", strings.Repeat("a", 64))

		dst := make(http.Header)
		copyResponseHeaders(dst, &first)

		// A second copy reuses the pooled staging buffer; the strings handed
		// to the first destination must not change underneath it.
		var second fasthttp.ResponseHeader
		second.SetNoDefaultContentType(true)
		second.Set("X-Value", strings.Repeat("b", 64))
		copyResponseHeaders(make(http.Header), &second)

		require.Equal(t, strings.Repeat("a", 64), dst.Get("X-Value"))
	})
}

// Test_resolveRemoteAddr_FastPath covers what the ip:port fast path builds beyond the address itself,
// which Test_ResolveRemoteAddr_FastPathEquivalence pins.
func Test_resolveRemoteAddr_FastPath(t *testing.T) {
	t.Parallel()
	t.Run("ipv6 keeps the zone", func(t *testing.T) {
		t.Parallel()
		addr, err := resolveRemoteAddr("[fe80::1%eth0]:6789", nil)
		require.NoError(t, err)

		tcpAddr, ok := addr.(*net.TCPAddr)
		require.True(t, ok)
		require.Equal(t, "eth0", tcpAddr.Zone)
		require.Equal(t, 6789, tcpAddr.Port)
		require.Equal(t, net.ParseIP("fe80::1"), tcpAddr.IP)
	})

	t.Run("each call returns an independent address", func(t *testing.T) {
		t.Parallel()
		first, err := resolveRemoteAddr("1.2.3.4:1111", nil)
		require.NoError(t, err)
		second, err := resolveRemoteAddr("5.6.7.8:2222", nil)
		require.NoError(t, err)

		// Callers may hold on to a remote address past the request that
		// produced it, so resolving another one must not disturb it.
		require.NotSame(t, first, second)
		require.Equal(t, "1.2.3.4:1111", first.String())
		require.Equal(t, "5.6.7.8:2222", second.String())
	})

	t.Run("the IP slice cannot be appended into its backing buffer", func(t *testing.T) {
		t.Parallel()
		addr, err := resolveRemoteAddr("1.2.3.4:6789", nil)
		require.NoError(t, err)

		tcpAddr, ok := addr.(*net.TCPAddr)
		require.True(t, ok)
		require.Equal(t, len(tcpAddr.IP), cap(tcpAddr.IP))

		grown := append(tcpAddr.IP, 9) //nolint:gocritic // deliberately appending to a copy
		require.Equal(t, net.IP{1, 2, 3, 4}, tcpAddr.IP)
		require.Len(t, grown, net.IPv4len+1)
	})
}

// Test_appendReceived pins the block appendReceived builds: a line for each value of the field, and none for a field
// one of whose values holds a CR or an LF, wherever it is in the value, since such a line would not read back as stored.
func Test_appendReceived(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 70)
	for name, tc := range map[string]struct {
		want string
		vals []string
	}{
		"no value":                {},
		"one value":               {vals: []string{"a"}, want: "X-A: a\r\n"},
		"an empty value":          {vals: []string{""}, want: "X-A: \r\n"},
		"two values":              {vals: []string{"a", "b"}, want: "X-A: a\r\nX-A: b\r\n"},
		"a long value":            {vals: []string{long}, want: "X-A: " + long + "\r\n"},
		"an LF":                   {vals: []string{"a\nb"}},
		"a CR":                    {vals: []string{"a\rb"}},
		"an LF first":             {vals: []string{"\na"}},
		"a CR last":               {vals: []string{"a\r"}},
		"an LF far into a value":  {vals: []string{long + "\n" + long}},
		"a CR far into a value":   {vals: []string{long + "\r" + long}},
		"a CR in the last value":  {vals: []string{"a", "b", "c\r"}},
		"an LF in the first of 2": {vals: []string{"a\n", "b"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, "Host: x\r\n"+tc.want, string(appendReceived([]byte("Host: x\r\n"), "X-A", tc.vals)))
		})
	}
}

// strictReader is a request body that fails its test when Read is handed an empty slice, which a reader may answer
// with no bytes and no error for good. It counts the bytes it gave out.
type strictReader struct {
	t    *testing.T
	r    io.Reader
	read int
}

func (s *strictReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		s.t.Error("Read was handed an empty slice")
		return 0, io.ErrNoProgress
	}
	n, err := s.r.Read(p)
	s.read += n
	return n, err //nolint:wrapcheck // the reader's own error is what the test compares
}

// stallingReader answers every other Read with no bytes and no error, as a reader may.
type stallingReader struct {
	r     io.Reader
	stall bool
}

func (s *stallingReader) Read(p []byte) (int, error) {
	if s.stall = !s.stall; s.stall {
		return 0, nil
	}
	return s.r.Read(p) //nolint:wrapcheck // the reader's own error is what the test compares
}

// Test_readDeclared pins how a body that declares its length is read: whole, whatever the length it declared and
// however its reader hands it out, into a buffer of the declared length that grows with the bytes that arrive, and
// no further than the limit.
func Test_readDeclared(t *testing.T) {
	t.Parallel()
	const mib = 1 << 20
	errBroken := errors.New("broken")
	errWrappedEOF := fmt.Errorf("cut off: %w", io.EOF)
	plain := func(r io.Reader) io.Reader { return r }
	failing := func(err error) func(io.Reader) io.Reader {
		return func(io.Reader) io.Reader { return iotest.ErrReader(err) }
	}
	for name, tc := range map[string]struct {
		wrap     func(io.Reader) io.Reader // how the reader hands the body out, plain when nil
		wantErr  error
		pooled   []byte // the buffer the request's body holds before
		size     int    // of the body
		declared int64
		limit    int64 // the most to read: the body limit and a byte, 2 MiB when 0
		wantRead int   // bytes read, size when 0
		wantCap  int   // capacity of the buffer after, not checked when 0
	}{
		"as declared":                    {size: 10, declared: 10, wantCap: 10},
		"as declared, a byte at a time":  {size: 300, declared: 300, wrap: iotest.OneByteReader, wantCap: 300},
		"as declared, by halves":         {size: 300, declared: 300, wrap: iotest.HalfReader, wantCap: 300},
		"as declared, end with the data": {size: 300, declared: 300, wrap: iotest.DataErrReader, wantCap: 300},
		"as declared, with empty reads": {
			size: 300, declared: 300, wantCap: 300,
			wrap: func(r io.Reader) io.Reader { return &stallingReader{r: r} },
		},
		"as declared, past the copy buffer": {size: bufferSize + 1, declared: bufferSize + 1, wantCap: bufferSize + 1},
		"as declared, a megabyte and a bit": {size: mib + 3, declared: mib + 3, wantCap: mib + 3},
		"as declared, in a larger buffer":   {size: 100, declared: 100, pooled: make([]byte, 0, 4096), wantCap: 4096},
		"as declared, in a used buffer": {
			size: 100, declared: 100, pooled: bytes.Repeat([]byte("old"), 100)[:300:300], wantCap: 300,
		},
		"as declared, in a smaller buffer":   {size: 100, declared: 100, pooled: make([]byte, 0, 99), wantCap: 100},
		"as declared, in a buffer that fits": {size: 100, declared: 100, pooled: make([]byte, 0, 100), wantCap: 100},
		// The declared length is not allocated before the bytes are there.
		"shorter than declared": {size: 10, declared: mib, wantCap: bufferSize},
		"far shorter than declared": {
			size: 3 * bufferSize, declared: 64 * mib, limit: 65 * mib, wantCap: 4 * bufferSize,
		},
		"empty":                       {size: 0, declared: 100, wantCap: 100},
		"longer than declared":        {size: 100, declared: 10, wantCap: minBodyGrowth},
		"far longer than declared":    {size: mib, declared: 1},
		"a byte longer than declared": {size: 4097, declared: 4096, wantCap: 8192},
		// The body limit holds whatever was declared, and no byte past the one that tells is taken.
		"at the limit":   {size: 60, declared: 60, limit: 61, wantCap: 60},
		"over the limit": {size: 100, declared: 50, limit: 61, wantRead: 61},
		"over the limit, a byte at a time": {
			size: 100, declared: 50, limit: 61, wantRead: 61, wrap: iotest.OneByteReader,
		},
		"over the limit in a larger buffer": {
			size: 100, declared: 50, limit: 61, wantRead: 61, pooled: make([]byte, 0, 4096),
		},
		"over the limit, as declared at first": {size: 100, declared: 60, limit: 61, wantRead: 61},
		"over the limit past the copy buffer": {
			size: 3 * bufferSize, declared: bufferSize, limit: 2*bufferSize + 1, wantRead: 2*bufferSize + 1,
		},
		"no limit": {size: 100, declared: 100, limit: math.MaxInt64, wantCap: 100},
		// Only io.EOF itself ends a body, as for io.Copy: any other error, one that wraps it too, fails the read.
		"a reader that fails": {
			size: 100, declared: 100, wrap: iotest.TimeoutReader, wantErr: iotest.ErrTimeout, wantRead: -1,
		},
		"a reader that fails at once": {
			size: 100, declared: 100, wrap: failing(errBroken), wantErr: errBroken, wantRead: -1,
		},
		"a body that is cut short": {
			size: 100, declared: 100, wrap: failing(io.ErrUnexpectedEOF), wantErr: io.ErrUnexpectedEOF, wantRead: -1,
		},
		"a reader that ends with a wrapped EOF": {
			size: 100, declared: 100, wrap: failing(errWrappedEOF), wantErr: errWrappedEOF, wantRead: -1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			body := make([]byte, tc.size)
			for i := range body {
				body[i] = byte('a' + i%26)
			}
			if tc.wrap == nil {
				tc.wrap = plain
			}
			if tc.limit == 0 {
				tc.limit = 2*mib + 1
			}
			src := &strictReader{t: t, r: tc.wrap(bytes.NewReader(body))}
			var req fasthttp.Request
			req.SwapBody(tc.pooled)
			var probe [1]byte

			n, err := readDeclared(&req, src, probe[:], tc.declared, tc.limit)

			require.ErrorIs(t, err, tc.wantErr)
			got := req.Body()
			require.Len(t, got, int(n), "the body the request holds is what was read")
			require.Len(t, got, src.read, "every byte taken from the reader is in the body")
			require.Equal(t, body[:len(got)], got)
			switch {
			case tc.wantRead < 0: // as far as the reader got
			case tc.wantRead > 0:
				require.Len(t, got, tc.wantRead)
			default:
				require.Len(t, got, tc.size)
			}
			if tc.wantCap > 0 {
				require.Equal(t, tc.wantCap, cap(got))
			}
		})
	}
}

// Test_growBody pins how the buffer of a declared body grows: by doubling, to the declared length exactly when that
// is within reach, past it by doubling again for a body longer than declared, and never past the limit.
func Test_growBody(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ size, declared, limit, want int64 }{
		"doubles toward the declared length":    {size: 32 << 10, declared: 1 << 20, limit: 4 << 20, want: 64 << 10},
		"stops at the declared length":          {size: 512 << 10, declared: 600_000, limit: 4 << 20, want: 600_000},
		"doubles past the declared length":      {size: 600_000, declared: 600_000, limit: 4 << 20, want: 1_200_000},
		"stops at the limit":                    {size: 1000, declared: 5000, limit: 1500, want: 1500},
		"stops at the limit past the declared":  {size: 1000, declared: 1000, limit: 1001, want: 1001},
		"grows a small buffer by a useful size": {size: 2, declared: 2, limit: 4 << 20, want: minBodyGrowth},
		"grows an empty buffer":                 {size: 0, declared: 0, limit: 4 << 20, want: minBodyGrowth},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			buf := bytes.Repeat([]byte("x"), int(tc.size))
			grown := growBody(buf, tc.declared, tc.limit)
			require.Equal(t, buf, grown)
			require.Equal(t, int(tc.want), cap(grown))
		})
	}
}

// Benchmark_readDeclared reads a body that declares its length into a request: "grown" into one that holds no buffer,
// so the buffer grows to the declared length, and "pooled" into the buffer the request before left. Serve reads into
// either, depending on the sizes fasthttp's pool of body buffers has seen, so a benchmark through it measures both.
func Benchmark_readDeclared(b *testing.B) {
	for _, size := range []int{64 << 10, 1 << 20} {
		for _, mode := range []string{"grown", "pooled"} {
			b.Run(strconv.Itoa(size>>10)+"KiB/"+mode, func(b *testing.B) {
				payload := make([]byte, size)
				body := bytes.NewReader(payload)
				var (
					req   fasthttp.Request
					probe [1]byte
				)
				b.SetBytes(int64(size))
				b.ReportAllocs()
				for b.Loop() {
					body.Reset(payload)
					if mode == "grown" {
						req.SwapBody(nil)
					}
					n, err := readDeclared(&req, body, probe[:], int64(size), int64(size)+1)
					if err != nil || n != int64(size) {
						b.Fatalf("read %d bytes: %v", n, err)
					}
				}
			})
		}
	}
}

// closedValue is a request value that notes that it was closed, and what its request still held then.
type closedValue struct {
	fctx                 *fasthttp.RequestCtx
	ctx                  func() context.Context
	closed, sawResponse  bool
	sawContext, sawState bool
}

func (v *closedValue) Close() error {
	v.closed = true
	v.sawResponse = string(v.fctx.Response.Body()) == "response"
	v.sawContext = v.ctx() != nil
	state := v.fctx.TLSConnectionState()
	v.sawState = state != nil && state.ServerName == "example.com"
	return nil
}

// Test_pooledCtx_reset pins what is left of a request on the context that goes back to the pool: nothing. Its values
// are closed, while its response, its context and the state of its connection are still there, and then its bodies,
// its headers, its context, its addresses and that state are let go of.
func Test_pooledCtx_reset(t *testing.T) {
	t.Parallel()
	for name, overTLS := range map[string]bool{"plain": false, "over TLS": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := new(pooledCtx)
			noop, conn := &p.conn, net.Conn(&p.conn)
			if overTLS {
				noop, conn = &p.tlsConn.noopConn, &p.tlsConn
				p.tlsConn.state.ServerName = "example.com"
				p.tlsConn.state.PeerCertificates = []*x509.Certificate{{}}
			}
			remote := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1234}
			local := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 2), Port: 80}
			noop.reset(context.Background(), remote, local)
			require.Equal(t, local, conn.LocalAddr())
			p.fctx.Init2(conn, disabledLogger, true)
			value := &closedValue{fctx: &p.fctx, ctx: func() context.Context { return RequestContext(&p.fctx) }}
			p.fctx.SetUserValue("value", value)
			p.fctx.Request.SetBodyString("request")
			p.fctx.Request.Header.Set("X-Request", "1")
			p.fctx.Response.SetBodyString("response")
			p.fctx.Response.Header.Set("X-Response", "1")

			p.reset()

			require.True(t, value.closed)
			require.True(t, value.sawResponse, "the response was reset before the values of its request were closed")
			require.True(t, value.sawContext, "the context was let go of before the values of its request were closed")
			require.Equal(t, overTLS, value.sawState)
			require.Nil(t, p.fctx.UserValue("value"))
			require.Empty(t, p.fctx.Request.Body())
			require.Zero(t, p.fctx.Request.Header.Len())
			require.Empty(t, p.fctx.Response.Body())
			require.Empty(t, p.fctx.Response.Header.Peek("X-Response"))
			require.Nil(t, RequestContext(&p.fctx))
			require.Nil(t, noop.remoteAddr)
			require.Nil(t, noop.localAddr)
			require.Equal(t, &net.TCPAddr{}, conn.LocalAddr(), "without a local address, an empty one")
			require.Equal(t, tls.ConnectionState{}, p.tlsConn.state)
		})
	}
}

// Test_copyResponseTrailers pins what the bridge hands net/http of the trailer fields of a response: each under
// http.TrailerPrefix with its values, none for a field that was announced and never set, no header field, and in
// strings of their own, since net/http writes them once the handler has returned and the response was reset.
func Test_copyResponseTrailers(t *testing.T) {
	t.Parallel()
	var src fasthttp.ResponseHeader
	require.NoError(t, src.SetTrailer("X-One, X-Two, X-Unset"))
	src.Add("X-One", "1a")
	src.Add("X-One", "1b")
	src.Set("X-Two", "2")
	src.Set("X-Header", "h")
	want := http.Header{http.TrailerPrefix + "X-One": {"1a", "1b"}, http.TrailerPrefix + "X-Two": {"2"}}

	dst := http.Header{}
	copyResponseTrailers(dst, &src)
	require.Equal(t, want, dst)

	// What the next response writes into the buffers of this one is not in what was handed on.
	src.Set("X-One", "zz")
	src.Set("X-Two", "9")
	src.Reset()
	require.Equal(t, want, dst, "the values handed on are those of the response's buffers")

	copyResponseTrailers(dst, &fasthttp.ResponseHeader{})
	require.Equal(t, want, dst, "a response without trailer fields changes nothing")
}

func Test_TLSNoopConn_HandshakeIsNoop(t *testing.T) {
	t.Parallel()
	conn := &tlsNoopConn{state: tls.ConnectionState{ServerName: "example.com"}}
	require.NoError(t, conn.Handshake())
	require.Equal(t, "example.com", conn.ConnectionState().ServerName)
}

// Test_requestTarget pins the request line requestTarget reads for each
// shape net/http hands the adaptor: no URL, a URL with a path, and the
// authority form of CONNECT, where the target is URL.Opaque, else the Host
// header, else the URL's host, as net/http writes such a request.
func Test_requestTarget(t *testing.T) {
	t.Parallel()
	connect := func(u *url.URL, host string) *http.Request {
		return &http.Request{Method: http.MethodConnect, URL: u, Host: host}
	}

	require.Empty(t, requestTarget(&http.Request{Method: http.MethodGet}))
	require.Equal(t, "/a/b?x=1", requestTarget(&http.Request{Method: http.MethodGet, URL: &url.URL{Path: "/a/b", RawQuery: "x=1"}}))
	require.Equal(t, "/users?x=1", requestTarget(&http.Request{Method: http.MethodGet, URL: &url.URL{Path: "users", RawQuery: "x=1"}}))
	require.Equal(t, "*", requestTarget(&http.Request{Method: http.MethodOptions, URL: &url.URL{Path: "*"}}))
	require.Equal(t, "/rpc", requestTarget(connect(&url.URL{Path: "/rpc"}, "backend.internal:443")))
	require.Equal(t, "backend.internal:443", requestTarget(connect(&url.URL{Host: "backend.internal:443"}, "backend.internal:443")))
	require.Equal(t, "other.internal:8443", requestTarget(connect(&url.URL{Host: "backend.internal:443"}, "other.internal:8443")))
	require.Equal(t, "backend.internal:443", requestTarget(connect(&url.URL{Host: "backend.internal:443"}, "")))
	require.Equal(t, "opaque.internal:443", requestTarget(connect(&url.URL{Opaque: "opaque.internal:443", Host: "backend.internal:443"}, "backend.internal:443")))
}
