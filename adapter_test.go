package fiber

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttpadaptor"
)

func TestToFiberHandler_Nil(t *testing.T) {
	t.Parallel()
	var handler Handler
	converted, ok := toFiberHandler(handler)
	require.False(t, ok)
	require.Nil(t, converted)
}

func TestToFiberHandler_FiberHandler(t *testing.T) {
	t.Parallel()
	fiberHandler := func(c Ctx) error { return c.SendStatus(http.StatusAccepted) }

	converted, ok := toFiberHandler(fiberHandler)
	require.True(t, ok)
	require.NotNil(t, converted)
	require.Equal(t, reflect.ValueOf(fiberHandler).Pointer(), reflect.ValueOf(converted).Pointer())
}

func TestToFiberHandler_FiberHandlerNoErrorReturn(t *testing.T) {
	t.Parallel()
	app, ctx := newTestCtx(t)

	handler := func(c Ctx) {
		require.Equal(t, app, c.App())
		c.Set("X-Handler", "ok")
	}

	converted, ok := toFiberHandler(handler)
	require.True(t, ok)
	require.NotNil(t, converted)

	require.NoError(t, converted(ctx))
	require.Equal(t, "ok", string(ctx.Response().Header.Peek("X-Handler")))
}

func TestNewTestCtx_ReturnsDefaultCtx(t *testing.T) {
	t.Parallel()
	app, ctx := newTestCtx(t)
	require.NotNil(t, app)
	require.NotNil(t, ctx)
	require.Equal(t, app, ctx.App())
}

// newTestCtx returns a new app and a *DefaultCtx borrowed from it until the test ends.
func newTestCtx(t *testing.T) (*App, *DefaultCtx) {
	t.Helper()

	app := New()
	return app, apptest.CtxAs[*DefaultCtx](t, app)
}

// TestToFiberHandler_Express runs every Express-style handler shape in front
// of a downstream handler that returns nextErr, and checks the error the
// converted handler returns, whether the downstream handler ran and, for the
// shapes without a next callback, the response.
func TestToFiberHandler_Express(t *testing.T) {
	t.Parallel()
	errNext := errors.New("next error")
	tests := []struct {
		build    func(t require.TestingT, bound func(Req, Res)) any // the handler under test, which calls bound
		check    func(t require.TestingT, ctx *DefaultCtx)
		nextErr  error // what the downstream handler returns
		name     string
		wantErr  string // the error the converted handler returns, none when empty
		isNext   bool   // the error is nextErr itself
		wantNext bool   // the downstream handler ran
	}{
		{
			name: "TwoParamsWithError",
			build: func(_ require.TestingT, bound func(Req, Res)) any {
				return func(req Req, res Res) error {
					bound(req, res)
					return res.SendString("express")
				}
			},
			check: func(t require.TestingT, ctx *DefaultCtx) {
				require.Equal(t, "express", string(ctx.Response().Body()))
			},
		},
		{
			name: "TwoParamsWithoutError",
			build: func(t require.TestingT, bound func(Req, Res)) any {
				return func(req Req, res Res) {
					bound(req, res)
					require.NoError(t, res.SendStatus(http.StatusCreated))
				}
			},
			check: func(t require.TestingT, ctx *DefaultCtx) {
				require.Equal(t, http.StatusCreated, ctx.Response().StatusCode())
			},
		},
		{
			name: "ThreeParamsWithError",
			build: func(_ require.TestingT, bound func(Req, Res)) any {
				return func(req Req, res Res, next func() error) error {
					bound(req, res)
					return next()
				}
			},
			nextErr: errors.New("next"), wantErr: "next", isNext: true, wantNext: true,
		},
		{
			name: "ThreeParamsWithError_PrefersHandlerErrorOverNextError",
			build: func(t require.TestingT, bound func(Req, Res)) any {
				return func(req Req, res Res, next func() error) error {
					bound(req, res)
					require.EqualError(t, next(), "next error")
					return errors.New("handler error")
				}
			},
			nextErr: errNext, wantErr: "handler error", wantNext: true,
		},
		{
			name: "ThreeParamsWithError_PropagatesNextErrorWhenNoReturnError",
			build: func(t require.TestingT, bound func(Req, Res)) any {
				return func(req Req, res Res, next func() error) error {
					bound(req, res)
					require.ErrorIs(t, next(), errNext)
					return nil
				}
			},
			nextErr: errNext, wantErr: "next error", isNext: true, wantNext: true,
		},
		{
			name: "ThreeParamsWithoutError",
			build: func(t require.TestingT, bound func(Req, Res)) any {
				return func(req Req, res Res, next func() error) {
					bound(req, res)
					err := next()
					require.Error(t, err)
					assert.EqualError(t, err, "next without error")
				}
			},
			nextErr: errors.New("next without error"), wantErr: "next without error", wantNext: true,
		},
		{
			name: "NextNoArgWithErrorReturn",
			build: func(_ require.TestingT, bound func(Req, Res)) any {
				return func(req Req, res Res, next func()) error {
					bound(req, res)
					next()
					return nil
				}
			},
			nextErr: errors.New("next without return value"), wantErr: "next without return value",
			isNext: true, wantNext: true,
		},
		{
			name: "NextNoArgPropagatesError",
			build: func(_ require.TestingT, bound func(Req, Res)) any {
				return func(req Req, res Res, next func()) {
					bound(req, res)
					next()
				}
			},
			nextErr: errors.New("next without return value"), wantErr: "next without return value",
			isNext: true, wantNext: true,
		},
		{
			name: "NextNoArgStopsChain",
			build: func(_ require.TestingT, bound func(Req, Res)) any {
				return func(req Req, res Res, _ func()) {
					bound(req, res)
					// Intentionally do not call next().
				}
			},
			nextErr: errors.New("should not be called"),
		},
		{
			name: "NextWithErrorContinuesOnNil",
			build: func(_ require.TestingT, bound func(Req, Res)) any {
				return func(req Req, res Res, next func(error)) {
					bound(req, res)
					next(nil)
				}
			},
			wantNext: true,
		},
		{
			name: "NextWithErrorShortCircuitsOnError",
			build: func(_ require.TestingT, bound func(Req, Res)) any {
				return func(req Req, res Res, next func(error)) {
					bound(req, res)
					next(errors.New("next error"))
				}
			},
			wantErr: "next error",
		},
		{
			name: "NextWithErrorReturn_ShortCircuitsOnNextError",
			build: func(_ require.TestingT, bound func(Req, Res)) any {
				return func(req Req, res Res, next func(error)) error {
					bound(req, res)
					next(errors.New("next error"))
					return nil
				}
			},
			wantErr: "next error",
		},
		{
			name: "NextWithErrorReturnCallback_PropagatesNextError",
			build: func(t require.TestingT, bound func(Req, Res)) any {
				return func(req Req, res Res, next func(error) error) {
					bound(req, res)
					require.EqualError(t, next(nil), "next error")
				}
			},
			nextErr: errNext, wantErr: "next error", isNext: true, wantNext: true,
		},
		{
			name: "NextWithErrorReturnCallback_ShortCircuitsOnNextError",
			build: func(t require.TestingT, bound func(Req, Res)) any {
				return func(req Req, res Res, next func(error) error) {
					bound(req, res)
					require.EqualError(t, next(errors.New("next error")), "next error")
				}
			},
			wantErr: "next error",
		},
		{
			name: "NextWithErrorReturnCallback_StopsChainWithoutNextCall",
			build: func(_ require.TestingT, bound func(Req, Res)) any {
				return func(req Req, res Res, _ func(error) error) {
					bound(req, res)
					// Intentionally do not call next.
				}
			},
			nextErr: errors.New("should not be called"),
		},
		{
			name: "NextWithErrorReturn_PrefersHandlerErrorOverNextError",
			build: func(t require.TestingT, bound func(Req, Res)) any {
				return func(req Req, res Res, next func(error) error) error {
					bound(req, res)
					require.EqualError(t, next(errors.New("next error")), "next error")
					return errors.New("handler error")
				}
			},
			wantErr: "handler error",
		},
		{
			name: "NextWithErrorReturn_PropagatesNextErrorWhenNoReturnError",
			build: func(_ require.TestingT, bound func(Req, Res)) any {
				return func(req Req, res Res, next func(error) error) error {
					bound(req, res)
					return next(errors.New("next error"))
				}
			},
			wantErr: "next error",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, ctx := newTestCtx(t)
			bound := func(req Req, res Res) { // the Req and Res the handler receives belong to app
				assert.Equal(t, app, req.App())
				assert.Equal(t, app, res.App())
			}
			converted, ok := toFiberHandler(tc.build(t, bound))
			require.True(t, ok)

			nextCalled := false
			ctx.route = &Route{Handlers: []Handler{converted, func(Ctx) error {
				nextCalled = true
				return tc.nextErr
			}}}

			err := converted(ctx)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.wantErr)
			}
			if tc.isNext {
				require.ErrorIs(t, err, tc.nextErr)
			}
			require.Equal(t, tc.wantNext, nextCalled)
			if tc.check != nil {
				tc.check(t, ctx)
			}
		})
	}
}

