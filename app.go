// ⚡️ Fiber is an Express inspired web framework written in Go with ☕️
// 🤖 GitHub Repository: https://github.com/gofiber/fiber
// 📌 API Documentation: https://docs.gofiber.io

// Package fiber is an Express inspired web framework built on top of Fasthttp,
// the fastest HTTP engine for Go. Designed to ease things up for fast
// development with zero memory allocation and performance in mind.
package fiber

import (
	"bufio"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/binder"
	"github.com/gofiber/fiber/v3/internal/errorreplay"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/filestream"
	"github.com/gofiber/fiber/v3/internal/finish"
	"github.com/gofiber/fiber/v3/internal/freshness"
	"github.com/gofiber/fiber/v3/internal/httpbridge"
	"github.com/gofiber/fiber/v3/internal/iprange"
	"github.com/gofiber/fiber/v3/internal/logtemplate"
	"github.com/gofiber/fiber/v3/internal/memconn"
	"github.com/gofiber/fiber/v3/internal/nilerror"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/gofiber/fiber/v3/log"
)

// Version of current fiber package
const Version = "3.8.0"

// Handler defines a function to serve HTTP requests.
type Handler = func(Ctx) error

// Map is a shortcut for map[string]any, useful for JSON returns
type Map map[string]any

// ErrorHandler defines a function that will process all errors
// returned from any handlers in the stack
//
//	cfg := fiber.Config{}
//	cfg.ErrorHandler = func(c Ctx, err error) error {
//	 code := StatusInternalServerError
//	 var e *fiber.Error
//	 matched := errors.As(err, &e)
//	 if matched && e != nil {
//	   code = e.Code
//	 }
//	 message := utils.StatusMessage(code)
//	 if err != nil && !(matched && e == nil) {
//	   message = err.Error()
//	 }
//	 c.Set(HeaderContentType, MIMETextPlainCharsetUTF8)
//	 return c.Status(code).SendString(message)
//	}
//	app := fiber.New(cfg)
type ErrorHandler = func(Ctx, error) error

// Error represents an error that occurred while handling a request.
type Error struct {
	Message string `json:"message"`
	Code    int    `json:"code"`
}

// App denotes the Fiber application.
// App is safe for concurrent use, except for route mutation methods that
// explicitly document otherwise.
type App struct {
	// App config
	config Config
	// Indicates if the value was explicitly configured
	configured Config
	// Ctx pool
	pool sync.Pool

	docTarget[Router]
	// Fasthttp server
	server *fasthttp.Server
	// Converts byte slice to a string
	toString func(b []byte) string
	// Hooks
	hooks      *Hooks
	regEntries map[uint64][]*Route
	// regGroups is the group each registration was made through, which names its routes even after a
	// later registration through another group merged into them. Guarded by mutex.
	regGroups map[uint64]*Group
	// pendingRouteHooks are automatic HEAD routes whose OnRoute hooks have not run because an earlier one
	// failed. Guarded by mutex.
	pendingRouteHooks []*Route
	// entryRegs is the reverse of regEntries for the registrations that merged into a route after the one that
	// filed it, whose id the route holds itself; most routes have none. Guarded by mutex.
	entryRegs map[*Route][]uint64
	// newCtxFunc
	newCtxFunc func(app *App) CustomCtx
	// TLS handler
	tlsHandler *TLSHandler
	// Mount fields
	mountFields *mountFields
	// state management
	state *State
	// shared state management (prefork-safe, storage-backed)
	sharedState *SharedState
	// headerHook is the HeaderReceived callback hookHeaderReceived installed, kept
	// to tell it from one set since
	headerHook func(*fasthttp.RequestHeader) fasthttp.RequestConfig
	// connStateHook is the ConnState callback hookConnState installed, as headerHook
	connStateHook func(net.Conn, fasthttp.ConnState)
	// bodyHook, expectHook and errorHook are the Handler, the ExpectHandler and the ErrorHandler hookRequestBody
	// installed, as headerHook
	bodyHook   fasthttp.RequestHandler
	expectHook func(*fasthttp.RequestCtx) int
	errorHook  func(*fasthttp.RequestCtx, error)
	// runs are the runs of Listen, Listener and the prefork processes that have not
	// returned yet (see gracefulRun); every shutdown drains them. Guarded by mutex.
	runs map[*gracefulRun]struct{}
	// childHooks is what the shutdowns of a prefork child share. It is nil in another process. Guarded by mutex.
	childHooks *shutdownHooks
	// Route stack divided by HTTP methods
	stack [][]*Route
	// customConstraints is a list of external constraints
	customConstraints []CustomConstraint
	// sendfiles stores configurations for handling ctx.SendFile operations
	sendfiles []*sendFileStore
	// custom binders
	customBinders []CustomBinder
	// tree is the stack as requests look it up, replaced as a whole by each build
	tree *routeTree
	// routeNames is the first route of each name in the stack the tree was built
	// from, which is the one GetRoute answers with, or nil since the stack or a
	// name changed: GetRoute then reads the stack. See indexRouteNames.
	routeNames atomic.Pointer[map[string]*Route]
	// watcher is what openapi.Learn attached, or nil
	watcher atomic.Pointer[requestWatcher]
	// shutdowns is the channel ShutdownSignal returns
	shutdowns shutdownSignal
	// nextStop is the server stop that shutdowns with a ShutdownDelay wait for, or nil (see serverStop).
	// Guarded by mutex.
	nextStop *serverStop
	// Precomputed unmatched-route indexes, rebuilt with the tree (router_skip.go)
	skip             skipRouteIndex
	autoHeadRouteID  uint64
	autoHeadStackLen int
	latestRegID      uint64
	routesRevision   atomic.Uint64
	// shuttingDown counts the shutdowns in progress, hooks included, for IsShuttingDown
	shuttingDown atomic.Int32
	// holdsAutoHead is set once an automatic HEAD route was placed in the stack: until
	// then there is none for a HEAD registration to replace (pruneAutoHeadRouteLocked).
	holdsAutoHead bool
	// readsBody is set once hookRequestBody has the server stream request bodies for the app to read
	readsBody bool
	// limitsBody is set once a HeaderReceived callback of the application may set the body limit of a request
	limitsBody bool
	// sendfilesMutex is a mutex used for sendfile operations
	sendfilesMutex sync.RWMutex
	mutex          sync.Mutex
	// startupMutex makes a start wait for one in progress to finish parsing its routes, the user code it defers
	// past the router lock included, so no start returns while route constraints are still being settled. It is
	// taken before mutex and never held while hooks run.
	startupMutex sync.Mutex
	// Amount of registered handlers
	handlersCount uint32
	// contains the information if the route stack has been changed to build the optimized tree
	hasRoutesRefreshed bool
	// hasCustomCtx tracks whether app uses a custom context implementation
	hasCustomCtx bool
	// shutdownPending is set by a shutdown that found no run to drain, and taken by
	// the next run, which then returns without serving. Guarded by mutex.
	shutdownPending bool
}

type viewsLockKey struct {
	typ  reflect.Type
	view Views
	ptr  uintptr
}

type viewsLockStore struct {
	locks map[viewsLockKey]*sync.RWMutex
	mutex sync.Mutex
}

var globalViewsLocks = newViewsLockStore()

func newViewsLockStore() *viewsLockStore {
	return &viewsLockStore{
		locks: make(map[viewsLockKey]*sync.RWMutex),
	}
}

func (s *viewsLockStore) get(views Views) *sync.RWMutex {
	viewValue := reflect.ValueOf(views)
	key := viewsLockKey{
		typ: viewValue.Type(),
	}

	switch viewValue.Kind() {
	case reflect.Pointer, reflect.Chan, reflect.Func, reflect.Map, reflect.Slice, reflect.UnsafePointer:
		key.ptr = viewValue.Pointer()
	default:
		// The value, not its type: hashing a struct whose interface field holds a map panics.
		if viewValue.Comparable() {
			key.view = views
		}
	}

	s.mutex.Lock()
	defer s.mutex.Unlock()

	if lock, ok := s.locks[key]; ok {
		return lock
	}

	lock := &sync.RWMutex{}
	s.locks[key] = lock
	return lock
}

func getViewsLock(views Views) *sync.RWMutex {
	return globalViewsLocks.get(views)
}

func isNilViews(views any) bool {
	if views == nil {
		return true
	}

	value := reflect.ValueOf(views)
	switch value.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func, reflect.Interface, reflect.UnsafePointer:
		return value.IsNil()
	default:
		return false
	}
}

