package logger

import (
	"bytes"
	"cmp"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/mattn/go-colorable"
	"github.com/stretchr/testify/require"
)

// The colored default format needs ForceColors to be reachable from a test:
// writing to anything but os.Stdout switches colors off. Without it the whole
// fmt.Fprintf branch of defaultLoggerInstance is only touched by benchmarks.
func Test_Logger_DefaultFormat_Colors(t *testing.T) {
	t.Parallel()
	colors := fiber.DefaultColors
	// column is a column of the line: text in color, between the separators.
	column := func(color, text string) string { return "|" + color + text + colors.Reset + "|" }

	for _, tc := range []struct {
		name   string
		method string // defaults to GET
		want   string // the colored column that must appear in the line
		status int    // defaults to 200
	}{
		{name: "status 200", want: column(colors.Green, " 200 ")},
		{name: "status 301", status: fiber.StatusMovedPermanently, want: column(colors.Blue, " 301 ")},
		{name: "status 404", status: fiber.StatusNotFound, want: column(colors.Yellow, " 404 ")},
		{name: "status 500", status: fiber.StatusInternalServerError, want: column(colors.Red, " 500 ")},
		{name: "method GET", want: column(colors.Cyan, " GET     ")},
		{name: "method POST", method: fiber.MethodPost, want: column(colors.Green, " POST    ")},
		{name: "method PUT", method: fiber.MethodPut, want: column(colors.Yellow, " PUT     ")},
		{name: "method DELETE", method: fiber.MethodDelete, want: column(colors.Red, " DELETE  ")},
		{name: "method PATCH", method: fiber.MethodPatch, want: column(colors.White, " PATCH   ")},
		{name: "method HEAD", method: fiber.MethodHead, want: column(colors.Magenta, " HEAD    ")},
		{name: "method OPTIONS", method: fiber.MethodOptions, want: column(colors.Blue, " OPTIONS ")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			status := cmp.Or(tc.status, fiber.StatusOK)
			app, buf := loggerTestApp(t, &Config{ForceColors: true})
			app.All("/", func(c fiber.Ctx) error { return c.SendStatus(status) })

			apptest.Expect(t, app, apptest.Req(cmp.Or(tc.method, fiber.MethodGet), "/"), status)
			require.Contains(t, buf.String(), tc.want)
		})
	}
}

// The colored branch assembles the error suffix itself instead of going
// through the ${error} tag, so it needs its own scrubbing check: a raw CR/LF
// in the error would otherwise forge a second access-log line (#4341).
func Test_Logger_DefaultFormat_ColoredError(t *testing.T) {
	t.Parallel()
	colors := fiber.DefaultColors
	app, buf := loggerTestApp(t, &Config{ForceColors: true})
	app.Get("/", func(fiber.Ctx) error { return errors.New("boom\r\n200 | forged") })

	apptest.Expect(t, app, "/", fiber.StatusInternalServerError)

	out := buf.String()
	require.Contains(t, out, colors.Red+" | boom  200 | forged"+colors.Reset)
	require.Equal(t, 1, strings.Count(out, "\n"), "scrubbed error must stay on one line")
}

