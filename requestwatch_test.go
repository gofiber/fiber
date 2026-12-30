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

func (w *watchLog) Bind(c Ctx, handler int, bind requestwatch.Bind) {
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
// certain which handler of the route runs. That is not so after a Next has returned and in the ErrorHandler.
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
				requestwatch.Attach[Ctx](app, log)
				requestwatch.Attach[Ctx](app, &watchLog{})
				require.Same(t, log, requestwatch.Of(app), "an app keeps its first watcher")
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
		requestwatch.Attach[Ctx](app, log)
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
	requestwatch.Attach[Ctx](app, &watchLog{})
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

// wrapperCtx wraps a context as a combine group does.
type wrapperCtx struct{ Ctx }

func (w *wrapperCtx) Wrapped(requestwatch.Token) Ctx { return w.Ctx }

// Test_RequestWatch_HoldsValue pins when the body of a response counts as the value that was encoded for it.
func Test_RequestWatch_HoldsValue(t *testing.T) {
	t.Parallel()
	app := New()
	requestwatch.Attach[Ctx](app, &watchLog{})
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
	require.True(t, requestwatch.HoldsValue(&wrapperCtx{c}), "asked with the context of a combine group")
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
	requestwatch.Attach[Ctx](app, &watchLog{})
	fctx := &fasthttp.RequestCtx{}
	fctx.Request.SetRequestURI("/?page=8")
	fctx.Request.Header.Set("X-Limit", "9")
	mock := &mockCtx{app: app, req: apptest.CtxFor(t, app, fctx).Req(), fctx: fctx}
	require.Equal(t, 7, Params[int](&mockCtx{}, "id"))
	require.Equal(t, 7, Params[int](&looseCtx{}, "id"))
	require.Equal(t, 8, Query[int](mock, "page"))
	require.Equal(t, 9, GetReqHeader[int](mock, "X-Limit"))
}

// bindLog is a watcher that keeps the binds it is told about.
type bindLog struct {
	watchLog
	binds []requestwatch.Bind
}

func (w *bindLog) Bind(_ Ctx, _ int, bind requestwatch.Bind) { w.binds = append(w.binds, bind) }

// bindsOf returns the binds that the watcher of app is told about while handler runs.
func bindsOf(t *testing.T, app *App, handler Handler) []requestwatch.Bind {
	t.Helper()
	log := &bindLog{}
	requestwatch.Attach[Ctx](app, log)
	app.Post("/", handler)
	apptest.Expect(t, app, apptest.Req(MethodPost, "/"), StatusOK)
	return log.binds
}

// Test_RequestWatch_BindSources binds, with each Bind method, a request that fills every source with a JSON body. A bind
// is reported before it decodes anything, so the body formats that fail on that body are reported all the same.
func Test_RequestWatch_BindSources(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		bind      func(b *Bind, out any) error
		name      string
		source    string // "" for a method that reports nothing
		mediaType string
	}{
		{name: "Header", bind: (*Bind).Header, source: BindSourceHeader},
		{name: "Cookie", bind: (*Bind).Cookie, source: BindSourceCookie},
		{name: "Query", bind: (*Bind).Query, source: BindSourceQuery},
		{name: "URI", bind: (*Bind).URI, source: BindSourceURI},
		{name: "Body once, not again as JSON", bind: (*Bind).Body, source: BindSourceBody},
		{name: "JSON", bind: (*Bind).JSON, source: BindSourceBody, mediaType: MIMEApplicationJSON},
		{name: "XML", bind: (*Bind).XML, source: BindSourceBody, mediaType: MIMEApplicationXML},
		{name: "Form", bind: (*Bind).Form, source: BindSourceBody, mediaType: MIMEApplicationForm},
		{name: "CBOR", bind: (*Bind).CBOR, source: BindSourceBody, mediaType: MIMEApplicationCBOR},
		{name: "MsgPack", bind: (*Bind).MsgPack, source: BindSourceBody, mediaType: MIMEApplicationMsgPack},
		{name: "All once, not again for each source it binds", bind: (*Bind).All, source: requestwatch.SourceAll},
		{name: "RespHeader not", bind: (*Bind).RespHeader},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out struct {
				Name string `json:"name" query:"name"`
			}
			var err error
			binds := bindsOf(t, New(), func(c Ctx) error {
				bindTestAllRequest().ApplyTo(c)
				err = tc.bind(c.Bind(), &out)
				return nil
			})
			var want []requestwatch.Bind
			if tc.source != "" {
				want = []requestwatch.Bind{{Out: &out, Source: tc.source, MediaType: tc.mediaType}}
			}
			require.Equal(t, want, binds, "the bind returned %v", err)
		})
	}
}

