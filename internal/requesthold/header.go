package requesthold

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// carriedHeader lets a net/http handler work on the header the Fiber handlers in front of it left on the response,
// as it works on that of the net/http middleware in front of it under net/http: Get reads a field, Set replaces it,
// Add goes on after it and Del removes it. fasthttpadaptor starts the handler with an empty header and adds every
// line of it to the response, so a field both set, such as Access-Control-Allow-Origin, went out twice.
//
// The handler works on a map of its own, which only it writes to: a goroutine it left running may still read it.
// fasthttpadaptor's map is given what fasthttpadaptor has to add to the response.
type carriedHeader struct {
	resp    *fasthttp.ResponseHeader
	own     http.Header  // the header of the handler, nil when it works on fasthttpadaptor's, see carry
	lines   []headerLine // the lines set in front, as the handler was given them
	length  int          // the length the handler declared as it started the response, 0 for none
	start   sync.Once    // the handler started the response, see started
	settled sync.Once    // used by what comes first: the first flush, a hijack, the return or the panic, see settle
	interim atomic.Bool  // the handler sent an interim response and has not asked for its header since
	hasBoth bool         // the response can have a length and trailer fields, which HTTP/1.1 has no room for
	flushed bool         // a flush settled the response; the adaptor has returned on that, or as the handler returned
}

// headerLine is a line of the header, under the canonical name net/http keeps it by.
type headerLine struct {
	name, value string
	kept        bool // the handler left the field alone: it stays on the response as it is
	trailer     bool // the handler named the field in Trailer: fasthttpadaptor sends it, and its last value after the body
}

// carry gives the handler the fields of resp. It runs before the handler does.
func (h *carriedHeader) carry(resp *fasthttp.ResponseHeader) {
	h.resp = resp
	size := 0
	for k, v := range resp.All() {
		name := utils.CanonicalHeaderKey(utils.UnsafeString(k))
		if !carried(name) || isTrailer(resp, name) {
			continue
		}
		if h.lines == nil {
			h.lines = make([]headerLine, 0, resp.Len())
		}
		h.lines = append(h.lines, headerLine{name: name, value: utils.UnsafeString(v)})
		size += len(name) + len(v)
	}
	if h.lines == nil {
		if h.hasBoth { // fasthttpadaptor is not given all of it, see keepsLength
			h.own = make(http.Header)
		}
		return
	}
	// The lines are views of the response, which the handler can outlive: one copy holds them all.
	buf := make([]byte, 0, size)
	for i, line := range h.lines {
		start := len(buf)
		buf = append(append(buf, line.name...), line.value...)
		held := utils.UnsafeString(buf[start:])
		h.lines[i] = headerLine{name: held[:len(line.name)], value: held[len(line.name):]}
	}
	h.own = make(http.Header, len(h.lines))
	h.fill()
}

// fill gives the handler's header the lines set in front. Their values share one slice, of which each name is given its
// own element and no room behind it, so that Add does not write into the next one.
func (h *carriedHeader) fill() {
	values := make([]string, len(h.lines))
	for i, line := range h.lines {
		values[i] = line.value
		if first, ok := h.own[line.name]; ok {
			h.own[line.name] = append(first, line.value)
		} else {
			h.own[line.name] = values[i : i+1 : i+1]
		}
	}
}

// header returns the header the handler works on; adapted is fasthttpadaptor's. httputil.ReverseProxy clears the
// header once it passed an interim response on, to drop the fields of that one. The lines set in front went with them,
// so a header found empty then is given them back. That is the only write to it that is not the handler's own.
func (h *carriedHeader) header(adapted http.Header) http.Header {
	if h.own == nil {
		return adapted
	}
	if h.interim.Load() && h.interim.Swap(false) && len(h.own) == 0 {
		h.fill()
	}
	return h.own
}

