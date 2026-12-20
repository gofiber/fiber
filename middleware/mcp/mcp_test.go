package mcp

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/loggertest"
	"github.com/gofiber/fiber/v3/internal/tlstest"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/utils/v2"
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

// endpoint is the URL that test clients use to reach the server, whatever listener the server has.
const endpoint = "http://mcp.test/"

// serve runs app on fasthttp's server over an in-memory listener until the test ends. It returns the listener and an
// HTTP client whose requests all go to that server. The client's idle connections are closed before the server shuts
// down, because shutdown would otherwise wait for any connection accepted less than five seconds earlier.
func serve(t *testing.T, app *fiber.App) (*fasthttputil.InmemoryListener, *http.Client) {
	t.Helper()
	ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})
	dial := func(context.Context, string, string) (net.Conn, error) { return ln.Dial() }
	client := &http.Client{Transport: &http.Transport{DialContext: dial}}
	t.Cleanup(client.CloseIdleConnections)
	return ln, client
}

// oldProtocol is the last protocol revision with sessions. A client on it opens one.
const oldProtocol = "2025-11-25"

// connect opens an MCP client session, on the old protocol, against the server that client reaches. The session is
// closed when the test ends, before the server shuts down, even if an assertion failed. If standalone is true, the
// client also opens its session's standalone stream, which a server with sessions holds open.
func connect(t *testing.T, client *http.Client, standalone bool) *mcp.ClientSession {
	t.Helper()
	return connectAs(t, client, oldProtocol, standalone)
}

// connectNew is connect for a client on the newest protocol, which has no sessions.
func connectNew(t *testing.T, client *http.Client) *mcp.ClientSession {
	t.Helper()
	return connectAs(t, client, "", false)
}

// connectAs is connect for a client that asks for the given protocol version, or for the newest if it is empty.
func connectAs(t *testing.T, client *http.Client, version string, standalone bool) *mcp.ClientSession {
	t.Helper()
	transport := &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: client, DisableStandaloneSSE: !standalone}
	options := &mcp.ClientSessionOptions{ProtocolVersion: version}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil).Connect(context.Background(), transport, options)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, session.Close()) })
	return session
}

// resultText returns the text of a failed tool result.
func resultText(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	require.Len(t, result.Content, 1)
	text, ok := result.Content[0].(*mcp.TextContent)
	require.True(t, ok, "the result carries %T", result.Content[0])
	return text.Text
}

// serveTools serves a server with two tools: one reads a Local and one always fails. A middleware in front stores in
// the request's Locals whether the request opens the session or calls a tool. serveTools returns the session of a
// client that asks for the given protocol version, or for the newest if it is empty.
func serveTools(t *testing.T, stateless bool, version string) *mcp.ClientSession {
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
	srv := New(Config{Name: "greet-server", Version: "1.2.3", Transport: mcp.StreamableHTTPOptions{Stateless: stateless}})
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
	return connectAs(t, client, version, version != "")
}

func Test_Server_Tools(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		version   string
		stateless bool
	}{
		{name: "old client in a session", version: oldProtocol},
		{name: "new client"},
		{name: "old client on a stateless server", version: oldProtocol, stateless: true},
		{name: "new client on a stateless server", stateless: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			session := serveTools(t, tc.stateless, tc.version)
			require.Equal(t, cmp.Or(tc.version, statelessProtocol), session.InitializeResult().ProtocolVersion)
			require.Equal(t, !tc.stateless && tc.version != "", session.ID() != "", "only an old client of a server with sessions has one")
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
		{name: "empty identity", config: Config{Transport: mcp.StreamableHTTPOptions{Stateless: true}}, wantName: ConfigDefault.Name, wantVer: ConfigDefault.Version},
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
		{name: "zero", wantSession: 5 * time.Minute, wantStream: 30 * time.Second},
		{name: "explicit", config: durations(time.Hour, time.Second), wantSession: time.Hour, wantStream: time.Second},
		{name: "negative", config: durations(-1, -1), wantSession: -1, wantStream: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := configDefault(tc.config)
			require.Equal(t, tc.wantSession, cfg.Transport.SessionTimeout)
			require.Equal(t, tc.wantStream, cfg.Transport.StreamKeepAlive)
		})
	}
	require.Equal(t, 5*time.Minute, ConfigDefault.Transport.SessionTimeout)
	require.Equal(t, 30*time.Second, ConfigDefault.Transport.StreamKeepAlive)
}

// durations returns a Config whose transport options have the two durations.
func durations(session, stream time.Duration) Config {
	return Config{Transport: mcp.StreamableHTTPOptions{SessionTimeout: session, StreamKeepAlive: stream}}
}

