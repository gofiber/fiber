package limiter

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/clocktest"
	"github.com/gofiber/fiber/v3/internal/storagetest"
)

// slowCounters adds a round-trip delay to every operation, as a network storage would.
type slowCounters struct {
	*storagetest.Counters
	delay time.Duration
}

func (s *slowCounters) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	time.Sleep(s.delay)
	return s.Counters.GetWithContext(ctx, key)
}

func (s *slowCounters) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	time.Sleep(s.delay)
	return s.Counters.SetWithContext(ctx, key, val, exp)
}

func (s *slowCounters) IncrementWithContext(ctx context.Context, key string, delta int64, exp time.Duration) (int64, time.Duration, error) {
	time.Sleep(s.delay)
	return s.Counters.IncrementWithContext(ctx, key, delta, exp)
}

// sendConcurrently sends n requests split over apps at once and returns how many were admitted.
func sendConcurrently(t *testing.T, apps []*fiber.App, n int) int64 {
	t.Helper()
	var admitted atomic.Int64
	var wg sync.WaitGroup
	for i := range n {
		app := apps[i%len(apps)]
		wg.Go(func() {
			resp := apptest.Do(t, app, "/", fiber.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
			if resp.StatusCode == fiber.StatusOK {
				admitted.Add(1)
			}
		})
	}
	wg.Wait()
	return admitted.Load()
}

// Limiters that share a storage and a key, as instances behind a load balancer do, admit exactly Max
// between them: each hit is one atomic increment, so no limiter's count overwrites another's.
// FixedWindow admits up to about Max per limiter here, since each limiter serializes only its own requests.
func Test_Limiter_AtomicFixedWindow_SharedStorage(t *testing.T) {
	t.Parallel()
	const maxRequests, requests = 50, 400
	for _, tc := range []struct {
		name     string
		limiters int
		delay    time.Duration
	}{
		{name: "2 limiters", limiters: 2},
		{name: "2 limiters, slow storage", limiters: 2, delay: 200 * time.Microsecond},
		{name: "4 limiters, slow storage", limiters: 4, delay: 200 * time.Microsecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			storage := &slowCounters{Counters: storagetest.NewCounters(nil), delay: tc.delay}
			apps := make([]*fiber.App, tc.limiters)
			for i := range apps {
				apps[i] = limiterTestApp(&Config{
					Storage:           storage,
					Max:               maxRequests,
					Expiration:        time.Minute,
					LimiterMiddleware: AtomicFixedWindow{},
					KeyGenerator:      func(fiber.Ctx) string { return "shared" },
				})
			}
			require.Equal(t, int64(maxRequests), sendConcurrently(t, apps, requests))
			require.Equal(t, []byte("400"), storage.Data[counterPrefix+"shared"], "every request counted once")
		})
	}
}

// The window opens with the first hit and lasts Expiration as the storage keeps it; the headers and
// Retry-After count down from there.
func Test_Limiter_AtomicFixedWindow_Window(t *testing.T) {
	t.Parallel()
	clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
	storage := storagetest.NewCounters(clock.Now)
	app := limiterTestApp(&Config{Storage: storage, Max: 2, Expiration: 10 * time.Second, LimiterMiddleware: AtomicFixedWindow{}, clock: clock.Now})

	expect := func(status int, remaining, reset string) {
		t.Helper()
		resp := apptest.Expect(t, app, "/", status)
		if status == fiber.StatusOK {
			require.Equal(t, "2", resp.Header.Get(xRateLimitLimit))
			require.Equal(t, remaining, resp.Header.Get(xRateLimitRemaining))
			require.Equal(t, reset, resp.Header.Get(xRateLimitReset))
			return
		}
		require.Equal(t, reset, resp.Header.Get(fiber.HeaderRetryAfter))
	}
	expect(fiber.StatusOK, "1", "10")
	clock.Add(3 * time.Second)
	expect(fiber.StatusOK, "0", "7")
	expect(fiber.StatusTooManyRequests, "", "7")
	clock.Add(6500 * time.Millisecond)
	expect(fiber.StatusTooManyRequests, "", "1")
	clock.Add(500 * time.Millisecond)
	expect(fiber.StatusOK, "1", "10")
}

