package cache

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	internalanswer "github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/clocktest"
	"github.com/gofiber/fiber/v3/internal/storage/memory"
	"github.com/gofiber/fiber/v3/internal/storagetest"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/fiber/v3/middleware/cors"
	"github.com/gofiber/fiber/v3/middleware/encryptcookie"
	"github.com/gofiber/fiber/v3/middleware/helmet"
	"github.com/gofiber/fiber/v3/middleware/session"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// Test_Cache_Security_UnusualInputs tests that requests and responses shaped to
// blow up a cache key, or to confuse how it is parsed, are neither a crash nor a
// way past the cache: whatever is bounded or hashed to fit still caches, and a
// response whose key cannot be bounded is never stored.
func Test_Cache_Security_UnusualInputs(t *testing.T) {
	t.Parallel()
	// More than maxVaryHeaders (32) names.
	varyNames := make([]string, 50)
	for i := range varyNames {
		varyNames[i] = fmt.Sprintf("X-Custom-Header-%d", i)
	}
	// Longer than maxKeyDimensionSegmentLength (192).
	longPath := "/" + strings.Repeat("a", 300)

	for _, tc := range []struct {
		app   fiber.Config // how the app reads the request
		name  string
		route string // where the handler answers, / when empty
		url   string
		vary  string   // the Vary header of the response, if any
		cache []string // the X-Cache status of each request, sent one after the other
	}{
		{
			// Longer than maxKeyDimensionSegmentLength, so the query is hashed instead of spelled out.
			name:  "excessive query params",
			url:   cacheTestCQuery(150, "param%[1]d=value%[1]d"),
			cache: []string{cacheMiss, cacheHit},
		},
		{
			// A query of several kilobytes is hashed like any other long one.
			name:  "excessive query buffer",
			app:   fiber.Config{ReadBufferSize: 16384}, // large enough to accept the query string for testing
			url:   cacheTestCQuery(30, "key%d="+strings.Repeat("=", 50)),
			cache: []string{cacheMiss, cacheHit},
		},
		{
			// Treated as Vary: *, so the response is never stored.
			name:  "excessive Vary headers",
			url:   "/",
			vary:  strings.Join(varyNames, ", "),
			cache: []string{cacheUnreachable, cacheUnreachable},
		},
		{name: "long path segment is hashed", route: longPath, url: longPath, cache: []string{cacheMiss, cacheHit}},
		{
			// Malformed query string with invalid encoding: keyed as sent.
			name:  "malformed query string",
			url:   "/?invalid=%ZZ%XX",
			cache: []string{cacheMiss, cacheHit},
		},
		{
			// 100 values for the same parameter, hashed due to their length.
			name:  "repeated query parameter",
			url:   cacheTestCQuery(100, "key=%d"),
			cache: []string{cacheMiss, cacheHit},
		},
		{
			// Empty and whitespace vary entries should be ignored.
			name:  "empty Vary entries",
			url:   "/",
			vary:  "Accept, , , ,   ,Accept-Encoding",
			cache: []string{cacheMiss, cacheHit},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(tc.app)
			app.Use(New(Config{Expiration: 1 * time.Hour}))

			var count int
			app.Get(cmp.Or(tc.route, "/"), func(c fiber.Ctx) error {
				count++
				if tc.vary != "" {
					c.Set(fiber.HeaderVary, tc.vary)
				}
				return c.SendString("response")
			})

			wantCalls := 0
			for _, want := range tc.cache {
				resp := apptest.Expect(t, app, tc.url, fiber.StatusOK)
				require.Equal(t, want, resp.Header.Get("X-Cache"))
				if want != cacheHit {
					wantCalls++
				}
				require.Equal(t, wantCalls, count, "the handler runs for every request but a cache hit")
			}
		})
	}
}

// Test_Cache_Security_KeyValuesStayDistinct tests that the value of a dimension of
// the key cannot inject its delimiters into the key, or collide with another
// value through the way they are escaped: every distinct value is answered by the
// handler, and so stored under an entry of its own.
func Test_Cache_Security_KeyValuesStayDistinct(t *testing.T) {
	t.Parallel()
	header := headerPartition("X-Custom-Header", func(cfg *Config) { cfg.KeyHeaders = []string{"X-Custom-Header"} })

	for _, tc := range []struct {
		dimension credentialPartition
		name      string
		values    []string
	}{
		{
			// Try to inject delimiters used in key generation (avoiding null bytes which are invalid in HTTP).
			name:      "header delimiters",
			dimension: header,
			values: []string{
				"value|q=injected",
				"value|h=injected",
				"value|c=injected",
				"value|vary|injected",
				"sha256:fakehash",
			},
		},
		{
			name:      "cookie delimiters",
			dimension: credentialPartitions["keyCookies"],
			values:    []string{"value|injected", "value:injected", "value|vary|injected", "sha256:fakehash"},
		},
		{
			// Test backslash escaping scenarios.
			name:      "header backslashes",
			dimension: header,
			values: []string{
				"\\",           // Single backslash
				"\\\\",         // Double backslash
				"\\p",          // Escaped pipe character
				"\\c",          // Escaped colon character
				"value\\|test", // Backslash before pipe
				"value\\:test", // Backslash before colon
				"\\\\p",        // Double backslash then p
				"\\\\c",        // Double backslash then c
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := Config{Expiration: 1 * time.Hour}
			tc.dimension.configure(&cfg)
			app := fiber.New()
			app.Use(New(cfg))

			var count int
			app.Get("/", func(c fiber.Ctx) error {
				count++
				return c.SendString("response-" + tc.dimension.read(c))
			})

			for _, value := range tc.values {
				req := httptest.NewRequest(fiber.MethodGet, "/", http.NoBody)
				tc.dimension.send(req, value)

				got := doRequest(t, app, req)
				require.Equal(t, fiber.StatusOK, got.status, "value %q", value)
				require.Equal(t, "response-"+value, got.body, "value %q", value)
			}

			// Each value should create a distinct cache entry (no collision through injection).
			require.Equal(t, len(tc.values), count, "All values should create distinct cache entries")
		})
	}
}

// A handler can echo the raw target, and Bind and a proxied upstream read the query as sent, so only targets
// spelled alike share an entry.
func Test_Cache_Security_TargetSpellingsStayDistinct(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, first, second string }{
		{name: "a raw byte and its escape", first: `/?q="><script>&x=1`, second: "/?q=%22%3E%3Cscript%3E&x=1"},
		{name: "an escaped letter", first: "/?a=%41&b=1", second: "/?a=A&b=1"},
		{name: "the case of an escape", first: "/?a=%2f&b=1", second: "/?a=%2F&b=1"},
		{name: "a plus and an escaped space", first: "/?a=x+y&b=1", second: "/?a=x%20y&b=1"},
		{name: "an escaped name", first: "/?%61=1&b=2", second: "/?a=1&b=2"},
		{name: "no value and an empty one", first: "/?a&b=1", second: "/?a=&b=1"},
		{name: "an empty parameter", first: "/?a=1&&b=2", second: "/?a=1&b=2"},
		{name: "a trailing separator", first: "/?a=1&b=2&", second: "/?a=1&b=2"},
		{name: "the values of one name", first: "/?a=1&a=2&b=3", second: "/?a=2&a=1&b=3"},
		{name: "two spellings of one name", first: "/?a=1&%61=2&b=3", second: "/?%61=2&a=1&b=3"},
		{name: "a value that holds the separator of a name", first: "/?a=1&a=b=c", second: "/?a=b=c&a=1"},
		// One name to the parser alone, which keeps a "%" that begins no escape and whatever follows it.
		{name: "one name by a stray percent sign", first: "/?x%+=1&x%%2B=2", second: "/?x%%2B=2&x%+=1"},
		{name: "two names", first: "/?a=1&b=2", second: "/?b=2&a=1"},
		{name: "two names around a repeated one", first: "/?b=2&a=1&a=3", second: "/?a=1&b=2&a=3"},
		{name: "two names, one escaped", first: "/?b=2&%61=1", second: "/?%61=1&b=2"},
		{name: "segments that dots remove", first: `/"><script>alert(1)</script>/../../page`, second: "/page"},
		{name: "a dot segment", first: "/./page", second: "/page"},
		{name: "an escaped letter of the path", first: "/pa%67e", second: "/page"},
		{name: "an absolute-form target", first: "http://example.com/page", second: "/page"},
		{name: "a question mark no query follows", first: "/page?", second: "/page"},
		{name: "a path a middleware rewrote", first: "/old", second: "/page"},
		{name: "a query a middleware removed", first: `/bare?q="><script>`, second: "/bare"},
		{name: "two queries a middleware removed", first: `/bare?q="><script>`, second: "/bare?q=%22%3E%3Cscript%3E"},
		// The query the middleware gives a target without one is keyed for both; only one of them sent it.
		{name: "a query a middleware added", first: "/added", second: "/added?lang=en"},
		{name: "a query a middleware added to a path it rewrote", first: "/moved", second: "/moved?lang=en"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			// Rewrites registered ahead of the cache: the handler still reads the target that was sent.
			app.Use(func(c fiber.Ctx) error {
				switch c.Path() {
				case "/old":
					c.Path("/page")
				case "/bare":
					c.Request().URI().SetQueryString("")
				case "/added":
					c.Request().URI().SetQueryString("lang=en")
				case "/moved":
					c.Request().URI().SetQueryString("lang=en")
					c.Path("/page")
				}
				return c.Next()
			})
			app.Use(New(Config{Expiration: time.Hour}))
			app.Get("/*", func(c fiber.Ctx) error { return c.SendString(c.OriginalURL() + " a=" + c.Query("a")) })
			wire := cacheTestCWire{t: t, app: app}
			answer := func(target string) string {
				var uri fasthttp.URI
				require.NoError(t, uri.Parse(nil, []byte(target)))
				return target + " a=" + string(uri.QueryArgs().Peek("a"))
			}

			cacheTestCRequireReply(t, wire.target(tc.first), cacheMiss, answer(tc.first))
			cacheTestCRequireReply(t, wire.target(tc.second), cacheMiss, answer(tc.second))
			cacheTestCRequireReply(t, wire.target(tc.first), cacheHit, answer(tc.first), "the first spelling keeps its entry")
		})
	}
}

func Test_Cache_Security_RequestBodiesStayDistinct(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Expiration: time.Hour, Methods: []string{fiber.MethodGet, fiber.MethodPost}}))
	app.All("/", func(c fiber.Ctx) error { return c.SendString(c.Method() + ":" + string(c.Body())) })

	for _, step := range []struct{ method, body, cache string }{
		{method: fiber.MethodPost, body: "alice's search", cache: cacheMiss},
		{method: fiber.MethodPost, body: "bob's search", cache: cacheMiss},
		{method: fiber.MethodPost, body: "alice's search", cache: cacheHit},
		{method: fiber.MethodPost, cache: cacheMiss},
		{method: fiber.MethodPost, cache: cacheHit},
		{method: fiber.MethodGet, cache: cacheMiss},
		{method: fiber.MethodGet, body: "alice's search", cache: cacheMiss},
		{method: fiber.MethodGet, cache: cacheHit},
	} {
		var body io.Reader = http.NoBody
		if step.body != "" {
			body = strings.NewReader(step.body)
		}
		got := doRequest(t, app, httptest.NewRequest(step.method, "/", body))
		cacheTestCRequireReply(t, got, step.cache, step.method+":"+step.body, "%s %q", step.method, step.body)
	}
}

// c.Body() answers a request that names a Content-Encoding and sends no body by that coding, with a 501 for
// one it cannot undo. A GET or HEAD is served the entry its key selects, which holds no coding, and what its
// handler answers is neither stored nor allowed to replace that entry; another method keys the coding apart.
func Test_Cache_Security_BodylessContentEncodingStaysDistinct(t *testing.T) {
	t.Parallel()
	read := func(c fiber.Ctx) error { return c.SendString("body=" + string(c.Body())) }
	methods := []string{fiber.MethodGet, fiber.MethodHead, fiber.MethodPost}

	for _, method := range methods {
		keyed := method == fiber.MethodPost
		for _, tc := range []struct {
			encoding, body string
			status         int // what c.Body() leaves on the answer to a request with that encoding and no body
		}{
			{encoding: "compress", status: fiber.StatusNotImplemented, body: "body=Not Implemented"},
			{encoding: "x-compress", status: fiber.StatusNotImplemented, body: "body=Not Implemented"},
			{encoding: "gzip", status: fiber.StatusOK, body: "body=EOF"},
		} {
			t.Run(method+"/"+tc.encoding, func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				app.Use(New(Config{Expiration: time.Hour, Methods: methods}))
				app.Add([]string{fiber.MethodGet, fiber.MethodPost}, "/", read)
				send := func(opts ...apptest.Option) reply { return doRequest(t, app, apptest.Req(method, "/", opts...)) }
				requireReply := func(got reply, cache string, status int, body string) {
					t.Helper()
					require.Equal(t, cache, got.cache)
					require.Equal(t, status, got.status)
					if method != fiber.MethodHead {
						require.Equal(t, body, got.body)
					}
				}

				requireReply(send(), cacheMiss, fiber.StatusOK, "body=")
				requireReply(send(), cacheHit, fiber.StatusOK, "body=")

				coded := []apptest.Option{apptest.WithHeader(fiber.HeaderContentEncoding, tc.encoding)}
				revalidated := send(append(coded, apptest.WithHeader(fiber.HeaderCacheControl, "no-cache"))...)
				if keyed {
					requireReply(revalidated, cacheMiss, tc.status, tc.body)
					requireReply(send(coded...), cacheHit, tc.status, tc.body)
				} else {
					requireReply(revalidated, cacheUnreachable, tc.status, tc.body)
					requireReply(send(coded...), cacheHit, fiber.StatusOK, "body=")
				}

				requireReply(send(), cacheHit, fiber.StatusOK, "body=")
			})
		}
	}

	t.Run("the name spelled as it was sent", func(t *testing.T) {
		t.Parallel()
		wire := cacheTestCExactWire(t, read)
		for _, step := range []struct {
			cache, body string
			lines       []string
		}{
			{cache: cacheMiss, body: "body="},
			{lines: []string{"content-encoding: gzip", "cache-control: no-cache"}, cache: cacheUnreachable, body: "body=EOF"},
			{lines: []string{"content-encoding: gzip"}, cache: cacheHit, body: "body="},
			{cache: cacheHit, body: "body="},
		} {
			cacheTestCRequireReply(t, wire.get(step.lines...), step.cache, step.body, "%v", step.lines)
		}
	})
}

// A downstream cache must split a hit by the headers the key splits by (RFC 9111 §4.1).
func Test_Cache_Security_HitNamesTheHeadersTheKeySplitsBy(t *testing.T) {
	t.Parallel()
	page := func(c fiber.Ctx) error { return c.SendString("page of tenant " + c.Get("X-Tenant")) }
	withHeader := func(name, value string) fiber.Handler {
		return func(c fiber.Ctx) error {
			c.Set(name, value)
			return page(c)
		}
	}

	for _, tc := range []struct {
		route    fiber.Handler // the handler's own, page when nil
		name     string
		wantVary string // of the hit; the miss has the handler's own
		wantCC   string // the start of the hit's Cache-Control
		cfg      Config
	}{
		{name: "the default KeyHeaders", wantVary: "Accept, Accept-Encoding, Accept-Language", wantCC: "public, max-age="},
		{name: "KeyHeaders", cfg: Config{KeyHeaders: []string{"X-Tenant"}}, wantVary: "X-Tenant", wantCC: "public, max-age="},
		{name: "KeyHeaders left empty", cfg: Config{KeyHeaders: []string{}}, wantCC: "public, max-age="},
		{
			name: "KeyCookies", cfg: Config{KeyHeaders: []string{"X-Tenant"}, KeyCookies: []string{"session"}},
			wantVary: "X-Tenant, Cookie", wantCC: "private, max-age=",
		},
		{
			name: "KeyCredentialHeaders", cfg: Config{KeyHeaders: []string{"X-Tenant"}, KeyCredentialHeaders: []string{"X-Token"}},
			wantVary: "X-Tenant, X-Token", wantCC: "private, max-age=",
		},
		{
			name:     "a custom KeyGenerator holds the KeyCredentialHeaders alone",
			cfg:      Config{KeyGenerator: pathKey, KeyHeaders: []string{"X-Tenant"}, KeyCredentialHeaders: []string{"X-Token"}},
			wantVary: "X-Token", wantCC: "private, max-age=",
		},
		{name: "a custom KeyGenerator without any", cfg: Config{KeyGenerator: pathKey, KeyHeaders: []string{"X-Tenant"}}, wantCC: "public, max-age="},
		{
			name: "after the names the response has, none repeated", cfg: Config{KeyHeaders: []string{"X-Tenant", "Accept"}},
			route: withHeader("Vary", "accept, Origin"), wantVary: "accept, Origin, X-Tenant", wantCC: "public, max-age=",
		},
		{name: "DisableCacheControl", cfg: Config{KeyHeaders: []string{"X-Tenant"}, DisableCacheControl: true}},
		{
			name: "a Cache-Control of the handler's own", cfg: Config{KeyHeaders: []string{"X-Tenant"}},
			route: withHeader(fiber.HeaderCacheControl, "max-age=60"), wantCC: "max-age=60",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := tc.cfg
			cfg.Expiration = time.Hour
			app := fiber.New()
			app.Use(New(cfg))
			route := tc.route
			if route == nil {
				route = page
			}
			app.Get("/", route)

			send := func() *http.Response {
				return apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/",
					apptest.WithHeader("X-Tenant", "acme"), apptest.WithHeader("X-Token", "t0ken"), apptest.WithHeader(fiber.HeaderCookie, "session=alice")))
			}
			require.Equal(t, cacheMiss, send().Header.Get("X-Cache"))

			hit := send()
			require.Equal(t, cacheHit, hit.Header.Get("X-Cache"))
			require.Equal(t, "page of tenant acme", apptest.Body(t, hit))
			if tc.wantCC == "" {
				require.Empty(t, hit.Header.Values(fiber.HeaderCacheControl))
			} else {
				require.True(t, strings.HasPrefix(hit.Header.Get(fiber.HeaderCacheControl), tc.wantCC), "Cache-Control %q", hit.Header.Get(fiber.HeaderCacheControl))
			}
			if tc.wantVary == "" {
				require.Empty(t, hit.Header.Values(fiber.HeaderVary))
			} else {
				require.Equal(t, []string{tc.wantVary}, hit.Header.Values(fiber.HeaderVary))
			}
		})
	}
}

// A cache in front reads the field written for it in place of Cache-Control, so a hit has to keep it from storing the page
// as the miss did. A field that lets it store the page is left out, as it says nothing of the time the entry was kept.
func Test_Cache_Security_HitKeepsCachesInFrontFromStoring(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		lines []string
		kept  bool
	}{
		{name: "CDN-Cache-Control", lines: []string{"no-store"}, kept: true},
		{name: "Cdn-Cache-Control", lines: []string{"max-age=60", "private"}, kept: true},
		{name: "Example-CDN-Cache-Control", lines: []string{"max-age=0"}, kept: true},
		{name: "Surrogate-Control", lines: []string{"no-store"}, kept: true},
		{name: "X-Accel-Expires", lines: []string{"0"}, kept: true},
		{name: "CDN-Cache-Control", lines: []string{"max-age=600"}},
		{name: "X-Accel-Expires", lines: []string{"600"}},
		{name: "X-Cache-Control-Note", lines: []string{"no-store"}},
	} {
		t.Run(tc.name+"/"+strings.Join(tc.lines, ","), func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New())
			app.Get("/", func(c fiber.Ctx) error {
				c.Set(fiber.HeaderCacheControl, "max-age=60")
				for _, line := range tc.lines {
					c.Response().Header.Add(tc.name, line)
				}
				return c.SendString("page")
			})
			for _, want := range []string{cacheMiss, cacheHit} {
				resp := apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/"))
				require.Equal(t, want, resp.Header.Get("X-Cache"))
				if want == cacheMiss || tc.kept {
					require.Equal(t, tc.lines, resp.Header.Values(tc.name))
				} else {
					require.Empty(t, resp.Header.Values(tc.name))
				}
			}
		})
	}
}

// What middleware in front says about this hit and what the entry was stored with both hold.
func Test_Cache_Security_HitKeepsRestrictionOfMiddlewareInFront(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, field, front, stored string
		want                       []string // on a hit the middleware in front restricts
		without                    []string // on one it does not
	}{
		{name: "both restrict", field: "CDN-Cache-Control", front: "no-store", stored: "no-cache", want: []string{"no-store", "no-cache"}, without: []string{"no-cache"}},
		{name: "stored grants", field: "Surrogate-Control", front: "no-store", stored: "max-age=600", want: []string{"no-store", "max-age=600"}, without: []string{"max-age=600"}},
		{name: "no list", field: "X-Accel-Expires", front: "0", stored: "600", want: []string{"0"}, without: []string{"600"}},
	} {
		for _, raw := range []bool{false, true} {
			t.Run(tc.name+"/DisableHeaderNormalizing="+strconv.FormatBool(raw), func(t *testing.T) {
				t.Parallel()
				app := fiber.New(fiber.Config{DisableHeaderNormalizing: raw})
				app.Use(func(c fiber.Ctx) error {
					if c.Get("X-Front") != "" {
						c.Set(strings.ToLower(tc.field), tc.front)
					}
					return c.Next()
				}, New(Config{StoreResponseHeaders: true}))
				app.Get("/", func(c fiber.Ctx) error {
					c.Set(fiber.HeaderCacheControl, "max-age=60")
					c.Set(tc.field, tc.stored)
					return c.SendString("page")
				})
				require.Equal(t, cacheMiss, apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/")).Header.Get("X-Cache"))
				for front, want := range map[string][]string{"1": tc.want, "": tc.without} {
					resp := apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeaderIf("X-Front", front)))
					require.Equal(t, cacheHit, resp.Header.Get("X-Cache"))
					require.Equal(t, want, resp.Header.Values(tc.field))
				}
			})
		}
	}
}

