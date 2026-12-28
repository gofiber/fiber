package binder

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// Test_FormBinder_Bind_MixedCaseContentType covers callers that drive the
// binder directly, which do not go through Fiber's header normalization. Media
// types and parameter names are case-insensitive (RFC 9110 Sections 8.3.1 and
// 5.6.6), but fasthttp's PostArgs and MultipartForm match them case-sensitively
// — so the binder has to fold them before handing the request over.
func Test_FormBinder_Bind_MixedCaseContentType(t *testing.T) {
	t.Parallel()
	type User struct {
		Name string `form:"name"`
	}

	tests := []struct {
		name        string
		contentType string
		body        string
	}{
		{name: "urlencoded", contentType: "Application/X-WWW-Form-Urlencoded", body: "name=john"},
		{
			// The boundary parameter *name* is folded, its value is not.
			name:        "multipart",
			contentType: `Multipart/Form-Data; BOUNDARY=AbC`,
			body:        "--AbC\r\nContent-Disposition: form-data; name=\"name\"\r\n\r\njohn\r\n--AbC--\r\n",
		},
		{
			name:        "multipart with a tab before the parameters",
			contentType: "multipart/form-data\t; boundary=AbC",
			body:        "--AbC\r\nContent-Disposition: form-data; name=\"name\"\r\n\r\njohn\r\n--AbC--\r\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := acquireRequest(t)
			req.Header.SetMethod("POST")
			req.Header.SetContentType(tc.contentType)
			req.SetBodyString(tc.body)

			var user User
			require.NoError(t, (&FormBinding{}).Bind(req, &user))
			require.Equal(t, "john", user.Name)
		})
	}
}

func Test_ReleaseBindData(t *testing.T) {
	t.Parallel()
	small := acquireBindDataMode(bindMap)
	small.add("name", "john")
	releaseBindData(small)

	reused := acquireBindDataMode(bindMap)
	require.Empty(t, reused.values)
	releaseBindData(reused)

	pairs := acquireBindDataMode(bindPairs)
	pairs.add("name", "john")
	require.Equal(t, []string{"name"}, pairs.keys)
	require.Equal(t, []string{"john"}, pairs.pairValues)
	// Checked on reset rather than after release: once pairs is back in the
	// pool, a parallel test may take it and write the same array.
	keys := pairs.keys
	pairs.reset()
	require.Empty(t, keys[:1][0], "release must drop the strings the pairs held")
	releaseBindData(pairs)

	multi := &bindData{}
	multi.names = sortedKeys(multi.names, map[string]int{"b": 0, "a": 0, "c": 0})
	multi.names = sortedKeys(multi.names, map[string]int{"z": 0})
	require.Equal(t, []string{"z"}, multi.names)
	names := multi.names
	multi.reset()
	require.Equal(t, []string{"", "", ""}, names[:3], "reset must drop the names a longer list held")

	large := &bindData{values: make(map[string][]string, maxPoolableDataMapSize+1), mode: bindMap}
	for i := range maxPoolableDataMapSize + 1 {
		large.add(strings.Repeat("a", i+1), "value")
	}
	firstKey := "a"

	require.Len(t, large.values, maxPoolableDataMapSize+1)
	require.Equal(t, []string{"value"}, large.values[firstKey])

	releaseBindData(large)
	// An oversized one is dropped rather than cleared for reuse.
	require.Equal(t, []string{"value"}, large.values[firstKey])

	after := acquireBindDataMode(bindMap)
	require.Empty(t, after.values)
	require.Empty(t, after.keys)
	releaseBindData(after)
}

// Test_AcquireBindData_ReservesPairs pins that a bind into a struct gets room
// for its pairs up front, so that a large one does not grow them by appending,
// and that a bind into a map, which keeps no pairs, gets none.
func Test_AcquireBindData_ReservesPairs(t *testing.T) {
	t.Parallel()
	type Demo struct {
		Name string `form:"name"`
	}
	const n = 4 * maxPoolablePairs
	pairs := acquireBindData(&Demo{}, n)
	require.Equal(t, bindPairs, pairs.mode)
	require.GreaterOrEqual(t, cap(pairs.keys), n)
	require.GreaterOrEqual(t, cap(pairs.pairValues), n)
	for range n {
		pairs.add("name", "john")
	}
	require.Len(t, pairs.keys, n)
	releaseBindData(pairs)

	m := acquireBindData(&map[string]string{}, n)
	require.Equal(t, bindLast, m.mode)
	require.Less(t, cap(m.keys), n)
	releaseBindData(m)
}

