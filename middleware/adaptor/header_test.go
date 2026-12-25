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
