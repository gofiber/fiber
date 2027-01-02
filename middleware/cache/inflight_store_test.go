package cache

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/storagetest"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// cacheTestIGet sends GET target with the header pairs and reports its status and X-Cache.
type cacheTestIGet func(target string, headers ...string) (int, string, error)

// cacheTestIStoreRace serves GET /* (100 bytes, room for one) over storage, running during at its first write.
func cacheTestIStoreRace(storage *storagetest.Memory, probe *accountingProbe, during func(get cacheTestIGet)) cacheTestIGet {
	app := fiber.New()
	get := func(target string, headers ...string) (int, string, error) {
		resp, err := app.Test(cacheTestCReq(target, headers...))
		if err != nil {
			return 0, "", err
		}
		return resp.StatusCode, resp.Header.Get("X-Cache"), resp.Body.Close()
	}
	var entered atomic.Bool
	hooked := &hookedStorage{Memory: storage, onSet: func(string, time.Duration) error {
		if entered.CompareAndSwap(false, true) {
			during(get)
		}
		return nil
	}}
	app.Use(New(Config{Expiration: time.Hour, MaxBytes: charged(defaultKey("/second"), 100, textPlain), Storage: hooked, accounting: probe.record}))
	app.Get("/*", func(c fiber.Ctx) error { return c.Send(make([]byte, 100)) })
	return get
}

func bodiesOfSize(storage *storagetest.Memory, size int) int {
	storage.Mu.RLock()
	defer storage.Mu.RUnlock()
	held := 0
	for _, value := range storage.Data {
		if len(value) == bodyStampLen+size {
			held++
		}
	}
	return held
}

// The heap node is inserted before the entry is written. A store that evicts
// the node in between deletes a key that is not there yet, so the entry written
// afterwards must not stay behind untracked.
func Test_Cache_MaxBytes_EntryEvictedWhileStoredIsNotKept(t *testing.T) {
	t.Parallel()
	storage, probe := storagetest.New(), &accountingProbe{}
	var (
		secondStatus int
		errSecond    error
	)
	get := cacheTestIStoreRace(storage, probe, func(get cacheTestIGet) { secondStatus, _, errSecond = get("/second") })
	status, cache, err := get("/first")
	require.NoError(t, err)
	require.Equal(t, fiber.StatusOK, status)
	require.Equal(t, cacheUnreachable, cache, "the entry it stored was taken back out")
	require.NoError(t, errSecond)
	require.Equal(t, fiber.StatusOK, secondStatus)

	status, _, err = get("/second", fiber.HeaderCacheControl, "only-if-cached")
	require.NoError(t, err)
	require.Equal(t, fiber.StatusOK, status)
	status, _, err = get("/first", fiber.HeaderCacheControl, "only-if-cached")
	require.NoError(t, err)
	require.Equal(t, fiber.StatusGatewayTimeout, status)
	require.Equal(t, 1, probe.nodes())
	require.Equal(t, charged(defaultKey("/second"), 100, textPlain), probe.counted())
	require.Equal(t, 1, bodiesOfSize(storage, 100))
}

// When the entry cannot be taken back out, it has to be tracked again so that a
// later eviction reaches it.
func Test_Cache_MaxBytes_EntryEvictedWhileStoredIsTrackedWhenDeleteFails(t *testing.T) {
	t.Parallel()
	for _, failing := range [][]string{{storagetest.OpDelete}, {storagetest.OpDelete, storagetest.OpGet}} {
		t.Run(strings.Join(failing, " and ")+" fail", func(t *testing.T) {
			t.Parallel()
			storage, probe := storagetest.New(), &accountingProbe{}
			var (
				secondStatus int
				errSecond    error
			)
			get := cacheTestIStoreRace(storage, probe, func(get cacheTestIGet) {
				secondStatus, _, errSecond = get("/second")
				for _, op := range failing {
					storage.SetErr(op, "*", errors.New("storage unavailable"))
				}
			})
			status, cache, err := get("/first")
			require.NoError(t, err)
			require.Equal(t, fiber.StatusOK, status)
			require.Equal(t, cacheMiss, cache, "the entry could not be taken back out, so it stays stored")
			require.NoError(t, errSecond)
			require.Equal(t, fiber.StatusOK, secondStatus)
			require.Equal(t, 2, probe.nodes())
			require.Equal(t, charged(defaultKey("/first"), 100, textPlain)+charged(defaultKey("/second"), 100, textPlain), probe.counted())

			storage.ClearErrs()
			status, _, err = get("/third")
			require.NoError(t, err)
			require.Equal(t, fiber.StatusOK, status)
			require.Equal(t, 1, probe.nodes())
			require.Equal(t, charged(defaultKey("/third"), 100, textPlain), probe.counted())
			require.Equal(t, 1, bodiesOfSize(storage, 100))
		})
	}
}

func Test_Cache_MaxBytes_EntryTakenBackOutIsNotRetracked(t *testing.T) {
	t.Parallel()
	key := func(target string) string { return cacheKeyVersion + "|GET|" + target }
	gate := newCacheTestGate(true)
	evicted := make(chan error, 1)
	app := fiber.New()
	var entered atomic.Bool
	storage := &hookedStorage{Memory: storagetest.New(), onDelete: func(k string) error {
		if k == key("/first/100") && gate.park() {
			return errors.New("storage unavailable")
		}
		return nil
	}}
	// /evict pops /first and /inflight, then parks deleting /first while /inflight is written.
	storage.onSet = func(k string, _ time.Duration) error {
		if k == bodyKey(key("/inflight/100")) && entered.CompareAndSwap(false, true) {
			go func() {
				resp, err := app.Test(apptest.Req(fiber.MethodGet, "/evict/150"))
				if err == nil {
					err = resp.Body.Close()
				}
				evicted <- err
			}()
			<-gate.entered
		}
		return nil
	}
	probe := &accountingProbe{}
	maxBytes := charged(key("/first/100"), 100, textPlain) + charged(key("/inflight/100"), 100, textPlain)
	app.Use(New(Config{
		ExpirationGenerator: stableAscendingExpiration(),
		KeyGenerator:        pathKey,
		MaxBytes:            maxBytes,
		Storage:             storage,
		accounting:          probe.record,
	}))
	app.Get("/:name/:size", func(c fiber.Ctx) error { return c.Send(make([]byte, fiber.Params[int](c, "size"))) })

	require.Equal(t, cacheMiss, apptest.Expect(t, app, "/first/100", fiber.StatusOK).Header.Get("X-Cache"))
	apptest.Expect(t, app, "/inflight/100", fiber.StatusOK)
	close(gate.release)
	require.NoError(t, apptest.Recv(t, evicted, 5*time.Second, "the evicting request did not finish"))

	require.Equal(t, 1, probe.nodes(), "only /first, whose delete failed, is tracked again")
	require.Equal(t, charged(key("/first/100"), 100, textPlain), probe.counted())
}

