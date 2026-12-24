package combine_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/filestream"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/fiber/v3/middleware/combine"
	"github.com/gofiber/fiber/v3/middleware/session"
)

// fieldCtx is a custom context that keeps the context of c.Context() in a field instead of a user value.
type fieldCtx struct {
	ctx context.Context //nolint:containedctx // what it is for
	fiber.DefaultCtx
}

func (c *fieldCtx) Context() context.Context {
	if c.ctx == nil {
		return context.Background()
	}
	return c.ctx
}

func (c *fieldCtx) SetContext(ctx context.Context) { c.ctx = ctx }

type ctxKey struct{}

// set changes everything that Any undoes, and then lets the request through. The settings of the context are the
// exception: package fiber tests each of them, so the messages of Redirect stand for all.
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
		c.Response().ImmediateHeaderFlush = true
		return errors.Join(c.Status(fiber.StatusAccepted).SendString(value), c.Next())
	}
}

// A method that refuses a request leaves no trace on it: the response is the same as without that method.
func Test_Any_UndoesARefusal(t *testing.T) {
	t.Parallel()
	show := func(c fiber.Ctx) error {
		resp, value := c.Response(), c.Context().Value(ctxKey{})
		c.Set("X-Shown", fmt.Sprint(resp.StatusCode(), resp.ImmediateHeaderFlush, c.Locals("value"), value))
		return c.Redirect().To("/")
	}
	for name, refused := range map[string]fiber.Handler{
		"changes": combine.All(set("refused"), refuse("refused")),
		"removals": func(c fiber.Ctx) error {
			c.Response().Reset()
			c.Response().SkipBody = true
			c.RequestCtx().RemoveUserValue("value")
			return nil
		},
		"stream":  func(c fiber.Ctx) error { return c.SendStream(strings.NewReader("refused")) },
		"session": combine.All(session.New(), refuse("no user")),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, app := range []*fiber.App{fiber.New(), fiber.NewWithCustomCtx(func(app *fiber.App) fiber.CustomCtx {
				return &fieldCtx{DefaultCtx: *fiber.NewDefaultCtx(app)}
			})} {
				group := combine.Any([]fiber.Handler{refused, refused, pass}...)
				app.Get("/new", show)
				app.Get("/new/group", group, show)
				app.Get("/used", set("outer"), show)
				app.Get("/used/group", set("outer"), group, show)
				require.Equal(t, dump(t, app, "/new"), dump(t, app, "/new/group"))
				require.Equal(t, dump(t, app, "/used"), dump(t, app, "/used/group"))
			}
		})
	}
}

// fasthttp cannot set a stream from in front of the group aside, so it is gone after a refusal, along with the header
// fields that describe it.
func Test_Any_StreamFromInFrontOfTheGroup(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderContentEncoding, "gzip")
		return errors.Join(c.SendStream(strings.NewReader("stream"), 6), c.Next())
	}, combine.Any(refuse("first"), pass), returns(nil))

	require.Empty(t, apptest.ExpectBody(t, app, "/", fiber.StatusOK, "").Header.Get(fiber.HeaderContentEncoding))
}

// A client that every method refused gets the answer of the last one, and learns every way to authenticate.
func Test_Any_SendsEveryChallenge(t *testing.T) {
	t.Parallel()
	a := challenge(401, "A", "B")
	lower := func(c fiber.Ctx) error {
		c.Response().Header.DisableNormalizing()
		c.Set("www-authenticate", "C")
		c.Set("proxy-authenticate", "C")
		return c.SendStatus(fiber.StatusUnauthorized)
	}
	for _, tc := range []struct {
		group  fiber.Handler
		want   string
		status int
	}{
		{group: combine.Any(combine.Any(a, lower), challenge(403, "B", "D")), status: 403, want: "A B C D"},
		{group: combine.Any(a, returns(fiber.ErrForbidden)), status: 403, want: "A B"},
		{group: combine.Any(a, challenge(503), challenge(502, "D")), status: 502, want: "A B D"},
	} {
		app := fiber.New()
		app.Get("/", tc.group)
		header := apptest.Expect(t, app, "/", tc.status).Header
		require.Equal(t, tc.want, strings.Join(header.Values(fiber.HeaderWWWAuthenticate), " "))
		require.Equal(t, tc.want, strings.Join(header.Values(fiber.HeaderProxyAuthenticate), " "))
	}
}

// An outage must not look like bad credentials: the answer of the last method that failed is sent in place of the last
// refusal.
func Test_Any_SendsAFailure(t *testing.T) {
	t.Parallel()
	stream := func(length, declared int) fiber.Handler {
		return func(c fiber.Ctx) error {
			c.Set(fiber.HeaderContentEncoding, "x-test")
			return c.Status(fiber.StatusBadGateway).SendStream(strings.NewReader(strings.Repeat("x", length)), declared)
		}
	}
	written := func(c fiber.Ctx) error { return c.Status(500).SendString("no key server") }
	wrapped := func(err error) fiber.Handler { return returns(fmt.Errorf("keys: %w", err)) }
	for name, tc := range map[string]struct {
		method fiber.Handler
		body   string
		status int
	}{
		"written":         {method: written, status: 500, body: "no key server"},
		"own error":       {method: returns(errors.New("own error")), status: 500, body: "own error"},
		"wrapped error":   {method: wrapped(fiber.ErrBadGateway), status: 502, body: "keys: Bad Gateway"},
		"nil error":       {method: returns((*fiber.Error)(nil)), status: 500, body: "Internal Server Error"},
		"wrapped refusal": {method: wrapped(fiber.ErrForbidden), status: 504, body: "Gateway Timeout"}, // not a failure
		"stream":          {method: stream(13, 13), status: 502, body: strings.Repeat("x", 13)},
		// These cannot be set aside while the next method runs, so they are sent without a body.
		"stream of any length":     {method: stream(13, -1), status: 502},
		"long stream":              {method: stream(1<<20, 1<<20), status: 502},
		"stream that is cut short": {method: stream(13, 100), status: 502},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/", combine.Any(returns(fiber.ErrGatewayTimeout), tc.method, challenge(401, "A")))

			resp := apptest.ExpectBody(t, app, "/", tc.status, tc.body)
			require.Equal(t, "A", resp.Header.Get(fiber.HeaderWWWAuthenticate))
			require.Equal(t, name == "stream", resp.Header.Get(fiber.HeaderContentEncoding) != "")
		})
	}
}

