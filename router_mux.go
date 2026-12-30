package fiber

import (
	"encoding/binary"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"

	"github.com/gofiber/fiber/v3/internal/muxpattern"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
)

// RouterEngine is a router an App can find its routes with (see Config.Router).
type RouterEngine uint8

const (
	// RouterFiber is Fiber's own router.
	RouterFiber RouterEngine = iota
	// RouterServeMux is net/http's ServeMux.
	RouterServeMux
)

// muxReadsPatterns reports whether ServeMux reads patterns. The one of Go 1.21, which GODEBUG=httpmuxgo121=1 brings back
// for the whole process, takes "/{name}" for text.
var muxReadsPatterns = sync.OnceValue(func() bool {
	mux := http.NewServeMux()
	mux.Handle("/{name}", http.NotFoundHandler())
	_, pattern := mux.Handler(&http.Request{Method: http.MethodGet, URL: &url.URL{Path: "/x"}})
	return pattern != ""
})

// muxRouter stands in for the route tree of an app that routes with http.ServeMux. The mux picks the one route that
// answers a request, and the Use routes run around it.
type muxRouter struct {
	mux      *http.ServeMux
	routes   map[string]*muxRoute        // by the pattern the mux knows them by
	paths    map[string]*muxpattern.Tree // of the routes that name a method, by their host
	connect  string                      // see nameOf
	chains   []muxChain                  // the Use routes of each method
	hasHosts bool                        // a route is registered through Domain
}

// nameOf returns the name the mux knows method by, which is another one for CONNECT. ServeMux takes the path of a CONNECT
// request as it is, where it redirects any other one to a clean path, so a handler could get a path that the guard in
// front of it does not cover.
func (r *muxRouter) nameOf(method string) string {
	if method == MethodConnect {
		return r.connect
	}
	return method
}

// muxChain holds the Use routes of a method in the order they were registered in.
type muxChain struct {
	routes   []*Route
	prefixes []muxpattern.Pattern
	places   []string // see App.placeOf
}

// muxRoute is what the mux picks: a registration, with its copy for each method that has one.
type muxRoute struct {
	host    string // of a Domain route
	path    string
	copies  []*Route
	behind  []int // how many Use routes of the method were registered before it
	pattern muxpattern.Pattern
	all     bool // registered with All
}

// names reports whether r names the method m for the host and the paths of all, a route of All.
func (r *muxRoute) names(m int, all *muxRoute) bool {
	return !r.all && r.copies[m] != nil && r.host == all.host && r.pattern.Equal(all.pattern)
}

// ServeHTTP lets the mux hold a muxRoute, which it only has to find.
func (*muxRoute) ServeHTTP(http.ResponseWriter, *http.Request) {}

// muxAnswer takes the redirect the mux answers with itself.
type muxAnswer struct {
	header http.Header
	status int
}

func (a *muxAnswer) Header() http.Header       { return a.header }
func (*muxAnswer) Write(b []byte) (int, error) { return len(b), nil }
func (a *muxAnswer) WriteHeader(status int)    { a.status = status }

// muxState is what the mux said about a request, and what ran of it since.
type muxState struct {
	req        http.Request
	router     *muxRouter          // whose mux was asked, nil if none was since the path last changed
	route      *muxRoute           // the route that answers, or that a redirect leads to
	chain      *muxChain           // the Use routes the route index of the context counts
	passed     map[string]struct{} // the places of the Use routes that lie behind a request that changed chains
	host       []byte              // the mux was asked about, if a route has one
	location   string              // of a redirect, without the query
	url        url.URL
	status     int  // of a redirect
	method     int  // the mux was asked about
	isBad      bool // net/http's server answers the path with a 400
	hasStarted bool
	hasRun     bool // the route, or the redirect in its place
}

// reset prepares s for the next request.
func (s *muxState) reset() {
	s.router, s.hasStarted = nil, false
	s.restart()
}

// restart puts the request in front of all routes again.
func (s *muxState) restart() {
	s.hasRun = false
	clear(s.passed)
}

