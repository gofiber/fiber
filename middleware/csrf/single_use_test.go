package csrf

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer/answertest"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/storagetest"
	"github.com/gofiber/fiber/v3/middleware/session"
)

// slowGetStorage leaves the other requests time to read a token before the first removes it.
type slowGetStorage struct {
	*storagetest.Memory
}

func (s *slowGetStorage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	val, err := s.Memory.GetWithContext(ctx, key)
	time.Sleep(5 * time.Millisecond)
	return val, err
}

func Test_CSRF_SingleUseToken_Concurrent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		setup func(app *fiber.App) Config
		name  string
	}{
		{name: "memory", setup: func(*fiber.App) Config { return Config{} }},
		{name: "storage", setup: func(*fiber.App) Config { return Config{Storage: &slowGetStorage{Memory: storagetest.New()}} }},
		{name: "session store", setup: func(*fiber.App) Config { return Config{Session: session.NewStore()} }},
		{name: "session middleware", setup: func(app *fiber.App) Config {
			store := session.NewStore()
			app.Use(session.New(session.Config{Store: store}))
			return Config{Session: store}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			cfg := tc.setup(app)
			cfg.SingleUseToken = true
			app.Use(New(cfg))
			var handled atomic.Int32
			app.All("/", func(c fiber.Ctx) error {
				if c.Method() == fiber.MethodPost {
					handled.Add(1)
					time.Sleep(20 * time.Millisecond)
				}
				return c.SendStatus(fiber.StatusOK)
			})

			for round := range 20 {
				handled.Store(0)
				resp := apptest.Expect(t, app, "/", fiber.StatusOK)
				cookies := cookieHeaderOf(resp)
				token := responseCookie(t, resp, ConfigDefault.CookieName).Value

				var ok atomic.Int32
				var wg sync.WaitGroup
				start := make(chan struct{})
				for range 8 {
					wg.Go(func() {
						req := apptest.Req(fiber.MethodPost, "/")
						req.Header.Set(fiber.HeaderCookie, cookies)
						req.Header.Set(HeaderName, token)
						<-start
						res, err := app.Test(req, fiber.TestConfig{Timeout: 0})
						if err == nil && res.StatusCode == http.StatusOK {
							ok.Add(1)
						}
					})
				}
				close(start)
				wg.Wait()
				require.Equal(t, int32(1), ok.Load(), "round %d", round)
				require.Equal(t, int32(1), handled.Load(), "round %d", round)
			}
		})
	}
}

// heldGetStorage holds back the result of a read until released.
type heldGetStorage struct {
	*storagetest.Hooked
	entered chan struct{}
	release chan struct{}
	hold    atomic.Bool
}

func (s *heldGetStorage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	val, err := s.Hooked.GetWithContext(ctx, key)
	if s.hold.CompareAndSwap(true, false) {
		close(s.entered)
		<-s.release
	}
	return val, err
}

