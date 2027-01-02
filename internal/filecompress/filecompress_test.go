package filecompress

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/fspath"
)

const testEncoding = fasthttp.HeaderAcceptEncoding

var testPage = strings.Repeat("<p>compressible</p>\n", 1000)

// discardLogger drops what the file server logs for a file it cannot open, as the server of Fiber does.
type discardLogger struct{}

func (discardLogger) Printf(string, ...any) {}

// testRoot returns a new directory that holds files, given as slash-separated paths and their contents, written an
// hour ago.
func testRoot(tb testing.TB, files map[string]string) string {
	tb.Helper()

	root, written := tb.TempDir(), time.Now().Add(-time.Hour)
	for name, content := range files {
		file := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(tb, os.MkdirAll(filepath.Dir(file), 0o750))
		require.NoError(tb, os.WriteFile(file, []byte(content), 0o600))
		require.NoError(tb, os.Chtimes(file, written, written))
	}
	return root
}

// testFS returns the configuration of a file server for root that compresses and keeps no file open. The files it does
// keep open once SkipCache is unset are closed when the test ends, as Windows cannot delete them before.
func testFS(tb testing.TB, root string) *fasthttp.FS {
	tb.Helper()

	stop := make(chan struct{})
	tb.Cleanup(func() { close(stop) })
	return &fasthttp.FS{
		Root: root, Compress: true, SkipCache: true, CleanStop: stop, KeepHeadersOnError: true,
		PathNotFound: func(ctx *fasthttp.RequestCtx) { ctx.Response.SetStatusCode(fasthttp.StatusNotFound) },
	}
}

// serveFrom makes files serve fsys instead of a directory on disk.
func serveFrom(fsys fs.FS, files *fasthttp.FS) *fasthttp.FS {
	files.FS, files.Root, files.AllowEmptyRoot = fsys, "", true
	return files
}

// photo returns content of the given length that compression does not make smaller.
func photo(length int) string {
	content := make([]byte, length)
	for i := range content {
		content[i] = byte(rand.Uint32())
	}
	return string(content)
}

// serve answers a request for path that carries fields, names and values in turn, the names as they are given.
func serve(handler fasthttp.RequestHandler, method, path string, fields ...string) *fasthttp.Response {
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&fasthttp.Request{}, nil, discardLogger{})
	ctx.Request.Header.SetMethod(method)
	ctx.Request.SetRequestURI(path)
	ctx.Request.Header.DisableNormalizing()
	for name, value := range apptest.Pairs(fields) {
		ctx.Request.Header.Set(name, value)
	}
	handler(ctx)
	return &ctx.Response
}

// decoded returns the content of resp without the encoding it is sent in.
func decoded(tb testing.TB, resp *fasthttp.Response) string {
	tb.Helper()

	body, err := resp.BodyUncompressed()
	require.NoError(tb, err)
	return string(body)
}

// view keeps the slice it is asked to write.
type view struct{ sent []byte }

func (v *view) Write(p []byte) (int, error) {
	v.sent = p
	return len(p), nil
}

// copyOf returns the compressed copy that resp sends, the slice itself, which tells one copy from another.
func copyOf(tb testing.TB, resp *fasthttp.Response) *byte {
	tb.Helper()

	stream, ok := resp.BodyStream().(io.WriterTo)
	require.True(tb, ok, "%T", resp.BodyStream())
	v := &view{}
	_, err := stream.WriteTo(v)
	require.NoError(tb, err)
	require.NotEmpty(tb, v.sent)
	require.Len(tb, v.sent, resp.Header.ContentLength())
	return &v.sent[0]
}

func Test_Handler_Encoding(t *testing.T) {
	t.Parallel()
	handler := newHandler(testFS(t, testRoot(t, map[string]string{"page.html": testPage})), newCopies(maxKept))

	for _, tc := range []struct {
		name, method, accept, encoding, ranged string
		lower                                  bool // the names are sent in lower case
	}{
		{name: "nothing accepted", method: fasthttp.MethodGet},
		{name: "unknown coding", method: fasthttp.MethodGet, accept: "deflate, identity"},
		{name: "gzip", method: fasthttp.MethodGet, accept: "gzip", encoding: "gzip"},
		{name: "zstd before gzip", method: fasthttp.MethodGet, accept: "gzip, zstd", encoding: "zstd"},
		{name: "br before all", method: fasthttp.MethodGet, accept: "gzip, deflate, br, zstd", encoding: "br"},
		{name: "br refused", method: fasthttp.MethodGet, accept: "br;q=0, gzip;q=0.5", encoding: "gzip"},
		{name: "head", method: fasthttp.MethodHead, accept: "gzip", encoding: "gzip"},
		{name: "part of the file", method: fasthttp.MethodGet, accept: "gzip", ranged: "bytes=0-9"},
		{name: "part of the file, names in lower case", method: fasthttp.MethodGet, accept: "gzip", ranged: "bytes=0-9", lower: true},
		{name: "head with a range", method: fasthttp.MethodHead, accept: "gzip", ranged: "bytes=0-9"},
		{name: "range without a meaning", method: fasthttp.MethodPost, accept: "gzip", ranged: "bytes=0-9", encoding: "gzip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var fields []string
			if tc.accept != "" {
				fields = append(fields, testEncoding, tc.accept)
			}
			if tc.ranged != "" {
				fields = append(fields, fasthttp.HeaderRange, tc.ranged)
			}
			for i := 0; tc.lower && i < len(fields); i += 2 {
				fields[i] = strings.ToLower(fields[i])
			}
			resp := serve(handler, tc.method, "/page.html", fields...)
			require.Equal(t, fasthttp.StatusOK, resp.StatusCode())
			require.Equal(t, tc.encoding, string(resp.Header.ContentEncoding()))
			require.Equal(t, "text/html; charset=utf-8", string(resp.Header.ContentType()))
			require.NotEmpty(t, resp.Header.Peek(fasthttp.HeaderLastModified))
			if tc.encoding == "" {
				require.Equal(t, len(testPage), resp.Header.ContentLength())
			} else {
				require.Less(t, resp.Header.ContentLength(), len(testPage)/10)
			}
			if tc.method == fasthttp.MethodHead {
				require.True(t, resp.SkipBody)
				require.Nil(t, resp.BodyStream())
				return
			}
			require.Equal(t, testPage, decoded(t, resp))
		})
	}
}

// What the file server refuses or answers without a file goes out untouched, also if an earlier file is on the response
// already, and nothing is kept for it: asking for ever more names that do not exist costs no memory.
func Test_Handler_NoFile(t *testing.T) {
	t.Parallel()
	root := testRoot(t, map[string]string{"page.html": testPage, "docs/page.html": testPage})
	for name, tc := range map[string]struct {
		path, body, since string
		status            int
	}{
		"missing":       {path: "/missing.html", status: fasthttp.StatusNotFound, body: "earlier"},
		"no index":      {path: "/docs/", status: fasthttp.StatusForbidden, body: "Directory index is forbidden"},
		"without slash": {path: "/docs", status: fasthttp.StatusFound, body: "earlier"},
		"not modified": {
			path: "/page.html", status: fasthttp.StatusNotModified, since: string(fasthttp.AppendHTTPDate(nil, time.Now())),
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := testFS(t, root)
			files.CompressedFileSuffixes = map[string]string{"gzip": ".gz"}
			kept := newCopies(maxKept)
			handler := newHandler(files, kept)
			fields := []string{testEncoding, "gzip"}
			if tc.since != "" {
				fields = append(fields, fasthttp.HeaderIfModifiedSince, tc.since)
			}

			resp := serve(func(ctx *fasthttp.RequestCtx) {
				ctx.Response.SetBodyStream(strings.NewReader("earlier"), len("earlier"))
				handler(ctx)
			}, fasthttp.MethodGet, tc.path, fields...)
			require.Equal(t, tc.status, resp.StatusCode())
			require.Equal(t, tc.body, string(resp.Body()))
			require.Empty(t, resp.Header.ContentEncoding())
			require.Empty(t, kept.entries)
		})
	}
}

