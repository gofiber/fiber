// Package fasthttp is a stub with the part of the fasthttp API that the tests use.
package fasthttp

type RequestCtx struct {
	Request  Request
	Response Response
}

func (*RequestCtx) PostBody() []byte { return nil }

func (*RequestCtx) QueryArgs() *Args { return nil }

func (*RequestCtx) UserValue(any) any { return nil }

type Request struct {
	Header RequestHeader
}

func (*Request) Body() []byte { return nil }

func (*Request) BodyGunzip() ([]byte, error) { return nil, nil }

func (*Request) URI() *URI { return nil }

type RequestHeader struct{}

func (*RequestHeader) Peek(string) []byte { return nil }

func (*RequestHeader) AppendBytes(dst []byte) []byte { return dst }

type Response struct{}

func (*Response) Body() []byte { return nil }

type Args struct{}

func (*Args) Peek(string) []byte { return nil }

type URI struct{}

func (*URI) Path() []byte { return nil }

func (*URI) String() string { return "" }