// The Skip options give a hit back with a second increment of -1, while its window is open.
func Test_Limiter_AtomicFixedWindow_Skip(t *testing.T) {
	t.Parallel()
	failing := func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusInternalServerError) }
	passing := func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) }
	for _, tc := range []struct {
		handler      fiber.Handler
		limitReached fiber.Handler
		name         string
		count        string // the counter after the requests
		statuses     []int
		skipFailed   bool
		skipSuccess  bool
	}{
		{name: "no skip counts every request", handler: passing, statuses: []int{200, 429, 429}, count: "3"},
		{name: "skip failed gives failed requests back", handler: failing, skipFailed: true, statuses: []int{500, 500, 500}, count: "0"},
		{name: "skip failed gives refusals back", handler: passing, skipFailed: true, statuses: []int{200, 429, 429}, count: "1"},
		{
			name: "a refusal answered below 400 counts", handler: passing, skipFailed: true, statuses: []int{200, 200, 200}, count: "3",
			limitReached: func(c fiber.Ctx) error { return c.Status(fiber.StatusOK).SendString("slow down") },
		},
		{name: "skip successful gives passing requests back", handler: passing, skipSuccess: true, statuses: []int{200, 200, 200}, count: "0"},
		{name: "skip successful gives refusals back", handler: failing, skipSuccess: true, statuses: []int{500, 429, 429}, count: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			storage := storagetest.NewCounters(nil)
			app := fiber.New()
			app.Use(New(Config{
				Storage: storage, Max: 1, Expiration: time.Minute, LimiterMiddleware: AtomicFixedWindow{},
				SkipFailedRequests: tc.skipFailed, SkipSuccessfulRequests: tc.skipSuccess, LimitReached: tc.limitReached,
			}))
			app.Get("/", tc.handler)
			for i, status := range tc.statuses {
				require.Equal(t, status, apptest.Do(t, app, "/").StatusCode, "request %d", i)
			}
			require.Equal(t, []byte(tc.count), storage.Data[counterPrefix+"0.0.0.0"])
		})
	}
}

// AtomicFixedWindow's storage round trips: an increment for each request and one of -1 for each hit given back,
// as Test_Limiter_StorageRoundTrips pins the reads and writes of the other strategies.
func Test_Limiter_AtomicFixedWindow_Increments(t *testing.T) {
	t.Parallel()
	refuseWith := func(status int) fiber.Handler { return func(c fiber.Ctx) error { return c.SendStatus(status) } }
	for _, tc := range []struct {
		limitReached fiber.Handler
		name         string
		first        []string // the increments of the first request, which is admitted
		second       []string // those of the second request, which is answered status
		status       int
		skipFailed   bool
		skipSuccess  bool
	}{
		{name: "counted", first: []string{"1"}, second: []string{"1"}, status: 429},
		{name: "skipped hit", skipSuccess: true, first: []string{"1", "-1"}, second: []string{"1", "-1"}, status: 200},
		{name: "dropped refusal", skipFailed: true, first: []string{"1"}, second: []string{"1", "-1"}, status: 429},
		{
			name: "held refusal given back", skipFailed: true, limitReached: refuseWith(503),
			first: []string{"1"}, second: []string{"1", "-1"}, status: 503,
		},
		{
			name: "held refusal kept", skipFailed: true, limitReached: refuseWith(200),
			first: []string{"1"}, second: []string{"1"}, status: 200,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			storage := storagetest.NewCounters(nil)
			app := limiterTestApp(&Config{
				Storage: storage, Max: 1, Expiration: time.Minute, LimiterMiddleware: AtomicFixedWindow{},
				SkipFailedRequests: tc.skipFailed, SkipSuccessfulRequests: tc.skipSuccess,
				LimitReached: tc.limitReached,
			})
			// deltas returns the increments sent since it was last called.
			deltas := func() []string {
				var sent []string
				for _, call := range storage.Calls(storagetest.OpIncrement) {
					sent = append(sent, string(call.Value))
				}
				storage.ClearCalls()
				return sent
			}
			apptest.Expect(t, app, "/", fiber.StatusOK)
			require.Equal(t, tc.first, deltas(), "first request")
			apptest.Expect(t, app, "/", tc.status)
			require.Equal(t, tc.second, deltas(), "second request")
		})
	}
}

