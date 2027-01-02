package client

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/bytebufferpool"
	"github.com/valyala/fasthttp"
)

// Response represents the result of a request. It provides access to the response data.
type Response struct {
	// saveErr holds the error that ended the last copy of the body stream, and saveSrc that stream.
	saveErr *atomic.Pointer[error]
	saveSrc io.Reader
	client  *Client
	request *Request

	RawResponse *fasthttp.Response
	cookie      []*fasthttp.Cookie

	// respondedHost and respondedPath record where the response was actually served
	// from, which cookie storage must follow or a redirect target plants cookies
	// for an origin it does not control. Byte slices: a URI would cost ~296 bytes.
	respondedHost []byte
	respondedPath []byte
	// respondedSecure records that it was served over https, which a Secure cookie needs.
	respondedSecure bool
	// jarSitsOut keeps the cookies of this response out of the jar, see redirectOptions.jarSitsOut.
	jarSitsOut   bool
	requestOwned bool
}

// setClient sets the client instance in the response. The client object is used by core functionalities.
func (r *Response) setClient(c *Client) {
	r.client = c
}

// setRequest sets the request object in the response and whether Response.Close releases it.
// The call that sent the request decides that, as the pooled object may belong to another call by then.
func (r *Response) setRequest(req *Request, owned bool) {
	r.request = req
	r.requestOwned = owned
}

// setRespondedURI records where the response was served from, copying into the
// pooled Response's own buffers so the values stay valid after the caller
// releases its request.
func (r *Response) setRespondedURI(uri *fasthttp.URI) {
	if uri == nil {
		return
	}
	r.respondedHost = append(r.respondedHost[:0], uri.Host()...)
	r.respondedPath = append(r.respondedPath[:0], uri.Path()...)
	r.respondedSecure = bytes.Equal(uri.Scheme(), httpsScheme)
}

// maxOriginBuf bounds the recorded-origin buffers kept on a pooled Response. A
// redirect target chooses the path these hold, so a run of long ones would
// otherwise leave every pooled Response holding a buffer sized to the longest
// it ever saw.
const maxOriginBuf = 4 * 1024

// maxPooledBody bounds the body buffer a released response leaves to fasthttp's pool. The remote server chooses its size
// with the length it declares, and a server in the process keeps what it draws from that pool for a whole connection.
const maxPooledBody = 4 * 1024 * 1024

// resetOriginBuf empties b for reuse, dropping it outright when it grew past
// what is worth carrying between requests.
func resetOriginBuf(b []byte) []byte {
	if cap(b) > maxOriginBuf {
		return nil
	}
	return b[:0]
}

// respondedOrigin returns the host and path the response was served from and
// whether that was over https, falling back to fallback when they were not
// recorded — a Response assembled outside the normal execution path.
func (r *Response) respondedOrigin(fallback *fasthttp.URI) (host, path []byte, secure bool) { //nolint:nonamedreturns // names document the three results
	if len(r.respondedHost) == 0 {
		return fallback.Host(), fallback.Path(), bytes.Equal(fallback.Scheme(), httpsScheme)
	}
	return r.respondedHost, r.respondedPath, r.respondedSecure
}

// Status returns the HTTP status message of the executed request.
func (r *Response) Status() string {
	return string(r.RawResponse.Header.StatusMessage())
}

// StatusCode returns the HTTP status code of the executed request.
func (r *Response) StatusCode() int {
	return r.RawResponse.StatusCode()
}

// Protocol returns the HTTP protocol used for the request.
func (r *Response) Protocol() string {
	return string(r.RawResponse.Header.Protocol())
}

// Header returns the value of the specified response header field.
//
// Only the header section is read: a trailer field is no header (RFC 9110 Section 6.5.1)
// and is left to RawResponse.Header.PeekTrailer.
func (r *Response) Header(key string) string {
	h := &r.RawResponse.Header
	// Peek joins every Set-Cookie line into one value, so that field is read line by line.
	if !fieldname.HasTrailers(h) && !utils.EqualFold(key, fasthttp.HeaderSetCookie) {
		return string(h.Peek(key))
	}
	if lines := r.headerLines(key); len(lines) > 0 {
		return string(lines[0])
	}
	return ""
}

// headerLines reads name's lines off the header section alone, comparing names as PeekAll does:
// exactly when the header keeps them as received, regardless of case when it normalizes them.
func (r *Response) headerLines(name string) [][]byte {
	h := &r.RawResponse.Header
	exact := h.NormalizingDisabled()
	var lines [][]byte
	for k, v := range h.All() {
		if exact && string(k) == name || !exact && utils.EqualFold(utils.UnsafeString(k), name) {
			lines = append(lines, v)
		}
	}
	return lines
}

