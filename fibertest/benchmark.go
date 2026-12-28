// Package fibertest helps measure a Fiber app in Go's tests, as net/http/httptest
// helps test a net/http handler. It is a package of its own, so that package fiber
// does not import testing and an app built with Fiber links none of it.
package fibertest

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/memconn"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

// BenchmarkConfig is a struct holding Benchmark settings.
type BenchmarkConfig struct {
	// HandlerOnly passes a reused request context straight to the app's
	// handler instead of sending the request over an in-memory connection,
	// so the benchmark leaves out what the server does around the handler:
	// parsing the request, applying its limits and writing the response.
	//
	// Default: false
	HandlerOnly bool

	// Parallel runs the iterations with b.RunParallel, each goroutine on its
	// own connection, or on its own request context with HandlerOnly.
	//
	// Default: false
	Parallel bool
}

// Benchmark measures req through app once per iteration of b and returns the
// response to the last iteration, read back as App.Test returns one. Call it once in
// a benchmark function, and use b.Run to measure several requests:
//
//	func BenchmarkHello(b *testing.B) {
//		app := fiber.New()
//		app.Get("/", func(c fiber.Ctx) error { return c.SendString("Hello, World!") })
//		fibertest.Benchmark(b, app, httptest.NewRequest(fiber.MethodGet, "/", nil))
//	}
//
// The request is prepared as App.Test prepares it and sent over a kept-alive in-memory
// connection the app's server serves, so every iteration takes the whole server path:
// fasthttp parses the request, the app routes it and runs its handlers, and the response
// is written and read back. With BenchmarkConfig.HandlerOnly a copy of the parsed request
// goes straight to the app's handler on a reused request context instead, which leaves
// parsing and writing out. BenchmarkConfig.Parallel runs the iterations with
// b.RunParallel. Setup and teardown stay off the timer, except that goroutines past
// GOMAXPROCS, as b.SetParallelism starts, set up their own connection or context on it.
// Allocations are reported, and neither the OnListen hooks nor the startup message run.
//
// An iteration fails, and stops the benchmark with b.Fatal, in two cases:
//   - The app closes the connection without a response, or sends one that cannot be
//     read, such as one whose header is larger than 64 KiB. A request the server did not
//     read, because it closed the kept-alive connection between iterations, is tried once
//     more on a new connection first.
//   - The handler leaves its goroutine, as b.Fatal or a failed require in a handler does.
//     This reports fiber.ErrHandlerExited.
//
// A response that closes the connection, as every response does with DisableKeepalive,
// makes the next iteration dial a new one on the timer. Go's -timeout does not apply to
// benchmarks, so a handler that never answers blocks the benchmark.
func Benchmark(b *testing.B, app *fiber.App, req *http.Request, config ...BenchmarkConfig) *http.Response {
	b.Helper()
	cfg := BenchmarkConfig{}
	if len(config) > 0 {
		cfg = config[0]
	}
	r, err := newBenchRun(app, req, cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer r.stop()

	b.ReportAllocs()
	var last benchClient
	if cfg.Parallel {
		last = r.loopParallel(b)
	} else {
		last = r.loop(b)
	}
	resp, err := r.response(last)
	if err != nil {
		b.Fatal(err)
	}
	return resp
}

// errBenchNoResponse reports a connection the app closed before it answered.
var errBenchNoResponse = errors.New("benchmark: the app closed the connection without a response")

// errBenchWrite reports a request that could not be written on the connection.
var errBenchWrite = errors.New("benchmark: write request")

// benchReadBufferSize bounds the response header a benchmark client can read.
const benchReadBufferSize = 64 * 1024

// benchClient sends the request of a benchmark run through the app, once per call
// of do. A client serves one goroutine at a time.
type benchClient interface {
	// do sends the request once and reads the response.
	do() error
	// last returns the response to the last successful do, or nil before one.
	last() *fasthttp.Response
	// release closes what the client holds.
	release()
}

// benchRun is what one Benchmark call measures against: the request, dumped once
// the way App.Test sends it, and either the app's server serving the in-memory
// connections its clients dial or, with HandlerOnly, the app's handler and the request
// parsed once.
type benchRun struct {
	app      *fiber.App
	req      *http.Request
	tlsState *tls.ConnectionState
	handler  fasthttp.RequestHandler // set with HandlerOnly
	dump     []byte
	clients  []benchClient
	tmpl     fasthttp.Request // the parsed request, with HandlerOnly
	serving  sync.WaitGroup
	mu       sync.Mutex
	stopOnce sync.Once
	exited   atomic.Bool // a handler left its goroutine before the server ended the connection
	stopped  bool        // guarded by mu: stop has begun, so no connection is served
	head     bool
	streams  bool // with HandlerOnly: the server hands the handler the body as a stream
}

// newBenchRun prepares req as App.Test does and sets up app to measure it. The caller
// must call stop.
func newBenchRun(app *fiber.App, req *http.Request, cfg BenchmarkConfig) (*benchRun, error) {
	dump, err := memconn.Dump(req)
	if err != nil {
		return nil, fmt.Errorf("benchmark: %w", err)
	}
	r := &benchRun{
		app:      app,
		req:      req,
		dump:     dump,
		tlsState: memconn.TLSState(req),
		head:     req.Method == fiber.MethodHead,
	}
	if cfg.HandlerOnly {
		if err := r.parseRequest(); err != nil {
			return nil, err
		}
		r.handler = app.Handler() // prepares the app as a server start does
		return r, nil
	}
	// Prepares the app once, off the timer, as a server start does. fasthttp itself closes
	// the connection after a request with both Content-Length and Transfer-Encoding.
	app.Handler()
	return r, nil
}

// parseRequest reads the dumped request into the template every handler-only
// client copies, as the server would read it off a connection.
func (r *benchRun) parseRequest() error {
	if r.app.Server().DisableHeaderNamesNormalizing {
		r.tmpl.Header.DisableNormalizing()
	}
	// Sized to the dump: fasthttp reads the whole header from the buffer, however large it is.
	br := bufio.NewReaderSize(bytes.NewReader(r.dump), len(r.dump))
	err := r.tmpl.Header.Read(br)
	if err == nil {
		// The server reads the body after it has sent 100 Continue when the request expects it,
		// and reads a multipart form up front unless DisablePreParseMultipartForm is set.
		s := r.app.Server()
		preParse := !s.DisablePreParseMultipartForm
		// A server that Fiber has started streams every body, for Fiber to read it first, and has an ExpectHandler for that.
		if s.StreamRequestBody && (r.app.Config().StreamRequestBody || s.ExpectHandler == nil) {
			// Read as the server reads it, so an iteration streams the body when the server would.
			err = r.tmpl.ContinueReadBodyStream(br, s.MaxRequestBodySize, preParse)
			r.streams = r.tmpl.IsBodyStream()
			if r.streams {
				var body []byte
				body, err = io.ReadAll(r.tmpl.BodyStream())
				r.tmpl.SetBody(body) // kept for every iteration to stream again
			}
		} else {
			err = r.tmpl.ContinueReadBody(br, 0, preParse)
		}
	}
	if err != nil {
		return fmt.Errorf("benchmark: parse request: %w", err)
	}
	if r.tlsState != nil {
		// The server gives a request read off a TLS connection an https URI.
		r.tmpl.URI().SetScheme("https")
	}
	return nil
}

// serve serves conn, the server end of a client's connection, until it is closed, and
// closes conn.served once the server has let go of it. It reports false once stop has begun.
func (r *benchRun) serve(conn *benchServedConn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return false
	}
	var served net.Conn = conn
	if r.tlsState != nil {
		served = &memconn.TLSConn{Conn: conn, State: *r.tlsState}
	}
	r.serving.Go(func() {
		returned := false
		defer func() {
			if !returned {
				// The handler left this goroutine, as runtime.Goexit and so b.Fatal do, before the
				// server ended the connection: end it, so its client stops waiting for a response.
				r.exited.Store(true)
				served.Close() //nolint:errcheck // the connection is done with either way
			}
			close(conn.served)
		}()
		r.app.Server().ServeConn(served) //nolint:errcheck // the client reads the outcome off the connection
		returned = true
	})
	return true
}

