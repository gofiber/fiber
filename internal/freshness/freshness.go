// Package freshness keeps what was said about caching a response off the answer that refuses the request in its
// place.
//
// A 412 Precondition Failed and a 416 Range Not Satisfiable answer the If-Match, the If-Unmodified-Since or the
// Range of one request. No cache keys on those fields, so a refusal that goes out with the "public, max-age" of
// the file or page it stands for is a response a shared cache may store (RFC 9111 Section 3), and hand to every
// client that asks for that file or page until it expires: one request then takes it from all of them. Neither
// status is cacheable without such a field, so withholding it is enough. What keeps a cache from storing or reusing
// the response stays: nginx stores a response of any status under "proxy_cache_valid any" unless a field says not
// to.
//
// The same goes for what a guard refuses by the address, the credential or the rate of a client: a 400, 401, 403, 407,
// 429 or 431, or a 503 that a limiter answers in place of a 429.
//
// Ctx.SendFile, the error handler for an error of Ctx.Range, and the static, etag, basicauth, keyauth, ipfilter and limiter middleware call Mark when they answer one. The request handler
// calls Finish for a response that still has such a status once the handlers returned, so that a refusal a handler
// turns into another answer, such as a fallback page, keeps its fields.
package freshness

import (
	"slices"
	"time"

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
	// accelExpires is the time nginx keeps a response for, read ahead of Cache-Control and Expires. Zero keeps
	// nginx from storing the response.
	accelExpires = "X-Accel-Expires"
)

// field is what Withhold gathers of one field name on the response, over all of its lines.
type field struct {
	name       string // as first stored, copied: the names are read again once lines have been removed
	joined     []byte // the lines of a field of directives, joined as RFC 9110 Section 5.3 joins them
	directives bool   // a field of cache directives, judged once all of its lines are joined
	keep       bool   // for any other field: every line so far keeps the response from caches
}

// refusedKey is the user value under which Mark records that the response on a request was refused here.
type refusedKey struct{}

// rangeKey is the one under which MarkRange records that the Range of a request was refused.
type rangeKey struct{}

// Mark records that the response on ctx refuses the request, for Finish to withhold its freshness if it still does
// once nothing writes it anymore.
func Mark(ctx *fasthttp.RequestCtx) {
	ctx.SetUserValue(refusedKey{}, struct{}{})
}

// MarkRange records that the Range of the request on ctx was refused, for Finish to withhold the freshness of a 416. A
// handler may answer such a request in another way, as with the whole page, whose freshness stays.
func MarkRange(ctx *fasthttp.RequestCtx) {
	ctx.SetUserValue(rangeKey{}, struct{}{})
}

// Finish withholds the freshness of the response on ctx when Mark was called for it, whatever wrote that freshness:
// the handler that called SendFile, before the call or once it returned, middleware around the one that refused, or
// the static middleware's ModifyResponse. The caller calls it for a response that still has one of those statuses when
// nothing writes it anymore.
//
// A response of those statuses that Mark was not called for, one a handler answered itself or one the proxy
// middleware relays, is left as it is: a proxy passes the cache directives of an upstream on (RFC 9111 Section 5.2).
func Finish(ctx *fasthttp.RequestCtx) {
	if ctx.UserValue(refusedKey{}) != nil ||
		(ctx.Response.StatusCode() == fasthttp.StatusRequestedRangeNotSatisfiable && ctx.UserValue(rangeKey{}) != nil) {
		Withhold(&ctx.Response.Header)
	}
}

