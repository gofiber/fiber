// ⚡️ Fiber is an Express inspired web framework written in Go with ☕️
// 🤖 GitHub Repository: https://github.com/gofiber/fiber
// 📌 API Documentation: https://docs.gofiber.io

package fiber

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/gofiber/fiber/v3/internal/bodystream"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/finish"
	"github.com/gofiber/fiber/v3/internal/urlnorm"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/gofiber/utils/v2"
	"github.com/gofiber/utils/v2/simd"
	utilsstrings "github.com/gofiber/utils/v2/strings"
	"github.com/gofiber/utils/v2/swar"
	"github.com/valyala/fasthttp"
)

const (
	// filterMinBucket is the number of routes from which a bucket carries a
	// bucketFilter. The scan reaches the routes of a smaller bucket directly
	// sooner than it sets up the filter and calls out to it.
	filterMinBucket = 8

	// inlineCandidates is how many candidates a scan of a filtered bucket
	// tests as an unfiltered bucket's are before it sets up the filter. A hop
	// that its next route takes, as each hop of a middleware chain does, or
	// that steps over one route to it, as a chain registered between a
	// bucket's routes does, is over sooner than the filter is set up.
	inlineCandidates = 2

	// fingerprintMinBucket is the number of static routes from which a bucket
	// filter carries fingerprints; below it the leading-byte filter is cheaper
	// than a hash.
	fingerprintMinBucket = 8

	// fingerprintNone is even, so no route fingerprint equals it: the scan uses
	// it as the request fingerprint when no static route in the bucket is as
	// long as the path, which rejects them all without hashing.
	fingerprintNone = 2

	// 64-bit FNV-1a offset basis and prime, used by pathFingerprint.
	fingerprintBasis = 0xcbf29ce484222325
	fingerprintPrime = 0x100000001b3
)

// Router defines all router handle interface, including app and group router.
type Router interface {
	Use(args ...any) Router

	Get(path string, handler any, handlers ...any) Router
	Head(path string, handler any, handlers ...any) Router
	Post(path string, handler any, handlers ...any) Router
	Put(path string, handler any, handlers ...any) Router
	Delete(path string, handler any, handlers ...any) Router
	Connect(path string, handler any, handlers ...any) Router
	Options(path string, handler any, handlers ...any) Router
	Trace(path string, handler any, handlers ...any) Router
	Patch(path string, handler any, handlers ...any) Router
	Query(path string, handler any, handlers ...any) Router

	Add(methods []string, path string, handler any, handlers ...any) Router
	All(path string, handler any, handlers ...any) Router

	Group(prefix string, handlers ...any) Router

	Domain(host string) Router

	RouteChain(path string) Register
	Route(prefix string, fn func(router Router), name ...string) Router

	Name(name string) Router
}

// Route is a struct that holds all metadata for each registered handler.
//
//nolint:govet // fieldalignment: the router's scan dictates this order, see below
type Route struct { // betteralign:ignore - see below
	// ### important: always keep in sync with the copy method "app.copyRoute" and all creations of Route struct ###
	//
	// Field order is load-bearing. App.next scans a bucket of routes and
	// discards most of them, so the fields it needs to do that lead the struct
	// and a rejected candidate costs one cache line instead of touching the
	// whole thing. prefix/prefixMask come first because they alone reject the
	// common case; path, Params' length, the routing flags and routeParser's
	// slash bounds follow for the candidates that survive. Keep new routing
	// state up here and everything else below routeParser. (A bucket of
	// filterMinBucket routes or more is filtered on its scanHeads instead, and
	// only the candidates they let through are loaded.)

	prefix     uint64 // leading path bytes packed little-endian, see buildPrefixFilter
	prefixMask uint64 // covers the bytes of prefix that are known constants; 0 disables the filter

	path string // Prettified path

	Params []string `json:"params"` // Case-sensitive param keys

	// Data for routing
	use           bool // USE matches path prefixes
	mount         bool // Indicated a mounted app on a specific route
	star          bool // Path equals '*'
	root          bool // Path equals '/'
	autoHead      bool // Automatically generated HEAD route
	caseSensitive bool // Whether parameter matching is case-sensitive
	unescapePath  bool // Whether request routing decodes escaped slashes
	strictRouting bool // Whether request routing keeps trailing slashes

	routeParser routeParser // Parameter parser

	// id identifies the registration this route was created by and is shared
	// by its per-method copies, so one of them can be found again in another
	// method's tree (see routeIndexInTree). It never changes once assigned.
	id uint64
	// copies is the number of method stacks the registration filed a copy in.
	copies int

	Handlers []Handler `json:"-"` // Ctx handlers

	group *Group // Group instance. used for routes in groups

	// hosts are the patterns of the Domain routers the route was registered
	// through, outermost last; its handlers decline a hostname that fails one.
	hosts []domainMatcher

	// Public fields
	Method string `json:"method"` // HTTP method
	Name   string `json:"name"`   // Route's name
	//nolint:revive // Having both a Path (uppercase) and a path (lowercase) is fine
	Path string `json:"path"` // Original registered route path

	groupPrefix string
	groupName   string

	docHandlers []Handler

	// annotations is replaced on write and never changed in place, so copies may share it.
	annotations map[any]any
}

var (
	defaultGreedyParameterKeys    = []string{"*", "+"}
	preferredPlusGreedyParameters = []string{"+", "*"}
)

// routeTree is a flat, open-addressed index from a tree-path hash to the route
// bucket of a single HTTP method. It serves the request-time lookup that used
// to go through treeStack's map[int][]*Route, where hashing the key and walking
// the bucket group accounted for ~14% of a routed request in CPU profiles.
// Here the lookup is a multiply-shift plus a short linear probe, and a miss
// resolves to the globals bucket inline instead of costing a second lookup.
type routeTree struct {
	// hashes is a power-of-two sized probe table holding the tree-path hash of
	// each slot, 0 meaning free. It is kept apart from the buckets so a probe
	// walks 4 bytes per slot (16 per cache line) instead of a slice header.
	// nil when the method has no prefixed bucket and every request hits globals.
	hashes []int32
	// buckets is parallel to hashes and holds the routes of each occupied slot
	buckets [][]*Route
	// filters is parallel to buckets: each slot's filter, nil for a bucket
	// below filterMinBucket routes
	filters []*bucketFilter
	// globalFilter is the filter of globals
	globalFilter *bucketFilter
	// globals is the bucket for tree hash 0, which is also where misses go
	globals []*Route
	// positions maps each route of routes to its index, and ids each registration id
	// to its first route there that is no automatic HEAD route; built on first use
	positions map[*Route]int
	ids       map[uint64]int
	// routes is the method's stack this tree was built from, in registration order
	routes        []*Route
	positionsOnce sync.Once
	// mask is len(hashes)-1, used to wrap the probe
	mask uint32
	// shift is 32-log2(len(hashes)), so slot keeps the high bits of the
	// multiply. A fixed shift would cap the index at whatever it exposes and
	// leave larger tables with an unreachable upper half.
	shift uint32
}

// routeTreeHashMul is the golden-ratio constant used to spread tree hashes,
// whose low bits are just the third path byte, across the probe table.
const routeTreeHashMul = 0x9E3779B1

// buildRouteTree converts one method's tree-path buckets into a routeTree.
//
// It returns a pointer, and allocates rather than recycling the previous
// tables, so that publishing a rebuilt tree is a single pointer store. Holding
// the tree by value instead cost a five-word store, which let a reader pair the
// new hash table with the old buckets; recycling the tables let a reader see a
// cleared one and fall through to globals. Both were measurable — 24 wrong
// answers in 20k requests served across a RebuildTree loop, against 0 before
// the index existed — so this restores the parity that assigning treeStack's
// map pointer used to provide.
//
// The buckets are freshly allocated for each build so a published tree remains
// immutable while a request scans it. Publishing is still an unsynchronized
// store, however, so this does not make RebuildTree safe for concurrent use;
// RebuildTree's own doc states the contract.
func buildRouteTree(buckets map[int][]*Route) *routeTree {
	tree := &routeTree{globals: buckets[0]}
	tree.globalFilter = newBucketFilter(tree.globals)

	prefixed := len(buckets)
	if _, ok := buckets[0]; ok {
		prefixed--
	}
	if prefixed == 0 {
		return tree
	}

	// Keep the table at most half full: probes stay short, and a free slot is
	// always reachable, which is what terminates the loop in lookup.
	size := 8
	for size < prefixed*2 {
		size *= 2
	}

	tree.hashes = make([]int32, size)
	tree.buckets = make([][]*Route, size)
	tree.filters = make([]*bucketFilter, size)
	tree.mask = uint32(size - 1) //nolint:gosec // G115 - size is a small power of two
	// size is a power of two, so its trailing-zero count is log2(size).
	tree.shift = uint32(32 - bits.TrailingZeros32(uint32(size))) //nolint:gosec // G115 - size is a small power of two

	for hash, routes := range buckets {
		if hash == 0 {
			continue
		}
		i := tree.slot(hash)
		for tree.hashes[i] != 0 {
			i = (i + 1) & tree.mask
		}
		tree.hashes[i] = int32(hash) //nolint:gosec // G115 - tree hashes are 24-bit, built from three path bytes
		tree.buckets[i] = routes
		tree.filters[i] = newBucketFilter(routes)
	}

	return tree
}

// slot returns the probe start index for a tree-path hash.
//
// Fibonacci hashing: the multiply pushes the entropy of the low bytes up into
// the high bits, so the index has to be taken from the top. Shifting by a fixed
// amount and masking cannot do that -- it bounds the index by whatever the
// shift leaves, which for a table bigger than that bound makes the upper half
// unreachable as a probe start and collapses the lower half into a linear scan.
func (t *routeTree) slot(hash int) uint32 {
	return uint32(hash) * routeTreeHashMul >> t.shift //nolint:gosec // G115 - tree hashes are 24-bit, built from three path bytes
}

// lookup returns the route bucket for a tree-path hash, falling back to the
// globals bucket when that hash has no bucket of its own.
//
//nolint:nonamedreturns // the pair reads better named than by position
func (t *routeTree) lookup(hash int) (routes []*Route, filter *bucketFilter) {
	if hash == 0 || t.hashes == nil {
		return t.globals, t.globalFilter
	}

	want := int32(hash) //nolint:gosec // G115 - tree hashes are 24-bit, built from three path bytes
	for i := t.slot(hash); ; i = (i + 1) & t.mask {
		switch t.hashes[i] {
		case want:
			return t.buckets[i], t.filters[i]
		case 0:
			return t.globals, t.globalFilter
		}
	}
}

