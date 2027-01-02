package csrf

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/memory"
)

// usedGrace is how long a token stays refused after the request that used it: another request
// may have read it before that one removed it or saved the session. One that goes on for longer
// than that still brings the token back to the client.
const usedGrace = time.Minute

// singleUse gives each token to one request of this process. It also knows the tokens that DeleteToken has removed.
type singleUse struct {
	// used holds the taken tokens, which a request that read them before may still renew or hand out. The value is the
	// fasthttp.RequestCtx of the request that took the token, while that runs. It is made when it is first asked for: only
	// DeleteToken needs it without SingleUseToken.
	used func() *memory.Storage
	// inFlight holds the tokens between their read from the storage and their removal.
	inFlight sync.Map
	// changes counts what was added to used, so that a request looks there only if something was while it ran.
	changes atomic.Uint64
}

func newSingleUse() *singleUse {
	return &singleUse{used: sync.OnceValue(memory.New)}
}

// add notes that the token was taken, by the request by if that still runs.
func (s *singleUse) add(token string, by any, exp time.Duration) {
	s.used().Set(token, by, exp)
	s.changes.Add(1)
}

// take removes the token from the storage, and reports whether it was there and no other request took it.
func (s *singleUse) take(c fiber.Ctx, token string, cfg *Config, storageManager *storageManager) (bool, error) {
	if _, taken := s.inFlight.LoadOrStore(token, struct{}{}); taken {
		return false, nil
	}
	defer s.inFlight.Delete(token)

	if s.takenMeanwhile(token) {
		return false, nil
	}
	valid, err := storageManager.has(c, token)
	if err != nil || !valid {
		return false, err
	}
	// Before the removal: takenMeanwhile finds it for a token stored again after that.
	s.add(token, true, cfg.IdleTimeout)
	if err := deleteTokenFromStorage(c, token, cfg, nil, storageManager); err != nil {
		s.used().Delete(token)
		return false, err
	}
	return true, nil
}

// takenMeanwhile reports whether another request took the token.
func (s *singleUse) takenMeanwhile(token string) bool {
	return s.used().Get(token) != nil
}

// begin notes that the request of c took the token, until done is called.
func (s *singleUse) begin(c fiber.Ctx, token string, exp time.Duration) {
	s.add(token, c.RequestCtx(), exp)
}

// takenBy reports whether the request of c took the token itself.
func (s *singleUse) takenBy(c fiber.Ctx, token string) bool {
	request, ok := s.used().Get(token).(*fasthttp.RequestCtx)
	return ok && request == c.RequestCtx()
}

// done ends the request that took the token.
func (s *singleUse) done(key string) {
	s.add(key, true, usedGrace)
}
