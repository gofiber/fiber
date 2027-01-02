package openapi

import (
	"maps"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/handlergroup"
	"github.com/gofiber/fiber/v3/internal/handlerinfo"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

const (
	securitySchemeBearer = "bearerAuth"
	securitySchemeBasic  = "basicAuth"
	securitySchemeAPIKey = "apiKeyAuth"
)

const (
	kindKeyAuth middlewareKind = iota
	kindBasicAuth
	kindJWT
	kindCSRF
	kindRequestID
	kindLimiter
	kindETag
	kindCache
	kindTimeout
	kindIdempotency
	kindResponseTime
	kindCORS
	kindCompress
	kindRecover
	kindSession
	kindHealthcheck
	kindEarlyData
	kindIPFilter
	kindDeprecation
	kindPaginate
	// kindCustom is the kind of the first Config.Middleware entry, the next one of the second, and so on.
	kindCustom
)

// maxCustomMiddleware is how many entries of Config.Middleware a middlewareSet can hold.
const maxCustomMiddleware = 64 - int(kindCustom)

// kindGroup is the kind of a combine.Any group. It is no kind of middleware, so a middlewareSet has no room for it.
const kindGroup middlewareKind = 64

// middlewareNames are the names Config.InferMiddleware receives, by kind.
var middlewareNames = [...]string{
	kindKeyAuth:      MiddlewareKeyAuth,
	kindBasicAuth:    MiddlewareBasicAuth,
	kindJWT:          MiddlewareJWT,
	kindCSRF:         MiddlewareCSRF,
	kindRequestID:    MiddlewareRequestID,
	kindLimiter:      MiddlewareLimiter,
	kindETag:         MiddlewareETag,
	kindCache:        MiddlewareCache,
	kindTimeout:      MiddlewareTimeout,
	kindIdempotency:  MiddlewareIdempotency,
	kindResponseTime: MiddlewareResponseTime,
	kindCORS:         MiddlewareCORS,
	kindCompress:     MiddlewareCompress,
	kindRecover:      MiddlewareRecover,
	kindSession:      MiddlewareSession,
	kindHealthcheck:  MiddlewareHealthcheck,
	kindEarlyData:    MiddlewareEarlyData,
	kindIPFilter:     MiddlewareIPFilter,
	kindDeprecation:  MiddlewareDeprecation,
	kindPaginate:     MiddlewarePaginate,
}

const authMiddleware middlewareSet = 1<<kindKeyAuth | 1<<kindBasicAuth | 1<<kindJWT

var fiberMiddlewareDirs = [...]struct {
	dir  string
	kind middlewareKind
}{
	{"keyauth", kindKeyAuth},
	{"basicauth", kindBasicAuth},
	{"csrf", kindCSRF},
	{"requestid", kindRequestID},
	{"limiter", kindLimiter},
	{"etag", kindETag},
	{"cache", kindCache},
	{"timeout", kindTimeout},
	{"idempotency", kindIdempotency},
	{"responsetime", kindResponseTime},
	{"cors", kindCORS},
	{"compress", kindCompress},
	{"recover", kindRecover},
	{"session", kindSession},
	{"healthcheck", kindHealthcheck},
	{"earlydata", kindEarlyData},
	{"ipfilter", kindIPFilter},
	{"deprecation", kindDeprecation},
	{"paginate", kindPaginate},
}

// contribMiddleware matches gofiber/contrib middleware by source path fragment (contrib/v3/jwt; the unversioned jwt is v2).
var contribMiddleware = [...]struct {
	dir  string
	kind middlewareKind
}{
	{"/gofiber/contrib/v3/jwt@", kindJWT},
	{"/gofiber/contrib/v3/jwt/", kindJWT},
}

// fiberRoot is the directory of Fiber's own source, so only its middleware is matched.
var fiberRoot = sync.OnceValue(func() string {
	fn := runtime.FuncForPC(reflect.ValueOf(fiber.New).Pointer())
	if fn == nil {
		return ""
	}
	file, _ := fn.FileLine(fn.Entry())
	file = filepath.ToSlash(file)
	return file[:max(strings.LastIndexByte(file, '/'), 0)]
})

// fiberMiddlewarePrefixes holds the source path prefix of each fiberMiddlewareDirs entry.
var fiberMiddlewarePrefixes = sync.OnceValue(func() []string {
	root := fiberRoot()
	if root == "" {
		return nil
	}
	prefixes := make([]string, len(fiberMiddlewareDirs))
	for i := range fiberMiddlewareDirs {
		prefixes[i] = root + "/middleware/" + fiberMiddlewareDirs[i].dir + "/"
	}
	return prefixes
})

type middlewareKind uint8

type middlewareSet uint64

func (s middlewareSet) has(kind middlewareKind) bool { return s&(1<<kind) != 0 }

func (s *middlewareSet) add(kind middlewareKind) { *s |= 1 << kind }

// middlewareInFile reports which recognized middleware a source file belongs to, by file because an inlined New names its closure after the caller.
func middlewareInFile(file string) (middlewareKind, bool) {
	file = filepath.ToSlash(file)
	for i, prefix := range fiberMiddlewarePrefixes() {
		if strings.HasPrefix(file, prefix) {
			return fiberMiddlewareDirs[i].kind, true
		}
	}
	for i := range contribMiddleware {
		if strings.Contains(file, contribMiddleware[i].dir) {
			return contribMiddleware[i].kind, true
		}
	}
	return 0, false
}

// handlerMiddleware lists the recognized middleware among handlers, in order. Fiber's own middleware is recognized by
// the file it was compiled from and comes with the settings that its constructor recorded. The middleware of
// Config.Middleware is recognized by the code of its constructor. The handlers in a combine.All group are listed as if
// they were on the route themselves, since every request passes them. A combine.Any group is one link.
func handlerMiddleware(handlers []fiber.Handler, custom map[codeSite]middlewareKind) []chainLink {
	var links []chainLink
	for _, handler := range handlers {
		if handler == nil {
			continue
		}
		fn := runtime.FuncForPC(reflect.ValueOf(handler).Pointer())
		if fn == nil {
			continue
		}
		file, line := fn.FileLine(fn.Entry())
		file = filepath.ToSlash(file)
		if group, ok := groupOf(handler, file); ok {
			if !group.Any {
				links = append(links, handlerMiddleware(group.Handlers, custom)...)
				continue
			}
			link := chainLink{kind: kindGroup}
			for i := range group.Handlers {
				link.ways = append(link.ways, handlerMiddleware(group.Handlers[i:i+1], custom))
			}
			links = append(links, link)
			continue
		}
		if kind, ok := custom[codeSite{file: file, line: line}]; ok {
			links = append(links, chainLink{kind: kind})
			continue
		}
		if !strings.Contains(fn.Name(), ".New") {
			continue
		}
		if kind, ok := middlewareInFile(file); ok {
			links = append(links, chainLink{kind: kind, info: handlerinfo.Of(handler)})
		}
	}
	return links
}

// groupOf returns the group of middleware/combine that handler is, going by the file it was compiled from. It returns
// false for any other handler.
func groupOf(handler fiber.Handler, file string) (*handlergroup.Group, bool) {
	root := fiberRoot()
	if root == "" || file != root+"/middleware/combine/combine.go" {
		return nil, false
	}
	group := new(handlergroup.Group)
	return group, handler(group) == nil
}

// codeSite is where a function was written. A handler is identified by it rather than by its code pointer,
// as a constructor inlined into its caller gets a copy of its closure for each call site.
type codeSite struct {
	file string
	line int
}

// siteOf returns where the code of a handler was written.
func siteOf(handler fiber.Handler) codeSite {
	fn := runtime.FuncForPC(reflect.ValueOf(handler).Pointer())
	if fn == nil {
		return codeSite{}
	}
	file, line := fn.FileLine(fn.Entry())
	return codeSite{file: filepath.ToSlash(file), line: line}
}

type coveringMiddleware struct {
	prefix  string
	domain  string
	params  []string      // the path parameters of the Use route
	learned []bindDoc     // the binds learned for the Use route
	reads   []learnedRead // the reads learned for the Use route
	links   []chainLink
}

// covers reports whether the Use route this entry stands for sits in front of the route on the given host.
func (cover *coveringMiddleware) covers(route *fiber.Route, host string, equal segmentEqual) bool {
	return hostCovers(cover.domain, host) && coversRoute(cover.prefix, route.Path, equal)
}

// coveringBinds returns the binds learned for the Use routes that cover the route, in registration order.
func coveringBinds(covering []coveringMiddleware, route *fiber.Route, equal segmentEqual) []bindDoc {
	host, _ := effectiveHost(route.Domains())
	var learned []bindDoc
	for i := range covering {
		cover := &covering[i]
		if len(cover.learned) == 0 || !cover.covers(route, host, equal) {
			continue
		}
		var elsewhere []string
		for _, name := range cover.params {
			if paramSegment(cover.prefix, name) >= 0 && !sameParam(cover.prefix, route.Path, name) {
				elsewhere = append(elsewhere, name)
			}
		}
		for _, bind := range cover.learned {
			bind.elsewhere = strings.Join(elsewhere, "/")
			learned = append(learned, bind)
		}
	}
	return learned
}

// coversRoute reports whether every request the route can answer passes through a Use route with the given prefix.
// Parameter and optional prefix segments are not claimed where they might not match.
func coversRoute(prefix, path string, equal segmentEqual) bool {
	prefix = utils.TrimRight(prefix, '/')
	if prefix == "" {
		return true
	}
	prefixRest := strings.TrimPrefix(prefix, "/")
	pathRest := strings.TrimPrefix(utils.TrimRight(path, '/'), "/")
	pathDone := false
	for {
		segment, nextPrefix, more := utils.CutByte(prefixRest, '/')
		kind, tokens := classifySegment(segment)
		switch {
		case kind == segmentGreedy && !more:
			// A literal beside the wildcard ("prefix*") must match too, so only a bare wildcard is claimed: "*"
			// matches any remainder, "+" only one the route guarantees is not empty.
			return segment == "*" || (segment == "+" && !pathDone && nonEmptyRest(pathRest))
		case kind == segmentGreedy:
			return !pathDone && greedyCovers(segment, nextPrefix, pathRest, equal)
		case kind == segmentOptional, pathDone:
			return false
		}

		var pathSegment string
		var found bool
		pathSegment, pathRest, found = utils.CutByte(pathRest, '/')
		pathDone = !found
		if strings.HasPrefix(tokens, ":") {
			if !paramSegmentCovers(segment, pathSegment) {
				return false
			}
		} else if routeTokens(pathSegment) != pathSegment || !equal(fiber.RemoveEscapeChar(segment), fiber.RemoveEscapeChar(pathSegment)) {
			return false
		}
		if !more {
			return true
		}
		prefixRest = nextPrefix
	}
}

// nonEmptyRest reports whether every request the rest of a route answers has a non-empty remainder there:
// its first segment is a literal, a required parameter or a "+" wildcard.
func nonEmptyRest(pathRest string) bool {
	segment, _, _ := utils.CutByte(pathRest, '/')
	if segment == "" {
		return false
	}
	switch kind, _ := classifySegment(segment); kind {
	case segmentLiteral, segmentParam:
		return true
	case segmentGreedy:
		return greedyMarker(segment) == plusMarker
	default:
		return false
	}
}

// greedyCovers reports whether a greedy prefix segment followed by more prefix segments covers the rest of a route:
// the segment, a bare "*" or "+", stands for one or more of the route's literal or parameter segments, after which
// the remaining prefix must cover what is left of the route. The router may bind the wildcard so that a parameter
// after it no longer matches, so only a literal rest of the prefix is claimed; a partly literal greedy segment is not.
func greedyCovers(segment, prefixRest, pathRest string, equal segmentEqual) bool {
	if segment != "*" && segment != "+" {
		return false
	}
	for rest := range strings.SplitSeq(prefixRest, "/") {
		if kind, _ := classifySegment(rest); rest == "" || kind != segmentLiteral {
			return false
		}
	}
	for pathRest != "" {
		var pathSegment string
		pathSegment, pathRest, _ = utils.CutByte(pathRest, '/')
		if kind, _ := classifySegment(pathSegment); pathSegment == "" || (kind != segmentLiteral && kind != segmentParam) {
			return false
		}
		if pathRest != "" && coversRoute("/"+prefixRest, "/"+pathRest, equal) {
			return true
		}
	}
	return false
}

// paramSegmentCovers reports whether a parameter prefix segment is passed by every request the route segment answers;
// a constraint is covered only by the same constraint. A compound segment (":name.json", ":a-:b") also needs its
// literal parts, so it covers only the identical route segment.
func paramSegmentCovers(prefixSegment, routeSegment string) bool {
	if routeSegment == "" {
		return false
	}
	if !plainParamSegment(prefixSegment) {
		return prefixSegment == routeSegment
	}
	kind, _ := classifySegment(routeSegment)
	if kind == segmentOptional || kind == segmentGreedy {
		return false
	}
	constraint := func(segment string) string {
		if i := strings.IndexByte(segment, '<'); i >= 0 {
			return segment[i:]
		}
		return ""
	}
	want := constraint(prefixSegment)
	if want == "" {
		return true
	}
	if kind == segmentParam {
		return constraint(routeSegment) == want
	}
	return literalSatisfies(want, routeSegment)
}

// plainParamSegment reports whether a segment is a single ":name" placeholder, optionally constrained, with no
// literal text around it.
func plainParamSegment(segment string) bool {
	// An escaped byte is literal text (":name\.json" needs ".json"), which routeTokens drops with its escape.
	for i := 0; i < len(segment); i++ {
		switch segment[i] {
		case constraintEscapeChar:
			return false
		case constraintSpanStart:
			_, next := scanConstraintSpan(segment, i)
			i = next - 1
		default:
		}
	}
	tokens := routeTokens(segment)
	if len(tokens) < 2 || tokens[0] != ':' {
		return false
	}
	for i := 1; i < len(tokens); i++ {
		if parameterEnd[tokens[i]] || tokens[i] == ':' || tokens[i] == '\\' {
			return false
		}
	}
	return true
}

// literalSatisfies reports whether a literal route segment passes a constraint, judged as the router does.
func literalSatisfies(constraint, literal string) bool {
	if literal == "" {
		return false
	}
	switch constraint {
	case "<int>":
		// As intConstraintType: utils.ParseInt, then the value must fit the platform's int.
		n, err := utils.ParseInt(literal)
		return err == nil && int64(int(n)) == n
	case "<alpha>":
		return strings.Trim(literal, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") == ""
	case "<bool>":
		_, err := strconv.ParseBool(literal)
		return err == nil
	default:
		return false
	}
}

// middlewareOn lists the recognized middleware that every request to a route passes through, outermost first: that of
// the Use routes that cover it, then its own.
func middlewareOn(covering []coveringMiddleware, route *fiber.Route, policy *routePolicy) []chainLink {
	var links []chainLink
	host, _ := effectiveHost(route.Domains())
	for i := range covering {
		if cover := &covering[i]; len(cover.links) > 0 && cover.covers(route, host, policy.equal) {
			links = append(links, cover.links...)
		}
	}
	return append(links, handlerMiddleware(route.InnerHandlers(), policy.custom)...)
}

// documented returns set without the middleware that Config.InferMiddleware rejects for the route.
func (p *routePolicy) documented(route *fiber.Route, set middlewareSet) middlewareSet {
	if p.infer == nil {
		return set
	}
	for kind := range middlewareKind(64) {
		if name := p.middlewareName(kind); set.has(kind) && name != "" && !p.infer(route, name) {
			set &^= 1 << kind
		}
	}
	return set
}

func isSafeMethod(method string) bool {
	switch method {
	case fiber.MethodGet, fiber.MethodHead, fiber.MethodOptions, fiber.MethodTrace, fiber.MethodQuery:
		return true
	default:
		return false
	}
}

func headerObject(description, schemaType string) map[string]any {
	header := map[string]any{"schema": map[string]any{schemaKeyType: schemaType}}
	if description != "" {
		header["description"] = description
	}
	return header
}

// addHeader adds an inferred response header unless the response already declares it; header names are
// case-insensitive, so a declared "x-request-id" keeps its own key and schema over an inferred "X-Request-ID".
func addHeader(resp *response, name string, header map[string]any) {
	for declared := range resp.Headers {
		if utils.EqualFold(declared, name) {
			return
		}
	}
	if resp.Headers == nil {
		resp.Headers = make(map[string]any)
	}
	resp.Headers[name] = header
}

func errorResponse(description string, cfg *Config, reg *schemaRegistry) response {
	resp := response{Description: description}
	if cfg.ErrorProduces != "" {
		resp.Content = map[string]map[string]any{
			cfg.ErrorProduces: contentEntry(&RouteMediaType{Schema: cfg.ErrorSchema}, reg),
		}
	}
	return resp
}

// errorContent returns the content of an error response of the route, in the error format of the config. If the config
// took that format from the app's error handler, there may be middleware in front of the route that writes its own
// refusals, which that handler never sees. The media types of those refusals are added, and the app's format is left
// out of a status that nothing else answers. declared is set for a status that the route declares, because its handlers
// may answer it too.
func (f *routeFacts) errorContent(status string, declared bool, cfg *Config, reg *schemaRegistry) map[string]map[string]any { //nolint:revive // flag-parameter: declared is a property of the response
	content := errorResponse("", cfg, reg).Content
	if !cfg.errorsOfApp {
		return content
	}
	own, byApp := f.refusals(status)
	if len(own) > 0 && !byApp && !declared {
		content = make(map[string]map[string]any, len(own))
	}
	for _, mediaType := range own {
		content[mediaType] = map[string]any{}
	}
	return content
}

// applyErrorSchema gives declared error responses without a documented body the error media type and schema of the
// config, because that is what the app's error handler writes. If the config took them from that handler, a response
// that was learned is left as it was sent.
func applyErrorSchema(responses map[string]response, declared map[string]RouteResponse, facts *routeFacts, cfg *Config, reg *schemaRegistry) {
	if cfg.ErrorSchema == nil || cfg.ErrorProduces == "" {
		return
	}
	for code := range declared {
		status, err := strconv.Atoi(code)
		if err != nil || status < 400 {
			continue
		}
		resp := declared[code]
		if describesBody(&resp, "") || len(resp.Content) > 0 || len(resp.MediaTypes) > 0 || (cfg.errorsOfApp && facts.answered[code] != nil) {
			continue
		}
		merged := responses[code]
		merged.Content = facts.errorContent(code, true, cfg, reg)
		responses[code] = merged
	}
}

// applyMiddlewareResponses adds the responses and headers recognized middleware writes; declared responses only gain
// missing headers. For a status, the route's own response wins, then one of Config.Middleware, then the built-in one.
// The Config.Middleware entries in authReplaced leave out their 401 and 403, which the route's explicit security replaced.
func applyMiddlewareResponses(responses map[string]response, method string, facts *routeFacts, cfg *Config, reg *schemaRegistry) {
	set, authReplaced := facts.chain, facts.authReplaced
	reportsWindow := !cfg.DisableRateLimitHeaders && facts.anySetting(kindLimiter, func(info *handlerinfo.Info) bool { return !info.NoHeaders })
	readsOnly := method == fiber.MethodGet || method == fiber.MethodHead
	// refuse adds a status with which a middleware refuses requests.
	refuse := func(status, description string) {
		if _, ok := responses[status]; !ok {
			responses[status] = response{Description: description, Content: facts.errorContent(status, false, cfg, reg)}
		}
	}
	// Config.Middleware responses come before the built-in ones, so a status both document is the custom one.
	for i := range cfg.Middleware {
		if !set.has(kindCustom + middlewareKind(i)) {
			continue
		}
		replaced := authReplaced.has(kindCustom + middlewareKind(i))
		declared := make(map[string]RouteResponse, len(cfg.Middleware[i].Responses))
		for status, resp := range cfg.Middleware[i].Responses {
			if replaced && (status == fiber.StatusUnauthorized || status == fiber.StatusForbidden) {
				continue
			}
			key := keyDefault
			if status != 0 {
				key = utils.FormatInt(int64(status))
			}
			declared[key] = resp
		}
		for key, resp := range convertRouteResponses(declared, cfg.DefaultProduces, reg) {
			if _, ok := responses[key]; !ok {
				responses[key] = resp
			}
		}
	}
	if set.has(kindKeyAuth) || set.has(kindBasicAuth) || set.has(kindJWT) {
		refuse("401", "Unauthorized")
		resp := responses["401"]
		addHeader(&resp, fiber.HeaderWWWAuthenticate, headerObject("The authentication challenge", schemaTypeString))
		responses["401"] = resp
	}
	// A csrf middleware that checks the origin instead of a token also refuses a QUERY.
	checksOrigin := !readsOnly && method != fiber.MethodOptions
	if facts.anySetting(kindCSRF, func(info *handlerinfo.Info) bool { return !isSafeMethod(method) || (info.NoToken && checksOrigin) }) {
		refuse("403", "Forbidden")
	}
	if set.has(kindIPFilter) {
		refuse("403", "Forbidden")
	}
	if set.has(kindLimiter) {
		refuse("429", "Too Many Requests")
		if reportsWindow {
			resp := responses["429"]
			addHeader(&resp, fiber.HeaderRetryAfter, headerObject("Seconds until the limit resets", schemaTypeInteger))
			responses["429"] = resp
		}
	}
	if set.has(kindETag) && readsOnly {
		if _, ok := responses["304"]; !ok {
			responses["304"] = response{Description: "Not Modified"}
		}
	}
	if set.has(kindTimeout) {
		refuse("503", "Service Unavailable")
	}
	if set.has(kindRecover) {
		refuse("500", "Internal Server Error")
	}
	replays := !isSafeMethod(method)
	needsKey := replays && facts.anySetting(kindIdempotency, func(info *handlerinfo.Info) bool { return info.RequireKey })
	if needsKey || set.has(kindPaginate) { // paginate refuses a malformed cursor whatever its settings are
		refuse("400", "Bad Request")
	}
	retired := facts.retirement()
	pageLinks := facts.anySetting(kindPaginate, func(info *handlerinfo.Info) bool { return info.Links })
	// An early-data request is let through only for a safe method, and answered with 425 Too Early otherwise.
	if set.has(kindEarlyData) && !isSafeMethod(method) {
		refuse("425", "Too Early")
	}

	for status, resp := range responses {
		for _, name := range facts.headerNames(kindRequestID, cfg.RequestIDHeader, fiber.HeaderXRequestID) {
			addHeader(&resp, name, headerObject("The request identifier", schemaTypeString))
		}
		success := len(status) == 3 && status[0] == '2'
		// The limiter reports its window only on the responses it lets through.
		if reportsWindow && success {
			addHeader(&resp, cfg.RateLimitHeaders.Limit, headerObject("Requests allowed per window", schemaTypeInteger))
			addHeader(&resp, cfg.RateLimitHeaders.Remaining, headerObject("Requests left in the window", schemaTypeInteger))
			addHeader(&resp, cfg.RateLimitHeaders.Reset, headerObject("Seconds until the window resets", schemaTypeInteger))
		}
		// etag makes no tag of the response to a PUT.
		if set.has(kindETag) && method != fiber.MethodPut && (status == "200" || (status == "304" && readsOnly)) {
			addHeader(&resp, fiber.HeaderETag, headerObject("The entity tag of the response", schemaTypeString))
		}
		for _, name := range sessionHeaders(cfg, facts) {
			addHeader(&resp, name, headerObject("The session ID, set when the session is created or changed", schemaTypeString))
		}
		for _, info := range facts.settings(kindIdempotency) {
			if info.ReplayHeader != "" && replays && success {
				addHeader(&resp, info.ReplayHeader, headerObject("Set to true if the response is a replay for a key that was sent before", schemaTypeString))
			}
		}
		if !retired.Deprecation.IsZero() {
			addHeader(&resp, fiber.HeaderDeprecation, headerObject("When the operation was or will be deprecated (RFC 9745)", schemaTypeString))
		}
		if !retired.Sunset.IsZero() {
			addHeader(&resp, fiber.HeaderSunset, headerObject("When the operation is expected to stop answering (RFC 8594)", schemaTypeString))
		}
		if retired.Links {
			addHeader(&resp, fiber.HeaderLink, headerObject("Links to the policy under which the operation is retired", schemaTypeString))
		}
		if pageLinks && success {
			addHeader(&resp, fiber.HeaderLink, headerObject("Links to the other pages (RFC 8288)", schemaTypeString))
		}
		for _, name := range facts.headerNames(kindResponseTime, cfg.ResponseTimeHeader, fiber.HeaderXResponseTime) {
			addHeader(&resp, name, headerObject("How long the request took to handle", schemaTypeString))
		}
		if set.has(kindCORS) {
			addHeader(&resp, fiber.HeaderAccessControlAllowOrigin, headerObject("The origin the CORS policy allows, set when the request names one", schemaTypeString))
		}
		if set.has(kindCompress) && success && status != "204" && status != "205" {
			addHeader(&resp, fiber.HeaderContentEncoding, headerObject("The encoding the response body was compressed with, when the client accepts one", schemaTypeString))
		}
		for i := range cfg.Middleware {
			if set.has(kindCustom + middlewareKind(i)) {
				for name, header := range cfg.Middleware[i].ResponseHeaders {
					addHeader(&resp, name, headerValue(header))
				}
			}
		}
		// The cache reports its status on every response the handler produced, but not on earlier middleware's.
		if status != "401" && status != "403" && status != "429" {
			for _, name := range facts.headerNames(kindCache, cfg.CacheHeader, headerCacheStatus) {
				addHeader(&resp, name, headerObject("Whether the response was served from cache", schemaTypeString))
			}
		}
		responses[status] = resp
	}
}

// headerValue is a response header of Config.Middleware as the document carries it: a map is the Header Object
// itself, and a bare string is its description.
func headerValue(header any) map[string]any {
	if object, ok := asMap(header); ok {
		return object
	}
	description, _ := header.(string) //nolint:errcheck // anything else documents a header without a description
	return headerObject(description, schemaTypeString)
}

// healthResponses are the responses of a route whose handler is the healthcheck middleware: 200 when the probe
// passes and 503 when it fails, written in the configured format.
func healthResponses(mediaType string) map[string]response {
	schema := map[string]any{schemaKeyType: schemaTypeString}
	if !strings.HasPrefix(utilsstrings.ToLower(mediaType), "text/") {
		schema = map[string]any{
			schemaKeyType:       schemaTypeObject,
			schemaKeyProperties: map[string]any{"status": map[string]any{schemaKeyType: schemaTypeString}},
			schemaKeyRequired:   []any{"status"},
		}
	}
	content := func() map[string]map[string]any {
		return map[string]map[string]any{mediaType: {"schema": maps.Clone(schema)}}
	}
	return map[string]response{
		"200": {Description: "OK", Content: content()},
		"503": {Description: "Service Unavailable", Content: content()},
	}
}