// URL generates a URL from the route path and parameters.
// This method fills in the route parameters with the provided values.
// Parameter matching respects the app's CaseSensitive configuration:
// case-insensitive by default, case-sensitive when CaseSensitive is true.
// Parameter values are percent-encoded using URL path-segment rules.
// A value the router would cut at the text following its named parameter, such as
// "a.b" for ":name" in ":name.:ext", returns ErrRouteNotRepresentable, and so do values
// of adjacent parameters the router would split elsewhere, such as "USD" in ":symbol:amount".
// Dot-containing values that form a dot-only path segment, and slashes that
// UnescapePath would decode outside a parameter's match, return ErrRouteNotRepresentable.
// With UnescapePath, a '%', '?' or '#' in the route path is percent-encoded; without
// it, no request reaches a route path holding a '?' or '#', so it returns
// ErrRouteNotRepresentable.
//
// Example:
//
//	app.Get("/user/:name/:id", handler).Name("user")
//	url, err := app.GetRoute("user").URL(Map{"name": "john", "id": "123"})
//	// Returns: "/user/john/123"
//
//nolint:gocritic // hugeParam: app.GetRoute returns a value, so URL must be callable on that value directly.
func (r Route) URL(params Map) (string, error) {
	if r.Path == "" {
		return "", ErrNotFound
	}

	return buildRouteURL(&r, params)
}

// buildRouteURL generates a URL from route segments and parameters.
// This shared helper is used by both Route.URL() and DefaultRes.getLocationFromRoute()
// to ensure consistent URL generation behavior across APIs. Substituted values
// are encoded as path segments before they enter the composed URL. Greedy
// parameters keep literal slashes because they match path tails rather than one
// segment.
//
// Parameter resolution uses a deterministic three-step lookup:
//  1. Exact key match on segment.ParamName
//  2. Case-insensitive fallback picking the lexicographically-smallest matching key (when !caseSensitive)
//  3. Greedy parameter fallback for wildcard (*) and plus (+) parameters
func buildRouteURL(route *Route, params Map) (string, error) {
	// No relative URL names such a route. Two leading slashes open an authority,
	// so "//internal" resolves to the host "internal" rather than a path here,
	// and one leading slash reaches a different route. Say so instead of
	// composing either.
	//
	// Judged after the parser's own input handling, since that is what a client
	// applies to whatever is composed: a tab, CR or LF is deleted anywhere in the
	// URL, and a run of controls or spaces is stripped from either end. So a
	// route registered at "/\t/internal" reads as "//internal", and one at
	// "/internal " — reachable through "/internal%20" under UnescapePath — reads
	// as "/internal", a different route. No URL names either.
	normalized := urlnorm.AsBrowserReads(route.Path)
	if normalized != route.Path || urlnorm.LeadingSlashes(normalized) > 1 {
		return "", ErrRouteNotRepresentable
	}

	if len(route.routeParser.segs) == 0 {
		return urlnorm.RootedPath(route.Path), nil
	}

	buf := make([]byte, 0, 128) // stays on the stack unless the path is longer
	checkDotSegments := false
	adjacentParams := false

	for i, segment := range route.routeParser.segs {
		if !segment.IsParam {
			// constEscapes keeps the scan off the path of routes whose constants
			// hold none of these bytes.
			if route.routeParser.constEscapes && strings.ContainsAny(segment.Const, "%?#") {
				if route.unescapePath {
					// The router decodes the path before comparing it with the
					// constant, so the constant is written as its escape.
					buf = appendRouteConstEscape(buf, segment.Const)
					continue
				}
				// The router keeps %3F and %23 encoded, so no request path holds
				// the '?' or '#' of the constant, and a raw one would end the path.
				// It also rewrites other escapes before comparing, so a constant
				// holding an escape it rewrites can't be matched either.
				if strings.ContainsAny(segment.Const, "?#") || !route.constSurvivesNormalization(segment.Const) {
					return "", ErrRouteNotRepresentable
				}
			}
			buf = append(buf, segment.Const...)
			continue
		}

		adjacentParams = adjacentParams || (i > 0 && route.routeParser.segs[i-1].IsParam)

		if val, found := route.urlParam(segment, params); found {
			value := utils.ToString(val)
			if !checkDotSegments {
				if segment.IsGreedy {
					checkDotSegments = strings.IndexByte(value, '.') >= 0
				} else {
					// Its slashes get escaped, so it stays inside one segment and only
					// "." or ".." can be or complete a dot segment.
					checkDotSegments = value == "." || value == ".."
				}
			}
			if route.unescapePath && strings.IndexByte(value, '/') >= 0 {
				if route.slashLeavesParam(segment, value) {
					return "", ErrRouteNotRepresentable
				}
				// A slash in the value can split a constant dot into its own segment.
				checkDotSegments = true
			}
			if segment.IsGreedy {
				buf = utils.AppendPathSegmentsEscape(buf, value)
				continue
			}
			start := len(buf)
			buf = utils.AppendPathEscape(buf, value)
			if route.valueSplitsParam(segment, value, buf[start:]) {
				return "", ErrRouteNotRepresentable
			}
		}
	}

	if checkDotSegments && route.urlHasDotSegment(buf) {
		return "", ErrRouteNotRepresentable
	}
	location := urlnorm.RootedPath(string(buf))
	if adjacentParams && !route.paramsRoundTrip(location, params) {
		return "", ErrRouteNotRepresentable
	}
	return location, nil
}

// urlParam looks up the value params holds for segment, as described at buildRouteURL.
func (r *Route) urlParam(segment *routeSegment, params Map) (any, bool) {
	// Prefer an exact parameter name match
	val, found := params[segment.ParamName]
	if !found && !r.caseSensitive {
		// Fall back to a case-insensitive match using a deterministic winner
		var matchedKey string
		for key := range params {
			if utils.EqualFold(key, segment.ParamName) && (!found || key < matchedKey) {
				matchedKey = key
				found = true
			}
		}
		if found {
			val = params[matchedKey]
		}
	}

	// For greedy parameters, fall back to generic greedy keys
	if !found && segment.IsGreedy {
		for _, greedyKey := range preferredGreedyParameters(segment.ParamName) {
			if val, found = params[greedyKey]; found {
				break
			}
		}
	}
	return val, found
}

// paramsRoundTrip reports whether the router reads the values of params back from location.
// A parameter directly before another one takes a single byte, and an optional one may yield it.
func (r *Route) paramsRoundTrip(location string, params Map) bool {
	pathBytes := []byte(location)
	if r.unescapePath {
		pathBytes = unescapePath(pathBytes)
	} else {
		pathBytes = unescapeSafePath(pathBytes)
	}
	path := utils.UnsafeString(pathBytes)
	detectionPath := path
	if !r.caseSensitive {
		detectionPath = utilsstrings.ToLower(path)
	}
	if !r.strictRouting {
		detectionPath = cmp.Or(utils.TrimRight(detectionPath, slashDelimiter), "/")
	}

	var matched [maxParams]string
	if !r.routeParser.getMatch(detectionPath, path, &matched, r.use) {
		return false
	}

	i := 0
	for _, segment := range r.routeParser.segs {
		if !segment.IsParam {
			continue
		}
		want := ""
		if val, found := r.urlParam(segment, params); found {
			want = utils.ToString(val)
		}
		if segment.IsGreedy && segment.IsLast && !r.strictRouting {
			// The router drops these slashes for every wildcard, which says nothing about the split.
			want = utils.TrimRight(want, slashDelimiter)
		}
		if !r.unescapePath {
			// The router matches and returns the value as escaped in the URL.
			if segment.IsGreedy {
				want = string(utils.AppendPathSegmentsEscape(nil, want))
			} else {
				want = string(utils.AppendPathEscape(nil, want))
			}
		}
		if matched[i] != want {
			return false
		}
		i++
	}
	return true
}

// appendRouteConstEscape appends the route constant c, writing '%', '?' and '#' as
// their escapes: a raw '%' would start an escape that UnescapePath decodes, and a
// raw '?' or '#' would end the path. The router decodes all three back to c.
func appendRouteConstEscape(dst []byte, c string) []byte {
	for i := range len(c) {
		switch c[i] {
		case '%':
			dst = append(dst, "%25"...)
		case '?':
			dst = append(dst, "%3F"...)
		case '#':
			dst = append(dst, "%23"...)
		default:
			dst = append(dst, c[i])
		}
	}
	return dst
}

// constSurvivesNormalization reports whether a request path can hold the
// route constant c. Without UnescapePath the router decodes escapes of
// unreserved bytes and uppercases the hex of the others (see unescapeSafePath)
// before comparing.
func (r *Route) constSurvivesNormalization(c string) bool {
	n := utils.UnsafeString(unescapeSafePath([]byte(c)))
	if r.caseSensitive {
		return n == c
	}
	return utils.EqualFold(n, c)
}

// slashLeavesParam reports whether a decoded slash in value ends up outside the parameter.
// It mirrors the slash-consuming branches of findParamLen, including adjacent parameters
// (which consume exactly one byte) and single-byte non-slash terminators. An optional
// parameter does not consume a slash before a single-byte terminator, so a decoded slash in
// its value always leaves the parameter and the route cannot be expressed as a URL.
func (*Route) slashLeavesParam(segment *routeSegment, value string) bool {
	return !segment.IsGreedy &&
		(segment.IsLast || (segment.IsOptional && len(segment.ComparePart) == 1) ||
			(segment.Length == 1 && len(value) > 1) ||
			(segment.Length != 1 && (segment.BeforeWildcard || len(segment.ComparePart) != 1 || segment.ComparePart[0] == slashDelimiter)))
}

// valueSplitsParam reports whether the router would end the parameter inside its
// value, at an earlier occurrence of the text that terminates it. Without
// UnescapePath the router matches value as escaped in the URL. Greedy, last and
// adjacent parameters end by other rules and are not checked.
func (r *Route) valueSplitsParam(segment *routeSegment, value string, escaped []byte) bool {
	if segment.IsLast || segment.Length != 0 || segment.ComparePart == "" {
		return false
	}
	if !r.unescapePath {
		value = utils.UnsafeString(escaped)
	}
	// Without its first byte in value, in either case, the terminator cannot start
	// early. Checked before ToLower, which allocates for an uppercase letter.
	first := segment.ComparePart[:1]
	if !strings.Contains(value, first) && !strings.Contains(value, utilsstrings.ToUpper(first)) {
		return false
	}
	if !r.caseSensitive {
		value = utilsstrings.ToLower(value)
	}
	if segment.BeforeWildcard {
		// the wildcard's value may start with a '/', so value has to survive as a whole path segment
		return findParamLen(value+"/", segment) != len(value)
	}
	return findParamLen(value+segment.ComparePart, segment) != len(value)
}

// urlHasDotSegment checks the composed path, since constants can complete or
// disambiguate a parameter's dots. Decode once, just as request routing does;
// an escaped slash is a boundary only with UnescapePath enabled.
func (r *Route) urlHasDotSegment(path []byte) bool {
	if bytes.IndexByte(path, '%') != -1 {
		path = slices.Clone(path)
		if r.unescapePath {
			path = unescapePath(path)
		} else {
			path = unescapeSafePath(path)
		}
	}
	// Jump from dot to dot: a dot segment starts after a '/' and ends at a '/' or the end.
	for i := bytes.IndexByte(path, '.'); i >= 0; {
		if i == 0 || path[i-1] == '/' {
			j := i + 1
			if j < len(path) && path[j] == '.' {
				j++
			}
			if j == len(path) || path[j] == '/' {
				return true
			}
		}
		next := bytes.IndexByte(path[i+1:], '.')
		if next < 0 {
			break
		}
		i += next + 1
	}
	return false
}

