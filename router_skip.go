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
	// buckets holds the per-tree-bucket lookahead state, one entry per treeStack bucket key (union across methods)
	buckets map[int]*skipBucket
	// zeroBucket serves tree hashes with no bucket at all, mirroring next()'s treeStack miss
	zeroBucket *skipBucket
	// routeMethods is a method bitmask with at least one non-use route; only valid when methodMaskValid
	routeMethods uint64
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
	// methodMaskValid is true when routeMethods is trustworthy (len(RequestMethods) <= 64)
	methodMaskValid bool
}

// skipBucket holds one tree bucket's param/root/star candidates per method, with the
// bucket-0 fallback materialized at build time so a lookup never needs a second map access.
type skipBucket struct {
	// cands is indexed by method int
	cands [][]indexedRoute
	// paramMask has a bit per method with at least one candidate in cands
	paramMask uint64
	// indexed has a bit per method whose tree bucket carries a segIndex, which
	// finds the endpoint without going through a long list of candidates
	indexed uint64
}

// indexedRoute pairs a candidate route with its position in its tree bucket.
type indexedRoute struct {
	route *Route
	idx   int
}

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
	matchIndex int    // pre-resolved endpoint index for next()/nextCustom(), or -1
}

// buildSkipIndexes rebuilds app.skip from the route tree; called from buildTree.
func (app *App) buildSkipIndexes() {
	idx := skipRouteIndex{}
	for _, routes := range app.stack {
		if slices.ContainsFunc(routes, func(r *Route) bool { return r.use }) {
			idx.hasUse = true
			break
		}
	}

	// Masks are 64-bit; with more methods leave everything disabled, next() answers as usual.
	idx.methodMaskValid = len(app.config.RequestMethods) <= 64
	if !idx.methodMaskValid {
		app.skip = idx
		return
	}

	// 405-fallback prune mask; maintained even when SkipUnmatchedRoutes is off.
	for method := range app.config.RequestMethods {
		for _, route := range app.stack[method] {
			if !route.use {
				idx.routeMethods |= uint64(1) << method
				break
			}
		}
	}

	if app.config.SkipUnmatchedRoutes {
		idx.buildLookahead(app)
	}

	app.skip = idx
}

// buildLookahead fills the SkipUnmatchedRoutes lookahead indexes.
func (idx *skipRouteIndex) buildLookahead(app *App) {
	nMethods := len(app.config.RequestMethods)
	static := make(map[string]uint64)
	buckets := make(map[int]*skipBucket)
	hasParamUse := false

	getBucket := func(treeHash int) *skipBucket {
		b := buckets[treeHash]
		if b == nil {
			b = &skipBucket{cands: make([][]indexedRoute, nMethods)}
			buckets[treeHash] = b
		}
		return b
	}

	for method := range app.config.RequestMethods {
		bit := uint64(1) << method

		// Static endpoints match by exact compare against route.path, so keying by route.path is exact.
		for _, route := range app.stack[method] {
			if route.use {
				// param/wildcard middleware clobbers c.values on match
				if route.star || len(route.Params) > 0 {
					hasParamUse = true
				}
				continue
			}
			if route.mount || route.star || route.root || len(route.Params) > 0 {
				continue
			}
			static[route.path] |= bit
			// These routes match by exact string compare, so a candidate
			// detection path necessarily carries the same number of '/'.
			if n := strings.Count(route.path, "/"); n < 64 {
				idx.staticSlashes |= uint64(1) << n
			}
		}

		// Candidates come from the final buckets (post bucket-0 replication) so idx lines up with next()'s scan.
		for treeHash, bucket := range app.treeStack[method] {
			sb := getBucket(treeHash)
			for i, route := range bucket {
				if route.use || route.mount {
					continue
				}
				if route.root || route.star || len(route.Params) > 0 {
					sb.cands[method] = append(sb.cands[method], indexedRoute{route: route, idx: i})
					sb.paramMask |= bit
				}
			}
		}
	}

	zero := buckets[0]
	if zero == nil {
		zero = &skipBucket{cands: make([][]indexedRoute, nMethods)}
		buckets[0] = zero
	}

	// Materialize the per-method bucket-0 fallback: a method without a treeStack
	// bucket at this hash scans its bucket 0 in next(), so mirror that here.
	for treeHash, sb := range buckets {
		if treeHash == 0 {
			continue
		}
		for method := range app.config.RequestMethods {
			if _, ok := app.treeStack[method][treeHash]; ok {
				continue
			}
			sb.cands[method] = zero.cands[method]
			if len(zero.cands[method]) > 0 {
				sb.paramMask |= uint64(1) << method
			}
		}
	}

	for treeHash, sb := range buckets {
		for method, cands := range sb.cands {
			_, filter := app.treeIndex[method].lookup(treeHash)
			if len(cands) >= filterMinBucket && filter != nil && filter.index != nil {
				sb.indexed |= uint64(1) << method
			}
		}
	}

	idx.staticMethods = static
	idx.buckets = buckets
	idx.zeroBucket = zero
	idx.enabled = idx.hasUse
	idx.hasParamUse = hasParamUse
}

