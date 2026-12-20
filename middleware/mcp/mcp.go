// Package mcp exposes the tools of a Fiber app over the Model Context Protocol's
// Streamable HTTP transport, so that an MCP client can call them.
//
// The protocol and the transport are the official Go SDK's
// (github.com/modelcontextprotocol/go-sdk). This package mounts the SDK's HTTP
// handler in the app and gives a tool, a resource and a prompt the shape of a
// Fiber handler; Server.MCP returns the SDK's server for what is not wrapped here,
// whose handlers get the Fiber context of their call from FromContext.
//
// The handler answers every request that reaches it, so it does not authenticate
// them: register it behind the middleware that does, such as keyauth or basicauth.
// That middleware does not say whose a session is: anyone who passes it and holds
// the Mcp-Session-Id of a session can use the session, unless Config.SessionOwner
// names who a request is from, or the SDK's own auth.RequireBearerToken, mounted
// with adaptor.HTTPMiddleware, authenticates the requests. A request a browser
// sent for a page of another origin is refused unless Config.AllowedOrigins has
// the origin.
package mcp

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"reflect"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/gofiber/utils/v2"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/log"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
)

// ErrNoContext is returned by a tool, a resource or a prompt whose call came with
// no request of a Fiber app: over another transport connected through Server.MCP,
// or after the request that carried the call was answered.
var ErrNoContext = errors.New("mcp: the handler was not called for a request of a Fiber app")

// ErrOriginNotAllowed is returned for a request whose Origin is not the host
// the request was sent to and none of Config.AllowedOrigins.
var ErrOriginNotAllowed = fiber.NewError(fiber.StatusForbidden, "mcp: the origin of the request is not allowed")

// ErrSessionOwner is returned for a request in a session that Config.SessionOwner
// names another owner for than for the request that opened the session.
var ErrSessionOwner = fiber.NewError(fiber.StatusForbidden, "mcp: the session is another's")

// errToolPanicked answers a call whose tool panicked, or a Local it stored as the call's context closed it. The panic itself is logged with its stack and not sent to the
// client, as the response to a request whose net/http handler panicked tells no more than that.
var errToolPanicked = errors.New("mcp: the tool panicked")

const (
	// statelessProtocol is the first revision of the protocol that has no sessions: each request of it stands on its
	// own and says in protocolHeader which revision it is of, which the revisions before it only say once a session
	// is open.
	statelessProtocol = "2026-07-28"
	protocolHeader    = "Mcp-Protocol-Version"
	sessionHeader     = "Mcp-Session-Id"
	// requestHeader is the header the middleware names a request of a session in, for the calls the request
	// carries to find it by (see requestIndex). It is the middleware's own: one a client sends is dropped, and a
	// tool does not see it.
	requestHeader = "X-Fiber-Mcp-Request"
)

// entryKey is the key under which the context of a request served without a session holds its requestEntry, which
// the calls it carries find in their own context: the SDK runs them on it.
type entryKey struct{}

// errHandlerPanicked answers a request other than the call of a tool whose handler panicked: the panic is logged
// with its stack and not sent to the client either.
var errHandlerPanicked = errors.New("mcp: the handler panicked")

// callKey is the key under which the context of a message the SDK handles holds its call (see Server.receive).
type callKey struct{}

// ownerKey is the key under which the handler leaves the SDK's handler who a request is from, for a server with
// Config.SessionOwner (see sessionRequest).
type ownerKey struct{}

// sessionRequest is what the handler and the SDK's handler tell each other of a request, for a server with
// Config.SessionOwner. The handler has the Fiber context to ask who the request is from, and the SDK's handler the
// request as the SDK reads it, which is where the session of the request is to be read: the two do not read a
// header that repeats alike, and a request must not be asked for its owner in one session and served in another.
type sessionRequest struct {
	owner     string // who the request is from
	session   string // the session the request names, if it is served in one
	inSession bool   // the request is served by the handler with sessions
	refused   bool   // the session is another's: the request was not served
}

// ctxKey is the key under which the handler leaves the request's app for the SDK's handler, which builds the Fiber
// context of each tool call of the request in it (see requestEntry.acquire).
type ctxKey struct{}

// ToolHandler is a tool: it is called with the context of the call, a Fiber
// context and the arguments the client sent, decoded into In, and returns its
// result as Out.
//
// ctx is canceled when the client gives the call up, so a long tool returns from
// it. A client in a session cancels a call with a message; a client of a protocol
// revision without sessions closes the request, which is noticed within a few
// StreamKeepAlive on a streamed response and not at all on one sent in one piece
// (see Config.Transport).
//
// c is a context of the call's own, which holds what the request that carried
// the call held when it reached the handler: its method, path, headers, IP and
// Locals, and c.Context() answers with the values of that request's context. It
// reads the Locals and the headers an earlier middleware set, but it is not the
// request's: what a tool writes to it reaches no response, the route's params are
// not set, and a value a Local holds is the request's own, which the middleware
// that stored it may change or release once the response streams. A value a tool
// stores in a Local is closed when the tool returns if it is an io.Closer, as one
// of a request is when the request ends. c is valid only until the tool returns:
// do not keep it.
//
// An error is returned to the client as a failed tool result, as is a panic, which
// is logged with its stack; the status of the response stays 200.
type ToolHandler[In, Out any] func(ctx context.Context, c fiber.Ctx, in In) (Out, error)

