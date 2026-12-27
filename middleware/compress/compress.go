package compress

import (
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/bodyhold"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/fiber/v3/internal/headerlookup"
	"github.com/gofiber/fiber/v3/internal/mediatype"
	"github.com/gofiber/fiber/v3/internal/precondition"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

func shouldSkip(c fiber.Ctx) bool {
	// A HEAD is not among these: it carries the coding, the length and the tag of the GET (RFC 9110 Section 9.3.2),
	// which only encoding the content it does not send gives it. The file server is asked for the file of a HEAD
	// for that, see precondition.SendForHead.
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

		// The file server reads no file for a HEAD, which would leave nothing here to give the coding of the GET,
		// so it is asked for the file it sends that GET. Only where the request allows the coding: the file is
		// opened for it, and read by middleware behind this one that reads the stream of a GET.
		if c.Method() == fiber.MethodHead && wouldEncodeRequest(c) {
			precondition.SendForHead(c.RequestCtx())
		}

		// Continue stack
		if err := c.Next(); err != nil {
			return err
		}

		if shouldSkip(c) {
			// The 304 names the response the 200 would have been (RFC 9110 Section 15.4.5), whose tag is made weak
			// below when it is encoded: a strong one here would replace it in the client's cache and name the
			// unencoded bytes there. Whether the content is large enough to be encoded is not known without it, and
			// a weak tag holds for either; what the fields of the 304 tell is asked.
			if c.Res().StatusCode() == fiber.StatusNotModified && wouldEncode(c) {
				weakenTag(c)
			}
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

		if c.GetRespHeader(fiber.HeaderContentEncoding) != "" {
			weakenTag(c)
		}

		appendVaryAcceptEncoding(c)

		return nil
	}
}

// wouldEncode reports whether a 304 stands for a 200 the middleware encodes, as far as the request and the fields
// of the 304 tell: shouldSkip leaves a response that is encoded already, that forbids the transformation or that
// is an event stream as it is. What only the content tells, its size and whether fasthttp compresses its type, is
// not asked, and the tag of such a 304 goes out weak.
func wouldEncode(c fiber.Ctx) bool {
	respHeader := &c.Response().Header
	return len(respHeader.ContentEncoding()) == 0 && !hasResponseNoTransform(c) &&
		!mediatype.IsEventStream(respHeader.ContentType()) && wouldEncodeRequest(c)
}

// wouldEncodeRequest reports whether the request is one the middleware encodes the 200 of: shouldSkip leaves the
// response to a range request, or to one that forbids the transformation, as it is, and so does a request that
// accepts no coding the middleware has.
func wouldEncodeRequest(c fiber.Ctx) bool {
	return c.Get(fiber.HeaderRange) == "" &&
		!c.HasHeaderValue(fiber.HeaderCacheControl, "no-transform") &&
		negotiateEncoding(c.AcceptEncoding()) != ""
}

// weakenTag makes a strong ETag of the response weak. The tag names the unencoded bytes, so it is no strong
// validator of the encoded ones (RFC 9110 Section 8.8.1), and whoever made it, a handler or the etag middleware
// behind this one, judged the request's conditions against it: a tag made anew of the encoded bytes would be one
// that the conditions of the next request are never compared with. Weak, it still matches there under the weak
// comparison of If-None-Match (Section 13.1.2), as nginx leaves it when it compresses.
func weakenTag(c fiber.Ctx) {
	// Whatever case the handler spelled the name in under DisableHeaderNormalizing: field names are
	// case-insensitive (RFC 9110 Section 5.1).
	respHeader := &c.Response().Header
	canonical := headerlookup.Canonical(c) && fieldname.Canonical(respHeader)
	tag := strongTag(respHeader, canonical)
	if len(tag) == 0 {
		return
	}
	weak := "W/" + string(tag)
	// One line, under the canonical name: Set alone would leave a differently spelled line beside it.
	fieldname.Del(respHeader, fiber.HeaderETag, canonical)
	c.Set(fiber.HeaderETag, weak)
}

// strongTag returns the first strong tag among the ETag lines, so a weak line
// before it does not leave the strong one on the compressed response.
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
					quality = headerlist.Weight(value)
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
	compressBody(c.RequestCtx(), compressor)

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

type oldBodyKey struct{}

// compressBody runs compressor, which is fasthttp's: once it has encoded a body, it puts the buffer it finds on the
// response into a pool, while a handler may still hold what c.Response().Body() returned from the buffer the body was in.
// So the body is set raw for it, on top of a spare buffer, and the one it was in goes back when the request ends.
func compressBody(ctx *fasthttp.RequestCtx, compressor fasthttp.RequestHandler) {
	resp := &ctx.Response
	if resp.IsBodyStream() || ctx.LastTimeoutErrorResponse() != nil {
		compressor(ctx) // it leaves the buffer alone, and a handler that timed out may still write to it
		return
	}
	body := resp.Body()
	resp.ResetBody()
	spare := fasthttp.AcquireResponse()
	own := resp.SwapBody(spare.SwapBody(nil))
	own = own[:min(len(body), cap(own))] // as it was, unless body is raw; fasthttp's pool learns what sizes to keep from it
	resp.SetBodyRaw(body)
	compressor(ctx)

	if len(resp.Header.ContentEncoding()) > 0 {
		spare.SwapBody(own)
		bodyhold.Release(ctx, oldBodyKey{}, spare)
		return
	}
	// Not encoded: the response gets its buffer back, so that what it sends is its own.
	resp.ResetBody()
	spare.SwapBody(resp.SwapBody(own))
	fasthttp.ReleaseResponse(spare)
	if len(own) == 0 || &own[0] != &body[0] {
		resp.SetBodyRaw(body)
	}
}
