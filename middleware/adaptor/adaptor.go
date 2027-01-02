package adaptor

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"unsafe"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/appconfig"
	"github.com/gofiber/fiber/v3/internal/bodystream"
	"github.com/gofiber/fiber/v3/internal/errorreplay"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/finish"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/fiber/v3/internal/httpbridge"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/gofiber/fiber/v3/log"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttpadaptor"
)

// LocalContextKey is the key used to store the user's context.Context in the fasthttp request context.
// Adapted http.Handler functions can retrieve this context using r.Context().Value(adaptor.LocalContextKey)
var localContextKey = &struct{}{}

// maxClearedNames is the most names clearCopiedHeaders deletes one by one:
// each Del scans every line the request still holds.
const maxClearedNames = 64

var (
	ErrRemoteAddrEmpty   = httpbridge.ErrRemoteAddrEmpty
	ErrRemoteAddrTooLong = httpbridge.ErrRemoteAddrTooLong
)

// HTTPHandlerFunc wraps net/http handler func to fiber handler
func HTTPHandlerFunc(h http.HandlerFunc) fiber.Handler {
	return HTTPHandler(h)
}

// HTTPHandler wraps net/http handler to fiber handler. The handler's request carries the path values of the route
// (r.PathValue), its path as r.Pattern, and a context that answers with c.Locals and the values of c.Context() and ends
// when the handler returns (see requesthold.Context).
func HTTPHandler(h http.Handler) fiber.Handler {
	handler := requesthold.NewEndpointHandler(h)
	return func(c fiber.Ctx) error {
		return serveRouted(c, handler)
	}
}

// HTTPHandlerWithContext is like HTTPHandler, but additionally stores Fiber’s user context in the request context,
// so that LocalContextFromHTTPRequest returns it. Its values are in r.Context() with any of the adaptors.
func HTTPHandlerWithContext(h http.Handler) fiber.Handler {
	handler := requesthold.NewEndpointHandler(h)
	return func(c fiber.Ctx) error {
		// Store the Fiber user context (c.Context()) in the fasthttp request context
		// so adapted net/http handlers can retrieve it via adaptor.LocalContextFromHTTPRequest(r)
		c.RequestCtx().SetUserValue(localContextKey, c.Context())

		return serveRouted(c, handler)
	}
}

// serveRouted runs handler on the routed request line (see wiretarget.Serve).
func serveRouted(c fiber.Ctx, handler fasthttp.RequestHandler) error {
	if err := bufferBodyStream(c); err != nil {
		return err
	}
	offer := offerRoute(c)
	outcome := wiretarget.Serve(c, handler)
	requesthold.Withdraw(c.RequestCtx())
	if err := offer.Failure(); err != nil { // the handler panicked
		return err
	}
	switch outcome {
	case wiretarget.BadRequest: // as net/http's server answers a "%" that begins no escape
		return fiber.ErrBadRequest
	case wiretarget.NotFound:
		return fiber.ErrNotFound
	default:
		return nil
	}
}

// offerRoute leaves c.Context() and the route c runs, its path as the pattern and its params as the path values, for
// the net/http handler about to run on the request (see requesthold.Offer), and returns the offer.
func offerRoute(c fiber.Ctx) *requesthold.Context {
	var (
		pattern string
		names   []string
	)
	if route := currentRoute(c); route != nil {
		pattern, names = route.Path, route.Params
	}
	return requesthold.Offer(c, c.App(), pattern, names, appconfig.Of(c.App()).UnescapePath)
}

// offerParams is offerRoute for a middleware, which is given no pattern: the route that serves the request is not
// chosen yet, as for a middleware in front of a ServeMux.
func offerParams(c fiber.Ctx) *requesthold.Context {
	var names []string
	if route := currentRoute(c); route != nil {
		names = route.Params
	}
	return requesthold.Offer(c, c.App(), "", names, appconfig.Of(c.App()).UnescapePath)
}

// currentRoute returns the route c runs, or nil for a context that runs none, for which Route would build one out of
// the request path.
func currentRoute(c fiber.Ctx) *fiber.Route {
	if c.Matched() || c.IsMiddleware() {
		return c.Route()
	}
	return nil
}

