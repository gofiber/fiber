// Package sse provides a small Server-Sent Events handler for Fiber.
//
// The package focuses on the SSE transport: response headers, wire formatting,
// flushing, heartbeat comments, and disconnect detection via flush errors.
// Application-specific concerns such as topics, replay storage, authentication,
// and pub/sub fan-out intentionally stay outside the core middleware.
package sse

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/httpbridge"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

var errStreamClosed = errors.New("sse: stream closed")

// ErrWriteTimeout ends a stream whose client did not take a write within
// Config.WriteTimeout.
var ErrWriteTimeout = errors.New("sse: write timed out")

// ErrShutdown ends a stream that is open when its app or server shuts down, or that starts
// while the app does, unless Config.KeepOpenOnShutdown is set.
var ErrShutdown = errors.New("sse: server is shutting down")

// streamBody starts Handler on the first Read, once the middleware chain has returned. Close waits
// for Handler and OnClose, as fasthttp reuses the RequestCtx next; an unread body runs OnDiscard instead.
type streamBody struct {
	// base is the origin of writeDue. Its monotonic clock reading keeps a step of the wall clock from
	// moving a deadline.
	base      time.Time
	ctx       context.Context //nolint:containedctx // the one that c had in the handler, nil if it had ended
	reader    io.ReadCloser
	c         fiber.Ctx
	stream    *Stream
	run       func()
	onDiscard func(c fiber.Ctx)
	done      chan struct{}
	closeErr  error
	// fctx is the request whose write deadline WriteTimeout sets, nil without one.
	fctx         *fasthttp.RequestCtx
	writeTimeout time.Duration
	// writeDue is the deadline of the write the server is in, in ns since base plus one; 0 if none.
	writeDue  atomic.Int64
	startOnce sync.Once
	isTimed   bool // timeout.New runs the handler
	closeOnce sync.Once
}

// New creates a new SSE handler.
func New(config ...Config) fiber.Handler {
	cfg := configDefault(config...)
	if cfg.Handler == nil {
		panic("sse: Handler must not be nil")
	}

	return func(c fiber.Ctx) error {
		c.Set(fiber.HeaderContentType, fiber.MIMETextEventStream)
		c.Append(fiber.HeaderCacheControl, "no-cache") // a guard ahead may have set "private"
		// No Connection field: an HTTP/1.1 connection persists by default, and the server sends
		// keep-alive to an HTTP/1.0 client that asked for it and close when it ends the connection.
		c.Set("X-Accel-Buffering", "no")

		// A Stream kept past the request must not alias its header buffer.
		ctx, given := c.Context(), context.Context(nil)
		if ctx.Err() == nil { // or the stream ends at once
			given = ctx
			ctx = context.WithoutCancel(ctx) // until it starts
		}
		stream := newStream(ctx, nil, utils.CopyString(c.Get(fiber.HeaderLastEventID)), c.App().Config().JSONEncoder)

		c.Abandon()
		requesthold.RunsOn(c.RequestCtx()) // for the contexts in front, if an app called this one's on the request

		var serverShutdown, clientLeft <-chan struct{}
		// Taken before the client gets a byte: behind FiberApp a shutdown of the app is over at once, and the next call
		// returns a new channel.
		appShutdown := c.App().ShutdownSignal()
		body := &streamBody{
			stream: stream, c: c, ctx: given, isTimed: answer.RunOf(c.RequestCtx()) != nil,
			onDiscard: cfg.OnDiscard, done: make(chan struct{}),
		}
		fctx := c.RequestCtx()
		clientLeft = requesthold.ClientLeft(fctx)
		// Only on a connection that a server serves, one of the app or, behind FiberApp, of net/http: a deadline on
		// the connection of a context built with Init panics, and Done panics on a context that no server set up.
		isServed := requesthold.Served(fctx)
		if isServed && !cfg.KeepOpenOnShutdown {
			// The server closes this channel when its shutdown begins, which also covers
			// app.Server().Shutdown. One already closed says nothing: fasthttp leaves it
			// closed after a shutdown that gave up waiting.
			if done := requesthold.ServerDone(fctx); !isClosed(done) {
				serverShutdown = done
			}
		}
		if cfg.WriteTimeout > 0 && (isServed || requesthold.Bridged(fctx)) {
			body.base = time.Now()
			body.fctx = fctx
			body.writeTimeout = cfg.WriteTimeout
		}
		body.run = func() {
			var streamErr error
			defer func() {
				if cfg.OnClose != nil {
					finalErr := streamErr
					if finalErr == nil {
						finalErr = stream.Err()
					}
					httpbridge.LogPanic("OnClose of an sse stream", func() { cfg.OnClose(c, finalErr) })
				}
			}()
			defer func() {
				if recovered := recover(); recovered != nil {
					streamErr = fmt.Errorf("sse: handler panic: %v", recovered)
				}
			}()
			defer stream.closeStream()

			// The server sends the response header with the first bytes of the body, so write some
			// at once: the client then knows the stream is open (EventSource fires open) before
			// Handler has an event to send, and the header goes out in a write that WriteTimeout
			// bounds. Without a retry field to send, a comment does it, which a client ignores.
			// A write that fails ends the stream, and Handler still runs, so that OnClose never
			// does without it: Done and its own first write tell it.
			if cfg.Retry > 0 {
				stream.Retry(cfg.Retry) //nolint:errcheck // the stream keeps the error for Handler and OnClose
			} else {
				stream.Comment("") //nolint:errcheck // the stream keeps the error for Handler and OnClose
			}
			// Only now, so that a client that connects while the app shuts down still gets the
			// bytes above, the retry delay among them, before its stream ends.
			if !cfg.KeepOpenOnShutdown {
				stream.watchShutdown(appShutdown, serverShutdown)
			}
			if clientLeft != nil {
				go body.endWithRequest(clientLeft)
			}

			if !cfg.DisableHeartbeat {
				stopHeartbeat := stream.startHeartbeat(cfg.HeartbeatInterval)
				if stopHeartbeat != nil {
					defer stopHeartbeat()
				}
			}

			streamErr = cfg.Handler(c, stream)
			if streamErr == nil {
				streamErr = stream.Err()
			}
		}
		// The server closes the values of a request as it resets it, which it does before it closes the stream of a response
		// that it has not sent: OnDiscard reads the request.
		wiretarget.SetBeforeAnswer(c.RequestCtx(), bodyKey{}, body)
		return c.SendStream(body)
	}
}

