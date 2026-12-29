package openapi

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"maps"
	"math/big"
	"mime/multipart"
	"net"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/shamaton/msgpack/v3"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// point has an UnmarshalText, so the binder reads it from a text, "1:2", and ignores its fields.
type point struct{ X, Y int }

func (p *point) UnmarshalText(text []byte) error {
	_, err := fmt.Sscanf(string(text), "%d:%d", &p.X, &p.Y)
	return err //nolint:wrapcheck // the decoder reports the error as its own
}

// Marker is read from a text too. It is embedded below, and the binder promotes none of its fields.
type Marker struct{ Lat, Lon int }

func (m *Marker) UnmarshalText(text []byte) error {
	_, err := fmt.Sscanf(string(text), "%d:%d", &m.Lat, &m.Lon)
	return err //nolint:wrapcheck // the decoder reports the error as its own
}

type priceFilter struct {
	Raw      any            `query:"raw" form:"raw" header:"Raw" cookie:"raw"`
	Range    *priceRange    `query:"range" form:"range" header:"Range" cookie:"range"`
	Labels   map[string]int `query:"labels" form:"labels" header:"Labels" cookie:"labels"`
	Brand    string         `json:"brand,omitempty" query:"brand,required" form:"brand,required" header:"Brand,required" cookie:"brand,required"`
	MinPrice int            `json:"price" query:"min_price" form:"min_price" header:"Min-Price" cookie:"min_price" validate:"min=1"`
	Page     int            // read by its Go name
}

type priceRange struct {
	From int `query:"from" form:"from" header:"From" cookie:"from"`
}

// spanParams nests one type twice and has a required value below a pointer.
type spanParams struct {
	Span *spanFilter `header:"Span"`
}

type spanFilter struct {
	Low  spanEnd `header:"Low"`
	High spanEnd `header:"High"`
}

type spanEnd struct {
	At int `header:"At,required"`
}

type filterItem struct {
	Name string `query:"name" form:"name" header:"Name" cookie:"name"`
}

type nestedFilter struct {
	Optional *priceFilter      `query:"optional" form:"optional" header:"X-Optional" cookie:"optional"`
	Meta     map[string]string `query:"meta" form:"meta" header:"X-Meta" cookie:"meta"`
	Items    []filterItem      `query:"items" form:"items" header:"X-Items" cookie:"items"`
	Filter   priceFilter       `query:"filter" form:"filter" header:"X-Filter" cookie:"filter" openapi:"description:What to list"`
}

// bindFrom binds a T from pairs of names and values sent from a location, or in a form for "form".
func bindFrom[T any](t *testing.T, in string, pairs ...string) (T, error) {
	t.Helper()
	var out T
	c := apptest.Ctx(t, fiber.New())
	request := &c.RequestCtx().Request
	args := &fasthttp.Args{}
	for name, value := range apptest.Pairs(pairs) {
		switch in {
		case "header":
			request.Header.Add(name, value)
		case "cookie":
			request.Header.SetCookie(name, value)
		default:
			args.Add(name, value)
		}
	}
	var err error
	switch in {
	case "header":
		err = c.Bind().Header(&out)
	case "cookie":
		err = c.Bind().Cookie(&out)
	case "query":
		request.URI().SetQueryStringBytes(args.QueryString())
		err = c.Bind().Query(&out)
	default:
		request.Header.SetMethod(fiber.MethodPost)
		request.Header.SetContentType(fiber.MIMEApplicationForm)
		request.SetBody(args.QueryString())
		err = c.Bind().Form(&out)
	}
	return out, err
}

// paramsOf documents model as the parameters of a location and returns them by "in:name", with the components.
func paramsOf(t *testing.T, in ParamLocation, path string, model any, cfg ...Config) (params, schemas map[string]map[string]any) { //nolint:nonamedreturns // two maps read better named
	t.Helper()
	app := fiber.New()
	Doc(app.Get(path, listUsers)).Params(in, model)
	spec := modelSpec(t, app, cfg...)
	documented := strings.NewReplacer(":id", "{id}", ":raw", "{raw}").Replace(path)
	params = chainParams(t, modelOperation(t, spec, documented, "get"))
	return params, componentsOf(t, spec)
}

func componentsOf(t *testing.T, spec map[string]any) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	components, ok := spec["components"].(map[string]any)
	if !ok {
		return out
	}
	schemas, ok := components["schemas"].(map[string]any)
	if !ok {
		return out
	}
	for name, schema := range schemas {
		out[name] = requireMap(t, schema)
	}
	return out
}

// formOf documents model as a form body and returns its media type entry and the schema of the model.
func formOf(t *testing.T, model any) (entry, schema map[string]any) { //nolint:nonamedreturns // two maps read better named
	t.Helper()
	app := fiber.New()
	Doc(app.Post("/x", listUsers)).Accepts(model, fiber.MIMEApplicationForm)
	return formEntry(t, modelSpec(t, app), "/x", fiber.MIMEApplicationForm)
}

func formEntry(t *testing.T, spec map[string]any, path, mediaType string) (entry, schema map[string]any) { //nolint:nonamedreturns // two maps read better named
	t.Helper()
	body := requireMap(t, modelOperation(t, spec, path, "post")["requestBody"])
	entry = requireMap(t, requireMap(t, body["content"])[mediaType])
	schema = requireMap(t, entry["schema"])
	if ref, isRef := schema["$ref"].(string); isRef {
		schema = componentsOf(t, spec)[strings.TrimPrefix(ref, componentsSchemasRef)]
	}
	return entry, schema
}

var (
	integerSchema = map[string]any{"type": "integer"}
	stringSchema  = map[string]any{"type": "string"}
)

func Test_OpenAPI_NestedQueryParameters(t *testing.T) {
	t.Parallel()
	params, schemas := paramsOf(t, ParamInQuery, "/x", nestedFilter{})

	filter := params["query:filter"]
	require.Equal(t, "deepObject", filter["style"])
	require.Equal(t, true, filter["explode"])
	require.Equal(t, true, filter["required"], "filter[brand] is required")
	require.Equal(t, "What to list", filter["description"])
	require.Equal(t, componentRef("priceFilter_query"), filter["schema"])

	optional := params["query:optional"]
	require.Equal(t, "deepObject", optional["style"])
	require.Equal(t, false, optional["required"], "the binder requires nothing below a nil pointer")

	require.Equal(t, "deepObject", params["query:meta"]["style"])
	require.Equal(t, map[string]any{"type": "object", "additionalProperties": stringSchema}, params["query:meta"]["schema"])

	// OpenAPI has no style for a list of objects; its items still have the names the binder reads.
	require.NotContains(t, params["query:items"], "style")
	require.Equal(t, map[string]any{"type": "array", "items": componentRef("filterItem_query")}, params["query:items"]["schema"])

	require.Equal(t, map[string]any{
		"type":     "object",
		"required": []any{"brand"},
		"properties": map[string]any{
			"min_price": map[string]any{"type": "integer", "minimum": float64(1)},
			"brand":     stringSchema,
			"Page":      integerSchema,
			"range":     componentRef("priceRange_query"),
			"labels":    map[string]any{"type": "object", "additionalProperties": integerSchema},
		},
	}, schemas["priceFilter_query"])
	require.NotContains(t, schemas, "priceFilter", "no component names the fields by json tags")

	bound, err := bindFrom[nestedFilter](t, "query", "filter[min_price]", "5", "filter[brand]", "a", "filter[Page]", "2",
		"filter[range][from]", "3", "meta[a]", "b", "items[0][name]", "n")
	require.NoError(t, err)
	require.Equal(t, nestedFilter{
		Filter: priceFilter{MinPrice: 5, Brand: "a", Page: 2, Range: &priceRange{From: 3}},
		Meta:   map[string]string{"a": "b"},
		Items:  []filterItem{{Name: "n"}},
	}, bound)
	_, err = bindFrom[nestedFilter](t, "query", "filter[min_price]", "5")
	require.ErrorContains(t, err, "filter.brand is empty")
}

// No style writes an object in a header or a cookie the way the binder reads one, so each nested field is a parameter
// under its dotted name.
func Test_OpenAPI_NestedHeaderAndCookieParameters(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in       ParamLocation
		names    []string
		required string
		pairs    []string
	}{
		{
			in: ParamInHeader, required: "header:X-Filter.Brand",
			names: []string{
				"header:X-Filter.Range.From", "header:X-Filter.Min-Price", "header:X-Filter.Brand", "header:X-Filter.Page",
				"header:X-Optional.Range.From", "header:X-Optional.Min-Price", "header:X-Optional.Brand", "header:X-Optional.Page",
			},
			pairs: []string{"X-Filter.Range.From", "3", "X-Filter.Min-Price", "5", "X-Filter.Brand", "a", "X-Filter.Page", "2"},
		},
		{
			in: ParamInCookie, required: "cookie:filter.brand",
			names: []string{
				"cookie:filter.range.from", "cookie:filter.min_price", "cookie:filter.brand", "cookie:filter.Page",
				"cookie:optional.range.from", "cookie:optional.min_price", "cookie:optional.brand", "cookie:optional.Page",
			},
			pairs: []string{"filter.range.from", "3", "filter.min_price", "5", "filter.brand", "a", "filter.Page", "2"},
		},
	} {
		t.Run(string(tc.in), func(t *testing.T) {
			t.Parallel()
			params, schemas := paramsOf(t, tc.in, "/x", nestedFilter{})
			names := make([]string, 0, len(params))
			for name, param := range params {
				names = append(names, name)
				require.Equal(t, name == tc.required, param["required"], "%s required", name)
			}
			require.ElementsMatch(t, tc.names, names)
			require.Empty(t, schemas)

			bound, err := bindFrom[nestedFilter](t, string(tc.in), tc.pairs...)
			require.NoError(t, err)
			require.Equal(t, nestedFilter{Filter: priceFilter{MinPrice: 5, Brand: "a", Page: 2, Range: &priceRange{From: 3}}}, bound)
		})
	}
}

// treeFilter contains itself, so its fields have no last level.
type treeFilter struct {
	Child *treeFilter `query:"child" header:"Child"`
	Name  string      `query:"name" header:"Name"`
}

type treeParams struct {
	Tree treeFilter `query:"tree" header:"Tree"`
}

func Test_OpenAPI_RecursiveNestedParameters(t *testing.T) {
	t.Parallel()
	params, schemas := paramsOf(t, ParamInQuery, "/x", treeParams{})
	require.Equal(t, componentRef("treeFilter_query"), params["query:tree"]["schema"])
	require.Equal(t, componentRef("treeFilter_query"), requireMap(t, schemas["treeFilter_query"]["properties"])["child"])
	params, _ = paramsOf(t, ParamInHeader, "/x", treeParams{})
	require.Len(t, params, 1)
	require.Contains(t, params, "header:Tree.Name")

	params, _ = paramsOf(t, ParamInHeader, "/x", spanParams{})
	require.Len(t, params, 2, "a type nested twice does not lead back to itself")
	for _, name := range []string{"header:Span.Low.At", "header:Span.High.At"} {
		require.Equal(t, false, params[name]["required"], "%s is below a nil pointer", name)
	}
	_, err := bindFrom[spanParams](t, "header")
	require.NoError(t, err)
}

func Test_OpenAPI_NestedFormFields(t *testing.T) {
	t.Parallel()
	deepObject := map[string]any{"style": "deepObject", "explode": true}
	entry, schema := formOf(t, nestedFilter{})
	require.Equal(t, map[string]any{"filter": deepObject, "optional": deepObject, "meta": deepObject}, entry["encoding"])
	require.Equal(t, []any{"filter"}, schema["required"], "filter[brand] is required")

	bound, err := bindFrom[nestedFilter](t, "form", "filter[min_price]", "5", "filter[brand]", "a", "meta[a]", "b")
	require.NoError(t, err)
	require.Equal(t, nestedFilter{Filter: priceFilter{MinPrice: 5, Brand: "a"}, Meta: map[string]string{"a": "b"}}, bound)

	entry, _ = formOf(t, filterItem{})
	require.NotContains(t, entry, "encoding")

	entry, schema = formOf(t, struct {
		Item filterItem `form:"item"`
	}{})
	require.Equal(t, map[string]any{"item": deepObject}, entry["encoding"])
	require.Contains(t, schema["properties"], "item")

	_, schema = formOf(t, titledForm{})
	require.Equal(t, map[string]any{"type": "object", "title": "A form", "properties": map[string]any{"name": stringSchema}}, schema)

	// The encoding a route sets itself wins, and a response has none.
	app := fiber.New()
	custom := map[string]any{"filter": map[string]any{"contentType": "application/json"}}
	Doc(app.Post("/x", listUsers)).Returns(fiber.StatusOK, nestedFilter{}, fiber.MIMEApplicationForm).apply(func(op *Operation) {
		op.RequestBody = &RouteRequestBody{Content: map[string]RouteMediaType{
			fiber.MIMEMultipartForm: {Schema: nestedFilter{}, Encoding: custom},
		}}
	})
	spec := modelSpec(t, app)
	entry, _ = formEntry(t, spec, "/x", fiber.MIMEMultipartForm)
	require.Equal(t, map[string]any{"filter": custom["filter"], "optional": deepObject, "meta": deepObject}, entry["encoding"])
	response := requireMap(t, requireMap(t, modelOperation(t, spec, "/x", "post")["responses"])["200"])
	require.NotContains(t, requireMap(t, requireMap(t, response["content"])[fiber.MIMEApplicationForm]), "encoding")
}

// titledForm has a field for the query only, which a form leaves out.
type titledForm struct {
	_     struct{} `openapi:"title:A form"` //nolint:revive // the middleware reads it
	Name  string   `form:"name"`
	Trace string   `query:"trace"`
}

// binderOptions are fields whose location tags carry the binder's options.
type binderOptions struct {
	Optional time.Time `form:"optional" query:"optional"`
	Ratio    *float64  `form:"ratio,default:1.5" query:"ratio,default:1.5"`
	Name     string    `form:"name,required" query:"name,required"`
	Order    string    `form:"order,default:asc" query:"order,default:asc" openapi:"default:desc"`
	Hue      hue       `form:"hue,default:red" query:"hue,default:red"`
	Tags     []string  `form:"tags,default:a|b" query:"tags,default:a|b"`
	Hues     []hue     `form:"hues,default:red|blue" query:"hues,default:red|blue"`
	Page     int       `form:"page,default:3" query:"page,default:3" validate:"required,min=1"`
	Bad      int       `form:"bad,default:x" query:"bad,default:x"`
	Tenth    float32   `form:"tenth,default:0.1" query:"tenth,default:0.1"`
	Tiny     float32   `form:"tiny,default:1e-50" query:"tiny,default:1e-50"`
	Count    uint8     `form:"count,default:7" query:"count,default:7"`
	Exact    bool      `form:"exact,default:true" query:"exact,default:true"`
	Flag     bool      `form:"flag,default:on" query:"flag,default:on"`
}

// hue changes a text when it reads one. A default skips that, so it is no example of a text to send.
type hue string

func (h *hue) UnmarshalText(text []byte) error {
	*h = "hue " + hue(text)
	return nil
}

