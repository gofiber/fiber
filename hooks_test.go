package fiber

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/hex"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/shamaton/msgpack/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
	"github.com/valyala/fasthttp/prefork"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/loggertest"
	"github.com/gofiber/fiber/v3/log"
)

const testMountPath = "/api"

func testSimpleHandler(c Ctx) error {
	return c.SendString("simple")
}

func Test_Hook_OnRoute(t *testing.T) {
	t.Parallel()
	app := New()

	app.Hooks().OnRoute(func(r Route) error {
		require.Empty(t, r.Name)

		return nil
	})

	app.Get("/", testSimpleHandler).Name("x")

	subApp := New()
	subApp.Get("/test", testSimpleHandler)

	app.Use("/sub", subApp)
}

func Test_Hook_OnRoute_Mount(t *testing.T) {
	t.Parallel()
	app := New()
	subApp := New()
	app.Use("/sub", subApp)

	subApp.Hooks().OnRoute(func(r Route) error {
		require.Equal(t, "/sub/test", r.Path)

		return nil
	})

	app.Hooks().OnRoute(func(r Route) error {
		require.Equal(t, "/", r.Path)

		return nil
	})

	app.Get("/", testSimpleHandler).Name("x")
	subApp.Get("/test", testSimpleHandler)
}

func Test_Hook_OnName(t *testing.T) {
	t.Parallel()
	app := New()
	var names string
	app.Hooks().OnName(func(r Route) error {
		names += r.Name
		return nil
	})
	app.Get("/", testSimpleHandler).Name("index")
	subApp := New()
	subApp.Get("/test", testSimpleHandler)
	subApp.Get("/test2", testSimpleHandler)
	app.Use("/sub", subApp)
	require.Equal(t, "index", names)
}

func Test_Hook_OnName_Error(t *testing.T) {
	t.Parallel()
	app := New()

	app.Hooks().OnName(func(_ Route) error { return errors.New("unknown error") })

	require.PanicsWithError(t, "unknown error", func() { app.Get("/", testSimpleHandler).Name("index") })
}

func Test_Hook_OnGroup(t *testing.T) {
	t.Parallel()
	app := New()
	var prefixes string
	app.Hooks().OnGroup(func(g Group) error {
		prefixes += g.Prefix
		return nil
	})
	grp := app.Group("/x").Name("x.")
	grp.Group("/a")
	require.Equal(t, "/x/x/a", prefixes)
}

func Test_Hook_OnGroup_Mount(t *testing.T) {
	t.Parallel()
	app := New()
	micro := New()
	micro.Use("/john", app)

	app.Hooks().OnGroup(func(g Group) error {
		require.Equal(t, "/john/v1", g.Prefix)
		return nil
	})

	v1 := app.Group("/v1")
	v1.Get("/doe", func(c Ctx) error { return c.SendStatus(StatusOK) })
}

// Test_Hook_MountReportsServedPaths pins that the hooks of a mounted app are handed its routes and groups as the router
// serves them: under the mounts of every app above it, and with the routing settings of the outermost one.
func Test_Hook_MountReportsServedPaths(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		config Config // of the outermost app
		mounts string // the path of each mount from the outermost app inwards, separated by a space
		prefix string
		url    string
	}{
		{mounts: "/api", prefix: "/api/Admin", url: "/api/admin/users/5"},
		{mounts: "/Api/", prefix: "/Api/Admin", url: "/api/admin/users/5"},
		{mounts: "api", prefix: "/api/Admin", url: "/api/admin/users/5"},
		{mounts: "/", prefix: "/Admin", url: "/admin/users/5"},
		{mounts: "", prefix: "/Admin", url: "/admin/users/5"},
		{mounts: "/v1/:Tenant", prefix: "/v1/:Tenant/Admin", url: "/v1/acme/admin/users/5"},
		{mounts: "/Api", config: Config{StrictRouting: true}, prefix: "/Api/Admin", url: "/api/admin/users/5/"},
		{mounts: "/Api", config: Config{CaseSensitive: true}, prefix: "/Api/Admin", url: "/Api/Admin/Users/5"},
		{mounts: "/50%", config: Config{UnescapePath: true}, prefix: "/50%/Admin", url: "/50%25/admin/users/5"},
		{mounts: "Api / /:Tenant/", prefix: "/Api/:Tenant/Admin", url: "/api/acme/admin/users/5"},
		{mounts: "/A /B", config: Config{CaseSensitive: true}, prefix: "/A/B/Admin", url: "/A/B/Admin/Users/5"},
	} {
		for _, by := range []struct {
			own        Config // of the mounted apps
			name       string
			innerFirst bool
			onGroup    bool
		}{
			{name: "outer mount first"},
			{name: "inner mount first", innerFirst: true},
			{name: "on groups", onGroup: true},
			{name: "other settings", own: Config{CaseSensitive: true, StrictRouting: true, UnescapePath: true}},
		} {
			t.Run(fmt.Sprintf("%q as %s, %s", tc.mounts, tc.url, by.name), func(t *testing.T) {
				t.Parallel()
				mounts := strings.Split(tc.mounts, " ")
				apps := []*App{New(tc.config)}
				for range mounts {
					apps = append(apps, New(by.own))
				}
				app, sub := apps[0], apps[len(mounts)]
				for i := range mounts {
					at := i
					if by.innerFirst {
						at = len(mounts) - 1 - i
					}
					if by.onGroup {
						apps[at].Group(mounts[at]).Use("/", apps[at+1])
					} else {
						apps[at].Use(mounts[at], apps[at+1])
					}
				}

				var routes []Route
				onRoute := func(r Route) error { routes = append(routes, r); return nil }
				sub.Hooks().OnRoute(onRoute)
				sub.Hooks().OnName(onRoute)
				var prefixes []string
				onGroup := func(g Group) error { prefixes = append(prefixes, g.Prefix); return nil }
				sub.Hooks().OnGroup(onGroup)
				sub.Hooks().OnGroupName(onGroup)

				sub.Group("Admin").Name("admin.").Get("/Users/:ID/", testSimpleHandler).Name("user")
				apptest.Expect(t, app, tc.url, StatusOK)
				served := app.GetRoute("admin.user")
				require.Equal(t, tc.prefix+"/Users/:ID/", served.Path)

				require.Equal(t, []string{tc.prefix, tc.prefix}, prefixes)
				require.Len(t, routes, 3, "the GET route, its name and its automatic HEAD route")
				for _, r := range append(routes, served) {
					require.Equal(t, served.Path, r.Path)
					require.Equal(t, served.Params, r.Params)
					url, err := r.URL(Map{"Tenant": "acme", "ID": 5})
					require.NoError(t, err)
					require.Equal(t, tc.url, url)
				}
			})
		}
	}
}

// Test_Hook_DomainMountReportsSettingsAbove is the counterpart of Test_Hook_MountReportsServedPaths for a mount on a
// domain router, which takes the routes of the app when it is mounted and serves none registered later.
func Test_Hook_DomainMountReportsSettingsAbove(t *testing.T) {
	t.Parallel()
	app, sub := New(Config{CaseSensitive: true, StrictRouting: true}), New()
	app.Domain("api.example.com").Use("/Api", sub)

	var reported Route
	sub.Hooks().OnRoute(func(r Route) error { reported = r; return nil })
	sub.Get("/Users/:ID/", testSimpleHandler)
	url, err := reported.URL(Map{"ID": 5})
	require.NoError(t, err)
	require.Equal(t, "/Api/Users/5/", url)
}

// Test_Hook_MountCycle pins that registering a route in a mount cycle, which panics once an app of it starts, returns.
func Test_Hook_MountCycle(t *testing.T) {
	t.Parallel()
	one, two := New(), New()
	one.Use("/two", two)
	two.Use("/one", one)

	var reported int
	one.Hooks().OnRoute(func(Route) error { reported++; return nil })
	apptest.Bounded(t, boundedTimeout, "a route in a mount cycle", func() { one.Get("/x", testSimpleHandler) })
	require.Equal(t, 1, reported)
}

func Test_Hook_OnGroupName(t *testing.T) {
	t.Parallel()
	app := New()
	var groupNames, routeNames string
	app.Hooks().OnGroupName(func(g Group) error {
		groupNames += g.name
		return nil
	})
	app.Hooks().OnName(func(r Route) error {
		routeNames += r.Name
		return nil
	})
	grp := app.Group("/x").Name("x.")
	grp.Get("/test", testSimpleHandler).Name("test")
	grp.Get("/test2", testSimpleHandler)
	require.Equal(t, "x.", groupNames)
	require.Equal(t, "x.test", routeNames)
}

