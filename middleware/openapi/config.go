package openapi

import (
	"cmp"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/openapi/internal/deepcopy"
	"github.com/gofiber/utils/v2"
)

const (
	// versionOpenAPI31 is the OpenAPIVersion used when Config leaves it empty.
	versionOpenAPI31 = "3.1.0"
	// defaultTitle is the title of a document that neither the config nor the app names.
	defaultTitle = "Fiber API"
	// defaultErrorProduces is the ErrorProduces of ConfigDefault, unless the application changed it.
	defaultErrorProduces = fiber.MIMETextPlainCharsetUTF8
)

// Contact holds contact information for the exposed API.
type Contact struct {
	Name  string `json:"name,omitempty"`
	URL   string `json:"url,omitempty"`
	Email string `json:"email,omitempty"`
}

// License holds license information for the exposed API.
type License struct {
	Name string `json:"name"`
	// Identifier is an SPDX license expression (OpenAPI 3.1+); exclusive with URL.
	Identifier string `json:"identifier,omitempty"`
	URL        string `json:"url,omitempty"`
}

// Server represents a server hosting the API.
type Server struct {
	Variables   map[string]ServerVariable `json:"variables,omitempty"`
	URL         string                    `json:"url"`
	Description string                    `json:"description,omitempty"`
	// Name uniquely refers to the host (OpenAPI 3.2+).
	Name string `json:"name,omitempty"`
}

// ServerVariable describes a single variable for server URL template substitution.
type ServerVariable struct {
	Default     string   `json:"default"`
	Description string   `json:"description,omitempty"`
	Enum        []string `json:"enum,omitempty"`
}

// Tag adds metadata to a single tag used by operations.
type Tag struct {
	ExternalDocs *ExternalDocs `json:"externalDocs,omitempty"` //nolint:tagliatelle // OpenAPI spec uses camelCase
	Name         string        `json:"name"`
	Description  string        `json:"description,omitempty"`
	// Summary is a short summary of the tag (OpenAPI 3.2+).
	Summary string `json:"summary,omitempty"`
	// Parent is the name of the tag this one is nested in (OpenAPI 3.2+).
	Parent string `json:"parent,omitempty"`
	// Kind classifies the tag, for example "nav", "badge" or "audience" (OpenAPI 3.2+).
	Kind string `json:"kind,omitempty"`
}

// PathItem holds the fields a Path Item carries beside its operations, shared by every method of the path.
type PathItem struct {
	// Summary is a short summary of the path.
	Summary string
	// Description describes the path.
	Description string
	// Parameters apply to every operation of the path. In a 3.2 document, a query parameter that conflicts with an
	// operation's querystring parameter moves from the path item into the path's other operations.
	Parameters []RouteParameter
}

// Defaults documents every route whose path starts with PathPrefix. A route's own documentation wins:
// Tags apply to a route without tags, and Parameters and Responses only fill in what the route does not declare.
type Defaults struct {
	// Responses are added for the statuses a route does not declare, keyed by status; 0 is the default response.
	Responses map[int]RouteResponse
	// PathPrefix selects the routes by their registered path, at a segment boundary; "" or "/" selects all.
	PathPrefix string
	// Tags tag a route that has none, replacing the tag derived from its group.
	Tags []string
	// Security is the requirement of a route that sets none and that no recognized authentication middleware
	// covers; an empty non-nil list documents it as public (`security: []`).
	Security []map[string][]string
	// Parameters are added to a route that does not declare a parameter of the same name and location.
	Parameters []RouteParameter
}

// MiddlewareDoc documents a middleware of your own. Handler is one instance of the middleware: every handler
// built by the same constructor is recognized, the way Fiber's own middleware is, so each constructor takes one entry.
type MiddlewareDoc struct {
	// Handler is an instance of the middleware, as returned by its constructor.
	Handler fiber.Handler
	// SecuritySchemes are declared under components.securitySchemes when a route the middleware covers is documented.
	SecuritySchemes map[string]any
	// Security is the requirement the middleware adds: scheme name to scopes. It joins the requirement of any
	// authentication middleware chained with it. An explicit Security(...) on a route replaces it, and with it the
	// entry's SecuritySchemes and its 401 and 403 Responses; the rest of the entry is still documented.
	Security map[string][]string
	// Responses are documented on a route the middleware covers, keyed by status (0 is the default response), unless
	// the route declares the status; they replace what a recognized middleware documents for the same status.
	Responses map[int]RouteResponse
	// ResponseHeaders are added to every response of a route the middleware covers, keyed by header name.
	ResponseHeaders map[string]any
	// Name identifies the middleware to Config.InferMiddleware.
	Name string
	// Parameters are added to a route the middleware covers.
	Parameters []RouteParameter
}

// APIKeyLookup says where the keyauth middleware reads its key from, as its KeyLookup does.
type APIKeyLookup struct {
	// In is "header", "query" or "cookie".
	In string
	// Name is the header, query parameter or cookie name.
	Name string
}

