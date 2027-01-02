package compress

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"testing/iotest"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer/answertest"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/fiber/v3/middleware/cache"
	"github.com/gofiber/fiber/v3/middleware/etag"
	"github.com/gofiber/fiber/v3/middleware/idempotency"
	"github.com/gofiber/fiber/v3/middleware/static"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

var filedata []byte

var testConfig = fiber.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true}

func init() {
	dat, err := os.ReadFile("../../README.md")
	if err != nil {
		panic(err)
	}
	filedata = dat
}

// compressTestApp returns an app that serves handler at GET / behind the
// compress middleware, configured with cfg when one is given.
func compressTestApp(handler fiber.Handler, cfg ...Config) *fiber.App {
	app := fiber.New()
	app.Use(New(cfg...))
	app.Get("/", handler)
	return app
}

// compressTestGet sends GET / to app, with Accept-Encoding set to
// acceptEncoding unless that is empty, and returns the response.
func compressTestGet(t *testing.T, app *fiber.App, acceptEncoding string, opts ...apptest.Option) *http.Response {
	t.Helper()

	req := apptest.Req(fiber.MethodGet, "/", append(opts, apptest.WithHeaderIf(fiber.HeaderAcceptEncoding, acceptEncoding))...)
	return apptest.Do(t, app, req, testConfig)
}

// acceptGzip makes a request accept gzip.
var acceptGzip = apptest.WithHeader(fiber.HeaderAcceptEncoding, "gzip")

// compressTestSendReadme is the handler of the tests that need a response large
// enough to be compressed: it sends the README as text.
func compressTestSendReadme(c fiber.Ctx) error {
	c.Set(fiber.HeaderContentType, fiber.MIMETextPlainCharsetUTF8)
	return c.Send(filedata)
}

// compressTestSendUntypedReadme sends the README and leaves the Content-Type to
// its default.
func compressTestSendUntypedReadme(c fiber.Ctx) error {
	return c.Send(filedata)
}

// compressTestExpectEncoding asserts that resp is a 200 response whose
// Content-Encoding is encoding ("" for none) and whose body is smaller than the
// README when it is encoded, as large as the README when it is not.
func compressTestExpectEncoding(t *testing.T, resp *http.Response, encoding string) {
	t.Helper()

	require.Equal(t, fiber.StatusOK, resp.StatusCode, "Status code")
	require.Equal(t, encoding, resp.Header.Get(fiber.HeaderContentEncoding))

	body := apptest.BodyBytes(t, resp)
	if encoding == "" {
		// Validate the file size is not shrunk
		require.Len(t, body, len(filedata))
	} else {
		// Validate that the file size has shrunk
		require.Less(t, len(body), len(filedata), "Compressed size should be smaller than original")
	}
}

func Test_Compress_Algorithms(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		handler  fiber.Handler
		name     string
		encoding string
	}{
		// Only gzip sets the Content-Type explicitly, the other codings rely on the default.
		{name: "gzip", encoding: "gzip", handler: compressTestSendReadme},
		{name: "deflate", encoding: "deflate", handler: compressTestSendUntypedReadme},
		{name: "brotli", encoding: "br", handler: compressTestSendUntypedReadme},
		{name: "zstd", encoding: "zstd", handler: compressTestSendUntypedReadme},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := compressTestApp(tc.handler)

			compressTestExpectEncoding(t, compressTestGet(t, app, tc.encoding), tc.encoding)
		})
	}
}

// Test_Compress_InlineCompression checks that a response is the same whichever goroutine compresses it. app.Test
// serves the request through the app's server, which is where fasthttp reads the option.
func Test_Compress_InlineCompression(t *testing.T) {
	t.Parallel()
	for _, encoding := range []string{"gzip", "deflate", "br", "zstd"} {
		t.Run(encoding, func(t *testing.T) {
			t.Parallel()
			get := func(inline bool) (http.Header, []byte) { //nolint:revive // flag-parameter: the option under test
				app := fiber.New(fiber.Config{InlineCompression: inline, DisableDefaultDate: true})
				app.Use(New())
				app.Get("/", compressTestSendReadme)
				resp := compressTestGet(t, app, encoding)
				require.Equal(t, fiber.StatusOK, resp.StatusCode)
				return resp.Header, apptest.BodyBytes(t, resp)
			}

			wantHeader, wantBody := get(false)
			require.Equal(t, encoding, wantHeader.Get(fiber.HeaderContentEncoding))
			require.Less(t, len(wantBody), len(filedata))

			header, body := get(true)
			require.Equal(t, wantHeader, header)
			require.Equal(t, wantBody, body)
		})
	}
}

func Test_Compress_Different_Level(t *testing.T) {
	t.Parallel()
	levels := []Level{LevelDefault, LevelBestSpeed, LevelBestCompression}
	algorithms := []string{"gzip", "deflate", "br", "zstd"}

	for _, algo := range algorithms {
		for _, level := range levels {
			t.Run(fmt.Sprintf("%s_level %d", algo, level), func(t *testing.T) {
				t.Parallel()
				app := compressTestApp(compressTestSendReadme, Config{Level: level})

				compressTestExpectEncoding(t, compressTestGet(t, app, algo), algo)
			})
		}
	}
}

func Test_Compress_Disabled(t *testing.T) {
	t.Parallel()
	app := compressTestApp(compressTestSendUntypedReadme, Config{Level: LevelDisabled})

	compressTestExpectEncoding(t, compressTestGet(t, app, "br"), "")
}

func Test_Compress_Vary(t *testing.T) {
	t.Parallel()
	// Accept-Encoding joins the Vary header of every response the middleware
	// handles, whether it compresses it or skips it, unless the handler's own
	// Vary already covers it ("*", or a list naming Accept-Encoding).
	for _, tc := range []struct {
		name string
		// contentEncoding and vary are the headers the handler sets, when not
		// empty. The response keeps the former and carries wantVary as its Vary.
		contentEncoding string
		vary            string
		wantVary        string
		// varyLines are added as separate Vary field lines; the response then
		// carries wantVaryLines.
		varyLines     []string
		wantVaryLines []string
		// rangeRequest adds a Range header to the request, which makes the
		// middleware skip it. noAcceptEncoding leaves Accept-Encoding out of it.
		rangeRequest     bool
		noAcceptEncoding bool
		compressed       bool
	}{
		{name: "adds_vary_header", wantVary: "Accept-Encoding"},
		{name: "vary_star", vary: "*", wantVary: "*"},
		{name: "vary_list_star", vary: "User-Agent, *", wantVary: "User-Agent, *"},
		{name: "vary_similar_substring", vary: "Accept-Encoding2", wantVary: "Accept-Encoding2, Accept-Encoding"},
		{name: "content_encoding_set_vary_star", contentEncoding: "gzip", vary: "*", wantVary: "*"},
		{name: "content_encoding_set_vary_list_star", contentEncoding: "gzip", vary: "User-Agent, *", wantVary: "User-Agent, *"},
		{name: "content_encoding_set_vary_similar_substring", contentEncoding: "gzip", vary: "Accept-Encoding2", wantVary: "Accept-Encoding2, Accept-Encoding"},
		{name: "range", rangeRequest: true, wantVary: "Accept-Encoding"},
		{name: "range_no_accept_encoding", rangeRequest: true, noAcceptEncoding: true, wantVary: "Accept-Encoding"},
		{name: "range_vary_star", rangeRequest: true, vary: "*", wantVary: "*"},
		{name: "range_vary_similar_substring", rangeRequest: true, vary: "Accept-Encoding2", wantVary: "Accept-Encoding2, Accept-Encoding"},
		{name: "compressed", compressed: true, wantVary: "Accept-Encoding"},
		{name: "compressed_vary_star", compressed: true, vary: "*", wantVary: "*"},
		{name: "compressed_vary_list_star", compressed: true, vary: "User-Agent, *", wantVary: "User-Agent, *"},
		{name: "compressed_vary_lowercase", compressed: true, vary: "accept-encoding", wantVary: "accept-encoding"},
		{name: "compressed_vary_other", compressed: true, vary: "User-Agent", wantVary: "User-Agent, Accept-Encoding"},
		{
			name: "vary_two_lines", noAcceptEncoding: true, varyLines: []string{"Origin", "Accept-Language"},
			wantVaryLines: []string{"Origin,Accept-Language, Accept-Encoding"},
		},
		{name: "vary_two_lines_star", noAcceptEncoding: true, varyLines: []string{"Origin", "*"}, wantVaryLines: []string{"Origin", "*"}},
		{
			name: "compressed_vary_two_lines", compressed: true, varyLines: []string{"Origin", "Accept-Language"},
			wantVaryLines: []string{"Origin,Accept-Language, Accept-Encoding"},
		},
		{name: "compressed_vary_two_lines_star", compressed: true, varyLines: []string{"Origin", "*"}, wantVaryLines: []string{"Origin,*"}},
		{
			name: "compressed_vary_empty_line_then_origin", compressed: true, varyLines: []string{"", "Origin"},
			wantVaryLines: []string{",Origin, Accept-Encoding"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := compressTestApp(func(c fiber.Ctx) error {
				if tc.contentEncoding != "" {
					c.Set(fiber.HeaderContentEncoding, tc.contentEncoding)
				}
				if tc.vary != "" {
					c.Set(fiber.HeaderVary, tc.vary)
				}
				for _, line := range tc.varyLines {
					c.Response().Header.Add(fiber.HeaderVary, line)
				}
				if tc.compressed {
					return compressTestSendUntypedReadme(c)
				}
				return c.SendString("hello")
			})

			acceptEncoding := "gzip"
			if tc.noAcceptEncoding {
				acceptEncoding = ""
			}
			var opts []apptest.Option
			if tc.rangeRequest {
				opts = append(opts, apptest.WithHeader(fiber.HeaderRange, "bytes=0-1"))
			}

			wantEncoding := tc.contentEncoding
			if tc.compressed {
				wantEncoding = "gzip"
			}
			resp := compressTestGet(t, app, acceptEncoding, opts...)
			require.Equal(t, wantEncoding, resp.Header.Get(fiber.HeaderContentEncoding))
			if tc.wantVaryLines != nil {
				require.Equal(t, tc.wantVaryLines, resp.Header.Values(fiber.HeaderVary))
			} else {
				require.Equal(t, tc.wantVary, resp.Header.Get(fiber.HeaderVary))
			}
		})
	}
}

