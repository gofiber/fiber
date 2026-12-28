package responsetime

import (
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/handlerinfo"
)

// New creates a new middleware handler.
func New(config ...Config) fiber.Handler {
	// Set default config
	cfg := configDefault(config...)

	// Return new handler
	return handlerinfo.Describe(func(c fiber.Ctx) error {
		// Don't execute middleware if Next returns true
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		start := time.Now()

		err := c.Next()

		// A handler timeout.New gave up on may still write the response.
		if answer.Of(c.IsAbandoned(), c.RequestCtx()).TimedOut() {
			return err
		}

		// Formatted on the stack, so the header value stays the one allocation it
		// was when Duration.String wrote it.
		var buf [32]byte
		c.Set(cfg.Header, string(appendElapsed(buf[:0], time.Since(start))))

		return err
	}, &handlerinfo.Info{Header: cfg.Header})
}

// appendElapsed appends d as Duration.String formats it, but for the unit of a
// microsecond: String writes "µs", and the micro sign, U+00B5, is not ASCII. A
// field value is to hold visible US-ASCII, SP and HTAB alone (RFC 9110
// Section 5.5), and a recipient makes of other bytes what it will: one that
// takes the field for Latin-1 reads "4.959Âµs". The unit is written "us",
// which time.ParseDuration reads back as it does "µs".
func appendElapsed(dst []byte, d time.Duration) []byte {
	elapsed := d.String()
	if micros, ok := strings.CutSuffix(elapsed, "µs"); ok {
		return append(append(dst, micros...), "us"...)
	}
	return append(dst, elapsed...)
}