// Withhold removes from h the fields that let a cache store the response and hand it to later requests:
//   - an Expires that lies in the future;
//   - an X-Accel-Expires that is not zero;
//   - each Cache-Control, Cache-Control written for one class of caches (such as CDN-Cache-Control) and
//     Surrogate-Control that neither keeps a cache from storing or reusing the response, with "no-store", "no-cache"
//     or "private", nor gives a shared cache no freshness, with "s-maxage=0" or, without s-maxage, "max-age=0".
//
// A field that keeps the response from caches is left as it is, so what a guard said about the response stays on its
// refusal, and so does an Expires that already passed, which an invalid date such as "0" stands for (RFC 9111
// Section 5.3).
//
// Each name is judged by itself, since a cache reads the field written for it in place of Cache-Control (RFC 9213
// Section 2.2), and over all of its lines and spellings, which are one list (RFC 9110 Section 5.3): a field of
// directives is judged on its lines joined, so that a quoted string a line leaves open goes on into the next.
func Withhold(h *fasthttp.ResponseHeader) {
	var fields []field
	for k, v := range h.All() {
		name := utils.UnsafeString(k)
		directives := IsDirectives(name)
		if !directives && !utils.EqualFold(name, fasthttp.HeaderExpires) && !utils.EqualFold(name, accelExpires) {
			continue
		}

		i := 0
		for i < len(fields) && !utils.EqualFold(fields[i].name, name) {
			i++
		}
		if i == len(fields) {
			fields = append(fields, field{name: string(k), directives: directives, keep: true})
		}
		f := &fields[i]
		switch {
		case directives:
			// Every line comes after a comma, as a line after the first does when lines are joined; the empty
			// element the first one leaves names no directive.
			f.joined = append(append(f.joined, ','), v...)
		case utils.EqualFold(name, accelExpires):
			f.keep = f.keep && isZero(headerlist.TrimOWS(v))
		default: // Expires
			f.keep = f.keep && expired(headerlist.TrimOWS(v))
		}
	}

	var withheld []string
	for i := range fields {
		f := &fields[i]
		if f.directives {
			f.keep = keepsFromCaches(f.joined)
		}
		if !f.keep {
			withheld = append(withheld, f.name)
		}
	}
	if len(withheld) > 0 {
		fieldname.DelSet(h, withheld)
	}
}

// RestrictsAny reports whether h has a field that Restricts.
func RestrictsAny(h *fasthttp.ResponseHeader) bool {
	for name := range h.All() {
		if Restricts(h, name) {
			return true
		}
	}
	return false
}

// Restricts reports whether name is a field written for the caches in front of the app, which they read in place of
// Cache-Control, and keeps them from storing or reusing the response of h, by what Withhold goes by.
func Restricts(h *fasthttp.ResponseHeader, name []byte) bool {
	field := utils.UnsafeString(name)
	if utils.EqualFold(field, accelExpires) {
		lines := fieldname.Lines(h, field, false)
		return len(lines) > 0 && !slices.ContainsFunc(lines, func(v []byte) bool { return !isZero(headerlist.TrimOWS(v)) })
	}
	return IsTargeted(field) && keepsFromCaches(headerlist.Join(fieldname.Lines(h, field, false)))
}

// Retain puts the lines of src on dst that say who may be given the response: each field of cache directives that keeps it from
// caches, and Vary. They take the place of what dst has of these fields.
func Retain(dst, src *fasthttp.ResponseHeader) {
	var names []string
	retained := func(name string, v []byte) bool {
		return utils.EqualFold(name, fasthttp.HeaderVary) || (IsDirectives(name) && keepsFromCaches(v))
	}
	for k, v := range src.All() {
		if name := utils.UnsafeString(k); retained(name, v) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return
	}
	fieldname.DelSet(dst, names)
	for k, v := range src.All() {
		if retained(utils.UnsafeString(k), v) {
			dst.AddBytesKV(k, v)
		}
	}
}

// IsTargeted reports whether name is a field that a cache it is written for reads in place of Cache-Control (RFC 9213
// Section 2.2): a Cache-Control for one class of caches, Surrogate-Control or X-Accel-Expires.
func IsTargeted(name string) bool {
	return utils.EqualFold(name, accelExpires) || (IsDirectives(name) && !utils.EqualFold(name, targetedSuffix[1:]))
}

// IsZeroAccelExpires reports whether value, of the field name, keeps nginx from storing the response.
func IsZeroAccelExpires(name, value string) bool {
	return utils.EqualFold(name, accelExpires) && isZero(utils.UnsafeBytes(value))
}