// started records the length the handler declares and what it made of the fields set in front as it starts its response,
// which is when net/http fixes the header. What it does to them later is ignored, but for the value of a trailer field.
func (h *carriedHeader) started(adapted http.Header) {
	h.start.Do(func() {
		defer func() {
			if h.length = declaredLength(adapted); h.keepsLength() {
				delete(adapted, fasthttp.HeaderContentLength)
			}
		}()
		if h.own == nil {
			for _, name := range [...]string{fasthttp.HeaderContentEncoding, fasthttp.HeaderConnection} {
				if values := adapted[name]; len(values) > 1 {
					adapted[name] = joined(name, values)
				}
			}
			return
		}
		// Cleared after an interim response and not asked for since: the lines are kept, see header. They are not put
		// back into own, which a goroutine of the handler may be reading.
		cleared := h.interim.Swap(false) && len(h.own) == 0
		for i := range h.lines {
			line := &h.lines[i]
			values := h.own[line.name]
			switch {
			case announces(h.own, line.name):
				line.trailer = true
			case cleared || h.untouched(line.name, values):
				line.kept = true
			case len(values) > 0:
				adapted[line.name] = slices.Clone(values) // a later change in place is ignored as well
			default: // removed
			}
		}
		h.pass(adapted)
	})
}

// pass brings adapted up to date with the handler's header, except for the fields started fixed. It writes nothing
// that is there already: a goroutine of the handler may have fasthttpadaptor read adapted for a Write meanwhile.
func (h *carriedHeader) pass(adapted http.Header) {
	for name, values := range h.own {
		if name == fasthttp.HeaderContentLength && h.keepsLength() {
			continue
		}
		values = joined(name, values)
		if now, ok := adapted[name]; !h.fixed(name) && (!ok || !slices.Equal(now, values)) {
			adapted[name] = values
		}
	}
	for name := range adapted {
		if _, ok := h.own[name]; !ok && !h.fixed(name) {
			delete(adapted, name)
		}
	}
}

// keepsLength reports whether the length that the handler has declared is kept from fasthttpadaptor, which would drop the
// trailer fields of the response for it. The response is given it afterwards.
func (h *carriedHeader) keepsLength() bool { return h.hasBoth && h.length > 0 }

// joined returns the values of the field name on one line if it is a list fasthttp keeps the last line of alone, which
// would leave out a coding of the body (RFC 9110 Section 8.4) or an option of the connection (Section 7.6.1).
func joined(name string, values []string) []string {
	if len(values) > 1 && (name == fasthttp.HeaderContentEncoding || name == fasthttp.HeaderConnection) {
		return []string{strings.Join(values, ", ")}
	}
	return values
}

// fixed reports whether name was set in front and is not one the handler sends as a trailer.
func (h *carriedHeader) fixed(name string) bool {
	return slices.ContainsFunc(h.lines, func(line headerLine) bool { return line.name == name && !line.trailer })
}

// settle takes the fields the handler changed or removed off the response, to which fasthttpadaptor then adds those of
// adapted. A nil flusher settles as the handler returns; otherwise it is for the first flush, which is done before a
// handler that returns, panics or hijacks meanwhile goes on, as fasthttpadaptor reads adapted for it. It runs while the
// goroutine that ran the adaptor waits. It reports whether it was the one to settle the response.
//
// settled is held across that flush, which waits for that goroutine alone: nothing else can have let it go on, as what
// does so uses settled first, and it needs nothing of the handler to start the stream.
func (h *carriedHeader) settle(adapted http.Header, flusher errorFlusher) bool {
	first := false
	h.settled.Do(func() {
		first, h.flushed = true, flusher != nil
		h.started(adapted)
		if h.own != nil {
			h.takeOff()
			if flusher == nil {
				h.pass(adapted) // not on a flush: the handler may be setting its trailers, which returned hands on
			}
		}
		if flusher != nil {
			_ = flusher.FlushError() //nolint:errcheck // the caller asks again
		}
	})
	return first
}

