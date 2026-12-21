package idempotency

import (
	"crypto/sha256"
	"net/http"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/storagetest"
)

// reusedKeyBody is what the default ErrorHandler answers a request with whose key is stored for another one.
const reusedKeyBody = "idempotency key reused with a different request"

// Test_New_KeyBelongsToMethodAndPath pins that a key is replayed only to the method and path it was stored for:
// sent to another route or with another method, it gets 422 without the handler running, and the stored response
// is not sent. The query and the body are not compared without Fingerprint.
func Test_New_KeyBelongsToMethodAndPath(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, method, target, body string
		status                     int
	}{
		{name: "same request", method: fiber.MethodPost, target: "/payments", body: "a", status: fiber.StatusOK},
		{name: "other path", method: fiber.MethodPost, target: "/refunds", body: "a", status: fiber.StatusUnprocessableEntity},
		{name: "other method", method: fiber.MethodDelete, target: "/payments", body: "a", status: fiber.StatusUnprocessableEntity},
		// The path is the one the request is routed by, c.Path(). It keeps a trailing slash and the letter case,
		// which the router is more lenient about by default...
		{name: "trailing slash", method: fiber.MethodPost, target: "/payments/", body: "a", status: fiber.StatusUnprocessableEntity},
		{name: "other letter case", method: fiber.MethodPost, target: "/Payments", body: "a", status: fiber.StatusUnprocessableEntity},
		{name: "doubled slash", method: fiber.MethodPost, target: "//payments", body: "a", status: fiber.StatusUnprocessableEntity},
		// ...and has an escaped letter and a dot segment resolved, so these are the same request.
		{name: "escaped letter", method: fiber.MethodPost, target: "/pay%6dents", body: "a", status: fiber.StatusOK},
		{name: "dot segment", method: fiber.MethodPost, target: "/x/../payments", body: "a", status: fiber.StatusOK},
		// Telling payloads apart is Fingerprint's part.
		{name: "other query", method: fiber.MethodPost, target: "/payments?x=1", body: "a", status: fiber.StatusOK},
		{name: "other body", method: fiber.MethodPost, target: "/payments", body: "b", status: fiber.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			var fromCache []bool
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				fromCache = append(fromCache, IsFromCache(c))
				return err
			})
			app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}}))
			calls := 0
			handler := func(c fiber.Ctx) error {
				calls++
				return c.SendString(c.Method() + " " + c.Path() + ":" + strconv.Itoa(calls))
			}
			app.Post("/payments", handler)
			app.Post("/refunds", handler)
			app.Delete("/payments", handler)

			apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/payments", "a"), fiber.StatusOK, "POST /payments:1")
			want := "POST /payments:1"
			if tc.status != fiber.StatusOK {
				want = reusedKeyBody
			}
			apptest.ExpectBody(t, app, keyedRequest(tc.method, tc.target, tc.body), tc.status, want)
			require.Equal(t, 1, calls, "the handler runs once for the key")
			require.Equal(t, []bool{false, tc.status == fiber.StatusOK}, fromCache)
		})
	}
}

// Test_New_KeyBelongsToHost pins that a key is replayed only to the host it was stored for, since a host picks the
// route as a path does: under app.Domain two hosts have handlers of their own for one path. The host is
// c.Hostname() as a Domain route compares it, so its letter case, a trailing dot and the port make no other host.
func Test_New_KeyBelongsToHost(t *testing.T) {
	t.Parallel()
	const replayed, refused = fiber.StatusOK, fiber.StatusUnprocessableEntity
	for _, tc := range []struct {
		name, host string
		status     int
	}{
		{name: "same host", host: "a.example.com", status: replayed},
		{name: "other letter case", host: "A.Example.COM", status: replayed},
		{name: "trailing dot", host: "a.example.com.", status: replayed},
		{name: "with a port", host: "a.example.com:8080", status: replayed},
		{name: "other host", host: "b.example.com", status: refused},
		{name: "subdomain of the host", host: "x.a.example.com", status: refused},
		{name: "no host", host: "", status: refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}}))
			calls := 0
			tenant := func(name string) fiber.Handler {
				return func(c fiber.Ctx) error {
					calls++
					return c.SendString(name)
				}
			}
			app.Domain("a.example.com").Post("/payments", tenant("tenant a"))
			app.Domain("b.example.com").Post("/payments", tenant("tenant b"))
			app.Post("/payments", tenant("any host"))
			on := func(host string) *http.Request {
				req := keyedRequest(fiber.MethodPost, "/payments", "")
				req.Host = host
				return req
			}

			apptest.ExpectBody(t, app, on("a.example.com"), fiber.StatusOK, "tenant a")
			want := "tenant a"
			if tc.status == refused {
				want = reusedKeyBody
			}
			apptest.ExpectBody(t, app, on(tc.host), tc.status, want)
			require.Equal(t, 1, calls, "the handler runs once for the key")
		})
	}
}

