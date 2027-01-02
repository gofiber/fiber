// Package fieldname reads and removes HTTP header fields by name
// case-insensitively (RFC 9110 §5.1).
//
// fasthttp's Peek, PeekAll and Del are byte-exact, which finds every line only
// while it canonicalizes the key; under DisableHeaderNormalizing the store keeps
// the spelling the peer sent, which for HTTP/2 and 3 is lower case.
//
// canonical says whether the caller knows the keys to be canonical — fasthttp
// keeps that private, so it is passed in; see headerlookup.Canonical.
package fieldname

import (
	"bytes"
	"iter"
	"math"
	"net/textproto"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/utils/v2"
	"github.com/gofiber/utils/v2/swar"
	"github.com/valyala/fasthttp"
)

// MaxTrailers is the most trailer names DropTrailers takes on, since it walks the whole header for each.
const MaxTrailers = 16

// MaxOrderedLines is the most lines KeepReceivedOrder and ReceivedOrder rank, since they match each received line
// against them.
const MaxOrderedLines = 64

// Peeker is the part of fasthttp's headers needed to read field lines by name.
type Peeker interface {
	Peek(key string) []byte
	PeekAll(key string) [][]byte
	NormalizingDisabled() bool
	PeekTrailerKeys() [][]byte
	All() iter.Seq2[[]byte, []byte]
	// VisitAll is deprecated in fasthttp in favor of All, but All builds an
	// iterator per call while this walks the store directly. Kept for the reads
	// that run per request and do not need to stop early.
	VisitAll(f func(key, value []byte))
}

// Deleter is the part of fasthttp's headers needed to remove a field by name.
type Deleter interface {
	Del(key string)
	PeekAll(key string) [][]byte
	NormalizingDisabled() bool
	DisableNormalizing() bool
	EnableNormalizing() bool
	PeekTrailerKeys() [][]byte
	All() iter.Seq2[[]byte, []byte]
}

type receivedKey struct{}

// CombineKeeps makes middleware/combine leave the block on the request when it undoes the changes of a handler that
// refused it. The block describes the request header, which stays as that handler left it.
func (receivedKey) CombineKeeps() {}

// orderedLine is a stored line KeepReceivedOrder may move. rank is its place among the received lines, or
// MaxOrderedLines plus its stored place for one that was not received, which so stays behind them in stored order.
type orderedLine struct {
	name, value []byte
	group, rank int
}

// HasTrailers reports whether h holds a trailer section, received or announced.
// Peek and PeekAll fall through to it, so the keyed reads are taken only without one.
func HasTrailers(h Peeker) bool {
	return len(h.PeekTrailerKeys()) > 0
}

// DropTrailers discards a request's trailer section and the names announced for it (RFC 9112 §7.1.2), under which
// no header is read, see InTrailer. It reports false, leaving h as it is, for more than MaxTrailers names.
func DropTrailers(h *fasthttp.RequestHeader) bool {
	keys := h.PeekTrailerKeys()
	if len(keys) == 0 {
		return true
	}
	if len(keys) > MaxTrailers {
		return false
	}
	// Del takes a name's header lines along with its trailer fields, so they are put back after.
	var kept []string
	for k, v := range h.All() {
		if hasKey(keys, k) {
			kept = append(kept, string(k), string(v))
		}
	}
	dropTrailerKeys(h, keys, kept)
	return true
}

// DropResponseTrailers is DropTrailers for a response: an upstream's trailer section, announced names and received
// fields alike, is discarded rather than merged into the header section (RFC 9110 §6.5.1), which is where fasthttp
// returns it when Trailer alone is deleted. It reports false, leaving h as it is, for more than MaxTrailers names.
func DropResponseTrailers(h *fasthttp.ResponseHeader) bool {
	keys := h.PeekTrailerKeys()
	if len(keys) == 0 {
		return true
	}
	if len(keys) > MaxTrailers {
		return false
	}
	// Del takes a name's header lines along with its trailer fields, so they are put back after.
	var kept []string
	for k, v := range h.All() {
		if hasKey(keys, k) {
			kept = append(kept, string(k), string(v))
		}
	}
	dropTrailerKeys(h, keys, kept)
	return true
}

// trailerDeleter is the part of a request or response header the tail of a trailer drop uses; the walk over the
// header lines stays typed, since the iterator allocates when it is reached through an interface.
type trailerDeleter interface {
	DelBytes(key []byte)
	Del(key string)
	Add(key, value string)
}