// A hit is not given back once its counter must have expired: a credit then could only reach the next window's.
func Test_Limiter_AtomicFixedWindow_NoCreditAfterWindow(t *testing.T) {
	t.Parallel()
	clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
	storage := storagetest.NewCounters(clock.Now)
	app := fiber.New()
	app.Use(New(Config{
		Storage: storage, Max: 5, Expiration: 10 * time.Second, LimiterMiddleware: AtomicFixedWindow{},
		SkipSuccessfulRequests: true, clock: clock.Now,
	}))
	app.Get("/", func(c fiber.Ctx) error {
		clock.Add(11 * time.Second)
		return c.SendStatus(fiber.StatusOK)
	})
	apptest.Expect(t, app, "/", fiber.StatusOK)
	require.Len(t, storage.Calls(storagetest.OpIncrement), 1, "only the hit, no credit")
}

// lateCounters answers an increment 300ms after it measured the ttl, as a storage across a network does.
type lateCounters struct {
	*storagetest.Counters
	clock *clocktest.Clock
}

func (s lateCounters) IncrementWithContext(ctx context.Context, key string, delta int64, exp time.Duration) (int64, time.Duration, error) {
	count, ttl, err := s.Counters.IncrementWithContext(ctx, key, delta, exp)
	s.clock.Add(300 * time.Millisecond)
	return count, ttl, err
}

// The answer's latency does not stretch the window: a credit after the Storage's window ended reaches no counter.
func Test_Limiter_AtomicFixedWindow_NoCreditAfterLateAnswer(t *testing.T) {
	t.Parallel()
	clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
	storage := lateCounters{Counters: storagetest.NewCounters(clock.Now), clock: clock}
	app := fiber.New()
	app.Use(New(Config{
		Storage: storage, Max: 5, Expiration: time.Second, LimiterMiddleware: AtomicFixedWindow{},
		SkipSuccessfulRequests: true, clock: clock.Now,
	}))
	app.Get("/", func(c fiber.Ctx) error {
		clock.Add(800 * time.Millisecond) // past the Storage's window, not past answer time + ttl
		return c.SendStatus(fiber.StatusOK)
	})
	apptest.Expect(t, app, "/", fiber.StatusOK)
	require.Len(t, storage.Calls(storagetest.OpIncrement), 2, "the hit and its credit")
	require.False(t, storage.Holds(counterPrefix+"0.0.0.0"), "the credit found the counter expired")
}

// A Storage that keeps sub-second lifetimes, as Redis does, still gets a hit back in the last second of its window.
func Test_Limiter_AtomicFixedWindow_CreditInLastSecond(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		expiration, later time.Duration
	}{
		{expiration: 2 * time.Second, later: 1400 * time.Millisecond},
		{expiration: time.Second, later: 500 * time.Millisecond},
	} {
		t.Run(tc.expiration.String(), func(t *testing.T) {
			t.Parallel()
			clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
			storage := storagetest.NewCounters(clock.Now)
			app := fiber.New()
			app.Use(New(Config{
				Storage: storage, Max: 1, Expiration: tc.expiration, LimiterMiddleware: AtomicFixedWindow{},
				SkipSuccessfulRequests: true, clock: clock.Now,
			}))
			app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
			apptest.Expect(t, app, "/", fiber.StatusOK)
			clock.Add(tc.later)
			apptest.Expect(t, app, "/", fiber.StatusOK)
			require.Equal(t, []byte("0"), storage.Data[counterPrefix+"0.0.0.0"])
		})
	}
}