// Server is an MCP server whose tools are registered with Tool and whose
// Handler serves it. Register the tools before the app starts.
type Server struct {
	server   *gomcp.Server
	handler  fiber.Handler
	owners   *sessionOwners // nil without Config.SessionOwner
	requests requestIndex
	hook     sync.Once // adds receive to the SDK's server
}

// origins are the origins a request may name in its Origin header beside the host it was sent to.
type origins struct {
	allowed []string // each a scheme and a host, in lower case
	all     bool
}

// newOrigins reads the origins of Config.AllowedOrigins, and panics on one that is no origin: a mistake in it
// would refuse the pages it was meant to allow, or allow others.
func newOrigins(list []string) origins {
	var o origins
	for _, origin := range list {
		if origin == "*" {
			o.all = true
			continue
		}
		u, err := url.Parse(origin)
		if err != nil || u.Scheme == "" || u.Host == "" || u.Opaque != "" || u.User != nil ||
			(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
			panic("mcp: AllowedOrigins holds " + strconv.Quote(origin) + `, which is no origin such as "https://app.example.com"`)
		}
		o.allowed = append(o.allowed, originOf(u))
	}
	return o
}

// originOf returns the origin u names as every origin is compared: its scheme, which is parsed to lower case, and
// its host in lower case, without the port when it is the scheme's own, which a browser leaves out.
func originOf(u *url.URL) string {
	host := strings.ToLower(u.Host)
	if port := usualPort(u.Scheme); port != "" {
		host = strings.TrimSuffix(host, ":"+port)
	}
	return u.Scheme + "://" + host
}