// cacheTestISized answers with the number of bytes the X-Size request header names, which no key holds.
func cacheTestISized(c fiber.Ctx) error {
	return c.Send(make([]byte, fiber.GetReqHeader[int](c, "X-Size")))
}

type cacheTestIParkedStorage struct {
	*storagetest.Memory
	gate *cacheTestGate
	ran  chan int32
}

// cacheTestIParked serves GET /entry with the number of the handler run over a Storage that parks the first write of
// parkedAt, and reports each run.
func cacheTestIParked(t *testing.T, parkedAt string, cfg *Config) (*fiber.App, cacheTestIParkedStorage) {
	t.Helper()
	storage := cacheTestIParkedStorage{Memory: storagetest.New(), gate: newCacheTestGate(true), ran: make(chan int32, 16)}
	hooked := &hookedStorage{Memory: storage.Memory, onSet: func(k string, _ time.Duration) error {
		if k == parkedAt {
			storage.gate.park()
		}
		return nil
	}}
	cfg.KeyGenerator, cfg.Storage = pathKey, hooked
	app := fiber.New()
	app.Use(New(*cfg))
	var runs atomic.Int32
	app.Get("/entry", func(c fiber.Ctx) error {
		run := runs.Add(1)
		storage.ran <- run
		return c.SendString(strings.Repeat("x", int(run)))
	})
	return app, storage
}

// A page asked for all the time is asked for while it is written as well, and one write has to settle it. A request for a
// fresh response may have a newer one, which is written last.
func Test_Cache_EntryRemainsWhenRequestedWhileStored(t *testing.T) {
	t.Parallel()
	key := cacheKeyVersion + "|GET|/entry"
	for _, limit := range []bool{false, true} {
		for name, parkedAt := range map[string]string{"body": bodyKey(key), "metadata": key} {
			for cacheControl, refresh := range map[string]bool{"": false, "max-age=60": false, "no-cache": true, "max-age=0": true} {
				t.Run(name+"/MaxBytes="+strconv.FormatBool(limit)+"/"+cacheControl, func(t *testing.T) {
					t.Parallel()
					probe := &accountingProbe{}
					app, storage := cacheTestIParked(t, parkedAt, &Config{MaxBytes: 2000, DisableMaxBytes: !limit, accounting: probe.record})
					handler := app.Handler()
					first, later := make(chan string, 1), make(chan string, 4)
					go func() { first <- cacheTestXCache(cacheTestServe(handler, "/entry")) }()
					apptest.Recv(t, storage.gate.entered, 5*time.Second, "the first write did not start")
					apptest.Recv(t, storage.ran, 5*time.Second, "the handler did not run")
					for range 4 {
						go func() {
							later <- cacheTestXCache(cacheTestServe(handler, "/entry", fiber.HeaderCacheControl, cacheControl))
						}()
						apptest.Recv(t, storage.ran, 5*time.Second, "the handler did not run")
					}
					if !refresh {
						for range 4 {
							require.Equal(t, cacheUnreachable, apptest.Recv(t, later, 5*time.Second, "a request waited for the write"))
						}
					}
					close(storage.gate.release)
					require.Equal(t, cacheMiss, apptest.Recv(t, first, 5*time.Second, "the first request did not finish"))
					if refresh {
						for range 4 {
							apptest.Recv(t, later, 5*time.Second, "a request did not finish")
						}
					}

					got := cacheTestCGet(t, app, "/entry")
					require.Equal(t, cacheHit, got.cache)
					require.Equal(t, refresh, got.body != "x", "the first response was replaced")
					require.Equal(t, 1, bodiesOfSize(storage.Memory, len(got.body)))
					if limit {
						cacheTestBRequireAccounting(t, probe, charged(key, len(got.body), textPlain), 1)
					}
				})
			}
		}
	}
}

