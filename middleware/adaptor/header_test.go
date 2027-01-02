package adaptor

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/cache"
	"github.com/gofiber/fiber/v3/middleware/idempotency"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test_HTTPHandler_ResponseHeaderSetInFront pins that an adapted handler works on the header the Fiber handlers in
// front of it set, as it does on that of a net/http middleware under net/http: a field it sets again is not sent twice.
func Test_HTTPHandler_ResponseHeaderSetInFront(t *testing.T) {
	t.Parallel()
	const name = "X-Front"
	testCases := []struct {
		handle func(h http.Header)
		name   string
		field  string // name when empty
		front  []string
		want   []string
	}{
		{name: "untouched", front: []string{"a", "b"}, handle: func(http.Header) {}, want: []string{"a", "b"}},
		{name: "set", front: []string{"a", "b"}, handle: func(h http.Header) { h.Set(name, "c") }, want: []string{"c"}},
		{name: "set to the same value", front: []string{"a"}, handle: func(h http.Header) { h.Set(name, "a") }, want: []string{"a"}},
		{name: "add", front: []string{"a"}, handle: func(h http.Header) { h.Add(name, "b") }, want: []string{"a", "b"}},
		{name: "delete", front: []string{"a"}, handle: func(h http.Header) { h.Del(name) }},
		{name: "changed in place", front: []string{"a", "b"}, handle: func(h http.Header) { h[name][0] = "c" }, want: []string{"c", "b"}},
		{name: "read", front: []string{"a"}, handle: func(h http.Header) { h.Set(name, h.Get(name)+"b") }, want: []string{"ab"}},
		{name: "not set in front", handle: func(h http.Header) { h.Set(name, "c") }, want: []string{"c"}},
		{
			name: "Vary", field: fiber.HeaderVary, front: []string{"Accept"},
			handle: func(h http.Header) { h.Add(fiber.HeaderVary, "Origin") }, want: []string{"Accept", "Origin"},
		},
		{
			name: "Content-Type", field: fiber.HeaderContentType, front: []string{"text/css"},
			handle: func(h http.Header) { h.Set(fiber.HeaderContentType, "text/csv") }, want: []string{"text/csv"},
		},
		{
			name: "Set-Cookie", field: fiber.HeaderSetCookie, front: []string{"a=1"},
			handle: func(h http.Header) { h.Add(fiber.HeaderSetCookie, "b=2") }, want: []string{"a=1", "b=2"},
		},
	}
	for how, register := range adaptedRegistrations {
		for _, flush := range []bool{false, true} {
			for _, tc := range testCases {
				title := how + "/" + tc.name
				if flush {
					title += " and flush"
				}
				t.Run(title, func(t *testing.T) {
					t.Parallel()
					field := tc.field
					if field == "" {
						field = name
					}
					app := fiber.New()
					app.Use(func(c fiber.Ctx) error {
						for _, v := range tc.front {
							c.Response().Header.Add(field, v)
						}
						return c.Next()
					})
					register(app, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						tc.handle(w.Header())
						if flusher, ok := w.(http.Flusher); ok && flush {
							flusher.Flush()
						}
						_, err := w.Write([]byte("ok"))
						assert.NoError(t, err)
					}))
					resp := apptest.ExpectBody(t, app, "/stream/a", fiber.StatusOK, "ok")
					require.Equal(t, tc.want, resp.Header.Values(field))
				})
			}
		}
	}
}

// Test_HTTPHandler_ResponseHeaderSetInFront_Panic pins that the error handler finds the header as it was in front of a
// handler that panicked, whatever that handler did to it.
func Test_HTTPHandler_ResponseHeaderSetInFront_Panic(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Set("X-Front", "a")
		return c.Next()
	})
	app.Get("/", HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Front", "b")
		panic("boom")
	}))
	resp := apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
	require.Equal(t, []string{"a"}, resp.Header.Values("X-Front"))
}

