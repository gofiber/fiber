package limiter

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer/answertest"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/clocktest"
	"github.com/gofiber/fiber/v3/internal/redact"
	"github.com/gofiber/fiber/v3/internal/storage/memory"
	"github.com/gofiber/fiber/v3/internal/storagetest"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/gofiber/utils/v2"
)

const testLimiterClientKey = "client-key"

var windowStrategies = []struct {
	handler Handler
	name    string
}{
	{name: "fixed", handler: FixedWindow{}},
	{name: "sliding", handler: SlidingWindow{}},
}

// lifecycleStrategies are all three strategies, for the tests of what each decides alike: when a hit counts,
// is refused or given back, and what the client is told. A test sets each one up with limiterTestStrategy.
var lifecycleStrategies = []struct {
	handler Handler
	name    string
}{
	{name: "fixed", handler: FixedWindow{}},
	{name: "sliding", handler: SlidingWindow{}},
	{name: "atomic", handler: AtomicFixedWindow{}},
}

// limiterTestStrategy returns a copy of cfg limited by handler. AtomicFixedWindow is FixedWindow without a Storage
// that counts, so it gets a storagetest.Counters on cfg's clock in place of cfg's Storage, and the test fails if no
// hit was counted there.
func limiterTestStrategy(t *testing.T, handler Handler, cfg *Config) Config {
	t.Helper()

	limited := *cfg
	limited.LimiterMiddleware = handler
	if _, ok := handler.(AtomicFixedWindow); ok {
		counters := storagetest.NewCounters(cfg.clock)
		limited.Storage = counters
		t.Cleanup(func() {
			require.NotEmpty(t, counters.Calls(storagetest.OpIncrement), "AtomicFixedWindow counted no hit")
		})
	}
	return limited
}

// limiterTestThirdWait is the Retry-After of the last of three requests sent a second apart to a limiter of two
// requests in ten seconds, by strategy. The fixed windows end 8 seconds on. The sliding one counts its three hits
// into the window after it, where they weigh one request less than the limit once 3 of its 10 seconds are left.
var limiterTestThirdWait = map[string]string{"fixed": "8", "sliding": "15", "atomic": "8"}

// limiterTestMemoryStores are the limiter's own store and an explicit in-memory Storage.
var limiterTestMemoryStores = []struct {
	storage func() fiber.Storage
	name    string
}{
	{name: "default_store", storage: func() fiber.Storage { return nil }},
	{name: "custom_store", storage: func() fiber.Storage { return memory.New() }},
}

type typedNilLimiterError struct {
	message string
}

func (e *typedNilLimiterError) Error() string {
	return e.message
}

// countingFailStorage fails set operations, and optionally get operations,
// after a specified number of successful calls
type countingFailStorage struct {
	*storagetest.Memory
	setFailErr    error
	getFailErr    error
	setCount      int
	failAfterN    int
	getCount      int
	getFailAfterN int
}

func newCountingFailStorage(failAfterN int, err error) *countingFailStorage {
	return &countingFailStorage{Memory: storagetest.New(), failAfterN: failAfterN, setFailErr: err}
}

func (s *countingFailStorage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	s.getCount++
	if s.getFailErr != nil && s.getCount > s.getFailAfterN {
		return nil, s.getFailErr
	}
	return s.Memory.GetWithContext(ctx, key)
}

func (s *countingFailStorage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	s.setCount++
	if s.setCount > s.failAfterN {
		return s.setFailErr
	}
	return s.Memory.SetWithContext(ctx, key, val, exp)
}

// limiterTestRetryAfter returns how long resp, the answer to a refused request, tells its client to wait.
func limiterTestRetryAfter(t *testing.T, resp *http.Response) time.Duration {
	t.Helper()

	seconds, err := strconv.Atoi(resp.Header.Get(fiber.HeaderRetryAfter))
	require.NoError(t, err)
	return time.Duration(seconds) * time.Second
}

// sleepForRetryAfter waits as long as resp, the answer to a refused request, tells its client to.
func sleepForRetryAfter(t *testing.T, resp *http.Response) {
	t.Helper()

	// Window accounting reads the cached second clock, so wall time alone is not
	// enough: a late timestamp updater keeps the old window current.
	clocktest.SleepPast(t, limiterTestRetryAfter(t, resp))
}

// expiringStorage drops entries once their TTL has passed on the test clock.
type expiringStorage struct {
	*storagetest.Memory
	clock   *clocktest.Clock
	expires map[string]time.Time
}

func (s *expiringStorage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if exp, ok := s.expires[key]; ok && !s.clock.Now().Before(exp) {
		delete(s.Data, key)
		delete(s.expires, key)
	}
	return s.Memory.GetWithContext(ctx, key)
}

func (s *expiringStorage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	s.expires[key] = s.clock.Now().Add(exp)
	return s.Memory.SetWithContext(ctx, key, val, exp)
}

// limiterTestApp returns an app, configured by appCfg if given, that serves GET on every path with a 200
// behind the limiter New(cfg) builds.
func limiterTestApp(cfg *Config, appCfg ...fiber.Config) *fiber.App {
	app := fiber.New(appCfg...)
	app.Use(New(*cfg))
	app.Get("/*", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
	return app
}

// limiterTestCapture keeps the error an app's ErrorHandler is handed, for a test that looks at what
// the limiter returned.
type limiterTestCapture struct {
	err error
}

// config is an app config whose ErrorHandler answers 500 and keeps the error in c.
func (c *limiterTestCapture) config() fiber.Config {
	return fiber.Config{
		ErrorHandler: func(ctx fiber.Ctx, err error) error {
			c.err = err
			return ctx.Status(fiber.StatusInternalServerError).SendString("storage failure")
		},
	}
}

// limiterTestClockedApp is limiterTestApp on a clock the test moves by hand: it sets cfg.clock and
// returns the clock beside the app, so a window ends when the test says so rather than when the
// wall clock does.
func limiterTestClockedApp(cfg *Config) (*fiber.App, *clocktest.Clock) {
	clock := clocktest.NewClock(time.Now().Truncate(time.Second))
	cfg.clock = clock.Now
	return limiterTestApp(cfg), clock
}

// limiterTestRequestCtx returns a context that holds a GET /.
func limiterTestRequestCtx() *fasthttp.RequestCtx {
	fctx := &fasthttp.RequestCtx{}
	fctx.Request.Header.SetMethod(fiber.MethodGet)
	fctx.Request.SetRequestURI("/")
	return fctx
}

// limiterTestHandler returns the fasthttp handler of limiterTestApp(cfg) and a GET / context it has
// served once.
func limiterTestHandler(cfg *Config) (fasthttp.RequestHandler, *fasthttp.RequestCtx) {
	h := limiterTestApp(cfg).Handler()
	fctx := limiterTestRequestCtx()

	h(fctx)
	return h, fctx
}

// limiterTestExhaust sends the limit requests the limiter of app admits, each answered 200 with the limit
// and what is left of it in the rate limit headers, then requires the next request to be answered 429.
func limiterTestExhaust(t *testing.T, app *fiber.App, limit int) {
	t.Helper()

	for i := 1; i <= limit; i++ {
		resp := apptest.Expect(t, app, "/", fiber.StatusOK)
		require.Equal(t, strconv.Itoa(limit), resp.Header.Get(xRateLimitLimit), "request %d", i)
		require.Equal(t, strconv.Itoa(limit-i), resp.Header.Get(xRateLimitRemaining), "request %d", i)
	}

	apptest.Expect(t, app, "/", fiber.StatusTooManyRequests)
}

// limiterTestAsync sends req through app on a goroutine of its own, as a request that is still in
// flight while the test sends others. The returned function waits for the response and fails the
// test if the app returned an error.
func limiterTestAsync(t *testing.T, app *fiber.App, req *http.Request, cfg ...fiber.TestConfig) func() *http.Response {
	t.Helper()

	type result struct {
		resp *http.Response
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := app.Test(req, cfg...)
		done <- result{resp: resp, err: err}
	}()

	return func() *http.Response {
		t.Helper()

		res := <-done
		require.NoError(t, res.err)
		return res.resp
	}
}

func Test_Limiter_DefaultConfigNoPanic(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })

	require.NotPanics(t, func() { apptest.Expect(t, app, "/", fiber.StatusOK) })
}

func Test_getEffectiveStatusCode_TimedOut(t *testing.T) {
	t.Parallel()
	// A test of Abandon and ForceRelease: apptest.Ctx would release the context a second time.
	c := fiber.New().AcquireCtx(&fasthttp.RequestCtx{})
	t.Cleanup(c.ForceRelease)

	c.Response().SetStatusCode(fiber.StatusOK)
	c.RequestCtx().TimeoutErrorWithCode("upstream too slow", fiber.StatusGatewayTimeout)
	c.Abandon()

	require.Equal(t, fiber.StatusGatewayTimeout, getEffectiveStatusCode(c, nil))
	require.Equal(t, fiber.StatusGatewayTimeout, getEffectiveStatusCode(c, errors.New("generic")))
}

func Test_Limiter_TimedOutResponse(t *testing.T) {
	t.Parallel()
	for _, strategy := range lifecycleStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			t.Parallel()
			answertest.Run(t, &answertest.Case{New: func() fiber.Handler {
				return New(limiterTestStrategy(t, strategy.handler, &Config{Max: 10}))
			}})
		})
	}
}

// A request timeout.New gave up on is judged by the timeout response, not by the hijack its abandoned handler left
// on the context, which fasthttp never runs.
func Test_Limiter_TimedOutHijack(t *testing.T) {
	t.Parallel()
	for _, strategy := range lifecycleStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			t.Parallel()
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			app := fiber.New()
			app.Use(New(limiterTestStrategy(t, strategy.handler, &Config{
				Max: 1, Expiration: time.Minute, SkipFailedRequests: true,
			})))
			app.Get("/", timeout.New(func(c fiber.Ctx) error {
				c.RequestCtx().HijackSetNoResponse(true)
				c.Hijack(func(net.Conn) {})
				<-release
				return nil
			}, timeout.Config{Timeout: 10 * time.Millisecond}))

			for range 2 {
				fctx := limiterTestRequestCtx()
				app.Handler()(fctx)
				resp := fctx.LastTimeoutErrorResponse()
				require.NotNil(t, resp, "the timed-out request kept its hit")
				require.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode())
			}
		})
	}
}

func Test_Limiter_CustomLimitReachedStatus(t *testing.T) {
	t.Parallel()
	for _, strategy := range lifecycleStrategies {
		for _, tc := range []struct {
			handler fiber.Handler
			name    string
			want    int
		}{
			{name: "body only", want: fiber.StatusTooManyRequests, handler: func(c fiber.Ctx) error { return c.SendString("slow down") }},
			{name: "own status", want: fiber.StatusServiceUnavailable, handler: func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusServiceUnavailable) }},
		} {
			t.Run(strategy.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				app.Use(New(limiterTestStrategy(t, strategy.handler, &Config{Max: 1, LimitReached: tc.handler})))
				app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
				apptest.Expect(t, app, "/", fiber.StatusOK)
				apptest.Expect(t, app, "/", tc.want)
			})
		}
	}
}

// Test_getEffectiveStatusCode covers the status a request is counted with: the code of a *fiber.Error,
// else an error status the response already carries, else 500 for a plain error. A typed nil error is no
// error at all and must not panic.
func Test_getEffectiveStatusCode(t *testing.T) {
	t.Parallel()
	teapot := fiber.NewError(fiber.StatusTeapot, "teapot")
	generic := errors.New("generic")
	for _, tc := range []struct {
		err    error
		name   string
		status int // already set on the response
		want   int
	}{
		{name: "fiber error", status: fiber.StatusOK, err: teapot, want: fiber.StatusTeapot},
		{name: "plain error keeps an error status", status: fiber.StatusBadGateway, err: generic, want: fiber.StatusBadGateway},
		{name: "plain error after 200", status: fiber.StatusOK, err: generic, want: fiber.StatusInternalServerError},
		{name: "plain error after 302", status: fiber.StatusFound, err: generic, want: fiber.StatusInternalServerError},
		{name: "typed nil fiber error", status: fiber.StatusAccepted, err: (*fiber.Error)(nil), want: fiber.StatusAccepted},
		{name: "typed nil custom error", status: fiber.StatusAccepted, err: (*typedNilLimiterError)(nil), want: fiber.StatusAccepted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := apptest.Ctx(t, fiber.New())
			c.Response().SetStatusCode(tc.status)

			require.NotPanics(t, func() { require.Equal(t, tc.want, getEffectiveStatusCode(c, tc.err)) })
		})
	}
}

func Test_Limiter_StorageErrorMessages(t *testing.T) {
	t.Parallel()
	steps := []struct {
		op   string
		want []string
	}{
		{op: storagetest.OpGet, want: []string{"limiter: failed to get key"}},
		{op: storagetest.OpSet, want: []string{"limiter: failed to persist state", "limiter: failed to store key"}},
	}

	for _, strategy := range windowStrategies {
		for _, step := range steps {
			for _, disableRedaction := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/DisableValueRedaction=%t", strategy.name, step.op, disableRedaction), func(t *testing.T) {
					t.Parallel()
					storage := storagetest.New()
					storage.SetErr(step.op, storagePrefix+testLimiterClientKey, errors.New("boom"))

					var captured limiterTestCapture
					app := limiterTestApp(&Config{
						DisableValueRedaction: disableRedaction,
						LimiterMiddleware:     strategy.handler,
						Storage:               storage,
						Max:                   1,
						Expiration:            time.Second,
						KeyGenerator:          func(fiber.Ctx) string { return testLimiterClientKey },
					}, captured.config())

					apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
					require.Error(t, captured.err)
					for _, want := range step.want {
						require.ErrorContains(t, captured.err, want)
					}
					if disableRedaction {
						require.ErrorContains(t, captured.err, testLimiterClientKey)
						require.NotContains(t, captured.err.Error(), redact.Placeholder)
					} else {
						require.ErrorContains(t, captured.err, redact.Placeholder)
						require.NotContains(t, captured.err.Error(), testLimiterClientKey)
					}
				})
			}
		}
	}
}

// Counting a hit is the work of its request, which ends with the request's context. Giving it back is not: that goes on
// after a timeout in front of the limiter, with the values of the context.
func Test_Limiter_PropagatesRequestContextToStorage(t *testing.T) {
	t.Parallel()
	for _, strategy := range windowStrategies {
		for _, tc := range []struct {
			ctx    context.Context //nolint:containedctx // what the test sets
			name   string
			limit  int
			status int
		}{
			{name: "normal", ctx: storagetest.Marked("request"), limit: 1, status: fiber.StatusOK},
			{name: "canceled", ctx: storagetest.MarkedCanceled("request"), limit: 1, status: fiber.StatusOK},
			{name: "canceled refusal", ctx: storagetest.MarkedCanceled("request"), limit: -1, status: fiber.StatusTooManyRequests},
		} {
			t.Run(strategy.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				storage := storagetest.New()
				app := fiber.New()
				app.Use(func(c fiber.Ctx) error {
					c.SetContext(tc.ctx)
					return c.Next()
				})
				app.Use(New(Config{
					Storage:                storage,
					MaxFunc:                func(fiber.Ctx) int { return tc.limit },
					SkipSuccessfulRequests: true,
					LimitReached:           func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusTooManyRequests) },
					LimiterMiddleware:      strategy.handler,
				}))
				app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })

				apptest.Expect(t, app, "/", tc.status)

				for _, op := range []string{storagetest.OpGet, storagetest.OpSet} {
					calls := storage.Calls(op)
					require.Len(t, calls, 2)
					for i, call := range calls {
						require.Equal(t, "request", call.Marker)
						require.Equal(t, tc.ctx.Err() != nil && i == 0, call.Canceled, "%s %d", op, i)
					}
				}
			})
		}
	}
}

// limiterTestFailingFirst returns a constructor for a storage whose first op, storagetest.OpGet or
// storagetest.OpSet, on the client key fails.
func limiterTestFailingFirst(op string) func() fiber.Storage {
	return func() fiber.Storage {
		return storagetest.New().SetErr(op, storagePrefix+testLimiterClientKey, errors.New("boom"))
	}
}

