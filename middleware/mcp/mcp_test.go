package mcp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp/fasthttputil"
)

type greetIn struct {
	Name string `json:"name"`
}

type greetOut struct {
	Greeting string `json:"greeting"`
}

// endpoint is the URL a test's client reaches its server at, whatever the server's listener.
const endpoint = "http://mcp.test/"

// serve serves app on fasthttp's server, over an in-memory listener, until the test ends, and returns the listener
// and an HTTP client whose every request reaches it. The client's idle connections are closed before the server
// shuts down, which would otherwise wait for a connection it accepted less than five seconds before.
func serve(t *testing.T, app *fiber.App) (*fasthttputil.InmemoryListener, *http.Client) {
	t.Helper()
	ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})
	dial := func(context.Context, string, string) (net.Conn, error) { return ln.Dial() }
	client := &http.Client{Transport: &http.Transport{DialContext: dial}}
	t.Cleanup(client.CloseIdleConnections)
	return ln, client
}

// connect opens a session of an MCP client on the server client reaches, closed when the test ends, before the
// server shuts down, whatever assertion failed. A client with standalone also opens the standalone stream of its
// session, which a server with sessions holds open.
func connect(t *testing.T, client *http.Client, standalone bool) *mcp.ClientSession {
	t.Helper()
	transport := &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: client, DisableStandaloneSSE: !standalone}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil).Connect(context.Background(), transport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, session.Close()) })
	return session
}

// resultText returns the text a failed tool result carries.
func resultText(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	require.Len(t, result.Content, 1)
	text, ok := result.Content[0].(*mcp.TextContent)
	require.True(t, ok, "the result carries %T", result.Content[0])
	return text.Text
}

// serveTools serves, behind a middleware that stores in the request's Locals which request it is,
// the one that opens the session or one that calls a tool, a server with a tool that reads that
// and one that fails, and returns a client's session on it.
func serveTools(t *testing.T, stateless bool) *mcp.ClientSession {
	t.Helper()
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		user := "caller"
		if bytes.Contains(c.Body(), []byte(`"initialize"`)) {
			user = "opener"
		}
		c.Locals("user", user)
		return c.Next()
	})
	srv := New(Config{Name: "greet-server", Version: "1.2.3", Stateless: stateless})
	Tool(srv, "greet", "Greets someone", func(_ context.Context, c fiber.Ctx, in greetIn) (greetOut, error) {
		user, ok := c.Locals("user").(string)
		if !ok {
			return greetOut{}, errors.New("no user in the request")
		}
		return greetOut{Greeting: "hi " + in.Name + " from " + user}, nil
	})
	Tool(srv, "fail", "Always fails", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) {
		return struct{}{}, errors.New("boom")
	})
	app.Use(srv.Handler())
	_, client := serve(t, app)
	return connect(t, client, true)
}

func Test_Server_Tools(t *testing.T) {
	t.Parallel()
	for _, stateless := range []bool{false, true} {
		t.Run(strconv.FormatBool(stateless), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			session := serveTools(t, stateless)
			require.Equal(t, "greet-server", session.InitializeResult().ServerInfo.Name)
			require.Equal(t, "1.2.3", session.InitializeResult().ServerInfo.Version)

			tools, err := session.ListTools(ctx, nil)
			require.NoError(t, err)
			names := make([]string, len(tools.Tools))
			for i, tool := range tools.Tools {
				names[i] = tool.Name
			}
			require.ElementsMatch(t, []string{"greet", "fail"}, names)
			for _, tool := range tools.Tools {
				if tool.Name == "greet" {
					require.Equal(t, "Greets someone", tool.Description)
				}
			}

			result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "greet", Arguments: map[string]any{"name": "fiber"}})
			require.NoError(t, err)
			require.False(t, result.IsError)
			require.Equal(t, map[string]any{"greeting": "hi fiber from caller"}, result.StructuredContent)

			result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "fail"})
			require.NoError(t, err)
			require.True(t, result.IsError)

			result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "greet", Arguments: map[string]any{"name": 42}})
			require.NoError(t, err)
			require.True(t, result.IsError)
		})
	}
}

