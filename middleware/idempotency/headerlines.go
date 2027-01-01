package idempotency

import (
	"bytes"
	"slices"
	"sync"

	"github.com/gofiber/utils/v2"

	"github.com/gofiber/fiber/v3"
)

// headerLines are the header lines earlier middleware wrote, in the order they are sent: a handler that leaves them
// alone leaves the order alone too, so take finds each right behind the one before it.
type headerLines struct {
	text  []byte // the names and values, end to end
	lines []headerLine
	next  int // where take looks first
}

var headerLinesPool = sync.Pool{New: func() any { return new(headerLines) }}

// maxPooledText is the most memory a headerLines keeps in the pool, so that one large response does not hold its own.
const maxPooledText = 4 << 10

func acquireHeaderLines() *headerLines {
	if h, ok := headerLinesPool.Get().(*headerLines); ok {
		return h
	}
	return new(headerLines)
}

func releaseHeaderLines(h *headerLines) {
	if cap(h.text) > maxPooledText {
		return
	}
	h.text, h.lines, h.next = h.text[:0], h.lines[:0], 0
	headerLinesPool.Put(h)
}

// headerLine is a line as the offsets in headerLines.text at which its name and its value end. The name starts where
// the line before it ends.
type headerLine struct {
	nameEnd, valueEnd int
	taken             bool
}

// add appends a copy of the line, as a handler can overwrite the memory of the response header.
func (h *headerLines) add(name, value []byte) {
	h.text = append(h.text, name...)
	nameEnd := len(h.text)
	h.text = append(h.text, value...)
	h.lines = append(h.lines, headerLine{nameEnd: nameEnd, valueEnd: len(h.text)})
}

func (h *headerLines) name(i int) []byte {
	start := 0
	if i > 0 {
		start = h.lines[i-1].valueEnd
	}
	return h.text[start:h.lines[i].nameEnd]
}

// take reports whether the line is one of h that it has not reported before.
func (h *headerLines) take(name, value []byte) bool {
	for n := range h.lines {
		i := (h.next + n) % len(h.lines)
		line := &h.lines[i]
		if line.taken || !bytes.Equal(h.text[line.nameEnd:line.valueEnd], value) || !bytes.Equal(h.name(i), name) {
			continue
		}
		line.taken = true
		h.next = i + 1
		return true
	}
	return false
}

// replaced returns the names of the headers of which the handler replaced or deleted a line that earlier middleware
// had set: the lines take has not reported. It leaves out those whose stored lines a replay adds to the ones it finds:
// Vary, as a cache needs the fields of both, and the cookies, each of them a header of its own. Content-Type is left
// out too, as setting the stored one replaces the other.
func (h *headerLines) replaced() []string {
	var names []string
	for i := range h.lines {
		name := utils.UnsafeString(h.name(i))
		if h.lines[i].taken || isCookieHeader(name) || utils.EqualFold(name, fiber.HeaderVary) ||
			utils.EqualFold(name, fiber.HeaderContentType) || slices.Contains(names, name) {
			continue
		}
		names = append(names, utils.CopyString(name))
	}
	return names
}
