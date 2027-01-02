package etag

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer/answertest"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/compress"
	"github.com/gofiber/fiber/v3/middleware/static"
	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// etagTestHello is the handler most tests serve. Its body hashes to the ETag
// W/"13-1831710635".
func etagTestHello(c fiber.Ctx) error {
	return c.SendString("Hello, World!")
}

// etagTestApp returns an app that serves handler at GET / behind New(cfg).
func etagTestApp(handler fiber.Handler, cfg ...Config) *fiber.App {
	app := fiber.New()
	app.Use(New(cfg...))
	app.Get("/", handler)
	return app
}

// etagTestServe sends GET / through the fasthttp handler of app, which keeps a streamed response a stream.
func etagTestServe(app *fiber.App) *fasthttp.RequestCtx {
	fctx := &fasthttp.RequestCtx{}
	fctx.Request.Header.SetMethod(fiber.MethodGet)
	fctx.Request.SetRequestURI("/")
	app.Handler()(fctx)
	return fctx
}

func Test_ETag_Next(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Next: func(_ fiber.Ctx) bool { return true }}))

	apptest.Expect(t, app, "/", fiber.StatusNotFound)
}

func Test_ETag_SSE(t *testing.T) {
	t.Parallel()
	app := etagTestApp(func(c fiber.Ctx) error {
		c.Set(fiber.HeaderContentType, fiber.MIMETextEventStream)
		return c.SendString("data: hello\n\n")
	})

	resp := apptest.Expect(t, app, "/", fiber.StatusOK)
	require.Empty(t, resp.Header.Get(fiber.HeaderETag))

	require.Equal(t, "data: hello\n\n", apptest.Body(t, resp))
}

// failOnReadStream is a body stream whose Read fails, proving the middleware
// never materializes it.
type failOnReadStream struct{ readCalls int }

func (s *failOnReadStream) Read(_ []byte) (int, error) {
	s.readCalls++
	return 0, errors.New("stream should not be read")
}

// A stream of unknown length may never end, so hashing it would hold it; a sized one is still hashed.
func Test_ETag_StreamOfUnknownLength(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		contentType string
		size        int64
	}{
		"unknown length": {size: -1},
		// A real SSE stream must pass through untouched too: hashing the body would materialize the stream and break
		// real-time delivery. The charset exercises the media-type strip in IsEventStream.
		"event stream": {size: -1, contentType: fiber.MIMETextEventStream + "; charset=utf-8"},
		// Read for nothing, it would fill the memory.
		"longer than a tag can tell": {size: math.MaxUint32 + 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stream := &failOnReadStream{}
			fctx := etagTestServe(etagTestApp(func(c fiber.Ctx) error {
				if tc.contentType != "" {
					c.Set(fiber.HeaderContentType, tc.contentType)
				}
				c.Response().SetBodyStream(stream, int(tc.size))
				return nil
			}))

			require.Equal(t, fiber.StatusOK, fctx.Response.StatusCode())
			require.True(t, fctx.Response.IsBodyStream())
			require.Zero(t, stream.readCalls)
			require.Empty(t, string(fctx.Response.Header.Peek(fiber.HeaderETag)))
		})
	}

	t.Run("declared length", func(t *testing.T) {
		t.Parallel()
		fctx := etagTestServe(etagTestApp(func(c fiber.Ctx) error {
			c.Response().SetBodyStream(bytes.NewReader([]byte("hello")), 5)
			return nil
		}))

		require.Equal(t, string(GenerateWeak([]byte("hello"))), string(fctx.Response.Header.Peek(fiber.HeaderETag)))
	})

	t.Run("declared length with an ETag", func(t *testing.T) {
		t.Parallel()
		stream := &failOnReadStream{}
		fctx := etagTestServe(etagTestApp(func(c fiber.Ctx) error {
			c.Set(fiber.HeaderETag, `"v1"`)
			c.Response().SetBodyStream(stream, 5)
			return nil
		}))

		require.True(t, fctx.Response.IsBodyStream())
		require.Zero(t, stream.readCalls)
		require.Equal(t, `"v1"`, string(fctx.Response.Header.Peek(fiber.HeaderETag)))
	})
}

// The response of a net/http handler is tagged whatever its size, although the adaptor streams one of that size as long
// as no middleware in front needs all of it.
func Test_ETag_LargeNetHTTPResponse(t *testing.T) {
	t.Parallel()
	body := strings.Repeat("a", 2<<20)
	app := fiber.New()
	app.Use(New())
	app.Get("/", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) })
	resp := apptest.Expect(t, app, "/", fiber.StatusOK)
	require.Equal(t, string(GenerateWeak([]byte(body))), resp.Header.Get(fiber.HeaderETag))
}

// Body keeps a read error as the body, and an outer cache would store it under this ETag.
func Test_ETag_SizedStreamIsTaggedOnlyWhole(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		stream  func() io.Reader
		maxRead int
	}{
		"fails": {
			maxRead: 4,
			stream: func() io.Reader {
				return io.MultiReader(strings.NewReader("part"), iotest.ErrReader(errors.New("upstream reset")))
			},
		},
		"longer than declared": {
			maxRead: 64 << 10, // short of the whole MiB
			stream:  func() io.Reader { return strings.NewReader(strings.Repeat("x", 1<<20)) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var read strings.Builder
			app := etagTestApp(func(c fiber.Ctx) error { return c.SendStream(io.TeeReader(tc.stream(), &read), 10) })
			fctx := etagTestServe(app)

			require.Empty(t, fctx.Response.Header.Peek(fiber.HeaderETag))
			require.True(t, fctx.Response.IsBodyStream())
			require.Equal(t, 10, fctx.Response.Header.ContentLength())
			require.LessOrEqual(t, read.Len(), tc.maxRead)
		})
	}
}

