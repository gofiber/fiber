package ignore

import "github.com/gofiber/fiber/v3"

// A comment covers its own file only.
func other(c fiber.Ctx) error {
	last = c.Query("other file") // want `request data from Ctx.Query escapes the handler: stored in package-level variable "last"`
	return nil
}
