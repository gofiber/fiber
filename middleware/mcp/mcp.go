// Package mcp exposes the tools of a Fiber app over the Model Context Protocol's
// Streamable HTTP transport, so that an MCP client can call them.
//
// The protocol and the transport are the official Go SDK's
// (github.com/modelcontextprotocol/go-sdk). This package gives a tool the shape of
// a Fiber handler and mounts the SDK's HTTP handler in the app; Server.MCP returns
// the SDK's server for what is not wrapped here, such as resources, prompts and hooks.
//
// The handler answers every request that reaches it, so it does not authenticate
// them: register it behind the middleware that does, such as keyauth or basicauth.
// That middleware does not tell the SDK who the user is, so a session is not tied
// to the user who opened it: anyone who passes the authentication and holds the
// session's Mcp-Session-Id can use the session. The SDK ties a session to its user
// when its own auth.RequireBearerToken authenticates the requests, mounted with
// adaptor.HTTPMiddleware.
package mcp

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"reflect"
	"runtime/debug"
	"sync"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/log"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
)

// ErrNoContext is returned by a tool whose call came with no request of a Fiber app:
// over another transport connected through Server.MCP, or after the request that
// carried the call was answered.
var ErrNoContext = errors.New("mcp: the tool was not called for a request of a Fiber app")

// errToolPanicked answers a call whose tool panicked. The panic itself is logged with its stack and not sent to the
// client, as the response to a request whose net/http handler panicked tells no more than that.
var errToolPanicked = errors.New("mcp: the tool panicked")

// ctxKey is the key under which the handler leaves the request's app for the SDK's handler, which builds the Fiber
// context of each tool call of the request in it (see requestEntry.acquire).
type ctxKey struct{}

// ToolHandler is a tool: it is called with the context of the call, a Fiber
// context and the arguments the client sent, decoded into In, and returns its
// result as Out.
//
// ctx is canceled when the client of a server with sessions cancels the call, so
// a long tool returns from it. A stateless server does not cancel it (see
// Config.Stateless).
//
// c is a context of the call's own, which holds what the request that carried
// the call held when it reached the handler: its method, path, headers, IP and
// Locals, and c.Context() answers with the values of that request's context. It
// reads the Locals and the headers an earlier middleware set, but it is not the
// request's: what a tool writes to it reaches no response, the route's params are
// not set, and a value a Local holds is the request's own, which the middleware
// that stored it may change or release once the response streams. c is valid
// only until the tool returns: do not keep it.
//
// An error is returned to the client as a failed tool result, as is a panic, which
// is logged with its stack; the status of the response stays 200.
type ToolHandler[In, Out any] func(ctx context.Context, c fiber.Ctx, in In) (Out, error)

// Server is an MCP server whose tools are registered with Tool and whose
// Handler serves it. Register the tools before the app starts.
type Server struct {
	server   *gomcp.Server
	handler  fiber.Handler
	requests requestIndex
}

// requestIndex maps, for as long as a request is answered, the header of the request the SDK's
// handler received to what the calls it carries read of it. A session's tools are called on the
// context of the request that opened the session rather than of the request carrying the call, so
// the context cannot carry it; the SDK hands the tool that request's header, which is this key.
type requestIndex struct {
	m  map[uintptr]*requestEntry
	mu sync.Mutex
}

// requestEntry is what the tool calls of a request read of it, taken as the SDK's handler started on it, and the
// number of those calls the SDK is running. A requestEntry is never copied after its first use.
type requestEntry struct {
	ctx    context.Context      //nolint:containedctx // the context the SDK's handler was given, for c.Context() of a call
	req    *http.Request        // the request: its method, target, header, host and addresses
	locals *requesthold.Context // the Locals the request had when it reached the handler; nil when none were handed over
	app    *fiber.App           // the app the request ran on, whose context a call is given
	calls  sync.WaitGroup
}

// begin indexes e under the header of the request it was taken of.
func (i *requestIndex) begin(h http.Header, e *requestEntry) {
	i.mu.Lock()
	i.m[reflect.ValueOf(h).Pointer()] = e
	i.mu.Unlock()
}

