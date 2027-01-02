package storagetest

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3/internal/clocktest"
)

func Test_Memory_StoresCopies(t *testing.T) {
	t.Parallel()
	var m Memory
	val := []byte("value")
	require.NoError(t, m.Set("k", val, time.Minute))
	val[0] = 'X'

	got, err := m.Get("k")
	require.NoError(t, err)
	require.Equal(t, []byte("value"), got)
	got[0] = 'Y'
	require.Equal(t, []byte("value"), m.Data["k"])

	missing, err := m.Get("missing")
	require.NoError(t, err)
	require.Nil(t, missing)
	require.True(t, m.Holds("k"))
	require.False(t, m.Holds("missing"))

	require.NoError(t, m.Set("empty", []byte{}, 0))
	empty, err := m.Get("empty")
	require.NoError(t, err)
	require.NotNil(t, empty, "a stored empty value is not a miss")
	require.Empty(t, empty)
}

func Test_Memory_DeleteResetAndKeys(t *testing.T) {
	t.Parallel()
	m := New()
	for _, key := range []string{"b", "c", "a"} {
		require.NoError(t, m.Set(key, []byte(key), 0))
	}
	require.Equal(t, []string{"a", "b", "c"}, m.Keys())

	require.NoError(t, m.Delete("b"))
	require.Equal(t, []string{"a", "c"}, m.Keys())

	errBoom := errors.New("boom")
	m.SetErr(OpGet, "a", errBoom)
	require.NoError(t, m.Reset())
	require.Empty(t, m.Keys())
	_, err := m.Get("a")
	require.ErrorIs(t, err, errBoom, "Reset keeps the configured errors, as a real storage does")

	m.ClearErrs()
	_, err = m.Get("a")
	require.NoError(t, err)
	require.NoError(t, m.Close())
}

func Test_Memory_ErrorTable(t *testing.T) {
	t.Parallel()
	errBoom := errors.New("boom")
	errAny := errors.New("any")

	get := func(m *Memory) error { _, err := m.Get("k"); return err }
	set := func(m *Memory) error { return m.Set("k", []byte("new"), 0) }
	del := func(m *Memory) error { return m.Delete("k") }
	reset := func(m *Memory) error { return m.Reset() }
	for _, tc := range []struct {
		call func(*Memory) error
		name string
		op   string
		key  string
	}{
		{name: "get by key", op: OpGet, key: "k", call: get},
		{name: "set by key", op: OpSet, key: "k", call: set},
		{name: "delete by key", op: OpDelete, key: "k", call: del},
		{name: "reset", op: OpReset, call: reset},
		{name: "get on any key", op: OpGet, key: "*", call: get},
		{name: "set on any key", op: OpSet, key: "*", call: set},
		{name: "delete on any key", op: OpDelete, key: "*", call: del},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := New()
			require.NoError(t, m.Set("k", []byte("old"), 0))
			m.SetErr(tc.op, tc.key, errBoom)
			require.ErrorIs(t, tc.call(m), errBoom)
			require.Equal(t, []byte("old"), m.Data["k"], "a failed operation must not change the data")
		})
	}

	t.Run("the exact key wins over the wildcard", func(t *testing.T) {
		t.Parallel()
		m := New().SetErr(OpGet, "*", errAny).SetErr(OpGet, "k", errBoom)
		_, err := m.Get("k")
		require.ErrorIs(t, err, errBoom)
		_, err = m.Get("other")
		require.ErrorIs(t, err, errAny)
	})

	t.Run("a nil error clears the entry", func(t *testing.T) {
		t.Parallel()
		m := New().SetErr(OpSet, "k", errBoom)
		require.ErrorIs(t, m.Set("k", nil, 0), errBoom)
		m.SetErr(OpSet, "k", nil)
		require.NoError(t, m.Set("k", nil, 0))
	})

	t.Run("an unknown operation panics", func(t *testing.T) {
		t.Parallel()
		want := `storagetest: unknown operation "delete"`
		require.PanicsWithValue(t, want, func() { New().SetErr("delete", "k", errBoom) })
	})

	t.Run("the zero value takes an error", func(t *testing.T) {
		t.Parallel()
		var m Memory
		m.SetErr(OpDelete, "*", errBoom)
		require.ErrorIs(t, m.Delete("anything"), errBoom)
	})
}

