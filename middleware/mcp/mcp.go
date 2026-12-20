// Package mcp serves a Fiber app's tools to Model Context Protocol clients over
// MCP's Streamable HTTP transport.
//
// The protocol and the transport come from the official Go SDK
// (github.com/modelcontextprotocol/go-sdk). This package mounts the SDK's HTTP
// handler in the app and lets tools, resources and prompts be written as
// Fiber-style handlers. Server.MCP returns the SDK's server for anything this
// package does not wrap, and a handler registered there gets its call's Fiber
// context from FromContext.
//
// The handler does not authenticate requests. Register it behind a middleware
// that does, such as keyauth or basicauth. Authentication alone does not tie a
// session to a user: anyone who passes it and knows a session's Mcp-Session-Id
// can use that session. To prevent that, set Config.SessionOwner, or
// authenticate with the SDK's auth.RequireBearerToken mounted through
// adaptor.HTTPMiddleware. A request from a browser page on another origin is
// refused unless Config.AllowedOrigins lists that origin.
package mcp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/origin"
	"github.com/gofiber/fiber/v3/internal/schemehost"
	"github.com/gofiber/fiber/v3/log"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
)

// ErrNoContext is returned by a tool, resource or prompt when its call did not
// arrive through a request to a Fiber app: it came over another transport
// connected through Server.MCP, or the request that carried it has already been
// answered.
var ErrNoContext = errors.New("mcp: the handler was not called for a request of a Fiber app")

// ErrOriginNotAllowed is returned for a request whose Origin is neither the
// scheme, host and port the request was sent to nor an entry of
// Config.AllowedOrigins.
var ErrOriginNotAllowed = fiber.NewError(fiber.StatusForbidden, "mcp: the origin of the request is not allowed")

// ErrSessionOwner is returned for a request in a session when
// Config.SessionOwner returns a different owner for it than for the request that
// opened the session.
var ErrSessionOwner = fiber.NewError(fiber.StatusForbidden, "mcp: the session is another's")

// errToolPanicked is the error a client gets when a tool panics. The panic is logged with its stack trace and its
// value is not sent to the client, much as net/http tells a client nothing about a handler's panic.
var errToolPanicked = errors.New("mcp: the tool panicked")

const (
	// statelessProtocol is the first protocol revision without sessions. Every request on it stands on its own and
	// names its revision in protocolHeader. Older revisions send that header only once a session is open.
	statelessProtocol = "2026-07-28"
	protocolHeader    = "Mcp-Protocol-Version"
	sessionHeader     = "Mcp-Session-Id"
	// requestHeader is the header in which the middleware names a request served in a session, so that the calls it
	// carries can find it (see requestIndex). Only the middleware sets it: a value sent by a client is dropped, and
	// tools never see the header.
	requestHeader = "X-Fiber-Mcp-Request"
)

// entryKey is the context key under which a request served without a session carries its requestEntry. The SDK
// runs such a request's calls on the request's own context, so they find the entry there.
type entryKey struct{}

// errHandlerPanicked is the error a client gets when the handler of a request other than a tool call panics. The
// panic is logged with its stack trace and its value is not sent to the client.
var errHandlerPanicked = errors.New("mcp: the handler panicked")

// callKey is the context key under which the context of a message the SDK is handling carries its call (see
// Server.receive).
type callKey struct{}

// ownerKey is the Locals key under which the Fiber handler passes the SDK's handler a sessionRequest, on a server
// with Config.SessionOwner.
type ownerKey struct{}

// sessionRequest is how the Fiber handler and the SDK's handler exchange what they know about a request, on a server
// with Config.SessionOwner. The Fiber handler has the Fiber context, so it asks who the request is from. The SDK's
// handler has the request as the SDK reads it, so it reads which session the request names. The two read a repeated
// header differently, and the owner must be checked against the session the request is actually served in.
type sessionRequest struct {
	owner     string // who the request is from
	session   string // the session the request names, if it is served in one
	inSession bool   // the handler with sessions serves the request
	refused   bool   // the session belongs to someone else, so the request was not served
}

// ctxKey is the Locals key under which the Fiber handler passes the SDK's handler the copy of a request that
// carries calls. Each call's Fiber context is built from that copy (see call).
type ctxKey struct{}

