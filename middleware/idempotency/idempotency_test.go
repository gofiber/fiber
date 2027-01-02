package idempotency

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer/answertest"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/storage/memory"
	"github.com/gofiber/fiber/v3/internal/storagetest"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/fiber/v3/middleware/cache"
	"github.com/gofiber/fiber/v3/middleware/cors"
	"github.com/gofiber/fiber/v3/middleware/encryptcookie"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/requestid"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/valyala/fasthttp"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const validKey = "00000000-0000-0000-0000-000000000000"

func Test_New_ReplayUpstreamHeaders(t *testing.T) {
	t.Parallel()
	for _, origin := range []string{"https://first.example", "https://second.example", "https://denied.example", ""} {
		t.Run("origin="+origin, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(cors.New(cors.Config{AllowOrigins: []string{"https://first.example", "https://second.example"}}))
			app.Use(requestid.New())
			app.Use(New())
			calls := 0
			app.Post("/", func(c fiber.Ctx) error {
				calls++
				c.Set("X-Order", "created")
				return c.JSON(fiber.Map{"ok": true})
			})

			for i, currentOrigin := range []string{"https://first.example", origin} {
				id := fmt.Sprintf("request-%d", i)
				req := apptest.Req(http.MethodPost, "/",
					apptest.WithHeader(ConfigDefault.KeyHeader, validKey),
					apptest.WithHeaderIf(fiber.HeaderOrigin, currentOrigin),
					apptest.WithHeader(fiber.HeaderXRequestID, id))
				resp := apptest.ExpectBody(t, app, req, fiber.StatusOK, `{"ok":true}`)
				require.Equal(t, []string{id}, resp.Header.Values(fiber.HeaderXRequestID))
				require.Equal(t, "application/json; charset=utf-8", resp.Header.Get(fiber.HeaderContentType))
				require.Equal(t, []string{"created"}, resp.Header.Values("X-Order"))
				if currentOrigin == "https://first.example" || currentOrigin == "https://second.example" {
					require.Equal(t, []string{currentOrigin}, resp.Header.Values(fiber.HeaderAccessControlAllowOrigin))
				} else {
					require.Empty(t, resp.Header.Values(fiber.HeaderAccessControlAllowOrigin))
				}
			}
			require.Equal(t, 1, calls)
		})
	}
}

func Test_New_ReplayDownstreamHeaders(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		upstream   fiber.Handler
		downstream fiber.Handler
		header     string
		want       []string
	}{
		{
			name: "json without upstream headers", header: fiber.HeaderContentType,
			want: []string{"application/json; charset=utf-8"},
		},
		{
			name: "explicit content type overwritten by json", header: fiber.HeaderContentType,
			upstream: func(c fiber.Ctx) error { c.Set(fiber.HeaderContentType, "text/plain"); return c.Next() },
			want:     []string{"application/json; charset=utf-8"},
		},
		{
			name: "route cors", header: fiber.HeaderAccessControlAllowOrigin,
			downstream: cors.New(cors.Config{AllowOrigins: []string{"https://first.example"}}),
			want:       []string{"https://first.example"},
		},
		{
			name: "repeated identical lines", header: "X-Tag", want: []string{"same", "same", "same"},
			upstream: func(c fiber.Ctx) error {
				c.Response().Header.Add("X-Tag", "same")
				c.Response().Header.Add("X-Tag", "same")
				return c.Next()
			},
			downstream: func(c fiber.Ctx) error { c.Response().Header.Add("X-Tag", "same"); return c.Next() },
		},
		{
			name: "upstream line replaced", header: fiber.HeaderXFrameOptions, want: []string{"DENY"},
			upstream:   func(c fiber.Ctx) error { c.Set(fiber.HeaderXFrameOptions, "SAMEORIGIN"); return c.Next() },
			downstream: func(c fiber.Ctx) error { c.Set(fiber.HeaderXFrameOptions, "DENY"); return c.Next() },
		},
		{
			name: "upstream line deleted", header: fiber.HeaderXFrameOptions, want: nil,
			upstream:   func(c fiber.Ctx) error { c.Set(fiber.HeaderXFrameOptions, "SAMEORIGIN"); return c.Next() },
			downstream: func(c fiber.Ctx) error { c.Response().Header.Del(fiber.HeaderXFrameOptions); return c.Next() },
		},
		{
			name: "one of two upstream lines replaced", header: "X-Tag", want: []string{"kept", "new"},
			upstream: func(c fiber.Ctx) error {
				c.Response().Header.Add("X-Tag", "old")
				c.Response().Header.Add("X-Tag", "kept")
				return c.Next()
			},
			downstream: func(c fiber.Ctx) error {
				c.Set("X-Tag", "kept")
				c.Response().Header.Add("X-Tag", "new")
				return c.Next()
			},
		},
		{
			name: "route cors over app cors", header: fiber.HeaderAccessControlAllowOrigin,
			upstream:   cors.New(),
			downstream: cors.New(cors.Config{AllowOrigins: []string{"https://first.example"}}),
			want:       []string{"https://first.example"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			if tc.upstream != nil {
				app.Use(tc.upstream)
			}
			app.Use(New())
			if tc.downstream != nil {
				app.Post("/", tc.downstream)
			}
			calls := 0
			app.Post("/", func(c fiber.Ctx) error { calls++; return c.JSON(fiber.Map{"ok": true}) })
			for range 2 {
				req := apptest.Req(http.MethodPost, "/", apptest.WithHeader(ConfigDefault.KeyHeader, validKey),
					apptest.WithHeader(fiber.HeaderOrigin, "https://first.example"))
				resp := apptest.ExpectBody(t, app, req, fiber.StatusOK, `{"ok":true}`)
				require.Equal(t, tc.want, resp.Header.Values(tc.header))
			}
			require.Equal(t, 1, calls)
		})
	}
}

// Test_New_ReplayManyReplacedHeaders pins the replay of replaced headers in a response with more than 1024 header lines
// or replaced names, the limit the decoder once had.
func Test_New_ReplayManyReplacedHeaders(t *testing.T) {
	t.Parallel()
	add := func(c fiber.Ctx, name, value string, n int) {
		for range n {
			c.Response().Header.Add(name, value)
		}
	}
	for _, tc := range []struct {
		upstream   func(c fiber.Ctx, n int)
		downstream func(c fiber.Ctx, n int)
		name       string
		header     string
	}{
		{
			name: "replaced names", header: "X-0",
			upstream: func(c fiber.Ctx, n int) {
				for i := range n {
					add(c, "X-"+strconv.Itoa(i), "old", 1)
				}
			},
			downstream: func(c fiber.Ctx, n int) {
				for i := range n {
					c.Response().Header.Del("X-" + strconv.Itoa(i))
				}
			},
		},
		{
			name: "lines of one header", header: "X-Tag",
			upstream:   func(c fiber.Ctx, n int) { add(c, "X-Tag", "old", 1); add(c, "X-Tag", "kept", n) },
			downstream: func(c fiber.Ctx, n int) { c.Response().Header.Del("X-Tag"); add(c, "X-Tag", "kept", n) },
		},
		{
			name: "header names", header: "X-Tag",
			upstream: func(c fiber.Ctx, _ int) { add(c, "X-Tag", "old", 1); add(c, "X-Tag", "kept", 1) },
			downstream: func(c fiber.Ctx, n int) {
				c.Set("X-Tag", "kept")
				for i := range n - 1 {
					add(c, "X-"+strconv.Itoa(i), "new", 1)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const n = 1025
			calls := 0
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error { tc.upstream(c, n); return c.Next() })
			app.Use(New())
			app.Post("/", func(c fiber.Ctx) error {
				calls++
				// Without a Content-Type, the lines set here are all the response has.
				c.Response().Header.SetNoDefaultContentType(true)
				tc.downstream(c, n)
				return c.SendString("ok")
			})
			send := func() []string {
				req := apptest.Req(http.MethodPost, "/", apptest.WithHeader(ConfigDefault.KeyHeader, validKey))
				return apptest.ExpectBody(t, app, req, fiber.StatusOK, "ok").Header.Values(tc.header)
			}
			want := send()
			require.Equal(t, want, send())
			require.Equal(t, 1, calls)
		})
	}
}

// Test_New_ReplayStoredReplacedHeaders pins what a replay makes of the headers a stored entry names as replaced: it
// drops the line earlier middleware set for one the config keeps, and an entry of an earlier version, which names none,
// is added to that line as before.
func Test_New_ReplayStoredReplacedHeaders(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		replaced []string
		keep     []string
		want     []string
	}{
		{name: "kept header", replaced: []string{fiber.HeaderXFrameOptions}, want: []string{"DENY"}},
		{
			name: "header the config leaves out", replaced: []string{fiber.HeaderXFrameOptions},
			keep: []string{fiber.HeaderContentType}, want: []string{"SAMEORIGIN"},
		},
		{name: "entry of an earlier version", want: []string{"SAMEORIGIN", "DENY"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bs, err := (&response{
				Headers:    map[string][]string{fiber.HeaderXFrameOptions: {"DENY"}},
				Replaced:   tc.replaced,
				Body:       []byte("stored"),
				StatusCode: fiber.StatusOK,
			}).MarshalMsg(nil)
			require.NoError(t, err)
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error { c.Set(fiber.HeaderXFrameOptions, "SAMEORIGIN"); return c.Next() })
			app.Use(New(Config{
				Storage:             &storagetest.Memory{Data: map[string][]byte{storagePrefix + validKey: bs}},
				KeepResponseHeaders: tc.keep,
			}))
			app.Post("/", func(fiber.Ctx) error { return errors.New("the handler must not run") })

			resp := apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/", ""), fiber.StatusOK, "stored")
			require.Equal(t, tc.want, resp.Header.Values(fiber.HeaderXFrameOptions))
		})
	}
}

func Test_New_ReplayVary(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(cors.New(cors.Config{AllowOrigins: []string{"https://first.example"}}))
	app.Use(New())
	calls := 0
	app.Post("/", func(c fiber.Ctx) error {
		calls++
		c.Vary(fiber.HeaderAcceptLanguage)
		return c.SendString("hello")
	})
	for range 2 {
		req := apptest.Req(http.MethodPost, "/", apptest.WithHeader(ConfigDefault.KeyHeader, validKey),
			apptest.WithHeader(fiber.HeaderOrigin, "https://first.example"))
		resp := apptest.ExpectBody(t, app, req, fiber.StatusOK, "hello")
		// Multiple Vary lines are valid; neither cache-selection field may be lost.
		var fields []string
		for _, line := range resp.Header.Values(fiber.HeaderVary) {
			for field := range strings.SplitSeq(line, ",") {
				fields = append(fields, strings.TrimSpace(field))
			}
		}
		require.Contains(t, fields, fiber.HeaderOrigin)
		require.Contains(t, fields, fiber.HeaderAcceptLanguage)
	}
	require.Equal(t, 1, calls)
}

func Test_New_ReplayUpstreamAndHandlerCookies(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Cookie(&fiber.Cookie{Name: "request", Value: c.Get(fiber.HeaderXRequestID)})
		return c.Next()
	})
	app.Use(New(Config{
		KeepResponseHeaders: []string{fiber.HeaderSetCookie, fiber.HeaderContentType},
		KeyScope:            func(fiber.Ctx) string { return "same-user" },
	}))
	calls := 0
	app.Post("/", func(c fiber.Ctx) error {
		calls++
		c.Cookie(&fiber.Cookie{Name: "order", Value: "created"})
		return c.SendString("ok")
	})
	for i := range 2 {
		id := fmt.Sprintf("request-%d", i)
		req := apptest.Req(http.MethodPost, "/", apptest.WithHeader(ConfigDefault.KeyHeader, validKey),
			apptest.WithHeader(fiber.HeaderXRequestID, id))
		resp := apptest.ExpectBody(t, app, req, fiber.StatusOK, "ok")
		cookies := resp.Cookies()
		require.Len(t, cookies, 2)
		require.Equal(t, "request", cookies[0].Name)
		require.Equal(t, id, cookies[0].Value)
		require.Equal(t, "order", cookies[1].Name)
		require.Equal(t, "created", cookies[1].Value)
	}
	require.Equal(t, 1, calls)
}

// Test_New_ReplayManyHeaders pins that a retry gets the stored response however many headers it has. The decoder took no
// more than 1024 names, or lines of one header, so a response with more was stored and then failed every retry.
func Test_New_ReplayManyHeaders(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		header func(i int) string
		name   string
	}{
		{name: "names", header: func(i int) string { return "X-" + strconv.Itoa(i) }},
		{name: "lines of one header", header: func(int) string { return "X-Tag" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			app := fiber.New()
			app.Use(New())
			app.Post("/", func(c fiber.Ctx) error {
				calls++
				for i := range 1025 {
					c.Response().Header.Add(tc.header(i), strconv.Itoa(i))
				}
				return c.SendString("ok")
			})
			send := func() http.Header {
				req := apptest.Req(fiber.MethodPost, "/", apptest.WithHeader(ConfigDefault.KeyHeader, validKey))
				header := apptest.ExpectBody(t, app, req, fiber.StatusOK, "ok").Header
				header.Del(fiber.HeaderDate)
				return header
			}
			first := send()
			require.Equal(t, first, send())
			require.Equal(t, 1, calls)
		})
	}
}

func Test_takeLine(t *testing.T) {
	t.Parallel()
	var lines []headerLine
	for _, line := range [][2]string{
		{"X-A", "1"},
		{"X-B", "2"},
		{"X-Tag", "same"},
		{"X-Tag", "same"},
		{"X-Gone", "3"},
		{"X-Gone", "4"},
		{fiber.HeaderVary, "Origin"},
		{fiber.HeaderSetCookie, "a=b"},
		{fiber.HeaderContentType, "text/plain"},
	} {
		lines = append(lines, headerLine{name: []byte(line[0]), value: []byte(line[1])})
	}
	for _, step := range []struct {
		name, value string
		want        bool
	}{
		{name: "X-A", value: "2", want: false}, // the name of one line and the value of another
		{name: "X-B", value: "1", want: false},
		{name: "X-Tag", value: "same", want: true},
		{name: "X-Tag", value: "same", want: true},
		{name: "X-Tag", value: "same", want: false}, // the handler added a third
		{name: "X-B", value: "2", want: true},       // in front of the lines taken before it
		{name: "X-B", value: "2", want: false},
		{name: "X-A", value: "1", want: true},
	} {
		var found bool
		lines, found = takeLine(lines, []byte(step.name), []byte(step.value))
		require.Equal(t, step.want, found, "%s: %s", step.name, step.value)
	}
	require.Equal(t, []string{"X-Gone"}, replacedHeaders(lines))
}

