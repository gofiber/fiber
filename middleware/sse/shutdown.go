package sse

import (
	"runtime"
	"sync"
	"weak"

	"github.com/gofiber/fiber/v3"
)

// shutdownSignal tells the streams of an app that the app is shutting down. The app's
// OnPreShutdown and OnPostShutdown hooks feed it. The server's own signal, RequestCtx.Done,
// would not do: it stays closed once a shutdown has given up waiting for the connections,
// and would end every stream opened after that.
type shutdownSignal struct {
	// done is closed while a shutdown of the app runs.
	done chan struct{}
	// running counts the shutdowns that have begun and not returned, as calls can overlap.
	running int
	mu      sync.Mutex
}

func newShutdownSignal() *shutdownSignal {
	return &shutdownSignal{done: make(chan struct{})}
}

// begin runs when a shutdown of the app starts. A finish follows each begin, as the app
// defers its post-shutdown hooks once the pre-shutdown hooks have run. Only a pre-shutdown
// hook registered after this one that panics keeps the two apart: a caller of the shutdown
// that recovers from it and goes on serving is left with a signal that stays closed.
func (s *shutdownSignal) begin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running == 0 {
		close(s.done)
	}
	s.running++
}

// finish runs when a shutdown of the app has returned, also one that gave up waiting, after
// which the app can serve again. The hooks carry no identity, so it cannot tell which
// shutdown it ends. While none it saw begin runs, it leaves the signal alone, as for a
// shutdown that was already running when the hooks were registered. While one runs, it counts
// as that one's end, so a shutdown that began before the registration and returns while a
// later one runs reopens the signal early. Closing that gap needs a shutdown signal from
// Fiber itself.
func (s *shutdownSignal) finish() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running == 0 {
		return
	}
	s.running--
	if s.running == 0 {
		s.done = make(chan struct{})
	}
}

// wait returns a channel that is closed while a shutdown of the app runs.
func (s *shutdownSignal) wait() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done
}

// shutdownSignals holds the signal of each app that has served a stream. Every handler of an
// app shares it, so one that is built for each request does not hook into the app each time.
// The keys are weak: the registry keeps no app alive, and an app that is collected takes its
// entry along.
type shutdownSignals struct {
	byApp map[weak.Pointer[fiber.App]]*shutdownSignal
	mu    sync.Mutex
}

// appShutdowns is the registry the handlers of this package share.
var appShutdowns shutdownSignals

// of returns the signal of app, the one that serves the request, also for a route of a
// mounted app. The first call for an app registers the hooks that feed the signal, which so
// run after the shutdown hooks the app had by then.
func (s *shutdownSignals) of(app *fiber.App) *shutdownSignal {
	key := weak.Make(app)
	s.mu.Lock()
	signal, known := s.byApp[key]
	if !known {
		signal = newShutdownSignal()
		if s.byApp == nil {
			s.byApp = make(map[weak.Pointer[fiber.App]]*shutdownSignal)
		}
		s.byApp[key] = signal
	}
	s.mu.Unlock()
	if known {
		return signal
	}

	// Outside the lock of the registry, which the apps share: registering a hook takes the
	// lock of the app. The post-shutdown hook goes first. A shutdown takes its pre-shutdown
	// hooks when it begins and its post-shutdown hooks when it returns, so one that calls
	// begin then calls finish too, even if it runs while these two calls are made: one that
	// calls only finish is one whose start the signal did not see (see finish).
	hooks := app.Hooks()
	hooks.OnPostShutdown(func(error) error {
		signal.finish()
		return nil
	})
	hooks.OnPreShutdown(func() error {
		signal.begin()
		return nil
	})
	runtime.AddCleanup(app, s.forget, key)
	return signal
}

// forget drops the entry of an app that has been collected.
func (s *shutdownSignals) forget(key weak.Pointer[fiber.App]) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byApp, key)
}
