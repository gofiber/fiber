package fiber_test

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	internalanswer "github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/ctxcopy"
	"github.com/gofiber/fiber/v3/internal/errorreplay"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/fiber/v3/middleware/basicauth"
	"github.com/gofiber/fiber/v3/middleware/cache"
	"github.com/gofiber/fiber/v3/middleware/compress"
	"github.com/gofiber/fiber/v3/middleware/cors"
	"github.com/gofiber/fiber/v3/middleware/csrf"
	"github.com/gofiber/fiber/v3/middleware/deprecation"
	"github.com/gofiber/fiber/v3/middleware/encryptcookie"
	"github.com/gofiber/fiber/v3/middleware/envvar"
	"github.com/gofiber/fiber/v3/middleware/etag"
	"github.com/gofiber/fiber/v3/middleware/helmet"
	"github.com/gofiber/fiber/v3/middleware/hostauthorization"
	"github.com/gofiber/fiber/v3/middleware/ipfilter"
	"github.com/gofiber/fiber/v3/middleware/keyauth"
	"github.com/gofiber/fiber/v3/middleware/limiter"
	"github.com/gofiber/fiber/v3/middleware/proxy"
	"github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/requestid"
	"github.com/gofiber/fiber/v3/middleware/responsetime"
	"github.com/gofiber/fiber/v3/middleware/session"
	"github.com/gofiber/fiber/v3/middleware/sse"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/valyala/fasthttp"
)

type integrationCustomCtx struct {
	*fiber.DefaultCtx
}

func newIntegrationCustomCtx(app *fiber.App) fiber.CustomCtx {
	return &integrationCustomCtx{DefaultCtx: fiber.NewDefaultCtx(app)}
}

func performOversizedRequest(t *testing.T, app *fiber.App, configure func(req *fasthttp.Request)) *fasthttp.Response {
	t.Helper()

	ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})

	req := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(req)
	resp := fasthttp.AcquireResponse()
	t.Cleanup(func() { fasthttp.ReleaseResponse(resp) })

	req.SetRequestURI("http://example.com/")
	req.Header.SetMethod(fiber.MethodPost)
	req.Header.Set(fiber.HeaderOrigin, "https://example.com")
	req.SetBody(bytes.Repeat([]byte{'a'}, 32))
	if configure != nil {
		configure(req)
	}

	client := fasthttp.Client{Dial: func(string) (net.Conn, error) { return ln.Dial() }}

	require.NoError(t, client.Do(req, resp))
	return resp
}

// The ErrorHandler gets the page for a refused request from a route of another app. The middleware in front does not.
func Test_RefusedRequest_ErrorPageOfAnotherApp(t *testing.T) {
	t.Parallel()
	pages := fiber.New()
	pages.All("/*", func(c fiber.Ctx) error { return c.Status(fiber.StatusRequestEntityTooLarge).SendString("page") })
	for name, page := range map[string]fiber.Handler{
		"Handler":  func(c fiber.Ctx) error { pages.Handler()(c.RequestCtx()); return nil },
		"FiberApp": adaptor.HTTPHandler(adaptor.FiberApp(pages)),
	} {
		for _, chain := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, chain %t", name, chain), func(t *testing.T) {
				t.Parallel()
				app := fiber.New(fiber.Config{BodyLimit: 16, ErrorHandler: func(c fiber.Ctx, _ error) error { return page(c) }})
				inChain := make(chan string, 1)
				if chain {
					app.Use(func(c fiber.Ctx) error {
						err := page(c)
						inChain <- string(c.Response().Body())
						return err
					})
				}
				app.Post("/", func(c fiber.Ctx) error { return c.SendString("route") })
				resp := performOversizedRequest(t, app, nil)
				require.Equal(t, fiber.StatusRequestEntityTooLarge, resp.StatusCode())
				require.Equal(t, "page", string(resp.Body()))
				if chain {
					require.NotEqual(t, "page", <-inChain)
				}
			})
		}
	}
}

var integrationEncryptCookieKey = encryptcookie.GenerateKey(32)

// middlewareCombinationTestCase describes a middleware stack that should keep its
// headers intact even when the default error handler runs. Keeping it as a named
// type (instead of an inline struct) makes the massive table below easier to
// scan and extend.
//
//nolint:govet // field alignment is secondary to readability for this test table
type middlewareCombinationTestCase struct { // betteralign:ignore - readability takes priority in tests
	name             string
	config           fiber.Config
	setup            func(app *fiber.App)
	configureRequest func(req *fasthttp.Request)
	handler          func(c fiber.Ctx) error
	assertions       func(t *testing.T, resp *fasthttp.Response)
	expectedStatus   int
}

func Test_Integration_RequestID_ContextPropagationFlag(t *testing.T) {
	t.Parallel()
	tests := []struct {
		config fiber.Config
		name   string
		id     string
		// inContext is the request ID that c.Context() holds: none unless the locals are passed to it.
		inContext string
	}{
		{name: "disabled by default", id: "rid-disabled"},
		{name: "enabled", id: "rid-enabled", inContext: "rid-enabled", config: fiber.Config{PassLocalsToContext: true}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(tc.config)
			app.Use(requestid.New(requestid.Config{Generator: func() string { return tc.id }}))

			app.Get("/", func(c fiber.Ctx) error {
				require.Equal(t, tc.id, requestid.FromContext(c))
				require.Equal(t, tc.inContext, requestid.FromContext(c.Context()))
				return c.SendStatus(fiber.StatusOK)
			})

			apptest.Expect(t, app, "/", fiber.StatusOK)
		})
	}
}

