// Package timeout mirrors middleware/timeout and middleware/sse: a handler that hands its context to a goroutine
// after it arranged, through Abandon or ScheduleReclaim, that Fiber does not reuse it while the goroutine runs.
package timeout

import (
	"time"

	"github.com/gofiber/fiber/v3"
)

var lastPath string

func process(string) {}

// New runs h in a goroutine and abandons the context when h overruns, through handleTimeout. The goroutine is
// in the handler New returns, which may never run, so it is no fact about New.
func New(h fiber.Handler) fiber.Handler {
	return func(ctx fiber.Ctx) error {
		done := make(chan error, 1)
		handlerDone := make(chan struct{})
		go func() {
			defer close(handlerDone)
			done <- h(ctx)
		}()
		select {
		case err := <-done:
			return err
		case <-time.After(time.Second):
			return handleTimeout(ctx, handlerDone)
		}
	}
}

func handleTimeout(ctx fiber.Ctx, handlerDone <-chan struct{}) error {
	ctx.Abandon()
	ctx.ScheduleReclaim(handlerDone, nil)
	return fiber.ErrRequestTimeout
}

// stream abandons the context itself, as middleware/sse does.
func stream(c fiber.Ctx) error {
	c.Abandon()
	go func() { process(c.Get("Last-Event-ID")) }()
	return nil
}

// abandonOther abandons the context it receives, which says nothing about the goroutine of unrelated.
func abandonOther(c fiber.Ctx) { c.Abandon() }

func unrelated(c fiber.Ctx) error {
	go func() { process(c.Path()) }() // want `the request context c escapes the handler through a goroutine`
	return nil
}

// Abandoning keeps the buffer alive only until the reclaim, so a package-level variable still outlives it.
func abandonedButStored(c fiber.Ctx) error {
	c.Abandon()
	lastPath = c.Path() // want `request data from c\.Path escapes the handler through a package-level variable`
	return nil
}