func TestAdapter_MixedHandlerIntegration(t *testing.T) {
	t.Parallel()
	app := New()

	app.Use(func(c Ctx) error {
		c.Set("X-Middleware", "fiber")
		return c.Next()
	})

	app.Use(func(_ Req, res Res, next func() error) error {
		res.Set("X-Express", "middleware")
		return next()
	})

	app.Get("/fiber", func(c Ctx) error {
		c.Set("X-Route", "fiber")
		return c.SendString("fiber handler")
	})

	app.Post("/express", func(_ Req, res Res) error {
		res.Set("X-Route", "express")
		return res.SendString("express handler")
	})

	app.Put("/http", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Route", "http")
		w.WriteHeader(http.StatusAccepted)
		_, err := w.Write([]byte("http handler"))
		assert.NoError(t, err)
	})

	app.Delete("/fasthttp", func(ctx *fasthttp.RequestCtx) error {
		ctx.Response.Header.Set("X-Route", "fasthttp")
		ctx.SetStatusCode(http.StatusCreated)
		ctx.SetBodyString("fasthttp handler")
		return nil
	})

	tests := []struct {
		name       string
		method     string
		path       string
		wantBody   string
		wantRoute  string
		wantStatus int
	}{
		{name: "fiber", method: http.MethodGet, path: "/fiber", wantStatus: http.StatusOK, wantBody: "fiber handler", wantRoute: "fiber"},
		{name: "express", method: http.MethodPost, path: "/express", wantStatus: http.StatusOK, wantBody: "express handler", wantRoute: "express"},
		{name: "net/http", method: http.MethodPut, path: "/http", wantStatus: http.StatusAccepted, wantBody: "http handler", wantRoute: "http"},
		{name: "fasthttp", method: http.MethodDelete, path: "/fasthttp", wantStatus: http.StatusCreated, wantBody: "fasthttp handler", wantRoute: "fasthttp"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp := apptest.Do(t, app, apptest.Req(tc.method, tc.path))
			t.Cleanup(func() { require.NoError(t, resp.Body.Close()) })

			body := apptest.Body(t, resp)

			require.Equal(t, tc.wantStatus, resp.StatusCode)
			require.Equal(t, tc.wantBody, body)
			require.Equal(t, "fiber", resp.Header.Get("X-Middleware"))
			require.Equal(t, "middleware", resp.Header.Get("X-Express"))
			require.Equal(t, tc.wantRoute, resp.Header.Get("X-Route"))
		})
	}
}

func TestToFiberHandler_ExpressNextNoArgMiddleware(t *testing.T) {
	t.Parallel()
	app := New()
	t.Cleanup(func() { require.NoError(t, app.Shutdown()) })

	callOrder := make([]string, 0, 2)

	app.Use(func(req Req, res Res, next func()) {
		callOrder = append(callOrder, "middleware")
		next()
		assert.Equal(t, app, req.App())
		assert.Equal(t, app, res.App())
	})

	app.Get("/", func(c Ctx) error {
		callOrder = append(callOrder, "handler")
		return c.SendStatus(http.StatusOK)
	})

	resp := apptest.Expect(t, app, "/", http.StatusOK)
	require.NoError(t, resp.Body.Close())

	require.Equal(t, []string{"middleware", "handler"}, callOrder)
}

// adapterConvertAndRun converts handler with toFiberHandler and runs it on a new context, which it returns.
func adapterConvertAndRun(t *testing.T, handler any) Ctx {
	t.Helper()

	converted, ok := toFiberHandler(handler)
	require.True(t, ok)
	require.NotNil(t, converted)

	ctx := apptest.Ctx(t, New())
	require.NoError(t, converted(ctx))
	return ctx
}

func TestCollectHandlers_HTTPHandler(t *testing.T) {
	t.Parallel()
	var writeErr error
	httpHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-HTTP", "ok")
		w.WriteHeader(http.StatusTeapot)
		_, writeErr = w.Write([]byte("http"))
	})

	handlers := collectHandlers("test", httpHandler)
	require.Len(t, handlers, 1)
	converted := handlers[0]
	require.NotNil(t, converted)

	ctx := apptest.Ctx(t, New())

	require.NoError(t, converted(ctx))
	require.Equal(t, http.StatusTeapot, ctx.Response().StatusCode())
	require.Equal(t, "ok", string(ctx.Response().Header.Peek("X-HTTP")))
	require.Equal(t, "http", string(ctx.Response().Body()))
	require.NoError(t, writeErr)
}

func TestToFiberHandler_HTTPHandler(t *testing.T) {
	t.Parallel()
	var writeErr error
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-HTTP", "handler")
		_, writeErr = w.Write([]byte("through"))
	})

	ctx := adapterConvertAndRun(t, handler)

	require.Equal(t, "handler", string(ctx.Response().Header.Peek("X-HTTP")))
	require.Equal(t, "through", string(ctx.Response().Body()))
	require.NoError(t, writeErr)
}

func TestToFiberHandler_FasthttpHandlerWithError(t *testing.T) {
	t.Parallel()
	_, ctx := newTestCtx(t)

	fasthttpHandler := func(fctx *fasthttp.RequestCtx) error {
		fctx.Response.Header.Set("X-FASTHTTP", "error")
		return errors.New("fasthttp error")
	}

	converted, ok := toFiberHandler(fasthttpHandler)
	require.True(t, ok)
	require.NotNil(t, converted)

	require.EqualError(t, converted(ctx), "fasthttp error")
	require.Equal(t, "error", string(ctx.Response().Header.Peek("X-FASTHTTP")))
}

func TestToFiberHandler_HTTPHandler_Flush(t *testing.T) {
	t.Parallel()
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-HTTP", "handler")
		_, err := w.Write([]byte("through"))
		flusher, ok := w.(http.Flusher)
		assert.True(t, ok, "w does not implement http.Flusher")
		flusher.Flush()
		assert.NoError(t, err)
	})

	ctx := adapterConvertAndRun(t, handler)

	require.Equal(t, "handler", string(ctx.Response().Header.Peek("X-HTTP")))
	require.Equal(t, "through", string(ctx.Response().Body()))
}

func TestWrapHTTPHandler_Flush_App_Test(t *testing.T) {
	t.Parallel()
	app := New()

	app.Get("/", func(w http.ResponseWriter, _ *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("w does not implement http.Flusher")
		}
		w.WriteHeader(StatusOK)
		fmt.Fprintf(w, "Hello ")
		flusher.Flush()
		fmt.Fprintf(w, "World!")
	})

	resp := apptest.Do(t, app, "/")
	defer resp.Body.Close() //nolint:errcheck // not needed

	require.Equal(t, StatusOK, resp.StatusCode)

	require.Equal(t, "Hello World!", apptest.Body(t, resp))
}

