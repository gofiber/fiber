//nolint:wrapcheck,tagliatelle // We must not wrap errors in tests
package fiber

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf8"

	"github.com/fxamacker/cbor/v2"
	"github.com/gofiber/fiber/v3/binder"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/schema"
	"github.com/shamaton/msgpack/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

const helloWorld = "hello world"

// bindTestSource is a place a Bind method reads its input from. Scenarios that only differ in where the input is put
// and in which method binds it are written once and run for each source.
type bindTestSource struct {
	method func(b *Bind, out any) error // (*Bind).Header, (*Bind).Cookie, ...
	name   string                       // subtest name
	source string                       // BindSource constant, which is also the struct tag the source reads
}

var (
	bindTestQuery      = bindTestSource{name: "Query", source: BindSourceQuery, method: (*Bind).Query}
	bindTestHeader     = bindTestSource{name: "Header", source: BindSourceHeader, method: (*Bind).Header}
	bindTestRespHeader = bindTestSource{name: "RespHeader", source: BindSourceRespHeader, method: (*Bind).RespHeader}
	bindTestCookie     = bindTestSource{name: "Cookie", source: BindSourceCookie, method: (*Bind).Cookie}
)

// bind binds out from the source of c.
func (s bindTestSource) bind(c Ctx, out any) error {
	return s.method(c.Bind(), out)
}

// add puts a value under key into the request (or the response) the source reads. The query is not filled this way:
// tests set the whole query string.
func (s bindTestSource) add(c Ctx, key, value string) {
	switch s.source {
	case BindSourceHeader:
		c.Request().Header.Add(key, value)
	case BindSourceRespHeader:
		c.Response().Header.Add(key, value)
	case BindSourceCookie:
		c.Request().Header.SetCookie(key, value)
	default:
		panic("bindTestSource.add does not fill " + s.name)
	}
}

// del removes what add put under key.
func (s bindTestSource) del(c Ctx, key string) {
	switch s.source {
	case BindSourceHeader:
		c.Request().Header.Del(key)
	case BindSourceRespHeader:
		c.Response().Header.Del(key)
	case BindSourceCookie:
		c.Request().Header.DelCookie(key)
	default:
		panic("bindTestSource.del does not empty " + s.name)
	}
}

// set adds each key/value pair of kv, given as alternating keys and values.
func (s bindTestSource) set(c Ctx, kv ...string) {
	for key, value := range apptest.Pairs(kv) {
		s.add(c, key, value)
	}
}

// bindTestRequireBindError requires err to be a *BindError of the given source and returns it for further checks. It is
// returned by value so that callers who do not check it are not reported for ignoring an error.
func bindTestRequireBindError(t *testing.T, err error, source string) BindError {
	t.Helper()

	require.Error(t, err)
	var be *BindError
	require.ErrorAs(t, err, &be)
	require.Equal(t, source, be.Source)
	return *be
}

// bindTestRequireMultiError requires err to be the MultiError of a failed field check, with exactly the message msg.
func bindTestRequireMultiError(t *testing.T, err error, msg string) {
	t.Helper()

	require.Error(t, err)
	require.Equal(t, msg, err.Error())
	require.ErrorAs(t, err, &MultiError{})
}

// bindTestMultipart encodes fields as a multipart/form-data body. It returns the body with the Content-Type that names
// its boundary, which is the given one or, when it is empty, a random one.
func bindTestMultipart(tb testing.TB, boundary string, fields ...[2]string) *RequestConfig {
	tb.Helper()

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	if boundary != "" {
		require.NoError(tb, w.SetBoundary(boundary))
	}
	for _, field := range fields {
		require.NoError(tb, w.WriteField(field[0], field[1]))
	}
	require.NoError(tb, w.Close())
	return &RequestConfig{ContentType: w.FormDataContentType(), Body: body.Bytes()}
}

// bindTestPostName posts body with the given Content-Type to a handler that binds the form field "name" with bind and
// requires it to be "john". check, if it is not nil, then inspects the request inside the handler.
func bindTestPostName(t *testing.T, bind func(c Ctx, out any) error, contentType string, body []byte, check func(c Ctx)) {
	t.Helper()

	app := New()
	app.Post("/", func(c Ctx) error {
		var out struct {
			Name string `form:"name"`
		}
		require.NoError(t, bind(c, &out))
		require.Equal(t, "john", out.Name)
		if check != nil {
			check(c)
		}
		return nil
	})

	req := httptest.NewRequest(MethodPost, "/", bytes.NewReader(body))
	req.Header.Set(HeaderContentType, contentType)
	apptest.Expect(t, app, req, StatusOK)
}

// bindBenchQuery returns a context of app whose request has an empty body and Content-Type and the given query.
func bindBenchQuery(b *testing.B, app *App, query string) CustomCtx {
	b.Helper()

	c := apptest.Ctx(b, app)
	c.Request().SetBody([]byte(``))
	c.Request().Header.SetContentType("")
	c.Request().URI().SetQueryString(query)
	return c
}

// bindBenchSource returns a context of a new app whose request has an empty body and Content-Type and whose src
// carries the id, Name and Hobby the source benchmarks bind.
func bindBenchSource(b *testing.B, src bindTestSource) CustomCtx {
	b.Helper()

	c := apptest.Ctx(b, New())
	c.Request().SetBody([]byte(``))
	c.Request().Header.SetContentType("")
	src.set(c, "id", "1", "Name", "John Doe", "Hobby", "golang,fiber")
	return c
}

// bindBenchBody returns a context of app whose request carries body as contentType.
func bindBenchBody(b *testing.B, app *App, contentType string, body []byte) CustomCtx {
	b.Helper()

	c := apptest.Ctx(b, app)
	(&RequestConfig{ContentType: contentType, Body: body}).ApplyTo(c)
	return c
}

// bindBenchDemo is what the body benchmarks bind: a name that every body format spells the same way.
type bindBenchDemo struct {
	Name string `json:"name" xml:"name" form:"name" msgpack:"name"`
}

// bindBenchFields is the struct the query, header and cookie benchmarks bind.
type bindBenchFields struct {
	Name  string
	Hobby []string
	ID    int
}

// bindTestAllRequest returns a request that fills every field the Bind().All tests and benchmarks bind.
func bindTestAllRequest() *RequestConfig {
	return &RequestConfig{
		ContentType: MIMEApplicationJSON,
		Body:        []byte(`{"name":"john", "email": "john@doe.com", "session_id": "abc1234", "id": 1}`),
		Headers:     map[string]string{"X-User-Role": "admin"},
		Cookies:     map[string]string{"session_id": "abc123"},
		Query:       "id=1&name=john",
	}
}

type typedNilBindError struct {
	message string
}

func (e *typedNilBindError) Error() string {
	return e.message
}

func Test_returnErr(t *testing.T) {
	t.Parallel()
	var nilFiberErr *Error
	var nilCustomErr *typedNilBindError

	// A nil pointer in an error interface is no error and must not make the call panic.
	for _, tc := range []struct {
		call func(b *Bind) error
		name string
	}{
		{name: "nil", call: func(b *Bind) error { return b.WithAutoHandling().returnErr(nil) }},
		{name: "typed nil fiber error", call: func(b *Bind) error { return b.WithAutoHandling().returnErr(nilFiberErr) }},
		{name: "typed nil custom error", call: func(b *Bind) error { return b.WithAutoHandling().returnErr(nilCustomErr) }},
		{name: "returnBindErr with typed nil fiber error", call: func(b *Bind) error {
			return b.WithoutAutoHandling().returnBindErr(nilFiberErr, BindSourceBody)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := apptest.Ctx(t, New())

			var err error
			require.NotPanics(t, func() { err = tc.call(c.Bind()) })
			require.NoError(t, err)
		})
	}
}

func Test_AcquireReleaseBind(t *testing.T) {
	t.Parallel()
	b := AcquireBind()
	b.shouldSkipErrHandling = false
	b.shouldSkipValidation = true
	b.ctx = &DefaultCtx{}
	ReleaseBind(b)

	b2 := AcquireBind()
	require.Nil(t, b2.ctx)
	require.True(t, b2.shouldSkipErrHandling)
	require.False(t, b2.shouldSkipValidation)
	ReleaseBind(b2)
}

func Test_BindError_Unwrap(t *testing.T) {
	t.Parallel()
	inner := errors.New("inner")
	be := &BindError{Source: BindSourceQuery, Err: inner}
	require.ErrorIs(t, be, inner)
	require.Equal(t, inner, errors.Unwrap(be))

	var extracted *BindError
	require.ErrorAs(t, be, &extracted)
	require.Equal(t, BindSourceQuery, extracted.Source)
}

// Test_BindError_OutlivesRequest pins that a bind error names the keys of its own request for as long as it is kept.
func Test_BindError_OutlivesRequest(t *testing.T) {
	t.Parallel()
	type dest struct {
		Limits map[string]int `form:"limits" query:"limits" cookie:"limits"`
		Count  int            `form:"count" query:"count" header:"X-Count" cookie:"count" respHeader:"X-Count"`
	}
	app := New(Config{Immutable: true})
	for name, tc := range map[string]struct {
		fill func(c Ctx, key string)
		bind func(c Ctx) error
		keys []string // keys whose value x fails
	}{
		"form": {
			keys: []string{"count", "limits.alice"},
			fill: func(c Ctx, key string) {
				c.Request().Header.SetContentType(MIMEApplicationForm)
				c.Request().SetBodyString(key + "=x")
			},
			bind: func(c Ctx) error { return c.Bind().Form(new(dest)) },
		},
		"query": {
			keys: []string{"count", "limits.alice"},
			fill: func(c Ctx, key string) { c.Request().URI().SetQueryString(key + "=x") },
			bind: func(c Ctx) error { return c.Bind().Query(new(dest)) },
		},
		"cookie": {
			keys: []string{"count", "limits.alice"},
			fill: func(c Ctx, key string) { c.Request().Header.Set(HeaderCookie, key+"=x") },
			bind: func(c Ctx) error { return c.Bind().Cookie(new(dest)) },
		},
		"header": {
			keys: []string{"X-Count"},
			fill: func(c Ctx, key string) { c.Request().Header.Set(key, "x") },
			bind: func(c Ctx) error { return c.Bind().Header(new(dest)) },
		},
		"response header": {
			keys: []string{"X-Count"},
			fill: func(c Ctx, key string) { c.Response().Header.Set(key, "x") },
			bind: func(c Ctx) error { return c.Bind().RespHeader(new(dest)) },
		},
	} {
		for _, key := range tc.keys {
			t.Run(name+" "+key, func(t *testing.T) {
				t.Parallel()
				c := apptest.Ctx(t, app)
				tc.fill(c, key)
				err := tc.bind(c)
				var bindErr *BindError
				require.ErrorAs(t, err, &bindErr)
				field, text := strings.Clone(bindErr.Field), strings.Clone(err.Error())
				require.Contains(t, text, key)

				c.Request().Reset()
				c.Response().Reset()
				tc.fill(c, strings.Repeat("z", len(key)))
				require.NoError(t, tc.bind(c))
				require.Equal(t, field, bindErr.Field)
				require.Equal(t, text, err.Error())
			})
		}
	}
}

// Test_Bind_LongErrorText pins that the message for a rejected body is short, however much of it the decoder quotes.
func Test_Bind_LongErrorText(t *testing.T) {
	t.Parallel()
	filler := strings.Repeat("\x7f", 1<<16)
	for name, tc := range map[string]struct {
		read        func(c Ctx) error
		contentType string
		body        string
	}{
		"xml": {
			contentType: MIMEApplicationXML, body: `<?xml version="` + filler + `"?><a/>`,
			read: func(c Ctx) error { return c.Bind().Body(new(struct{})) },
		},
		"xml with auto handling": {
			contentType: MIMEApplicationXML, body: `<?xml version="` + filler + `"?><a/>`,
			read: func(c Ctx) error { return c.Bind().WithAutoHandling().Body(new(struct{})) },
		},
		"form key": {
			contentType: MIMEApplicationForm, body: "limits." + strings.Repeat("k", 1<<16) + "=x",
			read: func(c Ctx) error {
				return c.Bind().Form(new(struct {
					Limits map[string]int `form:"limits"`
				}))
			},
		},
		"MultipartForm": {
			contentType: MIMEMultipartForm + "; boundary=b", body: "--b\r\n" + filler + "\r\n\r\n\r\n--b--\r\n",
			read: func(c Ctx) error {
				_, err := c.MultipartForm()
				return err
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := apptest.Ctx(t, New())
			(&RequestConfig{ContentType: tc.contentType, Body: []byte(tc.body)}).ApplyTo(c)
			err := tc.read(c)
			require.Error(t, err)
			require.Len(t, err.Error(), maxErrorText+len("..."))
		})
	}
}

// Test_Bind_LongErrorText_Cut pins that the cut keeps characters whole, and the error that errors.As finds.
func Test_Bind_LongErrorText_Cut(t *testing.T) {
	t.Parallel()
	for _, first := range []string{"", "a", "aa"} {
		text := (&BindError{Source: BindSourceBody, Err: errors.New(first + strings.Repeat("\u20ac", maxErrorText))}).Error()
		require.True(t, utf8.ValidString(text))
		require.LessOrEqual(t, len(text), maxErrorText+len("..."))
	}

	c := apptest.Ctx(t, New())
	body := "--b\r\n" + strings.Repeat("x", 2*maxErrorText) + "\r\n\r\n\r\n--b--\r\n"
	(&RequestConfig{ContentType: MIMEMultipartForm + "; boundary=b", Body: []byte(body)}).ApplyTo(c)
	_, err := c.MultipartForm()
	var malformed textproto.ProtocolError
	require.ErrorAs(t, err, &malformed)
}

func Test_BindError_ErrorFormat(t *testing.T) {
	t.Parallel()
	t.Run("with field", func(t *testing.T) {
		t.Parallel()
		be := &BindError{Source: BindSourceQuery, Field: "id", Err: errors.New("conversion failed")}
		require.Contains(t, be.Error(), `"id"`)
		require.Contains(t, be.Error(), "query")
		require.Contains(t, be.Error(), "conversion failed")
	})

	t.Run("without field", func(t *testing.T) {
		t.Parallel()
		be := &BindError{Source: BindSourceBody, Field: "", Err: errors.New("parse failed")}
		require.Equal(t, "bind from body: parse failed", be.Error())
	})

	// Several fields failed: the message names Field, so it has to give the error of that field.
	for _, tc := range []struct {
		name   string
		suffix string
		fields []string
	}{
		{name: "two fields", fields: []string{"name", "email"}, suffix: "(and 1 other error)"},
		{name: "three fields", fields: []string{"name", "email", "city"}, suffix: "(and 2 other errors)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			multiErr := make(MultiError, len(tc.fields))
			for _, field := range tc.fields {
				multiErr[field] = schema.EmptyFieldError{Key: field}
			}
			for _, field := range tc.fields {
				be := &BindError{Source: BindSourceQuery, Field: field, Err: multiErr}
				want := fmt.Sprintf("bind %q from query: %s is empty %s", field, field, tc.suffix)
				// Map iteration is random, so one call can be right by chance.
				for range 50 {
					require.Equal(t, want, be.Error())
				}
			}
		})
	}

	t.Run("long text", func(t *testing.T) {
		t.Parallel()
		long := errors.New(strings.Repeat("é", maxErrorText))
		be := &BindError{Source: BindSourceBody, Err: long}
		require.LessOrEqual(t, len(be.Error()), maxErrorText+len("..."))
		require.True(t, utf8.ValidString(be.Error()), "no character is cut in two")
		require.True(t, strings.HasSuffix(be.Error(), "é..."))
		require.Equal(t, long, be.Err)
	})

	t.Run("field not in the MultiError", func(t *testing.T) {
		t.Parallel()
		multiErr := MultiError{"a": errors.New("failed"), "b": errors.New("failed")}
		be := &BindError{Source: BindSourceQuery, Field: "c", Err: multiErr}
		require.Equal(t, `bind "c" from query: failed (and 1 other error)`, be.Error())
	})
}

func Test_BindError_FieldExtraction(t *testing.T) {
	t.Parallel()
	t.Run("QueryConversionError", func(t *testing.T) {
		t.Parallel()
		type Q struct {
			ID int `query:"id"`
		}
		c := apptest.Ctx(t, New())
		c.Request().URI().SetQueryString("id=notanint")
		err := c.Bind().Query(new(Q))
		be := bindTestRequireBindError(t, err, BindSourceQuery)
		require.Equal(t, "id", be.Field)
		require.ErrorAs(t, err, &MultiError{})
	})

	// A custom binder fails with err; the field the BindError names depends on the type of that error.
	type D struct{ Name string }
	for _, tc := range []struct {
		err   error
		name  string
		mime  string
		field string
	}{
		{name: "ConversionError", err: schema.ConversionError{Key: "count"}, mime: "application/x-conversion-error-test", field: "count"},
		{name: "UnknownKeyError", err: schema.UnknownKeyError{Key: "extra_field"}, mime: "application/x-unknown-key-test", field: "extra_field"},
		{name: "EmptyFieldError", err: schema.EmptyFieldError{Key: "required_field"}, mime: "application/x-empty-field-test", field: "required_field"},
		{name: "NoRecognizedErrorType", err: errors.New("generic parse failure"), mime: "application/x-generic-error"}, // no field
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := New()
			app.RegisterCustomBinder(&customBinderReturningError{err: tc.err, mimeType: tc.mime})
			c := apptest.Ctx(t, app)
			c.Request().SetBody([]byte("{}"))
			c.Request().Header.SetContentType(tc.mime)
			be := bindTestRequireBindError(t, c.Bind().Body(new(D)), BindSourceBody)
			require.Equal(t, tc.field, be.Field)
		})
	}

	t.Run("JSONUnmarshalTypeError", func(t *testing.T) {
		t.Parallel()
		type J struct {
			Count int `json:"count"`
		}
		c := apptest.Ctx(t, New())
		c.Request().SetBody([]byte(`{"count":"notanint"}`))
		c.Request().Header.SetContentType(MIMEApplicationJSON)
		err := c.Bind().Body(new(J))
		be := bindTestRequireBindError(t, err, BindSourceBody)
		require.Equal(t, "count", be.Field)
		var unmarshalErr *json.UnmarshalTypeError
		require.ErrorAs(t, err, &unmarshalErr)
	})

	t.Run("MultiError", func(t *testing.T) {
		t.Parallel()
		type Q struct {
			A string `query:"a,required"`
			B string `query:"b,required"`
		}
		c := apptest.Ctx(t, New())
		c.Request().URI().SetQueryString("")
		err := c.Bind().Query(new(Q))
		be := bindTestRequireBindError(t, err, BindSourceQuery)
		require.Contains(t, []string{"a", "b"}, be.Field)
		require.ErrorAs(t, err, &MultiError{})
	})
}

