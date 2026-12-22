// Package ctxcopy tells a Ctx built of a fiber.CtxCopy from a request's own. Such a Ctx holds the Locals of its
// request past the request's end, pooled state of a middleware among them.
package ctxcopy

import (
	"github.com/valyala/fasthttp"
)

// Conn is implemented by the connection of every Ctx built of a fiber.CtxCopy.
type Conn interface {
	CtxCopyConn()
}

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

// Is reports whether fctx belongs to a Ctx built of a fiber.CtxCopy.
func Is(fctx *fasthttp.RequestCtx) bool {
	_, ok := fctx.Conn().(Conn)
	return ok
}
