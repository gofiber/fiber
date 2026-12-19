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
package mcp

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
)

// ErrNoContext is returned by a tool whose call carries no Fiber context: the
// SDK called it after the request carrying the call was answered, as it does a
// tool that went on running with jsonrpc2.Async.
var ErrNoContext = errors.New("mcp: the tool was not called for a request of a Fiber app")

// ctxKey is the key under which the handler leaves the request's heldRequest for the
// SDK's handler: the request it receives answers with the Locals the Fiber context
// had when the handler started (see requesthold.Context).
type ctxKey struct{}

// heldRequest is a request's Fiber context, with whether the SDK's handler is done with it. The
// adaptor returns from a response the SDK flushed, such as a stream, while the SDK's handler goes
// on writing it, so the Fiber handler cannot tell from its own return whether the context is still
// in use.
type heldRequest struct {
	ctx      fiber.Ctx
	done     chan struct{}
	started  atomic.Bool
	finished atomic.Bool
}

// finish reports that the SDK's handler returned, which releases a context its handler abandoned.
func (h *heldRequest) finish() {
	h.finished.Store(true)
	close(h.done)
}

// ToolHandler is a tool: it is called with the context of the call, the request's
// Fiber context and the arguments the client sent, decoded into In, and returns
// its result as Out.
//
// ctx is canceled when the client cancels the call, so a long tool returns from
// it. c is the one of the request that carried the call, so it reads the Locals
// and the headers an earlier middleware set. It is valid only while the SDK's
// handler answers that request: do not keep it. An error is returned to the
// client as a failed tool result; the status of the response stays 200.
type ToolHandler[In, Out any] func(ctx context.Context, c fiber.Ctx, in In) (Out, error)

// Server is an MCP server whose tools are registered with Tool and whose
// Handler serves it. Register the tools before the app starts.
type Server struct {
	server   *gomcp.Server
	handler  fiber.Handler
	requests requestIndex
}

// requestIndex maps, for as long as a request is answered, the header of the request the SDK's
// handler received to the request's Fiber context. A session's tools are called on the context of
// the request that opened the session rather than of the request carrying the call, so the
// context cannot carry it; the SDK hands the tool that request's header, which is this key.
type requestIndex struct {
	m  map[uintptr]*requestEntry
	mu sync.Mutex
}

// requestEntry is a request's Fiber context and the number of tool calls the SDK is running on it.
// A requestEntry is never copied after its first use.
type requestEntry struct {
	ctx   fiber.Ctx
	calls sync.WaitGroup
}

// begin indexes c under the header of the request that carries it and returns its entry.
func (i *requestIndex) begin(c fiber.Ctx, h http.Header) *requestEntry {
	e := &requestEntry{ctx: c}
	i.mu.Lock()
	i.m[reflect.ValueOf(h).Pointer()] = e
	i.mu.Unlock()
	return e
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
// its handler returns, and a tool the SDK goes on calling, after the request's context is canceled,
// must not read it past that, as it would read another request's.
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
			Stateless:    cfg.Stateless,
			JSONResponse: cfg.JSONResponse,
		},
	)
	adapted := adaptor.HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h, ok := r.Context().Value(ctxKey{}).(*heldRequest); ok {
			h.started.Store(true)
			defer h.finish()
			e := s.requests.begin(h.ctx, r.Header)
			defer s.requests.end(r.Header, e)
		}
		ctx := r.Context()
		deadline, hasDeadline := ctx.Deadline()
		transport.ServeHTTP(w, r.WithContext(steadyContext{ //nolint:contextcheck // the request's own context, made stable
			Context:     ctx,
			done:        ctx.Done(),
			deadline:    deadline,
			hasDeadline: hasDeadline,
		}))
	}))
	s.handler = func(c fiber.Ctx) error {
		h := &heldRequest{ctx: c, done: make(chan struct{})}
		c.Locals(ctxKey{}, h)
		err := adapted(c)
		if h.started.Load() && !h.finished.Load() {
			c.ScheduleReclaim(h.done, nil)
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
		e, ok := s.requests.take(req.GetExtra().Header)
		if !ok {
			var zero Out
			return nil, zero, ErrNoContext
		}
		defer e.calls.Done()
		out, err := h(ctx, e.ctx, in)
		if err != nil {
			var zero Out
			return nil, zero, err
		}
		return nil, out, nil
	})
}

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
