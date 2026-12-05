// Package closures holds values that travel through function literals.
package closures

import "github.com/gofiber/fiber/v3"

var last string

func use(...any) {}

func captures(c fiber.Ctx) error {
	q := c.Query("q")
	go func() { // want `request data from Ctx.Query escapes the handler: used by a goroutine that is not waited for`
		use(q)
	}()

	body := c.Body()
	save := func() {
		last = string(body[:1])
		func() {
			last = c.Get("X-Nested") // want `request data from Ctx.Get escapes the handler: stored in package-level variable "last"`
		}()
	}
	save()

	defer func() {
		last = q // want `request data from Ctx.Query escapes the handler: stored in package-level variable "last"`
	}()
	return nil
}

// A literal that runs inside the handler may write to the handler's variables.
func locals(c fiber.Ctx) error {
	var seen []string
	collect := func(key string) {
		seen = append(seen, c.Query(key))
	}
	collect("a")
	collect("b")
	use(seen)

	var first string
	func() {
		first = c.Params("id")
	}()
	return c.SendString(first)
}