// bufferBodyStream applies BodyLimit to a streamed body, which fasthttpadaptor would read whatever its size.
func bufferBodyStream(c fiber.Ctx) error {
	req := c.Request()
	if !req.IsBodyStream() {
		return nil
	}
	// The server's limit is BodyLimit; Config() would copy the whole struct per request.
	if err := bodystream.Buffer(req, c.App().Server().MaxRequestBodySize); err != nil {
		var fe *fiber.Error
		switch {
		case errors.Is(err, fasthttp.ErrBodyTooLarge):
			return fiber.ErrRequestEntityTooLarge
		case errors.Is(err, os.ErrDeadlineExceeded): // the upload has stalled
			return fiber.ErrRequestTimeout
		case errors.As(err, &fe): // a stream that fails with a status keeps it
			return fe
		}
		return fiber.ErrBadRequest
	}
	return nil
}

// LocalContextFromHTTPRequest extracts the Fiber user context previously stored into r.Context() by the adaptor.
func LocalContextFromHTTPRequest(r *http.Request) (context.Context, bool) {
	if r == nil {
		return nil, false
	}

	ctx, err := r.Context().Value(localContextKey).(context.Context)
	return ctx, err
}

// ConvertRequest converts a fiber.Ctx to a http.Request.
// forServer should be set to true when the http.Request is going to be passed to a http.Handler.
//
// The request is built from the path the router matched (see
// wiretarget.Routed), which the request line is set to; the returned request's
// URL and RequestURI alias that line's storage, as they do in fasthttpadaptor,
// so it is left in place. A routed path fasthttp would read as an authority
// rather than a path (see wiretarget.ParsesAsPath) is answered with
// fiber.ErrBadRequest instead of being set, since the request's host would
// then be read out of it; so is one holding a forged escape (see
// wiretarget.HasForgedEscape), which URL.Path would decode into a segment the
// router never matched, and one holding a "%" that begins no escape (see
// wiretarget.HasStrayPercent), as net/http's server answers it: URL.Path
// would be the same for "/100%" and "/100%25", which the router keeps apart.
// A streamed body over the app's BodyLimit returns
// fiber.ErrRequestEntityTooLarge. The body is a copy. The lines of a repeated
// header are in the order they were received. The request is given what the request of an
// adapted handler is: the params of the route as path values, its path as
// the pattern unless c runs a middleware, and a context that answers with
// c.Locals as they are now, then with c.Context(), and that never ends.
//
// Call RemoveAll on the MultipartForm of the request once it has been parsed,
// as net/http's server does after a handler: nothing else removes its files.
func ConvertRequest(c fiber.Ctx, forServer bool) (*http.Request, error) {
	if wiretarget.StrayPercent(c) {
		return nil, fiber.ErrBadRequest
	}
	target := wiretarget.Routed(c)
	if !wiretarget.ParsesAsPath(target, c.Request().Header.Host()) || wiretarget.HasForgedEscape(target) {
		return nil, fiber.ErrBadRequest
	}
	if err := bufferBodyStream(c); err != nil {
		return nil, err
	}
	wiretarget.SetTarget(c, target)
	var req http.Request
	if err := fasthttpadaptor.ConvertRequest(c.RequestCtx(), &req, forServer); err != nil {
		return nil, err //nolint:wrapcheck // This must not be wrapped
	}
	if req.ContentLength != 0 { // -1 with trailers
		// An http.Transport may still send it once the handler has returned, and the next request overwrites the buffer.
		req.Body = io.NopCloser(bytes.NewReader(bytes.Clone(c.Request().Body())))
	}
	fieldname.OrderValues(c.Request(), req.Header)
	attachRoute(c, &req)
	return &req, nil
}

// attachRoute gives r, which ConvertRequest built of the request on c, what offerRoute and offerParams leave the
// request of an adapted handler (see requesthold.Attach): the params of the route c runs as path values, its path as
// the pattern unless c runs a middleware, and a context of c.Locals and c.Context().
func attachRoute(c fiber.Ctx, r *http.Request) {
	var (
		pattern string
		names   []string
	)
	if route := currentRoute(c); route != nil {
		names = route.Params
		if !c.IsMiddleware() {
			pattern = route.Path
		}
	}
	requesthold.Attach(c, r, pattern, names, appconfig.Of(c.App()).UnescapePath)
}

// CopyContextToFiberContext copies the values of context.Context to a fasthttp.RequestCtx.
// This function safely handles struct fields, using unsafe operations only when necessary for unexported fields.
//
// Deprecated: This function uses reflection and unsafe pointers; consider using explicit context passing.
func CopyContextToFiberContext(src any, requestContext *fasthttp.RequestCtx) {
	copyContextValues(src, requestContext, make(map[visitedContext]struct{}))
}

