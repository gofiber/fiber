package csrf

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/log"
	"github.com/gofiber/fiber/v3/middleware/session"
)

type sessionManager struct {
	session *session.Store
	// codecWarning keeps the warning about a middleware with a Codec to one line.
	codecWarning sync.Once
}

type sessionKeyType int

const (
	sessionKey sessionKeyType = 0
)

func newSessionManager(s *session.Store) *sessionManager {
	// Create new storage handler
	sessionManager := new(sessionManager)
	if s != nil {
		// Use provided storage if provided
		sessionManager.session = s

		// Register the sessionKeyType and Token type
		s.RegisterType(sessionKeyType(0))
		s.RegisterType(Token{})
	}
	return sessionManager
}

// middleware returns the session middleware the token is kept in: the one of the store csrf
// was given and, when that store has none in the request, the innermost one, which is what
// csrf used before it could tell them apart. It is nil when no session middleware runs, and
// when the innermost one belongs to a store with a Codec, whose sessions cannot hold the token
// because its key is not a string. The store csrf was given is then asked for its own session,
// which Store.Get refuses while a session middleware runs: no token is kept, and an unsafe
// request is refused. That is logged, once.
func (m *sessionManager) middleware(c fiber.Ctx) *session.Middleware {
	if sess := m.session.FromContext(c); sess != nil {
		return sess
	}
	sess := session.FromContext(c)
	if sess != nil && sess.Store().Codec != nil {
		m.codecWarning.Do(func() {
			log.Warn("csrf: the session middleware of the request has a Codec, which cannot hold the token, " +
				"and the store given as Session has no middleware in it, so no token is kept and unsafe requests " +
				"are refused; run the middleware of that store in front of csrf, or use Storage")
		})
		return nil
	}
	return sess
}

// load returns the session of the store. It is nil when a session middleware runs that cannot hold the token
// (see middleware): the store refuses its own session then, which is no failure, and no token is kept.
func (m *sessionManager) load(c fiber.Ctx) (*session.Session, error) {
	sess, err := m.session.Get(c)
	if err != nil {
		if errors.Is(err, session.ErrSessionAlreadyLoadedByMiddleware) {
			return nil, nil //nolint:nilnil // documented: no session is no failure here
		}
		return nil, fmt.Errorf("csrf: failed to load session: %w", err)
	}
	return sess, nil
}

// save saves a session load returned.
func save(sess *session.Session) error {
	if err := sess.Save(); err != nil {
		return fmt.Errorf("csrf: failed to save session: %w", err)
	}
	return nil
}

// get token from session
func (m *sessionManager) getRaw(c fiber.Ctx, key string, raw []byte) ([]byte, error) {
	sess := m.middleware(c)
	var token Token
	var ok bool

	if sess != nil {
		token, ok = sess.Get(sessionKey).(Token)
	} else {
		// Try to get the session from the store
		storeSess, err := m.load(c)
		if storeSess == nil {
			return nil, err
		}
		// token.Raw stays valid after Release only because session Reset() does
		// not scrub values; copy it before Release if that ever changes.
		defer storeSess.Release()
		token, ok = storeSess.Get(sessionKey).(Token)
	}

	if ok {
		if token.Expiration.Before(time.Now()) || key != token.Key || !compareTokens(raw, token.Raw) {
			return nil, nil
		}
		return token.Raw, nil
	}

	return nil, nil
}

// setRaw stores the token in the session, or renews it, and returns when it expires.
func (m *sessionManager) setRaw(c fiber.Ctx, key string, raw []byte, exp time.Duration) (time.Time, error) {
	expires := time.Now().Add(exp)
	sess := m.middleware(c)
	if sess != nil {
		// A token still stored with more than half its lifetime left is left as it is: a Set
		// would make this request a writer of the session, whose save then stands in for a
		// change another request stored while it ran, such as a role taken away. The cookie
		// expires with the token, so the browser does not keep sending one that is gone.
		if token, ok := sess.Get(sessionKey).(Token); ok && token.Key == key && token.kept(raw, exp) {
			return token.Expiration, nil
		}
		// the key is crucial in crsf and sometimes a reference to another value which can be reused later(pool/unsafe values concept), so a copy is made here
		sess.Set(sessionKey, Token{Key: key, Raw: raw, Expiration: expires})
	} else {
		// Try to get the session from the store
		storeSess, err := m.load(c)
		if storeSess == nil {
			return expires, err
		}
		defer storeSess.Release()
		storeSess.Set(sessionKey, Token{Key: key, Raw: raw, Expiration: expires})
		if err := save(storeSess); err != nil {
			return time.Time{}, err
		}
	}
	return expires, nil
}

// keptKey returns the key of the token the session middleware holds when setRaw would leave it as it is, or "".
func (m *sessionManager) keptKey(c fiber.Ctx, raw []byte, exp time.Duration) string {
	if sess := m.middleware(c); sess != nil {
		if token, ok := sess.Get(sessionKey).(Token); ok && token.kept(raw, exp) {
			return token.Key
		}
	}
	return ""
}

// kept reports whether setRaw leaves the token as it is: it has more than half its lifetime left.
func (t *Token) kept(raw []byte, exp time.Duration) bool {
	return compareTokens(raw, t.Raw) && time.Until(t.Expiration) > exp/2
}

// delete token from session
func (m *sessionManager) delRaw(c fiber.Ctx) error {
	sess := m.middleware(c)
	if sess != nil {
		sess.Delete(sessionKey)
		return nil
	}
	// Try to get the session from the store
	storeSess, err := m.load(c)
	if storeSess == nil {
		return err
	}
	defer storeSess.Release()
	storeSess.Delete(sessionKey)
	return save(storeSess)
}
