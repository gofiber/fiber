package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/freshness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func Test_Proxy_DoRedirects_KeepsTheEscapesOfTheTarget(t *testing.T) {
	t.Parallel()
	final := echoTarget(t)
	// a canonical-host redirect: the Location repeats the request URI
	first := fiber.New()
	first.Use(func(c fiber.Ctx) error {
		c.Set(fiber.HeaderLocation, "http://"+final+c.OriginalURL())
		return c.SendStatus(fiber.StatusPermanentRedirect)
	})
	firstAddr := listenUpstream(t, first)

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { return DoRedirects(c, "http://"+firstAddr+c.Path(), 3) })

	for target, want := range map[string]string{
		"/public/..%2Fadmin/x":  "/public/..%2Fadmin/x",
		`/pub"lic/..%2Fadmin/x`: "/pub%22lic/..%2Fadmin/x",
		"/pub|lic/..%2Fadmin/x": "/pub%7Clic/..%2Fadmin/x",
		"/a//b/%2e%2e%2Fc":      "/a//b/..%2Fc",
		"/a/%2Fb":               "/a/%2Fb",
	} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			resp := rawRequest(t, app, target, "example.com")
			require.Equal(t, fiber.StatusOK, resp.StatusCode())
			require.Equal(t, want, string(resp.Body()))
		})
	}
}

func Test_Proxy_DoRedirects_ResolvesRelativeLocations(t *testing.T) {
	t.Parallel()
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		location := map[string]string{
			"/dir/sub/up":    "../x",
			"/dir/sub/abs":   "/abs",
			"/dir/sub/query": "?q=1",
			"/dir/sub/dot":   "./y",
			"/dir/sub/net":   "//" + strings.TrimPrefix(server.URL, "http://") + "/net",
			"/dir/sub/full":  server.URL + "/full?a=%2F",
			"/dir/sub/pct":   "/discount/100%",
		}[r.URL.Path]
		if location == "" || r.URL.RawQuery != "" && r.URL.Path == "/dir/sub/query" {
			_, err := io.WriteString(w, r.RequestURI)
			assert.NoError(t, err)
			return
		}
		w.Header().Set("Location", location)
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(server.Close)

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { return DoRedirects(c, server.URL+c.Path(), 3) })

	for target, want := range map[string]string{
		"/dir/sub/up":    "/dir/x",
		"/dir/sub/abs":   "/abs",
		"/dir/sub/query": "/dir/sub/query?q=1",
		"/dir/sub/dot":   "/dir/sub/y",
		"/dir/sub/net":   "/net",
		"/dir/sub/full":  "/full?a=%2F",
		"/dir/sub/pct":   "/discount/100%25",
	} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			apptest.ExpectBody(t, app, target, fiber.StatusOK, want)
		})
	}
}

