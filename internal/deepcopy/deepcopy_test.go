package deepcopy

import (
	"testing"
	"time"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/stretchr/testify/require"
)

func Test_ValueClonesTypedContainers(t *testing.T) {
	t.Parallel()
	require.Equal(t, 42, Value(42))

	var nilMap map[string]int
	require.Nil(t, Value(nilMap))
	var nilSlice []int
	require.Nil(t, Value(nilSlice))

	nested := map[string]any{"inner": map[string]any{"k": "v"}}
	src := map[string]map[string]any{"outer": nested}
	cloned, ok := Value(src).(map[string]map[string]any)
	require.True(t, ok)
	nested["inner"].(map[string]any)["k"] = "mutated"                     //nolint:errcheck,forcetypeassert // built just above
	require.Equal(t, "v", cloned["outer"]["inner"].(map[string]any)["k"]) //nolint:errcheck,forcetypeassert // built just above

	rows := [][]int{{1, 2}}
	clonedRows, ok := Value(rows).([][]int)
	require.True(t, ok)
	rows[0][0] = 99
	require.Equal(t, 1, clonedRows[0][0])
}

func Test_MapKeepsNilAndEmpty(t *testing.T) {
	t.Parallel()
	require.Nil(t, Map(nil))
	empty := Map(map[string]any{})
	require.NotNil(t, empty)
	require.Empty(t, empty)

	copied := Map(map[string]any{"properties": map[string]any{}})
	require.Equal(t, map[string]any{}, copied["properties"])
}

func Test_SecurityKeepsNilEmptyAndScopes(t *testing.T) {
	t.Parallel()
	require.Nil(t, Security(nil))
	empty := Security([]map[string][]string{})
	require.NotNil(t, empty)
	require.Empty(t, empty)

	src := []map[string][]string{{"oauth": {"read"}, "key": nil}}
	copied := Security(src)
	src[0]["oauth"][0] = "changed"
	require.Equal(t, []string{"read"}, copied[0]["oauth"])
	require.NotNil(t, copied[0]["key"])
	require.Empty(t, copied[0]["key"])
}

func Test_ValueStopsAtMaxDepth(t *testing.T) {
	t.Parallel()
	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	require.NotPanics(t, func() { _ = Value(cyclic) })

	cyclicList := []any{nil}
	cyclicList[0] = cyclicList
	require.NotPanics(t, func() { _ = Value(cyclicList) })

	type metadata map[string]any
	named := metadata{}
	named["self"] = named
	require.NotPanics(t, func() { _ = Value(named) }, "a named map type")

	type list []any
	namedList := list{nil}
	namedList[0] = namedList
	require.NotPanics(t, func() { _ = Value(namedList) }, "a named slice type")
}

func Test_ValueClonesStructsPointersAndArrays(t *testing.T) {
	t.Parallel()
	type inner struct{ Tags []string }
	type model struct {
		Meta   map[string]any
		Ptr    *inner
		Arr    [2]map[string]int
		hidden map[string]int
	}
	src := model{
		Meta:   map[string]any{"k": []any{"v"}},
		Ptr:    &inner{Tags: []string{"a"}},
		Arr:    [2]map[string]int{{"x": 1}, nil},
		hidden: map[string]int{"h": 1},
	}

	got, ok := Value(src).(model)
	require.True(t, ok)

	src.Meta["k"].([]any)[0] = "changed" //nolint:errcheck,forcetypeassert // built just above
	src.Ptr.Tags[0] = "changed"
	src.Arr[0]["x"] = 99
	require.Equal(t, []any{"v"}, got.Meta["k"])
	require.Equal(t, []string{"a"}, got.Ptr.Tags)
	require.Equal(t, 1, got.Arr[0]["x"])
	require.Nil(t, got.Arr[1])
	require.Equal(t, map[string]int{"h": 1}, got.hidden, "unexported fields are copied as they are")

	var nilPtr *inner
	require.Nil(t, Value(nilPtr))

	cyclic := &struct{ Self any }{}
	cyclic.Self = cyclic
	require.NotPanics(t, func() { _ = Value(cyclic) })
}

// runsQuickly fails the test if f does not finish: a copy of a cyclic value must not blow up.
func runsQuickly(t *testing.T, f func()) {
	t.Helper()
	apptest.Bounded(t, 5*time.Second, "copy of a cyclic value", f)
}

