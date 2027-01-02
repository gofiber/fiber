package httpbridge

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func Test_copyResponseHeaders(t *testing.T) {
	t.Parallel()
	t.Run("packs keys and values without losing any", func(t *testing.T) {
		t.Parallel()
		var src fasthttp.ResponseHeader
		src.SetContentType("text/plain")
		src.Set("X-One", "1")
		src.Add("X-Multi", "a")
		src.Add("X-Multi", "b")
		src.SetCookie(&fasthttp.Cookie{})

		dst := make(http.Header)
		copyResponseHeaders(dst, &src, 2)

		require.Equal(t, []string{"text/plain"}, dst["Content-Type"])
		require.Equal(t, []string{"1"}, dst["X-One"])
		require.Equal(t, []string{"a", "b"}, dst["X-Multi"])
	})

	t.Run("keys are canonicalized over HTTP/2, whatever the header does", func(t *testing.T) {
		t.Parallel()
		var src fasthttp.ResponseHeader
		src.DisableNormalizing()
		src.Set("x-lower-case", "value")

		dst := make(http.Header)
		copyResponseHeaders(dst, &src, 2)

		require.Equal(t, "value", dst.Get("X-Lower-Case"))
	})

	t.Run("appends to values already present on the destination", func(t *testing.T) {
		t.Parallel()
		var src fasthttp.ResponseHeader
		src.Set("X-One", "from-fasthttp")

		dst := make(http.Header)
		dst.Add("X-One", "preexisting")
		copyResponseHeaders(dst, &src, 2)

		require.Equal(t, []string{"preexisting", "from-fasthttp"}, dst["X-One"])
	})

	t.Run("a field with one value replaces that in front, and the response sends the lines it has", func(t *testing.T) {
		t.Parallel()
		var src fasthttp.ResponseHeader
		src.SetNoDefaultContentType(true)
		src.Add("Strict-Transport-Security", "max-age=60")
		src.Add("Strict-Transport-Security", "max-age=0") // a browser takes the first (RFC 6797 Section 8.1)

		dst := http.Header{"Strict-Transport-Security": {"in front"}}
		copyResponseHeaders(dst, &src, 2)

		require.Equal(t, http.Header{"Strict-Transport-Security": {"max-age=60", "max-age=0"}}, dst)
	})

	t.Run("entries sharing a backing array stay independent", func(t *testing.T) {
		t.Parallel()
		var src fasthttp.ResponseHeader
		src.Set("X-One", "1")
		src.Set("X-Two", "2")
		src.Set("X-Three", "3")

		dst := make(http.Header)
		copyResponseHeaders(dst, &src, 2)

		// Growing one entry must not overwrite the neighboring entries even
		// though they were carved out of a single []string allocation.
		dst.Add("X-One", "extra")

		require.Equal(t, []string{"1", "extra"}, dst["X-One"])
		require.Equal(t, []string{"2"}, dst["X-Two"])
		require.Equal(t, []string{"3"}, dst["X-Three"])
	})

	t.Run("empty header set leaves the destination untouched", func(t *testing.T) {
		t.Parallel()
		var src fasthttp.ResponseHeader
		src.SetNoDefaultContentType(true)

		dst := make(http.Header)
		copyResponseHeaders(dst, &src, 2)

		require.Empty(t, dst)
	})

	t.Run("values do not alias the pooled scratch buffer", func(t *testing.T) {
		t.Parallel()
		var first fasthttp.ResponseHeader
		first.SetNoDefaultContentType(true)
		first.Set("X-Value", strings.Repeat("a", 64))

		dst := make(http.Header)
		copyResponseHeaders(dst, &first, 2)

		// A second copy reuses the pooled staging buffer; the strings handed
		// to the first destination must not change underneath it.
		var second fasthttp.ResponseHeader
		second.SetNoDefaultContentType(true)
		second.Set("X-Value", strings.Repeat("b", 64))
		copyResponseHeaders(make(http.Header), &second, 2)

		require.Equal(t, strings.Repeat("a", 64), dst.Get("X-Value"))
	})
}

// Test_copyResponseTrailers pins what the bridge hands net/http of the trailer fields of a response: each under
// http.TrailerPrefix with its values, none for a field that was announced and never set, no header field, and in
// strings of their own, since net/http writes them once the handler has returned and the response was reset.
func Test_copyResponseTrailers(t *testing.T) {
	t.Parallel()
	var src fasthttp.ResponseHeader
	require.NoError(t, src.SetTrailer("X-One, X-Two, X-Unset"))
	src.Add("X-One", "1a")
	src.Add("X-One", "1b")
	src.Set("X-Two", "2")
	src.Set("X-Header", "h")
	want := http.Header{http.TrailerPrefix + "X-One": {"1a", "1b"}, http.TrailerPrefix + "X-Two": {"2"}}

	dst := http.Header{}
	copyResponseTrailers(dst, &src)
	require.Equal(t, want, dst)

	// What the next response writes into the buffers of this one is not in what was handed on.
	src.Set("X-One", "zz")
	src.Set("X-Two", "9")
	src.Reset()
	require.Equal(t, want, dst, "the values handed on are those of the response's buffers")

	copyResponseTrailers(dst, &fasthttp.ResponseHeader{})
	require.Equal(t, want, dst, "a response without trailer fields changes nothing")
}
