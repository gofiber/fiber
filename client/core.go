// Core pipeline scaffolds request execution for Fiber's HTTP client, including
// hook invocation, retry orchestration, and timeout management around fasthttp
// transports.
package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/addon/retry"
)

const boundary = "FiberFormBoundary"

// RequestHook is a function invoked before the request is sent.
// It receives a Client and a Request. Mutate the Request, not the shared Client
// config: the Client is read concurrently by in-flight requests (see the Client
// type's concurrency contract), so per-request changes belong on the Request.
type RequestHook func(*Client, *Request) error

// ResponseHook is a function invoked after a response is received.
// It receives a Client, Response, and Request. Mutate the Response or act on it;
// do not mutate the shared Client config, which is read concurrently by other
// in-flight requests (see the Client type's concurrency contract).
type ResponseHook func(*Client, *Response, *Request) error

// RetryConfig is an alias for the `retry.Config` type from the `addon/retry` package.
type RetryConfig = retry.Config

// core stores middleware and plugin definitions and defines the request execution process.
type core struct {
	client *Client
	req    *Request
	ctx    context.Context //nolint:containedctx // Context is needed here.
	// cancel is the watch the transport ends the exchange through, carried on the
	// request while cancelable: the caller's own context can end before its
	// deadline, which is all a deadline reaches fasthttp as (applyDeadline).
	cancel     cancelContext
	cancelable bool
}

// getRetryConfig returns a copy of the client's retry configuration.
func (c *core) getRetryConfig() *RetryConfig {
	return c.client.RetryConfig()
}

