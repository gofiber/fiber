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
	filterSegments = 16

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

// with returns one key for key and next, in that order.
func (key segKey) with(next segKey) segKey {
	return segKey(uint32(key)*0x9E3779B1>>16) ^ next
}

// bucketFilter leads a scan past the routes of a bucket that a path cannot
// match without loading them, as those of a large route set are not in the L1
// cache. Like every filter here it can only reject what Route.match would.
//
// It goes by the path segments that tell most of the routes apart:
// "/api/v1/users" and "/api/v1/teams" differ in the third one,
// "/repos/:owner/:repo/issues" and "/repos/:owner/:repo/pulls" in the fourth,
// behind two parameters. By that segment it lists the routes, or by several where
// many share each of them, as in "/api/v1/users/list". So a scan does not grow with
// the bucket: a path can match those in the list for its own segments, and those
// that leave one of them open. One that starts a segment with a constant, its lead,
// as "/files/img-:id" does, is in a list as well: by the first bytes of that, see
// leadLength.
//
// On the way through these the scan reads their signatures. A signature shares a
// bit with the mask that a pathScan holds of a path exactly where something rules
// the route out: 15 bits are for the slash counts the route does not match, 16
// for one more segment. What the route leaves open is zero. A route listed by
// its lead has the end of that compared as well.
//
// The lists hold positions in the bucket, in order, so that these mean the same
// with and without a filter to Next, routeIndexInTree and SkipUnmatchedRoutes.
type bucketFilter struct {
	routes   []filterRoute // parallel to the bucket, and one more for the end of it
	slots    []listSlot    // the lists by key, open-addressed: a power of two of them, at most half in use
	moreRuns []segmentRun  // the segments of the lists behind run
	first    firstResource
	run      segmentRun // the segments of the lists, or the first of them
	sigSeg   uint8      // the segment in the signatures, or noSegment
	leadSeg  uint8      // the segment of the leads
	lead     uint8      // how many bytes of them, with the '/' ahead, the lists go by, or 0 for no such lists
}

// segmentRun is a run of neighboring path segments, from first to the one ahead of
// end. To read them as one text takes hardly longer than to read one of them.
type segmentRun struct {
	first, end uint8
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
	open uint32  // the first route from it on that is in no list, or the bucket's length
	part segPart // what is compared of its lead if it is listed by that
}

// listSlot leads to the list of a key. segOpen marks a free one.
type listSlot struct {
	first uint32 // the first route in the list, or the bucket's length
	key   segKey
}

