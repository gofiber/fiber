package session

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/clocktest"
	"github.com/gofiber/fiber/v3/internal/sessionvalue"
	"github.com/gofiber/fiber/v3/internal/storage/memory"
	"github.com/gofiber/fiber/v3/internal/storagetest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func Test_Session(t *testing.T) {
	t.Parallel()
	store := NewStore()
	app := fiber.New()

	sess, _ := sessionTestFresh(t, store)
	require.True(t, sess.Fresh())
	token := sess.ID()
	require.NoError(t, sess.Save())

	// set session using default cookie extractor
	sess = loadSession(t, app, store, token)
	require.False(t, sess.Fresh())
	require.Equal(t, []any{}, sess.Keys())
	require.Nil(t, sess.Get("name"))

	sess.Set("name", "john")
	require.Equal(t, "john", sess.Get("name"))
	require.Equal(t, []any{"name"}, sess.Keys())

	sess.Delete("name")
	require.Nil(t, sess.Get("name"))
	require.Equal(t, []any{}, sess.Keys())

	id := sess.ID()
	require.Equal(t, token, id)

	// save the old session first
	require.NoError(t, sess.Save())

	// requesting entirely new context to prevent falsy tests
	sess, _ = sessionTestFresh(t, store)
	require.True(t, sess.Fresh())

	// this id should be randomly generated as session key was deleted
	require.Len(t, sess.ID(), 43)

	// when we use the original session for the second time
	// the session be should be same if the session is not expired
	sess = loadSession(t, app, store, id)
	require.False(t, sess.Fresh())
	require.Equal(t, sess.id, id)
}

// sessionTestBasicValues is one value of each basic type that a session stores
// without registering it, named after its type.
var sessionTestBasicValues = []struct {
	value any
	name  string
}{
	{name: "bool", value: true},
	{name: "string", value: "str"},
	{name: "int", value: 13},
	{name: "int8", value: int8(13)},
	{name: "int16", value: int16(13)},
	{name: "int32", value: int32(13)},
	{name: "int64", value: int64(13)},
	{name: "uint", value: uint(13)},
	{name: "uint8", value: uint8(13)},
	{name: "uint16", value: uint16(13)},
	{name: "uint32", value: uint32(13)},
	{name: "uint64", value: uint64(13)},
	{name: "uintptr", value: uintptr(13)},
	{name: "byte", value: byte('k')},
	{name: "rune", value: 'k'},
	{name: "float32", value: float32(13)},
	{name: "float64", value: float64(13)},
	{name: "complex64", value: complex64(13)},
	{name: "complex128", value: complex128(13)},
}

func Test_Session_Types(t *testing.T) {
	t.Parallel()
	store := NewStore()
	app := fiber.New()
	ctx := apptest.Ctx(t, app)
	ctx.Request().Header.SetCookie("session_id", "123")

	sess, err := store.Get(ctx)
	require.NoError(t, err)
	require.True(t, sess.Fresh())

	// the session string is no longer be 123
	newSessionIDString := sess.ID()

	type User struct {
		Name string
	}
	store.RegisterType(User{})
	vuser := User{Name: "John"}
	sess.Set("vuser", vuser)
	for _, v := range sessionTestBasicValues {
		sess.Set("v"+v.name, v.value)
	}
	require.NoError(t, sess.Save())

	sess.Release()
	sess = loadSession(t, app, store, newSessionIDString)
	require.False(t, sess.Fresh())

	// get value, which must come back with the type it went in with
	require.Equal(t, vuser, sess.Get("vuser"))
	for _, v := range sessionTestBasicValues {
		require.Equal(t, v.value, sess.Get("v"+v.name), v.name)
	}
}

func Test_Session_Store_Reset(t *testing.T) {
	t.Parallel()
	store := NewStore()
	app := fiber.New()
	ctx := apptest.Ctx(t, app)

	sess, err := store.Get(ctx)
	require.NoError(t, err)
	require.True(t, sess.Fresh())
	sess.Set("hello", "world")
	ctx.Request().Header.SetCookie("session_id", sess.ID())
	require.NoError(t, sess.Save())

	require.NoError(t, store.Reset(ctx))
	id := sess.ID()

	sess.Release()

	// make sure the session is recreated
	sess = loadSession(t, app, store, id)
	require.True(t, sess.Fresh())
	require.Nil(t, sess.Get("hello"))
}

// conventions:ignore parallel: legacy, sequential before the rule; make it parallel and delete this line
func Test_Session_KeyTypes(t *testing.T) {
	// Note: This test cannot run in parallel because it registers types
	// in the global gob registry via store.RegisterType(), which would
	// cause race conditions with other parallel tests.

	store := NewStore()
	app := fiber.New()
	ctx := apptest.Ctx(t, app)

	sess, err := store.Get(ctx)
	require.NoError(t, err)
	require.True(t, sess.Fresh())

	type Person struct {
		Name string
	}

	type unexportedKey int

	store.RegisterType(Person{})
	store.RegisterType(unexportedKey(0))

	type unregisteredKeyType int
	type unregisteredValueType int

	// verify unregistered keys types are not allowed
	var (
		unregisteredKey   unregisteredKeyType
		unregisteredValue unregisteredValueType
	)
	sess.Set(unregisteredKey, "test")
	require.Error(t, sess.Save())
	sess.Delete(unregisteredKey)
	require.NoError(t, sess.Save())
	sess.Set("abc", unregisteredValue)
	require.Error(t, sess.Save())
	sess.Delete("abc")
	require.NoError(t, sess.Save())

	require.NoError(t, sess.Reset())
	sess.Release()

	// Get a new session after reset
	sess, err = store.Get(ctx)
	require.NoError(t, err)
	require.True(t, sess.Fresh())

	// every basic type and the registered ones, each stored as a key holding a value equal to it
	keys := make([]any, 0, len(sessionTestBasicValues)+2)
	for _, v := range sessionTestBasicValues {
		keys = append(keys, v.value)
	}
	keys = append(keys, Person{Name: "John"}, unexportedKey(13))

	for _, key := range keys {
		sess.Set(key, key)
	}

	id := sess.ID()
	ctx.Request().Header.SetCookie("session_id", id)
	require.NoError(t, sess.Save())

	sess.Release()

	sess = loadSession(t, app, store, id)
	require.False(t, sess.Fresh())
	for _, key := range keys {
		require.Equal(t, key, sess.Get(key))
	}
}

// Saving writes the session ID to every sink of the store's extractor that can
// be written back to: the cookie of a cookie extractor and the response header
// of a header one, whatever the chain around them. A source that is read-only
// (query, form) is never written.
func Test_Session_Save(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		header    string // the response header that has to carry the ID; empty if none does
		name      string
		extractor extractors.Extractor // the zero value is the default, the cookie "session_id"
		cookie    bool                 // whether the "session_id" cookie has to carry the ID
	}{
		{name: "save to cookie", cookie: true},
		{name: "save to header", extractor: extractors.FromHeader("session_id"), header: "session_id"},
		// Chained extractors: both the cookie and the header are set when both are present.
		{
			name:      "cookie and header chain",
			extractor: extractors.Chain(extractors.FromCookie("session_id"), extractors.FromHeader("x-session-id")),
			cookie:    true,
			header:    "x-session-id",
		},
		{
			name:      "header and cookie chain",
			extractor: extractors.Chain(extractors.FromHeader("x-session-id"), extractors.FromCookie("session_id")),
			cookie:    true,
			header:    "x-session-id",
		},
		// Only query/form extractors: nothing is set on the response.
		{
			name:      "only SourceOther extractors - no response setting",
			extractor: extractors.Chain(extractors.FromQuery("session_id"), extractors.FromForm("session_id")),
		},
		// The query is ignored for the response, the cookie and the header are not.
		{
			name:      "mixed chain with SourceOther",
			extractor: extractors.Chain(extractors.FromCookie("session_id"), extractors.FromQuery("session_id"), extractors.FromHeader("x-session-id")),
			cookie:    true,
			header:    "x-session-id",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess, ctx := sessionTestFresh(t, NewStore(Config{Extractor: tc.extractor}))
			sess.Set("name", "john")
			require.NoError(t, sess.Save())

			cookie := ctx.Response().Header.PeekCookie("session_id")
			if tc.cookie {
				require.NotNil(t, cookie)
				require.Contains(t, string(cookie), sess.ID())
			} else {
				require.Nil(t, cookie)
			}

			if tc.header != "" {
				require.Equal(t, sess.ID(), string(ctx.Response().Header.Peek(tc.header)))
			} else {
				require.Empty(t, string(ctx.Response().Header.Peek("session_id")))
			}
		})
	}
}

// Test_Session_ExtractorPreservation verifies that the extractor which actually
// supplied the incoming session ID drives the write-back decision, preventing
// a session ID read from a read-only source (query/form/param) from being
// promoted into cookies/headers for an existing session (session fixation).
func Test_Session_ExtractorPreservation(t *testing.T) {
	t.Parallel()
	t.Run("read-only winner is not promoted for existing session", func(t *testing.T) {
		t.Parallel()
		// Chain prefers the cookie, but also accepts a read-only query source.
		store := NewStore(Config{
			Extractor: extractors.Chain(extractors.FromCookie("session_id"), extractors.FromQuery("session_id")),
		})
		app := fiber.New()

		// First request: create and persist a session (written to the cookie).
		ctx1 := apptest.Ctx(t, app)
		sess, err := store.Get(ctx1)
		require.NoError(t, err)
		sess.Set("name", "john")
		require.NoError(t, sess.Save())
		id := sess.ID()
		require.NotNil(t, ctx1.Response().Header.PeekCookie("session_id"))
		sess.Release()

		// Second request: the existing ID is provided only via the query string
		// (an attacker-controllable, read-only source).
		ctx2 := apptest.Ctx(t, app)
		ctx2.Request().SetRequestURI("/path?session_id=" + id)

		sess2, err := store.Get(ctx2)
		require.NoError(t, err)
		require.False(t, sess2.Fresh(), "existing session must not be fresh")
		require.Equal(t, id, sess2.ID())
		require.NoError(t, sess2.Save())

		// The read-only ID must NOT be promoted into a cookie/header.
		require.Nil(t, ctx2.Response().Header.PeekCookie("session_id"))
		require.Empty(t, string(ctx2.Response().Header.Peek("session_id")))
		sess2.Release()
	})

	t.Run("fresh session still persists to writable sink", func(t *testing.T) {
		t.Parallel()
		store := NewStore(Config{
			Extractor: extractors.Chain(extractors.FromCookie("session_id"), extractors.FromQuery("session_id")),
		})
		app := fiber.New()

		// The query supplies an ID that does not exist in storage, so a fresh
		// session with a freshly generated ID is created.
		ctx := apptest.Ctx(t, app)
		ctx.Request().SetRequestURI("/path?session_id=does-not-exist")

		sess, err := store.Get(ctx)
		require.NoError(t, err)
		require.True(t, sess.Fresh(), "missing data must yield a fresh session")
		require.NotEqual(t, "does-not-exist", sess.ID(), "fresh session must use a generated ID")
		require.NoError(t, sess.Save())

		// A freshly generated ID is safe to persist to the configured cookie sink.
		cookie := ctx.Response().Header.PeekCookie("session_id")
		require.NotNil(t, cookie)
		require.Contains(t, string(cookie), sess.ID())
		require.NotContains(t, string(cookie), "does-not-exist")
		sess.Release()
	})

	t.Run("cookie winner writes back to the same cookie", func(t *testing.T) {
		t.Parallel()
		store := NewStore(Config{
			Extractor: extractors.Chain(extractors.FromCookie("session_id"), extractors.FromHeader("x-session-id")),
		})
		app := fiber.New()

		// Persist a session first.
		id := seedSession(t, app, store, nil)

		// Provide the existing ID via the cookie source.
		ctx2 := apptest.Ctx(t, app)
		ctx2.Request().Header.SetCookie("session_id", id)

		sess2, err := store.Get(ctx2)
		require.NoError(t, err)
		require.False(t, sess2.Fresh())
		require.NoError(t, sess2.Save())

		cookie := ctx2.Response().Header.PeekCookie("session_id")
		require.NotNil(t, cookie)
		require.Contains(t, string(cookie), id)
		sess2.Release()
	})
}

// Test_Session_getExtractorInfo exercises the extractor-resolution branches
// directly, including the nil-config safe default and single (non-chained)
// configured extractors.
func Test_Session_getExtractorInfo(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		sess *Session
		name string
		want []extractors.Extractor // the writable sinks, of which only Source and Key are compared
	}{
		{
			name: "nil config returns safe cookie default",
			sess: &Session{},
			want: []extractors.Extractor{{Source: extractors.SourceCookie, Key: "session_id"}},
		},
		{
			name: "single cookie extractor",
			sess: &Session{config: NewStore(Config{Extractor: extractors.FromCookie("session_id")})},
			want: []extractors.Extractor{{Source: extractors.SourceCookie, Key: "session_id"}},
		},
		{
			name: "single header extractor",
			sess: &Session{config: NewStore(Config{Extractor: extractors.FromHeader("x-session-id")})},
			want: []extractors.Extractor{{Source: extractors.SourceHeader, Key: "x-session-id"}},
		},
		{
			name: "single read-only extractor yields no writable sink",
			sess: &Session{config: NewStore(Config{Extractor: extractors.FromQuery("session_id")})},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := tc.sess.getExtractorInfo()
			require.Len(t, got, len(tc.want))
			for i, want := range tc.want {
				require.Equal(t, want.Source, got[i].Source)
				require.Equal(t, want.Key, got[i].Key)
			}
		})
	}
}

func Test_Session_Save_IdleTimeout(t *testing.T) {
	t.Parallel()
	t.Run("save to cookie", func(t *testing.T) {
		t.Parallel()
		const sessionDuration = 5 * time.Second
		store := NewStore()
		app := fiber.New()

		sess, _ := sessionTestFresh(t, store)
		sess.Set("name", "john")
		token := sess.ID()

		// expire this session in 5 seconds
		sess.SetIdleTimeout(sessionDuration)
		require.NoError(t, sess.Save())

		// here you need to get the old session yet
		sess = loadSession(t, app, store, token)
		require.Equal(t, token, sess.ID(), "session ID should match before expiration")
		require.Equal(t, "john", sess.Get("name"), "session should contain the saved value before expiration")

		// Wait on the cached clock the storage compares against, not just the
		// wall clock, or a late timestamp updater keeps the session alive.
		clocktest.SleepPast(t, sessionDuration)

		// here you should get a new session
		sess = loadSession(t, app, store, token)
		require.Nil(t, sess.Get("name"))
		require.NotEqual(t, sess.ID(), token)
	})
}

func Test_Session_Save_AbsoluteTimeout(t *testing.T) {
	t.Parallel()
	t.Run("save to cookie", func(t *testing.T) {
		t.Parallel()
		const absoluteTimeout = 2 * time.Second // extra headroom to avoid flakiness under -race
		store := NewStore(Config{IdleTimeout: absoluteTimeout, AbsoluteTimeout: absoluteTimeout})

		// force change to IdleTimeout
		store.IdleTimeout = 10 * time.Second

		app := fiber.New()

		sess, _ := sessionTestFresh(t, store)
		sess.Set("name", "john")
		token := sess.ID()
		require.NoError(t, sess.Save())

		// here you need to get the old session yet
		sess = loadSession(t, app, store, token)
		require.Equal(t, "john", sess.Get("name"))

		// just to make sure the session has been expired
		time.Sleep(absoluteTimeout + (200 * time.Millisecond))

		// here you should get a new session
		sess = loadSession(t, app, store, token)
		require.Nil(t, sess.Get("name"))
		require.NotEqual(t, sess.ID(), token)
		require.True(t, sess.Fresh())
		require.IsType(t, time.Time{}, sess.Get(absExpirationKey))

		token = sess.ID()
		sess.Set("name", "john")
		require.NoError(t, sess.Save())

		// just to make sure the session has been expired
		time.Sleep(absoluteTimeout + (200 * time.Millisecond))

		sess, err := store.GetByID(t.Context(), token)
		require.Error(t, err)
		require.ErrorIs(t, err, ErrSessionIDNotFoundInStore)
		require.Nil(t, sess)
	})
}

