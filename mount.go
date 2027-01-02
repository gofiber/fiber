// ⚡️ Fiber is an Express inspired web framework written in Go with ☕️
// 🤖 GitHub Repository: https://github.com/gofiber/fiber
// 📌 API Documentation: https://docs.gofiber.io

package fiber

import (
	"iter"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/gofiber/utils/v2"
)

// Put fields related to mounting.
type mountFields struct {
	// App mounted last at each path, and nil at "" for this app
	appList map[string]*mountedApp
	// Apps mounted on this one itself, also those whose path in appList went to another one
	ownApps []*App
	// App this one was last mounted on, directly or inside another app
	mountedOn *App
	// This app as mountedOn has it, inside the apps between the two
	mountedAs *mountedApp
	// Prefix of app if it was mounted, as seen from mountedOn
	mountPath string
	// Apps mounted through a domain router. They are kept out of appList
	// because that map is keyed by path alone: two apps mounted at the same
	// path for different hosts would displace each other, and a lookup would
	// answer for hosts the domain pattern rejects.
	domainAppList []domainMountedApp
	// HEAD routes created for mounted apps while expanding mounts, whose hooks fire after the lock is released.
	createdTwins []subAppTwins
	// regex() matchers parsed while expanding mounts, whose RegexHandler runs after the lock is released
	deferredConstraints []*deferredConstraint
	// Routes that arrived from a mount which registers no automatic HEAD
	// routes, kept by route because a path can belong to a mount and to this
	// app at once
	noAutoHeadRoutes map[*Route]struct{}
	// Mounted app each cloned route came from, so the request that ran one
	// resolves its config directly instead of inferring an owner from the host
	// and the path
	routeOwners map[*Route]*mountedApp
	// Constraints each cloned route was parsed with, which are the ones of the
	// apps its path was composed by. Two sibling mounts can name one constraint
	// differently, and a route is only ever bound by the one its own app has.
	routeConstraints map[*Route][]CustomConstraint
	// Ordered keys of apps (sorted by key length for Render)
	appListKeys []string
	// guards the generation of appListKeys by the first Render of an app that no
	// start has collected the sub-apps of, which generates them otherwise
	appListKeysOnce sync.Once
	// expanding lets one start at a time put the routes of the mounted apps into
	// this app's stack, so a start that reaches this app while another expands it
	// waits and then finds it expanded. It does not make it safe to start two apps
	// that share this one at the same time: their starts still read and write the
	// stacks of the apps they share.
	expanding sync.Mutex
	// mounts counts the mount routes registered on this app. A start takes in the
	// mounts registered since the last one: collected and expanded are the counts
	// its two steps last ran for, so a mount makes both of them due again
	mounts atomic.Uint32
	// collected is the count the sub-apps were last collected for (collectSubApps);
	// guarded by the app's mutex
	collected uint32
	// expanded is the count the routes of the mounted apps were last put into the
	// stack for (expandMounts); guarded by expanding
	expanded uint32
	// Whether this app's routes only answer for the hostnames the mount they
	// came from matches, which is true of the wrapper a domain mount builds
	hostScopedRoutes bool
}

// mountedApp is an app mounted on another one, or inside one of its mounts.
type mountedApp struct {
	app   *App
	outer *mountedApp // the mounted app this one is inside, if any
	path  string
	id    uint64 // of the registration that mounted it, set for the owners of routes
}

// isSameMount reports whether m and other were mounted by the same registrations, as the owners of the copies that one
// mount has under several methods.
func (m *mountedApp) isSameMount(other *mountedApp) bool {
	for m != nil && other != nil && m.id == other.id {
		m, other = m.outer, other.outer
	}
	return m == nil && other == nil
}

// in returns m, a mount of the app of outer, as a mount of the app that has outer. It is outer itself when m is nil.
func (m *mountedApp) in(outer *mountedApp) *mountedApp {
	if m == nil {
		return outer
	}
	return &mountedApp{app: m.app, outer: m.outer.in(outer), path: getGroupPath(outer.path, m.path), id: m.id}
}

// plain returns m, or the first app around it that no domain mount leads to: domainMountOwner looks after the others.
func (m *mountedApp) plain() *mountedApp {
	for around := m; around != nil; around = around.outer {
		if around.app.mountFields.hostScopedRoutes {
			m = around.outer
		}
	}
	return m
}

// domainMountedApp is a sub-app mounted through a domain router. Its config —
// the ErrorHandler and the view engine — applies only to requests whose
// hostname matches every domain pattern the app was mounted behind.
type domainMountedApp struct {
	app *App
	// parser matches path when it carries parameters, and is nil otherwise: a
	// mount can be registered at "/:tenant" the same way a route can
	parser *routeParser
	// path is the full mount path, normalized by the app it is mounted on
	path string
	// pattern is the full mount path as written. path is a comparison key and
	// reads differently as a pattern, so this is what gets parsed and composed.
	pattern string
	// matchers are the patterns of the domain routers this app was mounted
	// behind, outermost last. A request has to satisfy all of them.
	matchers []domainMatcher
	// ancestors are the apps this one is mounted inside, outermost first. They
	// are what its configuration is inherited from: a mount that merely covers
	// the same path encloses nothing.
	ancestors []*App
	// declared are the constraints of the apps whose mount prefixes the path is
	// composed of, which is where a constraint named in one of them is defined
	declared []CustomConstraint
}

type mountedRoute struct {
	clone        *Route
	owner        *mountedApp
	constraints  []CustomConstraint
	skipAutoHead bool
}

