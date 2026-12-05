// Package goroutines holds the goroutines that a handler may start, because
// it waits for them or keeps its context alive.
package goroutines

import (
	"bufio"
	"slices"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

func use(...any) {}

func waitGroup(c fiber.Ctx) error {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		use(c.Query("q"))
	}()
	wg.Wait()

	wg.Go(func() { use(c.Body()) })
	wg.Wait()
	return nil
}

// The wait may be in a deferred function literal.
func waitsInDefer(c fiber.Ctx) error {
	var wg sync.WaitGroup
	defer func() { wg.Wait() }()
	wg.Add(1)
	go func() {
		defer wg.Done()
		use(c.Query("q"))
	}()
	return nil
}

// The wait may be around the function literal that starts the goroutine.
func waitsAround(c fiber.Ctx) error {
	var wg sync.WaitGroup
	start := func(work func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			work()
		}()
	}
	start(func() { use(c.Body()) })

	for key := range slices.Values([]string{"a", "b"}) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			use(c.Query(key))
		}()
	}
	wg.Wait()
	return nil
}

// A function literal that outlives the handler has no wait around it.
func waitsOutside(app *fiber.App) {
	done := make(chan struct{})
	app.Get("/", func(c fiber.Ctx) error {
		go use(c.Query("q")) // want `request data from Ctx.Query escapes the handler: used by a goroutine that is not waited for`
		close(done)
		return nil
	})
	<-done
}

func deferredWait(c fiber.Ctx) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Add(1)
	go func() {
		defer wg.Done()
		use(c.Query("q"))
	}()
	return nil
}

func receive(c fiber.Ctx) error {
	done := make(chan error, 1)
	go func() { done <- c.SendString(c.Query("q")) }()
	return <-done
}

// The timeout middleware races the handler against a timer.
func race(c fiber.Ctx) error {
	done := make(chan error, 1)
	go func() { done <- c.Next() }()
	select {
	case err := <-done:
		return err
	case <-time.After(time.Second):
		return fiber.NewError(408)
	}
}

// A select that cannot block does not wait.
func poll(c fiber.Ctx) error {
	done := make(chan error, 1)
	go func() { done <- c.Next() }() // want `fiber.Ctx escapes the handler: used by a goroutine that is not waited for`
	select {
	case err := <-done:
		return err
	default:
		return nil
	}
}

// An abandoned context stays valid, but the request buffers do not.
func abandoned(c fiber.Ctx) error {
	lastEventID := c.Get("Last-Event-ID")
	c.Abandon()
	go func() {
		use(c.SendString("event"))
	}()
	go use(lastEventID) // want `request data from Ctx.Get escapes the handler: used by a goroutine that is not waited for`
	return nil
}

func callbacks(c fiber.Ctx) error {
	return c.SendStreamWriter(func(w *bufio.Writer) { // want `fiber.Ctx escapes the handler: used by a callback that runs after the handler has returned`
		use(w.WriteString(c.Query("q")))
	})
}

// The handler waits for this timer.
func waitedTimer(c fiber.Ctx) error {
	done := make(chan struct{})
	time.AfterFunc(time.Second, func() {
		use(c.Query("q"))
		close(done)
	})
	<-done
	return nil
}

func timers(c fiber.Ctx) error {
	id := c.Params("id")
	time.AfterFunc(time.Second, func() { // want `request data from Ctx.Params escapes the handler: used by a timer that nothing can stop`
		use(id)
	})

	copied := utils.CopyString(id)
	time.AfterFunc(time.Second, func() { use(copied) })

	// The handler can stop a timer that it keeps.
	timeout := time.AfterFunc(time.Second, func() { use(id) })
	defer timeout.Stop()
	return c.Next()
}

func stream(c fiber.Ctx) error {
	q := utils.CopyString(c.Query("q"))
	return c.SendStreamWriter(func(w *bufio.Writer) {
		use(w.WriteString(q))
	})
}
