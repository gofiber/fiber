package encryptcookie

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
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
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/timeout"
)

// newApp returns an app that serves handler at GET / behind New(cfg).
func newApp(cfg Config, handler fiber.Handler) *fiber.App {
	app := fiber.New()
	app.Use(New(cfg))
	app.Get("/", handler)
	return app
}

// roundTripApp returns an app behind New(cfg) whose GET / answers "value="
// followed by the request cookie "test", and whose POST / sets that cookie.
func roundTripApp(cfg Config) *fiber.App {
	app := newApp(cfg, func(c fiber.Ctx) error { return c.SendString("value=" + c.Cookies("test")) })
	app.Post("/", setTestCookie)
	return app
}

// setTestCookie sets the response cookie "test" to "SomeThing".
func setTestCookie(c fiber.Ctx) error {
	c.Cookie(&fiber.Cookie{Name: "test", Value: "SomeThing"})
	return nil
}

// setTwoCookies sets the response cookies "test1" and "test2" to "SomeThing".
func setTwoCookies(c fiber.Ctx) error {
	c.Cookie(&fiber.Cookie{Name: "test1", Value: "SomeThing"})
	c.Cookie(&fiber.Cookie{Name: "test2", Value: "SomeThing"})
	return nil
}

// base64Config is a Config whose Encryptor and Decryptor only base64-encode and decode.
func base64Config(key string) Config {
	return Config{
		Key: key,
		Encryptor: func(_, decryptedString, _ string) (string, error) {
			return base64.StdEncoding.EncodeToString([]byte(decryptedString)), nil
		},
		Decryptor: func(_, encryptedString, _ string) (string, error) {
			decodedBytes, err := base64.StdEncoding.DecodeString(encryptedString)
			return string(decodedBytes), err
		},
	}
}

// serve runs a method request carrying cookies, given as name and value
// pairs, through h and fails unless it is answered with 200.
func serve(tb testing.TB, h fasthttp.RequestHandler, method string, cookies ...string) *fasthttp.RequestCtx {
	tb.Helper()
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(method)
	for name, value := range apptest.Pairs(cookies) {
		ctx.Request.Header.SetCookie(name, value)
	}
	h(ctx)
	require.Equal(tb, 200, ctx.Response.StatusCode())
	return ctx
}

// responseCookie returns the response cookie name, failing if it is missing.
func responseCookie(tb testing.TB, ctx *fasthttp.RequestCtx, name string) *fasthttp.Cookie {
	tb.Helper()
	cookie := &fasthttp.Cookie{}
	cookie.SetKey(name)
	require.True(tb, ctx.Response.Header.Cookie(cookie), "Get cookie value")
	return cookie
}

func Test_Middleware_Panics(t *testing.T) {
	t.Parallel()
	t.Run("Empty Key", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		require.Panics(t, func() { app.Use(New(Config{Key: ""})) })
	})

	t.Run("Invalid Key", func(t *testing.T) {
		t.Parallel()
		require.Panics(t, func() { GenerateKey(11) })
	})
}

func Test_Middleware_InvalidKeys(t *testing.T) {
	t.Parallel()
	operations := []struct {
		run  func(name, value, key string) (string, error)
		name string
	}{{name: "encrypt", run: EncryptCookie}, {name: "decrypt", run: DecryptCookie}}

	for _, length := range []int{11, 25, 60} {
		for _, op := range operations {
			t.Run(strconv.Itoa(length)+"_length_"+op.name, func(t *testing.T) {
				t.Parallel()
				key := make([]byte, length)
				_, err := rand.Read(key)
				require.NoError(t, err)

				_, err = op.run("test", "SomeThing", base64.StdEncoding.EncodeToString(key))
				require.Error(t, err)
			})
		}
	}
}