func Test_Integration_App_ServerErrorHandler_MiddlewareCombinationHeaders(t *testing.T) {
	t.Parallel()
	// This integration suite exercises representative middleware stacks to ensure their
	// response headers survive after Fiber's default error handler emits a failure.

	const (
		// Origins used by the CORS stacks in this suite.
		corsHelmetOrigin    = "https://cors-and-helmet.example"
		corsRequestIDOrigin = "https://cors-and-requestid.example"
		corsCSRForigin      = "https://cors-and-csrf.example"
		corsCacheOrigin     = "https://cors-and-cache.example"
		corsSessionOrigin   = "https://cors-and-session.example"
		corsHelmetRequestID = "https://cors-helmet-requestid.example"

		csrfCookieName      = "combo-csrf"
		generatedRequestID  = "generated-combo-request-id"
		helmetLimiterMax    = 7
		helmetLimiterReset  = 60
		requestIDHeader     = "combo-request-id"
		csrfTokenValue      = "csrf-token"
		encryptedCookieName = "combo-encrypted"
		encryptedCookieVal  = "unencrypted"
		envvarAllowHeader   = fiber.MethodGet + ", " + fiber.MethodHead
		basicRealm          = "combo-basic"
		keyAuthRealm        = "combo-key"
		keyAuthErrorDesc    = "missing-key"
	)

	// Each entry wires up a different middleware stack so we can ensure response mutations
	// survive the hop through the default error handler.
	testCases := []middlewareCombinationTestCase{
		// --- CORS-focused stacks keep cross-origin metadata on error responses.
		{
			name: "cors+helmet",
			setup: func(app *fiber.App) {
				app.Use(cors.New(cors.Config{AllowOrigins: []string{corsHelmetOrigin}}))
				app.Use(helmet.New())
			},
			configureRequest: func(req *fasthttp.Request) { req.Header.Set(fiber.HeaderOrigin, corsHelmetOrigin) },
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, corsHelmetOrigin, string(resp.Header.Peek(fiber.HeaderAccessControlAllowOrigin)))
				require.Equal(t, "nosniff", string(resp.Header.Peek(fiber.HeaderXContentTypeOptions)))
				require.Equal(t, "same-origin", string(resp.Header.Peek("Cross-Origin-Opener-Policy")))
				require.Equal(t, "same-origin", string(resp.Header.Peek("Cross-Origin-Resource-Policy")))
				require.Equal(t, "require-corp", string(resp.Header.Peek("Cross-Origin-Embedder-Policy")))
			},
		},
		{
			name: "cors+requestid",
			setup: func(app *fiber.App) {
				app.Use(cors.New(cors.Config{AllowOrigins: []string{corsRequestIDOrigin}}))
				app.Use(requestid.New())
			},
			configureRequest: func(req *fasthttp.Request) {
				req.Header.Set(fiber.HeaderOrigin, corsRequestIDOrigin)
				req.Header.Set("X-Request-ID", requestIDHeader)
			},
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, corsRequestIDOrigin, string(resp.Header.Peek(fiber.HeaderAccessControlAllowOrigin)))
				require.Equal(t, requestIDHeader, string(resp.Header.Peek("X-Request-ID")))
			},
		},
		{
			name: "cors+helmet+requestid",
			setup: func(app *fiber.App) {
				app.Use(cors.New(cors.Config{AllowOrigins: []string{corsHelmetRequestID}}))
				app.Use(helmet.New())
				app.Use(requestid.New(requestid.Config{Generator: func() string { return generatedRequestID }}))
			},
			configureRequest: func(req *fasthttp.Request) { req.Header.Set(fiber.HeaderOrigin, corsHelmetRequestID) },
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, corsHelmetRequestID, string(resp.Header.Peek(fiber.HeaderAccessControlAllowOrigin)))
				require.Equal(t, generatedRequestID, string(resp.Header.Peek("X-Request-ID")))
				require.Equal(t, "nosniff", string(resp.Header.Peek(fiber.HeaderXContentTypeOptions)))
			},
		},
		{
			name: "cors+cache",
			setup: func(app *fiber.App) {
				app.Use(cors.New(cors.Config{AllowOrigins: []string{corsCacheOrigin}}))
				app.Use(cache.New())
				// Cache needs the default error handler to execute so it can emit X-Cache on failures.
				app.Use(func(c fiber.Ctx) error {
					if err := c.Next(); err != nil {
						if handlerErr := app.Config().ErrorHandler(c, err); handlerErr != nil {
							return handlerErr
						}
						c.Set(fiber.HeaderCacheControl, "no-store")
						return nil
					}
					c.Set(fiber.HeaderCacheControl, "no-store")
					return nil
				})
			},
			configureRequest: func(req *fasthttp.Request) {
				req.Header.Set(fiber.HeaderOrigin, corsCacheOrigin)
				req.Header.SetMethod(fiber.MethodGet)
			},
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, corsCacheOrigin, string(resp.Header.Peek(fiber.HeaderAccessControlAllowOrigin)))
				require.Equal(t, "unreachable", string(resp.Header.Peek("X-Cache")))
				require.Equal(t, "no-store", string(resp.Header.Peek(fiber.HeaderCacheControl)))
			},
		},
		{
			name: "cors+session",
			setup: func(app *fiber.App) {
				app.Use(cors.New(cors.Config{AllowOrigins: []string{corsSessionOrigin}, AllowCredentials: true}))
				app.Use(session.New())
				app.Use(func(c fiber.Ctx) error {
					if sm := session.FromContext(c); sm != nil {
						sm.Set("cors-session", "enabled")
					}
					return c.Next()
				})
			},
			configureRequest: func(req *fasthttp.Request) { req.Header.Set(fiber.HeaderOrigin, corsSessionOrigin) },
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, corsSessionOrigin, string(resp.Header.Peek(fiber.HeaderAccessControlAllowOrigin)))
				require.Equal(t, "true", string(resp.Header.Peek(fiber.HeaderAccessControlAllowCredentials)))
				require.Contains(t, string(resp.Header.Peek(fiber.HeaderSetCookie)), "session_id=")
			},
		},
		{
			name: "helmet+encryptcookie",
			setup: func(app *fiber.App) {
				app.Use(helmet.New())
				app.Use(encryptcookie.New(encryptcookie.Config{Key: integrationEncryptCookieKey}))
				app.Use(func(c fiber.Ctx) error {
					c.Cookie(&fiber.Cookie{Name: encryptedCookieName, Value: encryptedCookieVal})
					return c.Next()
				})
			},
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, "nosniff", string(resp.Header.Peek(fiber.HeaderXContentTypeOptions)))
				cookieHeader := string(resp.Header.Peek(fiber.HeaderSetCookie))
				require.Contains(t, cookieHeader, encryptedCookieName+"=")
				require.NotContains(t, cookieHeader, encryptedCookieVal)
			},
		},
		// --- Helmet anchored stacks validate security headers across other middleware.
		{
			name: "helmet+limiter",
			setup: func(app *fiber.App) {
				app.Use(helmet.New())
				app.Use(limiter.New(limiter.Config{
					Max:          helmetLimiterMax,
					Expiration:   time.Duration(helmetLimiterReset) * time.Second,
					KeyGenerator: func(fiber.Ctx) string { return "helmet+limiter" },
				}))
			},
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, "nosniff", string(resp.Header.Peek(fiber.HeaderXContentTypeOptions)))
				require.Equal(t, strconv.Itoa(helmetLimiterMax), string(resp.Header.Peek("X-RateLimit-Limit")))
				require.Equal(t, strconv.Itoa(helmetLimiterMax-1), string(resp.Header.Peek("X-RateLimit-Remaining")))
				require.Equal(t, strconv.Itoa(helmetLimiterReset), string(resp.Header.Peek("X-RateLimit-Reset")))
			},
		},
		{
			name: "cors+csrf",
			setup: func(app *fiber.App) {
				app.Use(cors.New(cors.Config{AllowOrigins: []string{corsCSRForigin}, AllowCredentials: true}))
				app.Use(csrf.New(csrf.Config{
					CookieName:   csrfCookieName,
					KeyGenerator: func() string { return csrfTokenValue },
				}))
			},
			configureRequest: func(req *fasthttp.Request) {
				req.Header.SetMethod(fiber.MethodGet)
				req.Header.Set(fiber.HeaderOrigin, corsCSRForigin)
			},
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, corsCSRForigin, string(resp.Header.Peek(fiber.HeaderAccessControlAllowOrigin)))
				require.Equal(t, "true", string(resp.Header.Peek(fiber.HeaderAccessControlAllowCredentials)))
				require.Contains(t, string(resp.Header.Peek(fiber.HeaderSetCookie)), csrfCookieName+"="+csrfTokenValue)
			},
		},
		{
			name: "helmet+session",
			setup: func(app *fiber.App) {
				app.Use(helmet.New())
				app.Use(session.New())
				app.Use(func(c fiber.Ctx) error {
					if sm := session.FromContext(c); sm != nil {
						sm.Set("combo-session", "enabled")
					}
					return c.Next()
				})
			},
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, "nosniff", string(resp.Header.Peek(fiber.HeaderXContentTypeOptions)))
				require.Contains(t, string(resp.Header.Peek(fiber.HeaderSetCookie)), "session_id=")
			},
		},
		{
			name: "helmet+csrf",
			setup: func(app *fiber.App) {
				app.Use(helmet.New())
				app.Use(csrf.New(csrf.Config{
					CookieName:   csrfCookieName,
					KeyGenerator: func() string { return csrfTokenValue },
				}))
			},
			configureRequest: func(req *fasthttp.Request) { req.Header.SetMethod(fiber.MethodGet) },
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, "nosniff", string(resp.Header.Peek(fiber.HeaderXContentTypeOptions)))
				require.Contains(t, string(resp.Header.Peek(fiber.HeaderSetCookie)), csrfCookieName+"="+csrfTokenValue)
			},
		},
		{
			name: "helmet+envvar",
			setup: func(app *fiber.App) {
				app.Use(helmet.New())
				app.Use(envvar.New(envvar.Config{ExportVars: map[string]string{"COMBO_ENV": "configured"}}))
			},
			expectedStatus: fiber.StatusMethodNotAllowed,
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, "nosniff", string(resp.Header.Peek(fiber.HeaderXContentTypeOptions)))
				require.Equal(t, envvarAllowHeader, string(resp.Header.Peek(fiber.HeaderAllow)))
			},
		},
		{
			name: "helmet+basicauth",
			setup: func(app *fiber.App) {
				app.Use(helmet.New())
				app.Use(basicauth.New(basicauth.Config{
					Realm: basicRealm,
					Unauthorized: func(c fiber.Ctx) error {
						c.Set(fiber.HeaderWWWAuthenticate, "Basic realm=\""+basicRealm+"\", charset=\"UTF-8\"")
						c.Set(fiber.HeaderCacheControl, "no-store")
						c.Set(fiber.HeaderVary, fiber.HeaderAuthorization)
						c.Status(fiber.StatusUnauthorized)
						return fiber.ErrUnauthorized
					},
				}))
			},
			expectedStatus: fiber.StatusUnauthorized,
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, "nosniff", string(resp.Header.Peek(fiber.HeaderXContentTypeOptions)))
				require.Equal(t, "Basic realm=\""+basicRealm+"\", charset=\"UTF-8\"", string(resp.Header.Peek(fiber.HeaderWWWAuthenticate)))
				require.Equal(t, "no-store", string(resp.Header.Peek(fiber.HeaderCacheControl)))
				require.Equal(t, fiber.HeaderAuthorization, string(resp.Header.Peek(fiber.HeaderVary)))
			},
		},
		{
			name: "helmet+keyauth",
			setup: func(app *fiber.App) {
				app.Use(helmet.New())
				app.Use(keyauth.New(keyauth.Config{
					Realm:            keyAuthRealm,
					Error:            keyauth.ErrorInvalidToken,
					ErrorDescription: keyAuthErrorDesc,
					Validator:        func(fiber.Ctx, string) (bool, error) { return false, nil },
					ErrorHandler: func(c fiber.Ctx, _ error) error {
						c.Status(fiber.StatusUnauthorized)
						return fiber.ErrUnauthorized
					},
				}))
			},
			configureRequest: func(req *fasthttp.Request) { req.Header.Set(fiber.HeaderAuthorization, "Bearer wrong") },
			expectedStatus:   fiber.StatusUnauthorized,
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, "nosniff", string(resp.Header.Peek(fiber.HeaderXContentTypeOptions)))
				authenticate := string(resp.Header.Peek(fiber.HeaderWWWAuthenticate))
				require.Contains(t, authenticate, "Bearer realm=\""+keyAuthRealm+"\"")
				require.Contains(t, authenticate, "error=\""+keyauth.ErrorInvalidToken+"\"")
				require.Contains(t, authenticate, "error_description=\""+keyAuthErrorDesc+"\"")
			},
		},
		{
			name: "helmet+compress",
			setup: func(app *fiber.App) {
				app.Use(helmet.New())
				app.Use(compress.New())
				app.Use(func(c fiber.Ctx) error {
					if err := c.Next(); err != nil {
						if handlerErr := app.Config().ErrorHandler(c, err); handlerErr != nil {
							return handlerErr
						}
						// Inflate the error body so the compress middleware has something to work with.
						if body := c.Response().Body(); len(body) > 0 {
							c.Response().SetBodyString(strings.Repeat(string(body), 32))
						}
					}
					return nil
				})
			},
			configureRequest: func(req *fasthttp.Request) { req.Header.Set(fiber.HeaderAcceptEncoding, "gzip") },
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, "nosniff", string(resp.Header.Peek(fiber.HeaderXContentTypeOptions)))
				require.Equal(t, "gzip", string(resp.Header.Peek(fiber.HeaderContentEncoding)))
				require.Equal(t, fiber.HeaderAcceptEncoding, string(resp.Header.Peek(fiber.HeaderVary)))
			},
		},
		{
			name: "helmet+recover",
			setup: func(app *fiber.App) {
				app.Use(helmet.New())
				app.Use(recover.New())
			},
			handler: func(fiber.Ctx) error { panic("panic for recover middleware") },
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, "nosniff", string(resp.Header.Peek(fiber.HeaderXContentTypeOptions)))
				// Recover writes a plain-text body; ensure we still return content to clients while
				// keeping Helmet's security headers intact.
				require.Contains(t, string(resp.Body()), "panic for recover middleware")
			},
		},
		// --- Requests refused for their size never reach a route, and keep what the middleware set.
		{
			name:   "body limit+cors",
			config: fiber.Config{BodyLimit: 16},
			setup: func(app *fiber.App) {
				app.Use(cors.New(cors.Config{
					AllowOrigins:     []string{"https://example.com"},
					AllowCredentials: true,
					ExposeHeaders:    []string{"X-Request-ID"},
				}))
			},
			expectedStatus: fiber.StatusRequestEntityTooLarge,
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, "https://example.com", string(resp.Header.Peek(fiber.HeaderAccessControlAllowOrigin)))
				require.Equal(t, "true", string(resp.Header.Peek(fiber.HeaderAccessControlAllowCredentials)))
				require.Equal(t, "X-Request-ID", string(resp.Header.Peek(fiber.HeaderAccessControlExposeHeaders)))
				require.Equal(t, "Origin", string(resp.Header.Peek(fiber.HeaderVary)))
			},
		},
		{
			name:           "body limit+helmet",
			config:         fiber.Config{BodyLimit: 16},
			setup:          func(app *fiber.App) { app.Use(helmet.New()) },
			expectedStatus: fiber.StatusRequestEntityTooLarge,
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, "nosniff", string(resp.Header.Peek(fiber.HeaderXContentTypeOptions)))
				require.Equal(t, "same-origin", string(resp.Header.Peek("Cross-Origin-Opener-Policy")))
				require.Equal(t, "same-origin", string(resp.Header.Peek("Cross-Origin-Resource-Policy")))
				require.Equal(t, "require-corp", string(resp.Header.Peek("Cross-Origin-Embedder-Policy")))
			},
		},
		{
			name:             "body limit+requestid",
			config:           fiber.Config{BodyLimit: 16},
			setup:            func(app *fiber.App) { app.Use(requestid.New()) },
			configureRequest: func(req *fasthttp.Request) { req.Header.Set("X-Request-ID", "integration-request-id") },
			expectedStatus:   fiber.StatusRequestEntityTooLarge,
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, "integration-request-id", string(resp.Header.Peek("X-Request-ID")))
			},
		},
		{
			name:   "body limit+group middleware chain",
			config: fiber.Config{BodyLimit: 16},
			setup: func(app *fiber.App) {
				app.Use(helmet.New())

				api := app.Group("/api")
				api.Use(requestid.New())
				api.Use(func(c fiber.Ctx) error {
					c.Set("X-Group-Middleware", "active")
					return c.Next()
				})
				api.Post("/resource", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
			},
			configureRequest: func(req *fasthttp.Request) { req.SetRequestURI("http://example.com/api/resource") },
			expectedStatus:   fiber.StatusRequestEntityTooLarge,
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, "nosniff", string(resp.Header.Peek(fiber.HeaderXContentTypeOptions)))
				require.NotEmpty(t, resp.Header.Peek("X-Request-ID"))
				require.Equal(t, "active", string(resp.Header.Peek("X-Group-Middleware")))
			},
		},
		{
			name:   "body limit+headers from subsequent middleware",
			config: fiber.Config{BodyLimit: 8},
			setup: func(app *fiber.App) {
				app.Use(func(c fiber.Ctx) error {
					c.Set("X-Custom-Middleware", "ran")
					return c.Next()
				})
				app.Use(cors.New())
			},
			expectedStatus: fiber.StatusRequestEntityTooLarge,
			assertions: func(t *testing.T, resp *fasthttp.Response) {
				t.Helper()
				require.Equal(t, "ran", string(resp.Header.Peek("X-Custom-Middleware")))
				require.Equal(t, "*", string(resp.Header.Peek(fiber.HeaderAccessControlAllowOrigin)))
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(tc.config)
			tc.setup(app)
			// Every stack shares the same route that always hits the default error handler so we
			// can verify which headers survive the error response. A few cases override the
			// handler to exercise panic recovery or other routes that still flow through the
			// default error path.
			handler := tc.handler
			if handler == nil {
				handler = func(fiber.Ctx) error {
					return fiber.NewError(fiber.StatusInternalServerError, "middleware combination failure")
				}
			}
			app.All("/", handler)

			resp := performOversizedRequest(t, app, tc.configureRequest)
			require.Equal(t, cmp.Or(tc.expectedStatus, fiber.StatusInternalServerError), resp.StatusCode())
			tc.assertions(t, resp)
		})
	}
}