// DoRedirects judges the path of every redirect target as Do judges the first address: an upstream that sends the
// request on to a "." or ".." segment with parameters, or to a ".." after an empty segment, as one with an open
// redirect does, is not followed there, and the target never reaches it. A Location's raw dot segments are resolved
// before it is judged, so "/public//../admin" is followed as "/public/admin"; escaped dots are left as sent, and
// judged. A parameter on a name and an escaped ";" are followed.
func Test_Proxy_DoRedirects_RefusesAmbiguousDotSegments(t *testing.T) {
	t.Parallel()
	locations := map[string]string{
		"/to/path":              "/public/..;/admin/secret",
		"/to/escaped":           "/public/%2e%2e;x/admin/secret",
		"/to/relative":          "..;x/admin/secret",
		"/to/url":               "http://{host}/public/.;/admin/secret",
		"/to/network":           "//{host}/public/.%2e;/admin/secret",
		"/to/chain":             "/to/chain/second",
		"/to/chain/second":      "/public/..;/admin/secret",
		"/to/empty":             "/public//%2e%2e/admin/secret",
		"/to/empty-url":         "http://{host}/public//%2E%2E/admin/secret",
		"/to/parameters-alone":  "/public/;x/.%2e/admin/secret",
		"/to/empty-resolved":    "/public//../admin/secret",
		"/to/parameter":         "/public/page;jsessionid=1",
		"/to/escaped-semicolon": "/public/..%3B/admin/secret",
	}
	var (
		mu   sync.Mutex
		seen []string
	)
	upstream := fiber.New()
	upstream.Use(func(c fiber.Ctx) error {
		mu.Lock()
		seen = append(seen, strings.Clone(c.OriginalURL())) // the request's buffer is reused
		mu.Unlock()
		if location, ok := locations[c.Path()]; ok {
			c.Set(fiber.HeaderLocation, strings.ReplaceAll(location, "{host}", c.Host()))
			return c.SendStatus(fiber.StatusFound)
		}
		return c.SendString(c.OriginalURL())
	})
	addr := listenUpstream(t, upstream)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { return DoRedirects(c, "http://"+addr+c.OriginalURL(), 5) })

	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		refused := []string{
			"/to/path", "/to/escaped", "/to/relative", "/to/url", "/to/network", "/to/chain", "/to/empty",
			"/to/empty-url", "/to/parameters-alone",
		}
		for _, target := range refused {
			t.Run(target, func(t *testing.T) {
				t.Parallel()
				proxyTestExpectStatus(t, app, fiber.StatusBadGateway, target)
			})
		}
	})
	t.Run("followed", func(t *testing.T) {
		t.Parallel()
		proxyTestExpectForwarded(t, app, map[string]string{
			"/to/empty-resolved":    "/public/admin/secret",
			"/to/parameter":         "/public/page;jsessionid=1",
			"/to/escaped-semicolon": "/public/..%3B/admin/secret",
		})
	})

	// What reached the upstream: the first request of each chain, the second hop of the one that began with a safe
	// redirect, and the three targets that were followed. A refused target is not among them.
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		require.ElementsMatch(t, []string{
			"/to/path", "/to/escaped", "/to/relative", "/to/url", "/to/network", "/to/chain", "/to/chain/second",
			"/to/empty", "/to/empty-url", "/to/parameters-alone", "/to/empty-resolved", "/public/admin/secret",
			"/to/parameter", "/public/page;jsessionid=1", "/to/escaped-semicolon", "/public/..%3B/admin/secret",
		}, seen)
	})
}