// The middleware leaves a handler error, a status other than 200 and a response
// without a body alone.
func Test_ETag_PassThrough(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		handler fiber.Handler
		name    string
		status  int
	}{
		{func(_ fiber.Ctx) error { return fiber.ErrForbidden }, "skip error", fiber.StatusForbidden},
		{func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusCreated) }, "not status OK", fiber.StatusCreated},
		{func(_ fiber.Ctx) error { return nil }, "no body", fiber.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			apptest.Expect(t, etagTestApp(tc.handler), "/", tc.status)
		})
	}
}

// A GET with If-None-Match against a generated, a weak and a handler-set ETag:
// it is answered with the page unless the tag the client sends matches.
func Test_ETag_ConditionalGet(t *testing.T) {
	t.Parallel()
	for _, variant := range []struct {
		handler  fiber.Handler
		name     string
		tag      string // the ETag of the response, which matches when sent back
		nonMatch string
		cfg      []Config
	}{
		{name: "new etag", handler: etagTestHello, tag: `W/"13-1831710635"`, nonMatch: `W/"non-match"`},
		{
			name: "custom etag",
			handler: func(c fiber.Ctx) error {
				c.Set(fiber.HeaderETag, `"custom"`)
				if bytes.Equal(c.Request().Header.Peek(fiber.HeaderIfNoneMatch), []byte(`"custom"`)) {
					return c.SendStatus(fiber.StatusNotModified)
				}
				return c.SendString("Hello, World!")
			},
			tag:      `"custom"`,
			nonMatch: `"non-match"`,
		},
	} {
		t.Run(variant.name, func(t *testing.T) {
			t.Parallel()
			for _, tc := range []struct {
				name        string
				ifNoneMatch string
				status      int
			}{
				{name: "without HeaderIfNoneMatch", status: fiber.StatusOK},
				{name: "with HeaderIfNoneMatch and not matched", ifNoneMatch: variant.nonMatch, status: fiber.StatusOK},
				{name: "with HeaderIfNoneMatch and matched", ifNoneMatch: variant.tag, status: fiber.StatusNotModified},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					app := etagTestApp(variant.handler, variant.cfg...)

					ifNoneMatch := apptest.WithHeaderIf(fiber.HeaderIfNoneMatch, tc.ifNoneMatch)
					req := apptest.Req(fiber.MethodGet, "/", ifNoneMatch)
					resp := apptest.Expect(t, app, req, tc.status)

					if tc.status == fiber.StatusOK {
						require.Equal(t, variant.tag, resp.Header.Get(fiber.HeaderETag))
						return
					}

					require.Empty(t, apptest.BodyBytes(t, resp))
				})
			}
		})
	}
}

func Test_ETag_CustomEtagPut(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	app.Put("/", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderETag, `"custom"`)
		if !bytes.Equal(c.Request().Header.Peek(fiber.HeaderIfMatch), []byte(`"custom"`)) {
			return c.SendStatus(fiber.StatusPreconditionFailed)
		}
		return c.SendString("Hello, World!")
	})

	req := apptest.Req(fiber.MethodPut, "/", apptest.WithHeader(fiber.HeaderIfMatch, `"non-match"`))
	apptest.Expect(t, app, req, fiber.StatusPreconditionFailed)
}

func Benchmark_Etag(b *testing.B) {
	h := etagTestApp(etagTestHello).Handler()

	fctx := &fasthttp.RequestCtx{}
	fctx.Request.Header.SetMethod(fiber.MethodGet)
	fctx.Request.SetRequestURI("/")

	b.ReportAllocs()

	for b.Loop() {
		h(fctx)
	}

	require.Equal(b, 200, fctx.Response.Header.StatusCode())
	require.Equal(b, `W/"13-1831710635"`, string(fctx.Response.Header.Peek(fiber.HeaderETag)))
}

func Benchmark_Etag_Generate(b *testing.B) {
	for _, tc := range []struct {
		name string
		want string
		cfg  Config
	}{
		{name: "strong", want: `W/"13-1831710635"`}, // the names chart both values of Weak, which has no effect
		{name: "weak", cfg: Config{Weak: true}, want: `W/"13-1831710635"`},
	} {
		b.Run(tc.name, func(b *testing.B) {
			h := etagTestApp(etagTestHello, tc.cfg).Handler()
			fctx := &fasthttp.RequestCtx{}
			fctx.Request.Header.SetMethod(fiber.MethodGet)
			fctx.Request.SetRequestURI("/")
			h(fctx)
			require.Equal(b, fiber.StatusOK, fctx.Response.Header.StatusCode())
			require.Equal(b, tc.want, string(fctx.Response.Header.Peek(fiber.HeaderETag)))

			b.ReportAllocs()
			for b.Loop() {
				fctx.Response.Reset()
				h(fctx)
			}
		})
	}
}

