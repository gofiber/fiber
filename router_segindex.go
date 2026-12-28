// ⚡️ Fiber is an Express inspired web framework written in Go with ☕️
// 🤖 GitHub Repository: https://github.com/gofiber/fiber
// 📌 API Documentation: https://docs.gofiber.io

package fiber

import (
	"math/bits"
	"strings"

	"github.com/gofiber/utils/v2/swar"
)

const (
	// segIndexMinBucket is the number of routes from which a bucket filter can
	// carry a segIndex; below it the heads are read sooner than a path is hashed.
	segIndexMinBucket = 16

	// segIndexMaxDepth bounds how many leading segments a segIndex tries to key on.
	segIndexMaxDepth = 8

	// segHashMul spreads the fingerprints over the slots, see routeTree.slot.
	segHashMul = 0x9E3779B97F4A7C15
)

// segIndex narrows a filtered bucket to the routes a path can match, so that
// the scan does not grow with the bucket. The tree hash covers three bytes,
// which every route of an "/api/v1/" API shares; the index goes by the path's
// first depth segments, "/api/v1/users" for a depth of 3.
//
// A route is listed under those segments when its leading constant fixes them
// (see fixedSegments), and in open otherwise. The routes a path can match are
// in the list of its segments or in open, and the scan merges the two in
// bucket order. Lists hold bucket indexes, so an index means the same to Next,
// routeIndexInTree and the SkipUnmatchedRoutes lookahead as without a segIndex.
type segIndex struct {
	// fixed holds the slots' lists back to back
	fixed []uint32
	// open lists the routes whose leading constant does not fix depth segments
	open []uint32
	segTable
	// depth is how many leading segments the table is keyed on
	depth int
}

// segTable is an open-addressed table with a power-of-two size, at most half full.
type segTable struct {
	slots []segSlot
	// shift is 64-log2(len(slots)), see routeTree.shift
	shift uint32
}

// segSlot locates the list of one key, fixed[from:to]. A key is a
// pathFingerprint, so 0 marks a free slot.
type segSlot struct {
	key  uint64
	from uint32
	to   uint32
}

// newSegTable returns a table for up to n keys.
func newSegTable(n int) segTable {
	size := 8
	for size < n*2 {
		size *= 2
	}
	return segTable{
		slots: make([]segSlot, size),
		shift: uint32(64 - bits.TrailingZeros(uint(size))), //nolint:gosec // G115 - size is a small power of two
	}
}

// slot returns the slot that holds key, or the free one it belongs in.
func (t *segTable) slot(key uint64) *segSlot {
	mask := len(t.slots) - 1
	for i := int(key * segHashMul >> t.shift); ; i++ { //nolint:gosec // G115 - shifted down to an index
		if slot := &t.slots[i&mask]; slot.key == key || slot.key == 0 {
			return slot
		}
	}
}

// newSegIndex builds the index of a bucket, or returns nil when it is small or
// no depth makes the scan at least twice as short.
func newSegIndex(routes []*Route) *segIndex {
	if len(routes) < segIndexMinBucket {
		return nil
	}

	prefixes := make([]string, len(routes))
	depths := make([]int, len(routes))
	var atDepth [segIndexMaxDepth + 1]int // routes that fix exactly that many segments
	for i, route := range routes {
		prefixes[i], depths[i] = fixedSegments(route)
		atDepth[min(depths[i], segIndexMaxDepth)]++
	}

	// The cost of a depth is what a scan reads summed over the routes: each one
	// is found in a list as long as its group, next to every open route.
	var counts segTable
	depth, groups, cost := 0, 0, len(routes)*len(routes)/2
	open := 0
	for d := 1; d <= segIndexMaxDepth; d++ {
		open += atDepth[d-1]
		sum := open * len(routes)
		if sum >= cost {
			break // it only grows with the depth
		}
		if counts.slots == nil {
			counts = newSegTable(len(routes))
		}
		clear(counts.slots)
		found := 0
		for i, prefix := range prefixes {
			if depths[i] < d {
				continue
			}
			key := segmentsKey(prefix, d)
			slot := counts.slot(key)
			if slot.key == 0 {
				slot.key = key
				found++
			}
			sum += 2*int(slot.to) + 1 // what one more route adds to the square of its group
			slot.to++
		}
		if sum < cost {
			depth, groups, cost = d, found, sum
		}
	}
	if depth == 0 {
		return nil
	}

	x := &segIndex{segTable: newSegTable(groups), depth: depth}

	// Count each list, lay them out back to back, then fill them in bucket order.
	keys := make([]uint64, len(routes))
	total := 0
	for i, prefix := range prefixes {
		if depths[i] < depth {
			continue
		}
		keys[i] = segmentsKey(prefix, depth)
		slot := x.slot(keys[i])
		slot.key = keys[i]
		slot.to++
		total++
	}
	var off uint32
	for i := range x.slots {
		n := x.slots[i].to
		x.slots[i].from, x.slots[i].to = off, off
		off += n
	}
	x.fixed = make([]uint32, total)
	x.open = make([]uint32, 0, len(routes)-total)
	for i, key := range keys {
		if key == 0 {
			x.open = append(x.open, uint32(i))
			continue
		}
		slot := x.slot(key)
		x.fixed[slot.to] = uint32(i)
		slot.to++
	}
	return x
}