// takeOff is what settle does to the header of the response.
func (h *carriedHeader) takeOff() {
	detached := false
	for _, line := range h.lines {
		if line.kept {
			continue
		}
		if !detached {
			// A Fiber handler in front may hold a value it read, such as c.RequestID().
			fieldname.DetachResponse(h.resp)
			detached = true
		}
		fieldname.Del(h.resp, line.name, false)
	}
}

// addTrailers gives the response, which has a small body that was not flushed, the trailer fields that the handler has set after
// it. fasthttpadaptor drops them, as HTTP/1.1 has no chunks for them. A field that is in the header, too, stays there alone.
func (h *carriedHeader) addTrailers() {
	added := 0
	for key, values := range h.own {
		name, ok := strings.CutPrefix(key, http.TrailerPrefix)
		if !ok || len(h.resp.Peek(name)) > 0 || h.resp.AddTrailer(name) != nil {
			continue
		}
		for _, value := range values {
			h.resp.Add(name, value)
		}
		added++
		if added == fieldname.MaxTrailers {
			return
		}
	}
}

// returned settles the response as the handler returns, or hands on the trailer fields of one that flushed, which it reports.
// When it settles, adapted is up to date before settle lets a goroutine's flush go on, which has fasthttpadaptor read it.
func (h *carriedHeader) returned(adapted http.Header) bool {
	if !h.settle(adapted, nil) && h.own != nil {
		h.pass(adapted)
	}
	return h.flushed // a hijack that failed has settled the response, too
}

// letGo leaves the response as it is from now on: that of a handler that panicked is answered for by the error handler
// or cut, and then serves the next request, while a goroutine of the handler may still flush.
func (h *carriedHeader) letGo() {
	h.settled.Do(func() {})
}

// untouched reports whether values are the ones the handler was given under name.
func (h *carriedHeader) untouched(name string, values []string) bool {
	n := 0
	for _, line := range h.lines {
		if line.name != name {
			continue
		}
		if n == len(values) || values[n] != line.value {
			return false
		}
		n++
	}
	return n == len(values)
}

// declaredLength returns the length header declares for the body, or 0 if net/http would send it without one.
func declaredLength(header http.Header) int {
	length := header[fasthttp.HeaderContentLength]
	if len(length) == 0 {
		return 0 // most responses declare none, and Atoi would allocate an error for it
	}
	if te := header.Get(fasthttp.HeaderTransferEncoding); te != "" && te != "identity" {
		return 0
	}
	n, err := strconv.Atoi(length[0])
	if err != nil {
		return 0
	}
	return max(n, 0)
}

// carried reports whether the handler is given the field name. The others keep to what fasthttpadaptor makes of
// them: fasthttp holds one value of most, which that of the handler replaces, and Set-Cookie is only ever added to.
func carried(name string) bool {
	switch name {
	case fasthttp.HeaderConnection, fasthttp.HeaderContentEncoding, fasthttp.HeaderContentLength,
		fasthttp.HeaderContentType, fasthttp.HeaderDate, fasthttp.HeaderServer, fasthttp.HeaderSetCookie,
		fasthttp.HeaderTrailer, fasthttp.HeaderTransferEncoding:
		return false
	default:
		return true
	}
}

// announces reports whether the handler names the field name in the Trailer field of header.
func announces(header http.Header, name string) bool {
	for _, list := range header[fasthttp.HeaderTrailer] {
		for trailer := range strings.SplitSeq(list, ",") {
			if utils.EqualFold(strings.TrimSpace(trailer), name) {
				return true
			}
		}
	}
	return false
}

// isTrailer reports whether resp announces name as a trailer field, which is sent after the body.
func isTrailer(resp *fasthttp.ResponseHeader, name string) bool {
	return slices.ContainsFunc(resp.PeekTrailerKeys(), func(key []byte) bool {
		return utils.EqualFold(utils.UnsafeString(key), name)
	})
}
