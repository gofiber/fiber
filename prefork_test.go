// ⚡️ Fiber is an Express inspired web framework written in Go with ☕️
// 📄 GitHub Repository: https://github.com/gofiber/fiber
// 📌 API Documentation: https://docs.gofiber.io
// 💖 Maintained and modified for Fiber by @renewerner87
package fiber

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"

	"github.com/gofiber/fiber/v3/internal/apptest"
)

// conventions:ignore parallel: calls t.Setenv and sets the package-level testPreforkMaster flag
func Test_App_Prefork_Child_Process(t *testing.T) {
	skipIfNoIPv6(t)

	enableTestPreforkMaster(t)

	setupIsChild(t)

	app := New()

	cfg := listenConfigDefault()
	require.Error(t, app.prefork("invalid", nil, &cfg))

	shutdowns := 0
	app.Hooks().OnPreShutdown(func() error { shutdowns++; return nil })
	app.Hooks().OnPostShutdown(func(error) error { time.Sleep(100 * time.Millisecond); return nil }) // the app serves again by then
	rootMiscBShutdownAfter(t, app, 1000*time.Millisecond)

	ipv6Cfg := ListenConfig{ListenerNetwork: NetworkTCP6}
	require.NoError(t, app.prefork("[::1]:", nil, &ipv6Cfg))

	config := &tls.Config{Certificates: []tls.Certificate{rootMiscBTestCert(t)}}

	rootMiscBShutdownAfter(t, app, 1000*time.Millisecond)

	cfg = listenConfigDefault()
	require.NoError(t, app.prefork("127.0.0.1:", config, &cfg))
	require.Equal(t, 2, shutdowns, "the hooks run once for each time that the app has served")

	// The child installs the Content-Length/Transfer-Encoding close hook before it serves.
	require.NotNil(t, app.Server().HeaderReceived)
}

// conventions:ignore parallel: sets the package-level testPreforkMaster flag
func Test_App_Prefork_Master_Process(t *testing.T) {
	enableTestPreforkMaster(t)

	// A Shutdown called while no Listen was running is kept for the next one, and the master that
	// takes it returns at once: it spawns no children and runs neither the OnFork nor the OnListen
	// hooks. A master that spawned its dummy children would end with ErrOverRecovery instead.
	stopped := New()
	var forks, listens atomic.Int32
	stopped.Hooks().OnFork(func(int) error {
		forks.Add(1)
		return nil
	})
	stopped.Hooks().OnListen(func(ListenData) error {
		listens.Add(1)
		return nil
	})
	require.NoError(t, stopped.Shutdown())
	stoppedCfg := listenConfigDefault()
	stoppedCfg.PreforkRecoverThreshold = 1
	require.NoError(t, stopped.prefork(":0", nil, &stoppedCfg))
	require.Zero(t, forks.Load(), "the master spawned children for an app that was shut down")
	require.Zero(t, listens.Load(), "the master ran the OnListen hooks for an app that was shut down")
	require.False(t, stopped.shutdownPending, "the master did not take the kept shutdown")

	// The master runs these hooks while it spawns its children and once it has. A Shutdown there waits
	// until the children are gone, which must not depend on the goroutine that runs the hooks. Without
	// the Shutdown, the master would replace the dummy children, which exit immediately, until
	// PreforkRecoverThreshold is exceeded, and then return ErrOverRecovery.
	for _, hook := range []func(app *App, shutdown func() error){
		func(app *App, shutdown func() error) { app.Hooks().OnFork(func(int) error { return shutdown() }) },
		func(app *App, shutdown func() error) {
			app.Hooks().OnListen(func(ListenData) error { return shutdown() })
		},
	} {
		app := New()
		shutdownErr := errors.New("the master did not run the hook")
		hook(app, func() error {
			shutdownErr = app.Shutdown()
			return nil
		})
		cfg := listenConfigDefault()
		cfg.PreforkRecoverThreshold = 1
		cfg.ShutdownDelay = time.Hour // only the children wait for it, not the Shutdown of the master
		require.NoError(t, app.prefork(":0", nil, &cfg))
		require.NoError(t, shutdownErr)
		require.False(t, app.shutdownPending, "the master left a Shutdown for a later run")
	}

	// A replacement always waits a moment, as a signal that stopped the child may be on its way to the master.
	require.Equal(t, preforkSignalSpread, New().newPreforkMaster(&ListenConfig{}, nil).interval)

	// With invalid command, should get a start error immediately
	// (error happens during initial spawning, before recovery loop)
	dummyChildCmd.Store("invalid")

	cfg := listenConfigDefault()
	cfg.PreforkRecoverThreshold = 1
	require.Error(t, New().prefork("127.0.0.1:", nil, &cfg))

	// The master also gives up if it cannot start a replacement.
	dummyChildCmd.Store("go")
	app := New()
	app.Hooks().OnListen(func(ListenData) error {
		dummyChildCmd.Store("invalid")
		return nil
	})
	require.Error(t, app.prefork("127.0.0.1:", nil, &cfg))

	// A shutdown that finds no child left is not late, even if its time is up.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, app.newPreforkMaster(&cfg, nil).wait(ctx))
}