func Test_Middleware_InvalidBase64(t *testing.T) {
	t.Parallel()
	invalidBase64 := "invalid-base64-string-!@#"

	tests := []struct {
		run   func(name, value, key string) (string, error)
		name  string
		value string
		key   string
		want  string
	}{
		{name: "encryptor", run: EncryptCookie, value: "SomeText", key: invalidBase64, want: "failed to base64-decode key"},
		{name: "decryptor_key", run: DecryptCookie, value: "SomeText", key: invalidBase64, want: "failed to base64-decode key"},
		{name: "decryptor_value", run: DecryptCookie, value: invalidBase64, key: GenerateKey(32), want: "failed to base64-decode value"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := tt.run("test", tt.value, tt.key)
			require.Error(t, err)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func Test_DecryptCookie_InvalidEncryptedValue(t *testing.T) {
	t.Parallel()
	key := GenerateKey(32)
	// the decoded value is shorter than the GCM nonce size, so decryption should fail immediately
	shortValue := base64.StdEncoding.EncodeToString([]byte("short"))

	_, err := DecryptCookie("session", shortValue, key)
	require.ErrorIs(t, err, ErrInvalidEncryptedValue)
}

// Test_Middleware_EncryptionError covers an Encryptor that fails on the cookie
// "test": every encrypted response cookie is dropped, and the error handler
// receives the encryption error joined to the error the handler returned.
func Test_Middleware_EncryptionError(t *testing.T) {
	t.Parallel()
	encryptErr := errors.New("encrypt failed")
	downstreamErr := errors.New("downstream failed")

	for _, tc := range []struct {
		handler fiber.Handler
		name    string
		want    []error
	}{
		{name: "propagates", want: []error{encryptErr}, handler: func(c fiber.Ctx) error {
			c.Cookie(&fiber.Cookie{Name: "test", Value: "value"})
			c.Cookie(&fiber.Cookie{Name: "test2", Value: "value2"})
			return nil
		}},
		{name: "does not mask next error", want: []error{downstreamErr, encryptErr}, handler: func(c fiber.Ctx) error {
			c.Cookie(&fiber.Cookie{Name: "test", Value: "value"})
			return downstreamErr
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var captured error
			app := fiber.New(fiber.Config{
				ErrorHandler: func(c fiber.Ctx, err error) error {
					captured = err
					return c.Status(fiber.StatusTeapot).SendString("encryption error")
				},
			})
			app.Use(New(Config{
				Key: GenerateKey(32),
				Encryptor: func(name, value, _ string) (string, error) {
					if name == "test" {
						return "", encryptErr
					}
					return value, nil
				},
			}))
			app.Get("/", tc.handler)

			resp := apptest.Expect(t, app, "/", fiber.StatusTeapot)
			for _, want := range tc.want {
				require.ErrorIs(t, captured, want)
			}
			require.Empty(t, resp.Header.Values(fiber.HeaderSetCookie))
		})
	}
}

func Test_Middleware_Encrypt_Cookie(t *testing.T) {
	t.Parallel()
	testKey := GenerateKey(32)
	h := roundTripApp(Config{Key: testKey}).Handler()

	// Without a cookie, and with one that does not decrypt, the handler sees none.
	ctx := serve(t, h, fiber.MethodGet)
	require.Equal(t, "value=", string(ctx.Response.Body()))
	ctx = serve(t, h, fiber.MethodGet, "test", "Invalid")
	require.Equal(t, "value=", string(ctx.Response.Body()))
	ctx.Request.Header.SetCookie("test", "ixQURE2XOyZUs0WAOh2ehjWcP7oZb07JvnhWOsmeNUhPsj4+RyI=")
	h(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode())
	require.Equal(t, "value=", string(ctx.Response.Body()))

	encryptedCookie := responseCookie(t, serve(t, h, fiber.MethodPost), "test")
	decryptedCookieValue, err := DecryptCookie("test", string(encryptedCookie.Value()), testKey)
	require.NoError(t, err)
	require.Equal(t, "SomeThing", decryptedCookieValue)

	ctx = serve(t, h, fiber.MethodGet, "test", string(encryptedCookie.Value()))
	require.Equal(t, "value=SomeThing", string(ctx.Response.Body()))
}

func Test_EncryptCookie_Rejects_Swapped_Names(t *testing.T) {
	t.Parallel()
	testKey := GenerateKey(32)

	encryptedValue, err := EncryptCookie("cookieA", "ValueA", testKey)
	require.NoError(t, err)

	decryptedValue, err := DecryptCookie("cookieA", encryptedValue, testKey)
	require.NoError(t, err)
	require.Equal(t, "ValueA", decryptedValue)

	_, err = DecryptCookie("cookieB", encryptedValue, testKey)
	require.Error(t, err)
	require.ErrorContains(t, err, "failed to decrypt ciphertext")
}

// Flash messages and old input travel in a cookie Fiber reads before the handlers run, when it is still encrypted.
func Test_Middleware_FlashMessages(t *testing.T) {
	t.Parallel()
	key := GenerateKey(32)
	sender := newApp(Config{Key: key}, func(c fiber.Ctx) error { return c.Redirect().With("status", "saved").WithInput().To("/") })
	resp := apptest.Expect(t, sender, "/?name=tom", fiber.StatusSeeOther)
	require.Len(t, resp.Cookies(), 1)
	encrypted := resp.Cookies()[0].Value
	// The ErrorHandler runs after encryptcookie, so a message set there is sent like this.
	plain, err := DecryptCookie(fiber.FlashCookieName, encrypted, key)
	require.NoError(t, err)

	want := `{"messages":[{"Key":"status","Value":"saved","Level":0}],"input":[{"Key":"name","Value":"tom"}]}`
	read := func(c fiber.Ctx, r *fiber.Redirect) error {
		return c.JSON(fiber.Map{"messages": r.Messages(), "input": r.OldInputs()})
	}
	for name, register := range map[string]func(app *fiber.App){
		"behind the middleware": func(app *fiber.App) {
			app.Use(New(Config{Key: key}))
			app.Get("/", func(c fiber.Ctx) error { return read(c, c.Redirect()) })
		},
		"with a Redirect from in front of it": func(app *fiber.App) {
			app.Use(func(c fiber.Ctx) error {
				c.Locals("redirect", c.Redirect())
				return c.Next()
			}, New(Config{Key: key}))
			app.Get("/", func(c fiber.Ctx) error { return read(c, fiber.Locals[*fiber.Redirect](c, "redirect")) })
		},
		"by a handler that ran in front of it": func(app *fiber.App) {
			app.Use("/secure", New(Config{Key: key}))
			app.Get("/*", func(c fiber.Ctx) error {
				if c.Path() == "/" {
					c.Redirect().OldInput("name")
					c.Path("/secure")
					return c.RestartRouting()
				}
				return read(c, c.Redirect())
			})
		},
		"by a handler that Next runs again": func(app *fiber.App) {
			app.Get("/", func(c fiber.Ctx) error {
				c.Redirect().OldInput("name")
				if fiber.Locals[bool](c, "again") {
					return read(c, c.Redirect())
				}
				c.Locals("again", true)
				c.Method(fiber.MethodPost)
				return c.Next()
			})
			app.Post("/", New(Config{Key: key}), func(c fiber.Ctx) error {
				c.Method(fiber.MethodGet)
				return c.Next()
			})
		},
		"by a handler that ran another app with it": func(app *fiber.App) {
			inner := fiber.New()
			inner.Use(New(Config{Key: key}), func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
			app.Get("/", func(c fiber.Ctx) error {
				c.Redirect().OldInput("name")
				inner.Handler()(c.RequestCtx())
				return read(c, c.Redirect())
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			register(app)
			h := app.Handler()
			for cookie, body := range map[string]string{encrypted: want, plain: `{"messages":null,"input":null}`} {
				ctx := serve(t, h, fiber.MethodGet, fiber.FlashCookieName, cookie)
				require.JSONEq(t, body, string(ctx.Response.Body()))
				require.Contains(t, string(ctx.Response.Header.Peek(fiber.HeaderSetCookie)), "max-age=0", "the cookie must be expired")
			}
		})
	}
}

// With DisableFlashMessages on, a flash cookie is neither set, read nor expired, also once it has been decrypted.
func Test_Middleware_FlashMessages_Disabled(t *testing.T) {
	t.Parallel()
	key := GenerateKey(32)
	redirect := func(c fiber.Ctx) error { return c.Redirect().With("status", "saved").WithInput().To("/") }
	sender := newApp(Config{Key: key}, redirect)
	resp := apptest.Expect(t, sender, "/?name=tom", fiber.StatusSeeOther)
	require.Len(t, resp.Cookies(), 1)
	encrypted := resp.Cookies()[0].Value

	app := fiber.New(fiber.Config{DisableFlashMessages: true})
	app.Use(New(Config{Key: key}))
	app.Get("/", func(c fiber.Ctx) error {
		return c.JSON(fiber.Map{
			"decrypted": c.Cookies(fiber.FlashCookieName) != "", "messages": c.Redirect().Messages(), "input": c.Redirect().OldInputs(),
		})
	})
	app.Get("/redirect", redirect)

	require.Empty(t, apptest.Expect(t, app, "/redirect?name=tom", fiber.StatusSeeOther).Cookies())
	ctx := serve(t, app.Handler(), fiber.MethodGet, fiber.FlashCookieName, encrypted)
	require.JSONEq(t, `{"decrypted":true,"messages":null,"input":null}`, string(ctx.Response.Body()))
	require.Empty(t, ctx.Response.Header.Peek(fiber.HeaderSetCookie))
}

func Test_Encrypt_Cookie_Next(t *testing.T) {
	t.Parallel()
	app := newApp(Config{Key: GenerateKey(32), Next: func(_ fiber.Ctx) bool { return true }}, setTestCookie)

	resp := apptest.Do(t, app, "/")
	require.Equal(t, "SomeThing", resp.Cookies()[0].Value)
}

func Test_Encrypt_Cookie_Except(t *testing.T) {
	t.Parallel()
	testKey := GenerateKey(32)
	ctx := serve(t, newApp(Config{Key: testKey, Except: []string{"test1"}}, setTwoCookies).Handler(), fiber.MethodGet)

	require.Equal(t, "SomeThing", string(responseCookie(t, ctx, "test1").Value()))

	decryptedCookieValue, err := DecryptCookie("test2", string(responseCookie(t, ctx, "test2").Value()), testKey)
	require.NoError(t, err)
	require.Equal(t, "SomeThing", decryptedCookieValue)
}

func Test_Encrypt_Cookie_Custom_Encryptor(t *testing.T) {
	t.Parallel()
	h := roundTripApp(base64Config(GenerateKey(32))).Handler()

	encryptedCookie := responseCookie(t, serve(t, h, fiber.MethodPost), "test")
	decodedBytes, err := base64.StdEncoding.DecodeString(string(encryptedCookie.Value()))
	require.NoError(t, err)
	require.Equal(t, "SomeThing", string(decodedBytes))

	ctx := serve(t, h, fiber.MethodGet, "test", string(encryptedCookie.Value()))
	require.Equal(t, "value=SomeThing", string(ctx.Response.Body()))
}

// conventions:ignore parallel: mutates ConfigDefault, which other tests read.
func Test_Middleware_ConfigDefaultCallbacks(t *testing.T) {
	saved := ConfigDefault
	t.Cleanup(func() { ConfigDefault = saved })
	key := GenerateKey(32)
	encrypted, err := EncryptCookie("test", "SomeThing", key)
	require.NoError(t, err)

	for _, tc := range []struct {
		name                             string
		customEncryptor, customDecryptor bool
		noConfig, explicitCallbacks      bool
	}{
		{name: "both defaults customized", customEncryptor: true, customDecryptor: true},
		{name: "encryptor default customized", customEncryptor: true},
		{name: "decryptor default customized", customDecryptor: true},
		{name: "no config", customEncryptor: true, customDecryptor: true, noConfig: true},
		{name: "explicit callbacks win", customEncryptor: true, customDecryptor: true, explicitCallbacks: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ConfigDefault = saved
			ConfigDefault.Key = key
			if tc.customEncryptor {
				ConfigDefault.Encryptor = func(_, _, _ string) (string, error) { return "default-encrypted", nil }
			}
			if tc.customDecryptor {
				ConfigDefault.Decryptor = func(_, _, _ string) (string, error) { return "default-decrypted", nil }
			}

			configs := []Config{{Key: key}}
			if tc.noConfig {
				configs = nil
			} else if tc.explicitCallbacks {
				configs[0].Encryptor, configs[0].Decryptor = EncryptCookie, DecryptCookie
			}
			app := fiber.New()
			app.Use(New(configs...))
			app.Get("/", func(c fiber.Ctx) error { return c.SendString("value=" + c.Cookies("test")) })
			app.Post("/", setTestCookie)

			resp := apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/"), fiber.StatusOK)
			require.Len(t, resp.Cookies(), 1)
			got := resp.Cookies()[0].Value
			if tc.customEncryptor && !tc.explicitCallbacks {
				require.Equal(t, "default-encrypted", got)
			} else {
				value, decErr := DecryptCookie("test", got, key)
				require.NoError(t, decErr)
				require.Equal(t, "SomeThing", value)
			}
			want := "value=SomeThing"
			if tc.customDecryptor && !tc.explicitCallbacks {
				want = "value=default-decrypted"
			}
			apptest.ExpectBody(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderCookie, "test="+encrypted)),
				fiber.StatusOK, want)
		})
	}
}

// generateKeyLengths are the key lengths GenerateKey accepts.
var generateKeyLengths = []int{16, 24, 32}

func Test_GenerateKey(t *testing.T) {
	t.Parallel()
	for _, length := range generateKeyLengths {
		t.Run(strconv.Itoa(length)+"_length", func(t *testing.T) {
			t.Parallel()
			decodedKey, err := base64.StdEncoding.DecodeString(GenerateKey(length))
			require.NoError(t, err)
			require.Len(t, decodedKey, length)
		})
	}

	t.Run("Invalid Length", func(t *testing.T) {
		t.Parallel()
		require.Panics(t, func() { GenerateKey(10) })
		require.Panics(t, func() { GenerateKey(20) })
	})
}

func Benchmark_Middleware_Encrypt_Cookie(b *testing.B) {
	h := roundTripApp(Config{Key: GenerateKey(32)}).Handler()

	b.Run("Empty Cookie", func(b *testing.B) {
		for b.Loop() {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fiber.MethodGet)
			h(ctx)
		}
	})

	b.Run("Invalid Cookie", func(b *testing.B) {
		for b.Loop() {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fiber.MethodGet)
			ctx.Request.Header.SetCookie("test", "Invalid")
			h(ctx)
		}
	})

	b.Run("Valid Cookie", func(b *testing.B) {
		for b.Loop() {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fiber.MethodPost)
			h(ctx)
		}
	})
}

