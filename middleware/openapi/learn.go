package openapi

import (
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

// Learn learns, from now on, the structs each route of app binds and the values it answers with, for the documents the
// middleware serves for app. Call it during setup, on the root app; a second call does nothing.
//
// It registers an OnBind and an OnEncode hook on app. The first time a route binds a struct from a source, with a
// media type and an auto handling setting, the bind is stored for the route, under its method, path pattern and host
// patterns rather than the URL of the request. The route then documents the struct as the route helpers would: a
// parameter source as Params documents it, a body as Accepts does, and All split by tags as a typed request is. What
// the route declares wins a clash, and a bind with auto handling documents the 400 it answers. Every struct a route
// binds is published, internal fields included: tag a field openapi:"-" to keep it out.
//
// A value that JSON, XML, CBOR or MsgPack writes to the response is learned with the status and the media type it is
// sent with, also from the app's error handler. A value of a Go type is documented as Returns documents it. Data
// without one, such as a fiber.Map or a field of type any, is documented by the keys and types it held, never by its
// values. A map with a key that does not look like a field name is a plain object, and what is kept of a response is
// bounded, so a client cannot grow the document. A status the route declares is not learned over.
//
// The served document is built again on its next request, without moving App.RoutesRevision. A later bind of the same
// struct, or answer of the same type, is a lookup that allocates nothing.
//
// The route is the one the router matched last, which c.Route() returns. A Use handler that binds after c.Next()
// returns stores its bind under the route c.Next() reached. An error handler that binds for a request no endpoint
// matched stores its bind under the last Use route the request passed, whose binds then cover its prefix: register
// the middleware after the routes, so that such binds land on its own route, which covers nothing, or keep binds out
// of the error handler. What is answered while a Use route is the last one matched is not stored, so neither are the
// refusals of a Use handler nor the 404 of a request no endpoint matched. Not stored either are binds and answers on
// a context with no route, binds into anything but a struct, those of a typed route's own handlers, which document
// their request and response already, and those of automatic HEAD routes, which are not documented. [Generate] leaves
// out what was learned.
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
	app.Hooks().OnEncode(func(c fiber.Ctx, data fiber.EncodeData) { store.learnResponse(c.Route(), data) })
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

// maxLearnedResponses bounds the answers kept of a route, by status and media type: a handler can take either from the
// request.
const maxLearnedResponses = 64

// learnedDocs is what was learned for a route.
type learnedDocs struct {
	binds     []bindDoc         // in the order they were first made
	responses []learnedResponse // in the order their status and media type were first sent
}

// learnedResponse is what a route answered with one status and media type.
type learnedResponse struct {
	shape     *valueShape
	mediaType string // lower-cased, without parameters
	status    int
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
	// route is the route the binds were made on, whose key snapshot reads: a registration of its method, path and
	// hosts that merges into it later moves its handlers to another array.
	route *fiber.Route
	// ignored is set for a typed route, which documents its request and response itself, and for an automatic HEAD
	// route, which is not documented: nothing is stored for them.
	ignored bool
	listed  bool // the route is in the store's learned; guarded by its mutex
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

// learnResponse stores what an answer of route shows that its earlier ones with this status and media type did not.
func (s *learnedStore) learnResponse(route *fiber.Route, data fiber.EncodeData) {
	// A Use route answers for every route its prefix covers, or for none, so what it sent documents no route.
	if route == nil || len(route.Handlers) == 0 || route.IsMiddleware() || data.Status < 100 || data.Status > 599 {
		return
	}
	entry := s.route(route)
	if entry.ignored {
		return
	}
	responses := loaded(&entry.responses)
	mediaType, _, _ := strings.Cut(data.MediaType, ";")
	mediaType = utils.TrimSpace(mediaType)
	if i := findResponse(responses, data.Status, mediaType); i >= 0 {
		known := &responses[i]
		if observe(known.shape, data.Value, formatTag(known.mediaType)) == known.shape {
			return
		}
	} else if len(responses) >= maxLearnedResponses || !isMediaType(mediaType) {
		return
	}
	s.addResponse(entry, data, mediaType)
}

// addResponse observes an answer again with the store locked, as a concurrent request may have shown the same.
func (s *learnedStore) addResponse(entry *learnedRoute, data fiber.EncodeData, mediaType string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	responses := loaded(&entry.responses)
	i := findResponse(responses, data.Status, mediaType)
	next := slices.Clone(responses) // a document may be reading the current array
	if i < 0 {
		if len(responses) >= maxLearnedResponses {
			return
		}
		// The media type can point into the buffer of the request.
		mediaType = utilsstrings.ToLower(strings.Clone(mediaType))
		i, next = len(next), append(next, learnedResponse{status: data.Status, mediaType: mediaType})
	}
	shape := observe(next[i].shape, data.Value, formatTag(next[i].mediaType))
	if shape == next[i].shape {
		return
	}
	next[i].shape = shape
	entry.responses.Store(&next)
	s.changed(entry)
}

// findResponse returns the index of the answers with a status and media type, or -1.
func findResponse(responses []learnedResponse, status int, mediaType string) int {
	return slices.IndexFunc(responses, func(r learnedResponse) bool {
		return r.status == status && utils.EqualFold(r.mediaType, mediaType)
	})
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
		learned[key] = docs
	}
	return learned
}

// learnedResponses are the answers of a route as responses by status, with the schema of each media type.
func learnedResponses(answers []learnedResponse) map[string]RouteResponse {
	if len(answers) == 0 {
		return nil
	}
	responses := make(map[string]RouteResponse, len(answers))
	for i := range answers {
		status := responseKey(answers[i].status)
		if responses[status].Content == nil {
			responses[status] = RouteResponse{Content: make(map[string]RouteMediaType)}
		}
		responses[status].Content[answers[i].mediaType] = RouteMediaType{Schema: answers[i].shape}
	}
	return responses
}
