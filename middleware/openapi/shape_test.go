package openapi

import (
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/require"
)

// shapeUser is a type without untyped data.
type shapeUser struct {
	Name string `json:"name"`
	ID   int    `json:"id"`
}

type shapeAccount struct {
	Plan string `json:"plan"`
}

// shapeEnvelope holds data its type does not describe.
type shapeEnvelope struct {
	Data any `json:"data"`
	Meta any `json:"meta,omitempty"`
	OK   bool
}

type shapePage struct {
	Items any `json:"items"`
}

type shapeWrapped struct {
	shapePage // unexported and embedded: encoding/json still writes its exported fields
	*shapeAccount
	private  any //nolint:unused // read by no encoder, so by no shape either
	Internal any `json:"-"`
	Hidden   any `json:"hidden" openapi:"-"`
}

type shapeNode struct {
	Value any         `json:"value"`
	Next  []shapeNode `json:"next"`
}

// shapeMoney marshals itself, whatever its fields are.
type shapeMoney struct{ Raw any }

func (shapeMoney) MarshalJSON() ([]byte, error) { return []byte(`"1.00"`), nil }

// shapeOf observes values in turn, as the responses of one route.
func shapeOf(values ...any) *valueShape {
	var shape *valueShape
	for _, value := range values {
		shape = observe(shape, value, tagJSON)
	}
	return shape
}

// sketch writes a shape on one line: Go types by name, objects as {key, optional?}, lists as [element].
func sketch(shape *valueShape) string {
	if shape == nil {
		return "?"
	}
	if shape.unknown {
		return "any"
	}
	var forms []string
	for i := range shape.forms {
		form := &shape.forms[i]
		switch form.kind {
		case formList:
			forms = append(forms, "["+sketch(form.elem)+"]")
		case formPlainObject:
			forms = append(forms, "object")
		case formObject:
			var keys []string
			for _, key := range slices.Sorted(maps.Keys(form.keys)) {
				mark := ""
				if form.keys[key].optional {
					mark = "?"
				}
				keys = append(keys, key+mark+": "+sketch(form.keys[key].shape))
			}
			forms = append(forms, "{"+strings.Join(keys, ", ")+"}")
		case formStruct:
			var fields []string
			for _, field := range form.fields {
				fields = append(fields, form.typ.Field(field.index).Name+": "+sketch(field.shape))
			}
			forms = append(forms, form.typ.Name()+"("+strings.Join(fields, ", ")+")")
		default:
			forms = append(forms, strings.ReplaceAll(form.typ.String(), "openapi.", ""))
		}
	}
	if shape.null {
		forms = append(forms, "null")
	}
	return strings.Join(forms, " | ")
}

