// ⚡️ Fiber is an Express inspired web framework written in Go with ☕️
// 🤖 GitHub Repository: https://github.com/gofiber/fiber
// 📌 API Documentation: https://docs.gofiber.io

package fiber

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"maps"
	"math"
	"mime/multipart"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3/internal/cookielayer"
	"github.com/gofiber/fiber/v3/internal/errorreplay"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/internal/underway"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

const (
	schemeHTTP  = "http"
	schemeHTTPS = "https"
)

const (
	// maxParams defines the maximum number of parameters per route.
	maxParams         = 30
	maxDetectionPaths = 3
)

var (
	_                  io.Writer       = (*DefaultCtx)(nil) // Compile-time check
	_                  context.Context = (*DefaultCtx)(nil) // Compile-time check
	emptyRouteHandlers [0]Handler
	emptyRouteParams   [0]string
)

// userContextKey is the key a context.Context is stored under in the user values of *fasthttp.RequestCtx. Its type is
// shared with the adaptor middleware, which stores the values of a net/http request's context under it.
var userContextKey = requesthold.UserContextKey{}

// DefaultCtx is the default implementation of the Ctx interface
// generation tool `go install github.com/vburenin/ifacemaker@f30b6f9bdbed4b5c4804ec9ba4a04a999525c202`
// https://github.com/vburenin/ifacemaker/blob/f30b6f9bdbed4b5c4804ec9ba4a04a999525c202/ifacemaker.go#L14-L31
//
//go:generate ifacemaker --file ctx.go --file req.go --file res.go --struct DefaultCtx --iface Ctx --pkg fiber --promoted --output ctx_interface_gen.go --not-exported true --iface-comment "Ctx represents the Context which hold the HTTP request and response.\nIt has methods for the request query string, parameters, body, HTTP headers and so on."
type DefaultCtx struct {
	handlerCtx             CustomCtx                    // Active custom context implementation, if any
	DefaultReq                                          // Default request api
	DefaultRes                                          // Default response api
	app                    *App                         // Reference to *App
	route                  *Route                       // Reference to *Route
	fasthttp               *fasthttp.RequestCtx         // Reference to *fasthttp.RequestCtx
	bind                   *Bind                        // Default bind reference
	redirect               *Redirect                    // Default redirect reference
	reclaim                atomic.Pointer[reclaimLatch] // Coordinates safe pool reclamation of an abandoned ctx; nil on the hot path
	timeouts               *wiretarget.TimeoutWatch     // Tells of a timeout behind a handler; nil in a process without any
	watched                *watchState                  // What the request keeps for the watcher of its app; nil without one
	viewBindMap            Map                          // Default view map to bind template engine
	resume                 *chainPosition               // Handler that Next goes on behind after its RestartRouting; nil for the one of route
	underway               underway.Notes               // What middlewares that run noted, to know it after a RestartRouting
	values                 [maxParams]string            // Route parameter values
	baseURI                string                       // HTTP base uri
	pathOriginal           string                       // Original HTTP path
	flashMessages          redirectionMsgs              // Flash messages
	path                   []byte                       // HTTP path with the modifications by the configuration
	detectionPath          []byte                       // Route detection path
	pathSpare              []byte                       // Buffer the first Path override of a request writes to
	pathPrint              uint64                       // Fingerprint of the detection path; 0 until the route scan hashes it
	indexRoute             int                          // Index of the current route
	indexHandler           int                          // Index of the current handler
	firstMatchIndex        int                          // Pre-resolved endpoint index from the SkipUnmatchedRoutes lookahead; -1 when unused
	methodInt              int                          // HTTP method INT equivalent
	treePathHash           uint32                       // Hash of the path for the search in the tree
	pathSlashes            int32                        // Number of '/' in the detection path, used to quick-reject routes
	isAbandoned            atomic.Bool                  // If true, ctx won't be pooled until ForceRelease is called
	isReleased             atomic.Bool                  // The request handler is done with an abandoned ctx, so the server sends the response
	isEnding               atomic.Bool                  // End writes the response
	isIPAsked              atomic.Bool                  // DefaultReq.IP was called for this request
	isBodyStreamed         atomic.Bool                  // The body came as a stream, and nobody has asked for it since
	bodyMutex              sync.Mutex                   // Held while a body that came as a stream is read, see DefaultReq.streamedBody
	hadBodyStream          bool                         // The request came with its body as a stream
	isMatched              bool                         // Non use route matched
	shouldSkipNonUseRoutes bool                         // Skip non-use routes while iterating middleware
	isUserContextSet       bool                         // User context was stored in fasthttp user values
	pathNeedsNorm          bool                         // pathOriginal holds an escape or a dot segment; set wherever pathOriginal is
	sentHead               bool                         // The client sent HEAD and a Method override took it off the request
	sentConnect            bool                         // The client sent CONNECT, whatever a Method override made of it
	pathSwapped            bool                         // A Path override took pathSpare in this request
	isNextDone             bool                         // Next has returned, so the handler that runs may not be one of route
	isNextOK               bool                         // Next has returned without an error, or found no route
	isChainOver            bool                         // An ErrorHandler runs, for which Next finds no handler
	errorHandlerRuns       uint8                        // The ErrorHandler that runs, and the runs its restarts have led to
	refusedRestarts        uint8                        // Restarts of a request the server refused, see maxRefusedRestarts
	cookieLayers           int                          // The encryptcookie instances of another app in front of this one
}

// TLSHandler hosts the callback hooks Fiber invokes while negotiating TLS
// connections, including optional client certificate lookups.
//
// It records the ClientHelloInfo of every connection, keyed by the connection,
// and releases it when the server reports the connection closed.
type TLSHandler struct {
	connless         atomic.Pointer[tls.ClientHelloInfo]
	clientHelloInfos sync.Map // underlying net.Conn -> *tls.ClientHelloInfo
	serverConns      sync.Map // server-visible net.Conn -> underlying net.Conn
}

// GetClientInfo Callback function to set ClientHelloInfo
// Must comply with the method structure of https://cs.opensource.google/go/go/+/refs/tags/go1.20:src/crypto/tls/common.go;l=554-563
// Since we overlay the method of the TLS config in the listener method
func (t *TLSHandler) GetClientInfo(info *tls.ClientHelloInfo) (*tls.Certificate, error) {
	switch {
	case info == nil:
	case info.Conn != nil:
		t.clientHelloInfos.Store(info.Conn, info)
	default:
		t.connless.Store(info)
	}
	return nil, nil //nolint:nilnil // Not returning anything useful here is probably fine
}

// clientHelloInfo returns the ClientHelloInfo recorded for a connection, or nil.
func (t *TLSHandler) clientHelloInfo(conn net.Conn) *tls.ClientHelloInfo {
	if key := underlyingConn(conn); key != nil {
		if v, ok := t.clientHelloInfos.Load(key); ok {
			if info, ok := v.(*tls.ClientHelloInfo); ok {
				return info
			}
		}
	}
	return t.connless.Load()
}

// track notes what a server-visible connection wraps while that connection is
// still open, so its record can be found again once it is not. A *tls.Conn
// needs no note: it answers for what it wraps at any time. The wrapper fasthttp
// installs for Server.MaxConnsPerIP does not — it is closed and returned to a
// pool before the close is reported, and clears the connection it embeds on the
// way, so asking it then dereferences a nil *tls.Conn.
func (t *TLSHandler) track(conn net.Conn) {
	if conn == nil {
		return
	}
	if _, ok := conn.(*tls.Conn); ok {
		return
	}
	key := underlyingConn(conn)
	if key == nil || key == conn {
		return
	}

	// Reaching a wrapper that still holds a note means it was recycled before
	// the close of the connection it carried was reported. That connection is
	// closed — only Close returns a wrapper to the pool — so drop the record it
	// would otherwise strand.
	if prev, loaded := t.serverConns.Swap(conn, key); loaded {
		if stale, ok := prev.(net.Conn); ok && stale != key {
			t.clientHelloInfos.Delete(stale)
		}
	}
}