// Test_New_Server checks that the middleware serves an SDK server the app built, with options only the SDK takes,
// and registers tools on it.
func Test_New_Server(t *testing.T) {
	t.Parallel()
	own := mcp.NewServer(&mcp.Implementation{Name: "own", Version: "9.9.9"}, &mcp.ServerOptions{Instructions: "be kind"})
	srv := New(Config{Server: own, Name: "not used"})
	require.Same(t, own, srv.MCP())
	Tool(srv, "ping", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
	app := fiber.New()
	app.Use(srv.Handler())
	_, client := serve(t, app)
	session := connect(t, client, false)
	require.Equal(t, "own", session.InitializeResult().ServerInfo.Name)
	require.Equal(t, "be kind", session.InitializeResult().Instructions)
	tools, err := session.ListTools(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, tools.Tools, 1)
	require.Equal(t, "ping", tools.Tools[0].Name)
}

// Test_New_Transport checks that the SDK gets the transport options: a body over MaxRequestBodyBytes is refused.
func Test_New_Transport(t *testing.T) {
	t.Parallel()
	srv := New(Config{Transport: mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: 16}})
	Tool(srv, "ping", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
	app := fiber.New()
	app.Use(srv.Handler())
	apptest.Expect(t, app, callRequest("/", "ping"), fiber.StatusRequestEntityTooLarge)
}

func Test_New_JSONResponse(t *testing.T) {
	t.Parallel()
	server := New(Config{Transport: mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}})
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

// Test_New_SessionTimeout checks that a session with no request for SessionTimeout is closed and that its client
// then gets a 404, so a client that never deletes its session does not leave it behind for long.
func Test_New_SessionTimeout(t *testing.T) {
	t.Parallel()
	srv := New(durations(50*time.Millisecond, 0))
	app := fiber.New()
	app.Use(srv.Handler())
	_, client := serve(t, app)
	// The client must be on the old protocol to open a session. One on the newest has no session to close and no ping.
	transport := &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: client, DisableStandaloneSSE: true}
	options := &mcp.ClientSessionOptions{ProtocolVersion: oldProtocol}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil).Connect(context.Background(), transport, options)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() }) //nolint:errcheck // the server closed the session, which the DELETE then finds gone
	require.NotEmpty(t, session.ID())
	require.NoError(t, session.Ping(context.Background(), nil), "the session does not answer a ping while it is open")
	// Each ping is a request and restarts the timeout, so the pings are spaced further apart than the timeout.
	require.Eventually(t, func() bool { return session.Ping(context.Background(), nil) != nil }, 5*time.Second, 100*time.Millisecond,
		"an idle session was not closed")
}

func Test_RequestIndex_WaitsForCalls(t *testing.T) {
	t.Parallel()
	index := requestIndex{m: map[string]*requestEntry{}}
	entry := &requestEntry{}
	id := index.begin(entry)
	require.NotEmpty(t, id)
	_, ok := index.take("")
	require.False(t, ok, "take answered a request with no name")
	other := index.begin(&requestEntry{})
	require.NotEqual(t, id, other)

	first, ok := index.take(id)
	require.True(t, ok)
	require.Same(t, entry, first)
	require.True(t, index.hold(entry))
	first.calls.Done()

	ended := make(chan struct{})
	go func() {
		index.end(id, entry)
		close(ended)
	}()
	select {
	case <-ended:
		t.Fatal("end returned while a call taken on the entry is still running")
	case <-time.After(50 * time.Millisecond):
	}
	entry.calls.Done()
	apptest.Recv(t, ended, time.Second, "end did not return once every call taken on the entry returned")

	_, ok = index.take(id)
	require.False(t, ok, "take answered a request that ended")
	require.False(t, index.hold(entry), "hold counted a call on a request that ended")
}

func Test_IsStateless(t *testing.T) {
	t.Parallel()
	for version, want := range map[string]bool{
		statelessProtocol:            true,
		"2027-01-15":                 true,
		oldProtocol:                  false,
		"":                           false,
		"latest":                     false,
		"unreleased":                 false,
		statelessProtocol + "-draft": false,
	} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, want, isStateless(version))
		})
	}
}

// Test_Handler_BothProtocols checks that one mount serves a client on the newest protocol without a session and a
// client on the old one in a session, and that a tool gets the request that carried its call either way.
func Test_Handler_BothProtocols(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("version", c.Get(protocolHeader))
		return c.Next()
	})
	srv := New()
	Tool(srv, "request", "", func(_ context.Context, c fiber.Ctx, _ struct{}) (greetOut, error) {
		return greetOut{Greeting: fmt.Sprint("version=", c.Locals("version"), " session=", c.Get(sessionHeader), " name=", c.Get(requestHeader))}, nil
	})
	app.Use(srv.Handler())
	_, client := serve(t, app)

	newest := connectNew(t, client)
	require.Equal(t, statelessProtocol, newest.InitializeResult().ProtocolVersion)
	require.Empty(t, newest.ID())
	result, err := newest.CallTool(context.Background(), &mcp.CallToolParams{Name: "request"})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"greeting": "version=" + statelessProtocol + " session= name="}, result.StructuredContent)

	// A client on the newest protocol has no stream to open and no session to end.
	for _, method := range []string{fiber.MethodGet, fiber.MethodDelete} {
		req := httptest.NewRequest(method, "/", http.NoBody)
		req.Header.Set(protocolHeader, statelessProtocol)
		require.Equal(t, fiber.MethodPost, apptest.Expect(t, app, req, fiber.StatusMethodNotAllowed).Header.Get(fiber.HeaderAllow))
	}

	older := connect(t, client, true)
	require.Equal(t, oldProtocol, older.InitializeResult().ProtocolVersion)
	require.NotEmpty(t, older.ID())
	result, err = older.CallTool(context.Background(), &mcp.CallToolParams{Name: "request"})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"greeting": "version=" + oldProtocol + " session=" + older.ID() + " name="}, result.StructuredContent)
}

// Test_Handler_Stateless checks that a stateless server keeps no session: a client on the old protocol gets none,
// and the methods that act on a session are refused.
func Test_Handler_Stateless(t *testing.T) {
	t.Parallel()
	srv := New(Config{Transport: mcp.StreamableHTTPOptions{Stateless: true}})
	Tool(srv, "ping", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
	app := fiber.New()
	app.Use(srv.Handler())
	apptest.Expect(t, app, "/", fiber.StatusMethodNotAllowed)
	apptest.Expect(t, app, httptest.NewRequest(fiber.MethodDelete, "/", http.NoBody), fiber.StatusMethodNotAllowed)
	_, client := serve(t, app)
	session := connect(t, client, false)
	require.Empty(t, session.ID())
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "ping"})
	require.NoError(t, err)
	require.False(t, result.IsError)
}