// execFunc is the core logic to send the request and receive the response.
// It leverages the fasthttp client, optionally with retries or redirects.
func (c *core) execFunc() (*Response, error) {
	if _, closed := c.req.RawRequest.BodyStream().(closedBody); closed {
		return nil, http.ErrBodyReadAfterClose
	}

	// do not close, these will be returned to the pool
	errChan := acquireErrChan()
	respChan := acquireResponseChan()

	cfg := c.getRetryConfig()

	// Copy the request before the goroutine starts: a caller whose context is
	// already done gets ErrTimeoutOrCancel at once and may release its request.
	reqv := fasthttp.AcquireRequest()
	c.req.RawRequest.CopyTo(reqv)
	// A body stream is the caller's own reader: a call that can return before the transport is done only lends
	// it, and so does one with a closer that RawRequest, which holds it as well, must not close again.
	var lent *lentBody
	if bodyStream := c.req.RawRequest.BodyStream(); bodyStream != nil {
		size := c.req.RawRequest.Header.ContentLength()
		closesOnce := mustCloseOnce(bodyStream)
		// A PipelineClient behind a balancer goes on writing after the balancer's own timeout.
		if closesOnce || c.ctx.Done() != nil || c.client.LBClient() != nil {
			lent = &lentBody{r: bodyStream, ctx: c.ctx}
			if closesOnce {
				lent.owner = c.req.RawRequest
			}
			defer lent.Close() //nolint:errcheck // the call reports its own error
			bodyStream = lent.reader(size)
		}
		reqv.SetBodyStream(bodyStream, size)
	}
	// Read what the goroutine needs now; only its own copy is safe to touch later.
	method := string(reqv.Header.Method())
	var redirects *redirectOptions // nil: the request follows no redirects
	if c.req.maxRedirects > 0 && (method == fiber.MethodGet || method == fiber.MethodHead || method == fiber.MethodQuery) {
		opts := c.client.redirectOptionsFor(c.req.maxRedirects, c.req.redirectSensitiveHeaders)
		// The jar that gave the request its cookies reads those its redirects set, as it reads the last
		// response's, while the call is waited for.
		opts.jar, opts.call, opts.caller = c.client.jar(), &c.cancel, c
		redirects = &opts
	}

	go func() {
		// retain both channels until they are drained
		defer releaseErrChan(errChan)
		defer releaseResponseChan(respChan)

		defer fasthttp.ReleaseRequest(reqv)

		respv := fasthttp.AcquireResponse()
		respv.StreamBodyIf = c.client.streamBodyIf()
		// A response without a Content-Type field reports none: fasthttp would make up
		// "text/plain; charset=utf-8" for it. Do keeps the setting across its reset.
		respv.Header.SetNoDefaultContentType(true)
		defer func() {
			if respv != nil {
				respv.ReleaseBody(maxPooledBody)
				fasthttp.ReleaseResponse(respv)
			}
		}()

		var resp *Response
		defer func() {
			if r := recover(); r != nil {
				if resp != nil {
					ReleaseResponse(resp)
				}
				errChan <- fmt.Errorf("client panic: %v", r)
			}
		}()

		// Deadline and error handling stay outside the transport call: a frame live
		// across it makes every retried redirect request grow its stack.
		var err error
		switch {
		case cfg != nil:
			// A failed chain rewrites reqv, so each attempt restarts from a copy; a body stream cannot be copied.
			var sent *fasthttp.Request
			if redirects != nil && !reqv.IsBodyStream() {
				sent = fasthttp.AcquireRequest()
				reqv.CopyTo(sent)
				defer fasthttp.ReleaseRequest(sent)
			}
			streamed := reqv.IsBodyStream()
			// Every attempt sends reqv, and a PipelineClient takes the body of a request that does not keep it.
			reqv.KeepBodyBuffer = true
			// Retry stops early only on nil, so an attempt nobody waits for any more ends it that way.
			var attemptErr error
			err = retry.NewExponentialBackoff(*cfg).Retry(func() error {
				if attemptErr = c.applyDeadline(reqv, redirects); attemptErr == nil {
					if redirects == nil {
						attemptErr = c.client.Do(reqv, respv)
					} else {
						attemptErr = c.client.transport.DoRedirects(reqv, respv, redirects)
						if attemptErr != nil && sent != nil {
							sent.CopyTo(reqv)
						}
					}
					attemptErr = c.callErr(attemptErr)
				}
				if errors.Is(attemptErr, ErrTimeoutOrCancel) {
					return nil
				}
				// The attempt read the body stream, and the request still announces that body: sent
				// again it would go out without content, so the failure of this attempt is the answer.
				if streamed && bodyStreamSpent(reqv) {
					return nil
				}
				return attemptErr
			})
			if err == nil {
				err = attemptErr
			}
		default:
			if err = c.applyDeadline(reqv, redirects); err == nil {
				if redirects != nil {
					err = c.client.transport.DoRedirects(reqv, respv, redirects)
				} else {
					err = c.client.Do(reqv, respv)
				}
				err = c.callErr(err)
			}
		}

		if err != nil {
			errChan <- err
			return
		}

		resp = AcquireResponse()
		resp.setClient(c.client)
		// reqv carries the URI of the hop that produced this response, which after a
		// redirect is not c.req's. Record it before reqv is pooled so the response
		// hooks can attribute cookies to its real origin — and only where a jar
		// will read it, since the copy is otherwise pure cost on every request.
		if c.client != nil && c.client.cookieJar != nil {
			resp.setRespondedURI(reqv.URI())
			resp.jarSitsOut = redirects != nil && redirects.jarSitsOut(reqv.URI())
		}

		// Swap the fasthttp response with the Fiber response's RawResponse field.
		// This is required, as (*fasthttp.Response).CopyTo() explicitly does not
		// copy body streams.
		//
		// See: https://github.com/valyala/fasthttp/blob/v1.69.0/http.go#L909-L923
		//
		// The defer statement above ensures that the original RawResponse
		// (now stored in respv) will be properly released.
		resp.RawResponse, respv = respv, resp.RawResponse
		respChan <- resp
	}()

	select {
	case err := <-errChan:
		return nil, err
	case resp := <-respChan:
		return resp, nil
	case <-c.ctx.Done():
		// The exchange in flight ends with the call: its connection is closed.
		c.cancel.end()
		go func() { // drain the channels and release the response
			select {
			case resp := <-respChan:
				ReleaseResponse(resp)
			case <-errChan:
			}
		}()
		return nil, ErrTimeoutOrCancel
	}
}