func Test_Session_Keys_AbsoluteTimeout(t *testing.T) {
	t.Parallel()
	store := NewStore(Config{IdleTimeout: time.Hour, AbsoluteTimeout: time.Hour})
	app := fiber.New()

	sess, _ := sessionTestFresh(t, store)
	require.Equal(t, []any{}, sess.Keys())

	// an int key with the same underlying value as the internal key is still listed
	sess.Set(0, "zero")
	sess.Set("name", "john")
	require.ElementsMatch(t, []any{0, "name"}, sess.Keys())

	// clearing every listed key keeps the absolute expiration
	deadline := sess.absExpiration()
	for _, key := range sess.Keys() {
		sess.Delete(key)
	}
	require.Equal(t, []any{}, sess.Keys())
	token := sess.ID()
	require.NoError(t, sess.Save())

	sess = loadSession(t, app, store, token)
	require.Equal(t, token, sess.ID())
	require.Equal(t, []any{}, sess.Keys())
	require.True(t, deadline.Equal(sess.absExpiration()), "the deadline must survive unchanged")
	sess.Set("name", "jane")
	require.Equal(t, []any{"name"}, sess.Keys())
}

func Test_Session_Destroy(t *testing.T) {
	t.Parallel()
	t.Run("destroy from cookie", func(t *testing.T) {
		t.Parallel()
		sess, _ := sessionTestFresh(t, NewStore())
		sess.Set("name", "fenny")
		require.NoError(t, sess.Destroy())
		require.Nil(t, sess.Get("name"))
	})

	t.Run("destroy from header", func(t *testing.T) {
		t.Parallel()
		store := NewStore(Config{Extractor: extractors.FromHeader("session_id")})
		app := fiber.New()
		id := seedSession(t, app, store, func(sess *Session) { sess.Set("name", "fenny") })

		ctx := apptest.Ctx(t, app)
		ctx.Request().Header.Set("session_id", id)
		sess, err := store.Get(ctx)
		require.NoError(t, err)
		defer sess.Release()

		require.NoError(t, sess.Destroy())
		require.Empty(t, string(ctx.Response().Header.Peek("session_id")))
	})
}

func Test_Session_Custom_Config(t *testing.T) {
	t.Parallel()
	store := NewStore(Config{IdleTimeout: time.Hour, KeyGenerator: func() string { return "very random" }})
	require.Equal(t, time.Hour, store.IdleTimeout)
	require.Equal(t, "very random", store.KeyGenerator())

	store = NewStore(Config{IdleTimeout: 0})
	require.Equal(t, ConfigDefault.IdleTimeout, store.IdleTimeout)
}

func Test_Session_Cookie(t *testing.T) {
	t.Parallel()
	sess, ctx := sessionTestFresh(t, NewStore())
	require.NoError(t, sess.Save())

	// cookie should be set on Save ( even if empty data )
	cookie := ctx.Response().Header.PeekCookie("session_id")
	require.NotNil(t, cookie)
	require.Regexp(t, `^session_id=[A-Za-z0-9\-_]{43}; max-age=\d+; path=/; SameSite=Lax$`, string(cookie))
}

// The lines ClearCookie expires the session cookie with would delete the one the middleware sends after them. Another
// line of that name is left.
func Test_Session_Cookie_AfterClearCookie(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	app.Get("/", func(c fiber.Ctx) error {
		c.ClearCookie("session_id")
		c.Res().Add(fiber.HeaderSetCookie, "session_id=kept; path=/x")
		FromContext(c).Set("name", "john")
		return nil
	})

	cookies := apptest.Expect(t, app, "/", fiber.StatusOK).Cookies()
	require.Len(t, cookies, 2)
	for _, cookie := range cookies {
		require.NotEmpty(t, cookie.Value)
	}
}

// Test_Session_Cookie_SameSite verifies every supported mode's emitted
// attribute and interaction with the Secure flag.
func Test_Session_Cookie_SameSite(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		sameSite   string // Config.CookieSameSite
		want       string // the SameSite attribute of the cookie; none may be present when empty
		secure     bool   // Config.CookieSecure
		wantSecure bool
	}{
		{name: "Lax should not force secure", sameSite: "Lax", want: "SameSite=Lax"},
		{
			name: "Lax with secure should stay secure", sameSite: "Lax", want: "SameSite=Lax", secure: true,
			wantSecure: true,
		},
		{name: "Strict should not force secure", sameSite: "Strict", want: "SameSite=Strict"},
		{
			name: "Strict with secure should stay secure", sameSite: "Strict", want: "SameSite=Strict", secure: true,
			wantSecure: true,
		},
		{name: "None should force secure", sameSite: "None", want: "SameSite=None", wantSecure: true},
		{
			name: "None with secure should stay secure", sameSite: "None", want: "SameSite=None", secure: true,
			wantSecure: true,
		},
		{name: "Case-insensitive none should force secure", sameSite: "none", want: "SameSite=None", wantSecure: true},
		{name: "Case-insensitive strict should not force secure", sameSite: "strict", want: "SameSite=Strict"},
		{name: "Disabled should omit SameSite", sameSite: fiber.CookieSameSiteDisabled},
		{
			name: "Case-insensitive disabled should preserve secure", sameSite: "DISABLED", secure: true,
			wantSecure: true,
		},
		{name: "Empty should default to Lax", want: "SameSite=Lax"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess, ctx := sessionTestFresh(t, NewStore(Config{CookieSameSite: tc.sameSite, CookieSecure: tc.secure}))

			// save session to trigger cookie setting
			require.NoError(t, sess.Save())

			cookie := string(ctx.Response().Header.PeekCookie("session_id"))
			if tc.want == "" {
				require.NotContains(t, cookie, "SameSite")
			} else {
				require.Contains(t, cookie, tc.want)
			}

			if tc.wantSecure {
				require.Contains(t, cookie, "secure")
			} else {
				require.NotContains(t, cookie, "secure")
			}
		})
	}
}

// Regression: https://github.com/gofiber/fiber/pull/1191
// conventions:ignore parallel: legacy, sequential before the rule; make it parallel and delete this line
func Test_Session_Cookie_In_Middleware_Chain(t *testing.T) {
	store := NewStore()
	ctx := apptest.Ctx(t, fiber.New())

	sess, err := store.Get(ctx)
	require.NoError(t, err)
	sess.Set("id", "1")
	require.True(t, sess.Fresh())
	id := sess.ID()
	require.NoError(t, sess.Save())

	sess.Release()

	sess, err = store.Get(ctx)
	require.NoError(t, err)
	defer sess.Release()
	sess.Set("name", "john")
	require.False(t, sess.Fresh())  // Session should not be fresh - it reuses the same ID from context locals
	require.Equal(t, id, sess.ID()) // session id should be the same

	require.Equal(t, "1", sess.Get("id"))
	require.Equal(t, "john", sess.Get("name"))
}

// Regression: https://github.com/gofiber/fiber/issues/1365
func Test_Session_Deletes_Single_Key(t *testing.T) {
	t.Parallel()
	store := NewStore()
	app := fiber.New()

	id := seedSession(t, app, store, func(sess *Session) { sess.Set("id", "1") })

	sess := loadSession(t, app, store, id)
	sess.Delete("id")
	require.NoError(t, sess.Save())

	sess = loadSession(t, app, store, id)
	require.False(t, sess.Fresh())
	require.Nil(t, sess.Get("id"))
}

func Test_Session_Reset(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	store := NewStore()

	t.Run("reset session data and id, and set fresh to be true", func(t *testing.T) {
		t.Parallel()
		// now the session is in the storage, with a value set
		originalSessionUUIDString := seedSession(t, app, store, func(sess *Session) {
			sess.Set("name", "fenny")
			sess.Set("email", "fenny@example.com")
		})

		// as the session is in the storage, session.fresh should be false
		acquiredSession := loadSession(t, app, store, originalSessionUUIDString)
		require.False(t, acquiredSession.Fresh())

		require.NoError(t, acquiredSession.Reset())
		require.NotEqual(t, originalSessionUUIDString, acquiredSession.ID())

		// acquiredSession.fresh should be true after resetting
		require.True(t, acquiredSession.Fresh())

		// Check that the session data has been reset
		require.Equal(t, []any{}, acquiredSession.Keys())

		// Set a new value for 'name' and check that it's updated
		acquiredSession.Set("name", "john")
		require.Equal(t, "john", acquiredSession.Get("name"))
		require.Nil(t, acquiredSession.Get("email"))

		require.NoError(t, acquiredSession.Save())

		// Check that the session id is not in the header or cookie anymore
		ctx := acquiredSession.ctx
		require.Empty(t, string(ctx.Response().Header.Peek("session_id")))
		require.Empty(t, string(ctx.Request().Header.Peek("session_id")))
	})
}

func Test_Session_Reset_KeepsAbsoluteTimeout(t *testing.T) {
	t.Parallel()
	const absoluteTimeout = time.Second

	// newSessionStore keeps the storage TTL out of the way; only the absolute timeout expires the session.
	newSessionStore := func() *Store {
		store := NewStore(Config{IdleTimeout: absoluteTimeout, AbsoluteTimeout: absoluteTimeout})
		store.IdleTimeout = 10 * time.Second
		return store
	}

	testCases := []struct {
		rotate func(*Session) error
		name   string
	}{
		{name: "Reset arms a new absolute expiration", rotate: (*Session).Reset},
		{name: "Regenerate keeps the absolute expiration", rotate: (*Session).Regenerate},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newSessionStore()
			app := fiber.New()

			sess, _ := sessionTestFresh(t, store)
			require.True(t, sess.Fresh())
			sess.Set("name", "john")
			require.NoError(t, sess.Save())
			token := sess.ID()

			sess = loadSession(t, app, store, token)
			require.False(t, sess.Fresh())
			require.NoError(t, tc.rotate(sess))
			require.NotEqual(t, token, sess.ID())
			require.IsType(t, time.Time{}, sess.Get(absExpirationKey), "the rotated session must carry an absolute expiration")
			sess.Set("name", "jane")
			require.NoError(t, sess.Save())
			token = sess.ID()

			time.Sleep(absoluteTimeout + 200*time.Millisecond)

			sess = loadSession(t, app, store, token)
			require.True(t, sess.Fresh(), "the rotated session must expire absolutely")
			require.Nil(t, sess.Get("name"))
			require.NotEqual(t, token, sess.ID())
		})
	}
}

// Regression: https://github.com/gofiber/fiber/issues/1395
func Test_Session_Regenerate(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	t.Run("set fresh to be true when regenerating a session", func(t *testing.T) {
		t.Parallel()
		store := NewStore()

		// now the session is in the storage
		originalSessionUUIDString := seedSession(t, app, store, nil)

		// as the session is in the storage, session.fresh should be false
		acquiredSession := loadSession(t, app, store, originalSessionUUIDString)
		require.False(t, acquiredSession.Fresh())

		require.NoError(t, acquiredSession.Regenerate())

		require.NotEqual(t, originalSessionUUIDString, acquiredSession.ID())

		// acquiredSession.fresh should be true after regenerating
		require.True(t, acquiredSession.Fresh())
	})
}

// benchSessionStores runs body as the "default" sub-benchmark, on a store with the
// default storage, and as the "storage" one, on a store with a memory storage of its own.
func benchSessionStores(b *testing.B, body func(b *testing.B, app *fiber.App, store *Store)) {
	b.Helper()
	b.Run("default", func(b *testing.B) { body(b, fiber.New(), NewStore()) })
	b.Run("storage", func(b *testing.B) { body(b, fiber.New(), NewStore(Config{Storage: memory.New()})) })
}

func Benchmark_Session(b *testing.B) {
	benchSessionStores(b, func(b *testing.B, app *fiber.App, store *Store) {
		b.Helper()
		c := apptest.Ctx(b, app)
		c.Request().Header.SetCookie("session_id", "12356789")

		b.ReportAllocs()
		for b.Loop() {
			sess, _ := store.Get(c) //nolint:errcheck // We're inside a benchmark
			sess.Set("john", "doe")
			_ = sess.Save() //nolint:errcheck // We're inside a benchmark

			sess.Release()
		}
	})
}

// Benchmark_Session_ChainExtractor measures the lookup a chain-configured store
// does per request. The user values are reset every iteration because a reused
// context answers from the cached session-ID local and never reaches the
// extractor.
func Benchmark_Session_ChainExtractor(b *testing.B) {
	app := fiber.New()
	store := NewStore(Config{
		Extractor: extractors.Chain(extractors.FromHeader("X-Session"), extractors.FromCookie("session_id")),
	})

	fctx := &fasthttp.RequestCtx{}
	c := apptest.CtxFor(b, app, fctx)
	c.Request().Header.SetCookie("session_id", "12356789")

	b.ReportAllocs()
	for b.Loop() {
		fctx.ResetUserValues()

		sess, _ := store.Get(c) //nolint:errcheck // We're inside a benchmark
		sess.Set("john", "doe")
		_ = sess.Save() //nolint:errcheck // We're inside a benchmark

		sess.Release()
	}
}

func Benchmark_Session_Parallel(b *testing.B) {
	benchSessionStores(b, func(b *testing.B, app *fiber.App, store *Store) {
		b.Helper()
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				c := app.AcquireCtx(&fasthttp.RequestCtx{})
				c.Request().Header.SetCookie("session_id", "12356789")

				sess, _ := store.Get(c) //nolint:errcheck // We're inside a benchmark
				sess.Set("john", "doe")
				_ = sess.Save() //nolint:errcheck // We're inside a benchmark

				sess.Release()

				app.ReleaseCtx(c)
			}
		})
	})
}

func Benchmark_Session_Asserted(b *testing.B) {
	benchSessionStores(b, func(b *testing.B, app *fiber.App, store *Store) {
		b.Helper()
		c := apptest.Ctx(b, app)
		c.Request().Header.SetCookie("session_id", "12356789")

		b.ReportAllocs()
		for b.Loop() {
			sess, err := store.Get(c)
			require.NoError(b, err)
			sess.Set("john", "doe")
			err = sess.Save()
			require.NoError(b, err)
			sess.Release()
		}
	})
}

func Benchmark_Session_Asserted_Parallel(b *testing.B) {
	benchSessionStores(b, func(b *testing.B, app *fiber.App, store *Store) {
		b.Helper()
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				c := app.AcquireCtx(&fasthttp.RequestCtx{})
				c.Request().Header.SetCookie("session_id", "12356789")

				sess, err := store.Get(c)
				require.NoError(b, err)
				sess.Set("john", "doe")
				require.NoError(b, sess.Save())
				sess.Release()
				app.ReleaseCtx(c)
			}
		})
	})
}

// conventions:ignore parallel: legacy, sequential before the rule; make it parallel and delete this line
func Test_Session_Concurrency(t *testing.T) {
	app := fiber.New()
	store := NewStore()

	var wg sync.WaitGroup
	errChan := make(chan error, 10) // Buffered channel to collect errors
	const numGoroutines = 10        // Number of concurrent goroutines to test

	for range numGoroutines {
		wg.Go(func() {
			localCtx := app.AcquireCtx(&fasthttp.RequestCtx{})

			sess, err := store.getSession(localCtx)
			if err != nil {
				errChan <- err
				return
			}

			sess.Set("name", "john")
			id := sess.ID()
			if !sess.Fresh() {
				errChan <- errors.New("session should be fresh")
				return
			}
			if saveErr := sess.Save(); saveErr != nil {
				errChan <- saveErr
				return
			}

			sess.Release()
			app.ReleaseCtx(localCtx)

			localCtx = app.AcquireCtx(&fasthttp.RequestCtx{})
			defer app.ReleaseCtx(localCtx)
			localCtx.Request().Header.SetCookie("session_id", id)

			sess, err = store.Get(localCtx)
			if err != nil {
				errChan <- err
				return
			}
			defer sess.Release()

			if sess.Get("name") != "john" {
				errChan <- errors.New("name should be john")
				return
			}
			if sess.ID() != id {
				errChan <- errors.New("id should be the same")
				return
			}
			if sess.Fresh() {
				errChan <- errors.New("session should not be fresh")
				return
			}

			sess.Delete("name")
			if sess.Get("name") != nil {
				errChan <- errors.New("name should be nil")
				return
			}
			if err := sess.Destroy(); err != nil {
				errChan <- err
				return
			}
		})
	}

	wg.Wait()      // Wait for all goroutines to finish
	close(errChan) // Close the channel to signal no more errors will be sent

	for err := range errChan {
		require.NoError(t, err)
	}
}