// Config is a struct holding the server settings.
//
//nolint:govet // Aligning the struct fields is not necessary.
type Config struct { // betteralign:ignore - see above
	// Enables the "Server: value" HTTP header.
	//
	// Default: ""
	ServerHeader string `json:"server_header"`

	// When set to true, the router treats "/foo" and "/foo/" as different.
	// By default this is disabled and both "/foo" and "/foo/" will execute the same handler.
	// Middleware registered with Use on "/foo/" runs for "/foo" either way.
	//
	// Default: false
	StrictRouting bool `json:"strict_routing"`

	// When set to true, enables case-sensitive routing.
	// E.g. "/FoO" and "/foo" are treated as different routes.
	// By default this is disabled and both "/FoO" and "/foo" will execute the same handler.
	//
	// Default: false
	CaseSensitive bool `json:"case_sensitive"`

	// When set to true, requests whose path and method match no registered route
	// are answered with 404 (or 405 when the path exists for other methods)
	// before the middleware chain runs, so no work is spent on bots, scanners,
	// and bad URLs.
	//
	// Warning: middleware never runs for skipped requests. This breaks Use-based
	// responders on unregistered paths (catch-all 404 pages, static, proxy,
	// healthcheck, rewrite and redirect middleware); loggers and metrics will not
	// see the skipped requests either, and a rate limiter neither counts nor
	// throttles them. CORS preflight requests are exempt, so cors middleware
	// keeps working. Customize the 404/405 responses via ErrorHandler.
	//
	// Note: with more than 64 entries in RequestMethods the fast path is disabled
	// and requests fall through to the normal router.
	//
	// Default: false
	SkipUnmatchedRoutes bool `json:"skip_unmatched_routes"`

	// When set to true, disables automatic registration of HEAD routes for
	// every GET route.
	//
	// Default: false
	DisableHeadAutoRegister bool `json:"disable_head_auto_register"`

	// When set to true, disables redirect flash messages: Redirect().With and
	// WithInput set no cookie, Messages and OldInput report nothing, and the
	// scan of every request's headers for an incoming flash cookie is skipped.
	// Flash messages travel in the fiber_flash cookie, so only clients that
	// keep cookies across a redirect, browsers above all, ever receive them;
	// deployments whose clients do not lose nothing by turning them off.
	//
	// Default: false
	DisableFlashMessages bool `json:"disable_flash_messages"`

	// When set to true, this relinquishes the 0-allocation promise in certain
	// cases in order to access the handler values (e.g. request bodies) in an
	// immutable fashion so that these values are available even if you return
	// from handler.
	//
	// Default: false
	Immutable bool `json:"immutable"`

	// The router always normalizes the request path before matching (RFC 3986
	// Section 6.2.2): escapes of unreserved characters are decoded, other
	// escapes keep their encoding with uppercase hex digits, and "." and ".."
	// segments are removed. When set to true, every escape is decoded, so the
	// routing, `ctx.Path()` and `ctx.Params(%key%)` see the fully decoded
	// path.
	//
	// Default: false
	UnescapePath bool `json:"unescape_path"`

	// Max body size that the server accepts.
	// Zero or negative values fall back to the default limit.
	//
	// Default: 4 * 1024 * 1024
	BodyLimit int `json:"body_limit"`

	// DecompressedBodyLimit is how large a request body with a Content-Encoding
	// may get once it is decompressed, as Ctx.Body, the binders and the form
	// methods do. A larger one is refused like one past BodyLimit. A small body
	// can hold a thousand times its size, so this bounds the work it can cause
	// more closely than BodyLimit, or allows more than that.
	//
	// A negative value turns decompression off: a compressed body is refused
	// with 415 Unsupported Media Type, and only Ctx.BodyRaw returns it.
	//
	// Default: BodyLimit
	DecompressedBodyLimit int `json:"decompressed_body_limit"`

	// MaxRanges sets the maximum number of ranges parsed from a Range header.
	// Zero or negative values fall back to the default limit.
	//
	// Default: 16
	MaxRanges int `json:"max_ranges"`

	// Maximum number of concurrent connections.
	//
	// Default: 256 * 1024
	Concurrency int `json:"concurrency"`

	// Views is the interface that wraps the Render function.
	//
	// Default: nil
	Views Views `json:"-"`

	// Views Layout is the global layout for all template render until override on Render function.
	//
	// Default: ""
	ViewsLayout string `json:"views_layout"`

	// PassLocalsToViews Enables passing of the locals set on a fiber.Ctx to the template engine
	//
	// Default: false
	PassLocalsToViews bool `json:"pass_locals_to_views"`

	// PassLocalsToContext controls whether StoreInContext also propagates values to
	// the request context.Context for Fiber-backed contexts.
	//
	// ValueFromContext for Fiber-backed contexts always reads from c.Locals().
	//
	// Default: false
	PassLocalsToContext bool `json:"pass_locals_to_context"`

	// The amount of time allowed to read the full request including body.
	// It is reset after the request handler has returned.
	// The connection's read deadline is reset when the connection opens.
	// A new connection that sends nothing until then is closed without a response.
	//
	// Default: unlimited
	ReadTimeout time.Duration `json:"read_timeout"`

	// The maximum duration before timing out writes of the response.
	// It is reset after the request handler has returned.
	//
	// Default: unlimited
	WriteTimeout time.Duration `json:"write_timeout"`

	// The maximum amount of time to wait for the next request when keep-alive is enabled.
	// If IdleTimeout is zero, the value of ReadTimeout is used.
	//
	// Default: unlimited
	IdleTimeout time.Duration `json:"idle_timeout"`

	// Per-connection buffer size for requests' reading.
	// This also limits the maximum header size.
	// Increase this buffer if your clients send multi-KB RequestURIs
	// and/or multi-KB headers (for example, BIG cookies).
	//
	// Default: 8192
	ReadBufferSize int `json:"read_buffer_size"`

	// Per-connection buffer size for responses' writing.
	//
	// Default: 8192
	WriteBufferSize int `json:"write_buffer_size"`

	// CompressedFileSuffixes are the suffixes of files that you compressed
	// ahead, such as ".gz" for an app.js.gz next to app.js. The static
	// middleware and SendFile send them with Compress. No file is written
	// under a suffix, and none is looked for under the defaults.
	// Only the gzip, br and zstd keys are allowed; missing or empty entries
	// get the defaults. Any other key, a suffix that is only whitespace or
	// contains a path separator or "..", or two suffixes that are equal
	// case-insensitively make New panic.
	//
	// Default: map[string]string{"gzip": ".fiber.gz", "br": ".fiber.br", "zstd": ".fiber.zst"}
	CompressedFileSuffixes map[string]string `json:"compressed_file_suffixes"`

	// ProxyHeader will enable c.IP() to return the value of the given header key
	// By default c.IP() will return the peer's address
	// This property can be useful if you are behind a load balancer: X-Forwarded-*
	// NOTE: headers are easily spoofed and the detected IP addresses are unreliable.
	//
	// Default: ""
	ProxyHeader string `json:"proxy_header"`

	// GETOnly rejects every method except GET and HEAD if set to true.
	// This option is useful as anti-DoS protection for servers
	// accepting only GET requests. It refuses methods only: the body of a
	// GET or HEAD is still read up to BodyLimit. A rejected request gets 405
	// with "Allow: GET, HEAD", and no middleware runs for it.
	//
	// Default: false
	GETOnly bool `json:"get_only"`

	// ErrorHandler is executed when an error is returned from fiber.Handler.
	//
	// Default: DefaultErrorHandler
	ErrorHandler ErrorHandler `json:"-"`

	// When set to true, disables keep-alive connections.
	// The server will close incoming connections after sending the first response to client.
	//
	// Default: false
	DisableKeepalive bool `json:"disable_keepalive"`

	// When set to true, causes the default date header to be excluded from the response.
	// A Date that a handler sets is sent then, and over HTTP/2 always; otherwise the default one replaces it.
	//
	// Default: false
	DisableDefaultDate bool `json:"disable_default_date"`

	// When set to true, causes the default Content-Type header to be excluded from the response.
	//
	// Default: false
	DisableDefaultContentType bool `json:"disable_default_content_type"`

	// When set to true, disables header normalization.
	// By default all header names are normalized: conteNT-tYPE -> Content-Type.
	//
	// Default: false
	DisableHeaderNormalizing bool `json:"disable_header_normalizing"`

	// This function allows to setup app name for the app
	//
	// Default: nil
	AppName string `json:"app_name"`

	// SharedStorage configures storage-backed shared state that can be used
	// safely across prefork workers and processes.
	//
	// Default: nil
	SharedStorage Storage `json:"-"`

	// SharedStatePrefix customizes the namespace prefix for keys written to
	// SharedStorage. If empty, Fiber derives a prefixed namespace using
	// AppName (when set) or an internal default.
	//
	// Default: ""
	SharedStatePrefix string `json:"shared_state_prefix"`

	// StreamRequestBody enables request body streaming,
	// and calls the handler sooner when given body is
	// larger than the current limit.
	//
	// Only BodyStream reads such a body: Body, FormValue and the binders still
	// apply BodyLimit, and a multipart form is never pre-parsed.
	//
	// Default: false
	StreamRequestBody bool

	// Will not pre parse Multipart Form data if set to true.
	//
	// This option is useful for servers that desire to treat
	// multipart form data as a binary blob, or choose when to parse the data.
	//
	// Server pre parses multipart form data by default, but never with
	// StreamRequestBody.
	//
	// Default: false
	DisablePreParseMultipartForm bool

	// Aggressively reduces memory usage at the cost of higher CPU usage
	// if set to true.
	//
	// Try enabling this option only if the server consumes too much memory
	// serving mostly idle keep-alive connections. This may reduce memory
	// usage by more than 50%.
	//
	// Default: false
	ReduceMemoryUsage bool `json:"reduce_memory_usage"`

	// InlineCompression compresses responses on the goroutine serving the request
	// instead of handing them to a worker goroutine. It applies to the gzip, deflate
	// and brotli bodies of the compress middleware that are not streamed.
	//
	// That saves two goroutine switches per response, which shows on a server with
	// idle CPUs and not on a saturated one. In exchange, the goroutine of a connection
	// may keep a larger stack for as long as the connection lives.
	//
	// Default: false
	InlineCompression bool `json:"inline_compression"`

	// When set by an external client of Fiber it will use the provided implementation of a
	// JSONMarshal
	//
	// Allowing for flexibility in using another json library for encoding
	// Default: json.Marshal
	JSONEncoder utils.JSONMarshal `json:"-"`

	// When set by an external client of Fiber it will use the provided implementation of a
	// JSONUnmarshal
	//
	// Allowing for flexibility in using another json library for decoding
	// Default: json.Unmarshal
	JSONDecoder utils.JSONUnmarshal `json:"-"`

	// When set by an external client of Fiber it will use the provided implementation of a
	// MsgPackMarshal
	//
	// Allowing for flexibility in using another msgpack library for encoding
	// Default: binder.UnimplementedMsgpackMarshal
	MsgPackEncoder utils.MsgPackMarshal `json:"-"`

	// When set by an external client of Fiber it will use the provided implementation of a
	// MsgPackUnmarshal
	//
	// Allowing for flexibility in using another msgpack library for decoding. Bind gives it a request body that is
	// empty or starts with a complete MessagePack value, and refuses any other
	// Default: binder.UnimplementedMsgpackUnmarshal
	MsgPackDecoder utils.MsgPackUnmarshal `json:"-"`

	// When set by an external client of Fiber it will use the provided implementation of a
	// CBORMarshal
	//
	// Allowing for flexibility in using another cbor library for encoding
	// Default: binder.UnimplementedCborMarshal
	CBOREncoder utils.CBORMarshal `json:"-"`

	// When set by an external client of Fiber it will use the provided implementation of a
	// CBORUnmarshal
	//
	// Allowing for flexibility in using another cbor library for decoding
	// Default: binder.UnimplementedCborUnmarshal
	CBORDecoder utils.CBORUnmarshal `json:"-"`

	// XMLEncoder set by an external client of Fiber it will use the provided implementation of a
	// XMLMarshal
	//
	// Allowing for flexibility in using another XML library for encoding
	// Default: xml.Marshal
	XMLEncoder utils.XMLMarshal `json:"-"`

	// XMLDecoder set by an external client of Fiber it will use the provided implementation of a
	// XMLUnmarshal
	//
	// Allowing for flexibility in using another XML library for decoding
	// Default: xml.Unmarshal
	XMLDecoder utils.XMLUnmarshal `json:"-"`

	// If you find yourself behind some sort of proxy, like a load balancer,
	// then certain header information may be sent to you using special X-Forwarded-* headers or the Forwarded header.
	// For example, the Host HTTP header is usually used to return the requested host.
	// But when you’re behind a proxy, the actual host may be stored in an X-Forwarded-Host header.
	//
	// If you are behind a proxy, you should enable TrustProxy to prevent header spoofing.
	// If you enable TrustProxy and do not provide a TrustProxyConfig, Fiber will skip
	// all headers that could be spoofed.
	// If the request IP is in the TrustProxyConfig.Proxies allowlist, then:
	//   1. c.Scheme() get value from X-Forwarded-Proto, X-Forwarded-Protocol, X-Forwarded-Ssl or X-Url-Scheme header
	//   2. c.IP() get value from ProxyHeader header.
	//   3. c.Host() and c.Hostname() get value from X-Forwarded-Host header
	// But if the request IP is NOT in the TrustProxyConfig.Proxies allowlist, then:
	//   1. c.Scheme() WON'T get value from X-Forwarded-Proto, X-Forwarded-Protocol, X-Forwarded-Ssl or X-Url-Scheme header,
	//    will return https when a TLS connection is handled by the app, or http otherwise.
	//   2. c.IP() WON'T get value from ProxyHeader header, will return the peer's address
	//   3. c.Host() and c.Hostname() WON'T get value from X-Forwarded-Host header, fasthttp.Request.URI().Host()
	//    will be used to get the hostname.
	//
	// To automatically trust all loopback, link-local, or private IP addresses,
	// without manually adding them to the TrustProxyConfig.Proxies allowlist,
	// you can set TrustProxyConfig.Loopback, TrustProxyConfig.LinkLocal, or TrustProxyConfig.Private to true.
	//
	// Default: false
	TrustProxy bool `json:"trust_proxy"`

	// Read TrustProxy doc.
	//
	// Default: DefaultTrustProxyConfig
	TrustProxyConfig TrustProxyConfig `json:"trust_proxy_config"`

	// If set to true, c.IP() and c.IPs() will validate IP addresses before returning them.
	// Also, c.IP() will return a single validated IP rather than just the raw header value,
	// which for X-Forwarded-For may be a comma-separated chain: the chain is walked
	// right-to-left past the proxy IPs or ranges TrustProxyConfig names (Proxies, Loopback,
	// Private or LinkLocal); when it names none, as when only UnixSocket is trusted, the
	// rightmost entry is returned. Enable it whenever c.IP() is
	// used as a single client identifier and the header can carry a chain; a proxy that
	// overwrites the header with one address, or a single-IP header, does not need it.
	// WARNING: this has a performance cost associated with it.
	//
	// Default: false
	EnableIPValidation bool `json:"enable_ip_validation"`

	// You can define custom color scheme. They'll be used for startup message, route list and some middlewares.
	//
	// Optional. Default: DefaultColors
	ColorScheme Colors `json:"color_scheme"`

	// If you want to validate header/form/query... automatically when to bind, you can define struct validator.
	// Fiber doesn't have default validator, so it'll skip validator step if you don't use any validator.
	//
	// Default: nil
	StructValidator StructValidator

	// RequestMethods provides customizability for HTTP methods. You can add/remove methods as you wish.
	//
	// Optional. Default: DefaultMethods
	RequestMethods []string

	// EnableSplittingOnParsers splits the query/body/header parameters by comma when it's true.
	// For example, you can use it to parse multiple values from a query parameter like this:
	//   /api?foo=bar,baz == foo[]=bar&foo[]=baz
	//
	// Optional. Default: false
	EnableSplittingOnParsers bool `json:"enable_splitting_on_parsers"`

	// Services is a list of services that are used by the app (e.g. databases, caches, etc.)
	//
	// Optional. Default: a zero value slice
	Services []Service

	// ServicesStartupContextProvider is a context provider for the startup of the services.
	//
	// Optional. Default: a provider that returns context.Background()
	ServicesStartupContextProvider func() context.Context

	// ServicesShutdownContextProvider is a context provider for the shutdown of the services.
	//
	// Optional. Default: a provider that returns context.Background()
	ServicesShutdownContextProvider func() context.Context

	// RegexHandler is a function that compiles regex patterns for `regex()`
	// route constraints. Assign regexp.MustCompile or coregex.MustCompile
	// directly to use the standard library or an alternative regex engine.
	//
	// Compiled matchers are reused across requests, so the returned value must
	// be safe for concurrent use. Fiber may invoke RegexHandler more than once
	// per route while parsing raw and normalized route patterns during
	// registration. When an app starts, the routes of the apps mounted on it
	// are compiled again after its router lock is released, so the handler
	// may call App methods such as GetRoutes or RegisterCustomConstraint.
	//
	// Example with standard library (default):
	//     import "regexp"
	//     app := fiber.New(fiber.Config{
	//         RegexHandler: regexp.MustCompile,
	//     })
	//
	// Example with coregex:
	//     import "github.com/coregx/coregex"
	//     app := fiber.New(fiber.Config{
	//         RegexHandler: coregex.MustCompile,
	//     })
	//
	// Optional. Default: regexp.MustCompile
	RegexHandler any `json:"-"`
}

