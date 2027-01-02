package fiber

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"

	"github.com/gofiber/fiber/v3/internal/apptest"
)

// http2Config is a ListenConfig that serves HTTP/2, and tells addrs the address.
func http2Config(addrs chan<- string) ListenConfig {
	return ListenConfig{
		HTTP2: true, DisableStartupMessage: true, ListenerAddrFunc: func(addr net.Addr) { addrs <- addr.String() },
		CertFile: "./.github/testdata/ssl.pem", CertKeyFile: "./.github/testdata/ssl.key",
	}
}

// listenHTTP2 has app serve HTTP/2 until the test ends, and returns its URL.
func listenHTTP2(t *testing.T, app *App, config ...func(*ListenConfig)) string {
	t.Helper()
	addrs, served := make(chan string, 1), make(chan error, 1)
	cfg := http2Config(addrs)
	for _, change := range config {
		change(&cfg)
	}
	go func() { served <- app.Listen("127.0.0.1:0", cfg) }()
	t.Cleanup(func() {
		require.NoError(t, app.ShutdownWithTimeout(5*time.Second))
		require.NoError(t, apptest.Recv(t, served, 5*time.Second, "Listen did not return"))
	})
	return "https://" + apptest.Recv(t, addrs, 5*time.Second, "the server did not start")
}

// protocolClient returns a client that speaks HTTP/2, or HTTP/1.1.
func protocolClient(t *testing.T, http2 bool) *http.Client { //nolint:revive // flag-parameter: the protocol
	t.Helper()
	transport := &http.Transport{
		Protocols:          new(http.Protocols),
		TLSClientConfig:    &tls.Config{InsecureSkipVerify: true, ServerName: "example.com"}, // self-signed test certificate
		DisableCompression: true,
	}
	transport.Protocols.SetHTTP2(http2)
	transport.Protocols.SetHTTP1(!http2)
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{
		Transport: transport, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// unsized hides the length of a body, which then goes out without one.
type unsized struct{ io.Reader }

// exchange sends a request and returns its answer, but for what depends on the time or the protocol.
func exchange(t *testing.T, client *http.Client, method, url string, body io.Reader, header http.Header) string {
	t.Helper()
	var interim []string
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{Got1xxResponse: func(code int, header textproto.MIMEHeader) error {
		interim = append(interim, fmt.Sprint(code, header))
		return nil
	}})
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	require.NoError(t, err)
	req.Header, req.Host = header.Clone(), cmp.Or(header.Get(HeaderHost), req.Host)
	resp, err := client.Do(req)
	if err != nil {
		return "no response"
	}
	if resp.Header.Get(HeaderDate) != "" {
		resp.Header.Set(HeaderDate, "now")
	}
	resp.Header.Del(HeaderConnection)
	// conventions:ignore body-read: that the server cut it short is part of the answer
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	return fmt.Sprintln(interim, resp.StatusCode, resp.Header, string(got), "cut:", err != nil)
}

// manyFields returns a header with n short fields.
func manyFields(n int) http.Header {
	header := make(http.Header)
	for i := range n {
		header.Set(fmt.Sprintf("X-%03d", i), "0123456789")
	}
	return header
}

// Test_Listen_HTTP2_EarlyHints pins that a 103 has all links of the response, also those under another spelling of the name.
func Test_Listen_HTTP2_EarlyHints(t *testing.T) {
	t.Parallel()
	app := New(Config{DisableHeaderNormalizing: true})
	app.Get("/", func(c Ctx) error { c.Set("link", "</a.css>"); return c.SendEarlyHints([]string{"</b.js>"}) })
	target, client := apptest.ServeHTTP2(t, app, ListenConfig{HTTP2: true, DisableStartupMessage: true})
	require.Contains(t, exchange(t, client, MethodGet, target, nil, http.Header{}), "103 map[Link:[</a.css> </b.js>]]")
}

// Test_Listen_HTTP2_EarlyHints_CanceledRequest pins that net/http's server gets a header of its own for a 103: if the client
// resets the request meanwhile, it goes on reading that beside the handler. The race detector notices, and a map that is
// written then ends the process.
func Test_Listen_HTTP2_EarlyHints_CanceledRequest(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/", func(c Ctx) error { return c.SendEarlyHints([]string{"</a.css>"}) })
	target, client := apptest.ServeHTTP2(t, app, ListenConfig{HTTP2: true, DisableStartupMessage: true})
	req, err := http.NewRequestWithContext(t.Context(), MethodGet, target, http.NoBody)
	require.NoError(t, err)
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			for range 25 {
				ctx, cancel := context.WithCancel(t.Context())
				ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { cancel() }})
				if resp, err := client.Do(req.WithContext(ctx)); err == nil { // it was too late
					assert.NoError(t, resp.Body.Close())
				}
				cancel()
			}
		})
	}
	wg.Wait()
}