// ExternalDocs references external documentation for the API.
type ExternalDocs struct {
	Description string `json:"description,omitempty"`
	URL         string `json:"url"`
}

// RateLimitHeaders names the headers the limiter middleware sets on a response.
type RateLimitHeaders struct {
	Limit     string
	Remaining string
	Reset     string
}

// The names of the middleware Fiber recognizes, as Config.InferMiddleware receives them.
const (
	MiddlewareKeyAuth      = "keyauth"
	MiddlewareBasicAuth    = "basicauth"
	MiddlewareJWT          = "jwt"
	MiddlewareCSRF         = "csrf"
	MiddlewareRequestID    = "requestid"
	MiddlewareLimiter      = "limiter"
	MiddlewareETag         = "etag"
	MiddlewareCache        = "cache"
	MiddlewareTimeout      = "timeout"
	MiddlewareIdempotency  = "idempotency"
	MiddlewareResponseTime = "responsetime"
	MiddlewareCORS         = "cors"
	MiddlewareCompress     = "compress"
	MiddlewareRecover      = "recover"
	MiddlewareSession      = "session"
	MiddlewareHealthcheck  = "healthcheck"
	MiddlewareEarlyData    = "earlydata"
	MiddlewareIPFilter     = "ipfilter"
	MiddlewareDeprecation  = "deprecation"
	MiddlewarePaginate     = "paginate"
)

