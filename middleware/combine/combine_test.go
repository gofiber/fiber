package combine_test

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
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/answer/answertest"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/bodystream"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/filestream"
	"github.com/gofiber/fiber/v3/internal/handlergroup"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/internal/requestwatch"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/fiber/v3/middleware/basicauth"
	"github.com/gofiber/fiber/v3/middleware/combine"
	"github.com/gofiber/fiber/v3/middleware/encryptcookie"
	"github.com/gofiber/fiber/v3/middleware/keyauth"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/session"
	"github.com/gofiber/fiber/v3/middleware/timeout"
)

// grant is the handler behind a group.
func grant(c fiber.Ctx) error { return c.SendString("granted") }

// pass is a method that lets every request through.
func pass(c fiber.Ctx) error { return c.Next() }

// then returns a method that runs handler and lets the request through.
func then(handler fiber.Handler) fiber.Handler {
	return func(c fiber.Ctx) error { return errors.Join(handler(c), c.Next()) }
}

// refuse returns a method that refuses every request with a 401 and name as the body, and leaves name in the Locals.
func refuse(name string) fiber.Handler {
	return func(c fiber.Ctx) error {
		c.Locals("value", name)
		return c.Status(fiber.StatusUnauthorized).SendString(name)
	}
}

// challenge returns a method that answers with status and asks for each of challenges, for the server and for a proxy.
func challenge(status int, challenges ...string) fiber.Handler {
	return func(c fiber.Ctx) error {
		for _, line := range challenges {
			c.Response().Header.Add(fiber.HeaderWWWAuthenticate, line)
			c.Response().Header.Add(fiber.HeaderProxyAuthenticate, line)
		}
		return c.SendStatus(status)
	}
}

// returns makes a method that only returns err.
func returns(err error) fiber.Handler { return func(fiber.Ctx) error { return err } }

// abandon keeps the context out of the pool, as a middleware does for a goroutine that reads it later.
func abandon(c fiber.Ctx) error {
	c.Abandon()
	return nil
}

// to sends the request to the route of path, and goes on if that returns an error, as it does if there is no route.
func to(path string) fiber.Handler {
	return func(c fiber.Ctx) error {
		c.Path(path)
		if err := c.RestartRouting(); err == nil {
			return nil
		}
		return c.Next()
	}
}

// customCtx is the context of an app that brings its own. It is not comparable, keeps the context of c.Context() in a
// field instead of a user value, and counts the calls of its Next. If it is a trap, Next does nothing else.
type customCtx struct {
	fiber.CustomCtx
	ctx   *context.Context
	calls *int
	_     []string
	trap  bool
}

func (c customCtx) Context() context.Context       { return *c.ctx }
func (c customCtx) SetContext(ctx context.Context) { *c.ctx = ctx }

func (c customCtx) Next() error {
	*c.calls++
	if c.trap {
		return nil
	}
	return c.CustomCtx.Next()
}

// An app can have its context as a value or as a pointer.
func value(c customCtx) fiber.CustomCtx   { return c }
func pointer(c customCtx) fiber.CustomCtx { return &c }

func customApp(calls *int, kind func(customCtx) fiber.CustomCtx) *fiber.App {
	return fiber.NewWithCustomCtx(func(app *fiber.App) fiber.CustomCtx {
		return kind(customCtx{CustomCtx: fiber.NewDefaultCtx(app), ctx: new(context.Background()), calls: calls})
	})
}

// Any is Go's || and All is its &&: the same methods run, in the same order, and the last one that ran decides. If it
// passes, the answer is that of the handler behind the group, which returns an error here. The rules with a group in a
// group are the ones where @fastify/auth forgot a failed check (CVE-2026-92087).
func Test_Rules(t *testing.T) {
	t.Parallel()
	var (
		passing int    // a bit for each method that passes
		ran     string // the names of the methods that ran
	)
	method := func(name string, bit int) (fiber.Handler, func() bool) {
		passes := func() bool {
			ran += name
			return passing&bit != 0
		}
		return func(c fiber.Ctx) error {
			if passes() {
				return c.Next()
			}
			return refuse(name)(c)
		}, passes
	}
	a, isA := method("a", 1)
	b, isB := method("b", 2)
	c, isC := method("c", 4)
	d, isD := method("d", 8)
	for i, rule := range []struct {
		group  fiber.Handler
		passes func() bool
	}{
		{combine.Any(combine.Any(a), b, c), func() bool { return isA() || isB() || isC() }},
		{combine.All(combine.All(a), b, c), func() bool { return isA() && isB() && isC() }},
		{combine.Any(a, combine.All(b, c)), func() bool { return isA() || isB() && isC() }},
		{combine.Any(combine.All(a, b), c), func() bool { return isA() && isB() || isC() }},
		{combine.All(a, combine.Any(b, c)), func() bool { return isA() && (isB() || isC()) }},
		{combine.All(combine.Any(a, b), c), func() bool { return (isA() || isB()) && isC() }},
		{combine.Any(combine.All(combine.Any(a, b), c), d), func() bool { return (isA() || isB()) && isC() || isD() }},
		{combine.All(combine.Any(combine.All(a, b), c), d), func() bool { return (isA() && isB() || isC()) && isD() }},
	} {
		// Handlers in front of the group and behind it can abandon the context and go on, as the sse middleware does.
		for _, around := range []fiber.Handler{pass, then(abandon)} {
			app := fiber.New()
			app.Get("/", around, rule.group, around, returns(fiber.ErrBadGateway))
			for passing = range 16 {
				ran = ""
				status, body := fiber.StatusBadGateway, "Bad Gateway"
				if !rule.passes() {
					status, body = fiber.StatusUnauthorized, ran[len(ran)-1:]
				}
				want := ran
				ran = ""
				apptest.ExpectBody(t, app, "/", status, body)
				require.Equal(t, want, ran, "rule %d, passing %04b", i, passing)
			}
		}
	}
}