func Test_OpenAPI_BinderTagOptions(t *testing.T) {
	t.Parallel()
	want := map[string]any{
		"page":  map[string]any{"type": "integer", "default": float64(3), "minimum": float64(1)},
		"tags":  map[string]any{"type": "array", "items": stringSchema, "default": []any{"a", "b"}},
		"exact": map[string]any{"type": "boolean", "default": true},
		"order": map[string]any{"type": "string", "default": "desc"},
		"bad":   integerSchema,
		"tenth": map[string]any{"type": "number", "default": 0.1},
		"tiny":  map[string]any{"type": "number", "default": float64(0)},
		"count": map[string]any{"type": "integer", "default": float64(7)},
		"flag":  map[string]any{"type": "boolean", "default": true},
		"hue":   stringSchema,
		"hues":  map[string]any{"type": "array", "items": stringSchema},
	}
	_, form := formOf(t, binderOptions{})
	require.Equal(t, []any{"name"}, form["required"], "a default stands in for a missing page")
	props := requireMap(t, form["properties"])
	params, _ := paramsOf(t, ParamInQuery, "/x", binderOptions{})
	for name, schema := range want {
		require.Equal(t, schema, props[name], name)
		require.Equal(t, schema, params["query:"+name]["schema"], name)
	}
	require.InDelta(t, 1.5, requireMap(t, props["ratio"])["default"], 0)
	require.InDelta(t, 1.5, requireMap(t, params["query:ratio"]["schema"])["default"], 0)
	for name, param := range params {
		require.Equal(t, name == "query:name", param["required"], "%s required", name)
	}

	for _, in := range []string{"form", "query"} {
		bound, err := bindFrom[binderOptions](t, in, "name", "n")
		require.NoError(t, err)
		require.Equal(t, 3, bound.Page)
		require.Equal(t, uint8(7), bound.Count)
		require.Equal(t, []string{"a", "b"}, bound.Tags)
		require.True(t, bound.Exact)
		require.True(t, bound.Flag)
		require.Equal(t, hue("red"), bound.Hue)
		require.Equal(t, []hue{"red", "blue"}, bound.Hues)
		_, err = bindFrom[binderOptions](t, in, "page", "1")
		require.ErrorContains(t, err, "name is empty")
	}
	// Text that is no value of the type is no default.
	type badDefaults struct {
		Sizes []int      `query:"sizes,default:1|x"`
		Limit ruledLimit `query:"limit,default:x"`
		Huge  float32    `query:"huge,default:1e50"`
		Hex   float64    `query:"hex,default:0x1p0"`
	}
	params, _ = paramsOf(t, ParamInQuery, "/x", badDefaults{})
	for _, name := range []string{"limit", "huge", "hex"} {
		require.NotContains(t, params["query:"+name]["schema"], "default", name)
	}
	require.Equal(t, map[string]any{"type": "array", "items": integerSchema}, params["query:sizes"]["schema"])
	// A JSON body reads no such option.
	app := fiber.New()
	type jsonOptions struct {
		Name string `json:"name,omitempty,required,default:x"` //nolint:revive,staticcheck // options encoding/json ignores
	}
	Doc(app.Post("/x", listUsers)).Accepts(jsonOptions{})
	require.Equal(t, map[string]any{"type": "object", "properties": map[string]any{"name": stringSchema}}, componentsOf(t, modelSpec(t, app))["jsonOptions"])
}

type ruledLimit struct {
	Max int `query:"max" validate:"required"`
}

type ruledTags struct {
	Tags []string `query:"tags" validate:"dive,required"`
}

// ruledFilters hold structs with validate rules, which the validator reaches unless a tag keeps it out.
type ruledFilters struct {
	Pointer *ruledLimit `query:"pointer"`
	Dived   ruledTags   `query:"dived"`
	Checked ruledLimit  `query:"checked"`
	Skipped ruledLimit  `query:"skipped" validate:"omitempty"`
	Outer   ruledOuter  `query:"outer" validate:"omitempty"`
	Asked   ruledAsked  `query:"asked" validate:"omitempty"`
}

// ruledOuter holds a struct whose rules the validator skips with it.
type ruledOuter struct {
	Inner ruledLimit `query:"inner"`
}

// ruledAsked requires a field by an option of the binder, which reads no validate tag.
type ruledAsked struct {
	Inner struct {
		Max int `query:"max,required"`
	} `query:"inner"`
}

func Test_OpenAPI_NestedRulesRequireTheParameter(t *testing.T) {
	t.Parallel()
	params, _ := paramsOf(t, ParamInQuery, "/x", ruledFilters{})
	require.Len(t, params, 6)
	for name, param := range params {
		require.Equal(t, name == "query:checked" || name == "query:asked", param["required"], name)
	}
}

// emptyDefaults are required fields with defaults. The validator refuses the ones that leave a zero value.
type emptyDefaults struct {
	Set  *int      `query:"set,default:0" validate:"required"`
	Name string    `query:"name,default:a" validate:"required"`
	List []int     `query:"list,default:0" validate:"required"`
	Zero int       `query:"zero,default:0" validate:"required"`
	Rate float64   `query:"rate,default:0.0" validate:"required"`
	Text textLevel `query:"text,default:0" validate:"required"`
	Tiny float32   `query:"tiny,default:1e-50" validate:"required"`
	Off  bool      `query:"off,default:false" validate:"required"`
}

// textLevel reads itself from a text, which a default skips.
type textLevel int

func (l *textLevel) UnmarshalText(text []byte) error {
	*l = textLevel(len(text))
	return nil
}

func Test_OpenAPI_EmptyDefaultLeavesTheParameterRequired(t *testing.T) {
	t.Parallel()
	bound, err := bindFrom[emptyDefaults](t, "query", "other", "1")
	require.NoError(t, err)
	value := reflect.ValueOf(bound)
	params, _ := paramsOf(t, ParamInQuery, "/x", emptyDefaults{})
	for i := range value.NumField() {
		name, _, _ := strings.Cut(value.Type().Field(i).Tag.Get("query"), ",")
		require.Equal(t, value.Field(i).IsZero(), params["query:"+name]["required"], name)
	}
	require.Equal(t, true, params["query:zero"]["required"])
	require.Equal(t, false, params["query:set"]["required"])
}

// binderValues are fields of types the binder reads differently from encoding/json.
type binderValues struct {
	Raws   map[string][]byte  `query:"raws" form:"raws" header:"-" cookie:"-" uri:"-"`
	AtsBy  map[string][]point `query:"ats_by" form:"ats_by" header:"-" cookie:"-" uri:"-"`
	Ats    []point            `query:"ats" header:"Ats" cookie:"ats" uri:"ats" form:"ats"`
	Raw    []byte             `query:"raw" header:"Raw" cookie:"raw" uri:"raw" form:"raw" validate:"max=2"`
	At     point              `query:"at" header:"At" cookie:"at" uri:"at" form:"at"`
	Marker                    // read from one text, under its type's name
	Level  marshaledLevel     `query:"level" header:"Level" cookie:"level" uri:"level" form:"level"`
}

// marshaledLevel writes itself as a text. The binder looks only for an UnmarshalText, so it reads the number.
type marshaledLevel int

func (marshaledLevel) MarshalText() ([]byte, error) { return []byte("high"), nil }

func Test_OpenAPI_BinderValueTypes(t *testing.T) {
	t.Parallel()
	integers := map[string]any{"type": "array", "items": integerSchema}
	want := map[string]any{
		"at":     stringSchema,
		"raw":    map[string]any{"type": "array", "items": integerSchema, "maxItems": float64(2)},
		"level":  integerSchema,
		"Marker": stringSchema,
	}
	// The binder reads a list of structs by index, even when each is a text, so a header or a cookie has no parameter
	// for it.
	withMap := func(m map[string]any) map[string]any {
		out := map[string]any{
			"raws": map[string]any{"type": "object", "additionalProperties": integers},
			"ats":  map[string]any{"type": "array", "items": stringSchema},
			"ats_by": map[string]any{
				"type": "object", "additionalProperties": map[string]any{"type": "array", "items": stringSchema},
			},
		}
		maps.Copy(out, m)
		return out
	}
	for _, in := range []ParamLocation{ParamInQuery, ParamInHeader, ParamInCookie} {
		t.Run(string(in), func(t *testing.T) {
			t.Parallel()
			params, _ := paramsOf(t, in, "/x", binderValues{})
			got := map[string]any{}
			for name, param := range params {
				got[strings.TrimPrefix(name, string(in)+":")] = param["schema"]
			}
			expected := want
			switch in {
			case ParamInQuery:
				expected = withMap(want)
			case ParamInHeader:
				expected = map[string]any{}
				for name, schema := range want {
					expected[strings.ToUpper(name[:1])+name[1:]] = schema // as the tags spell a header
				}
			default:
			}
			require.Equal(t, expected, got)
			pairs := []string{"at", "1:2", "raw", "1", "level", "3", "Marker", "3:4"}
			if in == ParamInQuery {
				pairs = append(pairs, "raw", "2")
			}
			bound, err := bindFrom[binderValues](t, string(in), pairs...)
			require.NoError(t, err)
			require.Equal(t, point{X: 1, Y: 2}, bound.At)
			require.Equal(t, Marker{Lat: 3, Lon: 4}, bound.Marker)
			require.Equal(t, marshaledLevel(3), bound.Level)
			require.Equal(t, byte(1), bound.Raw[0])
		})
	}
	t.Run("form", func(t *testing.T) {
		t.Parallel()
		_, schema := formOf(t, binderValues{})
		require.Equal(t, withMap(want), schema["properties"])
		bound, err := bindFrom[binderValues](t, "form", "at", "1:2", "ats[0]", "3:4", "raw", "1", "raw", "2", "raws[a]", "7", "ats_by[a]", "5:6")
		require.NoError(t, err)
		require.Equal(t, binderValues{
			At: point{X: 1, Y: 2}, Ats: []point{{X: 3, Y: 4}}, Raw: []byte{1, 2}, Raws: map[string][]byte{"a": {7}}, AtsBy: map[string][]point{"a": {{X: 5, Y: 6}}},
		}, bound)
	})
	t.Run("path", func(t *testing.T) {
		t.Parallel()
		params, _ := paramsOf(t, ParamInPath, "/x/:raw", binderValues{})
		require.Equal(t, want["raw"], params["path:raw"]["schema"])
	})
}

// TextBody embeds a type with an UnmarshalText, so it has one too. The binder still decodes the body field by field.
type TextBody struct {
	Name string `form:"name"`
	Marker
}

func Test_OpenAPI_FormBodyWithAnUnmarshalText(t *testing.T) {
	t.Parallel()
	_, schema := formOf(t, TextBody{})
	require.Equal(t, map[string]any{"Marker": stringSchema, "name": stringSchema}, schema["properties"])
	bound, err := bindFrom[TextBody](t, "form", "name", "n", "marker", "1:2")
	require.NoError(t, err)
	require.Equal(t, TextBody{Name: "n", Marker: Marker{Lat: 1, Lon: 2}}, bound)
}

// neverBound are fields the binder skips, or refuses whatever is sent for them.
type neverBound struct {
	Any      any                 `query:"any" form:"any" header:"Any"`
	Anys     [2]any              `query:"anys" form:"anys" header:"Anys"`
	AnyMap   map[string]any      `query:"any_map" form:"any_map" header:"Any-Map"`
	IntMap   map[int]string      `query:"int_map" form:"int_map" header:"Int-Map"`
	Structs  map[string]point2   `query:"structs" form:"structs" header:"Structs"`
	ListsBy  map[string][]point2 `query:"lists_by" form:"lists_by" header:"Lists-By"`
	ArraysBy map[string][2]int   `query:"arrays_by" form:"arrays_by" header:"Arrays-By"`
	MapTo    *map[string]string  `query:"map_to" form:"map_to" header:"Map-To"`
	Pointers **int               `query:"pointers" form:"pointers" header:"Pointers"`
	Dotted   string              `query:"dotted.name" form:"dotted.name" header:"Dotted-Name.X"` //nolint:tagliatelle // the dot is what no key can spell
	Kept     string              `query:"kept" form:"kept" header:"Kept"`
	Lists    [][]string          `query:"lists" form:"lists" header:"Lists"`
	Arrays   [][2]int            `query:"arrays" form:"arrays" header:"Arrays"`
	Brackets []int               `query:"brackets[]" form:"brackets[]" header:"-"`
	Array    [2]int              `query:"array" form:"array" header:"Array"`
	Pointer  uintptr             `query:"pointer" form:"pointer" header:"Pointer"`
}

type point2 struct{ X, Y int }

// anyShadow declares a field the binder skips, so the embedded struct keeps the name.
type anyShadow struct {
	Hidden any `query:"name" form:"name"`
	filterItem
}

// unexportedShadow declares an unexported field, which takes the name although the binder cannot fill it.
type unexportedShadow struct {
	name string `query:"name" form:"name"` //nolint:unused,revive // it only takes the name
	filterItem
}

// cookieShadow tags one field with the Go name of another. The cookie of that name fills the tagged one.
//
//nolint:govet // fieldalignment: the tagged field must come first to exercise shadowing
type cookieShadow struct { // betteralign:ignore - see above
	Second int `cookie:"First"`
	First  string
}

func Test_OpenAPI_NeverBoundFieldsAreLeftOut(t *testing.T) {
	t.Parallel()
	params, _ := paramsOf(t, ParamInQuery, "/x", neverBound{})
	require.Len(t, params, 1)
	require.Contains(t, params, "query:kept")
	params, _ = paramsOf(t, ParamInHeader, "/x", neverBound{})
	require.Len(t, params, 1)
	require.Contains(t, params, "header:Kept")
	_, schema := formOf(t, neverBound{})
	require.Equal(t, map[string]any{"kept": stringSchema}, schema["properties"])

	for _, key := range []string{
		"any", "any_map[a]", "int_map[1]", "structs[a][X]", "lists_by[a]", "lists_by[a][0][X]", "map_to[a]", "lists", "lists[0]", "arrays_by[a]", "anys", "anys[0]", "pointer", "pointers", "array", "array[0]",
		"arrays", "dotted.name", "dotted[name]", "brackets[]", "brackets",
	} {
		for _, in := range []string{"query", "form"} {
			bound, err := bindFrom[neverBound](t, in, key, "1")
			if err == nil {
				require.Equal(t, neverBound{}, bound, "%s in the %s", key, in)
			}
		}
	}

	params, _ = paramsOf(t, ParamInQuery, "/x", anyShadow{})
	require.Equal(t, stringSchema, params["query:name"]["schema"])
	bound, err := bindFrom[anyShadow](t, "query", "name", "n")
	require.NoError(t, err)
	require.Equal(t, "n", bound.Name)

	params, _ = paramsOf(t, ParamInQuery, "/x", unexportedShadow{})
	require.Empty(t, params)
	_, schema = formOf(t, unexportedShadow{})
	require.Empty(t, schema["properties"])
	taken, err := bindFrom[unexportedShadow](t, "form", "name", "n")
	require.NoError(t, err)
	require.Equal(t, unexportedShadow{}, taken)

	params, _ = paramsOf(t, ParamInCookie, "/x", cookieShadow{})
	require.Len(t, params, 1)
	require.Equal(t, integerSchema, params["cookie:First"]["schema"])
	second, err := bindFrom[cookieShadow](t, "cookie", "First", "1")
	require.NoError(t, err)
	require.Equal(t, cookieShadow{Second: 1}, second)

	// A typed route documents what it binds by the same rules.
	app := fiber.New()
	Typed(app, fiber.MethodGet, "/never", func(_ fiber.Ctx, _ *neverBound) (*Empty, error) { return &Empty{}, nil })
	Typed(app, fiber.MethodGet, "/shadow", func(_ fiber.Ctx, req *anyShadow) (*userResponse, error) { return &userResponse{Echo: req.Name}, nil })
	Typed(app, fiber.MethodGet, "/files", func(_ fiber.Ctx, _ *fileQuery) (*Empty, error) { return &Empty{}, nil })
	spec := modelSpec(t, app)
	require.ElementsMatch(t, []string{"query:kept", "header:Kept"}, paramKeys(t, modelOperation(t, spec, "/never", "get")))
	require.Contains(t, chainParams(t, modelOperation(t, spec, "/shadow", "get")), "query:name")
	require.Equal(t, []string{"query:name"}, paramKeys(t, modelOperation(t, spec, "/files", "get")))
	apptest.ExpectBody(t, app, "/shadow?name=n", fiber.StatusOK, `{"echo":"n"}`)

	// A configured schema says that a converter reads the type.
	params, _ = paramsOf(t, ParamInQuery, "/x", neverBound{}, Config{TypeSchemas: map[reflect.Type]any{
		reflect.TypeFor[[2]int](): map[string]any{"type": "string"},
		reflect.TypeFor[point2](): map[string]any{"type": "string"},
	}})
	require.Equal(t, stringSchema, params["query:array"]["schema"])
	require.Equal(t, map[string]any{"type": "array", "items": stringSchema}, params["query:arrays"]["schema"])
	require.Equal(t, map[string]any{"type": "object", "additionalProperties": stringSchema}, params["query:structs"]["schema"])
	require.Len(t, params, 6)
	require.Contains(t, params, "query:lists_by")
	params, _ = paramsOf(t, ParamInQuery, "/x", neverBound{}, Config{TypeSchemas: map[reflect.Type]any{
		reflect.TypeFor[[2]int](): map[string]any{"enum": []any{"1,2"}},
	}})
	require.Contains(t, params, "query:array", "a schema of its own documents a type the binder does not read, also without a type")
}

type convertedStruct struct {
	At   point2 `query:"at" header:"At" form:"at"`
	Like point2 `query:"like" header:"Like" form:"like"`
}