func Benchmark_FormBinder_Bind(b *testing.B) {
	b.ReportAllocs()

	binder := &FormBinding{EnableSplitting: true}

	var user benchUser

	req := newFormRequest(b, "name=john&age=42&posts=post1,post2,post3")

	var err error
	for b.Loop() {
		err = binder.Bind(req, &user)
	}

	requireJohn42(b, err, user.Name, user.Age, user.Posts)
}

func Test_FormBinder_BindMultipart(t *testing.T) {
	t.Parallel()
	b := &FormBinding{EnableSplitting: true}
	require.Equal(t, "form", b.Name())

	type Post struct {
		Title string `form:"title"`
	}

	type User struct {
		Avatar  *multipart.FileHeader   `form:"avatar"`
		Name    string                  `form:"name"`
		Names   []string                `form:"names"`
		Posts   []Post                  `form:"posts"`
		Avatars []*multipart.FileHeader `form:"avatars"`
		Age     int                     `form:"age"`
	}
	var user User

	req := newMultipartRequestWith(t, func(mw *multipart.Writer) {
		require.NoError(t, mw.WriteField("name", "john"))
		require.NoError(t, mw.WriteField("names", "john,eric"))
		require.NoError(t, mw.WriteField("names", "doe"))
		require.NoError(t, mw.WriteField("age", "42"))
		require.NoError(t, mw.WriteField("posts[0][title]", "post1"))
		require.NoError(t, mw.WriteField("posts[1][title]", "post2"))
		require.NoError(t, mw.WriteField("posts[2][title]", "post3"))

		writeFormFile(t, mw, "avatar", "avatar.txt", "avatar")
		writeFormFile(t, mw, "avatars", "avatar1.txt", "avatar1")
		writeFormFile(t, mw, "avatars", "avatar2.txt", "avatar2")
	})

	require.NoError(t, b.Bind(req, &user))
	require.Equal(t, "john", user.Name)
	require.Equal(t, 42, user.Age)
	require.Equal(t, []string{"john", "eric", "doe"}, user.Names)
	require.Equal(t, []Post{{Title: "post1"}, {Title: "post2"}, {Title: "post3"}}, user.Posts)

	require.NotNil(t, user.Avatar)
	requireFile(t, user.Avatar, "avatar.txt", "avatar")

	require.Len(t, user.Avatars, 2)
	requireFile(t, user.Avatars[0], "avatar1.txt", "avatar1")
	requireFile(t, user.Avatars[1], "avatar2.txt", "avatar2")
}