// The c.Next() of a method leads into the group, however the method reaches it. Some methods of the context return it
// or call a handler with it. The group has to cover each of them, or that c.Next() would skip the checks after it.
func Test_Next(t *testing.T) {
	t.Parallel()
	formats := []fiber.ResFmt{{MediaType: "text/plain", Handler: pass}} // shared by all requests
	ways := map[string]fiber.Handler{
		"wrapper":        func(c fiber.Ctx) error { return struct{ fiber.Ctx }{c}.Next() },
		"HTTPMiddleware": adaptor.HTTPMiddleware(func(next http.Handler) http.Handler { return next }),
		"Ctx.Status":     func(c fiber.Ctx) error { return c.Status(fiber.StatusOK).Next() },
		"Ctx.Type":       func(c fiber.Ctx) error { return c.Type("txt").Next() },
		"Ctx.Format":     func(c fiber.Ctx) error { return c.Format(formats...) },
		"Res.Status":     func(c fiber.Ctx) error { return c.Res().Status(fiber.StatusOK).Next() },
		"Res.Type":       func(c fiber.Ctx) error { return c.Res().Type("txt").Next() },
		"Res.Format":     func(c fiber.Ctx) error { return c.Res().Format(formats...) },
	}
	// leads reports whether a value of typ is a context, or holds a function that takes one.
	var leads func(typ reflect.Type) bool
	leads = func(typ reflect.Type) bool {
		var parts []reflect.Type
		switch typ.Kind() {
		case reflect.Slice:
			parts = append(parts, typ.Elem())
		case reflect.Struct:
			for field := range typ.Fields() {
				parts = append(parts, field.Type)
			}
		case reflect.Func:
			parts = slices.AppendSeq(slices.Collect(typ.Ins()), typ.Outs())
		default:
			return typ == reflect.TypeFor[fiber.Ctx]()
		}
		return slices.ContainsFunc(parts, leads)
	}
	for _, typ := range []reflect.Type{
		reflect.TypeFor[fiber.Ctx](), reflect.TypeFor[fiber.Req](), reflect.TypeFor[fiber.Res](),
	} {
		for method := range typ.Methods() {
			if method.IsExported() && leads(method.Type) {
				require.Contains(t, ways, typ.Name()+"."+method.Name, "the member type has to cover this method")
			}
		}
	}
	never := func(fiber.Ctx) error {
		t.Error("the check was skipped")
		return nil
	}
	for name, way := range ways {
		for _, app := range []*fiber.App{fiber.New(), customApp(new(int), value)} {
			app.Get("/checks/"+name, combine.All(combine.Any(combine.All(way, pass), never), refuse("check")), never)
			apptest.ExpectBody(t, app, "/checks/"+name, fiber.StatusUnauthorized, "check")
			// The groups above would hide a way that leads out of the innermost one, since the next group still stops it.
			app.Get("/alone/"+name, combine.All(way, refuse("check")), never)
			apptest.ExpectBody(t, app, "/alone/"+name, fiber.StatusUnauthorized, "check")
			app.Get("/passes/"+name, combine.Any(refuse("first"), way), grant)
			apptest.ExpectBody(t, app, "/passes/"+name, fiber.StatusOK, "granted")
		}
	}
}

// A group runs with every kind of context, and the handlers behind it get the one that it got.
func Test_Contexts(t *testing.T) {
	t.Parallel()
	calls := 0
	methods := combine.Any(refuse("first"), combine.All(pass, combine.All(pass)))
	// openapi.Learn needs the context that the group got.
	unwraps := func(c fiber.Ctx) error {
		wrapper, ok := c.(requestwatch.Wrapper[fiber.Ctx])
		require.True(t, ok)
		require.Equal(t, c.Locals("type"), fmt.Sprintf("%T", wrapper.Wrapped(requestwatch.Token{})))
		return c.Next()
	}
	for _, own := range []struct {
		app   *fiber.App
		kind  func(customCtx) fiber.CustomCtx
		calls int
	}{{fiber.New(), value, 0}, {customApp(&calls, value), value, 1}, {customApp(&calls, pointer), pointer, 1}} {
		own.app.Get("/", func(c fiber.Ctx) error {
			calls = 0
			c.Locals("type", fmt.Sprintf("%T", c))
			return combine.All(unwraps, methods, pass)(c)
		}, func(c fiber.Ctx) error {
			require.Equal(t, c.Locals("type"), fmt.Sprintf("%T", c))
			require.Equal(t, own.calls, calls, "the Next of a custom context runs once the whole group has passed")
			return grant(c)
		})
		apptest.ExpectBody(t, own.app, "/", fiber.StatusOK, "granted")

		// A second context for the request runs its Next each time the whole group has passed.
		passes := 0
		check := func(c fiber.Ctx) error { return []fiber.Handler{pass, pass, refuse("last")}[passes](c) }
		for i, tc := range []struct {
			group          fiber.Handler
			status, passes int
		}{
			{combine.All(then(then(pass)), methods, check), fiber.StatusUnauthorized, 2}, // calls c.Next() three times
			{combine.Any(refuse("first"), pass, refuse("last")), fiber.StatusOK, 1},
			{combine.Any(challenge(fiber.StatusBadGateway), pass), fiber.StatusOK, 1},
		} {
			path := "/" + strconv.Itoa(i)
			own.app.Get(path, func(c fiber.Ctx) error {
				passes = 0
				ctx, ok := c.(fiber.CustomCtx)
				require.True(t, ok)
				return tc.group(own.kind(customCtx{CustomCtx: ctx, ctx: new(c.Context()), calls: &passes, trap: true}))
			})
			apptest.Expect(t, own.app, path, tc.status)
			require.Equal(t, tc.passes, passes, path)
		}
	}

	// A net/http handler that is made of Fiber's has a context without a route.
	w := httptest.NewRecorder()
	adaptor.FiberHandlerFunc(combine.All(methods, grant))(w, httptest.NewRequest(http.MethodGet, "/", http.NoBody))
	require.Equal(t, "granted", w.Body.String())
}