// What the app or a write ends while it is written is not served again, whatever becomes of that write and of the request
// that ended it, and the key is free for the next one.
func Test_Cache_EntryEndedWhileStoredIsNotServed(t *testing.T) {
	t.Parallel()
	key := cacheKeyVersion + "|GET|/entry"
	for _, before := range []string{"no entry", "an entry", "an ended entry"} {
		for _, write := range []string{"completes", "fails", "panics", "completes as its context ends"} {
			for _, newer := range []string{"stores", "fails", "is not storable", "is abandoned", "gives up waiting", "is a DELETE"} {
				for _, parkedAt := range []string{bodyKey(key), key} {
					t.Run(before+"/the write of "+parkedAt+" "+write+"/the newer one "+newer, func(t *testing.T) {
						t.Parallel()
						gate := newCacheTestGate(true)
						var armed atomic.Bool
						storage := &hookedStorage{Memory: storagetest.New(), onSet: func(k string, _ time.Duration) error {
							if k != parkedAt || !armed.CompareAndSwap(true, false) {
								return nil
							}
							gate.park()
							switch write {
							case "fails":
								return errors.New("storage write failed")
							case "panics":
								panic("storage")
							default:
								return nil
							}
						}}
						storage.HonorContext = true
						var released atomic.Bool
						cancelOlder := func() {}
						storage.onDelete = func(string) error {
							if before == "an ended entry" && armed.Load() {
								return errors.New("storage delete failed") // still there when the newer request looks it up
							}
							if write == "completes as its context ends" && released.Load() {
								cancelOlder()
							}
							return nil
						}
						probe := &accountingProbe{}
						clock := cacheTestCClock() // moved past each DELETE, which ends what began at the same instant
						app := fiber.New()
						app.Use(func(c fiber.Ctx) error {
							ctx, cancel := context.WithCancel(c.Context())
							defer cancel()
							c.SetContext(ctx)
							c.Locals("cancel", cancel)
							if c.Get("X-Version") == "1" {
								cancelOlder = cancel
							}
							return c.Next()
						})
						app.Use(New(Config{
							KeyGenerator: pathKey, MaxBytes: 2000, Storage: storage, accounting: probe.record, clock: clock.Now,
							CacheInvalidator: func(c fiber.Ctx) bool {
								if c.Get("X-Newer") == "panics" {
									panic("invalidator")
								}
								return c.Get("X-Newer") != ""
							},
						}))
						ran, abandoned := make(chan struct{}, 8), make(chan struct{})
						defer close(abandoned)
						app.Get("/entry", timeout.New(func(c fiber.Ctx) error {
							ran <- struct{}{}
							switch c.Get("X-Newer") {
							case "fails":
								return fiber.ErrInternalServerError
							case "is not storable":
								c.Set(fiber.HeaderCacheControl, noStore)
							case "is abandoned":
								<-abandoned
							case "gives up waiting":
								cancel, ok := c.Locals("cancel").(context.CancelFunc)
								require.True(t, ok)
								cancel()
							default:
							}
							return c.SendString(c.Get("X-Version"))
						}, timeout.Config{
							Timeout: 10 * time.Millisecond,
							Next:    func(c fiber.Ctx) bool { return c.Get("X-Newer") != "is abandoned" },
						}))
						app.Delete("/entry", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) })
						handler := app.Handler()
						remove := func() {
							cacheTestServe(func(fctx *fasthttp.RequestCtx) {
								fctx.Request.Header.SetMethod(fiber.MethodDelete)
								handler(fctx)
							}, "/entry")
							clock.Add(time.Second)
						}
						if before != "no entry" {
							cacheTestCRequireReply(t, cacheTestCGet(t, app, "/entry", "X-Version", "0"), cacheMiss, "0")
							<-ran
						}
						if before == "an ended entry" {
							remove()
						}

						armed.Store(true)
						older, done := make(chan any, 1), make(chan struct{})
						go func() {
							defer func() {
								if recovered := recover(); recovered != nil {
									older <- recovered
								}
							}()
							older <- cacheTestXCache(cacheTestServe(handler, "/entry", "X-Version", "1", fiber.HeaderCacheControl, "no-cache"))
						}()
						apptest.Recv(t, gate.entered, 5*time.Second, "the older response was not written")
						<-ran
						require.PanicsWithValue(t, "invalidator", func() { cacheTestServe(handler, "/entry", "X-Newer", "panics") })
						go func() {
							defer close(done)
							if newer == "is a DELETE" {
								remove()
								return
							}
							cacheTestServe(handler, "/entry", "X-Version", "2", "X-Newer", newer)
						}()
						if newer == "stores" {
							apptest.Recv(t, ran, 5*time.Second, "the handler did not run for the newer one")
						} else {
							apptest.Recv(t, done, 5*time.Second, "the newer request did not finish")
						}
						released.Store(true)
						close(gate.release)
						apptest.Recv(t, older, 5*time.Second, "the older request did not finish")
						apptest.Recv(t, done, 5*time.Second, "the newer request did not finish")

						if newer != "stores" {
							cacheTestCRequireReply(t, cacheTestCGet(t, app, "/entry", "X-Version", "2"), cacheMiss, "2")
						}
						cacheTestCRequireReply(t, cacheTestCGet(t, app, "/entry"), cacheHit, "2")
						cacheTestBRequireAccounting(t, probe, charged(key, 1, textPlain), 1)
					})
				}
			}
		}
	}
}

// stalledStorage deletes nothing while stalled, which ends a call only with its context.
type stalledStorage struct {
	*hookedStorage
	stalled atomic.Bool
}

func (s *stalledStorage) DeleteWithContext(ctx context.Context, key string) error {
	if s.stalled.Load() {
		<-ctx.Done()
		return errors.New("storage delete stalled")
	}
	return s.hookedStorage.DeleteWithContext(ctx, key)
}

// An entry the app ended while it was written is complete before its writer takes it out, for as long as the Storage takes,
// and stays when that fails.
func Test_Cache_EntryEndedWhileStoredIsNotServedWhenItsDeleteStalls(t *testing.T) {
	t.Parallel()
	for _, limit := range []bool{false, true} {
		t.Run("MaxBytes="+strconv.FormatBool(limit), func(t *testing.T) {
			t.Parallel()
			utils.StartTimeStampUpdater() // never ends, so not in the bubble
			synctest.Test(t, func(t *testing.T) {
				key := cacheKeyVersion + "|GET|/entry"
				written := make(chan struct{})
				var writing atomic.Bool
				writing.Store(true)
				storage := &stalledStorage{hookedStorage: &hookedStorage{Memory: storagetest.New(), onSet: func(k string, _ time.Duration) error {
					if k == key && writing.CompareAndSwap(true, false) {
						<-written
					}
					return nil
				}}}
				app := fiber.New()
				app.Use(New(Config{
					KeyGenerator: pathKey, Storage: storage, MaxBytes: 2000, DisableMaxBytes: !limit,
					CacheInvalidator: func(c fiber.Ctx) bool { return c.Get("X-Version") == "2" },
				}))
				app.Get("/entry", func(c fiber.Ctx) error {
					if c.Get("X-Version") == "2" {
						return fiber.ErrInternalServerError
					}
					return c.SendString(c.Get("X-Version"))
				})
				handler := app.Handler()
				get := func(version string) (string, string) {
					fctx := cacheTestServe(handler, "/entry", "X-Version", version)
					return cacheTestXCache(fctx), string(fctx.Response.Body())
				}
				older := make(chan string, 1)
				go func() {
					state, _ := get("1")
					older <- state
				}()
				synctest.Wait()
				time.Sleep(time.Millisecond)
				get("2")
				storage.stalled.Store(true)
				close(written)
				synctest.Wait()
				require.True(t, storage.Holds(key))

				start := time.Now()
				state, body := get("3")
				require.Equal(t, cacheUnreachable, state)
				require.Equal(t, "3", body)
				require.Zero(t, time.Since(start), "it waited for the delete")
				require.Empty(t, older)
				require.Equal(t, cacheMiss, <-older, "its entry is still there")
				require.Equal(t, dropTimeout, time.Since(start))

				storage.stalled.Store(false)
				state, body = get("4")
				require.Equal(t, cacheMiss, state)
				require.Equal(t, "4", body)
				state, body = get("5")
				require.Equal(t, cacheHit, state)
				require.Equal(t, "4", body)
			})
		})
	}
}