// limiterTestFailingSecondGet is a storage whose second get fails, the re-read that follows the first.
func limiterTestFailingSecondGet() fiber.Storage {
	st := newCountingFailStorage(0, nil)
	st.getFailErr = errors.New("second get failed")
	st.getFailAfterN = 1
	return st
}

// limiterTestFailingThirdGet is a storage whose third get fails.
func limiterTestFailingThirdGet() fiber.Storage {
	st := newCountingFailStorage(math.MaxInt, nil) // every set stores
	st.getFailErr = errors.New("third get failed")
	st.getFailAfterN = 2
	return st
}

// limiterTestFailingSecondSet is a storage whose second set fails, the write that follows the first.
func limiterTestFailingSecondSet() fiber.Storage {
	return newCountingFailStorage(1, errors.New("second set failed"))
}

// panickingStorage panics where the Storage in it fails, as a driver with a bug does.
type panickingStorage struct{ fiber.Storage }

func (s panickingStorage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	val, err := s.Storage.GetWithContext(ctx, key)
	if err != nil {
		panic(err)
	}
	return val, nil
}

func (s panickingStorage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if err := s.Storage.SetWithContext(ctx, key, val, exp); err != nil {
		panic(err)
	}
	return nil
}

// Every storage error path must release the key's shard, also one that panics, or the next request
// for that key hangs.
func Test_Limiter_StorageErrorsReleaseShard(t *testing.T) {
	t.Parallel()
	const (
		getErr = "limiter: failed to get key"
		setErr = "limiter: failed to persist state"
	)

	tests := []struct {
		newStorage     func() fiber.Storage
		middleware     Handler
		name           string
		wantErr        string
		skipSuccessful bool
	}{
		{
			name: "sliding first get", middleware: SlidingWindow{}, wantErr: getErr,
			newStorage: limiterTestFailingFirst(storagetest.OpGet),
		},
		{
			name: "sliding first set", middleware: SlidingWindow{}, wantErr: setErr,
			newStorage: limiterTestFailingFirst(storagetest.OpSet),
		},
		{name: "sliding header get", middleware: SlidingWindow{}, newStorage: limiterTestFailingSecondGet, wantErr: getErr},
		{name: "sliding header set", middleware: SlidingWindow{}, newStorage: limiterTestFailingSecondSet, wantErr: setErr},
		{
			name: "fixed first get", middleware: FixedWindow{}, wantErr: getErr,
			newStorage: limiterTestFailingFirst(storagetest.OpGet),
		},
		{
			name: "fixed first set", middleware: FixedWindow{}, wantErr: setErr,
			newStorage: limiterTestFailingFirst(storagetest.OpSet),
		},
		{name: "fixed skip get", middleware: FixedWindow{}, newStorage: limiterTestFailingSecondGet, wantErr: getErr, skipSuccessful: true},
		{name: "fixed skip set", middleware: FixedWindow{}, newStorage: limiterTestFailingSecondSet, wantErr: setErr, skipSuccessful: true},
	}

	for _, tc := range tests {
		for _, panics := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/panics=%t", tc.name, panics), func(t *testing.T) {
				t.Parallel()
				storage := tc.newStorage()
				if panics {
					storage = panickingStorage{storage}
				}
				var captured limiterTestCapture
				app := fiber.New(captured.config())
				app.Use(recoverer.New(), New(Config{
					Storage:                storage,
					LimiterMiddleware:      tc.middleware,
					Max:                    10,
					Expiration:             time.Second,
					SkipSuccessfulRequests: tc.skipSuccessful,
					KeyGenerator:           func(fiber.Ctx) string { return testLimiterClientKey },
				}))
				app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

				apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
				if !panics {
					require.ErrorContains(t, captured.err, tc.wantErr)
				}

				// A shard left locked by the error path would hang this same-key request.
				apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
			})
		}
	}
}

type skipStep struct {
	path string
	want int
}

func Test_Limiter_Skip_Choices(t *testing.T) {
	t.Parallel()
	scenarios := []struct {
		name  string
		steps []skipStep
		after skipStep // asked after the window; no path means no wait
		cfg   Config
	}{
		{
			name:  "no_skip",
			cfg:   Config{Max: 2},
			steps: []skipStep{{"/fail", fiber.StatusBadRequest}, {"/success", fiber.StatusOK}, {"/success", fiber.StatusTooManyRequests}},
			after: skipStep{"/success", fiber.StatusOK},
		},
		{
			name:  "skip_failed",
			cfg:   Config{Max: 1, SkipFailedRequests: true},
			steps: []skipStep{{"/fail", fiber.StatusBadRequest}, {"/success", fiber.StatusOK}, {"/success", fiber.StatusTooManyRequests}},
			after: skipStep{"/success", fiber.StatusOK},
		},
		{
			name:  "skip_successful",
			cfg:   Config{Max: 1, SkipSuccessfulRequests: true},
			steps: []skipStep{{"/success", fiber.StatusOK}, {"/fail", fiber.StatusBadRequest}, {"/fail", fiber.StatusTooManyRequests}},
			after: skipStep{"/fail", fiber.StatusBadRequest},
		},
		{
			name:  "max_func_zero",
			cfg:   Config{MaxFunc: func(fiber.Ctx) int { return 0 }},
			steps: []skipStep{{"/fail", fiber.StatusBadRequest}, {"/success", fiber.StatusOK}, {"/success", fiber.StatusOK}},
		},
	}

	for _, scenario := range scenarios {
		for _, strategy := range windowStrategies {
			for _, store := range limiterTestMemoryStores {
				t.Run(scenario.name+"/"+strategy.name+"/"+store.name, func(t *testing.T) {
					t.Parallel()
					cfg := scenario.cfg
					cfg.Expiration = 2 * time.Second
					cfg.LimiterMiddleware = strategy.handler
					cfg.Storage = store.storage()

					app := fiber.New()
					app.Use(New(cfg))
					app.Get("/:status", func(c fiber.Ctx) error {
						if c.Params("status") == "fail" {
							return c.SendStatus(fiber.StatusBadRequest)
						}
						return c.SendStatus(fiber.StatusOK)
					})

					var resp *http.Response
					for _, step := range scenario.steps {
						resp = apptest.Expect(t, app, step.path, step.want)
					}

					if scenario.after.path == "" {
						return
					}

					// The last step was refused: the client waits as it was told, and no longer.
					sleepForRetryAfter(t, resp)

					apptest.Expect(t, app, scenario.after.path, scenario.after.want)
				})
			}
		}
	}
}

// A request that c.RestartRouting sends to the limiter again counts once, and another limiter counts it too. With another
// key or a lower limit it counts again, or a route that restarts to another one would lead past the limit of that one.
func Test_Limiter_RestartRouting(t *testing.T) {
	t.Parallel()
	byPath := func(c fiber.Ctx) string { return c.Path() }
	lowerForNew := func(c fiber.Ctx) int {
		if c.Path() == "/new" {
			return 4
		}
		return 100
	}
	for _, strategy := range lifecycleStrategies {
		for _, tc := range []struct {
			name   string
			cfg    Config
			passes int
		}{
			{name: "same key", cfg: Config{Max: 4}, passes: 4},
			{name: "other key", cfg: Config{Max: 4, KeyGenerator: byPath}, passes: 4},
			{name: "lower limit", cfg: Config{MaxFunc: lowerForNew}, passes: 2},
		} {
			t.Run(strategy.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				restart := func(path string) fiber.Handler {
					return func(c fiber.Ctx) error {
						if c.Path() == path {
							return fiber.ErrLoopDetected // it would restart for ever
						}
						c.Path(path)
						return c.RestartRouting()
					}
				}
				tc.cfg.LimitReached = restart("/busy")
				app := fiber.New()
				app.Use(New(Config{Max: 100}), New(limiterTestStrategy(t, strategy.handler, &tc.cfg)))
				app.Get("/", restart("/new"))
				app.Get("/new", func(c fiber.Ctx) error { return c.SendString("new") })
				app.Get("/busy", func(c fiber.Ctx) error { return c.SendString("busy") })

				for i := range tc.passes {
					resp := apptest.ExpectBody(t, app, "/", fiber.StatusOK, "new")
					require.Equal(t, strconv.Itoa(99-i), resp.Header.Get(xRateLimitRemaining))
				}
				apptest.ExpectBody(t, app, "/", fiber.StatusTooManyRequests, "busy")
				apptest.ExpectBody(t, app, "/new", fiber.StatusTooManyRequests, "busy")
			})
		}
	}
}

func Test_Limiter_Sliding_MaxFuncOverridesStaticMax(t *testing.T) {
	t.Parallel()
	app := limiterTestApp(&Config{
		Max:               5,
		MaxFunc:           func(fiber.Ctx) int { return 2 },
		Expiration:        2 * time.Second,
		LimiterMiddleware: SlidingWindow{},
	})

	limiterTestExhaust(t, app, 2)
}

func Test_Limiter_ExpirationFuncOverridesStaticExpiration(t *testing.T) {
	t.Parallel()
	for _, strategy := range windowStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			t.Parallel()
			app, clock := limiterTestClockedApp(&Config{
				Max:               2,
				Expiration:        10 * time.Second,
				ExpirationFunc:    func(_ fiber.Ctx) time.Duration { return 2 * time.Second },
				Storage:           storagetest.New(),
				LimiterMiddleware: strategy.handler,
			})

			for _, want := range []int{fiber.StatusOK, fiber.StatusOK, fiber.StatusTooManyRequests} {
				apptest.Expect(t, app, "/", want)
			}

			// Two 2s windows, far short of the 10s Expiration.
			clock.Add(5 * time.Second)

			apptest.Expect(t, app, "/", fiber.StatusOK)
		})
	}
}

// Test_Limiter_ExpirationFunc_NonPositiveUsesConfiguredExpiration covers an
// ExpirationFunc that returns zero or less: the window is the configured
// Expiration, not the package default of one minute. Only the existing tests
// for this fallback checked that the limiter still limits, so a configured
// ten-second window was a minute long for those requests, and Retry-After and
// X-RateLimit-Reset said so.
func Test_Limiter_ExpirationFunc_NonPositiveUsesConfiguredExpiration(t *testing.T) {
	t.Parallel()
	const expiration = 10 * time.Second

	strategies := []struct {
		handler Handler
		// storage returns the store the strategy is tested with: the fixed window
		// keeps its entry in storage, whose own expiry would otherwise run on
		// real time while the test moves a fake clock.
		storage func() fiber.Storage
		name    string
		// retryAfter is what the refused request is told to wait: the window, and for the sliding one the window
		// after it too, which counts both requests until it has ended.
		retryAfter time.Duration
	}{
		{
			name: "fixed", handler: FixedWindow{}, storage: func() fiber.Storage { return storagetest.New() },
			retryAfter: expiration,
		},
		{
			name: "sliding", handler: SlidingWindow{}, storage: func() fiber.Storage { return nil },
			retryAfter: 2 * expiration,
		},
	}

	for _, strategy := range strategies {
		for _, returned := range []time.Duration{0, -time.Second} {
			t.Run(strategy.name+"/"+returned.String(), func(t *testing.T) {
				t.Parallel()
				app, clock := limiterTestClockedApp(&Config{
					Max:               1,
					Expiration:        expiration,
					ExpirationFunc:    func(fiber.Ctx) time.Duration { return returned },
					LimiterMiddleware: strategy.handler,
					Storage:           strategy.storage(),
				})

				resp := apptest.Expect(t, app, "/", fiber.StatusOK)
				require.Equal(t, "10", resp.Header.Get(xRateLimitReset), "the window is the configured Expiration")

				resp = apptest.Expect(t, app, "/", fiber.StatusTooManyRequests)
				require.Equal(t, strategy.retryAfter, limiterTestRetryAfter(t, resp))

				// The client waits as it was told, and is admitted again.
				clock.Add(strategy.retryAfter)

				apptest.Expect(t, app, "/", fiber.StatusOK)
			})
		}
	}
}

// Test_Limiter_ExpirationFunc_PositiveStillWins checks the other side of the
// fallback: a positive value from ExpirationFunc keeps overriding Expiration.
func Test_Limiter_ExpirationFunc_PositiveStillWins(t *testing.T) {
	t.Parallel()
	for name, handler := range map[string]Handler{"fixed": FixedWindow{}, "sliding": SlidingWindow{}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, _ := limiterTestClockedApp(&Config{
				Max:               5,
				Expiration:        time.Minute,
				ExpirationFunc:    func(fiber.Ctx) time.Duration { return 3 * time.Second },
				LimiterMiddleware: handler,
			})

			resp := apptest.Do(t, app, "/")
			require.Equal(t, "3", resp.Header.Get(xRateLimitReset))
		})
	}
}

func Test_Limiter_SubSecondExpirationIsOneSecondWindow(t *testing.T) {
	t.Parallel()
	// A positive Expiration below one second is a one-second window.
	require.Equal(t, 500*time.Millisecond, configDefault(Config{Expiration: 500 * time.Millisecond}).Expiration)

	for _, tc := range []struct {
		handler    Handler
		storage    func() fiber.Storage
		name       string
		retryAfter time.Duration // what the refused request is told to wait to be admitted again
	}{
		// Past the one-second window the client is admitted again.
		{name: "fixed", handler: FixedWindow{}, storage: func() fiber.Storage { return storagetest.New() }, retryAfter: time.Second},
		// Two whole windows on, the previous window carries no weight.
		{name: "sliding", handler: SlidingWindow{}, storage: func() fiber.Storage { return nil }, retryAfter: 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, clock := limiterTestClockedApp(&Config{
				Max:               1,
				Expiration:        500 * time.Millisecond,
				LimiterMiddleware: tc.handler,
				Storage:           tc.storage(),
			})

			apptest.Expect(t, app, "/", fiber.StatusOK)

			resp := apptest.Expect(t, app, "/", fiber.StatusTooManyRequests)
			require.Equal(t, tc.retryAfter, limiterTestRetryAfter(t, resp))

			clock.Add(tc.retryAfter)

			apptest.Expect(t, app, "/", fiber.StatusOK)
		})
	}
}

// limiterTestConcurrentOK sends n concurrent requests and requires each to be
// answered 200 "Hello tester!".
func limiterTestConcurrentOK(t *testing.T, app *fiber.App, n int) {
	t.Helper()

	var wg sync.WaitGroup

	for range n {
		wg.Go(func() {
			resp := apptest.Do(t, app, "/")
			assert.Equal(t, fiber.StatusOK, resp.StatusCode)

			body := apptest.Body(t, resp)
			assert.Equal(t, "Hello tester!", body)
		})
	}

	wg.Wait()
}

// requireBurstLimited sends n concurrent requests, expects a 429, then a 200 after the window.
func requireBurstLimited(t *testing.T, app *fiber.App, n int) {
	t.Helper()

	limiterTestConcurrentOK(t, app, n)

	apptest.Expect(t, app, "/", fiber.StatusTooManyRequests)

	time.Sleep(3 * time.Second)

	apptest.Expect(t, app, "/", fiber.StatusOK)
}

// Test_Limiter_Concurrency sends a burst of concurrent requests that the limit admits: the request after
// the burst is limited until the window ends. A MaxFunc that returns 0 limits nothing.
func Test_Limiter_Concurrency(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		cfg     Config
		burst   int
		custom  bool // an explicit in-memory Storage instead of the limiter's own store
		limited bool // the request after the burst is limited
	}{
		{name: "default_store", cfg: Config{Max: 50}, burst: 50, limited: true},
		{name: "custom_store", cfg: Config{Max: 50}, custom: true, burst: 50, limited: true},
		{name: "max_func", cfg: Config{MaxFunc: func(fiber.Ctx) int { return 10 }}, custom: true, burst: 10, limited: true},
		{name: "max_func_zero", cfg: Config{MaxFunc: func(fiber.Ctx) int { return 0 }}, custom: true, burst: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := tc.cfg
			cfg.Expiration = 2 * time.Second
			if tc.custom {
				cfg.Storage = memory.New()
			}

			app := fiber.New()
			app.Use(New(cfg))
			app.Get("/", func(c fiber.Ctx) error { return c.SendString("Hello tester!") })

			if tc.limited {
				requireBurstLimited(t, app, tc.burst)
				return
			}
			limiterTestConcurrentOK(t, app, tc.burst)
			apptest.Expect(t, app, "/", fiber.StatusOK)
		})
	}
}

