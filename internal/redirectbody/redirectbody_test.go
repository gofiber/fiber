package redirectbody

import (
	"bufio"
	"bytes"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// pooledRequest returns a pooled request that goes back to the pool when t ends.
func pooledRequest(t *testing.T) *fasthttp.Request {
	t.Helper()

	req := fasthttp.AcquireRequest()
	t.Cleanup(func() { fasthttp.ReleaseRequest(req) })
	return req
}

// Test_Drop_RemovesExpect covers the 100-continue expectation, which
// may not be generated without content (RFC 9110 Section 10.1.1). Left on the
// bodyless follow-up, a strict target answers 417 instead of serving it.
func Test_Drop_RemovesExpect(t *testing.T) {
	t.Parallel()
	req := pooledRequest(t)
	req.Header.SetMethod(fasthttp.MethodPost)
	req.Header.Set(fasthttp.HeaderExpect, "100-continue")
	req.Header.SetContentType("application/x-www-form-urlencoded")
	req.SetBodyString("a=1")

	require.True(t, Drop(req))

	require.Empty(t, req.Header.Peek(fasthttp.HeaderExpect))
	require.Empty(t, req.Body())
}

// Test_Drop_RemovesWhatDescribedTheContent covers the content-specific fields a request rewritten to a GET is to
// go without (RFC 9110 Section 15.4): they describe, date, locate or vouch for content that is no longer sent.
func Test_Drop_RemovesWhatDescribedTheContent(t *testing.T) {
	t.Parallel()
	req := pooledRequest(t)
	req.Header.SetMethod(fasthttp.MethodPost)
	req.SetBodyString("a=1")
	gone := map[string]string{
		fasthttp.HeaderContentType:     "application/x-www-form-urlencoded",
		fasthttp.HeaderContentEncoding: "identity",
		fasthttp.HeaderContentLanguage: "en",
		fasthttp.HeaderContentLocation: "/drafts/1",
		fasthttp.HeaderContentRange:    "bytes 0-2/3",
		fasthttp.HeaderLastModified:    "Thu, 02 Jan 2020 03:04:05 GMT",
		"Digest":                       "sha-256=4REjxQ4yrqUVicfSKYNO/cF9zNj5ANbzgDZt3/h3Qxo=",
		"Content-Digest":               "sha-256=:4REjxQ4yrqUVicfSKYNO/cF9zNj5ANbzgDZt3/h3Qxo=:",
		"Repr-Digest":                  "sha-256=:4REjxQ4yrqUVicfSKYNO/cF9zNj5ANbzgDZt3/h3Qxo=:",
		"Content-MD5":                  "Q2hlY2sgSW50ZWdyaXR5IQ==",
	}
	kept := map[string]string{
		fasthttp.HeaderAccept:          "application/json",
		fasthttp.HeaderAcceptLanguage:  "en",
		fasthttp.HeaderIfModifiedSince: "Thu, 02 Jan 2020 03:04:05 GMT",
		"X-Request-Id":                 "42",
	}
	for name, value := range gone {
		req.Header.Set(name, value)
	}
	for name, value := range kept {
		req.Header.Set(name, value)
	}

	require.True(t, Drop(req))

	for name := range gone {
		require.Empty(t, req.Header.Peek(name), name)
	}
	for name, value := range kept {
		require.Equal(t, value, string(req.Header.Peek(name)), name)
	}
}

// Test_Drop_RemovesEverySpelling covers a header that keeps field names as they were written
// (DisableNormalizing), where Del removes the spelling it is given alone: the fields Drop removes go
// whatever their case, Content-Md5 beside Content-MD5 included. A header that normalizes names files a
// field under one spelling, which Del finds.
func Test_Drop_RemovesEverySpelling(t *testing.T) {
	t.Parallel()
	for _, normalizing := range []bool{true, false} {
		t.Run("normalizing="+strconv.FormatBool(normalizing), func(t *testing.T) {
			t.Parallel()
			req := pooledRequest(t)
			if !normalizing {
				req.Header.DisableNormalizing()
			}
			req.Header.SetMethod(fasthttp.MethodPost)
			req.SetBodyString("a=1")
			for _, name := range []string{
				"content-type", "content-encoding", "CONTENT-LANGUAGE", "content-location", "content-range",
				"last-modified", "expect", "digest", "content-digest", "repr-digest", "Content-Md5", "content-md5",
				"Content-MD5", "x-kept",
			} {
				req.Header.Set(name, "1")
			}

			require.True(t, Drop(req))

			var left []string
			for name := range req.Header.All() {
				left = append(left, strings.ToLower(string(name)))
			}
			require.Equal(t, []string{"x-kept"}, left)
		})
	}
}

// Test_Drop_ClearsTheParsedForm pins why the PostArgs reset is there:
// Request.Write falls back to the parsed form when the body is empty, so a
// caller that had read PostArgs would otherwise have sent the dropped body on
// the redirected GET.
func Test_Drop_ClearsTheParsedForm(t *testing.T) {
	t.Parallel()
	req := pooledRequest(t)
	req.SetRequestURI("http://example.com/y")
	req.Header.SetMethod(fasthttp.MethodPost)
	req.Header.SetContentType("application/x-www-form-urlencoded")
	req.SetBodyString("a=1")
	require.Equal(t, "a=1", req.PostArgs().String(), "the caller reads the form first")

	req.Header.SetMethod(fasthttp.MethodGet)
	require.True(t, Drop(req))

	var buf bytes.Buffer
	w := bufio.NewWriter(&buf)
	require.NoError(t, req.Write(w))
	require.NoError(t, w.Flush())
	require.NotContains(t, buf.String(), "a=1", "the dropped form must not come back as the body")
}

// Test_Drop_ReusedRequestSendsTheNewBody covers the request a caller
// gets back and then reuses without resetting it.
//
// fasthttp clears its parsed-form flag beside the values here, which this cannot
// reach: the field is unexported and only Request.Reset clears it, which would
// take the URI and headers the redirect loop is still using. What survives that
// gap has to be the part that matters — the body actually sent, and the earlier
// form not reappearing in it or in a later read. An untouched fasthttp request
// is no better here: SetBody does not invalidate the parsed form either, so it
// answers a reused PostArgs with the previous body's values.
func Test_Drop_ReusedRequestSendsTheNewBody(t *testing.T) {
	t.Parallel()
	req := pooledRequest(t)
	req.SetRequestURI("http://example.com/y")
	req.Header.SetMethod(fasthttp.MethodPost)
	req.Header.SetContentType("application/x-www-form-urlencoded")
	req.SetBodyString("a=1")
	require.Equal(t, "a=1", req.PostArgs().String(), "the caller reads the form first")

	require.True(t, Drop(req))

	// The caller reuses the request for a second POST.
	req.Header.SetMethod(fasthttp.MethodPost)
	req.Header.SetContentType("application/x-www-form-urlencoded")
	req.SetBodyString("b=2")

	require.NotContains(t, req.PostArgs().String(), "a=1",
		"a reused request must not report the previous body's form values")

	var buf bytes.Buffer
	w := bufio.NewWriter(&buf)
	require.NoError(t, req.Write(w))
	require.NoError(t, w.Flush())
	require.Contains(t, buf.String(), "b=2", "the reused request sends the body it was given")
	require.NotContains(t, buf.String(), "a=1")
}
