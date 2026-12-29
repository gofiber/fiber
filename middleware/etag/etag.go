package etag

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"slices"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer"
	internaletag "github.com/gofiber/fiber/v3/internal/etag"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/freshness"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/fiber/v3/internal/headerlookup"
	"github.com/gofiber/fiber/v3/internal/mediatype"
	"github.com/gofiber/fiber/v3/internal/precondition"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/internal/sizedstream"
	"github.com/gofiber/utils/v2"
	"github.com/gofiber/utils/v2/simd"
	"github.com/valyala/bytebufferpool"
)

// maxTagLen is the maximum length of a weak ETag: W/"<10-digit len>-<10-digit crc32>".
const maxTagLen = 25

// crc32q computes the checksum in a tag. hash/crc32 is fast only for the IEEE and
// Castagnoli polynomials, and another polynomial here would change every tag.
var crc32q = simd.NewCRC32(polynomial)

const polynomial = 0xD5828281

// blocks holds the buffers tagFile reads a file through.
var blocks bytebufferpool.Pool

const blockSize = 64 << 10

// Generate returns an ETag for body in the strong form, without the W/ prefix. It is made of the length and a CRC-32,
// which two bodies can share, so it is no strong validator (RFC 9110 Section 8.8.1): send the tag of GenerateWeak, as
// the middleware does, or one of your own that changes with every change of the content.
func Generate(body []byte) []byte {
	if uint64(len(body)) > uint64(math.MaxUint32) {
		return nil
	}
	var buf [maxTagLen]byte
	return slices.Clone(appendTag(buf[:0], len(body), crc32q.Checksum(body), false))
}

// GenerateWeak returns a weak ETag for body.
func GenerateWeak(body []byte) []byte {
	if uint64(len(body)) > uint64(math.MaxUint32) {
		return nil
	}
	var buf [maxTagLen]byte
	return slices.Clone(appendTag(buf[:0], len(body), crc32q.Checksum(body), true))
}

// tagFile returns the tag GenerateWeak makes of the size bytes of file, which it reads in blocks, or nil if file
// delivers any other number of bytes.
func tagFile(file io.Reader, size int) []byte {
	buf := blocks.Get()
	defer blocks.Put(buf)
	buf.B = slices.Grow(buf.B[:0], blockSize)[:blockSize]

	var sum uint32
	read := 0
	for {
		n, err := io.ReadFull(file, buf.B)
		sum = update(sum, buf.B[:n])
		read += n
		if err != nil {
			if read != size || (!errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF)) {
				return nil
			}
			return appendTag(nil, size, sum, true)
		}
	}
}

// update adds p to sum, the checksum of what came before it, and overwrites the start of p. The checksum of the whole
// is that of p alone with sum added to its first four bytes, as the CRC-32 starts out by adding all ones there.
func update(sum uint32, p []byte) uint32 {
	if len(p) < 4 {
		return crc32.Update(sum, crc32.MakeTable(polynomial), p)
	}
	binary.LittleEndian.PutUint32(p, binary.LittleEndian.Uint32(p)^sum)
	return crc32q.Checksum(p)
}

// appendTag appends a strong or weak ETag for a body of size bytes with the checksum sum to dst.
// The caller must verify that size <= math.MaxUint32.
func appendTag(dst []byte, size int, sum uint32, weak bool) []byte { //nolint:revive // flag-parameter: selects strong or weak ETag format
	if weak {
		dst = append(dst, 'W', '/')
	}
	dst = append(dst, '"')
	dst = appendUint(dst, uint32(size)) // #nosec G115 -- length checked by caller
	dst = append(dst, '-')
	dst = appendUint(dst, sum)
	return append(dst, '"')
}