// Test_Compress_Vary_AnySpelling pins that a Vary stays which the handler wrote in lower case under
// DisableHeaderNormalizing: without it, a shared cache hands the response of one tenant to all of them.
func Test_Compress_Vary_AnySpelling(t *testing.T) {
	t.Parallel()
	for name, send := range map[string]fiber.Handler{
		"compressed": compressTestSendReadme,
		"too short":  func(c fiber.Ctx) error { return c.SendString("short") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
			app.Use(New())
			app.Get("/", func(c fiber.Ctx) error {
				c.Set("vary", "x-tenant")
				return send(c)
			})
			require.Equal(t, []string{"x-tenant, Accept-Encoding"}, compressTestGet(t, app, "gzip").Header.Values(fiber.HeaderVary))
		})
	}
}

// In a store that does not normalize, Vary lines in another case than the
// canonical spelling are still joined with Accept-Encoding.
func Test_Compress_VaryAsSpelled(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"vary", "Vary"} {
		for _, disable := range []bool{true, false} {
			for _, compressed := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s, DisableHeaderNormalizing %v, compressed %v", name, disable, compressed), func(t *testing.T) {
					t.Parallel()
					app := fiber.New(fiber.Config{DisableHeaderNormalizing: disable})
					app.Use(New())
					app.Get("/", func(c fiber.Ctx) error {
						c.Response().Header.DisableNormalizing()
						c.Set(name, "Origin")
						if compressed {
							return compressTestSendReadme(c)
						}
						return c.SendString("hello")
					})
					resp := compressTestGet(t, app, "gzip")
					wantEncoding := ""
					if compressed {
						wantEncoding = "gzip"
					}
					require.Equal(t, wantEncoding, resp.Header.Get(fiber.HeaderContentEncoding))
					require.Equal(t, []string{"Origin, Accept-Encoding"}, resp.Header.Values(fiber.HeaderVary))
				})
			}
		}
	}
}

func Test_Compress_Vary_KeepsHeaderOrder(t *testing.T) {
	t.Parallel()
	app := compressTestApp(func(c fiber.Ctx) error {
		c.Set(fiber.HeaderVary, "Origin")
		c.Response().Header.Add(fiber.HeaderLink, "</a>; rel=preload")
		c.Response().Header.Add(fiber.HeaderLink, "</b>; rel=preload")
		return compressTestSendUntypedReadme(c)
	})

	resp := compressTestGet(t, app, "gzip")
	require.Equal(t, "gzip", resp.Header.Get(fiber.HeaderContentEncoding))
	require.Equal(t, "Origin, Accept-Encoding", resp.Header.Get(fiber.HeaderVary))
	require.Equal(t, []string{"</a>; rel=preload", "</b>; rel=preload"}, resp.Header.Values(fiber.HeaderLink))
}

func Test_Compress_RespectsBodyLimitOnCompressedRequestBody(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{BodyLimit: 40})
	app.Use(New())
	app.Post("/", func(c fiber.Ctx) error { return c.Send(c.Body()) })

	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	_, err := gz.Write([]byte(strings.Repeat("a", 256)))
	require.NoError(t, err)
	require.NoError(t, gz.Flush())
	require.NoError(t, gz.Close())

	req := httptest.NewRequest(fiber.MethodPost, "/", bytes.NewReader(b.Bytes()))
	req.Header.Set(fiber.HeaderContentEncoding, fiber.StrGzip)
	req.Header.Set(fiber.HeaderContentType, fiber.MIMETextPlain)
	req.Header.Set(fiber.HeaderAcceptEncoding, fiber.StrIdentity)

	resp := apptest.Do(t, app, req, testConfig)
	require.Equal(t, fiber.StatusRequestEntityTooLarge, resp.StatusCode)

	require.Equal(t, fasthttp.ErrBodyTooLarge.Error(), apptest.Body(t, resp))
}

// Test_Compress_ETag covers what happens to the ETag a handler set: a strong
// one is made weak on a compressed body, whose bytes it no longer names, a weak
// one and a strong one on a response that was not compressed stay as they are.
func Test_Compress_ETag(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		handler      fiber.Handler
		name         string
		wantEncoding string
		wantETag     string
		wantBody     string // "" for a body that is not compared
	}{
		{
			name: "strong ETag is made weak", wantEncoding: "gzip", wantETag: "W/\"abc\"",
			handler: func(c fiber.Ctx) error {
				c.Set(fiber.HeaderETag, "\"abc\"")
				return compressTestSendReadme(c)
			},
		},
		{
			name: "weak ETag is unchanged", wantEncoding: "gzip", wantETag: "W/\"abc\"",
			handler: func(c fiber.Ctx) error {
				c.Set(fiber.HeaderETag, "W/\"abc\"")
				return compressTestSendReadme(c)
			},
		},
		{
			name: "strong ETag is unchanged when not compressed", wantETag: "\"abc\"",
			handler: func(c fiber.Ctx) error {
				c.Set(fiber.HeaderETag, "\"abc\"")
				return c.SendString("tiny")
			},
		},
		{
			name: "Content-Encoding set by the handler skips the middleware", wantEncoding: "gzip", wantETag: "\"abc\"",
			wantBody: "hello",
			handler: func(c fiber.Ctx) error {
				c.Set(fiber.HeaderContentEncoding, "gzip")
				c.Set(fiber.HeaderETag, "\"abc\"")
				return c.SendString("hello")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp := compressTestGet(t, compressTestApp(tc.handler), "gzip")
			body := apptest.BodyBytes(t, resp)
			require.Equal(t, tc.wantEncoding, resp.Header.Get(fiber.HeaderContentEncoding))
			require.Equal(t, "Accept-Encoding", resp.Header.Get(fiber.HeaderVary))
			if tc.wantBody != "" {
				require.Equal(t, tc.wantBody, string(body))
			}
			require.Equal(t, tc.wantETag, resp.Header.Get(fiber.HeaderETag))
		})
	}
}

// In a store that does not normalize, whether DisableHeaderNormalizing or the
// response itself turned that off, a strong ETag set in another case than the
// canonical one is still made weak on the compressed body, and the
// response carries that one line.
func Test_Compress_ETagAsSpelled(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"etag", "Etag"} {
		for _, disable := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, DisableHeaderNormalizing %v", name, disable), func(t *testing.T) {
				t.Parallel()
				app := fiber.New(fiber.Config{DisableHeaderNormalizing: disable})
				app.Use(New())
				app.Get("/", func(c fiber.Ctx) error {
					c.Response().Header.DisableNormalizing()
					c.Set(name, "\"orig\"")
					return compressTestSendReadme(c)
				})
				resp := compressTestGet(t, app, "gzip")
				require.Equal(t, "gzip", resp.Header.Get(fiber.HeaderContentEncoding))
				require.Equal(t, []string{`W/"orig"`}, resp.Header.Values(fiber.HeaderETag))
			})
		}
	}
}