// client returns a new client of the run, ready to send. It is safe for concurrent
// use; stop closes every client it returned.
func (r *benchRun) client() benchClient {
	var c benchClient
	if r.handler != nil {
		c = r.ctxClient()
	} else {
		cc := &connClient{run: r, br: bufio.NewReaderSize(nil, benchReadBufferSize)}
		cc.resp.SkipBody = r.head
		cc.resp.KeepBodyBuffer = true // every iteration reads into the same response
		// Dialed now, so the first iteration does not pay for it. A dial that fails can
		// only follow stop; the first do dials again and reports it.
		if cc.dial() == nil {
			// The server has read, or let go of the connection, which the first iteration then
			// reports: setup ends here, off the timer.
			select {
			case <-cc.server.reading:
			case <-cc.server.served:
			}
		}
		c = cc
	}
	r.mu.Lock()
	r.clients = append(r.clients, c)
	r.mu.Unlock()
	return c
}

// ctxClient returns a handler-only client with its own copy of the parsed request,
// on a context whose connection reports what App.Test's connection reports.
func (r *benchRun) ctxClient() *ctxClient {
	var conn net.Conn = &benchCtxConn{addr: memconn.NewAddr()}
	if r.tlsState != nil {
		conn = &memconn.TLSConn{Conn: conn, State: *r.tlsState}
	}
	c := &ctxClient{handler: r.handler, server: r.app.Server(), conn: conn, serverName: serverName(r.app.Server())}
	r.mu.Lock()
	r.tmpl.CopyTo(&c.tmpl)
	r.mu.Unlock()
	if r.streams {
		c.stream = new(bytes.Reader)
	}
	c.ctx = new(fasthttp.RequestCtx)
	return c
}

