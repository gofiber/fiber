package openapi

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	utilsstrings "github.com/gofiber/utils/v2/strings"
)

const (
	querystringMediaType = "application/x-www-form-urlencoded"

	schemaKeyType       = "type"
	schemaKeyEnum       = "enum"
	schemaKeyExample    = "example"
	schemaKeyAllOf      = "allOf"
	schemaKeyOneOf      = "oneOf"
	schemaKeyAnyOf      = "anyOf"
	schemaKeyAdditional = "additionalProperties"
	schemaKeyRequired   = "required"
	schemaKeyNot        = "not"
	schemaKeyConst      = "const"
	schemaKeyProperties = "properties"
	locCookie           = "cookie"
	locHeader           = "header"
	ruleContains        = "contains"  // the validate rule, and the schema keyword of that name
	tagOmitEmpty        = "omitempty" // the json option, and the validate rule of that name
	tagOmitZero         = "omitzero"
	ruleMin             = "min"
	schemaKeyMinimum    = "minimum"
	schemaKeyThen       = "then"
	schemaKeyElse       = "else"
	schemaKeyMaximum    = "maximum"
	ruleGTE             = "gte"
	ruleLen             = "len"
	ruleOneOf           = "oneof"
	keyDefault          = "default" // the default response, and the schema keyword of that name
	keyNameField        = "name"
	schemaKeyItems      = "items"
	schemaTypeNull      = "null"
	schemaKeyRef        = "$ref"
	schemaTypeArray     = "array"
	schemaKeyFormat     = "format"
	schemaKeyPattern    = "pattern"
	schemaTypeString    = "string"
	schemaFormatBinary  = "binary"
	schemaTypeObject    = "object"
	schemaTypeBoolean   = "boolean"
	schemaTypeInteger   = "integer"
	schemaTypeNumber    = "number"
)

// openAPIOperationMethods is the set of methods a Path Item can express; `query` is gated by the caller.
var openAPIOperationMethods = map[string]struct{}{
	fiber.MethodGet:     {},
	fiber.MethodHead:    {},
	fiber.MethodPost:    {},
	fiber.MethodPut:     {},
	fiber.MethodPatch:   {},
	fiber.MethodDelete:  {},
	fiber.MethodOptions: {},
	fiber.MethodTrace:   {},
	fiber.MethodQuery:   {},
}

type openAPISpec struct {
	Paths             map[string]map[string]operation `json:"paths"`
	changesAt         time.Time                       // when the next route becomes deprecated, which changes the document; zero for never
	pathExtras        map[string]pathExtra            // Path Item fields beside the operations, merged at marshal time
	extensions        map[string]any                  // Arbitrary document-object fields, merged at marshal time
	Components        map[string]any                  `json:"components,omitempty"`
	Webhooks          map[string]any                  `json:"webhooks,omitempty"`
	ExternalDocs      *ExternalDocs                   `json:"externalDocs,omitempty"` //nolint:tagliatelle // OpenAPI spec uses camelCase
	Info              openAPIInfo                     `json:"info"`
	OpenAPI           string                          `json:"openapi"`
	Self              string                          `json:"$self,omitempty"`
	JSONSchemaDialect string                          `json:"jsonSchemaDialect,omitempty"` //nolint:tagliatelle // OpenAPI spec uses camelCase
	Servers           []Server                        `json:"servers,omitempty"`
	Security          *[]map[string][]string          `json:"security,omitempty"`
	Tags              []Tag                           `json:"tags,omitempty"`
}

type openAPIInfo struct {
	extensions     map[string]any // Arbitrary info-object fields, merged at marshal time
	Contact        *Contact       `json:"contact,omitempty"`
	License        *License       `json:"license,omitempty"`
	Title          string         `json:"title"`
	Version        string         `json:"version"`
	Summary        string         `json:"summary,omitempty"`
	Description    string         `json:"description,omitempty"`
	TermsOfService string         `json:"termsOfService,omitempty"` //nolint:tagliatelle // OpenAPI spec uses camelCase
}

// MarshalJSON writes the info object with its extension fields.
//
//nolint:gocritic // hugeParam: a value receiver is required so the object is marshaled through this method
func (i openAPIInfo) MarshalJSON() ([]byte, error) {
	type alias openAPIInfo
	base, err := json.Marshal(alias(i))
	if err != nil {
		return nil, fmt.Errorf("openapi: marshal info: %w", err)
	}
	return withExtensions(base, i.extensions, "info")
}

type operation struct {
	Responses    map[string]response `json:"responses"`
	RequestBody  *requestBody        `json:"requestBody,omitempty"`  //nolint:tagliatelle // OpenAPI spec uses camelCase
	ExternalDocs map[string]any      `json:"externalDocs,omitempty"` //nolint:tagliatelle // OpenAPI spec uses camelCase
	extensions   map[string]any      // Arbitrary operation-object fields, merged at marshal time
	Callbacks    map[string]any      `json:"callbacks,omitempty"`

	Security *[]map[string][]string `json:"security,omitempty"`

	OperationID string `json:"operationId,omitempty"` //nolint:tagliatelle // OpenAPI spec uses camelCase
	Summary     string `json:"summary"`
	Description string `json:"description,omitempty"`

	Parameters []parameter `json:"parameters,omitempty"`
	Tags       []string    `json:"tags,omitempty"`
	Servers    []Server    `json:"servers,omitempty"`

	Deprecated bool `json:"deprecated,omitempty"`

	ownServers bool // the servers were set on the route itself, so a domain route sharing the path adds none
}

//nolint:gocritic // hugeParam: a value receiver is required so map values are marshaled through this method
func (o operation) MarshalJSON() ([]byte, error) {
	type alias operation
	base, err := json.Marshal(alias(o))
	if err != nil {
		return nil, fmt.Errorf("openapi: marshal operation: %w", err)
	}
	return withExtensions(base, o.extensions, "operation")
}