func Test_HTTPHandler_App_Test_Interrupted(t *testing.T) {
	t.Parallel()
	app := New()

	app.Get("/", func(w http.ResponseWriter, _ *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("w does not implement http.Flusher")
		}
		w.WriteHeader(StatusOK)
		fmt.Fprintf(w, "Hello ")
		flusher.Flush()
		time.Sleep(500 * time.Millisecond)
		fmt.Fprintf(w, "World!")
	})

	resp, err := app.Test(httptest.NewRequest(MethodGet, "/", http.NoBody), TestConfig{
		Timeout:       200 * time.Millisecond,
		FailOnTimeout: true, // Changed to true to test interrupted behavior
	})
	// With FailOnTimeout: true, we should get a timeout error
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.Nil(t, resp)
}

func TestToFiberHandler_HTTPHandlerFunc(t *testing.T) {
	t.Parallel()
	httpFunc := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }

	ctx := adapterConvertAndRun(t, httpFunc)

	require.Equal(t, http.StatusNoContent, ctx.Response().StatusCode())
}

func TestWrapHTTPHandler_Nil(t *testing.T) {
	t.Parallel()
	require.Nil(t, wrapHTTPHandler(nil))
}

// A body stream that fails halfway is a bad request, unless its error names a status of its own.
func TestWrapHTTPHandler_StreamedBodyReadError(t *testing.T) {
	t.Parallel()
	app := New(Config{StreamRequestBody: true, BodyLimit: 1024})

	for _, tc := range []struct {
		err  error
		want error
		name string
	}{
		{name: "broken chunk", err: errors.New("broken chunk"), want: ErrBadRequest},
		{name: "error with a status", err: ErrRequestHeaderFieldsTooLarge, want: ErrRequestHeaderFieldsTooLarge},
		{name: "stalled upload", err: os.ErrDeadlineExceeded, want: ErrRequestTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := apptest.Ctx(t, app)
			c.Request().SetBodyStream(iotest.ErrReader(tc.err), -1)
			require.ErrorIs(t, wrapHTTPHandler(http.NotFoundHandler())(c), tc.want)
		})
	}
}

func TestWrapHTTPHandler_StreamedTrailerCap(t *testing.T) {
	t.Parallel()
	app := New(Config{StreamRequestBody: true})
	app.Post("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(w, r.Body)
		assert.NoError(t, err)
	}))
	ln := startRawServer(t, app)

	raw := "POST / HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n5\r\nhello\r\n0\r\n" +
		apptest.FieldLines("X-", "v", fieldname.MaxTrailers+1) + "\r\n"
	rawExpectStatus(t, ln, raw, StatusRequestHeaderFieldsTooLarge)
}

func TestCollectHandlers_InvalidHandler(t *testing.T) {
	t.Parallel()
	var (
		handlerFunc           http.HandlerFunc
		handler               http.Handler
		raw                   func(http.ResponseWriter, *http.Request)
		requestHandler        fasthttp.RequestHandler
		requestHandlerWithErr func(*fasthttp.RequestCtx) error
	)

	tests := []struct {
		handler any
		name    string
	}{
		{name: "HandlerFunc", handler: handlerFunc},
		{name: "Handler", handler: handler},
		{name: "Function", handler: raw},
		{name: "FuncHTTPHandler", handler: dummyFuncHandler(nil)},
		{name: "RequestHandler", handler: requestHandler},
		{name: "RequestHandlerWithError", handler: requestHandlerWithErr},
		{name: "unsupported type", handler: 42},
		{name: "typed nil pointer http.Handler", handler: http.Handler((*dummyHandler)(nil))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			expected := fmt.Sprintf("context: invalid handler #0 (%T)\n", tt.handler)

			require.PanicsWithValue(t, expected, func() { collectHandlers("context", tt.handler) })
		})
	}
}

type dummyHandler struct{}

func (dummyHandler) ServeHTTP(http.ResponseWriter, *http.Request) {}

type dummyFuncHandler func(http.ResponseWriter, *http.Request)

func (handler dummyFuncHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if handler == nil {
		return
	}
	handler(w, r)
}

func TestCollectHandlers_FasthttpHandler(t *testing.T) {
	t.Parallel()
	before := func(c Ctx) error {
		c.Set("X-Before", "fiber")
		return nil
	}

	fasthttpHandler := fasthttp.RequestHandler(func(ctx *fasthttp.RequestCtx) {
		ctx.Response.Header.Set("X-FASTHTTP", "ok")
		ctx.SetBody([]byte("done"))
	})

	handlers := collectHandlers("fasthttp", before, fasthttpHandler)
	require.Len(t, handlers, 2)

	ctx := apptest.Ctx(t, New())

	for _, handler := range handlers {
		require.NoError(t, handler(ctx))
	}

	require.Equal(t, "fiber", string(ctx.Response().Header.Peek("X-Before")))
	require.Equal(t, "ok", string(ctx.Response().Header.Peek("X-FASTHTTP")))
	require.Equal(t, "done", string(ctx.Response().Body()))
}

func TestCollectHandlers_FiberHandlerNoErrorReturn(t *testing.T) {
	t.Parallel()
	noError := func(c Ctx) { c.Set("X-Handler", "fiber") }

	handlers := collectHandlers("ctx", noError)
	require.Len(t, handlers, 1)

	ctx := apptest.Ctx(t, New())

	require.NoError(t, handlers[0](ctx))
	require.Equal(t, "fiber", string(ctx.Response().Header.Peek("X-Handler")))
}

func TestCollectHandlers_MixedHandlers(t *testing.T) {
	t.Parallel()
	before := func(c Ctx) error {
		c.Set("X-Before", "fiber")
		return nil
	}
	var writeErr error
	httpHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, writeErr = w.Write([]byte("done"))
	})

	handlers := collectHandlers("test", before, httpHandler)
	require.Len(t, handlers, 2)
	require.Equal(t, reflect.ValueOf(before).Pointer(), reflect.ValueOf(handlers[0]).Pointer())
	require.NotNil(t, handlers[1])

	ctx := apptest.Ctx(t, New())

	require.NoError(t, handlers[0](ctx))
	require.NoError(t, handlers[1](ctx))
	require.Equal(t, "done", string(ctx.Response().Body()))
	require.Equal(t, "fiber", string(ctx.Response().Header.Peek("X-Before")))
	require.NoError(t, writeErr)
}

func TestCollectHandlers_Nil(t *testing.T) {
	t.Parallel()
	require.PanicsWithValue(t, "nil: invalid handler #0 (<nil>)\n", func() { collectHandlers("nil", nil) })
}

// Test_HTTPHandler_Direct_PathValuesAndContext pins what a directly registered handler is given besides the request
// line: the route's params as path values, decoded once whatever UnescapePath says, the route's path as the pattern,
// and a request context that answers with c.Locals and c.Context().
func Test_HTTPHandler_Direct_PathValuesAndContext(t *testing.T) {
	t.Parallel()
	type ctxKey struct{}
	for _, unescape := range []bool{false, true} {
		t.Run(fmt.Sprint("unescape=", unescape), func(t *testing.T) {
			t.Parallel()
			app := New(Config{UnescapePath: unescape})
			app.Use(func(c Ctx) error {
				c.Locals("local", "from-locals")
				c.SetContext(context.WithValue(c.Context(), ctxKey{}, "from-context"))
				return c.Next()
			})
			app.Get("/users/:id/files/*", func(w http.ResponseWriter, r *http.Request) {
				_, err := fmt.Fprintf(w, "%s|%s|%s|%v|%v", r.PathValue("id"), r.PathValue("*"), r.Pattern,
					r.Context().Value("local"), r.Context().Value(ctxKey{}))
				assert.NoError(t, err)
			})
			apptest.ExpectBody(t, app, "/users/%2570/files/a%20b/c", StatusOK, "%70|a b/c|/users/:id/files/*|from-locals|from-context")
		})
	}
}