// ToolHandler is the handler of a tool. It receives the call's context, a Fiber
// context and the client's arguments decoded into In, and returns the result as
// Out.
//
// ctx is canceled when the client abandons the call, so a long-running tool can
// stop early. A client in a session cancels a call by sending a message. A
// client on a protocol revision without sessions closes the request instead,
// which is noticed within a few StreamKeepAlive intervals on a streamed response
// and not at all on a response sent in one piece (see Config.Transport).
//
// c belongs to the call. It is built from a copy of the request that carried the
// call (see fiber.CopyContext), taken when the request reached the handler, and
// has the request's method, path, headers, IP and Locals. c.Context() returns
// the values of the request's context. A tool can read the Locals and headers
// that earlier middleware set, but c is not the request's context:
//
//   - Anything a tool writes to c reaches no response.
//   - The route's params are not set.
//   - A Local holds the request's own value, which the middleware that stored it
//     may change or release once the response starts streaming.
//   - A value a tool stores in a Local is not closed when the tool returns. A
//     request's Locals are closed when the request ends, so close what you store
//     on c yourself.
//   - c is valid only until the tool returns. Do not keep it.
//
// An error is sent to the client as a failed tool result, and so is a panic,
// which is also logged with its stack trace. The status of the response stays
// 200.
type ToolHandler[In, Out any] func(ctx context.Context, c fiber.Ctx, in In) (Out, error)

// Server is an MCP server. Register its tools with Tool and mount Handler to
// serve it. Register the tools before the app starts.
type Server struct {
	server   *gomcp.Server
	handler  fiber.Handler
	owners   *sessionOwners // nil without Config.SessionOwner
	requests requestIndex
	hook     sync.Once // adds receive to the SDK's server
}

// origins holds the origins a request may name in its Origin header, besides the origin it was sent to.
type origins struct {
	allowed origin.AllowList
	all     bool
}

// newOrigins parses Config.AllowedOrigins the way the CORS middleware parses AllowOrigins. It panics on an entry that
// is not an origin, because a mistake there would refuse the pages it was meant to allow, or allow others.
func newOrigins(list []string) origins {
	var o origins
	entries := make([]string, 0, len(list))
	for _, entry := range list {
		if utils.TrimSpace(entry) == "*" {
			o.all = true
			continue
		}
		entries = append(entries, entry)
	}
	// Any scheme is accepted, as in CORS, so that an entry can allow the origin of an app's own pages, such as
	// "tauri://localhost".
	allowed, invalid, ok := origin.ParseAllowList(entries, origin.AnyScheme)
	if !ok {
		panic("mcp: AllowedOrigins holds " + strconv.Quote(invalid) + `, which is no origin such as "https://app.example.com"`)
	}
	o.allowed = allowed
	return o
}

// allows reports whether the request on c passes the Origin check, which follows the CSRF middleware. A request
// passes when it has no Origin header, as when it does not come from a browser, when its Origin is the scheme, host
// and port it was sent to, or when its Origin is an allowed origin.
func (o origins) allows(c fiber.Ctx) bool {
	header := c.Get(fiber.HeaderOrigin)
	if header == "" || o.all {
		return true
	}
	u, err := url.Parse(header)
	if err != nil {
		return false
	}
	// "null", which a page sends when it has no origin to name, has no scheme and is on no list.
	return schemehost.Match(u.Scheme, u.Host, c.Scheme(), c.Host()) || o.allowed.Contains(utilsstrings.ToLower(header))
}

// ownersSweepAt is how many sessions sessionOwners records before it first looks for sessions that are gone.
const ownersSweepAt = 64

// sessionOwners records who opened each session, on a server with Config.SessionOwner. A session the client deletes
// is removed at once. A session the server closed, such as an idle one, is removed by a sweep, which runs when the
// record has grown to twice its size after the previous sweep.
type sessionOwners struct {
	owner   map[string]string // by session ID
	mu      sync.Mutex
	sweepAt int
}

// bind records owner as the owner of session id. live reports whether the server still has a given session.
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

// owns reports whether owner may use session id: either owner opened it, or the record does not have the session,
// in which case refusing it is left to the SDK.
func (o *sessionOwners) owns(id, owner string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	known, ok := o.owner[id]
	return !ok || known == owner
}