// The master serves no requests, but it reports the same routes and handlers as an app without prefork.
// conventions:ignore parallel: sets the package-level testPreforkMaster flag and swaps os.Stdout
func Test_App_Prefork_Master_Prints_All_Routes(t *testing.T) {
	enableTestPreforkMaster(t)

	app, sub := New(), New()
	sub.Get("/users", emptyHandler).Name("users")
	sub.Post("/users", emptyHandler).Name("create")
	app.Get("/ping", emptyHandler).Name("ping")
	app.Use("/api", sub)

	var handlers int
	app.Hooks().OnListen(func(data ListenData) error {
		handlers = data.HandlerCount
		return app.Shutdown() // returns once the dummy children are gone, and the master still prints
	})
	out := captureOutput(func() {
		require.NoError(t, app.Listen("127.0.0.1:0", ListenConfig{EnablePrefork: true, EnablePrintRoutes: true}))
	})

	require.Equal(t, 5, handlers)
	require.Regexp(t, `Total handlers:\s+5\n`, out)
	var rows []string
	for line := range strings.Lines(out) {
		if strings.Contains(line, "| /") {
			rows = append(rows, strings.Join(strings.Fields(line), " "))
		}
	}
	const handler = " | github.com/gofiber/fiber/v3.emptyHandler"
	require.ElementsMatch(t, []string{
		"GET | /api/users | users" + handler,
		"HEAD | /api/users | users" + handler,
		"POST | /api/users | create" + handler,
		"GET | /ping | ping" + handler,
		"HEAD | /ping | ping" + handler,
	}, rows)
}

// conventions:ignore parallel: calls t.Setenv and swaps os.Stdout and os.Stderr
func Test_App_Prefork_Child_Process_Never_Show_Startup_Message(t *testing.T) {
	setupIsChild(t)

	out := captureOutput(func() {
		cfg := listenConfigDefault()
		app := New()
		app.startupProcess()
		listenData := app.prepareListenData(":0", false, &cfg, nil)
		app.startupMessage(listenData, &cfg)
	})
	require.Empty(t, out)
}

// conventions:ignore parallel: calls t.Setenv
func Test_IsChild(t *testing.T) {
	require.False(t, IsChild())
	setupIsChild(t)
	require.True(t, IsChild())
}

func Test_Prefork_Logger(t *testing.T) {
	t.Parallel()
	l := preforkLogger{}
	// Should not panic
	l.Printf("test %s", "message")
}