// New creates a new middleware handler
func New(config ...Config) fiber.Handler {
	// Set default config
	cfg := configDefault(config...)

	normalizedHeaderETag := []byte("Etag")

	// Return new handler
	return func(c fiber.Ctx) error {
		// Don't execute middleware if Next returns true
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		// The response to a PUT may carry a validator only if the content was saved as it was sent, and only that of
		// the new representation (RFC 9110 Section 9.3.4). The handler alone knows whether that holds.
		if c.Method() == fiber.MethodPut {
			return c.Next()
		}

		// An If-Match is judged below, once the response is there. A file server among the handlers would refuse one
		// that names entity tags without the tag the 200 has, so it is told to send the whole file, which the tag is
		// made of, to read it for a HEAD as well, and to leave the condition to this middleware.
		ifMatch := isConditional(c.Method()) && sendsIfMatch(c)
		if ifMatch {
			precondition.Defer(c.RequestCtx())
		}

		// A file server or a cache among the handlers answers a validator with 304, and a Range with 206. Both have to
		// carry the tag that the 200 would (RFC 9110 Sections 15.4.5 and 15.3.7), which is made of the whole content.
		if isConditional(c.Method()) && selects(c) {
			precondition.TagWith(c.RequestCtx(), tagFile)
		}

		before := answer.Before(c.RequestCtx())
		requesthold.Everything.Ask(c.RequestCtx()) // the tag is made of the whole response

		// Return err if next handler returns one
		if err := c.Next(); err != nil {
			return err
		}

		// A handler timeout.New gave up on may still write the response.
		if before.After(c.IsAbandoned()).Unfinished() {
			return nil
		}

		// Don't generate ETags for invalid responses
		if status := c.Res().StatusCode(); status != fiber.StatusOK {
			if status == fiber.StatusPartialContent {
				precondition.TagPart(c.RequestCtx())
			}
			return nil
		}
		// Skip ETag if any field line is already present, whatever case the
		// handler spelled the name in — a second line would be a conflicting
		// validator (RFC 9110 Section 8.8.3). Checked before a stream is read,
		// which it then need not be.
		//
		// fasthttp canonicalizes ETag to "Etag", which a byte-exact read of
		// fiber.HeaderETag misses where the store does not normalize: Lines
		// checks that, and the app's setting only saves the walk over the names.
		respHeader := &c.Response().Header
		if len(fieldname.Lines(respHeader, fiber.HeaderETag, headerlookup.Canonical(c) && fieldname.Canonical(respHeader))) > 0 {
			return answerUnmodified(c)
		}
		body := tagSource(c)
		if len(body) == 0 {
			// A file server among the handlers sent a file and left its If-Match here, and the response holds no tag
			// the request names now: the request is refused, as the file server refuses it without this middleware,
			// also when a handler between them gave the file another body after the file server returned.
			if ifMatch && precondition.Left(c.RequestCtx()) {
				refuse(c)
				return nil
			}
			return answerUnmodified(c)
		}

		if uint64(len(body)) > uint64(math.MaxUint32) {
			return c.SendStatus(fiber.StatusRequestEntityTooLarge)
		}

		var buf [maxTagLen]byte
		etag := appendTag(buf[:0], len(body), crc32q.Checksum(body), true)

		// The ETag header is sent on both 200 and 304 responses (RFC 9110 §15.4.5).
		respHeader.SetCanonical(normalizedHeaderETag, etag)

		// 304 is defined for GET and HEAD only (RFC 9110 §13.1.2); other methods pass through.
		if !isConditional(c.Method()) {
			return nil
		}

		// If-Match comes before If-None-Match (RFC 9110 §13.2.2) and has to match strongly (§13.1.1): "*" holds
		// for the representation there is, and no tag the request names for the weak one made here.
		if ifMatch && !matchesAny(c) {
			refuse(c)
			return nil
		}

		// Get ETag header from request. If-None-Match is a list field: repeated
		// lines are one combined list (RFC 9110 Section 5.2) and the name
		// matches case-insensitively, agreeing with the core Fresh path.
		clientEtag := headerlist.Join(fieldname.Lines(&c.Request().Header, fiber.HeaderIfNoneMatch, headerlookup.Canonical(c)))

		// Both slices are only read for the duration of the comparison and
		// neither is retained, so the unsafe views cannot outlive them.
		if internaletag.AnyMatch(utils.UnsafeString(clientEtag), utils.UnsafeString(etag)) {
			c.Res().ResetBody()

			return c.SendStatus(fiber.StatusNotModified)
		}

		// After an If-Match that holds comes If-Modified-Since, when the request carries no If-None-Match (RFC 9110
		// §13.2.2). The file server and the cache behind this middleware sent the whole representation to have the
		// If-Match judged here, so they answered neither, and the date is judged here as well.
		if ifMatch && len(clientEtag) == 0 && notModifiedSince(c) {
			c.Res().ResetBody()

			return c.SendStatus(fiber.StatusNotModified)
		}

		return answerUnmodified(c)
	}
}

// answerUnmodified answers 304 for a response that a file server or a cache among the handlers sent whole in place of its
// own 304, to have the tag made of it, see precondition.TagWith. An If-None-Match they answer without a tag is "*",
// which holds for any response. Without that field the date is judged (RFC 9110 §13.2.2), and once more here, as a
// handler between them may have given the response another one.
func answerUnmodified(c fiber.Ctx) error {
	if !precondition.Unmodified(c.RequestCtx()) ||
		(len(fieldname.First(&c.Request().Header, fiber.HeaderIfNoneMatch, headerlookup.Canonical(c))) == 0 && !notModifiedSince(c)) {
		return nil
	}
	c.Res().ResetBody()
	return c.SendStatus(fiber.StatusNotModified)
}