func Test_New_Identity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		wantName string
		wantVer  string
		config   Config
	}{
		{name: "default config", wantName: ConfigDefault.Name, wantVer: ConfigDefault.Version},
		{name: "empty identity", config: Config{Stateless: true}, wantName: ConfigDefault.Name, wantVer: ConfigDefault.Version},
		{name: "explicit identity", wantName: "named", wantVer: "1.2.3", config: Config{Name: "named", Version: "1.2.3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := New(tc.config)
			Tool(server, "ping", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
			app := fiber.New()
			app.Use(server.Handler())
			_, client := serve(t, app)
			session := connect(t, client, true)
			require.Equal(t, tc.wantName, session.InitializeResult().ServerInfo.Name)
			require.Equal(t, tc.wantVer, session.InitializeResult().ServerInfo.Version)
		})
	}
}

func Test_ConfigDefault_Durations(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		config      Config
		wantSession time.Duration
		wantStream  time.Duration
	}{
		{name: "zero", wantSession: ConfigDefault.SessionTimeout, wantStream: ConfigDefault.StreamKeepAlive},
		{name: "explicit", config: Config{SessionTimeout: time.Hour, StreamKeepAlive: time.Second}, wantSession: time.Hour, wantStream: time.Second},
		{name: "negative", config: Config{SessionTimeout: -1, StreamKeepAlive: -1}, wantSession: -1, wantStream: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := configDefault(tc.config)
			require.Equal(t, tc.wantSession, cfg.SessionTimeout)
			require.Equal(t, tc.wantStream, cfg.StreamKeepAlive)
		})
	}
	require.Equal(t, 5*time.Minute, ConfigDefault.SessionTimeout)
	require.Equal(t, 30*time.Second, ConfigDefault.StreamKeepAlive)
}

func Test_New_JSONResponse(t *testing.T) {
	t.Parallel()
	server := New(Config{Stateless: true, JSONResponse: true})
	Tool(server, "ping", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
	app := fiber.New()
	app.Use(server.Handler())
	req := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	req.Header.Set(fiber.HeaderAccept, fiber.MIMEApplicationJSON+", "+fiber.MIMETextEventStream)
	resp := apptest.Expect(t, app, req, fiber.StatusOK)
	require.Equal(t, fiber.MIMEApplicationJSON, resp.Header.Get(fiber.HeaderContentType))
	require.Contains(t, apptest.Body(t, resp), "ping")
}

// Test_New_SessionTimeout closes a session that receives no request for SessionTimeout, whose client is then
// answered with 404: a client that never deletes its session leaves nothing behind for long.
func Test_New_SessionTimeout(t *testing.T) {
	t.Parallel()
	srv := New(Config{SessionTimeout: 50 * time.Millisecond})
	app := fiber.New()
	app.Use(srv.Handler())
	_, client := serve(t, app)
	transport := &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: client, DisableStandaloneSSE: true}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil).Connect(context.Background(), transport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() }) //nolint:errcheck // the server closed the session, which the DELETE then finds gone
	// Each ping is a request, which restarts the timeout: they come further apart than it.
	require.Eventually(t, func() bool { return session.Ping(context.Background(), nil) != nil }, 5*time.Second, 100*time.Millisecond,
		"an idle session was not closed")
}

func Test_RequestIndex_WaitsForCalls(t *testing.T) {
	t.Parallel()
	index := requestIndex{m: map[uintptr]*requestEntry{}}
	header := http.Header{}
	entry := &requestEntry{}
	index.begin(header, entry)
	_, ok := index.take(nil)
	require.False(t, ok, "take answered a nil header")

	first, ok := index.take(header)
	require.True(t, ok)
	second, ok := index.take(header)
	require.True(t, ok)
	first.calls.Done()

	ended := make(chan struct{})
	go func() {
		index.end(header, entry)
		close(ended)
	}()
	select {
	case <-ended:
		t.Fatal("end returned while a call taken on the entry is still running")
	case <-time.After(50 * time.Millisecond):
	}
	second.calls.Done()
	apptest.Recv(t, ended, time.Second, "end did not return once every call taken on the entry returned")

	_, ok = index.take(header)
	require.False(t, ok, "take answered a header whose request ended")
}

func Benchmark_MCP_ToolCall(b *testing.B) {
	app := toolCallApp()
	b.ReportAllocs()
	for b.Loop() {
		callTool(b, app)
	}
}

func Benchmark_MCP_ToolCall_Parallel(b *testing.B) {
	app := toolCallApp()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			callTool(b, app)
		}
	})
}

