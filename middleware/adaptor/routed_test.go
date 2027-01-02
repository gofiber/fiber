package adaptor

import (
	"bufio"
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// rawLine hands app a whole raw request, request line and headers, and returns
// the served context.
func rawLine(t *testing.T, app *fiber.App, raw string) *fasthttp.RequestCtx {
	t.Helper()

	var req fasthttp.Request
	require.NoError(t, req.Read(bufio.NewReader(strings.NewReader(raw))))

	fctx := new(fasthttp.RequestCtx)
	fctx.Init(&req, nil, nil)
	app.Handler()(fctx)
	return fctx
}

// rawCtx hands app a request line exactly as written, which net/http's request
// builders would reject or rewrite, and returns the served context.
func rawCtx(t *testing.T, app *fiber.App, target string) *fasthttp.RequestCtx {
	t.Helper()

	return rawLine(t, app, fiber.MethodGet+" "+target+" HTTP/1.1\r\nHost: example.com\r\n\r\n")
}

// adaptorTestRequireRawOK serves target through app as written and requires it
// to be answered 200 with exactly body.
func adaptorTestRequireRawOK(t *testing.T, app *fiber.App, target, body string) {
	t.Helper()

	fctx := rawCtx(t, app, target)
	require.Equal(t, fiber.StatusOK, fctx.Response.StatusCode(), target)
	require.Equal(t, body, string(fctx.Response.Body()), target)
}

// adaptorTestRequireRawStatus serves target through app as written and requires
// the status it is answered with.
func adaptorTestRequireRawStatus(t *testing.T, app *fiber.App, target string, status int) {
	t.Helper()

	require.Equal(t, status, rawCtx(t, app, target).Response.StatusCode(), target)
}

// adaptorTestRecordURL makes app record, in the variable it returns, the URL
// c.OriginalURL() reports once everything behind this middleware has run.
func adaptorTestRecordURL(app *fiber.App) *string {
	var after string
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		after = c.OriginalURL()
		return err
	})
	return &after
}

func denyAll(c fiber.Ctx) error {
	return c.SendStatus(fiber.StatusForbidden)
}

// describeURL is a net/http handler that answers with how it read the request.
func describeURL(w http.ResponseWriter, r *http.Request) {
	fmt.Fprint(w, r.URL.Path, "|", r.URL.RawPath, "|", r.RequestURI)
}

func Test_HTTPHandler_RoutedPath(t *testing.T) {
	t.Parallel()
	t.Run("default", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		app.Use("/admin", denyAll)
		app.Use(HTTPHandler(http.HandlerFunc(describeURL)))

		for target, want := range map[string]string{
			"/plain/path":       "/plain/path||/plain/path",
			"/public/%41?x=%2F": "/public/A||/public/A?x=%2F",
			"/a%3Fb%23c":        "/a?b#c||/a%3Fb%23c",
			"/sp%20ace/":        "/sp ace/||/sp%20ace/",
		} {
			adaptorTestRequireRawOK(t, app, target, want)
		}
		// Routed under "/admin", the guard answers before the handler.
		for _, target := range []string{"/admin/x", "/a/../admin/x", "/%2e%2e/admin/x", "/public/%2E./admin/x"} {
			adaptorTestRequireRawStatus(t, app, target, fiber.StatusForbidden)
		}
		// An empty segment or an escaped slash would be cleaned or decoded
		// into a path the router never matched, so the handler never sees it.
		for _, target := range []string{"//admin/x", "/public//x", "/x//", "/public/..%2Fadmin/x", "/public%2F..%2Fadmin", "/a%2fb"} {
			adaptorTestRequireRawStatus(t, app, target, fiber.StatusNotFound)
		}
	})

	t.Run("unescape path", func(t *testing.T) {
		t.Parallel()
		app := fiber.New(fiber.Config{UnescapePath: true})
		app.Use("/admin", denyAll)
		app.Use(HTTPHandler(http.HandlerFunc(describeURL)))

		adaptorTestRequireRawOK(t, app, "/public/a%2Fb/%41%20c?x=%2F", "/public/a/b/A c||/public/a/b/A%20c?x=%2F")

		// Decoded before matching, the escaped slash completed a dot segment
		// the router resolved: the request was routed under "/admin".
		for _, target := range []string{"/public/..%2Fadmin/x", "/public%2F..%2Fadmin/x"} {
			adaptorTestRequireRawStatus(t, app, target, fiber.StatusForbidden)
		}
		adaptorTestRequireRawStatus(t, app, "/a%2F%2Fb", fiber.StatusNotFound)
	})
}

// Test_HTTPHandler_FileServerStaysInPlace serves a directory tree through
// net/http's file server behind a Fiber guard on "/admin", and pins that no
// spelling of the admin file's path reaches the file server unguarded.
func Test_HTTPHandler_FileServerStaysInPlace(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "public"), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "admin"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, "public", "ok.txt"), []byte("ok"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "admin", "secret.txt"), []byte("secret"), 0o600))

	app := fiber.New()
	app.Use("/admin", denyAll)
	app.Use(HTTPHandler(http.FileServer(http.Dir(root))))

	adaptorTestRequireRawOK(t, app, "/public/ok.txt", "ok")

	for target, want := range map[string]int{
		"/admin/secret.txt":               fiber.StatusForbidden,
		"/public/../admin/secret.txt":     fiber.StatusForbidden,
		"/public/%2e%2e/admin/secret.txt": fiber.StatusForbidden,
		// A stray "%" forges the escape the router would have decoded:
		// routed as "/public/%2e%2e/admin/secret.txt" it is not handed on,
		// and routed as "/public/%252e%252e/admin/secret.txt" it names a
		// directory that does not exist. URL.Path never reads it as "..".
		"/public/%%32e%%32e/admin/secret.txt": fiber.StatusNotFound,
		"/public/..%2Fadmin/secret.txt":       fiber.StatusNotFound,
		"/public%2F..%2Fadmin/secret.txt":     fiber.StatusNotFound,
		"//admin/secret.txt":                  fiber.StatusNotFound,
		// The ".." removes the empty segment before it (RFC 3986 Section
		// 5.2.4), so this is routed as "/public/admin/secret.txt", a file
		// that does not exist, and never as "/admin/secret.txt".
		"/public//../admin/secret.txt": fiber.StatusNotFound,
	} {
		fctx := rawCtx(t, app, target)
		require.Equal(t, want, fctx.Response.StatusCode(), target)
		require.NotContains(t, string(fctx.Response.Body()), "secret", target)
	}
}

// Test_HTTPHandler_RefusesBackslashAndDotParams pins that an adapted handler
// is not handed a path that a handler passing the request on, such as
// httputil.ReverseProxy, would forward to an upstream that reads it as another
// path: one with a backslash, which WHATWG URL parsers and IIS read as a
// separator, or with a segment that servlet containers resolve as a dot
// segment or merge away as an empty one once they strip its parameters. A
// ";" on a named segment, including the last one, is an ordinary path
// character to net/http and is handed on.
func Test_HTTPHandler_RefusesBackslashAndDotParams(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.URL.EscapedPath())
	})))

	for _, target := range []string{
		"/admin\\secret", "/public/..\\admin", "/public/..%5Cadmin", "/public/..%5cadmin",
		"/public/..;/admin", "/public/.;x/admin", "/public/..;jsessionid=1/admin",
		"/;x/admin", "/public/;/admin", "/public/;jsessionid=1/admin",
	} {
		fctx := rawCtx(t, app, target)
		require.Equal(t, fiber.StatusNotFound, fctx.Response.StatusCode(), target)
		require.NotContains(t, string(fctx.Response.Body()), "admin", target)
	}
	for _, target := range []string{"/a;b/c", "/m;x=1;y=2", "/..x;y/a", "/app/;jsessionid=1"} {
		adaptorTestRequireRawOK(t, app, target, target)
	}
}

