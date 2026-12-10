package sse

import (
	"sync"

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

// begin runs when a shutdown of the app starts.
func (s *shutdownSignal) begin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running == 0 {
		close(s.done)
	}
	s.running++
}

// finish runs when a shutdown of the app has returned, also one that gave up waiting, after
// which the app can serve again. It leaves the signal alone for a shutdown whose start it
// did not see, one that ran while the hooks were registered.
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

// shutdownSignals holds the signal of each app a handler serves: one, unless the handler is
// registered on several apps. A handler keeps its own, so no app outlives its handlers here.
type shutdownSignals struct {
	byApp map[*fiber.App]*shutdownSignal
	mu    sync.Mutex
}

// of returns the signal of app, the one that serves the request, also for a route of a
// mounted app. The first call for an app registers the hooks that feed the signal, which so
// run after the shutdown hooks the app had by then.
func (s *shutdownSignals) of(app *fiber.App) *shutdownSignal {
	s.mu.Lock()
	defer s.mu.Unlock()
	if signal, ok := s.byApp[app]; ok {
		return signal
	}

	signal := newShutdownSignal()
	if s.byApp == nil {
		s.byApp = make(map[*fiber.App]*shutdownSignal, 1)
	}
	s.byApp[app] = signal
	hooks := app.Hooks()
	hooks.OnPreShutdown(func() error {
		signal.begin()
		return nil
	})
	hooks.OnPostShutdown(func(error) error {
		signal.finish()
		return nil
	})
	return signal
}