// slot returns the slot that holds key, or the free one it belongs in.
func (f *bucketFilter) slot(key segKey) *listSlot {
	last := len(f.slots) - 1
	home := uint32(key) * uint32(len(f.slots)) >> 16 //nolint:gosec // G115 - at most 1<<16. The upper bits of the key, which is a hash
	for i := int(home); ; i++ {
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
	listed uint32        // the first route in the list for the path that is not ruled out, at or after from
	byLead uint32        // the same in the list by the lead
	leadAt uint32        // where the segment of the leads starts in the path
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
	if s.filter != f || i < int(s.from) {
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
	}
	for int(at) < i || routes[at].sig&mask != 0 {
		at = routes[at].next
	}
	s.listed, s.from = at, uint32(i) //nolint:gosec // G115 - a position in the bucket

	mask |= not
	for routes[at].sig&mask != 0 {
		at = routes[at].next
	}
	if f.lead != 0 {
		return c.nextWithLead(f, i, at, mask, not)
	}
	return f.nextOpen(i, at, mask)
}

// nextWithLead is the rest of nextCandidate for a bucket with lists by a lead.
func (c *DefaultCtx) nextWithLead(f *bucketFilter, i int, listed, mask, not uint32) int {
	at, segment := c.scan.byLead, c.detectionPath[c.scan.leadAt:cap(c.detectionPath)]
	for {
		route := &f.routes[at]
		if int(at) >= i && route.sig&mask == 0 && (route.part == 0 || route.part.leads(segment)) {
			break
		}
		at = route.next
	}
	if not == 0 {
		c.scan.byLead = at
	}
	return f.nextOpen(i, min(at, listed), mask)
}

// nextOpen returns the first route at or after i that is in no list and that mask
// does not rule out, or at if that is ahead of it.
func (f *bucketFilter) nextOpen(i int, at, mask uint32) int {
	for open := f.routes[i].open; open < at; {
		if f.routes[open].sig&mask == 0 {
			return int(open)
		}
		// The next one is mostly open, too: with a branch, the CPU goes on with it before that is loaded.
		open++
		if next := f.routes[open].open; next != open {
			open = next
		}
	}
	return int(at)
}

// askFilter starts a scan through f for the detection path of c. It returns the
// mask for the signatures, and the first route in the list for the path.
func (c *DefaultCtx) askFilter(f *bucketFilter) (mask, first uint32) { //nolint:nonamedreturns // gocritic's unnamedResult asks for names
	mask = uint32(1) << min(uint(c.slashes.count), filterMaxCount)
	if f.sigSeg != noSegment {
		key, _ := c.segmentKey(f.sigSeg, f.sigSeg+1)
		mask |= ^key.sig() << 16
	}
	key, _ := c.segmentKey(f.run.first, f.run.end)
	for _, run := range f.moreRuns {
		next, _ := c.segmentKey(run.first, run.end)
		key = key.with(next)
	}
	first = f.slot(key).first
	c.scan.filter, c.scan.mask = f, mask
	if f.lead != 0 {
		c.askLead(f)
	}
	return mask, first
}

// askLead is the part of askFilter for the routes listed by their lead.
func (c *DefaultCtx) askLead(f *bucketFilter) {
	first, n := uint32(len(f.routes)-1), len(c.detectionPath) //nolint:gosec // G115 - a position in the bucket
	_, from := c.segmentKey(f.leadSeg, f.leadSeg+1)
	if to := from - 1 + int(f.lead); to <= n {
		first = f.slot(hashSegment(c.detectionPath[:n+swar.WordLen], from-1, to)).first
	}
	c.scan.byLead, c.scan.leadAt = first, uint32(from) //nolint:gosec // G115 - a position in the path
}

// segmentKey returns the key of the segments of the detection path from first,
// counted from 0, up to end or the end of the path, and where they start: at the
// end of the path if there is none.
func (c *DefaultCtx) segmentKey(first, end uint8) (key segKey, from int) { //nolint:nonamedreturns // gocritic's unnamedResult asks for names
	n, count := len(c.detectionPath), c.slashes.count
	if int(first) >= count {
		return segAbsent, n
	}
	slash, to := c.slashes.bits, n // the lowest bit is the '/' ahead of the segments
	for range first {
		slash &= slash - 1
	}
	from = bits.TrailingZeros64(slash) + 1
	if int(end) < count {
		for range end - first {
			slash &= slash - 1
		}
		to = bits.TrailingZeros64(slash)
	}
	if slash == 0 {
		// The bitmap does not go that far
		path, at := utils.UnsafeString(c.detectionPath), 0
		for range first {
			at = c.slashes.next(path, at+1)
		}
		from, to = at+1, n
		if int(end) < count {
			for range end - first {
				at = c.slashes.next(path, at+1)
			}
			to = at
		}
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
	depth   uint8 // how many segments the pattern has, up to filterSegments
	part    segPart
}

// all returns a key for all segments in segs, a bit for each, or segOpen if the
// route leaves one of them open. It tells routes apart as segmentKey does, but is
// no key of a path.
func (keys *routeKeys) all(segs uint16) segKey {
	key := segOpen
	for ; segs != 0; segs &= segs - 1 {
		next := keys.segs[bits.TrailingZeros16(segs)&(filterSegments-1)]
		if next == segOpen {
			return segOpen
		}
		key = key.with(next)
	}
	return key
}

// segmentKey returns what DefaultCtx.segmentKey does for every path the route
// matches, or segOpen if that is not the same.
func (parser *routeParser) segmentKey(first, end uint8) segKey {
	if end-first == 1 {
		return parser.keys.segs[first]
	}
	if slices.Contains(parser.keys.segs[first:end], segOpen) {
		return segOpen
	}
	text, at := make([]byte, 0, 64), -1 // the segments, with the '/' ahead of each
	for i := range parser.segs {
		if parser.segs[i].IsParam {
			continue
		}
		for _, char := range []byte(parser.segs[i].Const) {
			if char == slashDelimiter {
				at++
			}
			if at >= int(first) && at < int(end) {
				text = append(text, char)
			}
		}
	}
	if len(text) == 0 {
		return segAbsent
	}
	return hashSegment(append(text, make([]byte, swar.WordLen)...), 1, len(text))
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
			keys.depth = uint8(min(at+1, filterSegments)) //nolint:gosec // G115 - capped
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
	keys   []segKey // of the lists, by route
	sorted []segKey
	group  []*Route
	leads  []string
	salts  []uint16
	cells  [filterSegments + 1][256]uint32 // the number of routes with a key, by its upper half; all zero in between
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
		// All that is in a filter follows from these. The keys could be the same for other segments, too.
		return x.use == y.use && (x.routeParser == y.routeParser || slices.Equal(x.routeParser.segs, y.routeParser.segs))
	}) {
		return other.filter
	}
	f := &bucketFilter{first: firstResourceOf(routes)}
	segs := b.choose(f, routes)
	if segs == 0 {
		return nil
	}
	// What else the lists can go by shows once they are there.
	var costs segmentCosts
	for more := segs; more != 0; more = f.moreSegments(routes, segs, &costs) {
		segs |= more
		runs := segmentRuns(segs)
		f.run, f.moreRuns = runs[0], runs[1:]
		b.list(f, routes)
		costs = b.listCosts(f, routes)
	}
	f.sigSeg = b.sigSegment(f, routes, &costs)
	for i, route := range routes {
		keys := &route.routeParser.keys
		sig := uint32(keys.notCounts)
		if route.use {
			sig |= sigMiddleware
		}
		if f.sigSeg != noSegment && keys.segs[f.sigSeg] != segOpen {
			sig |= keys.segs[f.sigSeg].sig() << 16
		}
		f.routes[i].sig, f.routes[i].part = sig, keys.part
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

// segmentRuns returns the runs in segs, which has a bit for each segment.
func segmentRuns(segs uint16) []segmentRun {
	var runs []segmentRun
	for segs != 0 {
		first := bits.TrailingZeros16(segs)
		end := first + bits.TrailingZeros16(^(segs >> first))
		runs = append(runs, segmentRun{first: uint8(first), end: uint8(end)}) //nolint:gosec // G115 - at most filterSegments
		segs = segs >> end << end
	}
	return runs
}

// moreSegments returns the segments that the lists of f, which go by segs, can go
// by as well, since all routes in them have these: the one that tells most of a
// list apart, which would be read for the signatures otherwise, and those between
// two runs, which makes one run of them.
func (f *bucketFilter) moreSegments(routes []*Route, segs uint16, costs *segmentCosts) uint16 {
	more := uint16(1)<<bits.Len16(segs) - 1<<f.run.first
	if seg := costs.telling(len(routes)); seg != noSegment {
		more |= 1 << seg
	}
	more &^= segs
	for i := 0; i < len(routes) && more != 0; i++ {
		if int(f.routes[i].open) == i {
			continue // in no list
		}
		for rest := more; rest != 0; rest &= rest - 1 {
			if seg := bits.TrailingZeros16(rest); routes[i].routeParser.keys.segs[seg] == segOpen {
				more &^= 1 << seg
			}
		}
	}
	return more
}

// choose returns the segments for the lists of f, so that a scan goes through the
// fewest of routes, or 0 if that does not cut it by half. It is the same ones for
// all, or it sets the leads in one, and returns those that suit the others.
func (b *filterBuilder) choose(f *bucketFilter, routes []*Route) uint16 {
	n, withLead := int64(len(routes)), uint(0)
	for _, route := range routes {
		if keys := &route.routeParser.keys; keys.part != 0 {
			withLead |= 1 << keys.partSeg
		}
	}
	segs, least := b.listSegments(routes, n)
	for ; withLead != 0; withLead &= withLead - 1 {
		seg := uint8(bits.TrailingZeros(withLead)) //nolint:gosec // G115 - less than filterSegments
		b.group, b.leads = b.group[:0], b.leads[:0]
		for _, route := range routes {
			if keys := &route.routeParser.keys; keys.part != 0 && keys.partSeg == seg {
				b.leads = append(b.leads, route.routeParser.lead())
			} else {
				b.group = append(b.group, route)
			}
		}
		lead, cost := leadLength(b.leads, n)
		others, rest := b.listSegments(b.group, n)
		if cost += rest; cost < least {
			segs, least, f.leadSeg, f.lead = others, cost, seg, lead
		}
	}
	if least >= n*n/2 {
		return 0
	}
	return segs
}

// listSegments returns the segments that the lists for routes, some of the n in a
// bucket, go by best, and how many of them the requests go through then. To read
// one more takes as long as to go past about four routes, so there is more than
// one only if that saves more. moreSegments adds those that come for free.
func (b *filterBuilder) listSegments(routes []*Route, n int64) (segs uint16, least int64) { //nolint:nonamedreturns // gocritic's unnamedResult asks for names
	var costs segmentCosts
	b.addCosts(&costs, routes, n, 0, 0)
	seg := costs.cheapest(math.MaxInt64)
	segs, least = 1<<seg, costs[seg]
	for least > 5*n { // a request goes through one at least
		costs = segmentCosts{}
		b.addCosts(&costs, routes, n, segs, 0)
		if seg = costs.cheapest(least - 4*n); seg == noSegment {
			break
		}
		segs, least = segs|1<<seg, costs[seg]
	}
	return segs, least
}

// slashSpread spreads the slash counts over the cells of addCosts, as they rule
// out routes on the way already.
const slashSpread = 0x9E37

// listCosts returns what addCosts does for the lists of f.
func (b *filterBuilder) listCosts(f *bucketFilter, routes []*Route) segmentCosts {
	var costs segmentCosts
	for _, slot := range f.slots {
		b.group = b.group[:0]
		for at := slot.first; int(at) < len(routes); at = f.routes[at].next {
			b.group = append(b.group, routes[at])
		}
		if len(b.group) > 1 {
			b.addCosts(&costs, b.group, int64(len(b.group)), 0, slashSpread)
		}
	}
	return costs
}

// sigSegment returns the segment for the signatures of f, whose lists have costs, or
// noSegment.
func (b *filterBuilder) sigSegment(f *bucketFilter, routes []*Route, costs *segmentCosts) uint8 {
	// Every request goes past the routes in no list. Most middleware tells nothing apart.
	b.group = b.group[:0]
	for at := f.routes[0].open; int(at) < len(routes); at = f.routes[at+1].open {
		if route := routes[at]; route.routeParser.keys.segs != [filterSegments]segKey{} {
			b.group = append(b.group, route)
		}
	}
	if n := int64(len(b.group)); n > 1 {
		var open segmentCosts
		b.addCosts(&open, b.group, n, 0, slashSpread)
		for seg, cost := range open {
			costs[seg] += cost * int64(len(routes)) / n
		}
	}
	return costs.telling(len(routes))
}

// segmentCosts is how many routes the requests for a bucket go through, by the
// path segment that tells these apart. The last one is for none.
type segmentCosts [filterSegments + 1]int64

// telling returns the segment that rules out most of the n routes in a bucket on
// their way, or noSegment when that would not save a request half a route.
func (costs *segmentCosts) telling(n int) uint8 {
	return costs.cheapest(costs[filterSegments] - int64(n/2))
}

// cheapest returns the segment with the lowest cost, or noSegment when none is below limit.
func (costs *segmentCosts) cheapest(limit int64) uint8 {
	best := uint8(noSegment)
	for seg, cost := range costs[:filterSegments] {
		if cost < limit {
			best, limit = uint8(seg), cost
		}
	}
	return best
}

// addCosts adds up for each path segment how many of routes the requests for them
// go through if that segment tells them apart next to segs: those with the same
// keys. n go through one that leaves a segment open. A spread tells those with
// other slash counts apart, too.
func (b *filterBuilder) addCosts(costs *segmentCosts, routes []*Route, n int64, segs, spread uint16) {
	depth := 0
	for _, route := range routes {
		depth = max(depth, int(route.routeParser.keys.depth))
	}
	blind := int64(0) // the cost of a segment that tells none apart, as those behind the last one of them all
	b.salts = b.salts[:0]
	for _, route := range routes {
		keys := &route.routeParser.keys
		salt := keys.notCounts * spread
		if segs != 0 {
			key := keys.all(segs)
			if salt = uint16(key) * 0x9E37; key == segOpen {
				keys = &routeKeys{} // open in all of them
			}
		}
		b.salts = append(b.salts, salt)
		none, open := b.count(filterSegments, salt), n
		costs[filterSegments] += none
		if spread != 0 {
			open = none // the slash counts still rule it out
		}
		blind += open
		for seg, key := range keys.segs[:depth] {
			if key == segOpen {
				costs[seg] += open
			} else {
				costs[seg] += b.count(seg, uint16(key)^salt)
			}
		}
	}
	for seg := depth; seg < filterSegments; seg++ {
		costs[seg] += blind
	}
	for i, route := range routes {
		salt := b.salts[i]
		for seg, key := range route.routeParser.keys.segs[:depth] {
			b.cells[seg][(uint16(key)^salt)>>8] = 0
		}
		b.cells[filterSegments][salt>>8] = 0
	}
}

// count adds a route to a cell, and returns what that adds to the square of the
// number in there.
func (b *filterBuilder) count(seg int, key uint16) int64 {
	cell := &b.cells[seg][key>>8]
	*cell++
	return 2*int64(*cell) - 1
}

// lead returns the constant that keys.part stands for, with the '/' ahead of it.
func (parser *routeParser) lead() string {
	for i := range parser.segs[1:] {
		if constant := parser.segs[i].Const; parser.segs[i+1].IsParam {
			if constant = constant[max(strings.LastIndexByte(constant, slashDelimiter), 0):]; len(constant) > 3 {
				return constant
			}
		}
	}
	return ""
}

// listKey returns the key of the list a route is in, or segOpen.
func (f *bucketFilter) listKey(route *Route) segKey {
	parser := route.routeParser
	if f.lead != 0 && parser.keys.part != 0 && parser.keys.partSeg == f.leadSeg {
		if lead := parser.lead(); len(lead) >= int(f.lead) {
			return hashSegment(append([]byte(lead), make([]byte, swar.WordLen)...), 0, int(f.lead))
		}
	}
	key := parser.segmentKey(f.run.first, f.run.end)
	for _, run := range f.moreRuns {
		next := parser.segmentKey(run.first, run.end)
		if key == segOpen || next == segOpen {
			return segOpen
		}
		key = key.with(next)
	}
	return key
}

// leadLength returns how many bytes of leads the lists of a bucket of n routes go
// by, and what that costs as in addCosts: a scan goes through the routes whose
// leads start with the same ones. It has to load every route with a shorter lead,
// which takes about four times as long.
func leadLength(leads []string, n int64) (best uint8, least int64) { //nolint:nonamedreturns // gocritic's unnamedResult asks for names
	slices.Sort(leads) // those that start with the same bytes are next to each other
	lengths := make([]int, len(leads))
	for i, lead := range leads {
		lengths[i] = min(len(lead), math.MaxUint8)
	}
	slices.Sort(lengths)
	least = math.MaxInt64
	for _, length := range slices.Compact(lengths) {
		cost, same := int64(0), int64(0)
		for i, lead := range leads {
			if len(lead) < length {
				cost += 4 * n
				continue
			}
			if i == 0 || !strings.HasPrefix(leads[i-1], lead[:length]) {
				same = 0
			}
			cost += 2*same + 1 // what one more adds to the square of their number
			same++
		}
		if cost < least {
			best, least = uint8(length), cost //nolint:gosec // G115 - capped
		}
	}
	return best, least
}

// list fills the lists of f by what choose has set.
func (b *filterBuilder) list(f *bucketFilter, routes []*Route) {
	b.keys = b.keys[:0]
	for _, route := range routes {
		b.keys = append(b.keys, f.listKey(route))
	}
	b.sorted = append(b.sorted[:0], b.keys...)
	slices.Sort(b.sorted)
	size, distinct := 8, len(slices.Compact(b.sorted))
	if b.sorted[0] == segOpen {
		distinct-- // these are in no list
	}
	for size < 2*distinct && size < 1<<16 { // as many as there are keys, one of which marks a free slot
		size *= 2
	}
	end := uint32(len(routes)) //nolint:gosec // G115 - a position in the bucket
	f.routes = make([]filterRoute, len(routes)+1)
	f.routes[end] = filterRoute{next: end, open: end}
	f.slots = slices.Repeat([]listSlot{{first: end}}, size)

	// Each route goes to the front of its list, so the last one goes first.
	for i, key := range slices.Backward(b.keys) {
		at := uint32(i) //nolint:gosec // G115 - a position in the bucket
		f.routes[i].open = f.routes[i+1].open
		if key == segOpen {
			f.routes[i].open = at
			continue
		}
		slot := f.slot(key)
		slot.key, f.routes[i].next, slot.first = key, slot.first, at
	}
}