// Answering a refused request leaves the user values alone of the RequestCtx a flushed net/http handler of the replay
// still holds.
func Test_Integration_App_ServerErrorHandler_LeavesUserValuesAlone(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{BodyLimit: 8})
	answered, marked := make(chan struct{}), make(chan bool, 1)
	// The handler's request context is not the RequestCtx: the middleware in front hands it over, before the
	// handler's goroutine starts.
	var held *fasthttp.RequestCtx
	app.Use(func(c fiber.Ctx) error {
		held = c.RequestCtx()
		return c.Next()
	})
	app.Use(adaptor.HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = http.NewResponseController(w).Flush() //nolint:errcheck // tells if the answer was dropped by now
		<-answered
		marked <- errorreplay.Active(held)
	}))

	var resp *fasthttp.Response
	func() {
		defer close(answered) // also when the request fails: the server waits for the handler
		resp = performOversizedRequest(t, app, nil)
	}()
	require.Equal(t, fiber.StatusRequestEntityTooLarge, resp.StatusCode())
	require.True(t, apptest.Recv(t, marked, 10*time.Second, "the handler did not return"))
}

// closeCounter is a body stream or local that reports each Close.
type closeCounter struct {
	io.Reader
	closes chan error
}

func (c closeCounter) Close() error {
	c.closes <- nil
	return nil
}

// closeWithError is a body stream that reports each CloseWithError, the only close a streamed client response has.
type closeWithError closeCounter

func (c closeWithError) CloseWithError(err error) error {
	c.closes <- err
	return nil
}

// The stream the ErrorHandler answers a refused request with is closed once, also while a flushed net/http handler
// of the replay holds the request.
func Test_Integration_App_ServerErrorHandler_ClosesStreamOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		stream func(closes chan error) io.Reader
		name   string
	}{
		{name: "Close", stream: func(closes chan error) io.Reader {
			return closeCounter{Reader: strings.NewReader("refused"), closes: closes}
		}},
		{name: "CloseWithError", stream: func(closes chan error) io.Reader {
			return closeWithError{Reader: strings.NewReader("refused"), closes: closes}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			closes := make(chan error, 2)
			app := fiber.New(fiber.Config{BodyLimit: 8, ErrorHandler: func(c fiber.Ctx, _ error) error {
				return c.Status(fiber.StatusRequestEntityTooLarge).SendStream(tc.stream(closes))
			}})
			reset := closeCounter{closes: make(chan error, 1)}
			app.Use(func(c fiber.Ctx) error {
				c.Locals("reset", reset)
				return c.Next()
			}, adaptor.HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if err := http.NewResponseController(w).Flush(); err != nil {
					return
				}
			}))

			resp := performOversizedRequest(t, app, nil)
			require.Equal(t, "refused", string(resp.Body()))
			require.NoError(t, apptest.Recv(t, reset.closes, 10*time.Second, "the request was not reset"))
			require.Len(t, closes, 1)
		})
	}
}

// The stream of a refused request's answer is closed with the error its write failed with.
func Test_Integration_App_ServerErrorHandler_StreamCloseError(t *testing.T) {
	t.Parallel()
	closes := make(chan error, 2)
	app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, _ error) error {
		return c.SendStream(closeWithError{Reader: strings.NewReader("refused"), closes: closes})
	}})
	fctx := &fasthttp.RequestCtx{}
	fctx.Request.Header.SetMethod(fiber.MethodPost)
	app.Server().ErrorHandler(fctx, fasthttp.ErrBodyTooLarge)

	conn, peer := net.Pipe()
	require.NoError(t, peer.Close())
	fctx.Response.ImmediateHeaderFlush = true
	require.ErrorIs(t, fctx.Response.Write(bufio.NewWriter(conn)), io.ErrClosedPipe)
	require.Len(t, closes, 1)
	require.ErrorIs(t, <-closes, io.ErrClosedPipe)
}

// The trailers an adapted net/http handler in the ErrorHandler sets at the end of its stream reach the client, and only
// those: a value the field had before goes out in the header, as from net/http's server.
func Test_Integration_App_ServerErrorHandler_StreamTrailers(t *testing.T) {
	t.Parallel()
	answer := adaptor.HTTPHandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Trailer", "X-Sum")
		w.Header().Set("X-Sum", "0")
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		if _, err := w.Write([]byte("refused")); err != nil {
			return
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			return
		}
		w.Header().Set("X-Sum", "7")
	})
	app := fiber.New(fiber.Config{BodyLimit: 8, ErrorHandler: func(c fiber.Ctx, _ error) error { return answer(c) }})
	app.Use(func(c fiber.Ctx) error { return c.Next() })

	resp := performOversizedRequest(t, app, nil)
	require.Equal(t, "refused", string(resp.Body()))
	require.Equal(t, "0", string(resp.Header.Peek("X-Sum")))
	require.Equal(t, [][]byte{[]byte("7")}, resp.Header.PeekAllTrailer("X-Sum"))
}

func Test_Integration_App_ServerErrorHandler_CustomMultipartBodyLimit(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{
		BodyLimit: 128,
		ErrorHandler: func(c fiber.Ctx, err error) error {
			code := fiber.StatusInternalServerError
			var fiberErr *fiber.Error
			if errors.As(err, &fiberErr) && fiberErr != nil {
				code = fiberErr.Code
			}
			return c.Status(code).JSON(fiber.Map{"code": code, "message": err.Error()})
		},
	})
	app.Post("/", func(c fiber.Ctx) error { return c.SendString("ok") })

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	fileWriter, err := writer.CreateFormFile("file", "large.txt")
	require.NoError(t, err)
	_, err = fileWriter.Write(bytes.Repeat([]byte{'a'}, 256))
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	resp := performOversizedRequest(t, app, func(req *fasthttp.Request) {
		req.Header.Set(fiber.HeaderContentType, writer.FormDataContentType())
		req.SetBody(body.Bytes())
	})

	require.Equal(t, fiber.StatusRequestEntityTooLarge, resp.StatusCode())
	require.Contains(t, string(resp.Header.ContentType()), fiber.MIMEApplicationJSON)
	require.JSONEq(t, `{"code":413,"message":"Request Entity Too Large"}`, string(resp.Body()))
}