// Files that compression does not make smaller, or that are too large to hold in memory, go out as they are stored,
// for a HEAD as well, and no copy of them is kept.
func Test_Handler_AsStored(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"photo.jpg": photo(100_000), "small.css": "a{}", "empty.txt": "", "large.csv": strings.Repeat("1,2,3\n", maxFile/6+1),
	}
	kept := newCopies(maxKept)
	handler := newHandler(testFS(t, testRoot(t, files)), kept)

	for name, content := range files {
		for range 2 {
			for _, method := range []string{fasthttp.MethodHead, fasthttp.MethodGet} {
				resp := serve(handler, method, "/"+name, testEncoding, "gzip, br, zstd")
				require.Equal(t, fasthttp.StatusOK, resp.StatusCode(), name)
				require.Empty(t, resp.Header.ContentEncoding(), name)
				require.Equal(t, len(content), resp.Header.ContentLength(), name)
				if method == fasthttp.MethodGet {
					require.True(t, content == string(resp.Body()), name) //nolint:testifylint // a diff of 8 MB is of no use
				}
			}
		}
	}
	require.Less(t, kept.size, 4*(entryCost+len("/photo.jpg")))
}

// The files that are read into memory at the same time are limited: past that, a file goes out as it is stored, and is
// compressed for a later request.
func Test_Handler_LimitsReading(t *testing.T) {
	t.Parallel()
	for name, files := range map[string]*fasthttp.FS{
		"disk":  testFS(t, testRoot(t, map[string]string{"page.html": testPage})),
		"fs.FS": serveFrom(fstest.MapFS{"page.html": {Data: []byte(testPage)}}, testFS(t, "")),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			kept := newCopies(maxKept)
			handler := newHandler(files, kept)
			request := func() string {
				resp := serve(handler, fasthttp.MethodGet, "/page.html", testEncoding, "gzip")
				require.Equal(t, fasthttp.StatusOK, resp.StatusCode())
				encoding := string(resp.Header.ContentEncoding())
				require.Equal(t, testPage, decoded(t, resp))
				return encoding
			}

			others := int64(maxKept - len(testPage) + 1)
			kept.busy.Add(others)
			require.Empty(t, request())
			require.Equal(t, others, kept.busy.Load())
			kept.busy.Add(-1)
			require.Equal(t, "gzip", request())
			require.Equal(t, others-1, kept.busy.Load())
			kept.busy.Add(1)
			require.Equal(t, "gzip", request(), "it takes no memory to see that the file is the same")
		})
	}
}

// A copy takes its room for as long as a response sends it, which a client that reads slowly draws out, also once it is
// not kept any more. Without room for another copy, a file goes out as it is stored.
func Test_Handler_LimitsSentCopies(t *testing.T) {
	t.Parallel()
	const limit = 100 << 10
	pages := make(fstest.MapFS)
	for i := range 20 { // 20 KiB each, somewhat more than half of that compressed
		var page []byte
		for range 160 {
			page = append(page, photo(64)+strings.Repeat(" ", 64)...)
		}
		pages[fmt.Sprintf("%d.txt", i)] = &fstest.MapFile{Data: page}
	}
	for name, single := range map[string]bool{"one handler": false, "one for each request": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			kept := newCopies(limit)
			handler := newHandler(serveFrom(pages, testFS(t, "")), kept)
			get := func(path string) *fasthttp.Response {
				if single {
					handler = newHandler(serveFrom(pages, testFS(t, "")), kept.own())
				}
				resp := serve(handler, fasthttp.MethodGet, "/"+path, testEncoding, "gzip")
				require.Equal(t, fasthttp.StatusOK, resp.StatusCode())
				require.LessOrEqual(t, kept.size, limit)
				return resp
			}

			var open []*fasthttp.Response
			sent, asStored := 0, 0
			for path := range pages {
				resp := get(path)
				open = append(open, resp)
				if len(resp.Header.ContentEncoding()) == 0 {
					asStored++
					continue
				}
				sent += resp.Header.ContentLength()
			}
			require.Positive(t, asStored)
			require.Greater(t, sent, limit/2)
			require.LessOrEqual(t, sent, limit)
			for _, resp := range open {
				require.NoError(t, resp.CloseBodyStream())
			}
			for path := range pages {
				resp := get(path)
				require.Equal(t, "gzip", string(resp.Header.ContentEncoding()))
				require.Equal(t, string(pages[path].Data), decoded(t, resp)) // which reads it to the end and closes it
			}
		})
	}
}

// Nothing sends the response of a handler that goes on after a timeout response, and nothing may ever close it. A copy takes
// no room for it, but is kept for the next request.
func Test_Handler_TimedOutSendsNoCopy(t *testing.T) {
	t.Parallel()
	kept := newCopies(maxKept)
	handler := newHandler(testFS(t, testRoot(t, map[string]string{"page.html": testPage})), kept)
	late := func(ctx *fasthttp.RequestCtx) { ctx.TimeoutError("late"); handler(ctx) }
	for range 2 {
		serve(late, fasthttp.MethodGet, "/page.html", testEncoding, "gzip")
		require.Zero(t, kept.busy.Load())
		require.Len(t, kept.entries, 1)
		for _, e := range kept.entries {
			require.NotNil(t, e.body)
			require.Equal(t, int64(byEntry), e.body.uses.Load(), "sent")
		}
	}
	resp := serve(handler, fasthttp.MethodGet, "/page.html", testEncoding, "gzip")
	require.Equal(t, "gzip", string(resp.Header.ContentEncoding()))
	require.Equal(t, testPage, decoded(t, resp))
}

// A copy is made once for the content it is made of, also when the file server opens the file for every request or
// the file is written again with the same content.
func Test_Handler_KeepsCopy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		cache time.Duration
	}{{name: "files opened for each request"}, {name: "files kept open", cache: time.Millisecond}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := testRoot(t, map[string]string{"page.html": testPage})
			files := testFS(t, root)
			files.SkipCache, files.CacheDuration = tc.cache == 0, tc.cache
			handler := newHandler(files, newCopies(maxKept))

			first := copyOf(t, serve(handler, fasthttp.MethodGet, "/page.html", testEncoding, "gzip"))
			require.Same(t, first, copyOf(t, serve(handler, fasthttp.MethodGet, "/page.html", testEncoding, "gzip")))
			require.NotSame(t, first, copyOf(t, serve(handler, fasthttp.MethodGet, "/page.html", testEncoding, "br")))

			now := time.Now()
			require.NoError(t, os.Chtimes(filepath.Join(root, "page.html"), now, now))
			date := string(fasthttp.AppendHTTPDate(nil, now))
			require.Eventually(t, func() bool {
				resp := serve(handler, fasthttp.MethodGet, "/page.html", testEncoding, "gzip")
				return copyOf(t, resp) == first && string(resp.Header.Peek(fasthttp.HeaderLastModified)) == date
			}, 10*time.Second, time.Millisecond, "the same copy under the new date")
		})
	}
}