// usualPort returns the port of a scheme, for those a page is loaded over.
func usualPort(scheme string) string {
	switch scheme {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

// allows reports whether the request on c may be served as far as its Origin goes: it has none, as a request no
// browser sent, or it names the host the request was sent to, under whatever scheme, as a proxy in front may have
// ended the TLS of a page the browser loaded over it, or it names one of the allowed origins.
func (o origins) allows(c fiber.Ctx) bool {
	origin := c.Get(fiber.HeaderOrigin)
	if origin == "" || o.all {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return false // "null", the origin of a page that has none to name, among them
	}
	return sameHost(u, c.Host()) || slices.Contains(o.allowed, originOf(u))
}

// sameHost reports whether origin names host, the host and port a request was sent to. A port left out on either
// side is the one of the origin's scheme.
func sameHost(origin *url.URL, host string) bool {
	sent, usual := url.URL{Host: host}, usualPort(origin.Scheme)
	return utils.EqualFold(origin.Hostname(), sent.Hostname()) && cmp.Or(origin.Port(), usual) == cmp.Or(sent.Port(), usual)
}

// ownersSweepAt is the number of sessions sessionOwners records before it first looks for those that are gone.
const ownersSweepAt = 64

// sessionOwners records, for a server with Config.SessionOwner, who opened each session. A session the client
// deleted is taken off as it is; one the server closed, as it does an idle one, is found gone when the record has
// grown to twice what it held the last time it was looked through.
type sessionOwners struct {
	owner   map[string]string // by session ID
	mu      sync.Mutex
	sweepAt int
}

// bind records that the session id is owner's. live reports whether the server still has a session.
func (o *sessionOwners) bind(id, owner string, live func(id string) bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.owner) >= max(o.sweepAt, ownersSweepAt) {
		for known := range o.owner {
			if !live(known) {
				delete(o.owner, known)
			}
		}
		o.sweepAt = 2 * len(o.owner)
	}
	o.owner[id] = owner
}

// owns reports whether owner may use the session id: it opened it, or the record has no such session, which is
// then the SDK's to refuse.
func (o *sessionOwners) owns(id, owner string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	known, ok := o.owner[id]
	return !ok || known == owner
}

// forget takes the session id, which ended, off the record.
func (o *sessionOwners) forget(id string) {
	o.mu.Lock()
	delete(o.owner, id)
	o.mu.Unlock()
}

// liveSessions returns a function that reports whether the SDK's server has a session, read of the server the
// first time it is asked.
func (s *Server) liveSessions() func(id string) bool {
	var ids map[string]struct{}
	return func(id string) bool {
		if ids == nil {
			ids = map[string]struct{}{}
			for session := range s.server.Sessions() {
				ids[session.ID()] = struct{}{}
			}
		}
		_, ok := ids[id]
		return ok
	}
}

// requestIndex maps, for as long as a request of a session is answered, the name the middleware gave the request
// to what the calls it carries read of it. A session's tools are called on the context of the request that opened
// the session rather than of the request carrying the call, so the context cannot carry it; the SDK hands the tool
// that request's header, in which the name is (see requestHeader).
type requestIndex struct {
	m  map[string]*requestEntry
	mu sync.Mutex
}

// lastRequest is the number the last name of a request was made of. The names are of all servers: two of them may
// serve one SDK server, each of which then looks a name up, and finds only its own.
var lastRequest atomic.Uint64

// requestEntry is what the tool calls of a request read of it, taken as the SDK's handler started on it, and the
// number of those calls the SDK is running. A requestEntry is never copied after its first use.
type requestEntry struct {
	ctx    context.Context      //nolint:containedctx // the context the SDK's handler was given, for c.Context() of a call
	req    *http.Request        // the request: its method, target, header, host and remote address
	locals *requesthold.Context // the Locals the request had when it reached the handler, and the address it arrived at
	app    *fiber.App           // the app the request ran on, whose context a call is given
	index  *requestIndex        // the index of the server that answers the request, which counts the calls
	calls  sync.WaitGroup
	ended  bool // the request was answered: no call is counted on it anymore
}

// begin indexes e and returns the name it is indexed under.
func (i *requestIndex) begin(e *requestEntry) string {
	name := strconv.FormatUint(lastRequest.Add(1), 36)
	i.mu.Lock()
	i.m[name] = e
	i.mu.Unlock()
	return name
}

// take returns the entry indexed under name and counts a call on it.
func (i *requestIndex) take(name string) (*requestEntry, bool) {
	i.mu.Lock()
	e, ok := i.m[name]
	if ok {
		e.calls.Add(1)
	}
	i.mu.Unlock()
	return e, ok
}

// hold counts a call on e, the entry a call found in its own context, unless the request was answered.
func (i *requestIndex) hold(e *requestEntry) bool {
	i.mu.Lock()
	ok := !e.ended
	if ok {
		e.calls.Add(1)
	}
	i.mu.Unlock()
	return ok
}

// end stops answering for e, indexed under name unless that is empty, and waits for the calls counted on it.
// fasthttp reuses a request once its handler returns, and the context of a call the SDK goes on running after the
// request's context is canceled is built of the request's header, which must not be read past that.
func (i *requestIndex) end(name string, e *requestEntry) {
	i.mu.Lock()
	e.ended = true
	delete(i.m, name)
	i.mu.Unlock()
	e.calls.Wait()
}

// entryOf returns the entry of the request that carried req, a message the SDK handles on ctx, and counts a call on
// it. The request of a session is found by the name the middleware gave it, and one served without a session in
// ctx, which is then the request's own.
func (s *Server) entryOf(ctx context.Context, req gomcp.Request) (*requestEntry, bool) {
	// A message over another transport connected through MCP comes with no request.
	if extra := req.GetExtra(); extra != nil {
		if name := extra.Header.Get(requestHeader); name != "" {
			return s.requests.take(name)
		}
	}
	e, ok := ctx.Value(entryKey{}).(*requestEntry)
	return e, ok && e.index.hold(e)
}

// call is the Fiber context of a message the SDK handles for a request, which is built when a handler first asks
// for it and given back once the message is handled (see requestEntry.acquire).
type call struct {
	entry *requestEntry
	c     fiber.CustomCtx
	cc    *callCtx
	mu    sync.Mutex
	done  bool // the message was handled: the context is no handler's anymore
}

// ctx returns the Fiber context of the call, unless its message was handled.
func (k *call) ctx() (fiber.Ctx, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.done {
		return nil, false
	}
	if k.c == nil {
		k.c, k.cc = k.entry.acquire()
	}
	return k.c, true
}

// release gives back the Fiber context of the call, if a handler asked for it. It closes the Locals the handler
// stored, and one may panic.
func (k *call) release() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.done = true
	if c, cc := k.c, k.cc; c != nil {
		k.c, k.cc = nil, nil
		k.entry.release(c, cc)
	}
}

