package openapi

import (
	"cmp"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"math"
	"mime/multipart"
	"net"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/stretchr/testify/require"
)

// rfM shortens the schema literals the tables in this file compare against.
type rfM = map[string]any

func embedStruct(embedded []any, extra ...reflect.StructField) any {
	fields := make([]reflect.StructField, 0, len(embedded)+len(extra))
	for _, value := range embedded {
		typ := reflect.TypeOf(value)
		fields = append(fields, reflect.StructField{Name: typ.Name(), Type: typ, Anonymous: true})
	}
	fields = append(fields, extra...)
	return reflect.New(reflect.StructOf(fields)).Elem().Interface()
}

func requireProps(t *testing.T, schema map[string]any) map[string]any {
	t.Helper()
	props, ok := schema["properties"].(map[string]any)
	require.True(t, ok, "expected properties to be map[string]any")
	return props
}

func requireRequired(t *testing.T, schema map[string]any) []string {
	t.Helper()
	req, ok := schema["required"].([]string)
	require.True(t, ok, "expected required to be []string")
	return req
}

func requireProp(t *testing.T, props map[string]any, name string) map[string]any {
	t.Helper()
	prop, ok := props[name].(map[string]any)
	require.True(t, ok, "expected property %q to be map[string]any", name)
	return prop
}

type rfSchemaAddress struct {
	Street string `json:"street"`
	City   string `json:"city"`
}

type rfSchemaItem struct {
	Name string `json:"name"`
}

// rfSchemaFixture holds one field per independent field rule SchemaOf applies.
type rfSchemaFixture struct {
	At        time.Time       `json:"at"`
	Meta      map[string]int  `json:"meta"`
	ByInt     map[int]string  `json:"by_int"`
	Any       any             `json:"any"`
	Ptr       *string         `json:"ptr"`
	Ch        chan int        `json:"ch"`
	Fn        func() bool     `json:"fn"`
	Address   rfSchemaAddress `json:"address"`
	S         string          `json:"s"`
	Omit      string          `json:"omit,omitempty"`
	Skipped   string          `json:"-"`
	private   string          //nolint:unused // an unexported field is skipped
	FieldName string
	Name      string         `json:"name" openapi:"description:Product name,example:Widget"`
	Email     string         `json:"email" openapi:"format:email"`
	Status    string         `json:"status" openapi:"enum:active|inactive|pending"`
	Comma     string         `json:"comma" openapi:"enum:active|inactive,description:Status, including a comma"`
	Mode      string         `json:"mode" openapi:"enum:on|off"`
	Tags      []string       `json:"tags"`
	Items     []rfSchemaItem `json:"items"`
	Data      []byte         `json:"data"`
	I64       int64          `json:"i64"`
	U64       uint64         `json:"u64"`
	F64       float64        `json:"f64"`
	Price     float64        `json:"price" openapi:"example:9.99"`
	Rate      float64        `json:"rate" openapi:"enum:0.5|1.0"`
	QuotedF   float64        `json:"quoted_f,string"`
	QuotedI   int64          `json:"quoted_i,string"`
	I         int            `json:"i"`
	U         uint           `json:"u"`
	Count     int            `json:"count" openapi:"example:42"`
	Level     int            `json:"level" openapi:"enum:1|2|3"`
	Codes     [3]int         `json:"codes"`
	F32       float32        `json:"f32"`
	I32       int32          `json:"i32"`
	U32       uint32         `json:"u32"`
	FixedID   [4]byte        `json:"fixed_id"`
	I16       int16          `json:"i16"`
	U16       uint16         `json:"u16"`
	I8        int8           `json:"i8"`
	U8        uint8          `json:"u8"`
	B         bool           `json:"b"`
	Active    bool           `json:"active" openapi:"example:true"`
	Flag      bool           `json:"flag" openapi:"enum:true|false"`
	QuotedB   bool           `json:"quoted_b,string"`
}

func Test_SchemaOf_Fields(t *testing.T) {
	t.Parallel()
	schema := SchemaOf(rfSchemaFixture{})
	require.Equal(t, "object", schema["type"])
	str, integer, number := rfM{"type": "string"}, rfM{"type": "integer"}, rfM{"type": "number"}
	require.Equal(t, rfM{
		"at":      rfM{"type": "string", "format": "date-time"},
		"meta":    rfM{"type": "object", "additionalProperties": integer},
		"by_int":  rfM{"type": "object"},
		"any":     rfM{},
		"ptr":     str,
		"address": rfM{"type": "object", "properties": rfM{"street": str, "city": str}, "required": []string{"street", "city"}},
		"s":       str, "omit": str, "FieldName": str,
		"name":     rfM{"type": "string", "description": "Product name", "example": "Widget"},
		"email":    rfM{"type": "string", "format": "email"},
		"status":   rfM{"type": "string", "enum": []any{"active", "inactive", "pending"}},
		"comma":    rfM{"type": "string", "enum": []any{"active", "inactive"}, "description": "Status, including a comma"},
		"mode":     rfM{"type": "string", "enum": []any{"on", "off"}},
		"tags":     rfM{"type": "array", "items": str},
		"items":    rfM{"type": "array", "items": rfM{"type": "object", "properties": rfM{"name": str}, "required": []string{"name"}}},
		"data":     rfM{"type": "string", "format": "byte"},
		"price":    rfM{"type": "number", "example": 9.99},
		"rate":     rfM{"type": "number", "enum": []any{0.5, 1.0}},
		"count":    rfM{"type": "integer", "example": int64(42)},
		"level":    rfM{"type": "integer", "enum": []any{int64(1), int64(2), int64(3)}},
		"codes":    rfM{"type": "array", "items": integer},
		"fixed_id": rfM{"type": "array", "items": integer},
		"active":   rfM{"type": "boolean", "example": true},
		"flag":     rfM{"type": "boolean", "enum": []any{true, false}},
		"quoted_f": str, "quoted_i": str, "quoted_b": str,
		"i": integer, "i8": integer, "i16": integer, "i32": integer, "i64": integer,
		"u": integer, "u8": integer, "u16": integer, "u32": integer, "u64": integer,
		"f32": number, "f64": number, "b": rfM{"type": "boolean"},
	}, requireProps(t, schema))
	required := requireRequired(t, schema)
	require.NotContains(t, required, "ptr", "a pointer is optional")
	require.NotContains(t, required, "omit")
	require.Contains(t, required, "s")
	require.Contains(t, required, "FieldName")
}

func Test_SchemaOf_NonStructValues(t *testing.T) {
	t.Parallel()
	require.Nil(t, SchemaOf(nil))
	require.Equal(t, rfM{"type": "string"}, SchemaOf("hello"))
	require.Equal(t, rfM{"type": "integer"}, SchemaOf(42))
	require.Equal(t, rfM{"type": "boolean"}, SchemaOf(true))
	require.Equal(t, rfM{"type": "number"}, SchemaOf(3.14))
	require.Equal(t, rfM{"type": "object", "properties": rfM{"name": rfM{"type": "string"}}, "required": []string{"name"}}, SchemaOf(&rfSchemaItem{}))
	type AllOptional struct {
		A string `json:"a,omitempty"`
		B int    `json:"b,omitempty"`
	}
	require.NotContains(t, SchemaOf(AllOptional{}), "required")
}

func Test_SchemaOf_RecursiveStructs(t *testing.T) {
	t.Parallel()
	type Node struct {
		Next  *Node `json:"next"`
		Value int   `json:"value"`
	}
	props := requireProps(t, SchemaOf(Node{}))
	require.Equal(t, rfM{"type": "integer"}, requireProp(t, props, "value"))
	require.Equal(t, rfM{"type": "object"}, requireProp(t, props, "next"))

	type B struct{}
	type A struct {
		B *B `json:"b"`
	}
	type Pair struct {
		First  A `json:"first"`
		Second A `json:"second"`
	}
	props = requireProps(t, SchemaOf(Pair{}))
	for _, name := range []string{"first", "second"} {
		require.Equal(t, "object", requireProp(t, props, name)["type"])
		require.Contains(t, requireProps(t, requireProp(t, props, name)), "b")
	}
}

type unexportedBase struct {
	ID int `json:"id"`
}

func Test_SchemaOf_Embedding(t *testing.T) {
	t.Parallel()
	type Base struct {
		ID int `json:"id"`
	}
	type Extended struct {
		Name string `json:"name"`
		Base
	}
	type Inner struct {
		ID int `json:"id"`
	}
	type PtrOuter struct {
		*Inner
		Name string `json:"name"`
	}
	type ShadowInner struct {
		ID   string `json:"id"`
		Note string `json:"note"`
	}
	//nolint:govet // fieldalignment: the embedded struct must follow the parent field to exercise shadowing
	type ShadowOuter struct { // betteralign:ignore - see above
		ID int `json:"id"`
		ShadowInner
	}
	type B1 struct {
		X int `json:"x"`
	}
	type B2 struct {
		X string `json:"x"`
	}
	type DepthB struct {
		B1
		Y int `json:"y"`
	}
	type Depth struct {
		B1
		DepthB
	}
	type E1 struct {
		Val int `json:"v"`
	}
	type E2 struct {
		V string
	}
	type E3 struct {
		V bool `json:"v"`
	}
	//nolint:govet // fieldalignment: embed order mirrors the documented scenario
	type P2 struct { // betteralign:ignore - see above
		E1
		E2
	}
	//nolint:govet // fieldalignment: embed order mirrors the documented scenario
	type User struct { // betteralign:ignore - see above
		unexportedBase
		Name string `json:"name"`
	}
	type DiamondB struct {
		B1
	}
	type DiamondC struct {
		B1
	}
	y := func(typ reflect.Type) reflect.StructField {
		return reflect.StructField{Name: "Y", Type: typ, Tag: `json:"y"`}
	}
	str, integer := rfM{"type": "string"}, rfM{"type": "integer"}
	for _, tc := range []struct {
		value    any
		props    rfM
		name     string
		required []string
	}{
		{name: "embedded", value: Extended{}, props: rfM{"id": integer, "name": str}, required: []string{"name", "id"}},
		{name: "embedded pointer", value: PtrOuter{}, props: rfM{"id": integer, "name": str}, required: []string{"name"}},
		{name: "parent field wins", value: ShadowOuter{}, props: rfM{"id": integer, "note": str}, required: []string{"id", "note"}},
		{name: "conflict dropped", value: embedStruct([]any{B1{}, B2{}}, y(reflect.TypeFor[string]())), props: rfM{"y": str}, required: []string{"y"}},
		{name: "shallower wins", value: Depth{}, props: rfM{"x": integer, "y": integer}, required: []string{"x", "y"}},
		{name: "tagged conflict dropped", value: embedStruct([]any{E1{}, E3{}}), props: rfM{}},
		{name: "tag and name differ", value: P2{}, props: rfM{"v": integer, "V": str}, required: []string{"v", "V"}},
		{name: "unexported embedded", value: User{}, props: rfM{"id": integer, "name": str}, required: []string{"id", "name"}},
		{name: "diamond", value: embedStruct([]any{DiamondB{}, DiamondC{}}, y(reflect.TypeFor[int]())), props: rfM{"y": integer}, required: []string{"y"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			schema := SchemaOf(tc.value)
			require.Equal(t, tc.props, requireProps(t, schema))
			if tc.required == nil {
				require.NotContains(t, schema, "required")
				return
			}
			require.ElementsMatch(t, tc.required, requireRequired(t, schema))
		})
	}
}

func Test_SchemaOf_EmbeddedRequiredDeterministic(t *testing.T) {
	t.Parallel()
	type Base struct {
		A string `json:"a"`
		B string `json:"b"`
		C string `json:"c"`
		D string `json:"d"`
		E string `json:"e"`
	}
	type T struct {
		Base
	}
	for range 10 {
		require.Equal(t, []string{"a", "b", "c", "d", "e"}, requireRequired(t, SchemaOf(T{})))
	}
}

type customMarshaler struct {
	Hidden int `json:"hidden"`
}

func (customMarshaler) MarshalJSON() ([]byte, error) { return []byte(`"custom"`), nil }

type textID struct {
	Raw int `json:"raw"`
}

func (textID) MarshalText() ([]byte, error) { return []byte("id"), nil }

type ptrTextID struct {
	V int `json:"v"`
}

func (*ptrTextID) MarshalText() ([]byte, error) { return []byte("id"), nil } //nolint:revive // the pointer receiver is what this test exercises

func Test_SchemaOf_CustomMarshalers(t *testing.T) {
	t.Parallel()
	require.Empty(t, SchemaOf(customMarshaler{}))
	require.Equal(t, rfM{schemaKeyType: schemaTypeString}, SchemaOf(textID{}))
	type Payload struct {
		time.Time
		N int `json:"n"`
	}
	require.Empty(t, SchemaOf(Payload{}))
	type Wrapper struct {
		N     json.Number     `json:"n"`
		Stamp customMarshaler `json:"stamp"`
		P     ptrTextID       `json:"p"`
	}
	props := requireProps(t, SchemaOf(Wrapper{}))
	require.Empty(t, requireProp(t, props, "stamp"))
	require.Equal(t, rfM{schemaKeyType: schemaTypeNumber}, requireProp(t, props, "n"))
	require.Empty(t, requireProp(t, props, "p"))
}

// byteRole is a byte that is written as its name.
type byteRole uint8

func (r byteRole) MarshalText() ([]byte, error) {
	return []byte([]string{"admin", "editor"}[r]), nil
}

// byteSwitch is a byte whose schema has no type, as its MarshalJSON can write anything.
type byteSwitch uint8

func (s byteSwitch) MarshalJSON() ([]byte, error) { return strconv.AppendBool(nil, s != 0), nil }

type byteListModel struct {
	Roles    []byteRole            `json:"roles" xml:"roles" validate:"min=1,max=3"`
	Teams    map[string][]byteRole `json:"teams" xml:"-"`
	Switches []byteSwitch          `json:"switches" xml:"-"`
	Data     []byte                `json:"data" xml:"-"`
}

func Test_OpenAPI_ListsOfBytesThatMarshalThemselves(t *testing.T) {
	t.Parallel()
	// encoding/json writes a []byte as base64, but calls the method of an element that has one.
	body, err := json.Marshal(byteListModel{
		Roles:    []byteRole{0, 1},
		Teams:    map[string][]byteRole{"docs": {1}},
		Switches: []byteSwitch{0, 1},
		Data:     []byte{0, 1},
	})
	require.NoError(t, err)
	require.JSONEq(t, `{"roles":["admin","editor"],"teams":{"docs":["editor"]},"switches":[false,true],"data":"AAE="}`, string(body))

	roles := rfM{"type": "array", "items": rfM{"type": "string"}}
	require.Equal(t, rfM{
		"roles":    rfM{"type": "array", "items": rfM{"type": "string"}, "minItems": int64(1), "maxItems": int64(3)},
		"teams":    rfM{"type": "object", "additionalProperties": roles},
		"switches": rfM{"type": "array", "items": rfM{}},
		"data":     rfM{"type": "string", "format": "byte"},
	}, requireProps(t, SchemaOf(byteListModel{})))

	// encoding/xml writes the bytes whatever their type, so its document stays as it was.
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Get("/users", listUsers)).Returns(fiber.StatusOK, byteListModel{}, fiber.MIMEApplicationXML)
	})
	xmlSchema := requireMap(t, modelSchemas(t, spec)["byteListModel_xml"])
	require.Equal(t, "string", requireProp(t, requireProps(t, xmlSchema), "roles")["type"])
}

// byteLevel is a byte that is written as its name and read back from it.
type byteLevel uint8

func (byteLevel) MarshalText() ([]byte, error) { return []byte("low"), nil }

func (*byteLevel) UnmarshalText([]byte) error { return nil }

type byteListRequest struct {
	Roles  []byteRole            `json:"roles" validate:"min=1,max=3"`
	Teams  map[string][]byteRole `json:"teams"`
	Levels []byteLevel           `json:"levels"`
}

type byteLevelRequest struct {
	Levels []byteLevel `json:"levels"`
}

func Test_OpenAPI_ListsOfBytesInRequests(t *testing.T) {
	t.Parallel()
	// encoding/json reads the names only with an UnmarshalText or UnmarshalJSON. Without one it takes base64.
	require.Error(t, json.Unmarshal([]byte(`{"roles":["admin"]}`), &byteListRequest{}))
	require.NoError(t, json.Unmarshal([]byte(`{"roles":"AAE=","teams":{"docs":"AQ=="},"levels":["low"]}`), &byteListRequest{}))

	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/lists", listUsers)).Accepts(byteListRequest{}).Returns(fiber.StatusOK, byteListRequest{})
		Doc(app.Post("/levels", listUsers)).Accepts(byteLevelRequest{}).Returns(fiber.StatusOK, byteLevelRequest{})
	})
	schemas := modelSchemas(t, spec)
	list := rfM{"type": "array", "items": rfM{"type": "string"}}
	base64 := rfM{"type": "string", "format": "byte"}
	require.Equal(t, rfM{
		"roles":  rfM{"type": "string", "format": "byte", "minLength": float64(4), "maxLength": float64(4)},
		"teams":  rfM{"type": "object", "additionalProperties": base64},
		"levels": list,
	}, requireProps(t, requireMap(t, schemas["byteListRequest_request"])))
	require.Equal(t, rfM{
		"roles":  rfM{"type": "array", "items": rfM{"type": "string"}, "minItems": float64(1), "maxItems": float64(3)},
		"teams":  rfM{"type": "object", "additionalProperties": list},
		"levels": list,
	}, requireProps(t, requireMap(t, schemas["byteListRequest"])))
	require.Equal(t, rfM{"levels": list}, requireProps(t, requireMap(t, schemas["byteLevelRequest"])))
	require.NotContains(t, schemas, "byteLevelRequest_request", "both directions have the same schema")
}

// byteListProvider describes itself with a Go model that lists such bytes.
type byteListProvider struct {
	Roles []byteRole `json:"roles"`
}

func (byteListProvider) OpenAPISchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"roles": []byteRole{}}}
}

type byteListHolder struct {
	Access byteListProvider `json:"access"`
}

// byteListMap is not a struct, so a holder has its schema inline.
type byteListMap map[string][]byteRole

func (byteListMap) OpenAPISchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": []byteRole{}}
}

type byteListMapHolder struct {
	Access []byteListMap `json:"access"`
}

