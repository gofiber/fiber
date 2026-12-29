package adaptor

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type localKey struct{}

// earlierKey names a value that a middleware ahead of the handler stored with c.Locals.
type earlierKey string

// streamReading is what a streaming handler read of its request before it flushed and after the client left.
type streamReading struct {
	localAfter                                    any    // what the context HTTPHandlerWithContext stores holds
	earlierAfter                                  string // the values c.Locals stored before the handler was reached
	paramAfter                                    string // the path value of the route's wildcard
	authBefore, authAfter, pathBefore, pathAfter  string
	hostBefore, hostAfter, methodAfter, bodyAfter string
}

// detachServer serves a handler that streams until its client leaves and then waits to be released.
type detachServer struct {
	readings chan streamReading
	gone     chan struct{}
	release  chan struct{}
	addr     string
	once     sync.Once
}

func (s *detachServer) releaseHandler() { s.once.Do(func() { close(s.release) }) }

// newDetachServer serves, on a TCP listener, the handler register mounts on /stream/*. The handler answers a
// plain body, or, for a request with X-Stream, flushes and streams until a flush fails, reports that the client
// is gone, waits for releaseHandler and then reads its request again.
func newDetachServer(t *testing.T, register func(app *fiber.App, h http.Handler)) *detachServer {
	t.Helper()
	s := &detachServer{readings: make(chan streamReading, 1), gone: make(chan struct{}), release: make(chan struct{})}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Stream") == "" {
			_, err := io.WriteString(w, "plain "+r.URL.Path)
			assert.NoError(t, err)
			return
		}
		got := streamReading{authBefore: r.Header.Get("Authorization"), pathBefore: r.URL.Path, hostBefore: r.Host}
		rc := http.NewResponseController(w)
		_, err := io.WriteString(w, "first chunk\n")
		assert.NoError(t, err)
		assert.NoError(t, rc.Flush())
		for {
			time.Sleep(5 * time.Millisecond)
			_, _ = io.WriteString(w, "tick\n") //nolint:errcheck // the flush fails too, which is all a handler may ask
			if rc.Flush() != nil {
				break
			}
		}
		close(s.gone)
		<-s.release
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		got.authAfter, got.pathAfter, got.hostAfter, got.methodAfter, got.bodyAfter = r.Header.Get("Authorization"), r.URL.Path, r.Host, r.Method, string(body)
		if local, ok := LocalContextFromHTTPRequest(r); ok {
			got.localAfter = local.Value(localKey{})
		}
		got.earlierAfter = fmt.Sprint(r.Context().Value(earlierKey("a")), "|", r.Context().Value(earlierKey("b")))
		got.paramAfter = r.PathValue("*")
		s.readings <- got
	})

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.SetContext(context.WithValue(c.Context(), localKey{}, "mine-"+c.Path()))
		// stored before the hold is: the hold has to keep them readable, and so has the ctx whose path the first one views
		c.Locals(earlierKey("a"), c.Path())
		c.Locals(earlierKey("b"), c.Get(fiber.HeaderAuthorization))
		return c.Next()
	})
	register(app, h)
	ln, err := net.Listen(fiber.NetworkTCP4, "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }() //nolint:errcheck // stopped by the cleanup
	// Shutdown waits for the connection of a handler that is held back, so a test that fails before it releases
	// the handler would hang there: release it first.
	t.Cleanup(func() {
		s.releaseHandler()
		require.NoError(t, app.Shutdown())
	})
	s.addr = ln.Addr().String()
	return s
}

// Test_HTTPHandler_FlushedHandlerKeepsItsRequest pins that a handler that flushed reads its own request until it
// returns, whatever the server did with the connection and the request context in the meantime: the path values too,
// which the Fiber context that held them no longer does once it went back to the pool.
func Test_HTTPHandler_FlushedHandlerKeepsItsRequest(t *testing.T) {
	t.Parallel()
	for name, register := range adaptedRegistrations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newDetachServer(t, register)

			// Client A starts a streaming response and leaves.
			a, err := net.Dial("tcp", s.addr)
			require.NoError(t, err)
			t.Cleanup(func() { _ = a.Close() }) //nolint:errcheck // closed below on the way to the end of the test
			require.NoError(t, a.SetDeadline(time.Now().Add(10*time.Second)))
			const payload = "payload-a"
			_, err = fmt.Fprintf(a, "POST /stream/path-a HTTP/1.1\r\nHost: host-a.example\r\nAuthorization: Bearer token-a\r\nX-Stream: 1\r\nContent-Length: %d\r\n\r\n%s", len(payload), payload)
			require.NoError(t, err)
			br := bufio.NewReader(a)
			for {
				line, err := br.ReadString('\n')
				require.NoError(t, err)
				if line == "first chunk\n" {
					break
				}
			}
			require.NoError(t, a.Close())
			apptest.Recv(t, s.gone, 10*time.Second, "the handler did not notice that the client left")
			time.Sleep(50 * time.Millisecond)

			// Client B reuses the request contexts of the server, with paths of the same length, which fit the same buffer.
			for i := range 50 {
				b, err := net.Dial("tcp", s.addr)
				require.NoError(t, err)
				require.NoError(t, b.SetDeadline(time.Now().Add(10*time.Second)))
				_, err = fmt.Fprintf(b, "GET /stream/b-%04d HTTP/1.1\r\nHost: host-b.example\r\nAuthorization: Bearer token-b-longer\r\nConnection: close\r\n\r\n", i)
				require.NoError(t, err)
				answer, err := io.ReadAll(b)
				require.NoError(t, err)
				require.True(t, strings.HasSuffix(string(answer), fmt.Sprintf("plain /stream/b-%04d", i)), string(answer))
				require.NoError(t, b.Close())
			}

			s.releaseHandler()
			// what the handler read before it flushed and what it reads now are the request it was given
			local := any(nil)
			if name == "HTTPHandlerWithContext" {
				local = "mine-/stream/path-a"
			}
			require.Equal(t, streamReading{
				authBefore: "Bearer token-a", authAfter: "Bearer token-a",
				pathBefore: "/stream/path-a", pathAfter: "/stream/path-a",
				hostBefore: "host-a.example", hostAfter: "host-a.example",
				methodAfter: "POST", bodyAfter: payload, localAfter: local, earlierAfter: "/stream/path-a|Bearer token-a", paramAfter: "path-a",
			}, apptest.Recv(t, s.readings, 10*time.Second))
		})
	}
}

