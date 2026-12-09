// Package redirectbody turns a request into one without a body, for the hop a
// redirect sends it on as a GET: the client and the proxy follow redirects
// each with a loop of their own, and what goes with the body is decided here
// for both.
package redirectbody

import (
	"slices"

	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/valyala/fasthttp"
)

// described are the fields that describe, date, locate or vouch for the content
// of a request, beside the ones Drop names itself. RFC 9110 §15.4 has a user
// agent remove the content-specific fields of a request it rewrites to a GET,
// "including (but not limited to)" Content-Encoding, Content-Language,
// Content-Location, Content-Type, Content-Length, Digest and Last-Modified.
// Content-Digest and Repr-Digest took the place of Digest (RFC 9530) and
// Content-MD5 came before it: a target that checks one against the content it
// got would refuse the follow-up. Content-Range says which part of a
// representation the content was.
var described = [...]string{
	fasthttp.HeaderContentLanguage,
	fasthttp.HeaderContentLocation,
	fasthttp.HeaderContentRange,
	fasthttp.HeaderLastModified,
	// fasthttp has no constants for these.
	"Digest",
	"Content-Digest",
	"Repr-Digest",
	"Content-MD5",
}

// spelled are the fields of described with Content-Encoding and Expect, which a header that keeps names
// as they were written can hold under several spellings; fasthttp handles Content-Length, Content-Type and
// Transfer-Encoding apart. The proxy removes the same fields in every spelling after Drop, against the
// same bound: a request with more spellings than that is left here as it was, and the proxy refuses it.
var spelled = slices.Concat([]string{fasthttp.HeaderContentEncoding, fasthttp.HeaderExpect}, described[:])

// spareSpellings bounds the further spellings of the fields of spelled that Drop removes, as the proxy
// bounds its count of them: each one costs a scan of every line.
const spareSpellings = 32

// Drop removes the body of req and the fields that frame or describe it:
// Content-Length, Transfer-Encoding and the trailer section signal one (RFC
// 9112), Content-Type, Content-Encoding and the fields of described describe
// one no longer there, and Expect asks for one (RFC 9110 §10.1.1), which a
// strict target answers with 417 instead of serving the bodyless follow-up.
// In a header that keeps names as they were written, the fields of spelled go
// in every spelling, up to spareSpellings further ones. It reports false,
// leaving req as it is, when the trailer section announces more names than
// fieldname.MaxTrailers.
func Drop(req *fasthttp.Request) bool {
	// The trailer section goes with the body. Deleting Trailer alone would have fasthttp
	// return the fields filed under the announced names to the header section, and the
	// redirect target, possibly another host, would receive them as header lines.
	if !fieldname.DropTrailers(&req.Header) {
		return false
	}
	req.Header.Del(fasthttp.HeaderContentLength)
	req.Header.Del(fasthttp.HeaderContentType)
	req.Header.Del(fasthttp.HeaderContentEncoding)
	req.Header.Del(fasthttp.HeaderTransferEncoding)
	req.Header.Del(fasthttp.HeaderExpect)
	for _, name := range described {
		req.Header.Del(name)
	}
	if req.Header.NormalizingDisabled() {
		// Such a header holds a field under each spelling it was set with, and Del removes the one it is
		// given alone. Past spareSpellings further spellings DelSetWithin removes none of them, and the
		// header stays as Del left it.
		fieldname.DelSetWithin(&req.Header, spelled, spareSpellings)
	}
	req.ResetBody()
	// Load-bearing, not bookkeeping: Request.Write falls back to the parsed form
	// when the body is empty, so a caller that had read PostArgs would have sent
	// the old "a=1" as the body of the redirected GET.
	//
	// fasthttp's own loop clears the parsed flag beside this, which leaves a
	// reused request re-parsing whatever body it is given next. That half is not
	// reachable from here: parsedPostArgs is unexported and only Request.Reset
	// and ReadLimitBody clear it, and Reset would take the URI, headers and TLS
	// flag the redirect loops are still using. What differs is confined to a
	// caller that reuses the request without resetting it: its PostArgs reads
	// empty rather than re-parsing. The body it sends is the new one either way,
	// and an untouched fasthttp request is worse off there: it hands back the
	// previous body's values, since SetBody does not invalidate the form either.
	req.PostArgs().Reset()
	return true
}
