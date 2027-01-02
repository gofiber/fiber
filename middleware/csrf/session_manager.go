package csrf

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/sessionvalue"
	"github.com/gofiber/fiber/v3/internal/storagectx"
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

// KeptInSession has a save of the session leave the token as it is stored, see sessionvalue.
func (sessionKeyType) KeptInSession() {}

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

// hold returns the token of the session for the request, and when it expires. A session without a valid one is given one,
// and one with less than half of its lifetime left is renewed. The token is stored at once and on its own: requests that
// run at the same time are given the same one, and store nothing else that they have loaded with it.
//
// sent is the token that an unsafe request sent, or "" for a safe one. If the session does not have it, "" is returned. With
// SingleUseToken it is replaced.
func (m *sessionManager) hold(c fiber.Ctx, sent string, cfg *Config, singleUse *singleUse) (string, time.Time, error) {
	expires := time.Now().Add(cfg.IdleTimeout)
	var sess *session.Session
	managed := m.middleware(c)
	if managed != nil {
		sess = managed.Session
	} else {
		var err error
		if sess, err = m.load(c); err != nil {
			return "", time.Time{}, fmt.Errorf("csrf: failed to fetch token from storage: %w", err)
		}
		if sess == nil { // no session can hold the token
			if sent != "" {
				return "", time.Time{}, nil
			}
			return cfg.KeyGenerator(), expires, nil
		}
		defer sess.Release()
	}

	replaces := sent != "" && cfg.SingleUseToken
	if cfg.SingleUseToken { // as in storageManager.hold
		restore := detach(c)
		defer restore()
	}
	ctx, release := storagectx.New(c)
	defer release()
	var token Token
	next := ""
	err := sessionvalue.Update(ctx, sess, sessionKey, func(value any) (any, bool) {
		var ok bool
		token, ok = value.(Token)
		valid := ok && !token.Expiration.Before(time.Now()) && compareTokens(dummyValue, token.Raw) &&
			(!cfg.SingleUseToken || !singleUse.takenMeanwhile(token.Key))
		switch {
		case sent != "" && (!valid || !compareStrings(sent, token.Key)):
			token = Token{}
			return nil, false
		case !valid || replaces:
			if next == "" {
				next = cfg.KeyGenerator()
			}
			token = Token{Key: next, Raw: dummyValue, Expiration: expires}
		case time.Until(token.Expiration) > cfg.IdleTimeout/2:
			return nil, false
		default:
			token.Expiration = expires
		}
		return token, true
	})
	if err == nil && token.Key == "" {
		return "", time.Time{}, nil
	}
	if err == nil && managed == nil {
		err = save(sess) // slides the idle timeout of the session and sends its cookie
	}
	switch {
	case err == nil:
		return token.Key, token.Expiration, nil
	case replaces:
		return "", time.Time{}, fmt.Errorf("csrf: failed to delete token from storage: %w", err)
	default:
		return "", time.Time{}, fmt.Errorf("csrf: failed to store token in storage: %w", err)
	}
}

// delete token from session
func (m *sessionManager) delRaw(c fiber.Ctx) error {
	remove := func(value any) (any, bool) { return nil, value != nil }
	if sess := m.middleware(c); sess != nil {
		return sessionvalue.Update(c, sess.Session, sessionKey, remove)
	}
	// Try to get the session from the store
	storeSess, err := m.load(c)
	if storeSess == nil {
		return err
	}
	defer storeSess.Release()
	if err := sessionvalue.Update(c, storeSess, sessionKey, remove); err != nil {
		return err
	}
	return save(storeSess)
}