// Test_New_KeyBelongsToHost_ForwardedHost pins that the host is the one the app routes by: behind a trusted proxy
// that is X-Forwarded-Host, and the Host the proxy itself sent is not compared.
func Test_New_KeyBelongsToHost_ForwardedHost(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{TrustProxy: true, TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}}})
	app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}}))
	app.Post("/payments", func(c fiber.Ctx) error { return c.SendString(c.Hostname()) })
	via := func(proxyHost, forwarded string) *http.Request {
		req := keyedRequest(fiber.MethodPost, "/payments", "")
		req.Host = proxyHost
		req.Header.Set(fiber.HeaderXForwardedHost, forwarded)
		return req
	}

	apptest.ExpectBody(t, app, via("app-1.internal", "a.example.com"), fiber.StatusOK, "a.example.com")
	apptest.ExpectBody(t, app, via("app-2.internal", "a.example.com"), fiber.StatusOK, "a.example.com")
	// fasthttp writes the Host of a request in lower case; a forwarded host arrives as the proxy spelled it.
	apptest.ExpectBody(t, app, via("app-1.internal", "A.Example.com."), fiber.StatusOK, "a.example.com")
	apptest.ExpectBody(t, app, via("app-1.internal", "b.example.com"), fiber.StatusUnprocessableEntity, reusedKeyBody)
}

// Test_New_KeyBelongsToMethodAndPath_KeyScope pins that the method and path are compared within a scope: a key
// reused on another route by the same user is refused, and another user's request with that key runs on its own.
func Test_New_KeyBelongsToMethodAndPath_KeyScope(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}, KeyScope: func(c fiber.Ctx) string { return c.Get("X-User") }}))
	handler := func(c fiber.Ctx) error { return c.SendString(c.Get("X-User") + " " + c.Path()) }
	app.Post("/payments", handler)
	app.Post("/refunds", handler)
	as := func(user, target string) *http.Request {
		req := keyedRequest(fiber.MethodPost, target, "")
		req.Header.Set("X-User", user)
		return req
	}

	apptest.ExpectBody(t, app, as("alice", "/payments"), fiber.StatusOK, "alice /payments")
	apptest.ExpectBody(t, app, as("alice", "/refunds"), fiber.StatusUnprocessableEntity, reusedKeyBody)
	apptest.ExpectBody(t, app, as("bob", "/refunds"), fiber.StatusOK, "bob /refunds")
	apptest.ExpectBody(t, app, as("alice", "/payments"), fiber.StatusOK, "alice /payments")
}

// Test_New_KeyBelongsToMethodAndPath_EarlierEntry pins that a response an earlier version stored, which names no
// method or path, is still replayed to whoever sends its key, so an upgrade invalidates nothing.
func Test_New_KeyBelongsToMethodAndPath_EarlierEntry(t *testing.T) {
	t.Parallel()
	earlier, err := (&response{StatusCode: fiber.StatusCreated, Body: []byte("stored before")}).MarshalMsg(nil)
	require.NoError(t, err)
	app := fiber.New()
	app.Use(New(Config{Storage: &storagetest.Memory{Data: map[string][]byte{storagePrefix + validKey: earlier}}, Lock: &stubLock{}}))
	app.Post("/refunds", func(c fiber.Ctx) error { return c.SendString("ran") })
	apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/refunds", ""), fiber.StatusCreated, "stored before")
}

