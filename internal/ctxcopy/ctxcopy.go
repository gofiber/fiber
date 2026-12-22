// Package ctxcopy tells the Locals that a fiber.CtxCopy leaves out, since it holds those of its request past the
// request's end.
package ctxcopy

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