// With the file cache off, every request looks at the file, but reads it again only if it was written since. What the
// file does not show, as when its date is set back, is found a little later.
func Test_Handler_ReadsUnchangedOnce(t *testing.T) {
	t.Parallel()
	changed := strings.ReplaceAll(testPage, "compressible", "also changed")
	for _, tc := range []struct{ name, content, encoding, changed, sent string }{
		{name: "page", content: testPage, encoding: "gzip", changed: changed, sent: testPage},
		{name: "photo", content: photo(len(testPage)), changed: changed, sent: changed}, // as it is stored
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, written, kept := t.TempDir(), time.Now().Add(-time.Hour), newCopies(maxKept)
			handler := newHandler(testFS(t, root), kept)
			write := func(content string) {
				file := filepath.Join(root, "file")
				require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
				require.NoError(t, os.Chtimes(file, written, written))
			}
			requireSent := func(content, encoding string) {
				resp := serve(handler, fasthttp.MethodGet, "/file", testEncoding, "gzip")
				require.Equal(t, encoding, string(resp.Header.ContentEncoding()))
				require.Equal(t, content, decoded(t, resp))
			}
			readAt := func(at time.Time) {
				require.Len(t, kept.entries, 1)
				for _, e := range kept.entries {
					e.version.Load().read = at
				}
			}

			write(tc.content)
			requireSent(tc.content, tc.encoding)
			readAt(time.Now().Add(time.Hour)) // however long the next steps take
			write(tc.changed)
			requireSent(tc.sent, tc.encoding)
			readAt(time.Now().Add(-trusted))
			requireSent(tc.changed, "gzip")

			written = written.Add(time.Microsecond) // of the same second, so with the same Last-Modified
			write(testPage)
			requireSent(testPage, "gzip")
		})
	}
}

// The same path names another file in another root, but the same one for every file server without a root: there is
// one of those for each configuration that SendFile is called with.
func Test_Handler_SharedCopies(t *testing.T) {
	t.Parallel()
	kept, written := newCopies(maxKept), time.Now().Add(-time.Hour)
	handler := func(root string) fasthttp.RequestHandler {
		files := testFS(t, root)
		files.SkipCache, files.AllowEmptyRoot = false, true
		return newHandler(files, kept)
	}

	var roots []string
	for _, content := range []string{"alice", "bobby"} {
		page := strings.ReplaceAll(testPage, "compressible", content)
		root := testRoot(t, map[string]string{"page.html": page})
		require.NoError(t, os.Chtimes(filepath.Join(root, "page.html"), written, written))
		roots = append(roots, root)
		require.Equal(t, page, decoded(t, serve(handler(root), fasthttp.MethodGet, "/page.html", testEncoding, "gzip")))
	}
	if filepath.VolumeName(roots[0]) != "" {
		return // the path would need the rewrite that SendFile gives it
	}
	path := filepath.Join(roots[0], "page.html")
	first := copyOf(t, serve(handler(""), fasthttp.MethodGet, path, testEncoding, "gzip"))
	require.Same(t, first, copyOf(t, serve(handler(""), fasthttp.MethodGet, path, testEncoding, "gzip")))
}

// Whether a file is worth compressing is decided again when it changes.
func Test_Handler_ChangedFile(t *testing.T) {
	t.Parallel()
	root := testRoot(t, map[string]string{"a.css": "a{}"})
	handler := newHandler(testFS(t, root), newCopies(maxKept))
	for _, tc := range []struct{ content, encoding string }{{content: "a{}"}, {content: testPage, encoding: "gzip"}, {content: "b{}"}} {
		require.NoError(t, os.WriteFile(filepath.Join(root, "a.css"), []byte(tc.content), 0o600))
		resp := serve(handler, fasthttp.MethodGet, "/a.css", testEncoding, "gzip")
		require.Equal(t, tc.encoding, string(resp.Header.ContentEncoding()))
		require.Equal(t, tc.content, decoded(t, resp))
	}
}

// The file server keeps a file open for a while. For one more request at the same time it opens the name again, though,
// and sends as much of what it finds as the first file held. A copy is of one file as a whole, or a deployment that
// replaces a file would leave a part of the new one behind. It goes out with the date of that file, which a client asks
// with the next time.
func Test_Handler_ReplacedFile(t *testing.T) {
	t.Parallel()
	replaced, date := testPage+strings.Repeat("<p>one more line</p>\n", 100), time.Now().Add(-time.Minute)
	root := testRoot(t, map[string]string{"page.html": testPage, "new.html": replaced})
	require.NoError(t, os.Chtimes(filepath.Join(root, "new.html"), date, date))
	files := testFS(t, root)
	files.SkipCache = false
	handler := newHandler(files, newCopies(maxKept))

	open := serve(handler, fasthttp.MethodGet, "/page.html")
	t.Cleanup(func() { require.NoError(t, open.CloseBodyStream()) })
	if err := os.Rename(filepath.Join(root, "new.html"), filepath.Join(root, "page.html")); err != nil {
		t.Skipf("an open file cannot be replaced here: %v", err)
	}
	lastModified := string(fasthttp.AppendHTTPDate(nil, date))
	for _, encoding := range []string{"gzip", "br", "gzip"} {
		resp := serve(handler, fasthttp.MethodGet, "/page.html", testEncoding, encoding)
		require.Equal(t, replaced, decoded(t, resp))
		require.Equal(t, lastModified, string(resp.Header.Peek(fasthttp.HeaderLastModified)))
	}
	resp := serve(handler, fasthttp.MethodHead, "/page.html", testEncoding, "gzip")
	require.Equal(t, lastModified, string(resp.Header.Peek(fasthttp.HeaderLastModified)))
}

// What replaces a file that the file server still has open does not go out with the date of that one if its own is not
// known, but without any, or with the one that the app set.
func Test_Handler_ReplacedFileWithoutDate(t *testing.T) {
	t.Parallel()
	replaced, epoch := testPage+strings.Repeat("<p>one more line</p>\n", 100), time.Unix(0, 0)
	for name, suffixes := range map[string]map[string]string{"compressed here": nil, "compressed by the app": {"gzip": ".gz"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := testRoot(t, map[string]string{
				"page.html": testPage, "new.html": replaced, "page.html.gz": string(fasthttp.AppendGzipBytes(nil, []byte(replaced))),
			})
			for _, file := range []string{"new.html", "page.html.gz"} {
				require.NoError(t, os.Chtimes(filepath.Join(root, file), epoch, epoch))
			}
			files := testFS(t, root)
			files.SkipCache, files.CompressedFileSuffixes = false, suffixes
			handler := newHandler(files, newCopies(maxKept))

			open := serve(handler, fasthttp.MethodGet, "/page.html")
			t.Cleanup(func() { require.NoError(t, open.CloseBodyStream()) })
			if err := os.Rename(filepath.Join(root, "new.html"), filepath.Join(root, "page.html")); err != nil {
				t.Skipf("an open file cannot be replaced here: %v", err)
			}
			for _, date := range []string{"", "Thu, 02 Jan 2020 03:04:05 GMT"} {
				resp := serve(func(ctx *fasthttp.RequestCtx) {
					if date != "" {
						ctx.Response.Header.Set(fasthttp.HeaderLastModified, date)
					}
					handler(ctx)
				}, fasthttp.MethodGet, "/page.html", testEncoding, "gzip")
				require.Equal(t, replaced, decoded(t, resp))
				require.Equal(t, date, string(resp.Header.Peek(fasthttp.HeaderLastModified)))
			}
		})
	}
}

// The Unix epoch, which some builds give every file, says nothing of when a file changed. Such a file goes out without
// a date, or with the one that the app set.
func Test_Handler_NoDate(t *testing.T) {
	t.Parallel()
	root := testRoot(t, map[string]string{"page.html": testPage})
	require.NoError(t, os.Chtimes(filepath.Join(root, "page.html"), time.Unix(0, 0), time.Unix(0, 0)))
	handler := newHandler(testFS(t, root), newCopies(maxKept))

	for _, date := range []string{"", "Thu, 02 Jan 2020 03:04:05 GMT"} {
		resp := serve(func(ctx *fasthttp.RequestCtx) {
			if date != "" {
				ctx.Response.Header.Set(fasthttp.HeaderLastModified, date)
			}
			handler(ctx)
		}, fasthttp.MethodGet, "/page.html", testEncoding, "gzip")
		require.Equal(t, testPage, decoded(t, resp))
		require.Equal(t, date, string(resp.Header.Peek(fasthttp.HeaderLastModified)))
	}
}