// Config defines the config for middleware.
type Config struct {
	// ErrorSchema is the schema, or a Go value reflected into one, documented for error responses. Optional. Default: nil
	ErrorSchema any

	// ExternalDocs references external documentation for the API. Optional. Default: nil
	ExternalDocs *ExternalDocs

	// Filter keeps a route in the document when it returns true, so one app can serve several documents. It runs
	// on a copy of each route and must not modify it. Optional. Default: nil, which documents every route
	Filter func(route *fiber.Route) bool

	// Transform edits the finished document, given as a generic map, before it is encoded; return an error to
	// fail the request. It runs on a fresh copy for every build. Optional. Default: nil
	Transform func(document map[string]any) error

	// InferMiddleware returns false to stop documenting a recognized middleware (one of the Middleware*
	// names) on a route, for a middleware whose Next skips that route or that you chose not to document.
	// Optional. Default: nil, which documents every recognized middleware
	InferMiddleware func(route *fiber.Route, name string) bool

	// InferParameter returns false to leave out a parameter that Learn saw a handler read by name, such as a header for
	// debugging. in is ParamInQuery, ParamInHeader, ParamInCookie, or "form" for a form field. route is the documented
	// one, also if a Use handler in front of it reads the value. Give the config to Learn as well if a handler takes names
	// from the request. Optional. Default: nil, which documents every name that is learned
	InferParameter func(route *fiber.Route, in ParamLocation, name string) bool

	// InferKey returns false to leave out a key of the maps that Learn saw a route answer with, at any depth. Give the
	// config to Learn as well if clients can choose keys, so that what this refuses does not count toward the limits of a
	// response. Optional. Default: nil, which documents every key that looks like the name of a field
	InferKey func(route *fiber.Route, key string) bool

	// KeyAuthLookup documents every keyauth middleware as an apiKey scheme that is read from here, whatever its
	// extractor reads. Optional. Default: nil, which documents each as it is configured
	KeyAuthLookup *APIKeyLookup

	// SessionLookup says where every session middleware keeps the session ID: In is "cookie" or "header" and Name its
	// name. Optional. Default: nil, which documents each as it is configured
	SessionLookup *APIKeyLookup

	// HealthcheckProduces is the media type of the answer of the healthcheck middleware, which depends on its
	// ResponseFormat: "text/plain; charset=utf-8", "application/json", "application/xml", "application/msgpack" or
	// "application/cbor". Optional. Default: the middleware's own, else "text/plain; charset=utf-8"
	HealthcheckProduces string

	// Extensions are "x-" fields added to the document root. Optional. Default: nil
	Extensions map[string]any

	// InfoExtensions are "x-" fields added to the info object. Optional. Default: nil
	InfoExtensions map[string]any

	// PathItems add summary, description and parameters to a Path Item, keyed by its OpenAPI path ("/users/{id}"). Optional. Default: nil
	PathItems map[string]PathItem

	// Defaults document the routes under a path prefix; the first entry that selects a route wins for what it sets. Optional. Default: nil
	Defaults []Defaults

	// Middleware documents middleware of your own. Optional. Default: nil
	Middleware []MiddlewareDoc

	// OAuth2RedirectPath is the route where the OAuth2 redirect page of Swagger UI is served, for the
	// authorization code flow; Swagger UI is pointed at it. Optional. Default: "", which serves none
	OAuth2RedirectPath string

	// SwaggerOptions holds extra options merged into the SwaggerUIBundle call. Optional. Default: nil
	SwaggerOptions map[string]any

	// Components holds reusable definitions emitted under "components". Optional. Default: nil
	Components map[string]any

	// SecuritySchemes holds scheme definitions emitted under "components.securitySchemes". Optional. Default: nil
	SecuritySchemes map[string]any

	// Webhooks maps a name to a Path Item object. OpenAPI 3.1+ only. Optional. Default: nil
	Webhooks map[string]any

	// Next defines a function to skip this middleware when returned true. Optional. Default: nil
	Next func(c fiber.Ctx) bool

	// Contact holds contact information for the exposed API. Optional. Default: nil
	Contact *Contact

	// License holds license information for the exposed API. Optional. Default: nil
	License *License

	// RateLimitHeaders names the headers the limiter sets; empty fields keep their default. Optional. Default: X-RateLimit-Limit, X-RateLimit-Remaining, X-RateLimit-Reset
	RateLimitHeaders RateLimitHeaders

	// TermsOfService is a URL to the Terms of Service for the API. Optional. Default: ""
	TermsOfService string

	// Summary is a short summary of the API (info.summary). OpenAPI 3.1+ only. Optional. Default: ""
	Summary string

	// JSONSchemaDialect sets the default JSON Schema dialect. OpenAPI 3.1+ only. Optional. Default: ""
	JSONSchemaDialect string

	// Self is the document's self-assigned URI ("$self"). OpenAPI 3.2+ only. Optional. Default: ""
	Self string

	// ServerURL is the server URL used in the generated specification. Optional. Default: ""
	ServerURL string

	// OpenAPIVersion selects any 3.0.x, 3.1.x or 3.2.x release, written as given; New panics on anything else. Optional. Default: "3.1.0"
	OpenAPIVersion string

	// SwaggerPresetURL is the preset script URL; empty selects the default, never omits it. Optional. Default: "https://unpkg.com/swagger-ui-dist@5.36.0/swagger-ui-standalone-preset.js"
	SwaggerPresetURL string

	// Title is the title for the generated OpenAPI specification. Optional. Default: the AppName of the app, else "Fiber API"
	Title string

	// Version is the version for the generated OpenAPI specification. Optional. Default: "1.0.0"
	Version string

	// Description is the description for the generated OpenAPI specification. Optional. Default: ""
	Description string

	// SwaggerBundleURL is the script URL used by the generated Swagger UI page. Optional. Default: "https://unpkg.com/swagger-ui-dist@5.36.0/swagger-ui-bundle.js"
	SwaggerBundleURL string

	// Path is the route where the specification will be served. Optional. Default: "/openapi.json"
	Path string

	// UIPath is the route where the Swagger UI page will be served. Optional. Default: "/swagger"
	UIPath string

	// SwaggerStylesURL is the stylesheet URL used by the generated Swagger UI page. Optional. Default: "https://unpkg.com/swagger-ui-dist@5.36.0/swagger-ui.css"
	SwaggerStylesURL string

	// TypeSchemas gives a Go type the schema you choose, written inline wherever the type is used: a generic
	// map, or a Go value or its reflect.Type, reflected like any model. It wins over a SchemaProvider, and serves
	// types you cannot add a method to, such as time.Duration or a decimal of another package. Optional. Default: nil
	TypeSchemas map[reflect.Type]any

	// SchemaName names the component of a model type; return "" to keep the default (the type's name, then
	// qualified by its package, then numbered on a clash). A chosen name is numbered on a clash and restricted
	// to the characters a component name may have. Optional. Default: nil
	SchemaName func(t reflect.Type) string

	// DefaultProduces is the response media type documented when a response declares none. Optional. Default: "application/json"
	DefaultProduces string

	// DefaultConsumes is the request media type documented when a body declares none. Optional. Default: "application/json"
	DefaultConsumes string

	// ErrorProduces is the media type of error handler responses. Optional. Default: "text/plain; charset=utf-8", or "application/json" when ErrorSchema is set
	ErrorProduces string

	// RequestIDHeader is the header the requestid middleware sets, documented on routes it covers. Optional. Default: the middleware's own, else "X-Request-ID"
	RequestIDHeader string

	// CacheHeader is the header the cache middleware sets, documented on routes it covers. Optional. Default: the middleware's own, else "X-Cache"
	CacheHeader string

	// CSRFHeader is the header the csrf middleware reads its token from, documented on unsafe operations it covers. Optional. Default: the middleware's own, else "X-Csrf-Token"
	CSRFHeader string

	// IdempotencyKeyHeader is the header the idempotency middleware reads its key from, documented on unsafe operations it covers. Optional. Default: the middleware's own, else "Idempotency-Key"
	IdempotencyKeyHeader string

	// ResponseTimeHeader is the header the responsetime middleware sets, documented on routes it covers. Optional. Default: the middleware's own, else "X-Response-Time"
	ResponseTimeHeader string

	// Tags lists top-level tag definitions (with descriptions) used by operations. Optional. Default: nil
	Tags []Tag

	// Security lists document-level requirements, combined with OR semantics; an empty non-nil list is written as `security: []`. Optional. Default: nil
	Security []map[string][]string

	// Servers lists the servers hosting the API; it takes precedence over ServerURL. Optional. Default: nil
	Servers []Server

	// ProblemDetails documents error responses as RFC 9457 problem details: an unset ErrorSchema becomes Problem{} and
	// an unset ErrorProduces "application/problem+json". It documents what ProblemErrorHandler writes. If that is the
	// app's ErrorHandler, it is on automatically, unless ErrorSchema or ErrorProduces is set. Optional. Default: false
	ProblemDetails bool

	// DisableDefaultMediaTypes stops filling in unset DefaultProduces, DefaultConsumes and ErrorProduces. Optional. Default: false
	DisableDefaultMediaTypes bool

	// DisableMiddlewareInference stops documenting what recognized middleware on a route's path adds. Optional. Default: false
	DisableMiddlewareInference bool

	// DisableValidationResponses stops documenting the 400 a configured StructValidator makes possible; a typed route,
	// and a route whose handlers bind with auto handling, still document the 400 they answer to a request that does
	// not bind. Optional. Default: false
	DisableValidationResponses bool

	// DisableRateLimitHeaders stops documenting the limiter headers on 2xx responses and Retry-After on the 429 (the 429 stays). The DisableHeaders of a limiter does the same for its routes. Optional. Default: false
	DisableRateLimitHeaders bool

	// DisableGroupTags stops tagging untagged routes, with their group's name or as DisablePathTags describes. Optional. Default: false
	DisableGroupTags bool

	// DisablePathTags stops tagging untagged routes outside of a named group with the segment of their path that they
	// share with another operation. Optional. Default: false
	DisablePathTags bool

	// DisableHandlerSummaries stops deriving a missing summary from the handler name. Optional. Default: false
	DisableHandlerSummaries bool

	// DisableUI serves no documentation page, only the document. Optional. Default: false
	DisableUI bool

	// errorsOfApp is set when the config leaves the format of errors to the app that serves the document: see forApp.
	errorsOfApp bool

	// DocumentGetBodies documents the request body of a GET or HEAD route, which has no defined meaning
	// (RFC 9110) and is left out by default. TRACE never has one. Optional. Default: false
	DocumentGetBodies bool
}

