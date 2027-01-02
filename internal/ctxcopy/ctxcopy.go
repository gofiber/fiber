// Package ctxcopy tells the Locals that a fiber.CtxCopy leaves out, since it holds those of its request past the
// request's end.
package ctxcopy

import (
	"strings"
)

// RequestLocal is implemented by a Local that may be of use to its request alone, as one its Close returns to a pool is.
type RequestLocal interface {
	// CtxCopyOmits reports whether a copy of the request leaves the Local out.
	CtxCopyOmits() bool
}

// Omits reports whether a copy of a request leaves out value, one of its Locals.
func Omits(value any) bool {
	local, ok := value.(RequestLocal)
	return ok && local.CtxCopyOmits()
}

// Cloner is implemented by a Local that changes with its request, as one that points into the memory of the request does.
type Cloner interface {
	// CtxCopyClone returns the Local as it is now.
	CtxCopyClone() any
}

// Own returns value, one of the Locals of a request, for a holder that outlives the request or runs next to its handler. A string is
// copied too, since one read of the request points into memory that the next request reuses.
func Own(value any) any {
	switch v := value.(type) {
	case string:
		return strings.Clone(v)
	case Cloner:
		return v.CtxCopyClone()
	default:
		return value
	}
}