// The function a prefork child serves the listener it bound with has to stop on a GracefulContext
// done before it serves, as Listen does: canceled right before it serves, or done before the child
// ran it. It starts to watch the context itself, so this covers the real arming. The fixture and
// the table come from listen_test.go.
func Test_preforkServe_GracefulContext_DoneBeforeServe(t *testing.T) {
	t.Parallel()
	for _, state := range gracefulContextStates {
		t.Run(state.name, func(t *testing.T) {
			t.Parallel()
			f := newGracefulFixture(t)
			// The child calls this right before it serves.
			f.cfg.ListenerAddrFunc = func(net.Addr) { f.cancelAndAwait() }
			state.prepare(f)

			f.requireStopped(t, f.start(func(f *gracefulFixture) error { return f.app.preforkServe(nil, &f.cfg)(f.ln) }))
			listenerEntry.requireClosed(t, f)
		})
	}
}

// A panic before the child serves must not leave the socket it bound open. TLS wraps the listener, so
// closing it has to reach the one underneath.
func Test_preforkServe_ClosesListenerOnPanic(t *testing.T) {
	t.Parallel()
	for name, tlsConfig := range map[string]*tls.Config{
		"plain": nil,
		"tls":   {Certificates: []tls.Certificate{rootMiscBTestCert(t)}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ln, err := net.Listen(NetworkTCP4, "127.0.0.1:0")
			require.NoError(t, err)

			cfg := listenConfigDefault(ListenConfig{ListenerAddrFunc: func(net.Addr) { panic("boom") }})
			require.PanicsWithValue(t, "boom", func() { _ = New().preforkServe(tlsConfig, &cfg)(ln) }) //nolint:errcheck // it panics

			require.ErrorIs(t, ln.Close(), net.ErrClosed)
		})
	}
}

// preforkApp is an app that Test_Prefork_Shutdown runs with two children, each process of it a run of this test binary.
type preforkApp struct {
	// run is the end of main. The GracefulContext of cfg is done once the process has to stop: in the master when the
	// test says so, and in a child when it gets SIGTERM.
	run  func(app *App, cfg ListenConfig)
	name string
	// path is what a client requests from a child before the app stops, and answer what it gets.
	path   string
	answer string
	cfg    ListenConfig
	// clean and late are the numbers of processes that shut down in time and too late, and ended is the number of those
	// whose main ends.
	clean int
	late  int
	ended int
	// either is the number of those that may shut down in time or not: a child without a request that is given no time.
	either int
	// needsSIGTERM is set for an app whose children end only on the signal, which Windows does not have.
	needsSIGTERM bool
	// signalsAll makes the signal reach the children too, as Ctrl+C and systemd do.
	signalsAll bool
}

// main is the main function of the app, in every process. It writes what the test checks to stdout.
func (a *preforkApp) main() {
	who := "master "
	if IsChild() {
		who = "child "
	}
	say := func(what string) { fmt.Fprintln(os.Stdout, who+what) }

	cfg := a.cfg
	cfg.EnablePrefork, cfg.DisableStartupMessage = true, true
	cfg.ListenerAddrFunc = func(addr net.Addr) { say("listens on " + addr.String()) }
	var cancel context.CancelFunc
	cfg.GracefulContext, cancel = context.WithCancel(context.Background())
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGTERM)
	go func() {
		<-signals
		cancel()
	}()

	app := New()
	app.Get("/", func(c Ctx) error {
		say("answers")
		<-app.ShutdownSignal()
		time.Sleep(300 * time.Millisecond) // a master that does not wait is gone by then, and the child with it
		return c.SendString("done")
	})
	app.Get("/stuck", func(Ctx) error {
		say("answers")
		select {}
	})
	app.Hooks().OnPreShutdown(func() error {
		if !IsChild() {
			time.Sleep(500 * time.Millisecond) // the children must not notice yet, nor be replaced if they exit
		}
		say("pre")
		return nil
	})
	app.Hooks().OnPostShutdown(func(err error) error {
		say(fmt.Sprintf("post: %v", err))
		return nil
	})
	children := make(chan int, 10)
	app.Hooks().OnFork(func(pid int) error {
		say("forks")
		children <- pid
		return nil
	})

	if !IsChild() {
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin) //nolint:errcheck // it only waits until the test closes stdin
			for range 2 {
				if child, err := os.FindProcess(<-children); a.signalsAll && err == nil {
					_ = child.Signal(syscall.SIGTERM) //nolint:errcheck // the output shows whether it arrived
				}
			}
			cancel()
		}()
	}

	a.run(app, cfg)
	if len(signals) > 0 {
		say("got a second signal")
	}
	say("ends")
}

