package paginate

import (
	"bufio"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// Test_PageInfoTotal covers the total a handler sets and the number of pages
// it makes with the page's limit.
func Test_PageInfoTotal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		set       *int // nil: SetTotal is not called
		wantTotal *int
		name      string
		limit     int
		wantPages int
	}{
		{name: "unknown", limit: 10},
		{name: "partial last page", set: new(95), wantTotal: new(95), limit: 10, wantPages: 10},
		{name: "full last page", set: new(100), wantTotal: new(100), limit: 10, wantPages: 10},
		{name: "no items is one page", set: new(0), wantTotal: new(0), limit: 10, wantPages: 1},
		{name: "a negative total counts as zero", set: new(-3), wantTotal: new(0), limit: 10, wantPages: 1},
		{name: "a limit below 1 has no pages", set: new(95), wantTotal: new(95), limit: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := &PageInfo{Page: 1, Limit: tc.limit}
			if tc.set != nil {
				p.SetTotal(*tc.set)
			}
			require.Equal(t, tc.wantTotal, p.Total)
			require.Equal(t, tc.wantPages, p.TotalPages())
		})
	}
}

// Test_PageInfoTotalJSON covers the total in the JSON of a PageInfo: a known
// zero is written, an unknown total is left out.
func Test_PageInfoTotalJSON(t *testing.T) {
	t.Parallel()
	p := NewPageInfo(1, 10, 0, nil)
	data, err := json.Marshal(p)
	require.NoError(t, err)
	require.NotContains(t, string(data), `"total"`)

	p.SetTotal(0)
	data, err = json.Marshal(p)
	require.NoError(t, err)
	require.Contains(t, string(data), `"total":0`)
}

// Test_PageInfoLinks covers which links a page has and where they lead, in
// page, offset and cursor mode, with and without a total.
func Test_PageInfoLinks(t *testing.T) {
	t.Parallel()
	const base = "/items"
	page := func(n int) string { return base + "?limit=10&page=" + strconv.Itoa(n) }
	offset := func(n int) string { return base + "?limit=10&offset=" + strconv.Itoa(n) }
	const unknown = -1 // SetTotal is not called
	for _, tc := range []struct {
		name, base string
		want       Links
		pageInfo   PageInfo
		total      int
	}{
		{"first page", base, Links{Next: page(2), Last: page(10)}, PageInfo{Page: 1, Limit: 10}, 95},
		{
			"middle page", base,
			Links{First: page(1), Prev: page(2), Next: page(4), Last: page(10)},
			PageInfo{Page: 3, Limit: 10},
			95,
		},
		{"last page", base, Links{First: page(1), Prev: page(9)}, PageInfo{Page: 10, Limit: 10}, 95},
		{
			"past the last page", base,
			Links{First: page(1), Prev: page(11), Last: page(10)},
			PageInfo{Page: 12, Limit: 10},
			95,
		},
		{"no items", base, Links{}, PageInfo{Page: 1, Limit: 10}, 0},
		{"no total", base, Links{First: page(1), Prev: page(1)}, PageInfo{Page: 2, Limit: 10}, unknown},
		{
			"no total but more", base,
			Links{First: page(1), Prev: page(1), Next: page(3)},
			PageInfo{Page: 2, Limit: 10, HasMore: true},
			unknown,
		},
		{
			"offset", base,
			Links{First: offset(0), Prev: offset(15), Next: offset(35), Last: offset(85)},
			PageInfo{Page: 1, Offset: 25, Limit: 10},
			95,
		},
		{
			"offset on the last page", base,
			Links{First: offset(0), Prev: offset(75)},
			PageInfo{Page: 1, Offset: 85, Limit: 10},
			95,
		},
		{
			"offset without a total", base,
			Links{First: offset(0), Prev: offset(15)},
			PageInfo{Page: 1, Offset: 25, Limit: 10},
			unknown,
		},
		{
			"offset without a total but more", base,
			Links{First: offset(0), Prev: offset(15), Next: offset(35)},
			PageInfo{Page: 1, Offset: 25, Limit: 10, HasMore: true},
			unknown,
		},
		{
			"offset past the last page", base,
			Links{First: offset(0), Prev: offset(90), Last: offset(90)},
			PageInfo{Page: 1, Offset: 100, Limit: 10},
			95,
		},
		{
			"offset whose last page starts at zero", base,
			Links{First: offset(0), Prev: offset(5), Last: offset(0)},
			PageInfo{Page: 1, Offset: 15, Limit: 10},
			3,
		},
		{
			"offset near MaxInt", base,
			Links{
				First: offset(0), Prev: offset(math.MaxInt - 35),
				Next: offset(math.MaxInt - 15), Last: offset(math.MaxInt - 5),
			},
			PageInfo{Page: 1, Offset: math.MaxInt - 25, Limit: 10},
			math.MaxInt,
		},
		{
			"repeated page key", base + "?page=2&page=5",
			Links{First: page(1), Prev: page(1), Next: page(3), Last: page(10)},
			PageInfo{Page: 2, Limit: 10},
			95,
		},
		{
			"cursor request", base + "?cursor=abc&limit=10&filter=x",
			Links{First: base + "?filter=x&limit=10", Next: base + "?cursor=def&filter=x&limit=10"},
			PageInfo{Cursor: "abc", Limit: 10, HasMore: true, NextCursor: "def"},
			unknown,
		},
		{
			"first cursor page", base + "?limit=10",
			Links{Next: base + "?cursor=def&limit=10"},
			PageInfo{Page: 1, Limit: 10, HasMore: true, NextCursor: "def"},
			unknown,
		},
		{
			"cursor request without more", base + "?cursor=abc",
			Links{First: base + "?limit=10"},
			PageInfo{Cursor: "abc", Limit: 10, HasMore: true},
			unknown,
		},
		{"unparsable base URL", "http://[::1", Links{}, PageInfo{Page: 3, Limit: 10}, 95},
		{"limit below 1", base, Links{}, PageInfo{Page: 3}, 95},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.total != unknown {
				tc.pageInfo.SetTotal(tc.total)
			}
			require.Equal(t, tc.want, tc.pageInfo.Links(tc.base))
		})
	}
}

