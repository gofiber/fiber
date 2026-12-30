package openapi

import (
	"cmp"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/requestwatch"
)

// Learn makes the documents that the middleware serves for app show what each route binds, reads and answers, as
// requests come in. Call it during setup, on the root app. A second call does nothing. Of the config, it only uses
// InferParameter and InferKey, and stores nothing that they refuse. They then run while requests are served, so they have
// to be fast and safe for concurrent use.
//
// A struct that a route binds is documented the way the route helpers would do it: a parameter source like Params, a
// body like Accepts, and All split by tags like a typed request. A bind with auto handling documents the 400 it
// answers. Every struct that a route binds is published, including its internal fields. Tag a field openapi:"-" to keep
// it out.
//
// A value that a handler reads by name, as with c.Query or fiber.Query, becomes an optional parameter of the type it is
// parsed into, or a field or a file of a form, unless something else documents it already. Headers that clients send on
// their own are left out, and so are names that look like data. All other names are published. Config.InferParameter
// keeps one out.
//
// A response is learned once it is complete: its status, its media type, whether it has a Location header, and the
// value that JSON, XML, CBOR or MsgPack encoded for it. It is documented on the route the request was for, whether a
// handler of the route, the app's error handler or a Use handler that refused the request sent it. If a Use handler in
// front of the route answers successfully, for example with a file or a cached copy, nothing is learned.
//
// A value of a Go type is documented like Returns documents it. Data without a Go type, such as a fiber.Map or a field
// of type any, is documented by the keys and types it held, and never by its values. These keys are published as well,
// also those of a map that a handler sends back to a client, which any client can add to. Config.InferKey keeps a key
// out. A map with a key that does not look like a field name becomes a plain object, and so does one with too many keys.
// Give the config to Learn as well, so that the keys it refuses do not count. A body that Fiber did not encode is
// documented by its media type, as text or as bytes.
//
// What the route declares takes precedence, followed by what the config documents for it. What they leave open is
// filled in, such as the body of a Response that only has a description.
//
// Everything is stored under the method, path pattern and host patterns of the route, never under the URL of a request.
// There are limits to what is kept of a route, so a client cannot make the document grow. Nothing is allocated for what
// a route has shown before, unless the response changes after a value was encoded for it. The document is rebuilt on its
// next request, and App.RoutesRevision does not change.
//
// The order of the requests makes no difference, with two exceptions. A route that reaches a limit, such as 64 names it
// reads or 8 media types per status, keeps the first ones, so that no client can push them out. And if a handler sets the
// status or the media type after it encoded the value, the first response with them can be documented without its schema.
// The next one adds it.
//
// Do not bind or read in a goroutine while the handler that started it calls c.Next(). That is a data race, and what the
// goroutine binds or reads can end up on another route or be missed.
//
// Not learned are:
//
//   - binds and reads after c.Next() has returned or in the app's error handler, because c.Route() may then return the
//     route of another handler;
//   - binds on a context without a route, binds into anything but a struct, and binds by the handlers of a typed route,
//     which documents its request already;
//   - reads by Fiber's own middleware;
//   - answers to a request that matched no endpoint, answers of a handler that a timeout gave up on, and answers on a
//     dropped or hijacked connection;
//   - anything about an automatic HEAD route, because it is not documented.
//
// [Generate] leaves out what was learned.
func Learn(app *fiber.App, config ...Config) {
	if app == nil {
		panic("openapi: Learn needs an app")
	}
	store := &learnedStore{}
	if len(config) > 0 {
		store.inferParameter, store.inferKey = config[0].InferParameter, config[0].InferKey
	}
	requestwatch.Attach(app, store)
}

var _ requestwatch.Watcher[fiber.Ctx] = (*learnedStore)(nil)

// learnedStoreOf returns the store Learn gave app, or nil.
func learnedStoreOf(app *fiber.App) *learnedStore {
	store, ok := requestwatch.Of(app).(*learnedStore)
	if !ok {
		return nil
	}
	return store
}

// learnedRevision returns a number that increases whenever something new is learned for app. It is 0 without Learn.
func learnedRevision(app *fiber.App) uint64 {
	if store := learnedStoreOf(app); store != nil {
		return store.revision.Load()
	}
	return 0
}

// learnedSnapshot returns what was learned for the routes of app, for one document; nil without Learn.
func learnedSnapshot(app *fiber.App) map[learnedKey]learnedDocs {
	if store := learnedStoreOf(app); store != nil {
		return store.snapshot()
	}
	return nil
}

