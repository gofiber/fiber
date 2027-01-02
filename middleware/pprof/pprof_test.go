package pprof

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	runtimepprof "runtime/pprof"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

var testConfig = fiber.TestConfig{Timeout: 5 * time.Second, FailOnTimeout: true}

// pprofTestMount is where the middleware is mounted: at its default location,
// or under a Prefix.
type pprofTestMount struct {
	name   string
	prefix string
}

var pprofTestMounts = []pprofTestMount{{name: "default"}, {name: "with prefix", prefix: "/federated-fiber"}}

// app returns an app running the middleware at m, configured by cfg, with a
// route "/" that answers "escaped": what a request the middleware passes on is
// answered with.
func (m pprofTestMount) app(cfg Config) *fiber.App {
	cfg.Prefix = m.prefix

	app := fiber.New()
	app.Use(New(cfg))
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("escaped") })
	return app
}

func Test_Non_Pprof_Path(t *testing.T) {
	t.Parallel()
	for _, m := range pprofTestMounts {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			apptest.ExpectBody(t, m.app(Config{}), "/", 200, "escaped")
		})
	}
}

func Test_Pprof_Index(t *testing.T) {
	t.Parallel()
	for _, m := range pprofTestMounts {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			resp := apptest.Expect(t, m.app(Config{}), m.prefix+"/debug/pprof/", 200)
			require.Equal(t, fiber.MIMETextHTMLCharsetUTF8, resp.Header.Get(fiber.HeaderContentType))

			b := apptest.Body(t, resp)
			require.Contains(t, b, "<title>/debug/pprof/</title>")
		})
	}
}

// Test_Pprof_Subs is not parallel, and neither are its subtests: the profile
// and trace handlers take the process-wide CPU profiler and execution tracer,
// which a second request cannot hold at the same time.
// conventions:ignore parallel: the profile and trace handlers take the process-wide CPU profiler and execution tracer
func Test_Pprof_Subs(t *testing.T) {
	subs := []string{
		"cmdline", "profile", "symbol", "trace", "allocs", "block",
		"goroutine", "heap", "mutex", "threadcreate",
	}

	for _, m := range pprofTestMounts {
		t.Run(m.name, func(t *testing.T) {
			app := m.app(Config{})

			for _, sub := range subs {
				t.Run(sub, func(t *testing.T) {
					target := m.prefix + "/debug/pprof/" + sub
					if sub == "profile" {
						target += "?seconds=1"
					}
					resp := apptest.Do(t, app, target, testConfig)
					require.Equal(t, 200, resp.StatusCode)
				})
			}
		})
	}
}

// Test_Pprof_EscapedPrefix pins that a Prefix can hold an escape for a byte that net/http would write as it is.
func Test_Pprof_EscapedPrefix(t *testing.T) {
	t.Parallel()
	mount := pprofTestMount{prefix: "/federated%40fiber"}
	for _, name := range []string{"", "heap", customProfile.Name()} {
		apptest.Expect(t, mount.app(Config{}), mount.prefix+"/debug/pprof/"+name, 200)
	}
}

// Test_Pprof_SendsWholeProfiles pins that a profile is sent once it has ended, whatever its size: Go writes a trace while it
// runs, and a client that stops reading would hold the tracer, which is one for the process.
func Test_Pprof_SendsWholeProfiles(t *testing.T) {
	t.Parallel()
	var stacks sync.WaitGroup
	ended := make(chan struct{})
	for range 4000 { // each takes some 300 bytes in the profile
		stacks.Go(func() { <-ended })
	}
	resp := apptest.Do(t, pprofTestMounts[0].app(Config{}), "/debug/pprof/goroutine?debug=2", testConfig)
	close(ended)
	stacks.Wait()
	require.Greater(t, resp.ContentLength, int64(1<<20), "a stream has no length")
}

