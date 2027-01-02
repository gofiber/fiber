package fiber

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"sync/atomic"

	"github.com/valyala/fasthttp/prefork"
)

// Test seams for prefork testing - allows injecting dummy commands
var (
	testPreforkMaster = false
	testOnPrefork     = false
	dummyPid          = 1
	dummyChildCmd     atomic.Value
)

var errPreforkNetwork = errors.New("prefork: ListenerNetwork must be a TCP network")

// IsChild determines if the current process is a child of Prefork
func IsChild() bool {
	return prefork.IsChild()
}

// prefork manages child processes to make use of the OS REUSEPORT feature. A child listens and watches its master with
// fasthttp's prefork package, and the master runs a preforkMaster.
func (app *App) prefork(addr string, tlsConfig *tls.Config, cfg *ListenConfig) error {
	if cfg == nil {
		cfg = &ListenConfig{}
	}

	// The children cannot bind any other network. Without this check the master would respawn them
	// until RecoverThreshold is exceeded, after it has run the OnFork and OnListen hooks.
	switch cfg.ListenerNetwork {
	case "", NetworkTCP, NetworkTCP4, NetworkTCP6:
	default:
		return fmt.Errorf("%w, got %q", errPreforkNetwork, cfg.ListenerNetwork)
	}

	// Use configured logger or default to Fiber's log package
	var logger prefork.Logger
	if cfg.PreforkLogger != nil {
		logger = cfg.PreforkLogger
	} else {
		logger = preforkLogger{}
	}

	if IsChild() {
		p := &prefork.Prefork{
			Network:       cfg.ListenerNetwork,
			Reuseport:     true,
			Logger:        logger,
			OnMasterDeath: func() { os.Exit(1) }, //nolint:revive // Exiting child process is intentional
			// wraps TLS, starts up the process and serves
			ServeFunc: app.preforkServe(tlsConfig, cfg),
		}
		if err := p.ListenAndServe(addr); err != nil {
			return fmt.Errorf("prefork: %w", err)
		}
		return nil
	}

	// The master never serves. Its run is there from the start, so that every shutdown of the app finds the children,
	// and a Shutdown called while it supervises them is not left for a later run of the process.
	run := &gracefulRun{app: app, master: app.newPreforkMaster(cfg, logger)}
	run.start(cfg)
	defer run.stopAndWait()

	// A Shutdown called while no Listen was running was kept for this one and has shut the app
	// down already, so the master returns at once: it spawns no children, and runs neither the
	// OnFork nor the OnListen hooks.
	if run.keptShutdown {
		return nil
	}

	// all children spawned → startup message & OnListen hooks
	err := run.master.run(func(childPIDs []int) {
		// The master serves nothing, but the handler count and the route table need the mounted and HEAD routes.
		app.startupProcess()
		listenData := app.prepareListenData(addr, tlsConfig != nil, cfg, childPIDs)
		app.runOnListenHooks(listenData)
		app.printMessages(cfg, listenData)
	})
	if err != nil && !run.master.stoppedByApp.Load() {
		return fmt.Errorf("prefork: %w", err)
	}
	return nil
}

// preforkServe returns what a prefork child runs on the listener it has bound: it starts its
// run, which watches GracefulContext and the master, wraps TLS around the listener, starts up the
// process and serves.
func (app *App) preforkServe(tlsConfig *tls.Config, cfg *ListenConfig) func(ln net.Listener) error {
	return func(ln net.Listener) error {
		// Start the run only once the child has its listener, so that a bind that failed never
		// ran the shutdown hooks, and wait out the shutdown before returning.
		run := app.startRun(childConfig(cfg))
		defer run.endChildRun(cfg)

		// wrap a tls config around the listener if provided
		if tlsConfig != nil {
			ln = tls.NewListener(ln, tlsConfig)
		}

		// Close the listener on any path that doesn't reach Serve, such as a panicking
		// ListenerAddrFunc, as Listen does, so the bound socket isn't leaked.
		served := false
		defer func() {
			if !served {
				_ = ln.Close() //nolint:errcheck // best-effort cleanup on the error path
			}
		}()

		// prepare the server for the start
		app.startupProcess()
		app.hookServer()

		if cfg.ListenerAddrFunc != nil {
			cfg.ListenerAddrFunc(ln.Addr())
		}

		// listen for incoming connections
		served = true
		return app.serve(run, ln)
	}
}

// dummyCmd is for internal prefork testing
func dummyCmd() *exec.Cmd {
	command := "go"
	if storeCommand := dummyChildCmd.Load(); storeCommand != nil && storeCommand != "" {
		command = storeCommand.(string) //nolint:forcetypeassert,errcheck // We always store a string in here
	}
	if runtime.GOOS == windowsOS {
		return exec.Command("cmd", "/C", command, "version")
	}
	return exec.Command(command, "version")
}
