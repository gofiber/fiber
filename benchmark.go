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
	"sync"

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

// errBenchNoResponse reports a connection the app closed before it answered.
var errBenchNoResponse = errors.New("benchmark: the app closed the connection without a response")

// errBenchHandlerOnly is returned until the handler-only mode exists.
var errBenchHandlerOnly = errors.New("benchmark: HandlerOnly is not supported yet")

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
// the way Test sends it, and the app serving the connections its clients dial on
// an in-memory listener, each one with ServeConn as Test serves its connection.
type benchRun struct {
	app      *App
	req      *http.Request
	ln       *fasthttputil.InmemoryListener
	tlsState *tls.ConnectionState
	accepted chan struct{} // closed once the accept loop has returned
	dump     []byte
	clients  []benchClient
	serving  sync.WaitGroup
	mu       sync.Mutex
	stopOnce sync.Once
	head     bool
}

// newBenchRun prepares req as Test does and starts serving the app for it. The
// caller must call stop.
func (app *App) newBenchRun(req *http.Request, cfg BenchmarkConfig) (*benchRun, error) {
	if cfg.HandlerOnly {
		return nil, errBenchHandlerOnly
	}
	dump, err := testRequestDump(req)
	if err != nil {
		return nil, err
	}
	r := &benchRun{
		app:      app,
		req:      req,
		dump:     dump,
		tlsState: testTLSState(req),
		head:     req.Method == MethodHead,
		ln:       fasthttputil.NewInmemoryListener(),
		accepted: make(chan struct{}),
	}
	r.ln.SetLocalAddr(testConnAddr)

	// prepare the server for the start, as Test does
	app.startupProcess()
	app.hookServer()

	go r.accept()
	return r, nil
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
			r.app.server.ServeConn(served) //nolint:errcheck // the client reads the outcome off the connection
		})
	}
}

// client returns a new client of the run, connected and ready to send. It is safe
// for concurrent use; stop closes every client it returned.
func (r *benchRun) client() (benchClient, error) {
	c := &connClient{run: r, br: bufio.NewReaderSize(nil, benchReadBufferSize)}
	c.resp.SkipBody = r.head
	c.resp.KeepBodyBuffer = true // every iteration reads into the same response
	if err := c.dial(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.clients = append(r.clients, c)
	r.mu.Unlock()
	return c, nil
}

// response returns the last response c read, as Test returns one.
func (r *benchRun) response(c benchClient) (*http.Response, error) {
	resp := c.last()
	if resp == nil {
		return nil, errBenchNoResponse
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
		r.ln.Close() //nolint:errcheck // only a second Close fails, and stop closes it once
		<-r.accepted
		r.serving.Wait()
	})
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
	if err != nil && reused {
		// The server may close a kept-alive connection between iterations;
		// a fresh connection tells that apart from a request it cannot answer.
		err = c.roundTrip()
	}
	if err != nil {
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
		return fmt.Errorf("benchmark: write request: %w", err)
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