// serveRawTarget runs app on a request whose request line carries target as is.
func serveRawTarget(t *testing.T, app *App, target string) *fasthttp.Response {
	t.Helper()

	fctx := wireRequestCtx(t, MethodGet+" "+target+" HTTP/1.1\r\nHost: example.com\r\n\r\n", nil)
	app.Handler()(fctx)
	return &fctx.Response
}

func Test_HTTPHandler_Direct_ServesRoutedPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "admin"), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "pub"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "admin", "secret.txt"), []byte("secret"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pub", "ok.txt"), []byte("ok"), 0o600))

	fileServer := http.FileServer(http.Dir(dir))
	files := fasthttp.FSHandler(dir, 0)
	shapes := map[string]any{
		"http.Handler":                   fileServer,
		"http.HandlerFunc":               http.HandlerFunc(fileServer.ServeHTTP),
		"http func":                      fileServer.ServeHTTP,
		"fasthttp.RequestHandler":        files,
		"func(*fasthttp.RequestCtx) err": func(ctx *fasthttp.RequestCtx) error { files(ctx); return nil },
	}
	mounts := map[string]func(app *App, h any){
		"Use":     func(app *App, h any) { app.Use(h) },
		"Get /*":  func(app *App, h any) { app.Get("/*", h) },
		"Group /": func(app *App, h any) { app.Group("/", h) },
	}
	// target -> status without and with UnescapePath; under UnescapePath the router decodes %2F itself
	respelled := map[string][2]int{
		"/admin%2Fsecret.txt":              {StatusNotFound, StatusUnauthorized},
		"/admin%2F":                        {StatusNotFound, StatusUnauthorized},
		"/pub/..%2Fadmin/secret.txt":       {StatusNotFound, StatusUnauthorized},
		"/pub/..%2fadmin%2fsecret.txt":     {StatusNotFound, StatusUnauthorized},
		"/pub%2F..%2Fadmin%2Fsecret.txt":   {StatusNotFound, StatusUnauthorized},
		"//admin/secret.txt":               {StatusNotFound, StatusNotFound},
		"/%2Fadmin/secret.txt":             {StatusNotFound, StatusNotFound},
		"/pub//../admin/secret.txt":        {StatusNotFound, StatusNotFound},
		`/pub/..\admin/secret.txt`:         {StatusNotFound, StatusNotFound},
		"/pub/%%32e%%32e/admin/secret.txt": {StatusNotFound, StatusNotFound},
	}

	for shape, handler := range shapes {
		for mount, register := range mounts {
			for i, unescape := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/unescape=%v", shape, mount, unescape), func(t *testing.T) {
					t.Parallel()
					app := New(Config{UnescapePath: unescape})
					app.Use("/admin", func(c Ctx) error { return c.SendStatus(StatusUnauthorized) })
					register(app, handler)

					for _, target := range []string{
						"/pub/ok.txt", "/pub/ok.txt?a=%2F", "/pub/./ok.txt", "/%70ub/ok.txt", "/x/../pub/ok.txt",
						"http://example.org/pub/ok.txt",
					} {
						resp := serveRawTarget(t, app, target)
						require.Equal(t, StatusOK, resp.StatusCode(), target)
						require.Equal(t, "ok", string(resp.Body()), target)
					}
					for _, target := range []string{"/admin/secret.txt", "/pub/../admin/secret.txt", "/%61dmin/secret.txt"} {
						require.Equal(t, StatusUnauthorized, serveRawTarget(t, app, target).StatusCode(), target)
					}
					for target, want := range respelled {
						resp := serveRawTarget(t, app, target)
						require.Equal(t, want[i], resp.StatusCode(), target)
						require.NotContains(t, string(resp.Body()), "secret", target)
					}
				})
			}
		}
	}
}

// Test_Adapter_FastHTTP_RestoresRequestLine pins that the request line comes back once a fasthttp route handler returned,
// unless the response is a body stream or hijacked: a net/http handler adapted by fasthttpadaptor goes on reading the line
// then (see Test_Adapter_FastHTTP_AdaptedHandlerKeepsItsRequest), so it is left as the handler read it, as for the
// net/http types.
func Test_Adapter_FastHTTP_RestoresRequestLine(t *testing.T) {
	t.Parallel()
	const target = "/a/../%70ub/x%20y?q=%2F"
	const routed = "/pub/x%20y?q=%2F"
	for name, tc := range map[string]struct {
		respond func(ctx *fasthttp.RequestCtx)
		want    string
	}{
		"buffered":    {respond: func(ctx *fasthttp.RequestCtx) { ctx.SetBodyString("ok") }, want: target},
		"body stream": {respond: func(ctx *fasthttp.RequestCtx) { ctx.SetBodyStream(strings.NewReader("ok"), 2) }, want: routed},
		"hijacked":    {respond: func(ctx *fasthttp.RequestCtx) { ctx.Hijack(func(net.Conn) {}) }, want: routed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var read, after string
			app := New()
			app.Use(func(c Ctx) error {
				err := c.Next()
				after = c.OriginalURL()
				return err
			})
			app.Use(func(ctx *fasthttp.RequestCtx) error {
				read = string(ctx.Path()) + "?" + string(ctx.QueryArgs().QueryString())
				tc.respond(ctx)
				return nil
			})

			serveRawTarget(t, app, target)
			require.Equal(t, "/pub/x y?q=%2F", read, "the handler reads the routed path")
			require.Equal(t, tc.want, after)
		})
	}
}

// Test_Adapter_FastHTTP_AdaptedHandlerKeepsItsRequest pins that a net/http handler adapted by fasthttpadaptor and registered
// as a route handler, which flushes and goes on, reads the request line it was given until it returns: its URL and
// RequestURI alias the line, so writing the original line over it once the route handler returned changed what it reads.
func Test_Adapter_FastHTTP_AdaptedHandlerKeepsItsRequest(t *testing.T) {
	t.Parallel()
	proceed := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(proceed) }) }
	t.Cleanup(release)
	type reading struct{ before, after string }
	got := make(chan reading, 1)
	app := New()
	app.Get("/events", fasthttpadaptor.NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		before := r.URL.Path + "|" + r.RequestURI
		_, err := io.WriteString(w, "first")
		assert.NoError(t, err)
		assert.NoError(t, http.NewResponseController(w).Flush())
		<-proceed
		got <- reading{before: before, after: r.URL.Path + "|" + r.RequestURI}
	})))

	serveRawTarget(t, app, "/a/../events?x=1")
	release()
	require.Equal(t, reading{before: "/events|/events?x=1", after: "/events|/events?x=1"}, apptest.Recv(t, got, 5*time.Second))
}

// Test_Adapter_RestoresAnOriginFormTargetAsAPath pins that a route handler gives the request line back so that a
// target that begins with "//" and holds "://" is still a path: fasthttp takes the first segment of such a target for
// the host when it parses the line again, and the Host header is the host of the request once the handler returned.
func Test_Adapter_RestoresAnOriginFormTargetAsAPath(t *testing.T) {
	t.Parallel()
	for name, handler := range map[string]any{
		"net/http": http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, err := io.WriteString(w, "ok")
			assert.NoError(t, err)
		}),
		"fasthttp": fasthttp.RequestHandler(func(ctx *fasthttp.RequestCtx) { ctx.SetBodyString("ok") }),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := New()
			var after string
			app.Use(func(c Ctx) error {
				c.Path("/pub/x") // the routed path is not the line, so the line is set for the handler and put back
				err := c.Next()
				after = c.Host() + "|" + c.OriginalURL()
				return err
			})
			app.Use(handler)
			fctx := wireRequestCtx(t, "GET //internal.example.com/data?x=:// HTTP/1.1\r\nHost: other.example\r\n\r\n", nil)
			app.Handler()(fctx)
			require.Equal(t, StatusOK, fctx.Response.StatusCode())
			require.Equal(t, "other.example|//internal.example.com/data?x=://", after)
		})
	}
}