// visitedContext identifies a context already walked. The address alone would
// not: an embedded first field shares the address of the struct holding it, and
// context's own types nest that way.
type visitedContext struct {
	typ reflect.Type
	ptr uintptr
}

// copyContextValues walks the chain to its end, stopping only where it would
// repeat itself. A chain that points back at a context already walked is a
// cycle; depth cannot tell one from a legitimately deep middleware stack, whose
// outermost values a bound would silently drop. Every cycle runs through a
// pointer — a struct cannot contain itself by value — so remembering those is
// enough.
func copyContextValues(src any, requestContext *fasthttp.RequestCtx, seen map[visitedContext]struct{}) {
	if requestContext == nil {
		return
	}
	// The context the adaptor gave the request holds the locals the walk would copy back onto themselves, and
	// c.Context(), whose values are no locals.
	if requesthold.IsContext(src) {
		return
	}

	v := reflect.ValueOf(src)
	if !v.IsValid() {
		return
	}
	// Deref pointer chains
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return
		}
		visited := visitedContext{typ: v.Type(), ptr: v.Pointer()}
		if _, walked := seen[visited]; walked {
			return
		}
		seen[visited] = struct{}{}
		v = v.Elem()
	}
	t := v.Type()
	if t.Kind() != reflect.Struct {
		return
	}
	// Ensure addressable for safe unsafe-access of unexported fields
	if !v.CanAddr() {
		tmp := reflect.New(t)
		tmp.Elem().Set(v)
		v = tmp.Elem()
	}
	contextValues := v
	contextKeys := t

	var lastKey any
	for i := 0; i < contextValues.NumField(); i++ {
		reflectValue := contextValues.Field(i)
		reflectField := contextKeys.Field(i)

		if reflectField.Name == "noCopy" {
			break
		}

		// Avoid unsafe access for unexported fields; use safe reflection where possible
		if !reflectValue.CanInterface() {
			/* #nosec */
			reflectValue = reflect.NewAt(reflectValue.Type(), unsafe.Pointer(reflectValue.UnsafeAddr())).Elem()
		}

		switch reflectField.Name {
		case "key":
			lastKey = reflectValue.Interface()
			continue
		case "val":
			if lastKey != nil {
				requesthold.Lend(requestContext, lastKey, reflectValue.Interface())
				lastKey = nil
			}
			continue
		}

		// Any other context-typed field carries the parent chain; parents are
		// copied first, so a child's value for the same key wins.
		if parent, ok := contextOf(reflectValue); ok {
			copyContextValues(parent, requestContext, seen)
		}
	}
}

// contextOf returns the context a struct field holds, as an interface, a pointer or an embedded struct.
func contextOf(v reflect.Value) (context.Context, bool) {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return nil, false
		}
		if ctx, ok := reflect.TypeAssert[context.Context](v); ok {
			return ctx, true
		}
	case reflect.Struct:
		// A pointer's method set contains the value's, so the addressable form
		// answers for both receiver kinds; a value this walk cannot address
		// still answers for value receivers.
		val := v
		if v.CanAddr() {
			val = v.Addr()
		}
		if ctx, ok := reflect.TypeAssert[context.Context](val); ok {
			return ctx, true
		}
	default:
	}
	return nil, false
}

// framingHeaders delimit and address the message rather than describe what it
// carries, and are excluded from the snapshot and the clear: the wrapped
// middleware sees a copy, so clearing one corrupts the body still being read.
//
// Connection is not among them. It frames the hop rather than the body, and
// naming which fields are hop-by-hop is something middleware rewrites — dropping
// that edit left the handler reading the client's own list. fasthttp re-derives
// its close flag when the line is written back, so the round trip keeps it.
// Cookie is one line for all the cookies, which are kept or replaced apart.
var framingHeaders = [...]string{
	fiber.HeaderHost,
	fiber.HeaderContentLength,
	fiber.HeaderTransferEncoding,
	fiber.HeaderCookie,
}

// addLine adds a field as it is, where Add would drop it or take it apart. An empty one is left out.
func addLine(h *fasthttp.RequestHeader, name, value string) {
	if value == "" {
		return
	}
	h.DisableSpecialHeader()
	h.Add(name, value)
	h.EnableSpecialHeader()
}

// headerPair is one owned copy of a header line taken from the converted
// net/http request.
type headerPair struct {
	key   string
	value string
}

