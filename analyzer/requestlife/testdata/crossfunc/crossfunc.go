// Package crossfunc holds request data that leaks through a function the handler calls.
package crossfunc

import (
	"fixtures/crossfunc/store"

	"github.com/gofiber/fiber/v3"
)

var (
	kept   []string
	lastID string
)

type keeper interface{ Keep(s string) }

func save(s string) { // want save:`leaks s through a package-level variable`
	kept = append(kept, s)
}

func saveTwice(s string) { // want saveTwice:`leaks s through a package-level variable`
	save(s)
	save(s)
}

func spawn(s string) { // want spawn:`leaks s through a goroutine`
	go save(s)
}

// first and second call each other. first comes before the function whose fact it needs, so its own fact
// comes from a second round of the fixed point.
func first(s string) { // want first:`leaks s through a package-level variable`
	second(s)
}

func second(s string) { // want second:`leaks s through a package-level variable`
	kept = append(kept, s)
	if len(s) > 1 {
		first(s[1:])
	}
}

// sometimes keeps s on one path only: no call is proven to keep it, so it earns no fact.
func sometimes(s string) {
	if s == "" {
		return
	}
	kept = append(kept, s)
}

// later keeps s from a closure it returns, which may never run: no fact either.
func later(s string) func() {
	return func() { kept = append(kept, s) }
}

// discard and identity keep nothing: identity returns its parameter, which the analyzer does not follow.
func discard(string) {}

func identity(s string) string { return s }

func handler(c fiber.Ctx) error {
	save(c.Get("X-Id"))      // want `request data from c\.Get escapes the handler through a call to save \(a package-level variable\)`
	saveTwice(c.Query("q"))  // want `request data from c\.Query escapes the handler through a call to saveTwice`
	spawn(c.Params("id"))    // want `request data from c\.Params escapes the handler through a call to spawn \(a goroutine\)`
	first(c.Get("X-Depth"))  // want `request data from c\.Get escapes the handler through a call to first`
	sometimes(c.Get("X-Id"))
	_ = later(c.Get("X-Id"))
	store.Keep(c.Path())     // want `request data from c\.Path escapes the handler through a call to store\.Keep`
	discard(c.Get("X-Id"))
	lastID = identity(c.Get("X-Id"))
	var k keeper = store.Keeper{}
	k.Keep(c.Get("X-Id"))
	return nil
}