func Test_Hook_OnGroupName_Error(t *testing.T) {
	t.Parallel()
	app := New()

	app.Hooks().OnGroupName(func(_ Group) error { return errors.New("unknown error") })

	require.PanicsWithError(t, "unknown error", func() { _ = app.Group("/x").Name("x.") })
	require.True(t, app.mutex.TryLock(), "app mutex is still held after the hook error")
	app.mutex.Unlock()
}

func Test_Hook_OnPreShutdown(t *testing.T) {
	t.Parallel()
	app := New()
	var calls string
	app.Hooks().OnPreShutdown(func() error {
		calls += "pre-shutdown"
		return nil
	})
	require.NoError(t, app.Shutdown())
	require.Equal(t, "pre-shutdown", calls)
}

func Test_Hook_OnPostShutdown(t *testing.T) {
	t.Parallel()
	t.Run("should execute post shutdown hook with error", func(t *testing.T) {
		t.Parallel()
		app := New()
		expectedErr := errors.New("test shutdown error")

		hookCalled := make(chan error, 1)
		defer close(hookCalled)

		app.Hooks().OnPostShutdown(func(err error) error {
			hookCalled <- err
			return nil
		})

		go func() {
			if err := app.Listen(":0"); err != nil {
				return
			}
		}()

		time.Sleep(100 * time.Millisecond)

		app.hooks.executeOnPostShutdownHooks(expectedErr)

		require.Equal(t, expectedErr, apptest.Recv(t, hookCalled, time.Second, "hook execution timeout"))

		require.NoError(t, app.Shutdown())
	})

	t.Run("should execute multiple hooks in order", func(t *testing.T) {
		t.Parallel()
		app := New()

		execution := make([]int, 0)

		app.Hooks().OnPostShutdown(func(_ error) error {
			execution = append(execution, 1)
			return nil
		})

		app.Hooks().OnPostShutdown(func(_ error) error {
			execution = append(execution, 2)
			return nil
		})

		app.hooks.executeOnPostShutdownHooks(nil)

		require.Len(t, execution, 2, "expected 2 hooks to execute")
		require.Equal(t, []int{1, 2}, execution, "hooks executed in wrong order")
	})

	t.Run("should handle hook error", func(t *testing.T) {
		t.Parallel()
		app := New()
		hookErr := errors.New("hook error")

		app.Hooks().OnPostShutdown(func(_ error) error { return hookErr })

		// Should not panic
		app.hooks.executeOnPostShutdownHooks(nil)
	})
}

func Test_Hook_OnListen(t *testing.T) {
	t.Parallel()
	app := New()
	var calls string
	app.Hooks().OnListen(func(_ ListenData) error {
		calls += "ready"
		return nil
	})
	go func() {
		time.Sleep(1000 * time.Millisecond)
		assert.NoError(t, app.Shutdown())
	}()
	require.NoError(t, app.Listen(":0"))
	require.Equal(t, "ready", calls)
}

func Test_ListenDataMetadata(t *testing.T) {
	t.Parallel()
	app := New(Config{AppName: "meta"})
	app.handlersCount = 42

	cfg := ListenConfig{EnablePrefork: true}
	childPIDs := []int{11, 22}
	listenData := app.prepareListenData(":3030", true, &cfg, childPIDs)
	// requireMeta requires data to hold what the app and listen config above set.
	requireMeta := func(data *ListenData) {
		require.Equal(t, globalIpv4Addr, data.Host)
		require.Equal(t, "3030", data.Port)
		require.True(t, data.TLS)
		require.Equal(t, Version, data.Version)
		require.Equal(t, "meta", data.AppName)
		require.Equal(t, 42, data.HandlerCount)
		require.Equal(t, runtime.GOMAXPROCS(0), data.ProcessCount)
		require.Equal(t, os.Getpid(), data.PID)
		require.True(t, data.Prefork)
		require.Equal(t, childPIDs, data.ChildPIDs)
		require.Equal(t, app.config.ColorScheme, data.ColorScheme)
	}

	app.Hooks().OnListen(func(data ListenData) error {
		requireMeta(&data)
		return nil
	})
	app.runOnListenHooks(listenData)

	app.Hooks().OnPreStartupMessage(func(data *PreStartupMessageData) error {
		requireMeta(data.ListenData)
		data.ResetEntries()

		data.AddInfo("custom", "Custom Info", "value", 3)
		data.AddInfo("other", "Other Info", "value", 2)

		return nil
	})

	pre := newPreStartupMessageData(listenData)
	require.NoError(t, app.hooks.executeOnPreStartupMessageHooks(pre))

	require.Equal(t, "value", pre.entries[0].value)
	require.Equal(t, "Custom Info", pre.entries[0].title)
	require.Equal(t, 3, pre.entries[0].priority)

	require.Equal(t, "value", pre.entries[1].value)
	require.Equal(t, "Other Info", pre.entries[1].title)
	require.Equal(t, 2, pre.entries[1].priority)
	require.False(t, pre.PreventDefault)
}

// rootMiscARunPreStartupHook registers hook as the only OnPreStartupMessage
// hook of a new app and executes the app's hooks on a blank
// PreStartupMessageData, whose entries are reset before hook runs. The
// assertions live in hook, which must not fail.
func rootMiscARunPreStartupHook(t *testing.T, hook func(data *PreStartupMessageData)) {
	t.Helper()
	app := New()
	app.Hooks().OnPreStartupMessage(func(data *PreStartupMessageData) error {
		data.ResetEntries()
		hook(data)
		return nil
	})

	pre := newPreStartupMessageData(&ListenData{})
	require.NoError(t, app.hooks.executeOnPreStartupMessageHooks(pre))
}

func Test_ListenData_Hook_HelperFunctions(t *testing.T) {
	t.Parallel()
	t.Run("EntryKeys", func(t *testing.T) {
		t.Parallel()
		rootMiscARunPreStartupHook(t, func(data *PreStartupMessageData) {
			data.AddInfo("key1", "Title 1", "Value 1", 1)
			data.AddInfo("key2", "Title 2", "Value 2", 2)
			keys := data.EntryKeys()
			require.Len(t, keys, 2)
			require.Equal(t, "key1", keys[0])
			require.Equal(t, "key2", keys[1])
		})
	})

	t.Run("ResetEntries", func(t *testing.T) {
		t.Parallel()
		rootMiscARunPreStartupHook(t, func(data *PreStartupMessageData) {
			data.AddInfo("key1", "Title 1", "Value 1", 1)
			data.AddInfo("key2", "Title 2", "Value 2", 2)
			require.Len(t, data.entries, 2)
			data.ResetEntries()
			require.Empty(t, data.entries)
		})
	})

	// AddInfo, AddWarning and AddError differ only in the level they record.
	for _, tc := range []struct {
		add   func(data *PreStartupMessageData, key, title, value string, priority ...int)
		name  string
		level StartupMessageLevel
	}{
		{name: "AddInfo", add: (*PreStartupMessageData).AddInfo, level: StartupMessageLevelInfo},
		{name: "AddWarning", add: (*PreStartupMessageData).AddWarning, level: StartupMessageLevelWarning},
		{name: "AddError", add: (*PreStartupMessageData).AddError, level: StartupMessageLevelError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rootMiscARunPreStartupHook(t, func(data *PreStartupMessageData) {
				tc.add(data, "key1", "Title 1", "Value 1", 1)
				require.Len(t, data.entries, 1)
				require.Equal(t, "key1", data.entries[0].key)
				require.Equal(t, "Title 1", data.entries[0].title)
				require.Equal(t, "Value 1", data.entries[0].value)
				require.Equal(t, 1, data.entries[0].priority)
				require.Equal(t, tc.level, data.entries[0].level)
			})
		})
	}

	t.Run("AddInfo-UpdateExisting", func(t *testing.T) {
		t.Parallel()
		rootMiscARunPreStartupHook(t, func(data *PreStartupMessageData) {
			data.AddInfo("key1", "Title 1", "Value 1", 1)
			data.AddInfo("key1", "Updated Title", "Updated Value", 2)
			require.Len(t, data.entries, 1)
			require.Equal(t, "key1", data.entries[0].key)
			require.Equal(t, "Updated Title", data.entries[0].title)
			require.Equal(t, "Updated Value", data.entries[0].value)
			require.Equal(t, 2, data.entries[0].priority)
		})
	})

	t.Run("DeleteEntry", func(t *testing.T) {
		t.Parallel()
		rootMiscARunPreStartupHook(t, func(data *PreStartupMessageData) {
			data.AddInfo("key1", "Title 1", "Value 1", 1)
			data.AddInfo("key2", "Title 2", "Value 2", 2)
			require.Len(t, data.entries, 2)
			data.DeleteEntry("key1")
			require.Len(t, data.entries, 1)
			require.Equal(t, "key2", data.entries[0].key)

			data.DeleteEntry("key-not-exist") // should not panic
			require.Len(t, data.entries, 1)
		})
	})
}