func Test_Integration_App_ServerErrorHandler_WithCustomCtx(t *testing.T) {
	t.Parallel()
	app := fiber.NewWithCustomCtx(newIntegrationCustomCtx, fiber.Config{BodyLimit: 16})
	app.Use(func(c fiber.Ctx) error {
		customCtx, ok := c.(*integrationCustomCtx)
		require.True(t, ok)
		customCtx.Set("X-Custom-Ctx", "true")
		return c.Next()
	})
	app.Use(cors.New(cors.Config{AllowOrigins: []string{"https://example.org"}}))
	app.Post("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

	resp := performOversizedRequest(t, app, func(req *fasthttp.Request) {
		req.Header.Set(fiber.HeaderOrigin, "https://example.org")
	})

	require.Equal(t, fiber.StatusRequestEntityTooLarge, resp.StatusCode())
	require.Equal(t, "true", string(resp.Header.Peek("X-Custom-Ctx")))
	require.Equal(t, "https://example.org", string(resp.Header.Peek(fiber.HeaderAccessControlAllowOrigin)))
}

// integrationDomainGet requests path from app as host, requires the status and returns the response.
// A handler can call another on the request by itself, such as the one of a nested app, as docs/extra/faq.md does to serve
// several hosts. If that one times out it goes on using the request, and the middleware in front learns of it as from a
// timeout.New of its own app: the context is abandoned, and Next returns the status of the timeout response.
func Test_Integration_TimeoutBehindAHandler(t *testing.T) {
	t.Parallel()
	const limit = 20 * time.Millisecond
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	nested := fiber.New()
	nested.Get("/", timeout.New(func(fiber.Ctx) error { <-release; return nil }, timeout.Config{Timeout: limit}))
	call := func(h fasthttp.RequestHandler) fiber.Handler {
		return func(c fiber.Ctx) error { h(c.RequestCtx()); return nil }
	}
	next := func(c fiber.Ctx) error { return c.Next() }

	type outcome struct {
		err       error
		abandoned bool
	}
	for name, tc := range map[string]struct {
		register func(app *fiber.App, front fiber.Handler)
		status   int
		returned int // the status of the error that c.Next() returns, if it is not status
	}{
		"nested app": {status: fiber.StatusServiceUnavailable, register: func(app *fiber.App, front fiber.Handler) {
			app.Use(front)
			app.Use(call(nested.Handler()))
		}},
		"nested app on the same route": {status: fiber.StatusServiceUnavailable, register: func(app *fiber.App, front fiber.Handler) {
			app.Use(front, call(nested.Handler()))
		}},
		"nested app and an error of the handler": {status: fiber.StatusServiceUnavailable, returned: fiber.StatusTeapot, register: func(app *fiber.App, front fiber.Handler) {
			app.Use(front, func(c fiber.Ctx) error { nested.Handler()(c.RequestCtx()); return fiber.ErrTeapot })
		}},
		"nested app in a nested app": {status: fiber.StatusServiceUnavailable, register: func(app *fiber.App, front fiber.Handler) {
			middle := fiber.New()
			middle.Use(call(nested.Handler()))
			app.Use(front, call(middle.Handler()))
		}},
		"nested app behind a timeout": {status: fiber.StatusServiceUnavailable, register: func(app *fiber.App, front fiber.Handler) {
			app.Use(timeout.New(next, timeout.Config{Timeout: time.Hour}), front)
			app.Use(call(nested.Handler()))
		}},
		"fasthttp handler of a nested app": {status: fiber.StatusRequestTimeout, register: func(app *fiber.App, front fiber.Handler) {
			slow := fiber.New()
			slow.Get("/", fasthttp.TimeoutHandler(func(*fasthttp.RequestCtx) { <-release }, limit, "slow"))
			app.Use(front, call(slow.Handler()))
		}},
	} {
		for kind, newApp := range map[string]func(config ...fiber.Config) *fiber.App{
			"default": fiber.New,
			"custom": func(config ...fiber.Config) *fiber.App {
				return fiber.NewWithCustomCtx(newIntegrationCustomCtx, config...)
			},
		} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				t.Parallel()
				seen := make(chan outcome, 1)
				app := newApp()
				tc.register(app, func(c fiber.Ctx) error {
					err := c.Next()
					seen <- outcome{err: err, abandoned: c.IsAbandoned()}
					return nil // as a middleware that answers the error would
				})
				apptest.Expect(t, app, "/", tc.status)
				got := apptest.Recv(t, seen, 5*time.Second)
				require.True(t, got.abandoned)
				var fiberErr *fiber.Error
				require.ErrorAs(t, got.err, &fiberErr)
				require.Equal(t, cmp.Or(tc.returned, tc.status), fiberErr.Code)
			})
		}
	}
}

// A fasthttp.TimeoutHandler around an app answers on a goroutine of its own while the app goes on, so the app does not ask
// the RequestCtx whether a handler timed out: under -race, that is a race with the answer.
func Test_Integration_AppBehindTimeoutHandler(t *testing.T) {
	t.Parallel()
	served := make(chan error, 1)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		served <- err
		return err
	})
	// Nothing the test does releases the handler: that would order the two for the race detector.
	app.Get("/", func(fiber.Ctx) error { time.Sleep(200 * time.Millisecond); return nil })
	app.Server().Handler = fasthttp.TimeoutHandler(app.Handler(), 10*time.Millisecond, "slow")

	apptest.Expect(t, app, "/", fiber.StatusRequestTimeout)
	require.NoError(t, apptest.Recv(t, served, 5*time.Second))
}

func integrationDomainGet(t *testing.T, app *fiber.App, host, path string, status int) *http.Response {
	t.Helper()

	return apptest.Expect(t, app, apptest.Req(http.MethodGet, path, apptest.WithHost(host)), status)
}

// integrationDomainBody is integrationDomainGet for a 200 whose body is body.
func integrationDomainBody(t *testing.T, app *fiber.App, host, path, body string) *http.Response {
	t.Helper()

	return apptest.ExpectBody(t, app, apptest.Req(http.MethodGet, path, apptest.WithHost(host)), fiber.StatusOK, body)
}

func Test_Integration_Domain_WithMiddleware(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(helmet.New())
	app.Use(requestid.New())
	app.Domain("api.example.com").Get("/users", func(c fiber.Ctx) error { return c.SendString("api users") })
	app.Get("/users", func(c fiber.Ctx) error { return c.SendString("default users") })

	resp := integrationDomainBody(t, app, "api.example.com", "/users", "api users")
	require.NotEmpty(t, resp.Header.Get("X-Request-ID"))
	require.Equal(t, "nosniff", resp.Header.Get(fiber.HeaderXContentTypeOptions))

	integrationDomainBody(t, app, "www.example.com", "/users", "default users")
}

func Test_Integration_Domain_WithCORS(t *testing.T) {
	t.Parallel()
	const apiOrigin = "https://api.example.com"

	app := fiber.New()
	app.Use(cors.New(cors.Config{AllowOrigins: []string{apiOrigin}, AllowCredentials: true}))

	app.Domain("api.example.com").Get("/data", func(c fiber.Ctx) error { return c.JSON(fiber.Map{"source": "api"}) })

	req := apptest.Req(http.MethodGet, "/data", apptest.WithHost("api.example.com"), apptest.WithHeader(fiber.HeaderOrigin, apiOrigin))
	resp := apptest.Expect(t, app, req, fiber.StatusOK)
	require.Equal(t, apiOrigin, resp.Header.Get(fiber.HeaderAccessControlAllowOrigin))
	require.Equal(t, "true", resp.Header.Get(fiber.HeaderAccessControlAllowCredentials))
}

func Test_Integration_Domain_WithGroup(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(helmet.New())
	apiDomain := app.Domain("api.example.com")
	apiDomain.Use(requestid.New(requestid.Config{Generator: func() string { return "domain-request-id" }}))
	apiDomain.Group("/v1").Get("/posts", func(c fiber.Ctx) error { return c.SendString("v1 posts") })
	apiDomain.Group("/v2").Get("/posts", func(c fiber.Ctx) error { return c.SendString("v2 posts") })

	resp := integrationDomainBody(t, app, "api.example.com", "/v1/posts", "v1 posts")
	require.Equal(t, "domain-request-id", resp.Header.Get("X-Request-ID"))
	require.Equal(t, "nosniff", resp.Header.Get(fiber.HeaderXContentTypeOptions))

	integrationDomainBody(t, app, "api.example.com", "/v2/posts", "v2 posts")
}

func Test_Integration_Domain_WithSubAppMount(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(helmet.New())
	subApp := fiber.New()
	subApp.Use(requestid.New())
	subApp.Get("/users", func(c fiber.Ctx) error { return c.JSON(fiber.Map{"users": []string{"alice", "bob"}}) })
	subApp.Get("/posts", func(c fiber.Ctx) error { return c.JSON(fiber.Map{"posts": []string{"post1", "post2"}}) })
	app.Domain("api.example.com").Use("/api", subApp)
	app.Get("/api/users", func(c fiber.Ctx) error { return c.SendString("default users") })

	resp := integrationDomainGet(t, app, "api.example.com", "/api/users", fiber.StatusOK)
	require.Contains(t, apptest.Body(t, resp), "alice")
	require.NotEmpty(t, resp.Header.Get("X-Request-ID"))
	require.Equal(t, "nosniff", resp.Header.Get(fiber.HeaderXContentTypeOptions))

	integrationDomainBody(t, app, "www.example.com", "/api/users", "default users")
}