// The response a chain ends with is no more cacheable than the redirects that led to it.
func Test_Proxy_FollowRedirects_CarriesRestrictiveCaching(t *testing.T) {
	t.Parallel()
	type hop struct {
		location string
		fields   [][2]string
	}
	names := func(from, to int) string {
		list := make([]string, 0, to-from)
		for i := from; i < to; i++ {
			list = append(list, "X-Field-"+strconv.Itoa(i))
		}
		return strings.Join(list, ", ")
	}
	cases := []struct {
		hops         map[string]hop
		name         string
		cacheControl string
		vary         string
		targeted     [][2]string // the fields read in place of Cache-Control that are left
		status       int
	}{
		{name: "bare directives and Vary", status: fasthttp.StatusOK, hops: map[string]hop{
			"/start": {location: "/next", fields: [][2]string{
				{"Cache-Control", "No-Store, max-age=0"}, {"Cache-Control", `private="Set-Cookie"`}, {"Vary", "Authorization"},
			}},
			"/next":  {location: "/final", fields: [][2]string{{"Cache-Control", `no-cache="Set-Cookie", private`}, {"Vary", "Accept-Language"}}},
			"/final": {fields: [][2]string{{"Cache-Control", "public, max-age=60"}, {"Vary", "accept-encoding, authorization"}}},
		}, cacheControl: "public, max-age=60, no-store, private", vary: "accept-encoding, authorization, Accept-Language"},
		{name: "a Vary of *", status: fasthttp.StatusOK, hops: map[string]hop{
			"/start": {location: "/next", fields: [][2]string{{"Vary", "*"}}},
			"/next":  {location: "/final", fields: [][2]string{{"Vary", "Accept-Language"}}},
			"/final": {fields: [][2]string{{"Vary", "Accept"}}},
		}, vary: "*"},
		{name: "as many Vary names as are carried", status: fasthttp.StatusOK, hops: map[string]hop{
			"/start": {location: "/next", fields: [][2]string{{"Vary", names(0, 40)}}},
			"/next":  {location: "/final", fields: [][2]string{{"Vary", strings.ToLower(names(20, 64))}}},
			"/final": {fields: [][2]string{{"Vary", "Accept"}}},
		}, vary: "Accept, " + names(0, 40) + ", " + strings.ToLower(names(40, 64))},
		{name: "more Vary names than are carried", status: fasthttp.StatusOK, hops: map[string]hop{
			"/start": {location: "/next", fields: [][2]string{{"Vary", names(0, 40)}}},
			"/next":  {location: "/final", fields: [][2]string{{"Vary", names(40, 65)}}},
			"/final": {fields: [][2]string{{"Vary", "Accept"}}},
		}, vary: "*"},
		{name: "a redirect that goes back", status: fasthttp.StatusFound, hops: map[string]hop{
			"/start": {location: "/next", fields: [][2]string{{"Cache-Control", "no-cache"}}},
			"/next":  {location: "mailto:user@example.com"},
		}, cacheControl: "no-cache"},
		{name: "a directive inside a quoted argument", status: fasthttp.StatusOK, hops: map[string]hop{
			"/start": {location: "/final", fields: [][2]string{{"Cache-Control", "no-store"}}},
			"/final": {fields: [][2]string{{"Cache-Control", `public, max-age=60, ext="a, no-store, b"`}}},
		}, cacheControl: `public, max-age=60, ext="a, no-store, b", no-store`},
		{name: "a quoted string the final response leaves open", status: fasthttp.StatusOK, hops: map[string]hop{
			"/start": {location: "/final", fields: [][2]string{{"Cache-Control", "no-store"}}},
			"/final": {fields: [][2]string{{"Cache-Control", `max-age=60, ext="a`}}},
		}, cacheControl: `no-store, max-age=60, ext="a`},
		{name: "a quoted argument on a redirect", status: fasthttp.StatusOK, hops: map[string]hop{
			"/start": {location: "/final", fields: [][2]string{{"Cache-Control", `ext="a, no-store, b"`}}},
			"/final": {fields: [][2]string{{"Cache-Control", "max-age=5"}}},
		}, cacheControl: "max-age=5"},
		{name: "nothing restrictive", status: fasthttp.StatusOK, hops: map[string]hop{
			"/start": {location: "/final", fields: [][2]string{{"Cache-Control", "public, max-age=60"}}},
			"/final": {fields: [][2]string{{"Cache-Control", "max-age=5"}, {"Cdn-Cache-Control", "max-age=60"}}},
		}, cacheControl: "max-age=5", targeted: [][2]string{{"Cdn-Cache-Control", "max-age=60"}}},
		{name: "fields read in place of Cache-Control", status: fasthttp.StatusOK, hops: map[string]hop{
			"/start": {location: "/final", fields: [][2]string{{"Cache-Control", "no-cache"}}},
			"/final": {fields: [][2]string{
				{"Cache-Control", "max-age=5"},
				{"Cdn-Cache-Control", "max-age=0, stale-while-revalidate=60"},
				{"Surrogate-Control", "max-age=60"},
				{"X-Accel-Expires", "60"},
				{"Edge-Cache-Control", "max-age=60"},
				{"Edge-Cache-Control", "no-store"},
				{"Other-Cache-Control", "private"},
			}},
		}, cacheControl: "max-age=5, no-cache", targeted: [][2]string{
			{"Edge-Cache-Control", "no-store"}, {"Other-Cache-Control", "private"},
		}},
		{name: "a restriction in a list over two lines", status: fasthttp.StatusOK, hops: map[string]hop{
			"/start": {location: "/final", fields: [][2]string{{"Cdn-Cache-Control", `ext="a`}, {"Cdn-Cache-Control", `b", no-store`}}},
			"/final": {fields: [][2]string{{"Cache-Control", "max-age=5"}, {"Cdn-Cache-Control", "max-age=60"}}},
		}, cacheControl: "max-age=5, no-store"},
		{name: "Surrogate-Control with other directives", status: fasthttp.StatusOK, hops: map[string]hop{
			"/start": {location: "/final", fields: [][2]string{{"Cache-Control", "no-cache"}}},
			"/final": {fields: [][2]string{
				{"Cache-Control", "max-age=5"}, {"Surrogate-Control", `Max-Age=60+30, content="ESI/1.0, x"`}, {"Surrogate-Control", "no-store-remote"},
			}},
		}, cacheControl: "max-age=5, no-cache", targeted: [][2]string{{"Surrogate-Control", `content="ESI/1.0, x", no-store-remote, no-store`}}},
		{name: "X-Accel-Expires that forbids storing", status: fasthttp.StatusOK, hops: map[string]hop{
			"/start": {location: "/final", fields: [][2]string{{"Cache-Control", "no-store"}}},
			"/final": {fields: [][2]string{{"Cache-Control", "max-age=5"}, {"X-Accel-Expires", "0"}}},
		}, cacheControl: "max-age=5, no-store", targeted: [][2]string{{"X-Accel-Expires", "0"}}},
		{name: "a restriction for one class of caches", status: fasthttp.StatusOK, hops: map[string]hop{
			"/start": {location: "/final", fields: [][2]string{{"Cache-Control", "max-age=5"}, {"Cdn-Cache-Control", "no-store"}}},
			"/final": {fields: [][2]string{{"Cache-Control", "max-age=5"}, {"Cdn-Cache-Control", "max-age=60"}}},
		}, cacheControl: "max-age=5, no-store"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := &fasthttp.Client{Transport: roundTripperFunc(func(req *fasthttp.Request, resp *fasthttp.Response) error {
				step := tc.hops[string(req.URI().Path())]
				resp.Reset()
				resp.Header.SetStatusCode(fasthttp.StatusOK)
				if step.location != "" {
					resp.Header.SetStatusCode(fasthttp.StatusFound)
					resp.Header.Set(fiber.HeaderLocation, step.location)
				}
				for _, f := range step.fields {
					resp.Header.Add(f[0], f[1])
				}
				return nil
			})}
			req, resp := proxyTestRequest(t), proxyTestResponse(t)
			req.SetRequestURI("http://example.com/start")

			start := mustParseTestURL(t, "http://example.com/start")
			var carried hopCaching
			require.NoError(t, followRedirects(client, req, resp, 3, start, proxyTestAllowPrivatePolicy(), &carried))
			carried.apply(&resp.Header)
			require.Equal(t, tc.status, resp.StatusCode())
			require.Equal(t, tc.cacheControl, string(resp.Header.Peek(fiber.HeaderCacheControl)))
			require.Equal(t, tc.vary, string(resp.Header.Peek(fiber.HeaderVary)))
			require.Len(t, resp.Header.PeekAll(fiber.HeaderCacheControl), min(1, len(tc.cacheControl)))
			var targeted [][2]string
			for k, v := range resp.Header.All() {
				if freshness.IsTargeted(string(k)) {
					targeted = append(targeted, [2]string{string(k), string(v)})
				}
			}
			require.Equal(t, tc.targeted, targeted)
		})
	}
}