func Test_ETag_WeakComparison(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name           string
		ifNoneMatch    string
		expectedStatus int
	}{
		{name: "weak client tag", ifNoneMatch: `W/"13-1831710635"`, expectedStatus: fiber.StatusNotModified},
		{name: "strong client tag", ifNoneMatch: `"13-1831710635"`, expectedStatus: fiber.StatusNotModified},
		{name: "match in list after weak tag", ifNoneMatch: `W/"non-match", "13-1831710635"`, expectedStatus: fiber.StatusNotModified},
		{name: "weak match in list", ifNoneMatch: `"non-match", W/"13-1831710635"`, expectedStatus: fiber.StatusNotModified},
		{name: "wildcard", ifNoneMatch: `*`, expectedStatus: fiber.StatusNotModified},
		{name: "no match in list", ifNoneMatch: `W/"non-match", "other"`, expectedStatus: fiber.StatusOK},
		{name: "unquoted tag never matches", ifNoneMatch: `13-1831710635`, expectedStatus: fiber.StatusOK},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := etagTestApp(etagTestHello)

			req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderIfNoneMatch, tc.ifNoneMatch))
			resp := apptest.Expect(t, app, req, tc.expectedStatus)

			require.Equal(t, `W/"13-1831710635"`, resp.Header.Get(fiber.HeaderETag))

			if tc.expectedStatus == fiber.StatusNotModified {
				b := apptest.BodyBytes(t, resp)
				require.Empty(t, b)
			}
		})
	}
}

func Test_ETag_IfNoneMatchOnlyForGetHead(t *testing.T) {
	t.Parallel()
	// RFC 9110 §13.1.2 reserves 304 for GET and HEAD, and §9.3.4 allows no validator of the answer to a PUT.
	const tag = `W/"13-1831710635"`
	testCases := []struct {
		method         string
		tag            string
		expectedStatus int
	}{
		{method: fiber.MethodGet, tag: tag, expectedStatus: fiber.StatusNotModified},
		{method: fiber.MethodHead, tag: tag, expectedStatus: fiber.StatusNotModified},
		{method: fiber.MethodPost, tag: tag, expectedStatus: fiber.StatusOK},
		{method: fiber.MethodPut, expectedStatus: fiber.StatusOK},
		{method: fiber.MethodPatch, tag: tag, expectedStatus: fiber.StatusOK},
		{method: fiber.MethodDelete, tag: tag, expectedStatus: fiber.StatusOK},
	}

	for _, tc := range testCases {
		t.Run(tc.method, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New())
			app.All("/", etagTestHello)

			req := apptest.Req(tc.method, "/", apptest.WithHeader(fiber.HeaderIfNoneMatch, tag))
			resp := apptest.Expect(t, app, req, tc.expectedStatus)
			require.Equal(t, tc.tag, resp.Header.Get(fiber.HeaderETag))

			body := apptest.BodyBytes(t, resp)
			if tc.expectedStatus == fiber.StatusOK {
				require.Equal(t, "Hello, World!", string(body))
			} else {
				require.Empty(t, body)
			}
		})
	}
}

// Test_ETag_IfMatch pins that an If-Match is judged ahead of If-None-Match (RFC 9110 Section 13.2.2) and strongly (Section 13.1.1): the
// middleware makes a weak tag, which no tag the request names matches, while "*" holds.
func Test_ETag_IfMatch(t *testing.T) {
	t.Parallel()
	const tag = `W/"13-1831710635"`
	gzipped := func(c fiber.Ctx) error {
		c.Set(fiber.HeaderContentEncoding, "gzip")
		return etagTestHello(c)
	}
	const modified = "Mon, 02 Jan 2006 15:04:05 GMT"
	dated := func(c fiber.Ctx) error {
		c.Set(fiber.HeaderLastModified, modified)
		return etagTestHello(c)
	}
	for _, tc := range []struct {
		handler fiber.Handler
		name    string
		method  string
		body    string
		fields  []string
		status  int
	}{
		{name: "the tag", fields: []string{fiber.HeaderIfMatch, tag}, status: 412},
		{name: "the strong form of the tag", fields: []string{fiber.HeaderIfMatch, strings.TrimPrefix(tag, "W/")}, status: 412},
		{name: "any representation", fields: []string{fiber.HeaderIfMatch, "*"}, status: 200, body: "Hello, World!"},
		{name: "another tag", fields: []string{fiber.HeaderIfMatch, `"other"`}, status: 412},
		{name: "another tag on a HEAD", method: fiber.MethodHead, fields: []string{fiber.HeaderIfMatch, `"other"`}, status: 412},
		{name: "another tag comes before a tag that is held", fields: []string{fiber.HeaderIfMatch, `"other"`, fiber.HeaderIfNoneMatch, tag}, status: 412},
		{name: "any representation, then a tag that is held", fields: []string{fiber.HeaderIfMatch, "*", fiber.HeaderIfNoneMatch, tag}, status: 304},
		{name: "another tag, the content coded", handler: gzipped, fields: []string{fiber.HeaderIfMatch, `"other"`}, status: 412},
		// Without an If-None-Match, the If-Modified-Since comes after an If-Match that holds (RFC 9110 §13.2.2).
		{name: "any representation, then the date of the response", handler: dated, fields: []string{fiber.HeaderIfMatch, "*", fiber.HeaderIfModifiedSince, modified}, status: 304},
		{name: "any representation, then a later date", handler: dated, fields: []string{fiber.HeaderIfMatch, "*", fiber.HeaderIfModifiedSince, "Tue, 03 Jan 2006 15:04:05 GMT"}, status: 304},
		{name: "any representation, then the date in the RFC 850 format", handler: dated, fields: []string{fiber.HeaderIfMatch, "*", fiber.HeaderIfModifiedSince, "Monday, 02-Jan-06 15:04:05 GMT"}, status: 304},
		{name: "any representation, then the date, on a HEAD", method: fiber.MethodHead, handler: dated, fields: []string{fiber.HeaderIfMatch, "*", fiber.HeaderIfModifiedSince, modified}, status: 304},
		{name: "any representation, then an earlier date", handler: dated, fields: []string{fiber.HeaderIfMatch, "*", fiber.HeaderIfModifiedSince, "Sun, 01 Jan 2006 15:04:05 GMT"}, status: 200, body: "Hello, World!"},
		{name: "any representation, then a date that is none", handler: dated, fields: []string{fiber.HeaderIfMatch, "*", fiber.HeaderIfModifiedSince, "yesterday"}, status: 200, body: "Hello, World!"},
		{name: "any representation, then a date, the response without one", fields: []string{fiber.HeaderIfMatch, "*", fiber.HeaderIfModifiedSince, modified}, status: 200, body: "Hello, World!"},
		{name: "any representation and a tag not held, then the date", handler: dated, fields: []string{fiber.HeaderIfMatch, "*", fiber.HeaderIfNoneMatch, `"other"`, fiber.HeaderIfModifiedSince, modified}, status: 200, body: "Hello, World!"},
		{name: "another tag, then the date", handler: dated, fields: []string{fiber.HeaderIfMatch, `"other"`, fiber.HeaderIfModifiedSince, modified}, status: 412},
		// The handler answers the date of a request without If-Match itself, so it is not judged here.
		{name: "the date alone", handler: dated, fields: []string{fiber.HeaderIfModifiedSince, modified}, status: 200, body: "Hello, World!"},
		// The method is performed before there is a tag to judge by, so only a GET or HEAD is refused.
		{name: "another tag on a POST", method: fiber.MethodPost, fields: []string{fiber.HeaderIfMatch, `"other"`}, status: 200, body: "Hello, World!"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New())
			handler := tc.handler
			if handler == nil {
				handler = etagTestHello
			}
			app.All("/", handler)

			req := apptest.Req(cmp.Or(tc.method, fiber.MethodGet), "/")
			for i := 0; i < len(tc.fields); i += 2 {
				req.Header.Set(tc.fields[i], tc.fields[i+1])
			}
			resp := apptest.ExpectBody(t, app, req, tc.status, tc.body)
			require.NotEmpty(t, resp.Header.Get(fiber.HeaderETag))
			if tc.status == fiber.StatusPreconditionFailed {
				// Nothing of the representation is sent, so nothing describes its content.
				require.Empty(t, resp.Header.Get(fiber.HeaderContentType))
				require.Empty(t, resp.Header.Get(fiber.HeaderContentEncoding))
			}
		})
	}
}

