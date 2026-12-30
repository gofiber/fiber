package sizedstream

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/gofiber/fiber/v3/internal/ctxcopy"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func Test_Read(t *testing.T) {
	t.Parallel()
	reset := errors.New("connection reset")
	for name, tc := range map[string]struct {
		wantErr  error // what a reader that does not know the length gets at the end
		stream   func() io.Reader
		body     string
		declared int
		complete bool
		cut      bool
	}{
		"exact":  {stream: func() io.Reader { return strings.NewReader("hello") }, declared: 5, complete: true, body: "hello"},
		"empty":  {stream: func() io.Reader { return strings.NewReader("") }, complete: true},
		"short":  {stream: func() io.Reader { return strings.NewReader("hel") }, declared: 5, wantErr: io.ErrUnexpectedEOF, cut: true},
		"longer": {stream: func() io.Reader { return strings.NewReader("hello, world") }, declared: 5, wantErr: errTooLong, cut: true},
		"failed": {
			stream:   func() io.Reader { return io.MultiReader(strings.NewReader("hel"), iotest.ErrReader(reset)) },
			declared: 5, wantErr: reset, cut: true,
		},
		"failed at the end": {
			stream:   func() io.Reader { return io.MultiReader(strings.NewReader("hello"), iotest.ErrReader(reset)) },
			declared: 5,
		},
	} {
		for kind, stream := range map[string]func() io.Reader{
			"written":  tc.stream,
			"read":     func() io.Reader { return struct{ io.Reader }{tc.stream()} },
			"one byte": func() io.Reader { return iotest.OneByteReader(tc.stream()) },
		} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				t.Parallel()
				var ctx fasthttp.RequestCtx
				resp := &ctx.Response
				resp.SetBodyStream(stream(), tc.declared)
				require.Equal(t, tc.complete, Read(&ctx, tc.declared))
				if tc.complete {
					require.False(t, resp.IsBodyStream())
					require.Equal(t, tc.body, string(resp.Body()))
					return
				}

				// Still a stream of the declared length, never the read error as a whole body.
				require.True(t, resp.IsBodyStream())
				require.Equal(t, tc.declared, resp.Header.ContentLength())
				var wire strings.Builder
				err := resp.Write(bufio.NewWriter(&wire))
				require.Equal(t, tc.cut, err != nil)
				require.NotContains(t, wire.String(), reset.Error())

				resp.SetBodyStream(stream(), tc.declared)
				require.False(t, Read(&ctx, tc.declared))
				require.ErrorIs(t, resp.BodyWriteTo(io.Discard), tc.wantErr)
			})
		}
	}
}

func Test_Read_DoesNotDrainALongerStream(t *testing.T) {
	t.Parallel()
	// No WriteTo, so the stream is pulled through a copy buffer rather than written whole.
	stream := strings.NewReader(strings.Repeat("x", 1<<20))
	var ctx fasthttp.RequestCtx
	ctx.SetBodyStream(struct{ io.Reader }{stream}, 10)
	require.False(t, Read(&ctx, 10))
	require.Greater(t, stream.Len(), 1<<20-64<<10)
}

// readOne is Read for a request that ends with it, which gives the buffer it holds back.
func readOne(ctx *fasthttp.RequestCtx, n int) bool {
	defer ctx.ResetUserValues()
	return Read(ctx, n)
}

// Sequential: testing.AllocsPerRun panics during a parallel test. The fewest of many single runs,
// since under -race sync.Pool drops a quarter of what it is handed.
func Test_Read_DoesNotAllocate(t *testing.T) {
	stream := strings.NewReader("")
	var ctx fasthttp.RequestCtx
	fewest := math.MaxFloat64
	for range 200 {
		fewest = min(fewest, testing.AllocsPerRun(1, func() {
			stream.Reset("hello")
			ctx.SetBodyStream(stream, 5)
			readOne(&ctx, 5)
		}))
	}
	require.Zero(t, fewest)
	require.Equal(t, "hello", string(ctx.Response.Body()))
}

