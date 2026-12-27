package fiber

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/requestwatch"
)

// watchLog is a watcher that writes down what it is told.
type watchLog struct{ lines []string }

func (w *watchLog) addf(c Ctx, format string, args ...any) {
	w.lines = append(w.lines, c.Route().Path+" "+fmt.Sprintf(format, args...))
}

func (w *watchLog) Bind(c Ctx, handler int, bind BindData) {
	w.addf(c, "bind %T from %s in handler %d", bind.Out, bind.Source, handler)
}

func (w *watchLog) Read(c Ctx, read requestwatch.Read) {
	w.addf(c, "read %s %s as %s in handler %d", read.Source, read.Key, read.Type, read.Handler)
}

func (w *watchLog) Encode(c Ctx, value any, note *requestwatch.Note) {
	w.addf(c, "encode %v after %v", value, note.Value)
	note.Value = value
}

func (w *watchLog) Respond(c Ctx, note *requestwatch.Note) {
	w.addf(c, "respond %d with %v", c.Response().StatusCode(), note.Value)
}

type watchCtx struct{ DefaultCtx }

// Test_RequestWatch pins what the watcher of an app is told, and that it is not told about reads and binds unless it is
// certain which handler of the route runs. That is not so after a Next has returned, in the ErrorHandler and in a hook.
func Test_RequestWatch(t *testing.T) {
	t.Parallel()
	type page struct {
		Page int `query:"page"`
	}
	look := func(c Ctx) error {
		c.Get("X-Look")
		return c.Bind().Query(&page{})
	}
	config := Config{ErrorHandler: func(c Ctx, err error) error { c.Get("X-Failed"); return DefaultErrorHandler(c, err) }}
	const seen, bound, guarded = "/ read header X-Look as string in handler 0", "/ bind *fiber.page from query in handler 0", "/ read header X-Key as string in handler 1"
	for target, want := range map[string][]string{
		"/reads/7": {
			seen, bound, guarded,
			"/reads/:id read uri id as int in handler 1", "/reads/:id read query page as string in handler 1", "/reads/:id read query page as uint8 in handler 1",
			"/reads/:id read header X-Tenant as string in handler 1", "/reads/:id read header X-Limit as bool in handler 1", "/reads/:id read cookie theme as string in handler 1",
			"/reads/:id read form title as string in handler 1", "/reads/:id read file avatar as *multipart.FileHeader in handler 1", "/reads/:id respond 200 with <nil>",
		},
		"/json":     {seen, bound, guarded, "/json encode 1 after <nil>", "/json encode map[n:1] after 1", "/json respond 201 with map[n:1]"},
		"/fails":    {seen, bound, guarded, "/fails respond 418 with <nil>"},
		"/panics":   {seen, bound, guarded, "/panics respond 500 with <nil>"},
		"/refused":  {seen, bound, guarded, "/ respond 401 with <nil>"},
		"/nope":     {seen, bound, guarded},
		"/old":      {seen, bound, guarded}, // the route of the new path is in front of the handler that rewrites it
		"/restarts": {seen, bound, guarded, "/restarts read query first as string in handler 0", seen, bound, guarded, "/json encode 1 after <nil>", "/json encode map[n:1] after 1", "/json respond 201 with map[n:1]"},
	} {
		for name, newApp := range map[string]func() *App{
			"default context": func() *App { return New(config) },
			"custom context": func() *App {
				return NewWithCustomCtx(func(app *App) CustomCtx { return &watchCtx{DefaultCtx: *NewDefaultCtx(app)} }, config)
			},
		} {
			t.Run(target+", "+name, func(t *testing.T) {
				t.Parallel()
				app, log := newApp(), &watchLog{}
				requestwatch.Attach[Ctx, BindData](app, log)
				requestwatch.Attach[Ctx, BindData](app, &watchLog{})
				require.Same(t, log, requestwatch.Of(app), "an app keeps its first watcher")
				app.Hooks().OnBind(func(c Ctx, _ BindData) { c.Get("X-Hook") })
				app.Use(func(c Ctx) (err error) { //nolint:nonamedreturns // set once a handler panicked
					defer func() {
						if recover() != nil {
							err = errors.Join(look(c), c.SendStatus(StatusInternalServerError))
						}
					}()
					if lookErr := look(c); lookErr != nil {
						return lookErr
					}
					return errors.Join(c.Next(), look(c))
				})
				app.Use(func(c Ctx) error { // in one route with the handler above
					c.Get("X-Key")
					if c.Path() == "/refused" {
						return c.SendStatus(StatusUnauthorized)
					}
					return c.Next()
				})
				app.Get("/reads/:id", func(c Ctx) error { err := c.Next(); c.Query("late"); return err }, func(c Ctx) error {
					c.Params("id") // the pattern of the route has it
					Params[int](c, "id")
					c.Query("page")
					Query[uint8](c, "page")
					c.Get("X-Tenant")
					GetReqHeader[bool](c, "X-Limit")
					c.Cookies("theme")
					c.FormValue("title")
					_, _ = c.FormFile("avatar") //nolint:errcheck // reported, not read
					return c.SendStatus(StatusOK)
				})
				app.Get("/json", func(c Ctx) error { return errors.Join(c.JSON(1), c.Status(StatusCreated).JSON(Map{"n": 1})) })
				app.Get("/fails", func(Ctx) error { return ErrTeapot })
				app.Get("/panics", func(Ctx) error { panic("x") })
				app.Get("/restarts", func(c Ctx) error {
					c.Query("first")
					c.Path("/json")
					err := c.RestartRouting()
					c.Query("late")
					return err
				})
				app.Get("/new", func(c Ctx) error { return c.SendStatus(StatusOK) })
				app.Use("/old", func(c Ctx) error { c.Path("/new"); return c.Next() })
				if resp, err := app.Test(httptest.NewRequest(MethodGet, target, http.NoBody)); assert.NoError(t, err) {
					apptest.Body(t, resp)
				}
				require.Equal(t, want, log.lines)
			})
		}
	}
	require.Nil(t, requestwatch.Of(New()))
}

// mockCtx is a mock as applications write it: it embeds Ctx and has the few methods that its test needs.
type mockCtx struct {
	Ctx
	app  *App
	req  Req
	fctx *fasthttp.RequestCtx
}

func (m *mockCtx) App() *App                        { return m.app }
func (m *mockCtx) Req() Req                         { return m.req }
func (m *mockCtx) RequestCtx() *fasthttp.RequestCtx { return m.fctx }
func (*mockCtx) Params(string, ...string) string    { return "7" }

// looseCtx is a mock that embeds a DefaultCtx that no app made.
type looseCtx struct{ DefaultCtx }

func (*looseCtx) Params(string, ...string) string { return "7" }

// Test_RequestWatch_Mock pins that the generic functions work with a mock, even if an app has a watcher.
func Test_RequestWatch_Mock(t *testing.T) {
	t.Parallel()
	app := New()
	requestwatch.Attach[Ctx, BindData](app, &watchLog{})
	fctx := &fasthttp.RequestCtx{}
	fctx.Request.SetRequestURI("/?page=8")
	fctx.Request.Header.Set("X-Limit", "9")
	mock := &mockCtx{app: app, req: apptest.CtxFor(t, app, fctx).Req(), fctx: fctx}
	require.Equal(t, 7, Params[int](&mockCtx{}, "id"))
	require.Equal(t, 7, Params[int](&looseCtx{}, "id"))
	require.Equal(t, 8, Query[int](mock, "page"))
	require.Equal(t, 9, GetReqHeader[int](mock, "X-Limit"))
}