// Test_Adapter_FastHTTP_KeepsTargetsThatAreNoPath pins that the asterisk form of OPTIONS and the authority form of
// CONNECT, which have no path to guard, reach a fasthttp handler as sent, while the ones that hide a path do not.
func Test_Adapter_FastHTTP_KeepsTargetsThatAreNoPath(t *testing.T) {
	t.Parallel()
	app := New()
	app.Use(fasthttp.RequestHandler(func(ctx *fasthttp.RequestCtx) {
		ctx.SetStatusCode(StatusTeapot) // a 2xx to CONNECT has no content
		ctx.SetBodyString(string(ctx.RequestURI()))
	}))

	for _, tc := range []struct {
		name, raw, body string
		status          int
	}{
		{"asterisk-form", "OPTIONS * HTTP/1.1\r\nHost: example.com\r\n\r\n", "*", StatusTeapot},
		{"authority-form", "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n", "example.com:443", StatusTeapot},
		{"authority-form with an IPv6 literal", "CONNECT [::1]:443 HTTP/1.1\r\nHost: [::1]:443\r\n\r\n", "[::1]:443", StatusTeapot},
		{"no authority, a byte of UTF-8", "CONNECT \u00fcber HTTP/1.1\r\nHost: example.com\r\n\r\n", "", StatusNotFound},
		{"no authority, brackets", "CONNECT a[1] HTTP/1.1\r\nHost: example.com\r\n\r\n", "", StatusNotFound},
		{"authority-form with an empty segment", "CONNECT //admin/data.txt HTTP/1.1\r\nHost: example.com\r\n\r\n", "", StatusNotFound},
		{"authority-form with an escaped slash", "CONNECT admin%2Fdata.txt HTTP/1.1\r\nHost: example.com\r\n\r\n", "", StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			status, body := serveRaw(t, app, tc.raw)
			require.Equal(t, tc.status, status)
			if tc.status == StatusTeapot {
				require.Equal(t, tc.body, body)
			}
		})
	}
}

// Test_HTTPHandler_Direct_TargetsThatAreNoPath pins that the target of OPTIONS * and the authority form of CONNECT, which
// hold no path, reach a net/http handler registered directly as the router read them (rooted, a byte a path may not carry
// raw escaped) and are not refused for their spelling: an IPv6 literal holds "[" and "]", which a path sent with them is
// answered 404 for (see Test_HTTPHandler_FileServerOneSpelling). A target that does hold a path is judged as one.
func Test_HTTPHandler_Direct_TargetsThatAreNoPath(t *testing.T) {
	t.Parallel()
	app := New()
	app.Use(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(StatusTeapot) // a 2xx to CONNECT has no content
		_, err := io.WriteString(w, r.RequestURI+"|"+r.Host)
		assert.NoError(t, err)
	})

	for _, tc := range []struct {
		name, raw, body string
		status          int
	}{
		{"asterisk-form", "OPTIONS * HTTP/1.1\r\nHost: example.com\r\n\r\n", "/*|example.com", StatusTeapot},
		{"authority-form", "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n", "/example.com:443|example.com:443", StatusTeapot},
		{"authority-form with an IPv6 literal", "CONNECT [::1]:443 HTTP/1.1\r\nHost: [::1]:443\r\n\r\n", "/%5B::1%5D:443|[::1]:443", StatusTeapot},
		{"no authority, a byte of UTF-8", "CONNECT \u00fcber HTTP/1.1\r\nHost: example.com\r\n\r\n", "", StatusNotFound},
		{"no authority, brackets", "CONNECT a[1] HTTP/1.1\r\nHost: example.com\r\n\r\n", "", StatusNotFound},
		{"authority-form with a path", "CONNECT [::1]:443/x HTTP/1.1\r\nHost: [::1]:443\r\n\r\n", "", StatusNotFound},
		{"origin-form with brackets", "GET /a[1] HTTP/1.1\r\nHost: example.com\r\n\r\n", "", StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			status, body := serveRaw(t, app, tc.raw)
			require.Equal(t, tc.status, status)
			if tc.status == StatusTeapot {
				require.Equal(t, tc.body, body)
			}
		})
	}
}

// echoRequestURI is a fasthttp handler that answers with the request line it reads.
func echoRequestURI(ctx *fasthttp.RequestCtx) { ctx.SetBodyString(string(ctx.RequestURI())) }

// Test_Adapter_FastHTTP_ReadsTheRoutedTarget pins what a fasthttp and a net/http route handler read of the request line:
// a line that already spells the routed path, with or without a query, as it is, and the ones next to it that differ
// in a byte, or in what a handler did to the query or the path, respelled or answered 404.
func Test_Adapter_FastHTTP_ReadsTheRoutedTarget(t *testing.T) {
	t.Parallel()
	shapes := map[string]any{
		"fasthttp": fasthttp.RequestHandler(echoRequestURI),
		"net/http": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, err := io.WriteString(w, r.RequestURI)
			assert.NoError(t, err)
		}),
	}
	changes := map[string]func(c Ctx){
		"read":             func(c Ctx) { _ = c.Query("x") },
		"add":              func(c Ctx) { c.Request().URI().QueryArgs().Add("k", "v") },
		"set":              func(c Ctx) { c.Request().URI().QueryArgs().Set("x", "9") },
		"reset":            func(c Ctx) { c.Request().URI().QueryArgs().Reset() },
		"set query string": func(c Ctx) { c.Request().URI().SetQueryString("z=1") },
		"rewrite path":     func(c Ctx) { c.Path("/c") },
	}
	for _, tc := range []struct {
		name, target, change string
		want                 string // what the handler read of the request line; "" for a request answered 404
	}{
		{name: "path", target: "/a/b-c_d.e~f", want: "/a/b-c_d.e~f"},
		{name: "root", target: "/", want: "/"},
		{name: "trailing slash", target: "/a/", want: "/a/"},
		{name: "query", target: "/a?x=1&y=%20;z", want: "/a?x=1&y=%20;z"},
		{name: "query read", target: "/a?x=a%20b&c=;d", want: "/a?x=a%20b&c=;d", change: "read"},
		{name: "escape", target: "/a%20b?x=1", want: "/a%20b?x=1"},
		{name: "path parameter", target: "/a;b", want: "/a;b"},
		{name: "empty query", target: "/a?", want: "/a"},
		{name: "dot segment", target: "/a/./b", want: "/a/b"},
		{name: "empty segment", target: "/a//b"},
		{name: "escaped slash", target: "/a%2Fb"},
		{name: "second spelling", target: "/R%26D"},
		{name: "backslash", target: `/a\b`},
		{name: "parameters alone", target: "/;x/admin"},
		{name: "dot segment parameters", target: "/a/..;/b"},
		{name: "arguments added", target: "/a", want: "/a?k=v", change: "add"},
		{name: "arguments set", target: "/a?x=1", want: "/a?x=9", change: "set"},
		{name: "arguments removed", target: "/a?x=1", want: "/a", change: "reset"},
		{name: "query string set", target: "/a", want: "/a?z=1", change: "set query string"},
		{name: "path rewritten", target: "/a/b?x=1", want: "/c?x=1", change: "rewrite path"},
	} {
		for shape, handler := range shapes {
			for _, immutable := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/immutable=%v", tc.name, shape, immutable), func(t *testing.T) {
					t.Parallel()
					app := New(Config{Immutable: immutable})
					app.Use(func(c Ctx) error {
						if change := changes[tc.change]; change != nil {
							change(c)
						}
						return c.Next()
					})
					app.Use(handler)

					resp := serveRawTarget(t, app, tc.target)
					if tc.want == "" {
						require.Equal(t, StatusNotFound, resp.StatusCode())
						return
					}
					require.Equal(t, StatusOK, resp.StatusCode())
					require.Equal(t, tc.want, string(resp.Body()))
				})
			}
		}
	}
}