// Default TrustProxyConfig
var DefaultTrustProxyConfig = TrustProxyConfig{}

// TrustProxyConfig is a struct for configuring trusted proxies if Config.TrustProxy is true.
type TrustProxyConfig struct {
	// trusted holds the Proxies entries that parsed, which New loads.
	trusted iprange.Set

	// Proxies is a list of trusted proxy IP addresses or CIDR ranges.
	//
	// Default: []string
	Proxies []string `json:"proxies"`

	// LinkLocal enables trusting all link-local IP ranges (e.g., 169.254.0.0/16, fe80::/10).
	//
	// Default: false
	LinkLocal bool `json:"link_local"`

	// Loopback enables trusting all loopback IP ranges (e.g., 127.0.0.0/8, ::1/128).
	//
	// Default: false
	Loopback bool `json:"loopback"`

	// Private enables trusting all private IP ranges (e.g., 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, fc00::/7).
	//
	// Default: false
	Private bool `json:"private"`

	// UnixSocket enables trusting Unix domain socket connections.
	// When enabled, requests from Unix sockets are treated as trusted proxies.
	//
	// Default: false
	UnixSocket bool `json:"unix_socket"`
}

// RouteMessage is some message need to be print when server starts
type RouteMessage struct {
	name     string
	method   string
	path     string
	handlers string
}

// Default Config values
const (
	DefaultBodyLimit       = 4 * 1024 * 1024
	DefaultMaxRanges       = 16
	DefaultConcurrency     = 256 * 1024
	DefaultReadBufferSize  = 8192
	DefaultWriteBufferSize = 8192

	// DefaultMaxConcurrentStreams is the lowest limit that RFC 9113 Section 6.5.2 recommends.
	DefaultMaxConcurrentStreams = 100
)

const (
	methodGet = iota
	methodHead
	methodPost
	methodPut
	methodDelete
	methodConnect
	methodOptions
	methodTrace
	methodPatch
	methodQuery
)

// HTTP methods enabled by default
var DefaultMethods = []string{
	methodGet:     MethodGet,
	methodHead:    MethodHead,
	methodPost:    MethodPost,
	methodPut:     MethodPut,
	methodDelete:  MethodDelete,
	methodConnect: MethodConnect,
	methodOptions: MethodOptions,
	methodTrace:   MethodTrace,
	methodPatch:   MethodPatch,
	methodQuery:   MethodQuery,
}

// httpReadResponse - Used for test mocking http.ReadResponse
var httpReadResponse = http.ReadResponse

// DefaultErrorHandler that process return errors from handlers
func DefaultErrorHandler(c Ctx, err error) error {
	if nilerror.IsNil(err) {
		err = nil
	}

	code := StatusInternalServerError
	e, matched := asFiberError(err)
	if matched && e != nil {
		code = e.Code
	}
	message := utils.StatusMessage(code)
	if err != nil && (!matched || e != nil) {
		message = err.Error()
	}
	c.Set(HeaderContentType, MIMETextPlainCharsetUTF8)
	// The message is not encoded, whatever the failed handler set (RFC 9110 §8.4).
	if h := &c.Response().Header; len(h.ContentEncoding()) > 0 {
		h.Del(HeaderContentEncoding)
	}
	return c.Status(code).SendString(message)
}

// refusesRange reports whether err is one that Range returns.
func refusesRange(err error) bool {
	return errors.Is(err, ErrRequestedRangeNotSatisfiable) || errors.Is(err, ErrRangeMalformed) ||
		errors.Is(err, ErrRangeUnsupported) || errors.Is(err, ErrRangeTooLarge)
}

// asFiberError reports whether err is or wraps a *Error and returns it. A direct
// *Error is matched alloc-free by a type assertion; wrapped or joined errors
// fall back to errors.As.
func asFiberError(err error) (*Error, bool) {
	if err == nil {
		return nil, false
	}
	if e, ok := err.(*Error); ok { //nolint:errorlint // intentional fast path; wrapped/joined errors fall through to errors.As below
		return e, true
	}
	// Declared here so errors.As's &target escapes only on this slow path.
	var target *Error
	matched := errors.As(err, &target)
	return target, matched
}

// normalizeCompressedFileSuffixes fills the suffixes fasthttp needs from
// Fiber's defaults and validates the configured ones. fasthttp silently
// replaces a map that misses gzip, br or zstd, or repeats a suffix, with its
// global defaults, which turns a partial configuration into a no-op.
func normalizeCompressedFileSuffixes(configured map[string]string) (map[string]string, error) {
	suffixes := map[string]string{
		"gzip": ".fiber.gz",
		"br":   ".fiber.br",
		"zstd": ".fiber.zst",
	}
	for encoding, suffix := range configured {
		if _, ok := suffixes[encoding]; !ok {
			return nil, fmt.Errorf("fiber: CompressedFileSuffixes key %q is not supported; fasthttp reads only the gzip, br and zstd suffixes", encoding)
		}
		if suffix == "" {
			continue
		}
		suffix = utils.TrimSpace(suffix)
		if suffix == "" {
			return nil, fmt.Errorf("fiber: CompressedFileSuffixes[%q] is only whitespace", encoding)
		}
		if strings.ContainsAny(suffix, "/\\") || strings.Contains(suffix, "..") {
			return nil, fmt.Errorf("fiber: CompressedFileSuffixes[%q] is %q; a suffix must not contain a path separator or \"..\"", encoding, suffix)
		}
		suffixes[encoding] = suffix
	}
	encodings := []string{"gzip", "br", "zstd"}
	for i, first := range encodings {
		for _, second := range encodings[i+1:] {
			// strings.EqualFold, not a lowercased map key: the suffixes may
			// differ outside ASCII, and utils.ToLower folds ASCII only.
			if strings.EqualFold(suffixes[first], suffixes[second]) {
				return nil, fmt.Errorf("fiber: CompressedFileSuffixes for %q and %q are both %q; the gzip, br and zstd suffixes must be different", first, second, suffixes[second])
			}
		}
	}
	return suffixes, nil
}

// New creates a new Fiber named instance.
//
//	app := fiber.New()
//
// You can pass optional configuration options by passing a Config struct:
//
//	app := fiber.New(fiber.Config{
//	    ServerHeader: "Fiber",
//	})
func New(config ...Config) *App {
	// Create a new app
	app := &App{
		// Create config
		config:        Config{},
		toString:      utils.UnsafeString,
		customBinders: []CustomBinder{},
		sendfiles:     []*sendFileStore{},
	}
	app.docTarget = docTarget[Router]{app: app, self: app}

	// Create Ctx pool
	app.pool = sync.Pool{
		New: func() any {
			if app.newCtxFunc != nil {
				return app.newCtxFunc(app)
			}
			return NewDefaultCtx(app)
		},
	}

	// Define hooks
	app.hooks = newHooks(app)

	// Define mountFields
	app.mountFields = newMountFields()

	// Define state
	app.state = newState()

	// Override config if provided
	if len(config) > 0 {
		app.config = config[0]
	}

	// Initialize configured before defaults are set
	app.configured = app.config
	if err := app.validateConfiguredServices(); err != nil {
		panic(err)
	}

	// Override default values
	if app.config.BodyLimit <= 0 {
		app.config.BodyLimit = DefaultBodyLimit
	}
	if app.config.DecompressedBodyLimit == 0 {
		app.config.DecompressedBodyLimit = app.config.BodyLimit
	}
	if app.config.MaxRanges <= 0 {
		app.config.MaxRanges = DefaultMaxRanges
	}
	if app.config.Concurrency <= 0 {
		app.config.Concurrency = DefaultConcurrency
	}
	if app.config.ReadBufferSize <= 0 {
		app.config.ReadBufferSize = DefaultReadBufferSize
	}
	if app.config.WriteBufferSize <= 0 {
		app.config.WriteBufferSize = DefaultWriteBufferSize
	}
	suffixes, err := normalizeCompressedFileSuffixes(app.config.CompressedFileSuffixes)
	if err != nil {
		panic(err)
	}
	app.config.CompressedFileSuffixes = suffixes

	if app.config.Immutable {
		app.toString = toStringImmutable
	}

	if app.config.ErrorHandler == nil {
		app.config.ErrorHandler = DefaultErrorHandler
	}

	if app.config.JSONEncoder == nil {
		app.config.JSONEncoder = json.Marshal
	}
	if app.config.JSONDecoder == nil {
		app.config.JSONDecoder = json.Unmarshal
	}
	if app.config.MsgPackEncoder == nil {
		app.config.MsgPackEncoder = binder.UnimplementedMsgpackMarshal
	}
	if app.config.MsgPackDecoder == nil {
		app.config.MsgPackDecoder = binder.UnimplementedMsgpackUnmarshal
	}
	if app.config.CBOREncoder == nil {
		app.config.CBOREncoder = binder.UnimplementedCborMarshal
	}
	if app.config.CBORDecoder == nil {
		app.config.CBORDecoder = binder.UnimplementedCborUnmarshal
	}
	if app.config.XMLEncoder == nil {
		app.config.XMLEncoder = xml.Marshal
	}
	if app.config.XMLDecoder == nil {
		app.config.XMLDecoder = xml.Unmarshal
	}
	app.config.RegexHandler = validateRegexHandler(app.config.RegexHandler)

	app.sharedState = newSharedState(&app.config)
	if len(app.config.RequestMethods) == 0 {
		app.config.RequestMethods = DefaultMethods
	}

	// A Config copied from another app carries that app's loaded set: start from an empty one.
	app.config.TrustProxyConfig.trusted = iprange.Set{}
	for _, ipAddress := range app.config.TrustProxyConfig.Proxies {
		app.handleTrustedProxy(ipAddress)
	}

	// Create router stack
	app.stack = make([][]*Route, len(app.config.RequestMethods))
	app.tree = buildRouteTree(app.stack) // never nil: next() may run before the tree is first built

	// Override colors
	app.config.ColorScheme = defaultColors(&app.config.ColorScheme)

	// Init app
	app.init()

	// Return app
	return app
}