// snapshotHeaders copies the non-framing headers of the converted request into
// owned strings. fasthttpadaptor builds r.Header with b2s, so its keys and values
// alias buffers the fiber header owns — writing back in place corrupted them.
func snapshotHeaders(h http.Header) []headerPair {
	// One entry per field line, not per name: len(h) regrows the slice for
	// every multi-valued header, which is what these tend to be.
	lines := 0
	for _, vals := range h {
		lines += len(vals)
	}

	pairs := make([]headerPair, 0, lines)
	for key, vals := range h {
		if isFramingHeader(key) {
			continue
		}
		ownedKey := strings.Clone(key)
		for _, v := range vals {
			pairs = append(pairs, headerPair{key: ownedKey, value: strings.Clone(v)})
		}
	}
	return pairs
}

// cookieLines returns the Cookie lines of h, also those that a middleware has stored under another spelling of the name.
func cookieLines(h http.Header) []string {
	lines := slices.Clip(h[fiber.HeaderCookie])
	for key, vals := range h {
		if key != fiber.HeaderCookie && utils.EqualFold(key, fiber.HeaderCookie) {
			lines = append(lines, vals...)
		}
	}
	return lines
}

// clearCopiedHeaders deletes every non-framing header from the fiber request so
// the copy that follows rebuilds the set as the wrapped middleware left it.
// Set-then-Add cannot: Set replaces only the first entry, and removals never did.
func clearCopiedHeaders(req *fasthttp.Request) {
	fhdr := &req.Header
	// Not sized from fhdr.Len(): that counts by walking every header, so
	// pre-sizing would traverse them twice — and the walk also joins the
	// cookies into one line, on a per-request path.
	var (
		removed []string
		over    bool
	)
	// Trailer fields first: All never names them, and deleting Trailer would move
	// them into the header section, where r.Header.Del never reached them.
	for _, key := range fhdr.PeekTrailerKeys() {
		removed = append(removed, string(key))
	}
	for key := range fhdr.All() {
		name := utils.UnsafeString(key)
		if isFramingHeader(name) {
			continue
		}
		// A client chooses how many names there are, and n Dels cost n*n/2 comparisons.
		if over = len(removed) >= maxClearedNames; over {
			break
		}
		// Repeated names are Del'd repeatedly; Del removes every line at once, so
		// the second finds nothing. Skipping it costs more — a slices.Contains scan
		// measured 17% slower at twenty headers and 61% at a hundred.
		removed = append(removed, string(key))
	}

	if over {
		resetCopiedHeaders(req)
		return
	}
	for _, name := range removed {
		fhdr.Del(name)
	}
}

// resetCopiedHeaders is clearCopiedHeaders in one pass, as fieldname.ClearTrailers is for a trailer section: the
// header is reset, and the request line and the framing headers are put back.
func resetCopiedHeaders(req *fasthttp.Request) {
	h := &req.Header
	tmp := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(tmp)
	saved := &tmp.Header
	h.CopyTo(saved)
	// Reset empties the received block, which the forwarding order is read from.
	if raw := h.RawHeaders(); len(raw) > 0 {
		block := slices.Clone(raw)
		fieldname.SetReceived(req, &block)
	}

	// Reset clears the setting.
	disabled := h.NormalizingDisabled()
	h.Reset()
	if disabled {
		h.DisableNormalizing()
	}
	h.SetMethodBytes(saved.Method())
	h.SetRequestURIBytes(saved.RequestURI())
	h.SetProtocolBytes(saved.Protocol())
	if length := saved.ContentLength(); length < 0 {
		// The Transfer-Encoding line this adds is not the stored one, which follows.
		h.SetContentLength(length)
		h.Del(fiber.HeaderTransferEncoding)
	}
	for k, v := range saved.All() {
		switch name := utils.UnsafeString(k); {
		case !isFramingHeader(name):
			// Cleared: the copy that follows rebuilds it.
		case utils.EqualFold(name, fiber.HeaderTransferEncoding), utils.EqualFold(name, fiber.HeaderCookie):
			addLine(h, name, utils.UnsafeString(v))
		default:
			h.AddBytesKV(k, v)
		}
	}
}

func isFramingHeader(name string) bool {
	for _, h := range framingHeaders {
		if utils.EqualFold(name, h) {
			return true
		}
	}
	return false
}

