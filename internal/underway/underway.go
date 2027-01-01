// Package underway lets a middleware find out that it already runs for a request. It is run once more when a handler
// behind it, or the ErrorHandler that it calls, restarts the routing.
//
// A user value could hold that as well, but every write to one takes a lock, which cost the logger 75ns for a request
// against 5ns here. Only package fiber can reach the field of the context that holds it, and importing fiber here would
// create a cycle, so fiber installs the accessor, as it installs the reader of clientip.
package underway

import (
	"sync"
)

// Notes say what the middlewares of a request are doing.
type Notes struct {
	list []note
}

type note struct {
	by   any
	what uint8
}

// Get returns what Set noted last for the middleware by, or 0.
func (n *Notes) Get(by any) uint8 {
	for i := range n.list {
		if n.list[i].by == by {
			return n.list[i].what
		}
	}
	return 0
}

// Set notes what the middleware by is doing, which is a pointer that no other middleware uses.
func (n *Notes) Set(by any, what uint8) {
	for i := range n.list {
		if n.list[i].by == by {
			n.list[i].what = what
			return
		}
	}
	n.list = append(n.list, note{by: by, what: what})
}

// Clear removes the notes of a request that is over.
func (n *Notes) Clear() {
	n.list = n.list[:0]
}

var (
	// accessor is set before the first request: whoever has a fiber.Ctx has imported fiber, whose init installs it.
	accessor = func(any) *Notes { return &Notes{} }
	// once makes "installed once, before main" true of the code rather than of a comment.
	once sync.Once
)

// SetAccessor installs the function that Of answers with. The first call wins, later calls and a nil accessor are
// ignored.
//
// Package fiber calls this from its init. Nothing else should call it.
func SetAccessor(fn func(c any) *Notes) {
	if fn == nil {
		return
	}
	once.Do(func() { accessor = fn })
}

// Of returns the notes of c, which must be a fiber.Ctx. Like the user values, they are not to be used any more once the
// request has timed out: the handler that the timeout gave up on may still use them.
func Of(c any) *Notes {
	return accessor(c)
}