// stallingStorage parks Get for stallKey until release is closed.
type stallingStorage struct {
	fiber.Storage
	entered  chan struct{}
	release  chan struct{}
	stallKey string
	once     sync.Once
}

func (s *stallingStorage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if key == s.stallKey {
		s.once.Do(func() { close(s.entered) })
		<-s.release
	}
	return s.Storage.GetWithContext(ctx, key)
}

// A key stuck in a storage round-trip must not hold up requests for other keys, not even for those of its shard.
func Test_Limiter_Concurrency_UnrelatedKeys(t *testing.T) {
	t.Parallel()
	fast := "fast"
	for i := 0; shardIndex(storagePrefix+fast) != shardIndex(storagePrefix+"slow"); i++ {
		fast = "fast" + strconv.Itoa(i)
	}

	newReq := func(client string) *http.Request {
		req := httptest.NewRequest(fiber.MethodGet, "/", http.NoBody)
		req.Header.Set("X-Client", client)
		return req
	}

	for _, mw := range []Handler{FixedWindow{}, SlidingWindow{}} {
		st := &stallingStorage{Storage: memory.New(), stallKey: storagePrefix + "slow", entered: make(chan struct{}), release: make(chan struct{})}
		app := fiber.New()
		app.Use(New(Config{
			Storage:           st,
			LimiterMiddleware: mw,
			KeyGenerator:      func(c fiber.Ctx) string { return c.Get("X-Client") },
		}))
		app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

		done := make(chan error, 1)
		go func() {
			_, err := app.Test(newReq("slow"), fiber.TestConfig{}) // no timeout, it waits for release
			done <- err
		}()
		apptest.Recv(t, st.entered, time.Second, "%T: the slow request never reached the storage", mw)

		resp, err := app.Test(newReq(fast))
		close(st.release)
		require.NoError(t, err, "%T: a request for an unrelated key waited on the stalled one", mw)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		require.NoError(t, <-done)
	}
}

// The requests of one key take turns, and its lock goes with the last of them, so fresh keys do not pile up.
func Test_lockShard(t *testing.T) {
	t.Parallel()
	shard := lockShard{keys: make(map[string]*keyLock)}
	var hits [3]int
	var wg sync.WaitGroup
	for g := range 10 {
		wg.Go(func() {
			for i := range 300 {
				key := (g + i) % len(hits)
				lock := shard.lock(strconv.Itoa(key))
				held := hits[key]
				runtime.Gosched()
				hits[key] = held + 1
				lock.Unlock()
			}
		})
	}
	wg.Wait()

	require.Equal(t, [3]int{1000, 1000, 1000}, hits)
	require.Empty(t, shard.keys)
}

func Test_Limiter_Sliding_Window_RecalculatesAfterHandlerDelay(t *testing.T) {
	t.Parallel()
	clock := clocktest.NewClock(time.Now().Truncate(time.Second))
	app := fiber.New()

	app.Use(New(Config{Max: 2, Expiration: time.Second, LimiterMiddleware: SlidingWindow{}, clock: clock.Now}))

	app.Get("/", func(c fiber.Ctx) error {
		clock.Add(600 * time.Millisecond)
		return c.SendStatus(fiber.StatusOK)
	})
	// The hit /slow makes ages out while its handler runs, so its headers no longer count it.
	app.Get("/slow", func(c fiber.Ctx) error {
		clock.Add(2 * time.Second)
		return c.SendStatus(fiber.StatusOK)
	})

	for range 2 {
		apptest.Expect(t, app, "/", fiber.StatusOK)
	}

	clock.Add(2*time.Second + 100*time.Millisecond)

	resp := apptest.Expect(t, app, "/slow", fiber.StatusOK)
	require.Equal(t, "2", resp.Header.Get(xRateLimitLimit))
	require.Equal(t, "2", resp.Header.Get(xRateLimitRemaining))
	require.NotEmpty(t, resp.Header.Get(xRateLimitReset))
}

func Test_Limiter_Sliding_Window_ExpiresStalePrevHits(t *testing.T) {
	t.Parallel()
	app, clock := limiterTestClockedApp(&Config{Max: 1, Expiration: time.Second, LimiterMiddleware: SlidingWindow{}})

	apptest.Expect(t, app, "/", fiber.StatusOK)

	// Two full windows: the previous hits age out.
	clock.Add(2500 * time.Millisecond)

	resp := apptest.Expect(t, app, "/", fiber.StatusOK)
	require.Equal(t, "0", resp.Header.Get(xRateLimitRemaining))
}

// Test_Limiter_Sliding_RetryAfter pins the Retry-After of the sliding window as the wait after which the refused
// client is admitted again, provided it sends nothing in between: its request passes then, and would not a second
// sooner (RFC 9110 Section 10.2.3). The field used to be the time left in the window, at whose end the sliding window
// still counts that window in full, refused requests included unless SkipFailedRequests leaves them out. Each case
// also runs with SkipFailedRequests, under which the wait is read off the entry with the refused request taken out.
func Test_Limiter_Sliding_RetryAfter(t *testing.T) {
	t.Parallel()
	const window = 10 * time.Second
	type burst struct {
		wait int // seconds the clock moves ahead of the requests
		n    int // requests sent then
	}
	for _, tc := range []struct {
		name   string
		bursts []burst // the last request of the last burst is the refused one
		limit  int
		want   int  // the Retry-After of the refused request, in seconds
		skip   bool // SkipFailedRequests is set
	}{
		// The window after the open one counts it until it has ended itself.
		{name: "limit 1", limit: 1, bursts: []burst{{n: 2}}, want: 20},
		{name: "limit 1, late in the window", limit: 1, bursts: []burst{{n: 1}, {wait: 4, n: 1}}, want: 16},
		// Three hits weigh one request less than the limit once 3 of the next window's 10 seconds are left.
		{name: "limit 2", limit: 2, bursts: []burst{{n: 3}}, want: 17},
		{name: "limit 2, late in the window", limit: 2, bursts: []burst{{n: 2}, {wait: 7, n: 1}}, want: 10},
		{name: "limit 5", limit: 5, bursts: []burst{{n: 6}}, want: 14},
		{name: "limit 5, late in the window", limit: 5, bursts: []burst{{n: 1}, {wait: 9, n: 5}}, want: 5},
		// A refused request is a hit like any other, so each one moves the moment further off.
		{name: "limit 5, refused again and again", limit: 5, bursts: []burst{{n: 12}}, want: 17},
		// The limit was reached in the window before: the client passes when the open one starts with one hit, and
		// sooner where the window before has faded enough by then.
		{name: "limit 2, full window before", limit: 2, bursts: []burst{{n: 2}, {wait: 10, n: 1}}, want: 10},
		{name: "limit 5, full window before", limit: 5, bursts: []burst{{n: 5}, {wait: 10, n: 1}}, want: 4},
		// SkipFailedRequests leaves every refused request out: the wait is that of the hits that passed, so retries do
		// not move it, and it is shorter wherever a refused request weighed.
		{name: "limit 1, SkipFailedRequests", limit: 1, skip: true, bursts: []burst{{n: 2}}, want: 20},
		{name: "limit 1, late in the window, SkipFailedRequests", limit: 1, skip: true, bursts: []burst{{n: 1}, {wait: 4, n: 1}}, want: 16},
		{name: "limit 2, SkipFailedRequests", limit: 2, skip: true, bursts: []burst{{n: 3}}, want: 15},
		{name: "limit 2, late in the window, SkipFailedRequests", limit: 2, skip: true, bursts: []burst{{n: 2}, {wait: 7, n: 1}}, want: 8},
		{name: "limit 5, SkipFailedRequests", limit: 5, skip: true, bursts: []burst{{n: 6}}, want: 12},
		{name: "limit 5, late in the window, SkipFailedRequests", limit: 5, skip: true, bursts: []burst{{n: 1}, {wait: 9, n: 5}}, want: 3},
		{name: "limit 5, refused again and again, SkipFailedRequests", limit: 5, skip: true, bursts: []burst{{n: 12}}, want: 12},
		{name: "limit 2, full window before, SkipFailedRequests", limit: 2, skip: true, bursts: []burst{{n: 2}, {wait: 10, n: 1}}, want: 5},
		{name: "limit 5, full window before, SkipFailedRequests", limit: 5, skip: true, bursts: []burst{{n: 5}, {wait: 10, n: 1}}, want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// refuse replays the bursts on an app of its own and returns it as the refused request left it, with its
			// clock and the wait that request was told.
			refuse := func() (*fiber.App, *clocktest.Clock, time.Duration) {
				clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
				app := limiterTestApp(&Config{
					Max: tc.limit, Expiration: window, LimiterMiddleware: SlidingWindow{}, clock: clock.Now,
					SkipFailedRequests: tc.skip,
					Storage:            &expiringStorage{Memory: storagetest.New(), clock: clock, expires: map[string]time.Time{}},
				})
				var resp *http.Response
				for _, b := range tc.bursts {
					clock.Add(time.Duration(b.wait) * time.Second)
					for range b.n {
						resp = apptest.Do(t, app, "/")
					}
				}
				require.Equal(t, fiber.StatusTooManyRequests, resp.StatusCode)
				return app, clock, limiterTestRetryAfter(t, resp)
			}

			app, clock, retryAfter := refuse()
			clock.Add(retryAfter)
			apptest.Expect(t, app, "/", fiber.StatusOK)

			// A second sooner the client is still refused, so the wait is no longer than it has to be.
			app, clock, _ = refuse()
			clock.Add(retryAfter - time.Second)
			apptest.Expect(t, app, "/", fiber.StatusTooManyRequests)

			require.Equal(t, time.Duration(tc.want)*time.Second, retryAfter)
		})
	}
}

// A custom LimitReached is judged by the status it answers, so the sliding window cannot know
// before it runs whether the refusal hit will be given back. The Retry-After it is told must
// still be the wait of the state the refusal leaves: without the hit when a Skip option skips
// its status, as the built-in handler tells, and with it when the status counts. A header the
// handler set itself is left alone.
func Test_Limiter_Sliding_CustomRefusalRetryAfter(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		limitReached fiber.Handler
		name         string
		fillStatus   int
		status       int
		want         time.Duration
		skipFailed   bool
		preset       bool
	}{
		{
			name: "SkipFailedRequests, 429 skipped", skipFailed: true, fillStatus: fiber.StatusOK, status: fiber.StatusTooManyRequests, want: 17 * time.Second,
			limitReached: func(c fiber.Ctx) error { return c.Status(fiber.StatusTooManyRequests).SendString("refused") },
		},
		{
			name: "SkipFailedRequests, 200 counted", skipFailed: true, fillStatus: fiber.StatusOK, status: fiber.StatusOK, want: 17 * time.Second,
			limitReached: func(c fiber.Ctx) error { return c.Status(fiber.StatusOK).SendString("refused") },
		},
		{
			name: "SkipSuccessfulRequests, 200 skipped", fillStatus: fiber.StatusInternalServerError, status: fiber.StatusOK, want: 17 * time.Second,
			limitReached: func(c fiber.Ctx) error { return c.Status(fiber.StatusOK).SendString("refused") },
		},
		{
			name: "SkipSuccessfulRequests, 403 counted", fillStatus: fiber.StatusInternalServerError, status: fiber.StatusForbidden, want: 17 * time.Second,
			limitReached: func(c fiber.Ctx) error { return c.Status(fiber.StatusForbidden).SendString("refused") },
		},
		{
			name: "SkipFailedRequests, handler header kept", skipFailed: true, fillStatus: fiber.StatusOK, status: fiber.StatusTooManyRequests, want: 99 * time.Second,
			limitReached: func(c fiber.Ctx) error {
				c.Set(fiber.HeaderRetryAfter, "99")
				return c.Status(fiber.StatusTooManyRequests).SendString("refused")
			},
		},
		// A header the handler wrote itself is kept as written.
		{
			name: "SkipFailedRequests, handler header equal to told wait kept", skipFailed: true, fillStatus: fiber.StatusOK, status: fiber.StatusTooManyRequests, want: 17 * time.Second,
			limitReached: func(c fiber.Ctx) error {
				c.Set(fiber.HeaderRetryAfter, "17")
				return c.Status(fiber.StatusTooManyRequests).SendString("refused")
			},
		},
		{
			name: "SkipFailedRequests, handler header 017 kept", skipFailed: true, fillStatus: fiber.StatusOK, status: fiber.StatusTooManyRequests, want: 17 * time.Second,
			limitReached: func(c fiber.Ctx) error {
				c.Set(fiber.HeaderRetryAfter, "017")
				return c.Status(fiber.StatusTooManyRequests).SendString("refused")
			},
		},
		{
			name: "SkipFailedRequests, counted handler header 017 kept", skipFailed: true, fillStatus: fiber.StatusOK, status: fiber.StatusOK, want: 17 * time.Second,
			limitReached: func(c fiber.Ctx) error {
				c.Set(fiber.HeaderRetryAfter, "017")
				return c.Status(fiber.StatusOK).SendString("refused")
			},
		},
		// A header an earlier handler set is the limiter's to replace, not the
		// custom handler's write: reject replaces it with the counted wait.
		{
			name: "SkipFailedRequests, preset header replaced", skipFailed: true, preset: true, fillStatus: fiber.StatusOK, status: fiber.StatusTooManyRequests, want: 17 * time.Second,
			limitReached: func(c fiber.Ctx) error { return c.Status(fiber.StatusTooManyRequests).SendString("refused") },
		},
		// An empty header the handler set on purpose is its write too, kept as is.
		{
			name: "SkipFailedRequests, handler empty header kept", skipFailed: true, fillStatus: fiber.StatusOK, status: fiber.StatusTooManyRequests, want: 0,
			limitReached: func(c fiber.Ctx) error {
				c.Set(fiber.HeaderRetryAfter, "")
				return c.Status(fiber.StatusTooManyRequests).SendString("refused")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
			app := fiber.New()
			if tc.preset {
				app.Use(func(c fiber.Ctx) error {
					c.Set(fiber.HeaderRetryAfter, "42")
					return c.Next()
				})
			}
			app.Use(New(Config{
				Max: 2, Expiration: 10 * time.Second, LimiterMiddleware: SlidingWindow{}, clock: clock.Now,
				SkipFailedRequests: tc.skipFailed, SkipSuccessfulRequests: !tc.skipFailed,
				LimitReached: tc.limitReached,
			}))
			app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(tc.fillStatus) })
			apptest.Expect(t, app, "/", tc.fillStatus)
			apptest.Expect(t, app, "/", tc.fillStatus)
			resp := apptest.Expect(t, app, "/", tc.status)
			if tc.want == 0 {
				require.Equal(t, []string{""}, resp.Header.Values(fiber.HeaderRetryAfter))
			} else {
				require.Equal(t, tc.want, limiterTestRetryAfter(t, resp))
			}
		})
	}
}

// The custom LimitReached of a sliding-window refusal sees the Retry-After reject
// wrote, as in the fixed and atomic windows, even when a Skip option may give the
// hit back; the counted wait it saw is the header sent.
func Test_Limiter_Sliding_CustomRefusalSeesRetryAfter(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		want       string
		fill       int
		status     int
		skipFailed bool
	}{
		{"SkipFailedRequests/429", "17", fiber.StatusOK, fiber.StatusTooManyRequests, true},
		{"SkipSuccessfulRequests/200", "17", fiber.StatusInternalServerError, fiber.StatusOK, false},
		{"SkipSuccessfulRequests/403", "17", fiber.StatusInternalServerError, fiber.StatusForbidden, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
			app := fiber.New()
			app.Use(New(Config{
				Max: 2, Expiration: 10 * time.Second, LimiterMiddleware: SlidingWindow{}, clock: clock.Now,
				SkipFailedRequests: tc.skipFailed, SkipSuccessfulRequests: !tc.skipFailed,
				LimitReached: func(c fiber.Ctx) error {
					return c.Status(tc.status).SendString("retry in " + c.GetRespHeader(fiber.HeaderRetryAfter))
				},
			}))
			app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(tc.fill) })
			apptest.Expect(t, app, "/", tc.fill)
			apptest.Expect(t, app, "/", tc.fill)
			resp := apptest.Expect(t, app, "/", tc.status)
			// The handler is told the counted wait, and that header is sent
			// unchanged even when the hit is given back.
			require.Equal(t, "retry in 17", apptest.Body(t, resp))
			require.Equal(t, tc.want, resp.Header.Get(fiber.HeaderRetryAfter))
		})
	}
}