// belowZero answers every increment with count, a negative one, as a Storage that lets credits take a counter below 0
// would.
type belowZero struct {
	*storagetest.Counters
	count int64
}

func (s belowZero) IncrementWithContext(context.Context, string, int64, time.Duration) (int64, time.Duration, error) {
	return s.count, time.Minute, nil
}

// A negative limit refuses every request, whatever the Storage counts.
func Test_Limiter_AtomicFixedWindow_NegativeLimit(t *testing.T) {
	t.Parallel()
	storage := belowZero{Counters: storagetest.NewCounters(nil), count: -4}
	app := limiterTestApp(&Config{Storage: storage, MaxFunc: func(fiber.Ctx) int { return -1 }, LimiterMiddleware: AtomicFixedWindow{}})
	apptest.Expect(t, app, "/", fiber.StatusTooManyRequests)
}

// A count below 0 holds no hits: the request is admitted with the whole limit left, never more, and however far below
// 0 the Storage went, it does not wrap around into a refusal.
func Test_Limiter_AtomicFixedWindow_CountBelowZero(t *testing.T) {
	t.Parallel()
	for _, count := range []int64{-4, math.MinInt64} {
		t.Run(strconv.FormatInt(count, 10), func(t *testing.T) {
			t.Parallel()
			storage := belowZero{Counters: storagetest.NewCounters(nil), count: count}
			app := limiterTestApp(&Config{Storage: storage, Max: 3, LimiterMiddleware: AtomicFixedWindow{}})
			resp := apptest.Expect(t, app, "/", fiber.StatusOK)
			require.Equal(t, "3", resp.Header.Get(xRateLimitRemaining))
		})
	}
}

// gatedCredits holds every credit back while gate is set, until release is closed, as a slow network does.
type gatedCredits struct {
	*storagetest.Counters
	blocked chan struct{}
	release chan struct{}
	gate    atomic.Bool
}

func (s *gatedCredits) IncrementWithContext(ctx context.Context, key string, delta int64, exp time.Duration) (int64, time.Duration, error) {
	if delta < 0 && s.gate.Load() {
		s.blocked <- struct{}{}
		<-s.release
	}
	return s.Counters.IncrementWithContext(ctx, key, delta, exp)
}

// stalledCredits holds every credit until its context ends, as a connection pool that a flood exhausted does.
type stalledCredits struct{ *storagetest.Counters }

func (s stalledCredits) IncrementWithContext(ctx context.Context, key string, delta int64, exp time.Duration) (int64, time.Duration, error) {
	if delta < 0 {
		<-ctx.Done()
		return 0, 0, fmt.Errorf("credit stalled: %w", ctx.Err())
	}
	return s.Counters.IncrementWithContext(ctx, key, delta, exp)
}

// A credit that cannot reach the Storage before its counter must have expired is abandoned, not an error.
func Test_Limiter_AtomicFixedWindow_StalledCredit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		path  string
		count string // the counter afterwards
		code  int
	}{
		{name: "a skipped success", path: "/ok", code: fiber.StatusOK, count: "1"},
		{name: "a refusal", path: "/late", code: fiber.StatusTooManyRequests, count: "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
			storage := stalledCredits{storagetest.NewCounters(clock.Now)}
			app := fiber.New()
			app.Use(New(Config{
				Storage: storage, Max: 1, Expiration: 10 * time.Second, LimiterMiddleware: AtomicFixedWindow{},
				SkipSuccessfulRequests: true, SkipFailedRequests: true, clock: clock.Now,
			}))
			app.Get("/ok", func(c fiber.Ctx) error {
				clock.Add(9950 * time.Millisecond)
				return c.SendStatus(fiber.StatusOK)
			})
			app.Get("/late", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
			if tc.path == "/late" {
				_, _, err := storage.IncrementWithContext(context.Background(), counterPrefix+"0.0.0.0", 1, 10*time.Second)
				require.NoError(t, err)
				clock.Add(9950 * time.Millisecond)
			}
			apptest.Expect(t, app, tc.path, tc.code)
			require.Equal(t, []byte(tc.count), storage.Data[counterPrefix+"0.0.0.0"])
		})
	}
}