// The app ends an entry for good, also when the Storage fails to delete it and the request that ended it stores nothing.
func Test_Cache_InvalidatedEntryIsNotServedWhenItsDeleteFails(t *testing.T) {
	t.Parallel()
	utils.StartTimeStampUpdater() // never ends, so not in the bubble
	synctest.Test(t, func(t *testing.T) {
		var fails atomic.Bool
		storage := &hookedStorage{Memory: storagetest.New(), onDelete: func(string) error {
			if fails.Load() {
				return errors.New("storage delete failed")
			}
			return nil
		}}
		app := fiber.New()
		app.Use(New(Config{Storage: storage, CacheInvalidator: func(c fiber.Ctx) bool { return c.Get("X-Version") == "2" }}))
		app.Get("/", func(c fiber.Ctx) error {
			if c.Get("X-Version") == "2" {
				return fiber.ErrInternalServerError
			}
			return c.SendString(c.Get("X-Version"))
		})
		get := func(version string) string {
			return string(cacheTestServe(app.Handler(), "/", "X-Version", version).Response.Body())
		}
		require.Equal(t, "1", get("1"))
		time.Sleep(time.Millisecond)
		fails.Store(true)
		get("2")
		require.Equal(t, "3", get("3"))
		require.Equal(t, "3", get("4"), "stored at the time the older one was ended")
	})
}

// A request that began before the app ended the entry may have read the old data, whenever its handler returns and
// whatever becomes of the request that ended it.
func Test_Cache_ResponseFromBeforeAnInvalidationIsNotStored(t *testing.T) {
	t.Parallel()
	key := cacheKeyVersion + "|GET|/entry"
	for _, external := range []bool{false, true} {
		for _, limit := range []bool{false, true} {
			for _, cacheControl := range []string{"", "no-cache"} {
				for _, newer := range []string{"stores", "fails", "is not storable"} {
					name := fmt.Sprintf("external=%t/MaxBytes=%t/Cache-Control=%s/the newer one %s", external, limit, cacheControl, newer)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						probe := &accountingProbe{}
						clock := cacheTestCClock() // stands still unless moved, as a coarse one does
						cfg := Config{
							KeyGenerator: pathKey, MaxBytes: 2000, DisableMaxBytes: !limit, accounting: probe.record, clock: clock.Now,
							CacheInvalidator: func(c fiber.Ctx) bool { return c.Get("X-Newer") != "" },
						}
						if external {
							cfg.Storage = storagetest.New()
						}
						app := fiber.New()
						app.Use(New(cfg))
						started, answer := make(chan struct{}), make(chan struct{})
						app.Get("/entry", func(c fiber.Ctx) error {
							if c.Get("X-Slow") != "" {
								close(started)
								<-answer
							}
							switch c.Get("X-Newer") {
							case "fails":
								return fiber.ErrInternalServerError
							case "is not storable":
								c.Set(fiber.HeaderCacheControl, noStore)
							default:
							}
							return c.SendString(c.Get("X-Version"))
						})
						handler := app.Handler()
						get := func(headers ...string) (string, string) {
							fctx := cacheTestServe(handler, "/entry", headers...)
							return cacheTestXCache(fctx), string(fctx.Response.Body())
						}
						older := make(chan string, 1)
						go func() {
							state, _ := get("X-Version", "old", "X-Slow", "1", fiber.HeaderCacheControl, cacheControl)
							older <- state
						}()
						apptest.Recv(t, started, 5*time.Second, "the older handler did not run")
						clock.Add(time.Millisecond)
						state, _ := get("X-Version", "1")
						require.Equal(t, cacheMiss, state)
						state, _ = get("X-Version", "2", "X-Newer", newer)
						if newer == "stores" {
							require.Equal(t, cacheMiss, state)
						}
						close(answer)
						require.Equal(t, cacheUnreachable, apptest.Recv(t, older, 5*time.Second, "the older request did not finish"))

						if newer != "stores" {
							if limit {
								cacheTestBRequireAccounting(t, probe, 0, 0)
							}
							state, _ = get("X-Version", "2")
							require.Equal(t, cacheMiss, state)
						}
						state, body := get()
						require.Equal(t, cacheHit, state)
						require.Equal(t, "2", body)
						if limit {
							cacheTestBRequireAccounting(t, probe, charged(key, 1, textPlain), 1)
						}
					})
				}
			}
		}
	}
}

// Nor does such a response make room for itself.
func Test_Cache_Memory_ResponseFromBeforeAnInvalidationEvictsNothing(t *testing.T) {
	t.Parallel()
	clock := cacheTestCClock()
	started, answer := make(chan struct{}), make(chan struct{})
	app := fiber.New()
	app.Use(New(Config{
		KeyGenerator: pathKey, clock: clock.Now, MaxBytes: 2 * charged(cacheKeyVersion+"|GET|/first", 1, textPlain),
		CacheInvalidator: func(c fiber.Ctx) bool { return c.Get("X-Invalidate") != "" },
	}))
	app.Get("/*", func(c fiber.Ctx) error {
		if c.Get("X-Slow") != "" {
			close(started)
			<-answer
		}
		if c.Get("X-Invalidate") != "" {
			return fiber.ErrInternalServerError
		}
		return c.SendString("x")
	})
	older := make(chan string, 1)
	go func() { older <- cacheTestXCache(cacheTestServe(app.Handler(), "/entry", "X-Slow", "1")) }()
	apptest.Recv(t, started, 5*time.Second, "the older handler did not run")
	clock.Add(time.Millisecond)
	require.Equal(t, cacheMiss, cacheTestCGet(t, app, "/entry").cache)
	cacheTestCGet(t, app, "/entry", "X-Invalidate", "1")
	require.Equal(t, cacheMiss, cacheTestCGet(t, app, "/first").cache)
	require.Equal(t, cacheMiss, cacheTestCGet(t, app, "/other").cache)
	close(answer)
	require.Equal(t, cacheUnreachable, apptest.Recv(t, older, 5*time.Second, "the older request did not finish"))
	require.Equal(t, cacheHit, cacheTestCGet(t, app, "/first").cache)
	require.Equal(t, cacheHit, cacheTestCGet(t, app, "/other").cache)
}