// A refusal timeout.New gave up on is answered by the timeout response, so the sliding
// window must not write to the abandoned handler's response.
func Test_Limiter_Sliding_CustomRefusalRetryAfter_TimedOut(t *testing.T) {
	t.Parallel()
	clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
	app := fiber.New()
	app.Use(New(Config{
		Max: 2, Expiration: 10 * time.Second, LimiterMiddleware: SlidingWindow{}, clock: clock.Now,
		SkipFailedRequests: true,
		LimitReached: func(c fiber.Ctx) error {
			c.RequestCtx().TimeoutErrorWithCode("upstream too slow", fiber.StatusServiceUnavailable)
			c.Abandon()
			return c.SendStatus(fiber.StatusTooManyRequests)
		},
	}))
	app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
	apptest.Expect(t, app, "/", fiber.StatusOK)
	apptest.Expect(t, app, "/", fiber.StatusOK)
	fctx := limiterTestRequestCtx()
	app.Handler()(fctx)
	require.NotNil(t, fctx.LastTimeoutErrorResponse())
	// The abandoned response carries the counted wait reject told the handler.
	require.Equal(t, "17", string(fctx.Response.Header.Peek(fiber.HeaderRetryAfter)))
}

// A failed request is credited back by time even when a request with another expiration rotated
// the key's entry while it ran, a setup ExpirationFunc allows.
func Test_Limiter_Sliding_SkipFailedRequests_MixedExpirationCredit(t *testing.T) {
	t.Parallel()
	clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
	app := fiber.New()
	app.Use(New(Config{
		Max: 2, LimiterMiddleware: SlidingWindow{}, clock: clock.Now, SkipFailedRequests: true,
		ExpirationFunc: func(c fiber.Ctx) time.Duration {
			if c.Path() == "/b" {
				return 20 * time.Second
			}
			return 10 * time.Second
		},
	}))
	app.Get("/a", func(c fiber.Ctx) error {
		clock.Add(12 * time.Second)
		apptest.Expect(t, app, "/b", fiber.StatusOK)
		return c.SendStatus(fiber.StatusInternalServerError)
	})
	app.Get("/b", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
	apptest.Expect(t, app, "/a", fiber.StatusInternalServerError)
	apptest.Expect(t, app, "/b", fiber.StatusOK)
}

// A refusal's give-back must not take the hit of a later window that shorter expirations rotated
// into its bucket while LimitReached ran: the key would run above Max.
func Test_Limiter_Sliding_RefusalGiveBackKeepsOtherWindow(t *testing.T) {
	t.Parallel()
	clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
	inLR, releaseLR := make(chan struct{}), make(chan struct{})
	app := fiber.New()
	app.Use(New(Config{
		Max: 2, LimiterMiddleware: SlidingWindow{}, clock: clock.Now, SkipSuccessfulRequests: true,
		ExpirationFunc: func(c fiber.Ctx) time.Duration {
			if c.Path() == "/long" {
				return 10 * time.Second
			}
			return time.Second
		},
		LimitReached: func(c fiber.Ctx) error {
			if c.Path() == "/long" {
				close(inLR)
				<-releaseLR
				return c.SendStatus(fiber.StatusTooManyRequests)
			}
			return c.SendStatus(fiber.StatusForbidden)
		},
	}))
	app.Get("/*", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusInternalServerError) })
	apptest.Expect(t, app, "/long", fiber.StatusInternalServerError)
	apptest.Expect(t, app, "/long", fiber.StatusInternalServerError)
	clock.Add(9 * time.Second)
	waitRefusal := limiterTestAsync(t, app, apptest.Req(fiber.MethodGet, "/long"))
	apptest.Recv(t, inLR, 5*time.Second, "the refused request never reached LimitReached")
	clock.Add(time.Second)
	apptest.Expect(t, app, "/short", fiber.StatusForbidden)
	clock.Add(time.Second)
	apptest.Expect(t, app, "/short", fiber.StatusInternalServerError)
	close(releaseLR)
	require.Equal(t, fiber.StatusTooManyRequests, waitRefusal().StatusCode)
	apptest.Expect(t, app, "/short", fiber.StatusForbidden)
}

// With a two-second long window, the refusal give-back must not take a counted
// hit from a later rotation of the same key.
func Test_Limiter_Sliding_RefusalGiveBackKeepsLaterRotation(t *testing.T) {
	t.Parallel()
	clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
	inLR, releaseLR := make(chan struct{}), make(chan struct{})
	app := fiber.New()
	app.Use(New(Config{
		Max: 2, LimiterMiddleware: SlidingWindow{}, clock: clock.Now, SkipSuccessfulRequests: true,
		ExpirationFunc: func(c fiber.Ctx) time.Duration {
			if c.Path() == "/long" {
				return 2 * time.Second
			}
			return time.Second
		},
		LimitReached: func(c fiber.Ctx) error {
			if c.Path() == "/long" {
				close(inLR)
				<-releaseLR
				return c.SendStatus(fiber.StatusTooManyRequests)
			}
			return c.SendStatus(fiber.StatusForbidden)
		},
	}))
	app.Get("/*", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusInternalServerError) })
	apptest.Expect(t, app, "/long", fiber.StatusInternalServerError)
	apptest.Expect(t, app, "/long", fiber.StatusInternalServerError)
	clock.Add(time.Second)
	waitRefusal := limiterTestAsync(t, app, apptest.Req(fiber.MethodGet, "/long"))
	apptest.Recv(t, inLR, 5*time.Second, "the refused request never reached LimitReached")
	clock.Add(time.Second)
	apptest.Expect(t, app, "/short", fiber.StatusForbidden)
	clock.Add(time.Second)
	apptest.Expect(t, app, "/short", fiber.StatusInternalServerError)
	close(releaseLR)
	require.Equal(t, fiber.StatusTooManyRequests, waitRefusal().StatusCode)
	apptest.Expect(t, app, "/short", fiber.StatusForbidden)
}

// A request that fails after its window has ended gives its hit back to the previous window. The clock is the
// test's: on the cached second clock the window ended only when a second happened to change mid-test, and a late
// timestamp updater could move it two seconds at once, past both windows. The storage is one that keeps its
// entries, since the built-in store drops them by that same cached clock.
func Test_Limiter_Sliding_Window_SkipFailedRequests_DecrementsPreviousWindow(t *testing.T) {
	t.Parallel()
	clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
	inFail, releaseFail := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseFail) })
	t.Cleanup(release) // a failed assertion must not leave the handler waiting
	app := fiber.New()
	app.Use(New(Config{
		Max: 2, Expiration: time.Second, SkipFailedRequests: true, LimiterMiddleware: SlidingWindow{}, clock: clock.Now,
		Storage: storagetest.New(),
	}))
	app.Get("/:mode", func(c fiber.Ctx) error {
		if c.Params("mode") == "fail" {
			close(inFail)
			<-releaseFail
			return c.SendStatus(fiber.StatusInternalServerError)
		}
		return c.SendStatus(fiber.StatusOK)
	})

	// No timeout: the request waits for release, however long the test takes to get there.
	waitForFail := limiterTestAsync(t, app, apptest.Req(fiber.MethodGet, "/fail"), fiber.TestConfig{})
	apptest.Recv(t, inFail, 5*time.Second, "the failing request never reached its handler")

	// The window of the failing request ends while it is in flight, so its hit is in the previous window now.
	clock.Add(time.Second)
	resp := apptest.Expect(t, app, "/ok", fiber.StatusOK)
	require.Equal(t, "0", resp.Header.Get(xRateLimitRemaining))
	release()

	resp = waitForFail()
	require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
	require.Equal(t, "2", resp.Header.Get(xRateLimitLimit))
	require.Equal(t, "1", resp.Header.Get(xRateLimitRemaining))
	assert.NotEmpty(t, resp.Header.Get(xRateLimitReset))

	// The hit of the request that succeeded is still in its window, the previous one once that has ended too.
	clock.Add(time.Second)
	resp = apptest.Expect(t, app, "/ok", fiber.StatusOK)
	require.Equal(t, "0", resp.Header.Get(xRateLimitRemaining))
}

// A refusal is a 429, so SkipFailedRequests does not count it, as express-rate-limit does; without the option it counts.
func Test_Limiter_SkipFailedRequests_RefusalsDoNotCount(t *testing.T) {
	t.Parallel()
	for _, strategy := range lifecycleStrategies {
		for _, skip := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/skip=%t", strategy.name, skip), func(t *testing.T) {
				t.Parallel()
				var maxRequests atomic.Int32
				maxRequests.Store(2)
				app := fiber.New()
				app.Use(New(limiterTestStrategy(t, strategy.handler, &Config{
					MaxFunc:            func(fiber.Ctx) int { return int(maxRequests.Load()) },
					Expiration:         time.Minute,
					SkipFailedRequests: skip,
				})))
				app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
				apptest.Expect(t, app, "/", fiber.StatusOK)
				apptest.Expect(t, app, "/", fiber.StatusOK)
				for range 5 {
					apptest.Expect(t, app, "/", fiber.StatusTooManyRequests)
				}
				// With a higher limit, only the counted hits decide: 2 with the option, 7 without.
				maxRequests.Store(4)
				want := fiber.StatusTooManyRequests
				if skip {
					want = fiber.StatusOK
				}
				apptest.Expect(t, app, "/", want)
			})
		}
	}
}

// Test_Limiter_SkipAfterEnd pins that the Skip options go by the response that c.End has sent, although the handler failed after it.
func Test_Limiter_SkipAfterEnd(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		cfg    Config
		second int
	}{
		"failed":     {cfg: Config{Max: 1, SkipFailedRequests: true}, second: fiber.StatusTooManyRequests},
		"successful": {cfg: Config{Max: 1, SkipSuccessfulRequests: true}, second: fiber.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New(tc.cfg))
			app.Get("/", func(c fiber.Ctx) error { return errors.Join(c.SendString("ok"), c.End(), errors.New("late")) })
			apptest.Expect(t, app, "/", fiber.StatusOK)
			apptest.Expect(t, app, "/", tc.second)
		})
	}
}

// A custom LimitReached can answer a refusal with a status SkipFailedRequests does not skip: that refusal counts.
// A plain error is judged as a 500, as for a handler, so it does not count.
func Test_Limiter_SkipFailedRequests_CustomRefusalStatus(t *testing.T) {
	t.Parallel()
	refusals := []struct {
		limitReached fiber.Handler
		name         string
		status       int
		counted      bool
	}{
		{name: "200", limitReached: func(c fiber.Ctx) error { return c.Status(fiber.StatusOK).SendString("refused") }, status: fiber.StatusOK, counted: true},
		{name: "503", limitReached: func(c fiber.Ctx) error { return c.Status(fiber.StatusServiceUnavailable).SendString("refused") }, status: fiber.StatusServiceUnavailable},
		{name: "200+error", limitReached: func(c fiber.Ctx) error { c.Status(fiber.StatusOK); return errors.New("refused") }, status: fiber.StatusInternalServerError},
	}
	for _, strategy := range lifecycleStrategies {
		for _, refusal := range refusals {
			t.Run(strategy.name+"/"+refusal.name, func(t *testing.T) {
				t.Parallel()
				var maxRequests atomic.Int32
				maxRequests.Store(2)
				app := fiber.New()
				app.Use(New(limiterTestStrategy(t, strategy.handler, &Config{
					MaxFunc:            func(fiber.Ctx) int { return int(maxRequests.Load()) },
					Expiration:         time.Minute,
					SkipFailedRequests: true,
					LimitReached:       refusal.limitReached,
				})))
				app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
				apptest.ExpectBody(t, app, "/", fiber.StatusOK, "ok")
				apptest.ExpectBody(t, app, "/", fiber.StatusOK, "ok")
				for range 5 {
					apptest.ExpectBody(t, app, "/", refusal.status, "refused")
				}
				// With a higher limit, counted refusals (7 hits) still refuse; uncounted ones (2 hits) let it pass.
				maxRequests.Store(4)
				if refusal.counted {
					apptest.ExpectBody(t, app, "/", refusal.status, "refused")
				} else {
					apptest.ExpectBody(t, app, "/", fiber.StatusOK, "ok")
				}
			})
		}
	}
}

// A refusal is a 429 the limiter itself sends, so SkipSuccessfulRequests does not count it either:
// a client refused while its successful requests were still running is not locked for the window.
func Test_Limiter_SkipSuccessfulRequests_RefusalsDoNotCount(t *testing.T) {
	t.Parallel()
	for _, strategy := range lifecycleStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			t.Parallel()
			var maxRequests atomic.Int32
			maxRequests.Store(2)
			app := fiber.New()
			app.Use(New(limiterTestStrategy(t, strategy.handler, &Config{
				MaxFunc:                func(fiber.Ctx) int { return int(maxRequests.Load()) },
				Expiration:             time.Minute,
				SkipSuccessfulRequests: true,
			})))
			// Failed requests count under SkipSuccessfulRequests and fill the limit.
			app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusInternalServerError) })
			apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
			apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
			for range 5 {
				apptest.Expect(t, app, "/", fiber.StatusTooManyRequests)
			}
			// With a higher limit, only the 2 counted failures decide, so this passes.
			maxRequests.Store(4)
			apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
		})
	}
}

// A custom LimitReached can answer a refusal with another status: under SkipSuccessfulRequests a
// success and a 429 do not count, another failure does. A plain error is judged as a 500, so it counts.
func Test_Limiter_SkipSuccessfulRequests_CustomRefusalStatus(t *testing.T) {
	t.Parallel()
	refusals := []struct {
		limitReached fiber.Handler
		name         string
		status       int
		counted      bool
	}{
		{name: "200", limitReached: func(c fiber.Ctx) error { return c.Status(fiber.StatusOK).SendString("refused") }, status: fiber.StatusOK},
		{name: "429", limitReached: func(c fiber.Ctx) error { return c.Status(fiber.StatusTooManyRequests).SendString("refused") }, status: fiber.StatusTooManyRequests},
		{name: "403", limitReached: func(c fiber.Ctx) error { return c.Status(fiber.StatusForbidden).SendString("refused") }, status: fiber.StatusForbidden, counted: true},
		{name: "200+error", limitReached: func(c fiber.Ctx) error { c.Status(fiber.StatusOK); return errors.New("refused") }, status: fiber.StatusInternalServerError, counted: true},
	}
	for _, strategy := range lifecycleStrategies {
		for _, refusal := range refusals {
			t.Run(strategy.name+"/"+refusal.name, func(t *testing.T) {
				t.Parallel()
				var maxRequests atomic.Int32
				maxRequests.Store(2)
				app := fiber.New()
				app.Use(New(limiterTestStrategy(t, strategy.handler, &Config{
					MaxFunc:                func(fiber.Ctx) int { return int(maxRequests.Load()) },
					Expiration:             time.Minute,
					SkipSuccessfulRequests: true,
					LimitReached:           refusal.limitReached,
				})))
				app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusInternalServerError) })
				apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
				apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
				for range 5 {
					apptest.ExpectBody(t, app, "/", refusal.status, "refused")
				}
				// With a higher limit, counted refusals (7 hits) still refuse; uncounted ones (2 hits) let it pass.
				maxRequests.Store(4)
				if refusal.counted {
					apptest.ExpectBody(t, app, "/", refusal.status, "refused")
				} else {
					apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
				}
			})
		}
	}
}

