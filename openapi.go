package fiber

// This file holds what Fiber core keeps for the OpenAPI middleware (middleware/openapi), so the rest of the
// router stays free of it. Core knows nothing about OpenAPI itself: it offers a generic way to attach a value
// to the routes of a registration (Annotate and Route.Annotation), a revision counter that tells when the
// route table changed (RoutesRevision), and accessors that describe where a route came from. The middleware
// builds its documentation on these; any other package can use them the same way.

import (
	"maps"
	"slices"
	"sync/atomic"
)

// ### Annotations: the registration a router targets, and the values stored on its routes ###

// docTarget is what App, Group, domainRouter and Registering share to document the route they registered last.
type docTarget[R any] struct {
	// cursor is the latest registration, shared by copies of the owner; nil on App.
	cursor *atomic.Uint64
	app    *App
	self   R
}

func (t *docTarget[R]) document(apply func(route *Route)) R {
	t.app.applyToCursor(t.cursor, apply)
	return t.self
}

// Annotate replaces the value stored under key on the routes of the latest registration with
// update(current), where current is the value stored before or nil. A stored value must not be changed
// afterwards: copies of a route, such as the ones GetRoutes returns, share it. Packages that keep their own
// metadata on a route, like the OpenAPI middleware, use an unexported key type so their keys cannot clash.
// update runs once per route of the registration (a Use or multi-method Add has one per method) while the
// router lock is held, so it must not call methods of the app, such as GetRoute, GetRoutes or Name, which
// would deadlock. Like Name, call it during setup: it is not synchronized with handlers reading Annotation.
func (t *docTarget[R]) Annotate(key any, update func(current any) any) {
	t.document(func(route *Route) {
		next := make(map[any]any, len(route.annotations)+1)
		maps.Copy(next, route.annotations)
		next[key] = update(route.annotations[key])
		route.annotations = next
	})
}

func newGroup(app *App, prefix string, parent *Group) *Group {
	grp := &Group{Prefix: prefix, parentGroup: parent}
	grp.docTarget = docTarget[Router]{cursor: new(atomic.Uint64), app: app, self: grp}
	return grp
}

//nolint:gocritic // hugeParam: the matcher is stored by value.
func newDomainRouter(app *App, group *Group, matcher domainMatcher, lastRegID uint64) *domainRouter {
	id := domainRouterID.Add(1)
	d := &domainRouter{group: group, matcher: matcher, declinedKey: declinedDomainsKey(id / 64), declinedBit: 1 << (id % 64)}
	d.docTarget = docTarget[Router]{cursor: new(atomic.Uint64), app: app, self: d}
	d.cursor.Store(lastRegID)
	return d
}

func newRegistering(app *App, group *Group, domain *domainRouter, path string) *Registering {
	r := &Registering{group: group, domain: domain, path: path}
	r.docTarget = docTarget[Register]{cursor: new(atomic.Uint64), app: app, self: r}
	return r
}

// applyToCursor applies a documentation change to the registration cursor points at. A nil cursor is the
// app's own and targets its latest registration; a cursor still at 0 belongs to a router that registered
// nothing yet, and changes nothing rather than retargeting the app's latest route.
func (app *App) applyToCursor(cursor *atomic.Uint64, apply func(route *Route)) {
	if apply == nil {
		return
	}
	app.mutex.Lock()
	defer app.mutex.Unlock()

	regID := app.latestRegID
	if cursor != nil {
		regID = cursor.Load()
	}
	if regID == 0 {
		return
	}
	app.applyAndBumpLocked(regID, apply)
}

// applyAndBumpLocked applies a mutation to the entries of regID and bumps the routes revision; the caller must hold app.mutex.
func (app *App) applyAndBumpLocked(regID uint64, apply func(route *Route)) {
	if app.applyToRegIDLocked(regID, apply) {
		app.bumpRoutesRevision()
	}
}

// applyToRegIDLocked applies a mutation to every entry of regID except mount placeholders.
func (app *App) applyToRegIDLocked(regID uint64, apply func(route *Route)) bool {
	applied := false
	for _, route := range app.regEntries[regID] {
		if route.mount {
			continue
		}
		apply(route)
		applied = true
	}
	return applied
}

// remember records regID as the registration the helpers target, on the router and on its group.
// A registration through a route chain counts too, so Name names it rather than setting the group's name prefix.
func (d *domainRouter) remember(regID uint64) {
	d.cursor.Store(regID)
	if d.group != nil {
		d.group.cursor.Store(regID)
		d.group.hasAnyRoute = true
	}
}

func (d *domainRouter) registerWrapped(methods []string, path string, group *Group, handlers []Handler) uint64 {
	return d.app.registerChain(methods, path, group, d.hosts(), handlers, d.wrapHandlers(handlers, false))
}

// ### Registration index and routes revision ###