// A converter reads a struct from one value when its schema is no object, so the struct stays one parameter.
func Test_OpenAPI_NestedParameterWithItsOwnSchema(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		schema any
		want   map[string]any
		style  any
	}{
		{schema: map[string]any{"type": "string", "pattern": "^a$"}, want: map[string]any{"type": "string", "pattern": "^a$"}},
		{schema: map[string]any{"enum": []any{"a"}}, want: map[string]any{"type": "string", "enum": []any{"a"}}},
		{schema: time.Time{}, want: map[string]any{"type": "string", "format": "date-time"}},
		{schema: map[string]any{"type": "object", "title": "At"}, want: map[string]any{"type": "object", "title": "At"}, style: "deepObject"},
	} {
		cfg := Config{TypeSchemas: map[reflect.Type]any{reflect.TypeFor[point2](): tc.schema}}
		params, _ := paramsOf(t, ParamInQuery, "/x", convertedStruct{}, cfg)
		require.Equal(t, tc.want, params["query:at"]["schema"])
		require.Equal(t, tc.style, params["query:at"]["style"])
		params, _ = paramsOf(t, ParamInHeader, "/x", convertedStruct{}, cfg)
		require.Equal(t, tc.want, params["header:At"]["schema"])
	}
}

// The keys filter[min] are documented whenever the schema of a type can be an object's.
func Test_OpenAPI_DeepObjectFollowsTheOwnSchema(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		schema any
		style  any
	}{
		"nullable object": {schema: map[string]any{"type": []string{"object", "null"}}, style: "deepObject"},
		"properties":      {schema: map[string]any{"properties": map[string]any{"a": true}}, style: "deepObject"},
		"one of structs":  {schema: OneOf(spanEnd{}, spanFilter{}), style: "deepObject"},
		"struct":          {schema: spanEnd{}, style: "deepObject"},
		"one of values":   {schema: OneOf("", 0)},
		"value":           {schema: 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := Config{TypeSchemas: map[reflect.Type]any{reflect.TypeFor[point2](): tc.schema}}
			params, _ := paramsOf(t, ParamInQuery, "/x", convertedStruct{}, cfg)
			require.Equal(t, tc.style, params["query:at"]["style"])
		})
	}

	params, _ := paramsOf(t, ParamInQuery, "/x", struct {
		Days map[string]point2 `query:"days"`
	}{}, Config{TypeSchemas: map[reflect.Type]any{reflect.TypeFor[point2](): time.Time{}}})
	require.Equal(t, "deepObject", params["query:days"]["style"], "a map of converted values is read by its keys")
}

type fixedSchema struct{ Amount int }

func (fixedSchema) OpenAPISchema() map[string]any { return map[string]any{"type": "string"} }

func Test_OpenAPI_SchemaWithoutModelsIsOneComponent(t *testing.T) {
	t.Parallel()
	params, schemas := paramsOf(t, ParamInQuery, "/x", struct {
		Price fixedSchema `query:"price"`
	}{})
	require.Equal(t, componentRef("fixedSchema"), params["query:price"]["schema"])
	require.Len(t, schemas, 1)
}

type (
	bodyOwner struct {
		Name string `json:"name"`
	}
	bodyUser struct {
		Owner bodyOwner `json:"owner"`
	}
	traceInfo struct {
		ID    string `header:"Trace-Id"`
		Owner bodyOwner
	}
	hiddenInfo struct {
		ID string `header:"-"`
		By string
	}
)

// Only a struct that is named for the header, itself or in one of its fields, becomes parameters.
func Test_OpenAPI_HeaderLeavesOutStructsOfTheBody(t *testing.T) {
	t.Parallel()
	params, _ := paramsOf(t, ParamInHeader, "/x", struct {
		Tenant string   `header:"X-Tenant"`
		User   bodyUser `json:"user"`
		Hidden hiddenInfo
		Trace  traceInfo
		Owner  bodyOwner `header:"X-Owner"`
	}{})
	require.ElementsMatch(t, []string{"header:X-Tenant", "header:Trace.Trace-Id", "header:X-Owner.Name"}, slices.Collect(maps.Keys(params)))
}

type timesQuery struct {
	ByName map[string][]time.Time `query:"by_name"`
	Times  []time.Time            `query:"times"`
	Marker Marker                 `query:"marker"`
}

// The binder reads a list of structs that are texts, such as time.Time, only by index, so a strict route has to accept
// the indexes.
func Test_OpenAPI_StrictQueryAcceptsTheIndexesOfAListOfTexts(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodGet, "/x", func(_ fiber.Ctx, req *timesQuery) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprint(len(req.Times), len(req.ByName["a"]), req.Marker.Lat)}, nil
	}, WithStrict())
	const day = "=2020-01-02T00:00:00Z"
	apptest.ExpectBody(t, app, "/x?times[0]"+day+"&times[1]"+day+"&by_name[a]"+day+"&marker=1:2", fiber.StatusOK, `{"echo":"2 1 1"}`)
	apptest.Expect(t, app, "/x?marker[Lat]=1", fiber.StatusBadRequest)
}

type fileQuery struct {
	File  *multipart.FileHeader   `query:"file" form:"file"`
	Name  string                  `query:"name" form:"name"`
	Files []*multipart.FileHeader `query:"files" form:"files"`
}

func Test_OpenAPI_FilePartIsNoParameter(t *testing.T) {
	t.Parallel()
	params, _ := paramsOf(t, ParamInQuery, "/x", fileQuery{})
	require.Len(t, params, 1)
	require.Contains(t, params, "query:name")
	_, schema := formOf(t, fileQuery{})
	binary := map[string]any{"type": "string", "format": "binary"}
	require.Equal(t, map[string]any{
		"file": binary, "files": map[string]any{"type": "array", "items": binary}, "name": stringSchema,
	}, schema["properties"])
}

// Page is embedded below under the name of one of its own fields.
type Page struct {
	Page int `query:"page" form:"page" cookie:"page" header:"Page"`
	Size int `query:"size" form:"size" cookie:"size" header:"Size"`
}

type pageWrap struct{ Page }

type embedsPage struct {
	Sort string `query:"sort" form:"sort" cookie:"sort"`
	Page
}

type embedsPageTwice struct {
	Sort string `query:"sort" form:"sort" cookie:"sort"`
	pageWrap
}

// tagsPage embeds Page under a tag of its own, which still promotes its fields.
type tagsPage struct {
	Page `query:"p" form:"p" cookie:"p" header:"P"`
	filterSize
}

// hidesPage embeds Page under a tag no key can spell, so only its fields are read.
type hidesPage struct {
	Page `query:"p.page" form:"p.page" cookie:"p.page"`
}

type filterSize struct {
	Size int `query:"size" form:"size" cookie:"size" header:"Size"`
	Skip int `query:"skip" form:"skip" cookie:"skip" header:"Skip"`
}

// The binder also reads an embedded struct under its type's name, which hides a field of that name inside it. The
// cookie binder does not.
func Test_OpenAPI_EmbeddedStructNamedLikeItsField(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		model any
		names []string
	}{
		{name: "embedded", model: embedsPage{}, names: []string{"size", "sort"}},
		{name: "embedded twice", model: embedsPageTwice{}, names: []string{"size", "sort"}},
		{name: "tagged with a dot", model: hidesPage{}, names: []string{"page", "size"}},
		{name: "tagged", model: tagsPage{}, names: []string{"p", "skip"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			params, _ := paramsOf(t, ParamInQuery, "/x", tc.model)
			require.Len(t, params, len(tc.names))
			for _, name := range tc.names {
				require.Contains(t, params, "query:"+name)
			}
			_, schema := formOf(t, tc.model)
			require.ElementsMatch(t, tc.names, rfKeys(requireMap(t, schema["properties"])))
		})
	}
	_, err := bindFrom[embedsPage](t, "query", "page", "1")
	require.ErrorContains(t, err, "converter not found")
	_, err = bindFrom[embedsPageTwice](t, "form", "page", "1")
	require.ErrorContains(t, err, "converter not found")
	twice, err := bindFrom[tagsPage](t, "query", "size", "1")
	require.NoError(t, err)
	require.Equal(t, tagsPage{}, twice, "two embedded structs promote size")

	hidden, err := bindFrom[hidesPage](t, "query", "page", "1", "p.page", "2")
	require.NoError(t, err)
	require.Equal(t, 1, hidden.Page.Page)

	params, _ := paramsOf(t, ParamInCookie, "/x", embedsPage{})
	require.Contains(t, params, "cookie:page")
	bound, err := bindFrom[embedsPage](t, "cookie", "page", "1")
	require.NoError(t, err)
	require.Equal(t, 1, bound.Page.Page)

	// The cookie and header binders read the fields of an embedded struct, but not the struct under a name.
	type filtered struct {
		Filter tagsPage `cookie:"filter" header:"Filter"`
	}
	for in, want := range map[ParamLocation][]string{
		ParamInCookie: {"cookie:page", "cookie:skip", "filter.page"},
		ParamInHeader: {"header:Page", "header:Skip", "Filter.Page"},
	} {
		params, _ = paramsOf(t, in, "/x", tagsPage{})
		require.ElementsMatch(t, want[:2], rfKeys(params))
		tagged, err := bindFrom[tagsPage](t, string(in), "page", "1", "p.page", "2")
		require.NoError(t, err)
		require.Equal(t, 1, tagged.Page.Page)
		name, _ := clientFieldPath("filtered.Filter.Page.Page", reflect.TypeFor[filtered](), tagJSON, fieldSources{"0": string(in)})
		require.Equal(t, want[2], name)
	}

	// A typed route binds each field on its own, so it still has the parameter and the form field.
	app := fiber.New()
	echo := func(_ fiber.Ctx, req *embedsPage) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprint(req.Page.Page, req.Size)}, nil
	}
	Typed(app, fiber.MethodGet, "/typed", echo)
	typed := chainParams(t, modelOperation(t, modelSpec(t, app), "/typed", "get"))
	require.Contains(t, typed, "query:page")
	apptest.ExpectBody(t, app, "/typed?page=1&size=2", fiber.StatusOK, `{"echo":"1 2"}`)
}

type formLeft struct {
	Name string `form:"name"`
	Left string `form:"left"`
}

type formDeep struct{ formLeft2 }

type formLeft2 struct {
	Name  string `form:"name"`
	Right string `form:"right"`
}

// formShadow embeds two structs that promote name at different depths. The binder fills neither, while encoding/json
// fills the shallower one.
type formShadow struct {
	formLeft
	formDeep
	First  int `form:"twin"`
	Second int `form:"TWIN"`
}

func Test_OpenAPI_FormFieldsTheBinderFillsWithNone(t *testing.T) {
	t.Parallel()
	_, schema := formOf(t, formShadow{})
	require.Equal(t, map[string]any{"left": stringSchema, "right": stringSchema, "twin": integerSchema}, schema["properties"])
	bound, err := bindFrom[formShadow](t, "form", "name", "n", "twin", "1", "left", "l")
	require.NoError(t, err)
	require.Equal(t, formShadow{First: 1, formLeft: formLeft{Left: "l"}}, bound)

	// A typed route fills the shallower one, and documents it.
	app := fiber.New()
	Typed(app, fiber.MethodPost, "/typed", func(_ fiber.Ctx, req *typedShadow) (*userResponse, error) {
		return &userResponse{Echo: req.Name}, nil
	})
	Doc(app.Post("/plain", listUsers)).Accepts(typedShadow{}, fiber.MIMEApplicationForm)
	spec := modelSpec(t, app)
	_, schema = formEntry(t, spec, "/typed", fiber.MIMEApplicationForm)
	require.Contains(t, schema["properties"], "name")
	_, schema = formEntry(t, spec, "/plain", fiber.MIMEApplicationForm)
	require.NotContains(t, schema["properties"], "name")
	apptest.ExpectBody(t, app, strictPost("/typed", fiber.MIMEApplicationForm, "name=n"), fiber.StatusOK, `{"echo":"n"}`)
}

type typedLeft struct {
	Name string `json:"-" form:"name"`
}

type typedDeep struct{ typedRight }

type typedRight struct {
	Name string `json:"-" form:"name"`
	Else string `json:"-" form:"else"`
}

type typedShadow struct {
	typedLeft
	typedDeep
}

type pathIDs struct {
	ID    int `uri:"ID"`
	Group int
}

type lowerID struct {
	ID int `uri:"id"`
}

func Test_OpenAPI_PathParameterInAnotherCase(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Doc(app.Get("/plain/:id/:GROUP", listUsers)).Params(ParamInPath, pathIDs{})
	Typed(app, fiber.MethodGet, "/typed/:id", func(_ fiber.Ctx, req *pathIDs) (*userResponse, error) {
		return &userResponse{Echo: strconv.Itoa(req.ID)}, nil
	})
	// The parameter whose case matches wins. One the route declares itself matches as written.
	Doc(app.Get("/both/:id/:ID", listUsers)).Params(ParamInPath, pathIDs{})
	Doc(app.Get("/lower/:id/:ID", listUsers)).Params(ParamInPath, lowerID{})
	Doc(app.Get("/declared/:id", listUsers)).Parameter("ID", ParamInPath, true, map[string]any{"type": "integer"}, "")
	spec := modelSpec(t, app)
	schema := func(path, name string) any {
		return chainParams(t, modelOperation(t, spec, path, "get"))["path:"+name]["schema"]
	}
	require.Equal(t, integerSchema, schema("/plain/{id}/{GROUP}", "id"))
	require.Equal(t, integerSchema, schema("/plain/{id}/{GROUP}", "GROUP"))
	require.Equal(t, integerSchema, schema("/typed/{id}", "id"))
	require.Equal(t, stringSchema, schema("/both/{id}/{ID}", "id"))
	require.Equal(t, integerSchema, schema("/both/{id}/{ID}", "ID"))
	require.Equal(t, integerSchema, schema("/lower/{id}/{ID}", "id"))
	require.Equal(t, stringSchema, schema("/lower/{id}/{ID}", "ID"))
	require.Equal(t, stringSchema, schema("/declared/{id}", "id"))
	apptest.ExpectBody(t, app, "/typed/7", fiber.StatusOK, `{"echo":"7"}`)
}

// wireNames has a name of its own for each format.
type wireNames struct {
	JSONTag string `json:"json_tag,omitempty"`
	wireBase
	Num    int       `json:"num" cbor:"n,omitempty" msgpack:"m,omitempty"`
	Zero   int       `json:"zero" cbor:"o,omitzero" msgpack:"o,omitzero"`
	Quoted int       `json:"quoted,string"`
	NoJSON int       `json:"-" cbor:"no_json" msgpack:"-"`
	Nested wireChild `json:"nested"`
}

type wireChild struct {
	Size int `json:"size" cbor:"s" msgpack:"z"`
}

type wireBase struct {
	Base string `json:"base"`
}

// plainNames has json tags only, which CBOR reads too.
type plainNames struct {
	ID int `json:"id"`
}