// An app may replace ConfigDefault.LimitReached: the limiter compares with its built-in handler, not with that default.
//
// Intentionally not parallel: it changes ConfigDefault, which every other test reads.
// conventions:ignore parallel: installs ConfigDefault.LimitReached, package-level state other tests read
func Test_Limiter_SkipFailedRequests_ReplacedDefaultLimitReached(t *testing.T) {
	saved := ConfigDefault.LimitReached
	t.Cleanup(func() { ConfigDefault.LimitReached = saved })
	ConfigDefault.LimitReached = func(c fiber.Ctx) error { return c.Status(fiber.StatusOK).SendString("refused") }
	require.False(t, configDefault(Config{LimitReached: saved}).customLimitReached)

	var maxRequests atomic.Int32
	maxRequests.Store(2)
	app := fiber.New()
	app.Use(New(Config{MaxFunc: func(fiber.Ctx) int { return int(maxRequests.Load()) }, SkipFailedRequests: true}))
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
	apptest.ExpectBody(t, app, "/", fiber.StatusOK, "ok")
	apptest.ExpectBody(t, app, "/", fiber.StatusOK, "ok")
	for range 5 {
		apptest.ExpectBody(t, app, "/", fiber.StatusOK, "refused")
	}
	// The replaced default answers 200, so its refusals counted (7 hits) and a limit of 4 still refuses.
	maxRequests.Store(4)
	apptest.ExpectBody(t, app, "/", fiber.StatusOK, "refused")
}

// A refusal a custom LimitReached sends no response to is neither a success nor a failure: it counts.
func Test_Limiter_SkipFailedRequests_UnsentRefusalCounts(t *testing.T) {
	t.Parallel()
	for _, strategy := range lifecycleStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			t.Parallel()
			var maxRequests atomic.Int32
			maxRequests.Store(1)
			app := fiber.New()
			app.Use(New(limiterTestStrategy(t, strategy.handler, &Config{
				MaxFunc:            func(fiber.Ctx) int { return int(maxRequests.Load()) },
				Expiration:         time.Minute,
				SkipFailedRequests: true,
				LimitReached:       func(c fiber.Ctx) error { return c.Drop() },
			})))
			app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
			apptest.ExpectBody(t, app, "/", fiber.StatusOK, "ok")
			_, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", http.NoBody))
			require.Error(t, err)
			// The dropped refusal counted (2 hits), so a limit of 2 still refuses, and drops.
			maxRequests.Store(2)
			_, err = app.Test(httptest.NewRequest(fiber.MethodGet, "/", http.NoBody))
			require.Error(t, err)
		})
	}
}

// Giving a custom refusal back re-reads and rewrites the entry: an error there reaches the app and releases the shard.
func Test_Limiter_SkipFailedRequests_CustomRefusalStorageErrors(t *testing.T) {
	t.Parallel()
	for _, strategy := range windowStrategies {
		for _, tc := range []struct {
			newStorage func() fiber.Storage
			name       string
			wantErr    string
		}{
			// Request 1 reads and writes once; request 2 reads and writes once before its give-back.
			{name: "get", newStorage: limiterTestFailingThirdGet, wantErr: "limiter: failed to get key"},
			{name: "set", newStorage: func() fiber.Storage { return newCountingFailStorage(2, errors.New("third set failed")) }, wantErr: "limiter: failed to persist state"},
		} {
			t.Run(strategy.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				var captured limiterTestCapture
				app := limiterTestApp(&Config{
					Storage:            tc.newStorage(),
					LimiterMiddleware:  strategy.handler,
					Max:                1,
					Expiration:         time.Minute,
					SkipFailedRequests: true,
					DisableHeaders:     true,
					KeyGenerator:       func(fiber.Ctx) string { return testLimiterClientKey },
					LimitReached:       func(c fiber.Ctx) error { return c.Status(fiber.StatusTooManyRequests).SendString("refused") },
				}, captured.config())
				apptest.Expect(t, app, "/", fiber.StatusOK)
				apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
				require.ErrorContains(t, captured.err, tc.wantErr)

				// A shard left locked by the error path would hang this same-key request.
				apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
			})
		}
	}
}

// A custom refusal answered with a counted status keeps its hit in the window it was refused in,
// even when that window ends during LimitReached.
func Test_Limiter_SkipFailedRequests_CustomRefusalAcrossWindows(t *testing.T) {
	t.Parallel()
	// Fixed: a request opens the next window while LimitReached runs. The hit of the ended window is dropped,
	// not added to the new one, so the new window holds 1 hit and a limit of 2 lets the next request pass.
	t.Run("fixed", func(t *testing.T) {
		t.Parallel()
		clock := clocktest.NewClock(time.Now().Truncate(time.Second))
		var maxRequests atomic.Int32
		maxRequests.Store(1)
		var app *fiber.App
		var rolled atomic.Bool
		app = fiber.New()
		app.Use(New(Config{
			MaxFunc:            func(fiber.Ctx) int { return int(maxRequests.Load()) },
			Expiration:         10 * time.Second,
			SkipFailedRequests: true,
			LimiterMiddleware:  FixedWindow{},
			clock:              clock.Now,
			LimitReached: func(c fiber.Ctx) error {
				if rolled.CompareAndSwap(false, true) {
					clock.Add(10 * time.Second)
					apptest.ExpectBody(t, app, "/", fiber.StatusOK, "ok")
				}
				return c.Status(fiber.StatusOK).SendString("refused")
			},
		}))
		app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
		apptest.ExpectBody(t, app, "/", fiber.StatusOK, "ok")
		apptest.ExpectBody(t, app, "/", fiber.StatusOK, "refused")
		maxRequests.Store(2)
		apptest.ExpectBody(t, app, "/", fiber.StatusOK, "ok")
	})
	// Sliding: the window ends while LimitReached runs. The hit joins the previous window, which weighs half
	// halfway through the next one: 2 hits there count as 1, so a limit of 2 lets the next request pass.
	t.Run("sliding", func(t *testing.T) {
		t.Parallel()
		clock := clocktest.NewClock(time.Now().Truncate(time.Second))
		var maxRequests atomic.Int32
		maxRequests.Store(1)
		app := fiber.New()
		app.Use(New(Config{
			MaxFunc:            func(fiber.Ctx) int { return int(maxRequests.Load()) },
			Expiration:         10 * time.Second,
			SkipFailedRequests: true,
			LimiterMiddleware:  SlidingWindow{},
			clock:              clock.Now,
			LimitReached: func(c fiber.Ctx) error {
				clock.Add(15 * time.Second)
				return c.Status(fiber.StatusOK).SendString("refused")
			},
		}))
		app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
		apptest.ExpectBody(t, app, "/", fiber.StatusOK, "ok")
		apptest.ExpectBody(t, app, "/", fiber.StatusOK, "refused")
		maxRequests.Store(2)
		apptest.ExpectBody(t, app, "/", fiber.StatusOK, "ok")
	})
}

// A custom LimitReached answering a counted status must not give up the refusal's slot while it
// runs: a concurrent request admitted in between would end the window above Max.
func Test_Limiter_SkipSuccessfulRequests_CustomRefusalKeepsSlot(t *testing.T) {
	t.Parallel()
	for _, strategy := range lifecycleStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			t.Parallel()
			inLR, releaseLR := make(chan struct{}), make(chan struct{})
			slowIn, releaseSlow := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			app := fiber.New()
			app.Use(New(limiterTestStrategy(t, strategy.handler, &Config{
				Max: 1, Expiration: time.Minute, SkipSuccessfulRequests: true,
				LimitReached: func(fiber.Ctx) error {
					if calls.Add(1) == 1 {
						close(inLR)
						<-releaseLR
					}
					return fiber.ErrForbidden
				},
			})))
			app.Get("/slow", func(c fiber.Ctx) error {
				close(slowIn)
				<-releaseSlow
				return c.SendString("ok")
			})
			app.Get("/bad", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusBadRequest) })
			waitA := limiterTestAsync(t, app, apptest.Req(fiber.MethodGet, "/slow"))
			apptest.Recv(t, slowIn, 5*time.Second, "the slow request never started")
			waitB := limiterTestAsync(t, app, apptest.Req(fiber.MethodGet, "/x"))
			apptest.Recv(t, inLR, 5*time.Second, "the refused request never reached LimitReached")
			close(releaseSlow)
			require.Equal(t, fiber.StatusOK, waitA().StatusCode)
			apptest.Expect(t, app, "/bad", fiber.StatusForbidden)
			close(releaseLR)
			require.Equal(t, fiber.StatusForbidden, waitB().StatusCode)
		})
	}
}

// A plain error from a custom LimitReached is a 500 for the client, not the
// provisional 429, so under SkipSuccessfulRequests it counts.
func Test_Limiter_SkipSuccessfulRequests_PlainErrorRefusalCounts(t *testing.T) {
	t.Parallel()
	for _, strategy := range lifecycleStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			t.Parallel()
			var maxRequests atomic.Int32
			maxRequests.Store(2)
			app := fiber.New()
			app.Use(New(limiterTestStrategy(t, strategy.handler, &Config{
				MaxFunc:                func(fiber.Ctx) int { return int(maxRequests.Load()) },
				Expiration:             time.Minute,
				SkipSuccessfulRequests: true,
				LimitReached:           func(fiber.Ctx) error { return errors.New("refused") },
			})))
			app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusInternalServerError) })
			apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
			apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
			for range 5 {
				apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
			}
			maxRequests.Store(4)
			// Counted refusals (7 hits) still refuse at a limit of 4.
			apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
		})
	}
}

// SkipFailedRequests side of the slot fix: a custom 200 refusal keeps its
// slot while LimitReached runs, so a concurrent request is refused too.
func Test_Limiter_SkipFailedRequests_CustomRefusalKeepsSlot(t *testing.T) {
	t.Parallel()
	for _, strategy := range lifecycleStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			t.Parallel()
			inLR, releaseLR := make(chan struct{}), make(chan struct{})
			slowIn, releaseSlow := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			app := fiber.New()
			app.Use(New(limiterTestStrategy(t, strategy.handler, &Config{
				Max: 1, Expiration: time.Minute, SkipFailedRequests: true,
				LimitReached: func(c fiber.Ctx) error {
					if calls.Add(1) == 1 {
						close(inLR)
						<-releaseLR
					}
					return c.Status(fiber.StatusOK).SendString("refused")
				},
			})))
			app.Get("/slow", func(c fiber.Ctx) error {
				close(slowIn)
				<-releaseSlow
				return c.SendStatus(fiber.StatusInternalServerError)
			})
			app.Get("/x", func(c fiber.Ctx) error { return c.SendString("ok") })
			waitA := limiterTestAsync(t, app, apptest.Req(fiber.MethodGet, "/slow"))
			apptest.Recv(t, slowIn, 5*time.Second, "the slow request never started")
			waitB := limiterTestAsync(t, app, apptest.Req(fiber.MethodGet, "/x"))
			apptest.Recv(t, inLR, 5*time.Second, "the refused request never reached LimitReached")
			close(releaseSlow)
			require.Equal(t, fiber.StatusInternalServerError, waitA().StatusCode)
			apptest.ExpectBody(t, app, "/x", fiber.StatusOK, "refused")
			close(releaseLR)
			require.Equal(t, fiber.StatusOK, waitB().StatusCode)
		})
	}
}

// The sliding window weighs the previous window: with SkipFailedRequests, refusals there must not lock the next one.
func Test_Limiter_Sliding_Window_SkipFailedRequests_RefusalsDoNotLockNextWindow(t *testing.T) {
	t.Parallel()
	clock := clocktest.NewClock(time.Now().Truncate(time.Second))
	app := fiber.New()
	app.Use(New(Config{
		Max:                2,
		Expiration:         10 * time.Second,
		SkipFailedRequests: true,
		LimiterMiddleware:  SlidingWindow{},
		clock:              clock.Now,
	}))
	app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
	apptest.Expect(t, app, "/", fiber.StatusOK)
	apptest.Expect(t, app, "/", fiber.StatusOK)
	for range 10 {
		apptest.Expect(t, app, "/", fiber.StatusTooManyRequests)
	}
	// Halfway through the next window, half of the previous window's 2 hits count, so one request fits.
	clock.Add(15 * time.Second)
	apptest.Expect(t, app, "/", fiber.StatusOK)
}

func Test_Limiter_Fixed_Window_SkipSuccessfulRequests_DoesNotCreditNextWindow(t *testing.T) {
	t.Parallel()
	clock := clocktest.NewClock(time.Now().Truncate(time.Second))
	app := fiber.New()

	app.Use(New(Config{
		Max:                    2,
		Expiration:             time.Second,
		SkipSuccessfulRequests: true,
		LimiterMiddleware:      FixedWindow{},
		clock:                  clock.Now,
		Storage:                storagetest.New(),
	}))

	started := make(chan struct{})
	release := make(chan struct{})
	app.Get("/:mode", func(c fiber.Ctx) error {
		switch c.Params("mode") {
		case "slow":
			// Hold the successful request open until the window has rolled over.
			close(started)
			<-release
			return c.SendStatus(fiber.StatusOK)
		case "fail":
			// A failed request is not skipped, so it seeds the new window.
			return c.SendStatus(fiber.StatusInternalServerError)
		default:
			return c.SendStatus(fiber.StatusOK)
		}
	})

	// The slow successful request increments currHits in the first window and
	// only finishes after the window has rolled over. With SkipSuccessfulRequests
	// it credits its hit back; the credit must not be applied to the new window,
	// otherwise its currHits underflows and the next window grants extra requests.
	waitForSlow := limiterTestAsync(t, app, apptest.Req(fiber.MethodGet, "/slow"), fiber.TestConfig{Timeout: 5 * time.Second})

	// Roll the window over only once the slow request holds a hit in the old one,
	// then seed the new window with one counted hit before releasing it.
	<-started
	clock.Add(1500 * time.Millisecond)
	apptest.Expect(t, app, "/fail", fiber.StatusInternalServerError)
	close(release)

	resp := waitForSlow()
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "2", resp.Header.Get(xRateLimitLimit))
	// The credit is skipped after the rollover, so remaining reflects the new
	// window's single counted hit (2 - 1). Before the fix the slow request
	// wrongly decremented the new window's currHits and this read "2".
	require.Equal(t, "1", resp.Header.Get(xRateLimitRemaining))
	assert.NotEmpty(t, resp.Header.Get(xRateLimitReset))
}

// limiterBenchHandler returns the handler of an app that answers GET / with "Hello, World!" behind the
// limiter New(cfg) builds, and a context holding that request.
func limiterBenchHandler(cfg *Config) (fasthttp.RequestHandler, *fasthttp.RequestCtx) {
	app := fiber.New()
	app.Use(New(*cfg))
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("Hello, World!") })
	return app.Handler(), limiterTestRequestCtx()
}

func Benchmark_Limiter_Custom_Store(b *testing.B) {
	h, fctx := limiterBenchHandler(&Config{Max: 100, Expiration: 60 * time.Second, Storage: memory.New()})

	for b.Loop() {
		h(fctx)
	}
}

// A Config given straight to a strategy, or none, gets the defaults New would give it.
func Test_Limiter_RawConfigUsesDefaults(t *testing.T) {
	t.Parallel()
	tests := []struct {
		cfg   *Config
		name  string
		limit int
	}{
		{name: "nil", cfg: nil, limit: defaultLimiterMax},
		{name: "ConfigDefault", cfg: &ConfigDefault, limit: defaultLimiterMax},
		{name: "zero value", cfg: &Config{}, limit: defaultLimiterMax},
		{name: "only Max", cfg: &Config{Max: 2}, limit: 2},
		{name: "MaxFunc wins over Max", cfg: &Config{Max: 9, MaxFunc: func(fiber.Ctx) int { return 3 }}, limit: 3},
		{name: "only ExpirationFunc", cfg: &Config{ExpirationFunc: func(fiber.Ctx) time.Duration { return time.Hour }}, limit: defaultLimiterMax},
	}

	for _, strategy := range windowStrategies {
		for _, tc := range tests {
			t.Run(strategy.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				app.Use(strategy.handler.New(tc.cfg))
				app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

				limiterTestExhaust(t, app, tc.limit)
			})
		}
	}
}

