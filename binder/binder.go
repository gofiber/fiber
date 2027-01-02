package binder

import (
	"errors"
	"fmt"
	"sync"
)

const (
	bindingURI        = "uri"
	bindingForm       = "form"
	bindingQuery      = "query"
	bindingHeader     = "header"
	bindingRespHeader = "respHeader"
	bindingCookie     = "cookie"
)

// Binder errors
var (
	ErrSuitableContentNotFound = errors.New("binder: suitable content not found to parse body")
	ErrMapNotConvertible       = errors.New("binder: map is not convertible to map[string]string or map[string][]string")
	ErrMapNilDestination       = errors.New("binder: map destination is nil and cannot be initialized")
	ErrInvalidDestinationValue = errors.New("binder: invalid destination value")
	ErrUnmatchedBrackets       = errors.New("unmatched brackets")
	ErrKeyTooDeep              = errors.New("binder: key is nested too deeply")
	ErrTooManyElements         = errors.New("binder: keys index too many nested slice elements")
	ErrFormContentEncoding     = errors.New("binder: the form parser does not undo the form's Content-Encoding as Body does")
)

var errPoolTypeAssertion = errors.New("failed to type-assert to T")

var HeaderBinderPool = sync.Pool{
	New: func() any {
		return &HeaderBinding{}
	},
}

var RespHeaderBinderPool = sync.Pool{
	New: func() any {
		return &RespHeaderBinding{}
	},
}

var CookieBinderPool = sync.Pool{
	New: func() any {
		return &CookieBinding{}
	},
}

var QueryBinderPool = sync.Pool{
	New: func() any {
		return &QueryBinding{}
	},
}

var FormBinderPool = sync.Pool{
	New: func() any {
		return &FormBinding{}
	},
}

var URIBinderPool = sync.Pool{
	New: func() any {
		return &URIBinding{}
	},
}

var XMLBinderPool = sync.Pool{
	New: func() any {
		return &XMLBinding{}
	},
}

var JSONBinderPool = sync.Pool{
	New: func() any {
		return &JSONBinding{}
	},
}

var CBORBinderPool = sync.Pool{
	New: func() any {
		return &CBORBinding{}
	},
}

var MsgPackBinderPool = sync.Pool{
	New: func() any {
		return &MsgPackBinding{}
	},
}

// GetFromThePool retrieves a binder from the provided sync.Pool and panics if
// the stored value cannot be cast to the requested type.
func GetFromThePool[T any](pool *sync.Pool) T {
	binder, ok := pool.Get().(T)
	if !ok {
		panic(errPoolTypeAssertion)
	}

	return binder
}

// PutToThePool returns the binder to the provided sync.Pool.
func PutToThePool[T any](pool *sync.Pool, binder T) {
	pool.Put(binder)
}

// decodeBody runs a decoder on the body of a request, and makes an error of its panic. The client picks the decoder with
// the Content-Type, for every route that binds a body, and Fiber does not recover from a panic by itself: a body that a
// decoder panics on would end the server. The JSON decoder does without it. Encoding/json panics only in the app's own
// methods or for a destination type it cannot fill, which belongs in the recover middleware.
func decodeBody(decode func(body []byte, out any) error, body []byte, out any) (err error) { //nolint:nonamedreturns // the deferred call turns a panic into the error
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("binder: the decoder panicked: %v", recovered)
		}
	}()
	return decode(body, out)
}
