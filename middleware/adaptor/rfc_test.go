package adaptor

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/stretchr/testify/require"
)

// RFC 9110 Section 7.6.1: an intermediary removes every field a Connection line names, so none of the lines may be lost.
func Test_FiberApp_KeepsEveryConnectionLine(t *testing.T) {
	t.Parallel()
	forwarded := make(chan http.Header, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { forwarded <- r.Header }))
	t.Cleanup(upstream.Close)
	target, err := url.Parse(upstream.URL)
	require.NoError(t, err)

	app := fiber.New()
	app.Get("/", HTTPHandler(httputil.NewSingleHostReverseProxy(target)))

	req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Hop", "secret"))
	req.Header[fiber.HeaderConnection] = []string{"X-Hop", "keep-alive"}
	require.Equal(t, fiber.StatusOK, adaptorTestServe(FiberApp(app), req).Code)
	require.NotContains(t, apptest.Recv(t, forwarded, 10*time.Second), "X-Hop")
}

// RFC 9110 Section 5.3: a field that is no list is sent on one line, also when net/http code in front has set it.
func Test_FiberApp_ReplacesSingleValueFieldsSetInFront(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/set", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderETag, `"fiber"`)
		c.Set(fiber.HeaderVary, "Accept")
		return c.JSON("ok")
	})
	app.Get("/unset", func(c fiber.Ctx) error { return c.SendString("ok") })
	handler := FiberApp(app)
	front := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(fiber.HeaderContentType, "text/front")
		w.Header().Set(fiber.HeaderETag, `"front"`)
		w.Header().Set(fiber.HeaderVary, "Origin")
		handler(w, r)
	})

	set := adaptorTestServe(front, apptest.Req(fiber.MethodGet, "/set")).Header()
	require.Equal(t, []string{fiber.MIMEApplicationJSONCharsetUTF8}, set.Values(fiber.HeaderContentType))
	require.Equal(t, []string{`"fiber"`}, set.Values(fiber.HeaderETag))
	require.Equal(t, []string{"Origin", "Accept"}, set.Values(fiber.HeaderVary))

	// The type fasthttp falls back to is none the app chose.
	unset := adaptorTestServe(front, apptest.Req(fiber.MethodGet, "/unset")).Header()
	require.Equal(t, []string{"text/front"}, unset.Values(fiber.HeaderContentType))
	require.Equal(t, []string{`"front"`}, unset.Values(fiber.HeaderETag))
}

// RFC 9110 Section 8.6: a 204 has no Content-Length. net/http takes it off on HTTP/1.1, but not on HTTP/2. Neither has it a
// type of fasthttp's, which net/http takes off a 304 on HTTP/1.1 only.
func Test_FiberApp_NoContentWithoutLength(t *testing.T) {
	t.Parallel()
	srv := httptest.NewUnstartedServer(FiberHandler(func(c fiber.Ctx) error {
		c.Status(fiber.StatusNoContent).Set(fiber.HeaderContentLength, "5")
		return nil
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, http.NoBody)
	require.NoError(t, err)
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	require.Empty(t, apptest.Body(t, resp))
	require.Equal(t, 2, resp.ProtoMajor)
	require.Equal(t, fiber.StatusNoContent, resp.StatusCode)
	require.Empty(t, resp.Header.Values(fiber.HeaderContentLength))
	require.Empty(t, resp.Header.Values(fiber.HeaderContentType))
}

// The type that a response has by default is that of its content: without any there is none, as on Fiber's own server.
func Test_FiberApp_NoTypeWithoutContent(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		handler fiber.Handler
		want    []string
	}{
		"status":       {handler: func(c fiber.Ctx) error { c.Status(fiber.StatusPreconditionFailed); return nil }},
		"empty string": {handler: func(c fiber.Ctx) error { return c.SendString("") }},
		"empty stream": {handler: func(c fiber.Ctx) error { return c.SendStream(strings.NewReader(""), 0) }},
		"content":      {handler: func(c fiber.Ctx) error { return c.SendString("a") }, want: []string{fiber.MIMETextPlainCharsetUTF8}},
		"set":          {handler: func(c fiber.Ctx) error { c.Type("json"); return nil }, want: []string{fiber.MIMEApplicationJSONCharsetUTF8}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rec := adaptorTestServe(FiberHandler(tc.handler), apptest.Req(fiber.MethodGet, "/"))
			require.Equal(t, tc.want, rec.Header()[fiber.HeaderContentType])
		})
	}
}

// Test_FiberApp_ResponseSettings pins that what an app sets for all its responses holds behind a net/http server too. A
// response without a type leaves that to the client (RFC 9110 Section 8.3): net/http guesses one from the content, "text/html"
// for an uploaded page, also in spite of nosniff.
func Test_FiberApp_ResponseSettings(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{DisableDefaultContentType: true, DisableDefaultDate: true, ServerHeader: "app"})
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("<html>") })
	for protocol, http2 := range map[string]bool{"HTTP/1.1": false, "HTTP/2.0": true} {
		t.Run(protocol, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewUnstartedServer(FiberApp(app))
			srv.EnableHTTP2 = http2
			srv.StartTLS()
			t.Cleanup(srv.Close)
			resp, err := srv.Client().Get(srv.URL) //nolint:noctx // the server is local
			require.NoError(t, err)
			require.Equal(t, protocol+" <html>", resp.Proto+" "+apptest.Body(t, resp))
			require.Equal(t, http.Header{"Content-Length": {"6"}, "Server": {"app"}}, resp.Header)
		})
	}
}