// conventions:ignore parallel: legacy, sequential before the rule; make it parallel and delete this line
func Test_Session_StoreGetDecodeSessionDataError(t *testing.T) {
	store := NewStore()
	app := fiber.New()
	sessionID := uuid.New().String()

	// Store invalid session data to simulate decode error
	require.NoError(t, store.Storage.Set(sessionKey(sessionID), []byte("invalid data"), 0),
		"Failed to set invalid session data")

	c := apptest.Ctx(t, app)
	c.Request().Header.SetCookie("session_id", sessionID)

	_, err := store.Get(c)
	require.Error(t, err, "Expected error due to invalid session data, but got nil")
	require.Contains(t, err.Error(), "failed to decode session data", "Unexpected error message")
	require.ErrorContains(t, err, "failed to decode session data", "Unexpected error")

	_, err = store.GetByID(c, sessionID)
	require.Error(t, err, "Expected error due to invalid session data, but got nil")
	require.ErrorContains(t, err, "failed to decode session data", "Unexpected error")
}

// Gob turns most faults of a stream into errors, but not a map key that cannot be hashed: that makes
// it panic, and the session middleware runs in front of the recover middleware of the application,
// so a record like that in the storage ended the process. It is an error for the request that
// loads it, as any record that does not decode is, and the text of the error is quoted, since what
// gob says about a stream can hold bytes of the stream and the error is logged.
func Test_Session_StoredRecordThatPanicsTheGobDecoderIsAnError(t *testing.T) {
	t.Parallel()
	var record bytes.Buffer
	// Gob names a value by the type its pointer points to, so a key of type []uint8 is written.
	require.NoError(t, gob.NewEncoder(&record).Encode(map[any]any{&[]byte{1}: "v"}))
	storage := storagetest.New()
	require.NoError(t, storage.Set(sessionKey("planted"), record.Bytes(), 0))

	store := NewStore(Config{Storage: storage})
	require.NotPanics(t, func() {
		_, err := store.GetByID(t.Context(), "planted")
		require.ErrorContains(t, err, `failed to decode session data: "the gob decoder panicked: runtime error: hash of unhashable type []uint8"`)
	})

	// Without a recover middleware in front: the request fails, the server stays.
	var handled error
	app := fiber.New()
	app.Use(New(Config{Storage: storage, ErrorHandler: func(c fiber.Ctx, err error) {
		handled = err
		require.NoError(t, c.SendStatus(fiber.StatusInternalServerError))
	}}))
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
	apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderCookie, "session_id=planted")), fiber.StatusInternalServerError)
	require.ErrorContains(t, handled, `"the gob decoder panicked: runtime error: hash of unhashable type []uint8"`)
}

// This test verifies the fix for the fresh flag bug where calling getSession()
// multiple times in the same request would incorrectly mark the session as fresh
// when the ID was found in context locals.
func Test_Session_Fresh_Flag_Bug(t *testing.T) {
	t.Parallel()
	store := NewStore()
	app := fiber.New()

	// Test Case 1: First call with no session cookie - should be fresh
	sess1, _ := sessionTestFresh(t, store)
	require.True(t, sess1.Fresh(), "First session should be fresh (no cookie provided)")
	sessionID := sess1.ID()
	require.NoError(t, sess1.Save())

	// Test Case 2: Second call with session cookie - should NOT be fresh
	ctx2 := apptest.Ctx(t, app)
	ctx2.Request().Header.SetCookie("session_id", sessionID)
	sess2, err := store.Get(ctx2)
	require.NoError(t, err)
	require.False(t, sess2.Fresh(), "Existing session should not be fresh")
	require.Equal(t, sessionID, sess2.ID())

	// Test Case 3: Call getSession() again in the same request
	// This simulates what happens when CSRF middleware calls store operations
	// The session ID is now in context locals from the first getSession() call
	sess3, err := store.getSession(ctx2)
	require.NoError(t, err)
	require.False(t, sess3.Fresh(), "Session should still not be fresh on second getSession() call in same request")
	require.Equal(t, sessionID, sess3.ID())

	sess2.Release()
	sess3.Release()

	// Test Case 4: Expired session - should generate new ID and be fresh
	ctx3 := apptest.Ctx(t, app)
	ctx3.Request().Header.SetCookie("session_id", "expired-or-nonexistent-id")
	sess4, err := store.Get(ctx3)
	require.NoError(t, err)
	require.True(t, sess4.Fresh(), "New session (after expired/missing data) should be fresh")
	require.NotEqual(t, "expired-or-nonexistent-id", sess4.ID(), "Should have generated a new session ID")

	sess4.Release()
}

// This test simulates the user-reported issue with CSRF + session middleware
// where a POST without CSRF token would result in a new session_id cookie
func Test_Session_CSRF_Scenario(t *testing.T) {
	t.Parallel()
	const idleTimeout = 2 * time.Second // Longer timeout to ensure session persists

	store := NewStore(Config{IdleTimeout: idleTimeout})
	app := fiber.New()

	// Simulate: First GET request creates session
	sess1, _ := sessionTestFresh(t, store)
	require.True(t, sess1.Fresh())
	firstSessionID := sess1.ID()

	// Store some data (simulating CSRF token storage)
	sess1.Set("csrf_token", "token-123")
	require.NoError(t, sess1.Save())

	// Small delay to ensure save completes
	time.Sleep(10 * time.Millisecond)

	// Simulate: POST request with valid session (before expiration)
	sess2 := loadSession(t, app, store, firstSessionID)
	require.False(t, sess2.Fresh(), "Session should not be fresh - it exists")
	require.Equal(t, firstSessionID, sess2.ID(), "Session ID should remain the same")
	require.Equal(t, "token-123", sess2.Get("csrf_token"))

	// Simulate CSRF validation failure (session is accessed but request fails)
	// Session should still maintain the same ID
	require.Equal(t, firstSessionID, sess2.ID())

	// Wait for session to expire on the cached clock the storage compares against
	clocktest.SleepPast(t, idleTimeout)

	// Simulate: POST request with expired session
	// This is the scenario the user reported - session data is gone
	sess3 := loadSession(t, app, store, firstSessionID)
	require.True(t, sess3.Fresh(), "Session should be fresh - old data expired")
	require.NotEqual(t, firstSessionID, sess3.ID(), "Should have generated new session ID (expected behavior)")
	require.Nil(t, sess3.Get("csrf_token"), "Old session data should be gone")
}

// This test ensures that calling getSession() multiple times within the same
// request context doesn't incorrectly mark the session as fresh due to the
// session ID being stored in context locals
func Test_Session_Multiple_GetSession_Calls(t *testing.T) {
	t.Parallel()
	store := NewStore()
	app := fiber.New()

	// Create initial session
	sess1, _ := sessionTestFresh(t, store)
	require.True(t, sess1.Fresh())
	sessionID := sess1.ID()
	sess1.Set("test_key", "test_value")
	require.NoError(t, sess1.Save())

	// New request with existing session
	ctx2 := apptest.Ctx(t, app)
	ctx2.Request().Header.SetCookie("session_id", sessionID)

	// First getSession() call - loads from storage
	sess2, err := store.getSession(ctx2)
	require.NoError(t, err)
	require.False(t, sess2.Fresh(), "First call: existing session should not be fresh")
	require.Equal(t, sessionID, sess2.ID())
	require.Equal(t, "test_value", sess2.Get("test_key"))

	// Second getSession() call - ID now in context locals
	// This is where the bug would manifest before the fix
	sess3, err := store.getSession(ctx2)
	require.NoError(t, err)
	require.False(t, sess3.Fresh(), "Second call: session should STILL not be fresh (bug fix verification)")
	require.Equal(t, sessionID, sess3.ID())
	require.Equal(t, "test_value", sess3.Get("test_key"))

	// Third call to ensure consistency
	sess4, err := store.getSession(ctx2)
	require.NoError(t, err)
	require.False(t, sess4.Fresh(), "Third call: session should remain not fresh")
	require.Equal(t, sessionID, sess4.ID())

	sess2.Release()
	sess3.Release()
	sess4.Release()
}

func Test_Session_DestroyWithContext(t *testing.T) {
	t.Parallel()
	t.Run("destroy with context from cookie", func(t *testing.T) {
		t.Parallel()
		sess, _ := sessionTestFresh(t, NewStore())
		sess.Set("name", "fenny")
		require.NoError(t, sess.DestroyWithContext(t.Context()))
		require.Nil(t, sess.Get("name"))
	})

	t.Run("destroy with nil data", func(t *testing.T) {
		t.Parallel()
		sess := &Session{data: nil}
		require.NoError(t, sess.DestroyWithContext(t.Context()))
	})
}

func Test_Session_RegenerateWithContext(t *testing.T) {
	t.Parallel()
	t.Run("regenerate with context preserves data pattern", func(t *testing.T) {
		t.Parallel()
		store := NewStore()
		app := fiber.New()
		originalID := seedSession(t, app, store, func(sess *Session) { sess.Set("name", "fenny") })
		sess := loadSession(t, app, store, originalID)

		require.NoError(t, sess.RegenerateWithContext(t.Context()))
		require.NotEqual(t, originalID, sess.ID())
		require.True(t, sess.Fresh())
		// Regenerate must preserve session data (unlike Reset, which clears it).
		require.Equal(t, "fenny", sess.Get("name"))
	})
}

func Test_Session_ResetWithContext(t *testing.T) {
	t.Parallel()
	t.Run("reset with context clears data and changes id", func(t *testing.T) {
		t.Parallel()
		sess, _ := sessionTestFresh(t, NewStore())
		originalID := sess.ID()
		sess.Set("name", "fenny")
		sess.Set("email", "fenny@example.com")
		require.NoError(t, sess.Save())

		require.NoError(t, sess.ResetWithContext(t.Context()))
		require.NotEqual(t, originalID, sess.ID())
		require.True(t, sess.Fresh())
		require.Nil(t, sess.Get("name"))
		require.Nil(t, sess.Get("email"))
	})
}

func Test_Session_SaveWithContext(t *testing.T) {
	t.Parallel()
	t.Run("save with context persists data", func(t *testing.T) {
		t.Parallel()
		store := NewStore()
		sess, _ := sessionTestFresh(t, store)
		sess.Set("name", "fenny")
		require.NoError(t, sess.SaveWithContext(t.Context()))

		// Verify data persisted by getting a new session with same ID
		sess2 := loadSession(t, fiber.New(), store, sess.ID())
		require.Equal(t, "fenny", sess2.Get("name"))
	})

	t.Run("save with context when nil data", func(t *testing.T) {
		t.Parallel()
		sess := &Session{data: nil}
		require.NoError(t, sess.SaveWithContext(t.Context()))
	})

	t.Run("save with context is a no-op when in middleware handler", func(t *testing.T) {
		t.Parallel()
		// Back the session with a storage that errors on any write: a real save
		// would surface that error, so a nil return proves no write happened.
		sess := newSessionWithStorage(t, &storagetest.Failing{Err: errors.New("Set must not be called")})
		sess.Set("name", "fenny")

		// Simulate the session being in use by the middleware handler.
		m := &Middleware{Session: sess}
		sess.ctx.Locals(middlewareContextKey, m)

		// SaveWithContext must be a no-op when the session is in use by middleware.
		require.NoError(t, sess.SaveWithContext(t.Context()))
	})
}

func Test_Session_ResolveContext(t *testing.T) {
	t.Parallel()
	t.Run("resolve context returns background when ctx is nil", func(t *testing.T) {
		t.Parallel()
		sess := &Session{ctx: nil}
		require.NotNil(t, sess.resolveContext())
	})

	t.Run("resolve context returns fiber context when ctx is not nil", func(t *testing.T) {
		t.Parallel()
		sess, fctx := sessionTestFresh(t, NewStore())
		require.Equal(t, fctx, sess.resolveContext())
	})
}

// sessionTestFresh starts a session with store on a blank request and returns
// it with the request context. Both are released when the test ends, so the
// test must not release either itself.
func sessionTestFresh(t *testing.T, store *Store) (*Session, fiber.Ctx) {
	t.Helper()

	ctx := apptest.Ctx(t, fiber.New())
	sess, err := store.Get(ctx)
	require.NoError(t, err)
	t.Cleanup(sess.Release)
	return sess, ctx
}

// newSessionWithStorage returns a fresh session backed by the given storage.
// Because the request has no session cookie, Get does not read from storage, so
// it succeeds even when the storage backend is unavailable. Pooled resources
// (the session and fiber ctx) are released automatically via t.Cleanup.
func newSessionWithStorage(t *testing.T, storage fiber.Storage) *Session {
	t.Helper()

	sess, _ := sessionTestFresh(t, NewStore(Config{Storage: storage}))
	return sess
}

// Test_Session_WithContext runs every *WithContext operation against each way
// the context variants have to cope with a storage backend: a storage that
// fails, a context that is already canceled or past its deadline, and a nil
// context.
func Test_Session_WithContext(t *testing.T) {
	t.Parallel()
	storageErr := errors.New("storage unavailable")

	operations := []struct {
		call          func(*Session, context.Context) error
		name          string
		hasData       bool // the session holds a value when the call is made
		failKeepsData bool // a call that fails must not wipe that value from the in-memory session
	}{
		{name: "DestroyWithContext", call: (*Session).DestroyWithContext, hasData: true, failKeepsData: true},
		{name: "RegenerateWithContext", call: (*Session).RegenerateWithContext},
		{name: "ResetWithContext", call: (*Session).ResetWithContext, hasData: true, failKeepsData: true},
		{name: "SaveWithContext", call: (*Session).SaveWithContext, hasData: true},
	}

	conditions := []struct {
		storage func() fiber.Storage
		context func(t *testing.T) context.Context
		err     error // what every call must return, or nil when it has to succeed without panicking
		name    string
	}{
		{
			name:    "propagates storage error",
			storage: func() fiber.Storage { return &storagetest.Failing{Err: storageErr} },
			context: func(t *testing.T) context.Context {
				t.Helper()
				return t.Context()
			},
			err: storageErr,
		},
		{
			// A Memory with HonorContext honors cancellation by returning ctx.Err().
			name:    "honors canceled context",
			storage: func() fiber.Storage { return &storagetest.Memory{HonorContext: true} },
			context: func(*testing.T) context.Context { return sessionTestCanceled() },
			err:     context.Canceled,
		},
		{
			// A Memory with HonorContext honors a deadline by returning ctx.Err(). An already-expired
			// deadline yields context.DeadlineExceeded, the primary motivation for the
			// *WithContext variants (bounding slow or unresponsive backends).
			name:    "honors expired deadline",
			storage: func() fiber.Storage { return &storagetest.Memory{HonorContext: true} },
			context: func(t *testing.T) context.Context {
				t.Helper()
				ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Hour))
				t.Cleanup(cancel)
				return ctx
			},
			err: context.DeadlineExceeded,
		},
		{
			// A nil context must be normalized to context.Background() instead of
			// panicking when forwarded to storage (see PR #4393 review feedback).
			name:    "with nil context does not panic",
			storage: func() fiber.Storage { return memory.New() },
			context: func(*testing.T) context.Context { return nil },
		},
	}

	for _, condition := range conditions {
		for _, op := range operations {
			t.Run(op.name+" "+condition.name, func(t *testing.T) {
				t.Parallel()
				sess := newSessionWithStorage(t, condition.storage())
				if op.hasData {
					sess.Set("name", "fenny")
				}

				var err error
				require.NotPanics(t, func() { err = op.call(sess, condition.context(t)) })
				if condition.err == nil {
					require.NoError(t, err)
					return
				}
				require.ErrorIs(t, err, condition.err)
				if op.failKeepsData {
					// A failed, canceled or timed-out delete must not wipe the in-memory session.
					require.Equal(t, "fenny", sess.Get("name"))
				}
			})
		}
	}
}

