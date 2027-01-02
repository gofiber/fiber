// Package wiretarget spells the path the router matched the way a request
// line carries it, for middleware that hands the request on to something that
// reads request lines: a proxy upstream, a net/http or fasthttp handler.
package wiretarget

import (
	"bytes"
	"math"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/appconfig"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/ipv6host"
	"github.com/gofiber/utils/v2"
	"github.com/gofiber/utils/v2/simd"
	"github.com/valyala/fasthttp"
)

// Ctx is what this package reads of a fiber.Ctx, App being *fiber.App. Naming
// either would be an import cycle: package fiber serves net/http handlers here.
type Ctx[App any] interface {
	App() App
	OriginalURL() string
	Path(override ...string) string
	Request() *fasthttp.Request
	Response() *fasthttp.Response
	RequestCtx() *fasthttp.RequestCtx
	IsAbandoned() bool
	Locals(key any, value ...any) any
}

type timeoutAnswerKey struct{}

// TimeoutAnswerKey is the request local under which timeout.New leaves the *TimeoutAnswer of the request.
var TimeoutAnswerKey any = timeoutAnswerKey{}

// TimeoutAnswer is what timeout.New answered a request with that timed out.
type TimeoutAnswer struct {
	response *fasthttp.Response // the timeout response Set left on the RequestCtx, under set
	end      *End               // what c.End is sending, under Mu
	Mu       sync.Mutex         // held by timeout.New while it answers, also while OnTimeout runs
	set      sync.Mutex         // held only while Set and Foreign run, so neither waits for OnTimeout
}

// Set makes a copy of resp the timeout response of ctx. The caller holds Mu.
func (a *TimeoutAnswer) Set(ctx *fasthttp.RequestCtx, resp *fasthttp.Response) {
	a.set.Lock()
	defer a.set.Unlock()
	ctx.TimeoutErrorWithResponse(resp)
	a.response = ctx.LastTimeoutErrorResponse()
}

// Foreign reports whether ctx holds a timeout response that Set did not leave there: a fasthttp handler, such as
// fasthttp.TimeoutHandler, answered with it and may still run. A TimeoutHandler that gives up after Set is missed, as
// fasthttp keeps the first response: see TimeoutHandlerRuns.
func (a *TimeoutAnswer) Foreign(ctx *fasthttp.RequestCtx) bool {
	a.set.Lock()
	defer a.set.Unlock()
	resp := ctx.LastTimeoutErrorResponse()
	return resp != nil && resp != a.response
}

// Sent reports whether Set left a timeout response, after which fasthttp drops that of a fasthttp.TimeoutHandler.
func (a *TimeoutAnswer) Sent() bool {
	a.set.Lock()
	defer a.set.Unlock()
	return a.response != nil
}

// Adopt makes resp, the timeout response that a fasthttp handler left on ctx, the one of a, as if Set had left it. It
// reports whether that handler is one that a fasthttp.TimeoutHandler gave up on. The caller then sees to it that the
// request is closed (see Hold): fasthttp would close it as soon as that handler is done, whatever else still runs on it.
// Otherwise the handler called ctx.TimeoutError, and nothing ever tells when what it left running on ctx is done: the
// request is then never closed, neither by fasthttp nor by the caller.
func (a *TimeoutAnswer) Adopt(ctx *fasthttp.RequestCtx, resp *fasthttp.Response) bool {
	retained := timeoutRetained(ctx)
	if retained == nil || timeoutHandlers(ctx) == nil || requestServer(ctx) == nil {
		ctx.TimeoutErrorWithResponse(resp)
		return false
	}
	if retained.Swap(true) {
		return false
	}
	a.set.Lock()
	defer a.set.Unlock()
	a.response = resp
	return true
}

// CloseAfterTimeout makes resp, the timeout response of ctx, the last one on its connection, which a handler that was given up on may
// still write to. It replaces resp, since the server may be reading it if a fasthttp.TimeoutHandler gave up on the app.
func CloseAfterTimeout(ctx *fasthttp.RequestCtx, resp *fasthttp.Response) *fasthttp.Response {
	held := timeoutResponse(ctx)
	if held == nil || resp.ConnectionClose() {
		return resp
	}
	closing := new(fasthttp.Response)
	resp.CopyTo(closing)
	closing.SetConnectionClose()
	if !held.CompareAndSwap(resp, closing) {
		return CloseAfterTimeout(ctx, held.Load()) // replaced meanwhile, and Adopt needs the one that ctx holds
	}
	return closing
}

// What fasthttp keeps in a RequestCtx to tell when to close a request that timed out. Bridge until it has accessors.
var (
	// timeoutHandlers is the number of handlers that a fasthttp.TimeoutHandler runs, less one once fasthttp's server has
	// let go of the request.
	timeoutHandlers = field[fasthttp.RequestCtx, atomic.Int32]("timeoutHandlers")
	// timeoutRetained is set by ctx.TimeoutError, whose caller may go on using the request for any time.
	timeoutRetained = field[fasthttp.RequestCtx, atomic.Bool]("timeoutRetained")
	// requestServer is the server of the request. A custom one, which sets the RequestCtx up itself, never lets go of the
	// request in that count, whatever ConnRequestNum says.
	requestServer = field[fasthttp.RequestCtx, *fasthttp.Server]("s")
	// timeoutResponse is what LastTimeoutErrorResponse returns.
	timeoutResponse = field[fasthttp.RequestCtx, atomic.Pointer[fasthttp.Response]]("timeoutResponse")
	customServer    = sync.OnceValue(func() *fasthttp.Server {
		ctx := new(fasthttp.RequestCtx)
		ctx.Init2(nil, nil, false)
		return *requestServer(ctx)
	})
)

// requestIsTLS is set by fasthttp's server on a request that arrived over TLS. Bridge until it has an accessor.
var requestIsTLS = field[fasthttp.Request, bool]("isTLS")

// field returns the function that finds the unexported field name of an S. It returns nil if there is no such field of
// type T.
func field[S, T any](name string) func(*S) *T {
	f, ok := reflect.TypeFor[S]().FieldByName(name)
	if !ok || f.Type != reflect.TypeFor[T]() {
		return func(*S) *T { return nil }
	}
	return func(s *S) *T {
		return (*T)(unsafe.Add(unsafe.Pointer(s), f.Offset)) //nolint:gosec // G103: the field has this type
	}
}

// SetTLS marks req as one that arrived over TLS, as fasthttp's server does: its URI has the scheme https then, also once a
// handler gave req another target. A client that sends it on goes by that scheme.
func SetTLS(req *fasthttp.Request) {
	if isTLS := requestIsTLS(req); isTLS != nil {
		*isTLS = true
	}
}

// TimeoutHandlerRuns reports whether a fasthttp.TimeoutHandler gave up on a handler that may still run on ctx, for a
// handler that came back once Set had left its response. fasthttp's server lets go of ctx soon after the answer, as does
// a TimeoutHandler around the app, so this waits a little for them. left tells that the timeout.New in front does not
// wait for the caller any more: the server lets go only after that, and waiting for it would hold up the answer.
//
//nolint:revive // flag-parameter: left is a state of the request
func TimeoutHandlerRuns(ctx *fasthttp.RequestCtx, left bool) bool {
	if !left && servedByFasthttp(ctx) {
		return true
	}
	return !timeoutHandlersDone(ctx, 1024*time.Millisecond)
}

// servedByFasthttp reports whether fasthttp's server serves ctx, and so lets go of it once it has timed out.
func servedByFasthttp(ctx *fasthttp.RequestCtx) bool {
	server := requestServer(ctx)
	return server != nil && *server != nil && *server != customServer()
}

