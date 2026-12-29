package sizedstream

import (
	"io"
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/apptest"
)

// Transport hands a caller the bodies it buffers and the ones it streams as fasthttp's transport does.
func Test_Transport(t *testing.T) {
	t.Parallel()
	const size = 3 << 20
	body := strings.Repeat("0123456789abcdef", size/16)
	declared := "HTTP/1.1 200 OK\r\nContent-Length: " + strconv.Itoa(size) + "\r\n\r\n" + body
	chunked := "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n" + strconv.FormatInt(size, 16) + "\r\n" + body + "\r\n0\r\n\r\n"
	only := func(streams bool) func(*fasthttp.ResponseHeader) bool {
		return func(*fasthttp.ResponseHeader) bool { return streams }
	}
	for _, tc := range []struct {
		wantErr  error
		choose   func(*fasthttp.ResponseHeader) bool
		name     string
		response string
		limit    int
		stream   bool // the caller streams, what choose picks if it is set
		streamed bool // the body arrives as a stream
	}{
		{name: "declared length", response: declared},
		{name: "chunked", response: chunked},
		{name: "declared length at the limit", response: declared, limit: size},
		{name: "chunked at the limit", response: chunked, limit: size},
		{name: "declared length over the limit", response: declared, limit: size - 1, wantErr: fasthttp.ErrBodyTooLarge},
		{name: "chunked over the limit", response: chunked, limit: size - 1, wantErr: fasthttp.ErrBodyTooLarge},
		{name: "cut short", response: declared[:len(declared)-1], wantErr: io.ErrUnexpectedEOF},
		{name: "streamed", response: declared, stream: true, streamed: true},
		{name: "picked to be streamed", response: declared, stream: true, choose: only(true), streamed: true},
		{name: "picked to be buffered", response: declared, stream: true, choose: only(false)},
		{name: "picked to be buffered, over the limit", response: declared, stream: true, choose: only(false), limit: size - 1, wantErr: fasthttp.ErrBodyTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conn := apptest.NewSlowConn(tc.response)
			hc := &fasthttp.HostClient{
				Addr: "example.com:80", Transport: Transport{}, MaxResponseBodySize: tc.limit,
				Dial: func(string) (net.Conn, error) { return conn, nil },
			}
			var req fasthttp.Request
			req.Header.SetMethod(fasthttp.MethodPost) // not sent again after an error
			req.SetRequestURI("http://example.com/")
			resp := &fasthttp.Response{StreamBody: tc.stream, StreamBodyIf: tc.choose}
			require.ErrorIs(t, hc.Do(&req, resp), tc.wantErr)
			require.LessOrEqual(t, conn.MaxRead(), 2*size)
			require.Equal(t, tc.stream, resp.StreamBody)
			require.Equal(t, tc.choose == nil, resp.StreamBodyIf == nil)
			if tc.wantErr == nil {
				require.Equal(t, tc.streamed, resp.IsBodyStream())
				require.Equal(t, body, string(resp.Body()))
			}
		})
	}
}