// Test_New_KeyBelongsToMethodAndPath_InFlight pins that a key sent to another route while its first request is
// still running gets what any duplicate gets from the Lock, 409 by default: there is nothing stored to compare yet.
func Test_New_KeyBelongsToMethodAndPath_InFlight(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	var during int
	app.Post("/payments", func(fiber.Ctx) error {
		resp, err := app.Test(keyedRequest(fiber.MethodPost, "/refunds", ""), fiber.TestConfig{Timeout: 5 * time.Second})
		if err != nil {
			return err
		}
		during = resp.StatusCode
		return resp.Body.Close()
	})
	app.Post("/refunds", func(c fiber.Ctx) error { return c.SendString("ran") })

	apptest.Expect(t, app, keyedRequest(fiber.MethodPost, "/payments", ""), fiber.StatusOK)
	require.Equal(t, fiber.StatusConflict, during)
	apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/refunds", ""), fiber.StatusUnprocessableEntity, reusedKeyBody)
}

// Test_New_KeyBelongsToMethodAndPath_HandlerRewritesPath pins that the method and path are the ones the middleware
// was reached with: a handler that rewrites the path does not change what its response is stored for.
func Test_New_KeyBelongsToMethodAndPath_HandlerRewritesPath(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Storage: &storagetest.Memory{}, Lock: &stubLock{}}))
	calls := 0
	app.Post("/payments", func(c fiber.Ctx) error {
		calls++
		c.Path("/rewritten")
		return c.SendString("paid")
	})
	for range 2 {
		apptest.ExpectBody(t, app, keyedRequest(fiber.MethodPost, "/payments", ""), fiber.StatusOK, "paid")
	}
	require.Equal(t, 1, calls)
}

// Test_acquireDigester_PoolHoldsSomethingElse pins that a digest is right when the pool hands back something that
// is no hasher. sync.Pool is typed as any, so a hasher is built rather than trusted. The test empties the pool and
// has it hand out sentinels, so the digest that follows is taken with a hasher built for it.
//
// Not parallel: it changes what the shared pool hands out and runs on one P, and puts both back.
// conventions:ignore parallel: empties the shared digesterPool, replaces its New and sets GOMAXPROCS for the length of the test
func Test_acquireDigester_PoolHoldsSomethingElse(t *testing.T) {
	fctx := &fasthttp.RequestCtx{}
	fctx.Request.Header.SetMethod(fiber.MethodPost)
	fctx.Request.SetRequestURI("/payments")
	fctx.Request.Header.SetHost("Pay.Example.com.:8443")
	c := apptest.CtxFor(t, fiber.New(), fctx)
	// The digest, taken without the pool: each part after its length, the host as a Domain route compares it.
	want := sha256.Sum256([]byte("\x04POST\x0fpay.example.com\x09/payments"))

	// One P, so the digest is taken on the P the pool was emptied on: emptying it does not reach a hasher that
	// another P keeps to itself, which this goroutine would find if it moved there.
	procs := runtime.GOMAXPROCS(1)
	t.Cleanup(func() { runtime.GOMAXPROCS(procs) })

	newDigester := digesterPool.New
	t.Cleanup(func() { digesterPool.New = newDigester })
	sentinels := 0
	digesterPool.New = func() any {
		sentinels++
		// Pointer-like, so handing it out does not allocate.
		return new(struct{})
	}
	// Whatever the pool still holds comes out before it asks New.
	for sentinels == 0 {
		digesterPool.Get()
	}

	handed := sentinels
	require.Equal(t, want, routeDigest(c), "the digest of a hasher built for it")
	require.Greater(t, sentinels, handed, "the pool handed out a sentinel, which the digest was taken past")
}