// creditIntoNextWindow holds a credit until just after another hit opened the next window, unless its deadline comes first.
type creditIntoNextWindow struct {
	*storagetest.Counters
	clock  *clocktest.Clock
	opens  time.Time
	window time.Duration
}

func (s creditIntoNextWindow) IncrementWithContext(ctx context.Context, key string, delta int64, exp time.Duration) (int64, time.Duration, error) {
	if delta < 0 {
		stall := s.opens.Add(time.Millisecond).Sub(s.clock.Now())
		s.clock.Add(stall)
		if _, _, err := s.Counters.IncrementWithContext(ctx, key, 1, s.window); err != nil {
			return 0, 0, err
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < stall {
			<-ctx.Done()
			return 0, 0, fmt.Errorf("credit stalled: %w", ctx.Err())
		}
	}
	return s.Counters.IncrementWithContext(ctx, key, delta, exp)
}

// A credit for a hit at the start of its window that is held up past the window's end takes no hit from the next one.
func Test_Limiter_AtomicFixedWindow_CreditHeldIntoNextWindow(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		path string
		code int
	}{
		{name: "a skipped success", path: "/ok", code: fiber.StatusOK},
		{name: "a refusal", path: "/refused", code: fiber.StatusTooManyRequests},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
			counters := storagetest.NewCounters(clock.Now)
			storage := creditIntoNextWindow{Counters: counters, clock: clock, opens: clock.Now().Add(time.Second), window: time.Second}
			app := fiber.New()
			app.Use(New(Config{
				Storage: storage, Max: 1, Expiration: time.Second, LimiterMiddleware: AtomicFixedWindow{},
				SkipSuccessfulRequests: true, SkipFailedRequests: true, clock: clock.Now,
			}))
			app.Get("/:path", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
			if tc.path == "/refused" {
				_, _, err := counters.IncrementWithContext(context.Background(), counterPrefix+"0.0.0.0", 1, time.Second)
				require.NoError(t, err)
			}
			// The credit waits out its 980ms deadline in real time, too close to app.Test's default of one second.
			resp := apptest.Do(t, app, tc.path, fiber.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
			require.Equal(t, tc.code, resp.StatusCode)
			require.Equal(t, []byte("1"), counters.Data[counterPrefix+"0.0.0.0"], "the next window keeps its hit")
		})
	}
}

// lateReply answers the refused increment only after another hit opened the next window.
type lateReply struct {
	*storagetest.Counters
	clock *clocktest.Clock
}

func (s lateReply) IncrementWithContext(ctx context.Context, key string, delta int64, exp time.Duration) (int64, time.Duration, error) {
	count, ttl, err := s.Counters.IncrementWithContext(ctx, key, delta, exp)
	if delta > 0 && count == 2 {
		s.clock.Add(1200 * time.Millisecond)
		if _, _, openErr := s.Counters.IncrementWithContext(ctx, key, 1, exp); openErr != nil {
			return 0, 0, openErr
		}
	}
	return count, ttl, err
}

// A refusal whose increment answered after its window ended is not given back: the credit could only reach the next window.
func Test_Limiter_AtomicFixedWindow_LateIncrementReply(t *testing.T) {
	t.Parallel()
	clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
	counters := storagetest.NewCounters(clock.Now)
	app := fiber.New()
	app.Use(New(Config{
		Storage: lateReply{Counters: counters, clock: clock}, Max: 1, Expiration: time.Second,
		LimiterMiddleware: AtomicFixedWindow{}, SkipFailedRequests: true, clock: clock.Now,
	}))
	app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
	_, _, err := counters.IncrementWithContext(context.Background(), counterPrefix+"0.0.0.0", 1, time.Second)
	require.NoError(t, err)
	apptest.Expect(t, app, "/", fiber.StatusTooManyRequests)
	require.Equal(t, []byte("1"), counters.Data[counterPrefix+"0.0.0.0"], "the next window keeps its hit")
	require.Len(t, counters.Calls(storagetest.OpIncrement), 3, "no credit was sent")
}