// linkTargets returns the target of each relation in a Link header the
// middleware wrote, whose targets hold no comma.
func linkTargets(t *testing.T, header string) map[string]string {
	t.Helper()
	targets := map[string]string{}
	for value := range strings.SplitSeq(header, ",") {
		target, rel, ok := strings.Cut(value, `>; rel="`)
		require.True(t, ok, value)
		targets[strings.TrimSuffix(rel, `"`)] = strings.TrimPrefix(target, "<")
	}
	return targets
}

// Test_PaginateLinkHeader covers the Link header a handler writes with
// SetLinkHeader, and follows each of its links back through the app.
func Test_PaginateLinkHeader(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	app.Get("/items", func(c fiber.Ctx) error {
		info, ok := FromContext(c)
		if !ok {
			return fiber.ErrBadRequest
		}
		c.Links("/docs", "help")
		info.SetTotal(95)
		info.SetLinkHeader(c)
		info.SetLinkHeader(c)
		return c.SendString(strconv.Itoa(info.Start()))
	})

	resp := apptest.ExpectBody(t, app, "/items?page=3&limit=10", fiber.StatusOK, "20")
	header := resp.Header.Get(fiber.HeaderLink)
	require.Equal(t, `</docs>; rel="help",</items?limit=10&page=1>; rel="first",</items?limit=10&page=2>; rel="prev",`+
		`</items?limit=10&page=4>; rel="next",</items?limit=10&page=10>; rel="last"`, header)
	targets := linkTargets(t, header)
	for rel, start := range map[string]string{"first": "0", "prev": "10", "next": "30", "last": "90"} {
		apptest.ExpectBody(t, app, targets[rel], fiber.StatusOK, start)
	}
}