// withExtensions adds the extension fields to the JSON object base, leaving out any whose key base already has.
func withExtensions(base []byte, extensions map[string]any, what string) ([]byte, error) {
	if len(extensions) == 0 {
		return base, nil
	}
	var existing map[string]json.RawMessage
	if err := json.Unmarshal(base, &existing); err != nil {
		return nil, fmt.Errorf("openapi: merge %s extensions: %w", what, err)
	}

	keys := make([]string, 0, len(extensions))
	for key := range extensions {
		if _, taken := existing[key]; taken {
			continue
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return base, nil
	}
	slices.Sort(keys)

	type extensionPair struct{ key, value []byte }
	pairs := make([]extensionPair, 0, len(keys))
	size := len(base)
	for _, key := range keys {
		encodedKey, kErr := json.Marshal(key)
		if kErr != nil {
			return nil, fmt.Errorf("openapi: marshal %s extension key %q: %w", what, key, kErr)
		}
		encodedValue, vErr := json.Marshal(extensions[key])
		if vErr != nil {
			return nil, fmt.Errorf("openapi: marshal %s extension %q: %w", what, key, vErr)
		}
		pairs = append(pairs, extensionPair{key: encodedKey, value: encodedValue})
		size += len(encodedKey) + len(encodedValue) + 2 // ':' separator and ',' delimiter
	}

	out := make([]byte, 0, size)
	out = append(out, base[:len(base)-1]...) // everything but the closing brace
	for _, pair := range pairs {
		if len(out) > 1 {
			out = append(out, ',')
		}
		out = append(out, pair.key...)
		out = append(out, ':')
		out = append(out, pair.value...)
	}
	out = append(out, '}')
	return out, nil
}

// pathExtra holds the fields of a Path Item that are not one of its operations.
type pathExtra struct {
	additional  map[string]operation // 3.2 additionalOperations: operations for methods the Path Item has no field for
	summary     string
	description string
	parameters  []parameter
}

// MarshalJSON writes the document with its path items completed from pathExtras and its own extension fields.
//
//nolint:gocritic // hugeParam: a value receiver is required so the document is marshaled through this method
func (s openAPISpec) MarshalJSON() ([]byte, error) {
	type plain openAPISpec
	if len(s.pathExtras) == 0 {
		base, err := json.Marshal(plain(s))
		if err != nil {
			return nil, fmt.Errorf("openapi: marshal document: %w", err)
		}
		return withExtensions(base, s.extensions, "document")
	}

	items := make(map[string]map[string]any, len(s.Paths))
	for path, operations := range s.Paths {
		item := make(map[string]any, len(operations)+1)
		for method, op := range operations {
			item[method] = op
		}
		items[path] = item
	}
	for path, extra := range s.pathExtras {
		item := items[path]
		if item == nil {
			item = make(map[string]any)
			items[path] = item
		}
		if extra.summary != "" {
			item["summary"] = extra.summary
		}
		if extra.description != "" {
			item["description"] = extra.description
		}
		if len(extra.parameters) > 0 {
			item["parameters"] = extra.parameters
		}
		if len(extra.additional) > 0 {
			item["additionalOperations"] = extra.additional
		}
	}
	base, err := json.Marshal(struct {
		Paths map[string]map[string]any `json:"paths"`
		plain
	}{Paths: items, plain: plain(s)})
	if err != nil {
		return nil, fmt.Errorf("openapi: marshal document: %w", err)
	}
	return withExtensions(base, s.extensions, "document")
}

type response struct {
	Content     map[string]map[string]any `json:"content,omitempty"`
	Headers     map[string]any            `json:"headers,omitempty"`
	Links       map[string]any            `json:"links,omitempty"`
	Description string                    `json:"description"`
}

type parameter struct {
	Schema          map[string]any            `json:"schema,omitempty"`
	Content         map[string]map[string]any `json:"content,omitempty"`
	Example         any                       `json:"example,omitempty"`
	Examples        map[string]any            `json:"examples,omitempty"`
	Explode         *bool                     `json:"explode,omitempty"`
	Description     string                    `json:"description,omitempty"`
	Name            string                    `json:"name"`
	In              ParamLocation             `json:"in"`
	Style           string                    `json:"style,omitempty"`
	Required        bool                      `json:"required"`
	Deprecated      bool                      `json:"deprecated,omitempty"`
	AllowEmptyValue bool                      `json:"allowEmptyValue,omitempty"` //nolint:tagliatelle // OpenAPI spec uses camelCase
	AllowReserved   bool                      `json:"allowReserved,omitempty"`   //nolint:tagliatelle // OpenAPI spec uses camelCase
}

type requestBody struct {
	Content     map[string]map[string]any `json:"content"`
	Description string                    `json:"description,omitempty"`
	Required    bool                      `json:"required,omitempty"`
}

func isOpenAPIOperationMethod(method string) bool {
	_, ok := openAPIOperationMethods[method]
	return ok
}

// additionalOperationPrefix marks, in a path's operation map, an operation of a method the Path Item has no
// field for; the document moves it to additionalOperations.
const additionalOperationPrefix = "additional:"

// operationKey is the key of an operation in its path's operation map.
func operationKey(method string) string {
	if isOpenAPIOperationMethod(method) {
		return utilsstrings.ToLower(method)
	}
	return additionalOperationPrefix + method
}

func generateOperationID(method, path string) string {
	var b strings.Builder
	_, _ = b.WriteString(utilsstrings.ToLower(method)) //nolint:errcheck // strings.Builder.WriteString never returns an error
	capNext := true
	for i := 0; i < len(path); i++ {
		c := path[i]
		switch {
		case isLower(c):
			if capNext {
				c -= 'a' - 'A'
				capNext = false
			}
			_ = b.WriteByte(c) //nolint:errcheck // strings.Builder.WriteByte never returns an error
		case isUpper(c) || isASCIIDigit(c):
			capNext = false
			_ = b.WriteByte(c) //nolint:errcheck // strings.Builder.WriteByte never returns an error
		default:
			capNext = true
		}
	}
	return b.String()
}

func isASCIIDigit(c byte) bool { return c >= '0' && c <= '9' }

func isASCIIAlphanumeric(c byte) bool {
	return isASCIIDigit(c) || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// operationIDFromName makes a route name safe as an operationId: letters, digits, "_", "-" and "." are kept,
// other runs become "_", and a leading digit gets an "op_" prefix.
func operationIDFromName(name string) string {
	var b strings.Builder
	pending := false
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case isASCIIAlphanumeric(c) || c == '-' || c == '.':
			if pending && b.Len() > 0 {
				_ = b.WriteByte('_') //nolint:errcheck // strings.Builder.WriteByte never returns an error
			}
			pending = false
			_ = b.WriteByte(c) //nolint:errcheck // strings.Builder.WriteByte never returns an error
		case c == '_':
			pending = false
			_ = b.WriteByte(c) //nolint:errcheck // strings.Builder.WriteByte never returns an error
		default:
			pending = true
		}
	}
	id := b.String()
	if id != "" && isASCIIDigit(id[0]) {
		return "op_" + id
	}
	return id
}

