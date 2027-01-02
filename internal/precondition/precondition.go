// Package precondition evaluates the request preconditions fasthttp's file
// server leaves out, or judges otherwise than its callers need, in the order
// RFC 9110 §13.2.2 gives them. It is shared by Ctx.SendFile and the static
// middleware.
//
// If-Match and, without it, If-Unmodified-Since come first and fail a GET or
// HEAD with 412 Precondition Failed (§13.1.1, §13.1.4). The file server judges
// them too, but for every method, also one that has acted by then. It knows no
// entity tag that is made of the file later, see Defer, and drops one set ahead
// from its 412. It also judges each file it opens on the way to the answer,
// such as a compressed copy with a date of its own. So both fields are kept
// from it.
//
// A request that carries If-None-Match is not judged by its If-Modified-Since
// (§13.1.3). The file server sends no entity tag and evaluates the date alone.
// A client that holds one, from the etag middleware or from a handler that set
// an ETag ahead of SendFile, sends both fields, and was answered 304 by the
// date even though its tag no longer named the file: a file replaced with its
// modification time kept, as a deploy from an archive does, stayed stale. A
// tag set ahead is judged instead, with a date beside it or without, and a
// match is answered 304.
//
// The date those conditions are judged by is kept from lying in the future, see
// capLastModified, and an If-Modified-Since that does is no condition, see
// laterThanNow.
package precondition

import (
	"bytes"
	"io"
	"math"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/etag"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/filestream"
	"github.com/gofiber/fiber/v3/internal/headerlist"
)

// deferKey is the user value under which Defer leaves the entity tags of If-Match to its caller.
type deferKey struct{}

// leftKey is the user value under which the file server records that it sent a file and left its If-Match to the
// caller, see Left.
type leftKey struct{}

// Defer tells the file server that runs for ctx to leave an If-Match that names
// entity tags to the caller, which makes the entity tag of the response once
// the handlers returned, as the etag middleware does. Only the one that makes
// the tag can compare it, and it needs the whole file to make it of, so the
// file is then sent without the fields that select a part of it or answer 304,
// and read for a HEAD as for a GET, see serveDeferred. A handler between them
// may still change the response, and give a file without content some, so the
// condition is left to the caller even then, see Left.
// Without it a tag the file server does not know matches nothing.
func Defer(ctx *fasthttp.RequestCtx) {
	ctx.SetUserValue(deferKey{}, struct{}{})
}

// deferred reports whether Defer was called for ctx.
func deferred(ctx *fasthttp.RequestCtx) bool {
	return ctx.UserValue(deferKey{}) != nil
}

// Left reports whether a file server that ran for ctx sent a file, and left the If-Match of the request to the
// caller, see Defer: an If-Match that names entity tags, with no entity tag set on the response ahead of the file
// server. A response the caller makes no tag of, as the etag middleware makes none of one without content or of a
// stream it does not read, such as one a compression middleware between them made, holds no tag the request names.
// The caller refuses it with 412 Precondition Failed then, as the file server does without the caller.
func Left(ctx *fasthttp.RequestCtx) bool {
	return ctx.UserValue(leftKey{}) != nil
}

// headKey is the user value under which SendForHead asks the file server for the file of a HEAD.
type headKey struct{}

// SendForHead tells the file server that runs for ctx to answer a HEAD with the file it sends a GET, as the
// stream it sends it as. The file server reads no file for a HEAD, and answers with the length of the file alone,
// so a caller that gives the response of a GET other fields than the file server writes, as a compression
// middleware gives it a coding, has nothing to give them to: the HEAD would go out as another response than its
// GET (RFC 9110 §9.3.2). The request is served as it came but for its method, so a Range or a condition selects
// what it does for the GET, and the server sends no content in answer to a HEAD, whatever the response holds: the
// file is opened, and read only by a caller that reads the stream.
func SendForHead(ctx *fasthttp.RequestCtx) {
	ctx.SetUserValue(headKey{}, struct{}{})
}

