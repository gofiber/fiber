package openapi

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/utils/v2"
	"github.com/shamaton/msgpack/v3"
	"github.com/stretchr/testify/assert"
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
	shapePage // unexported, but embedded: encoding/json still writes its exported fields
	*shapeAccount
	private  any //nolint:unused // no encoder reads it, so a shape does not either
	Internal any `json:"-"`
	Hidden   any `json:"hidden" openapi:"-"`
}

type shapeNode struct {
	Value any         `json:"value"`
	Next  []shapeNode `json:"next"`
}

// shapeTree contains itself and nothing untyped.
type shapeTree struct {
	Name     string
	Children []shapeTree
}

// shapeLoop can point to itself.
type shapeLoop *shapeLoop

// shapeMoney marshals itself, whatever its fields are.
type shapeMoney struct{ Raw any }

func (shapeMoney) MarshalJSON() ([]byte, error) { return []byte(`"1.00"`), nil }

// observe adds a value whose fields have the names that the struct tag gives them.
func observe(shape *valueShape, value any, tag string) *valueShape {
	return observer{tag: tag}.observe(shape, value)
}

// shapeOf observes values one after another, like the responses of one route.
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
		case formDictionary:
			forms = append(forms, "{*: "+sketch(form.elem)+"}")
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
				fields = append(fields, form.typ.FieldByIndex(field.path).Name+": "+sketch(field.shape))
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

// requireCombines asserts that the shapes of single values combine into the shape of all of them, whose sketch is want,
// and that a shape that adds nothing leaves it unchanged.
func requireCombines(t *testing.T, want string, values []any) {
	t.Helper()
	var shape *valueShape
	for _, value := range values {
		shape = shape.combine(shapeOf(value))
	}
	require.Equal(t, want, sketch(shape), "combined")
	require.Same(t, shape, shape.combine(shapeOf(values[len(values)-1])), "a shape that shows nothing new")
	require.Same(t, shape, shape.combine(shape))
	require.Same(t, shape, shape.combine(nil))
	require.LessOrEqual(t, shape.size(), maxShapeParts)
}

func Test_observe(t *testing.T) {
	t.Parallel()
	var nilUser *shapeUser
	var nilEnvelope *shapeEnvelope
	var nilMap fiber.Map
	var loop shapeLoop
	loop = &loop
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
		{name: "a map of untyped maps, whose keys are data", values: []any{map[string]fiber.Map{"a": {"b": true}, "c": {"b": true}}}, want: "{*: {b: bool}}"},
		{name: "a map of structs with an untyped field", values: []any{map[string]shapeEnvelope{"alice.smith": {Data: 1}}, map[string]*shapeEnvelope{"bob_jones": {Data: "a"}}}, want: "{*: shapeEnvelope(Data: int | string, Meta: ?)}"},
		{name: "an empty map of structs with an untyped field", values: []any{map[string]shapeEnvelope{}}, want: "{*: ?}"},
		{name: "an untyped list", values: []any{[]any{1, "a", nil, 2}}, want: "[int | string | null]"},
		{name: "an empty untyped list, then one with an element", values: []any{[]any{}, []any{1}}, want: "[int]"},
		{name: "an empty untyped list", values: []any{[]any{}, []any(nil)}, want: "[?]"},
		{name: "a list of maps", values: []any{[]fiber.Map{{"a": 1}, {"b": 1}}}, want: "[{a?: int, b?: int}]"},
		{name: "a struct's untyped fields", values: []any{shapeEnvelope{Data: shapeUser{}}, &shapeEnvelope{Data: []shapeUser{}}}, want: "shapeEnvelope(Data: shapeUser | []shapeUser, Meta: ?)"},
		{name: "only the fields an encoder writes", values: []any{shapeWrapped{shapePage: shapePage{Items: 1}, Internal: 1, Hidden: 1}}, want: "shapeWrapped(Items: int)"},
		{name: "a type that contains itself", values: []any{shapeNode{Value: 1, Next: []shapeNode{{Value: "a"}}}}, want: "shapeNode(Value: int, Next: [shapeNode(Value: string, Next: [?])])"},
		{name: "a type that contains itself, without untyped data", values: []any{shapeTree{Children: []shapeTree{{Name: "a"}}}}, want: "shapeTree"},
		{name: "a pointer that leads to itself", values: []any{loop}, want: "any"},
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
			requireCombines(t, tc.want, tc.values)
		})
	}
}