// preforkAppEnv makes Test_Prefork_Shutdown the main function of one of its apps.
const preforkAppEnv = "FIBER_TEST_PREFORK_APP"

// A shutdown of the master stops the children too, however it starts, and only then does it return. The children run in
// processes of their own, so this uses a real one for the master as well.
func Test_Prefork_Shutdown(t *testing.T) {
	t.Parallel()
	const addr = "127.0.0.1:0" // each child gets a port of its own
	// onSignal returns the end of a main that waits for the signal and then calls shutdown.
	onSignal := func(shutdown func(app *App)) func(app *App, cfg ListenConfig) {
		return func(app *App, cfg ListenConfig) {
			stop := cfg.GracefulContext.Done()
			cfg.GracefulContext = nil
			go app.Listen(addr, cfg) //nolint:errcheck // main ends in any case
			<-stop
			shutdown(app)
		}
	}
	for _, tc := range []preforkApp{
		{
			name: "GracefulContext",
			run:  func(app *App, cfg ListenConfig) { _ = app.Listen(addr, cfg) }, //nolint:errcheck // main ends in any case
			path: "/", answer: "done", clean: 3, ended: 3,
		},
		{
			// The timeout does not include the delay of the children. They end only if Fiber passes the signal on, and then
			// not before main does.
			name: "ShutdownWithTimeout",
			run: onSignal(func(app *App) {
				_ = app.ShutdownWithTimeout(4 * time.Second) //nolint:errcheck // a hook gets the error
				time.Sleep(time.Second)
			}),
			cfg: ListenConfig{
				ShutdownDelay: 2500 * time.Millisecond, ShutdownTimeout: time.Millisecond, PreforkShutdownGracePeriod: 500 * time.Millisecond,
			},
			path: "/", answer: "done", clean: 3, ended: 3, needsSIGTERM: true,
		},
		{
			// The children are gone before the master stops. It must not replace them.
			name: "signal to every process",
			run:  onSignal(func(app *App) { _ = app.Shutdown() }), //nolint:errcheck // a hook gets the error
			path: "/", answer: "done", clean: 3, ended: 3, needsSIGTERM: true, signalsAll: true,
		},
		{
			// The master stops the children while they stop on their own. To the app, that is one shutdown and one signal.
			name: "signal to every process, delay",
			run: onSignal(func(app *App) {
				_ = app.Shutdown()                  //nolint:errcheck // a hook gets the error
				time.Sleep(1500 * time.Millisecond) // a second signal would come by then
			}),
			cfg:  ListenConfig{ShutdownDelay: time.Second, ShutdownTimeout: time.Millisecond},
			path: "/", answer: "done", clean: 3, ended: 3, needsSIGTERM: true, signalsAll: true,
		},
		{
			name: "zero timeout",
			run: func(app *App, cfg ListenConfig) {
				if !IsChild() {
					context.AfterFunc(cfg.GracefulContext, func() { _ = app.ShutdownWithTimeout(0) }) //nolint:errcheck // a hook gets it
				}
				cfg.GracefulContext = nil
				_ = app.Listen(addr, cfg) //nolint:errcheck // main ends in any case
			},
			cfg:  ListenConfig{ShutdownDelay: time.Hour},
			path: "/stuck", answer: "cut off", late: 2, either: 1, ended: 3,
		},
		{
			name: "children that never shut down",
			run: func(app *App, cfg ListenConfig) {
				if IsChild() {
					app.Hooks().OnPreShutdown(func() error { select {} })
				}
				_ = app.Listen(addr, cfg) //nolint:errcheck // main ends in any case
			},
			cfg:  ListenConfig{ShutdownTimeout: time.Millisecond, PreforkShutdownGracePeriod: time.Second},
			path: "/", answer: "cut off", late: 1, ended: 1,
		},
		{
			// The shutdown has no limit, so the master would wait for these children forever.
			name: "children that do not react",
			run: onSignal(func(app *App) {
				if IsChild() {
					select {}
				}
				_ = app.Shutdown() //nolint:errcheck // a hook gets the error
			}),
			cfg:  ListenConfig{PreforkShutdownGracePeriod: time.Second},
			path: "/", answer: "done", clean: 3, ended: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if os.Getenv(preforkAppEnv) != "" {
				tc.main()
				return
			}
			if tc.needsSIGTERM && runtime.GOOS == windowsOS {
				t.Skip("Windows has no SIGTERM")
			}

			exe, err := os.Executable()
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, "-test.run=^"+t.Name()+"$")
			for _, arg := range os.Args {
				if strings.HasPrefix(arg, "-test.gocoverdir=") {
					cmd.Args = append(cmd.Args, arg) // the coverage of the app counts too
				}
			}
			cmd.Env = append(os.Environ(), preforkAppEnv+"=1", "GOMAXPROCS=2", "GORACE=atexit_sleep_ms=0")
			cmd.Stderr = os.Stderr
			stdin, err := cmd.StdinPipe()
			require.NoError(t, err)
			stdout, err := cmd.StdoutPipe()
			require.NoError(t, err)
			require.NoError(t, cmd.Start())

			var output strings.Builder
			lines := bufio.NewScanner(stdout)
			// next returns the rest of the next line that begins with prefix, or fails the test if there is none.
			next := func(prefix string) string {
				for lines.Scan() {
					fmt.Fprintln(&output, lines.Text())
					if rest, ok := strings.CutPrefix(lines.Text(), prefix); ok {
						return rest
					}
				}
				require.FailNow(t, "the app ended early", output.String())
				return ""
			}
			child := next("child listens on ")
			next("child listens on ")
			answer := make(chan string, 1)
			go func() {
				_, body, err := fasthttp.GetTimeout(nil, "http://"+child+tc.path, 20*time.Second)
				if err != nil {
					body = []byte("cut off")
				}
				answer <- string(body)
			}()
			next("child answers")

			require.NoError(t, stdin.Close())
			for lines.Scan() { // until every process is gone
				fmt.Fprintln(&output, lines.Text())
			}
			require.NoError(t, cmd.Wait(), output.String())

			require.Equal(t, tc.answer, apptest.Recv(t, answer, listenWait), output.String())
			require.Equal(t, 3, strings.Count(output.String(), " pre\n"), output.String())
			clean, late := strings.Count(output.String(), " post: <nil>\n"), strings.Count(output.String(), " post: context deadline exceeded\n")
			require.Equal(t, tc.clean+tc.late+tc.either, clean+late, output.String())
			require.GreaterOrEqual(t, clean, tc.clean, output.String())
			require.GreaterOrEqual(t, late, tc.late, output.String())
			require.Equal(t, tc.ended, strings.Count(output.String(), " ends\n"), output.String())
			require.Equal(t, 2, strings.Count(output.String(), " forks\n"), "the master replaced a child")
			require.NotContains(t, output.String(), "second signal")
			masterFirst := strings.Index(output.String(), "master pre") < strings.Index(output.String(), "child pre")
			require.NotEqual(t, tc.signalsAll, masterFirst, "the children stop after the hooks of the master, or on their own")
		})
	}
}