// uniqueOperationID returns id, or id with the first numeric suffix no operation uses yet. next remembers, per id,
// the suffix to try first, so many operations sharing an id take linear time; used still decides, so an id declared
// as dup_2 is not taken again.
func uniqueOperationID(id string, used map[string]struct{}, next map[string]int) string {
	if id == "" {
		id = "operation"
	}
	if _, exists := used[id]; !exists {
		used[id] = struct{}{}
		return id
	}
	for i := max(next[id], 2); ; i++ {
		candidate := id + "_" + strconv.Itoa(i)
		if _, exists := used[candidate]; !exists {
			used[candidate] = struct{}{}
			next[id] = i + 1
			return candidate
		}
	}
}

// configuredResponse returns the response that a Config.Middleware entry on the route, or else Config.Defaults,
// documents for a status, and the media type of its body if the response names none.
func configuredResponse(facts *routeFacts, cfg *Config, status string) (resp RouteResponse, mediaType string, ok bool) { //nolint:nonamedreturns // three results read better named
	if code, err := strconv.Atoi(status); err == nil {
		for i := range cfg.Middleware {
			kind := kindCustom + middlewareKind(i)
			replaced := facts.authReplaced.has(kind) && (code == fiber.StatusUnauthorized || code == fiber.StatusForbidden)
			if resp, ok = cfg.Middleware[i].Responses[code]; ok && !replaced && facts.chain.has(kind) {
				return resp, cfg.DefaultProduces, true
			}
		}
	}
	resp, ok = facts.defaultResponses[status]
	return resp, facts.respType, ok
}

// configuredStatus reports whether Config.Defaults or a Config.Middleware entry on the route documents status.
func configuredStatus(facts *routeFacts, cfg *Config, status string) bool {
	_, _, ok := configuredResponse(facts, cfg, status)
	return ok
}

// undeclaredTags lists, sorted, the tags operations use that Config.Tags does not describe.
func undeclaredTags(paths map[string]map[string]operation, extras map[string]pathExtra, declared []Tag) []Tag {
	known := make(map[string]struct{}, len(declared))
	for i := range declared {
		known[declared[i].Name] = struct{}{}
	}
	var names []string
	note := func(op *operation) {
		for _, name := range op.Tags {
			if _, ok := known[name]; !ok {
				known[name] = struct{}{}
				names = append(names, name)
			}
		}
	}
	for _, item := range paths {
		for method := range item {
			op := item[method]
			note(&op)
		}
	}
	for _, extra := range extras {
		for method := range extra.additional {
			op := extra.additional[method]
			note(&op)
		}
	}
	slices.Sort(names)
	tags := make([]Tag, len(names))
	for i, name := range names {
		tags[i] = Tag{Name: name}
	}
	return tags
}

type specEnv struct {
	now       time.Time // when the document is built
	validator fiber.StructValidator
	equal     segmentEqual
	learned   map[learnedKey]learnedDocs // what Learn learned for the app's routes; nil for Generate
	strict    bool
}

type specBuilder struct {
	cfg              *Config
	reg              *schemaRegistry
	schemes          *securitySchemes
	paths            map[string]map[string]operation
	usedOperationIDs map[string]struct{}
	nextIDSuffix     map[string]int
	hierarchyPaths   map[string]canonicalPathItem
	changesAt        time.Time // see openAPISpec
	env              specEnv
	policy           routePolicy
	dialect          dialect
}

func generateSpec(routes []fiber.Route, cfg *Config, env specEnv) openAPISpec {
	version := newDialect(cfg.OpenAPIVersion)
	b := &specBuilder{
		cfg:              cfg,
		env:              env,
		dialect:          version,
		reg:              newSchemaRegistry(cfg, version),
		schemes:          newSecuritySchemes(cfg),
		paths:            make(map[string]map[string]operation),
		usedOperationIDs: make(map[string]struct{}),
		nextIDSuffix:     make(map[string]int),
		hierarchyPaths:   make(map[string]canonicalPathItem),
		policy:           newRoutePolicy(cfg, env),
	}
	b.addRoutes(routes)
	return b.document()
}

// countTags counts the operations for each tag, including the tags that only the path of a route suggests. documented
// tells which routes are operations of the document. A route with several paths counts once for each path, and routes
// that only differ in their host count once.
func (b *specBuilder) countTags(routes []fiber.Route, documented []bool) map[string]int {
	uses := make(map[string]int)
	for i := range b.cfg.Tags {
		uses[b.cfg.Tags[i].Name]++
	}
	counted := make(map[string]struct{})
	for i := range routes {
		if !documented[i] {
			continue
		}
		r := &routes[i]
		tags := []string{cmp.Or(groupTag(r), pathTag(r.Path))}
		if op := OperationOf(r); op != nil && len(op.Tags) > 0 {
			tags = op.Tags
		}
		for _, variant := range buildOpenAPIPathVariants(r.Path, r.Params, b.env.strict) {
			operation := r.Method + " " + variant.Path
			if _, ok := counted[operation]; ok {
				continue
			}
			counted[operation] = struct{}{}
			for _, tag := range tags {
				uses[tag]++
			}
		}
	}
	return uses
}

