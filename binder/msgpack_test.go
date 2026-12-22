package binder

import (
	"strings"
	"testing"

	"github.com/shamaton/msgpack/v3"
	"github.com/stretchr/testify/require"
)

func Test_Msgpack_Binding_Bind(t *testing.T) {
	t.Parallel()
	b := &MsgPackBinding{MsgPackDecoder: msgpack.Unmarshal}
	require.Equal(t, "msgpack", b.Name())

	type Post struct {
		Title string `msgpack:"title"`
	}

	type User struct {
		Name  string `msgpack:"name"`
		Posts []Post `msgpack:"posts"`
		Age   int    `msgpack:"age"`
	}
	var user User

	// Prepare msgpack data
	input := map[string]any{
		"name":  "john",
		"age":   42,
		"posts": []map[string]any{{"title": "post1"}, {"title": "post2"}, {"title": "post3"}},
	}
	data, err := msgpack.Marshal(input)
	require.NoError(t, err)

	require.NoError(t, b.Bind(data, &user))
	posts := []Post{{Title: "post1"}, {Title: "post2"}, {Title: "post3"}}
	require.Equal(t, User{Name: "john", Age: 42, Posts: posts}, user)

	b.Reset()
	require.Nil(t, b.MsgPackDecoder)
}

// msgPackReachesDecoder reports whether the binder gives body to its decoder. A body it does not is an error.
func msgPackReachesDecoder(tb testing.TB, body string) bool {
	tb.Helper()
	reached := false
	b := &MsgPackBinding{MsgPackDecoder: func(got []byte, _ any) error {
		reached = true
		require.Equal(tb, body, string(got), "the decoder gets the body as it is")
		return nil
	}}
	err := b.Bind([]byte(body), new(any))
	require.Equal(tb, reached, err == nil, "%v", err)
	return reached
}

// Test_Msgpack_Binding_IncompleteValue pins that a body that ends before its value does is refused without the
// decoder, which may allocate what a length declares before it finds the data missing. A value of every format has the
// length the specification gives it: no prefix of it is enough, and an array that needs one more value is not complete.
func Test_Msgpack_Binding_IncompleteValue(t *testing.T) {
	t.Parallel()
	for name, value := range map[string]string{
		"positive fixint": "\x7f", "negative fixint": "\xe0", "nil": "\xc0", "false": "\xc2", "true": "\xc3",
		"fixmap": "\x82\x01\x02\x03\x04", "empty fixmap": "\x80", "fixarray": "\x92\x01\x02", "empty fixarray": "\x90",
		"fixstr": "\xa2ab", "empty fixstr": "\xa0",
		"bin 8": "\xc4\x02ab", "bin 16": "\xc5\x00\x02ab", "bin 32": "\xc6\x00\x00\x00\x02ab",
		"ext 8": "\xc7\x02\x05ab", "ext 16": "\xc8\x00\x02\x05ab", "ext 32": "\xc9\x00\x00\x00\x02\x05ab",
		"float 32": "\xca1234", "float 64": "\xcb12345678",
		"uint 8": "\xcc1", "uint 16": "\xcd12", "uint 32": "\xce1234", "uint 64": "\xcf12345678",
		"int 8": "\xd01", "int 16": "\xd112", "int 32": "\xd21234", "int 64": "\xd312345678",
		"fixext 1": "\xd4\x051", "fixext 2": "\xd5\x0512", "fixext 4": "\xd6\x051234",
		"fixext 8": "\xd7\x0512345678", "fixext 16": "\xd8\x051234567890123456",
		"str 8": "\xd9\x02ab", "str 16": "\xda\x00\x02ab", "str 32": "\xdb\x00\x00\x00\x02ab",
		"longest fixmap":      "\x8f" + strings.Repeat("\x01", 30),
		"longest fixarray":    "\x9f" + strings.Repeat("\x01", 15),
		"longest fixstr":      "\xbf" + strings.Repeat("a", 31),
		"str 16 of 256 bytes": "\xda\x01\x00" + strings.Repeat("a", 256),
		"array 16":            "\xdc\x00\x02\x01\x02", "array 32": "\xdd\x00\x00\x00\x02\x01\x02",
		"map 16": "\xde\x00\x01\x01\x02", "map 32": "\xdf\x00\x00\x00\x01\x01\x02",
		"nested": "\x82\xa1a\x93\x01\x90\x91\xc4\x01x\xa1b\x81\x01\x80",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.True(t, msgPackReachesDecoder(t, value))
			require.True(t, msgPackReachesDecoder(t, value+"\xdd\xff"), "what follows the value is left alone")
			require.True(t, msgPackReachesDecoder(t, "\x92"+value+"\x01"))
			require.False(t, msgPackReachesDecoder(t, "\x92"+value), "the array has one value of two")
			for n := 1; n < len(value); n++ {
				require.False(t, msgPackReachesDecoder(t, value[:n]), "%d of %d bytes", n, len(value))
			}
		})
	}
}

