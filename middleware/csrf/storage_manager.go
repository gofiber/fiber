package csrf

import (
	"context"
	"fmt"
	"time"

	"github.com/gofiber/fiber/v3/internal/redact"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/memory"
)

// storagePrefix keeps tokens apart from other middleware sharing the Storage, as the client
// names the token; the concatenation also gives the Storage a key that outlives the request.
const storagePrefix = "csrf:"

type storageManager struct {
	memory           *memory.Storage
	storage          fiber.Storage
	shouldRedactKeys bool
}

func newStorageManager(storage fiber.Storage, shouldRedactKeys bool) *storageManager {
	// Create new storage handler
	storageManager := &storageManager{
		shouldRedactKeys: shouldRedactKeys,
	}
	if storage != nil {
		// Use provided storage if provided
		storageManager.storage = storage
	} else {
		// Fallback to memory storage
		storageManager.memory = memory.New()
	}
	return storageManager
}

// hold is sessionManager.hold for tokens that are stored on their own. A safe request is handed the one of its cookie, if
// that is valid, which is renewed every time.
func (m *storageManager) hold(c fiber.Ctx, sent string, cfg *Config, singleUse *singleUse) (string, time.Time, error) {
	var token string
	switch {
	case sent == "":
		if cookieToken := c.Cookies(cfg.CookieName); cookieToken != "" {
			valid, err := m.has(c, cookieToken)
			if err != nil {
				return "", time.Time{}, err
			}
			if valid {
				token = cookieToken
			}
		}
	case cfg.SingleUseToken:
		if taken, err := singleUse.take(c, sent, cfg, m); err != nil || !taken {
			return "", time.Time{}, err
		}
	default:
		if valid, err := m.has(c, sent); err != nil || !valid {
			return "", time.Time{}, err
		}
		token = sent
	}
	if token == "" {
		token = cfg.KeyGenerator()
	}

	expires, err := m.renew(c, token, cfg)
	if err == nil && cfg.SingleUseToken && singleUse.takenMeanwhile(token) { // and is stored again now
		if err = deleteTokenFromStorage(c, token, cfg, nil, m); err == nil {
			token = cfg.KeyGenerator()
			expires, err = m.renew(c, token, cfg)
		}
	}
	if err != nil {
		return "", time.Time{}, err
	}
	return token, expires, nil
}

// has reports whether the token is stored.
func (m *storageManager) has(ctx context.Context, token string) (bool, error) {
	raw, err := m.getRaw(ctx, token)
	if err != nil {
		return false, fmt.Errorf("csrf: failed to fetch token from storage: %w", err)
	}
	return raw != nil, nil
}

// renew stores the token for its full lifetime and returns when it expires.
func (m *storageManager) renew(ctx context.Context, token string, cfg *Config) (time.Time, error) {
	if err := m.setRaw(ctx, token, dummyValue, cfg.IdleTimeout); err != nil {
		return time.Time{}, fmt.Errorf("csrf: failed to store token in storage: %w", err)
	}
	return time.Now().Add(cfg.IdleTimeout), nil
}

// get raw data from storage or memory
func (m *storageManager) getRaw(ctx context.Context, key string) ([]byte, error) {
	if m.storage != nil {
		raw, err := m.storage.GetWithContext(ctx, storagePrefix+key)
		if err != nil {
			return nil, fmt.Errorf("csrf: failed to get value from storage: %w", err)
		}
		return raw, nil
	}

	if value := m.memory.Get(key); value != nil {
		raw, ok := value.([]byte)
		if !ok {
			return nil, fmt.Errorf("csrf: unexpected value type %T in storage", value)
		}
		return raw, nil
	}

	return nil, nil
}

// set data to storage or memory
func (m *storageManager) setRaw(ctx context.Context, key string, raw []byte, exp time.Duration) error {
	if m.storage != nil {
		if err := m.storage.SetWithContext(ctx, storagePrefix+key, raw, exp); err != nil {
			return fmt.Errorf("csrf: failed to store key %q: %w", m.logKey(key), err)
		}
		return nil
	}

	m.memory.Set(key, raw, exp)
	return nil
}

// delete data from storage or memory
func (m *storageManager) delRaw(ctx context.Context, key string) error {
	if m.storage != nil {
		if err := m.storage.DeleteWithContext(ctx, storagePrefix+key); err != nil {
			return fmt.Errorf("csrf: failed to delete key %q: %w", m.logKey(key), err)
		}
		return nil
	}

	m.memory.Delete(key)
	return nil
}

func (m *storageManager) logKey(key string) string {
	return redact.Value(key, m.shouldRedactKeys)
}