func (b *specBuilder) addRoutes(routes []fiber.Route) {
	var (
		coveredMethod string
		covering      []coveringMiddleware
	)
	documented := make([]bool, len(routes))
	var links []chainLink
	for i := range routes {
		r := &routes[i]
		_, reachable := effectiveHost(r.Domains())
		documented[i] = reachable && !r.IsMiddleware() && b.documents(r)
		if b.policy.middlewareInference && (documented[i] || (reachable && r.IsMiddleware())) {
			links = append(links, handlerMiddleware(r.InnerHandlers(), b.policy.custom)...)
		}
	}
	b.policy.tagUses = b.countTags(routes, documented)
	b.schemes.nameKeys(flat(links))
	for i := range routes {
		r := &routes[i]
		host, reachable := effectiveHost(r.Domains())
		if !reachable {
			continue
		}
		if r.Method != coveredMethod {
			coveredMethod = r.Method
			covering = covering[:0]
		}
		if r.IsMiddleware() {
			var links []chainLink
			if b.policy.middlewareInference {
				links = handlerMiddleware(r.InnerHandlers(), b.policy.custom)
			}
			if learned := learnedFor(b.policy.learned, r); len(links) > 0 || len(learned.binds) > 0 || len(learned.reads) > 0 {
				covering = append(covering, coveringMiddleware{
					prefix: r.Path, domain: host, params: r.Params, links: links, learned: learned.binds, reads: learned.reads,
				})
			}
			continue
		}
		if !documented[i] {
			continue
		}
		facts := b.inferRoute(r, covering)
		facts.host = host
		if since := facts.retirement().Deprecation; since.After(b.env.now) {
			if b.changesAt.IsZero() || since.Before(b.changesAt) {
				b.changesAt = since
			}
		} else {
			facts.deprecated = !since.IsZero()
		}
		for _, variant := range buildOpenAPIPathVariants(r.Path, r.Params, b.env.strict) {
			b.addVariant(r, &facts, &variant)
		}
	}
}

func (b *specBuilder) documents(r *fiber.Route) bool {
	if !isOpenAPIOperationMethod(r.Method) && !b.dialect.hasAdditionalOperations() {
		return false
	}
	if r.Method == fiber.MethodQuery && !b.dialect.hasQueryMethod() {
		return false
	}
	if r.IsAutoHead() {
		return false
	}
	if op := OperationOf(r); op != nil && op.Hidden {
		return false
	}
	if b.cfg.Filter != nil {
		route := *r
		return b.cfg.Filter(&route)
	}
	return true
}

func (b *specBuilder) inferRoute(r *fiber.Route, covering []coveringMiddleware) routeFacts {
	facts := resolveRoute(r, covering, &b.policy)
	if facts.security == nil {
		if security := b.schemes.requirements(facts.chain, facts.grouped); security != nil {
			facts.security = &security
		} else {
			facts.security = facts.defaultSecurity
		}
	}
	return facts
}

// declareParameters adds the parameters the route's handlers bind, its middleware and its models declare, once an
// operation of the route is kept. A later parameter replaces an earlier one of the same name and location, so what
// the route declares wins over its middleware, and both over what its handlers bind.
func (b *specBuilder) declareParameters(r *fiber.Route, facts *routeFacts) {
	if facts.parametersDeclared {
		return
	}
	facts.parametersDeclared = true
	facts.inferred = append(expandParameterModels(facts.bound, b.reg), middlewareParameters(r.Method, facts, b.cfg)...)
	if facts.doc.strictQuery {
		// The route refuses a query parameter that its request type does not declare, whoever reads it.
		facts.inferred = slices.DeleteFunc(facts.inferred, func(p RouteParameter) bool { return effectiveLocation(p.In) == ParamInQuery })
	}
	for i := range b.cfg.Middleware {
		kind := kindCustom + middlewareKind(i)
		if !facts.chain.has(kind) {
			continue
		}
		conditional := !onEveryWay(facts.grouped, kind, nil)
		for j := range b.cfg.Middleware[i].Parameters {
			parameter := b.cfg.Middleware[i].Parameters[j]
			parameter.conditional = conditional
			facts.declared = append(facts.declared, parameter)
		}
	}
	facts.declared = append(facts.declared, expandParameterModels(facts.doc.ParameterModels, b.reg)...)
}

func (b *specBuilder) addVariant(r *fiber.Route, facts *routeFacts, variant *pathVariant) {
	methodLower := operationKey(r.Method)
	if _, exists := b.paths[variant.Path][methodLower]; exists {
		b.addHost(variant.Path, methodLower, facts.host)
		return
	}
	// Templates identical up to parameter names must not coexist in OpenAPI; first wins.
	hierarchy := normalizePathHierarchy(variant.Path)
	if canonical, exists := b.hierarchyPaths[hierarchy]; exists {
		// Join the already published path item, or drop the operation if its method is taken.
		if canonical.path != variant.Path {
			if _, taken := b.paths[canonical.path][methodLower]; taken {
				b.addHost(canonical.path, methodLower, facts.host)
				return
			}
			adoptCanonicalParamNames(variant, canonical.params)
			variant.Path = canonical.path
		}
	} else {
		b.hierarchyPaths[hierarchy] = canonicalPathItem{path: variant.Path, params: variant.ParamNames}
	}

	// Only a route that stays in the document declares the schemes and schemas it uses.
	b.schemes.use(facts.chain&^facts.authReplaced, facts.links)
	b.declareParameters(r, facts)
	if b.paths[variant.Path] == nil {
		b.paths[variant.Path] = make(map[string]operation)
	}
	b.paths[variant.Path][methodLower] = b.buildOperation(r, facts, variant)
}

// rawParamName returns the name that the pattern of a route has for a path parameter of the document.
func rawParamName(variant *pathVariant, name string) string {
	for raw, published := range variant.PathParamAliases {
		if published == name {
			return raw
		}
	}
	return name
}

// addHost lists the host of a route that lost its path and method to an earlier registration on the
// operation that won. An operation for every host already covers it, and one for an any-host route that
// follows becomes one for every host.
func (b *specBuilder) addHost(path, method, host string) {
	op := b.paths[path][method]
	if len(op.Servers) == 0 || op.ownServers {
		return
	}
	if host == "" {
		op.Servers = nil
		b.paths[path][method] = op
		return
	}
	for _, server := range domainServers(host) {
		if !slices.ContainsFunc(op.Servers, func(known Server) bool { return known.URL == server.URL }) {
			op.Servers = append(slices.Clone(op.Servers), server)
		}
	}
	b.paths[path][method] = op
}

