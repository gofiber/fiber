package mcp

import (
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/gofiber/fiber/v3"
)

// Config defines the config for the MCP server.
type Config struct {
	// Server is an SDK server for the handler to serve. Set it when you need
	// options only the SDK takes, such as instructions, a logger or a completion
	// handler. Tool and the other helpers register on it, and Server.MCP returns
	// it.
	//
	// Optional. Default: a server named Name at version Version, with no options
	Server *gomcp.Server

	// SessionOwner returns who a request is from, for example the user that an
	// earlier middleware authenticated. When it is set, a session belongs to
	// whoever opened it, and a request in the session from anyone else is refused
	// with ErrSessionOwner. Without it, anyone who passes authentication and
	// knows a session's Mcp-Session-Id can use that session.
	//
	// Optional. Default: nil
	SessionOwner func(c fiber.Ctx) string

	// Transport holds the SDK's options for the Streamable HTTP transport. They
	// are passed to the SDK unchanged, except for these:
	//
	// Stateless turns sessions off. A request on a protocol revision without
	// sessions (2026-07-28 or later) is always served without one. A client on
	// an older revision gets a session unless Stateless is set. With Stateless,
	// the server neither reads nor sets the Mcp-Session-Id header and answers
	// GET and DELETE with 405, so each request stands on its own and any
	// instance of the app can answer it. A client on an older revision cancels a
	// call by sending another request, which cannot reach the call without a
	// session, so the tool's ctx is not canceled.
	//
	// PropagateRequestCancellation is always on for a request on a revision
	// without sessions. Such a client abandons a call by closing the request,
	// and the tool's ctx is canceled once a write to the client fails. The SDK
	// writes a comment to a stream that has carried nothing for StreamKeepAlive,
	// so the failure shows within a few of those intervals. A JSONResponse is
	// written in one piece, so a client that left goes unnoticed until the tool
	// returns.
	//
	// SessionTimeout is how long a session may go without a request before the
	// server closes it and ends its standalone stream. Zero means five minutes
	// here, where the SDK takes zero to mean never. A negative value keeps an
	// idle session until the client deletes it, so a client that leaves without
	// a DELETE leaves its session behind. Only POST requests count: a client
	// that only listens on its stream keeps its session alive with pings.
	//
	// StreamKeepAlive is how long a stream of Server-Sent Events may carry no
	// bytes before the server writes a comment to it. Clients ignore the
	// comment, and it keeps proxies from closing an idle stream. Zero means 30
	// seconds, and a negative value writes no comments. The middleware applies
	// it to a session's standalone stream too, which the SDK leaves silent.
	// fasthttp notices a client that left only when a write fails, so the
	// comment is also what ends the stream of a client that is gone.
	//
	// Optional. Default: the SDK's defaults, except for SessionTimeout
	Transport gomcp.StreamableHTTPOptions

	// Name is the server's name, as MCP clients show it. It is ignored when
	// Server is set, because that server has its own name.
	//
	// Optional. Default: "fiber-mcp"
	Name string

	// Version is the server's version. It is ignored when Server is set.
	//
	// Optional. Default: fiber.Version
	Version string

	// AllowedOrigins lists the origins, such as "https://app.example.com", whose
	// pages may send requests to the server from a browser. A browser names the
	// page's origin in the Origin header. A request is refused with
	// ErrOriginNotAllowed unless its Origin is the scheme, host and port the
	// request was sent to or one of these entries. This stops a page a user
	// visits from driving a server that the user's browser can reach. A request
	// without an Origin header, which is how clients other than browsers send
	// theirs, is served.
	//
	// Entries are read the way the CORS middleware reads AllowOrigins. An entry
	// can cover the subdomains of a host, as in "https://*.example.com", or be
	// the origin of an app's own pages, such as "tauri://localhost". "*" allows
	// every origin. New panics on an entry that is not an origin.
	//
	// Optional. Default: none, which allows only the origin the request was sent to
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
