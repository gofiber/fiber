// ⚡️ Fiber is an Express inspired web framework written in Go with ☕️
// 🤖 GitHub Repository: https://github.com/gofiber/fiber
// 📌 API Documentation: https://docs.gofiber.io

package fiber

import (
	"math/bits"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3/internal/finish"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/utils/v2"
)

// skipRouteIndex holds precomputed unmatched-route indexes, rebuilt by buildSkipIndexes with the route tree.
type skipRouteIndex struct {
	// staticMethods maps a static endpoint's path to a method bitmask; nil unless SkipUnmatchedRoutes is on
	staticMethods map[string]uint64
	// staticSlashes has a bit per '/' count present among staticMethods' keys, so
	// resolveSkip can skip hashing the path when no static route could match it.
	// Counts >= 64 set no bit; requests that long take the unconditional path.
	staticSlashes uint64
	// enabled gates the fast path: SkipUnmatchedRoutes is on and middleware is registered
	// (without middleware next() already answers 404/405 cheaply)
	enabled bool
	// hasParamUse is true when any param/wildcard middleware exists; when false next() can reuse the lookahead's params
	hasParamUse bool
	// hasUse is true when any middleware exists; without it a request the server refused has no chain to replay
	hasUse bool
}

// maxMaskMethods is how many request methods the bitmasks of the router cover.
// With more, SkipUnmatchedRoutes does nothing, and an Allow header takes a scan
// for each method they leave out.
const maxMaskMethods = 64

// skipDecision is the outcome kind of the SkipUnmatchedRoutes lookahead.
type skipDecision int

const (
	skipRunChain   skipDecision = iota // run the normal chain
	skipNotFound                       // 404 without running the chain
	skipNotAllowed                     // 405; allowMask holds the methods
)

// skipResult is the outcome of the SkipUnmatchedRoutes lookahead.
type skipResult struct {
	decision   skipDecision
	allowMask  uint64 // methods for the Allow header (skipNotAllowed only)
	matchIndex int    // pre-resolved endpoint index for next(), or -1
}

// buildSkipIndexes rebuilds app.skip from the route stacks; called from buildTree.
func (app *App) buildSkipIndexes() {
	idx := skipRouteIndex{}
	for _, routes := range app.stack {
		if slices.ContainsFunc(routes, func(r *Route) bool { return r.use }) {
			idx.hasUse = true
			break
		}
	}

	if app.config.SkipUnmatchedRoutes && len(app.config.RequestMethods) <= maxMaskMethods {
		idx.buildLookahead(app)
	}

	app.skip = idx
}

// buildLookahead fills the SkipUnmatchedRoutes lookahead indexes.
func (idx *skipRouteIndex) buildLookahead(app *App) {
	idx.staticMethods = make(map[string]uint64)
	idx.enabled = idx.hasUse
	for method, routes := range app.stack {
		for _, route := range routes {
			switch {
			case route.use:
				// param/wildcard middleware clobbers c.values on match
				if route.star || len(route.Params) > 0 {
					idx.hasParamUse = true
				}
			case route.mount || route.root || route.star || len(route.Params) > 0:
				// the tree's masks tell where such an endpoint is
			default:
				// Static endpoints match by exact compare against route.path, so keying by route.path is exact,
				// and a candidate detection path necessarily carries the same number of '/'.
				idx.staticMethods[route.path] |= uint64(1) << method
				if n := strings.Count(route.path, "/"); n < 64 {
					idx.staticSlashes |= uint64(1) << n
				}
			}
		}
	}
}