// A response that answers an earlier request is stored for no one, and ends no entry.
func Test_Cache_Security_ReplayedResponseIsNotStored(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	app.Get("/", func(c fiber.Ctx) error {
		if c.Get("X-Replay") != "" {
			internalanswer.MarkReplayed(c.RequestCtx())
			c.Set(fiber.HeaderCacheControl, "no-store")
		}
		return c.SendString("page" + c.Get("X-Replay"))
	})
	replay := []string{"X-Replay", "1", fiber.HeaderCacheControl, "no-cache"}
	cacheTestCRequireReply(t, cacheTestCGet(t, app, "/", replay...), cacheUnreachable, "page1")
	cacheTestCRequireReply(t, cacheTestCGet(t, app, "/"), cacheMiss, "page")
	cacheTestCRequireReply(t, cacheTestCGet(t, app, "/", replay...), cacheUnreachable, "page1")
	cacheTestCRequireReply(t, cacheTestCGet(t, app, "/"), cacheHit, "page")
}

// What middleware in front sets for one request is not the page's, so it is not stored for the others.
func Test_Cache_Security_RestrictionOfMiddlewareInFrontIsNotStored(t *testing.T) {
	t.Parallel()
	for _, store := range []bool{false, true} {
		for name, tc := range map[string]struct{ handler, want string }{
			"of the front alone":      {},
			"replaced by the handler": {handler: "no-cache", want: "no-cache"},
		} {
			t.Run(name+"/StoreResponseHeaders="+strconv.FormatBool(store), func(t *testing.T) {
				t.Parallel()
				const field = "CDN-Cache-Control"
				app := fiber.New()
				app.Use(func(c fiber.Ctx) error {
					if c.Get("X-Front") != "" {
						c.Set(field, "no-store")
					}
					return c.Next()
				}, New(Config{StoreResponseHeaders: store}))
				app.Get("/", func(c fiber.Ctx) error {
					if tc.handler != "" {
						c.Set(field, tc.handler)
					}
					return c.SendString("page")
				})
				resp := apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Front", "1")))
				require.Equal(t, cacheMiss, resp.Header.Get("X-Cache"))
				resp = apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/"))
				require.Equal(t, cacheHit, resp.Header.Get("X-Cache"))
				require.Equal(t, tc.want, resp.Header.Get(field))
				resp = apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Front", "1")))
				require.Contains(t, resp.Header.Values(field), "no-store")
			})
		}
	}
}

// The session middleware in front of the cache sends its ID once the hit is written, so the hit has to be private before.
func Test_Cache_HitBehindASessionIsPrivate(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		sentIn       string
		cacheControl string // the handler's own
		want         string
		extractor    extractors.Extractor
	}{
		"cookie":                         {extractor: extractors.FromCookie("sid"), sentIn: fiber.HeaderSetCookie, want: "private, max-age="},
		"header":                         {extractor: extractors.FromHeader("X-Session"), sentIn: "X-Session", want: "private, max-age="},
		"Cache-Control of the handler's": {extractor: extractors.FromCookie("sid"), sentIn: fiber.HeaderSetCookie, cacheControl: "public, max-age=60", want: "public, max-age=60"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(session.New(session.Config{Extractor: tc.extractor}), New())
			app.Get("/", func(c fiber.Ctx) error {
				if tc.cacheControl != "" {
					c.Set(fiber.HeaderCacheControl, tc.cacheControl)
				}
				return c.SendString("page")
			})
			for _, want := range []string{cacheMiss, cacheHit} {
				resp := apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/"))
				require.Equal(t, want, resp.Header.Get("X-Cache"))
				require.NotEmpty(t, resp.Header.Get(tc.sentIn))
				if want == cacheHit {
					require.True(t, strings.HasPrefix(resp.Header.Get(fiber.HeaderCacheControl), tc.want), "Cache-Control %q", resp.Header.Get(fiber.HeaderCacheControl))
				}
			}
		})
	}
}

// Behind a trusted proxy the key takes the host and the scheme from its headers, which a hit has to name as well.
func Test_Cache_Security_HitNamesTheForwardedHeaders(t *testing.T) {
	t.Parallel()
	const forwarded = "X-Forwarded-Host, X-Forwarded-Proto"
	const all = forwarded + ", X-Forwarded-Protocol, X-Forwarded-Ssl, X-Url-Scheme"
	for name, tc := range map[string]struct {
		handlerCC string
		want      string
		proto     string
		cfg       Config
		untrusted bool
	}{
		"trusted peer":                 {proto: "https", cfg: Config{KeyHeaders: []string{fiber.HeaderAccept}}, want: "Accept, " + forwarded},
		"trusted peer, no KeyHeaders":  {proto: "HTTP , https", cfg: Config{KeyHeaders: []string{}}, want: forwarded},
		"no X-Forwarded-Proto":         {cfg: Config{KeyHeaders: []string{}}, want: all},
		"it names no scheme":           {proto: "ws", cfg: Config{KeyHeaders: []string{}}, want: all},
		"other peer":                   {cfg: Config{KeyHeaders: []string{}}, untrusted: true},
		"a KeyGenerator of its own":    {cfg: Config{KeyGenerator: pathKey}},
		"Cache-Control of the handler": {handlerCC: "max-age=60"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			trusted := []string{"0.0.0.0"} // the peer of app.Test
			if tc.untrusted {
				trusted = []string{"192.0.2.1"}
			}
			app := fiber.New(fiber.Config{TrustProxy: true, TrustProxyConfig: fiber.TrustProxyConfig{Proxies: trusted}})
			app.Use(New(tc.cfg))
			app.Get("/", func(c fiber.Ctx) error {
				c.Set(fiber.HeaderCacheControl, tc.handlerCC)
				return c.SendString("page")
			})

			for _, want := range []string{cacheMiss, cacheHit} {
				req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderXForwardedHost, "a.example.com"))
				if tc.proto != "" {
					req.Header.Set(fiber.HeaderXForwardedProto, tc.proto)
				}
				resp := apptest.Do(t, app, req)
				require.Equal(t, want, resp.Header.Get("X-Cache"))
				if want == cacheHit {
					require.Equal(t, tc.want, resp.Header.Get(fiber.HeaderVary))
				}
			}
		})
	}
}

// A cache in front keeps the page of one scheme from the requests of the other, whichever header the proxy sets.
func Test_Cache_Security_SharedCacheKeepsSchemesApart(t *testing.T) {
	t.Parallel()
	plain := [2]string{"X-None", "-"}
	for name, requests := range map[string][2][2]string{
		"X-Forwarded-Ssl alone":   {plain, {fiber.HeaderXForwardedSsl, "on"}},
		"X-Forwarded-Proto":       {{fiber.HeaderXForwardedProto, "http"}, {fiber.HeaderXForwardedProto, "https"}},
		"X-Forwarded-Proto or no": {plain, {fiber.HeaderXForwardedProto, "https"}},
		"X-Url-Scheme alone":      {plain, {fiber.HeaderXUrlScheme, "https"}},
		"no header at all":        {plain, plain},
	} {
		for _, order := range [][2]int{{0, 1}, {1, 0}} {
			t.Run(fmt.Sprint(name, order), func(t *testing.T) {
				t.Parallel()
				app := fiber.New(fiber.Config{TrustProxy: true, TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}}})
				app.Use(New())
				app.Get("/", func(c fiber.Ctx) error { return c.SendString(c.Scheme()) })
				schemeOf := func(header [2]string) (string, http.Header) {
					resp := apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(header[0], header[1])))
					return apptest.Body(t, resp), resp.Header
				}
				first, second := requests[order[0]], requests[order[1]]
				schemeOf(first)
				stored, h := schemeOf(first)
				require.Equal(t, cacheHit, h.Get("X-Cache"))

				selected := true
				for field := range strings.SplitSeq(h.Get(fiber.HeaderVary), ", ") {
					sent := func(header [2]string) string {
						if header[0] == field {
							return header[1]
						}
						return ""
					}
					selected = selected && sent(first) == sent(second)
				}
				want, _ := schemeOf(second)
				require.Equal(t, want == stored, selected, "%q for a request over %s", stored, want)
			})
		}
	}
}

// nginx stores no response whose Vary is longer.
func Test_Cache_Security_DefaultVaryBehindProxyFitsNginx(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{TrustProxy: true, TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}}})
	app.Use(cors.New(cors.Config{AllowOrigins: []string{"https://a.example.com", "https://b.example.com"}}), New(Config{KeyCookies: []string{"lang"}}))
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("page") })
	for _, want := range []string{cacheMiss, cacheHit} {
		resp := apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/",
			apptest.WithHeader(fiber.HeaderXForwardedProto, "https"), apptest.WithHeader(fiber.HeaderOrigin, "https://a.example.com")))
		require.Equal(t, want, resp.Header.Get("X-Cache"))
		vary := resp.Header.Values(fiber.HeaderVary)
		require.Contains(t, vary[0], fiber.HeaderOrigin)
		require.LessOrEqual(t, len(strings.Join(vary, ", ")), 128, vary)
	}
}

// No Vary names a body, so a hit for a request with one is private, unless it is a QUERY's (RFC 10008).
func Test_Cache_Security_HitNamesTheBodyTheKeySplitsBy(t *testing.T) {
	t.Parallel()
	const keyHeaders, bodyFields = "Accept, Accept-Encoding, Accept-Language", ", Content-Encoding, Content-Type, Content-Language, Content-Location"
	for _, tc := range []struct {
		name, method, body, encoding string
		wantCC, wantVary             string
		status                       int
		custom                       bool // keyed by a KeyGenerator of its own that holds the body
	}{
		{
			name: "a POST under a KeyGenerator of its own", method: fiber.MethodPost, body: "x", custom: true,
			status: fiber.StatusOK, wantCC: "private, max-age=",
		},
		{
			name: "a QUERY under a KeyGenerator of its own", method: fiber.MethodQuery, body: "x", custom: true,
			status: fiber.StatusOK, wantCC: "public, max-age=",
		},
		{name: "a GET under a KeyGenerator of its own", method: fiber.MethodGet, custom: true, status: fiber.StatusOK, wantCC: "public, max-age="},
		{name: "a plain GET", method: fiber.MethodGet, status: fiber.StatusOK, wantCC: "public, max-age=", wantVary: keyHeaders},
		{
			name: "a Content-Encoding without a body", method: fiber.MethodPost, encoding: "compress",
			status: fiber.StatusNotImplemented, wantCC: "public, max-age=", wantVary: keyHeaders + bodyFields,
		},
		{name: "a GET with a body", method: fiber.MethodGet, body: "x", status: fiber.StatusOK, wantCC: "private, max-age=", wantVary: keyHeaders + bodyFields},
		{name: "a POST", method: fiber.MethodPost, body: "x", status: fiber.StatusOK, wantCC: "private, max-age=", wantVary: keyHeaders + bodyFields},
		{name: "a QUERY", method: fiber.MethodQuery, body: "x", status: fiber.StatusOK, wantCC: "public, max-age=", wantVary: keyHeaders + bodyFields},
		{name: "a QUERY without a body", method: fiber.MethodQuery, status: fiber.StatusOK, wantCC: "public, max-age=", wantVary: keyHeaders + bodyFields},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := Config{Expiration: time.Hour, Methods: []string{fiber.MethodGet, fiber.MethodPost, fiber.MethodQuery}}
			if tc.custom {
				cfg.KeyGenerator = func(c fiber.Ctx) string { return c.Path() + "|" + string(c.Body()) }
			}
			app := fiber.New()
			app.Use(New(cfg))
			app.All("/", func(c fiber.Ctx) error { return c.SendString("body=" + string(c.Body())) })
			send := func() *http.Response {
				var body io.Reader = http.NoBody
				if tc.body != "" {
					body = strings.NewReader(tc.body)
				}
				req := httptest.NewRequest(tc.method, "/", body)
				apptest.WithHeaderIf(fiber.HeaderContentEncoding, tc.encoding)(req)
				return apptest.Do(t, app, req)
			}
			require.Equal(t, cacheMiss, send().Header.Get("X-Cache"))

			hit := send()
			require.Equal(t, cacheHit, hit.Header.Get("X-Cache"))
			require.Equal(t, tc.status, hit.StatusCode)
			require.True(t, strings.HasPrefix(hit.Header.Get(fiber.HeaderCacheControl), tc.wantCC), "Cache-Control %q", hit.Header.Get(fiber.HeaderCacheControl))
			if tc.wantVary == "" {
				require.Empty(t, hit.Header.Values(fiber.HeaderVary))
			} else {
				require.Equal(t, []string{tc.wantVary}, hit.Header.Values(fiber.HeaderVary))
			}
		})
	}
}

func Test_Cache_Security_NextSkipsTheLookup(t *testing.T) {
	t.Parallel()
	var handled, asked atomic.Int32
	app := fiber.New()
	app.Use(New(Config{Expiration: time.Hour, Next: func(c fiber.Ctx) bool {
		asked.Add(1)
		return c.Get("X-API-Key") == ""
	}}))
	app.Get("/", func(c fiber.Ctx) error {
		handled.Add(1)
		if c.Get("X-API-Key") != "secret" {
			return c.Status(fiber.StatusUnauthorized).SendString("no key")
		}
		return c.SendString("confidential")
	})

	for _, step := range []struct {
		key, cache, body string
		status           int
		handled, asked   int32 // how often the handler has run and Next been asked by then
	}{
		{key: "secret", cache: cacheMiss, status: fiber.StatusOK, body: "confidential", handled: 1, asked: 2},
		{key: "secret", cache: cacheHit, status: fiber.StatusOK, body: "confidential", handled: 1, asked: 3},
		{cache: cacheUnreachable, status: fiber.StatusUnauthorized, body: "no key", handled: 2, asked: 4},
		{key: "secret", cache: cacheHit, status: fiber.StatusOK, body: "confidential", handled: 2, asked: 5},
	} {
		got := cacheTestCGet(t, app, "/", "X-API-Key", step.key)
		require.Equal(t, step.status, got.status, "key %q", step.key)
		cacheTestCRequireReply(t, got, step.cache, step.body, "key %q", step.key)
		require.Equal(t, step.handled, handled.Load(), "handler runs, key %q", step.key)
		require.Equal(t, step.asked, asked.Load(), "times Next was asked, key %q", step.key)
	}
}

func Test_Cache_Security_HitDoesNotShareTheStoredBody(t *testing.T) {
	t.Parallel()
	const body = "card 4111111111111111"
	for _, kind := range storageKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				if c.Get("X-Mask") != "" {
					masked := c.Response().Body()
					for i := range masked {
						if masked[i] >= '0' && masked[i] <= '9' {
							masked[i] = '#'
						}
					}
				}
				return err
			})
			app.Use(New(Config{Storage: storageOf(kind), Expiration: time.Hour}))
			app.Get("/", func(c fiber.Ctx) error { return c.SendString(body) })

			cacheTestCRequireReply(t, cacheTestCGet(t, app, "/"), cacheMiss, body)
			cacheTestCRequireReply(t, cacheTestCGet(t, app, "/", "X-Mask", "1"), cacheHit, "card ################")
			cacheTestCRequireReply(t, cacheTestCGet(t, app, "/"), cacheHit, body, "the entry is as it was stored")
		})
	}
}

func Test_Cache_Security_HitKeepsTheHeadersThatRestrictTheBody(t *testing.T) {
	t.Parallel()
	kept := map[string][]string{}
	for name := range keptHeaders {
		kept[name] = []string{"value of " + name}
	}
	kept[fiber.HeaderContentSecurityPolicy] = []string{"default-src 'none'", "sandbox"}

	for _, kind := range storageKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			// A header set in front of the cache is replaced by the one the response was stored with.
			app.Use(func(c fiber.Ctx) error {
				c.Set(fiber.HeaderXFrameOptions, "SAMEORIGIN")
				return c.Next()
			})
			app.Use(New(Config{Storage: storageOf(kind), Expiration: time.Hour}))
			app.Get("/", func(c fiber.Ctx) error {
				// Deleted before the others are added, as Del moves the last line into its place.
				c.Response().Header.Del(fiber.HeaderXFrameOptions)
				for name, lines := range kept {
					for _, line := range lines {
						c.Response().Header.Add(name, line)
					}
				}
				c.Set(fiber.HeaderAccessControlAllowOrigin, "https://app.example")
				c.Set("X-Request-Id", "first")
				return c.SendString("page")
			})

			for _, want := range []string{cacheMiss, cacheHit} {
				resp := cacheTestAExpect(t, app, "/", want)
				for name, lines := range kept {
					require.Equal(t, lines, resp.Header.Values(name), "%s on a %s", name, want)
				}
			}
			hit := cacheTestAExpect(t, app, "/", cacheHit)
			require.Empty(t, hit.Header.Values(fiber.HeaderAccessControlAllowOrigin))
			require.Empty(t, hit.Header.Values("X-Request-Id"))
		})
	}
}

func Test_Cache_Security_HitKeepsWhatFiberSetsToRestrictTheBody(t *testing.T) {
	t.Parallel()
	upload := filepath.Join(t.TempDir(), "upload.html")
	require.NoError(t, os.WriteFile(upload, []byte("<script>alert(document.domain)</script>"), 0o600))

	app := fiber.New()
	app.Use(New(Config{Expiration: time.Hour}))
	app.Get("/download", func(c fiber.Ctx) error { return c.Download(upload, "upload.html") })
	app.Get("/page", helmet.New(), func(c fiber.Ctx) error { return c.SendString("page") })

	miss := cacheTestAExpect(t, app, "/download", cacheMiss)
	require.Equal(t, `attachment; filename="upload.html"`, miss.Header.Get(fiber.HeaderContentDisposition))
	hit := cacheTestAExpect(t, app, "/download", cacheHit)
	require.Equal(t, miss.Header.Get(fiber.HeaderContentDisposition), hit.Header.Get(fiber.HeaderContentDisposition))

	miss = cacheTestAExpect(t, app, "/page", cacheMiss)
	hit = cacheTestAExpect(t, app, "/page", cacheHit)
	set := 0
	for name, lines := range miss.Header {
		if isKeptHeader([]byte(name)) {
			set++
			require.Equal(t, lines, hit.Header.Values(name), name)
		}
	}
	require.Greater(t, set, 5, "helmet sets a field for most of its protections")
}

