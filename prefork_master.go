package fiber

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/valyala/fasthttp/prefork"
)

const (
	// preforkChildEnv makes a process a prefork child, see IsChild. fasthttp defines it.
	preforkChildEnv = "FASTHTTP_PREFORK_CHILD"
	// preforkPipeEnv tells a prefork child the PID of its master and the descriptor of the pipe from it.
	preforkPipeEnv = "FIBER_PREFORK_PIPE"
)

// preforkSignalSpread is how far apart the processes of an app may notice a signal that all of them get, as with Ctrl+C.
const preforkSignalSpread = 100 * time.Millisecond

// errPreforkStopping is why a master that is shutting down starts no child.
var errPreforkStopping = errors.New("prefork: the app is shutting down")

// preforkMaster starts the children of a prefork master, replaces the ones that exit and stops them all with the app.
// fasthttp's Prefork starts and replaces children too, but it cannot be told to stop.
//
// The master tells a child to shut down through a pipe. A signal would not do: Ctrl+C and systemd send theirs to the
// children as well, and many apps quit at once when they get a second one. The pipe also reaches a child that handles
// no signals, and it works on Windows.
type preforkMaster struct {
	logger prefork.Logger
	// onFork runs the OnFork hooks.
	onFork func(pid int)
	// refuse closes stopping. The master starts no child after that.
	refuse   func()
	stopping chan struct{}
	// gone is closed once the children have been told to shut down and none is left.
	gone chan struct{}
	// exits receives the PID of each child that has to be replaced.
	exits chan int
	// children are the running ones, each with the pipe to it. Guarded by mu.
	children map[*exec.Cmd]*os.File
	running  sync.WaitGroup
	// threshold is the number of exits after which the master gives up, and interval the wait before a replacement. A
	// signal that has stopped a child may still be on its way to the master.
	threshold int
	interval  time.Duration
	// delay is the ShutdownDelay of the children.
	delay time.Duration
	// grace is the time that a child has to exit once the master does not wait for its requests any longer.
	grace   time.Duration
	telling sync.Once
	mu      sync.Mutex
	// stoppedByApp is set once a shutdown of the app stops the master. Listen then returns no error.
	stoppedByApp atomic.Bool
}

// gracePeriod returns the PreforkShutdownGracePeriod or its default.
func (cfg *ListenConfig) gracePeriod() time.Duration {
	if cfg.PreforkShutdownGracePeriod <= 0 {
		return 5 * time.Second
	}
	return cfg.PreforkShutdownGracePeriod
}

func (app *App) newPreforkMaster(cfg *ListenConfig, logger prefork.Logger) *preforkMaster {
	stopping := make(chan struct{})
	m := &preforkMaster{
		logger:    logger,
		refuse:    sync.OnceFunc(func() { close(stopping) }),
		stopping:  stopping,
		gone:      make(chan struct{}),
		exits:     make(chan int),
		children:  make(map[*exec.Cmd]*os.File),
		threshold: cfg.PreforkRecoverThreshold,
		interval:  max(cfg.PreforkRecoverInterval, preforkSignalSpread),
		delay:     cfg.ShutdownDelay,
		grace:     cfg.gracePeriod(),
		onFork: func(pid int) {
			if testOnPrefork {
				pid = dummyPid
			}
			app.hooks.executeOnForkHooks(pid)
		},
	}
	if m.threshold == 0 {
		m.threshold = max(1, runtime.GOMAXPROCS(0)/2)
	}
	return m
}

// stopRecoveryLocked begins the shutdown of the prefork masters of the app: from now on, they replace no child that
// exits. A child that got the signal too can be gone before the OnPreShutdown hooks of its master are done. It returns
// the masters and the longest ShutdownDelay of their children. The caller holds app.mutex.
func (app *App) stopRecoveryLocked() ([]*preforkMaster, time.Duration) {
	var masters []*preforkMaster
	var delay time.Duration
	for run := range app.runs {
		if run.master != nil {
			run.master.stoppedByApp.Store(true)
			run.master.refuse()
			masters = append(masters, run.master)
			delay = max(delay, run.master.delay)
		}
	}
	return masters, delay
}