// Test_ETag_IfMatchRefusalWithholdsFreshness pins that the 412 does not carry the freshness the response it stands
// for is given, by its handler or by middleware around this one. No cache keys on If-Match, so a shared cache that
// stored the refusal under "public, max-age" would answer every client that asks for the page with it. What a guard
// said stays.
func Test_ETag_IfMatchRefusalWithholdsFreshness(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		cacheControl string // what the response is marked with
		refused      string // the Cache-Control of the 412
		around       bool   // by middleware around this one, once the handlers returned, instead of by the handler
	}{
		{name: "public freshness", cacheControl: "public, max-age=3600"},
		{name: "public freshness written around the middleware", cacheControl: "public, max-age=3600", around: true},
		{name: "a guard's say", cacheControl: "private, no-store", refused: "private, no-store"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mark := func(c fiber.Ctx) {
				c.Set(fiber.HeaderCacheControl, tc.cacheControl)
				c.Set(fiber.HeaderExpires, "Wed, 21 Oct 2099 07:28:00 GMT")
				c.Set("CDN-Cache-Control", "max-age=86400")
			}
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				if tc.around {
					mark(c)
				}
				return err
			})
			app.Use(New())
			app.Get("/", func(c fiber.Ctx) error {
				if !tc.around {
					mark(c)
				}
				return etagTestHello(c)
			})

			// The page itself goes out as the handler marked it.
			resp := apptest.ExpectBody(t, app, "/", fiber.StatusOK, "Hello, World!")
			require.Equal(t, tc.cacheControl, resp.Header.Get(fiber.HeaderCacheControl))
			require.NotEmpty(t, resp.Header.Get(fiber.HeaderExpires))

			refusal := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderIfMatch, `"other"`))
			resp = apptest.ExpectBody(t, app, refusal, fiber.StatusPreconditionFailed, "")
			require.Equal(t, tc.refused, resp.Header.Get(fiber.HeaderCacheControl))
			require.Empty(t, resp.Header.Get(fiber.HeaderExpires))
			require.Empty(t, resp.Header.Get("CDN-Cache-Control"))
			require.Equal(t, `W/"13-1831710635"`, resp.Header.Get(fiber.HeaderETag))
		})
	}
}