// learnedKey identifies a route the same way in the route a request matched and in the copies GetRoutes makes of
// it: by its method, path pattern and host patterns, and by the array of its handlers, which the copies share. The
// array tells apart the registrations of one method, path and hosts, such as two Use routes of one prefix, or a Use
// route and a route of its path: each has an array of its own, so no route documents the binds of another.
type learnedKey struct {
	handlers *fiber.Handler // the first element of the route's handler array; nil for a route without handlers
	method   string
	path     string
	domains  string // the route's host patterns, joined by a byte no pattern holds
}

func learnedKeyOf(r *fiber.Route) learnedKey {
	key := learnedKey{method: r.Method, path: r.Path, domains: strings.Join(r.Domains(), "\x00")}
	if len(r.Handlers) > 0 {
		key.handlers = &r.Handlers[0]
	}
	return key
}

// learnedFor returns what was learned for a route.
func learnedFor(learned map[learnedKey]learnedDocs, r *fiber.Route) learnedDocs {
	if len(learned) == 0 {
		return learnedDocs{}
	}
	return learned[learnedKeyOf(r)]
}

// learnedDocs is what was learned for a route.
type learnedDocs struct {
	binds     []bindDoc         // in the order of compareBinds
	responses []learnedResponse // in the order of their status and media type
	reads     []learnedRead     // in the order of compareReads
}

// learnedStore is the watcher of an app that Learn was called for. The app holds it. Its size depends on the routes of
// the app, the types they bind and send and the limits of a shape, and not on what requests contain.
type learnedStore struct {
	inferParameter func(route *fiber.Route, in ParamLocation, name string) bool // of the config given to Learn, or nil
	inferKey       func(route *fiber.Route, key string) bool                    // likewise
	routes         sync.Map                                                     // the *learnedRoute of each *fiber.Route seen, read without a lock
	learned        []*learnedRoute                                              // the routes something was learned for, in that order; guarded by mu
	revision       atomic.Uint64                                                // increases with each new bind, read or answer that is stored
	mu             sync.Mutex                                                   // serializes the writers and the snapshots
}

// learnedRoute is what a route learned, with the route and what its first sighting read of it.
type learnedRoute struct {
	binds     atomic.Pointer[[]bindDoc]         // replaced under the store's mutex, never changed in place
	responses atomic.Pointer[[]learnedResponse] // likewise
	reads     atomic.Pointer[[]learnedRead]     // likewise
	// route is the route the binds were made on, whose key snapshot reads: a registration of its method, path and
	// hosts that merges into it later moves its handlers to another array.
	route *fiber.Route
	// settled tells which handlers of the route are Fiber's own middleware. Their reads are not learned.
	settled []bool
	// typed is set for a typed route. Its binds only fill parts of the request that the route documents itself, so they
	// are not stored. undocumented is set for an automatic HEAD route, for which nothing is stored.
	typed        bool
	undocumented bool
	listed       bool        // the route is in the store's learned; guarded by its mutex
	restates     atomic.Bool // a handler sets the status or the media type after encoding, so a value is not compared with what is known of the current ones
}

// compareBinds orders the binds of a route by the handler that makes them, so that the last of its handlers wins if two
// bind the same parameter. What one handler binds has an order that does not depend on the requests either. JSON is the
// first of its bodies, because only the first one is documented.
func compareBinds(a, b bindDoc) int { //nolint:gocritic // hugeParam: slices.SortFunc passes the binds by value
	format := func(bind *bindDoc) string {
		if bind.mediaType == fiber.MIMEApplicationJSON {
			return ""
		}
		return "-" + bind.mediaType
	}
	return cmp.Or(cmp.Compare(a.handler, b.handler), cmp.Compare(a.source, b.source), cmp.Compare(format(&a), format(&b)),
		compareTypes(reflect.TypeOf(a.model), reflect.TypeOf(b.model)))
}

// compareTypes orders types by what tells them apart in a document. nil comes first. Functions can each declare a type of
// the same name, so types are also compared by what they are made of.
func compareTypes(a, b reflect.Type) int { return compareTypesIn(a, b, nil) }

