// Package fiber is a stub with the part of the Fiber API that the tests use.
// The analyzer knows Fiber from its model, so the bodies are empty.
package fiber

import (
	"bufio"
	"context"
	"mime/multipart"

	"github.com/valyala/fasthttp"
)

type Handler = func(Ctx) error

type Ctx interface {
	Abandon()
	App() *App
	Bind() *Bind
	Body() []byte
	Context() context.Context
	Authorization() (scheme, credentials string)
	FormFile(key string) (*multipart.FileHeader, error)
	Get(key string, defaultValue ...string) string
	Hostname() string
	IP() string
	Locals(key any, value ...any) any
	Method(override ...string) string
	Next() error
	Params(key string, defaultValue ...string) string
	Queries() map[string]string
	Query(key string, defaultValue ...string) string
	Req() Req
	Request() *fasthttp.Request
	RequestCtx() *fasthttp.RequestCtx
	Res() Res
	Response() *fasthttp.Response
	SendStatus(status int) error
	SendStreamWriter(streamWriter func(*bufio.Writer)) error
	SendString(body string) error
}

type CustomCtx interface {
	Ctx
	Reset(fctx *fasthttp.RequestCtx)
}

type Req interface {
	Get(key string, defaultValue ...string) string
	Method(override ...string) string
}

type Res interface {
	Body() []byte
	Get(key string, defaultValue ...string) string
	SendString(body string) error
}

type DefaultCtx struct {
	DefaultReq
	DefaultRes
}

func (*DefaultCtx) Abandon() {}

func (*DefaultCtx) App() *App { return nil }

func (*DefaultCtx) Next() error { return nil }

type DefaultReq struct{}

func (*DefaultReq) Get(string, ...string) string { return "" }

func (*DefaultReq) Query(string, ...string) string { return "" }

type DefaultRes struct{}

func (*DefaultRes) SendString(string) error { return nil }

type Bind struct{}

func (*Bind) All(any) error { return nil }

func (*Bind) JSON(any) error { return nil }

func (*Bind) Query(any) error { return nil }

type App struct{}

func New() *App { return &App{} }

func (*App) Get(string, any, ...any) {}

func (*App) Use(...any) {}

func (*App) GetString(s string) string { return s }

type GenericType interface {
	~string | ~int | ~bool
}

func Query[V GenericType](Ctx, string, ...V) V {
	var v V
	return v
}

type Error struct {
	Message string
	Code    int
}

func (e *Error) Error() string { return e.Message }

func NewError(code int, message ...string) *Error {
	err := &Error{Code: code}
	if len(message) > 0 {
		err.Message = message[0]
	}
	return err
}