// awaitTimeoutHandlers waits until every handler on ctx that a fasthttp.TimeoutHandler runs is done, and fasthttp's
// server has let go of ctx, which it does only once ctx has a timeout response.
func awaitTimeoutHandlers(ctx *fasthttp.RequestCtx) { timeoutHandlersDone(ctx, math.MaxInt64) }

// timeoutHandlersDone waits for that for at most limit, and reports whether it came true. fasthttp tells nobody, so this
// asks again and again, less often as time goes by.
func timeoutHandlersDone(ctx *fasthttp.RequestCtx, limit time.Duration) bool {
	count, server := timeoutHandlers(ctx), requestServer(ctx)
	if count == nil || server == nil {
		return false
	}
	var done int32 // the count when all are done
	if servedByFasthttp(ctx) {
		done = -1
	}
	for wait := time.Millisecond; count.Load() > done; wait = min(2*wait, time.Second) {
		if limit -= wait; limit < 0 {
			return false
		}
		time.Sleep(wait)
	}
	return true
}

// CloseTimedOut closes what the request on ctx, which has timed out, holds: its values, temporary files and body streams. It
// waits until every handler that a fasthttp.TimeoutHandler gave up on is done, as fasthttp's server does with a request of
// its own, unless something calls ctx.TimeoutError until then: such a request is left to its caller.
func CloseTimedOut(ctx *fasthttp.RequestCtx) {
	retained := timeoutRetained(ctx)
	if retained == nil || retained.Load() {
		return
	}
	awaitTimeoutHandlers(ctx)
	if retained.Load() {
		return
	}
	ctx.Request.ResetUserValues()
	ctx.Request.RemoveMultipartFormFiles()
	_ = ctx.Request.CloseBodyStream()  //nolint:errcheck // nobody reads it any more
	_ = ctx.Response.CloseBodyStream() //nolint:errcheck // it is never sent
}

// SetBeforeAnswer sets a user value of ctx, unless timeout.New has answered the request: it does so on another goroutine
// than the handlers behind it run on, and the middleware in front may then read the user values.
func SetBeforeAnswer(ctx *fasthttp.RequestCtx, key, value any) {
	beforeAnswer(ctx, func(*TimeoutAnswer) { ctx.SetUserValue(key, value) })
}

// beforeAnswer calls fn, which no timeout.New answers during, unless one has. It reports whether it did. fn is given the answer of
// the one in front, or nil.
func beforeAnswer(ctx *fasthttp.RequestCtx, fn func(inFront *TimeoutAnswer)) bool {
	inFront, ok := ctx.Value(TimeoutAnswerKey).(*TimeoutAnswer) // UserValue would read without a lock
	if !ok {
		fn(nil)
		return true
	}
	if !inFront.Mu.TryLock() {
		return false
	}
	defer inFront.Mu.Unlock()
	if ctx.LastTimeoutErrorResponse() != nil {
		return false
	}
	fn(inFront)
	return true
}

// CtxCopyOmits keeps the answer out of a CtxCopy, whose own timeout.New answers for it.
func (*TimeoutAnswer) CtxCopyOmits() bool { return true }

// TimeoutInFront is what the innermost timeout.New in front of a handler goes by, or nil for both without one.
type TimeoutInFront struct {
	Answer *TimeoutAnswer
	Run    *answer.Run
}

// TimeoutInFrontOf returns that for a handler that is about to run on ctx. Ask before it does: one that was given up on
// may write the locals this reads, and a timeout.New of an app it calls leaves its own there.
func TimeoutInFrontOf(ctx *fasthttp.RequestCtx) TimeoutInFront {
	inFront, ok := ctx.UserValue(TimeoutAnswerKey).(*TimeoutAnswer)
	if !ok {
		return TimeoutInFront{}
	}
	return TimeoutInFront{Answer: inFront, Run: answer.RunOf(ctx)}
}

type timeoutWatchKey struct{}

// TimeoutWatch is how a Fiber context learns that a handler which one of its own called on the request, such as the one
// of a nested app, was given up on after a timeout and may still use the request. Whoever gives a handler up tells the
// contexts in front of it. LastTimeoutErrorResponse cannot be asked for that: a fasthttp.TimeoutHandler around the app
// writes it on another goroutine.
//
// The first watch of a request, the one with none in front, also tells when nothing uses the request any more: once its
// own context is done with it, whose handlers called all others, and so are the handlers that were given up on (see Hold).
type TimeoutWatch struct {
	front  *TimeoutWatch              // of the context whose handler called the app of this one, or nil
	end    atomic.Pointer[requestEnd] // of the first watch, once Hold was called
	status atomic.Int32               // of the timeout response, 0 while there is none
	left   atomic.Bool                // the context is done with the request
	shared atomic.Bool                // the watch is in front of another one
}

// requestEnd waits until nothing uses a request any more.
type requestEnd struct {
	ctx   *fasthttp.RequestCtx // nil for one that did not time out, which fasthttp's server uses again
	run   func(done []func())
	done  []func() // under mu
	mu    sync.Mutex
	users atomic.Int32 // the first context, and each one that called Hold and not Done
	left  atomic.Bool  // the first context is no user any more
	over  bool         // run is called, under mu
}

// CtxCopyOmits leaves the watch out of a copy of the request (see fiber.CopyCtx): the request does not wait for a
// handler that runs on the copy.
func (*TimeoutWatch) CtxCopyOmits() bool { return true }

// usesTimeouts is set once the process uses timeouts. Any other one is spared the watches.
var usesTimeouts atomic.Bool

// UseTimeouts has WatchTimeouts watch. timeout.New calls it, the registration of a fasthttp handler, which may be a
// fasthttp.TimeoutHandler, and ScheduleReclaim, for a timeout of the caller's own.
func UseTimeouts() { usesTimeouts.Store(true) }

// UsesTimeouts reports whether UseTimeouts was called. A handler can go on beside the middleware in front of its timeout.New then,
// and one of them store a user value while the other reads one: that takes RequestCtx.Value, which locks them, not UserValue.
func UsesTimeouts() bool { return usesTimeouts.Load() }

// WatchTimeouts returns a watch for a context that starts to serve ctx, or nil in a process without timeouts. It is
// last, the one the context has kept of a request before (see Leave), if that is not nil.
func WatchTimeouts(ctx *fasthttp.RequestCtx, last *TimeoutWatch) *TimeoutWatch {
	if !usesTimeouts.Load() {
		return nil
	}
	return startTimeoutWatch(ctx, last)
}

// startTimeoutWatch is WatchTimeouts in a process that uses timeouts, apart so that the check is inlined.
func startTimeoutWatch(ctx *fasthttp.RequestCtx, w *TimeoutWatch) *TimeoutWatch {
	front := TimeoutWatchOf(ctx)
	for front != nil && (front == w || front.left.Load()) { // of a Reset before, or of an app the same handler called
		front = front.front
	}
	if front != nil {
		front.shared.Store(true)
	}
	if w == nil || w.shared.Load() || w.status.Load() != 0 {
		w = new(TimeoutWatch)
	}
	w.front = front
	ctx.SetUserValue(timeoutWatchKey{}, w)
	return w
}

// TimeoutWatchOf returns the watch of the context that serves ctx, or nil. Ask before a handler runs: one that was given
// up on may write the locals this reads.
func TimeoutWatchOf(ctx *fasthttp.RequestCtx) *TimeoutWatch {
	w, ok := ctx.UserValue(timeoutWatchKey{}).(*TimeoutWatch)
	if !ok {
		return nil
	}
	return w
}

