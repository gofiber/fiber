package expvar

import (
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp/expvarhandler"
)

// New creates a new middleware handler
func New(config ...Config) fiber.Handler {
	// Set default config
	cfg := configDefault(config...)

	// Return new handler
	return func(c fiber.Ctx) error {
		// Don't execute middleware if Next returns true
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		const prefix = "/debug/vars"

		path := c.Path()
		if path == prefix {
			expvarhandler.ExpvarHandler(c.RequestCtx())
			return nil
		}

		// Only /debug/vars and paths beneath it belong to this middleware.
		// Matching on the bare prefix would also swallow sibling routes that
		// merely start with the same characters, e.g. /debug/varsdump.
		if !strings.HasPrefix(path, prefix+"/") {
			return c.Next()
		}

		// The query carries the r filter, so it goes on as the redirect
		// middleware carries it: as received, with the bytes no query of a
		// URI holds percent-encoded, so the Location stays a URI reference.
		location := wiretarget.WithRequestQuery(prefix, utils.UnsafeString(wiretarget.QueryOf(c.Request())))

		return c.Redirect().To(location)
	}
}