// conventions:ignore parallel: sets the package-level testPreforkMaster flag
func Test_Hook_OnListenPrefork(t *testing.T) {
	enableTestPreforkMaster(t)

	app := New()
	var calls string
	app.Hooks().OnListen(func(_ ListenData) error {
		calls += "ready"
		return nil
	})
	require.ErrorIs(t, app.Listen(":0", ListenConfig{
		DisableStartupMessage:   true,
		EnablePrefork:           true,
		PreforkRecoverThreshold: 1,
	}), prefork.ErrOverRecovery)
	require.Equal(t, "ready", calls)
}

// conventions:ignore parallel: sets the package-level testPreforkMaster and testOnPrefork flags
func Test_Hook_OnHook(t *testing.T) {
	app := New()

	enableTestPreforkMaster(t)
	enableTestOnPrefork(t)

	app.Hooks().OnFork(func(pid int) error {
		require.Equal(t, 1, pid)
		return nil
	})

	require.ErrorIs(t, app.prefork(":0", nil, &ListenConfig{
		DisableStartupMessage:   true,
		EnablePrefork:           true,
		PreforkRecoverThreshold: 1,
	}), prefork.ErrOverRecovery)
}

func Test_Hook_OnMount(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/", testSimpleHandler).Name("x")

	subApp := New()
	subApp.Get("/test", testSimpleHandler)

	subApp.Hooks().OnMount(func(parent *App) error {
		require.Empty(t, parent.mountFields.mountPath)

		return nil
	})

	app.Use("/sub", subApp)
}

func Test_Hook_OnBindReportsEachBind(t *testing.T) {
	t.Parallel()
	app := New()
	var reports []BindData
	app.Hooks().OnBind(func(_ Ctx, data BindData) { reports = append(reports, data) })
	c := apptest.Ctx(t, app)
	c.Request().Header.Set(HeaderContentType, MIMEApplicationJSON)
	c.Request().SetBody([]byte(`{}`))
	var h struct {
		A string `header:"A"`
	}
	require.NoError(t, c.Bind().WithAutoHandling().Header(&h))
	// Auto handling stays on for the later binds of the request until it is turned off; a report has it as it is then.
	require.NoError(t, c.Bind().WithoutAutoHandling().Body(&h)) // Body reports once, not again through JSON
	require.Error(t, c.Bind().Custom("missing", &h))
	require.Equal(t, []BindData{
		{Out: &h, Source: BindSourceHeader, AutoHandling: true},
		{Out: &h, Source: BindSourceBody},
	}, reports)
}

// Test_Hook_OnBindSources binds, with each Bind method, a request that fills every source with a JSON body. A bind
// is reported before it decodes anything, so the body formats that fail on that body are reported all the same.
func Test_Hook_OnBindSources(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		bind      func(b *Bind, out any) error
		name      string
		source    string // "" for a method that reports nothing
		mediaType string
	}{
		{name: "Header", bind: (*Bind).Header, source: BindSourceHeader},
		{name: "Cookie", bind: (*Bind).Cookie, source: BindSourceCookie},
		{name: "Query", bind: (*Bind).Query, source: BindSourceQuery},
		{name: "URI", bind: (*Bind).URI, source: BindSourceURI},
		{name: "Body", bind: (*Bind).Body, source: BindSourceBody},
		{name: "JSON", bind: (*Bind).JSON, source: BindSourceBody, mediaType: MIMEApplicationJSON},
		{name: "XML", bind: (*Bind).XML, source: BindSourceBody, mediaType: MIMEApplicationXML},
		{name: "Form", bind: (*Bind).Form, source: BindSourceBody, mediaType: MIMEApplicationForm},
		{name: "CBOR", bind: (*Bind).CBOR, source: BindSourceBody, mediaType: MIMEApplicationCBOR},
		{name: "MsgPack", bind: (*Bind).MsgPack, source: BindSourceBody, mediaType: MIMEApplicationMsgPack},
		{name: "All once, not again for each source it binds", bind: (*Bind).All, source: BindSourceAll},
		{name: "RespHeader not", bind: (*Bind).RespHeader},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := New()
			var reports []BindData
			app.Hooks().OnBind(func(_ Ctx, data BindData) { reports = append(reports, data) })
			c := apptest.Ctx(t, app)
			bindTestAllRequest().ApplyTo(c)
			var out struct {
				Name string `json:"name" query:"name"`
			}
			err := tc.bind(c.Bind(), &out)
			var want []BindData
			if tc.source != "" {
				want = []BindData{{Out: &out, Source: tc.source, MediaType: tc.mediaType}}
			}
			require.Equal(t, want, reports, "the bind returned %v", err)
		})
	}
}

// Test_Hook_OnBindHandlers pins that the handlers run in the order they were registered, over several OnBind calls,
// and that a nil handler is dropped rather than called: with nil ones only, nothing is stored for the binder to run.
func Test_Hook_OnBindHandlers(t *testing.T) {
	t.Parallel()
	app := New()
	app.Hooks().OnBind(nil)
	require.Nil(t, app.hooks.onBind.Load())
	var order []int
	app.Hooks().OnBind(func(Ctx, BindData) { order = append(order, 1) })
	app.Hooks().OnBind(nil,
		func(Ctx, BindData) { order = append(order, 2) },
		func(Ctx, BindData) { order = append(order, 3) })
	c := apptest.Ctx(t, app)
	require.NoError(t, c.Bind().Query(&struct{}{}))
	require.Equal(t, []int{1, 2, 3}, order)
}