func Benchmark_Idempotency_UpstreamHeaders(b *testing.B) {
	for _, count := range []int{0, 4, 16} {
		b.Run(fmt.Sprintf("headers=%d", count), func(b *testing.B) {
			for _, hit := range []bool{true, false} {
				b.Run(fmt.Sprintf("hit=%t", hit), func(b *testing.B) {
					store := memory.New()
					b.Cleanup(func() { require.NoError(b, store.Close()) })
					app := fiber.New()
					names := make([]string, count)
					for i := range names {
						names[i] = fmt.Sprintf("X-Upstream-%d", i)
					}
					app.Use(func(c fiber.Ctx) error {
						for _, name := range names {
							c.Set(name, "value")
						}
						return c.Next()
					})
					app.Use(New(Config{Storage: store}))
					app.Post("/", func(c fiber.Ctx) error { return c.JSON(fiber.Map{"ok": true}) })
					handler := app.Handler()
					ctx := &fasthttp.RequestCtx{}
					ctx.Request.Header.SetMethod(fiber.MethodPost)
					ctx.Request.SetRequestURI("/")
					ctx.Request.Header.Set(ConfigDefault.KeyHeader, validKey)
					handler(ctx)
					b.ReportAllocs()
					for b.Loop() {
						if !hit {
							if err := store.Delete(storagePrefix + validKey); err != nil {
								b.Fatal(err)
							}
						}
						ctx.Response.Reset()
						handler(ctx)
					}
				})
			}
		})
	}
}

func Test_Idempotency(t *testing.T) {
	t.Parallel()
	app := fiber.New()

	app.Use(func(c fiber.Ctx) error {
		if err := c.Next(); err != nil {
			return err
		}

		isMethodSafe := fiber.IsMethodSafe(c.Method())
		isIdempotent := IsFromCache(c) || WasPutToCache(c)
		hasReqHeader := c.Get("X-Idempotency-Key") != ""

		if isMethodSafe {
			if isIdempotent {
				return errors.New("request with safe HTTP method should not be idempotent")
			}
		} else {
			// Unsafe
			if hasReqHeader {
				if !isIdempotent {
					return errors.New("request with unsafe HTTP method should be idempotent if X-Idempotency-Key request header is set")
				}
			} else if isIdempotent {
				return errors.New("request with unsafe HTTP method should not be idempotent if X-Idempotency-Key request header is not set")
			}
		}

		return nil
	})

	// The memory storage expires entries on a coarse 1-second clock
	// (exp = uint32(ttl.Seconds()) + Timestamp()), so a freshly stored entry has
	// up to a full second less real headroom than its nominal lifetime. Keep the
	// lifetime comfortably above that 1-second granularity so the back-to-back
	// "store then replay" assertions below don't flake when a slow CI runner
	// pauses between two consecutive requests. It must also stay small enough
	// that the /slow handler's 3*lifetime sleep finishes within the 15s request
	// timeout used in doReq.
	const lifetime = 3 * time.Second

	app.Use(New(Config{Lifetime: lifetime}))

	nextCount := func() func() int {
		var count atomic.Int32
		return func() int { return int(count.Add(1)) }
	}()

	app.Add([]string{
		fiber.MethodGet,
		fiber.MethodPost,
		fiber.MethodQuery,
	}, "/", func(c fiber.Ctx) error { return c.SendString(strconv.Itoa(nextCount())) })

	app.Post("/slow", func(c fiber.Ctx) error {
		time.Sleep(3 * lifetime)

		return c.SendString(strconv.Itoa(nextCount()))
	})

	doReqStatus := func(method, route, idempotencyKey string) (int, string) {
		req := apptest.Req(method, route, apptest.WithHeaderIf("X-Idempotency-Key", idempotencyKey))
		resp := apptest.Do(t, app, req, fiber.TestConfig{Timeout: 15 * time.Second, FailOnTimeout: true})
		return resp.StatusCode, apptest.Body(t, resp)
	}
	doReq := func(method, route, idempotencyKey string) string {
		status, body := doReqStatus(method, route, idempotencyKey)
		require.Equal(t, fiber.StatusOK, status, body)
		return body
	}

	require.Equal(t, "1", doReq(fiber.MethodGet, "/", ""))
	require.Equal(t, "2", doReq(fiber.MethodGet, "/", ""))

	require.Equal(t, "3", doReq(fiber.MethodPost, "/", ""))
	require.Equal(t, "4", doReq(fiber.MethodPost, "/", ""))

	require.Equal(t, "5", doReq(fiber.MethodGet, "/", validKey))
	require.Equal(t, "6", doReq(fiber.MethodGet, "/", validKey))

	require.Equal(t, "7", doReq(fiber.MethodPost, "/", validKey))
	require.Equal(t, "7", doReq(fiber.MethodPost, "/", validKey))
	require.Equal(t, "8", doReq(fiber.MethodPost, "/", ""))
	require.Equal(t, "9", doReq(fiber.MethodPost, "/", "11111111-1111-1111-1111-111111111111"))

	require.Equal(t, "7", doReq(fiber.MethodPost, "/", validKey))
	time.Sleep(4 * lifetime)
	require.Equal(t, "10", doReq(fiber.MethodPost, "/", validKey))
	require.Equal(t, "10", doReq(fiber.MethodPost, "/", validKey))

	// Test raciness: of 100 requests sent at once with one key, one runs the handler and the others are
	// refused with 409 while it runs; the next request gets the stored response.
	{
		var wg sync.WaitGroup
		var served, refused atomic.Int32
		for range 100 {
			wg.Go(func() {
				status, body := doReqStatus(fiber.MethodPost, "/slow", "22222222-2222-2222-2222-222222222222")
				switch {
				case status == fiber.StatusOK && body == "11":
					served.Add(1)
				case status == fiber.StatusConflict:
					refused.Add(1)
				default:
					assert.Failf(t, "unexpected answer", "%d %q", status, body)
				}
			})
		}
		wg.Wait()
		require.Equal(t, int32(1), served.Load())
		require.Equal(t, int32(99), refused.Load())
		require.Equal(t, "11", doReq(fiber.MethodPost, "/slow", "22222222-2222-2222-2222-222222222222"))
	}
	time.Sleep(3 * lifetime)
	require.Equal(t, "12", doReq(fiber.MethodPost, "/slow", "22222222-2222-2222-2222-222222222222"))

	// QUERY is safe (RFC 10008), so idempotency is skipped: each request runs the
	// handler and increments the counter even with an idempotency key set.
	require.Equal(t, "13", doReq(fiber.MethodQuery, "/", "33333333-3333-3333-3333-333333333333"))
	require.Equal(t, "14", doReq(fiber.MethodQuery, "/", "33333333-3333-3333-3333-333333333333"))
}

func Benchmark_Idempotency(b *testing.B) {
	app := fiber.New()

	// Needs to be at least a second as the memory storage doesn't support shorter durations.
	const lifetime = 1 * time.Second

	app.Use(New(Config{Lifetime: lifetime}))

	app.Post("/", func(_ fiber.Ctx) error { return nil })

	h := app.Handler()

	// post returns a context holding a POST / with the header pairs kv.
	post := func(kv ...string) *fasthttp.RequestCtx {
		c := &fasthttp.RequestCtx{}
		c.Request.Header.SetMethod(fiber.MethodPost)
		c.Request.SetRequestURI("/")
		for name, value := range apptest.Pairs(kv) {
			c.Request.Header.Set(name, value)
		}
		return c
	}

	b.Run("hit", func(b *testing.B) {
		c := post(ConfigDefault.KeyHeader, validKey)

		b.ReportAllocs()
		for b.Loop() {
			h(c)
		}
	})

	b.Run("skip", func(b *testing.B) {
		c := post()

		b.ReportAllocs()
		for b.Loop() {
			h(c)
		}
	})

	scoped := fiber.New()
	scoped.Use(New(Config{Lifetime: lifetime, KeyScope: func(c fiber.Ctx) string { return c.Get("X-User") }}))
	scoped.Post("/", func(_ fiber.Ctx) error { return nil })
	hs := scoped.Handler()

	b.Run("scoped hit", func(b *testing.B) {
		c := post(ConfigDefault.KeyHeader, validKey, "X-User", "alice")

		b.ReportAllocs()
		for b.Loop() {
			hs(c)
		}
	})
}

func Benchmark_scopedKey(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		scopedKey("alice", validKey)
	}
}

func Test_configDefault_defaults(t *testing.T) {
	t.Parallel()
	cfg := configDefault()
	require.IsType(t, &ConflictLock{}, cfg.Lock)
	require.NotNil(t, cfg.Storage)
	require.Equal(t, ConfigDefault.Lifetime, cfg.Lifetime)
	require.Equal(t, fiber.HeaderIdempotencyKey, cfg.KeyHeader)
	require.Nil(t, cfg.KeepResponseHeaders)
	require.Nil(t, cfg.KeyScope)

	app := fiber.New()
	for method, skipped := range map[string]bool{fiber.MethodGet: true, fiber.MethodPost: false} {
		fctx := &fasthttp.RequestCtx{}
		fctx.Request.Header.SetMethod(method)
		require.Equal(t, skipped, cfg.Next(apptest.CtxFor(t, app, fctx)), method)
	}

	require.NoError(t, cfg.KeyHeaderValidate(validKey))
	require.Error(t, cfg.KeyHeaderValidate("short"))
}

func Test_configDefault_override(t *testing.T) {
	t.Parallel()
	l := &stubLock{}
	s := &storagetest.Memory{}

	cfg := configDefault(Config{
		Lifetime:            42 * time.Second,
		KeyHeader:           "Foo",
		KeepResponseHeaders: []string{},
		Lock:                l,
		Storage:             s,
		KeyScope:            func(fiber.Ctx) string { return "scope" },
	})

	require.Equal(t, 42*time.Second, cfg.Lifetime)
	require.Equal(t, "Foo", cfg.KeyHeader)
	require.NotNil(t, cfg.KeyScope)
	require.Nil(t, cfg.KeepResponseHeaders)
	require.Equal(t, l, cfg.Lock)
	require.Equal(t, s, cfg.Storage)
	require.NotNil(t, cfg.Next)
	require.NotNil(t, cfg.KeyHeaderValidate)
}

// idempotencyTestPost sends a POST request to route through app, carrying key
// as the idempotency key unless it is empty, and returns the response with its
// body. opts are applied to the request as well.
func idempotencyTestPost(t *testing.T, app *fiber.App, route, key string, opts ...apptest.Option) (resp *http.Response, body string) { //nolint:nonamedreturns // gocritic unnamedResult prefers naming returned response and body payload for clarity
	t.Helper()

	if key != "" {
		opts = append(opts, apptest.WithHeader(ConfigDefault.KeyHeader, key))
	}
	resp = apptest.Do(t, app, apptest.Req(fiber.MethodPost, route, opts...), fiber.TestConfig{Timeout: 5 * time.Second})
	return resp, apptest.Body(t, resp)
}

func Test_New_NextSkip(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	var count int

	app.Use(New(Config{Next: func(_ fiber.Ctx) bool { return true }}))

	app.Post("/", func(c fiber.Ctx) error {
		count++
		return c.SendString(strconv.Itoa(count))
	})

	_, body1 := idempotencyTestPost(t, app, "/", validKey)
	_, body2 := idempotencyTestPost(t, app, "/", validKey)

	require.Equal(t, "1", body1)
	require.Equal(t, "2", body2)
}

// A replay answers the request that stored it, so a cache in front neither stores it for this one nor ends an entry by it.
func Test_New_ReplayIsNotCached(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(cache.New(cache.Config{Methods: []string{fiber.MethodPost}}), New())
	app.Post("/", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderCacheControl, c.Get("X-Answer", "max-age=60"))
		return c.SendString(c.Query("q"))
	})
	otherKey := strings.Repeat("1", len(validKey))

	for _, step := range []struct {
		query, key, answer string
		wantCache, want    string
	}{
		{query: "a", key: validKey, wantCache: "miss", want: "a"},
		{query: "b", key: validKey, wantCache: "unreachable", want: "a"},
		{query: "b", wantCache: "miss", want: "b"},
		{query: "b", key: validKey, wantCache: "unreachable", want: "a"},
		{query: "c", key: otherKey, answer: "no-store", wantCache: "unreachable", want: "c"},
		{query: "b", key: otherKey, wantCache: "unreachable", want: "c"},
		{query: "b", wantCache: "hit", want: "b"},
	} {
		opts := []apptest.Option{apptest.WithHeaderIf("X-Answer", step.answer)}
		if step.key != "" {
			opts = append(opts, apptest.WithHeader(fiber.HeaderCacheControl, "no-cache"))
		}
		resp, body := idempotencyTestPost(t, app, "/?q="+step.query, step.key, opts...)
		require.Equal(t, step.wantCache, resp.Header.Get("X-Cache"), "%+v", step)
		require.Equal(t, step.want, body, "%+v", step)
	}
}

// The client chooses the key, so it must not reach an entry another middleware
// keeps in a shared Storage.
func Test_New_SharedStorage_KeyNamespace(t *testing.T) {
	t.Parallel()
	foreign := []byte("entry of another middleware")
	s := &storagetest.Memory{Data: map[string][]byte{validKey: foreign}}
	app := fiber.New()
	app.Use(New(Config{Storage: s, Lock: &stubLock{}}))
	app.Post("/", func(c fiber.Ctx) error { return c.SendString("ok") })

	resp, body := idempotencyTestPost(t, app, "/", validKey)

	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "ok", body)
	require.Equal(t, foreign, s.Data[validKey])
	require.Contains(t, s.Data, storagePrefix+validKey)
}

