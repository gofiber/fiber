package compress

import (
	"bytes"
	"math"
	"math/bits"
	"slices"
	"strings"
	"sync"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/bodyhold"
	"github.com/gofiber/fiber/v3/internal/byterange"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/filestream"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/fiber/v3/internal/headerlookup"
	"github.com/gofiber/fiber/v3/internal/mediatype"
	"github.com/gofiber/fiber/v3/internal/precondition"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/internal/requestwatch"
	"github.com/gofiber/fiber/v3/internal/sizedstream"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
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
	// Several Vary lines are one list (RFC 9110 §5.3), and setVary keeps only one line.
	vary := utils.UnsafeString(headerlist.Join(varyLines(c)))
	if vary == "" {
		setVary(c, fiber.HeaderAcceptEncoding)
		return
	}
	if headerlist.ContainsFold(vary, "*") || headerlist.ContainsFold(vary, fiber.HeaderAcceptEncoding) {
		return
	}
	setVary(c, vary+", "+fiber.HeaderAcceptEncoding)
}

// varyLines returns the Vary lines of the response, in any spelling the handler can have given the name.
func varyLines(c fiber.Ctx) [][]byte {
	header := &c.Response().Header
	return fieldname.Lines(header, fiber.HeaderVary, varyCanonical(c, header))
}

// varyCanonical is false too if only the response has normalizing switched off.
func varyCanonical(c fiber.Ctx, header *fasthttp.ResponseHeader) bool {
	return headerlookup.Canonical(c) && fieldname.Canonical(header)
}

