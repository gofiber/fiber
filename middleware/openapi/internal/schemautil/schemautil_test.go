package schemautil

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_DefaultType(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		schema map[string]any
		want   string
		ok     bool
	}{
		{"empty", map[string]any{}, "string", true},
		{"format only", map[string]any{"format": "uuid"}, "string", true},
		{"has type", map[string]any{"type": "integer"}, "", false},
		{"ref", map[string]any{"$ref": "#/components/schemas/X"}, "", false},
		{"oneOf", map[string]any{"oneOf": []any{}}, "", false},
		{"allOf", map[string]any{"allOf": []any{}}, "", false},
		{"const", map[string]any{"const": 1}, "", false},
		{"string enum", map[string]any{"enum": []string{"a", "b"}}, "string", true},
		{"int enum", map[string]any{"enum": []int{1, 2}}, "integer", true},
		{"any enum of numbers", map[string]any{"enum": []any{1.5, 2.0}}, "number", true},
		{"bool enum", map[string]any{"enum": []any{true}}, "boolean", true},
		{"mixed enum", map[string]any{"enum": []any{1, "a"}}, "", false},
		{"integers and numbers", map[string]any{"enum": []any{1, 2.5}}, "number", true},
		{"json numbers", map[string]any{"enum": []json.Number{"1", "2"}}, "number", true},
		{"nullable enum", map[string]any{"enum": []any{nil, "a"}}, "", false},
		{"only null", map[string]any{"enum": []any{nil}}, "", false},
		{"empty enum", map[string]any{"enum": []any{}}, "", false},
		{"object enum", map[string]any{"enum": []any{map[string]any{}}}, "", false},
		{"enum not a list", map[string]any{"enum": "x"}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := DefaultType(tc.schema, "string")
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.want, got)
		})
	}
}

type namedMap map[string]any

type otherMap map[string]string

func Test_AsMap(t *testing.T) {
	t.Parallel()
	plain := map[string]any{"a": 1}
	got, ok := AsMap(plain)
	require.True(t, ok)
	require.Equal(t, plain, got)

	got, ok = AsMap(namedMap{"type": "object"})
	require.True(t, ok)
	require.Equal(t, map[string]any{"type": "object"}, got)

	got, ok = AsMap(namedMap(nil))
	require.True(t, ok)
	require.Empty(t, got)

	for _, v := range []any{nil, "x", 1, otherMap{"a": "b"}, map[int]any{1: 1}, []string{}, struct{}{}} {
		_, ok = AsMap(v)
		require.False(t, ok, "%T", v)
	}
}

func Test_ResponseDescription(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"200":     "OK",
		"404":     "Not Found",
		"299":     "Response",
		"default": "Default response",
		"4XX":     "Response",
		"":        "Response",
	}
	for code, want := range cases {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, want, ResponseDescription(code))
		})
	}
}

// switchValue marshals an integer as "on" or "off", so its Go kind does not tell its JSON type.
type switchValue int

func (s switchValue) MarshalJSON() ([]byte, error) {
	if s != 0 {
		return []byte(`"on"`), nil
	}
	return []byte(`"off"`), nil
}

// level marshals itself as text.
type level int

func (level) MarshalText() ([]byte, error) { return []byte("high"), nil }

func Test_DefaultType_SelfMarshalingEnum(t *testing.T) {
	t.Parallel()
	for name, enum := range map[string]any{
		"json marshaler":              []switchValue{0, 1},
		"json marshaler in any slice": []any{switchValue(1)},
		"text marshaler":              []level{1},
		"after a plain value":         []any{2, switchValue(1)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, ok := DefaultType(map[string]any{"enum": enum}, "string")
			require.False(t, ok)
			require.Empty(t, got)
		})
	}
	got, ok := DefaultType(map[string]any{"enum": []int{1, 2}}, "string")
	require.True(t, ok, "a plain integer enum keeps its type")
	require.Equal(t, "integer", got)
}

// sizes is a list of ints that marshals itself as strings.
type sizes []int

func (sizes) MarshalJSON() ([]byte, error) { return []byte(`["small","large"]`), nil }

func Test_DefaultType_ListThatMarshalsItself(t *testing.T) {
	t.Parallel()
	_, ok := DefaultType(map[string]any{"enum": sizes{1, 2}}, "string")
	require.False(t, ok, "its JSON type is not its elements' kind")
	typ, ok := DefaultType(map[string]any{"enum": []int{1, 2}}, "string")
	require.True(t, ok)
	require.Equal(t, "integer", typ)
}