// Test_PaginateLinkHeaderAuto covers the Link header the middleware writes by
// itself with LinkHeader: only for a successful response, and only once.
func Test_PaginateLinkHeaderAuto(t *testing.T) {
	t.Parallel()
	const firstPage = `</items?limit=10&page=2>; rel="next",</items?limit=10&page=10>; rel="last"`
	totalHandler := func(h func(c fiber.Ctx, info *PageInfo) error) fiber.Handler {
		return func(c fiber.Ctx) error {
			info, ok := FromContext(c)
			if !ok {
				return fiber.ErrBadRequest
			}
			info.SetTotal(95)
			return h(c, info)
		}
	}
	const absolute = `<https://api.example.com/items?limit=10&page=2>; rel="next",` +
		`<https://api.example.com/items?limit=10&page=10>; rel="last"`
	ok := totalHandler(func(c fiber.Ctx, _ *PageInfo) error { return c.SendString("ok") })
	conflict := totalHandler(func(fiber.Ctx, *PageInfo) error { return fiber.ErrConflict })
	notFound := totalHandler(func(c fiber.Ctx, _ *PageInfo) error { return c.SendStatus(fiber.StatusNotFound) })
	linked := totalHandler(func(c fiber.Ctx, info *PageInfo) error {
		info.SetLinkHeader(c)
		return c.SendString("ok")
	})
	absoluteBase := Config{LinkPrefix: func(fiber.Ctx) string { return "https://api.example.com" }}
	for _, tc := range []struct {
		handler    fiber.Handler
		name, link string
		cfg        Config
		status     int
	}{
		{ok, "success", firstPage, Config{}, fiber.StatusOK},
		{conflict, "error", "", Config{}, fiber.StatusConflict},
		{notFound, "not found", "", Config{}, fiber.StatusNotFound},
		{linked, "handler writes the header too", firstPage, Config{}, fiber.StatusOK},
		{func(c fiber.Ctx) error { return c.SendString("ok") }, "no total", "", Config{}, fiber.StatusOK},
		{ok, "absolute links", absolute, absoluteBase, fiber.StatusOK},
		{ok, "skipped", "", Config{Next: func(fiber.Ctx) bool { return true }}, fiber.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.cfg.LinkHeader = true
			app := fiber.New()
			app.Use(New(tc.cfg))
			app.Get("/items", tc.handler)
			resp := apptest.Expect(t, app, "/items", tc.status)
			require.Equal(t, tc.link, resp.Header.Get(fiber.HeaderLink))
		})
	}
}

// Test_PaginateLinkHeaderAutoRestartRouting covers a request that restarts
// routing: the middleware runs again, and only the run whose PageInfo the last
// handler saw writes links, not the first run, whose PageInfo the handler that
// restarted routing gave a total of its own.
func Test_PaginateLinkHeaderAutoRestartRouting(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{LinkHeader: true}))
	app.Get("/old", func(c fiber.Ctx) error {
		info, ok := FromContext(c)
		if !ok {
			return fiber.ErrBadRequest
		}
		info.SetTotal(500)
		c.Path("/items")
		return c.RestartRouting()
	})
	app.Get("/items", func(c fiber.Ctx) error {
		info, ok := FromContext(c)
		if !ok {
			return fiber.ErrBadRequest
		}
		info.SetTotal(95)
		return c.SendString("items")
	})

	resp := apptest.ExpectBody(t, app, "/old", fiber.StatusOK, "items")
	const want = `</old?limit=10&page=2>; rel="next",</old?limit=10&page=10>; rel="last"`
	require.Equal(t, want, resp.Header.Get(fiber.HeaderLink))
}

// Test_PaginateLinkHeaderAutoEnd covers a handler that sends its response
// itself with c.End(): the Link header written after it does not break it.
func Test_PaginateLinkHeaderAutoEnd(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{LinkHeader: true}))
	app.Get("/items", func(c fiber.Ctx) error {
		info, ok := FromContext(c)
		if !ok {
			return fiber.ErrBadRequest
		}
		info.SetTotal(95)
		if err := c.SendString("ended"); err != nil {
			return err
		}
		return c.End()
	})

	resp := apptest.ExpectBody(t, app, "/items", fiber.StatusOK, "ended")
	require.Empty(t, resp.Header.Get(fiber.HeaderLink))
}