// NewWithCustomCtx creates a new Fiber instance and applies the
// provided function to generate a custom context type. It mirrors the behavior
// of calling `New()` followed by `app.setCtxFunc(fn)`.
func NewWithCustomCtx(newCtxFunc func(app *App) CustomCtx, config ...Config) *App {
	app := New(config...)
	app.setCtxFunc(newCtxFunc)
	return app
}

// GetString returns s unchanged when Immutable is off or s is read-only (rodata).
// Otherwise, it returns a detached copy (strings.Clone).
func (app *App) GetString(s string) string {
	if !app.config.Immutable || s == "" {
		return s
	}
	if isReadOnly(unsafe.Pointer(unsafe.StringData(s))) { //nolint:gosec // pointer check avoids unnecessary copy
		return s // literal / rodata → safe to return as-is
	}
	return strings.Clone(s) // heap-backed / aliased → detach
}

// GetBytes returns b unchanged when Immutable is off or b is read-only (rodata).
// Otherwise, it returns a detached copy.
func (app *App) GetBytes(b []byte) []byte {
	if !app.config.Immutable || len(b) == 0 {
		return b
	}
	if isReadOnly(unsafe.Pointer(unsafe.SliceData(b))) { //nolint:gosec // pointer check avoids unnecessary copy
		return b // rodata → safe to return as-is
	}
	return utils.CopyBytes(b) // detach when backed by request/response memory
}

// handleTrustedProxy adds a Proxies entry, an IP address or a CIDR range, to the
// trusted set. An entry that does not parse is logged and dropped, so the proxy it
// names is not trusted.
func (app *App) handleTrustedProxy(ipAddress string) {
	prefix, err := iprange.ParseLenient(ipAddress)
	if err != nil {
		if strings.IndexByte(ipAddress, '/') >= 0 {
			log.Warnf("IP range %q could not be parsed: %v", ipAddress, err)
		} else {
			log.Warnf("IP address %q could not be parsed", ipAddress)
		}
		return
	}
	app.config.TrustProxyConfig.trusted.Add(prefix)
}

// setCtxFunc applies the given context factory to the app.
// It is used internally by NewWithCustomCtx. It doesn't allow adding new methods,
// only customizing existing ones.
func (app *App) setCtxFunc(function func(app *App) CustomCtx) {
	app.newCtxFunc = function
	app.hasCustomCtx = function != nil

	if app.server != nil {
		app.server.Handler = app.selectRequestHandler()
	}
}

// RegisterCustomConstraint allows to register custom constraint.
func (app *App) RegisterCustomConstraint(constraint CustomConstraint) {
	app.mutex.Lock()
	app.customConstraints = append(app.customConstraints, constraint)
	app.mutex.Unlock()
}

// RegisterCustomBinder Allows to register custom binders to use as Bind().Custom("name").
// They should be compatible with CustomBinder interface.
func (app *App) RegisterCustomBinder(customBinder CustomBinder) {
	app.customBinders = append(app.customBinders, customBinder)
}

// ReloadViews reloads the configured view engine by invoking its Load method.
// It returns an error if no view engine is configured or if reloading fails.
func (app *App) ReloadViews() error {
	// Walks the mount metadata rather than the flattened app list: a domain
	// mount nested inside a plain one only reaches the root's list once the
	// app has started, and ReloadViews may be called before that. The walk
	// takes each app's own lock in turn, so this must not hold one itself.
	apps := app.mountedApps()

	var reloaded bool
	for _, targetApp := range apps {
		if targetApp == nil || isNilViews(targetApp.config.Views) {
			continue
		}

		if err := func() error {
			viewsLock := getViewsLock(targetApp.config.Views)
			viewsLock.Lock()
			defer viewsLock.Unlock()

			if err := targetApp.config.Views.Load(); err != nil {
				return fmt.Errorf("fiber: failed to reload views: %w", err)
			}

			return nil
		}(); err != nil {
			return err
		}

		reloaded = true
	}

	if !reloaded {
		return ErrNoViewEngineConfigured
	}

	return nil
}

// Render writes a template through the configured view engine.
func (app *App) Render(out io.Writer, name string, binding any, layouts ...string) error {
	views := app.config.Views
	if isNilViews(views) {
		return ErrNoViewEngineConfigured
	}
	if len(layouts) == 0 && app.config.ViewsLayout != "" {
		layouts = []string{app.config.ViewsLayout}
	}

	viewsLock := getViewsLock(views)
	viewsLock.RLock()
	defer viewsLock.RUnlock()

	if err := views.Render(out, name, binding, layouts...); err != nil {
		return fmt.Errorf("fiber: failed to render views: %w", err)
	}

	return nil
}

// SetTLSHandler Can be used to set ClientHelloInfo when using TLS with Listener.
func (app *App) SetTLSHandler(tlsHandler *TLSHandler) {
	// Attach the tlsHandler to the config
	app.mutex.Lock()
	app.tlsHandler = tlsHandler
	app.mutex.Unlock()
}

// listenTLSHandler returns the handler of the app, set up if there is none. The listeners of an app share it: the
// records of one that another replaced would be found by no request and dropped at no close.
func (app *App) listenTLSHandler() *TLSHandler {
	app.mutex.Lock()
	defer app.mutex.Unlock()
	if app.tlsHandler == nil {
		app.tlsHandler = &TLSHandler{}
	}
	return app.tlsHandler
}

// Name Assign name to specific route.
func (app *App) Name(name string) Router {
	app.mutex.Lock()
	named := app.nameRegistrationLocked(app.latestRegID, name)
	app.mutex.Unlock()

	app.fireOnNameHooks(named)
	return app
}

// GetRoute Get route by name
func (app *App) GetRoute(name string) Route {
	if route := app.namedRoute(name); route != nil {
		return *route
	}

	return Route{}
}

// namedRoute returns the first route named name, in the order of the methods and then
// of registration, or nil. The route is the app's own: GetRoute hands out a copy.
//
// Reading the stack for it visited every route of every method in front of the one
// it found, on each Redirect().Route and each GetRouteURL of a request: 1 µs for a
// POST route of an app with a thousand GET routes, where the index answers in 25 ns.
// The index only says where to look: a route it names is checked for the name, and a
// name it does not hold is looked up in the stack, so a name it was not built with
// is still found.
func (app *App) namedRoute(name string) *Route {
	if names := app.routeNames.Load(); names != nil {
		if route := (*names)[name]; route != nil && route.Name == name {
			return route
		}
	}

	for _, routes := range app.stack {
		for _, route := range routes {
			if route.Name == name {
				return route
			}
		}
	}

	return nil
}

// indexRouteNames publishes the routes GetRoute answers with, by name: for each name
// the first route of the stack that carries it. buildTree calls it, so the index is of
// the stack the tree was built from, and whatever changes that stack, or a name, takes
// the index down until the tree is built again (see routesChanged and Name). The caller
// holds app.mutex.
func (app *App) indexRouteNames() {
	names := make(map[string]*Route)
	for _, routes := range app.stack {
		for _, route := range routes {
			if route.Name == "" {
				continue
			}
			if _, named := names[route.Name]; !named {
				names[route.Name] = route
			}
		}
	}
	app.routeNames.Store(&names)
}

// routesChanged notes that the stack is no longer the one the tree was built from: the
// next buildTree builds it again, GetRoute reads the stack until then, and RoutesRevision
// moves on. The caller holds app.mutex.
func (app *App) routesChanged() {
	app.hasRoutesRefreshed = true
	app.routeNames.Store(nil)
	app.bumpRoutesRevision()
}

// GetRoutes Get all routes. When filterUseOption equal to true, it will filter the routes registered by the middleware.
// The returned routes are copies; Handlers and Params are shared and must not be modified.
func (app *App) GetRoutes(filterUseOption ...bool) []Route {
	var filterUse bool
	if len(filterUseOption) != 0 {
		filterUse = filterUseOption[0]
	}

	app.mutex.Lock()
	defer app.mutex.Unlock()

	n := 0
	for _, routes := range app.stack {
		n += len(routes)
	}
	rs := make([]Route, 0, n)
	for _, routes := range app.stack {
		for _, route := range routes {
			if filterUse && route.use {
				continue
			}
			rs = append(rs, Route{})
			app.copyRouteInto(&rs[len(rs)-1], route)
		}
	}
	return rs
}

// Use registers a middleware route that will match requests
// with the provided prefix (which is optional and defaults to "/").
// Also, you can pass another app instance as a sub-router along a routing path.
// It's very useful to split up a large API as many independent routers and
// compose them as a single service using Use. The fiber's error handler and
// any of the fiber's sub apps are added to the application's error handlers
// to be invoked on errors that happen within the prefix route.
//
//		app.Use(func(c fiber.Ctx) error {
//		     return c.Next()
//		})
//		app.Use("/api", func(c fiber.Ctx) error {
//		     return c.Next()
//		})
//		app.Use("/api", handler, func(c fiber.Ctx) error {
//		     return c.Next()
//		})
//	 	subApp := fiber.New()
//		app.Use("/mounted-path", subApp)
//
// This method will match all HTTP verbs: GET, POST, PUT, HEAD etc...
func (app *App) Use(args ...any) Router {
	prefixes, subApp, handlers := useArgs(args)

	for _, prefix := range prefixes {
		if subApp != nil {
			// Every prefix mounts the sub-app, as every prefix registers a handler.
			app.mount(prefix, subApp)
			continue
		}

		app.register([]string{methodUse}, prefix, nil, handlers...)
	}

	return app
}

// useArgs sorts the arguments of a Use call. Anything it would otherwise drop
// silently panics: a second prefix argument, a second sub-app, or handlers next to a sub-app.
func useArgs(args []any) (prefixes []string, subApp *App, handlers []Handler) { //nolint:nonamedreturns // names tell the three results apart
	prefixArgs := 0
	for _, arg := range args {
		switch arg := arg.(type) {
		case string:
			prefixes = []string{arg}
			prefixArgs++
		case []string:
			prefixes = arg
			prefixArgs++
		case *App:
			if subApp != nil {
				panic("use: only one sub-app can be passed in one call\n")
			}
			subApp = arg
		default:
			handler, ok := toFiberHandler(arg)
			if !ok {
				panic(fmt.Sprintf("use: invalid handler %v\n", reflect.TypeOf(arg)))
			}
			handlers = append(handlers, handler)
		}
	}

	if prefixArgs > 1 {
		panic("use: pass several prefixes as one []string\n")
	}
	if subApp != nil && len(handlers) > 0 {
		panic("use: handlers and a sub-app cannot be passed in one call\n")
	}
	if len(prefixes) == 0 {
		prefixes = []string{""}
	}
	return prefixes, subApp, handlers
}

// Get registers a route for GET methods that requests a representation
// of the specified resource. Requests using GET should only retrieve data.
func (app *App) Get(path string, handler any, handlers ...any) Router {
	return app.Add([]string{MethodGet}, path, handler, handlers...)
}

// Head registers a route for HEAD methods that asks for a response identical
// to that of a GET request, but without the response body.
func (app *App) Head(path string, handler any, handlers ...any) Router {
	return app.Add([]string{MethodHead}, path, handler, handlers...)
}

// Post registers a route for POST methods that is used to submit an entity to the
// specified resource, often causing a change in state or side effects on the server.
func (app *App) Post(path string, handler any, handlers ...any) Router {
	return app.Add([]string{MethodPost}, path, handler, handlers...)
}

// Put registers a route for PUT methods that replaces all current representations
// of the target resource with the request payload.
func (app *App) Put(path string, handler any, handlers ...any) Router {
	return app.Add([]string{MethodPut}, path, handler, handlers...)
}

// Delete registers a route for DELETE methods that deletes the specified resource.
func (app *App) Delete(path string, handler any, handlers ...any) Router {
	return app.Add([]string{MethodDelete}, path, handler, handlers...)
}

// Connect registers a route for CONNECT methods that establishes a tunnel to the
// server identified by the target resource.
func (app *App) Connect(path string, handler any, handlers ...any) Router {
	return app.Add([]string{MethodConnect}, path, handler, handlers...)
}