// ConfigDefault is the default config.
var ConfigDefault = Config{
	Next:             nil,
	Version:          "1.0.0",
	Description:      "",
	ServerURL:        "",
	Path:             "/openapi.json",
	UIPath:           "/swagger",
	SwaggerStylesURL: "https://unpkg.com/swagger-ui-dist@5.36.0/swagger-ui.css",
	SwaggerBundleURL: "https://unpkg.com/swagger-ui-dist@5.36.0/swagger-ui-bundle.js",
	SwaggerPresetURL: "https://unpkg.com/swagger-ui-dist@5.36.0/swagger-ui-standalone-preset.js",

	SwaggerOptions:             nil,
	OpenAPIVersion:             versionOpenAPI31,
	DefaultProduces:            fiber.MIMEApplicationJSON,
	DefaultConsumes:            fiber.MIMEApplicationJSON,
	ErrorProduces:              defaultErrorProduces,
	DisableGroupTags:           false,
	DisablePathTags:            false,
	DisableHandlerSummaries:    false,
	DisableDefaultMediaTypes:   false,
	DisableMiddlewareInference: false,
	DisableValidationResponses: false,
	RateLimitHeaders: RateLimitHeaders{
		Limit:     "X-RateLimit-Limit",
		Remaining: "X-RateLimit-Remaining",
		Reset:     "X-RateLimit-Reset",
	},
	DisableRateLimitHeaders: false,
}

// defaultAssetIntegrity holds the SRI hash of each default UI asset; an asset from any other URL loads without one.
var defaultAssetIntegrity = map[string]string{
	"https://unpkg.com/swagger-ui-dist@5.36.0/swagger-ui.css":                  "sha384-z/AtSaOHGn5MJ5auAHXUypohywlIWLBZo1jeGmhdpVIbCnFhxAH92cwdV41oyINc",
	"https://unpkg.com/swagger-ui-dist@5.36.0/swagger-ui-bundle.js":            "sha384-fUpRgC19yPykTqzdrUbdAg8NTiu16NEKf9U12J+IJWCg8/1mEI8f2+PEIz60Wyd+",
	"https://unpkg.com/swagger-ui-dist@5.36.0/swagger-ui-standalone-preset.js": "sha384-My2aDM4r2Mbm3ybHcubKm9O9U8FEjvF/O5nGvE9YK5dzqOTbWEKa79RPJ1krdMaF",
}

func defaultAsset(url *string, defaultURL string) {
	if *url == "" {
		*url = defaultURL
	}
}

// leavesErrors reports whether a config leaves the format of errors to the app. It looks at the config before the
// defaults are filled in. A changed ErrorProduces in ConfigDefault counts as a choice of format.
func (cfg *Config) leavesErrors() bool {
	return !cfg.ProblemDetails && cfg.ErrorSchema == nil && cfg.ErrorProduces == "" && ConfigDefault.ErrorProduces == defaultErrorProduces
}