// The profiles below are registered once for the process: NewProfile panics
// on a name already in use.
var (
	customProfile = runtimepprof.NewProfile("fiber_pprof_test_custom")
	// escapedProfile has a name the index links escaped, and bracketedProfile one that a URI could have as it is.
	escapedProfile   = runtimepprof.NewProfile("fiber pprof test/escaped#name")
	bracketedProfile = runtimepprof.NewProfile("fiber_pprof_test(custom)")
	// shadowedProfile has the name of a handler net/http/pprof routes on its own.
	shadowedProfile = runtimepprof.NewProfile("cmdline")
)

// Test_Pprof_CustomProfile follows the index's link to a profile the
// application registered with runtime/pprof.NewProfile, whether or not the app
// unescapes the path.
func Test_Pprof_CustomProfile(t *testing.T) {
	t.Parallel()
	for _, p := range []*runtimepprof.Profile{customProfile, escapedProfile, bracketedProfile} {
		link := (&url.URL{Path: p.Name(), RawQuery: "debug=1"}).String()
		for _, m := range pprofTestMounts {
			for _, unescape := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/UnescapePath=%t", p.Name(), m.name, unescape), func(t *testing.T) {
					t.Parallel()
					app := fiber.New(fiber.Config{UnescapePath: unescape})
					app.Use(New(Config{Prefix: m.prefix}))

					index := apptest.Body(t, apptest.Expect(t, app, m.prefix+"/debug/pprof/", 200))
					require.Contains(t, index, "href='"+link+"'")

					resp := apptest.Expect(t, app, m.prefix+"/debug/pprof/"+link, 200)
					require.Contains(t, apptest.Body(t, resp), p.Name()+" profile: total ")
				})
			}
		}
	}
}

// Test_Pprof_CustomProfile_TrailingSlash drops the trailing slash after a
// registered profile's name, as it does after a built-in one.
func Test_Pprof_CustomProfile_TrailingSlash(t *testing.T) {
	t.Parallel()
	for _, m := range pprofTestMounts {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			resp := apptest.Expect(t, m.app(Config{}), m.prefix+"/debug/pprof/"+customProfile.Name()+"/", fiber.StatusSeeOther)
			require.Equal(t, m.prefix+"/debug/pprof/"+customProfile.Name(), resp.Header.Get(fiber.HeaderLocation))
		})
	}
}

// Test_Pprof_CustomProfile_Shadowed keeps a built-in handler on its path when a
// registered profile takes its name, as net/http/pprof does by routing cmdline,
// profile, symbol and trace apart from the index. cmdline stands for all four:
// profile and trace would take the process-wide profiler and tracer.
func Test_Pprof_CustomProfile_Shadowed(t *testing.T) {
	t.Parallel()
	for _, m := range pprofTestMounts {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			resp := apptest.Expect(t, m.app(Config{}), m.prefix+"/debug/pprof/"+shadowedProfile.Name()+"?debug=1", 200)
			require.Equal(t, strings.Join(os.Args, "\x00"), apptest.Body(t, resp))
		})
	}
}

func Test_Pprof_Other(t *testing.T) {
	t.Parallel()
	for _, m := range pprofTestMounts {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			apptest.Expect(t, m.app(Config{}), m.prefix+"/debug/pprof/303", fiber.StatusSeeOther)
		})
	}
}

func Test_Pprof_TrailingSlash_RedirectsWithinPrefix(t *testing.T) {
	t.Parallel()
	for _, m := range pprofTestMounts {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			resp := apptest.Expect(t, m.app(Config{}), m.prefix+"/debug/pprof/heap/", fiber.StatusSeeOther)
			require.Equal(t, m.prefix+"/debug/pprof/heap", resp.Header.Get(fiber.HeaderLocation))
		})
	}
}