// Auto handling stays on for the later binds of the request until it is turned off, and a report has it as it is then.
func Test_RequestWatch_BindAutoHandling(t *testing.T) {
	t.Parallel()
	var out struct{}
	binds := bindsOf(t, New(), func(c Ctx) error {
		return errors.Join(c.Bind().WithAutoHandling().Header(&out), c.Bind().Query(&out), c.Bind().WithoutAutoHandling().Query(&out))
	})
	require.Equal(t, []requestwatch.Bind{
		{Out: &out, Source: BindSourceHeader, AutoHandling: true},
		{Out: &out, Source: BindSourceQuery, AutoHandling: true},
		{Out: &out, Source: BindSourceQuery},
	}, binds)
}

// contextBinder is a custom binder for text/json that binds the body as JSON with the context it receives, and
// panics instead when panics is set.
type contextBinder struct{ panics bool }

func (*contextBinder) Name() string        { return "context" }
func (*contextBinder) MIMETypes() []string { return []string{"text/json"} }

func (b *contextBinder) Parse(c Ctx, out any) error {
	if b.panics {
		panic("parse")
	}
	return c.Bind().JSON(out)
}

// Body reports its call once when it runs a custom binder, and not what the binder binds with the context. Custom does
// not report, so that is reported. The reports resume after a binder that panics.
func Test_RequestWatch_CustomBinder(t *testing.T) {
	t.Parallel()
	binder := &contextBinder{}
	app := New()
	app.RegisterCustomBinder(binder)
	var out struct {
		ID int `json:"id"`
	}
	binds := bindsOf(t, app, func(c Ctx) error {
		c.Request().Header.SetContentType("text/json")
		c.Request().SetBody([]byte(`{"id":1}`))
		err := errors.Join(c.Bind().Body(&out), c.Bind().Custom("context", &out))
		binder.panics = true
		assert.PanicsWithValue(t, "parse", func() { _ = c.Bind().Body(&out) }) //nolint:errcheck // it panics
		return errors.Join(err, c.Bind().Query(&out))
	})
	require.Equal(t, 1, out.ID, "the binder's own bind fills the struct")
	require.Equal(t, []requestwatch.Bind{
		{Out: &out, Source: BindSourceBody},
		{Out: &out, Source: BindSourceBody, MediaType: MIMEApplicationJSON},
		{Out: &out, Source: BindSourceBody},
		{Out: &out, Source: BindSourceQuery},
	}, binds)
}

// A source that panics inside All, whose panic the caller recovers, leaves the later binds of the request reported, and
// validated.
func Test_RequestWatch_BindAllPanics(t *testing.T) {
	t.Parallel()
	var out struct{}
	binds := bindsOf(t, New(Config{JSONDecoder: func([]byte, any) error { panic("decoder") }}), func(c Ctx) error {
		c.Request().Header.SetContentType(MIMEApplicationJSON)
		c.Request().SetBody([]byte(`{}`))
		assert.PanicsWithValue(t, "decoder", func() { _ = c.Bind().All(&out) }) //nolint:errcheck // it panics
		assert.False(t, c.Bind().ValidationSkipped(), "All turned validation off for its sources only")
		return c.Bind().Query(&out)
	})
	require.Equal(t, []requestwatch.Bind{{Out: &out, Source: requestwatch.SourceAll}, {Out: &out, Source: BindSourceQuery}}, binds)
}