// A strategy given no Config uses the exported ConfigDefault as the application left it.
//
// Intentionally not parallel: it replaces ConfigDefault, and Go pauses parallel
// tests while a sequential one runs.
// conventions:ignore parallel: legacy, sequential before the rule; make it parallel and delete this line
func Test_Limiter_NilConfigKeepsCustomizedDefault(t *testing.T) {
	prev := ConfigDefault
	t.Cleanup(func() { ConfigDefault = prev })
	ConfigDefault.DisableHeaders = true

	for _, strategy := range windowStrategies {
		app := fiber.New()
		app.Use(strategy.handler.New(nil))
		app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

		resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", http.NoBody))
		require.NoError(t, err, strategy.name)
		require.Equal(t, fiber.StatusOK, resp.StatusCode, strategy.name)
		require.Empty(t, resp.Header.Get(xRateLimitLimit), strategy.name)
	}
}

// A strategy leaves the Config it is given alone: ConfigDefault is shared.
func Test_Limiter_RawConfigIsNotModified(t *testing.T) {
	t.Parallel()
	for _, strategy := range windowStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			t.Parallel()
			for _, cfg := range []*Config{{Max: 2}, &ConfigDefault} {
				before := *cfg
				strategy.handler.New(cfg)

				require.Nil(t, cfg.MaxFunc)
				require.Nil(t, cfg.ExpirationFunc)
				require.Equal(t, before.Max, cfg.Max)
				require.Equal(t, before.Expiration, cfg.Expiration)
				require.Equal(t, before.KeyGenerator == nil, cfg.KeyGenerator == nil)
				require.Equal(t, before.LimitReached == nil, cfg.LimitReached == nil)
			}
		})
	}
}

// Remaining is never negative: the refusals do not count under SkipSuccessfulRequests, and the
// slow request gives its hit back when it succeeds, so the whole limit is left.
func Test_Limiter_RemainingHeaderIsNeverNegative(t *testing.T) {
	t.Parallel()
	for _, strategy := range lifecycleStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			t.Parallel()
			clock := clocktest.NewClock(time.Now().Truncate(time.Second))
			app := fiber.New()

			app.Use(New(limiterTestStrategy(t, strategy.handler, &Config{
				Max:                    1,
				Expiration:             time.Minute,
				SkipSuccessfulRequests: true,
				clock:                  clock.Now,
				Storage:                storagetest.New(),
			})))

			started := make(chan struct{})
			release := make(chan struct{})
			app.Get("/:mode", func(c fiber.Ctx) error {
				if c.Params("mode") == "slow" {
					close(started)
					<-release
				}
				return c.SendStatus(fiber.StatusOK)
			})

			waitForSlow := limiterTestAsync(t, app, apptest.Req(fiber.MethodGet, "/slow"), fiber.TestConfig{Timeout: 5 * time.Second})

			<-started
			for range 2 {
				apptest.Expect(t, app, "/fast", fiber.StatusTooManyRequests)
			}
			close(release)

			resp := waitForSlow()
			require.Equal(t, fiber.StatusOK, resp.StatusCode)
			require.Equal(t, "1", resp.Header.Get(xRateLimitLimit))
			require.Equal(t, "1", resp.Header.Get(xRateLimitRemaining))
		})
	}
}

// Skip* counts an error as the 500 it is answered with, a *fiber.Error whatever status the response still carries, and
// so a panic, which the recover middleware in front answers.
func Test_Limiter_ErrorCountsAsFailed(t *testing.T) {
	t.Parallel()
	plain, typed := errors.New("boom"), fiber.NewErrorf(fiber.StatusInternalServerError, "Error")
	skipFailed, skipSuccessful := Config{SkipFailedRequests: true}, Config{SkipSuccessfulRequests: true}
	tests := []struct {
		err    error
		name   string
		want   []int // statuses of the requests, Max being 1
		cfg    Config
		panics bool
	}{
		{name: "plain_skip_failed", err: plain, cfg: skipFailed, want: []int{500, 500, 500}},
		{name: "plain_skip_successful", err: plain, cfg: skipSuccessful, want: []int{500, 429, 429}},
		{name: "fiber_error_skip_successful", err: typed, cfg: skipSuccessful, want: []int{500, 429}},
		{name: "panic_skip_failed", err: plain, panics: true, cfg: skipFailed, want: []int{500, 500, 500}},
		{name: "panic_skip_successful", err: plain, panics: true, cfg: skipSuccessful, want: []int{500, 429, 429}},
	}

	for _, strategy := range lifecycleStrategies {
		for _, tc := range tests {
			t.Run(strategy.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				cfg := tc.cfg
				cfg.Max = 1
				cfg.Expiration = time.Minute
				cfg.DisableHeaders = true

				app := fiber.New()
				app.Use(recoverer.New(), New(limiterTestStrategy(t, strategy.handler, &cfg)))
				app.Get("/", func(fiber.Ctx) error {
					if tc.panics {
						panic(tc.err)
					}
					return tc.err
				})

				got := make([]int, 0, len(tc.want))
				for range tc.want {
					resp := apptest.Do(t, app, "/")
					got = append(got, resp.StatusCode)
				}
				require.Equal(t, tc.want, got)
			})
		}
	}
}

func Test_Limiter_ConfigDefaultCopyKeepsMax(t *testing.T) {
	t.Parallel()
	cfg := ConfigDefault
	cfg.Max = 2

	limiterTestExhaust(t, limiterTestApp(&cfg), 2)
}

func Test_Limiter_Next_BeforeMaxFunc(t *testing.T) {
	t.Parallel()
	for _, strategy := range lifecycleStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			t.Parallel()
			var maxFuncCalls atomic.Int32
			app := fiber.New()
			app.Use(New(limiterTestStrategy(t, strategy.handler, &Config{
				Next: func(c fiber.Ctx) bool { return c.Path() == "/skipped" },
				MaxFunc: func(fiber.Ctx) int {
					maxFuncCalls.Add(1)
					return 5
				},
			})))
			app.Get("/*", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

			for range 3 {
				apptest.Expect(t, app, "/skipped", fiber.StatusOK)
			}
			require.Zero(t, maxFuncCalls.Load(), "MaxFunc ran for requests that Next skips")

			apptest.Expect(t, app, "/limited", fiber.StatusOK)
			require.EqualValues(t, 1, maxFuncCalls.Load())
		})
	}
}

func Test_Limiter_NegativeMaxFuncRejectsEveryRequest(t *testing.T) {
	t.Parallel()
	for _, strategy := range lifecycleStrategies {
		for _, limit := range []int{-1, math.MinInt} {
			t.Run(fmt.Sprintf("%s/%d", strategy.name, limit), func(t *testing.T) {
				t.Parallel()
				cfg := limiterTestStrategy(t, strategy.handler, &Config{MaxFunc: func(fiber.Ctx) int { return limit }})

				apptest.Expect(t, limiterTestApp(&cfg), "/", fiber.StatusTooManyRequests)
			})
		}
	}
}

// limiterTestExpiration is an ExpirationFunc that gives a request for path the window d and every other
// request the window others.
func limiterTestExpiration(path string, d, others time.Duration) func(fiber.Ctx) time.Duration {
	return func(c fiber.Ctx) time.Duration {
		if c.Path() == path {
			return d
		}
		return others
	}
}

// Requests sharing a key share the window of the one that opened it (the docs' /login example).
func Test_Limiter_ExpirationFunc_SharedKeyKeepsOpeningWindow(t *testing.T) {
	t.Parallel()
	for _, strategy := range windowStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			t.Parallel()
			app, clock := limiterTestClockedApp(&Config{
				Max:               1000,
				Expiration:        30 * time.Second,
				ExpirationFunc:    limiterTestExpiration("/login", 60*time.Second, 30*time.Second),
				LimiterMiddleware: strategy.handler,
				Storage:           storagetest.New(),
			})

			reset := func(path string) string {
				resp := apptest.Expect(t, app, path, fiber.StatusOK)
				return resp.Header.Get(xRateLimitReset)
			}

			require.Equal(t, "30", reset("/"))

			// /login joins the open window.
			clock.Add(time.Second)
			require.Equal(t, "29", reset("/login"))

			if strategy.name != "fixed" {
				return
			}

			// The next window follows its first request.
			clock.Add(30 * time.Second)
			require.Equal(t, "60", reset("/login"))
		})
	}
}

// A shorter window joining an open one must not shorten the entry's life.
func Test_Limiter_Fixed_ShorterWindowDoesNotShortenTheEntry(t *testing.T) {
	t.Parallel()
	type step struct {
		path string
		at   time.Duration
		want int
	}
	tests := []struct {
		name        string
		steps       []step
		cfg         Config
		shortStatus int // what "/" answers
	}{
		{
			name:        "counted",
			shortStatus: fiber.StatusOK,
			steps: []step{
				{"/login", 0, fiber.StatusOK},
				{"/", time.Second, fiber.StatusOK},
				{"/login", 35 * time.Second, fiber.StatusTooManyRequests},
			},
		},
		{
			name:        "credited_back",
			cfg:         Config{SkipFailedRequests: true},
			shortStatus: fiber.StatusInternalServerError,
			steps: []step{
				{"/login", 0, fiber.StatusOK},
				{"/", time.Second, fiber.StatusInternalServerError},
				{"/login", 35 * time.Second, fiber.StatusOK},
				{"/login", 36 * time.Second, fiber.StatusTooManyRequests},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			start := time.Now().Truncate(time.Second)
			clock := clocktest.NewClock(start)
			cfg := tc.cfg
			cfg.Max = 2
			cfg.ExpirationFunc = limiterTestExpiration("/login", time.Minute, 30*time.Second)
			cfg.LimiterMiddleware = FixedWindow{}
			cfg.clock = clock.Now
			cfg.Storage = &expiringStorage{Memory: storagetest.New(), clock: clock, expires: map[string]time.Time{}}

			app := fiber.New()
			app.Use(New(cfg))
			app.Get("/login", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
			app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(tc.shortStatus) })

			for _, s := range tc.steps {
				clock.Add(start.Add(s.at).Sub(clock.Now()))
				resp := apptest.Do(t, app, s.path)
				require.Equal(t, s.want, resp.StatusCode, "%s at +%s", s.path, s.at)
			}
		})
	}
}

// A shorter window joining a longer open one must not inflate the previous weight.
func Test_Limiter_Sliding_MixedWindowsDoNotInflateThePreviousWindow(t *testing.T) {
	t.Parallel()
	app, clock := limiterTestClockedApp(&Config{
		Max:               5,
		Expiration:        10 * time.Second,
		ExpirationFunc:    limiterTestExpiration("/short", 2*time.Second, 10*time.Second),
		LimiterMiddleware: SlidingWindow{},
		Storage:           storagetest.New(),
	})

	apptest.Do(t, app, "/")
	clock.Add(10 * time.Second) // the first window becomes the previous one

	resp := apptest.Do(t, app, "/")
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "3", resp.Header.Get(xRateLimitRemaining))

	// 9 of 10s are left: the previous hit weighs ceil(0.9) = 1, the rate is 1 + 2, leaving 2 of 5.
	clock.Add(time.Second)
	resp = apptest.Do(t, app, "/short")
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "2", resp.Header.Get(xRateLimitRemaining))
}

// The previous window weighs ceil(hits * left / window): 60 hits weigh 31 with 31 of 60 seconds left, not 32.
func Test_Limiter_Sliding_PreviousWindowWeighsWholeHits(t *testing.T) {
	t.Parallel()
	app, clock := limiterTestClockedApp(&Config{Max: 60, Expiration: time.Minute, LimiterMiddleware: SlidingWindow{}})

	for range 60 {
		require.Equal(t, fiber.StatusOK, apptest.Do(t, app, "/").StatusCode)
	}
	clock.Add(time.Minute + 29*time.Second) // 31 seconds of the next window are left

	// The rate is 31 + 1, leaving 28 of 60, all of which pass.
	resp := apptest.Do(t, app, "/")
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "28", resp.Header.Get(xRateLimitRemaining))
	for range 28 {
		require.Equal(t, fiber.StatusOK, apptest.Do(t, app, "/").StatusCode)
	}
	require.Equal(t, fiber.StatusTooManyRequests, apptest.Do(t, app, "/").StatusCode)
}

// limiterStores are the built-in store, which copies keys, and a Storage that keeps the string it is given.
var limiterStores = []struct {
	storage func() fiber.Storage
	name    string
}{
	{name: "builtin", storage: func() fiber.Storage { return nil }},
	{name: "keeps_key", storage: func() fiber.Storage { return storagetest.New() }},
}

// keyOverwritingApp serves a handler that overwrites the memory behind the key (c.Get does not copy).
func keyOverwritingApp(cfg *Config) *fiber.App {
	cfg.Expiration = time.Minute
	cfg.KeyGenerator = func(c fiber.Ctx) string { return c.Get("X-Client") }

	app := fiber.New()
	app.Use(New(*cfg))
	app.Get("/", func(c fiber.Ctx) error {
		// Same length, so fasthttp overwrites the key's bytes in place.
		c.Request().Header.Set("X-Client", "BBBB")
		return c.SendStatus(fiber.StatusOK)
	})
	return app
}

// sendAsClient sends a request under the key keyOverwritingApp's handler overwrites.
func sendAsClient(t *testing.T, app *fiber.App) *http.Response {
	t.Helper()

	return apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Client", "AAAA")))
}

// A handler overwriting the memory behind the key must not misdirect the credit.
func Test_Limiter_KeyOverwrittenByHandler(t *testing.T) {
	t.Parallel()
	for _, strategy := range windowStrategies {
		for _, store := range limiterStores {
			t.Run(strategy.name+"/"+store.name, func(t *testing.T) {
				t.Parallel()
				app := keyOverwritingApp(&Config{
					Max:                    1,
					SkipSuccessfulRequests: true,
					LimiterMiddleware:      strategy.handler,
					Storage:                store.storage(),
				})
				for i := range 3 {
					require.Equal(t, fiber.StatusOK, sendAsClient(t, app).StatusCode, "request %d", i+1)
				}
			})
		}
	}
}

// A Storage that keeps the key it is given must not be handed memory the request owns, even when
// nothing reads the entry again: the next request rewrites that memory and the client finds nothing.
func Test_Limiter_KeyOverwrittenByHandler_NothingRereads(t *testing.T) {
	t.Parallel()
	for _, strategy := range windowStrategies {
		for _, store := range limiterStores {
			t.Run(strategy.name+"/"+store.name, func(t *testing.T) {
				t.Parallel()
				// The key aliases request memory, as c.Get does; the handler rewrites it, as the next request would.
				first, second := []byte("AAAA"), []byte("AAAA")
				current := first
				app := fiber.New()
				app.Use(New(Config{
					Max:               1,
					Expiration:        time.Minute,
					DisableHeaders:    true,
					KeyGenerator:      func(fiber.Ctx) string { return utils.UnsafeString(current) },
					LimiterMiddleware: strategy.handler,
					Storage:           store.storage(),
				}))
				app.Get("/", func(c fiber.Ctx) error {
					copy(current, "BBBB")
					return c.SendStatus(fiber.StatusOK)
				})

				status := func() int {
					resp := apptest.Do(t, app, "/")
					require.NoError(t, resp.Body.Close())
					return resp.StatusCode
				}
				require.Equal(t, fiber.StatusOK, status(), "first request")
				current = second
				require.Equal(t, fiber.StatusTooManyRequests, status(), "the same client, again")
			})
		}
	}
}

// A handler overwriting the key must not misdirect the sliding window's header refresh.
func Test_Limiter_KeyOverwrittenByHandler_Headers(t *testing.T) {
	t.Parallel()
	for _, store := range limiterStores {
		t.Run(store.name, func(t *testing.T) {
			t.Parallel()
			app := keyOverwritingApp(&Config{Max: 5, LimiterMiddleware: SlidingWindow{}, Storage: store.storage()})
			for i, remaining := range []string{"4", "3", "2"} {
				resp := sendAsClient(t, app)
				require.Equal(t, fiber.StatusOK, resp.StatusCode, "request %d", i+1)
				require.Equal(t, remaining, resp.Header.Get(xRateLimitRemaining), "request %d", i+1)
			}
		})
	}
}