// Test_Pprof_Redirect_KeepsQuery keeps the profile options on the redirect to
// the canonical path: /debug/pprof/heap/?debug=1 used to land on the heap
// profile without the debug format the client asked for.
func Test_Pprof_Redirect_KeepsQuery(t *testing.T) {
	t.Parallel()
	for _, m := range pprofTestMounts {
		for _, tc := range []struct{ target, location string }{
			{"/debug/pprof?debug=1", "/debug/pprof/?debug=1"},
			{"/debug/pprof/heap/?debug=1", "/debug/pprof/heap?debug=1"},
			{"/debug/pprof/goroutine/?debug=2&x=%2F", "/debug/pprof/goroutine?debug=2&x=%2F"},
			{`/debug/pprof/heap/?a=\|{}&b=100%`, "/debug/pprof/heap?a=%5C%7C%7B%7D&b=100%25"},
		} {
			t.Run(m.name+tc.target, func(t *testing.T) {
				t.Parallel()
				resp := apptest.Expect(t, m.app(Config{}), m.prefix+tc.target, fiber.StatusSeeOther)
				require.Equal(t, m.prefix+tc.location, resp.Header.Get(fiber.HeaderLocation))
			})
		}
	}
}

// Test_Pprof_Redirect_EscapesPath keeps the Location a URI reference that names
// the profile asked for: UnescapePath decodes the path, and "#" and "?" went out
// as delimiters, while "{" and a stray "%" are in no path (RFC 9110 Section 10.2.2).
func Test_Pprof_Redirect_EscapesPath(t *testing.T) {
	t.Parallel()
	escaped := (&url.URL{Path: escapedProfile.Name()}).String()
	for _, tc := range []struct {
		target, location string
		unescape         bool
	}{
		{escaped + "/?debug=1", "fiber%20pprof%20test/escaped%23name?debug=1", true},
		{"a%3Fb%2525/", "a%3Fb%2525", true},
		{"a%3Fb%2Fc/", "a%3Fb%2Fc", false},
		{"a{b}%zz/", "a%7Bb%7D%25zz", false},
	} {
		t.Run(fmt.Sprintf("%s/UnescapePath=%t", tc.target, tc.unescape), func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{UnescapePath: tc.unescape})
			app.Use(New())

			// Set apart from the target, which net/http would escape on its own.
			req := httptest.NewRequest(fiber.MethodGet, "/", http.NoBody)
			req.URL.Opaque = "/debug/pprof/" + tc.target
			resp := apptest.Do(t, app, req)
			require.Equal(t, fiber.StatusSeeOther, resp.StatusCode)
			require.Equal(t, "/debug/pprof/"+tc.location, resp.Header.Get(fiber.HeaderLocation))
		})
	}
}

func Test_Pprof_Next(t *testing.T) {
	t.Parallel()
	for _, m := range pprofTestMounts {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			app := m.app(Config{Next: func(_ fiber.Ctx) bool { return true }})

			apptest.Expect(t, app, m.prefix+"/debug/pprof/", 404)
		})
	}
}

// Test_Pprof_Sibling_Prefix_Path ensures a route that merely starts with the
// same characters as /debug/pprof is not swallowed by the middleware.
func Test_Pprof_Sibling_Prefix_Path(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	app.Get("/debug/pprofiler", func(c fiber.Ctx) error { return c.SendString("app route") })

	apptest.ExpectBody(t, app, "/debug/pprofiler", fiber.StatusOK, "app route")
}

// Mounted with Use, the middleware gets requests with every method. go tool pprof posts addresses to symbol.
func Test_Pprof_Methods(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		method, path, allow string
		status              int
	}{
		{method: fiber.MethodGet, path: "/heap", status: fiber.StatusOK},
		{method: fiber.MethodHead, path: "/heap", status: fiber.StatusOK},
		{method: fiber.MethodPost, path: "/heap", status: fiber.StatusMethodNotAllowed, allow: "GET, HEAD"},
		{method: fiber.MethodPost, path: "/nope", status: fiber.StatusMethodNotAllowed, allow: "GET, HEAD"},
		{method: fiber.MethodPost, path: "/symbol", status: fiber.StatusOK},
		{method: fiber.MethodDelete, path: "/symbol", status: fiber.StatusMethodNotAllowed, allow: "GET, HEAD, POST"},
	} {
		for _, m := range pprofTestMounts {
			t.Run(tc.method+" "+tc.path+" "+m.name, func(t *testing.T) {
				t.Parallel()
				resp := apptest.Expect(t, m.app(Config{}), apptest.Req(tc.method, m.prefix+"/debug/pprof"+tc.path), tc.status)
				require.Equal(t, tc.allow, resp.Header.Get(fiber.HeaderAllow))
				require.Equal(t, "no-store", resp.Header.Get(fiber.HeaderCacheControl))
			})
		}
	}
}