type ctxKey struct{}

// set changes everything that Any undoes. The settings of the context are the exception: package fiber tests each of
// them, so the messages of Redirect stand for all.
func set(value string) fiber.Handler {
	return func(c fiber.Ctx) error {
		// fasthttp keeps some of the fields apart from the others.
		for _, field := range []string{"X-Value", "Server", "Content-Encoding", "WWW-Authenticate"} {
			c.Set(field, value)
		}
		c.Cookie(&fiber.Cookie{Name: "value", Value: value})
		c.Locals("value", value)
		c.SetContext(context.WithValue(c.Context(), ctxKey{}, value))
		c.Redirect().With("value", value)
		c.Response().ImmediateHeaderFlush, c.Response().SkipBody = true, true
		return c.Status(fiber.StatusAccepted).SendString(value)
	}
}

// The answer is the same as with the methods that decided on the route itself: All runs its handlers as a route does,
// each inside the c.Next() of the one before it, and a method that refused in Any leaves no trace on the request.
func Test_AnswersAsARoute(t *testing.T) {
	t.Parallel()
	trace := func(name string, next fiber.Handler) fiber.Handler {
		return func(c fiber.Ctx) error {
			c.Append("X-Trace", name+" in")
			err := next(c)
			c.Append("X-Trace", fmt.Sprint(name, " out: ", err, c.Locals("value"), c.Response().SkipBody))
			c.Response().SkipBody = false // so that there is a body to compare
			return err
		}
	}
	show := func(c fiber.Ctx) error {
		resp, value := c.Response(), c.Context().Value(ctxKey{})
		c.Append("X-Trace", fmt.Sprint(resp.StatusCode(), resp.ImmediateHeaderFlush, c.Locals("value"), value))
		return c.Redirect().To("/")
	}
	answerOf := func(app *fiber.App, path string) []any {
		resp := apptest.Do(t, app, path)
		resp.Header.Del(fiber.HeaderDate)
		return []any{resp.StatusCode, resp.Header, apptest.Body(t, resp)}
	}
	for name, tc := range map[string]struct{ refused, last fiber.Handler }{
		"changes": {set("refused"), pass},
		"removals": {func(c fiber.Ctx) error {
			c.Response().Reset()
			if value := c.Locals("value"); value != nil {
				c.Locals("other", value) // takes the place of the one that is removed
				c.RequestCtx().RemoveUserValue("value")
			}
			return fiber.ErrForbidden
		}, pass},
		"stream":  {func(c fiber.Ctx) error { return c.SendStream(strings.NewReader("refused")) }, pass},
		"session": {combine.All(session.New(), refuse("no user")), pass},
		"refusal": {refuse("first"), refuse("last")},
		"mistake": {refuse("first"), func(c fiber.Ctx) error { return c.Format(fiber.ResFmt{MediaType: "text/html"}) }},
		"error": {combine.All(pass, func(c fiber.Ctx) error {
			return c.App().ErrorHandler(c, c.Next()) // as middleware/logger does
		}, returns(fiber.ErrForbidden)), returns(fiber.ErrBadGateway)},
	} {
		a, b := trace("a", pass), trace("b", tc.last)
		group := combine.Any([]fiber.Handler{tc.refused, tc.refused, combine.All(a, b)}...)
		for _, app := range []*fiber.App{fiber.New(), customApp(new(int), pointer)} {
			sub := fiber.New(fiber.Config{ErrorHandler: fiber.DefaultErrorHandler})
			for i, front := range []fiber.Handler{trace("front", pass), trace("front", then(set("outer")))} {
				sub.Get("/"+strconv.Itoa(i), front, a, b, show)
				sub.Get("/group/"+strconv.Itoa(i), front, group, show)
			}
			app.Use("/", sub)
			// This one is on the same path, and would answer an error if the context lost track of the route.
			app.Use("/", fiber.New(fiber.Config{ErrorHandler: func(fiber.Ctx, error) error { return nil }}))
			for _, path := range []string{"/0", "/1"} {
				require.Equal(t, answerOf(app, path), answerOf(app, "/group"+path), name)
			}
		}
	}
}

