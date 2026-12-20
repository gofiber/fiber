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

	// SessionOwner names who a request is from, such as the user the middleware
	// in front authenticated. A session then belongs to the one named for the
	// request that opened it, and a request in the session from anyone else is
	// refused with ErrSessionOwner. Without it, anyone who passes the
	// authentication and holds the Mcp-Session-Id of a session can use it.
	//
	// Optional. Default: nil
	SessionOwner func(c fiber.Ctx) string

	// Transport holds the SDK's options of the Streamable HTTP transport, which
	// are passed on as they are but for these:
	//
	// Stateless turns sessions off. A request of a protocol revision that has no
	// sessions, 2026-07-28 or later, is served without one either way, and a
	// client of an older revision gets a session unless this is set: the server
	// then reads and sets no Mcp-Session-Id header and answers GET and DELETE
	// with 405, so that each request stands on its own and any instance of the
	// app can answer any request. The cancellation a client of an older revision
	// sends for a call comes in another request, so without a session it does
	// not reach the call: the ctx of its tool is not canceled.
	//
	// PropagateRequestCancellation is always on for a request of a revision
	// without sessions: its client gives a call up by closing the request, which
	// cancels the ctx of the tool once a write to the client fails. The SDK
	// writes a comment to a stream that carried nothing for StreamKeepAlive, so
	// that is within a few of those; a JSONResponse is written in one piece, and
	// its client is not missed before the tool returns.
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

	// Name is the server's name, as an MCP client shows it. It is not used with
	// a Server, which has a name of its own.
	//
	// Optional. Default: "fiber-mcp"
	Name string

	// Version is the server's version. It is not used with a Server.
	//
	// Optional. Default: fiber.Version
	Version string

	// AllowedOrigins are the origins, such as "https://app.example.com", whose
	// pages may send requests to the server from a browser. A browser names the
	// origin of the page a request is sent for in the Origin header: a request
	// whose Origin is neither the scheme, host and port the request was sent to
	// nor one of these is refused with ErrOriginNotAllowed, so that a page a
	// user visits cannot drive a server the user's browser reaches. A request
	// without an Origin, as a client that is no browser sends it, is served.
	// The origins are read as the CORS middleware reads its AllowOrigins: an
	// entry may name the subdomains of a host, as "https://*.example.com", or
	// the origin of an app's own pages, as "tauri://localhost", and "*" allows
	// every origin. New panics on an entry that is no origin.
	//
	// Optional. Default: none, which allows the origin the request was sent to
	AllowedOrigins []string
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
