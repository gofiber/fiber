package proxy

import (
	"errors"
	"io"
	"mime/multipart"
	"net"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// defaultMaxResponseBodySize bounds the body the proxy takes from an
// upstream response, buffered or streamed, so one that streams without end
// does not take the memory; it is the bound the client package applies too.
const defaultMaxResponseBodySize = 100 << 20

// defaultRequestTimeout bounds a request the default client makes to an upstream,
// connect, write and read of the whole response included, so one that stalls does
// not hold the handler and its connection. It is the request's bound, which
// DoTimeout and DoDeadline set themselves, rather than the client's read and
// write timeouts: those cap the time a request may be given and, being set per
// attempt, had fasthttp re-send an idempotent request to a stalled upstream until
// its attempts ran out. 30 seconds, set in init and held atomically, as activePolicy and
// sharedClient are, for the test that shortens it: a handler of a test that ended before,
// one app.Test gave up on at its timeout, may still read the bound while the test sets it.
var defaultRequestTimeout atomic.Int64

// defaultClient takes at most defaultMaxResponseBodySize of a response, also one the
// caller set to stream, and gives each request defaultRequestTimeout, see
// doActionWithPolicy; set other bounds with WithClient, or on one request with
// DoTimeout or DoDeadline.
var defaultClient = &fasthttp.Client{
	NoDefaultUserAgentHeader: true,
	DisablePathNormalizing:   true,
	MaxConnsPerHost:          defaultMaxConnsPerHost,
	MaxResponseBodySize:      defaultMaxResponseBodySize,
	RetryIfErr:               retryConnectionErrors,
}

// sharedClient is the client used when none is passed per call.
var sharedClient atomic.Pointer[fasthttp.Client]

var (
	errNilProxyClientOverride = errors.New("proxy: nil client override passed to Do/Forward")
	errNilGlobalProxyClient   = errors.New("proxy: global client is nil, set a non-nil client with proxy.WithClient")
)

func init() {
	defaultRequestTimeout.Store(int64(30 * time.Second))
	ensureClientGuarded(defaultClient)
	sharedClient.Store(defaultClient)
}

// WithClient sets the global proxy client.
// This function should be called before Do and Forward — doing so installs
// the dial-time SSRF guard (via the client's ConfigureClient hook,
// composing with any hook it already carries) before the client dials any
// host, so requests dispatched through it re-validate the resolved IP at
// connect time, matching the default client's behavior.
func WithClient(cli *fasthttp.Client) {
	if cli == nil {
		panic("proxy: WithClient requires a non-nil *fasthttp.Client")
	}

	ensureClientGuarded(cli)
	sharedClient.Store(cli)
}

// lookupsFor returns the cache the up-front check may use for requests through cli. Only the shared
// client may: registered before its first request, as WithClient asks, it has its dials checked again
// where they connect. A per-call client may have dialed before the guard reached it, and one with a
// Transport dials by itself, so those get a fresh lookup.
func lookupsFor(cli *fasthttp.Client) *lookupCache {
	if cli.Transport == nil && cli == sharedClient.Load() {
		return upfrontLookups
	}
	return nil
}

// retryConnectionErrors sends the methods fasthttp retries by default again only after the connection failed, as a
// kept-alive one the upstream closed does. An error another connection would not change costs one, not five.
func retryConnectionErrors(req *fasthttp.Request, _ int, err error) (resetTimeout, retry bool) { //nolint:nonamedreturns // gocritic unnamedResult asks for names
	h := &req.Header
	if !h.IsGet() && !h.IsHead() && !h.IsPut() && !h.IsQuery() {
		return false, false
	}
	var netErr net.Error
	return false, errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &netErr)
}

// sendable reports whether fasthttp can write the request of c, which it finds out only with an upstream connection
// in hand.
func sendable(c fiber.Ctx) bool {
	req := c.Request()
	if len(req.Header.Host()) == 0 && len(req.URI().Host()) == 0 {
		return false
	}
	// A pre-parsed form is marshaled again, which mime/multipart refuses for a boundary RFC 2046 does not allow.
	b := req.Header.MultipartFormBoundary()
	return len(b) == 0 || (&multipart.Writer{}).SetBoundary(utils.UnsafeString(b)) == nil || !preParsedForm(c)
}

// preParsedForm reports whether the server read the body of c into a form before the handler ran: fasthttp does that
// for a body of declared length without a Content-Encoding, as read here, unless the application turned it off. net/http's
// server, which has read a request over HTTP/2 or behind FiberApp, does not.
func preParsedForm(c fiber.Ctx) bool {
	cfg := c.App().Config()
	h := &c.Request().Header
	return !cfg.DisablePreParseMultipartForm && !cfg.StreamRequestBody && h.ContentLength() > 0 &&
		len(h.ContentEncoding()) == 0 && !requesthold.Bridged(c.RequestCtx())
}

func selectClient(globalClient *fasthttp.Client, clients ...*fasthttp.Client) (*fasthttp.Client, error) {
	if len(clients) != 0 {
		if clients[0] == nil {
			return nil, errNilProxyClientOverride
		}

		return clients[0], nil
	}

	if globalClient == nil {
		return nil, errNilGlobalProxyClient
	}

	return globalClient, nil
}