func Test_OpenAPI_ListsOfBytesInCustomSchemas(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/provider", listUsers)).Accepts(byteListProvider{}).Returns(fiber.StatusOK, byteListProvider{})
		Doc(app.Post("/holder", listUsers)).Accepts(byteListHolder{}).Returns(fiber.StatusOK, byteListHolder{})
		Doc(app.Post("/map", listUsers)).Accepts(byteListMapHolder{}).Returns(fiber.StatusOK, byteListMapHolder{})
	})
	schemas := modelSchemas(t, spec)
	require.Equal(t, rfM{"roles": rfM{"type": "string", "format": "byte"}}, requireProps(t, requireMap(t, schemas["byteListProvider_request"])))
	require.Equal(t, rfM{"roles": rfM{"type": "array", "items": rfM{"type": "string"}}}, requireProps(t, requireMap(t, schemas["byteListProvider"])))
	require.Equal(t, rfM{"access": rfM{"$ref": "#/components/schemas/byteListProvider_request"}}, requireProps(t, requireMap(t, schemas["byteListHolder_request"])))
	require.Equal(t, rfM{"access": rfM{"$ref": "#/components/schemas/byteListProvider"}}, requireProps(t, requireMap(t, schemas["byteListHolder"])))
	access := func(name string) any {
		return requireMap(t, requireProp(t, requireProps(t, requireMap(t, schemas[name])), "access")["items"])["additionalProperties"]
	}
	require.Equal(t, rfM{"type": "string", "format": "byte"}, access("byteListMapHolder_request"))
	require.Equal(t, rfM{"type": "array", "items": rfM{"type": "string"}}, access("byteListMapHolder"))
}

type byteListPointers struct {
	Access *byteListProvider `json:"access"`
}

type byteListPointerRoles struct {
	Roles *[]byteRole `json:"roles"`
}

func Test_OpenAPI_ListsOfBytesBehindConfiguredPointers(t *testing.T) {
	t.Parallel()
	// A schema configured for a pointer type is never used, so it must not hide what the pointer leads to.
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/provider", listUsers)).Accepts(byteListPointers{}).Returns(fiber.StatusOK, byteListPointers{})
		Doc(app.Post("/roles", listUsers)).Accepts(byteListPointerRoles{}).Returns(fiber.StatusOK, byteListPointerRoles{})
	}, Config{TypeSchemas: map[reflect.Type]any{
		reflect.TypeFor[*byteListProvider](): map[string]any{"type": "string"},
		reflect.TypeFor[*[]byteRole]():       map[string]any{"type": "string"},
	}})
	schemas := modelSchemas(t, spec)
	for _, name := range []string{"byteListPointers", "byteListPointerRoles", "byteListProvider"} {
		require.Contains(t, schemas, name)
		require.Contains(t, schemas, name+"_request")
	}
}

type byteListBase struct {
	Trace string     `query:"trace"`
	Roles []byteRole `json:"roles"`
}

type byteListEmbedder struct {
	byteListBase
	Age int `json:"age"`
}

type byteListOther struct {
	Note string `json:"note"`
}

func (byteListOther) OpenAPISchema() map[string]any { return map[string]any{"type": "object"} }

// byteListTwoProviders has no OpenAPISchema method, as Go promotes neither of the two.
type byteListTwoProviders struct {
	byteListOther
	byteListProvider
}

func Test_OpenAPI_ListsOfBytesInEmbeddedStructsWithTheirOwnSchema(t *testing.T) {
	t.Parallel()
	require.Error(t, json.Unmarshal([]byte(`{"roles":["admin"],"age":36}`), &byteListEmbedder{}))
	require.NoError(t, json.Unmarshal([]byte(`{"roles":"AAE=","age":36}`), &byteListEmbedder{}))

	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/configured", listUsers)).Accepts(byteListEmbedder{}).Returns(fiber.StatusOK, byteListEmbedder{})
		Doc(app.Post("/providers", listUsers)).Accepts(byteListTwoProviders{}).Returns(fiber.StatusOK, byteListTwoProviders{})
	}, Config{TypeSchemas: map[reflect.Type]any{
		reflect.TypeFor[byteListBase](): map[string]any{"type": "object"},
	}})
	schemas := modelSchemas(t, spec)
	for _, name := range []string{"byteListEmbedder", "byteListTwoProviders"} {
		request := requireProps(t, requireMap(t, schemas[name+"_request"]))
		require.Equal(t, rfM{"type": "string", "format": "byte"}, requireProp(t, request, "roles"), name)
		require.NotContains(t, request, "Trace", "a body does not set a field that is only bound from the query")
		require.Equal(t, rfM{"type": "array", "items": rfM{"type": "string"}}, requireProp(t, requireProps(t, requireMap(t, schemas[name])), "roles"), name)
	}
}

func Test_OpenAPI_ListsOfBytesInParameterContent(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Get("/users", listUsers)).AddParameter(RouteParameter{
			Name: "filter", In: ParamInQuery,
			Content: map[string]RouteMediaType{fiber.MIMEApplicationJSON: {Schema: byteListRequest{}}},
		}).Returns(fiber.StatusOK, byteListRequest{})
	})
	schemas := modelSchemas(t, spec)
	require.Equal(t, "string", requireProp(t, requireProps(t, requireMap(t, schemas["byteListRequest_parameter"])), "roles")["type"])
	require.Equal(t, "array", requireProp(t, requireProps(t, requireMap(t, schemas["byteListRequest"])), "roles")["type"], "the response is described after the parameter")
}

type locationTaggedFilter struct {
	Term  string     `query:"term"`
	Roles []byteRole `json:"roles"`
}

func Test_OpenAPI_ParameterContentKeepsFieldsOfOtherLocations(t *testing.T) {
	t.Parallel()
	// JSON reads a field tagged for another location in the content of a parameter, where no parameter describes it.
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/users", listUsers)).AddParameter(RouteParameter{
			Name: "filter", In: ParamInQuery,
			Content: map[string]RouteMediaType{fiber.MIMEApplicationJSON: {Schema: locationTaggedFilter{}}},
		}).Accepts(locationTaggedFilter{}).Returns(fiber.StatusOK, locationTaggedFilter{})
	})
	schemas := modelSchemas(t, spec)
	require.Contains(t, requireProps(t, requireMap(t, schemas["locationTaggedFilter"])), "Term")
	require.NotContains(t, requireProps(t, requireMap(t, schemas["locationTaggedFilter_request"])), "Term")
	parameter := requireProps(t, requireMap(t, schemas["locationTaggedFilter_parameter"]))
	require.Contains(t, parameter, "Term")
	require.Equal(t, "string", requireProp(t, parameter, "roles")["type"])
}

// byteRoles reads the names that byteRole cannot read itself.
type byteRoles []byteRole

func (r *byteRoles) UnmarshalJSON(data []byte) error {
	var names []string
	err := json.Unmarshal(data, &names)
	*r = make(byteRoles, len(names))
	return err //nolint:wrapcheck // the test only needs to know that it failed
}

type byteRolesRequest struct {
	Roles byteRoles `json:"roles"`
}

func Test_OpenAPI_ListsOfBytesWithTheirOwnDecoder(t *testing.T) {
	t.Parallel()
	require.NoError(t, json.Unmarshal([]byte(`{"roles":["admin"]}`), &byteRolesRequest{}))
	require.Error(t, json.Unmarshal([]byte(`{"roles":"AA=="}`), &byteRolesRequest{}))

	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/roles", listUsers)).Accepts(byteRolesRequest{}).Returns(fiber.StatusOK, byteRolesRequest{})
	})
	schemas := modelSchemas(t, spec)
	require.Equal(t, rfM{"roles": rfM{"type": "array", "items": rfM{"type": "string"}}}, requireProps(t, requireMap(t, schemas["byteRolesRequest"])))
	require.NotContains(t, schemas, "byteRolesRequest_request", "both directions have the same schema")
}

// byteListRecursiveRequest has a list with no last element type next to a list of bytes.
type byteListRecursiveRequest struct {
	Nodes recursiveNodes `json:"nodes"`
	Roles []byteRole     `json:"roles"`
}

func Test_OpenAPI_ListsOfBytesNextToARecursiveList(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/nodes", listUsers)).Accepts(byteListRecursiveRequest{}).Returns(fiber.StatusOK, byteListRecursiveRequest{})
		Doc(app.Post("/only-nodes", listUsers)).Accepts(recursiveBody{}).Returns(fiber.StatusOK, recursiveBody{})
	})
	schemas := modelSchemas(t, spec)
	nodes := rfM{"type": "array", "items": rfM{"type": "array"}}
	require.Equal(t, rfM{
		"nodes": nodes,
		"roles": rfM{"type": "array", "items": rfM{"type": "string"}},
	}, requireProps(t, requireMap(t, schemas["byteListRecursiveRequest"])))
	require.Equal(t, rfM{
		"nodes": nodes,
		"roles": rfM{"type": "string", "format": "byte"},
	}, requireProps(t, requireMap(t, schemas["byteListRecursiveRequest_request"])))
	require.Equal(t, rfM{"nodes": nodes}, requireProps(t, requireMap(t, schemas["recursiveBody"])))
	require.NotContains(t, schemas, "recursiveBody_request", "both directions have the same schema")
}

type validateStructure struct {
	Scores  map[string]int    `json:"scores" validate:"dive,keys,min=2,endkeys,gte=1"`
	Pointer *string           `json:"pointer" validate:"omitempty,min=3"`
	Extra   map[string]string `json:"extra"`
	Nick    string            `json:"nick,omitempty" validate:"omitempty,min=3,max=9"`
	Status  string            `json:"status" validate:"oneof='in progress' done"`
	Tags    []string          `json:"tags" validate:"required,min=1,dive,min=3,max=10"`
	Levels  []int             `json:"levels" validate:"dive,lte=100"`
	Roles   []string          `json:"roles" validate:"dive,oneof=a b"`
	Needed  []string          `json:"needed,omitempty" validate:"dive,required"`
	Hash    []byte            `json:"hash" validate:"required,len=32"`
	Blob    []byte            `json:"blob" validate:"min=1,max=16"`
	Blobs   [][]byte          `json:"blobs" validate:"dive,min=1,max=16"`
	BlobMap map[string][]byte `json:"blob_map" validate:"dive,eq=3"`
	Nicks   []*string         `json:"nicks" validate:"dive,omitempty,min=3"`
	Age     int               `json:"age,string" validate:"gte=18,lte=120"`
	Price   float64           `json:"price" openapi:"example:19.99,enum:0.3|1.1" validate:"min=0.7"`
}

func Test_SchemaOf_ValidateStructure(t *testing.T) {
	t.Parallel()
	schema := SchemaOf(validateStructure{})
	str := rfM{"type": "string"}
	require.Equal(t, rfM{
		// Rules before dive constrain the slice, rules after it the elements.
		"tags":   rfM{"type": "array", "minItems": int64(1), "items": rfM{"type": "string", "minLength": int64(3), "maxLength": int64(10)}},
		"levels": rfM{"type": "array", "items": rfM{"type": "integer", "maximum": int64(100)}},
		"roles":  rfM{"type": "array", "items": rfM{"type": "string", "enum": []any{"a", "b"}}},
		"needed": rfM{"type": "array", "items": str},
		// Key rules are skipped, value rules apply.
		"scores": rfM{"type": "object", "additionalProperties": rfM{"type": "integer", "minimum": int64(1)}},
		"extra":  rfM{"type": "object", "additionalProperties": str},
		// An empty value skips the rules after omitempty, but an upper bound holds for it; a non-nil pointer is validated.
		"nick":    rfM{"type": "string", "maxLength": int64(9)},
		"pointer": rfM{"type": "string", "minLength": int64(3)},
		// A quoted number is compared as a number, not a length; 32 bytes are 44 base64 characters.
		"age":  str,
		"hash": rfM{"type": "string", "format": "byte", "minLength": int64(44), "maxLength": int64(44)},
		"blob": rfM{"type": "string", "format": "byte", "minLength": int64(4), "maxLength": int64(24)},
		// Rules after dive treat a []byte or pointer element as the same rules treat such a field.
		"blobs":    rfM{"type": "array", "items": rfM{"type": "string", "format": "byte", "minLength": int64(4), "maxLength": int64(24)}},
		"blob_map": rfM{"type": "object", "additionalProperties": rfM{"type": "string", "format": "byte"}},
		"nicks":    rfM{"type": "array", "items": rfM{"type": "string", "minLength": int64(3)}},
		"status":   rfM{"type": "string", "enum": []any{"in progress", "done"}},
		"price":    rfM{"type": "number", "minimum": 0.7, "example": 19.99, "enum": []any{0.3, 1.1}},
	}, requireProps(t, schema))
	// Required after dive is about the elements, so needed stays optional.
	require.Equal(t, []string{"scores", "extra", "status", "tags", "levels", "roles", "hash", "blob", "blobs", "blob_map", "nicks", "age", "price"}, requireRequired(t, schema))
}

func Test_splitRuleParams(t *testing.T) {
	t.Parallel()
	for in, want := range map[string][]string{
		"a b":                       {"a", "b"},
		"'red green' 'blue yellow'": {"red green", "blue yellow"},
		"'in progress'  done":       {"in progress", "done"},
		"a'b'":                      {"ab"},
		"a\tb\nc\rd\fe":             {"a", "b", "c", "d", "e"},
		"a\vb":                      {"a\vb"},
	} {
		require.Equal(t, want, splitRuleParams(in), in)
	}
	require.Empty(t, splitRuleParams("  "))
}

type fileUploadForm struct {
	File  *multipart.FileHeader    `form:"file"`
	Many  *[]*multipart.FileHeader `form:"many"`
	Title string                   `form:"title"`
	Files []*multipart.FileHeader  `form:"files"`
}

func Test_SchemaOf_MultipartFileHeaderIsBinary(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Doc(app.Post("/up", listUsers)).Accepts(fileUploadForm{}, fiber.MIMEMultipartForm)
	schemas := modelSchemas(t, modelSpec(t, app))
	require.NotContains(t, schemas, "FileHeader_form", "no component for the file header")
	props := requireMap(t, requireMap(t, schemas["fileUploadForm_form"])["properties"])

	binary := rfM{"type": "string", "format": "binary"}
	require.Equal(t, binary, requireMap(t, props["file"]))
	require.Equal(t, rfM{"type": "array", "items": binary}, requireMap(t, props["files"]))
	require.Equal(t, "array", requireMap(t, props["many"])["type"])
}

// Test_parseJSONTag_EmptyNameSkipsTheProbe is sequential on purpose: testing.AllocsPerRun panics in a parallel test.
func Test_parseJSONTag_EmptyNameSkipsTheProbe(t *testing.T) {
	field := reflect.TypeFor[struct {
		V string `json:",omitempty"` //nolint:tagliatelle // the empty name is what this test is about
	}]().Field(0)

	info := parseJSONTag(&field, tagJSON)
	require.Empty(t, info.name)
	require.True(t, info.omitEmpty)
	require.InDelta(t, 0, testing.AllocsPerRun(50, func() { _ = parseJSONTag(&field, tagJSON) }), 0, "the encoding/json probe allocates")
}