// Test_observe_FieldsOfTheFormat pins that only the untyped fields that the encoder of the format reads are looked at,
// because another goroutine may be writing the others.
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
	type cached struct {
		Entry any `json:"-"`
		ID    int
	}
	require.Equal(t, "cached", sketch(observe(nil, cached{Entry: 1}, tagJSON)), "no field of the format is untyped")
	type Page struct {
		Items any `json:"items" cbor:"list"`
	}
	type hiding struct {
		*Page
		Items string `json:"items"`
	}
	require.Equal(t, "hiding", sketch(observe(nil, hiding{Page: &Page{Items: 1}}, tagJSON)), "the outer field takes the name")
	require.Equal(t, "hiding(Items: int)", sketch(observe(nil, hiding{Page: &Page{Items: 1}}, tagCBOR)), "it has another name there")
	require.Equal(t, "hiding(Items: ?)", sketch(observe(nil, hiding{}, tagCBOR)), "the embedded struct is missing")
	type unfillable struct{ *shapePage }
	require.Equal(t, "unfillable(Items: int)", sketch(observe(nil, unfillable{&shapePage{Items: 1}}, tagJSON)), "only decoders skip it")
	require.Equal(t, "unfillable", sketch(observe(nil, unfillable{&shapePage{Items: 1}}, tagMsgPack)), "it skips unexported structs")
}

// shapeUnset is never sent as a field with omitzero.
type shapeUnset struct {
	Data any `json:"data"`
}

func (*shapeUnset) IsZero() bool { return true }

// Test_observe_OmittedFields pins that a field that the encoder leaves out shows nothing.
func Test_observe_OmittedFields(t *testing.T) {
	t.Parallel()
	type omitting struct {
		Unset *shapeUnset `json:"unset,omitzero"`
		Any   any         `json:"any,omitempty"`
		Page  shapePage   `json:"page,omitempty"` //nolint:modernize // the option has no effect here, and the test pins that
		Zero  shapePage   `json:"zero,omitzero"`
		Map   fiber.Map   `json:"map,omitempty"`
		Nil   fiber.Map   `json:"nil,omitzero"`
	}
	for _, tc := range []struct {
		value            omitting
		name, sent, want string
	}{
		{
			name:  "left out",
			value: omitting{Map: fiber.Map{}, Unset: &shapeUnset{Data: 1}},
			sent:  `{"page":{"items":null}}`,
			want:  "omitting(Any: ?, Page: shapePage(Items: null), Zero: ?, Map: ?, Nil: ?)",
		},
		{
			name:  "sent",
			value: omitting{Any: 1, Zero: shapePage{Items: 1}, Map: fiber.Map{"a": 1}, Nil: fiber.Map{}},
			sent:  `{"any":1,"page":{"items":null},"zero":{"items":1},"map":{"a":1},"nil":{}}`,
			want:  "omitting(Any: int, Page: shapePage(Items: null), Zero: shapePage(Items: int), Map: {a: int}, Nil: {})",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sent, err := json.Marshal(tc.value)
			require.NoError(t, err)
			require.JSONEq(t, tc.sent, string(sent))
			require.Equal(t, tc.want, sketch(observe(nil, tc.value, tagJSON)))
		})
	}
}