// The spellings a directive can have in a field that is a dictionary of Structured Fields, for a redirect, whose
// restriction goes to Cache-Control, and for the last response, which keeps its own. Cache-Control takes the bare one only.
func Test_Proxy_DoRedirects_TargetedSpellings(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		value string // with D for the directive
		want  bool
		bare  bool // also a directive in Cache-Control
	}{
		{value: "D", want: true, bare: true},
		{value: "D=?1", want: true},
		{value: "D=?0"},
		{value: "D ", want: true, bare: true},
		{value: "D; note=\"x\"", want: true},
		{value: "D;note=?0", want: true},
		{value: "D ;note", want: true},
		{value: "D=?1;note", want: true},
		{value: "D=?0;note"},
		{value: "D=?0 ; note=\"a, D\""},
		{value: "max-age=60,\tD=?1 , x", want: true},
		{value: "D, D=?0", want: true, bare: true},
		{value: "D=?0, D", want: true, bare: true},
		{value: "D=?0, D=?0"},
		{value: "D =?1", want: true},
		{value: "D =?0", want: true},
		{value: "D= ?0", want: true},
		{value: "D=?01", want: true},
		{value: "D=?2", want: true},
		{value: "D=0", want: true},
		{value: "D=", want: true},
		{value: "D=token", want: true},
		{value: "D=\"Set-Cookie, X-User\"", want: true},
		{value: "D=(a b)", want: true},
		{value: "D max-age=60", want: true},
		{value: "x=\"a, D", want: true},
		{value: "x=\"a\\\", D", want: true},
		{value: "x=\"a, D\""},
		{value: "x=\"a\\\", D\""},
		{value: "x=D"},
		{value: "x;D"},
		{value: "D-remote"},
		{value: "max-age=60"},
		{value: ""},
	} {
		for _, directive := range []string{"no-store", "private", "no-cache", "No-Store"} {
			value, name := strings.ReplaceAll(tc.value, "D", directive), strings.ToLower(directive)
			t.Run(value, func(t *testing.T) {
				t.Parallel()
				for _, field := range []string{"CDN-Cache-Control", "Surrogate-Control"} {
					var hop fasthttp.ResponseHeader
					hop.Set(field, value)
					var carried hopCaching
					carried.collect(&hop)
					var want []string
					if tc.want {
						want = []string{name}
					}
					require.Equal(t, want, carried.directives, field)
				}

				var hop fasthttp.ResponseHeader
				hop.Set(fiber.HeaderCacheControl, value)
				var carried hopCaching
				carried.collect(&hop)
				require.Equal(t, tc.bare, len(carried.directives) == 1, fiber.HeaderCacheControl)

				if name == "no-cache" { // the last response's own is no reason to keep the field
					return
				}
				var last fasthttp.ResponseHeader
				last.Set("CDN-Cache-Control", value)
				(&hopCaching{followed: true, directives: []string{"no-cache"}}).apply(&last)
				want := ""
				if tc.want {
					want = name
				}
				require.Equal(t, want, string(last.Peek("CDN-Cache-Control")))
				require.Equal(t, "no-cache", string(last.Peek(fiber.HeaderCacheControl)))
			})
		}
	}
}