// Test_Hook_OnBindWhileBinding registers handlers while other goroutines bind, for the race detector: the binder
// reads the handlers without a lock.
func Test_Hook_OnBindWhileBinding(t *testing.T) {
	t.Parallel()
	app := New()
	var reported atomic.Int64
	var wg sync.WaitGroup
	for range 4 {
		c := apptest.Ctx(t, app)
		wg.Go(func() {
			for range 100 {
				if err := c.Bind().Query(&struct{}{}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	for range 10 {
		app.Hooks().OnBind(func(Ctx, BindData) { reported.Add(1) })
	}
	wg.Wait()
	reported.Store(0)
	require.NoError(t, apptest.Ctx(t, app).Bind().Query(&struct{}{}))
	require.Equal(t, int64(10), reported.Load(), "a bind after the registrations runs every handler")
}

// Test_Hook_OnBindHandlerBinds pins that the binds an OnBind handler makes on the context it receives are not
// reported, so a handler that binds does not run again for its own bind: a request that binds once is one report.
func Test_Hook_OnBindHandlerBinds(t *testing.T) {
	t.Parallel()
	app := New()
	var reports []BindData
	var hookErr error
	sawTenant := false
	app.Hooks().OnBind(func(c Ctx, data BindData) {
		reports = append(reports, data)
		if len(reports) > 3 {
			return // bounds the recursion this test guards against, should it come back
		}
		var x struct {
			Tenant string `header:"X-Tenant"`
		}
		hookErr = c.Bind().Header(&x)
		sawTenant = x.Tenant == "acme"
	})
	app.Get("/", func(c Ctx) error {
		var q struct {
			ID string `query:"id"`
		}
		return c.Bind().Query(&q)
	})
	apptest.Expect(t, app, apptest.Req(MethodGet, "/?id=1", apptest.WithHeader("X-Tenant", "acme")), StatusOK)
	require.NoError(t, hookErr)
	require.True(t, sawTenant, "the handler's own bind fills its struct")
	require.Len(t, reports, 1)
	require.Equal(t, BindSourceQuery, reports[0].Source)
}

// contextBinder is a custom binder for text/json that binds the body as JSON with the context it receives, and
// panics instead when panics is set.
type contextBinder struct{ panics bool }

func (*contextBinder) Name() string        { return "context" }
func (*contextBinder) MIMETypes() []string { return []string{"text/json"} }

func (b *contextBinder) Parse(c Ctx, out any) error {
	if b.panics {
		panic("parse")
	}
	return c.Bind().JSON(out)
}

// Test_Hook_OnBindCustomBinderBinds pins that Body reports its call once when it runs a custom binder, and not the
// binds the binder makes with the context, also after a binder that panics, while Custom, which does not report,
// leaves them reported.
func Test_Hook_OnBindCustomBinderBinds(t *testing.T) {
	t.Parallel()
	app := New()
	binder := &contextBinder{}
	app.RegisterCustomBinder(binder)
	var reports []BindData
	app.Hooks().OnBind(func(_ Ctx, data BindData) { reports = append(reports, data) })
	c := apptest.Ctx(t, app)
	c.Request().Header.SetContentType("text/json")
	c.Request().SetBody([]byte(`{"id":1}`))
	var out struct {
		ID int `json:"id"`
	}
	require.NoError(t, c.Bind().Body(&out))
	require.Equal(t, 1, out.ID, "the binder's own bind fills the struct")
	require.Equal(t, []BindData{{Out: &out, Source: BindSourceBody}}, reports, "Body reports once")
	reports = nil
	require.NoError(t, c.Bind().Custom("context", &out))
	require.Equal(t, []BindData{{Out: &out, Source: BindSourceBody, MediaType: MIMEApplicationJSON}}, reports,
		"Custom does not report, so the binder's own bind is reported")
	binder.panics = true
	require.PanicsWithValue(t, "parse", func() { require.NoError(t, c.Bind().Body(&out)) })
	reports = nil
	require.NoError(t, c.Bind().Query(&out))
	require.Len(t, reports, 1, "the reports resume after a binder that panics")
}

// Test_Hook_OnBindHandlerPanics pins that a handler that panics leaves the later binds of the request reported.
func Test_Hook_OnBindHandlerPanics(t *testing.T) {
	t.Parallel()
	app := New()
	var reports int
	app.Hooks().OnBind(func(Ctx, BindData) {
		reports++
		if reports == 1 {
			panic("first bind")
		}
	})
	c := apptest.Ctx(t, app)
	var q struct{}
	require.PanicsWithValue(t, "first bind", func() { require.NoError(t, c.Bind().Query(&q)) })
	require.NoError(t, c.Bind().Query(&q))
	require.Equal(t, 2, reports)
}

// Test_Hook_OnBindMountedApp pins that the binds of a mounted app's handlers reach the OnBind handlers of the app
// that serves the request, whose context they run with, and not those of the mounted app.
func Test_Hook_OnBindMountedApp(t *testing.T) {
	t.Parallel()
	app, sub := New(), New()
	var served, mounted []string
	app.Hooks().OnBind(func(_ Ctx, data BindData) { served = append(served, data.Source) })
	sub.Hooks().OnBind(func(_ Ctx, data BindData) { mounted = append(mounted, data.Source) })
	sub.Get("/q", func(c Ctx) error {
		var q struct {
			A string `query:"a"`
		}
		return c.Bind().Query(&q)
	})
	app.Use("/sub", sub)
	apptest.Expect(t, app, "/sub/q?a=1", StatusOK)
	require.Equal(t, []string{BindSourceQuery}, served)
	require.Empty(t, mounted)
}

// Test_executeOnRouteHooks_ErrorWithMount pins that the route and name hooks of
// a mounted app are handed the mount path in front of the route path, and that
// the error a hook returns reaches the caller.
func Test_executeOnRouteHooks_ErrorWithMount(t *testing.T) {
	t.Parallel()
	tests := []struct {
		on      func(h *Hooks, handler ...OnRouteHandler)
		execute func(h *Hooks, route *Route) error
		name    string
		path    string
		err     string
	}{
		{name: "OnRoute", on: (*Hooks).OnRoute, execute: (*Hooks).executeOnRouteHooks, path: "/foo", err: "hook error"},
		{name: "OnName", on: (*Hooks).OnName, execute: (*Hooks).executeOnNameHooks, path: "/bar", err: "name error"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := New()
			app.mountFields.mountPath = testMountPath

			var received string
			tc.on(app.Hooks(), func(r Route) error {
				received = r.Path
				return errors.New(tc.err)
			})

			err := tc.execute(app.hooks, &Route{Path: tc.path, path: tc.path})
			require.Equal(t, testMountPath+tc.path, received)
			require.EqualError(t, err, tc.err)
		})
	}
}

// Test_executeOnGroupHooks_ErrorWithMount is the group counterpart of
// Test_executeOnRouteHooks_ErrorWithMount: the group and group name hooks are
// handed the mount path in front of the group prefix.
func Test_executeOnGroupHooks_ErrorWithMount(t *testing.T) {
	t.Parallel()
	tests := []struct {
		on      func(h *Hooks, handler ...OnGroupHandler)
		execute func(h *Hooks, group Group) error
		name    string
		prefix  string
		err     string
	}{
		{name: "OnGroup", on: (*Hooks).OnGroup, execute: (*Hooks).executeOnGroupHooks, prefix: "/grp", err: "group error"},
		{name: "OnGroupName", on: (*Hooks).OnGroupName, execute: (*Hooks).executeOnGroupNameHooks, prefix: "/grp", err: "group name error"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := New()
			app.mountFields.mountPath = testMountPath

			var prefix string
			tc.on(app.Hooks(), func(g Group) error {
				prefix = g.Prefix
				return errors.New(tc.err)
			})

			err := tc.execute(app.hooks, Group{Prefix: tc.prefix})
			require.Equal(t, testMountPath+tc.prefix, prefix)
			require.EqualError(t, err, tc.err)
		})
	}
}

// Test_executeOnHooks_Error pins that the error a hook returns reaches the
// caller of the function that executes the hooks.
func Test_executeOnHooks_Error(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		run  func(t *testing.T, app *App) error // registers a failing hook and executes the hooks
		name string
		err  string
	}{
		{name: "OnListen", err: "listen error", run: func(_ *testing.T, app *App) error {
			app.Hooks().OnListen(func(_ ListenData) error { return errors.New("listen error") })
			return app.hooks.executeOnListenHooks(&ListenData{Host: "127.0.0.1", Port: "0"})
		}},
		{name: "OnPreStartupMessage", err: "pre startup message error", run: func(_ *testing.T, app *App) error {
			app.Hooks().OnPreStartupMessage(func(_ *PreStartupMessageData) error { return errors.New("pre startup message error") })
			return app.hooks.executeOnPreStartupMessageHooks(newPreStartupMessageData(&ListenData{}))
		}},
		{name: "OnPostStartupMessage", err: "post startup message error", run: func(_ *testing.T, app *App) error {
			app.Hooks().OnPostStartupMessage(func(_ *PostStartupMessageData) error { return errors.New("post startup message error") })
			return app.hooks.executeOnPostStartupMessageHooks(newPostStartupMessageData(&ListenData{}, false, false, false))
		}},
		{name: "OnMount", err: "mount error", run: func(t *testing.T, app *App) error {
			t.Helper()
			parent := New()
			app.Hooks().OnMount(func(a *App) error {
				require.Equal(t, parent, a)
				return errors.New("mount error")
			})
			return app.hooks.executeOnMountHooks(parent)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.EqualError(t, tc.run(t, New()), tc.err)
		})
	}
}

// conventions:ignore parallel: captures the process-wide log output
func Test_executeOnPreShutdownHooks_Error(t *testing.T) {
	app := New()

	app.Hooks().OnPreShutdown(func() error { return errors.New("pre error") })

	buf := loggertest.CaptureContextLog(t, "")
	app.hooks.executeOnPreShutdownHooks()
	require.NotZero(t, buf.Len())
}

// conventions:ignore parallel: redirects the process-wide log output
func Test_executeOnForkHooks_Error(t *testing.T) {
	app := New()

	app.Hooks().OnFork(func(pid int) error {
		require.Equal(t, 1, pid)
		return errors.New("fork error")
	})

	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	app.hooks.executeOnForkHooks(1)
	require.NotZero(t, buf.Len())
}

func Test_Hooks_ShutdownSnapshot_WithoutApp(t *testing.T) {
	t.Parallel()
	var pre, post int
	h := &Hooks{
		onPreShutdown:  []OnPreShutdownHandler{func() error { pre++; return nil }},
		onPostShutdown: []OnPostShutdownHandler{func(error) error { post++; return nil }},
	}

	require.Len(t, h.snapshotOnPreShutdown(), 1)
	require.Len(t, h.snapshotOnPostShutdown(), 1)

	h.executeOnPreShutdownHooks()
	h.executeOnPostShutdownHooks(nil)
	require.Equal(t, 1, pre)
	require.Equal(t, 1, post)
}

func Test_Hooks_MayCallLockingAppMethods(t *testing.T) {
	t.Parallel()
	app := New()

	var onRouteSaw, onNameSaw int
	app.Hooks().OnRoute(func(Route) error {
		onRouteSaw = len(app.GetRoutes())
		return nil
	})
	app.Hooks().OnName(func(Route) error {
		onNameSaw = len(app.GetRoutes())
		return nil
	})

	apptest.Bounded(t, boundedTimeout, "route registration with hooks that call GetRoutes", func() {
		app.Get("/x", testHandlerOK).Name("x")
	})
	require.Equal(t, 1, onRouteSaw, "the hook saw the one registered route")
	require.Equal(t, 1, onNameSaw)
}

func Test_Hooks_OutsideRouterLock(t *testing.T) {
	t.Parallel()
	t.Run("OnGroupName", func(t *testing.T) {
		t.Parallel()
		app := New()
		app.Hooks().OnGroupName(func(Group) error { _ = app.GetRoutes(); return nil })
		apptest.Bounded(t, boundedTimeout, "OnGroupName", func() { app.Group("/x").Name("grp") })
	})

	t.Run("OnMountThroughDomain", func(t *testing.T) {
		t.Parallel()
		app := New()
		sub := New()
		sub.Get("/a", testHandlerOK)
		sub.Hooks().OnMount(func(*App) error { _ = sub.GetRoutes(); return nil })
		apptest.Bounded(t, boundedTimeout, "OnMount", func() { app.Domain("api.example.com").Use("/s", sub) })
	})

	t.Run("OnPreShutdown", func(t *testing.T) {
		t.Parallel()
		app := New()
		app.Get("/a", testHandlerOK)
		app.Hooks().OnPreShutdown(func() error { _ = app.GetRoutes(); return nil })

		listening := make(chan struct{})
		app.Hooks().OnListen(func(ListenData) error { close(listening); return nil })
		ln := fasthttputil.NewInmemoryListener()
		go func() {
			if err := app.Listener(ln, ListenConfig{DisableStartupMessage: true}); err != nil {
				panic(err)
			}
		}()
		<-listening
		apptest.Bounded(t, boundedTimeout, "OnPreShutdown", func() { require.NoError(t, app.Shutdown()) })
	})
}

func Test_Hook_OnEncodeReportsEachEncode(t *testing.T) {
	t.Parallel()
	type order struct {
		ID int `json:"id" xml:"id"`
	}
	for _, tc := range []struct {
		send      func(c Ctx, v any) error
		name      string
		mediaType string // "" for a method that reports nothing
	}{
		{name: "JSON", send: func(c Ctx, v any) error { return c.JSON(v) }, mediaType: MIMEApplicationJSONCharsetUTF8},
		{name: "JSON with a content type", send: func(c Ctx, v any) error { return c.JSON(v, "application/problem+json") }, mediaType: "application/problem+json"},
		{name: "XML", send: Ctx.XML, mediaType: MIMEApplicationXMLCharsetUTF8},
		{name: "CBOR", send: func(c Ctx, v any) error { return c.CBOR(v) }, mediaType: MIMEApplicationCBOR},
		{name: "CBOR with a content type", send: func(c Ctx, v any) error { return c.CBOR(v, "application/vnd.a+cbor") }, mediaType: "application/vnd.a+cbor"},
		{name: "MsgPack", send: func(c Ctx, v any) error { return c.MsgPack(v) }, mediaType: MIMEApplicationMsgPack},
		{name: "MsgPack with a content type", send: func(c Ctx, v any) error { return c.MsgPack(v, "application/x-msgpack") }, mediaType: "application/x-msgpack"},
		{name: "JSONP not, whose body is a script", send: func(c Ctx, v any) error { return c.JSONP(v) }},
		{name: "SendString not", send: func(c Ctx, _ any) error { return c.SendString("{}") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := New(Config{MsgPackEncoder: msgpack.Marshal, CBOREncoder: cbor.Marshal})
			var reports []EncodeData
			var written string
			app.Hooks().OnEncode(func(c Ctx, data EncodeData) {
				reports = append(reports, data)
				written = c.Res().Get(HeaderContentType) + " " + strconv.Itoa(len(c.Res().Body()))
			})
			c := apptest.Ctx(t, app)
			v := &order{ID: 7}
			require.NoError(t, tc.send(c.Status(StatusCreated), v))
			if tc.mediaType == "" {
				require.Empty(t, reports)
				return
			}
			require.Equal(t, []EncodeData{{Value: v, MediaType: tc.mediaType, Status: StatusCreated}}, reports)
			require.Equal(t, tc.mediaType+" "+strconv.Itoa(len(c.Response().Body())), written, "it runs once the response is written")
		})
	}
}

func Test_Hook_OnEncodeSkipsAFailedEncode(t *testing.T) {
	t.Parallel()
	app := New()
	app.Hooks().OnEncode(func(_ Ctx, data EncodeData) { t.Errorf("reported %v", data) })
	c := apptest.Ctx(t, app)
	require.Error(t, c.JSON(make(chan int)))
	require.Error(t, c.XML(map[string]any{"a": 1}))
}

// Test_Hook_OnEncodeHandlers pins that the handlers run in the order they were registered, over several OnEncode calls,
// and that nil handlers are dropped. If all of them are nil, nothing is stored.
func Test_Hook_OnEncodeHandlers(t *testing.T) {
	t.Parallel()
	app := New()
	app.Hooks().OnEncode(nil)
	require.Nil(t, app.hooks.onEncode.Load())
	var order []int
	app.Hooks().OnEncode(func(Ctx, EncodeData) { order = append(order, 1) })
	app.Hooks().OnEncode(nil,
		func(Ctx, EncodeData) { order = append(order, 2) },
		func(Ctx, EncodeData) { order = append(order, 3) })
	require.NoError(t, apptest.Ctx(t, app).JSON(1))
	require.Equal(t, []int{1, 2, 3}, order)
}

// Test_Hook_OnEncodeHandlerEncodes pins that a handler can encode with the context it receives without triggering
// itself, and that encodes are reported again after a handler panics.
func Test_Hook_OnEncodeHandlerEncodes(t *testing.T) {
	t.Parallel()
	app := New()
	var reports []any
	panics := false
	app.Hooks().OnEncode(func(c Ctx, data EncodeData) {
		reports = append(reports, data.Value)
		if len(reports) > 5 {
			return // bounds the recursion this test guards against, should it come back
		}
		if panics {
			panic("encode")
		}
		if err := c.JSON("replaced"); err != nil {
			t.Error(err)
		}
	})
	c := apptest.Ctx(t, app)
	require.NoError(t, c.JSON("first"))
	require.Equal(t, `"replaced"`, string(c.Response().Body()))
	panics = true
	require.PanicsWithValue(t, "encode", func() { require.NoError(t, c.JSON("second")) })
	panics = false
	require.NoError(t, c.JSON("third"))
	require.Equal(t, []any{"first", "second", "third"}, reports)
}

func Test_Hook_OnEncodeCustomCtx(t *testing.T) {
	t.Parallel()
	app := ctxTestACustomApp()
	var got Ctx
	app.Hooks().OnEncode(func(c Ctx, _ EncodeData) { got = c })
	app.Get("/", func(c Ctx) error { return c.JSON(1) })
	apptest.Expect(t, app, "/", StatusOK)
	require.IsType(t, &customCtx{}, got, "the context the app's handlers receive")
}

// Test_Hook_OnEncodeWhileEncoding registers handlers while other goroutines encode. The methods read the handlers
// without a lock, so this is a test for the race detector.
func Test_Hook_OnEncodeWhileEncoding(t *testing.T) {
	t.Parallel()
	app := New()
	var reported atomic.Int64
	var wg sync.WaitGroup
	for range 4 {
		c := apptest.Ctx(t, app)
		wg.Go(func() {
			for range 100 {
				if err := c.JSON(1); err != nil {
					t.Error(err)
				}
			}
		})
	}
	for range 10 {
		app.Hooks().OnEncode(func(Ctx, EncodeData) { reported.Add(1) })
	}
	wg.Wait()
	reported.Store(0)
	require.NoError(t, apptest.Ctx(t, app).JSON(1))
	require.Equal(t, int64(10), reported.Load(), "an encode after the registrations runs every handler")
}

// Test_Hook_OnResponse pins that the hook runs once for each request that reached the router, whoever answered it, and
// that it sees the response as the client gets it.
func Test_Hook_OnResponse(t *testing.T) {
	t.Parallel()
	text := MIMETextPlainCharsetUTF8
	routes := func(app *App) {
		app.Use("/refused", func(c Ctx) error { return c.Status(StatusForbidden).SendString("no") })
		app.Get("/refused/x", testSimpleHandler)
		app.Get("/json", func(c Ctx) error { return c.Status(StatusCreated).JSON(1) })
		app.Get("/fails", func(Ctx) error { return NewError(StatusTeapot, "tea") })
		app.Get("/empty", func(c Ctx) error { return c.NoContent() })
		app.Get("/reset", func(c Ctx) error { return c.Status(StatusResetContent).SendString("dropped") })
	}
	failing := func(Ctx, error) error { return errors.New("the error handler fails too") }
	for _, tc := range []struct {
		config    Config
		name      string
		method    string // GET when empty
		target    string
		route     string // the path of c.Route()
		mediaType string
		body      string
		status    int
	}{
		{name: "a handler", target: "/json", route: "/json", status: StatusCreated, mediaType: MIMEApplicationJSONCharsetUTF8, body: "1"},
		{name: "a Use handler", target: "/refused/x", route: "/refused", status: StatusForbidden, mediaType: text, body: "no"},
		{name: "the error handler", target: "/fails", route: "/fails", status: StatusTeapot, mediaType: text, body: "tea"},
		{name: "an error handler that fails", target: "/fails", route: "/fails", config: Config{ErrorHandler: failing}, status: StatusInternalServerError, mediaType: text, body: "Internal Server Error"},
		{name: "no content", target: "/empty", route: "/empty", status: StatusNoContent},
		{name: "a 205, whose content is dropped", target: "/reset", route: "/reset", status: StatusResetContent, mediaType: text},
		{name: "no route", target: "/nope", route: "/nope", status: StatusNotFound, mediaType: text, body: "Not Found"},
		{name: "another method", method: MethodPost, target: "/json", route: "/json", status: StatusMethodNotAllowed, mediaType: text, body: "Method Not Allowed"},
		{name: "no route, answered early", target: "/nope", route: "/nope", config: Config{SkipUnmatchedRoutes: true}, status: StatusNotFound, mediaType: text, body: "Not Found"},
		{name: "another method, answered early", method: MethodPost, target: "/json", route: "/json", config: Config{SkipUnmatchedRoutes: true}, status: StatusMethodNotAllowed, mediaType: text, body: "Method Not Allowed"},
	} {
		for kind, newApp := range map[string]func(config ...Config) *App{"default": New, "custom": ctxTestACustomApp} {
			t.Run(tc.name+", "+kind+" context", func(t *testing.T) {
				t.Parallel()
				app := newApp(tc.config)
				routes(app)
				type seen struct {
					route, mediaType, body string
					status                 int
				}
				var got []seen
				app.Hooks().OnResponse(func(c Ctx) {
					got = append(got, seen{
						route: c.Route().Path, status: c.Response().StatusCode(),
						mediaType: string(c.Response().Header.ContentType()), body: string(c.Response().Body()),
					})
				})
				resp := apptest.Expect(t, app, apptest.Req(cmp.Or(tc.method, MethodGet), tc.target), tc.status)
				require.Equal(t, tc.body, apptest.Body(t, resp))
				require.Len(t, got, 1, "once for each request")
				if tc.mediaType == "" {
					got[0].mediaType = "" // the default for a response without content, which is not sent
				}
				require.Equal(t, seen{route: tc.route, status: tc.status, mediaType: tc.mediaType, body: tc.body}, got[0])
			})
		}
	}
}

func Test_Hook_OnResponseChangesTheResponse(t *testing.T) {
	t.Parallel()
	app := New()
	app.Hooks().OnResponse(func(c Ctx) { c.Set("X-Status", strconv.Itoa(c.Response().StatusCode())) })
	app.Get("/", func(Ctx) error { return ErrTeapot })
	resp := apptest.Expect(t, app, "/", StatusTeapot)
	require.Equal(t, "418", resp.Header.Get("X-Status"), "it runs before the response is written, and after the error handler")
}

// Test_Hook_OnResponseSkips pins that the hook does not run for a request that the server refuses before routing it, or
// for one that a timeout answered, because its handler may still be writing the response.
func Test_Hook_OnResponseSkips(t *testing.T) {
	t.Parallel()
	for kind, newApp := range map[string]func(config ...Config) *App{"default": New, "custom": ctxTestACustomApp} {
		t.Run(kind+" context", func(t *testing.T) {
			t.Parallel()
			app := newApp(Config{BodyLimit: 4})
			app.Hooks().OnResponse(func(c Ctx) { t.Errorf("ran for %s", c.Path()) })
			app.Post("/", testSimpleHandler)
			app.Get("/late", func(c Ctx) error { c.RequestCtx().TimeoutErrorWithCode("late", StatusServiceUnavailable); return nil })
			apptest.Expect(t, app, "/late", StatusServiceUnavailable)
			refused := "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 9\r\n\r\ntoo large"
			rawExpectStatus(t, startRawServer(t, app), refused, StatusRequestEntityTooLarge)
		})
	}
}

// Test_Hook_OnResponseAbandoned pins that the hook runs even if the handler keeps the context, as the sse middleware
// does for its stream. Once such a handler has returned, only the server writes the response.
func Test_Hook_OnResponseAbandoned(t *testing.T) {
	t.Parallel()
	app := New()
	var statuses []int
	app.Hooks().OnResponse(func(c Ctx) { statuses = append(statuses, c.Response().StatusCode()) })
	app.Get("/", func(c Ctx) error { c.Abandon(); return c.SendStatus(StatusAccepted) })
	apptest.Expect(t, app, "/", StatusAccepted)
	require.Equal(t, []int{StatusAccepted}, statuses)
}

// Test_Hook_OnResponseHandlers pins that the handlers run in the order they were registered, over several OnResponse
// calls, and that nil handlers are dropped. If all of them are nil, nothing is stored.
func Test_Hook_OnResponseHandlers(t *testing.T) {
	t.Parallel()
	app := New()
	app.Hooks().OnResponse(nil)
	require.Nil(t, app.hooks.onResponse.Load())
	var order []int
	app.Hooks().OnResponse(func(Ctx) { order = append(order, 1) })
	app.Hooks().OnResponse(nil, func(Ctx) { order = append(order, 2) }, func(Ctx) { order = append(order, 3) })
	app.Get("/", testSimpleHandler)
	apptest.Expect(t, app, "/", StatusOK)
	require.Equal(t, []int{1, 2, 3}, order)
}

// onReadCtx is a custom context that changes nothing.
type onReadCtx struct{ DefaultCtx }

// onReadApps makes an app with each kind of context.
func onReadApps() map[string]func(config ...Config) *App {
	return map[string]func(config ...Config) *App{
		"default context": New,
		"custom context": func(config ...Config) *App {
			return NewWithCustomCtx(func(app *App) CustomCtx { return &onReadCtx{DefaultCtx: *NewDefaultCtx(app)} }, config...)
		},
	}
}

// Test_Hook_OnReadReportsEachRead reads each source with the method of Ctx and with the generic function. The hook has
// to be told of each read once, with the type the value is parsed into.
func Test_Hook_OnReadReportsEachRead(t *testing.T) {
	t.Parallel()
	text, number, file := reflect.TypeFor[string](), reflect.TypeFor[int](), reflect.TypeFor[*multipart.FileHeader]()
	for _, tc := range []struct {
		want any
		read func(c Ctx) any
		name string
		data ReadData
	}{
		{name: "Params", read: func(c Ctx) any { return c.Params("id") }, want: "7", data: ReadData{Type: text, Key: "id", Source: BindSourceURI}},
		{name: "generic Params", read: func(c Ctx) any { return Params[int](c, "id") }, want: 7, data: ReadData{Type: number, Key: "id", Source: BindSourceURI}},
		{name: "Query", read: func(c Ctx) any { return c.Query("page") }, want: "2", data: ReadData{Type: text, Key: "page", Source: BindSourceQuery}},
		{name: "generic Query", read: func(c Ctx) any { return Query[int](c, "page") }, want: 2, data: ReadData{Type: number, Key: "page", Source: BindSourceQuery}},
		{name: "a default", read: func(c Ctx) any { return Query(c, "size", 20) }, want: 20, data: ReadData{Type: number, Key: "size", Source: BindSourceQuery}},
		{name: "Get", read: func(c Ctx) any { return c.Get("X-Count") }, want: "3", data: ReadData{Type: text, Key: "X-Count", Source: BindSourceHeader}},
		{name: "GetReqHeader", read: func(c Ctx) any { return GetReqHeader[int](c, "X-Count") }, want: 3, data: ReadData{Type: number, Key: "X-Count", Source: BindSourceHeader}},
		{name: "Cookies", read: func(c Ctx) any { return c.Cookies("theme") }, want: "dark", data: ReadData{Type: text, Key: "theme", Source: BindSourceCookie}},
		{name: "FormValue", read: func(c Ctx) any { return c.FormValue("title") }, want: "Hi", data: ReadData{Type: text, Key: "title", Source: ReadSourceForm}},
		{name: "FormFile", read: func(c Ctx) any {
			header, err := c.FormFile("avatar")
			if err != nil {
				return err
			}
			return header.Filename
		}, want: "a.png", data: ReadData{Type: file, Key: "avatar", Source: ReadSourceFile}},
		{name: "Req", read: func(c Ctx) any { return c.Req().Query("page") }, want: "2", data: ReadData{Type: text, Key: "page", Source: BindSourceQuery}},
	} {
		for kind, newApp := range onReadApps() {
			t.Run(tc.name+", "+kind, func(t *testing.T) {
				t.Parallel()
				app := newApp()
				var got []ReadData
				app.Hooks().OnRead(func(c Ctx, data ReadData) {
					require.IsType(t, app.AcquireCtx(&fasthttp.RequestCtx{}), c, "the context the app's handlers receive")
					got = append(got, data)
				})
				var value any
				app.Post("/orders/:id", func(c Ctx) error { value = tc.read(c); return nil })
				body := "--b\r\nContent-Disposition: form-data; name=\"title\"\r\n\r\nHi\r\n" +
					"--b\r\nContent-Disposition: form-data; name=\"avatar\"; filename=\"a.png\"\r\n\r\npng\r\n--b--\r\n"
				req := httptest.NewRequest(MethodPost, "/orders/7?page=2", strings.NewReader(body))
				req.Header.Set(HeaderContentType, "multipart/form-data; boundary=b")
				req.Header.Set("X-Count", "3")
				req.Header.Set(HeaderCookie, "theme=dark")
				apptest.Expect(t, app, req, StatusOK)
				require.Equal(t, tc.want, value)
				require.Equal(t, []ReadData{tc.data}, got)
			})
		}
	}
}

// Test_Hook_OnReadTellsTheReader pins which handler a read is attributed to. That is the one at index Handler of
// c.Route(), unless AfterNext is set, which means that a handler in front of it reads. The same goes for binds.
func Test_Hook_OnReadTellsTheReader(t *testing.T) {
	t.Parallel()
	type seen struct {
		key, route string
		handler    int
		afterNext  bool
	}
	read := func(key string, next func(c Ctx) error) Handler {
		return func(c Ctx) error {
			c.Get(key + "-before")
			err := next(c)
			c.Get(key + "-after")
			var bound struct {
				A string `header:"A"`
			}
			return errors.Join(err, c.Bind().Header(&bound))
		}
	}
	onNext := func(c Ctx) error { return c.Next() }
	recovering := func(c Ctx) (err error) { //nolint:nonamedreturns // set once a handler panicked
		defer func() {
			if recover() != nil {
				err = read("recover", func(c Ctx) error { return c.SendStatus(StatusTeapot) })(c)
			}
		}()
		return c.Next()
	}
	restart := func(c Ctx) error {
		if c.Query("again") != "" {
			return c.Next()
		}
		c.Request().URI().SetQueryString("again=1")
		if err := c.Next(); err != nil {
			return err
		}
		return c.RestartRouting()
	}
	for _, tc := range []struct {
		register func(app *App)
		name     string
		target   string
		want     []seen // the reads; the binds that follow them are checked as well
	}{
		{name: "a chain", target: "/a/x", register: func(app *App) {
			app.Use("/a", read("use", onNext))
			app.Get("/a/x", read("one", onNext), read("two", func(Ctx) error { return nil }))
		}, want: []seen{
			{"use-before", "/a", 0, false},
			{"one-before", "/a/x", 0, false},
			{"two-before", "/a/x", 1, false},
			{"two-after", "/a/x", 1, false},
			{"one-after", "/a/x", 1, true},
			{"use-after", "/a/x", 1, true},
		}},
		{name: "handlers behind a second call of Next", target: "/a", register: func(app *App) {
			app.Use(func(c Ctx) error { return errors.Join(c.Next(), c.Next()) })
			app.Get("/a", read("one", func(Ctx) error { return nil }), read("two", func(Ctx) error { return nil }))
		}, want: []seen{{"one-before", "/a", 0, false}, {"one-after", "/a", 0, false}, {"two-before", "/a", 1, false}, {"two-after", "/a", 1, false}}},
		{name: "routing restarted once the handlers returned", target: "/r", register: func(app *App) {
			app.Use(restart)
			app.Get("/r", read("one", func(Ctx) error { return nil }))
		}, want: []seen{{"one-before", "/r", 0, false}, {"one-after", "/r", 0, false}, {"one-before", "/r", 0, false}, {"one-after", "/r", 0, false}}},
		{name: "an error handler", target: "/fails", register: func(app *App) {
			app.Get("/fails", func(Ctx) error { return ErrTeapot })
		}, want: []seen{{"error-before", "/fails", 0, true}, {"error-after", "/fails", 0, true}}},
		{name: "an error handler for a path no route has", target: "/nope", want: []seen{{"error-before", "/nope", 0, true}, {"error-after", "/nope", 0, true}}},
		{name: "a middleware that recovers once a handler panicked", target: "/p", register: func(app *App) {
			app.Use(recovering)
			app.Get("/p", read("one", func(Ctx) error { panic("p") }))
		}, want: []seen{{"one-before", "/p", 0, false}, {"recover-before", "/p", 0, true}, {"recover-after", "/p", 0, true}}},
		{name: "a middleware that recovers once a handler panicked behind restarted routing", target: "/r", register: func(app *App) {
			app.Use(recovering, restart)
			app.Get("/r", func(c Ctx) error {
				if c.Locals("ran") == nil {
					c.Locals("ran", true)
					return nil
				}
				panic("r")
			})
		}, want: []seen{{"recover-before", "/r", 0, true}, {"recover-after", "/r", 0, true}}},
		{name: "a handler that calls the error handler", target: "/x", register: func(app *App) {
			app.Get("/x", read("one", func(c Ctx) error { return c.App().ErrorHandler(c, ErrTeapot) }))
		}, want: []seen{
			{"one-before", "/x", 0, false}, {"error-before", "/x", 0, true}, {"error-after", "/x", 0, true}, {"one-after", "/x", 0, false},
		}},
	} {
		for kind, newApp := range onReadApps() {
			t.Run(tc.name+", "+kind, func(t *testing.T) {
				t.Parallel()
				app := newApp(Config{ErrorHandler: func(c Ctx, _ error) error {
					return read("error", func(c Ctx) error { return c.SendStatus(StatusTeapot) })(c)
				}})
				var got []seen
				app.Hooks().OnRead(func(c Ctx, data ReadData) {
					if data.Source == BindSourceHeader {
						got = append(got, seen{data.Key, c.Route().Path, data.Handler, data.AfterNext})
					}
				})
				app.Hooks().OnBind(func(_ Ctx, data BindData) {
					require.Equal(t, got[len(got)-1].afterNext, data.AfterNext, "the bind behind %s", got[len(got)-1].key)
				})
				if tc.register != nil {
					tc.register(app)
				}
				apptest.Do(t, app, apptest.Req(MethodGet, tc.target))
				require.Equal(t, tc.want, got)
			})
		}
	}
}

// Test_Hook_OnReadOfAStream pins that the handler of a stream still counts as the reader, although it runs after the
// middleware in front has returned. It keeps the context, as the sse middleware does.
func Test_Hook_OnReadOfAStream(t *testing.T) {
	t.Parallel()
	for kind, newApp := range onReadApps() {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			app := newApp()
			got := map[string]ReadData{}
			var route string
			app.Hooks().OnRead(func(c Ctx, data ReadData) { got[data.Key], route = data, c.Route().Path })
			app.Use(func(c Ctx) error {
				err := c.Next()
				c.Get("X-Log")
				return err
			})
			app.Get("/events", passHandler, func(c Ctx) error {
				c.Abandon()
				return c.SendStream(&onReadStream{value: func() string { return c.Query("topic") }})
			})
			apptest.ExpectBody(t, app, "/events?topic=news", StatusOK, "news")
			require.True(t, got["X-Log"].AfterNext, "the middleware in front")
			require.Equal(t, ReadData{Type: reflect.TypeFor[string](), Key: "topic", Source: BindSourceQuery, Handler: 1}, got["topic"])
			require.Equal(t, "/events", route)
		})
	}
}