// Sequential, as above. Growing by append left about 6x the body as garbage on every read of a
// chunked stream, and a buffer past 1 MiB was never pooled.
func Test_Read_ChunkedStreamDoesNotAllocate(t *testing.T) {
	for _, size := range []int{900 << 10, 4 << 20} {
		body := bytes.Repeat([]byte("x"), size)
		src := bytes.NewReader(nil)
		var stream io.Reader = struct{ io.Reader }{src} // no WriteTo, so it arrives in chunks
		var ctx fasthttp.RequestCtx
		ctx.Response.KeepBodyBuffer = true // as a server without ReduceMemoryUsage, so the shared body pool never sees it
		fewest := math.MaxFloat64
		for range 50 {
			fewest = min(fewest, testing.AllocsPerRun(1, func() {
				src.Reset(body)
				ctx.SetBodyStream(stream, size)
				readOne(&ctx, size)
			}))
		}
		require.Zero(t, fewest, size)
		require.Equal(t, body, ctx.Response.Body())
	}
}

// Sequential, as above, and it counts the whole process's bytes. Once fasthttp's body pool has settled on
// 1000-byte bodies, as on a server of small files, a body of exactly a size class must stay pooled, and a
// larger one may cost no more than Response.Body, which Read replaces.
// conventions:ignore parallel: reads runtime.MemStats, which parallel tests would disturb
func Test_Read_CostsNoMoreThanBodyOnceThePoolSettled(t *testing.T) {
	var ctx fasthttp.RequestCtx
	resp := &ctx.Response
	src := bytes.NewReader(nil)
	var stream io.Reader = struct{ io.Reader }{src} // no WriteTo, so it arrives in chunks, as a file does
	fewestBytes := func(reads int, body []byte, read func()) uint64 {
		fewest := uint64(math.MaxUint64)
		var before, after runtime.MemStats
		for range reads {
			src.Reset(body)
			resp.SetBodyStream(stream, len(body))
			runtime.ReadMemStats(&before)
			read()
			runtime.ReadMemStats(&after)
			fewest = min(fewest, after.TotalAlloc-before.TotalAlloc)
		}
		require.Equal(t, body, resp.Body())
		return fewest
	}

	small := bytes.Repeat([]byte("x"), 1000)
	for range 50000 {
		src.Reset(small)
		resp.SetBodyStream(stream, len(small))
		require.True(t, readOne(&ctx, len(small)))
	}

	// The fewest of 50: a read takes two buffers from pools, and under -race sync.Pool drops a quarter of what
	// it is handed, so about 7 reads in 16 allocate; all of 10 did about once in 1,500 runs.
	exact := bytes.Repeat([]byte("x"), 1024)
	require.Zero(t, fewestBytes(50, exact, func() { readOne(&ctx, len(exact)) }))

	// Here dropped buffers add under 2 KB, while the two costs differ by some 600 KB.
	large := bytes.Repeat([]byte("x"), 1500000)
	viaBody := fewestBytes(10, large, func() { resp.Body() })
	require.LessOrEqual(t, fewestBytes(10, large, func() { readOne(&ctx, len(large)) }), viaBody)
}

// This looks at the buffer itself: the pool can also hand out a large one that another test left there.
func Test_fill_FailureKeepsNoBytes(t *testing.T) {
	t.Parallel()
	const limit = 10
	for _, size := range []int{-1, limit + 1} {
		w := &buffer{limit: limit, size: size}
		require.ErrorIs(t, w.fill(bytes.NewReader(make([]byte, limit+1))), fasthttp.ErrBodyTooLarge)
		require.Nil(t, w.b, size)
	}
}