// forget drops the record kept for a closed connection, resolving it through
// the note track left when the connection could still be asked what it wrapped.
func (t *TLSHandler) forget(conn net.Conn) {
	if conn == nil {
		return
	}

	if noted, ok := t.serverConns.LoadAndDelete(conn); ok {
		if key, ok := noted.(net.Conn); ok {
			t.clientHelloInfos.Delete(key)
		}
		return
	}

	key := conn
	if tc, ok := conn.(*tls.Conn); ok {
		key = tc.NetConn()
	}
	if key != nil {
		t.clientHelloInfos.Delete(key)
	}
}

// underlyingConn returns the net.Conn a TLS handshake ran on; crypto/tls hands
// GetCertificate the raw connection, while the server sees the *tls.Conn — or a
// wrapper around one, as fasthttp installs for Server.MaxConnsPerIP accounting.
// Matching the method rather than the concrete type unwraps both, so the two
// sides key on the same connection. Only call this for a connection still in
// use; see track for why a closed one cannot be unwrapped this way.
func underlyingConn(conn net.Conn) net.Conn {
	if tc, ok := conn.(interface{ NetConn() net.Conn }); ok {
		return tc.NetConn()
	}
	return conn
}

// Views is the interface that wraps the Render function.
type Views interface {
	Load() error
	Render(out io.Writer, name string, binding any, layout ...string) error
}

// App returns the *App reference to the instance of the Fiber application
func (c *DefaultCtx) App() *App {
	return c.app
}

// BaseURL returns (protocol + host), such as "https://example.com". It carries no path.
func (c *DefaultCtx) BaseURL() string {
	// TODO: Could be improved: 53.8 ns/op  32 B/op  1 allocs/op
	// Should work like https://codeigniter.com/user_guide/helpers/url_helper.html
	if c.baseURI != "" {
		return c.baseURI
	}
	scheme := c.Scheme()
	host := c.Host()
	buf := make([]byte, 0, len(scheme)+len("://")+len(host))
	buf = append(buf, scheme...)
	buf = append(buf, "://"...)
	buf = append(buf, host...)
	c.baseURI = c.app.toString(buf)
	return c.baseURI
}

// RequestCtx returns *fasthttp.RequestCtx that carries a deadline
// a cancellation signal, and other values across API boundaries.
func (c *DefaultCtx) RequestCtx() *fasthttp.RequestCtx {
	return c.fasthttp
}

// Context returns a context implementation that was set by
// user earlier or returns a non-nil, empty context, if it was not set earlier.
func (c *DefaultCtx) Context() context.Context {
	if c.fasthttp == nil {
		return context.Background()
	}
	var value any
	if wiretarget.UsesTimeouts() {
		value = c.fasthttp.Value(userContextKey)
	} else {
		value = c.fasthttp.UserValue(userContextKey)
	}
	if ctx, ok := value.(context.Context); ok && ctx != nil {
		return ctx
	}
	// Not stored: it is the same context on every call, and keeping it cost each request
	// that asked a write to the user values and another to clear it on release.
	return context.Background()
}

// SetContext sets a context implementation by user.
func (c *DefaultCtx) SetContext(ctx context.Context) {
	if c.fasthttp == nil {
		return
	}
	c.fasthttp.SetUserValue(userContextKey, ctx)
	c.isUserContextSet = true
}

// Deadline returns the time when work done on behalf of this context
// should be canceled. Ctx carries no deadline, so ok is always false.
//
// Ctx satisfies context.Context as a context that can never be canceled: it is
// pooled and reused, so it cannot honor the stability and concurrency the
// interface requires. Pass Context() to anything that is cancellation-aware or
// that outlives the handler.
func (*DefaultCtx) Deadline() (time.Time, bool) {
	return time.Time{}, false
}

// Done returns a channel that's closed when work done on behalf of this
// context should be canceled. Ctx can never be canceled, so Done always
// returns nil, which context.Context explicitly permits. See Deadline.
func (*DefaultCtx) Done() <-chan struct{} {
	return nil
}

// Err returns nil until the Done channel is closed. Done is always nil here,
// so Err always returns nil. See Deadline.
func (*DefaultCtx) Err() error {
	return nil
}

// Request return the *fasthttp.Request object
// This allows you to use all fasthttp request methods
// https://godoc.org/github.com/valyala/fasthttp#Request
// Returns nil if the context has been released.
func (c *DefaultCtx) Request() *fasthttp.Request {
	if c.fasthttp == nil {
		return nil
	}
	return &c.fasthttp.Request
}

// Response return the *fasthttp.Response object
// This allows you to use all fasthttp response methods
// https://godoc.org/github.com/valyala/fasthttp#Response
// Returns nil if the context has been released.
func (c *DefaultCtx) Response() *fasthttp.Response {
	if c.fasthttp == nil {
		return nil
	}
	return &c.fasthttp.Response
}

// Body returns the request body, decompressing it when the request declares a
// Content-Encoding the app accepts. Req and Res both carry a Body, so on Ctx
// the request wins, as it does for Get; use Res().Body() for the response.
func (c *DefaultCtx) Body() []byte {
	return c.DefaultReq.Body()
}

// ContentLength returns the value of the Content-Length request header. Req and
// Res both carry one, so on Ctx the request wins, as it does for Get; use
// Res().ContentLength() for the response.
func (c *DefaultCtx) ContentLength() int {
	return c.DefaultReq.ContentLength()
}

// ContentType returns the Content-Type request header, parameters included. Req
// and Res both carry one, so on Ctx the request wins, as it does for Get; use
// Res().ContentType() for the response.
func (c *DefaultCtx) ContentType() string {
	return c.DefaultReq.ContentType()
}

// Cookies returns the request cookie with the given key, or defaultValue. Only
// valid within the handler unless Immutable is set. For the cookies the response
// is set to send, use Res().GetCookies().
func (c *DefaultCtx) Cookies(key string, defaultValue ...string) string {
	return c.DefaultReq.Cookies(key, defaultValue...)
}

// Get returns the HTTP request header specified by field.
// Field names are case-insensitive
// Returned value is only valid within the handler. Do not store any references.
// Make copies or use the Immutable setting instead.
func (c *DefaultCtx) Get(key string, defaultValue ...string) string {
	return c.DefaultReq.Get(key, defaultValue...)
}

// GetHeaders returns the HTTP request headers.
// Returned value is only valid within the handler. Do not store any references.
// Make copies or use the Immutable setting instead.
func (c *DefaultCtx) GetHeaders() map[string][]string {
	return c.DefaultReq.GetHeaders()
}

// GetReqHeaders returns the HTTP request headers.
// Returned value is only valid within the handler. Do not store any references.
// Make copies or use the Immutable setting instead.
func (c *DefaultCtx) GetReqHeaders() map[string][]string {
	return c.DefaultReq.GetHeaders()
}

// GetRespHeader returns the HTTP response header specified by field.
// Field names are case-insensitive
// Returned value is only valid within the handler. Do not store any references.
// Make copies or use the Immutable setting instead.
func (c *DefaultCtx) GetRespHeader(key string, defaultValue ...string) string {
	return c.DefaultRes.Get(key, defaultValue...)
}