// Stored lines replace those set in front of the cache, past the 64 a hit marks without allocating too.
func Test_Cache_Security_HitReplacesTheLinesSetInFrontOfTheCache(t *testing.T) {
	t.Parallel()
	robots := make([]string, 70)
	for i := range robots {
		robots[i] = "r" + strconv.Itoa(i)
	}
	links := []string{"</first.css>; rel=preload; as=style", "</second.js>; rel=preload; as=script"}
	for _, tc := range []struct {
		route fiber.Handler
		want  map[string][]string // on the miss and on the hit
		name  string
		outer [][2]string     // the lines the middleware in front of the cache adds
		front []fiber.Handler // registered ahead of that middleware
	}{
		{
			name:  "the order of lines only the middleware sets, behind helmet",
			front: []fiber.Handler{helmet.New()},
			outer: [][2]string{{fiber.HeaderLink, links[0]}, {fiber.HeaderLink, links[1]}},
			route: func(c fiber.Ctx) error { return c.SendString("page") },
			want:  map[string][]string{fiber.HeaderLink: links},
		},
		{
			name:  "a second line of the field",
			outer: [][2]string{{fiber.HeaderXRobotsTag, "a"}},
			route: func(c fiber.Ctx) error {
				c.Response().Header.Add(fiber.HeaderXRobotsTag, "b")
				return c.SendString("page")
			},
			want: map[string][]string{fiber.HeaderXRobotsTag: {"a", "b"}},
		},
		{
			name:  "past 64 stored lines",
			outer: [][2]string{{fiber.HeaderContentSecurityPolicy, "outer"}},
			route: func(c fiber.Ctx) error {
				c.Response().Header.Del(fiber.HeaderContentSecurityPolicy)
				for _, line := range robots {
					c.Response().Header.Add(fiber.HeaderXRobotsTag, line)
				}
				c.Response().Header.Add(fiber.HeaderContentSecurityPolicy, "inner")
				return c.SendString("page")
			},
			want: map[string][]string{fiber.HeaderContentSecurityPolicy: {"inner"}, fiber.HeaderXRobotsTag: robots},
		},
		{
			name:  "two lines of the field the handler replaces with one",
			outer: [][2]string{{fiber.HeaderXRobotsTag, "outer1"}, {fiber.HeaderXRobotsTag, "outer2"}},
			route: func(c fiber.Ctx) error {
				c.Set(fiber.HeaderXRobotsTag, "inner")
				return c.SendString("page")
			},
			want: map[string][]string{fiber.HeaderXRobotsTag: {"inner"}},
		},
		{
			name:  "two lines of the field the handler replaces with one of their value",
			outer: [][2]string{{fiber.HeaderXRobotsTag, "noindex"}, {fiber.HeaderXRobotsTag, "noindex"}},
			route: func(c fiber.Ctx) error {
				c.Set(fiber.HeaderXRobotsTag, "noindex")
				return c.SendString("page")
			},
			want: map[string][]string{fiber.HeaderXRobotsTag: {"noindex"}},
		},
		{
			name:  "a line the handler sets over with another value",
			outer: [][2]string{{fiber.HeaderContentSecurityPolicy, "outer"}},
			route: func(c fiber.Ctx) error {
				c.Set(fiber.HeaderContentSecurityPolicy, "inner")
				return c.SendString("page")
			},
			want: map[string][]string{fiber.HeaderContentSecurityPolicy: {"inner"}},
		},
		{
			name:  "the lines helmet in front of the cache sets as they are stored",
			front: []fiber.Handler{helmet.New()},
			route: func(c fiber.Ctx) error { return c.SendString("page") },
			want: map[string][]string{
				fiber.HeaderXFrameOptions: {"SAMEORIGIN"}, fiber.HeaderXContentTypeOptions: {"nosniff"},
				fiber.HeaderReferrerPolicy: {"no-referrer"}, fiber.HeaderXXSSProtection: {"0"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			for _, h := range tc.front {
				app.Use(h)
			}
			app.Use(func(c fiber.Ctx) error {
				for _, line := range tc.outer {
					c.Response().Header.Add(line[0], line[1])
				}
				return c.Next()
			})
			app.Use(New(Config{Expiration: time.Hour}))
			app.Get("/", tc.route)

			for _, want := range []string{cacheMiss, cacheHit} {
				resp := cacheTestAExpect(t, app, "/", want)
				for name, lines := range tc.want {
					require.Equal(t, lines, resp.Header.Values(name), "%s on a %s", name, want)
				}
			}
		})
	}
}

// A hit leaves a stored line out only where its replay would write the line back in place.
func Test_heldAsStored(t *testing.T) {
	t.Parallel()
	distinct := make([]string, 0, 2*65) // more stored lines than one mask holds
	for i := range 65 {
		distinct = append(distinct, "X-Line-"+strconv.Itoa(i), "v")
	}
	xfo, csp := fiber.HeaderXFrameOptions, fiber.HeaderContentSecurityPolicy
	for _, tc := range []struct {
		name    string
		trailer string   // a name the response announces for its trailer section
		held    []string // the lines the response holds, each name followed by its value
		stored  []string // the lines of the entry, as held
		want    uint64
	}{
		{
			name: "held as stored", held: []string{xfo, "DENY", csp, "a"},
			stored: []string{csp, "a", xfo, "DENY"}, want: 0b11,
		},
		{
			name: "held with another value", held: []string{xfo, "DENY", csp, "b"},
			stored: []string{xfo, "DENY", csp, "a"}, want: 0b01,
		},
		{name: "not held", stored: []string{xfo, "DENY"}},
		{name: "held twice", held: []string{xfo, "DENY", xfo, "DENY"}, stored: []string{xfo, "DENY"}},
		{name: "stored twice", held: []string{csp, "a"}, stored: []string{csp, "a", csp, "b"}},
		{name: "held under another spelling", held: []string{"x-frame-options", "DENY"}, stored: []string{xfo, "DENY"}},
		{
			name: "held in two spellings", held: []string{xfo, "DENY", "x-frame-options", "DENY"},
			stored: []string{xfo, "DENY"},
		},
		{name: "past 64 stored lines", held: distinct, stored: distinct},
		{
			name: "a trailer announced", trailer: "X-Checksum", held: []string{xfo, "DENY"},
			stored: []string{xfo, "DENY"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var h fasthttp.ResponseHeader
			h.DisableNormalizing()
			for name, value := range apptest.Pairs(tc.held) {
				h.Add(name, value)
			}
			if tc.trailer != "" {
				require.NoError(t, h.SetTrailer(tc.trailer))
			}
			var stored []cachedHeader
			for name, value := range apptest.Pairs(tc.stored) {
				stored = append(stored, cachedHeader{key: []byte(name), value: []byte(value)})
			}
			require.Equal(t, tc.want, heldAsStored(&h, stored))
		})
	}
}

// An entry's lines share one buffer, so each key and value is capped where it ends.
func Test_copyLines(t *testing.T) {
	t.Parallel()
	require.Nil(t, copyLines(nil))
	lines := []cachedHeader{
		{key: []byte("A"), value: []byte("1")},
		{key: []byte("B"), value: []byte{}},
		{key: []byte("C"), value: []byte("3")},
	}
	copied := copyLines(lines)
	require.Equal(t, lines, copied)
	lines[0].key[0] = 'Z'
	require.Equal(t, "A", string(copied[0].key), "the copy shares no byte with the lines")
	for i := range copied {
		require.Equal(t, len(copied[i].key), cap(copied[i].key))
		require.Equal(t, len(copied[i].value), cap(copied[i].value))
	}
	value := copied[0].value
	value = append(value, 'x')
	require.Equal(t, "1x", string(value))
	require.Equal(t, "B", string(copied[1].key), "an append to a value cannot write into the next key")
}

func Test_isKeptHeader(t *testing.T) {
	t.Parallel()
	for name := range keptHeaders {
		require.LessOrEqual(t, len(name), maxKeptHeaderLen, name)
		// Without StoreResponseHeaders a miss asks only isKeptHeader of each line.
		require.False(t, isIgnoredHeader([]byte(name)), "a kept name is never ignored: %s", name)
		for _, spelled := range []string{name, strings.ToLower(name), strings.ToUpper(name)} {
			require.True(t, isKeptHeader([]byte(spelled)), spelled)
		}
	}
	for _, name := range []string{"", "X-Request-Id", fiber.HeaderLocation, fiber.HeaderSetCookie, fiber.HeaderAccessControlAllowOrigin, strings.Repeat("a", maxKeptHeaderLen+1)} {
		require.False(t, isKeptHeader([]byte(name)), name)
	}
}

// Concurrent requests whose query has more parameters than the key spells out.
func Test_Cache_Security_Concurrent_QueryParamDoS(t *testing.T) {
	t.Parallel()
	app, count := cacheTestAOrigin(New(Config{Expiration: 1 * time.Hour}), "response")

	url := cacheTestCQuery(200, "p%[1]d=v%[1]d")
	const numRequests = 100
	var wg sync.WaitGroup
	var errCount atomic.Int32
	for range numRequests {
		wg.Go(func() {
			resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, url, http.NoBody))
			if err != nil {
				errCount.Add(1)
				return
			}
			if resp.StatusCode != fiber.StatusOK {
				errCount.Add(1)
			}
		})
	}
	wg.Wait()

	require.Equal(t, int32(0), errCount.Load(), "No errors should occur during concurrent requests")
	// First request creates cache, rest should hit it
	require.LessOrEqual(t, count.Load(), int32(numRequests))
}

func Test_Cache_Security_MultiDimensionInjection(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{
		Expiration: 1 * time.Hour,
		KeyHeaders: []string{"X-Header-1", "X-Header-2"},
		KeyCookies: []string{"cookie1", "cookie2"},
	}))

	var count int
	app.Get("/", func(c fiber.Ctx) error {
		count++
		return c.SendString(fmt.Sprintf("h1=%s,h2=%s,c1=%s,c2=%s",
			c.Get("X-Header-1"), c.Get("X-Header-2"),
			c.Cookies("cookie1"), c.Cookies("cookie2")))
	})

	// Test combinations that should create distinct cache entries.
	// expected is the echoed body; cookie values with octets outside the RFC 6265
	// cookie-octet set (e.g. backslash) are rejected by fasthttp and arrive empty,
	// while header values keep them.
	testCases := []struct {
		header1  string
		header2  string
		cookie1  string
		cookie2  string
		expected string
	}{
		// Normal values
		{"value1", "value2", "cookie1", "cookie2", "h1=value1,h2=value2,c1=cookie1,c2=cookie2"},
		// Injection attempts with delimiters
		{"value|injected", "normal", "normal", "normal", "h1=value|injected,h2=normal,c1=normal,c2=normal"},
		{"normal", "value:injected", "normal", "normal", "h1=normal,h2=value:injected,c1=normal,c2=normal"},
		{"normal", "normal", "value|injected", "normal", "h1=normal,h2=normal,c1=value|injected,c2=normal"},
		{"normal", "normal", "normal", "value:injected", "h1=normal,h2=normal,c1=normal,c2=value:injected"},
		// Multiple delimiters
		{"value|with|pipes", "value:with:colons", "normal", "normal", "h1=value|with|pipes,h2=value:with:colons,c1=normal,c2=normal"},
		// Backslashes: kept in headers, rejected in cookies
		{"value\\with\\backslash", "normal", "normal", "normal", "h1=value\\with\\backslash,h2=normal,c1=normal,c2=normal"},
		{"normal", "normal", "cookie\\value", "normal", "h1=normal,h2=normal,c1=,c2=normal"},
		// Combined escapes
		{"value\\|mixed", "normal", "normal", "normal", "h1=value\\|mixed,h2=normal,c1=normal,c2=normal"},
		{"normal", "value\\:mixed", "normal", "normal", "h1=normal,h2=value\\:mixed,c1=normal,c2=normal"},
	}

	for i, tc := range testCases {
		got := cacheTestCGet(t, app, "/", "X-Header-1", tc.header1, "X-Header-2", tc.header2,
			"Cookie", fmt.Sprintf("cookie1=%s; cookie2=%s", tc.cookie1, tc.cookie2))
		require.Equal(t, fiber.StatusOK, got.status, "Test case %d failed", i)
		require.Equal(t, tc.expected, got.body, "Test case %d failed", i)
	}

	require.Equal(t, len(testCases), count, "All test cases should create distinct cache entries")
}

// Test_Cache_Security_KeyHeaderRepeatedFieldLines asserts that every field line
// of a key header, or of a header the response varies on, reaches the cache key:
// a request that sends one field line must not be served the entry stored for a
// request that sent two.
//
// A name may arrive on more than one line, and that is equivalent to the
// comma-joined form on the wire (RFC 9110 Section 5.2). The key used to hash
// only the first line, so a request sending the header twice keyed identically
// to one sending just that first value — and got served its cached response.
func Test_Cache_Security_KeyHeaderRepeatedFieldLines(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		cfg  Config
		vary bool // the response varies on X-Tenant, which the key does not name
	}{
		{name: "KeyHeaders", cfg: Config{Expiration: 1 * time.Hour, KeyHeaders: []string{"X-Tenant"}}},
		{name: "Vary", cfg: Config{Expiration: time.Minute}, vary: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wire := cacheTestCWireOf(t, &tc.cfg, func(c fiber.Ctx) error {
				if tc.vary {
					c.Set("Vary", "X-Tenant")
				}
				return cacheTestCEchoTenants(c)
			})
			twoLines := []string{"public", "acme-private"}

			cacheTestCRequireReply(t, wire.field("X-Tenant", twoLines...), cacheMiss, "tenant:public;acme-private;")
			cacheTestCRequireReply(t, wire.field("X-Tenant", "public"), cacheMiss, "tenant:public;",
				"the single-line request must not hit the two-line entry")

			// The header being absent is also its own variant, not the same as one
			// present with an empty value.
			require.Equal(t, cacheMiss, wire.field("X-Tenant").cache)
			require.Equal(t, cacheMiss, wire.field("X-Tenant", "").cache,
				"an empty value must not key like an absent header")

			// Each variant still caches on its own key.
			cacheTestCRequireReply(t, wire.field("X-Tenant", twoLines...), cacheHit, "tenant:public;acme-private;")
			cacheTestCRequireReply(t, wire.field("X-Tenant", "public"), cacheHit, "tenant:public;")
		})
	}
}

// Test_Cache_Security_MultiLineResponseHeaders asserts that the directives
// deciding cacheability are read from every field line, not just the first.
//
// Repeated field lines are equivalent to the comma-joined form on the wire
// (RFC 9110 Section 5.2), so a "Vary: X-Tenant", a "Vary: *" or a
// "Cache-Control: no-store" on a second line binds exactly as much as one on
// the first. Reading only the first line dropped them: the Vary case served one
// tenant's response to another, and the other two cached a response the origin
// had said not to store.
func Test_Cache_Security_MultiLineResponseHeaders(t *testing.T) {
	t.Parallel()
	// newApp returns an app whose response carries a field line of header for each of lines.
	newApp := func(header string, lines ...string) *fiber.App {
		app := fiber.New()
		app.Use(New(Config{Expiration: time.Hour}))
		app.Get("/", func(c fiber.Ctx) error {
			for _, line := range lines {
				c.Response().Header.Add(header, line)
			}
			return c.SendString("tenant:" + c.Get("X-Tenant"))
		})
		return app
	}

	t.Run("vary on a later line still partitions", func(t *testing.T) {
		t.Parallel()
		wire := cacheTestCWire{t: t, app: newApp(fiber.HeaderVary, fiber.HeaderAcceptEncoding, "X-Tenant")}

		cacheTestCRequireReply(t, wire.field("X-Tenant", "acme"), cacheMiss, "tenant:acme")
		cacheTestCRequireReply(t, wire.field("X-Tenant", "globex"), cacheMiss, "tenant:globex",
			"a different X-Tenant must not hit acme's entry")

		// Each tenant still caches on its own key.
		cacheTestCRequireReply(t, wire.field("X-Tenant", "acme"), cacheHit, "tenant:acme")
	})

	for _, tc := range []struct {
		name   string
		header string
		lines  []string
	}{
		{name: "vary star on a later line blocks caching", header: fiber.HeaderVary, lines: []string{fiber.HeaderAcceptEncoding, "*"}},
		{name: "no-store on a later line blocks caching", header: fiber.HeaderCacheControl, lines: []string{"max-age=600", "no-store"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wire := cacheTestCWire{t: t, app: newApp(tc.header, tc.lines...)}

			require.Equal(t, cacheUnreachable, wire.field("X-Tenant", "acme").cache)
			cacheTestCRequireReply(t, wire.field("X-Tenant", "globex"), cacheUnreachable, "tenant:globex")
		})
	}
}

// Test_JoinedHeader covers the field-line joiner the cacheability checks read
// through, including that a value returned for one name survives the PeekAll
// calls made for the next — those reuse the header's slice-header scratch, not
// the value bytes it points at.
func Test_JoinedHeader(t *testing.T) {
	t.Parallel()
	var h fasthttp.ResponseHeader
	require.Nil(t, joinedHeader(&h, fiber.HeaderVary, true), "absent header")

	h.Add(fiber.HeaderCacheControl, "no-store")
	h.Add(fiber.HeaderVary, fiber.HeaderAcceptEncoding)
	h.Add(fiber.HeaderVary, "X-Tenant")

	cacheControl := joinedHeader(&h, fiber.HeaderCacheControl, true)
	require.Equal(t, "no-store", string(cacheControl))

	require.Equal(t, "Accept-Encoding,X-Tenant", string(joinedHeader(&h, fiber.HeaderVary, true)))
	require.Equal(t, "no-store", string(cacheControl), "an earlier result must survive a later PeekAll")

	var req fasthttp.RequestHeader
	req.Add(fiber.HeaderCacheControl, "max-age=0")
	req.Add(fiber.HeaderCacheControl, "no-store")
	require.Equal(t, "max-age=0,no-store", string(joinedHeader(&req, fiber.HeaderCacheControl, true)))
}

// Test_Cache_Security_CookieKeyedOnEveryFieldLine asserts that a Cookie
// arriving on more than one field line is keyed on in full.
//
// fasthttp answers Cookie from its own store, and what it reports depends on
// whether that store has been collected: uncollected, Peek returns only the
// first field line and PeekAll returns them unmerged; collected, both return one
// merged entry. Reading either directly let a request sending
//
//	Cookie: a=1
//	Cookie: session=<someone>
//
// key like one sending just "a=1", so the second client was served the first
// one's page.
func Test_Cache_Security_CookieKeyedOnEveryFieldLine(t *testing.T) {
	t.Parallel()
	wire := cacheTestCWireOf(t, &Config{Expiration: time.Hour, KeyHeaders: []string{"Cookie"}},
		func(c fiber.Ctx) error { return c.SendString("page-for:" + c.Cookies("session")) })

	cacheTestCRequireReply(t, wire.field("Cookie", "a=1", "session=attacker"), cacheMiss, "page-for:attacker")
	cacheTestCRequireReply(t, wire.field("Cookie", "a=1"), cacheMiss, "page-for:",
		"a request without the session cookie must not hit that entry")
	cacheTestCRequireReply(t, wire.field("Cookie", "a=1", "session=victim"), cacheMiss, "page-for:victim",
		"a different session must not hit the attacker's entry")

	// Each variant still caches on its own key, and the key does not depend on
	// whether the handler happened to read a cookie first.
	cacheTestCRequireReply(t, wire.field("Cookie", "a=1", "session=attacker"), cacheHit, "page-for:attacker")
	cacheTestCRequireReply(t, wire.field("Cookie", "a=1", "session=victim"), cacheHit, "page-for:victim")
}

func Test_Cache_Security_DelimiterCollisionPrevention(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Expiration: 1 * time.Hour, KeyHeaders: []string{"X-Header"}, KeyCookies: []string{"session"}}))

	var responses []string
	app.Get("/", func(c fiber.Ctx) error {
		response := fmt.Sprintf("h=%s,c=%s", c.Get("X-Header"), c.Cookies("session"))
		responses = append(responses, response)
		return c.SendString(response)
	})

	// These pairs should NOT collide after escaping
	testCases := []struct {
		header string
		cookie string
	}{
		{"value1|part2", "normal"}, // Pipe in header
		{"value1", "part2|normal"}, // Different structure but similar
		{"value:test", "cookie"},   // Colon in header
		{"value", "test:cookie"},   // Colon in cookie
		{"a|b:c", "d"},             // Mixed delimiters
		{"a", "b:c|d"},             // Different arrangement
		{"\\|", "test"},            // Backslash-pipe sequence
		{"\\", "|test"},            // Separated backslash and pipe
	}

	for i, tc := range testCases {
		got := cacheTestCGet(t, app, "/", "X-Header", tc.header, "Cookie", "session="+tc.cookie)
		require.Equal(t, fiber.StatusOK, got.status, "Test case %d failed", i)
		require.Equal(t, fmt.Sprintf("h=%s,c=%s", tc.header, tc.cookie), got.body, "Test case %d failed", i)
	}

	require.Len(t, responses, len(testCases), "All test cases should create distinct cache entries")
	seen := make(map[string]bool)
	for _, resp := range responses {
		require.False(t, seen[resp], "Response should be unique: %s", resp)
		seen[resp] = true
	}
}

// Test_Cache_Security_EscapeKeyDelimiters_Unit is a direct regression test for the
// escapeKeyDelimiters function, ensuring backslashes are escaped to prevent collisions
// between e.g. a literal "a\pb" and the escaped form of "a|b" → "a\pb".
func Test_Cache_Security_EscapeKeyDelimiters_Unit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input    string
		expected string
	}{
		// Fast path: no special characters
		{"hello", "hello"},
		{"", ""},
		{"foo/bar?baz=1", "foo/bar?baz=1"},
		// Pipe escaping
		{"a|b", "a\\pb"},
		// Colon escaping
		{"a:b", "a\\cb"},
		// Backslash escaping (regression: fast path must also check for \)
		{"a\\b", "a\\\\b"},
		// Backslash-pipe sequence must not collide with escaped pipe
		{"a\\pb", "a\\\\pb"}, // literal \p → \\p (differs from escaped | → \p)
		{"a\\cb", "a\\\\cb"}, // literal \c → \\c (differs from escaped : → \c)
		// Mixed delimiters
		{"k|v:w\\x", "k\\pv\\cw\\\\x"},
		// Multiple consecutive
		{"||", "\\p\\p"},
		{"::", "\\c\\c"},
		{"\\\\", "\\\\\\\\"},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("escape_%q", tt.input), func(t *testing.T) {
			t.Parallel()
			result := escapeKeyDelimiters(tt.input)
			require.Equal(t, tt.expected, result, "escapeKeyDelimiters(%q)", tt.input)
		})
	}

	// Verify no collisions between pairs that would collide without backslash escaping
	collisionPairs := [][2]string{
		{"a\\pb", "a|b"}, // literal \p vs escaped |
		{"a\\cb", "a:b"}, // literal \c vs escaped :
		{"\\\\", "\\"},   // double backslash vs single
		{"x\\py", "x|y"},
	}
	for _, pair := range collisionPairs {
		t.Run(fmt.Sprintf("no_collision_%q_vs_%q", pair[0], pair[1]), func(t *testing.T) {
			t.Parallel()
			a := escapeKeyDelimiters(pair[0])
			b := escapeKeyDelimiters(pair[1])
			require.NotEqual(t, a, b, "escapeKeyDelimiters(%q) must differ from escapeKeyDelimiters(%q)", pair[0], pair[1])
		})
	}
}

// Test_Cache_BoundKeySegment_ReservedPrefixHashed verifies that the bounding
// helpers re-hash any segment that already starts with the reserved hashPrefix,
// so a short literal "sha256:..." value cannot collide with a genuinely-hashed
// long segment. Normal short values (including prefixes of "sha256:") must pass
// through verbatim so the fast path is preserved.
func Test_Cache_BoundKeySegment_ReservedPrefixHashed(t *testing.T) {
	t.Parallel()
	hashed := func(s string) string {
		sum := sha256.Sum256([]byte(s))
		return hashPrefix + hex.EncodeToString(sum[:])
	}

	t.Run("short reserved-prefix value is re-hashed", func(t *testing.T) {
		t.Parallel()
		// Short enough to skip the length bound, but starts with "sha256:".
		input := hashPrefix + strings.Repeat("a", 8)
		require.LessOrEqual(t, len(input), maxKeyDimensionSegmentLength)

		got := boundKeySegment(input)
		require.NotEqual(t, input, got, "reserved-prefix value must not pass through verbatim")
		require.True(t, strings.HasPrefix(got, hashPrefix))
		require.Equal(t, hashed(input), got)

		// appendBoundKeySegment must agree with boundKeySegment.
		require.Equal(t, got, string(appendBoundKeySegment(nil, input)))
	})

	for _, tc := range []struct {
		name  string
		input string
	}{
		{name: "normal short value passes through verbatim", input: "plain"},
		// "sha256" (no colon) is a prefix of "sha256:" but is NOT in the reserved
		// namespace, so it must pass through verbatim (regression guard against
		// reversed HasPrefix arguments).
		{name: "prefix of reserved namespace is not over-hashed", input: "sha256"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.input, boundKeySegment(tc.input))
			require.Equal(t, tc.input, string(appendBoundKeySegment(nil, tc.input)))
		})
	}
}

