package fiber

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
	note.SetBody(c.Response().Body())
}

func (w *watchLog) Respond(c Ctx, note *requestwatch.Note) {
	w.addf(c, "respond %d with %v", c.Response().StatusCode(), note.Value)
}

type watchCtx struct{ DefaultCtx }

// Route reads by name. If the watcher called it, that would wait for the lock of its own report.
func (c *watchCtx) Route() *Route { c.Get("X-Route"); return c.DefaultCtx.Route() }

// Test_RequestWatch pins what the watcher of an app is told, and that it is not told about reads and binds unless it is
// certain which handler of the route runs. That is not so after a Next has returned, in the ErrorHandler and in a hook.
func Test_RequestWatch(t *testing.T) {
	t.Parallel()
	type page struct {
		Page int `query:"page"`
	}
	look := func(c Ctx) error {
		err := c.Bind().Query(&page{})
		c.Get("X-Look")
		return err
	}
	config := Config{ErrorHandler: func(c Ctx, err error) error {
		c.Get("X-Failed")
		if errors.Is(err, ErrGone) {
			c.Path("/json")
			return c.RestartRouting()
		}
		return DefaultErrorHandler(c, err)
	}}
	const seen, bound, guarded = "/ read header X-Look as string in handler 0", "/ bind *fiber.page from query in handler 0", "/ read header X-Key as string in handler 1"
	for target, want := range map[string][]string{
		"/reads/7": {
			bound, seen, guarded,
			"/reads/:id read uri id as int in handler 1", "/reads/:id read query page as string in handler 1", "/reads/:id read query page as uint8 in handler 1",
			"/reads/:id read header X-Tenant as string in handler 1", "/reads/:id read header X-Limit as bool in handler 1", "/reads/:id read cookie theme as string in handler 1",
			"/reads/:id read form title as string in handler 1", "/reads/:id read file avatar as *multipart.FileHeader in handler 1", "/reads/:id respond 200 with <nil>",
		},
		"/json":     {bound, seen, guarded, "/json encode 1 after <nil>", "/json encode map[n:1] after 1", "/json respond 201 with map[n:1]"},
		"/fails":    {bound, seen, guarded, "/fails respond 418 with <nil>"},
		"/panics":   {bound, seen, guarded, "/panics respond 500 with <nil>"},
		"/refused":  {bound, seen, guarded, "/ respond 401 with <nil>"},
		"/nope":     {bound, seen, guarded},
		"/old":      {bound, seen, guarded}, // the route of the new path is in front of the handler that rewrites it
		"/restarts": {bound, seen, guarded, "/restarts read query first as string in handler 0", bound, seen, guarded, "/json encode 1 after <nil>", "/json encode map[n:1] after 1", "/json respond 201 with map[n:1]"},
		"/gone":     {bound, seen, guarded, "/gone read query first as string in handler 0", bound, seen, guarded, "/json encode 1 after <nil>", "/json encode map[n:1] after 1", "/json respond 201 with map[n:1]"},
		"/teapot":   {bound, seen, guarded, "/teapot read query late as string in handler 0", "/teapot respond 418 with <nil>"},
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
				var core *DefaultCtx
				requestwatch.Attach[Ctx, BindData](app, log)
				requestwatch.Attach[Ctx, BindData](app, &watchLog{})
				require.Same(t, log, requestwatch.Of(app), "an app keeps its first watcher")
				app.Hooks().OnBind(func(c Ctx, _ BindData) { c.Get("X-Hook") })
				app.Use(func(c Ctx) (err error) { //nolint:nonamedreturns // set once a handler panicked
					core = lockWatched(c)
					core.watched.mu.Unlock()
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
				app.Get("/gone", func(c Ctx) error {
					c.Query("first")
					err := c.App().ErrorHandler(c, ErrGone) // restarts the routing
					c.Query("late")
					return err
				})
				app.Get("/teapot", func(c Ctx) error { err := c.App().ErrorHandler(c, ErrTeapot); c.Query("late"); return err })
				app.Get("/new", func(c Ctx) error { return c.SendStatus(StatusOK) })
				app.Use("/old", func(c Ctx) error { c.Path("/new"); return c.Next() })
				if resp, err := app.Test(httptest.NewRequest(MethodGet, target, http.NoBody)); assert.NoError(t, err) {
					apptest.Body(t, resp)
				}
				require.Equal(t, want, log.lines)
				require.Zero(t, core.watched.note, "a context in the pool must not hold on to what was sent")
			})
		}
	}
	require.Nil(t, requestwatch.Of(New()))
}

// Test_RequestWatch_Abandoned pins what is reported if a handler abandons the context and lets the chain go on in a
// goroutine: nothing that could be wrong while the request ends, and then what the handlers of the chain read. The race
// detector shows whether the two goroutines get in each other's way. That depends on their timing, hence the repetition.
func Test_RequestWatch_Abandoned(t *testing.T) {
	t.Parallel()
	for i := range 20 {
		app, log := New(), &watchLog{}
		requestwatch.Attach[Ctx, BindData](app, log)
		started := make(chan struct{})
		app.Use(func(c Ctx) error {
			c.Abandon()
			reader, writer := io.Pipe()
			go func() {
				err := c.Next()
				c.Query("late")
				_ = writer.CloseWithError(err) //nolint:errcheck // always nil
			}()
			if i%2 == 0 {
				<-started
			}
			return c.SendStream(reader)
		})
		app.Get("/x", func(c Ctx) error {
			close(started)
			core, ok := c.(*DefaultCtx)
			for ok && !core.watched.isReleased.Load() {
				time.Sleep(time.Microsecond)
			}
			c.Query("page")
			return nil
		})
		apptest.Expect(t, app, "/x", StatusOK)
		require.Equal(t, []string{"/x read query page as string in handler 0"}, log.lines)
	}
}

// Test_RequestWatch_ReusedWhileReading pins that a context can be reused while a goroutine that a handler left behind
// still reads with it. Unlocking a mutex that was reset ends the process.
func Test_RequestWatch_ReusedWhileReading(t *testing.T) {
	t.Parallel()
	app := New()
	requestwatch.Attach[Ctx, BindData](app, &watchLog{})
	core := lockWatched(app.AcquireCtx(&fasthttp.RequestCtx{}))
	core.Reset(&fasthttp.RequestCtx{})
	core.watched.mu.Unlock()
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

// Test_RequestWatch_HoldsValue pins when the body of a response counts as the value that was encoded for it.
func Test_RequestWatch_HoldsValue(t *testing.T) {
	t.Parallel()
	app := New()
	requestwatch.Attach[Ctx, BindData](app, &watchLog{})
	c := apptest.Ctx(t, app)
	require.False(t, requestwatch.HoldsValue(c), "nothing was encoded")
	c.Response().SetBodyString("value")
	core := lockWatched(c)
	core.watched.note.SetBody(c.Response().Body())
	core.watched.mu.Unlock()
	require.True(t, requestwatch.HoldsValue(c))
	copy(c.Response().Body(), "other")
	require.False(t, requestwatch.HoldsValue(c), "a handler wrote to the body")
	requestwatch.Recoded(c)
	require.True(t, requestwatch.HoldsValue(c), "the same value in another coding")
	c.Response().SetBodyStream(strings.NewReader("other"), -1)
	requestwatch.Recoded(c)
	require.False(t, requestwatch.HoldsValue(c), "a stream is not read")
	plain := apptest.Ctx(t, New())
	requestwatch.Recoded(plain)
	require.False(t, requestwatch.HoldsValue(plain), "an app without a watcher")
}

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