// preferredGreedyParameters returns the generic greedy fallback lookup order
// for a route parameter name.
// Parameter names starting with '+' prefer '+' before '*', names starting with
// '*' prefer '*' before '+', and all other names fall back to the default order.
func preferredGreedyParameters(paramName string) []string {
	if paramName != "" {
		switch paramName[0] {
		case plusParam:
			return preferredPlusGreedyParameters
		case wildcardParam:
			return defaultGreedyParameterKeys
		}
	}

	return defaultGreedyParameterKeys
}

// pathHeadWord packs the first swar.WordLen bytes of a detection path into a
// little-endian word, zero-padded when the path is shorter, so a route's
// precomputed prefix can be tested with a single masked compare.
func pathHeadWord(s string) uint64 {
	if len(s) >= swar.WordLen {
		return swar.Load8(s, 0)
	}

	var word uint64
	for i := range len(s) {
		word |= uint64(s[i]) << (8 * i)
	}
	return word
}

// buildPrefixFilter precomputes the leading-byte filter that App.next uses to
// discard routes before paying for Route.match.
//
// The filter mirrors the first comparison each branch of match would make, so
// it can only reject what match would reject:
//   - a route without parameters is compared against r.path in full (exact for
//     an endpoint, as a prefix for middleware), so r.path leads it
//   - a parametric route enters getMatch, which requires the constant part of
//     the first segment; an optional trailing slash may be dropped there, so
//     that byte is left out
//   - '*' matches every path, and a first segment that is itself a parameter
//     constrains nothing, so both disable the filter
//
// The star check comes first: match accepts a star route before looking at parameters.
//
// Anything that changes a route's path, params or parser must run this again.
// The three places that can are register, which builds the route, copyRoute,
// which carries the fields over, and addPrefixToRoute, which rewrites them.
// Test_Route_PrefixFilter_NotStale pins that the set is complete.
//
// It is deliberately not recomputed in buildTree. buildTree runs from
// RebuildTree, whose whole purpose is registering routes on a live app, and the
// routes it would write to are the ones in-flight requests are reading: a
// reader that caught this function between setting prefix and narrowing
// prefixMask compared a short prefix under an all-ones mask and rejected a
// route it matches. That measured 178 spurious misses in 22.8M requests served
// across a rebuild loop, against 0 before the filter existed.
func (r *Route) buildPrefixFilter() {
	r.prefix, r.prefixMask = computePrefixFilter(r)
}

// computePrefixFilter derives a route's leading-byte filter without publishing
// it, so the two words can be installed in one assignment and the result can be
// recomputed and compared in tests. It returns the packed prefix word and the
// mask covering its known bytes.
//
//nolint:nonamedreturns // the pair is easier to read named than by position
func computePrefixFilter(r *Route) (word, mask uint64) {
	return packConst(knownPrefix(r))
}

// knownPrefix returns the leading bytes every detection path the route
// matches begins with, as far as the first comparison match makes can tell:
// all of r.path for a route without parameters, the constant of the first
// segment otherwise, less a trailing '/' getMatch may drop, and nothing for a
// star route or a first segment that is itself a parameter. See
// buildPrefixFilter for why each case is what it is.
func knownPrefix(r *Route) string {
	if r.star {
		return ""
	}

	prefix := r.path
	if len(r.Params) > 0 {
		segs := r.routeParser.segs
		if len(segs) == 0 || segs[0].IsParam {
			return ""
		}
		prefix = segs[0].Const
		if segs[0].HasOptionalSlash {
			prefix = prefix[:len(prefix)-1]
		}
	}
	return prefix
}

// prefixRejects reports whether the leading bytes of a detection path, packed
// by pathHeadWord, already rule this route out.
//
// This is the whole of the leading-byte filter, and it lives here rather than
// inline at the scan sites so there is one copy to change and one copy for the
// differential tests to guard. Six hand-written copies could drift from each
// other, and a test asserting against a seventh would not notice.
func (r *Route) prefixRejects(head uint64) bool {
	return (head^r.prefix)&r.prefixMask != 0
}

// pathFingerprint hashes a path for the static-route filter. Equal strings
// hash equal, which is all a reject-only filter needs; length seeds the hash
// and the body is consumed a word at a time. The low bit is forced on because
// 0 marks a route the filter cannot speak for.
func pathFingerprint[S ~string | ~[]byte](s S) uint64 {
	h := fingerprintBasis ^ uint64(len(s))
	i := 0
	for ; i+swar.WordLen <= len(s); i += swar.WordLen {
		h = (h ^ swar.Load8(s, i)) * fingerprintPrime
		h ^= h >> 31
	}
	var tail uint64
	for ; i < len(s); i++ {
		tail = tail<<8 | uint64(s[i])
	}
	h = (h ^ tail) * fingerprintPrime
	h ^= h >> 31
	return h | 1
}

// staticFingerprint returns a route's filter fingerprint, or 0 when its match
// is not the exact compare against r.path (root, star, parametric, use and
// mount routes). Test_Route_Fingerprint_MatchesMatch keeps it in step with match.
func staticFingerprint(r *Route) uint64 {
	if r.use || r.mount || r.star || r.root || len(r.Params) > 0 {
		return 0
	}
	return pathFingerprint(r.path)
}

func (r *Route) match(detectionPath, path string, params *[maxParams]string, pathSlashes int) bool {
	// root detectionPath check
	if r.root && len(detectionPath) == 1 && detectionPath[0] == '/' {
		return true
	}

	// '*' wildcard matches any detectionPath
	if r.star {
		if len(path) > 1 {
			params[0] = path[1:]
		} else {
			params[0] = ""
		}
		return true
	}

	// Does this route have parameters?
	if len(r.Params) > 0 {
		return r.matchParams(detectionPath, path, params, pathSlashes)
	}

	// Middleware route?
	if r.use {
		// Single slash or prefix match
		plen := len(r.path)
		if r.root {
			// If r.root is '/', it matches everything starting at '/'
			if detectionPath != "" && detectionPath[0] == '/' {
				return true
			}
		} else if len(detectionPath) >= plen && detectionPath[:plen] == r.path {
			if hasPartialMatchBoundary(detectionPath, plen) {
				return true
			}
		}
	} else if len(r.path) == len(detectionPath) && detectionPath == r.path {
		// Check exact match
		return true
	}

	// No match
	return false
}

// skipSlashFilters is the slash count to pass match for it to skip its quick
// rejects on the route's slash bounds and probe, which is what 0 means to it:
// a real detection path holds at least one '/'. pathSlashCount returns it when
// no route consults the count, and a filtered bucket's scan passes it for a
// route whose scan head already applied both filters.
const skipSlashFilters = 0

// matchParams is the parametric branch of match, kept out of line so match
// stays small on the middleware and static-endpoint paths every request takes.
func (r *Route) matchParams(detectionPath, path string, params *[maxParams]string, pathSlashes int) bool {
	// Quick-reject on the precomputed slash-count bounds before walking segments,
	// unless pathSlashes is skipSlashFilters; prefix (use) routes may extend
	// past the pattern, so only the lower bound applies to them.
	p := &r.routeParser
	if pathSlashes > 0 {
		if pathSlashes < int(p.minSlashes) || (!r.use && p.maxBounded && pathSlashes > int(p.maxSlashes)) {
			return false
		}
		// Then the probe constant, one masked compare; see constProbe.
		if p.probe.mask != 0 && p.probe.rejects(detectionPath) {
			return false
		}
	}
	// Match params using precomputed routeParser
	return p.getMatch(detectionPath, path, params, r.use)
}

func (app *App) next(c *DefaultCtx) (bool, error) {
	methodInt := c.methodInt
	treeHash := int(c.treePathHash)
	detectionPath := utils.UnsafeString(c.detectionPath)
	path := utils.UnsafeString(c.path)
	// Get the route bucket for this method and tree path
	tree, filter := app.treeIndex[methodInt].lookup(treeHash)
	head := pathHeadWord(detectionPath)
	indexRoute := max(c.indexRoute+1, 0)
	start := indexRoute
	// Hoist loop invariants: route.match takes &c.values, so these would reload each iteration.
	pathSlashes := c.pathSlashCount(app)
	firstMatchIndex := c.firstMatchIndex
	skipNonUse := c.shouldSkipNonUseRoutes
	skipHasParamUse := app.skip.hasParamUse
	// A filtered bucket is walked by scan.skip, which applies the slash count
	// and the probe before the route is loaded, so match is then passed
	// skipSlashFilters, which stands its own copies of those filters down.
	// The scan is only set up for one: a small app routes a few ns faster
	// without it on the stack. Its first inlineCandidates candidates are
	// tested as an unfiltered bucket's are, and the scan is initialized only
	// once the loop moves past them.
	var scan *routeScan
	scanReady := false
	if filter != nil {
		scan = &routeScan{}
	}

	// Loop over the route stack starting from previous index
	for ; indexRoute < len(tree); indexRoute++ {
		// Rule routes out before loading them where the bucket has a filter,
		// else on the leading path bytes before touching the rest of the route
		matchSlashes := pathSlashes
		if scan != nil && indexRoute >= start+inlineCandidates {
			if !scanReady {
				scan.init(detectionPath, head, pathSlashes)
				scanReady = true
			}
			if indexRoute = scan.skip(filter, indexRoute, start, &c.pathPrint); indexRoute >= len(tree) {
				break
			}
			matchSlashes = skipSlashFilters
		} else if tree[indexRoute].prefixRejects(head) {
			continue
		}

		// Get *Route
		route := tree[indexRoute]

		if route.mount {
			continue
		}

		// Lookahead pre-resolved the endpoint: skip endpoints already ruled out; middleware still runs.
		if firstMatchIndex >= 0 && !route.use {
			if indexRoute < firstMatchIndex {
				continue
			}
			// Reuse the lookahead's params unless param/wildcard middleware may have clobbered them.
			if indexRoute == firstMatchIndex && !skipHasParamUse && !skipNonUse {
				c.route = route
				c.isMatched = true
				if len(route.Handlers) > 0 {
					c.indexHandler = 0
					c.indexRoute = indexRoute
					return true, route.Handlers[0](c)
				}
				return true, nil
			}
		}

		// Check if it matches the request path
		if !route.match(detectionPath, path, &c.values, matchSlashes) {
			continue
		}

		if skipNonUse && !route.use {
			continue
		}

		// Pass route reference and param values
		c.route = route
		// Non use handler matched
		if !route.use {
			c.isMatched = true
		}
		// Execute first handler of route
		if len(route.Handlers) > 0 {
			c.indexHandler = 0
			c.indexRoute = indexRoute
			return true, route.Handlers[0](c)
		}

		return true, nil // Stop scanning the stack
	}

	// If c.Next() does not match, return 404
	// If no match, scan stack again if other methods match the request
	// Moved from app.handler because middleware may break the route chain
	if c.shouldSkipNonUseRoutes {
		return false, nil
	}

	if c.isMatched || c.errorHandlerRuns > 0 {
		return false, ErrNotFound
	}

	if !scanReady {
		// Not initialized, so no better than the one methodNotAllowed sets up
		scan = nil
	}
	return false, app.methodNotAllowed(c, methodInt, treeHash, detectionPath, path, head, pathSlashes, scan)
}