// Test_ETag_IfMatchOnAFile pins that a HEAD to SendFile behind the middleware is answered as the GET is (RFC 9110
// Section 9.3.2). The file server reads no file for a HEAD, so for one whose If-Match names a tag the file is read as
// for a GET, to have the tag made of it, and the server sends no content. A HEAD without If-Match is not read.
func Test_ETag_IfMatchOnAFile(t *testing.T) {
	t.Parallel()
	const content = "Hello, file!"
	path := filepath.Join(t.TempDir(), "f.txt")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	modified := time.Date(2006, time.January, 2, 15, 4, 5, 0, time.UTC)
	require.NoError(t, os.Chtimes(path, time.Time{}, modified))
	date, tag := modified.Format(http.TimeFormat), string(GenerateWeak([]byte(content)))
	app := fiber.New()
	app.Use(New())
	app.Get("/", func(c fiber.Ctx) error { return c.SendFile(path) })

	im, inm, ims := fiber.HeaderIfMatch, fiber.HeaderIfNoneMatch, fiber.HeaderIfModifiedSince
	for _, tc := range []struct {
		name     string
		fields   []string
		status   int
		tagged   bool
		headOnly bool
	}{
		{name: "the tag", fields: []string{im, tag}, status: 412, tagged: true},
		{name: "another tag", fields: []string{im, `"other"`}, status: 412, tagged: true},
		{name: "another tag, then the date", fields: []string{im, `"other"`, ims, date}, status: 412, tagged: true},
		{name: "the tag, then a tag that is held", fields: []string{im, tag, inm, tag}, status: 412, tagged: true},
		{name: "no condition", status: 200, headOnly: true},
		{name: "the date alone", fields: []string{ims, date}, status: 304, headOnly: true},
	} {
		for _, method := range []string{fiber.MethodGet, fiber.MethodHead} {
			if tc.headOnly && method == fiber.MethodGet {
				continue
			}
			t.Run(method+" "+tc.name, func(t *testing.T) {
				t.Parallel()
				req := apptest.Req(method, "/")
				for i := 0; i < len(tc.fields); i += 2 {
					req.Header.Set(tc.fields[i], tc.fields[i+1])
				}
				body := ""
				if method == fiber.MethodGet && tc.status == fiber.StatusOK {
					body = content
				}
				resp := apptest.ExpectBody(t, app, req, tc.status, body)
				if tc.tagged {
					require.Equal(t, tag, resp.Header.Get(fiber.HeaderETag))
				} else {
					require.Empty(t, resp.Header.Get(fiber.HeaderETag))
				}
				switch tc.status {
				case fiber.StatusOK:
					require.Equal(t, int64(len(content)), resp.ContentLength)
				case fiber.StatusPreconditionFailed:
					// A HEAD may name no other length than the GET (RFC 9110 Section 8.6), which is that of no content.
					require.Contains(t, []string{"", "0"}, resp.Header.Get(fiber.HeaderContentLength))
				}
			})
		}
	}
}

// Test_ETag_FileAnswersCarryTheTag pins that the 304 and the 206 of a file carry the ETag and the fields its 200 does
// (RFC 9110 Sections 15.4.5 and 15.3.7), also when a middleware between them gives the file another content.
func Test_ETag_FileAnswersCarryTheTag(t *testing.T) {
	t.Parallel()
	content := strings.Repeat("Hello, file! ", 500)
	path := filepath.Join(t.TempDir(), "f.txt")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	modified := time.Date(2006, time.January, 2, 15, 4, 5, 0, time.UTC)
	require.NoError(t, os.Chtimes(path, time.Time{}, modified))
	date := modified.Format(http.TimeFormat)

	guard := func(c fiber.Ctx) error {
		c.Set(fiber.HeaderCacheControl, "private, no-cache")
		return c.Next()
	}
	app := fiber.New()
	app.Use(New(), guard)
	app.Get("/file", func(c fiber.Ctx) error { return c.SendFile(path, fiber.SendFile{ByteRange: true, Compress: true}) })
	app.Get("/static", static.New(path, static.Config{ByteRange: true, MaxAge: 60}))
	app.Get("/compress", compress.New(), static.New(path, static.Config{ByteRange: true}))
	app.Get("/upper", func(c fiber.Ctx) error {
		if err := c.SendFile(path); err != nil {
			return err
		}
		return c.SendString(strings.ToUpper(content))
	})

	for _, tc := range []struct {
		target, coding, rangeField, body, contentRange string
		status                                         int
	}{
		{target: "/file", status: 304},
		{target: "/static", status: 304},
		{target: "/compress", coding: "gzip", status: 304},
		{target: "/upper", status: 304},
		{target: "/file", rangeField: "bytes=7-11", status: 206, body: "file!", contentRange: "bytes 7-11/6500"},
		{target: "/file", coding: "gzip", rangeField: "bytes=7-11", status: 206, body: "file!", contentRange: "bytes 7-11/6500"},
		{target: "/static", rangeField: "bytes=-6", status: 206, body: "file! ", contentRange: "bytes 6494-6499/6500"},
	} {
		t.Run(fmt.Sprintf("%s %d %s", tc.target, tc.status, tc.coding), func(t *testing.T) {
			t.Parallel()
			coding := tc.coding
			if tc.status == 206 {
				coding = "" // a part is one of the file as it is stored
			}
			whole := apptest.Expect(t, app, apptest.Req(fiber.MethodGet, tc.target, apptest.WithHeaderIf(fiber.HeaderAcceptEncoding, coding)), 200)
			// The file compress makes a stream of has no tag, so neither has its 304.
			require.Equal(t, tc.target != "/compress", whole.Header.Get(fiber.HeaderETag) != "")

			req := apptest.Req(fiber.MethodGet, tc.target, apptest.WithHeaderIf(fiber.HeaderAcceptEncoding, tc.coding), apptest.WithHeaderIf(fiber.HeaderRange, tc.rangeField))
			if tc.status == 304 {
				req.Header.Set(fiber.HeaderIfModifiedSince, date)
			} else {
				// The file is not read for its tag without a tag to compare.
				require.Empty(t, apptest.ExpectBody(t, app, req, tc.status, tc.body).Header.Get(fiber.HeaderETag))
				req.Header.Set(fiber.HeaderIfNoneMatch, `"other"`)
			}
			resp := apptest.ExpectBody(t, app, req, tc.status, tc.body)
			for _, name := range []string{fiber.HeaderETag, fiber.HeaderCacheControl, fiber.HeaderVary, fiber.HeaderLastModified} {
				require.Equal(t, whole.Header.Values(name), resp.Header.Values(name), name)
			}
			require.Equal(t, tc.contentRange, resp.Header.Get(fiber.HeaderContentRange))
		})
	}
}