// receive is the middleware the server runs every request it receives through: it gives the context of a request
// that came with a request of a Fiber app its call, for FromContext, and gives the call's Fiber context back once
// the request is handled, by the handler and by the middleware an app added around it. A panic of those, or of a
// Local the handler stored as the context closes it, is answered with an error, as the recover middleware answers
// that of a Fiber handler: the SDK runs a handler on a goroutine of its own, which the panic would take the process
// down with. The call of a tool is answered with a failed tool result, as an error of the tool is.
func (s *Server) receive(next gomcp.MethodHandler) gomcp.MethodHandler {
	//nolint:nonamedreturns // the recover sets them
	return func(ctx context.Context, method string, req gomcp.Request) (result gomcp.Result, err error) {
		if _, given := ctx.Value(callKey{}).(*call); given {
			return next(ctx, method, req) // by another server that serves the same SDK server
		}
		e, ok := s.entryOf(ctx, req)
		if !ok {
			return next(ctx, method, req)
		}
		defer e.calls.Done()
		k := &call{entry: e}
		defer func() {
			if rec := recover(); rec != nil {
				log.Errorw("panic recovered in MCP handler", "method", method, "panic", rec, "stack", string(debug.Stack()))
				result, err = panicked(method, req)
			}
		}()
		// After the recover, so that it runs first: it closes the Locals the handler stored, and one may panic.
		defer k.release()
		return next(context.WithValue(ctx, callKey{}, k), method, req)
	}
}

// panicked returns what answers req, a message of the method whose handler panicked: nothing for a notification,
// which has no answer, a failed tool result for the call of a tool, and an error for any other request. None tells
// the client more than that the handler panicked.
func panicked(method string, req gomcp.Request) (gomcp.Result, error) {
	switch {
	case !req.GetID().IsValid():
		return nil, nil //nolint:nilnil // a notification is answered with neither
	case method == "tools/call":
		result := new(gomcp.CallToolResult)
		result.SetError(errToolPanicked)
		return result, nil
	default:
		return nil, errHandlerPanicked
	}
}

// FromContext returns the Fiber context of the call a handler of the SDK's server runs for: a tool, a resource or a
// prompt registered on Server.MCP, or a middleware added to it before the app starts, for the requests it is run
// for. ctx is the context the handler was given. The Fiber context is the one ToolHandler describes, and is valid
// until the handler returns, or the middleware. There is none for a context that is not a handler's, for a message
// that came with no request of a Fiber app, as over another transport connected through Server.MCP, nor for a
// notification, which the SDK handles once the request that carried it was answered.
func FromContext(ctx context.Context) (fiber.Ctx, bool) {
	_, c, ok := callOf(ctx)
	return c, ok
}

// callOf returns the call ctx holds and its Fiber context, if ctx is that of a message that came with a request of a
// Fiber app and is being handled.
func callOf(ctx context.Context) (*call, fiber.Ctx, bool) {
	k, ok := ctx.Value(callKey{}).(*call)
	if !ok {
		return nil, nil, false
	}
	c, ok := k.ctx()
	return k, c, ok
}

// isStateless reports whether a request that says it is of the protocol version is served without a session: one
// of a revision that has none, whatever its method, as a client of it has no stream to open and no session to end.
// A version is the date of its revision, and what is none is left to the handler with sessions, which refuses a
// version it does not know.
func isStateless(version string) bool {
	return len(version) == len(statelessProtocol) && version >= statelessProtocol && version[0] <= '9'
}