// Test_Hook_OnReadOfHooks pins that reads and binds by the handlers of other hooks are not attributed to the route
// handler that is running or that has answered.
func Test_Hook_OnReadOfHooks(t *testing.T) {
	t.Parallel()
	for kind, newApp := range onReadApps() {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			app := newApp()
			got := map[string]bool{} // whether each read and the bind after it have AfterNext set
			look := func(c Ctx, key string) {
				c.Get(key)
				var h struct {
					A string `header:"A"`
				}
				require.NoError(t, c.Bind().Header(&h))
			}
			app.Hooks().OnRead(func(_ Ctx, data ReadData) { got[data.Key] = data.AfterNext })
			var binds []bool
			app.Hooks().OnBind(func(c Ctx, data BindData) {
				binds = append(binds, data.AfterNext)
				c.Get("X-OnBind")
			})
			app.Hooks().OnEncode(func(c Ctx, _ EncodeData) { look(c, "X-OnEncode") })
			app.Hooks().OnResponse(func(c Ctx) { look(c, "X-OnResponse") })
			app.Get("/", func(c Ctx) error {
				look(c, "X-First")
				err := c.JSON(1)
				look(c, "X-Last")
				return err
			})
			apptest.Expect(t, app, "/", StatusOK)
			require.Equal(t, map[string]bool{"X-First": false, "X-OnBind": true, "X-OnEncode": true, "X-Last": false, "X-OnResponse": true}, got)
			require.Equal(t, []bool{false, true, false, true}, binds, "of the handler, OnEncode, the handler and OnResponse")
		})
	}
}