// dropTrailerKeys deletes the announced names, puts the kept lines back and deletes Trailer, in that order: a line
// added under a name that was announced in code is filed with the section, which unannouncing returns to the header
// section.
func dropTrailerKeys(h trailerDeleter, keys [][]byte, kept []string) {
	for _, key := range keys {
		h.DelBytes(key)
	}
	for i := 0; i < len(kept); i += 2 {
		h.Add(kept[i], kept[i+1])
	}
	h.Del(fasthttp.HeaderTrailer)
}

// hasKey reports whether keys holds key.
func hasKey(keys [][]byte, key []byte) bool {
	for _, k := range keys {
		if bytes.Equal(k, key) {
			return true
		}
	}
	return false
}

// Detach moves h into buffers of its own and leaves the old ones to the values read so far: fasthttp writes a line
// added after a Del or a change of the cookies into the taken line's buffers.
func Detach(h *fasthttp.RequestHeader) {
	var old fasthttp.RequestHeader // not pooled: the values read so far view its buffers
	h.Swap(&old)
	old.CopyTo(h)
	if old.EnableSpecialHeader() { // CopyTo leaves the setting out
		h.DisableSpecialHeader()
	}
}

// CollectCookies has h hold its cookies on the one line fasthttp writes for those it reads: without quotes around a
// value, and without a cookie whose value holds a quote or a backslash. Most requests come with that line, and h stays
// as it is then. Any other field is collected as for a cookie that is changed, in buffers of its own (see Detach).
func CollectCookies(h *fasthttp.RequestHeader) {
	var line []byte
	lines := h.PeekAll(fasthttp.HeaderCookie)
	if len(lines) == 1 {
		line = lines[0]
	}
	// PeekAll misses the other spellings of a store that keeps names as sent, whose cookies are read all the same. First
	// gives the lines of all spellings as one.
	missed := h.NormalizingDisabled() && !bytes.Equal(line, First(h, fasthttp.HeaderCookie, false))
	if missed || len(lines) > 1 || !holdsCookies(line, h) {
		Detach(h)
		h.DelCookie("=") // no cookie a client sends has this name
	}
}

// holdsCookies reports whether line is the one fasthttp writes for the cookies it reads in h, which all have a name.
func holdsCookies(line []byte, h *fasthttp.RequestHeader) bool {
	rest, separator := utils.UnsafeString(line), ""
	for name, value := range h.Cookies() {
		if len(name) == 0 {
			return false // written as its value alone, however it was sent
		}
		for _, part := range [...]string{separator, utils.UnsafeString(name), "=", utils.UnsafeString(value)} {
			var found bool
			if rest, found = strings.CutPrefix(rest, part); !found {
				return false
			}
		}
		separator = "; "
	}
	return rest == ""
}

// DetachResponse is Detach for a response.
func DetachResponse(h *fasthttp.ResponseHeader) {
	var old fasthttp.ResponseHeader // not pooled: the values read so far view its buffers
	h.Swap(&old)
	old.CopyTo(h)
}

// ClearTrailers is DropTrailers in one pass for any number of names, rebuilding the header in buffers of its own, so
// a value read earlier keeps the bytes it was read with. It reports false, having dropped the section all the same,
// for more than MaxTrailers names.
func ClearTrailers(req *fasthttp.Request) bool {
	h := &req.Header
	keys := len(h.PeekTrailerKeys())
	if keys == 0 {
		return true
	}
	tmp := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(tmp)
	saved := &tmp.Header
	h.CopyTo(saved)
	// The fresh header has no received block, which the forwarding order is read from; nothing writes the old one.
	if raw := h.RawHeaders(); len(raw) > 0 {
		SetReceived(req, &raw)
	}

	disabled := h.NormalizingDisabled()
	// Not Reset: values read earlier view its buffers.
	*h = fasthttp.RequestHeader{}
	if disabled {
		h.DisableNormalizing()
	}
	h.SetMethodBytes(saved.Method())
	h.SetRequestURIBytes(saved.RequestURI())
	h.SetProtocolBytes(saved.Protocol())
	for k, v := range saved.All() {
		switch name := utils.UnsafeString(k); {
		case utils.EqualFold(name, fasthttp.HeaderTrailer),
			utils.EqualFold(name, fasthttp.HeaderConnection) && utils.EqualFold(utils.UnsafeString(v), "close"):
			// The announced names, and the close flag, which holds no line of the store.
		case utils.EqualFold(name, fasthttp.HeaderConnection), utils.EqualFold(name, fasthttp.HeaderTransferEncoding),
			utils.EqualFold(name, fasthttp.HeaderCookie):
			// As stored: Add drops the framing field, folds a second Connection line into the first and keeps of the
			// cookies, which are on one line here, only those that parse.
			h.DisableSpecialHeader()
			h.AddBytesKV(k, v)
			h.EnableSpecialHeader()
		default:
			h.AddBytesKV(k, v)
		}
	}
	if saved.ConnectionClose() {
		h.SetConnectionClose()
	}
	if saved.ContentLength() == -1 {
		h.SetContentLength(-1)
	}
	return keys <= MaxTrailers
}