// Test_Listen_HTTP2 pins that a request over HTTP/2 gets the answer it gets over HTTP/1.1.
func Test_Listen_HTTP2(t *testing.T) {
	t.Parallel()
	app := New(Config{BodyLimit: 1024, ReadBufferSize: 2048, ServerHeader: "Fiber", ErrorHandler: func(c Ctx, err error) error {
		var e *Error
		if !errors.As(err, &e) {
			e = ErrInternalServerError
		}
		return c.Status(e.Code).JSON(Map{"path": c.Path(), "error": e.Message})
	}})
	app.Use(func(c Ctx) error {
		c.Set("X-Method", c.Method())
		c.Set("X-Uri", string(c.Request().URI().RequestURI()))
		c.Set("X-Field", c.Get("X-001")) // of a header that is too large, nothing is seen
		return c.Next()
	})
	app.Get("/text/:id", func(c Ctx) error {
		c.Append("X-List", "a", "b")
		c.Set("X-Spaced", " in between ") // white space around a value is none of it, and HTTP/2 does not allow any
		c.Cookie(&Cookie{Name: "a", Value: "1"})
		c.Cookie(&Cookie{Name: "b", Value: "2"})
		return c.SendString(strings.Join([]string{
			c.Params("id"), c.Query("q"), c.Get("X-In"), c.IP(), c.OriginalURL(), string(c.Request().URI().FullURI()), c.Get(HeaderCookie), c.Get(HeaderContentLength),
		}, " "))
	})
	app.Post("/echo", func(c Ctx) error { return c.SendString(fmt.Sprintf("%d %s", len(c.Body()), c.Get(HeaderContentType))) })
	app.Get("/stream", func(c Ctx) error {
		return c.SendStreamWriter(func(w *bufio.Writer) { _, _ = w.WriteString("streamed") }) //nolint:errcheck // the client reads it
	})
	app.Get("/hints", func(c Ctx) error {
		return errors.Join(c.SendEarlyHints([]string{"</a.css>; rel=preload", ""}), c.SendString("hinted"))
	})
	app.Get("/file", func(c Ctx) error { return c.SendFile("./.github/testdata/fs/css/style.css") })
	app.Get("/big", func(c Ctx) error { return c.Send(make([]byte, 1<<16)) })
	app.Get("/empty", func(c Ctx) error { return c.SendStatus(StatusNoContent) })
	app.Get("/silent", func(c Ctx) error {
		r, _ := io.Pipe()
		err := c.SendStream(r) // which the server does not read, as there is no body
		c.Status(StatusNoContent)
		return err
	})
	app.Get("/end", func(c Ctx) error {
		defer c.End() //nolint:errcheck // the client reads the answer
		return errors.Join(c.SendString("ended"), errors.New("the ErrorHandler comes too late"))
	})
	app.Get("/end/cut", func(c Ctx) error {
		body := io.MultiReader(strings.NewReader("cut "), iotest.ErrReader(io.ErrUnexpectedEOF))
		return errors.Join(c.SendStream(body), c.End())
	})
	app.Get("/end/failed", func(c Ctx) error {
		c.Append("X-List", "of the stream")
		if err := c.SendStream(iotest.ErrReader(io.ErrUnexpectedEOF)); err != nil {
			return err
		}
		return NewError(StatusBadGateway, c.End().Error()) // nothing has gone out
	})
	app.Get("/end/timed", func(c Ctx) error {
		// As the timeout middleware runs a handler: on a context of its own, with the connection of the request.
		own := &fasthttp.RequestCtx{}
		own.Init2(c.RequestCtx().Conn(), nil, true)
		c.Request().CopyTo(&own.Request)
		timed := app.AcquireCtx(own)
		defer app.ReleaseCtx(timed)
		timed.Set(HeaderServer, "Fiber") // which only the server gives a response
		return errors.Join(timed.SendString("ended"), timed.End(), c.SendString("not this"))
	})
	app.Get("/moved", func(c Ctx) error { return c.Redirect().To("/text/1") })
	app.All("/length", func(c Ctx) error {
		return c.SendString(fmt.Sprint(c.ContentLength(), c.HasBody(), c.GetReqHeaders()[HeaderTransferEncoding]))
	})
	app.Get("/rewritten", func(c Ctx) error {
		c.Request().SetRequestURI("/other") // as for an upstream, to which the client then goes by the scheme
		return c.SendString(c.Request().URI().String())
	})
	app.Get("/drop", func(c Ctx) error { return errors.Join(c.Drop(), c.End()) })
	app.Get("/cut", func(c Ctx) error {
		conn := c.RequestCtx().Conn()
		return c.SendStream(io.MultiReader(strings.NewReader("cut "), readerFunc(func(p []byte) (int, error) {
			_ = conn.Close() //nolint:errcheck // as c.Drop does
			return copy(p, "short"), io.EOF
		})))
	})
	app.Options("*", func(c Ctx) error { return c.SendString("options") })
	app.Connect("*", func(c Ctx) error { return c.SendString("a tunnel has no content") })
	url := listenHTTP2(t, app)

	h1, h2 := protocolClient(t, false), protocolClient(t, true)
	for _, tc := range []struct {
		body           func() io.Reader
		header         http.Header
		method, target string
	}{
		{method: MethodGet, target: "/text/7?q=a%20b", header: http.Header{"X-In": {" in "}, "Cookie": {`a="1"; b={"c":2}`}}},
		{method: MethodHead, target: "/text/7"},
		{method: MethodGet, target: "/a/%2e%2e/text/a%2Fb"},
		{method: MethodGet, target: "//text/7?"},
		{method: MethodGet, target: "/stream"},
		{method: MethodHead, target: "/stream"},
		{method: MethodGet, target: "/hints"},
		{method: MethodGet, target: "/file", header: http.Header{"Range": {"bytes=0-3"}}},
		{method: MethodGet, target: "/big"}, // net/http sets the length of a short body only
		{method: MethodGet, target: "/empty"},
		{method: MethodGet, target: "/silent"},
		{method: MethodGet, target: "/end"},
		{method: MethodHead, target: "/end"},
		{method: MethodGet, target: "/end/cut"},
		{method: MethodGet, target: "/end/failed"},
		{method: MethodGet, target: "/end/timed"},
		{method: MethodGet, target: "/moved"},
		{method: MethodGet, target: "/rewritten"},
		{method: MethodGet, target: "/length"},
		{method: MethodDelete, target: "/length"},
		{method: MethodPost, target: "/length", body: func() io.Reader { return strings.NewReader("body") }},
		{method: MethodPost, target: "/length", body: func() io.Reader { return io.MultiReader(strings.NewReader("body")) }}, // of unknown length
		{method: MethodGet, target: "/drop"},
		{method: MethodGet, target: "/cut"},
		{method: MethodGet, target: "/missing"},
		{method: MethodDelete, target: "/echo"},
		{method: MethodOptions, target: "/any"},
		{method: MethodConnect},
		{method: MethodPost, target: "/echo", header: http.Header{"Content-Type": {"text/plain"}}, body: func() io.Reader { return strings.NewReader("sized") }},
		{method: MethodPost, target: "/echo", body: func() io.Reader { return unsized{strings.NewReader("unsized")} }},
		{method: MethodPost, target: "/echo", body: func() io.Reader { return bytes.NewReader(make([]byte, 1025)) }},
		{method: MethodPost, target: "/echo", body: func() io.Reader { return unsized{bytes.NewReader(make([]byte, 1025))} }},
		{method: MethodGet, target: "/", header: manyFields(60)}, // HTTP/2 counts 32 bytes more for each
		{method: MethodGet, target: "/", header: manyFields(120)},
		{method: MethodPut, target: "/text/7", header: http.Header{"Host": {"a:b:c"}}},
	} {
		t.Run(tc.method+" "+tc.target, func(t *testing.T) {
			t.Parallel()
			body := func() io.Reader { return nil }
			if tc.body != nil {
				body = tc.body
			}
			want := exchange(t, h1, tc.method, url+tc.target, body(), tc.header)
			require.Equal(t, want, exchange(t, h2, tc.method, url+tc.target, body(), tc.header))
		})
	}
}