type (
	// tagKey is the user value under which TagWith leaves the function that makes the entity tag of a file.
	tagKey struct{}
	// unmodifiedKey is the user value under which LeaveUnmodified records that a 200 was sent in place of a 304.
	unmodifiedKey struct{}
	// partKey is the user value under which the file server leaves the part of a file it sent, see TagPart.
	partKey struct{}
)

// part is the body of a 206 and the entity tag of the file it is cut from.
type part struct {
	stream io.Reader
	tag    []byte
}

// Tagger makes the entity tag of a file, see TagWith.
type Tagger func(file io.Reader, size int) []byte

// TagWith tells the file server that runs for ctx that the caller gives a 200 the entity tag that tag makes of its
// body, as the etag middleware does. A 304 and a 206 have to carry it as well (RFC 9110 Sections 15.4.5 and 15.3.7),
// and it is made of the whole file, which neither holds, see serveTagged for the 206 that goes out without. An ETag set ahead of the file server stays
// the tag of the file. tag reads a file of size bytes, at most math.MaxUint32, and returns nil if it does not get them.
func TagWith(ctx *fasthttp.RequestCtx, tag Tagger) {
	ctx.SetUserValue(tagKey{}, tag)
}

// Tagged reports whether TagWith was called for ctx. A handler that answers in place of the file server, as the cache
// does with a stored response, then sends its 200 in place of a 304 as well, see LeaveUnmodified.
func Tagged(ctx *fasthttp.RequestCtx) bool {
	return ctx.UserValue(tagKey{}) != nil
}

// LeaveUnmodified records that the 200 on ctx was sent in place of a 304, for the caller of TagWith to answer.
func LeaveUnmodified(ctx *fasthttp.RequestCtx) {
	ctx.SetUserValue(unmodifiedKey{}, struct{}{})
}

// Unmodified reports whether LeaveUnmodified was called for ctx: the validators of the request ask for a 304, and the
// response is the 200, for the caller to make the tag of that the 304 has to carry, see TagWith.
func Unmodified(ctx *fasthttp.RequestCtx) bool {
	return ctx.UserValue(unmodifiedKey{}) != nil
}

// TagPart gives a 206 that a file server sent for ctx the entity tag of its file, see TagWith, unless the response has
// one. A body that a handler read or replaced since, as ModifyResponse of the static middleware can, may be a part of
// other content than the file, and is left without.
func TagPart(ctx *fasthttp.RequestCtx) {
	// Only a stream of the file server's is recorded, a pointer, so this compares without a panic.
	p, ok := ctx.UserValue(partKey{}).(part)
	if ok && p.stream != nil && ctx.Response.BodyStream() == p.stream && !fieldname.Has(&ctx.Response.Header, fasthttp.HeaderETag) {
		ctx.Response.Header.SetCanonical(etagKey, p.tag)
	}
}

// Wrap returns handler, a fasthttp file server, run under the preconditions of
// the request. canonical says whether the request header stores its names in
// fasthttp's canonical form, where a keyed read finds every spelling. The file
// server reads a field in any, so what is kept from it is kept in any.
//
// A GET or HEAD whose If-Match holds for no entity tag set on the response
// ahead of the file server, or whose If-Unmodified-Since is earlier than the
// file's Last-Modified, is answered 412 Precondition Failed in place of the
// file, with the header fields set ahead and no content.
//
// The whole file goes out once a status that is no 2xx was set ahead: the
// conditions and a Range are about a response that would be successful (§13.2.1,
// §14.2).
//
// The If-Modified-Since field of a request that carries If-None-Match is kept
// from the file server, which a recipient MUST ignore then. The entity tag is
// left to whoever set it to judge: without the date the file server sends the
// file, and the etag middleware compares the tag it makes of it.
//
// A Last-Modified later than the Date of the response is replaced with that
// date, and an If-Modified-Since later than it is kept from the file server as
// well: no response carried that date since.
//
//nolint:revive // flag-parameter: canonical is a property of the header store
func Wrap(handler fasthttp.RequestHandler, canonical bool) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		tag, ok := ctx.UserValue(tagKey{}).(Tagger)
		if ok {
			// Left by a file sent before this one, whose pooled stream this one may come in.
			ctx.RemoveUserValue(unmodifiedKey{})
			ctx.RemoveUserValue(partKey{})
		}
		if ok && ctx.IsGet() &&
			ctx.Response.StatusCode() == fasthttp.StatusOK && !fieldname.Has(&ctx.Response.Header, fasthttp.HeaderETag) {
			serveTagged(ctx, handler, canonical, tag)
		} else {
			serveHead(ctx, handler, canonical)
		}
		capLastModified(&ctx.Response)
	}
}

