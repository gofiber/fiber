package fiber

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

// Benchmark measures req through the app once per iteration of b and returns the
// response to the last iteration, read back as Test returns one. Call it once in a
// benchmark function, and use b.Run to measure several requests:
//
//	func BenchmarkHello(b *testing.B) {
//		app := fiber.New()
//		app.Get("/", func(c fiber.Ctx) error { return c.SendString("Hello, World!") })
//		app.Benchmark(b, httptest.NewRequest(fiber.MethodGet, "/", nil))
//	}
//
// The request is prepared as Test prepares it and sent over a kept-alive in-memory
// connection, so every iteration takes the whole server path: fasthttp parses the
// request, the app routes it and runs its handlers, and the response is written and
// read back. With BenchmarkConfig.HandlerOnly a copy of the parsed request goes
// straight to the app's handler on a reused request context instead, which leaves
// parsing and writing out. BenchmarkConfig.Parallel runs the iterations with
// b.RunParallel. Setup and teardown stay off the timer, except that goroutines past
// GOMAXPROCS, as b.SetParallelism starts, set up their own connection or context on it.
// Allocations are reported, and neither the OnListen hooks nor the startup message run.
//
// An iteration fails, and stops the benchmark with b.Fatal, in two cases:
//   - The app closes the connection without a response, or sends one that cannot be
//     read. A request that finds its kept-alive connection closed before anything was
//     answered is tried once more on a new connection first.
//   - The handler leaves its goroutine, as b.Fatal or a failed require in a handler does.
//     This reports ErrHandlerExited.
//
// Go's -timeout does not apply to benchmarks, so a handler that never answers blocks
// the benchmark.
func (app *App) Benchmark(b *testing.B, req *http.Request, config ...BenchmarkConfig) *http.Response {
	b.Helper()
	cfg := BenchmarkConfig{}
	if len(config) > 0 {
		cfg = config[0]
	}
	r, err := app.newBenchRun(req, cfg)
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
// the way Test sends it, and either the app serving the connections its clients
// dial on an in-memory listener, each one with ServeConn as Test serves its
// connection, or, with HandlerOnly, the app's handler and the request parsed once.
type benchRun struct {
	app      *App
	req      *http.Request
	ln       *fasthttputil.InmemoryListener // nil with HandlerOnly
	tlsState *tls.ConnectionState
	accepted chan struct{}           // closed once the accept loop has returned
	handler  fasthttp.RequestHandler // set with HandlerOnly
	dump     []byte
	clients  []benchClient
	tmpl     fasthttp.Request // the parsed request, with HandlerOnly
	serving  sync.WaitGroup
	mu       sync.Mutex
	stopOnce sync.Once
	exited   atomic.Bool // a handler left its goroutine before the server ended the connection
	head     bool
}

// newBenchRun prepares req as Test does and starts serving the app for it. The
// caller must call stop.
func (app *App) newBenchRun(req *http.Request, cfg BenchmarkConfig) (*benchRun, error) {
	dump, err := testRequestDump(req)
	if err != nil {
		return nil, fmt.Errorf("benchmark: %w", err)
	}
	r := &benchRun{
		app:      app,
		req:      req,
		dump:     dump,
		tlsState: testTLSState(req),
		head:     req.Method == MethodHead,
	}
	if cfg.HandlerOnly {
		if err := r.parseRequest(); err != nil {
			return nil, err
		}
		r.handler = app.Handler() // prepares the app as a server start does
		return r, nil
	}
	r.ln = fasthttputil.NewInmemoryListener()
	r.ln.SetLocalAddr(testConnAddr)
	r.accepted = make(chan struct{})

	// prepare the server for the start, as Test does
	app.startupProcess()
	app.hookServer()

	go r.accept()
	return r, nil
}

// parseRequest reads the dumped request into the template every handler-only
// client copies, as the server would read it off a connection.
func (r *benchRun) parseRequest() error {
	if r.app.server.DisableHeaderNamesNormalizing {
		r.tmpl.Header.DisableNormalizing()
	}
	// Sized to the dump: fasthttp reads the whole header from the buffer, however large it is.
	br := bufio.NewReaderSize(bytes.NewReader(r.dump), len(r.dump))
	err := r.tmpl.Read(br)
	if err == nil && r.tmpl.MayContinue() {
		// The server reads such a body once it has sent 100 Continue.
		err = r.tmpl.ContinueReadBody(br, 0)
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

// accept serves every connection a client dials until the listener is closed.
func (r *benchRun) accept() {
	defer close(r.accepted)
	for {
		conn, err := r.ln.Accept()
		if err != nil {
			return // stop closed the listener
		}
		served := conn
		if r.tlsState != nil {
			served = &testTLSConn{Conn: conn, state: *r.tlsState}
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
			}()
			r.app.server.ServeConn(served) //nolint:errcheck // the client reads the outcome off the connection
			returned = true
		})
	}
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
		cc.dial() //nolint:errcheck // do dials again and returns the error
		c = cc
	}
	r.mu.Lock()
	r.clients = append(r.clients, c)
	r.mu.Unlock()
	return c
}