// newDomainMount records a mount of mounted at path, normalized and parsed
// with the routing rules of the app it is being mounted on, so the lookups
// recognize it the same way the router recognizes its routes. The caller holds
// app's lock, so regexHandler defers app's RegexHandler (deferringRegexHandler).
func (app *App) newDomainMount(mounted *App, path string, matchers []domainMatcher, ancestors []*App, declared []CustomConstraint, regexHandler any) domainMountedApp {
	raw, pretty, clean := normalizeRoutePattern(path, &app.config, true)

	mount := domainMountedApp{
		app:       mounted,
		path:      clean,
		pattern:   raw,
		matchers:  matchers,
		ancestors: ancestors,
		declared:  declared,
	}

	// A mount prefix is written in the terms of the app it was registered on,
	// and may name a constraint only that app knows. Those win where both
	// define a name, as they do when a mount's routes are re-parsed.
	constraints := mergeCustomConstraints(slices.Clone(declared), app.customConstraints)

	if parser := parseRouteLayout(pretty); len(parser.params) > 0 {
		// As in register: the constraints come from the pattern as written.
		rawParser := parseRoute(raw, regexHandler, constraints...)
		parser.adoptConstraints(&rawParser)
		parser.markTail()
		mount.parser = &parser
	}

	return mount
}

// covers reports whether this mount covers a request, matched as a pattern when
// the mount path carries parameters; as for a route, constraints see path.
func (m *domainMountedApp) covers(detectionPath, path string) bool {
	if m.parser != nil {
		var params [maxParams]string

		return m.parser.getMatch(detectionPath, path, &params, pathSlashes{}, true)
	}

	return strings.HasPrefix(utils.AddTrailingSlashString(detectionPath), utils.AddTrailingSlashString(m.path))
}

// matchesHost reports whether hostname satisfies every domain pattern the app
// was mounted behind.
func (m *domainMountedApp) matchesHost(hostname string) bool {
	for i := range m.matchers {
		if matched, _ := m.matchers[i].match(hostname); !matched {
			return false
		}
	}

	return true
}

// equals reports whether two records describe the same mount: the same app,
// at the same path, behind the same domain patterns.
func (m *domainMountedApp) equals(other *domainMountedApp) bool {
	if m.app != other.app || m.path != other.path || len(m.matchers) != len(other.matchers) {
		return false
	}

	for i := range m.matchers {
		// parts carries the pattern the rest of the matcher is derived from.
		if !slices.Equal(m.matchers[i].parts, other.matchers[i].parts) {
			return false
		}
	}

	return true
}

// depth counts the path segments a mount path covers, so the deepest mount
// covering a request can be picked. The root mount covers none of its own,
// which leaves any named mount more specific than it.
func mountDepth(path string) int {
	if path == "" || path == "/" {
		return 0
	}

	return strings.Count(path, "/")
}

// depth counts the path segments this mount covers.
func (m *domainMountedApp) depth() int {
	return mountDepth(m.path)
}

// mountLists guards the appList and domainAppList of every app against the other apps that read them when they take in
// its mounts. An app writes its own under its mutex as well, and no app is locked while mountLists is held: two apps
// mounted in each other would wait for each other instead of panicking.
var mountLists sync.Mutex

// Create empty mountFields instance
func newMountFields() *mountFields {
	return &mountFields{
		appList:     map[string]*mountedApp{"": nil},
		appListKeys: make([]string, 0),
	}
}

// mountPrefix returns the path of a mount with its leading slash and without trailing ones. The router adds the slash
// to the routes as well, and mountDepth counts it.
func mountPrefix(path string) string {
	return getGroupPath("/", utils.TrimRight(path, '/'))
}

// Mount attaches another app instance as a sub-router along a routing path.
// It's very useful to split up a large API as many independent routers and
// compose them as a single service using Mount. The fiber's error handler and
// any of the fiber's sub apps are added to the application's error handlers
// to be invoked on errors that happen within the prefix route.
func (app *App) mount(prefix string, subApp *App) Router {
	if subApp == app {
		panic("fiber: an app cannot be mounted onto itself")
	}

	prefix = mountPrefix(prefix)

	app.listMounts(prefix, subApp)

	// register mounted group
	mountGroup := newGroup(subApp, prefix, nil)
	app.register([]string{methodUse}, prefix, mountGroup)

	// Execute onMount hooks
	if err := subApp.hooks.executeOnMountHooks(app); err != nil {
		panic(err)
	}

	return app
}

// Mount attaches another app instance as a sub-router along a routing path.
// It's very useful to split up a large API as many independent routers and
// compose them as a single service using Mount.
func (grp *Group) mount(prefix string, subApp *App) Router {
	if subApp == grp.app {
		panic("fiber: an app cannot be mounted onto itself")
	}
	groupPath := mountPrefix(getGroupPath(grp.Prefix, prefix))

	grp.app.listMounts(groupPath, subApp)

	// register mounted group
	mountGroup := newGroup(subApp, groupPath, nil)
	grp.cursor.Store(grp.app.register([]string{methodUse}, groupPath, mountGroup))

	// Execute onMount hooks
	if err := subApp.hooks.executeOnMountHooks(grp.app); err != nil {
		panic(err)
	}

	return grp
}

// listMounts puts subApp, mounted at prefix, and the apps mounted on it on appList, in place of the apps at their paths.
func (app *App) listMounts(prefix string, subApp *App) {
	app.mutex.Lock()
	defer app.mutex.Unlock()
	mountLists.Lock()
	defer mountLists.Unlock()

	app.mountFields.ownApps = append(app.mountFields.ownApps, subApp)
	outer := &mountedApp{app: subApp, path: prefix}
	// Sorted, as an app at the root of subApp has its path when prefix is "/": the inner one is listed, inside subApp.
	for _, path := range slices.Sorted(maps.Keys(subApp.mountFields.appList)) {
		mount := subApp.mountFields.appList[path].in(outer)
		mount.app.mountFields.mountPath = mount.path
		mount.app.mountFields.mountedOn = app
		mount.app.mountFields.mountedAs = mount
		app.mountFields.appList[mount.path] = mount
	}
}

