// ⚡️ Fiber is an Express inspired web framework written in Go with ☕️
// 🤖 GitHub Repository: https://github.com/gofiber/fiber
// 📌 API Documentation: https://docs.gofiber.io

package fiber

import (
	"encoding/binary"
	"math"
	"math/bits"
	"slices"
	"strings"

	"github.com/gofiber/utils/v2"
	"github.com/gofiber/utils/v2/swar"
)

const (
	// filterMinBucket is the number of routes from which a bucket carries a
	// bucketFilter, not counting those that match every path. The scan reaches
	// the routes of a smaller bucket directly sooner than it works out what to
	// ask the filter.
	filterMinBucket = 8

	// filterSegments is how many leading path segments a filter can go by.
	filterSegments = 8

	// filterMaxCount stands in a signature for that many '/' or more.
	filterMaxCount = 14

	// sigMiddleware is set in the signature of a middleware route, and in the
	// mask of a scan for an endpoint.
	sigMiddleware = 1 << 15

	// noSegment stands for none of the path segments.
	noSegment = 0xFF
)

// A segKey stands for a path segment: a hash of it, or one of these. A hash may
// equal one of them, too, and then rules out less.
type segKey uint16

const (
	segOpen   segKey = iota // in a route: the paths it matches differ in this segment
	segAbsent               // the path ends ahead of the segment
)

// sig returns the key as signatures hold it, eight bits next to their
// complement. Two that differ share a bit if one of them is inverted.
func (key segKey) sig() uint32 {
	return uint32(key>>8) | uint32(^key)&0xFF00
}

// bucketFilter leads a scan past the routes of a bucket that a path cannot
// match without loading them, as those of a large route set are not in the L1
// cache. Like every filter here it can only reject what Route.match would.
//
// It goes by the two path segments that tell most of the routes apart:
// "/api/v1/users" and "/api/v1/teams" differ in the third one,
// "/repos/:owner/:repo/issues" and "/repos/:owner/:repo/pulls" in the fourth,
// behind two parameters. By the first of the two it lists the routes, so that a
// scan does not grow with the bucket: a path can match those in the list for its
// own segment, and those that leave the segment open.
//
// On the way through these the scan reads their signatures. A signature shares a
// bit with the mask that a pathScan holds of a path exactly where something rules
// the route out: 15 bits are for the slash counts the route does not match, 16
// for its second segment. What the route leaves open is zero. A route that leaves
// the segment open behind a constant, as "/files/img-:id" does, has that compared.
//
// The lists hold positions in the bucket, in order, so that these mean the same
// with and without a filter to Next, routeIndexInTree and SkipUnmatchedRoutes.
type bucketFilter struct {
	routes  []filterRoute // parallel to the bucket, and one more for the end of it
	slots   []listSlot    // the lists by key, open-addressed: a power of two of them, at most half in use
	first   firstResource
	shift   uint8 // 16-log2(len(slots)): a key is a hash, its upper bits are the slot
	listSeg uint8 // the segment of the lists
	sigSeg  uint8 // the segment in the signatures, or noSegment
}

// firstResource stands for the first two endpoints of a bucket, which are often
// for the same resource, as "/users" and "/users/:id" are. To compare the
// constant the first one starts with and the number of '/' takes a fraction of
// what askFilter does. So what an app registers right behind its middleware needs
// no scan.
type firstResource struct {
	at        uint32    // the position of the first one
	part      segPart   // of its constant, counted from the start of the path
	notCounts [2]uint16 // of both, as in routeKeys
}

// filterRoute is what a scan reads of a route on its way.
type filterRoute struct {
	sig  uint32
	next uint32  // the route that follows it in its list, or the bucket's length
	open uint32  // the first route from it on that leaves the segment open, or the bucket's length
	part segPart // of one that leaves the segment open behind a constant, else 0
}

// listSlot leads to the list of a key. segOpen marks a free one.
type listSlot struct {
	first uint32 // the first route in the list, or the bucket's length
	key   segKey
}

// slot returns the slot that holds key, or the free one it belongs in.
func (f *bucketFilter) slot(key segKey) *listSlot {
	last := len(f.slots) - 1
	for i := int(key >> (f.shift & 15)); ; i++ {
		if slot := &f.slots[i&last]; slot.key == key || slot.key == segOpen {
			return slot
		}
	}
}