// Test_observe_FieldsTheEncoderWrites compares with each encoder, for every option of a tag, on the field and on an
// embedded struct around it: a field is learned from if it is sent, and only then.
func Test_observe_FieldsTheEncoderWrites(t *testing.T) {
	t.Parallel()
	values := []any{
		struct{ V any }{},
		struct{ V any }{V: 1},
		struct{ V fiber.Map }{},
		struct{ V fiber.Map }{V: fiber.Map{}},
		struct{ V fiber.Map }{V: fiber.Map{"a": 1}},
		struct{ V []any }{},
		struct{ V []any }{V: []any{}},
		struct{ V []any }{V: []any{1}},
		struct{ V shapePage }{},
		struct{ V shapePage }{V: shapePage{Items: 1}},
		struct{ V *shapePage }{},
		struct{ V *shapePage }{V: &shapePage{}},
	}
	options := []string{"", "-", "-,", "-,omitempty", "x", "x,omitempty", "x,omitzero", ",omitempty", ",omitzero", "x,omitempty,omitzero"}
	for tag, marshal := range map[string]func(any) ([]byte, error){tagJSON: json.Marshal, tagCBOR: cbor.Marshal, tagMsgPack: msgpack.MarshalAsMap} {
		t.Run(tag, func(t *testing.T) {
			t.Parallel()
			field := func(name, option string, typ reflect.Type, embedded bool) reflect.StructField {
				return reflect.StructField{Name: name, Type: typ, Anonymous: embedded, Tag: reflect.StructTag(fmt.Sprintf("%s:%q", tag, option))}
			}
			check := func(v reflect.Value, name string) {
				body, err := marshal(v.Interface())
				require.NoError(t, err, name)
				nothing, err := marshal(struct{}{})
				require.NoError(t, err)
				shown := false
				for _, form := range observe(nil, v.Interface(), tag).forms {
					shown = shown || slices.ContainsFunc(form.fields, func(f shapeField) bool { return f.shape != nil })
				}
				assert.Equal(t, !bytes.Equal(body, nothing), shown, name)
			}
			for _, value := range values {
				held := reflect.ValueOf(value).Field(0)
				for _, option := range options {
					inner := reflect.New(reflect.StructOf([]reflect.StructField{field("V", option, held.Type(), false)})).Elem()
					inner.Field(0).Set(held)
					check(inner, fmt.Sprintf("%#v tagged %q", held, option))
					for _, around := range []string{"", ",omitempty", ",omitzero"} {
						outer := reflect.New(reflect.StructOf([]reflect.StructField{field("Embedded", around, inner.Type(), true)})).Elem()
						outer.Field(0).Set(inner)
						check(outer, fmt.Sprintf("%#v tagged %q, embedded with %q", held, option, around))
					}
				}
			}
		})
	}
}

// numberedMap has n keys that look like field names.
func numberedMap(n int) fiber.Map {
	m := fiber.Map{}
	for i := range n {
		m["k"+strconv.Itoa(i)] = i
	}
	return m
}

// wideMap has more parts than a response keeps: 64 keys of 64 keys each.
func wideMap() fiber.Map {
	wide := fiber.Map{}
	for key := range numberedMap(maxShapeKeys) {
		wide[key] = numberedMap(maxShapeKeys)
	}
	return wide
}

