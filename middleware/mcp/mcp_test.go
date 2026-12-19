package mcp

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type greetIn struct {
	Name string `json:"name"`
}

type greetOut struct {
	Greeting string `json:"greeting"`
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
	server := httptest.NewServer(adaptor.FiberApp(app))
	t.Cleanup(server.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: server.URL}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, session.Close()) })
	return session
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
			ts := httptest.NewServer(adaptor.FiberApp(app))
			t.Cleanup(ts.Close)
			client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
			session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: ts.URL}, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, session.Close()) })
			require.Equal(t, tc.wantName, session.InitializeResult().ServerInfo.Name)
			require.Equal(t, tc.wantVer, session.InitializeResult().ServerInfo.Version)
		})
	}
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

func Test_RequestIndex_WaitsForCalls(t *testing.T) {
	t.Parallel()
	index := requestIndex{m: map[uintptr]*requestEntry{}}
	app := fiber.New()
	c := app.AcquireCtx(&fasthttp.RequestCtx{})
	defer app.ReleaseCtx(c)
	header := http.Header{}
	entry := index.begin(c, header)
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
	ts := httptest.NewServer(adaptor.FiberApp(app))
	t.Cleanup(ts.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: ts.URL}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, session.Close()) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-started
		cancel()
	}()
	_, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "wait"})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, context.Canceled, apptest.Recv(t, seen, time.Second, "the SDK did not cancel the tool's context"))
}

// Test_Handler_Streams keeps the context of a request whose stream the SDK goes on writing out
// of the pool until the stream ends, and returns it to the pool then. A client's session opens
// such a stream with a GET.
func Test_Handler_Streams(t *testing.T) {
	t.Parallel()
	streamCtx := make(chan fiber.Ctx, 1)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		if c.Method() == fiber.MethodGet {
			select {
			case streamCtx <- c:
			default:
			}
		}
		return c.Next()
	})
	server := New()
	app.Use(server.Handler())
	ts := httptest.NewServer(adaptor.FiberApp(app))
	t.Cleanup(ts.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: ts.URL}, nil)
	require.NoError(t, err)

	c := apptest.Recv(t, streamCtx, time.Second, "the session opened no stream")
	require.Eventually(t, c.IsAbandoned, time.Second, 5*time.Millisecond, "a context the SDK still streams was not kept from the pool")
	require.NoError(t, session.Close())
	require.Eventually(t, func() bool { return !c.IsAbandoned() }, time.Second, 5*time.Millisecond, "the context was not returned once the stream ended")
}