// GetRespHeaders returns the HTTP response headers.
// Returned value is only valid within the handler. Do not store any references.
// Make copies or use the Immutable setting instead.
func (c *DefaultCtx) GetRespHeaders() map[string][]string {
	return c.DefaultRes.GetHeaders()
}

// ClientHelloInfo returns the TLS ClientHelloInfo of the connection this request arrived on, or nil.
func (c *DefaultCtx) ClientHelloInfo() *tls.ClientHelloInfo {
	if c.app.tlsHandler != nil && c.fasthttp != nil {
		return c.app.tlsHandler.clientHelloInfo(c.fasthttp.Conn())
	}

	return nil
}

// Next executes the next method in the stack that matches the current route. An ErrorHandler finds none: it gets
// ErrNotFound.
func (c *DefaultCtx) Next() error {
	if c.isChainOver {
		return ErrNotFound
	}
	if c.watched != nil && c.watched.entersNext() {
		return c.watchedNext()
	}
	if c.resume != nil {
		c.resume.restore(c)
	}
	// Increment handler index
	c.indexHandler++

	// Did we execute all route handlers?
	if c.indexHandler < len(c.route.Handlers) {
		err := c.route.Handlers[c.indexHandler](c.ctxForHandlers())
		if c.timeouts != nil {
			err = c.leaveTimedOut(err)
		}
		if err == nil && !c.isAbandoned.Load() && c.isNextDone {
			c.nextOK()
		}
		return err
	}

	if len(c.route.Params) > 0 {
		return c.nextKeepingParams()
	}
	_, err := c.nextRoute()
	return err
}

// nextRoute runs the next route that matches the request, and reports whether there is one.
func (c *DefaultCtx) nextRoute() (matched bool, err error) { //nolint:nonamedreturns // both branches set them
	c.isNextDone, c.isNextOK = false, false // a middleware can call Next again
	defer c.nextDone()                      // also when a handler panics
	if c.handlerCtx != nil {
		matched, err = c.app.nextCustom(c.handlerCtx)
	} else {
		matched, err = c.app.next(c)
	}
	if c.timeouts != nil {
		err = c.leaveTimedOut(err)
	}
	if err == nil || !matched {
		c.nextOK()
	}
	return matched, err
}

// nextKeepingParams runs the next route for a c.route that has parameters. A route writes its parameters to c.values even
// if it turns out not to match, and so do the routes of other methods that are tried for a 405. If no route runs, c.route
// stays, so its parameters get their values back.
func (c *DefaultCtx) nextKeepingParams() error {
	const few = 4 // most routes have no more, and copying all maxParams values takes twice as long
	var values []string
	if len(c.route.Params) <= few {
		kept := [few]string(c.values[:few])
		values = kept[:]
	} else {
		kept := c.values
		values = kept[:]
	}
	matched, err := c.nextRoute()
	if !matched && !c.isAbandoned.Load() { // others may read the values by now, as in nextDone
		copy(c.values[:], values)
	}
	return err
}

// RestartRouting instead of going to the next handler. This may be useful after
// changing the request path. Note that handlers might be executed again. Next
// goes on behind the handler that restarted once RestartRouting has returned.
//
// No route handler runs for a request the server refused (see Refusal), so a
// handler registered with Use that restarts for one runs again. After ten
// restarts of such a request, RestartRouting returns ErrNotFound.
func (c *DefaultCtx) RestartRouting() error {
	// Only an ErrorHandler for a request the server refused gets here with a method that has no routing tree.
	if c.methodInt == -1 {
		return ErrNotImplemented
	}
	if c.shouldSkipNonUseRoutes { // a Use handler that restarts for a route gets here again instead of there
		if c.refusedRestarts >= maxRefusedRestarts {
			return ErrNotFound
		}
		c.refusedRestarts++
	}
	if c.isChainOver {
		defer c.setChainOver(c.setChainOver(false))
	}
	if c.errorHandlerRuns == 0 { // else the error is about the request before the restart
		c.isMatched = false
	}
	if c.watched != nil {
		defer c.watchNextDone(c.watchNext())
	}
	if !c.isAbandoned.Load() { // the handler a timeout gave up on may still write the locals
		before := cookielayer.BeginRound(c.fasthttp, c.cookieLayers)
		defer func() {
			if !c.isAbandoned.Load() {
				cookielayer.EndRound(c.fasthttp, before)
			}
		}()
	}
	if c.route != nil { // nil for a request the server refused before any handler ran
		defer c.resumeAt(c.handlerPosition(), c.isAbandoned.Load())
	}
	c.resume = nil
	c.indexRoute = -1
	// Path may have changed; invalidate the lookahead index
	c.firstMatchIndex = -1
	if c.route != nil && len(c.route.Params) > 0 {
		return c.nextKeepingParams()
	}
	_, err := c.nextRoute()
	return err
}

// ctxForHandlers returns the context user code is handed: the custom context
// when the app uses one, otherwise the DefaultCtx itself, as Next does.
func (c *DefaultCtx) ctxForHandlers() Ctx {
	if c.handlerCtx != nil {
		return c.handlerCtx
	}
	return c
}

func (c *DefaultCtx) setHandlerCtx(ctx CustomCtx) {
	if ctx == nil {
		c.handlerCtx = nil
		return
	}
	if defaultCtx, ok := ctx.(*DefaultCtx); ok && defaultCtx == c {
		c.handlerCtx = nil
		return
	}
	c.handlerCtx = ctx
}

// OriginalURL contains the original request URL.
// Returned value is only valid within the handler. Do not store any references.
// Make copies or use the Immutable setting to use the value outside the Handler.
func (c *DefaultCtx) OriginalURL() string {
	return c.app.toString(c.fasthttp.Request.Header.RequestURI())
}

// RequestID returns the request identifier from the response header or request header.
func (c *DefaultCtx) RequestID() string {
	if requestID := c.GetRespHeader(HeaderXRequestID); requestID != "" {
		return requestID
	}
	return c.Get(HeaderXRequestID)
}

// Req returns a convenience type whose API is limited to operations
// on the incoming request.
func (c *DefaultCtx) Req() Req {
	return &c.DefaultReq
}

// Res returns a convenience type whose API is limited to operations
// on the outgoing response.
func (c *DefaultCtx) Res() Res {
	return &c.DefaultRes
}

// Redirect returns the Redirect reference.
// Use Redirect().Status() to set custom redirection status code.
// If status is not specified, status defaults to 303 See Other.
// You can use Redirect().To(), Redirect().Route() and Redirect().Back() for redirection.
func (c *DefaultCtx) Redirect() *Redirect {
	if c.redirect == nil {
		c.redirect = AcquireRedirect()
		c.redirect.c = c
	}

	return c.redirect
}

// Refusal returns the error the server refused this request with while reading it, such as ErrRequestEntityTooLarge for
// a body over BodyLimit, or nil for any other request. No route handler runs for a refused request: the handlers
// registered with Use run, then the ErrorHandler gets this error and answers.
func (c *DefaultCtx) Refusal() error {
	return errorreplay.Err(c.fasthttp)
}

// ViewBind Add vars to default view var map binding to template engine.
// Variables are read by the Render method and may be overwritten.
func (c *DefaultCtx) ViewBind(vars Map) error {
	// init viewBindMap - lazy map
	if c.viewBindMap == nil {
		c.viewBindMap = make(Map, len(vars))
	}
	maps.Copy(c.viewBindMap, vars)
	return nil
}

// Route returns the matched Route struct.
func (c *DefaultCtx) Route() *Route {
	if c.route == nil {
		// Cold path kept out of line so Route stays within the inlining budget.
		return routeFallback(c)
	}
	return c.route
}