// seedSession stores a session through the given store and returns its ID.
// fill may be nil to store a session without data.
func seedSession(tb testing.TB, app *fiber.App, store *Store, fill func(*Session)) string {
	tb.Helper()
	ctx := apptest.Ctx(tb, app)

	sess, err := store.Get(ctx)
	require.NoError(tb, err)
	if fill != nil {
		fill(sess)
	}
	require.NoError(tb, sess.Save())
	id := sess.ID()
	sess.Release()
	return id
}

// loadSession returns the stored session for id through a request carrying its
// cookie, which is the path that retains the decoded snapshot. The session and
// the request context are released when the test ends.
func loadSession(t *testing.T, app *fiber.App, store *Store, id string) *Session {
	t.Helper()
	ctx := apptest.Ctx(t, app)
	ctx.Request().Header.SetCookie("session_id", id)

	sess, err := store.Get(ctx)
	require.NoError(t, err)
	if !sess.Fresh() {
		// The request names the ID of a session that exists: only an ID the store issued is cached.
		require.Nil(t, requestIDs(ctx.RequestCtx()))
	}
	t.Cleanup(sess.Release)
	return sess
}

// sessionTestStored returns the stored session for id through Store.GetByID,
// which leaves it without a request, and releases it when the test ends.
func sessionTestStored(t *testing.T, store *Store, id string) *Session {
	t.Helper()

	sess, err := store.GetByID(t.Context(), id)
	require.NoError(t, err)
	t.Cleanup(sess.Release)
	return sess
}

// sessionTestRequireGone requires that store holds no session under id.
func sessionTestRequireGone(t *testing.T, store *Store, id string) {
	t.Helper()

	_, err := store.GetByID(t.Context(), id)
	require.ErrorIs(t, err, ErrSessionIDNotFoundInStore)
}

// sessionTestSibling returns the first ID next hands out that falls in the lock shard of id.
func sessionTestSibling(id string, next func() string) string {
	for {
		if sibling := next(); lockFor(sessionKey(sibling)) == lockFor(sessionKey(id)) {
			return sibling
		}
	}
}

// A session that is saved again and again on many streams of a connection holds up the saves of others that share its lock:
// hardly any do.
func Test_Session_SharesItsLockWithFewOthers(t *testing.T) {
	t.Parallel()
	const others = 100_000
	busy, sharing := lockFor(sessionKey("busy")), 0
	for id := range others {
		if lockFor(sessionKey(strconv.Itoa(id))) == busy {
			sharing++
		}
	}
	require.Less(t, sharing, others/1000)
}

// sessionTestCanceled returns a context that is already canceled.
func sessionTestCanceled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// A save that changed nothing still has to refresh storage: the sliding idle
// timeout is the entire safety argument for reusing the decoded snapshot.
func Test_Session_CleanSave_WritesSnapshotToStorage(t *testing.T) {
	t.Parallel()
	const idleTimeout = 2 * time.Hour

	app := fiber.New()
	rec := storagetest.New()
	store := NewStore(Config{Storage: rec, IdleTimeout: idleTimeout})

	id := seedSession(t, app, store, func(sess *Session) {
		sess.Set("user", "fenny")
		sess.Set("admin", true)
	})

	seeded := rec.Calls(storagetest.OpSet)
	require.Len(t, seeded, 1)
	rec.ClearCalls()

	sess := loadSession(t, app, store, id)
	require.Equal(t, "fenny", sess.Get("user"))
	require.False(t, sess.data.dirty.Load(), "a scalar read must leave the session clean")
	sess.data.Data["admin"] = false // bypasses Set, so only a re-encode would persist it
	require.NoError(t, sess.Save())

	written := rec.Calls(storagetest.OpSet)
	require.Len(t, written, 1, "a clean save must still write to storage")
	require.Equal(t, sessionKey(id), written[0].Key)
	require.Equal(t, seeded[0].Value, written[0].Value, "the retained snapshot must be written back verbatim")
	require.Equal(t, idleTimeout, written[0].TTL, "a clean save must slide the idle timeout")

	reloaded := sessionTestStored(t, store, id)
	require.Equal(t, "fenny", reloaded.Get("user"))
	require.Equal(t, true, reloaded.Get("admin"))
}

// A value the caller still holds can be mutated in place without Set, so any
// save after it was handed out must re-encode rather than reuse the snapshot.
func Test_Session_AliasedValueMutatedBetweenSaves(t *testing.T) {
	t.Parallel()
	newStore := func() (*fiber.App, *Store) {
		app := fiber.New()
		store := NewStore(Config{Storage: memory.New()})
		store.RegisterType(map[string]string{})
		return app, store
	}

	t.Run("mutated through Get", func(t *testing.T) {
		t.Parallel()
		app, store := newStore()
		id := seedSession(t, app, store, func(sess *Session) { sess.Set("prefs", map[string]string{"theme": "dark"}) })

		sess := loadSession(t, app, store, id)
		prefs, ok := sess.Get("prefs").(map[string]string)
		require.True(t, ok)
		prefs["theme"] = "light"
		require.NoError(t, sess.Save())

		reloaded := sessionTestStored(t, store, id)
		require.Equal(t, map[string]string{"theme": "light"}, reloaded.Get("prefs"))
	})

	t.Run("mutated after Set on a decoded session", func(t *testing.T) {
		t.Parallel()
		app, store := newStore()
		id := seedSession(t, app, store, func(sess *Session) { sess.Set("user", "fenny") })

		sess := loadSession(t, app, store, id)
		prefs := map[string]string{"theme": "dark"}
		sess.Set("prefs", prefs)
		require.NoError(t, sess.Save())

		// The caller still holds prefs, so the second save must encode again.
		prefs["theme"] = "light"
		require.NoError(t, sess.Save())

		reloaded := sessionTestStored(t, store, id)
		require.Equal(t, map[string]string{"theme": "light"}, reloaded.Get("prefs"))
		require.Equal(t, "fenny", reloaded.Get("user"))
	})
}

// Benchmark_Session_ReadOnly measures the request shape the clean-save path
// targets: load a stored session, read a scalar, save it unmodified.
func Benchmark_Session_ReadOnly(b *testing.B) {
	app := fiber.New()
	store := NewStore(Config{Storage: memory.New()})

	seed := app.AcquireCtx(&fasthttp.RequestCtx{})
	sess, err := store.Get(seed)
	require.NoError(b, err)
	sess.Set("user_id", "3d2ab0a4b1f94d4c9a1b7c0e5f6a8b9c")
	sess.Set("role", "admin")
	require.NoError(b, sess.Save())
	id := sess.ID()
	sess.Release()
	app.ReleaseCtx(seed)

	c := apptest.Ctx(b, app)
	c.Request().Header.SetCookie("session_id", id)

	b.ReportAllocs()
	for b.Loop() {
		s, _ := store.Get(c) //nolint:errcheck // We're inside a benchmark
		_ = s.Get("user_id")
		_ = s.Save() //nolint:errcheck // We're inside a benchmark

		s.Release()
	}
}

// scribbleStorage overwrites the buffer it handed out on the previous Get, the
// way a backend reusing a read buffer would.
type scribbleStorage struct {
	fiber.Storage
	last []byte
}

func (s *scribbleStorage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	val, err := s.Storage.GetWithContext(ctx, key)
	s.last = val
	return val, err
}

func (s *scribbleStorage) Get(key string) ([]byte, error) {
	return s.GetWithContext(context.Background(), key)
}

func (s *scribbleStorage) scribble() {
	for i := range s.last {
		s.last[i] = 0xFF
	}
}

// The retained snapshot must be a copy: fiber.Storage promises nothing about
// the lifetime of the slice its Get returns.
func Test_Session_RetainedSnapshotSurvivesStorageBufferReuse(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	scribbler := &scribbleStorage{Storage: memory.New()}
	store := NewStore(Config{Storage: scribbler})

	id := seedSession(t, app, store, func(sess *Session) { sess.Set("user", "fenny") })

	sess := loadSession(t, app, store, id)
	scribbler.scribble()
	require.NoError(t, sess.Save())

	reloaded := sessionTestStored(t, store, id)
	require.Equal(t, "fenny", reloaded.Get("user"))
}

// The snapshot outlives operations that do not touch the data, and must not
// outlive the ones that do.
func Test_Session_CleanSave_Lifecycle(t *testing.T) {
	t.Parallel()
	t.Run("Regenerate writes the snapshot under the new ID", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		store := NewStore(Config{Storage: memory.New()})
		id := seedSession(t, app, store, func(sess *Session) { sess.Set("user", "fenny") })

		sess := loadSession(t, app, store, id)
		require.NoError(t, sess.Regenerate())
		newID := sess.ID()
		require.NotEqual(t, id, newID)
		sess.data.Data["user"] = "bypassed" // only a re-encode would persist it
		require.NoError(t, sess.Save())

		sessionTestRequireGone(t, store, id)

		reloaded := sessionTestStored(t, store, newID)
		require.Equal(t, "fenny", reloaded.Get("user"))
	})

	// Both move the session to a new ID, Destroy once it is saved.
	for _, tc := range []struct {
		drop func(*Session) error
		name string
	}{
		{name: "Reset drops the snapshot", drop: (*Session).Reset},
		{name: "Destroy drops the snapshot", drop: (*Session).Destroy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			store := NewStore(Config{Storage: memory.New()})
			id := seedSession(t, app, store, func(sess *Session) { sess.Set("user", "fenny") })

			sess := loadSession(t, app, store, id)
			require.NoError(t, tc.drop(sess))
			require.Nil(t, sess.rawData)
			require.NoError(t, sess.Save())

			reloaded := sessionTestStored(t, store, sess.ID())
			require.Nil(t, reloaded.Get("user"))
		})
	}

	t.Run("a session loaded by ID can take the fast path", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		rec := storagetest.New()
		store := NewStore(Config{Storage: rec})
		id := seedSession(t, app, store, func(sess *Session) { sess.Set("user", "fenny") })
		rec.ClearCalls()

		// GetByID leaves ctx nil, so this also covers saving without a request.
		sess := sessionTestStored(t, store, id)
		require.False(t, sess.data.dirty.Load())
		sess.data.Data["user"] = "bypassed" // only a re-encode would persist it
		require.NoError(t, sess.Save())

		written := rec.Calls(storagetest.OpSet)
		require.Len(t, written, 1)
		require.Equal(t, sessionKey(id), written[0].Key)
		require.NotContains(t, string(written[0].Value), "bypassed")
	})
}

// With AbsoluteTimeout every load reads the deadline back as a time.Time, and that
// read must neither dirty the session nor move the deadline.
func Test_Session_CleanSave_KeepsAbsoluteExpiration(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	store := NewStore(Config{Storage: memory.New(), AbsoluteTimeout: time.Hour})

	id := seedSession(t, app, store, func(sess *Session) { sess.Set("user", "fenny") })

	first := loadSession(t, app, store, id)
	deadline := first.absExpiration()
	require.False(t, deadline.IsZero())
	// The absolute-timeout probe reads a time.Time through Get on every load,
	// so the session has to stay clean for the fast path to exist at all.
	require.False(t, first.data.dirty.Load())
	require.NoError(t, first.Save())

	second := loadSession(t, app, store, id)
	require.Equal(t, deadline, second.absExpiration())
}

// Get writes the dirty flag while holding only RLock, so a shared session must
// stay race-free when a save runs next to a read.
func Test_Session_ConcurrentAliasedReadAndSave(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	store := NewStore(Config{Storage: memory.New()})
	store.RegisterType(map[string]string{})

	id := seedSession(t, app, store, func(sess *Session) {
		sess.Set("prefs", map[string]string{"theme": "dark"})
		sess.Set("user", "fenny")
	})

	sess := loadSession(t, app, store, id)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				_ = sess.Get("prefs")
				_ = sess.Get("user")
				_ = sess.Keys()
			}
		})
	}

	saveErrs := make(chan error, 50)
	wg.Go(func() {
		for range 50 {
			if err := sess.Save(); err != nil {
				saveErrs <- err
			}
		}
	})

	wg.Wait()
	close(saveErrs)
	for err := range saveErrs {
		require.NoError(t, err)
	}

	reloaded := sessionTestStored(t, store, id)
	require.Equal(t, "fenny", reloaded.Get("user"))
}

// A request that loaded a session before another request ended it must not
// store it again, or the logout is undone.
func Test_Session_SaveAfterConcurrentEnd(t *testing.T) {
	t.Parallel()
	ends := []struct {
		end  func(store *Store, sess *Session) error
		name string
	}{
		{name: "Destroy", end: func(_ *Store, sess *Session) error { return sess.Destroy() }},
		{name: "Reset", end: func(_ *Store, sess *Session) error { return sess.Reset() }},
		{name: "Regenerate", end: func(_ *Store, sess *Session) error { return sess.Regenerate() }},
		{name: "store.Delete", end: func(store *Store, sess *Session) error {
			return store.Delete(context.Background(), sess.ID())
		}},
		{name: "store.Reset", end: func(store *Store, _ *Session) error { return store.Reset(context.Background()) }},
	}

	for _, tc := range ends {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, modified := range []bool{false, true} {
				name := "read only"
				if modified {
					name = "modified"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					app := fiber.New()
					store := NewStore(Config{Storage: memory.New()})
					id := seedSession(t, app, store, func(sess *Session) { sess.Set("user", "alice") })

					inFlight := loadSession(t, app, store, id)
					require.NoError(t, tc.end(store, loadSession(t, app, store, id)))
					if modified {
						inFlight.Set("cart", "1")
					}
					require.NoError(t, inFlight.Save())

					sessionTestRequireGone(t, store, id)
					require.Empty(t, inFlight.ctx.Response().Header.Peek(fiber.HeaderSetCookie))
				})
			}
		})
	}
}

// Deleting another ID of the same lock shard must not cost a session its save.
func Test_Session_SaveAfterUnrelatedDelete(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	store := NewStore(Config{Storage: memory.New()})
	id := seedSession(t, app, store, func(sess *Session) { sess.Set("user", "alice") })
	sibling := sessionTestSibling(id, store.KeyGenerator)

	sess := loadSession(t, app, store, id)
	require.NoError(t, store.Delete(t.Context(), sibling))
	sess.Set("user", "bob")

	require.ErrorIs(t, sess.SaveWithContext(sessionTestCanceled()), context.Canceled)

	require.NoError(t, sess.Save())
	require.NotEmpty(t, sess.ctx.Response().Header.Peek(fiber.HeaderSetCookie))

	require.Equal(t, "bob", sessionTestStored(t, store, id).Get("user"))
}

// A request that left the session unchanged must not write the snapshot it
// loaded back over a change another request stored meanwhile.
func Test_Session_SaveAfterConcurrentChange(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	store := NewStore(Config{Storage: memory.New()})
	id := seedSession(t, app, store, func(sess *Session) { sess.Set("role", "admin") })

	inFlight := loadSession(t, app, store, id)
	demote := loadSession(t, app, store, id)
	demote.Set("role", "guest")
	require.NoError(t, demote.Save())
	require.NoError(t, inFlight.Save())
	require.NotEmpty(t, inFlight.ctx.Response().Header.Peek(fiber.HeaderSetCookie))

	require.Equal(t, "guest", sessionTestStored(t, store, id).Get("role"))
}