func Test_Integration_Domain_WithParams(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(requestid.New())
	app.Domain(":tenant.app.example.com").Get("/dashboard", func(c fiber.Ctx) error {
		tenant := fiber.DomainParam(c, "tenant")
		return c.JSON(fiber.Map{"tenant": tenant, "page": "dashboard", "requestID": c.Get("X-Request-ID")})
	})

	resp := integrationDomainGet(t, app, "acme.app.example.com", "/dashboard", fiber.StatusOK)
	body := apptest.Body(t, resp)
	require.Contains(t, body, "acme")
	require.Contains(t, body, "dashboard")
	require.NotEmpty(t, resp.Header.Get("X-Request-ID"))
}

func Test_Integration_Domain_MultipleDomains(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Domain("api.example.com").Get("/", func(c fiber.Ctx) error { return c.SendString("api domain") })
	app.Domain("admin.example.com").Get("/", func(c fiber.Ctx) error { return c.SendString("admin domain") })
	app.Domain("app.example.com").Get("/", func(c fiber.Ctx) error { return c.SendString("app domain") })
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("default domain") })

	tests := []struct {
		host     string
		expected string
	}{
		{"api.example.com", "api domain"},
		{"admin.example.com", "admin domain"},
		{"app.example.com", "app domain"},
		{"www.example.com", "default domain"},
		{"unknown.example.com", "default domain"},
	}

	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			t.Parallel()
			integrationDomainBody(t, app, tt.host, "/", tt.expected)
		})
	}
}

func Test_Integration_Domain_WithSession(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(session.New())
	app.Domain("api.example.com").Get("/session", func(c fiber.Ctx) error {
		sess := session.FromContext(c)
		if sess == nil {
			return c.Status(fiber.StatusInternalServerError).SendString("no session")
		}
		sess.Set("domain", "api")
		return c.SendString("session set")
	})

	resp := integrationDomainGet(t, app, "api.example.com", "/session", fiber.StatusOK)
	require.Contains(t, resp.Header.Get(fiber.HeaderSetCookie), "session_id=")
}

func Test_Integration_Domain_WithCompress(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(compress.New())
	app.Domain("api.example.com").Get("/data", func(c fiber.Ctx) error {
		// Return large enough content for compression
		return c.SendString(strings.Repeat("Hello World! ", 100))
	})

	req := apptest.Req(http.MethodGet, "/data", apptest.WithHost("api.example.com"), apptest.WithHeader(fiber.HeaderAcceptEncoding, "gzip"))
	resp := apptest.Expect(t, app, req, fiber.StatusOK)
	require.Equal(t, "gzip", resp.Header.Get(fiber.HeaderContentEncoding))
}

func Test_Integration_Domain_ErrorHandling(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{
		ErrorHandler: func(c fiber.Ctx, err error) error {
			c.Set("X-Error-Handled", "true")
			return c.Status(fiber.StatusInternalServerError).SendString("error: " + err.Error())
		},
	})
	app.Use(helmet.New())
	app.Domain("api.example.com").Get("/error", func(_ fiber.Ctx) error {
		return fiber.NewError(fiber.StatusInternalServerError, "domain error")
	})

	resp := integrationDomainGet(t, app, "api.example.com", "/error", fiber.StatusInternalServerError)
	require.Equal(t, "true", resp.Header.Get("X-Error-Handled"))
	require.Equal(t, "nosniff", resp.Header.Get(fiber.HeaderXContentTypeOptions))
	require.Contains(t, apptest.Body(t, resp), "domain error")
}

func Test_Integration_Domain_WithLimiter(t *testing.T) {
	t.Parallel()
	const maxRequests = 3

	app := fiber.New()
	app.Use(limiter.New(limiter.Config{
		Max:          maxRequests,
		Expiration:   1 * time.Minute,
		KeyGenerator: func(_ fiber.Ctx) string { return "domain-limiter" },
	}))
	app.Domain("api.example.com").Get("/limited", func(c fiber.Ctx) error { return c.SendString("ok") })

	for range maxRequests {
		resp := integrationDomainGet(t, app, "api.example.com", "/limited", fiber.StatusOK)
		require.Equal(t, strconv.Itoa(maxRequests), resp.Header.Get("X-RateLimit-Limit"))
	}
	integrationDomainGet(t, app, "api.example.com", "/limited", fiber.StatusTooManyRequests)
}

func Test_Integration_Domain_WithCSRF(t *testing.T) {
	t.Parallel()
	const csrfCookie = "domain-csrf"

	app := fiber.New()
	app.Use(csrf.New(csrf.Config{CookieName: csrfCookie, KeyGenerator: func() string { return "test-csrf-token" }}))
	app.Domain("api.example.com").Get("/form", func(c fiber.Ctx) error { return c.SendString("form page") })

	resp := integrationDomainGet(t, app, "api.example.com", "/form", fiber.StatusOK)
	require.Contains(t, resp.Header.Get(fiber.HeaderSetCookie), csrfCookie+"=")
}

func Test_Integration_Domain_CaseInsensitiveMatching(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Domain("API.Example.COM").Get("/", func(c fiber.Ctx) error { return c.SendString("matched") })

	hosts := []string{"api.example.com", "API.EXAMPLE.COM", "Api.Example.Com", "aPi.eXaMpLe.CoM"}

	for _, host := range hosts {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			integrationDomainBody(t, app, host, "/", "matched")
		})
	}
}

func Test_Integration_Domain_ReusableSubApp(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	apiApp := fiber.New()
	apiApp.Get("/status", func(c fiber.Ctx) error { return c.SendString("ok") })

	// The same sub-app is mounted on two domains.
	app.Domain("api1.example.com").Use("/v1", apiApp)
	app.Domain("api2.example.com").Use("/v2", apiApp)

	integrationDomainBody(t, app, "api1.example.com", "/v1/status", "ok")
	integrationDomainBody(t, app, "api2.example.com", "/v2/status", "ok")
}

// answeringClient answers every request a proxy sends through it with itself.
type answeringClient string

func (a answeringClient) DoDeadline(_ *fasthttp.Request, resp *fasthttp.Response, _ time.Time) error {
	resp.SetBodyString(string(a))
	return nil
}

func (answeringClient) PendingRequests() int { return 0 }

// What a handler holds of a body stays its own until the request ends, also once another body took its place: no other
// request may be given the buffer before. No server here keeps the buffers between requests, the adaptor's whatever the
// config.
func Test_Integration_HeldBodyIsNotReused(t *testing.T) {
	t.Parallel()
	const replaced = "replaced"
	bodyOf := func(c fiber.Ctx) string { return strings.Repeat(c.Get("X-Fill"), 200) } // no shorter one is compressed
	respond := func(next fiber.Handler) fiber.Handler {
		return func(c fiber.Ctx) error {
			if err := c.SendString(bodyOf(c)); err != nil {
				return err
			}
			c.Locals("held", c.Response().Body())
			return next(c)
		}
	}
	replaceTwice := func(codings ...string) fiber.Handler {
		return func(c fiber.Ctx) error {
			c.Request().ResetBody()
			c.Request().SetBodyString(bodyOf(c))
			for _, coding := range codings {
				c.Request().Header.Set(fiber.HeaderContentEncoding, coding)
			}
			c.Locals("held", c.Body())
			c.Request().SetBodyStream(strings.NewReader(replaced), -1)
			return nil
		}
	}
	chunked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, err := io.WriteString(w, replaced)
		assert.NoError(t, err)
		assert.NoError(t, http.NewResponseController(w).Flush()) // so it declares no length
	}))
	t.Cleanup(chunked.Close)
	for name, handlers := range map[string][]any{
		"request": {func(c fiber.Ctx) error {
			c.Locals("held", c.Request().Body())
			c.Request().SetBodyStream(strings.NewReader(replaced), -1)
			return nil
		}},
		"request replaced before":               {replaceTwice()},
		"request replaced before, empty coding": {replaceTwice("")},
		"request replaced before, identity":     {replaceTwice("identity")},
		"response":                              {respond(func(c fiber.Ctx) error { return c.JSON(replaced) })},
		"compress":                              {compress.New(), respond(func(fiber.Ctx) error { return nil })},
		"etag":                                  {etag.New(), respond(func(c fiber.Ctx) error { return c.SendStream(strings.NewReader(replaced), len(replaced)) })},
		"proxy": {respond(fiber.Ctx.Next), proxy.Balancer(proxy.Config{
			Client: &fasthttp.LBClient{Clients: []fasthttp.BalancingClient{answeringClient(replaced)}},
		})},
		"proxy, chunked": {respond(fiber.Ctx.Next), proxy.Balancer(proxy.Config{
			Servers: []string{chunked.URL}, SecurityPolicy: &proxy.SecurityPolicy{AllowPrivateIPs: true}, Timeout: time.Minute,
		})},
	} {
		for _, server := range []string{"ReduceMemoryUsage", "StreamRequestBody", "chunked StreamRequestBody", "adaptor", "HTTP/2 StreamRequestBody"} {
			t.Run(name+"/"+server, func(t *testing.T) {
				t.Parallel()
				app := fiber.New(fiber.Config{ReduceMemoryUsage: true, StreamRequestBody: strings.HasSuffix(server, "StreamRequestBody")})
				request := func(fill string) *http.Request {
					req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat(fill, 200)))
					req.Header.Set("X-Fill", fill)
					req.Header.Set(fiber.HeaderAcceptEncoding, "gzip")
					if strings.HasPrefix(server, "chunked") {
						req.TransferEncoding = []string{"chunked"}
					}
					return req
				}
				app.Post("/", func(c fiber.Ctx) error {
					err := c.Next()
					if c.Get("X-Fill") != "a" {
						return err
					}
					c.RequestCtx().VisitUserValuesAll(func(_, value any) {
						if _, closes := value.(io.Closer); closes && !ctxcopy.Omits(value) {
							err = fmt.Errorf("a copy of the request would give back %T as well", value)
						}
					})
					for range 4 {
						adaptor.FiberApp(app)(httptest.NewRecorder(), request("z"))
					}
					return errors.Join(err, c.SendString(string(fiber.Locals[[]byte](c, "held"))))
				}, handlers...)
				var client *http.Client
				var target string
				if strings.HasPrefix(server, "HTTP/2") {
					target, client = apptest.ServeHTTP2(t, app, fiber.ListenConfig{HTTP2: true, DisableStartupMessage: true})
				}
				for range 20 { // under the race detector a pool drops some of the buffers it is given
					switch {
					case client != nil:
						req := request("a")
						req.RequestURI = "" // which no client sends
						var err error
						req.URL, err = req.URL.Parse(target)
						require.NoError(t, err)
						resp, err := client.Do(req)
						require.NoError(t, err)
						require.Equal(t, strings.Repeat("a", 200), apptest.Body(t, resp))
					case server == "adaptor":
						w := httptest.NewRecorder()
						adaptor.FiberApp(app)(w, request("a"))
						require.Equal(t, strings.Repeat("a", 200), w.Body.String())
					default:
						apptest.ExpectBody(t, app, request("a"), fiber.StatusOK, strings.Repeat("a", 200))
					}
				}
			})
		}
	}
}

