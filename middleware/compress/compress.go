package compress

import (
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/fiber/v3/internal/headerlookup"
	"github.com/gofiber/fiber/v3/internal/mediatype"
	"github.com/gofiber/fiber/v3/middleware/etag"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

func shouldSkip(c fiber.Ctx) bool {
	if c.Method() == fiber.MethodHead {
		return true
	}

	status := c.Res().StatusCode()
	if status < 200 ||
		status == fiber.StatusNoContent ||
		status == fiber.StatusResetContent ||
		status == fiber.StatusNotModified ||
		status == fiber.StatusPartialContent ||
		c.Get(fiber.HeaderRange) != "" ||
		c.HasHeaderValue(fiber.HeaderCacheControl, "no-transform") {
		return true
	}

	// Written counts a stream without draining it, so a streaming response is
	// never mistaken for an empty one.
	if !c.Res().Written() {
		return true
	}

	// Ahead of the costlier reads below, and through the getter: a keyed read of
	// Content-Encoding answers from this same field, after normalizing the name.
	if len(c.Response().Header.ContentEncoding()) > 0 || hasResponseNoTransform(c) {
		return true
	}

	// fasthttp holds a stream's encoder, megabytes for zstd, until the stream
	// ends, and an event stream ends only once the client is noticed gone.
	return mediatype.IsEventStream(c.Response().Header.ContentType())
}

func hasResponseNoTransform(c fiber.Ctx) bool {
	respHeader := &c.Response().Header
	// Lines, not a First gate: an empty first line in a fresh slot peeks as nil and hid the rest.
	for _, line := range fieldname.Lines(respHeader, fiber.HeaderCacheControl, headerlookup.Canonical(c)) {
		for member := range headerlist.AllQuotedPairs(utils.UnsafeString(line)) {
			if utils.EqualFold(member, "no-transform") {
				return true
			}
		}
	}
	return false
}

func appendVaryAcceptEncoding(c fiber.Ctx) {
	// Several Vary lines are one list (RFC 9110 §5.3), and c.Set keeps only one line.
	vary := utils.UnsafeString(headerlist.Join(c.Response().Header.PeekAll(fiber.HeaderVary)))
	if vary == "" {
		c.Set(fiber.HeaderVary, fiber.HeaderAcceptEncoding)
		return
	}
	if headerlist.ContainsFold(vary, "*") || headerlist.ContainsFold(vary, fiber.HeaderAcceptEncoding) {
		return
	}
	c.Set(fiber.HeaderVary, vary+", "+fiber.HeaderAcceptEncoding)
}

// New creates a new middleware handler
func New(config ...Config) fiber.Handler {
	// Set default config
	cfg := configDefault(config...)

	// Setup request handlers
	var (
		fctx       = func(_ *fasthttp.RequestCtx) {}
		compressor fasthttp.RequestHandler
	)

	// Setup compression algorithm
	switch cfg.Level {
	case LevelDefault:
		// LevelDefault
		compressor = fasthttp.CompressHandlerBrotliLevel(
			fctx,
			fasthttp.CompressBrotliDefaultCompression,
			fasthttp.CompressDefaultCompression,
		)
	case LevelBestSpeed:
		// LevelBestSpeed
		compressor = fasthttp.CompressHandlerBrotliLevel(
			fctx,
			fasthttp.CompressBrotliBestSpeed,
			fasthttp.CompressBestSpeed,
		)
	case LevelBestCompression:
		// LevelBestCompression
		compressor = fasthttp.CompressHandlerBrotliLevel(
			fctx,
			fasthttp.CompressBrotliBestCompression,
			fasthttp.CompressBestCompression,
		)
	default:
		// LevelDisabled
		return func(c fiber.Ctx) error {
			return c.Next()
		}
	}

	// Return new handler
	return func(c fiber.Ctx) error {
		// Don't execute middleware if Next returns true
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		// Continue stack
		if err := c.Next(); err != nil {
			return err
		}

		if shouldSkip(c) {
			appendVaryAcceptEncoding(c)
			return nil
		}

		// Negotiate with weights, wildcards and lists honored (RFC 9110 §12.5.3).
		// A request may carry several Accept-Encoding field lines; RFC 9110 §5.3
		// treats them as one comma-separated list, which AcceptEncoding joins.
		encoding := negotiateEncoding(c.AcceptEncoding())
		if encoding == "" {
			appendVaryAcceptEncoding(c)
			return nil
		}

		compressWith(c, compressor, encoding)

		// Whatever case the handler spelled the name in under
		// DisableHeaderNormalizing: field names are case-insensitive
		// (RFC 9110 §5.1), and a strong tag left as it was would name the
		// uncompressed representation.
		respHeader := &c.Response().Header
		canonical := headerlookup.Canonical(c) && fieldname.Canonical(respHeader)
		if tag := strongTag(respHeader, canonical); len(tag) > 0 {
			if c.GetRespHeader(fiber.HeaderContentEncoding) != "" {
				var recalculated string
				if c.Response().IsBodyStream() {
					// The encoded bytes are not in memory to hash; a weak validator still names the representation.
					recalculated = "W/" + string(tag)
				} else {
					recalculated = string(etag.Generate(c.Response().Body()))
				}
				// One line, under the canonical name: Set alone would leave a
				// differently spelled line beside it naming the old bytes.
				fieldname.Del(respHeader, fiber.HeaderETag, canonical)
				c.Set(fiber.HeaderETag, recalculated)
			}
		}

		appendVaryAcceptEncoding(c)

		return nil
	}
}

// strongTag returns the first strong tag among the ETag lines, so a weak line
// before it does not leave the strong one naming the uncompressed bytes.
func strongTag(h *fasthttp.ResponseHeader, canonical bool) []byte { //nolint:revive // flag-parameter: canonical is a property of the header store
	for _, tag := range fieldname.Lines(h, fiber.HeaderETag, canonical) {
		if len(tag) > 0 && !strings.HasPrefix(utils.UnsafeString(tag), "W/") {
			return tag
		}
	}
	return nil
}

// supportedEncodings lists the content codings the middleware can produce, in preference order.
var supportedEncodings = [...]string{"br", "zstd", "gzip", "deflate"}

// negotiateEncoding picks the supported coding the client weighs highest in
// Accept-Encoding (RFC 9110 §12.5.3); "" when none is acceptable or the header is absent.
func negotiateEncoding(accept string) string {
	best := ""
	bestQuality := 0.0
	for _, offer := range supportedEncodings {
		if quality := encodingQuality(accept, offer); quality > bestQuality {
			best, bestQuality = offer, quality
		}
	}
	return best
}

// encodingQuality returns the weight Accept-Encoding gives a coding: its own entry, else the wildcard's, else 0.
func encodingQuality(accept, offer string) float64 {
	wildcard := 0.0
	for element := range headerlist.All(accept) {
		token, params := element, ""
		if i := strings.IndexByte(element, ';'); i >= 0 {
			// VisitHeaderParams expects the parameters with their leading ';'.
			token, params = element[:i], element[i:]
		}
		token = utils.TrimSpace(token)
		if token != "*" && !utils.EqualFold(token, offer) {
			continue
		}
		// An element carries other parameters than the weight, and an absent or
		// malformed q leaves the default weight of 1 (RFC 9110 §12.4.2).
		quality := 1.0
		if params != "" {
			fasthttp.VisitHeaderParams(utils.UnsafeBytes(params), func(key, value []byte) bool {
				if len(key) == 1 && (key[0] == 'q' || key[0] == 'Q') {
					if parsed, err := fasthttp.ParseUfloat(value); err == nil {
						quality = parsed
					}
					return false
				}
				return true
			})
		}
		if token == "*" {
			wildcard = quality
			continue
		}
		return quality
	}
	return wildcard
}

// compressWith runs fasthttp's compressor for the negotiated encoding, handing
// it the bare token, and restores the client's Accept-Encoding and the
// handler's Vary afterwards.
func compressWith(c fiber.Ctx, compressor fasthttp.RequestHandler, encoding string) {
	header := &c.Request().Header
	lines := header.PeekAll(fiber.HeaderAcceptEncoding)
	saved := make([][]byte, len(lines))
	for i, line := range lines {
		saved[i] = utils.CopyBytes(line)
	}
	// The compressor merges Accept-Encoding into the first Vary line byte for
	// byte; the handler's lines go back as one list.
	respHeader := &c.Response().Header
	vary := string(headerlist.Join(respHeader.PeekAll(fiber.HeaderVary)))

	header.Set(fiber.HeaderAcceptEncoding, encoding)
	compressor(c.RequestCtx())

	if len(saved) == 0 {
		// A spelling PeekAll misses (normalizing off): drop the line added above.
		header.Del(fiber.HeaderAcceptEncoding)
	} else {
		// Set keeps the first line in place, where Del would swap the last header into it.
		header.SetBytesV(fiber.HeaderAcceptEncoding, saved[0])
		for _, line := range saved[1:] {
			header.AddBytesV(fiber.HeaderAcceptEncoding, line)
		}
	}
	if vary != "" {
		respHeader.Set(fiber.HeaderVary, vary)
	}
}