// The compressed response carries one weak tag when etag.New(), which writes the name as Etag under
// DisableHeaderNormalizing, runs behind it, and when a weak line comes before the strong one.
func Test_Compress_ETagWeakenedOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		setup func(app *fiber.App)
		name  string
		want  string
	}{
		{name: "etag middleware behind", want: string(etag.GenerateWeak(filedata)), setup: func(app *fiber.App) {
			app.Use(etag.New())
			app.Get("/", compressTestSendReadme)
		}},
		{name: "weak line before a strong one", want: `W/"old"`, setup: func(app *fiber.App) {
			app.Get("/", func(c fiber.Ctx) error {
				c.Response().Header.Add("etag", `W/"old"`)
				c.Response().Header.Add(fiber.HeaderETag, `"old"`)
				return compressTestSendReadme(c)
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
			app.Use(New())
			tc.setup(app)
			resp := compressTestGet(t, app, "gzip")
			require.Equal(t, "gzip", resp.Header.Get(fiber.HeaderContentEncoding))
			require.Equal(t, []string{tc.want}, resp.Header.Values(fiber.HeaderETag))
		})
	}
}

// compressTestHead sends HEAD / to app, accepting gzip, and returns the response.
func compressTestHead(t *testing.T, app *fiber.App, opts ...apptest.Option) *http.Response {
	t.Helper()

	return apptest.Do(t, app, apptest.Req(fiber.MethodHead, "/", append(opts, acceptGzip)...), testConfig)
}

// A HEAD carries the fields the GET would (RFC 9110 Section 9.3.2): the coding, the length and the tag of the
// encoded content, which is not sent.
func Test_Compress_Head_MatchesGet(t *testing.T) {
	t.Parallel()
	app := compressTestApp(func(c fiber.Ctx) error {
		c.Set(fiber.HeaderETag, "\"abc\"")
		return c.Send(filedata)
	})

	getResp := compressTestGet(t, app, "gzip")
	body := apptest.BodyBytes(t, getResp)
	require.Equal(t, "gzip", getResp.Header.Get(fiber.HeaderContentEncoding))

	headResp := compressTestHead(t, app)
	require.Empty(t, apptest.BodyBytes(t, headResp))
	require.Equal(t, fiber.StatusOK, headResp.StatusCode)
	require.Equal(t, "gzip", headResp.Header.Get(fiber.HeaderContentEncoding))
	require.Equal(t, strconv.Itoa(len(body)), headResp.Header.Get(fiber.HeaderContentLength))
	require.Equal(t, "Accept-Encoding", headResp.Header.Get(fiber.HeaderVary))
	require.Equal(t, "W/\"abc\"", getResp.Header.Get(fiber.HeaderETag))
	require.Equal(t, "W/\"abc\"", headResp.Header.Get(fiber.HeaderETag))
}

// A handler of net/http and an upstream answer a HEAD with the length of the GET but without its content, and an
// upstream may send that length with a 304. It is not the length of what the GET or the 200 is encoded to, so it is
// not sent (RFC 9110 Section 8.6).
func Test_Compress_NoContent_ContentLength(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, method, contentType, length, encoding string
		wantLength, wantETag                        string
		status                                      int
	}{
		{
			name: "HEAD", method: fiber.MethodHead, contentType: "text/plain", length: "2400", encoding: "gzip",
			wantETag: `W/"abc"`, status: fiber.StatusOK,
		},
		{
			name: "304", method: fiber.MethodGet, contentType: "text/plain", length: "2400", encoding: "gzip",
			wantETag: `W/"abc"`, status: fiber.StatusNotModified,
		},
		{
			name: "304, type not encoded", method: fiber.MethodGet, contentType: "image/png", length: "2400",
			encoding: "gzip", wantLength: "2400", wantETag: `W/"abc"`, status: fiber.StatusNotModified,
		},
		{
			name: "304, too short to encode", method: fiber.MethodGet, contentType: "text/plain", length: "199",
			encoding: "gzip", wantLength: "199", wantETag: `W/"abc"`, status: fiber.StatusNotModified,
		},
		{
			name: "HEAD, no coding accepted", method: fiber.MethodHead, contentType: "text/plain", length: "2400",
			wantLength: "2400", wantETag: `"abc"`, status: fiber.StatusOK,
		},
		{
			name: "HEAD, type not encoded", method: fiber.MethodHead, contentType: "image/png", length: "2400",
			encoding: "gzip", wantLength: "2400", wantETag: `"abc"`, status: fiber.StatusOK,
		},
		{
			name: "HEAD, too short to encode", method: fiber.MethodHead, contentType: "text/plain", length: "199",
			encoding: "gzip", wantLength: "199", wantETag: `"abc"`, status: fiber.StatusOK,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := compressTestApp(func(c fiber.Ctx) error {
				c.Set(fiber.HeaderContentType, tc.contentType)
				c.Set(fiber.HeaderContentLength, tc.length)
				c.Set("Repr-Digest", "sha-256=:AAAA=:")
				c.Set(fiber.HeaderETag, `"abc"`)
				c.Status(tc.status)
				return nil
			})
			resp := apptest.Do(t, app, apptest.Req(tc.method, "/", apptest.WithHeaderIf(fiber.HeaderAcceptEncoding, tc.encoding)), testConfig)
			require.Equal(t, tc.status, resp.StatusCode)
			require.Equal(t, tc.wantLength, resp.Header.Get(fiber.HeaderContentLength))
			require.Equal(t, tc.wantLength != "", resp.Header.Get("Repr-Digest") != "", "the digest stays with the length")
			require.Equal(t, tc.wantETag, resp.Header.Get(fiber.HeaderETag))
		})
	}
}

// A digest is one of the bytes sent (RFC 9530 Sections 2 and 3), so one a handler made of the unencoded content stays
// only on a response that is not encoded.
func Test_Compress_Digest(t *testing.T) {
	t.Parallel()
	const digest = "sha-256=:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=:"
	for _, disable := range []bool{false, true} {
		app := fiber.New(fiber.Config{DisableHeaderNormalizing: disable})
		app.Use(New())
		app.Get("/", func(c fiber.Ctx) error {
			c.Set("Content-Digest", digest)
			c.Set("repr-digest", digest)
			return compressTestSendReadme(c)
		})
		for encoding, want := range map[string]string{"gzip": "", "identity": digest} {
			t.Run(fmt.Sprintf("%s, DisableHeaderNormalizing %v", encoding, disable), func(t *testing.T) {
				t.Parallel()
				resp := compressTestGet(t, app, encoding)
				require.Equal(t, want, resp.Header.Get("Content-Digest"))
				require.Equal(t, want, resp.Header.Get("Repr-Digest"))
			})
		}
	}
}

// A digest in the trailer section goes as well, in the spelling it was announced in.
func Test_Compress_Digest_Trailer(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"Repr-Digest", "repr-digest"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
			app.Use(New())
			app.Get("/", func(c fiber.Ctx) error {
				if err := c.Response().Header.AddTrailer(name); err != nil {
					return err
				}
				c.Response().Header.Set(name, "sha-256=:AAAA=:")
				return compressTestSendReadme(c)
			})
			resp := compressTestGet(t, app, "gzip")
			require.Equal(t, "gzip", resp.Header.Get(fiber.HeaderContentEncoding))
			require.NotEmpty(t, apptest.Body(t, resp))
			require.Empty(t, resp.Trailer.Get("Repr-Digest"))
		})
	}
}

// A date in If-Range names the compressed file as well as the stored one, so it is no strong validator and the Range is
// ignored (RFC 9110 Sections 8.8.1 and 13.1.5). An entity tag tells them apart, as the compressed file has a weak one.
func Test_Compress_IfRange(t *testing.T) {
	t.Parallel()
	modified := time.Now().Add(-time.Hour)
	date := modified.UTC().Format(http.TimeFormat)
	files := fstest.MapFS{"f.txt": {Data: filedata, ModTime: modified}, "f.mp4": {Data: filedata, ModTime: modified}}
	for _, tc := range []struct {
		name, target, contentType, ifRange, encoding string
		cfg                                          Config
		wantStatus                                   int
		disableNormalizing                           bool
	}{
		{name: "date", ifRange: date, encoding: "gzip", wantStatus: fiber.StatusOK},
		{
			name: "date, names not normalized", ifRange: date, encoding: "gzip", wantStatus: fiber.StatusOK,
			disableNormalizing: true,
		},
		{name: "date, no coding accepted", ifRange: date, wantStatus: fiber.StatusOK},
		{
			name: "date, a type that is not encoded", target: "/f.mp4", ifRange: date, encoding: "gzip",
			wantStatus: fiber.StatusPartialContent,
		},
		{
			name: "date, an event stream", contentType: "text/event-stream", ifRange: date, encoding: "gzip",
			wantStatus: fiber.StatusPartialContent,
		},
		{
			name: "another date", target: "/f.mp4", ifRange: "Mon, 02 Jan 2006 15:04:05 GMT", encoding: "gzip",
			wantStatus: fiber.StatusOK,
		},
		{
			name: "date, disabled", ifRange: date, encoding: "gzip", cfg: Config{Level: LevelDisabled},
			wantStatus: fiber.StatusPartialContent,
		},
		{
			name: "date, skipped by Next", ifRange: date, encoding: "gzip",
			cfg: Config{Next: func(fiber.Ctx) bool { return true }}, wantStatus: fiber.StatusPartialContent,
		},
		{name: "entity tag", ifRange: `"v1"`, encoding: "gzip", wantStatus: fiber.StatusPartialContent},
		{name: "no If-Range", encoding: "gzip", wantStatus: fiber.StatusPartialContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			names := [2]string{fiber.HeaderRange, fiber.HeaderIfRange}
			if tc.disableNormalizing {
				names = [2]string{"range", "if-range"}
			}
			var before, after string
			app := fiber.New(fiber.Config{DisableHeaderNormalizing: tc.disableNormalizing})
			app.Use(func(c fiber.Ctx) error {
				before = c.Get(names[0])
				err := c.Next()
				after = c.Get(names[0])
				return err
			}, New(tc.cfg), func(c fiber.Ctx) error {
				c.Set(fiber.HeaderETag, `"v1"`)
				if tc.contentType != "" {
					c.Set(fiber.HeaderContentType, tc.contentType)
				}
				c.Request().Header.Add("X-Behind", "bytes=9-9") // may not end up in the value read in front
				return c.Next()
			}, static.New("", static.Config{FS: files, ByteRange: true}))

			req := apptest.Req(fiber.MethodGet, cmp.Or(tc.target, "/f.txt"), apptest.WithHeaderIf(fiber.HeaderAcceptEncoding, tc.encoding))
			req.Header[names[0]] = []string{"bytes=5-"}
			if tc.ifRange != "" {
				req.Header[names[1]] = []string{tc.ifRange}
			}
			resp := apptest.Do(t, app, req, testConfig)
			require.Equal(t, tc.wantStatus, resp.StatusCode)
			require.Empty(t, resp.Header.Get(fiber.HeaderContentEncoding)) // as of any request with a Range
			require.Equal(t, tc.wantStatus == fiber.StatusPartialContent, resp.Header.Get(fiber.HeaderContentRange) != "")
			require.Equal(t, [2]string{"bytes=5-", "bytes=5-"}, [2]string{before, after})
		})
	}
}