// mountsFor yields the apps whose settings count for a handler of route, with their paths, the longest first: the app of
// the handler, those around it, and at every other path the app mounted last, which is all there is without a route. An
// app at the root of the one at "/api" is listed at "/api/", which is the same path.
func (app *App) mountsFor(route *Route) iter.Seq2[string, *App] {
	return func(yield func(string, *App) bool) {
		owner := app.mountFields.routeOwners[route].plain()
		var last *mountedApp // of owner and those around it that was yielded
		for _, prefix := range slices.Backward(app.mountFields.appListKeys) {
			path := utils.TrimRight(prefix, '/')
			for ; owner != nil && len(owner.path) >= len(path); last, owner = owner, owner.outer {
				if !yield(owner.path, owner.app) {
					return
				}
			}
			if last != nil && utils.TrimRight(last.path, '/') == path {
				continue
			}
			for mount := app.mountFields.appList[prefix]; mount != nil; mount = mount.outer {
				if mount.path == prefix && !yield(prefix, mount.app) {
					return
				}
			}
		}
		yield("", app)
	}
}

// domainOwner is the domain-mounted app a request belongs to, and how deep the
// mount it was reached through is.
type domainOwner struct {
	app *App
	// ancestors are the apps the owner is mounted inside, outermost first, and
	// are what it inherits configuration from.
	ancestors []*App
	// depth is how many path segments the mount covers, which ranks the owner
	// against the plain mounts covering the same request.
	depth int
	// exact marks an owner taken from the route that ran rather than inferred
	// from the host and the path
	exact bool
}

// outranks reports whether this owner should answer for the request instead of
// a plain mount whose path is plainDepth segments deep.
//
// An owner taken from the route that ran always does: that route was served by
// it, and a plain mount is only ever ranked by depth because path is all there
// is to go on. An inferred one wins a tie, having matched the host as well, and
// gives way to a deeper plain mount as a mounted app gives way to one below it.
func (o domainOwner) outranks(plainDepth int) bool {
	return o.app != nil && (o.exact || plainDepth <= o.depth)
}

// supersedes reports whether this owner replaces a plain mount rather than
// inheriting from it. One at or below the owner's own depth did not serve the
// request; only the apps the owner is mounted inside enclose it, and those it
// inherits from however deep they are.
func (o domainOwner) supersedes(plainDepth int, plain *App) bool {
	return o.app != nil && plainDepth >= o.depth && !slices.Contains(o.ancestors, plain)
}

// domainOwner returns m as the owner of the request its handler serves, or none when no domain mount leads to m.
func (m *mountedApp) domainOwner() domainOwner {
	if m.plain() == m {
		return domainOwner{}
	}
	owner := domainOwner{app: m.app, depth: mountDepth(m.path), exact: true}
	for around := m.outer; around != nil; around = around.outer {
		owner.ancestors = slices.Insert(owner.ancestors, 0, around.app)
	}
	return owner
}

// appHasErrorHandler is the setting a request inherits from the domain mounts
// it was reached through.
func appHasErrorHandler(app *App) bool { return app.configured.ErrorHandler != nil }

// hasCustomErrorHandler reports whether the app or one mounted on it configures an ErrorHandler.
// It reads the mounts ErrorHandler resolves from, appListKeys rather than a range over the map.
func (app *App) hasCustomErrorHandler() bool {
	if appHasErrorHandler(app) {
		return true
	}
	for _, prefix := range app.mountFields.appListKeys {
		for mount := app.mountFields.appList[prefix]; mount != nil; mount = mount.outer {
			if appHasErrorHandler(mount.app) {
				return true
			}
		}
	}
	for i := range app.mountFields.domainAppList {
		mount := &app.mountFields.domainAppList[i]
		if appHasErrorHandler(mount.app) || slices.ContainsFunc(mount.ancestors, appHasErrorHandler) {
			return true
		}
	}
	return false
}

// domainMountRender resolves what a domain mount contributes to a render: the
// nearest app configuring a view engine, and the layout of the nearest app at
// or below that one which configures a layout.
//
// The layout search stops where rendering does. An app with an engine of its
// own renders through it and takes no layout from further out, exactly as the
// scan over the ordinary mounts stops at the first engine it covers; only when
// nothing below configures an engine does the layout travel outward with the
// search for one.
func domainMountRender(owner domainOwner) (*App, string) { //nolint:gocritic // unnamedResult: named returns conflict with nonamedreturns linter
	if owner.app == nil {
		return nil, ""
	}

	layout := owner.app.config.ViewsLayout
	if !isNilViews(owner.app.config.Views) {
		return owner.app, layout
	}

	for _, ancestor := range slices.Backward(owner.ancestors) {
		if layout == "" {
			layout = ancestor.config.ViewsLayout
		}

		if !isNilViews(ancestor.config.Views) {
			return ancestor, layout
		}
	}

	return nil, layout
}

