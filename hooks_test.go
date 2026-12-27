package fiber

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

// Test_Hook_MountReportsServedURL pins that Route.URL of a route a hook of a mounted app is handed checks adjacent
// parameters as the served route does: with its constraints, and the RegexHandler that compiles them for it.
func Test_Hook_MountReportsServedURL(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		route string
		url   string // empty when no URL reaches the route
		a     string
	}{
		{name: "regex", route: `/:a<regex(^\d$)>:b<regex(^\d+$)>`, a: "1", url: "/v1/in/123"},
		{name: "regex refuses", route: `/:a<regex(^\d$)>:b<regex(^\d+$)>`, a: "x"},
		{name: "regex of the outer RegexHandler", route: "/:a<regex(^[a-z]$)>:b", a: "X", url: "/v1/in/X23"},
		{name: "custom constraint", route: "/:a<isOne>:b", a: "1", url: "/v1/in/123"},
		{name: "custom constraint refuses", route: "/:a<isOne>:b", a: "2"},
	} {
		for _, innerFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, inner mount first: %t", tc.name, innerFirst), func(t *testing.T) {
				t.Parallel()
				app, sub := New(), New()
				mid := New(Config{RegexHandler: func(pattern string) *regexp.Regexp { return regexp.MustCompile("(?i)" + pattern) }})
				if innerFirst {
					mid.Use("/in", sub)
					app.Use("/:version", mid)
				} else {
					app.Use("/:version", mid)
					mid.Use("/in", sub)
				}
				sub.RegisterCustomConstraint(&hookTestIsOne{})

				var routes []Route
				sub.Hooks().OnRoute(func(r Route) error { routes = append(routes, r); return nil })
				sub.Get(tc.route, testSimpleHandler).Name("route")
				app.startupProcess()

				for _, r := range append(routes, app.GetRoute("route")) {
					url, err := r.URL(Map{"version": "v1", "a": tc.a, "b": "23"})
					require.Equal(t, tc.url, url)
					if tc.url == "" {
						require.ErrorIs(t, err, ErrRouteNotRepresentable)
					} else {
						require.NoError(t, err)
					}
				}
			})
		}
	}
}

// Test_Hook_MountReportsServedConstraints pins which custom constraints Route.URL checks for a route a hook of a mounted
// app is handed: for each parameter the one the served route has.
func Test_Hook_MountReportsServedConstraints(t *testing.T) {
	t.Parallel()
	same := func(allowed string) CustomConstraint { return &mountSameNameConstraint{allowed: allowed} }
	for _, tc := range []struct {
		mount func(app, sub *App)
		name  string
		route string
	}{
		{name: "one name for two constraints", route: "/:a<same>:b", mount: func(app, sub *App) {
			app.RegisterCustomConstraint(same("v1"))
			sub.RegisterCustomConstraint(same("1"))
			app.Use("/:version<same>", sub)
		}},
		{name: "mounted elsewhere last", route: "/:a<same>:b", mount: func(app, sub *App) {
			left, right := New(), New()
			right.RegisterCustomConstraint(same("other"))
			left.Use("/", sub)
			right.Use("/", sub)
			app.Use("/:version", left)
		}},
		{name: "a failing Analyze", route: "/:a<failing(x)>:b", mount: func(app, sub *App) {
			app.Use("/:version", sub)
			app.RegisterCustomConstraint(hookTestFailingAnalyze{})
		}},
		{name: "a Name that locks the app", route: "/:a:b", mount: func(app, sub *App) {
			app.Use("/:version", sub)
			for range 2 {
				sub.RegisterCustomConstraint(hookTestLockingName{app: sub})
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, sub := New(), New()
			tc.mount(app, sub)
			var routes []Route
			sub.Hooks().OnRoute(func(r Route) error { routes = append(routes, r); return nil })
			apptest.Bounded(t, boundedTimeout, "a registration", func() { sub.Get(tc.route, testSimpleHandler).Name("route") })
			app.startupProcess()

			for _, r := range append(routes, app.GetRoute("route")) {
				url, err := r.URL(Map{"version": "v1", "a": "1", "b": "23"})
				require.NoError(t, err)
				require.Equal(t, "/v1/123", url)
			}
		})
	}
}

// hookTestFailingAnalyze is a custom constraint whose Analyze fails, so that Execute is called without arguments.
type hookTestFailingAnalyze struct{}

func (hookTestFailingAnalyze) Name() string { return "failing" }

func (hookTestFailingAnalyze) Analyze([]string) ([]any, error) { return nil, errors.New("refused") }

func (hookTestFailingAnalyze) Execute(_ string, args ...string) bool { return len(args) == 0 }

// hookTestLockingName is a custom constraint whose Name takes the lock of app.
type hookTestLockingName struct{ app *App }

func (c hookTestLockingName) Name() string {
	c.app.GetRoutes()
	return "locking"
}

func (hookTestLockingName) Execute(string, ...string) bool { return true }

// hookTestIsOne is a custom constraint only the value "1" meets.
type hookTestIsOne struct{}

func (*hookTestIsOne) Name() string { return "isOne" }

func (*hookTestIsOne) Execute(param string, _ ...string) bool { return param == "1" }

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
