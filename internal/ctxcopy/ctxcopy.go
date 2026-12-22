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

// Is reports whether fctx belongs to a Ctx built of a fiber.CtxCopy.
func Is(fctx *fasthttp.RequestCtx) bool {
	_, ok := fctx.Conn().(Conn)
	return ok
}