// serveHead runs serve, for a HEAD the caller asked the file of as the GET it stands for, see SendForHead. The
// method is put back for the rest of the chain, also when the handler panics.
func serveHead(ctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler, canonical bool) { //nolint:revive // flag-parameter: see Wrap
	if ctx.IsHead() && ctx.UserValue(headKey{}) != nil {
		ctx.Request.Header.SetMethod(fasthttp.MethodGet)
		defer ctx.Request.Header.SetMethod(fasthttp.MethodHead)
	}
	serve(ctx, handler, canonical)
}

// serveTagged runs serve for a GET whose 200 the caller tags, see TagWith, and has its 304 and its 206 carry that tag.
//
// In place of a 304 the whole file is sent, for the caller to tag and to answer the 304 itself: a middleware between
// them, as one that compresses, may give the file another content, and with it another tag. So it is for a 206 whose
// If-None-Match names the tag, which comes before the Range (§13.2.2). If it names another one, the 206 is cut from the
// file as it is stored, so its tag is made here, of that file, which is read in blocks and not kept. Without that field
// the 206 goes out untagged, against §15.3.7: a client that fetches a large file in parts would have all of it read for each.
func serveTagged(ctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler, canonical bool, tag Tagger) { //nolint:revive // flag-parameter: see Wrap
	resp := &ctx.Response
	ahead := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(ahead)
	resp.Header.CopyTo(&ahead.Header)
	serve(ctx, handler, canonical)

	switch resp.StatusCode() {
	case fasthttp.StatusNotModified:
		serveAgain(ctx, handler, canonical, ahead, unmodified)
		if int64(resp.Header.ContentLength()) > math.MaxUint32 {
			ctx.NotModified() // the caller makes no tag of it
			return
		}
		LeaveUnmodified(ctx)
	case fasthttp.StatusPartialContent:
		noneMatch := headerlist.Join(fieldname.Lines(&ctx.Request.Header, fasthttp.HeaderIfNoneMatch, canonical))
		if len(noneMatch) == 0 {
			return
		}
		size := rangeSize(resp)
		if size < 0 || int64(size) > math.MaxUint32 {
			return
		}
		date := string(resp.Header.PeekCanonical(lastModifiedKey))
		serveAgain(ctx, handler, canonical, ahead, stored)
		// A file replaced since goes out whole, here and below: the part is one of another file.
		if resp.StatusCode() != fasthttp.StatusOK || resp.Header.ContentLength() != size ||
			string(resp.Header.PeekCanonical(lastModifiedKey)) != date {
			return
		}
		file := resp.BodyStream()
		if file == nil {
			file = bytes.NewReader(resp.Body())
		}
		value := tag(file, size)
		if etag.AnyMatch(utils.UnsafeString(noneMatch), utils.UnsafeString(value)) {
			serveAgain(ctx, handler, canonical, ahead, stored)
			return
		}

		serveAgain(ctx, handler, canonical, ahead, nil)
		if value == nil || resp.StatusCode() != fasthttp.StatusPartialContent {
			return
		}
		if rangeSize(resp) != size || string(resp.Header.PeekCanonical(lastModifiedKey)) != date {
			serveAgain(ctx, handler, canonical, ahead, stored)
			return
		}
		ctx.SetUserValue(partKey{}, part{stream: resp.BodyStream(), tag: value})
	default:
	}
}

// serveAgain runs serve once more, without the request fields in names, on the response as it stood ahead of the file
// server. The conditions left are judged again, as the file may have been replaced since.
func serveAgain(ctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler, canonical bool, ahead *fasthttp.Response, names []string) { //nolint:revive // flag-parameter: see Wrap
	// Dropping the body closes the file it streams.
	ctx.Response.ResetBody()
	ahead.Header.CopyTo(&ctx.Response.Header)
	fieldname.Without(&ctx.Request.Header, canonical, func() { serve(ctx, handler, canonical) }, names...)
}