func (app *App) nextCustom(c CustomCtx) (bool, error) {
	methodInt := c.getMethodInt()
	treeHash := c.getTreePathHash()
	// Get the route bucket for this method and tree path
	tree, filter := app.treeIndex[methodInt].lookup(treeHash)
	indexRoute := max(c.getIndexRoute()+1, 0)
	start := indexRoute
	// Hoist loop-invariant accessors; nothing changes mid-loop (Next()/RestartRouting re-enter with fresh reads).
	detectionPath := c.getDetectionPath()
	head := pathHeadWord(detectionPath)
	path := c.getPath()
	values := c.getValues()
	pathSlashes := c.pathSlashCount(app)
	firstMatchIndex := c.getFirstMatchIndex()
	skipNonUse := c.getSkipNonUseRoutes()
	skipHasParamUse := app.skip.hasParamUse
	// As in next; a custom context has nowhere to keep the path's fingerprint
	// across calls, so pathPrint only lasts this one.
	var scan *routeScan
	scanReady := false
	var pathPrint uint64
	if filter != nil {
		scan = &routeScan{}
	}

	// Loop over the route stack starting from previous index
	for ; indexRoute < len(tree); indexRoute++ {
		// Rule routes out before loading them where the bucket has a filter,
		// else on the leading path bytes before touching the rest of the route
		matchSlashes := pathSlashes
		if scan != nil && indexRoute >= start+inlineCandidates {
			if !scanReady {
				scan.init(detectionPath, head, pathSlashes)
				scanReady = true
			}
			if indexRoute = scan.skip(filter, indexRoute, start, &pathPrint); indexRoute >= len(tree) {
				break
			}
			matchSlashes = skipSlashFilters
		} else if tree[indexRoute].prefixRejects(head) {
			continue
		}

		// Get *Route
		route := tree[indexRoute]

		if route.mount {
			continue
		}

		// Lookahead pre-resolved the endpoint: skip endpoints already ruled out; middleware still runs.
		if firstMatchIndex >= 0 && !route.use {
			if indexRoute < firstMatchIndex {
				continue
			}
			// Reuse the lookahead's params unless param/wildcard middleware may have clobbered them.
			if indexRoute == firstMatchIndex && !skipHasParamUse && !skipNonUse {
				c.setRoute(route)
				c.setMatched(true)
				if len(route.Handlers) > 0 {
					c.setIndexHandler(0)
					c.setIndexRoute(indexRoute)
					return true, route.Handlers[0](c)
				}
				return true, nil
			}
		}

		// Check if it matches the request path
		if !route.match(detectionPath, path, values, matchSlashes) {
			continue
		}
		if skipNonUse && !route.use {
			continue
		}

		// Pass route reference and param values
		c.setRoute(route)
		// Non use handler matched
		if !route.use {
			c.setMatched(true)
		}
		// Execute first handler of route
		if len(route.Handlers) > 0 {
			c.setIndexHandler(0)
			c.setIndexRoute(indexRoute)
			return true, route.Handlers[0](c)
		}
		return true, nil // Stop scanning the stack
	}

	// If c.Next() does not match, return 404
	// If no match, scan stack again if other methods match the request
	// Moved from app.handler because middleware may break the route chain
	if c.getSkipNonUseRoutes() {
		return false, nil
	}

	if c.getMatched() || c.isErrorHandled() {
		return false, ErrNotFound
	}

	// As in methodNotAllowed, which next calls, this leaves the route index alone.
	exists := false
	methods := app.config.RequestMethods
	prune := app.skip.methodMaskValid
	routeMethods := app.skip.routeMethods
	// See next for lateScan.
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
			// A filtered bucket is walked as the scan above walks one
			if scan == nil {
				scan = &lateScan
			}
			if !scanReady {
				scan.init(detectionPath, head, pathSlashes)
				scanReady = true
			}
			if scan.endpoint(tree, filter, 0, path, values, &pathPrint) >= 0 {
				exists = true
				c.Append(HeaderAllow, methods[i])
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
			if route.match(detectionPath, path, values, pathSlashes) {
				// We matched
				exists = true
				// Add method to Allow header
				c.Append(HeaderAllow, methods[i])
				// Break stack loop
				break
			}
		}
	}
	if exists {
		return false, ErrMethodNotAllowed
	}
	return false, ErrNotFound
}

func (app *App) defaultRequestHandler(rctx *fasthttp.RequestCtx) {
	ctx, ok := app.acquireDefaultCtx(rctx)
	if !ok {
		app.customRequestHandler(rctx)
		return
	}
	upload, size := uploadOf(&rctx.Request)
	connect := ctx.sentConnect && ctx.methodInt >= 0 // one the app has no method for is refused, so it opens no tunnel
	var guard *bodystream.Guard
	defer func() {
		if guard != nil {
			guard.Leave()
		}
		if connect || app.IsShuttingDown() {
			closeConnection(rctx, upload, size, connect)
		}
		app.releaseDefaultCtx(ctx)
	}()

	// Check if the HTTP method is valid
	if ctx.methodInt == -1 {
		_ = ctx.SendStatus(StatusNotImplemented) //nolint:errcheck // Always return nil
		return
	}

	// A Host no URI can name is malformed (RFC 9112 Section 3.2), as are those fasthttp refuses before this, and a
	// CONNECT has to name a port.
	if !validHost(&rctx.Request.Header) || (ctx.sentConnect && wiretarget.ConnectPortMissing(utils.UnsafeString(rctx.Request.Header.RequestURI()))) {
		_ = ctx.SendStatus(StatusBadRequest) //nolint:errcheck // Always return nil
		return
	}

	// Before a handler reads a header under a name the client announced as a trailer.
	if !dropTrailers(&rctx.Request) {
		_ = ctx.SendStatus(StatusRequestHeaderFieldsTooLarge) //nolint:errcheck // Always return nil
		return
	}
	if upload != nil {
		guard = bodystream.Protect(rctx)
	}

	// Optional: check flash messages (hot path, see hasFlashCookie); before the
	// short-circuit so a skipped 404/405 still clears them.
	if !app.config.DisableFlashMessages && hasFlashCookie(&ctx.fasthttp.Request.Header) {
		ctx.Redirect().parseAndClearFlashMessages()
	}

	// Early 404/405 before the middleware chain; enabled implies middleware exists
	// (without middleware next() already answers 404/405 cheaply). CORS preflight is
	// exempt so cors middleware can answer paths that lack an explicit OPTIONS route.
	if app.skip.enabled && !ctx.IsPreflight() {
		res := app.resolveSkip(ctx.methodInt, int(ctx.treePathHash), ctx.pathSlashCount(app),
			utils.UnsafeString(ctx.detectionPath), utils.UnsafeString(ctx.path), &ctx.values)
		switch res.decision {
		case skipNotFound:
			app.emitSkip(ctx, 0, ErrNotFound)
			return
		case skipNotAllowed:
			app.emitSkip(ctx, res.allowMask, ErrMethodNotAllowed)
			return
		default:
			ctx.firstMatchIndex = res.matchIndex
		}
	}

	_, err := app.next(ctx)
	if ctx.timeouts != nil {
		err = ctx.leaveTimedOut(err)
	}
	if err != nil {
		if catch := ctx.App().ErrorHandler(ctx, err); catch != nil && rctx.LastTimeoutErrorResponse() == nil {
			_ = ctx.SendStatus(StatusInternalServerError) //nolint:errcheck // Always return nil
		}
	}
	// A handler a timeout gave up on may still write the response, so it is only read when none did.
	if !ctx.IsAbandoned() && finish.Needed(rctx.Response.StatusCode(), ctx.sentConnect) {
		finish.Response(rctx, ctx.sentConnect)
	}
	if watching.Load() {
		watchResponse(ctx)
	}
}

func (app *App) customRequestHandler(rctx *fasthttp.RequestCtx) {
	tunnel := rctx.IsConnect() // before the Reset of the context or a handler can change the method
	ctx := app.AcquireCtx(rctx)
	upload, size := uploadOf(&rctx.Request)
	connect := tunnel && ctx.getMethodInt() >= 0 // as in defaultRequestHandler
	var guard *bodystream.Guard
	defer func() {
		if guard != nil {
			guard.Leave()
		}
		if connect || app.IsShuttingDown() {
			closeConnection(rctx, upload, size, connect)
		}
		app.ReleaseCtx(ctx)
	}()

	// Check if the HTTP method is valid
	if ctx.getMethodInt() == -1 {
		_ = ctx.SendStatus(StatusNotImplemented) //nolint:errcheck // Always return nil
		return
	}

	// A Host no URI can name is malformed (RFC 9112 Section 3.2), as are those fasthttp refuses before this, and a
	// CONNECT has to name a port.
	if !validHost(&rctx.Request.Header) || (tunnel && wiretarget.ConnectPortMissing(utils.UnsafeString(rctx.Request.Header.RequestURI()))) {
		_ = ctx.SendStatus(StatusBadRequest) //nolint:errcheck // Always return nil
		return
	}

	// Before a handler reads a header under a name the client announced as a trailer.
	if !dropTrailers(&rctx.Request) {
		_ = ctx.SendStatus(StatusRequestHeaderFieldsTooLarge) //nolint:errcheck // Always return nil
		return
	}
	if upload != nil {
		guard = bodystream.Protect(rctx)
	}

	// Optional: check flash messages (hot path, see hasFlashCookie); before the
	// short-circuit so a skipped 404/405 still clears them.
	if !app.config.DisableFlashMessages && hasFlashCookie(&ctx.Request().Header) {
		ctx.Redirect().parseAndClearFlashMessages()
	}

	// Early 404/405 before the middleware chain; enabled implies middleware exists
	// (without middleware next() already answers 404/405 cheaply). CORS preflight is
	// exempt so cors middleware can answer paths that lack an explicit OPTIONS route.
	if app.skip.enabled && !ctx.IsPreflight() {
		res := app.resolveSkip(ctx.getMethodInt(), ctx.getTreePathHash(), ctx.pathSlashCount(app),
			ctx.getDetectionPath(), ctx.getPath(), ctx.getValues())
		switch res.decision {
		case skipNotFound:
			app.emitSkipCustom(ctx, 0, ErrNotFound, tunnel)
			return
		case skipNotAllowed:
			app.emitSkipCustom(ctx, res.allowMask, ErrMethodNotAllowed, tunnel)
			return
		default:
			ctx.setFirstMatchIndex(res.matchIndex)
		}
	}

	_, err := app.nextCustom(ctx)
	err = ctx.leaveTimedOut(err)
	if err != nil {
		if catch := ctx.App().ErrorHandler(ctx, err); catch != nil && rctx.LastTimeoutErrorResponse() == nil {
			_ = ctx.SendStatus(StatusInternalServerError) //nolint:errcheck // Always return nil
		}
	}
	// As in defaultRequestHandler.
	if !ctx.IsAbandoned() && finish.Needed(rctx.Response.StatusCode(), tunnel) {
		finish.Response(rctx, tunnel)
	}
	if watching.Load() {
		watchResponse(ctx)
	}
}