// Test_Adapter_FastHTTP_UnescapePathRespellsTheLine pins that under UnescapePath, which makes the router decode every
// escape and the handler get the path escaped again by segment, a line that is made of plain bytes is respelled too
// when a segment holds one of them that is escaped again, a comma.
func Test_Adapter_FastHTTP_UnescapePathRespellsTheLine(t *testing.T) {
	t.Parallel()
	app := New(Config{UnescapePath: true})
	app.Use(fasthttp.RequestHandler(echoRequestURI))

	resp := serveRawTarget(t, app, "/a,b/c:d?x=1")
	require.Equal(t, StatusOK, resp.StatusCode())
	require.Equal(t, "/a%2Cb/c:d?x=1", string(resp.Body()))
}

// Test_Adapter_UnescapePathParameters pins that under UnescapePath a fasthttp and a net/http route handler are answered
// 404, as they are without it, for a "." or ".." segment that carries parameters and for a segment of parameters alone
// before another, whether the ";" arrived raw or as "%3B": the router decodes it, and so does the handler, although
// the line it is given spells it "%3B".
func Test_Adapter_UnescapePathParameters(t *testing.T) {
	t.Parallel()
	for name, handler := range map[string]any{
		"fasthttp": fasthttp.RequestHandler(echoRequestURI),
		"net/http": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, err := io.WriteString(w, r.RequestURI)
			assert.NoError(t, err)
		}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := New(Config{UnescapePath: true})
			app.Use(handler)

			for _, target := range []string{"/a/..;/b", "/a/..%3B/b", "/a/.%3bx/b", "/;x/admin", "/%3Bx/admin"} {
				require.Equal(t, StatusNotFound, serveRawTarget(t, app, target).StatusCode(), target)
			}
			for target, want := range map[string]string{"/a;b/c": "/a%3Bb/c", "/a%3Bb": "/a%3Bb", "/a/;x": "/a/%3Bx"} {
				resp := serveRawTarget(t, app, target)
				require.Equal(t, StatusOK, resp.StatusCode(), target)
				require.Equal(t, want, string(resp.Body()), target)
			}
		})
	}
}

// Test_Adapter_StrayPercent pins that a net/http route handler is answered 400, as net/http's own server answers it, for a
// path whose "%" begins no escape, and that a fasthttp route handler is not: fasthttp decodes "/100%" and "/100%25" into
// one path for it, so there is no second spelling to keep out, and it is given the line Routed spells for it. With
// UnescapePath the router decodes every escape itself, and both kinds get the one path.
func Test_Adapter_StrayPercent(t *testing.T) {
	t.Parallel()
	netHTTP := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.WriteString(w, r.RequestURI)
		assert.NoError(t, err)
	})
	for _, tc := range []struct {
		handler  any
		name     string
		want     string // what the handler reads of "/100%/x" when it is answered 200
		status   int    // the answer for "/100%/x"
		unescape bool
	}{
		{name: "net/http", handler: netHTTP, status: StatusBadRequest},
		{name: "net/http, UnescapePath", handler: netHTTP, unescape: true, status: StatusOK, want: "/100%25/x"},
		{name: "fasthttp", handler: fasthttp.RequestHandler(echoRequestURI), status: StatusOK, want: "/100%25/x"},
		{name: "fasthttp, UnescapePath", handler: fasthttp.RequestHandler(echoRequestURI), unescape: true, status: StatusOK, want: "/100%25/x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := New(Config{UnescapePath: tc.unescape})
			app.Use(tc.handler)

			resp := serveRawTarget(t, app, "/100%/x")
			require.Equal(t, tc.status, resp.StatusCode())
			if tc.status == StatusOK {
				require.Equal(t, tc.want, string(resp.Body()))
			}
			resp = serveRawTarget(t, app, "/100%25/x?y=%zz")
			require.Equal(t, StatusOK, resp.StatusCode())
			require.Equal(t, "/100%25/x?y=%zz", string(resp.Body()))
		})
	}
}

// Test_Adapter_FastHTTP_DispatchAllocations pins that a fasthttp route handler costs the router no allocation more than
// one that takes the Ctx for a request line that already spells the routed path, query or not, but for the copy
// Immutable makes of the path it compares the line with.
//
// Not parallel: AllocsPerRun counts allocations process-wide, and Go pauses parallel tests while a sequential one runs.
func Test_Adapter_FastHTTP_DispatchAllocations(t *testing.T) {
	// The fewest allocations of many single runs, not an average: under -race sync.Pool drops a quarter of what it is
	// handed at random, so an average varies from one run to the next.
	allocs := func(immutable bool, target string, handler any) float64 {
		app := New(Config{Immutable: immutable})
		app.Get("/foo/:id", handler)
		h := app.Handler()
		fctx := &fasthttp.RequestCtx{}
		fctx.Request.Header.SetMethod(MethodGet)
		fctx.Request.SetRequestURI(target)
		fewest := math.MaxFloat64
		for range 200 {
			fewest = min(fewest, testing.AllocsPerRun(1, func() { h(fctx) }))
		}
		return fewest
	}
	handlers := map[string]any{
		"fasthttp.RequestHandler":          fasthttp.RequestHandler(func(*fasthttp.RequestCtx) {}),
		"func(*fasthttp.RequestCtx) error": func(*fasthttp.RequestCtx) error { return nil },
	}
	for _, immutable := range []bool{false, true} {
		extra := 0.0
		if immutable {
			extra = 1
		}
		for _, target := range []string{"/foo/bar", "/foo/bar?x=1&y=2"} {
			base := allocs(immutable, target, func(Ctx) error { return nil })
			for name, handler := range handlers {
				got := allocs(immutable, target, handler)
				require.LessOrEqual(t, got, base+extra, "%s %s immutable=%v", name, target, immutable)
			}
		}
	}
}

// A large response of a net/http handler is sent as the handler writes it, and not held in memory until it returns. One
// whose length the handler declared, as http.FileServer does, is sent so from 64 KiB on and keeps the length.
func Test_Adapter_HTTP_LargeResponse(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		encoding string // the Transfer-Encoding that the handler sets
		size     int
		piece    int // how much of the body one Write is given
		declared bool
		flushed  bool // by the handler, after each piece
		streamed bool
	}{
		{name: "declared, small", size: 64 << 10, piece: 1 << 10, declared: true},
		{name: "declared, large", size: 64<<10 + 1, piece: 1 << 10, declared: true, streamed: true},
		{name: "declared, in one piece", size: 4 << 20, piece: 4 << 20, declared: true, streamed: true},
		{name: "declared, flushed", size: 100, piece: 10, declared: true, flushed: true, streamed: true},
		{name: "declared, identity", size: 2 << 20, piece: 32 << 10, encoding: "identity", declared: true, streamed: true},
		{name: "not declared, small", size: 1 << 20, piece: 32 << 10},
		{name: "not declared, large", size: 1<<20 + 1, piece: 32 << 10, streamed: true},
		{name: "not declared, in one piece", size: 4 << 20, piece: 4 << 20, streamed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := bytes.Repeat([]byte("<p>x</p>"), tc.size/8+1)[:tc.size]
			app := New()
			streamed := make(chan bool, 1)
			app.Use(func(c Ctx) error {
				err := c.Next()
				streamed <- c.Response().IsBodyStream()
				return err
			})
			app.Get("/", func(w http.ResponseWriter, _ *http.Request) {
				if tc.declared {
					w.Header().Set(HeaderContentLength, strconv.Itoa(tc.size))
				}
				if tc.encoding != "" {
					w.Header().Set(HeaderTransferEncoding, tc.encoding)
				}
				for piece := range slices.Chunk(body, tc.piece) {
					n, err := w.Write(piece)
					assert.NoError(t, err)
					assert.Len(t, piece, n)
					if tc.flushed {
						assert.NoError(t, http.NewResponseController(w).Flush())
					}
				}
			})

			resp := apptest.Expect(t, app, "/", StatusOK)
			require.Equal(t, tc.streamed, apptest.Recv(t, streamed, time.Second))
			require.Equal(t, "text/html; charset=utf-8", resp.Header.Get(HeaderContentType))
			length := int64(tc.size)
			if tc.streamed && !tc.declared {
				length = -1
			}
			require.Equal(t, length, resp.ContentLength)
			require.True(t, bytes.Equal(body, apptest.BodyBytes(t, resp)))
		})
	}
}