// Test_New_Errors covers the failures of the key, the storage and the lock: an invalid key is the client's
// error and ends the request with a 400, the others with a 500, each body naming the step that failed.
func Test_New_Errors(t *testing.T) {
	t.Parallel()
	secondPassStorage := &storagetest.Memory{}

	for _, tc := range []struct {
		name     string
		key      string
		contains string
		cfg      []Config // none: the default storage and lock
		status   int      // zero: 500
	}{
		{name: "invalid key", key: "bad", contains: "invalid length", status: fiber.StatusBadRequest},
		{
			name:     "storage get error",
			key:      validKey,
			cfg:      []Config{{Storage: storagetest.New().SetErr(storagetest.OpGet, "*", errors.New("boom")), Lock: &stubLock{}}},
			contains: "failed to write cached response at fastpath",
		},
		{
			name: "unmarshal error",
			key:  validKey,
			cfg: []Config{{
				Storage: &storagetest.Memory{Data: map[string][]byte{storagePrefix + validKey: []byte("bad")}},
				Lock:    &stubLock{},
			}},
			contains: "failed to write cached response at fastpath",
		},
		{
			name:     "lock error",
			key:      validKey,
			cfg:      []Config{{Lock: &stubLock{lockErr: errors.New("fail")}, Storage: &storagetest.Memory{}}},
			contains: "failed to lock",
		},
		{
			name:     "storage set error",
			key:      validKey,
			cfg:      []Config{{Storage: storagetest.New().SetErr(storagetest.OpSet, "*", errors.New("nope")), Lock: &stubLock{}}},
			contains: "failed to save response",
		},
		{
			// The entry is missing on the fast path and the read fails once the lock is held.
			name: "second pass read error",
			key:  validKey,
			cfg: []Config{{
				Lock:    &stubLock{afterLock: func() { secondPassStorage.SetErr(storagetest.OpGet, "*", errors.New("g")) }},
				Storage: secondPassStorage,
			}},
			contains: "failed to write cached response while locked",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New(tc.cfg...))
			app.Post("/", func(c fiber.Ctx) error { return c.SendString("ok") })

			resp, body := idempotencyTestPost(t, app, "/", tc.key)
			want := tc.status
			if want == 0 {
				want = fiber.StatusInternalServerError
			}
			require.Equal(t, want, resp.StatusCode)
			require.Contains(t, body, tc.contains)
		})
	}
}

// withLines adds header lines to a request as they are spelled, empty ones included, which Header.Add would
// canonicalize.
func withLines(lines [][2]string) apptest.Option {
	return func(req *http.Request) {
		for _, line := range lines {
			req.Header[line[0]] = append(req.Header[line[0]], line[1])
		}
	}
}

// Test_New_KeyHeaders pins how the key is read: Idempotency-Key, quoted or bare, falls back on
// X-Idempotency-Key, and a value that cannot be read as one key is refused with 400 rather than passed on
// without idempotency.
func Test_New_KeyHeaders(t *testing.T) {
	t.Parallel()
	const legacy, otherKey = "X-Idempotency-Key", "11111111-1111-1111-1111-111111111111"
	std, quoted := fiber.HeaderIdempotencyKey, `"`+validKey+`"`
	for _, tc := range []struct {
		app    fiber.Config
		name   string
		stored string // the key the response is stored under, none when empty
		lines  [][2]string
		cfg    Config
		status int
	}{
		{name: "standard quoted", lines: [][2]string{{std, quoted}}, status: fiber.StatusOK, stored: validKey},
		{name: "standard bare", lines: [][2]string{{std, validKey}}, status: fiber.StatusOK, stored: validKey},
		{name: "legacy bare", lines: [][2]string{{legacy, validKey}}, status: fiber.StatusOK, stored: validKey},
		{name: "legacy quoted", lines: [][2]string{{legacy, quoted}}, status: fiber.StatusOK, stored: validKey},
		{name: "both, one quoted", lines: [][2]string{{std, quoted}, {legacy, validKey}}, status: fiber.StatusOK, stored: validKey},
		{name: "both differ", lines: [][2]string{{std, validKey}, {legacy, otherKey}}, status: fiber.StatusBadRequest},
		{name: "standard twice", lines: [][2]string{{std, validKey}, {std, validKey}}, status: fiber.StatusBadRequest},
		{name: "empty then value", lines: [][2]string{{std, ""}, {std, validKey}}, status: fiber.StatusBadRequest},
		{name: "only empty", lines: [][2]string{{std, ""}}, status: fiber.StatusOK},
		{name: "parameters", lines: [][2]string{{std, quoted + `;v=1`}}, status: fiber.StatusOK, stored: validKey},
		{name: "unterminated", lines: [][2]string{{std, `"` + validKey}}, status: fiber.StatusBadRequest},
		{name: "legacy unterminated", lines: [][2]string{{legacy, `"` + validKey}}, status: fiber.StatusBadRequest},
		{name: "escaped quote", lines: [][2]string{{std, `"` + validKey[:35] + `\""`}}, status: fiber.StatusOK, stored: validKey[:35] + `"`},
		{name: "explicit legacy header", cfg: Config{KeyHeader: legacy}, lines: [][2]string{{std, validKey}}, status: fiber.StatusOK},
		{name: "ConfigDefault falls back", cfg: ConfigDefault, lines: [][2]string{{legacy, validKey}}, status: fiber.StatusOK, stored: validKey},
		{
			name: "lower case, names kept", app: fiber.Config{DisableHeaderNormalizing: true},
			lines: [][2]string{{"idempotency-key", validKey}}, status: fiber.StatusOK, stored: validKey,
		},
		{name: "immutable", app: fiber.Config{Immutable: true}, lines: [][2]string{{std, quoted}}, status: fiber.StatusOK, stored: validKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := &storagetest.Memory{}
			cfg := tc.cfg
			cfg.Storage, cfg.Lock = s, &stubLock{}
			app := fiber.New(tc.app)
			app.Use(New(cfg))
			calls := 0
			app.Post("/", func(c fiber.Ctx) error { calls++; return c.SendString("ok") })

			resp := apptest.Do(t, app, apptest.Req(fiber.MethodPost, "/", withLines(tc.lines)))
			require.Equal(t, tc.status, resp.StatusCode, apptest.Body(t, resp))
			if tc.stored == "" {
				require.Empty(t, s.Keys())
				return
			}
			require.Equal(t, []string{storagePrefix + tc.stored}, s.Keys())
			apptest.ExpectBody(t, app, apptest.Req(fiber.MethodPost, "/", withLines(tc.lines)), fiber.StatusOK, "ok")
			require.Equal(t, 1, calls, "the second request is a replay")
		})
	}
}

// Test_New_RepeatedKeyHeader pins the answer to a key header repeated on several lines: 400, naming the header
// and what is wrong with it, without the key.
func Test_New_RepeatedKeyHeader(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}}))
	app.Post("/", func(c fiber.Ctx) error { return c.SendString("ok") })

	lines := [][2]string{{fiber.HeaderIdempotencyKey, validKey}, {fiber.HeaderIdempotencyKey, validKey}}
	apptest.ExpectBody(t, app, apptest.Req(fiber.MethodPost, "/", withLines(lines)), fiber.StatusBadRequest,
		"invalid idempotency key: Idempotency-Key is repeated")
}

// Test_New_EmptyQuotedKey pins that a quoted value carrying an empty key, "", is refused with 400 whatever
// KeyHeaderValidate accepts, on either header: an empty key cannot tell one request from another, so every
// client sending it would share one stored response. An empty header still carries no key.
func Test_New_EmptyQuotedKey(t *testing.T) {
	t.Parallel()
	const legacy = "X-Idempotency-Key"
	std, empty := fiber.HeaderIdempotencyKey, "invalid idempotency key: Idempotency-Key is empty"
	for _, tc := range []struct {
		name  string
		body  string
		lines [][2]string
	}{
		{name: "standard", lines: [][2]string{{std, `""`}}, body: empty},
		{name: "parameters", lines: [][2]string{{std, `"";a=1`}}, body: empty},
		{name: "legacy", lines: [][2]string{{legacy, `""`}}, body: "invalid idempotency key: X-Idempotency-Key is empty"},
		{name: "standard beside a key", lines: [][2]string{{std, `""`}, {legacy, validKey}}, body: empty},
		{name: "legacy beside a key", lines: [][2]string{{std, validKey}, {legacy, `""`}}, body: "invalid idempotency key: X-Idempotency-Key is empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := &storagetest.Memory{}
			app := fiber.New()
			app.Use(New(Config{Storage: s, Lock: &stubLock{}, KeyHeaderValidate: func(k string) error {
				t.Errorf("KeyHeaderValidate was handed %q", k)
				return nil
			}}))
			app.Post("/", func(fiber.Ctx) error { t.Error("the handler ran"); return nil })

			apptest.ExpectBody(t, app, apptest.Req(fiber.MethodPost, "/", withLines(tc.lines)), fiber.StatusBadRequest, tc.body)
			require.Empty(t, s.Keys())
		})
	}
}

// Test_New_KeyInTrailer pins that a key sent in the trailer section is not read: the draft defines a header,
// and the router drops a request's trailer section before any handler runs, so the request goes through
// without idempotency, as it did before.
func Test_New_KeyInTrailer(t *testing.T) {
	t.Parallel()
	s := &storagetest.Memory{}
	app := fiber.New()
	app.Use(New(Config{Storage: s, Lock: &stubLock{}}))
	app.Post("/", func(c fiber.Ctx) error { return c.SendString("ok") })

	conn := apptest.Dial(t, apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true}))
	_, err := conn.Write([]byte("POST / HTTP/1.1\r\nHost: app.example\r\nTransfer-Encoding: chunked\r\nTrailer: Idempotency-Key\r\n" +
		"Connection: close\r\n\r\n2\r\nok\r\n0\r\nIdempotency-Key: " + validKey + "\r\n\r\n"))
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "ok", apptest.Body(t, resp))
	require.Empty(t, s.Keys())
}

// Test_New_KeyHeaderValidateStatus pins the status a refused key gets: a validator's error wrapping
// ErrInvalidIdempotencyKey answers 400, a *fiber.Error keeps its own status and a plain error stays a 500.
func Test_New_KeyHeaderValidateStatus(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err    error
		name   string
		body   string
		status int
	}{
		{name: "plain error", err: errors.New("nope"), status: fiber.StatusInternalServerError, body: "nope"},
		{name: "fiber error", err: fiber.NewError(fiber.StatusUnprocessableEntity, "custom"), status: fiber.StatusUnprocessableEntity, body: "custom"},
		{name: "wrapped sentinel", err: fmt.Errorf("%w: custom", ErrInvalidIdempotencyKey), status: fiber.StatusBadRequest, body: "invalid idempotency key: custom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}, KeyHeaderValidate: func(string) error { return tc.err }}))
			app.Post("/", func(c fiber.Ctx) error { return c.SendString("ok") })

			resp, body := idempotencyTestPost(t, app, "/", validKey)
			require.Equal(t, tc.status, resp.StatusCode)
			require.Equal(t, tc.body, body)
		})
	}
}

// Test_New_StoreRetrieve_FilterHeaders pins the keep-header filter: a replay carries only the headers
// KeepResponseHeaders names. Configured names match response header names ASCII case-insensitively
// (fasthttp reports canonical case like "Foo"), and the name list is snapshotted at New() time, so
// mutating the caller's slice afterwards cannot change an already-built handler.
func Test_New_StoreRetrieve_FilterHeaders(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		keep   []string
		mutate bool // the slice names "Bar" instead once New has returned
	}{
		{name: "exact name", keep: []string{"Foo"}},
		{name: "case insensitive snapshot", keep: []string{"fOO"}, mutate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			s := &storagetest.Memory{}
			app.Use(New(Config{Storage: s, Lock: &stubLock{}, KeepResponseHeaders: tc.keep}))
			if tc.mutate {
				tc.keep[0] = "Bar"
			}

			var count int
			app.Post("/", func(c fiber.Ctx) error {
				count++
				c.Set("Foo", "foo")
				c.Set("Bar", "bar")
				return c.SendString(fmt.Sprintf("resp%d", count))
			})

			resp, body := idempotencyTestPost(t, app, "/", validKey)
			require.Equal(t, "resp1", body)
			require.Equal(t, "foo", resp.Header.Get("Foo"))
			require.Equal(t, "bar", resp.Header.Get("Bar"))

			resp2, body2 := idempotencyTestPost(t, app, "/", validKey)
			require.Equal(t, "resp1", body2)
			require.Equal(t, "foo", resp2.Header.Get("Foo"), "the configured name must match whatever its case")
			require.Empty(t, resp2.Header.Get("Bar"), "mutating the config slice after New must not change filtering")
			require.Equal(t, 1, count)
			require.Len(t, s.Calls(storagetest.OpSet), 1)
		})
	}
}