// InTrailer reports whether name is a field of a request's trailer section. A header line under such a name is not
// read: it may be the client's, with the Set meant to replace it filed with the section, as fasthttp files one under a
// name announced in code. A response's line still is.
func InTrailer(h *fasthttp.RequestHeader, name string) bool {
	for _, key := range h.PeekTrailerKeys() {
		if utils.EqualFold(utils.UnsafeString(key), name) {
			return true
		}
	}
	return false
}

// Block is the field lines SetReceived recorded.
type Block []byte

// Clone returns a copy of b, which can be of use to one request alone, as the net/http adaptor's is.
func (b *Block) Clone() *Block {
	block := slices.Clone(*b)
	return &block
}

// SetReceived records block, field lines in the order they were received, for a request built in code from one
// received elsewhere, such as the net/http adaptor's: fasthttp keeps no received block for it.
func SetReceived(req *fasthttp.Request, block *[]byte) {
	req.SetUserValue(receivedKey{}, (*Block)(block))
}

// Received returns the field lines req was received with: those fasthttp read off the wire, or SetReceived's.
func Received(req *fasthttp.Request) []byte {
	if raw := req.Header.RawHeaders(); len(raw) > 0 {
		return raw
	}
	if block, ok := req.UserValue(receivedKey{}).(*Block); ok {
		return *block
	}
	return nil
}

// ReceivedOrder calls f with name's lines in the order raw received them, which a Del can lose in the store; a line
// raw lacks, such as one added in code, follows in stored order. Above MaxOrderedLines lines f gets raw's alone.
func ReceivedOrder(h *fasthttp.RequestHeader, raw []byte, name string, f func(value []byte)) {
	named := func(k []byte) bool { return utils.EqualFold(utils.UnsafeString(k), name) }
	var buf [8]orderedLine
	lines := buf[:0]
	over := false
	h.VisitAll(func(k, v []byte) {
		if over || !named(k) {
			return
		}
		if over = len(lines) == MaxOrderedLines; !over {
			lines = append(lines, orderedLine{name: k, value: v, rank: MaxOrderedLines + len(lines)})
		}
	})
	if over {
		visitReceived(raw, func(k, v []byte) {
			if named(k) {
				f(v)
			}
		})
		return
	}
	rankReceived(raw, lines, named)
	slices.SortStableFunc(lines, func(a, b orderedLine) int { return a.rank - b.rank })
	for _, l := range lines {
		f(l.value)
	}
}

// rawLine returns the first field line of the received header block raw, or nil at the end of the block, and the
// length it takes up. folded reports a line the next one continues (obs-fold), which only a copy can join.
func rawLine(raw []byte) (line []byte, n int, folded bool) { //nolint:nonamedreturns // gocritic unnamedResult asks for names
	for n < len(raw) {
		line = raw[n:]
		if i := bytes.IndexByte(line, '\n'); i >= 0 {
			line = line[:i]
			n += i + 1
		} else {
			n = len(raw)
		}
		if l := len(line); l > 0 && line[l-1] == '\r' {
			line = line[:l-1]
		}
		if len(line) == 0 {
			break
		}
		if line[0] != ' ' && line[0] != '\t' {
			return line, n, n < len(raw) && (raw[n] == ' ' || raw[n] == '\t')
		}
	}
	return nil, len(raw), false
}

// rawValue returns the value of line, trimmed as fasthttp stores it, if line is a field line named name. A request
// with whitespace before the colon never gets this far (RFC 9112 Section 5.1).
func rawValue(line []byte, name string) ([]byte, bool) {
	// The colon settles most lines before the name is compared.
	if len(line) <= len(name) || line[len(name)] != ':' || !utils.EqualFold(utils.UnsafeString(line[:len(name)]), name) {
		return nil, false
	}
	return headerlist.TrimOWS(line[len(name)+1:]), true
}