// Test_CSRF_SingleUseToken_Renewal: a safe request that renews a token does not bring back one used meanwhile,
// and hands out one that works.
func Test_CSRF_SingleUseToken_Renewal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		failing  string // the storage operation that fails once the token is used
		key      string // the key it fails for
		reported bool   // the renewal is stored, and the driver reports an error for it
		session  bool
		want     int
	}{
		{name: "storage", want: fiber.StatusOK},
		{name: "session store", session: true, want: fiber.StatusOK},
		{name: "failing removal", failing: storagetest.OpDelete, key: "*", want: fiber.StatusForbidden},
		{name: "failing replacement", failing: storagetest.OpSet, key: storagePrefix + "token-3", want: fiber.StatusForbidden},
		{name: "renewal reported as failed", reported: true, want: fiber.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			storage := &heldGetStorage{
				Hooked: &storagetest.Hooked{Memory: storagetest.New()}, entered: make(chan struct{}), release: make(chan struct{}),
			}
			var keys atomic.Int32
			cfg := Config{SingleUseToken: true, KeyGenerator: func() string { return fmt.Sprintf("token-%d", keys.Add(1)) }}
			if tc.session {
				cfg.Session = session.NewStore(session.Config{Storage: storage})
			} else {
				cfg.Storage = storage
			}
			app := fiber.New()
			app.Use(New(cfg))
			app.All("/", func(c fiber.Ctx) error { return c.SendString(TokenFromContext(c)) })

			resp := apptest.Expect(t, app, "/", fiber.StatusOK)
			sessionCookie := ""
			if tc.session {
				sessionCookie = "session_id=" + responseCookie(t, resp, "session_id").Value + "; "
			}
			request := func(method, token string) *http.Request {
				req := apptest.Req(method, "/")
				req.Header.Set(fiber.HeaderCookie, sessionCookie+ConfigDefault.CookieName+"="+token)
				req.Header.Set(HeaderName, token)
				return req
			}
			token := responseCookie(t, resp, ConfigDefault.CookieName).Value

			storage.hold.Store(true)
			renewed := make(chan *http.Response, 1)
			go func() {
				res, err := app.Test(request(fiber.MethodGet, token), fiber.TestConfig{Timeout: 0})
				if err != nil {
					t.Error(err)
				}
				renewed <- res
			}()
			<-storage.entered
			apptest.Expect(t, app, request(fiber.MethodPost, token), fiber.StatusOK)
			if tc.failing != "" {
				storage.SetErr(tc.failing, tc.key, errors.New("boom"))
			}
			if tc.reported {
				storage.Served = func(context.Context) error {
					storage.Served = nil
					return errors.New("boom")
				}
			}
			close(storage.release)
			resp = <-renewed
			require.NotNil(t, resp)
			require.Equal(t, tc.want, resp.StatusCode)
			storage.ClearErrs()
			if tc.reported {
				require.False(t, storage.Holds(storagePrefix+token))
			}

			apptest.Expect(t, app, request(fiber.MethodPost, token), fiber.StatusForbidden)
			if tc.want == fiber.StatusOK {
				fresh := responseCookie(t, resp, ConfigDefault.CookieName).Value
				require.NotEqual(t, token, fresh)
				apptest.Expect(t, app, request(fiber.MethodPost, fresh), fiber.StatusOK)
			}
		})
	}
}

