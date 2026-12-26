package adaptor

import (
	"net/http"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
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

// Test_HTTPHandler_ResponseHeaderSetInFront_Empty pins that a field set in front with an empty value keeps its name,
// on the response and in a copy of the header the handler kept, once the response reuses the buffers it was in.
func Test_HTTPHandler_ResponseHeaderSetInFront_Empty(t *testing.T) {
	t.Parallel()
	fields := []string{"X-Empty", "X-Third"} // of one length: one fits the buffer of the other
	for how, register := range adaptedRegistrations {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Set("X-Empty", "")
				return c.Next()
			})
			kept := make(chan http.Header, 1)
			register(app, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				kept <- w.Header().Clone()
				w.Header()["X-Empty"][0] = "X-Empty" // in place: Set would replace the name in the map as well
				w.Header().Set("X-Third", "X-Third")
			}))
			for range 20 { // the names were mixed up in some orders of the header map only
				resp := apptest.Expect(t, app, "/stream/a", fiber.StatusOK)
				before := apptest.Recv(t, kept, time.Second)
				for _, field := range fields {
					require.Equal(t, []string{field}, resp.Header.Values(field))
				}
				require.Equal(t, http.Header{"X-Empty": {""}}, before)
			}
		})
	}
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
// sent once: after the body, or in the header of a response that cannot carry trailers.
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
						_, err = w.Write([]byte("k"))
						assert.NoError(t, err)
					}))
					req := apptest.Req(fiber.MethodGet, "/stream/a")
					req.ProtoMinor = tc.minor
					resp := apptest.ExpectBody(t, app, req, fiber.StatusOK, "ok")
					inHeader, inTrailer := []string{"a"}, []string(nil)
					if tc.trailer {
						inHeader, inTrailer = inTrailer, inHeader
					}
					require.Equal(t, inHeader, resp.Header.Values("X-Front"))
					require.Equal(t, inTrailer, resp.Trailer.Values("X-Front"))
				})
			}
		}
	}
}
