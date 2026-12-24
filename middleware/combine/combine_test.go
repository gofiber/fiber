package combine_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/handlergroup"
	"github.com/gofiber/fiber/v3/internal/nexthook"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/fiber/v3/middleware/combine"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
)

const granted = "granted"

// grant is the handler behind a group.
func grant(c fiber.Ctx) error { return c.SendString(granted) }

// pass is a method that lets every request through.
func pass(c fiber.Ctx) error { return c.Next() }

// refuse returns a method that refuses every request with a 401 and name as the body.
func refuse(name string) fiber.Handler {
	return func(c fiber.Ctx) error { return c.Status(fiber.StatusUnauthorized).SendString(name) }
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

// abandon keeps the context out of the pool, as a middleware does for a goroutine that reads it later, and goes on.
func abandon(c fiber.Ctx) error {
	c.Abandon()
	return c.Next()
}

// dump returns the response to a GET request as it is sent, without the Date header.
func dump(tb testing.TB, app *fiber.App, path string) string {
	tb.Helper()
	resp := apptest.Do(tb, app, path)
	resp.Header.Del(fiber.HeaderDate)
	raw, err := httputil.DumpResponse(resp, true)
	require.NoError(tb, err)
	return string(raw)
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
		for _, front := range []fiber.Handler{pass, abandon} {
			app := fiber.New()
			app.Get("/", front, rule.group, returns(fiber.ErrBadGateway))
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

// countingCtx is a custom context that counts the calls of its Next. If it is a trap, Next does nothing else. It is not
// comparable.
type countingCtx struct {
	*fiber.DefaultCtx
	calls *int
	_     []string
	trap  bool
}

func (c countingCtx) Next() error {
	*c.calls++
	if c.trap {
		return nil
	}
	return c.DefaultCtx.Next()
}

// trap returns a second context for the request of c, as a handler can make one to learn whether others call its Next.
// It has the type of c if that is a custom one.
func trap(c fiber.Ctx, calls *int) fiber.Ctx {
	switch c := c.(type) {
	case countingCtx:
		return countingCtx{DefaultCtx: c.DefaultCtx, calls: calls, trap: true}
	case *countingCtx:
		return &countingCtx{DefaultCtx: c.DefaultCtx, calls: calls, trap: true}
	case *fiber.DefaultCtx:
		return countingCtx{DefaultCtx: c, calls: calls, trap: true}
	}
	return nil
}

// The c.Next() of a method leads into the group, however the method reaches it, for every kind of context.
func Test_Contexts(t *testing.T) {
	t.Parallel()
	custom := func(newCtx func(d *fiber.DefaultCtx) fiber.CustomCtx) *fiber.App {
		return fiber.NewWithCustomCtx(func(app *fiber.App) fiber.CustomCtx { return newCtx(fiber.NewDefaultCtx(app)) })
	}
	calls := 0
	methods := combine.Any(refuse("first"), combine.All(func(c fiber.Ctx) error {
		return c.Status(fiber.StatusOK).Next() // on the context itself, even if c is a wrapper around it
	}, func(c fiber.Ctx) error {
		return struct{ fiber.Ctx }{c}.Next()
	}, adaptor.HTTPMiddleware(func(next http.Handler) http.Handler { return next })))
	for _, app := range []*fiber.App{
		fiber.New(),
		custom(func(d *fiber.DefaultCtx) fiber.CustomCtx { return &countingCtx{DefaultCtx: d, calls: &calls} }),
		custom(func(d *fiber.DefaultCtx) fiber.CustomCtx { return countingCtx{DefaultCtx: d, calls: &calls} }),
	} {
		app.Get("/", func(c fiber.Ctx) error {
			calls = 0
			return combine.All(methods, func(method fiber.Ctx) error {
				require.IsType(t, c, method, "a method may assert the type of the context")
				return method.Next()
			})(c)
		}, func(c fiber.Ctx) error {
			if _, isDefault := c.(*fiber.DefaultCtx); !isDefault {
				require.Equal(t, 3, calls, "the Next of a custom context runs once for each method that calls it")
			}
			return grant(c)
		})
		apptest.ExpectBody(t, app, "/", fiber.StatusOK, granted)

		// A context that is not the app's own runs its Next once the whole group has passed.
		for i, tc := range []struct {
			group  fiber.Handler
			body   string
			passes int
			status int
		}{
			{group: combine.All(pass, methods, refuse("last")), status: fiber.StatusUnauthorized, body: "last"},
			{group: combine.Any(refuse("first"), pass, refuse("last")), status: fiber.StatusOK, passes: 1},
			{group: combine.Any(challenge(fiber.StatusBadGateway), pass), status: fiber.StatusOK, passes: 1},
		} {
			path := "/" + strconv.Itoa(i)
			app.Get(path, func(c fiber.Ctx) error {
				passes := 0
				err := tc.group(trap(c, &passes))
				require.Equal(t, tc.passes, passes, path)
				return err
			})
			apptest.ExpectBody(t, app, path, tc.status, tc.body)
		}
	}
}

// All runs its handlers as a route does: each inside the c.Next() of the one before it.
func Test_All_IsAStack(t *testing.T) {
	t.Parallel()
	trace := func(name string, next fiber.Handler) fiber.Handler {
		return func(c fiber.Ctx) error {
			c.Append("X-Trace", name+" in")
			err := next(c)
			c.Append("X-Trace", fmt.Sprint(name, " out: ", err))
			return err
		}
	}
	for _, last := range []fiber.Handler{pass, refuse("b"), returns(fiber.ErrBadGateway)} {
		a, b := trace("a", pass), trace("b", last)
		app := fiber.New()
		app.Get("/route", a, b, trace("handler", grant))
		app.Get("/group", combine.Any(refuse("first"), combine.All(a, b)), trace("handler", grant))
		require.Equal(t, dump(t, app, "/route"), dump(t, app, "/group"))
	}

	// Unlike on a route, a handler that calls c.Next() again runs the checks after it again.
	checks := 0
	twice := func(c fiber.Ctx) error { return errors.Join(c.Next(), c.Next()) }
	app := fiber.New()
	app.Get("/", combine.All(twice, func(c fiber.Ctx) error {
		checks++
		return refuse("check")(c)
	}), grant)
	apptest.ExpectBody(t, app, "/", fiber.StatusUnauthorized, "check")
	require.Equal(t, 2, checks)
}

// After a panic that is recovered outside the group, nothing of the group is left on the context.
func Test_Panic(t *testing.T) {
	t.Parallel()
	panics := func(fiber.Ctx) error { panic("broken") }
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		require.EqualError(t, recoverer.New()(c), "broken")
		require.Nil(t, nexthook.Of(c).Hook())
		return grant(c)
	}, combine.All(combine.Any(refuse("first"), combine.All(pass, panics)), pass))

	apptest.ExpectBody(t, app, "/", fiber.StatusOK, granted)
}

func Test_Constructors(t *testing.T) {
	t.Parallel()
	for name, group := range map[string]func(...fiber.Handler) fiber.Handler{"Any": combine.Any, "All": combine.All} {
		require.PanicsWithValue(t, "combine: "+name+" needs at least one handler", func() { group() })
		require.PanicsWithValue(t, "combine: "+name+" handler 1 is nil", func() { group(pass, nil) })

		handlers := []fiber.Handler{refuse("check"), refuse("check")}
		handler := group(handlers...)
		handlers[0], handlers[1] = pass, pass
		app := fiber.New()
		app.Get("/", handler, grant)
		apptest.ExpectBody(t, app, "/", fiber.StatusUnauthorized, "check") // the caller may reuse the slice

		var asked handlergroup.Group // how the openapi middleware asks a group for its handlers
		require.NoError(t, handler(&asked))
		require.Len(t, asked.Handlers, 2)
		require.Equal(t, name == "Any", asked.Any)
	}
}