// Test_Listen_HTTP2_ServerSettings pins that what is set on the server, and not on the app, holds for HTTP/2 as well.
func Test_Listen_HTTP2_ServerSettings(t *testing.T) {
	t.Parallel()
	app := New(Config{BodyLimit: 1024, StreamRequestBody: true})
	app.Post("/upload", func(c Ctx) error {
		n, err := io.Copy(io.Discard, c.Request().BodyStream())
		return errors.Join(err, c.SendString(strconv.FormatInt(n, 10)))
	})
	app.Get("/hello", func(c Ctx) error { return c.SendString(fmt.Sprint(c.Protocol(), " ", c.ClientHelloInfo() != nil)) })
	limited := New(Config{BodyLimit: 1024})
	limited.Post("/", func(c Ctx) error { return c.SendString("ok") })
	limited.Server().MaxConnsPerIP = 10 // which wraps the connections
	limited.Server().HeaderReceived = func(*fasthttp.RequestHeader) fasthttp.RequestConfig {
		return fasthttp.RequestConfig{MaxRequestBodySize: 4, ReadTimeout: 300 * time.Millisecond}
	}
	limited.Connect("*", func(c Ctx) error { return c.SendStatus(StatusForbidden) })
	getOnly := New(Config{GETOnly: true, DisableDefaultDate: true, DisableDefaultContentType: true, DisableHeaderNormalizing: true})
	getOnly.Get("/", func(c Ctx) error {
		c.Request().Header.Set("x-API-key", "as written") // for a proxy behind this handler
		for name := range c.Request().Header.All() {
			if utils.EqualFold(string(name), "x-api-key") {
				return c.SendString(string(name))
			}
		}
		return nil
	})
	client, url := protocolClient(t, true), listenHTTP2(t, app)

	resp, err := client.Post(url+"/upload", "text/plain", bytes.NewReader(make([]byte, 1<<20))) //nolint:noctx // the client has a timeout
	require.NoError(t, err)
	require.Equal(t, "1048576", apptest.Body(t, resp)) // streamed, so past the limit

	resp, err = client.Get(url + "/hello") //nolint:noctx // the client has a timeout
	require.NoError(t, err)
	require.Equal(t, "HTTP/2 true", apptest.Body(t, resp))

	// As many fields as ReadBufferSize has room for, and as many cookies, which the client sends in a field each. They take
	// 5 and 2 bytes of it, and 33 and 38 as HTTP/2 counts them.
	for _, many := range []http.Header{
		{"X": make([]string, (DefaultReadBufferSize-200)/5)}, {HeaderCookie: {strings.Repeat("; ", (DefaultReadBufferSize-200)/2)}},
	} {
		for _, http2 := range []bool{false, true} {
			require.Contains(t, exchange(t, protocolClient(t, http2), MethodGet, url+"/hello", nil, many), "200")
		}
	}

	url = listenHTTP2(t, limited)
	stalled, _ := io.Pipe() // its body never arrives
	require.Contains(t, exchange(t, client, MethodPost, url, strings.NewReader("12345"), nil), "413")
	require.Contains(t, exchange(t, client, MethodPost, url, stalled, nil), "408")
	tunnel, _ := io.Pipe()
	require.Contains(t, exchange(t, client, MethodConnect, url, tunnel, nil), "403") // before the client sends anything

	url = listenHTTP2(t, getOnly)
	for _, method := range []string{MethodGet, MethodPost} {
		require.Equal(t, exchange(t, protocolClient(t, false), method, url, nil, nil), exchange(t, client, method, url, nil, nil))
	}
}

// Test_Listen_HTTP2_MaxConcurrentStreams pins how many requests a client can run at once on one connection, which each
// listener of an app has a limit of its own for.
func Test_Listen_HTTP2_MaxConcurrentStreams(t *testing.T) {
	t.Parallel()
	app, conns, received, urls := New(), make(chan string), make(chan struct{}), make(map[int]string)
	app.Get("/", func(c Ctx) error {
		conns <- c.RequestCtx().RemoteAddr().String()
		<-received
		return nil
	})
	for want, limit := range map[int]int{DefaultMaxConcurrentStreams: 0, 2: 2, 3: 3} {
		urls[want] = listenHTTP2(t, app, func(cfg *ListenConfig) { cfg.MaxConcurrentStreams = limit })
	}
	for want, url := range urls {
		client, used := protocolClient(t, true), make(map[string]struct{})
		require.Contains(t, exchange(t, client, MethodGet, url+"/missing", nil, nil), "404") // and the limit with it
		for range want {
			apptest.DoAsync(t, client, MethodGet, url, nil)
			used[apptest.Recv(t, conns, 5*time.Second)] = struct{}{}
		}
		require.Len(t, used, 1, "of %d", want)
		apptest.DoAsync(t, client, MethodGet, url, nil)
		used[apptest.Recv(t, conns, 5*time.Second)] = struct{}{}
		require.Len(t, used, 2, "more than %d need another connection", want)
	}
	close(received)
}

// Test_App_http2Servers pins which of the listeners of an app is taken to have accepted a connection to an address. Several
// can be on one port. That on every IPv6 address does not tell whether it accepts IPv4, which it cannot next to another.
func Test_App_http2Servers(t *testing.T) {
	t.Parallel()
	app := New()
	app.runs = map[*gracefulRun]struct{}{{}: {}} // one without HTTP/2
	for _, at := range []string{"10.0.0.1:443", "0.0.0.0:443", "[::]:443", "0.0.0.0:80", "[::]:8443", "/run/a", "/run/b"} {
		app.runs[&gracefulRun{http2: &http2Server{addr: at}}] = struct{}{}
	}
	tcp := func(ip string, port int) net.Addr { return &net.TCPAddr{IP: net.ParseIP(ip), Port: port} }
	for want, conns := range map[string][]net.Addr{
		"10.0.0.1:443": {tcp("10.0.0.1", 443)},
		"0.0.0.0:443":  {tcp("10.0.0.2", 443)},
		"[::]:443":     {tcp("2001:db8::1", 443)},
		"0.0.0.0:80":   {tcp("10.0.0.1", 80)},
		"[::]:8443":    {tcp("10.0.0.1", 8443), tcp("2001:db8::1", 8443)},
		"/run/a":       {&net.UnixAddr{Name: "/run/a", Net: "unix"}},
	} {
		for _, conn := range conns {
			t.Run(conn.String(), func(t *testing.T) {
				t.Parallel()
				for range 20 { // the app keeps its runs in a map
					require.Equal(t, want, app.http2Servers(conn)[0].addr)
				}
			})
		}
	}
	require.Len(t, app.http2Servers(nil), 7, "any will do for an address that says nothing")
}

// Test_Listen_HTTP2_StreamRequestBody pins that a streamed upload of a few KB is as over HTTP/1.1: the app does not get one
// that breaks off, and the request still holds it once the stream was read, for a proxy that sends it again. An upload
// that the app does not read holds up no other one on the connection.
func Test_Listen_HTTP2_StreamRequestBody(t *testing.T) {
	t.Parallel()
	app, received := New(Config{StreamRequestBody: true, ReadTimeout: 500 * time.Millisecond}), make(chan struct{})
	app.Post("/", func(c Ctx) error {
		n, err := io.Copy(io.Discard, c.Request().BodyStream())
		return errors.Join(err, c.Request().CloseBodyStream(), c.SendString(fmt.Sprint(n, " held: ", len(c.Request().Body()))))
	})
	app.Post("/unread", func(Ctx) error {
		<-received
		return nil
	})
	url, client := listenHTTP2(t, app), protocolClient(t, true)
	for _, size := range []int{1, 8 << 10} {
		// Over HTTP/1.1 the guard of the stream holds it instead, see bodystream.ReadAhead.
		for http2, held := range map[bool]int{false: 0, true: size} {
			got := exchange(t, protocolClient(t, http2), MethodPost, url, strings.NewReader(strings.Repeat("a", size)), nil)
			require.Contains(t, got, fmt.Sprint(size, " held: ", held))
		}
	}

	stalled, upload := io.Pipe()
	go func() { _, _ = upload.Write([]byte("abc")) }() //nolint:errcheck // the client closes the pipe
	req, err := http.NewRequestWithContext(t.Context(), MethodPost, url, stalled)
	require.NoError(t, err)
	req.ContentLength = 6
	resp, err := client.Do(req)
	require.NoError(t, err)
	require.Equal(t, "Request Timeout", apptest.Body(t, resp))

	answered := apptest.DoAsync(t, client, MethodPost, url+"/unread", bytes.NewReader(make([]byte, 4<<20)))
	time.Sleep(200 * time.Millisecond) // until as much of it is under way as the server allows
	impatient := *client
	impatient.Timeout = 3 * time.Second
	require.Contains(t, exchange(t, &impatient, MethodPost, url, strings.NewReader("another"), nil), "7 held: 7")
	close(received)
	require.NoError(t, apptest.Recv(t, answered, 5*time.Second, "no answer"))
}