// A change to another ID of the same lock shard must not cost an unchanged
// session its write-back, which slides the idle timeout.
func Test_Session_WriteBackAfterUnrelatedChange(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	storage := storagetest.New()
	store := NewStore(Config{Storage: storage})
	id := seedSession(t, app, store, func(sess *Session) { sess.Set("user", "alice") })
	sibling := sessionTestSibling(id, store.KeyGenerator)
	seedSession(t, app, NewStore(Config{Storage: storage, KeyGenerator: func() string { return sibling }}),
		func(sess *Session) { sess.Set("user", "bob") })

	sess := loadSession(t, app, store, id)
	other := loadSession(t, app, store, sibling)
	other.Set("user", "carol")
	require.NoError(t, other.Save())
	storage.ClearCalls()

	require.NoError(t, sess.Save())
	writes := storage.Calls(storagetest.OpSet)
	require.Len(t, writes, 1)
	require.Equal(t, sessionKey(id), writes[0].Key)
}

// gateStorage parks the first write after arming, a Set or a Delete, until release is closed, and
// closes entered when that write arrives.
type gateStorage struct {
	fiber.Storage
	entered chan struct{}
	release chan struct{}
	armed   atomic.Bool
}

func (s *gateStorage) park() {
	if s.armed.CompareAndSwap(true, false) {
		close(s.entered)
		<-s.release
	}
}

func (s *gateStorage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	s.park()
	return s.Storage.SetWithContext(ctx, key, val, exp)
}

func (s *gateStorage) DeleteWithContext(ctx context.Context, key string) error {
	s.park()
	return s.Storage.DeleteWithContext(ctx, key)
}

// newGateStorage returns a gateStorage over an empty storage that parks the next write.
func newGateStorage() *gateStorage {
	s := &gateStorage{Storage: memory.New(), entered: make(chan struct{}), release: make(chan struct{})}
	s.armed.Store(true)
	return s
}

// A save that passed its check is still writing; a delete of the same ID has to
// wait for it, or the write lands after the delete.
func Test_Session_DeleteWaitsForRunningSave(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	storage := &gateStorage{Storage: memory.New(), entered: make(chan struct{}), release: make(chan struct{})}
	store := NewStore(Config{Storage: storage})
	id := seedSession(t, app, store, func(sess *Session) { sess.Set("user", "alice") })
	inFlight := loadSession(t, app, store, id)
	ending := loadSession(t, app, store, id)

	storage.armed.Store(true)
	saved := make(chan error, 1)
	go func() { saved <- inFlight.Save() }()
	apptest.Recv(t, storage.entered, 5*time.Second, "the save never reached the storage")

	destroyed := make(chan error, 1)
	go func() { destroyed <- ending.Destroy() }()
	select {
	case <-destroyed:
		close(storage.release)
		require.NoError(t, apptest.Recv(t, saved, 5*time.Second, "the save never finished"))
		t.Fatal("Destroy returned while a save of the same ID was still writing")
	case <-time.After(50 * time.Millisecond):
	}
	close(storage.release)
	require.NoError(t, apptest.Recv(t, saved, 5*time.Second, "the save never finished"))
	require.NoError(t, apptest.Recv(t, destroyed, 5*time.Second, "Destroy never returned"))

	sessionTestRequireGone(t, store, id)
}

// A request that loaded a session before another request ended or rotated it
// must neither carry the session on to a new ID nor send a cookie for one.
func Test_Session_RegenerateAfterConcurrentEnd(t *testing.T) {
	t.Parallel()
	// end returns the ID that holds the session afterwards, if any.
	ends := []struct {
		end   func(t *testing.T, app *fiber.App, store *Store, id string) string
		name  string
		ended bool
	}{
		{name: "Reset", ended: true, end: func(t *testing.T, app *fiber.App, store *Store, id string) string {
			t.Helper()
			require.NoError(t, loadSession(t, app, store, id).Reset())
			return ""
		}},
		{name: "Destroy", ended: true, end: func(t *testing.T, app *fiber.App, store *Store, id string) string {
			t.Helper()
			require.NoError(t, loadSession(t, app, store, id).Destroy())
			return ""
		}},
		{name: "store.Delete", ended: true, end: func(t *testing.T, _ *fiber.App, store *Store, id string) string {
			t.Helper()
			require.NoError(t, store.Delete(t.Context(), id))
			return ""
		}},
		{name: "Regenerate", ended: true, end: func(t *testing.T, app *fiber.App, store *Store, id string) string {
			t.Helper()
			first := loadSession(t, app, store, id)
			require.NoError(t, first.Regenerate())
			require.NoError(t, first.Save())
			return first.ID()
		}},
		{name: "unrelated delete", end: func(t *testing.T, _ *fiber.App, store *Store, id string) string {
			t.Helper()
			require.NoError(t, store.Delete(t.Context(), sessionTestSibling(id, store.KeyGenerator)))
			return ""
		}},
	}

	for _, tc := range ends {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			store := NewStore(Config{Storage: memory.New()})
			id := seedSession(t, app, store, func(sess *Session) { sess.Set("user", "alice") })

			inFlight := loadSession(t, app, store, id)
			holder := tc.end(t, app, store, id)
			require.NoError(t, inFlight.Regenerate())
			require.NotEqual(t, id, inFlight.ID())
			require.NoError(t, inFlight.Save())

			sessionTestRequireGone(t, store, id)
			setCookie := inFlight.ctx.Response().Header.Peek(fiber.HeaderSetCookie)
			if tc.ended {
				require.Empty(t, setCookie)
				sessionTestRequireGone(t, store, inFlight.ID())
			} else {
				require.NotEmpty(t, setCookie)
				holder = inFlight.ID()
			}
			if holder != "" {
				require.Equal(t, "alice", sessionTestStored(t, store, holder).Get("user"))
			}
		})
	}
}

// A failed store of the rotated session does not undo the rotation: the session has its new ID and its save stores it.
func Test_Session_RegenerateWhenTheRotatedStoreFails(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	mem := storagetest.New()
	store := NewStore(Config{Storage: mem})
	id := seedSession(t, app, store, func(sess *Session) { sess.Set("user", "alice") })

	sess := loadSession(t, app, store, id)
	mem.SetErr(storagetest.OpSet, "*", errors.New("storage unavailable"))
	require.NoError(t, sess.Regenerate())
	require.NotEqual(t, id, sess.ID())
	sessionTestRequireGone(t, store, id)

	mem.SetErr(storagetest.OpSet, "*", nil)
	require.NoError(t, sess.Save())
	require.Equal(t, "alice", sessionTestStored(t, store, sess.ID()).Get("user"))
}

// Another instance sharing the Storage can write the ended ID back before the
// save, so a login must not land on the old, possibly planted ID.
func Test_Session_RegenerateAfterConcurrentEnd_OldIDWrittenBack(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	storage := memory.New()
	store := NewStore(Config{Storage: storage})
	id := seedSession(t, app, store, func(sess *Session) { sess.Set("visitor", true) })
	raw, err := storage.Get(sessionKey(id))
	require.NoError(t, err)

	inFlight := loadSession(t, app, store, id)
	require.NoError(t, store.Delete(t.Context(), id))
	require.NoError(t, inFlight.Regenerate())
	require.NoError(t, storage.Set(sessionKey(id), raw, 0))
	inFlight.Set("user", "victim")
	require.NoError(t, inFlight.Save())

	require.NotEqual(t, id, inFlight.ID())
	require.Empty(t, inFlight.ctx.Response().Header.Peek(fiber.HeaderSetCookie))
	require.Nil(t, sessionTestStored(t, store, id).Get("user"))
	sessionTestRequireGone(t, store, inFlight.ID())
}

// Test_Session_UnchangedRequestKeepsConcurrentChange pins that a request which changed nothing, a read of a value
// it could change in place included, does not store its snapshot over a change another request stored meanwhile,
// also when it rotates the ID, which then carries that change; a request that did change the session, with Set or
// in place through a value Get returned, stores its snapshot over it.
func Test_Session_UnchangedRequestKeepsConcurrentChange(t *testing.T) {
	t.Parallel()
	editTags := func(s *Session) {
		tags, ok := s.Get("tags").([]string)
		require.True(t, ok)
		tags[0] = "y"
	}
	for name, tc := range map[string]struct {
		touch      func(*Session)
		want       string
		tags       []string
		regenerate bool
	}{
		"scalar read":                            {touch: func(s *Session) { _ = s.Get("role") }, want: "user", tags: []string{"x"}},
		"slice read":                             {touch: func(s *Session) { _ = s.Get("tags") }, want: "user", tags: []string{"x"}},
		"slice read and regenerate":              {touch: func(s *Session) { _ = s.Get("tags") }, regenerate: true, want: "user", tags: []string{"x"}},
		"nothing and regenerate":                 {touch: func(*Session) {}, regenerate: true, want: "user", tags: []string{"x"}},
		"changed":                                {touch: func(s *Session) { s.Set("role", "owner") }, want: "owner", tags: []string{"x"}},
		"changed and regenerate":                 {touch: func(s *Session) { s.Set("role", "owner") }, regenerate: true, want: "owner", tags: []string{"x"}},
		"changed through a slice":                {touch: editTags, want: "admin", tags: []string{"y"}},
		"changed through a slice and regenerate": {touch: editTags, regenerate: true, want: "admin", tags: []string{"y"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			store := NewStore(Config{Storage: memory.New()})
			store.RegisterType([]string{})
			id := seedSession(t, app, store, func(s *Session) { s.Set("role", "admin"); s.Set("tags", []string{"x"}) })

			inFlight := loadSession(t, app, store, id)
			tc.touch(inFlight)
			other := loadSession(t, app, store, id)
			other.Set("role", "user")
			require.NoError(t, other.Save())
			if tc.regenerate {
				require.NoError(t, inFlight.Regenerate())
				require.NotEqual(t, id, inFlight.ID())
			}
			require.NoError(t, inFlight.Save())

			stored := sessionTestStored(t, store, inFlight.ID())
			require.Equal(t, tc.want, stored.Get("role"))
			require.Equal(t, tc.tags, stored.Get("tags"), "a value changed in place is the request's own change; one only read is not")
			if tc.regenerate {
				sessionTestRequireGone(t, store, id)
			}
		})
	}
}

// keptKey is a key that a middleware keeps a value of its own under.
type keptKey int

func (keptKey) KeptInSession() {}

// Test_Session_UpdateFindsWhatAnotherInstanceStored: another instance does not take the locks of this one, so a value that a
// middleware keeps is looked for in the storage before it is changed. What is found there is not lost to the save either.
func Test_Session_UpdateFindsWhatAnotherInstanceStored(t *testing.T) {
	t.Parallel()
	const key keptKey = 0
	for name, tc := range map[string]struct {
		stored map[any]any // nil if the other instance has deleted the session
		want   string
	}{
		"a value":                   {stored: map[any]any{"cart": "full", key: "theirs"}, want: "theirs"},
		"a change, but not a value": {stored: map[any]any{"cart": "full"}, want: "ours"},
		"the end of the session":    {want: "ours"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			storage := memory.New()
			store := NewStore(Config{Storage: storage})
			store.RegisterType(key)
			store.RegisterType([]string{})
			id := seedSession(t, app, store, func(sess *Session) { sess.Set("tags", []string{"x"}) })
			sess := loadSession(t, app, store, id)
			_ = sess.Get("tags") // which it could change in place, and does not
			if tc.stored == nil {
				require.NoError(t, storage.Delete(sessionKey(id)))
			} else {
				raw, err := gobStream.encode(tc.stored)
				require.NoError(t, err)
				require.NoError(t, storage.Set(sessionKey(id), raw, 0))
			}

			require.NoError(t, sessionvalue.Update(t.Context(), sess, key, func(value any) (any, bool) { return "ours", value == nil }))
			require.Equal(t, tc.want, sess.Get(key))
			require.NoError(t, sess.Save())
			if tc.stored == nil {
				sessionTestRequireGone(t, store, id)
				return
			}
			stored := sessionTestStored(t, store, id)
			require.Equal(t, tc.want, stored.Get(key))
			require.Equal(t, "full", stored.Get("cart"))
		})
	}
}

// Test_Session_Update pins that the value of a middleware is changed in the storage at once and alone, while what else the request
// has changed is for its save, and that the change counts as loaded then.
func Test_Session_Update(t *testing.T) {
	t.Parallel()
	const key keptKey = 0
	for name, tc := range map[string]struct {
		change func(value any) (any, bool)
		want   any
		calls  int // reads and writes of the storage
	}{
		"another value": {change: func(any) (any, bool) { return "new", true }, want: "new", calls: 1},
		"no value":      {change: func(any) (any, bool) { return nil, true }, calls: 1},
		"as it is":      {change: func(any) (any, bool) { return "new", false }, want: "old"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, storage := fiber.New(), storagetest.New()
			store := NewStore(Config{Storage: storage})
			store.RegisterType(key)
			id := seedSession(t, app, store, func(sess *Session) { sess.Set(key, "old") })
			sess := loadSession(t, app, store, id)
			sess.Set("role", "admin")

			storage.ClearCalls()
			require.NoError(t, sessionvalue.Update(t.Context(), sess, key, tc.change))
			require.Len(t, storage.Calls(storagetest.OpGet), tc.calls)
			require.Len(t, storage.Calls(storagetest.OpSet), tc.calls)
			require.Equal(t, tc.want, sess.Get(key))
			require.Equal(t, storedBytes(t, storage, id), sess.rawData)
			stored := sessionTestStored(t, store, id)
			require.Equal(t, tc.want, stored.Get(key))
			require.Nil(t, stored.Get("role"))

			require.NoError(t, sess.Save())
			stored = sessionTestStored(t, store, id)
			require.Equal(t, tc.want, stored.Get(key))
			require.Equal(t, "admin", stored.Get("role"))
		})
	}
}

// Test_Session_UpdateFresh pins that a session that is not stored yet gets the values of middleware with its save.
func Test_Session_UpdateFresh(t *testing.T) {
	t.Parallel()
	storage := storagetest.New()
	store := NewStore(Config{Storage: storage})
	store.RegisterType(keptKey(0))
	sess, _ := sessionTestFresh(t, store)
	for key, value := range []any{"kept", "removed", nil} {
		require.NoError(t, sessionvalue.Update(t.Context(), sess, keptKey(key%2), func(any) (any, bool) { return value, true }))
	}
	require.Empty(t, storage.Calls(storagetest.OpGet))
	require.Empty(t, storage.Keys())
	require.NoError(t, sess.Save())
	require.Equal(t, []any{keptKey(1)}, sessionTestStored(t, store, sess.ID()).Keys())
}

// Test_Session_UpdateFails pins that the request does not go on with a value that could not be stored.
func Test_Session_UpdateFails(t *testing.T) {
	t.Parallel()
	const key keptKey = 0
	set, errDown := func(any) (any, bool) { return "new", true }, errors.New("storage down")
	for name, breakIt := range map[string]func(storage *storagetest.Memory, key string){
		"read":   func(storage *storagetest.Memory, key string) { storage.SetErr(storagetest.OpGet, key, errDown) },
		"decode": func(storage *storagetest.Memory, key string) { storage.Data[key] = []byte("not a session") },
		"write":  func(storage *storagetest.Memory, key string) { storage.SetErr(storagetest.OpSet, key, errDown) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, storage := fiber.New(), storagetest.New()
			store := NewStore(Config{Storage: storage})
			store.RegisterType(key)
			id := seedSession(t, app, store, func(sess *Session) { sess.Set("role", "admin") })
			sess := loadSession(t, app, store, id)
			breakIt(storage, sessionKey(id))
			require.Error(t, sessionvalue.Update(t.Context(), sess, key, set))
			require.Nil(t, sess.Get(key))
		})
	}
	require.ErrorIs(t, sessionvalue.Update(t.Context(), "no session", key, set), ErrTypeAssertionFailed)
}

// readOnce is a value that gob cannot write again once it has read it.
type readOnce struct{ isRead bool }

var errReadOnce = errors.New("read before")

func (v readOnce) GobEncode() ([]byte, error) {
	if v.isRead {
		return nil, errReadOnce
	}
	return []byte{1}, nil
}

func (v *readOnce) GobDecode([]byte) error { v.isRead = true; return nil }