// resolveSkip decides 404/405/run-chain. values is scratch: param/wildcard
// middleware may overwrite it before the endpoint runs, so next() re-matches then.
func (app *App) resolveSkip(methodInt, treeHash, pathSlashes int, detectionPath, path string, values *[maxParams]string) skipResult {
	skip := &app.skip
	methodBit := uint64(1) << methodInt

	// Hashing detectionPath for the static index costs a pass over the whole
	// path, and static endpoints match by exact compare, so a differing '/'
	// count rules them all out before the map is touched. pathSlashes 0 means
	// the count was never computed, which stands the filter down.
	var staticMask uint64
	if pathSlashes == 0 || pathSlashes >= 64 || skip.staticSlashes&(uint64(1)<<pathSlashes) != 0 {
		staticMask = skip.staticMethods[detectionPath]
	}

	// Tier 1: a static endpoint matches this method.
	if staticMask&methodBit != 0 {
		return skipResult{decision: skipRunChain, matchIndex: -1}
	}

	// Single bucket lookup; an unknown tree hash falls back to bucket 0 like next() does.
	b, ok := skip.buckets[treeHash]
	if !ok {
		b = skip.zeroBucket
	}

	// Only the candidate scans below need the request's side of the filters, and
	// only an indexed bucket the rest of it, which skipCandidate then sets up.
	scan := routeScan{detectionPath: detectionPath, head: pathHeadWord(detectionPath)}

	// Tier 2: scan this method's parametric candidates.
	if i := app.skipCandidate(b, methodInt, treeHash, pathSlashes, path, values, &scan); i >= 0 {
		return skipResult{decision: skipRunChain, matchIndex: i}
	}

	// No param route reachable for any method: the static index alone decides 404 vs 405.
	if b.paramMask == 0 {
		if staticMask != 0 {
			return skipResult{decision: skipNotAllowed, allowMask: staticMask, matchIndex: -1}
		}
		return skipResult{decision: skipNotFound, matchIndex: -1}
	}

	// Cross-method scan to decide 405 vs 404; paramMask prunes methods without candidates.
	allow := staticMask
	for m := range app.config.RequestMethods {
		bit := uint64(1) << m
		if m == methodInt || allow&bit != 0 || b.paramMask&bit == 0 {
			continue
		}
		if app.skipCandidate(b, m, treeHash, pathSlashes, path, values, &scan) >= 0 {
			allow |= bit
		}
	}
	if allow != 0 {
		return skipResult{decision: skipNotAllowed, allowMask: allow, matchIndex: -1}
	}
	return skipResult{decision: skipNotFound, matchIndex: -1}
}

// skipCandidate returns the index of the first parametric endpoint of method that matches the request, in the tree
// bucket next() scans for treeHash, or -1 when there is none. The static ones are left to staticMethods: resolveSkip
// only asks about a method that has none for the path, so the static routes a scan of the whole bucket goes through do
// not match either.
func (app *App) skipCandidate(
	b *skipBucket, method, treeHash, pathSlashes int, path string, values *[maxParams]string, scan *routeScan,
) int {
	cands := b.cands[method]
	indexed := b.indexed&(uint64(1)<<method) != 0
	if indexed {
		cands = cands[:inlineCandidates] // as in next, a match among these is found sooner than the scan is set up
	}
	// Leading-byte filter first
	for _, cand := range cands {
		if !cand.route.prefixRejects(scan.head) && cand.route.match(scan.detectionPath, path, values, pathSlashes) {
			return cand.idx
		}
	}
	if !indexed {
		return -1
	}

	if scan.slash == 0 { // init always sets a bit
		scan.init(scan.detectionPath, scan.head, pathSlashes)
	}
	var pathPrint uint64 // an indexed bucket has no fingerprints to compare
	tree, filter := app.treeIndex[method].lookup(treeHash)
	return scan.endpoint(tree, filter, cands[inlineCandidates-1].idx+1, path, values, &pathPrint) // behind those tested above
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
// Allow header, or ErrNotFound when there are none. scan is the route scan
// next initialized, or nil when it initialized none.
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
func (app *App) methodNotAllowed(
	c *DefaultCtx, methodInt, treeHash int, detectionPath, path string, head uint64, pathSlashes int, scan *routeScan,
) error {
	exists := false
	methods := app.config.RequestMethods
	prune := app.skip.methodMaskValid
	routeMethods := app.skip.routeMethods
	// The methods for the Allow header, one bit per RequestMethods index, which
	// appendAllow adds once the loop is done. Where the methods do not fit a
	// mask (prune is false), each one is appended as it is found instead.
	var allow uint64
	// Where the scan meets its first filtered bucket here, it is set up in
	// this, which is declared outside the loop so that it stays on the stack.
	var lateScan routeScan
	for i := range methods {
		// Skip original method
		if methodInt == i {
			continue
		}
		// Methods with no non-use route can never add an Allow entry.
		if prune && routeMethods&(uint64(1)<<i) == 0 {
			continue
		}
		tree, filter := app.treeIndex[i].lookup(treeHash)
		if filter != nil {
			// A filtered bucket is walked as next walks one
			if scan == nil {
				scan = &lateScan
				scan.init(detectionPath, head, pathSlashes)
			}
			if scan.endpoint(tree, filter, 0, path, &c.values, &c.pathPrint) >= 0 {
				exists = true
				if prune {
					allow |= uint64(1) << i
				} else {
					c.Append(HeaderAllow, methods[i])
				}
			}
			continue
		}
		for _, route := range tree {
			// Skip use routes and routes the leading path bytes already rule out
			if route.use || route.prefixRejects(head) {
				continue
			}
			// Check if it matches the request path
			// No match, next route
			if route.match(detectionPath, path, &c.values, pathSlashes) {
				// We matched
				exists = true
				// Add method to Allow header
				if prune {
					allow |= uint64(1) << i
				} else {
					c.Append(HeaderAllow, methods[i])
				}
				// Break stack loop
				break
			}
		}
	}
	if exists {
		if allow != 0 {
			app.appendAllow(c, allow)
		}
		return ErrMethodNotAllowed
	}
	return ErrNotFound
}