// Test_Listen_HTTP2_UploadEnds pins that nothing more of an upload is read once the request was dropped or answered with c.End,
// as over HTTP/1.1, where the connection is closed: a middleware in front that reads the body, as the logger does for its tag,
// would wait for a client that sends no more.
func Test_Listen_HTTP2_UploadEnds(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(Ctx) error{"Drop": Ctx.Drop, "End": Ctx.End} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, read := New(Config{StreamRequestBody: true}), make(chan error, 1)
			app.Post("/", func(c Ctx) error {
				_, err := io.ReadFull(c.Request().BodyStream(), make([]byte, 1)) // or the client may close the body before it has sent any
				err = errors.Join(err, end(c))
				_, readErr := io.Copy(io.Discard, c.Request().BodyStream())
				read <- readErr
				return err
			})
			body, upload := io.Pipe()
			req, err := http.NewRequestWithContext(t.Context(), MethodPost, listenHTTP2(t, app), body)
			require.NoError(t, err)
			client, ended := protocolClient(t, true), make(chan struct{})
			var wg sync.WaitGroup
			wg.Go(func() {
				resp, doErr := client.Do(req)
				<-ended // a client that closes the body gives the request up
				if doErr == nil {
					assert.NoError(t, resp.Body.Close())
				}
			})
			_, err = upload.Write([]byte("a"))
			require.NoError(t, err)
			require.Error(t, apptest.Recv(t, read, 5*time.Second, "it waits for the rest of the upload"))
			close(ended)
			wg.Wait()
		})
	}
}

// Test_Listen_HTTP2_UploadBreaksOff pins that a read of an upload fails with io.ErrUnexpectedEOF if the client breaks it off, and once the
// request is over, also of what the server had read before the handler ran. So it does over HTTP/1.1.
func Test_Listen_HTTP2_UploadBreaksOff(t *testing.T) {
	t.Parallel()
	for name, isOver := range map[string]bool{"the client breaks it off": false, "the request is over": true} {
		for _, http2 := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, HTTP/2: %t", name, http2), func(t *testing.T) {
				t.Parallel()
				app, read := New(Config{StreamRequestBody: true}), make(chan error, 1)
				app.Post("/", func(c Ctx) error {
					upload := c.BodyStream()
					if isOver {
						c.Locals("upload", atEnd(func() { _, err := upload.Read(make([]byte, 1)); read <- err }))
						return nil
					}
					_, err := io.Copy(io.Discard, upload)
					read <- err
					return nil
				})
				body, upload := io.Pipe()
				req, err := http.NewRequestWithContext(t.Context(), MethodPost, listenHTTP2(t, app), body)
				require.NoError(t, err)
				req.ContentLength = 20_000
				var wg sync.WaitGroup
				defer wg.Wait()
				wg.Go(func() {
					if resp, doErr := protocolClient(t, http2).Do(req); doErr == nil {
						assert.NoError(t, resp.Body.Close())
					}
				})
				_, err = upload.Write(make([]byte, 10_000)) // more than the server reads before the handler runs
				require.NoError(t, err)
				if !isOver {
					require.NoError(t, upload.CloseWithError(errors.New("broken off")))
				}
				require.ErrorIs(t, apptest.Recv(t, read, 5*time.Second), io.ErrUnexpectedEOF)
			})
		}
	}
}

// atEnd is a local that is called once the request is over.
type atEnd func()

func (f atEnd) Close() error {
	f()
	return nil
}

// Test_Listen_HTTP2_NetHTTP pins what a net/http handler can rely on, as with net/http's server: a response without a body
// goes out when the handler flushes it, and the handler is told that it cannot have the connection.
func Test_Listen_HTTP2_NetHTTP(t *testing.T) {
	t.Parallel()
	app, received := New(), make(chan struct{})
	app.Get("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == MethodHead {
			_ = http.NewResponseController(w).Flush() //nolint:errcheck // the test notices
			<-received
			return
		}
		_, _, err := http.NewResponseController(w).Hijack()
		_, _ = fmt.Fprint(w, err)
	}))
	client, url := protocolClient(t, true), listenHTTP2(t, app)
	require.Contains(t, exchange(t, client, MethodGet, url, nil, nil), http.ErrNotSupported.Error())
	client.Timeout = 3 * time.Second
	require.Contains(t, exchange(t, client, MethodHead, url, nil, nil), "200")
	close(received)
}

// Test_Listen_HTTP2_End pins that the client gets the response of c.End while the handler goes on, for as long as it may.
func Test_Listen_HTTP2_End(t *testing.T) {
	t.Parallel()
	const writeTimeout = time.Second
	app, ended, received := New(Config{WriteTimeout: writeTimeout}), make(chan error, 2), make(chan struct{})
	app.Get("/", func(c Ctx) error {
		ended <- errors.Join(c.SendString("ended"), c.End())
		<-received
		return nil
	})
	client, url := protocolClient(t, true), listenHTTP2(t, app)
	resp, err := client.Head(url) //nolint:noctx // the client has a timeout
	require.NoError(t, err)
	require.Empty(t, apptest.Body(t, resp))
	require.NoError(t, apptest.Recv(t, ended, 5*time.Second, "End did not return"))
	resp, err = client.Get(url) //nolint:noctx // the client has a timeout
	require.NoError(t, err)
	got := make([]byte, len("ended"))
	_, err = io.ReadFull(resp.Body, got)
	require.NoError(t, err)
	require.Equal(t, "ended", string(got))
	time.Sleep(writeTimeout + 200*time.Millisecond) // the server writes nothing meanwhile
	close(received)
	require.Empty(t, apptest.Body(t, resp))
}

// Test_Listen_EndAfterDrop pins that c.End does nothing once the connection is closed, and does not wait for a body stream then.
func Test_Listen_EndAfterDrop(t *testing.T) {
	t.Parallel()
	drop := func(c Ctx) error { return c.Drop() }
	for name, tc := range map[string]struct {
		drop  func(c Ctx) error
		http2 bool
	}{
		"c.Drop over HTTP/1.1": {drop: drop},
		"c.Drop over HTTP/2":   {drop: drop, http2: true},
		"Close over HTTP/2":    {drop: func(c Ctx) error { return c.RequestCtx().Conn().Close() }, http2: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			body, w := io.Pipe()
			app, ended := New(), make(chan error, 1)
			app.Get("/", func(c Ctx) error {
				err := errors.Join(c.SendStream(body), tc.drop(c))
				ended <- errors.Join(err, c.End())
				return nil
			})
			require.Equal(t, "no response", exchange(t, protocolClient(t, tc.http2), MethodGet, listenHTTP2(t, app), nil, nil))
			require.ErrorIs(t, apptest.Recv(t, ended, 5*time.Second, "End waits for the stream"), net.ErrClosed)
			require.NoError(t, w.Close()) // since the server waits for it over HTTP/1.1
		})
	}
}

