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

// LearnBindings learns, from now on, the structs each route of app binds, for the documents the middleware serves for
// app. Call it during setup, on the root app; a second call does nothing.
//
// It registers an OnBind hook on app. The first time a route binds a struct from a source, with a media type and an
// auto handling setting, the bind is stored for the route, under its method, path pattern and host patterns rather
// than the URL of the request. The route then documents the struct as the route helpers would: a parameter source as
// Params documents it, a body as Accepts does, and All split by tags as a typed request is. What the route declares
// wins a clash, and a bind with auto handling documents the 400 it answers. The served document is built again on its
// next request, without moving App.RoutesRevision. A later bind of the same struct is a lookup that allocates nothing.
// Every struct a route binds is published, internal fields included: tag a field openapi:"-" to keep it out.
//
// The route is the one the router matched last, which c.Route() returns. A Use handler that binds after c.Next()
// returns stores its bind under the route c.Next() reached. An error handler that binds for a request no endpoint
// matched stores its bind under the last Use route the request passed, whose binds then cover its prefix: register
// the middleware after the routes, so that such binds land on its own route, which covers nothing, or keep binds out
// of the error handler. Not stored are binds on a context with no route, binds into anything but a struct, the binds
// of a typed route's own handlers, which document their request already, and those of automatic HEAD routes, which
// are not documented. [Generate] leaves learned binds out.
func LearnBindings(app *fiber.App) {
	if app == nil {
		panic("openapi: LearnBindings needs an app")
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
}

// learnedStores finds the store of each app LearnBindings was called for. It keeps neither alive: the app holds its
// store through the OnBind hook, and the store holds the app's routes.
var learnedStores struct {
	byApp map[weak.Pointer[fiber.App]]weak.Pointer[learnedStore]
	mu    sync.Mutex
}

// learnedStoreOf returns the store LearnBindings gave app, or nil.
func learnedStoreOf(app *fiber.App) *learnedStore {
	learnedStores.mu.Lock()
	defer learnedStores.mu.Unlock()
	return learnedStores.byApp[weak.Make(app)].Value()
}

// learnedRevision is moved on by each bind learned for app; 0 without LearnBindings.
func learnedRevision(app *fiber.App) uint64 {
	if store := learnedStoreOf(app); store != nil {
		return store.revision.Load()
	}
	return 0
}

// learnedSnapshot returns the binds learned for the routes of app, for one document; nil without LearnBindings.
func learnedSnapshot(app *fiber.App) map[learnedKey][]bindDoc {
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

// learnedBinds returns the binds learned for a route, in the order they were first made.
func learnedBinds(learned map[learnedKey][]bindDoc, r *fiber.Route) []bindDoc {
	if len(learned) == 0 {
		return nil
	}
	return learned[learnedKeyOf(r)]
}

// learnedStore is what LearnBindings learned for one app: what is stored is bounded by the app's routes and the
// structs they bind, never by what a request holds.
type learnedStore struct {
	routes   sync.Map        // the *learnedRoute of each *fiber.Route a struct was bound for, read without a lock
	learned  []*learnedRoute // the routes with a bind, in the order of their first one; guarded by mu
	revision atomic.Uint64   // moved on by each bind stored
	mu       sync.Mutex      // serializes the writers and the snapshots
}

// learnedRoute is what a route learned, with the route and what its first sighting read of it.
type learnedRoute struct {
	binds atomic.Pointer[[]bindDoc] // replaced under the store's mutex, never changed in place
	// route is the route the binds were made on, whose key snapshot reads: a registration of its method, path and
	// hosts that merges into it later moves its handlers to another array.
	route *fiber.Route
	// ignored is set for a typed route, whose binds fill the views of the request it documents itself, and for an
	// automatic HEAD route, which is not documented: their binds are not stored.
	ignored bool
}

// learnedBind tells learned binds apart. It holds the struct's type, not a value of it: a value with a slice or a
// map field cannot be compared.
type learnedBind struct {
	typ          reflect.Type
	source       string
	mediaType    string
	autoHandling bool
}

// learn stores a bind of route the first time the route makes it.
func (s *learnedStore) learn(route *fiber.Route, data fiber.BindData) {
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
	if entry.ignored || entry.has(bind) {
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
	entry := &learnedRoute{route: route, ignored: route.IsAutoHead() || (op != nil && op.handlerName != "")}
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
	var binds []bindDoc
	if current := entry.binds.Load(); current != nil {
		binds = *current
	} else {
		s.learned = append(s.learned, entry)
	}
	// Clip makes append copy: a document may be reading the current array.
	next := append(slices.Clip(binds), bindDoc{
		model:        reflect.Zero(bind.typ).Interface(),
		source:       bind.source,
		mediaType:    bind.mediaType,
		autoHandling: bind.autoHandling,
	})
	entry.binds.Store(&next)
	s.revision.Add(1)
}

// snapshot returns the learned binds by route key, for one document: the key of each route as it is now, which the
// copies GetRoutes makes for the document share.
func (s *learnedStore) snapshot() map[learnedKey][]bindDoc {
	s.mu.Lock()
	defer s.mu.Unlock()
	learned := make(map[learnedKey][]bindDoc, len(s.learned))
	for _, entry := range s.learned {
		key := learnedKeyOf(entry.route)
		learned[key] = append(learned[key], *entry.binds.Load()...)
	}
	return learned
}