func Benchmark_Encrypt_Cookie_Next(b *testing.B) {
	h := newApp(Config{Key: GenerateKey(32), Next: func(_ fiber.Ctx) bool { return true }}, setTestCookie).Handler()

	b.Run("Encrypt Cookie Next", func(b *testing.B) {
		for b.Loop() {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fiber.MethodGet)
			ctx.Request.SetRequestURI("/")
			h(ctx)
		}
	})
}

func Benchmark_Encrypt_Cookie_Except(b *testing.B) {
	h := newApp(Config{Key: GenerateKey(32), Except: []string{"test1"}}, setTwoCookies).Handler()

	b.Run("Encrypt Cookie Except", func(b *testing.B) {
		for b.Loop() {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fiber.MethodGet)
			h(ctx)
		}
	})
}

func Benchmark_Encrypt_Cookie_Custom_Encryptor(b *testing.B) {
	h := roundTripApp(base64Config(GenerateKey(32))).Handler()

	b.Run("Custom Encryptor Post", func(b *testing.B) {
		for b.Loop() {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fiber.MethodPost)
			h(ctx)
		}
	})

	b.Run("Custom Encryptor Get", func(b *testing.B) {
		encryptedCookie := responseCookie(b, serve(b, h, fiber.MethodPost), "test")

		for b.Loop() {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fiber.MethodGet)
			ctx.Request.Header.SetCookie("test", string(encryptedCookie.Value()))
			h(ctx)
		}
	})
}

func Benchmark_Middleware_Encrypt_Cookie_Parallel(b *testing.B) {
	h := roundTripApp(Config{Key: GenerateKey(32)}).Handler()

	b.Run("Empty Cookie Parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				ctx := &fasthttp.RequestCtx{}
				ctx.Request.Header.SetMethod(fiber.MethodGet)
				h(ctx)
			}
		})
	})

	b.Run("Invalid Cookie Parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				ctx := &fasthttp.RequestCtx{}
				ctx.Request.Header.SetMethod(fiber.MethodGet)
				ctx.Request.Header.SetCookie("test", "Invalid")
				h(ctx)
			}
		})
	})

	b.Run("Valid Cookie Parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				ctx := &fasthttp.RequestCtx{}
				ctx.Request.Header.SetMethod(fiber.MethodPost)
				h(ctx)
			}
		})
	})
}

func Benchmark_Encrypt_Cookie_Next_Parallel(b *testing.B) {
	h := newApp(Config{Key: GenerateKey(32), Next: func(_ fiber.Ctx) bool { return true }}, setTestCookie).Handler()
	b.ReportAllocs()
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fiber.MethodGet)
			ctx.Request.SetRequestURI("/")
			h(ctx)
		}
	})
}

func Benchmark_Encrypt_Cookie_Except_Parallel(b *testing.B) {
	h := newApp(Config{Key: GenerateKey(32), Except: []string{"test1"}}, setTwoCookies).Handler()
	b.ReportAllocs()
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fiber.MethodGet)
			h(ctx)
		}
	})
}

func Benchmark_Encrypt_Cookie_Custom_Encryptor_Parallel(b *testing.B) {
	h := roundTripApp(base64Config(GenerateKey(32))).Handler()
	b.ReportAllocs()
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		encryptedCookie := responseCookie(b, serve(b, h, fiber.MethodPost), "test")

		b.ResetTimer()
		for pb.Next() {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fiber.MethodGet)
			ctx.Request.Header.SetCookie("test", string(encryptedCookie.Value()))
			h(ctx)
		}
	})
}

func Benchmark_GenerateKey(b *testing.B) {
	for _, length := range generateKeyLengths {
		b.Run(strconv.Itoa(length), func(b *testing.B) {
			for b.Loop() {
				GenerateKey(length)
			}
		})
	}
}

func Benchmark_GenerateKey_Parallel(b *testing.B) {
	for _, length := range generateKeyLengths {
		b.Run(strconv.Itoa(length), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					GenerateKey(length)
				}
			})
		})
	}
}

// Test_Middleware_Mixed_Valid_Invalid_Cookies tests that the middleware correctly handles
// a mix of valid and invalid cookies during iteration
func Test_Middleware_Mixed_Valid_Invalid_Cookies(t *testing.T) {
	t.Parallel()
	testKey := GenerateKey(32)
	h := newApp(Config{Key: testKey}, func(c fiber.Ctx) error {
		return c.SendString("valid1=" + c.Cookies("valid1") + ",valid2=" + c.Cookies("valid2") +
			",invalid=" + c.Cookies("invalid"))
	}).Handler()

	encryptedValue1, err := EncryptCookie("valid1", "value1", testKey)
	require.NoError(t, err)
	encryptedValue2, err := EncryptCookie("valid2", "value2", testKey)
	require.NoError(t, err)

	ctx := serve(t, h, fiber.MethodGet,
		"valid1", encryptedValue1, "invalid", "thisisnotvalid", "valid2", encryptedValue2)
	require.Equal(t, "valid1=value1,valid2=value2,invalid=", string(ctx.Response.Body()))

	// The invalid cookie was deleted but the valid ones remain.
	require.NotEmpty(t, ctx.Request.Header.Cookie("valid1"))
	require.Empty(t, ctx.Request.Header.Cookie("invalid"))
	require.NotEmpty(t, ctx.Request.Header.Cookie("valid2"))
}