// tagSource returns the content of the response the entity tag is made of, or nil for a response the middleware makes
// no tag of: one without content, Server-Sent Events or a stream of unknown length, which hashing would materialize and
// so break real-time delivery, and a stream that fails or delivers other than it declares, since Body keeps a read
// error as the body.
func tagSource(c fiber.Ctx) []byte {
	resp := c.Response()
	if mediatype.IsEventStream(resp.Header.ContentType()) {
		return nil
	}
	if resp.IsBodyStream() {
		if length := resp.Header.ContentLength(); length < 0 || !sizedstream.Read(c.RequestCtx(), length) {
			return nil
		}
	}
	return resp.Body()
}

// refuse answers 412 Precondition Failed in place of the response (RFC 9110 Section 13.1.1): without the
// representation, and so without the fields that describe its content, since a coding left on an empty body fails
// the client that undoes it. The freshness the response was given, by a handler or by the cache middleware on a
// hit, is withheld as well if the response still refuses the request once the handlers returned: no cache keys on
// If-Match, so a shared cache would keep the refusal for every client that asks for the response, see
// freshness.Mark.
func refuse(c fiber.Ctx) {
	c.Res().ResetBody()
	respHeader := &c.Response().Header
	respHeader.Del(fiber.HeaderContentType)
	fieldname.Del(respHeader, fiber.HeaderContentEncoding, headerlookup.Canonical(c) && fieldname.Canonical(respHeader))
	freshness.Mark(c.RequestCtx())
	c.Status(fiber.StatusPreconditionFailed)
}

// notModifiedSince reports whether the Last-Modified of the response is no later than the If-Modified-Since of the
// request (RFC 9110 Section 13.1.3). A field that is none of the HTTP-date formats, and a response without a date of
// its own, leave the condition unevaluated, and the response goes out as it is.
func notModifiedSince(c fiber.Ctx) bool {
	since, err := c.IfModifiedSince()
	if err != nil {
		return false
	}
	respHeader := &c.Response().Header
	lastModified := fieldname.First(respHeader, fiber.HeaderLastModified, headerlookup.Canonical(c) && fieldname.Canonical(respHeader))
	modified, err := utils.ParseHTTPDate(lastModified)
	return err == nil && !modified.After(since)
}

// isConditional reports whether method is one whose request the middleware evaluates conditions for.
func isConditional(method string) bool {
	return method == fiber.MethodGet || method == fiber.MethodHead
}

// The names read for every GET, spelled as fasthttp files them; shared and never written.
var (
	ifMatchKey         = []byte(fiber.HeaderIfMatch)
	ifModifiedSinceKey = []byte(fiber.HeaderIfModifiedSince)
	ifNoneMatchKey     = []byte(fiber.HeaderIfNoneMatch)
	rangeKey           = []byte(fiber.HeaderRange)
)

// selects reports whether the request carries a field that a file server or a cache answers with 304 or 206. It reads
// them as sendsIfMatch reads its own.
func selects(c fiber.Ctx) bool {
	h := &c.Request().Header
	if headerlookup.Canonical(c) {
		return len(h.PeekCanonical(ifNoneMatchKey)) > 0 || len(h.PeekCanonical(ifModifiedSinceKey)) > 0 ||
			len(h.PeekCanonical(rangeKey)) > 0
	}
	return len(fieldname.First(h, fiber.HeaderIfNoneMatch, false)) > 0 ||
		len(fieldname.First(h, fiber.HeaderIfModifiedSince, false)) > 0 || len(fieldname.First(h, fiber.HeaderRange, false)) > 0
}

// sendsIfMatch reports whether the request carries an If-Match. It runs for every GET and HEAD, so a header that
// keeps its names in canonical form is read as it is stored: a keyed read that normalizes its key first costs
// several times as much. A request this misses, whose first line of the field is empty, is judged as one without
// the field, as every request was before.
func sendsIfMatch(c fiber.Ctx) bool {
	h := &c.Request().Header
	if headerlookup.Canonical(c) {
		return len(h.PeekCanonical(ifMatchKey)) > 0
	}
	return len(fieldname.First(h, fiber.HeaderIfMatch, false)) > 0
}

// matchesAny reports whether the If-Match of the request is "*". It is a list field, so repeated lines are one
// combined list (RFC 9110 Section 5.2).
func matchesAny(c fiber.Ctx) bool {
	wanted := headerlist.Join(fieldname.Lines(&c.Request().Header, fiber.HeaderIfMatch, headerlookup.Canonical(c)))
	return internaletag.Wildcard(utils.UnsafeString(wanted)) // only read for the duration of the comparison
}

// appendUint appends n to dst and returns the extended dst.
func appendUint(dst []byte, n uint32) []byte {
	var b [20]byte
	buf := b[:]
	i := len(buf)
	var q uint32
	for n >= 10 {
		i--
		q = n / 10
		buf[i] = '0' + byte(n-q*10) //nolint:gosec // G115: integer overflow conversion uint32 -> byte
		n = q
	}
	i--
	buf[i] = '0' + byte(n)

	dst = append(dst, buf[i:]...)
	return dst
}