// A net/http handler does not tell which types it serves, so it is given no Range that goes by a date and sends the
// whole file. A net/http middleware is, for the file server behind it to judge.
func Test_Compress_IfRange_HTTPHandler(t *testing.T) {
	t.Parallel()
	modified := time.Now().Add(-time.Hour)
	date := modified.UTC().Format(http.TimeFormat)
	files := fstest.MapFS{"f.txt": {Data: filedata, ModTime: modified}, "f.mp4": {Data: filedata, ModTime: modified}}
	server := http.FileServerFS(files)
	for _, tc := range []struct {
		name, target, ifRange string
		handlers              []any
		want                  []byte
		disableNormalizing    bool
	}{
		{name: "HTTPHandler", ifRange: date, handlers: []any{adaptor.HTTPHandler(server)}, want: filedata},
		{
			name: "HTTPHandler, names not normalized", ifRange: date, handlers: []any{adaptor.HTTPHandler(server)}, want: filedata,
			disableNormalizing: true,
		},
		{name: "HTTPHandler, no If-Range", handlers: []any{adaptor.HTTPHandler(server)}, want: filedata[5:]},
		{name: "HTTPHandler, If-Range removed ahead of it", ifRange: date, handlers: []any{
			func(c fiber.Ctx) error { c.Request().Header.Del(fiber.HeaderIfRange); return c.Next() }, adaptor.HTTPHandler(server),
		}, want: filedata[5:]},
		{name: "HTTPHandlerWithContext", ifRange: date, handlers: []any{adaptor.HTTPHandlerWithContext(server)}, want: filedata},
		{name: "a handler of the route", ifRange: date, handlers: []any{server}, want: filedata},
		{name: "a middleware in front of static", target: "/f.mp4", ifRange: date, handlers: []any{
			adaptor.HTTPMiddleware(func(next http.Handler) http.Handler { return next }), static.New("", static.Config{FS: files, ByteRange: true}),
		}, want: filedata[5:]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{DisableHeaderNormalizing: tc.disableNormalizing})
			app.Use(New())
			app.Get("/*", tc.handlers[0], tc.handlers[1:]...)
			req := apptest.Req(fiber.MethodGet, cmp.Or(tc.target, "/f.txt"), apptest.WithHeader(fiber.HeaderAcceptEncoding, "gzip"))
			names := [2]string{fiber.HeaderRange, fiber.HeaderIfRange}
			if tc.disableNormalizing {
				names = [2]string{"range", "if-range"}
			}
			req.Header[names[0]] = []string{"bytes=5-"}
			if tc.ifRange != "" {
				req.Header[names[1]] = []string{tc.ifRange}
			}
			require.Equal(t, string(tc.want), apptest.Body(t, apptest.Do(t, app, req, testConfig)))
		})
	}
}

// What keeps a GET from being compressed keeps its HEAD from it as well.
func Test_Compress_Head_SkipsAsGet(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		handler fiber.Handler
		name    string
		opts    []apptest.Option
	}{
		{name: "body below the size fasthttp compresses", handler: func(c fiber.Ctx) error { return c.SendString("tiny") }},
		{name: "no-transform", handler: func(c fiber.Ctx) error {
			c.Set(fiber.HeaderCacheControl, "no-transform")
			return c.Send(filedata)
		}},
		{name: "range request", handler: compressTestSendReadme, opts: []apptest.Option{apptest.WithHeader(fiber.HeaderRange, "bytes=0-1")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp := compressTestHead(t, compressTestApp(tc.handler), tc.opts...)
			require.Empty(t, resp.Header.Get(fiber.HeaderContentEncoding))
			require.Equal(t, "Accept-Encoding", resp.Header.Get(fiber.HeaderVary))
		})
	}
}

// With the etag middleware in the chain, in either order, a GET and a HEAD are answered with the same tag, and that
// tag revalidates both. In front of this middleware etag makes its tag of the encoded content, behind it of the
// unencoded content. The tag is weak, so it matches under the weak comparison of If-None-Match (RFC 9110 Section
// 13.1.2), on the 304 as on the 200, and never under the strong one of If-Match (Section 13.1.1).
func Test_Compress_ETagMiddleware_Conditions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		etagOutside bool
	}{
		{name: "etag before compress", etagOutside: true},
		{name: "compress before etag"},
	} {
		for _, method := range []string{fiber.MethodGet, fiber.MethodHead} {
			t.Run(tc.name+", "+method, func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				if tc.etagOutside {
					app.Use(etag.New(), New())
				} else {
					app.Use(New(), etag.New())
				}
				app.Get("/", compressTestSendReadme)
				do := func(opts ...apptest.Option) *http.Response {
					return apptest.Do(t, app, apptest.Req(method, "/", append(opts, acceptGzip)...), testConfig)
				}

				getResp := compressTestGet(t, app, "gzip")
				tag := getResp.Header.Get(fiber.HeaderETag)
				if tc.etagOutside {
					require.Equal(t, string(etag.GenerateWeak(apptest.BodyBytes(t, getResp))), tag)
				} else {
					require.Equal(t, string(etag.GenerateWeak(filedata)), tag)
				}

				resp := do()
				require.Equal(t, tag, resp.Header.Get(fiber.HeaderETag))
				require.Equal(t, getResp.Header.Get(fiber.HeaderContentLength), resp.Header.Get(fiber.HeaderContentLength))
				require.Equal(t, "gzip", resp.Header.Get(fiber.HeaderContentEncoding))

				notModified := do(apptest.WithHeader(fiber.HeaderIfNoneMatch, tag))
				require.Equal(t, fiber.StatusNotModified, notModified.StatusCode)
				require.Equal(t, tag, notModified.Header.Get(fiber.HeaderETag))
				require.Equal(t, fiber.StatusPreconditionFailed, do(apptest.WithHeader(fiber.HeaderIfMatch, tag)).StatusCode)
			})
		}
	}
}

// A 304 keeps its strong tag where its fields show that the 200 is not compressed: one that is encoded already,
// that forbids the transformation, or that is an event stream.
func Test_Compress_NotModified_ResponseExclusion_KeepsStrongETag(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, field, value string
	}{
		{name: "encoded by the handler", field: fiber.HeaderContentEncoding, value: "gzip"},
		{name: "no-transform", field: fiber.HeaderCacheControl, value: "max-age=60, no-transform"},
		{name: "event stream", field: fiber.HeaderContentType, value: "text/event-stream"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := compressTestApp(func(c fiber.Ctx) error {
				c.Set(fiber.HeaderETag, `"abc"`)
				c.Set(tc.field, tc.value)
				if c.Get(fiber.HeaderIfNoneMatch) != "" {
					return c.SendStatus(fiber.StatusNotModified)
				}
				return c.Send(filedata)
			})
			require.Equal(t, `"abc"`, compressTestGet(t, app, "gzip").Header.Get(fiber.HeaderETag))
			resp := compressTestGet(t, app, "gzip", apptest.WithHeader(fiber.HeaderIfNoneMatch, `"abc"`))
			require.Equal(t, fiber.StatusNotModified, resp.StatusCode)
			require.Equal(t, `"abc"`, resp.Header.Get(fiber.HeaderETag))
		})
	}
}

// A 304 does not tell how large the content is, so it carries the tag weak also where the 200 is below the size
// compression starts at and keeps its strong one. A weak tag holds for either, and still matches If-None-Match.
func Test_Compress_NotModified_SmallBody_WeakETag(t *testing.T) {
	t.Parallel()
	app := compressTestApp(func(c fiber.Ctx) error {
		c.Set(fiber.HeaderETag, `"abc"`)
		if c.Get(fiber.HeaderIfNoneMatch) != "" {
			return c.SendStatus(fiber.StatusNotModified)
		}
		return c.SendString("tiny")
	})
	resp := compressTestGet(t, app, "gzip")
	require.Empty(t, resp.Header.Get(fiber.HeaderContentEncoding))
	require.Equal(t, `"abc"`, resp.Header.Get(fiber.HeaderETag))
	resp = compressTestGet(t, app, "gzip", apptest.WithHeader(fiber.HeaderIfNoneMatch, `"abc"`))
	require.Equal(t, fiber.StatusNotModified, resp.StatusCode)
	require.Equal(t, `W/"abc"`, resp.Header.Get(fiber.HeaderETag))
}