// resolveSkip decides 404/405/run-chain. c.values is scratch: param/wildcard
// middleware may overwrite it before the endpoint runs, so next() re-matches then.
func (app *App) resolveSkip(c *DefaultCtx) skipResult {
	skip, tree := &app.skip, app.tree
	bucket := c.bucketIn(tree)
	methodBit := uint64(1) << c.methodInt

	// Hashing the detection path for the static index costs a pass over the
	// whole path, and static endpoints match by exact compare, so a differing
	// '/' count rules them all out before the map is touched.
	var staticMask uint64
	if n := c.slashes.count; n >= 64 || skip.staticSlashes&(uint64(1)<<n) != 0 {
		staticMask = skip.staticMethods[utils.UnsafeString(c.detectionPath)]
	}

	// Tier 1: a static endpoint matches this method.
	if staticMask&methodBit != 0 {
		return skipResult{decision: skipRunChain, matchIndex: -1}
	}

	// Tier 2: scan this method's bucket for an endpoint the static index does not have.
	dynamic := tree.masks[c.pathNumber].dynamic
	if dynamic&methodBit != 0 {
		if i := c.findEndpoint(bucket, 0, &c.values); i >= 0 {
			return skipResult{decision: skipRunChain, matchIndex: i}
		}
	}

	// Cross-method scan to decide 405 vs 404, of the methods with such an endpoint alone.
	allow := staticMask
	for left := dynamic &^ (methodBit | staticMask); left != 0; left &= left - 1 {
		method := bits.TrailingZeros64(left)
		if c.findEndpoint(tree.methods[method].bucket(c.pathNumber), 0, &c.values) >= 0 {
			allow |= uint64(1) << method
		}
	}
	if allow != 0 {
		return skipResult{decision: skipNotAllowed, allowMask: allow, matchIndex: -1}
	}
	return skipResult{decision: skipNotFound, matchIndex: -1}
}

// findEndpoint returns the index of the first endpoint (a non-use route) in
// bucket, at or after i, that matches the request, with its parameters written
// to values, or -1 when there is none.
func (c *DefaultCtx) findEndpoint(bucket *routeBucket, i int, values *[maxParams]string) int {
	routes, filter := bucket.routes, bucket.filter
	detectionPath, path := utils.UnsafeString(c.detectionPath), utils.UnsafeString(c.path)
	for ; i < len(routes); i++ {
		if filter != nil {
			if i = c.nextCandidate(filter, i, sigMiddleware); i >= len(routes) {
				break
			}
		}
		route := routes[i]
		if !route.prefixRejects(c.head) && !route.use && !route.mount && route.match(detectionPath, path, values, c.slashes) {
			return i
		}
	}
	return -1
}

// emitSkip answers the skipped 404/405 via the error handler. Takes *DefaultCtx so
// the Allow list appendAllow builds stays on the stack (interface dispatch allocates).
func (app *App) emitSkip(c *DefaultCtx, allowMask uint64, err error) {
	if allowMask != 0 {
		app.appendAllow(c, allowMask)
	}
	if catch := app.ErrorHandler(c, err); catch != nil && c.RequestCtx().LastTimeoutErrorResponse() == nil {
		_ = c.SendStatus(StatusInternalServerError) //nolint:errcheck // Always return nil
	}
	// As after the handlers: an error handler that answers with a 205 sends no content, and the response of a
	// request a timeout gave up on, which its handler may still write, is not read.
	if !c.IsAbandoned() && finish.Needed(c.fasthttp.Response.StatusCode(), c.sentConnect) {
		finish.Response(c.fasthttp, c.sentConnect)
	}
	if watching.Load() {
		watchResponse(c)
	}
}

// emitSkipCustom is the CustomCtx counterpart of emitSkip; Append allocates here. connect says
// that the client sent a CONNECT request.
func (app *App) emitSkipCustom(c CustomCtx, allowMask uint64, err error, connect bool) { //nolint:revive // flag-parameter: what the request was
	if allowMask != 0 {
		methods := app.config.RequestMethods
		for i := range methods {
			if allowMask&(uint64(1)<<i) != 0 {
				c.Append(HeaderAllow, methods[i])
			}
		}
	}
	if catch := app.ErrorHandler(c, err); catch != nil && c.RequestCtx().LastTimeoutErrorResponse() == nil {
		_ = c.SendStatus(StatusInternalServerError) //nolint:errcheck // Always return nil
	}
	if !c.IsAbandoned() && finish.Needed(c.RequestCtx().Response.StatusCode(), connect) {
		finish.Response(c.RequestCtx(), connect)
	}
	if watching.Load() {
		watchResponse(c)
	}
}