// forApp returns the config with what it leaves to the app filled in: the name of the app as the title, and problem
// details as the error format if the app uses ProblemErrorHandler.
func (cfg *Config) forApp(app *fiber.App) *Config {
	appCfg := app.Config()
	own := *cfg
	own.Title = cmp.Or(own.Title, appCfg.AppName, defaultTitle)
	own.errorsOfApp = own.errorsOfApp && funcName(appCfg.ErrorHandler) == funcName(ProblemErrorHandler)
	if own.errorsOfApp {
		own.ProblemDetails, own.ErrorSchema, own.ErrorProduces = true, Problem{}, MIMEApplicationProblemJSON
	}
	if store := learnedStoreOf(app); store != nil && store.inferParameter != nil {
		// What a Use handler reads is stored for all routes behind it, also for those that the config of Learn refuses it for.
		own.InferParameter = func(route *fiber.Route, in ParamLocation, name string) bool {
			return store.inferParameter(route, in, name) && (cfg.InferParameter == nil || cfg.InferParameter(route, in, name))
		}
	}
	return &own
}

func configDefault(config ...Config) Config {
	if len(config) < 1 {
		cfg := ConfigDefault
		// ProblemDetails is only turned into a schema and a media type below, so here it is left to the app as well.
		cfg.errorsOfApp = cfg.ErrorSchema == nil && cfg.ErrorProduces == defaultErrorProduces
		return cfg
	}

	cfg := config[0]
	cfg.errorsOfApp = cfg.leavesErrors()

	if cfg.Next == nil {
		cfg.Next = ConfigDefault.Next
	}
	if cfg.Title == "" {
		cfg.Title = ConfigDefault.Title
	}
	if cfg.Version == "" {
		cfg.Version = ConfigDefault.Version
	}
	if cfg.Path == "" {
		cfg.Path = ConfigDefault.Path
	}
	if cfg.RequestIDHeader == "" {
		cfg.RequestIDHeader = ConfigDefault.RequestIDHeader
	}
	if cfg.CacheHeader == "" {
		cfg.CacheHeader = ConfigDefault.CacheHeader
	}
	if cfg.CSRFHeader == "" {
		cfg.CSRFHeader = ConfigDefault.CSRFHeader
	}
	if cfg.HealthcheckProduces == "" {
		cfg.HealthcheckProduces = ConfigDefault.HealthcheckProduces
	}
	if cfg.IdempotencyKeyHeader == "" {
		cfg.IdempotencyKeyHeader = ConfigDefault.IdempotencyKeyHeader
	}
	if cfg.ResponseTimeHeader == "" {
		cfg.ResponseTimeHeader = ConfigDefault.ResponseTimeHeader
	}
	if cfg.RateLimitHeaders.Limit == "" {
		cfg.RateLimitHeaders.Limit = ConfigDefault.RateLimitHeaders.Limit
	}
	if cfg.RateLimitHeaders.Remaining == "" {
		cfg.RateLimitHeaders.Remaining = ConfigDefault.RateLimitHeaders.Remaining
	}
	if cfg.RateLimitHeaders.Reset == "" {
		cfg.RateLimitHeaders.Reset = ConfigDefault.RateLimitHeaders.Reset
	}
	if cfg.UIPath == "" {
		cfg.UIPath = ConfigDefault.UIPath
	}
	defaultAsset(&cfg.SwaggerStylesURL, ConfigDefault.SwaggerStylesURL)
	defaultAsset(&cfg.SwaggerBundleURL, ConfigDefault.SwaggerBundleURL)
	defaultAsset(&cfg.SwaggerPresetURL, ConfigDefault.SwaggerPresetURL)
	cloneExtensions(&cfg)
	cfg.SwaggerOptions = deepcopy.Map(cfg.SwaggerOptions)
	cfg.Components = deepcopy.Map(cfg.Components)
	cfg.SecuritySchemes = deepcopy.Map(cfg.SecuritySchemes)
	cfg.Webhooks = deepcopy.Map(cfg.Webhooks)
	cfg.Servers = slices.Clone(cfg.Servers)
	for i := range cfg.Servers {
		if variables := cfg.Servers[i].Variables; variables != nil {
			cloned := make(map[string]ServerVariable, len(variables))
			for name, variable := range variables {
				variable.Enum = slices.Clone(variable.Enum)
				cloned[name] = variable
			}
			cfg.Servers[i].Variables = cloned
		}
	}
	cfg.Tags = slices.Clone(cfg.Tags)
	for i := range cfg.Tags {
		if cfg.Tags[i].ExternalDocs != nil {
			docs := *cfg.Tags[i].ExternalDocs
			cfg.Tags[i].ExternalDocs = &docs
		}
	}
	cfg.Security = deepcopy.Security(cfg.Security)
	if cfg.Contact != nil {
		contact := *cfg.Contact
		cfg.Contact = &contact
	}
	if cfg.License != nil {
		license := *cfg.License
		cfg.License = &license
	}
	if cfg.ExternalDocs != nil {
		docs := *cfg.ExternalDocs
		cfg.ExternalDocs = &docs
	}
	if cfg.OpenAPIVersion == "" {
		cfg.OpenAPIVersion = ConfigDefault.OpenAPIVersion
	}
	if cfg.ProblemDetails {
		if cfg.ErrorSchema == nil {
			cfg.ErrorSchema = Problem{}
		}
		if cfg.ErrorProduces == "" {
			cfg.ErrorProduces = MIMEApplicationProblemJSON
		}
	}
	if !cfg.DisableDefaultMediaTypes {
		if cfg.DefaultProduces == "" {
			cfg.DefaultProduces = ConfigDefault.DefaultProduces
		}
		if cfg.DefaultConsumes == "" {
			cfg.DefaultConsumes = ConfigDefault.DefaultConsumes
		}
		if cfg.ErrorProduces == "" {
			// The default error handler writes text; a schema only makes sense as JSON.
			cfg.ErrorProduces = ConfigDefault.ErrorProduces
			if cfg.ErrorSchema != nil {
				cfg.ErrorProduces = fiber.MIMEApplicationJSON
			}
		}
	}
	if schema, ok := asMap(cfg.ErrorSchema); ok {
		cfg.ErrorSchema = deepcopy.Map(schema)
	}
	if _, ok := parseVersion(cfg.OpenAPIVersion); !ok {
		panic("openapi: OpenAPIVersion must be a 3.0.x, 3.1.x or 3.2.x release, got " + strconv.Quote(cfg.OpenAPIVersion))
	}
	validateServers(cfg.Servers)
	validateDocs(&cfg)
	if utils.EqualFold(utils.TrimRight(normalizedPath(cfg.Path), '/'), utils.TrimRight(normalizedPath(cfg.UIPath), '/')) {
		panic("openapi: Path and UIPath must differ: " + cfg.Path)
	}
	if cfg.OAuth2RedirectPath != "" {
		redirect := utils.TrimRight(normalizedPath(cfg.OAuth2RedirectPath), '/')
		for _, other := range []string{cfg.Path, cfg.UIPath} {
			if utils.EqualFold(redirect, utils.TrimRight(normalizedPath(other), '/')) {
				panic("openapi: OAuth2RedirectPath must differ from Path and UIPath: " + cfg.OAuth2RedirectPath)
			}
		}
	}
	return cfg
}