// The app ends the entry between the last look at the older response and its store: another request holds the lock
// meanwhile, for which the one that ends the entry waits first.
func Test_Cache_Memory_ResponseEndedRightBeforeItIsSetIsNotStored(t *testing.T) {
	t.Parallel()
	for _, limit := range []bool{false, true} {
		t.Run("MaxBytes="+strconv.FormatBool(limit), func(t *testing.T) {
			t.Parallel()
			gate := newCacheTestGate(true)
			var holds atomic.Bool
			probe := &accountingProbe{}
			asked, checked, answer := make(chan struct{}), make(chan struct{}), make(chan struct{})
			app := fiber.New()
			app.Use(New(Config{
				KeyGenerator: pathKey, MaxBytes: 2000, DisableMaxBytes: !limit,
				accounting: func(storedBytes uint, nodes int) {
					probe.record(storedBytes, nodes)
					if holds.CompareAndSwap(true, false) {
						gate.park()
					}
				},
				CacheInvalidator: func(c fiber.Ctx) bool {
					if c.Get("X-Version") != "2" {
						return false
					}
					close(asked)
					return true
				},
				ExpirationGenerator: func(c fiber.Ctx, _ *Config) time.Duration {
					if c.Get("X-Version") == "old" {
						close(checked)
					}
					return time.Hour
				},
			}))
			started := make(chan struct{})
			app.Get("/*", func(c fiber.Ctx) error {
				switch c.Get("X-Version") {
				case "old":
					close(started)
					<-answer
				case "2":
					return fiber.ErrInternalServerError
				default:
				}
				return c.SendString(c.Get("X-Version"))
			})
			handler := app.Handler()
			var requests sync.WaitGroup
			send := func(target, version string) {
				requests.Go(func() { cacheTestServe(handler, target, "X-Version", version) })
			}
			send("/entry", "old")
			apptest.Recv(t, started, 5*time.Second, "the older handler did not run")
			cacheTestServe(handler, "/entry", "X-Version", "1")
			holds.Store(true)
			send("/other", "1")
			apptest.Recv(t, gate.entered, 5*time.Second, "no request holds the lock")
			send("/entry", "2")
			apptest.Recv(t, asked, 5*time.Second, "the app was not asked")
			time.Sleep(10 * time.Millisecond) // for it to wait for the lock; the outcome does not depend on it
			close(answer)
			apptest.Recv(t, checked, 5*time.Second, "the older response was not made")
			time.Sleep(10 * time.Millisecond)
			close(gate.release)
			requests.Wait()
			cacheTestCRequireReply(t, cacheTestCGet(t, app, "/entry", "X-Version", "3"), cacheMiss, "3")
			if limit {
				entry, other := cacheKeyVersion+"|GET|/entry", cacheKeyVersion+"|GET|/other"
				cacheTestBRequireAccounting(t, probe, charged(entry, 1, textPlain)+charged(other, 1, textPlain), 2)
			}
		})
	}
}

// A response that is held up before it is written, here by the expiration, is older than one stored meanwhile.
func Test_Cache_OlderResponseDoesNotReplaceANewerEntry(t *testing.T) {
	t.Parallel()
	gate := newCacheTestGate(true)
	app, storage := cacheTestIParked(t, "", &Config{ExpirationGenerator: func(fiber.Ctx, *Config) time.Duration {
		gate.park()
		return time.Minute
	}})
	close(storage.gate.release)
	older := make(chan string, 1)
	go func() { older <- cacheTestXCache(cacheTestServe(app.Handler(), "/entry")) }()
	apptest.Recv(t, gate.entered, 5*time.Second, "the older response was not made")
	require.Equal(t, cacheMiss, cacheTestCGet(t, app, "/entry").cache)
	close(gate.release)
	require.Equal(t, cacheUnreachable, apptest.Recv(t, older, 5*time.Second, "the older request did not finish"))
	require.Equal(t, "xx", cacheTestCGet(t, app, "/entry").body)
}

func Test_storingKeys(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		storing := newStoringKeys(time.Now)
		plain := func(key string, began, answered uint64) bool {
			return storing.begin(t.Context(), key, &storingKey{began: began, answered: answered})
		}
		refresh := func(began, answered uint64) bool {
			return storing.begin(t.Context(), "a", &storingKey{began: began, answered: answered, refresh: true})
		}
		wait := func(began, answered uint64) <-chan bool {
			told := make(chan bool, 1)
			go func() { told <- refresh(began, answered) }()
			synctest.Wait()
			require.Empty(t, told)
			return told
		}

		require.True(t, plain("a", 1, 5))
		require.True(t, plain("b", 9, 10), "another key")
		require.False(t, plain("a", 5, 9), "the entry being written would do")
		require.False(t, refresh(4, 9), "side by side with the one that writes")
		second := wait(5, 20)
		require.False(t, refresh(6, 21), "side by side with the one that waits")
		third := wait(20, 30)
		require.False(t, <-second)
		storing.end("a", 31)
		require.True(t, <-third)
		fourth := wait(31, 40)
		storing.end("a", 41)
		require.True(t, <-fourth)
		storing.end("a", 45)
		require.NotContains(t, storing.writing, "a")

		require.False(t, refresh(1, 30), "older than what was written last")
		require.False(t, plain("a", 44, 50), "written since it began")
		require.True(t, refresh(1, 31))
		storing.end("a", 50)
		require.True(t, plain("a", 50, 51))

		// Ended by the app at 60: the one that writes, the one that waits, and what was answered by then.
		waiting := wait(51, 55)
		storing.invalidate("a", 60)
		require.False(t, <-waiting)
		require.True(t, storing.busy("a"))
		require.True(t, storing.dropped("a"))
		require.False(t, refresh(52, 59))
		require.False(t, plain("a", 59, 61))
		newer := wait(60, 60)
		storing.end("a", 62)
		require.True(t, <-newer)
		require.False(t, storing.dropped("a"))
		storing.end("a", 63)
		storing.invalidate("a", 70)
		require.NotContains(t, storing.writing, "a")
		require.False(t, plain("a", 69, 71), "began before the app ended the entry")
	})
}

