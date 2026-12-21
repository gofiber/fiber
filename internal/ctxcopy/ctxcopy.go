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

// Is reports whether fctx belongs to a Ctx built of a fiber.CtxCopy.
func Is(fctx *fasthttp.RequestCtx) bool {
	_, ok := fctx.Conn().(Conn)
	return ok
}