// Test_FiberApp_DisableHeaderNormalizing pins that the names of the response fields go out as the handler has written them. A
// field that holds a single value still replaces the one that net/http code in front has set, and any other is added to it.
func Test_FiberApp_DisableHeaderNormalizing(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{DisableHeaderNormalizing: true, DisableDefaultDate: true})
	app.Get("/", func(c fiber.Ctx) error {
		c.Set("x-request-ID", "1")
		c.Response().Header.Add("x-request-ID", "2")
		c.Set("etag", `"app"`)
		c.Set("date", "Thu, 31 Dec 2026 00:00:00 GMT")
		c.Set("vary", "Accept")
		return c.SendStatus(fiber.StatusNoContent)
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Etag", `"front"`)
		w.Header().Set("Vary", "Origin")
		FiberApp(app)(w, r)
	}))
	t.Cleanup(srv.Close)
	conn, err := net.Dial("tcp", srv.Listener.Addr().String()) //nolint:noctx // the server is local
	require.NoError(t, err)
	_, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: app.example\r\nConnection: close\r\n\r\n")
	require.NoError(t, err)
	sent, err := io.ReadAll(conn)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(sent)), "\r\n")
	require.ElementsMatch(t, []string{
		"HTTP/1.1 204 No Content", "Connection: close", `etag: "app"`, "x-request-ID: 1", "x-request-ID: 2",
		"Vary: Origin", "Vary: Accept", "Date: Thu, 31 Dec 2026 00:00:00 GMT",
	}, lines)
}

// RFC 9112 Section 3.2: a request target has no space. net/http refuses one on HTTP/1.1, but over HTTP/2 it lets it through
// in the query, and a proxy behind the app would write it into the request line it sends.
func Test_FiberApp_SpaceInTarget(t *testing.T) {
	t.Parallel()
	r := apptest.Req(fiber.MethodGet, "/")
	r.RequestURI, r.URL.RawQuery, r.ProtoMajor = "/?a HTTP/1.1", "a HTTP/1.1", 2
	require.Equal(t, fiber.StatusBadRequest, adaptorTestServe(FiberApp(fiber.New()), r).Code)
}

// RFC 9112 Section 9.6: a server that sends "close" closes the connection, whatever else the Connection field lists.
func Test_FiberApp_ClosesWhenConnectionListsClose(t *testing.T) {
	t.Parallel()
	plain := FiberHandler(func(fiber.Ctx) error { return nil })
	for name, handler := range map[string]http.Handler{
		"in a list": FiberHandler(func(c fiber.Ctx) error {
			c.Set(fiber.HeaderConnection, "X-Hop, close")
			return nil
		}),
		"beside a line of its own": FiberHandler(func(c fiber.Ctx) error {
			c.Set(fiber.HeaderConnection, "X-Hop")
			c.Response().Header.SetConnectionClose()
			return nil
		}),
		"in a list set in front": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(fiber.HeaderConnection, "X-Hop, Close")
			plain.ServeHTTP(w, r)
		}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(handler)
			t.Cleanup(srv.Close)
			conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, conn.Close()) })
			require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
			_, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
			require.NoError(t, err)

			answer, err := io.ReadAll(conn) // until the server closes the connection
			require.NoError(t, err)
			require.Contains(t, string(answer), "X-Hop")
			require.Contains(t, string(answer), "close")
		})
	}
}

// RFC 9110 Section 8.4: Content-Encoding lists every coding applied, on however many lines the handler set it, and
// Section 7.6.1: Connection lists every field for the connection. fasthttp keeps the last line of either.
func Test_HTTPHandler_KeepsEveryLineOfAList(t *testing.T) {
	t.Parallel()
	for _, front := range []string{"", "set"} { // the handler's header is fasthttpadaptor's own if nothing is set in front
		for _, flush := range []bool{false, true} {
			t.Run(fmt.Sprintf("front=%q flush=%t", front, flush), func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				app.Get("/", func(c fiber.Ctx) error {
					if front != "" {
						c.Set("X-Front", front)
					}
					return c.Next()
				}, HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header()[fiber.HeaderContentEncoding] = []string{"gzip", "br"}
					w.Header()[fiber.HeaderConnection] = []string{"X-One", "X-Two"}
					_, _ = io.WriteString(w, "coded") //nolint:errcheck // the test reads what arrived
					if flush {
						_ = http.NewResponseController(w).Flush() //nolint:errcheck // as above
					}
				}))
				resp := apptest.Do(t, app, "/")
				require.Equal(t, "coded", apptest.Body(t, resp))
				require.Equal(t, []string{"gzip, br"}, resp.Header.Values(fiber.HeaderContentEncoding))
				require.Equal(t, []string{"X-One, X-Two"}, resp.Header.Values(fiber.HeaderConnection))
			})
		}
	}
}