// Test_CSRF_SingleUseToken_RenewalBehindSession: a request that read the session before its token was used, and
// renews it as less than half its lifetime is left, does not put it back in place of the new one.
func Test_CSRF_SingleUseToken_RenewalBehindSession(t *testing.T) {
	t.Parallel()
	const idle = 2 * time.Second
	var hold atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	store := session.NewStore()
	app := fiber.New()
	app.Use(session.New(session.Config{Store: store}), func(c fiber.Ctx) error {
		if hold.CompareAndSwap(true, false) {
			close(entered)
			<-release
		}
		return c.Next()
	}, New(Config{Session: store, SingleUseToken: true, IdleTimeout: idle}))
	app.All("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

	resp := apptest.Expect(t, app, "/", fiber.StatusOK)
	sessionCookie := "session_id=" + responseCookie(t, resp, "session_id").Value + "; "
	token := responseCookie(t, resp, ConfigDefault.CookieName).Value
	request := func(method, token string) *http.Request {
		req := apptest.Req(method, "/")
		req.Header.Set(fiber.HeaderCookie, sessionCookie+ConfigDefault.CookieName+"="+token)
		req.Header.Set(HeaderName, token)
		return req
	}

	hold.Store(true)
	renewed := make(chan *http.Response, 1)
	go func() {
		res, err := app.Test(request(fiber.MethodGet, token), fiber.TestConfig{Timeout: 0})
		if err != nil {
			t.Error(err)
		}
		renewed <- res
	}()
	<-entered
	apptest.Expect(t, app, request(fiber.MethodPost, token), fiber.StatusOK)
	time.Sleep(idle/2 + 100*time.Millisecond)
	close(release)
	resp = <-renewed
	require.NotNil(t, resp)

	fresh := responseCookie(t, resp, ConfigDefault.CookieName).Value
	require.NotEqual(t, token, fresh)
	apptest.Expect(t, app, request(fiber.MethodPost, fresh), fiber.StatusOK)
}

// Test_CSRF_SingleUseToken_ContextEnds: at whichever storage call the context of a request ends, the handler does not
// run, a used token stays used, on another instance too, and the client is left with a token that works.
func Test_CSRF_SingleUseToken_ContextEnds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		method   string // POST uses the token, and GET renews it while a POST uses it
		session  bool
		reported bool // the driver reports the end of the context for a call that its server has served
	}{
		{name: "use, storage", method: fiber.MethodPost},
		{name: "use, storage, reported", method: fiber.MethodPost, reported: true},
		{name: "use, session store", method: fiber.MethodPost, session: true},
		{name: "use, session store, reported", method: fiber.MethodPost, session: true, reported: true},
		{name: "renewal, storage", method: fiber.MethodGet},
		{name: "renewal, session store", method: fiber.MethodGet, session: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for call, ended := 1, true; ended; call++ {
				ended = false
				storage := &storagetest.Hooked{Memory: storagetest.New()}
				storage.HonorContext = true
				cfg := Config{SingleUseToken: true, Storage: storage, ErrorHandler: func(_ fiber.Ctx, err error) error {
					if errors.Is(err, context.Canceled) {
						return fiber.ErrRequestTimeout
					}
					return fiber.ErrForbidden
				}}
				if tc.session {
					cfg.Storage, cfg.Session = nil, session.NewStore(session.Config{Storage: storage})
				}
				next := context.Background // gives the context of the next request
				instance := func() *fiber.App {
					app := fiber.New()
					app.Use(func(c fiber.Ctx) error {
						c.SetContext(next())
						return c.Next()
					}, New(cfg))
					app.All("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
					return app
				}
				app, other := instance(), instance()

				resp := apptest.Expect(t, app, "/", fiber.StatusOK)
				cookies, token := cookieHeaderOf(resp), responseCookie(t, resp, ConfigDefault.CookieName).Value
				request := func(method, with string) *http.Request {
					return apptest.Req(method, "/", apptest.WithHeader(HeaderName, with),
						apptest.WithHeader(fiber.HeaderCookie, strings.Replace(cookies, token, with, 1)))
				}

				ctx, end := context.WithCancel(context.Background())
				calls, cut := 0, false
				endAtCall := func(ctx context.Context) error {
					calls++
					if calls == call {
						ended = true
						end()
					}
					cut = cut || ctx.Err() != nil
					if tc.reported {
						return ctx.Err()
					}
					return nil
				}
				storage.Served = endAtCall
				if tc.method == fiber.MethodGet {
					// The token is used once the renewal has read it, and the calls behind that are counted.
					storage.Served = func(context.Context) error {
						storage.Served, next = nil, context.Background
						if res, err := app.Test(request(fiber.MethodPost, token)); err != nil || res.StatusCode != fiber.StatusOK {
							t.Errorf("the token was not used: %v, %v", res, err)
						}
						storage.Served = endAtCall
						return nil
					}
				}
				next = func() context.Context { return ctx }
				resp = apptest.Do(t, app, request(tc.method, token))
				storage.Served, next = nil, context.Background
				end()

				want := fiber.StatusOK
				if ended {
					want = fiber.StatusRequestTimeout
				}
				require.Equal(t, want, resp.StatusCode, "the context ended at call %d", call)
				if tc.method == fiber.MethodGet {
					require.False(t, cut, "call %d: a write that is cut short can land behind the removal of the token", call)
					apptest.Expect(t, other, request(fiber.MethodPost, token), fiber.StatusForbidden)
				}
				left := token
				if resp.Header.Get(fiber.HeaderSetCookie) != "" {
					left = responseCookie(t, resp, ConfigDefault.CookieName).Value
				}
				apptest.Expect(t, app, request(fiber.MethodPost, left), fiber.StatusOK)
			}
		})
	}
}

func Test_CSRF_SingleUseToken_LateAnswer(t *testing.T) {
	t.Parallel()
	answertest.Run(t, &answertest.Case{New: func() fiber.Handler {
		return New(Config{SingleUseToken: true})
	}})
}