// pathScan is a scan through a filtered bucket for a path. DefaultCtx keeps the
// last one, so that each hop of a middleware chain goes on where the one ahead of
// it stopped.
type pathScan struct {
	filter *bucketFilter // the filter it is for; nil while there is none for the path
	mask   uint32        // see bucketFilter
	seg    uint32        // where the segment of the lists starts in the path
	first  uint32        // the first route in the list for the path
	listed uint32        // the first one there that is not ruled out, at or after from
	from   uint32        // where the last step of the scan started
}

// nextCandidate returns the index of the first route at or after i that f, the
// filter of the bucket, lets through for the request, or the bucket's length when
// there is none. not is 0, or sigMiddleware to pass over middleware.
//
// While there is no scan for the path, it tries to do without, see firstResource.
// A scan goes on where the last call left off, so that the hops of a request go
// through the lists once between them. Only for a route ahead of there, as after
// Endpoint, it starts over.
func (c *DefaultCtx) nextCandidate(f *bucketFilter, i int, not uint32) int {
	s, routes := &c.scan, f.routes
	mask, at := s.mask, s.listed
	if s.filter != f {
		if first := int(f.first.at); (i == first || i < first && not != 0) && f.first.part.leads(c.detectionPath[:cap(c.detectionPath)]) {
			count := min(uint(c.slashes.count), filterMaxCount)
			if f.first.notCounts[0]>>count&1 == 0 {
				return first
			}
			if f.first.notCounts[1]>>count&1 == 0 {
				return first + 1
			}
		}
		mask, at = c.askFilter(f)
	} else if i < int(s.from) {
		at = s.first
	}
	for int(at) < i || routes[at].sig&mask != 0 {
		at = routes[at].next
	}
	s.listed, s.from = at, uint32(i) //nolint:gosec // G115 - a position in the bucket

	mask |= not
	for routes[at].sig&mask != 0 {
		at = routes[at].next
	}
	for open := routes[i].open; open < at; {
		if route := &routes[open]; route.sig&mask == 0 {
			if route.part == 0 {
				return int(open)
			}
			return f.nextWithPart(int(open), int(at), mask, c.detectionPath[s.seg:cap(c.detectionPath)])
		}
		// The next one is mostly open, too: with a branch, the CPU goes on with it before that is loaded.
		open++
		if next := routes[open].open; next != open {
			open = next
		}
	}
	return int(at)
}

// nextWithPart is the loop at the end of nextCandidate for a bucket where some of
// the open routes start the segment with a constant. These mostly follow each
// other, so it goes from one run of open routes to the next.
func (f *bucketFilter) nextWithPart(open, at int, mask uint32, segment []byte) int {
	for open < at {
		next, run := at, f.routes[open:at]
		for i := range run {
			route := &run[i]
			if int(route.open) != open+i {
				next = int(route.open)
				break
			}
			// A single branch for all of it, which mostly goes the same way: the product is 0 without a constant, too.
			from, text := int(route.part&0xFF), uint32(route.part&^0xFF)
			if from+4 <= len(segment) && uint64(binary.LittleEndian.Uint32(segment[from:from+4])<<8^text)*uint64(text)|uint64(route.sig&mask) == 0 {
				return open + i
			}
		}
		open = next
	}
	return at
}

// askFilter starts a scan through f for the detection path of c. It returns the
// mask for the signatures, and the first route in the list for the path.
func (c *DefaultCtx) askFilter(f *bucketFilter) (mask, first uint32) { //nolint:nonamedreturns // gocritic's unnamedResult asks for names
	mask = uint32(1) << min(uint(c.slashes.count), filterMaxCount)
	if f.sigSeg != noSegment {
		key, _ := c.segmentKey(f.sigSeg)
		mask |= ^key.sig() << 16
	}
	key, from := c.segmentKey(f.listSeg)
	first = f.slot(key).first
	c.scan.filter, c.scan.mask, c.scan.first, c.scan.seg = f, mask, first, uint32(from) //nolint:gosec // G115 - a position in the path
	return mask, first
}

