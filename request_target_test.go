package fiber

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// serveRaw runs app on the request raw, read off the wire, and returns the answer's body.
func serveRaw(t *testing.T, app *App, raw string) (status int, body string) { //nolint:nonamedreturns // names tell the two results apart
	t.Helper()
	fctx := wireRequestCtx(t, raw, nil)
	app.Handler()(fctx)
	return fctx.Response.StatusCode(), string(fctx.Response.Body())
}

func Test_Ctx_RequestTarget_OriginForm(t *testing.T) {
	t.Parallel()
	app := New()
	app.Use(func(c Ctx) error {
		return c.SendString(c.Host() + "|" + c.Hostname() + "|" + c.Path() + "|" + c.OriginalURL() + "|" + c.BaseURL() + "|" + c.Query("x"))
	})

	for _, tc := range []struct{ name, raw, want string }{
		// a target that begins with "/" is a path whatever its query holds (RFC 9112 Section 3.2.1)
		{
			"query with ://", "GET //internal.example.com/data?x=:// HTTP/1.1\r\nHost: other.example\r\n\r\n",
			"other.example|other.example|//internal.example.com/data|//internal.example.com/data?x=://|http://other.example|://",
		},
		{
			"query with a URL", "GET //internal.example.com/data?next=http://a HTTP/1.1\r\nHost: other.example\r\n\r\n",
			"other.example|other.example|//internal.example.com/data|//internal.example.com/data?next=http://a|http://other.example|",
		},
		{
			"path with ://", "GET //a/b://c HTTP/1.1\r\nHost: other.example:8080\r\n\r\n",
			"other.example:8080|other.example|//a/b://c|//a/b://c|http://other.example:8080|",
		},
		{"HTTP/1.0 without Host", "GET //admin/x HTTP/1.0\r\n\r\n", "||//admin/x|//admin/x|http://|"},
		// controls
		{
			"plain target", "GET /data HTTP/1.1\r\nHost: other.example\r\n\r\n",
			"other.example|other.example|/data|/data|http://other.example|",
		},
		{
			"plain target with ://", "GET /data?x=:// HTTP/1.1\r\nHost: other.example\r\n\r\n",
			"other.example|other.example|/data|/data?x=://|http://other.example|://",
		},
		{
			"double slash without ://", "GET //a/b HTTP/1.1\r\nHost: other.example\r\n\r\n",
			"other.example|other.example|//a/b|//a/b|http://other.example|",
		},
		{
			"absolute-form", "GET http://internal.example.com/data?x=1 HTTP/1.1\r\nHost: other.example\r\n\r\n",
			"internal.example.com|internal.example.com|/data|http://internal.example.com/data?x=1|http://internal.example.com|1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			status, body := serveRaw(t, app, tc.raw)
			require.Equal(t, StatusOK, status)
			require.Equal(t, tc.want, body)
		})
	}
}

func Test_Redirect_Back_RequestTargetWithAuthorityLookalike(t *testing.T) {
	t.Parallel()
	app := New()
	app.Use(func(c Ctx) error { return c.Redirect().Back("/home") })

	for _, tc := range []struct{ name, target, want string }{
		{"lookalike", "//other.example/back?x=://", "/home"},
		{"plain", "/back?x=://", "/home"},
		{"same origin", "/back", "http://other.example/page"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			host := "victim.example"
			if tc.name == "same origin" {
				host = "other.example"
			}
			fctx := wireRequestCtx(t, "GET "+tc.target+" HTTP/1.1\r\nHost: "+host+"\r\nReferer: http://other.example/page\r\n\r\n", nil)
			app.Handler()(fctx)
			require.Equal(t, StatusSeeOther, fctx.Response.StatusCode())
			require.Equal(t, tc.want, string(fctx.Response.Header.Peek(HeaderLocation)))
		})
	}
}

// Test_Ctx_RequestTarget_OriginForm_AfterSendFile pins that SendFile, which puts the request line back once it has
// served the file, leaves it read as the path it is: the host stays the Host header.
func Test_Ctx_RequestTarget_OriginForm_AfterSendFile(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "f.txt")
	require.NoError(t, os.WriteFile(file, []byte("f"), 0o600))

	for _, tc := range []struct{ target, path string }{
		{"//internal.example.com/data?x=://", "//internal.example.com/data"},
		{"//a/b://c", "//a/b://c"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			t.Parallel()
			app := New()
			var before, after string
			app.Use(func(c Ctx) error {
				before = c.Host() + "|" + c.Hostname() + "|" + c.Path() + "|" + c.OriginalURL()
				if err := c.SendFile(file); err != nil {
					return err
				}
				after = c.Host() + "|" + c.Hostname() + "|" + c.Path() + "|" + c.OriginalURL()
				return nil
			})
			status, body := serveRaw(t, app, "GET "+tc.target+" HTTP/1.1\r\nHost: other.example\r\n\r\n")
			require.Equal(t, StatusOK, status)
			require.Equal(t, "f", body)
			require.Equal(t, "other.example|other.example|"+tc.path+"|"+tc.target, before)
			require.Equal(t, before, after)
		})
	}
}