// Test_Cache_Security_QueryBody_RawHashDomain verifies that the QUERY body is
// always hashed over its RAW bytes, never the escaped form. Mixing the two
// domains would let a small body collide with a large one: "a|" repeated escapes
// to "a\p" repeated, which must NOT hash-collide with a body that already
// contains the literal bytes "a\p" repeated.
func Test_Cache_Security_QueryBody_RawHashDomain(t *testing.T) {
	t.Parallel()
	app, count := cacheTestAOrigin(New(Config{Expiration: time.Hour, Methods: []string{fiber.MethodQuery}}), "response")

	// bodyA: 130 raw bytes (<=192, takes the verbatim branch); escapes to
	// "a\p" x65 = 195 bytes (>192), so it is hashed over the RAW "a|" x65.
	bodyA := strings.Repeat("a|", 65)
	// bodyB: 195 raw bytes of literal "a\p" (>192), hashed over the RAW bytes.
	// If the small branch hashed the escaped form, bodyA and bodyB would collide.
	bodyB := strings.Repeat("a\\p", 65)
	require.NotEqual(t, bodyA, bodyB)

	doQuery := func(body string) string {
		return apptest.Expect(t, app, cacheTestQuery(body), fiber.StatusOK).Header.Get("X-Cache")
	}

	require.Equal(t, cacheMiss, doQuery(bodyA))
	require.Equal(t, cacheMiss, doQuery(bodyB), "distinct bodies must not collide")
	require.Equal(t, int32(2), count.Load())
	require.Equal(t, cacheHit, doQuery(bodyA), "identical body must hit cache")
	require.Equal(t, int32(2), count.Load())
}

// The binders pick a decoder by Content-Type and Body inflates by
// Content-Encoding, so the same bytes declared otherwise are another query.
func Test_Cache_Security_QueryBody_KeyedWithItsMetadata(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Expiration: 1 * time.Hour, Methods: []string{fiber.MethodQuery}}))
	app.Query("/", func(c fiber.Ctx) error {
		var filter struct {
			Category string `json:"category" form:"category"`
		}
		if err := c.Bind().Body(&filter); err != nil {
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		}
		return c.SendString("category=" + filter.Category)
	})

	doQuery := func(header, value string) reply {
		return doRequest(t, app, cacheTestQuery(`{"category":"shoes"}`,
			apptest.WithHeader(fiber.HeaderContentType, fiber.MIMEApplicationJSON), apptest.WithHeader(header, value)))
	}

	cacheTestCRequireReply(t, doQuery(fiber.HeaderContentType, fiber.MIMEApplicationForm), cacheMiss, "category=")
	cacheTestCRequireReply(t, doQuery(fiber.HeaderContentType, fiber.MIMEApplicationJSON), cacheMiss, "category=shoes",
		"the same bytes as JSON are a different query")
	require.NotEqual(t, cacheHit, doQuery(fiber.HeaderContentEncoding, "gzip").cache,
		"the same bytes declared compressed are a different query")
	// The rest of the metadata of RFC 9110 Section 8 a request describes its content with (RFC 10008 Section 2.7).
	cacheTestCRequireReply(t, doQuery(fiber.HeaderContentLanguage, "de"), cacheMiss, "category=shoes")
	cacheTestCRequireReply(t, doQuery(fiber.HeaderContentLocation, "/filter"), cacheMiss, "category=shoes")
	cacheTestCRequireReply(t, doQuery(fiber.HeaderContentType, fiber.MIMEApplicationJSON), cacheHit, "category=shoes")
}

func Test_Cache_Security_QueryBody_CannotInjectAuthorizationSuffix(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Expiration: 1 * time.Hour, Methods: []string{fiber.MethodQuery}}))

	var count atomic.Int32
	app.Query("/", func(c fiber.Ctx) error {
		count.Add(1)
		c.Set(fiber.HeaderCacheControl, "public, max-age=60")
		return c.SendString("handler auth=" + c.Get(fiber.HeaderAuthorization))
	})

	const authHeader = "Bearer victim-token"
	const baseBody = "B"
	authSum := sha256.Sum256([]byte(authHeader))
	authHash := hex.EncodeToString(authSum[:])
	craftedBody := baseBody + "|auth=" + authHash

	cacheTestAExpectStatus(t, app, cacheTestQuery(baseBody, apptest.WithHeader(fiber.HeaderAuthorization, authHeader)),
		cacheMiss, fiber.StatusOK)

	unauthResp := cacheTestAExpectStatus(t, app, cacheTestQuery(craftedBody), cacheMiss, fiber.StatusOK)
	require.Equal(t, "handler auth=", apptest.Body(t, unauthResp))
	require.Equal(t, int32(2), count.Load())
}

// With StreamRequestBody the key must not drain a QUERY body it cannot bound, nor key two such bodies alike.
func Test_Cache_Security_QueryBody_StreamedBodyLimit(t *testing.T) {
	t.Parallel()
	const limit = 1024
	app := fiber.New(fiber.Config{StreamRequestBody: true, BodyLimit: limit})
	app.Use(New(Config{Expiration: time.Hour, Methods: []string{fiber.MethodQuery}}))
	app.Query("/", func(c fiber.Ctx) error {
		streamed := c.Request().IsBodyStream()
		body := []byte(nil)
		if streamed {
			var err error
			if body, err = io.ReadAll(c.BodyStream()); err != nil {
				return fmt.Errorf("read body stream: %w", err)
			}
		} else {
			body = c.Body()
		}
		return c.SendString(fmt.Sprintf("%.1s%d streamed=%v", body, len(body), streamed))
	})

	doQuery := func(body string, chunked bool) reply {
		t.Helper()
		req := cacheTestQuery(body)
		if chunked {
			req.TransferEncoding = []string{"chunked"}
		}
		got := doRequest(t, app, req)
		require.Equal(t, fiber.StatusOK, got.status)
		return got
	}

	for _, chunked := range []bool{false, true} {
		for _, fill := range []string{"A", "B"} {
			cacheTestCRequireReply(t, doQuery(strings.Repeat(fill, 4*limit), chunked), cacheUnreachable,
				fill+"4096 streamed=true", "chunked=%v", chunked)
		}
	}

	cacheTestCRequireReply(t, doQuery("small", true), cacheUnreachable, "s5 streamed=true",
		"a chunked body has no length to bound")
	// only-if-cached forbids the handler for a body the key cannot hold too.
	onlyIfCached := cacheTestQuery("small")
	onlyIfCached.TransferEncoding = []string{"chunked"}
	onlyIfCached.Header.Set(fiber.HeaderCacheControl, "only-if-cached")
	cacheTestAExpectStatus(t, app, onlyIfCached, cacheUnreachable, fiber.StatusGatewayTimeout)
	for _, want := range []string{cacheMiss, cacheHit} {
		cacheTestCRequireReply(t, doQuery("small", false), want, "s5 streamed=false")
	}
	require.Equal(t, cacheMiss, doQuery("other", false).cache)
}

// With StreamRequestBody the default key reads a body of declared length, a GET's too, so its handler finds no
// stream. An empty stream, a request Next skips and a KeyGenerator of its own leave the stream to the handler.
func Test_Cache_BodyStreamIsLeftToTheHandlerUnlessTheKeyReadsIt(t *testing.T) {
	t.Parallel()
	findsStream := func(c fiber.Ctx) error { return c.SendString(strconv.FormatBool(c.Request().BodyStream() != nil)) }
	for _, tc := range []struct {
		name string
		body string // sent with its length declared
		want string // whether the handler finds the stream
		cfg  Config
	}{
		{name: "an empty stream", want: "true"},
		{name: "a body the key reads", body: "abc", want: "false"},
		{
			name: "a request Next skips", body: "abc", want: "true",
			cfg: Config{Next: func(fiber.Ctx) bool { return true }},
		},
		{
			name: "a KeyGenerator of its own", body: "abc", want: "true",
			cfg: Config{KeyGenerator: func(c fiber.Ctx) string { return c.Path() }},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{StreamRequestBody: true})
			tc.cfg.Expiration = time.Hour
			app.Use(New(tc.cfg))
			app.Get("/", findsStream)

			req := httptest.NewRequest(fiber.MethodGet, "/", strings.NewReader(tc.body))
			req.Header.Set(fiber.HeaderContentLength, strconv.Itoa(len(tc.body)))
			apptest.ExpectBody(t, app, req, fiber.StatusOK, tc.want)
		})
	}
}

// A body that fails to arrive is no body to key by: the handler gets the error of the read, never its text as the body.
func Test_Cache_FailedBodyStreamIsLeftToTheHandler(t *testing.T) {
	t.Parallel()
	errRead := errors.New("read failed")
	app := fiber.New(fiber.Config{StreamRequestBody: true})
	app.Use(New())
	app.Get("/", func(c fiber.Ctx) error {
		body, err := c.Bind().BodyBytes()
		require.ErrorIs(t, err, errRead)
		require.Empty(t, body)
		return c.SendString("incomplete")
	})
	serve := func(cacheControl string) *fasthttp.RequestCtx {
		fctx := &fasthttp.RequestCtx{}
		fctx.Request.SetRequestURI("/")
		fctx.Request.Header.Set(fiber.HeaderCacheControl, cacheControl)
		fctx.Request.SetBodyStream(io.MultiReader(strings.NewReader("ab"), iotest.ErrReader(errRead)), 5)
		app.Handler()(fctx)
		require.Equal(t, cacheUnreachable, cacheTestXCache(fctx))
		return fctx
	}

	require.Equal(t, "incomplete", string(serve("").Response.Body()))
	require.Equal(t, fiber.StatusGatewayTimeout, serve("only-if-cached").Response.StatusCode())
}

// countingReader yields zeros and counts how many were read.
type countingReader struct {
	left int
	read int
}

func (r *countingReader) Read(p []byte) (int, error) {
	if r.left == 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.left)
	clear(p[:n])
	r.left -= n
	r.read += n
	return n, nil
}

// Measuring a stream with Response.Body read all of it into memory first.
func Test_Cache_Security_StreamIsNotBufferedToMeasureIt(t *testing.T) {
	t.Parallel()
	const maxBytes = 1024

	for name, tc := range map[string]struct {
		maxBytes uint
		size     int
		declared bool
		stored   bool
	}{
		"declared, too large":     {maxBytes: maxBytes, size: 64 * maxBytes, declared: true},
		"undeclared":              {maxBytes: maxBytes, size: 64 * maxBytes},
		"undeclared, no MaxBytes": {size: 64 * maxBytes},
		"declared, fits":          {maxBytes: maxBytes, size: maxBytes / 2, declared: true, stored: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stream := &countingReader{left: tc.size}
			app := fiber.New()
			app.Use(New(Config{MaxBytes: tc.maxBytes, Expiration: time.Hour}))
			app.Get("/", func(c fiber.Ctx) error {
				if tc.declared {
					return c.SendStream(stream, tc.size)
				}
				return c.SendStream(stream)
			})

			fctx := cacheTestServe(app.Handler(), "/")

			require.Equal(t, fiber.StatusOK, fctx.Response.StatusCode())
			if tc.stored {
				require.Equal(t, cacheMiss, cacheTestXCache(fctx))
				require.Equal(t, tc.size, stream.read)
				return
			}
			require.Equal(t, cacheUnreachable, cacheTestXCache(fctx))
			require.True(t, fctx.Response.IsBodyStream())
			require.Zero(t, stream.read)
		})
	}
}

// Test_VaryCookie_KeyIsStableAcrossCookieCollection pins the reason
// keyFieldLines forces fasthttp's lazy cookie collection before reading the
// field lines.
//
// The Vary key is built twice per miss: once before the handler runs, and once
// after, to store under. The cookies are collected in between, and collection
// re-serializes every Cookie line into a single merged entry. Peeking the raw
// lines on one side of that and the merged entry on the other made the two keys
// differ, so the entry was stored under a key no lookup would ever produce —
// every request missed, and each one stranded another entry.
func Test_VaryCookie_KeyIsStableAcrossCookieCollection(t *testing.T) {
	t.Parallel()
	wire := cacheTestCWireOf(t, &Config{Expiration: time.Hour}, func(c fiber.Ctx) error {
		c.Response().Header.Set(fiber.HeaderVary, fiber.HeaderCookie)
		return c.SendString("page-for:" + c.Cookies("session"))
	})

	cacheTestCRequireReply(t, wire.field("Cookie", "a=1", "session=alice"), cacheMiss, "page-for:alice")
	cacheTestCRequireReply(t, wire.field("Cookie", "a=1", "session=alice"), cacheHit, "page-for:alice",
		"the store key and the lookup key must agree across cookie collection")

	// Stability must not have come from keying everything alike: a different
	// session still parts company, and the merged single-line spelling of the
	// same cookies reaches the entry the two lines stored.
	cacheTestCRequireReply(t, wire.field("Cookie", "a=1", "session=bob"), cacheMiss, "page-for:bob")
	cacheTestCRequireReply(t, wire.field("Cookie", "a=1; session=alice"), cacheHit, "page-for:alice")
}

// Test_RequestHeader_SecondFieldLine asserts that a request header the cache
// acts on is seen wherever it sits among its field lines.
func Test_RequestHeader_SecondFieldLine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		header string
		why    string
		want   string   // its X-Cache status
		lines  []string // the field lines of a request that must not be taken for a plain one
	}{
		{
			// Peek returns only the first, so a scan of it alone read an empty first
			// line as "no credential" — and the request would then have been keyed
			// and served as anonymous, handing it whatever the anonymous entry held.
			//
			// Since this response permits no shared caching, carrying a credential
			// means the entry is refused outright — which only happens if the scan
			// looked past the empty first line.
			name:   "a credential on a later Authorization line",
			header: fiber.HeaderAuthorization,
			lines:  []string{"", "Bearer alice"},
			want:   cacheUnreachable,
			why:    "a credential on a later field line must not be read as anonymous",
		},
		{
			// The RFC 9111 §5.4 no-cache fallback is honored on a repeated Pragma
			// line, not only the first.
			name:   "no-cache on a later Pragma line",
			header: "Pragma",
			lines:  []string{"token", "no-cache"},
			want:   cacheMiss,
			why:    "no-cache on a later Pragma line must still force revalidation",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wire := cacheTestCWireOf(t, &Config{Expiration: time.Hour},
				func(c fiber.Ctx) error { return c.SendString("body") })

			// Prime an anonymous entry.
			require.Equal(t, cacheMiss, wire.get().cache)
			require.Equal(t, cacheHit, wire.get().cache)

			require.Equal(t, tc.want, wire.field(tc.header, tc.lines...).cache, tc.why)
		})
	}
}

// Test_AuthorizationHash_CoversEveryFieldLine asserts the value hashed into the
// key is the whole comma-joined credential. Hashing only the first field line
// put two principals that share it in the same partition, so one read the
// other's response.
func Test_AuthorizationHash_CoversEveryFieldLine(t *testing.T) {
	t.Parallel()
	wire := cacheTestCWireOf(t, &Config{Expiration: time.Hour}, func(c fiber.Ctx) error {
		// Opt in to shared caching so an authorized response is stored at all,
		// which is what lets the key partition be observed.
		c.Set(fiber.HeaderCacheControl, "public")
		// Echo the last field line so the body shows which principal the
		// handler ran for. Indexed defensively: a single-line case added later
		// should fail the assertion, not panic here.
		lines := c.Request().Header.PeekAll(fiber.HeaderAuthorization)
		last := ""
		if len(lines) > 0 {
			last = string(lines[len(lines)-1])
		}
		return c.SendString("body for:" + last)
	})

	// Both principals share the first field line and differ only on the second.
	cacheTestCRequireReply(t, wire.field("Authorization", "Bearer shared", "Bearer alice"), cacheMiss, "body for:Bearer alice")
	cacheTestCRequireReply(t, wire.field("Authorization", "Bearer shared", "Bearer alice"), cacheHit, "body for:Bearer alice")
	cacheTestCRequireReply(t, wire.field("Authorization", "Bearer shared", "Bearer bob"), cacheMiss, "body for:Bearer bob",
		"principals differing only on a later field line must not share a partition")
}

// Trailer, Connection-named, Proxy-Connection and Proxy-Authentication-Info fields are not stored (RFC 9110 §7.6.1).
func Test_StoreResponseHeaders_DropsConnectionAndProxyFields(t *testing.T) {
	t.Parallel()
	sent := map[string]string{"X-Hop": "hop", "X-Other": "other", "X-Keep": "kept"}
	for _, tc := range []struct {
		name, connection, trailer string
		dropped, kept             []string
	}{
		{name: "none named", kept: []string{"X-Hop", "X-Other", "X-Keep"}},
		{name: "one named", connection: "X-Hop", dropped: []string{"X-Hop"}, kept: []string{"X-Other", "X-Keep"}},
		{name: "two named in another case", connection: "x-hop, X-OTHER", dropped: []string{"X-Hop", "X-Other"}, kept: []string{"X-Keep"}},
		{name: "named beside an option", connection: "keep-alive, X-Other", dropped: []string{"X-Other"}, kept: []string{"X-Hop", "X-Keep"}},
		{name: "a Trailer field", trailer: "Expires", kept: []string{"X-Hop", "X-Other", "X-Keep"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New(Config{Expiration: time.Hour, StoreResponseHeaders: true}))
			app.Get("/", func(c fiber.Ctx) error {
				if tc.connection != "" {
					c.Response().Header.Set(fiber.HeaderConnection, tc.connection)
				}
				if tc.trailer != "" {
					c.Response().Header.Set(fiber.HeaderTrailer, tc.trailer)
				}
				for name, value := range sent {
					c.Set(name, value)
				}
				c.Set("Proxy-Authentication-Info", `nextnonce="abc"`)
				c.Set("Proxy-Connection", "keep-alive")
				return c.SendString("hi")
			})

			miss := cacheTestAExpect(t, app, "/", cacheMiss)
			resp := cacheTestAExpect(t, app, "/", cacheHit)
			require.Equal(t, tc.trailer != "", len(miss.Trailer) > 0, "the client reads a Trailer field into Trailer")
			require.Empty(t, resp.Trailer)
			require.Empty(t, resp.Header.Values("Proxy-Authentication-Info"))
			require.Empty(t, resp.Header.Values("Proxy-Connection"))
			for _, name := range tc.dropped {
				require.Empty(t, resp.Header.Values(name), name)
			}
			for _, name := range tc.kept {
				require.Equal(t, []string{sent[name]}, resp.Header.Values(name), name)
			}
		})
	}
}

// A field the entry keeps apart from its other headers labels the body or decided its lifetime, and a kept header
// restricts what a client does with the body, so a response whose Connection names one is not stored rather than
// replayed without it (RFC 9110 §7.6.1): an attachment would be served for the browser to render.
func Test_Cache_ConnectionNamingAFieldTheEntryKeepsIsNotStored(t *testing.T) {
	t.Parallel()
	for _, connection := range []string{
		fiber.HeaderCacheControl, "keep-alive, content-encoding", fiber.HeaderContentType,
		fiber.HeaderETag, fiber.HeaderExpires, fiber.HeaderVary,
		fiber.HeaderContentDisposition, "keep-alive, x-frame-options", fiber.HeaderContentSecurityPolicy,
	} {
		t.Run(connection, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New(Config{Expiration: time.Hour}))
			app.Get("/", func(c fiber.Ctx) error {
				c.Attachment("upload.html")
				c.Response().Header.Set(fiber.HeaderConnection, connection)
				return c.SendString("<script>alert(document.domain)</script>")
			})

			cacheTestAExpect(t, app, "/", cacheUnreachable)
			cacheTestAExpect(t, app, "/", cacheUnreachable)
		})
	}
}

// Test_SetCookie2ResponseIsNotStored covers the obsolete RFC 2965 spelling.
// fasthttp does not route it into its cookie store, so h.Cookies() alone does
// not see it and the response would have been stored and shared.
func Test_SetCookie2ResponseIsNotStored(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	app := fiber.New()
	app.Use(New(Config{Expiration: time.Hour}))
	app.Get("/", func(c fiber.Ctx) error {
		n := calls.Add(1)
		c.Response().Header.Set("Set-Cookie2", fmt.Sprintf(`session="secret-%d"; Version="1"`, n))
		return c.SendString(fmt.Sprintf("page-for-client-%d", n))
	})

	for i := 1; i <= 2; i++ {
		cacheTestAExpectBody(t, app, "/", cacheUnreachable, fmt.Sprintf("page-for-client-%d", i))
	}
	require.Equal(t, int32(2), calls.Load())
}

// Test_VaryContentType_KeyIsStableAcrossTheFormFold pins that a Vary'd
// Content-Type keys the same before and after the handler runs.
//
// The key is built twice per miss — once to look an entry up, once to store it
// — and the form accessors lowercase the request's own Content-Type in place in
// between. Reading whatever spelling arrived on one side and the folded value
// on the other stored each entry under a key no lookup would produce, so a
// route with "Vary: Content-Type" missed on every second request and stranded
// an entry each time.
func Test_VaryContentType_KeyIsStableAcrossTheFormFold(t *testing.T) {
	t.Parallel()
	for spelling, body := range map[string]string{
		"Application/X-WWW-Form-Urlencoded": "a=1",
		"application/x-www-form-urlencoded": "a=1",
		"Multipart/Form-Data; BOUNDARY=AbC": "--AbC\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n1\r\n--AbC--\r\n",
	} {
		t.Run(spelling, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			// Kept as sent, as a form fasthttp parses passes the cache by.
			app := fiber.New(fiber.Config{DisablePreParseMultipartForm: true})
			app.Use(New(Config{Expiration: time.Hour, Methods: []string{fiber.MethodGet, fiber.MethodPost}}))
			app.Post("/", func(c fiber.Ctx) error {
				calls.Add(1)
				c.Response().Header.Set(fiber.HeaderVary, fiber.HeaderContentType)
				// Reading a form value is what folds the header mid-request.
				return c.SendString("v=" + c.FormValue("a"))
			})

			do := func() string {
				req := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader(body))
				req.Header.Set(fiber.HeaderContentType, spelling)
				resp := apptest.Do(t, app, req)
				return resp.Header.Get("X-Cache")
			}

			require.Equal(t, cacheMiss, do())
			require.Equal(t, cacheHit, do(), "the store key and the lookup key must agree across the fold")
			require.Equal(t, cacheHit, do())
			require.Equal(t, int32(1), calls.Load())
		})
	}
}