// rangeSize returns the size of the file a 206 is cut from, of the Content-Range the file server writes on it, "bytes
// start-end/size", or -1.
func rangeSize(resp *fasthttp.Response) int {
	_, length, _ := bytes.Cut(resp.Header.Peek(fasthttp.HeaderContentRange), []byte("/"))
	size, err := fasthttp.ParseUint(length)
	if err != nil {
		return -1
	}
	return size
}

// The names the wrapper reads on every request, spelled as fasthttp files them, so that a read skips normalizing
// its key; shared and never written.
var (
	ifUnmodifiedSinceKey = []byte(fasthttp.HeaderIfUnmodifiedSince)
	ifModifiedSinceKey   = []byte(fasthttp.HeaderIfModifiedSince)
	lastModifiedKey      = []byte(fasthttp.HeaderLastModified)
	etagKey              = []byte("Etag")
)

var (
	// partial names the fields that make the file server answer with something other than the whole file.
	partial = []string{fasthttp.HeaderRange, fasthttp.HeaderIfRange, fasthttp.HeaderIfModifiedSince}
	// selecting names those and the ones that make it refuse the request.
	selecting = append([]string{fasthttp.HeaderIfMatch, fasthttp.HeaderIfUnmodifiedSince}, partial...)
	// stored names those of partial and the one that gives the file a coding, which a part of it never has.
	stored = append([]string{fasthttp.HeaderAcceptEncoding}, partial...)
	// unmodified names those of partial and the other one that is answered 304.
	unmodified = append([]string{fasthttp.HeaderIfNoneMatch}, partial...)
)

// sendsCondition reports whether the request carries an If-Match or an If-Unmodified-Since. It runs for every
// file, and nearly none is asked for under either, so it allocates nothing, and reads the names as they are stored
// where it can: a keyed read that normalizes its key first costs several times as much. If-Match is a list, whose
// first line may be empty (§5.3), so all of its lines are read. Names kept as they were sent take one walk.
func sendsCondition(h *fasthttp.RequestHeader, canonical bool) bool { //nolint:revive // flag-parameter: see Wrap
	if canonical {
		return len(h.PeekCanonical(ifUnmodifiedSinceKey)) > 0 || len(fieldname.First(h, fasthttp.HeaderIfMatch, canonical)) > 0
	}
	for k, v := range h.All() {
		if name := utils.UnsafeString(k); len(v) > 0 &&
			(utils.EqualFold(name, fasthttp.HeaderIfMatch) || utils.EqualFold(name, fasthttp.HeaderIfUnmodifiedSince)) {
			return true
		}
	}
	return false
}

// serve is the handler Wrap returns, short of the date it sends.
func serve(ctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler, canonical bool) { //nolint:revive // flag-parameter: see Wrap
	header := &ctx.Request.Header
	if ctx.Response.StatusCode() >= fasthttp.StatusMultipleChoices {
		fieldname.Without(header, canonical, func() { handler(ctx) }, selecting...)
		return
	}
	if !sendsCondition(header, canonical) {
		serveIfNoneMatch(ctx, handler, canonical)
		return
	}

	// Another method has acted by the time its file is sent, so neither field is judged for it.
	var match, since []byte
	if ctx.IsGet() || ctx.IsHead() {
		// A list field: its lines are one list (§5.3). A line without a value names nothing to judge by.
		match = headerlist.Join(fieldname.Lines(header, fasthttp.HeaderIfMatch, canonical))
		// Several lines are a list of dates, which is ignored (§13.1.4).
		if since = fieldname.First(header, fasthttp.HeaderIfUnmodifiedSince, canonical); repeated(header, fasthttp.HeaderIfUnmodifiedSince, canonical) {
			since = nil
		}
	}
	fieldname.Without(header, canonical, func() {
		switch {
		case len(match) > 0: // If-Unmodified-Since is ignored beside it (§13.1.4)
			serveIfMatch(ctx, handler, canonical, match)
		case len(since) > 0:
			serveIfUnmodifiedSince(ctx, handler, canonical, since)
		default:
			serveIfNoneMatch(ctx, handler, canonical)
		}
	}, fasthttp.HeaderIfMatch, fasthttp.HeaderIfUnmodifiedSince)
}