// If every method refused, the client gets the answer of the last one, and learns every way to authenticate. An outage
// must not look like bad credentials, so the answer of the last method that failed is sent in place of a refusal.
func Test_Any_Answer(t *testing.T) {
	t.Parallel()
	a := challenge(407, "A", "B")
	lower := func(field string) fiber.Handler {
		return func(c fiber.Ctx) error {
			c.Response().Header.DisableNormalizing()
			c.Set(field, "C")
			return c.SendStatus(fiber.StatusUnauthorized)
		}
	}
	eachLower := combine.Any(lower("www-authenticate"), lower("proxy-authenticate"))
	written := func(c fiber.Ctx) error { return c.Status(500).SendString("no key server") }
	file := func(c fiber.Ctx) error { return c.Status(502).SendFile("../../.github/testdata/index.html") }
	zipped, route := func(c fiber.Ctx) error {
		c.Request().Header.Set(fiber.HeaderAcceptEncoding, "gzip")
		return c.Status(502).SendFile("../../.github/testdata/testRoutes.json", fiber.SendFile{Compress: true})
	}, fiber.New()
	route.Get("/", zipped)
	wrapped := func(err error) fiber.Handler { return returns(fmt.Errorf("keys: %w", err)) }
	stream := func(length, declared int) fiber.Handler {
		return func(c fiber.Ctx) error {
			c.Set(fiber.HeaderContentEncoding, "x-test")
			return c.Status(fiber.StatusBadGateway).SendStream(strings.NewReader(strings.Repeat("x", length)), declared)
		}
	}
	front := then(stream(13, 13))
	sends := func(stream io.Reader) fiber.Handler {
		return func(c fiber.Ctx) error { return c.Status(fiber.StatusBadGateway).SendStream(stream, 13) }
	}
	// Reading from a pipe can take forever, and an *os.File can be the end of one.
	pipe, writer, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	// The context is abandoned when the group closes the body stream of abandons. The answer has lost its body by then.
	abandons := func(c fiber.Ctx) error {
		c.Locals("closer", closer(func() {}))
		c.Status(fiber.StatusUnauthorized).Response().SetBodyStream(struct {
			io.Reader
			closer
		}{strings.NewReader("refused"), c.Abandon}, -1)
		return nil
	}
	// between has method answer between a failure and a refusal.
	between := func(method fiber.Handler) fiber.Handler {
		return combine.Any(returns(fiber.ErrGatewayTimeout), method, challenge(401, "A"))
	}
	// An outage stays one even if the ErrorHandler answers it with a 401, as this one does with every error.
	app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
		defer c.Status(fiber.StatusUnauthorized)
		return fiber.DefaultErrorHandler(c, err)
	}})
	for _, tc := range []struct {
		path             string
		group            fiber.Handler
		challenges, body string
		status           int
	}{
		{"/written", between(written), "A", "no key server", 500},
		{"/file", between(file), "A", "<p>Hello, Fiber!</p>", 502},
		{"/compressed-file", between(zipped), "A", apptest.Body(t, apptest.Do(t, route, "/")), 502},
		{"/own-error", between(returns(errors.New("own error"))), "A", "own error", 401},
		{"/wrapped-error", between(wrapped(fiber.ErrBadGateway)), "A", "keys: Bad Gateway", 401},
		{"/nil-error", between(returns((*fiber.Error)(nil))), "A", "Internal Server Error", 401},
		{"/wrapped-refusal", between(wrapped(fiber.ErrForbidden)), "A", "Gateway Timeout", 401},
		{"/stream", between(stream(13, 13)), "A", strings.Repeat("x", 13), 502},
		// fasthttp cannot set these aside while the next method runs, so they are sent without a body.
		{"/stream-of-any-length", between(stream(13, -1)), "A", "", 502},
		{"/stream-too-long", between(stream(1<<20, 1<<20)), "A", "", 502},
		{"/stream-cut-short", between(stream(13, 100)), "A", "", 502},
		{"/stream-that-stalls", between(sends(pipe)), "A", "", 502},
		{"/stream-in-a-buffer", between(sends(bytes.NewBufferString("no key server"))), "A", "no key server", 502},
		{"/stream-of-bytes", between(sends(bytes.NewReader([]byte("no key server")))), "A", "no key server", 502},
		{"/stream-abandons", combine.Any(abandons, pass), "", "", 401},
		{"/stream-abandons-last", combine.Any(returns(fiber.ErrBadGateway), abandons), "", "", 401},
		{"/stream-in-front", combine.All(front, combine.Any(a, pass), returns(nil)), "", "", 502},
		{"/stream-kept", combine.All(front, combine.Any(pass, a), returns(nil)), "", strings.Repeat("x", 13), 502},
		// These come last, so that they would get an answer that an earlier request left behind.
		{"/failures", combine.Any(a, challenge(503), challenge(502, "D")), "A B D", "Bad Gateway", 502},
		{"/refusals", combine.Any(combine.Any(a, eachLower), challenge(403, "B", "D")), "A B C D", "Forbidden", 403},
		{"/returned", combine.Any(a, returns(fiber.ErrForbidden)), "A B", "Forbidden", 401},
	} {
		app.Get(tc.path, func(c fiber.Ctx) error {
			err := c.Next()
			// Another goroutine may use the Locals once the context is abandoned, so the group leaves them alone.
			c.RequestCtx().VisitUserValuesAll(func(_, value any) {
				require.NotContains(t, fmt.Sprintf("%T", value), "combine.", tc.path)
			})
			return err
		}, tc.group)
		header := apptest.ExpectBody(t, app, tc.path, tc.status, tc.body).Header
		require.Equal(t, tc.challenges, strings.Join(header.Values(fiber.HeaderWWWAuthenticate), " "), tc.path)
		require.Equal(t, tc.challenges, strings.Join(header.Values(fiber.HeaderProxyAuthenticate), " "), tc.path)
		require.Equal(t, strings.HasPrefix(tc.body, "x"), header.Get(fiber.HeaderContentEncoding) == "x-test", tc.path)
	}
	head := apptest.Do(t, app, apptest.Req(fiber.MethodHead, "/stream-in-front")).Header
	require.Empty(t, head.Get(fiber.HeaderContentLength), "the length of a body that a GET does not get")
}

