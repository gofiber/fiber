package filecompress

import (
	"bytes"
	"container/list"
	"io"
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
	body    *body // of version, as far as it is counted, under the lock of room
	key     key
	mu      sync.Mutex // held by the request that reads the file, which the others wait for
}

// body is a compressed copy.
type body struct {
	data []byte
	// uses is the number of responses that send it, and byEntry more while an entry keeps it. Only then does it change
	// without the lock of room, by the responses: most send a copy that is kept, and all files share the lock.
	uses atomic.Int64
}

// byEntry is more than there are ever responses.
const byEntry = 1 << 32

// addWhileKept adds n to the uses of b and returns them, unless no entry keeps it.
func (b *body) addWhileKept(n int64) (uses int64, ok bool) { //nolint:nonamedreturns // gocritic's unnamedResult asks for names
	for uses = b.uses.Load(); uses >= byEntry; uses = b.uses.Load() {
		if b.uses.CompareAndSwap(uses, uses+n) {
			return uses + n, true
		}
	}
	return uses, false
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
	body *body       // the compressed copy, or nil for a file that goes out as it is stored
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

// copies are those of the file servers that share room.
type copies struct {
	*room
	single bool // the file server serves one request: no other finds its entries, so none is kept
}

// room keeps entries within a limit on the memory they take: past it, the one that was asked for the longest time
// ago is dropped first. A copy takes its part until it is neither kept nor sent any more, so none that a response
// still sends, which a client that reads slowly draws out, can make room for another one.
type room struct {
	entries map[key]*entry
	order   *list.List   // of the entries, the last one asked for in front
	busy    atomic.Int64 // the length of the files that are in memory to be compressed, and of the copies that are sent
	size    int
	limit   int // of size, and of busy for one more file to be compressed: a copy that is kept can always be sent
	mu      sync.Mutex
}

func newCopies(limit int) *copies {
	return &copies{room: &room{entries: make(map[key]*entry), order: list.New(), limit: limit}}
}

// own returns copies for a file server whose copies no other request finds: they take their room among those of c only
// while they are sent.
func (c *copies) own() *copies { return &copies{room: c.room, single: true} }

// entry returns the entry of k, a new one if there is none. The path of k is copied if it is kept.
func (c *copies) entry(k key) *entry {
	if c.single {
		return &entry{key: k}
	}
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
	c.size += entryCost + len(k.path)
	c.fit()
	return e
}

// keep makes v the version of e, which the requests that hold e get even if it was dropped in the meantime.
func (r *room) keep(e *entry, v *version) {
	e.version.Store(v)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries[e.key] == e && v.body != e.body {
		r.count(e, v.body)
		r.fit()
	}
}

// count makes b the copy that e keeps, nil for none.
func (r *room) count(e *entry, b *body) {
	if old := e.body; old != nil && old.uses.Add(-byEntry) == 0 {
		r.size -= len(old.data)
	}
	e.body = b
	if b != nil && b.uses.Add(byEntry) == byEntry {
		r.size += len(b.data)
	}
}

// fit drops entries until the rest fits, and reports whether it does. One of them can be a new one, if all others were
// asked for while its file was read, or are sent.
func (r *room) fit() bool {
	for at := r.order.Back(); at != nil && r.size > r.limit; {
		last, ok := at.Value.(*entry)
		at = at.Prev()
		if ok && (last.body == nil || last.body.uses.Load() == byEntry) {
			r.count(last, nil)
			r.order.Remove(last.element)
			delete(r.entries, last.key)
			r.size -= entryCost + len(last.key.path)
		}
	}
	return r.size <= r.limit
}

// sending is the body of a response that sends a copy.
type sending struct {
	room *room
	body *body // nil once it is closed
	bytes.Reader
}

// SendsCopy reports whether stream is the body of a response that sends a copy. Reading it does not have to wait.
func SendsCopy(stream io.Reader) bool {
	_, ok := stream.(*sending)
	return ok
}

// send returns the body of a response that sends b, or nil if b was dropped and there is no room for it any more.
func (r *room) send(b *body) *sending {
	uses, ok := b.addWhileKept(1)
	if !ok {
		r.mu.Lock()
		defer r.mu.Unlock()
		if b.uses.Load() == 0 {
			r.size += len(b.data)
			if !r.fit() {
				r.size -= len(b.data)
				return nil
			}
		}
		uses = b.uses.Add(1)
	}
	if uses%byEntry == 1 {
		r.busy.Add(int64(len(b.data)))
	}
	s := &sending{room: r, body: b}
	s.Reset(b.data)
	return s
}

// Close gives the room of the copy back, unless something else still uses it.
func (s *sending) Close() error {
	b := s.body
	if b == nil {
		return nil
	}
	s.body = nil
	uses, ok := b.addWhileKept(-1)
	if !ok {
		s.room.mu.Lock()
		defer s.room.mu.Unlock()
		if uses = b.uses.Add(-1); uses == 0 {
			s.room.size -= len(b.data)
		}
	}
	if uses%byEntry == 0 {
		s.room.busy.Add(-int64(len(b.data)))
	}
	return nil
}
