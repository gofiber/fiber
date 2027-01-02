package limiter

import (
	"context"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

// FixedWindow implements a fixed-window rate limiting strategy.
type FixedWindow struct{}

// New creates a new fixed window middleware handler. Unset fields of cfg take their defaults.
func (FixedWindow) New(cfg *Config) fiber.Handler {
	cfg = withDefaults(cfg)

	// Create manager to simplify storage operations ( see manager.go )
	ctr := &fixedCounter{cfg: cfg, manager: newManager(cfg.Storage, !cfg.DisableValueRedaction)}

	// Update timestamp every second
	utils.StartTimeStampUpdater()

	return lifecycle[fixedHit]{cfg: cfg, ctr: ctr}.New()
}

// fixedCounter counts FixedWindow's hits in an entry per client that holds the hits of its open window. It reads
// and writes the entry under the lock of the key.
type fixedCounter struct {
	cfg     *Config
	manager *manager
}

// fixedHit is a hit FixedWindow counted.
type fixedHit struct {
	// ctx is the request's context, whose values the storage calls that give the hit back see too.
	ctx context.Context //nolint:containedctx // a hit lives as long as its request, and gives itself back with the request's context
	// shard has the lock of the entry's key.
	shard *lockShard
	// key is the entry's key. The client's key may point into request memory the handler can rewrite, so key is a
	// copy when the entry is read again.
	key string
	// windowEnd is when the hit's window ends, which tells it from the windows after it.
	windowEnd uint64
}

func (f *fixedCounter) count(
	c fiber.Ctx, client string, limit int, windowSec uint64, refusal refusalRule,
) (fixedHit, tally, error) {
	// The key may point into request memory the handler can rewrite: entryKey copies it for a Storage
	// that may keep it. The built-in store copies the keys it keeps, so only the re-read needs one.
	key := f.manager.entryKey(client)

	// Lock entry
	shard := f.manager.shard(key)
	defer shard.lock(key).Unlock()

	ctx := c.Context()

	// Get entry from pool and release when finished
	e, err := f.manager.get(ctx, key)
	if err != nil {
		return fixedHit{}, tally{}, err
	}

	// Get timestamp
	ts := f.cfg.currentSecond()

	// Rotate window
	e.rotateFixed(ts, windowSec)

	// Increment hits
	e.currHits++

	// Calculate when it resets in seconds, and how many hits are left
	resetInSec := e.exp - ts
	hit := fixedHit{ctx: ctx, key: key, shard: shard, windowEnd: e.exp}
	counted := tally{remaining: limit - e.currHits, resetInSec: resetInSec, retryAfter: resetInSec}

	if counted.remaining < 0 && refusal == dropRefusal {
		e.currHits--
	}

	// Update storage
	if setErr := f.manager.set(ctx, key, e, e.ttl(ts)); setErr != nil {
		return fixedHit{}, tally{}, errPersist(setErr)
	}

	if refusal.rereads(counted) && f.manager.copiesKeys() {
		hit.key = utils.CopyString(key)
	}
	return hit, counted, nil
}

func (f *fixedCounter) giveBackRefusal(hit fixedHit) error {
	_, err := f.takeBack(hit)
	return err
}

func (f *fixedCounter) giveBack(hit fixedHit, counted tally, limit int) (tally, error) {
	hits, err := f.takeBack(hit)
	if err != nil {
		return tally{}, err
	}
	counted.remaining = limit - hits
	return counted, nil
}

// takeBack takes hit off its window and returns how many hits the entry holds then. A hit whose window has ended
// is left alone: the entry no longer counts it.
func (f *fixedCounter) takeBack(hit fixedHit) (int, error) {
	defer hit.shard.lock(hit.key).Unlock()
	ctx, cancel := f.manager.giveBackContext(hit.ctx)
	defer cancel()
	e, err := f.manager.get(ctx, hit.key)
	if err != nil {
		return 0, err
	}
	// Only credit the hit back if it still belongs to the same window;
	// after a rollover the original hit no longer counts toward e.currHits.
	if e.exp == hit.windowEnd && e.currHits > 0 {
		e.currHits--
	}
	// set hands e back to the pool, so read it first.
	hits := e.currHits
	if err := f.manager.set(ctx, hit.key, e, e.ttl(f.cfg.currentSecond())); err != nil {
		return 0, errPersist(err)
	}
	return hits, nil
}

func (e *item) rotateFixed(ts, windowSec uint64) {
	if e.exp == 0 {
		e.exp = ts + windowSec
	} else if ts >= e.exp {
		e.currHits = 0
		e.exp = ts + windowSec
	}
}

// ttl keeps the entry until its window ends, whichever request opened it, for at least a second.
func (e *item) ttl(ts uint64) time.Duration {
	d, _ := secondsToDuration(max(e.exp, ts+1) - ts)
	return d
}