// An app that has its own copy of a file sends it also after another app, which looks for none, compressed the file.
func Test_Handler_SiblingOfOneApp(t *testing.T) {
	t.Parallel()
	root := testRoot(t, map[string]string{"page.html": testPage, "page.html.gz": string(fasthttp.AppendGzipBytes(nil, []byte("ready")))})
	path := filepath.ToSlash(filepath.Join(root, "page.html"))
	kept := newCopies(maxKept)
	for _, tc := range []struct {
		suffixes map[string]string
		want     string
	}{{want: testPage}, {suffixes: map[string]string{"gzip": ".gz"}, want: "ready"}} {
		files := testFS(t, "")
		files.AllowEmptyRoot, files.SkipCache, files.CompressedFileSuffixes = true, false, tc.suffixes
		files.PathRewrite = func(*fasthttp.RequestCtx) []byte { return []byte(path) }
		require.Equal(t, tc.want, decoded(t, serve(newHandler(files, kept), fasthttp.MethodGet, "/", testEncoding, "gzip")))
	}
}

// Requests that ask for a file while it is compressed wait for the copy instead of making one each.
func Test_Handler_CompressesOnce(t *testing.T) {
	t.Parallel()
	const requests = 64
	page := strings.Repeat(testPage, 50)
	root, embedded := testRoot(t, map[string]string{"page.html": page}), fstest.MapFS{"page.html": {Data: []byte(page)}}
	for _, tc := range []struct {
		fsys      fs.FS
		name      string
		skipCache bool
	}{
		{name: "files opened for each request", skipCache: true},
		{name: "files kept open"},
		{name: "files of an fs.FS opened for each request", fsys: embedded, skipCache: true},
		{name: "files of an fs.FS kept open", fsys: embedded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			files := testFS(t, root)
			if tc.fsys != nil {
				files = serveFrom(tc.fsys, files)
			}
			files.SkipCache = tc.skipCache
			handler := newHandler(files, newCopies(maxKept))

			responses := make([]*fasthttp.Response, requests)
			apptest.Bounded(t, 30*time.Second, "the requests", func() {
				var wg sync.WaitGroup
				for i := range responses {
					wg.Go(func() { responses[i] = serve(handler, fasthttp.MethodGet, "/page.html", testEncoding, "br") })
				}
				wg.Wait()
			})
			first := copyOf(t, responses[0])
			for _, resp := range responses[1:] {
				require.Equal(t, fasthttp.StatusOK, resp.StatusCode())
				require.Same(t, first, copyOf(t, resp))
			}
		})
	}
}

// A listing links to the path the client asked for, which is not part of the path that the file server opens: two of
// them can differ although path, date and length are the same. It is compressed for the request, and nothing is kept.
func Test_Handler_Listing(t *testing.T) {
	t.Parallel()
	root := testRoot(t, map[string]string{"docs/page.html": testPage, "docs/page.html.fiber.gz": "left", "docs/page.html.gz": "ready"})
	for name, suffixes := range map[string]map[string]string{"no suffixes": nil, "suffix of the app": {"gzip": ".gz"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files, kept := testFS(t, root), newCopies(maxKept)
			files.GenerateIndexPages, files.IndexNames, files.CompressedFileSuffixes = true, []string{"index.html"}, suffixes
			files.PathRewrite = func(*fasthttp.RequestCtx) []byte { return []byte("/docs/") }
			handler := newHandler(files, kept)
			for _, encoding := range []string{"gzip", "br", "zstd"} {
				for _, user := range []string{"alice", "bobby"} {
					resp := serve(handler, fasthttp.MethodGet, "/"+user+"/", testEncoding, encoding)
					require.Equal(t, encoding, string(resp.Header.ContentEncoding()))
					length := resp.Header.ContentLength()
					listing := decoded(t, resp)
					require.Contains(t, listing, `<a href="/`+user+`/page.html" class="file">page.html</a>`)
					require.NotContains(t, listing, ".fiber.gz")
					resp = serve(handler, fasthttp.MethodHead, "/"+user+"/", testEncoding, encoding)
					require.Equal(t, encoding, string(resp.Header.ContentEncoding()))
					require.Equal(t, length, resp.Header.ContentLength())
				}
			}
			for _, e := range kept.entries {
				require.Nil(t, e.version.Load())
			}
		})
	}
}

// listFS is an fs.FS that lists a directory itself, and not through the directory once it is open.
type listFS struct{ fs.FS }

func (f listFS) Open(name string) (fs.File, error) {
	file, err := f.FS.Open(name)
	return struct{ fs.File }{file}, err //nolint:wrapcheck // the error an fs.FS returns
}

func (f listFS) ReadDir(name string) ([]fs.DirEntry, error) { return fs.ReadDir(f.FS, name) } //nolint:wrapcheck // as above

func Test_Handler_Listing_ReadDirFS(t *testing.T) {
	t.Parallel()
	files := &fasthttp.FS{
		FS: listFS{fstest.MapFS{"docs/page.html": {Data: []byte(testPage)}}}, Compress: true, GenerateIndexPages: true,
	}
	resp := serve(newHandler(files, newCopies(maxKept)), fasthttp.MethodGet, "/docs/", testEncoding, "gzip")
	require.Equal(t, "gzip", string(resp.Header.ContentEncoding()))
	require.Contains(t, decoded(t, resp), ">page.html</a>")
}

// countingReader counts how often it is read.
type countingReader struct {
	io.ReaderAt
	reads int
}

func (r *countingReader) ReadAt(p []byte, off int64) (int, error) {
	r.reads++
	return r.ReaderAt.ReadAt(p, off) //nolint:wrapcheck // the io.EOF of an io.ReaderAt
}

// sized returns what fs.Stat says of a file of the given size.
func sized(tb testing.TB, size int) fs.FileInfo {
	tb.Helper()

	info, err := fstest.MapFS{"file": {Data: make([]byte, size)}}.Stat("file")
	require.NoError(tb, err)
	return info
}

// The requests that wait while a file is read take what was read after they came. One that comes later reads the file
// again, and has the copy that is there already if that is still right. A file that has got too large is not read.
func Test_Server_Update(t *testing.T) {
	t.Parallel()
	s, header := &server{copies: newCopies(maxKept)}, &fasthttp.ResponseHeader{}
	file, e, came := &countingReader{ReaderAt: strings.NewReader(testPage)}, s.copies.entry(key{path: "/page.html"}), time.Now().Add(-time.Second)

	first := s.update(file, sized(t, len(testPage)), header, e, came)
	require.NotEmpty(t, first.body.data)
	reads := file.reads
	require.Same(t, first, s.update(file, sized(t, len(testPage)), header, e, came))
	require.Equal(t, reads, file.reads)

	later := s.update(file, sized(t, len(testPage)), header, e, time.Now())
	require.NotSame(t, first, later)
	require.Same(t, first.body, later.body)
	require.Greater(t, file.reads, reads)

	reads = file.reads
	require.Nil(t, s.update(file, sized(t, maxFile+1), header, e, time.Now()).body)
	require.Equal(t, reads, file.reads)
}