// GiveUp tells the context of w and the ones in front of it that a handler behind them was given up on, and the status
// of the timeout response.
func (w *TimeoutWatch) GiveUp(status int) {
	for ; w != nil; w = w.front {
		w.status.Store(int32(status)) //nolint:gosec // an HTTP status
	}
}

// Leave records that the context of w is done with ctx, so that a later one does not take it for one in front. It
// reports whether the context may keep w for its next request, which most do and so allocate none: not if w is or was
// part of a chain or a handler was given up on, as others may have it then. Of an abandoned context, whose request may
// be over, ctx is nil.
func (w *TimeoutWatch) Leave(ctx *fasthttp.RequestCtx) bool {
	if ctx == nil || w.front != nil || w.shared.Load() || w.status.Load() != 0 {
		w.left.Store(true)
		if end := w.end.Load(); end != nil {
			end.leave()
		}
		return false
	}
	ctx.RemoveUserValue(timeoutWatchKey{})
	return true
}

// Hold records that handlers of the context of w were given up on and still use the request, ctx, until Done is called.
// Once nothing uses the request any more, run gets what the contexts gave Done: the one of the first Hold, for all.
func (w *TimeoutWatch) Hold(ctx *fasthttp.RequestCtx, run func(done []func())) {
	first := w.first()
	for {
		if end := first.end.Load(); end != nil {
			end.users.Add(1)
			break
		}
		end := &requestEnd{run: run}
		if ctx.LastTimeoutErrorResponse() != nil {
			end.ctx = ctx
		}
		end.users.Store(2) // the first context, which can leave as soon as it finds the end, and that of w
		if first.end.CompareAndSwap(nil, end) {
			break
		}
	}
	if first.left.Load() { // possibly before there was an end to tell, if a fasthttp.TimeoutHandler gave up on the app of w
		first.end.Load().leave()
	}
}

// leave takes the first context off, once.
func (e *requestEnd) leave() {
	if !e.left.Swap(true) && e.users.Add(-1) == 0 {
		go e.finish() // it may take its time, and the timeout response goes out next
	}
}

// finish calls run, once, after the last user is gone. The handler of a fasthttp.TimeoutHandler that gave up on it after
// the first context left is no user, but the apps it calls can still get one, whose timeout.New gives up in turn. So this
// waits for that handler, and leaves run to the last of the users that came in the meantime.
func (e *requestEnd) finish() {
	if e.ctx != nil {
		awaitTimeoutHandlers(e.ctx)
	}
	e.mu.Lock()
	last := !e.over && e.users.Load() == 0
	e.over = e.over || last
	e.mu.Unlock()
	if last {
		e.run(e.done)
	}
}

// Keep has the request, ctx, never end: a handler that nothing tells the end of may still run on it.
func (w *TimeoutWatch) Keep(ctx *fasthttp.RequestCtx) {
	if w != nil {
		w.Hold(ctx, func([]func()) {})
	}
}

// Done records that the context of w, which called Hold, is done with the request.
func (w *TimeoutWatch) Done(done func()) {
	end := w.first().end.Load()
	end.mu.Lock()
	end.done = append(end.done, done)
	end.mu.Unlock()
	w.Leave(nil)
	if end.users.Add(-1) == 0 {
		end.finish()
	}
}

// first returns the watch of the first context that served the request.
func (w *TimeoutWatch) first() *TimeoutWatch {
	for w.front != nil {
		w = w.front
	}
	return w
}

// Status returns the status of the timeout response of a handler that was given up on, or 0.
func (w *TimeoutWatch) Status() int { return int(w.status.Load()) }

type standsForKey struct{}

// StandFor records that ctx, which a middleware has made, stands for request: Ctx.ID and Ctx.StartTime are of that one then.
func StandFor(ctx *fasthttp.RequestCtx, request Request) {
	ctx.SetUserValue(standsForKey{}, request)
}

// Request is what fasthttp's server gives a request, and no one else can.
type Request struct {
	Start time.Time
	ID    uint64
}

// RequestOf returns that of the request ctx is or stands for.
func RequestOf(ctx *fasthttp.RequestCtx) Request {
	// Unlike UserValue, Value may run while the handler that a timeout gave up on stores a local.
	if request, ok := ctx.Value(standsForKey{}).(Request); ok {
		return request
	}
	return Request{ID: ctx.ID(), Start: ctx.Time()}
}

// Outcome is what Serve did with a request, and so the answer its caller gives when the handler did not run.
type Outcome uint8

const (
	// Served means the handler ran.
	Served Outcome = iota
	// NotFound means the handler did not run, because it would read the routed path as another name than the router
	// matched: the caller answers 404 Not Found.
	NotFound
	// BadRequest means the handler did not run, because the routed path holds a "%" that begins no escape (see
	// HasStrayPercent), which net/http's own server answers 400 Bad Request for: the caller answers the same.
	BadRequest
)

// Allowance names what SegmentsAsRouted lets through that it refuses
// otherwise, for a caller that was told the reader keeps it as sent.
type Allowance uint8

const (
	// AllowSlashes lets an escaped slash and an empty segment through.
	AllowSlashes Allowance = 1 << iota
	// AllowParameters lets a path parameter through on a segment that has a
	// name other than "." and "..".
	AllowParameters
)

// Routed returns the request target to hand on for c: the path the router
// matched, spelled as a request line has to carry it, then the query.
//
// Under the default configuration c.Path() is nearly that spelling already:
// escapes of unreserved characters decoded, every other escape kept, dot
// segments resolved and empty segments kept. What it may still hold raw is
// written as an escape, the valid spelling of the same name: a stray "%" that
// begins no escape as "%25" (the net/http adapters answer such a path with 400
// instead, see HasStrayPercent), and every byte RFC 3986 does not allow raw in
// a path, such as a space, "\", "|", "{", "}", '"', "^", "<", ">", a control
// byte or a byte of UTF-8, as its escape, as fasthttp's normalizing writer did
// before. Under UnescapePath c.Path() is fully decoded, so it is escaped again
// segment by segment, and a "/" that came from "%2F" stays the separator the
// router took it for.
//
// The raw request line is deliberately not the source. fasthttp's own
// normalization of it decodes "%2F" into a separator, merges "//" and then
// resolves "..", so "/public/..%2Fadmin" and "//admin" reached a proxy
// upstream or a net/http handler as "/admin" although no middleware mounted
// on "/admin" had run for them. The routed path keeps them the distinct names
// the router matched.
//
// The query is the one the client sent, even after a handler read it through
// c.Query(): fasthttp would serialize parsed arguments again, "%20" as "+" and
// ";" as "%3B", and a signed URL would no longer verify. Only when a handler
// changed the arguments through QueryArgs() are they forwarded as fasthttp
// serializes them, since that is the change it made.
//
// The target may be the request line itself, a view of it rather than a
// copy, when that already spells the routed path, so read it before the
// request line is set to something else.
//
// The target always begins with a slash. A path override that dropped it, a
// rewrite of "/go/*" to "$1" say, would otherwise hand on
// "http://u:pw@evil.example/x", which a request line reads as an absolute URL
// and so as a host and a credential; rooted, it is the path
// "/http://u:pw@evil.example/x".
func Routed[App any](c Ctx[App]) string {
	return routedFor(c, c.Path(), "")
}

