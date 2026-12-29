// Package byterange adds the Range and If-Range rules (RFC 9110 §13.1.5, §14.2)
// that fasthttp's file server lacks: it applies Range to HEAD, reads no list
// with spaces or empty elements, and holds the date of a file for a strong
// validator however young it is, but not one that the caller set for a file
// without a date. It is shared by Ctx.SendFile and the static middleware.
package byterange

import (
	"bytes"
	"context"
	"strconv"
	"time"

	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

const (
	// unitBytes is the only unit the file server knows (RFC 9110 §14.1).
	unitBytes = "bytes"

	// A Last-Modified time is implicitly weak unless the server knows the file did
	// not change twice within that second (§8.8.2.2), which it cannot. Two seconds
	// of age only rules out a file still being written; one rewritten within the
	// second a client fetched it in still matches that client's date.
	strongAfter = 2 * time.Second
)

// verdict is what to do with a Range field before the file server sees it.
type verdict int

const (
	pass    verdict = iota // as is; the file server decides
	rewrite                // spelled the way the file server parses it
	ignore                 // without the field, so the whole file is sent
)

// plan is what to do with a Range field; for rewrite, canonical is the field to use.
type plan struct {
	canonical []byte
	verdict   verdict
}

// classify decides what to do with a Range field, building a rewrite in dst.
func classify(dst, field []byte) plan {
	unit, set, found := utils.CutByte(field, '=')
	unit = utils.TrimSpace(unit)
	if !found || len(unit) == 0 {
		return plan{verdict: pass}
	}
	// A Range with an unknown unit must be ignored (§14.2).
	if !utils.EqualFold(utils.UnsafeString(unit), unitBytes) {
		return plan{verdict: ignore}
	}

	// The file server answers one range; several are ignored, which §14.2 allows.
	var spec []byte
	for set != nil {
		var element []byte
		element, set, found = utils.CutByte(set, ',')
		if !found {
			set = nil
		}
		// Empty list elements are ignored (§5.6.1.2).
		element = utils.TrimSpace(element)
		if len(element) == 0 {
			continue
		}
		if spec != nil {
			return plan{verdict: ignore}
		}
		spec = element
	}
	if spec == nil {
		return plan{verdict: pass}
	}

	canonical := append(append(dst[:0], unitBytes...), '=')
	// The file server cannot parse a number past the largest int. No file is that long, so one that ends the range
	// stands for the end of the file, and a suffix of that length for all of it (§14.1.2).
	if first, last, _ := utils.CutByte(spec, '-'); overflowsInt(last) {
		if len(first) == 0 {
			first = []byte("0")
		}
		canonical = append(append(canonical, first...), '-')
	} else {
		canonical = append(canonical, spec...)
	}
	if bytes.Equal(canonical, field) {
		return plan{verdict: pass}
	}
	return plan{canonical: canonical, verdict: rewrite}
}

// overflowsInt reports whether number is a decimal number larger than an int holds.
func overflowsInt(number []byte) bool {
	if len(number) < 10 { // of nine digits, none does
		return false
	}
	for _, c := range number {
		if c < '0' || c > '9' {
			return false
		}
	}
	_, err := strconv.Atoi(utils.UnsafeString(number))
	return err != nil
}

// IgnoreDate returns handler, one that Wrap returned for a file server that also sends files compressed, without the
// Range of a request whose If-Range holds a date. The compressed file and the one as stored share their Last-Modified,
// so it is no strong validator (§8.8.1) and the condition is false (§13.1.5): a client that resumed the compressed file
// by it would be sent bytes of the other one. An entity tag is left to handler. canonical is that of Wrap.
//
//nolint:revive // flag-parameter: canonical is a property of the header store
func IgnoreDate(handler fasthttp.RequestHandler, canonical bool) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		header := &ctx.Request.Header
		if ifRange := fieldname.First(header, fasthttp.HeaderIfRange, canonical); len(ifRange) == 0 || ifRange[0] == '"' {
			handler(ctx)
			return
		}
		serveWithField(ctx, handler, canonical, nil)
	}
}

// weakDateKey is the user value under which WeakenDate leaves the function that tells the types the caller encodes.
type weakDateKey struct{}

// WeakenDate tells the file server that runs for ctx, a request whose If-Range holds a date, that the caller encodes
// files of the types encodes holds for, as the compress middleware does. Such a file is sent whole, as IgnoreDate has it
// for one that the file server encodes itself. The parts of other files are served, as there is one form of them alone.
func WeakenDate(ctx *fasthttp.RequestCtx, encodes func(contentType []byte) bool) {
	ctx.SetUserValue(weakDateKey{}, encodes)
}