// closer is called when it is closed.
type closer func()

func (c closer) Close() error {
	c()
	return nil
}

// fasthttp closes the Locals that are an io.Closer once the response was sent. If Any takes one off the request, it is
// still closed at that point, and no earlier. If it had replaced another one, only the one that is put back is closed,
// since closing it may close the one it replaced too, as with the list of session IDs that the session stores keep.
func Test_Any_ClosesLocals(t *testing.T) {
	t.Parallel()
	var closed []string
	logs := func(names ...string) closer { return func() { closed = append(closed, names...) } }
	shared := logs("shared") // one that every method stores
	// store returns a method that stores closers in place of another one and of a string, and under two new keys, nil
	// and key. The latter cannot be looked up again, so that closer stays on the request. The method answers with a
	// stream that stores one more closer when it is closed.
	store := func(name string, key any, err error) fiber.Handler {
		return func(c fiber.Ctx) error {
			c.SetContext(context.WithValue(c.Context(), ctxKey{}, name))
			c.Locals("state", name)
			c.Locals("closer", logs(name, "outer"))
			c.Locals("shared", shared)
			for _, key := range []any{"string", nil, key} {
				c.RequestCtx().SetUserValue(key, logs(fmt.Sprint(name, " ", key)))
			}
			c.Response().SetBodyStream(struct {
				io.Reader
				closer
			}{strings.NewReader(name), func() { c.RequestCtx().SetUserValue("late", logs(name+" late")) }}, -1)
			return err
		}
	}
	app := customApp(new(int), pointer)
	app.Use(func(c fiber.Ctx) error {
		first := any(factKey{})
		if c.Path() == "/fails" {
			first = []string{"first"} // a key that cannot be looked up
		}
		c.RequestCtx().ResetUserValues() // Fiber stores one too if a test uses a timeout
		c.RequestCtx().SetUserValue(first, "outer")
		c.Locals("closer", logs("outer"))
		c.Locals("state", "outer")
		c.Locals("string", "outer")
		err := c.Next()
		// fasthttp moves the last value to the place of the one that is removed, so it closes that one first.
		c.RequestCtx().RemoveUserValue(factKey{})
		return err
	})
	app.Get("/passes", combine.Any(
		combine.Any(store("a", []int{1}, nil), store("b", [1]any{[]int{1}}, nil)), store("c", math.NaN(), nil),
		then(func(c fiber.Ctx) error {
			c.Locals("shared", shared)
			return nil
		}),
	), func(c fiber.Ctx) error {
		require.Empty(t, closed, "closed while the request goes on")
		require.Equal(t, "outer", c.Locals(factKey{}))
		other, _ := fiber.CopyCtx(c).Ctx()
		other.RequestCtx().VisitUserValuesAll(func(_, value any) {
			require.NotContains(t, fmt.Sprintf("%T", value), "combine.", "a copy may outlive the request")
		})
		return grant(c)
	})
	// What a failed method stored stays with its answer, except for what is closed here.
	app.Get("/fails", func(c fiber.Ctx) error {
		err := c.Next()
		require.Equal(t, "failed", c.Context().Value(ctxKey{}))
		require.Equal(t, []any{"failed", "outer", nil}, []any{c.Locals("state"), c.Locals("string"), c.Locals(nil)})
		return err
	}, combine.Any(store("failed", []int{1}, fiber.ErrBadGateway), store("last", math.NaN(), nil)))

	apptest.ExpectBody(t, app, "/passes", fiber.StatusOK, "granted")
	require.ElementsMatch(t, []string{
		"outer", "a string", "a <nil>", "a [1]", "a late", "b string", "b <nil>", "b [[1]]", "b late",
		"c string", "c <nil>", "c NaN", "c late", "shared",
	}, closed)
	closed = nil
	apptest.Expect(t, app, "/fails", fiber.StatusBadGateway)
	require.ElementsMatch(t, []string{
		"failed", "outer", "failed string", "failed <nil>", "failed [1]", "failed late",
		"last string", "last <nil>", "last NaN", "last late", "shared",
	}, closed)
}