// A credit sent before its window ended that reaches the Storage after the next window opened takes no hit from it.
func Test_Limiter_AtomicFixedWindow_LateCredits(t *testing.T) {
	t.Parallel()
	key := counterPrefix + "0.0.0.0"
	t.Run("refusals at the end of a window", func(t *testing.T) {
		t.Parallel()
		const refusals = 5
		clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
		storage := &gatedCredits{Counters: storagetest.NewCounters(clock.Now), blocked: make(chan struct{}, refusals), release: make(chan struct{})}
		app := limiterTestApp(&Config{
			Storage: storage, Max: 1, Expiration: 10 * time.Second, LimiterMiddleware: AtomicFixedWindow{},
			SkipFailedRequests: true, clock: clock.Now,
		})
		apptest.Expect(t, app, "/", fiber.StatusOK)
		clock.Add(9900 * time.Millisecond)
		storage.gate.Store(true)
		var wg sync.WaitGroup
		for range refusals {
			wg.Go(func() { apptest.Expect(t, app, "/", fiber.StatusTooManyRequests) })
		}
		for range refusals {
			<-storage.blocked
		}
		clock.Add(200 * time.Millisecond)
		apptest.Expect(t, app, "/", fiber.StatusOK)
		close(storage.release)
		wg.Wait()
		require.Equal(t, []byte("1"), storage.Data[key])
		apptest.Expect(t, app, "/", fiber.StatusTooManyRequests)
	})
	t.Run("a long request from the start of its window", func(t *testing.T) {
		t.Parallel()
		clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
		storage := &gatedCredits{Counters: storagetest.NewCounters(clock.Now), blocked: make(chan struct{}, 1), release: make(chan struct{})}
		app := fiber.New()
		app.Use(New(Config{
			Storage: storage, Max: 1, Expiration: 10 * time.Second, LimiterMiddleware: AtomicFixedWindow{},
			SkipSuccessfulRequests: true, clock: clock.Now,
		}))
		app.Get("/slow", func(c fiber.Ctx) error {
			clock.Add(9900 * time.Millisecond)
			return c.SendStatus(fiber.StatusOK)
		})
		app.Get("/fail", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusInternalServerError) })
		storage.gate.Store(true)
		var wg sync.WaitGroup
		wg.Go(func() { apptest.Expect(t, app, "/slow", fiber.StatusOK) })
		<-storage.blocked
		storage.gate.Store(false)
		clock.Add(200 * time.Millisecond)
		apptest.Expect(t, app, "/fail", fiber.StatusInternalServerError) // opens the next window and counts
		close(storage.release)
		wg.Wait()
		require.Equal(t, []byte("1"), storage.Data[key])
	})
}

// As in FixedWindow, a refusal's hit stays counted while a custom LimitReached runs, so a concurrent
// request cannot take its slot; it is given back afterwards when a Skip option skips the status.
func Test_Limiter_AtomicFixedWindow_RefusalUncounted(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		count  string // the counter after the refusal
		status int
	}{
		{name: "a failed refusal stays uncounted", status: fiber.StatusTooManyRequests, count: "1"},
		{name: "a refusal answered below 400 counts", status: fiber.StatusOK, count: "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			storage := storagetest.NewCounters(nil)
			key := counterPrefix + "0.0.0.0"
			var during []byte
			app := limiterTestApp(&Config{
				Storage: storage, Max: 1, Expiration: time.Minute, LimiterMiddleware: AtomicFixedWindow{}, SkipFailedRequests: true,
				LimitReached: func(c fiber.Ctx) error {
					during, _ = storage.Get(key) //nolint:errcheck // a missing counter fails the assertion below
					return c.SendStatus(tc.status)
				},
			})
			apptest.Expect(t, app, "/", fiber.StatusOK)
			apptest.Expect(t, app, "/", tc.status)
			require.Equal(t, []byte("2"), during)
			require.Equal(t, []byte(tc.count), storage.Data[key])
		})
	}
}