// Test_Listen_HTTP2_WriteTimeout pins what cuts off a client that does not read.
func Test_Listen_HTTP2_WriteTimeout(t *testing.T) {
	t.Parallel()
	ofRequest, setLater, closeLater := New(), New(), New()
	ofRequest.Server().HeaderReceived = func(*fasthttp.RequestHeader) fasthttp.RequestConfig {
		return fasthttp.RequestConfig{WriteTimeout: time.Second}
	}
	for name, app := range map[string]*App{
		"of the app": New(Config{WriteTimeout: time.Second}), "of the request": ofRequest,
		"a deadline set during the write": setLater, "a close during the write": closeLater,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stopped := make(chan struct{})
			app.Get("/", func(c Ctx) error {
				conn := c.RequestCtx().Conn()
				time.AfterFunc(time.Second, func() {
					switch app {
					case setLater:
						_ = conn.SetWriteDeadline(time.Now()) //nolint:errcheck // the test notices
					case closeLater:
						_ = conn.Close() //nolint:errcheck // as c.Drop does
					default:
					}
				})
				return c.SendStreamWriter(func(w *bufio.Writer) {
					defer close(stopped)
					for w.Flush() == nil {
						_, _ = w.Write(make([]byte, 1<<16)) //nolint:errcheck // Flush returns the error too
					}
				})
			})
			resp, err := protocolClient(t, true).Get(listenHTTP2(t, app)) //nolint:noctx // the client has a timeout
			require.NoError(t, err)
			apptest.Recv(t, stopped, 8*time.Second, "the server writes on")
			require.NoError(t, resp.Body.Close())
		})
	}
}

// stalledConn reads nothing any more once stalled is closed.
type stalledConn struct {
	net.Conn
	stalled <-chan struct{}
}

func (c stalledConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	select {
	case <-c.stalled:
		time.Sleep(10 * time.Second) // longer than the test takes
	default:
	}
	return n, err //nolint:wrapcheck // the connection's own error
}

// lateListener accepts connections that report a failed read after a failed write, so that net/http learns of that first.
// They have an address, which MaxConnsPerIP goes by.
type lateListener struct{ net.Listener }

func (ln lateListener) Accept() (net.Conn, error) {
	conn, err := ln.Listener.Accept()
	return lateConn{conn}, err //nolint:wrapcheck // the listener's own error
}

type lateConn struct{ net.Conn }

func (lateConn) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

func (c lateConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err != nil {
		time.Sleep(100 * time.Millisecond)
	}
	return n, err //nolint:wrapcheck // the connection's own error
}

// listenInMemory has app serve HTTP/2 in memory, where a connection that nobody reads is soon full, and to the last byte. It
// returns what makes a client that reads nothing any more once stalled is closed.
func listenInMemory(t *testing.T, app *App) func(stalled <-chan struct{}) *http.Client {
	t.Helper()
	cert, err := tls.LoadX509KeyPair("./.github/testdata/ssl.pem", "./.github/testdata/ssl.key")
	require.NoError(t, err)
	ln, served := fasthttputil.NewInmemoryListener(), make(chan error, 1)
	secure := tls.NewListener(lateListener{ln}, &tls.Config{NextProtos: []string{"h2"}, Certificates: []tls.Certificate{cert}})
	go func() { served <- app.Listener(secure, ListenConfig{HTTP2: true, DisableStartupMessage: true}) }()
	t.Cleanup(func() {
		require.NoError(t, app.ShutdownWithTimeout(5*time.Second))
		require.NoError(t, apptest.Recv(t, served, 5*time.Second, "Listener did not return"))
	})
	return func(stalled <-chan struct{}) *http.Client {
		client := protocolClient(t, true)
		transport, ok := client.Transport.(*http.Transport)
		require.True(t, ok)
		transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
			conn, err := ln.Dial()
			return stalledConn{Conn: conn, stalled: stalled}, err //nolint:wrapcheck // the test notices
		}
		return client
	}
}

// Test_Listen_HTTP2_StalledConn pins that a write deadline and a close also cut off a client that does not read its
// connection, and not only one that does not read the response: net/http cannot tell it that the stream is over, nor TLS
// that the connection is. That counts for the limits of the server until its other handlers have returned, and no longer.
func Test_Listen_HTTP2_StalledConn(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		cut   func(net.Conn) error
		limit int // MaxConnsPerIP, for which fasthttp wraps the connection
	}{
		"deadline": {cut: func(conn net.Conn) error { return conn.SetWriteDeadline(time.Now()) }},
		"close":    {cut: net.Conn.Close, limit: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, started, received, stalled, stopped := New(), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			app.Server().MaxConnsPerIP = tc.limit
			app.Get("/held", func(Ctx) error {
				close(started)
				<-received
				return nil
			})
			app.Get("/", func(c Ctx) error {
				conn := c.RequestCtx().Conn()
				return c.SendStreamWriter(func(w *bufio.Writer) {
					defer close(stopped)
					_, _ = w.WriteString("first") //nolint:errcheck // the client waits for it
					_ = w.Flush()                 //nolint:errcheck // the client waits for it
					<-stalled
					time.AfterFunc(100*time.Millisecond, func() { _ = tc.cut(conn) }) //nolint:errcheck // the test notices
					for w.Flush() == nil {
						_, _ = w.Write(make([]byte, 1<<16)) //nolint:errcheck // Flush returns the error too
					}
				})
			})
			clientOf := listenInMemory(t, app)
			client := clientOf(stalled)
			apptest.DoAsync(t, client, MethodGet, "https://example.com/held", nil)
			apptest.Recv(t, started, 5*time.Second, "the handler did not start")
			resp, err := client.Get("https://example.com/") //nolint:noctx // the client has a timeout
			require.NoError(t, err)
			close(stalled)
			apptest.Recv(t, stopped, 5*time.Second, "the server writes on")
			another := func() string { return exchange(t, clientOf(nil), MethodGet, "https://example.com/missing", nil, nil) }
			if tc.limit > 0 {
				require.Equal(t, "no response", another())
			}
			close(received)
			require.Eventually(t, func() bool { return another() != "no response" }, 3*time.Second, 50*time.Millisecond)
			_ = resp.Body.Close() //nolint:errcheck // the connection is gone
		})
	}
}

// Test_Listen_HTTP2_StalledConn_Returned pins that a write deadline cuts such a client off also if the handler has returned:
// net/http holds a response of up to 4 KB until then.
func Test_Listen_HTTP2_StalledConn_Returned(t *testing.T) {
	t.Parallel()
	app, started, stalled := New(), make(chan struct{}, 2), make(chan struct{})
	app.Use(func(c Ctx) error {
		started <- struct{}{}
		<-stalled
		return c.Next()
	})
	app.Get("/large", func(c Ctx) error { return c.SendString(strings.Repeat("a", 1<<20)) }) // fills the connection
	app.Get("/small", func(c Ctx) error {
		time.Sleep(100 * time.Millisecond)
		return errors.Join(c.RequestCtx().Conn().SetWriteDeadline(time.Now().Add(100*time.Millisecond)), c.SendString("small"))
	})
	client := listenInMemory(t, app)(stalled)
	for _, path := range []string{"large", "small"} {
		apptest.DoAsync(t, client, MethodGet, "https://example.com/"+path, nil)
		apptest.Recv(t, started, 5*time.Second, "the handler did not start")
	}
	require.EqualValues(t, 1, app.Server().GetOpenConnectionsCount())
	close(stalled)
	require.Eventually(t, func() bool { return app.Server().GetOpenConnectionsCount() == 0 }, 3*time.Second, 50*time.Millisecond)
}