// HTTPMiddleware wraps net/http middleware to fiber middleware. The Fiber handlers behind it run after the middleware
// has returned, so what it does around its call to next (a deferred recover, a replaced r.Body, a deadline) misses them.
// The context of its request lasts until they have returned as well.
func HTTPMiddleware(mw func(http.Handler) http.Handler) fiber.Handler {
	// Built once, as under net/http: a middleware can keep its state there, such as the counters of a rate limiter.
	id := new(requesthold.Middleware)
	handler := requesthold.NewFastHTTPHandler(mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next := requesthold.Next(id, w, r)
		if next == nil {
			log.Error("adaptor: a net/http middleware called next with neither the ResponseWriter nor the context of its request")
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		next.ServeHTTP(w, r)
	})))
	return func(c fiber.Ctx) error {
		var (
			mu              sync.Mutex
			next            bool
			connectionClose bool
			returned        bool
		)
		nextHandler := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if returned {
				// The middleware flushed or hijacked before calling next, so the
				// Fiber context is no longer ours.
				return
			}
			next = true

			freq := c.Request()
			fhdr := &freq.Header

			// Snapshot before mutating: fasthttpadaptor fills r.Header with b2s views
			// into fhdr's storage, so every Set, Del or SetHost below rewrites bytes the
			// remaining entries point at. The method/URI/host writes follow for that.
			pairs := snapshotHeaders(r.Header)
			// Rewritten in buffers of its own: a value read before the middleware, keyauth's token say, keeps its bytes.
			fieldname.Detach(fhdr)

			fhdr.SetMethod(r.Method)
			// r.Host is a view of the URI's host, which SetRequestURI makes
			// fasthttp parse again, from the Host header for a target that is
			// a path: copy it first, or the host written back below is the
			// header's rather than the one r carried.
			var hostBuf [64]byte
			host := append(hostBuf[:0], r.Host...)
			// A rewrite of r.URL (http.StripPrefix) leaves RequestURI untouched; route the URL.
			requestURI := r.RequestURI
			rewritten, given := false, ""
			if r.URL != nil {
				if uri := r.URL.RequestURI(); uri != "" && uri != requestURI {
					requestURI, rewritten = uri, true
					path, _, _ := bytes.Cut(fhdr.RequestURI(), []byte{'?'})
					given = string(path)
				}
				// As in requestTarget. An Opaque that begins with "//" is the one that asks for an absolute URL.
				if requestURI[0] != '/' && !strings.HasPrefix(r.URL.Opaque, "//") {
					requestURI = "/" + requestURI
				}
			}
			// Most middleware changes neither. An earlier handler may have set another Host header than the URI has.
			newHost := !bytes.Equal(host, freq.URI().Host())
			if newHost || requestURI != string(fhdr.RequestURI()) {
				// The Host header goes first: a target that begins with "//" is a path read with it, which the
				// rewrite may have left holding "://" (wiretarget.RestoreTarget reads it as one, as Reset does).
				if newHost {
					fhdr.SetHostBytes(host)
				}
				wiretarget.RestoreTarget(c.RequestCtx(), requestURI)
				freq.URI().SetHostBytes(host)
			}
			// Only a genuine rewrite re-routes. The decoded path differs from the raw
			// one for every escaped or non-canonical request, and overriding it there
			// re-buckets the tree, resuming the chain past middleware that already ran.
			if rewritten {
				// Not compared with c.Path() alone, which may hold raw bytes that the line given to the middleware has escaped.
				if path := cmp.Or(string(freq.URI().PathOriginal()), "/"); path != given && path != c.Path() {
					c.Path(path)
				}
			}

			// fasthttp does not read each cookie of the line again, so the cookies stay as they are unless the line has changed.
			if cookies := strings.Join(cookieLines(r.Header), "; "); cookies != string(fhdr.Peek(fiber.HeaderCookie)) {
				cookies = utils.CopyString(cookies)
				fhdr.DelAllCookies()
				addLine(fhdr, fiber.HeaderCookie, cookies)
			}
			clearCopiedHeaders(freq)
			// Connection lives in a slot of its own, so a second Add replaces the
			// first rather than appending: net/http represents a combined value as
			// several entries, and ["keep-alive", "X-Internal"] arrived as
			// "X-Internal" alone — dropping the token that marks a field hop-by-hop,
			// which a proxy downstream would then forward. ["close", …] lost the
			// close signal the same way. A recipient may combine field lines with
			// commas (RFC 9110 §5.3), so they are joined and set once.
			var connection []string
			for _, p := range pairs {
				if utils.EqualFold(p.key, fiber.HeaderConnection) {
					connection = append(connection, p.value)
					continue
				}
				fhdr.Add(p.key, p.value)
			}
			if len(connection) > 0 {
				joined := strings.Join(connection, ", ")
				fhdr.Set(fiber.HeaderConnection, joined)
				// RFC 9110 Section 7.6.1 matches connection options
				// case-insensitively.
				if headerlist.ContainsFold(joined, "close") {
					// Set raises fasthttp's request flag for a close token anywhere
					// in the list and keeps the complete list for Peek, which is how
					// a proxy downstream learns what to strip. The server read that
					// flag before calling the handler, though, so the instruction is
					// carried separately and moved to the response below.
					connectionClose = true
				}
			}
			CopyContextToFiberContext(r.Context(), c.RequestCtx())
		})

		// The middleware reads the path the router matched (see
		// wiretarget.Routed), not the request line as it arrived: a guard on
		// r.URL.Path has to see the "/admin/x" that "/a/../admin/x" was routed
		// as. Escaped slashes are handed on, in r.URL.RawPath, so a Fiber
		// route behind the middleware still receives its "%2F". A path
		// fasthttp would read as an authority rather than a path (see
		// wiretarget.ParsesAsPath) is refused: set as the request line, it
		// would become the host of both the net/http request and the Fiber
		// request behind the middleware. So is a path holding a forged
		// escape (see wiretarget.HasForgedEscape), which URL.Path would
		// decode into a segment the router never matched, and one holding a
		// "%" that begins no escape (see wiretarget.HasStrayPercent), as
		// net/http's server answers it.
		if wiretarget.StrayPercent(c) {
			return fiber.ErrBadRequest
		}
		target := wiretarget.Routed(c)
		if !wiretarget.ParsesAsPath(target, c.Request().Header.Host()) || wiretarget.HasForgedEscape(target) {
			return fiber.ErrBadRequest
		}
		if err := bufferBodyStream(c); err != nil {
			return err
		}
		wiretarget.SetTarget(c, target)
		// A middleware that flushes keeps running after this handler returned, so it is held like the
		// handlers are (see requesthold).
		offer := offerParams(c)
		// As under net/http, what the middleware tied to its context, a transaction say, lasts for what runs behind next.
		offer.Share()
		defer offer.Release()
		offer.SetNext(id, nextHandler)
		err := offer.Run(c.RequestCtx(), handler)

		mu.Lock()
		returned = true
		ranNext, closeConnection := next, connectionClose
		mu.Unlock()

		if err != nil { // the middleware panicked: the handlers behind it do not run
			return err
		}

		if ranNext {
			err = c.Next()
		}

		// A handler timeout.New gave up on may still write the response, and the timeout response closes the
		// connection by itself.
		if closeConnection && !answer.Of(c.IsAbandoned(), c.RequestCtx()).TimedOut() {
			// The close instruction has to go on the response to have any effect:
			// fasthttp stores the request flag before calling the handler and never
			// reads it again, whereas the response flag is what the server consults
			// once the handler returns.
			//
			// Applied on the way out, because a single flag stands for the whole
			// response and the downstream chain can clear it: a handler resetting
			// the response, or setting a Connection value of its own, left the
			// connection reused despite the rewrite that asked for it to close.
			c.Response().Header.SetConnectionClose()
		}
		return err
	}
}