// routeFallback builds the synthetic route for the fasthttp error handler.
// Its Method field is resolved like c.Method() (including the raw-header
// fallback for unregistered methods) so Route and Method always agree.
// Never inlined: inlining it would push Route over the inlining budget.
// It is a package-level function (not a method) to stay off the generated Ctx
// interface: what ifacemaker writes for a method with a directive depends on
// the Go version it was built with.
//
//go:noinline
func routeFallback(c *DefaultCtx) *Route {
	return &Route{
		path:     c.pathOriginal,
		Path:     c.pathOriginal,
		Method:   currentMethod(c),
		Handlers: emptyRouteHandlers[:],
		Params:   emptyRouteParams[:],
	}
}

// Endpoint returns the route that will handle this request, without advancing the
// handler chain, so global middleware can read its Path or Name before calling
// Next. Returns nil when no endpoint will run: 404, 405, and while the error
// handler replays the chain for a request rejected at the protocol level. A
// route registered through Domain is reported only for a hostname its pattern
// matches, as its handlers decline every other one.
//
// It looks ahead, where the neighboring accessors look back: Route reports the
// route currently executing, which inside middleware is the middleware itself,
// and Matched reports whether an endpoint has been selected yet.
//
// It scans the remaining routes in the request's tree bucket, so calling it from
// global middleware costs a second router scan per request.
func (c *DefaultCtx) Endpoint() *Route {
	// Already on a non-middleware endpoint, unless it is a Domain route that
	// passed the request on.
	if c.route != nil && !c.route.use && !c.route.mount && c.route.servesHost(c) {
		return c.route
	}
	if c.methodInt == -1 || c.app == nil {
		return nil
	}
	// serverErrorHandler replays the chain with this set, and next() then lets no
	// endpoint run, so naming one here would promise a handler that cannot run.
	if c.shouldSkipNonUseRoutes {
		return nil
	}

	tree, filter := c.app.treeIndex[c.methodInt].lookup(int(c.treePathHash))
	detectionPath := utils.UnsafeString(c.detectionPath)
	path := utils.UnsafeString(c.path)
	head := pathHeadWord(detectionPath)
	pathSlashes := c.pathSlashCount(c.app)

	// SkipUnmatchedRoutes already resolved the endpoint, but the index only answers
	// while routing has not walked past it, and a route registered mid-request can
	// shift the bucket under it, so it still has to clear the prefix filter. The
	// index was resolved on the path alone, so the hostname is still to be checked.
	if c.firstMatchIndex > c.indexRoute && c.firstMatchIndex < len(tree) {
		if route := tree[c.firstMatchIndex]; route != nil && !route.use && !route.mount &&
			!route.prefixRejects(head) && route.servesHost(c) {
			return route
		}
	}

	// Use a scratch params buffer so look-ahead does not clobber c.values.
	var scratch [maxParams]string

	// Starting past indexRoute follows the chain, which is why the result needs no
	// cache: every mutation that would invalidate one already moves a field read here.
	// The scan rules routes out as next does, a filtered bucket's before loading them.
	var scan routeScan
	start := c.indexRoute + 1
	for i := start; i < len(tree); i++ {
		if filter != nil && i >= start+inlineCandidates {
			if scan.slash == 0 { // init always sets a bit
				scan.init(detectionPath, head, pathSlashes)
				pathSlashes = skipSlashFilters // skip applies them
			}
			if i = scan.skip(filter, i, start, &c.pathPrint); i >= len(tree) {
				break
			}
		}
		route := tree[i]
		if route.mount || route.use || route.prefixRejects(head) {
			continue
		}
		// A Domain route declines a request for another hostname, and next() then
		// goes on to the routes behind it.
		if route.match(detectionPath, path, &scratch, pathSlashes) && route.servesHost(c) {
			return route
		}
	}

	return nil
}

// FullPath returns the matched route path, including any group prefixes.
func (c *DefaultCtx) FullPath() string {
	return c.Route().Path
}

// RouteName returns the name of the route currently executing, or "" when it is
// unnamed. Inside middleware that is the middleware's own route; use
// Endpoint().Name to look ahead to the one that will handle the request.
func (c *DefaultCtx) RouteName() string {
	// Route() builds a synthetic Route when none matched, and that one never
	// carries a Name — so the allocation could only ever produce "".
	if c.route == nil {
		return ""
	}
	return c.route.Name
}

// MountPath returns the prefix the sub-app owning the current route was mounted
// under, or "" for a top-level route. Path is not relative to it. One *App
// mounted twice reports its last prefix, as App.MountPath does.
func (c *DefaultCtx) MountPath() string {
	if c.app == nil {
		return ""
	}
	// A route with no recorded owner is this app's own, so it is not under a
	// mount at all — reading the app's own prefix here would answer with a
	// mount the request never went through.
	owner := c.app.routeOwner(c.route)
	if owner == nil {
		return ""
	}

	return owner.MountPath()
}

// Matched returns true if the current request path was matched by the router.
func (c *DefaultCtx) Matched() bool {
	return c.getMatched()
}

// IsMiddleware returns true if the current request handler was registered as middleware.
func (c *DefaultCtx) IsMiddleware() bool {
	if c.route == nil {
		return false
	}
	if c.route.use {
		return true
	}
	// For route-level middleware, there will be a next handler in the chain
	return c.indexHandler+1 < len(c.route.Handlers)
}

// IsFinal reports whether this is the last handler of a matched non-middleware
// route, so nothing further on that route runs. It describes the route, not the
// request: another route can still match, and a Use route is never final.
func (c *DefaultCtx) IsFinal() bool {
	return c.route != nil && !c.IsMiddleware()
}

// OverrideParam overwrites a route parameter value by name.
// If the parameter name does not exist in the route, this method does nothing.
func (c *DefaultCtx) OverrideParam(name, value string) {
	// If no route is matched, there are no parameters to update
	if !c.Matched() {
		return
	}

	// Normalize wildcard (*) and plus (+) tokens to their internal
	// representations (*1, +1) used by the router.
	if name == "*" || name == "+" {
		name += "1"
	}

	if c.app.config.CaseSensitive {
		for i, param := range c.route.Params {
			if param == name {
				c.values[i] = value
				return
			}
		}
		return
	}

	nameBytes := utils.UnsafeBytes(name)
	for i, param := range c.route.Params {
		if utils.EqualFold(utils.UnsafeBytes(param), nameBytes) {
			c.values[i] = value
			return
		}
	}
}

// SaveFile saves any multipart file to disk.
func (*DefaultCtx) SaveFile(fileheader *multipart.FileHeader, path string) error {
	if fileheader == nil {
		return ErrFileHeaderNil
	}
	return fasthttp.SaveMultipartFile(fileheader, path)
}

