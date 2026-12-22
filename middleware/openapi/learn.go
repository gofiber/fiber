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

// Learn learns, from now on, what each route of app binds, reads and answers, for the documents the middleware serves
// for app. Call it during setup, on the root app; a second call does nothing.
//
// The first time a route binds a struct from a source, with a media type and an auto handling setting, the bind is
// stored for the route, under its method, path pattern and host patterns rather than the URL of the request. The route
// then documents the struct as the route helpers would: a parameter source as Params documents it, a body as Accepts
// does, and All split by tags as a typed request is. What the route declares wins a clash, and a bind with auto
// handling documents the 400 it answers. Every struct a route binds is published, internal fields included: tag a field
// openapi:"-" to keep it out.
//
// A value that a handler reads by its name, as with c.Query or fiber.Query, is documented as an optional parameter of
// the type it is parsed into, or as a field or a file of a form, where nothing else documents it. The headers that
// clients send on their own are left out, and so is a name that looks like data. The names of the others are published:
// Config.InferParameter keeps one out.
//
// Every response is learned as it is sent, once it is complete: its status, its media type, whether it had a Location
// header, and the value that JSON, XML, CBOR or MsgPack encoded for it. It is documented on the route the request was
// for, whoever answered: its handlers, the app's error handler, or a Use handler that refused the request; not what a
// Use handler in front of the route answers with success, such as a file or a cached copy. A value of a Go type is
// documented as Returns documents it. Data without one, such as a fiber.Map or a field of type any, is documented by the
// keys and types it held, never by its values, and a body that was not encoded as text or as bytes, by its media type. A
// map with a key that does not look like a field name is a plain object. What the route declares wins, then what the
// config documents for it, and what they leave open, such as the body of a Response with a description only, is filled
// in.
//
// The served document is built again on its next request, without moving App.RoutesRevision. What a route has shown
// before is a lookup that allocates nothing, and what is kept of a route is bounded, so a client cannot grow the
// document.
//
// Not stored are what a handler binds or reads after c.Next() has returned, and what the app's error handler does, as
// the route c.Route() names then is not theirs; binds on a context with no route, binds into anything but a struct and
// those of a typed route's own handlers, which document their request already; what Fiber's own middleware reads; the
// answers to a request no endpoint matched, those a timeout gave up on and dropped or hijacked connections; and anything
// of an automatic HEAD route, which is not documented. [Generate] leaves out what was learned.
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

// learnedStores finds the store of each app Learn was called for. It keeps neither alive: the app holds its store
// through its hooks, and the store holds the app's routes.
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

// learnedRevision is moved on by each bind or answer learned for app; 0 without Learn.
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

// learnedStore is what Learn learned for one app: what is stored is bounded by the app's routes, the types they bind
// and send and the bounds of a shape, never by what a request holds.
type learnedStore struct {
	routes   sync.Map        // the *learnedRoute of each *fiber.Route seen, read without a lock
	learned  []*learnedRoute // the routes something was learned for, in that order; guarded by mu
	revision atomic.Uint64   // moved on by each bind stored, and each answer that showed something new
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
	// settled tells which handlers of the route are Fiber's own middleware, whose reads are not learned.
	settled []bool
	// typed is set for a typed route, whose binds fill the views of the request it documents itself, so they are not
	// stored; undocumented for an automatic HEAD route, for which nothing is.
	typed        bool
	undocumented bool
	listed       bool        // the route is in the store's learned; guarded by its mutex
	restates     atomic.Bool // a handler sets the status after the value, so what is known of a status does not describe a value
}

// learnedBind tells learned binds apart. It holds the struct's type, not a value of it: a value with a slice or a
// map field cannot be compared.
type learnedBind struct {
	typ          reflect.Type
	source       string
	mediaType    string
	autoHandling bool
}

// learn stores a bind of route the first time the route makes it. After c.Next() has returned, or in the app's error
// handler, the route is not that of the handler that binds.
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

// changed lists the route of entry among the learned ones and moves the revision on, once what was learned is stored.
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

// snapshot returns what was learned by route key, for one document: the key of each route as it is now, which the
// copies GetRoutes makes for the document share.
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