// A 304 from behind the middleware keeps its strong tag where the 200 would not have been compressed.
func Test_Compress_NotModified_KeepsStrongETag(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		opts []apptest.Option
	}{
		{name: "no Accept-Encoding"},
		{name: "range request", opts: []apptest.Option{acceptGzip, apptest.WithHeader(fiber.HeaderRange, "bytes=0-1")}},
		{name: "no-transform", opts: []apptest.Option{acceptGzip, apptest.WithHeader(fiber.HeaderCacheControl, "no-transform")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			const tag = `"v1"`
			app.Use(New())
			app.Get("/", func(c fiber.Ctx) error {
				c.Set(fiber.HeaderETag, tag)
				return c.SendStatus(fiber.StatusNotModified)
			})
			req := apptest.Req(fiber.MethodGet, "/", append(tc.opts, apptest.WithHeader(fiber.HeaderIfNoneMatch, tag))...)
			resp := apptest.Do(t, app, req, testConfig)
			require.Equal(t, fiber.StatusNotModified, resp.StatusCode)
			require.Equal(t, tag, resp.Header.Get(fiber.HeaderETag))
		})
	}
}

// A HEAD of a file carries the fields of its GET (RFC 9110 Section 9.3.2): the file server, which reads no file for a
// HEAD, is asked for the one it sends a GET, so there is content to give the coding. With middleware behind this one
// that reads the file of a GET, as etag does to make its tag and cache to store it, the HEAD carries that tag and the
// length of the encoded file as well.
func Test_Compress_Head_File_MatchesGet(t *testing.T) {
	t.Parallel()
	sendFile := func(c fiber.Ctx) error { return c.SendFile("../../README.md") }
	for _, tc := range []struct {
		setup func(app *fiber.App)
		name  string
	}{
		{name: "SendFile", setup: func(app *fiber.App) {
			app.Use(New())
			app.Get("/", sendFile)
		}},
		{name: "static", setup: func(app *fiber.App) {
			app.Use(New())
			app.Get("/*", static.New("../../README.md"))
		}},
		{name: "SendFile behind etag", setup: func(app *fiber.App) {
			app.Use(New(), etag.New())
			app.Get("/", sendFile)
		}},
		{name: "SendFile, etag in front", setup: func(app *fiber.App) {
			app.Use(etag.New(), New())
			app.Get("/", sendFile)
		}},
		{name: "static behind cache", setup: func(app *fiber.App) {
			app.Use(New(), cache.New())
			app.Get("/*", static.New("../../README.md"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			tc.setup(app)

			getResp := compressTestGet(t, app, "gzip")
			require.Equal(t, "gzip", getResp.Header.Get(fiber.HeaderContentEncoding))

			headResp := compressTestHead(t, app)
			require.Empty(t, apptest.BodyBytes(t, headResp))
			require.Equal(t, fiber.StatusOK, headResp.StatusCode)
			for _, field := range []string{
				fiber.HeaderContentEncoding, fiber.HeaderContentLength, fiber.HeaderETag, fiber.HeaderVary,
				fiber.HeaderContentType, fiber.HeaderLastModified,
			} {
				require.Equal(t, getResp.Header.Values(field), headResp.Header.Values(field), field)
			}
		})
	}
}

// A HEAD of a file whose GET is not encoded is answered by the file server alone, as it is without the middleware.
func Test_Compress_Head_File_NotEncodedAsGet(t *testing.T) {
	t.Parallel()
	sendFile := func(c fiber.Ctx) error { return c.SendFile("../../README.md", fiber.SendFile{ByteRange: true}) }
	for _, tc := range []struct {
		name string
		opts []apptest.Option
	}{
		{name: "no Accept-Encoding"},
		{name: "no coding accepted", opts: []apptest.Option{apptest.WithHeader(fiber.HeaderAcceptEncoding, "identity")}},
		{name: "no-transform", opts: []apptest.Option{acceptGzip, apptest.WithHeader(fiber.HeaderCacheControl, "no-transform")}},
		{name: "range request", opts: []apptest.Option{acceptGzip, apptest.WithHeader(fiber.HeaderRange, "bytes=0-9")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bare := fiber.New()
			bare.Get("/", sendFile)
			want := apptest.Do(t, bare, apptest.Req(fiber.MethodHead, "/", tc.opts...), testConfig)
			require.NotEmpty(t, want.Header.Get(fiber.HeaderContentLength))

			resp := apptest.Do(t, compressTestApp(sendFile), apptest.Req(fiber.MethodHead, "/", tc.opts...), testConfig)
			require.Equal(t, want.StatusCode, resp.StatusCode)
			require.Empty(t, resp.Header.Get(fiber.HeaderContentEncoding))
			require.Equal(t, want.Header.Get(fiber.HeaderContentLength), resp.Header.Get(fiber.HeaderContentLength))
		})
	}
}

// The method of a HEAD is the handlers' to read as it was sent, also once the middleware asked the file server for
// the file of the GET.
func Test_Compress_Head_File_KeepsMethod(t *testing.T) {
	t.Parallel()
	var before, after string
	app := compressTestApp(func(c fiber.Ctx) error {
		before = c.Method()
		err := c.SendFile("../../README.md")
		after = c.Method()
		return err
	})
	resp := compressTestHead(t, app)
	require.Equal(t, "gzip", resp.Header.Get(fiber.HeaderContentEncoding))
	require.Equal(t, fiber.MethodHead, before)
	require.Equal(t, fiber.MethodHead, after)
}

// closeRecorder is a stream that records that it was closed.
type closeRecorder struct {
	io.Reader
	closed chan struct{}
}

func (r *closeRecorder) Close() error {
	close(r.closed)
	return nil
}

// A streamed body is given its encoder for a HEAD as for a GET, and is closed although nothing of it is sent.
func Test_Compress_Head_ClosesStream(t *testing.T) {
	t.Parallel()
	closed := make(chan struct{})
	app := compressTestApp(func(c fiber.Ctx) error {
		c.Set(fiber.HeaderETag, "\"abc\"")
		return c.SendStream(&closeRecorder{Reader: bytes.NewReader(filedata), closed: closed})
	})

	resp := compressTestHead(t, app)
	require.Empty(t, apptest.BodyBytes(t, resp))
	require.Equal(t, "gzip", resp.Header.Get(fiber.HeaderContentEncoding))
	require.Equal(t, "W/\"abc\"", resp.Header.Get(fiber.HeaderETag))
	apptest.Recv(t, closed, 5*time.Second)
}

func Test_Compress_Skip_Status(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		send fiber.Handler
		name string
		// etag is set by the handler before it sends the status. wantETag is what the response carries: the tag as
		// it is, but for a 304, which names the 200 that would have been compressed and so carries it weak.
		etag     string
		wantETag string
		status   int
	}{
		{name: "no_content", status: fiber.StatusNoContent, etag: "\"abc\"", wantETag: "\"abc\"", send: func(c fiber.Ctx) error {
			return c.SendStatus(fiber.StatusNoContent)
		}},
		{name: "not_modified", status: fiber.StatusNotModified, etag: "\"abc\"", wantETag: "W/\"abc\"", send: func(c fiber.Ctx) error {
			c.Status(fiber.StatusNotModified)
			return nil
		}},
		{name: "partial_content", status: fiber.StatusPartialContent, send: func(c fiber.Ctx) error {
			c.Status(fiber.StatusPartialContent)
			return c.SendString("hello")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := compressTestApp(func(c fiber.Ctx) error {
				if tc.etag != "" {
					c.Set(fiber.HeaderETag, tc.etag)
				}
				return tc.send(c)
			})

			resp := compressTestGet(t, app, "gzip")
			require.Equal(t, tc.status, resp.StatusCode)
			require.Empty(t, resp.Header.Get(fiber.HeaderContentEncoding))
			require.Equal(t, tc.wantETag, resp.Header.Get(fiber.HeaderETag))
		})
	}
}

func Test_Compress_Skip_NoTransform(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		setRequest bool
	}{{name: "request", setRequest: true}, {name: "response", setRequest: false}} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			app := compressTestApp(func(c fiber.Ctx) error {
				if !tt.setRequest {
					c.Set(fiber.HeaderCacheControl, "no-transform")
				}
				return c.SendString("hello")
			})

			var opts []apptest.Option
			if tt.setRequest {
				opts = append(opts, apptest.WithHeader(fiber.HeaderCacheControl, "no-transform"))
			}
			resp := compressTestGet(t, app, "gzip", opts...)
			require.Empty(t, resp.Header.Get(fiber.HeaderContentEncoding))
		})
	}
}

func Test_Compress_Next_Error(t *testing.T) {
	t.Parallel()
	app := compressTestApp(func(_ fiber.Ctx) error { return errors.New("next error") })

	resp := apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/", acceptGzip), 500)
	require.Empty(t, resp.Header.Get(fiber.HeaderContentEncoding))
	require.Equal(t, "next error", apptest.Body(t, resp))
}

func Test_Compress_Next(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Next: func(_ fiber.Ctx) bool { return true }}))

	apptest.Expect(t, app, "/", fiber.StatusNotFound)
}

// benchEncodings are the Accept-Encoding values the benchmarks request.
var benchEncodings = []struct{ name, acceptEncoding string }{
	{name: "Gzip", acceptEncoding: "gzip"},
	{name: "Deflate", acceptEncoding: "deflate"},
	{name: "Brotli", acceptEncoding: "br"},
	{name: "Zstd", acceptEncoding: "zstd"},
}