// A file that cannot be read whole is nothing to make a copy of.
func Test_Server_Read_ShortFile(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ length, readable int }{
		"at the start": {length: len(testPage), readable: 100},
		"later on":     {length: len(testPage), readable: len(testPage) / 2},
		"small file":   {length: sampleSize, readable: sampleSize - 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, v := &server{copies: newCopies(maxKept)}, &version{content: content{info: sized(t, tc.length)}}
			require.ErrorIs(t, s.read(strings.NewReader(testPage[:tc.readable]), v, nil, &encodings[0]), io.EOF)
			require.Nil(t, v.body)
			require.Zero(t, s.copies.busy.Load())
		})
	}
}

// A file that cannot be opened to compress it goes out as the file server has it, and is tried again the next time.
func Test_Handler_UnreadableFile(t *testing.T) {
	t.Parallel()
	outside := filepath.Join(testRoot(t, map[string]string{"page.html": testPage}), "page.html")
	root := testRoot(t, map[string]string{"new.html": testPage})
	file := filepath.Join(root, "page.html")
	if err := os.Symlink(outside, file); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	s := &server{
		copies: newCopies(maxKept), path: (*fasthttp.RequestCtx).Path, disk: newDisk(&fasthttp.FS{Root: root}), lifetime: time.Hour,
		stored: func(ctx *fasthttp.RequestCtx) { ctx.Response.SetBodyStream(strings.NewReader(testPage), len(testPage)) },
	}

	for _, want := range []string{"", "gzip"} {
		resp := serve(s.serve, fasthttp.MethodGet, "/page.html", testEncoding, "gzip")
		require.Equal(t, want, string(resp.Header.ContentEncoding()))
		require.Equal(t, testPage, decoded(t, resp))
		require.NoError(t, os.Rename(filepath.Join(root, "new.html"), file))
		require.NoError(t, os.WriteFile(filepath.Join(root, "new.html"), nil, 0o600)) // for the second round to rename
	}
}

// A file that is deleted while the file server has it open is sent for as long as that. A copy that is there already is
// sent without a look at the file, and no new one is made: the file goes out as it is stored.
func Test_Handler_FileGone(t *testing.T) {
	t.Parallel()
	root := testRoot(t, map[string]string{"page.html": testPage})
	files := testFS(t, root)
	files.SkipCache = false
	handler := newHandler(files, newCopies(maxKept))

	first := copyOf(t, serve(handler, fasthttp.MethodGet, "/page.html", testEncoding, "br"))
	if err := os.Remove(filepath.Join(root, "page.html")); err != nil {
		t.Skipf("an open file cannot be deleted here: %v", err)
	}
	require.Same(t, first, copyOf(t, serve(handler, fasthttp.MethodGet, "/page.html", testEncoding, "br")))
	resp := serve(handler, fasthttp.MethodGet, "/page.html", testEncoding, "gzip")
	require.Equal(t, fasthttp.StatusOK, resp.StatusCode())
	require.Empty(t, resp.Header.ContentEncoding())
	require.Equal(t, testPage, string(resp.Body()))
}

// Every file that is opened is closed again, or a server would run out of them. The garbage collector closes a file that
// was forgotten, so this looks right after each request.
func Test_Handler_ClosesFiles(t *testing.T) {
	t.Parallel()
	const opened = "/proc/self/fd"
	if _, err := os.Stat(opened); err != nil {
		t.Skipf("no list of the open files here: %v", err)
	}
	root := testRoot(t, map[string]string{"page.html": testPage, "photo.jpg": photo(len(testPage)), "docs/page.html": testPage})
	files := testFS(t, root)
	files.CompressedFileSuffixes, files.GenerateIndexPages = map[string]string{"gzip": ".gz"}, true
	handler := newHandler(files, newCopies(maxKept))
	for _, path := range []string{"/page.html", "/photo.jpg", "/docs/", "/missing.html"} {
		for _, encoding := range []string{"gzip", "br"} {
			require.NoError(t, serve(handler, fasthttp.MethodGet, path, testEncoding, encoding).CloseBodyStream())
			entries, err := os.ReadDir(opened)
			require.NoError(t, err)
			for _, entry := range entries {
				if name, err := os.Readlink(filepath.Join(opened, entry.Name())); err == nil {
					require.NotContains(t, name, root)
				}
			}
		}
	}
}

// A copy the app made is sent whatever the size of the file, which is not compressed here past maxFile, and a file
// root and a root named from the working directory have theirs next to the file as well.
func Test_Handler_Siblings(t *testing.T) {
	t.Parallel()
	ready := string(fasthttp.AppendGzipBytes(nil, []byte("ready")))
	large := strings.Repeat("1,2,3\n", maxFile/6+1)
	root := testRoot(t, map[string]string{
		"large.csv": large, "large.csv.gz": ready, "other.csv": large, "page.html": testPage, "docs/index.html": testPage,
		"dir.html": testPage, "dir.html.gz/file.txt": "a directory, not a copy", "linked.csv": testPage,
	})
	wd, err := os.Getwd()
	require.NoError(t, err)
	relative, err := filepath.Rel(wd, root)
	if err != nil {
		t.Skipf("the temporary directory is on another volume: %v", err)
	}
	if err := os.Symlink(filepath.Join(root, "large.csv.gz"), filepath.Join(root, "linked.csv.gz")); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	volume := filepath.VolumeName(root)
	inVolume := filepath.ToSlash(strings.TrimPrefix(root, volume))

	for _, tc := range []struct {
		name, root, path, want, encoding string
	}{
		{name: "large file", root: root, path: "/large.csv", want: "ready", encoding: "gzip"},
		{name: "relative root", root: relative, path: "/large.csv", want: "ready", encoding: "gzip"},
		{name: "file root", root: filepath.Join(root, "large.csv"), path: "/", want: "ready", encoding: "gzip"},
		{name: "relative file root", root: filepath.Join(relative, "large.csv"), path: "/", want: "ready", encoding: "gzip"},
		{name: "large file without one", root: root, path: "/other.csv", want: large},
		{name: "file without one", root: root, path: "/page.html", want: testPage, encoding: "gzip"},
		{name: "index without one", root: root, path: "/docs/", want: testPage, encoding: "gzip"},
		{name: "directory under its name", root: root, path: "/dir.html", want: testPage, encoding: "gzip"},
		{name: "asked for itself", root: root, path: "/large.csv.gz", want: ready},
		// An absolute link leads out of any directory, but nothing is outside a whole volume.
		{name: "linked", root: root, path: "/linked.csv", want: testPage, encoding: "gzip"},
		{name: "linked in a whole volume", root: volume + "/", path: inVolume + "/linked.csv", want: "ready", encoding: "gzip"},
		{name: "whole volume", root: volume + "/", path: inVolume + "/large.csv", want: "ready", encoding: "gzip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			files := testFS(t, tc.root)
			files.IndexNames, files.CompressedFileSuffixes = []string{"index.html"}, map[string]string{"gzip": ".gz"}
			handler := newHandler(files, newCopies(maxKept))
			for range 2 {
				resp := serve(handler, fasthttp.MethodGet, tc.path, testEncoding, "gzip")
				require.Equal(t, fasthttp.StatusOK, resp.StatusCode())
				require.Equal(t, tc.encoding, string(resp.Header.ContentEncoding()))
				require.True(t, tc.want == decoded(t, resp)) //nolint:testifylint // a diff of 8 MB is of no use
			}
		})
	}
}

