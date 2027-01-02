package client

import (
	"errors"
)

var (
	errResponseChanTypeAssertion = errors.New("failed to type-assert to *Response")
	errChanErrorTypeAssertion    = errors.New("failed to type-assert to chan error")
	errRequestTypeAssertion      = errors.New("failed to type-assert to *Request")
	errFileTypeAssertion         = errors.New("failed to type-assert to *File")
	errCookieJarTypeAssertion    = errors.New("failed to type-assert to *CookieJar")
	errSyncPoolBuffer            = errors.New("failed to retrieve buffer from a sync.Pool")

	// ErrRedirectDowngrade is returned when a redirect leads from an HTTPS origin
	// to plaintext HTTP, on every transport. Set MaxRedirects to 0 to take such a
	// hop yourself instead.
	ErrRedirectDowngrade = errors.New("client: HTTPS to HTTP redirect blocked")

	// ErrRedirectTrailers is returned when a redirect that drops the request body finds
	// its trailer section announcing more than fieldname.MaxTrailers names, which the
	// section goes with. Set MaxRedirects to 0 to take such a hop yourself instead.
	ErrRedirectTrailers = errors.New("client: too many trailer names to follow a redirect")

	// ErrRedirectFixedAddr is returned when a client with a cookie jar that was built on a HostClient or an
	// LBClient is redirected to another hostname. It dials its own address whatever the URL says, so the server
	// that redirected would receive that host's cookies. Set MaxRedirects to 0 to take such a hop yourself instead.
	ErrRedirectFixedAddr = errors.New("client: redirect to another host blocked for a fixed-address client with a cookie jar")
)
