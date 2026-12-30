package csrf

import (
	"context"
	"net/http"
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

// heldSetStorage holds back the write of a token until released.
type heldSetStorage struct {
	*storagetest.Memory
	entered chan struct{}
	release chan struct{}
	hold    atomic.Bool
}

func (s *heldSetStorage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if s.hold.CompareAndSwap(true, false) {
		close(s.entered)
		<-s.release
	}
	return s.Memory.SetWithContext(ctx, key, val, exp)
}

// Test_CSRF_SingleUseToken_Renewal: a safe request that renews a token does not bring back one used meanwhile.
func Test_CSRF_SingleUseToken_Renewal(t *testing.T) {
	t.Parallel()
	storage := &heldSetStorage{Memory: storagetest.New(), entered: make(chan struct{}), release: make(chan struct{})}
	app := fiber.New()
	app.Use(New(Config{Storage: storage, SingleUseToken: true}))
	app.All("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

	resp := apptest.Expect(t, app, "/", fiber.StatusOK)
	cookies := cookieHeaderOf(resp)
	token := responseCookie(t, resp, ConfigDefault.CookieName).Value
	request := func(method string) *http.Request {
		req := apptest.Req(method, "/")
		req.Header.Set(fiber.HeaderCookie, cookies)
		req.Header.Set(HeaderName, token)
		return req
	}

	storage.hold.Store(true)
	renewed := make(chan error, 1)
	go func() {
		_, err := app.Test(request(fiber.MethodGet), fiber.TestConfig{Timeout: 0})
		renewed <- err
	}()
	<-storage.entered
	apptest.Expect(t, app, request(fiber.MethodPost), fiber.StatusOK)
	close(storage.release)
	require.NoError(t, <-renewed)

	require.False(t, storage.Holds(storagePrefix+token))
	apptest.Expect(t, app, request(fiber.MethodPost), fiber.StatusForbidden)
}

func Test_CSRF_SingleUseToken_LateAnswer(t *testing.T) {
	t.Parallel()
	answertest.Run(t, &answertest.Case{New: func() fiber.Handler {
		return New(Config{SingleUseToken: true})
	}})
}