// bodyKey is of the user value that is the body of the stream.
type bodyKey struct{}

func (b *streamBody) start() {
	// The stream ends with the context of the handler, which a caller may have taken off c again. If a middleware in front
	// has canceled that as the handlers returned, or is timeout.New, whose deadline is not for the stream, it ends with the
	// one that c has now.
	ctx := b.ctx
	if ctx != nil && (b.isTimed || errors.Is(context.Cause(ctx), context.Canceled)) {
		ctx = b.c.Context()
	}
	if ctx != nil && !errors.Is(context.Cause(ctx), context.Canceled) {
		b.stream.ctx, b.stream.cancel = context.WithCancel(streamContext{Context: ctx, values: b.ctx})
	}
	b.reader = fasthttp.NewStreamReader(func(w *bufio.Writer) {
		defer close(b.done)
		b.stream.w = w
		b.run()
	})
}

// streamContext ends as its Context does, and has the values of another one.
type streamContext struct {
	context.Context //nolint:containedctx // see above
	values          context.Context
}

func (c streamContext) Value(key any) any {
	if key == endKey {
		return c.Context.Value(key)
	}
	return c.values.Value(key)
}

// endKey is the key under which the context package asks a context for the one that it ends with. Without an answer, it takes a goroutine
// to follow the end, and does not learn its cause.
var endKey = func() any {
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	asked := &askedContext{Context: ended}
	_ = context.Cause(asked) //nolint:errcheck // only the key counts
	return asked.key
}()

// askedContext notes the key that it was asked for last.
type askedContext struct {
	context.Context //nolint:containedctx // see above
	key             any
}

func (c *askedContext) Value(key any) any {
	c.key = key
	return nil
}

func (b *streamBody) Read(p []byte) (int, error) {
	b.startOnce.Do(b.start)
	if b.reader == nil {
		return 0, io.ErrClosedPipe
	}
	if b.writeTimeout <= 0 {
		return b.reader.Read(p) //nolint:wrapcheck // fasthttp expects the reader's own io.EOF
	}
	// The server is back for more, so it has written what the last Read returned.
	b.writeDue.Store(0)
	n, err := b.reader.Read(p)
	// It writes what this one returns next, the end of the response included.
	b.armWriteDeadline()
	return n, err //nolint:wrapcheck // fasthttp expects the reader's own io.EOF
}