// A handler that timeout.New has given up on runs beside the middleware in front, which may read the Locals. Whatever
// another middleware behind the timeout replaces the body with or notes in them, before the deadline or after it, the two do
// not race.
func Test_Integration_ReplacedBodyBehindTimeout(t *testing.T) {
	t.Parallel()
	body := strings.Repeat("a", 1000)
	for name, handlers := range map[string][]any{
		"compress":       {compress.New(), func(c fiber.Ctx) error { return c.SendString(body) }},
		"compress, file": {compress.New(), func(c fiber.Ctx) error { return c.SendFile("app_integration_test.go") }},
		"etag":           {etag.New(), func(c fiber.Ctx) error { return c.SendStream(strings.NewReader(body), len(body)) }},
		"proxy": {proxy.Balancer(proxy.Config{
			Client: &fasthttp.LBClient{Clients: []fasthttp.BalancingClient{answeringClient(body)}},
		})},
		"encryptcookie": {
			encryptcookie.New(encryptcookie.Config{Key: encryptcookie.GenerateKey(32)}),
			func(c fiber.Ctx) error { c.Cookie(&fiber.Cookie{Name: "a", Value: "b"}); return nil },
		},
		"End": {func(c fiber.Ctx) error { return errors.Join(c.SendStream(strings.NewReader(body), len(body)), c.End()) }},
	} {
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/late=%t", name, late), func(t *testing.T) {
				t.Parallel()
				answered, done := make(chan struct{}), make(chan struct{})
				app := fiber.New()
				app.Use(func(c fiber.Ctx) error {
					err := c.Next()
					c.Locals("read")
					return err
				})
				app.Get("/", timeout.New(func(c fiber.Ctx) error {
					defer close(done)
					if late {
						// Slept, as a signal from in front would put the two in an order for the race detector.
						<-c.Context().Done()
						time.Sleep(20 * time.Millisecond)
					}
					err := c.Next()
					<-answered
					return err
				}, timeout.Config{Timeout: 20 * time.Millisecond}), handlers...)
				req := apptest.Req(http.MethodGet, "/", apptest.WithHeader(fiber.HeaderAcceptEncoding, "gzip"))
				status := fiber.StatusServiceUnavailable
				if name == "End" && !late {
					status = fiber.StatusOK
				}
				apptest.Expect(t, app, req, status)
				close(answered)
				apptest.Recv(t, done, 10*time.Second)
			})
		}
	}
}

// Test_Integration_EndBehindTimeout pins that the client of a handler that ends its response itself gets either that one or the
// timeout response, whichever comes first, and that the middleware in front goes by it. A stream that is being sent as the time is
// over breaks off.
func Test_Integration_EndBehindTimeout(t *testing.T) {
	t.Parallel()
	// emptyLate is a body that ends after the timeout.
	emptyLate := func(answered <-chan struct{}) io.Reader {
		body, w := io.Pipe()
		go func() { <-answered; assert.NoError(t, w.Close()) }()
		return body
	}
	for name, tc := range map[string]struct {
		handler func(c fiber.Ctx, answered <-chan struct{}) error // returns what c.End has
		err     error                                             // that errors.Is finds in it
		body    string
		judged  int
		isCut   bool
	}{
		"in time": {judged: fiber.StatusOK, body: "ended", handler: func(c fiber.Ctx, answered <-chan struct{}) error {
			err := errors.Join(c.SendString("ended"), c.End())
			<-answered
			return err
		}},
		"for longer than the timeout": {judged: fiber.StatusTeapot, body: "en", isCut: true, err: net.ErrClosed, handler: func(c fiber.Ctx, answered <-chan struct{}) error {
			return errors.Join(c.SendStream(io.MultiReader(strings.NewReader("en"), emptyLate(answered), strings.NewReader("ded"))), c.End())
		}},
		"without having sent anything": {judged: fiber.StatusTeapot, body: "too slow", err: net.ErrClosed, handler: func(c fiber.Ctx, answered <-chan struct{}) error {
			return errors.Join(c.SendStream(io.MultiReader(emptyLate(answered), strings.NewReader("ended"))), c.End())
		}},
		"while a cookie is encrypted": {judged: fiber.StatusTeapot, body: "too slow", err: net.ErrClosed, handler: func(c fiber.Ctx, _ <-chan struct{}) error {
			c.Cookie(&fiber.Cookie{Name: "a", Value: "b"})
			return errors.Join(c.SendString("ended"), c.End())
		}},
		"too late": {judged: fiber.StatusTeapot, body: "too slow", err: net.ErrClosed, handler: func(c fiber.Ctx, answered <-chan struct{}) error {
			<-answered
			return errors.Join(c.SendString("ended"), c.End())
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			judged, answered, ended := make(chan int, 1), make(chan struct{}), make(chan error, 1)
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				judged <- internalanswer.Of(c.IsAbandoned(), c.RequestCtx()).Response().StatusCode()
				close(answered)
				if got := <-ended; !errors.Is(got, tc.err) {
					t.Errorf("c.End returned %v", got)
				}
				return err
			}, encryptcookie.New(encryptcookie.Config{
				Key: integrationEncryptCookieKey, Encryptor: func(_, value, _ string) (string, error) { <-answered; return value, nil },
			}))
			app.Get("/", timeout.New(func(c fiber.Ctx) error {
				ended <- tc.handler(c, answered)
				return nil
			}, timeout.Config{Timeout: 200 * time.Millisecond, OnTimeout: func(fiber.Ctx) error { return fiber.NewError(fiber.StatusTeapot, "too slow") }}))

			conn := apptest.Dial(t, apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true}))
			require.NoError(t, apptest.Req(fiber.MethodGet, "/").Write(conn))
			reader := bufio.NewReader(conn)
			resp, err := http.ReadResponse(reader, nil)
			require.NoError(t, err)
			// conventions:ignore body-read: that it breaks off is part of the answer
			body, err := io.ReadAll(resp.Body)
			require.Equal(t, tc.body, string(body))
			require.Equal(t, tc.isCut, errors.Is(err, io.ErrUnexpectedEOF))
			require.Equal(t, tc.judged, apptest.Recv(t, judged, 5*time.Second))
			rest, err := io.ReadAll(reader)
			require.NoError(t, err)
			require.Empty(t, rest)
		})
	}
}

// The server has read the start of a streamed upload into the request's buffer, and the stream reads it from there. A
// body that takes the place of the upload must not be written over what is still to be read.
func Test_Integration_ReplacedUploadIsReadToItsEnd(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{ReduceMemoryUsage: true, StreamRequestBody: true})
	app.Post("/", func(c fiber.Ctx) error {
		c.Request().SetBodyStream(io.MultiReader(strings.NewReader("in front of "), c.Request().BodyStream()), -1)
		return c.Send(c.Request().Body())
	})
	upload := strings.Repeat("the upload ", 1000)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(upload))
	apptest.ExpectBody(t, app, req, fiber.StatusOK, "in front of "+upload)
}

// A handler can call another app on its request, and read the upload once that app has returned.
func Test_Integration_UploadReadAfterInnerApp(t *testing.T) {
	t.Parallel()
	inner := fiber.New()
	inner.Post("/", func(c fiber.Ctx) error {
		_, err := io.CopyN(io.Discard, c.BodyStream(), 1)
		return err //nolint:wrapcheck // the test needs none
	})
	app := fiber.New(fiber.Config{StreamRequestBody: true})
	app.Post("/", func(c fiber.Ctx) error {
		upload := c.BodyStream()
		inner.Handler()(c.RequestCtx())
		rest, err := io.ReadAll(upload)
		if err != nil {
			return err //nolint:wrapcheck // the test needs none
		}
		return c.Send(rest)
	})
	req := apptest.Req(fiber.MethodPost, "/")
	req.Body, req.ContentLength = io.NopCloser(strings.NewReader("hello")), -1
	apptest.ExpectBody(t, app, req, fiber.StatusOK, "ello")
}

// The handler of an sse stream runs once those in front have returned, those of an app that called its app on the
// RequestCtx among them. A parameter that one of them left in a local stays as it was.
func Test_Integration_SSEBehindAHandler_KeepsParamsInLocals(t *testing.T) {
	t.Parallel()
	release, read := make(chan struct{}), make(chan any, 1)
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	nested := fiber.New()
	nested.Get("/stream/:id", sse.New(sse.Config{Handler: func(c fiber.Ctx, _ *sse.Stream) error {
		<-release
		read <- c.Locals("id")
		return nil
	}}))
	app := fiber.New()
	app.Get("/other/:id", func(c fiber.Ctx) error { return c.SendString(c.Params("id")) })
	app.Use("/stream/:id", func(c fiber.Ctx) error { c.Locals("id", c.Params("id")); return c.Next() })
	app.Use(func(c fiber.Ctx) error { nested.Handler()(c.RequestCtx()); return nil })
	ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})

	send := func(conn net.Conn, target, until string) {
		_, err := io.WriteString(conn, "GET "+target+" HTTP/1.1\r\nHost: example.com\r\n\r\n")
		require.NoError(t, err)
		for got := ""; !strings.Contains(got, until); {
			buf := make([]byte, 512)
			n, err := conn.Read(buf)
			require.NoError(t, err, got)
			got += string(buf[:n])
		}
	}
	send(apptest.Dial(t, ln), "/stream/first", ":")
	others := apptest.Dial(t, ln)
	for range 50 { // they take the contexts of the app from its pool
		send(others, "/other/second", "second")
	}
	finish()
	require.Equal(t, "first", apptest.Recv(t, read, 5*time.Second))
}

