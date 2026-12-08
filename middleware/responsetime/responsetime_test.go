package responsetime

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/stretchr/testify/require"
)

func TestResponseTimeMiddleware(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")

	tests := []struct {
		name                  string
		delay                 time.Duration // how long the handler takes at least
		expectedStatus        int
		useCustomErrorHandler bool
		returnError           bool
		expectHeader          bool
		skipWithNext          bool
	}{
		{name: "sets duration header", expectedStatus: fiber.StatusOK, expectHeader: true},
		// Timed in microseconds unless the machine is very slow, the unit Duration.String writes with a micro sign.
		{name: "microseconds", delay: 20 * time.Microsecond, expectedStatus: fiber.StatusOK, expectHeader: true},
		{name: "skips when Next returns true", expectedStatus: fiber.StatusOK, expectHeader: false, skipWithNext: true},
		{
			name: "propagates errors", expectedStatus: fiber.StatusTeapot,
			useCustomErrorHandler: true, returnError: true, expectHeader: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			configs := []Config(nil)
			if tt.skipWithNext {
				configs = []Config{{Next: func(fiber.Ctx) bool { return true }}}
			}

			appConfig := fiber.Config{}
			if tt.useCustomErrorHandler {
				appConfig.ErrorHandler = func(c fiber.Ctx, err error) error {
					t.Helper()
					require.ErrorIs(t, err, boom)

					return c.Status(fiber.StatusTeapot).SendString(err.Error())
				}
			}

			app := fiber.New(appConfig)
			app.Use(New(configs...))

			app.Get("/", func(c fiber.Ctx) error {
				time.Sleep(tt.delay)
				if tt.returnError {
					return boom
				}

				return c.SendStatus(fiber.StatusOK)
			})

			resp := apptest.Expect(t, app, "/", tt.expectedStatus)

			header := resp.Header.Get(fiber.HeaderXResponseTime)
			if tt.expectHeader {
				require.NotEmpty(t, header)
				require.Regexp(t, `^[0-9.a-z]+$`, header, "a field value holds visible ASCII alone")

				_, parseErr := time.ParseDuration(header)
				require.NoError(t, parseErr)

				return
			}

			require.Empty(t, header)
		})
	}
}

// TestResponseTimeSpellsEveryUnitInASCII pins the value for each unit Duration.String has. It is the same text,
// but for the microsecond: String writes "µs", and the micro sign is no ASCII (RFC 9110 Section 5.5).
func TestResponseTimeSpellsEveryUnitInASCII(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		want string
		d    time.Duration
	}{
		{want: "0s", d: 0},
		{want: "850ns", d: 850 * time.Nanosecond},
		{want: "1us", d: time.Microsecond},
		{want: "4.959us", d: 4959 * time.Nanosecond},
		{want: "999.999us", d: time.Millisecond - time.Nanosecond},
		{want: "-1.5us", d: -1500 * time.Nanosecond},
		{want: "1ms", d: time.Millisecond},
		{want: "1.532ms", d: 1532 * time.Microsecond},
		{want: "2.1s", d: 2100 * time.Millisecond},
		{want: "1h2m3.000004s", d: time.Hour + 2*time.Minute + 3*time.Second + 4*time.Microsecond},
		{want: "2562047h47m16.854775807s", d: 1<<63 - 1},
		{want: "-2562047h47m16.854775808s", d: -1 << 63},
	} {
		t.Run(tc.want, func(t *testing.T) {
			t.Parallel()
			got := string(appendElapsed(nil, tc.d))
			require.Equal(t, tc.want, got)
			require.Equal(t, strings.ReplaceAll(tc.d.String(), "µ", "u"), got, "Duration.String but for the micro sign")

			parsed, err := time.ParseDuration(got)
			require.NoError(t, err)
			require.Equal(t, tc.d, parsed)
		})
	}
}

// TestResponseTimeFormatsOnTheStack guards the one allocation a request pays for the header: the duration is
// formatted in a buffer of the handler's, and only the header value is allocated.
//
// Sequential: testing.AllocsPerRun panics during a parallel test.
func TestResponseTimeFormatsOnTheStack(t *testing.T) {
	var buf [32]byte
	for _, d := range []time.Duration{850, 4959, 1532 * time.Microsecond, time.Hour + time.Nanosecond, -1 << 63} {
		require.Zero(t, testing.AllocsPerRun(100, func() { appendElapsed(buf[:0], d) }), d.String())
	}
}

func TestResponseTimeLeavesTimedOutResponse(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	ctxCh := make(chan fiber.Ctx, 1)
	release := make(chan struct{})
	defer close(release)
	app.Get("/", timeout.New(func(c fiber.Ctx) error {
		<-c.Context().Done()
		ctxCh <- c
		<-release
		c.Set("X-Late", "1")
		return nil
	}, timeout.Config{Timeout: 10 * time.Millisecond}))

	apptest.Expect(t, app, "/", fiber.StatusServiceUnavailable)
	c := <-ctxCh
	require.Empty(t, c.GetRespHeader(fiber.HeaderXResponseTime), "the timed-out handler still owns the response")
}