// Test_Tool_RequestName checks that a client cannot name the request of a call. Only the middleware names requests,
// so a call still finds its own request when the client sends a name. Without a session the name is dropped, and in a
// session it is replaced. A tool does not see the header either way. The same holds in an app that does not normalize
// header names: such an app treats the header in another case as a different header, but net/http treats it as the
// same one.
func Test_Tool_RequestName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		header    string
		stateless bool
		asSent    bool
	}{
		{name: "in a session", header: requestHeader},
		{name: "without a session", header: requestHeader, stateless: true},
		{name: "in a session, in another case", header: "x-fiber-mcp-request", asSent: true},
		{name: "without a session, in another case", header: "X-FIBER-MCP-REQUEST", stateless: true, asSent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := New(Config{Transport: mcp.StreamableHTTPOptions{Stateless: tc.stateless, JSONResponse: true}})
			Tool(srv, "name", "", func(_ context.Context, c fiber.Ctx, _ struct{}) (greetOut, error) {
				return greetOut{Greeting: "name=" + c.Get(requestHeader)}, nil
			})
			app := fiber.New(fiber.Config{DisableHeaderNormalizing: tc.asSent})
			app.Use(srv.Handler())
			_, client := serve(t, app)
			session := connect(t, client, false)

			req, err := http.NewRequestWithContext(context.Background(), fiber.MethodPost, endpoint, callRequest("/", "name").Body)
			require.NoError(t, err)
			req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
			req.Header.Set(fiber.HeaderAccept, fiber.MIMEApplicationJSON+", "+fiber.MIMETextEventStream)
			req.Header.Set(protocolHeader, oldProtocol)
			req.Header[tc.header] = []string{"1"} // set directly, because Set would change the name's case
			if id := session.ID(); id != "" {
				req.Header.Set(sessionHeader, id)
			}
			resp, err := client.Do(req)
			require.NoError(t, err)
			require.Equal(t, fiber.StatusOK, resp.StatusCode)
			require.Contains(t, apptest.Body(t, resp), `{"greeting":"name="}`)
		})
	}
}

// Test_Tool_ClientGone checks that a tool's ctx is canceled when its client, on the newest protocol, abandons the call
// by closing the request. fasthttp notices that when a write fails, and the comment that keeps the stream alive is
// such a write.
func Test_Tool_ClientGone(t *testing.T) {
	t.Parallel()
	started, ended := make(chan struct{}), make(chan error, 1)
	srv := New(durations(0, 20*time.Millisecond))
	Tool(srv, "wait", "", func(ctx context.Context, c fiber.Ctx, _ struct{}) (struct{}, error) {
		close(started)
		select {
		case <-ctx.Done():
			ended <- c.Context().Err()
		case <-time.After(10 * time.Second):
			ended <- errors.New("the call was not canceled")
		}
		return struct{}{}, ctx.Err()
	})
	app := fiber.New()
	app.Use(srv.Handler())
	_, client := serve(t, app)
	session := connectNew(t, client)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()
	_, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "wait"})
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, apptest.Recv(t, ended, 5*time.Second, "the tool did not return"), context.Canceled)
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

// callTool sends a request through app that calls its tool, and reads the answer. The request is built for each call
// because its body can be read only once.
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

// callRequest returns a request to target that calls the tool called name with no arguments. The benchmarks build
// their own request to avoid allocating this body.
func callRequest(target, name string) *http.Request {
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":{}}}`
	req := httptest.NewRequest(fiber.MethodPost, target, strings.NewReader(body))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	req.Header.Set(fiber.HeaderAccept, fiber.MIMEApplicationJSON+", "+fiber.MIMETextEventStream)
	return req
}

// toolCallApp serves one tool on a stateless server that answers with JSON.
func toolCallApp() *fiber.App {
	server := New(Config{Transport: mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}})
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

// Test_Tool_CallCtx checks a call that runs after the handlers in front of the MCP handler have returned from the
// request that carried it. The request is a batch, which is allowed for a request without Mcp-Protocol-Version (the
// 2025-03-26 protocol). Its other call is answered first, which starts the response stream and lets the handler return
// while the SDK continues with the first call. The call has its own Fiber context, so it still has what the request
// had when it reached the handler, whatever the handlers in front then do with the request's context. If the call read
// the request's context instead, -race would report it.
func Test_Tool_CallCtx(t *testing.T) {
	t.Parallel()
	type traceKey struct{}
	returned := make(chan struct{})
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("user", "alice")
		c.SetContext(context.WithValue(c.Context(), traceKey{}, "trace-1"))
		err := c.Next()
		c.Locals("user", nil) // like a middleware that takes back what it lent the handler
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

// Test_Tool_Panic checks that a call to a tool that panics gets a failed tool result that says only that the tool
// panicked, much like the response to a request whose handler panicked, and that the server keeps serving. Without the
// recover, the panic would end the process from the SDK's goroutine.
func Test_Tool_Panic(t *testing.T) {
	t.Parallel()
	srv := New()
	Tool(srv, "boom", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { panic("secret detail") })
	mcp.AddTool(srv.MCP(), &mcp.Tool{Name: "sdkboom"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, struct{}, error) {
		panic("secret detail")
	})
	Tool(srv, "ping", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
	app := fiber.New()
	app.Use(srv.Handler())
	_, client := serve(t, app)
	session := connect(t, client, false)

	for _, name := range []string{"boom", "sdkboom"} { // the second tool is registered on the SDK's server
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name})
		require.NoError(t, err, name)
		require.True(t, result.IsError, name)
		require.Equal(t, errToolPanicked.Error(), resultText(t, result), name)
	}

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "ping"})
	require.NoError(t, err)
	require.False(t, result.IsError)
}

// Test_Panicked checks that a notification whose handler panicked is answered with nothing, since it has no answer.
func Test_Panicked(t *testing.T) {
	t.Parallel()
	result, err := panicked("notifications/initialized", &mcp.InitializedRequest{}) // a notification has no id
	require.NoError(t, err)
	require.Nil(t, result)
}