// routedFor is Routed for path, which is c.Path(), for a caller that has read it already, and for line, the request
// line, for one that has read that as well ("" for one that has not: the line is then read where it is needed).
func routedFor[App any](c Ctx[App], path, line string) string {
	if path == "" || path[0] != '/' {
		path = "/" + path
	}
	query := QueryOf(c.Request())
	if appconfig.Of(c.App()).UnescapePath {
		target := make([]byte, 0, len(path)+len(query)+9)
		target = utils.AppendPathSegmentsEscape(target, path)
		return utils.UnsafeString(appendQuery(target, query))
	}
	if !needsEscape(path) {
		if len(query) == 0 {
			return path
		}
		// Most often the target is the request line as it arrived, which
		// is then handed back rather than built again.
		if line == "" {
			line = c.OriginalURL()
		}
		if len(line) == len(path)+1+len(query) && line[len(path)] == '?' &&
			line[:len(path)] == path && line[len(path)+1:] == string(query) {
			return line
		}
	}
	target := make([]byte, 0, len(path)+len(query)+9)
	target = appendPathEscaped(target, path)
	return utils.UnsafeString(appendQuery(target, query))
}

// Serve runs handler, a net/http handler adapted by fasthttpadaptor, on a
// request line that spells the path the router matched (Routed) rather than
// the one that arrived, and puts the original back afterwards. The two differ
// for an escaped or non-canonical request, and net/http reads the raw one its
// own way: "/public/..%2Fadmin" decodes into a URL.Path that http.FileServer
// cleans to "/admin", although no middleware mounted on "/admin" has run. A
// routed path whose segments would not survive that reading, one with an
// empty segment or an escaped slash, is not handed on, nor is one that a
// handler passing the request on, such as httputil.ReverseProxy, would hand an
// upstream that reads it as another path: a backslash, or a segment a servlet
// container strips to a dot or an empty segment ("..;", "/;x/admin"). A path
// parameter on a named segment is handed on, since net/http reads it as part
// of the name; under UnescapePath, in the decoded path the handler reads (see
// parametersAsRouted). Unless UnescapePath makes the router decode every escape itself,
// a routed path that is not in the one spelling SingleSpelling accepts is not
// handed on either: the router keeps "/R&D" and "/R%26D", "/user@corp" and
// "/user%40corp", "/caf%C3%A9" and a raw "/café" apart, but the handler decodes
// each pair into one name. A target that holds no path (NoPath) has no spelling
// to refuse: "CONNECT [::1]:443" is routed as "/[::1]:443", whose raw brackets
// a path may not carry. A routed path holding a "%" that begins no escape
// (HasStrayPercent) is refused as net/http's own server refuses it, with a 400
// rather than a 404: Routed would write "/100%" as "/100%25", and the handler
// would read both as one name where the router keeps two. Serve returns NotFound
// or BadRequest, without running handler, for a routed path it does not hand on.
func Serve[App any](c Ctx[App], handler fasthttp.RequestHandler) Outcome {
	return serveWith(c, handler, func(original string, saved *fasthttp.URI) {
		if !c.Response().IsBodyStream() && !c.RequestCtx().Hijacked() {
			RestoreURI(c.RequestCtx(), original, saved)
		}
	}, HasStrayPercent)
}

// ServeNative is Serve for a fasthttp handler registered as a route handler. The original line is put back
// once it returned, unless the response is a body stream or hijacked, which can belong to a net/http handler
// that fasthttpadaptor runs on a goroutine of its own, and whose panic it logs with the line, or unless the handler
// timed out (fasthttp.TimeoutHandler, the timeout middleware), which leaves it running on the request. A "%" that
// begins no escape is handed on, as "%25": fasthttp decodes "/100%" and "/100%25" into one path for the handler, as
// it does without Fiber, so a second spelling is not what it gets (see HasStrayPercent).
func ServeNative[App any](c Ctx[App], handler fasthttp.RequestHandler, front TimeoutInFront) bool {
	return serveWith(c, handler, func(original string, saved *fasthttp.URI) {
		restoreNative(c, front.Answer, original, saved)
	}, nil) == Served
}

// serveWith runs handler on the routed request line and has putBack set the original and the saved URI back
// afterwards, which does not when the handler goes on reading the request: a net/http handler that streamed or
// hijacked the response, or, native, one that was given up on. malformed, when there is one, reports a routed path
// that handler's own server would have answered 400 for, which handler is not run for (unless UnescapePath, which
// decodes it).
func serveWith[App any](c Ctx[App], handler fasthttp.RequestHandler, putBack func(original string, saved *fasthttp.URI), malformed func(path string) bool) Outcome {
	// Read once: with Immutable every read of the path copies the string. The line is only a view of the request
	// line, since it is compared below and copied where it has to outlive the request line.
	req := c.Request()
	path, line := c.Path(), utils.UnsafeString(req.Header.RequestURI())
	unescape := appconfig.Of(c.App()).UnescapePath
	if !unescape && lineIsTarget(req, path, line) {
		// As most are, the line is the routed target and passes the checks below, which it is told without them.
		handler(c.RequestCtx())
		return Served
	}
	// A plain path holds no "%" at all, so the fast path above has nothing to ask. Under UnescapePath the router has
	// decoded every escape, and the path the handler is given is escaped again.
	if malformed != nil && !unescape && malformed(path) {
		return BadRequest
	}
	target := routedFor(c, path, line)
	if !SegmentsAsRouted(target, AllowParameters) || (!unescape && !SingleSpelling(path) && !NoPath(line, req.Header.IsConnect())) {
		return NotFound
	}
	// Under UnescapePath the target spells a ";" as "%3B", a name to SegmentsAsRouted, which the handler decodes again.
	if unescape && !parametersAsRouted(path) {
		return NotFound
	}
	if target == line {
		// the request line already spells the routed path
		handler(c.RequestCtx())
		return Served
	}
	original, saved := utils.CopyString(line), SaveURI(c.RequestCtx())
	SetTarget(c, target)
	// Buffered, the handler has returned, or panicked, in which case
	// fasthttpadaptor re-panics here and the recover middleware or error
	// handler that catches it still has to see the original line. Streaming
	// or hijacked, the handler is still running on the request, and
	// fasthttpadaptor reads the line when it logs the panic of one that
	// streams, so the line is left as the handler read it.
	defer putBack(original, saved)
	handler(c.RequestCtx())
	return Served
}

// NoPath reports whether line, the request target as it arrived, holds no path: the asterisk form of OPTIONS ("*")
// and, when connect is set, the authority form of CONNECT ("example.com:443", "[::1]:443"). fasthttp and the router
// read the same path for such a target, so there is nothing to guard and no spelling to refuse: a fasthttp route
// handler is given the target as sent, a net/http handler the path the router rooted it as. Any other CONNECT target,
// such as "über" or "a[1]", is a path like any other.
func NoPath(line string, connect bool) bool {
	return line == "*" || (connect && isAuthority(line))
}

// isAuthority reports whether target is host[:port] (RFC 9112 Section 3.2.3): a name of bytes a path spells one way,
// or an IPv6 literal, the only authority whose brackets a path may not carry raw.
func isAuthority(target string) bool {
	if target == "" {
		return false
	}
	if target[0] == '[' {
		literal, rest, ok := strings.Cut(target[1:], "]")
		if _, isAddr := ipv6host.Parse(literal); !ok || !isAddr {
			return false
		}
		return rest == "" || (rest[0] == ':' && strings.Trim(rest[1:], "0123456789") == "")
	}
	for i := 0; i < len(target); i++ {
		if c := target[i]; !pathPlain[c] || c == '@' {
			return false
		}
	}
	return true
}