// clock is the latest time inFuture read, in Unix seconds. A date that is not later than it is not later than now
// either, so the clock is read again only for a date past it.
var clock atomic.Int64

// inFuture reports whether sec, a time in Unix seconds, lies in the future.
func inFuture(sec int64) bool {
	if sec <= clock.Load() {
		return false
	}
	nowSec := time.Now().Unix()
	clock.Store(nowSec)
	return sec > nowSec
}

// laterThanNow reports whether date, the value of an If-Modified-Since, is an HTTP-date that lies in the future.
//
// No Last-Modified sent here does, see capLastModified, so such a date names no response of this server as it
// is: it was sent before the date was capped, or by a server whose clock is ahead. The file server would
// answer it 304 for every version of the file written before the date comes, the staleness the cap is there to
// end, while sending the file in its place is always right. A date that is none is the file server's to ignore.
func laterThanNow(date []byte) bool {
	at, err := fasthttp.ParseHTTPDate(date)
	return err == nil && inFuture(at.Unix())
}

// capLastModified replaces a Last-Modified that is later than the Date of the response with that date.
//
// An origin server MUST NOT generate a Last-Modified later than the time the message originates, and MUST
// replace a modification time that lies in the future by its own clock with that time (RFC 9110 §8.8.2.1).
// The file server sends the time the file system has, whatever it is: a file extracted with the dates of
// another machine, or written under a clock that was ahead, went out dated in the future, and a client that
// held that date was answered 304 for every version written before it came. A file asked for within the second it was
// written in can be dated past the Date as well, see messageDate.
//
// The conditions of a request are still judged by the time the file system has, so until the clock passes it
// the file is sent to every If-Modified-Since, which no date sent here is as late as.
func capLastModified(resp *fasthttp.Response) {
	// The file server writes the name in this spelling, whatever the header does with the names it is given.
	field := resp.Header.PeekCanonical(lastModifiedKey)
	if len(field) == 0 {
		return
	}
	modified, err := fasthttp.ParseHTTPDate(field)
	if err != nil {
		return
	}
	if modified.Unix() <= latestDate.Load() {
		return
	}
	sent := messageDate()
	latestDate.Store(sent)
	if modified.Unix() > sent {
		var date [len(http.TimeFormat)]byte
		resp.Header.SetBytesV(fasthttp.HeaderLastModified, fasthttp.AppendHTTPDate(date[:0], time.Unix(sent, 0)))
	}
}

// latestDate is the latest time messageDate returned. No later response has an earlier Date, so only a file dated
// past it costs a call.
var latestDate atomic.Int64

// messageDate returns the time, in Unix seconds, of the Date the server would send now. fasthttp renews that field
// once a second, so it is behind the clock for up to a second, and gives it away only with a header it writes.
func messageDate() int64 {
	var header fasthttp.ResponseHeader
	_, field, _ := bytes.Cut(header.AppendBytes(nil), []byte("\r\nDate: "))
	field, _, _ = bytes.Cut(field, []byte("\r\n"))
	date, err := fasthttp.ParseHTTPDate(field)
	if err != nil {
		return time.Now().Unix()
	}
	return date.Unix()
}