func compareTypesIn(a, b reflect.Type, compared map[[2]reflect.Type]bool) int {
	switch {
	case a == b || compared[[2]reflect.Type{a, b}]:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	}
	if order := cmp.Or(cmp.Compare(a.String(), b.String()), cmp.Compare(a.PkgPath(), b.PkgPath()), cmp.Compare(a.Kind(), b.Kind())); order != 0 {
		return order
	}
	compared = maps.Clone(compared)
	if compared == nil {
		compared = make(map[[2]reflect.Type]bool)
	}
	compared[[2]reflect.Type{a, b}] = true
	switch a.Kind() {
	case reflect.Map:
		return cmp.Or(compareTypesIn(a.Key(), b.Key(), compared), compareTypesIn(a.Elem(), b.Elem(), compared))
	case reflect.Pointer, reflect.Slice, reflect.Array:
		return compareTypesIn(a.Elem(), b.Elem(), compared)
	case reflect.Struct:
		for i := range min(a.NumField(), b.NumField()) {
			f, g := a.Field(i), b.Field(i)
			if order := cmp.Or(cmp.Compare(f.Name, g.Name), cmp.Compare(f.Tag, g.Tag),
				cmp.Compare(strconv.FormatBool(f.Anonymous), strconv.FormatBool(g.Anonymous)), compareTypesIn(f.Type, g.Type, compared)); order != 0 {
				return order
			}
		}
		return cmp.Compare(a.NumField(), b.NumField())
	default:
		return 0
	}
}

// Bind stores a bind the first time its route makes it.
func (s *learnedStore) Bind(c fiber.Ctx, handler int, data requestwatch.Bind) {
	t := reflect.TypeOf(data.Out)
	if t == nil || t.Kind() != reflect.Pointer {
		return
	}
	if t = derefType(t); t.Kind() != reflect.Struct {
		return // a map, such as the one the logger's ${reqHeaders} binds, or another value no struct documents
	}
	entry := s.route(c.Route())
	if entry.typed || entry.undocumented {
		return
	}
	bind := bindDoc{source: data.Source, mediaType: data.MediaType, handler: handler, autoHandling: data.AutoHandling}
	if hasBind(loaded(&entry.binds), t, &bind) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	binds := loaded(&entry.binds)
	if hasBind(binds, t, &bind) {
		return // another request has stored it in the meantime
	}
	bind.model = reflect.Zero(t).Interface()
	next := append(slices.Clone(binds), bind) // a document may be reading the current array
	entry.binds.Store(&next)
	s.changed(entry)
}

// hasBind reports whether the binds of a route include this one of a struct t. Two handlers that make the same bind have
// one each, because their order decides which bind of a parameter wins.
func hasBind(binds []bindDoc, t reflect.Type, bind *bindDoc) bool {
	return slices.ContainsFunc(binds, func(known bindDoc) bool {
		return known.handler == bind.handler && reflect.TypeOf(known.model) == t && known.source == bind.source &&
			known.mediaType == bind.mediaType && known.autoHandling == bind.autoHandling
	})
}

// route returns the entry of a route, made at its first sighting.
func (s *learnedStore) route(route *fiber.Route) *learnedRoute {
	if v, ok := s.routes.Load(route); ok {
		if entry, ok := v.(*learnedRoute); ok {
			return entry
		}
	}
	op := OperationOf(route)
	// An automatic HEAD route is a copy of its GET route without its documentation, so it is not known as typed.
	entry := &learnedRoute{
		route: route, settled: settledHandlers(route.InnerHandlers()), typed: op != nil && op.handlerName != "", undocumented: route.IsAutoHead(),
	}
	if v, loaded := s.routes.LoadOrStore(route, entry); loaded {
		if first, ok := v.(*learnedRoute); ok {
			return first // a concurrent request saw the route first
		}
	}
	return entry
}

// changed lists the route of entry among the learned ones and increases the revision. Call it after storing what was
// learned.
func (s *learnedStore) changed(entry *learnedRoute) {
	if !entry.listed {
		entry.listed = true
		s.learned = append(s.learned, entry)
	}
	s.revision.Add(1)
}

// loaded returns the slice stored at p, or nil.
func loaded[T any](p *atomic.Pointer[[]T]) []T {
	if stored := p.Load(); stored != nil {
		return *stored
	}
	return nil
}

// snapshot returns what was learned for one document, by route key. It uses the key that each route has now, because
// the copies that GetRoutes makes for the document have the same one.
func (s *learnedStore) snapshot() map[learnedKey]learnedDocs {
	s.mu.Lock()
	defer s.mu.Unlock()
	learned := make(map[learnedKey]learnedDocs, len(s.learned))
	for _, entry := range s.learned {
		key := learnedKeyOf(entry.route)
		docs := learned[key]
		docs.binds = append(docs.binds, loaded(&entry.binds)...)
		docs.responses = append(docs.responses, loaded(&entry.responses)...)
		docs.reads = append(docs.reads, loaded(&entry.reads)...)
		slices.SortFunc(docs.binds, compareBinds)
		slices.SortFunc(docs.reads, compareReads)
		slices.SortFunc(docs.responses, func(a, b learnedResponse) int {
			return cmp.Or(cmp.Compare(a.status, b.status), cmp.Compare(a.mediaType, b.mediaType))
		})
		learned[key] = docs
	}
	return learned
}
