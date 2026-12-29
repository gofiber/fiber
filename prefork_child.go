package fiber

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v3/log"
)

// preforkPipe returns two contexts for what the master of this prefork child tells it through the pipe between them. The
// first is done once the child has to shut down, and the second once the master does not wait for it any longer. In any
// other process, or if the master dies before it tells the child to stop, neither is ever done.
var preforkPipe = sync.OnceValues(func() (context.Context, context.Context) {
	var master int
	var fd uintptr
	_, err := fmt.Sscanf(os.Getenv(preforkPipeEnv), "%d:%d", &master, &fd)
	if err != nil || master != os.Getppid() { // a process that a child starts inherits both, but they are not for it
		return context.Background(), context.Background()
	}

	stop, cancelStop := context.WithCancel(context.Background())
	giveUp, cancelGiveUp := context.WithCancel(context.Background())
	pipe := os.NewFile(fd, "prefork master")
	go func() {
		// The master writes a byte, and closes the pipe later. The system closes it as well, once the master is gone.
		buf := make([]byte, 1)
		if n, _ := pipe.Read(buf); n > 0 { //nolint:errcheck // whatever the error is, there is no byte
			cancelStop()
			_, _ = pipe.Read(buf) //nolint:errcheck // it only waits for the end of the pipe
			cancelGiveUp()
		}
	}()
	return stop, limitContext{giveUp}
})

// limitContext reports context.DeadlineExceeded once it is done, like any shutdown that has reached its time limit.
type limitContext struct {
	context.Context //nolint:containedctx // it is a context
}

func (c limitContext) Err() error {
	if c.Context.Err() == nil {
		return nil
	}
	return context.DeadlineExceeded
}

// Value hides the context inside, because a context derived from this one would take its error from there.
func (limitContext) Value(any) any {
	return nil
}

// childConfig returns cfg with a GracefulContext that is also done once the master tells this child to stop.
func childConfig(cfg *ListenConfig) *ListenConfig {
	stop, _ := preforkPipe()
	if stop.Done() == nil {
		return cfg
	}

	child := *cfg
	child.GracefulContext = stop
	if cfg.GracefulContext != nil {
		ctx, cancel := context.WithCancel(cfg.GracefulContext)
		context.AfterFunc(stop, cancel)
		child.GracefulContext = ctx
	}
	return &child
}

// shutdownHooks runs the OnPreShutdown and the OnPostShutdown hooks once. Every shutdown has its own, except in a
// prefork child: the master and the app can both shut it down, often at the same time, and it has to look like one
// shutdown to the hooks.
type shutdownHooks struct {
	pre, post sync.Once
	// byApp is set once the app has called for a shutdown itself, and forNextRun as long as a shutdown that found no run
	// waits for one to stop. Guarded by app.mutex.
	byApp, forNextRun bool
}

// shutdownHooksLocked returns the hooks for a shutdown that begins now. The caller holds app.mutex.
func (app *App) shutdownHooksLocked() *shutdownHooks {
	hooks := &shutdownHooks{forNextRun: len(app.runs) == 0}
	switch {
	case !IsChild():
	case app.childHooks == nil:
		app.childHooks = hooks
	case bytes.Contains(debug.Stack(), []byte("gofiber/fiber/v3.(*Hooks).execute")):
		// A hook calls for this shutdown and waits for it. So this one must not wait for the hooks, and leaves them to the
		// shutdown that runs them. The hook may be one of another app, because two apps can shut each other down.
		hooks.pre.Do(func() {})
		hooks.post.Do(func() {})
	default:
		hooks = app.childHooks
	}
	return hooks
}

// endChildRun ends the run of a prefork child. If its master stopped it, main may still wait for a signal that only the
// master got. So unless the app reacts within a second, the child sends itself SIGTERM. Any sooner, and it could be the
// second signal of an app that quits at once on that. If the app does not react to SIGTERM either, the child exits after
// the grace period, or its master could wait for it forever.
func (g *gracefulRun) endChildRun(cfg *ListenConfig) {
	if !g.stopAndWait() {
		return
	}

	unlessAppReacts := func(wait time.Duration, do func()) {
		time.AfterFunc(wait, func() {
			g.app.mutex.Lock()
			byApp := g.app.childHooks != nil && g.app.childHooks.byApp
			g.app.mutex.Unlock()
			if !byApp && (cfg.GracefulContext == nil || cfg.GracefulContext.Err() == nil) {
				do()
			}
		})
	}
	grace := cfg.gracePeriod()
	unlessAppReacts(time.Second, func() {
		raiseSIGTERM()
		unlessAppReacts(grace, func() {
			log.Warnf("[Shutdown] main has not ended %v after this prefork child has shut down, so the child exits. "+
				"If main waits for a signal, it has to handle SIGTERM.", grace)
			os.Exit(1) //nolint:revive // nothing else ends this process
		})
	})
}

// raiseSIGTERM sends this process SIGTERM, at most once. It does nothing on Windows.
var raiseSIGTERM = sync.OnceFunc(func() {
	// Without a handler, the signal would end the process before main is done.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM)
	defer signal.Stop(signals)
	if self, err := os.FindProcess(os.Getpid()); err == nil && self.Signal(syscall.SIGTERM) == nil {
		<-signals
	}
})