// cloneAny returns a deep copy of v, or v itself when the copy is not of v's type.
func cloneAny[T any](v T) T {
	if cloned, ok := deepcopy.Value(v).(T); ok {
		return cloned
	}
	return v
}

// cloneExtensions detaches the reference-typed fields added for the features beyond the document metadata
// from the caller's config, and rejects what could only produce an invalid document.
func cloneExtensions(cfg *Config) {
	cfg.Extensions = deepcopy.Map(cfg.Extensions)
	cfg.InfoExtensions = deepcopy.Map(cfg.InfoExtensions)
	for _, extensions := range []map[string]any{cfg.Extensions, cfg.InfoExtensions} {
		for key := range extensions {
			if !strings.HasPrefix(key, "x-") {
				panic("openapi: an extension key must start with \"x-\": " + strconv.Quote(key))
			}
		}
	}
	declared := make(map[string]struct{}, len(cfg.Tags))
	for i := range cfg.Tags {
		declared[cfg.Tags[i].Name] = struct{}{}
	}
	parents := make(map[string]string, len(cfg.Tags))
	for i := range cfg.Tags {
		parent := cfg.Tags[i].Parent
		if _, known := declared[parent]; parent != "" && (!known || parent == cfg.Tags[i].Name) {
			panic("openapi: the parent " + strconv.Quote(parent) + " of tag " + strconv.Quote(cfg.Tags[i].Name) + " must be another tag of Tags")
		}
		parents[cfg.Tags[i].Name] = parent
	}
	// OpenAPI forbids a circular parent chain, however long.
	for i := range cfg.Tags {
		seen := map[string]bool{cfg.Tags[i].Name: true}
		for parent := parents[cfg.Tags[i].Name]; parent != ""; parent = parents[parent] {
			if seen[parent] {
				panic("openapi: the parents of tag " + strconv.Quote(cfg.Tags[i].Name) + " lead back to " + strconv.Quote(parent))
			}
			seen[parent] = true
		}
	}
	if len(cfg.TypeSchemas) > 0 {
		schemas := make(map[reflect.Type]any, len(cfg.TypeSchemas))
		for t, schema := range cfg.TypeSchemas {
			if t == nil {
				panic("openapi: TypeSchemas needs a type for every schema")
			}
			schemas[t] = deepcopy.Value(schema)
		}
		cfg.TypeSchemas = schemas
	}
	cfg.PathItems = cloneAny(cfg.PathItems)
	cfg.Defaults = cloneAny(cfg.Defaults)
	if len(cfg.Middleware) > maxCustomMiddleware {
		panic("openapi: Middleware holds at most " + strconv.Itoa(maxCustomMiddleware) + " entries")
	}
	sites := make(map[codeSite]int, len(cfg.Middleware))
	for i := range cfg.Middleware {
		if cfg.Middleware[i].Handler == nil {
			panic("openapi: Middleware[" + strconv.Itoa(i) + "].Handler is required")
		}
		// Every handler of a constructor is recognized as the same middleware, so a second entry for it could
		// never document anything. For the same reason, an entry for a group of middleware/combine would
		// document every other group too.
		site := siteOf(cfg.Middleware[i].Handler)
		if _, ok := groupOf(cfg.Middleware[i].Handler, site.file); ok {
			panic("openapi: Middleware[" + strconv.Itoa(i) + "].Handler is a combine group; document the handlers in it instead")
		}
		if site == (codeSite{}) {
			continue
		}
		if first, taken := sites[site]; taken {
			panic("openapi: Middleware[" + strconv.Itoa(i) + "] and Middleware[" + strconv.Itoa(first) +
				"] have handlers built by the same constructor; merge them into one entry")
		}
		sites[site] = i
	}
	original := cfg.Middleware
	cfg.Middleware = cloneAny(original)
	for i := range cfg.Middleware {
		cfg.Middleware[i].Handler = original[i].Handler // a func is shared by the copy
	}
	if cfg.SessionLookup != nil {
		lookup := *cfg.SessionLookup
		cfg.SessionLookup = &lookup
		if lookup.In != locCookie && lookup.In != locHeader {
			panic("openapi: SessionLookup.In must be \"cookie\" or \"header\", got " + strconv.Quote(lookup.In))
		}
		if lookup.Name == "" {
			panic("openapi: SessionLookup.Name is required")
		}
	}
	if cfg.KeyAuthLookup != nil {
		lookup := *cfg.KeyAuthLookup
		cfg.KeyAuthLookup = &lookup
		switch lookup.In {
		case "header", "query", "cookie":
		default:
			panic("openapi: KeyAuthLookup.In must be \"header\", \"query\" or \"cookie\", got " + strconv.Quote(lookup.In))
		}
		if lookup.Name == "" {
			panic("openapi: KeyAuthLookup.Name is required")
		}
	}
}

