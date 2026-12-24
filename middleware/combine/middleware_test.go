package combine_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/basicauth"
	"github.com/gofiber/fiber/v3/middleware/combine"
	"github.com/gofiber/fiber/v3/middleware/keyauth"
	"github.com/gofiber/fiber/v3/middleware/sse"
)

// The rule of the documentation, with a password as a third method, for requests that are sent at the same time. The
// handler behind the group is a stream, so it reads what the methods stored after the group has returned.
func Test_Authentication(t *testing.T) {
	t.Parallel()
	token := keyauth.New(keyauth.Config{Validator: func(c fiber.Ctx, token string) (bool, error) {
		c.Locals("role", token) // as the JWT middleware stores the claims
		return true, nil
	}})
	isAdmin := func(c fiber.Ctx) error {
		if c.Locals("role") != "admin" {
			return fiber.ErrForbidden
		}
		return c.Next()
	}
	apiKey := keyauth.New(keyauth.Config{
		Extractor: extractors.FromHeader("X-API-Key"),
		Validator: func(_ fiber.Ctx, key string) (bool, error) { return key == "service", nil },
	})
	password := basicauth.New(basicauth.Config{
		Authorizer: func(_, password string, _ fiber.Ctx) bool { return password == "secret" },
	})
	app := fiber.New()
	app.Get("/", combine.Any(combine.All(token, isAdmin), apiKey, password), sse.New(sse.Config{
		Handler: func(c fiber.Ctx, stream *sse.Stream) error {
			return stream.Event(sse.Event{Data: fmt.Sprintf("role %v, key %q, user %q",
				c.Locals("role"), keyauth.TokenFromContext(c), basicauth.UsernameFromContext(c))})
		},
	}))
	for name, tc := range map[string]struct {
		authorization string
		key           string
		body          string
		challenges    int
	}{
		"nothing":          {body: "Unauthorized", challenges: 3},
		"admin":            {authorization: "Bearer admin", body: `role admin, key "admin", user ""`},
		"guest":            {authorization: "Bearer guest", body: "Unauthorized", challenges: 2},
		"guest with a key": {authorization: "Bearer guest", key: "service", body: `role <nil>, key "service", user ""`},
		"john:secret":      {authorization: "Basic am9objpzZWNyZXQ=", body: `role <nil>, key "", user "john"`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for range 100 {
				resp := apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/", apptest.WithHeaderIf("X-API-Key", tc.key),
					apptest.WithHeaderIf(fiber.HeaderAuthorization, tc.authorization)))
				require.Contains(t, apptest.Body(t, resp), tc.body)
				require.Len(t, resp.Header.Values(fiber.HeaderWWWAuthenticate), tc.challenges)
			}
		})
	}
}