// The hooks of a child run once. Every shutdown waits for them, except one that a hook calls for.
// conventions:ignore parallel: calls t.Setenv
func Test_Prefork_Child_ShutdownHooks(t *testing.T) {
	setupIsChild(t)
	app, calls, others := New(), 0, make(chan error, 2)
	hook := func() error {
		calls++
		go func() { others <- app.Shutdown() }()
		time.Sleep(20 * time.Millisecond)
		require.Empty(t, others, "a shutdown returned before the hooks were done")
		return app.Shutdown()
	}
	app.Hooks().OnPreShutdown(hook)
	app.Hooks().OnPostShutdown(func(error) error { return hook() })
	apptest.Bounded(t, listenWait, "the shutdown", func() { require.NoError(t, app.Shutdown()) })
	require.NoError(t, apptest.Recv(t, others, listenWait))
	require.NoError(t, apptest.Recv(t, others, listenWait))

	// The app was not running, so this was the shutdown of the next run. The run after that has its own.
	for range 2 {
		require.NoError(t, app.preforkServe(nil, &ListenConfig{})(fasthttputil.NewInmemoryListener()))
		require.NoError(t, app.Shutdown())
	}
	require.Equal(t, 4, calls)
}

// A shutdown of a child reports the time limit of the master like its own, even if it has both.
func Test_limitContext(t *testing.T) {
	t.Parallel()
	master, giveUp := context.WithCancel(t.Context())
	ctx, cancel := context.WithTimeout(limitContext{master}, time.Hour)
	defer cancel()
	giveUp()
	apptest.Recv(t, ctx.Done(), listenWait)
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
}