// serveIfMatch serves a request that carries If-Match, with the value match (§13.1.1).
func serveIfMatch(ctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler, canonical bool, match []byte) { //nolint:revive // flag-parameter: see Wrap
	// "*" holds for any current representation, and the file server answers for a file that is not there.
	if etag.Wildcard(utils.UnsafeString(match)) {
		serveIfNoneMatch(ctx, handler, canonical)
		return
	}

	// The file server sends no entity tag of its own, so the only one there is to
	// compare is one the caller set ahead, in whatever case it spelled the name.
	tag := fieldname.First(&ctx.Response.Header, fasthttp.HeaderETag, false)
	switch {
	case len(tag) > 0:
		if etag.AnyStrongMatch(utils.UnsafeString(match), utils.UnsafeString(tag)) {
			serveIfNoneMatch(ctx, handler, canonical)
			return
		}
	case deferred(ctx):
		serveDeferred(ctx, handler, canonical)
		// Any other answer is no representation the condition could be about: a miss stays a miss.
		if ctx.Response.StatusCode() == fasthttp.StatusOK {
			ctx.SetUserValue(leftKey{}, struct{}{})
		}
		return
	}

	ahead := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(ahead)
	ctx.Response.Header.CopyTo(&ahead.Header)
	serveWhole(ctx, handler, canonical)
	// Any other answer is no representation the condition could be about: a miss stays a miss.
	if ctx.Response.StatusCode() == fasthttp.StatusOK {
		refuse(&ctx.Response, &ahead.Header)
	}
}

// serveDeferred serves the whole file to a request whose If-Match the caller judges, see Defer. The file server reads
// no file for a HEAD, so the caller would have nothing to make the tag of, and the HEAD would go out with neither its
// If-Match nor its If-Modified-Since judged. A HEAD is served the file a GET is instead, to be answered as that GET
// would be (RFC 9110 §9.3.2); the server sends no content in answer to a HEAD, whatever the response holds.
func serveDeferred(ctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler, canonical bool) { //nolint:revive // flag-parameter: see Wrap
	if ctx.IsHead() {
		ctx.Request.Header.SetMethod(fasthttp.MethodGet)
		defer ctx.Request.Header.SetMethod(fasthttp.MethodHead)
	}
	serveWhole(ctx, handler, canonical)
}

// serveIfUnmodifiedSince serves a request that carries If-Unmodified-Since and
// no If-Match (§13.1.4). Only the file server knows the date of the file, so
// the whole file is asked for first, and the request as it came when the
// condition holds and it asks for something else than the whole file.
func serveIfUnmodifiedSince(ctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler, canonical bool, since []byte) { //nolint:revive // flag-parameter: see Wrap
	// A value that is no HTTP-date, a list of dates among them, is ignored (§13.1.4).
	date, err := fasthttp.ParseHTTPDate(since)
	if err != nil {
		serveIfNoneMatch(ctx, handler, canonical)
		return
	}

	ahead := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(ahead)
	ctx.Response.Header.CopyTo(&ahead.Header)
	whole := serveWhole(ctx, handler, canonical)
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		return
	}
	if modifiedAfter(&ctx.Response, date) {
		refuse(&ctx.Response, &ahead.Header)
		return
	}
	// The tag comes after the date and before the Range (§13.2.2), so it is judged with the file the date is of.
	if namesTag(ctx, canonical) {
		ctx.NotModified()
		return
	}
	if !whole {
		// Dropping the body closes the file it streams.
		ctx.Response.ResetBody()
		ahead.Header.CopyTo(&ctx.Response.Header)
		serveForIfNoneMatch(ctx, handler, canonical)
		// The file may have been replaced since the first call read it, and the condition is about the one sent.
		if status := ctx.Response.StatusCode(); (status == fasthttp.StatusOK || status == fasthttp.StatusPartialContent) &&
			modifiedAfter(&ctx.Response, date) {
			refuse(&ctx.Response, &ahead.Header)
		}
	}
}

// modifiedAfter reports whether the Last-Modified the file server wrote to resp is later than date.
func modifiedAfter(resp *fasthttp.Response, date time.Time) bool {
	modified, err := fasthttp.ParseHTTPDate(resp.Header.Peek(fasthttp.HeaderLastModified))
	return err == nil && modified.After(date)
}

// Revalidates reports whether the request carries a field Wrap answers 304 by, an If-None-Match or an
// If-Modified-Since the file server reads. A 304 wipes the response, so the caller keeps the header set ahead then.
func Revalidates(h *fasthttp.RequestHeader, canonical bool) bool { //nolint:revive // flag-parameter: see Wrap
	return len(ifModifiedSince(h, canonical)) > 0 || len(fieldname.First(h, fasthttp.HeaderIfNoneMatch, canonical)) > 0
}