// Test_HTTPHandler_RefusesDotParams_UnescapePath pins the same under UnescapePath, for a ";" that arrived raw and for
// one that arrived as "%3B". The router decodes either and the request line the handler is given spells both "%3B",
// but the handler reads the ";" in URL.Path, and an httputil.ReverseProxy whose Rewrite or Director sets URL.Path
// writes it raw for the upstream.
func Test_HTTPHandler_RefusesDotParams_UnescapePath(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{UnescapePath: true})
	app.Use("/admin", denyAll)
	app.Use(HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, r.URL.Path) })))

	for _, target := range []string{
		"/public/..;/admin", "/public/..%3B/admin", "/public/..%3b/admin", "/public/.;x/admin", "/public/.%3Bx/admin",
		"/public/..;jsessionid=1/admin", "/public/..%3Bjsessionid=1/admin", "/public/..;", "/public%2F..%3B/admin",
		"/;x/admin", "/%3Bx/admin", "/public/;/admin", "/public/%3B/admin", "/public/;jsessionid=1/admin",
		"/public/..\\admin", "/public/..%5Cadmin",
	} {
		fctx := rawCtx(t, app, target)
		require.Equal(t, fiber.StatusNotFound, fctx.Response.StatusCode(), target)
		require.NotContains(t, string(fctx.Response.Body()), "admin", target)
	}
	for target, routed := range map[string]string{
		"/a;b/c": "/a;b/c", "/a%3Bb/c": "/a;b/c", "/m;x=1;y=2": "/m;x=1;y=2", "/..x;y/a": "/..x;y/a",
		"/app/;jsessionid=1": "/app/;jsessionid=1", "/app/%3B": "/app/;", "/public/../a": "/a",
	} {
		adaptorTestRequireRawOK(t, app, target, routed)
	}
}

func Test_HTTPHandler_RestoresRequestLine(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	after := adaptorTestRecordURL(app)
	app.Use(HTTPHandler(http.HandlerFunc(describeURL)))

	adaptorTestRequireRawOK(t, app, "/a/../public/%41?x=1", "/public/A||/public/A?x=1")
	require.Equal(t, "/a/../public/%41?x=1", *after)
}

// Test_HTTPHandler_FlushedHandlerKeepsRequestLine pins that a handler still
// running after it flushed reads its URL undisturbed: the request line is not
// put back under it. Run with -race, the restore would be reported.
func Test_HTTPHandler_FlushedHandlerKeepsRequestLine(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	after := adaptorTestRecordURL(app)
	app.Use(HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !assert.True(t, ok, "w does not implement http.Flusher") {
			return
		}
		flusher.Flush()
		time.Sleep(20 * time.Millisecond)
		fmt.Fprint(w, r.URL.Path, "|", r.RequestURI)
	})))

	adaptorTestRequireRawOK(t, app, "/a/../public/%41?x=1", "/public/A|/public/A?x=1")
	require.Equal(t, "/public/A?x=1", *after)
}

func Test_HTTPHandlerWithContext_RoutedPath(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use("/admin", denyAll)
	app.Use(HTTPHandlerWithContext(http.HandlerFunc(describeURL)))

	adaptorTestRequireRawOK(t, app, "/a/../public/%41?x=1", "/public/A||/public/A?x=1")
	adaptorTestRequireRawStatus(t, app, "/%2e%2e/admin/x", fiber.StatusForbidden)
	adaptorTestRequireRawStatus(t, app, "/public/..%2Fadmin/x", fiber.StatusNotFound)
}

// Test_HTTPMiddleware_SeesRoutedPath pins that a net/http guard on r.URL.Path
// sees the path the router matched, and that an escaped slash is handed on
// rather than decoded, so a Fiber route behind the middleware still gets it.
func Test_HTTPMiddleware_SeesRoutedPath(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(HTTPMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/admin") {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			r.Header.Set("X-Seen-Path", r.URL.Path)
			r.Header.Set("X-Seen-Escaped", r.URL.EscapedPath())
			next.ServeHTTP(w, r)
		})
	}))
	app.Use(func(c fiber.Ctx) error {
		return c.SendString(c.Get("X-Seen-Path") + "|" + c.Get("X-Seen-Escaped") + "|" + c.Path() + "|" + c.OriginalURL())
	})

	for target, want := range map[string]string{
		"/items/a%2Fb?x=1": "/items/a/b|/items/a%2Fb|/items/a%2Fb|/items/a%2Fb?x=1",
		"/public/%41":      "/public/A|/public/A|/public/A|/public/A",
		"//admin/x":        "//admin/x|//admin/x|//admin/x|//admin/x",
	} {
		adaptorTestRequireRawOK(t, app, target, want)
	}
	for _, target := range []string{"/admin/x", "/a/../admin/x", "/%2e%2e/admin/x"} {
		adaptorTestRequireRawStatus(t, app, target, fiber.StatusForbidden)
	}
}

// An edit of the query alone must not route a path sent with raw bytes in its escaped spelling.
func Test_HTTPMiddleware_QueryEditKeepsPath(t *testing.T) {
	t.Parallel()
	for name, mw := range map[string]func(http.Handler) http.Handler{
		"semicolons": http.AllowQuerySemicolons,
		"query":      adaptorTestRewriteRequest(func(r *http.Request) { r.URL.RawQuery = "a=1" }),
		"no line":    adaptorTestRewriteRequest(func(r *http.Request) { r.RequestURI = "" }),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(HTTPMiddleware(mw))
			app.Get("/%C3%BCber", func(c fiber.Ctx) error { return c.SendString("escaped") })
			app.Use(func(c fiber.Ctx) error { return c.SendString(c.Path() + "|" + c.Query("a")) })

			adaptorTestRequireRawOK(t, app, "/\u00fcber?a=1&b;c", "/\u00fcber|1")
			adaptorTestRequireRawOK(t, app, "/a[1]?a=1&b;c", "/a[1]|1")
			adaptorTestRequireRawOK(t, app, "/%C3%BCber?a=1&b;c", "escaped")
		})
	}
}

// Test_HTTPMiddleware_KeepsCaseAndTrailingSlash pins that the middleware is handed the letter case and the trailing
// slash the client sent, which the router ignores by default when it matches a route: it reads the c.Path() the
// handlers behind it read. Folded the way the router folds a path for matching, a name in it such as "John" would
// reach the middleware as "john".
func Test_HTTPMiddleware_KeepsCaseAndTrailingSlash(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(HTTPMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Header.Set("X-Seen-Path", r.URL.Path)
			next.ServeHTTP(w, r)
		})
	}))
	app.Get("/users/:name", func(c fiber.Ctx) error {
		return c.SendString(c.Get("X-Seen-Path") + "|" + c.Path() + "|" + c.Params("name"))
	})

	for target, want := range map[string]string{
		"/users/John":  "/users/John|/users/John|John",
		"/USERS/John":  "/USERS/John|/USERS/John|John",
		"/Users/John/": "/Users/John/|/Users/John/|John",
	} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			adaptorTestRequireRawOK(t, app, target, want)
		})
	}
}