// bodyStreamSpent reports whether req, whose body was set as a stream, can no longer be sent as the
// request it was: the transport read the stream as it wrote the request, and fasthttp drops a stream
// it has written. A stream no attempt got to write is still there, and a request that a 301, 302 or 303
// has turned into one without a body announces none; either is sent again.
func bodyStreamSpent(req *fasthttp.Request) bool {
	return !req.IsBodyStream() && req.Header.ContentLength() != 0
}

// lentBody stops the transport goroutine, which can outlive its call, from reading the
// caller's body after the call returned (a relayed c.BodyStream() is back in the server's pool by then).
type lentBody struct {
	r     io.Reader
	ctx   context.Context   //nolint:containedctx // the context of the call
	owner *fasthttp.Request // set when r must be closed once: the request that holds it, too
	err   error
	mu    sync.Mutex // held while the reader is in use
	once  sync.Once
	ended atomic.Bool // set before Close waits for mu, so no further Read gets ahead of it
}

// reader keeps what fasthttp reads off two concrete types: the length of an unsized
// *io.LimitedReader and the size bound of a sized *os.File.
func (b *lentBody) reader(size int) io.Reader {
	switch r := b.r.(type) {
	case *io.LimitedReader:
		return &io.LimitedReader{R: b, N: r.N}
	case *os.File:
		if size >= 0 {
			return sizedBody{Reader: io.LimitReader(b, int64(size)), Closer: b}
		}
	}
	return b
}

func (b *lentBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.givenUp() {
		return 0, ErrTimeoutOrCancel
	}
	n, err := b.r.Read(p)
	// Asked again: the pipe of a SetBodyStreamWriter ends with io.EOF when it is closed, which would complete the body.
	if b.givenUp() {
		return 0, ErrTimeoutOrCancel
	}
	return n, err //nolint:wrapcheck // the caller's reader, passed through
}

func (b *lentBody) givenUp() bool {
	return b.ended.Load() || b.ctx.Err() != nil
}

