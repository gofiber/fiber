// Package requestwatch lets openapi.Learn see what the handlers of an app do with its requests: what they bind, which
// values they read by name, which values they encode and how each response ends up.
//
// Package fiber tells the watcher of an app about it. It is internal because the reports depend on how the router runs
// handlers, which can change. Importing fiber here would create a cycle, so fiber installs the functions behind Attach
// and Of, as it does for clientip.
package requestwatch

import (
	"hash/maphash"
	"reflect"
	"sync"
)

// The sources of a Read, in addition to the BindSource constants of fiber.
const (
	SourceForm = "form" // FormValue, which looks in the query string before the form
	SourceFile = "file" // FormFile
)

// SourceAll is the source of a Bind by All, which binds every source.
const SourceAll = "all"

// Bind is a call of a method of c.Bind(): Header, Cookie, Query, URI, Body, JSON, XML, Form, CBOR, MsgPack or All.
type Bind struct {
	// Out is the value passed to the method.
	Out any
	// Source is SourceAll or the BindSource constant of what the method binds.
	Source string
	// MediaType is the media type that JSON, XML, Form, CBOR and MsgPack decode; "" for Body and the other methods.
	MediaType string
	// AutoHandling is set when the bind answers its own 400 (WithAutoHandling).
	AutoHandling bool
}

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
	size  int
	sum   uint64
}

var seed = maphash.MakeSeed()

// SetBody notes that the value was encoded as body. It keeps a checksum, because a handler can write to the body.
func (n *Note) SetBody(body []byte) { n.size, n.sum = len(body), maphash.Bytes(seed, body) }

// HasBody reports whether body is what the value was encoded as.
func (n *Note) HasBody(body []byte) bool {
	return len(body) > 0 && len(body) == n.size && maphash.Bytes(seed, body) == n.sum
}

// Watcher is told what the handlers of an app do. Its methods run on the goroutine of the handler, for every request. C
// stands for fiber.Ctx. c is always a *fiber.DefaultCtx, and only one call at a time is made for it, so a method that binds, reads by name or encodes with c waits for itself forever.
//
// Bind and Read are only called while it is certain which handler of c.Route() runs. That is not the case once c.Next()
// has returned and in the app's ErrorHandler.
type Watcher[C any] interface {
	// Bind is called once per bind, before the method decodes anything. handler is what Read.Handler is.
	Bind(c C, handler int, bind Bind)
	// Read is called before a value is read by name.
	Read(c C, read Read)
	// Encode is called after JSON, XML, CBOR or MsgPack has written value to the response.
	Encode(c C, value any, note *Note)
	// Respond is called once the response to a request is complete, with the note of its last Encode.
	Respond(c C, note *Note)
}

// Wrapper is a context that wraps the one of the request, as a combine group gives its handlers one. C stands for
// fiber.Ctx. The watcher is told what is done with the wrapped one.
type Wrapper[C any] interface {
	Wrapped(token Token) C
}

// Token keeps the handlers of an app from calling Wrapped, because they cannot make one.
type Token struct{}

var (
	attach     = func(_, _ any) {}
	of         = func(any) any { return nil }
	holdsValue = func(any) bool { return false }
	recoded    = func(any) {}
	install    sync.Once
)

// Install sets what Attach, Of, HoldsValue and Recoded do. The first call wins. Package fiber calls this from its init,
// and nothing else should.
func Install(attachTo func(app, watcher any), watcherOf func(app any) any, bodyHoldsValue func(c any) bool, bodyRecoded func(c any)) {
	install.Do(func() { attach, of, holdsValue, recoded = attachTo, watcherOf, bodyHoldsValue, bodyRecoded })
}

// Attach gives app, which must be a *fiber.App, its watcher. An app keeps the first one it gets.
func Attach[C any](app any, watcher Watcher[C]) { attach(app, watcher) }

// Of returns the watcher of app, which must be a *fiber.App, or nil.
func Of(app any) any { return of(app) }

// HoldsValue reports whether the body of c, a fiber.Ctx, still is the value that was encoded for it. A middleware that
// gives the body another content coding, as compress does, asks this first. If so, it calls Recoded afterwards.
func HoldsValue(c any) bool { return holdsValue(c) }

// Recoded tells that the body of c is the same value in another content coding now.
func Recoded(c any) { recoded(c) }