// Options registers a route for OPTIONS methods that is used to describe the
// communication options for the target resource.
func (app *App) Options(path string, handler any, handlers ...any) Router {
	return app.Add([]string{MethodOptions}, path, handler, handlers...)
}

// Trace registers a route for TRACE methods that performs a message loop-back
// test along the path to the target resource.
func (app *App) Trace(path string, handler any, handlers ...any) Router {
	return app.Add([]string{MethodTrace}, path, handler, handlers...)
}

// Patch registers a route for PATCH methods that is used to apply partial
// modifications to a resource.
func (app *App) Patch(path string, handler any, handlers ...any) Router {
	return app.Add([]string{MethodPatch}, path, handler, handlers...)
}

// Query registers a route for QUERY methods that performs a safe, idempotent
// query with a request body.
func (app *App) Query(path string, handler any, handlers ...any) Router {
	return app.Add([]string{MethodQuery}, path, handler, handlers...)
}

// Add allows you to specify multiple HTTP methods to register a route.
// The provided handlers are executed in order, starting with `handler` and then the variadic `handlers`.
func (app *App) Add(methods []string, path string, handler any, handlers ...any) Router {
	converted := collectHandlers("add", append([]any{handler}, handlers...)...)
	app.register(methods, path, nil, converted...)

	return app
}

// All will register the handler on all HTTP methods
func (app *App) All(path string, handler any, handlers ...any) Router {
	return app.Add(app.config.RequestMethods, path, handler, handlers...)
}

// Group is used for Routes with common prefix to define a new sub-router with optional middleware.
//
//	api := app.Group("/api")
//	api.Get("/users", handler)
func (app *App) Group(prefix string, handlers ...any) Router {
	grp := newGroup(app, prefix, nil)
	if len(handlers) > 0 {
		converted := collectHandlers("group", handlers...)
		grp.cursor.Store(app.register([]string{methodUse}, prefix, grp, converted...))
	}
	if err := app.hooks.executeOnGroupHooks(*grp); err != nil {
		panic(err)
	}

	return grp
}

// Domain creates a new router scoped to the given hostname pattern. Routes
// registered through the returned Router only match requests whose hostname
// (from c.Hostname()) matches the pattern. When TrustProxy is enabled and the
// proxy is trusted, the hostname may be derived from the X-Forwarded-Host header.
// The pattern can contain parameters prefixed with ":" whose values are accessible
// via [DomainParam].
//
// Domain routing has zero performance impact on routes that don't use it because
// the hostname check is applied as a handler wrapper, not a core router change.
//
// To prevent header spoofing, configure Config.TrustProxy together with Config.TrustProxyConfig
// (trusted proxy IPs/ranges) and, where appropriate, Config.ProxyHeader; see:
// https://docs.gofiber.io/api/fiber#trustproxy
//
//	// Static domain
//	app.Domain("api.example.com").Get("/users", listUsers)
//
//	// Domain with parameter
//	app.Domain(":user.example.com").Get("/", func(c fiber.Ctx) error {
//	    user := fiber.DomainParam(c, "user")
//	    return c.SendString("Hello, " + user)
//	})
func (app *App) Domain(host string) Router {
	return newDomainRouter(app, nil, parseDomainPattern(host), 0)
}

// RouteChain creates a Registering instance that lets you declare a stack of
// handlers for the same route. Handlers defined via the returned Register are
// scoped to the provided path.
func (app *App) RouteChain(path string) Register {
	// Create new route
	route := newRegistering(app, nil, nil, path)

	return route
}

// Route is used to define routes with a common prefix inside the supplied
// function. It mirrors the legacy helper and reuses the Group method to create
// a sub-router.
func (app *App) Route(prefix string, fn func(router Router), name ...string) Router {
	if fn == nil {
		panic("route handler 'fn' cannot be nil")
	}
	// Create new group
	group := app.Group(prefix)
	if len(name) > 0 {
		group.Name(name[0])
	}

	// Define routes
	fn(group)

	return group
}

// Error makes it compatible with the `error` interface.
func (e *Error) Error() string {
	return e.Message
}

// NewError creates a new Error instance with an optional message
func NewError(code int, message ...string) *Error {
	err := &Error{
		Code:    code,
		Message: utils.StatusMessage(code),
	}
	if len(message) > 0 {
		err.Message = message[0]
	}
	return err
}

// NewErrorf creates a new Error instance with an optional message.
// Additional arguments are formatted using fmt.Sprintf when provided.
// If the first argument in the message slice is not a string, the function
// falls back to using fmt.Sprint on the first element to generate the message.
func NewErrorf(code int, message ...any) *Error {
	var msg string

	switch len(message) {
	case 0:
		// nothing to override
		msg = utils.StatusMessage(code)

	case 1:
		// One argument → treat it like fmt.Sprint(arg)
		if s, ok := message[0].(string); ok {
			msg = s
		} else {
			msg = fmt.Sprint(message[0])
		}

	default:
		// Two or more → first must be a format string.
		if format, ok := message[0].(string); ok {
			msg = fmt.Sprintf(format, message[1:]...)
		} else {
			// If the first arg isn’t a format string, stringify all of them
			// instead of dropping everything after the first.
			msg = fmt.Sprint(message...)
		}
	}

	return &Error{Code: code, Message: msg}
}

// Config returns the app config as value ( read-only ).
func (app *App) Config() Config {
	return app.config
}

// Handler returns the server handler.
func (app *App) Handler() fasthttp.RequestHandler { //nolint:revive // Having both a Handler() (uppercase) and a handler() (lowercase) is fine.
	// prepare the server for the start
	app.startupProcess()
	return app.selectRequestHandler()
}

func (app *App) selectRequestHandler() fasthttp.RequestHandler {
	if app.hasCustomCtx {
		return app.customRequestHandler
	}
	return app.defaultRequestHandler
}

// Stack returns the raw router stack.
func (app *App) Stack() [][]*Route {
	return app.stack
}

// HandlersCount returns the amount of registered handlers.
func (app *App) HandlersCount() uint32 {
	return app.handlersCount
}

// Shutdown gracefully shuts down the server without interrupting any active connections.
// Shutdown works by first closing all open listeners and then waiting indefinitely for all connections to return to idle before shutting down.
// If ListenConfig.ShutdownDelay is set, the server keeps serving for that long before it closes the listeners.
//
// Make sure the program doesn't exit and waits instead for Shutdown to return.
//
// Important: app.Listen() must be called in a separate goroutine; otherwise, shutdown hooks will not work
// as Listen() is a blocking operation. Example:
//
//	go app.Listen(":3000")
//	// ...
//	app.Shutdown()
//
// A shutdown that comes before the server serves is not lost, even one right after the go statement
// above: it stops the Listen and Listener calls that are still starting up, and when none is running, the
// next one. Such a call finishes its startup and then returns nil, or the error of a startup that
// failed, serving at most until the OnPreShutdown hooks are done. The next call that takes a shutdown
// kept for it logs a warning, and a prefork master that takes one returns without spawning children.
//
// In a prefork master, a shutdown stops the children too and returns once they are gone. In a prefork
// child, it stops only that child, which the master then replaces.
//
// Shutdown does not close keepalive connections so its recommended to set ReadTimeout to something else than 0.
func (app *App) Shutdown() error {
	return app.ShutdownWithContext(context.Background())
}

// ShutdownWithTimeout gracefully shuts down the server without interrupting any active connections. If the timeout is exceeded,
// it stops waiting and returns context.DeadlineExceeded; connections still active are not closed.
// ShutdownWithTimeout works by first closing all open listeners and then waiting for all connections to return to idle before shutting down.
//
// A ListenConfig.ShutdownDelay does not count toward the timeout. With a timeout of zero or less, the shutdown skips
// the delay and does not wait for connections. Another shutdown that is still in its delay then skips the rest of it,
// and does not wait for connections either.
//
// Make sure the program doesn't exit and waits instead for ShutdownWithTimeout to return.
//
// Like Shutdown, it also stops a Listen or Listener call that has not started to serve yet.
//
// ShutdownWithTimeout does not close keepalive connections so its recommended to set ReadTimeout to something else than 0.
func (app *App) ShutdownWithTimeout(timeout time.Duration) error {
	if timeout <= 0 {
		// This context is already done, so the shutdown waits neither for the delay nor for connections.
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		return app.ShutdownWithContext(ctx)
	}
	return app.runShutdown(context.Background(), timeout, true)
}

// ShutdownWithContext shuts down the server and stops waiting once ctx is done; connections still active are not closed.
// ctx covers a ListenConfig.ShutdownDelay too, so a deadline has to leave time for connections after the delay.
//
// Make sure the program doesn't exit and waits instead for ShutdownWithContext to return.
//
// Like Shutdown, it also stops a Listen or Listener call that has not started to serve yet.
//
// ShutdownWithContext does not close keepalive connections so its recommended to set ReadTimeout to something else than 0.
func (app *App) ShutdownWithContext(ctx context.Context) error {
	return app.runShutdown(ctx, 0, true)
}

// runShutdown is the body of every shutdown. ctx limits the ShutdownDelay and the wait for
// connections. A positive timeout limits only the wait for connections, and the time that the
// OnPreShutdown hooks take is deducted from it.
//
// Once the hooks and the delay are done, right before the server is told to stop, it tells the
// runs of the app that the server is about to stop accepting (see beginStop). A Serve that
// has not registered its listener by then closes nothing in fasthttp's shutdown, and the listener
// of its run finds the news instead.
//
// In a prefork master, it stops the children, and the timeout starts only once the hooks of the master are done. byApp
// tells that the app called for the shutdown, and not the watch of a run.
func (app *App) runShutdown(ctx context.Context, timeout time.Duration, byApp bool) error {
	start := time.Now()
	app.shuttingDown.Add(1)
	defer app.shuttingDown.Add(-1)

	app.mutex.Lock()
	server := app.server
	// A shutdown that begins while a run is alive is that run's, even if another shutdown ends it first.
	keep := len(app.runs) == 0
	delay := app.shutdownDelayLocked()
	var next *serverStop
	if delay > 0 {
		next = app.nextStopLocked()
	}
	masters, childDelay := app.stopRecoveryLocked()
	hooks := app.shutdownHooksLocked()
	hooks.byApp = hooks.byApp || byApp
	app.mutex.Unlock()

	if server == nil {
		return ErrNotRunning
	}

	// The drain waits for in-flight handlers, so the mutex must not be held
	// meanwhile: a handler taking it (RebuildTree, Name, ...) would never finish.
	var err error

	// Execute the Shutdown hook
	hooks.pre.Do(app.hooks.executeOnPreShutdownHooks)
	// Use a closure so the hooks receive the final error; a plain
	// `defer ...(err)` would capture the nil value at registration time.
	defer func() { hooks.post.Do(func() { app.hooks.executeOnPostShutdownHooks(err) }) }()

	// The time the hooks took counts toward the timeout. The delay does not.
	remaining := timeout - time.Since(start)
	if len(masters) > 0 {
		remaining = timeout + childDelay // the children begin only now, with their hooks
	}
	for _, master := range masters {
		master.tell()
	}
	if next != nil {
		waitShutdownDelay(ctx, delay, next.begun)
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, remaining)
		defer cancel()
	}

	stop := app.beginStop(keep, next)
	if stop == nil {
		// Another shutdown has already begun to stop the server, and the app may be listening again by now.
		app.closeDraining()
		err = next.wait(ctx)
		return err
	}
	defer app.endStop(stop)
	err = server.ShutdownWithContext(ctx)
	for _, master := range masters {
		if childErr := master.wait(ctx); childErr != nil {
			err = childErr
		}
	}
	stop.err = err
	return err
}

// errStopPanicked is what a shutdown returns if it waited for another one to stop the server and that one panicked, for
// example in the Close of a listener. Requests may still be running.
var errStopPanicked = errors.New("shutdown: another shutdown panicked while it stopped the server")

