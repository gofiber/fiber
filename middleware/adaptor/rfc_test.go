package adaptor

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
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

// RFC 9110 Section 8.6: a 204 has no Content-Length. net/http takes it off on HTTP/1.1, but not on HTTP/2.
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