func Test_Cache_PreParsedMultipartPassesTheCacheBy(t *testing.T) {
	t.Parallel()
	parts := make([]string, 0, 21)
	for i := range 20 {
		parts = append(parts, "--XBOUNDARYX\r\nContent-Disposition: form-data; name=\"f"+strconv.Itoa(i)+"\"\r\n\r\nv\r\n")
	}
	body := strings.Join(append(parts, "--XBOUNDARYX--\r\n"), "")
	for _, tc := range []struct {
		name   string
		method string
		coded  string // the name of a Content-Encoding, with which fasthttp leaves the form alone
		server fiber.Config
		want   [2]string // the X-Cache of two identical requests
		next   bool      // Next skips the middleware, so only-if-cached reaches the handler
	}{
		{name: "GET", method: fiber.MethodGet, want: [2]string{cacheUnreachable, cacheUnreachable}},
		{name: "skipped by Next", method: fiber.MethodGet, next: true, want: [2]string{cacheUnreachable, cacheUnreachable}},
		{name: "POST", method: fiber.MethodPost, want: [2]string{cacheUnreachable, cacheUnreachable}},
		{name: "kept as sent", method: fiber.MethodPost, server: fiber.Config{DisablePreParseMultipartForm: true}, want: [2]string{cacheMiss, cacheHit}},
		{name: "coded", method: fiber.MethodPost, coded: "content-encoding", server: fiber.Config{DisableHeaderNormalizing: true}, want: [2]string{cacheMiss, cacheHit}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(tc.server)
			cfg := Config{Expiration: time.Hour, Methods: []string{fiber.MethodGet, fiber.MethodHead, fiber.MethodPost}}
			if tc.next {
				cfg.Next = func(fiber.Ctx) bool { return true }
			}
			app.Use(New(cfg))
			var calls atomic.Int32
			app.All("/", func(c fiber.Ctx) error { calls.Add(1); return c.SendString("form") })
			send := func(cacheControl string) *http.Request {
				req := httptest.NewRequest(tc.method, "/", strings.NewReader(body))
				req.Header.Set(fiber.HeaderContentType, "multipart/form-data; boundary=XBOUNDARYX")
				if tc.coded != "" {
					req.Header[tc.coded] = []string{"identity"}
				}
				if cacheControl != "" {
					req.Header.Set(fiber.HeaderCacheControl, cacheControl)
				}
				return req
			}
			for _, want := range tc.want {
				cacheTestAExpect(t, app, send(""), want)
			}
			handled := calls.Load()
			if tc.next {
				cacheTestAExpectStatus(t, app, send("only-if-cached"), cacheUnreachable, fiber.StatusOK)
				require.Equal(t, handled+1, calls.Load(), "a request Next skips must reach the handler")
				return
			}
			if tc.want[1] == cacheHit {
				cacheTestAExpectStatus(t, app, send("only-if-cached"), cacheHit, fiber.StatusOK)
			} else {
				cacheTestAExpectStatus(t, app, send("only-if-cached"), cacheUnreachable, fiber.StatusGatewayTimeout)
			}
			require.Equal(t, handled, calls.Load(), "only-if-cached must not reach the handler")
		})
	}
}

// A key dimension named by the response's Vary or by KeyHeaders partitions whatever case header names keep.
func Test_PartitionsWithoutHeaderNormalizing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		send               func(value string) *http.Request
		values             [2]string
		name, header, vary string // header is the dimension the body echoes; vary the response's Vary
		cfg                Config
	}{
		// A header the key does not hold, so that only the Vary tells the two apart.
		{
			name: "Vary", cfg: Config{Expiration: time.Hour}, header: "X-Tenant", vary: "X-Tenant", values: [2]string{"acme", "beta"},
			send: func(tenant string) *http.Request { return cacheTestCReq("/", "X-Tenant", tenant) },
		},
		{
			name: "KeyHeaders", cfg: Config{Expiration: time.Hour, KeyHeaders: []string{"X-Tenant"}}, header: "X-Tenant", values: [2]string{"acme", "beta"},
			send: func(tenant string) *http.Request { return cacheTestCReq("/", "X-Tenant", tenant) },
		},
	} {
		for _, disable := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/DisableHeaderNormalizing=%v", tc.name, disable), func(t *testing.T) {
				t.Parallel()
				app := fiber.New(fiber.Config{DisableHeaderNormalizing: disable})
				app.Use(New(tc.cfg))
				app.All("/", func(c fiber.Ctx) error {
					if tc.vary != "" {
						c.Response().Header.Set(fiber.HeaderVary, tc.vary)
					}
					return c.SendString("body-for:" + c.Get(tc.header))
				})
				do := func(value string) reply { return doRequest(t, app, tc.send(value)) }

				cacheTestCRequireReply(t, do(tc.values[0]), cacheMiss, "body-for:"+tc.values[0])
				cacheTestCRequireReply(t, do(tc.values[1]), cacheMiss, "body-for:"+tc.values[1], "another value must not hit the first one's entry")
				cacheTestCRequireReply(t, do(tc.values[1]), cacheHit, "body-for:"+tc.values[1])
				cacheTestCRequireReply(t, do(tc.values[0]), cacheHit, "body-for:"+tc.values[0])
			})
		}
	}
}

// Test_CachedRedirectKeepsItsLocation asserts a cached 3xx is replayed with
// somewhere to go.
//
// 300 and 301 are cacheable statuses, but with the default
// StoreResponseHeaders:false only the body, status, Content-Type and
// Content-Encoding were kept — so the first client got "301 Location: /new" and
// every client after it a bare 301 it could not follow.
func Test_CachedRedirectKeepsItsLocation(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Expiration: time.Hour}))
	app.Get("/old", func(c fiber.Ctx) error {
		c.Set("X-Extra", "not-stored")
		return c.Redirect().Status(fiber.StatusMovedPermanently).To("/new")
	})
	app.Get("/hop", func(c fiber.Ctx) error {
		c.Response().Header.Set(fiber.HeaderConnection, fiber.HeaderLocation)
		return c.Redirect().Status(fiber.StatusMovedPermanently).To("/new")
	})

	resp := cacheTestAExpect(t, app, "/old", cacheMiss)
	require.Equal(t, fiber.StatusMovedPermanently, resp.StatusCode)
	require.Equal(t, "/new", resp.Header.Get("Location"))

	resp = cacheTestAExpect(t, app, "/old", cacheHit)
	require.Equal(t, fiber.StatusMovedPermanently, resp.StatusCode)
	require.Equal(t, "/new", resp.Header.Get("Location"), "a cached redirect must keep its destination")
	// Only the destination is kept, not response headers at large — that is
	// still what StoreResponseHeaders is for.
	require.Empty(t, resp.Header.Get("X-Extra"))

	// A Location the response names in Connection is hop-by-hop (RFC 9110 Section 7.6.1), so it is not kept.
	cacheTestAExpect(t, app, "/hop", cacheMiss)
	require.Empty(t, cacheTestAExpect(t, app, "/hop", cacheHit).Header.Values(fiber.HeaderLocation))
}

// A 405 must carry Allow (RFC 9110 Section 15.5.6), so a hit sends it without StoreResponseHeaders as well.
func Test_CachedMethodNotAllowedKeepsItsAllow(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	app.Get("/:status", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderAllow, "POST, PUT")
		return c.SendStatus(fiber.Params[int](c, "status"))
	})

	cacheTestAExpect(t, app, "/405", cacheMiss)
	require.Equal(t, "POST, PUT", cacheTestAExpect(t, app, "/405", cacheHit).Header.Get(fiber.HeaderAllow))
	cacheTestAExpect(t, app, "/200", cacheMiss)
	require.Empty(t, cacheTestAExpect(t, app, "/200", cacheHit).Header.Get(fiber.HeaderAllow))
}

// With DisableHeaderNormalizing a credential under another spelling, even beside an empty canonical line, is seen.
func Test_Authorization_DetectedWithoutHeaderNormalizing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, token string
		lines       []string
	}{
		{name: "in lower case", lines: []string{"authorization: Bearer alice-secret"}, token: "Bearer alice-secret"},
		{name: "beside an empty canonical line", lines: []string{"Authorization:", "authorization: Bearer alice"}, token: "Bearer alice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wire := cacheTestCExactWire(t, func(c fiber.Ctx) error {
				if tok := cmp.Or(c.Get("Authorization"), c.Get("authorization")); tok != "" {
					return c.SendString("PRIVATE for " + tok)
				}
				return c.SendString("PUBLIC")
			})

			cacheTestCRequireReply(t, wire.get(tc.lines...), cacheUnreachable, "PRIVATE for "+tc.token, "an authorized response must not enter the shared store")
			cacheTestCRequireReply(t, wire.get(), cacheMiss, "PUBLIC", "an anonymous request must not be served the authorized response")
			cacheTestCRequireReply(t, wire.get(), cacheHit, "PUBLIC")
		})
	}
}

// Test_RequestDirectives_HonoredWithoutHeaderNormalizing covers the same
// lookup for the request directives, which are read the same way: a lower-case
// "cache-control: no-store" was ignored outright.
func Test_RequestDirectives_HonoredWithoutHeaderNormalizing(t *testing.T) {
	t.Parallel()
	wire := cacheTestCExactWire(t, func(c fiber.Ctx) error { return c.SendString("body") })

	require.Equal(t, cacheMiss, wire.get().cache)
	require.Equal(t, cacheHit, wire.get().cache)
	require.Empty(t, wire.get("cache-control: no-store").cache, "no-store must be honored whatever case it arrived in")
	require.Equal(t, cacheMiss, wire.get("cache-control: no-cache").cache, "no-cache must force revalidation")
}

// Test_Cache_NonCanonicalResponseNamesAreNotDuplicated checks that the fields
// this middleware writes from an entry are not emitted a second time beside the
// spelling the handler chose for them.
//
// Under DisableHeaderNormalizing the stored key is whatever the handler wrote,
// so a byte-for-byte lookup found neither the value to honor nor the line to
// replace. Every field then went out twice, and the second Cache-Control was
// the "public" this middleware synthesizes on a hit when it believes the
// response carries none — telling a downstream shared cache it may store and
// share a response whose origin never said so.
func Test_Cache_NonCanonicalResponseNamesAreNotDuplicated(t *testing.T) {
	t.Parallel()
	// Lower case throughout, which is legal on the wire and is what
	// DisableHeaderNormalizing preserves.
	lower := [][2]string{
		{"cache-control", "max-age=60"},
		{"age", "0"},
		{"etag", `"v1"`},
		{"expires", "Wed, 21 Oct 2099 07:28:00 GMT"},
		{"date", time.Now().UTC().Format(http.TimeFormat)},
	}
	single := []string{
		fiber.HeaderCacheControl, fiber.HeaderAge, fiber.HeaderETag, fiber.HeaderExpires, fiber.HeaderDate,
	}

	for _, normalize := range []bool{true, false} {
		t.Run(fmt.Sprintf("normalize=%v", normalize), func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{DisableHeaderNormalizing: !normalize})
			app.Use(New(Config{StoreResponseHeaders: true, Expiration: time.Minute}))
			app.Get("/", func(c fiber.Ctx) error {
				for _, header := range lower {
					c.Response().Header.Set(header[0], header[1])
				}
				return c.SendString("body")
			})

			for _, want := range []string{cacheMiss, cacheHit} {
				resp := cacheTestAExpect(t, app, "/", want)
				cacheTestCRequireOneLine(t, resp, want, single...)

				// The origin said max-age, never public. Synthesizing one is
				// what lifts RFC 9111 Section 3.5 for a downstream shared cache.
				require.NotContains(t, resp.Header.Get(fiber.HeaderCacheControl), "public",
					"the handler's Cache-Control must be the one that goes out (%s)", want)
			}
		})
	}
}

// Test_Cache_NonCanonicalResponseNamesAreHonored checks that the values behind
// those spellings still decide what they are supposed to decide, whichever
// spelling the handler used.
func Test_Cache_NonCanonicalResponseNamesAreHonored(t *testing.T) {
	t.Parallel()
	// Each case asserts the same outcome under both header-name settings: the
	// spelling a handler picks is not allowed to change what the cache does.
	tests := []struct {
		handler  fiber.Handler
		assert   func(t *testing.T, resp *http.Response)
		name     string
		statuses []string
	}{
		{
			name: "a cached redirect keeps its destination",
			handler: func(c fiber.Ctx) error {
				c.Status(fiber.StatusMovedPermanently)
				c.Response().Header.Set("location", "/new")
				return nil
			},
			statuses: []string{cacheMiss, cacheHit},
			assert: func(t *testing.T, resp *http.Response) {
				t.Helper()
				require.Equal(t, fiber.StatusMovedPermanently, resp.StatusCode)
				require.Equal(t, "/new", resp.Header.Get(fiber.HeaderLocation))
			},
		},
		{
			// Stale on arrival, so there is nothing worth storing. Missing the
			// header meant storing it for the configured minute instead.
			name: "an Expires in the past is not stored",
			handler: func(c fiber.Ctx) error {
				c.Response().Header.Set("expires", "Wed, 21 Oct 2020 07:28:00 GMT")
				return c.SendString("body")
			},
			statuses: []string{cacheUnreachable, cacheUnreachable},
			assert: func(t *testing.T, resp *http.Response) {
				t.Helper()
				require.Equal(t, "Wed, 21 Oct 2020 07:28:00 GMT", resp.Header.Get(fiber.HeaderExpires))
			},
		},
		{
			// no-store is a refusal to keep the response at all.
			name: "no-store is obeyed",
			handler: func(c fiber.Ctx) error {
				c.Response().Header.Set("cache-control", "no-store")
				return c.SendString("body")
			},
			statuses: []string{cacheUnreachable, cacheUnreachable},
			assert:   func(_ *testing.T, _ *http.Response) {},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, normalize := range []bool{true, false} {
				app := fiber.New(fiber.Config{DisableHeaderNormalizing: !normalize})
				app.Use(New(Config{StoreResponseHeaders: true, Expiration: time.Minute}))
				app.Get("/", tc.handler)

				for _, want := range tc.statuses {
					resp := apptest.Do(t, app, "/")
					require.Equal(t, want, resp.Header.Get("X-Cache"), "normalize=%v", normalize)
					tc.assert(t, resp)
				}
			}
		})
	}
}

// Test_Cache_OuterMiddlewareHeaderNamesAreNotDuplicated covers the other side
// of the same lookup: a middleware that runs before this one has already
// written to the response by the time a hit is served, so the fields replayed
// from the entry are written over lines that are there in whatever spelling
// that middleware chose.
//
// Set matches the key byte for byte, so under DisableHeaderNormalizing it
// appended rather than replaced and the response went out with both — the
// stored value and a stale copy of the same field, with nothing to say which
// one a recipient should read.
func Test_Cache_OuterMiddlewareHeaderNamesAreNotDuplicated(t *testing.T) {
	t.Parallel()
	for _, normalize := range []bool{true, false} {
		t.Run(fmt.Sprintf("normalize=%v", normalize), func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{DisableHeaderNormalizing: !normalize})
			app.Use(func(c fiber.Ctx) error {
				c.Response().Header.Set("cache-control", "max-age=5")
				c.Response().Header.Set("etag", `"outer"`)
				c.Response().Header.Set("expires", "Wed, 21 Oct 2099 07:28:00 GMT")
				return c.Next()
			})
			app.Use(New(Config{StoreResponseHeaders: true, Expiration: time.Minute}))
			app.Get("/", func(c fiber.Ctx) error { return c.SendString("body") })

			for _, want := range []string{cacheMiss, cacheHit} {
				resp := cacheTestAExpect(t, app, "/", want)
				cacheTestCRequireOneLine(t, resp, want, fiber.HeaderCacheControl, fiber.HeaderETag, fiber.HeaderExpires)
			}
		})
	}
}

// Test_Cache_SetCookie2IsSeenWhateverItsCase checks the second cookie header
// against the same standard as the first.
//
// Set-Cookie has a store of its own in fasthttp, which every spelling is routed
// into, so the guard found it either way. Set-Cookie2 — the obsolete RFC 2965
// spelling, which hands the client a session just the same — is an ordinary
// field, so a byte-for-byte lookup found only the canonical one. A handler
// writing it in lower case had a personalized response stored and replayed to
// every later client whose request matched the key.
func Test_Cache_SetCookie2IsSeenWhateverItsCase(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"Set-Cookie2", "set-cookie2"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
			app.Use(New(Config{Expiration: time.Minute}))

			var n atomic.Int64
			app.Get("/", func(c fiber.Ctx) error {
				id := n.Add(1)
				c.Response().Header.Set(name, fmt.Sprintf("session=client-%d; Version=1", id))
				return c.SendString(fmt.Sprintf("private to client-%d", id))
			})

			for range 2 {
				resp := apptest.Do(t, app, "/")
				require.Equal(t, cacheUnreachable, resp.Header.Get("X-Cache"),
					"a response naming a cookie is never stored")
			}
			require.Equal(t, int64(2), n.Load(), "each client must reach the handler")
		})
	}
}

// Test_Cache_QuotedDirective covers a Cache-Control whose extension value is a
// quoted-string containing commas.
//
// The directive scan split on every comma, so the tokens inside the quotes were
// read as directives of their own. A response saying nothing about sharing was
// therefore taken to have said "public" — enough to pass the gate that lets a
// cookie-setting response be stored, after which its body went to later clients
// with only the cookie removed. RFC 9111 §5.2 makes the value a quoted-string;
// a comma inside one does not end the directive.
func Test_Cache_QuotedDirective(t *testing.T) {
	t.Parallel()
	const noSharing = "a token inside a quoted extension value does not authorize sharing"
	uncacheable := []string{cacheUnreachable, cacheUnreachable}

	for _, tc := range []struct {
		name  string
		cc    string
		why   string
		cache []string // the X-Cache status of each request, sent one after the other
	}{
		{name: `ext="a, public, b"`, cc: `ext="a, public, b"`, why: noSharing, cache: uncacheable},
		{name: `ext="a, s-maxage=99, b"`, cc: `ext="a, s-maxage=99, b"`, why: noSharing, cache: uncacheable},
		// The escaped quote must not end the value early either, or the scan
		// resumes inside the string and finds the token after it.
		{name: `ext="a\", public, b"`, cc: `ext="a\", public, b"`, why: noSharing, cache: uncacheable},
		// The control: a quoted value must not hide the directives written beside it.
		{
			name:  `ext="a, b", public`,
			cc:    `ext="a, b", public`,
			why:   "public written outside the quotes still authorizes sharing",
			cache: []string{cacheMiss, cacheHit},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New(Config{Expiration: time.Minute}))

			var n atomic.Int64
			app.Get("/", func(c fiber.Ctx) error {
				id := n.Add(1)
				c.Response().Header.Set(fiber.HeaderCacheControl, tc.cc)
				c.Response().Header.Set(fiber.HeaderSetCookie, fmt.Sprintf("session=client-%d", id))
				return c.SendString(fmt.Sprintf("private to client-%d", id))
			})

			wantRuns := int64(0)
			for _, want := range tc.cache {
				resp := apptest.Do(t, app, "/")
				require.Equal(t, want, resp.Header.Get("X-Cache"), tc.why)
				if want != cacheHit {
					wantRuns++
				}
			}
			require.Equal(t, wantRuns, n.Load(), "every request not answered from the cache must reach the handler")
		})
	}
}

// Test_Cache_EveryStaleSpellingIsReplaced covers a response that already
// carries two spellings of a field this middleware writes.
//
// Writing through the first one found and stopping there left the other in
// place, so the value written here went out beside a stale copy of the same
// field — the pair the write exists to prevent, reached by a response that had
// already been touched twice before the cache saw it.
func Test_Cache_EveryStaleSpellingIsReplaced(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
	// Two middlewares ahead of the cache, each choosing its own spelling.
	// Three spellings of each field: the canonical one SetBytesV replaces on its
	// own, plus two more that only the scan can reach. One is what a loop that
	// stops at the first match leaves behind.
	app.Use(func(c fiber.Ctx) error {
		c.Response().Header.Set("cache-control", "max-age=5")
		c.Response().Header.Set("etag", `"lower"`)
		return c.Next()
	})
	app.Use(func(c fiber.Ctx) error {
		c.Response().Header.Add("CACHE-CONTROL", "max-age=7")
		c.Response().Header.Add("ETAG", `"upper"`)
		return c.Next()
	})
	app.Use(func(c fiber.Ctx) error {
		c.Response().Header.Add(fiber.HeaderCacheControl, "max-age=6")
		c.Response().Header.Add(fiber.HeaderETag, `"canonical"`)
		return c.Next()
	})
	app.Use(New(Config{StoreResponseHeaders: true, Expiration: time.Minute}))
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("body") })

	// The miss carries both lines because both middlewares wrote one and the
	// cache writes neither on that path — their business, not this one's.
	cacheTestAExpect(t, app, "/", cacheMiss)

	// The hit is where this middleware writes them from the entry, and there it
	// owns the field: one line, whatever spellings it had to replace.
	resp := cacheTestAExpect(t, app, "/", cacheHit)

	cacheTestCRequireOneLine(t, resp, "hit", fiber.HeaderCacheControl, fiber.HeaderETag)
}

