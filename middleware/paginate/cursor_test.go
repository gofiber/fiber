package paginate

import (
	"bytes"
	"strconv"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/stretchr/testify/require"
)

// Test_SignedCursor covers cursors signed with CursorSecret: the cursors the
// handler makes round-trip, and a cursor whose payload or signature was
// changed, that was signed with another secret or for the other direction,
// or that carries no signature, is answered 400.
func Test_SignedCursor(t *testing.T) {
	t.Parallel()
	secret := bytes.Repeat([]byte{7}, 32)
	app := fiber.New()
	app.Use(New(Config{CursorSecret: secret, PreviousCursorKey: "before"}))
	app.Get("/", func(c fiber.Ctx) error {
		info, ok := FromContext(c)
		if !ok {
			return fiber.ErrBadRequest
		}
		id, ok := info.CursorValues()["id"].(float64)
		if !ok {
			id = 0
		}
		if err := info.SetNextCursor(map[string]any{"id": int(id) + 1}); err != nil {
			return err
		}
		if err := info.SetPreviousCursor(map[string]any{"id": int(id)}); err != nil {
			return err
		}
		c.Set("X-Next", info.NextCursor)
		c.Set("X-Previous", info.PreviousCursor)
		return c.SendString(strconv.Itoa(int(id)))
	})

	resp := apptest.ExpectBody(t, app, "/", fiber.StatusOK, "0")
	next, previous := resp.Header.Get("X-Next"), resp.Header.Get("X-Previous")
	payload, mac, signed := strings.Cut(next, ".")
	require.True(t, signed, next)
	apptest.ExpectBody(t, app, "/?cursor="+next, fiber.StatusOK, "1")
	apptest.ExpectBody(t, app, "/?before="+previous, fiber.StatusOK, "0")

	// {"id":5} is valid JSON, so only the signature can refuse it.
	forged, err := encodeCursor(map[string]any{"id": 5}, nil, nil, cursorNext)
	require.NoError(t, err)
	require.NotEqual(t, payload, forged)
	otherSecret, err := encodeCursor(map[string]any{"id": 1}, nil, bytes.Repeat([]byte{8}, 32), cursorNext)
	require.NoError(t, err)
	flipped := []byte(mac)
	flipped[0] ^= 'A' ^ 'B'
	// The last of the 43 characters of a 32-byte MAC holds 4 bits and 2 zero
	// padding bits: another character that differs in a padding bit decodes to
	// the same MAC, but is not the spelling SetNextCursor made.
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	respelled := []byte(mac)
	respelled[len(respelled)-1] = alphabet[strings.IndexByte(alphabet, mac[len(mac)-1])^1]
	for _, tc := range []struct{ name, target string }{
		{"payload changed", "/?cursor=" + forged + "." + mac},
		{"signature changed", "/?cursor=" + payload + "." + string(flipped)},
		{"no signature", "/?cursor=" + payload},
		{"empty signature", "/?cursor=" + payload + "."},
		{"signature spelled with another last character", "/?cursor=" + payload + "." + string(respelled)},
		{"signature with a line break", "/?cursor=" + payload + "." + mac[:20] + "%0A" + mac[20:]},
		{"signature with a trailing CRLF", "/?cursor=" + payload + "." + mac + "%0D%0A"},
		{"another secret", "/?cursor=" + otherSecret},
		{"next cursor sent backward", "/?before=" + next},
		{"previous cursor sent forward", "/?cursor=" + previous},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			apptest.ExpectBody(t, app, tc.target, fiber.StatusBadRequest, "invalid cursor")
		})
	}

	t.Run("signed cursor without a secret", func(t *testing.T) {
		t.Parallel()
		apptest.ExpectBody(t, paginateTestApp(), "/?cursor="+next, fiber.StatusBadRequest, "invalid cursor")
	})
}

// Test_SignedCursorLength covers the length limit of a signed cursor, which
// counts the signature: a token that fits unsigned can be too long signed.
func Test_SignedCursorLength(t *testing.T) {
	t.Parallel()
	// The JSON of this map is 1530 bytes, whose base64url takes 2040 characters.
	values := map[string]any{"id": strings.Repeat("a", 1521)}
	unsigned := configDefault()
	require.NoError(t, (&PageInfo{config: &unsigned}).SetNextCursor(values))

	signed := configDefault(Config{CursorSecret: bytes.Repeat([]byte{7}, 32)})
	p := &PageInfo{config: &signed}
	require.ErrorIs(t, p.SetNextCursor(values), ErrCursorEncode)
	require.Empty(t, p.NextCursor)
	require.False(t, p.HasMore)
}

// Test_CursorSecretLength covers the secrets New accepts: none (nil), or at
// least the 32 bytes of a SHA-256 output. An empty secret is refused, so a
// secret that failed to load does not leave cursors unsigned.
func Test_CursorSecretLength(t *testing.T) {
	t.Parallel()
	require.Panics(t, func() { New(Config{CursorSecret: make([]byte, 31)}) })
	// What []byte(os.Getenv("CURSOR_SECRET")) gives while the variable is unset.
	require.Panics(t, func() { New(Config{CursorSecret: []byte("")}) })
	require.NotPanics(t, func() { New(Config{CursorSecret: make([]byte, 32)}) })
	require.NotPanics(t, func() { New(Config{}) })
}

// Test_CursorValuesSigned covers CursorValues on a PageInfo whose cursor the
// middleware did not decode: it checks the signature too.
func Test_CursorValuesSigned(t *testing.T) {
	t.Parallel()
	cfg := configDefault(Config{CursorSecret: bytes.Repeat([]byte{7}, 32)})
	token, err := encodeCursor(map[string]any{"id": 3}, nil, cfg.CursorSecret, cursorNext)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"id": float64(3)}, (&PageInfo{Cursor: token, config: &cfg}).CursorValues())

	payload, _, signed := strings.Cut(token, ".")
	require.True(t, signed, token)
	require.Nil(t, (&PageInfo{Cursor: payload, config: &cfg}).CursorValues())

	// A backward cursor is checked for its own direction.
	previous, err := encodeCursor(map[string]any{"id": 2}, nil, cfg.CursorSecret, cursorPrevious)
	require.NoError(t, err)
	backward := &PageInfo{Cursor: previous, Backward: true, config: &cfg}
	require.Equal(t, map[string]any{"id": float64(2)}, backward.CursorValues())
	require.Nil(t, (&PageInfo{Cursor: previous, config: &cfg}).CursorValues())
}
