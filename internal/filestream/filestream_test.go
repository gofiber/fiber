package filestream

import (
	"bufio"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// closeCounter is a stream that counts how often it was closed.
type closeCounter struct {
	io.Reader
	closed int
}

func (c *closeCounter) Close() error {
	c.closed++
	return nil
}

// sliceReader is a stream of a type that cannot be compared: comparing two of them panics.
type sliceReader []byte

func (sliceReader) Read([]byte) (int, error) { return 0, io.EOF }

// serveFile stands for the file server sending a file.
func serveFile(ctx *fasthttp.RequestCtx) {
	ctx.Response.SetBodyStream(strings.NewReader("file"), -1)
}

// miss stands for the file server not finding the file: it sets the status and leaves the body alone.
func miss(ctx *fasthttp.RequestCtx) {
	ctx.Response.SetStatusCode(fasthttp.StatusNotFound)
}

func Test_Marked(t *testing.T) {
	t.Parallel()
	writer := func(w *bufio.Writer) { _, _ = w.WriteString("body") } //nolint:errcheck // a test
	for _, tc := range []struct {
		build     func(ctx *fasthttp.RequestCtx)
		name      string
		marked    bool
		isForeign bool // a file, but of a caller's fs.FS
		unwatched bool
	}{
		{name: "no stream", build: func(ctx *fasthttp.RequestCtx) { Serve(ctx, miss, true) }},
		{name: "body, no stream", build: func(ctx *fasthttp.RequestCtx) {
			Serve(ctx, func(ctx *fasthttp.RequestCtx) { ctx.Response.SetBodyString("body") }, true)
		}},
		{name: "stream not marked", build: func(ctx *fasthttp.RequestCtx) {
			ctx.Response.SetBodyStream(strings.NewReader("body"), -1)
		}},
		{name: "marked stream", marked: true, build: func(ctx *fasthttp.RequestCtx) {
			Serve(ctx, serveFile, true)
		}},
		{name: "marked stream of a caller's fs.FS", isForeign: true, build: func(ctx *fasthttp.RequestCtx) {
			Serve(ctx, serveFile, false)
		}},
		{name: "stream not watched", unwatched: true, build: func(ctx *fasthttp.RequestCtx) { Serve(ctx, serveFile, true) }},
		{name: "file that replaced a handler's stream", build: func(ctx *fasthttp.RequestCtx) {
			ctx.Response.SetBodyStreamWriter(writer)
			Serve(ctx, serveFile, true)
		}},
		{name: "pooled reader back after a handler's stream", build: func(ctx *fasthttp.RequestCtx) {
			file := strings.NewReader("file")
			serve := func(ctx *fasthttp.RequestCtx) { ctx.Response.SetBodyStream(file, -1) }
			Serve(ctx, serve, true)
			ctx.Response.SetBodyStreamWriter(writer)
			Serve(ctx, serve, true)
		}},
		{name: "file that replaced a marked one", marked: true, build: func(ctx *fasthttp.RequestCtx) {
			Serve(ctx, serveFile, true)
			Serve(ctx, serveFile, true)
		}},
		{name: "handler's stream left in place by a miss", build: func(ctx *fasthttp.RequestCtx) {
			ctx.Response.SetBodyStreamWriter(writer)
			Serve(ctx, miss, true)
		}},
		{name: "marked stream left in place by a miss", marked: true, build: func(ctx *fasthttp.RequestCtx) {
			Serve(ctx, serveFile, true)
			Serve(ctx, miss, true)
		}},
		{name: "incomparable stream left in place by a miss", build: func(ctx *fasthttp.RequestCtx) {
			ctx.Response.SetBodyStream(sliceReader("body"), -1)
			Serve(ctx, miss, true)
		}},
		{name: "wrapped incomparable stream left in place by a miss", build: func(ctx *fasthttp.RequestCtx) {
			ctx.Response.SetBodyStream(struct{ io.Reader }{sliceReader("body")}, -1)
			Serve(ctx, miss, true)
		}},
		{name: "incomparable stream that replaced a marked one", build: func(ctx *fasthttp.RequestCtx) {
			Serve(ctx, serveFile, true)
			ctx.Response.SetBodyStream(sliceReader("body"), -1)
		}},
		{name: "stream that replaced a marked one", build: func(ctx *fasthttp.RequestCtx) {
			Serve(ctx, serveFile, true)
			ctx.Response.SetBodyStreamWriter(writer)
		}},
		{name: "marked stream replaced by a body", build: func(ctx *fasthttp.RequestCtx) {
			Serve(ctx, serveFile, true)
			ctx.Response.SetBodyString("body")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var ctx fasthttp.RequestCtx
			if !tc.unwatched {
				Watch(&ctx)
			}
			tc.build(&ctx)
			require.Equal(t, tc.marked, Marked(&ctx))
			require.Equal(t, tc.marked || tc.isForeign, IsFile(&ctx))
		})
	}
}

// The mark stays in the user values until the request is reset, which closes the io.Closer values: the
// stream, which the response closes, must not be closed a second time there.
func Test_Mark_ResetDoesNotCloseTheStream(t *testing.T) {
	t.Parallel()
	var ctx fasthttp.RequestCtx
	stream := &closeCounter{Reader: strings.NewReader("file")}
	Watch(&ctx)
	Serve(&ctx, func(ctx *fasthttp.RequestCtx) { ctx.Response.SetBodyStream(stream, -1) }, true)
	require.True(t, Marked(&ctx))

	ctx.ResetUserValues()
	require.Zero(t, stream.closed)
	require.NoError(t, ctx.Response.CloseBodyStream())
	require.Equal(t, 1, stream.closed)
}

// NotModified puts back what was set ahead of the file server, and reports the Vary of a compressed file. The
// length, the range, the coding and the date of a body that was on the response before stay off, in whatever case
// they were written: a 304 may name no others than the 200 would.
func Test_NotModified(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		vary       string   // a Vary newer fasthttp keeps on its 304 (valyala/fasthttp#2617)
		ahead      []string // names and values of the header before the file server ran
		kept       []string // those of them the 304 carries
		normalized bool
		compressed bool
	}{
		{name: "nothing ahead", normalized: true},
		{
			name: "a guard's fields", normalized: true, compressed: true,
			ahead: []string{"Cache-Control", "private, no-store", "Vary", "Cookie", "Content-Type", "text/plain"},
			kept:  []string{"Cache-Control", "private, no-store", "Vary", "Cookie", "Content-Type", "text/plain"},
		},
		{
			name: "a Vary the file server kept", normalized: true, vary: "Cookie",
			ahead: []string{"Vary", "Cookie"},
			kept:  []string{"Vary", "Cookie"},
		},
		{
			name: "an earlier body", normalized: true,
			ahead: []string{
				"Cache-Control", "private", "Content-Length", "7", "Content-Range", "bytes 0-6/7",
				"Content-Encoding", "gzip", "Last-Modified", "Sat, 01 Jun 2024 00:00:00 GMT",
			},
			kept: []string{"Cache-Control", "private"},
		},
		{
			name: "an earlier body, names kept as written", compressed: true,
			ahead: []string{
				"cache-control", "private", "content-range", "bytes 0-6/7", "content-encoding", "gzip",
				"LAST-MODIFIED", "Sat, 01 Jun 2024 00:00:00 GMT",
			},
			kept: []string{"cache-control", "private"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var ahead fasthttp.ResponseHeader
			ahead.SetNoDefaultContentType(true) // or the walk below lists the default type, which a 304 is not sent
			if !tc.normalized {
				ahead.DisableNormalizing()
			}
			ahead.SetStatusCode(fasthttp.StatusCreated)
			for i := 0; i < len(tc.ahead); i += 2 {
				ahead.Set(tc.ahead[i], tc.ahead[i+1])
			}

			// the file server's 304: the response reset, with the Vary of a compressed file
			var resp fasthttp.Response
			resp.SetStatusCode(fasthttp.StatusNotModified)
			if tc.compressed {
				resp.Header.Set(fasthttp.HeaderVary, fasthttp.HeaderAcceptEncoding)
			}
			if tc.vary != "" {
				resp.Header.Set(fasthttp.HeaderVary, tc.vary)
			}

			require.Equal(t, tc.compressed, NotModified(&resp, &ahead))
			require.Equal(t, fasthttp.StatusNotModified, resp.StatusCode())
			var got []string
			for name, value := range resp.Header.All() {
				got = append(got, string(name), string(value))
			}
			require.ElementsMatch(t, tc.kept, got)
		})
	}
}

// Test_NotModified_DoesNotAllocate pins the common 304, where nothing set ahead describes a body. Not parallel, and
// top level: AllocsPerRun counts allocations process-wide and refuses to run under a parallel parent.
func Test_NotModified_DoesNotAllocate(t *testing.T) {
	var ahead fasthttp.ResponseHeader
	ahead.Set(fasthttp.HeaderCacheControl, "private, no-store")
	ahead.Set(fasthttp.HeaderVary, "Cookie")
	var resp fasthttp.Response
	allocs := testing.AllocsPerRun(100, func() {
		resp.Reset()
		resp.SetStatusCode(fasthttp.StatusNotModified)
		NotModified(&resp, &ahead)
	})
	require.Zero(t, allocs)
}
