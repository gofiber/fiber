// Package handlergroup tells which handlers a group made by middleware/combine runs. A handler is a function, from
// which they cannot be read, so the group itself is asked: called with a Group in the place of a request's context, it
// fills that in and serves nothing. The openapi middleware documents the authentication in a group that way.
package handlergroup

import (
	"github.com/gofiber/fiber/v3"
)

// Group is what a group is asked with. It has no request, so a handler that is not known to be a group must not get it.
type Group struct {
	fiber.Ctx
	Handlers []fiber.Handler
	Any      bool // one of Handlers is enough to let a request through, rather than all of them
}
