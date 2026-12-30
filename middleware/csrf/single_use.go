package csrf

import (
	"sync"
	"time"

	"github.com/gofiber/utils/v2"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/memory"
)

// usedGrace is how long a token stays refused after the request that used it: another request
// may have read it before that one removed it or saved the session.
const usedGrace = time.Minute

// singleUse gives each token to one request of this process.
type singleUse struct {
	// used holds the taken tokens, which the session middleware still stores until it saves behind the handler.
	used *memory.Storage
	// inFlight holds the tokens between their read and their removal.
	inFlight sync.Map
}

func newSingleUse() *singleUse {
	return &singleUse{used: memory.New()}
}

// take removes the token and returns a copy of its key, or "" when it is not stored or another request took it.
func (s *singleUse) take(c fiber.Ctx, token string, cfg *Config, sessionManager *sessionManager, storageManager *storageManager) (string, error) {
	key := utils.CopyString(token)
	if _, taken := s.inFlight.LoadOrStore(key, struct{}{}); taken {
		return "", nil
	}
	defer s.inFlight.Delete(key)

	if s.used.Get(key) != nil {
		return "", nil
	}
	raw, err := getRawFromStorage(c, key, cfg, sessionManager, storageManager)
	if err != nil || raw == nil {
		return "", err
	}
	// Before the removal: dropReturned finds it for a token stored again after that.
	s.used.Set(key, true, cfg.IdleTimeout)
	if err := deleteTokenFromStorage(c, key, cfg, sessionManager, storageManager); err != nil {
		s.used.Delete(key)
		return "", err
	}
	return key, nil
}

// dropReturned removes the token a safe request has just renewed when another request took it meanwhile.
// Behind the session middleware nothing is stored yet, and a removal would make a reader of the session its writer.
func (s *singleUse) dropReturned(c fiber.Ctx, token string, cfg *Config, sessionManager *sessionManager, storageManager *storageManager) error {
	if s.used.Get(token) == nil || cfg.Session != nil && sessionManager.middleware(c) != nil {
		return nil
	}
	return deleteTokenFromStorage(c, token, cfg, sessionManager, storageManager)
}

// done ends the request that took the token.
func (s *singleUse) done(key string) {
	s.used.Set(key, true, usedGrace)
}