// Headers returns all headers in the response using an iterator.
// Use maps.Collect() to gather them into a map if needed.
// Like Header, it leaves out the fields of the trailer section.
//
// The returned values are valid only until the response object is released.
// Do not store references to returned values; make copies instead.
func (r *Response) Headers() iter.Seq2[string, []string] {
	return func(yield func(string, []string) bool) {
		h := &r.RawResponse.Header
		trailers := fieldname.HasTrailers(h)
		peekKeys := h.PeekKeys()

		// PeekAll reuses the slice PeekKeys returns, so copy the keys out first.
		// PeekKeys lists a key once per header line; keep the first occurrence only.
		keys := make([]string, 0, len(peekKeys))
		for _, key := range peekKeys {
			if k := utils.UnsafeString(key); !slices.Contains(keys, k) {
				keys = append(keys, k)
			}
		}

		// Read before the first yield: draining BodyStream in between can bring in a trailer
		// section, whose fields PeekAll appends under the same name.
		vals := make([]string, 0, len(peekKeys))
		ends := make([]int, len(keys))
		for i, key := range keys {
			var lines [][]byte
			if trailers {
				lines = r.headerLines(key)
			} else {
				lines = h.PeekAll(key)
			}
			for _, v := range lines {
				vals = append(vals, utils.UnsafeString(v))
			}
			ends[i] = len(vals)
		}

		start := 0
		for i, key := range keys {
			// Capped, so appending to one key's values cannot overwrite the next key's.
			if !yield(key, vals[start:ends[i]:ends[i]]) {
				return
			}
			start = ends[i]
		}
	}
}

// Cookies returns all cookies set by the response.
//
// The returned values are valid only until the response object is released,
// which sets the slice elements to nil. Do not store references to returned
// values; make copies instead.
func (r *Response) Cookies() []*fasthttp.Cookie {
	return r.cookie
}

// Body returns the HTTP response body as a byte slice. It returns nil if a streamed
// body could not be read to its end; JSON, XML, CBOR and Save return the error.
func (r *Response) Body() []byte {
	body, err := r.readBody()
	if err != nil {
		return nil
	}
	return body
}

// readBody returns the response body and the error that ended a streamed one early,
// whose text fasthttp would return as the body.
func (r *Response) readBody() ([]byte, error) {
	if !r.IsStreaming() {
		return r.RawResponse.Body(), nil
	}
	if failed, ok := r.streamOrFailure().(failedBody); ok {
		return nil, fmt.Errorf("failed to read response body: %w", failed.err)
	}

	var buf bytes.Buffer
	if err := r.copyBody(&buf); err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}
	r.RawResponse.SetBodyRaw(buf.Bytes())
	return buf.Bytes(), nil
}

// failedBody stands in for a body stream that failed and returns its error again.
type failedBody struct {
	err error
}

func (f failedBody) Read([]byte) (int, error) {
	return 0, f.err
}

// BodyStream returns the response body as a stream reader.
// Note: When using BodyStream(), the response body is not copied to memory,
// so calling Body() afterwards may return an empty slice.
func (r *Response) BodyStream() io.Reader {
	if stream := r.streamOrFailure(); stream != nil {
		return stream
	}
	// If streaming is not enabled, return a bytes.Reader from the regular body
	return bytes.NewReader(r.RawResponse.Body())
}

// streamOrFailure returns the body stream, or its failedBody if a copy of it has failed. A body set since is read.
func (r *Response) streamOrFailure() io.Reader {
	stream := r.RawResponse.BodyStream()
	if stream != nil && r.saveErr != nil {
		if err := r.saveErr.Load(); err != nil && sameReader(r.saveSrc, stream) {
			return failedBody{err: *err}
		}
	}
	return stream
}

// sameReader takes readers that cannot be compared, which would panic, for the same.
func sameReader(a, b io.Reader) bool {
	return !reflect.ValueOf(a).Comparable() || a == b
}

// IsStreaming returns true if the response body is being streamed.
func (r *Response) IsStreaming() bool {
	return r.RawResponse.BodyStream() != nil
}

// String returns the response body as a trimmed string.
func (r *Response) String() string {
	return utils.TrimSpace(string(r.Body()))
}

// JSON unmarshal the response body into the given any using JSON.
func (r *Response) JSON(v any) error {
	if r.client == nil {
		return ErrClientNil
	}

	body, err := r.readBody()
	if err != nil {
		return err
	}
	return r.client.jsonUnmarshal(body, v)
}

// CBOR unmarshal the response body into the given any using CBOR.
func (r *Response) CBOR(v any) error {
	if r.client == nil {
		return ErrClientNil
	}

	body, err := r.readBody()
	if err != nil {
		return err
	}
	return r.client.cborUnmarshal(body, v)
}

// XML unmarshal the response body into the given any using XML.
func (r *Response) XML(v any) error {
	if r.client == nil {
		return ErrClientNil
	}

	body, err := r.readBody()
	if err != nil {
		return err
	}
	return r.client.xmlUnmarshal(body, v)
}

