package filecompress

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// The copies that were asked for the longest time ago make room for new ones, and what is kept stays within the limit.
func Test_Copies_Limit(t *testing.T) {
	t.Parallel()
	const room, size = 3, 1000
	path := func(i int) string { return fmt.Sprintf("/%03d", i) }
	kept := newCopies(room * (entryCost + size + len(path(0))))

	for i := range 100 {
		first := kept.entry(key{path: path(0)}) // asked for again and again
		if i == 0 {
			kept.keep(first, &version{content: content{body: &body{data: make([]byte, size)}}})
			continue
		}
		require.NotNil(t, first.version.Load(), "dropped at %d", i)
		kept.keep(kept.entry(key{path: path(i)}), &version{content: content{body: &body{data: make([]byte, size)}}})
		require.LessOrEqual(t, kept.size, kept.limit)
		require.Len(t, kept.entries, min(i+1, room))
		require.Equal(t, len(kept.entries), kept.order.Len())
	}
	require.NotNil(t, kept.entry(key{path: path(98)}).version.Load())
	require.Nil(t, kept.entry(key{path: path(97)}).version.Load(), "dropped, and here again without a copy")
}

// An entry without a copy takes room as well, so that asking for ever more names cannot fill the memory.
func Test_Copies_LimitWithoutCopies(t *testing.T) {
	t.Parallel()
	kept := newCopies(10 * entryCost)
	for i := range 1000 {
		kept.entry(key{path: fmt.Sprintf("/%d", i)})
		require.LessOrEqual(t, kept.size, kept.limit)
	}
	require.Len(t, kept.entries, 9)
}

// An entry that was dropped while its file was compressed is not counted, and one that shrinks gives its room back.
func Test_Copies_Size(t *testing.T) {
	t.Parallel()
	kept := newCopies(2 * entryCost)
	dropped := kept.entry(key{path: "/a"})
	kept.entry(key{path: "/b"})
	kept.entry(key{path: "/c"})
	size := kept.size
	kept.keep(dropped, &version{content: content{body: &body{data: make([]byte, 10)}}})
	require.Equal(t, size, kept.size)
	require.Len(t, dropped.version.Load().body.data, 10, "for the requests that wait for it")

	kept = newCopies(maxKept)
	e := kept.entry(key{path: "/a"})
	empty := kept.size
	kept.keep(e, &version{content: content{body: &body{data: make([]byte, 1000)}}})
	require.Equal(t, empty+1000, kept.size)
	kept.keep(e, &version{})
	require.Equal(t, empty, kept.size)
}

// While a file is compressed, every other entry may be asked for. The copy is then the one to go if there is no room.
func Test_Copies_LimitForOldestEntry(t *testing.T) {
	t.Parallel()
	const size = 1000
	kept := newCopies(2*entryCost + size)
	oldest := kept.entry(key{path: "/a"})
	kept.entry(key{path: "/b"})
	kept.keep(oldest, &version{content: content{body: &body{data: make([]byte, size)}}})
	require.LessOrEqual(t, kept.size, kept.limit)
	require.Len(t, oldest.version.Load().body.data, size, "for the requests that wait for it")
}

// The copy of a file server that serves one request takes room while it is sent, as one that was dropped does.
func Test_Copies_Own(t *testing.T) {
	t.Parallel()
	c := newCopies(maxKept)
	own := c.own()
	copied := &body{data: make([]byte, 100)}
	own.keep(own.entry(key{path: "/page.html"}), &version{content: content{body: copied}})
	require.Empty(t, c.entries)
	require.Zero(t, c.size)
	first, second := own.send(copied), own.send(copied)
	require.True(t, SendsCopy(first))
	require.False(t, SendsCopy(strings.NewReader("copy")))
	require.NoError(t, first.Close())
	require.NoError(t, first.Close(), "a second time")
	require.Equal(t, 100, c.size)
	require.Equal(t, int64(100), c.busy.Load())
	require.NoError(t, second.Close())
	require.Zero(t, c.size)
	require.Zero(t, c.busy.Load())
}

// An entry whose copy is sent makes no room: the next one does, and without any the new copy is neither kept nor sent.
func Test_Copies_LimitWhileSent(t *testing.T) {
	t.Parallel()
	const size = 1000
	kept := newCopies(2 * (entryCost + size + len("/a")))
	add := func(path string) *body {
		b := &body{data: make([]byte, size)}
		kept.keep(kept.entry(key{path: path}), &version{content: content{body: b}})
		require.LessOrEqual(t, kept.size, kept.limit)
		return b
	}
	isKept := func(b *body) bool { return b.uses.Load() >= byEntry }
	a := add("/a")
	sendingA := kept.send(a)
	add("/b")
	c := add("/c")
	require.Len(t, kept.entries, 2)
	require.True(t, isKept(a))
	require.True(t, isKept(c), "in place of /b")

	sendingC := kept.send(c)
	d := add("/d")
	require.False(t, isKept(d))
	require.Nil(t, kept.send(d))
	kept.keep(kept.entry(key{path: "/a"}), &version{}) // /a changed, and is not worth compressing now
	require.False(t, isKept(a))
	require.Nil(t, kept.send(d), "the former copy is still sent")
	require.NoError(t, sendingA.Close())
	sendingD := kept.send(d)
	require.NotNil(t, sendingD)
	require.NoError(t, sendingC.Close())
	require.NoError(t, sendingD.Close())
	require.Zero(t, kept.busy.Load())
}