// Test_Cache_CookieKeyedEntriesStayPerSession pins that a cache keyed on Cookie
// keeps one entry per session whatever the header-name setting is.
//
// The Cookie dimension is read after forcing fasthttp's cookie collection,
// which moves the field lines out of the general header store — so a
// case-insensitive walk of that store finds nothing there. It finds them all
// the same, because the iterator yields the collected cookies separately under
// the canonical name. Were that not so, every request would hash an empty
// Cookie dimension and distinct sessions would collapse onto one key, which is
// one client's private response served to another.
func Test_Cache_CookieKeyedEntriesStayPerSession(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"KeyHeaders", "Vary"} {
		for _, normalize := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/normalize=%v", mode, normalize), func(t *testing.T) {
				t.Parallel()
				cfg := Config{Expiration: time.Minute}
				if mode == "KeyHeaders" {
					cfg.KeyHeaders = []string{fiber.HeaderCookie}
				}

				app := fiber.New(fiber.Config{DisableHeaderNormalizing: !normalize})
				app.Use(New(cfg))
				app.Get("/", func(c fiber.Ctx) error {
					if mode == "Vary" {
						c.Set(fiber.HeaderVary, fiber.HeaderCookie)
					}
					return c.SendString("private to " + c.Cookies("sess"))
				})
				wire := cacheTestCWire{t: t, app: app}

				do := func(cookieHeader, session string) reply {
					req := fasthttp.AcquireRequest()
					defer fasthttp.ReleaseRequest(req)
					if !normalize {
						req.Header.DisableNormalizing()
					}
					req.Header.SetMethod(fiber.MethodGet)
					req.SetRequestURI("/")
					req.Header.SetHost("example.com")
					req.Header.Set(cookieHeader, "sess="+session)
					return wire.serve(req)
				}

				// alice populates an entry and then reads her own back, so a
				// miss below means a different key rather than an uncacheable
				// response.
				do(fiber.HeaderCookie, "alice")
				cacheTestCRequireReply(t, do(fiber.HeaderCookie, "alice"), cacheHit, "private to alice")

				cacheTestCRequireReply(t, do(fiber.HeaderCookie, "bob"), cacheMiss, "private to bob", "bob must not land on alice's entry")

				// And the same when the name arrives in lower case, which is
				// what HTTP/2 and HTTP/3 put on the wire.
				cacheTestCRequireReply(t, do("cookie", "carol"), cacheMiss, "private to carol",
					"carol must not land on an earlier session's entry")
				cacheTestCRequireReply(t, do("cookie", "carol"), cacheHit, "private to carol")
			})
		}
	}
}

// Test_Cache_LongHeaderNameIsNotIgnored covers the length guard on the
// ignore-list lookup. No name this middleware refuses to carry between
// requests is anywhere near that long, so a longer one is by definition not
// one of them and must be stored and replayed like any other.
func Test_Cache_LongHeaderNameIsNotIgnored(t *testing.T) {
	t.Parallel()
	long := "X-" + strings.Repeat("a", maxIgnoredHeaderLen)
	require.Greater(t, len(long), maxIgnoredHeaderLen)

	app := fiber.New()
	app.Use(New(Config{StoreResponseHeaders: true, Expiration: time.Minute}))
	app.Get("/", func(c fiber.Ctx) error {
		c.Set(long, "kept")
		return c.SendString("body")
	})

	for _, want := range []string{cacheMiss, cacheHit} {
		resp := cacheTestAExpect(t, app, "/", want)
		require.Equal(t, "kept", resp.Header.Get(long), "a name too long to be on the list is carried (%s)", want)
	}
}

// Test_Cache_ReplayClearsEveryStoredSpelling covers the clear that runs before
// the stored field lines are appended back.
//
// DelBytes matches the stored key byte for byte, so under
// DisableHeaderNormalizing a line this response already carries under another
// spelling survived it and the append landed beside it — two lines of one
// field, which is the pair the clear exists to prevent. The fields the
// middleware writes from the entry's own slots go through setFieldLine and were
// already covered; these are the ones replayed from StoreResponseHeaders.
func Test_Cache_ReplayClearsEveryStoredSpelling(t *testing.T) {
	t.Parallel()
	// The spelling this middleware sees on the way out varies per request, so
	// the entry stores one and the response being replayed onto carries
	// another.
	var n atomic.Int64
	spellings := []string{"X-Tenant", "x-tenant", "X-TENANT"}

	app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
	app.Use(func(c fiber.Ctx) error {
		c.Response().Header.Set(spellings[n.Add(1)%int64(len(spellings))], "from-middleware")
		return c.Next()
	})
	app.Use(New(Config{StoreResponseHeaders: true, Expiration: time.Minute}))
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("body") })

	for _, want := range []string{cacheMiss, cacheHit, cacheHit} {
		resp := cacheTestAExpect(t, app, "/", want)
		require.Len(t, resp.Header.Values("X-Tenant"), 1,
			"one field line whatever spelling each hop chose (%s): %v", want, resp.Header.Values("X-Tenant"))
	}
}

// Test_Cache_AuthorizationFieldLinesFramed covers the framing of the
// Authorization value that goes into the key.
//
// Joining field lines with a comma renders "Bearer a,Bearer b" the same whether
// it arrived as one line or as two, and this middleware treats a second line as
// a second credential, so the two layouts shared a partition: with a response
// opting into shared caching, the single-line request was served the two-line
// request's body.
func Test_Cache_AuthorizationFieldLinesFramed(t *testing.T) {
	t.Parallel()
	var handlerRuns atomic.Int64
	app := fiber.New()
	app.Use(New(Config{Expiration: time.Minute}))
	app.Get("/", func(c fiber.Ctx) error {
		handlerRuns.Add(1)
		c.Set(fiber.HeaderCacheControl, "public, max-age=60")
		return c.SendString(c.Get(fiber.HeaderAuthorization))
	})

	twoLines := httptest.NewRequest(fiber.MethodGet, "/", http.NoBody)
	twoLines.Header.Add(fiber.HeaderAuthorization, "Bearer shared")
	twoLines.Header.Add(fiber.HeaderAuthorization, "Bearer alice")
	cacheTestAExpect(t, app, twoLines, cacheMiss)

	oneLine := httptest.NewRequest(fiber.MethodGet, "/", http.NoBody)
	oneLine.Header.Set(fiber.HeaderAuthorization, "Bearer shared,Bearer alice")
	resp := apptest.Do(t, app, oneLine)
	require.Equal(t, cacheMiss, resp.Header.Get("X-Cache"),
		"a lone comma-joined credential must not land on the two-line entry")
	require.Equal(t, int64(2), handlerRuns.Load(), "each layout is its own principal")
}

// Test_Cache_LegacyStoredSetCookieIsUnsafe covers an entry left by a version
// that stored Set-Cookie among the response headers.
//
// The body beside that cookie is personalized for whoever caused the miss, so
// omitting only the cookie on replay still hands that body to everyone matching
// the key. The entry is dropped instead.
func Test_Cache_LegacyStoredSetCookieIsUnsafe(t *testing.T) {
	t.Parallel()
	store := memory.New()
	var handlerRuns atomic.Int64
	app := fiber.New()
	app.Use(New(Config{
		Storage:              store,
		StoreResponseHeaders: true,
		Expiration:           time.Minute,
		KeyGenerator:         func(_ fiber.Ctx) string { return "k" },
	}))
	app.Get("/", func(c fiber.Ctx) error {
		handlerRuns.Add(1)
		return c.SendString("alice-only")
	})

	cacheTestAExpect(t, app, "/", cacheMiss)

	// Rewrite the stored entry the way the older version left it.
	key := cacheKeyVersion + "|GET|k"
	m := newManager(store, false)
	e, err := m.get(context.Background(), key)
	require.NoError(t, err)
	require.NotNil(t, e)
	e.headers = append(e.headers, cachedHeader{
		key:   []byte(fiber.HeaderSetCookie),
		value: []byte("session=alice; Path=/"),
	})
	require.NoError(t, m.set(context.Background(), key, e, time.Minute))

	resp := apptest.Do(t, app, "/")
	require.Equal(t, cacheUnreachable, resp.Header.Get("X-Cache"), "an entry carrying a cookie is not replayed")
	require.Equal(t, int64(2), handlerRuns.Load(), "the handler answers instead")
	require.Empty(t, resp.Header.Get(fiber.HeaderSetCookie), "and the stored cookie goes nowhere")
}

// Test_Cache_ProxiedResponseCasingIsRead covers a response whose field names the
// app config does not describe.
//
// A proxy hands c.Response() to an outbound fasthttp.Client, and fasthttp stamps
// that client's DisableHeaderNamesNormalizing onto the response it parses into.
// A default-normalizing app can therefore hold a lower-case "cache-control:
// private" — which, read byte-exact, cached one client's body and replayed it to
// the next under a synthesized "public, max-age".
func Test_Cache_ProxiedResponseCasingIsRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		directive string
	}{
		{"private", "private"},
		{"no-store", "no-store"},
		{"no-cache", "no-cache"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var handlerRuns atomic.Int64
			app := fiber.New()
			app.Use(New(Config{StoreResponseHeaders: true, Expiration: time.Minute}))
			app.Get("/", func(c fiber.Ctx) error {
				handlerRuns.Add(1)
				// What the outbound client left behind, without the round trip.
				c.Response().Header.DisableNormalizing()
				c.Response().Header.Set("cache-control", tc.directive)
				return c.SendString("secret-for-" + c.Get("X-User"))
			})

			for _, user := range []string{"alice", "bob"} {
				resp := apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-User", user)))
				require.Equal(t, "secret-for-"+user, apptest.Body(t, resp), "each client gets its own body")
				require.Equal(t, tc.directive, resp.Header.Get(fiber.HeaderCacheControl),
					"the restriction the origin sent survives")
			}
			require.Equal(t, int64(2), handlerRuns.Load(), "nothing was cached")
		})
	}
}

// Test_Cache_EntryStoredUnderTheEarlierVaryRuleIsNotRead covers the entries the key version before the stricter Vary
// rule wrote. A response that varied on a header an inner middleware overwrote was stored under the value the client
// sent, and a hit never looks at what the handler saw, so on a store that survived the upgrade every client sending
// that value would still be served the page. The key namespace moves with the rule, so such an entry is never read.
func Test_Cache_EntryStoredUnderTheEarlierVaryRuleIsNotRead(t *testing.T) {
	t.Parallel()
	const earlier = "v6" // the key version that stored them
	storage := memory.New()
	config := Config{Storage: storage, Expiration: time.Minute}

	// What the earlier version left in the store: a page stored under the placeholder "0", moved to that version's keys.
	seed := fiber.New()
	seed.Use(New(config))
	seed.Get("/", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderVary, "X-User-Id")
		return c.SendString("alice's page")
	})
	cacheTestCRequireReply(t, cacheTestCGet(t, seed, "/", "X-User-Id", "0"), cacheMiss, "alice's page")
	cacheTestCRequireReply(t, cacheTestCGet(t, seed, "/", "X-User-Id", "0"), cacheHit, "alice's page")
	keys, err := storage.Keys()
	require.NoError(t, err)
	require.NotEmpty(t, keys)
	for _, key := range keys {
		raw, err := storage.Get(string(key))
		require.NoError(t, err)
		moved := strings.ReplaceAll(string(key), cacheKeyVersion+"|", earlier+"|")
		require.NoError(t, storage.Set(moved, raw, time.Minute))
		if moved != string(key) {
			require.NoError(t, storage.Delete(string(key)))
		}
	}

	// The upgraded app: the header is overwritten with the session's, which is what made the page the client's.
	app := fiber.New()
	app.Use(New(config))
	app.Use(func(c fiber.Ctx) error { c.Request().Header.Set("X-User-Id", c.Cookies("session")); return c.Next() })
	app.Get("/", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderVary, "X-User-Id")
		return c.SendString("bob's page")
	})
	got := cacheTestCGet(t, app, "/", "X-User-Id", "0", fiber.HeaderCookie, "session=bob")
	cacheTestCRequireReply(t, got, cacheUnreachable, "bob's page", "an entry of the earlier version must not be served")
}

// Test_Cache_LegacyAnonymousEntryIsNotRead covers an entry a previous version
// stored. It detected Authorization byte-exactly, so under DisableHeaderNormalizing
// a request bearing a lower-case "authorization" was taken for anonymous and its
// response cached under the anonymous key. Only lookups that carry the header
// moved to a partition of their own, so on a store that survived the upgrade an
// anonymous request would still find that entry and be served the authenticated
// body. The key namespace is versioned so no such entry is ever read.
func Test_Cache_LegacyAnonymousEntryIsNotRead(t *testing.T) {
	t.Parallel()
	storage := memory.New()
	app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
	app.Use(New(Config{
		Storage:    storage,
		Expiration: time.Minute,
		// A custom generator, as an application preserving the old key format
		// across the upgrade would have.
		KeyGenerator: pathKey,
	}))
	app.Get("/me", func(c fiber.Ctx) error { return c.SendString("handler ran") })

	// Seed what the previous version wrote for alice: the anonymous key, holding
	// her authenticated body.
	raw, err := cacheTestALegacyItem("alice's private page").MarshalMsg(nil)
	require.NoError(t, err)
	require.NoError(t, storage.Set("GET|/me", raw, time.Minute))

	resp := cacheTestAExpectStatus(t, app, "/me", cacheMiss, fiber.StatusOK)
	require.Equal(t, "handler ran", apptest.Body(t, resp), "the legacy anonymous entry must not be served")
}

const (
	tenantAHost = "tenant-a.example"
	tenantBHost = "tenant-b.example"
)

// getFromHost sends a GET for target under the given Host through app.
func getFromHost(t *testing.T, app *fiber.App, host, target string) reply {
	t.Helper()

	return doRequest(t, app, apptest.Req(fiber.MethodGet, "http://"+host+target))
}

// Test_Cache_Security_KeyIncludesAuthority asserts that the default key is
// partitioned by the request scheme and host. A cache key is composed of the
// request method and the target URI at a minimum (RFC 9111 §2), and the target
// URI carries the authority: two requests that differ only in Host must never
// share an entry. Keyed on the path alone, a page routed with app.Domain
// answered the other host, and a redirect built from c.BaseURL for one host
// was served for the other.
func Test_Cache_Security_KeyIncludesAuthority(t *testing.T) {
	t.Parallel()
	t.Run("domain routed pages stay with their host", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		app.Use(New(Config{Expiration: time.Hour}))
		app.Domain(tenantAHost).Get("/dash", func(c fiber.Ctx) error { return c.SendString("tenant-a") })
		app.Domain(tenantBHost).Get("/dash", func(c fiber.Ctx) error { return c.SendString("tenant-b") })

		cacheTestCRequireReply(t, getFromHost(t, app, tenantAHost, "/dash"), cacheMiss, "tenant-a")
		cacheTestCRequireReply(t, getFromHost(t, app, tenantBHost, "/dash"), cacheMiss, "tenant-b",
			"tenant B must not hit tenant A's entry")

		// Each host still caches on a key of its own.
		cacheTestCRequireReply(t, getFromHost(t, app, tenantAHost, "/dash"), cacheHit, "tenant-a")
		cacheTestCRequireReply(t, getFromHost(t, app, tenantBHost, "/dash"), cacheHit, "tenant-b")
	})

	t.Run("a redirect built from the authority is not served for another host", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		app.Use(New(Config{Expiration: time.Hour}))
		app.Get("/canonical", func(c fiber.Ctx) error {
			return c.Redirect().Status(fiber.StatusMovedPermanently).To(c.BaseURL() + "/landing")
		})

		got := getFromHost(t, app, tenantAHost, "/canonical")
		require.Equal(t, fiber.StatusMovedPermanently, got.status)
		require.Equal(t, cacheMiss, got.cache)
		require.Equal(t, "http://"+tenantAHost+"/landing", got.header.Get(fiber.HeaderLocation))

		got = getFromHost(t, app, tenantBHost, "/canonical")
		require.Equal(t, fiber.StatusMovedPermanently, got.status)
		require.Equal(t, cacheMiss, got.cache, "the second host must not be served the first host's redirect")
		require.Equal(t, "http://"+tenantBHost+"/landing", got.header.Get(fiber.HeaderLocation))
	})

	t.Run("the port is part of the authority", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		app.Use(New(Config{Expiration: time.Hour}))
		app.Get("/", func(c fiber.Ctx) error { return c.SendString(c.Host()) })

		cacheTestCRequireReply(t, getFromHost(t, app, "example.com:8080", "/"), cacheMiss, "example.com:8080")
		cacheTestCRequireReply(t, getFromHost(t, app, "example.com:9090", "/"), cacheMiss, "example.com:9090",
			"a different port is a different authority")
	})

	t.Run("vary manifests are partitioned by host as well", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		app.Use(New(Config{Expiration: time.Hour}))
		app.Get("/", func(c fiber.Ctx) error {
			c.Set(fiber.HeaderVary, "X-Tenant")
			return c.SendString(c.Host())
		})

		// The same X-Tenant on both hosts: only the authority keeps them apart,
		// in the manifest key and in the variant key beneath it.
		do := func(host string) reply {
			return doRequest(t, app, apptest.Req(fiber.MethodGet, "http://"+host+"/", apptest.WithHeader("X-Tenant", "acme")))
		}

		cacheTestCRequireReply(t, do(tenantAHost), cacheMiss, tenantAHost)
		cacheTestCRequireReply(t, do(tenantBHost), cacheMiss, tenantBHost,
			"the variant stored for tenant A must not answer tenant B")

		cacheTestCRequireReply(t, do(tenantAHost), cacheHit, tenantAHost)
		cacheTestCRequireReply(t, do(tenantBHost), cacheHit, tenantBHost)
	})

	t.Run("one cache per domain over a shared store stays isolated", func(t *testing.T) {
		t.Parallel()
		// Separate middleware instances do not help on their own: over a shared
		// store, such as one Redis, their keys land in the same namespace, so
		// the key itself has to carry the host.
		store := memory.New()
		app := fiber.New()
		app.Domain(tenantAHost).Use(New(Config{Storage: store, Expiration: time.Hour}))
		app.Domain(tenantBHost).Use(New(Config{Storage: store, Expiration: time.Hour}))
		app.Domain(tenantAHost).Get("/dash", func(c fiber.Ctx) error { return c.SendString("tenant-a") })
		app.Domain(tenantBHost).Get("/dash", func(c fiber.Ctx) error { return c.SendString("tenant-b") })

		cacheTestCRequireReply(t, getFromHost(t, app, tenantAHost, "/dash"), cacheMiss, "tenant-a")
		cacheTestCRequireReply(t, getFromHost(t, app, tenantBHost, "/dash"), cacheMiss, "tenant-b",
			"tenant B's instance must not find tenant A's entry in the shared store")
	})
}

// Test_Cache_Security_KeyAuthorityFollowsTrustedProxy pins the field source of
// the authority segment: c.Scheme and c.Host, which read X-Forwarded-Proto and
// X-Forwarded-Host from a trusted proxy. That is the authority app.Domain routes
// on and c.BaseURL builds from, so the key has to follow it — behind such a
// proxy every tenant may arrive under the backend's own Host. From an untrusted
// peer the handlers ignore the same fields, so they do not partition the cache
// either.
func Test_Cache_Security_KeyAuthorityFollowsTrustedProxy(t *testing.T) {
	t.Parallel()
	do := func(t *testing.T, app *fiber.App, forwardedHost, forwardedProto string) reply {
		t.Helper()
		return doRequest(t, app, apptest.Req(fiber.MethodGet, "http://backend.internal/",
			apptest.WithHeader(fiber.HeaderXForwardedHost, forwardedHost),
			apptest.WithHeader(fiber.HeaderXForwardedProto, forwardedProto)))
	}
	baseURL := func(c fiber.Ctx) error { return c.SendString(c.BaseURL()) }

	t.Run("trusted proxy", func(t *testing.T) {
		t.Parallel()
		// app.Test connects from 0.0.0.0, so that is the trusted proxy.
		app := fiber.New(fiber.Config{
			TrustProxy:       true,
			TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}},
		})
		app.Use(New(Config{Expiration: time.Hour}))
		app.Get("/", baseURL)

		cacheTestCRequireReply(t, do(t, app, tenantAHost, "https"), cacheMiss, "https://"+tenantAHost)
		cacheTestCRequireReply(t, do(t, app, tenantBHost, "https"), cacheMiss, "https://"+tenantBHost,
			"a different forwarded host must not hit the first entry")
		cacheTestCRequireReply(t, do(t, app, tenantAHost, "http"), cacheMiss, "http://"+tenantAHost,
			"a different forwarded scheme must not hit the https entry")
		cacheTestCRequireReply(t, do(t, app, tenantAHost, "https"), cacheHit, "https://"+tenantAHost)
	})

	t.Run("untrusted peer", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		app.Use(New(Config{Expiration: time.Hour}))
		app.Get("/", baseURL)

		cacheTestCRequireReply(t, do(t, app, tenantAHost, "https"), cacheMiss, "http://backend.internal")

		// Not the authority here, so not a partition either: the same entry
		// answers whatever the untrusted peer claims to forward.
		cacheTestCRequireReply(t, do(t, app, tenantBHost, "http"), cacheHit, "http://backend.internal")
	})
}