// Test_PaginateCursorLinksBothWays pages ids 1 to 30 by 10, forward and back,
// following the next and prev links of the Link header through the app.
func Test_PaginateCursorLinksBothWays(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{LinkHeader: true, PreviousCursorKey: "before"}))
	app.Get("/items", func(c fiber.Ctx) error {
		info, ok := FromContext(c)
		if !ok {
			return fiber.ErrBadRequest
		}
		first, last := 1, 10
		if id, ok := info.CursorValues()["id"].(float64); ok {
			if info.Backward {
				last = int(id) - 1
				first = max(last-9, 1)
			} else {
				first = int(id) + 1
				last = min(first+9, 30)
			}
		}
		if first > 1 {
			if err := info.SetPreviousCursor(map[string]any{"id": first}); err != nil {
				return err
			}
		}
		if last < 30 {
			if err := info.SetNextCursor(map[string]any{"id": last}); err != nil {
				return err
			}
		}
		return c.SendString(strconv.Itoa(first) + "-" + strconv.Itoa(last))
	})

	resp := apptest.ExpectBody(t, app, "/items", fiber.StatusOK, "1-10")
	links := linkTargets(t, resp.Header.Get(fiber.HeaderLink))
	require.Equal(t, []string{"next"}, slices.Sorted(maps.Keys(links)))
	for _, step := range []struct {
		follow, body string
		rels         []string
	}{
		{"next", "11-20", []string{"first", "next", "prev"}},
		{"next", "21-30", []string{"first", "prev"}},
		{"prev", "11-20", []string{"first", "next", "prev"}},
		{"prev", "1-10", []string{"first", "next"}},
		{"next", "11-20", []string{"first", "next", "prev"}},
	} {
		target := links[step.follow]
		resp = apptest.ExpectBody(t, app, target, fiber.StatusOK, step.body)
		links = linkTargets(t, resp.Header.Get(fiber.HeaderLink))
		require.Equal(t, step.rels, slices.Sorted(maps.Keys(links)), target)
	}
}

// rawRequest sends a GET request with a target app.Test cannot send, as
// fasthttp reads it off a connection, and returns a copy of the response.
func rawRequest(t *testing.T, app *fiber.App, target string) *fasthttp.Response {
	t.Helper()
	var ctx fasthttp.RequestCtx
	raw := "GET " + target + " HTTP/1.1\r\nHost: good.example\r\n\r\n"
	require.NoError(t, ctx.Request.Read(bufio.NewReader(strings.NewReader(raw))))
	app.Handler()(&ctx)
	resp := &fasthttp.Response{}
	ctx.Response.CopyTo(resp)
	return resp
}

// Test_PaginateLinkHeaderRequestTarget covers request targets that do not
// read as the path they name: an absolute-form target, a path that starts with
// two slashes, which reads as an authority, and one url.Parse refuses. Every
// link must lead to the path the request named, on this origin unless
// LinkPrefix names another, and RequestLinks must give the same links.
func Test_PaginateLinkHeaderRequestTarget(t *testing.T) {
	t.Parallel()
	links := func(path string) string {
		return "<" + path + `?limit=10&page=1>; rel="first",<` + path + `?limit=10&page=1>; rel="prev",<` +
			path + `?limit=10&page=3>; rel="next",<` + path + `?limit=10&page=10>; rel="last"`
	}
	prefix := func(s string) Config { return Config{LinkPrefix: func(fiber.Ctx) string { return s }} }
	for _, tc := range []struct {
		name, target, path string
		cfg                Config
	}{
		{"origin form", "/items?page=2", "/items", Config{}},
		{"path that starts with two slashes", "//evil.example/items?page=2", "/.//evil.example/items", Config{}},
		{"absolute form", "http://evil.example/items?page=2", "/items", Config{}},
		{"absolute form without a path", "http://evil.example?page=2", "/", Config{}},
		{"percent sign that starts no escape", "/files/a%?page=2", "/files/a%25", Config{}},
		// A browser reads a backslash in an http URL as a slash, so /\evil.example would lead to that host.
		{"backslash after the first slash", "/\\evil.example/items?page=2", "/%5Cevil.example/items", Config{}},
		{"characters no path may hold", "/[a]^`{b|c}?page=2", "/%5Ba%5D%5E%60%7Bb%7Cc%7D", Config{}},
		{"prefix", "/items?page=2", "https://api.example.com/items", prefix("https://api.example.com")},
		{"prefix with a path", "/items?page=2", "https://example.com/api/items", prefix("https://example.com/api/")},
		{
			"prefix and a path that starts with two slashes", "//evil.example/items?page=2",
			"https://api.example.com/.//evil.example/items", prefix("https://api.example.com"),
		},
		{
			"prefix and absolute form", "http://evil.example/items?page=2",
			"https://api.example.com/items", prefix("https://api.example.com"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.cfg.LinkHeader = true
			app := fiber.New()
			app.Use(New(tc.cfg))
			app.Get("/*", func(c fiber.Ctx) error {
				info, ok := FromContext(c)
				if !ok {
					return fiber.ErrBadRequest
				}
				info.SetTotal(95)
				c.Set("X-Next", info.RequestLinks(c).Next)
				return c.SendString("ok")
			})
			resp := rawRequest(t, app, tc.target)
			require.Equal(t, fiber.StatusOK, resp.StatusCode())
			require.Equal(t, links(tc.path), string(resp.Header.Peek(fiber.HeaderLink)))
			require.Equal(t, tc.path+"?limit=10&page=3", string(resp.Header.Peek("X-Next")))
		})
	}
}