// A comma separates the values of X-Forwarded-Host but may be part of a host, so a name a proxy copies into both fields is
// one host to c.Host() and another to what reads the Host field.
func Test_Integration_HostWithComma(t *testing.T) {
	t.Parallel()
	const name = "shop.example,.other.example"
	trusted := fiber.Config{TrustProxy: true, TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}}}
	for _, tc := range []struct {
		config    fiber.Config
		name      string
		host      string
		forwarded string
		status    int
		limit     bool // the body is over the limit
	}{
		{name: "copied by a trusted proxy", config: trusted, host: name, forwarded: name, status: fiber.StatusBadRequest},
		{name: "in front of a port", config: trusted, host: name + ":80", forwarded: name, status: fiber.StatusBadRequest},
		{name: "on a request over the limit", config: trusted, host: name, forwarded: name, limit: true, status: fiber.StatusRequestEntityTooLarge},
		{name: "a chain of proxies", config: trusted, host: "shop.example", forwarded: "shop.example, other.example", status: fiber.StatusOK},
		{name: "no forwarded host", config: trusted, host: name, status: fiber.StatusForbidden},
		{name: "an empty forwarded host", config: trusted, host: name, forwarded: " , ", status: fiber.StatusForbidden},
		{name: "no trusted proxy", host: name, forwarded: name, status: fiber.StatusForbidden},
	} {
		for kind, newApp := range map[string]func(fiber.Config) *fiber.App{
			"default": func(cfg fiber.Config) *fiber.App { return fiber.New(cfg) },
			"custom":  func(cfg fiber.Config) *fiber.App { return fiber.NewWithCustomCtx(newIntegrationCustomCtx, cfg) },
		} {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				t.Parallel()
				config := tc.config
				config.BodyLimit = 8
				app := newApp(config)
				served := ""
				app.Use(
					hostauthorization.New(hostauthorization.Config{AllowedHosts: []string{"shop.example"}}),
					cache.New(),
					func(c fiber.Ctx) error {
						served = string(c.Request().Header.Host())
						return c.SendString(served)
					},
				)
				req := apptest.Req(fiber.MethodGet, "/", apptest.WithHost(tc.host), apptest.WithHeaderIf(fiber.HeaderXForwardedHost, tc.forwarded))
				if tc.limit {
					req.Body, req.ContentLength = io.NopCloser(strings.NewReader(strings.Repeat("x", 64))), 64
				}
				resp, err := app.Test(req)
				if tc.limit {
					require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge)
				} else {
					require.NoError(t, err)
					require.Equal(t, tc.status, resp.StatusCode)
				}
				if tc.status != fiber.StatusOK {
					require.Empty(t, served)
				}
			})
		}
	}
}

// A client is told to ask again on another connection also for a request that this server refuses to read. What it has against
// it says nothing about the server that the request is for.
func Test_Integration_HostAuthorization_RequestOverLimit(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{BodyLimit: 1})
	app.Use(hostauthorization.New(hostauthorization.Config{AllowedHosts: []string{"example.com"}}))
	target, client := apptest.ServeHTTP2(t, app, fiber.ListenConfig{HTTP2: true, DisableStartupMessage: true})
	for host, status := range map[string]int{
		"example.com": fiber.StatusRequestEntityTooLarge, "other.example": fiber.StatusMisdirectedRequest,
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target, strings.NewReader("body"))
		require.NoError(t, err)
		req.Host = host
		resp, err := client.Do(req)
		require.NoError(t, err)
		apptest.Body(t, resp)
		require.Equal(t, status, resp.StatusCode, host)

		rec := httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/", strings.NewReader("body"))
		req.Host, req.ProtoMajor = host, 3
		adaptor.FiberApp(app)(rec, req)
		require.Equal(t, status, rec.Code, host)
	}
}

// No hint goes out over HTTP/2 once the timeout has answered, also while a middleware in front still works on the request.
func Test_Integration_EarlyHints_AfterTimeout(t *testing.T) {
	t.Parallel()
	answered, hinted := make(chan struct{}), make(chan error, 1)
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		err := c.Next()
		close(answered)
		assert.ErrorIs(t, apptest.Recv(t, hinted, 5*time.Second), fasthttp.ErrTimeout)
		return err
	}, timeout.New(func(c fiber.Ctx) error {
		<-answered
		hinted <- c.SendEarlyHints([]string{"</late.css>"})
		return nil
	}, timeout.Config{Timeout: time.Millisecond}))
	target, client := apptest.ServeHTTP2(t, app, fiber.ListenConfig{HTTP2: true, DisableStartupMessage: true})
	resp, err := client.Get(target) //nolint:noctx // the client has a timeout
	require.NoError(t, err)
	apptest.Body(t, resp)
	require.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
}

// Test_Integration_FiberApp_FieldsInFront pins that each field a core middleware sets goes out once behind FiberApp if net/http
// code in front has set it as well, but for those that hold a list. A browser ignores a policy that it gets twice.
func Test_Integration_FiberApp_FieldsInFront(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(requestid.New(), responsetime.New(), limiter.New(), cache.New(), etag.New(),
		cors.New(cors.Config{AllowOrigins: []string{"https://example.org"}, AllowCredentials: true, AllowPrivateNetwork: true, ExposeHeaders: []string{"X-A"}, MaxAge: 1}),
		deprecation.New(deprecation.Config{Deprecation: time.Unix(1, 0), Sunset: time.Unix(2, 0)}),
		helmet.New(helmet.Config{HSTSMaxAge: 60, ContentSecurityPolicy: "default-src 'self'", PermissionPolicy: "camera=()"}))
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
	lists := []string{
		"Access-Control-Allow-Headers", "Access-Control-Allow-Methods", "Access-Control-Expose-Headers",
		"Cache-Control", "Content-Security-Policy", "Permissions-Policy", "Referrer-Policy", "Vary",
	}
	for _, method := range []string{fiber.MethodGet, fiber.MethodOptions} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			serve := func(front http.Header) http.Header {
				rec := httptest.NewRecorder()
				for name := range front {
					rec.Header().Set(name, "in front")
				}
				adaptor.FiberApp(app)(rec, apptest.Req(method, "https://example.com/", apptest.WithHeader(fiber.HeaderOrigin, "https://example.org"),
					apptest.WithHeader(fiber.HeaderAccessControlRequestMethod, fiber.MethodGet), apptest.WithHeader("Access-Control-Request-Private-Network", "true")))
				return rec.Header()
			}
			var repeated []string
			for name, values := range serve(serve(nil)) {
				if len(values) > 1 {
					repeated = append(repeated, name)
				}
			}
			require.Subset(t, lists, repeated)
		})
	}
}