// domainMountConfig returns the app a setting is taken from: the owner when it
// configures one, and otherwise the deepest domain mount enclosing it that
// does — the inheritance an ordinarily nested mount gets from the app it sits
// in. Mounts at the owner's own depth are siblings that did not serve the
// request, and configure nothing on its behalf.
//
// There has to be an owner: nothing outranks a plain mount without one, so a
// caller reaches this having established it.
func domainMountConfig(owner domainOwner, want func(*App) bool) *App {
	if want(owner.app) {
		return owner.app
	}

	// Innermost first, so the nearest app configuring the setting answers. Only
	// the apps the owner is mounted inside are consulted: a mount that reaches
	// the same paths on the same hosts is a sibling, and configures nothing on
	// the owner's behalf.
	for _, ancestor := range slices.Backward(owner.ancestors) {
		if want(ancestor) {
			return ancestor
		}
	}

	return nil
}

// domainMountOwner returns the domain mount that owns this request: the app the
// route that ran was mounted from, or — for an error raised before any of them
// matched — the deepest mount covering the path whose patterns match the host,
// and among equally deep ones the first registered, matching the order their
// routes are matched in.
func (app *App) domainMountOwner(c Ctx) domainOwner {
	// The app the route that ran was mounted from, if it was mounted at all and
	// served the request: a domain-wrapped handler that declined the host left
	// the route it belongs to as the one that ran, and that app served nothing.
	route := c.Route()
	routeApp := app.routeOwner(route)
	if routeApp != nil && !route.servesHost(c) {
		routeApp = nil
	}

	var owner, byRoute domainOwner

	detectionPath, path := c.getDetectionPath(), c.getPath()

	for i := range app.mountFields.domainAppList {
		mount := &app.mountFields.domainAppList[i]
		if !mount.covers(detectionPath, path) || !mount.matchesHost(c.Hostname()) {
			continue
		}

		depth := mount.depth()

		// Two sub-apps mounted at one path behind overlapping patterns both
		// cover the request and both match the host. Only one of them ran.
		if mount.app == routeApp && (byRoute.app == nil || depth > byRoute.depth) {
			byRoute = domainOwner{app: mount.app, ancestors: mount.ancestors, depth: depth, exact: true}
		}

		if owner.app == nil || depth > owner.depth {
			owner.app, owner.depth, owner.ancestors = mount.app, depth, mount.ancestors
		}
	}

	if byRoute.app != nil {
		return byRoute
	}

	// A route that names an app none of these mounts describe was served by an
	// ordinary mount, and this request is not a domain mount's to answer for,
	// unless its app was left out as another one took the path of an app around
	// it. Only one that no mounted route served (a 404, an error raised above
	// them, or one the routes of another host's mount declined) is left to the
	// mount covering its path.
	if routeApp != nil {
		return app.mountFields.routeOwners[c.runningRoute()].domainOwner()
	}

	return owner
}

// mountedApps returns this app and every app mounted below it, plain or on a
// domain, for the operations that touch each mounted app's config.
//
// It walks the mount metadata itself rather than reading the flattened lists,
// which are only complete once the app has been through its startup process.
func (app *App) mountedApps() []*App {
	apps := []*App{app}

	for i := 0; i < len(apps); i++ {
		for _, mounted := range apps[i].mountedAppsSnapshot() {
			if !slices.Contains(apps, mounted) {
				apps = append(apps, mounted)
			}
		}
	}

	return apps
}

// appsInnermostFirst returns this app and every app mounted below it, each one behind the apps that are mounted on it.
func (app *App) appsInnermostFirst() []*App {
	var apps []*App
	seen := make(map[*App]bool)
	var visit func(*App)
	visit = func(a *App) {
		if seen[a] {
			return
		}
		seen[a] = true
		for _, mounted := range slices.Backward(a.mountedAppsSnapshot()) {
			visit(mounted)
		}
		apps = append(apps, a)
	}
	visit(app)
	return apps
}

// mountedAppRef is an app reachable from another one: the path it is reachable
// at, and the domain patterns a request has to satisfy to get there.
type mountedAppRef struct {
	app       *App
	path      string
	matchers  []domainMatcher
	ancestors []*App
	declared  []CustomConstraint
}

// mountTree returns this app and every app mounted below it, plain or on a
// domain, with the paths and the domain patterns composed along the way.
//
// It walks the mount metadata of each app in turn rather than reading the
// flattened list of one: that list is filled in when an app is mounted, so an
// app mounted on a descendant afterwards is missing from it until startup
// repairs it — and a domain mount records its apps when it is registered.
func (app *App) mountTree() []mountedAppRef {
	walk := mountWalk{seen: make(map[mountWalkKey]int)}
	walk.add(app, "", nil, nil, nil)

	return walk.refs
}

// mountWalk carries the state of one walk over an app's mounts.
type mountWalk struct {
	// seen holds the longest chain each app has already been reached at, per
	// path. An app list holds the descendants of the apps it lists, so a
	// descendant is reachable through every combination of the lists leading to
	// it — walking one again pays for itself only when the chain is longer than
	// one it was reached with before, since only the longest is kept.
	seen map[mountWalkKey]int
	refs []mountedAppRef
}

// mountWalkKey identifies an app at the path it was reached at, behind the
// patterns it was reached through: the same app can be mounted at one path for
// two hostnames, and each of those is a mount of its own.
type mountWalkKey struct {
	app      *App
	path     string
	matchers string
}

// matchersKey identifies a set of domain patterns. Labels carry neither
// separator, so the parts of one pattern and the patterns of one mount cannot
// run together.
func matchersKey(matchers []domainMatcher) string {
	patterns := make([]string, len(matchers))
	for i := range matchers {
		patterns[i] = strings.Join(matchers[i].parts, ".")
	}

	return strings.Join(patterns, "\n")
}