func Test_OpenAPI_CBORAndMsgPackNames(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{
		CBOREncoder: cbor.Marshal, CBORDecoder: cbor.Unmarshal, MsgPackEncoder: msgpack.Marshal, MsgPackDecoder: msgpack.Unmarshal,
	})
	mediaTypes := []string{fiber.MIMEApplicationJSON, fiber.MIMEApplicationCBOR, fiber.MIMEApplicationMsgPack}
	Doc(app.Post("/x", listUsers)).Accepts(wireNames{}, mediaTypes...).Returns(fiber.StatusOK, []wireNames{}, mediaTypes...)
	Doc(app.Post("/plain", listUsers)).Accepts(plainNames{}, append(mediaTypes, "application/vnd.x+cbor; v=1", "application/x-msgpack")...)
	spec := modelSpec(t, app)
	for _, tc := range []struct {
		encode                         func(any) ([]byte, error)
		decode                         func([]byte, any) error
		mediaType, component, children string
	}{
		{mediaType: fiber.MIMEApplicationCBOR, component: "wireNames_cbor", children: "wireChild_cbor", encode: cbor.Marshal, decode: cbor.Unmarshal},
		{mediaType: fiber.MIMEApplicationMsgPack, component: "wireNames_msgpack", children: "wireChild_msgpack", encode: msgpack.Marshal, decode: msgpack.Unmarshal},
	} {
		t.Run(tc.mediaType, func(t *testing.T) {
			t.Parallel()
			entry, schema := formEntry(t, spec, "/x", tc.mediaType)
			require.Equal(t, componentRef(tc.component), entry["schema"])
			response := requireMap(t, rfResp(t, spec, "/x", "post", "200")["content"])
			require.Equal(t, componentRef(tc.component), requireMap(t, requireMap(t, response[tc.mediaType])["schema"])["items"])

			// The document has the names the encoder of the format writes.
			data, err := tc.encode(wireNames{Num: 1, Zero: 1, JSONTag: "a"})
			require.NoError(t, err)
			var written map[string]any
			require.NoError(t, tc.decode(data, &written))
			properties := requireMap(t, schema["properties"])
			require.ElementsMatch(t, rfKeys(written), rfKeys(properties))

			data, err = tc.encode(wireNames{})
			require.NoError(t, err)
			clear(written)
			require.NoError(t, tc.decode(data, &written))
			require.ElementsMatch(t, rfKeys(written), schema["required"])
			for name, property := range properties {
				if strings.EqualFold(name, "quoted") {
					require.Equal(t, integerSchema, property, "only JSON quotes a number")
				}
				if strings.EqualFold(name, "nested") {
					require.Equal(t, componentRef(tc.children), property)
				}
			}
		})
	}
	schemaOf := func(mediaType string) any {
		entry, _ := formEntry(t, spec, "/plain", mediaType)
		return entry["schema"]
	}
	require.Equal(t, componentRef("plainNames"), schemaOf(fiber.MIMEApplicationJSON))
	require.Equal(t, componentRef("plainNames"), schemaOf(fiber.MIMEApplicationCBOR), "no cbor tag, so CBOR has the names of JSON")
	require.Equal(t, componentRef("plainNames"), schemaOf("application/vnd.x+cbor; v=1"))
	require.Equal(t, componentRef("plainNames_msgpack"), schemaOf(fiber.MIMEApplicationMsgPack))
	require.Equal(t, componentRef("plainNames_msgpack"), schemaOf("application/x-msgpack"))
}

// cborLevel, cborRecord and cborID are texts in JSON. CBOR writes the kind of each, or its bytes.
type (
	cborLevel  int
	cborRecord struct {
		Size int `json:"size"`
	}
	cborID [4]byte
)

func (cborLevel) MarshalText() ([]byte, error)  { return []byte("low"), nil }
func (*cborLevel) UnmarshalText([]byte) error   { return nil }
func (cborRecord) MarshalText() ([]byte, error) { return []byte("record"), nil }
func (*cborRecord) UnmarshalText([]byte) error  { return nil }
func (cborID) MarshalText() ([]byte, error)     { return []byte("id"), nil }
func (*cborID) UnmarshalText([]byte) error      { return nil }

// cborByte is a byte with a text of its own, which CBOR ignores in a list.
type cborByte byte

func (cborByte) MarshalText() ([]byte, error) { return []byte("b"), nil }

// cborNames is a text in JSON as well as in CBOR.
type cborNames string

func (cborNames) MarshalText() ([]byte, error) { return []byte("name"), nil }

// cborOwn writes its own CBOR.
type cborOwn struct{}

func (cborOwn) MarshalCBOR() ([]byte, error) { return []byte{0x61, 'x'}, nil }
func (*cborOwn) UnmarshalCBOR([]byte) error  { return nil }

type cborField[T any] struct {
	Value T `json:"value"`
}

type cborQuoted struct {
	Value int `json:"value,string"`
}

type cborTagged struct {
	Value cborLevel `json:"value" cbor:"value"`
}

type cborCounted struct {
	Value [4]byte `json:"value" validate:"len=4"`
}

// cborPacked writes one byte for its four, so the length validate checks is not the one in the body.
type cborPacked [4]byte

func (cborPacked) MarshalBinary() ([]byte, error) { return []byte{1}, nil }
func (*cborPacked) UnmarshalBinary([]byte) error  { return nil }

type cborPackedField struct {
	Value cborPacked `json:"value" validate:"len=4"`
}

type cborPackedList struct {
	Value []cborPacked `json:"value" validate:"dive,len=4"`
}

type cborExample struct {
	Value cborLevel `json:"value" openapi:"description:Severity,example:low,enum:low|high,format:level"`
}

type cborNestedExample struct {
	Value map[string][]cborLevel `json:"value" openapi:"enum:low|high"`
}

func Test_OpenAPI_CBORTypes(t *testing.T) {
	t.Parallel()
	num, text, data := uint64(0), "", []byte{}
	bytesSchema := map[string]any{"type": "string", "format": "byte"}
	for name, tc := range map[string]struct {
		model, want, writes any
		shared              bool // the JSON component describes CBOR too
	}{
		"int with a text":     {model: cborField[cborLevel]{Value: 1}, want: integerSchema, writes: num},
		"list of them":        {model: cborField[[]cborLevel]{Value: []cborLevel{1}}, want: map[string]any{"type": "array", "items": integerSchema}, writes: []any{}},
		"with a cbor tag":     {model: cborTagged{Value: 1}, want: integerSchema, writes: num},
		"text of the tag":     {model: cborExample{Value: 1}, want: map[string]any{"type": "integer", "description": "Severity"}, writes: num},
		"enum of elements":    {model: cborNestedExample{Value: map[string][]cborLevel{}}, want: map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "array", "items": integerSchema}}, writes: map[any]any{}},
		"struct with a text":  {model: cborField[cborRecord]{}, want: componentRef("cborRecord_cbor"), writes: map[any]any{}},
		"byte array, text":    {model: cborField[cborID]{}, want: bytesSchema, writes: data},
		"byte array":          {model: cborField[[4]byte]{}, want: bytesSchema, writes: data},
		"counted byte array":  {model: cborCounted{}, want: map[string]any{"type": "string", "format": "byte", "minLength": 8.0, "maxLength": 8.0}, writes: data},
		"packed byte array":   {model: cborPackedField{}, want: bytesSchema, writes: data},
		"list of packed":      {model: cborPackedList{Value: []cborPacked{{}}}, want: map[string]any{"type": "array", "items": bytesSchema}, writes: []any{}},
		"list of a byte type": {model: cborField[[]cborByte]{Value: []cborByte{1}}, want: bytesSchema, writes: data},
		"net.IP":              {model: cborField[net.IP]{Value: net.IP{127, 0, 0, 1}}, want: bytesSchema, writes: data},
		"netip.Addr":          {model: cborField[netip.Addr]{Value: netip.MustParseAddr("127.0.0.1")}, want: bytesSchema, writes: data},
		"url.URL":             {model: cborField[url.URL]{}, want: bytesSchema, writes: data},
		"json.RawMessage":     {model: cborField[json.RawMessage]{Value: json.RawMessage("1")}, want: bytesSchema, writes: data},
		"json.Number":         {model: cborField[json.Number]{Value: "1"}, want: stringSchema, writes: text},
		"quoted number":       {model: cborQuoted{Value: 1}, want: integerSchema, writes: num},
		"big.Int":             {model: cborField[*big.Int]{Value: big.NewInt(1)}, want: map[string]any{"type": []any{"integer", "null"}}, writes: num},
		"time.Time":           {model: cborField[time.Time]{Value: time.Unix(1, 0)}, want: integerSchema, writes: num},
		"zero time.Time":      {model: cborField[time.Time]{}, want: integerSchema, writes: nil}, // the documented exception
		"own CBOR":            {model: cborField[cborOwn]{}, want: map[string]any{}, writes: text},
		"string with a text":  {model: cborField[cborNames]{}, want: stringSchema, shared: true, writes: text},
		"[]byte":              {model: cborField[[]byte]{Value: []byte{1}}, want: bytesSchema, shared: true, writes: data},
		"any":                 {model: cborField[any]{Value: "a"}, want: map[string]any{}, shared: true, writes: text},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			schemas := expectWireType(t, tc.model, tc.want, tc.writes, fiber.MIMEApplicationCBOR, cbor.Marshal, cbor.Unmarshal)
			if tc.shared {
				require.Equal(t, schemas[fiber.MIMEApplicationJSON], schemas[fiber.MIMEApplicationCBOR])
			}
		})
	}
}

type cborArray struct {
	_ struct{} `cbor:",toarray" openapi:"title:Row"` //nolint:revive // the encoder and the document read this tag
	*CBORPart
	Name   string     `json:"name,omitempty" openapi:"example:a"`
	Query  int        `query:"q"`
	Hidden int        `json:"hidden" openapi:"-"`
	Last   plainNames `json:"last"`
}

// CBORPart is embedded by a pointer, so its field is null without it.
type CBORPart struct {
	Part int `json:"part"`
}

// cborPromoted has the toarray of the struct it embeds.
type cborPromoted struct {
	cborRow
	More int `json:"more"`
}

type cborRow struct {
	_  struct{} `cbor:",toarray"` //nolint:revive // the encoder reads this tag
	ID int      `json:"id"`
}

type cborEmpty struct {
	_ struct{} `cbor:",toarray"` //nolint:revive // the encoder reads this tag
}

func Test_OpenAPI_CBORArrays(t *testing.T) {
	t.Parallel()
	row := func(items any, count float64) map[string]any {
		return map[string]any{"type": "array", "prefixItems": items, "minItems": count, "maxItems": count}
	}
	name := map[string]any{"type": "string", "title": "name", "example": "a"}
	part := map[string]any{"type": []any{"integer", "null"}, "title": "part"}
	last := map[string]any{"$ref": "#/components/schemas/plainNames_cbor", "title": "last"}
	query := map[string]any{"type": "integer", "title": "Query"}
	request := row([]any{part, name, map[string]any{}, map[string]any{}, last}, 5)
	response := row([]any{part, name, query, map[string]any{}, last}, 5)
	request["title"], response["title"] = "Row", "Row"

	app := fiber.New(fiber.Config{CBOREncoder: cbor.Marshal, CBORDecoder: cbor.Unmarshal})
	Doc(app.Post("/x", func(c fiber.Ctx) error { return c.Bind().Body(new(cborArray)) })).
		Accepts(cborArray{}, fiber.MIMEApplicationCBOR).Returns(fiber.StatusOK, cborArray{}, fiber.MIMEApplicationCBOR)
	Doc(app.Post("/promoted", listUsers)).Accepts(cborPromoted{}, fiber.MIMEApplicationCBOR)
	Doc(app.Post("/empty", listUsers)).Accepts(cborEmpty{}, fiber.MIMEApplicationCBOR)
	spec := modelSpec(t, app)
	_, schema := formEntry(t, spec, "/x", fiber.MIMEApplicationCBOR)
	require.Equal(t, request, schema)
	require.Equal(t, response, componentsOf(t, spec)["cborArray_cbor"])
	_, schema = formEntry(t, spec, "/promoted", fiber.MIMEApplicationCBOR)
	require.Len(t, schema["prefixItems"], 2)
	_, schema = formEntry(t, spec, "/empty", fiber.MIMEApplicationCBOR)
	require.Equal(t, map[string]any{"type": "array", "items": map[string]any{}, "minItems": 0.0, "maxItems": 0.0}, schema)

	// The encoder writes that many items, and the decoder takes no other number.
	body, err := cbor.Marshal(cborArray{})
	require.NoError(t, err)
	var written []any
	require.NoError(t, cbor.Unmarshal(body, &written))
	require.Len(t, written, 5)
	req := httptest.NewRequest(fiber.MethodPost, "/x", bytes.NewReader(body))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationCBOR)
	apptest.Expect(t, app, req, fiber.StatusOK)

	// OpenAPI 3.0 has no prefixItems.
	app = fiber.New()
	Doc(app.Post("/row", listUsers)).Accepts(cborRow{}, fiber.MIMEApplicationCBOR)
	_, schema = formEntry(t, modelSpec(t, app, Config{OpenAPIVersion: "3.0.3"}), "/row", fiber.MIMEApplicationCBOR)
	id := map[string]any{"type": "integer", "title": "id"}
	require.Equal(t, map[string]any{"type": "array", "items": id, "minItems": 1.0, "maxItems": 1.0}, schema)
}

// cborKeys has names that only the rules of cbor tell apart: an integer key is no text key, 01 is the key 1, and a tag
// with nothing but options counts as one.
//
//nolint:govet // the test needs this order of the fields
type cborKeys struct { // betteralign:ignore - see above
	_         struct{} `cbor:",toarray"` //nolint:revive // the encoder reads this tag
	Integer   int      `cbor:"1,keyasint"`
	Text      string   `cbor:"1"` //nolint:revive // the integer key above is another one
	Two       int      `cbor:"2,keyasint"`
	SameTwo   int      `cbor:"02,keyasint"` //nolint:revive // the test needs the same key twice
	Value     int      `cbor:",omitempty"`
	SameValue int      `cbor:"Value"`
	CBORPart  `cbor:",omitempty"`
}

func Test_OpenAPI_CBORArrayKeys(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Doc(app.Post("/x", listUsers)).Accepts(cborKeys{}, fiber.MIMEApplicationCBOR)
	_, schema := formEntry(t, modelSpec(t, app), "/x", fiber.MIMEApplicationCBOR)
	require.Equal(t, []any{
		map[string]any{"type": "integer", "title": "1"},
		map[string]any{"type": "string", "title": "1"},
		map[string]any{"type": "integer", "title": "part"},
	}, schema["prefixItems"])
	body, err := cbor.Marshal(cborKeys{})
	require.NoError(t, err)
	require.Equal(t, "\x83\x00\x60\x00", string(body))
}

// CBORRepeated is the field the diamonds below reach more than once. Its name is a cbor tag, as go vet rejects a
// repeated json one.
type CBORRepeated struct {
	Part int `cbor:"part"`
}

type CBORTwiceA struct{ CBORRepeated }

type CBORTwiceB struct{ CBORRepeated }

type CBORDeepC struct{ CBORDeeper }

type CBORDeeper struct{ CBORRepeated }

// cborDiamond reaches CBORRepeated twice at one depth, which cbor ignores, and once below it.
type cborDiamond struct {
	_ struct{} `cbor:",toarray"` //nolint:revive // the encoder reads this tag
	CBORTwiceA
	CBORTwiceB
	CBORDeepC
}

func Test_OpenAPI_CBORArrayOfADiamond(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Doc(app.Post("/x", listUsers)).Accepts(cborDiamond{}, fiber.MIMEApplicationCBOR, fiber.MIMEApplicationJSON)
	spec := modelSpec(t, app)
	_, schema := formEntry(t, spec, "/x", fiber.MIMEApplicationCBOR)
	require.Equal(t, []any{map[string]any{"type": "integer", "title": "part"}}, schema["prefixItems"])
	_, schema = formEntry(t, spec, "/x", fiber.MIMEApplicationJSON)
	require.Empty(t, schema["properties"], "encoding/json drops the deeper one too")
	body, err := cbor.Marshal(cborDiamond{})
	require.NoError(t, err)
	require.Equal(t, "\x81\x00", string(body))
	body, err = json.Marshal(cborDiamond{}) //nolint:musttag // only a cbor tag: JSON drops the field under any name
	require.NoError(t, err)
	require.Equal(t, "{}", string(body))
}

type CBORBinary struct{}

func (CBORBinary) MarshalBinary() ([]byte, error) { return nil, nil }

// cborTimeEmbed has two MarshalBinary methods at one depth, so none of its own, and cbor finds no field in a time.Time.
type cborTimeEmbed struct {
	_ struct{} `cbor:",toarray"` //nolint:revive // the encoder reads this tag
	time.Time
	CBORBinary
	Number int `cbor:"number"`
}

func Test_OpenAPI_CBORArrayOfAnEmbeddedTime(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Doc(app.Post("/x", listUsers)).Accepts(cborTimeEmbed{}, fiber.MIMEApplicationCBOR)
	_, schema := formEntry(t, modelSpec(t, app), "/x", fiber.MIMEApplicationCBOR)
	require.Equal(t, []any{map[string]any{"type": "integer", "title": "number"}}, schema["prefixItems"])
	body, err := cbor.Marshal(cborTimeEmbed{Number: 7})
	require.NoError(t, err)
	require.Equal(t, "\x81\x07", string(body))
}

type typedCBORDiamond struct {
	CBORTwiceA
	CBORTwiceB
	CBORDeepC
	Own int `json:"own" cbor:"own"`
}

