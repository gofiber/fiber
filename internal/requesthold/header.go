package requesthold

import (
	"net/http"
	"slices"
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
		name, value := line[:len(name)], line[len(name):]
		h.lines = append(h.lines, headerLine{name: name, value: value})
		header[name] = append(header[name], value)
	}
}

// settle leaves in header what fasthttpadaptor has to add to the response, and on the response what it has to add it
// to: a field the handler did not touch stays on the response alone, and one it changed or removed in header alone. It
// runs once, before fasthttpadaptor reads header: as the handler flushes first, or else as it returns.
func (h *carriedHeader) settle(header http.Header) {
	h.once.Do(func() {
		for i, line := range h.lines {
			if slices.ContainsFunc(h.lines[:i], func(l headerLine) bool { return l.name == line.name }) {
				continue // settled with the first line of the field
			}
			if h.untouched(line.name, header[line.name]) {
				delete(header, line.name)
				continue
			}
			fieldname.Del(h.resp, line.name, false)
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

// isTrailer reports whether resp announces name as a trailer field, which is sent after the body.
func isTrailer(resp *fasthttp.ResponseHeader, name string) bool {
	return slices.ContainsFunc(resp.PeekTrailerKeys(), func(key []byte) bool {
		return utils.EqualFold(utils.UnsafeString(key), name)
	})
}