// take returns the entry of the request whose header is h and counts a call on it.
func (i *requestIndex) take(h http.Header) (*requestEntry, bool) {
	if h == nil {
		return nil, false
	}
	i.mu.Lock()
	e, ok := i.m[reflect.ValueOf(h).Pointer()]
	if ok {
		e.calls.Add(1)
	}
	i.mu.Unlock()
	return e, ok
}

// end stops answering h and waits for the calls taken on its entry. fasthttp reuses a request once
// its handler returns, and the context of a call the SDK goes on running after the request's
// context is canceled is built of the request's header, which must not be read past that.
func (i *requestIndex) end(h http.Header, e *requestEntry) {
	i.mu.Lock()
	delete(i.m, reflect.ValueOf(h).Pointer())
	i.mu.Unlock()
	e.calls.Wait()
}

// New creates a new MCP server.
func New(config ...Config) *Server {
	cfg := configDefault(config...)
	s := &Server{
		server: gomcp.NewServer(&gomcp.Implementation{
			Name:    cfg.Name,
			Version: cfg.Version,
		}, nil),
		requests: requestIndex{m: map[uintptr]*requestEntry{}},
	}
	transport := gomcp.NewStreamableHTTPHandler(
		func(*http.Request) *gomcp.Server { return s.server },
		&gomcp.StreamableHTTPOptions{
			Stateless:       cfg.Stateless,
			JSONResponse:    cfg.JSONResponse,
			SessionTimeout:  max(cfg.SessionTimeout, 0), // the SDK keeps an idle session for 0
			StreamKeepAlive: cfg.StreamKeepAlive,
		},
	)
	// The SDK keeps the stream of a POST alive itself, not the standalone one, which only a server with sessions opens.
	keepAlive := cfg.StreamKeepAlive
	if cfg.Stateless {
		keepAlive = 0
	}
	adapted := adaptor.HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ctx context.Context = newSteadyContext(r.Context())
		switch r.Method {
		case http.MethodPost: // the only requests that carry tool calls
			if app, ok := r.Context().Value(ctxKey{}).(*fiber.App); ok {
				locals, isHeld := r.Context().(*requesthold.Context)
				if !isHeld {
					locals = nil
				}
				e := &requestEntry{ctx: ctx, req: r, locals: locals, app: app}
				s.requests.begin(r.Header, e)
				defer s.requests.end(r.Header, e)
			}
		case http.MethodGet:
			if keepAlive > 0 {
				streamCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				kw := newKeepAliveWriter(w, keepAlive, cancel)
				defer kw.finish()
				w, ctx = kw, streamCtx
			}
		default:
		}
		transport.ServeHTTP(w, r.WithContext(ctx)) //nolint:contextcheck // the request's own context, made stable
	}))
	s.handler = func(c fiber.Ctx) error {
		c.Locals(ctxKey{}, c.App())
		return adapted(c)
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
		if wait := w.interval - time.Since(w.last); wait > 0 {
			w.mu.Unlock()
			timer.Reset(wait)
			continue
		}
		_, err := io.WriteString(w.ResponseWriter, ":\n\n")
		if err == nil {
			if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
				flusher.Flush()
			}
			w.last = time.Now()
		}
		w.mu.Unlock()
		if err != nil {
			w.cancel()
			return
		}
		timer.Reset(w.interval)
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
	}, func(ctx context.Context, req *gomcp.CallToolRequest, in In) (*gomcp.CallToolResult, Out, error) {
		var header http.Header
		// A call over another transport connected through MCP comes with no request.
		if extra := req.GetExtra(); extra != nil {
			header = extra.Header
		}
		e, ok := s.requests.take(header)
		if !ok {
			var zero Out
			return nil, zero, ErrNoContext
		}
		defer e.calls.Done()
		out, err := runTool(ctx, e, name, h, in)
		if err != nil {
			var zero Out
			return nil, zero, err
		}
		return nil, out, nil
	})
}