// Test_Listen_HTTP2_LateHandler pins that a net/http handler which has flushed a response without a body can go on for
// longer than its write deadline, as over HTTP/1.1, also if c.End has sent it. That costs the client neither the response nor another one.
func Test_Listen_HTTP2_LateHandler(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/other", func(Ctx) error {
		time.Sleep(2 * time.Second)
		return nil
	})
	app.Use("/end", func(c Ctx) error { return errors.Join(c.Next(), c.End()) })
	app.All("/+/:status", func(w http.ResponseWriter, r *http.Request) {
		status, err := strconv.Atoi(r.PathValue("status"))
		conn := http.NewResponseController(w)
		assert.NoError(t, errors.Join(err, conn.SetWriteDeadline(time.Now().Add(100*time.Millisecond))))
		w.WriteHeader(status)
		assert.NoError(t, conn.Flush())
		time.Sleep(1500 * time.Millisecond)
	})
	url := listenHTTP2(t, app)
	for path, method := range map[string]string{"/a/200": MethodHead, "/a/204": MethodGet, "/end/200": MethodHead, "/end/204": MethodGet} {
		t.Run(method+" "+path, func(t *testing.T) {
			t.Parallel()
			client := protocolClient(t, true)
			exchange(t, client, MethodGet, url, nil, nil) // so that the two share a connection
			other := apptest.DoAsync(t, client, MethodGet, url+"/other", nil)
			require.Equal(t, exchange(t, protocolClient(t, false), method, url+path, nil, nil), exchange(t, client, method, url+path, nil, nil))
			require.NoError(t, apptest.Recv(t, other, 5*time.Second, "no other response"))
		})
	}
}

// Test_Listener_HTTP2 pins that a listener which offers HTTP/2 itself gets it with HTTP2 only.
func Test_Listener_HTTP2(t *testing.T) {
	t.Parallel()
	cert, err := tls.LoadX509KeyPair("./.github/testdata/ssl.pem", "./.github/testdata/ssl.key")
	require.NoError(t, err)
	for isOn, want := range map[bool]string{true: "HTTP/2", false: "no response"} {
		app, served := New(), make(chan error, 1)
		app.Get("/", func(c Ctx) error { return c.SendString(c.Protocol()) })
		ln := tls.NewListener(newLocalListener(t), &tls.Config{NextProtos: []string{"h2", "http/1.1"}, Certificates: []tls.Certificate{cert}})
		go func() { served <- app.Listener(ln, ListenConfig{HTTP2: isOn, DisableStartupMessage: true}) }()
		require.Contains(t, exchange(t, protocolClient(t, true), MethodGet, "https://"+ln.Addr().String(), nil, nil), want)
		require.NoError(t, app.ShutdownWithTimeout(5*time.Second))
		require.NoError(t, apptest.Recv(t, served, 5*time.Second, "Listener did not return"))
	}
}

// Test_answerHTTP2_Malformed pins that a request whose path, host, length or type is missing, invalid or ambiguous is
// refused, as over HTTP/1.1, and that no middleware sees such a path. net/http's client does not send one.
func Test_answerHTTP2_Malformed(t *testing.T) {
	t.Parallel()
	app := New()
	app.Use(func(c Ctx) error {
		c.Set("X-Url", c.Method()+" "+c.OriginalURL())
		return c.Next()
	})
	app.All("/*", func(c Ctx) error { return c.SendString("ok") })
	app.Handler() // builds the routes
	for name, tc := range map[string]struct {
		header               http.Header
		host, method, target string
		want                 int
	}{
		"a method that is no token":  {host: "a.com", method: "GE(T", target: "/a", want: StatusBadRequest},
		"no host":                    {want: StatusBadRequest},
		"host":                       {host: "a.com", want: StatusOK},
		"same host twice":            {host: "a.com", header: http.Header{"Host": {"A.com"}}, want: StatusOK},
		"another host":               {host: "a.com", header: http.Header{"Host": {"b.com"}}, want: StatusBadRequest},
		"two host fields":            {host: "a.com", header: http.Header{"Host": {"a.com", "b.com"}}, want: StatusBadRequest},
		"length":                     {host: "a.com", header: http.Header{"Content-Length": {"0"}}, want: StatusOK},
		"two lengths":                {host: "a.com", header: http.Header{"Content-Length": {"0", "5"}}, want: StatusBadRequest},
		"a length that is no number": {host: "a.com", header: http.Header{"Content-Length": {"abc"}}, want: StatusBadRequest},
		"a length with a plus":       {host: "a.com", header: http.Header{"Content-Length": {"+0"}}, want: StatusBadRequest},
		"a length with a minus":      {host: "a.com", header: http.Header{"Content-Length": {"-0"}}, want: StatusBadRequest},
		"a length without a body":    {host: "a.com", header: http.Header{"Content-Length": {"5"}}, want: StatusBadRequest},
		"same type twice":            {host: "a.com", header: http.Header{"Content-Type": {"a/b", "a/b"}}, want: StatusOK},
		"two types":                  {host: "a.com", header: http.Header{"Content-Type": {"a/b", "a/c"}}, want: StatusBadRequest},
		"a space in the path":        {host: "a.com", target: "/a HTTP/1.1", want: StatusBadRequest},
		"a space in the query":       {host: "a.com", target: "/?a b", want: StatusBadRequest},
		"a fragment":                 {host: "a.com", target: "/a#b", want: StatusBadRequest},
		"an absolute URI":            {host: "a.com", target: "http://b.com/", want: StatusBadRequest},
		"an asterisk":                {host: "a.com", target: "*", want: StatusBadRequest},
		"an asterisk for OPTIONS":    {host: "a.com", method: MethodOptions, target: "*", want: StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conn, other := net.Pipe()
			w, r := httptest.NewRecorder(), httptest.NewRequest(MethodGet, "/", http.NoBody)
			r.Method, r.Host, r.RequestURI = cmp.Or(tc.method, MethodGet), tc.host, cmp.Or(tc.target, "/")
			if tc.header != nil {
				r.Header = tc.header
			}
			app.answerHTTP2(app.newHTTP2Server(1), w, r.WithContext(context.WithValue(t.Context(), http2ConnKey{}, newHTTP2Conn(conn))))
			require.Equal(t, tc.want, w.Code)
			if tc.want == StatusBadRequest {
				require.Equal(t, "GET /", w.Header().Get("X-Url"))
			}
			require.NoError(t, errors.Join(conn.Close(), other.Close()))
		})
	}
}