func Test_observe(t *testing.T) {
	t.Parallel()
	var nilUser *shapeUser
	var nilEnvelope *shapeEnvelope
	var nilMap fiber.Map
	for _, tc := range []struct {
		name   string
		want   string
		values []any
	}{
		{name: "a struct, by value or pointer", values: []any{shapeUser{}, &shapeUser{}}, want: "shapeUser"},
		{name: "a list of structs", values: []any{[]shapeUser{}}, want: "[]shapeUser"},
		{name: "two types, in the order seen", values: []any{shapeUser{}, shapeAccount{}, shapeUser{}}, want: "shapeUser | shapeAccount"},
		{name: "a scalar", values: []any{"a", 1}, want: "string | int"},
		{name: "a map with a typed element", values: []any{map[string]shapeUser{"a@b.c": {}}}, want: "map[string]shapeUser"},
		{name: "nil", values: []any{nil}, want: "null"},
		{name: "a nil pointer keeps its type", values: []any{nilUser}, want: "shapeUser | null"},
		{name: "a nil pointer to untyped data", values: []any{nilEnvelope}, want: "null"},
		{name: "a nil map", values: []any{nilMap}, want: "null"},
		{name: "nil, then a value", values: []any{nil, shapeUser{}}, want: "shapeUser | null"},
		{name: "a map's keys", values: []any{fiber.Map{"data": shapeUser{}, "n": 1}}, want: "{data: shapeUser, n: int}"},
		{name: "an empty map", values: []any{fiber.Map{}}, want: "{}"},
		{name: "map types share one object", values: []any{fiber.Map{"a": 1}, map[string]any{"a": 1}}, want: "{a: int}"},
		{name: "a key that is left out later is optional", values: []any{fiber.Map{"a": 1, "b": 1}, fiber.Map{"a": 1}, fiber.Map{"a": 1, "c": 1}}, want: "{a: int, b?: int, c?: int}"},
		{name: "every key after an empty map is optional", values: []any{fiber.Map{}, fiber.Map{"a": 1}}, want: "{a?: int}"},
		{name: "a key that was nil", values: []any{fiber.Map{"a": nil}, fiber.Map{"a": shapeUser{}}}, want: "{a: shapeUser | null}"},
		{name: "a map in a map", values: []any{fiber.Map{"a": fiber.Map{"b": true}}}, want: "{a: {b: bool}}"},
		{name: "a map of untyped maps", values: []any{map[string]fiber.Map{"a": {"b": true}}}, want: "{a: {b: bool}}"},
		{name: "an untyped list", values: []any{[]any{1, "a", nil, 2}}, want: "[int | string | null]"},
		{name: "an empty untyped list, then one with an element", values: []any{[]any{}, []any{1}}, want: "[int]"},
		{name: "an empty untyped list", values: []any{[]any{}, []any(nil)}, want: "[?]"},
		{name: "a list of maps", values: []any{[]fiber.Map{{"a": 1}, {"b": 1}}}, want: "[{a?: int, b?: int}]"},
		{name: "a struct's untyped fields", values: []any{shapeEnvelope{Data: shapeUser{}}, &shapeEnvelope{Data: []shapeUser{}}}, want: "shapeEnvelope(Data: shapeUser | []shapeUser, Meta: null)"},
		{name: "only the fields an encoder writes", values: []any{shapeWrapped{shapePage: shapePage{Items: 1}, Internal: 1, Hidden: 1}}, want: "shapeWrapped(shapePage: shapePage(Items: int))"},
		{name: "a type that contains itself", values: []any{shapeNode{Value: 1, Next: []shapeNode{{Value: "a"}}}}, want: "shapeNode(Value: int, Next: [shapeNode(Value: string, Next: [?])])"},
		{name: "types that write themselves", values: []any{shapeMoney{Raw: 1}, time.Time{}, big.NewInt(1)}, want: "shapeMoney | time.Time | big.Int"},
		{name: "an error", values: []any{fiber.Map{"error": errors.New("x")}}, want: "{error: errors.errorString}"},
		{name: "a map with another key type", values: []any{map[int]any{1: 1}}, want: "map[int]interface {}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			shape := shapeOf(tc.values...)
			require.Equal(t, tc.want, sketch(shape))
			for _, value := range tc.values[len(tc.values)-1:] {
				require.Same(t, shape, observe(shape, value, tagJSON), "a value that shows nothing new keeps the shape")
			}
		})
	}
}

// Test_observe_FieldsOfTheFormat pins which untyped fields are read: only those the encoder of the format reads, as
// another goroutine may be writing a field that no encoder touches.
func Test_observe_FieldsOfTheFormat(t *testing.T) {
	t.Parallel()
	type mixed struct {
		JSON any `json:"j" cbor:"-" msgpack:"-"`
		CBOR any `json:"-" cbor:"c" msgpack:"-"`
		Pack any `json:"-" msgpack:"m"`
		All  any
	}
	value := mixed{JSON: 1, CBOR: 1, Pack: 1, All: 1}
	for _, tc := range []struct{ name, tag, want string }{
		{name: "JSON", tag: tagJSON, want: "mixed(JSON: int, All: int)"},
		{name: "CBOR", tag: tagCBOR, want: "mixed(CBOR: int, All: int)"},
		{name: "MsgPack", tag: tagMsgPack, want: "mixed(Pack: int, All: int)"},
		{name: "an unknown format: the fields every format writes", want: "mixed(All: int)"},
		{name: "XML, which cannot hold a map", tag: tagXML, want: "mixed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, sketch(observe(nil, value, tc.tag)))
		})
	}
}