// armWriteDeadline gives the write the server makes next WriteTimeout. fasthttp lifts a write
// deadline that the handler set once it is done with the response.
func (b *streamBody) armWriteDeadline() {
	now := time.Now()
	if err := b.fctx.SetWriteDeadline(now.Add(b.writeTimeout)); err != nil {
		return // no connection, or a request that timed out: nothing bounds the write
	}
	due := now.Sub(b.base) + b.writeTimeout
	if due < 0 { // a WriteTimeout near math.MaxInt64 overflows: the write never times out
		due = math.MaxInt64 - 1
	}
	b.writeDue.Store(int64(due) + 1)
}

// writeTimedOut reports whether the server stopped in a write past its deadline, which is
// then what failed it.
func (b *streamBody) writeTimedOut() bool {
	due := b.writeDue.Load()
	return due != 0 && int64(time.Since(b.base))+1 >= due
}

// endWithRequest ends the stream once left is closed, as the client gives up the request over HTTP/2, or the server a client
// that did not take a write. Without it, a stream that waits would learn that with its next event only. It returns when the
// stream ends either way.
func (b *streamBody) endWithRequest(left <-chan struct{}) {
	select {
	case <-left:
		if b.writeTimedOut() {
			b.stream.timedOut.Store(true)
		}
		b.stream.abort()
	case <-b.stream.done:
	}
}

func (b *streamBody) Close() error {
	discarded := false
	b.closeOnce.Do(func() {
		started := true
		b.startOnce.Do(func() { started = false })
		if !started {
			b.stream.closeStream()
			discarded = true
			return
		}
		if b.writeTimedOut() {
			b.stream.timedOut.Store(true)
			select {
			case <-b.done:
			default:
				// A handler that does not watch the stream can take long to return: close the
				// connection of the client that did not take the write now, not only after it.
				// On its own goroutine: a TLS Close can block for seconds on its close_notify,
				// and abort waits for an event that is encoded under the stream lock.
				conn := b.fctx.Conn()
				go func() { _ = conn.Close() }() //nolint:errcheck // a write to it failed already, and fasthttp closes it too
			}
		}
		// Closing the pipe first frees a write that holds the stream lock.
		b.closeErr = b.reader.Close()
		b.stream.abort()
		<-b.done
	})
	// Outside closeOnce: replacing the response through c in OnDiscard closes this body again.
	if discarded && b.onDiscard != nil {
		httpbridge.LogPanic("OnDiscard of an sse stream", func() { b.onDiscard(b.c) })
	}
	return b.closeErr
}

// Stream is an active SSE response stream.
// Stream is safe for concurrent use.
type Stream struct {
	ctx         context.Context //nolint:containedctx // Stream exposes a per-stream context canceled with the stream lifecycle.
	cancel      context.CancelFunc
	err         error
	w           *bufio.Writer
	done        chan struct{}
	jsonMarshal utils.JSONMarshal
	lastEventID string
	isClosed    bool
	// timedOut is set when the server cut a client that did not take a write: the write
	// that fails on it then reports ErrWriteTimeout.
	timedOut atomic.Bool
	once     sync.Once
	mu       sync.Mutex
}

func newStream(ctx context.Context, w *bufio.Writer, lastEventID string, jsonMarshal ...utils.JSONMarshal) *Stream { //nolint:contextcheck // ctx is the parent for the derived stream lifecycle context.
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithCancel(ctx)
	return &Stream{
		ctx:         ctx,
		cancel:      cancel,
		w:           w,
		done:        make(chan struct{}),
		jsonMarshal: jsonMarshalOrDefault(jsonMarshal),
		lastEventID: lastEventID,
	}
}

// Context returns a context canceled when the stream ends or a write fails.
func (s *Stream) Context() context.Context {
	return s.ctx
}

// Done returns a channel closed when a write fails, the client leaves over HTTP/2,
// the server closes the response body, the app begins to shut down, or the handler
// returns.
func (s *Stream) Done() <-chan struct{} {
	return s.done
}

