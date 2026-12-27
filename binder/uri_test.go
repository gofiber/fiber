package binder

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// uriKeys and uriVals are the route parameters the URI binder tests bind.
var (
	uriKeys = []string{"name", "age", "posts"}
	uriVals = []string{"john", "42", "post1,post2,post3"}
)

// uriLookup answers for a route parameter of uriKeys the way a router does.
func uriLookup(key string, _ ...string) string {
	for i, k := range uriKeys {
		if k == key {
			return uriVals[i]
		}
	}

	return ""
}

type uriUser struct {
	Name  string   `uri:"name"`
	Posts []string `uri:"posts"`
	Age   int      `uri:"age"`
}

func Test_URIBinding_Bind(t *testing.T) {
	t.Parallel()
	b := &URIBinding{}
	require.Equal(t, "uri", b.Name())

	var user uriUser

	require.NoError(t, b.Bind(uriKeys, uriLookup, &user))
	require.Equal(t, uriUser{Name: "john", Posts: []string{"post1,post2,post3"}, Age: 42}, user)

	b.Reset()
}

func Benchmark_URIBinding_Bind(b *testing.B) {
	b.ReportAllocs()

	binder := &URIBinding{}

	var user uriUser

	var err error
	for b.Loop() {
		err = binder.Bind(uriKeys, uriLookup, &user)
	}

	require.NoError(b, err)
	require.Equal(b, "john", user.Name)
	require.Equal(b, 42, user.Age)
	require.Equal(b, []string{"post1,post2,post3"}, user.Posts)
}

// UpperText decodes itself from one value, also as an embedded field.
type UpperText struct{ Text string }

func (u *UpperText) UnmarshalText(text []byte) error {
	u.Text = strings.ToUpper(string(text))
	return nil
}

func Test_URIBinding_Bind_WildcardAliases(t *testing.T) {
	t.Parallel()
	lookup := func(key string, _ ...string) string {
		switch key {
		case "*1", "*":
			return "docs/readme.md"
		case "+1", "+":
			return "a/b"
		}
		return ""
	}
	var out struct {
		Path  string `uri:"*"`
		Plus  string `uri:"+"`
		First string `uri:"*1"`
	}
	require.NoError(t, (&URIBinding{}).Bind([]string{"*1", "+1"}, lookup, &out))
	require.Equal(t, "docs/readme.md", out.Path)
	require.Equal(t, "a/b", out.Plus)
	require.Equal(t, "docs/readme.md", out.First)

	var whole struct {
		UpperText `uri:"*1"`
		Path      string `uri:"*"`
	}
	require.NoError(t, (&URIBinding{}).Bind([]string{"*1"}, lookup, &whole))
	require.Equal(t, UpperText{Text: "DOCS/README.MD"}, whole.UpperText, "an embedded field keeps its own name")
	require.Equal(t, "docs/readme.md", whole.Path)

	m := make(map[string]string)
	require.NoError(t, (&URIBinding{}).Bind([]string{"*1", "+1"}, lookup, &m))
	require.Equal(t, map[string]string{"*1": "docs/readme.md", "+1": "a/b"}, m)
}

// conventions:ignore parallel: SetParserDecoder replaces the decoders every parse in the process uses
func Test_URIBinding_Bind_WildcardAliases_StrictUnknownKeys(t *testing.T) {
	SetParserDecoder(ParserConfig{IgnoreUnknownKeys: false})
	defer SetParserDecoder(ParserConfig{IgnoreUnknownKeys: true, ZeroEmpty: true})
	lookup := func(key string, _ ...string) string {
		switch key {
		case "*1", "*":
			return "docs/readme.md"
		case "+1", "+":
			return "a/b"
		}
		return ""
	}
	// Only the name the destination actually uses may be submitted: the other
	// spelling is an unknown key under strict decoding.
	var canonical struct {
		Path string `uri:"*1"`
		Plus string `uri:"+1"`
	}
	require.NoError(t, (&URIBinding{}).Bind([]string{"*1", "+1"}, lookup, &canonical))
	require.Equal(t, "docs/readme.md", canonical.Path)
	require.Equal(t, "a/b", canonical.Plus)

	var alias struct {
		Path string `uri:"*"`
		Plus string `uri:"+"`
	}
	require.NoError(t, (&URIBinding{}).Bind([]string{"*1", "+1"}, lookup, &alias))
	require.Equal(t, "docs/readme.md", alias.Path)
	require.Equal(t, "a/b", alias.Plus)

	// A destination with neither name still gets the canonical name, so a
	// genuinely unknown parameter keeps being rejected.
	var neither struct {
		Name string `uri:"name"`
	}
	require.ErrorContains(t, (&URIBinding{}).Bind([]string{"*1"}, lookup, &neither), "*1")
}