// segmentKey returns the key of segment seg, counted from 0, of the detection
// path, and where it starts: at the end of the path if there is none.
func (c *DefaultCtx) segmentKey(seg uint8) (key segKey, from int) { //nolint:nonamedreturns // gocritic's unnamedResult asks for names
	n := len(c.detectionPath)
	if int(seg) >= c.slashes.count {
		return segAbsent, n
	}
	start := c.slashes.bits // its lowest bit is the '/' ahead of the segment
	for range seg {
		start &= start - 1
	}
	from = bits.TrailingZeros64(start) + 1
	to := n
	if end := start & (start - 1); end != 0 {
		to = bits.TrailingZeros64(end)
	} else if n > slashBits {
		// The bitmap does not cover the whole path
		path, at := utils.UnsafeString(c.detectionPath), 0
		for range seg {
			at = c.slashes.next(path, at+1)
		}
		from, to = at+1, c.slashes.next(path, at+1)
	}
	buf := c.detectionPath[:n+swar.WordLen]
	if size := to - from; size <= swar.WordLen { // as in hashSegment, without the call
		return hashWord(swar.Load8(buf, from)&leadingBytes[size&15], hashSeed), from
	}
	return hashSegment(buf, from, to), from
}

// A segPart stands for the constant that a path segment starts with, ahead of a
// parameter: its last three bytes, and in the lowest byte where they are in the
// segment. 0 is for a shorter constant.
type segPart uint32

func partOf(constant []byte) segPart {
	at := min(len(constant)-3, 0xFF)
	if at < 0 {
		return 0
	}
	return segPart(at) | segPart(constant[at])<<8 | segPart(constant[at+1])<<16 | segPart(constant[at+2])<<24
}

// leads reports whether path, which starts with the segment, may start with the
// constant that part stands for.
func (part segPart) leads(path []byte) bool {
	at := int(part & 0xFF)
	return at+4 <= len(path) && segPart(binary.LittleEndian.Uint32(path[at:at+4]))<<8 == part&^0xFF
}

// hashSegment returns the key of the segment buf[from:to]. It reads up to
// swar.WordLen bytes past from, also those past to.
func hashSegment(buf []byte, from, to int) segKey {
	n, hash := to-from, uint64(hashSeed)
	if n <= swar.WordLen {
		return hashWord(swar.Load8(buf, from)&leadingBytes[n&15], hash)
	}
	// A word at a time, the last one overlapping
	for hash ^= uint64(n); to-from > swar.WordLen; from += swar.WordLen {
		hi, lo := bits.Mul64(swar.Load8(buf, from)^hashMul, hash)
		hash = hi ^ lo
	}
	return hashWord(swar.Load8(buf, to-swar.WordLen), hash)
}

const hashMul, hashSeed = 0xa0761d6478bd642f, 0xe7037ed1a0b428db

// hashWord returns the key of a segment from its last word and the hash of those ahead.
func hashWord(last, hash uint64) segKey {
	hi, lo := bits.Mul64(last^hashMul, hash)
	return segKey((hi ^ lo) >> 48)
}

// leadingBytes[n] covers the first n bytes of a little-endian word.
var leadingBytes = [16]uint64{0, 1<<8 - 1, 1<<16 - 1, 1<<24 - 1, 1<<32 - 1, 1<<40 - 1, 1<<48 - 1, 1<<56 - 1, 1<<64 - 1}

// routeKeys is what a bucketFilter goes by in a route. It follows from the
// pattern, so the copies of a route share it. The zero value rules nothing out.
type routeKeys struct {
	segs [filterSegments]segKey
	// notCounts has bit n set if no path with n '/' matches, bit filterMaxCount
	// standing for that many or more
	notCounts uint16
	// partSeg is the first open segment that a constant starts, and part is that one
	partSeg uint8
	part    segPart
}

// key returns the key for a segment, which may be noSegment.
func (keys *routeKeys) key(seg uint8) segKey {
	if seg == noSegment {
		return segOpen
	}
	return keys.segs[seg]
}