// restoreNative puts original and saved back as the request line and the URI of a request whose fasthttp handler
// returned, unless a timeout answered for the request and left the handler running on it. inFront is the answer of a
// timeout.New in front, or nil.
func restoreNative[App any](c Ctx[App], inFront *TimeoutAnswer, original string, saved *fasthttp.URI) {
	// IsAbandoned goes first, as in the limiter: its atomic load orders the read of the timeout response
	// after the write of a timeout.New that gave up on the request on another goroutine.
	if c.IsAbandoned() {
		return
	}
	// timeout.New writes the timeout response on another goroutine while it holds this mutex, so the read and
	// the write of the line below are ordered with its answer by the lock. A lock it holds means it is
	// answering for the request now.
	if inFront != nil {
		if !inFront.Mu.TryLock() {
			return
		}
		defer inFront.Mu.Unlock()
	}
	// fasthttp.TimeoutHandler answers on this goroutine, so there is nothing to order with.
	rctx := c.RequestCtx()
	if rctx.LastTimeoutErrorResponse() != nil {
		return
	}
	// A streamed or hijacked response can belong to a net/http handler that fasthttpadaptor.NewFastHTTPHandler
	// runs on a goroutine of its own, as it is common to register one: it goes on reading the request line, which
	// its URL and RequestURI alias. The line is left as the handler read it, as Serve leaves it.
	if c.Response().IsBodyStream() || rctx.Hijacked() {
		return
	}
	RestoreURI(rctx, original, saved)
}

// SetTarget sets target, the routed request target, as c's request line.
// A target that is the line as it arrived is left alone, which spares a second
// parse of it. Otherwise the host fasthttp parsed is kept: a target that is a
// path makes fasthttp take the host from the Host header again, while an
// absolute-form request line names its own, which RFC 9112 Section 3.2.2 says
// the server uses and which c.Hostname() reported. Kept, the adapted handler
// sees in r.Host the host Fiber saw. What was read of the old line and its URI
// keeps its bytes.
func SetTarget[App any](c Ctx[App], target string) {
	if target == c.OriginalURL() {
		return
	}
	req := c.Request()
	var buf [64]byte
	host := append(buf[:0], req.URI().Host()...)
	fieldname.Detach(&req.Header)
	*req.URI() = fasthttp.URI{}
	req.SetRequestURI(target)
	req.URI().SetHostBytes(host)
}

// ReadAsOriginForm reads target, the request target of fctx's request when it begins with "//", as the path it is:
// RFC 9112 Section 3.2.1 makes a target that begins with "/" origin-form, whose host is the Host header, and
// only an absolute-form target (it begins with a scheme) carries its own. fasthttp's parser takes
// the authority out of such a target when it holds "://" anywhere, query and fragment included, or
// when the request has no Host header, and then c.Host() is the first path segment and c.Path()
// lacks it. The cause is in that parser, which this module cannot change. DefaultCtx.Reset calls this for
// the request line as it arrived, RestoreTarget for one a net/http middleware handed on.
//
// What fasthttp parsed is looked at, not predicted from the Host header (see ParsesAsPath): a request built
// before its Host header was set, as adaptor.FiberApp builds one, was parsed without it, and the authority
// was taken out of a "//" target that holds no "://" as well. A URI that is not what fasthttp makes of the target
// holds what a handler changed in it since, for an app that the request is handed on to, and is left alone.
func ReadAsOriginForm(fctx *fasthttp.RequestCtx, target []byte) {
	req := &fctx.Request
	host := req.Header.Host()
	uri := req.URI()
	path, query, hash := target, []byte(nil), []byte(nil)
	if i := bytes.IndexByte(path, '#'); i >= 0 {
		path, hash = path[:i], path[i+1:]
	}
	if i := bytes.IndexByte(path, '?'); i >= 0 {
		path, query = path[:i], path[i+1:]
	}
	var buf [64]byte
	host = append(buf[:0], host...)
	// Origin-form with the Host header, as fasthttp reads any other path; the target follows. Parsed apart:
	// URI.Parse resets its receiver before it validates the host, so a Host header it rejects would leave uri
	// empty and the request would be routed as "/". Such a header names no host: the request has none, as
	// without the header, and the first segment of its path is not taken for one (fasthttp answers 400 to a
	// plain target with that header, and cannot reject the request here, where it took the host from the path).
	scratch := fasthttp.AcquireURI()
	defer fasthttp.ReleaseURI(scratch)
	hostErr := scratch.Parse(host, []byte{'/'})
	if bytes.Equal(uri.PathOriginal(), path) {
		// Since 1.82 fasthttp parses the path of a target whose Host header it rejects, and keeps that header
		// as the host.
		if hostErr != nil {
			uri.SetHost("")
		}
		return
	}
	if !isParsedFrom(uri, host, target) && !isParsedFrom(uri, nil, target) {
		return
	}
	if hostErr != nil {
		if err := scratch.Parse(nil, []byte{'/'}); err != nil {
			return
		}
	}
	disableNormalizing := uri.DisablePathNormalizing
	scratch.CopyTo(uri)
	uri.DisablePathNormalizing = disableNormalizing
	if fctx.IsTLS() {
		uri.SetScheme("https")
	}
	uri.SetHashBytes(hash)
	uri.SetQueryStringBytes(query)
	uri.SetPathBytes(path)
}

// isParsedFrom reports whether uri has the path that fasthttp reads from target with the Host header host.
func isParsedFrom(uri *fasthttp.URI, host, target []byte) bool {
	parsed := fasthttp.AcquireURI()
	defer fasthttp.ReleaseURI(parsed)
	// What it makes of a target it rejects is compared as well.
	_ = parsed.Parse(host, target) //nolint:errcheck // see above
	return bytes.Equal(uri.PathOriginal(), parsed.PathOriginal())
}

// SaveURI returns a pooled copy of the URI of fctx's request, with what handlers changed in it, for RestoreURI.
func SaveURI(fctx *fasthttp.RequestCtx) *fasthttp.URI {
	saved := fasthttp.AcquireURI()
	fctx.Request.URI().CopyTo(saved)
	return saved
}

// RestoreURI sets original and saved back as fctx's request line and URI, and releases saved. Parsed from the line
// again, the URI would lose what a handler set through QueryArgs() and the origin-form reading of a "//" target.
func RestoreURI(fctx *fasthttp.RequestCtx, original string, saved *fasthttp.URI) {
	fctx.Request.SetRequestURI(original)
	fctx.Request.SetURI(saved)
	fasthttp.ReleaseURI(saved)
}

// RestoreTarget sets original, a request line, as fctx's request target. fasthttp parses it
// again, and takes the authority out of a "//" target again, so the origin-form reading Reset gave it is applied
// again. The Host header has to be back in place by then. What was read of the URI keeps its bytes.
func RestoreTarget(fctx *fasthttp.RequestCtx, original string) {
	*fctx.Request.URI() = fasthttp.URI{}
	fctx.Request.SetRequestURI(original)
	if len(original) > 1 && original[0] == '/' && original[1] == '/' {
		ReadAsOriginForm(fctx, utils.UnsafeBytes(original))
	}
}

// appendQuery appends query to dst behind a "?", or nothing for an empty one.
func appendQuery(dst, query []byte) []byte {
	if len(query) == 0 {
		return dst
	}
	return append(append(dst, '?'), query...)
}