// Test_New_KeepResponseHeaders_RequiredHeaders pins that a replay carries the headers RFC 9110 requires of the stored
// status or body, whatever KeepResponseHeaders names: a gzip body without Content-Encoding cannot be read.
func Test_New_KeepResponseHeaders_RequiredHeaders(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		headers map[string]string
		name    string
		status  int
	}{
		{name: "encoded body", status: fiber.StatusOK, headers: map[string]string{fiber.HeaderContentEncoding: "gzip"}},
		{name: "206", status: fiber.StatusPartialContent, headers: map[string]string{fiber.HeaderContentRange: "bytes 0-3/9"}},
		{name: "401", status: fiber.StatusUnauthorized, headers: map[string]string{fiber.HeaderWWWAuthenticate: "Bearer"}},
		{name: "405", status: fiber.StatusMethodNotAllowed, headers: map[string]string{fiber.HeaderAllow: "GET"}},
		{name: "407", status: fiber.StatusProxyAuthRequired, headers: map[string]string{fiber.HeaderProxyAuthenticate: "Basic"}},
		{name: "426", status: fiber.StatusUpgradeRequired, headers: map[string]string{fiber.HeaderUpgrade: "foo", fiber.HeaderConnection: "Upgrade"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New(Config{KeepResponseHeaders: []string{fiber.HeaderContentType}}))
			var count int
			app.Post("/", func(c fiber.Ctx) error {
				count++
				c.Set("Bar", "bar")
				for name, value := range tc.headers {
					c.Set(name, value)
				}
				return c.Status(tc.status).SendString("body")
			})

			idempotencyTestPost(t, app, "/", validKey)
			resp, body := idempotencyTestPost(t, app, "/", validKey)
			require.Equal(t, 1, count)
			require.Equal(t, tc.status, resp.StatusCode)
			require.Equal(t, "body", body)
			require.Empty(t, resp.Header.Get("Bar"))
			for name, value := range tc.headers {
				require.Equal(t, value, resp.Header.Get(name), name)
			}
		})
	}
}

// Test_New_StoreRetrieve_HeadersWithCommas pins that a replayed response
// carries each header value exactly as the handler set it, even when the app
// enables EnableSplittingOnParsers, which only concerns request parsing. The
// cookie is kept because the config names it.
func Test_New_StoreRetrieve_HeadersWithCommas(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{EnableSplittingOnParsers: true})
	app.Use(New(Config{
		Storage:             &storagetest.Memory{},
		Lock:                &stubLock{},
		KeepResponseHeaders: []string{fiber.HeaderContentDisposition, fiber.HeaderSetCookie},
	}))

	var count int
	app.Post("/", func(c fiber.Ctx) error {
		count++
		c.Set(fiber.HeaderContentDisposition, `attachment; filename="a,b.txt"`)
		c.Cookie(&fiber.Cookie{
			Name:    "session",
			Value:   "abc",
			Expires: time.Date(2030, time.October, 21, 7, 28, 0, 0, time.UTC),
		})
		return c.SendString(fmt.Sprintf("resp%d", count))
	})

	resp, body := idempotencyTestPost(t, app, "/", validKey)
	require.Equal(t, "resp1", body)

	resp2, body2 := idempotencyTestPost(t, app, "/", validKey)
	require.Equal(t, "resp1", body2)
	require.Equal(t, 1, count)
	require.NotEmpty(t, resp2.Header.Values(fiber.HeaderSetCookie))
	require.Equal(t, resp.Header.Values(fiber.HeaderContentDisposition), resp2.Header.Values(fiber.HeaderContentDisposition))
	require.Equal(t, resp.Header.Values(fiber.HeaderSetCookie), resp2.Header.Values(fiber.HeaderSetCookie))
}

// Test_New_DoesNotReplayCookies pins that a cookie is neither stored nor
// replayed by default: the key identifies a request whoever sends it, so a
// replayed Set-Cookie hands the session of whoever sent the key first to
// whoever sends it next. On another route the key is refused, with no cookie
// either.
func Test_New_DoesNotReplayCookies(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	s := &storagetest.Memory{}
	app.Use(New(Config{Storage: s, Lock: &stubLock{}}))

	var count int
	app.Post("/login", func(c fiber.Ctx) error {
		count++
		c.Cookie(&fiber.Cookie{Name: "sid", Value: "ALICE-SESSION"})
		c.Set(fiber.HeaderSetCookie2, "sid=ALICE-SESSION; Version=1")
		c.Set("X-Request", "alice")
		return c.SendString("welcome alice")
	})
	app.Post("/other", func(c fiber.Ctx) error {
		count++
		return c.SendString("other")
	})

	// the client that caused the miss gets its cookies
	resp, body := idempotencyTestPost(t, app, "/login", validKey)
	require.Equal(t, "welcome alice", body)
	require.Equal(t, []string{"sid=ALICE-SESSION; path=/; SameSite=Lax"}, resp.Header.Values(fiber.HeaderSetCookie))
	require.Equal(t, []string{"sid=ALICE-SESSION; Version=1"}, resp.Header.Values(fiber.HeaderSetCookie2))

	// whoever sends the key next gets the rest of the response, and the
	// handler is not run for them
	resp, body = idempotencyTestPost(t, app, "/login", validKey)
	require.Equal(t, "welcome alice", body)
	require.Equal(t, "alice", resp.Header.Get("X-Request"))
	require.Empty(t, resp.Header.Values(fiber.HeaderSetCookie))
	require.Empty(t, resp.Header.Values(fiber.HeaderSetCookie2))

	// on another route the key is refused, and nothing of the response is sent
	resp, body = idempotencyTestPost(t, app, "/other", validKey)
	require.Equal(t, fiber.StatusUnprocessableEntity, resp.StatusCode)
	require.Equal(t, reusedKeyBody, body)
	require.Empty(t, resp.Header.Get("X-Request"))
	require.Empty(t, resp.Header.Values(fiber.HeaderSetCookie))
	require.Empty(t, resp.Header.Values(fiber.HeaderSetCookie2))
	require.Equal(t, 1, count)

	// and nothing in the storage holds them
	for _, val := range s.Data {
		require.NotContains(t, string(val), "ALICE-SESSION")
	}
}

// Test_New_KeepResponseHeaders_NamedCookies pins that naming a cookie header in
// KeepResponseHeaders stores and replays it, matched case-insensitively, and
// that naming one of the two leaves the other out.
func Test_New_KeepResponseHeaders_NamedCookies(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{
		Storage:             &storagetest.Memory{},
		Lock:                &stubLock{},
		KeepResponseHeaders: []string{"set-cookie", "X-Request"},
	}))

	app.Post("/", func(c fiber.Ctx) error {
		c.Cookie(&fiber.Cookie{Name: "sid", Value: "abc"})
		c.Set(fiber.HeaderSetCookie2, "sid=abc; Version=1")
		c.Set("X-Request", "first")
		c.Set("X-Other", "dropped")
		return c.SendString("ok")
	})

	first, _ := idempotencyTestPost(t, app, "/", validKey)
	replayed, _ := idempotencyTestPost(t, app, "/", validKey)
	require.Equal(t, []string{"sid=abc; path=/; SameSite=Lax"}, first.Header.Values(fiber.HeaderSetCookie))
	require.Equal(t, first.Header.Values(fiber.HeaderSetCookie), replayed.Header.Values(fiber.HeaderSetCookie))
	require.Equal(t, "first", replayed.Header.Get("X-Request"))
	require.Empty(t, replayed.Header.Values(fiber.HeaderSetCookie2))
	require.Empty(t, replayed.Header.Values("X-Other"))
}

// Test_New_ReplayDropsStoredCookies pins that a cookie in an entry the storage
// already holds, written by a version that kept every header or under a
// configuration that named the cookie, is not replayed unless the
// configuration names it now.
func Test_New_ReplayDropsStoredCookies(t *testing.T) {
	t.Parallel()
	stored := func() *storagetest.Memory {
		res := response{
			Headers: map[string][]string{
				fiber.HeaderSetCookie:  {"sid=ALICE-SESSION; path=/"},
				fiber.HeaderSetCookie2: {"sid=ALICE-SESSION; Version=1"},
				"X-Request":            {"alice"},
			},
			Body:       []byte("welcome alice"),
			StatusCode: fiber.StatusOK,
		}
		bs, err := res.MarshalMsg(nil)
		require.NoError(t, err)
		return &storagetest.Memory{Data: map[string][]byte{storagePrefix + validKey: bs}}
	}
	replay := func(keep []string) *http.Response {
		app := fiber.New()
		app.Use(New(Config{Storage: stored(), Lock: &stubLock{}, KeepResponseHeaders: keep}))
		app.Post("/", func(_ fiber.Ctx) error { return errors.New("the handler must not run") })

		resp, body := idempotencyTestPost(t, app, "/", validKey)
		require.Equal(t, "welcome alice", body)
		require.Equal(t, "alice", resp.Header.Get("X-Request"))
		return resp
	}

	for _, keep := range [][]string{nil, {"X-Request"}} {
		resp := replay(keep)
		require.Empty(t, resp.Header.Values(fiber.HeaderSetCookie), keep)
		require.Empty(t, resp.Header.Values(fiber.HeaderSetCookie2), keep)
	}

	resp := replay([]string{"X-Request", fiber.HeaderSetCookie})
	require.Equal(t, []string{"sid=ALICE-SESSION; path=/"}, resp.Header.Values(fiber.HeaderSetCookie))
	require.Empty(t, resp.Header.Values(fiber.HeaderSetCookie2))
}

// Test_New_KeyScope pins that a key is stored, replayed and locked per scope: a
// user who sends the key another user sent runs the handler for their own
// request and gets their own response, cookie included, and the storage holds
// neither the key nor the scope.
func Test_New_KeyScope(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	s := &storagetest.Memory{}
	l := &stubLock{}
	app.Use(New(Config{
		Storage:             s,
		Lock:                l,
		KeepResponseHeaders: []string{fiber.HeaderSetCookie},
		KeyScope:            func(c fiber.Ctx) string { return c.Get("X-User") },
	}))

	var count int
	app.Post("/", func(c fiber.Ctx) error {
		count++
		c.Cookie(&fiber.Cookie{Name: "sid", Value: c.Get("X-User") + "-session"})
		return c.SendString(fmt.Sprintf("%s:%d", c.Get("X-User"), count))
	})

	post := func(user string) (*http.Response, string) {
		return idempotencyTestPost(t, app, "/", validKey, apptest.WithHeaderIf("X-User", user))
	}
	requireReply := func(user, wantBody string, wantCalls int) {
		t.Helper()
		resp, body := post(user)
		require.Equal(t, wantBody, body)
		require.Equal(t, "sid="+user+"-session; path=/; SameSite=Lax", resp.Header.Get(fiber.HeaderSetCookie))
		require.Equal(t, wantCalls, count)
	}

	requireReply("alice", "alice:1", 1)
	requireReply("bob", "bob:2", 2) // the key is Alice's too, the response is not
	requireReply("alice", "alice:1", 2)
	requireReply("bob", "bob:2", 2)
	requireReply("", ":3", 3) // a request without a user is a scope of its own
	requireReply("", ":3", 3)

	require.Len(t, s.Calls(storagetest.OpSet), 3)
	require.Len(t, s.Data, 3)
	// Each entry holds its own user's cookie and nobody else's, under the key
	// the scope and the idempotency key digest to.
	for _, user := range []string{"alice", "bob", ""} {
		val := string(s.Data[scopedKey(user, validKey)])
		require.Contains(t, val, "sid="+user+"-session")
		for _, other := range []string{"alice", "bob"} {
			if other != user {
				require.NotContains(t, val, other+"-session")
			}
		}
	}
	// A replay is answered before the lock, so only the three misses took it,
	// under the same keys, and a key two users share makes neither wait for
	// the other.
	require.Len(t, l.locked, 3)
	for _, key := range l.locked {
		require.Contains(t, s.Data, storagePrefix+key)
	}
}

// Test_New_KeyScope_NotConsulted pins that the scope is asked for only when a
// request carries a valid key.
func Test_New_KeyScope_NotConsulted(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	var asked int
	app.Use(New(Config{
		Storage:  &storagetest.Memory{},
		Lock:     &stubLock{},
		KeyScope: func(fiber.Ctx) string { asked++; return "user" },
	}))
	app.Post("/", func(c fiber.Ctx) error { return c.SendString("ok") })

	idempotencyTestPost(t, app, "/", "")
	require.Zero(t, asked, "no key")

	resp, _ := idempotencyTestPost(t, app, "/", "bad")
	require.Equal(t, fiber.StatusBadRequest, resp.StatusCode)
	require.Zero(t, asked, "invalid key")

	idempotencyTestPost(t, app, "/", validKey)
	require.Equal(t, 1, asked)
}

// Test_scopedKey pins that a scope and a key give one storage key, of one
// length, that no other pair gives, however their bytes run together.
func Test_scopedKey(t *testing.T) {
	t.Parallel()
	first := scopedKey("alice", validKey)
	require.Equal(t, first, scopedKey("alice", validKey))
	require.Len(t, scopedKey("", ""), len(storagePrefix)+64)
	require.Len(t, scopedKey(strings.Repeat("s", 1000), strings.Repeat("k", 1000)), len(storagePrefix)+64)
	require.NotEqual(t, storagePrefix+validKey, scopedKey("", validKey))

	seen := make(map[string][2]string)
	for _, pair := range [][2]string{
		{"", ""},
		{"", "abc"},
		{"a", "bc"},
		{"ab", "c"},
		{"abc", ""},
		{"1", ":ab"},
		{"1:a", "b"},
		{"3", ":abc"},
		{"3:abc", ""},
		{"0", ":abc"},
		{"10", ":"},
		{"1", "0:"},
		{"alice", validKey},
		{"bob", validKey},
		{"alice" + validKey[:1], validKey[1:]},
	} {
		key := scopedKey(pair[0], pair[1])
		prev, dup := seen[key]
		require.False(t, dup, "%q and %q share a key", pair, prev)
		seen[key] = pair
	}
}

func Test_New_Cache_WhenBodyTooLarge(t *testing.T) {
	t.Parallel()
	bodyLimit := 8
	app := fiber.New(fiber.Config{BodyLimit: bodyLimit})
	s := &storagetest.Memory{}
	var wasPut []bool

	app.Use(func(c fiber.Ctx) error {
		if err := c.Next(); err != nil {
			return err
		}
		wasPut = append(wasPut, WasPutToCache(c))
		return nil
	})
	app.Use(New(Config{Storage: s, Lock: &stubLock{}}))

	var count int
	oversized := strings.Repeat("a", bodyLimit+1)
	app.Post("/", func(c fiber.Ctx) error {
		count++
		return c.SendString(oversized)
	})

	for range 2 {
		resp, body := idempotencyTestPost(t, app, "/", validKey)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		require.Equal(t, oversized, body)
	}

	require.Equal(t, 1, count)
	require.Len(t, s.Calls(storagetest.OpSet), 1)
	require.Len(t, wasPut, 2)
	require.True(t, wasPut[0])
	require.False(t, wasPut[1])
}

