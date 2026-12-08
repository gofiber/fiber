package fieldname

import (
	"bytes"
	"slices"

	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// nameSet holds field names as the bits of a hash: a name that is not in it is new for certain, and one that is in
// it may be another name of the same hash. A walk over a header learns from it, for a few instructions per line,
// whether a name may be stored on several lines, which a look at those lines then settles.
type nameSet [16]uint64

// nameHash returns the bit of a nameSet that stands for name, the same one for every case it is spelled in.
func nameHash(name []byte) uint32 {
	n := len(name)
	if n < 3 {
		return uint32(n)
	}
	// The names of one message tend to begin alike (Sec-Fetch-, X-Forwarded-, Access-Control-) and to differ in
	// their length and in how they end. The length is masked for the conversion: all of it is not needed.
	end, mid := name[n-3:], uint32(name[n>>1]|0x20)
	x := uint32(n&0xff) ^ uint32(end[2]|0x20)<<6 ^ uint32(end[1]|0x20)<<12 ^ uint32(end[0]|0x20)<<18 ^ mid<<25
	return x * 0x9E3779B1 >> 22
}

// add puts name into s and reports whether it, or a name of the same hash, was in it already.
func (s *nameSet) add(name []byte) bool {
	h := nameHash(name)
	word, bit := &s[h>>6], uint64(1)<<(h&63)
	seen := *word&bit != 0
	*word |= bit
	return seen
}

// has reports whether name, or a name of the same hash, is in s.
func (s *nameSet) has(name []byte) bool {
	h := nameHash(name)
	return s[h>>6]&(1<<(h&63)) != 0
}

// KeepLineOrder is KeepReceivedOrder for every name h stores on several lines: a proxy MUST NOT change the order of
// the field lines of one name when it forwards a message (RFC 9110 Section 5.3), and fasthttp's Del moves the last
// line into the slot of each line it removes, whatever the two are named. A line added or changed in code follows
// the received ones.
//
// strict accepts the names a recipient makes a decision by the order of, as KeepReceivedOrder's match does: it
// reports false, leaving h as it is, for more than MaxOrderedLines lines of those. The lines of the other names are
// put back while strict's lines and those of repeated names number MaxOrderedLines at most between them, since each
// received line is matched against them, and stay as stored beyond that. So do the names fasthttp files by rules of
// its own (requestSlot), and all but strict's while h holds a trailer section, which a line added under a name it
// announces is filed with.
func KeepLineOrder(h *fasthttp.RequestHeader, raw []byte, strict func(name []byte) bool) bool {
	// One walk tells whether any name may be stored on several lines. In most requests none is, so none is out of
	// order, and that walk is all they pay.
	var once, twice nameSet
	guarded, repeats := 0, false
	h.All()(func(k, _ []byte) bool { // called, not ranged, which heap-allocates the loop state
		if strict(k) {
			guarded++
		}
		if once.add(k) {
			twice.add(k)
			repeats = true
		}
		return true
	})
	switch {
	case guarded > MaxOrderedLines:
		return false
	case !repeats || len(raw) == 0:
		return true
	case HasTrailers(h):
		return KeepReceivedOrder(h, raw, strict)
	}
	repeated := func(name []byte) bool { return strict(name) || twice.has(name) && !requestSlot(name) }
	return KeepReceivedOrder(h, raw, repeated) || KeepReceivedOrder(h, raw, strict)
}

// RepeatedLines returns, as a received header block holds them, the lines of every name h stores on several lines:
// the order KeepStoredOrder puts them back in once removals have moved them, which a response has no received
// block to tell. It returns nil when no name repeats, the usual case, which one walk over h finds out without
// allocating, and for more such lines than MaxOrderedLines, which are then left as stored. The names fasthttp files
// by rules of its own (responseSlot) are left out, Set-Cookie among them, which it stores apart and in order.
func RepeatedLines(h *fasthttp.ResponseHeader) []byte {
	var once, twice nameSet
	repeats := false
	for k := range h.All() {
		// Most responses that set a cookie set several.
		if !isSetCookie(k) && once.add(k) {
			twice.add(k)
			repeats = true
		}
	}
	if !repeats {
		return nil
	}

	var buf [8]orderedLine
	lines, size := buf[:0], 0
	for k, v := range h.All() {
		if !twice.has(k) || responseSlot(k) {
			continue
		}
		if len(lines) == MaxOrderedLines {
			return nil
		}
		lines = append(lines, orderedLine{name: k, value: v, group: len(lines)})
		size += len(k) + len(v) + len(": \r\n")
	}
	// The names that only share a hash go along: there is nothing to put back on their single line.
	if !groupByName(lines) {
		return nil
	}
	stored := make([]byte, 0, size)
	for _, l := range lines {
		stored = append(stored, l.name...)
		stored = append(stored, ": "...)
		stored = append(stored, l.value...)
		stored = append(stored, "\r\n"...)
	}
	return stored
}

// KeepStoredOrder puts the lines of the names in stored, the block RepeatedLines returned before lines were removed
// from h, back in the order it holds them. A line that is not in stored, added or changed since, follows them. It
// leaves h as it is while h holds a trailer section, which a line added under a name it announces is filed with.
func KeepStoredOrder(h *fasthttp.ResponseHeader, stored []byte) {
	if len(stored) == 0 || HasTrailers(h) {
		return
	}
	var names nameSet
	visitReceived(stored, func(k, _ []byte) { names.add(k) })

	var buf [8]orderedLine
	lines := buf[:0]
	for k, v := range h.All() {
		if !names.has(k) || responseSlot(k) {
			continue
		}
		if len(lines) == MaxOrderedLines {
			return
		}
		lines = append(lines, orderedLine{name: k, value: v, group: len(lines), rank: MaxOrderedLines + len(lines)})
	}
	if outOfOrder(stored, lines, &names) {
		rewriteStored(h, lines)
	}
}

// groupByName gives each line the group of the first line of its name and reports whether any name has several.
func groupByName(lines []orderedLine) bool {
	repeated := false
	for i := range lines {
		for j := range i {
			if utils.EqualFold(utils.UnsafeString(lines[j].name), utils.UnsafeString(lines[i].name)) {
				lines[i].group, repeated = lines[j].group, true
				break
			}
		}
	}
	return repeated
}

// outOfOrder ranks lines, each still in a group and at a rank of its own, by the lines of the block raw they equal,
// and reports whether a name's lines are stored in another order than that. names holds the names of lines.
func outOfOrder(raw []byte, lines []orderedLine, names *nameSet) bool {
	if !groupByName(lines) {
		return false
	}
	rankReceived(raw, lines, names.has)
	for g := range lines {
		if lines[g].group == g && !rankedInOrder(lines, g) {
			return true
		}
	}
	return false
}

// rewriteStored is rewriteInRankOrder for a response: it writes every name of lines anew, in rank order. A copy
// rather than one function for both headers, which would add the lines through an interface and so move the
// buffer they are copied into to the heap.
func rewriteStored(h *fasthttp.ResponseHeader, lines []orderedLine) {
	// Copied into one buffer, since the Adds below reuse the buffers Del frees.
	type copied struct{ rank, name, value, end int }
	var (
		space [512]byte
		buf   [8]copied
	)
	arena, ordered := space[:0], buf[:0]
	for _, l := range lines {
		c := copied{rank: l.rank, name: len(arena)}
		arena = append(arena, lines[l.group].name...)
		c.value = len(arena)
		arena = append(arena, l.value...)
		c.end = len(arena)
		ordered = append(ordered, c)
	}
	slices.SortStableFunc(ordered, func(a, b copied) int { return a.rank - b.rank })

	for g, l := range lines {
		if l.group != g {
			continue
		}
		// One canonical spelling lets the byte-exact Del find every line, in either store.
		canonical := IsCanonical(utils.UnsafeString(l.name))
		for _, m := range lines[g+1:] {
			canonical = canonical && (m.group != g || bytes.Equal(m.name, l.name))
		}
		Del(h, utils.UnsafeString(l.name), canonical)
	}
	for _, c := range ordered {
		h.AddBytesKV(arena[c.name:c.value], arena[c.value:c.end])
	}
}

// requestSlot reports whether name is a field a request holds apart from its other lines or adds by rules of its
// own: Host, User-Agent, Content-Type, Content-Length and Cookie hold one value, Connection and Trailer a set, and
// a Transfer-Encoding that is added is dropped. Deleting such a name and adding its lines does not put them back.
func requestSlot(name []byte) bool {
	if len(name) == 0 {
		return false
	}
	s := utils.UnsafeString(name)
	switch name[0] | 0x20 {
	case 'c':
		return utils.EqualFold(s, fasthttp.HeaderConnection) || utils.EqualFold(s, fasthttp.HeaderContentType) ||
			utils.EqualFold(s, fasthttp.HeaderContentLength) || utils.EqualFold(s, fasthttp.HeaderCookie)
	case 'h':
		return utils.EqualFold(s, fasthttp.HeaderHost)
	case 't':
		return utils.EqualFold(s, fasthttp.HeaderTransferEncoding) || utils.EqualFold(s, fasthttp.HeaderTrailer)
	case 'u':
		return utils.EqualFold(s, fasthttp.HeaderUserAgent)
	default:
		return false
	}
}

// responseSlot is requestSlot for a response: Content-Type, Content-Length, Content-Encoding and Server hold one
// value, Connection and Trailer a set, Set-Cookie is stored apart, and a Date or Transfer-Encoding that is added
// is dropped.
func responseSlot(name []byte) bool {
	if len(name) == 0 {
		return false
	}
	s := utils.UnsafeString(name)
	switch name[0] | 0x20 {
	case 'c':
		return utils.EqualFold(s, fasthttp.HeaderConnection) || utils.EqualFold(s, fasthttp.HeaderContentType) ||
			utils.EqualFold(s, fasthttp.HeaderContentLength) || utils.EqualFold(s, fasthttp.HeaderContentEncoding)
	case 'd':
		return utils.EqualFold(s, fasthttp.HeaderDate)
	case 's':
		return utils.EqualFold(s, fasthttp.HeaderServer) || isSetCookie(name)
	case 't':
		return utils.EqualFold(s, fasthttp.HeaderTransferEncoding) || utils.EqualFold(s, fasthttp.HeaderTrailer)
	default:
		return false
	}
}

// isSetCookie reports whether name is Set-Cookie.
func isSetCookie(name []byte) bool {
	const setCookie = fasthttp.HeaderSetCookie
	return len(name) == len(setCookie) && utils.EqualFold(utils.UnsafeString(name), setCookie)
}