// FiberHandler wraps fiber handler to net/http handler
func FiberHandler(h fiber.Handler) http.Handler {
	return FiberHandlerFunc(h)
}

// FiberHandlerFunc wraps fiber handler to net/http handler func
func FiberHandlerFunc(h fiber.Handler) http.HandlerFunc {
	return handlerFunc(fiber.New(), h)
}

// FiberApp wraps fiber app to net/http handler func
func FiberApp(app *fiber.App) http.HandlerFunc {
	return handlerFunc(app)
}

// requestTarget is the request line net/http writes for r, as Request.write
// spells it: URL.RequestURI(), except for a CONNECT request whose URL has no
// path. net/http reads and writes such a request in the authority form,
// keeping the target in URL.Host, and URL.RequestURI() reads "/" for it; the
// line is then the authority, from URL.Opaque or the host, so a Fiber CONNECT
// route sees the host the request names rather than "/".
func requestTarget(r *http.Request) string {
	if r.URL == nil {
		return ""
	}
	if r.Method != http.MethodConnect || r.URL.Path != "" {
		target := r.URL.RequestURI()
		// fasthttp reads a path without its leading slash, as http.StripPrefix("/api/", h) leaves one, as an absolute URL.
		if r.URL.Opaque == "" && target != "*" && target[0] != '/' {
			target = "/" + target
		}
		return target
	}
	if r.URL.Opaque != "" {
		return r.URL.Opaque
	}
	if r.Host != "" {
		return r.Host
	}
	return r.URL.Host
}