func Test_New_HandlerError(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	s := &storagetest.Memory{}
	app.Use(New(Config{Storage: s, Lock: &stubLock{}}))
	app.Post("/", func(_ fiber.Ctx) error { return errors.New("boom") })

	for range 2 {
		resp, body := idempotencyTestPost(t, app, "/", validKey)
		require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
		require.Equal(t, "boom", body)
		require.Empty(t, s.Calls(storagetest.OpSet))
	}
}

func Test_New_UnlockError(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	l := &stubLock{unlockErr: errors.New("u")}
	app.Use(New(Config{Lock: l, Storage: &storagetest.Memory{}}))
	app.Post("/", func(c fiber.Ctx) error { return c.SendString("ok") })

	resp, body := idempotencyTestPost(t, app, "/", validKey)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "ok", body)
}

// Test_New_RoutedThroughTwice pins that a request reaching the middleware again with the key it holds passes
// through instead of waiting on itself, and that the outer pass stores the response.
func Test_New_RoutedThroughTwice(t *testing.T) {
	t.Parallel()
	for name, setup := range map[string]func(app *fiber.App, handler fiber.Handler){
		"RestartRouting": func(app *fiber.App, handler fiber.Handler) {
			app.Use(New())
			app.Post("/v1", func(c fiber.Ctx) error {
				c.Path("/v2")
				return c.RestartRouting()
			})
			app.Post("/v2", handler)
		},
		"one instance matched twice": func(app *fiber.App, handler fiber.Handler) {
			idem := New()
			app.Use(idem)
			app.Use("/v1", idem)
			app.Post("/v1", handler)
		},
		"two instances sharing a lock": func(app *fiber.App, handler fiber.Handler) {
			lock := NewMemoryLock()
			app.Use(New(Config{Lock: lock}))
			app.Use(New(Config{Lock: lock}))
			app.Post("/v1", handler)
		},
		"two instances sharing a lock value that holds a slice": func(app *fiber.App, handler fiber.Handler) {
			lock := sliceLock{Locker: NewMemoryLock(), meta: []int{1}}
			app.Use(New(Config{Lock: lock}))
			app.Use(New(Config{Lock: lock}))
			app.Post("/v1", handler)
		},
		"two instances sharing a lock value with a slice in an interface": func(app *fiber.App, handler fiber.Handler) {
			lock := anyLock{Locker: NewMemoryLock(), meta: []int{1}}
			app.Use(New(Config{Lock: lock}))
			app.Use(New(Config{Lock: lock}))
			app.Post("/v1", handler)
		},
		"another key in between": func(app *fiber.App, handler fiber.Handler) {
			app.Use(New())
			app.Post("/v1", func(c fiber.Ctx) error {
				c.Request().Header.Set(ConfigDefault.KeyHeader, "11111111-1111-1111-1111-111111111111")
				c.Path("/v2")
				return c.RestartRouting()
			})
			app.Post("/v2", func(c fiber.Ctx) error {
				c.Request().Header.Set(ConfigDefault.KeyHeader, validKey)
				c.Path("/v3")
				return c.RestartRouting()
			})
			app.Post("/v3", handler)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			var calls atomic.Int32
			setup(app, func(c fiber.Ctx) error {
				calls.Add(1)
				return c.SendString("ok")
			})
			for range 2 {
				resp, body := idempotencyTestPost(t, app, "/v1", validKey)
				require.Equal(t, fiber.StatusOK, resp.StatusCode)
				require.Equal(t, "ok", body)
			}
			require.Equal(t, int32(1), calls.Load())
		})
	}
}

// Test_New_SecondRegistrationPassesHeldKey pins that a second registration with its own Lock and Storage passes a key
// the first one holds through: it neither reads, locks nor stores it.
func Test_New_SecondRegistrationPassesHeldKey(t *testing.T) {
	t.Parallel()
	inner := &storagetest.Memory{}
	app := fiber.New()
	app.Use(New())
	app.Use(New(Config{Storage: inner}))
	app.Post("/", func(c fiber.Ctx) error { return c.SendString("ok") })

	resp, body := idempotencyTestPost(t, app, "/", validKey)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "ok", body)
	require.Empty(t, inner.Keys())
	require.Empty(t, inner.CallKeys(storagetest.OpGet))
}

type sliceLock struct {
	Locker
	meta []int
}

type anyLock struct {
	Locker
	meta any
}

func Test_MemoryLock_WaiterCap(t *testing.T) {
	t.Parallel()
	l := NewMemoryLock()
	require.NoError(t, l.Lock("a"))
	var wg sync.WaitGroup
	for range maxLockWaiters {
		wg.Go(func() {
			assert.NoError(t, l.Lock("a"))
			assert.NoError(t, l.Unlock("a"))
		})
	}
	counted := func() int {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.keys["a"].locked
	}
	require.Eventually(t, func() bool { return counted() == maxLockWaiters+1 }, 10*time.Second, time.Millisecond)
	require.ErrorIs(t, l.Lock("a"), ErrTooManyWaiters)
	require.NoError(t, l.Lock("b"), "the cap is per key")
	require.NoError(t, l.Unlock("b"))

	require.NoError(t, l.Unlock("a"))
	wg.Wait()
	require.Empty(t, l.keys)

	app := fiber.New()
	app.Use(New(Config{Lock: &stubLock{lockErr: ErrTooManyWaiters}, Storage: &storagetest.Memory{}}))
	app.Post("/", func(c fiber.Ctx) error { return c.SendString("ok") })
	resp, body := idempotencyTestPost(t, app, "/", validKey)
	require.Equal(t, fiber.StatusConflict, resp.StatusCode)
	require.Equal(t, ErrTooManyWaiters.Message, body, "a status the lock chose reads as the lock wrote it")
}

// keyedRequest returns a request for method and target that carries body and the idempotency key validKey.
func keyedRequest(method, target, body string) *http.Request {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set(ConfigDefault.KeyHeader, validKey)
	return req
}

// postAsync sends a POST / carrying body and the key validKey through app from another goroutine and returns
// the channel its response arrives on, for a test that has to send a second request while the first one runs.
func postAsync(t *testing.T, app *fiber.App, body string) <-chan *http.Response {
	t.Helper()
	answered := make(chan *http.Response, 1)
	go func() {
		resp, err := app.Test(keyedRequest(fiber.MethodPost, "/", body), fiber.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		assert.NoError(t, err)
		answered <- resp
	}()
	return answered
}

// blockingHandler is a handler that, on its first call, signals entered and waits for release; it counts
// its calls in calls.
func blockingHandler(entered, release chan struct{}, calls *atomic.Int32) fiber.Handler {
	return func(c fiber.Ctx) error {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return c.SendString("done")
	}
}

// Test_New_ConflictWhileInProgress pins the default answer to a duplicate whose first request still runs:
// 409 at once, as draft -09 asks, and the stored response once the first one is done.
func Test_New_ConflictWhileInProgress(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	app := fiber.New()
	app.Use(New())
	app.Post("/", blockingHandler(entered, release, &calls))

	first := postAsync(t, app, "")
	apptest.Recv(t, entered, 5*time.Second, "the first request reached the handler")
	resp, body := idempotencyTestPost(t, app, "/", validKey)
	require.Equal(t, fiber.StatusConflict, resp.StatusCode)
	require.Equal(t, "a request with this idempotency key is still in progress", body)

	close(release)
	resp = apptest.Recv(t, first, 10*time.Second, "the first request finished")
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "done", apptest.Body(t, resp))
	_, body = idempotencyTestPost(t, app, "/", validKey)
	require.Equal(t, "done", body)
	require.Equal(t, int32(1), calls.Load())
}

// Test_New_MemoryLockWaits pins that MemoryLock keeps the waiting of earlier versions: a duplicate that
// arrives while the first request runs waits for it and gets the stored response.
func Test_New_MemoryLockWaits(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	lock := NewMemoryLock()
	app := fiber.New()
	app.Use(New(Config{Lock: lock}))
	app.Post("/", blockingHandler(entered, release, &calls))

	first := postAsync(t, app, "")
	apptest.Recv(t, entered, 5*time.Second, "the first request reached the handler")
	second := postAsync(t, app, "")
	require.Eventually(t, func() bool {
		lock.mu.Lock()
		defer lock.mu.Unlock()
		held, ok := lock.keys[validKey]
		return ok && held.locked == 2
	}, 5*time.Second, time.Millisecond, "the second request waits for the lock")

	close(release)
	for _, answered := range []<-chan *http.Response{first, second} {
		resp := apptest.Recv(t, answered, 10*time.Second)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		require.Equal(t, "done", apptest.Body(t, resp))
	}
	require.Equal(t, int32(1), calls.Load())
}

// fingerprintBody is a Config.Fingerprint that identifies a request by its body as received, as the docs do.
func fingerprintBody(c fiber.Ctx) []byte { return c.Request().Body() }

// Test_New_Fingerprint pins that, with Fingerprint set, a key is replayed only to the request it was stored
// for: another body, query, path or method gets 422 without running the handler or reading as a replay.
func Test_New_Fingerprint(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, method, target, body string
		status                     int
	}{
		{name: "same request", method: fiber.MethodPost, target: "/", body: "a", status: fiber.StatusOK},
		{name: "other body", method: fiber.MethodPost, target: "/", body: "b", status: fiber.StatusUnprocessableEntity},
		{name: "other query", method: fiber.MethodPost, target: "/?x=1", body: "a", status: fiber.StatusUnprocessableEntity},
		{name: "other path", method: fiber.MethodPost, target: "/other", body: "a", status: fiber.StatusUnprocessableEntity},
		{name: "other method", method: fiber.MethodPut, target: "/", body: "a", status: fiber.StatusUnprocessableEntity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			var fromCache []bool
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				fromCache = append(fromCache, IsFromCache(c))
				return err
			})
			app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}, Fingerprint: fingerprintBody}))
			calls := 0
			handler := func(c fiber.Ctx) error { calls++; return c.SendString(string(c.Body()) + ":" + strconv.Itoa(calls)) }
			app.Post("/", handler)
			app.Post("/other", handler)
			app.Put("/", handler)

			apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/", "a"), fiber.StatusOK, "a:1")
			want := "a:1"
			if tc.status != fiber.StatusOK {
				want = "idempotency key reused with a different request"
			}
			apptest.ExpectBody(t, app, keyedRequest(tc.method, tc.target, tc.body), tc.status, want)
			require.Equal(t, 1, calls)
			require.Equal(t, []bool{false, tc.status == fiber.StatusOK}, fromCache)
		})
	}
}

// Test_New_Fingerprint_StreamedBodyLimit pins that the body a Fingerprint reads is held to BodyLimit. With
// StreamRequestBody the server passes on a body of any size, and fasthttp's Body, the function the docs give,
// reads a stream to its end whatever its size: a request with a key took all it sent into memory.
func Test_New_Fingerprint_StreamedBodyLimit(t *testing.T) {
	t.Parallel()
	const limit = 1024
	for _, tc := range []struct {
		name    string
		size    int
		status  int
		calls   int
		chunked bool
	}{
		{name: "at the limit", size: limit, status: fiber.StatusOK, calls: 1},
		{name: "at the limit, chunked", size: limit, chunked: true, status: fiber.StatusOK, calls: 1},
		{name: "past the limit", size: limit + 1, status: fiber.StatusRequestEntityTooLarge},
		{name: "past the limit, chunked", size: limit + 1, chunked: true, status: fiber.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{StreamRequestBody: true, BodyLimit: limit})
			read := 0 // the bytes the Fingerprint was handed
			app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}, Fingerprint: func(c fiber.Ctx) []byte {
				body := fingerprintBody(c)
				read = len(body)
				return body
			}}))
			calls := 0
			app.Post("/", func(c fiber.Ctx) error { calls++; return c.SendString(strconv.Itoa(len(c.Body()))) })

			req := keyedRequest(fiber.MethodPost, "/", strings.Repeat("a", tc.size))
			if tc.chunked {
				req.TransferEncoding = []string{"chunked"}
			}
			resp := apptest.Expect(t, app, req, tc.status)
			require.Equal(t, tc.calls, calls)
			if tc.status != fiber.StatusOK {
				require.Zero(t, read, "the Fingerprint runs only for a body within the limit")
				return
			}
			// The handler finds the body the Fingerprint read.
			require.Equal(t, strconv.Itoa(tc.size), apptest.Body(t, resp))
			require.Equal(t, tc.size, read)
		})
	}
}

// Test_New_Fingerprint_StreamedBodyFails pins that a streamed body that fails to read is refused, instead of being
// fingerprinted, and handed to the handler, as the text of the error fasthttp keeps in its place.
func Test_New_Fingerprint_StreamedBodyFails(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{StreamRequestBody: true})
	app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}, Fingerprint: fingerprintBody}))
	calls := 0
	app.Post("/", func(c fiber.Ctx) error { calls++; return c.Send(c.Body()) })

	conn := apptest.Dial(t, apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true}))
	_, err := conn.Write([]byte("POST / HTTP/1.1\r\nHost: app.example\r\nIdempotency-Key: " + validKey + "\r\n" +
		"Transfer-Encoding: chunked\r\nConnection: close\r\n\r\nzz\r\n"))
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, fiber.StatusBadRequest, resp.StatusCode)
	require.Zero(t, calls)
}

// Test_New_Fingerprint_StreamFailsWithAStatus pins that a body stream that fails with a *fiber.Error, as one a
// middleware in front sets may, is refused with that error's status rather than 400, and one that stalls with 408.
func Test_New_Fingerprint_StreamFailsWithAStatus(t *testing.T) {
	t.Parallel()
	for status, fails := range map[int]error{
		fiber.StatusRequestHeaderFieldsTooLarge: fiber.ErrRequestHeaderFieldsTooLarge, fiber.StatusRequestTimeout: os.ErrDeadlineExceeded,
	} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Request().SetBodyStream(iotest.ErrReader(fails), -1)
				return c.Next()
			})
			app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}, Fingerprint: fingerprintBody}))
			calls := 0
			app.Post("/", func(c fiber.Ctx) error { calls++; return c.SendString("handler ran") })

			apptest.Expect(t, app, keyedRequest(fiber.MethodPost, "/", "body"), status)
			require.Zero(t, calls)
		})
	}
}