func Test_ValueCopiesFanOutCyclesOnce(t *testing.T) {
	t.Parallel()
	type node struct{ A, B *node }
	n := &node{}
	n.A, n.B = n, n
	runsQuickly(t, func() {
		got, ok := Value(n).(*node)
		require.True(t, ok)
		require.NotSame(t, n, got)
		require.Same(t, got, got.A, "the copy points back to the copy, not the source")
		require.Same(t, got, got.B)
	})

	list := []any{nil, nil}
	list[0], list[1] = list, list
	runsQuickly(t, func() {
		got, ok := Value(list).([]any)
		require.True(t, ok)
		require.Len(t, got, 2)
	})

	m := map[string]any{}
	m["a"], m["b"] = m, m
	runsQuickly(t, func() {
		got := Map(m)
		require.Len(t, got, 2)
		_, isMap := got["a"].(map[string]any)
		require.True(t, isMap)
	})
}

func Test_ValueCopiesDiamondsInLinearTime(t *testing.T) {
	t.Parallel()
	// Each level holds the same child twice: copied once per path, this is 2^40 copies.
	var level any = map[string]any{"leaf": "x"}
	for range 40 {
		level = map[string]any{"l": level, "r": level}
	}
	runsQuickly(t, func() {
		got, ok := Value(level).(map[string]any)
		require.True(t, ok)
		require.Contains(t, got, "l")
	})

	var slices any = []any{"x"}
	for range 40 {
		slices = []any{slices, slices}
	}
	runsQuickly(t, func() {
		got, ok := Value(slices).([]any)
		require.True(t, ok)
		require.Len(t, got, 2)
	})
}

func Test_ValueCopiesDeepChainsInsteadOfSharingThem(t *testing.T) {
	t.Parallel()
	root := map[string]any{}
	node := root
	for range 150 {
		next := map[string]any{}
		node["next"] = next
		node = next
	}
	node["end"] = "x"

	got := Map(root)
	tail := got
	for range 150 {
		tail = tail["next"].(map[string]any) //nolint:errcheck,forcetypeassert // built just above
	}
	node["end"] = "changed"
	require.Equal(t, "x", tail["end"], "the copy is independent at any depth the chain reaches")
}

func Test_ValueKeepsSharingOnceMemoizing(t *testing.T) {
	t.Parallel()
	// Past memoAfter containers a shared child is copied once, so the copy shares it too.
	shared := map[string]any{"k": "v"}
	list := make([]any, 0, memoAfter+10)
	for range memoAfter + 10 {
		list = append(list, map[string]any{"s": shared})
	}
	got, ok := Value(list).([]any)
	require.True(t, ok)
	first := got[0].(map[string]any)["s"].(map[string]any)         //nolint:errcheck,forcetypeassert // built just above
	last := got[len(got)-1].(map[string]any)["s"].(map[string]any) //nolint:errcheck,forcetypeassert // built just above
	shared["k"] = "changed"
	require.Equal(t, "v", first["k"])
	require.Equal(t, "v", last["k"])
}

func Test_ValueFindsACycleToAnAncestorEnteredBeforeMemoizing(t *testing.T) {
	t.Parallel()
	// The long chain is copied first, so memoizing starts while the root is still under way.
	var chain any = map[string]any{}
	for range memoAfter * 2 {
		chain = map[string]any{"next": chain}
	}
	root := make([]any, 2)
	root[0] = chain
	root[1] = root

	copied, ok := Value(root).([]any)
	require.True(t, ok)
	back, ok := copied[1].([]any)
	require.True(t, ok)
	require.Same(t, &copied[0], &back[0], "the cycle points back to the copy, not to a second copy of the root")
}

func Test_ValueCopiesStringSlicesAndKeepsNils(t *testing.T) {
	t.Parallel()
	src := []string{"a"}
	copied, ok := Value(src).([]string)
	require.True(t, ok)
	copied[0] = "b"
	require.Equal(t, "a", src[0], "a []string is copied, not shared")

	require.Nil(t, Value(nil))

	type names []string
	empty, ok := Value(names{}).(names)
	require.True(t, ok)
	require.NotNil(t, empty, "an empty slice stays empty, not nil")
	require.Empty(t, empty)

	withNil := []any{nil, 1}
	require.Equal(t, withNil, Value(withNil), "a nil interface element is kept")
}