// forget removes session id from the record once the session has ended.
func (o *sessionOwners) forget(id string) {
	o.mu.Lock()
	delete(o.owner, id)
	o.mu.Unlock()
}

// liveSessions returns a function that reports whether the SDK's server still has a session. It reads the server's
// sessions the first time it is called.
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

// requestIndex maps the name the middleware gave a request served in a session to what the request's calls need
// from it, for as long as the request is being answered. The SDK runs a session's tools on the context of the
// request that opened the session, not on that of the request carrying the call, so the context cannot lead a call
// to its request. The SDK does hand the tool the carrying request's headers, which is where the name is (see
// requestHeader).
type requestIndex struct {
	m  map[string]*requestEntry
	mu sync.Mutex
}

// lastRequest is the number the most recent request name was made from. Names are unique across all servers,
// because two servers may serve the same SDK server. Each then looks a name up and finds only its own requests.
var lastRequest atomic.Uint64

// requestEntry holds what a request's tool calls need from it, taken when the SDK's handler started on the request,
// and counts the calls the SDK is running for it. A requestEntry must not be copied after its first use.
type requestEntry struct {
	ctx   context.Context    //nolint:containedctx // the context the SDK's handler was given, for c.Context() of a call
	from  *fiber.ContextCopy // the request's copy, taken when it reached the handler, which call contexts are built from
	index *requestIndex      // the index of the server answering the request, which counts the calls
	calls sync.WaitGroup
	ended bool // the request has been answered, so no more calls are counted on it
}

// begin adds e to the index and returns the name it is indexed under.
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

// hold counts a call on e, an entry a call found in its own context, unless the request has been answered.
func (i *requestIndex) hold(e *requestEntry) bool {
	i.mu.Lock()
	ok := !e.ended
	if ok {
		e.calls.Add(1)
	}
	i.mu.Unlock()
	return ok
}

// end stops e from taking new calls, removes it from the index if name is not empty, and waits for the calls counted
// on it. The request's copy, which call contexts are built from, is released after end returns, so every call must
// have returned by then, including one the SDK keeps running after the request's context is canceled.
func (i *requestIndex) end(name string, e *requestEntry) {
	i.mu.Lock()
	e.ended = true
	delete(i.m, name)
	i.mu.Unlock()
	e.calls.Wait()
}

// entryOf returns the entry of the request that carried req, a message the SDK is handling on ctx, and counts a call
// on it. A request served in a session is found by the name the middleware gave it. A request served without a
// session is found in ctx, which is then the request's own context.
func (s *Server) entryOf(ctx context.Context, req gomcp.Request) (*requestEntry, bool) {
	// A message that came over another transport connected through MCP has no request.
	if extra := req.GetExtra(); extra != nil {
		if name := extra.Header.Get(requestHeader); name != "" {
			return s.requests.take(name)
		}
	}
	e, ok := ctx.Value(entryKey{}).(*requestEntry)
	return e, ok && e.index.hold(e)
}

// call holds the Fiber context of a message the SDK is handling for a request. The context is built from the
// request's copy the first time a handler asks for it and released once the message has been handled. It belongs to
// the call alone. Once the SDK starts streaming the response, the Fiber handler returns while the call keeps running,
// and the handlers in front carry on with the request's own context, which then goes back to the pool.
type call struct {
	entry    *requestEntry
	c        fiber.Ctx
	giveBack func()
	mu       sync.Mutex
	done     bool // the message has been handled, so no handler may use the context anymore
}

// ctx returns the call's Fiber context, unless the message has already been handled.
func (k *call) ctx() (fiber.Ctx, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.done {
		return nil, false
	}
	if k.c == nil {
		k.c, k.giveBack = k.entry.from.Ctx()
		k.c.SetContext(k.entry.ctx)
	}
	return k.c, true
}

// release releases the call's Fiber context, if a handler asked for one.
func (k *call) release() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.done = true
	if k.c != nil {
		k.giveBack()
		k.c, k.giveBack = nil, nil
	}
}