// Test_Hook_OnReadLeavesOutBinds pins that a bind is reported by OnBind only and not as reads, even though it reads the
// route parameters with the Params method of the context.
func Test_Hook_OnReadLeavesOutBinds(t *testing.T) {
	t.Parallel()
	for kind, newApp := range onReadApps() {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			app := newApp()
			var keys []string
			app.Hooks().OnRead(func(_ Ctx, data ReadData) {
				keys = append(keys, data.Key)
				require.False(t, data.AfterNext)
			})
			var sources []string
			app.Hooks().OnBind(func(_ Ctx, data BindData) {
				sources = append(sources, data.Source)
				require.False(t, data.AfterNext, "the bind before leaves nothing behind")
			})
			app.Get("/orders/:id/:item", func(c Ctx) error {
				var in struct {
					ID int `uri:"id"`
				}
				require.NoError(t, c.Bind().URI(&in))
				require.Equal(t, 7, in.ID)
				in.ID = 0
				require.NoError(t, c.Bind().All(&in))
				require.Equal(t, 7, in.ID)
				c.Params("item")
				return nil
			})
			apptest.Expect(t, app, "/orders/7/x", StatusOK)
			require.Equal(t, []string{"item"}, keys)
			require.Equal(t, []string{BindSourceURI, BindSourceAll}, sources)
		})
	}
}

