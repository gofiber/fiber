// Package combine groups handlers that each decide whether a request goes on, as the authentication middleware do,
// into a single handler. Any lets a request through when one of its handlers does, All when all of them do, and the
// groups nest:
//
//	combine.Any(apiKey, combine.All(jwt, isAdmin))
//
// lets a request through with an API key, or with the JWT of an administrator.
//
// A handler lets a request through by calling c.Next(). One that returns without calling it refuses the request,
// whatever it returns.
package combine

import (
	"fmt"
	"slices"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/handlergroup"
)

// Any returns a handler that lets a request through when one of handlers does. It runs them in order until one calls
// c.Next(), so each of them has to be enough on its own: one that is skipped by its Next option, or that refuses
// nothing, lets the request through too.
//
// What a handler that refused the request changed is undone before the next one runs: the response, the Locals, the
// context, and the settings of ViewBind, Redirect and Bind. Changes to the request itself stay, and so do those inside
// a value that was stored before the group and those to the fields a custom Ctx adds.
//
// When no handler lets the request through, the client gets the answer of the last one, with the WWW-Authenticate and
// Proxy-Authenticate challenges of all of them. A handler that broke, which answered with a 5xx or returned an error
// that is not a *fiber.Error, has its answer sent instead, so that an outage does not look like wrong credentials.
//
// It panics when it is given no handler, or a nil one.
func Any(handlers ...fiber.Handler) fiber.Handler {
	handlers = members("Any", handlers)
	if len(handlers) == 1 {
		return handlers[0]
	}
	return func(c fiber.Ctx) error {
		if group, ok := c.(*handlergroup.Group); ok {
			group.Handlers, group.Any = handlers, true
			return nil
		}
		return serveAny(c, handlers)
	}
}

// All returns a handler that lets a request through when all of handlers do. It runs them in order, each one inside
// the c.Next() of the one before it, as handlers of a route run, until one refuses the request.
//
// It panics when it is given no handler, or a nil one.
func All(handlers ...fiber.Handler) fiber.Handler {
	handlers = members("All", handlers)
	if len(handlers) == 1 {
		return handlers[0]
	}
	return func(c fiber.Ctx) error {
		if group, ok := c.(*handlergroup.Group); ok {
			group.Handlers = handlers
			return nil
		}
		return serveAll(c, handlers)
	}
}

// members returns the handlers of a group, copied so that the caller cannot change them later. A group of none has
// nothing to refuse a request with, and a nil handler would only fail once a request gets to it, so both panic.
func members(group string, handlers []fiber.Handler) []fiber.Handler {
	if len(handlers) == 0 {
		panic("combine: " + group + " needs at least one handler")
	}
	for i, handler := range handlers {
		if handler == nil {
			panic(fmt.Sprintf("combine: %s handler %d is nil", group, i))
		}
	}
	return slices.Clone(handlers)
}