// Fiber runs the middleware for a request the server refused, and sends the headers it sets with the refusal.
func Test_Pprof_RefusedRequest(t *testing.T) {
	t.Parallel()
	var headers string
	app := fiber.New(fiber.Config{BodyLimit: 1, ErrorHandler: func(c fiber.Ctx, err error) error {
		headers = fmt.Sprint(c.GetRespHeaders())
		return fiber.DefaultErrorHandler(c, err)
	}})
	app.Use(New())

	_, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/debug/pprof/heap", strings.NewReader("too large")))
	require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge)
	require.Equal(t, "map[Content-Type:[text/plain; charset=utf-8]]", headers)
}

// fasthttpadaptor buffers the body for the http.Request, and with StreamRequestBody the server passes on a body of any size.
func Test_Pprof_StreamedBodyLimit(t *testing.T) {
	t.Parallel()
	const limit = 1024
	app := fiber.New(fiber.Config{StreamRequestBody: true, BodyLimit: limit})
	app.Use(New())

	for target, method := range map[string]string{
		"/debug/pprof/": fiber.MethodGet, "/debug/pprof/cmdline": fiber.MethodGet, "/debug/pprof/symbol": fiber.MethodPost, "/debug/pprof/heap": fiber.MethodGet,
	} {
		for _, chunked := range []bool{false, true} {
			for size, status := range map[int]int{limit: fiber.StatusOK, limit + 1: fiber.StatusRequestEntityTooLarge} {
				req := httptest.NewRequest(method, target, strings.NewReader(strings.Repeat("a", size)))
				if chunked {
					req.TransferEncoding = []string{"chunked"}
				}
				resp := apptest.Do(t, app, req, testConfig)
				require.Equal(t, status, resp.StatusCode, "%s chunked=%v size=%d", target, chunked, size)
			}
		}
	}

	// A body that fails to read is refused as well, instead of being served as far as it came.
	for err, status := range map[error]int{
		io.ErrUnexpectedEOF: fiber.StatusBadRequest, os.ErrDeadlineExceeded: fiber.StatusRequestTimeout, fiber.ErrTeapot: fiber.StatusTeapot,
	} {
		fctx := new(fasthttp.RequestCtx)
		fctx.Request.Header.SetMethod(fiber.MethodPost)
		fctx.Request.SetRequestURI("/debug/pprof/symbol")
		fctx.Request.SetBodyStream(iotest.ErrReader(err), -1)
		app.Handler()(fctx)
		require.Equal(t, status, fctx.Response.StatusCode(), "%v", err)
	}
}

// Test_Pprof_Shutdown pins that a profile ends when the server shuts down, and that its seconds do not hold that up. Go
// registers goroutineleak from 1.27 on, which the middleware has no handler of its own for.
func Test_Pprof_Shutdown(t *testing.T) {
	t.Parallel()
	for name, waitsIn := range map[string]string{"trace": "pprof.sleep(", "goroutineleak": "pprof.handler.serveDeltaProfile("} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if name != "trace" && runtimepprof.Lookup(name) == nil {
				t.Skip("this version of Go has no such profile")
			}
			app := fiber.New()
			app.Use(New())
			target, client := apptest.ServeHTTP2(t, app, fiber.ListenConfig{HTTP2: true, DisableStartupMessage: true})
			answered := apptest.DoAsync(t, client, fiber.MethodGet, target+"/debug/pprof/"+name+"?seconds=8", nil)
			require.Eventually(t, func() bool {
				var stacks strings.Builder
				return runtimepprof.Lookup("goroutine").WriteTo(&stacks, 2) == nil && strings.Contains(stacks.String(), waitsIn)
			}, 5*time.Second, 10*time.Millisecond, "the profile did not start")
			require.NoError(t, app.ShutdownWithTimeout(4*time.Second))
			require.NoError(t, apptest.Recv(t, answered, 5*time.Second, "no answer"))
		})
	}
}