// loop runs one client through every iteration of b.
func (r *benchRun) loop(b *testing.B) benchClient {
	b.Helper()
	c := r.client()
	inDo := false
	defer func() {
		if inDo {
			// A handler-only handler runs on this goroutine, so one that leaves it, as
			// runtime.Goexit and b.Fatal do, ends the benchmark here, past every return.
			b.Error(fmt.Errorf("benchmark: %w", fiber.ErrHandlerExited))
		}
	}()
	for b.Loop() {
		inDo = true
		err := c.do()
		inDo = false
		if err != nil {
			b.Fatal(err)
		}
	}
	return c
}

// loopParallel runs the iterations of b with b.RunParallel, each goroutine on its own
// client. The clients for GOMAXPROCS goroutines are made before the timer starts; a
// goroutine past them, as b.SetParallelism starts, makes its own. It returns a client
// that ran.
func (r *benchRun) loopParallel(b *testing.B) benchClient {
	b.Helper()
	clients := make([]benchClient, runtime.GOMAXPROCS(0))
	for i := range clients {
		clients[i] = r.client()
	}

	var (
		next  atomic.Int64
		mu    sync.Mutex
		first error
	)
	fail := func(err error) {
		mu.Lock()
		if first == nil {
			first = err
		}
		mu.Unlock()
		// Marked failed, RunParallel lets a goroutine return before pb.Next reports false
		// instead of failing the benchmark with its own message, so first is reported below.
		b.Fail()
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		var c benchClient
		if i := int(next.Add(1) - 1); i < len(clients) {
			c = clients[i]
		} else {
			c = r.client()
		}
		inDo := false
		defer func() {
			if inDo {
				// A handler-only handler that left this goroutine, as runtime.Goexit does.
				fail(fmt.Errorf("benchmark: %w", fiber.ErrHandlerExited))
			}
		}()
		for pb.Next() {
			inDo = true
			err := c.do()
			inDo = false
			if err != nil {
				fail(err)
				return
			}
		}
	})
	b.StopTimer()
	if first != nil {
		b.Fatal(first)
	}
	return r.ranClient()
}

