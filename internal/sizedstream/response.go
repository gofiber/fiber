package sizedstream

import (
	"bufio"
	"errors"
	"math"

	"github.com/valyala/fasthttp"
)

// Transport is fasthttp's own transport, except for the memory a response body takes that is to be buffered: fasthttp
// reserves the length a server declares, of the body or of a chunk, while here a buffer past maxPresized grows with what
// arrives.
type Transport struct{}

// RoundTrip implements fasthttp.RoundTripper.
func (Transport) RoundTrip(hc *fasthttp.HostClient, req *fasthttp.Request, resp *fasthttp.Response) (bool, error) {
	if resp.StreamBody {
		return roundTripStreamed(hc, req, resp)
	}
	choose := streamAnnounced(resp)
	retry, err := fasthttp.DefaultTransport.RoundTrip(hc, req, resp)
	resp.StreamBody, resp.StreamBodyIf = false, choose
	if err != nil {
		return retry, err
	}
	return finish(resp, hc.MaxResponseBodySize)
}

// roundTripStreamed is RoundTrip for a caller that streams bodies: the ones its StreamBodyIf picks, or all.
func roundTripStreamed(hc *fasthttp.HostClient, req *fasthttp.Request, resp *fasthttp.Response) (bool, error) {
	choose := resp.StreamBodyIf
	if choose == nil {
		return fasthttp.DefaultTransport.RoundTrip(hc, req, resp)
	}
	picked := false
	resp.StreamBodyIf = func(header *fasthttp.ResponseHeader) bool {
		picked = choose(header)
		return picked || announces(header)
	}
	retry, err := fasthttp.DefaultTransport.RoundTrip(hc, req, resp)
	resp.StreamBodyIf = choose
	if err != nil || picked {
		return retry, err
	}
	return finish(resp, hc.MaxResponseBodySize)
}

// finish ends a round trip whose response is to be buffered, and reports as fasthttp does whether to try again.
func finish(resp *fasthttp.Response, limit int) (bool, error) {
	err := receiveResponse(resp, limit)
	return err != nil && !errors.Is(err, fasthttp.ErrBodyTooLarge), err
}

// ReadLimitBody is resp.ReadLimitBody for the response to req that is to be buffered, with the memory Transport takes.
//
// A 2xx to CONNECT ends at its header, whatever length that names: the connection is a tunnel from there on (RFC 9110
// Section 9.3.6). fasthttp's transport knows the method and stops there, but resp.ReadLimitBody does not and would wait
// for content for as long as the server keeps the tunnel open.
func ReadLimitBody(req *fasthttp.Request, resp *fasthttp.Response, br *bufio.Reader, limit int) error {
	connect := req.Header.IsConnect()
	choose := streamAnnounced(resp)
	if connect {
		resp.StreamBodyIf = opensTunnelOrAnnounces
	}
	err := resp.ReadLimitBody(br, limit)
	resp.StreamBody, resp.StreamBodyIf = false, choose
	if err != nil {
		return err
	}
	if connect && opensTunnel(resp.StatusCode()) {
		resp.CloseBodyStream() //nolint:errcheck // it reports nothing, and reads nothing
		return nil
	}
	return receiveResponse(resp, limit)
}

// opensTunnel reports whether a response of status to a CONNECT request makes the connection a tunnel.
func opensTunnel(status int) bool { return status >= 200 && status < 300 }

// opensTunnelOrAnnounces is announces for the response to a CONNECT request: fasthttp reads nothing of a body it streams.
func opensTunnelOrAnnounces(header *fasthttp.ResponseHeader) bool {
	return opensTunnel(header.StatusCode()) || announces(header)
}

// streamAnnounced has fasthttp stream the body of resp into it where it would reserve a large buffer, and returns the
// StreamBodyIf to put back.
func streamAnnounced(resp *fasthttp.Response) func(*fasthttp.ResponseHeader) bool {
	choose := resp.StreamBodyIf
	resp.StreamBody, resp.StreamBodyIf = true, announces
	return choose
}

// announces reports whether header declares a length that is not to be reserved, or leaves it to each chunk to declare
// one.
func announces(header *fasthttp.ResponseHeader) bool {
	size := header.ContentLength()
	return size > maxPresized || size == -1
}

// receiveResponse reads the body of resp into memory if it is a stream, within limit if that is positive, and closes the
// stream, which gives its connection back, or closes that too before the end of the body.
func receiveResponse(resp *fasthttp.Response, limit int) error {
	if !resp.IsBodyStream() {
		return nil
	}
	size := resp.Header.ContentLength()
	if limit > 0 && size > limit {
		resp.CloseBodyStream() //nolint:errcheck // it reports nothing
		return fasthttp.ErrBodyTooLarge
	}
	switch {
	case size >= 0:
		limit = size // where the stream ends
	case limit <= 0:
		limit = math.MaxInt
	}
	w := acquire(limit)
	defer buffers.Put(w)
	w.size = size
	err := w.fill(resp.BodyStream())
	resp.CloseBodyStream() //nolint:errcheck // it reports nothing
	if err == nil {
		w.b = resp.SwapBody(w.b)
	}
	return err
}