// Test_ETag_PartThatAHandlerChanges pins that a 206 whose body a handler changed goes out without the tag of the file.
func Test_ETag_PartThatAHandlerChanges(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "f.txt")
	require.NoError(t, os.WriteFile(path, []byte("Hello, file!"), 0o600))
	app := etagTestApp(static.New(path, static.Config{ByteRange: true, ModifyResponse: func(c fiber.Ctx) error {
		return c.Send(bytes.ToUpper(c.Response().Body()))
	}}))
	req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderRange, "bytes=7-11"), apptest.WithHeader(fiber.HeaderIfNoneMatch, `"other"`))
	require.Empty(t, apptest.ExpectBody(t, app, req, fiber.StatusPartialContent, "FILE!").Header.Get(fiber.HeaderETag))
}

// Test_ETag_IfNoneMatchBeforeRangeOfAFile pins that a tag the client holds is answered 304 ahead of the Range (RFC 9110
// Section 13.2.2).
func Test_ETag_IfNoneMatchBeforeRangeOfAFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "f.txt")
	require.NoError(t, os.WriteFile(path, []byte("Hello, file!"), 0o600))
	tag := string(GenerateWeak([]byte("Hello, file!")))
	app := etagTestApp(func(c fiber.Ctx) error { return c.SendFile(path, fiber.SendFile{ByteRange: true}) })
	for _, tc := range []struct {
		noneMatch, body string
		status          int
	}{
		{noneMatch: tag, status: 304},
		{noneMatch: "*", status: 304},
		{noneMatch: `"other"`, status: 206, body: "file!"},
	} {
		t.Run(tc.noneMatch, func(t *testing.T) {
			t.Parallel()
			req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderRange, "bytes=7-11"), apptest.WithHeader(fiber.HeaderIfNoneMatch, tc.noneMatch))
			resp := apptest.ExpectBody(t, app, req, tc.status, tc.body)
			require.Equal(t, tag, resp.Header.Get(fiber.HeaderETag))
			require.Equal(t, tc.status == 206, resp.Header.Get(fiber.HeaderContentRange) != "")
		})
	}
}

// Test_ETag_IfMatchOnAnEmptyFile pins that the middleware judges the If-Match SendFile leaves to it for a file without
// content, of which it makes no tag, as SendFile does without the middleware: no tag the request names can match the
// file, so the request is refused with 412 before its If-Modified-Since is looked at (RFC 9110 Section 13.1.1 and
// Section 13.2.2), a HEAD as well, while "*" holds.
func Test_ETag_IfMatchOnAnEmptyFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "empty.txt")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	modified := time.Date(2006, time.January, 2, 15, 4, 5, 0, time.UTC)
	require.NoError(t, os.Chtimes(path, time.Time{}, modified))
	date := modified.Format(http.TimeFormat)
	app := fiber.New()
	app.Use(New())
	app.Get("/", func(c fiber.Ctx) error { return c.SendFile(path) })

	im, inm, ims := fiber.HeaderIfMatch, fiber.HeaderIfNoneMatch, fiber.HeaderIfModifiedSince
	for _, tc := range []struct {
		name   string
		fields []string
		status int
	}{
		{name: "a tag", fields: []string{im, `"other"`}, status: 412},
		{name: "a tag, then the date", fields: []string{im, `"other"`, ims, date}, status: 412},
		{name: "the wildcard", fields: []string{im, "*"}, status: 200},
		{name: "the wildcard, then the date", fields: []string{im, "*", ims, date}, status: 304},
		{name: "the date alone", fields: []string{ims, date}, status: 304},
		{name: "any tag held", fields: []string{inm, "*"}, status: 304},
	} {
		for _, method := range []string{fiber.MethodGet, fiber.MethodHead} {
			t.Run(method+" "+tc.name, func(t *testing.T) {
				t.Parallel()
				req := apptest.Req(method, "/")
				for i := 0; i < len(tc.fields); i += 2 {
					req.Header.Set(tc.fields[i], tc.fields[i+1])
				}
				resp := apptest.ExpectBody(t, app, req, tc.status, "")
				require.Empty(t, resp.Header.Get(fiber.HeaderETag), "no tag is made of no content")
			})
		}
	}
}

// Test_ETag_IfMatchOnAFileAHandlerChanges pins that the If-Match SendFile leaves to the middleware is judged by the
// response a handler between them makes of the file (RFC 9110 Section 13.1.1): the tag of the content it gives a file
// without any holds, and a response it takes the content of is refused, as a file without content is. A response
// without content that is no file is not judged, as the middleware makes no tag of it.
func Test_ETag_IfMatchOnAFileAHandlerChanges(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "empty.txt"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "f.txt"), []byte("file"), 0o600))
	app := fiber.New()
	app.Use(New())
	// A layout wraps every successful response, unless the request asks for the content to be taken away.
	app.Use(func(c fiber.Ctx) error {
		if err := c.Next(); err != nil || c.Response().StatusCode() != fiber.StatusOK {
			return err
		}
		if c.Query("strip") != "" {
			c.Response().ResetBody()
		} else {
			c.Response().SetBodyString("layout:" + string(c.Response().Body()))
		}
		return nil
	})
	app.Get("/file/:name", func(c fiber.Ctx) error { return c.SendFile(filepath.Join(dir, c.Params("name"))) })
	app.Get("/none", func(c fiber.Ctx) error { return c.SendString("") })

	wrapped, wrappedFile := string(GenerateWeak([]byte("layout:"))), string(GenerateWeak([]byte("layout:file")))
	get, head := fiber.MethodGet, fiber.MethodHead
	for _, tc := range []struct {
		method, target, ifMatch string
		body, tag               string // the content and the ETag the response carries
		status                  int
	}{
		{method: get, target: "/file/empty.txt", ifMatch: "*", status: 200, body: "layout:", tag: wrapped},
		{method: head, target: "/file/empty.txt", ifMatch: wrapped, status: 412, tag: wrapped},
		{method: get, target: "/file/empty.txt", ifMatch: `"other"`, status: 412, tag: wrapped},
		{method: get, target: "/file/f.txt", ifMatch: wrappedFile, status: 412, tag: wrappedFile},
		{method: get, target: "/file/f.txt?strip=1", ifMatch: string(GenerateWeak([]byte("file"))), status: 412},
		{method: head, target: "/file/f.txt?strip=1", ifMatch: `"other"`, status: 412},
		{method: get, target: "/file/f.txt?strip=1", ifMatch: "*", status: 200},
		{method: get, target: "/none?strip=1", ifMatch: `"other"`, status: 200},
	} {
		t.Run(tc.method+" "+tc.target+" "+tc.ifMatch, func(t *testing.T) {
			t.Parallel()
			req := apptest.Req(tc.method, tc.target, apptest.WithHeader(fiber.HeaderIfMatch, tc.ifMatch))
			resp := apptest.ExpectBody(t, app, req, tc.status, tc.body)
			require.Equal(t, tc.tag, resp.Header.Get(fiber.HeaderETag))
		})
	}
}

