package fiber

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3/internal/apptest"
)

// Test_App_ServeHTTP pins that an app is an http.Handler: it serves a net/http request itself, as FiberApp does, and a
// ServeMux mounts it.
func Test_App_ServeHTTP(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/hello", func(c Ctx) error { return c.SendString("hello from " + c.Path()) })

	var handler http.Handler = app
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(MethodGet, "/hello", http.NoBody))
	require.Equal(t, StatusOK, rec.Code)
	require.Equal(t, "hello from /hello", rec.Body.String())

	mux := http.NewServeMux()
	mux.Handle("/api/", http.StripPrefix("/api", app))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(MethodGet, "/api/hello", http.NoBody))
	require.Equal(t, StatusOK, rec.Code)
	require.Equal(t, "hello from /hello", rec.Body.String())
}

// Test_App_ServeHTTP_Server pins that net/http's server serves an app: the context its server gives the request, which
// holds the server, reaches c.Context(), and a TLS connection makes the request secure.
func Test_App_ServeHTTP_Server(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/", func(c Ctx) error {
		_, hasServer := c.Context().Value(http.ServerContextKey).(*http.Server)
		return c.SendString(fmt.Sprintf("%s|%v", c.Scheme(), hasServer))
	})
	srv := httptest.NewTLSServer(app)
	defer srv.Close()
	resp, err := srv.Client().Get(srv.URL)
	require.NoError(t, err)
	require.Equal(t, StatusOK, resp.StatusCode)
	require.Equal(t, "https|true", apptest.Body(t, resp))
}

// Test_App_ServeHTTP_RequestContext pins what c.Context() holds for a request served through ServeHTTP: the values of
// the net/http request's context, as a middleware in front stores them, but not its cancellation, which timeout.New
// would take a client that left for a timeout by, and which would cut the storage writes of the limiter. A handler
// that has to stop when the client leaves reads that from the request's context, which a middleware stored as a value.
func Test_App_ServeHTTP_RequestContext(t *testing.T) {
	t.Parallel()
	type ctxKey struct{}
	type requestKey struct{}
	app := New()
	app.Get("/", func(c Ctx) error {
		ctx := c.Context()
		stored, ok := ctx.Value(requestKey{}).(context.Context)
		if !ok {
			return ErrInternalServerError
		}
		return c.SendString(fmt.Sprintf("%v|%v|%v|%v", ctx.Value(ctxKey{}), ctx.Err(), ctx.Done() == nil, stored.Err()))
	})

	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "span"))
	ctx = context.WithValue(ctx, requestKey{}, ctx) // as a net/http middleware in front stores it
	cancel()                                        // as when the client left
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(MethodGet, "/", http.NoBody).WithContext(ctx))
	require.Equal(t, "span|<nil>|true|context canceled", rec.Body.String())
}

// Test_App_AsHandlerPanics pins that an app passed where a handler goes is refused, as it was before it became an
// http.Handler, rather than served through two adapters: Use mounts an app.
func Test_App_AsHandlerPanics(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		register func(app, sub *App)
		context  string
	}{
		"Get":        {context: "add", register: func(app, sub *App) { app.Get("/x", sub) }},
		"Add":        {context: "add", register: func(app, sub *App) { app.Add([]string{MethodGet}, "/x", sub) }},
		"Group":      {context: "group", register: func(app, sub *App) { app.Group("/g", sub) }},
		"RouteChain": {context: "register", register: func(app, sub *App) { app.RouteChain("/r").Get(sub) }},
		"Domain":     {context: "domain", register: func(app, sub *App) { app.Domain("example.com").Get("/x", sub) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.PanicsWithValue(t, tc.context+": handler #0 is a *fiber.App, which Use(prefix, app) mounts\n",
				func() { tc.register(New(), New()) })
		})
	}
}
