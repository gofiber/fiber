package storagectx_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/storagectx"
	"github.com/gofiber/fiber/v3/internal/storagetest"
	"github.com/gofiber/fiber/v3/middleware/csrf"
	"github.com/gofiber/fiber/v3/middleware/idempotency"
	"github.com/gofiber/fiber/v3/middleware/session"
)

// Test_New: the context ends with that of the request and has the values of the fiber.Ctx, a *int key like those of the
// context package included, until it is released.
func Test_New(t *testing.T) {
	t.Parallel()
	local, both, inContext := new(int), new(int), new(int)
	for _, tc := range []struct {
		newCtx    func(c fiber.Ctx) (context.Context, storagectx.ReleaseFunc)
		inContext any // what it has for a key only the context of the request has a value for
		name      string
	}{
		{name: "New", newCtx: storagectx.New},
		{name: "NewWithContextValues", newCtx: storagectx.NewWithContextValues, inContext: "context"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := apptest.Ctx(t, fiber.New())
			ctx, release := tc.newCtx(c)
			require.Same(t, c, ctx, "c does when the request has no context")
			release()

			parent, cancel := context.WithCancelCause(context.WithValue(context.Background(), both, "context"))
			c.SetContext(context.WithValue(parent, inContext, "context"))
			c.Locals(local, "local")
			c.Locals(both, "local")
			ctx, release = tc.newCtx(c)
			require.Equal(t, "local", ctx.Value(local))
			require.Equal(t, "local", ctx.Value(both))
			require.Equal(t, tc.inContext, ctx.Value(inContext))

			// A context derived from it ends at once, with the cause.
			derived, stop := context.WithCancel(ctx)
			defer stop()
			require.NoError(t, derived.Err())
			ended := errors.New("the request ended")
			cancel(ended)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			require.Equal(t, ended, context.Cause(derived))

			// A goroutine a driver left behind goes on with the context while c goes on to other code.
			reads := make(chan struct{})
			go func() {
				defer close(reads)
				for range 1000 {
					ctx.Value(local)
				}
			}()
			release()
			c.Locals(local, "other")
			<-reads
			require.Nil(t, ctx.Value(local))
			require.Nil(t, ctx.Value(inContext))
			require.ErrorIs(t, ctx.Err(), context.Canceled)
		})
	}
}

// Test_Middleware_Release: a driver can leave a goroutine behind that still has the context of its call when the call
// has returned. The request goes on with the fiber.Ctx, which that context must not read anymore.
func Test_Middleware_Release(t *testing.T) {
	t.Parallel()
	const id = "123e4567-e89b-42d3-a456-426614174000"
	for _, tc := range []struct {
		handler func(storage fiber.Storage) fiber.Handler
		name    string
		calls   int
	}{
		{name: "csrf", calls: 3, handler: func(storage fiber.Storage) fiber.Handler {
			return csrf.New(csrf.Config{Storage: storage, SingleUseToken: true})
		}},
		{name: "idempotency", calls: 2, handler: func(storage fiber.Storage) fiber.Handler {
			return idempotency.New(idempotency.Config{Storage: storage})
		}},
		{name: "session", calls: 1, handler: func(storage fiber.Storage) fiber.Handler {
			return session.New(session.Config{Storage: storage})
		}},
		{name: "session store", calls: 1, handler: func(storage fiber.Storage) fiber.Handler {
			store := session.NewStore(session.Config{Storage: storage})
			return func(c fiber.Ctx) error {
				sess, err := store.Get(c)
				if err != nil {
					return err
				}
				sess.Release()
				return c.Next()
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var kept []context.Context
			storage := &storagetest.Hooked{Memory: storagetest.New(), Served: func(ctx context.Context) error {
				kept = append(kept, ctx)
				return nil
			}}
			require.NoError(t, storage.Set("csrf:"+id, []byte("+"), 0))

			var late []any
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				ctx, cancel := context.WithCancel(c.Context())
				defer cancel()
				c.SetContext(ctx)
				return c.Next()
			}, tc.handler(storage))
			app.Post("/", func(c fiber.Ctx) error {
				c.Locals("local", "set later")
				for _, ctx := range kept {
					late = append(late, ctx.Value("local"))
				}
				return nil
			})
			apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/", apptest.WithHeader(csrf.HeaderName, id),
				apptest.WithHeader(fiber.HeaderIdempotencyKey, id), apptest.WithHeader(fiber.HeaderCookie, "csrf_="+id+"; session_id="+id)), fiber.StatusOK)
			require.Equal(t, make([]any, tc.calls), late)
		})
	}
}