// serverStop is the part of a shutdown that stops the server. If another shutdown gets there first, a shutdown with a
// ShutdownDelay waits for that stop and makes none of its own. fasthttp waits for running requests only once, and a
// second stop would end a Listen that began after the first.
type serverStop struct {
	begun chan struct{}
	over  chan struct{}
	err   error // errStopPanicked until the server returns, then what it returned. Read it only after over is closed
}

// wait returns the error of the stop once it is over, or the error of ctx if ctx is done first.
func (s *serverStop) wait(ctx context.Context) error {
	select {
	case <-s.over:
	case <-ctx.Done():
		select {
		case <-s.over: // both can be done if the waiting shutdown spent a long time in its hooks
		default:
			return ctx.Err() //nolint:wrapcheck // the server returns it unwrapped too
		}
	}
	return s.err
}

// nextStopLocked returns the next stop of the server, whichever shutdown begins it. The caller holds app.mutex.
func (app *App) nextStopLocked() *serverStop {
	if app.nextStop == nil {
		app.nextStop = &serverStop{begun: make(chan struct{}), over: make(chan struct{}), err: errStopPanicked}
	}
	return app.nextStop
}

// beginStop begins the next stop of the server, for a shutdown whose OnPreShutdown hooks and delay are done. next is
// the stop that this shutdown waited for, or nil if it has no delay. If another shutdown has already begun that stop,
// beginStop returns nil.
func (app *App) beginStop(keep bool, next *serverStop) *serverStop {
	app.mutex.Lock()
	defer app.mutex.Unlock()

	if next != nil && next != app.nextStop {
		return nil
	}
	stop := app.nextStopLocked()
	app.nextStop = nil
	close(stop.begun)

	// Closed after the pre-shutdown hooks, so they can still write to what watches it.
	app.shutdowns.begin()
	app.beginDrainingLocked(keep)
	return stop
}

func (app *App) endStop(stop *serverStop) {
	app.shutdowns.end()
	close(stop.over)
}

// waitShutdownDelay waits for delay while the server keeps serving. It returns early if ctx is done or if another
// shutdown stops the server, which closes stopped. It logs the delay, because the shutdown would seem to hang
// otherwise.
func waitShutdownDelay(ctx context.Context, delay time.Duration, stopped <-chan struct{}) {
	select {
	case <-ctx.Done():
		return
	case <-stopped:
		return
	default:
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= delay {
		log.Warnf("[Shutdown] The context of this shutdown ends before its ShutdownDelay of %v, so running requests "+
			"may get no time to finish.", delay)
	} else {
		log.Infof("[Shutdown] The server goes on serving for up to %v (ShutdownDelay) before it stops.", delay)
	}

	select {
	case <-time.After(delay):
	case <-stopped:
	case <-ctx.Done():
	}
}

// IsShuttingDown reports whether a shutdown of the app is in progress, however it was started. It
// turns true before the OnPreShutdown hooks run and false once the OnPostShutdown hooks are done. An
// app that listens again afterwards is ready. Let the readiness check fail while it is true, and set
// ListenConfig.ShutdownDelay to give a load balancer time to take the instance out.
//
// In a handler, call it on c.App(). A mounted app is not the one that is shut down.
func (app *App) IsShuttingDown() bool {
	return app.shuttingDown.Load() > 0
}

// ShutdownSignal returns a channel that is closed while a shutdown of the app runs, from the
// end of its OnPreShutdown hooks and any ListenConfig.ShutdownDelay until the server has shut down
// or the shutdown gave up waiting, before its OnPostShutdown hooks. Once no shutdown is in that
// span, the next call returns a new, open channel. A handler that blocks can watch it to return, as
// the shutdown waits for every connection. IsShuttingDown turns true earlier, when a shutdown
// begins. A shutdown of the server alone, such as app.Server().Shutdown(), does not close it.
func (app *App) ShutdownSignal() <-chan struct{} {
	return app.shutdowns.wait()
}

// shutdownSignal counts the shutdowns that run, as calls can overlap, and keeps its
// channel closed until all of them have returned.
type shutdownSignal struct {
	done    chan struct{}
	running int
	mu      sync.Mutex
}

func (s *shutdownSignal) begin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running == 0 {
		close(s.channelLocked())
	}
	s.running++
}

func (s *shutdownSignal) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running--
	if s.running == 0 {
		s.done = make(chan struct{})
	}
}

func (s *shutdownSignal) wait() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.channelLocked()
}

// channelLocked makes the channel on first use, so an App built without New has one too.
func (s *shutdownSignal) channelLocked() chan struct{} {
	if s.done == nil {
		s.done = make(chan struct{})
	}
	return s.done
}

// Server returns the underlying fasthttp server
func (app *App) Server() *fasthttp.Server {
	return app.server
}

// Hooks returns the hook struct to register hooks.
func (app *App) Hooks() *Hooks {
	return app.hooks
}

// State returns the in-process state struct to store global data between handlers.
// State is process-local and is not shared across prefork workers.
func (app *App) State() *State {
	return app.state
}

// SharedState returns storage-backed shared state.
// SharedState is prefork-safe when Config.SharedStorage is configured.
func (app *App) SharedState() *SharedState {
	return app.sharedState
}

var ErrTestGotEmptyResponse = errors.New("test: got empty response")

// TestConfig is a struct holding Test settings
type TestConfig struct {
	// Timeout defines the maximum duration a
	// test can run before timing out.
	// Default: time.Second
	Timeout time.Duration

	// FailOnTimeout specifies whether the test
	// should return a timeout error if the HTTP response
	// exceeds the Timeout duration.
	// Default: true
	FailOnTimeout bool
}

// Test is used for internal debugging by passing a *http.Request.
// Config is optional and defaults to a 1s error on timeout,
// 0 timeout will disable it completely.
func (app *App) Test(req *http.Request, config ...TestConfig) (*http.Response, error) {
	// Default config
	cfg := TestConfig{
		Timeout:       time.Second,
		FailOnTimeout: true,
	}

	// Override config if provided
	if len(config) > 0 {
		cfg = config[0]
	}

	dump, err := memconn.Dump(req)
	if err != nil {
		return nil, err
	}

	// Create test connection
	conn := new(testConn)
	var served net.Conn = conn
	if state := memconn.TLSState(req); state != nil {
		served = &memconn.TLSConn{Conn: conn, State: *state}
	}

	// Write raw http request
	if _, err = conn.r.Write(dump); err != nil {
		return nil, fmt.Errorf("failed to write: %w", err)
	}
	// prepare the server for the start
	app.startupProcess()
	app.hookServer()

	// Serve conn to server
	channel := make(chan error, 1)
	go func() {
		var returned bool
		defer func() {
			if !returned {
				channel <- ErrHandlerExited
			}
		}()

		channel <- app.server.ServeConn(served)
		returned = true
	}()

	// Wait for callback
	if cfg.Timeout > 0 {
		// With timeout
		select {
		case err = <-channel:
		case <-time.After(cfg.Timeout):
			if cfg.FailOnTimeout {
				conn.Close() //nolint:errcheck // It is fine to ignore the error here
				return nil, os.ErrDeadlineExceeded
			}
			// When FailOnTimeout is false, wait up to 1 additional second for the handler
			// to complete and write a response. This prevents indefinite blocking while
			// allowing slow handlers to finish.
			select {
			case err = <-channel:
			case <-time.After(time.Second):
				// Handler took too long even with extra time
				conn.Close() //nolint:errcheck // It is fine to ignore the error here
			}
		}
	} else {
		// Without timeout
		err = <-channel
	}

	// Check for errors
	if err == nil {
		err = conn.refusal()
	}
	if err != nil && !errors.Is(err, fasthttp.ErrGetOnly) && !errors.Is(err, errTestConnClosed) {
		return nil, err
	}

	// Read response(s)
	buffer := bufio.NewReader(&conn.w)

	var res *http.Response
	for {
		// Convert raw http response to *http.Response
		res, err = httpReadResponse(buffer, req)
		if err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, ErrTestGotEmptyResponse
			}
			return nil, fmt.Errorf("failed to read response: %w", err)
		}

		// Break if this response is non-1xx or there are no more responses
		if res.StatusCode >= http.StatusOK || buffer.Buffered() == 0 {
			break
		}

		// Discard interim response body before reading the next one
		if res.Body != nil {
			if _, errCopy := io.Copy(io.Discard, res.Body); errCopy != nil {
				return nil, fmt.Errorf("failed to discard interim response body: %w", errCopy)
			}
			if errClose := res.Body.Close(); errClose != nil {
				return nil, fmt.Errorf("failed to close interim response body: %w", errClose)
			}
		}
	}

	return res, nil
}

type disableLogger struct{}

// Printf implements the fasthttp Logger interface and discards log output.
func (*disableLogger) Printf(string, ...any) {
}

func (app *App) init() *App {
	func() {
		// lock application
		app.mutex.Lock()
		defer app.mutex.Unlock()

		// Initialize Services when needed,
		// panics if there is an error starting them.
		app.initServices()

		// Only load templates if a view engine is specified
		if !isNilViews(app.config.Views) {
			if err := app.config.Views.Load(); err != nil {
				log.Warnf("failed to load views: %v", err)
			}
		}

		// create fasthttp server
		app.server = &fasthttp.Server{
			Logger:       &disableLogger{},
			LogAllErrors: false,
			ErrorHandler: app.serverErrorHandler,
		}

		// fasthttp server settings
		app.server.Handler = app.selectRequestHandler()
		app.server.Name = app.config.ServerHeader
		app.server.Concurrency = app.config.Concurrency
		app.server.NoDefaultDate = app.config.DisableDefaultDate
		app.server.NoDefaultContentType = app.config.DisableDefaultContentType
		app.server.DisableHeaderNamesNormalizing = app.config.DisableHeaderNormalizing
		app.server.DisableKeepalive = app.config.DisableKeepalive
		// A response written while the server shuts down is the last on its connection, and says so: a sender
		// that intends to close a connection SHOULD send the "close" option (RFC 9112 Section 9.6), without
		// which the client learns it only when its next request fails. Until the server is told to stop,
		// closeConnection does the same.
		app.server.CloseOnShutdown = true
		app.server.MaxRequestBodySize = app.config.BodyLimit
		app.server.NoDefaultServerHeader = app.config.ServerHeader == ""
		app.server.ReadTimeout = app.config.ReadTimeout
		app.server.WriteTimeout = app.config.WriteTimeout
		app.server.IdleTimeout = app.config.IdleTimeout
		app.server.ReadBufferSize = app.config.ReadBufferSize
		app.server.WriteBufferSize = app.config.WriteBufferSize
		app.server.GetOnly = app.config.GETOnly
		app.server.ReduceMemoryUsage = app.config.ReduceMemoryUsage
		app.server.InlineCompression = app.config.InlineCompression
		app.server.StreamRequestBody = app.config.StreamRequestBody
		// fasthttp pre-parses a streamed multipart body of any length before the
		// handler runs; MultipartForm parses it on demand within BodyLimit instead.
		app.server.DisablePreParseMultipartForm = app.config.DisablePreParseMultipartForm || app.config.StreamRequestBody
		// Registered before the server serves, as fasthttp asks for: a Listen with HTTP2 can come while another one
		// serves. NextProto also has the server's own TLSConfig offer it, which is for ListenConfig.HTTP2 to decide.
		app.server.NextProto(alpnHTTP2, app.serveHTTP2)
		app.server.TLSConfig = nil
	}()

	// Register the Services shutdown handler once the app is initialized and unlocked.
	app.Hooks().OnPostShutdown(func(_ error) error {
		for _, target := range app.appsInnermostFirst() {
			owner := target
			if target.configured.ServicesShutdownContextProvider == nil {
				owner = app
			}
			if err := target.shutdownServices(owner.servicesShutdownCtx()); err != nil {
				log.Errorf("failed to shutdown services: %v", err)
			}
		}
		if app.sharedState != nil && app.sharedState.storage != nil {
			if err := app.sharedState.Close(); err != nil {
				log.Errorf("failed to close sharedState: %v", err)
			}
		}
		return nil
	})

	return app
}