// resolve asks the mux about the request, unless it has since the method, the host or the path last changed and a handler
// last rebuilt the app.
func (s *muxState) resolve(app *App, c CustomCtx) {
	router, method, host := app.mux, c.getMethodInt(), ""
	if router.hasHosts { // as a Domain router reads the hostname
		host = utilsstrings.ToLower(utils.TrimRight(c.Hostname(), '.'))
	}
	if s.router == router && s.method == method && string(s.host) == host {
		return
	}
	s.router, s.method, s.host = router, method, append(s.host[:0], host...) // a copy: the next host can take its memory
	s.route, s.location, s.isBad = nil, "", false

	// The path the Use routes are matched against, so that they and the mux agree about it. UnescapePath leaves nothing
	// to decode; otherwise the mux gets the path with its escapes, which it reads segment by segment.
	path := c.getPath()
	s.url = url.URL{Path: path}
	if !app.config.UnescapePath && strings.IndexByte(path, '%') >= 0 {
		plain, err := url.PathUnescape(path)
		if err != nil {
			s.isBad = true
			return
		}
		s.url.Path, s.url.RawPath = plain, wiretarget.EscapePath(path) // net/url does not read a RawPath that holds "é"
	}
	s.req.Method, s.req.URL, s.req.Host = router.nameOf(app.method(method)), &s.url, utils.UnsafeString(s.host)
	handler, pattern := router.mux.Handler(&s.req)
	route, ok := handler.(*muxRoute) // nil if there is none, see buildMux
	if !ok {
		answer := muxAnswer{header: http.Header{}}
		handler.ServeHTTP(&answer, &s.req)
		s.status, s.location = answer.status, answer.header.Get(HeaderLocation)
		route = router.routes[pattern]
	}
	s.route = route
}

// follow resolves the request. If a handler changed the method or rebuilt the app, the request goes on at its position
// among the Use routes it has now.
func (s *muxState) follow(app *App, c CustomCtx) {
	s.resolve(app, c)
	chain := &s.router.chains[s.method]
	if at := c.getIndexRoute(); at >= 0 && s.chain != chain {
		c.setIndexRoute(s.position(at))
		if s.passed == nil {
			s.passed = make(map[string]struct{})
		}
		for _, place := range s.chain.places[:at+1] {
			s.passed[place] = struct{}{}
		}
	}
	s.chain = chain
}

// position returns where the request, whose index is at, stands among the Use routes it has now. Those are others than
// it ran through once a handler changed the method or rebuilt the app, and then it stands in front of the first one that
// does not lie behind it yet, so that no guard is skipped that is new to it. A route that ran can run again for it, but
// not without end: each change leaves more routes behind.
func (s *muxState) position(at int) int {
	chain := &s.router.chains[s.method]
	if at < 0 || s.chain == chain {
		return at
	}
	left, places := s.chain.places[:at+1], chain.places
	for i, place := range places {
		_, isPassed := s.passed[place]
		if _, isLeft := slices.BinarySearch(left, place); !isPassed && !isLeft {
			return i - 1
		}
	}
	return len(places) - 1
}

// endpoint returns the route that will still answer the request, or nil. It does not move the request: a handler can ask
// for the endpoint of another method and go on with the one it had.
func (s *muxState) endpoint(app *App, c CustomCtx) *Route {
	s.resolve(app, c)
	if s.route == nil || s.location != "" || s.hasRun || s.position(c.getIndexRoute()) >= s.route.behind[s.method] {
		return nil
	}
	return s.route.copies[s.method]
}

// answer gives the answer of the mux to a request that no route is run for, which is a 404 where the one it picked ran
// already or lies behind the request.
func (s *muxState) answer(app *App, c CustomCtx) error {
	switch {
	case s.location != "":
		query := utils.UnsafeString(wiretarget.QueryOf(c.Request())) // as the handlers left it
		return c.Redirect().Status(s.status).To(wiretarget.WithRequestQuery(s.location, query))
	case s.isBad:
		return ErrBadRequest
	case s.route == nil && s.allow(app, c):
		return ErrMethodNotAllowed
	default:
		return ErrNotFound
	}
}

// allow puts the methods that have a route for the path into the Allow header, and reports whether there are any, which
// tells a 405 from a 404.
func (s *muxState) allow(app *App, c CustomCtx) bool {
	path, unescaped := c.getPath(), app.config.UnescapePath
	methods := s.router.paths[""].Find(nil, path, unescaped)
	if len(s.host) > 0 {
		methods = s.router.paths[string(s.host)].Find(methods, path, unescaped)
	}
	if len(methods) == 0 {
		return false
	}
	slices.Sort(methods)
	c.Append(HeaderAllow, methods...) // each one once
	return true
}