// benchLevels are the compression levels the level benchmarks configure.
var benchLevels = []struct {
	name  string
	level Level
}{
	{name: "LevelDisabled", level: LevelDisabled},
	{name: "LevelDefault", level: LevelDefault},
	{name: "LevelBestSpeed", level: LevelBestSpeed},
	{name: "LevelBestCompression", level: LevelBestCompression},
}

// benchRequest returns a GET / request context accepting acceptEncoding.
func benchRequest(acceptEncoding string) *fasthttp.RequestCtx {
	fctx := &fasthttp.RequestCtx{}
	fctx.Request.Header.SetMethod(fiber.MethodGet)
	fctx.Request.SetRequestURI("/")

	if acceptEncoding != "" {
		fctx.Request.Header.Set("Accept-Encoding", acceptEncoding)
	}
	return fctx
}

func Benchmark_Compress(b *testing.B) {
	for _, tt := range benchEncodings {
		b.Run(tt.name, func(b *testing.B) {
			h := compressTestApp(compressTestSendReadme).Handler()
			fctx := benchRequest(tt.acceptEncoding)

			b.ReportAllocs()

			for b.Loop() {
				h(fctx)
			}
		})
	}
}

// Benchmark_Compress_Vary resets the response on every iteration, so each one
// runs the compressor; the other benchmarks reuse an already encoded response.
func Benchmark_Compress_Vary(b *testing.B) {
	for _, bm := range []struct {
		name           string
		acceptEncoding string
		vary           []string
	}{
		{name: "compressed_one_line", acceptEncoding: "gzip", vary: []string{"Origin"}},
		{name: "compressed_three_lines", acceptEncoding: "gzip", vary: []string{"Origin", "Accept-Language", "User-Agent"}},
		{name: "skipped_one_line", vary: []string{"Origin"}},
	} {
		b.Run(bm.name, func(b *testing.B) {
			handler := compressTestApp(func(c fiber.Ctx) error {
				for _, line := range bm.vary {
					c.Response().Header.Add(fiber.HeaderVary, line)
				}
				return compressTestSendUntypedReadme(c)
			}).Handler()
			h := func(fctx *fasthttp.RequestCtx) {
				handler(fctx)
				fctx.ResetUserValues() // these two as fasthttp's server ends a request, which gives the buffers it holds back
				fctx.Response.KeepBodyBuffer = false
			}
			fctx := benchRequest(bm.acceptEncoding)

			b.ReportAllocs()

			for b.Loop() {
				fctx.Response.Reset()
				h(fctx)
			}
		})
	}
}

func Benchmark_Compress_Levels(b *testing.B) {
	for _, tt := range benchEncodings {
		for _, lvl := range benchLevels {
			b.Run(tt.name+"_"+lvl.name, func(b *testing.B) {
				h := compressTestApp(compressTestSendReadme, Config{Level: lvl.level}).Handler()
				fctx := benchRequest(tt.acceptEncoding)

				b.ReportAllocs()

				for b.Loop() {
					h(fctx)
				}
			})
		}
	}
}

func Benchmark_Compress_Parallel(b *testing.B) {
	for _, tt := range benchEncodings {
		b.Run(tt.name, func(b *testing.B) {
			h := compressTestApp(compressTestSendReadme).Handler()

			b.ReportAllocs()
			b.ResetTimer()

			b.RunParallel(func(pb *testing.PB) {
				fctx := benchRequest(tt.acceptEncoding)

				for pb.Next() {
					h(fctx)
				}
			})
		})
	}
}

func Benchmark_Compress_Levels_Parallel(b *testing.B) {
	for _, tt := range benchEncodings {
		for _, lvl := range benchLevels {
			b.Run(tt.name+"_"+lvl.name, func(b *testing.B) {
				h := compressTestApp(compressTestSendReadme, Config{Level: lvl.level}).Handler()

				b.ReportAllocs()
				b.ResetTimer()

				b.RunParallel(func(pb *testing.PB) {
					fctx := benchRequest(tt.acceptEncoding)

					for pb.Next() {
						h(fctx)
					}
				})
			})
		}
	}
}

type failOnReadStream struct {
	readCalls  int
	closeCalls int
}

func (s *failOnReadStream) Read(_ []byte) (int, error) {
	s.readCalls++
	return 0, errors.New("stream should not be read")
}

func (s *failOnReadStream) Close() error {
	s.closeCalls++
	return nil
}

func Test_Compress_ShouldSkip_DoesNotMaterialize_BodyStream(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	fctx := &fasthttp.RequestCtx{}
	fctx.Request.Header.SetMethod(fiber.MethodGet)

	c := apptest.CtxFor(t, app, fctx)

	stream := &failOnReadStream{}
	c.Response().SetStatusCode(fiber.StatusOK)
	c.Response().SetBodyStream(stream, -1)

	require.False(t, shouldSkip(c))
	require.True(t, c.Response().IsBodyStream())
	require.Zero(t, stream.readCalls)
	require.Zero(t, stream.closeCalls)
}

// fasthttp's compressors take their buffers from a pool. Once it has got back 42,000 of one size, it keeps the sizes it
// got most of and drops larger ones, so the middleware must not add empty buffers. Here 1,000 more of them would do.
//
// conventions:ignore parallel: reads runtime.MemStats, and other tests use the pool as well
func Test_Compress_AddsNoEmptyBuffersToThePool(t *testing.T) {
	body, size := strings.Repeat("a", 4000), 0
	handler := compressTestApp(func(c fiber.Ctx) error { return c.SendString(body[:size]) }).Handler()
	fctx := benchRequest("br")
	fctx.Init2(nil, nil, false) // as a server without ReduceMemoryUsage
	send := func(length int, encoding string) {
		size = length
		handler(fctx)
		require.Equal(t, encoding, string(fctx.Response.Header.ContentEncoding()), length)
		fctx.ResetUserValues()
		fctx.Response.Reset()
	}
	giveBack := func(length, times int) {
		for range times {
			resp := fasthttp.AcquireResponse()
			resp.SetBodyString(body[:length])
			fasthttp.ReleaseResponse(resp)
		}
	}

	giveBack(2000, 42_001)
	giveBack(len(body), 42_001) // the pool counts from zero after a second size, whatever it had counted before
	giveBack(0, 41_000)
	for range 1001 {
		send(199, "")
		send(200, "br")
	}
	fewest := uint64(math.MaxUint64)
	for range 50 { // under the race detector a pool drops some of the buffers it is given
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		send(2000, "br")
		runtime.ReadMemStats(&after)
		fewest = min(fewest, after.TotalAlloc-before.TotalAlloc)
	}
	giveBack(len(body), 42_001)
	require.Less(t, fewest, uint64(2000))
}

// The bodies that move to another buffer are those fasthttp encodes: the others would be copied for nothing, and one of
// those left where it is would have its buffer reused at once.
func Test_Compress_MovesWhatIsEncoded(t *testing.T) {
	t.Parallel()
	for _, contentType := range []string{
		"", "text/plain", "TEXT/html", "application/json", "application/octet-stream", "font/woff2", "multipart/mixed",
		"image/svg+xml", "image/x-icon", "image/vnd.microsoft.icon", "image/png", "image/jpeg", "image/bmp", "image/avif",
		"audio/mpeg", "audio/wav", "video/mp4", "model/gltf+json", "message/rfc822", "chemical/x-pdb", "x-world/x-vrml",
	} {
		t.Run(contentType, func(t *testing.T) {
			t.Parallel()
			fctx := benchRequest("gzip")
			compressTestApp(func(c fiber.Ctx) error {
				c.Response().Header.SetContentType(contentType)
				c.Response().SetBody(filedata)
				return nil
			}).Handler()(fctx)
			require.Equal(t, len(fctx.Response.Header.ContentEncoding()) > 0, fctx.UserValue(spareKey{}) != nil)
		})
	}
}

func Test_Compress_Streaming_With_Compression(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	app.Get("/stream", func(c fiber.Ctx) error { return c.SendStream(bytes.NewReader(filedata)) })

	resp := apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/stream", acceptGzip), testConfig)
	compressTestExpectEncoding(t, resp, "gzip")
}

// goneConn is the connection of a request whose client has left, see requesthold.ClientLeft.
type goneConn struct{ net.Conn }

func (goneConn) ServerDone() <-chan struct{} { return nil }
func (goneConn) ClientLeft() <-chan struct{} {
	left := make(chan struct{})
	close(left)
	return left
}