// computeKeys fills the keys of a route from its parser and, where it has no
// parameters, from path, which match compares then.
//
// A path segment counts only where every path the route matches has the same
// one, or has none, there. A parameter leaves its segment open, and one that
// does not end with the segment what is behind it as well.
func (parser *routeParser) computeKeys(path string, use bool) { //nolint:revive // flag-parameter: a prefix goes on behind its pattern
	keys := &parser.keys
	*keys = routeKeys{}

	lowest, highest, bounded := int(parser.minSlashes), int(parser.maxSlashes), parser.maxBounded
	segs := parser.segs
	if len(parser.params) == 0 {
		lowest = strings.Count(path, string(slashDelimiter))
		highest, bounded = lowest, true
		segs = []routeSegment{{Const: path}}
	}
	keys.notCounts = uint16(1)<<min(max(lowest, 0), filterMaxCount) - 1
	if bounded && !use && highest < filterMaxCount {
		keys.notCounts |= sigMiddleware - uint16(1)<<(max(highest, -1)+1)
	}

	text := make([]byte, 0, 64) // of the path segment at, which open says a parameter is in
	at, open := -1, false
	set := func() {
		if at >= 0 && at < filterSegments && !open {
			keys.segs[at] = hashSegment(append(text, make([]byte, swar.WordLen)...), 0, len(text))
		}
	}
	for i := range segs {
		seg := &segs[i]
		if seg.IsParam {
			if keys.part == 0 && uint(at) < filterSegments {
				keys.part, keys.partSeg = partOf(text), uint8(at) //nolint:gosec // G115 - less than filterSegments
			}
			if !seg.EndsAtSlash {
				return
			}
			open = true
			continue
		}
		constant := seg.Const
		if seg.HasOptionalSlash {
			constant = constant[:len(constant)-1]
		}
		for {
			head, tail, found := strings.Cut(constant, string(slashDelimiter))
			text = append(text, head...)
			if !found {
				break
			}
			set()
			at, open, text, constant = at+1, false, text[:0], tail
		}
		if seg.HasOptionalSlash {
			// Behind it, the path may end or go on.
			set()
			return
		}
	}
	if use {
		// The path may go on, but not within the last segment, unless that is still empty.
		if len(text) > 0 {
			set()
		}
		return
	}
	set()
	for at++; at < filterSegments; at++ {
		keys.segs[at] = segAbsent
	}
}

// filterBuilder builds the filters of an app's route buckets. It keeps its
// scratch space from one to the next.
type filterBuilder struct {
	keys  []segKey
	group []*Route
	cells [filterSegments][256]uint32 // the number of routes with a key, by its upper half; all zero in between
}

// build returns the filter for routes, a bucket, or nil when there is less to
// rule out than filterMinBucket, or no segment that tells its routes apart. other is the bucket another method has for the
// tree path, or nil. Its filter serves both if their routes have the same
// patterns, as those of GET and HEAD mostly do.
func (b *filterBuilder) build(routes []*Route, other *routeBucket) *bucketFilter {
	limited := 0
	for _, route := range routes {
		if !route.star && (!route.root || !route.use) {
			limited++
		}
	}
	if limited < filterMinBucket {
		return nil
	}
	if other != nil && slices.EqualFunc(routes, other.routes, func(x, y *Route) bool {
		return x.use == y.use && x.routeParser.keys == y.routeParser.keys
	}) {
		return other.filter
	}
	listSeg := b.firstSegment(routes)
	if listSeg == noSegment {
		return nil
	}
	f := &bucketFilter{listSeg: listSeg, first: firstResourceOf(routes)}
	b.list(f, routes)
	f.sigSeg = b.secondSegment(f, routes)
	for i, route := range routes {
		keys := &route.routeParser.keys
		sig := uint32(keys.notCounts)
		if route.use {
			sig |= sigMiddleware
		}
		if key := keys.key(f.sigSeg); key != segOpen {
			sig |= key.sig() << 16
		}
		f.routes[i].sig = sig
		if f.listSeg == keys.partSeg {
			f.routes[i].part = keys.part
		}
	}
	return f
}

// firstResourceOf returns the firstResource of a bucket.
func firstResourceOf(routes []*Route) firstResource {
	at := slices.IndexFunc(routes, func(route *Route) bool { return !route.use })
	if at < 0 {
		return firstResource{}
	}
	first := firstResource{at: uint32(at), part: resourcePart(routes[at])} //nolint:gosec // G115 - a position in the bucket
	first.notCounts = [2]uint16{routes[at].routeParser.keys.notCounts, math.MaxUint16}
	if rest := routes[at+1:]; len(rest) > 0 && !rest[0].use {
		first.notCounts[1] = rest[0].routeParser.keys.notCounts
	}
	return first
}