// A URL whose anonymous responses vary on Accept-Encoding only, as compress
// makes them, and whose signed-in ones add Cookie.
func Test_Cache_Security_StoredUnderTheResponsesOwnVary(t *testing.T) {
	t.Parallel()
	get := func(t *testing.T, app *fiber.App, cookie, cacheControl string) reply {
		t.Helper()
		cookies := apptest.WithHeader(fiber.HeaderCookie, cookie)
		reload := apptest.WithHeaderIf(fiber.HeaderCacheControl, cacheControl)
		return doRequest(t, app, apptest.Req(fiber.MethodGet, "/", cookies, reload))
	}

	for _, kind := range storageKinds {
		t.Run(kind+"/response adds Cookie", func(t *testing.T) {
			t.Parallel()
			probe := &accountingProbe{}
			app := fiber.New()
			app.Use(New(Config{Storage: storageOf(kind), MaxBytes: 1024, accounting: probe.record}))
			app.Get("/", func(c fiber.Ctx) error {
				c.Vary(fiber.HeaderAcceptEncoding)
				user := c.Cookies("session")
				if user == "" {
					return c.SendString("sign in")
				}
				c.Vary(fiber.HeaderCookie)
				return c.SendString("private to " + user)
			})

			// alice reloads while the manifest names Accept-Encoding only.
			cacheTestCRequireReply(t, get(t, app, "session=alice", ""), cacheMiss, "private to alice")
			cacheTestCRequireReply(t, get(t, app, "x=1", ""), cacheMiss, "sign in")
			cacheTestCRequireReply(t, get(t, app, "session=alice", "max-age=0"), cacheMiss, "private to alice")
			cacheTestCRequireReply(t, get(t, app, "x=2", ""), cacheMiss, "sign in")
			for _, cookie := range []string{"x=3", "_ga=77", ""} {
				cacheTestCRequireReply(t, get(t, app, cookie, ""), cacheHit, "sign in", "Cookie: %q", cookie)
			}
			// The sign-in entry alice's reload looked up stays beside hers.
			require.Equal(t, 2, probe.nodes())
			signIn := charged(variantKey(defaultKey("/"), "accept-encoding"), len("sign in"), textPlain, "Accept-Encoding")
			alice := charged(variantKey(defaultKey("/"), "accept-encoding", "cookie"), len("private to alice"), textPlain, "Accept-Encoding, Cookie")
			require.Equal(t, signIn+alice, probe.counted())

			cacheTestCRequireReply(t, get(t, app, "session=bob", "max-age=0"), cacheMiss, "private to bob")
			cacheTestCRequireReply(t, get(t, app, "session=alice", ""), cacheHit, "private to alice")
			cacheTestCRequireReply(t, get(t, app, "x=4", ""), cacheMiss, "sign in")
		})

		t.Run(kind+"/response drops Vary", func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New(Config{Storage: storageOf(kind)}))
			app.Get("/", func(c fiber.Ctx) error {
				user := c.Cookies("session")
				if user == "" {
					return c.SendString("sign in")
				}
				c.Vary(fiber.HeaderCookie)
				return c.SendString("private to " + user)
			})

			cacheTestCRequireReply(t, get(t, app, "session=alice", ""), cacheMiss, "private to alice")
			// Drops the manifest, so the entry belongs under the base key.
			cacheTestCRequireReply(t, get(t, app, "x=1", ""), cacheMiss, "sign in")
			cacheTestCRequireReply(t, get(t, app, "x=2", ""), cacheHit, "sign in")
		})
	}
}

func Test_Cache_Security_VaryManifestOwnsItsBytes(t *testing.T) {
	t.Parallel()
	storage := newMutatingStorage(nil) // keeps the slices it is given
	app := fiber.New()
	app.Use(New(Config{Storage: storage}))
	app.Get("/account", func(c fiber.Ctx) error {
		c.Vary("cookie")
		return c.SendString("user=" + c.Cookies("user"))
	})
	app.Get("/about", func(c fiber.Ctx) error { return c.SendString("about") })
	handler := app.Handler()

	// One RequestCtx for every request, as the server keeps per connection.
	fctx := &fasthttp.RequestCtx{}
	get := func(target, cookie string) reply {
		fctx.Request.Reset()
		fctx.Response.Reset()
		fctx.Request.Header.SetMethod(fiber.MethodGet)
		fctx.Request.SetRequestURI(target)
		fctx.Request.Header.SetHost("example.com")
		fctx.Request.Header.Set(fiber.HeaderCookie, cookie)
		handler(fctx)
		return reply{cache: string(fctx.Response.Header.Peek("X-Cache")), body: string(fctx.Response.Body())}
	}

	require.Equal(t, "user=alice", get("/account", "user=alice").body)
	get("/about?n=1", "")

	manifests := 0
	for key, value := range storage.Data {
		if strings.HasPrefix(key, manifestKeyPrefix) {
			manifests++
			require.Equal(t, "cookie", string(value))
		}
	}
	require.Equal(t, 1, manifests)

	require.Equal(t, "user=bob", get("/account", "user=bob").body)
	get("/about?n=2", "")

	got := get("/account", "user=mallory")
	require.Equal(t, cacheMiss, got.cache)
	require.Equal(t, "user=mallory", got.body)
}

// A short or empty body barely moved the byte count, so a flood of new URLs
// never forced an eviction and every one left a heap node behind.
func Test_Cache_Security_ShortBodiesAreBoundedByEntryCount(t *testing.T) {
	t.Parallel()
	const (
		maxBytes = minTrackedEntries * trackedEntryOverhead // caps the entries at minTrackedEntries before their bytes
		urls     = 3 * minTrackedEntries
	)

	for name, handler := range map[string]fiber.Handler{
		"204":    func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) },
		"301":    func(c fiber.Ctx) error { return c.Redirect().Status(fiber.StatusMovedPermanently).To("/new") },
		"1 byte": func(c fiber.Ctx) error { return c.SendString("x") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			probe := &accountingProbe{}
			app := fiber.New()
			app.Use(New(Config{MaxBytes: maxBytes, Expiration: time.Hour, accounting: probe.record}))
			app.Get("/", handler)
			h := app.Handler()

			get := func(i int, cacheControl string) *fasthttp.RequestCtx {
				return cacheTestServe(h, fmt.Sprintf("/?i=%d", i), fiber.HeaderCacheControl, cacheControl)
			}

			for i := range urls {
				require.Equal(t, cacheMiss, cacheTestXCache(get(i, "")))
			}
			require.LessOrEqual(t, probe.counted(), uint(maxBytes))
			require.Equal(t, minTrackedEntries, probe.nodes())

			require.Equal(t, cacheHit, cacheTestXCache(get(urls-1, "")))
			require.Equal(t, fiber.StatusGatewayTimeout, get(0, "only-if-cached").Response.StatusCode())
		})
	}
}

func countVaryManifests(storage *storagetest.Memory) int {
	storage.Mu.RLock()
	defer storage.Mu.RUnlock()

	manifests := 0
	for key := range storage.Data {
		if strings.HasPrefix(key, manifestKeyPrefix) {
			manifests++
		}
	}
	return manifests
}

// A manifest is a record per URL that MaxBytes does not count, so one left
// behind by eviction let new URLs grow the store until Expiration.
func Test_Cache_Security_EvictionRemovesVaryManifest(t *testing.T) {
	t.Parallel()
	storage := storagetest.New()
	app := fiber.New()
	// Room for two of the last entries, whose query has two digits.
	entry := charged(variantKey(strings.Replace(defaultKey("/"), "|q=", "|q=n=10", 1), "accept-encoding"), len("12345"), textPlain, "Accept-Encoding")
	app.Use(New(Config{Storage: storage, MaxBytes: 2 * entry, Expiration: time.Hour}))
	app.Get("/", func(c fiber.Ctx) error {
		c.Vary(fiber.HeaderAcceptEncoding)
		return c.SendString("12345")
	})

	for i := range 50 {
		resp := apptest.Do(t, app, fmt.Sprintf("/?n=%d", i))
		require.Equal(t, cacheMiss, resp.Header.Get("X-Cache"))
	}
	require.Equal(t, 2, countVaryManifests(storage), "one per entry that fits MaxBytes")
}

// only-if-cached drops an expired entry and stores nothing, so the manifest goes
// with the next store instead.
func Test_Cache_Security_DroppedVariantRemovesVaryManifest(t *testing.T) {
	t.Parallel()
	storage := storagetest.New()
	clock := clocktest.NewClock(time.Now().Truncate(time.Second))
	app := fiber.New()
	app.Use(New(Config{Storage: storage, MaxBytes: 1000, Expiration: time.Hour, clock: clock.Now}))
	app.Get("/*", func(c fiber.Ctx) error {
		c.Vary(fiber.HeaderAcceptEncoding)
		c.Set(fiber.HeaderCacheControl, "max-age=1")
		return c.SendString("12345")
	})

	resp := apptest.Do(t, app, "/a")
	require.Equal(t, cacheMiss, resp.Header.Get("X-Cache"))
	require.Equal(t, 1, countVaryManifests(storage))

	clock.Add(2 * time.Second)
	req := httptest.NewRequest(fiber.MethodGet, "/a", http.NoBody)
	req.Header.Set(fiber.HeaderCacheControl, "only-if-cached")
	apptest.Expect(t, app, req, fiber.StatusGatewayTimeout)

	resp = apptest.Do(t, app, "/b")
	require.Equal(t, cacheMiss, resp.Header.Get("X-Cache"))
	require.Equal(t, 1, countVaryManifests(storage), "only the manifest of /b")
}

// The manifest is shared by the variants of a URL: evicting one leaves it to the others.
func Test_Cache_Security_EvictedVariantKeepsSiblingManifest(t *testing.T) {
	t.Parallel()
	storage := storagetest.New()
	app := fiber.New()
	entry := charged(variantKey(defaultKey("/a"), "x-variant"), len("12345"), textPlain, "X-Variant")
	app.Use(New(Config{Storage: storage, MaxBytes: 2 * entry, ExpirationGenerator: stableAscendingExpiration()}))
	app.Get("/*", func(c fiber.Ctx) error {
		c.Vary("X-Variant")
		return c.SendString("12345")
	})

	get := func(target, variant string) string {
		t.Helper()
		req := httptest.NewRequest(fiber.MethodGet, target, http.NoBody)
		req.Header.Set("X-Variant", variant)
		resp := apptest.Do(t, app, req)
		return resp.Header.Get("X-Cache")
	}

	require.Equal(t, cacheMiss, get("/a", "one"))
	require.Equal(t, cacheMiss, get("/a", "two"))
	// Evicts the first variant, the entry closest to expiring.
	require.Equal(t, cacheMiss, get("/b", "one"))
	require.Equal(t, 2, countVaryManifests(storage))
	require.Equal(t, cacheHit, get("/a", "two"))
	require.Equal(t, cacheMiss, get("/a", "one"))
}

// A request the server refuses replays the Use chain without its route, so what
// the chain leaves, a catch-all's 404 or the seeded status, is not the URL's response.
func Test_Cache_Security_RefusedRequestIsNotStored(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		refused  string
		catchAll bool
	}{
		{name: "body over BodyLimit with a catch-all", refused: "Content-Length: 99999999\r\n\r\n", catchAll: true},
		{
			name:    "malformed trailer",
			refused: "Transfer-Encoding: chunked\r\n\r\n0\r\nContent-Length: unsupported http request method\r\n\r\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New())
			// Marks the response of a request the chain past the cache ran for, a replayed one included.
			app.Use(func(c fiber.Ctx) error { c.Set("X-Chain", "ran"); return c.Next() })
			app.Get("/", func(c fiber.Ctx) error { return c.SendString("home page") })
			if tc.catchAll {
				app.Use(func(c fiber.Ctx) error { return c.Status(fiber.StatusNotFound).SendString("no such page") })
			}

			ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})

			// send writes method target and the header lines extra, ended by their blank line, and reads the answer.
			send := func(method, target, extra string) reply {
				conn := apptest.Dial(t, ln)
				const lines = " HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n"
				_, err := conn.Write([]byte(method + " " + target + lines + extra))
				require.NoError(t, err)
				resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
				require.NoError(t, err)
				return reply{status: resp.StatusCode, cache: resp.Header.Get("X-Cache"), body: apptest.Body(t, resp), header: resp.Header}
			}

			// "/" holds a fresh entry the refused request asks to replace, "/?page=2" none yet.
			require.Equal(t, fiber.StatusOK, send(fiber.MethodGet, "/", "\r\n").status)

			for _, target := range []string{"/", "/?page=2"} {
				refused := send(fiber.MethodGet, target, "Cache-Control: no-cache\r\n"+tc.refused)
				require.GreaterOrEqual(t, refused.status, fiber.StatusBadRequest, target)
				require.Equal(t, cacheUnreachable, refused.cache, target)

				retry := send(fiber.MethodGet, target, "\r\n")
				require.Equal(t, fiber.StatusOK, retry.status, target)
				require.Equal(t, "home page", retry.body, target)

				// only-if-cached leaves a refused request to the error handler too, a method not cached included.
				for _, method := range []string{fiber.MethodGet, fiber.MethodPut} {
					refused = send(method, target, "Cache-Control: only-if-cached\r\n"+tc.refused)
					require.GreaterOrEqual(t, refused.status, fiber.StatusBadRequest, method+" "+target)
					require.NotEqual(t, fiber.StatusGatewayTimeout, refused.status, method+" "+target)
					require.Equal(t, "ran", refused.header.Get("X-Chain"), "%s %s: the chain past the cache did not run", method, target)
				}
			}
		})
	}
}

// Test_Cache_VaryOnHeaderChangedBehindTheCache checks that a response varying on a request header an inner
// middleware added, overwrote, rewrote or removed is not stored: its key, built from the header as the lookup saw it,
// would serve the first client's page to every other client sending the same value, a placeholder included. A
// response is stored when the headers it varies on reach the handler as they came, whatever else the middleware does.
func Test_Cache_VaryOnHeaderChangedBehindTheCache(t *testing.T) {
	t.Parallel()
	type step struct {
		body, cache string
		headers     []string // name and value pairs the request sends
	}
	alice := []string{fiber.HeaderCookie, "session=alice", "X-User-Id", "0"}
	bob := []string{fiber.HeaderCookie, "session=bob", "X-User-Id", "0"}
	fromSession := func(c fiber.Ctx) { c.Request().Header.Set("X-User-Id", c.Cookies("session")) }
	upperTenant := func(c fiber.Ctx) { c.Request().Header.Set("X-Tenant", strings.ToUpper(c.Get("X-Tenant"))) }
	for name, tc := range map[string]struct {
		rewrite func(c fiber.Ctx)
		vary    string // the response's Vary
		echo    string // the header the body echoes; vary when empty
		steps   []step
	}{
		"added": {
			rewrite: fromSession,
			vary:    "X-User-Id",
			steps: []step{
				{headers: []string{fiber.HeaderCookie, "session=alice"}, body: "X-User-Id=alice", cache: cacheUnreachable},
				{headers: []string{fiber.HeaderCookie, "session=bob"}, body: "X-User-Id=bob", cache: cacheUnreachable},
			},
		},
		// The cookies make one field line, so an added cookie is told by what the line holds.
		"cookie added": {
			rewrite: func(c fiber.Ctx) { c.Request().Header.SetCookie("session", c.Get("X-Login")) },
			vary:    fiber.HeaderCookie,
			steps: []step{
				{headers: []string{fiber.HeaderCookie, "theme=dark", "X-Login", "alice"}, body: "Cookie=theme=dark; session=alice", cache: cacheUnreachable},
				{headers: []string{fiber.HeaderCookie, "theme=dark", "X-Login", "bob"}, body: "Cookie=theme=dark; session=bob", cache: cacheUnreachable},
			},
		},
		// Added with Add rather than set: the client's cookie of the same name stays beside it.
		"cookie added beside one of the same name": {
			rewrite: func(c fiber.Ctx) { c.Request().Header.Add(fiber.HeaderCookie, "user="+c.Get("X-Login")) },
			vary:    fiber.HeaderCookie,
			steps: []step{
				{headers: []string{fiber.HeaderCookie, "user=0", "X-Login", "alice"}, body: "Cookie=user=0; user=alice", cache: cacheUnreachable},
				{headers: []string{fiber.HeaderCookie, "user=0", "X-Login", "bob"}, body: "Cookie=user=0; user=bob", cache: cacheUnreachable},
			},
		},
		// The client's value stays in the key, which any client sending the placeholder would reach.
		"overwritten": {
			rewrite: fromSession,
			vary:    "X-User-Id",
			steps: []step{
				{headers: alice, body: "X-User-Id=alice", cache: cacheUnreachable},
				{headers: bob, body: "X-User-Id=bob", cache: cacheUnreachable},
			},
		},
		// Naming the input too does not make the derived value part of what a later lookup can select by.
		"overwritten, varying on its input too": {
			rewrite: fromSession,
			vary:    "Cookie, X-User-Id",
			echo:    "X-User-Id",
			steps: []step{
				{headers: alice, body: "X-User-Id=alice", cache: cacheUnreachable},
				{headers: bob, body: "X-User-Id=bob", cache: cacheUnreachable},
				{headers: alice, body: "X-User-Id=alice", cache: cacheUnreachable},
			},
		},
		// The input the value is derived from reaches the handler as it came, and is what the page varies on.
		"overwritten, varying on its input only": {
			rewrite: fromSession,
			vary:    fiber.HeaderCookie,
			echo:    "X-User-Id",
			steps: []step{
				{headers: alice, body: "X-User-Id=alice", cache: cacheMiss},
				{headers: bob, body: "X-User-Id=bob", cache: cacheMiss},
				{headers: alice, body: "X-User-Id=alice", cache: cacheHit},
			},
		},
		"removed": {
			rewrite: func(c fiber.Ctx) { c.Request().Header.Del("X-Debug") },
			vary:    "X-Debug",
			steps: []step{
				{headers: []string{"X-Debug", "1"}, body: "X-Debug=", cache: cacheUnreachable},
				{headers: []string{"X-Debug", "2"}, body: "X-Debug=", cache: cacheUnreachable},
				{headers: []string{"X-Debug", "1"}, body: "X-Debug=", cache: cacheUnreachable},
			},
		},
		"rewritten in place": {
			rewrite: upperTenant,
			vary:    "X-Tenant",
			steps: []step{
				{headers: []string{"X-Tenant", "acme"}, body: "X-Tenant=ACME", cache: cacheUnreachable},
				{headers: []string{"X-Tenant", "acme"}, body: "X-Tenant=ACME", cache: cacheUnreachable},
				{headers: []string{"X-Tenant", "other"}, body: "X-Tenant=OTHER", cache: cacheUnreachable},
			},
		},
		"cookie rewritten in place": {
			rewrite: func(c fiber.Ctx) { c.Request().Header.SetCookie("user", strings.ToUpper(c.Cookies("user"))) },
			vary:    fiber.HeaderCookie,
			steps: []step{
				{headers: []string{fiber.HeaderCookie, "user=bob; theme=dark"}, body: "Cookie=user=BOB; theme=dark", cache: cacheUnreachable},
				{headers: []string{fiber.HeaderCookie, "user=bob; theme=dark"}, body: "Cookie=user=BOB; theme=dark", cache: cacheUnreachable},
			},
		},
		"cookie removed": {
			rewrite: func(c fiber.Ctx) { c.Request().Header.DelCookie("user") },
			vary:    fiber.HeaderCookie,
			steps: []step{
				{headers: []string{fiber.HeaderCookie, "user=bob; theme=dark"}, body: "Cookie=theme=dark", cache: cacheUnreachable},
				{headers: []string{fiber.HeaderCookie, "user=bob; theme=dark"}, body: "Cookie=theme=dark", cache: cacheUnreachable},
			},
		},
		// What the middleware does to a header the response does not vary on is no concern of the key.
		"rewritten outside the Vary list": {
			rewrite: upperTenant,
			vary:    fiber.HeaderAcceptLanguage,
			steps: []step{
				{headers: []string{"X-Tenant", "acme", fiber.HeaderAcceptLanguage, "en"}, body: "Accept-Language=en", cache: cacheMiss},
				{headers: []string{"X-Tenant", "acme", fiber.HeaderAcceptLanguage, "en"}, body: "Accept-Language=en", cache: cacheHit},
				{headers: []string{"X-Tenant", "acme", fiber.HeaderAcceptLanguage, "de"}, body: "Accept-Language=de", cache: cacheMiss},
			},
		},
		"written back unchanged": {
			rewrite: func(c fiber.Ctx) { c.Request().Header.Set("X-Tenant", c.Get("X-Tenant")) },
			vary:    "X-Tenant",
			steps: []step{
				{headers: []string{"X-Tenant", "acme"}, body: "X-Tenant=acme", cache: cacheMiss},
				{headers: []string{"X-Tenant", "acme"}, body: "X-Tenant=acme", cache: cacheHit},
				{headers: []string{"X-Tenant", "other"}, body: "X-Tenant=other", cache: cacheMiss},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New())
			app.Use(func(c fiber.Ctx) error { tc.rewrite(c); return c.Next() })
			echo := tc.echo
			if echo == "" {
				echo = tc.vary
			}
			app.Get("/", func(c fiber.Ctx) error {
				c.Set(fiber.HeaderVary, tc.vary)
				return c.SendString(echo + "=" + c.Get(echo))
			})
			for _, s := range tc.steps {
				got := cacheTestCGet(t, app, "/", s.headers...)
				require.Equal(t, fiber.StatusOK, got.status, s.headers)
				cacheTestCRequireReply(t, got, s.cache, s.body, s.headers)
			}
		})
	}
}

// fasthttp's cookie collection drops a value holding a quote or a backslash, which code reading the Cookie
// field still sees, so a page built from it is not stored under a key read off the collected cookies.
func Test_Cache_CookieTheCollectionDropsIsNotStored(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		vary string
		cfg  Config
	}{
		"Vary":       {vary: fiber.HeaderCookie},
		"KeyCookies": {cfg: Config{KeyCookies: []string{"session"}}},
		"KeyHeaders": {cfg: Config{KeyHeaders: []string{fiber.HeaderCookie}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Locals("cookie", c.Get(fiber.HeaderCookie))
				return c.Next()
			})
			app.Use(New(tc.cfg))
			app.Get("/", func(c fiber.Ctx) error {
				if tc.vary != "" {
					c.Set(fiber.HeaderVary, tc.vary)
				}
				return c.SendString(fmt.Sprint("cookie=", c.Locals("cookie")))
			})

			// Framing quotes are no part of the value.
			cacheTestCRequireReply(t, cacheTestCGet(t, app, "/?framed", fiber.HeaderCookie, `session="tok"`), cacheMiss, `cookie=session="tok"`)
			cacheTestCRequireReply(t, cacheTestCGet(t, app, "/", fiber.HeaderCookie, `session="a\"b"`), cacheUnreachable, `cookie=session="a\"b"`)
			// A field folded over two lines may split a value.
			wire := cacheTestCWire{t: t, app: app}
			for _, fold := range []string{"Cookie: session=tok\r\n \"\"", "Cookie:\r\n\tsession=tok", "cookie: a=1;\r\n session=tok"} {
				require.Equal(t, cacheUnreachable, wire.target("/?folded", fold).cache, "%q", fold)
			}
			cacheTestCRequireReply(t, wire.target("/?folded", "X-Note: a\r\n b"), cacheMiss, "cookie=")
			cacheTestCRequireReply(t, cacheTestCGet(t, app, "/"), cacheMiss, "cookie=")
		})
	}
}