// Close ends the loan, waits out a Read in progress and closes the reader once.
func (b *lentBody) Close() error {
	b.ended.Store(true)
	if closesDuringRead(b.r) {
		// Before taking mu: closing is what ends a Read blocked on a pipe, file or conn.
		b.closeOnce()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closeOnce()
	return b.err
}

// closesDuringRead reports whether the reader is documented as safe to close while a Read is in progress.
func closesDuringRead(r io.Reader) bool {
	switch r.(type) {
	case *io.PipeReader, *os.File, net.Conn:
		return true
	}
	return false
}

// mustCloseOnce reports whether a second Close may do harm, as it does when Close hands a buffer back to a pool.
func mustCloseOnce(r io.Reader) bool {
	_, ok := r.(io.Closer)
	return ok && !closesDuringRead(r)
}

func (b *lentBody) closeOnce() {
	b.once.Do(func() {
		if b.owner != nil {
			// A request lets go of its stream only by closing it, so the owner does.
			size := b.owner.Header.ContentLength()
			b.err = b.owner.CloseBodyStream()
			if size != 0 {
				b.owner.SetBodyStream(closedBody{}, size)
			}
			return
		}
		if closer, ok := b.r.(io.Closer); ok {
			b.err = closer.Close()
		}
	})
}

// closedBody stands in for a stream that was closed with content still announced, so that it is not sent again as empty.
type closedBody struct{}

func (closedBody) Read([]byte) (int, error) {
	return 0, http.ErrBodyReadAfterClose
}

type sizedBody struct {
	io.Reader
	io.Closer
}

// applyDeadline gives an attempt what is left of the caller's deadline, which fasthttp
// turns into connection deadlines, so a call that timed out does not wait on the server.
// A cancellation has no such path, so the watch rides on the request for the transport
// to end the exchange through; per attempt, as a retried chain copies over req.
func (c *core) applyDeadline(req *fasthttp.Request, redirects *redirectOptions) error {
	if c.ctx.Err() != nil {
		return ErrTimeoutOrCancel
	}
	if c.cancelable {
		req.SetUserValue(cancelKey{}, &c.cancel)
	}
	deadline, ok := c.ctx.Deadline()
	if !ok {
		return nil
	}
	remaining := time.Until(deadline)
	if remaining <= 0 { // fasthttp reads a non-positive timeout as none
		return ErrTimeoutOrCancel
	}
	req.SetTimeout(remaining)
	if redirects != nil {
		redirects.deadline = deadline
	}
	return nil
}

// callErr reports a failure seen once nobody waits for the call as ErrTimeoutOrCancel:
// the transport may reach the deadline before the context does.
func (c *core) callErr(err error) error {
	if err == nil {
		return nil
	}
	if deadline, ok := c.ctx.Deadline(); c.ctx.Err() != nil || ok && time.Until(deadline) <= 0 {
		return ErrTimeoutOrCancel
	}
	return err
}

// preHooks runs all request hooks before sending the request.
func (c *core) preHooks() error {
	c.client.mu.RLock()
	userHooks := slices.Clone(c.client.userRequestHooks)
	finalHooks := slices.Clone(c.client.finalRequestHooks)
	c.client.mu.RUnlock()

	c.req.dropSentHeaders()
	for _, f := range userHooks {
		if err := f(c.client, c.req); err != nil {
			return err
		}
	}

	if err := c.runBuiltinRequestHooks(); err != nil {
		return err
	}

	for _, f := range finalHooks {
		if err := f(c.client, c.req); err != nil {
			return err
		}
	}

	return nil
}

// runBuiltinRequestHooks serializes the URL and headers under the client lock and the body after it:
// a marshaler or a multipart file reader may wait on its source while other requests need the lock.
func (c *core) runBuiltinRequestHooks() error {
	if err := c.runLockedRequestHooks(); err != nil {
		return err
	}

	return parserRequestBody(c.client, c.req)
}

// runLockedRequestHooks runs the built-in hooks that read client-level state, under the client lock.
func (c *core) runLockedRequestHooks() error {
	c.client.mu.Lock()
	defer c.client.mu.Unlock()

	for _, f := range c.client.builtinRequestHooks {
		if err := f(c.client, c.req); err != nil {
			return err
		}
	}

	return nil
}

// afterHooks runs all response hooks after receiving the response.
func (c *core) afterHooks(resp *Response) error {
	c.client.mu.Lock()
	userHooks := slices.Clone(c.client.userResponseHooks)
	for _, f := range c.client.builtinResponseHooks {
		if err := f(c.client, resp, c.req); err != nil {
			c.client.mu.Unlock()
			return err
		}
	}
	c.client.mu.Unlock()

	for _, f := range userHooks {
		if err := f(c.client, resp, c.req); err != nil {
			return err
		}
	}

	return nil
}

// timeout applies the configured timeout to the request, if any.
func (c *core) timeout() context.CancelFunc {
	var cancel context.CancelFunc

	if c.req.timeout > 0 {
		c.ctx, cancel = context.WithTimeout(c.ctx, c.req.timeout)
	} else {
		c.client.mu.RLock()
		timeout := c.client.timeout
		c.client.mu.RUnlock()
		if timeout > 0 {
			c.ctx, cancel = context.WithTimeout(c.ctx, timeout)
		}
	}

	return cancel
}

// execute runs all hooks, applies timeouts, sends the request, and runs response hooks.
func (c *core) execute(ctx context.Context, client *Client, req *Request) (*Response, error) {
	// Store references locally.
	c.ctx = ctx
	c.client = client
	c.req = req
	// Moved to this call before any hook runs: a hook that sends the request again must not release it.
	owned := req.clientOwned
	req.clientOwned = false
	// Decided before timeout() derives a deadline from it: only the caller's own
	// context can end before its deadline would.
	c.cancelable = ctx.Done() != nil

	// Execute pre request hooks (user-defined and built-in).
	if err := c.preHooks(); err != nil {
		// Nothing has been dispatched yet, so a request the client created for
		// this call goes back to the pool: no response will carry it there.
		if owned {
			ReleaseRequest(req)
		}
		return nil, err
	}

	// Apply timeout if specified.
	cancel := c.timeout()
	if cancel != nil {
		defer cancel()
	}

	// Perform the actual HTTP request.
	resp, err := c.execFunc()
	if err != nil {
		// Nothing carries the request back to the pool: no response reaches the
		// caller. A streamed body is the exception — the transport goroutine was
		// handed that reader and closes it when it releases its copy, possibly after this returns.
		if owned && !req.RawRequest.IsBodyStream() {
			ReleaseRequest(req)
		}
		return nil, err
	}

	// Execute after response hooks (built-in and then user-defined).
	if err := c.afterHooks(resp); err != nil {
		// No response reaches the caller, so only what the client created is released.
		ReleaseResponse(resp)
		if owned {
			ReleaseRequest(req)
		}
		return nil, err
	}

	// Only once every hook has run: until then no one but this call releases the request.
	resp.setRequest(req, owned)
	return resp, nil
}

var responseChanPool = &sync.Pool{
	New: func() any {
		return make(chan *Response)
	},
}

// acquireResponseChan returns an empty, non-closed *Response channel from the pool.
// The returned channel may be returned to the pool with releaseResponseChan
func acquireResponseChan() chan *Response {
	ch, ok := responseChanPool.Get().(chan *Response)
	if !ok {
		panic(errResponseChanTypeAssertion)
	}
	return ch
}

// releaseResponseChan returns the *Response channel to the pool.
// It's the caller's responsibility to ensure that:
// - the channel is not closed
// - the channel is drained before returning it
// - the channel is not reused after returning it
func releaseResponseChan(ch chan *Response) {
	responseChanPool.Put(ch)
}

var errChanPool = &sync.Pool{
	New: func() any {
		return make(chan error)
	},
}

// acquireErrChan returns an empty, non-closed error channel from the pool.
// The returned channel may be returned to the pool with releaseErrChan
func acquireErrChan() chan error {
	ch, ok := errChanPool.Get().(chan error)
	if !ok {
		panic(errChanErrorTypeAssertion)
	}
	return ch
}

// releaseErrChan returns the error channel to the pool.
// It's caller's responsibility to ensure that:
// - the channel is not closed
// - the channel is drained before returning it
// - the channel is not reused after returning it
func releaseErrChan(ch chan error) {
	errChanPool.Put(ch)
}

// newCore returns a new core object.
func newCore() *core {
	return &core{}
}

var (
	ErrTimeoutOrCancel      = errors.New("timeout or cancel")
	ErrURLFormat            = errors.New("the URL is incorrect")
	ErrPathParamInHost      = errors.New("the path parameter value is not valid in a host")
	ErrPathParamInPath      = errors.New("the path parameter value is not a single path segment")
	ErrNotSupportSchema     = errors.New("protocol not supported; only http or https are allowed")
	ErrBoundaryInContent    = errors.New("a line of a form field or file starts with the multipart boundary")
	ErrFileNoName           = errors.New("the file should have a name")
	ErrBodyType             = errors.New("the body type should be []byte")
	ErrNotSupportSaveMethod = errors.New("only file paths and io.Writer are supported")
	ErrBodyTypeNotSupported = errors.New("the body type is not supported")
)