// SegmentsAsRouted reports whether a reader that decodes target's path and
// cleans it still sees the segments the router matched. It is false when the
// path holds an empty segment, an escaped slash or a forged escape (see
// HasForgedEscape): net/http's URL.Path reads "%2F" as a separator and a
// forged "%2e%2e" as "..", and its handlers clean "//" and ".." away, so
// "/public/..%2Fadmin", "//admin" and "/public/%2e%2e/admin" would be served
// as "/admin" by a handler no middleware mounted on "/admin" guarded. A
// proxied upstream that decodes "%2F" or merges "//" before it matches routes
// reads a target the same way, so the proxy handlers refuse one for which
// this is false, as the net/http handler adapters do.
//
// It is false as well for a backslash, raw or escaped as "%5C", which WHATWG
// URL parsers and IIS read as a separator, and for a path parameter, a ";" in
// any segment. Servlet containers such as Tomcat and Jetty strip the
// parameters from every segment before they match routes, so "/admin;x/secret"
// and "/admin;/secret" are "/admin/secret" there, "/;/admin/secret" is
// "//admin/secret" and so "/admin/secret" once the empty segment is merged,
// and "/public/..;/admin" is "/admin".
//
// allow lets some of this through. A "." or ".." segment that carries
// parameters, such as "..;x", is refused whatever it says, behind a raw slash
// or, with AllowSlashes, behind an escaped one: a reader that strips the
// parameters resolves it as a dot segment, and none has a use for it as a
// name. A segment made of parameters alone, such as ";x", is an empty segment
// once they are stripped, and is refused as one unless AllowSlashes is set
// too; as the last segment it spells the trailing slash and passes.
func SegmentsAsRouted(target string, allow Allowance) bool {
	path := pathOf(target)
	slashes := allow&AllowSlashes != 0
	segment := 0
	for i := 0; i < len(path); i++ {
		switch path[i] {
		case '/':
			// An empty segment follows, or ends here: one that began with ";"
			// is empty once its parameters are stripped.
			if !slashes && ((i+1 < len(path) && path[i+1] == '/') || (segment < i && path[segment] == ';')) {
				return false
			}
			segment = i + 1
		case '\\':
			return false
		case ';':
			if allow&AllowParameters == 0 {
				return false
			}
			if name := path[segment:i]; name == "." || name == ".." {
				return false
			}
		case '%':
			if i+2 < len(path) && isHexDigit(path[i+1]) && isHexDigit(path[i+2]) {
				v := unhex(path[i+1])<<4 | unhex(path[i+2])
				if (v == '/' && !slashes) || v == '\\' || isUnreserved(v) {
					return false
				}
				i += 2
				if v == '/' {
					// Let through for a reader that keeps it as sent, but a
					// dot segment behind it is judged as one behind a raw slash.
					segment = i + 1
				}
			}
		}
	}
	return true
}

// parametersAsRouted is SegmentsAsRouted's AllowParameters check on the decoded path an UnescapePath router matched:
// no "." or ".." segment with parameters ("..;x") and no segment of parameters alone before another ("/;x/admin").
func parametersAsRouted(path string) bool {
	for {
		i := strings.IndexByte(path, ';')
		if i < 0 {
			return true
		}
		// what the segment holds before its parameters, and whether another segment follows it
		name := path[strings.LastIndexByte(path[:i], '/')+1 : i]
		_, rest, more := strings.Cut(path[i:], "/")
		if name == "." || name == ".." || (name == "" && more) {
			return false
		}
		path = rest
	}
}

// HasDotSegmentParameters reports whether the path of target, as it goes on the wire, holds a "." or ".." segment that
// carries parameters, such as "..;x", ".;" or "%2e%2e;x". A servlet container such as Tomcat strips the parameters
// from every segment before it resolves dot segments, so it resolves such a segment, which the router and RFC 3986
// read as a name: "/public/..;/admin", matched by a route on "/public", is "/admin" there. A dot may be escaped, for
// a reader that decodes it, and a segment begins after a slash or a backslash, raw or escaped, for one that reads
// those as separators. Only a raw ";" begins parameters: such a reader decodes "%3B" into the name. No name needs the
// spelling, so the proxy refuses it in any address it is given, as SegmentsAsRouted does in a routed path whatever
// the policy.
//
// Only the segment before a ";" decides, so the path is not read through: the target is searched for ";", which a
// path without one, nearly every path, answers at once, and each one found looks back over its own segment.
func HasDotSegmentParameters(target string) bool {
	semicolon := strings.IndexByte(target, ';')
	if semicolon < 0 {
		return false
	}
	path := pathOf(target)
	for semicolon < len(path) {
		if endsInDotSegment(path, semicolon) {
			return true
		}
		next := strings.IndexByte(path[semicolon+1:], ';')
		if next < 0 {
			break
		}
		semicolon += next + 1
	}
	return false
}

// endsInDotSegment reports whether the segment of path that ends at end, the index of a ";", is named "." or "..":
// whether the bytes before end are one or two dots, raw or escaped, and then the start of path or a separator.
func endsInDotSegment(path string, end int) bool {
	dots := 0
	for end > 0 {
		c, escaped := byteBefore(path, end)
		end--
		if escaped {
			end -= 2
		}
		switch c {
		case '.':
			dots++
			if dots > 2 {
				return false
			}
		case '/', '\\':
			return dots > 0
		default:
			return false
		}
	}
	return dots > 0
}

// byteBefore returns the byte that path[:end] ends in, and whether an escape such as "%2e", three bytes long, spells
// it. A "%" that does not begin an escape stands for itself, as it does when path is read from its start, and a "%"
// always starts a spelling of its own, so this is the one spelling that ends at end.
func byteBefore(path string, end int) (byte, bool) {
	if end >= 3 && path[end-3] == '%' && isHexDigit(path[end-2]) && isHexDigit(path[end-1]) {
		return unhex(path[end-2])<<4 | unhex(path[end-1]), true
	}
	return path[end-1], false
}

// HasDotSegmentAfterEmptySegment reports whether the path of target, as it goes on the wire, holds a ".." segment
// anywhere after an empty segment or one of parameters alone, such as "//.." or "/;x/..". A servlet container such as
// Tomcat strips the parameters, merges the empty segment away and only then resolves dot segments, so the ".." climbs
// one segment further there than for the router and RFC 3986, which resolve it against the empty segment:
// "/public//../admin" and "/public/;x/../admin", matched by a route on "/public" as "/public/admin", are "/admin"
// there. A dot may be escaped and only a raw ";" begins parameters, as HasDotSegmentParameters reads them, but only a
// raw slash ends a segment: such a container refuses "%2F" and a backslash by default, and one that reads them as
// separators climbs on them with no empty segment at all ("/public/..%2Fadmin"). The empty segment before a leading
// slash is the root, not one of these. No name needs the spelling either, so the proxy refuses it in any address it
// is given. A routed path holds no ".." segment: the router resolved it.
func HasDotSegmentAfterEmptySegment(target string) bool {
	path := pathOf(target)
	empty := false     // an empty segment, or one of parameters alone, came before
	root := true       // in the segment before the first separator, the root when it is empty
	name, dots := 0, 0 // the bytes of the segment's name, raw or escaped, and how many of them are dots
	parameters := false
	for i := 0; i <= len(path); i++ {
		// The end of path ends the last segment as a separator does.
		c, raw := byte('/'), true
		if i < len(path) {
			c = path[i]
			if c == '%' && i+2 < len(path) && isHexDigit(path[i+1]) && isHexDigit(path[i+2]) {
				c, raw = unhex(path[i+1])<<4|unhex(path[i+2]), false
				i += 2
			}
		}
		switch {
		case c == '/' && raw:
			if name == 2 && dots == 2 && empty {
				return true
			}
			if name == 0 && (parameters || !root) {
				empty = true
			}
			root, name, dots, parameters = false, 0, 0, false
		case parameters:
			// the rest of the segment is its parameters
		case c == ';' && raw:
			parameters = true
		default:
			name++
			if c == '.' {
				dots++
			}
		}
	}
	return false
}