func Test_Memory_RecordsCalls(t *testing.T) {
	t.Parallel()
	errBoom := errors.New("boom")
	m := New().SetErr(OpSet, "bad", errBoom)

	require.NoError(t, m.Set("a", []byte("1"), time.Hour))
	require.ErrorIs(t, m.Set("bad", []byte("2"), time.Minute), errBoom)
	_, err := m.Get("a")
	require.NoError(t, err)
	require.NoError(t, m.Delete("a"))

	require.Equal(t, []Call{
		{Op: OpSet, Key: "a", Value: []byte("1"), TTL: time.Hour},
		{Op: OpSet, Key: "bad", Value: []byte("2"), TTL: time.Minute},
	}, m.Calls(OpSet), "failed calls are recorded too")
	require.Equal(t, []string{"a", "bad"}, m.CallKeys(OpSet))
	require.Len(t, m.Calls(OpGet), 1)
	require.Len(t, m.Calls(OpDelete), 1)
	require.Empty(t, m.Calls(OpReset))

	m.ClearCalls()
	require.Empty(t, m.Calls(OpSet))
	require.False(t, m.Holds("a"), "ClearCalls keeps the data, and a was deleted")
}

func Test_Memory_HonorContext(t *testing.T) {
	t.Parallel()
	canceledContext := func(t *testing.T) context.Context {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		return ctx
	}

	for _, tc := range []struct {
		context func(t *testing.T) context.Context
		want    error
		name    string
	}{
		{name: "canceled", context: canceledContext, want: context.Canceled},
		{
			name: "expired",
			context: func(t *testing.T) context.Context {
				t.Helper()
				ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Hour))
				t.Cleanup(cancel)
				return ctx
			},
			want: context.DeadlineExceeded,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := tc.context(t)
			m := &Memory{HonorContext: true}
			_, err := m.GetWithContext(ctx, "k")
			require.ErrorIs(t, err, tc.want)
			require.ErrorIs(t, m.SetWithContext(ctx, "k", []byte("v"), 0), tc.want)
			require.ErrorIs(t, m.DeleteWithContext(ctx, "k"), tc.want)
			require.ErrorIs(t, m.ResetWithContext(ctx), tc.want)
			require.False(t, m.Holds("k"))
			require.Len(t, m.Calls(OpSet), 1, "a refused call is recorded too")
		})
	}

	t.Run("off by default", func(t *testing.T) {
		t.Parallel()
		m := New()
		require.NoError(t, m.SetWithContext(canceledContext(t), "k", []byte("v"), 0))
		require.True(t, m.Holds("k"))
	})
}

func Test_Memory_RecordsContext(t *testing.T) {
	t.Parallel()
	m := New()
	marked, canceled := Marked("label"), MarkedCanceled("gone")
	plain := context.Background()

	require.NoError(t, m.SetWithContext(canceled, "a", []byte("1"), 0))
	_, err := m.GetWithContext(marked, "a")
	require.NoError(t, err)
	_, err = m.GetWithContext(plain, "b")
	require.NoError(t, err)
	require.NoError(t, m.DeleteWithContext(plain, "a"))

	require.Equal(t, []Call{{Op: OpSet, Key: "a", Value: []byte("1"), Marker: "gone", Canceled: true}}, m.Calls(OpSet))
	require.Equal(t, []Call{{Op: OpGet, Key: "a", Marker: "label"}, {Op: OpGet, Key: "b"}}, m.Calls(OpGet))
	require.Equal(t, []Call{{Op: OpDelete, Key: "a"}}, m.Calls(OpDelete))

	require.NoError(t, m.Set("c", []byte("3"), 0))
	require.Equal(t, Call{Op: OpSet, Key: "c", Value: []byte("3")}, m.Calls(OpSet)[1], "a call without a context is a background one")
}

