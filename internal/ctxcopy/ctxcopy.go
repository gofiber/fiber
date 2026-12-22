// Package ctxcopy tells the Locals that a fiber.CtxCopy leaves out, since it holds those of its request past the
// request's end.
package ctxcopy

// RequestLocal is implemented by a Local that is of use to its request alone, such as one its Close returns to a pool:
// a copy of the request leaves it out.
type RequestLocal interface {
	CtxCopyOmits()
}

// Omits reports whether a copy of a request leaves out value, one of its Locals.
func Omits(value any) bool {
	_, ok := value.(RequestLocal)
	return ok
}