// closeConnection makes the response the last one on its connection, and tells the client so with "Connection: close"
// (RFC 9112 Section 9.6). Both request handlers call it on every way out while the app shuts down. Otherwise the client
// could send its next request just as the connection closes. With the field, it opens a new connection, which a load
// balancer sends to another instance. upload and size come from uploadOf.
//
// They also call it for a CONNECT request, as net/http's server closes the connection after one. With a 2xx answer every
// proxy in front takes the connection for a tunnel (RFC 9110 Section 9.3.6) and passes on what the client sends, so none
// of that may be read as a request, whatever is left of an upload.
func closeConnection(rctx *fasthttp.RequestCtx, upload io.Reader, size int, connect bool) { //nolint:revive // flag-parameter: what the request was
	if resp := rctx.LastTimeoutErrorResponse(); resp != nil {
		// fasthttp sends this response. The handler that timed out may still be writing to rctx.Response.
		resp.SetConnectionClose()
	} else if !rctx.Hijacked() && (connect || !uploadLeft(rctx, upload, size)) {
		// Two kinds of connection have to stay open. fasthttp hands over a hijacked one, such as a WebSocket, only
		// if its response does not close it. If the handler left an upload unread, fasthttp drops the rest only on a
		// connection that stays open. Closing it with unread data resets it, and the client can lose the response.
		rctx.Response.SetConnectionClose()
	}
}

// uploadOf returns the body stream of a request and the declared length of the body, which is negative if the body is
// chunked. The length is 0 without a stream. A handler can change both, so they are looked up before the handlers run.
//
// It runs for every request, so it is kept small enough for the compiler to inline it.
func uploadOf(req *fasthttp.Request) (upload io.Reader, size int) { //nolint:nonamedreturns // gocritic's unnamedResult asks for names
	if req.IsBodyStream() {
		return req.BodyStream(), req.Header.ContentLength()
	}
	return nil, 0
}

// uploadLeft reports whether some of the request's body may still have to be received. upload and size come from
// uploadOf.
func uploadLeft(rctx *fasthttp.RequestCtx, upload io.Reader, size int) bool {
	if size == 0 {
		return false
	}
	// upload can be asked with an empty read, which returns io.EOF once nothing is left. There are three exceptions.
	// The read of a chunked body can wait for the client, and so can that of a stream which fasthttp's server did not
	// set up (ConnRequestNum is 0). A response stream may be reading upload on another goroutine.
	if size > 0 && rctx.ConnRequestNum() != 0 && !rctx.Response.IsBodyStream() {
		_, err := upload.Read(nil)
		return !errors.Is(err, io.EOF)
	}
	// In those cases, nothing is left if c.Body() has read upload to its end. The body on the request does not tell,
	// because a handler can replace it.
	read := bodystream.ReadStream(&rctx.Request)
	if g, ok := read.(*bodystream.Guard); ok && read != upload {
		read = g.Unwrap()
	}
	if t, ok := read.(*trailerDropReader); ok {
		read = t.r // the handlers get a chunked body in this reader
	}
	// Comparing two streams panics if their type is not comparable. Those of fasthttp's server are pointers.
	return reflect.TypeOf(upload).Kind() != reflect.Pointer || read != upload
}

// hostBytes are the bytes a Host may hold (RFC 3986 Section 3.2.2): unreserved, sub-delims, the "%" of an escape, the
// ":" in front of a port or in an IPv6 literal, and the brackets around one.
var hostBytes = simd.NewByteSet(func(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
		strings.IndexByte("-._~!$&'()*+,;=%:[]", c) >= 0
})

// validHost reports whether the Host field value of a request holds only bytes a URI can name a host with. That of an
// absolute-form request is ignored (RFC 9112 Section 3.2.2).
//
// fasthttp has checked the rest of the syntax by then: brackets, port, escapes and IPv6 literals. It lets a zone
// through, which RFC 3986 has no syntax for and which means nothing outside the client (RFC 9844).
func validHost(header *fasthttp.RequestHeader) bool {
	host := header.Host()
	if hostBytes.IndexNot(host) < 0 && (len(host) == 0 || host[0] != '[' || bytes.IndexByte(host, '%') < 0) {
		return true
	}
	return isAbsoluteForm(header.RequestURI())
}

func isAbsoluteForm(target []byte) bool {
	return len(target) > 0 && target[0] != '/' && bytes.Contains(target, []byte("://"))
}

// dropTrailers drops the trailer section a request carries into the handlers, since no header is read under a name
// it holds, see fieldname.InTrailer. It reports false for more than fieldname.MaxTrailers names.
func dropTrailers(req *fasthttp.Request) bool {
	if len(req.Header.PeekTrailerKeys()) == 0 && !req.IsBodyStream() {
		return true // most requests, without a call into fieldname
	}
	if !fieldname.DropTrailers(&req.Header) {
		return false
	}
	if req.IsBodyStream() {
		dropStreamedTrailers(req)
	}
	return true
}

// dropStreamedTrailers has a streamed chunked body drop the trailer section it reads at its end.
func dropStreamedTrailers(req *fasthttp.Request) {
	stream := req.BodyStream()
	if _, guarded := stream.(*bodystream.Guard); guarded {
		return // the request comes from a handler of another app, whose stream drops them already
	}
	// Only the server's own stream reads a trailer section, and it is no io.Closer; SetBodyStream would close any
	// other stream, such as one handed to App.Handler, before the handler read it.
	if _, closer := stream.(io.Closer); closer || req.Header.ContentLength() != -1 {
		return
	}
	req.SetBodyStream(&trailerDropReader{r: stream, req: req}, -1)
	req.KeepBodyBuffer = true // the stream took the buffer along, see DefaultCtx.Reset
}

type trailerDropReader struct {
	r   io.Reader
	req *fasthttp.Request
}

// Read fails the end of a body whose trailer section holds more names than dropTrailers takes, as it refuses the
// request; the section is dropped either way, for a handler that goes on regardless.
func (t *trailerDropReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if errors.Is(err, io.EOF) && !fieldname.ClearTrailers(t.req) {
		return n, ErrRequestHeaderFieldsTooLarge
	}
	return n, err //nolint:wrapcheck // io.Reader passes io.EOF through as is
}

// addPrefixToRoute moves route under prefix; prefixConstraints are those of the prefix's parameters, as its app parsed them.
func (app *App) addPrefixToRoute(prefix string, route *Route, regexHandler any, prefixConstraints [][]*Constraint, customConstraints ...CustomConstraint) {
	prefixedPath, prettyPath, cleanPath := normalizeRoutePattern(getGroupPath(prefix, route.Path), &app.config, route.use)
	resolved := slices.Concat(prefixConstraints, route.routeParser.paramConstraints())

	route.Path = prefixedPath
	route.path = cleanPath
	// A prefix can introduce parameters of its own — a sub-app mounted at
	// "/v1/:version" is prefixing every one of its routes with one. Params
	// decides whether the router matches a route by pattern or by string
	// equality, so it has to be rebuilt along with the parser or the route
	// stops matching entirely. Read from the unprettified path, as register
	// does, so parameter names keep the case they were registered with.
	if prettyPath == prefixedPath {
		route.routeParser = parseRoute(prefixedPath, regexHandler, customConstraints...)
		route.Params = route.routeParser.params
	} else {
		route.routeParser = parseRouteLayout(prettyPath)
		// As in register: the constraints come from the pattern as written.
		rawParser := parseRoute(prefixedPath, regexHandler, customConstraints...)
		route.routeParser.adoptConstraints(&rawParser)
		route.Params = rawParser.params
	}
	// One merged list can resolve a name to another app's constraint; keep each parameter's, as middleware on the prefix does.
	route.routeParser.keepConstraints(resolved, regexHandler)
	if app.config.StrictRouting {
		route.routeParser.applyStrictRouting()
	}
	if route.use {
		route.routeParser.markTail()
	}
	route.root = false
	route.star = prettyPath == "/*"
	route.caseSensitive = app.config.CaseSensitive
	route.unescapePath = app.config.UnescapePath
	route.strictRouting = app.config.StrictRouting
	// buildTree recomputes this for every route, but this function rewrites the
	// path and parser a filter is derived from, so refresh it here too rather
	// than depend on a caller marking the routes refreshed.
	route.buildPrefixFilter()
}

func (app *App) normalizePath(path string) string {
	_, _, clean := normalizeRoutePattern(path, &app.config, false)
	return clean
}

// RemoveRoute is used to remove a route from the stack by path.
// If no methods are specified, it will remove the route for all methods defined in the app.
// You should call RebuildTree after using this to ensure consistency of the tree.
func (app *App) RemoveRoute(path string, methods ...string) {
	// Normalize same as register uses: a prefix (use) route is keyed without
	// its trailing slash under StrictRouting too (see normalizeRoutePattern)
	norm := app.normalizePath(path)
	_, _, normUse := normalizeRoutePattern(path, &app.config, true)

	pathMatchFunc := func(r *Route) bool {
		if r.use {
			return r.path == normUse
		}
		return r.path == norm // compare private normalized path
	}
	app.deleteRoutes(methods, pathMatchFunc, nil)
}

// RemoveRouteByName is used to remove a route from the stack by name.
// If no methods are specified, it will remove the route for all methods defined in the app.
// You should call RebuildTree after using this to ensure consistency of the tree.
func (app *App) RemoveRouteByName(name string, methods ...string) {
	matchFunc := func(r *Route) bool { return r.Name == name }
	app.deleteRoutes(methods, matchFunc, nil)
}

// RemoveRouteFunc is used to remove a route from the stack by a custom match function.
// If no methods are specified, it will remove the route for all methods defined in the app.
// You should call RebuildTree after using this to ensure consistency of the tree.
// Note: The route.Path is original path, not the normalized path.
// The matcher receives a copy of each route. It panics when matchFunc is nil.
func (app *App) RemoveRouteFunc(matchFunc func(r *Route) bool, methods ...string) {
	if matchFunc == nil {
		// deleteRoutes reads a nil filter as "every route"; a missing matcher must not delete them all.
		panic("RemoveRouteFunc: matchFunc must not be nil")
	}
	app.deleteRoutes(methods, nil, matchFunc)
}