// Test_FormBinder_BindMultipart_KeysOfOneField pins that binds of one multipart form agree when several of its names
// address one field: the parts are filed in sorted name order, so the same one wins every time, and a slice of files
// takes the files of every name of its key.
func Test_FormBinder_BindMultipart_KeysOfOneField(t *testing.T) {
	t.Parallel()
	type profile struct {
		Avatar *multipart.FileHeader `form:"avatar"`
		Role   string                `form:"role"`
		Team   struct {
			Name string `form:"name"`
		} `form:"team"`
		User struct {
			Avatar *multipart.FileHeader   `form:"avatar"`
			Role   string                  `form:"role"`
			Docs   []*multipart.FileHeader `form:"docs"`
		} `form:"user"`
		Docs  []*multipart.FileHeader `form:"docs"`
		Items []struct {
			Name string `form:"name"`
		} `form:"items"`
	}
	req := newMultipartRequestWith(t, func(mw *multipart.Writer) {
		for _, field := range [][2]string{
			{"role", "member"},
			{"Role", "admin"},
			{"user[role]", "member"},
			{"user.role", "admin"},
			{"items[0][name]", "first"},
			{"items.00.name", "second"},
			// team[name] sorts last, but its key team.name is bound where team.name, which sorts first, is.
			{"team.name", "dot"},
			{"team[Name]", "upper"},
			{"team[name]", "bracket"},
		} {
			require.NoError(t, mw.WriteField(field[0], field[1]))
		}
		writeFormFile(t, mw, "avatar", "avatar.txt", "avatar")
		writeFormFile(t, mw, "Avatar", "other.txt", "other")
		writeFormFile(t, mw, "user[avatar]", "bracket.txt", "bracket")
		writeFormFile(t, mw, "user.avatar", "dot.txt", "dot")
		// user[Avatar] sorts last, but files go by their keys, and user.avatar sorts after user.Avatar.
		writeFormFile(t, mw, "user[Avatar]", "upper.txt", "upper")
		writeFormFile(t, mw, "docs", "a.txt", "a")
		writeFormFile(t, mw, "docs[]", "b.txt", "b")
		writeFormFile(t, mw, "user[docs]", "c.txt", "c")
		writeFormFile(t, mw, "user.docs", "d.txt", "d")
	})

	for range 50 {
		var p profile
		require.NoError(t, (&FormBinding{}).Bind(req, &p))
		require.Equal(t, "member", p.Role)
		require.Equal(t, "member", p.User.Role)
		require.Len(t, p.Items, 1)
		require.Equal(t, "first", p.Items[0].Name)
		require.Equal(t, "upper", p.Team.Name)
		requireFile(t, p.Avatar, "avatar.txt", "avatar")
		requireFile(t, p.User.Avatar, "dot.txt", "dot")
		require.Len(t, p.Docs, 2)
		requireFile(t, p.Docs[0], "a.txt", "a")
		requireFile(t, p.Docs[1], "b.txt", "b")
		require.Len(t, p.User.Docs, 2)
		requireFile(t, p.User.Docs[0], "d.txt", "d")
		requireFile(t, p.User.Docs[1], "c.txt", "c")
	}
}

// Test_FormBinder_BindMultipart_RequiredFile pins that the upload of a required file field satisfies it, though the
// text pairs are decoded apart from the files.
func Test_FormBinder_BindMultipart_RequiredFile(t *testing.T) {
	t.Parallel()
	type upload struct {
		Avatar *multipart.FileHeader `form:"avatar,required"`
		Name   string                `form:"name,required"`
	}
	var u upload
	require.NoError(t, (&FormBinding{}).Bind(newMultipartRequestWith(t, func(mw *multipart.Writer) {
		require.NoError(t, mw.WriteField("name", "john"))
		writeFormFile(t, mw, "avatar", "avatar.txt", "avatar")
	}), &u))
	requireFile(t, u.Avatar, "avatar.txt", "avatar")

	nameOnly := func(mw *multipart.Writer) { require.NoError(t, mw.WriteField("name", "john")) }
	require.Error(t, (&FormBinding{}).Bind(newMultipartRequestWith(t, nameOnly), &upload{}))

	fileOnly := func(mw *multipart.Writer) { writeFormFile(t, mw, "avatar", "avatar.txt", "avatar") }
	err := (&FormBinding{}).Bind(newMultipartRequestWith(t, fileOnly), &upload{})
	require.ErrorContains(t, err, "name is empty")
	require.NotContains(t, err.Error(), "avatar")

	// The file must not hide an empty required field of the pairs, here the later of two names.
	req := newMultipartRequestWith(t, func(mw *multipart.Writer) {
		require.NoError(t, mw.WriteField("Name", "john"))
		require.NoError(t, mw.WriteField("name", ""))
		writeFormFile(t, mw, "avatar", "avatar.txt", "avatar")
	})
	for range 50 {
		require.ErrorContains(t, (&FormBinding{}).Bind(req, &upload{}), "name is empty")
	}
}

type embeddedUpload struct {
	Avatar *multipart.FileHeader `form:"avatar"`
	Count  int                   `form:"count,default:7"`
}