// routedRequestURI returns the request line Fiber routes for r. It is
// r.RequestURI as net/http received it, so Fiber routes the bytes the client
// sent, a raw "/über" or "/a|b" included, as it would served directly. Only
// when r.URL no longer says what that line says, because a handler in front
// rewrote it as http.StripPrefix does, or when there is no such line, as for a
// request built in code, is it the line net/http would write for r.URL (see
// requestTarget). The comparison decodes the received path, since r.URL holds
// it decoded and re-escapes it its own way.
func routedRequestURI(r *http.Request) string {
	if r.URL == nil {
		return r.RequestURI
	}
	if raw := r.RequestURI; raw != "" && raw[0] == '/' {
		rawPath, rawQuery, _ := strings.Cut(raw, "?")
		if r.URL.RawQuery == rawQuery && decodesTo(rawPath, r.URL.Path) {
			return raw
		}
		return requestTarget(r)
	}
	if fromURL := requestTarget(r); fromURL != "" && fromURL != r.RequestURI {
		return fromURL
	}
	return r.RequestURI
}

// hasAmbiguousDots reports whether net/http may resolve the dot segments of the path of target to another path than Fiber
// does, which decodes them and keeps empty segments. http.ServeMux takes one spelled with an escape for a name, and any
// for a CONNECT request, whose path it does not clean. URL.Path holds an escaped slash as a slash and path.Clean drops
// empty segments first, so a ".." behind either removes another segment there.
func hasAmbiguousDots(target string, connect bool) bool { //nolint:revive // connect is what the request is, no mode
	path, _, _ := strings.Cut(target, "?")
	if strings.IndexByte(path, '%') < 0 && !strings.Contains(path, "/.") {
		return false
	}
	name, dots := 0, 0 // the bytes of the segment, decoded, and how many of them are dots
	spelled := connect // the segment holds an escaped dot, or begins or ends at an escaped slash
	uneven := false    // an empty segment or an escaped slash came before
	for i := 1; i <= len(path); i++ {
		c, escaped := byte('/'), false // the end of path ends the last segment as a slash does
		if i < len(path) {
			c = path[i]
		}
		if c == '%' && i+2 < len(path) && isHex(path[i+1]) && isHex(path[i+2]) {
			c, escaped = fromHex(path[i+1])<<4|fromHex(path[i+2]), true
			i += 2
		}
		spelled = spelled || escaped && (c == '.' || c == '/')
		if c != '/' {
			name++
			if c == '.' {
				dots++
			}
			continue
		}
		if name == dots && (dots == 1 && spelled || dots == 2 && (spelled || uneven)) {
			return true
		}
		uneven = uneven || escaped || name == 0
		name, dots, spelled = 0, 0, escaped || connect
	}
	return false
}

// hasOpaqueTarget reports whether net/http read r's request line as an opaque URL, such as "http:admin/users",
// which leaves URL.Path empty and is no request target (RFC 9112 Section 3.2). CONNECT may carry its authority there.
func hasOpaqueTarget(r *http.Request) bool {
	return r.URL != nil && r.Method != http.MethodConnect && r.URL.Opaque != "" && r.URL.Opaque[0] != '/'
}

// decodesTo reports whether raw, a path whose escapes are well formed as
// net/http requires of a request line, percent-decodes to decoded.
func decodesTo(raw, decoded string) bool {
	j := 0
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == '%' && i+2 < len(raw) && isHex(raw[i+1]) && isHex(raw[i+2]) {
			c = fromHex(raw[i+1])<<4 | fromHex(raw[i+2])
			i += 2
		}
		if j >= len(decoded) || decoded[j] != c {
			return false
		}
		j++
	}
	return j == len(decoded)
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// fromHex returns the value of the hex digit c.
func fromHex(c byte) byte {
	switch {
	case c >= 'a':
		return c - 'a' + 10
	case c >= 'A':
		return c - 'A' + 10
	default:
		return c - '0'
	}
}

