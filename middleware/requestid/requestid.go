package requestid

import (
	"sync"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/bytepolicy"
	"github.com/gofiber/fiber/v3/internal/handlerinfo"
	"github.com/gofiber/fiber/v3/middleware/logger"
	"github.com/gofiber/utils/v2"
	"github.com/gofiber/utils/v2/swar"
)

// The contextKey type is unexported to prevent collisions with context keys defined in
// other packages.
type contextKey int

// The keys for the values in context
const (
	requestIDKey contextKey = iota
)

var registerLogContextTagsOnce sync.Once

// New creates a new middleware handler
func New(config ...Config) fiber.Handler {
	registerLogContextTagsOnce.Do(registerLogContextTags)

	// Set default config
	cfg := configDefault(config...)

	// Return new handler
	return handlerinfo.Describe(func(c fiber.Ctx) error {
		// Don't execute middleware if Next returns true
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}
		rid := c.Get(cfg.Header)
		if !isValidRequestID(rid) {
			// The response has an ID already if the request comes here again, as after c.RestartRouting.
			rid = sanitizeRequestID(utils.CopyString(c.GetRespHeader(cfg.Header)), cfg.Generator)
		}

		// Set new id to response header
		c.Set(cfg.Header, rid)

		// Add the request ID to locals
		fiber.StoreInContext(c, requestIDKey, rid)

		// Continue stack
		return c.Next()
	}, &handlerinfo.Info{Header: cfg.Header})
}

func registerLogContextTags() {
	logger.RegisterContextTag("requestid", FromContext)
	logger.RegisterContextTag("request-id", FromContext)
}

// sanitizeRequestID returns the provided request ID when it is valid, otherwise
// it tries up to three values from the configured generator, then falls back to SecureToken.
func sanitizeRequestID(rid string, generator func() string) string {
	if isValidRequestID(rid) {
		return rid
	}

	for range 3 {
		rid = generator()
		if isValidRequestID(rid) {
			return rid
		}
	}

	// Final fallback: SecureToken always produces a valid ID
	return utils.SecureToken()
}

// isValidRequestID reports whether the request ID contains only visible ASCII
// characters (0x20–0x7E) and is non-empty.
func isValidRequestID(rid string) bool {
	if rid == "" {
		return false
	}

	// Check eight bytes per iteration, finishing inputs of 8+ bytes with
	// one overlapping word; shorter ones are checked byte-wise.
	n := len(rid)
	i := 0
	for ; i+swar.WordLen <= n; i += swar.WordLen {
		if bytepolicy.NonVisibleASCIIMask(swar.Load8(rid, i)) != 0 {
			return false
		}
	}
	if i == n {
		return true
	}
	if n >= swar.WordLen {
		return bytepolicy.NonVisibleASCIIMask(swar.Load8(rid, n-swar.WordLen)) == 0
	}
	for ; i < n; i++ {
		if bytepolicy.IsNonVisibleASCII(rid[i]) {
			return false
		}
	}

	return true
}

// FromContext returns the request ID from context.
// It accepts fiber.CustomCtx, fiber.Ctx, *fasthttp.RequestCtx, and context.Context.
// If there is no request ID, an empty string is returned.
func FromContext(ctx any) string {
	if rid, ok := fiber.ValueFromContext[string](ctx, requestIDKey); ok {
		return rid
	}

	return ""
}
