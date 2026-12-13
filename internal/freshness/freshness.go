// Package freshness keeps what was said about caching a response off the answer that refuses the request in its
// place.
//
// A 412 Precondition Failed and a 416 Range Not Satisfiable answer the If-Match, the If-Unmodified-Since or the
// Range of one request. No cache keys on those fields, so a refusal that goes out with the "public, max-age" of
// the file or page it stands for is a response a shared cache may store (RFC 9111 Section 3), and hand to every
// client that asks for that file or page until it expires: one request then takes it from all of them. Neither
// status is cacheable without such a field, so withholding it is enough.
//
// Ctx.SendFile, the static middleware and the etag middleware call Refuse when they answer one. The request handler
// calls Finish for a response that still has such a status once the handlers returned.
package freshness

import (
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/headerlist"
)

const (
	// targetedSuffix ends the name of every Cache-Control written for one class of caches (RFC 9213 Section 2),
	// such as CDN-Cache-Control, and is all of Cache-Control but its first byte.
	targetedSuffix = "-Cache-Control"
	// surrogateControl is the field of the Edge Architecture Specification, which reverse proxies and CDNs read
	// ahead of Cache-Control.
	surrogateControl = "Surrogate-Control"
	// accelExpires is the time nginx keeps a response for, read ahead of Cache-Control and Expires.
	accelExpires = "X-Accel-Expires"
	// accelOff is the X-Accel-Expires that keeps nginx from storing the response.
	accelOff = "0"
)

// verdict is what one field name on the response says, over all of its lines.
type verdict struct {
	name string
	keep bool
}

// refusedKey is the user value under which Refuse records that the response on a request was refused here.
type refusedKey struct{}

// Refuse withholds the freshness of the response on ctx, see Withhold, and records that the request was refused, for
// Finish to withhold what is written to the response after it.
func Refuse(ctx *fasthttp.RequestCtx) {
	Withhold(&ctx.Response.Header)
	ctx.SetUserValue(refusedKey{}, struct{}{})
}

// Finish withholds the freshness written to a response since Refuse was called for it: by the handler that called
// SendFile, once that returned, or by middleware around the one that refused. The caller calls it for a response
// that still is a 412 or a 416 when nothing writes it anymore.
//
// A response of those statuses that Refuse was not called for, one a handler answered itself or one the proxy
// middleware relays, is left as it is: a proxy passes the cache directives of an upstream on (RFC 9111 Section 5.2).
func Finish(ctx *fasthttp.RequestCtx) {
	if ctx.UserValue(refusedKey{}) != nil {
		Withhold(&ctx.Response.Header)
	}
}

// Withhold removes from h the fields that let a cache store the response and hand it to later requests: Expires,
// an X-Accel-Expires other than "0", and each Cache-Control, Cache-Control written for one class of caches (such
// as CDN-Cache-Control) and Surrogate-Control that does not keep a shared cache from storing the response with
// "no-store" or "private". A field that does is left as it is, so what a guard said about the response stays on
// its refusal.
//
// Each name is judged by itself, since a cache reads the field written for it in place of Cache-Control (RFC 9213
// Section 2.2), and over all of its lines and spellings, which are one list (RFC 9110 Section 5.3).
func Withhold(h *fasthttp.ResponseHeader) {
	var fields []verdict
	for k, v := range h.All() {
		name := utils.UnsafeString(k)
		directives := isDirectives(name)
		keep := false
		switch {
		case directives:
			keep = restricts(v)
		case utils.EqualFold(name, fasthttp.HeaderExpires):
		case utils.EqualFold(name, accelExpires):
			keep = string(headerlist.TrimOWS(v)) == accelOff
		default:
			continue
		}

		i := 0
		for i < len(fields) && !utils.EqualFold(fields[i].name, name) {
			i++
		}
		switch {
		case i == len(fields):
			// Copied: the names are read again once lines have been removed.
			fields = append(fields, verdict{name: string(k), keep: keep})
		case directives:
			// One line that restricts does so for the whole list.
			fields[i].keep = fields[i].keep || keep
		default:
			fields[i].keep = fields[i].keep && keep
		}
	}

	var withheld []string
	for _, field := range fields {
		if !field.keep {
			withheld = append(withheld, field.name)
		}
	}
	if len(withheld) > 0 {
		fieldname.DelSet(h, withheld)
	}
}

// isDirectives reports whether name is a field whose value is a list of cache directives: Cache-Control, a
// Cache-Control written for one class of caches, or Surrogate-Control.
func isDirectives(name string) bool {
	// "Cache-Control" is the suffix without its hyphen.
	return utils.EqualFold(name, targetedSuffix[1:]) || utils.EqualFold(name, surrogateControl) ||
		(len(name) > len(targetedSuffix) && utils.EqualFold(name[len(name)-len(targetedSuffix):], targetedSuffix))
}

// restricts reports whether directives, one line of such a field, holds a "no-store" or a "private" without an
// argument. A "private" that names fields keeps only those out of a shared cache, which may store the rest of the
// response (RFC 9111 Section 5.2.2.7).
func restricts(directives []byte) bool {
	for start := 0; start <= len(directives); {
		var directive []byte
		directive, start = headerlist.NextQuoted(directives, start)
		switch d := utils.UnsafeString(headerlist.TrimOWS(directive)); {
		case utils.EqualFold(d, "no-store"), utils.EqualFold(d, "private"):
			return true
		default:
		}
	}
	return false
}