func Test_storingKeys_ContextDone(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		storing := newStoringKeys(time.Now)
		require.True(t, storing.begin(t.Context(), "a", &storingKey{began: 1, answered: 5}))
		ctx, cancel := context.WithCancel(t.Context())
		told := make(chan bool, 1)
		go func() { told <- storing.begin(ctx, "a", &storingKey{began: 6, answered: 10, refresh: true}) }()
		synctest.Wait()
		require.Empty(t, told)
		cancel()
		require.False(t, <-told)

		// The next one waits in its place, also when the write failed or panicked: end runs either way.
		next := &storingKey{began: 6, answered: 11, refresh: true}
		require.True(t, storing.claim("a", next))
		require.True(t, storing.withdraw("a", next))

		// Its turn came just before its context ended: it writes, and frees the key.
		promoted := &storingKey{began: 7, answered: 11, refresh: true}
		require.True(t, storing.claim("a", promoted))
		storing.end("a", 12)
		require.True(t, storing.begin(ctx, "b", &storingKey{began: 7, answered: 11}), "nothing to wait for")
		require.False(t, storing.withdraw("a", promoted))
		require.True(t, <-promoted.turn)
		storing.end("a", 13)
		require.False(t, storing.withdraw("a", promoted))
		require.NotContains(t, storing.writing, "a")
	})
}

// A failed eviction puts its node back when the key has an entry again, which a store whose own node was evicted
// meanwhile may have written: the restored node, of the old size, neither stands in for that store's nor blocks it.
func Test_Cache_MaxBytes_RestoredNodeDoesNotTrackAnotherStore(t *testing.T) {
	t.Parallel()
	key := cacheKeyVersion + "|GET|/entry"
	second := charged(cacheKeyVersion+"|GET|/second", 10, textPlain)
	for _, takeBackFails := range []bool{false, true} {
		t.Run("takeBackFails="+strconv.FormatBool(takeBackFails), func(t *testing.T) {
			t.Parallel()
			gate := newCacheTestGate(true)
			storage := &hookedStorage{Memory: storagetest.New()}
			app, probe := fiber.New(), &accountingProbe{}
			app.Use(New(Config{
				ExpirationGenerator: stableAscendingExpiration(),
				KeyGenerator:        pathKey,
				MaxBytes:            charged(key, 1000, textPlain) + charged(cacheKeyVersion+"|GET|/first", 1000, textPlain),
				Storage:             storage,
				accounting:          probe.record,
			}))
			app.Get("/*", cacheTestISized)
			handler := app.Handler()
			require.Equal(t, cacheMiss, cacheTestCGet(t, app, "/entry", "X-Size", "10").cache)
			require.Equal(t, cacheMiss, cacheTestCGet(t, app, "/other", "X-Size", "1000").cache)

			// /second evicts the refresh's node before its body is written. The delete /first is parked in then fails,
			// before the refresh writes its metadata or while it fails to take its entry back out.
			first := make(chan string, 1)
			var firstCache, secondCache string
			var written atomic.Bool
			failFirst := func() {
				close(gate.release)
				firstCache = <-first
			}
			storage.onSet = func(k string, _ time.Duration) error {
				switch k {
				case bodyKey(key):
					secondCache = cacheTestXCache(cacheTestServe(handler, "/second", "X-Size", "10"))
				case key:
					written.Store(true)
					if !takeBackFails {
						failFirst()
					}
				default:
				}
				return nil
			}
			storage.onDelete = func(k string) error {
				if k == key && gate.park() {
					return errors.New("storage unavailable")
				}
				if k == bodyKey(key) && takeBackFails && written.Load() {
					failFirst()
					return errors.New("storage unavailable")
				}
				return nil
			}

			go func() { first <- cacheTestXCache(cacheTestServe(handler, "/first", "X-Size", "1000")) }()
			apptest.Recv(t, gate.entered, 5*time.Second, "the eviction of /entry did not start")
			refreshed := cacheTestServe(handler, "/entry", "X-Size", "1000", fiber.HeaderCacheControl, "no-cache")

			require.Equal(t, cacheUnreachable, firstCache)
			require.Equal(t, cacheMiss, secondCache)
			if takeBackFails {
				require.Equal(t, 1, bodiesOfSize(storage.Memory, 1000))
				cacheTestBRequireAccounting(t, probe, second+charged(key, 1000, textPlain), 2)
				return
			}
			require.Equal(t, cacheUnreachable, cacheTestXCache(refreshed), "the entry it stored was taken back out")
			require.Zero(t, bodiesOfSize(storage.Memory, 1000))
			cacheTestBRequireAccounting(t, probe, second, 1)
		})
	}
}

// A response with no room beside the stores in flight is left unstored before any node is popped, its own included,
// so nothing is put back or read back.
func Test_Cache_MaxBytes_NoSpaceLeavesTheHeapAlone(t *testing.T) {
	t.Parallel()
	key := cacheKeyVersion + "|GET|/entry"
	app, probe := fiber.New(), &accountingProbe{}
	var entered atomic.Bool
	var reads atomic.Int32
	var refreshed string
	storage := &hookedStorage{Memory: storagetest.New()}
	storage.onGet = func(k string) error {
		if k == key {
			reads.Add(1)
		}
		return nil
	}
	// The manifest is written between the reservation and the node.
	storage.onSet = func(k string, _ time.Duration) error {
		if strings.HasPrefix(k, manifestKeyPrefix) && entered.CompareAndSwap(false, true) {
			reads.Store(0)
			refreshed = cacheTestXCache(cacheTestServe(app.Handler(), "/entry", "X-Size", "1000", fiber.HeaderCacheControl, "no-cache"))
		}
		return nil
	}
	app.Use(New(Config{KeyGenerator: pathKey, MaxBytes: 1500, Storage: storage, accounting: probe.record}))
	app.Get("/entry", cacheTestISized)
	app.Get("/inflight", func(c fiber.Ctx) error {
		c.Vary(fiber.HeaderAccept)
		return cacheTestISized(c)
	})

	require.Equal(t, cacheMiss, cacheTestCGet(t, app, "/entry", "X-Size", "10").cache)
	require.Equal(t, cacheMiss, cacheTestCGet(t, app, "/inflight", "X-Size", "1000").cache)
	require.Equal(t, cacheUnreachable, refreshed)
	require.Equal(t, int32(1), reads.Load(), "only its lookup reads the entry")
	require.Equal(t, 2, probe.nodes())
	require.Equal(t, cacheHit, cacheTestCGet(t, app, "/entry").cache)
}