// setVary replaces the lines varyLines returns with one that holds value.
func setVary(c fiber.Ctx, value string) {
	header := &c.Response().Header
	if !varyCanonical(c, header) {
		fieldname.Del(header, fiber.HeaderVary, false)
	}
	header.Set(fiber.HeaderVary, value) // in the place of the first line, if there is one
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

		// A file has one date for its encoded and its unencoded form, so a client that holds a part of the encoded one
		// would be sent the rest of the other.
		if hasDatedRange(c) {
			byterange.WeakenDate(c.RequestCtx(), encodesFile)
		}

		// The file server reads no file for a HEAD, which would leave nothing here to give the coding of the GET,
		// so it is asked for the file it sends that GET. Only where the request allows the coding: the file is
		// opened for it, and read by middleware behind this one that reads the stream of a GET.
		if c.Method() == fiber.MethodHead && wouldEncodeRequest(c) {
			precondition.SendForHead(c.RequestCtx())
		}

		// A request that names no coding gets its answer as without the middleware.
		if c.AcceptEncoding() != "" {
			netHTTPWhole.Ask(c.RequestCtx())
			filestream.Watch(c.RequestCtx())
		}

		before := answer.Before(c.RequestCtx())
		// Continue stack
		if err := c.Next(); err != nil {
			return err
		}

		// A handler timeout.New gave up on may still write the response.
		if before.After(c.IsAbandoned()).Unfinished() {
			return nil
		}

		if shouldSkip(c) {
			// The 304 names the response the 200 would have been (RFC 9110 Section 15.4.5), whose tag is made weak
			// below when it is encoded: a strong one here would replace it in the client's cache and name the
			// unencoded bytes there. Whether the content is large enough to be encoded is not known without it, and
			// a weak tag holds for either; what the fields of the 304 tell is asked. The length of the unencoded
			// content is that of neither the 200 nor, on a HEAD answered without the content, the GET, and may not
			// be sent (RFC 9110 Section 8.6).
			if (c.Res().StatusCode() == fiber.StatusNotModified || namesContentOfGet(c)) && wouldEncode(c) {
				if encodesNamed(&c.Response().Header) {
					c.Response().Header.Del(fiber.HeaderContentLength)
					dropDigests(c)
				}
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

		holdsValue := requestwatch.HoldsValue(c)
		compressWith(c, compressor, encoding)
		if holdsValue {
			requestwatch.Recoded(c)
		}

		if c.GetRespHeader(fiber.HeaderContentEncoding) != "" {
			dropDigests(c)
			weakenTag(c)
		}

		appendVaryAcceptEncoding(c)

		return nil
	}
}

// hasDatedRange reports whether the request asks for a range on the condition of a date.
func hasDatedRange(c fiber.Ctx) bool {
	header, canonical := &c.Request().Header, headerlookup.Canonical(c)
	if len(fieldname.First(header, fiber.HeaderRange, canonical)) == 0 {
		return false
	}
	ifRange := fieldname.First(header, fiber.HeaderIfRange, canonical)
	// An entity tag has a quote in its first three characters (RFC 9110 Section 13.1.5).
	return len(ifRange) > 0 && bytes.IndexByte(ifRange[:min(len(ifRange), 3)], '"') < 0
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

// namesContentOfGet reports whether the response answers a HEAD with the length of content that it does not hold, as a
// handler of net/http and an upstream do, and fasthttp would encode that content on a GET.
func namesContentOfGet(c fiber.Ctx) bool {
	respHeader := &c.Response().Header
	return c.Method() == fiber.MethodHead && !c.Res().Written() && respHeader.ContentLength() > 0 && encodesNamed(respHeader)
}

// encodesNamed reports whether fasthttp would encode the content that the length and the type in h name. One that is
// not there rules nothing out.
func encodesNamed(h *fasthttp.ResponseHeader) bool {
	length := h.ContentLength()
	return (length <= 0 || length >= minEncodedLen) && encodesType(h.ContentType())
}

// digestFields are the digests of the bytes that are sent (RFC 9530 Sections 2 and 3).
var digestFields = []string{"Content-Digest", "Repr-Digest"}

// dropDigests removes the digests of the unencoded content, in any spelling and from the trailer section too.
func dropDigests(c fiber.Ctx) {
	respHeader := &c.Response().Header
	if headerlookup.Canonical(c) && fieldname.Canonical(respHeader) && !fieldname.HasTrailers(respHeader) {
		// DelSet allocates.
		for _, name := range digestFields {
			respHeader.Del(name)
		}
		return
	}
	fieldname.DelSet(respHeader, digestFields)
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

type headerLine struct {
	name  string
	value []byte
}

// appendAcceptEncoding appends copies of the Accept-Encoding lines of h, in every spelling the compressor reads.
func appendAcceptEncoding(dst []headerLine, h *fasthttp.RequestHeader) []headerLine {
	if !h.NormalizingDisabled() {
		for _, line := range h.PeekAll(fiber.HeaderAcceptEncoding) {
			dst = append(dst, headerLine{name: fiber.HeaderAcceptEncoding, value: utils.CopyBytes(line)})
		}
		return dst
	}
	for k, v := range h.All() {
		if utils.EqualFold(utils.UnsafeString(k), fiber.HeaderAcceptEncoding) {
			dst = append(dst, headerLine{name: string(k), value: utils.CopyBytes(v)})
		}
	}
	return dst
}

// compressWith runs fasthttp's compressor for the negotiated encoding, handing
// it the bare token in place of the client's Accept-Encoding, and restores the
// handler's Vary afterwards.
func compressWith(c fiber.Ctx, compressor fasthttp.RequestHandler, encoding string) {
	// The compressor merges Accept-Encoding into the first Vary line byte for
	// byte; the handler's lines go back as one list.
	vary := string(headerlist.Join(varyLines(c)))

	// Set in place, not with the header swapped out: a net/http handler that flushed may still run, and fasthttp reads
	// the method and the URL to log its panic.
	header := &c.Request().Header
	var buf [4]headerLine
	saved := appendAcceptEncoding(buf[:0], header)
	for _, line := range saved {
		header.Set(line.name, encoding)
	}
	compressBody(c.RequestCtx(), compressor, encoding)

	for i, line := range saved {
		if slices.ContainsFunc(saved[:i], func(l headerLine) bool { return l.name == line.name }) {
			header.AddBytesV(line.name, line.value)
		} else {
			// Set keeps the first line in place, where Del would swap the last header into it.
			header.SetBytesV(line.name, line.value)
		}
	}
	if vary != "" {
		setVary(c, vary)
	}
}

// encodedTypes are the beginnings of the content types fasthttp encodes, see its isCompressibleContentType.
var encodedTypes = [...]string{"text/", "application/", "image/svg", "image/x-icon", "font/", "multipart/"}

// minEncodedLen is the length from which fasthttp encodes a body that is not a stream, see its minCompressLen.
const minEncodedLen = 200

// encodesType reports whether fasthttp encodes a body of contentType.
func encodesType(contentType []byte) bool {
	for _, prefix := range encodedTypes {
		if len(contentType) >= len(prefix) && utils.EqualFold(utils.UnsafeString(contentType[:len(prefix)]), prefix) {
			return true
		}
	}
	return false
}

// encodesFile reports whether the middleware encodes a file of contentType. A file is sent as a stream, so its size does
// not matter.
func encodesFile(contentType []byte) bool {
	return !mediatype.IsEventStream(contentType) && encodesType(contentType)
}

// encodesBuffer reports whether fasthttp's compressors encode the body of resp and pool its buffer. They leave the buffer
// alone if the body is a stream, is shorter than 200 bytes or is of another type.
func encodesBuffer(resp *fasthttp.Response) bool {
	return !resp.IsBodyStream() && len(resp.Body()) >= minEncodedLen && encodesType(resp.Header.ContentType())
}

// maxReadStream is the longest file that is read into memory to be encoded.
const maxReadStream = 1 << 20

// netHTTPWhole asks for the response of a net/http handler as a whole, up to the same length and unless the handler flushes
// it. One that declares its length, as http.FileServer does, would be streamed from 64 KB on.
var netHTTPWhole = requesthold.Whole(maxReadStream)

// isShortFile reports whether the response is streamed from a file of that length, as most are, and of a type fasthttp
// encodes. What another stream comes from can be slow, or wait for the client to have read the start. Of a file that
// answers a HEAD nothing is read.
func isShortFile(ctx *fasthttp.RequestCtx) bool {
	length := ctx.Response.Header.ContentLength()
	return filestream.IsFile(ctx) && !ctx.IsHead() &&
		length >= minEncodedLen && length <= maxReadStream && encodesType(ctx.Response.Header.ContentType())
}

// hasLeft reports whether the client has given up the request, see requesthold.ClientLeft.
func hasLeft(ctx *fasthttp.RequestCtx) bool {
	select {
	case <-requesthold.ClientLeft(ctx):
		return true
	default:
		return false
	}
}

// compressBody runs compressor, which is fasthttp's. That one puts the buffer of a body it encodes into a pool at once,
// while a handler may still hold what c.Response().Body() returned from it. So the body moves to another buffer first,
// and the one it was in is reused once the request has ended.
//
// A short file is read and encoded at once, which fasthttp does on one goroutine per CPU. Otherwise it would keep an
// encoder of its own, 9 MB for brotli and 18 MB for zstd, until the client has read it, and over HTTP/2 a browser asks for
// all files of a page at the same time. For the middleware in front it stays a stream without a length.
//
// Once the request has timed out, the compressor does nothing, as the handler may still run. If the handler is done,
// the body is encoded on a fresh RequestCtx instead, for a middleware in front to store. A stream is left as it is: an
// encoded one has no length, so it would not be stored.
func compressBody(ctx *fasthttp.RequestCtx, compressor fasthttp.RequestHandler, encoding string) {
	resp := &ctx.Response
	if ctx.LastTimeoutErrorResponse() == nil && isShortFile(ctx) && !hasLeft(ctx) && sizedstream.Read(ctx, resp.Header.ContentLength()) {
		coding, encoded := encodeApart(resp.Body(), compressor, encoding)
		resp.SetBodyStream(bytes.NewReader(encoded), -1)
		resp.Header.SetContentEncodingBytes(coding)
		return
	}
	encodes := encodesBuffer(resp)
	var old *spare
	if encodes {
		old = moveBody(resp)
	}
	compressor(ctx)
	if encodes && len(resp.Header.ContentEncoding()) == 0 && finishedLate(ctx) {
		if coding, encoded := encodeApart(resp.Body(), compressor, encoding); len(coding) > 0 {
			resp.Header.SetContentEncodingBytes(coding)
			resp.SetBodyRaw(encoded)
		}
	}
	if old != nil {
		bodyhold.Keep(ctx, spareKey{}, old)
	}
}

// encodeApart encodes body with compressor on a fresh RequestCtx, and returns it with its coding.
func encodeApart(body []byte, compressor fasthttp.RequestHandler, encoding string) (coding, encoded []byte) { //nolint:nonamedreturns // gocritic unnamedResult prefers naming the two
	fresh := new(fasthttp.RequestCtx)
	fresh.Request.Header.Set(fiber.HeaderAcceptEncoding, encoding)
	fresh.Response.SetBodyRaw(body)
	compressor(fresh)
	return fresh.Response.Header.ContentEncoding(), fresh.Response.Body()
}

// finishedLate reports whether the request has timed out but its response is finished: a timeout.New in front answered.
// No handler behind the middleware was given up on, which the caller has asked.
func finishedLate(ctx *fasthttp.RequestCtx) bool {
	// Not UserValue, which reads without a lock.
	inFront, ok := ctx.Value(wiretarget.TimeoutAnswerKey).(*wiretarget.TimeoutAnswer)
	return ok && inFront.Sent() && !inFront.Foreign(ctx)
}

// moveBody gives resp a spare buffer with a copy of its body, and returns the one the body was in. A body set with
// SetBodyRaw is in no buffer of the response and stays where it is, but the buffer may have held an earlier one.
//
// fasthttp's pool learns which sizes to keep from the lengths of what it gets. So it gets a buffer as full as the one it
// would have got, rather than an empty one, and the spares have pools of their own.
func moveBody(resp *fasthttp.Response) *spare {
	body := resp.Body()
	resp.ReleaseBody(math.MaxInt) // only drops a raw body
	buffered := resp.Body()       // empty if that was one, nil if there is no buffer either
	if cap(buffered) == 0 {
		resp.SetBodyRaw(body)
		return nil
	}
	pool := &spares[bits.Len(uint(len(buffered)))]
	s, ok := pool.Get().(*spare)
	if !ok {
		s = &spare{pool: pool}
	}
	s.resp.SetBody(buffered)
	s.resp.SwapBody(resp.SwapBody(s.resp.SwapBody(nil)))
	if len(buffered) == 0 {
		resp.SetBodyRaw(body)
	}
	return s
}

type spareKey struct{}

// spares has the spare buffers, by the size of the body that was in them last, so that the next one fits.
var spares [bits.UintSize + 1]sync.Pool

// spare is a response used for its buffer alone.
type spare struct {
	pool *sync.Pool
	resp fasthttp.Response
}

// GiveBack returns s to its pool, see bodyhold.
func (s *spare) GiveBack() { s.pool.Put(s) }