// Test_Compress_EncodesShortFilesAtOnce pins that a file keeps no encoder, of megabytes, until the client has read it: over
// HTTP/2 a browser asks for all files of a page at the same time. For the middleware in front it stays a stream. Any other
// stream goes on to the client as it comes.
func Test_Compress_EncodesShortFilesAtOnce(t *testing.T) {
	t.Parallel()
	payload, large := strings.Repeat("streamed content ", 500), strings.Repeat("a", 1<<20+1)
	sendsFile := func(c fiber.Ctx) error { return c.SendFile("compress.go") }
	files := fiber.SendFile{FS: fstest.MapFS{"short.txt": {Data: []byte(payload)}, "large.txt": {Data: []byte(large)}}}
	passedOn := make(chan struct{})
	for name, tc := range map[string]struct {
		handler                         fiber.Handler
		passedOn                        chan struct{}
		atOnce, isWhole, isHead, isGone bool
	}{
		"file":                 {handler: sendsFile, atOnce: true},
		"file of an fs.FS":     {handler: func(c fiber.Ctx) error { return c.SendFile("short.txt", files) }, atOnce: true},
		"large file":           {handler: func(c fiber.Ctx) error { return c.SendFile("large.txt", files) }},
		"HEAD of a file":       {handler: sendsFile, isHead: true}, // of which nothing is read
		"file for nobody":      {handler: sendsFile, isGone: true}, // which costs as much as for a client
		"stream with a length": {handler: func(c fiber.Ctx) error { return c.Type("txt").SendStream(strings.NewReader(payload), len(payload)) }},
		"net/http": {isWhole: true, handler: adaptor.HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(fiber.HeaderContentLength, strconv.Itoa(len(large)-1))
			w.Header().Set(fiber.HeaderContentType, fiber.MIMETextPlain)
			_, _ = io.WriteString(w, large[1:]) //nolint:errcheck // the test notices
		})},
		"flushed": {handler: adaptor.HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(fiber.HeaderContentLength, strconv.Itoa(len(payload)))
			w.Header().Set(fiber.HeaderContentType, fiber.MIMETextPlain)
			_ = http.NewResponseController(w).Flush() //nolint:errcheck // the test notices
			_, _ = io.WriteString(w, payload)         //nolint:errcheck // the test notices
		})},
		"flushed after a part": {passedOn: passedOn, handler: adaptor.HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(fiber.HeaderContentLength, strconv.Itoa(len(payload)))
			w.Header().Set(fiber.HeaderContentType, fiber.MIMETextPlain)
			_, _ = io.WriteString(w, payload[:100])   //nolint:errcheck // the test notices
			_ = http.NewResponseController(w).Flush() //nolint:errcheck // the test notices
			<-passedOn                                // as for a client that answers to what it has read
			_, _ = io.WriteString(w, payload[100:])   //nolint:errcheck // the test notices
		})},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fctx := benchRequest("gzip")
			if tc.isHead {
				fctx.Request.Header.SetMethod(fiber.MethodHead)
			}
			if tc.isGone {
				fctx.Init2(goneConn{}, nil, true)
			}
			apptest.Bounded(t, 5*time.Second, "the app", func() { compressTestApp(tc.handler).Handler()(fctx) })
			if tc.passedOn != nil {
				close(tc.passedOn)
			}
			require.Equal(t, "gzip", string(fctx.Response.Header.ContentEncoding()))
			require.Equal(t, tc.isWhole, !fctx.Response.IsBodyStream())
			if !tc.isWhole {
				require.Equal(t, -1, fctx.Response.Header.ContentLength())
			}
			_, atOnce := fctx.Response.BodyStream().(*bytes.Reader)
			require.Equal(t, tc.atOnce, atOnce)
			require.NoError(t, fctx.Response.Write(bufio.NewWriter(io.Discard)))
		})
	}
}

// Test_Compress_NothingToEncode pins that a net/http handler answers as without the middleware if the request names no
// coding: from 64 KB on it streams what it has declared, and the client notices when that breaks off.
func Test_Compress_NothingToEncode(t *testing.T) {
	t.Parallel()
	fctx, part := benchRequest(""), make([]byte, 100<<10)
	compressTestApp(adaptor.HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(fiber.HeaderContentLength, strconv.Itoa(2*len(part)))
		_, _ = w.Write(part) //nolint:errcheck // the test notices
	})).Handler()(fctx)
	require.Error(t, fctx.Response.Write(bufio.NewWriter(io.Discard)))
}

// etag, cache and idempotency read a stream of known length into memory. A client has to notice that such a stream broke
// off, although the encoded body has no length that would tell.
func Test_Compress_BrokenStream(t *testing.T) {
	t.Parallel()
	half := filedata[:len(filedata)/2]
	streams := map[string]func() io.Reader{
		"fails": func() io.Reader {
			return io.MultiReader(bytes.NewReader(half), iotest.ErrReader(errors.New("connection reset")))
		},
		"ends early":     func() io.Reader { return bytes.NewReader(half) },
		"runs past size": func() io.Reader { return io.MultiReader(bytes.NewReader(filedata), bytes.NewReader(half)) },
	}
	for name, behind := range map[string]func() fiber.Handler{
		"etag":        func() fiber.Handler { return etag.New() },
		"cache":       func() fiber.Handler { return cache.New() },
		"idempotency": func() fiber.Handler { return idempotency.New() },
	} {
		for how, stream := range streams {
			t.Run(name+"/"+how, func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				app.Use(New(), behind())
				app.All("/", func(c fiber.Ctx) error {
					c.Set(fiber.HeaderContentType, fiber.MIMETextPlain)
					return c.SendStream(stream(), len(filedata))
				})
				method := fiber.MethodGet
				if name == "idempotency" {
					method = fiber.MethodPost
				}
				conn := apptest.Dial(t, apptest.Serve(t, app))
				_, err := io.WriteString(conn, method+" / HTTP/1.1\r\nHost: example.com\r\nAccept-Encoding: gzip\r\nContent-Length: 0\r\n"+
					"X-Idempotency-Key: 00000000-0000-0000-0000-000000000000\r\nConnection: close\r\n\r\n")
				require.NoError(t, err)

				resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
				require.NoError(t, err)
				require.Equal(t, "gzip", resp.Header.Get(fiber.HeaderContentEncoding))
				_, err = io.Copy(io.Discard, resp.Body)
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				require.ErrorIs(t, resp.Body.Close(), io.ErrUnexpectedEOF)
			})
		}
	}
}

// A long response of a net/http handler is streamed to a GET and encoded part by part, so the length that it has encoded at
// once is not the one the GET gets (RFC 9110 Section 8.6).
func Test_Compress_HeadOfAStreamNamesNoLength(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.All("/", New(), adaptor.HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write(bytes.Repeat(filedata, 1+2<<20/len(filedata)))
		assert.NoError(t, err)
	}))
	for _, method := range []string{fiber.MethodGet, fiber.MethodHead} {
		resp := apptest.Do(t, app, apptest.Req(method, "/", acceptGzip), testConfig)
		require.Equal(t, "gzip", resp.Header.Get(fiber.HeaderContentEncoding), method)
		require.Equal(t, int64(-1), resp.ContentLength, method)
	}
}

// fasthttp would hold the encoder of an event stream until the client is noticed gone.
func Test_Compress_SkipsEventStream(t *testing.T) {
	t.Parallel()
	app := compressTestApp(func(c fiber.Ctx) error {
		c.Set(fiber.HeaderContentType, fiber.MIMETextEventStream+"; charset=utf-8")
		return c.SendStream(bytes.NewReader(filedata))
	})

	for _, encoding := range []string{"gzip", "br", "zstd"} {
		req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderAcceptEncoding, encoding))
		resp := apptest.Expect(t, app, req, fiber.StatusOK)
		require.Empty(t, resp.Header.Get(fiber.HeaderContentEncoding), encoding)
		require.Equal(t, filedata, apptest.BodyBytes(t, resp), encoding)
	}
}

func Test_Compress_StreamedBody_KeepsETagWeak(t *testing.T) {
	t.Parallel()
	payload := strings.Repeat("streamed content ", 500)
	app := compressTestApp(func(c fiber.Ctx) error {
		c.Set(fiber.HeaderETag, `"abc"`)
		return c.SendStream(strings.NewReader(payload))
	})

	resp := apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/", acceptGzip), fiber.StatusOK)
	require.Equal(t, "gzip", resp.Header.Get(fiber.HeaderContentEncoding))
	require.Equal(t, `W/"abc"`, resp.Header.Get(fiber.HeaderETag))

	zr, err := gzip.NewReader(resp.Body)
	require.NoError(t, err)
	body, err := io.ReadAll(zr)
	require.NoError(t, err)
	require.Equal(t, payload, string(body))
}

func Test_Compress_AcceptEncoding_Negotiation(t *testing.T) {
	t.Parallel()
	compressible := strings.Repeat("compressible ", 500)
	testCases := []struct {
		accept   string
		encoding string
	}{
		{accept: "gzip;q=1.0", encoding: "gzip"},
		{accept: "identity,gzip", encoding: "gzip"},
		{accept: "deflate,gzip,br", encoding: "br"},
		{accept: "*", encoding: "br"},
		{accept: "br;q=0.5, gzip;q=1", encoding: "gzip"},
		{accept: "identity;q=0, gzip;q=0.5", encoding: "gzip"},
		{accept: "gzip;q=0", encoding: ""},
		{accept: "gzip;foo=bar;q=0.4, br;q=0.2", encoding: "gzip"},
		{accept: "gzip;foo=bar", encoding: "gzip"},
		{accept: "gzip;q=bogus", encoding: "gzip"},
		// A weight is at most 1, so none outranks a coding the client accepts in full.
		{accept: "gzip;q=5, br;q=1", encoding: "br"},
		{accept: "gzip;q=5, br;q=0.9", encoding: "gzip"},
		// More digits than the grammar allows still say what they say.
		{accept: "gzip;q=0.0000", encoding: ""},
		{accept: "gzip;q=0.5, br;q=0.4999", encoding: "gzip"},
		{accept: "*;foo=bar", encoding: "br"},
		{accept: "identity", encoding: ""},
		{accept: "", encoding: ""},
	}
	for _, tc := range testCases {
		t.Run(tc.accept, func(t *testing.T) {
			t.Parallel()
			app := compressTestApp(func(c fiber.Ctx) error { return c.SendString(compressible) })

			req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeaderIf(fiber.HeaderAcceptEncoding, tc.accept))
			resp := apptest.Expect(t, app, req, fiber.StatusOK)
			require.Equal(t, tc.encoding, resp.Header.Get(fiber.HeaderContentEncoding))
			require.Contains(t, resp.Header.Get(fiber.HeaderVary), fiber.HeaderAcceptEncoding)
		})
	}
}