// SingleSpelling reports whether path, the path the router matched, is the one spelling of the
// path net/http decodes it to that a middleware registration can name. The router keeps "/R&D"
// and "/R%26D", "/user@corp" and "/user%40corp", "/caf%C3%A9" and a raw "/café" apart, so a
// middleware mounted on one of them does not run for the others, but net/http decodes them all
// into one URL.Path and serves the same directory for each. The spelling is the one a path
// has on the wire when its sub-delimiters, ":" and "@" are raw, an unreserved character is
// decoded (the router does that) and every other byte, a space or a byte of UTF-8 say,
// is an escape with uppercase hex digits. A "%" that begins no escape is not judged here: a net/http
// handler is answered 400 for one before this is asked (see HasStrayPercent), and a fasthttp
// route handler reads one as it always did, since fasthttp decodes both spellings into one path.
// Under UnescapePath the router decodes every escape itself, so the middleware sees one path and
// the caller skips this.
func SingleSpelling(path string) bool {
	for i := 0; i < len(path); i++ {
		c := path[i]
		if c == '%' {
			if i+2 >= len(path) || !isHexDigit(path[i+1]) || !isHexDigit(path[i+2]) {
				continue
			}
			v := unhex(path[i+1])<<4 | unhex(path[i+2])
			if isHexLower(path[i+1]) || isHexLower(path[i+2]) || (pathRaw[v] && v != '/') {
				return false
			}
			i += 2
			continue
		}
		if !pathRaw[c] {
			return false
		}
	}
	return true
}

func isHexLower(b byte) bool { return b >= 'a' && b <= 'f' }

// RoutedAsMatched is Routed for a reader that takes the target as written, as a proxy upstream does. ok is false when
// Routed would escape a raw byte or a stray "%", whose escaped spelling the router keeps apart as another path.
func RoutedAsMatched[App any](c Ctx[App]) (string, bool) {
	path := c.Path()
	if !appconfig.Of(c.App()).UnescapePath && needsEscape(path) {
		return "", false
	}
	return routedFor(c, path, ""), true
}

// HasForgedEscape reports whether target's path holds an escape of an
// unreserved character (RFC 3986 Section 2.3: a letter, a digit, "-", ".",
// "_" or "~"). The router decodes every such escape when it normalizes a
// path, so one still in c.Path() was forged by a stray "%" lining up with the
// escape after it: "/%%32e" reaches the router as "/%2e". A reader that
// decodes the path once more then sees a character the router never matched,
// "%2e%2e" becoming a ".." segment or "%70rivate" becoming "private". Under
// UnescapePath the routed path is escaped again segment by segment, which
// never escapes an unreserved character, so nothing is reported there.
func HasForgedEscape(target string) bool {
	path := pathOf(target)
	for {
		i := strings.IndexByte(path, '%')
		if i < 0 || i+2 >= len(path) {
			return false
		}
		if isHexDigit(path[i+1]) && isHexDigit(path[i+2]) {
			if isUnreserved(unhex(path[i+1])<<4 | unhex(path[i+2])) {
				return true
			}
			path = path[i+3:]
			continue
		}
		path = path[i+1:]
	}
}

// HasStrayPercent reports whether path, which holds no query, holds a "%" that begins no escape: one that is not
// followed by two hex digits. net/http's server answers 400 Bad Request for a request line whose path holds one,
// since url.ParseRequestURI refuses it, so a net/http handler never reads "/100%" and "/100%25" as one name. The
// router keeps the two apart, a middleware mounted on one of them does not run for the other, and Routed would hand
// a handler the first as the second, so a handler that serves names, http.FileServer say, would be reached around
// that middleware. The net/http adapters therefore answer 400, as net/http's server does, instead.
func HasStrayPercent(path string) bool {
	for i := strings.IndexByte(path, '%'); i >= 0; {
		if i+2 >= len(path) || !isHexDigit(path[i+1]) || !isHexDigit(path[i+2]) {
			return true
		}
		next := strings.IndexByte(path[i+3:], '%')
		if next < 0 {
			return false
		}
		i += 3 + next
	}
	return false
}

// StrayPercent reports whether the routed path of c, c.Path(), holds a "%" that begins no escape (HasStrayPercent).
// It does not under UnescapePath: the router has decoded every escape then, "/100%" and "/100%25" are one path to a
// middleware as to a handler, which is given it escaped again, and there is no second spelling to keep out.
func StrayPercent[App any](c Ctx[App]) bool {
	return !appconfig.Of(c.App()).UnescapePath && HasStrayPercent(c.Path())
}

// SurvivesNormalization reports whether fasthttp's path normalization would
// leave target's path naming what it names. Normalization merges every empty
// segment, decodes every escape and writes the path again with only some bytes
// escaped, so "//" and an escape that does not come back (see escapeSurvives)
// leave a normalizing client as a path the router never matched:
// "/public/..%2Fadmin" as "/admin" and "/..%3B/" as "/..;/". Any other escape,
// such as the "%C3%A9" Routed writes for "é", comes out as it went in, up to
// the case of its hex digits. The client also escapes a raw "!", "'", "(", ")"
// or "*", which changes the spelling but cannot add a separator.
func SurvivesNormalization(target string) bool {
	path := pathOf(target)
	if strings.Contains(path, "//") {
		return false
	}
	for {
		i := strings.IndexByte(path, '%')
		if i < 0 {
			return true
		}
		if i+2 >= len(path) || !isHexDigit(path[i+1]) || !isHexDigit(path[i+2]) ||
			!escapeSurvives(unhex(path[i+1])<<4|unhex(path[i+2])) {
			return false
		}
		path = path[i+3:]
	}
}

// escapeSurvives reports whether an escape of b comes out of fasthttp's path
// normalization as it went in. Normalization decodes it and then escapes only
// the bytes net/url escapes in a path, so b must not be an unreserved
// character or one of "$&+,/:;=@", which are written raw. Nor may it be a
// backslash, which normalization on Windows reads as a separator when it
// resolves dot segments.
func escapeSurvives(b byte) bool {
	return !isUnreserved(b) && strings.IndexByte("$&+,/:;=@\\", b) < 0
}

// ParsesAsPath reports whether fasthttp reads target as a path when it is set
// as the request line of a request whose Host header is host. It is false for
// a target without a leading slash, which a request line reads as an absolute
// URL or an authority, for one that begins with "//" and holds "://", and for
// one that begins with "//" on a request without a Host header: fasthttp then
// reads the target as "[scheme:]//authority/path" and takes the request's
// host, and a Basic credential, from the authority, over the ones the
// application set. The router never sees such a target as an authority, and
// it need not have arrived as one: ".." resolution builds
// "//u:pw@evil.example/a://b" out of "//u:pw@evil.example/a:/x/..//b", and
// under UnescapePath a decoded "%3A%2F%2F" spells the "://".
func ParsesAsPath(target string, host []byte) bool {
	if target == "" || target[0] != '/' {
		return false
	}
	if !strings.HasPrefix(target, "//") {
		return true
	}
	return len(host) != 0 && !strings.Contains(target, "://")
}

// pathOf returns target without its query.
func pathOf(target string) string {
	path, _, _ := strings.Cut(target, "?")
	return path
}