// runTool runs h for a call the SDK runs on e's request, with a Fiber context of the call's own (see
// requestEntry.acquire). A panic of h is answered with an error, as the recover middleware answers that of a
// handler: the SDK runs h on a goroutine of its own, which the panic would take the process down with.
//
//nolint:nonamedreturns // the recover sets them
func runTool[In, Out any](ctx context.Context, e *requestEntry, name string, h ToolHandler[In, Out], in In) (out Out, err error) {
	c, cc := e.acquire()
	defer e.release(c, cc)
	defer func() {
		if rec := recover(); rec != nil {
			log.Errorw("panic recovered in MCP tool", "tool", name, "panic", rec, "stack", string(debug.Stack()))
			var zero Out
			out, err = zero, errToolPanicked
		}
	}()
	return h(ctx, c, in)
}

// callCtx is what the Fiber context of a tool call is built on: a RequestCtx of its own, which holds a copy of what
// the request that carried the call held when it reached the handler, and the connection it reports, which has the
// addresses and the TLS state of the request's.
type callCtx struct {
	tls  tlsCallConn
	conn callConn
	fctx fasthttp.RequestCtx
}

var callCtxPool = sync.Pool{New: func() any { return new(callCtx) }}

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
	cc.conn.remote, cc.conn.local = addrOf(r.RemoteAddr), localAddrOf(e.ctx)
	var conn net.Conn = &cc.conn
	if r.TLS != nil {
		cc.tls.callConn, cc.tls.state = cc.conn, r.TLS
		conn = &cc.tls
	}
	fctx := &cc.fctx
	fctx.Init2(conn, discardLogger{}, true)
	req := &fctx.Request
	req.Header.SetMethod(r.Method)
	req.SetRequestURI(r.RequestURI)
	req.Header.SetHost(r.Host)
	req.Header.SetProtocol(r.Proto)
	for key, values := range r.Header {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	if e.locals != nil {
		e.locals.VisitLocals(func(key, value any) {
			switch key.(type) {
			case ctxKey, requesthold.UserContextKey: // the app, for the SDK's handler, and c.Context(), set below
			default:
				fctx.SetUserValue(key, value)
			}
		})
	}
	c := e.app.AcquireCtx(fctx)
	c.SetContext(e.ctx)
	return c, cc
}

// release gives back the Fiber context of a call and what acquire built it on.
func (e *requestEntry) release(c fiber.CustomCtx, cc *callCtx) {
	e.app.ReleaseCtx(c)
	if cc.fctx.Hijacked() {
		return // the connection is no one's to hand on
	}
	// The values copied are the request's, which it closes as it ends: the reset closes those the call stored.
	if e.locals != nil {
		e.locals.VisitLocals(func(key, _ any) { cc.fctx.RemoveUserValue(key) })
	}
	cc.fctx.Request.Reset()
	cc.fctx.Response.Reset()
	cc.conn = callConn{}
	cc.tls = tlsCallConn{}
	callCtxPool.Put(cc)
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

// localAddrOf returns the address the request of ctx arrived at, which the adaptor's request context answers with.
func localAddrOf(ctx context.Context) net.Addr {
	if addr, ok := ctx.Value(http.LocalAddrContextKey).(net.Addr); ok {
		return addr
	}
	return nil
}

// callConn is the connection a call's RequestCtx reports: the addresses of the request's. It carries no bytes.
type callConn struct {
	remote, local net.Addr // nil when unknown, which fasthttp reports as 0.0.0.0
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

// discardLogger is the logger of a call's RequestCtx, which serves no connection to log the errors of.
type discardLogger struct{}

func (discardLogger) Printf(string, ...any) {}

// Handler serves the server's Streamable HTTP endpoint on every request that
// reaches it. Register it on the routes of the endpoint, with Use for all paths.
func (s *Server) Handler() fiber.Handler {
	return s.handler
}

// MCP returns the SDK's server the handler serves, for registering what Tool
// does not wrap: a resource, a prompt, a notification handler or a hook.
func (s *Server) MCP() *gomcp.Server {
	return s.server
}