// validateDocs panics on a response status or a parameter of Defaults, PathItems or Middleware that the route
// helpers would reject: a status is 0 (the default response) or 100-599, and a parameter has a name and a
// location of ParamIn* (an empty one is a query parameter).
func validateDocs(cfg *Config) {
	for i := range cfg.Defaults {
		field := "Defaults[" + strconv.Itoa(i) + "]"
		validateResponseStatuses(field, cfg.Defaults[i].Responses)
		validateDocParameters(field, cfg.Defaults[i].Parameters)
	}
	for _, path := range sortedKeys(cfg.PathItems) {
		validateDocParameters("PathItems["+strconv.Quote(path)+"]", cfg.PathItems[path].Parameters)
	}
	for i := range cfg.Middleware {
		field := "Middleware[" + strconv.Itoa(i) + "]"
		validateResponseStatuses(field, cfg.Middleware[i].Responses)
		validateDocParameters(field, cfg.Middleware[i].Parameters)
	}
}

func validateResponseStatuses(field string, responses map[int]RouteResponse) {
	for status := range responses {
		if status != 0 && (status < 100 || status > 599) {
			panic("openapi: " + field + ".Responses has an invalid status code: " + strconv.Itoa(status))
		}
	}
}

func validateDocParameters(field string, params []RouteParameter) {
	for i := range params {
		param := field + ".Parameters[" + strconv.Itoa(i) + "]"
		if utils.TrimSpace(params[i].Name) == "" {
			panic("openapi: " + param + ".Name is required")
		}
		if location := params[i].In.Normalize(); location != "" && !validParamLocation(location, true) {
			panic("openapi: " + param + ".In is not a parameter location: " + strconv.Quote(string(params[i].In)))
		}
		if location := effectiveLocation(params[i].In); !validParamStyle(location, params[i].Style) {
			panic("openapi: " + param + ".Style " + strconv.Quote(params[i].Style) + " is not allowed for a " + string(location) + " parameter")
		}
	}
}

// validateServers panics on a server the specification would reject.
func validateServers(servers []Server) {
	for i := range servers {
		server := &servers[i]
		if server.URL == "" {
			continue
		}
		for name, variable := range server.Variables {
			// An empty Default is a valid value, but a Go string cannot tell it from a forgotten one: Enum must list it.
			if variable.Default == "" && !slices.Contains(variable.Enum, "") {
				panic("openapi: Servers[" + utils.FormatInt(int64(i)) + "] variable " + name + " needs a Default")
			}
			if len(variable.Enum) > 0 && !slices.Contains(variable.Enum, variable.Default) {
				panic("openapi: Servers[" + utils.FormatInt(int64(i)) + "] variable " + name + ": Default " + variable.Default + " is not in Enum")
			}
		}
		rest := server.URL
		for {
			_, after, found := strings.Cut(rest, "{")
			if !found {
				break
			}
			name, tail, closed := strings.Cut(after, "}")
			if !closed {
				break
			}
			if _, declared := server.Variables[name]; !declared {
				panic("openapi: Servers[" + utils.FormatInt(int64(i)) + "] URL uses {" + name + "} but declares no such variable")
			}
			rest = tail
		}
	}
}