// LastEventID returns the Last-Event-ID header value sent by the client.
func (s *Stream) LastEventID() string {
	return s.lastEventID
}

// Err returns the error that ended the stream: the first error a write returned,
// ErrWriteTimeout, ErrShutdown, or "sse: stream closed" when the client left over HTTP/2 or the
// server closed the response body. It is nil while the stream is open and after a normal handler
// return.
func (s *Stream) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Event writes one SSE event and flushes it to the client.
func (s *Stream) Event(event Event) error {
	return s.write(func(w *bufio.Writer) error {
		return writeEvent(w, event, s.jsonMarshal)
	})
}

// Comment writes one SSE comment and flushes it to the client.
func (s *Stream) Comment(comment string) error {
	return s.write(func(w *bufio.Writer) error {
		return writeComment(w, comment)
	})
}

// Retry writes an SSE retry field and flushes it to the client.
func (s *Stream) Retry(retry time.Duration) error {
	if retry <= 0 {
		return nil
	}
	return s.write(func(w *bufio.Writer) error {
		writeRetryField(w, retry)
		if err := w.WriteByte('\n'); err != nil {
			return fmt.Errorf("sse: write retry: %w", err)
		}
		return nil
	})
}

// ResetLastEventID writes an empty id field and flushes it to the client, which clears
// its last event ID: until an event sets another, it reconnects without a Last-Event-ID
// header. The frame dispatches no event.
func (s *Stream) ResetLastEventID() error {
	return s.write(func(w *bufio.Writer) error {
		writeEventField(w, "id: ", "")
		if err := w.WriteByte('\n'); err != nil {
			return fmt.Errorf("sse: write id: %w", err)
		}
		return nil
	})
}

func (s *Stream) write(fn func(w *bufio.Writer) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.err != nil {
		return s.err
	}
	if s.isClosed {
		return errStreamClosed
	}
	if err := fn(s.w); err != nil {
		return s.failLocked(err)
	}
	if err := s.w.Flush(); err != nil {
		return s.failLocked(err)
	}
	return nil
}

func (s *Stream) failLocked(err error) error {
	if s.timedOut.Load() {
		err = ErrWriteTimeout
	}
	s.err = err
	s.isClosed = true
	s.once.Do(func() {
		s.cancel()
		close(s.done)
	})
	return err
}

// abort ends a stream the handler has not finished, so Err reports it.
func (s *Stream) abort() {
	err := errStreamClosed
	if s.timedOut.Load() {
		err = ErrWriteTimeout
	}
	s.end(err)
}

// watchShutdown ends the stream with ErrShutdown once its app begins to shut down, which
// closes app, or its server does, which closes server, so that a handler that watches Done
// returns and the shutdown, which waits for every connection, can finish. A stream that
// starts while app is closed ends before Handler runs.
func (s *Stream) watchShutdown(app, server <-chan struct{}) {
	if isClosed(app) || isClosed(server) {
		s.end(ErrShutdown)
		return
	}
	go s.endOnShutdown(app, server)
}

// endOnShutdown waits for app or server to be closed and ends the stream then. It returns
// when the stream ends either way.
func (s *Stream) endOnShutdown(app, server <-chan struct{}) {
	select {
	case <-app:
		s.end(ErrShutdown)
	case <-server:
		s.end(ErrShutdown)
	case <-s.done:
	}
}

// isClosed reports whether ch is closed; a nil channel never is.
func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// end ends a stream that is still open with err, which Err and later writes report.
func (s *Stream) end(err error) {
	s.mu.Lock()
	if !s.isClosed {
		s.err = err
	}
	s.mu.Unlock()
	s.closeStream()
}

func (s *Stream) closeStream() {
	s.mu.Lock()
	s.isClosed = true
	s.mu.Unlock()
	s.once.Do(func() {
		s.cancel()
		close(s.done)
	})
}

func (s *Stream) startHeartbeat(interval time.Duration) func() {
	if interval <= 0 {
		return nil
	}

	stop := make(chan struct{})
	var stopOnce sync.Once
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := s.Comment(""); err != nil {
					return
				}
			case <-stop:
				return
			case <-s.Done():
				return
			}
		}
	}()

	return func() {
		stopOnce.Do(func() {
			close(stop)
		})
		<-done
	}
}