// ErrorHandler is the application's method in charge of finding the
// appropriate handler for the given request. It searches any mounted
// sub fibers by their prefixes and if it finds a match, it uses that
// error handler. Otherwise, it uses the configured error handler for
// the app, which if not set is the DefaultErrorHandler.
//
// While it runs, ctx.Next returns ErrNotFound instead of running the
// handlers behind the one that returned err.
//
// An error handler that restarts the routing can end up here again, by a
// middleware that calls ErrorHandler. After ten such runs, err is returned
// instead of running it once more.
//
// An error handler that returns an error has failed: the response loses its
// body, and the caller answers with a 500.
func (app *App) ErrorHandler(ctx Ctx, err error) error {
	// Once fasthttp holds a timeout response, writes are ignored and the
	// timed-out handler may still be writing: leave the context alone.
	if ctx.RequestCtx().LastTimeoutErrorResponse() != nil {
		return nil
	}

	runs, wasOver, ok := ctx.enterErrorHandler()
	if !ok {
		return err
	}
	defer ctx.leaveErrorHandler(runs, wasOver)
	if refusesRange(err) {
		freshness.Mark(ctx.RequestCtx()) // no cache keys on Range
	}
	if watching.Load() {
		defer resumeWatch(ctx, pauseWatch(ctx))
	}

	// Fast path: no mounted sub-apps, so no prefix lookup is needed
	if len(app.mountFields.appListKeys) == 0 && len(app.mountFields.domainAppList) == 0 {
		return runErrorHandler(app.config.ErrorHandler, ctx, err)
	}

	var (
		mountedErrHandler  ErrorHandler
		mountedErrApp      *App
		mountedErrParts    int
		mountedPrefixParts int
	)

	for prefix, subApp := range app.mountsFor(ctx.failedRoute()) {
		if app.mountCoversPath(prefix, ctx.getDetectionPath()) {
			// Count slashes instead of splitting - more efficient
			parts := mountDepth(prefix)
			if (mountedErrHandler == nil || mountedErrParts < parts) && subApp.configured.ErrorHandler != nil {
				mountedErrHandler = subApp.config.ErrorHandler
				mountedErrApp = subApp
				mountedErrParts = parts
			}
			mountedPrefixParts = max(mountedPrefixParts, parts)
		}
	}

	// Sub-apps mounted on a domain answer only for a matching host, so their
	// error handler cannot be picked by path alone. The owner is considered
	// after the plain mounts, which lets a domain mount win a tie on path
	// depth: it matched the host too, so it is the more specific of the two.
	if owner := app.domainMountOwner(ctx); owner.outranks(mountedPrefixParts) {
		// A plain mount the owner supersedes did not serve the request, so its
		// handler is dropped rather than inherited. One enclosing the owner
		// still does, and an owner configuring no handler of its own inherits
		// it, as a nested mount inherits the handler of the mount it sits in.
		//
		// Unless the mount is one of the apps the owner sits in: a domain
		// mount at the root of a plain one covers exactly the paths that mount
		// does, and is as deep as it without being beside it.
		if owner.supersedes(mountedPrefixParts, mountedErrApp) {
			mountedErrHandler = nil
		}

		if handler := domainMountConfig(owner, appHasErrorHandler); handler != nil {
			mountedErrHandler = handler.config.ErrorHandler
		}
	}

	defer ctx.nextDone() // for a middleware that called this, and goes on
	if mountedErrHandler != nil {
		return runErrorHandler(mountedErrHandler, ctx, err)
	}

	return runErrorHandler(app.config.ErrorHandler, ctx, err)
}

// droppedFields describe a body that runErrorHandler or SendFile drops, next to those of filestream.DropBodyFields.
var droppedFields = []string{HeaderETag, HeaderContentDisposition}

// runErrorHandler runs handler for err. If it fails, the caller answers with a bare 500: the body that is dropped for it
// may be one that err has refused the client.
func runErrorHandler(handler ErrorHandler, ctx Ctx, err error) error {
	failure := handler(ctx, err)
	resp := &ctx.RequestCtx().Response
	switch {
	case ctx.RequestCtx().LastTimeoutErrorResponse() != nil:
		if !ctx.IsAbandoned() { // as timeout.New has done already
			ctx.Abandon()
		}
	case failure != nil:
		resp.ResetBody()
		resp.Header.SetContentType("")
		filestream.DropBodyFields(&resp.Header)
		fieldname.DelSet(&resp.Header, droppedFields)
		freshness.Withhold(&resp.Header)
	default:
	}
	return failure
}

const (
	// getOnlyAllow is the Allow value of the 405 that Config.GETOnly produces.
	getOnlyAllow = MethodGet + ", " + MethodHead

	// unsupportedTransferCodingMarker precedes the quoted coding in fasthttp's
	// error. The ErrUnsupportedTransferEncoding sentinel it wraps is not enough: it also
	// covers HTTP/1.0 and repeated fields, which are framing errors and stay 400,
	// and with Server.SecureErrorLogMessage it stands for every fault, the
	// coding included, which then stays 400 as well.
	unsupportedTransferCodingMarker = `unsupported transfer-encoding: "`
)

// serverErrorHandler is a wrapper around the application's error handler method
// user for the fasthttp server configuration. It maps a set of fasthttp errors to fiber
// errors before calling the application's error handler method.
func (app *App) serverErrorHandler(fctx *fasthttp.RequestCtx, err error) {
	// fasthttp reports a failed TLS handshake as the read error of a request that never arrived. One that net/http's server
	// has read did: that of HTTP/3 hands over a request before the handshake is complete.
	if state := fctx.TLSConnectionState(); state != nil && !state.HandshakeComplete && !requesthold.Bridged(fctx) {
		return
	}
	// Only user code can keep or time out the context, so where none can run fctx is answered in place.
	if app.answersInPlace(fctx) {
		app.answerRefusedRequest(fctx, err)
		return
	}

	// Bridge until fasthttp's ErrorHandler handles TimeoutError as its Handler does: it releases fctx without that
	// handling and panics on one a handler timed out, so the chain runs on a RequestCtx of its own such a handler can keep.
	rctx := new(fasthttp.RequestCtx)
	rctx.Init2(fctx.Conn(), app.server.Logger, true)
	rctx.SetRemoteAddr(fctx.RemoteAddr())
	fctx.Request.CopyTo(&rctx.Request)
	fctx.Response.CopyTo(&rctx.Response) // with the options the server set
	// The context the adaptor seeds from a net/http request; the other user values stay on fctx, which Rebind relies on.
	if ctx := fctx.UserValue(userContextKey); ctx != nil {
		rctx.SetUserValue(userContextKey, ctx)
	}
	app.answerRefusedRequest(rctx, err)

	if timeoutResp := rctx.LastTimeoutErrorResponse(); timeoutResp != nil {
		go httpbridge.LogPanic("the reset of a refused request", func() { wiretarget.CloseTimedOut(rctx) }) // no server does it
		if requesthold.Bridged(fctx) {
			// This keeps the connection, which the handler may still use, from another request. fasthttp's server closes its own.
			fctx.TimeoutErrorWithResponse(timeoutResp)
			return
		}
		timeoutResp.CopyTo(&fctx.Response)
		return
	}
	rctx.Response.CopyTo(&fctx.Response)
	fctx.Response.ImmediateHeaderFlush = rctx.Response.ImmediateHeaderFlush
	if rctx.Response.IsBodyStream() {
		stream := &refusedStream{Reader: rctx.Response.BodyStream(), from: &rctx.Response.Header, to: &fctx.Response.Header}
		fctx.Response.SetBodyStream(stream, rctx.Response.Header.ContentLength())
		requesthold.Rebind(rctx, &fctx.Response)
	}
	// Only fctx is reset, which closes the request's io.Closer values and waits for a flushed handler.
	rctx.VisitUserValuesAll(fctx.SetUserValue)
	requesthold.Follow(fctx)
}

// refusedStream is the body stream of a refused request's answer, moved off the RequestCtx the chain ran on. An adapted
// net/http handler sets its trailers on that one when the stream ends, so they are handed on to the response written.
type refusedStream struct {
	io.Reader
	from, to *fasthttp.ResponseHeader
}

func (s *refusedStream) Read(p []byte) (int, error) {
	n, err := s.Reader.Read(p)
	if errors.Is(err, io.EOF) {
		for _, key := range s.from.PeekTrailerKeys() {
			s.to.DelBytes(key)
			if s.to.AddTrailerBytes(key) != nil {
				continue
			}
			for _, value := range s.from.PeekAllTrailer(string(key)) {
				s.to.AddBytesV(string(key), value)
			}
		}
	}
	return n, err //nolint:wrapcheck // io.Reader passes io.EOF through as is
}

// Close and CloseWithError are each passed on to the stream that has it, as fasthttp calls both on a stream that does.
func (s *refusedStream) Close() error {
	if closer, ok := s.Reader.(io.Closer); ok {
		return closer.Close() //nolint:wrapcheck // the stream's own error
	}
	return nil
}

func (s *refusedStream) CloseWithError(err error) error {
	if closer, ok := s.Reader.(fasthttp.ReadCloserWithError); ok {
		return closer.CloseWithError(err)
	}
	return nil
}

// answersInPlace reports whether no user code can run for a request the server refused: no app configures an
// ErrorHandler, and its method has no routes or route handlers are skipped for it and the app has no Use handler.
func (app *App) answersInPlace(fctx *fasthttp.RequestCtx) bool {
	return (app.methodInt(utils.UnsafeString(fctx.Method())) == -1 || (!app.getOnlyRefuses(fctx) && !app.skip.hasUse)) &&
		!app.hasCustomErrorHandler()
}

// getOnlyRefuses reports whether GETOnly refuses the method of the request.
// Asked of the method, not ErrGetOnly, since a header error is reported first.
func (app *App) getOnlyRefuses(fctx *fasthttp.RequestCtx) bool {
	return app.server.GetOnly && !fctx.IsGet() && !fctx.IsHead()
}