// SaveFileToStorage saves any multipart file to an external storage system.
func (c *DefaultCtx) SaveFileToStorage(fileheader *multipart.FileHeader, path string, storage Storage) error {
	if fileheader == nil {
		return ErrFileHeaderNil
	}

	file, err := fileheader.Open()
	if err != nil {
		return fmt.Errorf("%w: %q: %w", ErrFileOpen, fileheader.Filename, err)
	}
	defer file.Close() //nolint:errcheck // not needed

	maxUploadSize := max(c.app.config.BodyLimit, c.app.config.DecompressedBodyLimit) // the form may have come compressed
	if maxUploadSize <= 0 {
		maxUploadSize = DefaultBodyLimit
	}

	if fileheader.Size > 0 && fileheader.Size > int64(maxUploadSize) {
		return fmt.Errorf("%w: %q: %w", ErrFileRead, fileheader.Filename, fasthttp.ErrBodyTooLarge)
	}

	// The storage may keep the bytes, so they get memory of their own. It fits the announced size with room for the
	// read that finds the end, or grows if that size is wrong.
	size := min(max(fileheader.Size, 0), int64(maxUploadSize))
	buf := bytes.NewBuffer(make([]byte, 0, size+bytes.MinRead))

	limitedReader := io.LimitReader(file, int64(min(maxUploadSize, math.MaxInt-1)+1)) // one more, to see that there is more
	if _, err = buf.ReadFrom(limitedReader); err != nil {
		return fmt.Errorf("%w: %q: %w", ErrFileRead, fileheader.Filename, err)
	}

	if buf.Len() > maxUploadSize {
		return fmt.Errorf("%w: %q: %w", ErrFileRead, fileheader.Filename, fasthttp.ErrBodyTooLarge)
	}

	if err := storage.SetWithContext(c.Context(), path, buf.Bytes(), 0); err != nil {
		return fmt.Errorf("%w: %q to %q: %w", ErrFileStore, fileheader.Filename, path, err)
	}

	return nil
}

// Error returns an *Error carrying the given status code, defaulting the message
// to the status text. Returning it hands it to the app's ErrorHandler, which
// writes the response; Error itself sets nothing.
func (*DefaultCtx) Error(status int, message ...string) error {
	return NewError(status, message...)
}

// Status sets the HTTP status for the response.
// This method is chainable.
//
// A status outside 100 to 999 is logged and replaced by 500.
func (c *DefaultCtx) Status(status int) Ctx {
	c.fasthttp.Response.SetStatusCode(validStatus(status))
	return c
}

// ID returns the connection-unique identifier fasthttp assigned to this request,
// unlike RequestID, which reads a header. It is not unique across processes or
// restarts, so use it to correlate log lines within one server run.
func (c *DefaultCtx) ID() uint64 {
	return wiretarget.RequestOf(c.fasthttp).ID
}

// StartTime returns the time the server began handling this request, before it
// has read the request's body. It is the reference point Elapsed measures from.
func (c *DefaultCtx) StartTime() time.Time {
	return wiretarget.RequestOf(c.fasthttp).Start
}

// Elapsed returns how long this request has been handled so far, measured from
// StartTime. Called after the handler chain has run, it is the request latency.
func (c *DefaultCtx) Elapsed() time.Duration {
	return time.Since(c.StartTime())
}

// LocalAddr returns the server-side address of the connection this request
// arrived on. IP returns the client address as a string; this is the full
// net.Addr, so the port, network, and unix socket path survive.
func (c *DefaultCtx) LocalAddr() net.Addr {
	return c.fasthttp.LocalAddr()
}

// RemoteAddr returns the address of the immediate peer, which is the proxy
// rather than the client when the app sits behind one. Use IP or IPs for the
// client address a trusted proxy forwarded.
func (c *DefaultCtx) RemoteAddr() net.Addr {
	return c.fasthttp.RemoteAddr()
}

// Hijack registers a handler that takes over the connection once the response is
// sent, for protocols Fiber does not speak. The connection then closes unless
// KeepHijackedConns is set, and the handler must not touch the pooled Ctx.
// The handler is not called for a response that closes the connection, as every
// response does once the server is shutting down.
func (c *DefaultCtx) Hijack(handler fasthttp.HijackHandler) {
	c.fasthttp.Hijack(handler)
}

// Hijacked returns true if Hijack has been called on this request, so a later
// handler can tell that the connection is already spoken for and leave the
// response alone.
func (c *DefaultCtx) Hijacked() bool {
	return c.fasthttp.Hijacked()
}

// String returns unique string representation of the ctx.
//
// The returned value may be useful for logging.
func (c *DefaultCtx) String() string {
	buf := make([]byte, 0, 256) // stays on the stack unless the URI is long

	// Start with the ID, converting it to a hex string without fmt.Sprintf
	const hex = "0123456789abcdef"
	var id [16]byte
	ctxID := c.ID()
	for i := len(id) - 1; i >= 0; i-- {
		id[i] = hex[ctxID&0xf]
		ctxID >>= 4
	}
	buf = append(buf, '#')
	buf = append(buf, id[:]...)
	buf = append(buf, " - "...)

	// Add local and remote addresses directly
	buf = append(buf, c.fasthttp.LocalAddr().String()...)
	buf = append(buf, " <-> "...)
	buf = append(buf, c.fasthttp.RemoteAddr().String()...)
	buf = append(buf, " - "...)

	// Add method and URI
	buf = append(buf, c.fasthttp.Request.Header.Method()...)
	buf = append(buf, ' ')
	buf = append(buf, c.fasthttp.URI().FullURI()...)

	return string(buf)
}

// Value makes it possible to retrieve values (Locals) under keys scoped to the request
// and therefore available to all following routes that match the request. If the context
// has been released and c.fasthttp is nil (for example, after ReleaseCtx), Value returns nil.
func (c *DefaultCtx) Value(key any) any {
	if c.fasthttp == nil {
		return nil
	}
	if wiretarget.UsesTimeouts() {
		return c.fasthttp.Value(key)
	}
	return c.fasthttp.UserValue(key)
}

// configDependentPaths set paths for route recognition and prepared paths for the user,
// here the features for caseSensitive, decoded paths, strict paths are evaluated
func (c *DefaultCtx) configDependentPaths() {
	// Routing starts from fasthttp's PathOriginal, not its decoded, normalized
	// Path. normalizeRequestPath owns request-path decoding according to
	// UnescapePath; route-pattern preprocessing must not decode it again.
	// The path is normalized as RFC 3986 Section 6.2.2 describes before any
	// route sees it (see normalizeRequestPath). The detection path is what a
	// route is matched against: the case fold of the path unless CaseSensitive
	// is set. Most requests need no normalization, and under the default
	// configuration both are then written in a single pass over the original,
	// which counts the detection path's slashes on the way. Elsewhere the
	// count stays 0, which pathSlashCount takes as not computed yet.
	slashes, counted := 0, false
	switch {
	case c.pathNeedsNorm:
		c.path = append(c.path[:0], c.pathOriginal...)
		c.path = normalizeRequestPath(c.path, c.app.config.UnescapePath)
		if c.app.config.CaseSensitive {
			c.detectionPath = append(c.detectionPath[:0], c.path...)
		} else {
			c.detectionPath = appendLowerASCII(c.detectionPath[:0], c.path)
		}
	case !c.app.config.CaseSensitive:
		c.path, c.detectionPath, slashes = appendCopyLowerASCII(c.path, c.detectionPath, c.pathOriginal)
		counted = true
	default:
		c.path = append(c.path[:0], c.pathOriginal...)
		c.detectionPath = append(c.detectionPath[:0], c.path...)
	}
	// If StrictRouting is disabled, we strip all trailing slashes
	if !c.app.config.StrictRouting && len(c.detectionPath) > 1 && c.detectionPath[len(c.detectionPath)-1] == '/' {
		n := len(c.detectionPath)
		c.detectionPath = utils.TrimRight(c.detectionPath, '/')
		if len(c.detectionPath) == 0 {
			// Slashes alone are the root, as "/a//" is "/a"; emptied, the path
			// skipped every root Use while "/*" still matched it.
			c.detectionPath = c.detectionPath[:1]
		}
		if counted {
			// every byte trimmed was a '/' the count included
			slashes -= n - len(c.detectionPath)
		}
	}

	// Define the path for dividing routes into areas for fast tree detection, so that fewer routes need to be traversed,
	// since the first three characters area select a list of routes
	c.treePathHash = 0
	if len(c.detectionPath) >= maxDetectionPaths {
		c.treePathHash = uint32(c.detectionPath[0])<<16 |
			uint32(c.detectionPath[1])<<8 |
			uint32(c.detectionPath[2])
	}

	// The slash count of the detection path, or 0 when it was not counted
	// above, in which case pathSlashCount counts it when route matching first
	// needs it.
	c.pathSlashes = int32(slashes)
	c.pathPrint = 0
}