// nextMux stands in for App.next and App.nextCustom in an app that routes with http.ServeMux. It runs the next Use
// route that covers the path, or the route the mux picked once the Use routes registered before that one had their turn.
// No other route runs: the mux knows of one route for a request, so Next goes on to the Use routes behind it.
func (app *App) nextMux(c CustomCtx) (bool, error) {
	s := c.getMuxState()
	s.follow(app, c)
	method, chain, route := s.method, s.chain, s.route
	skipRoute := c.getSkipNonUseRoutes()
	if !s.hasStarted {
		s.hasStarted = true
		if app.config.SkipUnmatchedRoutes && route == nil && !skipRoute && !c.IsPreflight() {
			return false, s.answer(app, c)
		}
	}

	path, values := c.getPath(), c.getValues()[:]
	for i := max(c.getIndexRoute()+1, 0); i <= len(chain.routes); i++ {
		if route != nil && route.behind[method] == i && !s.hasRun && !skipRoute {
			s.hasRun = true
			if s.location != "" { // in the place of the route it leads to
				return false, s.answer(app, c)
			}
			if _, ok := route.pattern.Match(path, app.config.UnescapePath, values); ok {
				c.setMatched(true)
				return runMuxRoute(c, route.copies[method], i-1)
			}
		}
		if i < len(chain.routes) {
			if _, ok := chain.prefixes[i].Match(path, app.config.UnescapePath, values); ok {
				return runMuxRoute(c, chain.routes[i], i)
			}
		}
	}

	if skipRoute {
		return false, nil
	}
	return false, s.answer(app, c)
}

// runMuxRoute runs route and leaves the context at index, its place in the chain or the one before it.
func runMuxRoute(c CustomCtx, route *Route, index int) (bool, error) {
	c.setRoute(route)
	c.setIndexRoute(index)
	if len(route.Handlers) == 0 {
		return true, nil
	}
	c.setIndexHandler(0)
	return true, route.Handlers[0](c)
}

// muxCallSites matches where a pattern was registered in the text of a conflict: here, for every pattern.
var muxCallSites = regexp.MustCompile(` \(registered at [^)]*\)`)

// buildMux gives the routes of the app to a new ServeMux. Like ServeMux, it panics for two routes that match a request
// alike, and the app then keeps the router it had. The caller holds app.mutex.
func (app *App) buildMux() {
	methods, get, head := app.config.RequestMethods, app.methodInt(MethodGet), app.methodInt(MethodHead)
	router := &muxRouter{
		mux: http.NewServeMux(), routes: make(map[string]*muxRoute), chains: make([]muxChain, len(methods)),
		paths: make(map[string]*muxpattern.Tree), connect: MethodConnect,
	}
	for slices.Contains(methods, router.connect) { // a name that no other method has
		router.connect += "-"
	}
	byPlace := make(map[string]*muxRoute)
	var order []*muxRoute
	for m := range methods {
		chain, stacks := &router.chains[m], [][]*Route{app.stack[m]}
		if m == head && get >= 0 { // a GET route answers HEAD, so a HEAD request runs the guards of either method
			stacks = append(stacks, app.stack[get])
		}
		for _, route := range app.placedRoutes(stacks...) {
			if route.use {
				chain.routes, chain.places = append(chain.routes, route.Route), append(chain.places, route.place)
				chain.prefixes = append(chain.prefixes, muxpattern.ParsePrefix(route.Path))
				continue
			}
			r := byPlace[route.place]
			if r == nil {
				host, isReachable := muxHost(route.Route)
				r = &muxRoute{
					host: host, path: route.Path, pattern: muxpattern.Parse(route.Path), all: route.all,
					copies: make([]*Route, len(methods)), behind: make([]int, len(methods)),
				}
				byPlace[route.place] = r
				if isReachable {
					order = append(order, r)
				}
			}
			r.copies[m], r.behind[m] = route.Route, len(chain.routes)
		}
	}

	// refuses two of All that others hide
	alls := &muxRouter{mux: http.NewServeMux(), routes: make(map[string]*muxRoute), connect: router.connect}
	rest, hasRest := muxpattern.Parse("/"), false
	for _, r := range order {
		router.hasHosts = router.hasHosts || r.host != ""
		if r.all && !slices.Contains(r.copies, nil) { // which net/http says with no method
			router.add(r.host+r.path, r)
			hasRest = hasRest || r.host == "" && r.pattern.Equal(rest)
			continue
		}
		for m := range methods {
			if r.copies[m] == nil || m == head && get >= 0 && r.copies[get] != nil { // GET answers HEAD too
				continue
			}
			pattern := router.nameOf(methods[m]) + " " + r.host + r.path
			if r.all { // of a mounted app that serves fewer methods: a route that names one comes before it all the same
				alls.add(pattern, r)
				if slices.ContainsFunc(order, func(other *muxRoute) bool { return other.names(m, r) }) {
					continue
				}
			}
			router.add(pattern, r)
			if router.paths[r.host] == nil {
				router.paths[r.host] = &muxpattern.Tree{}
			}
			router.paths[r.host].Add(r.pattern, methods[m])
			if m == get && head >= 0 {
				router.paths[r.host].Add(r.pattern, MethodHead)
			}
		}
	}
	if !hasRest { // or the mux looks for a path that no route has among those of every other method, in case it is a 405
		router.mux.Handle("/", (*muxRoute)(nil))
	}
	app.skip = skipRouteIndex{hasUse: slices.ContainsFunc(router.chains, func(chain muxChain) bool { return len(chain.routes) > 0 })}
	app.mux = router
}