// If encryptcookie is in a method that refuses the request, the next one finds the cookies as they were in front of the
// group. It may read one that is not encrypted, or have an encryptcookie of its own, as may the page that an error leads to.
func Test_Any_PutsCookiesBack(t *testing.T) {
	t.Parallel()
	// layer returns an encryptcookie that puts mark in front of a value, and drops a cookie that is without it.
	layer := func(mark string) fiber.Handler {
		return encryptcookie.New(encryptcookie.Config{
			Key:       encryptcookie.GenerateKey(32),
			Encryptor: func(_, value, _ string) (string, error) { return mark + value, nil },
			Decryptor: func(_, value, _ string) (string, error) {
				plain, ok := strings.CutPrefix(value, mark)
				if !ok {
					return "", errors.New("not encrypted")
				}
				return plain, nil
			},
		})
	}
	x := layer("x")
	first, second := combine.All(x, refuse("first")), combine.All(layer("y"), refuse("second"))
	reads := func(c fiber.Ctx) error { return c.SendString(c.Cookies("id")) }
	for name, tc := range map[string]struct {
		cookie   string
		handlers []any
	}{
		"plain":          {"a", []any{combine.Any(first, pass)}},
		"encrypted":      {"xa", []any{combine.Any(first, layer("x"))}},
		"one in front":   {"xa", []any{layer("x"), combine.Any(first, second, pass)}},
		"two instances":  {"xya", []any{layer("x"), combine.Any(second, layer("y"))}},
		"group in group": {"ya", []any{combine.Any(combine.Any(first, second), layer("y"))}},
		"failure":        {"xa", []any{combine.Any(combine.All(x, returns(errors.New("down"))), first)}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, _ error) error {
				c.Path("/error")
				return c.RestartRouting()
			}})
			app.Get("/", tc.handlers[0], append(tc.handlers[1:], reads)...)
			app.Get("/error", x, reads)
			req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderCookie, "id="+tc.cookie))
			apptest.ExpectBody(t, app, req, fiber.StatusOK, "a")
		})
	}
}

// closeFlag is set when it is closed.
type closeFlag struct{ atomic.Bool }

func (f *closeFlag) Close() error {
	f.Store(true)
	return nil
}

// A net/http handler that has flushed its refusal may go on after the request has ended. No Local is closed before it
// returns, also if a method in front of it has stored another one.
func Test_Any_ClosesLocalsAfterHandler(t *testing.T) {
	t.Parallel()
	var locals [3]closeFlag
	store := func(i int) fiber.Handler {
		return func(c fiber.Ctx) error {
			c.Locals(i, &locals[i])
			return c.Next()
		}
	}
	app := fiber.New()
	app.Get("/", store(0), store(1), combine.Any(combine.All(store(2), adaptor.HTTPHandler(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_ = http.NewResponseController(w).Flush() //nolint:errcheck // the handler goes on while the next method runs
			time.Sleep(50 * time.Millisecond)
			assert.False(t, locals[0].Load() || locals[1].Load() || locals[2].Load(), "closed while the handler runs")
		}))), pass), grant)

	apptest.ExpectBody(t, app, "/", fiber.StatusOK, "granted")
	require.Eventually(t, func() bool {
		return locals[0].Load() && locals[1].Load() && locals[2].Load()
	}, 5*time.Second, time.Millisecond)
}

// factKey is the key of a value that a group leaves alone.
type factKey struct{}

func (factKey) CombineKeeps() {}

// Some values are still true after the method that stored them refused the request.
func Test_Any_KeepsFacts(t *testing.T) {
	t.Parallel()
	seen, received := make(chan struct{}), []byte("X-Received: yes")
	app := fiber.New()
	app.Get("/", combine.Any(func(c fiber.Ctx) error {
		filestream.StartWriter(c.RequestCtx())
		c.Request().Header.Reset() // what fasthttp read off the wire comes first otherwise
		fieldname.SetReceived(c.Request(), &received)
		c.Request().SetBodyStream(strings.NewReader("upload"), 6)
		return bodystream.Buffer(c.Request(), 0)
	}, adaptor.HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_ = http.NewResponseController(w).Flush() //nolint:errcheck // the handler goes on while the next method runs
		<-seen
	})), pass), func(c fiber.Ctx) error {
		defer close(seen)
		require.True(t, filestream.WriterStarted(c.RequestCtx()))
		require.True(t, requesthold.Pending(c.RequestCtx()))
		require.True(t, requesthold.Handed(c.RequestCtx()))
		require.Equal(t, received, fieldname.Received(c.Request()))
		require.NotNil(t, bodystream.ReadStream(c.Request()))
		return grant(c)
	})

	apptest.ExpectBody(t, app, "/", fiber.StatusOK, "granted")
}

// A group ends with the method that dealt with the request in another way: one that closed or took over the connection,
// ran into a deadline, sent the request to another route, or broke. That route runs from its start, without the group.
// If it returns an error, the group goes on from where it was.
func Test_Ends(t *testing.T) {
	t.Parallel()
	never := func(fiber.Ctx) error {
		t.Error("a handler ran after the group had ended")
		return nil
	}
	// marks returns a method that answers with body and calls mark.
	marks := func(body string, mark func(*fasthttp.RequestCtx)) fiber.Handler {
		return func(c fiber.Ctx) error {
			mark(c.RequestCtx())
			return c.SendString(body)
		}
	}
	var front wiretarget.TimeoutAnswer
	front.Mu.Lock() // as timeout.New does while it answers
	for want, method := range map[string]fiber.Handler{
		"hijacked": marks("hijacked", func(fctx *fasthttp.RequestCtx) { fctx.Hijack(func(net.Conn) {}) }),
		"dropped":  marks("dropped", answer.MarkDropped), // c.Drop() without closing the connection
		"late":     marks("", func(fctx *fasthttp.RequestCtx) { fctx.TimeoutError("late") }),
		"answering": marks("answering", func(fctx *fasthttp.RequestCtx) {
			fctx.SetUserValue(wiretarget.TimeoutAnswerKey, &front)
		}),
		"ended":  func(c fiber.Ctx) error { return errors.Join(c.SendString("ended"), c.End()) },
		"closed": func(c fiber.Ctx) error { return errors.Join(c.SendString("closed"), c.Res().End()) },
		"broken": func(fiber.Ctx) error { panic("broken") },
		"other":  to("/to/other"),
		"behind": to("/behind"),
		"next":   to("/none"), // there is no such route
	} {
		app := fiber.New()
		group := combine.Any(combine.Any(refuse("first"), combine.All(pass, method, to("/to/next"))), never)
		app.Get("/any", recoverer.New(), group, never)
		app.Get("/all", recoverer.New(), combine.All(group, never), never)
		app.Get("/behind", combine.Any(pass, never), to("/to/behind"))
		app.Get("/to/:name", combine.All(combine.Any(refuse("first"), pass), pass), func(c fiber.Ctx) error {
			return c.SendString(c.Params("name"))
		})
		require.Equal(t, want, apptest.Body(t, apptest.Do(t, app, "/any")))
		require.Equal(t, want, apptest.Body(t, apptest.Do(t, app, "/all")))
	}
}