// New creates a new MCP server.
func New(config ...Config) *Server {
	cfg := configDefault(config...)
	server := cfg.Server
	if server == nil {
		server = gomcp.NewServer(&gomcp.Implementation{Name: cfg.Name, Version: cfg.Version}, nil)
	}
	s := &Server{server: server, requests: requestIndex{m: map[string]*requestEntry{}}}
	allowed := newOrigins(cfg.AllowedOrigins)
	if cfg.SessionOwner != nil && !cfg.Transport.Stateless {
		s.owners = &sessionOwners{owner: map[string]string{}}
	}
	getServer := func(*http.Request) *gomcp.Server { return s.server }
	// A request of a revision without sessions is served by a stateless handler of the SDK, which is the only one
	// that takes it, and any other by one with sessions, unless the server has none.
	opts := cfg.Transport
	opts.Stateless, opts.PropagateRequestCancellation = true, true
	stateless := gomcp.NewStreamableHTTPHandler(getServer, &opts)
	var sessions *gomcp.StreamableHTTPHandler
	if !cfg.Transport.Stateless {
		opts = cfg.Transport
		opts.SessionTimeout = max(opts.SessionTimeout, 0) // the SDK keeps an idle session for 0
		sessions = gomcp.NewStreamableHTTPHandler(getServer, &opts)
	}
	// The SDK keeps the stream of a POST alive itself, not the standalone one, which only a session has.
	keepAlive := cfg.Transport.StreamKeepAlive
	adapted := adaptor.HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ctx context.Context = newSteadyContext(r.Context())
		r.Header.Del(requestHeader) // the name of a request is the middleware's to give
		transport, inSession := stateless, false
		if sessions != nil && !isStateless(r.Header.Get(protocolHeader)) {
			transport, inSession = sessions, true
		}
		if sr, owned := r.Context().Value(ownerKey{}).(*sessionRequest); owned && inSession {
			sr.inSession, sr.session = true, r.Header.Get(sessionHeader)
			if !s.owners.owns(sr.session, sr.owner) {
				sr.refused = true
				return // the handler answers it
			}
		}
		switch {
		case r.Method == http.MethodPost: // the only requests that carry tool calls
			if !inSession {
				// The client of a request without a session gives a call up by closing the request, which the
				// write that then fails tells of: it cancels the context, and the SDK the calls of the request.
				streamCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				w, ctx = &cancelWriter{ResponseWriter: w, cancel: cancel}, streamCtx
			}
			// The handler below leaves the app, and the adaptor hands the request over with the Locals.
			app, hasApp := r.Context().Value(ctxKey{}).(*fiber.App)
			locals, hasLocals := r.Context().(*requesthold.Context)
			if hasApp && hasLocals {
				e := &requestEntry{req: r, locals: locals, app: app, index: &s.requests}
				name := ""
				if inSession {
					e.ctx = ctx
					name = s.requests.begin(e)
					r.Header.Set(requestHeader, name)
				} else {
					ctx = context.WithValue(ctx, entryKey{}, e)
					e.ctx = ctx
				}
				defer s.requests.end(name, e)
			}
		case r.Method == http.MethodGet && inSession && keepAlive > 0:
			streamCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			kw := newKeepAliveWriter(w, keepAlive, cancel)
			defer kw.finish()
			w, ctx = kw, streamCtx
		default:
		}
		transport.ServeHTTP(w, r.WithContext(ctx)) //nolint:contextcheck // the request's own context, made stable
	}))
	s.handler = func(c fiber.Ctx) error {
		if !allowed.allows(c) {
			return ErrOriginNotAllowed
		}
		// With the first request rather than in New, so that it runs before the middleware an app added to the
		// SDK's server since, which then finds the call in its context: the SDK runs the last one added first.
		s.hook.Do(func() { s.server.AddReceivingMiddleware(s.receive) })
		c.Locals(ctxKey{}, c.App())
		if s.owners == nil {
			return adapted(c)
		}
		// A request in a session is its owner's only; one in no session opens one, which the SDK names in the
		// response, or is refused by the SDK. Which it is, the SDK's handler tells (see sessionRequest). The owner
		// is copied, as the name of the session is below: either may be read of the request, which fasthttp reuses.
		sr := &sessionRequest{owner: utils.CopyString(cfg.SessionOwner(c))}
		c.Locals(ownerKey{}, sr)
		err := adapted(c)
		switch {
		case sr.refused:
			return ErrSessionOwner
		case !sr.inSession:
		case sr.session == "":
			if opened := c.GetRespHeader(sessionHeader); opened != "" {
				s.owners.bind(utils.CopyString(opened), sr.owner, s.liveSessions())
			}
		case c.Method() == fiber.MethodDelete && c.Response().StatusCode() < fiber.StatusMultipleChoices:
			s.owners.forget(sr.session)
		default:
		}
		return err
	}
	return s
}

// steadyContext is the context of the request the SDK's handler receives. The SDK leaves goroutines
// reading it after the handler returned, and keeps the context of the request that opened a session
// for the session's life; the context the adaptor gives the request answers Done, Deadline and Err
// from the fasthttp request, which is reused for the next request once the handler returned, as a
// net/http server's context, which is canceled when the handler returns, is not. They are read
// once, while the request is current, and keep answering from that.
type steadyContext struct {
	context.Context //nolint:containedctx // it must keep answering Value once its request is recycled
	done            <-chan struct{}
	deadline        time.Time
	hasDeadline     bool
}

// newSteadyContext reads Done and Deadline of ctx, the context of a request that is current.
func newSteadyContext(ctx context.Context) steadyContext {
	deadline, hasDeadline := ctx.Deadline()
	return steadyContext{Context: ctx, done: ctx.Done(), deadline: deadline, hasDeadline: hasDeadline}
}

func (c steadyContext) Done() <-chan struct{} { return c.done }

func (c steadyContext) Deadline() (time.Time, bool) { return c.deadline, c.hasDeadline }

func (c steadyContext) Err() error {
	select {
	case <-c.done:
		return context.Canceled
	default:
		return nil
	}
}

// cancelWriter is the writer of the response to a request served without a session, whose client gives a call up
// by closing the request. fasthttp notices a client that left only on a write, where net/http's server notices it
// reading the connection and cancels the request's context: the write that fails cancels it here. The SDK writes a
// comment to a stream that carried nothing for StreamKeepAlive, so the client of a stream is missed within a few
// of those, and that of a response the SDK writes in one piece, as with JSONResponse, is not.
type cancelWriter struct {
	http.ResponseWriter
	cancel context.CancelFunc
}

func (w *cancelWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if err != nil {
		w.cancel()
	}
	return n, err //nolint:wrapcheck // the writer's own, as the SDK reads it
}