// Test_answerHTTP2_ConnectionOver pins that no handler runs for a request that begins once its connection is over: the
// server does not wait for it any more.
func Test_answerHTTP2_ConnectionOver(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/", func(Ctx) error {
		t.Error("the handler ran")
		return nil
	})
	app.Handler() // builds the routes
	server, client := net.Pipe()
	conn, r := newHTTP2Conn(server), httptest.NewRequest(MethodGet, "/", http.NoBody)
	conn.Release()
	require.PanicsWithValue(t, http.ErrAbortHandler, func() {
		app.answerHTTP2(app.newHTTP2Server(1), httptest.NewRecorder(), r.WithContext(context.WithValue(t.Context(), http2ConnKey{}, conn)))
	})
	require.NoError(t, errors.Join(server.Close(), client.Close()))
}

// Test_wrappedConn_Close pins that no later deadline undoes Close, which ends every read and write with one.
func Test_wrappedConn_Close(t *testing.T) {
	t.Parallel()
	server, client := net.Pipe()
	conn, later := &wrappedConn{Conn: server}, time.Now().Add(time.Hour)
	require.NoError(t, conn.SetDeadline(later))
	require.NoError(t, conn.Close())
	for _, set := range []func(time.Time) error{conn.SetDeadline, conn.SetReadDeadline, conn.SetWriteDeadline} {
		require.ErrorIs(t, set(later), net.ErrClosed)
	}
	_, err := conn.Read(make([]byte, 1))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.NoError(t, errors.Join(server.Close(), client.Close()))
}

// Test_Listen_HTTP2_NoCipher pins that a server without a cipher suite for HTTP/2 does not offer it, not even if its config
// does: a client that selects it over TLS 1.2 is cut off.
func Test_Listen_HTTP2_NoCipher(t *testing.T) {
	t.Parallel()
	url := listenHTTP2(t, New(), func(cfg *ListenConfig) {
		cfg.TLSConfigFunc = func(config *tls.Config) {
			config.CipherSuites = []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA}
			config.NextProtos = []string{alpnHTTP2, alpnHTTP11}
		}
	})
	client := &tls.Config{InsecureSkipVerify: true, NextProtos: []string{alpnHTTP2, alpnHTTP11}} // self-signed test certificate
	conn, err := tls.Dial("tcp", strings.TrimPrefix(url, "https://"), client)
	require.NoError(t, err)
	require.Equal(t, alpnHTTP11, conn.ConnectionState().NegotiatedProtocol)
	require.NoError(t, conn.Close())
}

// Test_Listen_HTTP2_Silent pins that a client which negotiates HTTP/2 and then says nothing is cut off after ReadTimeout, as
// over HTTP/1.1, and does not hold up a shutdown. net/http waits ten seconds for it.
func Test_Listen_HTTP2_Silent(t *testing.T) {
	t.Parallel()
	for name, timeout := range map[string]time.Duration{"read timeout": 200 * time.Millisecond, "shutdown": 0} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var conn *tls.Conn
			t.Cleanup(func() { require.NoError(t, conn.Close()) }) // after the shutdown, which may take five seconds
			url := listenHTTP2(t, New(Config{ReadTimeout: timeout}))
			var err error
			conn, err = tls.Dial("tcp", strings.TrimPrefix(url, "https://"), &tls.Config{InsecureSkipVerify: true, NextProtos: []string{alpnHTTP2}}) // self-signed
			require.NoError(t, err)
			if timeout > 0 {
				require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
				_, err = io.Copy(io.Discard, conn)
				require.NoError(t, err, "the connection is still open")
			}
		})
	}
}

// dialed has client keep the connections it opens in the returned channel.
func dialed(t *testing.T, client *http.Client) <-chan net.Conn {
	t.Helper()
	conns := make(chan net.Conn, 10)
	transport, ok := client.Transport.(*http.Transport)
	require.True(t, ok)
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := new(net.Dialer).DialContext(ctx, network, addr)
		if err == nil {
			conns <- conn
		}
		return conn, err //nolint:wrapcheck // the test compares it
	}
	return conns
}

// Test_Listen_HTTP2_ClientLeft pins that a connection counts for the limits of the server until its handlers have returned,
// also if the client has closed it, and that a shutdown waits for them.
func Test_Listen_HTTP2_ClientLeft(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		limit     func(*fasthttp.Server)
		isNetHTTP bool // the handler is one of net/http, and has flushed the response
	}{
		"Concurrency":   {limit: func(s *fasthttp.Server) { s.Concurrency = 1 }},
		"MaxConnsPerIP": {limit: func(s *fasthttp.Server) { s.MaxConnsPerIP = 1 }, isNetHTTP: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, started, received := New(), make(chan struct{}, 10), make(chan struct{})
			tc.limit(app.Server())
			app.Get("/", func(c Ctx) error {
				if tc.isNetHTTP {
					return c.Next()
				}
				started <- struct{}{}
				<-received
				return c.SendString("ok")
			}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = http.NewResponseController(w).Flush() //nolint:errcheck // the test notices
				started <- struct{}{}
				<-received
			}))
			app.Hooks().OnPostShutdown(func(error) error {
				select {
				case <-received:
				default:
					t.Error("the shutdown did not wait for the handler")
				}
				return nil
			})
			client, url := protocolClient(t, true), listenHTTP2(t, app)
			conns := dialed(t, client)
			answered := apptest.DoAsync(t, client, MethodGet, url, nil)
			apptest.Recv(t, started, 5*time.Second, "the handler did not start")
			require.NoError(t, apptest.Recv(t, conns, time.Second, "no connection").Close())
			_ = apptest.Recv(t, answered, 5*time.Second, "the client waits on") //nolint:errcheck // the response may have begun

			for range 3 { // the server may still be about to find out
				time.Sleep(50 * time.Millisecond)
				impatient := protocolClient(t, true)
				impatient.Timeout = time.Second
				require.Equal(t, "no response", exchange(t, impatient, MethodGet, url, nil, nil))
			}
			require.Empty(t, started, "a request was served past the limit")
			time.AfterFunc(200*time.Millisecond, func() { close(received) }) // during the shutdown
		})
	}
}

// Test_Listen_HTTP2_Canceled pins that the context of a net/http handler ends when the client gives up the request. Until
// the handler returns, it counts for the requests that the client can run at once on the connection.
func Test_Listen_HTTP2_Canceled(t *testing.T) {
	t.Parallel()
	app, started, ended := New(), make(chan struct{}), make(chan struct{})
	app.Get("/", http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-r.Context().Done()
		close(ended)
	}))
	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, MethodGet, listenHTTP2(t, app), http.NoBody)
	require.NoError(t, err)
	go func() {
		<-started
		cancel()
	}()
	_, err = protocolClient(t, true).Do(req)
	require.ErrorIs(t, err, context.Canceled)
	apptest.Recv(t, ended, 5*time.Second, "the handler waits on")
}

// closeConn is a connection that runs onClose as it is closed.
type closeConn struct {
	net.Conn
	onClose func()
}

func (c *closeConn) Close() error {
	c.onClose()
	return nil
}