// ctxClient returns a handler-only client with its own copy of the parsed request,
// on a context whose connection reports what Test's connection reports.
func (r *benchRun) ctxClient() *ctxClient {
	var conn net.Conn = &benchCtxConn{}
	if r.tlsState != nil {
		conn = &testTLSConn{Conn: conn, state: *r.tlsState}
	}
	c := &ctxClient{handler: r.handler, conn: conn}
	r.mu.Lock()
	r.tmpl.CopyTo(&c.tmpl)
	r.mu.Unlock()
	c.ctx = c.newCtx()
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
			b.Error(fmt.Errorf("benchmark: %w", ErrHandlerExited))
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
				fail(fmt.Errorf("benchmark: %w", ErrHandlerExited))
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

// response returns the last response c read, as Test returns one.
func (r *benchRun) response(c benchClient) (*http.Response, error) {
	if c == nil || c.last() == nil {
		return nil, errBenchNoResponse
	}
	resp := c.last()
	// A response read off the connection keeps the Content-Type it came with; a handler-only
	// one gets the default only when the server would give it one.
	resp.Header.SetNoDefaultContentType(r.handler == nil || r.app.server.NoDefaultContentType)
	// WriteTo dates every response, as only fasthttp's server can tell it not to, so the Date
	// the response came with, or its lack of one, is put back where the server would not date it.
	keepDate := r.handler == nil || r.app.server.NoDefaultDate
	var dates []string // PeekAll tells an empty Date from none, which Peek does not
	for _, date := range resp.Header.PeekAll(HeaderDate) {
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
	res, err := httpReadResponse(bufio.NewReader(&raw), r.req)
	if err != nil {
		return nil, fmt.Errorf("benchmark: read response: %w", err)
	}
	if keepDate {
		if len(dates) == 0 {
			res.Header.Del(HeaderDate)
		} else {
			res.Header[HeaderDate] = dates
		}
	}
	return res, nil
}

// stop closes the clients and the listener, and waits until every connection the
// app served has ended. Calls after the first do nothing.
func (r *benchRun) stop() {
	r.stopOnce.Do(func() {
		r.mu.Lock()
		clients := r.clients
		r.clients = nil
		r.mu.Unlock()
		for _, c := range clients {
			c.release()
		}
		if r.ln == nil {
			return // a handler-only run serves no connection
		}
		r.ln.Close() //nolint:errcheck // only a second Close fails, and stop closes it once
		<-r.accepted
		r.serving.Wait()
	})
}

// benchCtxConn is the connection a handler-only context sits on. It reports the
// addresses Test's connection reports and drops what a handler writes to it, such
// as early hints, which nothing reads.
type benchCtxConn struct {
	testConn
}

// Write drops b.
func (*benchCtxConn) Write(b []byte) (int, error) { return len(b), nil }

// ctxClient passes its copy of the parsed request straight to the app's handler on
// a request context it reuses, the way Fiber's own benchmarks call the handler.
type ctxClient struct {
	handler fasthttp.RequestHandler
	conn    net.Conn
	ctx     *fasthttp.RequestCtx
	tmpl    fasthttp.Request
	done    bool
}

// newCtx returns a request context on the client's connection.
func (c *ctxClient) newCtx() *fasthttp.RequestCtx {
	ctx := new(fasthttp.RequestCtx)
	ctx.Init2(c.conn, &disableLogger{}, false)
	return ctx
}

func (c *ctxClient) do() error {
	// The server ends a request by writing its response, which closes a body stream,
	// and then drops its user values, closing any io.Closer among them.
	c.ctx.Response.Reset()
	c.ctx.ResetUserValues()
	c.tmpl.CopyTo(&c.ctx.Request)
	c.handler(c.ctx)
	if timedOut := c.ctx.LastTimeoutErrorResponse(); timedOut != nil {
		// As the server does, answer with the timeout response from a new context: the
		// handler given up on may still use this one, so no later iteration touches it.
		next := c.newCtx()
		timedOut.CopyTo(&next.Response)
		c.ctx = next
	}
	c.done = true
	return nil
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
}

// connClient sends the dumped request over a kept-alive in-memory connection and
// reads each response into the same fasthttp.Response.
type connClient struct {
	run    *benchRun
	conn   net.Conn
	br     *bufio.Reader
	resp   fasthttp.Response
	served bool // conn has carried a response
	done   bool // a do has succeeded
}

func (c *connClient) do() error {
	reused := c.conn != nil && c.served
	err := c.roundTrip()
	if reused && staleConn(err) && !c.run.exited.Load() {
		// The server may close a kept-alive connection between iterations;
		// a fresh connection tells that apart from a request it cannot answer.
		err = c.roundTrip()
	}
	if err != nil {
		if c.run.exited.Load() {
			return fmt.Errorf("benchmark: %w", ErrHandlerExited)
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
	if c.resp.ConnectionClose() {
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

func (c *connClient) dial() error {
	conn, err := c.run.ln.DialWithLocalAddr(testConnAddr)
	if err != nil {
		return fmt.Errorf("benchmark: dial: %w", err)
	}
	c.conn, c.served = conn, false
	c.br.Reset(conn)
	return nil
}

func (c *connClient) closeConn() {
	if c.conn == nil {
		return
	}
	c.conn.Close() //nolint:errcheck // nothing is left to read or write on it
	c.conn = nil
}