func Test_OpenAPI_TypedCBORObjectOfADiamond(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{CBOREncoder: cbor.Marshal, CBORDecoder: cbor.Unmarshal})
	Typed(app, fiber.MethodPost, "/x", func(_ fiber.Ctx, req *typedCBORDiamond) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprint(req.CBORDeepC.Part, req.Own)}, nil
	}).Accepts(typedCBORDiamond{}, fiber.MIMEApplicationCBOR)
	_, schema := formEntry(t, modelSpec(t, app), "/x", fiber.MIMEApplicationCBOR)
	require.Equal(t, map[string]any{"own": integerSchema}, schema["properties"])
	body, err := cbor.Marshal(map[string]int{"part": 1, "own": 2})
	require.NoError(t, err)
	req := httptest.NewRequest(fiber.MethodPost, "/x", bytes.NewReader(body))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationCBOR)
	require.JSONEq(t, `{"echo":"0 2"}`, apptest.Body(t, apptest.Expect(t, app, req, fiber.StatusOK)), "the route does not bind the deeper field")
}

// cborSelfDecoding decodes its own JSON, so a typed route decodes any body into the type itself.
type cborSelfDecoding struct {
	_  struct{} `cbor:",toarray"` //nolint:revive // the encoder reads this tag
	ID int      `json:"id"`
}

func (*cborSelfDecoding) UnmarshalJSON([]byte) error { return nil }

func Test_OpenAPI_CBORArrayOfASelfDecodingTypedRequest(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{CBOREncoder: cbor.Marshal, CBORDecoder: cbor.Unmarshal})
	Typed(app, fiber.MethodPost, "/x", func(_ fiber.Ctx, req *cborSelfDecoding) (*cborSelfDecoding, error) { return req, nil }).
		Accepts(cborSelfDecoding{}, fiber.MIMEApplicationCBOR)
	_, schema := formEntry(t, modelSpec(t, app), "/x", fiber.MIMEApplicationCBOR)
	require.Equal(t, "array", schema["type"])
	for body, status := range map[string]int{"\x81\x01": fiber.StatusOK, "\xa1\x62id\x01": fiber.StatusBadRequest} {
		req := httptest.NewRequest(fiber.MethodPost, "/x", strings.NewReader(body))
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationCBOR)
		apptest.Expect(t, app, req, status)
	}
}

type typedArray struct {
	_     struct{}         `cbor:",toarray"` //nolint:revive // the encoder reads this tag
	Query string           `query:"q"`
	Name  string           `json:"name"`
	Items []typedArrayItem `json:"items"`
}

type typedArrayItem struct {
	_     struct{} `cbor:",toarray"` //nolint:revive // the encoder reads this tag
	Token string   `header:"X-Token"`
	ID    int      `json:"id"`
}

func Test_OpenAPI_TypedCBORArrays(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{CBOREncoder: cbor.Marshal, CBORDecoder: cbor.Unmarshal})
	Typed(app, fiber.MethodPost, "/x", func(_ fiber.Ctx, req *typedArray) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprintf("%s|%s|%+v", req.Query, req.Name, req.Items)}, nil
	}).Accepts(typedArray{}, fiber.MIMEApplicationCBOR)
	item := typedArrayItem{Token: "body", ID: 7}
	object := map[string]any{"name": "a", "items": []typedArrayItem{item}, "Query": "body"}
	for name, tc := range map[string]struct {
		body   any
		coding string
		status int
	}{
		"array":  {body: typedArray{Query: "body", Name: "a", Items: []typedArrayItem{item}}, status: fiber.StatusOK},
		"object": {body: object, status: fiber.StatusOK},
		"self-described array": {
			body: cbor.Tag{Number: 55799, Content: typedArray{Query: "body", Name: "a", Items: []typedArrayItem{item}}}, status: fiber.StatusOK,
		},
		"self-described object": {body: cbor.Tag{Number: 55799, Content: object}, status: fiber.StatusOK},
		"tagged object":         {body: cbor.Tag{Number: 100, Content: cbor.Tag{Number: 70000, Content: object}}, status: fiber.StatusOK},
		"short array":           {body: []any{"a"}, status: fiber.StatusBadRequest},
		"not a struct":          {body: 1, status: fiber.StatusBadRequest},
		"not gzip":              {body: 1, coding: "gzip", status: fiber.StatusBadRequest},
	} {
		body, err := cbor.Marshal(tc.body)
		require.NoError(t, err)
		req := httptest.NewRequest(fiber.MethodPost, "/x?q=query", bytes.NewReader(body))
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationCBOR)
		req.Header.Set(fiber.HeaderContentEncoding, tc.coding)
		resp := apptest.Expect(t, app, req, tc.status)
		if tc.status == fiber.StatusOK {
			// The query and the header of the body are not the ones of the request.
			require.JSONEq(t, `{"echo":"query|a|[{_:{} Token: ID:7}]"}`, apptest.Body(t, resp), name)
		}
	}
	// A JSON body is read as without the option: it cannot name the field of a parameter, of whatever type its value is.
	req := httptest.NewRequest(fiber.MethodPost, "/x?q=query", strings.NewReader(`{"name":"a","items":[{"Token":1,"id":7}]}`))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	require.JSONEq(t, `{"echo":"query|a|[{_:{} Token: ID:7}]"}`, apptest.Body(t, apptest.Expect(t, app, req, fiber.StatusOK)))
	spec := modelSpec(t, app)
	_, schema := formEntry(t, spec, "/x", fiber.MIMEApplicationCBOR)
	require.Len(t, schema["prefixItems"], 3)
}

// typedArrayDiamond is a cborDiamond with a field that every format reads.
type typedArrayDiamond struct {
	_ struct{} `cbor:",toarray"` //nolint:revive // the encoder reads this tag
	CBORTwiceA
	CBORTwiceB
	CBORDeepC
	Own int `json:"own"`
}

// typedArrayHolder is an object in CBOR with an array in it.
type typedArrayHolder struct {
	Item typedArrayItem `json:"item"`
}

func Test_OpenAPI_TypedCBORArrayValues(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{CBOREncoder: cbor.Marshal, CBORDecoder: cbor.Unmarshal})
	Typed(app, fiber.MethodPost, "/diamond", func(_ fiber.Ctx, req *typedArrayDiamond) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprint(req.CBORDeepC.Part, req.Own)}, nil
	})
	Typed(app, fiber.MethodPost, "/deep", func(_ fiber.Ctx, req *cborDiamond) (*userResponse, error) {
		return &userResponse{Echo: strconv.Itoa(req.CBORDeepC.Part)}, nil
	})
	Typed(app, fiber.MethodPost, "/holder", func(_ fiber.Ctx, req *typedArrayHolder) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprintf("%s|%d", req.Item.Token, req.Item.ID)}, nil
	})
	diamond := typedArrayDiamond{Own: 8}
	diamond.CBORDeepC.Part = 7
	deep := cborDiamond{CBORDeepC: diamond.CBORDeepC}
	for path, tc := range map[string]struct {
		body any
		want string
	}{
		"/diamond": {body: diamond, want: `{"echo":"7 8"}`},
		"/deep":    {body: deep, want: `{"echo":"7"}`}, // no other format reads a field of it
		"/holder":  {body: typedArrayHolder{Item: typedArrayItem{Token: "body", ID: 7}}, want: `{"echo":"|7"}`},
	} {
		body, err := cbor.Marshal(tc.body)
		require.NoError(t, err)
		req := httptest.NewRequest(fiber.MethodPost, path, bytes.NewReader(body))
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationCBOR)
		require.JSONEq(t, tc.want, apptest.Body(t, apptest.Expect(t, app, req, fiber.StatusOK)), path)
	}
	// JSON reads no field of a cborDiamond, so what a JSON body holds does not matter.
	req := httptest.NewRequest(fiber.MethodPost, "/deep", strings.NewReader("[]"))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	require.JSONEq(t, `{"echo":"0"}`, apptest.Body(t, apptest.Expect(t, app, req, fiber.StatusOK)))
	require.Panics(t, func() {
		Typed(app, fiber.MethodPost, "/strict", func(_ fiber.Ctx, _ *cborDiamond) (*userResponse, error) { return &userResponse{}, nil }, WithStrictBody())
	}, "the route has no JSON body")
}

type (
	exampleTime struct {
		_  struct{}  `openapi:"example:{\"at\":\"2020-01-01T00:00:00Z\",\"id\":1}"` //nolint:revive // the document reads this tag
		At time.Time `json:"at" msgpack:"at" xml:"at" form:"at"`
		ID int       `json:"id" msgpack:"id" xml:"id" form:"id" openapi:"example:5"`
	}
	exampleNames struct {
		_     struct{}     `openapi:"example:{\"items\":[{\"id\":1}]}"` //nolint:revive // the document reads this tag
		Items []plainNames `json:"items" cbor:"items" msgpack:"items" xml:"items" form:"items"`
		Count int          `json:"count" cbor:"count" msgpack:"count" xml:"count" form:"count" openapi:"example:5"`
	}
	// exampleBytes has names in no format but these, for which its example is.
	exampleBytes struct {
		_  struct{}        `openapi:"example:{\"ip\":\"127.0.0.1\",\"map\":{\"a\":null},\"n\":1.5}"` //nolint:revive // the document reads this tag
		M  map[string]*int `cbor:"map" msgpack:"map" xml:"map"`
		IP net.IP          `cbor:"ip" msgpack:"ip" xml:"ip"`
		N  float64         `cbor:"n" msgpack:"n" xml:"n" openapi:"example:5"`
	}
)

func Test_OpenAPI_StructExampleFitsTheFormat(t *testing.T) {
	t.Parallel()
	mediaTypes := []string{
		fiber.MIMEApplicationJSON, fiber.MIMEApplicationCBOR, fiber.MIMEApplicationMsgPack, fiber.MIMEApplicationXML, fiber.MIMEApplicationForm,
	}
	schemas := componentsOf(t, rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/time", listUsers)).Accepts(exampleTime{}, mediaTypes...)
		Doc(app.Post("/names", listUsers)).Accepts(exampleNames{}, mediaTypes...)
		Doc(app.Post("/bytes", listUsers)).Accepts(exampleBytes{}, mediaTypes[1:4]...)
	}))
	withTime := map[string]any{"at": "2020-01-01T00:00:00Z", "id": 1.0}
	names := map[string]any{"items": []any{map[string]any{"id": 1.0}}}
	withBytes := map[string]any{"ip": "127.0.0.1", "map": map[string]any{"a": nil}, "n": 1.5}
	// The examples of the fields stand in for one that does not fit.
	id, count, n := map[string]any{"id": 5.0}, map[string]any{"count": 5.0}, map[string]any{"n": 5.0}
	for component, want := range map[string]map[string]any{
		"exampleTime": withTime, "exampleTime_cbor": id, "exampleTime_msgpack": withTime, "exampleTime_xml": withTime, "exampleTime_form": withTime,
		// MessagePack, XML and forms know the ID of an item by its Go name.
		"exampleNames": names, "exampleNames_cbor": names, "exampleNames_msgpack": count, "exampleNames_xml": count, "exampleNames_form": count,
		"exampleBytes_cbor": n, "exampleBytes_msgpack": n, "exampleBytes_xml": withBytes,
	} {
		require.Equal(t, want, schemas[component]["example"], component)
	}
}

func Test_OpenAPI_StructExampleFitsNestedStruct(t *testing.T) {
	t.Parallel()
	type inner struct {
		At time.Time `json:"at"`
	}
	type nullable struct {
		_     struct{} `openapi:"example:{\"inner\":{\"at\":\"2020-01-01T00:00:00Z\"}}"` //nolint:revive // the document reads this tag
		Inner *inner   `json:"inner"`
	}
	type described struct {
		_     struct{} `openapi:"example:{\"inner\":{\"at\":\"2020-01-01T00:00:00Z\"}}"` //nolint:revive // the document reads this tag
		Inner inner    `json:"inner" openapi:"description:the inner one"`
	}
	type null struct {
		_     struct{} `openapi:"example:{\"inner\":null}"` //nolint:revive // the document reads this tag
		Inner *inner   `json:"inner"`
	}
	withTime := map[string]any{"inner": map[string]any{"at": "2020-01-01T00:00:00Z"}}
	for _, version := range []string{"3.0.3", "3.1.0"} {
		schemas := componentsOf(t, rfSpec(t, func(app *fiber.App) {
			for path, model := range map[string]any{"/nullable": nullable{}, "/described": described{}, "/null": null{}} {
				Doc(app.Post(path, listUsers)).Accepts(model, fiber.MIMEApplicationJSON, fiber.MIMEApplicationCBOR)
			}
		}, Config{OpenAPIVersion: version}))
		for _, name := range []string{"nullable", "described"} {
			require.Equal(t, withTime, schemas[name]["example"], "%s in %s", name, version)
			require.NotContains(t, schemas[name+"_cbor"], "example", "CBOR writes the time as a number: %s in %s", name, version)
		}
		require.Equal(t, map[string]any{"inner": nil}, schemas["null_cbor"]["example"], version)
	}
}

type (
	// loopPet is described by structs that embed it, and so take over its OpenAPISchema.
	loopPet struct {
		Kind string `json:"kind" xml:"kind"`
	}
	loopCat struct {
		loopPet
		Meow bool `json:"meow" xml:"meow"`
	}
	loopDog struct {
		loopPet
		Bark bool `json:"bark" xml:"bark"`
	}
)

func (loopPet) OpenAPISchema() map[string]any { return OneOf(loopCat{}, loopDog{}) }

type (
	exampleBase struct {
		ID int `json:"id" xml:"id"`
	}
	exampleExtra struct {
		Name string `json:"name" xml:"name"`
	}
	exampleParts struct{}
)

func (exampleParts) OpenAPISchema() map[string]any { return AllOf(exampleBase{}, exampleExtra{}) }

func Test_OpenAPI_StructExampleOfAllOf(t *testing.T) {
	t.Parallel()
	type owner struct {
		_     struct{}     `openapi:"example:{\"parts\":{\"id\":1,\"name\":\"a\"}}"` //nolint:revive // the document reads this tag
		Parts exampleParts `json:"parts" xml:"parts"`
	}
	for _, version := range []string{"3.0.3", "3.1.0"} {
		schemas := componentsOf(t, rfSpec(t, func(app *fiber.App) {
			Doc(app.Post("/owner", listUsers)).Accepts(owner{}, fiber.MIMEApplicationJSON, fiber.MIMEApplicationXML)
		}, Config{OpenAPIVersion: version}))
		require.Equal(t, schemas["owner"]["example"], schemas["owner_xml"]["example"], version)
		require.Contains(t, schemas["owner_xml"], "example", version)
	}
}

// Test_OpenAPI_StructExampleOfARecursiveOneOf pins that a oneOf that leads back to itself does not recurse until the
// stack overflows, which ends the process.
func Test_OpenAPI_StructExampleOfARecursiveOneOf(t *testing.T) {
	t.Parallel()
	type owner struct {
		_    struct{} `openapi:"example:{\"name\":\"bob\",\"pet\":{\"kind\":\"cat\"}}"` //nolint:revive // the document reads this tag
		Name string   `json:"name" xml:"name"`
		Pet  loopPet  `json:"pet" xml:"pet"`
	}
	schemas := componentsOf(t, rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/owner", listUsers)).Accepts(owner{}, fiber.MIMEApplicationJSON, fiber.MIMEApplicationXML)
	}))
	require.Contains(t, schemas["owner_xml"], "example")
}

type (
	loopNode struct {
		_     struct{}  `openapi:"example:{\"id\":1,\"child\":{\"id\":2}}"` //nolint:revive // the document reads this tag
		Child *loopNode `json:"child" xml:"child" msgpack:"child"`
		ID    int       `json:"id" xml:"id" openapi:"example:5"`
	}
	// loopOuter and loopInner lead to each other: the example of the inner one has a name of the outer one.
	loopOuter struct {
		Inner *loopInner `json:"inner" xml:"inner" msgpack:"inner"`
		ID    int        `json:"id" xml:"id"`
	}
	loopInner struct {
		_     struct{}   `openapi:"example:{\"outer\":{\"id\":1}}"` //nolint:revive // the document reads this tag
		Outer *loopOuter `json:"outer" xml:"outer" msgpack:"outer"`
	}
)

type (
	// loopHolder and loopTuple lead to each other, and the example of the tuple is copied into that of the holder.
	loopHolder struct {
		Tuple *loopTuple `cbor:"tuple"`
		Count int        `cbor:"count" openapi:"example:5"`
		ID    int        `json:"id" cbor:"ID"`
	}
	loopTuple struct {
		_    struct{}    `cbor:",toarray" openapi:"example:[{\"id\":1}]"` //nolint:revive // the document reads this tag
		Back *loopHolder `json:"back"`
	}
)

