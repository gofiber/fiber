package csrf

import (
	"fmt"
	"time"

	"github.com/gofiber/fiber/v3/internal/redact"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/memory"
	"github.com/gofiber/fiber/v3/internal/storagectx"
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

// get raw data from storage or memory
func (m *storageManager) getRaw(c fiber.Ctx, key string) ([]byte, error) {
	if m.storage != nil {
		ctx, release := storagectx.NewWithContextValues(c)
		defer release()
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
func (m *storageManager) setRaw(c fiber.Ctx, key string, raw []byte, exp time.Duration) error {
	if m.storage != nil {
		ctx, release := storagectx.NewWithContextValues(c)
		defer release()
		if err := m.storage.SetWithContext(ctx, storagePrefix+key, raw, exp); err != nil {
			return fmt.Errorf("csrf: failed to store key %q: %w", m.logKey(key), err)
		}
		return nil
	}

	m.memory.Set(key, raw, exp)
	return nil
}

// delete data from storage or memory
func (m *storageManager) delRaw(c fiber.Ctx, key string) error {
	if m.storage != nil {
		ctx, release := storagectx.NewWithContextValues(c)
		defer release()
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