// A copy that the app adds or replaces while the server runs is found, also for a file that has gone out as it is
// stored so far.
// Test_Handler_SiblingByItsName pins that a copy the app made, asked for by its own name in another encoding, is
// compressed once as any other file.
func Test_Handler_SiblingByItsName(t *testing.T) {
	t.Parallel()
	files := testFS(t, testRoot(t, map[string]string{"data.csv": testPage, "data.csv.gz": testPage}))
	files.CompressedFileSuffixes = map[string]string{"gzip": ".gz", "br": ".br2"}
	handler := newHandler(files, newCopies(maxKept))
	request := func() *fasthttp.Response {
		return serve(handler, fasthttp.MethodGet, "/data.csv.gz", testEncoding, "br")
	}
	resp := request()
	require.Equal(t, "br", string(resp.Header.ContentEncoding()))
	require.Equal(t, testPage, decoded(t, resp))
	first := copyOf(t, request())
	require.Same(t, first, copyOf(t, request()))
}

func Test_Handler_SiblingAddedLater(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{"compressed so far": testPage, "stored so far": "a{}"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := testRoot(t, map[string]string{"a.css": content})
			files := testFS(t, root)
			files.CompressedFileSuffixes = map[string]string{"gzip": ".gz"}
			handler := newHandler(files, newCopies(maxKept))

			require.Equal(t, content, decoded(t, serve(handler, fasthttp.MethodGet, "/a.css", testEncoding, "gzip")))
			for _, ready := range []string{"first", "second"} {
				require.NoError(t, os.WriteFile(filepath.Join(root, "a.css.gz"), fasthttp.AppendGzipBytes(nil, []byte(ready)), 0o600))
				require.Equal(t, ready, decoded(t, serve(handler, fasthttp.MethodGet, "/a.css", testEncoding, "gzip")))
			}
		})
	}
}

// A client that has a copy the app made asks with the date of that copy, which may be up to a second older than the file.
func Test_Handler_SiblingNotModified(t *testing.T) {
	t.Parallel()
	root := testRoot(t, map[string]string{"a.css": testPage, "a.css.gz": string(fasthttp.AppendGzipBytes(nil, []byte("ready")))})
	second := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(filepath.Join(root, "a.css"), second, second))
	require.NoError(t, os.Chtimes(filepath.Join(root, "a.css.gz"), second, second.Add(-time.Second/2)))
	files := testFS(t, root)
	files.CompressedFileSuffixes = map[string]string{"gzip": ".gz"}
	handler := newHandler(files, newCopies(maxKept))

	resp := serve(handler, fasthttp.MethodGet, "/a.css", testEncoding, "gzip")
	require.Equal(t, "ready", decoded(t, resp))
	date := string(resp.Header.Peek(fasthttp.HeaderLastModified))
	require.Equal(t, string(fasthttp.AppendHTTPDate(nil, second.Add(-time.Second))), date)
	resp = serve(handler, fasthttp.MethodGet, "/a.css", testEncoding, "gzip", fasthttp.HeaderIfModifiedSince, date)
	require.Equal(t, fasthttp.StatusNotModified, resp.StatusCode())
}

// The file goes out although the look for a copy the app made took the answer away. The answer says nothing of a file
// that was replaced or deleted by then.
func Test_Handler_SiblingRefused(t *testing.T) {
	t.Parallel()
	const date, set = "Thu, 02 Jan 2020 03:04:05 GMT", "Wed, 01 Jan 2020 00:00:00 GMT" // of the file, and by the app
	for name, tc := range map[string]struct {
		date, want string // of the file after the look, and the one that is sent
		status     int    // after the look
	}{
		"still there":                    {status: fasthttp.StatusOK, date: date, want: date},
		"replaced by one without a date": {status: fasthttp.StatusOK, want: set},
		"deleted":                        {status: fasthttp.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &server{copies: newCopies(maxKept), path: (*fasthttp.RequestCtx).Path, disk: newDisk(&fasthttp.FS{Root: t.TempDir()})}
			s.lifetime, s.suffixes[len(encodings)-1] = time.Hour, ".gz"
			status, modified := fasthttp.StatusOK, date
			s.stored = func(ctx *fasthttp.RequestCtx) {
				ctx.Response.SetStatusCode(status)
				if modified != "" {
					ctx.Response.Header.Set(fasthttp.HeaderLastModified, modified)
				}
				if status == fasthttp.StatusOK {
					ctx.Response.SetBodyStream(strings.NewReader(testPage), len(testPage))
				}
				status, modified = tc.status, tc.date
			}
			s.siblings = func(ctx *fasthttp.RequestCtx) { ctx.Error("Directory index is forbidden", fasthttp.StatusForbidden) }

			resp := serve(func(ctx *fasthttp.RequestCtx) {
				ctx.Response.Header.Set("X-Request", "kept")
				ctx.Response.Header.Set(fasthttp.HeaderLastModified, set)
				s.serve(ctx)
			}, fasthttp.MethodGet, "/", testEncoding, "gzip")
			require.Equal(t, tc.status, resp.StatusCode())
			require.Equal(t, "kept", string(resp.Header.Peek("X-Request")))
			require.Equal(t, tc.want, string(resp.Header.Peek(fasthttp.HeaderLastModified)))
			if tc.status == fasthttp.StatusOK {
				require.Equal(t, testPage, string(resp.Body()))
				return
			}
			require.Empty(t, resp.Body())
			for _, field := range []string{fasthttp.HeaderContentLength, fasthttp.HeaderContentEncoding} {
				require.Empty(t, resp.Header.Peek(field), field)
			}
		})
	}
}

// The file that a copy is made of is the one the file server sends, whether the path names it or a directory.
func Test_Disk_OpenServed(t *testing.T) {
	t.Parallel()
	root := testRoot(t, map[string]string{
		"page.html": "page", "index.htm": "root index", "docs/index.html": "docs index", "docs/index.htm": "second", "empty/x.txt": "x",
	})
	names := []string{"index.html", "index.htm"}
	for _, tc := range []struct{ name, root, path, want string }{
		{name: "file", root: root, path: "/page.html", want: "page"},
		{name: "index", root: root, path: "/docs/", want: "docs index"},
		{name: "index without the slash", root: root, path: "/docs", want: "docs index"},
		{name: "index of the root", root: root, path: "/", want: "root index"},
		{name: "index of the root without a path", root: root, want: "root index"},
		{name: "file root", root: filepath.Join(root, "page.html"), path: "/", want: "page"},
		{name: "no index", root: root, path: "/empty/"},
		{name: "missing", root: root, path: "/missing.html"},
	} {
		for _, links := range []bool{false, true} {
			d := newDisk(&fasthttp.FS{Root: tc.root, IndexNames: names, AllowSymlinksOutsideRoot: links})
			file, info, err := d.openServed(tc.path)
			if tc.want == "" {
				require.ErrorIs(t, err, fs.ErrNotExist, tc.name)
				continue
			}
			require.NoError(t, err, tc.name)
			content, err := io.ReadAll(file)
			require.NoError(t, errors.Join(err, file.Close()))
			require.Equal(t, tc.want, string(content), tc.name)
			require.Len(t, content, int(info.Size()), tc.name)
		}
	}
}

// Of the files, only copies are opened, so that the file server that looks for them compresses no file itself. It tells
// a file that is missing from one that has no copy, to go on to the next index name.
func Test_Siblings_Open(t *testing.T) {
	t.Parallel()
	root := testRoot(t, map[string]string{"a.css": testPage, "a.css.gz": "ready", "docs/a.css": testPage})
	for name, files := range map[string]*fasthttp.FS{
		"confined": {Root: root}, "links allowed": {Root: root, AllowSymlinksOutsideRoot: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &siblings{disk: newDisk(files), suffixes: []string{".gz"}}
			for _, name := range []string{"a.css.gz", "docs", ""} {
				file, err := s.Open(name)
				require.NoError(t, err, name)
				require.NoError(t, file.Close())
			}
			_, err := s.Open("a.css")
			require.ErrorIs(t, err, errNoSibling)
			require.NotErrorIs(t, err, fs.ErrNotExist)
			for _, name := range []string{"b.css", "b.css.gz"} {
				file, err := s.Open(name)
				require.ErrorIs(t, err, fs.ErrNotExist, name)
				require.True(t, file == nil, name) //nolint:testifylint // the interface itself has to be nil
			}
		})
	}
}

