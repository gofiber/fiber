package apptest_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp/fasthttputil"

	"github.com/gofiber/fiber/v3/internal/apptest"
)

// fakeServer stands in for *fiber.App as a Server: it echoes what each connection sends until
// Shutdown closes its listener, or, with early set, returns startErr before it serves.
type fakeServer struct {
	startErr    error
	exitErr     error
	shutdownErr error
	ln          net.Listener
	configs     []testConfig
	linger      time.Duration // how long Listener takes to return once the listener is closed
	shutdowns   int
	mu          sync.Mutex
	early       bool
}

func (s *fakeServer) Listener(ln net.Listener, config ...testConfig) error {
	if s.early {
		return s.startErr
	}
	s.mu.Lock()
	s.ln, s.configs = ln, config
	s.mu.Unlock()
	for {
		conn, err := ln.Accept()
		if err != nil {
			time.Sleep(s.linger)
			if s.exitErr != nil {
				return s.exitErr
			}
			return net.ErrClosed
		}
		go func() { _, _ = io.Copy(conn, conn) }() //nolint:errcheck // ends when the test closes conn
	}
}

func (s *fakeServer) Shutdown() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shutdowns++
	if err := s.ln.Close(); err != nil {
		return fmt.Errorf("close listener: %w", err)
	}
	return s.shutdownErr
}

func Test_Serve(t *testing.T) {
	t.Parallel()
	t.Run("serves until the test ends", func(t *testing.T) {
		t.Parallel()
		srv := &fakeServer{}
		fake := &fakeTB{}
		fake.run(func(tb *fakeTB) {
			conn := apptest.Dial(tb, apptest.Serve(tb, srv, testConfig{timeout: 3}))
			_, err := conn.Write([]byte("ping"))
			require.NoError(tb, err)
			buf := make([]byte, 4)
			_, err = io.ReadFull(conn, buf)
			require.NoError(tb, err)
			require.Equal(tb, "ping", string(buf))
			require.Zero(tb, srv.shutdowns, "still serving while the test runs")
		})
		require.False(t, fake.failed, fake.output())
		require.Equal(t, 1, srv.shutdowns, "shut down by the cleanup")
		require.Equal(t, []testConfig{{timeout: 3}}, srv.configs)
	})

	// Another shutdown would run the hooks of an app once more, which can dial the closed listener.
	t.Run("leaves a server alone that the test shut down", func(t *testing.T) {
		t.Parallel()
		srv := &fakeServer{linger: 50 * time.Millisecond}
		fake := &fakeTB{}
		fake.run(func(tb *fakeTB) {
			apptest.Serve(tb, srv)
			require.NoError(tb, srv.Shutdown())
		})
		require.False(t, fake.failed, fake.output())
		require.Equal(t, 1, srv.shutdowns)
	})

	for _, tc := range []struct {
		srv  *fakeServer
		name string
		want string
	}{
		{name: "stops early with an error", srv: &fakeServer{early: true, startErr: errors.New("hook failed")}, want: "hook failed"},
		{name: "stops early", srv: &fakeServer{early: true}, want: "the server stopped before it served"},
		{name: "shutdown error", srv: &fakeServer{shutdownErr: errors.New("shutdown failed")}, want: "shutdown failed"},
		{name: "serve error", srv: &fakeServer{exitErr: errors.New("serve failed")}, want: "serve failed"},
	} {
		t.Run(tc.name+" fails the test", func(t *testing.T) {
			t.Parallel()
			require.Contains(t, failure(t, func(tb *fakeTB) { apptest.Serve(tb, tc.srv) }), tc.want)
		})
	}
}

// httpServer is a Server that speaks HTTP/2 where its listener offers it.
type httpServer struct{ http.Server }

func (s *httpServer) Listener(ln net.Listener, _ ...testConfig) error {
	return errors.Join(s.Serve(ln), net.ErrClosed)
}

func (s *httpServer) Shutdown() error { return s.Server.Shutdown(context.Background()) } //nolint:wrapcheck // the test notices

func Test_ServeHTTP2(t *testing.T) {
	t.Parallel()
	srv := new(httpServer)
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, r.Proto) })
	fake := &fakeTB{}
	fake.run(func(tb *fakeTB) {
		url, client := apptest.ServeHTTP2(tb, srv, testConfig{})
		resp, err := client.Get(url) //nolint:noctx // the client has a timeout
		require.NoError(tb, err)
		require.Equal(tb, "HTTP/2.0", apptest.Body(tb, resp))
	})
	require.False(t, fake.failed, fake.output())
	require.ErrorIs(t, srv.ListenAndServe(), http.ErrServerClosed, "shut down by the cleanup")
}

func Test_Dial_ClosedListener(t *testing.T) {
	t.Parallel()
	ln := fasthttputil.NewInmemoryListener()
	require.NoError(t, ln.Close())
	out := failure(t, func(tb *fakeTB) { apptest.Dial(tb, ln) })
	require.Contains(t, out, fasthttputil.ErrInmemoryListenerClosed.Error())
}

func Test_FieldLines(t *testing.T) {
	t.Parallel()
	require.Equal(t, "X-0: v\r\nX-1: v\r\n", apptest.FieldLines("X-", "v", 2))
	require.Empty(t, apptest.FieldLines("X-", "v", 0))
}

// Not parallel: testing.AllocsPerRun panics when it is called during a parallel test.
func Test_FewestAllocs(t *testing.T) {
	var sink []byte
	calls := 0
	require.Zero(t, apptest.FewestAllocs(3, 10, func() { calls++ }))
	require.Equal(t, 11, calls, "no sample after a zero")
	require.InDelta(t, 1, apptest.FewestAllocs(3, 10, func() { sink = make([]byte, 64) }), 0)
	require.Len(t, sink, 64)

	// AllocsPerRun calls fn runs+1 times per sample, so only the first two samples allocate.
	calls = 0
	require.Zero(t, apptest.FewestAllocs(3, 10, func() {
		calls++
		if calls <= 22 {
			sink = make([]byte, 64)
		}
	}))
	require.Equal(t, 33, calls, "sampled until the zero")
}