// Test_FormBinder_BindMultipart_UnexportedEmbeddedPointer pins that a file reaches a field promoted through an
// unexported embedded pointer the caller set, which schema follows but cannot allocate, and that decoding the files
// leaves the other fields under it as the pairs decoded them.
func Test_FormBinder_BindMultipart_UnexportedEmbeddedPointer(t *testing.T) {
	t.Parallel()
	type elem struct{ *embeddedUpload }
	out := struct {
		*embeddedUpload
		Profile elem    `form:"profile"`
		Owner   *elem   `form:"owner"`
		Items   []elem  `form:"items"`
		Ptrs    []*elem `form:"ptrs"`
	}{embeddedUpload: &embeddedUpload{}}
	out.Profile.embeddedUpload = &embeddedUpload{}
	out.Owner = &elem{&embeddedUpload{}}
	out.Items = []elem{{&embeddedUpload{}}, {&embeddedUpload{}}}
	out.Ptrs = []*elem{{&embeddedUpload{}}}
	require.NoError(t, (&FormBinding{}).Bind(newMultipartRequestWith(t, func(mw *multipart.Writer) {
		require.NoError(t, mw.WriteField("count", "0"))
		writeFormFile(t, mw, "avatar", "avatar.txt", "avatar")
		writeFormFile(t, mw, "profile.avatar", "profile.txt", "profile")
		writeFormFile(t, mw, "owner.avatar", "owner.txt", "owner")
		writeFormFile(t, mw, "items.1.avatar", "item.txt", "item")
		writeFormFile(t, mw, "ptrs.0.avatar", "ptr.txt", "ptr")
	}), &out))
	requireFile(t, out.Avatar, "avatar.txt", "avatar")
	requireFile(t, out.Profile.Avatar, "profile.txt", "profile")
	requireFile(t, out.Owner.Avatar, "owner.txt", "owner")
	require.Nil(t, out.Items[0].Avatar)
	requireFile(t, out.Items[1].Avatar, "item.txt", "item")
	requireFile(t, out.Ptrs[0].Avatar, "ptr.txt", "ptr")

	countOnly := func(mw *multipart.Writer) { require.NoError(t, mw.WriteField("count", "0")) }
	pairsOnly := struct{ *embeddedUpload }{&embeddedUpload{}}
	require.NoError(t, (&FormBinding{}).Bind(newMultipartRequestWith(t, countOnly), &pairsOnly))
	require.Equal(t, pairsOnly.Count, out.Count)
}

func Test_FormBinder_BindMultipart_SliceCycle(t *testing.T) {
	t.Parallel()
	type node struct {
		*embeddedUpload
		Children []node `form:"children"`
	}
	children := []node{{embeddedUpload: &embeddedUpload{}}}
	children[0].Children = children
	out := node{embeddedUpload: &embeddedUpload{}, Children: children}
	require.NoError(t, (&FormBinding{}).Bind(newMultipartRequestWith(t, func(mw *multipart.Writer) {
		writeFormFile(t, mw, "avatar", "avatar.txt", "avatar")
		writeFormFile(t, mw, "children.0.avatar", "child.txt", "child")
	}), &out))
	requireFile(t, out.Avatar, "avatar.txt", "avatar")
	requireFile(t, out.Children[0].Avatar, "child.txt", "child")
}

func Test_FormBinder_BindMultipart_PointerIntoSlice(t *testing.T) {
	t.Parallel()
	type inner struct{ *embeddedUpload }
	type item struct {
		Primary inner  `form:"primary"`
		Alias   *inner `form:"alias"`
	}
	items := []item{{Primary: inner{&embeddedUpload{}}}}
	items[0].Alias = &items[0].Primary
	out := struct {
		Items []item `form:"items"`
	}{Items: items}
	require.NoError(t, (&FormBinding{}).Bind(newMultipartRequestWith(t, func(mw *multipart.Writer) {
		writeFormFile(t, mw, "items.0.alias.avatar", "alias.txt", "alias")
	}), &out))
	requireFile(t, out.Items[0].Alias.Avatar, "alias.txt", "alias")
}

// requireFile pins the name, content type and content of an uploaded file.
func requireFile(t *testing.T, fh *multipart.FileHeader, filename, content string) {
	t.Helper()

	require.Equal(t, filename, fh.Filename)
	require.Equal(t, "application/octet-stream", fh.Header.Get("Content-Type"))

	file, err := fh.Open()
	require.NoError(t, err)

	got, err := io.ReadAll(file)
	require.NoError(t, err)
	require.Equal(t, content, string(got))
}