// onReadStream is a body that is produced when the server first reads it.
type onReadStream struct {
	value func() string
	body  *strings.Reader
}

func (s *onReadStream) Read(p []byte) (int, error) {
	if s.body == nil {
		s.body = strings.NewReader(s.value())
	}
	return s.body.Read(p) //nolint:wrapcheck // io.EOF must stay as it is
}

func passHandler(c Ctx) error { return c.Next() }

// Test_Hook_OnReadWhileStreaming pins that with the hook on, a goroutine that writes a stream can read the request at
// the same time as the middleware in front. If this breaks, the race detector fails the test.
func Test_Hook_OnReadWhileStreaming(t *testing.T) {
	t.Parallel()
	app := New()
	app.Hooks().OnRead(func(Ctx, ReadData) {})
	app.Use(func(c Ctx) error {
		err := c.Next()
		for range 50 {
			c.Query("topic")
		}
		return err
	})
	app.Get("/", func(c Ctx) error {
		c.Abandon()
		c.Query("topic") // parses the query string, which only one goroutine may do
		return c.SendStreamWriter(func(w *bufio.Writer) {
			for range 50 {
				_, _ = w.WriteString(c.Query("topic")) //nolint:errcheck // the body is compared
			}
		})
	})
	for range 20 {
		apptest.ExpectBody(t, app, "/?topic=a", StatusOK, strings.Repeat("a", 50))
	}
}

