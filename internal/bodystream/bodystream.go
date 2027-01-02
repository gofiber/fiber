// Package bodystream buffers a streamed request body within a size limit.
package bodystream

import (
	"errors"
	"io"
	"math"
	"mime/multipart"

	"github.com/gofiber/fiber/v3/internal/mediatype"
	"github.com/gofiber/fiber/v3/internal/sizedstream"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

type failedReader struct {
	err error
}

func (f failedReader) Read([]byte) (int, error) {
	return 0, f.err
}

// readKey is the user value under which Buffer keeps the first stream it read to its end.
type readKey struct{}

// CombineKeeps makes middleware/combine leave the stream on the request when it undoes the changes of a handler that
// refused it, since the upload stays read.
func (readKey) CombineKeeps() {}

// Buffer reads a streamed body into req, since fasthttp's Body and PostArgs drain one whatever its size and keep a
// read error as the body. Past limit (<= 0 is none) it fails with fasthttp.ErrBodyTooLarge; a failure is final.
func Buffer(req *fasthttp.Request, limit int) error {
	stream := req.BodyStream()
	if failed, ok := stream.(failedReader); ok {
		return failed.err
	}
	if stream == nil {
		return nil
	}
	if limit <= 0 {
		limit = math.MaxInt
	}

	// A declared length is read here too: the connection can fail before the stream ends there, and over limit
	// the handler may have drained the stream already.
	if err := sizedstream.ReadRequest(req, limit); err != nil {
		// Part of the body is gone, so a later read must not see the rest as the body.
		req.SetBodyStream(failedReader{err: err}, req.Header.ContentLength())
		return err
	}
	// For ReadStream. The first stream counts, because a handler may set another one after it has read the upload. An
	// io.Closer is left out, because fasthttp would close it once more with the user values. The streams of its server
	// are none.
	if _, closer := stream.(io.Closer); !closer && req.UserValue(readKey{}) == nil {
		req.SetUserValue(readKey{}, stream)
	}
	return nil
}

// Failed reports whether Buffer or MultipartForm has failed to read the body of req.
func Failed(req *fasthttp.Request) bool {
	_, failed := req.BodyStream().(failedReader)
	return failed
}

// ReadStream returns the first stream that Buffer has read to its end for req, or nil.
func ReadStream(req *fasthttp.Request) io.Reader {
	stream, ok := req.UserValue(readKey{}).(io.Reader)
	if !ok {
		return nil
	}
	return stream
}

// MultipartForm is req.MultipartFormWithLimit, except that a failed parse of a streamed body is final: fasthttp leaves
// the stream where the parse stopped, and the next read would take the rest of the body for a new form or the body. And
// limit holds for a compressed stream as it is sent too, of which fasthttp counts only what it decompresses to.
func MultipartForm(req *fasthttp.Request, limit int) (*multipart.Form, error) {
	if limit == math.MaxInt {
		limit = 0 // none: for a stream, fasthttp adds one to the limit
	}
	if limit > 0 {
		boundCompressed(req, limit)
	}
	form, err := req.MultipartFormWithLimit(limit)
	if err == nil || !req.IsBodyStream() || !readsMultipartStream(req, err) {
		return form, err
	}
	if failed, ok := req.BodyStream().(failedReader); ok {
		return nil, failed.err
	}
	req.SetBodyStream(failedReader{err: err}, req.Header.ContentLength())
	return nil, err
}

// boundCompressed puts a boundedReader in front of the stream of a form that fasthttp decompresses. A stream that is an
// io.Closer stays as it is: fasthttp would close it here, and a handler has set it, not the server.
func boundCompressed(req *fasthttp.Request, limit int) {
	stream := req.BodyStream()
	if _, closer := stream.(io.Closer); stream == nil || closer || len(req.Header.MultipartFormBoundary()) == 0 ||
		!mediatype.IsGzip(utils.UnsafeString(req.Header.ContentEncoding())) {
		return
	}
	switch stream.(type) {
	case failedReader, *boundedReader:
		return
	}
	req.SetBodyStream(&boundedReader{r: stream, left: limit}, req.Header.ContentLength())
}

// boundedReader fails with fasthttp.ErrBodyTooLarge once r gives more than left bytes.
type boundedReader struct {
	r    io.Reader
	left int
}

func (b *boundedReader) Read(p []byte) (int, error) {
	if b.left < 0 {
		return 0, fasthttp.ErrBodyTooLarge
	}
	if len(p) > b.left {
		p = p[:b.left+1] // one more shows that the stream runs longer
	}
	n, err := b.r.Read(p)
	if b.left -= n; b.left < 0 {
		return n - 1, fasthttp.ErrBodyTooLarge
	}
	return n, err //nolint:wrapcheck // the stream's own error
}

// readsMultipartStream reports whether the parse that failed with err read from the stream. fasthttp refuses a body
// that is no multipart form, or has a Content-Encoding other than gzip, before reading any of it.
func readsMultipartStream(req *fasthttp.Request, err error) bool {
	if errors.Is(err, fasthttp.ErrNoMultipartForm) {
		return false
	}
	encoding := req.Header.ContentEncoding()
	return len(encoding) == 0 || mediatype.IsGzip(utils.UnsafeString(encoding))
}