// Test_HTTPHandler_ResponseHeaderSetInFront_KeepsNames pins that a field is replaced and kept whatever the case of its
// name when the app does not normalize header names.
func Test_HTTPHandler_ResponseHeaderSetInFront_KeepsNames(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
	names := make(chan []string, 1)
	app.Use(func(c fiber.Ctx) error {
		c.Set("x-replaced", "a")
		c.Set("x-kept", "a")
		err := c.Next()
		var got []string
		for k, v := range c.Response().Header.All() {
			if string(k) != fiber.HeaderContentType && string(k) != fiber.HeaderContentLength {
				got = append(got, string(k)+"="+string(v))
			}
		}
		names <- got
		return err
	})
	app.Get("/", HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("X-Replaced", "b") }))
	apptest.Expect(t, app, "/", fiber.StatusOK)
	require.ElementsMatch(t, []string{"X-Replaced=b", "x-kept=a"}, apptest.Recv(t, names, time.Second))
}

// Test_HTTPHandler_ResponseHeaderSetInFront_AfterFlush pins that a handler that flushed still finds the header as it
// flushed it, and that none of it is sent again, as a field or as a trailer.
func Test_HTTPHandler_ResponseHeaderSetInFront_AfterFlush(t *testing.T) {
	t.Parallel()
	for how, register := range adaptedRegistrations {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Response().Header.Add("X-Kept", "a")
				c.Set("X-Changed", "a")
				c.Set("X-Removed", "a")
				c.Response().Header.Add("X-Kept", "b")
				return c.Next()
			})
			type headers struct{ before, first, second http.Header }
			seen := make(chan headers, 1)
			register(app, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(fiber.HeaderTrailer, "X-Sum")
				w.Header().Set("X-Changed", "b")
				w.Header().Del("X-Removed")
				var got headers
				got.before = w.Header().Clone()
				flusher, ok := w.(http.Flusher)
				if !assert.True(t, ok) {
					return
				}
				flusher.Flush()
				got.first = w.Header().Clone()
				flusher.Flush()
				got.second = w.Header().Clone()
				seen <- got
				w.Header().Set("X-Sum", "1")
				_, err := w.Write([]byte("ok"))
				assert.NoError(t, err)
			}))
			resp := apptest.ExpectBody(t, app, "/stream/a", fiber.StatusOK, "ok")
			got := apptest.Recv(t, seen, time.Second)
			require.Equal(t, []string{"a", "b"}, got.before.Values("X-Kept"))
			require.Equal(t, got.before, got.first)
			require.Equal(t, got.before, got.second)
			require.Equal(t, []string{"a", "b"}, resp.Header.Values("X-Kept"))
			require.Equal(t, []string{"b"}, resp.Header.Values("X-Changed"))
			require.Empty(t, resp.Header.Values("X-Removed"))
			require.Equal(t, http.Header{"X-Sum": {"1"}}, resp.Trailer)
		})
	}
}

// Test_HTTPHandler_ResponseHeaderSetInFront_Trailer pins that a field set in front that the handler names in Trailer is
// sent as net/http sends it: in the header as it was when the response started, and, where the response can carry
// trailers, after the body as it was at the end.
func Test_HTTPHandler_ResponseHeaderSetInFront_Trailer(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name    string
		length  string
		minor   int
		trailer bool
	}{
		{name: "HTTP/1.1", minor: 1, trailer: true},
		{name: "HTTP/1.0"},
		{name: "Content-Length", minor: 1, length: "2"},
	}
	for how, register := range adaptedRegistrations {
		for _, flush := range []bool{false, true} {
			for _, tc := range testCases {
				title := how + "/" + tc.name
				if flush {
					title += " and flush"
				}
				t.Run(title, func(t *testing.T) {
					t.Parallel()
					app := fiber.New()
					app.Use(func(c fiber.Ctx) error {
						c.Set("X-Front", "a")
						return c.Next()
					})
					register(app, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set(fiber.HeaderTrailer, "X-Other, x-front")
						if tc.length != "" {
							w.Header().Set(fiber.HeaderContentLength, tc.length)
						}
						_, err := w.Write([]byte("o"))
						assert.NoError(t, err)
						if flusher, ok := w.(http.Flusher); ok && flush {
							flusher.Flush()
						}
						w.Header().Set("X-Front", "b")
						_, err = w.Write([]byte("k"))
						assert.NoError(t, err)
					}))
					req := apptest.Req(fiber.MethodGet, "/stream/a")
					req.ProtoMinor = tc.minor
					resp := apptest.ExpectBody(t, app, req, fiber.StatusOK, "ok")
					require.Equal(t, []string{"a"}, resp.Header.Values("X-Front"))
					if tc.trailer {
						require.Equal(t, []string{"b"}, resp.Trailer.Values("X-Front"))
					} else {
						require.Empty(t, resp.Trailer)
					}
				})
			}
		}
	}
}