// Remaining after a credit is what the window holds then, not what this request saw before other hits landed.
func Test_Limiter_AtomicFixedWindow_RemainingAfterCredit(t *testing.T) {
	t.Parallel()
	storage := storagetest.NewCounters(nil)
	app := fiber.New()
	app.Use(New(Config{
		Storage: storage, Max: 3, Expiration: time.Minute, LimiterMiddleware: AtomicFixedWindow{},
		SkipSuccessfulRequests: true,
	}))
	app.Get("/", func(c fiber.Ctx) error {
		_, _, err := storage.IncrementWithContext(c.Context(), counterPrefix+"0.0.0.0", 2, time.Minute)
		require.NoError(t, err)
		return c.SendStatus(fiber.StatusOK)
	})
	resp := apptest.Expect(t, app, "/", fiber.StatusOK)
	require.Equal(t, "1", resp.Header.Get(xRateLimitRemaining))
}

func Test_Limiter_AtomicFixedWindow_StorageErrors(t *testing.T) {
	t.Parallel()
	errBoom := errors.New("boom")
	for _, tc := range []struct {
		name     string
		want     string
		failOn   int64 // the delta whose increment fails
		passes   int   // how many increments of that delta succeed first
		redacted bool
		skip     bool
		refusal  bool // SkipFailedRequests gives a refusal back, after one request that passes
		custom   bool // a custom LimitReached answers the refusal 429, so it is given back after it runs
	}{
		{name: "counting fails, key redacted", failOn: 1, redacted: true, want: "limiter: failed to count key"},
		{name: "counting fails, key shown", failOn: 1, want: `limiter: failed to count key "` + counterPrefix + "0.0.0.0"},
		{name: "giving back fails", failOn: -1, skip: true, redacted: true, want: "limiter: failed to persist state"},
		{name: "giving a refusal back fails", failOn: -1, refusal: true, redacted: true, want: "limiter: failed to persist state"},
		{name: "giving a custom refusal back fails", failOn: -1, refusal: true, custom: true, redacted: true, want: "limiter: failed to persist state"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			storage := &failingDelta{Counters: storagetest.NewCounters(nil), delta: tc.failOn, passes: tc.passes, err: errBoom}
			var captured limiterTestCapture
			cfg := &Config{
				Storage: storage, Max: 1, LimiterMiddleware: AtomicFixedWindow{}, DisableValueRedaction: !tc.redacted,
				SkipSuccessfulRequests: tc.skip, SkipFailedRequests: tc.refusal,
			}
			if tc.custom {
				cfg.LimitReached = func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusTooManyRequests) }
			}
			app := limiterTestApp(cfg, captured.config())
			if tc.refusal {
				apptest.Expect(t, app, "/", fiber.StatusOK)
			}
			apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
			require.ErrorIs(t, captured.err, errBoom)
			require.ErrorContains(t, captured.err, tc.want)
			if tc.redacted {
				require.NotContains(t, captured.err.Error(), "0.0.0.0")
			}
		})
	}
}

// failingDelta fails the increments of one delta with err, after the first passes of them.
type failingDelta struct {
	*storagetest.Counters
	err    error
	delta  int64
	passes int
}

func (f *failingDelta) IncrementWithContext(ctx context.Context, key string, delta int64, exp time.Duration) (int64, time.Duration, error) {
	if delta == f.delta {
		if f.passes == 0 {
			return 0, 0, f.err
		}
		f.passes--
	}
	return f.Counters.IncrementWithContext(ctx, key, delta, exp)
}