// Test_Tool_NoRequest checks that a call over another transport connected through Server.MCP, which gives a tool no
// request, is answered with ErrNoContext.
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

// serveHandlers serves a server with one handler of each kind. Each answers with a Local that a middleware in front
// stored, which says whether the request opens a session or carries a call. serveHandlers returns the server and an
// HTTP client that reaches it.
func serveHandlers(t *testing.T) (*Server, *http.Client) {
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
	user := func(c fiber.Ctx) string { return fmt.Sprint(c.Locals("user"), " ", c.Method(), " ", c.Path()) }
	srv := New()
	mcp.AddTool(srv.MCP(), &mcp.Tool{Name: "raw", Title: "Raw"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, greetOut, error) {
		c, ok := FromContext(ctx)
		if !ok {
			return nil, greetOut{}, ErrNoContext
		}
		return nil, greetOut{Greeting: user(c)}, nil
	})
	Tool(srv, "typed", "", func(_ context.Context, c fiber.Ctx, _ struct{}) (greetOut, error) {
		return greetOut{Greeting: user(c)}, nil
	})
	read := func(_ context.Context, c fiber.Ctx, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, Text: user(c)}}}, nil
	}
	Resource(srv, &mcp.Resource{URI: "fiber://user", Name: "user"}, read)
	ResourceTemplate(srv, &mcp.ResourceTemplate{URITemplate: "fiber://users/{name}", Name: "users"}, read)
	Prompt(srv, &mcp.Prompt{Name: "user"}, func(_ context.Context, c fiber.Ctx, _ *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: user(c)}}}}, nil
	})
	Resource(srv, &mcp.Resource{URI: "fiber://panic", Name: "panic"}, func(context.Context, fiber.Ctx, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		panic("secret detail")
	})
	app.Use(srv.Handler())
	_, client := serve(t, app)
	return srv, client
}

// Test_FromContext checks that a handler of any kind gets its call's Fiber context, with what the request that
// carried the call held, both in a session and without one. The kinds are a tool registered on the SDK's server, a
// resource, a resource of a template, a prompt, and a middleware the app added to the SDK's server.
func Test_FromContext(t *testing.T) {
	t.Parallel()
	for _, version := range []string{oldProtocol, ""} {
		t.Run("protocol "+cmp.Or(version, statelessProtocol), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			srv, client := serveHandlers(t)
			hooked := make(chan string, 1)
			srv.MCP().AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
				return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
					c, ok := FromContext(ctx)
					result, err := next(ctx, method, req)
					// This runs after the handler has returned. The context stays usable until the middleware returns.
					if ok && (method == "prompts/get" || method == "tools/call") {
						hooked <- fmt.Sprint(method, " ", c.Locals("user"), " ", c.Method())
					}
					return result, err
				}
			})
			session := connectAs(t, client, version, false)
			const want = "caller POST /"

			for _, name := range []string{"raw", "typed"} {
				result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name})
				require.NoError(t, err)
				require.Equal(t, map[string]any{"greeting": want}, result.StructuredContent, name)
				require.Equal(t, "tools/call caller POST", apptest.Recv(t, hooked, time.Second, "the hook of %s was given no Fiber context", name))
			}

			for _, uri := range []string{"fiber://user", "fiber://users/alice"} {
				read, readErr := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
				require.NoError(t, readErr)
				require.Len(t, read.Contents, 1)
				require.Equal(t, want, read.Contents[0].Text)
			}

			prompt, err := session.GetPrompt(ctx, &mcp.GetPromptParams{Name: "user"})
			require.NoError(t, err)
			require.Len(t, prompt.Messages, 1)
			text, ok := prompt.Messages[0].Content.(*mcp.TextContent)
			require.True(t, ok)
			require.Equal(t, want, text.Text)
			require.Equal(t, "prompts/get caller POST", apptest.Recv(t, hooked, time.Second, "the hook was given no Fiber context"))

			// A handler that panics is answered with an error that says only that it panicked, and serving goes on.
			_, err = session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "fiber://panic"})
			require.ErrorContains(t, err, errHandlerPanicked.Error())
			require.NotContains(t, err.Error(), "secret detail")
			_, err = session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "fiber://user"})
			require.NoError(t, err)
		})
	}
}

// Test_New_SharedServer checks one SDK server served on two mounts, each through its own Server: a handler gets the
// request of the mount its call came to, both in a session and without one.
func Test_New_SharedServer(t *testing.T) {
	t.Parallel()
	shared := mcp.NewServer(&mcp.Implementation{Name: "shared", Version: "1.0.0"}, nil)
	mcp.AddTool(shared, &mcp.Tool{Name: "path"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, greetOut, error) {
		c, ok := FromContext(ctx)
		if !ok {
			return nil, greetOut{}, ErrNoContext
		}
		return nil, greetOut{Greeting: c.Path()}, nil
	})
	app := fiber.New()
	for _, path := range []string{"/one", "/two"} {
		app.All(path, New(Config{Server: shared, Transport: mcp.StreamableHTTPOptions{JSONResponse: true}}).Handler())
	}
	_, client := serve(t, app)
	for _, path := range []string{"/one", "/two", "/one"} {
		for _, version := range []string{oldProtocol, ""} {
			transport := &mcp.StreamableClientTransport{Endpoint: "http://mcp.test" + path, HTTPClient: client, DisableStandaloneSSE: true}
			options := &mcp.ClientSessionOptions{ProtocolVersion: version}
			session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil).Connect(context.Background(), transport, options)
			require.NoError(t, err)
			result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "path"})
			require.NoError(t, err)
			require.Equal(t, map[string]any{"greeting": path}, result.StructuredContent, "protocol %q", version)
			require.NoError(t, session.Close())
		}
	}
}