// resourcePart returns the segPart of the constant that starts the paths of an
// endpoint, or 0 if there is another one behind it.
func resourcePart(route *Route) segPart {
	if len(route.Params) > 0 && slices.ContainsFunc(route.routeParser.segs[1:], func(seg routeSegment) bool {
		return !seg.IsParam && seg.Const != string(slashDelimiter)
	}) {
		return 0
	}
	return partOf([]byte(knownPrefix(route)))
}

// firstSegment returns the path segment that tells most of routes apart, or
// noSegment when none cuts what a scan goes through by half.
func (b *filterBuilder) firstSegment(routes []*Route) uint8 {
	var costs [filterSegments]int64
	b.addCosts(&costs, routes, 0)
	n := int64(len(routes))
	for _, route := range routes {
		if keys := &route.routeParser.keys; keys.part != 0 {
			costs[keys.partSeg] -= n - n/8 // comparing the constant takes a fraction of what the route does
		}
	}
	return cheapest(&costs, n*n/2)
}

// secondSegment returns the path segment that tells most of the routes apart
// which f lists together, or noSegment when that would not save a request half
// a route.
func (b *filterBuilder) secondSegment(f *bucketFilter, routes []*Route) uint8 {
	var costs [filterSegments]int64
	for _, slot := range f.slots {
		b.group = b.group[:0]
		for at := slot.first; int(at) < len(routes); at = f.routes[at].next {
			b.group = append(b.group, routes[at])
		}
		if len(b.group) > 1 {
			// 0x9E37 spreads the slash counts, which tell routes apart already, over the cells
			b.addCosts(&costs, b.group, 0x9E37)
		}
	}
	// The routes of a list have the same listSeg, so its cost is that of having no second segment.
	return cheapest(&costs, costs[f.listSeg]-int64(len(routes)/2))
}

// cheapest returns the segment with the lowest cost, or noSegment when none is below limit.
func cheapest(costs *[filterSegments]int64, limit int64) uint8 {
	best := uint8(noSegment)
	for seg, cost := range costs {
		if cost < limit {
			best, limit = uint8(seg), cost
		}
	}
	return best
}

// addCosts adds up for each path segment how many of routes a request for each
// of them goes through if that segment tells them apart: those that have the
// same key there, and those that leave it open. With a spread, only those that
// match as many '/', too.
func (b *filterBuilder) addCosts(costs *[filterSegments]int64, routes []*Route, spread uint16) {
	for _, route := range routes {
		keys := &route.routeParser.keys
		salt := keys.notCounts * spread
		for seg, key := range &keys.segs {
			if key == segOpen {
				costs[seg] += int64(len(routes))
				continue
			}
			cell := &b.cells[seg][(uint16(key)^salt)>>8]
			costs[seg] += 2*int64(*cell) + 1 // what one more adds to the square of their number
			*cell++
		}
	}
	for _, route := range routes {
		salt := route.routeParser.keys.notCounts * spread
		for seg, key := range &route.routeParser.keys.segs {
			b.cells[seg][(uint16(key)^salt)>>8] = 0
		}
	}
}

// list fills the lists of f, which go by f.listSeg.
func (b *filterBuilder) list(f *bucketFilter, routes []*Route) {
	b.keys = b.keys[:0]
	for _, route := range routes {
		if key := route.routeParser.keys.key(f.listSeg); key != segOpen {
			b.keys = append(b.keys, key)
		}
	}
	slices.Sort(b.keys)
	size, distinct := 8, len(slices.Compact(b.keys))
	for size < 2*distinct && size < 1<<16 { // as many as there are keys, one of which marks a free slot
		size *= 2
	}
	end := uint32(len(routes)) //nolint:gosec // G115 - a position in the bucket
	f.routes = make([]filterRoute, len(routes)+1)
	f.routes[end] = filterRoute{next: end, open: end}
	f.slots = slices.Repeat([]listSlot{{first: end}}, size)
	f.shift = uint8(16 - bits.TrailingZeros(uint(size))) //nolint:gosec // G115 - size is a small power of two

	// Each route goes to the front of its list, so the last one goes first.
	for i, route := range slices.Backward(routes) {
		at, key := uint32(i), route.routeParser.keys.key(f.listSeg) //nolint:gosec // G115 - a position in the bucket
		f.routes[i].open = f.routes[i+1].open
		if key == segOpen {
			f.routes[i].open = at
			continue
		}
		slot := f.slot(key)
		slot.key, f.routes[i].next, slot.first = key, slot.first, at
	}
}