// A refusal judges one client by what no cache keys on, so it goes out without the freshness set for the page.
func Test_Integration_RefusalCarriesNoFreshness(t *testing.T) {
	t.Parallel()
	page := func(c fiber.Ctx) error { return c.SendString("page") }
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Set(fiber.HeaderCacheControl, "public, max-age=300")
		c.Set("CDN-Cache-Control", "max-age=300")
		return c.Next()
	})
	app.Get("/ip", ipfilter.New(ipfilter.Config{AllowedIPs: []string{"192.0.2.1"}}), page)
	app.Get("/open", ipfilter.New(ipfilter.Config{DeniedIPs: []string{"192.0.2.1"}}), page)
	app.Get("/key", keyauth.New(keyauth.Config{Validator: func(fiber.Ctx, string) (bool, error) { return false, nil }}), page)
	for path, status := range map[string]int{"/key403": fiber.StatusForbidden, "/keyend": fiber.StatusUnauthorized} {
		app.Get(path, keyauth.New(keyauth.Config{
			Validator: func(fiber.Ctx, string) (bool, error) { return false, nil },
			ErrorHandler: func(c fiber.Ctx, _ error) error {
				if err := c.SendStatus(status); err != nil || status == fiber.StatusForbidden {
					return err
				}
				return c.End()
			},
		}), page)
	}
	app.Get("/basic", basicauth.New(basicauth.Config{Users: map[string]string{}, HeaderLimit: 100}), page)
	app.Get("/limit", limiter.New(limiter.Config{Max: 1}), page)
	app.Get("/range", func(c fiber.Ctx) error {
		if _, err := c.Range(10); err != nil {
			return err
		}
		return page(c)
	})
	app.Get("/rangeown/:status", func(c fiber.Ctx) error {
		_, err := c.Range(10)
		require.Error(t, err)
		if c.Params("status") == "set" {
			return c.SendString("") // with the status Range has set
		}
		return c.SendStatus(fiber.Params[int](c, "status"))
	})
	app.Get("/limit503", limiter.New(limiter.Config{
		Max: 1, KeyGenerator: func(fiber.Ctx) string { return "503" },
		LimitReached: func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusServiceUnavailable) },
	}), page)
	app.Get("/416", func(fiber.Ctx) error { return fiber.ErrRequestedRangeNotSatisfiable })
	app.Get("/own", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusForbidden) })

	for _, tc := range []struct {
		path, name, value string
		status            int
		fresh             bool
	}{
		{path: "/ip", status: fiber.StatusForbidden},
		{path: "/open", status: fiber.StatusOK, fresh: true},
		{path: "/key", status: fiber.StatusUnauthorized},
		{path: "/key403", status: fiber.StatusForbidden},
		{path: "/keyend", status: fiber.StatusUnauthorized},
		{path: "/basic", status: fiber.StatusUnauthorized},
		{path: "/basic", name: fiber.HeaderAuthorization, value: "Basic !", status: fiber.StatusBadRequest},
		{path: "/basic", name: fiber.HeaderAuthorization, value: strings.Repeat("x", 101), status: fiber.StatusRequestHeaderFieldsTooLarge},
		{path: "/limit", status: fiber.StatusOK, fresh: true},
		{path: "/limit", status: fiber.StatusTooManyRequests},
		{path: "/range", name: fiber.HeaderRange, value: "bytes=99-", status: fiber.StatusRequestedRangeNotSatisfiable},
		{path: "/range", name: fiber.HeaderRange, value: "bytes=x-", status: fiber.StatusBadRequest},
		{path: "/range", name: fiber.HeaderRange, value: "bytes=0-1", status: fiber.StatusOK, fresh: true},
		{path: "/range", name: fiber.HeaderRange, value: "bytes=" + strings.Repeat("0-1,", 20), status: fiber.StatusRequestedRangeNotSatisfiable},
		{path: "/rangeown/set", name: fiber.HeaderRange, value: "bytes=" + strings.Repeat("0-1,", 20), status: fiber.StatusRequestedRangeNotSatisfiable},
		{path: "/rangeown/416", name: fiber.HeaderRange, value: "bytes=99-", status: fiber.StatusRequestedRangeNotSatisfiable},
		{path: "/rangeown/416", name: fiber.HeaderRange, value: "bytes=x-", status: fiber.StatusRequestedRangeNotSatisfiable},
		{path: "/rangeown/400", name: fiber.HeaderRange, value: "bytes=99-", status: fiber.StatusBadRequest, fresh: true},
		{path: "/rangeown/404", name: fiber.HeaderRange, value: "bytes=99-", status: fiber.StatusNotFound, fresh: true},
		{path: "/rangeown/200", name: fiber.HeaderRange, value: "bytes=99-", status: fiber.StatusOK, fresh: true},
		{path: "/limit503", status: fiber.StatusOK, fresh: true},
		{path: "/limit503", status: fiber.StatusServiceUnavailable},
		{path: "/416", status: fiber.StatusRequestedRangeNotSatisfiable},
		{path: "/own", status: fiber.StatusForbidden, fresh: true},
	} {
		resp := apptest.Do(t, app, apptest.Req(fiber.MethodGet, tc.path, apptest.WithHeaderIf(cmp.Or(tc.name, "X-None"), tc.value)))
		require.Equal(t, tc.status, resp.StatusCode, tc.path)
		require.Equal(t, tc.fresh, strings.Contains(resp.Header.Get(fiber.HeaderCacheControl), "max-age"), "%s %d", tc.path, tc.status)
		require.Equal(t, tc.fresh, resp.Header.Get("CDN-Cache-Control") != "", "%s %d", tc.path, tc.status)
	}

	// The limiter refuses an address it cannot tell.
	app = fiber.New(fiber.Config{
		ProxyHeader: fiber.HeaderXForwardedFor, TrustProxy: true, TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}},
	})
	app.Use(func(c fiber.Ctx) error {
		c.Set(fiber.HeaderCacheControl, "public, max-age=300")
		return c.Next()
	}, limiter.New(limiter.Config{RequireClientIP: true}))
	resp := apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderXForwardedFor, "unknown")))
	require.Equal(t, fiber.StatusForbidden, resp.StatusCode)
	require.Empty(t, resp.Header.Get(fiber.HeaderCacheControl))
}

// A cache in front keys on the URL alone, so the 416 to one client's Range must not become the page of the others.
func Test_Integration_RefusedRangeIsNotStoredInFront(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/:own", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderCacheControl, "public, max-age=3600")
		if c.HasHeader(fiber.HeaderRange) {
			if _, err := c.Range(10); err != nil && c.Params("own") == "own" {
				return c.Status(fiber.StatusRequestedRangeNotSatisfiable).SendString("own")
			} else if err != nil {
				return err
			}
		}
		return c.SendString("page")
	})
	front := httptest.NewServer(sharedCache(adaptor.FiberApp(app)))
	defer front.Close()

	for _, path := range []string{"/own", "/returned"} {
		for _, tc := range []struct {
			ranges, body string
			status       int
		}{
			{ranges: "bytes=99-", status: fiber.StatusRequestedRangeNotSatisfiable},
			{status: fiber.StatusOK, body: "page"},
			{ranges: "bytes=99-", status: fiber.StatusOK, body: "page"}, // stored by the one before
		} {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, front.URL+path, http.NoBody)
			require.NoError(t, err)
			if tc.ranges != "" {
				req.Header.Set(fiber.HeaderRange, tc.ranges)
			}
			resp, err := front.Client().Do(req)
			require.NoError(t, err)
			body := apptest.Body(t, resp)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, tc.status, resp.StatusCode, path)
			if tc.body != "" {
				require.Equal(t, tc.body, body, path)
			}
		}
	}
}

// sharedCache keeps by URL every response whose Cache-Control allows it, whatever its status (RFC 9111 Section 3).
func sharedCache(next http.Handler) http.Handler {
	var stored sync.Map
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		if kept, ok := stored.Load(r.URL.Path); ok {
			rec = kept.(*httptest.ResponseRecorder) //nolint:errcheck,forcetypeassert // nothing else is stored
		} else {
			next.ServeHTTP(rec, r)
			if strings.Contains(rec.Header().Get(fiber.HeaderCacheControl), "max-age") {
				stored.Store(r.URL.Path, rec)
			}
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes()) //nolint:errcheck // checked by the body the client reads
	})
}

// Test_OverrideParam_IsNotDecoded pins that PathValue and FromParam take a value of OverrideParam as it is, and decode
// one of the path once, also where the routing was restarted in between.
func Test_OverrideParam_IsNotDecoded(t *testing.T) {
	t.Parallel()
	// decode checks a parameter in its decoded form and hands that on, as an app does that refuses slashes.
	decode := func(c fiber.Ctx) error {
		value, err := url.PathUnescape(c.Params("name"))
		if err != nil {
			return fiber.ErrBadRequest
		}
		c.OverrideParam("name", value)
		return c.Next()
	}
	restart := func(c fiber.Ctx) error {
		if c.Locals("restarted") != nil {
			return c.Next()
		}
		c.Locals("restarted", true)
		c.OverrideParam("name", "100%25")
		return c.RestartRouting()
	}
	// No route takes the other path, so the parameters stay.
	restartElsewhere := func(c fiber.Ctx) error {
		path := c.Path()
		c.OverrideParam("name", "..%2Fa")
		c.Path("/elsewhere")
		if err := c.RestartRouting(); err == nil {
			return fiber.ErrTeapot
		}
		c.Path(path)
		return c.Next()
	}
	restartAnswered := func(c fiber.Ctx) error {
		path := c.Path()
		c.OverrideParam("name", "..%2Fa")
		c.Path("/answered/b")
		if err := c.RestartRouting(); err != nil {
			return err
		}
		c.Path(path)
		return c.Next()
	}
	overrideOnReturn := func(c fiber.Ctx) error {
		path := c.Path()
		c.Path("/elsewhere")
		if err := c.RestartRouting(); err == nil {
			return fiber.ErrTeapot
		}
		c.Path(path)
		c.OverrideParam("name", "..%2Fa")
		return c.Next()
	}
	pass := func(c fiber.Ctx) error { return c.Next() }

	fromParam := func(c fiber.Ctx) error {
		value, err := extractors.FromParam("name").Extract(c)
		if err != nil {
			return err
		}
		return c.SendString(value)
	}
	pathValue := func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.PathValue("name"))) //nolint:errcheck // the test reads what arrives
	}

	for name, tc := range map[string]struct {
		first fiber.Handler
		want  string
	}{
		"overridden":                  {first: decode, want: "..%2Fa"},
		"not overridden":              {first: pass, want: "..%2Fa"},
		"route matched again":         {first: restart, want: "..%2Fa"},
		"restarted for another path":  {first: restartElsewhere, want: "..%2Fa"},
		"restarted for another route": {first: restartAnswered, want: "..%2Fa"},
		"overridden after a restart":  {first: overrideOnReturn, want: "..%2Fa"},
	} {
		for kind, last := range map[string]any{"FromParam": fromParam, "PathValue": pathValue} {
			for _, sensitive := range []bool{false, true} {
				t.Run(name+" "+kind, func(t *testing.T) {
					t.Parallel()
					app := fiber.New(fiber.Config{CaseSensitive: sensitive})
					app.Get("/answered/:name", func(fiber.Ctx) error { return nil })
					app.Get("/files/:name", tc.first, last)
					resp := apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/files/..%252Fa"))
					require.Equal(t, tc.want, apptest.Body(t, resp))
				})
			}
		}
	}
}

// Test_OverrideParam_LastsForItsRun pins that the mark of an overridden parameter stays as long as its value: over a
// restart that no route answers, but not into the next request on the context.
func Test_OverrideParam_LastsForItsRun(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/files/:name", func(c fiber.Ctx) error {
		if c.Query("override") != "" {
			c.OverrideParam("name", "..%2Fa")
			c.Path("/elsewhere")
			if err := c.RestartRouting(); err == nil {
				return fiber.ErrTeapot
			}
		}
		value, err := extractors.FromParam("name").Extract(c)
		if err != nil {
			return err
		}
		return c.SendString(value)
	})
	handler := app.Handler()
	fctx := &fasthttp.RequestCtx{}
	for _, tc := range [][2]string{{"/files/a%2520b?override=1", "..%2Fa"}, {"/files/a%2520b", "a%20b"}} {
		fctx.Request.SetRequestURI(tc[0])
		handler(fctx)
		require.Equal(t, tc[1], string(fctx.Response.Body()), tc[0])
	}
}
