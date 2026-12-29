package etag

import (
	"github.com/gofiber/fiber/v3"
)

// Config defines the config for middleware.
type Config struct {
	// Next defines a function to skip this middleware when returned true.
	//
	// Optional. Default: nil
	Next func(c fiber.Ctx) bool
	// Weak has no effect: every tag the middleware makes is weak. The tag is the length and a CRC-32 of the body,
	// which is no strong validator (RFC 9110 Section 8.8.1).
	//
	// Deprecated: set an ETag of your own in the handler for a strong one, which the middleware leaves alone.
	Weak bool
}

// ConfigDefault is the default config
var ConfigDefault = Config{
	Next: nil,
}

// Helper function to set default values
func configDefault(config ...Config) Config {
	// Return default config if nothing provided
	if len(config) < 1 {
		return ConfigDefault
	}

	// Override default config
	cfg := config[0]

	// Set default values

	return cfg
}