// Test_ETag_IfMatchWildcardOnSeveralLines pins that the lines of an If-Match are read as one list: an empty element
// is skipped (RFC 9110 Section 5.6.1.2) and a wildcard sent twice counts once, whether names are normalized or not.
func Test_ETag_IfMatchWildcardOnSeveralLines(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		body   string
		lines  []string // the values of the If-Match lines, in order
		status int
	}{
		{name: "the wildcard, then an empty line", lines: []string{"*", ""}, status: 200, body: "Hello, World!"},
		{name: "the wildcard on two lines", lines: []string{"*", "*"}, status: 200, body: "Hello, World!"},
		{name: "an empty line, then the wildcard", lines: []string{"", "*"}, status: 200, body: "Hello, World!"},
		{name: "the wildcard beside another tag", lines: []string{"*", `"other"`}, status: 412},
	} {
		for _, disable := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, DisableHeaderNormalizing %v", tc.name, disable), func(t *testing.T) {
				t.Parallel()
				app := fiber.New(fiber.Config{DisableHeaderNormalizing: disable})
				app.Use(New())
				app.Get("/", etagTestHello)

				req := apptest.Req(fiber.MethodGet, "/")
				for _, line := range tc.lines {
					req.Header.Add(fiber.HeaderIfMatch, line)
				}
				apptest.ExpectBody(t, app, req, tc.status, tc.body)
			})
		}
	}
}

func Test_ETag_SplitIfNoneMatch(t *testing.T) {
	t.Parallel()
	app := etagTestApp(etagTestHello)

	resp := apptest.Do(t, app, "/")
	generated := resp.Header.Get(fiber.HeaderETag)
	require.NotEmpty(t, generated)

	req := httptest.NewRequest(fiber.MethodGet, "/", http.NoBody)
	req.Header.Add(fiber.HeaderIfNoneMatch, `"other"`)
	req.Header.Add(fiber.HeaderIfNoneMatch, generated)
	apptest.Expect(t, app, req, fiber.StatusNotModified)
}

// Test_ETag_HandlerETagWithoutNormalizing covers a handler's own ETag under
// DisableHeaderNormalizing, set through c.Set and under every spelling of the
// name: the middleware must keep it and add no second ETag line.
func Test_ETag_HandlerETagWithoutNormalizing(t *testing.T) {
	t.Parallel()
	// Without a spelling the handler sets its ETag through c.Set.
	for _, tc := range []struct{ name, spelling, etag string }{
		{"c.Set", "", `"custom"`},
		{"ETag", "ETag", `"upstream"`},
		{"Etag", "Etag", `"upstream"`},
		{"etag", "etag", `"upstream"`},
		{"ETAG", "ETAG", `"upstream"`},
		{"eTaG", "eTaG", `"upstream"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
			app.Use(New())
			app.Get("/", func(c fiber.Ctx) error {
				if tc.spelling == "" {
					c.Set("ETag", tc.etag)
				} else {
					c.Response().Header.Set(tc.spelling, tc.etag)
				}
				return c.SendString("Hello, World!")
			})

			fctx := &fasthttp.RequestCtx{}
			fctx.Request.SetRequestURI("/")
			fctx.Request.Header.SetMethod(fiber.MethodGet)
			fctx.Request.Header.DisableNormalizing()
			fctx.Response.Header.DisableNormalizing()
			app.Handler()(fctx)

			var lines []string
			for k, v := range fctx.Response.Header.All() {
				if utils.EqualFold(string(k), fiber.HeaderETag) {
					lines = append(lines, string(v))
				}
			}
			require.Equal(t, []string{tc.etag}, lines)
		})
	}
}

// A response whose store stopped normalizing, as a proxy client with
// DisableHeaderNamesNormalizing reads one, keeps its tag under the name Etag.
func Test_ETag_HandlerETagInNonNormalizingStore(t *testing.T) {
	t.Parallel()
	app := etagTestApp(func(c fiber.Ctx) error {
		c.Response().Header.DisableNormalizing()
		c.Response().Header.Set("Etag", `"upstream"`)
		return c.SendString("Hello, World!")
	})

	resp := apptest.Expect(t, app, "/", fiber.StatusOK)
	require.Equal(t, []string{`"upstream"`}, resp.Header.Values(fiber.HeaderETag))
}

func Test_Generate_MatchesCRC(t *testing.T) {
	t.Parallel()
	tab := crc32.MakeTable(0xD5828281)
	r := rand.New(rand.NewPCG(1, 2))
	check := func(n int) {
		body := make([]byte, n)
		for i := range body {
			body[i] = byte(r.UintN(256))
		}
		want := `"` + strconv.Itoa(n) + "-" + strconv.FormatUint(uint64(crc32.Checksum(body, tab)), 10) + `"`
		require.Equal(t, want, string(Generate(body)), "length %d", n)
		require.Equal(t, "W/"+want, string(tagFile(bytes.NewReader(body), n)), "length %d", n)
		require.Nil(t, tagFile(bytes.NewReader(body), n+1), "length %d", n)
	}
	for n := range 300 {
		check(n)
	}
	for _, n := range []int{1 << 10, 4<<10 + 3, 64<<10 - 1, 64 << 10, 64<<10 + 3, 200<<10 + 5} {
		check(n)
	}
}

func Test_Generate_WeakAndOwnership(t *testing.T) {
	t.Parallel()
	maxUintLen := len(appendUint(nil, math.MaxUint32))
	require.Equal(t, maxTagLen, len(`W/"`)+maxUintLen+len("-")+maxUintLen+len(`"`))

	for _, tc := range []struct {
		name string
		want string
		body []byte
	}{
		{name: "nil body", want: `"0-0"`},
		{name: "empty body", body: []byte{}, want: `"0-0"`},
		{name: "single byte", body: []byte("a"), want: `"1-613195939"`},
		{name: "hello", body: []byte("Hello, World!"), want: `"13-1831710635"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			input := slices.Clone(tc.body)
			strong := Generate(input)
			strong2 := Generate(input)
			weak := GenerateWeak(input)
			weak2 := GenerateWeak(input)
			require.Equal(t, tc.want, string(strong))
			require.Equal(t, "W/"+tc.want, string(weak))

			// Mutating the input or returned slices must not affect other tags.
			if len(input) > 0 {
				input[0] ^= 0xff
			}
			require.Equal(t, tc.want, string(strong))
			require.Equal(t, "W/"+tc.want, string(weak))

			strong[0] = 'X'
			require.Equal(t, tc.want, string(strong2))
			require.Equal(t, "W/"+tc.want, string(weak))

			weak[0] = 'Y'
			require.Equal(t, "W/"+tc.want, string(weak2))
		})
	}
}