// Whatever requests do at once, only what is kept is counted in the end.
func Test_Copies_Concurrent(t *testing.T) {
	t.Parallel()
	const size = 1000
	kept := newCopies(3 * (entryCost + size + len("/0")))
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for n := range 2000 {
				e := kept.entry(key{path: fmt.Sprintf("/%d", (i+n)%5)})
				v := e.version.Load()
				if v == nil || n%7 == 0 { // the file is new, or changed
					v = &version{content: content{body: &body{data: make([]byte, size)}}}
					kept.keep(e, v)
				}
				if s := kept.send(v.body); s != nil {
					runtime.Gosched()
					assert.NoError(t, s.Close())
				}
			}
		})
	}
	wg.Wait()

	require.Zero(t, kept.busy.Load())
	counted := 0
	for k, e := range kept.entries {
		counted += entryCost + len(k.path)
		if e.body != nil {
			counted += size
			require.Equal(t, int64(byEntry), e.body.uses.Load())
		}
	}
	require.Equal(t, counted, kept.size)
}

// The key holds a copy of the path it is given, which lies in a buffer that the next request writes to.
func Test_Copies_KeyOwnsPath(t *testing.T) {
	t.Parallel()
	kept := newCopies(maxKept)
	path := []byte("/a.css")
	e := kept.entry(key{path: utils.UnsafeString(path)})
	copy(path, "/b.css")
	require.Equal(t, "/a.css", e.key.path)
	require.Same(t, e, kept.entry(key{path: "/a.css"}))
	require.NotSame(t, e, kept.entry(key{path: "/b.css"}))
	require.NotSame(t, e, kept.entry(key{path: "/a.css", server: 1}))
	require.NotSame(t, e, kept.entry(key{path: "/a.css", encoding: 1}))
}

func Test_Version_Current(t *testing.T) {
	t.Parallel()
	const date = "Thu, 02 Jan 2020 03:04:05 GMT"
	header := &fasthttp.ResponseHeader{}
	header.Set(fasthttp.HeaderLastModified, date)
	header.SetContentLength(10)
	since := time.Now()

	for _, tc := range []struct {
		version *version
		name    string
		want    bool
	}{
		{name: "none"},
		{name: "checked after", version: &version{checked: since.Add(1), date: date, length: 10}, want: true},
		{name: "checked at that time", version: &version{checked: since, date: date, length: 10}},
		{name: "checked before", version: &version{checked: since.Add(-1), date: date, length: 10}},
		{name: "another date", version: &version{checked: since.Add(1), length: 10}},
		{name: "another length", version: &version{checked: since.Add(1), date: date, length: 11}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, tc.version.current(header, since))
		})
	}
}

// A file is only taken for the one that was read without reading it again if nothing about it can have changed since.
func Test_Content_Unchanged(t *testing.T) {
	t.Parallel()
	root, read := testRoot(t, map[string]string{"page.html": "", "other.html": ""}), time.Now()
	dated := func(name string, date time.Time) fs.FileInfo {
		file := filepath.Join(root, name)
		require.NoError(t, os.Chtimes(file, date, date))
		info, err := os.Stat(file)
		require.NoError(t, err)
		return info
	}
	written := read.Add(-time.Hour)
	page, other, newer := dated("page.html", written), dated("other.html", written), dated("page.html", written.Add(time.Second))
	settling, later := dated("page.html", read.Add(-settled/2)), dated("page.html", read.Add(time.Hour))

	for _, tc := range []struct {
		was, info fs.FileInfo
		name      string
		since     time.Duration // the file was read
		want      bool
	}{
		{name: "as it was read", was: page, info: page, want: true},
		{name: "read just now", was: page, info: page, since: trusted - 1, want: true},
		{name: "read a while ago", was: page, info: page, since: trusted},
		{name: "another file of that date", was: page, info: other},
		{name: "another date", was: page, info: newer},
		{name: "written just before", was: settling, info: settling},
		{name: "written after", was: later, info: later},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &content{info: tc.was, read: read}
			require.Equal(t, tc.want, c.unchanged(tc.info, read.Add(tc.since)))
		})
	}
}
