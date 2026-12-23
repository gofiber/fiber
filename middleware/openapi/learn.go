package openapi

import (
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/gofiber/fiber/v3"
)

// Learn makes the documents that the middleware serves for app show what each route binds, reads and answers, as
// requests come in. Call it during setup, on the root app. A second call does nothing.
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
// of type any, is documented by the keys and types it held, and never by its values. A map with a key that does not
// look like a field name becomes a plain object. A body that Fiber did not encode is documented by its media type, as
// text or as bytes.
//
// What the route declares takes precedence, followed by what the config documents for it. What they leave open is
// filled in, such as the body of a Response that only has a description.
//
// Everything is stored under the method, path pattern and host patterns of the route, never under the URL of a request.
// There are limits to what is kept of a route, so a client cannot make the document grow, and nothing is allocated for
// what a route has shown before. The served document is rebuilt on its next request, and App.RoutesRevision does not
// change.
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
func Learn(app *fiber.App) {
	if app == nil {
		panic("openapi: Learn needs an app")
	}
	learnedStores.mu.Lock()
	defer learnedStores.mu.Unlock()
	key := weak.Make(app)
	if learnedStores.byApp[key].Value() != nil {
		return
	}
	for stale := range learnedStores.byApp {
		if stale.Value() == nil {
			delete(learnedStores.byApp, stale)
		}
	}
	if learnedStores.byApp == nil {
		learnedStores.byApp = make(map[weak.Pointer[fiber.App]]weak.Pointer[learnedStore])
	}
	store := &learnedStore{}
	learnedStores.byApp[key] = weak.Make(store)
	app.Hooks().OnBind(func(c fiber.Ctx, data fiber.BindData) { store.learn(c.Route(), data) })
	app.Hooks().OnRead(store.learnRead)
	app.Hooks().OnEncode(store.noteAnswer)
	app.Hooks().OnResponse(store.learnAnswer)
}

// learnedStores finds the store of each app that Learn was called for. It keeps neither of them alive. The app holds
// its store through its hooks, and the store holds the routes of the app.
var learnedStores struct {
	byApp map[weak.Pointer[fiber.App]]weak.Pointer[learnedStore]
	mu    sync.Mutex
}

// learnedStoreOf returns the store Learn gave app, or nil.
func learnedStoreOf(app *fiber.App) *learnedStore {
	learnedStores.mu.Lock()
	defer learnedStores.mu.Unlock()
	return learnedStores.byApp[weak.Make(app)].Value()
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
	binds     []bindDoc         // in the order they were first made
	responses []learnedResponse // in the order their status and media type were first sent
	reads     []learnedRead     // in the order they were first made
}

// learnedStore is what Learn learned for one app. Its size depends on the routes of the app, the types they bind and
// send and the limits of a shape, and not on what requests contain.
type learnedStore struct {
	routes   sync.Map        // the *learnedRoute of each *fiber.Route seen, read without a lock
	learned  []*learnedRoute // the routes something was learned for, in that order; guarded by mu
	revision atomic.Uint64   // increases with each new bind, read or answer that is stored
	mu       sync.Mutex      // serializes the writers and the snapshots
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
	restates     atomic.Bool // a handler sets the status after encoding, so a value is not compared with what is known of the current status
}

// learnedBind tells learned binds apart. It holds the struct's type, not a value of it: a value with a slice or a
// map field cannot be compared.
type learnedBind struct {
	typ          reflect.Type
	source       string
	mediaType    string
	autoHandling bool
}

// learn stores a bind of route the first time the route makes it. It skips binds after c.Next() has returned and in the
// app's error handler, because route may then not be the route of the handler that binds.
func (s *learnedStore) learn(route *fiber.Route, data fiber.BindData) {
	if data.AfterNext {
		return
	}
	t := reflect.TypeOf(data.Out)
	if t == nil || t.Kind() != reflect.Pointer {
		return
	}
	if t = derefType(t); t.Kind() != reflect.Struct {
		return // a map, such as the one the logger's ${reqHeaders} binds, or another value no struct documents
	}
	// On a context with no route, c.Route() makes a route without handlers for each call, from the request's path:
	// storing it would let clients grow the store.
	if route == nil || len(route.Handlers) == 0 {
		return
	}
	entry := s.route(route)
	bind := learnedBind{typ: t, source: data.Source, mediaType: data.MediaType, autoHandling: data.AutoHandling}
	if entry.typed || entry.undocumented || entry.has(bind) {
		return
	}
	s.add(entry, bind)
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
	entry := &learnedRoute{route: route, settled: settledHandlers(route), typed: op != nil && op.handlerName != "", undocumented: route.IsAutoHead()}
	if v, loaded := s.routes.LoadOrStore(route, entry); loaded {
		if first, ok := v.(*learnedRoute); ok {
			return first // a concurrent request saw the route first
		}
	}
	return entry
}

// has reports whether the route stored the bind already.
func (r *learnedRoute) has(bind learnedBind) bool {
	binds := r.binds.Load()
	if binds == nil {
		return false
	}
	for i := range *binds {
		known := &(*binds)[i]
		if (learnedBind{reflect.TypeOf(known.model), known.source, known.mediaType, known.autoHandling}) == bind {
			return true
		}
	}
	return false
}

// add stores a bind for the route of entry, unless a concurrent request stored it first, and moves the revision on
// once the bind is stored: a document built for the new revision finds it.
func (s *learnedStore) add(entry *learnedRoute, bind learnedBind) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry.has(bind) {
		return
	}
	// Clip makes append copy: a document may be reading the current array.
	next := append(slices.Clip(loaded(&entry.binds)), bindDoc{
		model:        reflect.Zero(bind.typ).Interface(),
		source:       bind.source,
		mediaType:    bind.mediaType,
		autoHandling: bind.autoHandling,
	})
	entry.binds.Store(&next)
	s.changed(entry)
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
		learned[key] = docs
	}
	return learned
}