func Test_PathParamSchema(t *testing.T) {
	t.Parallel()
	cases := []struct {
		expected map[string]any
		name     string
		raw      string
	}{
		{map[string]any{"type": "string"}, "no constraint", ""},
		{map[string]any{"type": "string"}, "only separators", ";;"},
		{map[string]any{"type": "string"}, "blank entry", "  "},
		{map[string]any{"type": "integer"}, "int", "int"},
		{map[string]any{"type": "integer"}, "case insensitive", "INT"},
		{map[string]any{"type": "boolean"}, "bool", "bool"},
		{map[string]any{"type": "number"}, "float", "float"},
		{map[string]any{"type": "string"}, "alpha carries no pattern", "alpha"},
		{map[string]any{"type": "string", "format": "uuid"}, "guid", "guid"},
		{map[string]any{"type": "string"}, "unknown constraint", "totallyMadeUp"},
		{map[string]any{"type": "string"}, "custom with args", "myConstraint(1,2)"},

		{map[string]any{"type": "string", "format": "date-time"}, "datetime rfc3339", "datetime(" + time.RFC3339 + ")"},
		{map[string]any{"type": "string", "format": "date-time"}, "datetime rfc3339 nano", "datetime(" + time.RFC3339Nano + ")"},
		{map[string]any{"type": "string", "format": "date"}, "datetime date only", "datetime(" + time.DateOnly + ")"},
		{map[string]any{"type": "string"}, "datetime time only has no offset", "datetime(" + time.TimeOnly + ")"},
		{map[string]any{"type": "string"}, "datetime custom layout", "datetime(2006/01/02)"},
		{map[string]any{"type": "string"}, "datetime without layout", "datetime"},

		{map[string]any{"type": "string", "pattern": "^[a-z]+$"}, "regex", "regex(^[a-z]+$)"},
		{map[string]any{"type": "string"}, "regex without pattern", "regex()"},
		{map[string]any{"type": "string"}, "regex needing a slash is not a segment pattern", `regex(\d+/x)`},
		{map[string]any{"type": "string"}, "regex bare", "regex"},

		{map[string]any{"type": "string", "minLength": 3}, "minLen", "minLen(3)"},
		{map[string]any{"type": "string", "minLength": 3}, "minLen lowercase alias", "minlen(3)"},
		{map[string]any{"type": "string", "maxLength": 9}, "maxLen", "maxLen(9)"},
		{map[string]any{"type": "string", "maxLength": 9}, "maxLen lowercase alias", "maxlen(9)"},
		{map[string]any{"type": "string", "minLength": 4, "maxLength": 4}, "len", "len(4)"},
		{map[string]any{"type": "string", "minLength": 2, "maxLength": 6}, "betweenLen", "betweenLen(2,6)"},
		{map[string]any{"type": "string", "minLength": 2, "maxLength": 6}, "betweenLen alias", "betweenlen(2,6)"},
		{map[string]any{"type": "string", "minLength": 2}, "betweenLen missing upper", "betweenLen(2)"},
		{map[string]any{"type": "string"}, "minLen without argument", "minLen"},
		{map[string]any{"type": "string"}, "minLen with non-numeric argument", "minLen(abc)"},
		{map[string]any{"type": "string", "minLength": 3}, "argument is trimmed", "minLen( 3 )"},

		{map[string]any{"type": "integer", "minimum": 5}, "min", "min(5)"},
		{map[string]any{"type": "integer", "maximum": 7}, "max", "max(7)"},
		{map[string]any{"type": "integer", "minimum": 1, "maximum": 10}, "range", "range(1,10)"},
		{map[string]any{"type": "integer", "minimum": -3}, "negative bound", "min(-3)"},

		{map[string]any{"type": "integer", "minimum": 5}, "chain type then bound", "int;min(5)"},
		{map[string]any{"type": "integer", "minimum": 5}, "chain bound then type", "min(5);int"},
		{map[string]any{"type": "string", "minLength": 2}, "conflicting type is ignored", "minLen(2);int"},
		{map[string]any{"type": "integer", "minimum": 9}, "largest lower bound wins", "min(1);min(9)"},
		{map[string]any{"type": "integer", "minimum": 9}, "largest lower bound wins in any order", "min(9);min(1)"},
		{map[string]any{"type": "integer", "maximum": 3}, "smallest upper bound wins", "max(9);max(3)"},
		{map[string]any{"type": "integer", "minimum": 4, "maximum": 10}, "range and bounds", "range(1,10);min(4);max(20)"},
		{map[string]any{"type": "string", "minLength": 2, "maxLength": 5}, "length bounds", "betweenLen(2,8);maxLen(5);minLen(1)"},
		{map[string]any{"type": "string", "minLength": 4, "maxLength": 4}, "len after minLen", "minLen(3);len(4)"},

		{map[string]any{"type": "string", "pattern": `a\;b`}, "escaped separator", `regex(a\;b)`},
		{map[string]any{"type": "integer", "minimum": 5}, "space before the arguments", "min (5)"},
		{map[string]any{"type": "string", "minLength": 2}, "space around a length name", " minLen (2)"},
		{map[string]any{"type": "string"}, "negative minLen restricts nothing", "minLen(-1)"},
		{map[string]any{"type": "string", "not": map[string]any{}}, "negative maxLen matches nothing", "maxLen(-1)"},
		{map[string]any{"type": "string", "not": map[string]any{}}, "negative len matches nothing", "len(-2)"},
		{map[string]any{"type": "string", "minLength": 1, "not": map[string]any{}}, "negative upper length", "betweenLen(1,-1)"},
		{map[string]any{"type": "string"}, "go inline flag", "regex((?i)^abc$)"},
		{map[string]any{"type": "string"}, "go flag group", "regex((?s:a.b))"},
		{map[string]any{"type": "string"}, "go named group", "regex((?P<x>a))"},
		{map[string]any{"type": "string"}, "go text anchors", `regex(\Aabc\z)`},
		{map[string]any{"type": "string"}, "go quoted literal", `regex(\Qa.b\E)`},
		{map[string]any{"type": "string"}, "posix class", "regex([[:alpha:]]+)"},
		{map[string]any{"type": "string"}, "one-letter unicode class", `regex(\pL+)`},
		{map[string]any{"type": "string", "pattern": `\p{L}+`}, "braced unicode class", `regex(\p{L}+)`},
		{map[string]any{"type": "string", "pattern": `\P{Nd}`}, "negated two-letter category", `regex(\P{Nd})`},
		{map[string]any{"type": "string"}, "unicode script name", `regex(\p{Greek}+)`},
		{map[string]any{"type": "string"}, "negated go class", `regex(\p{^L})`},
		{map[string]any{"type": "string"}, "unclosed class", `regex(\p{L)`},
		{map[string]any{"type": "string", "pattern": "(?:a|b)(?<n>c)(?=d)"}, "groups ecma shares", "regex((?:a|b)(?<n>c)(?=d))"},
		{map[string]any{"type": "string", "pattern": `\(?i\)`}, "escaped parenthesis is literal", `regex(\(?i\))`},
		{map[string]any{"type": "string", "pattern": `a\,b`}, "escaped argument separator", `regex(a\,b)`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.expected, pathParamSchema(tc.raw))
		})
	}
}

func Test_ScanConstraintSpan(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		pattern  string
		raw      string
		open     int
		wantNext int
	}{
		{"simple", "<int>rest", "int", 0, 5},
		{"empty span", "<>", "", 0, 2},
		{"inner angle bracket stays in the span", "<regex(^<a>$)>", "regex(^<a>$)", 0, 14},
		{"a terminator after the first close ends it", "<int>/rest>", "int", 0, 5},
		{"a class with '>' before the real close", "<regex(^[^>]+$)>?", "regex(^[^>]+$)", 0, 16},
		{"escaped close", `<regex(a\>b)>`, `regex(a\>b)`, 0, 13},
		{"unterminated runs to end", "<int", "int", 0, 4},
		{"offset start", "x<bool>", "bool", 1, 7},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw, next := scanConstraintSpan(tc.pattern, tc.open)
			require.Equal(t, tc.raw, raw)
			require.Equal(t, tc.wantNext, next)
		})
	}
}

func Test_SplitNonEscaped(t *testing.T) {
	t.Parallel()
	for in, want := range map[string][]string{"a;b;c": {"a", "b", "c"}, `a\;b`: {`a\;b`}, "": {""}, ";a": {"", "a"}, "a;": {"a", ""}} {
		require.Equal(t, want, splitNonEscaped(in, ';'), in)
	}
}

func Test_SplitConstraintEntry(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]parsedConstraint{
		"int":           {name: "int"},
		"range(1,10)":   {name: "range", args: []string{"1", "10"}},
		"regex((a|b)+)": {name: "regex", args: []string{"(a|b)+"}},
		"odd)name":      {name: "odd)name"},
		"  int  ":       {name: "int"},
	} {
		require.Equal(t, want, splitConstraintEntry(in), in)
	}
}

func Test_IsPlainJSONTagName(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"name", "a b", "a-b_c.d", "field2", "Ünïcøde"} {
		require.True(t, isPlainJSONTagName(name), name)
	}
	require.False(t, isPlainJSONTagName(""))
	for _, name := range []string{`a\b`, `a"b`, "a'b", "a`b", "a\tb"} {
		require.Falsef(t, isPlainJSONTagName(name), "%q should take the probe path", name)
		require.Equalf(t, wireNameFor(t, name), effectiveJSONTagName(name), "probe disagrees with encoding/json for tag %q", name)
	}
}

// wireNameFor returns the key encoding/json writes for a field tagged with name, or "" for the Go field name.
func wireNameFor(t *testing.T, name string) string {
	t.Helper()
	typ := reflect.StructOf([]reflect.StructField{{Name: "Probe", Type: reflect.TypeFor[string](), Tag: reflect.StructTag("json:" + strconv.Quote(name))}})
	encoded, err := json.Marshal(reflect.New(typ).Elem().Interface())
	require.NoError(t, err)
	var decoded map[string]string
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	for key := range decoded {
		if key != "Probe" {
			return key
		}
	}
	return ""
}

type nestedLocationNamed struct {
	Page int `query:"page"`
}

type nestedLocationOuter struct {
	Items []struct {
		Name string `json:"name"`
		Page int    `query:"page"`
	} `json:"items"`
}

type nestedLocationHolder struct {
	Items []nestedLocationNamed `json:"items"`
}

type hiddenLocation struct {
	Name   string `json:"name"`
	Secret string `json:"-" query:"secret"`
	hidden string `query:"hidden"` //nolint:unused,revive // an unexported field is not in the schema
}

type customLocation struct {
	Page int `query:"page"`
}

func (customLocation) OpenAPISchema() map[string]any { return map[string]any{"type": "string"} }

type customHolder struct {
	Inner customLocation `json:"inner"`
}

func Test_OpenAPI_LocationOnlyFieldsAreFoundInNestedStructs(t *testing.T) {
	t.Parallel()
	reg := newSchemaRegistry(&Config{}, dialect{})
	require.True(t, reg.hasLocationOnlyFields(reflect.TypeFor[nestedLocationOuter]()))
	require.True(t, reg.hasLocationOnlyFields(reflect.TypeFor[nestedLocationHolder]()), "it references a named struct's request component")
	require.False(t, reg.hasLocationOnlyFields(reflect.TypeFor[userResponse]()))
	require.False(t, reg.hasLocationOnlyFields(reflect.TypeFor[hiddenLocation]()), "a field the schema leaves out does not count")
	require.False(t, reg.hasLocationOnlyFields(reflect.TypeFor[customHolder]()))
}

type bodyOrQuery struct {
	Value string `json:"value" query:"v"`
}

func Test_OpenAPI_LocationOnlyFieldsDependOnTheBodyTag(t *testing.T) {
	t.Parallel()
	reg := newSchemaRegistry(&Config{}, dialect{})
	require.False(t, reg.hasLocationOnlyFields(reflect.TypeFor[bodyOrQuery]()), "a JSON body binds the json-tagged field")
	reg.tag = tagForm
	require.True(t, reg.hasLocationOnlyFields(reflect.TypeFor[bodyOrQuery]()), "a form body does not, so the field is a parameter")

	app := fiber.New()
	Doc(app.Post("/json", listUsers)).Accepts(bodyOrQuery{}).Returns(fiber.StatusOK, bodyOrQuery{})
	Doc(app.Post("/form", listUsers)).Accepts(bodyOrQuery{}, fiber.MIMEApplicationForm)
	schemas := modelSchemas(t, modelSpec(t, app))
	require.NotContains(t, schemas, "bodyOrQuery_request", "as JSON the body matches the response")
	require.NotContains(t, requireMap(t, requireMap(t, schemas["bodyOrQuery_form_request"])["properties"]), "value")
}

func Test_OpenAPI_RequestComponentsAreEmittedOnlyWhenTheyDiffer(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Doc(app.Post("/a", listUsers)).Accepts(nestedLocationHolder{}).Returns(fiber.StatusOK, nestedLocationHolder{})
	Doc(app.Post("/b", listUsers)).Accepts(hiddenLocation{}).Returns(fiber.StatusOK, hiddenLocation{})
	Doc(app.Post("/c", listUsers)).Accepts(userRequest{}).Returns(fiber.StatusOK, userRequest{})
	schemas := modelSchemas(t, modelSpec(t, app))
	require.Contains(t, schemas, "nestedLocationHolder")
	holder := requireMap(t, schemas["nestedLocationHolder_request"])
	items := requireMap(t, requireMap(t, holder["properties"])["items"])
	require.Equal(t, componentRef("nestedLocationNamed_request"), items["items"], "the parent of a request component is one too")
	require.NotContains(t, requireMap(t, requireMap(t, schemas["nestedLocationNamed_request"])["properties"]), "page")
	require.NotContains(t, schemas, "hiddenLocation_request")
	require.Contains(t, schemas, "userRequest_request", "a type with a query field differs as a body")
}

type directiveModel struct {
	//nolint:revive // struct-tag: a tag on the blank field is how a struct describes itself
	_       struct{} `openapi:"title:A directive model,description:Every directive,x-model:7,example:{\"qty\":4}"`
	Status  string   `json:"status" openapi:"default:open,enum:open|closed,pattern:^[a-z]+$,title:Status,x-order:1,x-group:main"`
	Comment string   `json:"comment,omitempty" openapi:"x-flags:[1,2],x-ok:true"`
	Tags    []string `json:"tags" openapi:"uniqueItems"`
	Qty     int      `json:"qty" openapi:"multipleOf:5,nullable"`
	Price   float64  `json:"price" openapi:"default:9.5"`
}

func Test_OpenAPI_TagDirectivesBeyondTheBasics(t *testing.T) {
	t.Parallel()
	schema := SchemaOf(directiveModel{})
	require.Equal(t, "A directive model", schema["title"])
	require.Equal(t, "Every directive", schema["description"])
	require.InDelta(t, 7, schema["x-model"], 0)
	require.Equal(t, map[string]any{"qty": float64(4)}, schema["example"], "an example on the blank field is JSON and replaces the assembled one")

	require.Equal(t, rfM{
		"status":  rfM{"type": "string", "default": "open", "enum": []any{"open", "closed"}, "pattern": "^[a-z]+$", "title": "Status", "x-group": "main", "x-order": 1.0},
		"comment": rfM{"type": "string", "x-flags": []any{1.0, 2.0}, "x-ok": true},
		"tags":    rfM{"type": "array", "items": rfM{"type": "string"}, "uniqueItems": true},
		"qty":     rfM{"type": "integer", "multipleOf": 5.0},
		"price":   rfM{"type": "number", "default": 9.5},
	}, requireProps(t, schema))
}

type jsonValuePoint struct {
	X int `json:"x"`
}

type jsonValueModel struct {
	Nums    *[]int         `json:"nums" openapi:"example:[1,2]"`
	Counts  map[string]int `json:"counts" openapi:"example:{\"a\":1}"`
	Mixed   map[string]int `json:"mixed" openapi:"example:[1]"`
	Text    string         `json:"text" openapi:"example:[1]"`
	Tags    []string       `json:"tags" openapi:"example:[\"a\",\"b\"],default:[]"`
	Words   []string       `json:"words" openapi:"example:a|b"`
	Null    []string       `json:"null" openapi:"example:null"`
	Point   jsonValuePoint `json:"point" openapi:"example:{\"x\":3},default:{\"x\":0}"`
	Decimal decimal        `json:"decimal" openapi:"example:7.25"`
	Self    customLocation `json:"self" openapi:"example:{},default:{}"`
}

func Test_OpenAPI_ExampleAndDefaultOfListsAndObjects(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Doc(app.Post("/a", listUsers)).Accepts(jsonValueModel{}).Returns(fiber.StatusOK, jsonValueModel{})
	component := requireMap(t, modelSchemas(t, modelSpec(t, app))["jsonValueModel"])
	for name, schema := range map[string]map[string]any{"SchemaOf": SchemaOf(jsonValueModel{}), "component": component} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			props := requireMap(t, schema["properties"])
			requireValue := func(want, field, keyword string) {
				got, err := json.Marshal(requireProp(t, props, field)[keyword])
				require.NoError(t, err)
				require.JSONEq(t, want, string(got), "%s of %s", keyword, field)
			}
			for field, want := range map[string]string{
				"tags": `["a","b"]`, "nums": `[1,2]`, "counts": `{"a":1}`, "point": `{"x":3}`,
				"words": `"a|b"`, "null": `"null"`, "mixed": `"[1]"`, "text": `"[1]"`, "decimal": `"7.25"`, "self": `"{}"`,
			} {
				requireValue(want, field, "example")
			}
			requireValue(`[]`, "tags", "default")
			requireValue(`{"x":0}`, "point", "default")
			requireValue(`"{}"`, "self", "default")
		})
	}
}

func Test_OpenAPI_ExampleKeepsTheDigitsOfANumber(t *testing.T) {
	t.Parallel()
	type model struct {
		ByName map[string]int64 `json:"by_name" openapi:"example:{\"a\":9007199254740993}"`
		IDs    []int64          `json:"ids" openapi:"example:[9007199254740993]"`
	}
	app := fiber.New()
	Doc(app.Post("/a", listUsers)).Accepts(model{})
	spec, err := Generate(app)
	require.NoError(t, err)
	require.Contains(t, string(spec), `"example":{"a":9007199254740993}`)
	require.Contains(t, string(spec), `"example":[9007199254740993]`)
}

type jsonValueCents struct{ amount *int }

// OpenAPISchema fails for the zero value, so it must not be called for a type Config.TypeSchemas gives a schema.
func (c jsonValueCents) OpenAPISchema() map[string]any {
	return map[string]any{"type": "integer", "minimum": *c.amount}
}

type jsonValueNode struct {
	Next *jsonValueNode `json:"next" openapi:"example:{\"next\":null}"`
}