// Test_Idempotency_RetryAfterNothingWasDone pins that no response is stored of a request that was not processed: the retry has to be.
func Test_Idempotency_RetryAfterNothingWasDone(t *testing.T) {
	t.Parallel()
	send := func(status int) fiber.Handler { return func(c fiber.Ctx) error { return c.SendStatus(status) } }
	for name, first := range map[string]fiber.Handler{
		"early data":          send(fiber.StatusTooEarly),
		"misdirected request": send(fiber.StatusMisdirectedRequest),
		// c.Body returns the error of the read as the body, so the handler goes on with it.
		"broken upload": func(c fiber.Ctx) error {
			c.Request().SetBodyStream(iotest.ErrReader(io.ErrUnexpectedEOF), 100)
			return c.SendString(fmt.Sprint("read ", len(c.Body())))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			app := fiber.New()
			app.Use(New())
			app.Post("/", func(c fiber.Ctx) error {
				if calls.Add(1) == 1 {
					return first(c)
				}
				return c.SendString("done")
			})
			apptest.Do(t, app, keyedRequest(fiber.MethodPost, "/", "body"))
			apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/", "body"), fiber.StatusOK, "done")
		})
	}
}

// Test_New_Fingerprint_StoredEntries pins how a fingerprint meets an entry stored without one, by an earlier
// version or an instance without Fingerprint, and a stored one meets a config without it: both replay.
func Test_New_Fingerprint_StoredEntries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		fingerprint func(fiber.Ctx) []byte
		name        string
		stored      []byte // the digest stored with the entry
	}{
		{name: "entry without digest", fingerprint: fingerprintBody},
		{name: "config without fingerprint", stored: bytes.Repeat([]byte{1}, 32)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bs, err := (&response{Body: []byte("stored"), StatusCode: fiber.StatusCreated, Fingerprint: tc.stored}).MarshalMsg(nil)
			require.NoError(t, err)
			app := fiber.New()
			app.Use(New(Config{
				Storage:     &storagetest.Memory{Data: map[string][]byte{storagePrefix + validKey: bs}},
				Lock:        &stubLock{},
				Fingerprint: tc.fingerprint,
			}))
			app.Post("/", func(fiber.Ctx) error { return errors.New("the handler must not run") })

			apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/", "a"), fiber.StatusCreated, "stored")
		})
	}
}

// Test_New_EntriesStoredByEarlierVersions pins which responses an earlier version stored are replayed after
// the upgrade: one under the idempotency: prefix, which carries no digest, is; one stored without the prefix
// is not, and neither is one stored for a quoted key, which earlier versions kept with its quotes while the
// key is now read without them.
func Test_New_EntriesStoredByEarlierVersions(t *testing.T) {
	t.Parallel()
	quoted := `"` + validKey + `"`
	for _, tc := range []struct {
		name, entry, header string // the key the entry is stored under and the value the request sends
		replayed            bool
	}{
		{name: "prefixed", entry: storagePrefix + validKey, header: validKey, replayed: true},
		{name: "without prefix", entry: validKey, header: validKey},
		{name: "stored with its quotes", entry: storagePrefix + quoted, header: quoted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bs, err := (&response{Body: []byte("stored"), StatusCode: fiber.StatusCreated}).MarshalMsg(nil)
			require.NoError(t, err)
			store := &storagetest.Memory{Data: map[string][]byte{tc.entry: bs}}
			app := fiber.New()
			app.Use(New(Config{Storage: store, Lock: &stubLock{}}))
			app.Post("/", func(c fiber.Ctx) error { return c.SendString("ran") })

			req := apptest.Req(fiber.MethodPost, "/", apptest.WithHeader(legacyKeyHeader, tc.header))
			if tc.replayed {
				apptest.ExpectBody(t, app, req, fiber.StatusCreated, "stored")
				return
			}
			apptest.ExpectBody(t, app, req, fiber.StatusOK, "ran")
		})
	}
}

// Test_New_Fingerprint_Waiter pins that a duplicate with another body that waited behind the first request,
// as MemoryLock lets it, is refused with 422 once the first one is stored.
func Test_New_Fingerprint_Waiter(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	lock := NewMemoryLock()
	app := fiber.New()
	app.Use(New(Config{Lock: lock, Fingerprint: fingerprintBody}))
	app.Post("/", blockingHandler(entered, release, &calls))

	first := postAsync(t, app, "a")
	apptest.Recv(t, entered, 5*time.Second, "the first request reached the handler")
	second := postAsync(t, app, "b")
	require.Eventually(t, func() bool {
		lock.mu.Lock()
		defer lock.mu.Unlock()
		held, ok := lock.keys[validKey]
		return ok && held.locked == 2
	}, 5*time.Second, time.Millisecond, "the second request waits for the lock")

	close(release)
	resp := apptest.Recv(t, first, 10*time.Second)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "done", apptest.Body(t, resp))
	resp = apptest.Recv(t, second, 10*time.Second)
	require.Equal(t, fiber.StatusUnprocessableEntity, resp.StatusCode)
	require.Equal(t, "idempotency key reused with a different request", apptest.Body(t, resp))
	require.Equal(t, int32(1), calls.Load())
}

// Test_New_Fingerprint_NotStored pins that a digest of the payload is stored with the response, never the
// payload itself.
func Test_New_Fingerprint_NotStored(t *testing.T) {
	t.Parallel()
	s := &storagetest.Memory{}
	app := fiber.New()
	app.Use(New(Config{Storage: s, Lock: &stubLock{}, Fingerprint: fingerprintBody}))
	app.Post("/", func(c fiber.Ctx) error { return c.SendString("ok") })

	apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/", "secret-payload"), fiber.StatusOK, "ok")
	require.Len(t, s.Data, 1)
	require.NotContains(t, string(s.Data[storagePrefix+validKey]), "secret-payload")
	var res response
	_, err := res.UnmarshalMsg(s.Data[storagePrefix+validKey])
	require.NoError(t, err)
	require.Len(t, res.Fingerprint, 32)
}

// Test_New_Fingerprint_HandlerRewritesBody pins that the digest is taken before the handler runs, so a
// handler that rewrites the request body does not turn the honest retry into a 422.
func Test_New_Fingerprint_HandlerRewritesBody(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}, Fingerprint: fingerprintBody}))
	calls := 0
	app.Post("/", func(c fiber.Ctx) error {
		calls++
		c.Request().SetBodyString("changed")
		return c.SendString("ok")
	})

	for range 2 {
		apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/", "a"), fiber.StatusOK, "ok")
	}
	require.Equal(t, 1, calls)
}

// Test_New_RequireKey pins that, with RequireKey set, a request the middleware applies to that carries no key
// is refused with 400, as the draft asks of an operation documented to require the header.
func Test_New_RequireKey(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}, RequireKey: true}))
	calls := 0
	handler := func(c fiber.Ctx) error { calls++; return c.SendString("ok") }
	app.Get("/", handler)
	app.Post("/", handler)

	apptest.ExpectBody(t, app, apptest.Req(fiber.MethodPost, "/"), fiber.StatusBadRequest, "missing idempotency key")
	empty := apptest.Req(fiber.MethodPost, "/", withLines([][2]string{{fiber.HeaderIdempotencyKey, ""}}))
	apptest.ExpectBody(t, app, empty, fiber.StatusBadRequest, "missing idempotency key")
	require.Zero(t, calls)
	apptest.ExpectBody(t, app, "/", fiber.StatusOK, "ok") // Next skips a safe method
	apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/", ""), fiber.StatusOK, "ok")
	require.Equal(t, 2, calls)
}

// Test_New_RequireKey_RefusedRequest pins that RequireKey leaves a request the server refused while reading it
// to that refusal: the Use chain replayed for it gets no 400 of its own.
func Test_New_RequireKey_RefusedRequest(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{BodyLimit: 8})
	var seen []error
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		seen = append(seen, err)
		return err
	})
	app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}, RequireKey: true}))
	app.Post("/", func(c fiber.Ctx) error { return c.SendString("ok") })

	_, err := app.Test(httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader(strings.Repeat("x", 64))))
	require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge)
	require.NotEmpty(t, seen, "the Use chain ran for the refused request")
	for _, err := range seen {
		require.NotErrorIs(t, err, ErrMissingIdempotencyKey)
	}
}

// A handler registered with Use runs for a request the server refused, which here ends at the middleware: nothing has
// checked its key.
func Test_New_RefusedRequestReachesNoUseHandler(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		key        string
		requireKey bool
		runs       bool
	}{
		"key":                         {key: validKey},
		"invalid key":                 {key: "short"},
		"no key where it is required": {requireKey: true},
		"no key":                      {runs: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{BodyLimit: 8})
			ran := false
			app.Use(New(Config{RequireKey: tc.requireKey}), func(c fiber.Ctx) error {
				ran = true
				return c.SendString("done")
			})
			req := apptest.Req(fiber.MethodPost, "/", apptest.WithHeaderIf(ConfigDefault.KeyHeader, tc.key))
			req.Body, req.ContentLength = io.NopCloser(strings.NewReader(strings.Repeat("x", 64))), 64
			_, err := app.Test(req)
			require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge)
			require.Equal(t, tc.runs, ran)
		})
	}
}

// Test_New_ReplayHeader pins that ReplayHeader marks a replay, and only a replay, so a client can tell the
// stored response from a first answer, which goes out as the handler wrote it.
func Test_New_ReplayHeader(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, header, set string // set: the value the handler writes to the header, none when empty
		first, replay     []string
	}{
		{name: "marked", header: "Idempotent-Replayed", replay: []string{"true"}},
		{name: "handler sets it", header: "Idempotent-Replayed", set: "false", first: []string{"false"}, replay: []string{"true"}},
		{name: "off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}, ReplayHeader: tc.header}))
			app.Post("/", func(c fiber.Ctx) error {
				if tc.set != "" {
					c.Set("Idempotent-Replayed", tc.set)
				}
				return c.SendString("ok")
			})

			first := apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/", ""), fiber.StatusOK, "ok")
			require.Equal(t, tc.first, first.Header.Values("Idempotent-Replayed"))
			replay := apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/", ""), fiber.StatusOK, "ok")
			require.Equal(t, tc.replay, replay.Header.Values("Idempotent-Replayed"))
		})
	}
}

// Test_New_MaxEntries pins that MaxEntries bounds the default storage: storing a response beyond it drops the
// oldest, whose retry runs the handler again, while the newer one still replays.
func Test_New_MaxEntries(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{MaxEntries: 1}))
	calls := 0
	app.Post("/", func(c fiber.Ctx) error { calls++; return c.SendString(strconv.Itoa(calls)) })

	const otherKey = "11111111-1111-1111-1111-111111111111"
	for _, step := range []struct{ key, want string }{{validKey, "1"}, {otherKey, "2"}, {otherKey, "2"}, {validKey, "3"}, {validKey, "3"}} {
		_, body := idempotencyTestPost(t, app, "/", step.key)
		require.Equal(t, step.want, body)
	}
}

// Test_New_MaxEntries_Panics pins that a MaxEntries that cannot bound anything stops the app at start: one
// below zero, or one set with a Storage of the app's own, which MaxEntries does not reach.
func Test_New_MaxEntries_Panics(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, want string
		cfg        Config
	}{
		{name: "negative", cfg: Config{MaxEntries: -1}, want: "idempotency: MaxEntries must not be negative"},
		{
			name: "with storage", cfg: Config{MaxEntries: 1, Storage: &storagetest.Memory{}},
			want: "idempotency: MaxEntries bounds the default storage only and cannot be set with Storage",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.PanicsWithValue(t, tc.want, func() { New(tc.cfg) })
		})
	}
}

// Test_New_Fingerprint_EncodedSlash pins that the digest keeps the path as Fiber routes it: /a%2Fb, one
// segment, and /a/b, two, are different requests, so the key stored for one is refused on the other.
func Test_New_Fingerprint_EncodedSlash(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}, Fingerprint: fingerprintBody}))
	app.Post("/:name", func(c fiber.Ctx) error { return c.SendString("one segment") })
	app.Post("/a/b", func(c fiber.Ctx) error { return c.SendString("two segments") })

	apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/a%2Fb", "x"), fiber.StatusOK, "one segment")
	apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/a/b", "x"), fiber.StatusUnprocessableEntity,
		"idempotency key reused with a different request")
}

// Test_New_Fingerprint_EffectiveQuery pins that the digest covers the request as the handler sees it: a query
// argument middleware set before this one, here from a header, tells apart two requests that sent the same query,
// while the honest retry still replays.
func Test_New_Fingerprint_EffectiveQuery(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Request().URI().QueryArgs().Set("tenant", c.Get("X-Tenant"))
		return c.Next()
	})
	app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}, Fingerprint: fingerprintBody}))
	app.Post("/", func(c fiber.Ctx) error { return c.SendString("tenant " + c.Query("tenant")) })
	tenant := func(name string) *http.Request {
		req := keyedRequest(fiber.MethodPost, "/?tenant=", "x")
		req.Header.Set("X-Tenant", name)
		return req
	}

	apptest.ExpectBody(t, app, tenant("a"), fiber.StatusOK, "tenant a")
	apptest.ExpectBody(t, app, tenant("b"), fiber.StatusUnprocessableEntity, "idempotency key reused with a different request")
	apptest.ExpectBody(t, app, tenant("a"), fiber.StatusOK, "tenant a")
}