// receive is the SDK middleware the server runs every incoming request through. When a message arrived with a
// request to a Fiber app, receive puts its call in the message's context, where FromContext finds it, and releases
// the call's Fiber context after the handler and any middleware the app added around it have returned.
//
// A panic in any of those is answered with an error, as the recover middleware does for a Fiber handler. The SDK
// runs handlers on its own goroutines, where an unrecovered panic would take the process down. A panic in a tool
// call is answered with a failed tool result, like an error returned by the tool.
func (s *Server) receive(next gomcp.MethodHandler) gomcp.MethodHandler {
	//nolint:nonamedreturns // the recover sets them
	return func(ctx context.Context, method string, req gomcp.Request) (result gomcp.Result, err error) {
		if _, given := ctx.Value(callKey{}).(*call); given {
			return next(ctx, method, req) // another server serving the same SDK server already set the call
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
		// Deferred after the recover so that it runs first and a panic in it is answered too.
		defer k.release()
		return next(context.WithValue(ctx, callKey{}, k), method, req)
	}
}

// panicked returns the answer to req, a message of the given method whose handler panicked. A notification gets
// nothing, because it has no answer. A tool call gets a failed tool result, and any other request gets an error.
// None of them tells the client more than that the handler panicked.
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

// FromContext returns the Fiber context of the call that a handler of the SDK's server is running for. It works for
// a tool, resource or prompt registered on Server.MCP, and for a middleware added to that server before the app
// starts, for the requests it runs for. ctx is the context the handler was given. The Fiber context is the one
// ToolHandler describes, and it is valid until the handler or middleware returns.
//
// FromContext reports false for a context that is not a handler's, for a message that did not arrive through a
// request to a Fiber app, such as one over another transport connected through Server.MCP, and for a notification,
// which the SDK handles after it has answered the request that carried it.
func FromContext(ctx context.Context) (fiber.Ctx, bool) {
	_, c, ok := callOf(ctx)
	return c, ok
}

// callOf returns the call that ctx carries and its Fiber context. It reports false unless ctx belongs to a message
// that arrived with a request to a Fiber app and is still being handled.
func callOf(ctx context.Context) (*call, fiber.Ctx, bool) {
	k, ok := ctx.Value(callKey{}).(*call)
	if !ok {
		return nil, nil, false
	}
	c, ok := k.ctx()
	return k, c, ok
}

// dropRequestName removes from the request on c a header in which a client named the request. Only the middleware
// names requests (see requestHeader), and tools must not see a name a client sent. An app that does not normalize
// header names treats the header in a different case as a different header, so every case is looked for.
func dropRequestName(c fiber.Ctx) {
	header := &c.Request().Header
	header.Del(requestHeader)
	if !c.App().Config().DisableHeaderNormalizing {
		return
	}
	var name []byte
	for found := true; found; {
		found = false
		for key := range header.All() {
			if utils.EqualFold(utils.UnsafeString(key), requestHeader) {
				name, found = append(name[:0], key...), true
				break
			}
		}
		if found {
			header.DelBytes(name)
		}
	}
}

// isStateless reports whether a request that names the given protocol version is served without a session. That is
// so for any revision without sessions, whatever the request's method, because a client on such a revision has no
// stream to open and no session to end. A version is the date of its revision. Anything that does not look like one
// goes to the handler with sessions, which refuses versions it does not know.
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
	// A request on a revision without sessions goes to a stateless SDK handler, the only kind that accepts it. Every
	// other request goes to an SDK handler with sessions, unless sessions are turned off.
	opts := cfg.Transport
	opts.Stateless, opts.PropagateRequestCancellation = true, true
	stateless := gomcp.NewStreamableHTTPHandler(getServer, &opts)
	var sessions *gomcp.StreamableHTTPHandler
	if !cfg.Transport.Stateless {
		opts = cfg.Transport
		opts.SessionTimeout = max(opts.SessionTimeout, 0) // 0 tells the SDK never to close an idle session
		sessions = gomcp.NewStreamableHTTPHandler(getServer, &opts)
	}
	// The SDK keeps the stream of a POST alive itself. It does not do so for the standalone stream, which only a
	// session has.
	keepAlive := cfg.Transport.StreamKeepAlive
	adapted := adaptor.HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ctx context.Context = newSteadyContext(r.Context())
		// Only the middleware names requests (see requestHeader). The Fiber handler below already dropped a name the
		// client sent from the request as the app reads it. This drops it from the request as net/http reads it,
		// which is where a call reads the name, whatever the app made of the header.
		r.Header.Del(requestHeader)
		// The Fiber handler below stores the copy of a request that carries calls. It is released once they return.
		requestCopy, copied := r.Context().Value(ctxKey{}).(*fiber.ContextCopy)
		if copied {
			defer requestCopy.Release()
		}
		transport, inSession := stateless, false
		if sessions != nil && !isStateless(r.Header.Get(protocolHeader)) {
			transport, inSession = sessions, true
		}
		if sr, owned := r.Context().Value(ownerKey{}).(*sessionRequest); owned && inSession {
			sr.inSession, sr.session = true, r.Header.Get(sessionHeader)
			if !s.owners.owns(sr.session, sr.owner) {
				sr.refused = true
				return // the Fiber handler answers the request
			}
		}
		switch {
		case r.Method == http.MethodPost: // only POST requests carry tool calls
			if !inSession {
				// A client served without a session abandons a call by closing the request. The write that then
				// fails cancels the context, and the SDK cancels the request's calls.
				streamCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				w, ctx = &cancelWriter{ResponseWriter: w, cancel: cancel}, streamCtx
			}
			if copied {
				e := &requestEntry{from: requestCopy, index: &s.requests}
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
		// The middleware is added with the first request, not in New, so that it wraps any middleware the app added
		// to the SDK's server in the meantime. The SDK runs the middleware added last first, so the app's middleware
		// then finds the call in its context.
		s.hook.Do(func() { s.server.AddReceivingMiddleware(s.receive) })
		dropRequestName(c)
		// A request in a session may come only from the session's owner. A request outside a session either opens
		// one, which the SDK names in the response, or is refused by the SDK. The SDK's handler reports which it is
		// (see sessionRequest). The owner is copied here, and the session's name below, because either may point
		// into the request, which fasthttp reuses.
		var sr *sessionRequest
		if s.owners != nil {
			sr = &sessionRequest{owner: utils.CopyString(cfg.SessionOwner(c))}
		}
		// The copy is made last so that it has every Local of the request, including any that SessionOwner stored.
		if c.Method() == fiber.MethodPost { // only POST requests carry calls
			c.Locals(ctxKey{}, fiber.CopyContext(c))
		}
		if sr == nil {
			return adapted(c)
		}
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

// steadyContext is the context of the request that the SDK's handler receives. The SDK leaves goroutines reading that
// context after the handler has returned, and it keeps the context of the request that opened a session for as long
// as the session lives. The context the adaptor gives a request answers Done, Deadline and Err from the fasthttp
// request, and fasthttp reuses that request for the next one once the handler returns. A net/http server's context
// has no such problem, because it is simply canceled when the handler returns. steadyContext reads Done and Deadline
// once, while the request is current, and answers from those values afterwards.
type steadyContext struct {
	context.Context //nolint:containedctx // it must keep answering Value once its request is recycled
	done            <-chan struct{}
	deadline        time.Time
	hasDeadline     bool
}

// newSteadyContext reads Done and Deadline from ctx, which must be the context of a request that is still current.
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

// cancelWriter writes the response to a request served without a session. A client of such a request abandons a
// call by closing the request. net/http's server notices that while reading the connection and cancels the request's
// context, but fasthttp notices a client that left only when a write fails, so a failed write cancels the context
// here. The SDK writes a comment to a stream that has carried nothing for StreamKeepAlive, so a client that left a
// stream is noticed within a few of those intervals. A client waiting for a response the SDK writes in one piece, as
// with JSONResponse, is not noticed.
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

// Flush flushes the response. The SDK calls it on the writer it was given.
func (w *cancelWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// keepAliveWriter writes a session's standalone stream, which the SDK leaves silent until it has a message for the
// client. Whenever the stream has carried nothing for interval, keepAliveWriter writes a comment, which clients
// ignore.
//
// net/http's server notices a client that left while reading the connection and cancels the request's context, which
// ends the SDK's handler for the stream. fasthttp notices only when a write fails, so a failed write cancels the
// context here. Without that, a client that left without a DELETE would leave its stream behind, holding a goroutine,
// the request and its connection, and keeping its session from opening another stream. The comments start once the
// SDK has flushed the stream, which commits its status.
type keepAliveWriter struct {
	http.ResponseWriter
	last     time.Time // when the stream was last written to
	cancel   context.CancelFunc
	stop     chan struct{} // closed once the SDK's handler has returned
	done     chan struct{} // closed once the comments have stopped
	interval time.Duration
	mu       sync.Mutex // keeps a comment from landing inside an event, which the SDK writes in one call
	started  bool       // the comments have started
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

// Flush flushes the stream and, on its first call, starts the comments.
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

// keepAlive writes a comment whenever the stream has carried nothing for interval. It stops when a write fails, which
// cancels the request's context, or when the SDK's handler has returned.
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
		// The timer is reset before a later write can move last, so it never fires later than interval after a write.
		timer.Reset(wait)
		w.mu.Unlock()
	}
}

// finish stops the comments and waits for one that is being written. Nothing may write to the stream after the SDK's
// handler has returned, because the writer then belongs to the next request.
func (w *keepAliveWriter) finish() {
	close(w.stop)
	w.mu.Lock()
	started := w.started
	w.mu.Unlock()
	if started {
		<-w.done
	}
}

// Tool registers a tool on s that a client can call by name. The JSON field
// tags of In define its input schema, and those of Out its output schema. If a
// client sends arguments that In does not accept, it gets a failed tool result
// and the handler does not run. Tool panics on an invalid name or on a type the
// SDK cannot describe with a schema, as the SDK's AddTool does.
func Tool[In, Out any](s *Server, name, description string, h ToolHandler[In, Out]) {
	gomcp.AddTool(s.server, &gomcp.Tool{
		Name:        name,
		Description: description,
	}, func(ctx context.Context, _ *gomcp.CallToolRequest, in In) (*gomcp.CallToolResult, Out, error) {
		// The server's middleware answers a panic in h and releases the context (see receive).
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

// ResourceHandler is the handler of a resource, or of the resources of a template. It receives the call's context, a
// Fiber context like the one a ToolHandler gets, and the SDK's request, and returns the contents of the resource the
// request names.
type ResourceHandler func(ctx context.Context, c fiber.Ctx, req *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error)

// PromptHandler is the handler of a prompt. It receives the call's context, a Fiber context like the one a
// ToolHandler gets, and the SDK's request, and returns the prompt's messages.
type PromptHandler func(ctx context.Context, c fiber.Ctx, req *gomcp.GetPromptRequest) (*gomcp.GetPromptResult, error)

// Resource registers a resource on s that a client can read by its URI. It panics on a URI that is invalid or not
// absolute, as the SDK's AddResource does. If h returns an error, the client's request fails with that error. If h
// panics, the panic is logged with its stack trace and the client is told only that the handler panicked.
func Resource(s *Server, r *gomcp.Resource, h ResourceHandler) {
	s.server.AddResource(r, readWith(h))
}

// ResourceTemplate registers on s the resources that a client can read by a URI matching the template. It panics on
// a template that is invalid or not absolute, as the SDK's AddResourceTemplate does.
func ResourceTemplate(s *Server, t *gomcp.ResourceTemplate, h ResourceHandler) {
	s.server.AddResourceTemplate(t, readWith(h))
}

// readWith returns an SDK resource handler that runs h with the call's Fiber context.
func readWith(h ResourceHandler) gomcp.ResourceHandler {
	return func(ctx context.Context, req *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error) {
		c, ok := FromContext(ctx)
		if !ok {
			return nil, ErrNoContext
		}
		return h(ctx, c, req)
	}
}

// Prompt registers a prompt on s that a client can get by its name. If h returns an error, the client's request
// fails with that error, and a panic in h is handled as it is for a resource.
func Prompt(s *Server, p *gomcp.Prompt, h PromptHandler) {
	s.server.AddPrompt(p, func(ctx context.Context, req *gomcp.GetPromptRequest) (*gomcp.GetPromptResult, error) {
		c, ok := FromContext(ctx)
		if !ok {
			return nil, ErrNoContext
		}
		return h(ctx, c, req)
	})
}

// Handler returns the Fiber handler that serves the server's Streamable HTTP
// endpoint. It answers every request that reaches it. Register it on the
// endpoint's routes, or with Use to serve every path.
func (s *Server) Handler() fiber.Handler {
	return s.handler
}

// MCP returns the SDK's server that the handler serves. Use it to register
// anything this package does not wrap: a tool with the SDK's own definition and
// result types, a handler for another kind of request, or a middleware. A
// handler registered on it gets its call's Fiber context from FromContext.
func (s *Server) MCP() *gomcp.Server {
	return s.server
}