// Test_Hook_OnReadSkips pins that reads by the core itself are not reported, and neither are reads by a handler of the
// hook with the context it receives.
func Test_Hook_OnReadSkips(t *testing.T) {
	t.Parallel()
	for kind, newApp := range onReadApps() {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			app := newApp()
			var keys []string
			app.Hooks().OnRead(func(c Ctx, data ReadData) {
				keys = append(keys, data.Key)
				require.Equal(t, "2", c.Query("page"))
				require.Equal(t, 2, Query[int](c, "page"))
				require.Equal(t, 7, Params[int](c, "id"))
			})
			app.Get("/x/:id", func(c Ctx) error {
				c.RequestID()
				if _, err := c.Range(100); err != nil {
					return err
				}
				c.Query("mine")
				Params[int](c, "id")
				return c.Redirect().Back("/")
			})
			flash := hex.EncodeToString([]byte{0x90}) // an empty list of messages
			req := apptest.Req(MethodGet, "/x/7?page=2", apptest.WithHeader(HeaderReferer, "http://example.com/"), apptest.WithHeader(HeaderRange, "bytes=0-9"),
				apptest.WithHeader(HeaderCookie, FlashCookieName+"="+flash))
			apptest.Expect(t, app, req, StatusSeeOther)
			require.Equal(t, []string{"mine", "id"}, keys)
		})
	}
}

// Test_Hook_OnReadSkipsPathValues pins that handing the params to a net/http handler as path values does not count as
// reading them.
func Test_Hook_OnReadSkipsPathValues(t *testing.T) {
	t.Parallel()
	for kind, newApp := range onReadApps() {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			app := newApp()
			var keys []string
			app.Hooks().OnRead(func(_ Ctx, data ReadData) { keys = append(keys, data.Key) })
			app.Get("/x/:id", func(c Ctx) error { c.Query("before"); err := c.Next(); c.Query("after"); return err }, func(w http.ResponseWriter, r *http.Request) {
				_, err := w.Write([]byte(r.PathValue("id")))
				assert.NoError(t, err)
			})
			apptest.ExpectBody(t, app, "/x/7", StatusOK, "7")
			require.Equal(t, []string{"before", "after"}, keys)
		})
	}
}

// Test_Hook_OnReadOfTheNextRequest pins that a reused context keeps nothing from the previous request.
func Test_Hook_OnReadOfTheNextRequest(t *testing.T) {
	t.Parallel()
	c := apptest.CtxAs[*DefaultCtx](t, New())
	c.leaveRoute()
	require.True(t, c.isAfterNext())
	c.Reset(&fasthttp.RequestCtx{})
	require.False(t, c.isAfterNext())
}

// Test_Params_WithoutHook pins that the generic Params works on each kind of context without a hook.
func Test_Params_WithoutHook(t *testing.T) {
	t.Parallel()
	for kind, newApp := range onReadApps() {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			app := newApp()
			app.Get("/x/:id", func(c Ctx) error { return c.JSON([]int{Params[int](c, "id"), Params(c, "none", 3)}) })
			apptest.ExpectBody(t, app, "/x/7", StatusOK, "[7,3]")
		})
	}
}

// mockCtx stands for the mock of an app's own tests: it embeds Ctx and has only the methods the handler calls.
type mockCtx struct {
	Ctx
	app  *App
	fctx *fasthttp.RequestCtx
}

func (m mockCtx) App() *App                        { return m.app }
func (m mockCtx) RequestCtx() *fasthttp.RequestCtx { return m.fctx }
func (mockCtx) Params(string, ...string) string    { return "7" }

// Test_GenericReads_Mock pins that Params and Query call no unexported method of a mock while no app has an OnRead hook.
//
// conventions:ignore parallel: it resets the package-global mark of the hook
func Test_GenericReads_Mock(t *testing.T) {
	inUse := readHookInUse.Swap(false)
	t.Cleanup(func() { readHookInUse.Store(inUse) })
	mock := mockCtx{app: New(), fctx: &fasthttp.RequestCtx{}}
	mock.fctx.QueryArgs().Set("page", "3")
	require.Equal(t, 7, Params[int](mock, "id"))
	require.Equal(t, 3, Query[int](mock, "page"))
}

// Test_Hook_OnReadHandlers pins that the handlers run in the order they were registered, that nil handlers are dropped,
// and that reads are reported again after a handler panics.
func Test_Hook_OnReadHandlers(t *testing.T) {
	t.Parallel()
	app := New()
	app.Hooks().OnRead(nil)
	require.Nil(t, app.hooks.onRead.Load())
	var order []int
	app.Hooks().OnRead(func(Ctx, ReadData) { order = append(order, 1) }, nil, func(_ Ctx, data ReadData) {
		order = append(order, 2)
		if data.Key == "bad" {
			panic("bad")
		}
	})
	c := apptest.Ctx(t, app)
	require.Panics(t, func() { c.Query("bad") })
	c.Query("good")
	require.Equal(t, []int{1, 2, 1, 2}, order)
}