// A relative root stays the one in the working directory that the file server was made in.
func Test_Disk_RelativeRoot(t *testing.T) {
	t.Parallel()
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.Equal(t, filepath.Join(wd, "public"), newDisk(&fasthttp.FS{Root: "public/"}).root)
	require.Empty(t, newDisk(&fasthttp.FS{}).root)
}

// What was set on the response ahead of the file server stays, also when the look for a copy the app made fails, for
// which fasthttp removes the fields that describe a file.
func Test_Handler_KeepsFieldsSetAhead(t *testing.T) {
	t.Parallel()
	root := testRoot(t, map[string]string{"docs/index.html": testPage})
	files := testFS(t, root)
	files.IndexNames, files.CompressedFileSuffixes = []string{"index.html"}, map[string]string{"gzip": ".gz"}
	handler := newHandler(files, newCopies(maxKept))
	fields := map[string]string{
		fasthttp.HeaderETag: `"v1"`, fasthttp.HeaderContentDisposition: "attachment", "X-Request": "kept",
		fasthttp.HeaderContentType: "text/plain",
	}

	resp := serve(func(ctx *fasthttp.RequestCtx) {
		for name, value := range fields {
			ctx.Response.Header.Set(name, value)
		}
		handler(ctx)
	}, fasthttp.MethodGet, "/docs/", testEncoding, "gzip")
	require.Equal(t, testPage, decoded(t, resp))
	for name, value := range fields {
		require.Equal(t, value, string(resp.Header.Peek(name)), name)
	}
}

// recordingFS records the names that are opened.
type recordingFS struct {
	fs.FS
	names []string
	mu    sync.Mutex
}

func (r *recordingFS) Open(name string) (fs.File, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.names = append(r.names, name)
	return r.FS.Open(name) //nolint:wrapcheck // the error of the file system it stands for
}

// bareFS opens files that have the methods of fs.File alone, and Seek if it is set.
type bareFS struct {
	fs.FS
	seek bool
}

func (b bareFS) Open(name string) (fs.File, error) {
	file, err := b.FS.Open(name)
	if err != nil {
		return nil, err //nolint:wrapcheck // the error of the file system it stands for
	}
	if seeker, ok := file.(io.Seeker); ok && b.seek {
		return struct {
			fs.File
			io.Seeker
		}{file, seeker}, nil
	}
	return struct{ fs.File }{file}, nil
}

// eofFS opens files whose ReadAt reports io.EOF along with the last bytes, as an io.ReaderAt may.
type eofFS struct{ fs.FS }

func (e eofFS) Open(name string) (fs.File, error) {
	file, err := e.FS.Open(name)
	if err != nil {
		return nil, err //nolint:wrapcheck // the error of the file system it stands for
	}
	return struct {
		fs.File
		io.ReaderAt
		io.Seeker
	}{file, eofReader(testPage), strings.NewReader(testPage)}, nil
}

type eofReader string

func (r eofReader) ReadAt(p []byte, off int64) (int, error) {
	n := copy(p, r[min(off, int64(len(r))):])
	if off+int64(n) >= int64(len(r)) {
		return n, io.EOF
	}
	return n, nil
}

// A caller's fs.FS is served like a directory on disk: the index of its root is compressed as well, and a listing. A file
// of it is compressed without a ReadAt of its own, and goes out as it is stored if it cannot seek either.
func Test_Handler_FSLikeDisk(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{"index.html": {Data: []byte(testPage)}, "docs/page.html": {Data: []byte(testPage)}}
	for name, tc := range map[string]struct {
		fsys                 fs.FS
		path, encoding, want string
	}{
		"index of the root": {fsys: fsys, path: "/", encoding: "gzip", want: testPage},
		"listing":           {fsys: fsys, path: "/docs/", encoding: "gzip", want: `class="file">page.html</a>`},
		"no ReadAt":         {fsys: bareFS{FS: fsys, seek: true}, path: "/docs/page.html", encoding: "gzip", want: testPage},
		"no Seek":           {fsys: bareFS{FS: fsys}, path: "/docs/page.html", want: testPage},
		"io.EOF at the end": {fsys: eofFS{fsys}, path: "/docs/page.html", encoding: "gzip", want: testPage},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := serveFrom(tc.fsys, testFS(t, ""))
			files.IndexNames, files.GenerateIndexPages = []string{"index.html"}, true
			resp := serve(newHandler(files, newCopies(maxKept)), fasthttp.MethodGet, tc.path, testEncoding, "gzip")
			require.Equal(t, fasthttp.StatusOK, resp.StatusCode())
			require.Equal(t, tc.encoding, string(resp.Header.ContentEncoding()))
			require.Contains(t, decoded(t, resp), tc.want)
		})
	}
}

// For a file of a caller's fs.FS, a copy the app made is looked for under the suffixes the app configured, and none that a
// former version may have left. No name that is looked for is longer than those were, so that none gets too long for the
// file system that did not before.
func Test_Handler_FS(t *testing.T) {
	t.Parallel()
	ready := fasthttp.AppendGzipBytes(nil, []byte("ready"))
	planted := &fstest.MapFile{Data: fasthttp.AppendBrotliBytes(nil, []byte("planted"))}
	fsys := &recordingFS{FS: fstest.MapFS{
		"page.html": {Data: []byte(testPage)}, "page.html.gz": {Data: ready},
		"page.html.fiber.br": planted, "page.html.fasthttp.br": planted, "page.html.fiber.zst": planted,
	}}
	files := serveFrom(fsys, testFS(t, ""))
	files.CompressedFileSuffixes = map[string]string{"gzip": ".gz", "br": ".fiber.br", "zstd": ".fiber.zst"}
	handler := Handler(files, true)

	for encoding, want := range map[string]string{"gzip": "ready", "br": testPage, "zstd": testPage} {
		resp := serve(handler, fasthttp.MethodGet, "/page.html", testEncoding, encoding)
		require.Equal(t, encoding, string(resp.Header.ContentEncoding()))
		require.Equal(t, want, decoded(t, resp), encoding)
	}
	require.Contains(t, fsys.names, "page.html.gz")
	for _, name := range fsys.names {
		require.False(t, fspath.CompressedCopy([]byte(name)), name)
		require.LessOrEqual(t, len(name), len("page.html.fiber.zst"), name)
	}
}

func Test_Handler_NoCompression(t *testing.T) {
	t.Parallel()
	files := testFS(t, testRoot(t, map[string]string{
		"page.html": testPage, "page.html.fiber.gz": "left", "page.html.fasthttp.br": "left", "page.html.gz": "configured",
	}))
	files.Compress, files.GenerateIndexPages, files.CompressedFileSuffixes = false, true, map[string]string{"gzip": ".gz"}
	handler := Handler(files, true)

	resp := serve(handler, fasthttp.MethodGet, "/page.html", testEncoding, "gzip")
	require.Empty(t, resp.Header.ContentEncoding())
	require.Equal(t, testPage, string(resp.Body()))
	listing := string(serve(handler, fasthttp.MethodGet, "/", testEncoding, "gzip").Body())
	require.Contains(t, listing, `href="/page.html"`)
	require.Equal(t, 1, strings.Count(listing, "<li>"), "no copy, of a former version or of the app: %s", listing)
}