func Test_OpenAPI_ExampleAndDefaultFollowTheReference(t *testing.T) {
	t.Parallel()
	type price struct {
		Price jsonValueCents `json:"price" openapi:"example:12,default:{\"x\":0}"`
	}
	object := map[string]any{"x": float64(0)}
	ref := map[string]any{"$ref": "#/components/schemas/Price"}
	for _, tc := range []struct {
		schema      any
		example     any
		defaultWant any
		components  map[string]any
		name        string
	}{
		{name: "type with a schema of its own", schema: customLocation{}, example: "12", defaultWant: `{"x":0}`},
		{name: "struct", schema: jsonValuePoint{}, example: "12", defaultWant: object},
		{name: "inline", schema: map[string]any{"type": "string"}, example: "12", defaultWant: `{"x":0}`},
		{name: "string component", schema: ref, components: map[string]any{"Price": map[string]any{"type": "string"}}, example: "12", defaultWant: `{"x":0}`},
		{name: "integer component", schema: ref, components: map[string]any{"Price": map[string]string{"type": "integer"}}, example: float64(12), defaultWant: `{"x":0}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := Config{
				TypeSchemas: map[reflect.Type]any{reflect.TypeFor[jsonValueCents](): tc.schema},
				Components:  map[string]any{"schemas": tc.components},
			}
			app := fiber.New()
			Doc(app.Post("/a", listUsers)).Accepts(price{})
			prop := requireProp(t, requireProps(t, requireMap(t, modelSchemas(t, modelSpec(t, app, cfg))["price"])), "price")
			require.Equal(t, tc.example, prop["example"])
			require.Equal(t, tc.defaultWant, prop["default"])
		})
	}
}

type jsonValueTypedRef int64

func (jsonValueTypedRef) OpenAPISchema() map[string]any {
	return map[string]any{"$ref": "common.yaml#/Money", "type": "integer"}
}

func Test_OpenAPI_ExampleFollowsATypeNextToTheReference(t *testing.T) {
	t.Parallel()
	type order struct {
		Price jsonValueCents    `json:"price" openapi:"example:12,default:0"`
		Total jsonValueTypedRef `json:"total" openapi:"example:12,default:0"`
	}
	for name, ref := range map[string]string{
		"another document":         "common.yaml#/Money",
		"component with two types": "#/components/schemas/Money",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := Config{
				TypeSchemas: map[reflect.Type]any{reflect.TypeFor[jsonValueCents](): map[string]any{"$ref": ref, "type": "integer"}},
				Components:  map[string]any{"schemas": map[string]any{"Money": map[string]any{"type": []string{"integer", "null"}}}},
			}
			app := fiber.New()
			Doc(app.Post("/a", listUsers)).Accepts(order{})
			props := requireProps(t, requireMap(t, modelSchemas(t, modelSpec(t, app, cfg))["order"]))
			for _, field := range []string{"price", "total"} {
				prop := requireProp(t, props, field)
				require.InDelta(t, 12, prop["example"], 0, field)
				require.InDelta(t, 0, prop["default"], 0, field)
			}
		})
	}
}

func Test_OpenAPI_ExampleOfARecursiveStruct(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Doc(app.Post("/a", listUsers)).Accepts(jsonValueNode{})
	props := requireProps(t, requireMap(t, modelSchemas(t, modelSpec(t, app))["jsonValueNode"]))
	require.Equal(t, map[string]any{"next": nil}, requireProp(t, props, "next")["example"])
}

func Test_OpenAPI_NullableTagIsSpelledPerVersion(t *testing.T) {
	t.Parallel()
	qty := func(version string) map[string]any {
		spec := rfSpec(t, func(app *fiber.App) { Doc(app.Get("/a", listUsers)).Returns(fiber.StatusOK, directiveModel{}) }, Config{OpenAPIVersion: version})
		return requireMap(t, requireMap(t, requireMap(t, modelSchemas(t, spec)["directiveModel"])["properties"])["qty"])
	}
	require.Equal(t, []any{"integer", "null"}, qty("3.1.0")["type"])
	require.Equal(t, map[string]any{"type": "integer", "nullable": true, "multipleOf": float64(5)}, qty("3.0.3"))
}

type duration struct{ time.Duration }

type decimal struct{ _ int64 }

func (decimal) OpenAPISchema() map[string]any {
	return map[string]any{"type": "string", "pattern": `^-?\d+(\.\d+)?$`, "example": "12.50"}
}

type node struct {
	Next *node  `json:"next"`
	Kind string `json:"kind"`
}

func (*node) OpenAPISchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"next": &node{}, "kind": map[string]any{"type": "string"}}}
}

type invoice struct {
	At    time.Time `json:"at"`
	Head  node      `json:"head"`
	Total decimal   `json:"total"`
	Wait  duration  `json:"wait"`
}

func Test_OpenAPI_TypesDescribeThemselves(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) { Doc(app.Get("/invoices", listUsers)).Returns(fiber.StatusOK, invoice{}) }, Config{TypeSchemas: map[reflect.Type]any{
		reflect.TypeFor[duration]():  map[string]any{"type": "integer", "format": "int64", "description": "nanoseconds"},
		reflect.TypeFor[time.Time](): map[string]any{"type": "string", "format": "date"},
	}})
	schemas := modelSchemas(t, spec)
	require.Contains(t, schemas, "decimal", "a provider's struct is a component")
	require.Equal(t, "string", requireMap(t, schemas["decimal"])["type"])
	require.NotContains(t, schemas, "duration", "a configured type is inline")

	props := requireMap(t, requireMap(t, schemas["invoice"])["properties"])
	require.Equal(t, map[string]any{"$ref": "#/components/schemas/decimal"}, props["total"])
	require.Equal(t, "nanoseconds", requireMap(t, props["wait"])["description"])
	require.Equal(t, "date", requireMap(t, props["at"])["format"], "a configured type wins over the built-in one")
	require.Equal(t, map[string]any{"$ref": "#/components/schemas/node"}, props["head"])

	next := requireMap(t, requireMap(t, schemas["node"])["properties"])["next"]
	require.Equal(t, map[string]any{"$ref": "#/components/schemas/node"}, next, "a type that mentions itself terminates")

	require.Panics(t, func() { New(Config{TypeSchemas: map[reflect.Type]any{nil: map[string]any{}}}) })
	require.NotPanics(t, func() { New(Config{TypeSchemas: map[reflect.Type]any{reflect.TypeFor[duration](): cat{}}}) })
}

func Test_OpenAPI_TypeSchemasAcceptReflectTypes(t *testing.T) {
	t.Parallel()
	specOf := func(schemaOf func(cat, dog any) any, cat, dog any) map[string]any {
		cfg := Config{TypeSchemas: map[reflect.Type]any{reflect.TypeFor[duration](): schemaOf(cat, dog)}}
		return rfSpec(t, func(app *fiber.App) { Doc(app.Get("/invoices", listUsers)).Returns(fiber.StatusOK, invoice{}) }, cfg)
	}
	for name, schemaOf := range map[string]func(cat, dog any) any{
		"the schema itself": func(cat, _ any) any { return cat },
		"items":             func(cat, _ any) any { return map[string]any{"type": "array", "items": cat} },
		"properties":        func(cat, _ any) any { return map[string]any{"properties": map[string]any{"pet": cat}} },
		"oneOf and discriminator mapping": func(cat, dog any) any {
			return WithDiscriminator(OneOf(cat, dog), "kind", map[string]any{"cat": cat, "dog": dog})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			want := specOf(schemaOf, cat{}, dog{})
			require.Contains(t, modelSchemas(t, want), "cat")
			require.Equal(t, want, specOf(schemaOf, reflect.TypeFor[cat](), reflect.TypeFor[dog]()))
		})
	}
}

func Test_OpenAPI_SchemaOfUsesTheProvider(t *testing.T) {
	t.Parallel()
	require.Equal(t, "string", SchemaOf(decimal{})["type"])
	require.Equal(t, "string", SchemaOf(&decimal{})["type"])
	list := SchemaOf([]decimal{})
	require.Equal(t, "array", list["type"])
	require.Equal(t, "string", requireMap(t, list["items"])["type"])
	require.NotPanics(t, func() { SchemaOf(node{}) }, "a self-referencing provider ends")
}

type cat struct {
	Kind  string `json:"kind"`
	Lives int    `json:"lives"`
}

type dog struct {
	Kind string `json:"kind"`
	Bark bool   `json:"bark"`
}

type pet struct{}

func (pet) OpenAPISchema() map[string]any {
	return WithDiscriminator(OneOf(cat{}, &dog{}), "kind", map[string]any{"cat": cat{}, "dog": dog{}, "text": "#/components/schemas/cat"})
}

type household struct {
	Main pet   `json:"main"`
	Pets []pet `json:"pets"`
}

func Test_OpenAPI_OneOfWithADiscriminator(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"3.0.3", "3.1.0", "3.2.0"} {
		schemas := modelSchemas(t, rfSpec(t, func(app *fiber.App) { Doc(app.Post("/homes", listUsers)).Accepts(household{}) }, Config{OpenAPIVersion: version}))
		require.Contains(t, schemas, "cat", version)
		require.Contains(t, schemas, "dog", version)

		got := requireMap(t, schemas["pet"])
		require.Equal(t, []any{
			map[string]any{"$ref": "#/components/schemas/cat"},
			map[string]any{"$ref": "#/components/schemas/dog"},
		}, got["oneOf"], version)
		discriminator := requireMap(t, got["discriminator"])
		require.Equal(t, "kind", discriminator["propertyName"])
		require.Equal(t, map[string]any{
			"cat":  "#/components/schemas/cat",
			"dog":  "#/components/schemas/dog",
			"text": "#/components/schemas/cat",
		}, discriminator["mapping"], version)
	}

	inline := SchemaOf(pet{})
	oneOf := requireSlice(t, inline["oneOf"])
	require.Len(t, oneOf, 2)
	require.Equal(t, "object", requireMap(t, oneOf[0])["type"], "SchemaOf inlines the models")
	require.Equal(t, map[string]any{"text": "#/components/schemas/cat"}, requireMap(t, inline["discriminator"])["mapping"], "only a reference can be named without a registry")
}

func Test_OpenAPI_CompositionBuilders(t *testing.T) {
	t.Parallel()
	require.Equal(t, []any{cat{}, dog{}}, AnyOf(cat{}, dog{})["anyOf"])
	require.Equal(t, []any{cat{}}, AllOf(cat{})["allOf"])
	base := map[string]any{"description": "kept"}
	got := WithDiscriminator(base, "kind", nil)
	require.NotContains(t, base, "discriminator", "the input is left alone")
	require.Equal(t, map[string]any{"propertyName": "kind"}, got["discriminator"])
	require.Equal(t, "kept", got["description"])
	require.Contains(t, WithDiscriminator(nil, "kind", nil), "discriminator")
}

func Test_OpenAPI_SchemaNameHook(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Get("/a", listUsers)).Returns(fiber.StatusOK, cat{})
		Doc(app.Get("/b", listUsers)).Returns(fiber.StatusOK, dog{})
		Doc(app.Get("/c", listUsers)).Returns(fiber.StatusOK, directiveModel{})
	}, Config{SchemaName: func(typ reflect.Type) string {
		switch typ {
		case reflect.TypeFor[cat](), reflect.TypeFor[dog]():
			return "pets/animal v1" // sanitized, and the second type with the name is numbered
		default:
			return ""
		}
	}})
	require.ElementsMatch(t, []string{"pets_animal_v1", "pets_animal_v1_2", "directiveModel"}, rfKeys(modelSchemas(t, spec)), "an empty name keeps the default")
}

type xmlItem struct {
	Name string `xml:"name"`
}

type xmlPet struct {
	XMLName xml.Name  `xml:"pet"`
	Name    string    `xml:"name"`
	Nick    string    `xml:"nick,omitempty"`
	Skip    string    `xml:"-"`
	Extra   string    `xml:",any"`
	Hidden  string    `xml:",comment"`
	JSONOne string    `json:"json_one" xml:"-"`
	Items   []xmlItem `xml:"items>item"`
	Notes   []string  `xml:"note"`
	ID      int       `xml:"id,attr"`
}

func Test_OpenAPI_XMLTagsDescribeXMLBodies(t *testing.T) {
	t.Parallel()
	schemas := modelSchemas(t, rfSpec(t, func(app *fiber.App) {
		Doc(app.Get("/pets", listUsers)).Returns(fiber.StatusOK, xmlPet{}, fiber.MIMEApplicationXML)
		Doc(app.Get("/json-pets", listUsers)).Returns(fiber.StatusOK, xmlPet{})
	}))
	xmlSchema := requireMap(t, schemas["xmlPet_xml"])
	require.Equal(t, map[string]any{"name": "pet"}, xmlSchema["xml"])
	props := requireMap(t, xmlSchema["properties"])
	require.Equal(t, map[string]any{"attribute": true}, requireMap(t, props["id"])["xml"])
	// A skipped field, a catch-all, a comment and a field only JSON names are not elements.
	require.ElementsMatch(t, []string{"id", "name", "nick", "items", "note"}, rfKeys(props))
	items := requireMap(t, props["items"])
	require.Equal(t, map[string]any{"wrapped": true}, items["xml"])
	item := requireMap(t, items["items"])
	require.Equal(t, "#/components/schemas/xmlItem_xml", item["$ref"])
	require.Equal(t, map[string]any{"name": "item"}, item["xml"])
	require.ElementsMatch(t, []any{"id", "name", "items", "note"}, xmlSchema["required"], "omitempty is optional, the rest is always written")

	jsonSchema := requireMap(t, schemas["xmlPet"])
	require.NotContains(t, jsonSchema, "xml", "a JSON body reads json tags")
	require.Contains(t, requireMap(t, jsonSchema["properties"]), "json_one")
}

func Test_OpenAPI_XMLMediaTypes(t *testing.T) {
	t.Parallel()
	for mediaType, want := range map[string]bool{
		"application/xml":                   true,
		"text/xml; charset=utf-8":           true,
		"application/atom+xml":              true,
		"image/svg+xml":                     true,
		"application/json":                  false,
		"application/x-www-form-urlencoded": false,
		"+xml":                              false,
	} {
		require.Equal(t, want, isXMLMediaType(mediaType), mediaType)
	}
}

type validated struct {
	Handle   string   `json:"handle" validate:"alphanum,startswith=u_"`
	Word     string   `json:"word" validate:"alpha,endswith=ing,contains=in"`
	Code     string   `json:"code" validate:"numeric"`
	Hex      string   `json:"hex" validate:"hexcolor"`
	Phone    string   `json:"phone" validate:"e164"`
	Text     string   `json:"text" validate:"ascii"`
	Token    string   `json:"token" validate:"jwt"`
	Kind     string   `json:"kind" validate:"eq=a.b"`
	Banned   string   `json:"banned" validate:"ne=root"`
	Optional string   `json:"optional,omitempty" validate:"omitempty,alpha,eq=x,startswith=a"`
	OptASCII string   `json:"opt_ascii,omitempty" validate:"omitempty,ascii"`
	Labels   []string `json:"labels" validate:"unique,eq=2"`
	People   []string `json:"people" validate:"unique=Name"`
	Raw      []byte   `json:"raw" validate:"eq=3"`
	RawNE    []byte   `json:"raw_ne" validate:"ne=3"`
	RawOneOf []byte   `json:"raw_oneof" validate:"oneof=foo bar"`
	Level    int      `json:"level" validate:"eq=3"`
	NotZero  int      `json:"not_zero" validate:"ne=0"`
	Port     int      `json:"port" validate:"port"`
	OptPort  int      `json:"opt_port,omitempty" validate:"omitempty,port"`
	Quoted   int      `json:"quoted,string" validate:"eq=4"`
	QuotedNE int      `json:"quoted_ne,string" validate:"ne=4"`
	QuotedIn int      `json:"quoted_in,string" validate:"oneof=1 2"`
	Flag     bool     `json:"flag" validate:"eq=true"`
}

func Test_OpenAPI_MoreValidateRules(t *testing.T) {
	t.Parallel()
	str, list := rfM{"type": "string"}, rfM{"type": "array", "items": rfM{"type": "string"}}
	pattern := func(p string) rfM { return rfM{"type": "string", "pattern": p} }
	require.Equal(t, rfM{
		"handle":   pattern(`^[a-zA-Z0-9]+$`), // the first pattern rule keeps the pattern
		"word":     pattern(`^[a-zA-Z]+$`),
		"code":     pattern(`^[-+]?[0-9]+(?:\.[0-9]+)?$`),
		"hex":      pattern(`^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$`),
		"phone":    pattern(`^\+?[1-9]\d{7,14}$`),
		"text":     pattern("^[\\x00-\\x7F]*$"),
		"token":    pattern(`^[A-Za-z0-9-_]+\.[A-Za-z0-9-_]+\.[A-Za-z0-9-_]*$`),
		"kind":     rfM{"type": "string", "enum": []any{"a.b"}},
		"banned":   rfM{"type": "string", "not": rfM{"enum": []any{"root"}}},
		"level":    rfM{"type": "integer", "enum": []any{int64(3)}},
		"not_zero": rfM{"type": "integer", "not": rfM{"enum": []any{int64(0)}}},
		"flag":     rfM{"type": "boolean", "enum": []any{true}},
		"port":     rfM{"type": "integer", "minimum": 1, "maximum": 65535},
		// eq on a list is its length; unique by a field cannot be expressed.
		"labels": rfM{"type": "array", "items": str, "uniqueItems": true, "minItems": int64(2), "maxItems": int64(2)},
		"people": list,
		// omitempty lets an empty value through, which these rules refuse, but ascii accepts the empty string.
		"optional":  str,
		"opt_port":  rfM{"type": "integer"},
		"opt_ascii": pattern("^[\\x00-\\x7F]*$"),
		// A quoted number is compared as a number.
		"quoted":    str,
		"quoted_ne": str,
		"quoted_in": str,
		"raw":       rfM{"type": "string", "format": "byte"},
		"raw_ne":    rfM{"type": "string", "format": "byte"},
		"raw_oneof": rfM{"type": "string", "format": "byte"},
	}, requireProps(t, SchemaOf(validated{})))
}

// validateSyntax uses the parts of the validator's tag syntax that are not a rule: "|" between alternatives, and the
// escapes 0x2C and 0x7C for a comma and a pipe in a parameter.
type validateSyntax struct {
	Color  string   `json:"color" validate:"eq=red|eq=blue"`
	Colors []string `json:"colors" validate:"min=1,dive,eq=red|eq=blue"`
	Kind   string   `json:"kind" validate:"oneof=a b|eq=c"`
	Name   string   `json:"name" validate:"max=9,startswith=a|startswith=b"`
	Other  string   `json:"other" validate:"ne=x|len=3"`
	Comma  string   `json:"comma" validate:"eq=a0x2Cb"`
	Pipe   string   `json:"pipe" validate:"contains=0x7C"`
	List   []string `json:"list" validate:"dive,oneof=a0x7Cb 'c0x2C d'"`
	Size   int      `json:"size" validate:"eq=0|min=5"`
	Padded int      `json:"padded" validate:"oneof=01 +3 -0 4"`
}

func Test_SchemaOf_ValidateDuration(t *testing.T) {
	t.Parallel()
	type model struct {
		Fixed  time.Duration `json:"fixed" validate:"eq=1s"`
		Not    time.Duration `json:"not" validate:"ne=0s"`
		Within time.Duration `json:"within" validate:"min=1s,max=1m"`
		Number time.Duration `json:"number" validate:"min=5"`
		Zero   time.Duration `json:"zero" validate:"omitempty,min=0s,ne=0s"`
		Above  time.Duration `json:"above" validate:"omitempty,min=1s"`
	}
	require.Equal(t, map[string]any{
		"fixed":  map[string]any{"type": "integer", "enum": []any{int64(time.Second)}},
		"not":    map[string]any{"type": "integer", "not": map[string]any{"enum": []any{int64(0)}}},
		"within": map[string]any{"type": "integer", "minimum": int64(time.Second), "maximum": int64(time.Minute)},
		"number": map[string]any{"type": "integer", "minimum": int64(5)},
		"zero":   map[string]any{"type": "integer", "minimum": int64(0)},
		"above":  map[string]any{"type": "integer"},
	}, SchemaOf(model{})["properties"])
}

func Test_SchemaOf_ValidateSeveralNe(t *testing.T) {
	t.Parallel()
	type model struct {
		Name string `json:"name" validate:"ne=root,ne=admin"`
		Port int    `json:"port" validate:"ne=0,ne=22"`
	}
	require.Equal(t, map[string]any{
		"name": map[string]any{"type": "string", "not": map[string]any{"enum": []any{"root", "admin"}}},
		"port": map[string]any{"type": "integer", "not": map[string]any{"enum": []any{int64(0), int64(22)}}},
	}, SchemaOf(model{})["properties"])
}

func Test_SchemaOf_ValidateNeOfTheZeroValueAfterOmitempty(t *testing.T) {
	t.Parallel()
	type model struct {
		Pointer *int        `json:"pointer" validate:"omitempty,ne=0"`
		Number  json.Number `json:"number" validate:"omitempty,ne=0"`
		Numbers json.Number `json:"numbers" validate:"omitempty,ne=,ne=0,ne=22"`
		Name    string      `json:"name" validate:"omitempty,ne=,ne=0"`
		Port    int         `json:"port" validate:"omitempty,ne=0,ne=22"`
		Reverse int         `json:"reverse" validate:"omitempty,ne=22,ne=0"`
		Single  int         `json:"single" validate:"omitempty,ne=0"`
		Before  int         `json:"before" validate:"ne=0,omitempty"`
		Ratio   float64     `json:"ratio" validate:"omitempty,ne=0"`
		Flag    bool        `json:"flag" validate:"omitempty,ne=false"`
	}
	require.Equal(t, map[string]any{
		"port":    map[string]any{"type": "integer", "not": map[string]any{"enum": []any{int64(22)}}},
		"reverse": map[string]any{"type": "integer", "not": map[string]any{"enum": []any{int64(22)}}},
		"single":  map[string]any{"type": "integer"},
		"before":  map[string]any{"type": "integer", "not": map[string]any{"enum": []any{int64(0)}}},
		"pointer": map[string]any{"type": "integer", "not": map[string]any{"enum": []any{int64(0)}}},
		"number":  map[string]any{"type": "number", "not": map[string]any{"enum": []any{float64(0)}}},
		"numbers": map[string]any{"type": "number", "not": map[string]any{"enum": []any{float64(0), float64(22)}}},
		"name":    map[string]any{"type": "string", "not": map[string]any{"enum": []any{"0"}}},
		"ratio":   map[string]any{"type": "number"},
		"flag":    map[string]any{"type": "boolean"},
	}, SchemaOf(model{})["properties"])
}

func Test_OpenAPI_ValidateNeKeepsTheNotOfTypeSchemas(t *testing.T) {
	t.Parallel()
	type name string
	type notModel struct {
		Name name `json:"name" validate:"ne=root,ne=admin"`
	}
	custom := map[string]any{"enum": []any{"a", "bb"}, "minLength": 2}
	spec := rfSpec(t, func(app *fiber.App) { Doc(app.Post("/c", listUsers)).Accepts(notModel{}) },
		Config{TypeSchemas: map[reflect.Type]any{reflect.TypeFor[name](): map[string]any{"type": "string", "not": custom}}})
	property := requireMap(t, requireMap(t, requireMap(t, modelSchemas(t, spec)["notModel"])["properties"])["name"])
	require.Equal(t, map[string]any{"type": "string", "anyOf": []any{
		map[string]any{"type": "string", "anyOf": []any{
			map[string]any{"enum": []any{"a", "bb"}, "minLength": float64(2)},
			map[string]any{"enum": []any{"root"}},
		}},
		map[string]any{"enum": []any{"admin"}},
	}}, property["not"])
}

func Test_OpenAPI_ValidateNeOfListItemsWithoutGoType(t *testing.T) {
	t.Parallel()
	type list struct{ N int }
	type listModel struct {
		List list `json:"list" validate:"dive,omitempty,ne=0,ne=22"`
	}
	spec := rfSpec(t, func(app *fiber.App) { Doc(app.Post("/c", listUsers)).Accepts(listModel{}) },
		Config{TypeSchemas: map[reflect.Type]any{reflect.TypeFor[list](): map[string]any{
			"type": "array", "items": map[string]any{"type": "integer"},
		}}})
	property := requireMap(t, requireMap(t, requireMap(t, modelSchemas(t, spec)["listModel"])["properties"])["list"])
	require.Equal(t, map[string]any{"type": "integer", "not": map[string]any{"enum": []any{float64(22)}}}, property["items"])
}

func Test_OpenAPI_ValidateNeOfInterfacesAfterOmitempty(t *testing.T) {
	t.Parallel()
	type interfaceModel struct {
		Value any   `json:"value" validate:"omitempty,ne=0"`
		Limit any   `json:"limit" validate:"omitempty,gte=1"`
		List  []any `json:"list" validate:"dive,omitempty,ne=0,ne=22"`
	}
	spec := rfSpec(t, func(app *fiber.App) { Doc(app.Post("/c", listUsers)).Accepts(interfaceModel{}) },
		Config{TypeSchemas: map[reflect.Type]any{reflect.TypeFor[any](): map[string]any{"type": "number"}}})
	properties := requireMap(t, requireMap(t, modelSchemas(t, spec)["interfaceModel"])["properties"])
	require.Equal(t, map[string]any{
		"value": map[string]any{"type": "number", "not": map[string]any{"enum": []any{float64(0)}}},
		"limit": map[string]any{"type": "number", "minimum": float64(1)},
		"list": map[string]any{"type": "array", "items": map[string]any{
			"type": "number", "not": map[string]any{"enum": []any{float64(0), float64(22)}},
		}},
	}, properties)
}

func Test_SchemaOf_ValidateOmitZero(t *testing.T) {
	t.Parallel()
	type model struct {
		Pointer *string  `json:"pointer" validate:"omitzero,min=3"`
		Name    string   `json:"name" validate:"omitzero,min=3"`
		Code    string   `json:"code" validate:"omitzero,len=4,alpha"`
		Color   string   `json:"color" validate:"omitzero,oneof=red blue"`
		Tags    []string `json:"tags" validate:"omitzero,min=1,dive,min=2"`
		Age     int      `json:"age" validate:"omitzero,gte=18,max=99"`
	}
	require.Equal(t, map[string]any{
		"name":    map[string]any{"type": "string"},
		"code":    map[string]any{"type": "string"},
		"color":   map[string]any{"type": "string"},
		"age":     map[string]any{"type": "integer", "maximum": int64(99)},
		"pointer": map[string]any{"type": "string"},
		"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string", "minLength": int64(2)}},
	}, SchemaOf(model{})["properties"])
}

func Test_SchemaOf_ValidateRulesZeroMeets(t *testing.T) {
	t.Parallel()
	type model struct {
		Age      *int     `json:"age" validate:"omitzero,gte=0,lte=130"`
		Level    *int     `json:"level" validate:"omitzero,oneof=0 1 2"`
		Code     string   `json:"code" validate:"omitempty,len=4"`
		Tags     []string `json:"tags" validate:"omitempty,min=1"`
		Scores   []int    `json:"scores" validate:"dive,omitempty,gte=0"`
		Offset   int      `json:"offset" validate:"omitempty,min=-5"`
		Above    int      `json:"above" validate:"omitempty,gt=-1"`
		Count    int      `json:"count" validate:"omitempty,gte=0"`
		None     int      `json:"none" validate:"omitempty,eq=0"`
		Ratio    float64  `json:"ratio" validate:"omitempty,gte=-0.5"`
		Positive int      `json:"positive" validate:"omitempty,gt=0"`
		Choice   int      `json:"choice" validate:"omitempty,oneof=1 2"`
		Share    float64  `json:"share" validate:"omitempty,gte=0.5"`
	}
	integer := func(rules map[string]any) map[string]any {
		rules["type"] = "integer"
		return rules
	}
	require.Equal(t, map[string]any{
		"age":      integer(map[string]any{"minimum": int64(0), "maximum": int64(130)}),
		"level":    integer(map[string]any{"enum": []any{int64(0), int64(1), int64(2)}}),
		"offset":   integer(map[string]any{"minimum": int64(-5)}),
		"above":    integer(map[string]any{"minimum": int64(0)}),
		"count":    integer(map[string]any{"minimum": int64(0)}),
		"none":     integer(map[string]any{"enum": []any{int64(0)}}),
		"ratio":    map[string]any{"type": "number", "minimum": -0.5},
		"positive": integer(map[string]any{}),
		"choice":   integer(map[string]any{}),
		"share":    map[string]any{"type": "number"},
		"scores":   map[string]any{"type": "array", "items": integer(map[string]any{"minimum": int64(0)})},
		"code":     map[string]any{"type": "string"},
		"tags":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
	}, SchemaOf(model{})["properties"])
}

func Test_SchemaOf_ValidateOmitOrder(t *testing.T) {
	t.Parallel()
	type model struct {
		ZeroFirst  *string `json:"zero_first" validate:"omitzero,omitempty,min=3"`
		EmptyFirst *string `json:"empty_first" validate:"omitempty,omitzero,min=3"`
	}
	require.Equal(t, map[string]any{
		"zero_first":  map[string]any{"type": "string"},
		"empty_first": map[string]any{"type": "string"},
	}, SchemaOf(model{})["properties"])
}

func Test_SchemaOf_ValidateSyntax(t *testing.T) {
	t.Parallel()
	str := rfM{"type": "string"}
	require.Equal(t, rfM{
		// One of the alternatives has to hold, so none of them constrains the value; the other rules of the tag do.
		"color":  str,
		"colors": rfM{"type": "array", "items": str, "minItems": int64(1)},
		"kind":   str,
		"name":   rfM{"type": "string", "maxLength": int64(9)},
		"other":  str,
		"size":   rfM{"type": "integer"},
		"comma":  rfM{"type": "string", "enum": []any{"a,b"}},
		"pipe":   rfM{"type": "string", "pattern": `\|`},
		"list":   rfM{"type": "array", "items": rfM{"type": "string", "enum": []any{"a|b", "c, d"}}},
		// The validator compares an integer as text, so only 4 passes.
		"padded": rfM{"type": "integer", "enum": []any{"01", "+3", "-0", int64(4)}},
	}, requireProps(t, SchemaOf(validateSyntax{})))
}

type conditionalModel struct {
	Kind     string `json:"kind"`
	Email    string `json:"email,omitempty" validate:"required_without=Phone"`
	Phone    string `json:"phone,omitempty"`
	Street   string `json:"street,omitempty" validate:"required_with=City"`
	City     string `json:"city,omitempty"`
	Zip      string `json:"zip,omitempty" validate:"required_with_all=Street City"`
	Company  string `json:"company,omitempty" validate:"required_if=Kind business Count 2"`
	Reason   string `json:"reason,omitempty" validate:"required_unless=Kind personal"`
	Fax      string `json:"fax,omitempty" validate:"required_without_all=Email Phone"`
	Rush     string `json:"rush,omitempty" validate:"required_if=Express true"`
	Unknown  string `json:"unknown,omitempty" validate:"required_if=Nope x"`
	Optional string `json:"optional,omitempty"`
	Count    int    `json:"count"`
	Express  bool   `json:"express"`
}

func Test_OpenAPI_ConditionalRequiredRules(t *testing.T) {
	t.Parallel()
	build := func(version string) map[string]any {
		spec := rfSpec(t, func(app *fiber.App) { Doc(app.Post("/c", listUsers)).Accepts(conditionalModel{}) }, Config{OpenAPIVersion: version})
		return requireMap(t, modelSchemas(t, spec)["conditionalModel"])
	}

	require.NotContains(t, build("3.0.3"), "allOf", "3.0 has no if/then")

	schema := build("3.1.0")
	require.NotContains(t, requireSlice(t, schema["required"]), "email")
	rules := requireSlice(t, schema["allOf"])
	require.Len(t, rules, 7, "the rule on a field that does not exist is left out")
	// A string counts as present only when it is not empty, as the validator sees it.
	filledString := func(name string) map[string]any {
		return map[string]any{"required": []any{name}, "properties": map[string]any{name: map[string]any{"minLength": float64(1)}}}
	}
	notFilled := func(name string) map[string]any { return map[string]any{"not": filledString(name)} }
	require.Contains(t, rules, map[string]any{"if": filledString("city"), "then": filledString("street")},
		"required_with: an empty city does not require a street")
	require.Contains(t, rules, map[string]any{"if": notFilled("phone"), "then": filledString("email")})
	require.Contains(t, rules, map[string]any{
		"if":   map[string]any{"allOf": []any{filledString("street"), filledString("city")}},
		"then": filledString("zip"),
	})
	require.Contains(t, rules, map[string]any{
		"if": map[string]any{"allOf": []any{
			map[string]any{"required": []any{"kind"}, "properties": map[string]any{"kind": map[string]any{"const": "business"}}},
			map[string]any{"required": []any{"count"}, "properties": map[string]any{"count": map[string]any{"const": float64(2)}}},
		}},
		"then": filledString("company"),
	})
	require.Contains(t, rules, map[string]any{
		"if":   map[string]any{"not": map[string]any{"required": []any{"kind"}, "properties": map[string]any{"kind": map[string]any{"const": "personal"}}}},
		"then": filledString("reason"),
	})
	require.Contains(t, rules, map[string]any{
		"if":   map[string]any{"allOf": []any{notFilled("email"), notFilled("phone")}},
		"then": filledString("fax"),
	})
	require.Contains(t, rules, map[string]any{
		"if":   map[string]any{"allOf": []any{map[string]any{"required": []any{"express"}, "properties": map[string]any{"express": map[string]any{"const": true}}}}},
		"then": filledString("rush"),
	})
}

func Test_OpenAPI_ConditionalRulesAfterOmitZero(t *testing.T) {
	t.Parallel()
	type omitZeroModel struct {
		City   string `json:"city"`
		Street string `json:"street" validate:"omitzero,required_with=City"`
	}
	spec := rfSpec(t, func(app *fiber.App) { Doc(app.Post("/c", listUsers)).Accepts(omitZeroModel{}) }, Config{OpenAPIVersion: "3.1.0"})
	require.NotContains(t, requireMap(t, modelSchemas(t, spec)["omitZeroModel"]), "allOf")
}

func Test_OpenAPI_ConditionalRulesFollowGoEmptiness(t *testing.T) {
	t.Parallel()
	notNull := map[string]any{"not": map[string]any{"type": "null"}}
	tests := []struct {
		value any
		want  map[string]any
		name  string
	}{
		{name: "string", value: "", want: map[string]any{"minLength": 1}},
		{name: "int", value: 0, want: map[string]any{"not": map[string]any{"const": 0}}},
		{name: "uint", value: uint8(0), want: map[string]any{"not": map[string]any{"const": 0}}},
		{name: "float", value: 0.0, want: map[string]any{"not": map[string]any{"const": 0}}},
		{name: "bool", value: false, want: map[string]any{"const": true}},
		{name: "pointer", value: new(string), want: notNull},
		{name: "slice", value: []string{}, want: notNull},
		{name: "bytes", value: []byte{}, want: notNull},
		{name: "map", value: map[string]int{}, want: notNull},
		{name: "struct", value: struct{}{}, want: nil},
		{name: "array", value: [2]int{}, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, nonEmptyValue(conditionalField{goType: reflect.TypeOf(tt.value)}))
		})
	}
	require.Nil(t, nonEmptyValue(conditionalField{}))
	require.Equal(t, map[string]any{"required": []any{"x"}},
		filled("x", conditionalField{goType: reflect.TypeFor[struct{}]()}), "a struct only has to be present")
}

type commaModel struct {
	Plain   string `json:"plain" openapi:"description:Sorted, then trimmed: yes"`
	Split   string `json:"split" openapi:"description:Sorted, title:Name"`
	Flagged string `json:"flagged" openapi:"description:Old, deprecated"`
}

func Test_OpenAPI_TagValueCommaLimitation(t *testing.T) {
	t.Parallel()
	props := requireMap(t, SchemaOf(commaModel{})["properties"])
	prop := func(name string) map[string]any { return requireMap(t, props[name]) }
	require.Equal(t, "Sorted, then trimmed: yes", prop("plain")["description"], "a comma not followed by a directive stays in the value")
	require.Equal(t, "Sorted", prop("split")["description"])
	require.Equal(t, "Name", prop("split")["title"])
	require.Equal(t, "Old", prop("flagged")["description"])
	require.Equal(t, true, prop("flagged")["deprecated"])
}

type enumListModel struct {
	Labels map[string]string `json:"labels" openapi:"enum:a|b"`
	Status string            `json:"status" query:"status" openapi:"enum:open|closed"`
	States []string          `json:"states" query:"states" openapi:"enum:open|closed,uniqueItems"`
	Sizes  []int             `json:"sizes" query:"sizes" openapi:"enum:1|2"`
	Grid   [][]string        `json:"grid" openapi:"enum:x|y"`
}

func Test_OpenAPI_EnumOfListsConstrainsTheElements(t *testing.T) {
	t.Parallel()
	require.Equal(t, rfM{
		"labels": rfM{"type": "object", "additionalProperties": rfM{"type": "string", "enum": []any{"a", "b"}}},
		"status": rfM{"type": "string", "enum": []any{"open", "closed"}},
		"states": rfM{"type": "array", "items": rfM{"type": "string", "enum": []any{"open", "closed"}}, "uniqueItems": true},
		"sizes":  rfM{"type": "array", "items": rfM{"type": "integer", "enum": []any{int64(1), int64(2)}}},
		"grid":   rfM{"type": "array", "items": rfM{"type": "array", "items": rfM{"type": "string", "enum": []any{"x", "y"}}}},
	}, requireProps(t, SchemaOf(enumListModel{})))

	params, _ := paramsOf(t, ParamInQuery, "/a", enumListModel{})
	require.Equal(t, rfM{"type": "array", "items": rfM{"type": "integer", "enum": []any{1.0, 2.0}}}, params["query:sizes"]["schema"])
}

// validateText is a byte slice that encoding/json writes through MarshalText as its plain text.
type validateText []byte

func (v validateText) MarshalText() ([]byte, error) { return v, nil }

type validateTextModel struct {
	Text  validateText   `json:"text" validate:"min=3"`
	Texts []validateText `json:"texts" validate:"dive,min=3"`
	IP    net.IP         `json:"ip" validate:"max=16"`
	Gt    validateText   `json:"gt" validate:"gt=3"`
	Eq    validateText   `json:"eq" validate:"eq=3"`
	Ne    validateText   `json:"ne" validate:"ne=3"`
	EqIn  []validateText `json:"eq_in" validate:"dive,eq=3,startswith=a"`
}

func Test_OpenAPI_ValidateRulesOnByteSlicesWrittenAsText(t *testing.T) {
	t.Parallel()
	// The validator counts the bytes of a byte slice with a text form, so its text gets no length bounds.
	require.Equal(t, map[string]any{
		"text":  rfM{"type": "string"},
		"texts": rfM{"type": "array", "items": rfM{"type": "string"}},
		"ip":    rfM{"type": "string"},
		"gt":    rfM{"type": "string"},
		// The validator compares a byte slice's length for eq and ne, so its text gets no enum or pattern.
		"eq":    rfM{"type": "string"},
		"ne":    rfM{"type": "string"},
		"eq_in": rfM{"type": "array", "items": rfM{"type": "string"}},
	}, requireProps(t, SchemaOf(validateTextModel{})))
}

// validateLevel is a number that is written and read as its name.
type validateLevel int

func (l validateLevel) MarshalText() ([]byte, error) {
	return []byte([]string{"unset", "debug", "info", "critical"}[l]), nil
}

func (l *validateLevel) UnmarshalText(text []byte) error {
	*l = validateLevel(slices.Index([]string{"unset", "debug", "info", "critical"}, string(text)))
	return nil
}

// validateSwitch is a number whose schema has no type, as its MarshalJSON can write anything.
type validateSwitch int

func (validateSwitch) MarshalJSON() ([]byte, error) { return []byte(`"on"`), nil }

// validateID is an array that is written as a text longer than it.
type validateID [16]byte

func (validateID) MarshalText() ([]byte, error) {
	return []byte("0123456789abcdef0123456789abcdef"), nil
}

type validateOwnFormModel struct {
	Pointer *validateLevel           `json:"pointer" validate:"omitempty,min=1,max=3"`
	Map     map[string]validateLevel `json:"map" validate:"dive,oneof=1 2 3"`
	List    []validateLevel          `json:"list" validate:"min=1,dive,min=1,max=3"`
	Bounds  validateLevel            `json:"bounds" validate:"min=1,max=3"`
	Gt      validateLevel            `json:"gt" validate:"gt=0,lt=4"`
	OneOf   validateLevel            `json:"one_of" validate:"oneof=1 2 3"`
	Eq      validateLevel            `json:"eq" validate:"eq=1"`
	Ne      validateLevel            `json:"ne" validate:"ne=1"`
	Numeric validateLevel            `json:"numeric" validate:"numeric"`
	Switch  validateSwitch           `json:"switch" validate:"oneof=0 1"`
	ID      validateID               `json:"id" validate:"len=16"`
	UUID    validateID               `json:"uuid" validate:"uuid"`
	Plain   int                      `json:"plain" validate:"oneof=1 2 3,min=1,max=3"`
}

func Test_OpenAPI_ValidateRulesOnValuesWithTheirOwnForm(t *testing.T) {
	t.Parallel()
	// The validator compares the number, or the length of the array, not the text it is written as.
	text := rfM{"type": "string"}
	require.Equal(t, map[string]any{
		"bounds":  text,
		"gt":      text,
		"one_of":  text,
		"eq":      text,
		"ne":      text,
		"numeric": text,
		"pointer": text,
		"list":    rfM{"type": "array", "minItems": int64(1), "items": text},
		"map":     rfM{"type": "object", "additionalProperties": text},
		"switch":  rfM{},
		"id":      text,
		"uuid":    rfM{"type": "string", "format": "uuid"},
		"plain":   rfM{"type": "integer", "enum": []any{int64(1), int64(2), int64(3)}, "minimum": int64(1), "maximum": int64(3)},
	}, requireProps(t, SchemaOf(validateOwnFormModel{})))
}

// validateNamed is a validateLevel that hands the validator its name.
type validateNamed int

func (n validateNamed) MarshalText() ([]byte, error) { return validateLevel(n).MarshalText() }

func (n validateNamed) ValidatorValue() any {
	text, err := n.MarshalText()
	if err != nil {
		return nil
	}
	return string(text)
}

// validateNamedPointer hands the validator its name only behind a pointer.
type validateNamedPointer int

func (validateNamedPointer) MarshalText() ([]byte, error) { return []byte("debug"), nil }

func (*validateNamedPointer) ValidatorValue() any { return "debug" }

// validateQuoted is written as a number, whatever it hands the validator.
type validateQuoted int

func (validateQuoted) ValidatorValue() any { return "debug" }

// validateFlag is a boolean that is written as a text.
type validateFlag bool

func (validateFlag) MarshalText() ([]byte, error) { return []byte("on"), nil }

// validateRate, validateMonth, validateCount and validateCode are written as texts that look like numbers.
type (
	validateRate  float64
	validateMonth int
	validateCount uint
	validateCode  [4]byte
)

func (validateRate) MarshalText() ([]byte, error) { return []byte("0.07"), nil }

func (validateMonth) MarshalText() ([]byte, error) { return []byte("01"), nil }

func (validateCount) MarshalText() ([]byte, error) { return []byte("01"), nil }

func (validateCode) MarshalText() ([]byte, error) { return []byte("0001"), nil }

type validateOneOfTextModel struct {
	Rate       validateRate  `json:"rate" validate:"oneof=0.07 0.19"`
	RateEq     validateRate  `json:"rate_eq" validate:"eq=0.07"`
	Month      validateMonth `json:"month" validate:"oneof=01 04 07 10"`
	MonthPlain validateMonth `json:"month_plain" validate:"oneof=1 4 7 10"`
	Count      validateCount `json:"count" validate:"oneof=01 10"`
	CountPlain validateCount `json:"count_plain" validate:"oneof=1 10"`
	Code       validateCode  `json:"code" validate:"oneof=0001 0002"`
	CodeLen    validateCode  `json:"code_len" validate:"eq=4"`
}

func Test_OpenAPI_ValidateOneOfOnTextsThatLookLikeNumbers(t *testing.T) {
	t.Parallel()
	// oneof compares an integer with its plain decimal text and reads no other kind, eq reads all of these.
	text, texts := rfM{"type": "string"}, func(values ...any) rfM { return rfM{"type": "string", "enum": values} }
	require.Equal(t, map[string]any{
		"rate":        texts("0.07", "0.19"),
		"rate_eq":     text,
		"month":       texts("01", "04", "07", "10"),
		"month_plain": text,
		"count":       texts("01", "10"),
		"count_plain": text,
		"code":        texts("0001", "0002"),
		"code_len":    text,
	}, requireProps(t, SchemaOf(validateOneOfTextModel{})))
}

// validateDocumented is a number whose text form only its schema tells.
type validateDocumented int

func (validateDocumented) OpenAPISchema() map[string]any { return map[string]any{"type": "string"} }

// validateDocumentedValuer is a validateDocumented that hands the validator its text.
type validateDocumentedValuer int

func (validateDocumentedValuer) OpenAPISchema() map[string]any {
	return map[string]any{"type": "string"}
}

func (validateDocumentedValuer) ValidatorValue() any { return "debug" }

func Test_OpenAPI_ValidateRulesOnTextToldByTheSchema(t *testing.T) {
	t.Parallel()
	type filter struct {
		Valuer validateDocumentedValuer `query:"valuer" json:"valuer" validate:"oneof=debug info,max=5"`
		Quoted validateDocumentedValuer `query:"quoted" json:"quoted,string" validate:"oneof=debug info,max=5"`
		Func   validateDocumented       `query:"func" json:"func" validate:"oneof=debug info"`
		Number validateDocumented       `query:"number" json:"number" validate:"oneof=1 2,max=5"`
		Wait   time.Duration            `query:"wait" json:"wait" validate:"ne=0s"`
	}
	cfg := Config{TypeSchemas: map[reflect.Type]any{reflect.TypeFor[time.Duration](): map[string]any{"type": "string"}}}
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/logs", listUsers)).Params(ParamInQuery, filter{}).Accepts(filter{})
	}, cfg)
	valuer := rfM{"type": "string", "enum": []any{"debug", "info"}, "maxLength": float64(5)}
	want := map[string]any{
		"valuer": valuer,
		"quoted": valuer,
		"func":   rfM{"type": "string", "enum": []any{"debug", "info"}},
		"number": rfM{"type": "string"},
		"wait":   rfM{"type": "string", "not": rfM{"enum": []any{"0s"}}},
	}
	operation := requireMap(t, requireMap(t, requireMap(t, spec["paths"])["/logs"])["post"])
	params := map[string]any{}
	for _, param := range requireSlice(t, operation["parameters"]) {
		name, ok := requireMap(t, param)["name"].(string)
		require.True(t, ok)
		params[name] = requireMap(t, param)["schema"]
	}
	require.Equal(t, want, params)
	// Only JSON has the string option, which quotes the number instead of writing the text.
	want["quoted"] = rfM{"type": "string"}
	require.Equal(t, want, requireProps(t, requireMap(t, modelSchemas(t, spec)["filter"])))
}

// validateReadQuoted is written as a number, but reads itself from a text and hands the validator one.
type validateReadQuoted int

func (*validateReadQuoted) UnmarshalText([]byte) error { return nil }

func (validateReadQuoted) ValidatorValue() any { return "debug" }

type validateTextValueModel struct {
	PointerTwice  **validateNamedPointer `json:"pointer_twice" validate:"max=5"`
	PointerValuer *validateNamedPointer  `json:"pointer_valuer" validate:"max=5"`
	List          []validateNamed        `json:"list" validate:"dive,ne=unset"`
	OneOf         validateLevel          `json:"one_of" validate:"oneof=debug info critical"`
	Eq            validateLevel          `json:"eq" validate:"eq=debug"`
	Ne            validateLevel          `json:"ne" validate:"ne=unset"`
	Bounds        validateLevel          `json:"bounds" validate:"oneof=debug info,max=5"`
	Valuer        validateNamed          `json:"valuer" validate:"oneof=debug info,max=5"`
	Pattern       validateNamed          `json:"pattern" validate:"startswith=de"`
	ValueValuer   validateNamedPointer   `json:"value_valuer" validate:"max=5"`
	Quoted        validateQuoted         `json:"quoted,string" validate:"oneof=debug info,max=5"`
	ReadQuoted    validateReadQuoted     `json:"read_quoted,string" validate:"oneof=debug info,max=5"`
	Plain         int                    `json:"plain,string" validate:"oneof=debug info"`
	Switch        validateSwitch         `json:"switch" validate:"oneof=on off"`
	ID            validateID             `json:"id" validate:"ne=0123456789abcdef0123456789abcdef"`
	Flag          validateFlag           `json:"flag" validate:"eq=on"`
	FlagValue     validateFlag           `json:"flag_value" validate:"eq=true"`
}

func Test_OpenAPI_ValidateRulesOnTextHandedToTheValidator(t *testing.T) {
	t.Parallel()
	// The validator compares the text of a type with a ValidatorValue method or a RegisterCustomTypeFunc function. The
	// schema only sees the method, and tells the function by a value that the Go kind cannot hold.
	text, texts := rfM{"type": "string"}, func(values ...any) rfM { return rfM{"type": "string", "enum": values} }
	not := func(value any) rfM { return rfM{"type": "string", "not": rfM{"enum": []any{value}}} }
	require.Equal(t, map[string]any{
		"one_of":         texts("debug", "info", "critical"),
		"eq":             texts("debug"),
		"ne":             not("unset"),
		"bounds":         texts("debug", "info"),
		"valuer":         rfM{"type": "string", "enum": []any{"debug", "info"}, "maxLength": int64(5)},
		"list":           rfM{"type": "array", "items": not("unset")},
		"pattern":        rfM{"type": "string", "pattern": "^de"},
		"pointer_valuer": rfM{"type": "string", "maxLength": int64(5)},
		"pointer_twice":  rfM{"type": "string", "maxLength": int64(5)},
		"value_valuer":   text,
		"read_quoted":    text,
		"quoted":         text,
		"plain":          text,
		"switch":         rfM{"enum": []any{"on", "off"}},
		"id":             not("0123456789abcdef0123456789abcdef"),
		"flag":           texts("on"),
		"flag_value":     text,
	}, requireProps(t, SchemaOf(validateTextValueModel{})))
}

func Test_OpenAPI_ValidateRulesOnParametersReadFromText(t *testing.T) {
	t.Parallel()
	type filter struct {
		Level validateLevel `query:"level" validate:"oneof=1 2 3"`
		Name  validateLevel `query:"name" validate:"oneof=debug info"`
		Plain int           `query:"plain" validate:"oneof=1 2 3"`
	}
	spec := rfSpec(t, func(app *fiber.App) { Doc(app.Get("/logs", listUsers)).Params(ParamInQuery, filter{}) })
	operation := requireMap(t, requireMap(t, requireMap(t, spec["paths"])["/logs"])["get"])
	schemas := map[any]any{}
	for _, param := range requireSlice(t, operation["parameters"]) {
		schemas[requireMap(t, param)["name"]] = requireMap(t, param)["schema"]
	}
	require.Equal(t, map[any]any{
		"level": rfM{"type": "string"},
		"name":  rfM{"type": "string", "enum": []any{"debug", "info"}},
		"plain": rfM{"type": "integer", "enum": []any{float64(1), float64(2), float64(3)}},
	}, schemas)
}

type validateEdgeModel struct {
	Any     any      `json:"any" validate:"min=1"`
	AnyDive any      `json:"any_dive" validate:"dive,min=1"`
	Data    []byte   `json:"data" validate:"gt=3,lt=10"`
	Text    string   `json:"text,string" validate:"max=5"`
	Tags    []string `json:"tags" validate:"eq=1"`
	Ratio   float64  `json:"ratio" validate:"gt=1,min=abc,max=NaN"`
	Count   int      `json:"count" validate:"gt=abc,alpha"`
	Flag    bool     `json:"flag" validate:"min=1"`
}

func Test_OpenAPI_ValidateRulesSkipWhatDoesNotApply(t *testing.T) {
	t.Parallel()
	props := requireProps(t, SchemaOf(validateEdgeModel{}))
	require.NotContains(t, props["any"], "minLength", "a value without a type takes no bound")
	require.Equal(t, rfM{}, props["any_dive"], "dive into a value without a type constrains nothing")
	data := requireMap(t, props["data"])
	require.EqualValues(t, 8, data["minLength"], "gt=3 bytes is at least 4 bytes, 8 base64 characters")
	require.EqualValues(t, 12, data["maxLength"], "lt=10 bytes is at most 9 bytes, 12 base64 characters")
	require.EqualValues(t, 5, requireMap(t, props["text"])["maxLength"], "a ,string option on a string changes nothing")
	require.NotContains(t, props["tags"], "enum", "eq on a list is not a one-value enum")
	ratio := requireMap(t, props["ratio"])
	for _, key := range []string{"minimum", "maximum", "exclusiveMinimum"} {
		require.NotContains(t, ratio, key, "a float has no inclusive form of gt, and abc or NaN is no bound")
	}
	count := requireMap(t, props["count"])
	require.NotContains(t, count, "minimum", "gt=abc is no bound")
	require.NotContains(t, count, "pattern", "a pattern only applies to a string")
	require.NotContains(t, props["flag"], "minimum", "a boolean has no bounds")
}

type conditionalEdgeModel struct {
	A     string  `json:"a,omitempty" validate:"required_if=B"`
	B     string  `json:"b,omitempty" validate:"required_with="`
	C     string  `json:"c,omitempty" validate:"required_without=A B"`
	D     string  `json:"d,omitempty" validate:"required_with_all=A"`
	E     string  `json:"e,omitempty" validate:"required_if=Price 1.5"`
	F     string  `json:"f,omitempty" validate:"required_if=B x|eq=y"`
	G     string  `json:"g,omitempty" validate:"required_if=B x0x2Cy"`
	H     string  `json:"h,omitempty" validate:"required_if=B 'two words'"`
	I     string  `json:"i,omitempty" validate:"omitempty,required_if=B x"`
	Price float64 `json:"price"`
}

func Test_OpenAPI_ConditionalRulesEdgeCases(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) { Doc(app.Post("/c", listUsers)).Accepts(conditionalEdgeModel{}) })
	rules := requireSlice(t, requireMap(t, modelSchemas(t, spec)["conditionalEdgeModel"])["allOf"])
	require.Len(t, rules, 5, "a rule missing its value, naming no field, with an alternative or behind omitempty is left out")
	filledString := func(name string) map[string]any {
		return map[string]any{"required": []any{name}, "properties": map[string]any{name: map[string]any{"minLength": float64(1)}}}
	}
	require.Contains(t, rules, map[string]any{
		"if":   map[string]any{"anyOf": []any{map[string]any{"not": filledString("a")}, map[string]any{"not": filledString("b")}}},
		"then": filledString("c"),
	})
	require.Contains(t, rules, map[string]any{"if": filledString("a"), "then": filledString("d")}, "one field needs no allOf")
	require.Contains(t, rules, map[string]any{
		"if": map[string]any{"allOf": []any{
			map[string]any{"required": []any{"price"}, "properties": map[string]any{"price": map[string]any{"const": 1.5}}},
		}},
		"then": filledString("e"),
	})
	for name, value := range map[string]string{"g": "x,y", "h": "two words"} {
		require.Contains(t, rules, map[string]any{
			"if": map[string]any{"allOf": []any{
				map[string]any{"required": []any{"b"}, "properties": map[string]any{"b": map[string]any{"const": value}}},
			}},
			"then": filledString(name),
		})
	}
	constant := func(schema any, text string) any {
		value, ok := constantFor(schema, text)
		require.True(t, ok)
		return value
	}
	require.Equal(t, "1", constant("not a schema", "1"))
	require.Equal(t, "x", constant(map[string]any{"type": "number"}, "x"), "text that is no number stays text")
	for _, text := range []string{"NaN", "Inf", "-Inf"} {
		_, ok := constantFor(map[string]any{"type": "number"}, text)
		require.False(t, ok, text)
	}
}

// ruledModel returns a struct whose fields C and D depend on its field B, and the schema of it. C has the rule
// required_if and D required_unless with value, or they have required_with and required_without when value is "".
//
//nolint:nonamedreturns // the two results read better named
func ruledModel(t *testing.T, field any, tag reflect.StructTag, value string) (model reflect.Type, schema rfM) {
	t.Helper()
	rule, opposite := "required_with=B", "required_without=B"
	if value != "" {
		rule, opposite = "required_if=B "+value, "required_unless=B "+value
	}
	dependent := func(name, rule string) reflect.StructField {
		tag := fmt.Sprintf(`json:"%[1]s,omitempty" form:%[1]q validate:%q`, strings.ToLower(name), rule)
		return reflect.StructField{Name: name, Type: reflect.TypeFor[string](), Tag: reflect.StructTag(tag)}
	}
	b := reflect.StructField{Name: "B", Type: reflect.TypeOf(field).Elem(), Tag: tag}
	model = reflect.StructOf([]reflect.StructField{b, dependent("C", rule), dependent("D", opposite)})
	media := fiber.MIMEApplicationJSON
	if _, isForm := tag.Lookup("form"); isForm {
		media = fiber.MIMEApplicationForm
	}
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/x", listUsers)).Accepts(reflect.New(model).Elem().Interface(), media)
	})
	_, schema = formEntry(t, spec, "/x", media)
	return model, schema
}

// Test_OpenAPI_ConditionalRulesCompareAsTheValidator pins that a conditional rule reads its value by the Go type of the
// field, and takes a missing property for what the field is left with: the default of the binder, or its zero value.
func Test_OpenAPI_ConditionalRulesCompareAsTheValidator(t *testing.T) {
	t.Parallel()
	is := func(value any) map[string]any { return map[string]any{"const": value} }
	not := func(schema map[string]any) map[string]any { return map[string]any{"not": schema} }
	either := func(schemas ...any) map[string]any { return map[string]any{"anyOf": schemas} }
	spelled := func(pattern string) map[string]any { return map[string]any{"type": "string", "pattern": pattern} }
	length := func(typ, unit string, n float64) map[string]any {
		return map[string]any{"type": typ, "min" + unit: n, "max" + unit: n}
	}
	// A condition without "required" also holds when the property is missing.
	orMissing := func(value map[string]any) map[string]any {
		return map[string]any{"properties": map[string]any{"b": value}}
	}
	sent := func(value map[string]any) map[string]any {
		return map[string]any{"properties": map[string]any{"b": value}, "required": []any{"b"}}
	}
	filledText := func(name string) map[string]any {
		return map[string]any{"properties": map[string]any{name: map[string]any{"minLength": float64(1)}}, "required": []any{name}}
	}
	const nullable = `json:"b" openapi:"nullable"`
	null := map[string]any{"type": "null"}
	zero, notNull := is(float64(0)), not(null)
	// A json:",string" property is JSON in a text, which can be null as well.
	quotedZero, quotedNull := spelled(`^[-+]?[0.]+([eE][-+]?[0-9]+)?$`), map[string]any{"enum": []any{"null", nil}}
	for _, tc := range []struct {
		field any // a pointer to the type of the field
		want  map[string]any
		tag   reflect.StructTag
		value string // of required_if and required_unless, or "" for required_with and required_without
	}{
		{new(string), orMissing(is("")), `json:"b"`, "''"},
		{new(int), orMissing(zero), `json:"b"`, "0"},
		{new(int), sent(is(float64(16))), `json:"b"`, "0x10"},
		{new(uint8), orMissing(zero), `json:"b"`, "0"},
		{new(float64), orMissing(zero), `json:"b"`, "0.0"},
		{new(float32), sent(is(0.1)), `json:"b"`, "0.1"},
		{new(bool), orMissing(is(false)), `json:"b"`, "false"},
		{new(bool), orMissing(is(false)), `json:"b"`, "1"}, // only "true" is true
		{new(bool), sent(is(true)), `json:"b"`, "true"},
		{new(json.Number), sent(zero), `json:"b"`, "0"},
		{new(any), sent(is("x")), `json:"b"`, "x"},
		{new(int), orMissing(either(quotedZero, quotedNull)), `json:"b,string"`, "0"},
		{new(int), sent(spelled(`^\+?0*16$`)), `json:"b,string"`, "0x10"},
		{new(int), sent(spelled("^-0*2$")), `json:"b,string"`, "-2"},
		{new(int), sent(not(either(quotedZero, quotedNull))), `json:"b,string"`, ""},
		{new(bool), orMissing(either(is("false"), quotedNull)), `json:"b,string"`, "false"},
		{new(bool), sent(is("true")), `json:"b,string"`, ""},
		{new(*int), sent(quotedZero), `json:"b,string"`, "0"},
		{new(*int), orMissing(quotedNull), `json:"b,string"`, "nil"},
		{new(*int), sent(not(quotedNull)), `json:"b,string"`, ""},
		{new(*int), sent(zero), `json:"b"`, "0"},
		{new(*int), orMissing(null), `json:"b"`, "nil"},
		{new(*struct{}), orMissing(null), `json:"b"`, "nil"},
		{new(*bool), orMissing(either(is(false), null)), `json:"b"`, "nil"}, // "nil" also reads as false
		{new([]string), orMissing(length("array", "Items", 0)), `json:"b"`, "0"},
		{new([]string), sent(length("array", "Items", 2)), `json:"b"`, "2"},
		{new([]string), orMissing(null), `json:"b"`, "nil"},
		{new(map[string]string), orMissing(length("object", "Properties", 0)), `json:"b"`, "0"},
		{new([]byte), orMissing(is("")), `json:"b"`, "0"},

		// null leaves the field as a missing property does.
		{new(int), orMissing(either(zero, null)), nullable, "0"},
		{new(int), sent(is(float64(2))), nullable, "2"},
		{new(int), sent(not(either(zero, null))), nullable, ""},
		{new(string), orMissing(either(is(""), null)), nullable, "''"},
		{new(string), sent(map[string]any{"minLength": float64(1), "not": null}), nullable, ""},
		{new(struct{}), sent(notNull), nullable, ""},
		{new([]string), orMissing(either(length("array", "Items", 0), null)), nullable, "0"},
		{new([]string), sent(length("array", "Items", 1)), nullable, "1"},
		{new(map[int]int), orMissing(either(length("object", "Properties", 0), null)), nullable, "0"},
		{new(map[int]int), sent(length("object", "Properties", 1)), nullable, "1"},

		// An array has the length of its type whatever is sent, so the condition holds always or never.
		{new([2]string), map[string]any{}, `json:"b"`, "2"},
		{new([2]string), not(map[string]any{}), `json:"b"`, "0"},
		{new([2]string), map[string]any{}, nullable, "0x2"},
		{new(*[2]string), sent(notNull), `json:"b"`, "2"},
		{new(*[2]string), orMissing(null), `json:"b"`, "nil"},
		// An array of zero items is no value.
		{new([2]int), sent(map[string]any{"type": "array", "contains": not(zero)}), `json:"b"`, ""},
		{new([2]struct{}), sent(map[string]any{"type": "array", "contains": map[string]any{}}), `json:"b"`, ""},

		{new(int), sent(zero), `form:"b,default:1"`, "0"},
		{new(int), orMissing(is(float64(1))), `form:"b,default:1"`, "1"},
		{new(int), orMissing(not(zero)), `form:"b,default:1"`, ""},
		{new(int), orMissing(zero), `form:"b,default:0"`, "0"},
		{new(int), sent(not(zero)), `form:"b,default:0"`, ""},
		{new(*int), orMissing(zero), `form:"b,default:0"`, "0"},
		{new(*int), orMissing(notNull), `form:"b,default:0"`, ""},
		{new(bool), sent(is(false)), `form:"b,default:true"`, "1"},
		{new(float32), orMissing(is(0.1)), `form:"b,default:0.1"`, "0.1"},
		{new(float32), sent(not(zero)), `form:"b,default:1e-50"`, ""}, // too small for a float32, so 0
		{new([]string), orMissing(length("array", "Items", 2)), `form:"b,default:x|y"`, "2"},
		{new([]string), sent(null), `form:"b,default:x|y"`, "nil"},
		{new([]string), orMissing(notNull), `form:"b,default:x|y"`, ""},
		{new(textLevel), sent(not(zero)), `form:"b"`, ""}, // any text can be any number

		// Rules no schema can express are left out.
		{new(int), nil, `json:"b"`, "x"},
		{new(float64), nil, `json:"b"`, "NaN"},
		{new(float64), nil, `json:"b,string"`, "1.50"}, // also "1.5", "15e-1", "150e-2" and so on
		{new(json.Number), nil, `json:"b"`, "NaN"},
		{new([]string), nil, `json:"b"`, "-1"},
		{new([]byte), nil, `json:"b"`, "2"},
	} {
		t.Run(fmt.Sprintf("%T %s %s", tc.field, tc.tag, tc.value), func(t *testing.T) {
			t.Parallel()
			_, schema := ruledModel(t, tc.field, tc.tag, tc.value)
			if tc.want == nil {
				require.NotContains(t, schema, "allOf")
				return
			}
			condition := tc.want
			if tc.value != "" {
				condition = map[string]any{"allOf": []any{tc.want}}
			}
			require.Equal(t, []any{
				map[string]any{"if": condition, "then": filledText("c")},
				map[string]any{"if": not(tc.want), "then": filledText("d")},
			}, schema["allOf"])
		})
	}
	_, form := formOf(t, struct {
		A string  `form:"a,default:x" validate:"required_with=B"`
		B string  `form:"b"`
		C float32 `form:"c,default:1e-50" validate:"required_with=B"`
	}{})
	require.Equal(t, []any{
		map[string]any{"if": filledText("b"), "then": map[string]any{
			"properties": map[string]any{"a": map[string]any{"minLength": float64(1)}},
		}},
		map[string]any{"if": filledText("b"), "then": map[string]any{
			"properties": map[string]any{"c": not(zero)}, "required": []any{"c"},
		}},
	}, form["allOf"], "a default meets the rule on its field unless it leaves a zero value")
}

// schemaAccepts reports whether schema accepts value, both as read from JSON. It knows the keywords of a model with
// conditional rules and fails the test on any other.
func schemaAccepts(t *testing.T, schema, value any) bool {
	t.Helper()
	keywords := requireMap(t, schema)
	object, isObject := value.(map[string]any)
	array, isArray := value.([]any)
	text, isText := value.(string)
	number, isNumber := value.(float64)
	_, isBool := value.(bool)
	is := map[any]bool{
		"null": value == nil, "boolean": isBool, "string": isText, "array": isArray, "object": isObject,
		"number": isNumber, "integer": isNumber && number == math.Trunc(number),
	}
	limit := func(arg any) int {
		n, ok := arg.(float64)
		require.True(t, ok)
		return int(n)
	}
	equal := func(one any) bool { return reflect.DeepEqual(one, value) }
	meets := func(one any) bool { return schemaAccepts(t, one, value) }
	accepted := true
	for keyword, arg := range keywords {
		ok := true
		switch keyword {
		case "type":
			types, isList := arg.([]any)
			if !isList {
				types = []any{arg}
			}
			ok = slices.ContainsFunc(types, func(one any) bool { return is[one] })
		case "const":
			ok = equal(arg)
		case "enum":
			ok = slices.ContainsFunc(requireSlice(t, arg), equal)
		case "not":
			ok = !meets(arg)
		case "allOf":
			for _, one := range requireSlice(t, arg) {
				ok = meets(one) && ok
			}
		case "anyOf":
			ok = slices.ContainsFunc(requireSlice(t, arg), meets)
		case "if":
			ok = !meets(arg) || meets(keywords["then"])
		case "required":
			for _, name := range requireSlice(t, arg) {
				_, has := object[requireString(t, name)]
				ok = ok && (has || !isObject)
			}
		case "properties":
			for name, property := range requireMap(t, arg) {
				if member, has := object[name]; has {
					ok = schemaAccepts(t, property, member) && ok
				}
			}
		case "items":
			for _, item := range array {
				ok = schemaAccepts(t, arg, item) && ok
			}
		case "additionalProperties": // of a map, which has no other properties
			for _, member := range object {
				ok = schemaAccepts(t, arg, member) && ok
			}
		case "contains":
			ok = !isArray || slices.ContainsFunc(array, func(item any) bool { return schemaAccepts(t, arg, item) })
		case "minItems":
			ok = !isArray || len(array) >= limit(arg)
		case "maxItems":
			ok = !isArray || len(array) <= limit(arg)
		case "minProperties":
			ok = !isObject || len(object) >= limit(arg)
		case "maxProperties":
			ok = !isObject || len(object) <= limit(arg)
		case "minLength":
			ok = !isText || len(text) >= limit(arg)
		case "pattern":
			ok = !isText || regexp.MustCompile(requireString(t, arg)).MatchString(text)
		case "then":
		default:
			require.Fail(t, "unknown keyword "+keyword)
		}
		accepted = accepted && ok
	}
	return accepted
}

// Test_OpenAPI_ConditionalRulesOnRequests pins which requests the document accepts for a model with conditional rules:
// those with the field that the validator asks for. The validator is no dependency, so the rows state what it asks for.
func Test_OpenAPI_ConditionalRulesOnRequests(t *testing.T) {
	t.Parallel()
	const (
		plain    = `json:"b,omitempty"`
		nullable = `json:"b,omitempty" openapi:"nullable"`
		inText   = `json:"b,omitempty,string"`
	)
	for _, tc := range []struct {
		field any // a pointer to the type of the field
		tag   reflect.StructTag
		value string // of required_if and required_unless, or "" for required_with and required_without
		// The values of B, in JSON, with which the validator asks for C or for D. "" is a missing B.
		needC, needD []string
		unjudged     []string // the values of B that no schema can judge, so the document asks for neither
	}{
		{new([2]string), plain, "2", []string{"", `[]`, `["x"]`, `["x","y"]`}, nil, nil},
		{new([2]string), plain, "1", nil, []string{"", `[]`, `["x"]`, `["x","y"]`}, nil},
		{new(*[2]string), plain, "2", []string{`[]`, `["x","y"]`}, []string{"", `null`}, nil},
		{new(*[2]string), plain, "1", nil, []string{"", `null`, `["x"]`, `["x","y"]`}, nil},
		{new([2]int), plain, "", []string{`[1]`, `[0,1]`}, []string{"", `[]`, `[0,0]`}, nil},

		{new([]string), nullable, "0", []string{"", `null`, `[]`}, []string{`["x"]`}, nil},
		{new([]string), nullable, "1", []string{`["x"]`}, []string{"", `null`, `[]`, `["x","y"]`}, nil},
		{new([]string), nullable, "", []string{`[]`, `["x"]`}, []string{"", `null`}, nil},
		{new(map[string]int), nullable, "0", []string{"", `null`, `{}`}, []string{`{"x":1}`}, nil},
		{new(map[string]int), nullable, "1", []string{`{"x":1}`}, []string{"", `null`, `{}`}, nil},
		{new(int), nullable, "0", []string{"", `null`, `0`}, []string{`2`}, nil},
		{new(int), nullable, "", []string{`2`}, []string{"", `null`, `0`}, nil},

		{new(int), inText, "2", []string{`"2"`, `"02"`}, []string{"", `"null"`, `"0"`, `"-2"`, `"20"`}, nil},
		{new(int), inText, "0", []string{"", `"null"`, `"0"`, `"-0"`, `"00"`}, []string{`"2"`, `"-10"`}, nil},
		{new(int), inText, "", []string{`"2"`, `"-10"`}, []string{"", `"null"`, `"0"`, `"-0"`, `"00"`}, nil},
		{
			new(float64), inText, "-0.0",
			[]string{"", `"null"`, `"0"`, `"-0.00"`, `"0e5"`},
			[]string{`"1.50"`, `"0.2"`, `"2E5"`},
			[]string{`"1e-500"`, `"0x0p0"`, `"0X1p-2000"`, `"0_0"`},
		},
		{
			new(float32), inText, "",
			[]string{`"1.50"`, `"0.2"`, `"2E5"`},
			[]string{"", `"null"`, `"0"`, `"-0.00"`, `"0e5"`},
			[]string{`"1e-50"`, `"0x0p0"`, `"0_0"`, `"0.` + strings.Repeat("0", 50) + `1"`},
		},
		{new(*float64), inText, "0", []string{`"0"`, `"0.0"`}, []string{"", `null`, `"1.50"`}, []string{`"1e-500"`}},
		{new(*float64), inText, "", []string{`"0"`, `"1.50"`, `"1e-500"`}, []string{"", `null`, `"null"`}, nil},
	} {
		t.Run(fmt.Sprintf("%T %s %s", tc.field, tc.tag, tc.value), func(t *testing.T) {
			t.Parallel()
			model, schema := ruledModel(t, tc.field, tc.tag, tc.value)
			check := func(values []string, needed string) {
				for _, b := range values {
					if b != "" {
						b = `,"b":` + b
					}
					for _, sent := range []string{"", `,"c":"x"`, `,"d":"x"`, `,"c":"x","d":"x"`} {
						body := []byte("{" + strings.TrimPrefix(b+sent, ",") + "}")
						require.NoError(t, json.Unmarshal(body, reflect.New(model).Interface()), "read %s", body)
						var request any
						require.NoError(t, json.Unmarshal(body, &request))
						accepted := schemaAccepts(t, schema, request)
						require.Equal(t, strings.Contains(sent, needed), accepted, "accepted: %s", body)
					}
				}
			}
			check(tc.needC, `"c"`)
			check(tc.needD, `"d"`)
			check(tc.unjudged, "")
		})
	}
}

// Test_OpenAPI_NumbersInTextFollowTheDecoder pins that the pattern a conditional rule compares a json:",string" number
// with takes every text that encoding/json reads as the number, and none it reads as another. A rule does not apply to
// the floats that maybeZero matches.
func Test_OpenAPI_NumbersInTextFollowTheDecoder(t *testing.T) {
	t.Parallel()
	zeros := strings.Repeat("0", 39)
	texts := []string{
		"0", "00", "-0", "+0", "0.0", "-0.00", ".0", "0.", "0e5", "0E+8", "0.2", "2e-5", "2", "02", "+2", "-2", "-02",
		"20", "12", "-20", "2.0", "2e0", "", "x", " 2", "0x2", "--2", "0." + zeros, "0." + zeros + "1", "1" + zeros,
		"1e-500", "-1E-50", "0x0p0", "0X1p-2000", "0_0", "0.0_0", "0." + zeros + zeros + "1",
	}
	for _, tc := range []struct {
		body    any // a pointer to a struct with the number as its only field
		numbers []any
	}{
		{new(struct {
			B int64 `json:"b,string"`
		}), []any{int64(0), int64(2), int64(-2)}},
		{new(struct {
			B uint64 `json:"b,string"`
		}), []any{uint64(0), uint64(2)}},
		{new(struct {
			B float64 `json:"b,string"`
		}), []any{0.0}},
		{new(struct {
			B float32 `json:"b,string"`
		}), []any{float32(0)}},
	} {
		t.Run(fmt.Sprintf("%T", tc.numbers[0]), func(t *testing.T) {
			t.Parallel()
			for _, text := range texts {
				if json.Unmarshal(fmt.Appendf(nil, `{"b":%q}`, text), tc.body) != nil {
					continue // no rule applies to a request the decoder refuses
				}
				read := reflect.ValueOf(tc.body).Elem().Field(0)
				if read.CanFloat() && regexp.MustCompile(maybeZero).MatchString(text) {
					continue
				}
				for _, number := range tc.numbers {
					matches := regexp.MustCompile(fmt.Sprint(numberInText(number)["pattern"])).MatchString(text)
					require.Equal(t, read.Interface() == number, matches, "%q compared with %v", text, number)
				}
			}
		})
	}
}

type nullableCountModel struct {
	Count *int   `json:"count"`
	Note  string `json:"note,omitempty" validate:"required_if=Count 2"`
}

func Test_OpenAPI_ConditionalRuleConstantOfANullableProperty(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		schema map[string]any
		want   any
	}{
		{map[string]any{"type": []any{"integer", "null"}}, int64(2)},
		{map[string]any{"type": []string{"null", "number"}}, float64(2)},
		{map[string]any{"type": "integer", "nullable": true}, int64(2)},
		{map[string]any{"type": []any{"integer", "string"}}, "2"},
		{map[string]any{"type": []any{"null"}}, "2"},
		{map[string]any{"type": []any{1, "integer"}}, "2"},
	} {
		got, ok := constantFor(tc.schema, "2")
		require.True(t, ok)
		require.Equal(t, tc.want, got, "%v", tc.schema)
	}
	spec := rfSpec(t, func(app *fiber.App) { Doc(app.Post("/c", listUsers)).Accepts(nullableCountModel{}) })
	rules := requireSlice(t, requireMap(t, modelSchemas(t, spec)["nullableCountModel"])["allOf"])
	require.Contains(t, rules, map[string]any{
		"if": map[string]any{"allOf": []any{
			map[string]any{"required": []any{"count"}, "properties": map[string]any{"count": map[string]any{"const": float64(2)}}},
		}},
		"then": map[string]any{"required": []any{"note"}, "properties": map[string]any{"note": map[string]any{"minLength": float64(1)}}},
	})
}

func Test_schemaRegistry_withRefSiblingsKeepsAnAllOf(t *testing.T) {
	t.Parallel()
	reg := newSchemaRegistry(&Config{}, newDialect("3.0.3"))
	own := []any{map[string]any{"required": []any{"id"}}}
	schema := map[string]any{"$ref": componentsSchemasRef + "Base", "allOf": own, "description": "d"}
	require.Equal(t, map[string]any{
		"description": "d",
		"allOf":       []any{map[string]any{"required": []any{"id"}}, componentRef("Base")},
	}, reg.withRefSiblings(schema))
	require.Len(t, own, 1, "the configured list is not changed")
	require.Equal(t, map[string]any{"description": "d", "allOf": []any{componentRef("Base")}},
		reg.withRefSiblings(map[string]any{"$ref": componentsSchemasRef + "Base", "description": "d"}))
	require.Equal(t, schema, newSchemaRegistry(&Config{}, newDialect("3.1.0")).withRefSiblings(schema), "3.1 allows siblings")
}

type choiceInner struct {
	Name string `json:"name"`
	Page int    `query:"page"`
}

type providedChoice struct{}

func (providedChoice) OpenAPISchema() map[string]any { return OneOf(choiceInner{}) }

type providedChoiceHolder struct {
	Choice providedChoice `json:"choice"`
}

type configuredChoice struct{}

type configuredChoiceHolder struct {
	Value configuredChoice `json:"value"`
}

func Test_OpenAPI_CustomSchemaOfARequestModelHasARequestComponent(t *testing.T) {
	t.Parallel()
	cfg := Config{TypeSchemas: map[reflect.Type]any{reflect.TypeFor[configuredChoice](): AnyOf(choiceInner{})}}
	for _, tc := range []struct {
		model any
		name  string
	}{
		{providedChoice{}, "providedChoice"},
		{providedChoiceHolder{}, "providedChoiceHolder"},
		{configuredChoiceHolder{}, "configuredChoiceHolder"},
	} {
		for _, responseFirst := range []bool{true, false} {
			t.Run(tc.name+"/response first "+strconv.FormatBool(responseFirst), func(t *testing.T) {
				t.Parallel()
				spec := rfSpec(t, func(app *fiber.App) {
					if responseFirst {
						Doc(app.Get("/a", listUsers)).Returns(fiber.StatusOK, tc.model)
					}
					Doc(app.Post("/b", listUsers)).Accepts(tc.model)
					if !responseFirst {
						Doc(app.Get("/a", listUsers)).Returns(fiber.StatusOK, tc.model)
					}
				}, cfg)
				require.Equal(t, componentRef(tc.name), contentSchema(t, rfResp(t, spec, "/a", "get", "200")))
				require.Equal(t, componentRef(tc.name+"_request"), contentSchema(t, requireMap(t, modelOperation(t, spec, "/b", "post")["requestBody"])))
				schemas := modelSchemas(t, spec)
				response, err := json.Marshal(schemas[tc.name])
				require.NoError(t, err)
				require.NotContains(t, string(response), "_request", "the response describes the query field's struct as a response")
				request, err := json.Marshal(schemas[tc.name+"_request"])
				require.NoError(t, err)
				require.Contains(t, string(request), "_request")
				require.NotContains(t, requireMap(t, requireMap(t, schemas["choiceInner_request"])["properties"]), "Page")
				require.Contains(t, requireMap(t, requireMap(t, schemas["choiceInner"])["properties"]), "Page")
			})
		}
	}
}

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
			got, ok := defaultSchemaType(tc.schema, "string")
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
	got, ok := asMap(plain)
	require.True(t, ok)
	require.Equal(t, plain, got)

	got, ok = asMap(namedMap{"type": "object"})
	require.True(t, ok)
	require.Equal(t, map[string]any{"type": "object"}, got)

	got, ok = asMap(namedMap(nil))
	require.True(t, ok)
	require.Empty(t, got)

	for _, v := range []any{nil, "x", 1, otherMap{"a": "b"}, map[int]any{1: 1}, []string{}, struct{}{}} {
		_, ok = asMap(v)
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
			require.Equal(t, want, responseDescription(code))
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
			got, ok := defaultSchemaType(map[string]any{"enum": enum}, "string")
			require.False(t, ok)
			require.Empty(t, got)
		})
	}
	got, ok := defaultSchemaType(map[string]any{"enum": []int{1, 2}}, "string")
	require.True(t, ok, "a plain integer enum keeps its type")
	require.Equal(t, "integer", got)
}

// sizes is a list of ints that marshals itself as strings.
type sizes []int

func (sizes) MarshalJSON() ([]byte, error) { return []byte(`["small","large"]`), nil }

func Test_DefaultType_ListThatMarshalsItself(t *testing.T) {
	t.Parallel()
	_, ok := defaultSchemaType(map[string]any{"enum": sizes{1, 2}}, "string")
	require.False(t, ok, "its JSON type is not its elements' kind")
	typ, ok := defaultSchemaType(map[string]any{"enum": []int{1, 2}}, "string")
	require.True(t, ok)
	require.Equal(t, "integer", typ)
}

type hiddenTenant struct {
	Tenant string `json:"tenant" header:"X-Tenant" validate:"required" openapi:"-"`
	Name   string `json:"name" validate:"required"`
}

func Test_OpenAPI_HiddenFieldLeavesEveryDocument(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/accepts", listUsers)).Accepts(hiddenTenant{}).Returns(fiber.StatusOK, hiddenTenant{})
		Doc(app.Get("/params", listUsers)).Params(ParamInHeader, hiddenTenant{})
	})
	schema := requireMap(t, modelSchemas(t, spec)["hiddenTenant"])
	require.NotContains(t, requireMap(t, schema["properties"]), "tenant")
	require.Equal(t, []any{"name"}, schema["required"])
	require.NotContains(t, chainParams(t, modelOperation(t, spec, "/params", "get")), "header:X-Tenant")
}

type shadowedRole struct {
	Role int `json:"role" query:"role"`
}

type hiddenSecret struct {
	Value string `json:"value"`
}

// hiddenRole hides a role that shadows the one of the struct it embeds: encoding/json and the query binder fill
// the hidden field alone, so no document names role, typed after the shadowed field.
type hiddenRole struct {
	Role   string       `json:"role" query:"role" openapi:"-"`
	Secret hiddenSecret `json:"secret" openapi:"-"`
	Name   string       `json:"name" query:"name"`
	shadowedRole
}

type secretToken struct {
	Token string `json:"token" query:"token"`
}

type deepToken struct {
	Token int `json:"token" query:"token"`
}

type tokenWrap struct {
	deepToken
}

// hiddenTokenEmbed hides an embedded struct whose token shadows the token embedded a level deeper.
type hiddenTokenEmbed struct {
	secretToken `openapi:"-"`
	Name        string `json:"name" query:"name"`
	tokenWrap
}

func Test_OpenAPI_HiddenFieldShadowsDeeperFieldsOfItsName(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/role", listUsers)).Accepts(hiddenRole{}).Returns(fiber.StatusOK, hiddenRole{})
		Doc(app.Post("/token", listUsers)).Accepts(hiddenTokenEmbed{})
		Doc(app.Get("/role", listUsers)).Params(ParamInQuery, hiddenRole{})
		Doc(app.Get("/token", listUsers)).Params(ParamInQuery, hiddenTokenEmbed{})
	})
	schemas := modelSchemas(t, spec)
	require.NotContains(t, schemas, "hiddenSecret", "the type of a hidden field gets no component")
	for model, name := range map[string]string{"hiddenRole": "role", "hiddenTokenEmbed": "token"} {
		schema := requireMap(t, schemas[model])
		require.NotContains(t, requireMap(t, schema["properties"]), name, model)
		require.Equal(t, []any{"name"}, schema["required"], model)
	}
	for path, name := range map[string]string{"/role": "query:role", "/token": "query:token"} {
		params := chainParams(t, modelOperation(t, spec, path, "get"))
		require.NotContains(t, params, name, path)
		require.Contains(t, params, "query:name", path)
	}
}

// hiddenRoleUnbound and the three types after it hide a field ahead of the role of shadowedRole. For a key, the query
// binder fills the shallowest field the key names, by its tag name, else its Go name, in any case, and it sees no
// field tagged "-".
type hiddenRoleUnbound struct {
	Role string `query:"-" openapi:"-"`
	shadowedRole
}

type hiddenRoleRenamed struct {
	Role string `query:"r" openapi:"-"`
	shadowedRole
}

type hiddenRoleKey struct {
	X string `query:"role" openapi:"-"`
	shadowedRole
}

type hiddenRoleUntagged struct {
	Role string `openapi:"-"`
	shadowedRole
}

// roleThenHidden and hiddenThenRole have two fields of the key role, of which the binder fills the first.
type roleThenHidden struct {
	Role int `query:"role"`
	X    int `query:"role" openapi:"-"`
}

type hiddenThenRole struct {
	X    int `query:"role" openapi:"-"`
	Role int `query:"role"`
}

// hiddenSliceArrayRole and hiddenStringMapRole hide a field of the key role ahead of shadowedRole: a slice of arrays
// and a map with string keys, which the binder keeps, so the field takes the key.
type hiddenSliceArrayRole struct {
	X [][2]int `query:"role" openapi:"-"`
	shadowedRole
}

type hiddenStringMapRole struct {
	X map[string]int `query:"role" openapi:"-"`
	shadowedRole
}

// cookieRoles hides the cookie Role, which the cookie binder tells apart from role: it matches a tagged name as written.
type cookieRoles struct {
	Upper int `cookie:"Role" openapi:"-"`
	Lower int `cookie:"role"`
}

func Test_OpenAPI_HiddenParameterShadowsTheKeyTheBinderFills(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		model      any
		name       string
		in         ParamLocation // ParamInQuery when empty
		role       []int         // the index of the role that is not hidden
		documented bool
		bindFails  bool
	}{
		{name: "a field the binder does not see", model: hiddenRoleUnbound{}, role: []int{1, 0}, documented: true},
		{name: "a field of another name", model: hiddenRoleRenamed{}, role: []int{1, 0}, documented: true},
		{name: "a field the key names by its tag", model: hiddenRoleKey{}, role: []int{1, 0}},
		{name: "a field the key names by its Go name", model: hiddenRoleUntagged{}, role: []int{1, 0}},
		{name: "a later field of the key in one struct", model: roleThenHidden{}, role: []int{0}, documented: true},
		{name: "an earlier field of the key in one struct", model: hiddenThenRole{}, role: []int{1}},
		{name: "a cookie of another case", model: cookieRoles{}, in: ParamInCookie, role: []int{1}, documented: true},
		// The binder keeps the field, fails to convert its elements and fills no role.
		{name: "a slice of arrays", model: hiddenSliceArrayRole{}, role: []int{1, 0}, bindFails: true},
		{name: "a map with string keys", model: hiddenStringMapRole{}, role: []int{1, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := cmp.Or(tc.in, ParamInQuery)
			app := fiber.New()
			Doc(app.Get("/x", listUsers)).Params(in, tc.model)
			_, documented := chainParams(t, modelOperation(t, modelSpec(t, app), "/x", "get"))[string(in)+":role"]
			require.Equal(t, tc.documented, documented, "role documented")
			v := reflect.New(reflect.TypeOf(tc.model))
			c := apptest.Ctx(t, app)
			var err error
			if in == ParamInCookie {
				c.Request().Header.SetCookie("role", "7")
				err = c.Bind().Cookie(v.Interface())
			} else {
				c.Request().URI().SetQueryString("role=7")
				err = c.Bind().Query(v.Interface())
			}
			require.Equal(t, tc.bindFails, err != nil, "bind error: %v", err)
			require.Equal(t, tc.documented, v.Elem().FieldByIndex(tc.role).Int() == 7, "filled by the binder")
		})
	}
}

// TenantBase is embedded by the tenant models below, whose own field takes the header in another case: the header
// binders match a name in any case and fill the shallower field.
type TenantBase struct {
	TenantID int `header:"x-tenant"` //nolint:tagliatelle // lower case on purpose: the binders match X-Tenant to it too
}

type tenantOverride struct {
	Tenant string `header:"X-Tenant"`
	TenantBase
}

type hiddenTenantOverride struct {
	Tenant string `header:"X-Tenant" openapi:"-"`
	TenantBase
}

// tenantTwice reaches TenantBase twice, through tenantWrap and directly: two of its embedded structs promote x-tenant,
// so the binders fill neither TenantID, however deep each is. hiddenTenantTwice hides the shallower one.
type tenantWrap struct{ TenantBase }

type tenantTwice struct {
	tenantWrap
	TenantBase
}

type hiddenTenantTwice struct {
	tenantWrap
	TenantBase `openapi:"-"`
}

// skippedHeaders holds no parameter: a field the binder does not see and a hidden one.
type skippedHeaders struct {
	Skipped string `header:"-"`
	Hidden  string `header:"X-Hidden" openapi:"-"`
}

func Test_OpenAPI_ParameterHelpersLeaveOutSkippedFields(t *testing.T) {
	t.Parallel()
	typ := reflect.TypeFor[skippedHeaders]()
	skipped := typ.Field(0)
	require.Empty(t, bindKey(&skipped, fiber.BindSourceHeader), "a field the binder does not see has no key")
	require.Empty(t, newSchemaRegistry(&Config{}, dialect{}).binderFieldsOf(typ, fiber.BindSourceHeader))
}

func Test_OpenAPI_HeaderInAnyCaseDocumentsTheFieldTheBinderFills(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	echo := func(req *tenantOverride) (*userResponse, error) {
		return &userResponse{Echo: req.Tenant + "," + strconv.Itoa(req.TenantID)}, nil
	}
	Doc(app.Get("/params", listUsers)).Params(ParamInHeader, tenantOverride{})
	Doc(app.Get("/params/hidden", listUsers)).Params(ParamInHeader, hiddenTenantOverride{})
	Doc(app.Get("/params/twice", listUsers)).Params(ParamInHeader, tenantTwice{})
	Doc(app.Get("/params/twice/hidden", listUsers)).Params(ParamInHeader, hiddenTenantTwice{})
	Typed(app, fiber.MethodGet, "/typed", func(_ fiber.Ctx, req *tenantOverride) (*userResponse, error) { return echo(req) })
	Typed(app, fiber.MethodGet, "/typed/hidden", func(_ fiber.Ctx, req *hiddenTenantOverride) (*userResponse, error) {
		return echo((*tenantOverride)(req))
	})
	spec := modelSpec(t, app)
	for _, tc := range []struct {
		path, key, typ string // the tenant header documented and its type; key "" for none
	}{
		{path: "/params", key: "header:X-Tenant", typ: "string"},
		{path: "/params/hidden"},
		{path: "/params/twice"},
		{path: "/params/twice/hidden"},
		{path: "/typed", key: "header:X-Tenant", typ: "string"},
		{path: "/typed/hidden"},
	} {
		params := chainParams(t, modelOperation(t, spec, tc.path, "get"))
		var tenants []string
		for key := range params {
			if strings.EqualFold(key, "header:x-tenant") {
				tenants = append(tenants, key)
			}
		}
		if tc.key == "" {
			require.Empty(t, tenants, tc.path)
			continue
		}
		require.Equal(t, []string{tc.key}, tenants, tc.path)
		require.Equal(t, tc.typ, requireMap(t, params[tc.key]["schema"])["type"], tc.path)
	}
	// What the binders fill: Tenant, also where it is hidden, and never TenantID.
	for _, path := range []string{"/typed", "/typed/hidden"} {
		apptest.ExpectBody(t, app, apptest.Req(fiber.MethodGet, path, apptest.WithHeader("x-tenant", "acme")), fiber.StatusOK, `{"echo":"acme,0"}`)
	}
	var bound tenantOverride
	c := apptest.Ctx(t, app)
	c.Request().Header.Set("x-tenant", "acme")
	require.NoError(t, c.Bind().Header(&bound))
	require.Equal(t, tenantOverride{Tenant: "acme"}, bound)
	var twice tenantTwice
	c.Request().Header.Set("x-tenant", "7")
	require.NoError(t, c.Bind().Header(&twice))
	require.Equal(t, tenantTwice{}, twice, "two embedded structs promote x-tenant: the binder fills neither")
}