// Test_Session_SaveKeepsWhatMiddlewareStored pins that a save leaves a value that a middleware of another request has changed since
// the load, or removed, as that has stored it. A session that this request cannot read has no such value, nor does one of a Codec.
func Test_Session_SaveKeepsWhatMiddlewareStored(t *testing.T) {
	t.Parallel()
	const key keptKey = 0
	asGob := func(values map[any]any) func(*testing.T) []byte {
		return func(t *testing.T) []byte {
			t.Helper()
			raw, err := gobStream.encode(values)
			require.NoError(t, err)
			return raw
		}
	}
	for name, tc := range map[string]struct {
		err    error
		want   any
		codec  Codec
		stored func(t *testing.T) []byte // by the other request
	}{
		"changed":              {stored: asGob(map[any]any{key: "new"}), want: "new"},
		"removed":              {stored: asGob(map[any]any{"cart": "full"})},
		"not to be read":       {stored: func(*testing.T) []byte { return []byte("not a session") }, want: "old"},
		"not to be written":    {stored: asGob(map[any]any{key: readOnce{}}), err: errReadOnce},
		"in place of a record": {stored: asGob(map[any]any{key: "new"}), codec: JSONCodec{}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, storage := fiber.New(), storagetest.New()
			store := NewStore(Config{Storage: storage, Codec: tc.codec})
			store.RegisterType(key)
			store.RegisterType(readOnce{})
			id := seedSession(t, app, store, func(sess *Session) {
				if tc.codec == nil {
					sess.Set(key, "old")
				}
			})
			sess := loadSession(t, app, store, id)
			sess.Set("role", "admin")
			storage.Data[sessionKey(id)] = tc.stored(t)
			store.storageKey(id).lock().gen.Add(1) // as the save of the other request does

			require.ErrorIs(t, sess.Save(), tc.err)
			if tc.err != nil {
				return
			}
			stored := sessionTestStored(t, store, id)
			require.Equal(t, tc.want, stored.Get(key))
			require.Equal(t, "admin", stored.Get("role"))
		})
	}
}

// Test_Session_RegenerateKeepsSessionOnUndecodableChange pins that a Regenerate which cannot decode what
// another request stored, bytes a newer instance wrote for instance, still rotates the ID and keeps this
// request's snapshot: the old key is already deleted, so storing nothing would log the user out. A session
// without values keeps none of the other request's either: gob decodes into its empty map in place, and has
// put there the entries that come before the one it cannot decode.
func Test_Session_RegenerateKeepsSessionOnUndecodableChange(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		fill   func(*Session)
		stored func(*testing.T) []byte
		keys   []any
	}{
		"a session that holds values": {
			fill:   func(s *Session) { s.Set("role", "admin") },
			stored: func(*testing.T) []byte { return []byte("not a session") },
			keys:   []any{"role"},
		},
		"a session without values, and a stream that fails midway": {stored: gobStreamFailingMidway, keys: []any{}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			store := NewStore(Config{Storage: memory.New()})
			id := seedSession(t, app, store, tc.fill)

			inFlight := loadSession(t, app, store, id)
			other := loadSession(t, app, store, id)
			other.Set("role", "user")
			require.NoError(t, other.Save())
			require.NoError(t, store.Storage.Set(string(inFlight.storageKey()), tc.stored(t), 0))

			require.Error(t, inFlight.Regenerate())
			require.NotEqual(t, id, inFlight.ID())
			require.Equal(t, tc.keys, inFlight.Keys(), "the snapshot is left as it was")
			require.NoError(t, inFlight.Save())

			stored := sessionTestStored(t, store, inFlight.ID())
			require.Equal(t, tc.keys, stored.Keys())
			if len(tc.keys) > 0 {
				require.Equal(t, "admin", stored.Get("role"))
			}
			sessionTestRequireGone(t, store, id)
		})
	}
}

// gobStreamFailingMidway returns a stored session of two entries that gob decodes the first of before it
// meets, in the second, a value of a type that no process has registered: the name the type was registered
// under is changed in the stream.
func gobStreamFailingMidway(t *testing.T) []byte {
	t.Helper()
	registered, unknown := []byte("map[string]int"), []byte("map[string]inx")
	for range 100 {
		var buf bytes.Buffer
		require.NoError(t, gob.NewEncoder(&buf).Encode(map[any]any{"first": "decodes", "second": map[string]int{"n": 1}}))
		raw := buf.Bytes()
		require.Equal(t, 1, bytes.Count(raw, registered))
		// Gob writes a map in the order Go ranges over it: once more, until the entry that decodes comes first.
		if bytes.Index(raw, []byte("first")) < bytes.Index(raw, registered) {
			return bytes.Replace(raw, registered, unknown, 1)
		}
	}
	t.Fatal("gob never wrote the entry that decodes first")
	return nil
}

// Test_Session_RegenerateCarriesRecordOverGob pins that a Regenerate of a session held as gob, in a store
// with a codec, carries over the record another request started the session over as under the same ID: the
// codec of the store reads it, where the gob the session is held as has none, and the session is one of the
// store from then on. A record the store cannot read leaves the session as it was.
func Test_Session_RegenerateCarriesRecordOverGob(t *testing.T) {
	t.Parallel()
	another := NewCodec("other", JSONCodec{}.Marshal, JSONCodec{}.Unmarshal)
	for name, tc := range map[string]struct {
		writer   Codec
		wantErr  error
		wantRole string
	}{
		"a record of the store":     {writer: JSONCodec{}, wantRole: "user"},
		"a record of another codec": {writer: another, wantRole: "admin", wantErr: errCodecMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, mem := fiber.New(), memory.New()
			id := seedSession(t, app, NewStore(Config{Storage: mem}), func(s *Session) { s.Set("role", "admin") })
			store := NewStore(Config{Storage: mem, Codec: JSONCodec{}})

			inFlight := loadSession(t, app, store, id)
			// Deleted and saved again under the same ID, as an instance that does not move a destroyed session does.
			writer := NewStore(Config{Storage: mem, Codec: tc.writer, KeyGenerator: func() string { return id }})
			require.NoError(t, writer.Delete(t.Context(), id))
			other := loadSession(t, app, writer, id)
			other.Set("role", "user")
			require.NoError(t, other.Save())

			err := inFlight.Regenerate()
			require.ErrorIs(t, err, tc.wantErr)
			require.NotErrorIs(t, err, errStaysGob, "what is wrong with a record is no matter of gob")
			require.NotEqual(t, id, inFlight.ID())
			require.Equal(t, tc.wantRole, inFlight.Get("role"))
			require.Equal(t, tc.wantErr == nil, inFlight.data.holds(store.named), "only a record makes it a session of the store")
			require.NoError(t, inFlight.Save())
			require.Equal(t, tc.wantRole, sessionTestStored(t, store, inFlight.ID()).Get("role"))
			sessionTestRequireGone(t, store, id)
		})
	}
}

// Test_Session_RegenerateDropsKeyAnotherRequestDeleted pins that the change a Regenerate carries over
// replaces the snapshot: a key the other request deleted does not survive the rotation.
func Test_Session_RegenerateDropsKeyAnotherRequestDeleted(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	store := NewStore(Config{Storage: memory.New()})
	id := seedSession(t, app, store, func(s *Session) { s.Set("role", "admin"); s.Set("gone", "x") })

	inFlight := loadSession(t, app, store, id)
	other := loadSession(t, app, store, id)
	other.Delete("gone")
	other.Set("role", "user")
	require.NoError(t, other.Save())

	require.NoError(t, inFlight.Regenerate())
	require.Nil(t, inFlight.Get("gone"))
	inFlight.Set("note", "y")
	require.NoError(t, inFlight.Save())

	stored := sessionTestStored(t, store, inFlight.ID())
	require.Nil(t, stored.Get("gone"))
	require.Equal(t, "user", stored.Get("role"))
	require.Equal(t, "y", stored.Get("note"))
}

// Test_Session_RegenerateKeepsWhatWasRead: what a handler sets after Regenerate may rest on values it read before, so these are not
// exchanged for those of another request. If it sets nothing, the other request's change stands.
func Test_Session_RegenerateKeepsWhatWasRead(t *testing.T) {
	t.Parallel()
	for read, fn := range map[string]func(s *Session){
		"Get":                                 func(s *Session) { require.Equal(t, "first", s.Get("user")) },
		"Get of a key the other request adds": func(s *Session) { require.Nil(t, s.Get("added")) },
		"GetAs": func(s *Session) {
			user, ok := GetAs[string](s, "user")
			require.True(t, ok)
			require.Equal(t, "first", user)
		},
	} {
		for name, codec := range map[string]Codec{"gob": nil, "codec": JSONCodec{}} {
			for _, twice := range []bool{false, true} {
				for _, sets := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s, %s, twice %t, sets %t", read, name, twice, sets), func(t *testing.T) {
						t.Parallel()
						app := fiber.New()
						store := NewStore(Config{Storage: memory.New(), Codec: codec})
						id := seedSession(t, app, store, func(s *Session) { s.Set("user", "first"); s.Set("code", "1") })

						inFlight := loadSession(t, app, store, id)
						fn(inFlight)
						other := loadSession(t, app, store, id)
						other.Set("user", "second")
						other.Set("code", "2")
						other.Set("added", "yes")
						require.NoError(t, other.Save())

						require.NoError(t, inFlight.Regenerate())
						if twice {
							require.NoError(t, inFlight.Regenerate())
						}
						require.Equal(t, "first", inFlight.Get("user"))
						want, code := "second", "2"
						if sets {
							inFlight.Set("verified", true)
							want, code = "first", "1"
						}
						require.NoError(t, inFlight.Save())

						stored := sessionTestStored(t, store, inFlight.ID())
						require.Equal(t, want, stored.Get("user"))
						require.Equal(t, code, stored.Get("code"))
						sessionTestRequireGone(t, store, id)
					})
				}
			}
		}
	}
}

// Test_Session_RegenerateCarriesWhatWasNotRead: the change of another request stands when the values the handler has read are the same
// there, also if the handler sets something afterwards.
func Test_Session_RegenerateCarriesWhatWasNotRead(t *testing.T) {
	t.Parallel()
	for read, fn := range map[string]func(s *Session){
		"nothing": func(*Session) {},
		"Get":     func(s *Session) { require.Equal(t, "en", s.Get("lang")) },
		"GetAs": func(s *Session) {
			lang, ok := GetAs[string](s, "lang")
			require.True(t, ok)
			require.Equal(t, "en", lang)
		},
		"Get of no value": func(s *Session) { require.Nil(t, s.Get("user")) },
		"Get of a slice":  func(s *Session) { require.NotEmpty(t, s.Get("tags")) },
		"Keys":            func(s *Session) { require.Len(t, s.Keys(), 3) },
	} {
		for name, codec := range map[string]Codec{"gob": nil, "codec": JSONCodec{}} {
			t.Run(read+", "+name, func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				store := NewStore(Config{Storage: memory.New(), Codec: codec})
				store.RegisterType([]string{})
				id := seedSession(t, app, store, func(s *Session) {
					s.Set("role", "admin")
					s.Set("lang", "en")
					s.Set("tags", []string{"x"})
				})

				inFlight := loadSession(t, app, store, id)
				fn(inFlight)
				other := loadSession(t, app, store, id)
				other.Delete("role")
				other.Set("cart", "full")
				require.NoError(t, other.Save())

				require.NoError(t, inFlight.Regenerate())
				inFlight.Set("user", "alice")
				require.NoError(t, inFlight.Save())

				stored := sessionTestStored(t, store, inFlight.ID())
				require.Nil(t, stored.Get("role"))
				require.Equal(t, "full", stored.Get("cart"))
				require.Equal(t, "alice", stored.Get("user"))
			})
		}
	}
}

// Test_Session_RegenerateDropsWhatWasDeleted: a key that another request deleted stays away, whatever the handler has read and does next.
func Test_Session_RegenerateDropsWhatWasDeleted(t *testing.T) {
	t.Parallel()
	get := func(keys ...string) func(s *Session) {
		return func(s *Session) {
			for _, key := range keys {
				require.NotNil(t, s.Get(key))
			}
		}
	}
	for _, tc := range []struct {
		read func(s *Session)
		name string
		own  bool // the handler has read the deleted key, so it keeps the values it loaded
	}{
		{name: "nothing read", read: get()},
		{name: "another key read", read: get("lang")},
		{name: "the key read", read: get("role"), own: true},
		{name: "all keys read", read: get("role", "lang", "cart", "tags"), own: true},
		{name: "only Keys", read: func(s *Session) { require.Len(t, s.Keys(), 4) }},
	} {
		for name, codec := range map[string]Codec{"gob": nil, "codec": JSONCodec{}} {
			for _, changes := range []bool{false, true} {
				for _, sets := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s, %s, changes %t, sets %t", tc.name, name, changes, sets), func(t *testing.T) {
						t.Parallel()
						app := fiber.New()
						store := NewStore(Config{Storage: memory.New(), Codec: codec})
						store.RegisterType([]string{})
						id := seedSession(t, app, store, func(s *Session) {
							s.Set("role", "admin")
							s.Set("lang", "en")
							s.Set("cart", "empty")
							s.Set("tags", []string{"x"})
						})

						inFlight := loadSession(t, app, store, id)
						tc.read(inFlight)
						other := loadSession(t, app, store, id)
						other.Delete("role")
						cart := "empty"
						if changes {
							other.Set("cart", "full")
							if !tc.own || !sets {
								cart = "full"
							}
						}
						require.NoError(t, other.Save())

						require.NoError(t, inFlight.Regenerate())
						require.Nil(t, inFlight.Get("role"))
						if sets {
							inFlight.Set("user", "alice")
						}
						require.NoError(t, inFlight.Save())

						stored := sessionTestStored(t, store, inFlight.ID())
						require.Nil(t, stored.Get("role"))
						require.Equal(t, cart, stored.Get("cart"))
						require.Equal(t, sets, stored.Get("user") != nil)
					})
				}
			}
		}
	}
}

// Test_Session_TakingARightAway: only the end of the session holds against a request that changes it, as its save stores what it loaded.
func Test_Session_TakingARightAway(t *testing.T) {
	t.Parallel()
	set := func(t *testing.T, s *Session) { t.Helper(); s.Set("user", "alice") }
	regenerate := func(t *testing.T, s *Session) { t.Helper(); require.NoError(t, s.Regenerate()) }
	for _, tc := range []struct {
		name  string
		role  any // what is stored once another request deleted the key
		steps []func(t *testing.T, s *Session)
	}{
		{name: "Set", role: "admin", steps: []func(*testing.T, *Session){set}},
		{name: "Set, Regenerate", role: "admin", steps: []func(*testing.T, *Session){set, regenerate}},
		{name: "Regenerate, Set", steps: []func(*testing.T, *Session){regenerate, set}},
	} {
		for _, ends := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, ends %t", tc.name, ends), func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				store := NewStore(Config{Storage: memory.New()})
				id := seedSession(t, app, store, func(s *Session) { s.Set("role", "admin") })

				inFlight := loadSession(t, app, store, id)
				require.Equal(t, "admin", inFlight.Get("role"))
				if ends {
					require.NoError(t, store.Delete(t.Context(), id))
				} else {
					other := loadSession(t, app, store, id)
					other.Delete("role")
					require.NoError(t, other.Save())
				}
				for _, step := range tc.steps {
					step(t, inFlight)
				}
				require.NoError(t, inFlight.Save())

				if ends {
					sessionTestRequireGone(t, store, id)
					sessionTestRequireGone(t, store, inFlight.ID())
					return
				}
				stored := sessionTestStored(t, store, inFlight.ID())
				require.Equal(t, tc.role, stored.Get("role"))
				require.Equal(t, "alice", stored.Get("user"))
			})
		}
	}
}