// Once a request was given up on, the client has its answer, and the group it was in lets nothing more through. The
// handler that ran into the deadline may still go on, and the ones before it may call c.Next() again. A handler outside
// of the group goes on as on any route. None of that may affect later requests.
func Test_GivenUp(t *testing.T) {
	t.Parallel()
	for _, late := range []bool{true, false} {
		var (
			expire   context.CancelFunc
			answered chan struct{}
			running  sync.WaitGroup
		)
		// limit runs handler within timeout.New, which gives up on it when it calls expire.
		limit := func(handler fiber.Handler) fiber.Handler {
			limited := timeout.New(func(c fiber.Ctx) error {
				defer running.Done()
				return handler(c)
			}, timeout.Config{Timeout: time.Hour})
			return func(c fiber.Ctx) error {
				running.Add(1)
				ctx, cancel := context.WithCancel(c.Context())
				expire = cancel
				c.SetContext(ctx)
				return limited(c)
			}
		}
		// outside calls c.Next() after the client got its answer, or else at about the same time. So does slow, which
		// is in a group.
		outside := func(c fiber.Ctx) error {
			expire()
			if late {
				<-answered
			}
			return c.Next()
		}
		slow := func(c fiber.Ctx) error {
			err := outside(c)
			if late {
				require.ErrorIs(t, err, fiber.ErrServiceUnavailable)
				require.ErrorIs(t, c.RestartRouting(), fiber.ErrServiceUnavailable)
			}
			return err
		}
		last := func(c fiber.Ctx) error {
			require.False(t, late, "the request was let through")
			return grant(c)
		}
		again := then(pass)
		for shape, route := range map[string][]any{
			"alone in any":     {combine.Any(limit(slow)), last},
			"alone in all":     {combine.All(limit(slow)), last},
			"in any":           {combine.Any(limit(slow), last), last},
			"in all":           {combine.All(limit(slow), last), last},
			"in both":          {combine.Any(refuse("first"), combine.All(again, limit(slow), last), last), last},
			"around any":       {limit(combine.Any(slow, last)), last},
			"around all":       {limit(combine.All(again, slow, last)), last},
			"passed in front":  {limit(pass), combine.Any(refuse("first"), combine.All(again, slow), last), last},
			"on another route": {combine.All(to("/limited"), last), last},
			"around another":   {combine.All(again, limit(to("/outside")), last), last},
			"without timeout":  {then(abandon), combine.Any(abandon, last), last}, // and abandoned in front as well
			"abandoned before": {then(abandon), limit(combine.All(again, slow, last)), last},
			"in front of any":  {limit(outside), combine.Any(refuse("first"), pass), grant},
			"in front of all":  {limit(outside), combine.All(again, pass), grant},
			"behind any":       {combine.Any(refuse("first"), again), limit(outside), grant},
			"behind all":       {combine.All(again, pass), limit(outside), grant},
		} {
			t.Log(shape)
			app := fiber.New()
			app.Get("/", route[0], route[1:]...)
			app.Get("/limited", limit(outside), grant)
			app.Get("/outside", outside, grant)
			app.Get("/fast", combine.All(pass, combine.Any(refuse("first"), pass)), grant)
			for range 10 {
				answered = make(chan struct{})
				apptest.Do(t, app, "/")
				close(answered)
				running.Wait()
				apptest.ExpectBody(t, app, "/fast", fiber.StatusOK, "granted")
			}
		}
	}

	// A handler in front can go on with a request that ran into the deadline, such as with an error page. If that page
	// is behind a group, the group decides as usual. Otherwise the two could call each other forever.
	app, reached := fiber.New(), false
	app.Get("/", func(c fiber.Ctx) error {
		c.Abandon()
		c.RequestCtx().TimeoutError("late")
		return c.Next()
	}, combine.Any(refuse("first"), combine.All(pass, combine.All(pass))), func(fiber.Ctx) error {
		reached = true
		return nil
	})
	require.Equal(t, "late", apptest.Body(t, apptest.Do(t, app, "/")))
	require.True(t, reached)
}

// The answer of a handler behind the group that ran into a deadline is left alone.
func Test_Timeout(t *testing.T) {
	t.Parallel()
	group := combine.Any(refuse("first"), combine.All(pass))
	answertest.Run(t, &answertest.Case{New: func() fiber.Handler { return group }})
}

