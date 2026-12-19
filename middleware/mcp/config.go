package mcp

import (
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

	// Stateless makes the server keep no session: it reads and sets no
	// Mcp-Session-Id header and answers GET and DELETE with 405. Each request
	// stands on its own, so any instance of the app can answer any request.
	// Leave it off for a server with sessions, which the protocol has a client
	// open with an initialize request before it calls a tool.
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
	Name:         "fiber-mcp",
	Version:      fiber.Version,
	Stateless:    false,
	JSONResponse: false,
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
	return cfg
}