// fixedSegments returns the leading constant of r and how many leading segments
// it fixes: every path r matches starts with the same ones. The last segment of
// the constant counts only where the path has to end it too: a route without
// parameters is compared in full, or as a prefix up to a boundary (use), and an
// optional trailing slash is dropped at the end of the path alone. A parameter
// right behind the constant may continue the segment instead.
func fixedSegments(r *Route) (prefix string, n int) { //nolint:nonamedreturns // the pair reads better named than by position
	if r.root || r.mount {
		return "", 0
	}
	prefix = knownPrefix(r)
	if prefix == "" {
		return "", 0
	}
	n = strings.Count(prefix, string(slashDelimiter))
	ends := len(r.Params) == 0 || r.routeParser.segs[0].HasOptionalSlash
	if !ends || prefix[len(prefix)-1] == slashDelimiter {
		n--
	}
	return prefix, n
}

// segmentsKey hashes the first depth segments of path. It returns 0, which is
// no fingerprint, when path has fewer.
func segmentsKey(path string, depth int) uint64 {
	end := segmentsEnd(path, depth)
	if end < 0 {
		return 0
	}
	return pathFingerprint(path[:end])
}

// segmentsEnd returns the length of the first depth segments of path, each led
// by its '/', or -1 when path has fewer.
func segmentsEnd(path string, depth int) int {
	i := 0
	for ; i+swar.WordLen <= len(path); i += swar.WordLen {
		m := swar.MatchByteMask(swar.Load8(path, i), slashDelimiter)
		if n := bits.OnesCount64(m); n <= depth {
			depth -= n
			continue
		}
		for ; depth > 0; depth-- {
			m &= m - 1
		}
		return i + swar.FirstLane(m)
	}
	for ; i < len(path); i++ {
		if path[i] != slashDelimiter {
			continue
		}
		if depth == 0 {
			return i
		}
		depth--
	}
	if depth > 0 {
		return -1
	}
	return len(path)
}

// enter points s at the routes x lists for the path. The key is kept for the
// next bucket, as the methods of an API are mostly indexed at one depth.
func (s *routeScan) enter(x *segIndex) {
	if s.depth != x.depth {
		s.key, s.depth = segmentsKey(s.detectionPath, x.depth), x.depth
	}
	s.index, s.open, s.fixed = x, x.open, nil
	if s.key != 0 {
		// The free slot of an unknown key spans no routes
		slot := x.slot(s.key)
		s.fixed = x.fixed[slot.from:slot.to]
	}
}

// skipIndexed is skip for a bucket that carries a segIndex. A scan never goes
// back, so the routes passed over are dropped from the lists.
func (s *routeScan) skipIndexed(f *bucketFilter, i int) int {
	if s.index != f.index {
		s.enter(f.index)
	}
	fixed, open := s.fixed, s.open
	next := len(f.heads)
	for len(fixed) > 0 || len(open) > 0 {
		var candidate int
		if len(open) == 0 || (len(fixed) > 0 && fixed[0] < open[0]) {
			candidate, fixed = int(fixed[0]), fixed[1:]
		} else {
			candidate, open = int(open[0]), open[1:]
		}
		if candidate < i {
			continue
		}
		if h := &f.heads[candidate]; h.rejects(s.head, s.head2, s.slash) ||
			h.probeLen != 0 && s.probes.headRejects(h, s.detectionPath) {
			continue
		}
		next = candidate
		break
	}
	s.fixed, s.open = fixed, open
	return next
}