// Test_New_Fingerprint_QuerySpelling pins that the digest keeps the query as the client spelled it while no
// middleware changed the arguments: /?a=%20b and /?a=+b carry the same argument, but a handler reading
// c.OriginalURL() tells them apart, so the key stored for one is refused on the other.
func Test_New_Fingerprint_QuerySpelling(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}, Fingerprint: fingerprintBody}))
	app.Post("/", func(c fiber.Ctx) error { return c.SendString(c.OriginalURL()) })

	apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/?a=%20b", "x"), fiber.StatusOK, "/?a=%20b")
	apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/?a=+b", "x"), fiber.StatusUnprocessableEntity,
		"idempotency key reused with a different request")
	apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/?a=%20b", "x"), fiber.StatusOK, "/?a=%20b")
}

// Test_New_Fingerprint_Delimiters pins that the parts of the digest cannot run into each other: with
// UnescapePath, a decoded path may hold '?' or NUL, and /a with the body "/b?\x00P" is not /a%3F%00/b with "P".
func Test_New_Fingerprint_Delimiters(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{UnescapePath: true})
	app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}, Fingerprint: fingerprintBody}))
	app.Post("/*", func(c fiber.Ctx) error { return c.SendString("ok") })

	apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/a", "/b?\x00P"), fiber.StatusOK, "ok")
	apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/a%3F%00/b", "P"), fiber.StatusUnprocessableEntity,
		"idempotency key reused with a different request")
}

// Test_New_Fingerprint_UndecodableBody pins why the documented Fingerprint reads the body as received: with a
// Content-Encoding Fiber cannot decode, c.Body() answers 415 and returns the same error text for every body,
// while the raw body leaves the response alone and still tells two requests apart.
func Test_New_Fingerprint_UndecodableBody(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}, Fingerprint: fingerprintBody}))
	app.Post("/", func(c fiber.Ctx) error { return c.SendString("done") })
	encoded := func(body string) *http.Request {
		req := keyedRequest(fiber.MethodPost, "/", body)
		req.Header.Set(fiber.HeaderContentEncoding, "unknown")
		return req
	}

	apptest.ExpectBody(t, app, encoded("a"), fiber.StatusOK, "done")
	apptest.ExpectBody(t, app, encoded("b"), fiber.StatusUnprocessableEntity, "idempotency key reused with a different request")
}

// Test_New_MaxEntries_NegativeDefault pins that New() with no config refuses a negative MaxEntries set on
// ConfigDefault, as it does one passed in a Config.
//
// conventions:ignore parallel: it changes ConfigDefault, which every parallel test that calls New() reads
func Test_New_MaxEntries_NegativeDefault(t *testing.T) {
	saved := ConfigDefault
	t.Cleanup(func() { ConfigDefault = saved })
	ConfigDefault.MaxEntries = -1
	require.PanicsWithValue(t, "idempotency: MaxEntries must not be negative", func() { New() })
}

// Test_New_PanicUnlocksKey pins that a handler that panics releases its key: the next request with it runs
// the handler instead of being refused with 409 for as long as the process lives.
func Test_New_PanicUnlocksKey(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(recoverer.New())
	app.Use(New())
	var calls atomic.Int32
	app.Post("/", func(c fiber.Ctx) error {
		if calls.Add(1) == 1 {
			panic("boom")
		}
		return c.SendString("ok")
	})

	resp, _ := idempotencyTestPost(t, app, "/", validKey)
	require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
	resp, body := idempotencyTestPost(t, app, "/", validKey)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "ok", body)
}

// The lookup before the handler passes the request context cancellation, so a canceled request reaches storage as canceled.
func Test_Idempotency_GetUsesRequestContext(t *testing.T) {
	t.Parallel()
	storage := storagetest.New()
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.SetContext(storagetest.MarkedCanceled("idempotency"))
		return c.Next()
	})
	app.Use(New(Config{Storage: storage}))
	app.Post("/", func(c fiber.Ctx) error { return c.SendString("ok") })

	resp, body := idempotencyTestPost(t, app, "/", validKey)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "ok", body)

	gets := storage.Calls(storagetest.OpGet)
	require.NotEmpty(t, gets)
	for _, call := range gets {
		require.True(t, call.Canceled)
	}
}

// The lookup and the post-handler write use the same Fiber values, so storage
// that partitions keys by a context value reads the response it stored.
func Test_Idempotency_StorageNamespaceMatchesBetweenReadAndWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		prefix string
		local  bool
	}{
		{name: "context value only", prefix: "|"},
		{name: "Fiber local and context value", local: true, prefix: "local-tenant|"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			key := new(int)
			storage := &storagetest.Namespaced{Memory: storagetest.New(), NamespaceKey: key}
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.SetContext(context.WithValue(c.Context(), key, "context-tenant"))
				if tc.local {
					c.Locals(key, "local-tenant")
				}
				return c.Next()
			})
			app.Use(New(Config{Storage: storage}))
			var calls atomic.Int32
			app.Post("/", func(c fiber.Ctx) error {
				calls.Add(1)
				return c.SendString("ok")
			})

			for range 2 {
				resp, body := idempotencyTestPost(t, app, "/", validKey)
				require.Equal(t, fiber.StatusOK, resp.StatusCode)
				require.Equal(t, "ok", body)
			}
			require.Equal(t, int32(1), calls.Load(), "retry was not served from the stored response")

			keys := storage.Keys()
			require.NotEmpty(t, keys)
			for _, stored := range keys {
				require.NotContains(t, stored, "context-tenant")
				require.True(t, strings.HasPrefix(stored, tc.prefix), "stored key %q does not start with %q", stored, tc.prefix)
			}
		})
	}
}

// The response is stored after the handler returns, so a handler's own deferred
// cancel must not reach storage through Ctx.Err().
func Test_Idempotency_Store_After_Handler_Cancel(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())

	var calls int
	app.Post("/", func(c fiber.Ctx) error {
		ctx, cancel := context.WithTimeout(c.Context(), time.Hour)
		defer cancel()
		c.SetContext(ctx)

		calls++
		return c.SendString("response")
	})

	_, body := idempotencyTestPost(t, app, "/", validKey)
	require.Equal(t, "response", body)
	_, body = idempotencyTestPost(t, app, "/", validKey)
	require.Equal(t, "response", body)
	require.Equal(t, 1, calls, "second request was not served from the idempotency cache")
}

// A stream of known length, such as SendFile serves, is still stored and replayed.
func Test_Idempotency_SizedStreamIsReplayed(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())

	var calls int
	app.Post("/", func(c fiber.Ctx) error {
		calls++
		return c.SendStream(strings.NewReader("receipt"), len("receipt"))
	})

	for range 2 {
		resp, body := idempotencyTestPost(t, app, "/", validKey)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		require.Equal(t, "receipt", body)
	}
	require.Equal(t, 1, calls)
}

// A stream the middleware cannot store whole goes out unrecorded, and is read no further than telling takes.
// Recording one without a declared length read it to its end before the response was sent; Body read a sized
// stream to its end and kept a read error as the body, which was stored and replayed.
func Test_Idempotency_StreamIsPassedOnUnrecorded(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		stream   func() io.Reader
		declared int // the length given to SendStream, none when negative
		maxRead  int
	}{
		"undeclared length": {declared: -1, stream: func() io.Reader { return strings.NewReader("receipt") }},
		"fails": {
			declared: 10, maxRead: 4,
			stream: func() io.Reader {
				return io.MultiReader(strings.NewReader("part"), iotest.ErrReader(errors.New("upstream reset")))
			},
		},
		"longer than declared": {
			declared: 10, maxRead: 64 << 10, // short of the whole MiB
			stream: func() io.Reader { return strings.NewReader(strings.Repeat("x", 1<<20)) },
		},
		"too long to store": {
			declared: maxStoredStream + 1,
			stream:   func() io.Reader { return strings.NewReader(strings.Repeat("x", maxStoredStream+1)) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New())

			var calls int
			var read strings.Builder
			app.Post("/", func(c fiber.Ctx) error {
				calls++
				read.Reset()
				if tc.declared < 0 {
					return c.SendStream(io.TeeReader(tc.stream(), &read))
				}
				return c.SendStream(io.TeeReader(tc.stream(), &read), tc.declared)
			})

			for range 2 {
				fctx := &fasthttp.RequestCtx{}
				fctx.Request.Header.SetMethod(fiber.MethodPost)
				fctx.Request.SetRequestURI("/")
				fctx.Request.Header.Set(ConfigDefault.KeyHeader, validKey)
				app.Handler()(fctx)

				require.True(t, fctx.Response.IsBodyStream())
				require.Equal(t, tc.declared, fctx.Response.Header.ContentLength())
				require.LessOrEqual(t, read.Len(), tc.maxRead)
			}
			require.Equal(t, 2, calls)
		})
	}
}

// The response of a net/http handler is stored whatever its size, although the adaptor streams one of that size as long as
// no middleware in front needs all of it.
func Test_Idempotency_LargeNetHTTPResponseIsStored(t *testing.T) {
	t.Parallel()
	body := strings.Repeat("receipt ", 2<<20/8)
	for name, tc := range map[string]struct {
		declared string
		perCall  bool // the handler is adapted for each request
	}{
		"declared length": {declared: strconv.Itoa(len(body))}, "undeclared length": {}, "adapted per request": {perCall: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			app := fiber.New()
			app.Use(New())
			handler := func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				if tc.declared != "" {
					w.Header().Set(fiber.HeaderContentLength, tc.declared)
				}
				_, err := io.WriteString(w, body)
				assert.NoError(t, err)
			}
			if tc.perCall {
				app.Post("/", func(c fiber.Ctx) error { return adaptor.HTTPHandlerFunc(handler)(c) })
			} else {
				app.Post("/", handler)
			}
			for range 2 {
				req := apptest.Req(fiber.MethodPost, "/", apptest.WithHeader(ConfigDefault.KeyHeader, validKey))
				resp := apptest.Expect(t, app, req, fiber.StatusOK)
				require.True(t, body == apptest.Body(t, resp)) //nolint:testifylint // a diff of 2 MB is of no use
			}
			require.Equal(t, int32(1), calls.Load())
		})
	}
}

// A refused request replays the Use chain without its handler; storing what it
// left answered the retry with an empty 413 for the whole Lifetime.
func Test_Idempotency_RefusedRequestIsNotStored(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{BodyLimit: 8})
	s := &storagetest.Memory{}
	app.Use(New(Config{Storage: s, Lock: &stubLock{}}))

	var calls int
	app.Post("/", func(c fiber.Ctx) error {
		calls++
		return c.SendString("ok")
	})

	refused := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader(strings.Repeat("x", 64)))
	refused.Header.Set(ConfigDefault.KeyHeader, validKey)
	_, err := app.Test(refused)
	require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge)
	require.Empty(t, s.Calls(storagetest.OpSet))

	retry := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader("ok"))
	retry.Header.Set(ConfigDefault.KeyHeader, validKey)
	resp := apptest.Do(t, app, retry, fiber.TestConfig{Timeout: 5 * time.Second})
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "ok", apptest.Body(t, resp))
	require.Equal(t, 1, calls)
}

// A dropped or hijacked connection is sent nothing, so the retry reaches the handler instead of an empty 200.
func Test_Idempotency_DroppedRequestIsNotStored(t *testing.T) {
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
			s := storagetest.New()
			app.Use(New(Config{Storage: s, Lock: &stubLock{}}))
			var calls atomic.Int32
			app.Post("/", func(c fiber.Ctx) error {
				if calls.Add(1) == 1 {
					return end(c)
				}
				return c.SendString("done")
			})
			post := func() *http.Request {
				req := httptest.NewRequest(fiber.MethodPost, "/", http.NoBody)
				req.Header.Set(ConfigDefault.KeyHeader, validKey)
				return req
			}

			_, err := app.Test(post())
			require.Error(t, err)
			require.Empty(t, s.Calls(storagetest.OpSet))
			apptest.ExpectBody(t, app, post(), fiber.StatusOK, "done")
		})
	}
}

// What a hijack handler writes after the response is not in it, so a hijack fasthttp did answer is not stored
// either, and nothing is left of a stream that c.End sent: the retry runs the handler again.
func Test_Idempotency_SentResponseIsNotStored(t *testing.T) {
	t.Parallel()
	for name, send := range map[string]fiber.Handler{
		"hijack": func(c fiber.Ctx) error {
			c.Hijack(func(net.Conn) {})
			return c.SendString("sent")
		},
		"ended stream": func(c fiber.Ctx) error { return errors.Join(c.SendStream(strings.NewReader("sent"), 4), c.End()) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, s := fiber.New(), storagetest.New()
			app.Use(New(Config{Storage: s, Lock: &stubLock{}}))
			var calls atomic.Int32
			app.Post("/", func(c fiber.Ctx) error {
				calls.Add(1)
				return send(c)
			})

			for range 2 {
				apptest.ExpectBody(t, app, apptest.Req(fiber.MethodPost, "/", apptest.WithHeader(ConfigDefault.KeyHeader, validKey)),
					fiber.StatusOK, "sent")
			}
			require.Empty(t, s.Calls(storagetest.OpSet))
			require.Equal(t, int32(2), calls.Load())
		})
	}
}