// add records this app and its descendants, reached at prefix
// behind matchers. chain holds the apps above this one so a mount cycle
// terminates; it is a slice because it is only ever a few entries deep, and an
// app mounted on two branches is still reached through both.
func (w *mountWalk) add(app *App, prefix string, matchers []domainMatcher, declared []CustomConstraint, chain []*App) {
	if slices.Contains(chain, app) {
		return
	}

	key := mountWalkKey{app: app, path: prefix, matchers: matchersKey(matchers)}
	if reached, ok := w.seen[key]; ok && reached >= len(chain) {
		return
	}
	w.seen[key] = len(chain)

	w.refs = append(w.refs, mountedAppRef{
		app:       app,
		path:      prefix,
		matchers:  matchers,
		ancestors: slices.Clone(chain),
		declared:  declared,
	})
	chain = append(chain, app)

	// The prefixes below are written in this app's terms, so a constraint only
	// it knows travels with them. Its own win where a name is defined twice,
	// the way a mounted app's do when its routes are re-parsed.
	declared = mergeCustomConstraints(slices.Clone(app.customConstraints), declared)

	// Patterns compose innermost first, the order a mount records them in: a
	// request has to satisfy every one of them.
	for _, mount := range app.domainMountsSnapshot() {
		w.add(
			mount.app,
			getGroupPath(prefix, mount.pattern),
			append(slices.Clone(mount.matchers), matchers...),
			declared,
			chain,
		)
	}

	for mountPrefix, mounted := range app.plainMountsSnapshot() {
		if mounted == nil {
			continue
		}

		w.add(mounted.app, getGroupPath(prefix, mountPrefix), matchers, declared, chain)
	}
}

// mountedAppsSnapshot returns the apps mounted directly on this one, plain or
// on a domain.
func (app *App) mountedAppsSnapshot() []*App {
	if app.mountFields == nil {
		return nil
	}

	app.mutex.Lock()
	mounted := slices.Clone(app.mountFields.ownApps)
	app.mutex.Unlock()

	domain := app.domainMountsSnapshot()
	for i := range domain {
		mounted = append(mounted, domain[i].app)
	}

	return mounted
}

// plainMountsSnapshot copies this app's list of ordinarily mounted apps, read
// under its own lock: App.mount writes it under that lock, and a read left
// unguarded would race a concurrent mount. Only this app is locked, and only
// for the copy, so a caller may hold no other app's lock — mounting an app on
// itself would otherwise take one lock twice.
func (app *App) plainMountsSnapshot() map[string]*mountedApp {
	if app.mountFields == nil {
		return nil
	}

	app.mutex.Lock()
	defer app.mutex.Unlock()

	return maps.Clone(app.mountFields.appList)
}

// domainMountsSnapshot copies this app's domain mount records, under the same
// lock and with the same restriction as plainMountsSnapshot.
func (app *App) domainMountsSnapshot() []domainMountedApp {
	if app.mountFields == nil {
		return nil
	}

	app.mutex.Lock()
	defer app.mutex.Unlock()

	return slices.Clone(app.mountFields.domainAppList)
}

// mountCoversPath reports whether a mount registered at mountPath covers a
// request the router matched by detectionPath.
//
// Only the mount path is a pattern and goes through this app's routing rules:
// an app list is keyed by the path the caller spelled, so on a case-insensitive
// app a mount registered as "/API" has to cover a request for "/api/x" the same
// way its routes do. A backslash in detectionPath is a byte, not an escape. A
// parametric mount path covers nothing here: the app list keeps no parsed form
// of its keys.
func (app *App) mountCoversPath(mountPath, detectionPath string) bool {
	if mountPath == "" || findNextParamPosition(mountPath) != -1 {
		return false
	}

	return strings.HasPrefix(
		utils.AddTrailingSlashString(detectionPath),
		utils.AddTrailingSlashString(app.normalizePath(mountPath)),
	)
}

// markSkipAutoHead records that a route must not be given an automatic HEAD
// companion. Provenance is kept by route rather than by path: once a mount is
// expanded, its routes sit in this app's stack next to the app's own, and a
// path can belong to both.
func (app *App) markSkipAutoHead(route *Route) {
	if app.mountFields.noAutoHeadRoutes == nil {
		app.mountFields.noAutoHeadRoutes = make(map[*Route]struct{})
	}

	app.mountFields.noAutoHeadRoutes[route] = struct{}{}
}

// skipsAutoHeadFor reports whether route came from a mount that registers no
// automatic HEAD routes of its own.
func (app *App) skipsAutoHeadFor(route *Route) bool {
	_, ok := app.mountFields.noAutoHeadRoutes[route]

	return ok
}

// markRouteOwner records that route was cloned out of owner, the app it was
// mounted from. Ownership is kept by route for the same reason the automatic
// HEAD provenance is: host and path do not identify the app on their own, since
// two sub-apps can be mounted at one path behind patterns that both match.
//
// Ordinary mounts are recorded as well as domain ones. A sub-app that has
// already expanded its own mounts carries its children's routes in its stack,
// and the domain mount that clones them next would otherwise take them all for
// its own.
func (app *App) markRouteOwner(route *Route, owner *mountedApp) {
	if app.mountFields.routeOwners == nil {
		app.mountFields.routeOwners = make(map[*Route]*mountedApp)
	}

	app.mountFields.routeOwners[route] = owner
}

// markRouteConstraints records the constraints route was parsed with, so the
// next app to re-parse it uses those rather than a registry merged from every
// app it happens to have mounted.
func (app *App) markRouteConstraints(route *Route, constraints []CustomConstraint) {
	if len(constraints) == 0 {
		return
	}

	if app.mountFields.routeConstraints == nil {
		app.mountFields.routeConstraints = make(map[*Route][]CustomConstraint)
	}

	app.mountFields.routeConstraints[route] = constraints
}

