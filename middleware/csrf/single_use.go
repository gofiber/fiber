package csrf

import (
	"sync"
	"time"

	"github.com/gofiber/utils/v2"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/memory"
)

// usedGrace is how long a token stays refused after the request that used it: another request
// may have read the session before that one saved it.
const usedGrace = time.Minute

// singleUse gives each token to one request of this process.
type singleUse struct {
	// used holds the tokens the session middleware still stores, as it saves behind the handler.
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
	if err := deleteTokenFromStorage(c, key, cfg, sessionManager, storageManager); err != nil {
		return "", err
	}
	if cfg.Session != nil && sessionManager.middleware(c) != nil {
		s.used.Set(key, true, cfg.IdleTimeout)
	}
	return key, nil
}

// done ends the request that took the token.
func (s *singleUse) done(key string) {
	if s.used.Get(key) != nil {
		s.used.Set(key, true, usedGrace)
	}
}