// Test_Ctx_RequestTarget_OriginForm_InvalidHost pins that a Host header fasthttp cannot parse names no host: the
// request has none, as without the header, and the first segment of its path is not taken for one (fasthttp answers
// 400 to a plain target with such a header). The request is not blanked either: it is routed as the path it is.
func Test_Ctx_RequestTarget_OriginForm_InvalidHost(t *testing.T) {
	t.Parallel()
	app := New()
	app.Use(func(c Ctx) error { return c.SendString(c.Host() + "|" + c.Path() + "|" + c.OriginalURL()) })

	for _, host := range []string{"bad[host", "a:b:c", "example.com:abc"} {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			status, body := serveRaw(t, app, "GET //admin/x?a=:// HTTP/1.1\r\nHost: "+host+"\r\n\r\n")
			require.Equal(t, StatusOK, status)
			require.Equal(t, "|//admin/x|//admin/x?a=://", body)
		})
	}
}

func Test_Ctx_FullURL_RequestTargetForms(t *testing.T) {
	t.Parallel()
	app := New()
	app.Use(func(c Ctx) error { return c.Status(StatusTeapot).SendString(c.FullURL()) })

	for _, tc := range []struct{ name, line, host, want string }{
		{"origin-form", "GET /a/../search?q=fiber", "example.com", "http://example.com/a/../search?q=fiber"},
		{"origin-form with //", "GET //search", "example.com", "http://example.com//search"},
		{
			"origin-form with a URL in the query", "GET /search?next=http://example.org/", "example.com",
			"http://example.com/search?next=http://example.org/",
		},
		{"absolute-form", "GET http://example.com/search?q=fiber", "example.com", "http://example.com/search?q=fiber"},
		{
			"absolute-form with a host for a scheme", "GET x.example.org://example.com/search?q=fiber", "example.com",
			"http://example.com/search?q=fiber",
		},
		{"absolute-form with a port", "GET http://example.com:8080/a", "example.com", "http://example.com:8080/a"},
		{"absolute-form with userinfo", "GET http://u:p@example.com/a", "example.com", "http://example.com/a"},
		{"absolute-form with another host", "GET http://example.org/a", "example.com", "http://example.org/a"},
		{"absolute-form without a path", "GET http://example.com", "example.com", "http://example.com"},
		{
			"absolute-form with a query only", "GET http://example.com?next=http://example.org/", "example.com",
			"http://example.com?next=http://example.org/",
		},
		{"asterisk-form", "OPTIONS *", "example.com", "http://example.com"},
		{"authority-form", "CONNECT example.com:443", "example.com:443", "http://example.com:443"},
		// fasthttp lets a CONNECT target that is not an authority through, and none of it may run on from the host
		{"CONNECT with a host suffix", "CONNECT .example.org/search", "example.com", "http://example.com"},
		{"CONNECT with an at sign", "CONNECT @example.org/search", "example.com", "http://example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			status, body := serveRaw(t, app, tc.line+" HTTP/1.1\r\nHost: "+tc.host+"\r\n\r\n")
			require.Equal(t, StatusTeapot, status) // a 2xx to CONNECT has no content
			require.Equal(t, tc.want, body)
		})
	}

	// fasthttp refuses a "://" behind anything but a scheme on the wire; a handler can still set such a target
	c := apptest.Ctx(t, app)
	c.Request().Header.SetHost("example.com")
	c.Request().SetRequestURI("example.org/a://b/search")
	require.Equal(t, "http://example.com", c.FullURL())
}

