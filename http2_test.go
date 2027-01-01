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
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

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
		return c.Next()
	})
	app.Get("/text/:id", func(c Ctx) error {
		c.Append("X-List", "a", "b")
		c.Set("X-Spaced", " in between ") // white space around a value is none of it, and HTTP/2 does not allow any
		c.Cookie(&Cookie{Name: "a", Value: "1"})
		c.Cookie(&Cookie{Name: "b", Value: "2"})
		return c.SendString(strings.Join([]string{c.Params("id"), c.Query("q"), c.Get("X-In"), c.Scheme(), c.IP(), c.OriginalURL()}, " "))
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
		return c.Status(StatusNoContent).SendStream(r) // which the server does not read, as there is no body
	})
	app.Get("/end", func(c Ctx) error {
		defer c.End() //nolint:errcheck // the client reads the answer
		return errors.Join(c.SendString("ended"), errors.New("the ErrorHandler comes too late"))
	})
	app.Get("/end/cut", func(c Ctx) error {
		body := io.MultiReader(strings.NewReader("cut "), iotest.ErrReader(io.ErrUnexpectedEOF))
		return errors.Join(c.SendStream(body), c.End())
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
		{method: MethodGet, target: "/text/7?q=a%20b", header: http.Header{"X-In": {" in "}}},
		{method: MethodHead, target: "/text/7"},
		{method: MethodGet, target: "/a/%2e%2e/text/a%2Fb"},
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
		{method: MethodGet, target: "/end/timed"},
		{method: MethodGet, target: "/moved"},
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
	getOnly := New(Config{GETOnly: true, DisableDefaultDate: true})
	getOnly.Get("/", func(c Ctx) error { return c.SendString("ok") })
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

	url = listenHTTP2(t, getOnly)
	for _, method := range []string{MethodGet, MethodPost} {
		require.Equal(t, exchange(t, protocolClient(t, false), method, url, nil, nil), exchange(t, client, method, url, nil, nil))
	}
}

// Test_Listen_HTTP2_End pins that the client gets the response of c.End while the handler goes on, for as long as it may.
func Test_Listen_HTTP2_End(t *testing.T) {
	t.Parallel()
	const writeTimeout = time.Second
	app, received := New(Config{WriteTimeout: writeTimeout}), make(chan struct{})
	app.Get("/", func(c Ctx) error {
		err := errors.Join(c.SendString("ended"), c.End())
		<-received
		return err
	})
	resp, err := protocolClient(t, true).Get(listenHTTP2(t, app)) //nolint:noctx // the client has a timeout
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

// Test_answerHTTP2_Malformed pins that a request whose host or length is missing, invalid or ambiguous is refused, as over
// HTTP/1.1. net/http's client does not send one.
func Test_answerHTTP2_Malformed(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/", func(c Ctx) error { return c.SendString("ok") })
	app.Handler() // builds the routes
	for name, tc := range map[string]struct {
		header http.Header
		host   string
		want   int
	}{
		"no host":                    {want: StatusBadRequest},
		"host":                       {host: "a.com", want: StatusOK},
		"same host twice":            {host: "a.com", header: http.Header{"Host": {"A.com"}}, want: StatusOK},
		"another host":               {host: "a.com", header: http.Header{"Host": {"b.com"}}, want: StatusBadRequest},
		"two host fields":            {host: "a.com", header: http.Header{"Host": {"a.com", "b.com"}}, want: StatusBadRequest},
		"length":                     {host: "a.com", header: http.Header{"Content-Length": {"0"}}, want: StatusOK},
		"two lengths":                {host: "a.com", header: http.Header{"Content-Length": {"0", "5"}}, want: StatusBadRequest},
		"a length that is no number": {host: "a.com", header: http.Header{"Content-Length": {"abc"}}, want: StatusBadRequest},
		"a length with a sign":       {host: "a.com", header: http.Header{"Content-Length": {"+5"}}, want: StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conn, other := net.Pipe()
			w, r := httptest.NewRecorder(), httptest.NewRequest(MethodGet, "/", http.NoBody)
			r.Host = tc.host
			if tc.header != nil {
				r.Header = tc.header
			}
			app.answerHTTP2(app.newHTTP2Server(), w, r.WithContext(context.WithValue(t.Context(), http2ConnKey{}, conn)))
			require.Equal(t, tc.want, w.Code)
			require.NoError(t, errors.Join(conn.Close(), other.Close()))
		})
	}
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

// Test_http2Server_Stopped pins that a connection which negotiates HTTP/2 while the server stops is not kept waiting.
func Test_http2Server_Stopped(t *testing.T) {
	t.Parallel()
	server := New().newHTTP2Server()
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
