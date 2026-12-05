// Package lifetime holds stores into memory that is not package-level, where
// the place decides whether the value outlives the handler.
package lifetime

import (
	"sync"
	"sync/atomic"

	"github.com/gofiber/fiber/v3"
)

func use(...any) {}

// The variables of a function that builds a handler live as long as the handler does.
func factory() fiber.Handler {
	var last string
	seen := map[string]bool{}
	results := make(chan string, 1)
	var cache sync.Map
	var current atomic.Value

	return func(c fiber.Ctx) error {
		last = c.Query("q")            // want `request data from Ctx.Query escapes the handler: stored in variable "last", which is declared outside the handler`
		seen[c.Params("id")] = true    // want `request data from Ctx.Params escapes the handler: stored in variable "seen", which is declared outside the handler`
		results <- c.Get("X-Result")   // want `request data from Ctx.Get escapes the handler: sent on variable "results", which is declared outside the handler`
		cache.Store(c.Params("id"), 1) // want `request data from Ctx.Params escapes the handler: stored in variable "cache", which is declared outside the handler`
		current.Store(c.Hostname())    // want `request data from Ctx.Hostname escapes the handler: stored in variable "current", which is declared outside the handler`

		use(last, <-results)
		return nil
	}
}

var registry sync.Map

func globalMap(c fiber.Ctx) error {
	registry.Store(c.IP(), c) // want `request data from Ctx.IP escapes the handler: stored in package-level variable "registry"`
	return nil
}

// The state of one request may hold request values.
func perRequest(c fiber.Ctx) error {
	results := make(chan string, 1)
	results <- c.Query("q")
	var cache sync.Map
	cache.Store(c.Params("id"), c.Body())
	var names []string
	add := func(name string) { names = append(names, name) }
	add(c.Query("name"))
	return c.SendString(<-results)
}

type handlers struct {
	cache map[string]int
	last  string
}

// The receiver of a method value that is made outside a request was there before the request.
func (h *handlers) bound(c fiber.Ctx) error {
	h.cache[c.Params("id")]++ // want `request data from Ctx.Params escapes the handler: stored in the receiver of method value "bound"`
	h.last = c.Query("q")     // want `request data from Ctx.Query escapes the handler: stored in the receiver of method value "bound"`
	return nil
}

// The same holds for a handler that is not the first one of its route.
func (h *handlers) chained(c fiber.Ctx) error {
	h.last = c.Query("q") // want `request data from Ctx.Query escapes the handler: stored in the receiver of method value "chained"`
	return nil
}

// Nothing says where the receiver of this method comes from.
func (h *handlers) unbound(c fiber.Ctx) error {
	h.last = c.Query("q")
	return nil
}

// A method value that is not registered as a handler says nothing about its receiver.
func (h *handlers) stored(c fiber.Ctx) error {
	h.last = c.Query("q")
	return nil
}

type request struct {
	c    fiber.Ctx
	done fiber.Handler
}

func newRequest(c fiber.Ctx) *request {
	h := &handlers{}
	return &request{c: c, done: h.stored}
}

func (r *request) header(key string) string { return r.c.Get(key) }

// A variable of a helper is not declared outside the handler: the helper has
// no handler in it.
func collect(r *request) []string {
	var out []string
	each := func(key string) { out = append(out, r.header(key)) }
	each("a")
	each("b")
	return out
}

func routes(app *fiber.App) {
	h := &handlers{cache: map[string]int{}}
	app.Get("/bound", h.bound)
	app.Use(h.chained)
	app.Get("/unbound", func(c fiber.Ctx) error {
		own := &handlers{}
		return own.unbound(c)
	})
}