func Test_Constructors(t *testing.T) {
	t.Parallel()
	for name, group := range map[string]func(...fiber.Handler) fiber.Handler{"Any": combine.Any, "All": combine.All} {
		require.PanicsWithValue(t, "combine: "+name+" needs at least one handler", func() { group() })
		require.PanicsWithValue(t, "combine: "+name+" handler 0 is nil", func() { group(nil) })
		require.PanicsWithValue(t, "combine: "+name+" handler 1 is nil", func() { group(pass, nil) })

		handlers := []fiber.Handler{pass, grant}
		handler := group(handlers...)
		clear(handlers)              // the caller may reuse the slice
		var asked handlergroup.Group // how the openapi middleware asks a group for its handlers
		require.NoError(t, handler(&asked))
		require.Len(t, asked.Handlers, 2)
		require.NotNil(t, asked.Handlers[0])
		require.Equal(t, name == "Any", asked.Any)
	}
}

// The rule of the documentation, with the middleware of Fiber, for requests that are sent at the same time.
func Test_Authentication(t *testing.T) {
	t.Parallel()
	token := keyauth.New(keyauth.Config{Validator: func(fiber.Ctx, string) (bool, error) { return true, nil }})
	isAdmin := func(c fiber.Ctx) error {
		if keyauth.TokenFromContext(c) != "admin" {
			return fiber.ErrForbidden
		}
		return c.Next()
	}
	password := basicauth.New(basicauth.Config{
		Authorizer: func(_, password string, _ fiber.Ctx) bool { return password == "secret" },
	})
	app := fiber.New()
	app.Get("/", combine.Any(combine.All(token, isAdmin), password), func(c fiber.Ctx) error {
		return c.SendString(keyauth.TokenFromContext(c) + basicauth.UsernameFromContext(c))
	})
	for authorization, want := range map[string]string{
		"":                       "Unauthorized",
		"Bearer guest":           "Unauthorized",
		"Bearer admin":           "admin",
		"Basic am9objpzZWNyZXQ=": "john",
	} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			for range 100 {
				req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeaderIf(fiber.HeaderAuthorization, authorization))
				require.Equal(t, want, apptest.Body(t, apptest.Do(t, app, req)))
			}
		})
	}
}

// eachChain calls measure with a function that sends a request with a few Locals through a chain, for each chain that
// is measured. "stacked" has the handlers of "all" on the route itself, without this package.
func eachChain(tb testing.TB, measure func(name string, serve func())) {
	tb.Helper()
	refused := challenge(fiber.StatusUnauthorized, "Basic")
	bothRefuse, bothPass := []fiber.Handler{refused, refused}, []fiber.Handler{pass, pass}
	for _, chain := range []struct {
		name     string
		handlers []any
		status   int
	}{
		{name: "stacked", handlers: []any{pass, pass}, status: fiber.StatusOK},
		{name: "all", handlers: []any{combine.All(bothPass...)}, status: fiber.StatusOK},
		{name: "any, first passes", handlers: []any{combine.Any(pass, refused)}, status: fiber.StatusOK},
		{name: "any, second passes", handlers: []any{combine.Any(refused, pass)}, status: fiber.StatusOK},
		{name: "any, none passes", handlers: []any{combine.Any(bothRefuse...)}, status: fiber.StatusUnauthorized},
		{name: "nested", handlers: []any{combine.Any(refused, combine.All(bothPass...))}, status: fiber.StatusOK},
	} {
		app := fiber.New()
		app.Get("/", chain.handlers[0], append(chain.handlers[1:], grant)...)
		handler, fctx := app.Handler(), &fasthttp.RequestCtx{}
		fctx.Request.SetRequestURI("/")
		for _, key := range []any{"key", 1, ctxKey{}, [1]any{"key"}} {
			fctx.SetUserValue(key, "value")
		}
		serve := func() {
			fctx.Response.Reset()
			handler(fctx)
		}
		serve()
		require.Equal(tb, chain.status, fctx.Response.StatusCode())
		measure(chain.name, serve)
	}
}

func Benchmark_Combine(b *testing.B) {
	eachChain(b, func(name string, serve func()) {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				serve()
			}
		})
	})
}

// Not parallel: apptest.FewestAllocs runs testing.AllocsPerRun, which panics in a parallel test.
func Test_Allocations(t *testing.T) {
	groups := map[string]float64{"stacked": 0, "nested": 2}
	eachChain(t, func(name string, serve func()) {
		want, ok := groups[name]
		if !ok {
			want = 1
		}
		// Each group allocates the context that its handlers get.
		require.InDelta(t, want, apptest.FewestAllocs(200, 1, serve), 0, name)
	})
}

// The streamed answer of a failure is kept for a request with a streamed upload as for any other.
func Test_Any_KeepsStreamedFailureWithStreamedUpload(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{StreamRequestBody: true})
	app.Post("/", combine.Any(
		func(c fiber.Ctx) error {
			return c.Status(fiber.StatusBadGateway).SendStream(strings.NewReader("no key server"), 13)
		},
		func(fiber.Ctx) error { return fiber.ErrUnauthorized },
	))
	req := apptest.Req(fiber.MethodPost, "/")
	req.Body = io.NopCloser(strings.NewReader("upload"))
	apptest.ExpectBody(t, app, req, fiber.StatusBadGateway, "no key server")
}
