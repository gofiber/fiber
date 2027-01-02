package logger

import (
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer"
)

// Data is a struct to define some variables to use in custom logger function.
// TemplateChain and LogFuncChain are compiled once per middleware instance and
// shared across requests; custom LoggerFunc implementations must treat them as
// read-only.
type Data struct {
	Start         time.Time
	Stop          time.Time
	ChainErr      error
	refusal       *fiber.Error  // why the server refused the request, or nil
	answer        answer.Answer // what the client gets
	req           requestLine   // the request line as it reached the logger, logged for a timed-out request
	Timestamp     string
	Pid           string
	ErrPaddingStr string
	TemplateChain [][]byte
	LogFuncChain  []LogFunc
}

// requestLine is what the tags log of the request line and its host, copied before c.Next: the handler of a
// timed-out request may still override or rewrite them (c.Path, c.Method, rewrite, adaptor).
type requestLine struct {
	method   string
	path     []byte
	url      []byte
	protocol []byte
	host     []byte
}