func Test_WeakenETag_StoredEncoding(t *testing.T) {
	t.Parallel()
	root := testRoot(t, map[string]string{
		"photo.jpg": photo(len(testPage)),
		"page.html": testPage,
		"app.js":    testPage,
		"app.js.gz": string(fasthttp.AppendGzipBytes(nil, []byte(testPage))),
	})
	handler := newHandler(testFS(t, root), newCopies(maxKept))
	siblingFiles := testFS(t, root)
	siblingFiles.CompressedFileSuffixes = map[string]string{"gzip": ".gz"}
	siblingHandler := newHandler(siblingFiles, newCopies(maxKept))
	ims := time.Now().Add(time.Hour).UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT")

	for _, tc := range []struct {
		handler         fasthttp.RequestHandler
		name            string
		path            string
		appEncoding     string
		ifModifiedSince string
		wantEncoding    string
		wantETag        string
		wantStatus      int
	}{
		{
			name:         "keeps strong ETag when app sets Content-Encoding and file is served as stored",
			handler:      handler,
			path:         "/photo.jpg",
			appEncoding:  "gzip",
			wantStatus:   fasthttp.StatusOK,
			wantEncoding: "gzip",
			wantETag:     `"v1"`,
		},
		{
			name:            "keeps strong ETag on 304 when app sets Content-Encoding and file is served as stored",
			handler:         handler,
			path:            "/photo.jpg",
			appEncoding:     "gzip",
			ifModifiedSince: ims,
			wantStatus:      fasthttp.StatusNotModified,
			wantETag:        `"v1"`,
		},
		{
			name:         "weakens strong ETag when filecompress compresses the file",
			handler:      handler,
			path:         "/page.html",
			wantStatus:   fasthttp.StatusOK,
			wantEncoding: "gzip",
			wantETag:     `W/"v1"`,
		},
		{
			name:       "keeps strong ETag for stored file with compressed suffix without app Content-Encoding",
			handler:    siblingHandler,
			path:       "/app.js.gz",
			wantStatus: fasthttp.StatusOK,
			wantETag:   `"v1"`,
		},
		{
			name:            "keeps strong ETag on 304 for stored file with compressed suffix without app Content-Encoding",
			handler:         siblingHandler,
			path:            "/app.js.gz",
			ifModifiedSince: ims,
			wantStatus:      fasthttp.StatusNotModified,
			wantETag:        `"v1"`,
		},
		{
			name:         "keeps strong ETag for stored file with compressed suffix with app Content-Encoding",
			handler:      siblingHandler,
			path:         "/app.js.gz",
			appEncoding:  "gzip",
			wantStatus:   fasthttp.StatusOK,
			wantEncoding: "gzip",
			wantETag:     `"v1"`,
		},
		{
			name:            "keeps strong ETag on 304 for stored file with compressed suffix with app Content-Encoding",
			handler:         siblingHandler,
			path:            "/app.js.gz",
			appEncoding:     "gzip",
			ifModifiedSince: ims,
			wantStatus:      fasthttp.StatusNotModified,
			wantETag:        `"v1"`,
		},
		{
			name:         "weakens strong ETag when compressed sibling is served",
			handler:      siblingHandler,
			path:         "/app.js",
			wantStatus:   fasthttp.StatusOK,
			wantEncoding: "gzip",
			wantETag:     `W/"v1"`,
		},
		{
			name:            "weakens strong ETag on 304 when compressed sibling is served",
			handler:         siblingHandler,
			path:            "/app.js",
			ifModifiedSince: ims,
			wantStatus:      fasthttp.StatusNotModified,
			wantETag:        `W/"v1"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fields := []string{testEncoding, "gzip"}
			if tc.ifModifiedSince != "" {
				fields = append(fields, fasthttp.HeaderIfModifiedSince, tc.ifModifiedSince)
			}
			resp := serve(func(ctx *fasthttp.RequestCtx) {
				if tc.appEncoding != "" {
					ctx.Response.Header.Set(fasthttp.HeaderContentEncoding, tc.appEncoding)
				}
				ctx.Response.Header.Set(fasthttp.HeaderETag, `"v1"`)
				tc.handler(ctx)
				WeakenETag(ctx)
			}, fasthttp.MethodGet, tc.path, fields...)
			t.Cleanup(func() { require.NoError(t, resp.CloseBodyStream()) })

			require.Equal(t, tc.wantStatus, resp.StatusCode())
			if tc.wantStatus == fasthttp.StatusOK {
				require.Equal(t, tc.wantEncoding, string(resp.Header.ContentEncoding()))
			}
			require.Equal(t, tc.wantETag, string(resp.Header.Peek(fasthttp.HeaderETag)))
		})
	}
}

// A second file sent for the same request drops the Content-Encoding that an earlier compressed file set, while keeping
// an encoding that the app set itself.
func Test_Handler_SecondFile(t *testing.T) {
	t.Parallel()
	img := photo(len(testPage))
	root := testRoot(t, map[string]string{
		"page.html": testPage,
		"photo.jpg": img,
	})
	handler := newHandler(testFS(t, root), newCopies(maxKept))

	for _, tc := range []struct {
		name         string
		appEncoding  string
		etag         string
		wantEncoding string
		wantETag     string
	}{
		{
			name: "stored file after compressed file drops stale Content-Encoding",
		},
		{
			name:         "app-set Content-Encoding is preserved on second file",
			appEncoding:  "br",
			wantEncoding: "br",
		},
		{
			name:     "stored file after compressed file keeps strong ETag",
			etag:     `"v2"`,
			wantETag: `"v2"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp := serve(func(ctx *fasthttp.RequestCtx) {
				handler(ctx)
				require.Equal(t, "gzip", string(ctx.Response.Header.ContentEncoding()))
				require.NoError(t, ctx.Response.CloseBodyStream())

				ctx.Request.SetRequestURI("/photo.jpg")
				if tc.appEncoding != "" {
					ctx.Response.Header.Set(fasthttp.HeaderContentEncoding, tc.appEncoding)
				}
				if tc.etag != "" {
					ctx.Response.Header.Set(fasthttp.HeaderETag, tc.etag)
				}
				handler(ctx)
				if tc.etag != "" {
					WeakenETag(ctx)
				}
			}, fasthttp.MethodGet, "/page.html", testEncoding, "gzip")
			t.Cleanup(func() { require.NoError(t, resp.CloseBodyStream()) })

			require.Equal(t, fasthttp.StatusOK, resp.StatusCode())
			require.Equal(t, tc.wantEncoding, string(resp.Header.ContentEncoding()))
			require.Equal(t, tc.wantETag, string(resp.Header.Peek(fasthttp.HeaderETag)))
			require.Equal(t, img, string(resp.Body()))
		})
	}
}

func Benchmark_Handler(b *testing.B) {
	root := testRoot(b, map[string]string{
		"page.html": testPage, "photo.jpg": photo(len(testPage)), "large.csv": strings.Repeat("1,2,3\n", maxFile/6),
	})
	for _, bc := range []struct {
		name, file string
		skipCache  bool
	}{
		{name: "page.html", file: "page.html"},
		{name: "photo.jpg", file: "photo.jpg"},
		{name: "page.html uncached", file: "page.html", skipCache: true},
		{name: "large.csv uncached", file: "large.csv", skipCache: true},
	} {
		files := testFS(b, root)
		files.SkipCache = bc.skipCache
		handler := Handler(files, true)
		b.Run(bc.name, func(b *testing.B) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Init(&fasthttp.Request{}, nil, discardLogger{})
			ctx.Request.SetRequestURI("/" + bc.file)
			ctx.Request.Header.Set(testEncoding, "gzip, deflate, br, zstd")
			b.ReportAllocs()
			for b.Loop() {
				handler(ctx)
				ctx.Response.Reset()
			}
		})
	}
}