// Test_Session_RegenerateComparesEncodings: with a codec, a value that was read counts as changed when its encoding differs.
func Test_Session_RegenerateComparesEncodings(t *testing.T) {
	t.Parallel()
	type user struct {
		Name string `json:"name"`
		ID   int    `json:"id"`
	}
	asStruct, asMap := user{Name: "alice", ID: 1}, map[string]any{"name": "alice", "id": 1}
	for _, tc := range []struct {
		codec         Codec
		before, after any
		name, role    string
	}{
		{name: "gob, same value", before: asMap, after: maps.Clone(asMap), role: "user"},
		{name: "codec, same encoding", codec: JSONCodec{}, before: asStruct, after: asStruct, role: "user"},
		{name: "codec, other encoding", codec: JSONCodec{}, before: asStruct, after: asMap, role: "admin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			store := NewStore(Config{Storage: memory.New(), Codec: tc.codec})
			store.RegisterType(map[string]any{})
			id := seedSession(t, app, store, func(s *Session) { s.Set("user", tc.before); s.Set("role", "admin") })

			inFlight := loadSession(t, app, store, id)
			require.NotNil(t, inFlight.Get("user"))
			other := loadSession(t, app, store, id)
			other.Set("user", tc.after)
			other.Set("role", "user")
			require.NoError(t, other.Save())

			require.NoError(t, inFlight.Regenerate())
			inFlight.Set("verified", true)
			require.NoError(t, inFlight.Save())
			require.Equal(t, tc.role, sessionTestStored(t, store, inFlight.ID()).Get("role"))
		})
	}
}

// Test_Session_RegenerateKeepsEdits: a value that was read before Regenerate and changed in place after it is stored.
func Test_Session_RegenerateKeepsEdits(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ tag, user string }{
		"changed": {tag: "y", user: "first"},
		"read":    {tag: "x", user: "second"}, // so the change of the other request stands
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			store := NewStore(Config{Storage: memory.New()})
			store.RegisterType([]string{})
			id := seedSession(t, app, store, func(s *Session) { s.Set("user", "first"); s.Set("tags", []string{"x"}) })
			inFlight := loadSession(t, app, store, id)
			require.Equal(t, "first", inFlight.Get("user"))
			tags, ok := inFlight.Get("tags").([]string)
			require.True(t, ok)
			other := loadSession(t, app, store, id)
			other.Set("user", "second")
			require.NoError(t, other.Save())

			require.NoError(t, inFlight.Regenerate())
			tags[0] = tc.tag
			require.NoError(t, inFlight.Save())
			stored := sessionTestStored(t, store, inFlight.ID())
			require.Equal(t, tc.user, stored.Get("user"))
			require.Equal(t, []string{tc.tag}, stored.Get("tags"))
		})
	}
}

// Test_Session_RegenerateKeepsNothing: that a stored session holds no value is something a handler can have read too.
func Test_Session_RegenerateKeepsNothing(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	store := NewStore(Config{Storage: memory.New()})
	id := seedSession(t, app, store, func(*Session) {})
	inFlight := loadSession(t, app, store, id)
	require.Nil(t, inFlight.Get("user"))
	other := loadSession(t, app, store, id)
	other.Set("user", "second")
	require.NoError(t, other.Save())

	require.NoError(t, inFlight.Regenerate())
	require.Nil(t, inFlight.Get("user"))
	inFlight.Set("verified", true)
	require.NoError(t, inFlight.Save())
	require.Nil(t, sessionTestStored(t, store, inFlight.ID()).Get("user"))
}

func Test_Session_ReadIsForgotten(t *testing.T) {
	t.Parallel()
	for range 10 {
		s := acquireSession()
		require.Empty(t, s.data.reads)
		for i := range 3 * maxListedReads {
			s.Get(i)
			s.Get(i / 2)
		}
		require.Len(t, s.data.reads, 3*maxListedReads)
		releaseSession(s)
	}
}

// Test_Session_RegenerateStoresNoOldSnapshot: when the other request's change cannot be stored under the new ID, a save must not undo it.
func Test_Session_RegenerateStoresNoOldSnapshot(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	storage := storagetest.New()
	store := NewStore(Config{Storage: storage})
	id := seedSession(t, app, store, func(s *Session) { s.Set("role", "admin") })
	inFlight := loadSession(t, app, store, id)
	require.Equal(t, "admin", inFlight.Get("role"))
	other := loadSession(t, app, store, id)
	other.Set("role", "user")
	require.NoError(t, other.Save())

	errSet := errors.New("set failed")
	storage.SetErr(storagetest.OpSet, "*", errSet)
	require.ErrorIs(t, inFlight.Regenerate(), errSet)
	storage.ClearErrs()
	require.NoError(t, inFlight.Save())
	sessionTestRequireGone(t, store, inFlight.ID())
	sessionTestRequireGone(t, store, id)
}

// Test_Session_RegenerateReportsStorageError checks that Regenerate reports the storage failing to read
// what another request stored since the load and leaves the session as it is: the old ID still holds
// that request's change.
func Test_Session_RegenerateReportsStorageError(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	storage := storagetest.New()
	store := NewStore(Config{Storage: storage})
	id := seedSession(t, app, store, func(s *Session) { s.Set("role", "admin") })

	inFlight := loadSession(t, app, store, id)
	other := loadSession(t, app, store, id)
	other.Set("role", "user")
	require.NoError(t, other.Save())

	errRead := errors.New("storage read failed")
	storage.SetErr(storagetest.OpGet, sessionKey(id), errRead)
	require.ErrorIs(t, inFlight.Regenerate(), errRead)
	require.Equal(t, id, inFlight.ID())

	storage.ClearErrs()
	require.Equal(t, "user", sessionTestStored(t, store, id).Get("role"))
}

// getterProfile is a struct value for the getter tests to store and to ask for.
type getterProfile struct{ Name string }

type getterUserID int

// requireGetAs checks that src holds a V under key, and that it is want.
func requireGetAs[V any, S *Session | *Middleware](tb testing.TB, src S, key string, want V) {
	tb.Helper()
	got, ok := GetAs[V](src, key)
	require.True(tb, ok, key)
	require.Equal(tb, want, got, key)
}

// requireNoGetAs checks that src holds no V under key, and that the zero V comes back with it.
func requireNoGetAs[V any, S *Session | *Middleware](tb testing.TB, src S, key string, msgAndArgs ...any) {
	tb.Helper()
	got, ok := GetAs[V](src, key)
	require.False(tb, ok, msgAndArgs...)
	require.Zero(tb, got, key)
}

func Test_GetAs(t *testing.T) {
	t.Parallel()
	sess := newSessionWithStorage(t, memory.New())
	sess.Set("name", "alice")
	sess.Set("count", 3)
	sess.Set("zero", 0)
	sess.Set("id", getterUserID(7))
	sess.Set("profile", getterProfile{Name: "a"})
	sess.Set("pointer", &getterProfile{Name: "p"})
	sess.Set("nil pointer", (*getterProfile)(nil))
	sess.Set("list", []string{"x", "y"})
	sess.Set("nothing", nil)

	t.Run("a value of the asked type is found, a zero value too", func(t *testing.T) {
		t.Parallel()
		requireGetAs(t, sess, "name", "alice")
		requireGetAs(t, sess, "count", 3)
		requireGetAs(t, sess, "id", getterUserID(7))
		requireGetAs(t, sess, "profile", getterProfile{Name: "a"})
		requireGetAs(t, sess, "list", []string{"x", "y"})
		requireGetAs(t, sess, "zero", 0) // 0 is a value; absent is what ok is for
		requireGetAs(t, sess, "nil pointer", (*getterProfile)(nil))
		requireGetAs[any](t, sess, "name", "alice") // an interface type finds what the key holds
	})

	t.Run("another type, a missing key and a stored nil are not found", func(t *testing.T) {
		t.Parallel()
		requireNoGetAs[int](t, sess, "name")
		requireNoGetAs[int](t, sess, "id", "a named type is not its underlying type")
		requireNoGetAs[getterProfile](t, sess, "pointer", "a pointer is not the struct it points to")
		requireNoGetAs[string](t, sess, "missing")
		requireNoGetAs[any](t, sess, "missing")
		requireNoGetAs[any](t, sess, "nothing", "a stored nil reads as absent, as a nil does for any type assertion")
	})

	t.Run("a nil source finds nothing", func(t *testing.T) {
		t.Parallel()
		requireNoGetAs[string](t, (*Session)(nil), "name", "nil session")
		requireNoGetAs[string](t, (*Middleware)(nil), "name", "nil middleware")
	})
}

func Test_GetAs_Middleware(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	app.Get("/set", func(c fiber.Ctx) error {
		FromContext(c).Set("n", 42)
		return nil
	})
	app.Get("/get", func(c fiber.Ctx) error {
		n, ok := GetAs[int](FromContext(c), "n")
		s, sok := GetAs[string](FromContext(c), "n")
		return c.SendString(strconv.Itoa(n) + strconv.FormatBool(ok) + "|" + s + strconv.FormatBool(sok))
	})

	resp, _ := sendRequest(t, app, "/set", nil)
	id := cookiesByName(resp)["session_id"].Value
	_, body := sendRequest(t, app, "/get", map[string]string{"session_id": id})
	require.Equal(t, "42true|false", body)

	t.Run("without the middleware, FromContext is nil and GetAs says so", func(t *testing.T) {
		t.Parallel()
		bare := fiber.New()
		bare.Get("/", func(c fiber.Ctx) error {
			n, ok := GetAs[int](FromContext(c), "n")
			return c.SendString(strconv.Itoa(n) + strconv.FormatBool(ok))
		})
		_, body := sendRequest(t, bare, "/", nil)
		require.Equal(t, "0false", body)
	})
}

// testing.AllocsPerRun panics in a parallel test, so this one stays sequential.
func Test_GetAs_Allocations(t *testing.T) {
	sess := newSessionWithStorage(t, memory.New())
	sess.Set("name", "alice")
	sess.Set("count", 3)

	require.Zero(t, testing.AllocsPerRun(100, func() { _, _ = GetAs[string](sess, "name") }))
	require.Zero(t, testing.AllocsPerRun(100, func() { _, _ = GetAs[int](sess, "count") }))
	require.Zero(t, testing.AllocsPerRun(100, func() { _, _ = GetAs[string](sess, "missing") }))
	require.Zero(t, testing.AllocsPerRun(100, func() { _, _ = GetAs[string]((*Session)(nil), "name") }))

	// A value that is costly to copy is no reason to allocate: the variable that a codec would
	// decode into is made only when there is one.
	type big struct {
		Name  string
		Bytes [1024]byte
	}
	sess.Set("big", big{Name: "big"})
	sess.Set("pointer", &big{Name: "pointer"})
	require.Zero(t, testing.AllocsPerRun(100, func() { _, _ = GetAs[big](sess, "big") }))
	require.Zero(t, testing.AllocsPerRun(100, func() { _, _ = GetAs[*big](sess, "pointer") }))
	require.Zero(t, testing.AllocsPerRun(100, func() { _, _ = GetAs[big](sess, "missing") }))
}

func Test_Session_IdleTimeout(t *testing.T) {
	t.Parallel()
	t.Run("the store's until one is set", func(t *testing.T) {
		t.Parallel()
		sess := newSessionWithStorage(t, memory.New())
		require.Equal(t, 30*time.Minute, sess.IdleTimeout())

		sess.SetIdleTimeout(5 * time.Minute)
		require.Equal(t, 5*time.Minute, sess.IdleTimeout())
	})

	t.Run("a store with another idle timeout", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		store := NewStore(Config{IdleTimeout: 2 * time.Hour})
		id := seedSession(t, app, store, func(s *Session) { s.Set("k", "v") })
		require.Equal(t, 2*time.Hour, loadSession(t, app, store, id).IdleTimeout())
	})

	t.Run("a timeout that was set is not kept for the next request", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		store := NewStore(Config{IdleTimeout: time.Hour})
		id := seedSession(t, app, store, func(s *Session) {
			s.Set("k", "v")
			s.SetIdleTimeout(24 * time.Hour)
		})
		require.Equal(t, time.Hour, loadSession(t, app, store, id).IdleTimeout())
	})
}

func Test_Session_AbsoluteExpiry(t *testing.T) {
	t.Parallel()
	t.Run("none without an absolute timeout", func(t *testing.T) {
		t.Parallel()
		sess := newSessionWithStorage(t, memory.New())
		expiry, ok := sess.AbsoluteExpiry()
		require.False(t, ok)
		require.True(t, expiry.IsZero())
	})

	t.Run("a new session ends one absolute timeout from now; storage and regeneration keep that, reset starts it over", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		store := NewStore(Config{AbsoluteTimeout: time.Hour})
		id := seedSession(t, app, store, func(s *Session) { s.Set("k", "v") })

		sess := loadSession(t, app, store, id)
		original, ok := sess.AbsoluteExpiry()
		require.True(t, ok)
		require.WithinDuration(t, time.Now().Add(time.Hour), original, 10*time.Second)

		require.NoError(t, sess.Regenerate())
		kept, ok := sess.AbsoluteExpiry()
		require.True(t, ok)
		require.True(t, original.Equal(kept), "a new ID does not buy a longer session")

		// Until the wall clock has moved, which the two deadlines are compared by: where it moves in
		// steps of several milliseconds, as on Windows, a short sleep can end within one step.
		for !time.Now().Add(time.Hour).After(original) {
			time.Sleep(time.Millisecond)
		}
		require.NoError(t, sess.Reset())
		restarted, ok := sess.AbsoluteExpiry()
		require.True(t, ok)
		require.True(t, restarted.After(original), "a reset is a new session with a new deadline")
	})
}

// The middleware answers for its session: the idle timeout, which a request can change, and the
// absolute expiry.
func Test_Middleware_IdleTimeoutAndAbsoluteExpiry(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour}))
	app.Get("/", func(c fiber.Ctx) error {
		m := FromContext(c)
		require.Equal(t, 10*time.Minute, m.IdleTimeout())
		m.Session.SetIdleTimeout(time.Minute)
		require.Equal(t, time.Minute, m.IdleTimeout())

		expiry, ok := m.AbsoluteExpiry()
		require.True(t, ok)
		require.Greater(t, time.Until(expiry), 59*time.Minute)
		return nil
	})
	apptest.Expect(t, app, "/", fiber.StatusOK)
}

func init() { gob.Register(map[string]int{}) }

// Without a codec, GetAs gives up the saved snapshot for a value that could share memory with the
// session, as Get does: a change made through it is saved.
func Test_GetAs_GivesUpTheSnapshotLikeGet(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	store := NewStore(Config{Storage: memory.New()})
	id := seedSession(t, app, store, func(s *Session) { s.Set("m", map[string]int{"a": 1}) })

	sess := loadSession(t, app, store, id)
	m, ok := GetAs[map[string]int](sess, "m")
	require.True(t, ok)
	m["b"] = 2 // a change in place, without Set
	require.NoError(t, sess.Save())

	again := loadSession(t, app, store, id)
	requireGetAs(t, again, "m", map[string]int{"a": 1, "b": 2})

	// The same holds for GetInto, and for a scalar it does not: nothing is saved again.
	var viaInto map[string]int
	require.NoError(t, again.GetInto("m", &viaInto))
	viaInto["c"] = 3
	require.NoError(t, again.Save())
	requireGetAs(t, loadSession(t, app, store, id), "m", map[string]int{"a": 1, "b": 2, "c": 3})
}

// A session that is a zero value, with no data map and no store, answers like an empty one.
func Test_Session_WithoutDataAnswersLikeAnEmptyOne(t *testing.T) {
	t.Parallel()
	var sess Session
	require.NotPanics(t, func() {
		expiry, ok := sess.AbsoluteExpiry()
		require.False(t, ok)
		require.True(t, expiry.IsZero())
		require.Zero(t, sess.IdleTimeout())

		requireNoGetAs[string](t, &sess, "k")

		var target string
		require.ErrorIs(t, sess.GetInto("k", &target), ErrKeyNotFound)
	})
}