// pathNeedsNormalization reports whether normalizeRequestPath could change
// path, given the length of the path fasthttp normalized when it parsed the
// request. Parsing decoded the escapes and removed the dot and empty segments,
// and each of those shortens the path, so one that kept its length holds no
// escape and no dot segment, apart from a trailing "/." that fasthttp leaves
// in place. A stray "%" that begins no escape keeps the length too, since
// fasthttp copies it as sent, and such a path is matched as sent, which is
// also what normalizeRequestPath makes of it: that writes a stray "%" as "%25"
// only where an escape decoded after it would complete a new escape with it,
// and a decoded escape changes the length.
//
// A path without a leading slash, the authority form fasthttp admits for
// CONNECT, is normalized whatever its length: the slash fasthttp adds in
// front of its copy is canceled by the one it takes out of a doubled slash,
// so "admin//secret" keeps its length while holding both.
//
// It takes that length rather than the URI so that it stays inlinable in the
// request hot path. A caller that switched DisablePathNormalizing on has asked
// for the path to be treated as sent, so it does not trust the parsed copy and
// scans the original with needsPathNormalization instead.
func pathNeedsNormalization(normalizedLen int, path string) bool {
	n := len(path)
	return normalizedLen != n || n == 0 || path[0] != '/' || (n >= 2 && path[n-2] == '/' && path[n-1] == '.')
}

// Reset is a method to reset context fields by given request when to use server handlers.
func (c *DefaultCtx) Reset(fctx *fasthttp.RequestCtx) {
	// What c.Body() and c.Response().Body() return is the handler's until it is done. Where fasthttp keeps no buffers
	// between requests, as with ReduceMemoryUsage or behind the adaptor, replacing a body would otherwise pool its buffer
	// at once, for another request to write into. Both stay set after the handler, which can outlive the Ctx: whoever
	// resets the request clears them to get the buffers back, as fasthttp's server does.
	//
	// Not yet for a streamed upload: the stream still reads from the buffer what the server had read ahead, so another
	// body needs another buffer, and fasthttp leaves this one to the stream. keepBody sets it once that is over.
	//
	// Only written where it differs, so that goroutines that share one RequestCtx, as the parallel benchmarks of the router
	// do, go on without waiting for each other.
	streamed := fctx.Request.IsBodyStream()
	keeps := !streamed
	if streamed {
		_, keeps = fctx.Request.BodyStream().(*http2Body) // which reads from no buffer of the request
	}
	if fctx.Request.KeepBodyBuffer != keeps {
		fctx.Request.KeepBodyBuffer = keeps
	}
	if !fctx.Response.KeepBodyBuffer {
		fctx.Response.KeepBodyBuffer = true
	}
	c.hadBodyStream = streamed
	if streamed {
		c.isBodyStreamed.Store(true) // left on for a later request, it does no harm
	}
	// Reset route and handler index
	c.indexRoute = -1
	c.indexHandler = 0
	c.resume = nil
	c.underway.Clear()
	// Reset matched flag
	c.isMatched = false
	c.shouldSkipNonUseRoutes = errorreplay.Active(fctx) // by an app in front that hands it on
	c.refusedRestarts = 0
	c.isNextDone, c.isNextOK, c.isChainOver = false, false, false
	c.sentHead = false
	c.pathSwapped = false
	c.errorHandlerRuns = 0
	c.cookieLayers = cookielayer.InFront(fctx)
	c.timeouts = wiretarget.WatchTimeouts(fctx, c.timeouts)
	if c.isIPAsked.Load() {
		c.isIPAsked.Store(false)
	}
	c.firstMatchIndex = -1
	c.route = nil
	if watching.Load() {
		c.watch()
	}
	// Set paths
	if target := fctx.Request.Header.RequestURI(); len(target) > 1 && target[0] == '/' && target[1] == '/' && !isCopied(fctx) {
		// The URI of a copy was read so by the request's own Reset, and holds what its handlers changed since.
		wiretarget.ReadAsOriginForm(fctx, target)
	}
	uri := fctx.URI()
	c.sentConnect = fctx.Request.Header.IsConnect()
	if c.sentConnect && !isCopied(fctx) {
		wiretarget.SetConnectHost(fctx)
	}
	c.pathOriginal = c.app.toString(uri.PathOriginal())
	if uri.DisablePathNormalizing {
		c.pathNeedsNorm = needsPathNormalization(c.pathOriginal)
	} else {
		c.pathNeedsNorm = pathNeedsNormalization(len(uri.Path()), c.pathOriginal)
	}
	// Set method
	c.methodInt = c.app.methodInt(utils.UnsafeString(fctx.Request.Header.Method()))
	// Attach *fasthttp.RequestCtx to ctx
	c.fasthttp = fctx
	// reset base uri
	c.baseURI = ""
	// Prettify path
	c.configDependentPaths()

	c.DefaultReq.c = c
	c.DefaultRes.c = c
}

// release is a method to reset context fields when to use ReleaseCtx()
func (c *DefaultCtx) release() {
	if c.isUserContextSet {
		if c.fasthttp != nil {
			c.fasthttp.SetUserValue(userContextKey, nil)
		}
		c.isUserContextSet = false
	}
	c.route = nil
	if c.fasthttp != nil && (c.fasthttp.LastTimeoutErrorResponse() != nil || requesthold.Held(c.fasthttp)) {
		// The handler that still runs may have what c.Path and c.Params returned, in a local say: views of these. One
		// that was given up on after a timeout may write the locals, which Held reads.
		c.path, c.pathSpare = nil, nil
	}
	// The last use of the request: it may be closed on another goroutine from here on.
	if c.timeouts != nil && !c.timeouts.Leave(c.fasthttp) {
		c.timeouts = nil
	}
	c.fasthttp = nil
	if c.bind != nil {
		ReleaseBind(c.bind)
		c.bind = nil
	}
	// Zero the whole backing array before pooling: what lives here is the previous
	// request's flash data, which for WithInput is its entire form.
	// parseAndClearFlashMessages clears too, since UnmarshalMsg re-slices this.
	clear(c.flashMessages[:cap(c.flashMessages)])
	c.flashMessages = c.flashMessages[:0]
	// Clear viewBindMap by deleting all keys (reuse underlying map if possible)
	if c.viewBindMap != nil {
		clear(c.viewBindMap)
	}
	if c.redirect != nil {
		ReleaseRedirect(c.redirect)
		c.redirect = nil
	}
	c.shouldSkipNonUseRoutes = false
	// performance: no need for using c.isAbandoned.Store(false) here, as it is always set to false when it was true in ForceRelease
	// performance: only a timed-out request arms the latch, so skip the atomic store otherwise
	if c.reclaim.Load() != nil {
		c.reclaim.Store(nil)
	}
	c.handlerCtx = nil
}

// reclaimLatch coordinates the safe, automatic reclamation of an abandoned
// context back into the pool. It is armed only via ScheduleReclaim (currently by
// the timeout middleware) and stays nil on the common request path, so requests
// that are not abandoned pay no additional cost.
type reclaimLatch struct {
	releasedCh chan struct{}            // closed once the request handler has released the ctx (event b)
	timeouts   *wiretarget.TimeoutWatch // tells when nothing uses the request any more
	once       sync.Once                // guards the close-exactly-once of releasedCh
	owners     atomic.Int32             // reclaimers still waiting; the last one is done with the ctx
}