// callTool sends through app a request that calls its tool and reads the answer. The request is
// built per call, since its body can be read once.
func callTool(b *testing.B, app *fiber.App) {
	b.Helper()
	req := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ping","arguments":{}}}`))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	req.Header.Set(fiber.HeaderAccept, fiber.MIMEApplicationJSON+", "+fiber.MIMETextEventStream)
	resp, err := app.Test(req)
	require.NoError(b, err)
	require.Equal(b, fiber.StatusOK, resp.StatusCode)
	require.Contains(b, apptest.Body(b, resp), `"result"`)
}

// toolCallApp serves one tool on a stateless server that answers with JSON.
func toolCallApp() *fiber.App {
	server := New(Config{Stateless: true, JSONResponse: true})
	Tool(server, "ping", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
	app := fiber.New()
	app.Use(server.Handler())
	return app
}

// Test_Tool_Cancel checks that the SDK cancels the context of a tool when the client cancels the call.
func Test_Tool_Cancel(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	seen := make(chan error, 1)
	server := New()
	Tool(server, "wait", "Waits until canceled", func(ctx context.Context, _ fiber.Ctx, _ struct{}) (struct{}, error) {
		close(started)
		<-ctx.Done()
		seen <- ctx.Err()
		return struct{}{}, ctx.Err()
	})
	app := fiber.New()
	app.Use(server.Handler())
	_, client := serve(t, app)
	session := connect(t, client, true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-started
		cancel()
	}()
	_, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "wait"})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, context.Canceled, apptest.Recv(t, seen, time.Second, "the SDK did not cancel the tool's context"))
}

