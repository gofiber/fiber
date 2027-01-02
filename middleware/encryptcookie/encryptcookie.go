package encryptcookie

import (
	"errors"

	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/cookielayer"
	"github.com/gofiber/fiber/v3/internal/fieldname"
)

// New creates a new middleware handler
func New(config ...Config) fiber.Handler {
	// Set default config
	cfg := configDefault(config...)

	codec := cookielayer.New(
		func(header *fasthttp.RequestHeader) bool { return decryptRequestCookies(header, &cfg) },
		func(line string) (string, error) {
			name, value, attributes := splitSetCookie(line)
			if isDisabled(name, cfg.Except) {
				return line, nil
			}
			encrypted, err := cfg.Encryptor(name, value, cfg.Key)
			return name + "=" + encrypted + attributes, err
		},
		func(line string) bool {
			name, _, _ := splitSetCookie(line)
			return isDisabled(name, cfg.Except)
		},
	)

	// Return new handler
	return func(c fiber.Ctx) (err error) { //nolint:nonamedreturns // the deferred encryption joins its error
		// Don't execute middleware if Next returns true
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		ctx := c.RequestCtx()
		// Decrypt request cookies
		layer := codec.Enter(ctx)

		before := answer.Before(ctx)

		// Deferred, so the response a recover in front sends after a panic is encrypted too.
		defer func() {
			// A handler that was given up on may still write the response. One that is done, but behind a timeout.New that
			// answered, may have its response stored by a middleware in between.
			if before.After(c.IsAbandoned()).Unfinished() {
				return
			}
			if encErr := layer.Leave(ctx); encErr != nil {
				err = errors.Join(err, encErr)
			}
		}()

		// Continue stack
		return c.Next()
	}
}

// requestCookie is one entry of the Cookie header as the decrypt pass read it.
type requestCookie struct {
	name  string
	value string
	// except marks a name listed in Config.Except: value is the raw cookie
	// and is written back unchanged.
	except bool
	// keep is false for an entry that is dropped: one the Decryptor rejected,
	// or a later duplicate of a name that already decrypted.
	keep bool
}

// decryptRequestCookies replaces each request cookie with its decrypted value
// and drops the ones the Decryptor rejects. It reports whether there were any to
// decrypt.
//
// A Cookie header may carry the same name more than once (RFC 6265 Section
// 5.4, e.g. set under two Paths or Domains), and fasthttp's cookie API works by
// name: SetCookie rewrites the first entry with that name, DelCookie removes
// every entry with it, and DelCookie swaps the last entry into the hole, so a
// deletion reorders what remains. The header is therefore read in full first,
// and mutated only afterwards. When nothing failed and no name repeats, each
// value is written back in place. Otherwise the cookies are cleared and the
// survivors re-added in their original order, which keeps at most one entry
// per name: the first value that decrypts, as c.Cookies returns the first
// plaintext cookie of a name. Names in Except keep every entry as it arrived.
func decryptRequestCookies(header *fasthttp.RequestHeader, cfg *Config) bool {
	cookies := make([]requestCookie, 0, 8)
	// A scan of cookies per entry would be quadratic in what the client sends
	seen := make(map[string]struct{})
	rebuild, decrypts := false, false

	for key, value := range header.Cookies() {
		name := string(key)
		if isDisabled(name, cfg.Except) {
			cookies = append(cookies, requestCookie{name: name, value: string(value), except: true, keep: true})
			continue
		}
		decrypts = true
		if _, ok := seen[name]; ok {
			// The name already has its value; a later duplicate is dropped
			// without decrypting it.
			rebuild = true
			cookies = append(cookies, requestCookie{name: name})
			continue
		}
		decrypted, err := cfg.Decryptor(name, string(value), cfg.Key)
		if err != nil {
			rebuild = true
			cookies = append(cookies, requestCookie{name: name})
			continue
		}
		seen[name] = struct{}{}
		cookies = append(cookies, requestCookie{name: name, value: decrypted, keep: true})
	}

	if !decrypts {
		// fasthttp reads no cookie whose value holds a quote or a backslash, but keeps the line it came on, which
		// c.Get and an upstream read. The changes below leave only the cookies it read, and so does this.
		fieldname.CollectCookies(header)
		return false
	}
	// Rewritten in buffers of its own: a cookie read before, by keyauth say, keeps the value it was read with.
	fieldname.Detach(header)

	if !rebuild {
		for i := range cookies {
			if !cookies[i].except {
				header.SetCookie(cookies[i].name, cookies[i].value)
			}
		}
		return true
	}

	header.DelAllCookies()
	clear(seen)
	for i := range cookies {
		ck := &cookies[i]
		if !ck.keep {
			continue
		}
		if _, ok := seen[ck.name]; ok {
			// Only an excepted name repeats here. SetCookie would overwrite the
			// entry already written; Add appends one, so it survives as it arrived.
			header.Add(fiber.HeaderCookie, ck.name+"="+ck.value)
			continue
		}
		seen[ck.name] = struct{}{}
		// The name is absent after DelAllCookies, so SetCookie appends the
		// entry in order. It stores the value as it is, but for a semicolon or
		// a line break, which becomes a space.
		header.SetCookie(ck.name, ck.value)
	}
	return true
}