const (
	// allowBufLen is how long a list appendAllow joins without allocating; the
	// default RequestMethods all joined take 61 bytes.
	allowBufLen = 128
	// allowInline is how many methods appendAllow hands Append without allocating.
	allowInline = 16
)

// appendAllow adds the methods mask selects, in RequestMethods order, to the
// Allow header as Append adds them one at a time, but reads the response
// header and writes the field once for all of them. An Append per method did
// both for every method, and rebuilt the growing list each time.
//
// Without an Allow value yet, the usual case, it joins the list itself and
// sets it, which is what Append stores then. Otherwise it hands every method
// to one Append, which adds its values one at a time as the separate calls
// did. A custom context is still handed one Append per method, so an Append
// it overrides sees the same calls as before.
func (app *App) appendAllow(c *DefaultCtx, mask uint64) {
	methods := app.config.RequestMethods
	if existing, multiLine := peekJoinedResponseHeader(&c.fasthttp.Response.Header, HeaderAllow); len(existing) == 0 && !multiLine {
		var buf [allowBufLen]byte
		list := buf[:0]
		for m := mask; m != 0; m &= m - 1 {
			method := methods[bits.TrailingZeros64(m)]
			// Skipped as Append skips them
			if method == "" || headerlist.Contains(utils.UnsafeString(list), method) {
				continue
			}
			if len(list) > 0 {
				list = append(list, ", "...)
			}
			list = append(list, method...)
		}
		if len(list) > 0 {
			// Set copies the value, so it may point into buf.
			c.Set(HeaderAllow, utils.UnsafeString(list))
		}
		return
	}
	var inline [allowInline]string
	allow := inline[:0]
	for m := mask; m != 0; m &= m - 1 {
		allow = append(allow, methods[bits.TrailingZeros64(m)])
	}
	c.Append(HeaderAllow, allow...)
}

// methodNotAllowed answers for a request that no route of its method matched:
// ErrMethodNotAllowed, with the methods whose routes match it added to the
// Allow header, or ErrNotFound when there are none.
//
// It leaves c.indexRoute alone, which is a position in the routes of the
// request's own method: a middleware can call Next again, and with a position
// among the routes of another method it could run itself without end.
//
// It is kept out of next, whose route scan every request runs, so that next
// stays as small as that scan needs. It and appendAllow live in this file
// rather than between next and defaultRequestHandler in router.go: placed
// there, they moved the code of the matched-request path, which the default
// build then measured 10-15% slower in Benchmark_Router_Next_Default and
// Benchmark_Router_Handler. The difference is placement alone; with function
// order randomized (-ldflags=-randlayout) the two placements measure alike.
func (app *App) methodNotAllowed(c *DefaultCtx) error {
	tree, methods := c.tree, app.config.RequestMethods
	// The methods for the Allow header, one bit per RequestMethods index, which
	// appendAllow adds once the loop is done. A custom context is handed one at
	// a time, as every method is that does not fit the mask.
	var allow uint64
	collect := c.handlerCtx == nil && len(methods) <= maxMaskMethods
	exists := false
	endpoints := tree.masks[c.pathNumber].endpoints
	for i := range methods {
		if i == c.methodInt || (i < maxMaskMethods && endpoints&(uint64(1)<<i) == 0) ||
			c.findEndpoint(tree.methods[i].bucket(c.pathNumber), 0, &c.values) < 0 {
			continue
		}
		exists = true
		if collect {
			allow |= uint64(1) << i
		} else {
			c.ctxForHandlers().Append(HeaderAllow, methods[i])
		}
	}
	if !exists {
		return ErrNotFound
	}
	if collect {
		app.appendAllow(c, allow)
	}
	return ErrMethodNotAllowed
}