// A handler that writes a large body to a HEAD, as the one of a GET route does, goes on undisturbed until it flushes, and
// is then told that nobody reads it.
func Test_Adapter_HTTP_LargeResponse_Head(t *testing.T) {
	t.Parallel()
	const size = 2 << 20
	for _, declared := range []string{"", strconv.Itoa(size)} {
		app := New()
		written := make(chan error, 1)
		app.Get("/", func(w http.ResponseWriter, r *http.Request) {
			if declared != "" {
				w.Header().Set(HeaderContentLength, declared)
			}
			_, err := io.Copy(w, struct{ io.Reader }{strings.NewReader(strings.Repeat("a", size))}) // in many writes
			undisturbed := errors.Join(err, r.Context().Err())
			assert.NoError(t, http.NewResponseController(w).Flush())
			assert.ErrorIs(t, r.Context().Err(), context.Canceled)
			assert.ErrorIs(t, http.NewResponseController(w).Flush(), http.ErrBodyNotAllowed)
			_, err = w.Write([]byte("a"))
			assert.ErrorIs(t, err, http.ErrBodyNotAllowed)
			written <- undisturbed
		})
		resp := apptest.Expect(t, app, httptest.NewRequest(MethodHead, "/", http.NoBody), StatusOK)
		require.Equal(t, declared, resp.Header.Get(HeaderContentLength))
		require.NoError(t, apptest.Recv(t, written, time.Second))
	}
}

// A middleware that reads the body finds all of it behind a HEAD too, or it would send the length of a part.
func Test_Adapter_HTTP_LargeResponse_HeadBodyIsWhole(t *testing.T) {
	t.Parallel()
	const size = 2 << 20
	for _, declared := range []string{"", strconv.Itoa(size)} {
		app := New()
		read := make(chan int, 1)
		app.Use(func(c Ctx) error {
			err := c.Next()
			read <- len(c.Response().Body())
			return err
		})
		app.Get("/", func(w http.ResponseWriter, _ *http.Request) {
			if declared != "" {
				w.Header().Set(HeaderContentLength, declared)
			}
			_, err := io.WriteString(w, strings.Repeat("a", size))
			assert.NoError(t, err)
		})
		resp := apptest.Expect(t, app, httptest.NewRequest(MethodHead, "/", http.NoBody), StatusOK)
		require.Equal(t, size, apptest.Recv(t, read, time.Second))
		require.Equal(t, int64(size), resp.ContentLength)
	}
}

// An HTTP/1.0 client reads no chunks, so a body without a declared length is sent with the one it has in the end.
func Test_Adapter_HTTP_LargeResponse_HTTP10(t *testing.T) {
	t.Parallel()
	const size = 2 << 20
	app := New()
	app.Get("/", func(w http.ResponseWriter, _ *http.Request) {
		_, err := io.WriteString(w, strings.Repeat("a", size))
		assert.NoError(t, err)
	})
	conn := apptest.Dial(t, apptest.Serve(t, app, ListenConfig{DisableStartupMessage: true}))
	_, err := io.WriteString(conn, "GET / HTTP/1.0\r\nHost: example.com\r\n\r\n")
	require.NoError(t, err)
	reply, err := io.ReadAll(conn)
	require.NoError(t, err)
	header, body, _ := strings.Cut(string(reply), "\r\n\r\n")
	require.Contains(t, header, "Content-Length: "+strconv.Itoa(size))
	require.NotContains(t, header, HeaderTransferEncoding)
	require.Len(t, body, size)
}

// Test_Adapter_FastHTTP_TimedOutHandlerKeepsTheRequest pins that a route handler fasthttp.TimeoutHandler gave up on, which
// goes on reading the request, is not written to once it was answered for: under -race, the line put back is a race with it.
func Test_Adapter_FastHTTP_TimedOutHandlerKeepsTheRequest(t *testing.T) {
	t.Parallel()
	read := make(chan string, 1)
	app := New()
	app.Use(fasthttp.TimeoutHandler(func(ctx *fasthttp.RequestCtx) {
		// No channel to tell it when the request was answered: that would order its read after the write it must not see.
		time.Sleep(150 * time.Millisecond)
		read <- string(ctx.Path())
	}, 20*time.Millisecond, "timeout"))
	ln := apptest.Serve(t, app, ListenConfig{DisableStartupMessage: true})

	conn := apptest.Dial(t, ln)
	_, err := io.WriteString(conn, "GET /%70ub/x?q=1 HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
	require.NoError(t, err)
	reply, err := io.ReadAll(conn)
	require.NoError(t, err)
	require.Contains(t, string(reply), "408 Request Timeout")
	require.Equal(t, "/pub/x", apptest.Recv(t, read, 5*time.Second))
}

// A fasthttp route handler that answered with a timeout response of its own still runs on the request, so the
// middleware before it is told so, as for timeout.New: the ctx is abandoned and Next returns the timeout status.
func Test_Adapter_FastHTTP_TimedOutHandlerIsAbandoned(t *testing.T) {
	t.Parallel()
	for name, adapt := range map[string]func(fasthttp.RequestHandler) any{
		"fasthttp.RequestHandler": func(h fasthttp.RequestHandler) any { return h },
		"func(*fasthttp.RequestCtx) error": func(h fasthttp.RequestHandler) any {
			return func(ctx *fasthttp.RequestCtx) error { h(ctx); return nil }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wrote := make(chan struct{})
			slow := fasthttp.TimeoutHandler(func(ctx *fasthttp.RequestCtx) {
				time.Sleep(150 * time.Millisecond)
				ctx.SetBodyString("late")
				close(wrote)
			}, 20*time.Millisecond, "timeout")
			type outcome struct {
				err       error
				abandoned bool
			}
			seen := make(chan outcome, 1)
			app := New()
			app.Use(func(c Ctx) error {
				err := c.Next()
				seen <- outcome{err: err, abandoned: c.IsAbandoned()}
				return err
			})
			app.Get("/", adapt(slow))

			conn := apptest.Dial(t, apptest.Serve(t, app, ListenConfig{DisableStartupMessage: true}))
			_, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
			require.NoError(t, err)
			reply, err := io.ReadAll(conn)
			require.NoError(t, err)
			require.Contains(t, string(reply), "408 Request Timeout")
			got := apptest.Recv(t, seen, 5*time.Second)
			require.True(t, got.abandoned)
			require.Equal(t, NewError(StatusRequestTimeout), got.err)
			apptest.Recv(t, wrote, 5*time.Second)
		})
	}
}

func Test_HTTPHandler_Direct_RestoresRequestLine(t *testing.T) {
	t.Parallel()
	const target = "/a/../%70ub/x%20y?q=%2F"

	for _, tc := range []struct {
		handler any
		name    string
		panics  bool
	}{
		{name: "returns", handler: func(w http.ResponseWriter, r *http.Request) {
			_, err := io.WriteString(w, r.RequestURI+" "+r.URL.Path)
			assert.NoError(t, err)
		}},
		{name: "panics", panics: true, handler: func(http.ResponseWriter, *http.Request) { panic("direct handler") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				after   string
				nextErr error
			)
			app := New()
			app.Use(func(c Ctx) error {
				nextErr = c.Next()
				after = c.OriginalURL()
				return nextErr
			})
			app.Get("/pub/*", tc.handler)

			resp := serveRawTarget(t, app, target)
			require.Equal(t, target, after)
			if tc.panics {
				// The panic is answered for: c.Next() returns it, with its value, and the ErrorHandler answers 500.
				require.EqualError(t, nextErr, "net/http handler panicked")
				require.EqualError(t, errors.Unwrap(nextErr), "direct handler")
				require.Equal(t, StatusInternalServerError, resp.StatusCode())
				return
			}
			require.NoError(t, nextErr)
			require.Equal(t, StatusOK, resp.StatusCode())
			require.Equal(t, "/pub/x%20y?q=%2F /pub/x y", string(resp.Body()))
		})
	}
}