// Test_Middleware_Drops_Unread_Cookies pins that a cookie fasthttp does not read, one whose value holds a quote or a
// backslash, is removed like any other that does not decrypt. The line it came on would show it to a handler that reads
// the Cookie header, and to an upstream.
func Test_Middleware_Drops_Unread_Cookies(t *testing.T) {
	t.Parallel()
	app := newApp(Config{Key: GenerateKey(32), Except: []string{"theme"}}, func(c fiber.Ctx) error {
		return c.SendString(c.Get(fiber.HeaderCookie))
	})
	for sent, want := range map[string]string{
		`session="a\"b"`:               "",
		`session=a\b`:                  "",
		`theme=dark; session="a\"b"`:   "theme=dark",
		`session=plain; session="a\"b`: "",
	} {
		req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderCookie, sent))
		apptest.ExpectBody(t, app, req, fiber.StatusOK, want)
	}
}

// Test_Middleware_Drops_Unread_Cookies_AsSent is the same for a Cookie line whose name the app keeps as sent.
func Test_Middleware_Drops_Unread_Cookies_AsSent(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
	app.Use(New(Config{Key: GenerateKey(32), Except: []string{"theme"}}))
	app.Get("/", func(c fiber.Ctx) error {
		var lines []string
		for name, value := range c.Request().Header.All() {
			if strings.EqualFold(string(name), fiber.HeaderCookie) {
				lines = append(lines, string(value))
			}
		}
		return c.SendString(strings.Join(lines, "|"))
	})
	for _, tc := range []struct {
		header http.Header
		want   string
	}{
		{header: http.Header{"cookie": {`session=a\b`}}},
		{header: http.Header{"Cookie": {"theme=dark"}, "cookie": {`session=a\b`}}, want: "theme=dark"},
	} {
		req := apptest.Req(fiber.MethodGet, "/")
		req.Header = tc.header
		apptest.ExpectBody(t, app, req, fiber.StatusOK, tc.want)
	}
}

// Test_Middleware_Duplicate_Cookie_Names covers a Cookie header that carries
// the same name more than once (RFC 6265 Section 5.4). The handler must see
// one entry per name holding the first value that decrypts, as c.Cookies
// returns the first plaintext cookie of a name, whatever else the header
// carries.
func Test_Middleware_Duplicate_Cookie_Names(t *testing.T) {
	t.Parallel()
	testKey := GenerateKey(32)
	// encrypted returns the cookie name holding value, encrypted, as a Cookie header entry.
	encrypted := func(name, value string) string {
		sealed, err := EncryptCookie(name, value, testKey)
		require.NoError(t, err)
		return name + "=" + sealed
	}
	echo := func(c fiber.Ctx) error { return c.SendString("value=" + c.Cookies("test")) }

	// request runs cookieHeader through app and returns the body and the
	// request cookies as the handler saw them, in header order.
	request := func(t *testing.T, app *fiber.App, cookieHeader string) (string, []string) {
		t.Helper()
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(fiber.MethodGet)
		ctx.Request.Header.Set(fiber.HeaderCookie, cookieHeader)
		app.Handler()(ctx)
		require.Equal(t, fiber.StatusOK, ctx.Response.StatusCode())
		cookies := make([]string, 0, 4)
		for key, value := range ctx.Request.Header.Cookies() {
			cookies = append(cookies, string(key)+"="+string(value))
		}
		return string(ctx.Response.Body()), cookies
	}

	t.Run("without middleware the first cookie wins", func(t *testing.T) {
		t.Parallel()
		app := fiber.New()
		app.Get("/", echo)
		body, _ := request(t, app, "test=first; test=second")
		require.Equal(t, "value=first", body)
	})

	first, second, third := encrypted("test", "first"), encrypted("test", "second"), encrypted("test", "third")
	something, victim := encrypted("test", "SomeThing"), encrypted("test", "victim")
	for _, tc := range []struct {
		name, header, body string
		cookies            string // the request cookies the handler saw, in header order
	}{
		{"both decrypt: first wins, one entry remains", first + "; " + second, "value=first", "test=first"},
		{"first decrypts, second does not", something + "; test=not-encrypted", "value=SomeThing", "test=SomeThing"},
		{"first does not decrypt: next one that does wins", "test=garbage; " + second, "value=second", "test=second"},
		{
			"first does not decrypt: the next one wins over a third",
			"test=garbage; " + second + "; " + third, "value=second", "test=second",
		},
		{"none decrypt: the name is removed", "test=junk; test=more-junk", "value=", ""},
		// DelCookie swaps the last entry into the hole, so a failed cookie of
		// another name used to move an unprocessed duplicate to the front.
		{
			"deleting another name keeps the first value",
			"junk=invalid; " + victim + "; test=attacker", "value=victim", "test=victim",
		},
		{"deleting a name between duplicates", victim + "; junk=invalid; test=attacker", "value=victim", "test=victim"},
		{
			"deleting two names before duplicates",
			"junk=invalid; other=invalid; " + victim + "; test=attacker; test=more", "value=victim", "test=victim",
		},
		{
			"order of other names is preserved",
			encrypted("a", "1") + "; junk=invalid; " + first + "; " + encrypted("b", "2") + "; test=junk",
			"value=first", "a=1; test=first; b=2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body, cookies := request(t, newApp(Config{Key: testKey}, echo), tc.header)
			require.Equal(t, tc.body, body, tc.header)
			require.Equal(t, tc.cookies, strings.Join(cookies, "; "), tc.header)
		})
	}

	t.Run("excepted values survive a rebuild unchanged", func(t *testing.T) {
		t.Parallel()
		// A quoted value, or one an earlier handler set, is not expressible
		// through the wire parser; the rebuild must store it as it was.
		app := fiber.New()
		app.Use(func(c fiber.Ctx) error {
			c.Request().Header.SetCookie("set", `a"b\c`)
			return c.Next()
		})
		app.Use(New(Config{Key: testKey, Except: []string{"set", "quoted"}}))
		app.Get("/", func(c fiber.Ctx) error { return c.SendString(c.Cookies("set") + "|" + c.Cookies("quoted")) })

		run := func(cookieHeader string) string {
			body, _ := request(t, app, cookieHeader)
			return body
		}

		inPlace := run(`quoted=" a "`)
		require.True(t, strings.HasPrefix(inPlace, `a"b\c|`), inPlace)
		require.Equal(t, inPlace, run(`quoted=" a "; junk=invalid`))
		require.Equal(t, inPlace, run(`junk=invalid; quoted=" a "`))
	})

	t.Run("excepted duplicates are left alone", func(t *testing.T) {
		t.Parallel()
		except := Config{Key: testKey, Except: []string{"test"}}
		body, cookies := request(t, newApp(except, echo), "test=first; test=second")
		require.Equal(t, "value=first", body)
		require.Equal(t, []string{"test=first", "test=second"}, cookies)

		// Also when another cookie forces the header to be rebuilt.
		body, cookies = request(t, newApp(except, echo), "test=first; junk=invalid; test=second")
		require.Equal(t, "value=first", body)
		require.Equal(t, []string{"test=first", "test=second"}, cookies)
	})
}