// KeyCookies keys the cookies fasthttp finds. A net/http handler or an upstream may find others in such a field, so what it
// answers is not stored under them. A key that holds the whole field tells these requests apart by itself.
func Test_Cache_KeyCookiesLeavesOutCookiesReadInMoreWays(t *testing.T) {
	t.Parallel()
	route := adaptor.HTTPHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		value := "none"
		if cookie, err := r.Cookie("lang"); err == nil {
			value = cookie.Value
		}
		_, _ = io.WriteString(w, "lang="+value) //nolint:errcheck // checked by the body
	})
	for _, tc := range []struct {
		name, cookie string
		unstored     bool
	}{
		{name: "pairs", cookie: "a=1; lang=de; b="},
		{name: "a quoted value", cookie: `lang="de"`},
		{name: "empty cookies", cookie: "lang=de;; a=1;"},
		{name: "a name alone", cookie: "lang; lang=de", unstored: true},
		{name: "another name alone", cookie: "junk; lang=de", unstored: true},
		{name: "a space in a value", cookie: "lang=de; a=1 lang=fr", unstored: true},
		{name: "a space in a name", cookie: "lang=de; a lang=fr", unstored: true},
		{name: "a tab in a name", cookie: "lang=de; a\tlang=fr", unstored: true},
		{name: "a tab in a quoted value", cookie: "lang=de; a=\"1\tlang=fr\"", unstored: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wire := cacheTestCWireOf(t, &Config{KeyCookies: []string{"lang"}}, route)
			want := cacheMiss
			if tc.unstored {
				want = cacheUnreachable
			}
			require.Equal(t, want, wire.get("Cookie: "+tc.cookie).cache)
			if tc.unstored {
				cacheTestCRequireReply(t, wire.get("Cookie: lang=de"), cacheMiss, "lang=de")
			}
			require.Equal(t, cacheHit, wire.get("Cookie: "+tc.cookie).cache, "a hit serves what the key selects")

			wire = cacheTestCWireOf(t, &Config{KeyHeaders: []string{fiber.HeaderCookie}}, route)
			require.Equal(t, cacheMiss, wire.get("Cookie: "+tc.cookie).cache)
		})
	}
}

func Test_cookiesReadAlike_count(t *testing.T) {
	t.Parallel()
	var h fasthttp.RequestHeader
	h.Set(fiber.HeaderCookie, strings.Repeat("a=1;", maxReadCookies))
	require.True(t, cookiesReadAlike(&h))
	h.Set(fiber.HeaderCookie, strings.Repeat("a=1;", maxReadCookies+1))
	require.False(t, cookiesReadAlike(&h))
}

// The key holds the collected cookies, so the handler reads those as well, also on the first request for a page that turns
// out to vary on them. Otherwise the page an upstream made of lang="de" would be served for lang=de. What middleware in
// front read of the field stays as it was, also once the handler writes a header.
func Test_Cache_HandlerReadsTheCookiesOfTheKey(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]Config{
		"Vary":         {},
		"KeyCookies":   {KeyCookies: []string{"lang"}},
		"KeyHeaders":   {KeyHeaders: []string{fiber.HeaderCookie}},
		"KeyGenerator": {KeyGenerator: func(c fiber.Ctx) string { return c.OriginalURL() + c.Cookies("lang") }},
	} {
		for _, field := range []string{fiber.HeaderCookie, "cookie"} {
			t.Run(name+"/"+field, func(t *testing.T) {
				t.Parallel()
				app := fiber.New(fiber.Config{DisableHeaderNormalizing: field != fiber.HeaderCookie})
				app.Use(func(c fiber.Ctx) error {
					kept := c.Get(fiber.HeaderCookie)
					sent := strings.Clone(kept)
					defer func() { assert.Equal(t, sent, kept) }()
					return c.Next()
				}, New(cfg))
				app.Get("/", func(c fiber.Ctx) error {
					c.Request().Header.Set("X-Written", "later")
					c.Set(fiber.HeaderVary, fiber.HeaderCookie)
					return c.SendString(fmt.Sprintf("%q", c.GetAll(fiber.HeaderCookie)))
				})
				for i, sent := range [][]string{{"a=1", `lang="de"`}, {"a=1", "lang=de"}, {"a=1;lang=de"}, {"a=1; lang=de;"}} {
					for _, lines := range [][]string{sent, {"a=1; lang=de"}} {
						req := apptest.Req(fiber.MethodGet, "/?"+strconv.Itoa(i))
						req.Header[field] = lines
						apptest.ExpectBody(t, app, req, fiber.StatusOK, `["a=1; lang=de"]`)
					}
				}
			})
		}
	}
}

// A forwarding handler drops what Connection lists, and Ctx.Body answers a coding it cannot undo itself,
// so neither request's answer is the one the key or the Vary describes.
func Test_Cache_RequestTheHandlerDoesNotSeeAsSentIsNotStored(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	app.Get("/", func(c fiber.Ctx) error {
		c.Vary("X-Tenant")
		if body := c.Body(); c.Response().StatusCode() != fiber.StatusOK {
			return c.Send(body)
		}
		// Forwarded as proxy does, on a copy without what Connection lists.
		forwarded := fasthttp.AcquireRequest()
		defer fasthttp.ReleaseRequest(forwarded)
		c.Request().CopyTo(forwarded)
		for name := range strings.SplitSeq(c.Get(fiber.HeaderConnection), ",") {
			forwarded.Header.Del(strings.TrimSpace(name))
		}
		return c.SendString("tenant=" + string(forwarded.Header.Peek("X-Tenant")))
	})

	cacheTestCRequireReply(t, cacheTestCGet(t, app, "/", "X-Tenant", "acme", fiber.HeaderConnection, "X-Tenant"), cacheUnreachable, "tenant=")
	cacheTestCRequireReply(t, cacheTestCGet(t, app, "/", "X-Tenant", "acme", fiber.HeaderConnection, "keep-alive"), cacheMiss, "tenant=acme")
	cacheTestCRequireReply(t, cacheTestCGet(t, app, "/", "X-Tenant", "acme"), cacheHit, "tenant=acme")

	// A hit serves what the key selects; a revalidation of such a request leaves the entry as it was.
	cacheTestCRequireReply(t, cacheTestCGet(t, app, "/", "X-Tenant", "acme", fiber.HeaderConnection, "X-Tenant"), cacheHit, "tenant=acme")
	cacheTestCRequireReply(t, cacheTestCGet(t, app, "/", "X-Tenant", "acme", fiber.HeaderContentEncoding, "compress"), cacheHit, "tenant=acme")
	cacheTestCRequireReply(t, cacheTestCGet(t, app, "/", "X-Tenant", "acme", fiber.HeaderConnection, "X-Tenant", fiber.HeaderCacheControl, "no-cache"),
		cacheUnreachable, "tenant=")
	got := cacheTestCGet(t, app, "/", "X-Tenant", "acme", fiber.HeaderContentEncoding, "compress", fiber.HeaderCacheControl, "no-cache")
	require.Equal(t, fiber.StatusNotImplemented, got.status)
	require.Equal(t, cacheUnreachable, got.cache)
	cacheTestCRequireReply(t, cacheTestCGet(t, app, "/", "X-Tenant", "acme"), cacheHit, "tenant=acme")

	got = cacheTestCGet(t, app, "/", "X-Tenant", "beta", fiber.HeaderContentEncoding, "compress")
	require.Equal(t, fiber.StatusNotImplemented, got.status)
	require.Equal(t, cacheUnreachable, got.cache)
	cacheTestCRequireReply(t, cacheTestCGet(t, app, "/", "X-Tenant", "beta"), cacheMiss, "tenant=beta")
}

// fasthttp grows its header store by zeroed slots, where an empty line peeks as nil, as if absent: the
// coding on the line after it must still keep the request out of the cache, in a fresh context or a reused one.
func Test_Cache_ContentEncodingBehindAnEmptyLineIsNotStored(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
	handler := app.Handler()
	serve := func(fctx *fasthttp.RequestCtx, lines string) string {
		fctx.Request.Reset()
		fctx.Response.Reset()
		require.NoError(t, fctx.Request.Read(bufio.NewReader(strings.NewReader("GET / HTTP/1.1\r\nHost: example.com\r\n"+lines+"\r\n"))))
		handler(fctx)
		return string(fctx.Response.Header.Peek("X-Cache"))
	}
	// Three lines ahead put the empty one in the fourth slot, spare since the third grew the store to four.
	const coded = "X-A: 1\r\nX-B: 2\r\nX-C: 3\r\nContent-Encoding:\r\nContent-Encoding: compress\r\n"
	reused := &fasthttp.RequestCtx{}
	serve(reused, "X-A: 1\r\nX-B: 2\r\nX-C: 3\r\nCache-Control: no-store\r\n")
	for name, fctx := range map[string]*fasthttp.RequestCtx{"fresh": {}, "reused": reused} {
		require.Equal(t, cacheUnreachable, serve(fctx, coded), name)
	}
	require.Equal(t, cacheMiss, serve(&fasthttp.RequestCtx{}, ""))
}

// The key of a request without a body names its coding, also one behind an empty line as above: c.Body answers by it.
func Test_Cache_KeyHoldsTheContentEncodingBehindAnEmptyLine(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Methods: []string{fiber.MethodGet, fiber.MethodPost}}))
	app.Post("/", func(c fiber.Ctx) error { return c.Send(c.Body()) })
	serve := func(lines string) (string, int) {
		fctx := &fasthttp.RequestCtx{}
		raw := "POST / HTTP/1.1\r\nHost: example.com\r\nX-A: 1\r\nX-B: 2\r\nX-C: 3\r\n" + lines + "\r\n"
		require.NoError(t, fctx.Request.Read(bufio.NewReader(strings.NewReader(raw))))
		app.Handler()(fctx)
		return cacheTestXCache(fctx), fctx.Response.StatusCode()
	}
	for _, step := range []struct {
		lines, cache string
		status       int
	}{
		{lines: "Content-Encoding:\r\nContent-Encoding: compress\r\n", cache: cacheMiss, status: fiber.StatusNotImplemented},
		{cache: cacheMiss, status: fiber.StatusOK},
		{cache: cacheHit, status: fiber.StatusOK},
	} {
		got, status := serve(step.lines)
		require.Equal(t, step.cache, got, "%q", step.lines)
		require.Equal(t, step.status, status, "%q", step.lines)
	}
}

// A dropped or hijacked connection is sent nothing: the untouched 200 must neither be stored nor replace an entry.
func Test_Cache_DroppedRequestIsNotStored(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(fiber.Ctx) error{
		"drop":  func(c fiber.Ctx) error { return c.Drop() },
		"abort": adaptor.HTTPHandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }),
		"hijack": func(c fiber.Ctx) error {
			c.RequestCtx().HijackSetNoResponse(true)
			c.RequestCtx().Hijack(func(net.Conn) {})
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New())
			app.Get("/", func(c fiber.Ctx) error {
				if c.Get("X-Blocked") != "" {
					return end(c)
				}
				return c.SendString("page")
			})
			blocked := func() {
				_, err := app.Test(cacheTestCReq("/", "X-Blocked", "1", fiber.HeaderCacheControl, "no-cache"))
				require.Error(t, err)
			}

			blocked()
			cacheTestCRequireReply(t, cacheTestCGet(t, app, "/"), cacheMiss, "page")
			blocked()
			cacheTestCRequireReply(t, cacheTestCGet(t, app, "/"), cacheHit, "page")
		})
	}
}

// Test_Cache_ResponseWithoutType pins that a hit names no Content-Type if the stored response had none, as one that the
// proxy middleware passes on can: the client is to find out, and not to take an image for text. One without a body has none
// either, unless the handler has set it.
func Test_Cache_ResponseWithoutType(t *testing.T) {
	t.Parallel()
	setTrailer := func(c fiber.Ctx) error { return c.Response().Header.SetTrailer("X-Checksum") }
	for name, tc := range map[string]struct {
		handler     fiber.Handler
		contentType string
		method      string
		status      int
		isHTTP10    bool
	}{
		"length of a HEAD": {status: fiber.StatusOK, method: fiber.MethodHead, handler: func(c fiber.Ctx) error {
			c.Response().Header.SetNoDefaultContentType(true)
			c.Response().Header.SetContentLength(4)
			return nil
		}},
		"default type of a HEAD": {
			status: fiber.StatusOK, method: fiber.MethodHead, contentType: fiber.MIMETextPlainCharsetUTF8,
			handler: func(c fiber.Ctx) error { c.Response().Header.SetContentLength(4); return nil },
		},
		"default type of a HEAD that is overridden": {
			status: fiber.StatusOK, method: fiber.MethodHead, contentType: fiber.MIMETextPlainCharsetUTF8,
			handler: func(c fiber.Ctx) error {
				c.Response().Header.SetContentLength(4)
				c.Method(fiber.MethodGet)
				return nil
			},
		},
		"with a body": {status: fiber.StatusOK, handler: func(c fiber.Ctx) error {
			c.Response().Header.SetNoDefaultContentType(true)
			return c.SendString("page")
		}},
		"trailers, which need chunks": {status: fiber.StatusOK, contentType: fiber.MIMETextPlainCharsetUTF8, handler: setTrailer},
		"trailers over HTTP/1.0":      {status: fiber.StatusOK, isHTTP10: true, handler: setTrailer},
		"trailers of a HEAD":          {status: fiber.StatusOK, method: fiber.MethodHead, handler: setTrailer},
		"a body that the status forbids": {status: fiber.StatusNoContent, handler: func(c fiber.Ctx) error {
			return c.Status(fiber.StatusNoContent).SendString("page")
		}},
		"without a body":          {status: fiber.StatusNoContent, handler: func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) }},
		"redirect":                {status: fiber.StatusMovedPermanently, handler: func(c fiber.Ctx) error { return c.Redirect().Status(fiber.StatusMovedPermanently).To("/new") }},
		"set, but without a body": {status: fiber.StatusOK, contentType: fiber.MIMETextPlainCharsetUTF8, handler: func(c fiber.Ctx) error { c.Type("txt"); return nil }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New(Config{StoreResponseHeaders: true})) // the Content-Length of a HEAD among them
			app.Get("/", tc.handler)
			for _, want := range []string{cacheMiss, cacheHit} {
				req := apptest.Req(cmp.Or(tc.method, fiber.MethodGet), "/")
				if tc.isHTTP10 {
					req.ProtoMinor = 0
				}
				resp := apptest.Expect(t, app, req, tc.status)
				require.Equal(t, want, resp.Header.Get("X-Cache"))
				require.Equal(t, tc.contentType, resp.Header.Get(fiber.HeaderContentType), want)
			}
		})
	}
}

// c.End sends a stream to its end, so nothing of it is left to store.
func Test_Cache_EndedStreamIsNotStored(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	app.Get("/", func(c fiber.Ctx) error { return errors.Join(c.SendStream(strings.NewReader("page")), c.End()) })
	for range 2 {
		require.Equal(t, "page", cacheTestCGet(t, app, "/").body)
	}
}

// Test_Cache_StoresWhatEndSent pins that the cache stores the response as c.End has sent it, whatever the handler does after that, also
// if it goes on until a timeout has answered, and none whose body stream c.End has taken.
func Test_Cache_StoresWhatEndSent(t *testing.T) {
	t.Parallel()
	wait := func(c fiber.Ctx) fiber.Ctx {
		for !c.IsAbandoned() { // the timeout has answered then
			time.Sleep(time.Millisecond)
		}
		return c
	}
	for name, tc := range map[string]struct {
		handler fiber.Handler
		want    string // the state of the next request
	}{
		"changed after it": {want: cacheHit, handler: func(c fiber.Ctx) error {
			return errors.Join(c.SendString("page"), c.End(), c.JSON("late"))
		}},
		"changed in place": {want: cacheHit, handler: func(c fiber.Ctx) error {
			err := errors.Join(c.SendString("page"), c.End())
			copy(c.Response().Body(), "late")
			return err
		}},
		"changed after a timeout": {want: cacheHit, handler: func(c fiber.Ctx) error {
			return errors.Join(c.SendString("page"), c.End(), wait(c).JSON("late"))
		}},
		"a stream": {want: cacheMiss, handler: func(c fiber.Ctx) error {
			defer wait(c)
			return errors.Join(c.SendStream(strings.NewReader("page")), c.End())
		}},
		"a stream that the timeout cuts off": {want: cacheMiss, handler: func(c fiber.Ctx) error {
			require.NoError(t, c.SendStreamWriter(func(w *bufio.Writer) { wait(c); fmt.Fprint(w, "page") }))
			require.Error(t, c.End())
			return nil
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			first, judged := true, make(chan struct{}, 2)
			app := fiber.New()
			app.Use(timeout.New(func(c fiber.Ctx) error { return c.Next() }, timeout.Config{Timeout: 100 * time.Millisecond}),
				func(c fiber.Ctx) error { defer func() { judged <- struct{}{} }(); return c.Next() }, New())
			app.Get("/", func(c fiber.Ctx) error {
				if first {
					first = false
					return tc.handler(c)
				}
				return c.SendString("page")
			})
			cacheTestCGet(t, app, "/")
			apptest.Recv(t, judged, 5*time.Second)
			cacheTestCRequireReply(t, cacheTestCGet(t, app, "/"), tc.want, "page")
		})
	}
}

// Test_Cache_EndSentCookie pins that a response which c.End has sent with a cookie is not stored, also if the handler removes the
// cookie after that and an encryptcookie in front has still to encrypt those of the response.
func Test_Cache_EndSentCookie(t *testing.T) {
	t.Parallel()
	app, user := fiber.New(), ""
	app.Use(encryptcookie.New(encryptcookie.Config{Key: encryptcookie.GenerateKey(32)}), New())
	app.Get("/", func(c fiber.Ctx) error {
		c.Cookie(&fiber.Cookie{Name: "user", Value: user})
		err := errors.Join(c.SendString("page of "+user), c.End())
		c.Response().Header.DelAllCookies()
		return err
	})
	for _, user = range []string{"a", "b"} {
		require.Len(t, apptest.ExpectBody(t, app, "/", fiber.StatusOK, "page of "+user).Cookies(), 1)
	}
}

// What a hijack handler writes after the response is not in it, so a hijack fasthttp did answer is not stored
// either.
func Test_Cache_HijackAfterResponseIsNotStored(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	app.Get("/", func(c fiber.Ctx) error {
		c.Hijack(func(net.Conn) {})
		return c.SendString("page")
	})

	cacheTestCRequireReply(t, cacheTestCGet(t, app, "/"), cacheUnreachable, "page")
	cacheTestCRequireReply(t, cacheTestCGet(t, app, "/"), cacheUnreachable, "page")
}

// Test_Cache_HandlerStoppedByShutdown pins that what a net/http handler has answered that was told to stop, as the server shuts
// down, is not stored: a storage that outlives the app would give the half of a page to everybody.
func Test_Cache_HandlerStoppedByShutdown(t *testing.T) {
	t.Parallel()
	storage, started := storagetest.New(), make(chan struct{})
	newApp := func(handler http.HandlerFunc) *fiber.App {
		app := fiber.New()
		app.Get("/", New(Config{Storage: storage}), adaptor.HTTPHandlerFunc(handler))
		return app
	}
	stopped := newApp(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.WriteString(w, "half ")
		assert.NoError(t, err)
		close(started)
		<-r.Context().Done()
	})
	conn := apptest.Dial(t, apptest.Serve(t, stopped, fiber.ListenConfig{DisableStartupMessage: true}))
	require.NoError(t, apptest.Req(fiber.MethodGet, "/").Write(conn))
	apptest.Recv(t, started, 10*time.Second)
	require.NoError(t, stopped.Shutdown())

	next := newApp(func(w http.ResponseWriter, _ *http.Request) {
		_, err := io.WriteString(w, "half of it, and the rest")
		assert.NoError(t, err)
	})
	apptest.ExpectBody(t, next, "/", fiber.StatusOK, "half of it, and the rest")
}

// Test_Cache_EndAgainAfterFailedEncryption pins that the cache sees the cookie of the response that was sent, also if an
// earlier c.End failed to encrypt its own.
func Test_Cache_EndAgainAfterFailedEncryption(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(), func(c fiber.Ctx) error {
		if c.Next() == nil {
			return errors.New("the cookie was encrypted")
		}
		c.Response().Reset()
		c.Cookie(&fiber.Cookie{Name: "user", Value: c.Query("user")})
		return errors.Join(c.SendString("page of "+c.Query("user")), c.End())
	}, encryptcookie.New(encryptcookie.Config{
		Key:       encryptcookie.GenerateKey(32),
		Encryptor: func(string, string, string) (string, error) { return "", errors.New("no key") },
	}))
	app.Get("/", func(c fiber.Ctx) error {
		c.Cookie(&fiber.Cookie{Name: "draft", Value: "1"})
		return c.End()
	})

	for range 2 {
		resp := apptest.Expect(t, app, "/?user=a", fiber.StatusOK)
		require.NotEqual(t, cacheHit, resp.Header.Get("X-Cache"))
		require.Len(t, resp.Header.Values(fiber.HeaderSetCookie), 1)
	}
}
