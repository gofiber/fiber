package filecompress

import (
	"container/list"
	"io/fs"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/valyala/fasthttp"
)

const (
	// maxKept is how much memory the copies of all file servers in the process take at most.
	maxKept = 64 << 20

	// entryCost is about what an entry takes besides its path and its copy.
	entryCost = 640

	// trusted is how long a file that looks the same is not read again.
	trusted = time.Second

	// settled is how old the date of a file has to be for the next change to give it another one.
	settled = 2 * time.Second
)

// kept holds the copies of all file servers in the process.
var kept = newCopies(maxKept)

// key names a file in one encoding, the way a file server is asked for it.
type key struct {
	path     string
	suffix   string // under which the app may have a copy, which another app does not look for
	server   uint64 // 0 for one whose paths name a file whichever server is asked
	encoding int
}

// entry is a file in one encoding.
type entry struct {
	version atomic.Pointer[version]
	element *list.Element
	key     key
	cost    int        // what copies counts for it, under the lock of copies
	mu      sync.Mutex // held by the request that reads the file, which the others wait for
}

// version is a file as it was when a request last looked at it. The date and the length are the ones that the file
// server gave for it then, which are older if it has kept another file of that name open.
type version struct {
	checked time.Time // before that look
	date    string    // the Last-Modified
	content
	length int // of the file
}

// content is what a file held when it was read.
type content struct {
	read time.Time   // before that
	info fs.FileInfo // of the file
	body []byte      // the compressed copy, or nil for a file that goes out as it is stored
	sum  uint64      // of what the copy was made of
}

// lastModifiedKey is the name under which the file server files the date of a file; shared and never written.
var lastModifiedKey = []byte(fasthttp.HeaderLastModified)

// current reports whether v stands for the file that h describes without another look at it: a request looked after
// since, and the file server gives the same date and length. Those two do not tell everything, as a file can change
// twice within a second, and a build that gives every file the same date often changes one but not its length.
func (v *version) current(h *fasthttp.ResponseHeader, since time.Time) bool {
	return v != nil && v.checked.After(since) &&
		v.length == h.ContentLength() && v.date == string(h.PeekCanonical(lastModifiedKey))
}

// unchanged reports whether info describes the file that c was read from as it was then. That is not certain, as a file
// can be written without a sign of it, so this holds for a short time only, and not for a file that was written just
// before it was read: the date of the next change may be the same.
func (c *content) unchanged(info fs.FileInfo, now time.Time) bool {
	date := info.ModTime()
	return now.Sub(c.read) < trusted && c.read.Sub(date) > settled && date.Equal(c.info.ModTime()) && os.SameFile(info, c.info)
}

// copies keeps entries within a limit on the memory they take: past it, the one that was asked for the longest time
// ago is dropped first.
type copies struct {
	entries map[key]*entry
	order   *list.List    // of the entries, the last one asked for in front
	reading *atomic.Int64 // the length of the files that are in memory to be compressed
	size    int
	limit   int // of size, and of reading as well
	mu      sync.Mutex
}

func newCopies(limit int) *copies {
	return &copies{entries: make(map[key]*entry), order: list.New(), limit: limit, reading: new(atomic.Int64)}
}

// own returns copies for a file server whose copies no other request finds: they take no room among those of c, and
// only the files that are being compressed count together.
func (c *copies) own() *copies {
	own := newCopies(c.limit)
	own.reading = c.reading
	return own
}

// entry returns the entry of k, a new one if there is none. The path of k is copied if it is kept.
func (c *copies) entry(k key) *entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[k]
	if ok {
		c.order.MoveToFront(e.element)
		return e
	}
	k.path = strings.Clone(k.path)
	e = &entry{key: k}
	e.element = c.order.PushFront(e)
	c.entries[k] = e
	c.count(e, 0)
	return e
}

// keep makes v the version of e, which the requests that hold e get even if it was dropped in the meantime.
func (c *copies) keep(e *entry, v *version) {
	e.version.Store(v)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries[e.key] == e {
		c.count(e, len(v.body))
	}
}

// count accounts for e with a copy of the given length and drops entries until the rest fits. One of them can be e, if
// all others were asked for while its file was read.
func (c *copies) count(e *entry, length int) {
	cost := entryCost + len(e.key.path) + length
	c.size += cost - e.cost
	e.cost = cost
	for c.size > c.limit {
		last, ok := c.order.Back().Value.(*entry)
		if !ok {
			return
		}
		c.order.Remove(last.element)
		delete(c.entries, last.key)
		c.size -= last.cost
	}
}