// JoinedInReceivedOrder reports whether combined joins name's lines in the received header block raw, in order.
// raw is read in place, so a folded line reports false.
func JoinedInReceivedOrder(raw []byte, name string, combined []byte) bool {
	found := false
	for {
		line, n, folded := rawLine(raw)
		if line == nil {
			return found && len(combined) == 0
		}
		raw = raw[n:]
		v, named := rawValue(line, name)
		if !named {
			continue
		}
		if folded {
			return false
		}
		if found {
			if len(combined) == 0 || combined[0] != ',' {
				return false
			}
			combined = combined[1:]
		}
		if !bytes.HasPrefix(combined, v) {
			return false
		}
		combined = combined[len(v):]
		found = true
	}
}

// KeepReceivedOrder puts the lines of each name match accepts that is stored on several lines back in the order
// they were received, which the store loses whenever fasthttp moves its last line into a removed one's slot, as
// it does for Transfer-Encoding after an empty chunked body. A line added or changed in code follows them.
// It reports false, leaving h as it is, for more than MaxOrderedLines such lines. raw is the block from Received.
func KeepReceivedOrder(h *fasthttp.RequestHeader, raw []byte, match func(name []byte) bool) bool {
	var buf [8]orderedLine
	lines := buf[:0]
	over := false
	h.VisitAll(func(k, v []byte) {
		if !match(k) || over {
			return
		}
		if over = len(lines) == MaxOrderedLines; !over {
			lines = append(lines, orderedLine{name: k, value: v, group: len(lines), rank: MaxOrderedLines + len(lines)})
		}
	})
	if over {
		return false
	}
	repeated := false
	for i := range lines {
		for j := range i {
			if utils.EqualFold(utils.UnsafeString(lines[j].name), utils.UnsafeString(lines[i].name)) {
				lines[i].group, repeated = lines[j].group, true
				break
			}
		}
	}
	if !repeated || len(raw) == 0 {
		return true
	}

	rankReceived(raw, lines, match)
	for g := range lines {
		if lines[g].group == g && !rankedInOrder(lines, g) {
			rewriteInRankOrder(h, lines)
			break
		}
	}
	return true
}

// OrderValues is KeepReceivedOrder for a net/http header, and a bridge like it until fasthttp's Del keeps the order:
// each repeated name's values go back in the order raw, the block from Received, holds their lines, and a value raw
// lacks follows them.
func OrderValues(raw []byte, values map[string][]string) {
	if len(raw) == 0 || inReceivedOrder(raw, values) {
		return
	}
	type line struct{ name, value string }
	type stored struct {
		name     string
		vals     []string
		received int
	}
	var lines map[line]*stored
	for name, vals := range values {
		if len(vals) < 2 {
			continue
		}
		if lines == nil {
			lines = make(map[line]*stored)
		}
		for _, v := range vals {
			// Trimmed: a value net/http read off HTTP/2 keeps the edge whitespace its received line drops.
			l := line{name: name, value: headerlist.TrimOWS(v)}
			s := lines[l]
			if s == nil {
				s = &stored{name: name}
				lines[l] = s
			}
			s.vals = append(s.vals, v)
		}
	}
	if lines == nil {
		return
	}

	ordered := make(map[string][]string)
	visitReceived(raw, func(k, v []byte) {
		l := line{name: textproto.CanonicalMIMEHeaderKey(utils.UnsafeString(k)), value: utils.UnsafeString(v)}
		if s := lines[l]; s != nil && s.received < len(s.vals) {
			ordered[s.name] = append(ordered[s.name], s.vals[s.received])
			s.received++
		}
	})
	for name, vals := range values {
		if len(vals) < 2 {
			continue
		}
		order := ordered[name]
		for _, v := range vals {
			// The first values of a line are the ones its received lines took.
			if s := lines[line{name: name, value: headerlist.TrimOWS(v)}]; s.received > 0 {
				s.received--
				continue
			}
			order = append(order, v)
		}
		copy(vals, order)
	}
}

// inReceivedOrder reports whether the values of each repeated name already follow raw, as they do unless the store
// was changed, so OrderValues can skip its lookup tables. More than four repeated names are left to them.
func inReceivedOrder(raw []byte, values map[string][]string) bool {
	var repeated [4]struct {
		name string
		vals []string
		next int
	}
	n := 0
	for name, vals := range values {
		if len(vals) < 2 {
			continue
		}
		if n == len(repeated) {
			return false
		}
		repeated[n].name, repeated[n].vals = name, vals
		n++
	}
	if n == 0 {
		return true
	}
	ordered := true
	visitReceived(raw, func(k, v []byte) {
		for i := range repeated[:n] {
			r := &repeated[i]
			if !utils.EqualFold(utils.UnsafeString(k), r.name) {
				continue
			}
			// A spelling net/http canonicalized, or a line out of turn, is left to the lookup.
			if string(k) != r.name || r.next == len(r.vals) || headerlist.TrimOWS(r.vals[r.next]) != utils.UnsafeString(v) {
				ordered = false
			} else {
				r.next++
			}
			return
		}
	})
	return ordered
}

