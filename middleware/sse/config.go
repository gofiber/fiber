package sse

import (
	"time"

	"github.com/gofiber/fiber/v3"
)

// Handler writes events to a single SSE stream.
type Handler func(c fiber.Ctx, stream *Stream) error

// Config defines the config for the SSE handler.
type Config struct {
	// Handler writes events to the stream.
	//
	// Required.
	Handler Handler

	// OnClose is called when the stream ends, with the handler's error or, when it
	// returned nil, the one that ended the stream (see Stream.Err), such as
	// ErrWriteTimeout or ErrShutdown.
	//
	// Optional. Default: nil
	OnClose func(c fiber.Ctx, err error)

	// OnDiscard is called instead of Handler and OnClose when the response body is
	// closed before the server reads it, so the stream never starts: another
	// middleware or the error handler replaced the response, the request was a
	// HEAD request, or the timeout middleware answered it. Use it to stop work
	// started for the stream. c is the stream's request, as in OnClose.
	//
	// Optional. Default: nil
	OnDiscard func(c fiber.Ctx)

	// Retry controls the reconnection delay sent to clients.
	// Values less than or equal to zero disable the initial retry field: the
	// stream then starts with an empty comment, which like that field takes the
	// response header to the client before Handler has an event to send.
	//
	// Optional. Default: 0
	Retry time.Duration

	// HeartbeatInterval controls comment heartbeats used to keep intermediaries
	// from closing idle streams and to detect disconnected clients.
	// When DisableHeartbeat is false, values less than or equal to zero are
	// replaced by the default interval.
	//
	// Optional. Default: 15 * time.Second
	HeartbeatInterval time.Duration

	// WriteTimeout bounds each write of the stream to the client. A client that
	// keeps its connection open without reading makes a write block instead of
	// fail: once the server has been writing for this long, the connection is
	// closed and the stream ends with ErrWriteTimeout. While the stream is sent,
	// it takes the place of the server's WriteTimeout, which bounds the whole
	// response. Over HTTP/2, that still ends a connection which takes nothing
	// for so long. Values less than or equal to zero disable it.
	//
	// Optional. Default: 0
	WriteTimeout time.Duration

	// DisableHeartbeat disables automatic comment heartbeats.
	//
	// Optional. Default: false
	DisableHeartbeat bool

	// KeepOpenOnShutdown leaves the stream to Handler when the app or its server
	// shuts down, instead of ending it with ErrShutdown. The shutdown then waits
	// for Handler to return, up to its timeout, which suits a stream that ends on
	// its own, such as a model's answer that a shutdown should not cut off.
	//
	// Optional. Default: false
	KeepOpenOnShutdown bool
}

// ConfigDefault is the default config.
var ConfigDefault = Config{
	Handler:            nil,
	OnClose:            nil,
	OnDiscard:          nil,
	Retry:              0,
	HeartbeatInterval:  15 * time.Second,
	WriteTimeout:       0,
	DisableHeartbeat:   false,
	KeepOpenOnShutdown: false,
}

// Helper function to set default values.
func configDefault(config ...Config) Config {
	if len(config) < 1 {
		return ConfigDefault
	}

	cfg := config[0]
	if !cfg.DisableHeartbeat && cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = ConfigDefault.HeartbeatInterval
	}
	return cfg
}