// Flush flushes the response, which the SDK asks of the writer it was given.
func (w *cancelWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// keepAliveWriter is the writer of the standalone stream of a session, which the SDK leaves silent until it has a
// message for the client: whenever the stream carried nothing for interval, it writes a comment, which a client
// ignores. fasthttp notices a client that left only on a write, where net/http's server notices it reading the
// connection and cancels the request's context, which ends the SDK's handler of the stream. The write that fails
// cancels it here, so that a client that left without a DELETE leaves no stream behind, which would hold a goroutine,
// the request and its connection, and keep its session from opening another stream. The comments start once the SDK
// flushed the stream, which commits its status.
type keepAliveWriter struct {
	http.ResponseWriter
	last     time.Time // of the last write
	cancel   context.CancelFunc
	stop     chan struct{} // closed once the SDK's handler returned
	done     chan struct{} // closed once the comments stopped
	interval time.Duration
	mu       sync.Mutex // orders the writes of the comments between those of the SDK, which writes an event in one
	started  bool       // the comments started
}

func newKeepAliveWriter(w http.ResponseWriter, interval time.Duration, cancel context.CancelFunc) *keepAliveWriter {
	return &keepAliveWriter{ResponseWriter: w, cancel: cancel, stop: make(chan struct{}), done: make(chan struct{}), interval: interval}
}

func (w *keepAliveWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.last = time.Now()
	n, err := w.ResponseWriter.Write(p)
	if err != nil {
		w.cancel()
	}
	return n, err //nolint:wrapcheck // the writer's own, as the SDK reads it
}

// Flush flushes the stream and, the first time, starts the comments.
func (w *keepAliveWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
	if !w.started {
		w.started = true
		w.last = time.Now()
		go w.keepAlive()
	}
}

// keepAlive writes a comment whenever the stream carried nothing for interval, until a write fails, which cancels
// the request's context, or the SDK's handler returned.
func (w *keepAliveWriter) keepAlive() {
	defer close(w.done)
	timer := time.NewTimer(w.interval)
	defer timer.Stop()
	for {
		select {
		case <-w.stop:
			return
		case <-timer.C:
		}
		w.mu.Lock()
		wait := w.interval - time.Since(w.last)
		if wait <= 0 {
			if _, err := io.WriteString(w.ResponseWriter, ":\n\n"); err != nil {
				w.mu.Unlock()
				w.cancel()
				return
			}
			if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
				flusher.Flush()
			}
			w.last = time.Now()
			wait = w.interval
		}
		// Before a later write can move last, so that the timer never runs past the interval after one.
		timer.Reset(wait)
		w.mu.Unlock()
	}
}

// finish stops the comments and waits for one being written: nothing may write to the stream once the SDK's handler
// returned, as the writer is then the next request's.
func (w *keepAliveWriter) finish() {
	close(w.stop)
	w.mu.Lock()
	started := w.started
	w.mu.Unlock()
	if started {
		<-w.done
	}
}

// Tool registers on s a tool a client can call by name. In's JSON field tags
// are its input schema and Out's are its output schema; a client that sends
// arguments In does not accept is answered with a failed tool result, before
// the handler runs. It panics on a name that is not valid or on a type the SDK
// cannot describe with a schema, as the SDK's AddTool does.
func Tool[In, Out any](s *Server, name, description string, h ToolHandler[In, Out]) {
	gomcp.AddTool(s.server, &gomcp.Tool{
		Name:        name,
		Description: description,
	}, func(ctx context.Context, _ *gomcp.CallToolRequest, in In) (*gomcp.CallToolResult, Out, error) {
		// A panic of h is answered by the server's middleware, which also gives the context back (see receive).
		c, ok := FromContext(ctx)
		if !ok {
			var zero Out
			return nil, zero, ErrNoContext
		}
		out, err := h(ctx, c, in)
		if err != nil {
			var zero Out
			return nil, zero, err
		}
		return nil, out, nil
	})
}

// ResourceHandler is a resource, or the resources of a template: it is called with the context of the call, a Fiber
// context as a ToolHandler is given one, and the request, and returns the contents of the resource the request names.
type ResourceHandler func(ctx context.Context, c fiber.Ctx, req *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error)

// PromptHandler is a prompt: it is called with the context of the call, a Fiber context as a ToolHandler is given
// one, and the request, and returns the messages of the prompt.
type PromptHandler func(ctx context.Context, c fiber.Ctx, req *gomcp.GetPromptRequest) (*gomcp.GetPromptResult, error)

// Resource registers on s a resource a client can read by its URI. It panics on a URI that is not valid or not
// absolute, as the SDK's AddResource does. An error of h is returned to the client as the error of its request, as
// is a panic, which is logged with its stack and tells the client no more than that.
func Resource(s *Server, r *gomcp.Resource, h ResourceHandler) {
	s.server.AddResource(r, readWith(h))
}

// ResourceTemplate registers on s the resources a client can read by a URI the template matches. It panics on a
// template that is not valid or not absolute, as the SDK's AddResourceTemplate does.
func ResourceTemplate(s *Server, t *gomcp.ResourceTemplate, h ResourceHandler) {
	s.server.AddResourceTemplate(t, readWith(h))
}

