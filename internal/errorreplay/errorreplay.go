// Package errorreplay marks a request the server refused while reading it, for which Fiber still runs the middleware,
// so middleware that stores responses can stay out.
package errorreplay

import (
	"github.com/valyala/fasthttp"
)

type key struct{}

// Mark flags ctx as refused with err until ctx is reset.
func Mark(ctx *fasthttp.RequestCtx, err error) {
	ctx.SetUserValue(key{}, err)
}

// Active reports whether ctx is a refused request.
func Active(ctx *fasthttp.RequestCtx) bool {
	return Err(ctx) != nil
}

// Err returns the error ctx was refused with, or nil for any other request.
func Err(ctx *fasthttp.RequestCtx) error {
	err, _ := ctx.UserValue(key{}).(error) //nolint:errcheck // nil if there is none
	return err
}