// rejectingHandler returns a handler and context for a limiter whose Max requests are used up.
func rejectingHandler(tb testing.TB, cfg *Config, expiration time.Duration) (fasthttp.RequestHandler, *fasthttp.RequestCtx) {
	tb.Helper()

	cfg.Max = 1
	cfg.Expiration = expiration
	cfg.KeyGenerator = func(fiber.Ctx) string { return testLimiterClientKey }

	return limiterTestHandler(cfg)
}

// limiterTestFewestAllocs is the fewest allocations of many single runs of h on fctx, not an
// average: under -race sync.Pool drops a quarter of what it is handed at random, so an average
// varies from one run to the next.
//
// It calls testing.AllocsPerRun, so its callers must not be parallel.
func limiterTestFewestAllocs(h fasthttp.RequestHandler, fctx *fasthttp.RequestCtx) float64 {
	return apptest.FewestAllocs(200, 1, func() { h(fctx) })
}

// A rejected request never reaches the handler, so it skips the key copy made for the read after it.
//
// Intentionally not parallel: testing.AllocsPerRun panics when called from a parallel test.
// conventions:ignore parallel: legacy, sequential before the rule; make it parallel and delete this line
func Test_Limiter_RejectDoesNotCopyKey(t *testing.T) {
	rejectAllocs := func(t *testing.T, cfg Config) float64 {
		t.Helper()

		// A Retry-After under 100 formats without allocating.
		h, fctx := rejectingHandler(t, &cfg, time.Minute)
		h(fctx)
		require.Equal(t, fiber.StatusTooManyRequests, fctx.Response.StatusCode())

		return limiterTestFewestAllocs(h, fctx)
	}

	for _, strategy := range windowStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			bare := rejectAllocs(t, Config{LimiterMiddleware: strategy.handler, DisableHeaders: true})
			// SkipSuccessfulRequests refunds every hit here, so nothing would be rejected.
			rereading := rejectAllocs(t, Config{LimiterMiddleware: strategy.handler, DisableHeaders: true, SkipFailedRequests: true})
			require.InDelta(t, bare, rereading, 0, "the Skip options must not add to a rejected request")

			// Sliding also re-reads the entry for the headers.
			if strategy.name == "sliding" {
				headers := rejectAllocs(t, Config{LimiterMiddleware: strategy.handler})
				require.InDelta(t, bare, headers, 0, "the header refresh must not add to a rejected request")
			}
		})
	}
}

// Retry-After is written without a string per value, so a reset of 100 seconds or more costs a
// rejected request no more than one under 100, which utils.FormatUint serves from a table.
//
// Intentionally not parallel: testing.AllocsPerRun panics when called from a parallel test.
// conventions:ignore parallel: limiterTestFewestAllocs calls testing.AllocsPerRun through apptest
func Test_Limiter_RejectRetryAfterDoesNotAllocate(t *testing.T) {
	rejectAllocs := func(t *testing.T, expiration time.Duration) float64 {
		t.Helper()

		clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
		cfg := Config{clock: clock.Now}
		h, fctx := rejectingHandler(t, &cfg, expiration)
		h(fctx)
		require.Equal(t, fiber.StatusTooManyRequests, fctx.Response.StatusCode())
		require.Equal(t, strconv.Itoa(int(expiration/time.Second)), string(fctx.Response.Header.Peek(fiber.HeaderRetryAfter)))

		return limiterTestFewestAllocs(h, fctx)
	}

	short := rejectAllocs(t, time.Minute)
	long := rejectAllocs(t, time.Hour)
	require.InDelta(t, short, long, 0)
}

// admittedHandler returns a handler and context for a limiter that admits every request, with the
// headers off and, unless cfg has its own, the key testLimiterClientKey.
func admittedHandler(tb testing.TB, cfg *Config) (fasthttp.RequestHandler, *fasthttp.RequestCtx) {
	tb.Helper()

	cfg.Max = math.MaxInt32
	cfg.Expiration = time.Minute
	cfg.DisableHeaders = true
	if cfg.KeyGenerator == nil {
		cfg.KeyGenerator = func(fiber.Ctx) string { return testLimiterClientKey }
	}

	h, fctx := limiterTestHandler(cfg)
	require.Equal(tb, fiber.StatusOK, fctx.Response.StatusCode())
	return h, fctx
}

// The built-in store copies the keys it keeps, so an admitted request copies the key only for the re-read.
//
// Intentionally not parallel: testing.AllocsPerRun panics when called from a parallel test.
// conventions:ignore parallel: legacy, sequential before the rule; make it parallel and delete this line
func Test_Limiter_AdmitCopiesKeyOnlyForReread(t *testing.T) {
	admitAllocs := func(t *testing.T, cfg Config) float64 {
		t.Helper()

		return limiterTestFewestAllocs(admittedHandler(t, &cfg))
	}

	for _, strategy := range windowStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			bare := admitAllocs(t, Config{LimiterMiddleware: strategy.handler})
			// A 200 is not a failed request, so SkipFailedRequests adds the copy and no second read.
			rereading := admitAllocs(t, Config{LimiterMiddleware: strategy.handler, SkipFailedRequests: true})
			require.InDelta(t, bare+1, rereading, 0, "only the re-read may copy the key")
		})
	}
}

// With the built-in store an admitted request allocates the key once, in the store, and once more when
// the limiter reads the entry again after the handler. A copy made before that, as a Storage that may
// keep the key needs, would be one more on every request.
//
// Intentionally not parallel: it counts the allocations of the whole process.
// conventions:ignore parallel: legacy, sequential before the rule; make it parallel and delete this line
func Test_Limiter_AdmitKeyCopiesWithBuiltInStore(t *testing.T) {
	const shortLen, longLen = 8, 160 // a longer key than 192 bytes is hashed before it reaches the store

	// The bytes an admitted request allocates: the fewest of many single runs, as in the tests above.
	admitBytes := func(t *testing.T, cfg Config, keyLen int) float64 {
		t.Helper()

		key := strings.Repeat("k", keyLen)
		cfg.KeyGenerator = func(fiber.Ctx) string { return key }
		h, fctx := admittedHandler(t, &cfg)

		fewest := math.MaxFloat64
		var before, after runtime.MemStats
		for range 400 {
			runtime.ReadMemStats(&before)
			h(fctx)
			runtime.ReadMemStats(&after)
			fewest = min(fewest, float64(after.TotalAlloc-before.TotalAlloc))
		}
		return fewest
	}

	for _, strategy := range windowStrategies {
		for _, tc := range []struct {
			name   string
			cfg    Config
			copies float64
		}{
			{name: "admit", cfg: Config{}, copies: 1},
			// A 200 is not a failed request, so SkipFailedRequests adds the re-read.
			{name: "re-read", cfg: Config{SkipFailedRequests: true}, copies: 2},
		} {
			t.Run(strategy.name+"/"+tc.name, func(t *testing.T) {
				cfg := tc.cfg
				cfg.LimiterMiddleware = strategy.handler

				// What a request allocates grows with the key by one key length per copy of it.
				copies := (admitBytes(t, cfg, longLen) - admitBytes(t, cfg, shortLen)) / (longLen - shortLen)
				require.Less(t, copies, tc.copies+0.5, "%.2f copies of the key per request", copies)
			})
		}
	}
}

// The key comes from the request, so the entry must not land on one that another
// middleware keeps in a shared Storage.
func Test_Limiter_SharedStorage_KeyNamespace(t *testing.T) {
	t.Parallel()
	for _, strategy := range windowStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			t.Parallel()
			const foreignKey = "csrf:token"
			storage := storagetest.New()
			storage.Data[foreignKey] = []byte("+")

			app := fiber.New()
			app.Use(New(Config{
				Storage:           storage,
				Max:               1,
				Expiration:        time.Minute,
				LimiterMiddleware: strategy.handler,
				KeyGenerator:      func(c fiber.Ctx) string { return c.Get("X-Client") },
			}))
			app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

			req := httptest.NewRequest(fiber.MethodGet, "/", http.NoBody)
			req.Header.Set("X-Client", foreignKey)
			apptest.Expect(t, app, req, fiber.StatusOK)
			require.Equal(t, []byte("+"), storage.Data[foreignKey])
			require.Contains(t, storage.Data, storagePrefix+foreignKey)
		})
	}
}

func Test_Limiter_DisableValueRedaction_ShowsBoundedKey(t *testing.T) {
	t.Parallel()
	oversizedKey := strings.Repeat("k", maxKeyLength*2)
	storage := storagetest.New()
	storage.SetErr(storagetest.OpGet, storagePrefix+boundKey(oversizedKey), errors.New("boom"))

	var captured limiterTestCapture
	app := limiterTestApp(&Config{
		Storage:               storage,
		DisableValueRedaction: true,
		KeyGenerator:          func(fiber.Ctx) string { return oversizedKey },
	}, captured.config())

	apptest.Do(t, app, "/")
	require.ErrorContains(t, captured.err, boundKey(oversizedKey))
	require.NotContains(t, captured.err.Error(), oversizedKey)
}

// Test_Limiter_StorageRoundTrips pins the storage reads and writes of a passing request, as the docs describe.
func Test_Limiter_StorageRoundTrips(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		cfg   Config
		trips int // reads, and as many writes
	}{
		{name: "fixed", cfg: Config{LimiterMiddleware: FixedWindow{}}, trips: 1},
		{name: "fixed_skip_successful", cfg: Config{LimiterMiddleware: FixedWindow{}, SkipSuccessfulRequests: true}, trips: 2},
		{name: "sliding", cfg: Config{LimiterMiddleware: SlidingWindow{}}, trips: 2},
		{name: "sliding_disable_headers", cfg: Config{LimiterMiddleware: SlidingWindow{}, DisableHeaders: true}, trips: 1},
		{
			name: "sliding_disable_headers_skip_successful", trips: 2,
			cfg: Config{LimiterMiddleware: SlidingWindow{}, DisableHeaders: true, SkipSuccessfulRequests: true},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			storage := storagetest.New()
			cfg := tc.cfg
			cfg.Max = 1
			cfg.Expiration = time.Second
			cfg.Storage = storage

			apptest.Expect(t, limiterTestApp(&cfg), "/", fiber.StatusOK)

			require.Len(t, storage.Calls(storagetest.OpGet), tc.trips)
			require.Len(t, storage.Calls(storagetest.OpSet), tc.trips)
		})
	}
}

func Test_Limiter_Next(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Next: func(_ fiber.Ctx) bool { return true }}))

	apptest.Expect(t, app, "/", fiber.StatusNotFound)
}

func Test_Limiter_Headers(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Max: 50, Expiration: 2 * time.Second}))
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("Hello tester!") })

	resp := apptest.Do(t, app, "/")
	require.Equal(t, "50", resp.Header.Get("X-RateLimit-Limit"))
	if v := resp.Header.Get("X-RateLimit-Remaining"); v == "" {
		t.Error("The X-RateLimit-Remaining header is not set correctly - value is an empty string.")
	}
	if v := resp.Header.Get("X-RateLimit-Reset"); (v != "1") && (v != "2") {
		t.Error("The X-RateLimit-Reset header is not set correctly - value is out of bounds.")
	}
}

func Test_Limiter_Disable_Headers(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Max: 1, Expiration: 2 * time.Second, DisableHeaders: true}))
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("Hello tester!") })

	resp := apptest.ExpectBody(t, app, "/", fiber.StatusOK, "Hello tester!")
	require.Empty(t, resp.Header.Get("X-RateLimit-Limit"))
	require.Empty(t, resp.Header.Get("X-RateLimit-Remaining"))
	require.Empty(t, resp.Header.Get("X-RateLimit-Reset"))

	// the limited request carries no headers either
	resp = apptest.Expect(t, app, "/", fiber.StatusTooManyRequests)
	require.Empty(t, resp.Header.Get(fiber.HeaderRetryAfter))
	require.Empty(t, resp.Header.Get("X-RateLimit-Limit"))
	require.Empty(t, resp.Header.Get("X-RateLimit-Remaining"))
	require.Empty(t, resp.Header.Get("X-RateLimit-Reset"))
}

func Benchmark_Limiter(b *testing.B) {
	h, fctx := limiterBenchHandler(&Config{Max: 100, Expiration: 60 * time.Second})

	for b.Loop() {
		h(fctx)
	}
}

func Benchmark_Limiter_Parallel_Keys(b *testing.B) {
	var clients atomic.Uint64

	app := fiber.New()

	app.Use(New(Config{
		Max:          b.N, // no key can pass b.N hits, so no iteration takes the 429 path
		Expiration:   60 * time.Second,
		KeyGenerator: func(c fiber.Ctx) string { return c.Get("X-Client") },
	}))

	app.Get("/", func(c fiber.Ctx) error { return c.SendString("Hello, World!") })

	h := app.Handler()

	// One distinct key per goroutine: unrelated clients must not serialize.
	b.RunParallel(func(pb *testing.PB) {
		fctx := limiterTestRequestCtx()
		fctx.Request.Header.Set("X-Client", utils.FormatUint(clients.Add(1)))

		for pb.Next() {
			h(fctx)
		}
	})
}

// Benchmark_Limiter_Admit measures requests that pass: Max is too high to reach the 429 path.
func Benchmark_Limiter_Admit(b *testing.B) {
	oversizedKey := strings.Repeat("x", maxKeyLength*4)
	oversized := func(fiber.Ctx) string { return oversizedKey }

	benchmarks := []struct {
		name string
		cfg  Config
	}{
		{name: "fixed", cfg: Config{LimiterMiddleware: FixedWindow{}}},
		{name: "fixed_skip_successful", cfg: Config{LimiterMiddleware: FixedWindow{}, SkipSuccessfulRequests: true}},
		{name: "fixed_oversized_key", cfg: Config{LimiterMiddleware: FixedWindow{}, KeyGenerator: oversized}},
		{name: "sliding", cfg: Config{LimiterMiddleware: SlidingWindow{}}},
		{name: "sliding_disable_headers", cfg: Config{LimiterMiddleware: SlidingWindow{}, DisableHeaders: true}},
		{name: "sliding_skip_successful", cfg: Config{LimiterMiddleware: SlidingWindow{}, SkipSuccessfulRequests: true}},
		{name: "sliding_oversized_key", cfg: Config{LimiterMiddleware: SlidingWindow{}, KeyGenerator: oversized}},
	}

	for _, bm := range benchmarks {
		b.Run(bm.name, func(b *testing.B) {
			cfg := bm.cfg
			cfg.Max = math.MaxInt32
			cfg.Expiration = time.Hour
			h, fctx := limiterBenchHandler(&cfg)

			b.ReportAllocs()

			for b.Loop() {
				h(fctx)
			}
		})
	}
}

// Benchmark_Limiter_Reject measures requests the limit rejects: the handler never runs.
func Benchmark_Limiter_Reject(b *testing.B) {
	benchmarks := []struct {
		name string
		cfg  Config
	}{
		{name: "fixed", cfg: Config{LimiterMiddleware: FixedWindow{}}},
		{name: "fixed_skip_failed", cfg: Config{LimiterMiddleware: FixedWindow{}, SkipFailedRequests: true}},
		{name: "sliding", cfg: Config{LimiterMiddleware: SlidingWindow{}}},
		{name: "sliding_disable_headers", cfg: Config{LimiterMiddleware: SlidingWindow{}, DisableHeaders: true}},
	}

	for _, bm := range benchmarks {
		b.Run(bm.name, func(b *testing.B) {
			h, fctx := rejectingHandler(b, &bm.cfg, time.Hour)

			b.ReportAllocs()

			for b.Loop() {
				h(fctx)
			}
		})
	}
}

