// Package combine groups handlers that each decide whether a request may continue, such as authentication middleware,
// into a single handler. Any lets a request through when one of its handlers does, and All requires all of them. Groups
// can be nested:
//
//	combine.Any(apiKey, combine.All(jwt, isAdmin))
//
// accepts an API key, or the JWT of an administrator.
//
// A handler lets a request through by calling c.Next(). If it returns without calling it, the request is refused,
// whatever the handler returned.
//
// The handlers get a wrapper around the context, which is how a group notices their c.Next(). Everything in fiber.Ctx
// works as usual, but a type assertion to the custom context of an app fails.
package combine

import (
	"fmt"
	"slices"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/handlergroup"
)

// Any returns a handler that lets a request through when one of handlers does. It runs them in order until one calls
// c.Next(), so each has to be enough on its own. Middleware that its Next option skips, or that never refuses a
// request, lets the request through too.
//
// When a handler refuses the request, Any undoes its changes to the response, the Locals, the context, and the settings
// of ViewBind, Redirect and Bind before the next one runs, and puts back the cookies that encryptcookie decrypted. It
// does not undo other changes to the request itself, to the inside of a value that was stored before the group, or to
// the fields that a custom Ctx adds.
//
// When every handler refuses, the client gets the answer of the last one, with the WWW-Authenticate and
// Proxy-Authenticate challenges of all of them. If a handler answered with a 5xx, or returned an error that is not a
// *fiber.Error, that answer is sent instead, so an outage does not look like wrong credentials.
//
// Any panics if it is given no handlers or a nil one.
func Any(handlers ...fiber.Handler) fiber.Handler {
	handlers = members("Any", handlers)
	return func(c fiber.Ctx) error {
		if group, ok := c.(*handlergroup.Group); ok {
			group.Handlers, group.Any = handlers, true
			return nil
		}
		return serveAny(c, handlers)
	}
}

// All returns a handler that lets a request through when all of handlers do. It runs them in order until one refuses
// the request, each inside the c.Next() of the one before it, like the handlers of a route.
//
// All panics if it is given no handlers or a nil one.
func All(handlers ...fiber.Handler) fiber.Handler {
	handlers = members("All", handlers)
	return func(c fiber.Ctx) error {
		if group, ok := c.(*handlergroup.Group); ok {
			group.Handlers = handlers
			return nil
		}
		return serveAll(c, handlers)
	}
}

// members returns a copy of the handlers of a group, so the caller cannot change them later. It panics if there are
// none, since an empty group cannot refuse anything, and if one is nil, which would otherwise only fail once a request
// reaches it.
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