// closer counts how often it was closed. It also closes the one it replaced, like the list of session IDs that the
// session stores keep on a request.
type closer struct {
	replaced *closer
	closed   int
}

func (c *closer) Close() error {
	c.closed++
	if c.replaced != nil {
		return c.replaced.Close()
	}
	return nil
}

// fasthttp closes the Locals that are an io.Closer once the response was sent. If Any takes one off the request, it is
// still closed at that point, and no earlier. If it had replaced another one, only the one that is put back is closed.
func Test_Any_ClosesLocals(t *testing.T) {
	t.Parallel()
	var outer closer
	// store returns a method that stores closers in place of another one and of a string, and under two new keys. The
	// second of these cannot be looked up again, so that closer stays on the request.
	store := func(v *[4]closer, key any, err error) fiber.Handler {
		v[0].replaced = &outer
		return func(c fiber.Ctx) error {
			c.Locals("state", "changed")
			for i, key := range []any{"closer", "string", "new", key} {
				c.RequestCtx().SetUserValue(key, &v[i])
			}
			return err
		}
	}
	closed := func(v *[4]closer) [4]int { return [4]int{v[0].closed, v[1].closed, v[2].closed, v[3].closed} }
	var a, b, c, failed, last [4]closer
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("closer", &outer)
		c.Locals("string", "outer")
		return c.Next()
	})
	app.Get("/passes", combine.Any(
		combine.Any(store(&a, []int{1}, nil), store(&b, [1]any{[]int{1}}, nil)), store(&c, math.NaN(), nil), pass,
	), func(ctx fiber.Ctx) error {
		require.Nil(t, ctx.Locals("state"))
		require.Same(t, &outer, ctx.Locals("closer"))
		require.Equal(t, "outer", ctx.Locals("string"))
		require.Nil(t, ctx.Locals("new"))
		require.Zero(t, [...][4]int{closed(&a), closed(&b), closed(&c)}, "closed while the request goes on")

		copied := fiber.CopyCtx(ctx)
		defer copied.Release()
		other, release := copied.Ctx()
		defer release()
		other.RequestCtx().VisitUserValuesAll(func(_, value any) {
			require.NotContains(t, fmt.Sprintf("%T", value), "combine.", "a copy may outlive the request")
		})
		return grant(ctx)
	})
	// What a failed method stored stays with its answer, except for what is closed here.
	app.Get("/fails", func(ctx fiber.Ctx) error {
		err := ctx.Next()
		require.Equal(t, "changed", ctx.Locals("state"))
		require.Same(t, &failed[0], ctx.Locals("closer"))
		require.Equal(t, "outer", ctx.Locals("string"))
		require.Nil(t, ctx.Locals("new"))
		return err
	}, combine.Any(store(&failed, []int{1}, fiber.ErrBadGateway), store(&last, math.NaN(), nil)))

	apptest.ExpectBody(t, app, "/passes", fiber.StatusOK, granted)
	require.Equal(t, 1, outer.closed)
	for _, v := range []*[4]closer{&a, &b, &c} {
		require.Equal(t, [4]int{0, 1, 1, 1}, closed(v))
	}
	apptest.Expect(t, app, "/fails", fiber.StatusBadGateway)
	require.Equal(t, 2, outer.closed)
	require.Equal(t, [4]int{1, 1, 1, 1}, closed(&failed))
	require.Equal(t, [4]int{0, 1, 1, 1}, closed(&last))
}

// Some values are still true after the method that stored them refused the request.
func Test_Any_KeepsFacts(t *testing.T) {
	t.Parallel()
	seen, received := make(chan struct{}), []byte("X-Received: yes")
	app := fiber.New()
	app.Get("/", combine.Any(func(c fiber.Ctx) error {
		filestream.StartWriter(c.RequestCtx())
		c.Request().Header.Reset() // what fasthttp read off the wire comes first otherwise
		fieldname.SetReceived(c.Request(), &received)
		return nil
	}, adaptor.HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_ = http.NewResponseController(w).Flush() //nolint:errcheck // the handler goes on while the next method runs
		<-seen
	})), pass), func(c fiber.Ctx) error {
		defer close(seen)
		require.True(t, filestream.WriterStarted(c.RequestCtx()))
		require.True(t, requesthold.Pending(c.RequestCtx()))
		require.Equal(t, received, fieldname.Received(c.Request()))
		return grant(c)
	})

	apptest.ExpectBody(t, app, "/", fiber.StatusOK, granted)
}