func Test_BindError_Sources(t *testing.T) {
	t.Parallel()
	t.Run("URI", func(t *testing.T) {
		t.Parallel()
		type U struct {
			ID int `uri:"id"`
		}
		app := New()
		app.Get("/user/:id", func(ctx Ctx) error {
			err := ctx.Bind().URI(new(U))
			bindTestRequireBindError(t, err, BindSourceURI)
			require.ErrorAs(t, err, &MultiError{})
			return nil
		})
		apptest.Do(t, app, "/user/notanint")
	})

	// A required value that is missing fails with a MultiError that names the source.
	for _, src := range []bindTestSource{bindTestQuery, bindTestHeader, bindTestCookie} {
		t.Run(src.name, func(t *testing.T) {
			t.Parallel()
			type Required struct {
				ID int `query:"id,required" header:"x-id,required" cookie:"id,required"`
			}
			c := apptest.Ctx(t, New())
			err := src.bind(c, new(Required))
			bindTestRequireBindError(t, err, src.source)
			require.ErrorAs(t, err, &MultiError{})
		})
	}

	t.Run("Body", func(t *testing.T) {
		t.Parallel()
		type J struct {
			X int `json:"x"`
		}
		c := apptest.Ctx(t, New())
		c.Request().SetBody([]byte(`{"x":"bad"}`))
		c.Request().Header.SetContentType(MIMEApplicationJSON)
		err := c.Bind().Body(new(J))
		bindTestRequireBindError(t, err, BindSourceBody)
		var unmarshalErr *json.UnmarshalTypeError
		require.ErrorAs(t, err, &unmarshalErr)
	})
}

func Test_BindError_All(t *testing.T) {
	t.Parallel()
	type Req struct {
		Name string `json:"name"`
		ID   int    `uri:"id" json:"id"`
	}

	t.Run("URIFailsFirst", func(t *testing.T) {
		t.Parallel()
		app := New()
		app.Get("/users/:id", func(ctx Ctx) error {
			err := ctx.Bind().All(new(Req))
			bindTestRequireBindError(t, err, BindSourceURI)
			require.ErrorAs(t, err, &MultiError{})
			return nil
		})
		req := httptest.NewRequest(http.MethodGet, "/users/notanint", bytes.NewReader([]byte(`{"name":"ok"}`)))
		req.Header.Set("Content-Type", MIMEApplicationJSON)
		apptest.Do(t, app, req)
	})
}

// bindTestHobbyQueries are queries with the number of hobbies a query bind with splitting on commas finds in them.
var bindTestHobbyQueries = []struct {
	query   string
	hobbies int
}{
	{query: "id=1&name=tom&hobby=basketball&hobby=football", hobbies: 2},
	{query: "id=1&name=tom&hobby=basketball,football", hobbies: 2},
	{query: "id=1&name=tom&hobby=soccer&hobby=basketball,football", hobbies: 3},
}

func Test_Bind_Query(t *testing.T) {
	t.Parallel()
	c := apptest.Ctx(t, New(Config{EnableSplittingOnParsers: true}))

	type Query struct {
		Name  string
		Hobby []string
		ID    int
	}
	c.Request().SetBody([]byte(``))
	c.Request().Header.SetContentType("")
	for _, tc := range bindTestHobbyQueries {
		c.Request().URI().SetQueryString(tc.query)
		q := new(Query)
		require.NoError(t, c.Bind().Query(q))
		require.Len(t, q.Hobby, tc.hobbies, tc.query)
	}

	empty := new(Query)
	c.Request().URI().SetQueryString("")
	require.NoError(t, c.Bind().Query(empty))
	require.Empty(t, empty.Hobby)

	type Query2 struct {
		Name            string
		Hobby           string
		Default         string `query:"default,default:hello"`
		FavouriteDrinks []string
		Empty           []string
		Alloc           []string
		Defaults        []string `query:"defaults,default:hello|world"`
		No              []int64
		ID              int
		Bool            bool
	}

	c.Request().URI().SetQueryString("id=1&name=tom&hobby=basketball,football&favouriteDrinks=milo,coke,pepsi&alloc=&no=1")
	q2 := new(Query2)
	q2.Bool = true
	q2.Name = helloWorld
	require.NoError(t, c.Bind().Query(q2))
	require.Equal(t, "basketball,football", q2.Hobby)
	require.True(t, q2.Bool)
	require.Equal(t, "tom", q2.Name) // check value get overwritten
	require.Equal(t, []string{"milo", "coke", "pepsi"}, q2.FavouriteDrinks)
	var nilSlice []string
	require.Equal(t, nilSlice, q2.Empty)
	require.Equal(t, []string{""}, q2.Alloc)
	require.Equal(t, []int64{1}, q2.No)
	require.Equal(t, "hello", q2.Default)
	require.Equal(t, []string{"hello", "world"}, q2.Defaults)

	type RequiredQuery struct {
		Name string `query:"name,required"`
	}
	rq := new(RequiredQuery)
	c.Request().URI().SetQueryString("")
	bindTestRequireMultiError(t, c.Bind().Query(rq), `bind "name" from query: name is empty`)

	type ArrayQuery struct {
		Data []string
	}
	aq := new(ArrayQuery)
	c.Request().URI().SetQueryString("data[]=john&data[]=doe")
	require.NoError(t, c.Bind().Query(aq))
	require.Len(t, aq.Data, 2)
}

func Test_Bind_Query_Map(t *testing.T) {
	t.Parallel()
	c := apptest.Ctx(t, New(Config{EnableSplittingOnParsers: true}))

	c.Request().SetBody([]byte(``))
	c.Request().Header.SetContentType("")
	for _, tc := range bindTestHobbyQueries {
		c.Request().URI().SetQueryString(tc.query)
		q := make(map[string][]string)
		require.NoError(t, c.Bind().Query(&q))
		require.Len(t, q["hobby"], tc.hobbies, tc.query)
	}

	c.Request().URI().SetQueryString("id=1&name=tom&hobby=soccer")
	qq := make(map[string]string)
	require.NoError(t, c.Bind().Query(&qq))
	require.Equal(t, "1", qq["id"])

	empty := make(map[string][]string)
	c.Request().URI().SetQueryString("")
	require.NoError(t, c.Bind().Query(&empty))
	require.Empty(t, empty["hobby"])

	em := make(map[string][]int)
	c.Request().URI().SetQueryString("")
	require.ErrorIs(t, c.Bind().Query(&em), binder.ErrMapNotConvertible)
}

func Test_Bind_Query_MapField(t *testing.T) {
	t.Parallel()
	type Filter struct {
		Attributes map[string]string   `query:"attributes"`
		Tags       map[string][]string `query:"tags"`
		Limits     map[string]int      `query:"limits"`
		Unused     map[string]string   `query:"unused"`
		Name       string              `query:"name"`
	}

	t.Run("brackets and dots", func(t *testing.T) {
		t.Parallel()
		c := apptest.Ctx(t, New())
		c.Request().URI().SetQueryString("name=shoes&attributes[color]=red&attributes.size=m" +
			"&tags[sale]=yes&tags[sale]=new&limits[max]=5&attributes[color]=blue")

		f := new(Filter)
		require.NoError(t, c.Bind().Query(f))
		require.Equal(t, "shoes", f.Name)
		// the last value wins for a single-value map
		require.Equal(t, map[string]string{"color": "blue", "size": "m"}, f.Attributes)
		require.Equal(t, map[string][]string{"sale": {"yes", "new"}}, f.Tags)
		require.Equal(t, map[string]int{"max": 5}, f.Limits)
		require.Nil(t, f.Unused)
	})

	t.Run("comma splitting", func(t *testing.T) {
		t.Parallel()
		c := apptest.Ctx(t, New(Config{EnableSplittingOnParsers: true}))
		c.Request().URI().SetQueryString("tags[sale]=yes,new&tags[a][b]=x,y&attributes[color]=red,blue")

		f := new(Filter)
		require.NoError(t, c.Bind().Query(f))
		require.Equal(t, map[string][]string{"sale": {"yes", "new"}, "a.b": {"x", "y"}}, f.Tags)
		// only slice values are split
		require.Equal(t, map[string]string{"color": "red,blue"}, f.Attributes)
	})

	t.Run("conversion error", func(t *testing.T) {
		t.Parallel()
		c := apptest.Ctx(t, New())
		c.Request().URI().SetQueryString("limits[max]=many")

		err := c.Bind().Query(new(Filter))
		require.Error(t, err)
		require.Contains(t, err.Error(), `"limits.max"`)
	})
}

func Test_Bind_Body_MapField(t *testing.T) {
	t.Parallel()
	type Filter struct {
		Attributes map[string]string   `form:"attributes"`
		Tags       map[string][]string `form:"tags"`
		Limits     map[string]int      `form:"limits"`
	}
	want := Filter{
		Attributes: map[string]string{"color": "red", "size": "m"},
		Tags:       map[string][]string{"sale": {"yes", "new"}},
		Limits:     map[string]int{"max": 5},
	}
	fields := [][2]string{
		{"attributes[color]", "red"},
		{"attributes.size", "m"},
		{"tags[sale]", "yes"},
		{"tags[sale]", "new"},
		{"limits[max]", "5"},
	}

	t.Run("urlencoded", func(t *testing.T) {
		t.Parallel()
		c := apptest.Ctx(t, New())
		pairs := make([]string, 0, len(fields))
		for _, field := range fields {
			pairs = append(pairs, field[0]+"="+field[1])
		}
		c.Request().Header.SetContentType(MIMEApplicationForm)
		c.Request().SetBodyString(strings.Join(pairs, "&"))

		f := new(Filter)
		require.NoError(t, c.Bind().Body(f))
		require.Equal(t, want, *f)

		f = new(Filter)
		require.NoError(t, c.Bind().Form(f))
		require.Equal(t, want, *f)
	})

	t.Run("multipart", func(t *testing.T) {
		t.Parallel()
		c := apptest.Ctx(t, New())
		form := bindTestMultipart(t, "", fields...)
		c.Request().Header.SetContentType(form.ContentType)
		c.Request().SetBody(form.Body)

		f := new(Filter)
		require.NoError(t, c.Bind().Body(f))
		require.Equal(t, want, *f)
	})
}

func Test_Bind_Query_Schema(t *testing.T) {
	t.Parallel()
	c := apptest.Ctx(t, New())
	c.Request().SetBody([]byte(``))
	c.Request().Header.SetContentType("")

	// bindQuery binds query into out and requires either success, or the failed check named by wantErr.
	bindQuery := func(out any, query, wantErr string) {
		t.Helper()
		c.Request().URI().SetQueryString(query)
		if wantErr == "" {
			require.NoError(t, c.Bind().Query(out))
			return
		}
		bindTestRequireMultiError(t, c.Bind().Query(out), wantErr)
	}

	type Query1 struct {
		Name   string `query:"name,required"`
		Nested struct {
			Age int `query:"age"`
		} `query:"nested,required"`
	}
	bindQuery(new(Query1), "name=tom&nested.age=10", "")
	bindQuery(new(Query1), "namex=tom&nested.age=10", `bind "name" from query: name is empty`)
	bindQuery(new(Query1), "name=tom&nested.agex=10", `bind "nested" from query: nested is empty`)
	bindQuery(new(Query1), "name=tom&test.age=10", `bind "nested" from query: nested is empty`)

	type Query2 struct {
		Name   string `query:"name"`
		Nested struct {
			Age int `query:"age,required"`
		} `query:"nested"`
	}
	bindQuery(new(Query2), "name=tom&nested.age=10", "")
	bindQuery(new(Query2), "nested.age=10", "")
	bindQuery(new(Query2), "nested.agex=10", `bind "nested.age" from query: nested.age is empty`)
	bindQuery(new(Query2), "nested.agex=10", `bind "nested.age" from query: nested.age is empty`)

	type Node struct {
		Next  *Node `query:"next,required"`
		Value int   `query:"val,required"`
	}
	n := new(Node)
	bindQuery(n, "val=1&next.val=3", "")
	require.Equal(t, 1, n.Value)
	require.Equal(t, 3, n.Next.Value)

	bindQuery(new(Node), "next.val=2", `bind "val" from query: val is empty`)

	bindQuery(&Node{Next: new(Node)}, "val=3&next.value=2", `bind "next" from query: next is empty`)

	type Person struct {
		Name string `query:"name"`
		Age  int    `query:"age"`
	}

	type CollectionQuery struct {
		Data []Person `query:"data"`
	}

	// The same two elements, spelled in both notations the decoder understands.
	for _, tc := range []struct {
		name  string
		query string
	}{
		{name: "square brackets", query: "data[0][name]=john&data[0][age]=10&data[1][name]=doe&data[1][age]=12"},
		{name: "dot notation", query: "data.0.name=john&data.0.age=10&data.1.name=doe&data.1.age=12"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := apptest.Ctx(t, New())
			c.Request().URI().SetQueryString(tc.query)
			cq := new(CollectionQuery)
			require.NoError(t, c.Bind().Query(cq))
			require.Len(t, cq.Data, 2)
			require.Equal(t, "john", cq.Data[0].Name)
			require.Equal(t, 10, cq.Data[0].Age)
			require.Equal(t, "doe", cq.Data[1].Name)
			require.Equal(t, 12, cq.Data[1].Age)
		})
	}
}

// Test_Bind_Sources binds structs from the sources that are filled one name at a time: the request header, the
// response header and the cookies. The query has its own scenarios in Test_Bind_Query.
func Test_Bind_Sources(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		src bindTestSource
		// splitting is EnableSplittingOnParsers: a value with commas then binds as several elements.
		splitting bool
	}{
		{src: bindTestHeader},
		{src: bindTestRespHeader, splitting: true},
		{src: bindTestCookie, splitting: true},
	} {
		t.Run(tc.src.name, func(t *testing.T) {
			t.Parallel()
			src := tc.src
			c := apptest.Ctx(t, New(Config{EnableSplittingOnParsers: tc.splitting}))

			// The elements "golang,fiber", "golang,fiber,go" and "milo,coke,pepsi" bind to.
			wantHobbies, wantMoreHobbies, wantDrinks := 1, 1, []string{"milo,coke,pepsi"}
			if tc.splitting {
				wantHobbies, wantMoreHobbies, wantDrinks = 2, 3, []string{"milo", "coke", "pepsi"}
			}

			type Fields struct {
				Name  string
				Hobby []string
				ID    int
			}
			c.Request().SetBody([]byte(``))
			c.Request().Header.SetContentType("")

			src.set(c, "id", "1", "Name", "John Doe", "Hobby", "golang,fiber")
			q := new(Fields)
			require.NoError(t, src.bind(c, q))
			require.Len(t, q.Hobby, wantHobbies)

			src.del(c, "hobby")
			src.add(c, "Hobby", "golang,fiber,go")
			q = new(Fields)
			require.NoError(t, src.bind(c, q))
			require.Len(t, q.Hobby, wantMoreHobbies)

			// The query is empty, so there is no hobby to bind.
			empty := new(Fields)
			src.del(c, "hobby")
			require.NoError(t, c.Bind().Query(empty))
			require.Empty(t, empty.Hobby)

			type Fields2 struct {
				Name            string
				Hobby           string
				FavouriteDrinks []string
				Empty           []string
				Alloc           []string
				No              []int64
				ID              int
				Bool            bool
			}

			src.set(c, "id", "2", "Name", "Jane Doe")
			src.del(c, "hobby")
			src.set(c, "Hobby", "go,fiber", "favouriteDrinks", "milo,coke,pepsi", "alloc", "", "no", "1")

			h2 := new(Fields2)
			h2.Bool = true
			h2.Name = helloWorld
			require.NoError(t, src.bind(c, h2))
			require.Equal(t, "go,fiber", h2.Hobby)
			require.True(t, h2.Bool)
			require.Equal(t, "Jane Doe", h2.Name) // check value get overwritten
			require.Equal(t, wantDrinks, h2.FavouriteDrinks)
			var nilSlice []string
			require.Equal(t, nilSlice, h2.Empty)
			require.Equal(t, []string{""}, h2.Alloc)
			require.Equal(t, []int64{1}, h2.No)

			type Required struct {
				Name string `header:"name,required" respHeader:"name,required" cookie:"name,required"`
			}
			src.del(c, "Name")
			bindTestRequireMultiError(t, src.bind(c, new(Required)), `bind "name" from `+src.source+`: name is empty`)
		})
	}
}

// Test_Bind_Sources_Map binds maps from the same sources as Test_Bind_Sources.
func Test_Bind_Sources_Map(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		src bindTestSource
		// splitting is EnableSplittingOnParsers: a value with commas then binds as several elements.
		splitting bool
	}{
		{src: bindTestHeader},
		{src: bindTestRespHeader},
		{src: bindTestCookie, splitting: true},
	} {
		t.Run(tc.src.name, func(t *testing.T) {
			t.Parallel()
			src := tc.src
			c := apptest.Ctx(t, New(Config{EnableSplittingOnParsers: tc.splitting}))

			// The elements "golang,fiber" and "golang,fiber,go" bind to.
			wantHobbies, wantMoreHobbies := 1, 1
			if tc.splitting {
				wantHobbies, wantMoreHobbies = 2, 3
			}

			c.Request().SetBody([]byte(``))
			c.Request().Header.SetContentType("")

			src.set(c, "id", "1", "Name", "John Doe", "Hobby", "golang,fiber")
			q := make(map[string][]string)
			require.NoError(t, src.bind(c, &q))
			require.Len(t, q["Hobby"], wantHobbies)

			src.del(c, "hobby")
			src.add(c, "Hobby", "golang,fiber,go")
			q = make(map[string][]string)
			require.NoError(t, src.bind(c, &q))
			require.Len(t, q["Hobby"], wantMoreHobbies)

			// The query is empty, so there is no hobby to bind.
			empty := make(map[string][]string)
			src.del(c, "hobby")
			require.NoError(t, c.Bind().Query(&empty))
			require.Empty(t, empty["Hobby"])
		})
	}
}

// Test_Bind_Sources_Schema binds nested, required and recursive fields from the request header and the cookies.
func Test_Bind_Sources_Schema(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		src bindTestSource
		// nestedAge is the name of the required Fields2.Nested.Age as the source's tag spells it.
		nestedAge string
	}{
		{src: bindTestHeader, nestedAge: "Nested.age"},
		{src: bindTestCookie, nestedAge: "Nested.Age"},
	} {
		t.Run(tc.src.name, func(t *testing.T) {
			t.Parallel()
			src := tc.src
			c := apptest.Ctx(t, New())
			isEmpty := func(field string) string {
				return fmt.Sprintf("bind %q from %s: %s is empty", field, src.source, field)
			}

			type Fields1 struct {
				Name   string `header:"Name,required" cookie:"Name,required"`
				Nested struct {
					Age int `header:"Age" cookie:"Age"`
				} `header:"Nested,required" cookie:"Nested,required"`
			}
			c.Request().SetBody([]byte(``))
			c.Request().Header.SetContentType("")

			src.set(c, "Name", "tom", "Nested.Age", "10")
			q := new(Fields1)
			require.NoError(t, src.bind(c, q))

			src.del(c, "Name")
			q = new(Fields1)
			bindTestRequireMultiError(t, src.bind(c, q), isEmpty("Name"))

			src.add(c, "Name", "tom")
			src.del(c, "Nested.Age")
			src.add(c, "Nested.Agex", "10")
			q = new(Fields1)
			bindTestRequireMultiError(t, src.bind(c, q), isEmpty("Nested"))

			src.del(c, "Nested.Agex")
			q = new(Fields1)
			bindTestRequireMultiError(t, src.bind(c, q), isEmpty("Nested"))

			src.del(c, "Nested.Agex")
			src.del(c, "Name")

			type Fields2 struct {
				Name   string `header:"Name" cookie:"Name"`
				Nested struct {
					Age int `header:"age,required" cookie:"Age,required"`
				} `header:"Nested" cookie:"Nested"`
			}

			src.set(c, "Name", "tom", "Nested.Age", "10")

			h2 := new(Fields2)
			require.NoError(t, src.bind(c, h2))

			src.del(c, "Name")
			h2 = new(Fields2)
			require.NoError(t, src.bind(c, h2))

			src.del(c, "Name")
			src.del(c, "Nested.Age")
			src.add(c, "Nested.Agex", "10")
			h2 = new(Fields2)
			bindTestRequireMultiError(t, src.bind(c, h2), isEmpty(tc.nestedAge))

			type Node struct {
				Next  *Node `header:"Next,required" cookie:"Next,required"`
				Value int   `header:"Val,required" cookie:"Val,required"`
			}
			src.set(c, "Val", "1", "Next.Val", "3")
			n := new(Node)
			require.NoError(t, src.bind(c, n))
			require.Equal(t, 1, n.Value)
			require.Equal(t, 3, n.Next.Value)

			src.del(c, "Val")
			n = new(Node)
			bindTestRequireMultiError(t, src.bind(c, n), isEmpty("Val"))

			src.add(c, "Val", "3")
			src.del(c, "Next.Val")
			src.add(c, "Next.Value", "2")
			bindTestRequireMultiError(t, src.bind(c, &Node{Next: new(Node)}), isEmpty("Next"))
		})
	}
}