// A handler can set another stream in place of the body the request came with. fasthttp's server still reads the start
// of a streamed body from the buffer of the request, and the handler may hold what c.Body() returned from it. So no other
// request may get that buffer before the request is over.
func Test_ReadRequest_ReplacedBodyKeepsItsBuffer(t *testing.T) {
	t.Parallel()
	first, others := strings.Repeat("a", 4096), strings.Repeat("b", 4096)
	for _, readFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("read before %v", readFirst), func(t *testing.T) {
			t.Parallel()
			for range 50 { // under the race detector the pool drops some of the buffers
				req := fasthttp.AcquireRequest()
				req.KeepBodyBuffer = true // as on fasthttp's server
				req.Header.SetMethod(fasthttp.MethodPost)
				req.Header.SetContentLength(len(first))
				upload := bufio.NewReader(strings.NewReader(first))
				require.NoError(t, req.ContinueReadBodyStream(upload, math.MaxInt, false))
				held := req.BodyStream()
				if readFirst {
					require.NoError(t, ReadRequest(req, math.MaxInt))
					held = bytes.NewReader(req.Body())
				}
				req.SetBodyStream(strings.NewReader("second"), -1)
				require.NoError(t, ReadRequest(req, math.MaxInt))
				require.Equal(t, "second", string(req.Body()))
				require.True(t, ctxcopy.Omits(req.UserValue(heldKey{})), "a copy of the request would give it back as well")

				other := fasthttp.AcquireRequest()
				other.SetBodyStream(strings.NewReader(others), len(others))
				require.NoError(t, ReadRequest(other, math.MaxInt))
				got, err := io.ReadAll(held)
				require.NoError(t, err)
				require.Equal(t, first, string(got))
				fasthttp.ReleaseRequest(req)
				fasthttp.ReleaseRequest(other)
			}
		})
	}
}

// Receive reads a body that fasthttp's server streams as the server reads one by itself, whatever it has read ahead.
func Test_Receive(t *testing.T) {
	t.Parallel()
	const limit = 100 << 10
	body := func(size int) string { return strings.Repeat("0123456789", size/10+1)[:size] }
	chunks := func(sizes ...int) string {
		var wire strings.Builder
		for _, size := range append(sizes, 0) {
			fmt.Fprintf(&wire, "%x\r\n%s\r\n", size, body(size))
		}
		return wire.String()
	}
	for _, tc := range []struct {
		wantErr error
		name    string
		wire    string
		want    string
		size    int // the declared length, -1 for a chunked body
		length  int // what the header says in the end
	}{
		{name: "empty"},
		{name: "one byte", size: 1, wire: "x", want: "x", length: 1},
		{name: "short", size: 200, wire: body(200), want: body(200), length: 200},
		{name: "long", size: limit, wire: body(limit), want: body(limit), length: limit},
		{name: "over the limit", size: limit + 1, wire: body(limit + 1), length: limit + 1, wantErr: fasthttp.ErrBodyTooLarge},
		{name: "cut short", size: 9000, wire: body(8999), length: 9000, wantErr: io.ErrUnexpectedEOF},
		{name: "chunked", size: -1, wire: chunks(5, 4096), want: body(5) + body(4096), length: -1},
		{name: "chunked, empty", size: -1, wire: chunks()},
		{name: "chunked, at the limit", size: -1, wire: chunks(limit), want: body(limit), length: -1},
		{name: "chunked, over the limit", size: -1, wire: chunks(limit, 1), length: -1, wantErr: fasthttp.ErrBodyTooLarge},
		{name: "chunked, cut short", size: -1, wire: chunks(5)[:7], length: -1, wantErr: io.ErrUnexpectedEOF},
	} {
		for _, ahead := range []int{1, limit} { // how much of the body the server may read ahead, at most 8 KiB
			t.Run(fmt.Sprintf("%s, ahead %d", tc.name, ahead), func(t *testing.T) {
				t.Parallel()
				var req fasthttp.Request
				req.KeepBodyBuffer = true // as on fasthttp's server
				for range 3 {             // the later ones find the buffer of the one before
					req.Header.SetMethod(fasthttp.MethodPost)
					req.Header.SetContentLength(tc.size)
					require.NoError(t, req.ContinueReadBodyStream(bufio.NewReader(strings.NewReader(tc.wire)), ahead, false))
					require.ErrorIs(t, Receive(&req, limit), tc.wantErr)
					require.False(t, req.IsBodyStream())
					require.Equal(t, tc.want, string(req.Body()))
					require.Equal(t, tc.length, req.Header.ContentLength())
					req.Reset()
				}
			})
		}
	}
}