// Test_FromContext_NoRequest checks that FromContext has nothing for a context that is not a call's, and that a
// resource and a prompt read over another transport connected through Server.MCP, which gives them no request, are
// answered with ErrNoContext.
func Test_FromContext_NoRequest(t *testing.T) {
	t.Parallel()
	_, ok := FromContext(context.Background())
	require.False(t, ok)

	srv, _ := serveHandlers(t)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := srv.MCP().Connect(context.Background(), serverTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, serverSession.Close()) })
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil).Connect(context.Background(), clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, session.Close()) })

	_, err = session.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "fiber://user"})
	require.ErrorContains(t, err, ErrNoContext.Error())
	_, err = session.GetPrompt(context.Background(), &mcp.GetPromptParams{Name: "user"})
	require.ErrorContains(t, err, ErrNoContext.Error())
}

// Test_FromContext_Release checks that a call's Fiber context is released once its handler has returned: a context
// the handler kept no longer yields it. A Local the handler stored is left open, because closing it is up to the
// handler.
func Test_FromContext_Release(t *testing.T) {
	t.Parallel()
	closer := new(localCloser)
	var kept context.Context
	srv := New(Config{Transport: mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}})
	mcp.AddTool(srv.MCP(), &mcp.Tool{Name: "store"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, struct{}, error) {
		c, ok := FromContext(ctx)
		if !ok {
			return nil, struct{}{}, ErrNoContext
		}
		again, ok := FromContext(ctx)
		if !ok || again != c {
			return nil, struct{}{}, errors.New("a second lookup returned another context")
		}
		c.Locals("closer", closer)
		kept = ctx
		return nil, struct{}{}, nil
	})
	app := fiber.New()
	app.Use(srv.Handler())
	require.Contains(t, apptest.Body(t, apptest.Expect(t, app, callRequest("/", "store"), fiber.StatusOK)), `"result"`)
	require.False(t, closer.closed.Load(), "the call closed the Local the handler stored")
	_, ok := FromContext(kept)
	require.False(t, ok, "the context of a call that returned still answers")
}

// Test_Handler_ClientGone checks that the standalone stream of a client that left without a DELETE ends, so that its
// session can open another. net/http's server notices such a client while reading the connection. fasthttp notices
// only on a write, and the comment an idle stream carries is that write. Until then the stream would hold a goroutine,
// the request and its connection, and the session, which has only one standalone stream, could not open another.
func Test_Handler_ClientGone(t *testing.T) {
	t.Parallel()
	srv := New(durations(0, 10*time.Millisecond))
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
	for line := ""; line != ":\n"; { // wait for the comment of an idle stream, which a client ignores
		line, err = stream.ReadString('\n')
		require.NoError(t, err)
	}
	require.NoError(t, conn.Close()) // the client leaves without a DELETE

	// Until the stream ends, the session's next stream is refused with 409.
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

// Test_Handler_SessionUser checks that a session is tied to the user who opened it when the SDK's own bearer
// authentication, mounted with adaptor.HTTPMiddleware, authenticates the requests, as the docs say. Another user's
// request in the session is refused.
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

// Test_Handler_Origin checks that a request from a browser page of another site, which the request names in its
// Origin header, is refused unless AllowedOrigins lists that site. A page a user visits must not be able to drive a
// server the browser can reach. A request without an Origin, which is how clients other than browsers send theirs, is
// served.
func Test_Handler_Origin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		origin  string
		host    string
		allowed []string
		status  int
	}{
		{name: "no origin", status: fiber.StatusOK},
		{name: "same origin", origin: "http://example.com", status: fiber.StatusOK},
		{name: "same host in another case", origin: "http://EXAMPLE.com", status: fiber.StatusOK},
		{name: "same host with the port of its scheme", origin: "http://example.com:80", status: fiber.StatusOK},
		{name: "same host and port", origin: "http://example.com:8080", host: "example.com:8080", status: fiber.StatusOK},
		{name: "same host under another scheme", origin: "https://example.com", status: fiber.StatusForbidden},
		{name: "same host under a scheme no page is loaded over", origin: "ws://example.com", status: fiber.StatusForbidden},
		{name: "another port", origin: "http://example.com:8080", status: fiber.StatusForbidden},
		{name: "another site", origin: "https://evil.test", status: fiber.StatusForbidden},
		{name: "a site that ends like the host", origin: "https://notexample.com", status: fiber.StatusForbidden},
		{name: "an opaque origin", origin: "null", status: fiber.StatusForbidden},
		{name: "no origin at all", origin: "example.com", status: fiber.StatusForbidden},
		{name: "not a URL", origin: "http://[::1", status: fiber.StatusForbidden},
		{name: "allowed", origin: "https://app.test", allowed: []string{"https://other.test", "https://app.test"}, status: fiber.StatusOK},
		{name: "allowed with space around it", origin: "https://app.test", allowed: []string{" https://app.test "}, status: fiber.StatusOK},
		{name: "allowed under the scheme of an app", origin: "tauri://localhost", allowed: []string{"tauri://localhost"}, status: fiber.StatusOK},
		{name: "allowed as a subdomain", origin: "https://api.app.test", allowed: []string{"https://*.app.test"}, status: fiber.StatusOK},
		{name: "not a subdomain of the allowed", origin: "https://app.test.evil.test", allowed: []string{"https://*.app.test"}, status: fiber.StatusForbidden},
		{name: "listed with the port of its scheme, which a browser leaves out", origin: "https://app.test", allowed: []string{"https://app.test:443"}, status: fiber.StatusForbidden},
		{name: "allowed in another case", origin: "HTTPS://APP.test", allowed: []string{"https://app.test/"}, status: fiber.StatusOK},
		{name: "allowed under another scheme", origin: "http://app.test", allowed: []string{"https://app.test"}, status: fiber.StatusForbidden},
		{name: "not the allowed one", origin: "https://evil.test", allowed: []string{"https://app.test"}, status: fiber.StatusForbidden},
		{name: "any allowed", origin: "https://evil.test", allowed: []string{"https://app.test", " * "}, status: fiber.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := New(Config{AllowedOrigins: tc.allowed, Transport: mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}})
			Tool(srv, "ping", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
			app := fiber.New()
			app.Use(srv.Handler())
			req := callRequest("/", "ping")
			if tc.origin != "" {
				req.Header.Set(fiber.HeaderOrigin, tc.origin)
			}
			if tc.host != "" {
				req.Host = tc.host
			}
			apptest.Expect(t, app, req, tc.status)
		})
	}
}

