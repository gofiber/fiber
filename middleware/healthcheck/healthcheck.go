package healthcheck

import (
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/handlerinfo"
)

// healthResponse represents the JSON/XML/MsgPack/CBOR response structure.
type healthResponse struct {
	Status string `json:"status" xml:"status" msgpack:"status" cbor:"status"`
}

// New returns a health-check handler that responds based on the provided
// configuration.
func New(config ...Config) fiber.Handler {
	cfg := configDefault(config...)

	return handlerinfo.Describe(func(c fiber.Ctx) error {
		// Don't execute middleware if Next returns true
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		if c.Method() != fiber.MethodGet && c.Method() != fiber.MethodHead {
			return c.Next()
		}

		healthy := cfg.Probe(c)
		statusCode := fiber.StatusOK
		statusMessage := "OK"

		if !healthy {
			statusCode = fiber.StatusServiceUnavailable
			statusMessage = "Service Unavailable"
		}

		// Set the status code
		c.Status(statusCode)

		// The answer holds only for now. A cache would repeat a 200 that does not say so once the probe fails.
		if !fieldname.Has(&c.Response().Header, fiber.HeaderCacheControl) {
			c.Set(fiber.HeaderCacheControl, "no-store")
		}

		// Return response based on configured format
		switch cfg.ResponseFormat {
		case FormatJSON:
			return c.JSON(healthResponse{Status: statusMessage})
		case FormatXML:
			return c.XML(healthResponse{Status: statusMessage})
		case FormatMsgPack:
			return c.MsgPack(healthResponse{Status: statusMessage})
		case FormatCBOR:
			return c.CBOR(healthResponse{Status: statusMessage})
		default: // FormatText
			return c.SendString(statusMessage)
		}
	}, &handlerinfo.Info{MediaType: cfg.ResponseFormat.mediaType()})
}

// mediaType is the media type of the answers in format f.
func (f ResponseFormat) mediaType() string {
	switch f {
	case FormatJSON:
		return fiber.MIMEApplicationJSON
	case FormatXML:
		return fiber.MIMEApplicationXML
	case FormatMsgPack:
		return fiber.MIMEApplicationMsgPack
	case FormatCBOR:
		return fiber.MIMEApplicationCBOR
	default: // FormatText
		return fiber.MIMETextPlainCharsetUTF8
	}
}