func Test_Middleware_Encrypts_Every_SetCookie_Line(t *testing.T) {
	t.Parallel()
	testKey := GenerateKey(32)

	type line struct{ value, attributes string }
	for _, tc := range []struct {
		cookie *fiber.Cookie // set first, as c.Cookie writes it
		name   string
		add    string // a Set-Cookie line added as it is
		cname  string
		want   []line
	}{
		{
			name:   "one name at two paths",
			cookie: &fiber.Cookie{Name: "token", Path: "/app", MaxAge: -1},
			add:    "token=SomeThing; Path=/; HttpOnly",
			cname:  "token",
			want:   []line{{"", "; max-age=0; path=/app; SameSite=Lax"}, {"SomeThing", "; Path=/; HttpOnly"}},
		},
		{
			name:  "a quoted value with a backslash",
			add:   `token="Some\054Thing"; HttpOnly`,
			cname: "token",
			want:  []line{{`Some\054Thing`, "; HttpOnly"}},
		},
		{
			name:   "a percent-encoded path",
			cookie: &fiber.Cookie{Name: "token", Value: "SomeThing", Path: "/caf%C3%A9", HTTPOnly: true, Secure: true},
			cname:  "token",
			want:   []line{{"SomeThing", "; path=/café; HttpOnly; secure; SameSite=Lax"}},
		},
		{
			name:  "an attribute fasthttp does not know",
			add:   "token=SomeThing; Path=/; Priority=High",
			cname: "token",
			want:  []line{{"SomeThing", "; Path=/; Priority=High"}},
		},
		{
			name:  "spaces around name and value",
			add:   "token = SomeThing ; Path=/",
			cname: "token",
			want:  []line{{"SomeThing", "; Path=/"}},
		},
		{name: "a value with no name", add: "SomeThing; Path=/", want: []line{{"SomeThing", "; Path=/"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := newApp(Config{Key: testKey}, func(c fiber.Ctx) error {
				if tc.cookie != nil {
					c.Cookie(tc.cookie)
				}
				if tc.add != "" {
					c.Add(fiber.HeaderSetCookie, tc.add)
				}
				return nil
			})

			lines := apptest.Expect(t, app, "/", fiber.StatusOK).Header.Values(fiber.HeaderSetCookie)
			require.Len(t, lines, len(tc.want))

			for i, l := range lines {
				encrypted, found := strings.CutPrefix(l, tc.cname+"=")
				require.True(t, found, l)
				encrypted, found = strings.CutSuffix(encrypted, tc.want[i].attributes)
				require.True(t, found, l)

				value, err := DecryptCookie(tc.cname, encrypted, testKey)
				require.NoError(t, err, l)
				require.Equal(t, tc.want[i].value, value)
			}
		})
	}
}

func Test_Middleware_EncryptionError_Removes_Every_SetCookie_Line(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		fail   func() error
		finish fiber.Handler
	}{
		"return": {fail: func() error { return errors.New("boom") }, finish: func(fiber.Ctx) error { return nil }},
		// End sends nothing then, so that the ErrorHandler can answer.
		"End":          {fail: func() error { return errors.New("boom") }, finish: fiber.Ctx.End},
		"panic":        {fail: func() error { panic("boom") }, finish: func(fiber.Ctx) error { return nil }},
		"panic at End": {fail: func() error { panic("boom") }, finish: fiber.Ctx.End},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(recoverer.New(), New(Config{
				Key:    GenerateKey(32),
				Except: []string{"plain"},
				Encryptor: func(_, value, _ string) (string, error) {
					if value == "second" {
						return "", tc.fail()
					}
					return "encrypted", nil
				},
			}))
			app.Get("/", func(c fiber.Ctx) error {
				c.Add(fiber.HeaderSetCookie, "plain=one; Path=/a")
				c.Add(fiber.HeaderSetCookie, "token=first; Path=/a")
				c.Add(fiber.HeaderSetCookie, "token=second; Path=/b")
				c.Add(fiber.HeaderSetCookie, "token=third; Path=/c")
				c.Add(fiber.HeaderSetCookie, "plain=two; Path=/b")
				return tc.finish(c)
			})

			resp := apptest.Expect(t, app, "/", fiber.StatusInternalServerError)
			require.Equal(t, []string{"plain=one; Path=/a", "plain=two; Path=/b"}, resp.Header.Values(fiber.HeaderSetCookie))
		})
	}
}

func Test_Middleware_Request_Cookies_Linear(t *testing.T) {
	t.Parallel()
	const n = 1 << 16
	errRefused := errors.New("refused")

	// A cheap Decryptor leaves the middleware's own bookkeeping as the cost
	h := newApp(Config{
		Key:    GenerateKey(32),
		Except: []string{"plain"},
		Decryptor: func(name, value, _ string) (string, error) {
			if name == "token" {
				return value, nil
			}
			return "", errRefused
		},
	}, func(c fiber.Ctx) error { return c.SendString(c.Cookies("plain") + "|" + c.Cookies("token")) }).Handler()

	parts := make([]string, n)
	for i := range parts {
		parts[i] = "c" + strconv.Itoa(i) + "="
	}
	refused := strings.Join(parts, "; ") + "; "

	testCases := []struct {
		name    string
		cookies string
		entries int
	}{
		{name: "refused names", cookies: refused + "plain=one; token=v", entries: 2},
		{name: "refused names before a repeated excepted name", cookies: refused + strings.Repeat("plain=one; ", n) + "token=v", entries: n + 1},
		{name: "repeated name behind others", cookies: strings.Repeat("plain=one; ", n) + strings.Repeat("token=v; ", n), entries: n + 1},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fiber.MethodGet)
			ctx.Request.Header.Set(fiber.HeaderCookie, tc.cookies)

			start := time.Now()
			h(ctx)
			// A walk of the list per cookie is n*n/2 steps, which takes many seconds
			require.Less(t, time.Since(start), 10*time.Second)

			require.Equal(t, "one|v", string(ctx.Response.Body()))
			entries := 0
			for range ctx.Request.Header.Cookies() {
				entries++
			}
			require.Equal(t, tc.entries, entries)
		})
	}
}

func Benchmark_Middleware_Request_Cookies_Refused(b *testing.B) {
	h := roundTripApp(Config{Key: GenerateKey(32)}).Handler()

	// 1000 distinct names that do not decrypt fit the default 8 KB ReadBufferSize
	parts := make([]string, 1000)
	for i := range parts {
		parts[i] = "c" + strconv.Itoa(i) + "=x"
	}
	cookies := strings.Join(parts, "; ")

	b.ReportAllocs()
	b.SetBytes(int64(len(cookies)))
	for b.Loop() {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(fiber.MethodGet)
		ctx.Request.Header.Set(fiber.HeaderCookie, cookies)
		h(ctx)
	}
}

func Test_Middleware_TimedOutResponse(t *testing.T) {
	t.Parallel()
	key := GenerateKey(32)
	answertest.Run(t, &answertest.Case{
		New:     func() fiber.Handler { return New(Config{Key: key}) },
		Changes: fiber.HeaderSetCookie,
		Handler: func(c fiber.Ctx) { c.Cookie(&fiber.Cookie{Name: "late", Value: "plain"}) },
		Check: func(t *testing.T, value string) {
			t.Helper()
			var cookie fasthttp.Cookie
			require.NoError(t, cookie.Parse(value))
			value, err := DecryptCookie("late", string(cookie.Value()), key)
			require.NoError(t, err)
			require.Equal(t, "plain", value)
		},
	})
}

// A fasthttp.TimeoutHandler that gives up after the timeout in front has answered returns no error, and its handler
// still runs.
func Test_Middleware_LeavesFastHTTPTimedOutResponse(t *testing.T) {
	t.Parallel()
	release, returned, answered, found := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan string, 1)
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	answer := sync.OnceFunc(func() { close(answered) })
	defer answer()
	app := fiber.New()
	app.Use(timeout.New(func(c fiber.Ctx) error {
		defer close(returned)
		return c.Next()
	}, timeout.Config{Timeout: 10 * time.Millisecond}), New(Config{Key: GenerateKey(32)}))
	app.Get("/", func(c fiber.Ctx) error {
		// Not before the server has sent the timeout response: fasthttp would write its own into the same field.
		<-answered
		return c.Next()
	}, fasthttp.TimeoutHandler(func(fctx *fasthttp.RequestCtx) {
		var cookie fasthttp.Cookie
		cookie.SetKey("late")
		cookie.SetValue("plain")
		fctx.Response.Header.SetCookie(&cookie)
		<-release
		found <- string(fctx.Response.Header.PeekCookie("late"))
	}, 10*time.Millisecond, "late"))

	apptest.Expect(t, app, "/", fiber.StatusServiceUnavailable)
	answer()
	apptest.Recv(t, returned, 5*time.Second)
	finish()
	require.Equal(t, "late=plain", apptest.Recv(t, found, 5*time.Second), "the handler still owns the response")
}