func Test_Sliding_Window(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{
		Max:               10,
		Expiration:        1 * time.Second,
		Storage:           memory.New(),
		LimiterMiddleware: SlidingWindow{},
	}))

	app.Get("/", func(c fiber.Ctx) error { return c.SendString("Hello tester!") })

	for _, step := range []struct {
		wait     time.Duration // before the requests
		requests int
		want     int
	}{
		{requests: 5, want: fiber.StatusOK},
		{wait: 3 * time.Second, requests: 5, want: fiber.StatusOK},
		{wait: 3 * time.Second, requests: 5, want: fiber.StatusOK},
		{wait: 3 * time.Second, requests: 10, want: fiber.StatusOK},
		// requests should fail now
		{requests: 5, want: fiber.StatusTooManyRequests},
	} {
		time.Sleep(step.wait)

		for range step.requests {
			apptest.Expect(t, app, "/", step.want)
		}
	}
}

// A sub-second ExpirationFunc floors to a 1s window: a 0s one made the sliding rate NaN.
func Test_Limiter_SubSecondExpirationFunc(t *testing.T) {
	t.Parallel()
	for _, strategy := range windowStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			t.Parallel()
			app, _ := limiterTestClockedApp(&Config{
				Max:            5,
				ExpirationFunc: func(fiber.Ctx) time.Duration { return 500 * time.Millisecond },
				// the memory store expires by the real clock, which a slow runner could outrun
				Storage:           storagetest.New(),
				LimiterMiddleware: strategy.handler,
			})

			for i := 1; i <= 5; i++ {
				resp := apptest.Do(t, app, "/")
				require.Equal(t, fiber.StatusOK, resp.StatusCode, "request %d", i)
				require.Equal(t, "1", resp.Header.Get(xRateLimitReset), "request %d", i)
			}

			// The fixed window ends in a second. The sliding one counts the six hits into the next, for all of its
			// one second.
			resp := apptest.Expect(t, app, "/", fiber.StatusTooManyRequests)
			want := map[string]string{"fixed": "1", "sliding": "2"}[strategy.name]
			require.Equal(t, want, resp.Header.Get(fiber.HeaderRetryAfter))
		})
	}
}

// Test_Limiter_OversizedKeyGeneratorIsBounded proves the property manager's
// boundKey exists for: an oversized key — the shape a raw, unvalidated
// ProxyHeader value or an unchecked custom KeyGenerator would produce — never
// reaches the storage backend verbatim. Runs both window strategies, since
// each calls the manager independently.
func Test_Limiter_OversizedKeyGeneratorIsBounded(t *testing.T) {
	t.Parallel()
	for _, strategy := range []Handler{FixedWindow{}, SlidingWindow{}} {
		t.Run(fmt.Sprintf("%T", strategy), func(t *testing.T) {
			t.Parallel()
			oversizedKey := strings.Repeat("x", maxKeyLength*4)
			storage := storagetest.New()
			app := fiber.New()
			app.Use(New(Config{
				Storage:           storage,
				Max:               1,
				Expiration:        time.Minute,
				LimiterMiddleware: strategy,
				KeyGenerator:      func(fiber.Ctx) string { return oversizedKey },
			}))
			app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })

			apptest.Expect(t, app, "/", fiber.StatusOK)

			require.Len(t, storage.Data, 1, "exactly one bucket should have been written")
			for storedKey := range storage.Data {
				require.NotEqual(t, oversizedKey, storedKey, "the raw oversized key must never reach storage")
				require.LessOrEqual(t, len(storedKey), maxKeyLength)
				require.True(t, strings.HasPrefix(storedKey, storagePrefix+hashPrefix))
			}

			// The same oversized key must still be recognized as the same client on
			// the next request, so rate limiting keeps working for it rather than
			// silently exempting it or colliding it with someone else's bucket.
			apptest.Expect(t, app, "/", fiber.StatusTooManyRequests)
			require.Len(t, storage.Data, 1, "the second request must land in the same bucket, not a new one")
		})
	}
}

// Test_Limiter_HeadersExactWireFormat pins serialized field-name casing, values,
// order and CRLF for both strategies, normalization modes and disabled headers.
func Test_Limiter_HeadersExactWireFormat(t *testing.T) {
	t.Parallel()
	type step struct {
		headers string
		status  int
	}
	for _, ws := range lifecycleStrategies {
		for _, mode := range []struct {
			name            string
			prefix          string
			disableApp      bool
			disableResponse bool
		}{
			{name: "normalized", prefix: "X-Ratelimit-"},
			{name: "app_unnormalized", prefix: "X-RateLimit-", disableApp: true},
			{name: "response_unnormalized", prefix: "X-RateLimit-", disableResponse: true},
		} {
			allowed := func(remaining, reset string) step {
				return step{status: fiber.StatusOK, headers: mode.prefix + "Limit: 2\r\n" +
					mode.prefix + "Remaining: " + remaining + "\r\n" +
					mode.prefix + "Reset: " + reset + "\r\n"}
			}
			for _, disableHeaders := range []bool{false, true} {
				t.Run(ws.name+"/"+mode.name+"/disabled="+strconv.FormatBool(disableHeaders), func(t *testing.T) {
					t.Parallel()
					retryAfter := "Retry-After: " + limiterTestThirdWait[ws.name] + "\r\n"
					steps := []step{allowed("1", "10"), allowed("0", "9"), {
						status: fiber.StatusTooManyRequests, headers: retryAfter,
					}}
					if disableHeaders {
						for i := range steps {
							steps[i].headers = ""
						}
					}
					clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
					app := fiber.New(fiber.Config{DisableHeaderNormalizing: mode.disableApp})
					if mode.disableResponse {
						app.Use(func(c fiber.Ctx) error {
							c.Response().Header.DisableNormalizing()
							return c.Next()
						})
					}
					app.Use(New(limiterTestStrategy(t, ws.handler, &Config{
						Max:            2,
						Expiration:     10 * time.Second,
						DisableHeaders: disableHeaders,
						clock:          clock.Now,
					})))
					app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
					handler := app.Handler()

					for i, want := range steps {
						fctx := limiterTestRequestCtx()
						// Calling Handler directly bypasses fasthttp's setup of the header store.
						if app.Server().DisableHeaderNamesNormalizing {
							fctx.Response.Header.DisableNormalizing()
						}
						handler(fctx)

						require.Equal(t, want.status, fctx.Response.StatusCode(), "request %d", i)
						var got []string
						for line := range strings.SplitAfterSeq(string(fctx.Response.Header.Header()), "\r\n") {
							lower := strings.ToLower(line)
							if strings.HasPrefix(lower, "x-ratelimit-") || strings.HasPrefix(lower, "retry-after:") {
								got = append(got, line)
							}
						}
						require.Equal(t, want.headers, strings.Join(got, ""), "request %d", i)
						clock.Add(time.Second)
					}
				})
			}
		}
	}
}

type limiterHeaderWrite struct {
	key   string
	value string
}

// limiterHeaderCtx retains the original strings as well as suppressing and
// rewriting headers, all of which a custom Set implementation is allowed to do.
type limiterHeaderCtx struct {
	writes *[]limiterHeaderWrite
	fiber.DefaultCtx
}

func (c *limiterHeaderCtx) Set(key, value string) {
	switch key {
	case xRateLimitLimit, xRateLimitRemaining, xRateLimitReset, fiber.HeaderRetryAfter:
		*c.writes = append(*c.writes, limiterHeaderWrite{key: key, value: value})
	}
	switch key {
	case xRateLimitLimit:
		return
	case xRateLimitRemaining:
		value = "custom-" + value
	}
	c.DefaultCtx.Set(key, value)
}

// limiterRewritingCtx is a custom Ctx whose Context has a side effect: it rewrites the X-Client request header in
// place, as a Context that normalizes request headers would.
type limiterRewritingCtx struct {
	fiber.DefaultCtx
}

func (c *limiterRewritingCtx) Context() context.Context {
	copy(c.Request().Header.Peek("X-Client"), "bbbb")
	return c.DefaultCtx.Context()
}

// Every strategy copies the key KeyGenerator returned before it asks for the request's context, so the client is
// charged under the key it had even when a custom Context rewrites the header the key was read from.
func Test_Limiter_KeyCopiedBeforeContext(t *testing.T) {
	t.Parallel()
	for _, strategy := range lifecycleStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.NewWithCustomCtx(func(app *fiber.App) fiber.CustomCtx {
				return &limiterRewritingCtx{DefaultCtx: *fiber.NewDefaultCtx(app)}
			})
			cfg := limiterTestStrategy(t, strategy.handler, &Config{
				Storage: storagetest.New(), Max: 5, Expiration: time.Minute,
				KeyGenerator: func(c fiber.Ctx) string { return c.Get("X-Client") },
			})
			app.Use(New(cfg))
			app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

			req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader("X-Client", "aaaa"))
			apptest.Expect(t, app, req, fiber.StatusOK)

			store, ok := cfg.Storage.(interface{ CallKeys(op string) []string })
			require.True(t, ok)
			var keys []string
			for _, op := range []string{storagetest.OpGet, storagetest.OpSet, storagetest.OpIncrement} {
				keys = append(keys, store.CallKeys(op)...)
			}
			require.NotEmpty(t, keys)
			for _, key := range keys {
				require.True(t, strings.HasSuffix(key, ":aaaa"), "the storage was handed %q", key)
			}
		})
	}
}

func Test_Limiter_HeadersCustomCtx(t *testing.T) {
	t.Parallel()
	for _, ws := range lifecycleStrategies {
		for _, disableHeaders := range []bool{false, true} {
			t.Run(ws.name+"/disabled="+strconv.FormatBool(disableHeaders), func(t *testing.T) {
				t.Parallel()
				retryAfter := limiterTestThirdWait[ws.name]
				var writes []limiterHeaderWrite
				app := fiber.NewWithCustomCtx(func(app *fiber.App) fiber.CustomCtx {
					return &limiterHeaderCtx{DefaultCtx: *fiber.NewDefaultCtx(app), writes: &writes}
				})
				clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
				app.Use(New(limiterTestStrategy(t, ws.handler, &Config{
					Max:            2,
					Expiration:     10 * time.Second,
					DisableHeaders: disableHeaders,
					clock:          clock.Now,
				})))
				app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
				handler := app.Handler()
				for i := range 3 {
					fctx := limiterTestRequestCtx()
					handler(fctx)
					h := &fctx.Response.Header
					require.Empty(t, h.Peek(xRateLimitLimit))
					if i < 2 {
						require.Equal(t, fiber.StatusOK, fctx.Response.StatusCode())
						if !disableHeaders {
							require.Equal(t, "custom-"+strconv.Itoa(1-i), string(h.Peek(xRateLimitRemaining)))
							require.Equal(t, strconv.Itoa(10-i), string(h.Peek(xRateLimitReset)))
						}
					} else {
						require.Equal(t, fiber.StatusTooManyRequests, fctx.Response.StatusCode())
						if !disableHeaders {
							require.Equal(t, retryAfter, string(h.Peek(fiber.HeaderRetryAfter)))
						}
					}
					clock.Add(time.Second)
				}
				if disableHeaders {
					require.Empty(t, writes)
				} else {
					require.Equal(t, []limiterHeaderWrite{
						{key: xRateLimitLimit, value: "2"},
						{key: xRateLimitRemaining, value: "1"},
						{key: xRateLimitReset, value: "10"},
						{key: xRateLimitLimit, value: "2"},
						{key: xRateLimitRemaining, value: "0"},
						{key: xRateLimitReset, value: "9"},
						{key: fiber.HeaderRetryAfter, value: retryAfter},
					}, writes)
				}
			})
		}
	}
}

func Test_Limiter_HeaderValues(t *testing.T) {
	t.Parallel()
	for _, unnormalized := range []bool{false, true} {
		t.Run("unnormalized="+strconv.FormatBool(unnormalized), func(t *testing.T) {
			t.Parallel()
			c := apptest.Ctx(t, fiber.New())
			var want fasthttp.ResponseHeader
			if unnormalized {
				c.Response().Header.DisableNormalizing()
				want.DisableNormalizing()
			}
			cfg := Config{}
			for _, values := range []struct {
				limit     int
				remaining int
				reset     uint64
			}{
				{limit: math.MinInt, remaining: math.MinInt, reset: math.MaxUint64},
				{limit: math.MaxInt, remaining: math.MaxInt, reset: math.MaxUint64},
				{limit: 10000, remaining: 9999, reset: 86400},
				{limit: 0, remaining: 0, reset: 0},
			} {
				want.Set(xRateLimitLimit, utils.FormatInt(int64(values.limit)))
				want.Set(xRateLimitRemaining, utils.FormatInt(int64(max(values.remaining, 0))))
				want.Set(xRateLimitReset, utils.FormatUint(values.reset))
				cfg.setRateLimitHeaders(c, values.limit, values.remaining, values.reset)
				require.Equal(t, string(want.Header()), string(c.Response().Header.Header()))
			}
		})
	}
}

func Benchmark_Limiter_Headers(b *testing.B) {
	for _, values := range []struct {
		name      string
		limit     int
		remaining int
		reset     uint64
	}{
		{name: "small", limit: 2, remaining: 1, reset: 10},
		{name: "large", limit: math.MaxInt, remaining: math.MaxInt - 1, reset: math.MaxUint64},
	} {
		for _, legacy := range []bool{false, true} {
			b.Run(values.name+"/legacy="+strconv.FormatBool(legacy), func(b *testing.B) {
				c := apptest.Ctx(b, fiber.New())
				cfg := Config{}
				set := func() { cfg.setRateLimitHeaders(c, values.limit, values.remaining, values.reset) }
				if legacy {
					set = func() {
						c.Set(xRateLimitLimit, utils.FormatInt(int64(values.limit)))
						c.Set(xRateLimitRemaining, utils.FormatInt(int64(max(values.remaining, 0))))
						c.Set(xRateLimitReset, utils.FormatUint(values.reset))
					}
				}
				set() // Warm the header storage; measure number formatting and writes.
				b.ReportAllocs()
				for b.Loop() {
					set()
				}
			})
		}
	}
}

// A request sent no response is neither a success nor a failure, so both Skip options count it.
func Test_Limiter_UnsentRequestIsCounted(t *testing.T) {
	t.Parallel()
	ends := map[string]fiber.Handler{
		"drop":  func(c fiber.Ctx) error { return c.Drop() },
		"abort": adaptor.HTTPHandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }),
	}
	for _, strategy := range lifecycleStrategies {
		for endName, end := range ends {
			for _, skipFailed := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/skipFailed=%t", strategy.name, endName, skipFailed), func(t *testing.T) {
					t.Parallel()
					app := fiber.New()
					app.Use(New(limiterTestStrategy(t, strategy.handler, &Config{
						Max: 1, Expiration: time.Minute,
						SkipSuccessfulRequests: !skipFailed, SkipFailedRequests: skipFailed,
					})))
					app.Get("/", end)

					_, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", http.NoBody))
					require.Error(t, err)
					apptest.Expect(t, app, "/", fiber.StatusTooManyRequests)
				})
			}
		}
	}
}

// A hijack counts by the final response sent before it, which is the error's when the handler returns one; after a
// 101 upgrade it keeps its hit, as an unsent request.
func Test_Limiter_HijackedRequest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err                  error
		name                 string
		status, sent, second int
	}{
		{name: "final", status: fiber.StatusOK, second: fiber.StatusOK},
		{name: "upgrade", status: fiber.StatusSwitchingProtocols, second: fiber.StatusTooManyRequests},
		{
			name: "upgrade then error", status: fiber.StatusSwitchingProtocols, err: errors.New("boom"),
			sent: fiber.StatusInternalServerError, second: fiber.StatusInternalServerError,
		},
	} {
		for _, strategy := range lifecycleStrategies {
			t.Run(strategy.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				app := fiber.New()
				app.Use(New(limiterTestStrategy(t, strategy.handler, &Config{
					Max: 1, Expiration: time.Minute, SkipSuccessfulRequests: true, SkipFailedRequests: true,
				})))
				app.Get("/", func(c fiber.Ctx) error {
					c.Hijack(func(net.Conn) {})
					c.Status(tc.status)
					return tc.err
				})

				apptest.Expect(t, app, "/", cmp.Or(tc.sent, tc.status))
				apptest.Expect(t, app, "/", tc.second)
			})
		}
	}
}