// Test_FiberApp_FlushedHandlerKeepsItsCtxOutOfThePool pins that FiberApp does not hand the request context of a net/http
// handler that flushed and keeps running to another request: resetting it for that request would wait for the handler.
func Test_FiberApp_FlushedHandlerKeepsItsCtxOutOfThePool(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	app := fiber.New()
	app.Get("/stream", HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, err := io.WriteString(w, "first chunk\n")
		assert.NoError(t, err)
		_ = http.NewResponseController(w).Flush() //nolint:errcheck // tells if the writer has failed by now
		<-release
	})))
	app.Get("/ping", func(c fiber.Ctx) error { return c.SendString("pong") })
	serve := FiberApp(app)

	// Both in one goroutine: the pool hands back what this one put into it.
	answered := make(chan string, 1)
	go func() {
		serve(&failingStreamWriter{header: http.Header{}}, httptest.NewRequest(fiber.MethodGet, "/stream", http.NoBody))
		rec := httptest.NewRecorder()
		serve(rec, httptest.NewRequest(fiber.MethodGet, "/ping", http.NoBody))
		answered <- rec.Body.String()
	}()
	require.Equal(t, "pong", apptest.Recv(t, answered, 5*time.Second, "the next request waits for the handler that outlived its response"))
}

// closeNoter is a request value that tells when it is closed, and panics then if it is told to.
type closeNoter struct {
	closed chan struct{}
	panics bool
}

func (v closeNoter) Close() error {
	close(v.closed)
	if v.panics {
		panic("in the Close of a request value")
	}
	return nil
}

// Test_FiberApp_ClosesValuesOnceAnOutlivedHandlerReturns pins what becomes of the values of a request whose adapted
// net/http handler outlived its response, as it does once the client has left: they are closed once that handler has
// returned, as Fiber's own server closes them then, and not under the handler, which may still use them. The bridge
// has returned by then: it leaves the wait to a goroutine of its own, on which a Close that panics must not end the
// process, as it would without a recover and with it this test binary.
func Test_FiberApp_ClosesValuesOnceAnOutlivedHandlerReturns(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ handlerPanics, closePanics bool }{
		"a handler that returns":     {},
		"a handler that panics":      {handlerPanics: true},
		"a value whose Close panics": {closePanics: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			release := make(chan struct{})
			var once sync.Once
			t.Cleanup(func() { once.Do(func() { close(release) }) })
			value := closeNoter{closed: make(chan struct{}), panics: tc.closePanics}
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Locals("value", value)
				return c.Next()
			})
			app.Get("/stream", HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, err := io.WriteString(w, "first chunk\n")
				assert.NoError(t, err)
				_ = http.NewResponseController(w).Flush() //nolint:errcheck // tells if the writer has failed by now
				<-release
				// The stream ended with the response, so what the handler still writes fails.
				_, err = io.WriteString(w, "second chunk\n")
				assert.Error(t, err)
				if tc.handlerPanics {
					panic("after its response")
				}
			})))

			// The writer fails, as the connection of a client that left does: the bridge returns, the handler runs on.
			w := &failingStreamWriter{header: http.Header{}}
			FiberApp(app)(w, httptest.NewRequest(fiber.MethodGet, "/stream", http.NoBody))
			// Time for a reset that does not wait for the handler to close the value under it.
			time.Sleep(20 * time.Millisecond)
			select {
			case <-value.closed:
				t.Fatal("the values were closed while the handler still ran")
			default:
			}
			once.Do(func() { close(release) })
			apptest.Recv(t, value.closed, 10*time.Second, "the values of the request were never closed")
		})
	}
}