// Test_Msgpack_Binding_HostileBody pins the bodies of a few bytes that make a decoder allocate gigabytes or recurse
// until its stack overflows, either of which ends the process whatever recovers from a panic.
func Test_Msgpack_Binding_HostileBody(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body string
		reaches    bool
	}{
		{name: "array of 4294967295 values", body: "\xdd\xff\xff\xff\xff"},
		{name: "map of 4294967295 pairs", body: "\xdf\xff\xff\xff\xff"},
		{name: "string of 4294967295 bytes", body: "\xdb\xff\xff\xff\xff"},
		{name: "extension of 4294967295 bytes", body: "\xc9\xff\xff\xff\xff"},
		{name: "array in a field", body: "\x81\xa3ids\xdd\xff\xff\xff\xff"},
		{name: "byte that is never used", body: "\x92\xc1\x01"},
		{name: "arrays 10000 deep", body: strings.Repeat("\x91", 10_000) + "\x01", reaches: true},
		{name: "arrays 10001 deep", body: strings.Repeat("\x91", 10_001) + "\x01"},
		{name: "maps 10001 deep", body: strings.Repeat("\x81\x01", 10_001) + "\x01"},
		{name: "arrays side by side", body: "\xdc\xff\xff" + strings.Repeat("\x91\x01", 65_535), reaches: true},
		{name: "empty body, which a decoder may accept", body: "", reaches: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.reaches, msgPackReachesDecoder(t, tc.body))
		})
	}
}

// An array or a map without values is one level like any other.
func Test_Msgpack_Binding_DepthOfEmptyValues(t *testing.T) {
	t.Parallel()
	for name, empty := range map[string]string{
		"fixarray": "\x90", "array 16": "\xdc\x00\x00", "array 32": "\xdd\x00\x00\x00\x00",
		"fixmap": "\x80", "map 16": "\xde\x00\x00", "map 32": "\xdf\x00\x00\x00\x00",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.True(t, msgPackReachesDecoder(t, strings.Repeat("\x91", 9_999)+empty), "10000 deep")
			require.False(t, msgPackReachesDecoder(t, strings.Repeat("\x91", 10_000)+empty), "10001 deep")
		})
	}
}

func Benchmark_Msgpack_Binding_Bind(b *testing.B) {
	b.ReportAllocs()

	binder := &MsgPackBinding{MsgPackDecoder: msgpack.Unmarshal}

	type User struct {
		Name  string   `msgpack:"name"`
		Posts []string `msgpack:"posts"`
		Age   int      `msgpack:"age"`
	}

	var user User
	var err error
	for b.Loop() {
		// {"name":"john","age":42,"posts":[{"title":"post1"},{"title":"post2"},{"title":"post3"}]}
		err = binder.Bind([]byte{
			0x83, 0xa4, 0x6e, 0x61, 0x6d, 0x65, 0xa4, 0x6a, 0x6f, 0x68, 0x6e, 0xa3, 0x61, 0x67, 0x65, 0x2a,
			0xa5, 0x70, 0x6f, 0x73, 0x74, 0x73, 0x93, 0xa5, 0x70, 0x6f, 0x73, 0x74, 0x31, 0xa5, 0x70, 0x6f,
			0x73, 0x74, 0x32, 0xa5, 0x70, 0x6f, 0x73, 0x74, 0x33,
		},
			&user)
	}

	requireJohn42(b, err, user.Name, user.Age, user.Posts)
}