// run starts the children, passes their PIDs to ready and replaces the ones that exit, until the app shuts down or too
// many have exited. It returns once no child is left.
func (m *preforkMaster) run(ready func(pids []int)) error {
	defer func() {
		if !m.stoppedByApp.Load() {
			ctx, cancel := context.WithTimeout(context.Background(), m.delay+m.grace)
			defer cancel()
			m.tell()
			_ = m.wait(ctx) //nolint:errcheck // the master gives up for another reason
		}
		<-m.gone
	}()

	pids := make([]int, runtime.GOMAXPROCS(0))
	for i := range pids {
		pid, err := m.start()
		if err != nil {
			return err
		}
		pids[i] = pid
	}
	ready(pids)

	for exits := 1; ; exits++ {
		var pid int
		select {
		case <-m.stopping:
			return nil
		case pid = <-m.exits:
		}
		if exits > m.threshold {
			m.logger.Printf("prefork: child exits (%d) exceed RecoverThreshold (%d), terminating master", exits, m.threshold)
			return prefork.ErrOverRecovery
		}
		newPID, err := m.start()
		if err != nil {
			return err
		}
		m.logger.Printf("prefork: child %d crashed, recovered with new PID %d", pid, newPID)
	}
}

// start starts a child and runs the OnFork hooks.
func (m *preforkMaster) start() (int, error) {
	cmd, err := m.spawn()
	if err != nil {
		return 0, err
	}
	m.onFork(cmd.Process.Pid)
	return cmd.Process.Pid, nil
}

func (m *preforkMaster) spawn() (*exec.Cmd, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-m.stopping:
		return nil, errPreforkStopping
	default:
	}

	cmd, err := preforkCommand()
	if err != nil {
		return nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("prefork: open the pipe to a child: %w", err)
	}
	defer r.Close() //nolint:errcheck // the child has its own copy
	fd, err := inheritPipe(cmd, r)
	if err == nil {
		cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%d:%d", preforkPipeEnv, os.Getpid(), fd))
		err = cmd.Start()
	}
	if err != nil {
		_ = w.Close() //nolint:errcheck // nobody reads from it
		return nil, fmt.Errorf("prefork: start a child: %w", err)
	}

	m.children[cmd] = w
	m.running.Go(func() { m.watch(cmd) })
	return cmd, nil
}

// watch waits until a child has exited and asks for a replacement after the interval, unless the master is stopping.
func (m *preforkMaster) watch(cmd *exec.Cmd) {
	pid := cmd.Process.Pid
	if err := cmd.Wait(); err != nil {
		m.logger.Printf("prefork: child PID %d exited: %v", pid, err)
	} else {
		m.logger.Printf("prefork: child PID %d exited cleanly", pid)
	}

	m.mu.Lock()
	_ = m.children[cmd].Close() //nolint:errcheck // nobody reads from it any more
	delete(m.children, cmd)
	m.mu.Unlock()

	select {
	case <-m.stopping:
		return
	case <-time.After(m.interval):
	}
	select {
	case <-m.stopping:
	case m.exits <- pid:
	}
}

// tell tells the children to shut down.
func (m *preforkMaster) tell() {
	m.telling.Do(func() {
		m.refuse()
		m.eachChild(func(_ *exec.Cmd, pipe *os.File) {
			_, _ = pipe.Write([]byte{0}) //nolint:errcheck // the child may be gone already
		})
		go func() {
			m.running.Wait()
			close(m.gone)
		}()
	})
}

// wait returns once the children that have been told to shut down are gone. If ctx is done first, it returns the error
// of ctx, and the children do not wait for their requests any longer either. The master kills the ones that are left
// after the grace period.
func (m *preforkMaster) wait(ctx context.Context) error {
	select {
	case <-m.gone:
		return nil
	case <-ctx.Done():
	}

	left := m.eachChild(func(_ *exec.Cmd, pipe *os.File) {
		_ = pipe.Close() //nolint:errcheck // the child sees the end of the pipe in any case
	})
	if left == 0 {
		return nil
	}
	time.AfterFunc(m.grace, func() {
		m.eachChild(func(cmd *exec.Cmd, _ *os.File) {
			m.logger.Printf("prefork: killing child PID %d, which did not exit in time", cmd.Process.Pid)
			_ = cmd.Process.Kill() //nolint:errcheck // it fails only if the child is gone
		})
	})
	return ctx.Err() //nolint:wrapcheck // a shutdown returns it unwrapped
}

// eachChild calls f for each running child and returns their number.
func (m *preforkMaster) eachChild(f func(cmd *exec.Cmd, pipe *os.File)) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	for cmd, pipe := range m.children {
		f(cmd, pipe)
	}
	return len(m.children)
}

// preforkCommand returns the command that starts a child: this program with the same arguments.
func preforkCommand() (*exec.Cmd, error) {
	var cmd *exec.Cmd
	if testPreforkMaster {
		cmd = dummyCmd()
	} else {
		executable, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("prefork: resolve executable: %w", err)
		}
		cmd = exec.Command(executable, os.Args[1:]...) //nolint:gosec // it is this program
	}
	cmd.Env = append(os.Environ(), preforkChildEnv+"=1")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd, nil
}