// Test_HTTPHandler_TrailersOfAStoredResponse pins that a middleware that stores responses gets the body of a handler that sends
// trailer fields as well, which it cannot take from a stream without a length. The first client still gets the fields.
func Test_HTTPHandler_TrailersOfAStoredResponse(t *testing.T) {
	t.Parallel()
	for name, storing := range map[string]fiber.Handler{
		"cache": cache.New(cache.Config{Methods: []string{fiber.MethodPost}}), "idempotency": idempotency.New(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var runs atomic.Int32
			app := fiber.New()
			app.Post("/", storing, HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(fiber.HeaderTrailer, "X-Run")
				_, err := io.WriteString(w, "body")
				assert.NoError(t, err)
				w.Header().Set("X-Run", strconv.Itoa(int(runs.Add(1))))
			}))
			post := func() *http.Response {
				req := apptest.Req(fiber.MethodPost, "/", apptest.WithHeader("X-Idempotency-Key", "00000000-0000-0000-0000-000000000000"))
				return apptest.ExpectBody(t, app, req, fiber.StatusOK, "body")
			}
			require.Equal(t, "1", post().Trailer.Get("X-Run"))
			post()
			require.EqualValues(t, 1, runs.Load())
		})
	}
}

// Test_HTTPHandler_ResponseHeaderSetInFront_PanicThenFlush pins that a goroutine which outlives a handler that panicked
// and flushes then leaves the response of the next request on the RequestCtx alone, and that its flush returns.
func Test_HTTPHandler_ResponseHeaderSetInFront_PanicThenFlush(t *testing.T) {
	t.Parallel()
	for how, register := range adaptedRegistrations {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			next, flushed := make(chan struct{}), make(chan struct{})
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Set("X-Front", "a")
				return c.Next()
			})
			register(app, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-Front", "b")
				flusher, ok := w.(http.Flusher)
				if !assert.True(t, ok) {
					return
				}
				go func() {
					<-next
					flusher.Flush()
					close(flushed)
				}()
				panic("boom")
			}))
			app.Get("/next", func(c fiber.Ctx) error {
				close(next)
				select {
				case <-flushed:
				case <-time.After(2 * time.Second):
					assert.Fail(t, "the flush did not return")
				}
				return c.SendString("ok")
			})
			// The requests of one connection are served on one RequestCtx.
			conn := apptest.Dial(t, apptest.Serve(t, app))
			require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
			br := bufio.NewReader(conn)
			for _, tc := range []struct {
				path   string
				status int
			}{{path: "/stream/a", status: fiber.StatusInternalServerError}, {path: "/next", status: fiber.StatusOK}} {
				_, err := io.WriteString(conn, "GET "+tc.path+" HTTP/1.1\r\nHost: example.com\r\n\r\n")
				require.NoError(t, err)
				resp, err := http.ReadResponse(br, nil)
				require.NoError(t, err)
				apptest.BodyBytes(t, resp)
				require.Equal(t, tc.status, resp.StatusCode)
				require.Equal(t, []string{"a"}, resp.Header.Values("X-Front"), tc.path)
			}
		})
	}
}

// Test_HTTPHandler_FlushAfterReturn pins that the first flush of a goroutine that outlives its handler returns, with and
// without a header set in front.
func Test_HTTPHandler_FlushAfterReturn(t *testing.T) {
	t.Parallel()
	for _, front := range []bool{false, true} {
		answered, flushed := make(chan struct{}), make(chan struct{})
		app := fiber.New()
		app.Get("/", func(c fiber.Ctx) error {
			if front {
				c.Set("X-Front", "a")
			}
			return c.Next()
		}, HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			go func() {
				defer close(flushed)
				<-answered
				assert.NoError(t, http.NewResponseController(w).Flush())
			}()
		}))
		apptest.Expect(t, app, "/", fiber.StatusOK)
		close(answered)
		apptest.Recv(t, flushed, 2*time.Second, "the flush did not return")
	}
}