// Test_Bind_WithSetParserDecoder binds with a decoder that was told how to parse a custom type, for each source
// that has its own decoder.
//
// Neither this test nor its subtests are parallel: binder.SetParserDecoder replaces the decoders every bind in the
// process uses, so no other test may bind while one of them is installed.
// conventions:ignore parallel: binder.SetParserDecoder replaces the decoders every bind in the process uses
func Test_Bind_WithSetParserDecoder(t *testing.T) {
	type NonRFCTime time.Time

	setDecoder := func(aliasTag string) {
		binder.SetParserDecoder(binder.ParserConfig{
			IgnoreUnknownKeys: true,
			ParserType: []binder.ParserType{{
				CustomType: NonRFCTime{},
				Converter: func(value string) reflect.Value {
					if v, err := time.Parse("2006-01-02", value); err == nil {
						return reflect.ValueOf(v)
					}
					return reflect.Value{}
				},
			}},
			ZeroEmpty:   true,
			SetAliasTag: aliasTag,
		})
	}

	// Each binder reads the tag of its own source only: the header and the cookie binders match field names here.
	type NonRFCTimeInput struct {
		Date  NonRFCTime `query:"date" req:"date" cerez:"date"`
		Title string     `query:"title" req:"title" cerez:"title"`
		Body  string     `query:"body" req:"body" cerez:"body"`
	}

	for _, tc := range []struct {
		fill     func(c Ctx) // sets the date, the title and the body
		blank    func(c Ctx) // then gives the title an empty value
		src      bindTestSource
		aliasTag string
	}{
		{
			src: bindTestQuery, aliasTag: "query",
			fill:  func(c Ctx) { c.Request().URI().SetQueryString("date=2021-04-10&title=CustomDateTest&Body=October") },
			blank: func(c Ctx) { c.Request().URI().SetQueryString("date=2021-04-10&title&Body=October") },
		},
		{
			src: bindTestHeader, aliasTag: "req",
			fill:  func(c Ctx) { bindTestHeader.set(c, "Date", "2021-04-10", "Title", "CustomDateTest", "Body", "October") },
			blank: func(c Ctx) { bindTestHeader.add(c, "Title", "") },
		},
		{
			src: bindTestCookie, aliasTag: "cerez",
			fill:  func(c Ctx) { bindTestCookie.set(c, "Date", "2021-04-10", "Title", "CustomDateTest", "Body", "October") },
			blank: func(c Ctx) { bindTestCookie.add(c, "Title", "") },
		},
	} {
		t.Run(tc.src.name, func(t *testing.T) {
			setDecoder(tc.aliasTag)

			c := apptest.Ctx(t, New())

			c.Request().SetBody([]byte(``))
			c.Request().Header.SetContentType("")
			r := new(NonRFCTimeInput)

			tc.fill(c)
			require.NoError(t, tc.src.bind(c, r))
			require.Equal(t, "CustomDateTest", r.Title)
			date := fmt.Sprintf("%v", r.Date)
			require.Equal(t, "{0 63753609600 <nil>}", date)
			require.Equal(t, "October", r.Body)

			tc.blank(c)
			r = &NonRFCTimeInput{Title: "Existing title", Body: "Existing Body"}
			require.NoError(t, tc.src.bind(c, r))
			require.Empty(t, r.Title)
		})
	}

	t.Run("Body", func(t *testing.T) {
		setDecoder("form")

		c := apptest.Ctx(t, New())

		type Demo struct {
			Date  NonRFCTime `form:"date"`
			Title string     `form:"title"`
			Body  string     `form:"body"`
		}

		testDecodeParser := func(contentType, body string) {
			(&RequestConfig{ContentType: contentType, Body: []byte(body)}).ApplyTo(c)
			d := Demo{Title: "Existing title", Body: "Existing Body"}
			require.NoError(t, c.Bind().Body(&d))
			date := fmt.Sprintf("%v", d.Date)
			require.Equal(t, "{0 63743587200 <nil>}", date)
			require.Empty(t, d.Title)
			require.Equal(t, "New Body", d.Body)
		}

		testDecodeParser(MIMEApplicationForm, "date=2020-12-15&title=&body=New Body")
		testDecodeParser(MIMEMultipartForm+`; boundary="b"`, "--b\r\nContent-Disposition: form-data; name=\"date\"\r\n\r\n2020-12-15\r\n--b\r\nContent-Disposition: form-data; name=\"title\"\r\n\r\n\r\n--b\r\nContent-Disposition: form-data; name=\"body\"\r\n\r\nNew Body\r\n--b--")
	})
}

// conventions:ignore parallel: SetParserDecoder replaces the process-wide decoder configuration
func Test_Bind_Query_ConverterE(t *testing.T) {
	type level int
	binder.SetParserDecoder(binder.ParserConfig{
		IgnoreUnknownKeys: true,
		ZeroEmpty:         true,
		ParserType: []binder.ParserType{{
			CustomType: level(0),
			Converter:  func(string) reflect.Value { return reflect.ValueOf(level(99)) },
			ConverterE: func(value string) (reflect.Value, error) {
				n, err := strconv.Atoi(value)
				if err != nil {
					return reflect.Value{}, err
				}
				return reflect.ValueOf(level(n)), nil
			},
		}},
	})
	t.Cleanup(func() { binder.SetParserDecoder(binder.ParserConfig{IgnoreUnknownKeys: true, ZeroEmpty: true}) })

	c := apptest.Ctx(t, New())
	c.Request().URI().SetQueryString("level=x")
	var input struct {
		Level level `query:"level"`
	}
	var fields MultiError
	require.ErrorAs(t, c.Bind().Query(&input), &fields)
	fieldErr := fields["level"]
	require.ErrorIs(t, fieldErr, strconv.ErrSyntax)
	var numErr *strconv.NumError
	require.ErrorAs(t, fieldErr, &numErr)
	require.Equal(t, "x", numErr.Num)

	// A slice field splits a value it cannot convert whole on commas, and a part that fails keeps its error.
	var list struct {
		Levels []level `query:"levels"`
	}
	c.Request().URI().SetQueryString("levels=1,2")
	require.NoError(t, c.Bind().Query(&list))
	require.Equal(t, []level{1, 2}, list.Levels)
	c.Request().URI().SetQueryString("levels=1,x")
	fields = nil
	require.ErrorAs(t, c.Bind().Query(&list), &fields)
	require.ErrorIs(t, fields["levels"], strconv.ErrSyntax)
	require.ErrorAs(t, fields["levels"], &numErr)
	require.Equal(t, "x", numErr.Num)
}

func Benchmark_Bind_Query(b *testing.B) {
	var err error
	c := bindBenchQuery(b, New(), "id=1&name=tom&hobby=basketball&hobby=football")
	q := new(bindBenchFields)
	b.ReportAllocs()
	for b.Loop() {
		err = c.Bind().Query(q)
	}

	require.NoError(b, err)
	require.Equal(b, "tom", q.Name)
	require.Equal(b, 1, q.ID)
	require.Len(b, q.Hobby, 2)
}

func Benchmark_Bind_Query_Default(b *testing.B) {
	var err error
	c := bindBenchQuery(b, New(), "")
	type Query struct {
		Name  string   `query:"name,default:tom"`
		Hobby []string `query:"hobby,default:football|basketball"`
		ID    int      `query:"id,default:1"`
	}
	q := new(Query)
	b.ReportAllocs()
	for b.Loop() {
		*q = Query{}
		err = c.Bind().Query(q)
	}

	require.NoError(b, err)
	require.Equal(b, "tom", q.Name)
	require.Equal(b, 1, q.ID)
	require.Len(b, q.Hobby, 2)
}

func Benchmark_Bind_Query_Map(b *testing.B) {
	var err error
	c := bindBenchQuery(b, New(), "id=1&name=tom&hobby=basketball&hobby=football")
	q := make(map[string][]string)
	b.ReportAllocs()
	for b.Loop() {
		err = c.Bind().Query(&q)
	}
	require.NoError(b, err)
}

func Benchmark_Bind_Query_WithParseParam(b *testing.B) {
	var err error
	c := bindBenchQuery(b, New(), "data[0][name]=john&data[0][age]=10")
	type Person struct {
		Name string `query:"name"`
		Age  int    `query:"age"`
	}
	type CollectionQuery struct {
		Data []Person `query:"data"`
	}
	cq := new(CollectionQuery)

	b.ReportAllocs()
	for b.Loop() {
		err = c.Bind().Query(cq)
	}

	require.NoError(b, err)
}

func Benchmark_Bind_Query_Comma(b *testing.B) {
	var err error
	c := bindBenchQuery(b, New(Config{EnableSplittingOnParsers: true}), "id=1&name=tom&hobby=basketball,football")
	q := new(bindBenchFields)
	b.ReportAllocs()
	for b.Loop() {
		err = c.Bind().Query(q)
	}
	require.NoError(b, err)
}

func Benchmark_Bind_Header(b *testing.B) {
	var err error
	c := bindBenchSource(b, bindTestHeader)
	q := new(bindBenchFields)
	b.ReportAllocs()
	for b.Loop() {
		err = c.Bind().Header(q)
	}
	require.NoError(b, err)
}

func Benchmark_Bind_Header_Map(b *testing.B) {
	var err error
	c := bindBenchSource(b, bindTestHeader)
	q := make(map[string][]string)
	b.ReportAllocs()
	for b.Loop() {
		err = c.Bind().Header(&q)
	}
	require.NoError(b, err)
}

func Benchmark_Bind_RespHeader(b *testing.B) {
	var err error
	c := bindBenchSource(b, bindTestRespHeader)
	q := new(bindBenchFields)
	b.ReportAllocs()
	for b.Loop() {
		err = c.Bind().RespHeader(q)
	}
	require.NoError(b, err)
}

func Benchmark_Bind_RespHeader_Map(b *testing.B) {
	var err error
	c := bindBenchSource(b, bindTestRespHeader)
	q := make(map[string][]string)
	b.ReportAllocs()
	for b.Loop() {
		err = c.Bind().RespHeader(&q)
	}
	require.NoError(b, err)
}

func Test_Bind_Body(t *testing.T) {
	t.Parallel()
	app := New(Config{
		MsgPackEncoder: msgpack.Marshal,
		MsgPackDecoder: msgpack.Unmarshal,
		CBOREncoder:    cbor.Marshal,
		CBORDecoder:    cbor.Unmarshal,
	})
	reqBody := []byte(`{"name":"john"}`)

	type Demo struct {
		Name  string   `json:"name" xml:"name" form:"name" query:"name" msgpack:"name"`
		Names []string `json:"names" xml:"names" form:"names" query:"names" msgpack:"names"`
	}

	// The body is compressed and its Content-Encoding says how, so Body decompresses it before it decodes the JSON.
	for _, tc := range []struct {
		compress func(dst, src []byte) []byte
		name     string
		encoding string
	}{
		{name: "Gzip", encoding: "gzip", compress: fasthttp.AppendGzipBytes},
		{name: "Deflate", encoding: "deflate", compress: fasthttp.AppendDeflateBytes},
		{name: "Brotli", encoding: "br", compress: fasthttp.AppendBrotliBytes},
		{name: "Zstd", encoding: "zstd", compress: fasthttp.AppendZstdBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			compressedBody := tc.compress(nil, reqBody)
			require.NotEqual(t, reqBody, compressedBody)

			c := apptest.Ctx(t, app)
			c.Request().Header.SetContentType(MIMEApplicationJSON)
			c.Request().Header.Set(fasthttp.HeaderContentEncoding, tc.encoding)
			c.Request().SetBody(compressedBody)
			c.Request().Header.SetContentLength(len(compressedBody))
			d := new(Demo)
			require.NoError(t, c.Bind().Body(d))
			require.Equal(t, "john", d.Name)
		})
	}

	// bindBody binds the body of a request with the given Content-Type into out.
	bindBody := func(t *testing.T, contentType string, body []byte, out any) error {
		t.Helper()
		c := apptest.Ctx(t, app)
		(&RequestConfig{ContentType: contentType, Body: body}).ApplyTo(c)
		return c.Bind().Body(out)
	}

	testDecodeParser := func(t *testing.T, contentType string, body []byte) {
		t.Helper()
		d := new(Demo)
		require.NoError(t, bindBody(t, contentType, body, d))
		require.Equal(t, "john", d.Name)
	}

	t.Run("JSON", func(t *testing.T) {
		t.Parallel()
		testDecodeParser(t, MIMEApplicationJSON, []byte(`{"name":"john"}`))
	})
	t.Run("MsgPack", func(t *testing.T) {
		t.Parallel()
		testDecodeParser(t, MIMEApplicationMsgPack, []byte{0x81, 0xa4, 0x6e, 0x61, 0x6d, 0x65, 0xa4, 0x6a, 0x6f, 0x68, 0x6e})
		require.Error(t, bindBody(t, MIMEApplicationMsgPack, []byte{0xFF, 0xFF}, new(Demo)))
	})
	t.Run("CBOR", func(t *testing.T) {
		t.Parallel()
		enc, err := cbor.Marshal(&Demo{Name: "john"})
		require.NoError(t, err)
		testDecodeParser(t, MIMEApplicationCBOR, enc)

		t.Run("Invalid", func(t *testing.T) {
			t.Parallel()
			c := apptest.Ctx(t, app)
			c.Request().Header.SetContentType(MIMEApplicationCBOR)
			c.Request().SetBody([]byte{0xFF, 0xFF}) // not CBOR
			require.Error(t, c.Bind().Body(new(Demo)))
		})
	})

	t.Run("XML", func(t *testing.T) {
		t.Parallel()
		testDecodeParser(t, MIMEApplicationXML, []byte(`<Demo><name>john</name></Demo>`))
	})

	t.Run("Form", func(t *testing.T) {
		t.Parallel()
		testDecodeParser(t, MIMEApplicationForm, []byte("name=john"))
	})

	t.Run("MultipartForm", func(t *testing.T) {
		t.Parallel()
		testDecodeParser(t, MIMEMultipartForm+`;boundary="b"`, []byte("--b\r\nContent-Disposition: form-data; name=\"name\"\r\n\r\njohn\r\n--b--"))
	})

	t.Run("ErrorInvalidContentType", func(t *testing.T) {
		t.Parallel()
		require.Error(t, bindBody(t, "invalid-content-type", []byte(""), nil))
	})

	t.Run("ErrorUnknownContentTypeReturnsUnprocessableEntity", func(t *testing.T) {
		t.Parallel()
		err := bindBody(t, "application/unknown-type", []byte("some body"), new(Demo))
		require.Error(t, err)
		require.ErrorIs(t, err, ErrUnprocessableEntity)
	})

	t.Run("ErrorMalformedMultipart", func(t *testing.T) {
		t.Parallel()
		require.Error(t, bindBody(t, MIMEMultipartForm+`;boundary="b"`, []byte("--b"), nil))
	})

	type CollectionQuery struct {
		Data []Demo `query:"data"`
	}

	// Two elements of Data bound from a form, spelled in each notation the decoder understands.
	dotForm := bindTestMultipart(t, "", [2]string{"data.0.name", "john"}, [2]string{"data.1.name", "doe"})
	bracketForm := bindTestMultipart(t, "", [2]string{"data[0][name]", "john"}, [2]string{"data[1][name]", "doe"})
	for _, tc := range []struct {
		name        string
		contentType string
		body        []byte
	}{
		{name: "MultipartCollectionQueryDotNotation", contentType: dotForm.ContentType, body: dotForm.Body},
		{name: "MultipartCollectionQuerySquareBrackets", contentType: bracketForm.ContentType, body: bracketForm.Body},
		{name: "CollectionQuerySquareBrackets", contentType: MIMEApplicationForm, body: []byte("data[0][name]=john&data[1][name]=doe")},
		{name: "CollectionQueryDotNotation", contentType: MIMEApplicationForm, body: []byte("data.0.name=john&data.1.name=doe")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cq := new(CollectionQuery)
			require.NoError(t, bindBody(t, tc.contentType, tc.body, cq))
			require.Len(t, cq.Data, 2)
			require.Equal(t, "john", cq.Data[0].Name)
			require.Equal(t, "doe", cq.Data[1].Name)
		})
	}
}

func Benchmark_Bind_Body_JSON(b *testing.B) {
	body, err := json.Marshal(&bindBenchDemo{Name: "john"})
	require.NoError(b, err)
	c := bindBenchBody(b, New(), MIMEApplicationJSON, body)
	d := new(bindBenchDemo)

	b.ReportAllocs()

	for b.Loop() {
		err = c.Bind().Body(d)
	}
	require.NoError(b, err)
	require.Equal(b, "john", d.Name)
}

func Benchmark_Bind_Body_MsgPack(b *testing.B) {
	var err error
	body := []byte{0x81, 0xa4, 0x6e, 0x61, 0x6d, 0x65, 0xa4, 0x6a, 0x6f, 0x68, 0x6e} // {"name":"john"}
	c := bindBenchBody(b, New(Config{
		MsgPackEncoder: msgpack.Marshal,
		MsgPackDecoder: msgpack.Unmarshal,
		CBOREncoder:    cbor.Marshal,
		CBORDecoder:    cbor.Unmarshal,
	}), MIMEApplicationMsgPack, body)
	d := new(bindBenchDemo)

	b.ReportAllocs()

	for b.Loop() {
		err = c.Bind().Body(d)
	}
	require.NoError(b, err)
	require.Equal(b, "john", d.Name)
}

func Benchmark_Bind_Body_XML(b *testing.B) {
	var err error
	c := bindBenchBody(b, New(), MIMEApplicationXML, []byte("<Demo><name>john</name></Demo>"))
	d := new(bindBenchDemo)

	b.ReportAllocs()

	for b.Loop() {
		err = c.Bind().Body(d)
	}
	require.NoError(b, err)
	require.Equal(b, "john", d.Name)
}

func Benchmark_Bind_Body_CBOR(b *testing.B) {
	body, err := cbor.Marshal(&bindBenchDemo{Name: "john"})
	require.NoError(b, err)
	c := bindBenchBody(b, New(Config{CBOREncoder: cbor.Marshal, CBORDecoder: cbor.Unmarshal}), MIMEApplicationCBOR, body)
	d := new(bindBenchDemo)

	b.ReportAllocs()

	for b.Loop() {
		err = c.Bind().Body(d)
	}
	require.NoError(b, err)
	require.Equal(b, "john", d.Name)
}