// rankReceived ranks the stored lines by the received lines they equal, walking the received block once.
func rankReceived(raw []byte, lines []orderedLine, match func(name []byte) bool) {
	rank := 0
	visitReceived(raw, func(k, v []byte) {
		if !match(k) {
			return
		}
		for i := range lines {
			l := &lines[i]
			// Trimmed: a value net/http read off HTTP/2 keeps the edge whitespace its received line drops.
			if l.rank >= MaxOrderedLines && bytes.Equal(headerlist.TrimOWS(l.value), v) &&
				utils.EqualFold(utils.UnsafeString(l.name), utils.UnsafeString(k)) {
				l.rank = rank
				rank++
				return
			}
		}
	})
}

// visitReceived calls visit with each field line of the received block raw, in order.
func visitReceived(raw []byte, visit func(k, v []byte)) {
	var joined []byte
	for {
		line, n, folded := rawLine(raw)
		if line == nil {
			return
		}
		raw = raw[n:]
		if folded {
			joined, n = joinFolded(joined[:0], line, raw)
			line, raw = joined, raw[n:]
		}
		if colon := bytes.IndexByte(line, ':'); colon > 0 {
			visit(line[:colon], headerlist.TrimOWS(line[colon+1:]))
		}
	}
}

// joinFolded appends line to dst joined with the continuation lines rest begins with (obs-fold), as fasthttp stores
// them, and returns the length those take up. Not AllInOrder, which reparses the header's own block.
func joinFolded(dst, line, rest []byte) (joined []byte, n int) { //nolint:nonamedreturns // gocritic unnamedResult asks for names
	dst = append(dst, headerlist.TrimOWS(line)...)
	for n < len(rest) && (rest[n] == ' ' || rest[n] == '\t') {
		line = rest[n:]
		if i := bytes.IndexByte(line, '\n'); i >= 0 {
			line = line[:i]
			n += i + 1
		} else {
			n = len(rest)
		}
		line = bytes.TrimSuffix(line, []byte{'\r'})
		dst = append(dst, ' ')
		dst = append(dst, headerlist.TrimOWS(line)...)
	}
	return dst, n
}

func rankedInOrder(lines []orderedLine, group int) bool {
	last := -1
	for _, l := range lines[group:] {
		if l.group == group {
			if l.rank < last {
				return false
			}
			last = l.rank
		}
	}
	return true
}

