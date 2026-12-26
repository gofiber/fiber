package requesthold

import (
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// carriedHeader lets a net/http handler work on the header the Fiber handlers in front of it left on the response,
// as it works on that of the net/http middleware in front of it under net/http: Get reads a field, Set replaces it,
// Add goes on after it and Del removes it. fasthttpadaptor starts the handler with an empty header and adds every
// line of it to the response, so a field both set, such as Access-Control-Allow-Origin, went out twice.
type carriedHeader struct {
	resp  *fasthttp.ResponseHeader
	lines []headerLine // the header as the handler was given it, nil when it was empty
	once  sync.Once
}

// headerLine is a line of the header, under the canonical name net/http keeps it by.
type headerLine struct {
	name, value string
	settled     bool // the line stayed on the response alone, see settle
}

// carry gives header the fields of resp. It runs before the handler does.
func (h *carriedHeader) carry(resp *fasthttp.ResponseHeader, header http.Header) {
	h.resp = resp
	for k, v := range resp.All() {
		name := http.CanonicalHeaderKey(utils.UnsafeString(k))
		if !carried(name) || isTrailer(resp, name) {
			continue
		}
		if h.lines == nil {
			h.lines = make([]headerLine, 0, 8)
		}
		// Both are views of the response, which the handler can outlive: one copy holds the two.
		line := name + utils.UnsafeString(v)
		if len(v) == 0 {
			line = strings.Clone(name) // name + "" is name itself, not a copy
		}
		name, value := line[:len(name)], line[len(name):]
		h.lines = append(h.lines, headerLine{name: name, value: value})
		header[name] = append(header[name], value)
	}
}

// settle leaves in header what fasthttpadaptor has to add to the response, and on the response what it has to add it
// to: a field the handler did not touch stays on the response alone, and one it changed or removed in header alone. One
// it names in Trailer counts as touched: fasthttpadaptor sends that of header itself, after the body or, in a response
// that cannot carry trailers, before it.
func (h *carriedHeader) settle(header http.Header) {
	for i, line := range h.lines {
		if first := slices.IndexFunc(h.lines[:i], func(l headerLine) bool { return l.name == line.name }); first >= 0 {
			h.lines[i].settled = h.lines[first].settled // the field was settled with its first line
			continue
		}
		if h.untouched(line.name, header[line.name]) && !announces(header, line.name) {
			delete(header, line.name)
			h.lines[i].settled = true
			continue
		}
		fieldname.Del(h.resp, line.name, false)
	}
}

// returned settles header as the handler returns, unless it flushed.
func (h *carriedHeader) returned(header http.Header) {
	h.once.Do(func() { h.settle(header) })
}

// flushed settles header for the first flush, which is when fasthttpadaptor reads it, and gives the handler back the
// fields that took out of it. From then on fasthttpadaptor only reads the trailer fields of header, which these are not.
func (h *carriedHeader) flushed(header http.Header, flusher http.Flusher) {
	h.once.Do(func() {
		h.settle(header)
		flusher.Flush()
		for _, line := range h.lines {
			if line.settled {
				header[line.name] = append(header[line.name], line.value)
			}
		}
	})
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