func Test_OpenAPI_StructExampleOfARecursiveTuple(t *testing.T) {
	t.Parallel()
	schemas := componentsOf(t, rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/holder", listUsers)).Accepts(loopHolder{}, fiber.MIMEApplicationCBOR)
	}))
	require.NotContains(t, schemas["loopTuple_cbor"], "example")
	require.Equal(t, map[string]any{"count": 5.0}, schemas["loopHolder_cbor"]["example"])
}

// Test_OpenAPI_StructExampleOfARecursiveStruct pins that an example is checked against the components that were not
// built yet when its own was: MessagePack knows ID by its Go name.
func Test_OpenAPI_StructExampleOfARecursiveStruct(t *testing.T) {
	t.Parallel()
	mediaTypes := []string{fiber.MIMEApplicationJSON, fiber.MIMEApplicationXML, fiber.MIMEApplicationMsgPack}
	schemas := componentsOf(t, rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/node", listUsers)).Accepts(loopNode{}, mediaTypes...)
		Doc(app.Post("/outer", listUsers)).Accepts(loopOuter{}, mediaTypes...)
	}))
	for _, name := range []string{"loopNode", "loopInner"} {
		require.Contains(t, schemas[name], "example")
		require.Equal(t, schemas[name]["example"], schemas[name+"_xml"]["example"])
	}
	require.Equal(t, map[string]any{"ID": 5.0}, schemas["loopNode_msgpack"]["example"])
	require.NotContains(t, schemas["loopInner_msgpack"], "example")
	require.Equal(t, map[string]any{"inner": map[string]any{}}, schemas["loopOuter_msgpack"]["example"], "it has the example of the inner one")
}

// Test_OpenAPI_ExampleOfSharedComponents pins that a component is checked once: each of these has the next one twice,
// so following every reference takes 2^64 checks.
func Test_OpenAPI_ExampleOfSharedComponents(t *testing.T) {
	t.Parallel()
	reg := &schemaRegistry{schemas: map[string]map[string]any{"64": {"type": "object", "properties": map[string]any{"id": integerSchema}}}}
	for i := range 64 {
		next := componentRef(strconv.Itoa(i + 1))
		reg.schemas[strconv.Itoa(i)] = map[string]any{"allOf": []any{next, next}}
	}
	require.True(t, newExampleCheck(reg).fits(map[string]any{"id": 1.0}, componentRef("0"), ""))
	require.False(t, newExampleCheck(reg).fits(map[string]any{"id": "a"}, componentRef("0"), ""))
}

func Test_OpenAPI_ExampleFitsSchema(t *testing.T) {
	t.Parallel()
	object := map[string]any{"type": "object", "properties": map[string]any{"on": map[string]any{"type": "boolean"}}}
	reg := &schemaRegistry{
		schemas:       map[string]map[string]any{"object": object},
		configSchemas: map[string]any{"configured": stringSchema},
	}
	nullable := map[string]any{"anyOf": []any{componentRef("object"), map[string]any{"type": "null"}}}
	tuple := map[string]any{"type": "array", "prefixItems": []any{integerSchema, stringSchema}, "items": stringSchema}
	scalars := map[string]any{"type": []string{"string", "integer"}}
	withID := map[string]any{"type": "object", "properties": map[string]any{"id": integerSchema}}
	reg.schemas["loop"] = map[string]any{"allOf": []any{componentRef("loop"), withID}}
	parts := map[string]any{"allOf": []any{componentRef("object"), withID}}
	extended := map[string]any{"allOf": []any{componentRef("object")}, "properties": withID["properties"]}
	variants := map[string]any{"oneOf": []any{componentRef("object")}, "properties": withID["properties"]}
	labels := map[string]any{"type": "object", "properties": withID["properties"], "additionalProperties": stringSchema}
	for _, tc := range []struct {
		value  any
		schema map[string]any
		fits   bool
	}{
		{value: map[string]any{"on": true}, schema: componentRef("object"), fits: true},
		{value: map[string]any{"on": 1.0}, schema: componentRef("object")},
		{value: map[string]any{}, schema: componentRef("unfinished"), fits: true},
		{value: map[string]any{}, schema: nullable, fits: true},
		{value: map[string]any{"off": true}, schema: nullable},
		{value: map[string]any{}, schema: stringSchema},
		{value: nil, schema: nullable, fits: true},
		{value: nil, schema: map[string]any{"type": []any{"string", "null"}}, fits: true},
		{value: nil, schema: stringSchema},
		{value: nil, schema: map[string]any{"type": "string", "nullable": true}, fits: true},
		{value: nil, schema: map[string]any{"type": "string", "nullable": false}},
		{value: []any{1.0}, schema: map[string]any{"type": "array", "minItems": 2.0}},
		{value: []any{1.0}, schema: map[string]any{"type": "array", "maxItems": int64(0)}},
		{value: 1.5, schema: integerSchema},
		{value: []any{1.0, "a"}, schema: map[string]any{"type": "array", "items": integerSchema}},
		{value: []any{1.0, "a"}, schema: tuple, fits: true},
		{value: []any{"a", "a"}, schema: tuple},
		{value: []any{1.0, "a", true}, schema: tuple},
		{value: []any{1.0}, schema: reg.tupleSchema([]any{integerSchema}), fits: true},
		{value: []any{}, schema: reg.tupleSchema([]any{integerSchema})},
		{value: []any{1.0, 1.0}, schema: reg.tupleSchema([]any{integerSchema})},
		{value: "a", schema: componentRef("configured"), fits: true},
		{value: 1.0, schema: componentRef("configured")},
		{value: map[string]any{"id": 1.0}, schema: componentRef("loop"), fits: true},
		{value: map[string]any{"off": true}, schema: componentRef("loop")},
		{value: "a", schema: scalars, fits: true},
		{value: 1.0, schema: scalars, fits: true},
		{value: 1.5, schema: scalars},
		{value: true, schema: scalars},
		{value: "YQ==", schema: map[string]any{"type": "string", "format": "byte"}, fits: true},
		{value: "YQ==", schema: map[string]any{"type": "integer", "format": "byte"}},
		{value: map[string]any{"on": true, "id": 1.0}, schema: parts, fits: true},
		{value: map[string]any{"on": true, "id": "a"}, schema: parts},
		{value: map[string]any{"on": true, "off": true}, schema: parts},
		{value: map[string]any{"on": true, "off": true}, schema: map[string]any{"allOf": []any{withID, componentRef("unfinished")}}, fits: true},
		{value: map[string]any{"on": true, "id": 1.0}, schema: extended, fits: true},
		{value: map[string]any{"on": true, "off": true}, schema: extended},
		{value: map[string]any{"on": true, "id": 1.0}, schema: map[string]any{"$ref": "#/components/schemas/object", "properties": withID["properties"]}, fits: true},
		{value: map[string]any{"off": true}, schema: map[string]any{"anyOf": []any{withID, map[string]any{}}}, fits: true},
		{value: map[string]any{"off": true}, schema: map[string]any{"anyOf": []any{withID, map[string]any{"type": "null"}}}},
		{value: map[string]any{"off": true}, schema: map[string]any{"allOf": []any{withID, map[string]any{}}}},
		{value: map[string]any{"on": true, "id": 1.0}, schema: variants, fits: true},
		{value: map[string]any{"off": true, "id": 1.0}, schema: variants},
		{value: map[string]any{"on": true}, schema: map[string]any{"type": "object", "properties": map[string]any{}}},
		{value: map[string]any{"id": 1.0, "label": "a"}, schema: labels, fits: true},
		{value: map[string]any{"id": 1.0, "label": 1.0}, schema: labels},
		{value: map[string]any{"id": 1.0}, schema: map[string]any{"type": "object", "additionalProperties": false}},
	} {
		require.Equal(t, tc.fits, newExampleCheck(reg).fits(tc.value, tc.schema, ""), "%v in %v", tc.value, tc.schema)
	}
}

// expectWireType checks that the body of mediaType documents the property "value" of model as want, that marshal writes
// a value of the type of writes for it, and that a route binds what marshal wrote. It returns the schemas of the JSON
// body and of that one.
func expectWireType(t *testing.T, model, want, writes any, mediaType string, marshal func(any) ([]byte, error), unmarshal func([]byte, any) error) map[string]any {
	t.Helper()
	var bound reflect.Value
	app := fiber.New(fiber.Config{
		CBOREncoder: cbor.Marshal, CBORDecoder: cbor.Unmarshal, MsgPackEncoder: msgpack.Marshal, MsgPackDecoder: msgpack.Unmarshal,
	})
	Doc(app.Post("/x", func(c fiber.Ctx) error {
		bound = reflect.New(reflect.TypeOf(model))
		return c.Bind().Body(bound.Interface())
	})).Accepts(model, fiber.MIMEApplicationJSON, mediaType)
	spec := modelSpec(t, app)
	forJSON, _ := formEntry(t, spec, "/x", fiber.MIMEApplicationJSON)
	entry, schema := formEntry(t, spec, "/x", mediaType)
	require.Equal(t, want, requireMap(t, schema["properties"])["value"])

	body, err := marshal(model)
	require.NoError(t, err)
	var written map[string]any
	require.NoError(t, unmarshal(body, &written))
	require.IsType(t, writes, written["value"])
	req := httptest.NewRequest(fiber.MethodPost, "/x", bytes.NewReader(body))
	req.Header.Set(fiber.HeaderContentType, mediaType)
	apptest.Expect(t, app, req, fiber.StatusOK)
	require.Equal(t, model, bound.Elem().Interface())
	return map[string]any{fiber.MIMEApplicationJSON: forJSON["schema"], mediaType: entry["schema"]}
}

type msgpackField[T any] struct {
	Value T `msgpack:"value"`
}

type msgpackExample struct {
	Value cborLevel `msgpack:"value" openapi:"description:Severity,example:low,enum:low|high,format:level"`
}

type msgpackNestedExample struct {
	Value map[string][]cborLevel `msgpack:"value" openapi:"enum:low|high"`
}

// msgpackEmbedded embeds a time.Time, whose fields MessagePack flattens: it has none.
type msgpackEmbedded struct {
	time.Time
	Value int `msgpack:"value"`
}

// alikeNames has the names and types of JSON in each format, so an example of it is right in all of them.
type alikeNames struct {
	Code string `json:"code" cbor:"code" msgpack:"code"`
}

// optionNames is written as an array in CBOR alone.
type optionNames struct {
	_    struct{} `cbor:",toarray"` //nolint:revive // the encoder reads this tag
	Code string   `json:"code" cbor:"code" msgpack:"code"`
}

type exampleOfAStruct struct {
	Option  optionNames `json:"option" cbor:"option" msgpack:"option" openapi:"example:{\"code\":\"a\"}"`
	Same    alikeNames  `json:"same" cbor:"same" msgpack:"same" openapi:"example:{\"code\":\"a\"}"`
	Renamed wireChild   `json:"renamed" cbor:"renamed" msgpack:"renamed" openapi:"example:{\"size\":1}"`
}

func Test_OpenAPI_ExampleOfAStructField(t *testing.T) {
	t.Parallel()
	schemas := componentsOf(t, rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/x", listUsers)).Accepts(exampleOfAStruct{}, fiber.MIMEApplicationCBOR, fiber.MIMEApplicationMsgPack)
	}))
	for _, component := range []string{"exampleOfAStruct_cbor", "exampleOfAStruct_msgpack"} {
		properties := requireMap(t, schemas[component]["properties"])
		require.Equal(t, map[string]any{"code": "a"}, requireMap(t, properties["same"])["example"], component)
		require.NotContains(t, properties["renamed"], "example", component)
	}
	require.NotContains(t, requireMap(t, schemas["exampleOfAStruct_cbor"]["properties"])["option"], "example")
	require.Contains(t, requireMap(t, schemas["exampleOfAStruct_msgpack"]["properties"])["option"], "example")
}

func Test_OpenAPI_MsgPackListOfAConfiguredByte(t *testing.T) {
	t.Parallel()
	configured := map[string]any{"type": "integer", "enum": []any{1.0, 2.0}}
	app := fiber.New()
	Doc(app.Post("/x", listUsers)).Accepts(msgpackField[[2]cborByte]{}, fiber.MIMEApplicationMsgPack)
	spec := modelSpec(t, app, Config{TypeSchemas: map[reflect.Type]any{reflect.TypeFor[cborByte](): configured}})
	_, schema := formEntry(t, spec, "/x", fiber.MIMEApplicationMsgPack)
	require.Equal(t, map[string]any{"type": "array", "items": configured}, requireMap(t, schema["properties"])["value"])
}

func Test_OpenAPI_MsgPackTypes(t *testing.T) {
	t.Parallel()
	num, text, data, object := uint8(0), "", []byte{}, map[any]any{}
	bytesSchema := map[string]any{"type": "string", "format": "byte"}
	integers := map[string]any{"type": "array", "items": integerSchema}
	for name, tc := range map[string]struct{ model, want, writes any }{
		"int with a text":     {model: msgpackField[cborLevel]{Value: 1}, want: integerSchema, writes: num},
		"list of them":        {model: msgpackField[[]cborLevel]{Value: []cborLevel{1}}, want: integers, writes: []any{}},
		"text of the tag":     {model: msgpackExample{Value: 1}, want: map[string]any{"type": "integer", "description": "Severity"}, writes: num},
		"enum of elements":    {model: msgpackNestedExample{Value: map[string][]cborLevel{}}, want: map[string]any{"type": "object", "additionalProperties": integers}, writes: object},
		"struct with a text":  {model: msgpackField[cborRecord]{}, want: componentRef("cborRecord_msgpack"), writes: object},
		"struct with bytes":   {model: msgpackField[url.URL]{}, want: componentRef("URL_msgpack"), writes: object},
		"byte array, text":    {model: msgpackField[cborID]{}, want: bytesSchema, writes: data},
		"byte array":          {model: msgpackField[[4]byte]{}, want: bytesSchema, writes: data},
		"list of a byte type": {model: msgpackField[[]cborByte]{Value: []cborByte{1}}, want: integers, writes: []any{}},
		"net.IP":              {model: msgpackField[net.IP]{Value: net.IP{127, 0, 0, 1}}, want: bytesSchema, writes: data},
		"json.RawMessage":     {model: msgpackField[json.RawMessage]{Value: json.RawMessage("1")}, want: bytesSchema, writes: data},
		"json.Number":         {model: msgpackField[json.Number]{Value: "1"}, want: stringSchema, writes: text},
		"time.Time":           {model: msgpackField[time.Time]{Value: time.Unix(1, 0).UTC()}, want: map[string]any{}, writes: time.Time{}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			expectWireType(t, tc.model, tc.want, tc.writes, fiber.MIMEApplicationMsgPack, msgpack.Marshal, msgpack.Unmarshal)
		})
	}
	embedded := rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/x", listUsers)).Accepts(msgpackEmbedded{}, fiber.MIMEApplicationMsgPack)
	})
	_, schema := formEntry(t, embedded, "/x", fiber.MIMEApplicationMsgPack)
	require.Equal(t, []string{"value"}, rfKeys(requireMap(t, schema["properties"])))
}

// jsonOnly, jsonText and xmlOwn write a JSON, a text and an XML of their own.
type (
	jsonOnly struct {
		Size int `xml:"size"`
	}
	jsonText int
	xmlOwn   int
)

func (jsonOnly) MarshalJSON() ([]byte, error) { return []byte(`"json"`), nil }
func (jsonText) MarshalJSON() ([]byte, error) { return []byte("1"), nil }
func (jsonText) MarshalText() ([]byte, error) { return []byte("text"), nil }
func (*jsonText) UnmarshalText([]byte) error  { return nil }

func (xmlOwn) MarshalXML(e *xml.Encoder, start xml.StartElement) error {
	return e.EncodeElement("own", start) //nolint:wrapcheck // the encoder reports the error as its own
}

func (*xmlOwn) UnmarshalXML(d *xml.Decoder, _ xml.StartElement) error {
	return d.Skip() //nolint:wrapcheck // the decoder reports the error as its own
}

type xmlField[T any] struct {
	Value T `xml:"value"`
}

type xmlCounted struct {
	Value []byte `xml:"value" validate:"len=4" openapi:"description:Raw,example:YWJjZA=="`
}

type xmlNestedExample struct {
	Value [][]byte `xml:"value" openapi:"enum:YQ==|Yg=="`
}

type xmlTime struct {
	Value time.Time `xml:"value" openapi:"example:1970-01-01T00:00:01Z"`
}