// Test_InvalidHost pins that a Host field value no URI can hold is answered 400 (RFC 9112 Section 3.2) by either
// request handler, and that everything RFC 3986 Section 3.2.2 allows is served.
func Test_InvalidHost(t *testing.T) {
	t.Parallel()
	handler := func(c Ctx) error { return c.SendString(c.Host()) }
	app, custom := New(), NewWithCustomCtx(func(app *App) CustomCtx { return &customCtx{DefaultCtx: *NewDefaultCtx(app)} })
	app.Use(handler)
	custom.Use(handler)

	for host, status := range map[string]int{
		"m\u00fcnchen.example": StatusBadRequest, "a\"b.example": StatusBadRequest, "a<b.example": StatusBadRequest,
		"a>b.example": StatusBadRequest, "[fe80::1%25eth0]": StatusBadRequest, "[fe80::1%25eth0]:80": StatusBadRequest,
		"example.com": StatusOK, "EXAMPLE.com.:8080": StatusOK, "example.com:": StatusOK, "my_svc~1.example": StatusOK,
		"a!$&'()*+,;=b": StatusOK, "m%C3%BCnchen.example": StatusOK, "[2001:DB8::1]:443": StatusOK, "127.0.0.1": StatusOK,
	} {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			raw := "GET / HTTP/1.1\r\nHost: " + host + "\r\n\r\n"
			got, _ := serveRaw(t, app, raw)
			require.Equal(t, status, got)
			got, _ = serveRaw(t, custom, raw)
			require.Equal(t, status, got)
		})
	}

	status, body := serveRaw(t, app, "GET http://example.com/ HTTP/1.1\r\nHost: a<b\r\n\r\n")
	require.Equal(t, StatusOK, status, "the Host of an absolute-form request is ignored (RFC 9112 Section 3.2.2)")
	require.Equal(t, "example.com", body)
}

// Test_Connect_Host pins that the authority a CONNECT request names is its host, whatever the Host header says
// (RFC 9112 Section 3.3), and that a target that is no authority leaves the Host header in place.
func Test_Connect_Host(t *testing.T) {
	t.Parallel()
	app := New()
	app.Use(func(c Ctx) error { return c.Status(StatusTeapot).SendString(c.Host() + "|" + c.Hostname()) })

	for target, want := range map[string]string{
		"Evil.example:443":  "evil.example:443|evil.example",
		"[2001:db8::1]:443": "[2001:db8::1]:443|[2001:db8::1]",
		"/rpc":              "example.com|example.com",
	} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			_, body := serveRaw(t, app, "CONNECT "+target+" HTTP/1.1\r\nHost: example.com\r\n\r\n")
			require.Equal(t, want, body)
		})
	}
}

// Test_Connect_Port pins that a CONNECT to an authority without a port from 1 to 65535 is answered 400 (RFC 9110
// Section 9.3.6), and that a target that is no authority is routed as a path.
func Test_Connect_Port(t *testing.T) {
	t.Parallel()
	handler := func(c Ctx) error { return c.SendStatus(StatusTeapot) }
	app, custom := New(), NewWithCustomCtx(func(app *App) CustomCtx { return &customCtx{DefaultCtx: *NewDefaultCtx(app)} })
	app.Use(handler)
	custom.Use(handler)

	for target, status := range map[string]int{
		"example.com": StatusBadRequest, "example.com:": StatusBadRequest, "example.com:0": StatusBadRequest,
		"example.com:65536": StatusBadRequest, "example.com:abc": StatusBadRequest, "example.com:80:80": StatusBadRequest,
		"[::1]": StatusBadRequest, "[::1]:": StatusBadRequest, "[::1]:0": StatusBadRequest, "[::1]:abc": StatusBadRequest,
		"[::1]443": StatusBadRequest, "example.com:1": StatusTeapot, "example.com:65535": StatusTeapot,
		"example.com:0443": StatusTeapot, "[::1]:443": StatusTeapot, "/rpc": StatusTeapot, "]:0": StatusTeapot, "/": StatusTeapot,
	} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			raw := "CONNECT " + target + " HTTP/1.1\r\nHost: example.com\r\n\r\n"
			got, _ := serveRaw(t, app, raw)
			require.Equal(t, status, got)
			got, _ = serveRaw(t, custom, raw)
			require.Equal(t, status, got)
		})
	}
}

// getCtx is a custom context whose Reset makes a GET of every request.
type getCtx struct{ DefaultCtx }

func (c *getCtx) Reset(fctx *fasthttp.RequestCtx) {
	c.DefaultCtx.Reset(fctx)
	c.Method(MethodGet)
}

