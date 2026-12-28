// Package answertest checks that a middleware leaves a response alone that is not its to use after c.Next().
package answertest

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/timeout"
)

const (
	deadline = 20 * time.Millisecond
	wait     = 10 * time.Second
	late     = "X-Late"
)

// Case is a middleware and a request it acts on.
type Case struct {
	New     func() fiber.Handler             // the middleware
	Handler func(c fiber.Ctx)                // what the handler does besides sending a body, or nil
	Method  string                           // GET if empty
	Changes string                           // the header the middleware writes to a finished response, also once a timeout in front of it answered
	Check   func(t *testing.T, value string) // checks the value of that header, or nil
	Header  []string                         // name and value pairs of the request
}

// Run sends the request through the middleware in front of a handler that outlives its deadline, with timeout behind
// the middleware, on both sides of it and in front of it. A handler that was given up on finds its response as it left
// it, also one of a fasthttp.TimeoutHandler, and the next request runs the handler. Under -race it also fails for a
// middleware that only reads the response.
func Run(t *testing.T, tc *Case) {
	t.Helper()
	method := tc.Method
	if method == "" {
		method = fiber.MethodGet
	}
	opts := make([]apptest.Option, 0, len(tc.Header)/2)
	for i := 0; i+1 < len(tc.Header); i += 2 {
		opts = append(opts, apptest.WithHeader(tc.Header[i], tc.Header[i+1]))
	}
	write := func(c fiber.Ctx) error {
		if tc.Handler != nil {
			tc.Handler(c)
		}
		return c.SendString("partial")
	}
	next := func(c fiber.Ctx) error { return c.Next() }

	for name, front := range map[string]fiber.Handler{
		"timeout behind":        next,
		"timeout on both sides": timeout.New(next, timeout.Config{Timeout: time.Minute}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var retry atomic.Bool
			release, found := make(chan struct{}), make(chan [2][]string, 1)
			finish := sync.OnceFunc(func() { close(release) })
			defer finish()
			app := fiber.New()
			app.Use(front, tc.New(), func(c fiber.Ctx) error {
				_ = c.Next() //nolint:errcheck // the error of the timeout does not reach the middleware
				return nil
			})
			app.Add([]string{method}, "/", timeout.New(func(c fiber.Ctx) error {
				if retry.Load() {
					return c.SendString("done")
				}
				err := write(c)
				left := lines(c.Response())
				<-c.Context().Done()
				c.Status(fiber.StatusAccepted).Response().Header.Add(late, "1") // unordered with what the middleware does now
				<-release
				c.Response().Header.Del(late)
				found <- [2][]string{left, lines(c.Response())}
				return err
			}, timeout.Config{Timeout: deadline, Next: func(fiber.Ctx) bool { return retry.Load() }}))

			apptest.Expect(t, app, apptest.Req(method, "/", opts...), fiber.StatusServiceUnavailable)
			finish()
			responses := apptest.Recv(t, found, wait)
			retry.Store(true) // not before: the handler may start after its deadline
			require.Equal(t, responses[0], responses[1], "the timed-out handler still owns the response")
			apptest.ExpectBody(t, app, apptest.Req(method, "/", opts...), fiber.StatusOK, "done")
		})
	}

	t.Run("timeout in front", func(t *testing.T) {
		t.Parallel()
		release, found := make(chan struct{}), make(chan [2][]string, 1)
		finish := sync.OnceFunc(func() { close(release) })
		defer finish()
		mw := tc.New()
		var left []string
		app := fiber.New()
		app.Use(timeout.New(func(c fiber.Ctx) error {
			err := mw(c)
			found <- [2][]string{left, lines(c.Response())}
			return err
		}, timeout.Config{Timeout: deadline}))
		app.Add([]string{method}, "/", func(c fiber.Ctx) error {
			<-release
			err := write(c)
			left = lines(c.Response())
			return err
		})

		apptest.Expect(t, app, apptest.Req(method, "/", opts...), fiber.StatusServiceUnavailable)
		finish()
		responses := apptest.Recv(t, found, wait)
		if tc.Changes == "" {
			require.Equal(t, responses[0], responses[1])
			return
		}
		i := slices.IndexFunc(responses[1], func(line string) bool {
			return strings.HasPrefix(line, tc.Changes+": ") && !slices.Contains(responses[0], line)
		})
		require.GreaterOrEqual(t, i, 0, "%s is missing or as the handler left it: %q", tc.Changes, responses[1])
		if tc.Check != nil {
			tc.Check(t, strings.TrimPrefix(responses[1][i], tc.Changes+": "))
		}
	})
	// Nothing tells that the fasthttp.TimeoutHandler gave up: fasthttp keeps the response of the timeout in front.
	t.Run("fasthttp timeout behind an answered timeout", func(t *testing.T) {
		t.Parallel()
		answered, release, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
		written, found := make(chan []string, 1), make(chan []string, 1)
		answer, finish := sync.OnceFunc(func() { close(answered) }), sync.OnceFunc(func() { close(release) })
		defer finish()
		defer answer()
		mw := tc.New()
		var left []string
		app := fiber.New()
		app.Use(timeout.New(func(c fiber.Ctx) error {
			defer close(returned)
			return mw(c)
		}, timeout.Config{Timeout: deadline}))
		app.Add([]string{method}, "/", func(c fiber.Ctx) error {
			<-answered
			if tc.Handler != nil {
				tc.Handler(c)
			}
			err := c.Next()
			left = <-written
			return err
		}, fasthttp.TimeoutHandler(func(ctx *fasthttp.RequestCtx) {
			ctx.SetBodyString("partial")
			written <- lines(&ctx.Response)
			<-release
			found <- lines(&ctx.Response)
		}, deadline, "late"))

		apptest.Expect(t, app, apptest.Req(method, "/", opts...), fiber.StatusServiceUnavailable)
		answer()
		apptest.Recv(t, returned, wait)
		finish()
		require.Equal(t, left, apptest.Recv(t, found, wait), "the fasthttp handler still owns the response")
	})
}

// lines returns the header lines of resp, and its body.
func lines(resp *fasthttp.Response) []string {
	var found []string
	for name, value := range resp.Header.All() {
		found = append(found, string(name)+": "+string(value))
	}
	return append(found, string(resp.Body()))
}