func Test_New_AllowedOrigins_Invalid(t *testing.T) {
	t.Parallel()
	for _, origin := range []string{"", "app.test", "https://", "https://app.test/path", "https://app.test?q=1", "https://user@app.test", "https://*"} {
		t.Run(origin, func(t *testing.T) {
			t.Parallel()
			require.Panics(t, func() { New(Config{AllowedOrigins: []string{origin}}) })
		})
	}
}

// Test_Handler_SessionOwner checks that a session belongs to whoever SessionOwner returns for the request that
// opened it, whatever authenticates the requests. A request in the session from anyone else is refused, whether it is
// a call, the stream or the end of the session, and the owner's requests are served.
func Test_Handler_SessionOwner(t *testing.T) {
	t.Parallel()
	srv := New(Config{SessionOwner: func(c fiber.Ctx) string {
		owner := utils.CopyString(c.Get(fiber.HeaderAuthorization))
		c.Locals("owner", owner) // a call gets this Local, like any Local the request has when it reaches the SDK
		return owner
	}})
	Tool(srv, "ping", "", func(_ context.Context, c fiber.Ctx, _ struct{}) (struct{}, error) {
		if fiber.Locals[string](c, "owner") == "" {
			return struct{}{}, errors.New("the call was not given the Local SessionOwner stored")
		}
		return struct{}{}, nil
	})
	app := fiber.New()
	app.Use(srv.Handler())
	_, client := serve(t, app)
	alice := &http.Client{Transport: &bearer{base: client.Transport, token: "alice"}}
	mallory := &http.Client{Transport: &bearer{base: client.Transport, token: "mallory"}}
	transport := &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: alice, DisableStandaloneSSE: true}
	options := &mcp.ClientSessionOptions{ProtocolVersion: oldProtocol}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil).Connect(context.Background(), transport, options)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() }) //nolint:errcheck // the test ended the session, which the DELETE then finds gone
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "ping"})
	require.NoError(t, err)
	require.False(t, result.IsError, "the tool failed")

	send := func(client *http.Client, method string) int {
		req, reqErr := http.NewRequestWithContext(context.Background(), method, endpoint, strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"ping"}`))
		require.NoError(t, reqErr)
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
		req.Header.Set(fiber.HeaderAccept, fiber.MIMEApplicationJSON+", "+fiber.MIMETextEventStream)
		req.Header.Set(sessionHeader, session.ID())
		req.Header.Set(protocolHeader, oldProtocol)
		resp, doErr := client.Do(req)
		require.NoError(t, doErr)
		require.NoError(t, resp.Body.Close())
		return resp.StatusCode
	}
	for _, method := range []string{fiber.MethodPost, fiber.MethodGet, fiber.MethodDelete} {
		require.Equal(t, fiber.StatusForbidden, send(mallory, method), method)
	}
	require.Equal(t, fiber.StatusOK, send(alice, fiber.MethodPost))

	// A client on the newest protocol has no session, so there is nothing to own.
	_, err = connectNew(t, mallory).CallTool(context.Background(), &mcp.CallToolParams{Name: "ping"})
	require.NoError(t, err)

	// A session that has ended belongs to no one. The owner's DELETE removes it from the server's record.
	require.Equal(t, fiber.StatusNoContent, send(alice, fiber.MethodDelete))
	require.Empty(t, srv.owners.owner)
	require.Equal(t, fiber.StatusNotFound, send(mallory, fiber.MethodPost))
}

// Test_Handler_SessionOwner_RepeatedHeader checks that the owner is checked for the session the request is actually
// served in, as the SDK reads the request. A request that names its protocol version twice, the first time with an
// empty value, is served in the session it names whatever its second version says, so only the owner may send it. The
// body is a batch, because the SDK does not refuse a batch for a repeated header.
func Test_Handler_SessionOwner_RepeatedHeader(t *testing.T) {
	t.Parallel()
	var ran atomic.Int32
	srv := New(Config{SessionOwner: func(c fiber.Ctx) string { return c.Get(fiber.HeaderAuthorization) }})
	Tool(srv, "ping", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) {
		ran.Add(1)
		return struct{}{}, nil
	})
	app := fiber.New()
	app.Use(srv.Handler())
	ln, client := serve(t, app)
	session := connect(t, &http.Client{Transport: &bearer{base: client.Transport, token: "alice"}}, false)

	body := `[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ping","arguments":{}}}]`
	conn := apptest.Dial(t, ln)
	_, err := io.WriteString(conn, "POST / HTTP/1.1\r\nHost: mcp.test\r\nAuthorization: Bearer mallory\r\n"+
		"Content-Type: application/json\r\nAccept: application/json, text/event-stream\r\n"+
		"Mcp-Protocol-Version:\r\nMcp-Protocol-Version: "+statelessProtocol+"\r\nMcp-Session-Id: "+session.ID()+"\r\n"+
		"Content-Length: "+strconv.Itoa(len(body))+"\r\n\r\n"+body)
	require.NoError(t, err)
	status, err := bufio.NewReader(conn).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "HTTP/1.1 403 Forbidden\r\n", status)
	require.Zero(t, ran.Load(), "the tool ran for a request of another than the session's owner")
}

