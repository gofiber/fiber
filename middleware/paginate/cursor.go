package paginate

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/gofiber/utils/v2"
)

// minCursorSecretLen is the shortest Config.CursorSecret New accepts: the
// output size of SHA-256, as RFC 2104 Section 3 advises against shorter keys.
const minCursorSecretLen = sha256.Size

// cursorMACContext starts what the MAC of a cursor covers, so that a MAC made
// with the same secret for another purpose does not pass for a cursor's.
const cursorMACContext = "fiber paginate cursor\x00"

// errInvalidCursor is the error decodeCursor returns for a token it refuses.
var errInvalidCursor = errors.New("paginate: invalid cursor")

// cursorDirection is the way a cursor pages, which the MAC of a signed cursor
// covers, so that the cursor of a previous page cannot be sent as the cursor
// of a next one, and the other way around.
type cursorDirection string

const (
	cursorNext     cursorDirection = "next"
	cursorPrevious cursorDirection = "previous"
)

// encodeCursor encodes values into a cursor token: the unpadded base64url of
// their JSON and, with a secret, a '.' and the base64url of the HMAC-SHA256 of
// that payload and the cursor's direction.
func encodeCursor(
	values map[string]any, marshal utils.JSONMarshal, secret []byte, direction cursorDirection,
) (string, error) {
	if marshal == nil {
		marshal = json.Marshal
	}
	data, err := marshal(values)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrCursorEncode, err)
	}

	token := base64.RawURLEncoding.EncodeToString(data)
	if len(secret) > 0 {
		token += "." + base64.RawURLEncoding.EncodeToString(cursorMAC(secret, direction, token))
	}
	if len(token) > maxCursorLen {
		return "", fmt.Errorf("%w: cursor token exceeds maximum length (%d)", ErrCursorEncode, maxCursorLen)
	}
	return token, nil
}

// decodeCursor decodes a cursor token into its values. With a secret, the
// token must carry the signature encodeCursor gives the payload for the same
// direction, spelled as encodeCursor spells it, which is checked, in constant
// time, before the JSON is read.
func decodeCursor(
	token string, unmarshal utils.JSONUnmarshal, secret []byte, direction cursorDirection,
) (map[string]any, error) {
	payload := token
	if len(secret) > 0 {
		// base64url has no '.', so the first one ends the payload. A token
		// without one has an empty signature, which matches no MAC.
		var signature string
		payload, signature, _ = strings.Cut(token, ".")
		// The signature is compared as encodeCursor spells it, not decoded,
		// so a cursor has one valid spelling: base64 decoding also takes
		// another last character that differs in a padding bit, and skips
		// line breaks.
		want := base64.RawURLEncoding.EncodeToString(cursorMAC(secret, direction, payload))
		if !hmac.Equal(utils.UnsafeBytes(signature), utils.UnsafeBytes(want)) {
			return nil, errInvalidCursor
		}
	}

	// DecodeString skips line breaks, but a decoder must reject characters
	// outside the base64url alphabet (RFC 4648 Section 3.3).
	if strings.ContainsAny(payload, "\r\n") {
		return nil, errInvalidCursor
	}
	data, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, errInvalidCursor
	}
	if unmarshal == nil {
		unmarshal = json.Unmarshal
	}
	var values map[string]any
	if err := unmarshal(data, &values); err != nil {
		return nil, errInvalidCursor
	}
	return values, nil
}

// cursorMAC returns the HMAC-SHA256 under secret of the context string, the
// direction of the cursor, a NUL that ends it, and the cursor's payload.
func cursorMAC(secret []byte, direction cursorDirection, payload string) []byte {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(cursorMACContext))   //nolint:errcheck // hash.Hash.Write for std hashes never errors
	_, _ = mac.Write([]byte(direction + "\x00")) //nolint:errcheck // hash.Hash.Write for std hashes never errors
	_, _ = mac.Write(utils.UnsafeBytes(payload)) //nolint:errcheck // hash.Hash.Write for std hashes never errors
	return mac.Sum(nil)
}