func (b *specBuilder) buildOperation(r *fiber.Route, facts *routeFacts, variant *pathVariant) operation {
	cfg := b.cfg
	doc := facts.doc
	shared := cfg.PathItems[variant.Path].Parameters // what the config declares for the path wins over what is inferred

	params := make([]parameter, 0, len(variant.ParamNames))
	paramIndex := make(map[parameterKey]int, len(variant.ParamNames))
	for _, p := range variant.ParamNames {
		param := parameter{
			Name:     p,
			In:       ParamInPath,
			Required: true,
			Schema:   pathParamSchema(variant.ParamConstraints[p]),
		}
		if variant.ParamConstraints[p] == "" && !documents(shared, ParamInPath, p, false) {
			if schema := b.readPathSchema(facts, rawParamName(variant, p)); schema != nil {
				param.Schema = schema
			}
		}
		params = append(params, param)
		paramIndex[parameterKey{param.In, param.Name}] = len(params) - 1
	}
	// What Config.Defaults supplies comes first, so that a declared parameter of the same name and location replaces
	// it. A parameter of the operation would also replace a shared one, so an inferred parameter is left out if there
	// is a shared one.
	inferred := slices.DeleteFunc(slices.Clone(facts.inferred), func(p RouteParameter) bool {
		return documents(shared, effectiveLocation(p.In), p.Name, false)
	})
	declared := slices.Concat(facts.defaultParams, inferred, facts.declared, doc.Parameters)
	declared = append(declared, b.readParameters(r, facts, append(slices.Clone(shared), declared...))...)
	extras := remapRouteParameters(declared, variant.PathParamAliases, variant.ParamNames)
	extras = settleCookieStyle(extras, b.dialect)
	if b.dialect.hasQuerystringLocation() {
		extras = dropQueryAlongsideQuerystring(extras)
	} else {
		extras = dropQuerystringParameters(extras)
	}
	params = mergeRouteParameters(params, paramIndex, extras, b.reg)

	summary := facts.summary
	if summary == "" {
		summary = r.Method + " " + variant.Path
	}
	operationID := doc.OperationID
	if operationID == "" {
		operationID = operationIDFromName(r.Name)
	}
	if operationID == "" {
		operationID = generateOperationID(r.Method, variant.Path)
	}
	operationID = uniqueOperationID(operationID, b.usedOperationIDs, b.nextIDSuffix)

	responses := convertRouteResponses(doc.Responses, facts.respType, b.reg)
	if len(responses) == 0 {
		// Add the synthetic success response only if no configuration documents that status, because Config.Defaults
		// and the route's Config.Middleware entries are merged below. It is also left out once the route was seen to
		// succeed.
		status, defaultResp := defaultResponseForMethod(r.Method, facts.respType)
		responses = map[string]response{}
		if !configuredStatus(facts, cfg, status) && !answeredSuccess(facts.answered) {
			responses[status] = defaultResp
		}
	}
	if facts.chain.has(kindHealthcheck) && len(doc.Responses) == 0 {
		// Add each built-in response only if no configuration documents its status and the route was not seen to answer
		// it.
		responses = map[string]response{}
		settings := facts.settings(kindHealthcheck)
		mediaType := cmp.Or(cfg.HealthcheckProduces, settings[0].MediaType, fiber.MIMETextPlainCharsetUTF8) // the first one answers
		for status, resp := range healthResponses(mediaType) {
			if _, seen := facts.answered[status]; !seen && !configuredStatus(facts, cfg, status) {
				responses[status] = resp
			}
		}
	}
	// The error responses the route documents come before the ones middleware writes, which only add their
	// headers to a status the route already has.
	validationStatus := fiber.StatusInternalServerError // what an error handler that knows nothing of it answers
	if cfg.ProblemDetails {
		validationStatus = fiber.StatusBadRequest // ProblemErrorHandler's answer
	}
	for key, description := range errorDescriptions(doc.Errors, validationStatus) {
		if _, ok := responses[key]; !ok {
			responses[key] = response{Description: description, Content: facts.errorContent(key, true, cfg, b.reg)}
		}
	}
	// The learned answers come next. They fill in what neither the route nor the config documents.
	b.addAnswered(r, responses, doc, facts)
	if facts.chain != 0 {
		applyMiddlewareResponses(responses, r.Method, facts, cfg, b.reg)
	}
	added := false
	if facts.badRequest {
		if _, ok := responses["400"]; !ok {
			responses["400"] = errorResponse("Bad Request", cfg, b.reg)
			added = true
		}
	}
	// A typed route rejects a request it cannot bind, and a strict one what it does not declare, with or without a
	// validator; a strict body also a body that is not JSON, and a form with a required field one that is no form. A
	// handler that binds with auto handling answers its own 400 too. A 400 or 415 that Config.Defaults documents
	// replaces that of a failed bind or of a form, but not a strict route's.
	typedErrors := map[string]string{}
	_, defaultBadRequest := facts.defaultResponses["400"]
	if doc.strictBody || doc.strictQuery || ((doc.bindsRequest || facts.boundBadRequest) && !defaultBadRequest) {
		typedErrors["400"] = "Bad Request"
	}
	if _, documented := facts.defaultResponses["415"]; doc.strictBody || (doc.formBody && !documented) {
		typedErrors["415"] = "Unsupported Media Type"
	}
	for status, description := range typedErrors {
		if _, ok := responses[status]; !ok {
			responses[status] = errorResponse(description, cfg, b.reg)
			added = true
		}
	}
	if doc.negotiates {
		if _, ok := responses["406"]; !ok {
			responses["406"] = errorResponse("Not Acceptable", cfg, b.reg)
			added = true
		}
	}
	for key, resp := range convertRouteResponses(facts.defaultResponses, facts.respType, b.reg) {
		if _, ok := responses[key]; !ok {
			responses[key] = resp
			added = true
		}
	}
	// The responses middleware writes won above; a second pass only gives the ones added since the headers
	// middleware sets on every response, as it adds no status already present and keeps the headers declared.
	if added && facts.chain != 0 {
		applyMiddlewareResponses(responses, r.Method, facts, cfg, b.reg)
	}
	applyErrorSchema(responses, doc.Responses, facts, cfg, b.reg)

	servers := domainServers(facts.host)
	if len(doc.Servers) > 0 {
		servers = serversFromMaps(doc.Servers, b.dialect.hasServerName())
	}

	// A body that is not documented must not publish the schemas it would use either.
	var reqBody *requestBody
	if r.Method != fiber.MethodTrace && (cfg.DocumentGetBodies || (r.Method != fiber.MethodGet && r.Method != fiber.MethodHead)) {
		b.reg.request, b.reg.strict, b.reg.typedBody = true, doc.strictBody, doc.typedBody
		reqBody = buildRequestBody(b.readBody(r, facts), facts.bodyType, b.reg)
		b.reg.request, b.reg.strict, b.reg.typedBody = false, false, nil
		if reqBody == nil && facts.ownConsumes != "" {
			reqBody = &requestBody{Content: map[string]map[string]any{facts.ownConsumes: {}}}
		}
	}

	return operation{
		OperationID:  operationID,
		Summary:      summary,
		Description:  doc.Description,
		Tags:         facts.tags,
		Deprecated:   doc.Deprecated || facts.deprecated,
		Parameters:   params,
		RequestBody:  reqBody,
		Responses:    responses,
		Security:     facts.security,
		ExternalDocs: doc.ExternalDocs,
		Servers:      servers,
		ownServers:   len(doc.Servers) > 0,
		Callbacks:    doc.Callbacks,
		extensions:   doc.OperationExtensions,
	}
}