// routeConstraintsFor returns the constraints route was parsed with, falling
// back to those of the app holding it — which is where its own routes get
// theirs from.
func (app *App) routeConstraintsFor(route *Route) []CustomConstraint {
	if recorded, ok := app.mountFields.routeConstraints[route]; ok {
		return recorded
	}

	return app.customConstraints
}

// routeOwner returns the mounted app route was cloned out of, or nil when the
// route did not come from a mount.
func (app *App) routeOwner(route *Route) *App {
	if owner := app.mountFields.routeOwners[route]; owner != nil {
		return owner.app
	}

	return nil
}

// appendDomainMounts re-registers the domain mounts of a mounted app on the app
// above it, moving their paths under prefix. Their domain patterns travel with
// them: the host still has to match for their config to apply.
func (app *App) appendDomainMounts(dst, mounts []domainMountedApp, prefix string, owner *App) []domainMountedApp {
	for i := range mounts {
		mount := &mounts[i]

		// The app they were registered on encloses them from here: their own
		// ancestors are the apps between it and them, and it is the outermost.
		ancestors := append([]*App{owner}, mount.ancestors...)

		// collectSubApps runs under app's lock: the RegexHandler calls wait for the startup to release it.
		deferring := &deferringRegexHandler{handler: app.config.RegexHandler, pending: &app.mountFields.deferredConstraints}
		moved := app.newDomainMount(mount.app, getGroupPath(prefix, mount.pattern), mount.matchers, ancestors, mount.declared, deferring)
		dst = addDomainMount(dst, &moved)
	}

	return dst
}

// addDomainMount appends a domain mount unless the same one is already
// recorded. An app list holds the descendants of the apps it lists, so the
// startup walk reaches the same mount once per path that leads to it.
func addDomainMount(dst []domainMountedApp, mount *domainMountedApp) []domainMountedApp {
	for i := range dst {
		if !dst[i].equals(mount) {
			continue
		}

		// An app list holds the descendants of the apps it lists, so a mount is
		// reached both through the app it was registered on and as an entry of
		// the app above that one. Only the first walk passes through its real
		// parent; the other arrives with a prefix of that chain, and with the
		// constraints of the apps it skipped missing from its path — and which
		// one is seen first is up to map iteration order. The complete record
		// replaces the partial one whichever way round they arrive.
		if len(mount.ancestors) > len(dst[i].ancestors) {
			dst[i] = *mount
		}

		return dst
	}

	return append(dst, *mount)
}

// MountPath returns the route pattern where the current app instance was mounted as a sub-application.
func (app *App) MountPath() string {
	return app.mountFields.mountPath
}

// servedBy returns the app that serves the routes of app, the outermost one it is mounted in, and the path it serves
// them under: app itself and "" when it is not mounted. That path can be longer than mountPath, which lacks the prefix
// of an app that was mounted before this one was mounted on it.
func (app *App) servedBy() (server *App, path string) { //nolint:nonamedreturns // gocritic unnamedResult requires naming the pair for clarity
	server = app
	for chain := []*App{app}; ; chain = append(chain, server) {
		server.mutex.Lock()
		mountPath, mountedOn := server.mountFields.mountPath, server.mountFields.mountedOn
		server.mutex.Unlock()

		// Joined up to the app that is not mounted, whose "" gives a path written without its leading slash one.
		path = getGroupPath(mountPath, path)
		// A mount cycle, which panics once an app of it starts, leads back to an app of the chain.
		if mountedOn == nil || slices.Contains(chain, mountedOn) {
			return server, path
		}
		server = mountedOn
	}
}

// servedConstraints is what the routes of an app are parsed with where they are served, under the path of servedBy.
type servedConstraints struct {
	regexHandler any                // of the app mounted directly on the outermost one
	prefix       [][]*Constraint    // of each parameter of the path, as the app that wrote it resolves them
	customs      []CustomConstraint // of every app of the path, the innermost first, for names left unresolved
}

// servedConstraints calls user code, the Name and Analyze of custom constraints: the caller holds no lock.
func (app *App) servedConstraints() servedConstraints {
	served := servedConstraints{regexHandler: app.config.RegexHandler, customs: slices.Clip(app.lockedCustomConstraints())}
	for chain := []*App{app}; ; chain = append(chain, app) {
		app.mutex.Lock()
		mount, server := app.mountFields.mountedAs, app.mountFields.mountedOn
		app.mutex.Unlock()

		// As in servedBy, a mount cycle leads back to an app of the chain.
		if mount == nil || slices.Contains(chain, server) {
			return served
		}
		for ; mount != nil; mount = mount.outer {
			writer, outerPath := server, ""
			if mount.outer != nil {
				writer, outerPath = mount.outer.app, mount.outer.path
			}
			customs := writer.lockedCustomConstraints()
			prefix := parseRoute(strings.TrimPrefix(mount.path, outerPath), &deferringRegexHandler{handler: mount.app.config.RegexHandler}, customs...)
			served.prefix = append(prefix.paramConstraints(), served.prefix...)
			served.customs = mergeCustomConstraints(served.customs, customs)
			served.regexHandler = mount.app.config.RegexHandler
		}
		app = server
	}
}

func (app *App) lockedCustomConstraints() []CustomConstraint {
	app.mutex.Lock()
	defer app.mutex.Unlock()
	return app.customConstraints
}

// hasMountedApps Checks if there are any mounted apps in the current application.
func (app *App) hasMountedApps() bool {
	return len(app.mountFields.appList) > 1 || len(app.mountFields.domainAppList) > 0
}