// ifModifiedSince returns the date the file server answers 304 by. It is read for every file too, see sendsCondition.
func ifModifiedSince(h *fasthttp.RequestHeader, canonical bool) []byte { //nolint:revive // flag-parameter: see Wrap
	if canonical {
		return h.PeekCanonical(ifModifiedSinceKey)
	}
	return fieldname.First(h, fasthttp.HeaderIfModifiedSince, canonical)
}

// serveIfNoneMatch runs handler and answers 304 when the If-None-Match of the request names the tag set ahead.
func serveIfNoneMatch(ctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler, canonical bool) { //nolint:revive // flag-parameter: see Wrap
	matched := namesTag(ctx, canonical) // read first: the file server drops the tag from a 416
	serveForIfNoneMatch(ctx, handler, canonical)
	if !matched {
		return
	}
	switch ctx.Response.StatusCode() {
	// The tag comes before the Range (§13.2.2), so a 416 is answered 304 as well.
	case fasthttp.StatusOK, fasthttp.StatusPartialContent, fasthttp.StatusRequestedRangeNotSatisfiable:
		// The 304 the file server gives, which SendFile and static complete with the fields set ahead.
		ctx.NotModified()
	default:
	}
}

// repeated reports whether h holds several lines of the field name.
func repeated(h *fasthttp.RequestHeader, name string, canonical bool) bool { //nolint:revive // flag-parameter: see Wrap
	return len(fieldname.Lines(h, name, canonical)) > 1
}

// serveForIfNoneMatch runs handler without the If-Modified-Since field of a request that carries If-None-Match, or
// whose date lies in the future or comes with another one (§13.1.3).
func serveForIfNoneMatch(ctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler, canonical bool) { //nolint:revive // flag-parameter: see Wrap
	header := &ctx.Request.Header
	since := ifModifiedSince(header, canonical)
	if len(since) > 0 && (len(fieldname.First(header, fasthttp.HeaderIfNoneMatch, canonical)) > 0 || laterThanNow(since) ||
		repeated(header, fasthttp.HeaderIfModifiedSince, canonical)) {
		fieldname.Without(header, canonical, func() { handler(ctx) }, fasthttp.HeaderIfModifiedSince)
		return
	}
	handler(ctx)
}

// namesTag reports whether the If-None-Match of the request names the tag set ahead, so that the file is answered 304.
// The tag is judged, and not the date: it is the only one there is (§13.1.2), and "*" holds for a file without one as
// well. Only a GET or a HEAD is answered so: another method has acted by the time its file is sent, so the file goes
// out.
func namesTag(ctx *fasthttp.RequestCtx, canonical bool) bool { //nolint:revive // flag-parameter: see Wrap
	if !ctx.IsGet() && !ctx.IsHead() {
		return false
	}
	noneMatch := headerlist.Join(fieldname.Lines(&ctx.Request.Header, fasthttp.HeaderIfNoneMatch, canonical))
	if len(noneMatch) == 0 {
		return false
	}
	tag := fieldname.First(&ctx.Response.Header, fasthttp.HeaderETag, false)
	return etag.AnyMatch(utils.UnsafeString(noneMatch), utils.UnsafeString(tag))
}

// serveWhole runs handler for the whole file, without the fields of partial. It reports whether the request carried
// none of them, so that the answer is the one the request as it came would get.
func serveWhole(ctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler, canonical bool) bool { //nolint:revive // flag-parameter: see Wrap
	header := &ctx.Request.Header
	for _, name := range partial {
		if len(fieldname.First(header, name, canonical)) > 0 {
			fieldname.Without(header, canonical, func() { handler(ctx) }, partial...)
			return false
		}
	}
	handler(ctx)
	return true
}

// refuse answers 412 Precondition Failed in place of what the file server wrote to resp, from ahead, the
// response header as the caller had set it, and without content.
func refuse(resp *fasthttp.Response, ahead *fasthttp.ResponseHeader) {
	// Dropping the body closes the file it streams.
	resp.ResetBody()
	ahead.CopyTo(&resp.Header)
	filestream.DropBodyFields(&resp.Header)
	resp.SetStatusCode(fasthttp.StatusPreconditionFailed)
}