// Test_KeyedAEAD covers the AEAD the middleware builds once for its key: its
// output must interoperate with EncryptCookie and DecryptCookie.
func Test_KeyedAEAD(t *testing.T) {
	t.Parallel()
	key := GenerateKey(32)
	codec, err := newKeyedAEAD(key)
	require.NoError(t, err)
	encrypt, decrypt := codec.encrypt, codec.decrypt

	enc, err := encrypt("session", "alpha", key)
	require.NoError(t, err)
	got, err := DecryptCookie("session", enc, key)
	require.NoError(t, err)
	require.Equal(t, "alpha", got)

	enc, err = EncryptCookie("session", "beta", key)
	require.NoError(t, err)
	got, err = decrypt("session", enc, key)
	require.NoError(t, err)
	require.Equal(t, "beta", got)

	_, err = decrypt("other", enc, key)
	require.Error(t, err)
	_, err = decrypt("session", "@@", key)
	require.ErrorContains(t, err, "failed to base64-decode value")
	_, err = decrypt("session", "AAAA", key)
	require.ErrorIs(t, err, ErrInvalidEncryptedValue)

	_, err = newKeyedAEAD("c2hvcnQ=") // "short"
	require.ErrorIs(t, err, ErrInvalidKeyLength)
}

func Test_KeyedAEAD_Concurrent(t *testing.T) {
	t.Parallel()
	key := GenerateKey(32)
	codec, err := newKeyedAEAD(key)
	require.NoError(t, err)
	encrypt, decrypt := codec.encrypt, codec.decrypt

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 200 {
				enc, err := encrypt("n", "v", key)
				if err != nil {
					t.Errorf("encrypt: %v", err)
					return
				}
				dec, err := decrypt("n", enc, key)
				if err != nil || dec != "v" {
					t.Errorf("decrypt: %q, %v", dec, err)
					return
				}
			}
		})
	}
	wg.Wait()
}

func Benchmark_EncryptDecryptCookie(b *testing.B) {
	key := GenerateKey(32)
	enc, err := EncryptCookie("session", "SomeThing", key)
	require.NoError(b, err)

	b.Run("Encrypt", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, err = EncryptCookie("session", "SomeThing", key)
		}
		require.NoError(b, err)
	})
	b.Run("Decrypt", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, err = DecryptCookie("session", enc, key)
		}
		require.NoError(b, err)
	})
}

func Test_Middleware_ExplicitCallbacks_InvalidKey_Panics(t *testing.T) {
	t.Parallel()
	key := base64.StdEncoding.EncodeToString(make([]byte, 11))
	require.Panics(t, func() {
		New(Config{Key: key, Encryptor: EncryptCookie, Decryptor: DecryptCookie})
	})
}

func Test_Middleware_KeepsEarlierCookieViews(t *testing.T) {
	t.Parallel()
	key := GenerateKey(32)
	token, err := EncryptCookie("token", "alice", key)
	require.NoError(t, err)
	other, err := EncryptCookie("other", strings.Repeat("b", 20), key)
	require.NoError(t, err)

	for name, cookies := range map[string][]string{
		"in place": {"token", token},
		"rebuilt":  {"bad", "x", "token", token, "other", other},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				held := c.Cookies("token")
				if err := c.Next(); err != nil {
					return err
				}
				return c.SendString(held)
			})
			app.Use(New(Config{Key: key}))
			app.Get("/", func(fiber.Ctx) error { return nil })
			ctx := serve(t, app.Handler(), fiber.MethodGet, cookies...)
			require.Equal(t, token, string(ctx.Response.Body()))
		})
	}
}

// The response a recover middleware in front sends after a panic, the one OnTimeout writes after the deadline and the one
// a handler sends itself with c.End all leave past this middleware: their cookies are encrypted all the same, and once. One
// that c.End could not send goes out on the way back, with what the middleware in front have added.
func Test_Middleware_EncryptsResponsesSentPastIt(t *testing.T) {
	t.Parallel()
	setCookie := func(c fiber.Ctx, name string) { c.Cookie(&fiber.Cookie{Name: name, Value: "plain"}) }
	// Held until the test ends: a handler that returned at the deadline could win the race with it.
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	onTimeout := func(names ...string) fiber.Handler {
		return timeout.New(func(fiber.Ctx) error { <-release; return nil }, timeout.Config{
			Timeout: 10 * time.Millisecond,
			OnTimeout: func(c fiber.Ctx) error {
				for _, name := range names {
					setCookie(c, name)
				}
				return fiber.ErrGatewayTimeout
			},
		})
	}
	set := func(c fiber.Ctx) error {
		setCookie(c, "test")
		setCookie(c, "inner")
		return c.SendString("body")
	}
	end := func(c fiber.Ctx) error { setCookie(c, "test"); return c.End() }
	endBoth := func(c fiber.Ctx) error { return errors.Join(set(c), c.End()) }
	endBehind := func(c fiber.Ctx) error { return errors.Join(c.Next(), c.End()) }
	setBehind := func(c fiber.Ctx) error { defer setCookie(c, "late"); return c.Next() }
	for name, tc := range map[string]struct {
		route, front, between  fiber.Handler
		status                 int
		inner                  bool
		isFailing, isPanicking bool // the Encryptor of the outer instance, the first time
	}{
		"End":                       {status: fiber.StatusOK, route: end},
		"End with two instances":    {status: fiber.StatusOK, inner: true, route: endBoth},
		"End in front of both":      {status: fiber.StatusOK, inner: true, front: endBehind, route: set},
		"End between two instances": {status: fiber.StatusOK, inner: true, between: endBehind, route: set},
		"End fails":                 {status: fiber.StatusTeapot, isFailing: true, between: setBehind, route: end},
		"End fails with two instances": {
			status: fiber.StatusTeapot, isFailing: true, inner: true, between: setBehind, route: endBoth,
		},
		"End panics with two instances": {
			status: fiber.StatusInternalServerError, isPanicking: true, inner: true, between: setBehind, route: endBoth,
		},
		"panic": {status: fiber.StatusInternalServerError, route: func(c fiber.Ctx) error {
			setCookie(c, "test")
			panic("boom")
		}},
		"OnTimeout":                    {status: fiber.StatusGatewayTimeout, route: onTimeout("test")},
		"OnTimeout with two instances": {status: fiber.StatusGatewayTimeout, inner: true, route: onTimeout("test", "inner")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			key, left := GenerateKey(32), make(chan []string, 1) // what a middleware in front could store
			isFirst := true
			encryptor := func(name, value, key string) (string, error) {
				if isFirst && tc.isPanicking {
					isFirst = false
					panic("boom")
				}
				if isFirst && tc.isFailing {
					isFirst = false
					return "", fiber.ErrTeapot
				}
				return EncryptCookie(name, value, key)
			}
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				left <- slices.Clone(c.GetRespHeaders()[fiber.HeaderSetCookie])
				return err
			}, recoverer.New())
			if tc.front != nil {
				app.Use(tc.front)
			}
			app.Use(New(Config{Key: key, Except: []string{"inner"}, Encryptor: encryptor}))
			if tc.between != nil {
				app.Use(tc.between)
			}
			if tc.inner {
				app.Use(New(Config{Key: key, Except: []string{"test"}}))
			}
			app.Get("/", tc.route)

			cookies := apptest.Expect(t, app, "/", tc.status).Header.Values(fiber.HeaderSetCookie)
			require.NotEmpty(t, cookies)
			if tc.status == fiber.StatusOK {
				inFront := apptest.Recv(t, left, time.Second)
				require.Len(t, inFront, len(cookies))
				cookies = append(cookies, inFront...)
			}
			for _, line := range cookies {
				ck, err := http.ParseSetCookie(line)
				require.NoError(t, err)
				got, err := DecryptCookie(ck.Name, ck.Value, key)
				require.NoError(t, err, line)
				require.Equal(t, "plain", got, line)
			}
		})
	}
}