func Test_Receive_ChunkedKeepsBuffer(t *testing.T) {
	t.Parallel()
	const size = 100 << 10
	wire := fmt.Sprintf("%x\r\n%s\r\n0\r\n\r\n", size, strings.Repeat("x", size))
	var req fasthttp.Request
	req.KeepBodyBuffer = true // as on fasthttp's server
	var before *byte
	for i := range 3 {
		req.Header.SetMethod(fasthttp.MethodPost)
		req.Header.SetContentLength(-1)
		require.NoError(t, req.ContinueReadBodyStream(bufio.NewReader(strings.NewReader(wire)), 1, false))
		require.NoError(t, Receive(&req, size))
		require.Len(t, req.Body(), size)
		if i > 0 {
			require.Same(t, before, &req.Body()[0], "the next request reads into the same buffer")
		}
		before = &req.Body()[0]
		req.Reset()
	}
}

func Test_ReadFrom_DeclaredLengthDoesNotGrowAFullBuffer(t *testing.T) {
	t.Parallel()
	errBroken := errors.New("broken")
	for _, tc := range []struct {
		stream  io.Reader
		err     error
		name    string
		want    string
		size    int
		wantCap int
	}{
		{name: "ends at the declared length", stream: strings.NewReader("hello"), size: 5, want: "hello", wantCap: 5},
		{name: "empty", stream: strings.NewReader(""), size: 0, wantCap: 0},
		{name: "runs longer", stream: strings.NewReader("hello world"), size: 5, want: "hello world", wantCap: 100},
		{name: "breaks off after it", stream: io.MultiReader(strings.NewReader("hello"), iotest.ErrReader(errBroken)), size: 5, want: "hello", err: errBroken, wantCap: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := &buffer{b: make([]byte, 0, tc.size), limit: 100, size: tc.size}
			_, err := w.ReadFrom(struct{ io.Reader }{tc.stream})
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, tc.want, string(w.b))
			require.Equal(t, tc.wantCap, cap(w.b))
		})
	}
}

// dataErrReader returns its data and its error from one Read.
type dataErrReader struct {
	err  error
	data string
}

func (r dataErrReader) Read(p []byte) (int, error) { return copy(p, r.data), r.err }

func Test_readAll(t *testing.T) {
	t.Parallel()
	errBroken := errors.New("broken")
	for _, tc := range []struct {
		stream io.Reader
		err    error
		name   string
		want   string
		limit  int
	}{
		{name: "within the limit", stream: strings.NewReader("hello"), limit: 5, want: "hello"},
		{name: "past the limit", stream: strings.NewReader("hello!"), limit: 5, want: "hello!", err: errTooLong},
		{name: "no limit", stream: strings.NewReader("hello"), limit: math.MaxInt, want: "hello"},
		{name: "wrapped EOF", stream: io.MultiReader(strings.NewReader("hello"), iotest.ErrReader(fmt.Errorf("done: %w", io.EOF))), limit: 5, want: "hello"},
		{name: "broken", stream: io.MultiReader(strings.NewReader("hel"), iotest.ErrReader(errBroken)), limit: 5, want: "hel", err: errBroken},
		{name: "past the limit with an error", stream: dataErrReader{data: "hello!", err: errBroken}, limit: 5, want: "hello!", err: errTooLong},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := readAll(tc.stream, tc.limit)
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, tc.want, string(got))
		})
	}
}