// ranClient returns the first client that has a response, or nil when none has one.
func (r *benchRun) ranClient() benchClient {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.clients {
		if c.last() != nil {
			return c
		}
	}
	return nil
}

// response returns the last response c read, as App.Test returns one.
func (r *benchRun) response(c benchClient) (*http.Response, error) {
	if c == nil || c.last() == nil {
		return nil, errBenchNoResponse
	}
	resp := c.last()
	// A response read off the connection keeps the Content-Type it came with; a handler-only
	// one gets the default only when the server would give it one.
	resp.Header.SetNoDefaultContentType(r.handler == nil || r.app.Server().NoDefaultContentType)
	// The server names a response the handler left without a Server header as it writes it,
	// which a handler-only iteration does not.
	if name := serverName(r.app.Server()); r.handler != nil && name != "" && len(resp.Header.Server()) == 0 {
		resp.Header.SetServer(name)
	}
	// WriteTo dates every response, as only fasthttp's server can tell it not to, so the Date
	// the response came with, or its lack of one, is put back where the server would not date it.
	keepDate := r.handler == nil || r.app.Server().NoDefaultDate
	var dates []string // PeekAll tells an empty Date from none, which Peek does not
	for _, date := range resp.Header.PeekAll(fiber.HeaderDate) {
		dates = append(dates, string(date))
	}
	if resp.Header.ContentLength() == -1 && !resp.IsBodyStream() {
		// A body read off a chunked response is written chunked again, as it arrived.
		resp.SetBodyStream(bytes.NewReader(bytes.Clone(resp.Body())), -1)
	}
	var raw bytes.Buffer
	if _, err := resp.WriteTo(&raw); err != nil {
		return nil, fmt.Errorf("benchmark: write response: %w", err)
	}
	res, err := readResponse(bufio.NewReader(&raw), r.req)
	if err != nil {
		return nil, fmt.Errorf("benchmark: read response: %w", err)
	}
	if keepDate {
		if len(dates) == 0 {
			res.Header.Del(fiber.HeaderDate)
		} else {
			res.Header[fiber.HeaderDate] = dates
		}
	}
	return res, nil
}

// stop closes the clients and waits until every connection the app served has ended.
// Calls after the first do nothing.
func (r *benchRun) stop() {
	r.stopOnce.Do(func() {
		r.mu.Lock()
		clients := r.clients
		r.clients = nil
		r.stopped = true
		// A multipart form the template read up front may keep a file part on disk.
		r.tmpl.RemoveMultipartFormFiles()
		r.mu.Unlock()
		for _, c := range clients {
			c.release()
		}
		r.serving.Wait()
	})
}

// benchCtxConn is the connection a handler-only context sits on. It reports an address
// of its own, as the connection App.Test serves does, has nothing to read, and drops
// what a handler writes to it, such as early hints, which nothing reads.
type benchCtxConn struct {
	addr *net.TCPAddr
}

// Read reports the end of the connection: no request is read off it.
func (*benchCtxConn) Read([]byte) (int, error) { return 0, io.EOF }

// Write drops b.
func (*benchCtxConn) Write(b []byte) (int, error) { return len(b), nil }

// Close does nothing: the connection holds nothing.
func (*benchCtxConn) Close() error { return nil }

// LocalAddr returns the connection's address.
func (c *benchCtxConn) LocalAddr() net.Addr { return c.addr }

// RemoteAddr returns the connection's address.
func (c *benchCtxConn) RemoteAddr() net.Addr { return c.addr }

// SetDeadline does nothing: no read or write on the connection waits.
func (*benchCtxConn) SetDeadline(time.Time) error { return nil }

