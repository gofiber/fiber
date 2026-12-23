package idempotency

import (
	"errors"

	"github.com/tinylib/msgp/msgp"
)

var errTrailingBytes = errors.New("bytes after the end of the response")

// response is a struct that represents the response of a request.
// generation tool `go install github.com/tinylib/msgp@latest`
//
// No field has a msgp limit: only the decoder enforces one, so a response past it would be stored and then fail every
// retry. decode is what keeps a corrupt entry from allocating for more headers than it holds.
//
//go:generate msgp -o=response_msgp.go -tests=true -unexported
type response struct {
	Headers map[string][]string `msg:"hs"`

	Body []byte `msg:"b"` // Idempotency bodies are bounded by storage policy, not msgp limits.
	// Replaced names the headers of which the handler replaced or deleted a line earlier middleware had set. Headers
	// holds every line such a header was sent with, and a replay sends those alone. It is empty in a response an earlier
	// version stored.
	Replaced []string `msg:"rp,omitempty"` // Left out when empty.
	// Fingerprint is the SHA-256 digest of the request the response answers, when Config.Fingerprint is
	// set, and empty otherwise.
	Fingerprint []byte `msg:"fp,omitempty,zerocopy"` // Left out when empty; compared within the request only, so it may share the stored bytes.
	// Route is the SHA-256 digest of the method, the host and the path of the request the response answers. It is empty in
	// a response an earlier version stored.
	Route      []byte `msg:"rt,omitempty,zerocopy"` // Left out when empty; compared within the request only, so it may share the stored bytes.
	StatusCode int    `msg:"sc"`
}

// decode reads a stored entry. UnmarshalMsg allocates for as many headers as the entry says it has before it reads
// them, so msgp.Skip walks the entry first: it allocates nothing and fails if the entry ends before the last of them.
// On a 32-bit build, the count of a map can wrap around in msgp.Skip, which then stops early and leaves bytes behind.
func (r *response) decode(entry []byte) error {
	rest, err := msgp.Skip(entry)
	if err != nil {
		return err //nolint:wrapcheck // the caller wraps it, as it does the error of UnmarshalMsg
	}
	if len(rest) != 0 {
		return errTrailingBytes
	}
	_, err = r.UnmarshalMsg(entry)
	return err
}