// deleteRoutes removes the routes both filters select. inLock, when set, runs under app.mutex on the live
// entries and may only read what registration fixes; user, when set, runs unlocked on copies of the
// routes inLock kept, so it may call locking app methods and never sees a route mid-update.
func (app *App) deleteRoutes(methods []string, inLock, user func(r *Route) bool) {
	methods, indexes := app.removalScope(methods)

	candidates, snapshots := func() ([]*Route, []Route) {
		app.mutex.Lock()
		defer app.mutex.Unlock()

		var candidates []*Route
		for _, m := range indexes {
			for _, route := range app.stack[m] {
				if inLock == nil || inLock(route) {
					candidates = append(candidates, route)
				}
			}
		}
		if user == nil {
			matched := make(map[*Route]struct{}, len(candidates))
			for _, route := range candidates {
				matched[route] = struct{}{}
			}
			app.removeMatchedLocked(methods, indexes, matched)
			return nil, nil
		}
		// The matcher gets its own Handlers and Params, so writing through them cannot change a live route.
		snapshots := make([]Route, len(candidates))
		for i, route := range candidates {
			app.copyRouteInto(&snapshots[i], route)
			snapshots[i].Handlers = slices.Clone(route.Handlers)
			snapshots[i].Params = slices.Clone(route.Params)
			snapshots[i].docHandlers = slices.Clone(route.docHandlers)
		}
		return candidates, snapshots
	}()

	matched := make(map[*Route]struct{})
	for i := range snapshots {
		if user(&snapshots[i]) {
			matched[candidates[i]] = struct{}{}
		}
	}
	if len(matched) == 0 {
		return
	}

	app.mutex.Lock()
	defer app.mutex.Unlock()
	app.removeMatchedLocked(methods, indexes, matched)
}

func (app *App) removalScope(methods []string) ([]string, []int) { //nolint:gocritic // unnamedResult: named returns conflict with nonamedreturns linter
	if len(methods) == 0 {
		methods = app.config.RequestMethods
	}

	indexes := make([]int, 0, len(methods))
	for _, method := range methods {
		if m := app.methodInt(app.routeMethod(method)); m != -1 {
			indexes = append(indexes, m)
		}
	}
	return methods, indexes
}

func (app *App) removeMatchedLocked(methods []string, indexes []int, matched map[*Route]struct{}) {
	if len(matched) == 0 {
		return
	}

	all := slices.Equal(methods, app.config.RequestMethods)
	// Keyed by registration: two Use registrations of one path each added their handlers to the count.
	removedUseRoutes := make(map[routeCopyKey]struct{})

	for _, m := range indexes {
		method := app.config.RequestMethods[m]

		for i := len(app.stack[m]) - 1; i >= 0; i-- { //nolint:modernize // false positive
			route := app.stack[m][i]
			if _, ok := matched[route]; !ok {
				continue // Skip if route does not match
			}

			app.stack[m] = append(app.stack[m][:i], app.stack[m][i+1:]...)
			app.routesChanged()
			app.unindexRouteLocked(route)

			useKey := routeCopyKey{path: route.Path, id: route.id}
			if _, ok := removedUseRoutes[useKey]; (route.use && all && !ok) || !route.use {
				if route.use {
					removedUseRoutes[useKey] = struct{}{}
				}

				atomic.AddUint32(&app.handlersCount, ^uint32(len(route.Handlers)-1)) //nolint:gosec // G115 - handler count is always small
			}

			if method == MethodGet && !route.use && !route.mount {
				app.pruneAutoHeadRouteLocked(route)
			}
		}
	}
}

// pruneAutoHeadRouteLocked removes every automatically generated HEAD route of
// route's path, hosts and owner, so a later explicit registration can take their
// place without duplicating handler chains. A path registered twice without
// merging has a twin per GET route, and all of them go: a twin left behind would
// keep serving a removed route's handlers, or run after the explicit HEAD route
// that replaced it. RebuildTree gives a GET route that stays its twin back. The
// caller must already hold app.mutex.
func (app *App) pruneAutoHeadRouteLocked(route *Route) {
	// An app that is being set up holds no automatic HEAD route yet: they are made when
	// it starts. Looking for one anyway read every HEAD route for each HEAD route
	// registered, and an All registers one: 6000 of them took 120 ms, and take 18.
	if !app.holdsAutoHead {
		return
	}

	headIndex := app.methodInt(MethodHead)
	if headIndex == -1 {
		return
	}

	key := app.autoHeadKey(route)
	owner := app.routeOwner(route)
	app.stack[headIndex] = slices.DeleteFunc(app.stack[headIndex], func(head *Route) bool {
		// Only one of route's own app: another app's GET route keeps its generated route, as before startup.
		if head.mount || head.use || !app.isAutoHeadForLocked(head, key) || app.routeOwner(head) != owner {
			return false
		}

		app.routesChanged()
		atomic.AddUint32(&app.handlersCount, ^uint32(len(head.Handlers)-1)) //nolint:gosec // G115 - handler count is always small
		return true
	})
}

// isAutoHeadForLocked reports whether head is an auto-HEAD route built for key; the caller must hold app.mutex.
func (app *App) isAutoHeadForLocked(head *Route, key autoHeadKey) bool {
	if !head.autoHead || head.path != key.path || matchersKey(head.hosts) != key.hosts ||
		head.routeParser.patternKey() != key.pattern {
		return false
	}
	return !app.mountFields.hostScopedRoutes || app.routeOwner(head) == key.owner
}

// autoHeadTwinLocked finds the auto-HEAD route built from the GET route get, or nil. The twin shares the
// id of its GET route, which tells it from the twin of another GET route at the same path. The caller
// must hold app.mutex.
func (app *App) autoHeadTwinLocked(headIndex int, get *Route) *Route {
	key := app.autoHeadKey(get)
	for _, head := range app.stack[headIndex] {
		if head.id == get.id && app.isAutoHeadForLocked(head, key) {
			return head
		}
	}
	return nil
}

// explicitHeadPositionLocked returns where route goes in the stack of method index m; an explicit HEAD
// goes before the first generated twin of the same pattern left by another domain of its own app; the twin
// of another app's GET route keeps its place, as pruneAutoHeadRouteLocked keeps it. It never goes ahead of a
// route registered explicitly after that twin, such as a later Use: it would then run before middleware that
// was registered before it. The caller must hold app.mutex.
func (app *App) explicitHeadPositionLocked(m int, route *Route) int {
	stack := app.stack[m]
	// Without an automatic HEAD route in the stack there is none to go ahead of (see holdsAutoHead).
	if !app.holdsAutoHead || route.Method != MethodHead || route.mount || route.use {
		return len(stack)
	}
	key := app.autoHeadKey(route)
	owner := app.routeOwner(route)
	for i, head := range stack {
		if !head.autoHead || head.path != key.path || head.routeParser.patternKey() != key.pattern {
			continue
		}
		if app.routeOwner(head) != owner {
			continue
		}
		// Only generated routes may be overtaken: an explicit route behind the twin was registered before route.
		for j := len(stack) - 1; j > i; j-- {
			if !stack[j].autoHead {
				return j + 1
			}
		}
		return i
	}
	return len(stack)
}

// routeIDs hands out the ids shared by the per-method copies of a registration.
var routeIDs atomic.Uint64

func (app *App) register(methods []string, pathRaw string, group *Group, handlers ...Handler) uint64 {
	return app.registerChain(methods, pathRaw, group, nil, nil, handlers)
}

// registerChain is register for a chain a domain router wrapped in its host check; inner is the chain as registered.
func (app *App) registerChain(methods []string, pathRaw string, group *Group, hosts []domainMatcher, inner, handlers []Handler) uint64 {
	// A regular route requires at least one ctx handler
	if len(handlers) == 0 && group == nil {
		panic(fmt.Sprintf("missing handler/middleware in route: %s\n", pathRaw))
	}
	// No nil handlers allowed
	for _, h := range handlers {
		if h == nil {
			panic(fmt.Sprintf("nil handler in route: %s\n", pathRaw))
		}
	}

	// Precompute path normalization ONCE
	use := slices.Contains(methods, methodUse)
	pathRaw, pathPretty, pathClean := normalizeRoutePattern(pathRaw, &app.config, use)

	app.mutex.Lock()
	constraints := app.customConstraints
	app.mutex.Unlock()

	parsedRaw := parseRoute(pathRaw, app.config.RegexHandler, constraints...)
	parsedPretty := parsedRaw
	if pathPretty != pathRaw {
		parsedPretty = parseRouteLayout(pathPretty)
		// The pretty pattern is matched against, but its constraints must come
		// from the raw one (see routeParser.adoptConstraints).
		parsedPretty.adoptConstraints(&parsedRaw)
	}
	if app.config.StrictRouting {
		parsedPretty.applyStrictRouting()
	}
	if use {
		parsedPretty.markTail()
	}

	isMount := group != nil && group.app != app
	routeID := routeIDs.Add(1)
	// Merge in every stack the registration files a copy in, or in none, so the copies
	// keep one layout for routeIndexInTree and the automatic HEAD routes.
	stacks := app.registrationStacks(methods)
	merge := app.mergesInEveryStack(&Route{Path: pathRaw, use: use, mount: isMount, hosts: hosts}, stacks)

	for _, method := range methods {
		method = app.routeMethod(method)
		if method != methodUse && app.methodInt(method) == -1 {
			panic(fmt.Sprintf("add: invalid http method %s\n", method))
		}

		isUse := method == methodUse
		// Derived from the pattern with its escapes intact: "/\*" is a literal path.
		isStar := pathPretty == "/*"
		isRoot := pathPretty == "/"

		route := Route{
			use:           isUse,
			mount:         isMount,
			star:          isStar,
			root:          isRoot,
			caseSensitive: app.config.CaseSensitive,
			unescapePath:  app.config.UnescapePath,
			strictRouting: app.config.StrictRouting,
			id:            routeID,
			copies:        len(stacks),
			hosts:         hosts,

			path:        pathClean,
			routeParser: parsedPretty,
			Params:      parsedRaw.params,
			group:       group,

			Path:        pathRaw,
			Method:      method,
			Handlers:    handlers,
			docHandlers: slices.Clip(inner),
		}
		route.buildPrefixFilter()

		// Increment global handler count
		atomic.AddUint32(&app.handlersCount, uint32(len(handlers))) //nolint:gosec // G115 - handler count is always small

		// Middleware route matches all HTTP methods
		if isUse {
			// Add route to all HTTP methods stack
			for _, m := range app.config.RequestMethods {
				// Create a route copy to avoid duplicates during compression
				r := route
				app.addRoute(m, &r, merge)
			}
		} else {
			// Add route to stack; as a copy, so that only what a stack keeps is allocated
			r := route
			app.addRoute(method, &r, merge)
		}
	}

	return routeID
}

func (app *App) addRoute(method string, route *Route, merge bool) { //nolint:revive // flag-parameter: register decides it once for every method of a Use
	if hookRoute := app.insertRoute(method, route, merge); hookRoute != nil {
		if err := app.hooks.executeOnRouteHooks(hookRoute); err != nil {
			panic(err)
		}
	}
}