// IsDirectives reports whether name is a field whose value is a list of cache directives: Cache-Control, a
// Cache-Control written for one class of caches, or Surrogate-Control.
func IsDirectives(name string) bool {
	// "Cache-Control" is the suffix without its hyphen.
	return utils.EqualFold(name, targetedSuffix[1:]) || utils.EqualFold(name, surrogateControl) ||
		(len(name) > len(targetedSuffix) && utils.EqualFold(name[len(name)-len(targetedSuffix):], targetedSuffix))
}

// keepsFromCaches reports whether directives, the lines of such a field joined, keep a cache from storing or reusing
// the response: a "no-store", a "no-cache" or a "private" without an argument or set to true, as "?1" (RFC 9213
// Section 2.1), or no freshness for a shared cache, which reads s-maxage in place of max-age (RFC 9111 Section 5.2.2.10). A "no-cache" or a "private" that names fields
// keeps only those from being reused or stored, and a shared cache may use the rest of the response (RFC 9111
// Sections 5.2.2.4, 5.2.2.7).
func keepsFromCaches(directives []byte) bool {
	// The age a directive gives: -1 without one, 0 for zero, 1 for any other.
	maxAge, sMaxAge := -1, -1
	for start := 0; start <= len(directives); {
		var element []byte
		element, start = headerlist.NextQuoted(directives, start)
		name, value, _ := utils.CutByte(headerlist.TrimOWS(element), '=')
		switch d := utils.UnsafeString(headerlist.TrimOWS(name)); {
		case utils.EqualFold(d, "no-store"), utils.EqualFold(d, "no-cache"), utils.EqualFold(d, "private"):
			value, _, _ = utils.CutByte(value, ';') // parameters do not change it
			if value = headerlist.TrimOWS(value); len(value) == 0 || string(value) == "?1" {
				return true
			}
		case utils.EqualFold(d, "max-age"):
			maxAge = max(maxAge, age(value))
		case utils.EqualFold(d, "s-maxage"):
			sMaxAge = max(sMaxAge, age(value))
		default:
		}
	}
	if sMaxAge >= 0 {
		return sMaxAge == 0
	}
	return maxAge == 0
}

// age returns 0 for a delta-seconds value of zero, in either form RFC 9111 Section 5.2 allows, and 1 for any other.
func age(value []byte) int {
	value = headerlist.TrimOWS(value)
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		value = value[1 : len(value)-1]
	}
	if isZero(value) {
		return 0
	}
	return 1
}

// isZero reports whether value is a number made of zeros, such as the "0" and the "00" nginx reads as zero.
func isZero(value []byte) bool {
	if len(value) == 0 {
		return false
	}
	for _, c := range value {
		if c != '0' {
			return false
		}
	}
	return true
}

// expired reports whether value, an Expires, lies no later than now. A value that is no HTTP-date, such as "0",
// stands for a time in the past (RFC 9111 Section 5.3).
func expired(value []byte) bool {
	date, err := fasthttp.ParseHTTPDate(value)
	return err != nil || !date.After(time.Now())
}

// Private puts "private" in front of the Cache-Control of h, which tells no shared cache to store the response, for a
// header that only this client may see. One that says "no-store" or "private" already, or hands the response to shared
// caches with "public" or "s-maxage", stays as it is.
func Private(h *fasthttp.ResponseHeader) {
	canonical := fieldname.Canonical(h)
	var buf [128]byte
	value := append(buf[:0], "private"...)
	for _, line := range fieldname.Lines(h, fasthttp.HeaderCacheControl, canonical) {
		value = append(append(value, ", "...), line...)
	}
	for start := len("private"); start <= len(value); {
		var element []byte
		element, start = headerlist.NextQuoted(value, start)
		name, argument, _ := utils.CutByte(headerlist.TrimOWS(element), '=')
		switch d := utils.UnsafeString(headerlist.TrimOWS(name)); {
		case utils.EqualFold(d, "no-store"), utils.EqualFold(d, "public"), utils.EqualFold(d, "s-maxage"):
			return
		case utils.EqualFold(d, "private"):
			if len(argument) == 0 { // else it is for some fields only
				return
			}
		default:
		}
	}
	fieldname.Del(h, fasthttp.HeaderCacheControl, canonical)
	h.SetBytesV(fasthttp.HeaderCacheControl, value)
}