// QueryOf returns the query of req's request target without its "?": the one
// the client sent, unless a handler changed the arguments through QueryArgs(),
// in which case it is the changed arguments as fasthttp serializes them. A
// handler that only read them left them parsed, and their serialization then
// differs from what was sent in spelling alone, which parsing what was sent
// and serializing that tells apart. Unlike Request.RequestURI, URI.RequestURI
// leaves the request itself alone. The proxy forwards this query, and the
// redirect middleware carries it on.
func QueryOf(req *fasthttp.Request) []byte {
	uri := req.URI()
	sent := uri.QueryString()
	// A URI that holds no query and no arguments has none in its request URI either, which the rest finds out by
	// writing all of it. DisablePathNormalizing is left to it: the path is spelled as set then, a "?" in it included.
	if len(sent) == 0 && !uri.DisablePathNormalizing && uri.QueryArgs().Len() == 0 {
		return nil
	}
	var current []byte
	requestURI := uri.RequestURI()
	if _, query, ok := bytes.Cut(requestURI, []byte{'?'}); ok {
		current = query
	}
	if bytes.Equal(current, sent) {
		return sent
	}
	args := fasthttp.AcquireArgs()
	defer fasthttp.ReleaseArgs(args)
	args.ParseBytes(sent)
	if bytes.Equal(args.QueryString(), current) {
		return sent
	}
	return current
}

// WithRequestQuery carries the request's query onto the composed location.
// Appending "?" gave a target with its own query a second one, folding the
// request's into the last value; with a fragment it landed after the "#".
func WithRequestQuery(location, query string) string {
	if query == "" {
		return location
	}
	query = escapeQuery(query)

	fragment := ""
	if i := strings.IndexByte(location, '#'); i >= 0 {
		location, fragment = location[:i], location[i:]
	}

	separator := "?"
	if strings.IndexByte(location, '?') >= 0 {
		separator = "&"
	}
	return location + separator + query + fragment
}

// queryChars are the bytes a query holds as they are (RFC 3986 Section 3.4): the unreserved ones, the
// sub-delimiters, ":", "@", "/" and "?". A "%" is one only where it starts an escape, see escapeQuery.
var queryChars = simd.NewByteSet(func(c byte) bool {
	return isUnreserved(c) || strings.IndexByte("!$&'()*+,;=:@/?", c) >= 0
})

// escapeQuery percent-encodes the bytes of a query, as the request sent it, that no query of a URI holds,
// so that the Location stays a URI reference (RFC 9110 Section 10.2.2): a "%" that starts no escape, as in
// "100%" or "%zz", and every byte queryChars leaves out, such as "|", "\", "{" or "[". Every other byte
// stays as received, an escape and a delimiter such as ";" or "=" included, so a valid query goes on byte for
// byte; an escape added decodes to the byte it stands for. It returns query itself when nothing needs
// encoding.
func escapeQuery(query string) string {
	i := queryEscapeIndex(query, 0)
	if i < 0 {
		return query
	}

	const upperHex = "0123456789ABCDEF"
	// Room for a few escapes; a query that needs more grows once.
	escaped := make([]byte, 0, len(query)+16)
	start := 0
	for i >= 0 {
		c := query[i]
		escaped = append(escaped, query[start:i]...)
		escaped = append(escaped, '%', upperHex[c>>4], upperHex[c&0x0F])
		start = i + 1
		i = queryEscapeIndex(query, start)
	}
	escaped = append(escaped, query[start:]...)
	return utils.UnsafeString(escaped)
}

// queryEscapeIndex returns the index of the first byte of query, from i on, that escapeQuery encodes, or -1.
func queryEscapeIndex(query string, i int) int {
	for i < len(query) {
		if query[i] != '%' {
			// Bytes to encode often come in a row, as in a non-ASCII word. They need no scan.
			if !queryChars.Contains(query[i]) {
				return i
			}
			n := utils.IndexNotIn(query[i:], queryChars)
			if n < 0 {
				return -1
			}
			i += n
		}
		if query[i] != '%' || i+2 >= len(query) || !isHexDigit(query[i+1]) || !isHexDigit(query[i+2]) {
			return i
		}
		i += len("%XX")
	}
	return -1
}

// pathRaw marks the bytes a path may carry unescaped (RFC 3986 Section 3.3):
// the unreserved characters, the sub-delims, ":", "@" and the "/" between
// segments. A "%" is handled apart, since it is raw only where it begins an
// escape.
var pathRaw = func() [256]bool {
	var t [256]bool
	for c := range 256 {
		t[c] = isUnreserved(byte(c)) || strings.IndexByte("!$&'()*+,;=:@/", byte(c)) >= 0
	}
	return t
}()

// pathPlain marks the bytes pathRaw lets through but ";", which begins a path parameter and so a check of its own,
// and "/", which is judged with the byte that follows it.
var pathPlain = func() [256]bool {
	t := pathRaw
	t[';'] = false
	t['/'] = false
	return t
}()

// plainPath reports whether path is rooted and made of bytes that need no escape, none of them "%", "\" or ";", with
// no empty segment but a last one. For such a path needsEscape is false, and SegmentsAsRouted (with AllowParameters)
// and SingleSpelling let it through, so the checks Serve makes of a routed path have nothing to find in it.
func plainPath(path string) bool {
	if path == "" || path[0] != '/' {
		return false
	}
	for i := 1; i < len(path); i++ {
		if c := path[i]; !pathPlain[c] && (c != '/' || path[i-1] == '/') {
			return false
		}
	}
	return true
}

// lineIsTarget reports whether line, the request line of req, is the target routedFor makes of path, which is c.Path(),
// and the checks of Serve let through, found out in one scan of path rather than the several they make: path is
// plain, and line is that path, or that path, a "?" and the query QueryOf finds, which is not empty. It says nothing
// under UnescapePath, which respells the path, and the caller does not ask then.
func lineIsTarget(req *fasthttp.Request, path, line string) bool {
	rest, ok := strings.CutPrefix(line, path)
	if !ok || !plainPath(path) {
		return false
	}
	query := QueryOf(req)
	if rest == "" {
		return len(query) == 0
	}
	return len(query) != 0 && rest[0] == '?' && rest[1:] == string(query)
}

// needsEscape reports whether appendPathEscaped would change path.
func needsEscape(path string) bool {
	for i := 0; i < len(path); i++ {
		if path[i] == '%' && i+2 < len(path) && isHexDigit(path[i+1]) && isHexDigit(path[i+2]) {
			i += 2 // kept as it is
			continue
		}
		if !pathRaw[path[i]] {
			return true
		}
	}
	return false
}

// appendPathEscaped appends path to dst with every escape kept as it is, every
// "%" that begins no escape written as "%25" and every other byte a path may
// not carry raw written as its escape, with uppercase hex digits.
func appendPathEscaped(dst []byte, path string) []byte {
	const upperhex = "0123456789ABCDEF"
	for i := 0; i < len(path); {
		j := i
		for j < len(path) && pathRaw[path[j]] {
			j++
		}
		dst = append(dst, path[i:j]...)
		if j == len(path) {
			break
		}
		if c := path[j]; c == '%' && j+2 < len(path) && isHexDigit(path[j+1]) && isHexDigit(path[j+2]) {
			dst = append(dst, path[j:j+3]...)
			i = j + 3
			continue
		}
		dst = append(dst, '%', upperhex[path[j]>>4], upperhex[path[j]&0x0F])
		i = j + 1
	}
	return dst
}

func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

// unhex returns the value of the hex digit b.
func unhex(b byte) byte {
	switch {
	case b >= 'a':
		return b - 'a' + 10
	case b >= 'A':
		return b - 'A' + 10
	default:
		return b - '0'
	}
}

// isUnreserved reports whether b is an unreserved character (RFC 3986
// Section 2.3), one an escape never needs to spell.
func isUnreserved(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') ||
		b == '-' || b == '.' || b == '_' || b == '~'
}