// Test_Idempotency_EndedResponse pins that a retry is given the response that c.End has sent, whatever the handler did after it, and
// also the one that c.End could not send, as the client had left or a timeout had answered. The operation is done either way.
func Test_Idempotency_EndedResponse(t *testing.T) {
	t.Parallel()
	next := func(c fiber.Ctx) error { return c.Next() }
	wait := func(c fiber.Ctx) fiber.Ctx {
		for !c.IsAbandoned() { // the timeout has answered then
			time.Sleep(time.Millisecond)
		}
		return c
	}
	timesOut := timeout.New(next, timeout.Config{Timeout: 100 * time.Millisecond})
	for name, tc := range map[string]struct {
		inFront, handler fiber.Handler
		first            int // the status of the first response, 0 if its client has left
	}{
		"changed after it": {inFront: next, first: fiber.StatusOK, handler: func(c fiber.Ctx) error {
			return errors.Join(c.SendString("paid"), c.End(), c.Status(fiber.StatusTeapot).SendString("late"))
		}},
		"failed after it": {inFront: next, first: fiber.StatusOK, handler: func(c fiber.Ctx) error {
			return errors.Join(c.SendString("paid"), c.End(), errors.New("late"))
		}},
		"changed after a timeout": {inFront: timesOut, first: fiber.StatusOK, handler: func(c fiber.Ctx) error {
			return errors.Join(c.SendString("paid"), c.End(), wait(c).Status(fiber.StatusTeapot).SendString("late"))
		}},
		"failed after a timeout": {inFront: timesOut, first: fiber.StatusOK, handler: func(c fiber.Ctx) error {
			defer wait(c)
			return errors.Join(c.SendString("paid"), c.End(), errors.New("late"))
		}},
		"client has left": {inFront: next, handler: func(c fiber.Ctx) error { return errors.Join(c.SendString("paid"), c.End()) }},
		"timed out": {inFront: timesOut, first: fiber.StatusServiceUnavailable, handler: func(c fiber.Ctx) error {
			return errors.Join(wait(c).SendString("paid"), c.End())
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			stored := make(chan struct{}, 2)
			app := fiber.New()
			app.Use(tc.inFront, func(c fiber.Ctx) error { defer func() { stored <- struct{}{} }(); return c.Next() }, New())
			app.Post("/", func(c fiber.Ctx) error { calls.Add(1); return tc.handler(c) })
			req := apptest.Req(fiber.MethodPost, "/", apptest.WithHeader(ConfigDefault.KeyHeader, validKey))
			if tc.first == 0 {
				server, client := net.Pipe()
				require.NoError(t, client.Close())
				fctx := new(fasthttp.RequestCtx)
				fctx.Init2(server, nil, false)
				fctx.Request.Header.SetMethod(fiber.MethodPost)
				fctx.Request.Header.SetHost(req.Host)
				fctx.Request.SetRequestURI("/")
				fctx.Request.Header.Set(ConfigDefault.KeyHeader, validKey)
				app.Handler()(fctx)
			} else {
				apptest.Expect(t, app, req, tc.first)
			}
			apptest.Recv(t, stored, 5*time.Second)
			apptest.ExpectBody(t, app, req, fiber.StatusOK, "paid")
			require.EqualValues(t, 1, calls.Load())
		})
	}
}

// Test_Idempotency_EndedCookie pins that a retry is given the cookie that c.End has sent, encrypted once, whatever the handler did
// to it after that.
func Test_Idempotency_EndedCookie(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]fiber.Handler{
		"removed": func(c fiber.Ctx) error { c.Response().Header.DelAllCookies(); return nil },
		"changed": func(c fiber.Ctx) error { c.Cookie(&fiber.Cookie{Name: "order", Value: "late"}); return nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			key := encryptcookie.GenerateKey(32)
			app := fiber.New()
			app.Use(encryptcookie.New(encryptcookie.Config{Key: key}), New(Config{KeepResponseHeaders: []string{fiber.HeaderSetCookie}}))
			app.Post("/", func(c fiber.Ctx) error {
				c.Cookie(&fiber.Cookie{Name: "order", Value: "1"})
				return errors.Join(c.SendString("paid"), c.End(), change(c))
			})
			for range 2 {
				req := apptest.Req(fiber.MethodPost, "/", apptest.WithHeader(ConfigDefault.KeyHeader, validKey))
				cookies := apptest.ExpectBody(t, app, req, fiber.StatusOK, "paid").Cookies()
				require.Len(t, cookies, 1)
				value, err := encryptcookie.DecryptCookie("order", cookies[0].Value, key)
				require.NoError(t, err)
				require.Equal(t, "1", value)
			}
		})
	}
}

// Test_Idempotency_ReplaysWhatIsStored pins that a replay does not add what the stored response did not say, a Content-Type,
// and does not announce the trailer fields, which are not stored.
func Test_Idempotency_ReplaysWhatIsStored(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	app.Post("/", func(c fiber.Ctx) error {
		header := &c.Response().Header
		header.SetNoDefaultContentType(true)
		c.Response().SetBodyString("body")
		return header.SetTrailer("X-Sum")
	})
	req := func() *http.Request {
		return apptest.Req(fiber.MethodPost, "/", apptest.WithHeader(ConfigDefault.KeyHeader, validKey))
	}
	require.Contains(t, apptest.ExpectBody(t, app, req(), fiber.StatusOK, "body").Trailer, "X-Sum")
	replayed := apptest.ExpectBody(t, app, req(), fiber.StatusOK, "body")
	require.Empty(t, replayed.Trailer)
	require.Empty(t, replayed.Header.Values(fiber.HeaderContentType))
}

// A handler that timeout.New gave up on may still read the list of the locks its request holds, so the list must not go
// to another request. It holds no lock any more: once another request has the lock, the handler must not pass it.
func Test_Idempotency_TimedOutRequest(t *testing.T) {
	t.Parallel()
	const second = "X-Second"
	resume, entered, leave := make(chan struct{}), make(chan struct{}), make(chan struct{})
	held, resumed := make(chan any, 1), make(chan error, 1)
	idempotent := New()
	app := fiber.New()
	app.Use(idempotent)
	app.Use(timeout.New(func(c fiber.Ctx) error {
		if c.Get(second) != "" {
			return c.Next()
		}
		<-resume
		held <- c.RequestCtx().UserValue(localsKeyHeld)
		err := c.Next()
		resumed <- err
		return err
	}, timeout.Config{Timeout: time.Millisecond, Next: func(c fiber.Ctx) bool { return c.Get(second) != "" }}))
	app.Use(idempotent)
	app.Post("/", func(c fiber.Ctx) error {
		if c.Get(second) != "" {
			close(entered)
			<-leave
		}
		return c.SendStatus(fiber.StatusCreated)
	})
	withKey := apptest.WithHeader(ConfigDefault.KeyHeader, validKey)
	apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/", withKey), fiber.StatusServiceUnavailable)

	status := make(chan int, 1)
	go func() {
		resp, err := app.Test(apptest.Req(fiber.MethodPost, "/", withKey, apptest.WithHeader(second, "1")), fiber.TestConfig{Timeout: 0})
		if err != nil {
			status <- 0
			return
		}
		status <- resp.StatusCode
	}()
	apptest.Recv(t, entered, 10*time.Second)
	close(resume)
	require.NotNil(t, apptest.Recv(t, held, 10*time.Second))
	require.ErrorIs(t, apptest.Recv(t, resumed, 10*time.Second), context.DeadlineExceeded)
	close(leave)
	require.Equal(t, fiber.StatusCreated, apptest.Recv(t, status, 10*time.Second))
}

// The locks are the request's: the middleware on a copy of it must not take them, or what a later request writes to
// the pooled list, for its own.
func Test_Idempotency_CopyCtx(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	app.Post("/", func(c fiber.Ctx) error {
		require.NotNil(t, c.RequestCtx().UserValue(localsKeyHeld))
		k := fiber.CopyCtx(c)
		defer k.Release()
		cc, done := k.Ctx()
		defer done()
		require.Nil(t, cc.RequestCtx().UserValue(localsKeyHeld))
		return nil
	})
	apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/", apptest.WithHeader(ConfigDefault.KeyHeader, validKey)), fiber.StatusOK)
}

// ignoresDeadline returns a config whose lookup succeeds after the deadline too, so that the handler runs on a slow machine.
func ignoresDeadline() Config {
	return Config{Storage: storagetest.New()}
}

// The unfinished response of a handler that was given up on is not stored, also when a middleware in between answers
// its error: the retry runs the handler.
func Test_Idempotency_TimedOutResponseIsNotStored(t *testing.T) {
	t.Parallel()
	answertest.Run(t, &answertest.Case{
		New:    func() fiber.Handler { return New(ignoresDeadline()) },
		Method: fiber.MethodPost,
		Header: []string{ConfigDefault.KeyHeader, validKey},
	})

	const short = 200 * time.Millisecond // the retry has to finish within it on a busy machine
	limit := func(h fiber.Handler, after time.Duration) fiber.Handler {
		return timeout.New(h, timeout.Config{Timeout: after})
	}
	swallow := func(h fiber.Handler) fiber.Handler {
		return func(c fiber.Ctx) error {
			_ = h(c) //nolint:errcheck // the point of the test: the error does not reach the middleware in front
			return nil
		}
	}
	next := func(c fiber.Ctx) error { return c.Next() }
	native := func(h fiber.Handler) fasthttp.RequestHandler {
		return fasthttp.TimeoutWithCodeHandler(func(fctx *fasthttp.RequestCtx) {
			_ = h(fiber.New().AcquireCtx(fctx)) //nolint:errcheck // the handler returns none
		}, short, fiber.ErrServiceUnavailable.Message, fiber.StatusServiceUnavailable)
	}
	for _, tc := range []struct {
		inner func(h fiber.Handler) []any
		name  string
	}{
		{name: "two timeouts behind", inner: func(h fiber.Handler) []any {
			return []any{limit(swallow(limit(h, short)), 30*time.Second)}
		}},
		{name: "fasthttp timeout on the inside", inner: func(h fiber.Handler) []any { return []any{native(h)} }},
		{name: "fasthttp timeout two timeouts behind", inner: func(h fiber.Handler) []any {
			return []any{limit(next, 30*time.Second), native(h)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			release := make(chan struct{})
			defer close(release)
			app := fiber.New()
			app.Use(limit(next, time.Minute), New(ignoresDeadline()), swallow(next))
			handlers := tc.inner(func(c fiber.Ctx) error {
				if calls.Add(1) > 1 {
					return c.SendString("done")
				}
				err := c.SendString("partial secret")
				<-release
				return err
			})
			app.Post("/", handlers[0], handlers[1:]...)

			post := func(status int, body string) {
				req := apptest.Req(fiber.MethodPost, "/", apptest.WithHeader(ConfigDefault.KeyHeader, validKey))
				apptest.ExpectBody(t, app, req, status, body)
			}
			post(fiber.StatusServiceUnavailable, fiber.ErrServiceUnavailable.Message)
			post(fiber.StatusOK, "done")
		})
	}
}

// A fasthttp handler that answers with a timeout response after the timeout in front has answered returns no error, and
// what it started still runs: the response is not stored either.
func Test_Idempotency_FastHTTPTimeoutBehindTimeoutIsNotStored(t *testing.T) {
	t.Parallel()
	returned, answered := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(returned) })
	answer := sync.OnceFunc(func() { close(answered) })
	defer answer()
	var calls atomic.Int32
	inner := New(ignoresDeadline())
	app := fiber.New()
	app.Post("/", timeout.New(func(c fiber.Ctx) error {
		defer finish()
		return inner(c)
	}, timeout.Config{
		Timeout: 10 * time.Millisecond,
		Next:    func(fiber.Ctx) bool { return calls.Load() > 0 },
	}), func(c fiber.Ctx) error {
		if calls.Add(1) > 1 {
			return c.SendString("done")
		}
		// Not before the server has sent the timeout response: fasthttp would write its own into the same field.
		<-answered
		return c.Next()
	}, fasthttp.RequestHandler(func(fctx *fasthttp.RequestCtx) {
		fctx.SetBodyString("partial secret")
		fctx.TimeoutError("late")
	}))

	post := func(body string, status int) {
		req := apptest.Req(fiber.MethodPost, "/", apptest.WithHeader(ConfigDefault.KeyHeader, validKey))
		apptest.ExpectBody(t, app, req, status, body)
	}
	post(fiber.ErrServiceUnavailable.Message, fiber.StatusServiceUnavailable)
	answer()
	apptest.Recv(t, returned, 5*time.Second)
	post("done", fiber.StatusOK)
}

// A fasthttp handler that is done while the timeout in front still answers has its response stored: the retry does not
// run it again.
func Test_Idempotency_FastHTTPHandlerDoneWhileTimeoutAnswers(t *testing.T) {
	t.Parallel()
	answering, returned := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	inner := New(ignoresDeadline())
	app := fiber.New()
	app.Post("/", timeout.New(func(c fiber.Ctx) error {
		if calls.Load() == 0 {
			defer close(returned)
		}
		return inner(c)
	}, timeout.Config{
		Timeout: 10 * time.Millisecond,
		Next:    func(fiber.Ctx) bool { return calls.Load() > 0 },
		OnTimeout: func(c fiber.Ctx) error {
			close(answering)
			<-returned
			return c.SendStatus(fiber.StatusServiceUnavailable)
		},
	}), fasthttp.RequestHandler(func(fctx *fasthttp.RequestCtx) {
		calls.Add(1)
		<-answering
		fctx.SetBodyString("done")
	}))

	req := func() *http.Request {
		return apptest.Req(fiber.MethodPost, "/", apptest.WithHeader(ConfigDefault.KeyHeader, validKey))
	}
	apptest.Expect(t, app, req(), fiber.StatusServiceUnavailable)
	apptest.ExpectBody(t, app, req(), fiber.StatusOK, "done")
	require.Equal(t, int32(1), calls.Load())
}

// With timeout in front, as the docs advise, c.Next returns once the timed-out handler is done: its response is stored,
// and the retry does not run the handler again.
func Test_Idempotency_BehindTimeoutStoresTheResponse(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	release, stored := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	var calls atomic.Int32
	inner := New(ignoresDeadline())
	app.Post("/", timeout.New(func(c fiber.Ctx) error {
		if calls.Load() == 0 {
			defer close(stored)
		}
		return inner(c)
	}, timeout.Config{
		Timeout: 20 * time.Millisecond,
		Next:    func(fiber.Ctx) bool { return calls.Load() > 0 }, // the retry may be slow on a busy machine
	}), func(c fiber.Ctx) error {
		calls.Add(1)
		<-release
		return c.SendString("done")
	})

	req := func() *http.Request {
		return apptest.Req(fiber.MethodPost, "/", apptest.WithHeader(ConfigDefault.KeyHeader, validKey))
	}
	apptest.Expect(t, app, req(), fiber.StatusServiceUnavailable)
	finish()
	apptest.Recv(t, stored, 5*time.Second)
	apptest.ExpectBody(t, app, req(), fiber.StatusOK, "done")
	require.Equal(t, int32(1), calls.Load())
}