// Test_Server_LiveSessions checks that liveSessions tells the sessions the SDK's server has from those it no longer
// has.
func Test_Server_LiveSessions(t *testing.T) {
	t.Parallel()
	srv := New()
	app := fiber.New()
	app.Use(srv.Handler())
	_, client := serve(t, app)
	session := connect(t, client, false)
	live := srv.liveSessions()
	require.True(t, live(session.ID()))
	require.False(t, live("gone"))
}

// Test_SessionOwners_Sweep checks that, once the record has grown, sessions the SDK's server no longer has are
// forgotten, so that sessions that timed out or that the server closed do not stay in it.
func Test_SessionOwners_Sweep(t *testing.T) {
	t.Parallel()
	owners := &sessionOwners{owner: map[string]string{}}
	for i := range ownersSweepAt + 1 {
		owners.bind("gone-"+strconv.Itoa(i), "alice", func(string) bool { return false })
	}
	require.Len(t, owners.owner, 1, "the record kept sessions the server no longer has")
	owners.bind("live", "bob", func(id string) bool { return id == "live" })
	require.True(t, owners.owns("live", "bob"))
	require.False(t, owners.owns("live", "alice"))
	require.True(t, owners.owns("unknown", "anyone"), "a session the record does not have is the SDK's to refuse")
}

// connOut is what a tool read from the connection of its call's context.
type connOut struct {
	Remote string `json:"remote"`
	Local  string `json:"local"`
	Scheme string `json:"scheme"`
	Conn   string `json:"conn"`
	TLS    uint16 `json:"tls"`
}

// Test_Tool_CallCtx_Connection checks that a call's context reports the connection of the request that carried it, as
// far as a tool can tell: the client's address, the address the request arrived at, and the TLS state. The connection
// itself carries no bytes. A read from it returns end of file and a write to it is discarded, where a write to the
// request's connection would corrupt the response. What a tool logs through the context goes to the logger of the
// app's server, as it does for the request. The request comes over TLS on a TCP listener, because that kind of
// listener has such addresses.
func Test_Tool_CallCtx_Connection(t *testing.T) {
	t.Parallel()
	srv := New(Config{Transport: mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}})
	Tool(srv, "conn", "", func(_ context.Context, c fiber.Ctx, _ struct{}) (connOut, error) {
		fctx := c.RequestCtx()
		out := connOut{Remote: net.JoinHostPort(c.IP(), c.Port()), Local: fctx.LocalAddr().String(), Scheme: c.Scheme()}
		if state := fctx.TLSConnectionState(); state != nil {
			out.TLS = state.Version
		}
		conn := fctx.Conn()
		read, readErr := conn.Read(make([]byte, 1))
		written, writeErr := conn.Write([]byte("lost"))
		var handshakeErr error
		if tc, ok := conn.(interface{ Handshake() error }); ok {
			handshakeErr = tc.Handshake()
		}
		fctx.Logger().Printf("discarded: %d", read)
		out.Conn = fmt.Sprint(read, readErr, written, writeErr, handshakeErr,
			conn.SetDeadline(time.Now()), conn.SetReadDeadline(time.Now()), conn.SetWriteDeadline(time.Now()), c.Drop())
		return out, nil
	})
	var (
		mu     sync.Mutex
		dialed []string // the local addresses of the client's connections
		logged []string // what the server's logger was given
	)
	app := fiber.New()
	app.Use(srv.Handler())
	app.Server().Logger = loggertest.PrintfFunc(func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		logged = append(logged, fmt.Sprintf(format, args...))
	})

	serverTLS, clientTLS, err := tlstest.GetTLSConfigs()
	require.NoError(t, err)
	ln, err := net.Listen(fiber.NetworkTCP4, "127.0.0.1:0")
	require.NoError(t, err)
	served := make(chan error, 1)
	go func() {
		served <- app.Listener(tls.NewListener(ln, serverTLS), fiber.ListenConfig{DisableStartupMessage: true})
	}()
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: clientTLS,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, dialErr := (&net.Dialer{}).DialContext(ctx, network, addr)
			if dialErr == nil {
				mu.Lock()
				dialed = append(dialed, conn.LocalAddr().String())
				mu.Unlock()
			}
			return conn, dialErr //nolint:wrapcheck // the dialer's own
		},
	}}
	t.Cleanup(func() {
		client.CloseIdleConnections()
		require.NoError(t, app.Shutdown())
		require.NoError(t, apptest.Recv(t, served, 5*time.Second, "the server did not stop"))
	})

	req := callRequest("https://"+ln.Addr().String()+"/", "conn")
	req.RequestURI = "" // a client's request has none
	resp, err := client.Do(req)
	require.NoError(t, err)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.NotNil(t, resp.TLS)
	var answer struct {
		Result struct {
			StructuredContent connOut `json:"structuredContent"` //nolint:tagliatelle // the protocol's name
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(apptest.BodyBytes(t, resp), &answer))
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, dialed, 1)
	require.Contains(t, strings.Join(logged, "\n"), "discarded: 0")
	require.Equal(t, connOut{
		Remote: dialed[0],
		Local:  ln.Addr().String(),
		Scheme: "https",
		Conn:   "0 EOF 4 <nil> <nil> <nil> <nil> <nil> <nil>",
		TLS:    resp.TLS.Version,
	}, answer.Result.StructuredContent)
}

// Test_Tool_CallCtx_Hijack checks that after a tool hijacks its call's context, a later call is not built on the same
// RequestCtx: a hijack stays on a RequestCtx through its reset.
func Test_Tool_CallCtx_Hijack(t *testing.T) {
	t.Parallel()
	srv := New(Config{Transport: mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}})
	Tool(srv, "hijack", "", func(_ context.Context, c fiber.Ctx, _ struct{}) (struct{}, error) {
		c.RequestCtx().Hijack(func(net.Conn) {})
		return struct{}{}, nil
	})
	Tool(srv, "probe", "", func(_ context.Context, c fiber.Ctx, _ struct{}) (greetOut, error) {
		return greetOut{Greeting: "hijacked=" + strconv.FormatBool(c.RequestCtx().Hijacked())}, nil
	})
	app := fiber.New()
	app.Use(srv.Handler())
	for range 20 {
		apptest.Expect(t, app, callRequest("/", "hijack"), fiber.StatusOK)
		require.Contains(t, apptest.Body(t, apptest.Expect(t, app, callRequest("/", "probe"), fiber.StatusOK)), "hijacked=false")
	}
}