// serversFromMaps reads the Server Objects of Operation.Servers, skipping one that is not a Server Object. The name
// field is kept only when allowName is set, as Config.Servers does for the dialect.
func serversFromMaps(objects []map[string]any, allowName bool) []Server { //nolint:revive // flag-parameter: allowName is a property of the dialect, not control flow
	servers := make([]Server, 0, len(objects))
	for _, object := range objects {
		data, err := json.Marshal(object)
		if err != nil {
			continue
		}
		var server Server
		if json.Unmarshal(data, &server) == nil && server.URL != "" {
			if !allowName {
				server.Name = ""
			}
			servers = append(servers, server)
		}
	}
	return servers
}

// domainServers describes the host of a domain route as an operation-level server, or nil for any host.
// A ":param" label becomes a server variable defaulting to its name.
func domainServers(pattern string) []Server {
	if pattern == "" {
		return nil
	}
	labels := strings.Split(pattern, ".")
	var variables map[string]ServerVariable
	for i, label := range labels {
		name, isParam := strings.CutPrefix(label, ":")
		if !isParam {
			continue
		}
		if variables == nil {
			variables = make(map[string]ServerVariable)
		}
		variables[name] = ServerVariable{Default: name}
		labels[i] = "{" + name + "}"
	}
	return []Server{{URL: "//" + strings.Join(labels, "."), Variables: variables}}
}

// pathExtras builds the Path Item fields beside the operations for the documented paths Config.PathItems names.
func (b *specBuilder) pathExtras() map[string]pathExtra {
	var extras map[string]pathExtra
	for _, path := range sortedKeys(b.paths) {
		operations := b.paths[path]
		for _, key := range sortedKeys(operations) {
			method, additional := strings.CutPrefix(key, additionalOperationPrefix)
			if !additional {
				continue
			}
			if extras == nil {
				extras = make(map[string]pathExtra)
			}
			extra := extras[path]
			if extra.additional == nil {
				extra.additional = make(map[string]operation)
			}
			extra.additional[method] = operations[key]
			extras[path] = extra
			delete(operations, key)
		}
	}
	for _, path := range sortedKeys(b.cfg.PathItems) {
		if _, documented := b.paths[path]; !documented {
			continue
		}
		item := b.cfg.PathItems[path]
		// A path parameter must name a placeholder of the path; one that does not could never be sent.
		placeholders := pathPlaceholders(path)
		declared := slices.DeleteFunc(slices.Clone(item.Parameters), func(p RouteParameter) bool {
			_, named := placeholders[p.Name]
			return effectiveLocation(p.In) == ParamInPath && !named
		})
		declared = settleCookieStyle(declared, b.dialect)
		if b.dialect.hasQuerystringLocation() {
			declared = dropQueryAlongsideQuerystring(declared)
		} else {
			declared = dropQuerystringParameters(declared)
		}
		if extras == nil {
			extras = make(map[string]pathExtra)
		}
		extra := extras[path]
		extra.summary, extra.description = item.Summary, item.Description
		extra.parameters = mergeRouteParameters(nil, make(map[parameterKey]int), declared, b.reg)
		if b.dialect.hasQuerystringLocation() {
			extra.parameters = b.settlePathItem(path, extra)
		}
		extras[path] = extra
	}
	return extras
}

// pathPlaceholders returns the names of the {placeholders} of an OpenAPI path.
func pathPlaceholders(path string) map[string]struct{} {
	names := map[string]struct{}{}
	for rest := path; ; {
		_, after, found := strings.Cut(rest, "{")
		if !found {
			return names
		}
		name, tail, closed := strings.Cut(after, "}")
		if !closed {
			return names
		}
		names[name] = struct{}{}
		rest = tail
	}
}

// settlePathItem applies settlePathQuerystring to the operations of path, custom methods included, and returns the
// Path Item's parameters.
func (b *specBuilder) settlePathItem(path string, extra pathExtra) []parameter {
	operations := b.paths[path]
	keys := sortedKeys(operations)
	customs := sortedKeys(extra.additional)
	ops := make([]*operation, 0, len(keys)+len(customs))
	for _, key := range keys {
		op := operations[key]
		ops = append(ops, &op)
	}
	for _, key := range customs {
		op := extra.additional[key]
		ops = append(ops, &op)
	}
	shared := settlePathQuerystring(extra.parameters, ops)
	for i, key := range keys {
		operations[key] = *ops[i]
	}
	for i, key := range customs {
		extra.additional[key] = *ops[len(keys)+i]
	}
	return shared
}