// Abandon marks this context as abandoned. An abandoned context will not be
// returned to the pool when ReleaseCtx is called.
//
// This is used by the timeout and SSE middlewares to return immediately while a
// goroutine continues using the context safely.
//
// Only call ForceRelease after Abandon if you can guarantee no other goroutine
// (including Fiber's requestHandler and ErrorHandler) will touch the context.
// Callers that cannot make that guarantee themselves can instead call
// ScheduleReclaim, which arranges a race-free ForceRelease once the handler has
// finished and the request handler has released the context.
func (c *DefaultCtx) Abandon() {
	if c.watched != nil {
		c.watched.mu.Lock() // the handler that a timeout gives up on may be telling the watcher something
		defer c.watched.mu.Unlock()
	}
	c.isAbandoned.Store(true)
}

// IsAbandoned returns true if Abandon() was called on this context.
func (c *DefaultCtx) IsAbandoned() bool {
	return c.isAbandoned.Load()
}

// ForceRelease releases an abandoned context back to the pool.
// This MUST only be called after all goroutines (including requestHandler and
// ErrorHandler) have completely finished using this context. Calling it while
// any goroutine is still running causes races.
// It does nothing for a context that is not abandoned or whose reclaim ScheduleReclaim
// armed: a second release would hand one context to two requests.
func (c *DefaultCtx) ForceRelease() {
	// Read in the reverse of the order ScheduleReclaim writes them: a ctx seen abandoned by it shows its reclaim.
	if !c.isAbandoned.Load() || c.reclaim.Load() != nil || !c.isAbandoned.CompareAndSwap(true, false) {
		return
	}
	c.releaseAbandoned()
}

func (c *DefaultCtx) releaseAbandoned() {
	c.isReleased.Store(false)
	if c.timeouts != nil {
		c.timeouts.Leave(nil)
		c.timeouts = nil
	}
	// The request may be over and its RequestCtx serve another one, so nothing asks it whether a handler still runs: the
	// path is left to one in any case, as in release.
	c.fasthttp, c.path, c.pathSpare = nil, nil, nil
	// Promoted to a custom ctx, c is only its embedded DefaultCtx: pool the ctx the app built.
	if c.handlerCtx != nil {
		c.app.ReleaseCtx(c.handlerCtx)
		return
	}
	c.app.ReleaseCtx(c)
}

// ScheduleReclaim arms automatic reclamation of an abandoned context, returning
// it to the pool once it is safe to do so.
//
// handlerDone must be closed once the goroutine that still uses this context
// (for the timeout middleware, the handler goroutine) has completely finished.
// cancel, if non-nil, is the CancelFunc of the context installed for that
// goroutine and is invoked as soon as it finishes.
//
// ForceRelease is performed only after BOTH handlerDone is closed AND the request
// handler has released the context (signaled from ReleaseCtx/releaseDefaultCtx),
// which makes the reclamation race-free. If handlerDone never closes — a handler
// that never returns — the context is intentionally never reclaimed, because the
// handler still owns it. A handler can call another app on its request: then both
// have to be true for the contexts of all these apps, which share the request.
//
// It may be called more than once per request, also concurrently, as nested
// timeout middlewares do: the context is then reclaimed once every handlerDone is
// closed. Each call must come from a goroutine that still owns the context.
//
// This method calls Abandon internally, so callers do not need to call Abandon
// separately. Calling Abandon before ScheduleReclaim is still safe (idempotent).
func (c *DefaultCtx) ScheduleReclaim(handlerDone <-chan struct{}, cancel context.CancelFunc) {
	latch := joinReclaim(c)
	// Only once armed: a ForceRelease that sees the ctx abandoned must see the reclaim too.
	c.Abandon()

	go func() {
		<-handlerDone
		if cancel != nil {
			cancel()
		}
		<-latch.releasedCh
		if latch.owners.Add(-1) == 0 {
			latch.timeouts.Done(func() {
				c.isAbandoned.Store(false)
				c.releaseAbandoned()
			})
		}
	}()
}

// joinReclaim adds a reclaimer to the latch that the calls for one request share, so the release signal reaches every
// reclaimer and only the last one to finish pools the ctx. The first call makes the latch, and counts before another
// one can find it: that one's reclaimer would finish without the first, whose hold is not there yet.
func joinReclaim(c *DefaultCtx) *reclaimLatch {
	for {
		if latch := c.reclaim.Load(); latch != nil {
			latch.owners.Add(1)
			return latch
		}
		latch := &reclaimLatch{releasedCh: make(chan struct{}), timeouts: c.timeouts}
		if latch.timeouts == nil {
			// Neither timeout.New nor this was called when the request came in. The ones after it are watched.
			wiretarget.UseTimeouts()
			latch.timeouts = new(wiretarget.TimeoutWatch)
		}
		latch.owners.Store(1)
		if c.reclaim.CompareAndSwap(nil, latch) {
			fctx, answer := c.fasthttp, c.fasthttp.LastTimeoutErrorResponse()
			latch.timeouts.Hold(fctx, func(pool []func()) { closeTimedOut(fctx, answer, pool) })
			return latch
		}
	}
}

// closeTimedOut closes what the request on fctx left open, whose timeout response is answer, and runs pool, which puts
// the contexts that were abandoned for it back into their pools. Nothing may use the request any more.
func closeTimedOut(fctx *fasthttp.RequestCtx, answer *fasthttp.Response, pool []func()) {
	if fctx.LastTimeoutErrorResponse() != answer {
		// A fasthttp handler called ctx.TimeoutError since and may have left anything running: leave all of it to the GC.
		return
	}
	// Before pooling: the Close of the body stream may still use a ctx, as an sse stream's OnDiscard does.
	// A Close that blocks keeps the ctx out of the pool until it returns.
	closeTimedOutResponse(fctx)
	for _, release := range pool {
		release()
	}
	// After pooling: a value's Close may wait for a goroutine the handler left behind.
	closeTimedOutRequest(fctx)
}

// closeTimedOutResponse closes the body stream of a response fasthttp never sends, as it answered the request with
// a timeout response, which the reset fasthttp never runs on such a request would close.
func closeTimedOutResponse(fctx *fasthttp.RequestCtx) {
	if fctx.LastTimeoutErrorResponse() == nil {
		return
	}
	_ = fctx.Response.CloseBodyStream() //nolint:errcheck // the response is never sent
}

// closeTimedOutRequest closes what else such a request left open, as that reset would: io.Closer user values and
// multipart temp files.
func closeTimedOutRequest(fctx *fasthttp.RequestCtx) {
	if fctx.LastTimeoutErrorResponse() == nil {
		return
	}
	if isCopied(fctx) {
		// A Ctx built of a copy closes none of its Locals (see CtxCopy.Ctx): they are taken off instead.
		var keys []any
		dropLocals(fctx, &keys)
	} else {
		// Cleared too: a Close may pool its value for another request.
		fctx.ResetUserValues()
	}
	fctx.Request.RemoveMultipartFormFiles()
}

// signalReleased records that the request handler is done touching an abandoned,
// reclaim-armed context (event b). Without an armed reclamation it only tells End and
// the contexts that share the request with c. It is safe to call multiple times.
func (c *DefaultCtx) signalReleased() {
	c.isReleased.Store(true)
	if c.watched != nil {
		c.watched.isReleased.Store(true)
	}
	if latch := c.reclaim.Load(); latch != nil {
		latch.once.Do(func() {
			close(latch.releasedCh)
		})
	} else if c.timeouts != nil {
		c.timeouts.Leave(nil)
	}
}

