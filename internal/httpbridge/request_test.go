package httpbridge

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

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

// Test_SetHeader_Length pins that a GET without content has no length unless it declares one, in any spelling: a header map
// that was built by hand can have it in lower case.
func Test_SetHeader_Length(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]int{"X-Other": -2, "Content-Length": 0, "content-length": 0} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x, r := new(Exchange), httptest.NewRequest(http.MethodGet, "/", http.NoBody)
			r.Header = http.Header{name: {"0"}}
			x.Begin(httptest.NewRecorder(), r, new(fasthttp.Server))
			require.True(t, x.SetHeader(r, "/", 0))
			require.Equal(t, want, x.Ctx.Request.Header.ContentLength())
		})
	}
}

// Test_SetHeader_Names pins that the names of a request over HTTP/2 are as the client has sent them, in lower case, if the
// server does not normalize them. fasthttp has its own spelling of the cookies, as over HTTP/1.1.
func Test_SetHeader_Names(t *testing.T) {
	t.Parallel()
	for name, server := range map[string]*fasthttp.Server{"X-In": {}, "x-in": {DisableHeaderNamesNormalizing: true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x, r := new(Exchange), httptest.NewRequest(http.MethodGet, "/", http.NoBody)
			r.Header = http.Header{"X-In": {"1", "2"}, "Cookie": {`a="1"`}}
			x.BeginStream(httptest.NewRecorder(), r, new(answerConn), server, nil)
			require.True(t, x.SetHeader(r, "/", 0))
			require.Equal(t, [][]byte{[]byte("1"), []byte("2")}, x.Ctx.Request.Header.PeekAll(name))
			require.Equal(t, `a="1"`, string(x.Ctx.Request.Header.Peek("Cookie")))
		})
	}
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