// Without fiber.IncrementStorage, AtomicFixedWindow is FixedWindow: it reads and writes the entry.
func Test_Limiter_AtomicFixedWindow_Fallback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		storage *storagetest.Memory
		name    string
	}{
		{name: "built-in store"},
		{name: "storage without increments", storage: storagetest.New()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := &Config{Max: 1, Expiration: time.Minute, LimiterMiddleware: AtomicFixedWindow{}}
			if tc.storage != nil {
				cfg.Storage = tc.storage
			}
			app := limiterTestApp(cfg)
			apptest.Expect(t, app, "/", fiber.StatusOK)
			apptest.Expect(t, app, "/", fiber.StatusTooManyRequests)
			if tc.storage != nil {
				require.Equal(t, []string{storagePrefix + "0.0.0.0", storagePrefix + "0.0.0.0"}, tc.storage.CallKeys(storagetest.OpSet))
			}
		})
	}
}

// Counters live under their own prefix, bounded as FixedWindow bounds its keys, apart from the entries
// FixedWindow keeps in the same storage.
func Test_Limiter_AtomicFixedWindow_Keys(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("k", maxKeyLength+1)
	storage := storagetest.NewCounters(nil)
	require.NoError(t, storage.Set(storagePrefix+"client", []byte("entry"), 0))
	app := limiterTestApp(&Config{
		Storage: storage, LimiterMiddleware: AtomicFixedWindow{}, KeyGenerator: func(c fiber.Ctx) string { return c.Get("X-Client") },
	})
	apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Client", "client")), fiber.StatusOK)
	apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Client", long)), fiber.StatusOK)
	require.Equal(t, []string{counterPrefix + "client", counterPrefix + boundKey(long)}, storage.CallKeys(storagetest.OpIncrement))
	require.Equal(t, []byte("entry"), storage.Data[storagePrefix+"client"], "FixedWindow's entry is left alone")
}

// Next and a zero MaxFunc skip the limiter without touching the storage.
func Test_Limiter_AtomicFixedWindow_Skipped(t *testing.T) {
	t.Parallel()
	for _, cfg := range []Config{
		{Next: func(fiber.Ctx) bool { return true }},
		{MaxFunc: func(fiber.Ctx) int { return 0 }},
	} {
		storage := storagetest.NewCounters(nil)
		cfg.Storage, cfg.LimiterMiddleware = storage, AtomicFixedWindow{}
		apptest.Expect(t, limiterTestApp(&cfg), "/", fiber.StatusOK)
		require.Empty(t, storage.Calls(storagetest.OpIncrement))
	}
}

// The storage call carries the request's context.
func Test_Limiter_AtomicFixedWindow_RequestContext(t *testing.T) {
	t.Parallel()
	storage := storagetest.NewCounters(nil)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.SetContext(storagetest.Marked("request"))
		return c.Next()
	})
	app.Use(New(Config{Storage: storage, LimiterMiddleware: AtomicFixedWindow{}}))
	app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
	apptest.Expect(t, app, "/", fiber.StatusOK)
	require.Equal(t, "request", storage.Calls(storagetest.OpIncrement)[0].Marker)
}

// benchCounters counts one key without the call log of storagetest.Counters, so allocations are the limiter's own.
type benchCounters struct {
	*storagetest.Memory
	mu    sync.Mutex
	count int64
}

func (s *benchCounters) IncrementWithContext(_ context.Context, _ string, delta int64, _ time.Duration) (int64, time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.count += delta
	return s.count, time.Minute, nil
}

func Benchmark_Limiter_Atomic(b *testing.B) {
	storage := &benchCounters{Memory: storagetest.New()}
	h, fctx := limiterBenchHandler(&Config{Max: 100, Expiration: 60 * time.Second, Storage: storage, LimiterMiddleware: AtomicFixedWindow{}})

	for b.Loop() {
		h(fctx)
	}
}