// DateIsWeak reports whether WeakenDate was called for the request of ctx, its RequestCtx or a context that answers with
// its user values. A server that does not tell the types of its files ahead, such as a net/http handler or an upstream,
// is to be handed the request without its Range then, and so without its If-Range, if that still IsDate: a handler in
// front of it may have changed the field since.
func DateIsWeak(ctx context.Context) bool { return ctx.Value(weakDateKey{}) != nil }

// IsDate reports whether ifRange, the value of an If-Range, is a date rather than an entity tag. A weak tag passes for
// one, as it is no strong validator either.
func IsDate[T []byte | string](ifRange T) bool { return len(ifRange) > 0 && ifRange[0] != '"' }

// Wrap returns handler, a fasthttp file server with byte ranges enabled, with the
// Range field handled as RFC 9110 asks. The field is ignored, and the whole file
// sent, for a non-GET request, a unit other than "bytes", several ranges, or an
// If-Range that does not match the response's ETag (when the caller set one) or
// its Last-Modified, which has to be a strong validator, see strongAfter.
//
// canonical says whether the request header stores its names in fasthttp's
// canonical form. The file server reads them in any spelling.
//
//nolint:revive // flag-parameter: canonical is a property of the header store
func Wrap(handler fasthttp.RequestHandler, canonical bool) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		encodes, ok := ctx.UserValue(weakDateKey{}).(func(contentType []byte) bool)
		if !ok {
			serveAt(ctx, handler, canonical, time.Now)
			return
		}
		ahead := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseResponse(ahead)
		ctx.Response.Header.CopyTo(&ahead.Header)
		serveAt(ctx, handler, canonical, time.Now)
		// The type is known only once the file is there.
		if ctx.Response.StatusCode() == fasthttp.StatusPartialContent && encodes(ctx.Response.Header.ContentType()) {
			ctx.Response.ResetBody()
			ahead.Header.CopyTo(&ctx.Response.Header)
			serveWithField(ctx, handler, canonical, nil)
		}
	}
}

// serveAt is the handler Wrap returns, with the clock that ages a date given.
func serveAt(ctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler, canonical bool, now func() time.Time) {
	header := &ctx.Request.Header
	field := fieldname.First(header, fasthttp.HeaderRange, canonical)
	if len(field) == 0 {
		handler(ctx)
		return
	}
	ifRange := fieldname.First(header, fasthttp.HeaderIfRange, canonical)

	// Only GET has range semantics (§14.2), and a date that is no strong validator matches no file (§13.1.5).
	var buf [64]byte
	p := plan{verdict: ignore}
	if ctx.IsGet() && !tooYoung(ifRange, now) {
		p = classify(buf[:0], field)
	}
	p.serve(ctx, handler, canonical)

	// The file server matches no date with a file that has none, as in an embed.FS. The one that the caller set is sent
	// with it all the same, so the client that sends it back holds this file.
	if p.verdict == ignore || len(ifRange) == 0 || ctx.Response.StatusCode() != fasthttp.StatusOK {
		return
	}
	ctx.Response.ResetBody()
	if bytes.Equal(lastModified(&ctx.Response.Header), ifRange) {
		fieldname.Without(header, canonical, func() { p.serve(ctx, handler, canonical) }, fasthttp.HeaderIfRange)
		return
	}
	// The whole file is the answer, which goes out compressed only to a request without a Range.
	serveWithField(ctx, handler, canonical, nil)
}

// serve runs handler for the Range field as the plan has it.
func (p plan) serve(ctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler, canonical bool) {
	switch p.verdict {
	case pass:
		handler(ctx)
	case rewrite:
		serveWithField(ctx, handler, canonical, p.canonical)
	default:
		serveWithField(ctx, handler, canonical, nil)
	}
}

// serveWithField runs handler with the Range field set to value, or without one when value is nil.
func serveWithField(ctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler, canonical bool, value []byte) {
	header := &ctx.Request.Header
	fieldname.Without(header, canonical, func() {
		if value != nil {
			header.SetBytesV(fasthttp.HeaderRange, value)
		}
		handler(ctx)
	}, fasthttp.HeaderRange)
}

// tooYoung reports whether ifRange is a date that is no strong validator at now, see strongAfter.
func tooYoung(ifRange []byte, now func() time.Time) bool {
	if len(ifRange) == 0 || ifRange[0] == '"' {
		return false // the error for what is no date takes allocations
	}
	date, err := fasthttp.ParseHTTPDate(ifRange)
	return err == nil && now().Sub(date) < strongAfter
}

// lastModified returns the date h gives the file: the one that the file server wrote, or, for a file without one, the
// one that the caller set, in whatever case it spelled the name.
func lastModified(h *fasthttp.ResponseHeader) []byte {
	if date := h.Peek(fasthttp.HeaderLastModified); len(date) > 0 {
		return date
	}
	return fieldname.First(h, fasthttp.HeaderLastModified, false)
}