func Benchmark_Bind_Body_Form(b *testing.B) {
	var err error
	c := bindBenchBody(b, New(), MIMEApplicationForm, []byte("name=john"))
	d := new(bindBenchDemo)

	b.ReportAllocs()

	for b.Loop() {
		err = c.Bind().Body(d)
	}
	require.NoError(b, err)
	require.Equal(b, "john", d.Name)
}

func Benchmark_Bind_Body_MultipartForm(b *testing.B) {
	var err error
	form := bindTestMultipart(b, "", [2]string{"name", "john"})
	c := bindBenchBody(b, New(), form.ContentType, form.Body)
	d := new(bindBenchDemo)

	b.ReportAllocs()

	for b.Loop() {
		err = c.Bind().Body(d)
	}

	require.NoError(b, err)
	require.Equal(b, "john", d.Name)
}

func Benchmark_Bind_Body_MultipartForm_Nested(b *testing.B) {
	var err error
	type Person struct {
		Name string `form:"name"`
		Age  int    `form:"age"`
	}
	type Demo struct {
		Name    string   `form:"name"`
		Persons []Person `form:"persons"`
	}
	form := bindTestMultipart(b, "",
		[2]string{"name", "john"}, [2]string{"persons.0.name", "john"}, [2]string{"persons[0][age]", "10"},
		[2]string{"persons[1][name]", "doe"}, [2]string{"persons.1.age", "20"})
	c := bindBenchBody(b, New(), form.ContentType, form.Body)
	d := new(Demo)

	b.ReportAllocs()

	for b.Loop() {
		err = c.Bind().Body(d)
	}

	require.NoError(b, err)
	require.Equal(b, "john", d.Name)
	require.Equal(b, "john", d.Persons[0].Name)
	require.Equal(b, 10, d.Persons[0].Age)
	require.Equal(b, "doe", d.Persons[1].Name)
	require.Equal(b, 20, d.Persons[1].Age)
}

func Benchmark_Bind_Body_Form_Map(b *testing.B) {
	var err error
	c := bindBenchBody(b, New(), MIMEApplicationForm, []byte("name=john"))
	d := make(map[string]string)

	b.ReportAllocs()

	for b.Loop() {
		err = c.Bind().Body(&d)
	}
	require.NoError(b, err)
	require.Equal(b, "john", d["name"])
}

func Test_Bind_URI(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/test1/userId/role/:roleId", func(c Ctx) error {
		type Demo struct {
			UserID uint `uri:"userId"`
			RoleID uint `uri:"roleId"`
		}
		d := new(Demo)
		if err := c.Bind().URI(d); err != nil {
			t.Fatal(err)
		}
		require.Equal(t, uint(111), d.UserID)
		require.Equal(t, uint(222), d.RoleID)
		return nil
	})
	apptest.Do(t, app, "/test1/111/role/222")
	apptest.Do(t, app, "/test2/111/role/222")
}

func Test_Bind_URI_Map(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/test1/userId/role/:roleId", func(c Ctx) error {
		d := make(map[string]string)

		if err := c.Bind().URI(&d); err != nil {
			t.Fatal(err)
		}
		require.Equal(t, uint(111), d["userId"])
		require.Equal(t, uint(222), d["roleId"])
		return nil
	})
	apptest.Do(t, app, "/test1/111/role/222")
	apptest.Do(t, app, "/test2/111/role/222")
}

