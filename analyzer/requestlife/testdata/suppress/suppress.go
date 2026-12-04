// Package suppress silences intentional escapes with a comment that gives the reason.
package suppress

import (
	"sync"

	"github.com/gofiber/fiber/v3"
)

func process(string) {}

func handler(c fiber.Ctx) error {
	var wg sync.WaitGroup
	wg.Add(3)
	//fiberlint:ignore requestlife: the goroutine is joined before the handler returns
	go func() { process(c.Get("X-A")); wg.Done() }()
	go func() { process(c.Get("X-B")); wg.Done() }() //fiberlint:ignore requestlife: joined below
	//fiberlint:ignore requestlife // want `fiberlint:ignore requestlife needs a reason`
	go func() { process(c.Get("X-C")); wg.Done() }() // want `the request context c escapes the handler through a goroutine`
	wg.Wait()
	return nil
}

func otherAnalyzer(c fiber.Ctx) error {
	//fiberlint:ignore otherlinter: a marker for another analyzer silences nothing here
	go func() { process(c.Get("X-D")) }() // want `the request context c escapes the handler through a goroutine`
	return nil
}