// Save writes the response body to a file or io.Writer.
// If a string path is provided, it creates directories if needed, then writes to a file.
// If an io.Writer is provided, it writes directly to it.
// When streaming is enabled, the body is read directly from the stream.
func (r *Response) Save(v any) error {
	// Check before os.Create so a retry cannot truncate the destination.
	if failed, ok := r.streamOrFailure().(failedBody); ok {
		return fmt.Errorf("failed to read response body: %w", failed.err)
	}
	switch p := v.(type) {
	case string:
		file := filepath.Clean(p)
		dir := filepath.Dir(file)

		// Create directory if it doesn't exist
		if _, err := os.Stat(dir); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("failed to check directory: %w", err)
			}

			if err = os.MkdirAll(dir, 0o750); err != nil {
				return fmt.Errorf("failed to create directory: %w", err)
			}
		}

		// Create and write to file
		outFile, err := os.Create(file)
		if err != nil {
			return fmt.Errorf("failed to create file: %w", err)
		}
		defer func() { _ = outFile.Close() }() //nolint:errcheck // not needed

		if err = r.copyBody(outFile); err != nil {
			return fmt.Errorf("failed to write response body to file: %w", err)
		}

		return nil

	case io.Writer:
		if err := r.copyBody(p); err != nil {
			return fmt.Errorf("failed to write response body to writer: %w", err)
		}
		// Close the writer if it implements io.WriteCloser
		if pc, ok := p.(io.WriteCloser); ok {
			if err := pc.Close(); err != nil {
				return fmt.Errorf("failed to close response body writer: %w", err)
			}
		}

		return nil

	default:
		return ErrNotSupportSaveMethod
	}
}

// copyBody remembers a failed stream copy because even a writer error can
// leave the stream positioned partway through the body.
func (r *Response) copyBody(dst io.Writer) error {
	src := r.BodyStream()
	// A writer can close the response and return it to the pool during the
	// copy. Keep the error with this stream, never touching r after copying.
	var saveErr *atomic.Pointer[error]
	if r.IsStreaming() {
		saveErr = new(atomic.Pointer[error])
		r.saveErr, r.saveSrc = saveErr, src
	}
	// CopyBuffer ignores the buffer when either side can copy directly.
	_, writesTo := src.(io.WriterTo)
	_, readsFrom := dst.(io.ReaderFrom)
	var buf []byte
	if !writesTo && !readsFrom {
		const size = 32 * 1024 // Match the default buffer size of io.Copy.
		b := bytebufferpool.Get()
		defer bytebufferpool.Put(b)
		b.B = slices.Grow(b.B, size)[:size]
		buf = b.B
	}
	_, err := io.CopyBuffer(dst, src, buf)
	if err != nil && saveErr != nil {
		copyErr := err
		saveErr.Store(&copyErr)
		if closer, ok := src.(fasthttp.ReadCloserWithError); ok {
			closer.CloseWithError(err) //nolint:errcheck // Preserve the original copy failure.
		}
	}
	return err //nolint:wrapcheck // Save wraps the error with the destination type.
}

// Reset clears the Response object, making it ready for reuse.
func (r *Response) Reset() {
	r.client = nil
	r.request = nil
	r.requestOwned = false
	r.respondedHost = resetOriginBuf(r.respondedHost)
	r.respondedPath = resetOriginBuf(r.respondedPath)
	r.respondedSecure = false
	r.jarSitsOut = false

	cookies := r.cookie
	r.cookie = r.cookie[:0]
	for i, c := range cookies {
		cookies[i] = nil
		fasthttp.ReleaseCookie(c)
	}

	r.RawResponse.ReleaseBody(maxPooledBody)
	r.RawResponse.Reset()
	// After the stream is closed, which ends a copy in progress.
	r.saveErr, r.saveSrc = nil, nil
}

// Close releases the Response back to its pool, along with the Request when a
// client helper created it. A Request from AcquireRequest stays the caller's.
// After calling Close, do not use these objects.
func (r *Response) Close() {
	if r.request != nil {
		tmp := r.request
		r.request = nil
		if r.requestOwned {
			ReleaseRequest(tmp)
		}
		r.requestOwned = false
	}
	ReleaseResponse(r)
}

var responsePool = &sync.Pool{
	New: func() any {
		return &Response{
			cookie:      []*fasthttp.Cookie{},
			RawResponse: fasthttp.AcquireResponse(),
		}
	},
}

// AcquireResponse returns a new (pooled) Response object.
// When done, release it with ReleaseResponse to reduce GC load.
func AcquireResponse() *Response {
	resp, ok := responsePool.Get().(*Response)
	if !ok {
		panic("unexpected type from responsePool.Get()")
	}
	return resp
}

// ReleaseResponse returns the Response object to the pool.
// Do not use the released Response afterward to avoid data races.
func ReleaseResponse(resp *Response) {
	resp.Reset()
	responsePool.Put(resp)
}