// answerRefusedRequest runs the Use chain and the ErrorHandler for a request the server refused with err.
func (app *App) answerRefusedRequest(fctx *fasthttp.RequestCtx, err error) {
	connect := fctx.Request.Header.IsConnect() // before the Reset of the context or a handler can change the method
	// Acquire Ctx with fasthttp request from pool
	c := app.AcquireCtx(fctx)
	defer app.ReleaseCtx(c)

	var (
		errNetOP    *net.OpError
		netErr      net.Error
		timeoutErr  interface{ Timeout() bool }
		brokenChunk fasthttp.ErrBrokenChunk
	)

	matchedNetOP := errors.As(err, &errNetOP)
	matchedNetErr := errors.As(err, &netErr)

	switch {
	case err == nil:
		err = ErrBadRequest
	case matchedNetOP && errNetOP == nil:
		err = ErrBadGateway
	case errors.As(err, new(*fasthttp.ErrSmallBuffer)), errors.Is(err, fasthttp.ErrSmallReadBuffer):
		err = ErrRequestHeaderFieldsTooLarge
	case matchedNetOP && errNetOP.Timeout():
		err = ErrRequestTimeout
	case matchedNetErr:
		err = ErrBadGateway
	case errors.Is(err, fasthttp.ErrBodyTooLarge):
		err = ErrRequestEntityTooLarge
	case errors.Is(err, fasthttp.ErrGetOnly):
		err = ErrMethodNotAllowed
		// A 405 must carry Allow (RFC 9110 §15.5.6).
		c.Set(HeaderAllow, getOnlyAllow)
	case errors.Is(err, fasthttp.ErrUnsupportedRequestMethod):
		// A method that is not a token makes the request line malformed (RFC 9112 §3).
		err = ErrBadRequest
	case hasMessagePrefix(err, unsupportedTransferCodingMarker):
		// An unknown transfer coding is a 501, not a 400 (RFC 9112 §6.1).
		err = ErrNotImplemented
	case errors.As(err, &timeoutErr) && timeoutErr.Timeout(),
		errors.As(err, &brokenChunk) && strings.HasSuffix(brokenChunk.Error(), "timeout"):
		// fasthttp.ErrTimeout, as a stalled trailer returns it, is no net.Error;
		// ErrBrokenChunk does not unwrap to the read error it ends with.
		err = ErrRequestTimeout
	default:
		// Any other malformed request. The parser's message quotes the read buffer: the request line, the header
		// fields, those a proxy in front added among them, and the start of the body. The answer leaves it out.
		err = ErrBadRequest
	}

	// Seed the mapped status so middleware observes it instead of the default 200.
	// The ErrorHandler below still has the last word on what goes out.
	if fiberErr, matched := asFiberError(err); matched && fiberErr != nil {
		c.Status(fiberErr.Code)
	}
	// What the chain and the ErrorHandler leave is no response for the URL. The mark stays until the reset, which
	// waits for a flushed net/http handler that still reads the user values.
	refusal := errorreplay.Mark(fctx, err)

	// Route handlers never run for a refused request, also not when the ErrorHandler restarts routing.
	c.setSkipNonUseRoutes(true)
	// A method GETOnly refuses is not replayed: a Use handler that ends the chain would carry it out.
	methodRefused := app.getOnlyRefuses(fctx)
	// The trailers are dropped as the request handlers drop them, or the chain reads no header under their names. A host
	// they refuse is not replayed either: the chain would check one name and a Use handler read another.
	misread := lostProxyHeaders(c) || c.defaultCtx().cutsHost() || !dropTrailers(&fctx.Request)
	// A restart of the ErrorHandler does not run the chain either, whatever it has set on the request.
	c.defaultCtx().shouldSkipUseRoutes = misread
	if !misread && !methodRefused && c.getMethodInt() != -1 {
		refusal.SetInChain(true)
		_, nextErr := app.next(c.defaultCtx())
		refusal.SetInChain(false)
		if nextErr != nil && !errors.Is(nextErr, ErrNotFound) && !errors.Is(nextErr, ErrMethodNotAllowed) {
			log.Errorf("serverErrorHandler: middleware traversal failed: %s", scrubbed(nextErr))
		}
		if fctx.LastTimeoutErrorResponse() != nil {
			return // the handler that timed out may still write the response
		}
		if protocol := c.Protocol(); fctx.Response.StatusCode() == StatusMisdirectedRequest && (protocol == "HTTP/2" || protocol == "HTTP/3") {
			return // the client asks another server, whatever this one has against the request
		}
		// Route guards were skipped too: drop the chain's body, which an ErrorHandler calling SendStatus would send, and with
		// it the type, which is that of the body.
		if fctx.Response.IsBodyStream() || len(fctx.Response.Body()) > 0 {
			fctx.Response.Header.SetContentType("")
		}
		fctx.Response.ResetBody()
	}

	// The error is the server's, not one of the route the chain ended at.
	c.nextOK()
	if catch := app.ErrorHandler(c, err); catch != nil && fctx.LastTimeoutErrorResponse() == nil {
		log.Errorf("serverErrorHandler: failed to call ErrorHandler: %s", scrubbed(catch))
		_ = c.SendStatus(StatusInternalServerError) //nolint:errcheck // It is fine to ignore the error here
		return
	}
	// As after the handlers: an ErrorHandler that answers with a 205 sends no content.
	if !c.IsAbandoned() && finish.Needed(fctx.Response.StatusCode(), connect) {
		finish.Response(fctx, connect)
	}
}

// lostProxyHeaders reports whether c stands for a request of a trusted proxy without its header fields, as fasthttp drops
// them all with a header section it cannot read. Middleware would take the proxy for the client.
func lostProxyHeaders(c Ctx) bool {
	return len(fieldname.Received(c.Request())) == 0 && c.IsProxyTrusted()
}

// scrubbed returns err as %v prints it, for a line of the log: it may quote what the client sent.
func scrubbed(err error) []byte {
	return logtemplate.ScrubControls(fmt.Append(nil, err), 0)
}

// hasMessagePrefix reports whether an error in err's chain starts with prefix.
// fasthttp starts each text with its own words, so the request bytes it quotes can't match.
func hasMessagePrefix(err error, prefix string) bool {
	for ; err != nil; err = errors.Unwrap(err) {
		if strings.HasPrefix(err.Error(), prefix) {
			return true
		}
	}
	return false
}

// startupProcess Is the method which executes all the necessary processes just before the start of the server.
func (app *App) startupProcess() {
	subTwins := app.prepareRoutes()

	// Hooks fire after the lock is released so they may call locking app methods, sub-apps' included.
	app.fireOnRouteHooks(nil)
	for _, sub := range subTwins {
		sub.app.fireOnRouteHooks(nil)
	}
}

// prepareRoutes prepares the routes for a start, waiting for another start to have done so, queues the OnRoute
// notifications of the automatic HEAD routes it created, and returns the mounted apps whose notifications to fire.
func (app *App) prepareRoutes() []subAppTwins {
	app.startupMutex.Lock()
	defer app.startupMutex.Unlock()
	twins, subTwins, regexes := app.prepareStartup()
	// Every HEAD route notification is queued first, so a RegexHandler or a hook that fails below leaves the
	// rest for the next start.
	for _, sub := range subTwins {
		sub.app.queueRouteHooks(sub.twins)
	}
	app.queueRouteHooks(twins)

	// The RegexHandler and Analyze calls held back while mounts were expanded under the lock, so a bad pattern
	// still fails the start and the handler may call locking app methods.
	app.resolveDeferredConstraints(regexes)
	return subTwins
}

// prepareStartup does the work of startupProcess under the router lock, released even if that
// panics, and returns the automatic HEAD routes created for the app and for each mounted app, and the
// regex() matchers of mounted routes whose RegexHandler call waits for the lock to be released.
func (app *App) prepareStartup() ([]*Route, []subAppTwins, []*deferredConstraint) {
	app.mutex.Lock()
	defer app.mutex.Unlock()

	app.hookConnState()
	// Collect every mounted app first, nested ones included, so all get their automatic HEAD routes.
	app.collectSubApps()
	twins := app.ensureAutoHeadRoutesLocked()
	var subTwins []subAppTwins
	for _, mount := range app.mountFields.appList {
		if mount == nil {
			continue
		}
		// Every mounted app is listed, with no new HEAD routes too, so the notifications a failed hook left pending
		// on it are retried by this start.
		subTwins = append(subTwins, subAppTwins{app: mount.app, twins: mount.app.ensureAutoHeadRoutes()})
	}
	app.mountStartupProcess()
	subTwins = append(subTwins, app.takeCreatedTwinsLocked()...)

	// build route tree stack
	app.buildTree()

	return twins, subTwins, app.takeDeferredConstraintsLocked()
}

// subAppTwins pairs a mounted app with the HEAD routes created for it at startup.
type subAppTwins struct {
	app   *App
	twins []*Route
}

// hookConnState makes the server report new and closed connections to the TLS
// handler, keeping a user ConnState callback. A connection is reported new
// while it can still say what it wraps, which is what lets its record be found
// again at close. A callback set since is wrapped in turn, or it would replace
// the hook for good; the hook itself is left alone. The caller holds app.mutex.
func (app *App) hookConnState() {
	if app.server == nil || sameFunc(app.server.ConnState, app.connStateHook) {
		return
	}
	user := app.server.ConnState
	app.connStateHook = func(conn net.Conn, state fasthttp.ConnState) {
		// StateHijacked is terminal too: fasthttp never reports StateClosed after
		// it, so a hijacked connection (every WebSocket upgrade) would strand its
		// record.
		if state == fasthttp.StateNew || state == fasthttp.StateClosed || state == fasthttp.StateHijacked {
			app.mutex.Lock()
			handler := app.tlsHandler
			app.mutex.Unlock()
			if handler != nil {
				if state == fasthttp.StateNew {
					handler.track(conn)
				} else {
					handler.forget(conn)
				}
			}
		}
		if user != nil {
			user(conn, state)
		}
	}
	app.server.ConnState = app.connStateHook
}

// hookServer runs right before serving, after the OnListen hooks and BeforeServeFunc
// that startupProcess precedes, so a callback they assign is wrapped too.
func (app *App) hookServer() {
	app.mutex.Lock()
	app.hookConnState()
	app.hookRequestBody()
	app.mutex.Unlock()

	app.hookHeaderReceived()
}

// hookHeaderReceived makes the server close the connection after a request that
// carries both Content-Length and Transfer-Encoding (RFC 9112 §6.1), keeping a
// user HeaderReceived callback. It must run before the body is decoded: after that
// fasthttp has replaced the length and dropped the Content-Length value. Call it
// right before the server serves: it wraps the callback set by then, in
// ListenConfig.BeforeServeFunc too, and one replaced since an earlier start. Its
// own hook is left alone: Test and a listener run on one server at the same time,
// and the connections they serve read the callback.
func (app *App) hookHeaderReceived() {
	app.mutex.Lock()
	defer app.mutex.Unlock()

	if app.server == nil || sameFunc(app.server.HeaderReceived, app.headerHook) {
		return
	}
	user := app.server.HeaderReceived
	if user != nil && !app.limitsBody {
		app.limitsBody = true
	}
	var hook func(*fasthttp.RequestHeader) fasthttp.RequestConfig
	hook = func(header *fasthttp.RequestHeader) fasthttp.RequestConfig {
		if bothFramingFields(header) {
			header.SetConnectionClose()
		}
		// The zero value keeps the server's own limits and timeouts.
		var config fasthttp.RequestConfig
		if user != nil {
			config = user(header)
		}
		// Not in the hook of an earlier start, which the callback may still call: the limit it returns would be taken
		// for one the application has set.
		if app.readsBody && sameFunc(hook, app.headerHook) {
			app.limitBody(header, &config)
		}
		return config
	}
	app.headerHook = hook
	app.server.HeaderReceived = hook
}

// Run onListen hooks. If they return an error, panic.
func (app *App) runOnListenHooks(listenData *ListenData) {
	if err := app.hooks.executeOnListenHooks(listenData); err != nil {
		panic(err)
	}
}

func (app *App) applyNameToRegistration(regID uint64, name string) {
	if regID == 0 {
		return
	}

	app.mutex.Lock()
	named := app.nameRegistrationLocked(regID, name)
	app.mutex.Unlock()

	app.fireOnNameHooks(named)
}

// nameRegistrationLocked names the entries of regID and returns a snapshot of the last for the OnName hooks.
func (app *App) nameRegistrationLocked(regID uint64, name string) *Route {
	named := app.nameRoutesLocked(regID, name)
	if named == nil {
		return nil
	}
	// The names GetRoute looks up are those of the last buildTree, which this is not one of.
	app.routeNames.Store(nil)
	app.bumpRoutesRevision()
	if len(app.hooks.onName) == 0 {
		return nil
	}
	// Snapshot under the lock: the hook runs without it.
	return app.copyRoute(named)
}

func (app *App) fireOnNameHooks(named *Route) {
	if named == nil {
		return
	}
	if err := app.hooks.executeOnNameHooks(named); err != nil {
		panic(err)
	}
}

// nameRoutesLocked names the entries of regID and the auto-HEAD twin of each GET, returning the last named.
func (app *App) nameRoutesLocked(regID uint64, name string) *Route {
	var (
		gets  []*Route
		named *Route
	)
	// The prefix is the name of the group the registration was made through: a route two groups registered
	// carries the group of the later one, which is not this registration's when it is the earlier.
	group, recorded := app.regGroups[regID]
	setName := func(route *Route) {
		if !recorded {
			group = route.group
		}
		route.Name = name
		if group != nil {
			route.Name = group.name + name
		}
	}
	app.applyToRegIDLocked(regID, func(route *Route) {
		setName(route)
		if route.Method == MethodGet && !route.use {
			gets = append(gets, route)
		}
		named = route
	})
	if len(gets) == 0 {
		return named
	}
	headIndex := app.methodInt(MethodHead)
	if headIndex == -1 {
		return named
	}
	for _, get := range gets {
		if twin := app.autoHeadTwinLocked(headIndex, get); twin != nil {
			twin.Name = get.Name
		}
	}
	return named
}
