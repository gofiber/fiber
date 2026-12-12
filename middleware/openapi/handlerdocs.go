package openapi

import (
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/gofiber/fiber/v3"
)

// HandlerDoc is the documentation of a handler function, which the openapidoc generator reads from its doc
// comment at build time and registers with [RegisterHandlerDocs]. A route documents with it what it does not
// set itself.
type HandlerDoc struct {
	// Summary is the first sentence of the doc comment, without the function's name.
	Summary string
	// Description is the rest of the doc comment, as Markdown.
	Description string
	// OperationID is set by an //openapi:id directive.
	OperationID string
	// Tags are set by an //openapi:tags directive.
	Tags []string
	// Deprecated is set by a "Deprecated:" paragraph.
	Deprecated bool
}

var handlerDocs struct {
	byName map[string]HandlerDoc
	mu     sync.RWMutex
}

// RegisterHandlerDocs registers the documentation of handler functions by their runtime name (as
// runtime.FuncForPC reports it, such as "example.com/app/users.List" or "example.com/app.(*Server).GetUser").
// The file the openapidoc generator writes calls it from an init function, so the documentation is there before
// any document is built; nothing reads source files at runtime. A later registration of a name replaces an
// earlier one.
//
// A route takes from the documentation of its handler what it does not set itself: the summary and the
// description (before a summary derived from the handler's name), the operationId (before the route's name),
// the tags (before group tags and Config.Defaults) and the deprecated flag. A typed route uses the handler passed
// to [Typed]; any other route its last handler.
func RegisterHandlerDocs(docs map[string]HandlerDoc) {
	handlerDocs.mu.Lock()
	defer handlerDocs.mu.Unlock()
	if handlerDocs.byName == nil {
		handlerDocs.byName = make(map[string]HandlerDoc, len(docs))
	}
	for name, doc := range docs {
		doc.Tags = slices.Clone(doc.Tags)
		handlerDocs.byName[handlerDocKey(name)] = doc
	}
}

// HandlerDocOf returns the documentation registered for the function with a runtime name, as a route finds it: a
// generic function's name may carry its type arguments, and a method value's its -fm suffix.
func HandlerDocOf(name string) (HandlerDoc, bool) {
	if name == "" {
		return HandlerDoc{}, false
	}
	handlerDocs.mu.RLock()
	defer handlerDocs.mu.RUnlock()
	doc, ok := handlerDocs.byName[handlerDocKey(name)]
	doc.Tags = slices.Clone(doc.Tags)
	return doc, ok
}

// handlerDocKey is the name documentation is registered under: a runtime function name without type arguments
// and without the -fm suffix of a method value, so a generic function and a method value find the
// documentation of their declaration.
func handlerDocKey(name string) string {
	return strings.TrimSuffix(stripTypeArguments(name), "-fm")
}

// funcName is the runtime name of a function value, or "" for nil.
func funcName(fn any) string {
	v := reflect.ValueOf(fn)
	if !v.IsValid() || v.Kind() != reflect.Func || v.IsNil() {
		return ""
	}
	f := runtime.FuncForPC(v.Pointer())
	if f == nil {
		return ""
	}
	return f.Name()
}

// routeHandlerName is the runtime name of the handler a route is documented from: the one Typed was given, or the
// route's last handler.
func routeHandlerName(r *fiber.Route, doc *Operation) string {
	if doc.handlerName != "" {
		return doc.handlerName
	}
	return lastHandlerName(r.InnerHandlers())
}

// applyHandlerDoc fills what a route does not document itself from the registered documentation of its handler.
func applyHandlerDoc(doc *Operation, handler string) {
	generated, ok := HandlerDocOf(handler)
	if !ok {
		return
	}
	if doc.Summary == "" {
		doc.Summary = generated.Summary
	}
	if doc.Description == "" {
		doc.Description = generated.Description
	}
	if doc.OperationID == "" {
		doc.OperationID = generated.OperationID
	}
	if len(doc.Tags) == 0 {
		doc.Tags = generated.Tags
	}
	doc.Deprecated = doc.Deprecated || generated.Deprecated
}