// mountStartupProcess Handles the startup process of mounted apps by appending sub-app routes, generating app list keys, and processing sub-app routes.
func (app *App) mountStartupProcess() {
	if app.hasMountedApps() {
		app.collectSubApps()
		// adds the routes of the sub-apps to the current application.
		app.expandMounts([]*App{app})
	}
}

// expandMounts puts the routes of the apps mounted on app into its stack, in the place
// of their mounts, for the mounts registered since it last did.
//
// It used to do so once per app. A mount registered on an app that had been started, by
// itself or by an app it was mounted on, then stayed in the stack as it was: its routes
// were never served, and the next app to mount this one copied the mount without the app
// it stands for (copyRoute leaves the group behind) and failed on it with a nil pointer
// dereference when it started.
func (app *App) expandMounts(chain []*App) {
	fields := app.mountFields
	fields.expanding.Lock()
	defer fields.expanding.Unlock()

	// Noted once the routes are in: a start that failed halfway is finished by the next
	// one, and a mount registered meanwhile is one for the next one too.
	if registered := fields.mounts.Load(); registered != fields.expanded {
		app.processSubAppsRoutes(chain)
		fields.expanded = registered
	}
}

// collectSubApps gathers the sub-apps mounted at any depth into appList, and sorts its
// keys, for the mounts registered since it last did: an app that was started, or that
// rendered a view, still takes in the error handlers and the views of what is mounted
// on it afterwards. The caller holds app.mutex.
func (app *App) collectSubApps() {
	if !app.hasMountedApps() {
		return
	}
	registered := app.mountFields.mounts.Load()
	if registered == app.mountFields.collected {
		return
	}

	app.collectSubAppLists()
	// The keys are generated here from now on, not by the first Render, which only
	// generates them for an app nothing was mounted on.
	app.mountFields.appListKeysOnce.Do(func() {})
	app.generateAppListKeys()
	app.mountFields.collected = registered
}

func (app *App) collectSubAppLists() {
	mountLists.Lock()
	defer mountLists.Unlock()
	app.appendSubAppLists(app.mountFields.appList, "", []*App{app})
}

// generateAppListKeys generates app list keys for Render, should work after appendSubAppLists
func (app *App) generateAppListKeys() {
	keys := make([]string, 0, len(app.mountFields.appList))
	for key := range app.mountFields.appList {
		keys = append(keys, key)
	}

	sort.Slice(keys, func(i, j int) bool { return len(keys[i]) < len(keys[j]) })
	app.mountFields.appListKeys = keys
}

const mountCyclePanic = "fiber: an app cannot be mounted inside an app it mounts"

// appendSubAppLists supports nested for sub apps. chain holds the apps whose lists led
// here: one listed again is mounted inside itself, and its routes could never be expanded.
func (app *App) appendSubAppLists(appList map[string]*mountedApp, parentPrefix string, chain []*App) {
	for prefix, mount := range appList {
		// skip real app
		if prefix == "" {
			continue
		}
		subApp := mount.app
		if slices.Contains(chain, subApp) {
			panic(mountCyclePanic)
		}

		if parentPrefix != "" {
			prefix = getGroupPath(parentPrefix, prefix)
		}

		if _, ok := app.mountFields.appList[prefix]; !ok {
			app.mountFields.appList[prefix] = &mountedApp{app: subApp, path: prefix}
		}

		// Domain mounts are kept out of appList, so collect them here instead.
		// Doing it at startup rather than when the sub-app was mounted also
		// picks up the ones registered in between.
		app.mountFields.domainAppList = app.appendDomainMounts(app.mountFields.domainAppList, subApp.mountFields.domainAppList, prefix, subApp)

		// The first element of appList is always the app itself. If there are no other sub apps, we should skip appending nested apps.
		if subApp.hasMountedApps() {
			app.appendSubAppLists(subApp.mountFields.appList, prefix, append(slices.Clip(chain), subApp))
		}
	}
}

// expandMountsOfMounted expands the mounts of a mounted app, for the mounts registered since it last
// did, under its lock, taken before expandMounts' as in the app's own startup, so a parent expanding it
// cannot deadlock against it starting by itself. It returns the automatic HEAD routes the expansion
// created, whose hooks the caller fires unlocked.
func (app *App) expandMountsOfMounted(chain []*App) ([]subAppTwins, []*deferredConstraint) {
	app.mutex.Lock()
	defer app.mutex.Unlock()
	app.expandMounts(chain)
	return app.takeCreatedTwinsLocked(), app.takeDeferredConstraintsLocked()
}

// takeDeferredConstraintsLocked hands over the regex() matchers parsed while expanding mounts, to be compiled unlocked.
func (app *App) takeDeferredConstraintsLocked() []*deferredConstraint {
	pending := app.mountFields.deferredConstraints
	app.mountFields.deferredConstraints = nil
	return pending
}

// takeCreatedTwinsLocked hands over the HEAD routes created for mounted apps while expanding mounts.
func (app *App) takeCreatedTwinsLocked() []subAppTwins {
	twins := app.mountFields.createdTwins
	app.mountFields.createdTwins = nil
	return twins
}