// placedRoute is a route with its place.
type placedRoute struct {
	*Route
	place string
}

// placedRoutes returns the routes of the stacks in the order they were registered in, one copy of each: that of the
// first stack that has one. An app that serves one of two methods brings no copy for the other when it is mounted.
func (app *App) placedRoutes(stacks ...[]*Route) []placedRoute {
	var routes []placedRoute
	for _, stack := range stacks {
		for _, route := range stack {
			if !route.mount {
				routes = append(routes, placedRoute{Route: route, place: app.placeOf(route)})
			}
		}
	}
	slices.SortStableFunc(routes, func(a, b placedRoute) int { return strings.Compare(a.place, b.place) })
	return slices.CompactFunc(routes, func(a, b placedRoute) bool { return a.place == b.place })
}

// placeOf returns the place of route in the order of registration, which its copies for several methods share. It is
// made of the ids of the mounts that lead to route, the outermost first, and of its own. That alone does not tell: a
// mounted app can be older than the routes in front of its mount, get routes after those behind it, and be mounted twice.
func (app *App) placeOf(route *Route) string {
	ids := []uint64{route.id}
	for owner := app.mountFields.routeOwners[route]; owner != nil; owner = owner.outer {
		ids = append(ids, owner.id)
	}
	place := make([]byte, 0, 8*len(ids))
	for _, id := range slices.Backward(ids) {
		place = binary.BigEndian.AppendUint64(place, id) // the bytes compare as the numbers do
	}
	return utils.UnsafeString(place)
}

// add registers route with the mux.
func (r *muxRouter) add(pattern string, route *muxRoute) {
	defer func() {
		if rec := recover(); rec != nil {
			reason := strings.ReplaceAll(fmt.Sprint(rec), r.connect+" ", MethodConnect+" ")
			panic("fiber: http.ServeMux refuses a route: " + muxCallSites.ReplaceAllString(reason, ""))
		}
	}()
	r.mux.Handle(pattern, route)
	r.routes[pattern] = route
}

// muxHost returns the host of a route registered through Domain, "" for a route of every host. No request reaches a
// route behind nested Domain routers for different hosts.
func muxHost(route *Route) (string, bool) {
	host := ""
	for i := range route.hosts {
		domain := &route.hosts[i]
		if len(domain.paramNames) > 0 {
			panic(fmt.Sprintf("fiber: route %q of the domain %q: http.ServeMux has no wildcard hosts", route.Path, domain.pattern))
		}
		if i > 0 && domain.pattern != host {
			return "", false
		}
		host = domain.pattern
	}
	return host, true
}

// checkSameRouter panics if app and subApp, which is mounted on it, do not read a pattern alike.
func (app *App) checkSameRouter(subApp *App) {
	if app.config.Router != subApp.config.Router {
		panic("fiber: apps that use different routers cannot be mounted on each other, set the same Config.Router on both")
	}
}

// checkMuxPath panics unless http.ServeMux takes path, that of a Use route if use is set.
func checkMuxPath(path string, use bool) { //nolint:revive // flag-parameter: mirrors Route.use
	check := muxpattern.Check
	if use {
		check = muxpattern.CheckPrefix
	}
	if err := check(path); err != nil {
		panic(fmt.Sprintf("fiber: route %q for http.ServeMux: %v", path, err))
	}
}

// parseMuxPath returns the parser of a route of http.ServeMux, which names its parameters and builds its URL.
func parseMuxPath(path string) routeParser {
	pattern := muxpattern.Parse(path)
	parser := parseRouteLayout(pattern.Fiber())
	parser.params = pattern.Names()
	parser.constEscapes = false // its literal text is escaped as in a URL
	n := 0
	for _, seg := range parser.segs {
		if seg.IsParam {
			seg.ParamName = parser.params[n]
			n++
		}
	}
	return parser
}