func setupIsChild(t *testing.T) {
	t.Helper()

	// Set the environment variable that fasthttp's prefork.IsChild() checks
	t.Setenv("FASTHTTP_PREFORK_CHILD", "1")
	// A child that listens runs on one processor from then on, and the tests after this one should not.
	procs := runtime.GOMAXPROCS(0)
	t.Cleanup(func() { runtime.GOMAXPROCS(procs) })
}

// conventions:ignore parallel: installs the package-level prefork test seams
func Test_App_Prefork_UnsupportedNetwork(t *testing.T) {
	enableTestPreforkMaster(t)

	for _, network := range []string{NetworkUnix, "udp"} {
		t.Run(network, func(t *testing.T) {
			app := New()
			var hooks atomic.Int32
			app.Hooks().OnFork(func(int) error {
				hooks.Add(1)
				return nil
			})
			app.Hooks().OnListen(func(ListenData) error {
				hooks.Add(1)
				return nil
			})

			err := app.Listen("fiber.sock", ListenConfig{
				EnablePrefork:           true,
				ListenerNetwork:         network,
				DisableStartupMessage:   true,
				PreforkRecoverThreshold: 1,
			})
			require.ErrorIs(t, err, errPreforkNetwork)
			require.ErrorContains(t, err, network)
			require.Zero(t, hooks.Load(), "the master spawned children or ran the OnListen hooks")
		})
	}

	// These networks still reach the dummy children, which exit immediately.
	for _, network := range []string{NetworkTCP, NetworkTCP4, NetworkTCP6} {
		t.Run(network, func(t *testing.T) { rootrestRequireOverRecovery(t, New(), &ListenConfig{ListenerNetwork: network}) })
	}
}

func enableTestPreforkMaster(t *testing.T) {
	t.Helper()

	previous := testPreforkMaster
	testPreforkMaster = true
	t.Cleanup(func() {
		testPreforkMaster = previous
		dummyChildCmd.Store("go")
	})
}

func enableTestOnPrefork(t *testing.T) {
	t.Helper()

	previous := testOnPrefork
	testOnPrefork = true
	t.Cleanup(func() { testOnPrefork = previous })
}