// Test_HTTPMiddleware_OnPrefixCoversCaseAndTrailingSlash pins what the docs recommend over a guard that compares
// r.URL.Path with the path it protects: mounted on a prefix, the middleware runs whatever the letter case and the
// trailing slash of the request, since the router that picks the route picks the middleware.
func Test_HTTPMiddleware_OnPrefixCoversCaseAndTrailingSlash(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use("/admin", HTTPMiddleware(func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
	}))
	app.Get("/admin/settings", func(c fiber.Ctx) error { return c.SendString("settings") })

	for _, target := range []string{"/admin/settings", "/admin/settings/", "/ADMIN/settings", "/Admin/Settings/"} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			adaptorTestRequireRawStatus(t, app, target, fiber.StatusForbidden)
		})
	}
}

func Test_ConvertRequest_RoutedPath(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/*", func(c fiber.Ctx) error {
		r, err := ConvertRequest(c, true)
		if err != nil {
			return err
		}
		return c.SendString(r.URL.Path + "|" + r.URL.RawPath + "|" + r.RequestURI + "|" + c.OriginalURL())
	})

	adaptorTestRequireRawOK(t, app, "/a/../public/%41%2Fb?x=1",
		"/public/A/b|/public/A%2Fb|/public/A%2Fb?x=1|/public/A%2Fb?x=1")
}

// Test_ConvertRequest_KeepsCaseAndTrailingSlash pins that the request ConvertRequest builds keeps the letter case and
// the trailing slash the client sent, as the request of an adapted middleware does.
func Test_ConvertRequest_KeepsCaseAndTrailingSlash(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/users/:name", func(c fiber.Ctx) error {
		r, err := ConvertRequest(c, true)
		if err != nil {
			return err
		}
		return c.SendString(r.URL.Path + "|" + c.Path() + "|" + c.Params("name"))
	})

	for target, want := range map[string]string{
		"/users/John":  "/users/John|/users/John|John",
		"/USERS/John":  "/USERS/John|/USERS/John|John",
		"/Users/John/": "/Users/John/|/Users/John/|John",
	} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			adaptorTestRequireRawOK(t, app, target, want)
		})
	}
}

// Test_FiberHandler_RoutesTheURL pins that a Fiber handler served from
// net/http is routed on r.URL when it differs from r.RequestURI: after an
// http.StripPrefix in front of it, and for a request built in code, which
// has no RequestURI at all.
func Test_FiberHandler_RoutesTheURL(t *testing.T) {
	t.Parallel()
	h := func(c fiber.Ctx) error { return c.SendString(c.Path() + "|" + c.OriginalURL()) }

	stripped := http.StripPrefix("/app", FiberHandler(h))
	rec := adaptorTestServe(stripped, apptest.Req(fiber.MethodGet, "/app/users/%41?x=1"))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "/users/A|/users/%41?x=1", rec.Body.String())

	built, err := http.NewRequestWithContext(context.Background(), fiber.MethodGet, "http://example.com/built/%41?x=1", http.NoBody)
	require.NoError(t, err)
	require.Empty(t, built.RequestURI)
	rec = adaptorTestServe(FiberHandler(h), built)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "/built/A|/built/%41?x=1", rec.Body.String())

	// As served by net/http, the two agree and the request line is used as is.
	rec = adaptorTestServe(FiberHandler(h), apptest.Req(fiber.MethodGet, "/served/%41?x=1"))
	require.Equal(t, "/served/A|/served/%41?x=1", rec.Body.String())
}

// Test_FiberHandler_ConnectAuthorityForm pins that a CONNECT request in the
// authority form, which net/http keeps in r.URL.Host with an empty path, is
// routed as that authority, as the parent server received it, and not as the
// "/" that r.URL.RequestURI() reads for it. The router may root the
// authority, so both spellings of c.Path() are accepted.
func Test_FiberHandler_ConnectAuthorityForm(t *testing.T) {
	t.Parallel()
	h := func(c fiber.Ctx) error { return c.SendString(c.Path() + "|" + c.Host()) }
	retarget := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.URL.Host = "other.internal:8443"
			r.Host = r.URL.Host
			next.ServeHTTP(w, r)
		})
	}

	for _, tc := range []struct {
		handler  http.Handler
		name     string
		target   string
		wantPath string
		wantHost string
	}{
		{
			name: "authority form", handler: FiberHandler(h), target: "backend.internal:443",
			wantPath: "backend.internal:443", wantHost: "backend.internal:443",
		},
		{
			// A rewrite of the authority is routed like one of the path.
			name: "rewritten authority", handler: retarget(FiberHandler(h)), target: "backend.internal:443",
			wantPath: "other.internal:8443", wantHost: "other.internal:8443",
		},
		// The net/rpc form, a CONNECT with a path, is routed by that path.
		{name: "net/rpc form", handler: FiberHandler(h), target: "/rpc", wantPath: "rpc", wantHost: "example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := adaptorTestServe(tc.handler, apptest.Req(fiber.MethodConnect, tc.target))
			require.Equal(t, http.StatusOK, rec.Code)
			gotPath, host, ok := strings.Cut(rec.Body.String(), "|")
			require.True(t, ok, rec.Body.String())
			require.Equal(t, tc.wantPath, strings.TrimPrefix(gotPath, "/"))
			require.Equal(t, tc.wantHost, host)
		})
	}
}

// Test_requestTarget pins the request line requestTarget reads for each
// shape net/http hands the adaptor: no URL, a URL with a path, and the
// authority form of CONNECT, where the target is URL.Opaque, else the Host
// header, else the URL's host, as net/http writes such a request.
func Test_requestTarget(t *testing.T) {
	t.Parallel()
	connect := func(u *url.URL, host string) *http.Request {
		return &http.Request{Method: http.MethodConnect, URL: u, Host: host}
	}

	require.Empty(t, requestTarget(&http.Request{Method: http.MethodGet}))
	require.Equal(t, "/a/b?x=1", requestTarget(&http.Request{Method: http.MethodGet, URL: &url.URL{Path: "/a/b", RawQuery: "x=1"}}))
	require.Equal(t, "/users?x=1", requestTarget(&http.Request{Method: http.MethodGet, URL: &url.URL{Path: "users", RawQuery: "x=1"}}))
	require.Equal(t, "*", requestTarget(&http.Request{Method: http.MethodOptions, URL: &url.URL{Path: "*"}}))
	require.Equal(t, "/rpc", requestTarget(connect(&url.URL{Path: "/rpc"}, "backend.internal:443")))
	require.Equal(t, "backend.internal:443", requestTarget(connect(&url.URL{Host: "backend.internal:443"}, "backend.internal:443")))
	require.Equal(t, "other.internal:8443", requestTarget(connect(&url.URL{Host: "backend.internal:443"}, "other.internal:8443")))
	require.Equal(t, "backend.internal:443", requestTarget(connect(&url.URL{Host: "backend.internal:443"}, "")))
	require.Equal(t, "opaque.internal:443", requestTarget(connect(&url.URL{Opaque: "opaque.internal:443", Host: "backend.internal:443"}, "backend.internal:443")))
}

// Test_FiberHandler_RefusesOpaqueTarget pins that a request line net/http reads as an opaque URL, a scheme with
// neither authority nor path behind it, is answered 400 as on Fiber's own server instead of routed as URL.Opaque.
func Test_FiberHandler_RefusesOpaqueTarget(t *testing.T) {
	t.Parallel()
	h := func(c fiber.Ctx) error { return c.Status(fiber.StatusTeapot).SendString(c.Path()) } // a 2xx to CONNECT has no content
	app := fiber.New()
	app.All("/*", h)

	for name, handler := range map[string]http.Handler{
		"FiberApp": FiberApp(app), "FiberHandler": FiberHandler(h), "FiberHandlerFunc": FiberHandlerFunc(h),
	} {
		for _, tc := range []struct{ method, target, wantPath string }{
			{method: fiber.MethodGet, target: "http:admin/users"},
			{method: fiber.MethodPost, target: "mailto:admin/users?q=1"},
			{method: fiber.MethodGet, target: "http:%61dmin/users"},
			{method: fiber.MethodGet, target: "http:a/../admin/users"},
			{method: fiber.MethodGet, target: "x:a//b/admin/users"},
			{method: fiber.MethodGet, target: "/admin/users", wantPath: "/admin/users"},
			{method: fiber.MethodGet, target: "http://example.com/admin/users", wantPath: "/admin/users"},
			{method: fiber.MethodGet, target: "x:/admin/users", wantPath: "/admin/users"},
			{method: fiber.MethodOptions, target: "*", wantPath: "/*"},
			{method: fiber.MethodConnect, target: "example.com:443", wantPath: "/example.com:443"},
		} {
			t.Run(name+" "+tc.method+" "+tc.target, func(t *testing.T) {
				t.Parallel()
				var seen string
				guard := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					seen = r.URL.Path
					handler.ServeHTTP(w, r)
				})
				rec := adaptorTestServe(guard, apptest.Req(tc.method, tc.target))
				if tc.wantPath == "" {
					require.Empty(t, seen)
					require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
					return
				}
				require.Equal(t, http.StatusTeapot, rec.Code)
				require.Equal(t, tc.wantPath, "/"+strings.TrimPrefix(rec.Body.String(), "/"))
				if tc.method != fiber.MethodConnect {
					require.Equal(t, tc.wantPath, "/"+strings.TrimPrefix(seen, "/"))
				}
			})
		}
	}
}

// Test_FiberHandler_RootsStrippedPath pins that a path http.StripPrefix left without its leading slash is routed
// as that path: fasthttp reads "x//h/admin/users" as the host "h" and the path "/admin/users".
func Test_FiberHandler_RootsStrippedPath(t *testing.T) {
	t.Parallel()
	h := func(c fiber.Ctx) error { return c.SendString(c.Path() + "|" + c.OriginalURL() + "|" + c.Host()) }
	app := fiber.New()
	app.All("/*", h)

	for name, handler := range map[string]http.Handler{"FiberApp": FiberApp(app), "FiberHandler": FiberHandler(h)} {
		stripped := http.StripPrefix("/api/", handler)
		for target, want := range map[string]string{
			"/api/users":                 "/users|/users|example.com",
			"/api/":                      "/|/|example.com",
			"/api/users/%41?x=1":         "/users/A|/users/%41?x=1|example.com",
			"/api/x//h/admin/users":      "/x//h/admin/users|/x//h/admin/users|example.com",
			"/api/x://h/admin/users?x=1": "/x://h/admin/users|/x://h/admin/users?x=1|example.com",
			"/api/*?owner=me&x=://":      "/*|/*?owner=me&x=://|example.com",
		} {
			t.Run(name+" "+target, func(t *testing.T) {
				t.Parallel()
				rec := adaptorTestServe(stripped, apptest.Req(fiber.MethodGet, target))
				require.Equal(t, http.StatusOK, rec.Code)
				require.Equal(t, want, rec.Body.String())
			})
		}
	}
}

// A path without its leading slash is an absolute URL to fasthttp, which loses the query of one with a bad scheme.
func Test_HTTPMiddleware_RootsStrippedPath(t *testing.T) {
	t.Parallel()
	strip := func(prefix string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler { return http.StripPrefix(prefix, next) }
	}
	opaque := func(scheme, opaque string) func(http.Handler) http.Handler {
		return adaptorTestRewriteRequest(func(r *http.Request) {
			r.URL = &url.URL{Scheme: scheme, Opaque: opaque, RawQuery: r.URL.RawQuery}
		})
	}
	for _, tc := range []struct {
		mw                 func(http.Handler) http.Handler
		name, target, want string
	}{
		{name: "plain", mw: strip("/api/"), target: "/api/notes?owner=me", want: "/notes?owner=me|/notes|me"},
		{name: "scheme in the query", mw: strip("/api/"), target: "/api/notes?owner=me&x=://", want: "/notes?owner=me&x=://|/notes|me"},
		{name: "asterisk", mw: strip("/api/"), target: "/api/*?owner=me&x=://", want: "/*?owner=me&x=://|/*|me"},
		{name: "URL as the path", mw: strip("/api/"), target: "/api/http://u:pw@h/x?owner=me", want: "/http://u:pw@h/x?owner=me|/http://u:pw@h/x|me"},
		{name: "opaque path", mw: opaque("", "notes"), target: "/api?owner=me&x=://", want: "/notes?owner=me&x=://|/notes|me"},
		{name: "opaque authority", mw: opaque("http", "//example.com/notes"), target: "/api?owner=me", want: "http://example.com/notes?owner=me|/notes|me"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(HTTPMiddleware(tc.mw))
			app.Use(func(c fiber.Ctx) error {
				return c.SendString(c.OriginalURL() + "|" + string(c.Request().URI().PathOriginal()) + "|" + c.Query("owner"))
			})
			adaptorTestRequireRawOK(t, app, tc.target, tc.want)
		})
	}
}

func Test_HTTPMiddleware_RoutesOpaqueTarget(t *testing.T) {
	t.Parallel()
	for opaque, want := range map[string]string{
		"notes": "/notes", "/notes": "/notes", "//example.com/notes": "/notes", "//example.com": "/",
	} {
		t.Run(opaque, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(HTTPMiddleware(adaptorTestRewriteRequest(func(r *http.Request) {
				r.URL = &url.URL{Scheme: "http", Opaque: opaque, RawQuery: r.URL.RawQuery}
			})))
			app.Get("/api", func(c fiber.Ctx) error { return c.SendString("the path before the rewrite") })
			app.Get(want, func(c fiber.Ctx) error { return c.SendString(c.Path() + "|" + c.Query("owner")) })
			adaptorTestRequireRawOK(t, app, "/api?owner=me", want+"|me")
		})
	}
}

// Test_HTTPMiddleware_RejectsAuthorityTarget pins that a routed target
// fasthttp would read as an authority, one that begins with "//" and holds
// "://", is refused rather than set on the request, where the next parse
// would take the host and credentials from it.
func Test_HTTPMiddleware_RejectsAuthorityTarget(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(HTTPMiddleware(func(next http.Handler) http.Handler { return next }))
	app.Use(func(c fiber.Ctx) error { return c.SendString(c.Hostname() + "|" + c.Path()) })

	adaptorTestRequireRawStatus(t, app, "//u:pw@evil.example/a:/x/..//b", fiber.StatusBadRequest)

	adaptorTestRequireRawOK(t, app, "//evil.example/a:/b", "example.com|//evil.example/a:/b")
}

func Test_ConvertRequest_RejectsAuthorityTarget(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/*", func(c fiber.Ctx) error {
		r, err := ConvertRequest(c, true)
		if err != nil {
			return err
		}
		return c.SendString(r.URL.Path + "|" + c.Hostname())
	})

	adaptorTestRequireRawStatus(t, app, "//u:pw@evil.example/a:/x/..//b", fiber.StatusBadRequest)

	adaptorTestRequireRawOK(t, app, "//evil.example/a:/b", "//evil.example/a:/b|example.com")
}

// Test_HTTPHandler_PanicRestoresRequestLine pins that the original request
// line is put back when the adapted handler panics, so the middleware that
// recovers, and anything logging afterwards, sees the request as it arrived.
func Test_HTTPHandler_PanicRestoresRequestLine(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	after := adaptorTestRecordURL(app)
	app.Use(recoverer.New())
	app.Use(HTTPHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })))

	adaptorTestRequireRawStatus(t, app, "/a/../public/%41", fiber.StatusInternalServerError)
	require.Equal(t, "/a/../public/%41", *after)
}

// forgedEscapeOutcome checks a response to "/public/%%32e%%32e/admin/x", a
// stray "%" forging the escape the router would have decoded. Which of two
// outcomes it gets depends on how the router spells a stray "%". Kept as sent,
// the path is routed as "/public/%2e%2e/admin/x" and refused, since URL.Path
// would read the segment as "..". Written as "%25" where a decoded escape
// would complete it, the path is routed as "/public/%252e%252e/admin/x", which
// holds no forged escape and is handed on as the literal name want: the body
// must then be exactly that, so it never holds a decoded "..".
func forgedEscapeOutcome(t *testing.T, fctx *fasthttp.RequestCtx, want string) {
	t.Helper()
	switch fctx.Response.StatusCode() {
	case fiber.StatusBadRequest:
	case fiber.StatusOK:
		require.Equal(t, want, string(fctx.Response.Body()))
	default:
		t.Fatalf("unexpected status %d", fctx.Response.StatusCode())
	}
}

func Test_HTTPMiddleware_RejectsForgedEscape(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(HTTPMiddleware(func(next http.Handler) http.Handler { return next }))
	app.Use(func(c fiber.Ctx) error { return c.SendString(c.Path()) })
	forgedEscapeOutcome(t, rawCtx(t, app, "/public/%%32e%%32e/admin/x"), "/public/%252e%252e/admin/x")
}

func Test_ConvertRequest_RejectsForgedEscape(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/*", func(c fiber.Ctx) error {
		r, err := ConvertRequest(c, true)
		if err != nil {
			return err
		}
		return c.SendString(r.URL.RawPath + "|" + r.URL.Path)
	})
	// net/http leaves RawPath empty when it is the escaped form of Path, as it
	// is for "/public/%252e%252e/admin/x".
	forgedEscapeOutcome(t, rawCtx(t, app, "/public/%%32e%%32e/admin/x"), "|/public/%2e%2e/admin/x")
}

// Test_Adaptor_KeepsAbsoluteFormHost pins that an adapted net/http handler sees
// the host Fiber saw. An absolute-form request line names its own host, which
// RFC 9112 Section 3.2.2 has the server use over the Host header, and
// c.Hostname() reports it; setting a routed target that is a path must not
// make fasthttp take the host from the Host header again.
func Test_Adaptor_KeepsAbsoluteFormHost(t *testing.T) {
	t.Parallel()
	const raw = "GET http://public.example/x?q=1 HTTP/1.1\r\nHost: admin.internal\r\n\r\n"
	echoHost := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.Host, "|", r.URL.Path)
	})

	t.Run("HTTPHandler", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		app.Use(func(c fiber.Ctx) error {
			require.Equal(t, "public.example", c.Hostname())
			return c.Next()
		})
		app.Get("/x", HTTPHandler(echoHost))
		fctx := rawLine(t, app, raw)
		require.Equal(t, fiber.StatusOK, fctx.Response.StatusCode())
		require.Equal(t, "public.example|/x", string(fctx.Response.Body()))
	})

	t.Run("ConvertRequest", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		app.Get("/x", func(c fiber.Ctx) error {
			r, err := ConvertRequest(c, true)
			if err != nil {
				return err
			}
			return c.SendString(r.Host + "|" + c.Hostname())
		})
		fctx := rawLine(t, app, raw)
		require.Equal(t, fiber.StatusOK, fctx.Response.StatusCode())
		require.Equal(t, "public.example|public.example", string(fctx.Response.Body()))
	})

	t.Run("HTTPMiddleware", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		var seen string
		app.Use(HTTPMiddleware(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen = strings.Clone(r.Host) // r is only valid during the call
				next.ServeHTTP(w, r)
			})
		}))
		app.Get("/x", func(c fiber.Ctx) error { return c.SendString(c.Hostname()) })
		fctx := rawLine(t, app, raw)
		require.Equal(t, fiber.StatusOK, fctx.Response.StatusCode())
		require.Equal(t, "public.example", seen)
		require.Equal(t, "public.example", string(fctx.Response.Body()))
	})
}

func Test_HTTPMiddleware_KeepsHostSetInFront(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		edit func(r *http.Request)
		want string
	}{
		"untouched": {edit: func(*http.Request) {}, want: "set.example|example.com"},
		"path":      {edit: func(r *http.Request) { r.URL.Path = "/y" }, want: "set.example|example.com"},
		"host":      {edit: func(r *http.Request) { r.Host = "mw.example" }, want: "mw.example|mw.example"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Request().Header.SetHost("set.example")
				return c.Next()
			})
			app.Use(HTTPMiddleware(adaptorTestRewriteRequest(tc.edit)))
			app.Use(func(c fiber.Ctx) error {
				return c.SendString(string(c.Request().Header.Host()) + "|" + c.Host())
			})
			adaptorTestRequireRawOK(t, app, "/x", tc.want)
		})
	}
}

// Test_HTTPMiddleware_ForwardsQueryAsSent pins that a net/http middleware sees
// the query the client sent although a Fiber handler before it read the
// arguments, which fasthttp would otherwise serialize again ("%20" as "+",
// ";" as "%3B") and so break a signed URL.
func Test_HTTPMiddleware_ForwardsQueryAsSent(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		_ = c.Query("a")
		return c.Next()
	})
	var rawQuery string
	app.Use(HTTPMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rawQuery = strings.Clone(r.URL.RawQuery) // r is only valid during the call
			next.ServeHTTP(w, r)
		})
	}))
	app.Get("/x", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) })

	adaptorTestRequireRawStatus(t, app, "/x?a=%20b&c=;d&sig=AbC%2F", fiber.StatusNoContent)
	require.Equal(t, "a=%20b&c=;d&sig=AbC%2F", rawQuery)
}

// Test_FiberHandler_RoutesRawBytes pins that a Fiber handler served from
// net/http routes the request line the client sent, as Fiber served directly
// would: r.URL.RequestURI() escapes a raw byte of UTF-8 or a "|", so routing it
// answered 404 for "/über" and handed parameters back escaped.
func Test_FiberHandler_RoutesRawBytes(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/über", func(c fiber.Ctx) error { return c.SendString("static|" + c.Path()) })
	app.Get("/p/:name", func(c fiber.Ctx) error { return c.SendString(c.Params("name")) })
	h := FiberApp(app)

	for target, want := range map[string]string{
		"/über":   "static|/über",
		"/p/a|b":  "a|b",
		"/p/café": "café",
		"/p/%41":  "A",
	} {
		rec := adaptorTestServe(h, apptest.Req(fiber.MethodGet, target))
		require.Equal(t, http.StatusOK, rec.Code, target)
		require.Equal(t, want, rec.Body.String(), target)
	}
}

// Test_FiberHandler_RoutesAHashAsNetHTTPReadsIt pins that a "#" in the request line reaches Fiber as the byte of the
// path or query net/http read it as, in either line the adapters route, where fasthttp would end the path there.
func Test_FiberHandler_RoutesAHashAsNetHTTPReadsIt(t *testing.T) {
	t.Parallel()
	describe := func(c fiber.Ctx) error { return c.SendString(c.Path() + "|" + c.Query("q")) }
	app := fiber.New()
	app.Use(describe)
	readBy := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Read", r.URL.EscapedPath()+"|"+r.URL.Query().Get("q"))
			next.ServeHTTP(w, r)
		})
	}
	served := []struct {
		handler      http.Handler
		name, before string
	}{
		{name: "FiberApp", handler: readBy(FiberApp(app))},
		{name: "FiberHandler", handler: readBy(FiberHandler(describe))},
		{name: "FiberHandlerFunc", handler: readBy(FiberHandlerFunc(describe))},
		{name: "rewritten URL", before: "/api", handler: http.StripPrefix("/api", readBy(FiberApp(app)))},
		{name: "absolute form", before: "http://example.com", handler: readBy(FiberApp(app))},
	}

	for target, want := range map[string]string{
		"/admin#x":             "/admin%23x|",
		"/admin#":              "/admin%23|",
		"/admin#.css?q=1":      "/admin%23.css|1",
		"/admin#?q=1":          "/admin%23|1",
		"/admin?q=1#x":         "/admin|1#x",
		"/admin?q=1#&q=2":      "/admin|1#",
		"/admin?p=1#&q=2":      "/admin|2",
		"/admin%23x?q=1%23x":   "/admin%23x|1#x",
		"//x/admin/data#frag":  "//x/admin/data%23frag|",
		"//x/admin/data#a://b": "//x/admin/data%23a://b|",
	} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			for _, s := range served {
				rec := adaptorTestServe(s.handler, apptest.Req(fiber.MethodGet, s.before+target))
				require.Equal(t, http.StatusOK, rec.Code, s.name)
				require.Equal(t, want, rec.Body.String(), s.name)
				require.Equal(t, rec.Header().Get("X-Read"), rec.Body.String(), "%s: Fiber routed another request than net/http read", s.name)
			}
		})
	}

	t.Run("guard in front", func(t *testing.T) {
		t.Parallel()
		guarded := fiber.New()
		guarded.Get("/public", func(c fiber.Ctx) error { return c.SendString("public") })
		guarded.Get("/admin/users", func(c fiber.Ctx) error { return c.SendString("users") })
		next := FiberApp(guarded)
		guard := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if checked := strings.ToLower(path.Clean(r.URL.Path)); checked == "/admin" || strings.HasPrefix(checked, "/admin/") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})

		for target, want := range map[string]string{
			"/public":                      "public",
			"/admin/users":                 "",
			"/public/%2e%2e/admin/users":   "",
			"/admin/users%23/../../public": "public",
			"/admin/users#/../../public":   "public",
			"/admin/users#.css":            "",
			"/admin/users?#/../../public":  "",
		} {
			rec := adaptorTestServe(guard, apptest.Req(fiber.MethodGet, target))
			require.Equal(t, want, rec.Body.String(), target)
		}
	})
}

// Test_FiberHandler_DotSegments pins that a path is routed only if net/http resolves its dot segments as Fiber does, so that
// a handler in front picks its requests by the path Fiber routes. http.ServeMux takes an escaped dot segment for a name,
// and any for a CONNECT request, and path.Clean drops empty segments first and reads a URL.Path that holds "%2F" as "/".
func Test_FiberHandler_DotSegments(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { return c.Status(fiber.StatusTeapot).SendString(c.Path()) }) // a 2xx to CONNECT has no content
	h := FiberApp(app)
	for _, tc := range []struct {
		method, target, routed string // routed is empty for a request answered with 400
	}{
		{target: "/a/../b", routed: "/b"},
		{target: "/a/./b/.", routed: "/a/b/"},
		{target: "/../../a", routed: "/a"},
		{target: "/a/../b//c", routed: "/b//c"},
		{target: "/a%2Fb/./c", routed: "/a%2Fb/c"},
		{target: "/a%23/../b", routed: "/b"},
		{target: "/..a/.b/c../...", routed: "/..a/.b/c../..."},
		{target: "/%2ea/b%2e%2e/%2e%2e%2e", routed: "/.a/b../..."},
		{target: "/a?next=/x/%2e%2e//..", routed: "/a"},
		{method: fiber.MethodConnect, target: "/a//.b", routed: "/a//.b"},

		{target: "/a/%2e%2e/b"},
		{target: "/a/%2E./b"},
		{target: "/a/.%2e"},
		{target: "/%2e/b"},
		{target: "/b%2F.."},
		{target: "/b%2f../c"},
		{target: "/a/..%2Fb"},
		{target: "/a/.%2Fb"},
		{target: "/a//../b"},
		{target: "//../b"},
		{target: "/b/c////../../.."},
		{target: "/a/b%2Fc/../../d"},
		{method: fiber.MethodConnect, target: "/a/../b"},
		{method: fiber.MethodConnect, target: "/a/."},
	} {
		t.Run(strings.TrimSpace(tc.method+" "+tc.target), func(t *testing.T) {
			t.Parallel()
			req := apptest.Req(fiber.MethodGet, tc.target)
			req.Method = cmp.Or(tc.method, req.Method)
			rec := adaptorTestServe(h, req)
			if tc.routed == "" {
				require.Equal(t, http.StatusBadRequest, rec.Code)
				return
			}
			require.Equal(t, http.StatusTeapot, rec.Code)
			require.Equal(t, tc.routed, rec.Body.String())
		})
	}

	t.Run("rewritten URL", func(t *testing.T) {
		t.Parallel()
		stripped := http.StripPrefix("/api", h)
		rec := adaptorTestServe(stripped, apptest.Req(fiber.MethodGet, "/api/a/../b"))
		require.Equal(t, "/b", rec.Body.String())
		rec = adaptorTestServe(stripped, apptest.Req(fiber.MethodGet, "/api/a/%2e%2e/b"))
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})
}

// Test_HTTPMiddleware_ServesEscapedSlash pins the documented way to serve a
// name holding "%2F", which HTTPHandler answers with 404: a net/http handler
// wrapped as a middleware that does not call next reads it, escaped slash
// included, from URL.EscapedPath().
func Test_HTTPMiddleware_ServesEscapedSlash(t *testing.T) {
	t.Parallel()
	repos := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, r.URL.EscapedPath()) })
	app := fiber.New()
	app.Use("/repos", HTTPMiddleware(func(http.Handler) http.Handler { return repos }))
	app.Get("/handler/*", HTTPHandler(repos))

	adaptorTestRequireRawOK(t, app, "/repos/group%2Fproject", "/repos/group%2Fproject")

	adaptorTestRequireRawStatus(t, app, "/handler/group%2Fproject", fiber.StatusNotFound)
}

// Test_HTTPHandler_FileServerOneSpelling pins that a path reaches a net/http handler under one spelling: the router
// keeps "/R&D" and "/R%26D" apart and a middleware mounted on one does not run for the other, but http.FileServer
// decodes both into the same directory.
func Test_HTTPHandler_FileServerOneSpelling(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, dir := range []string{"R&D", "café", "user@corp", "my dir"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(root, dir, "data.txt"), []byte("data"), 0o600))
	}

	for _, tc := range []struct {
		guarded     map[string]int // target -> status with the guard
		name, guard string
	}{
		{name: "sub-delim", guard: "/R&D", guarded: map[string]int{"/R&D/data.txt": fiber.StatusForbidden, "/R%26D/data.txt": fiber.StatusNotFound, "/R%26d/data.txt": fiber.StatusNotFound}},
		{name: "at sign", guard: "/user@corp", guarded: map[string]int{"/user@corp/data.txt": fiber.StatusForbidden, "/user%40corp/data.txt": fiber.StatusNotFound}},
		{name: "non-ASCII", guard: "/caf%C3%A9", guarded: map[string]int{"/caf%C3%A9/data.txt": fiber.StatusForbidden, "/café/data.txt": fiber.StatusNotFound, "/caf%c3%a9/data.txt": fiber.StatusForbidden}},
		{name: "raw non-ASCII", guard: "/café", guarded: map[string]int{"/café/data.txt": fiber.StatusForbidden}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, register := range []func(*fiber.App){
				func(app *fiber.App) { app.Use(HTTPHandler(http.FileServer(http.Dir(root)))) },
				func(app *fiber.App) { app.Use(HTTPHandlerFunc(http.FileServer(http.Dir(root)).ServeHTTP)) },
				func(app *fiber.App) { app.Use(http.FileServer(http.Dir(root))) }, // registered directly
			} {
				app := fiber.New()
				app.Use(tc.guard, denyAll)
				register(app)
				for target, status := range tc.guarded {
					adaptorTestRequireRawStatus(t, app, target, status)
				}
			}
		})
	}

	t.Run("unguarded", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		app.Use(HTTPHandler(http.FileServer(http.Dir(root))))
		for _, target := range []string{"/caf%C3%A9/data.txt", "/my%20dir/data.txt", "/R&D/data.txt", "/user@corp/data.txt"} {
			adaptorTestRequireRawOK(t, app, target, "data")
		}
		// the spellings the router keeps apart from those are refused
		for _, target := range []string{"/R%26D/data.txt", "/user%40corp/data.txt", "/café/data.txt"} {
			adaptorTestRequireRawStatus(t, app, target, fiber.StatusNotFound)
		}
	})

	t.Run("unescape path", func(t *testing.T) {
		t.Parallel()
		app := fiber.New(fiber.Config{UnescapePath: true})
		app.Use("/R&D", denyAll)
		app.Use(HTTPHandler(http.FileServer(http.Dir(root))))
		for _, target := range []string{"/R&D/data.txt", "/R%26D/data.txt"} {
			adaptorTestRequireRawStatus(t, app, target, fiber.StatusForbidden)
		}
		adaptorTestRequireRawOK(t, app, "/caf%C3%A9/data.txt", "data")
	})
}

var (
	// strayPercentTargets hold a "%" that begins no escape in their path, which net/http's server answers 400 for.
	strayPercentTargets = []string{"/%", "/%zz", "/a%2", "/%4", "/100%/x", "/a%zz/b%41", "/100%25/x%", "/files/a%2Fb%"}
	// escapedPercentTargets hold none: a "%" in them begins an escape or is in the query, which net/http reads as it is.
	escapedPercentTargets = []string{"/%25", "/100%25/x", "/a%41", "/ok?x=%zz", "/ok?%", "/ok?x=%&y=%2"}
)

// netHTTPRefuses reports whether net/http's server answers a request for target with 400 Bad Request, which it does when it
// cannot read the request line: it reads it with http.ReadRequest.
func netHTTPRefuses(target string) bool {
	_, err := http.ReadRequest(bufio.NewReader(strings.NewReader(fiber.MethodGet + " " + target + " HTTP/1.1\r\nHost: example.com\r\n\r\n")))
	return err != nil
}

// Test_StrayPercentTargets pins the tables of the tests below to net/http: the ones that hold a stray "%" are the ones its
// server refuses.
func Test_StrayPercentTargets(t *testing.T) {
	t.Parallel()
	for _, target := range strayPercentTargets {
		require.True(t, netHTTPRefuses(target), target)
	}
	for _, target := range escapedPercentTargets {
		require.False(t, netHTTPRefuses(target), target)
	}
}

// Test_HTTPHandler_StrayPercent pins that a net/http handler is answered 400 for a path whose "%" begins no escape, as
// net/http's own server answers it, rather than handed the "%25" Routed writes for it, and that one whose "%" begins an
// escape, or sits in the query, is handed on.
func Test_HTTPHandler_StrayPercent(t *testing.T) {
	t.Parallel()
	describe := http.HandlerFunc(describeURL)
	for name, register := range map[string]func(*fiber.App){
		"HTTPHandler":            func(app *fiber.App) { app.Use(HTTPHandler(describe)) },
		"HTTPHandlerFunc":        func(app *fiber.App) { app.Use(HTTPHandlerFunc(describeURL)) },
		"HTTPHandlerWithContext": func(app *fiber.App) { app.Use(HTTPHandlerWithContext(describe)) },
		"registered directly":    func(app *fiber.App) { app.Use(describe) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			register(app)
			for _, target := range strayPercentTargets {
				adaptorTestRequireRawStatus(t, app, target, fiber.StatusBadRequest)
			}
			for target, want := range map[string]string{
				"/%25":          "/%||/%25",
				"/100%25/x":     "/100%/x||/100%25/x",
				"/a%41":         "/aA||/aA",
				"/ok?x=%zz":     "/ok||/ok?x=%zz",
				"/ok?%":         "/ok||/ok?%",
				"/ok?x=%&y=%2":  "/ok||/ok?x=%&y=%2",
				"/100%25/x?y=%": "/100%/x||/100%25/x?y=%",
			} {
				adaptorTestRequireRawOK(t, app, target, want)
			}
		})
	}

	// The router decodes every escape under UnescapePath: "/100%" and "/100%25" are one path to a middleware, and to the handler.
	t.Run("unescape path", func(t *testing.T) {
		t.Parallel()
		app := fiber.New(fiber.Config{UnescapePath: true})
		app.Use(HTTPHandler(describe))
		for _, target := range []string{"/100%/x", "/100%25/x"} {
			adaptorTestRequireRawOK(t, app, target, "/100%/x||/100%25/x")
		}
	})
}

// Test_HTTPHandler_StrayPercentGuard pins that no spelling of a name reaches a file server unguarded: the router keeps
// "/100%" and "/100%25" apart, so a middleware mounted on one does not run for the other, but http.FileServer serves the
// same directory for both, which net/http's own server never lets happen by refusing the first.
func Test_HTTPHandler_StrayPercentGuard(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "100%"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, "100%", "data.txt"), []byte("data"), 0o600))

	for name, register := range map[string]func(*fiber.App){
		"HTTPHandler":            func(app *fiber.App) { app.Use(HTTPHandler(http.FileServer(http.Dir(root)))) },
		"HTTPHandlerFunc":        func(app *fiber.App) { app.Use(HTTPHandlerFunc(http.FileServer(http.Dir(root)).ServeHTTP)) },
		"HTTPHandlerWithContext": func(app *fiber.App) { app.Use(HTTPHandlerWithContext(http.FileServer(http.Dir(root)))) },
		"registered directly":    func(app *fiber.App) { app.Use(http.FileServer(http.Dir(root))) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use("/100%25", denyAll)
			register(app)
			adaptorTestRequireRawStatus(t, app, "/100%25/data.txt", fiber.StatusForbidden)
			adaptorTestRequireRawStatus(t, app, "/100%/data.txt", fiber.StatusBadRequest)

			unguarded := fiber.New()
			register(unguarded)
			adaptorTestRequireRawOK(t, unguarded, "/100%25/data.txt", "data")
		})
	}
}

// Test_HTTPMiddleware_StrayPercent pins that a net/http middleware is answered 400 for a path whose "%" begins no escape, as
// it is for a handler.
func Test_HTTPMiddleware_StrayPercent(t *testing.T) {
	t.Parallel()
	t.Run("default", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		app.Use(HTTPMiddleware(func(next http.Handler) http.Handler { return next }))
		app.Use(func(c fiber.Ctx) error { return c.SendString(c.Path()) })
		for _, target := range strayPercentTargets {
			adaptorTestRequireRawStatus(t, app, target, fiber.StatusBadRequest)
		}
		for target, want := range map[string]string{"/100%25/x": "/100%25/x", "/a%41": "/aA", "/ok?x=%zz": "/ok", "/%25": "/%25"} {
			adaptorTestRequireRawOK(t, app, target, want)
		}
	})

	t.Run("unescape path", func(t *testing.T) {
		t.Parallel()
		app := fiber.New(fiber.Config{UnescapePath: true})
		app.Use(HTTPMiddleware(func(next http.Handler) http.Handler { return next }))
		app.Use(func(c fiber.Ctx) error { return c.SendString(c.Path()) })
		for _, target := range []string{"/100%/x", "/100%25/x"} {
			adaptorTestRequireRawOK(t, app, target, "/100%/x")
		}
	})
}

// Test_ConvertRequest_StrayPercent pins that a request is not converted for a path whose "%" begins no escape, as for a
// handler: its URL.Path would read "/100%" for both spellings, "/100%" and "/100%25", which the router keeps apart.
func Test_ConvertRequest_StrayPercent(t *testing.T) {
	t.Parallel()
	for name, config := range map[string]fiber.Config{"default": {}, "unescape path": {UnescapePath: true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(config)
			app.Get("/*", func(c fiber.Ctx) error {
				r, err := ConvertRequest(c, true)
				if err != nil {
					return err
				}
				return c.SendString(r.URL.Path + "|" + r.RequestURI)
			})
			if !config.UnescapePath {
				for _, target := range strayPercentTargets {
					adaptorTestRequireRawStatus(t, app, target, fiber.StatusBadRequest)
				}
				for target, want := range map[string]string{"/100%25/x": "/100%/x|/100%25/x", "/a%41": "/aA|/aA", "/ok?x=%zz": "/ok|/ok?x=%zz"} {
					adaptorTestRequireRawOK(t, app, target, want)
				}
				return
			}
			for _, target := range []string{"/100%/x", "/100%25/x"} {
				adaptorTestRequireRawOK(t, app, target, "/100%/x|/100%25/x")
			}
		})
	}
}

// Test_HTTPHandler_ConnectAuthorityForm pins that the authority form of CONNECT, which holds no path, is not refused for its
// spelling: an IPv6 literal holds "[" and "]", which a path sent with them is answered 404 for (see
// Test_HTTPHandler_FileServerOneSpelling). A target that does hold a path is judged as one.
func Test_HTTPHandler_ConnectAuthorityForm(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot) // a 2xx to CONNECT has no content
		describeURL(w, r)
	})))

	for _, tc := range []struct {
		name, target, want string
		status             int
	}{
		{"host and port", "example.com:443", "/example.com:443||/example.com:443", fiber.StatusTeapot},
		{"IPv6 literal", "[::1]:443", "/[::1]:443||/%5B::1%5D:443", fiber.StatusTeapot},
		{"with a path", "[::1]:443/x", "", fiber.StatusNotFound},
		{"no authority, a byte of UTF-8", "\u00fcber", "", fiber.StatusNotFound},
		{"no authority, brackets", "a[1]", "", fiber.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fctx := rawLine(t, app, fiber.MethodConnect+" "+tc.target+" HTTP/1.1\r\nHost: example.com\r\n\r\n")
			require.Equal(t, tc.status, fctx.Response.StatusCode())
			if tc.status == fiber.StatusTeapot {
				require.Equal(t, tc.want, string(fctx.Response.Body()))
			}
		})
	}
}

func Test_HTTPHandler_SeesOverriddenMethod(t *testing.T) {
	t.Parallel()
	method := func(w http.ResponseWriter, r *http.Request) {
		_, err := w.Write([]byte(r.Method))
		assert.NoError(t, err)
	}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		if m := c.Get("X-HTTP-Method-Override"); m != "" {
			c.Method(m)
		}
		return c.Next()
	})
	app.Get("/notes", HTTPHandlerFunc(method))
	app.Post("/notes", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusUnauthorized) }, HTTPHandlerFunc(method))
	app.Get("/direct", method)

	for _, target := range []string{"/notes", "/direct"} {
		fctx := rawLine(t, app, "POST "+target+" HTTP/1.1\r\nHost: x\r\nX-HTTP-Method-Override: GET\r\nContent-Length: 0\r\n\r\n")
		require.Equal(t, fiber.StatusOK, fctx.Response.StatusCode(), target)
		require.Equal(t, fiber.MethodGet, string(fctx.Response.Body()), target)
	}
}

// Test_HTTPHandler_ConnectNoAuthorityIsGuarded pins that a CONNECT target that is no host and port is not taken for the
// authority form: "CONNECT über.txt" is routed as a raw "/über.txt", which a middleware mounted on "/%C3%BCber.txt" does not
// run for, while a file server reads both as the one name that middleware guards.
func Test_HTTPHandler_ConnectNoAuthorityIsGuarded(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "über.txt"), []byte("data"), 0o600))

	for name, register := range map[string]func(*fiber.App){
		"HTTPHandler":                  func(app *fiber.App) { app.Use(HTTPHandler(http.FileServer(http.Dir(root)))) },
		"net/http registered directly": func(app *fiber.App) { app.Use(http.FileServer(http.Dir(root))) },
		"fasthttp registered directly": func(app *fiber.App) { app.Use(fasthttp.FSHandler(root, 0)) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			served := fiber.New()
			register(served)
			adaptorTestRequireRawOK(t, served, "/%C3%BCber.txt", "data")

			app := fiber.New()
			app.Use("/%C3%BCber.txt", denyAll)
			register(app)
			adaptorTestRequireRawStatus(t, app, "/%C3%BCber.txt", fiber.StatusForbidden)
			for _, target := range []string{"/über.txt", "über.txt"} {
				fctx := rawLine(t, app, fiber.MethodConnect+" "+target+" HTTP/1.1\r\nHost: example.com\r\n\r\n")
				require.Equal(t, fiber.StatusNotFound, fctx.Response.StatusCode(), target)
			}
		})
	}
}
