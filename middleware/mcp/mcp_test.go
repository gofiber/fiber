package mcp

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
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