// MaxDecompressedSize takes the place of MaxBodySize for a form that is sent compressed, unless it is 0.
func Test_FormBinder_BindMultipart_CompressedLimit(t *testing.T) {
	t.Parallel()
	name := strings.Repeat("a", 1024)
	for limits, want := range map[FormBinding]error{
		{MaxBodySize: 64}: fasthttp.ErrBodyTooLarge,
		{MaxBodySize: 4096, MaxDecompressedSize: 64}: fasthttp.ErrBodyTooLarge,
		{MaxBodySize: 64, MaxDecompressedSize: 4096}: nil,
		{MaxBodySize: 4096, MaxDecompressedSize: -1}: ErrFormContentEncoding,
	} {
		t.Run(fmt.Sprintf("%d and %d", limits.MaxBodySize, limits.MaxDecompressedSize), func(t *testing.T) {
			t.Parallel()
			req := newMultipartRequestWith(t, func(mw *multipart.Writer) { require.NoError(t, mw.WriteField("name", name)) })
			var compressed bytes.Buffer
			gz := gzip.NewWriter(&compressed)
			_, err := gz.Write(req.Body())
			require.NoError(t, err)
			require.NoError(t, gz.Close())
			req.Header.SetContentEncoding("gzip")
			req.SetBody(compressed.Bytes())

			var user struct {
				Name string `form:"name"`
			}
			require.ErrorIs(t, limits.Bind(req, &user), want)
			if want == nil {
				require.Equal(t, name, user.Name)
			}
		})
	}
}

// Test_FormBinder_Bind_StreamedBody pins how a body that is a stream of unknown
// length is bound under MaxBodySize: a form is read up to the limit, and
// anything else is not read at all.
func Test_FormBinder_Bind_StreamedBody(t *testing.T) {
	t.Parallel()
	const form = "application/x-www-form-urlencoded"
	over := "name=" + strings.Repeat("a", 1024)

	for _, tc := range []struct {
		wantErr     error
		name        string
		contentType string
		body        string
		wantName    string
		unread      int  // what the binder leaves of the stream
		stream      bool // whether the request still holds the stream
	}{
		{name: "a form within the limit", contentType: form, body: "name=john", wantName: "john"},
		{
			// The rest of the stream is not read.
			name: "a form over the limit", contentType: form, body: over,
			wantErr: fasthttp.ErrBodyTooLarge, unread: 5 + 1024 - 65, stream: true,
		},
		{
			name: "a body that is not a form", contentType: "application/octet-stream", body: over,
			unread: 5 + 1024, stream: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var user struct {
				Name string `form:"name"`
			}
			stream := strings.NewReader(tc.body)
			req := acquireRequest(t)
			req.Header.SetContentType(tc.contentType)
			req.SetBodyStream(stream, -1)

			err := (&FormBinding{MaxBodySize: 64}).Bind(req, &user)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantName, user.Name)
			require.Equal(t, tc.unread, stream.Len(), "what the binder left of the stream")
			require.Equal(t, tc.stream, req.IsBodyStream())
		})
	}
}

func Test_FormBinder_Bind_MapClearedBetweenRequests(t *testing.T) {
	t.Parallel()
	b := &FormBinding{}

	type payload struct {
		Name string `form:"name"`
		Age  int    `form:"age"`
	}

	var first payload
	require.NoError(t, b.Bind(newFormRequest(t, "name=john&age=21"), &first))
	require.Equal(t, "john", first.Name)
	require.Equal(t, 21, first.Age)

	var second payload
	require.NoError(t, b.Bind(newFormRequest(t, "age=42"), &second))
	require.Empty(t, second.Name)
	require.Equal(t, 42, second.Age)
}

