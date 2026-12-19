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
	Tool(srv, "greet", "Greets someone", func(c fiber.Ctx, in greetIn) (greetOut, error) {
		user, ok := c.Locals("user").(string)
		if !ok {
			return greetOut{}, errors.New("no user in the request")
		}
		return greetOut{Greeting: "hi " + in.Name + " from " + user}, nil
	})
	Tool(srv, "fail", "Always fails", func(fiber.Ctx, struct{}) (struct{}, error) {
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

func Test_New_Defaults(t *testing.T) {
	t.Parallel()
	server := New()
	Tool(server, "ping", "", func(fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
	app := fiber.New()
	app.Use(server.Handler())
	ts := httptest.NewServer(adaptor.FiberApp(app))
	t.Cleanup(ts.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: ts.URL}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, session.Close()) })
	require.Equal(t, ConfigDefault.Name, session.InitializeResult().ServerInfo.Name)
	require.Equal(t, fiber.Version, session.InitializeResult().ServerInfo.Version)
}

func Test_New_JSONResponse(t *testing.T) {
	t.Parallel()
	server := New(Config{Stateless: true, JSONResponse: true})
	Tool(server, "ping", "", func(fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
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
	ctx := context.WithValue(context.Background(), ctxKey{}, c)
	header := http.Header{}

	require.Nil(t, index.begin(context.Background(), header), "begin indexed a request without a Fiber context")
	entry := index.begin(ctx, header)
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
	Tool(server, "ping", "", func(fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
	app := fiber.New()
	app.Use(server.Handler())
	return app
}