func Test_OpenAPI_XMLTypes(t *testing.T) {
	t.Parallel()
	dateTime := map[string]any{"type": "string", "format": "date-time", "example": "1970-01-01T00:00:01Z"}
	for name, tc := range map[string]struct {
		model, want any
		writes      string
		unread      bool // encoding/xml writes the type but cannot read it
	}{
		"struct with a JSON":  {model: xmlField[jsonOnly]{}, want: componentRef("jsonOnly_xml"), writes: "<size>0</size>"},
		"JSON and a text":     {model: xmlField[jsonText]{}, want: stringSchema, writes: "text"},
		"int with a text":     {model: xmlField[cborLevel]{}, want: stringSchema, writes: "low"},
		"pointer text":        {model: xmlField[ptrTextID]{}, want: map[string]any{}, writes: "<V>0</V>"},
		"own XML":             {model: xmlField[xmlOwn]{}, want: map[string]any{}, writes: "own"},
		"[]byte":              {model: xmlField[[]byte]{Value: []byte("a b")}, want: stringSchema, writes: "a b"},
		"counted []byte":      {model: xmlCounted{Value: []byte("abcd")}, want: map[string]any{"type": "string", "description": "Raw"}, writes: "abcd"},
		"enum of elements":    {model: xmlNestedExample{Value: [][]byte{[]byte("a")}}, want: map[string]any{"type": "array", "items": stringSchema}, writes: "a"},
		"list of a byte type": {model: xmlField[[]cborByte]{Value: []cborByte{'a'}}, want: stringSchema, writes: "a"},
		"byte array":          {model: xmlField[[2]byte]{Value: [2]byte{'a', 'b'}}, want: stringSchema, writes: "ab", unread: true},
		"json.RawMessage":     {model: xmlField[json.RawMessage]{Value: json.RawMessage("1")}, want: stringSchema, writes: "1"},
		"json.Number":         {model: xmlField[json.Number]{Value: "1"}, want: stringSchema, writes: "1"},
		"net.IP":              {model: xmlField[net.IP]{Value: net.IP{127, 0, 0, 1}}, want: stringSchema, writes: "127.0.0.1"},
		"time.Time":           {model: xmlTime{Value: time.Unix(1, 0).UTC()}, want: dateTime, writes: "1970-01-01T00:00:01Z"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			Doc(app.Post("/x", func(c fiber.Ctx) error {
				return c.Bind().WithAutoHandling().XML(reflect.New(reflect.TypeOf(tc.model)).Interface())
			})).Accepts(tc.model, fiber.MIMEApplicationXML)
			_, schema := formEntry(t, modelSpec(t, app), "/x", fiber.MIMEApplicationXML)
			require.Equal(t, tc.want, requireMap(t, schema["properties"])["value"])

			body, err := xml.Marshal(tc.model)
			require.NoError(t, err)
			require.Contains(t, string(body), "<value>"+tc.writes+"</value>")
			req := httptest.NewRequest(fiber.MethodPost, "/x", bytes.NewReader(body))
			req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationXML)
			status := fiber.StatusOK
			if tc.unread {
				status = fiber.StatusBadRequest
			}
			apptest.Expect(t, app, req, status)
		})
	}
}

// xmlEmbeds embeds structs with a name or an option in their xml tags, which encoding/xml ignores. It has the XMLName of
// the first, and a time.Time has no field to write.
type xmlEmbeds struct {
	time.Time
	xmlNamed   `xml:"root"`
	cborRecord `xml:",omitempty"`
	jsonOnly   `xml:"-"`
	Own        int `xml:"own"`
}

type xmlNamed struct {
	XMLName xml.Name `xml:"root"`
	Named   int      `xml:"inner"`
}

// xmlUnnamed has an XMLName of its own, so that of the embedded struct does not count.
type xmlUnnamed struct {
	XMLName xml.Name
	xmlNamed
}

// XMLPart has the names of JSON, and its fields are part of xmlWhole in both formats.
type XMLPart struct {
	Part int `json:"part" xml:"part"`
}

type xmlWhole struct {
	XMLPart `xml:"ignored"`
}

type xmlWholeField struct {
	Whole xmlWhole `json:"whole" xml:"whole" openapi:"example:{\"part\":1}"`
}

func Test_OpenAPI_XMLExampleOfAnEmbeddingStruct(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/x", listUsers)).Accepts(xmlWholeField{}, fiber.MIMEApplicationXML)
	})
	_, schema := formEntry(t, spec, "/x", fiber.MIMEApplicationXML)
	require.Equal(t, map[string]any{"part": 1.0}, requireMap(t, requireMap(t, schema["properties"])["whole"])["example"])
}

func Test_OpenAPI_XMLEmbeddedStructs(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/x", listUsers)).Accepts(xmlEmbeds{}, fiber.MIMEApplicationXML)
		Doc(app.Post("/unnamed", listUsers)).Accepts(xmlUnnamed{}, fiber.MIMEApplicationXML)
	})
	_, schema := formEntry(t, spec, "/x", fiber.MIMEApplicationXML)
	require.Equal(t, map[string]any{"inner": integerSchema, "Size": integerSchema, "own": integerSchema}, schema["properties"])
	require.ElementsMatch(t, []any{"inner", "Size", "own"}, schema["required"])
	require.Equal(t, map[string]any{"name": "root"}, schema["xml"])
	_, unnamed := formEntry(t, spec, "/unnamed", fiber.MIMEApplicationXML)
	require.NotContains(t, unnamed, "xml")
	body, err := xml.Marshal(xmlEmbeds{})
	require.NoError(t, err)
	require.Equal(t, "<root><inner>0</inner><Size>0</Size><own>0</own></root>", string(body))
}

type XMLDeep struct {
	XMLName xml.Name `xml:"deep"`
}

type XMLDeeper struct{ XMLDeep }

type XMLShallow struct {
	XMLName xml.Name `xml:"shallow"`
	Other   xml.Name `xml:"other"`
}

type xmlDeepFirst struct {
	XMLDeeper
	XMLShallow
}

type xmlShallowFirst struct {
	XMLShallow
	XMLDeeper
}

type xmlNotNamed struct {
	XMLShallow `xml:"-"` //nolint:staticcheck // the tag leaves out the struct and its name
	Other      xml.Name  `xml:"other"`
}

type xmlHiddenEmbed struct {
	XMLDeeper `openapi:"-"`
	XMLShallow
}

// XMLName is embedded under the name of the field that names the root.
type XMLName struct {
	Other xml.Name `xml:"other"`
}

type xmlEmbeddedName struct {
	XMLName `xml:"ignored"`
}

type xmlHiddenName struct {
	XMLName xml.Name `xml:"hidden" openapi:"-"`
	Other   xml.Name `xml:"other"`
}

// XMLLoop embeds itself, which encoding/xml never returns from.
type XMLLoop struct {
	*XMLLoop
	Other xml.Name `xml:"other"`
}

func Test_OpenAPI_XMLRootName(t *testing.T) {
	t.Parallel()
	other := map[string]any{"other": map[string]any{"type": "object"}}
	for _, tc := range []struct {
		model any
		root  any
		body  string
	}{
		{model: xmlDeepFirst{}, root: map[string]any{"name": "deep"}, body: "<deep><other></other></deep>"},
		{model: xmlShallowFirst{}, root: map[string]any{"name": "shallow"}, body: "<shallow><other></other></shallow>"},
		{model: xmlHiddenEmbed{}, body: "<deep><other></other></deep>"},
		{model: xmlEmbeddedName{}, body: "<xmlEmbeddedName><other></other></xmlEmbeddedName>"},
		{model: xmlHiddenName{}, body: "<hidden><other></other></hidden>"},
		{model: XMLLoop{}},
		{model: xmlNotNamed{}, body: "<xmlNotNamed><other></other></xmlNotNamed>"},
	} {
		t.Run(reflect.TypeOf(tc.model).Name(), func(t *testing.T) {
			t.Parallel()
			spec := rfSpec(t, func(app *fiber.App) {
				Doc(app.Post("/x", listUsers)).Accepts(tc.model, fiber.MIMEApplicationXML)
			})
			_, schema := formEntry(t, spec, "/x", fiber.MIMEApplicationXML)
			require.Equal(t, tc.root, schema["xml"])
			require.Equal(t, other, schema["properties"])
			if tc.body == "" {
				return
			}
			body, err := xml.Marshal(tc.model)
			require.NoError(t, err)
			require.Equal(t, tc.body, string(body))
		})
	}
}

type XMLSearch struct {
	Query string `query:"q"`
	Text  string `xml:"text"`
}

type xmlEmbedsQuery struct {
	XMLSearch `xml:",any"`
}

func Test_OpenAPI_XMLEmbeddedQueryParameter(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/x", listUsers)).Accepts(xmlEmbedsQuery{}, fiber.MIMEApplicationXML).
			Returns(fiber.StatusOK, xmlEmbedsQuery{}, fiber.MIMEApplicationXML)
	})
	_, schema := formEntry(t, spec, "/x", fiber.MIMEApplicationXML)
	require.Equal(t, []any{"text"}, schema["required"])
}

// xmlAttr writes a text of its own, but only as an attribute.
type xmlAttr int

func (xmlAttr) MarshalXMLAttr(name xml.Name) (xml.Attr, error) {
	return xml.Attr{Name: name, Value: "own"}, nil
}

type xmlAttrs struct {
	Attribute xmlAttr `xml:"attribute,attr" openapi:"example:1"`
	Element   xmlAttr `xml:"element"`
}

func Test_OpenAPI_XMLAttributeMarshaler(t *testing.T) {
	t.Parallel()
	spec := rfSpec(t, func(app *fiber.App) {
		Doc(app.Post("/x", listUsers)).Accepts(xmlAttrs{}, fiber.MIMEApplicationXML)
	})
	_, schema := formEntry(t, spec, "/x", fiber.MIMEApplicationXML)
	attribute := map[string]any{"xml": map[string]any{"attribute": true}}
	require.Equal(t, map[string]any{"attribute": attribute, "element": integerSchema}, schema["properties"])
	body, err := xml.Marshal(xmlAttrs{})
	require.NoError(t, err)
	require.Equal(t, `<xmlAttrs attribute="own"><element>0</element></xmlAttrs>`, string(body))
}

// cborUnread has types CBOR writes in another way than JSON, but only in fields that are no part of a request body.
type cborUnread struct {
	Since  time.Time `query:"since"`
	Hidden time.Time `json:"-"`
	at     time.Time
	Name   string `json:"name"`
}

func Test_OpenAPI_CBORSharesTheJSONComponent(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Doc(app.Post("/x", listUsers)).Accepts(cborUnread{at: time.Time{}}, fiber.MIMEApplicationJSON, fiber.MIMEApplicationCBOR)
	spec := modelSpec(t, app)
	require.Equal(t, []string{"cborUnread_request"}, rfKeys(componentsOf(t, spec)))
}

// providedNames describes itself by a model with cbor tags.
type providedNames struct{}

func (providedNames) OpenAPISchema() map[string]any {
	return map[string]any{"oneOf": []any{wireChild{}}}
}

func Test_OpenAPI_CBORNamesOfSchemasAndItems(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Doc(app.Post("/provided", listUsers)).Accepts(providedNames{}, fiber.MIMEApplicationCBOR)
	schemas := componentsOf(t, modelSpec(t, app, Config{OpenAPIVersion: "3.2.0"}))
	require.Equal(t, []any{componentRef("wireChild_cbor")}, schemas["providedNames_cbor"]["oneOf"])
	app = fiber.New()
	Doc(app.Post("/items", listUsers)).ResponseContent(fiber.StatusOK, "items", map[string]RouteMediaType{fiber.MIMEApplicationCBOR: {ItemSchema: wireChild{}}})
	require.Contains(t, componentsOf(t, modelSpec(t, app, Config{OpenAPIVersion: "3.2.0"})), "wireChild_cbor")

	cyclic := map[string]any{"type": "object"}
	cyclic["not"] = cyclic
	app = fiber.New()
	Doc(app.Post("/cyclic", listUsers)).Accepts(cyclic, fiber.MIMEApplicationCBOR)
	_, err := Generate(app)
	require.Error(t, err)
}

// sourcedBody has fields that are only parameters, which no body holds, and one that is both.
type sourcedBody struct {
	Trace string `header:"X-Trace"`
	Query string `json:"-" query:"q"`
	ID    int    `json:"id" uri:"id"`
}

func Test_OpenAPI_MsgPackBodyLeavesOutParameters(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Doc(app.Post("/x", listUsers)).Accepts(sourcedBody{}, fiber.MIMEApplicationMsgPack, fiber.MIMEApplicationCBOR)
	spec := modelSpec(t, app)
	_, schema := formEntry(t, spec, "/x", fiber.MIMEApplicationMsgPack)
	require.Equal(t, map[string]any{"ID": integerSchema}, schema["properties"])
	_, schema = formEntry(t, spec, "/x", fiber.MIMEApplicationCBOR)
	require.Equal(t, map[string]any{"id": integerSchema}, schema["properties"])
}

// typedCookieShadow is cookieShadow for a typed route, which binds only tagged fields.
//
//nolint:govet // fieldalignment: the tagged field must come first to exercise shadowing
type typedCookieShadow struct { // betteralign:ignore - see above
	Second int    `cookie:"First"`
	First  string `cookie:",omitempty"`
}

type CookieLeft struct {
	By string `cookie:"left"`
}

type CookieRight struct {
	By string `cookie:",omitempty"`
}

// cookieTwins embeds two fields called By, one of them with no name in its tag.
type cookieTwins struct {
	CookieLeft
	CookieRight
}

type HiddenPart struct {
	Secret string `form:"secret"`
}

type NestedPart struct {
	HiddenPart
	Shown string `form:"shown"`
}

// hidesPart embeds a struct twice. The form fills the hidden copy, which is less deep, and never the other one.
type hidesPart struct {
	HiddenPart `openapi:"-"`
	NestedPart
}

func Test_OpenAPI_TypedRoutesDocumentTheFieldTheyFill(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Typed(app, fiber.MethodGet, "/cookie", func(_ fiber.Ctx, req *typedCookieShadow) (*userResponse, error) {
		return &userResponse{Echo: fmt.Sprintf("%d|%s", req.Second, req.First)}, nil
	})
	Typed(app, fiber.MethodGet, "/twins", func(_ fiber.Ctx, req *cookieTwins) (*userResponse, error) {
		return &userResponse{Echo: req.CookieLeft.By + "|" + req.CookieRight.By}, nil
	})
	Typed(app, fiber.MethodPost, "/form", func(_ fiber.Ctx, req *hidesPart) (*userResponse, error) {
		return &userResponse{Echo: req.Secret + "|" + req.NestedPart.Secret + "|" + req.Shown}, nil
	})
	spec := modelSpec(t, app)

	apptest.ExpectBody(t, app, apptest.Req(fiber.MethodGet, "/cookie", apptest.WithHeader(fiber.HeaderCookie, "First=7")), fiber.StatusOK, `{"echo":"7|"}`)
	params := chainParams(t, modelOperation(t, spec, "/cookie", "get"))
	require.Len(t, params, 1)
	require.Equal(t, integerSchema, params["cookie:First"]["schema"])

	apptest.ExpectBody(t, app, apptest.Req(fiber.MethodGet, "/twins", apptest.WithHeader(fiber.HeaderCookie, "left=a; By=b")), fiber.StatusOK, `{"echo":"a|b"}`)
	require.ElementsMatch(t, []string{"cookie:left", "cookie:By"}, paramKeys(t, modelOperation(t, spec, "/twins", "get")))

	apptest.ExpectBody(t, app, strictPost("/form", fiber.MIMEApplicationForm, "secret=a&shown=b"), fiber.StatusOK, `{"echo":"a||b"}`)
	_, schema := formEntry(t, spec, "/form", fiber.MIMEApplicationForm)
	require.Equal(t, []string{"shown"}, rfKeys(requireMap(t, schema["properties"])))
}

// CycleNode and CycleEdge lead back to each other: a node holds an edge by an embedded pointer, and an edge a node by
// value.
type CycleNode struct {
	*CycleEdge
	Size int `form:"size" query:"size" header:"Size"`
}

type CycleEdge struct {
	Next CycleNode `form:"next" query:"next" header:"Next"`
}

func Test_OpenAPI_RecursiveStructRequiresNothing(t *testing.T) {
	t.Parallel()
	_, schema := formOf(t, CycleNode{})
	require.Contains(t, schema["properties"], "size")
	require.NotContains(t, schema, "required")
	for _, in := range []ParamLocation{ParamInQuery, ParamInHeader} {
		params, _ := paramsOf(t, in, "/x", CycleNode{})
		require.NotEmpty(t, params)
		for name, param := range params {
			require.NotEqual(t, true, param["required"], name)
		}
	}
}