func (b *specBuilder) document() openAPISpec {
	cfg := b.cfg
	paths := b.paths
	reg := b.reg
	schemes := b.schemes
	spec := openAPISpec{
		OpenAPI: cfg.OpenAPIVersion,
		Info: openAPIInfo{
			Title:          cfg.Title,
			Version:        cfg.Version,
			Description:    cfg.Description,
			TermsOfService: cfg.TermsOfService,
			Contact:        cfg.Contact,
			License:        copyLicense(cfg.License),
		},
		Paths:      paths,
		extensions: cfg.Extensions,
		changesAt:  b.changesAt,
	}
	spec.Info.extensions = cfg.InfoExtensions

	spec.Servers = buildServers(cfg, b.dialect)
	spec.pathExtras = b.pathExtras()

	// An empty list is kept: the API as a whole needs no authentication.
	if cfg.Security != nil {
		security := cfg.Security
		spec.Security = &security
	}

	spec.Tags = append([]Tag(nil), cfg.Tags...)
	spec.Tags = append(spec.Tags, undeclaredTags(paths, spec.pathExtras, cfg.Tags)...)
	if len(spec.Tags) == 0 {
		spec.Tags = nil
	}
	if !b.dialect.hasTagMetadata() {
		for i := range spec.Tags {
			spec.Tags[i].Summary, spec.Tags[i].Parent, spec.Tags[i].Kind = "", "", ""
		}
	}

	if cfg.ExternalDocs != nil {
		spec.ExternalDocs = &ExternalDocs{
			Description: cfg.ExternalDocs.Description,
			URL:         cfg.ExternalDocs.URL,
		}
	}

	if spec.Info.License != nil && spec.Info.License.Identifier != "" {
		licenseCopy := b.dialect.license(*spec.Info.License)
		spec.Info.License = &licenseCopy
	}

	if b.dialect.hasJSONSchemaDialect() {
		spec.Info.Summary = cfg.Summary
		spec.JSONSchemaDialect = cfg.JSONSchemaDialect
		if len(cfg.Webhooks) > 0 {
			spec.Webhooks = maps.Clone(cfg.Webhooks)
		}
	}

	if b.dialect.hasSelf() {
		spec.Self = cfg.Self
	}

	spec.Components = buildComponents(cfg, reg, schemes)

	return spec
}

// copyLicense returns a License the document owns, so nothing aliases Config.
func copyLicense(license *License) *License {
	if license == nil {
		return nil
	}
	licenseCopy := *license
	return &licenseCopy
}

func buildServers(cfg *Config, d dialect) []Server {
	allowName := d.hasServerName()
	if len(cfg.Servers) > 0 {
		servers := make([]Server, 0, len(cfg.Servers))
		for _, server := range cfg.Servers {
			if server.URL == "" {
				continue
			}
			if !allowName {
				server.Name = ""
			}
			servers = append(servers, server)
		}
		if len(servers) > 0 {
			return servers
		}
	}
	if cfg.ServerURL != "" {
		return []Server{{URL: cfg.ServerURL}}
	}
	return nil
}

func buildComponents(cfg *Config, reg *schemaRegistry, schemes *securitySchemes) map[string]any {
	registered := reg.componentSchemas()
	inferred := schemes.declarations()
	if len(cfg.Components) == 0 && len(cfg.SecuritySchemes) == 0 && len(registered) == 0 && len(inferred) == 0 {
		return nil
	}

	components := make(map[string]any, len(cfg.Components)+2)
	maps.Copy(components, cfg.Components)

	if len(registered) > 0 {
		schemas := make(map[string]any, len(registered))
		maps.Copy(schemas, registered)
		maps.Copy(schemas, stringKeyedEntries(components["schemas"]))
		components["schemas"] = schemas
	}

	if len(cfg.SecuritySchemes) > 0 || len(inferred) > 0 {
		merged := make(map[string]any, len(cfg.SecuritySchemes)+len(inferred))
		maps.Copy(merged, inferred)
		maps.Copy(merged, stringKeyedEntries(components["securitySchemes"]))
		maps.Copy(merged, cfg.SecuritySchemes)
		components["securitySchemes"] = merged
	}

	return components
}

// stringKeyedEntries reads any string-keyed map as map[string]any; a typed map fails a plain assertion.
func stringKeyedEntries(src any) map[string]any {
	if src == nil {
		return nil
	}
	if typed, ok := src.(map[string]any); ok {
		return typed
	}
	value := reflect.ValueOf(src)
	if value.Kind() != reflect.Map || value.Type().Key().Kind() != reflect.String || value.IsNil() {
		return nil
	}
	out := make(map[string]any, value.Len())
	iter := value.MapRange()
	for iter.Next() {
		out[iter.Key().String()] = iter.Value().Interface()
	}
	return out
}

func contentEntry(mt *RouteMediaType, reg *schemaRegistry) map[string]any {
	entry := map[string]any{}
	if mt.SchemaRef != "" {
		entry["schema"] = map[string]any{schemaKeyRef: mt.SchemaRef}
	} else if resolved := reg.resolveContent(mt.Schema); len(resolved) > 0 {
		entry["schema"] = resolved
	}
	if item := reg.resolveContent(mt.ItemSchema); len(item) > 0 {
		if reg.itemSchemas() {
			entry["itemSchema"] = item
		} else if _, hasSchema := entry["schema"]; !hasSchema {
			entry["schema"] = map[string]any{schemaKeyType: schemaTypeArray, schemaKeyItems: item}
		}
	}
	if ex := reg.exampleObjects(mt.Examples); len(ex) > 0 {
		entry["examples"] = ex
	} else if mt.Example != nil {
		entry["example"] = mt.Example
	}
	return entry
}

// exampleObjects makes every entry of an examples map an Example Object of the document's dialect, wrapping bare values.
func (reg *schemaRegistry) exampleObjects(examples map[string]any) map[string]any {
	return exampleObjectsOf(examples, reg != nil && reg.dialect.since(release32))
}