// Test_Middleware_EncryptionError_OfAnInnerInstance pins that a cookie which an instance leaves alone when it fails is still
// encrypted by the one in front of it, which does not except it.
func Test_Middleware_EncryptionError_OfAnInnerInstance(t *testing.T) {
	t.Parallel()
	app, key := fiber.New(), GenerateKey(32)
	app.Use(New(Config{Key: key}), New(Config{
		Key: key, Except: []string{"open"}, Encryptor: func(string, string, string) (string, error) { return "", errors.New("boom") },
	}))
	app.Get("/", func(c fiber.Ctx) error {
		c.Cookie(&fiber.Cookie{Name: "secret", Value: "plain"})
		c.Cookie(&fiber.Cookie{Name: "open", Value: "plain"})
		return nil
	})
	cookies := apptest.Expect(t, app, "/", fiber.StatusInternalServerError).Cookies()
	require.Len(t, cookies, 1)
	value, err := DecryptCookie("open", cookies[0].Value, key)
	require.NoError(t, err)
	require.Equal(t, "plain", value)
}

// Test_Middleware_RestartRouting_ToOtherInstances pins that a restart goes as well with a route that has other instances: its
// handler gets the cookies that it would get of a request of its own, and each cookie of the response has the layers of the
// place where it was set. One that was set where there are none gets those that it still comes by, to be on the safe side.
// It is the same in an app that another one hands its requests to, whose instance stays in front. An instance puts its letter
// in front of a value here.
func Test_Middleware_RestartRouting_ToOtherInstances(t *testing.T) {
	t.Parallel()
	instance := func(letter rune) fiber.Handler {
		return New(Config{
			Key:       GenerateKey(32),
			Encryptor: func(_, value, _ string) (string, error) { return string(letter) + value, nil },
			Decryptor: func(_, value, _ string) (string, error) {
				if inner, ok := strings.CutPrefix(value, string(letter)); ok {
					return inner, nil
				}
				return "", ErrInvalidEncryptedValue
			},
		})
	}
	set := func(c fiber.Ctx, name string) { c.Cookie(&fiber.Cookie{Name: name, Value: "-" + name}) }
	for _, tc := range []struct {
		page, other string // the instances of either route, the outermost first
		shared      bool   // the same letter is the same instance, and not another one with the same key
	}{
		{page: "A"},
		{page: "A", other: "A"},
		{page: "A", other: "A", shared: true},
		{page: "AA", other: "A", shared: true},
		{page: "A", other: "AA", shared: true},
		{page: "A", other: "B"},
		{page: "AB", other: "B", shared: true},
		{page: "AB", other: "A", shared: true},
		{page: "AB", other: "AB"},
		{page: "AB", other: "AB", shared: true},
		{page: "A", other: "AB", shared: true},
		{page: "B", other: "AB", shared: true},
		{page: "AB", other: "CB", shared: true},
		{other: "A"},
	} {
		for i := range 8 {
			byErrorHandler, ends, isInner := i&1 == 0, i&2 == 0, i&4 == 0
			t.Run(fmt.Sprintf("%+v by ErrorHandler: %v, End: %v, inner app: %v", tc, byErrorHandler, ends, isInner), func(t *testing.T) {
				t.Parallel()
				restart := func(c fiber.Ctx) error { set(c, "restart"); c.Path("/other"); return c.RestartRouting() }
				app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, _ error) error { return restart(c) }})
				instances := map[rune]fiber.Handler{}
				use := func(route, letters string) {
					for _, letter := range letters {
						if instances[letter] == nil || !tc.shared {
							instances[letter] = instance(letter)
						}
						app.Use(route, instances[letter])
					}
				}
				use("/page", tc.page)
				app.Get("/page", func(c fiber.Ctx) error {
					set(c, "page")
					if byErrorHandler {
						return fiber.ErrTeapot
					}
					err := restart(c)
					assert.Equal(t, "-page", c.Cookies("page"), "the handler goes on with its cookies")
					return err
				})
				first := tc.other[:min(len(tc.other), 1)]
				use("/other", first)
				app.Use("/other", func(c fiber.Ctx) error { err := c.Next(); set(c, "between"); return err })
				use("/other", tc.other[len(first):])
				app.Get("/other", func(c fiber.Ctx) error {
					set(c, "other")
					err := c.SendString(c.Cookies("other"))
					if ends {
						err = errors.Join(err, c.End())
					}
					return err
				})

				comesBack := "" // the instances that the response still comes back to from the new route
				if !byErrorHandler {
					comesBack = tc.page
				}
				want := map[string]string{"page": tc.page, "restart": comesBack, "other": tc.other, "between": first}
				if !isInner { // where the instance in front has none of these without a layer
					want = map[string]string{
						"page": cmp.Or(tc.page, tc.other), "restart": cmp.Or(comesBack, tc.other),
						"other": cmp.Or(tc.other, comesBack), "between": cmp.Or(first, comesBack),
					}
				}
				if ends {
					delete(want, "between") // which is set too late
				}
				body := "-other"
				if tc.other == "" {
					body = "" // an instance on the page has dropped the cookie, as it is not encrypted
				}
				front, got := "", map[string]string{}
				if isInner {
					inner := app
					app, front = fiber.New(), "F"
					app.Use(instance('F'), func(c fiber.Ctx) error { inner.Handler()(c.RequestCtx()); return nil })
				}
				cookies := "page=" + front + tc.page + "-page; other=" + front + tc.other + "-other"
				req := apptest.Req(fiber.MethodGet, "/page", apptest.WithHeader(fiber.HeaderCookie, cookies))
				for _, ck := range apptest.ExpectBody(t, app, req, fiber.StatusOK, body).Cookies() {
					value, isEncrypted := strings.CutPrefix(ck.Value, front)
					require.True(t, isEncrypted, ck)
					layers, isWhole := strings.CutSuffix(value, "-"+ck.Name)
					require.True(t, isWhole, ck)
					got[ck.Name] = layers
				}
				require.Equal(t, want, got)
			})
		}
	}
}