// readWith returns the SDK's handler of a resource that runs h with the Fiber context of the call.
func readWith(h ResourceHandler) gomcp.ResourceHandler {
	return func(ctx context.Context, req *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error) {
		c, ok := FromContext(ctx)
		if !ok {
			return nil, ErrNoContext
		}
		return h(ctx, c, req)
	}
}

// Prompt registers on s a prompt a client can get by its name. An error of h is returned to the client as the error
// of its request, as is a panic.
func Prompt(s *Server, p *gomcp.Prompt, h PromptHandler) {
	s.server.AddPrompt(p, func(ctx context.Context, req *gomcp.GetPromptRequest) (*gomcp.GetPromptResult, error) {
		c, ok := FromContext(ctx)
		if !ok {
			return nil, ErrNoContext
		}
		return h(ctx, c, req)
	})
}

// callCtx is what the Fiber context of a tool call is built on: a RequestCtx of its own, which holds a copy of what
// the request that carried the call held when it reached the handler, and the connection it reports, which has the
// addresses and the TLS state of the request's.
type callCtx struct {
	tls  tlsCallConn
	conn callConn
	fctx fasthttp.RequestCtx
}

// callCtxPool holds the callCtx of calls that returned. It has no New: acquire makes one when it is empty.
var callCtxPool sync.Pool

// acquire returns the Fiber context of a call the SDK runs on e's request, which release gives back. It is a context
// of the call's own, built on a copy of the method, the target, the header, the addresses and the Locals the request
// had when it reached the handler, as the SDK's handler is given them: once the SDK streams the response, the handler
// returns while the call goes on, and the handlers in front of it go on with the request's context, which then goes
// back to the pool.
func (e *requestEntry) acquire() (fiber.CustomCtx, *callCtx) {
	cc, ok := callCtxPool.Get().(*callCtx)
	if !ok {
		cc = new(callCtx)
	}
	r := e.req
	cc.conn.remote, cc.conn.local = addrOf(r.RemoteAddr), e.locals.LocalAddr()
	var conn net.Conn = &cc.conn
	if r.TLS != nil {
		cc.tls.callConn, cc.tls.state = cc.conn, r.TLS
		conn = &cc.tls
	}
	fctx := &cc.fctx
	// What a tool logs through the context goes where the request's does: to the logger of the app's server.
	fctx.Init2(conn, e.app.Server().Logger, true)
	req := &fctx.Request
	req.Header.SetMethod(r.Method)
	req.SetRequestURI(r.RequestURI)
	req.Header.SetHost(r.Host)
	req.Header.SetProtocol(r.Proto)
	for key, values := range r.Header {
		if key == requestHeader {
			continue // the middleware's, for the call to find the request by
		}
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	e.locals.VisitLocals(func(key, value any) {
		switch key.(type) {
		case ctxKey, ownerKey, requesthold.UserContextKey: // what the SDK's handler is left, and c.Context(), set below
		default:
			fctx.SetUserValue(key, value)
		}
	})
	c := e.app.AcquireCtx(fctx)
	c.SetContext(e.ctx)
	return c, cc
}

// release gives back the Fiber context of a call and what acquire built it on.
func (e *requestEntry) release(c fiber.CustomCtx, cc *callCtx) {
	e.app.ReleaseCtx(c)
	// The reset closes the values that close, as fasthttp's server does as a request ends. Those the request lent the
	// call are the request's to close, so they are taken off first; one the tool stored in their place is the call's.
	e.locals.VisitLocals(func(key, value any) {
		if _, closes := value.(io.Closer); closes && isLent(cc.fctx.UserValue(key), value) {
			cc.fctx.RemoveUserValue(key)
		}
	})
	cc.fctx.Request.Reset()
	cc.fctx.Response.Reset()
	cc.conn = callConn{}
	cc.tls = tlsCallConn{}
	if cc.fctx.Hijacked() {
		return // a hijack stays on a RequestCtx through its reset, so it is not handed to a later call
	}
	callCtxPool.Put(cc)
}

// isLent reports whether current, the value of a Local as a call left it, is still lent, the value the request lent
// the call: that very value, or a copy of it, as a tool leaves that stores again what it read. Equality would not
// tell: a value that holds a NaN does not equal itself, and two maps or two values that hold a slice cannot be
// compared at all.
func isLent(current, lent any) bool {
	return identical(placed(current), placed(lent))
}

// placed returns a copy of v at an address of its own, so that a function it is or holds, in a field or an
// element, has an address to be read at (see closure).
func placed(v any) reflect.Value {
	value := reflect.ValueOf(v)
	if !value.IsValid() {
		return value
	}
	at := reflect.New(value.Type()).Elem()
	at.Set(value)
	return at
}

// identical reports whether a and b are one value or copies of one: of one type, and referring to the same pointer,
// map, channel, closure or slice, or holding identical fields or elements, where a NaN is identical to a NaN.
func identical(a, b reflect.Value) bool {
	if !a.IsValid() || !b.IsValid() {
		return a.IsValid() == b.IsValid() // a nil interface value, which is identical to another
	}
	if a.Type() != b.Type() {
		return false
	}
	switch a.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Chan, reflect.UnsafePointer:
		return a.UnsafePointer() == b.UnsafePointer()
	case reflect.Func:
		return closure(a) == closure(b)
	case reflect.Slice:
		return a.UnsafePointer() == b.UnsafePointer() && a.Len() == b.Len() && a.Cap() == b.Cap()
	case reflect.Interface:
		return identical(held(a), held(b))
	case reflect.Struct:
		for i := range a.NumField() {
			if !identical(a.Field(i), b.Field(i)) {
				return false
			}
		}
		return true
	case reflect.Array:
		for i := range a.Len() {
			if !identical(a.Index(i), b.Index(i)) {
				return false
			}
		}
		return true
	case reflect.Float32, reflect.Float64:
		return sameFloat(a.Float(), b.Float())
	case reflect.Complex64, reflect.Complex128:
		x, y := a.Complex(), b.Complex()
		return sameFloat(real(x), real(y)) && sameFloat(imag(x), imag(y))
	default:
		// A bool, an integer or a string, which reflect compares without their unexported fields being read out.
		return a.Equal(b)
	}
}