// The in-memory store offers no seam between the two steps, so this one races
// for real: distinct keys, every store evicting, then a count of what is held.
func Test_Cache_MaxBytes_ConcurrentStoresStayWithinLimit(t *testing.T) {
	t.Parallel()
	const (
		bodySize = 1024
		maxBytes = 8 * bodySize
		workers  = 16
		perWork  = 4000
	)

	app := fiber.New()
	app.Use(New(Config{Expiration: time.Hour, MaxBytes: maxBytes}))
	app.Get("/*", func(c fiber.Ctx) error { return c.Send(make([]byte, bodySize)) })
	handler := app.Handler()

	get := func(target, cacheControl string) int {
		return cacheTestServe(handler, target, fiber.HeaderCacheControl, cacheControl).Response.StatusCode()
	}

	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() {
			for i := range perWork {
				get(fmt.Sprintf("/%d/%d", worker, i), "")
			}
		})
	}
	wg.Wait()

	held := 0
	for worker := range workers {
		for i := range perWork {
			if get(fmt.Sprintf("/%d/%d", worker, i), "only-if-cached") == fiber.StatusOK {
				held += bodySize
			}
		}
	}
	require.LessOrEqual(t, held, maxBytes)
}

// What exceeds MaxBytes once every node is popped is reserved by stores still in
// flight: the popped entries stay stored and counted, and the response is served
// without being stored.
func Test_Cache_MaxBytes_NoSpaceKeepsPoppedEntriesTracked(t *testing.T) {
	t.Parallel()
	gate := newCacheTestGate(true)
	storage := cacheTestParkedDelete(cacheKeyVersion+"|GET|/first/200", gate, nil)
	charge := func(target string, size int) uint {
		return charged(cacheKeyVersion+"|GET|"+target, size, textPlain)
	}
	// Room for /second, /third and /inflight, so /inflight evicts /first.
	maxBytes := charge("/second/200", 200) + charge("/third/200", 200) + charge("/inflight/600", 600)
	probe := &accountingProbe{}
	app := fiber.New()
	app.Use(New(Config{
		ExpirationGenerator: stableAscendingExpiration(),
		KeyGenerator:        pathKey,
		MaxBytes:            maxBytes,
		Storage:             storage,
		accounting:          probe.record,
	}))
	app.Get("/:name/:size", func(c fiber.Ctx) error { return c.Send(make([]byte, fiber.Params[int](c, "size"))) })

	for _, target := range []string{"/first/200", "/second/200", "/third/200"} {
		resp := apptest.Do(t, app, target)
		require.Equal(t, cacheMiss, resp.Header.Get("X-Cache"))
		require.NoError(t, resp.Body.Close())
	}

	// Reserves its room and stops while it deletes the entry it evicted.
	inFlightDone := make(chan struct{})
	var inFlightResp *http.Response
	var inFlightErr error
	go func() {
		inFlightResp, inFlightErr = app.Test(httptest.NewRequest(fiber.MethodGet, "/inflight/600", http.NoBody))
		close(inFlightDone)
	}()
	<-gate.entered

	released := false
	defer func() {
		if !released {
			close(gate.release)
		}
	}()

	// /inflight's reservation and /nospace do not fit, whatever is evicted.
	resp := apptest.Expect(t, app, "/nospace/600", fiber.StatusOK)
	require.Equal(t, cacheUnreachable, resp.Header.Get("X-Cache"))
	require.NoError(t, resp.Body.Close())
	require.Equal(t, maxBytes, probe.counted(), "the entries that stay stored must stay counted")
	require.Equal(t, 2, probe.nodes(), "the entries that stay stored must stay evictable")

	// A refresh still finds the node its entry recorded and takes over its share.
	refresh := httptest.NewRequest(fiber.MethodGet, "/third/200", http.NoBody)
	refresh.Header.Set(fiber.HeaderCacheControl, "no-cache")
	resp = apptest.Do(t, app, refresh)
	require.Equal(t, cacheMiss, resp.Header.Get("X-Cache"))
	require.NoError(t, resp.Body.Close())
	require.Equal(t, maxBytes, probe.counted())
	require.Equal(t, 2, probe.nodes())

	close(gate.release)
	released = true
	<-inFlightDone
	require.NoError(t, inFlightErr)
	require.Equal(t, cacheMiss, inFlightResp.Header.Get("X-Cache"))
	require.NoError(t, inFlightResp.Body.Close())

	// Needs the room of both entries and of the one that was in flight.
	resp = apptest.Do(t, app, "/later/1000")
	require.Equal(t, cacheMiss, resp.Header.Get("X-Cache"))
	require.NoError(t, resp.Body.Close())
	require.Equal(t, charge("/later/1000", 1000), probe.counted())
	require.Equal(t, 1, probe.nodes())

	for _, target := range []string{"/second/200", "/third/200", "/inflight/600"} {
		req := httptest.NewRequest(fiber.MethodGet, target, http.NoBody)
		req.Header.Set(fiber.HeaderCacheControl, "only-if-cached")
		resp = apptest.Do(t, app, req)
		require.Equal(t, fiber.StatusGatewayTimeout, resp.StatusCode, "%s must have been evicted", target)
		require.NoError(t, resp.Body.Close())
	}
}