// Test_Tool_CallCtx runs a call once the handlers in front of the MCP handler have returned from the request that
// carried it: the request is a batch, which a request without Mcp-Protocol-Version, of the 2025-03-26 protocol, may
// carry, and its other call is answered first, which starts the response stream and lets the handler return while
// the SDK goes on with the call. The call's Fiber context is its own, so it holds what the request held when it
// reached the handler, whatever the handlers in front then do with the request's; -race reports a read of that one.
func Test_Tool_CallCtx(t *testing.T) {
	t.Parallel()
	type traceKey struct{}
	returned := make(chan struct{})
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("user", "alice")
		c.SetContext(context.WithValue(c.Context(), traceKey{}, "trace-1"))
		err := c.Next()
		c.Locals("user", nil) // as a middleware that takes back what it lent the handler
		if c.Get("X-Batch") != "" {
			close(returned)
		}
		return err
	})
	srv := New()
	Tool(srv, "first", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
	Tool(srv, "later", "", func(_ context.Context, c fiber.Ctx, _ struct{}) (greetOut, error) {
		select {
		case <-returned:
		case <-time.After(5 * time.Second):
			return greetOut{}, errors.New("the handler did not return before the call")
		}
		return greetOut{Greeting: fmt.Sprint(c.Locals("user"), " ", c.Get("X-Batch"), " ", c.Context().Value(traceKey{}), " ", c.Method())}, nil
	})
	app.Use(srv.Handler())
	_, client := serve(t, app)
	session := connect(t, client, false)

	body := `[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"later","arguments":{}}},` +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"first","arguments":{}}}]`
	req, err := http.NewRequestWithContext(context.Background(), fiber.MethodPost, endpoint, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	req.Header.Set(fiber.HeaderAccept, fiber.MIMEApplicationJSON+", "+fiber.MIMETextEventStream)
	req.Header.Set("Mcp-Session-Id", session.ID())
	req.Header.Set("X-Batch", "1")
	resp, err := client.Do(req)
	require.NoError(t, err)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Contains(t, apptest.Body(t, resp), "alice 1 trace-1 POST")
}

// Test_Tool_Panic answers the call of a tool that panics with a failed tool result, which tells no more than that, as
// the response to a request whose handler panicked does, rather than let the panic end the process from the SDK's
// goroutine, and goes on serving.
func Test_Tool_Panic(t *testing.T) {
	t.Parallel()
	srv := New()
	Tool(srv, "boom", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { panic("secret detail") })
	Tool(srv, "ping", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
	app := fiber.New()
	app.Use(srv.Handler())
	_, client := serve(t, app)
	session := connect(t, client, false)

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "boom"})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Equal(t, errToolPanicked.Error(), resultText(t, result))

	result, err = session.CallTool(context.Background(), &mcp.CallToolParams{Name: "ping"})
	require.NoError(t, err)
	require.False(t, result.IsError)
}

// Test_Tool_NoRequest answers with ErrNoContext a call over another transport connected through Server.MCP, which
// hands a tool no request.
func Test_Tool_NoRequest(t *testing.T) {
	t.Parallel()
	srv := New()
	Tool(srv, "ping", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := srv.MCP().Connect(context.Background(), serverTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, serverSession.Close()) })
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil).Connect(context.Background(), clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, session.Close()) })

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "ping"})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Equal(t, ErrNoContext.Error(), resultText(t, result))
}

// Test_Handler_ClientGone ends the standalone stream of a client that left without a DELETE, so that its session can
// open another. fasthttp notices a client only on a write, which the comment an idle stream carries makes, where
// net/http's server notices it reading the connection; until then the stream would hold a goroutine, the request and
// its connection, and the session, which has one standalone stream, could open none.
func Test_Handler_ClientGone(t *testing.T) {
	t.Parallel()
	srv := New(Config{StreamKeepAlive: 10 * time.Millisecond})
	app := fiber.New()
	app.Use(srv.Handler())
	ln, client := serve(t, app)
	session := connect(t, client, false)
	request := "GET / HTTP/1.1\r\nHost: mcp.test\r\nAccept: text/event-stream\r\nMcp-Session-Id: " + session.ID() + "\r\n\r\n"

	conn := apptest.Dial(t, ln)
	_, err := io.WriteString(conn, request)
	require.NoError(t, err)
	stream := bufio.NewReader(conn)
	status, err := stream.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "HTTP/1.1 200 OK\r\n", status)
	for line := ""; line != ":\n"; { // the comment of an idle stream, which a client ignores
		line, err = stream.ReadString('\n')
		require.NoError(t, err)
	}
	require.NoError(t, conn.Close()) // the client leaves without a DELETE

	// Until the stream ends, the session's next one is refused with 409.
	opens := func() bool {
		next, dialErr := ln.Dial()
		if dialErr != nil {
			return false
		}
		defer func() { _ = next.Close() }() //nolint:errcheck // the stream it opened ends as the server notices
		if _, writeErr := io.WriteString(next, request); writeErr != nil {
			return false
		}
		status, readErr := bufio.NewReader(next).ReadString('\n')
		return readErr == nil && status == "HTTP/1.1 200 OK\r\n"
	}
	require.Eventually(t, opens, 5*time.Second, 20*time.Millisecond, "the stream of a client that left did not end")
}

// bearer sends each request with a bearer token.
type bearer struct {
	base  http.RoundTripper
	token string
}

func (b *bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set(fiber.HeaderAuthorization, "Bearer "+b.token)
	return b.base.RoundTrip(r) //nolint:wrapcheck // the transport's own
}

// Test_Handler_SessionUser ties a session to the user who opened it when the SDK's own bearer authentication, mounted
// with adaptor.HTTPMiddleware, authenticates the requests, as the docs say: another user's request on it is refused.
func Test_Handler_SessionUser(t *testing.T) {
	t.Parallel()
	verify := func(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		return &auth.TokenInfo{UserID: token, Expiration: time.Now().Add(time.Hour)}, nil
	}
	srv := New()
	Tool(srv, "ping", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
	app := fiber.New()
	app.Use(adaptor.HTTPMiddleware(auth.RequireBearerToken(verify, nil)))
	app.Use(srv.Handler())
	_, client := serve(t, app)
	session := connect(t, &http.Client{Transport: &bearer{base: client.Transport, token: "alice"}}, false)
	_, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "ping"})
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(context.Background(), fiber.MethodPost, endpoint, strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"ping"}`))
	require.NoError(t, err)
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	req.Header.Set(fiber.HeaderAccept, fiber.MIMEApplicationJSON+", "+fiber.MIMETextEventStream)
	req.Header.Set("Mcp-Session-Id", session.ID())
	resp, err := (&http.Client{Transport: &bearer{base: client.Transport, token: "mallory"}}).Do(req)
	require.NoError(t, err)
	require.Equal(t, fiber.StatusForbidden, resp.StatusCode)
	require.NoError(t, resp.Body.Close())
}
