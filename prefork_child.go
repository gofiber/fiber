package fiber

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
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
		if n, _ := pipe.Read(buf); n == 0 { //nolint:errcheck // whatever the error is, there is no byte
			return
		}
		cancelStop()
		_, _ = pipe.Read(buf) //nolint:errcheck // it only waits for the end of the pipe
		cancelGiveUp()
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
	// byApp is set once the app has called for a shutdown itself. Guarded by app.mutex.
	byApp bool
}

// shutdownHooksLocked returns the hooks for a shutdown that begins now. The caller holds app.mutex.
func (app *App) shutdownHooksLocked() *shutdownHooks {
	if app.childHooks != nil {
		return app.childHooks
	}
	hooks := &shutdownHooks{}
	if IsChild() {
		app.childHooks = hooks
	}
	return hooks
}

// endChildRun ends the run of a prefork child. If its master stopped it and the app does not know, it also sends this
// process SIGTERM: maybe only the master got the signal, and main still waits for one. The app gets a moment to react
// to a signal of its own first, as it may quit at once on the second.
func (g *gracefulRun) endChildRun(cfg *ListenConfig) {
	if !g.stopAndWait() {
		return
	}
	time.AfterFunc(time.Second, func() {
		g.app.mutex.Lock()
		byApp := g.app.childHooks != nil && g.app.childHooks.byApp
		g.app.mutex.Unlock()
		if !byApp && (cfg.GracefulContext == nil || cfg.GracefulContext.Err() == nil) {
			raiseSIGTERM()
		}
	})
}

// raiseSIGTERM sends this process SIGTERM, at most once. It does nothing on Windows.
var raiseSIGTERM = sync.OnceFunc(func() {
	// Without a handler, the signal would end the process before main is done.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGTERM)
	if self, err := os.FindProcess(os.Getpid()); err == nil {
		_ = self.Signal(syscall.SIGTERM) //nolint:errcheck // Windows has no signals
	}
})