// Test_HTTPHandler_ResponseHeaderSetInFront_Interim pins that the fields set in front are sent though the handler clears
// its header after an interim response, as httputil.ReverseProxy does, and that it can still remove one after it.
func Test_HTTPHandler_ResponseHeaderSetInFront_Interim(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(fiber.HeaderLink, "</a.css>; rel=preload")
		w.WriteHeader(http.StatusProcessing)
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del(fiber.HeaderLink)
		w.Header().Set("X-Upstream", "1")
		_, err := io.WriteString(w, "ok")
		assert.NoError(t, err)
	}))
	t.Cleanup(upstream.Close)
	target, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	testCases := []struct {
		handler http.Handler
		want    http.Header
		name    string
	}{
		{
			name: "ReverseProxy", handler: httputil.NewSingleHostReverseProxy(target),
			want: http.Header{"X-Front": {"a", "b"}, "X-Upstream": {"1"}},
		},
		{
			name: "cleared and not asked for again",
			handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				h := w.Header()
				w.WriteHeader(http.StatusEarlyHints)
				clear(h)
				_, err := io.WriteString(w, "ok")
				assert.NoError(t, err)
			}),
			want: http.Header{"X-Front": {"a", "b"}},
		},
		{
			name: "removed after it",
			handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusEarlyHints)
				w.Header().Del("X-Front")
				_, err := io.WriteString(w, "ok")
				assert.NoError(t, err)
			}),
			want: http.Header{},
		},
	}
	for how, register := range adaptedRegistrations {
		for _, tc := range testCases {
			t.Run(how+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				app.Use(func(c fiber.Ctx) error {
					c.Response().Header.Add("X-Front", "a")
					c.Response().Header.Add("X-Front", "b")
					return c.Next()
				})
				register(app, tc.handler)
				resp := apptest.ExpectBody(t, app, "/stream/a", fiber.StatusOK, "ok")
				got := http.Header{}
				for _, name := range []string{"X-Front", "X-Upstream", fiber.HeaderLink} {
					if values := resp.Header.Values(name); len(values) > 0 {
						got[name] = values
					}
				}
				require.Equal(t, tc.want, got)
			})
		}
	}
}

// Test_HTTPHandler_ResponseHeaderSetInFront_ChangedAfterStart pins that what a handler does to a field set in front once
// it has started the response is ignored, as under net/http.
func Test_HTTPHandler_ResponseHeaderSetInFront_ChangedAfterStart(t *testing.T) {
	t.Parallel()
	starts := map[string]func(w http.ResponseWriter){
		"Write":       func(w http.ResponseWriter) { _, _ = w.Write(nil) }, //nolint:errcheck // nothing is written
		"WriteHeader": func(w http.ResponseWriter) { w.WriteHeader(fiber.StatusOK) },
		"Flush":       func(w http.ResponseWriter) { _ = http.NewResponseController(w).Flush() }, //nolint:errcheck // cannot fail
	}
	for how, register := range adaptedRegistrations {
		for with, start := range starts {
			for _, flush := range []bool{false, true} {
				title := how + "/" + with
				if flush {
					title += " and flush"
				}
				t.Run(title, func(t *testing.T) {
					t.Parallel()
					app := fiber.New()
					app.Use(func(c fiber.Ctx) error {
						for _, name := range []string{"X-Removed", "X-Replaced", "X-Added", "X-Changed"} {
							c.Set(name, "a")
						}
						return c.Next()
					})
					register(app, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						h := w.Header()
						h.Set("X-Changed", "b")
						start(w)
						h.Del("X-Removed")
						h.Set("X-Replaced", "late")
						h.Add("X-Added", "late")
						h["X-Changed"][0] = "late"
						if flusher, ok := w.(http.Flusher); ok && flush {
							flusher.Flush()
						}
						_, err := w.Write([]byte("ok"))
						assert.NoError(t, err)
					}))
					resp := apptest.ExpectBody(t, app, "/stream/a", fiber.StatusOK, "ok")
					for name, want := range map[string]string{"X-Removed": "a", "X-Replaced": "a", "X-Added": "a", "X-Changed": "b"} {
						require.Equal(t, []string{want}, resp.Header.Values(name), name)
					}
				})
			}
		}
	}
}