func (c *DefaultCtx) renderExtensions(bind any) {
	if bindMap, ok := bind.(Map); ok {
		// Bind view map
		for key, value := range c.viewBindMap {
			if _, ok := bindMap[key]; !ok {
				bindMap[key] = value
			}
		}

		// Check if the PassLocalsToViews option is enabled (by default it is disabled)
		if c.app.config.PassLocalsToViews {
			// Loop through each local and set it in the map
			c.fasthttp.VisitUserValues(func(key []byte, val any) {
				// check if bindMap doesn't contain the key
				if _, ok := bindMap[c.app.toString(key)]; !ok {
					// Set the key and value in the bindMap
					bindMap[c.app.toString(key)] = val
				}
			})
		}
	}

	c.app.mountFields.appListKeysOnce.Do(c.app.generateAppListKeys)
}

// Bind You can bind body, cookie, headers etc. into the map, map slice, struct easily by using Binding method.
// It gives custom binding support, detailed binding options and more.
// Replacement of: BodyParser, ParamsParser, GetReqHeaders, GetRespHeaders, AllParams, QueryParser, ReqHeaderParser
func (c *DefaultCtx) Bind() *Bind {
	if c.bind == nil {
		c.bind = AcquireBind()
	}
	c.bind.ctx = c.ctxForHandlers()
	return c.bind
}

// Methods to use with next stack.
func (c *DefaultCtx) getMethodInt() int {
	return c.methodInt
}

func (c *DefaultCtx) getIndexRoute() int {
	return c.indexRoute
}

func (c *DefaultCtx) getTreePathHash() int {
	return int(c.treePathHash)
}

// pathSlashCount lazily counts the '/' bytes of the detection path and caches
// the result for the request; matching uses it to reject route candidates
// without walking their segments. app is the serving App, which can differ
// from c.app when an App value was copied. When it registers no route that
// consults the count, counting is skipped and 0 is returned — a real detection
// path always contains a '/', so 0 doubles as the "unknown" state that makes
// Route.match skip the quick-reject entirely.
func (c *DefaultCtx) pathSlashCount(app *App) int {
	if c.pathSlashes == 0 && app.hasParamRoutes {
		c.pathSlashes = int32(bytes.Count(c.detectionPath, slashDelimiterBytes)) //nolint:gosec // G115 - a request line is far shorter
	}
	return int(c.pathSlashes)
}

func (c *DefaultCtx) getDetectionPath() string {
	return c.app.toString(c.detectionPath)
}

// getPath is the path parameters are cut from, at offsets found in the detection path; a custom Path may not fit them.
func (c *DefaultCtx) getPath() string {
	return c.app.toString(c.path)
}

func (c *DefaultCtx) getValues() *[maxParams]string {
	return &c.values
}

func (c *DefaultCtx) getMatched() bool {
	return c.isMatched
}

func (c *DefaultCtx) isErrorHandled() bool {
	return c.errorHandlerRuns > 0
}

// nextDone notes that Next is over for a middleware, which may go on.
func (c *DefaultCtx) nextDone() {
	if !c.isAbandoned.Load() { // the handler a timeout gave up on may still run, and note it too
		c.isNextDone = true
	}
}

// nextOK notes that an error from now on is not one of the last route.
func (c *DefaultCtx) nextOK() {
	if !c.isAbandoned.Load() {
		c.isNextOK = true
	}
}

// setChainOver says whether the chain of handlers has ended, as it has with the error that an ErrorHandler runs for. It
// returns what was said before.
func (c *DefaultCtx) setChainOver(over bool) bool {
	if c.isAbandoned.Load() { // the handler a timeout gave up on may still call Next
		return false
	}
	before := c.isChainOver
	c.isChainOver = over
	return before
}

// maxErrorHandlerRuns is how often App.ErrorHandler runs a handler before the first of these runs is over. Only a handler
// that restarts the routing leads to another run, one for each error page that fails.
const maxErrorHandlerRuns = 10

// maxRefusedRestarts is how often the chain of a request the server refused restarts the routing, and how often its ErrorHandler does.
const maxRefusedRestarts = 10

// enterErrorHandler notes that an ErrorHandler is about to run, unless ok is false: then its restarts have led to
// maxErrorHandlerRuns runs, and one more would likely restart as well. Both other results are for leaveErrorHandler.
func (c *DefaultCtx) enterErrorHandler() (runs uint8, wasOver, ok bool) { //nolint:nonamedreturns // they read better named
	runs = c.errorHandlerRuns
	if runs >= maxErrorHandlerRuns {
		return runs, false, false
	}
	if runs == 0 {
		c.refusedRestarts = 0
	}
	c.errorHandlerRuns = runs + 1
	return runs, c.setChainOver(true), true
}

// leaveErrorHandler notes that the ErrorHandler is done. The runs count until the first one is over, so that a handler
// that restarts more than once does not multiply them.
func (c *DefaultCtx) leaveErrorHandler(runs uint8, wasOver bool) { //nolint:revive // flag-parameter: it is what enterErrorHandler returned
	c.setChainOver(wasOver)
	if runs == 0 && !c.isAbandoned.Load() { // the handler a timeout gave up on may still count its own, until Reset
		c.errorHandlerRuns = 0
	}
}

// timeoutWatch returns what tells c and the contexts in front of it of a timeout, or nil (see wiretarget.TimeoutWatch).
func (c *DefaultCtx) timeoutWatch() *wiretarget.TimeoutWatch {
	return c.timeouts
}

// leaveTimedOut abandons c if a handler that one of c's called on the request, such as the one of a nested app, was given
// up on after a timeout, as the timeout middleware abandons its own context: the handler may still use the request. It
// returns err, or without one the status of the timeout response.
func (c *DefaultCtx) leaveTimedOut(err error) error {
	if c.timeouts == nil || c.timeouts.Status() == 0 || c.isAbandoned.Load() {
		return err
	}
	c.Abandon()
	if err != nil {
		return err
	}
	return NewError(c.timeouts.Status())
}

// runningRoute returns the route whose handler runs, or nil when that is not known or the router found no route.
func (c *DefaultCtx) runningRoute() *Route {
	if c.isAbandoned.Load() || c.isNextDone || c.route == nil || c.indexHandler >= len(c.route.Handlers) {
		return nil
	}
	return c.route
}

// failedRoute returns the route an error came from, or nil as runningRoute does, and has its ErrorHandler run as a
// handler of that route.
func (c *DefaultCtx) failedRoute() *Route {
	if !c.isAbandoned.Load() {
		c.isNextDone = c.isNextOK
	}
	return c.runningRoute()
}

func (c *DefaultCtx) getSkipNonUseRoutes() bool {
	return c.shouldSkipNonUseRoutes
}

func (c *DefaultCtx) getFirstMatchIndex() int {
	return c.firstMatchIndex
}

func (c *DefaultCtx) setIndexHandler(handler int) {
	c.indexHandler = handler
}

func (c *DefaultCtx) setIndexRoute(route int) {
	c.indexRoute = route
}

func (c *DefaultCtx) setMatched(matched bool) {
	c.isMatched = matched
}

func (c *DefaultCtx) setSkipNonUseRoutes(skip bool) {
	c.shouldSkipNonUseRoutes = skip
}

func (c *DefaultCtx) setFirstMatchIndex(index int) {
	c.firstMatchIndex = index
}

func (c *DefaultCtx) setRoute(route *Route) {
	c.route = route
}

func (c *DefaultCtx) getPathOriginal() string {
	return c.pathOriginal
}