// SetReadDeadline does nothing: no read on the connection waits.
func (*benchCtxConn) SetReadDeadline(time.Time) error { return nil }

// SetWriteDeadline does nothing: no write on the connection waits.
func (*benchCtxConn) SetWriteDeadline(time.Time) error { return nil }

// serverName returns the Server header s gives each response before the handler runs, and
// again as it writes one the handler left without it, as fasthttp names it: s.Name, or
// fasthttp's own name unless NoDefaultServerHeader.
func serverName(s *fasthttp.Server) string {
	if s.Name == "" && !s.NoDefaultServerHeader {
		return "fasthttp"
	}
	return s.Name
}

// discardLogger is the logger of a handler-only context: it drops what fasthttp logs.
type discardLogger struct{}

// Printf drops the message.
func (*discardLogger) Printf(string, ...any) {}

// readResponse reads the response Benchmark returns; tests replace it.
var readResponse = http.ReadResponse

// ctxClient passes its copy of the parsed request straight to the app's handler on
// a request context it reuses, the way Fiber's own benchmarks call the handler.
type ctxClient struct {
	serverName string // the Server header the server gives each response, if any
	handler    fasthttp.RequestHandler
	server     *fasthttp.Server
	conn       net.Conn
	ctx        *fasthttp.RequestCtx
	stream     *bytes.Reader // the body stream of every request, with StreamRequestBody
	tmpl       fasthttp.Request
	done       bool
}

func (c *ctxClient) do() error {
	// The server ends a request by writing its response, which closes a body stream,
	// and then drops its user values, closing any io.Closer among them.
	c.ctx.Response.Reset()
	c.ctx.ResetUserValues()
	c.begin()
	c.handler(c.ctx)
	if timedOut := c.ctx.LastTimeoutErrorResponse(); timedOut != nil {
		// As the server does, answer with the timeout response from a new context: the
		// handler given up on may still use this one, so no later iteration touches it.
		next := new(fasthttp.RequestCtx)
		timedOut.CopyTo(&next.Response)
		c.ctx = next
		if c.stream != nil {
			c.stream = new(bytes.Reader) // the handler given up on may still read the old one
		}
	}
	c.done = true
	return nil
}

// begin gives the context the request and the state the server sets up for each
// request it reads: a new ID and start time, no hijack, and the response defaults,
// the Server header among them.
func (c *ctxClient) begin() {
	ctx := c.ctx
	ctx.Init2(c.conn, &discardLogger{}, false)
	c.tmpl.CopyTo(&ctx.Request)
	ctx.Hijack(nil)
	ctx.HijackSetNoResponse(false)
	ctx.Response.Header.SetNoDefaultContentType(c.server.NoDefaultContentType)
	if c.serverName != "" {
		ctx.Response.Header.SetServer(c.serverName) // a handler can still set its own
	}
	if c.server.DisableHeaderNamesNormalizing {
		ctx.Response.Header.DisableNormalizing()
	}
	if c.stream != nil {
		c.stream.Reset(c.tmpl.Body())
		ctx.Request.SetBodyStream(c.stream, ctx.Request.Header.ContentLength())
	}
}

func (c *ctxClient) last() *fasthttp.Response {
	if !c.done {
		return nil
	}
	return &c.ctx.Response
}

func (c *ctxClient) release() {
	// Kept until now, so the last response, which may stream from them, could be read.
	c.ctx.Response.Reset()
	c.ctx.ResetUserValues()
	// The server ends a request by removing the files of a form the handler read; the
	// next iteration did so for the one before.
	c.ctx.Request.RemoveMultipartFormFiles()
}

// connClient sends the dumped request over a kept-alive in-memory connection and
// reads each response into the same fasthttp.Response.
type connClient struct {
	run    *benchRun
	conn   net.Conn
	server *benchServedConn // the server end of conn
	br     *bufio.Reader
	resp   fasthttp.Response
	served bool // conn has carried a response
	done   bool // a do has succeeded
}

