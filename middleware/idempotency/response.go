package idempotency

// response is a struct that represents the response of a request.
// generation tool `go install github.com/tinylib/msgp@latest`
//
// Idempotency payloads are stored in backing storage, so keep headers/bodies bounded.
//
//go:generate msgp -o=response_msgp.go -tests=true -unexported
type response struct {
	Headers map[string][]string `msg:"hs,limit=1024"` // HTTP header count norms are well below this.

	Body []byte `msg:"b"` // Idempotency bodies are bounded by storage policy, not msgp limits.
	// Replaced names the headers of which the handler replaced or deleted a line earlier middleware had set. Headers
	// holds every line such a header was sent with, and a replay sends those alone. It is empty in a response an earlier
	// version stored, and in one with more lines or names than maxStoredHeaders.
	Replaced []string `msg:"rp,omitempty,limit=1024"` // Left out when empty.
	// Fingerprint is the SHA-256 digest of the request the response answers, when Config.Fingerprint is
	// set, and empty otherwise.
	Fingerprint []byte `msg:"fp,omitempty,zerocopy"` // Left out when empty; compared within the request only, so it may share the stored bytes.
	// Route is the SHA-256 digest of the method, the host and the path of the request the response answers. It is empty in
	// a response an earlier version stored.
	Route      []byte `msg:"rt,omitempty,zerocopy"` // Left out when empty; compared within the request only, so it may share the stored bytes.
	StatusCode int    `msg:"sc"`
}

// maxStoredHeaders is the limit in the tags of response, which only the decoder enforces: on the header names, on the
// lines of one header and on the replaced names.
const maxStoredHeaders = 1024