// Test_Connect_MethodChangedByReset pins that the method the client sent decides, not one the Reset of a custom context
// made of it, on every path that ends a request.
func Test_Connect_MethodChangedByReset(t *testing.T) {
	t.Parallel()
	send := func(c Ctx) error { return c.SendString("content") }
	for name, handler := range map[string]Handler{
		"served":                    send,
		"answered by SkipUnmatched": func(c Ctx) error { return c.Next() }, // no route matches, so the ErrorHandler answers
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := NewWithCustomCtx(func(app *App) CustomCtx { return &getCtx{DefaultCtx: *NewDefaultCtx(app)} }, Config{
				SkipUnmatchedRoutes: name != "served",
				ErrorHandler:        func(c Ctx, _ error) error { return send(c.Status(StatusOK)) },
			})
			app.Use(handler)

			status, _ := serveRaw(t, app, "CONNECT example.com HTTP/1.1\r\nHost: example.com\r\n\r\n")
			require.Equal(t, StatusBadRequest, status)

			fctx := wireRequestCtx(t, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n", nil)
			app.Handler()(fctx)
			require.Equal(t, StatusOK, fctx.Response.StatusCode())
			require.NotContains(t, fctx.Response.String(), HeaderContentLength)
			require.NotContains(t, fctx.Response.String(), "content")
		})
	}
}

// Test_Connect_SuccessHasNoContent pins that a 2xx to CONNECT goes out without Content-Length, Transfer-Encoding or
// content (RFC 9110 Section 9.3.6). The method the client sent decides, not one a handler made of it.
func Test_Connect_SuccessHasNoContent(t *testing.T) {
	t.Parallel()
	send := func(c Ctx) error { return c.SendString("content") }
	for _, tc := range []struct {
		handler        Handler
		name, method   string
		status         int
		framed, custom bool
	}{
		{name: "200", method: MethodConnect, status: StatusOK, handler: send},
		{name: "200, custom context", method: MethodConnect, status: StatusOK, handler: send, custom: true},
		{name: "205", method: MethodConnect, status: StatusResetContent, handler: send},
		{name: "stream", method: MethodConnect, status: StatusOK, handler: func(c Ctx) error { return c.SendStream(strings.NewReader("content")) }},
		{name: "overridden", method: MethodConnect, status: StatusOK, handler: func(c Ctx) error { c.Method(MethodGet); return send(c) }},
		{name: "403", method: MethodConnect, status: StatusForbidden, handler: send, framed: true},
		{name: "GET", method: MethodGet, status: StatusOK, handler: send, framed: true},
		{name: "overridden to CONNECT", method: MethodPost, status: StatusOK, handler: func(c Ctx) error { c.Method(MethodConnect); return send(c) }, framed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := New()
			if tc.custom {
				app = NewWithCustomCtx(func(app *App) CustomCtx { return &customCtx{DefaultCtx: *NewDefaultCtx(app)} })
			}
			app.Use(func(c Ctx) error { return tc.handler(c.Status(tc.status)) })
			target := "example.com:443"
			if tc.method != MethodConnect {
				target = "/"
			}
			fctx := wireRequestCtx(t, tc.method+" "+target+" HTTP/1.1\r\nHost: example.com:443\r\nContent-Length: 0\r\n\r\n", nil)
			app.Handler()(fctx)
			wire := fctx.Response.String()
			require.Equal(t, tc.status, fctx.Response.StatusCode())
			require.Equal(t, tc.framed, strings.Contains(wire, "Content-Length: 7\r\n"), wire)
			require.Equal(t, tc.framed, strings.HasSuffix(wire, "\r\n\r\ncontent"), wire)
			if !tc.framed {
				require.True(t, fctx.Response.ConnectionClose(), "nothing serves the tunnel")
				require.NotContains(t, wire, HeaderContentLength)
				require.NotContains(t, wire, HeaderTransferEncoding)
			}
		})
	}

	t.Run("hijacked", func(t *testing.T) {
		t.Parallel()
		app := New()
		app.Use(func(c Ctx) error { c.RequestCtx().Hijack(func(net.Conn) {}); return send(c) })
		fctx := wireRequestCtx(t, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n", nil)
		app.Handler()(fctx)
		require.False(t, fctx.Response.ConnectionClose(), "fasthttp hands over no connection the response closes")
		require.NotContains(t, fctx.Response.String(), HeaderContentLength)
	})

	t.Run("End", func(t *testing.T) {
		t.Parallel()
		app := New()
		app.Use(func(c Ctx) error { require.NoError(t, send(c)); return c.End() })
		resp := apptest.Do(t, app, apptest.Req(MethodConnect, "/"))
		require.Empty(t, resp.Header.Get(HeaderContentLength))
		require.Empty(t, apptest.Body(t, resp))
	})
}