// An eviction deletes its key whatever the key holds by then, as a Storage has no conditional delete, so it takes out
// a replacement a refresh stored while that delete was pending, rather than leave it counted without its entry. When
// taking it out fails, its node goes back only for an entry still held, here removed by the eviction's delete, or one
// a failing read cannot rule out, which stays counted for a later eviction to retry.
func Test_Cache_MaxBytes_ReplacementStoredWhileItsKeyIsEvictedIsTakenOut(t *testing.T) {
	t.Parallel()
	sized := func(c fiber.Ctx) error { return c.Send(make([]byte, fiber.Params[int](c, "size"))) }
	for _, tc := range []struct {
		name                 string
		tracked              []string // what stays counted once the eviction is done
		failDelete, failRead bool     // the delete that takes /first out, and the read that would put its node back
	}{
		{name: "taken out", tracked: []string{"/evicting/100"}},
		{name: "the delete fails", tracked: []string{"/evicting/100"}, failDelete: true},
		{
			name: "the delete and the read back fail", tracked: []string{"/first/100", "/evicting/100"},
			failDelete: true, failRead: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			firstKey := cacheKeyVersion + "|GET|/first/100"
			gate := newCacheTestGate(true)
			storage := cacheTestParkedDelete(firstKey, gate, nil)
			var failDelete, failRead atomic.Bool // set once the eviction's delete of /first has parked
			parked := storage.onDelete
			storage.onDelete = func(k string) error {
				if k == firstKey && failDelete.Load() {
					return errors.New("storage unavailable")
				}
				return parked(k)
			}
			storage.onGet = func(k string) error {
				if k == firstKey && failRead.Load() {
					return errors.New("storage unavailable")
				}
				return nil
			}
			charge := func(target string) uint { return charged(cacheKeyVersion+"|GET|"+target, 100, textPlain) }
			probe := &accountingProbe{}
			app := fiber.New()
			// Room for /second beside /evicting: /evicting evicts /first alone, and the refresh of /first evicts
			// /second.
			app.Use(New(Config{
				ExpirationGenerator: stableAscendingExpiration(),
				KeyGenerator:        pathKey,
				MaxBytes:            charge("/second/100") + charge("/evicting/100"),
				Storage:             storage,
				accounting:          probe.record,
			}))
			app.Get("/:name/:size", sized)
			for _, target := range []string{"/first/100", "/second/100"} {
				require.Equal(t, cacheMiss, apptest.Expect(t, app, target, fiber.StatusOK).Header.Get("X-Cache"))
			}

			// Stops while it deletes /first.
			evicted := make(chan error, 1)
			go func() {
				resp, err := app.Test(apptest.Req(fiber.MethodGet, "/evicting/100"))
				if err == nil {
					err = resp.Body.Close()
				}
				evicted <- err
			}()
			<-gate.entered
			released := false
			defer func() {
				if !released {
					close(gate.release)
				}
			}()

			refresh := cacheTestAGetCC("/first/100", "no-cache")
			require.Equal(t, cacheMiss, apptest.Expect(t, app, refresh, fiber.StatusOK).Header.Get("X-Cache"))
			failDelete.Store(tc.failDelete)
			failRead.Store(tc.failRead)
			close(gate.release)
			released = true
			require.NoError(t, apptest.Recv(t, evicted, 5*time.Second, "the evicting request did not finish"))

			var counted uint
			for _, target := range tc.tracked {
				counted += charge(target)
			}
			require.Equal(t, len(tc.tracked), probe.nodes())
			require.Equal(t, counted, probe.counted())
			require.Equal(t, 1, bodiesOfSize(storage.Memory, 100), "only /evicting is held")
			failDelete.Store(false)
			failRead.Store(false)
			apptest.Expect(t, app, cacheTestAGetCC("/first/100", "only-if-cached"), fiber.StatusGatewayTimeout)
		})
	}
}

// skipEmptySetStorage drops the write of an empty value, as several fiber.Storage backends do.
type skipEmptySetStorage struct{ *storagetest.Memory }

func (s skipEmptySetStorage) SetWithContext(ctx context.Context, key string, value []byte, exp time.Duration) error {
	if len(value) == 0 {
		return nil
	}
	return s.Memory.SetWithContext(ctx, key, value, exp)
}

// Two stores of one key write the body and the metadata unlocked, so a hit can find the body of the
// other; and a bodiless replacement must not be served around the body it replaced.
func Test_CacheStorage_HitServesNoBodyOfAnotherStore(t *testing.T) {
	t.Parallel()
	key := defaultKey("/")
	// With and without MaxBytes: an entry carries its generation either way.
	for _, unlimited := range []bool{false, true} {
		suffix := "/unlimited=" + strconv.FormatBool(unlimited)
		t.Run("metadata of one store, body of another"+suffix, func(t *testing.T) {
			t.Parallel()
			storage := storagetest.New()
			var calls atomic.Int32
			app := fiber.New()
			app.Use(New(Config{Storage: storage, DisableMaxBytes: unlimited}))
			app.Get("/", func(c fiber.Ctx) error {
				if calls.Add(1) == 2 {
					c.Type("html")
					return c.SendString("<script>")
				}
				return c.SendString("text")
			})

			cacheTestCRequireReply(t, cacheTestCGet(t, app, "/"), cacheMiss, "text")
			storage.Mu.RLock()
			first := storage.Data[key]
			storage.Mu.RUnlock()
			require.NotEmpty(t, first)
			revalidated := cacheTestCGet(t, app, "/", fiber.HeaderCacheControl, "no-cache")
			cacheTestCRequireReply(t, revalidated, cacheMiss, "<script>")
			storage.Mu.Lock()
			storage.Data[key] = first
			storage.Mu.Unlock()

			cacheTestCRequireReply(t, cacheTestCGet(t, app, "/"), cacheMiss, "text")
		})

		t.Run("bodiless replacement"+suffix, func(t *testing.T) {
			t.Parallel()
			var moved atomic.Bool
			app := fiber.New()
			app.Use(New(Config{Storage: skipEmptySetStorage{storagetest.New()}, DisableMaxBytes: unlimited}))
			app.Get("/", func(c fiber.Ctx) error {
				if moved.Load() {
					return c.Redirect().Status(fiber.StatusMovedPermanently).To("/new")
				}
				return c.SendString("page")
			})

			cacheTestCRequireReply(t, cacheTestCGet(t, app, "/"), cacheMiss, "page")
			moved.Store(true)
			redirect := cacheTestCGet(t, app, "/", fiber.HeaderCacheControl, "no-cache")
			require.Equal(t, fiber.StatusMovedPermanently, redirect.status)
			got := cacheTestCGet(t, app, "/")
			require.Equal(t, fiber.StatusMovedPermanently, got.status)
			require.NotEqual(t, "page", got.body)
		})
	}
}