// The target of Middleware.GetInto is checked as that of Session.GetInto is.
func Test_Middleware_GetInto_TargetHasToBeANonNilPointer(t *testing.T) {
	t.Parallel()
	for name, codec := range map[string]Codec{"gob": nil, "json": JSONCodec{}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New(Config{Codec: codec}))
			app.Get("/", func(c fiber.Ctx) error {
				m := FromContext(c)
				m.Set("k", 1)

				var nilPointer *int
				require.NotPanics(t, func() {
					require.Error(t, m.GetInto("k", nil))
					require.Error(t, m.GetInto("k", 5))
					require.Error(t, m.GetInto("k", nilPointer))
					require.Error(t, m.GetInto("missing", nil), "the target is checked before the key is looked up")
				})
				var n int
				require.NoError(t, m.GetInto("k", &n))
				require.Equal(t, 1, n)
				return nil
			})
			apptest.Expect(t, app, "/", fiber.StatusOK)
		})
	}
}

var (
	readAnySink    any
	readStringSink string
)

// Benchmark_Session_Read reads one string, which is what a session mostly holds, each way there
// is. It is the cost an application pays on every read.
func Benchmark_Session_Read(b *testing.B) {
	sess := mustGet(b, NewStore(), apptest.Ctx(b, fiber.New()))
	sess.Set("name", "alice")
	m := &Middleware{Session: sess}

	b.Run("Session.Get", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			readAnySink = sess.Get("name")
		}
	})
	b.Run("Middleware.Get", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			readAnySink = m.Get("name")
		}
	})
	b.Run("GetAs", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			readStringSink, _ = GetAs[string](sess, "name")
		}
	})
}

// getSession is loadSession as the middleware calls it: with the session middleware the request holds.
func (s *Store) getSession(c fiber.Ctx) (*Session, error) {
	return s.loadSession(c, currentMiddleware(c))
}

// mustGet asks store for its session in the request c, and releases it when the test ends.
func mustGet(tb testing.TB, store *Store, c fiber.Ctx) *Session {
	tb.Helper()
	sess, err := store.Get(c)
	require.NoError(tb, err)
	tb.Cleanup(sess.Release)
	return sess
}

// lifetimeApp builds an app over a recording storage. /new stores a value; /deadline moves the
// session's absolute deadline d from now, which is how a test gets a session that is close to, or
// past, its end; /read only reads.
func lifetimeApp(cfg *Config) (*fiber.App, *storagetest.Memory) {
	rec := storagetest.New()
	cfg.Storage = rec

	app := fiber.New()
	app.Use(New(*cfg))
	app.Get("/new", func(c fiber.Ctx) error {
		FromContext(c).Set("k", "v")
		return nil
	})
	app.Get("/deadline", func(c fiber.Ctx) error {
		d, err := time.ParseDuration(c.Query("d"))
		if err != nil {
			return fiber.ErrBadRequest
		}
		m := FromContext(c)
		m.Set("k", "v")
		m.Session.setAbsExpiration(time.Now().Add(d))
		return nil
	})
	app.Get("/read", func(c fiber.Ctx) error {
		_ = FromContext(c).Get("k")
		return nil
	})
	return app, rec
}

// lastWrite is the last write the storage saw.
func lastWrite(t *testing.T, rec *storagetest.Memory) storagetest.Call {
	t.Helper()
	writes := rec.Calls(storagetest.OpSet)
	require.NotEmpty(t, writes)
	return writes[len(writes)-1]
}

// requireLifetime checks how long a record or a cookie lives: want, or, with a slack, anything up
// to slack less than want, as the clock moves on between the request and the check.
func requireLifetime(tb testing.TB, got, want, slack time.Duration) {
	tb.Helper()
	if slack == 0 {
		require.Equal(tb, want, got)
		return
	}
	require.LessOrEqual(tb, got, want)
	require.Greater(tb, got, want-slack)
}

// The record and the cookie must not outlive the absolute deadline: a session that is about to end
// is stored, and its cookie set, for the time it has left.
func Test_Session_Lifetime_CappedByAbsoluteDeadline(t *testing.T) {
	t.Parallel()
	cut := Config{IdleTimeout: 30 * time.Minute, AbsoluteTimeout: time.Hour}
	for _, tc := range []struct {
		name  string
		path  string // the request that stores the session
		cfg   Config
		want  time.Duration // how long the record and the cookie live
		slack time.Duration // how much less than want they may live, as the clock moves on
	}{
		{
			name: "without an absolute timeout it is the idle timeout, as before",
			cfg:  Config{IdleTimeout: 10 * time.Minute},
			path: "/new",
			want: 10 * time.Minute,
		},
		{
			name:  "a new session is cut to the time left",
			cfg:   Config{IdleTimeout: time.Hour, AbsoluteTimeout: time.Hour},
			path:  "/new",
			want:  time.Hour,
			slack: 10 * time.Second,
		},
		{
			name: "an idle timeout shorter than what is left wins",
			cfg:  Config{IdleTimeout: 10 * time.Minute, AbsoluteTimeout: 2 * time.Hour},
			path: "/new",
			want: 10 * time.Minute,
		},
		{
			name:  "close to the deadline",
			cfg:   cut,
			path:  "/deadline?d=5m",
			want:  5 * time.Minute,
			slack: 10 * time.Second,
		},
		// A lifetime of zero or less would read as "never expires" in many storages.
		{
			name: "a deadline within a second is one second, never none",
			cfg:  cut,
			path: "/deadline?d=200ms",
			want: time.Second,
		},
		{name: "a deadline that is now is one second, never none", cfg: cut, path: "/deadline?d=0s", want: time.Second},
		{
			name: "a deadline already behind is one second, never none",
			cfg:  cut,
			path: "/deadline?d=-1m",
			want: time.Second,
		},
		{
			name: "a deadline far behind is one second, never none",
			cfg:  cut,
			path: "/deadline?d=-720h",
			want: time.Second,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, rec := lifetimeApp(&tc.cfg)

			resp, _ := sendRequest(t, app, tc.path, nil)
			requireLifetime(t, lastWrite(t, rec).TTL, tc.want, tc.slack)
			requireLifetime(t, time.Duration(cookiesByName(resp)["session_id"].MaxAge)*time.Second, tc.want, tc.slack)
		})
	}

	t.Run("a session-only cookie has no lifetime but the record is still cut", func(t *testing.T) {
		t.Parallel()
		app, rec := lifetimeApp(&Config{IdleTimeout: 30 * time.Minute, AbsoluteTimeout: time.Hour, CookieSessionOnly: true})

		resp, _ := sendRequest(t, app, "/deadline?d=5m", nil)
		require.LessOrEqual(t, lastWrite(t, rec).TTL, 5*time.Minute)
		cookie := cookiesByName(resp)["session_id"]
		require.Zero(t, cookie.MaxAge)
		require.True(t, cookie.Expires.IsZero())
	})

	t.Run("a session that was only read is cut as well", func(t *testing.T) {
		t.Parallel()
		app, rec := lifetimeApp(&Config{IdleTimeout: 30 * time.Minute, AbsoluteTimeout: time.Hour})

		resp, _ := sendRequest(t, app, "/deadline?d=5m", nil)
		id := cookiesByName(resp)["session_id"].Value

		resp, _ = sendRequest(t, app, "/read", map[string]string{"session_id": id})
		exp := lastWrite(t, rec).TTL
		require.LessOrEqual(t, exp, 5*time.Minute, "the snapshot is written back with the capped lifetime")
		require.Greater(t, exp, 4*time.Minute)
		require.LessOrEqual(t, cookiesByName(resp)["session_id"].MaxAge, 300)
	})
}

func Test_Session_Lifetime_Unit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		idle     time.Duration
		absolute time.Duration
		deadline time.Duration // from now; ignored when noMarker
		noMarker bool
		want     time.Duration
		slack    time.Duration
	}{
		{name: "no absolute timeout", idle: 10 * time.Minute, want: 10 * time.Minute},
		{
			name:     "deadline far away",
			idle:     10 * time.Minute,
			absolute: time.Hour,
			deadline: 2 * time.Hour,
			want:     10 * time.Minute,
		},
		{
			name:     "deadline nearer than idle",
			idle:     10 * time.Minute,
			absolute: time.Hour,
			deadline: 3 * time.Minute,
			want:     3 * time.Minute,
			slack:    2 * time.Second,
		},
		{name: "deadline passed", idle: 10 * time.Minute, absolute: time.Hour, deadline: -time.Hour, want: time.Second},
		{
			name:     "deadline within the minimum",
			idle:     10 * time.Minute,
			absolute: time.Hour,
			deadline: 500 * time.Millisecond,
			want:     time.Second,
		},
		{
			name:     "an idle timeout under the minimum is left alone",
			idle:     500 * time.Millisecond,
			absolute: time.Hour,
			deadline: time.Hour,
			want:     500 * time.Millisecond,
		},
		{name: "no marker stored", idle: 10 * time.Minute, absolute: time.Hour, noMarker: true, want: 10 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := newSessionWithStorage(t, memory.New())
			sess.config.AbsoluteTimeout = tc.absolute
			sess.idleTimeout = tc.idle
			if tc.absolute > 0 && !tc.noMarker {
				sess.setAbsExpiration(time.Now().Add(tc.deadline))
			}
			requireLifetime(t, sess.lifetime(), tc.want, tc.slack)
		})
	}
}

func Test_Session_IsEmptyFresh(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		prepare func(*Session)
		name    string
		empty   bool
	}{
		{name: "new and empty", prepare: func(*Session) {}, empty: true},
		{
			name:    "only the absolute timeout marker",
			prepare: func(s *Session) { s.setAbsExpiration(time.Now().Add(time.Hour)) },
			empty:   true,
		},
		{name: "holds a value", prepare: func(s *Session) { s.Set("k", "v") }},
		{name: "a value that was removed again leaves nothing", empty: true, prepare: func(s *Session) {
			s.Set("k", "v")
			s.Delete("k")
		}},
		{name: "not new", prepare: func(s *Session) {
			s.mu.Lock()
			s.isFresh = false
			s.mu.Unlock()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := newSessionWithStorage(t, storagetest.New())
			tc.prepare(sess)
			require.Equal(t, tc.empty, sess.isEmptyFresh())
		})
	}

	t.Run("a session without a data map is never skipped", func(t *testing.T) {
		t.Parallel()
		require.False(t, (&Session{isFresh: true}).isEmptyFresh())
	})
}

// A save reads the storage again only when its shard changed since the load. A shard that was
// changed before the load costs the request nothing: the load records the generation it found.
//
// conventions:ignore parallel: every test bumps the generations of the shards, which are shared,
// and a bump between the load and the save would make the read legitimate.
func Test_Session_Save_ReadsTheStorageOnlyIfTheShardChangedSinceTheLoad(t *testing.T) {
	app := fiber.New()
	logged := storagetest.New()
	store := NewStore(Config{Storage: logged})
	id := seedSession(t, app, store, func(sess *Session) { sess.Set("user", "alice") })
	sibling := store.KeyGenerator()
	for lockFor(keyNamespace+sibling) != lockFor(keyNamespace+id) {
		sibling = store.KeyGenerator()
	}
	require.NoError(t, store.Delete(t.Context(), sibling))

	sess := loadSession(t, app, store, id)
	logged.ClearCalls()
	require.NoError(t, sess.Save())
	require.Equal(t, []string{keyNamespace + id}, logged.CallKeys(storagetest.OpSet))
	require.Empty(t, logged.CallKeys(storagetest.OpGet), "the save only writes")
}

// A session that goes back to the pool forgets the record it replaced, which the next request that
// gets it must not delete when it ends its own session, and that it was told to leave a fiber.Ctx, or
// it would not use the one of the next request.
// conventions:ignore parallel: it looks at a session after it went back to the shared pool
func Test_Session_ReleaseForgetsItsRequest(t *testing.T) {
	sess := acquireSession()
	sess.unreadable = storageKey(sessionKey("left alone"))
	sess.leaveCtx(&fasthttp.RequestCtx{})
	releaseSession(sess)
	rctx, _ := sess.reach()
	require.Empty(t, sess.unreadable)
	require.Nil(t, rctx)

	sess = acquireSession()
	sess.leaveCtx(nil)
	releaseSession(sess)
	_, left := sess.reach()
	require.False(t, left)
}

// A request that rotated its loaded session still runs when the new ID, or every session, is deleted: its save
// must not store the rotated session after all.
func Test_Session_EndAfterRegenerate(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(store *Store, id string) error{
		"store.Delete": func(store *Store, id string) error { return store.Delete(context.Background(), id) },
		"store.Reset":  func(store *Store, _ string) error { return store.Reset(context.Background()) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			store := NewStore(Config{Storage: memory.New()})
			id := seedSession(t, app, store, func(sess *Session) { sess.Set("user", "alice") })

			sess := loadSession(t, app, store, id)
			require.NoError(t, sess.Regenerate())
			newID := sess.ID()
			require.NoError(t, end(store, newID))
			sess.Set("cart", "1")
			require.NoError(t, sess.Save())

			sessionTestRequireGone(t, store, id)
			sessionTestRequireGone(t, store, newID)
			require.Empty(t, sess.ctx.Response().Header.Peek(fiber.HeaderSetCookie))
		})
	}
}

// A session saved after Destroy starts over under a new ID and deadline: an entry under the destroyed ID would
// let a request that loaded the session before store its own copy over it.
func Test_Session_SaveAfterDestroy(t *testing.T) {
	t.Parallel()
	for name, finish := range map[string]func(*Session) error{
		"Save":       (*Session).Save,
		"Regenerate": func(sess *Session) error { return errors.Join(sess.Regenerate(), sess.Save()) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			store := NewStore(Config{Storage: memory.New(), AbsoluteTimeout: time.Hour})
			id := seedSession(t, app, store, func(sess *Session) { sess.Set("user", "alice") })
			inFlight := loadSession(t, app, store, id)
			require.NoError(t, inFlight.Save())

			ending := loadSession(t, app, store, id)
			require.NoError(t, ending.Destroy())
			require.NoError(t, finish(ending))
			newID := ending.ID()
			require.NotEqual(t, id, newID)
			sessionTestRequireGone(t, store, id)
			stored := sessionTestStored(t, store, newID)
			require.Nil(t, stored.Get("user"))
			require.False(t, stored.absExpiration().IsZero())
			require.Contains(t, string(ending.ctx.Response().Header.Peek(fiber.HeaderSetCookie)), "session_id="+newID)
			// Ended after its save, it is not stored again by a later one.
			require.NoError(t, store.Delete(context.Background(), newID))
			require.NoError(t, ending.Save())
			sessionTestRequireGone(t, store, newID)
			require.Empty(t, ending.ctx.Response().Header.Peek(fiber.HeaderSetCookie))

			inFlight.Set("cart", "1")
			require.NoError(t, finish(inFlight))
			sessionTestRequireGone(t, store, id)
			sessionTestRequireGone(t, store, inFlight.ID())
			// The ID its first save sent is not handed out once another request ended the session.
			require.Empty(t, inFlight.ctx.Response().Header.Peek(fiber.HeaderSetCookie))
		})
	}
}

// An ended session takes the ID its earlier save sent off the response, from a header as from a cookie, and leaves
// a value written there since.
func Test_Session_EndedSaveWithdrawsSentID(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		header    string
		want      string
		extractor extractors.Extractor
	}{
		"cookie":               {extractor: extractors.FromCookie("session_id"), header: fiber.HeaderSetCookie},
		"header":               {extractor: extractors.FromHeader("X-Session"), header: "X-Session"},
		"cookie written since": {extractor: extractors.FromCookie("session_id"), header: fiber.HeaderSetCookie, want: "session_id=other"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := NewStore(Config{Extractor: tc.extractor})
			sess, err := store.Get(apptest.Ctx(t, fiber.New()))
			require.NoError(t, err)
			t.Cleanup(sess.Release)
			sess.Set("user", "alice")
			require.NoError(t, sess.Save())
			if tc.want != "" {
				sess.ctx.Cookie(&fiber.Cookie{Name: "session_id", Value: "other"})
			}
			require.NoError(t, store.Delete(context.Background(), sess.ID()))
			require.NoError(t, sess.Save())
			if tc.want == "" {
				require.Empty(t, sess.ctx.Response().Header.Peek(tc.header))
			} else {
				require.Contains(t, string(sess.ctx.Response().Header.Peek(tc.header)), tc.want)
			}
		})
	}
}
