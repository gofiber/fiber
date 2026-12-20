package mcp

import (
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/gofiber/fiber/v3"
)

// Config defines the config for the MCP server.
type Config struct {
	// Server is the SDK's server the handler serves, for a server built with the
	// options only the SDK takes, such as its instructions, its logger or a
	// completion handler. Tool and the other helpers register on it, and
	// Server.MCP returns it.
	//
	// Optional. Default: a server named Name at Version, with no options
	Server *gomcp.Server

	// Name is the server's name, as an MCP client shows it. It is not used with
	// a Server, which has a name of its own.
	//
	// Optional. Default: "fiber-mcp"
	Name string

	// Version is the server's version. It is not used with a Server.
	//
	// Optional. Default: fiber.Version
	Version string

	// Transport holds the SDK's options of the Streamable HTTP transport, which
	// are passed on as they are but for these:
	//
	// Stateless makes the server keep no session: it reads and sets no
	// Mcp-Session-Id header and answers GET and DELETE with 405. Each request
	// stands on its own, so any instance of the app can answer any request. A
	// stateless server answers each request in a session of its own, so the
	// cancellation a client sends for a call, which comes in another request,
	// does not reach the call: the ctx of a tool is not canceled, and the tool
	// runs until it returns.
	//
	// SessionTimeout is how long a session may receive no request before the
	// server closes it, which also ends its standalone stream. Zero is five
	// minutes rather than the SDK's never, and a negative value keeps an idle
	// session until the client deletes it, so that a client that leaves without
	// a DELETE leaves its session behind. Only a POST counts: a client that only
	// listens on its stream keeps its session with a ping.
	//
	// StreamKeepAlive is how long a stream of Server-Sent Events may carry no
	// bytes before the server writes a comment, which a client ignores, so that
	// a proxy does not close an idle stream. Zero is 30 seconds and a negative
	// value writes none. It also holds for the standalone stream of a session,
	// which the SDK leaves silent: the write tells when its client is gone,
	// which ends the stream, as fasthttp notices a client that left only on a
	// write.
	//
	// Optional. Default: the SDK's defaults, but for SessionTimeout
	Transport gomcp.StreamableHTTPOptions
}

// ConfigDefault is the default Config.
var ConfigDefault = Config{
	Name:    "fiber-mcp",
	Version: fiber.Version,
	Transport: gomcp.StreamableHTTPOptions{
		SessionTimeout:  5 * time.Minute,
		StreamKeepAlive: 30 * time.Second,
	},
}

// Helper function to set default values.
func configDefault(config ...Config) Config {
	if len(config) < 1 {
		return ConfigDefault
	}
	cfg := config[0]
	if cfg.Name == "" {
		cfg.Name = ConfigDefault.Name
	}
	if cfg.Version == "" {
		cfg.Version = ConfigDefault.Version
	}
	if cfg.Transport.SessionTimeout == 0 {
		cfg.Transport.SessionTimeout = ConfigDefault.Transport.SessionTimeout
	}
	if cfg.Transport.StreamKeepAlive == 0 {
		cfg.Transport.StreamKeepAlive = ConfigDefault.Transport.StreamKeepAlive
	}
	return cfg
}