func (c *connClient) do() error {
	server, reused := c.server, c.conn != nil && c.served
	var read int64
	if reused {
		read = server.read.Load()
	}
	err := c.roundTrip()
	if reused && staleConn(err) && server.read.Load() == read && !c.run.exited.Load() {
		// The server may close a kept-alive connection between iterations, before it reads
		// the next request; a fresh connection tells that apart from a request it cannot answer.
		err = c.roundTrip()
	}
	if err != nil {
		if c.run.exited.Load() {
			return fmt.Errorf("benchmark: %w", fiber.ErrHandlerExited)
		}
		return err
	}
	c.done = true
	return nil
}

func (c *connClient) last() *fasthttp.Response {
	if !c.done {
		return nil
	}
	return &c.resp
}

func (c *connClient) release() {
	c.closeConn()
}

// roundTrip writes the request on the connection, dialing one first if needed,
// and reads the response.
func (c *connClient) roundTrip() error {
	if c.conn == nil {
		if err := c.dial(); err != nil {
			return err
		}
	}
	if _, err := c.conn.Write(c.run.dump); err != nil {
		c.closeConn()
		return fmt.Errorf("%w: %w", errBenchWrite, err)
	}
	if err := c.resp.Read(c.br); err != nil {
		c.closeConn()
		if errors.Is(err, io.EOF) {
			return errBenchNoResponse
		}
		return fmt.Errorf("benchmark: read response: %w", err)
	}
	// After a response that closes the connection, or a 101 Switching Protocols, which hands
	// it to another protocol, the next iteration dials a new one.
	if c.resp.ConnectionClose() || c.resp.StatusCode() == fasthttp.StatusSwitchingProtocols {
		c.closeConn()
	} else {
		c.served = true
	}
	return nil
}

// staleConn reports whether err is what a kept-alive connection the server closed
// between iterations gives: a request it cannot take, or no byte of a response. A
// response that fails to parse is the app's answer and is not tried again.
func staleConn(err error) bool {
	return errors.Is(err, errBenchWrite) || errors.Is(err, errBenchNoResponse)
}

// errBenchStopped reports a connection dialed after the run was stopped.
var errBenchStopped = errors.New("benchmark: dial: the run is stopped")

// dial connects the client to the app over a new in-memory connection the run serves.
func (c *connClient) dial() error {
	if c.server != nil {
		// As a client's next connection follows its last, the server lets go of the last one
		// first: one it is still closing keeps its place in limits such as Concurrency.
		<-c.server.served
	}
	pc := fasthttputil.NewPipeConns()
	addr := memconn.NewAddr() // the connection's own, as App.Test's connection has
	pc.SetAddresses(addr, addr, addr, addr)
	server := &benchServedConn{Conn: pc.Conn2(), reading: make(chan struct{}), served: make(chan struct{})}
	if !c.run.serve(server) {
		pc.Close() //nolint:errcheck // neither end was used
		return errBenchStopped
	}
	c.conn, c.server, c.served = pc.Conn1(), server, false
	c.br.Reset(c.conn)
	return nil
}

// benchServedConn is the server end of a benchmark connection. It counts the bytes the
// server reads, so its client can tell a request the server read from one it never saw,
// and tells when the server first reads and when it has let go of the connection.
type benchServedConn struct {
	net.Conn
	reading chan struct{} // closed at the server's first read
	served  chan struct{} // closed once the server has let go of the connection
	read    atomic.Int64
	first   sync.Once
}

func (c *benchServedConn) Read(p []byte) (int, error) {
	c.first.Do(func() { close(c.reading) })
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err //nolint:wrapcheck // the server reads the connection's error as it is
}

func (c *connClient) closeConn() {
	if c.conn == nil {
		return
	}
	c.conn.Close() //nolint:errcheck // nothing is left to read or write on it
	c.conn = nil
}
