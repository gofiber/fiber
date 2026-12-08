// Package precondition keeps fasthttp's file server to the precedence of the
// request preconditions (RFC 9110 §13.1.3, §13.2.2): a request that carries
// If-None-Match is not judged by its If-Modified-Since.
//
// The file server sends no entity tag and evaluates the date alone. A client
// that holds one, from the etag middleware or from a handler that set an ETag
// ahead of SendFile, sends both fields, and was answered 304 by the date even
// though its tag no longer named the file: a file replaced with its
// modification time kept, as a deploy from an archive does, stayed stale.
// It is shared by Ctx.SendFile and the static middleware.
package precondition

import (
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/fieldname"
)

// Wrap returns handler, a fasthttp file server, run without the If-Modified-Since
// field of a request that carries If-None-Match, which a recipient MUST ignore
// then. The entity tag is left to whoever set it to judge: without the date the
// file server sends the file, and the etag middleware compares the tag it makes
// of it. canonical says whether the request header stores its names in fasthttp's
// canonical form, where a keyed read finds every spelling.
//
//nolint:revive // flag-parameter: canonical is a property of the header store
func Wrap(handler fasthttp.RequestHandler, canonical bool) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		header := &ctx.Request.Header
		// The file server reads the canonical name only, so that is the field to keep from it.
		since := header.PeekCanonical(utils.UnsafeBytes(fasthttp.HeaderIfModifiedSince))
		if len(since) == 0 || len(fieldname.First(header, fasthttp.HeaderIfNoneMatch, canonical)) == 0 {
			handler(ctx)
			return
		}

		// The value is copied because removing the field rearranges the header's storage,
		// and put back for the rest of the chain, also when the handler panics.
		original := utils.CopyBytes(since)
		header.Del(fasthttp.HeaderIfModifiedSince)
		defer header.SetBytesV(fasthttp.HeaderIfModifiedSince, original)
		handler(ctx)
	}
}