// Test_http2Conn_closeSilent pins that a connection whose client has said something is not closed for its silence, and that one which is
// closed for it serves no request that comes at that moment: its handler would no longer count for Server.MaxConnsPerIP.
func Test_http2Conn_closeSilent(t *testing.T) {
	t.Parallel()
	for name, isLate := range map[string]bool{"in time": false, "as it is closed": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conn, server, isClosed := new(closeConn), New().newHTTP2Server(1), false
			c := newHTTP2Conn(conn)
			server.left.Store(conn, c)
			begin := func() { server.server.ConnState(conn, http.StateActive) }
			conn.onClose = func() {
				isClosed = true
				begin()
			}
			if !isLate {
				begin()
			}
			c.closeSilent()
			require.Equal(t, isLate, isClosed)
			require.Equal(t, !isLate, c.hold())
		})
	}
}

// Test_http2Server_Stopped pins that a connection which negotiates HTTP/2 while the server stops is not kept waiting.
func Test_http2Server_Stopped(t *testing.T) {
	t.Parallel()
	server := New().newHTTP2Server(1)
	server.shutdown()
	conn, other := net.Pipe()
	require.False(t, server.serve(conn))
	require.NoError(t, errors.Join(conn.Close(), other.Close()))
}

// post sends body and returns the answer, or nil if there is none, and whether the connection was used before.
func post(t *testing.T, client *http.Client, url, body string) (*http.Response, bool) {
	t.Helper()
	isReused := false
	ctx := httptrace.WithClientTrace(context.WithoutCancel(t.Context()), // also for a request during the cleanup
		&httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { isReused = info.Reused }})
	req, err := http.NewRequestWithContext(ctx, MethodPost, url, strings.NewReader(body))
	require.NoError(t, err)
	resp, err := client.Do(req)
	if err != nil {
		return nil, isReused
	}
	require.NoError(t, resp.Body.Close())
	return resp, isReused
}

// Test_Listen_HTTP2_OneConnection pins that no answer closes the connection, which the other requests of the client use.
func Test_Listen_HTTP2_OneConnection(t *testing.T) {
	t.Parallel()
	app := New(Config{BodyLimit: 4})
	app.Post("/", func(c Ctx) error { return c.SendString("ok") })
	app.Post("/panic", func(Ctx) error { panic("boom") })
	app.Post("/close", func(c Ctx) error { // as the timeout middleware does
		c.Set(HeaderConnection, "close")
		return c.SendString("ok")
	})
	client, url := protocolClient(t, true), listenHTTP2(t, app)
	for i, tc := range []struct {
		target, body string
		status       int
	}{
		{target: "/", body: "fits", status: StatusOK},
		{target: "/", body: "too long", status: StatusRequestEntityTooLarge},
		{target: "/panic"}, // no response
		{target: "/close", body: "fits", status: StatusOK},
		{target: "/", body: "fits", status: StatusOK},
	} {
		resp, isReused := post(t, client, url+tc.target, tc.body)
		require.Equal(t, i > 0, isReused)
		if tc.status == 0 {
			require.Nil(t, resp)
			continue
		}
		require.NotNil(t, resp)
		require.Equal(t, tc.status, resp.StatusCode)
	}
	app.Hooks().OnPreShutdown(func() error { // nor during a shutdown, while the server still answers
		for range 5 {
			resp, isReused := post(t, client, url+"/", "fits")
			require.NotNil(t, resp)
			require.True(t, isReused)
			time.Sleep(5 * time.Millisecond) // the client can hear of a close after the answer
		}
		return nil
	})
}

// Test_Listen_HTTP2_Shutdown pins that a shutdown lets a request over HTTP/2 finish, does not wait for its connection
// after that, and that the app can serve HTTP/2 again.
func Test_Listen_HTTP2_Shutdown(t *testing.T) {
	t.Parallel()
	app, started := New(), make(chan struct{})
	app.Get("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, 2<<20))  //nolint:errcheck // more than is held in memory, so the client gets it now
		<-r.Context().Done()                 // which ends with the shutdown
		_, _ = io.WriteString(w, "finished") //nolint:errcheck // the client reads it
	}))
	for range 2 {
		addrs, served, answered := make(chan string, 1), make(chan error, 1), make(chan string, 1)
		ctx, cancel := context.WithCancel(t.Context())
		config := http2Config(addrs)
		config.GracefulContext = ctx
		go func() { served <- app.Listen("127.0.0.1:0", config) }()
		url := "https://" + apptest.Recv(t, addrs, 5*time.Second, "the server did not start")
		go func() {
			resp, err := protocolClient(t, true).Get(url) //nolint:noctx // the client has a timeout
			if err != nil {
				answered <- err.Error()
				return
			}
			started <- struct{}{}
			answered <- strings.TrimLeft(apptest.Body(t, resp), "\x00")
		}()
		apptest.Recv(t, started, 5*time.Second, "the response did not begin")
		cancel()
		require.Equal(t, "finished", apptest.Recv(t, answered, 5*time.Second, "the request was not answered"))
		require.NoError(t, apptest.Recv(t, served, 5*time.Second, "the shutdown did not end"))
	}
}

// Test_offerHTTP2 pins which protocols a TLS config offers with HTTP2: "h2" ahead of the others, and "http/1.1" too,
// which a client that offers it alone is refused without.
func Test_offerHTTP2(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ has, want []string }{
		{want: []string{"h2", "http/1.1"}},
		{has: []string{"http/1.1", "acme-tls/1"}, want: []string{"h2", "http/1.1", "acme-tls/1"}},
		{has: []string{"acme-tls/1"}, want: []string{"h2", "http/1.1", "acme-tls/1"}},
		{has: []string{"http/1.1", "h2"}, want: []string{"http/1.1", "h2"}}, // the order is the application's
	} {
		has := slices.Clone(tc.has)
		config := &tls.Config{NextProtos: has}
		offerHTTP2(config)
		require.Equal(t, tc.want, config.NextProtos)
		withdrawHTTP2(config)
		require.NotContains(t, config.NextProtos, "h2")
		require.Equal(t, tc.has, has, "a clone of the config shares the slice")
	}
}

// Test_Listen_DropEndsTheConnection pins that the requests a client has sent behind a dropped one are not run, and that over HTTP/2
// only the request is dropped.
func Test_Listen_DropEndsTheConnection(t *testing.T) {
	t.Parallel()
	app, ran := New(), make(chan struct{}, 2)
	app.Get("/", func(c Ctx) error { return c.Drop() })
	app.Get("/next", func(c Ctx) error {
		ran <- struct{}{}
		return c.SendString("next")
	})
	const host = " HTTP/1.1\r\nHost: example.com\r\n\r\n"
	_, after := rawExchange(t, startRawServer(t, app), "GET /"+host+"GET /next"+host, 0)
	require.Equal(t, connClosed, after)
	require.NoError(t, app.Shutdown()) // waits for the connection
	require.Empty(t, ran)

	client, url := protocolClient(t, true), listenHTTP2(t, app)
	_, isReused := post(t, client, url+"/missing", "")
	require.False(t, isReused)
	require.Equal(t, "no response", exchange(t, client, MethodGet, url, nil, nil))
	_, isReused = post(t, client, url+"/missing", "")
	require.True(t, isReused)
}