// mountedRoutesOf snapshots, under the sub-app's lock, the routes of method the sub-app of mount brings to app.
// The lock is released even if cloning a route panics.
func (app *App) mountedRoutesOf(mount *mountedApp, method string) []mountedRoute {
	subApp := mount.app
	subApp.mutex.Lock()
	defer subApp.mutex.Unlock()

	subAppRoutes := subApp.routesForMethod(method)
	// A sub-app that registers no automatic HEAD routes of its own
	// must not be given them here either: its middleware is
	// registered for the methods it serves, and a HEAD route
	// synthesized from the GET one would run without it. An app that
	// turned them off takes none from the apps mounted into it either:
	// a guard it registered with Get has no HEAD companion to run in front.
	skipsAutoHead := app.config.DisableHeadAutoRegister ||
		subApp.config.DisableHeadAutoRegister || subApp.methodInt(MethodHead) < 0
	sources := make([]mountedRoute, 0, len(subAppRoutes))
	for _, subAppRoute := range subAppRoutes {
		// A sub-app started before it was mounted carries its automatic HEAD routes already.
		if skipsAutoHead && subAppRoute.autoHead {
			continue
		}

		sources = append(sources, mountedRoute{
			clone:        app.copyRoute(subAppRoute),
			owner:        subApp.mountFields.routeOwners[subAppRoute].in(mount),
			constraints:  slices.Clone(subApp.routeConstraintsFor(subAppRoute)),
			skipAutoHead: skipsAutoHead || subApp.skipsAutoHeadFor(subAppRoute),
		})
	}
	return sources
}

// processSubAppsRoutes adds routes of sub-apps recursively when the server is started. chain holds the
// apps being expanded, whose locks are held.
func (app *App) processSubAppsRoutes(chain []*App) {
	var handlersCount uint32
	// The routes go into a copy of the stack, which replaces the stack once every mount is
	// in: a start that fails on the way, as a hook can make it, leaves the stack as it was
	// for the next one to start over from. Left half in, a mount whose GET routes were in
	// and whose HEAD routes were not had its GET routes given automatic HEAD routes by the
	// next start, and then its own HEAD routes beside them.
	stacks := slices.Clone(app.stack)
	// Iterate over the stack of the parent app
	for m := range stacks {
		// Iterate over each route in the stack
		stackLen := len(stacks[m])
		for i := 0; i < stackLen; i++ {
			route := stacks[m][i]
			// Check if the route has a mounted app
			if !route.mount {
				if !route.use || (route.use && m == 0) {
					handlersCount += uint32(len(route.Handlers)) //nolint:gosec // G115 - handler count is always small
				}
				continue
			}

			// Prepared here, not from appList, which keeps one app per prefix; its own HEAD
			// routes come first, so a flattened child's HEAD route cannot stand in for them.
			subApp := route.group.app
			// appList keeps one app per prefix, so a cycle through a mount replaced there shows only here.
			if slices.Contains(chain, subApp) {
				panic(mountCyclePanic)
			}
			if created := subApp.ensureAutoHeadRoutes(); len(created) > 0 {
				app.mountFields.createdTwins = append(app.mountFields.createdTwins, subAppTwins{app: subApp, twins: created})
			}
			// Every mount of the app, also one registered since it was last started: its
			// routes are copied below without the apps their mounts stand for.
			nestedTwins, nestedRegexes := subApp.expandMountsOfMounted(append(slices.Clip(chain), subApp))
			app.mountFields.createdTwins = append(app.mountFields.createdTwins, nestedTwins...)
			app.mountFields.deferredConstraints = append(app.mountFields.deferredConstraints, nestedRegexes...)

			// Read the sub-app's routes by method rather than by stack index:
			// an app is free to configure its own RequestMethods, and the two
			// tables then neither line up nor have to be the same length.
			// Locks are taken parent first, then sub-app, and released before the routes are re-parsed.
			sources := app.mountedRoutesOf(&mountedApp{app: subApp, path: route.group.Prefix, id: route.id}, app.method(m))

			// Create a slice to hold the sub-app's routes
			subRoutes := make([]*Route, len(sources))

			for j := range sources {
				source := &sources[j]
				if source.clone.autoHead {
					app.holdsAutoHead = true
				}

				// The prefix is this app's, and may name a constraint only this
				// app knows; the route brings the constraints of the apps that
				// composed its path, and those win where a name is defined
				// twice. Kept per route: two apps mounted side by side can name
				// one constraint differently, and neither binds the other.
				constraints := mergeCustomConstraints(source.constraints, app.customConstraints)

				// The prefix is parsed again, so it has to be the pattern as written:
				// route.path lost the case and escapes parameters are read from.
				// The sub-app's RegexHandler is user code and this app's lock is held: compile its patterns later.
				deferring := &deferringRegexHandler{handler: subApp.config.RegexHandler, pending: &app.mountFields.deferredConstraints}
				app.addPrefixToRoute(route.Path, source.clone, deferring, route.routeParser.paramConstraints(), constraints...)
				app.markRouteConstraints(source.clone, constraints)

				// Carry the sub-app's stance on automatic HEAD routes over to
				// the clone, so this app's own routes at the same path keep
				// theirs and the sub-app's descendants keep skipping.
				if source.skipAutoHead {
					app.markSkipAutoHead(source.clone)
				}
				app.markRouteOwner(source.clone, source.owner)

				// Add the cloned sub-app's route to the slice of sub-app routes
				subRoutes[j] = source.clone
			}

			// Insert the sub-app's routes into the parent app's stack
			newStack := make([]*Route, len(stacks[m])+len(subRoutes)-1)
			copy(newStack[:i], stacks[m][:i])
			copy(newStack[i:i+len(subRoutes)], subRoutes)
			copy(newStack[i+len(subRoutes):], stacks[m][i+1:])
			stacks[m] = newStack

			i--

			// Mark the parent app's routes as refreshed
			app.routesChanged()
			// update stackLen after appending subRoutes to the stack
			stackLen = len(stacks[m])
		}
	}
	app.stack = stacks
	atomic.StoreUint32(&app.handlersCount, handlersCount)
}