func Test_Compress_RequestHeaderUntouched(t *testing.T) {
	t.Parallel()
	const accept = "br;q=0.5, gzip;q=1"
	app := fiber.New()
	seen := make(chan string, 1)
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		seen <- c.Get(fiber.HeaderAcceptEncoding)
		return err
	})
	app.Use(New())
	app.Get("/", func(c fiber.Ctx) error { return c.SendString(strings.Repeat("compressible ", 500)) })

	req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderAcceptEncoding, accept))
	resp := apptest.Do(t, app, req)
	require.Equal(t, "gzip", resp.Header.Get(fiber.HeaderContentEncoding))
	require.Equal(t, accept, <-seen, "the client's header must survive negotiation")
}

func Test_Compress_Repeated_Accept_Encoding_Lines(t *testing.T) {
	t.Parallel()
	app := compressTestApp(compressTestSendReadme)

	// RFC 9110 §5.3: repeated field lines are one comma-separated list, so an
	// encoding on the second line must be negotiated like one on the first.
	req := apptest.Req(fiber.MethodGet, "/")
	req.Header.Add(fiber.HeaderAcceptEncoding, "identity")
	req.Header.Add(fiber.HeaderAcceptEncoding, "gzip")

	compressTestExpectEncoding(t, apptest.Do(t, app, req, testConfig), "gzip")
}

// A net/http handler that flushed still runs while its response is compressed, and fasthttp logs its panic with the
// method and URL of the request. Fails under -race when the compressor's change of the request reaches those.
func Test_Compress_FlushedHandlerPanics(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", New(), adaptor.HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(fiber.HeaderContentType, "text/plain")
		_, _ = io.WriteString(w, "text")          //nolint:errcheck // the response is not looked at
		_ = http.NewResponseController(w).Flush() //nolint:errcheck // see above
		panic("after the flush")
	}))
	ln := apptest.Serve(t, app)
	for range 100 {
		conn := apptest.Dial(t, ln)
		_, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: example.com\r\nAccept-Encoding: gzip\r\nConnection: close\r\n\r\n")
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, conn) //nolint:errcheck // the panic breaks the response off
	}
}

// The response of a handler that is done after the deadline of a timeout.New in front is encoded, as cache and
// idempotency store it. One that a handler may still write to is left alone.
func Test_Compress_BehindTimeout(t *testing.T) {
	t.Parallel()
	body := strings.Repeat("a", 4000)
	send := func(c fiber.Ctx) error { return c.SendString(body) }
	stream := func(c fiber.Ctx) error { return c.SendStream(strings.NewReader(body), len(body)) }
	native := fasthttp.RequestHandler(func(ctx *fasthttp.RequestCtx) { ctx.SetBodyString(body) })
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	runsOn := fasthttp.TimeoutHandler(func(*fasthttp.RequestCtx) { <-release }, time.Millisecond, "late")
	nativeGivenUp := fasthttp.RequestHandler(func(ctx *fasthttp.RequestCtx) { native(ctx); runsOn(ctx) })
	giveUp := func(c fiber.Ctx) error { c.RequestCtx().TimeoutError("late"); return send(c) }
	for _, tc := range []struct {
		handler        any
		name, encoding string
		noTimeout      bool // there is no timeout.New in front
	}{
		{name: "handler done", handler: send, encoding: "gzip"},
		{name: "stream", handler: stream}, // encoded, it would have no length and not be stored
		{name: "fasthttp handler done", handler: native, encoding: "gzip"},
		{name: "fasthttp handler that was given up on", handler: nativeGivenUp},
		{name: "handler that gave up", handler: giveUp},
		{name: "handler that gave up without a timeout in front", handler: giveUp, noTimeout: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			left := make(chan [2]string, 1)
			app := fiber.New()
			app.Get("/", timeout.New(func(c fiber.Ctx) error {
				err := c.Next()
				content, decodeErr := c.Response().BodyUncompressed()
				require.NoError(t, decodeErr)
				left <- [2]string{string(c.Response().Header.ContentEncoding()), string(content)}
				return err
			}, timeout.Config{
				Timeout: time.Millisecond,
				Next:    func(fiber.Ctx) bool { return tc.noTimeout },
			}), New(), func(c fiber.Ctx) error {
				for !tc.noTimeout && !c.IsAbandoned() { // until the timeout has answered
					time.Sleep(time.Millisecond)
				}
				return c.Next()
			}, tc.handler)

			fctx := benchRequest("gzip")
			fctx.Init2(nil, nil, true) // a fasthttp.TimeoutHandler needs a server
			app.Handler()(fctx)
			require.Equal(t, [2]string{tc.encoding, body}, apptest.Recv(t, left, 5*time.Second))
		})
	}
}

func Test_Compress_KeepsRequestHeaderOrder(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		acceptEncoding     string
		disableNormalizing bool
	}{
		{name: "canonical", acceptEncoding: fiber.HeaderAcceptEncoding},
		{name: "lowercase_without_normalizing", acceptEncoding: "accept-encoding", disableNormalizing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const weighted = "br;q=0.1, gzip" // fasthttp itself would take br
			var forwarded, accept []string
			app := fiber.New(fiber.Config{DisableHeaderNormalizing: tc.disableNormalizing})
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				for k, v := range c.Request().Header.All() {
					switch {
					case utils.EqualFold(string(k), fiber.HeaderXForwardedFor):
						forwarded = append(forwarded, string(v))
					case utils.EqualFold(string(k), fiber.HeaderAcceptEncoding):
						accept = append(accept, string(v))
					}
				}
				return err
			})
			app.Use(New())
			app.Get("/", compressTestSendReadme)

			req := apptest.Req(fiber.MethodGet, "/")
			req.Header[tc.acceptEncoding] = []string{weighted}
			req.Header.Add(fiber.HeaderXForwardedFor, "1.1.1.1")
			req.Header.Add(fiber.HeaderXForwardedFor, "2.2.2.2")

			compressTestExpectEncoding(t, apptest.Do(t, app, req, testConfig), "gzip")
			require.Equal(t, []string{"1.1.1.1", "2.2.2.2"}, forwarded)
			require.Equal(t, []string{weighted}, accept)
		})
	}
}

// Test_Compress_Cache_Control_No_Transform runs each Cache-Control shape as the field of the request and as the field
// of the response.
func Test_Compress_Cache_Control_No_Transform(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// wantEncoding is the Content-Encoding of the response.
		wantEncoding string
		// lines are the Cache-Control field lines, in order.
		lines []string
	}{
		// no-transform on a second Cache-Control line must still be honored.
		{name: "repeated_lines_no_transform", lines: []string{"public", "no-transform"}},
		// An escaped quote inside a directive's quoted argument must not hide the
		// no-transform that follows it.
		{name: "no_transform_after_escaped_quote", lines: []string{`ext="a\"", no-transform`}},
		// "no-transform" only appears inside a quoted directive argument, which is
		// one member, so the response must still be compressed.
		{name: "quoted_argument_is_not_no_transform", lines: []string{"public", `ext="x,no-transform,y"`}, wantEncoding: "gzip"},
		{name: "quoted_argument_in_one_line", lines: []string{`public, ext="x,no-transform,y"`}, wantEncoding: "gzip"},
		{name: "empty_line_ahead_of_no_transform", lines: []string{"", "no-transform"}},
	} {
		for _, side := range []string{"request", "response"} {
			t.Run(tc.name+"/"+side, func(t *testing.T) {
				t.Parallel()
				req := apptest.Req(fiber.MethodGet, "/", acceptGzip)
				handler := compressTestSendReadme
				if side == "request" {
					for _, line := range tc.lines {
						req.Header.Add(fiber.HeaderCacheControl, line)
					}
				} else {
					handler = func(c fiber.Ctx) error {
						// the padding puts an empty first line in a spare slot append left zeroed, where it peeks as nil
						for _, pad := range []string{"X-Pad-1", "X-Pad-2", "X-Pad-3"} {
							c.Response().Header.Set(pad, "1")
						}
						for _, line := range tc.lines {
							c.Response().Header.Add(fiber.HeaderCacheControl, line)
						}
						return compressTestSendReadme(c)
					}
				}

				compressTestExpectEncoding(t, apptest.Do(t, compressTestApp(handler), req, testConfig), tc.wantEncoding)
			})
		}
	}
}

func Test_Compress_TimedOutResponse(t *testing.T) {
	t.Parallel()
	answertest.Run(t, &answertest.Case{New: func() fiber.Handler { return New() }, Changes: fiber.HeaderVary})
}