// readBody reads the body of r into the request of x, and returns its length, or the error with which Fiber's own server
// refuses a request whose body is over the limit or cannot be read.
func readBody(x *httpbridge.Exchange, r *http.Request, maxBodySize int64) (int64, error) {
	if r.ContentLength > maxBodySize {
		return r.ContentLength, fasthttp.ErrBodyTooLarge
	}
	// http.NoBody never yields any bytes, so skip the copy machinery
	// entirely for the (very common) bodyless request.
	if r.Body == http.NoBody {
		return 0, nil
	}
	limit := maxBodySize
	if limit < math.MaxInt64 {
		limit++
	}
	n, err := x.ReadBody(r, limit)
	if err == nil && n <= maxBodySize {
		return n, nil
	}
	x.Ctx.Request.ResetBody()
	if err == nil || errors.As(err, new(*http.MaxBytesError)) {
		err = fasthttp.ErrBodyTooLarge
	} else if errors.Is(err, os.ErrDeadlineExceeded) {
		err = fasthttp.ErrTimeout // over HTTP/2 it does not say that it is one of the connection
	}
	return r.ContentLength, err
}

func handlerFunc(app *fiber.App, h ...fiber.Handler) http.HandlerFunc {
	// App.Config returns the config by value, so read the body limit once at
	// construction instead of copying the whole 624-byte struct on every
	// request. Fiber only writes app.config in New. The error handler is
	// deliberately not cached: App.ErrorHandler resolves a mounted sub-app's
	// handler from the request path, and that lookup belongs per request.
	maxBodySize := int64(app.Config().BodyLimit)

	return func(w http.ResponseWriter, r *http.Request) {
		x := httpbridge.Acquire()
		defer x.Release(nil)
		fctx := &x.Ctx

		x.Begin(w, r, app.Server())
		target := routedRequestURI(r)
		var refusal error // why the app does not get the request, as Fiber's own server says it
		switch {
		// A target without a path is refused as fasthttp's server refuses it. So is a path whose dot segments a handler in front
		// may have read as another path, and over HTTP/2 a space or a method that is no token, which net/http lets through, and
		// a proxy would write into its request line.
		case hasOpaqueTarget(r), hasAmbiguousDots(target, r.Method == http.MethodConnect),
			r.ProtoMajor >= 2 && (strings.Contains(target, " ") || !fieldname.IsToken(utils.UnsafeBytes(r.Method))):
			target, refusal = "/", fiber.ErrBadRequest // "GET /" is what the middleware sees of a request line it cannot read
			fctx.Request.Header.SetMethod(fiber.MethodGet)
		// The next SetRequestURI (the proxy middleware, c.SendFile) would read a host that fasthttp's URI parser rejects as the
		// path "/". Of two types, code in front has read the first, and fasthttp keeps the last.
		case r.Host != "" && !x.ParsesHost(r.Host), httpbridge.HasTwoTypes(r):
			refusal = fiber.ErrBadRequest
		case app.Server().GetOnly && !fctx.IsGet() && !fctx.IsHead(): // which net/http's server does not know
			refusal = fasthttp.ErrGetOnly
		default:
		}

		bodyLength := int64(-1)                                                                      // of the body once it was read
		if r.Body != nil && refusal == nil && (r.Method != http.MethodConnect || r.ProtoMajor < 2) { // for which it is the tunnel
			bodyLength, refusal = readBody(x, r, maxBodySize)
			if refusal != nil && errorreplay.RefusedInFront(r.Context()) { // for its body, which an app in front has dropped
				bodyLength, refusal = -1, nil
			}
		}
		if !x.SetHeader(r, target, bodyLength) && refusal == nil {
			refusal = fasthttp.ErrSmallReadBuffer
		}
		x.SetContext(r)

		switch {
		case refusal != nil:
			// Handler prepares the app first: the error handler of a mounted app is looked up among those it collects.
			app.Handler()
			if handle := app.Server().ErrorHandler; handle != nil {
				handle(fctx, refusal)
			} else { // taken off by the application
				fctx.Error(refusal.Error(), fiber.StatusBadRequest)
			}
		case len(h) > 0:
			// New fiber Ctx
			ctx := app.AcquireCtx(fctx)
			defer app.ReleaseCtx(ctx)

			// Execute fiber Ctx
			err := h[0](ctx)
			if err != nil {
				_ = app.ErrorHandler(ctx, err) //nolint:errcheck // not needed
			}
			// As the request handler does once the handlers returned: a 205 goes out without content, and a 412 or 416
			// that SendFile, the static or the etag middleware answered goes out without the freshness written to it
			// since, such as a Cache-Control the handler set once SendFile returned. A handler a timeout gave up on may
			// still write the response, which is not read then, not even its status. net/http frames a 2xx to CONNECT.
			if !ctx.IsAbandoned() && finish.Needed(fctx.Response.StatusCode(), false) {
				finish.Response(fctx, false)
			}
		default:
			// Execute fasthttp Ctx though app.Handler
			app.Handler()(fctx)
		}

		x.Answer()
	}
}
