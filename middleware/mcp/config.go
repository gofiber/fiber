package mcp

import (
	"time"

	"github.com/gofiber/fiber/v3"
)

// Config defines the config for the MCP server.
type Config struct {
	// Name is the server's name, as an MCP client shows it.
	//
	// Optional. Default: "fiber-mcp"
	Name string

	// Version is the server's version.
	//
	// Optional. Default: fiber.Version
	Version string

	// SessionTimeout is how long a session may receive no request before the
	// server closes it, which also ends its standalone stream. A client that
	// sends one later is answered with 404 and starts a new session, as the
	// protocol has it do. Only a POST counts: a client that only listens on its
	// stream keeps its session with a ping. A negative value keeps an idle
	// session until the client deletes it, so that a client that leaves without
	// a DELETE leaves its session behind.
	//
	// Optional. Default: 5 * time.Minute
	SessionTimeout time.Duration

	// StreamKeepAlive is how long a stream of Server-Sent Events may carry no
	// bytes before the server writes a comment, which a client ignores, so that
	// a proxy does not close an idle stream. The write also tells when the
	// client of the standalone stream of a session is gone, which ends the
	// stream: fasthttp notices a client that left only on a write. A negative
	// value writes none, and the standalone stream of a client that left
	// without a DELETE then lasts until its session closes.
	//
	// Optional. Default: 30 * time.Second
	StreamKeepAlive time.Duration

	// Stateless makes the server keep no session: it reads and sets no
	// Mcp-Session-Id header and answers GET and DELETE with 405. Each request
	// stands on its own, so any instance of the app can answer any request.
	// Leave it off for a server with sessions, which the protocol has a client
	// open with an initialize request before it calls a tool.
	//
	// A stateless server answers each request in a session of its own, so the
	// cancellation a client sends for a call, which comes in another request,
	// does not reach the call: the ctx of a tool is not canceled, and the tool
	// runs until it returns.
	//
	// Optional. Default: false
	Stateless bool

	// JSONResponse makes the server answer a request that carries a message
	// with a JSON body rather than a stream of Server-Sent Events.
	//
	// Optional. Default: false
	JSONResponse bool
}

// ConfigDefault is the default Config.
var ConfigDefault = Config{
	Name:            "fiber-mcp",
	Version:         fiber.Version,
	SessionTimeout:  5 * time.Minute,
	StreamKeepAlive: 30 * time.Second,
	Stateless:       false,
	JSONResponse:    false,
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
	if cfg.SessionTimeout == 0 {
		cfg.SessionTimeout = ConfigDefault.SessionTimeout
	}
	if cfg.StreamKeepAlive == 0 {
		cfg.StreamKeepAlive = ConfigDefault.StreamKeepAlive
	}
	return cfg
}