func Test_observe_Bounds(t *testing.T) {
	t.Parallel()
	numbered := func(n int) fiber.Map {
		m := fiber.Map{}
		for i := range n {
			m["k"+strconv.Itoa(i)] = i
		}
		return m
	}
	nested := func(depth int) any {
		var v any = 1
		for range depth {
			v = []any{v}
		}
		return v
	}
	wide := fiber.Map{} // 64 keys of 64 keys each
	for key := range numbered(maxShapeKeys) {
		wide[key] = numbered(maxShapeKeys)
	}
	type (
		a struct{ A int }
		b struct{ A int }
	)
	manyTypes := []any{a{}, b{}, 1, "a", true, 1.5, int8(1), uint(1), int16(1)}
	for _, tc := range []struct {
		name   string
		want   string
		values []any
	}{
		{name: "more keys than an object keeps", values: []any{numbered(maxShapeKeys + 1)}, want: "object"},
		{name: "keys added until there are more", values: []any{numbered(maxShapeKeys), fiber.Map{"other": 1}}, want: "object"},
		{name: "more types than a position keeps", values: manyTypes, want: "any"},
		{name: "as many types as a position keeps", values: manyTypes[:8], want: "a | b | int | string | bool | float64 | int8 | uint"},
		{name: "deeper than a shape goes", values: []any{nested(9)}, want: "[[[[[[[[any]]]]]]]]"},
		{name: "as deep as a shape goes", values: []any{nested(8)}, want: "[[[[[[[[int]]]]]]]]"},
		{name: "more parts than a response keeps", values: []any{wide}, want: "object"},
		{name: "more parts in a struct's field", values: []any{shapeEnvelope{Data: wide}}, want: "shapeEnvelope"},
		{name: "more parts in a list", values: []any{[]any{wide}}, want: "[any]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			shape := shapeOf(tc.values...)
			require.Equal(t, tc.want, sketch(shape))
			require.LessOrEqual(t, shape.size(), maxShapeParts)
			for _, value := range tc.values {
				require.Same(t, shape, observe(shape, value, tagJSON), "a bound that was reached holds for good")
			}
		})
	}
}

func Test_observe_ReadsTheStartOfAList(t *testing.T) {
	t.Parallel()
	list := make([]any, maxShapeElements+1)
	for i := range list {
		list[i] = i
	}
	list[maxShapeElements] = "last"
	require.Equal(t, "[int]", sketch(shapeOf(list)))
}

// Test_observe_DataKeys pins that a map whose keys do not look like field names is a plain object: such keys are the
// response's data, such as the email each entry is stored under, which the document must not publish.
func Test_observe_DataKeys(t *testing.T) {
	t.Parallel()
	for _, key := range []string{
		"", "a@b.c", "42", "1a", "user name", "a/b", "a\x00", "größe", strings.Repeat("a", 65),
		"f47ac10b-58cc-4372-a567-0e02b2c3d479", "user_12345", "2026-12-22",
	} {
		t.Run(fmt.Sprintf("data %q", key), func(t *testing.T) {
			t.Parallel()
			shape := shapeOf(fiber.Map{"name": 1, key: 1})
			require.Equal(t, "object", sketch(shape))
			require.Same(t, shape, observe(shape, fiber.Map{"name": 1}, tagJSON), "for good")
			require.Equal(t, "object", sketch(shapeOf(fiber.Map{"name": 1}, fiber.Map{"name": 1, key: 1})), "also once keys were kept")
		})
	}
	for _, key := range []string{"created_at", "X-Trace-Id", "$ref", "_id", "sha256", "v1.2", "iso8601", strings.Repeat("a", 64)} {
		t.Run("name "+key, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, "{"+key+": int}", sketch(shapeOf(fiber.Map{key: 1})))
		})
	}
}

func Test_observe_ClonesKeys(t *testing.T) {
	t.Parallel()
	buffer := []byte("name")
	shape := shapeOf(fiber.Map{utils.UnsafeString(buffer): 1})
	next := []byte("name")
	shape = observe(shape, fiber.Map{utils.UnsafeString(next): "a"}, tagJSON) // a known key with something new
	copy(buffer, "XXXX")                                                      // as the server does once it reads the next request into the buffer
	copy(next, "XXXX")
	require.Equal(t, "{name: int | string}", sketch(shape))
}

// Test_observe_KnownTypeAllocatesNothing stays sequential: testing.AllocsPerRun panics in a parallel test.
func Test_observe_KnownTypeAllocatesNothing(t *testing.T) {
	for _, value := range []any{&shapeUser{}, []shapeUser{{}}, shapeEnvelope{Data: &shapeUser{}}, fiber.Map{"data": &shapeUser{}, "n": 1}, []any{1, "a"}} {
		shape := shapeOf(value)
		require.Zero(t, apptest.FewestAllocs(3, 100, func() { shape = observe(shape, value, tagJSON) }), "%T", value)
	}
}