// Test_Middleware_RestartRouting_Timeout pins the layers of the cookies if the route that the ErrorHandler restarts to times
// out. OnTimeout begins with the cookies from before the timeout.New: those of the instances in front of that are still to
// come then, and those behind it encrypt what the ErrorHandler has set, once.
func Test_Middleware_RestartRouting_Timeout(t *testing.T) {
	t.Parallel()
	instance := func() fiber.Handler {
		return New(Config{Key: GenerateKey(32), Encryptor: func(_, value, _ string) (string, error) { return "A" + value, nil }})
	}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	for name, tc := range map[string]struct {
		want          map[string]string
		front, behind bool // there is an instance in front of the timeout.New on /failed, or behind it
		isLate        bool // the handler on /failed misses the deadline, and does not return a timeout error
	}{
		"deadline":           {isLate: true, want: map[string]string{"page": "A", "failed": "", "late": ""}},
		"deadline, in front": {isLate: true, front: true, want: map[string]string{"page": "A", "failed": "A", "late": "A"}},
		"error":              {want: map[string]string{"page": "A", "failed": "", "late": "", "last": ""}},
		"error, behind":      {behind: true, want: map[string]string{"page": "A", "failed": "A", "late": "", "last": ""}},
		"error, both":        {front: true, behind: true, want: map[string]string{"page": "A", "failed": "AA", "late": "A", "last": ""}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			limit := time.Minute
			handler := func(c fiber.Ctx) error {
				c.Response().Header.DelAllCookies() // timeout.New puts them back
				return context.DeadlineExceeded
			}
			if tc.isLate {
				limit, handler = 10*time.Millisecond, func(fiber.Ctx) error { <-release; return nil }
			}
			set := func(c fiber.Ctx, name string) { c.Cookie(&fiber.Cookie{Name: name, Value: "-" + name}) }
			next := map[string]string{"/page": "/failed", "/failed": "/last"}
			app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
				for err != nil && next[c.Path()] != "" && !c.IsAbandoned() {
					c.Path(next[c.Path()])
					if c.Path() == "/failed" {
						set(c, "failed")
					}
					err = c.RestartRouting()
				}
				return nil
			}})
			app.Get("/page", instance(), func(c fiber.Ctx) error { set(c, "page"); return fiber.ErrTeapot })
			if tc.front {
				app.Use("/failed", instance())
			}
			app.Use("/failed", timeout.New(fiber.Ctx.Next, timeout.Config{Timeout: limit, OnTimeout: func(c fiber.Ctx) error {
				set(c, "late")
				return fiber.ErrGatewayTimeout
			}}))
			if tc.behind {
				app.Use("/failed", instance())
			}
			app.Get("/failed", handler)
			app.Get("/last", func(c fiber.Ctx) error { set(c, "last"); return nil })

			resp, err := app.Test(apptest.Req(fiber.MethodGet, "/page"))
			require.NoError(t, err)
			got := map[string]string{}
			for _, ck := range resp.Cookies() {
				layers, isWhole := strings.CutSuffix(ck.Value, "-"+ck.Name)
				require.True(t, isWhole, ck)
				got[ck.Name] = layers
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// An Encryptor that panics leaves the cookies plain, so the 500 for that carries none of them: neither the one that a
// recover middleware in front sends, nor that for the response OnTimeout wrote, which is still answered as timed out.
func Test_Middleware_EncryptorPanic(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	set := func(c fiber.Ctx) error {
		c.Cookie(&fiber.Cookie{Name: "late", Value: "plain"})
		return fiber.ErrGatewayTimeout
	}
	app := fiber.New()
	app.Use(recoverer.New())
	app.Use(New(Config{Key: GenerateKey(32), Encryptor: func(name, value, key string) (string, error) {
		if name == "late" {
			panic("boom")
		}
		return EncryptCookie(name, value, key)
	}}))
	app.Get("/", set)
	app.Get("/end", func(c fiber.Ctx) error { return errors.Join(set(c), c.End()) })
	app.Get("/timeout", timeout.New(func(fiber.Ctx) error { <-release; return nil },
		timeout.Config{Timeout: 10 * time.Millisecond, OnTimeout: set}))

	for _, target := range []string{"/", "/end", "/timeout"} {
		resp := apptest.Expect(t, app, target, fiber.StatusInternalServerError)
		require.Empty(t, resp.Cookies(), target)
		require.Equal(t, target == "/timeout", resp.Close, "only that is answered as a timeout response")
	}
}

// A timeout error the handler returns restores the header from before timeout.New: the instances behind it encrypt
// the restored cookies again, and those in front encrypt them once, on the way back.
func Test_Middleware_EncryptsRestoredCookiesOnTimeoutError(t *testing.T) {
	t.Parallel()
	setCookie := func(name string) fiber.Handler {
		return func(c fiber.Ctx) error {
			c.Cookie(&fiber.Cookie{Name: name, Value: "plain"})
			return c.Next()
		}
	}
	for name, tc := range map[string]struct {
		front, behind int
		deletes       bool // the handler deletes the cookies before it fails
	}{
		"behind":              {behind: 1},
		"behind, deleted":     {behind: 1, deletes: true},
		"two behind":          {behind: 2},
		"in front":            {front: 1},
		"in front and behind": {front: 1, behind: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			key := GenerateKey(32)
			app := fiber.New()
			for range tc.front {
				app.Use(New(Config{Key: key}))
			}
			app.Use(setCookie("sid"))
			app.Use(timeout.New(func(c fiber.Ctx) error { return c.Next() }, timeout.Config{
				Timeout:   10 * time.Second,
				OnTimeout: func(c fiber.Ctx) error { return c.Status(fiber.StatusGatewayTimeout).SendString("timed out") },
			}))
			for range tc.behind {
				app.Use(New(Config{Key: key}))
			}
			app.Use(setCookie("late"))
			app.Get("/", func(c fiber.Ctx) error {
				if tc.deletes {
					c.Response().Header.DelAllCookies()
				}
				return context.DeadlineExceeded
			})

			resp := apptest.ExpectBody(t, app, "/", fiber.StatusGatewayTimeout, "timed out")
			cookies := resp.Cookies()
			require.Len(t, cookies, 1)
			require.Equal(t, "sid", cookies[0].Name)
			value := cookies[0].Value
			for range tc.front + tc.behind {
				var err error
				value, err = DecryptCookie("sid", value, key)
				require.NoError(t, err)
			}
			require.Equal(t, "plain", value)
		})
	}
}

// Test_Middleware_EncryptsRestoredCookiesAfterRestart pins that the restored cookies are encrypted, and only once, if it was the handler
// that led the request to the instance, by c.RestartRouting.
func Test_Middleware_EncryptsRestoredCookiesAfterRestart(t *testing.T) {
	t.Parallel()
	for _, restarts := range []int{1, 2} {
		t.Run(strconv.Itoa(restarts), func(t *testing.T) {
			t.Parallel()
			app, key := fiber.New(), GenerateKey(32)
			app.Get("/", func(c fiber.Ctx) error { c.Cookie(&fiber.Cookie{Name: "sid", Value: "plain"}); return c.Next() },
				timeout.New(func(c fiber.Ctx) error {
					err := context.DeadlineExceeded
					for range restarts {
						c.Path("/other")
						err = errors.Join(err, c.RestartRouting())
					}
					return err
				}, timeout.Config{Timeout: time.Minute, OnTimeout: func(c fiber.Ctx) error { return c.SendString("timed out") }}))
			app.Get("/other", New(Config{Key: key}), func(c fiber.Ctx) error { return c.SendString("other") })
			cookies := apptest.ExpectBody(t, app, "/", fiber.StatusOK, "timed out").Cookies()
			require.Len(t, cookies, 1)
			value, err := DecryptCookie("sid", cookies[0].Value, key)
			require.NoError(t, err)
			require.Equal(t, "plain", value)
		})
	}
}

// An Encryptor that fails or panics on a restored cookie drops the cookie, and OnTimeout still answers.
func Test_Middleware_EncryptorFailureOnRestoredCookie(t *testing.T) {
	t.Parallel()
	for name, fail := range map[string]func() error{
		"error": func() error { return errors.New("boom") },
		"panic": func() error { panic("boom") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Cookie(&fiber.Cookie{Name: "sid", Value: "plain"})
				return c.Next()
			})
			app.Use(timeout.New(func(c fiber.Ctx) error { return c.Next() }, timeout.Config{
				Timeout:   10 * time.Second,
				OnTimeout: func(c fiber.Ctx) error { return c.Status(fiber.StatusGatewayTimeout).SendString("timed out") },
			}))
			// The first call is the pass on the way back from the handler, the second the one on the restored header.
			app.Use(New(Config{Key: GenerateKey(32), Encryptor: func(name, value, key string) (string, error) {
				if calls.Add(1) > 1 {
					return "", fail()
				}
				return EncryptCookie(name, value, key)
			}}))
			app.Get("/", func(fiber.Ctx) error { return context.DeadlineExceeded })

			resp := apptest.ExpectBody(t, app, "/", fiber.StatusGatewayTimeout, "timed out")
			require.Empty(t, resp.Cookies())
			require.EqualValues(t, 2, calls.Load())
		})
	}
}

func Test_Encrypt_Cookie_Large_Flash_Cookie(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Key: GenerateKey(32)}))
	app.Post("/", func(c fiber.Ctx) error {
		return c.Redirect().With("error", "invalid").WithInput().To("/")
	})
	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString(c.Redirect().Message("error").Value)
	})

	form := make([]string, 40)
	for i := range form {
		form[i] = fmt.Sprintf("id=00000000-0000-4000-8000-%012d", i)
	}
	req := httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader(strings.Join(form, "&")))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationForm)
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	cookies := resp.Cookies()
	require.Len(t, cookies, 1)
	require.LessOrEqual(t, len(cookies[0].Name)+len(cookies[0].Value), 4096)

	req = httptest.NewRequest(fiber.MethodGet, "/", http.NoBody)
	req.AddCookie(cookies[0])
	resp, err = app.Test(req)
	require.NoError(t, err)
	require.Equal(t, "invalid", apptest.Body(t, resp))
}