// Test_abandonTimedOut covers whether the handlers in front are told that a fasthttp handler behind a timeout.New still
// runs, whichever of the two gave up first.
func Test_abandonTimedOut(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		wantErr   error
		name      string
		answered  bool // the timeout.New in front has answered
		abandoned bool // the context is abandoned without a timeout.New, as for an sse stream
		locked    bool // it is answering now
		behind    bool // one behind the fasthttp handler is
		gaveUp    bool // the fasthttp handler answered with a timeout response of its own
		want      bool
	}{
		{name: "neither gave up"},
		{name: "handler done behind an answered timeout", answered: true},
		{name: "abandoned without a timeout", abandoned: true},
		{name: "handler given up behind an answered timeout", answered: true, gaveUp: true, want: true},
		{name: "handler done while the timeout answers", locked: true},
		{name: "handler given up while the timeout answers", locked: true, gaveUp: true, want: true},
		{name: "handler given up while one behind answers", behind: true, gaveUp: true, want: true, wantErr: NewError(StatusRequestTimeout)},
		{name: "only the handler given up", gaveUp: true, want: true, wantErr: NewError(StatusRequestTimeout)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := apptest.CtxFor(t, New(), &fasthttp.RequestCtx{})
			inFront := new(wiretarget.TimeoutAnswer)
			if tc.abandoned {
				c.Abandon()
			} else {
				c.Locals(wiretarget.TimeoutAnswerKey, inFront)
			}
			run := new(answer.Run)
			c.Locals(answer.RunKey, run)
			before, front := answer.Before(c.RequestCtx()), wiretarget.TimeoutInFrontOf(c.RequestCtx())
			if tc.answered || tc.locked {
				run.Leave()
			}
			if tc.answered {
				inFront.Set(c.RequestCtx(), &fasthttp.Response{})
				c.Abandon()
			}
			if tc.locked || tc.behind {
				inFront.Mu.Lock()
				defer inFront.Mu.Unlock()
			}
			if tc.gaveUp {
				c.RequestCtx().TimeoutErrorWithCode("handler", StatusRequestTimeout)
			}

			require.Equal(t, tc.wantErr, abandonTimedOut(c, front))
			require.Equal(t, tc.want, before.After(c.IsAbandoned()).Unfinished())
			require.Equal(t, tc.answered || tc.abandoned || tc.wantErr != nil, c.IsAbandoned())
		})
	}
}

// Test_Adapter_FastHTTP_TimedOutHandlerClosesConnection pins that the timeout response of a fasthttp handler is the last one on its
// connection, which the handler that was given up on may still write to. An HTTP/2 connection stays open.
func Test_Adapter_FastHTTP_TimedOutHandlerClosesConnection(t *testing.T) {
	t.Parallel()
	for name, outer := range map[string]time.Duration{"alone": 0, "behind another that gives up first": 20 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			timeout := 20 * time.Millisecond
			if outer > 0 {
				timeout = 60 * time.Millisecond
			}
			returned := make(chan struct{}, 2)
			api := New()
			api.Get("/fast", func(c Ctx) error { return c.SendString("fast") })
			api.Get("/", fasthttp.TimeoutHandler(func(*fasthttp.RequestCtx) {
				time.Sleep(150 * time.Millisecond)
				returned <- struct{}{}
			}, timeout, "timeout"))
			app := api
			if outer > 0 {
				app = New()
				app.Use(fasthttp.TimeoutHandler(api.Handler(), outer, "timeout"))
			}

			const get = "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"
			responses, after := rawExchange(t, startRawServer(t, app), get+get, 1)
			require.Equal(t, StatusRequestTimeout, responses[0].status)
			require.True(t, responses[0].closes)
			require.Equal(t, connClosed, after)
			apptest.Recv(t, returned, 5*time.Second)
			require.Empty(t, returned, "the request behind ran")

			client, url := protocolClient(t, true), listenHTTP2(t, app)
			require.Contains(t, exchange(t, client, MethodGet, url, nil, nil), "] 408 ")
			require.Contains(t, exchange(t, client, MethodGet, url+"/fast", nil, nil), "] 200 ")
		})
	}
}

// Test_Adapter_FastHTTP_FlushedHandlerKeepsPathViews pins that a net/http handler that goes on reads the path values that a guard has
// left for it in the Locals, whatever is requested meanwhile.
func Test_Adapter_FastHTTP_FlushedHandlerKeepsPathViews(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		adapt   func(http.Handler) any
		dropped bool
	}{
		"fasthttp.RequestHandler": {adapt: func(h http.Handler) any { return fasthttpadaptor.NewFastHTTPHandler(h) }},
		"func(*fasthttp.RequestCtx) error": {adapt: func(h http.Handler) any {
			return func(ctx *fasthttp.RequestCtx) error { fasthttpadaptor.NewFastHTTPHandler(h)(ctx); return nil }
		}},
		"stream dropped": {adapt: func(h http.Handler) any { return fasthttpadaptor.NewFastHTTPHandler(h) }, dropped: true},
		"http.Handler":   {adapt: func(h http.Handler) any { return h }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			proceed, read := make(chan struct{}), make(chan string, 1)
			app := New()
			app.Use(func(c Ctx) error {
				err := c.Next()
				if tc.dropped && c.Response().IsBodyStream() {
					c.Response().ResetBody()
				}
				return err
			})
			app.Get("/rooms/:room", func(c Ctx) error {
				if c.Params("room") != "lobby" {
					return ErrForbidden
				}
				c.Locals("room", c.Params("room"))
				return c.Next()
			}, tc.adapt(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = http.NewResponseController(w).Flush() //nolint:errcheck // fails once the stream was dropped
				<-proceed
				room, ok := r.Context().Value("room").(string)
				assert.True(t, ok)
				read <- room
			})))
			handler := app.Handler()
			get := func(path string) {
				fctx := &fasthttp.RequestCtx{}
				fctx.Request.SetRequestURI(path)
				handler(fctx)
			}
			get("/rooms/lobby")
			for range 50 { // the pool may not hand out the same Ctx at once
				get("/rooms/staff")
			}
			close(proceed)
			require.Equal(t, "lobby", apptest.Recv(t, read, 5*time.Second))
		})
	}
}

// The app that calls the Handler of another one learns that a handler was given up on there, without any timeout.New. Other
// tests here call that, so this one runs in a process of its own.
func Test_Adapter_TimeoutHandler_TellsTheAppInFront(t *testing.T) {
	t.Parallel()
	const child = "FIBER_TEST_ONLY_TIMEOUT_HANDLER"
	if os.Getenv(child) == "" {
		exe, err := os.Executable()
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), child+"=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return
	}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	inner := New()
	inner.Get("/", fasthttp.TimeoutHandler(func(*fasthttp.RequestCtx) { <-release }, time.Millisecond, "late"))
	handler := inner.Handler()
	told := make(chan error, 1)
	app := New()
	app.Use(func(c Ctx) error {
		err := c.Next()
		require.True(t, c.IsAbandoned())
		told <- err
		return err
	})
	app.Get("/", func(c Ctx) error { handler(c.RequestCtx()); return nil })
	apptest.ExpectBody(t, app, "/", StatusRequestTimeout, "late")
	require.Equal(t, NewError(StatusRequestTimeout), <-told)
}