// Test_requestPath covers the reference requestPath makes of a request target,
// including what a middleware that rewrote the target may leave in it: a
// path keeps its valid escapes, and a '%' that starts no escape and a control
// byte are encoded, so url.Parse takes the result.
func Test_requestPath(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	for _, tc := range []struct{ target, want string }{
		{"/items?page=2", "/items?page=2"},
		{"/caf%C3%A9?page=2", "/caf%C3%A9?page=2"},
		{"/a%zzb%4?page=2", "/a%25zzb%254?page=2"},
		{"/a\x01b\x7f?page=2", "/a%01b%7F?page=2"},
		{"//evil.example/items", "/.//evil.example/items"},
		{"http://evil.example/items?page=2", "/items?page=2"},
		{"http://evil.example?page=2", "/?page=2"},
		{"http://evil.example", "/"},
		{"/items?", "/items"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			t.Parallel()
			fctx := &fasthttp.RequestCtx{}
			fctx.Request.Header.SetRequestURI(tc.target)
			require.Equal(t, tc.want, requestPath(apptest.CtxFor(t, app, fctx)))
		})
	}
}

// Test_PageInfoLinksCursorFirst covers the first link of a page in cursor
// mode: every page but the first has one, also a page or offset the request
// named before the handler set a cursor, and it selects page 1 when the
// default page would skip the beginning.
func Test_PageInfoLinksCursorFirst(t *testing.T) {
	t.Parallel()
	defaults, laterDefault := configDefault(), configDefault(Config{DefaultPage: 2})
	for _, tc := range []struct {
		config     *Config
		name, base string
		want       Links
		pageInfo   PageInfo
	}{
		{
			&defaults, "later page", "/items?page=3&limit=10",
			Links{First: "/items?limit=10", Next: "/items?cursor=def&limit=10"},
			PageInfo{Page: 3, Limit: 10, HasMore: true, NextCursor: "def"},
		},
		{
			&defaults, "offset", "/items?offset=20&limit=10",
			Links{First: "/items?limit=10", Next: "/items?cursor=def&limit=10"},
			PageInfo{Page: 1, Offset: 20, Limit: 10, HasMore: true, NextCursor: "def"},
		},
		{
			&defaults, "first page", "/items?limit=10",
			Links{Next: "/items?cursor=def&limit=10"},
			PageInfo{Page: 1, Limit: 10, HasMore: true, NextCursor: "def"},
		},
		{
			&laterDefault, "cursor request, default page 2", "/items?cursor=abc",
			Links{First: "/items?limit=10&page=1"},
			PageInfo{Cursor: "abc", Limit: 10},
		},
		{
			&laterDefault, "default page 2", "/items",
			Links{First: "/items?limit=10&page=1", Next: "/items?cursor=def&limit=10"},
			PageInfo{Page: 2, Limit: 10, HasMore: true, NextCursor: "def"},
		},
		{
			&laterDefault, "page 1, default page 2", "/items?page=1",
			Links{Next: "/items?cursor=def&limit=10"},
			PageInfo{Page: 1, Limit: 10, HasMore: true, NextCursor: "def"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.pageInfo.config = tc.config
			require.Equal(t, tc.want, tc.pageInfo.Links(tc.base))
		})
	}
}