// rewriteInRankOrder writes every name of lines anew, in rank order: each Del can move another name's lines.
func rewriteInRankOrder(h *fasthttp.RequestHeader, lines []orderedLine) {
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

// Retain returns v, which a walk over a header yielded under name k, for a caller that keeps it past the walk. Only
// Cookie is copied: fasthttp joins the cookies in a scratch buffer that the next Set or Add reuses.
func Retain(k, v []byte) []byte {
	if len(k) == len(fasthttp.HeaderCookie) && utils.EqualFold(utils.UnsafeString(k), fasthttp.HeaderCookie) {
		return bytes.Clone(v)
	}
	return v
}

// Lines returns every field line stored under name. The walk replaces the
// byte-exact lookup rather than backing it up: a message can carry both
// spellings, and an empty canonical line would hide the value beside it.
// A name a request holds in its trailer section has no lines (see InTrailer);
// a response's header lines are read.
//
//nolint:revive // flag-parameter: canonical is a property of the header store, not a mode of operation
func Lines(h Peeker, name string, canonical bool) [][]byte {
	if canonical && !HasTrailers(h) && exactLookupFinds(h.NormalizingDisabled(), name) {
		// PeekAll hands back the header's own slice without allocating.
		return h.PeekAll(name)
	}
	if req, ok := h.(*fasthttp.RequestHeader); ok && InTrailer(req, name) {
		return nil
	}

	// Walked rather than ranged: this runs per key header on every cacheable
	// request, and All's iterator costs more than the match itself does.
	var values [][]byte
	h.VisitAll(func(k, v []byte) {
		if utils.EqualFold(utils.UnsafeString(k), name) {
			values = append(values, Retain(k, v))
		}
	})
	return values
}

// AnyLine reports whether match holds for one of the lines Lines returns for a request. It keeps none of them and
// allocates nothing.
//
//nolint:revive // flag-parameter: canonical is a property of the header store, not a mode of operation
func AnyLine(h *fasthttp.RequestHeader, name string, canonical bool, match func(line []byte) bool) bool {
	if canonical && !HasTrailers(h) && exactLookupFinds(h.NormalizingDisabled(), name) {
		return slices.ContainsFunc(h.PeekAll(name), match)
	}
	if InTrailer(h, name) {
		return false
	}
	// Ranged, as in Has.
	for k, v := range h.All() {
		if utils.EqualFold(utils.UnsafeString(k), name) && match(v) {
			return true
		}
	}
	return false
}

// Has reports whether h holds a line named name in any spelling, an empty one
// included: fasthttp keeps an empty value in a fresh slot nil, so Peek cannot
// tell it from none, and a name stored in another spelling escapes PeekAll.
func Has(h *fasthttp.ResponseHeader, name string) bool {
	// Ranged, unlike Lines: on the concrete type the iterator stays on the stack and stops at the match.
	for k := range h.All() {
		if utils.EqualFold(utils.UnsafeString(k), name) {
			return true
		}
	}
	return false
}

// First returns the first field line stored under name that holds anything, or
// nil if there is none. The names fasthttp keeps in a slot of their own are
// unaffected either way: every spelling is routed into the slot on the way in.
//
// Empty lines are stepped over rather than answered with, because a message can
// carry the name more than once and Peek reports the first line whether or not
// it holds a value: an empty "Cache-Control:" ahead of "Cache-Control: private"
// read as a response saying nothing about caching. A field line that is present
// and empty says nothing a caller can act on, so nothing is lost by looking past
// it for one that does.
//
// Repetition itself is left to the caller to judge, because what it means
// depends on the field: a response may carry Cache-Control twice and mean the
// list, while a second Origin or Authorization line is malformed and cannot be
// resolved by picking one. headerlookup.Value refuses that case for the request
// fields where it arises.
//
// A name a request holds in its trailer section reads as absent (see
// InTrailer); a response's header line is read.
//
//nolint:revive // flag-parameter: canonical is a property of the header store
func First(h Peeker, name string, canonical bool) []byte {
	if canonical && !HasTrailers(h) && exactLookupFinds(h.NormalizingDisabled(), name) {
		// PeekAll alone: fasthttp stores an empty value as nil in a slot that never held one, so a nil Peek
		// cannot rule the name out and a miss would scan twice. It costs no allocation and resolves the slotted names.
		for _, v := range h.PeekAll(name) {
			if len(v) > 0 {
				return v
			}
		}
		return nil
	}

	// Split out rather than written below: All's iterator is heap-allocated
	// where the compiler cannot see the branch is dead, so holding it in this
	// function cost the canonical path an allocation it never used.
	return firstFold(h, name)
}

// firstFold answers First for field names spelled as the peer sent them, or for a
// request holding a trailer section, a check kept here since it slowed First's canonical path.
func firstFold(h Peeker, name string) []byte {
	if req, ok := h.(*fasthttp.RequestHeader); ok && InTrailer(req, name) {
		return nil
	}
	// Walked rather than ranged, for the reason Lines gives: All builds a
	// heap-allocated iterator per call. Scanning past the match costs less than
	// the early exit ranging would buy.
	var found []byte
	h.VisitAll(func(k, v []byte) {
		if found == nil && len(v) > 0 && utils.EqualFold(utils.UnsafeString(k), name) {
			found = Retain(k, v)
		}
	})
	return found
}

// Canonical reports whether every field name in h is spelled the way fasthttp
// normalizes it, so a byte-exact Peek or Del finds them all under a canonical
// key, or under any key while h still normalizes.
//
// Ask this of a response rather than reading the app config: a proxied response
// is parsed by an outbound fasthttp.Client carrying its own normalizing setting,
// so a default-normalizing app can hold a response of lower-case names. It is
// one walk, against one per field for the case-insensitive reads it saves.
func Canonical(h *fasthttp.ResponseHeader) bool {
	canonical := true
	// Walked rather than ranged, for the reason Lines gives: All allocates an
	// iterator per call, and this runs per response. The deprecation is excluded
	// in .golangci.yml rather than by an inline directive, which the lint cache
	// leaves reported as unused on some runs.
	h.VisitAll(func(k, _ []byte) {
		canonical = canonical && IsCanonical(utils.UnsafeString(k))
	})
	return canonical
}

// exactLookupFinds reports whether a byte-exact lookup of name finds the canonical names a caller vouches for:
// a store that stopped normalizing looks the key up as spelled, so ETag misses the Etag it holds.
func exactLookupFinds(normalizingDisabled bool, name string) bool {
	return !normalizingDisabled || IsCanonical(name)
}

// Del removes every field line named name, whatever case it is stored under.
//
//nolint:revive // flag-parameter: canonical is a property of the header store
func Del(h Deleter, name string, canonical bool) {
	DelWithin(h, name, canonical, math.MaxInt)
}

// DelWithin is Del for a caller bounding the work across several names: each
// spelling stored besides name costs another scan of every line and one unit of
// budget. It returns the budget left, or -1, none of them deleted, when they
// cost more.
//
//nolint:revive // flag-parameter: canonical is a property of the header store
func DelWithin(h Deleter, name string, canonical bool, budget int) int {
	h.Del(name)
	if canonical && exactLookupFinds(h.NormalizingDisabled(), name) {
		// The scan below would only confirm Del found everything, at the cost
		// of an iterator allocation per name on an otherwise alloc-free path.
		return budget
	}

	// Collected before deleting, like DelOthers, rather than rescanning after
	// each removal: ResponseHeader.All reports a default Content-Type whenever
	// the slot is empty, so a rescan would keep finding the name it just
	// deleted.
	var others []string
	for k := range h.All() {
		// One Del per spelling, not per line: each Del scans every line.
		if ks := utils.UnsafeString(k); utils.EqualFold(ks, name) && !slices.Contains(others, ks) {
			others = append(others, string(k))
			if len(others) > budget {
				break
			}
		}
	}
	if len(others) > budget {
		return -1
	}

	for _, k := range others {
		delStored(h, k)
	}
	return budget - len(others)
}

// DelOthers removes every stored spelling of name except name itself, which the
// caller is about to write or delete under that key. Every other one, not just
// the first: stopping early leaves the rest beside the value the caller writes.
func DelOthers(h Deleter, name string) {
	// Collected before deleting: removing while ranging over the store is not safe.
	var others []string
	for k := range h.All() {
		if ks := utils.UnsafeString(k); ks != name && utils.EqualFold(ks, name) && !slices.Contains(others, ks) {
			others = append(others, string(k))
		}
	}

	for _, k := range others {
		delStored(h, k)
	}
}

// delStored removes the lines stored under exactly name. A store that normalizes looks a name up in its
// canonical form, which misses one stored while normalizing was off or with SetCanonical.
func delStored(h Deleter, name string) {
	if h.NormalizingDisabled() || IsCanonical(name) {
		h.Del(name)
		return
	}
	h.DisableNormalizing()
	h.Del(name)
	h.EnableNormalizing()
}

// DelSet removes every field line matching any of names in a single pass, which
// beats Del's per-name scan when the whole set is known up front. The fields of
// the trailer section go with the header lines.
func DelSet(h Deleter, names []string) {
	DelSetWithin(h, names, math.MaxInt)
}

// DelSetWithin is DelSet for a caller bounding the work: each distinct spelling
// found costs a scan of every line, so it deletes none and reports false when
// there are more than one per name plus spare.
func DelSetWithin(h Deleter, names []string, spare int) bool {
	var removed []string
	// Called rather than ranged: the range form heap-allocates its loop state too.
	h.All()(func(k, _ []byte) bool {
		if ks := utils.UnsafeString(k); ContainsFold(names, ks) && !slices.Contains(removed, ks) {
			removed = append(removed, string(k))
		}
		return len(removed)-len(names) <= spare
	})
	// All skips the trailer section, which Del clears only for a name it is given; every name there is a trailer key.
	for _, k := range h.PeekTrailerKeys() {
		if len(removed)-len(names) > spare {
			break
		}
		if ks := utils.UnsafeString(k); ContainsFold(names, ks) && !slices.Contains(removed, ks) {
			removed = append(removed, string(k))
		}
	}
	if len(removed)-len(names) > spare {
		return false
	}

	for _, name := range removed {
		delStored(h, name)
	}
	return true
}

// Without runs f with every line of names, in any spelling, kept from it, and puts h back as it was once f returned or
// panicked: unlike after a Del and a Set, the lines are in their places and the values read from them earlier hold.
// What f changes in h is lost, and a value that f reads there is not to be kept.
//
//nolint:revive // flag-parameter: canonical is a property of the header store
func Without(h *fasthttp.RequestHeader, canonical bool, f func(), names ...string) {
	// The request keeps its own header, out of reach of f, which runs on a pooled copy in its place.
	kept := fasthttp.AcquireRequest()
	h.Swap(&kept.Header)
	defer func() {
		h.Swap(&kept.Header)
		fasthttp.ReleaseRequest(kept)
	}()
	kept.Header.CopyTo(h)
	for _, name := range names {
		Del(h, name, canonical)
	}
	f()
}

// ContainsFold reports whether needle equals any of haystack, case-insensitively.
func ContainsFold(haystack []string, needle string) bool {
	for _, h := range haystack {
		if utils.EqualFold(h, needle) {
			return true
		}
	}
	return false
}

// Byte classes of a field name, for IsCanonical.
const (
	keyOther   byte = iota // a token byte that is not a letter
	keyLower               // a-z
	keyUpper               // A-Z
	keyInvalid             // not a token byte (RFC 9110 Section 5.6.2)
)

// keyClass classifies every byte a field name can hold. The token set is the
// one fasthttp normalizes; any other byte makes it store the name as sent.
var keyClass = func() [256]byte {
	var t [256]byte
	for i := range t {
		t[i] = keyInvalid
	}
	for _, c := range []byte("!#$%&'*+-.^_`|~0123456789") {
		t[c] = keyOther
	}
	for c := byte('a'); c <= 'z'; c++ {
		t[c] = keyLower
		t[c-'a'+'A'] = keyUpper
	}
	return t
}()

// IsToken reports whether name is a field name, one or more token bytes (RFC 9110 Section 5.1).
func IsToken(name []byte) bool {
	for _, c := range name {
		if keyClass[c] == keyInvalid {
			return false
		}
	}
	return len(name) > 0
}

// IsCanonical reports whether name is already in fasthttp's canonical form: a
// token with an upper-case letter first and after each '-' and lower case
// elsewhere. fasthttp derives that form again on every keyed call, three
// passes and a copy, only to arrive at the same bytes; a name that already has
// it can take the *Canonical methods instead, which store and find exactly what
// the normalizing ones would whether or not the store normalizes.
// Test_IsCanonical_MatchesFasthttp keeps the form in step.
func IsCanonical(name string) bool {
	n := len(name)
	if n < swar.WordLen {
		return isCanonicalBytewise(name)
	}
	// Names such as X-Request-ID fail only at their last byte, so the tail is
	// checked first: an upper-case letter not following a '-' cannot end a
	// canonical name.
	if name[n-1] >= 'A' && name[n-1] <= 'Z' && name[n-2] != '-' {
		return false
	}
	// Every Set checks its name, so the rest goes a word at a time, the last one overlapping the one before it.
	for i, last := 0, n-swar.WordLen; ; i = min(i+swar.WordLen, last) {
		w := swar.Load8(name, i)
		letters := swar.MatchRangeMask(w|0x20*swar.Ones, 'a', 'z')
		dashes := swar.MatchByteMask(w, '-')
		if letters|dashes != swar.HighBits {
			return isCanonicalBytewise(name) // a digit, or no token
		}
		starts := dashes << 8 // the lanes behind a '-', and the first one of the name
		if i == 0 || name[i-1] == '-' {
			starts |= 0x80
		}
		lower := letters & (w << 2) // the case bit of a letter is two below the highest one
		if starts&lower|(letters^lower)&^starts != 0 {
			return false
		}
		if i == last {
			return true
		}
	}
}

func isCanonicalBytewise(name string) bool {
	upper := true
	for i := range len(name) {
		c := name[i]
		switch keyClass[c] {
		case keyInvalid:
			return false
		case keyLower:
			if upper {
				return false
			}
		case keyUpper:
			if !upper {
				return false
			}
		}
		upper = c == '-'
	}
	return name != ""
}

// Peek is fasthttp's byte-exact Peek, minus the key normalization when name is
// already canonical; Test_Peek_MatchesFasthttp keeps the two answering alike in
// both store modes.
func Peek(h Peeker, name string) []byte {
	if IsCanonical(name) {
		// Concrete calls only: through the interface the key would escape.
		switch h := h.(type) {
		case *fasthttp.RequestHeader:
			return h.PeekCanonical(utils.UnsafeBytes(name))
		case *fasthttp.ResponseHeader:
			return h.PeekCanonical(utils.UnsafeBytes(name))
		}
	}
	return h.Peek(name)
}
