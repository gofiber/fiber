// Package handlergroup tells which handlers a group made by middleware/combine runs. A group is a function, so its
// handlers cannot be read from the outside. Instead, the group is called with a Group in place of a request's context,
// which it fills in without serving anything. The openapi middleware uses this to document the authentication in a
// group.
package handlergroup

import (
	"github.com/gofiber/fiber/v3"
)

// Group is what a group is called with to ask for its handlers. It has no request, so do not pass it to a handler that
// may not be a group.
type Group struct {
	fiber.Ctx
	Handlers []fiber.Handler
	Any      bool // whether one of Handlers is enough to let a request through; otherwise it takes all of them
}
