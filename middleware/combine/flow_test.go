package combine_test

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/combine"
	"github.com/gofiber/fiber/v3/middleware/timeout"
)

// A method ends the group if it closes or takes over the connection, or has fasthttp answer in place of the app.
// Otherwise a later method could let a request through that is already dealt with.
func Test_Any_EndsWithTheRequest(t *testing.T) {
	t.Parallel()
	for want, method := range map[string]fiber.Handler{
		"ended": func(c fiber.Ctx) error { return errors.Join(c.SendString("ended"), c.End()) },
		"": func(c fiber.Ctx) error {
			c.RequestCtx().Hijack(func(net.Conn) {})
			return nil
		},
		"too late": func(c fiber.Ctx) error {
			c.RequestCtx().TimeoutError("too late")
			return nil
		},
	} {
		ran := false
		app := fiber.New()
		app.Get("/", combine.Any(combine.Any(refuse("first"), combine.All(pass, method)), func(fiber.Ctx) error {
			ran = true
			return nil
		}))

		require.Equal(t, want, apptest.Body(t, apptest.Do(t, app, "/")))
		require.False(t, ran, "a method ran after the answer %q", want)
	}
}

// retry calls c.Next() again if that returned an error.
func retry(c fiber.Ctx) error {
	if err := c.Next(); err == nil {
		return nil
	}
	return c.Next()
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

// Another route runs from its start, without the group that sent the request there. If that returns an error, the group
// can go on from where it was. Otherwise it ends with the answer of that route.
func Test_RestartRouting(t *testing.T) {
	t.Parallel()
	group := combine.All(combine.Any(refuse("first"), pass), pass)
	for want, route := range map[string][]any{
		"check":    {combine.All(combine.Any(refuse("first"), to("/none")), refuse("check"))},
		"from any": {combine.Any(refuse("first"), to("/from any"), refuse("last"))},
		"from all": {combine.All(to("/from all"), refuse("last"))},
		"behind":   {group, to("/behind")},
	} {
		app := fiber.New()
		app.Get("/", route[0], append(route[1:], refuse("last"))...)
		app.Get("/"+want, group, func(c fiber.Ctx) error { return c.SendString(want) })

		require.Equal(t, want, apptest.Body(t, apptest.Do(t, app, "/")))
	}
}

// Once a request was given up on, the client has its answer, and the groups let nothing more through. The handler that
// ran into the deadline may still go on, and the ones before it may call c.Next() again or restart the routing. None of
// that may affect later requests.
func Test_GivenUp(t *testing.T) {
	t.Parallel()
	for _, late := range []bool{true, false} {
		var (
			name     string
			again    bool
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
		// slow calls c.Next() after the client got its answer, or else at about the same time.
		slow := func(c fiber.Ctx) error {
			expire()
			if late {
				<-answered
				require.ErrorIs(t, c.Next(), fiber.ErrServiceUnavailable, name)
			}
			return c.Next()
		}
		last := func(c fiber.Ctx) error {
			if late {
				t.Error(name, "let the request through")
			}
			return grant(c)
		}
		front := func(c fiber.Ctx) error {
			err := c.Next()
			if late && !again {
				again = true
				require.ErrorIs(t, c.Next(), fiber.ErrServiceUnavailable, name)
				require.ErrorIs(t, c.RestartRouting(), fiber.ErrServiceUnavailable, name)
			}
			return err
		}
		for shape, route := range map[string][]any{
			"in any":           {combine.Any(limit(slow), last), last},
			"in all":           {combine.All(limit(slow), last), last},
			"in both":          {combine.Any(refuse("first"), combine.All(retry, limit(slow), last), last), last},
			"around any":       {limit(combine.Any(slow, last)), last},
			"around all":       {limit(combine.All(retry, slow, last)), last},
			"in front of any":  {limit(slow), combine.Any(last, pass), last},
			"in front of all":  {limit(slow), combine.All(last, pass), last},
			"passed in front":  {limit(pass), combine.Any(refuse("first"), combine.All(retry, slow), last), last},
			"behind any":       {combine.Any(refuse("first"), retry), limit(slow), last},
			"behind all":       {combine.All(retry, pass), limit(slow), last},
			"on another route": {combine.All(to("/limited"), last), last},
			"around another":   {combine.All(retry, limit(to("/slow")), last), last},
			"without timeout": {combine.Any(func(c fiber.Ctx) error {
				c.Abandon()
				return nil
			}, last), last},
		} {
			name = shape
			app := fiber.New()
			app.Get("/", front, route...)
			app.Get("/limited", limit(slow), last)
			app.Get("/slow", slow, last)
			app.Get("/fast", combine.All(pass, combine.Any(refuse("first"), pass)), grant)
			for range 10 {
				again, answered = false, make(chan struct{})
				apptest.Do(t, app, "/")
				close(answered)
				running.Wait()
				apptest.ExpectBody(t, app, "/fast", fiber.StatusOK, granted)
			}
		}
	}
}