// What is left of a Surrogate-Control behind a redirect that limits caching.
func Test_Proxy_DoRedirects_SurrogateControl(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]string{
		`max-age=60`:                           "",
		`max-age=60;edge, stale-if-error=5`:    "",
		`no-store`:                             "no-store",
		`no-store, max-age=60`:                 "no-store",
		`private, max-age=60`:                  "private, no-store",
		`content="ESI/1.0"`:                    `content="ESI/1.0", no-store`,
		`no-store=?0, content="a, max-age=60"`: `content="a, max-age=60", no-store`,
		`max-age=60, no-store-remote`:          "no-store-remote, no-store",
		`max-age=60, content="ESI/1.0`:         "",
		`no-store, content="ESI/1.0`:           "no-store",
	} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			var last fasthttp.ResponseHeader
			last.Set("Surrogate-Control", value)
			(&hopCaching{followed: true, directives: []string{"no-cache"}}).apply(&last)
			require.Equal(t, want, string(last.Peek("Surrogate-Control")))
		})
	}
}

// A page of another origin may read the response a chain ends with, with the user's credentials, only if every redirect
// that led to it allows that origin to, as for a browser that follows the chain itself.
func Test_Proxy_DoRedirects_CrossOriginCredentials(t *testing.T) {
	t.Parallel()
	const page, other = "https://app.example", "https://other.example"
	for _, tc := range []struct {
		name          string
		first, second string // the origin that each redirect allows
		want          string
	}{
		{name: "every redirect allows it", first: page, second: page, want: "true"},
		{name: "no redirect does"},
		{name: "only the first does", first: page},
		{name: "only the second does", second: page},
		{name: "another origin is allowed", first: other, second: other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			upstream := fiber.New()
			step := func(origin, location string) fiber.Handler {
				return func(c fiber.Ctx) error {
					if origin != "" {
						c.Set(fiber.HeaderAccessControlAllowOrigin, origin)
						c.Set(fiber.HeaderAccessControlAllowCredentials, "true")
					}
					if location == "" {
						return c.SendString("ok")
					}
					return c.Redirect().To(location)
				}
			}
			upstream.Get("/start", step(tc.first, "/next"))
			upstream.Get("/next", step(tc.second, "/final"))
			upstream.Get("/final", step(page, ""))
			addr := listenUpstream(t, upstream)

			app := fiber.New()
			app.Get("/*", func(c fiber.Ctx) error { return DoRedirects(c, "http://"+addr+c.Path(), 3) })
			resp := apptest.ExpectBody(t, app, "/start", fiber.StatusOK, "ok")
			require.Equal(t, tc.want, resp.Header.Get(fiber.HeaderAccessControlAllowCredentials))
			require.Equal(t, page, resp.Header.Get(fiber.HeaderAccessControlAllowOrigin))
			resp = apptest.ExpectBody(t, app, "/final", fiber.StatusOK, "ok")
			require.Equal(t, "true", resp.Header.Get(fiber.HeaderAccessControlAllowCredentials), "no redirect followed")
		})
	}
}