// registrationStacks returns the indexes of the method stacks register files a copy in.
func (app *App) registrationStacks(methods []string) []int {
	stacks := make([]int, 0, len(methods))
	for _, method := range methods {
		method = app.routeMethod(method)
		if method == methodUse {
			for m := range app.config.RequestMethods {
				stacks = append(stacks, m)
			}
		} else if m := app.methodInt(method); m != -1 {
			stacks = append(stacks, m)
		}
	}
	return stacks
}

// mergesIntoLastLocked reports whether route merges into the last route of stack m. One path
// behind two Domain patterns stays two routes, each with its own name, and a route of a mounted app takes no handler
// of this one, which would run with the settings of that app; the caller holds app.mutex.
func (app *App) mergesIntoLastLocked(m int, route *Route) bool {
	l := len(app.stack[m])
	if l == 0 {
		return false
	}
	last := app.stack[m][l-1]
	return last.Path == route.Path && route.use == last.use && !route.mount && !last.mount && !last.autoHead &&
		matchersKey(last.hosts) == matchersKey(route.hosts) && app.routeOwner(last) == app.routeOwner(route) &&
		!app.headOrderSplitsLocked(m, last)
}

// headOrderSplitsLocked reports whether HEAD runs a route of the other one of GET and HEAD behind last, which
// handlers merged into last would then overtake. The caller holds app.mutex.
func (app *App) headOrderSplitsLocked(m int, last *Route) bool {
	getIndex, headIndex := app.methodInt(MethodGet), app.methodInt(MethodHead)
	if app.config.DisableHeadAutoRegister || getIndex == -1 || headIndex == -1 {
		return false
	}

	switch m {
	case headIndex:
		// A GET route registered after last gets its automatic HEAD route behind it.
		return slices.ContainsFunc(app.stack[getIndex], func(route *Route) bool { return route.id > last.id })
	case getIndex:
		headStack := app.stack[headIndex]
		// The automatic HEAD route of last holds its place once it exists: a route a mount
		// put behind it can have been registered, and so numbered, before last.
		if at := slices.IndexFunc(headStack, func(route *Route) bool {
			return route.autoHead && route.id == last.id && route.Path == last.Path
		}); at != -1 {
			return slices.ContainsFunc(headStack[at+1:], func(route *Route) bool { return !route.autoHead })
		}
		// An automatic HEAD route stands for a GET route, which is ahead of last in its own stack.
		return slices.ContainsFunc(headStack, func(route *Route) bool { return !route.autoHead && route.id > last.id })
	default:
		return false
	}
}

// mergesInEveryStack reports whether a registration filing route in stacks merges
// into the last route of each: the copies of one registration made for as many stacks.
func (app *App) mergesInEveryStack(route *Route, stacks []int) bool {
	app.mutex.Lock()
	defer app.mutex.Unlock()

	var last *Route
	for _, m := range stacks {
		if !app.mergesIntoLastLocked(m, route) {
			return false
		}
		prev := last
		last = app.stack[m][len(app.stack[m])-1]
		if prev != nil && prev.id != last.id {
			return false
		}
	}
	// A copy under another method would miss the handlers and fall out of step.
	return last != nil && last.copies == len(stacks)
}

// insertRoute adds the route under the router lock and returns the snapshot the OnRoute hooks receive, if any.
func (app *App) insertRoute(method string, route *Route, merge bool) *Route { //nolint:revive // flag-parameter: register decides it once for every method of a Use
	app.mutex.Lock()
	defer app.mutex.Unlock()

	route.captureGroupLocked()

	// Get unique HTTP method identifier
	m := app.methodInt(method)

	if method == MethodHead && !route.mount && !route.use {
		app.pruneAutoHeadRouteLocked(route)
	}

	liveRoute := route

	// prevent identically route registration
	if merge && app.mergesIntoLastLocked(m, route) {
		preRoute := app.stack[m][len(app.stack[m])-1]
		preRoute.Handlers = append(preRoute.Handlers, route.Handlers...)
		preRoute.docHandlers = append(preRoute.docHandlers, route.docHandlers...)
		// Name prefixes with the group of the route it renames, which for this
		// name is the group the merging registration was made through.
		preRoute.group = route.group
		preRoute.captureGroupLocked()
		liveRoute = preRoute
	} else {
		route.Method = method
		app.stack[m] = slices.Insert(app.stack[m], app.explicitHeadPositionLocked(m, route), route)
		app.routesChanged()
		if route.mount {
			// A mount for the next start to take in, also if the app was started before.
			app.mountFields.mounts.Add(1)
		}
	}

	app.trackRegistrationLocked(route.id, liveRoute, route.group)

	if !route.mount && len(app.hooks.onRoute) > 0 {
		return app.copyRoute(liveRoute)
	}
	return nil
}

func (app *App) ensureAutoHeadRoutes() []*Route {
	app.mutex.Lock()
	defer app.mutex.Unlock()
	return app.ensureAutoHeadRoutesLocked()
}

// autoHeadKey identifies the route an automatic HEAD companion would collide
// with.
type autoHeadKey struct {
	// owner is set only where routes are host-scoped, and is what keeps the
	// HEAD route of one mounted app from standing in for another app's GET
	owner *App
	path  string
	// pattern keeps the HEAD route of one pattern from standing in for the GET of
	// another that only shares its path; see routeParser.patternKey
	pattern string
	// hosts keeps one Domain pattern's HEAD route from standing in for another's GET
	hosts string
}

// autoHeadKey returns the key route is deduplicated under. Where an app's
// routes are host-scoped — the wrapper a domain mount builds — a HEAD route
// only covers the GET routes of the same mounted app: on a hostname that app's
// pattern rejects it declines, leaving a GET route of another one there without
// a companion to answer for it.
func (app *App) autoHeadKey(route *Route) autoHeadKey {
	key := autoHeadKey{path: route.path, pattern: route.routeParser.patternKey(), hosts: matchersKey(route.hosts)}
	if app.mountFields.hostScopedRoutes {
		key.owner = app.routeOwner(route)
	}

	return key
}

// routeCopyKey pairs the copies one registration leaves in different method
// stacks; an automatic HEAD route counts as a copy of its GET route.
type routeCopyKey struct {
	path string
	id   uint64
}

// ensureAutoHeadRoutesLocked creates missing auto-HEAD twins and returns snapshots; the caller holds app.mutex.
func (app *App) ensureAutoHeadRoutesLocked() []*Route {
	if app.config.DisableHeadAutoRegister {
		return nil
	}

	headIndex := app.methodInt(MethodHead)
	getIndex := app.methodInt(MethodGet)
	if headIndex == -1 || getIndex == -1 {
		return nil
	}

	// Nothing can need a new companion while no route has been registered since
	// the last pass and the HEAD stack still holds the ones it produced, so the
	// scan below is skipped rather than rebuilt on every RebuildTree call.
	currentRouteID := routeIDs.Load()
	if app.autoHeadRouteID == currentRouteID && app.autoHeadStackLen == len(app.stack[headIndex]) {
		return nil
	}
	// Recorded on the normal exits only: a scan aborted by a panic must not be
	// marked complete, which would keep every HEAD request that needed a
	// companion at 405 for the lifetime of the process.
	recordScan := func() {
		app.autoHeadRouteID = routeIDs.Load()
		app.autoHeadStackLen = len(app.stack[headIndex])
	}

	headStack := app.stack[headIndex]
	getStack := app.stack[getIndex]
	if len(getStack) == 0 {
		recordScan()
		return nil
	}

	var twins []*Route
	// A HEAD route that copies a GET route's registration (a Use, a mount, an
	// Add of both methods or an earlier companion) holds that route's position.
	onGet := make(map[routeCopyKey]int, len(getStack))
	for _, route := range getStack {
		onGet[routeCopyKey{path: route.Path, id: route.id}]++
	}
	copies := make(map[routeCopyKey][]int)
	explicit := make(map[autoHeadKey]struct{}, len(headStack))
	for i, route := range headStack {
		if key := (routeCopyKey{path: route.Path, id: route.id}); onGet[key] > 0 {
			// The HEAD copy of an All or Add answers for that registration alone.
			copies[key] = append(copies[key], i)
			continue
		}
		if !route.mount && !route.use && !route.autoHead {
			explicit[app.autoHeadKey(route)] = struct{}{}
		}
	}

	// Rebuilt in GET order, so a guard registered with Get runs for HEAD where it runs for GET.
	merged := make([]*Route, 0, len(headStack)+len(getStack))
	next := 0 // headStack[:next] is in merged
	var added bool

	for _, route := range getStack {
		key := routeCopyKey{path: route.Path, id: route.id}
		if at := copies[key]; len(at) > 0 {
			copies[key] = at[1:]
			// A Get registered after startup can have merged into route.
			if head := headStack[at[0]]; head.autoHead && len(head.Handlers) != len(route.Handlers) {
				atomic.AddUint32(&app.handlersCount, uint32(len(route.Handlers)-len(head.Handlers))) //nolint:gosec // G115 - a merge only appends
				head.Handlers = route.Handlers
			}
			if at[0] >= next {
				merged = append(merged, headStack[next:at[0]+1]...)
				next = at[0] + 1
			}
			continue
		}
		if route.mount || route.use {
			continue
		}
		if _, ok := explicit[app.autoHeadKey(route)]; ok {
			continue
		}
		if app.skipsAutoHeadFor(route) {
			continue
		}

		// A HEAD-only route has no GET position; one registered earlier stays ahead.
		for next < len(headStack) && headStack[next].id < route.id &&
			onGet[routeCopyKey{path: headStack[next].Path, id: headStack[next].id}] == 0 {
			merged = append(merged, headStack[next])
			next++
		}

		headRoute := app.copyRouteBase(route)
		headRoute.group = route.group
		headRoute.Method = MethodHead
		headRoute.autoHead = true
		// The synthesized route belongs to whichever app the GET route came
		// from, so a HEAD request resolves the same config a GET one does, and
		// an app re-parsing it later holds it to the same constraints.
		if owner := app.mountFields.routeOwners[route]; owner != nil {
			app.markRouteOwner(headRoute, owner)
		}
		app.markRouteConstraints(headRoute, app.mountFields.routeConstraints[route])
		// Fasthttp automatically omits response bodies when transmitting
		// HEAD responses, so the copied GET handler stack can execute
		// unchanged while still producing an empty body on the wire.

		merged = append(merged, headRoute)
		app.routesChanged()
		added = true
		if len(app.hooks.onRoute) > 0 {
			twins = append(twins, app.copyRoute(headRoute))
		}

		atomic.AddUint32(&app.handlersCount, uint32(len(headRoute.Handlers))) //nolint:gosec // G115 - handler count is always small
	}

	if added {
		app.stack[headIndex] = append(merged, headStack[next:]...)
		app.holdsAutoHead = true
	}
	recordScan()
	return twins
}