// An embedded pointer that leads back to its struct promotes nothing. The binder reads it as a field of its type's name.
func Test_OpenAPI_EmbeddedPointerThatLeadsBackIsAField(t *testing.T) {
	t.Parallel()
	bound, err := bindFrom[CycleNode](t, "query", "CycleEdge[next][size]", "1", "next[size]", "2")
	require.NoError(t, err)
	require.Equal(t, CycleNode{CycleEdge: &CycleEdge{Next: CycleNode{Size: 1}}}, bound)

	params, schemas := paramsOf(t, ParamInQuery, "/x", CycleNode{})
	require.ElementsMatch(t, []string{"query:CycleEdge", "query:size"}, rfKeys(params))
	require.Equal(t, componentRef("CycleEdge_query"), params["query:CycleEdge"]["schema"])
	require.ElementsMatch(t, []string{"CycleEdge", "size"}, rfKeys(requireMap(t, schemas["CycleNode_query"]["properties"])))
	require.Equal(t, map[string]any{"next": componentRef("CycleNode_query")}, schemas["CycleEdge_query"]["properties"])
	_, schema := formOf(t, CycleNode{})
	require.ElementsMatch(t, []string{"CycleEdge", "size"}, rfKeys(requireMap(t, schema["properties"])))
	params, _ = paramsOf(t, ParamInHeader, "/x", CycleNode{})
	require.Contains(t, params, "header:CycleEdge.Next.Size")
	require.NotContains(t, params, "header:Next.Size")

	// A pointer that does not lead back, to a struct that is part of a cycle, promotes its fields.
	params, _ = paramsOf(t, ParamInQuery, "/x", holdsCycle{})
	require.ElementsMatch(t, []string{"query:CycleEdge", "query:size", "query:name"}, rfKeys(params))
	held, err := bindFrom[holdsCycle](t, "query", "size", "1", "CycleEdge[next][size]", "2")
	require.NoError(t, err)
	require.Equal(t, holdsCycle{CycleNode: &CycleNode{Size: 1, CycleEdge: &CycleEdge{Next: CycleNode{Size: 2}}}}, held)

	// A typed route binds the fields of the edge itself, through its view of the request.
	app := fiber.New()
	Typed(app, fiber.MethodGet, "/x", func(_ fiber.Ctx, req *CycleNode) (*userResponse, error) {
		return &userResponse{Echo: strconv.Itoa(req.Next.Size) + "|" + strconv.Itoa(req.Next.Next.Size)}, nil
	})
	apptest.ExpectBody(t, app, "/x?next[size]=1&next[CycleEdge][next][size]=2", fiber.StatusOK, `{"echo":"1|2"}`)
	require.Contains(t, paramKeys(t, modelOperation(t, modelSpec(t, app), "/x", "get")), "query:next")
	for _, tt := range []struct{ tag, source, want string }{
		{tag: tagJSON, source: "query", want: "next[CycleEdge][next][size]"},
		{tag: tagForm, source: locationBody, want: "next.CycleEdge.next.size"},
		{tag: tagJSON, source: locationBody, want: "Next.Next.Size"}, // encoding/json promotes the fields
	} {
		name, in := clientFieldPath("CycleNode.CycleEdge.Next.CycleEdge.Next.Size", reflect.TypeFor[CycleNode](), tt.tag, fieldSources{"0.0": tt.source})
		require.Equal(t, tt.source, in)
		require.Equal(t, tt.want, name)
	}

	// Two structs that embed pointers to each other lead back too. A struct the binder skips does not.
	params, _ = paramsOf(t, ParamInQuery, "/x", MutualLeft{})
	require.ElementsMatch(t, []string{"query:left", "query:MutualRight"}, rfKeys(params))
	mutual, err := bindFrom[MutualLeft](t, "query", "MutualRight[right]", "1", "right", "2")
	require.NoError(t, err)
	require.Equal(t, MutualLeft{MutualRight: &MutualRight{Right: 1}}, mutual)
	params, _ = paramsOf(t, ParamInQuery, "/x", skipsCycle{})
	require.ElementsMatch(t, []string{"query:outer", "query:inner"}, rfKeys(params))
	skips, err := bindFrom[skipsCycle](t, "query", "inner", "1")
	require.NoError(t, err)
	require.Equal(t, 1, skips.Inner)
}

type MutualLeft struct {
	*MutualRight
	Left int `query:"left"`
}

type MutualRight struct {
	*MutualLeft
	Right int `query:"right"`
}

type skipsCycle struct {
	*SkippedCycle
	Outer int `query:"outer"`
}

type SkippedCycle struct {
	Back  skipsCycle `query:"-"`
	Inner int        `query:"inner"`
}

type holdsCycle struct {
	*CycleNode
	Name string `query:"name"`
}

type OrderedPart struct {
	Third string `query:"third" json:"id" form:"form_name"`
	First string `query:"first" json:"other"`
}

type orderedModel struct {
	OrderedPart
	Second string `query:"second" form:"form_name"`
	Fourth string `query:"fourth"`
}

func Test_OpenAPI_BoundFieldOrder(t *testing.T) {
	t.Parallel()
	names := func(typed bool) []string { //nolint:revive // flag-parameter: typed is a property of the model
		var out []string
		reg := newSchemaRegistry(&Config{}, dialect{})
		for _, param := range expandParameterModels([]RouteParameterModel{{In: ParamInQuery, Model: orderedModel{}, taggedOnly: typed}}, reg) {
			out = append(out, param.Name)
		}
		return out
	}
	require.Equal(t, []string{"third", "first", "second", "fourth"}, names(false), "as the struct declares them")
	require.Equal(t, []string{"second", "fourth", "third", "first"}, names(true), "as the view of a typed route declares them")
}

// partlyFilled embeds two pointers. No decoder can allocate the struct behind the unexported one, so no request fills
// its fields. They still take their names.
type partlyFilled struct {
	*unfilledPart
	*FilledPart
}

type unfilledPart struct {
	Lost  int `json:"lost" xml:"lost" form:"lost" query:"lost" header:"Lost" cookie:"lost"`
	Taken int `json:"taken" xml:"taken" form:"taken" query:"taken" header:"Taken" cookie:"taken"`
}

type FilledPart struct {
	*unfilledDeep
	TakenPart
	Found int `json:"found" xml:"found" form:"found" query:"found" header:"Found" cookie:"found"`
}

type unfilledDeep struct {
	Deep int `json:"deep" xml:"deep" form:"deep" query:"deep" header:"Deep" cookie:"deep"`
}

type TakenPart struct {
	Taken int `json:"taken" xml:"taken" form:"taken" query:"taken" header:"Taken" cookie:"taken"`
}

// partlyFilledPairs carries every field of partlyFilled.
var partlyFilledPairs = []string{"lost", "1", "taken", "2", "deep", "3", "found", "4"}

func Test_OpenAPI_BinderCannotFillAnUnexportedPointer(t *testing.T) {
	t.Parallel()
	want := partlyFilled{FilledPart: &FilledPart{Found: 4}}
	for in, name := range map[ParamLocation]string{ParamInQuery: "found", ParamInHeader: "Found", ParamInCookie: "found"} {
		bound, err := bindFrom[partlyFilled](t, string(in), partlyFilledPairs...)
		require.NoError(t, err)
		require.Equal(t, want, bound, in)
		params, _ := paramsOf(t, in, "/x", partlyFilled{})
		require.Equal(t, []string{string(in) + ":" + name}, rfKeys(params))
	}
	bound, err := bindFrom[partlyFilled](t, "form", partlyFilledPairs...)
	require.NoError(t, err)
	require.Equal(t, want, bound)
	_, form := formOf(t, partlyFilled{})
	require.Equal(t, []string{"found"}, rfKeys(requireMap(t, form["properties"])))
}

// TextRoot holds itself only through a struct the binder reads from a text. The default of that field keeps the binder
// from looking into it, so TextEdge does not lead back and its fields are promoted.
type TextRoot struct {
	*TextEdge
	Size int `query:"size"`
}

type TextEdge struct {
	Next rootText `query:"next,default:x"`
}

type rootText struct {
	text string
	TextRoot
}

func (r *rootText) UnmarshalText(text []byte) error {
	r.text = string(text)
	return nil
}

// textCycle does too. Unless its Part has something to set before a request is read, the binder does not look into the
// text: textEdge then promotes next as NextPart does, and neither takes it. Otherwise textEdge leads back, and NextPart
// takes it.
type textCycle[P any] struct {
	*textEdge[P]
	Part P `query:"part"`
	NextPart
}

type textEdge[P any] struct {
	Next cycleText[P] `query:"next"`
}

type cycleText[P any] struct{ textCycle[P] }

func (*cycleText[P]) UnmarshalText([]byte) error { return nil }

// BackRoot holds itself through an embedded struct, which the binder looks into even with a default.
type BackRoot struct {
	*BackEdge
	Size int `query:"size"`
}

type BackEdge struct {
	BackText `query:"back,default:x"`
	// UnmarshalText hides the method BackText would promote, so only BackText is read from a text.
	UnmarshalText int `query:"-"`
}

type BackText struct{ BackRoot }

func (*BackText) UnmarshalText([]byte) error { return nil }

type NextPart struct {
	Next int `query:"next"`
}

func Test_OpenAPI_TextDoesNotLeadBack(t *testing.T) {
	t.Parallel()
	params, _ := paramsOf(t, ParamInQuery, "/x", TextRoot{})
	require.ElementsMatch(t, []string{"query:size", "query:next"}, rfKeys(params))
	bound, err := bindFrom[TextRoot](t, "query", "next", "a")
	require.NoError(t, err)
	require.NotNil(t, bound.TextEdge)
	require.Equal(t, "a", bound.Next.text)

	params, _ = paramsOf(t, ParamInQuery, "/x", BackRoot{})
	require.NotContains(t, rfKeys(params), "query:back")
	back, err := bindFrom[BackRoot](t, "query", "size", "1")
	require.NoError(t, err)
	require.Equal(t, BackRoot{Size: 1}, back)

	expectNext[struct{}](t, 0)
	expectNext[struct {
		Size int `query:"size,default:1"`
	}](t, 1)
	expectNext[struct{ *FilledPart }](t, 1)
	// The binder does not see a field tagged "-", nor the default in it.
	expectNext[struct {
		Skipped struct {
			Size int `query:"size,default:1"`
		} `query:"-"`
	}](t, 0)
}

// expectNext binds next=1 to a textCycle and checks the value of NextPart and that next is documented when it is set.
func expectNext[P any](t *testing.T, want int) {
	t.Helper()
	params, _ := paramsOf(t, ParamInQuery, "/x", textCycle[P]{})
	bound, err := bindFrom[textCycle[P]](t, "query", "next", "1")
	require.NoError(t, err)
	require.Equal(t, want, bound.NextPart.Next)
	if want == 0 {
		require.NotContains(t, rfKeys(params), "query:next")
	} else {
		require.Contains(t, rfKeys(params), "query:next")
	}
}

type partlyFilledHolder struct {
	Items []partlyFilled `json:"items"`
}

// stateful embeds a pointer to an unexported struct that no schema has a field of.
type stateful struct {
	*state
	Name string `json:"name"`
}

type state struct {
	Busy bool `json:"-" xml:"-"`
}

// fillsItself decodes its own JSON, so it can allocate the struct behind its unexported pointer.
type fillsItself struct {
	*unfilledDeep
}

func (f *fillsItself) UnmarshalJSON(data []byte) error {
	f.unfilledDeep = &unfilledDeep{}
	return json.Unmarshal(data, f.unfilledDeep) //nolint:wrapcheck // the error of the test's own decoding
}

func Test_OpenAPI_RequestLeavesOutAnUnexportedPointer(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	bodies := []string{fiber.MIMEApplicationJSON, fiber.MIMEApplicationXML, fiber.MIMEApplicationForm, fiber.MIMEApplicationMsgPack}
	for path, model := range map[string]any{"/a": partlyFilledHolder{}, "/b": partlyFilled{}, "/c": stateful{}, "/d": fillsItself{}} {
		Doc(app.Post(path, listUsers)).Accepts(model, bodies...).Returns(fiber.StatusOK, model, bodies...)
	}
	schemas := modelSchemas(t, modelSpec(t, app))
	names := func(component string) []string {
		require.Contains(t, schemas, component)
		return rfKeys(requireMap(t, requireMap(t, schemas[component])["properties"]))
	}
	for _, format := range []string{"", "_xml"} {
		require.Equal(t, []string{"found"}, names("partlyFilled"+format+"_request"))
		require.ElementsMatch(t, []string{"deep", "found", "lost", "taken"}, names("partlyFilled"+format), "an encoder writes them")
	}
	items := requireMap(t, requireMap(t, requireMap(t, schemas["partlyFilledHolder_request"])["properties"])["items"])
	require.Equal(t, componentRef("partlyFilled_request"), items["items"])
	for _, alike := range []string{"stateful_request", "stateful_xml_request", "partlyFilled_form_request", "partlyFilled_msgpack_request"} {
		require.NotContains(t, schemas, alike, "the request is like the response")
	}
	require.Contains(t, schemas, "partlyFilled_form")
	require.Contains(t, schemas, "partlyFilled_msgpack")
	require.Equal(t, []string{"deep"}, names("fillsItself_request"))

	// encoding/json refuses each field the request leaves out.
	for name, refused := range map[string]bool{"lost": true, "taken": true, "deep": true, "found": false} {
		err := json.Unmarshal([]byte(`{"`+name+`":1}`), &partlyFilled{})
		require.Equal(t, refused, err != nil, name)
	}
}

func Test_OpenAPI_FormFieldsThatShareAName(t *testing.T) {
	t.Parallel()
	// JSON fills both fields, and the form the one that is less deep.
	type sharesFormName struct {
		OrderedPart
		Own string `json:"own" form:"form_name"`
	}
	typ := reflect.TypeFor[sharesFormName]()
	var names []string
	for _, field := range newSchemaRegistry(&Config{}, dialect{}).viewFieldsOf(typ, newBodyView(typ), tagForm) {
		names = append(names, field.Name)
	}
	require.Contains(t, names, "Own")
	require.NotContains(t, names, "Third")
}

func Test_dominantFields(t *testing.T) {
	t.Parallel()
	field := func(tag reflect.StructTag, depth int) viewCandidate {
		return viewCandidate{field: reflect.StructField{Name: "ID", Tag: tag}, depth: depth}
	}
	at := func(path ...int) viewCandidate {
		return viewCandidate{field: reflect.StructField{Name: "id"}, path: path, depth: len(path) - 1}
	}
	const tagged = `json:"ID"`
	for _, tc := range []struct {
		name       string
		candidates []viewCandidate
		decoder    int
		want       int
	}{
		{name: "the shallower one", candidates: []viewCandidate{field("", 0), field(tagged, 1)}, want: 0},
		{name: "a tagged one first", candidates: []viewCandidate{field(tagged, 1), field("", 1)}, want: 0},
		{name: "a tagged one last", candidates: []viewCandidate{field("", 1), field("", 1), field(tagged, 1)}, want: 2},
		{name: "none of two", candidates: []viewCandidate{field("", 1), field("", 1), field(tagged, 2)}, want: noField},
		{name: "none of two tagged ones", candidates: []viewCandidate{field(tagged, 1), field(tagged, 1), field("", 1)}, want: noField},
		{name: "the first of one struct in a form", decoder: 1, candidates: []viewCandidate{at(0, 0), at(0, 1), at(1, 0, 0)}, want: 0},
		{name: "none of two structs in a form", decoder: 1, candidates: []viewCandidate{at(0, 0), at(1, 1)}, want: noField},
		{name: "none of a struct embedded twice in a form", decoder: 1, candidates: []viewCandidate{at(0, 0), at(0, 0), at(0, 1)}, want: noField},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			decoder := &bodyDecoders[tc.decoder]
			require.Equal(t, map[string]int{decoder.name(&tc.candidates[0].field).name: tc.want}, dominantFields(tc.candidates, decoder))
		})
	}
}

func Test_validateRequires(t *testing.T) {
	t.Parallel()
	for rules, want := range map[string]bool{"required": true, "omitempty, required=true": true, "min=1": false, "min=1,dive,required": false, "": false} {
		require.Equal(t, want, validateRequires(&reflect.StructField{Tag: reflect.StructTag(`validate:"` + rules + `"`)}), rules)
	}
}