func Test_observe_Bounds(t *testing.T) {
	t.Parallel()
	nested := func(depth int) any {
		var v any = 1
		for range depth {
			v = []any{v}
		}
		return v
	}
	wide := wideMap()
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
		{name: "more keys than an object keeps", values: []any{numberedMap(maxShapeKeys + 1)}, want: "object"},
		{name: "keys added until there are more", values: []any{numberedMap(maxShapeKeys), fiber.Map{"other": 1}}, want: "object"},
		{name: "more types than a position keeps", values: manyTypes, want: "any"},
		{name: "as many types as a position keeps", values: manyTypes[:8], want: "a | b | int | string | bool | float64 | int8 | uint"},
		{name: "deeper than a shape goes", values: []any{nested(9)}, want: "[[[[[[[[any]]]]]]]]"},
		{name: "as deep as a shape goes", values: []any{nested(8)}, want: "[[[[[[[[int]]]]]]]]"},
		{name: "more parts than a response keeps", values: []any{wide}, want: "object"},
		{name: "more parts in a struct's field", values: []any{shapeEnvelope{Data: wide}}, want: "shapeEnvelope"},
		{name: "more parts in a list", values: []any{[]any{wide}}, want: "[any]"},
		{name: "other types after that", values: []any{wide, "a", nil, []any{1}, shapeEnvelope{Data: 1}, map[string][]any{"a": {1}}}, want: "object | string | [any] | shapeEnvelope | {*: any} | null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			shape := shapeOf(tc.values...)
			require.Equal(t, tc.want, sketch(shape))
			require.LessOrEqual(t, shape.size(), maxShapeParts)
			for _, value := range tc.values {
				require.Same(t, shape, observe(shape, value, tagJSON), "a bound that was reached holds for good")
			}
			requireCombines(t, tc.want, tc.values)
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

// Test_observe_ReadsAllOfAMap pins that equal maps have the same shape, although they are ranged over in a random order.
func Test_observe_ReadsAllOfAMap(t *testing.T) {
	t.Parallel()
	dictionary := map[string]shapePage{"one": {Items: "a"}}
	for i := range 50 * maxShapeElements {
		dictionary[strconv.Itoa(i)] = shapePage{Items: i}
	}
	require.Contains(t, []string{"{*: shapePage(Items: int | string)}", "{*: shapePage(Items: string | int)}"}, sketch(shapeOf(dictionary)))
}

// Test_observe_DataKeys pins that a map whose keys do not look like field names is a plain object. Such keys are data
// of the response, for example the email that an entry is stored under, and must not be published.
func Test_observe_DataKeys(t *testing.T) {
	t.Parallel()
	for _, key := range []string{
		"", "a@b.c", "42", "1a", "user name", "a/b", "a\x00", "größe", strings.Repeat("a", 65),
		"f47ac10b-58cc-4372-a567-0e02b2c3d479", "user_12345", "2026-12-22",
		"V1StGXR8_Z5jdHi6B-myT", "dQw4w9WgXcQ", "v1.2",
	} {
		t.Run(fmt.Sprintf("data %q", key), func(t *testing.T) {
			t.Parallel()
			shape := shapeOf(fiber.Map{"name": 1, key: 1})
			require.Equal(t, "object", sketch(shape))
			require.Same(t, shape, observe(shape, fiber.Map{"name": 1}, tagJSON), "for good")
			require.Equal(t, "object", sketch(shapeOf(fiber.Map{"name": 1}, fiber.Map{"name": 1, key: 1})), "also once keys were kept")
		})
	}
	for _, key := range []string{"created_at", "X-Trace-Id", "$ref", "_id", "sha256", "oauth2Token", "iso8601", strings.Repeat("a", 64)} {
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
	shape = observe(shape, fiber.Map{utils.UnsafeString(next): "a"}, tagJSON) // a known key with a new type
	copy(buffer, "XXXX")                                                      // as the server does once it reads the next request into the buffer
	copy(next, "XXXX")
	require.Equal(t, "{name: int | string}", sketch(shape))
}

// Test_observe_KnownTypeAllocatesNothing stays sequential: testing.AllocsPerRun panics in a parallel test.
func Test_observe_KnownTypeAllocatesNothing(t *testing.T) {
	for _, value := range []any{&shapeUser{}, []shapeUser{{}}, shapeEnvelope{Data: &shapeUser{}}, fiber.Map{"data": &shapeUser{}, "n": 1}, []any{1, "a"}, []any{wideMap()}} {
		shape := shapeOf(value)
		require.Zero(t, apptest.FewestAllocs(3, 100, func() { shape = observe(shape, value, tagJSON) }), "%T", value)
	}
}

// shapeTuple is an array of its fields in CBOR, and an object in the other formats.
type shapeTuple struct {
	_    struct{} `cbor:",toarray"` //nolint:revive // the encoder reads this tag
	Data any      `json:"data"`
}

// shapeTagged names its fields differently in each format.
type shapeTagged struct {
	Data any `json:"j" cbor:"c" msgpack:"m"`
}

// shapeShadowed hides the Items of shapePage, and OK is ambiguous between its other two embedded structs.
type shapeShadowed struct {
	shapeEnvelope
	shapePage
	shapeLeft
	Extra any    `json:"extra"`
	Items string `json:"items"`
}

type shapeLeft struct{ OK any }

type shapeNullable struct {
	Page *shapePage `json:"page"`
	Note any        `json:"note" openapi:"nullable"`
}

func Test_shapeSchema(t *testing.T) {
	t.Parallel()
	typ := func(name string) map[string]any { return map[string]any{"type": name} }
	object := func(properties map[string]any, required ...string) map[string]any {
		schema := map[string]any{"type": "object", "properties": properties}
		if len(required) > 0 {
			schema["required"] = required
		}
		return schema
	}
	anyOf := func(schemas ...any) map[string]any { return map[string]any{"anyOf": schemas} }
	narrowed := func(component string, properties map[string]any) map[string]any {
		return map[string]any{"allOf": []any{componentRef(component), object(properties)}}
	}
	user, account := componentRef("shapeUser"), componentRef("shapeAccount")
	type right struct{ OK any }
	for _, tc := range []struct {
		want    map[string]any
		name    string
		media   string // application/json when empty
		version string // 3.1.0 when empty
		values  []any
	}{
		{name: "a struct", values: []any{&shapeUser{}}, want: user},
		{name: "a struct whose only fields are ambiguous", values: []any{struct {
			shapeLeft
			right
		}{shapeLeft{OK: 1}, right{OK: 1}}}, want: object(map[string]any{})},
		{name: "a list of structs", values: []any{[]shapeUser{}}, want: map[string]any{"type": "array", "items": user}},
		{name: "a list of pointers, whose nil elements are null", values: []any{[]*shapeUser{}}, want: map[string]any{"type": "array", "items": anyOf(user, typ("null"))}},
		{name: "two structs", values: []any{shapeUser{}, shapeAccount{}}, want: anyOf(account, user)},
		{name: "two Go types of one schema", values: []any{1, int64(1)}, want: typ("integer")},
		{name: "a map", values: []any{fiber.Map{"n": 1, "data": shapeUser{}}}, want: object(map[string]any{"data": user, "n": typ("integer")}, "data", "n")},
		{name: "a map with an optional key", values: []any{fiber.Map{"a": "x"}, fiber.Map{}}, want: object(map[string]any{"a": typ("string")})},
		{name: "an empty map", values: []any{fiber.Map{}}, want: typ("object")},
		{name: "a map keyed by data", values: []any{fiber.Map{"a@b.c": 1}}, want: typ("object")},
		{name: "null and a struct", values: []any{nil, shapeUser{}}, want: anyOf(user, typ("null"))},
		{name: "null and a struct in 3.0", version: "3.0.3", values: []any{nil, shapeUser{}}, want: anyOf(user, map[string]any{"type": "object", "nullable": true, "enum": []any{nil}})},
		{name: "a key that was null", values: []any{fiber.Map{"a": nil}, fiber.Map{"a": "x"}}, want: object(map[string]any{"a": map[string]any{"type": []any{"string", "null"}}}, "a")},
		{name: "a key that was null in 3.0", version: "3.0.3", values: []any{fiber.Map{"a": nil}, fiber.Map{"a": "x"}}, want: object(map[string]any{"a": map[string]any{"type": "string", "nullable": true}}, "a")},
		{name: "a key that was only null", values: []any{fiber.Map{"a": nil}}, want: object(map[string]any{"a": map[string]any{}}, "a")},
		{name: "an untyped list", values: []any{[]any{1, "a"}}, want: map[string]any{"type": "array", "items": anyOf(typ("integer"), typ("string"))}},
		{name: "an empty untyped list", values: []any{[]any{}}, want: map[string]any{"type": "array", "items": map[string]any{}}},
		{name: "null alone says nothing", values: []any{nil}, want: map[string]any{}},
		{name: "a type any value fits beside another", values: []any{shapeMoney{}, shapeUser{}}, want: map[string]any{}},
		{name: "an envelope", values: []any{shapeEnvelope{Data: shapeUser{}}}, want: narrowed("shapeEnvelope", map[string]any{"data": user})},
		{name: "an envelope that held nothing", values: []any{shapeEnvelope{}}, want: componentRef("shapeEnvelope")},
		{name: "an envelope in a list", values: []any{[]shapeEnvelope{{Data: 1}}}, want: map[string]any{"type": "array", "items": narrowed("shapeEnvelope", map[string]any{"data": typ("integer")})}},
		{name: "an anonymous envelope", values: []any{struct {
			Data any `json:"data"`
		}{Data: 1}}, want: object(map[string]any{"data": typ("integer")}, "data")},
		{name: "a map of envelopes", values: []any{map[string]shapeEnvelope{"alice.smith": {Data: 1}}}, want: map[string]any{
			"type": "object", "additionalProperties": narrowed("shapeEnvelope", map[string]any{"data": typ("integer")}),
		}},
		{name: "what the tags of an anonymous envelope say", values: []any{struct {
			Data any `json:"data" openapi:"description:The payload"`
			Kind any `json:"kind" openapi:"enum:a|b"`
		}{Data: 1, Kind: "a"}}, want: object(map[string]any{
			"data": map[string]any{"allOf": []any{map[string]any{"description": "The payload"}, typ("integer")}},
			"kind": map[string]any{"allOf": []any{map[string]any{"enum": []any{"a", "b"}}, typ("string")}},
		}, "data", "kind")},
		{name: "fields whose type or tag allows null", values: []any{shapeNullable{Page: &shapePage{Items: 1}, Note: "a"}}, want: narrowed("shapeNullable", map[string]any{
			"page": anyOf(narrowed("shapePage", map[string]any{"items": typ("integer")}), typ("null")),
			"note": map[string]any{"type": []any{"string", "null"}},
		})},
		{name: "an embedded struct's field", values: []any{shapeWrapped{shapePage: shapePage{Items: 1}, Internal: 1, Hidden: 1}}, want: narrowed("shapeWrapped", map[string]any{"items": typ("integer")})},
		{
			name: "only the fields an encoder writes under their name",
			values: []any{shapeShadowed{
				shapePage: shapePage{Items: 1}, shapeEnvelope: shapeEnvelope{Data: 1, Meta: true}, shapeLeft: shapeLeft{OK: 1}, Extra: 1,
			}},
			want: narrowed("shapeShadowed", map[string]any{"data": typ("integer"), "meta": typ("boolean"), "extra": typ("integer")}),
		},
		{name: "CBOR names", media: fiber.MIMEApplicationCBOR, values: []any{shapeTagged{Data: 1}}, want: narrowed("shapeTagged_cbor", map[string]any{"c": typ("integer")})},
		{name: "CBOR names of a struct in a map", media: fiber.MIMEApplicationCBOR, values: []any{fiber.Map{"a": shapeTagged{}}}, want: object(map[string]any{"a": componentRef("shapeTagged_cbor")}, "a")},
		{name: "CBOR without cbor tags", media: fiber.MIMEApplicationCBOR, values: []any{fiber.Map{"a": shapeUser{}}}, want: object(map[string]any{"a": user}, "a")},
		{name: "a CBOR array of fields", media: fiber.MIMEApplicationCBOR, values: []any{shapeTuple{Data: 1}}, want: componentRef("shapeTuple_cbor")},
		{name: "a CBOR array of fields as JSON", values: []any{shapeTuple{Data: 1}}, want: narrowed("shapeTuple", map[string]any{"data": typ("integer")})},
		{name: "MsgPack names", media: fiber.MIMEApplicationMsgPack, values: []any{shapeTagged{Data: 1}}, want: narrowed("shapeTagged_msgpack", map[string]any{"m": typ("integer")})},
		{name: "XML", media: fiber.MIMEApplicationXML, values: []any{shapeEnvelope{Data: 1}}, want: componentRef("shapeEnvelope_xml")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			media := cmp.Or(tc.media, fiber.MIMEApplicationJSON)
			var shape *valueShape
			for _, value := range tc.values {
				shape = observe(shape, value, formatTag(media))
			}
			reg := newSchemaRegistry(&Config{}, newDialect(cmp.Or(tc.version, "3.1.0")))
			entry := contentEntryFor(media, &RouteMediaType{Schema: shape}, reg)
			if len(tc.want) == 0 {
				require.NotContains(t, entry, "schema")
				return
			}
			require.Equal(t, tc.want, entry["schema"])
		})
	}
}

type (
	shapeLabels  map[string]any
	shapeList    []any
	shapeLabeled struct {
		Labels shapeLabels `json:"labels"`
	}
)

// Test_shapeSchema_ConfiguredType pins that a type that Config.TypeSchemas describes gets that schema, whatever its
// values held.
func Test_shapeSchema_ConfiguredType(t *testing.T) {
	t.Parallel()
	configured := map[string]any{"type": "string"}
	inKey := map[string]any{"type": "object", "properties": map[string]any{"a": configured}, "required": []string{"a"}}
	for _, tc := range []struct {
		value any
		want  map[string]any
		name  string
	}{
		{name: "a struct", value: shapeEnvelope{Data: 1}, want: configured},
		{name: "a map", value: shapeLabels{"k": 1}, want: configured},
		{name: "a map with a data key", value: shapeLabels{"a@b.c": 1}, want: configured},
		{name: "a list", value: shapeList{1}, want: configured},
		{name: "in a map", value: fiber.Map{"a": shapeLabels{"k": 1}}, want: inKey},
		{name: "in a struct's field", value: shapeLabeled{Labels: shapeLabels{"k": 1}}, want: componentRef("shapeLabeled")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reg := newSchemaRegistry(&Config{TypeSchemas: map[reflect.Type]any{
				reflect.TypeFor[shapeEnvelope](): configured, reflect.TypeFor[shapeLabels](): configured, reflect.TypeFor[shapeList](): configured,
			}}, newDialect("3.1.0"))
			require.Equal(t, tc.want, reg.shapeSchema(shapeOf(tc.value)))
		})
	}
}

func Test_formatTag(t *testing.T) {
	t.Parallel()
	for media, want := range map[string]string{
		fiber.MIMEApplicationJSONCharsetUTF8: tagJSON, "Application/Problem+JSON": tagJSON, fiber.MIMETextXML: tagXML,
		"application/vnd.a+cbor": tagCBOR, "application/x-msgpack": tagMsgPack, "application/x-custom": "", "": "",
	} {
		require.Equal(t, want, formatTag(media), media)
	}
}

// Test_valueShape_combine covers what the rows of Test_observe do not, because each of their shapes comes from a single
// value: shapes of several values, where both sides have keys and fields of their own, and forms that replace each
// other.
func Test_valueShape_combine(t *testing.T) {
	t.Parallel()
	plain := fiber.Map{"a@b.c": 1}
	for _, tc := range []struct {
		name        string
		want        string
		left, right []any
	}{
		{name: "keys both saw every time stay required", left: []any{fiber.Map{"a": 1, "b": 1}, fiber.Map{"a": 1}}, right: []any{fiber.Map{"a": "x", "c": 1}}, want: "{a: int | string, b?: int, c?: int}"},
		{name: "a key that is optional in either is", left: []any{fiber.Map{"a": 1}}, right: []any{fiber.Map{"a": 1}, fiber.Map{}}, want: "{a?: int}"},
		{name: "a plain object replaces the keys", left: []any{fiber.Map{"a": 1}, 1}, right: []any{plain}, want: "object | int"},
		{name: "a plain object stays one", left: []any{plain}, right: []any{fiber.Map{"a": 1}}, want: "object"},
		{name: "untyped fields", left: []any{shapeEnvelope{Data: 1}}, right: []any{shapeEnvelope{Meta: "x"}}, want: "shapeEnvelope(Data: int | null, Meta: string)"},
		{name: "a position of any value", left: []any{1}, right: []any{1, "a", true, 1.5, int8(1), uint(1), int16(1), int32(1), int64(1)}, want: "any"},
		{name: "a response that reached its bound", left: []any{shapeUser{}}, right: []any{shapeEnvelope{Data: wideMap()}}, want: "shapeUser | shapeEnvelope"},
		{name: "a response that had reached its bound", left: []any{shapeEnvelope{Data: wideMap()}}, right: []any{shapeEnvelope{Data: 1}, 1}, want: "shapeEnvelope | int"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			left, right := shapeOf(tc.left...), shapeOf(tc.right...)
			before := sketch(left)
			combined := left.combine(right)
			require.Equal(t, tc.want, sketch(combined))
			require.Equal(t, before, sketch(left), "a shape is never changed")
			require.Same(t, combined, combined.combine(right))
		})
	}
}