// fireOnRouteHooks runs the OnRoute hooks for automatic HEAD routes, after the ones still pending from a run a hook
// aborted. The caller holds no router lock. When a hook fails, the routes not yet notified stay pending, the failed one
// included, so the next run notifies them: the routes are installed already, and a later scan would not report them.
func (app *App) fireOnRouteHooks(routes []*Route) {
	app.mutex.Lock()
	pending := append(app.pendingRouteHooks, routes...) //nolint:gocritic // appendAssign: the pending list is taken over
	app.pendingRouteHooks = nil
	app.mutex.Unlock()

	for i, route := range pending {
		if err := app.hooks.executeOnRouteHooks(route); err != nil {
			app.queueRouteHooks(pending[i:])
			panic(err)
		}
	}
}

// queueRouteHooks keeps automatic HEAD routes whose OnRoute hooks have not run, ahead of any queued meanwhile.
func (app *App) queueRouteHooks(routes []*Route) {
	if len(routes) == 0 {
		return
	}
	app.mutex.Lock()
	app.pendingRouteHooks = append(slices.Clone(routes), app.pendingRouteHooks...)
	app.mutex.Unlock()
}

// RebuildTree rebuilds the prefix tree from the previously registered routes.
// This method is useful when you want to register routes dynamically after the app has started.
// It is not recommended to use this method on production environments because rebuilding
// the tree is performance-intensive and not thread-safe in runtime. Since building the tree
// is only done in the startupProcess of the app, this method does not make sure that the
// routeTree is being safely changed, as it would add a great deal of overhead in the request.
// Latest benchmark results showed a degradation from 82.79 ns/op to 94.48 ns/op and can be found in:
// https://github.com/gofiber/fiber/issues/2769#issuecomment-2227385283
func (app *App) RebuildTree() *App {
	app.fireOnRouteHooks(app.rebuildTreeLocked())
	return app
}

// rebuildTreeLocked rebuilds the tree under the router lock and returns the automatic HEAD routes created.
func (app *App) rebuildTreeLocked() []*Route {
	app.mutex.Lock()
	defer app.mutex.Unlock()

	// Routes registered since startup get their automatic HEAD companions here.
	twins := app.ensureAutoHeadRoutesLocked()
	app.buildTree()
	return twins
}

// routeIndexInTree returns the index in the bucket of methodInt and treeHash
// that Next resumes behind: the last route there registered no later than route.
func (app *App) routeIndexInTree(methodInt, treeHash int, route *Route, current int) int {
	if route == nil || methodInt < 0 || methodInt >= len(app.treeIndex) {
		return current
	}
	tree := app.treeIndex[methodInt]
	tree.indexPositions()

	// route itself after a path change, else its copy under the new method. An
	// automatic HEAD copy shares the id but is left to routesAhead.
	pos, ok := tree.positions[route]
	if !ok {
		pos, ok = tree.ids[route.id]
	}
	if !ok {
		ahead, found := app.routesAhead(route)
		if !found {
			// Resume early: rerunning a route is safer than skipping a guard.
			return -1
		}
		pos = lastCopyIndex(tree.routes, ahead)
	}

	// Every bucket is a subsequence of tree.routes, so its routes up to pos lead it. The
	// search gallops from the front, where they end for a route registered ahead of most.
	bucket, _ := tree.lookup(treeHash)
	n := 1
	for n <= len(bucket) && tree.positions[bucket[n-1]] <= pos {
		n *= 2
	}
	lo, hi := n/2, min(n-1, len(bucket))
	return lo + sort.Search(hi-lo, func(i int) bool { return tree.positions[bucket[lo+i]] > pos }) - 1
}

// chainPosition is where a handler that restarts the routing stands in the chain, with the parameters of its route. The
// handlers that the restart runs leave the context at a place of their own, from which Next could lead back to the handler
// that restarted, again and again.
type chainPosition struct {
	route        *Route
	params       []string
	indexHandler int
}

// restore has Next go on behind p. The route is looked up again, since the path and the method can have changed.
func (p *chainPosition) restore(c *DefaultCtx) {
	c.resume = nil
	c.isNextDone, c.isNextOK = false, false // the handlers of p.route run again, so an error is one of its app
	c.route, c.indexHandler = p.route, p.indexHandler
	copy(c.values[:], p.params)
	if !p.route.use {
		c.isMatched = true // as next does
	}
	c.indexRoute = c.app.routeIndexInTree(c.methodInt, int(c.treePathHash), c.route, c.indexRoute)
}

// handlerPosition returns the position of the handler that runs, which is c.resume if it has restarted before.
func (c *DefaultCtx) handlerPosition() *chainPosition {
	if c.resume != nil {
		return c.resume
	}
	return &chainPosition{
		route:        c.route,
		params:       append([]string(nil), c.values[:len(c.route.Params)]...),
		indexHandler: c.indexHandler,
	}
}

// resumeAt has the next Next go on behind p, once a restart has returned.
func (c *DefaultCtx) resumeAt(p *chainPosition, wasAbandoned bool) { //nolint:revive // flag-parameter: the context was abandoned before the restart
	if wasAbandoned || !c.isAbandoned.Load() { // else others may use c by now, as in nextDone
		c.resume = p
	}
}

// indexPositions builds positions and ids once per tree, as only overrides read them.
func (t *routeTree) indexPositions() {
	t.positionsOnce.Do(func() {
		t.positions = make(map[*Route]int, len(t.routes))
		t.ids = make(map[uint64]int, len(t.routes))
		for i, route := range t.routes {
			t.positions[route] = i
			if _, ok := t.ids[route.id]; !ok && !route.autoHead {
				t.ids[route.id] = i
			}
		}
	})
}

// routesAhead returns route's own method stack up to and including route. An
// automatic HEAD route stands where its GET route does.
func (app *App) routesAhead(route *Route) ([]*Route, bool) {
	own := app.methodInt(route.Method)
	if route.autoHead {
		own = app.methodInt(MethodGet)
	}
	if own < 0 || own >= len(app.treeIndex) {
		return nil, false
	}
	tree := app.treeIndex[own]
	tree.indexPositions()
	end, ok := tree.positions[route]
	if !ok && route.autoHead {
		end, ok = tree.ids[route.id]
	}
	if !ok {
		return nil, false
	}
	return tree.routes[:end+1], true
}

// lastCopyIndex returns the index of the last route in routes that copies one in
// ahead, or -1. Routes only the other method holds stay behind it, unordered.
func lastCopyIndex(routes, ahead []*Route) int {
	// Counted, not collected: an app mounted twice repeats its ids.
	counts := make(map[uint64]int, len(ahead))
	for _, route := range ahead {
		counts[route.id]++
	}
	last := -1
	for i, route := range routes {
		if route.autoHead || counts[route.id] == 0 {
			continue
		}
		counts[route.id]--
		last = i
	}
	return last
}

// buildTree build the prefix tree from the previously registered routes
func (app *App) buildTree() *App { //nolint:unparam // main's signature, kept so this branch leaves buildTree unchanged
	// If routes haven't been refreshed, nothing to do
	if !app.hasRoutesRefreshed {
		// But for the names: one given since the tree was built took their index down.
		if app.routeNames.Load() == nil {
			app.indexRouteNames()
		}
		return app
	}

	// 1) First loop: determine all possible 3-char prefixes ("treePaths") for each method.
	// The scratch below is shared by the methods, cleared between them: a
	// method's routes share a few prefixes between them, so a map sized for
	// the routes rather than the prefixes was most of what a rebuild allocated.
	hasParamRoutes := false
	var treePaths []int
	prefixCounts := make(map[int]int)
	for method := range app.config.RequestMethods {
		routes := app.stack[method]
		treePaths = slices.Grow(treePaths[:0], len(routes))[:len(routes)]
		clear(treePaths)
		clear(prefixCounts)

		globalCount := 0

		for i, route := range routes {
			// The leading-byte filter is deliberately not rebuilt here; see
			// buildPrefixFilter. These routes are live for in-flight requests.

			// Star routes resolve before the slash-count quick-reject in
			// Route.match, so only non-star parametric routes consult it.
			if len(route.Params) > 0 && !route.star {
				hasParamRoutes = true
			}

			if len(route.routeParser.segs) > 0 && len(route.routeParser.segs[0].Const) >= maxDetectionPaths &&
				!dropsOptionalSlashBelowTreeHash(route.routeParser.segs[0]) {
				treePaths[i] = int(route.routeParser.segs[0].Const[0])<<16 |
					int(route.routeParser.segs[0].Const[1])<<8 |
					int(route.routeParser.segs[0].Const[2])
			}

			if treePaths[i] == 0 {
				globalCount++
				continue
			}

			prefixCounts[treePaths[i]]++
		}

		// Carve this build's buckets out of one allocation. The arena is fresh
		// per build, so a published bucket is never written through; a bucket
		// per make() would give the same guarantee, but one allocation keeps a
		// rebuild's alloc count flat as routes are added.
		//
		// Each bucket is a three-index slice whose cap is exactly what the
		// append loop below puts in it, so a bucket cannot reach its
		// neighbor: appending past that cap reallocates instead of writing
		// into the next window.
		total := globalCount
		for _, count := range prefixCounts {
			total += count + globalCount
		}
		arena := make([]*Route, total)

		tsMap := make(map[int][]*Route, len(prefixCounts)+1)
		tsMap[0] = arena[0:0:globalCount]
		off := globalCount
		for treePath, count := range prefixCounts {
			end := off + count + globalCount
			tsMap[treePath] = arena[off:off:end]
			off = end
		}

		for i, route := range routes {
			treePath := treePaths[i]

			if treePath == 0 {
				for bucket := range tsMap {
					tsMap[bucket] = append(tsMap[bucket], route)
				}
				continue
			}

			tsMap[treePath] = append(tsMap[treePath], route)
		}

		app.treeStack[method] = tsMap
		tree := buildRouteTree(tsMap)
		// Cloned like the buckets: the stack is edited in place.
		tree.routes = slices.Clone(routes)
		app.treeIndex[method] = tree
	}
	app.hasParamRoutes = hasParamRoutes

	app.buildSkipIndexes()
	app.indexRouteNames()

	// reset the flag and return
	app.hasRoutesRefreshed = false
	return app
}

// dropsOptionalSlashBelowTreeHash reports whether a route's leading constant
// segment can match a detection path too short to carry a tree hash.
//
// getMatch lets a segment with HasOptionalSlash match one byte less than its
// Const (the trailing '/' is optional), so "/a/" also matches "/a". A
// detection path shorter than maxDetectionPaths always hashes to 0, so a route
// bucketed under the hash of its full Const would be invisible to that
// request: next() would scan bucket 0 and never see it. Consts longer than
// maxDetectionPaths are unaffected — dropping the final '/' leaves the first
// three bytes, and therefore the hash, unchanged.
func dropsOptionalSlashBelowTreeHash(seg *routeSegment) bool {
	return seg.HasOptionalSlash && len(seg.Const) == maxDetectionPaths
}