// The restrictions go on once the upstream's hop-by-hop fields are gone: a final response listing
// Cache-Control and Vary in Connection still goes out with those the redirect carried.
func Test_Proxy_DoRedirects_CarriesRestrictiveCachingPastConnection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, head string
		status     int
	}{
		{name: "a final response", head: "HTTP/1.1 200 OK", status: fiber.StatusOK},
		{name: "a redirect that goes back", head: "HTTP/1.1 302 Found\r\nLocation: mailto:user@example.com", status: fiber.StatusFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Not a Fiber app: the fields go out exactly as written.
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				defer conn.Close() //nolint:errcheck // It is fine to ignore the error here
				if r.URL.Path == "/start" {
					fmt.Fprint(conn, "HTTP/1.1 302 Found\r\nLocation: /final\r\nCache-Control: no-store\r\nVary: Cookie\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
					return
				}
				fmt.Fprint(conn, tc.head+"\r\nConnection: close, Cache-Control, Vary\r\nCache-Control: public, max-age=60\r\nVary: Accept\r\nContent-Length: 2\r\n\r\nok")
			}))
			t.Cleanup(upstream.Close)

			app := fiber.New()
			app.Get("/", func(c fiber.Ctx) error { return DoRedirects(c, upstream.URL+"/start", 3) })
			resp := apptest.Expect(t, app, "/", tc.status)
			require.Equal(t, []string{"no-store"}, resp.Header.Values(fiber.HeaderCacheControl))
			require.Equal(t, []string{"Cookie"}, resp.Header.Values(fiber.HeaderVary))
		})
	}
}