// Test_ETag_MatchesGenerate pins that the tag is the weak one of GenerateWeak, whatever Config.Weak says.
func Test_ETag_MatchesGenerate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{name: "empty"},
		{name: "single byte", body: []byte("a")},
		{name: "hello", body: []byte("Hello, World!")},
		{name: "1KiB", body: bytes.Repeat([]byte("fiber-etag-"), 100)},
	} {
		for _, weak := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, Weak %v", tc.name, weak), func(t *testing.T) {
				t.Parallel()
				app := etagTestApp(func(c fiber.Ctx) error { return c.Send(tc.body) }, Config{Weak: weak})

				resp := apptest.ExpectBody(t, app, "/", fiber.StatusOK, string(tc.body))
				if len(tc.body) == 0 {
					require.Empty(t, resp.Header.Get(fiber.HeaderETag))
					return
				}

				want := string(GenerateWeak(tc.body))
				require.Equal(t, want, resp.Header.Get(fiber.HeaderETag))

				req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderIfNoneMatch, want))
				notMod := apptest.ExpectBody(t, app, req, fiber.StatusNotModified, "")
				require.Equal(t, want, notMod.Header.Get(fiber.HeaderETag))
			})
		}
	}
}

// Sequential: apptest.FewestAllocs wraps testing.AllocsPerRun, which panics in a parallel test.
func Test_ETag_DoesNotAllocate(t *testing.T) {
	for _, tc := range []struct {
		name        string
		ifNoneMatch string
		want        string
		status      int
	}{
		{name: "200", want: `W/"13-1831710635"`, status: fiber.StatusOK},
		{name: "304", ifNoneMatch: `W/"13-1831710635"`, want: `W/"13-1831710635"`, status: fiber.StatusNotModified},
	} {
		h := etagTestApp(etagTestHello).Handler()
		fctx := &fasthttp.RequestCtx{}
		fctx.Request.Header.SetMethod(fiber.MethodGet)
		fctx.Request.SetRequestURI("/")
		if tc.ifNoneMatch != "" {
			fctx.Request.Header.Set(fiber.HeaderIfNoneMatch, tc.ifNoneMatch)
		}
		h(fctx)
		require.Equal(t, tc.status, fctx.Response.Header.StatusCode(), tc.name)
		require.Equal(t, tc.want, string(fctx.Response.Header.Peek(fiber.HeaderETag)), tc.name)

		// The fewest of many single runs: under -race sync.Pool drops items at random, so averages vary.
		allocs := apptest.FewestAllocs(200, 1, func() {
			fctx.Response.Reset()
			h(fctx)
		})
		require.Zero(t, allocs, tc.name)
	}
}

func Benchmark_Generate(b *testing.B) {
	for _, size := range []int{13, 100, 1 << 10, 10 << 10, 100 << 10} {
		body := bytes.Repeat([]byte("0123456789abcdef"), size/16+1)[:size]
		b.Run(utils.FormatInt(int64(size))+"B", func(b *testing.B) {
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				_ = Generate(body)
			}
		})
	}
}

func Benchmark_GenerateWeak(b *testing.B) {
	body := []byte("Hello, World!")
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		_ = GenerateWeak(body)
	}
}

func Test_ETag_TimedOutResponse(t *testing.T) {
	t.Parallel()
	answertest.Run(t, &answertest.Case{New: func() fiber.Handler { return New() }, Changes: "Etag"})
}
