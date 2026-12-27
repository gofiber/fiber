// Package requestwatch lets openapi.Learn see what the handlers of an app do with its requests: what they bind, which
// values they read by name, which values they encode and how each response ends up.
//
// Package fiber tells the watcher of an app about it. It is internal because the reports depend on how the router runs
// handlers, which can change. Importing fiber here would create a cycle, so fiber installs the functions behind Attach
// and Of, as it does for clientip.
package requestwatch

import (
	"reflect"
	"sync"
)

// The sources of a Read, in addition to the BindSource constants of fiber.
const (
	SourceForm = "form" // FormValue, which looks in the query string before the form
	SourceFile = "file" // FormFile
)

// Read is a value that a handler reads from the request by name.
type Read struct {
	// Type is what the value is parsed into: V for fiber.Query[V] and the like, string for the methods of fiber.Ctx, and
	// *multipart.FileHeader for FormFile.
	Type reflect.Type
	// Key is the name. It can point into the request's buffer, so copy it to keep it.
	Key string
	// Source is SourceForm, SourceFile, or the BindSource constant of the query, the headers, the cookies or the path.
	// Only a path parameter that is parsed into a type is reported, because the pattern of the route has the others.
	Source string
	// Handler is the index of the handler that reads, among the handlers of c.Route().
	Handler int
}

// Note is what a watcher keeps from Encode to Respond of the same request. The user values are no place for it, because
// a handler that a timeout gave up on still encodes while the handlers in front of it use them.
type Note struct {
	// Value is what the watcher found out about the value that was encoded last.
	Value any
	// Body is the body that the value was encoded as. Only HasBody uses it, because the memory can have another purpose
	// once the response has another body.
	Body []byte
}

// HasBody reports whether body still is what the value was encoded as.
func (n *Note) HasBody(body []byte) bool {
	return len(body) > 0 && len(body) == len(n.Body) && &body[0] == &n.Body[0]
}

// Watcher is told what the handlers of an app do. Its methods run on the goroutine of the handler, for every request. C
// stands for fiber.Ctx and B for fiber.BindData. c is always a *fiber.DefaultCtx, and only one call at a time is made
// for it, so a method that binds, reads by name or encodes with c waits for itself forever.
//
// Bind and Read are only called while it is certain which handler of c.Route() runs. That is not the case once c.Next()
// has returned, in the app's ErrorHandler and in a hook.
type Watcher[C, B any] interface {
	// Bind is called before a method of c.Bind() decodes anything. handler is what Read.Handler is.
	Bind(c C, handler int, bind B)
	// Read is called before a value is read by name.
	Read(c C, read Read)
	// Encode is called after JSON, XML, CBOR or MsgPack has written value to the response.
	Encode(c C, value any, note *Note)
	// Respond is called once the response to a request is complete, with the note of its last Encode.
	Respond(c C, note *Note)
}

var (
	attach  = func(_, _ any) {}
	of      = func(any) any { return nil }
	recoded = func(any, []byte) {}
	install sync.Once
)

// Install sets what Attach, Of and Recoded do. The first call wins. Package fiber calls this from its init, and nothing
// else should.
func Install(attachTo func(app, watcher any), watcherOf func(app any) any, bodyRecoded func(c any, body []byte)) {
	install.Do(func() { attach, of, recoded = attachTo, watcherOf, bodyRecoded })
}

// Attach gives app, which must be a *fiber.App, its watcher. An app keeps the first one it gets.
func Attach[C, B any](app any, watcher Watcher[C, B]) { attach(app, watcher) }

// Of returns the watcher of app, which must be a *fiber.App, or nil.
func Of(app any) any { return of(app) }

// Recoded tells that a middleware has given the response of c, a fiber.Ctx, the same content in another coding, as
// compress does. body is what the response had before, or nil if that was a stream. It is not read.
func Recoded(c any, body []byte) { recoded(c, body) }