// trackRegistrationLocked records that registration id filed route: it indexes the entry, makes id the
// latest registration when it is newer and bumps the routes revision. The caller must hold app.mutex.
func (app *App) trackRegistrationLocked(id uint64, route *Route, group *Group) {
	app.bumpRoutesRevision()
	app.indexRouteLocked(id, route)
	if app.regGroups == nil {
		app.regGroups = make(map[uint64]*Group)
	}
	app.regGroups[id] = group
	if id > app.latestRegID {
		app.latestRegID = id
	}
}

func (app *App) indexRouteLocked(id uint64, route *Route) {
	if app.regEntries == nil {
		app.regEntries = make(map[uint64][]*Route)
	}
	entries := app.regEntries[id]
	if n := len(entries); n > 0 && entries[n-1] == route {
		return
	}
	if entries == nil && id == route.id {
		// The registration files one copy in each of its stacks: size the list once.
		entries = make([]*Route, 0, max(route.copies, 1))
	}
	app.regEntries[id] = append(entries, route)
	if id != route.id {
		// A later registration merged into the route: the route holds only the id of the one that filed it.
		if app.entryRegs == nil {
			app.entryRegs = make(map[*Route][]uint64)
		}
		app.entryRegs[route] = append(app.entryRegs[route], id)
	}
}

// unindexRouteLocked drops a removed entry from its registrations; the caller must hold app.mutex.
func (app *App) unindexRouteLocked(route *Route) {
	app.unindexFromLocked(route.id, route)
	for _, id := range app.entryRegs[route] {
		app.unindexFromLocked(id, route)
	}
	delete(app.entryRegs, route)
}

func (app *App) unindexFromLocked(id uint64, route *Route) {
	entries := slices.DeleteFunc(app.regEntries[id], func(entry *Route) bool { return entry == route })
	if len(entries) == 0 {
		delete(app.regEntries, id)
		delete(app.regGroups, id)
		return
	}
	app.regEntries[id] = entries
}

// RoutesRevision returns a counter bumped on every route change, for lock-free staleness checks.
func (app *App) RoutesRevision() uint64 {
	return app.routesRevision.Load()
}

func (app *App) bumpRoutesRevision() {
	app.routesRevision.Add(1)
}

// ### Route accessors ###

// IsMiddleware reports whether the route was registered via Use().
func (r *Route) IsMiddleware() bool {
	return r.use
}

// IsAutoHead reports whether the route is an automatic HEAD twin of a GET route.
func (r *Route) IsAutoHead() bool {
	return r.autoHead
}

// Annotation returns the value stored under key by Annotate, or nil. The value is shared with every copy
// of the route and must not be modified.
func (r *Route) Annotation(key any) any {
	return r.annotations[key]
}

func (r *Route) captureGroupLocked() {
	if r.group == nil {
		r.groupPrefix, r.groupName = "", ""
		return
	}
	r.groupPrefix, r.groupName = r.group.Prefix, r.group.name
}

// GroupPrefix returns the prefix of the route's group, or "" without one.
func (r *Route) GroupPrefix() string {
	return r.groupPrefix
}

// GroupName returns the group's name at registration time, or "" if none.
func (r *Route) GroupName() string {
	return r.groupName
}

// InnerHandlers returns the handlers as registered, before a domain router wrapped them in a host check.
func (r *Route) InnerHandlers() []Handler {
	if len(r.docHandlers) > 0 {
		return r.docHandlers
	}
	return r.Handlers
}

// Domains returns every host pattern the route is behind, innermost first, or nil for any host. A request
// reaches the route only when its hostname matches all of them.
func (r *Route) Domains() []string {
	if len(r.hosts) == 0 {
		return nil
	}
	patterns := make([]string, len(r.hosts))
	for i := range r.hosts {
		patterns[i] = r.hosts[i].pattern
	}
	return patterns
}

// ### Route copies ###

// copyRoute clones a route, deliberately leaving group behind: a clone belongs
// to whichever app it is being placed in, and Name() would otherwise prefix it
// with the group name of the app it came from. Callers that do want the group —
// ensureAutoHeadRoutesLocked, which copies a route in place — assign it back.
//
// The omission is load-bearing for a mount placeholder, whose target app lives
// in group.app: carrying it over would let a clone of the placeholder expand
// the mounted app's handlers verbatim, which for a domain mount means serving
// them on every host. domainRouter.cloneRoutesForDomain expands the mount
// instead, so no placeholder is ever cloned.
func (app *App) copyRoute(route *Route) *Route {
	copied := new(Route)
	app.copyRouteInto(copied, route)
	return copied
}

// copyRouteInto copies route into dst; Handlers, Params and annotations are shared. The handler slices are
// clipped, so a handler insertRoute merges into one copy is never written to an array another one uses.
func (*App) copyRouteInto(dst, route *Route) {
	*dst = *route
	dst.Handlers = slices.Clip(route.Handlers)
	dst.docHandlers = slices.Clip(route.docHandlers)
	dst.group = nil
}

// copyRouteBase is copyRoute without what was attached to the route after it was registered: its annotations
// and the handlers it documents.
func (app *App) copyRouteBase(route *Route) *Route {
	copied := new(Route)
	app.copyRouteInto(copied, route)
	copied.docHandlers = nil
	copied.annotations = nil
	return copied
}