// closure returns what tells the function v from another: the closure it refers to, which is the word a function
// value is, read at the address of v. reflect only tells the code of a function, which the closures of one function
// share, so two of them that close over different values would count as one. A function with no address, which is
// one in a value that an interface value in the Local holds, is told by its code.
func closure(v reflect.Value) unsafe.Pointer {
	if !v.CanAddr() {
		return v.UnsafePointer()
	}
	return *(*unsafe.Pointer)(v.Addr().UnsafePointer()) // the word of a function value
}

// held returns the value the interface value v holds. A function it holds is returned at an address, for closure:
// that of the second word of v, which is the function, as an interface value holds a function in it.
func held(v reflect.Value) reflect.Value {
	e := v.Elem()
	if !e.IsValid() || e.Kind() != reflect.Func || !v.CanAddr() {
		return e
	}
	words := (*[2]unsafe.Pointer)(v.Addr().UnsafePointer())          // the type and the data of an interface value
	return reflect.NewAt(e.Type(), unsafe.Pointer(&words[1])).Elem() //nolint:gosec // the function the interface value holds
}

// sameFloat reports whether x and y are equal or both NaN.
func sameFloat(x, y float64) bool {
	return x == y || (math.IsNaN(x) && math.IsNaN(y))
}

// addrOf returns the address s names, as a request's RemoteAddr does: an IP and a port. Any other, such as that of a
// Unix socket, is nil, which fasthttp reports as 0.0.0.0.
func addrOf(s string) net.Addr {
	ap, err := netip.ParseAddrPort(s)
	if err != nil {
		return nil
	}
	return net.TCPAddrFromAddrPort(ap)
}

// callConn is the connection a call's RequestCtx reports: the addresses of the request's. It carries no bytes.
type callConn struct {
	remote, local net.Addr // a nil remote is one addrOf could not read, which fasthttp reports as 0.0.0.0
}

func (*callConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (*callConn) Write(p []byte) (int, error)      { return len(p), nil }
func (*callConn) Close() error                     { return nil }
func (c *callConn) LocalAddr() net.Addr            { return c.local }
func (c *callConn) RemoteAddr() net.Addr           { return c.remote }
func (*callConn) SetDeadline(time.Time) error      { return nil }
func (*callConn) SetReadDeadline(time.Time) error  { return nil }
func (*callConn) SetWriteDeadline(time.Time) error { return nil }

// tlsCallConn is the callConn of a request that came over TLS, which fasthttp tells by its ConnectionState method,
// so that c.Secure and c.Scheme of a call answer as for the request.
type tlsCallConn struct {
	state *tls.ConnectionState
	callConn
}

func (c *tlsCallConn) ConnectionState() tls.ConnectionState { return *c.state }

// Handshake does nothing: the connection of the request made it.
func (*tlsCallConn) Handshake() error { return nil }

// Handler serves the server's Streamable HTTP endpoint on every request that
// reaches it. Register it on the routes of the endpoint, with Use for all paths.
func (s *Server) Handler() fiber.Handler {
	return s.handler
}

// MCP returns the SDK's server the handler serves, for registering what this
// package does not wrap: a tool with the SDK's own definition and result, a
// handler of another request or a middleware. A handler registered on it gets
// the Fiber context of its call from FromContext.
func (s *Server) MCP() *gomcp.Server {
	return s.server
}