// beforeHandlerFunc decides whether stdout keeps its escape sequences. Nothing
// pinned that choice so far, and the env overrides are what users reach for in
// CI logs.
//
// No t.Parallel() here or in the subtests: t.Setenv rejects both, and the env
// is what is under test. Same as prefork_test.go and middleware/envvar.
// conventions:ignore parallel: calls t.Setenv
func Test_beforeHandlerFunc_StdoutColorSelection(t *testing.T) {
	stdoutCfg := func() *Config { return &Config{Stream: os.Stdout, areColorsEnabled: true} }
	isPlain := func(w io.Writer) bool {
		_, ok := w.(*colorable.NonColorable)
		return ok
	}

	for _, tc := range []struct {
		name        string
		term        string
		noColor     string
		forceColors bool
		wantPlain   bool
	}{
		{name: "NO_COLOR strips colors", term: "xterm", noColor: "1", wantPlain: true},
		{name: "dumb terminal strips colors", term: "dumb", noColor: "", wantPlain: true},
		{name: "ForceColors overrides both", term: "dumb", noColor: "1", forceColors: true, wantPlain: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TERM", tc.term)
			t.Setenv("NO_COLOR", tc.noColor)

			cfg := stdoutCfg()
			cfg.ForceColors = tc.forceColors
			beforeHandlerFunc(cfg)
			require.Equal(t, tc.wantPlain, isPlain(cfg.Stream))
		})
	}

	t.Run("custom stream is left alone", func(t *testing.T) {
		t.Setenv("NO_COLOR", "1")

		buf := bytes.NewBuffer(nil)
		cfg := &Config{Stream: buf, areColorsEnabled: true}
		beforeHandlerFunc(cfg)
		require.Same(t, buf, cfg.Stream)
	})

	t.Run("colors disabled still strips colors on stdout", func(t *testing.T) {
		t.Setenv("TERM", "xterm")
		t.Setenv("NO_COLOR", "1")
		cfg := stdoutCfg()
		cfg.areColorsEnabled = false
		beforeHandlerFunc(cfg)
		require.True(t, isPlain(cfg.Stream))
	})

	t.Run("copied config with colors disabled strips colors on stdout", func(t *testing.T) {
		t.Setenv("TERM", "dumb")
		t.Setenv("NO_COLOR", "1")
		cfg := ConfigDefault
		cfg.DisableColors = true
		cfg.Format = "${red}${status}${reset} ${path}\n"
		cfg = configDefault(cfg)
		require.False(t, cfg.areColorsEnabled)
		beforeHandlerFunc(&cfg)
		require.True(t, isPlain(cfg.Stream))
	})

	t.Run("nil config", func(t *testing.T) { require.NotPanics(t, func() { beforeHandlerFunc(nil) }) })
}

// A Config copied from ConfigDefault carries the unexported color flag, so
// DisableColors and a custom stream must still turn colors off.
func Test_Logger_ColorsOffForConfigDefaultCopy(t *testing.T) {
	t.Parallel()
	colors := fiber.DefaultColors

	for _, tc := range []struct {
		edit func(*Config)
		name string
	}{
		{name: "custom stream", edit: func(cfg *Config) { cfg.Stream = &bytes.Buffer{} }},
		{name: "DisableColors", edit: func(cfg *Config) { cfg.DisableColors = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := ConfigDefault
			tc.edit(&cfg)
			require.False(t, configDefault(cfg).areColorsEnabled)
		})
	}

	t.Run("custom stream output", func(t *testing.T) {
		t.Parallel()
		cfg := ConfigDefault
		app, buf := loggerTestApp(t, &cfg)
		app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
		apptest.Expect(t, app, "/", fiber.StatusOK)
		require.Contains(t, buf.String(), "| 200 |")
		require.NotContains(t, buf.String(), colors.Green)
	})
}

// uncomparableWriter is a writer whose type cannot be compared with ==.
type uncomparableWriter func(p []byte) (int, error)

func (w uncomparableWriter) Write(p []byte) (int, error) { return w(p) }

// conventions:ignore parallel: changes ConfigDefault, which every other test of the package reads
func Test_Logger_ColorsFollowChangedConfigDefault(t *testing.T) {
	original := ConfigDefault
	t.Cleanup(func() { ConfigDefault = original })
	discard := func(cfg *Config) { cfg.Stream = io.Discard }

	for _, tc := range []struct {
		edit func(cfg *Config)
		name string
		cfg  []Config
		want bool
	}{
		{name: "stream", edit: discard},
		{name: "stream, with a config", edit: discard, cfg: []Config{{TimeZone: "UTC"}}},
		{name: "stream, with a config for stdout", edit: discard, cfg: []Config{{Stream: os.Stdout}}, want: true},
		{name: "uncomparable stream, with a config", edit: func(cfg *Config) {
			cfg.Stream = uncomparableWriter(io.Discard.Write)
		}, cfg: []Config{{TimeZone: "UTC"}}},
		{name: "DisableColors", edit: func(cfg *Config) { cfg.DisableColors = true }},
		{name: "ForceColors", edit: func(cfg *Config) { cfg.Stream, cfg.ForceColors = io.Discard, true }, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ConfigDefault = original
			tc.edit(&ConfigDefault)
			require.NotPanics(t, func() { require.Equal(t, tc.want, configDefault(tc.cfg...).areColorsEnabled) })
		})
	}
}