// dialect is what an OpenAPI version permits; callers ask for a capability, not a version number.
type dialect struct {
	minor int
}

const (
	release31 = 1
	release32 = 2
)

func (d dialect) since(release int) bool { return d.minor >= release }

// newDialect reads a version already validated; an unsupported one ranks as 3.0.
func newDialect(version string) dialect {
	minor, _ := parseVersion(version)
	return dialect{minor: minor}
}

func parseVersion(version string) (minor int, ok bool) { //nolint:nonamedreturns // an int and a bool read better named
	major, rest, found := strings.Cut(version, ".")
	if !found || major != "3" {
		return 0, false
	}
	minorText, patch, found := strings.Cut(rest, ".")
	if !found || len(minorText) != 1 || minorText[0] > '2' || !isASCIIDigit(minorText[0]) || patch == "" {
		return 0, false
	}
	for i := 0; i < len(patch); i++ {
		if !isASCIIDigit(patch[i]) {
			return 0, false
		}
	}
	return int(minorText[0] - '0'), true
}

func (d dialect) hasQueryMethod() bool { return d.since(release32) }

func (d dialect) hasQuerystringLocation() bool { return d.since(release32) }

func (d dialect) hasCookieStyle() bool { return d.since(release32) }

func (d dialect) hasServerName() bool { return d.since(release32) }

// hasTagMetadata reports whether a Tag Object may carry a summary, a parent and a kind (3.2+).
func (d dialect) hasTagMetadata() bool { return d.since(release32) }

// hasAdditionalOperations reports whether a Path Item may carry operations for custom methods (3.2+).
func (d dialect) hasAdditionalOperations() bool { return d.since(release32) }

// hasItemSchema reports whether a Media Type Object may describe the items of a sequential media type (3.2+).
func (d dialect) hasItemSchema() bool { return d.since(release32) }

func (d dialect) hasSelf() bool { return d.since(release32) }

// hasJSONSchemaDialect reports whether the document aligns with JSON Schema 2020-12 (3.1+).
func (d dialect) hasJSONSchemaDialect() bool { return d.since(release31) }

// license trims a License Object to what the dialect allows: identifier or url, never both. 3.1+ keeps the
// identifier when both are set and the url when it is the only one; older versions have no identifier.
func (d dialect) license(license License) License {
	if d.hasJSONSchemaDialect() {
		if license.Identifier != "" {
			license.URL = ""
		}
	} else {
		license.Identifier = ""
	}
	return license
}

// nullable returns a copy of a property schema that also accepts null, spelled the dialect's way.
// A schema with no type (a $ref or composition) takes an anyOf with a null-only branch.
func (d dialect) nullable(schema map[string]any) map[string]any {
	schema = maps.Clone(schema)
	null := map[string]any{schemaKeyType: schemaTypeNull}
	if !d.hasJSONSchemaDialect() {
		null = map[string]any{schemaKeyType: schemaTypeObject, "nullable": true, schemaKeyEnum: []any{nil}}
	}
	if _, constant := schema[schemaKeyConst]; constant {
		// A const rejects null whatever the type says, so the whole constrained schema becomes one branch.
		return map[string]any{schemaKeyAnyOf: []any{schema, null}}
	}
	if enum, ok := enumValues(schema[schemaKeyEnum]); ok && !slices.Contains(enum, nil) {
		schema[schemaKeyEnum] = append(enum, nil)
	}
	if d.hasJSONSchemaDialect() {
		switch typ := schema[schemaKeyType].(type) {
		case string:
			if typ != schemaTypeNull {
				schema[schemaKeyType] = []any{typ, schemaTypeNull}
			}
			return schema
		default:
			if types, ok := listOf(typ); ok {
				schema[schemaKeyType] = appendNullType(types)
				return schema
			}
		}
	} else if _, typed := schema[schemaKeyType]; typed {
		schema["nullable"] = true
		return schema
	}

	if target, isRef := schema[schemaKeyRef].(string); isRef {
		delete(schema, schemaKeyRef)
		schema[schemaKeyAnyOf] = []any{map[string]any{schemaKeyRef: target}, null}
		return schema
	}
	for _, keyword := range [...]string{schemaKeyAllOf, schemaKeyAnyOf, schemaKeyOneOf} {
		if _, composed := schema[keyword]; composed {
			return map[string]any{schemaKeyAnyOf: []any{schema, null}}
		}
	}
	return schema
}

func appendNullType(types []any) []any {
	if slices.Contains(types, any(schemaTypeNull)) {
		return types
	}
	return append(types, schemaTypeNull)
}

func enumValues(enum any) ([]any, bool) {
	if values, ok := enum.([]any); ok {
		return slices.Clone(values), true
	}
	list := reflect.ValueOf(enum)
	if !list.IsValid() || list.Kind() != reflect.Slice {
		return nil, false
	}
	values := make([]any, list.Len())
	for i := range values {
		values[i] = list.Index(i).Interface()
	}
	return values, true
}