func Test_Failing(t *testing.T) {
	t.Parallel()
	errBoom, errClose := errors.New("boom"), errors.New("close")

	for _, tc := range []struct {
		err  error
		name string
	}{
		{name: "error", err: errBoom},
		{name: "nil error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &Failing{Err: tc.err, CloseErr: errClose}
			ctx := context.Background()

			got, err := f.GetWithContext(ctx, "k")
			require.Nil(t, got)
			require.ErrorIs(t, err, tc.err)
			got, err = f.Get("k")
			require.Nil(t, got)
			require.ErrorIs(t, err, tc.err)
			for i, err := range []error{
				f.SetWithContext(ctx, "k", nil, 0), f.Set("k", nil, 0), f.DeleteWithContext(ctx, "k"), f.Delete("k"),
				f.ResetWithContext(ctx), f.Reset(),
			} {
				if tc.err == nil {
					require.NoError(t, err, "operation %d", i)
				} else {
					require.ErrorIs(t, err, tc.err, "operation %d", i)
				}
			}

			require.False(t, f.Closed())
			require.ErrorIs(t, f.Close(), errClose)
			require.True(t, f.Closed())
		})
	}
}

func Test_Counters_Increment(t *testing.T) {
	t.Parallel()
	type step struct {
		advance time.Duration
		exp     time.Duration // the increment's exp, a minute when 0
		delta   int64
		count   int64
		ttl     time.Duration
	}
	for _, tc := range []struct {
		seed  []byte // a value Set under the key before the steps
		name  string
		steps []step
		held  bool // whether the key holds a value after the steps
	}{
		{name: "starts at delta, keeps its expiry", held: true, steps: []step{
			{delta: 1, count: 1, ttl: time.Minute}, {advance: 20 * time.Second, delta: 2, count: 3, ttl: 40 * time.Second},
		}},
		{name: "an expired counter starts over", held: true, steps: []step{
			{delta: 1, count: 1, ttl: time.Minute}, {advance: time.Minute, delta: 1, count: 1, ttl: time.Minute},
		}},
		{name: "a negative delta credits a live counter", held: true, steps: []step{
			{delta: 2, count: 2, ttl: time.Minute}, {advance: time.Second, delta: -1, count: 1, ttl: 59 * time.Second},
		}},
		{name: "a credit applies to a counter with exp left", held: true, steps: []step{
			{delta: 1, count: 1, ttl: time.Minute}, {advance: time.Second, exp: 59 * time.Second, delta: -1, ttl: 59 * time.Second},
		}},
		{name: "a credit skips a counter with more than exp left", held: true, steps: []step{
			{delta: 1, count: 1, ttl: time.Minute}, {advance: time.Second, exp: 30 * time.Second, delta: -1, count: 1, ttl: 59 * time.Second},
		}},
		{name: "a credit never takes the count below 0", held: true, steps: []step{
			{delta: 1, count: 1, ttl: time.Minute}, {delta: -2, count: 1, ttl: time.Minute},
		}},
		{name: "a delta below 1 starts no counter", steps: []step{{delta: -1}, {delta: 0}}},
		{name: "a negative delta after expiry stores nothing", steps: []step{
			{delta: 1, count: 1, ttl: time.Minute}, {advance: 2 * time.Minute, delta: -1},
		}},
		{name: "a positive delta replaces a value that is no counter", seed: []byte("x"), held: true, steps: []step{
			{delta: 1, count: 1, ttl: time.Minute},
		}},
		{name: "a negative delta keeps a value that is no counter", seed: []byte("x"), held: true, steps: []step{{delta: -1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clock := clocktest.NewClock(time.Unix(1_700_000_000, 0))
			c := NewCounters(clock.Now)
			if tc.seed != nil {
				require.NoError(t, c.Set("k", tc.seed, 0))
			}
			for i, s := range tc.steps {
				clock.Add(s.advance)
				exp := s.exp
				if exp == 0 {
					exp = time.Minute
				}
				count, ttl, err := c.IncrementWithContext(context.Background(), "k", s.delta, exp)
				require.NoError(t, err, "step %d", i)
				require.Equal(t, s.count, count, "step %d count", i)
				require.Equal(t, s.ttl, ttl, "step %d ttl", i)
			}
			require.Equal(t, tc.held, c.Holds("k"))
		})
	}
}

func Test_Counters_ExpirationMustBePositive(t *testing.T) {
	t.Parallel()
	c := NewCounters(nil)
	for _, delta := range []int64{1, -1} {
		for _, exp := range []time.Duration{0, -time.Second} {
			_, _, err := c.IncrementWithContext(context.Background(), "k", delta, exp)
			require.ErrorIs(t, err, ErrExpiration)
		}
	}
	require.False(t, c.Holds("k"))
}

func Test_Counters_SetReplacesCounter(t *testing.T) {
	t.Parallel()
	c := NewCounters(nil)
	ctx := context.Background()
	_, _, err := c.IncrementWithContext(ctx, "k", 1, time.Minute)
	require.NoError(t, err)
	require.NoError(t, c.Set("k", []byte("5"), 0))
	count, ttl, err := c.IncrementWithContext(ctx, "k", 1, time.Second)
	require.NoError(t, err)
	require.Equal(t, int64(1), count, "a value Set stored is no counter")
	require.Equal(t, time.Second, ttl)
}

// Hooked serves a call before it calls Served, whose error the call then returns.
func Test_Hooked(t *testing.T) {
	t.Parallel()
	h := &Hooked{Memory: New()}
	ctx := Marked("call")
	require.NoError(t, h.SetWithContext(ctx, "a", []byte("1"), 0), "a nil Served does nothing")

	late := errors.New("late")
	var served []context.Context
	h.Served = func(ctx context.Context) error {
		served = append(served, ctx)
		return late
	}
	val, err := h.GetWithContext(ctx, "a")
	require.ErrorIs(t, err, late)
	require.Equal(t, []byte("1"), val)
	require.ErrorIs(t, h.SetWithContext(ctx, "b", []byte("2"), 0), late)
	require.ErrorIs(t, h.DeleteWithContext(ctx, "a"), late)
	require.Equal(t, []string{"b"}, h.Keys())
	require.Equal(t, []context.Context{ctx, ctx, ctx}, served)

	h.SetErr(OpDelete, "*", errors.New("boom"))
	require.ErrorContains(t, h.DeleteWithContext(ctx, "b"), "boom")
	require.Len(t, served, 3, "a call that failed was not served")
}

func Test_Namespaced(t *testing.T) {
	t.Parallel()
	type tenant struct{}
	n := &Namespaced{Memory: New(), NamespaceKey: tenant{}}
	ctx := context.WithValue(context.Background(), tenant{}, "a")
	require.NoError(t, n.SetWithContext(ctx, "k", []byte("1"), 0))
	require.NoError(t, n.SetWithContext(context.Background(), "k", []byte("2"), 0))
	require.Equal(t, []string{"a|k", "|k"}, n.Keys())
	val, err := n.GetWithContext(ctx, "k")
	require.NoError(t, err)
	require.Equal(t, []byte("1"), val)
	require.NoError(t, n.DeleteWithContext(ctx, "k"))
	require.Equal(t, []string{"|k"}, n.Keys())
}

func Test_Counters_ErrorsAndCalls(t *testing.T) {
	t.Parallel()
	errBoom := errors.New("boom")
	c := NewCounters(nil)
	c.SetErr(OpIncrement, "k", errBoom)
	_, _, err := c.IncrementWithContext(Marked("req"), "k", 1, time.Second)
	require.ErrorIs(t, err, errBoom)
	require.False(t, c.Holds("k"), "a failed increment stores nothing")

	c.ClearErrs()
	count, ttl, err := c.IncrementWithContext(context.Background(), "k", 1, time.Second)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	require.Positive(t, ttl)
	require.Equal(t, []Call{
		{Op: OpIncrement, Key: "k", Value: []byte("1"), TTL: time.Second, Marker: "req"},
		{Op: OpIncrement, Key: "k", Value: []byte("1"), TTL: time.Second},
	}, c.Calls(OpIncrement))
}

// Concurrent increments never lose one another: every caller sees a distinct count.
func Test_Counters_ConcurrentIncrements(t *testing.T) {
	t.Parallel()
	const workers, perWorker = 32, 50
	c := NewCounters(nil)
	seen := make([]bool, workers*perWorker+1)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range perWorker {
				count, _, err := c.IncrementWithContext(context.Background(), "k", 1, time.Minute)
				if !assertCount(t, err, count, len(seen)) {
					return
				}
				mu.Lock()
				assert.False(t, seen[count], "count %d returned twice", count)
				seen[count] = true
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	require.Equal(t, []byte("1600"), c.Data["k"])
}

// assertCount reports whether an increment succeeded with a count in [1, limit).
func assertCount(t *testing.T, err error, count int64, limit int) bool {
	t.Helper()
	return assert.NoError(t, err) && assert.Positive(t, count) && assert.Less(t, count, int64(limit))
}