// Test_HTTPHandler_ResponseHeaderSetInFront_ReadBefore pins that a value a Fiber handler read off the response before
// c.Next() stays as it was read when the adapted handler replaces or removes the field.
func Test_HTTPHandler_ResponseHeaderSetInFront_ReadBefore(t *testing.T) {
	t.Parallel()
	const id = "3f0c2a9e-7b1d-4c55-9a60-d2e8b7f41c03"
	for how, register := range adaptedRegistrations {
		for _, flush := range []bool{false, true} {
			title := how
			if flush {
				title += " and flush"
			}
			t.Run(title, func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				read := make(chan [2]string, 1)
				app.Use(func(c fiber.Ctx) error {
					c.Set(fiber.HeaderXRequestID, id)
					c.Set("X-Removed", id)
					requestID, removed := c.RequestID(), c.GetRespHeader("X-Removed")
					err := c.Next()
					read <- [2]string{strings.Clone(requestID), strings.Clone(removed)}
					return err
				})
				register(app, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set(fiber.HeaderXRequestID, "req-42")
					w.Header().Del("X-Removed")
					w.Header().Set("X-New", "new")
					if flusher, ok := w.(http.Flusher); ok && flush {
						flusher.Flush()
					}
				}))
				resp := apptest.Expect(t, app, "/stream/a", fiber.StatusOK)
				require.Equal(t, []string{"req-42"}, resp.Header.Values(fiber.HeaderXRequestID))
				require.Equal(t, [2]string{id, id}, apptest.Recv(t, read, time.Second))
			})
		}
	}
}

// Test_HTTPHandler_ResponseHeaderSetInFront_ReadByGoroutine pins that only the handler writes to the header it was
// given, so that a goroutine it leaves running can read it. The first read is unordered with the return of the handler
// or its flush, so go test -race reports a write there. A header cleared after an interim response stays empty, though
// the fields set in front are sent.
func Test_HTTPHandler_ResponseHeaderSetInFront_ReadByGoroutine(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name          string
		changed, read string
		flush         bool
		interim       bool
	}{
		{name: "write", changed: "b", read: "a"},
		{name: "flush", changed: "b", read: "a", flush: true},
		{name: "cleared after an interim response, write", changed: "a", interim: true},
		{name: "cleared after an interim response, flush", changed: "a", interim: true, flush: true},
	}
	for how, register := range adaptedRegistrations {
		for _, tc := range testCases {
			t.Run(how+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				app.Use(func(c fiber.Ctx) error {
					c.Set("X-Kept", "a")
					c.Set("X-Changed", "a")
					return c.Next()
				})
				served := make(chan struct{})
				reads := make(chan [2]string, 1)
				register(app, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					h := w.Header()
					h.Set("X-Changed", "b")
					if tc.interim {
						w.WriteHeader(http.StatusEarlyHints)
						clear(h)
					}
					go func() {
						first := h.Get("X-Kept")
						<-served
						reads <- [2]string{first, h.Get("X-Kept")}
					}()
					if flusher, ok := w.(http.Flusher); ok && tc.flush {
						flusher.Flush()
					}
					_, err := w.Write([]byte("ok"))
					assert.NoError(t, err)
				}))
				resp := apptest.ExpectBody(t, app, "/stream/a", fiber.StatusOK, "ok")
				close(served)
				require.Equal(t, []string{"a"}, resp.Header.Values("X-Kept"))
				require.Equal(t, []string{tc.changed}, resp.Header.Values("X-Changed"))
				require.Equal(t, [2]string{tc.read, tc.read}, apptest.Recv(t, reads, time.Second))
			})
		}
	}
}