// exampleObjects makes every entry of an examples map an OpenAPI 3.0 or 3.1 Example Object, wrapping bare values.
func exampleObjects(examples map[string]any) map[string]any {
	return exampleObjectsOf(examples, false)
}

// exampleObjectsOf makes every entry of an examples map an Example Object, wrapping bare values; dataValues accepts
// the dataValue and serializedValue fields of OpenAPI 3.2.
func exampleObjectsOf(examples map[string]any, dataValues bool) map[string]any { //nolint:revive // flag-parameter: dataValues is a property of the dialect, not control flow
	if len(examples) == 0 {
		return nil
	}
	out := make(map[string]any, len(examples))
	for name, example := range examples {
		if object, ok := asMap(example); ok && isExampleObject(object, dataValues) {
			out[name] = maps.Clone(object)
			continue
		}
		out[name] = map[string]any{"value": example}
	}
	return out
}

func isExampleObject(object map[string]any, dataValues bool) bool { //nolint:revive // flag-parameter: dataValues is a property of the dialect, not control flow
	hasContent := false
	for key := range object {
		switch key {
		case "value", "externalValue", schemaKeyRef:
			hasContent = true
		case "dataValue", "serializedValue":
			if !dataValues {
				return false
			}
			hasContent = true
		case "summary", "description":
		default:
			return false
		}
	}
	return hasContent
}

// sortedKeys returns the keys of m in order, so component names do not change between generations.
func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

func routeMediaTypeContent(content map[string]RouteMediaType, reg *schemaRegistry) map[string]map[string]any {
	if len(content) == 0 {
		return nil
	}
	out := make(map[string]map[string]any, len(content))
	for _, mediaType := range sortedKeys(content) {
		if mediaType == "" {
			continue
		}
		mt := content[mediaType]
		entry := contentEntryFor(mediaType, &mt, reg)
		if own, ok := entry["encoding"].(map[string]any); ok {
			maps.Copy(own, mt.Encoding) // what the route says about a field wins
		} else if len(mt.Encoding) > 0 {
			entry["encoding"] = mt.Encoding
		}
		out[mediaType] = entry
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// convertRouteResponses converts response metadata, falling back to the route's Produces for a media type.
func convertRouteResponses(routeResponses map[string]RouteResponse, fallbackMediaType string, reg *schemaRegistry) map[string]response {
	if len(routeResponses) == 0 {
		return nil
	}
	merged := make(map[string]response, len(routeResponses))
	for _, code := range sortedKeys(routeResponses) {
		resp := routeResponses[code]
		content := routeMediaTypeContent(resp.Content, reg)
		if content == nil {
			mediaTypes := resp.MediaTypes
			if len(mediaTypes) == 0 {
				switch {
				case resp.Schema != nil || resp.SchemaRef != "" || resp.Example != nil || len(resp.Examples) > 0:
					if fallbackMediaType != "" {
						mediaTypes = []string{fallbackMediaType}
					} else {
						mediaTypes = []string{fiber.MIMEApplicationJSON}
					}
				case fallbackMediaType != "" && !statusHasNoBody(code):
					mediaTypes = []string{fallbackMediaType}
				}
			}
			content = mediaTypesToContent(mediaTypes, &RouteMediaType{
				Schema: resp.Schema, SchemaRef: resp.SchemaRef, Example: resp.Example, Examples: resp.Examples,
			}, reg)
		}
		if statusHasNoBody(code) {
			content = nil
		}
		description := resp.Description
		if description == "" {
			description = responseDescription(code)
		}
		merged[code] = response{
			Description: description,
			Content:     content,
			Headers:     resolveHeaderSchemas(resp.Headers, reg),
			Links:       resp.Links,
		}
	}
	return merged
}

func mediaTypesToContent(mediaTypes []string, mt *RouteMediaType, reg *schemaRegistry) map[string]map[string]any {
	if len(mediaTypes) == 0 {
		return nil
	}
	content := make(map[string]map[string]any, len(mediaTypes))
	for _, mediaType := range mediaTypes {
		if mediaType == "" {
			continue
		}
		content[mediaType] = contentEntryFor(mediaType, mt, reg)
	}
	if len(content) == 0 {
		return nil
	}
	return content
}

func buildRequestBody(routeBody *RouteRequestBody, defaultMediaType string, reg *schemaRegistry) *requestBody {
	if routeBody == nil {
		return nil
	}
	content := routeMediaTypeContent(routeBody.Content, reg)
	if content == nil {
		mediaTypes := routeBody.MediaTypes
		if len(mediaTypes) == 0 && defaultMediaType != "" {
			mediaTypes = []string{defaultMediaType}
		}
		content = mediaTypesToContent(mediaTypes, &RouteMediaType{
			Schema: routeBody.Schema, SchemaRef: routeBody.SchemaRef, Example: routeBody.Example, Examples: routeBody.Examples,
		}, reg)
	}
	merged := &requestBody{
		Description: routeBody.Description,
		Required:    routeBody.Required,
		Content:     content,
	}
	if len(merged.Content) == 0 {
		return nil
	}
	return merged
}

func defaultResponseForMethod(method, mediaType string) (string, response) {
	status := "200"
	description := "OK"

	if method == fiber.MethodDelete {
		status = "204"
		description = "No Content"
	}

	resp := response{Description: description}
	if mediaType != "" && status != "204" {
		resp.Content = map[string]map[string]any{
			mediaType: {},
		}
	}
	return status, resp
}

func resolveHeaderSchemas(headers map[string]any, reg *schemaRegistry) map[string]any {
	if len(headers) == 0 {
		return headers
	}
	resolved := make(map[string]any, len(headers))
	for _, name := range sortedKeys(headers) {
		raw := headers[name]
		header, ok := asMap(raw)
		if !ok {
			resolved[name] = raw
			continue
		}
		if schema, ok := header["schema"]; ok {
			if _, isMap := asMap(schema); !isMap {
				header = maps.Clone(header)
				header["schema"] = reg.resolve(schema)
			}
		}
		resolved[name] = header
	}
	return resolved
}