// Test_SteadyContext checks that a steadyContext keeps answering with the deadline and the Done channel of the
// context it was made from, which it read once, and that it reports that context's end as a cancellation.
func Test_SteadyContext(t *testing.T) {
	t.Parallel()
	deadline := time.Now().Add(time.Hour)
	type key struct{}
	parent, cancel := context.WithDeadline(context.WithValue(context.Background(), key{}, "value"), deadline)
	defer cancel()
	ctx := newSteadyContext(parent)
	got, ok := ctx.Deadline()
	require.True(t, ok)
	require.Equal(t, deadline, got)
	require.Equal(t, "value", ctx.Value(key{}))
	require.NoError(t, ctx.Err())
	cancel()
	apptest.Recv(t, ctx.Done(), time.Second, "Done did not close with the context it was made of")
	require.Equal(t, context.Canceled, ctx.Err())

	_, ok = newSteadyContext(context.Background()).Deadline()
	require.False(t, ok)
}

// streamWriter is a stream's writer for tests. It records each write and its time, and fails every write once failing
// is set.
type streamWriter struct {
	header  http.Header
	writes  []string
	times   []time.Time
	mu      sync.Mutex
	failing bool
}

func (w *streamWriter) Header() http.Header { return w.header }
func (*streamWriter) WriteHeader(int)       {}
func (*streamWriter) Flush()                {}

func (w *streamWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failing {
		return 0, io.ErrClosedPipe
	}
	w.writes, w.times = append(w.writes, string(p)), append(w.times, time.Now())
	return len(p), nil
}

// written returns the writes so far and their times.
func (w *streamWriter) written() ([]string, []time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.writes...), append([]time.Time(nil), w.times...)
}

// Test_KeepAliveWriter_WriteFails checks that the stream's context is canceled when one of the SDK's writes fails,
// which means the client is gone.
func Test_KeepAliveWriter_WriteFails(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := newKeepAliveWriter(&streamWriter{failing: true}, time.Hour, cancel)
	defer w.finish()
	_, err := w.Write([]byte("event"))
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
}

// Test_KeepAliveWriter_CountsFromLastWrite checks that the comment is written once the stream has carried nothing
// for the interval, counted from the last write, whether the SDK's or the writer's own. A write by the SDK therefore
// postpones the next comment.
func Test_KeepAliveWriter_CountsFromLastWrite(t *testing.T) {
	t.Parallel()
	const interval = 100 * time.Millisecond
	stream := &streamWriter{}
	w := newKeepAliveWriter(stream, interval, func() {})
	defer w.finish()
	started := time.Now()
	w.Flush() // starts the comments
	require.Eventually(t, func() bool {
		writes, _ := stream.written()
		return len(writes) > 0
	}, 5*time.Second, time.Millisecond, "an idle stream got no comment")
	// The write comes right after a comment, when the next comment is already due sooner than a full idle interval.
	wrote := time.Now() // taken before the write, so it is no later than the time the writer counts from
	_, err := w.Write([]byte("event"))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		writes, _ := stream.written()
		return writes[len(writes)-1] != "event"
	}, 5*time.Second, time.Millisecond, "the stream got no comment after the SDK's write")

	writes, times := stream.written()
	event := slices.Index(writes, "event")
	require.Equal(t, ":\n\n", writes[event+1])
	require.GreaterOrEqual(t, times[0].Sub(started), interval, "the first comment came before the stream was idle for the interval")
	require.GreaterOrEqual(t, times[event+1].Sub(wrote), interval, "the SDK's write did not put the next comment off")
}

// localCloser is a Local that records that it was closed.
type localCloser struct{ closed atomic.Bool }

func (c *localCloser) Close() error {
	c.closed.Store(true)
	return nil
}

// Test_Tool_CallCtx_Locals checks that nothing is closed when a call returns. A Local the request lent the call is
// closed by the request when it ends. A Local the tool stored on its context, whether in place of one it was lent or
// under a new key, is left for the tool to close.
func Test_Tool_CallCtx_Locals(t *testing.T) {
	t.Parallel()
	lent, replaced, stored := new(localCloser), new(localCloser), new(localCloser)
	closed := make(chan [3]bool, 1)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("lent", lent)
		err := c.Next()
		// The call has returned and the request has not ended yet.
		closed <- [3]bool{lent.closed.Load(), replaced.closed.Load(), stored.closed.Load()}
		return err
	})
	srv := New(Config{Transport: mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}})
	Tool(srv, "store", "", func(_ context.Context, c fiber.Ctx, _ struct{}) (struct{}, error) {
		if c.Locals("lent") != lent {
			return struct{}{}, errors.New("the call was not lent the Local of the request")
		}
		c.Locals("lent", replaced)
		c.Locals("stored", stored)
		return struct{}{}, nil
	})
	app.Use(srv.Handler())
	require.Contains(t, apptest.Body(t, apptest.Expect(t, app, callRequest("/", "store"), fiber.StatusOK)), `"result"`)
	require.Equal(t, [3]bool{}, apptest.Recv(t, closed, time.Second, "the middleware did not report"))
	require.Eventually(t, lent.closed.Load, time.Second, time.Millisecond, "the request did not close its Local as it ended")
	require.False(t, replaced.closed.Load(), "the call closed what the tool stored in place of a Local it was lent")
	require.False(t, stored.closed.Load(), "the call closed what the tool stored")
}