func Test_FormBinder_BindMultipart_SameKeyTwice(t *testing.T) {
	t.Parallel()
	b := &FormBinding{EnableSplitting: true}

	type payload struct {
		Tags []string `form:"tags"`
	}

	req := newMultipartRequestWith(t, func(mw *multipart.Writer) {
		require.NoError(t, mw.WriteField("tags", "a"))
		require.NoError(t, mw.WriteField("tags", "b"))
		require.NoError(t, mw.WriteField("tags", "c"))
		require.NoError(t, mw.WriteField("tags[]", "d,e"))
	})

	var p payload
	require.NoError(t, b.Bind(req, &p))
	require.Equal(t, []string{"a", "b", "c", "d", "e"}, p.Tags)

	form, err := req.MultipartForm()
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b", "c"}, form.Value["tags"])
	require.Equal(t, []string{"d,e"}, form.Value["tags[]"])
}

func Test_FormBinder_BindMultipart_MapsClearedBetweenRequests(t *testing.T) {
	t.Parallel()
	b := &FormBinding{}

	type payload struct { // betteralign:ignore - test payload prioritizes readability over alignment
		Avatar *multipart.FileHeader `form:"avatar"`
		Name   string                `form:"name"`
		Age    int                   `form:"age"`
	}

	firstReq := newMultipartRequestWith(t, func(mw *multipart.Writer) {
		require.NoError(t, mw.WriteField("name", "john"))
		require.NoError(t, mw.WriteField("age", "21"))
		writeFormFile(t, mw, "avatar", "avatar.txt", "avatar-content")
	})

	var first payload
	require.NoError(t, b.Bind(firstReq, &first))
	require.Equal(t, "john", first.Name)
	require.Equal(t, 21, first.Age)
	require.NotNil(t, first.Avatar)
	require.Equal(t, "avatar.txt", first.Avatar.Filename)

	secondReq := newMultipartRequestWith(t, func(mw *multipart.Writer) {
		require.NoError(t, mw.WriteField("age", "42"))
	})

	var second payload
	require.NoError(t, b.Bind(secondReq, &second))
	require.Empty(t, second.Name)
	require.Equal(t, 42, second.Age)
	require.Nil(t, second.Avatar)
}

func Benchmark_FormBinder_BindMultipart(b *testing.B) {
	b.ReportAllocs()

	binder := &FormBinding{EnableSplitting: true}

	var user benchUser

	req := newMultipartRequestWith(b, func(mw *multipart.Writer) {
		require.NoError(b, mw.WriteField("name", "john"))
		require.NoError(b, mw.WriteField("age", "42"))
		require.NoError(b, mw.WriteField("posts", "post1"))
		require.NoError(b, mw.WriteField("posts", "post2"))
		require.NoError(b, mw.WriteField("posts", "post3"))
	})

	var err error
	for b.Loop() {
		err = binder.Bind(req, &user)
	}

	requireJohn42(b, err, user.Name, user.Age, user.Posts)
}

// A streamed multipart body that failed to parse is left partly read, and what follows must not bind as a form.
func Test_FormBinder_BindMultipart_StreamedFailureIsFinal(t *testing.T) {
	t.Parallel()
	// The multipart reader takes 4096 bytes at a time: a failed parse of a longer body stops inside it.
	const limit = 8 * 1024
	form := "--X\r\nContent-Disposition: form-data; name=\"role\"\r\n\r\nadmin\r\n--X--\r\n"

	for _, tc := range []struct {
		name, body string
		tooLarge   bool
	}{
		{name: "over the limit", body: "--X\r\nContent-Disposition: form-data; name=\"pad\"\r\n\r\n" + strings.Repeat("x", limit) + "\r\n" + form, tooLarge: true},
		{name: "malformed, within the limit", body: "--X\r\nno colon\r\n\r\n" + strings.Repeat("\r\n", 3000) + form},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := &fasthttp.Request{}
			req.Header.SetContentType("multipart/form-data; boundary=X")
			req.SetBodyStream(strings.NewReader(tc.body), len(tc.body))

			b := &FormBinding{MaxBodySize: limit}
			for range 2 {
				var out struct {
					Role string `form:"role"`
				}
				err := b.Bind(req, &out)
				require.Error(t, err)
				require.Equal(t, tc.tooLarge, errors.Is(err, fasthttp.ErrBodyTooLarge))
				require.Empty(t, out.Role)
			}
		})
	}
}