func Test_Bind_URI_WildcardAliases(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/files/*", func(c Ctx) error {
		var out struct {
			Path string `uri:"*"`
		}
		require.NoError(t, c.Bind().URI(&out))
		require.Equal(t, "docs/readme.md", out.Path)
		return nil
	})
	app.Get("/plus/+", func(c Ctx) error {
		var out struct {
			Path string `uri:"+"`
		}
		require.NoError(t, c.Bind().All(&out))
		require.Equal(t, "a/b", out.Path)
		return nil
	})
	app.Get("/required/*", func(c Ctx) error {
		var out struct {
			Path *string `uri:"*,required" query:"path"`
			Rest *string `uri:"rest" query:"rest"`
		}
		require.NoError(t, c.Bind().All(&out))
		return c.JSON([]*string{out.Path, out.Rest})
	})
	apptest.ExpectBody(t, app, "/required?path=a&rest=b", StatusOK, `["","b"]`)
	apptest.Expect(t, app, "/files/docs/readme.md", StatusOK)
	apptest.Expect(t, app, "/plus/a/b", StatusOK)
}

func Benchmark_Bind_URI(b *testing.B) {
	var err error

	c := apptest.CtxAs[*DefaultCtx](b, New())

	c.route = &Route{Params: []string{"param1", "param2", "param3", "param4"}}
	c.values = [maxParams]string{"john", "doe", "is", "awesome"}

	var res struct {
		Param1 string `uri:"param1"`
		Param2 string `uri:"param2"`
		Param3 string `uri:"param3"`
		Param4 string `uri:"param4"`
	}

	b.ReportAllocs()

	for b.Loop() {
		err = c.Bind().URI(&res)
	}

	require.NoError(b, err)
	require.Equal(b, "john", res.Param1)
	require.Equal(b, "doe", res.Param2)
	require.Equal(b, "is", res.Param3)
	require.Equal(b, "awesome", res.Param4)
}

// Benchmark_Bind_All_OptionalURIParam binds a flat struct without tag options on /items/:id?, with the parameter
// omitted and sent.
func Benchmark_Bind_All_OptionalURIParam(b *testing.B) {
	type flat struct {
		Name   string `query:"name"`
		Owner  string `query:"owner"`
		Status string `query:"status"`
		Sort   string `query:"sort"`
		ID     int    `uri:"id" query:"id"`
		Page   int    `query:"page"`
		Limit  int    `query:"limit"`
		Offset int    `query:"offset"`
		Active bool   `query:"active"`
	}

	for _, bm := range []struct{ name, target string }{{name: "omitted", target: "/items"}, {name: "sent", target: "/items/7"}} {
		b.Run(bm.name, func(b *testing.B) {
			var err error
			app := New()
			app.Get("/items/:id?", func(c Ctx) error {
				var in flat
				err = c.Bind().All(&in)
				return err
			})
			handler := app.Handler()
			fctx := &fasthttp.RequestCtx{}
			fctx.Request.Header.SetMethod(MethodGet)
			fctx.Request.SetRequestURI(bm.target)
			b.ReportAllocs()

			for b.Loop() {
				handler(fctx)
			}
			require.NoError(b, err)
		})
	}
}

func Benchmark_Bind_URI_Map(b *testing.B) {
	var err error

	c := apptest.CtxAs[*DefaultCtx](b, New())

	c.route = &Route{Params: []string{"param1", "param2", "param3", "param4"}}
	c.values = [maxParams]string{"john", "doe", "is", "awesome"}

	res := make(map[string]string)

	b.ReportAllocs()

	for b.Loop() {
		err = c.Bind().URI(&res)
	}

	require.NoError(b, err)
	require.Equal(b, "john", res["param1"])
	require.Equal(b, "doe", res["param2"])
	require.Equal(b, "is", res["param3"])
	require.Equal(b, "awesome", res["param4"])
}

func Benchmark_Bind_Cookie(b *testing.B) {
	var err error
	c := bindBenchSource(b, bindTestCookie)
	q := new(bindBenchFields)
	b.ReportAllocs()

	for b.Loop() {
		err = c.Bind().Cookie(q)
	}
	require.NoError(b, err)
}

func Benchmark_Bind_Cookie_Map(b *testing.B) {
	var err error
	c := bindBenchSource(b, bindTestCookie)
	q := make(map[string][]string)
	b.ReportAllocs()

	for b.Loop() {
		err = c.Bind().Cookie(&q)
	}
	require.NoError(b, err)
}

type customBinder struct{}

func (*customBinder) Name() string {
	return "custom"
}

func (*customBinder) MIMETypes() []string {
	return []string{"test", "test2"}
}

func (*customBinder) Parse(c Ctx, out any) error {
	return json.Unmarshal(c.Body(), out)
}

// customBinderReturningError returns a fixed error for testing extractFieldFromError branches.
type customBinderReturningError struct {
	err      error
	mimeType string
}

func (*customBinderReturningError) Name() string {
	return "error-binder"
}

func (b *customBinderReturningError) MIMETypes() []string {
	if b.mimeType != "" {
		return []string{b.mimeType}
	}
	return []string{"application/x-unknown-key-test", "application/x-empty-field-test"}
}

func (b *customBinderReturningError) Parse(_ Ctx, _ any) error {
	return b.err
}

func Test_Bind_CustomBinder(t *testing.T) {
	t.Parallel()
	app := New()
	c := apptest.Ctx(t, app)

	customBinder := &customBinder{}
	app.RegisterCustomBinder(customBinder)

	type Demo struct {
		Name string `json:"name"`
	}
	(&RequestConfig{ContentType: "test", Body: []byte(`{"name":"john"}`)}).ApplyTo(c)
	d := new(Demo)

	require.NoError(t, c.Bind().Body(d))
	require.NoError(t, c.Bind().Custom("custom", d))
	require.Equal(t, ErrCustomBinderNotFound, c.Bind().Custom("not_custom", d))
	require.Equal(t, "john", d.Name)
}

func Test_Bind_CustomBinder_Source(t *testing.T) {
	t.Parallel()
	app := New()
	c := apptest.Ctx(t, app)

	app.RegisterCustomBinder(&customBinder{})

	type Demo struct {
		Name string `json:"name"`
	}
	c.Request().SetBody([]byte(`{invalid json`))
	c.Request().Header.SetContentLength(14)

	err := c.Bind().Custom("custom", new(Demo))
	require.Error(t, err)
	var be *BindError
	require.ErrorAs(t, err, &be)
	require.Equal(t, "custom", be.Source)
}

func Test_Bind_CustomBinder_Validation(t *testing.T) {
	t.Parallel()
	app := New(Config{StructValidator: &structValidator{}})
	app.RegisterCustomBinder(&customBinder{})

	bindBody := func(c Ctx, out any) error { return c.Bind().Body(out) }
	bindCustom := func(c Ctx, out any) error { return c.Bind().Custom("custom", out) }
	const invalidName = "you should have entered right name"

	for _, tc := range []struct {
		bind        func(c Ctx, out any) error
		name        string
		contentType string // selects the custom binder when Body binds
		body        string
		wantErr     string // empty when the struct validates
	}{
		{name: "Body_custom_binder_validation_pass", bind: bindBody, contentType: "test", body: `{"name":"john"}`},
		{name: "Body_custom_binder_validation_fail", bind: bindBody, contentType: "test", body: `{"name":"invalid"}`, wantErr: invalidName},
		{name: "Custom_binder_validation_pass", bind: bindCustom, body: `{"name":"john"}`},
		{name: "Custom_binder_validation_fail", bind: bindCustom, body: `{"name":"invalid"}`, wantErr: invalidName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := apptest.Ctx(t, app)
			(&RequestConfig{ContentType: tc.contentType, Body: []byte(tc.body)}).ApplyTo(c)

			out := new(simpleQuery)
			err := tc.bind(c, out)
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "john", out.Name)
		})
	}
}

func Test_Bind_WithAutoHandling(t *testing.T) {
	t.Parallel()
	c := apptest.Ctx(t, New())

	type RequiredQuery struct {
		Name string `query:"name,required"`
	}
	rq := new(RequiredQuery)
	c.Request().URI().SetQueryString("")
	err := c.Bind().WithAutoHandling().Query(rq)
	require.Equal(t, StatusBadRequest, c.Response().StatusCode())
	require.Equal(t, "Bad request: name is empty", err.Error())
}

// structValidator accepts a simpleQuery only when its Name is john.
type structValidator struct{}

func (*structValidator) Validate(out any) error {
	out = reflect.ValueOf(out).Elem().Interface()
	sq, ok := out.(simpleQuery)
	if !ok {
		return errors.New("failed to type-assert to simpleQuery")
	}

	if sq.Name != "john" {
		return errors.New("you should have entered right name")
	}

	return nil
}

type simpleQuery struct {
	Name string `query:"name" json:"name"`
}

type countingStructValidator struct {
	calls int
}

func (v *countingStructValidator) Validate(_ any) error {
	v.calls++

	return nil
}

func Test_Bind_Form_Map_SkipsStructValidator(t *testing.T) {
	t.Parallel()
	form := &RequestConfig{ContentType: MIMEApplicationForm, Body: []byte("name=john")}

	t.Run("without validator", func(t *testing.T) {
		t.Parallel()
		c := apptest.Ctx(t, New())

		form.ApplyTo(c)
		req := make(map[string]string)
		require.NoError(t, c.Bind().Form(&req))
		require.Equal(t, "john", req["name"])
	})

	t.Run("with struct validator configured", func(t *testing.T) {
		t.Parallel()
		validator := &countingStructValidator{}
		c := apptest.Ctx(t, New(Config{StructValidator: validator}))

		form.ApplyTo(c)
		req := make(map[string]string)
		require.NoError(t, c.Bind().Form(&req))
		require.Equal(t, "john", req["name"])
		require.Equal(t, 0, validator.calls)
	})
}

func Test_Bind_SkipValidation(t *testing.T) {
	t.Parallel()
	app := New(Config{StructValidator: &structValidator{}})

	t.Run("validation enabled", func(t *testing.T) {
		t.Parallel()
		c := apptest.Ctx(t, app)

		rq := new(simpleQuery)
		c.Request().URI().SetQueryString("name=efe")
		require.Equal(t, "you should have entered right name", c.Bind().SkipValidation(false).Query(rq).Error())
	})

	t.Run("validation skipped", func(t *testing.T) {
		t.Parallel()
		c := apptest.Ctx(t, app)

		rq := new(simpleQuery)
		c.Request().URI().SetQueryString("name=efe")
		require.NoError(t, c.Bind().SkipValidation(true).Query(rq))
		require.Equal(t, "efe", rq.Name)
	})
}

func Test_Bind_SkipValidation_Usage(t *testing.T) {
	t.Parallel()
	app := New(Config{StructValidator: &structValidator{}})
	// The validator rejects every name but john.
	efe := &RequestConfig{ContentType: MIMEApplicationJSON, Body: []byte(`{"name":"efe"}`)}

	t.Run("skip validation for json", func(t *testing.T) {
		t.Parallel()
		c := apptest.Ctx(t, app)
		efe.ApplyTo(c)

		req := new(simpleQuery)
		require.NoError(t, c.Bind().SkipValidation(true).JSON(req))
		require.Equal(t, "efe", req.Name)
	})

	t.Run("re-enable validation explicitly", func(t *testing.T) {
		t.Parallel()
		c := apptest.Ctx(t, app)
		efe.ApplyTo(c)

		req := new(simpleQuery)
		require.EqualError(t, c.Bind().SkipValidation(false).JSON(req), "you should have entered right name")
	})

	t.Run("toggle on same bind instance", func(t *testing.T) {
		t.Parallel()
		c := apptest.Ctx(t, app)
		efe.ApplyTo(c)

		req := new(simpleQuery)
		require.NoError(t, c.Bind().SkipValidation(true).JSON(req))

		efe.ApplyTo(c)
		req = new(simpleQuery)
		require.EqualError(t, c.Bind().SkipValidation(false).JSON(req), "you should have entered right name")
	})
}

func Test_Bind_ValidateStruct_NilTarget(t *testing.T) {
	t.Parallel()
	validator := &countingStructValidator{}
	c := apptest.Ctx(t, New(Config{StructValidator: validator}))

	require.NoError(t, c.Bind().validateStruct(nil))
	require.Equal(t, 0, validator.calls)
}

func Test_Bind_StructValidator(t *testing.T) {
	t.Parallel()
	c := apptest.Ctx(t, New(Config{StructValidator: &structValidator{}}))

	rq := new(simpleQuery)
	c.Request().URI().SetQueryString("name=efe")
	require.Equal(t, "you should have entered right name", c.Bind().Query(rq).Error())

	rq = new(simpleQuery)
	c.Request().URI().SetQueryString("name=john")
	require.NoError(t, c.Bind().Query(rq))
}

func Test_Bind_RepeatParserWithSameStruct(t *testing.T) {
	t.Parallel()
	c := apptest.Ctx(t, New(Config{CBOREncoder: cbor.Marshal, CBORDecoder: cbor.Unmarshal}))

	type Request struct {
		QueryParam  string `query:"query_param"`
		HeaderParam string `header:"header_param"`
		BodyParam   string `json:"body_param" xml:"body_param" form:"body_param"`
	}

	r := new(Request)

	c.Request().URI().SetQueryString("query_param=query_param")
	require.NoError(t, c.Bind().Query(r))
	require.Equal(t, "query_param", r.QueryParam)

	c.Request().Header.Add("header_param", "header_param")
	require.NoError(t, c.Bind().Header(r))
	require.Equal(t, "header_param", r.HeaderParam)

	var gzipJSON bytes.Buffer
	w := gzip.NewWriter(&gzipJSON)
	_, err := w.Write([]byte(`{"body_param":"body_param"}`))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	c.Request().Header.Set(HeaderContentEncoding, "gzip")
	(&RequestConfig{ContentType: MIMEApplicationJSON, Body: gzipJSON.Bytes()}).ApplyTo(c)
	require.NoError(t, c.Bind().Body(r))
	require.Equal(t, "body_param", r.BodyParam)
	c.Request().Header.Del(HeaderContentEncoding)

	testDecodeParser := func(contentType, body string) {
		(&RequestConfig{ContentType: contentType, Body: []byte(body)}).ApplyTo(c)
		require.NoError(t, c.Bind().Body(r))
		require.Equal(t, "body_param", r.BodyParam)
	}

	cb, err := cbor.Marshal(&Request{BodyParam: "body_param"})
	require.NoError(t, err, "Failed to marshal CBOR data")

	testDecodeParser(MIMEApplicationJSON, `{"body_param":"body_param"}`)
	testDecodeParser(MIMEApplicationXML, `<Demo><body_param>body_param</body_param></Demo>`)
	testDecodeParser(MIMEApplicationCBOR, string(cb))
	testDecodeParser(MIMEApplicationForm, "body_param=body_param")
	testDecodeParser(MIMEMultipartForm+`;boundary="b"`, "--b\r\nContent-Disposition: form-data; name=\"body_param\"\r\n\r\nbody_param\r\n--b--")
}

// RequestConfig describes the parts of a request a bind test sets on the request of a context. A body comes with its
// Content-Length, and the parts that are left out are not touched.
type RequestConfig struct {
	Headers     map[string]string
	Cookies     map[string]string
	ContentType string
	Query       string
	Body        []byte
}

func (rc *RequestConfig) ApplyTo(ctx Ctx) {
	if rc.Body != nil {
		ctx.Request().SetBody(rc.Body)
		ctx.Request().Header.SetContentLength(len(rc.Body))
	}
	if rc.ContentType != "" {
		ctx.Request().Header.SetContentType(rc.ContentType)
	}
	for k, v := range rc.Headers {
		ctx.Request().Header.Set(k, v)
	}
	for k, v := range rc.Cookies {
		ctx.Request().Header.SetCookie(k, v)
	}
	if rc.Query != "" {
		ctx.Request().URI().SetQueryString(rc.Query)
	}
}

// Test_Bind_Cookie_ExactName pins that Bind().Cookie and Bind().All bind the cookie c.Cookies returns for a tag.
func Test_Bind_Cookie_ExactName(t *testing.T) {
	t.Parallel()
	type session struct {
		Token string `cookie:"access_token"`
	}
	app := New()
	app.Get("/", func(c Ctx) error {
		var cookie, all session
		if err := c.Bind().Cookie(&cookie); err != nil {
			return err
		}
		if err := c.Bind().All(&all); err != nil {
			return err
		}
		return c.SendString(c.Cookies("access_token") + "," + cookie.Token + "," + all.Token)
	})
	for _, header := range []string{
		"access_token=mallory; Access_Token=alice",
		"Access_Token=alice; access_token=mallory",
		"access_token=mallory; access_token=alice",
	} {
		t.Run(header, func(t *testing.T) {
			t.Parallel()
			req := apptest.Req(MethodGet, "/", apptest.WithHeader(HeaderCookie, header))
			apptest.ExpectBody(t, app, req, StatusOK, "mallory,mallory,mallory")
		})
	}
}

func Test_Bind_All(t *testing.T) {
	t.Parallel()
	type User struct {
		Avatar    *multipart.FileHeader `form:"avatar"`
		Name      string                `query:"name" json:"name" form:"name"`
		Email     string                `json:"email" form:"email"`
		Role      string                `header:"X-User-Role"`
		SessionID string                `json:"session_id" cookie:"session_id"`
		ID        int                   `uri:"id" query:"id" json:"id" form:"id"`
	}
	newBind := func(app *App) *Bind { return &Bind{ctx: app.AcquireCtx(&fasthttp.RequestCtx{})} }

	tests := []struct {
		out      any
		expected *User
		config   *RequestConfig
		name     string
		wantErr  bool
	}{
		{name: "Invalid output type", out: 123, wantErr: true},
		{
			name:     "Successful binding",
			out:      new(User),
			config:   bindTestAllRequest(),
			expected: &User{ID: 1, Name: "john", Email: "john@doe.com", Role: "admin", SessionID: "abc1234"},
		},
		{
			name:     "Missing fields (partial JSON only)",
			out:      new(User),
			config:   &RequestConfig{ContentType: MIMEApplicationJSON, Body: []byte(`{"name":"partial"}`)},
			expected: &User{Name: "partial"},
		},
		{
			name: "Override query with JSON",
			out:  new(User),
			config: &RequestConfig{
				ContentType: MIMEApplicationJSON,
				Body:        []byte(`{"name":"fromjson", "id": 99}`),
				Query:       "id=1&name=queryname",
			},
			expected: &User{Name: "fromjson", ID: 99},
		},
		{
			name: "Form binding",
			out:  new(User),
			config: &RequestConfig{
				ContentType: MIMEApplicationForm,
				Body:        []byte("id=2&name=formname&email=form@doe.com"),
			},
			expected: &User{ID: 2, Name: "formname", Email: "form@doe.com"},
		},
		{
			name:     "Skip body when content-type missing",
			out:      new(User),
			config:   &RequestConfig{Body: []byte(`{"name":"bodyname"}`), Query: "name=queryname"},
			expected: &User{Name: "queryname"},
		},
		{
			name:     "Skip empty body despite content-type",
			out:      new(User),
			config:   &RequestConfig{ContentType: MIMEApplicationJSON, Body: []byte{}, Query: "name=queryname"},
			expected: &User{Name: "queryname"},
		},
	}

	app := New()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			bind := newBind(app)

			if tt.config != nil {
				tt.config.ApplyTo(bind.ctx)
			}

			err := bind.All(tt.out)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			if tt.expected != nil {
				actual, ok := tt.out.(*User)
				require.True(t, ok)

				require.Equal(t, tt.expected.ID, actual.ID)
				require.Equal(t, tt.expected.Name, actual.Name)
				require.Equal(t, tt.expected.Email, actual.Email)
				require.Equal(t, tt.expected.Role, actual.Role)
				require.Equal(t, tt.expected.SessionID, actual.SessionID)
			}
		})
	}
}

func Test_Bind_All_Uri_Precedence(t *testing.T) {
	t.Parallel()
	type User struct {
		Name  string `json:"name"`
		Email string `json:"email"`
		ID    int    `uri:"id" json:"id" query:"id" form:"id"`
	}

	app := New()

	app.Post("/test1/:id", func(c Ctx) error {
		d := new(User)
		if err := c.Bind().All(d); err != nil {
			t.Fatal(err)
		}

		require.Equal(t, 111, d.ID)
		require.Equal(t, "john", d.Name)
		require.Equal(t, "john@doe.com", d.Email)
		return nil
	})

	body := strings.NewReader(`{"id": 999, "name": "john", "email": "john@doe.com"}`)
	req := httptest.NewRequest(MethodPost, "/test1/111?id=888", body)
	req.Header.Set("Content-Type", "application/json")
	apptest.Expect(t, app, req, 200)
}

func Test_Bind_All_Query_Precedence(t *testing.T) {
	t.Parallel()
	type Data struct {
		ID int `query:"id" header:"id" cookie:"id"`
	}

	c := apptest.Ctx(t, New())
	c.Request().URI().SetQueryString("id=5")
	c.Request().Header.Set("id", "3")
	c.Request().Header.SetCookie("id", "2")

	d := new(Data)
	require.NoError(t, (&Bind{ctx: c}).All(d))
	require.Equal(t, 5, d.ID)
}

// Test_Bind_All_OmittedURIParam pins that All does not count an omitted optional route parameter as set.
func Test_Bind_All_OmittedURIParam(t *testing.T) {
	t.Parallel()
	type Filter struct {
		ID    *int    `uri:"id" query:"id" json:"id"`
		Owner *string `uri:"owner" query:"owner" json:"owner"`
		IDs   []int   `uri:"ids" query:"ids" json:"ids"`
	}

	tests := []struct {
		name, method, target, body, expected string
	}{
		{name: "query", method: MethodGet, target: "/items?id=5&owner=ann", expected: `{"id":5,"owner":"ann","ids":null}`},
		{name: "body", method: MethodPost, target: "/items", body: `{"id":5}`, expected: `{"id":5,"owner":null,"ids":null}`},
		{name: "slice", method: MethodGet, target: "/list?ids=5", expected: `{"id":null,"owner":null,"ids":[5]}`},
		{name: "no value", method: MethodGet, target: "/items", expected: `{"id":null,"owner":null,"ids":null}`},
		{name: "param sent", method: MethodGet, target: "/items/7?id=5", expected: `{"id":7,"owner":null,"ids":null}`},
	}

	app := New()
	handler := func(c Ctx) error {
		out := new(Filter)
		if err := c.Bind().All(out); err != nil {
			return err
		}
		return c.JSON(out)
	}
	app.All("/items/:id?", handler)
	app.All("/list/:ids?", handler)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(tt.method, tt.target, strings.NewReader(tt.body))
			if tt.body != "" {
				req.Header.Set(HeaderContentType, MIMEApplicationJSON)
			}
			apptest.ExpectBody(t, app, req, StatusOK, tt.expected)
		})
	}
}

// Test_Bind_All_OmittedURIParam_TagOptions pins an omitted optional route parameter in All with the required and
// default options of a uri tag, and with a binding_source tag.
func Test_Bind_All_OmittedURIParam_TagOptions(t *testing.T) {
	t.Parallel()
	app := New()
	app.Get("/required/:id?", func(c Ctx) error {
		out := new(struct {
			ID int `uri:"id,required" query:"id"`
		})
		require.ErrorContains(t, c.Bind().WithoutAutoHandling().All(out), "id is empty")
		return nil
	})
	app.Get("/default/:id?", func(c Ctx) error {
		type Base struct {
			ID int `uri:"ID,default:7" query:"id"`
		}
		out := new(struct{ Base })
		require.NoError(t, c.Bind().All(out))
		require.Equal(t, 5, out.ID, "a default on a route parameter stays unused")
		return nil
	})

	app.Get("/custom/:id?", func(c Ctx) error {
		out := new(struct {
			ID *int `binding_source:"uri,query" uri:"id" query:"id"`
		})
		require.NoError(t, c.Bind().All(out))
		require.NotNil(t, out.ID)
		require.Equal(t, 5, *out.ID)
		return nil
	})

	apptest.Expect(t, app, "/required?id=5", StatusOK)
	apptest.Expect(t, app, "/custom?id=5", StatusOK)
	apptest.Expect(t, app, "/default?id=5", StatusOK)
}

// uriText is a struct that decodes itself from one text value, also from an empty one.
type uriText struct{ Text string }

func (u *uriText) UnmarshalText(text []byte) error {
	u.Text = string(text)
	return nil
}

// uriLevel decodes itself too, but is of a plain kind, for which the decoder counts an empty value as missing.
type uriLevel int

func (l *uriLevel) UnmarshalText(text []byte) error {
	*l = uriLevel(len(text))
	return nil
}

// Test_Bind_All_OmittedURIParam_Required pins that All accepts an omitted optional route parameter for a required
// field exactly where URI does: where the decoder takes the empty value URI supplies as provided.
func Test_Bind_All_OmittedURIParam_Required(t *testing.T) {
	t.Parallel()
	type pointer struct {
		ID *int `uri:"id,required" query:"id"`
	}
	type slice struct {
		ID []string `uri:"id,required" query:"id"`
	}
	type text struct {
		ID uriText `uri:"id,required" query:"id"`
	}
	type embedded struct{ pointer }
	type scalar struct {
		ID int `uri:"id,required" query:"id"`
	}
	type scalarText struct {
		ID uriLevel `uri:"id,required" query:"id"`
	}
	zero := new(int)

	tests := []struct {
		out       func() any
		expected  any // what All binds for /items
		withQuery any // what All binds for /items?id=5
		name      string
	}{
		{name: "pointer", out: func() any { return new(pointer) }, expected: &pointer{ID: zero}, withQuery: &pointer{ID: zero}},
		{name: "slice", out: func() any { return new(slice) }, expected: &slice{ID: []string{""}}, withQuery: &slice{ID: []string{""}}},
		{name: "text struct", out: func() any { return new(text) }, expected: &text{}, withQuery: &text{ID: uriText{Text: "5"}}},
		{name: "embedded", out: func() any { return new(embedded) }, expected: &embedded{pointer{ID: zero}}, withQuery: &embedded{pointer{ID: zero}}},
		{name: "scalar", out: func() any { return new(scalar) }},
		{name: "scalar text", out: func() any { return new(scalarText) }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			app := New()
			app.Get("/items/:id?", func(c Ctx) error {
				all, uri := tt.out(), tt.out()
				allErr, uriErr := c.Bind().All(all), c.Bind().URI(uri)
				if tt.expected == nil {
					require.ErrorContains(t, uriErr, "id is empty")
					require.EqualError(t, allErr, uriErr.Error())
					return nil
				}
				require.NoError(t, uriErr)
				require.NoError(t, allErr)
				if c.Query("id") == "" {
					require.Equal(t, tt.expected, all)
					require.Equal(t, uri, all)
				} else {
					require.Equal(t, tt.withQuery, all)
				}
				return nil
			})
			apptest.Expect(t, app, "/items", StatusOK)
			apptest.Expect(t, app, "/items?id=5", StatusOK)
		})
	}
}

// Test_Bind_All_OmittedURIParam_ShadowedGoName pins that the uri names decide which field a route parameter belongs
// to: a promoted field keeps its default unused although a field of the outer struct has its Go name.
func Test_Bind_All_OmittedURIParam_ShadowedGoName(t *testing.T) {
	t.Parallel()
	type Base struct {
		ID int `uri:"id,default:7" query:"id"`
	}
	type standard struct {
		Base
		ID int `uri:"other" query:"other"`
	}
	type custom struct {
		Base
		ID int `binding_source:"query,uri" uri:"other" query:"other"`
	}
	// The decoder ignores a chan field, so its name does not shadow the promoted one.
	type ignored struct {
		Skip chan int `uri:"id" query:"-"`
		Base
	}
	type twins struct {
		Low  *int `uri:"id"`
		High int  `uri:"ID,default:7" query:"id"`
	}

	type skipped struct {
		Own  *int `uri:"id" query:"own"`
		Base `uri:"-"`
	}

	app := New()
	app.Get("/skipped/:id?", func(c Ctx) error {
		out := new(skipped)
		require.NoError(t, c.Bind().All(out))
		return c.JSON(out.Own)
	})
	app.Get("/standard/:id?", func(c Ctx) error {
		out := new(standard)
		require.NoError(t, c.Bind().All(out))
		return c.JSON([]int{out.Base.ID, out.ID})
	})
	app.Get("/custom/:id?", func(c Ctx) error {
		out := new(custom)
		require.NoError(t, c.Bind().All(out))
		return c.JSON([]int{out.Base.ID, out.ID})
	})
	app.Get("/ignored/:id?", func(c Ctx) error {
		out := new(ignored)
		require.NoError(t, c.Bind().All(out))
		return c.JSON(out.ID)
	})
	app.Get("/twins/:ID?", func(c Ctx) error {
		out := new(twins)
		require.NoError(t, c.Bind().All(out))
		return c.JSON(out.High)
	})

	for _, tt := range []struct{ target, expected string }{
		{target: "/standard", expected: "[0,0]"},
		{target: "/standard?id=5&other=6", expected: "[5,6]"},
		{target: "/standard/3?id=5", expected: "[3,0]"},
		{target: "/custom", expected: "[0,0]"},
		{target: "/custom?id=5&other=6", expected: "[5,6]"},
		{target: "/custom/3?id=5", expected: "[5,0]"},
		{target: "/custom/3", expected: "[3,0]"},
		{target: "/ignored?id=5", expected: "5"},
		{target: "/twins?id=5", expected: "5"},
		{target: "/skipped", expected: "null"},
		{target: "/skipped?own=5", expected: "5"},
	} {
		t.Run(tt.target, func(t *testing.T) {
			t.Parallel()
			apptest.ExpectBody(t, app, tt.target, StatusOK, tt.expected)
		})
	}
}

// Test_Bind_All_OmittedURIParam_KeptOnly pins that All leaves out only the omitted parameters no field needs, for a
// struct that embeds a pointer to itself as well, and leaves the parameters of the route as they are.
func Test_Bind_All_OmittedURIParam_KeptOnly(t *testing.T) {
	t.Parallel()
	type Node struct {
		*Node
		A *int `uri:"a" query:"a"`
		B *int `uri:"b,required" query:"b"`
		C *int `uri:"c" query:"c"`
	}

	app := New()
	app.Get("/items/:a?/:b?/:c?", func(c Ctx) error {
		out := new(Node)
		require.NoError(t, c.Bind().All(out))
		require.Equal(t, []string{"a", "b", "c"}, c.Route().Params)
		return c.JSON([]*int{out.A, out.B, out.C})
	})

	apptest.ExpectBody(t, app, "/items?a=1&b=2&c=3", StatusOK, "[1,0,3]")
	apptest.ExpectBody(t, app, "/items/7?a=1&b=2&c=3", StatusOK, "[7,0,3]")
	apptest.ExpectBody(t, app, "/items/7/8/9?a=1", StatusOK, "[7,8,9]")
}

func Test_Bind_All_EmbeddedAndNestedStructs(t *testing.T) {
	t.Parallel()
	t.Run("embedded struct across sources", func(t *testing.T) {
		t.Parallel()
		type Auth struct {
			Token string `header:"X-Token"`
			ID    int    `uri:"id"`
		}
		type Req struct {
			Name string `json:"name"`
			Auth
			Page int `query:"page"`
		}

		app := New()
		app.Post("/users/:id", func(c Ctx) error {
			req := new(Req)
			require.NoError(t, c.Bind().All(req))
			require.Equal(t, 42, req.ID)
			require.Equal(t, "secret", req.Token)
			require.Equal(t, "alice", req.Name)
			require.Equal(t, 3, req.Page)
			return nil
		})

		req := httptest.NewRequest(MethodPost, "/users/42?page=3", strings.NewReader(`{"name":"alice"}`))
		req.Header.Set(HeaderContentType, MIMEApplicationJSON)
		req.Header.Set("X-Token", "secret")
		apptest.Expect(t, app, req, StatusOK)
	})

	t.Run("embedded struct precedence", func(t *testing.T) {
		t.Parallel()
		type Base struct {
			Name string `json:"name" query:"name"`
			ID   int    `uri:"id" json:"id" query:"id"`
		}
		type Req struct {
			Base
		}

		app := New()
		app.Post("/users/:id", func(c Ctx) error {
			req := new(Req)
			require.NoError(t, c.Bind().All(req))
			require.Equal(t, 111, req.ID)
			require.Equal(t, "from_json", req.Name)
			return nil
		})

		req := httptest.NewRequest(MethodPost, "/users/111?id=888&name=from_query", strings.NewReader(`{"id":999,"name":"from_json"}`))
		req.Header.Set(HeaderContentType, MIMEApplicationJSON)
		apptest.Expect(t, app, req, StatusOK)
	})

	t.Run("embedded pointer struct across sources", func(t *testing.T) {
		t.Parallel()
		type Common struct {
			Token string `header:"X-Token"`
			Name  string `json:"name"`
			Page  int    `query:"page"`
			ID    int    `uri:"id"`
		}
		type Req struct {
			*Common
		}

		app := New()
		app.Post("/users/:id", func(c Ctx) error {
			req := new(Req)
			require.NoError(t, c.Bind().All(req))
			require.NotNil(t, req.Common)
			require.Equal(t, 42, req.ID)
			require.Equal(t, "bob", req.Name)
			require.Equal(t, 2, req.Page)
			require.Equal(t, "tok", req.Token)
			return nil
		})
		app.Post("/users", func(c Ctx) error {
			req := new(Req)
			require.NoError(t, c.Bind().All(req))
			require.NotNil(t, req.Common)
			require.Zero(t, req.ID)
			require.Equal(t, "bob", req.Name)
			require.Equal(t, 2, req.Page)
			return nil
		})

		req1 := httptest.NewRequest(MethodPost, "/users/42?page=2", strings.NewReader(`{"name":"bob"}`))
		req1.Header.Set(HeaderContentType, MIMEApplicationJSON)
		req1.Header.Set("X-Token", "tok")
		apptest.Expect(t, app, req1, StatusOK)

		req2 := httptest.NewRequest(MethodPost, "/users?page=2", strings.NewReader(`{"name":"bob"}`))
		req2.Header.Set(HeaderContentType, MIMEApplicationJSON)
		apptest.Expect(t, app, req2, StatusOK)
	})

	t.Run("unexported embedded struct across sources", func(t *testing.T) {
		t.Parallel()
		type hidden struct {
			Token string `header:"X-Token"`
			ID    int    `uri:"id"`
		}
		type Req struct {
			Name string `json:"name"`
			hidden
		}

		app := New()
		app.Post("/users/:id", func(c Ctx) error {
			req := new(Req)
			require.NoError(t, c.Bind().All(req))
			require.Equal(t, 7, req.ID)
			require.Equal(t, "tok", req.Token)
			require.Equal(t, "carol", req.Name)
			return nil
		})

		req := httptest.NewRequest(MethodPost, "/users/7", strings.NewReader(`{"name":"carol"}`))
		req.Header.Set(HeaderContentType, MIMEApplicationJSON)
		req.Header.Set("X-Token", "tok")
		apptest.Expect(t, app, req, StatusOK)
	})

	t.Run("named nested struct is kept whole", func(t *testing.T) {
		t.Parallel()
		type Meta struct {
			Source string `json:"source"`
			Trace  string `query:"trace"`
		}
		type Note struct {
			String string
			Valid  bool
		}
		type Req struct {
			PtrMeta *Meta `json:"ptr_meta" query:"ptr_meta"`
			Meta    Meta  `json:"meta" query:"meta"`
			Note    Note  `json:"note" query:"note"`
		}

		c := apptest.Ctx(t, New())
		(&RequestConfig{
			ContentType: MIMEApplicationJSON,
			Body:        []byte(`{"meta":{"source":"web"},"ptr_meta":{"source":"app"},"note":{"String":"","Valid":true}}`),
			Query:       "meta.trace=t1&ptr_meta.trace=t2&note.String=x",
		}).ApplyTo(c)

		req := new(Req)
		require.NoError(t, c.Bind().All(req))
		require.Equal(t, Meta{Source: "web"}, req.Meta)
		require.Equal(t, &Meta{Source: "app"}, req.PtrMeta)
		require.Equal(t, Note{Valid: true}, req.Note)
	})

	t.Run("embedded struct named by a tag is kept whole", func(t *testing.T) {
		t.Parallel()
		type Meta struct {
			Source string `json:"source"`
			Trace  string `query:"trace"`
		}
		type Note struct {
			String string
			Valid  bool
		}
		type Req struct {
			Meta `json:"meta" query:"meta"`
			Note `json:"note" query:"note"`
		}

		c := apptest.Ctx(t, New())
		(&RequestConfig{
			ContentType: MIMEApplicationJSON,
			Body:        []byte(`{"meta":{"source":"web"},"note":{"String":"","Valid":true}}`),
			Query:       "meta.trace=t1&note.String=x",
		}).ApplyTo(c)

		req := new(Req)
		require.NoError(t, c.Bind().All(req))
		require.Equal(t, Meta{Source: "web"}, req.Meta)
		require.Equal(t, Note{Valid: true}, req.Note)
	})

	t.Run("embedded struct set before the call", func(t *testing.T) {
		t.Parallel()
		type Base struct {
			Token string `header:"X-Token"`
			Name  string `json:"name"`
		}
		type Common struct {
			Lang string `json:"lang"`
			Page int    `query:"page"`
		}
		type Req struct {
			*Common
			Base
		}

		c := apptest.Ctx(t, New())
		(&RequestConfig{
			ContentType: MIMEApplicationJSON,
			Body:        []byte(`{"name":"body","lang":"de"}`),
			Query:       "page=2",
			Headers:     map[string]string{"X-Token": "tok"},
		}).ApplyTo(c)

		common := &Common{Page: 1}
		req := &Req{Common: common, Base: Base{Name: "preset"}}
		require.NoError(t, c.Bind().All(req))
		require.Equal(t, Base{Token: "tok", Name: "preset"}, req.Base)
		require.Same(t, common, req.Common)
		require.Equal(t, Common{Lang: "de", Page: 1}, *common)
	})

	t.Run("embedded pointer to the first field of out", func(t *testing.T) {
		t.Parallel()
		type Fields struct{ X, Y string }
		//nolint:govet // fieldalignment: Storage must come first to share the address of Req
		type Req struct { // betteralign:ignore - see above
			Storage Fields `json:"-" query:"-"`
			*Fields
		}

		for _, nested := range []bool{false, true} {
			c := apptest.Ctx(t, New())
			(&RequestConfig{ContentType: MIMEApplicationJSON, Body: []byte(`{"Y":"fill"}`)}).ApplyTo(c)

			// The first field of a struct has the address of the struct, without being a pointer back to it.
			req := &Req{Storage: Fields{X: "preset"}}
			req.Fields = &req.Storage
			require.Equal(t, reflect.ValueOf(req).Pointer(), reflect.ValueOf(req.Fields).Pointer(), "same address")
			require.NoError(t, c.Bind().MergeNested(nested).All(req))
			require.Equal(t, Fields{X: "preset", Y: "fill"}, req.Storage, "MergeNested(%t)", nested)
		}
	})
}

func Test_isPromoted(t *testing.T) {
	t.Parallel()
	type Embedded struct{ Name string }
	embed := func(tag string) reflect.Type {
		return reflect.StructOf([]reflect.StructField{
			{Name: "Embedded", Type: reflect.TypeFor[Embedded](), Tag: reflect.StructTag(tag), Anonymous: true},
		})
	}

	for tag, want := range map[string]bool{
		``:                    true,
		`json:",omitempty"`:   true,
		`json:"-"`:            true,
		`validate:"required"`: true,
		`json:"-,"`:           false,
		`uri:"e"`:             false,
		`json:"e"`:            false,
		`xml:"e"`:             false,
		`cbor:"e"`:            false,
		`msgpack:"e"`:         false,
		`form:"e"`:            false,
		`query:"e"`:           false,
		`header:"e"`:          false,
		`cookie:"e"`:          false,
	} {
		require.Equal(t, want, isPromoted(embed(tag), 0), tag)
	}

	named := reflect.StructOf([]reflect.StructField{{Name: "Meta", Type: reflect.TypeFor[Embedded]()}})
	require.False(t, isPromoted(named, 0))
}

// mergeClock is a value that every source decodes from one text, such as "09:30:00".
type mergeClock struct{ Hour, Minute, Second int }

func (c *mergeClock) UnmarshalText(text []byte) error {
	_, err := fmt.Sscanf(string(text), "%d:%d:%d", &c.Hour, &c.Minute, &c.Second)
	return err
}

// mergeOrder decodes from JSON into a cycle: its customer points back to it.
type mergeOrder struct {
	Customer *mergeCustomer `json:"customer" query:"customer"`
	ID       string         `json:"id" query:"id"`
}

type mergeCustomer struct {
	Order *mergeOrder `json:"-" query:"-"`
	Name  string      `json:"name" query:"name"`
	Note  string      `json:"note" query:"note"`
}

func (o *mergeOrder) UnmarshalJSON(data []byte) error {
	type plain mergeOrder
	if err := json.Unmarshal(data, (*plain)(o)); err != nil {
		return err
	}
	if o.Customer != nil {
		o.Customer.Order = o
	}
	return nil
}

func Test_Bind_All_MergeNested(t *testing.T) {
	t.Parallel()
	type Address struct {
		City string `json:"city" query:"city"`
		Zip  string `json:"zip" query:"zip"`
	}
	jsonAndQuery := func(t *testing.T, body, query string) Ctx {
		t.Helper()
		c := apptest.Ctx(t, New())
		(&RequestConfig{ContentType: MIMEApplicationJSON, Body: []byte(body), Query: query}).ApplyTo(c)
		return c
	}

	t.Run("named nested struct across sources", func(t *testing.T) {
		t.Parallel()
		type User struct {
			Name    string  `json:"name"`
			Address Address `json:"address" query:"address"`
		}
		c := jsonAndQuery(t, `{"name":"Alice","address":{"city":"New York"}}`, "address.zip=10001")

		kept := new(User)
		require.NoError(t, c.Bind().All(kept))
		require.Equal(t, User{Name: "Alice", Address: Address{City: "New York"}}, *kept, "off by default")

		merged := new(User)
		require.NoError(t, c.Bind().MergeNested(true).All(merged))
		require.Equal(t, User{Name: "Alice", Address: Address{City: "New York", Zip: "10001"}}, *merged)

		off := new(User)
		require.NoError(t, c.Bind().MergeNested(false).All(off))
		require.Equal(t, *kept, *off, "turned off again")
	})

	t.Run("earlier source wins each nested field", func(t *testing.T) {
		t.Parallel()
		type User struct {
			Address Address `json:"address" query:"address"`
		}
		c := jsonAndQuery(t, `{"address":{"city":"New York"}}`, "address.city=Boston&address.zip=02101")

		user := new(User)
		require.NoError(t, c.Bind().MergeNested(true).All(user))
		require.Equal(t, Address{City: "New York", Zip: "02101"}, user.Address)
	})

	t.Run("pointers, nested levels and tag-named embedded structs", func(t *testing.T) {
		t.Parallel()
		type Geo struct {
			Lat string `json:"lat" query:"lat"`
			Lon string `json:"lon" query:"lon"`
		}
		type Place struct {
			Geo  *Geo   `json:"geo" query:"geo"`
			Name string `json:"name" query:"name"`
		}
		type Req struct {
			Home    *Place `json:"home" query:"home"`
			Address `json:"address" query:"address"`
			Work    Place `json:"work" query:"work"`
		}
		c := jsonAndQuery(t,
			`{"home":{"geo":{"lat":"1"}},"address":{"city":"Rome"},"work":{"name":"office","geo":{"lon":"4"}}}`,
			"home.geo.lon=2&home.name=flat&address.zip=00100&work.geo.lat=3&work.name=ignored")

		req := new(Req)
		require.NoError(t, c.Bind().MergeNested(true).All(req))
		require.Equal(t, &Place{Geo: &Geo{Lat: "1", Lon: "2"}, Name: "flat"}, req.Home)
		require.Equal(t, Address{City: "Rome", Zip: "00100"}, req.Address)
		require.Equal(t, Place{Geo: &Geo{Lat: "3", Lon: "4"}, Name: "office"}, req.Work)
	})

	t.Run("pointer set before the call is filled in place", func(t *testing.T) {
		t.Parallel()
		type User struct {
			Address *Address `json:"address" query:"address"`
		}
		c := jsonAndQuery(t, `{"address":{"city":"ignored","zip":"10001"}}`, "")

		address := &Address{City: "preset"}
		user := &User{Address: address}
		require.NoError(t, c.Bind().MergeNested(true).All(user))
		require.Same(t, address, user.Address)
		require.Equal(t, Address{City: "preset", Zip: "10001"}, *address)
	})

	t.Run("values that are not structs of exported fields stay whole", func(t *testing.T) {
		t.Parallel()
		type hidden struct {
			City string
			Zip  string
		}
		type Req struct {
			At      time.Time         `json:"at" query:"at"`
			Labels  map[string]string `json:"labels" query:"labels"`
			private hidden
			Tags    []string  `json:"tags" query:"tags"`
			Items   []Address `json:"items" query:"items"`
		}
		c := jsonAndQuery(t,
			`{"at":"2026-01-02T03:04:05Z","labels":{"a":"1"},"tags":["x"],"items":[{"city":"Rome"}]}`,
			"at=2030-06-07T08:09:10.5Z&labels.b=2&tags=y&items.0.zip=00100")

		fromQuery := new(Req)
		require.NoError(t, c.Bind().Query(fromQuery))
		require.Equal(t, 2030, fromQuery.At.Year(), "the query decodes each of these fields")
		require.Equal(t, map[string]string{"b": "2"}, fromQuery.Labels)
		require.Equal(t, []string{"y"}, fromQuery.Tags)
		require.Equal(t, []Address{{Zip: "00100"}}, fromQuery.Items)

		req := &Req{private: hidden{City: "preset"}}
		require.NoError(t, c.Bind().MergeNested(true).All(req))
		require.True(t, req.At.Equal(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)), req.At)
		require.Equal(t, map[string]string{"a": "1"}, req.Labels)
		require.Equal(t, []string{"x"}, req.Tags)
		require.Equal(t, []Address{{City: "Rome"}}, req.Items)
		require.Equal(t, hidden{City: "preset"}, req.private)
	})

	t.Run("a type that decodes from one text stays whole", func(t *testing.T) {
		t.Parallel()
		type Req struct {
			End   *mergeClock `json:"end" query:"end"`
			Start mergeClock  `json:"start" query:"start"`
		}
		c := jsonAndQuery(t, `{"start":"09:00:00","end":"17:00:00"}`, "start=10:30:15&end=18:45:30")

		fromQuery := new(Req)
		require.NoError(t, c.Bind().Query(fromQuery))
		require.Equal(t, mergeClock{Hour: 10, Minute: 30, Second: 15}, fromQuery.Start, "the query decodes both fields")
		require.Equal(t, &mergeClock{Hour: 18, Minute: 45, Second: 30}, fromQuery.End)

		req := new(Req)
		require.NoError(t, c.Bind().MergeNested(true).All(req))
		require.Equal(t, Req{Start: mergeClock{Hour: 9}, End: &mergeClock{Hour: 17}}, *req, "no source sent 09:30:15")
	})

	t.Run("pointers that form a cycle are followed once", func(t *testing.T) {
		t.Parallel()
		c := jsonAndQuery(t, `{"id":"1","customer":{"name":"Alice"}}`, "customer.note=vip")

		order := new(mergeOrder)
		require.NoError(t, c.Bind().MergeNested(true).All(order))
		require.Same(t, order.Customer, order.Customer.Order.Customer, "the decoder built a cycle")
		require.NoError(t, c.Bind().All(order), "merging into the cycle again ends")
		require.Equal(t, "1", order.ID)
		require.Equal(t, "Alice", order.Customer.Name)
		require.Equal(t, "vip", order.Customer.Note)

		self := &mergeCustomer{Order: &mergeOrder{}}
		self.Order.Customer = self
		back := &mergeOrder{Customer: self}
		require.NoError(t, c.Bind().All(back), "so does merging into a cycle set before the call")
		require.Equal(t, "Alice", self.Name)
	})
}

// mergePerson reaches itself through two pointers, so a value of it can be a tree.
type mergePerson struct {
	Mother, Father *mergePerson
	Name           string
}

// mergeTree returns a complete tree of the given levels below a chain of links.
func mergeTree(links, levels int) *mergePerson {
	if links > 0 {
		return &mergePerson{Mother: mergeTree(links-1, levels)}
	}
	if levels == 0 {
		return &mergePerson{}
	}
	return &mergePerson{Mother: mergeTree(0, levels-1), Father: mergeTree(0, levels-1)}
}

func Test_Bind_All_MergeNested_DeepValue(t *testing.T) {
	t.Parallel()
	const levels = 14
	// fastest returns the shortest of three merges of one tree into another.
	fastest := func(links int) time.Duration {
		sent, out := mergeTree(links, levels), mergeTree(links, levels)
		leaf, sentLeaf := out, sent
		for leaf.Mother != nil {
			leaf, sentLeaf = leaf.Mother, sentLeaf.Mother
		}
		sentLeaf.Name = "leaf"
		c := apptest.Ctx(t, New(Config{JSONDecoder: func(_ []byte, v any) error {
			person, ok := v.(*mergePerson)
			require.True(t, ok)
			*person = *sent
			return nil
		}}))
		(&RequestConfig{ContentType: MIMEApplicationJSON, Body: []byte(`{}`)}).ApplyTo(c)

		best := time.Hour
		for range 3 {
			start := time.Now()
			require.NoError(t, c.Bind().MergeNested(true).All(out))
			best = min(best, time.Since(start))
		}
		t.Logf("%d links: %s", links, best)
		require.Equal(t, "leaf", leaf.Name, "the merge reaches the leaves")
		return best
	}
	require.Less(t, fastest(9000), 10*fastest(0), "the depth of a pointer must not add to the cost of following it")
}

// MergeClock is mergeClock under an exported name, which an embedded field needs to be set as a whole.
type MergeClock = mergeClock

func Test_Bind_All_EmbeddedTextUnmarshalerStaysWhole(t *testing.T) {
	t.Parallel()
	c := apptest.Ctx(t, New())
	(&RequestConfig{Query: "mergeclock=09:00:00", Cookies: map[string]string{"MergeClock": "10:30:15"}}).ApplyTo(c)

	value := new(struct{ MergeClock })
	require.NoError(t, c.Bind().All(value))
	require.Equal(t, MergeClock{Hour: 9}, value.MergeClock, "no source sent 09:30:15")
	pointer := new(struct{ *MergeClock })
	require.NoError(t, c.Bind().All(pointer))
	require.Equal(t, &MergeClock{Hour: 9}, pointer.MergeClock)

	for _, merge := range []bool{false, true} {
		body := apptest.Ctx(t, New())
		(&RequestConfig{ContentType: MIMEApplicationJSON, Body: []byte(`"10:30:15"`)}).ApplyTo(body)
		unexported := new(struct{ mergeClock })
		require.NoError(t, body.Bind().MergeNested(merge).All(unexported))
		require.Equal(t, mergeClock{Hour: 10, Minute: 30, Second: 15}, unexported.mergeClock, "still filled from the body")
	}
}

func Test_isReachable(t *testing.T) {
	t.Parallel()
	type Embedded struct{ Name string }
	type hidden struct{ Name string }
	type Req struct {
		Pointer  *Embedded
		TextPtr  *mergeClock
		Named    Embedded
		Embedded `json:"embedded"`
		hidden
		private Embedded
		Text    mergeClock
	}

	typ := reflect.TypeOf(Req{private: Embedded{Name: "set by the caller only"}})
	for name, want := range map[string]bool{
		"Named": true, "Pointer": true, "Embedded": true, "hidden": true,
		"private": false, "Text": false, "TextPtr": false,
	} {
		sf, ok := typ.FieldByName(name)
		require.True(t, ok, name)
		require.Equal(t, want, isReachable(typ, sf.Index[0]), name)
	}
}

func Test_Bind_MergesNested(t *testing.T) {
	t.Parallel()
	app := New()
	c := apptest.Ctx(t, app)
	require.False(t, c.Bind().MergesNested(), "nested structs stay whole by default")
	c.Bind().MergeNested(true)
	require.True(t, c.Bind().MergesNested(), "the setting stays on the request's Bind")
	c.Bind().MergeNested(false)
	require.False(t, c.Bind().MergesNested())

	// Not a Bind of the pool: once released, that one may already be the Bind of another test.
	bind := &Bind{}
	bind.MergeNested(true)
	bind.release()
	require.False(t, bind.MergesNested(), "the setting ends with the request")
}

func Test_Bind_All_StructValidator(t *testing.T) {
	t.Parallel()
	app := New(Config{StructValidator: &structValidator{}})

	// Success case: name comes from body only
	ctx := apptest.Ctx(t, app)
	ctx.Request().Header.SetContentType(MIMEApplicationJSON)
	ctx.Request().SetBody([]byte(`{"name":"john"}`))
	sq := new(simpleQuery)
	require.NoError(t, (&Bind{ctx: ctx}).All(sq))
	require.Equal(t, "john", sq.Name)

	// Failure: missing name everywhere
	ctxFail := apptest.Ctx(t, app)
	ctxFail.Request().Header.SetContentType(MIMEApplicationJSON)
	ctxFail.Request().SetBody([]byte(`{}`))
	sqFail := new(simpleQuery)
	require.EqualError(t, (&Bind{ctx: ctxFail}).WithoutAutoHandling().All(sqFail), "you should have entered right name")
}

func BenchmarkBind_All(b *testing.B) {
	type User struct {
		SessionID string `json:"session_id" cookie:"session_id"`
		Name      string `query:"name" json:"name" form:"name"`
		Email     string `json:"email" form:"email"`
		Role      string `header:"X-User-Role"`
		ID        int    `uri:"id" query:"id" json:"id" form:"id"`
	}

	c := apptest.Ctx(b, New())
	config := bindTestAllRequest()
	bind := &Bind{ctx: c}

	for b.Loop() {
		user := &User{}
		config.ApplyTo(c)
		if err := bind.All(user); err != nil {
			b.Fatalf("unexpected error: %v", err)
		}
	}
}

func Test_Bind_All_CustomPrecedence(t *testing.T) {
	t.Parallel()
	app := New()

	type CustomPrecedenceReq struct {
		Name string `binding_source:"query,header,cookie,body,uri" query:"name" header:"x-name" cookie:"c-name" json:"name" uri:"name"`
	}

	// The sources in the order of the binding_source tag. A case sets the sources from its own to the last one, so
	// its own, which comes first in that precedence, must win.
	sources := [...]struct {
		set  func(ctx *DefaultCtx)
		name string
		want string
	}{
		{name: "query wins", want: "from_query", set: func(ctx *DefaultCtx) {
			ctx.Request().URI().SetQueryString("name=from_query")
		}},
		{name: "header wins without query", want: "from_header", set: func(ctx *DefaultCtx) {
			ctx.Request().Header.Set("x-name", "from_header")
		}},
		{name: "cookie wins without header", want: "from_cookie", set: func(ctx *DefaultCtx) {
			ctx.Request().Header.SetCookie("c-name", "from_cookie")
		}},
		{name: "body wins without cookie", want: "from_body", set: func(ctx *DefaultCtx) {
			ctx.Request().Header.SetContentType(MIMEApplicationJSON)
			ctx.Request().SetBody([]byte(`{"name":"from_body"}`))
		}},
		{name: "uri wins without body", want: "from_uri", set: func(ctx *DefaultCtx) {
			ctx.route = &Route{Params: []string{"name"}}
			ctx.values = [maxParams]string{"from_uri"}
		}},
	}

	for i, tc := range sources {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := apptest.CtxAs[*DefaultCtx](t, app)
			for _, source := range sources[i:] {
				source.set(ctx)
			}

			req := new(CustomPrecedenceReq)
			require.NoError(t, ctx.Bind().All(req))
			require.Equal(t, tc.want, req.Name)
		})
	}
}

func Test_Bind_All_CustomPrecedence_InvalidTags(t *testing.T) {
	t.Parallel()
	type InvalidPrecedenceReq struct {
		BindingSource struct{} `binding_source:"query,invalid,cookie"`
		Name          string   `query:"name"`
	}

	type MultipleTagsReq struct {
		Field1 struct{} `binding_source:"query"`
		Field2 struct{} `binding_source:"header"`
	}

	for _, tc := range []struct {
		out     any
		name    string
		wantErr string
	}{
		{name: "InvalidToken", out: new(InvalidPrecedenceReq), wantErr: `unknown binding_source "invalid"`},
		{name: "MultipleTags", out: new(MultipleTagsReq), wantErr: "multiple binding_source tags found on struct MultipleTagsReq"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := apptest.Ctx(t, New())

			require.EqualError(t, ctx.Bind().All(tc.out), tc.wantErr)
		})
	}
}

func Test_Bind_All_CustomPrecedence_OmittedSources(t *testing.T) {
	t.Parallel()
	app := New()

	type OmittedPrecedenceReq struct {
		// Only query is bound. Headers and Body are ignored.
		BindingSource struct{} `binding_source:"query"`
		Name          string   `query:"name" header:"x-name" json:"name"`
	}

	ctx := apptest.Ctx(t, app)

	ctx.Request().Header.Set("x-name", "from_header")
	ctx.Request().Header.SetContentType(MIMEApplicationJSON)
	ctx.Request().SetBody([]byte(`{"name":"from_body"}`))

	// Set an unrelated query param, meaning Name will not be found in query
	ctx.Request().URI().SetQueryString("other=from_query")

	req := new(OmittedPrecedenceReq)
	require.NoError(t, ctx.Bind().All(req))

	// Because query is the only bound source, and "name" wasn't in the query, Name should be empty
	require.Empty(t, req.Name)

	ctx.Request().URI().SetQueryString("name=from_query")
	req2 := new(OmittedPrecedenceReq)
	require.NoError(t, ctx.Bind().All(req2))
	require.Equal(t, "from_query", req2.Name)
}

func Test_Bind_All_CustomPrecedence_DoesNotReadOmittedBody(t *testing.T) {
	t.Parallel()
	app := New()

	type QueryOnlyReq struct {
		BindingSource struct{} `binding_source:"query"`
		Name          string   `query:"name"`
	}

	ctx := apptest.Ctx(t, app)

	ctx.Request().Header.SetContentType(MIMEApplicationJSON)
	ctx.Request().SetBodyStream(bytes.NewBufferString(`{"name":"from_body"}`), -1)
	ctx.Request().URI().SetQueryString("name=from_query")

	req := new(QueryOnlyReq)
	require.NoError(t, ctx.Bind().All(req))
	require.Equal(t, "from_query", req.Name)
	require.True(t, ctx.Request().IsBodyStream(), "query-only binding must not consume the request body stream")
}

// With StreamRequestBody the server passes on a body of any size, so the binders read it within BodyLimit.
func Test_Bind_StreamedBodyLimit(t *testing.T) {
	t.Parallel()
	const limit = 1024
	app := New(Config{StreamRequestBody: true, BodyLimit: limit})

	type Req struct {
		Name string `json:"name" form:"name"`
	}

	for _, tc := range []struct {
		bind        func(b *Bind, out any) error
		name        string
		contentType string
		format      string
	}{
		{name: "Body JSON", contentType: MIMEApplicationJSON, format: `{"name":%q}`, bind: (*Bind).Body},
		{name: "Body form", contentType: MIMEApplicationForm, format: "name=%s", bind: (*Bind).Body},
		{name: "Form", contentType: MIMEApplicationForm, format: "name=%s", bind: (*Bind).Form},
		{name: "All JSON", contentType: MIMEApplicationJSON, format: `{"name":%q}`, bind: (*Bind).All},
		{name: "All form", contentType: MIMEApplicationForm, format: "name=%s", bind: (*Bind).All},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := ctxWithStreamedBody(t, app, tc.contentType, strings.NewReader(fmt.Sprintf(tc.format, "john")), -1)
			out := new(Req)
			require.NoError(t, tc.bind(c.Bind(), out))
			require.Equal(t, "john", out.Name)

			stream := strings.NewReader(fmt.Sprintf(tc.format, strings.Repeat("a", 100*limit)))
			size := stream.Len()
			tooLarge := ctxWithStreamedBody(t, app, tc.contentType, stream, -1)
			out = new(Req)
			require.Error(t, tc.bind(tooLarge.Bind(), out))
			require.Empty(t, out.Name)
			require.Equal(t, size-limit-1, stream.Len(), "the rest of the stream is not read")
		})
	}
}

// A streamed body that fails to read is an error, never the form, whether or not its length was declared.
func Test_Bind_StreamedBodyReadError(t *testing.T) {
	t.Parallel()
	const limit = 1024
	app := New(Config{StreamRequestBody: true, BodyLimit: limit})
	reset := errors.New("connection reset by peer")
	type Req struct {
		Name string `form:"name"`
	}

	for name, bind := range map[string]func(b *Bind, out any) error{"Body": (*Bind).Body, "Form": (*Bind).Form, "All": (*Bind).All} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, declared := range []int{-1, limit} {
				stream := io.MultiReader(strings.NewReader("name=john&"), iotest.ErrReader(reset))
				c := ctxWithStreamedBody(t, app, MIMEApplicationForm, stream, declared)
				out := new(Req)
				require.ErrorIs(t, bind(c.Bind(), out), reset, "declared=%d", declared)
				require.Empty(t, out.Name, "declared=%d", declared)
			}
		})
	}
}

// Test_Bind_StreamedBodyConnError pins that automatic handling answers a body whose connection failed without the
// addresses of the connection, which the error names.
func Test_Bind_StreamedBodyConnError(t *testing.T) {
	t.Parallel()
	app := New(Config{StreamRequestBody: true, ReadTimeout: 200 * time.Millisecond})
	app.Use(func(c Ctx) error {
		var out struct {
			Name string `json:"name" form:"name"`
		}
		if c.Path() == "/all" {
			return c.Bind().WithAutoHandling().All(&out)
		}
		return c.Bind().WithAutoHandling().Body(&out)
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // no context to pass
	require.NoError(t, err)
	go func() { assert.NoError(t, app.Listener(ln, ListenConfig{DisableStartupMessage: true})) }()
	t.Cleanup(func() { assert.NoError(t, app.Shutdown()) })

	for name, tc := range map[string]struct{ path, contentType, body string }{
		"json":                       {path: "/", contentType: MIMEApplicationJSON},
		"json, all":                  {path: "/all", contentType: MIMEApplicationJSON},
		"urlencoded":                 {path: "/", contentType: MIMEApplicationForm},
		"multipart":                  {path: "/", contentType: MIMEMultipartForm + "; boundary=b"},
		"stops after a chunk size":   {path: "/", contentType: MIMEApplicationJSON, body: "5\r"},
		"stops in a multipart chunk": {path: "/", contentType: MIMEMultipartForm + "; boundary=b", body: "50\r\n--b\r\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conn, err := net.Dial("tcp", ln.Addr().String()) //nolint:noctx // no context to pass
			require.NoError(t, err)
			defer func() { assert.NoError(t, conn.Close()) }()
			_, err = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Type: %s\r\nTransfer-Encoding: chunked\r\n\r\n%s", tc.path, tc.contentType, tc.body)
			require.NoError(t, err)
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err)
			require.Equal(t, StatusBadRequest, resp.StatusCode)
			require.Equal(t, "Bad request: the body could not be read", apptest.Body(t, resp))
		})
	}
}

// All binds the body only with a Content-Type, so without one a streamed body stays unread.
func Test_Bind_All_StreamedBodyWithoutContentType(t *testing.T) {
	t.Parallel()
	type Req struct {
		ID string `query:"id"`
	}

	stream := strings.NewReader(strings.Repeat("a", 1024))
	c := ctxWithStreamedBody(t, New(Config{StreamRequestBody: true, BodyLimit: 8}), "", stream, -1)
	c.Request().URI().SetQueryString("id=1")

	out := new(Req)
	require.NoError(t, c.Bind().All(out))
	require.Equal(t, "1", out.ID)
	require.Equal(t, 1024, stream.Len(), "the body is not read")
}

func Test_Bind_All_CustomPrecedence_Duplicates(t *testing.T) {
	t.Parallel()
	app := New()

	type DuplicatePrecedenceReq struct {
		BindingSource struct{} `binding_source:"query,query,header"`
		Name          string   `query:"name" header:"x-name"`
	}

	ctx := apptest.Ctx(t, app)

	ctx.Request().Header.Set("x-name", "from_header")

	req := new(DuplicatePrecedenceReq)
	require.NoError(t, ctx.Bind().All(req))
	require.Equal(t, "from_header", req.Name)
}

func BenchmarkBind_All_CustomPrecedence(b *testing.B) {
	type User struct {
		BindingSource struct{} `binding_source:"query,header,cookie,body,uri"`
		SessionID     string   `json:"session_id" cookie:"session_id"`
		Name          string   `query:"name" json:"name" form:"name"`
		Email         string   `json:"email" form:"email"`
		Role          string   `header:"X-User-Role"`
		ID            int      `uri:"id" query:"id" json:"id" form:"id"`
	}

	c := apptest.Ctx(b, New())
	config := bindTestAllRequest()
	bind := &Bind{ctx: c}

	for b.Loop() {
		user := &User{}
		config.ApplyTo(c)
		if err := bind.All(user); err != nil {
			b.Fatalf("unexpected error: %v", err)
		}
	}
}

// Test_Bind_Body_ContentTypeNormalization pins both halves of the
// Content-Type contract. The media type must be folded in place, because
// fasthttp and binder.FormBinding locate the form body with case-sensitive
// prefix checks — so a legal "Multipart/Form-Data" has to still bind. The
// parameters must NOT be folded, because a multipart boundary is
// case-sensitive and anything replaying the request (a proxy, an adaptor)
// would no longer parse the body it forwarded.
func Test_Bind_Body_ContentTypeNormalization(t *testing.T) {
	t.Parallel()
	bindBody := func(c Ctx, out any) error { return c.Bind().Body(out) }

	// Both the media type and the parameter names are case-insensitive
	// (RFC 9110 Sections 8.3.1 and 5.6.6); only the boundary value is not.
	for _, ctype := range []string{
		"multipart/form-data; boundary=AbCdEfMixed12345",
		"Multipart/Form-Data; boundary=AbCdEfMixed12345",
		"multipart/form-data; BOUNDARY=AbCdEfMixed12345",
		"multipart/form-data; Boundary=AbCdEfMixed12345",
		"Multipart/Form-Data; BOUNDARY=AbCdEfMixed12345",
		`multipart/form-data; CHARSET="a;b"; BOUNDARY=AbCdEfMixed12345`,
	} {
		t.Run("case-insensitive "+ctype, func(t *testing.T) {
			t.Parallel()
			body := bindTestMultipart(t, "AbCdEfMixed12345", [2]string{"name", "john"}).Body
			bindTestPostName(t, bindBody, ctype, body, func(c Ctx) {
				// The boundary value keeps its case so the request can be replayed.
				require.Contains(t, c.Get(HeaderContentType), "AbCdEfMixed12345")
			})
		})
	}

	t.Run("mixed-case urlencoded still binds", func(t *testing.T) {
		t.Parallel()
		bindTestPostName(t, bindBody, "APPLICATION/X-WWW-FORM-URLENCODED", []byte("name=john"), nil)
	})

	t.Run("boundary case is preserved", func(t *testing.T) {
		t.Parallel()
		raw := bindTestMultipart(t, "AbCdEfMixedCase12345", [2]string{"name", "john"}).Body

		const wantCType = "multipart/form-data; boundary=AbCdEfMixedCase12345"

		bindTestPostName(t, bindBody, wantCType, raw, func(c Ctx) {
			require.Equal(t, wantCType, c.Get(HeaderContentType))

			// Replaying the request from its header and body — what forwarding it
			// upstream amounts to — must still parse.
			fwd := fasthttp.AcquireRequest()
			defer fasthttp.ReleaseRequest(fwd)
			fwd.Header.SetMethod(MethodPost)
			fwd.SetRequestURI("/")
			fwd.Header.SetContentType(c.Get(HeaderContentType))
			fwd.SetBody(raw)

			form, err := fwd.MultipartForm()
			require.NoError(t, err)
			require.Equal(t, []string{"john"}, form.Value["name"])
		})
	})
}

// Test_Bind_Form_ContentTypeNormalization covers the Form entry point
// directly. Bind().Body() normalizes the Content-Type before dispatching, but
// Bind().Form() reaches the binder without going through it — so a legal
// mixed-case media type bound nothing here and reported no error.
func Test_Bind_Form_ContentTypeNormalization(t *testing.T) {
	t.Parallel()
	bindForm := func(c Ctx, out any) error { return c.Bind().Form(out) }

	t.Run("multipart", func(t *testing.T) {
		t.Parallel()
		body := bindTestMultipart(t, "AbCdEfMixed12345", [2]string{"name", "john"}).Body
		bindTestPostName(t, bindForm, "Multipart/Form-Data; BOUNDARY=AbCdEfMixed12345", body, nil)
	})

	t.Run("urlencoded", func(t *testing.T) {
		t.Parallel()
		bindTestPostName(t, bindForm, "APPLICATION/X-WWW-FORM-URLENCODED", []byte("name=john"), nil)
	})
}

// Test_Bind_TabBeforeParameters pins that a tab before the parameters of a multipart Content-Type, which fasthttp's
// form readers accept, does not hide the form from Bind().Form and Bind().Body.
func Test_Bind_TabBeforeParameters(t *testing.T) {
	t.Parallel()
	body := bindTestMultipart(t, "AbCdEfMixed12345", [2]string{"name", "john"}).Body
	for name, bind := range map[string]func(c Ctx, out any) error{
		"Form": func(c Ctx, out any) error { return c.Bind().Form(out) },
		"Body": func(c Ctx, out any) error { return c.Bind().Body(out) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bindTestPostName(t, bind, "multipart/form-data\t; boundary=AbCdEfMixed12345", body, nil)
		})
	}
}

// Test_Bind_Form_ContentEncoding pins that the form readers take a form only from the bytes Body returns: a gzip
// member can inflate to one form while its header comment spells another, which PostArgs reads as sent.
func Test_Bind_Form_ContentEncoding(t *testing.T) {
	t.Parallel()
	var polyglot bytes.Buffer
	gz := gzip.NewWriter(&polyglot)
	gz.Comment = "&name=admin&z="
	_, err := gz.Write([]byte("name=john"))
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	multipartBody, multipartType := ctxTestMultipartField(t, "name", "admin")

	type form struct {
		Name string `form:"name"`
	}
	app, refusing := New(), New(Config{DecompressedBodyLimit: -1})
	for _, a := range []*App{app, refusing} {
		a.Post("/bind", func(c Ctx) error { return c.Bind().Form(new(form)) })
		a.Post("/auto", func(c Ctx) error { return c.Bind().WithAutoHandling().Form(new(form)) })
		a.Post("/read", func(c Ctx) error {
			_, err := c.MultipartForm()
			return err
		})
	}
	handler, refusingHandler := app.Handler(), refusing.Handler()
	for _, tc := range []struct {
		name, contentType, encoding string // encoding: the Content-Encoding field lines, as sent
		want                        string // empty: the form is refused
		sent                        []byte
	}{
		{name: "urlencoded", contentType: MIMEApplicationForm, sent: []byte("name=john"), want: "john"},
		{name: "urlencoded identity", contentType: MIMEApplicationForm, encoding: "Content-Encoding: identity\r\n", sent: []byte("name=john"), want: "john"},
		{name: "urlencoded gzip", contentType: MIMEApplicationForm, encoding: "Content-Encoding: gzip\r\n", sent: polyglot.Bytes()},
		{name: "multipart", contentType: multipartType, sent: multipartBody, want: "admin"},
		{name: "multipart gzip", contentType: multipartType, encoding: "Content-Encoding: gzip\r\n", sent: gzipLayers(t, multipartBody, 1), want: "admin"},
		{name: "multipart identity", contentType: multipartType, encoding: "Content-Encoding: identity\r\n", sent: multipartBody},
		{name: "multipart gzip behind an empty line", contentType: multipartType, encoding: "Content-Encoding:\r\nContent-Encoding: gzip\r\n", sent: multipartBody},
		{name: "multipart gzip twice", contentType: multipartType, encoding: "Content-Encoding: gzip\r\nContent-Encoding: gzip\r\n", sent: gzipLayers(t, multipartBody, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := "POST /?q=1 HTTP/1.1\r\nHost: example.com\r\nContent-Type: " + tc.contentType + "\r\n" + tc.encoding +
				"Content-Length: " + strconv.Itoa(len(tc.sent)) + "\r\n\r\n" + string(tc.sent)
			// An app that takes no compressed body refuses one with the coding it takes, and answers any other form as usual.
			answer := func(handler fasthttp.RequestHandler, path string) (int, string) {
				fctx := wireRequestCtx(t, strings.Replace(raw, "/", path, 1), nil)
				handler(fctx)
				return fctx.Response.StatusCode(), string(fctx.Response.Header.Peek(HeaderAcceptEncoding))
			}
			for _, path := range []string{"/bind", "/auto", "/read"} {
				wantStatus, wantAccepted := answer(handler, path)
				if strings.Contains(tc.encoding, StrGzip) {
					wantStatus, wantAccepted = StatusUnsupportedMediaType, StrIdentity
				}
				status, accepted := answer(refusingHandler, path)
				require.Equal(t, wantStatus, status, path)
				require.Equal(t, wantAccepted, accepted, path)
			}

			c := apptest.CtxFor(t, app, wireRequestCtx(t, raw, nil))
			var bound form
			bindErr := c.Bind().Form(&bound)
			require.Equal(t, tc.want, bound.Name)
			require.Equal(t, tc.want, c.FormValue("name"))
			require.Equal(t, "1", c.FormValue("q"))
			if tc.want != "" {
				require.NoError(t, bindErr)
				return
			}
			require.ErrorIs(t, bindErr, binder.ErrFormContentEncoding)
			_, err := c.MultipartForm()
			require.ErrorIs(t, err, ErrUnsupportedMediaType)
		})
	}
}

// ctxTypeBinder records the concrete context type handed to Parse.
type ctxTypeBinder struct {
	seen string
}

func (*ctxTypeBinder) Name() string {
	return "ctxtype"
}

func (*ctxTypeBinder) MIMETypes() []string {
	return []string{"application/x-ctxtype"}
}

func (b *ctxTypeBinder) Parse(c Ctx, _ any) error {
	if _, ok := c.(*customCtx); ok {
		b.seen = "custom"
		return nil
	}
	b.seen = "default"
	return nil
}

func Test_Bind_CustomBinder_CustomCtx(t *testing.T) {
	t.Parallel()
	app := NewWithCustomCtx(func(app *App) CustomCtx { return &customCtx{DefaultCtx: *NewDefaultCtx(app)} })
	typeBinder := &ctxTypeBinder{}
	app.RegisterCustomBinder(typeBinder)

	app.Post("/", func(c Ctx) error {
		var d struct {
			Name string `json:"name"`
		}
		if err := c.Bind().Custom("ctxtype", &d); err != nil {
			return err
		}
		viaCustom := typeBinder.seen
		typeBinder.seen = ""
		if err := c.Bind().Body(&d); err != nil {
			return err
		}
		return c.SendString(viaCustom + "," + typeBinder.seen)
	})

	req := httptest.NewRequest(MethodPost, "/", strings.NewReader(`{"name":"john"}`))
	req.Header.Set(HeaderContentType, "application/x-ctxtype")
	resp := apptest.Do(t, app, req)
	require.Equal(t, "custom,custom", apptest.Body(t, resp))
}

func Test_Bind_Body_FormKeyTooDeep(t *testing.T) {
	t.Parallel()
	// A JSON type is decoded from a form body too, by its field names.
	type category struct {
		Name     string     `json:"name"`
		Children []category `json:"children"`
	}

	app := New()
	ctxWithBody := func(t *testing.T, levels int) Ctx {
		t.Helper()

		c := apptest.Ctx(t, app)
		c.Request().Header.SetContentType(MIMEApplicationForm)
		c.Request().SetBodyString(strings.Repeat("children.0.", levels) + "name=x")
		return c
	}

	t.Run("at the cap", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, ctxWithBody(t, 31).Bind().Body(new(category)))
	})

	t.Run("past the cap", func(t *testing.T) {
		t.Parallel()
		err := ctxWithBody(t, 32).Bind().Body(new(category))
		require.ErrorIs(t, err, binder.ErrKeyTooDeep)
		bindTestRequireBindError(t, err, BindSourceBody)
	})

	t.Run("past the cap, with auto handling", func(t *testing.T) {
		t.Parallel()
		c := ctxWithBody(t, 32)
		require.Error(t, c.Bind().WithAutoHandling().Body(new(category)))
		require.Equal(t, StatusBadRequest, c.Response().StatusCode())
	})
}

// bodyOverrideCtx is a custom context that replaces Body.
type bodyOverrideCtx struct {
	DefaultCtx
}

func (*bodyOverrideCtx) Body() []byte { return []byte(`{"name":"override"}`) }

type bindHiddenMeta struct{ By string }

// bindEmbeddedMeta embeds a pointer to an unexported struct, which encoding/xml panics on when a body names a field of it.
type bindEmbeddedMeta struct {
	*bindHiddenMeta
	Item string
}

// A body that makes its decoder panic is answered 400, like any other body the decoder cannot read. The client picks the
// decoder with the Content-Type, so that holds for every route that binds a body.
func Test_Bind_Body_DecoderPanic(t *testing.T) {
	t.Parallel()
	type list struct {
		Tags []string `msgpack:"tags"`
	}
	// msgpack returns an error for the body that made it panic before v3.3.1, so a decoder that panics stands in for it.
	app := New(Config{MsgPackDecoder: func([]byte, any) error { panic("index out of range") }})
	for _, tc := range []struct {
		bind        func(b *Bind, out any) error
		out         any
		name        string
		contentType string
		body        string
	}{
		{name: "MsgPack", contentType: MIMEApplicationMsgPack, body: "\x81\xa4tags\xa0", bind: (*Bind).MsgPack, out: new(list)},
		{name: "Body MsgPack", contentType: MIMEApplicationMsgPack, body: "\x81\xa4tags\xa0", bind: (*Bind).Body, out: new(list)},
		{name: "All MsgPack", contentType: MIMEApplicationMsgPack, body: "\x81\xa4tags\xa0", bind: (*Bind).All, out: new(list)},
		{name: "XML", contentType: MIMEApplicationXML, body: "<o><By>x</By></o>", bind: (*Bind).XML, out: new(bindEmbeddedMeta)},
		{name: "Body XML", contentType: MIMETextXML, body: "<o><By>x</By></o>", bind: (*Bind).Body, out: new(bindEmbeddedMeta)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := apptest.Ctx(t, app)
			(&RequestConfig{ContentType: tc.contentType, Body: []byte(tc.body)}).ApplyTo(c)
			var err error
			require.NotPanics(t, func() { err = tc.bind(c.Bind().WithAutoHandling(), tc.out) })
			fiberErr, ok := errors.AsType[*Error](err)
			require.True(t, ok, "%v", err)
			require.Equal(t, StatusBadRequest, fiberErr.Code)
			require.ErrorContains(t, err, "the decoder panicked")
			require.Equal(t, StatusBadRequest, c.Response().StatusCode())
		})
	}
}

// A body that Body cannot read or decode fails the bind with the error and its status. Body answers such a request
// 415, 501 or 413 and returns the text of the error in the body's place, which the decoders took for the payload.
func Test_Bind_Body_UnreadableBody(t *testing.T) {
	t.Parallel()
	const limit = 1024
	type payload struct {
		Name string `json:"name" xml:"name" cbor:"name" msgpack:"name"`
	}
	config := Config{BodyLimit: limit, CBORDecoder: cbor.Unmarshal, MsgPackDecoder: msgpack.Unmarshal}
	large := ctxTestACompress(t, StrGzip, []byte(`{"name":"`+strings.Repeat("a", 4*limit)+`"}`))

	refusals := []struct {
		want     *Error
		name     string
		encoding string
		accepted string // the Accept-Encoding of the response
		body     []byte
	}{
		{name: "unsupported coding", encoding: "snappy", body: []byte(`{"name":"john"}`), want: ErrUnsupportedMediaType, accepted: acceptedContentCodings},
		{name: "unsupported coding behind a supported one", encoding: "snappy, gzip", body: gzipLayers(t, []byte("x"), 1), want: ErrUnsupportedMediaType, accepted: acceptedContentCodings},
		{name: "more codings than Body undoes", encoding: "gzip, gzip", body: gzipLayers(t, []byte(`{"name":"john"}`), 2), want: ErrUnsupportedMediaType, accepted: acceptedContentCodings},
		{name: "coding that is not implemented in front of another one", encoding: "compress, gzip", body: []byte("not gzip"), want: ErrUnsupportedMediaType, accepted: acceptedContentCodings},
		{name: "coding that is not implemented", encoding: StrCompress, body: []byte(`{"name":"john"}`), want: ErrNotImplemented, accepted: acceptedContentCodings},
		{name: "body that inflates past BodyLimit", encoding: StrGzip, body: large, want: ErrRequestEntityTooLarge},
	}
	binds := []struct {
		bind        func(b *Bind, out any) error
		name        string
		contentType string
	}{
		{name: "Body JSON", contentType: MIMEApplicationJSON, bind: (*Bind).Body},
		{name: "Body XML", contentType: MIMEApplicationXML, bind: (*Bind).Body},
		{name: "Body CBOR", contentType: MIMEApplicationCBOR, bind: (*Bind).Body},
		{name: "Body MsgPack", contentType: MIMEApplicationMsgPack, bind: (*Bind).Body},
		{name: "JSON", contentType: MIMEApplicationJSON, bind: (*Bind).JSON},
		{name: "XML", contentType: MIMEApplicationXML, bind: (*Bind).XML},
		{name: "CBOR", contentType: MIMEApplicationCBOR, bind: (*Bind).CBOR},
		{name: "MsgPack", contentType: MIMEApplicationMsgPack, bind: (*Bind).MsgPack},
		{name: "All JSON", contentType: MIMEApplicationJSON, bind: (*Bind).All},
	}
	for _, refusal := range refusals {
		for _, tc := range binds {
			for _, auto := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/auto=%t", refusal.name, tc.name, auto), func(t *testing.T) {
					t.Parallel()
					c := apptest.Ctx(t, New(config))
					c.Request().Header.SetContentType(tc.contentType)
					c.Request().Header.Set(HeaderContentEncoding, refusal.encoding)
					c.Request().SetBody(refusal.body)
					b := c.Bind()
					if auto {
						b = b.WithAutoHandling()
					}

					out := new(payload)
					err := tc.bind(b, out)
					require.Same(t, refusal.want, err)
					require.Empty(t, out.Name)
					require.Equal(t, refusal.accepted, string(c.Response().Header.Peek(HeaderAcceptEncoding)))
					// Only automatic handling answers; a handler that returns the error gets its status.
					status := StatusOK
					if auto {
						status = refusal.want.Code
					}
					require.Equal(t, status, c.Response().StatusCode())
					require.Empty(t, c.Response().Body())
				})
			}
		}
	}

	// The text of Body's error is a CBOR text string and a MessagePack integer: it used to be bound without an error.
	for _, tc := range []struct {
		bind        func(b *Bind, out any) error
		out         any
		name        string
		contentType string
	}{
		{name: "CBOR", contentType: MIMEApplicationCBOR, bind: (*Bind).Body, out: new([]byte)},
		{name: "MsgPack", contentType: MIMEApplicationMsgPack, bind: (*Bind).Body, out: new(int)},
	} {
		t.Run("the error text is not bound/"+tc.name, func(t *testing.T) {
			t.Parallel()
			c := apptest.Ctx(t, New(config))
			c.Request().Header.SetContentType(tc.contentType)
			c.Request().Header.Set(HeaderContentEncoding, "snappy")
			c.Request().SetBody([]byte("x"))

			require.Same(t, ErrUnsupportedMediaType, tc.bind(c.Bind(), tc.out))
			require.True(t, reflect.ValueOf(tc.out).Elem().IsZero(), "nothing is bound")
		})
	}

	t.Run("a streamed body past BodyLimit", func(t *testing.T) {
		t.Parallel()
		streamed := config
		streamed.StreamRequestBody = true
		stream := strings.NewReader(`{"name":"` + strings.Repeat("a", 4*limit) + `"}`)
		c := ctxWithStreamedBody(t, New(streamed), MIMEApplicationJSON, stream, -1)

		out := new(payload)
		require.Same(t, ErrRequestEntityTooLarge, c.Bind().WithAutoHandling().Body(out))
		require.Empty(t, out.Name)
		require.Equal(t, StatusRequestEntityTooLarge, c.Response().StatusCode())
	})

	// All reads the body before it picks the decoder, and fails with 413 as Body does, and for a form as Form does.
	t.Run("All on a streamed body past BodyLimit", func(t *testing.T) {
		t.Parallel()
		streamed := config
		streamed.StreamRequestBody = true
		for _, auto := range []bool{false, true} {
			bind := func(c Ctx) *Bind {
				if auto {
					return c.Bind().WithAutoHandling()
				}
				return c.Bind()
			}

			c := ctxWithStreamedBody(t, New(streamed), MIMEApplicationJSON, strings.NewReader(`{"name":"`+strings.Repeat("a", 4*limit)+`"}`), -1)
			out := new(payload)
			require.Same(t, ErrRequestEntityTooLarge, bind(c).All(out))
			require.Empty(t, out.Name)
			want := StatusOK
			if auto {
				want = StatusRequestEntityTooLarge
			}
			require.Equal(t, want, c.Response().StatusCode())

			form := ctxWithStreamedBody(t, New(streamed), MIMEApplicationForm, strings.NewReader("name="+strings.Repeat("a", 4*limit)), -1)
			err := bind(form).All(new(payload))
			require.ErrorIs(t, err, ErrRequestEntityTooLarge)
			require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge)
			require.Equal(t, want, form.Response().StatusCode())
		}
	})

	// A body that is not in the coding it names is malformed: a parse failure, as a body the decoder refuses is.
	t.Run("a body that is not in its coding", func(t *testing.T) {
		t.Parallel()
		for _, auto := range []bool{false, true} {
			c := apptest.Ctx(t, New(config))
			c.Request().Header.SetContentType(MIMEApplicationJSON)
			c.Request().Header.Set(HeaderContentEncoding, StrGzip)
			c.Request().SetBody([]byte(`{"name":"john"}`))
			b := c.Bind()
			if auto {
				b = b.WithAutoHandling()
			}

			out := new(payload)
			err := b.Body(out)
			require.Empty(t, out.Name)
			if auto {
				fiberErr, ok := errors.AsType[*Error](err)
				require.True(t, ok)
				require.Equal(t, StatusBadRequest, fiberErr.Code)
				require.Equal(t, StatusBadRequest, c.Response().StatusCode())
				continue
			}
			require.ErrorIs(t, err, gzip.ErrHeader)
			bindTestRequireBindError(t, err, BindSourceBody)
			require.Equal(t, StatusOK, c.Response().StatusCode())
		}
	})

	// A handler that returns the error answers the status it carries, with the codings that are accepted.
	t.Run("returned to the error handler", func(t *testing.T) {
		t.Parallel()
		app := New(config)
		app.Post("/", func(c Ctx) error {
			out := new(payload)
			if err := c.Bind().Body(out); err != nil {
				return err
			}
			return c.SendString(out.Name)
		})

		req := httptest.NewRequest(MethodPost, "/", strings.NewReader(`{"name":"john"}`))
		req.Header.Set(HeaderContentType, MIMEApplicationJSON)
		req.Header.Set(HeaderContentEncoding, "snappy")
		resp := apptest.ExpectBody(t, app, req, StatusUnsupportedMediaType, ErrUnsupportedMediaType.Message)
		require.Equal(t, acceptedContentCodings, resp.Header.Get(HeaderAcceptEncoding))
	})

	// A custom context may replace Body, so it is asked through the method it exposes.
	t.Run("a custom context's Body", func(t *testing.T) {
		t.Parallel()
		app := NewWithCustomCtx(func(app *App) CustomCtx { return &bodyOverrideCtx{DefaultCtx: *NewDefaultCtx(app)} })
		c := apptest.Ctx(t, app)
		c.Request().Header.SetContentType(MIMEApplicationJSON)
		c.Request().SetBody([]byte(`{"name":"sent"}`))

		out := new(payload)
		require.NoError(t, c.Bind().Body(out))
		require.Equal(t, "override", out.Name)
	})
}

func Test_Bind_ValidationSkipped(t *testing.T) {
	t.Parallel()
	c := apptest.Ctx(t, New())
	require.False(t, c.Bind().ValidationSkipped(), "validation runs by default")
	c.Bind().SkipValidation(true)
	require.True(t, c.Bind().ValidationSkipped(), "the setting stays on the request's Bind")
	c.Bind().SkipValidation(false)
	require.False(t, c.Bind().ValidationSkipped())
}

func Test_Bind_DecoderMediaType(t *testing.T) {
	t.Parallel()
	for contentType, want := range map[string]string{
		"application/json":                     MIMEApplicationJSON,
		"Application/JSON; charset=utf-8":      MIMEApplicationJSON,
		"application/vnd.api+json":             MIMEApplicationJSON,
		"application/did+ld+json":              MIMEApplicationJSON,
		"application/xml":                      MIMEApplicationXML,
		"application/x-www-form-urlencoded":    MIMEApplicationForm,
		"multipart/form-data; boundary=abc123": MIMEMultipartForm,
		"text/plain":                           MIMETextPlain,
	} {
		t.Run(contentType, func(t *testing.T) {
			t.Parallel()
			c := apptest.Ctx(t, New())
			c.Request().Header.SetContentType(contentType)
			require.Equal(t, want, c.Bind().DecoderMediaType())
		})
	}
}

func Test_Bind_BodyBytes(t *testing.T) {
	t.Parallel()
	app := New(Config{BodyLimit: 16})
	read := func(t *testing.T, encoding string, body []byte, written bool) (Ctx, []byte, error) {
		t.Helper()
		c := apptest.Ctx(t, app)
		c.Request().SetBody(body)
		if encoding != "" {
			c.Request().Header.Set(HeaderContentEncoding, encoding)
		}
		if written {
			c.Response().SetBodyString("partial")
		}
		got, err := c.Bind().BodyBytes()
		return c, got, err
	}

	_, body, err := read(t, "", []byte(`{"a":1}`), false)
	require.NoError(t, err)
	require.Equal(t, `{"a":1}`, string(body))

	_, body, err = read(t, "gzip", gzipLayers(t, []byte(`{"a":1}`), 1), false)
	require.NoError(t, err)
	require.Equal(t, `{"a":1}`, string(body), "content codings are undone")

	// A refused coding fails as the body binders fail, even behind a response already written.
	for _, written := range []bool{false, true} {
		c, body, err := read(t, "snappy", []byte(`{"a":1}`), written)
		require.ErrorIs(t, err, ErrUnsupportedMediaType, "written=%v", written)
		require.Nil(t, body)
		require.Equal(t, acceptedContentCodings, c.GetRespHeader(HeaderAcceptEncoding))

		_, _, err = read(t, "compress", []byte(`{"a":1}`), written)
		require.ErrorIs(t, err, ErrNotImplemented, "written=%v", written)
	}
}

// Test_Bind_BodyBytes_ParsedForm pins that BodyBytes fails for a multipart form fasthttp has parsed and cannot write back,
// whose fields the form readers still return.
func Test_Bind_BodyBytes_ParsedForm(t *testing.T) {
	t.Parallel()
	const form = "--B\r\nContent-Disposition: form-data; name=\"note\"\r\n\r\n%s\r\n--B--\r\n"
	for name, config := range map[string]Config{"parsed by the server": {}, "parsed from the stream": {StreamRequestBody: true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := New(config)
			app.Post("/", func(c Ctx) error {
				note := c.FormValue("note")
				body, err := c.Bind().BodyBytes()
				if err != nil {
					require.Nil(t, body)
					require.Error(t, c.Bind().JSON(new(any)))
					return c.Status(StatusBadRequest).SendString(note)
				}
				require.Equal(t, fmt.Sprintf(form, note), string(body))
				return c.SendString(note)
			})
			for note, status := range map[string]int{"hello": StatusOK, "--Bx": StatusBadRequest} {
				req := httptest.NewRequest(MethodPost, "/", strings.NewReader(fmt.Sprintf(form, note)))
				req.Header.Set(HeaderContentType, MIMEMultipartForm+"; boundary=B")
				apptest.ExpectBody(t, app, req, status, note)
			}
		})
	}
}

// A context that replaces Body is read through it, also for a coding the Body of DefaultCtx refuses.
func Test_Bind_BodyBytes_CustomCtx(t *testing.T) {
	t.Parallel()
	overriding := NewWithCustomCtx(func(app *App) CustomCtx { return &bodyOverrideCtx{DefaultCtx: *NewDefaultCtx(app)} })
	for _, coding := range []string{"", "snappy"} {
		t.Run("coding "+coding, func(t *testing.T) {
			t.Parallel()
			c := apptest.Ctx(t, overriding)
			c.Request().SetBody([]byte(`{"name":"sent"}`))
			c.Request().Header.Set(HeaderContentEncoding, coding)
			body, err := c.Bind().BodyBytes()
			require.NoError(t, err)
			require.JSONEq(t, `{"name":"override"}`, string(body))
		})
	}
}
