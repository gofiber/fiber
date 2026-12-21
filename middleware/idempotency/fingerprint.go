package idempotency

import (
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"sync"

	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
)

// digester is a SHA-256 hash with room for its sum and for a length, pooled so a fingerprint costs no allocation.
type digester struct {
	h      hash.Hash
	sum    [sha256.Size]byte
	lenBuf [binary.MaxVarintLen64]byte
}

var digesterPool = sync.Pool{New: func() any { return &digester{h: sha256.New()} }}

// acquireDigester returns a digester from the pool with its hash reset.
func acquireDigester() *digester {
	d, ok := digesterPool.Get().(*digester)
	if !ok {
		d = &digester{h: sha256.New()}
	}
	d.h.Reset()
	return d
}

// part writes b to the hash after its length, so that no part can run into the next: a path decoded under
// UnescapePath may hold any byte.
func (d *digester) part(b []byte) {
	_, _ = d.h.Write(binary.AppendUvarint(d.lenBuf[:0], uint64(len(b)))) //nolint:errcheck // hash.Hash.Write for std hashes never errors
	_, _ = d.h.Write(b)                                                  //nolint:errcheck // hash.Hash.Write for std hashes never errors
}

// routeDigest returns the SHA-256 digest of what picks the route of c, which a stored response is replayed for: its
// method, its host and the path it is routed by. The host is c.Hostname() as a Domain route compares it, in lower
// case and without the trailing dot of a fully-qualified name, so two hosts that app.Domain gives handlers of their
// own for one path do not share a key. The path is c.Path() as requestDigest reads it, the one the request is
// routed by: an escaped letter or a dot segment is resolved, and /a%2Fb stays apart from /a/b unless UnescapePath
// decodes it. A trailing slash or another letter case, which the router may ignore, makes another path.
func routeDigest(c fiber.Ctx) [sha256.Size]byte {
	d := acquireDigester()
	d.part(utils.UnsafeBytes(c.Method()))
	d.part(utils.UnsafeBytes(utilsstrings.ToLower(utils.TrimRight(c.Hostname(), '.'))))
	d.part(utils.UnsafeBytes(c.Path()))
	sum := [sha256.Size]byte(d.h.Sum(d.sum[:0]))
	digesterPool.Put(d)
	return sum
}

// requestDigest returns the SHA-256 digest of the request c makes, as the handler sees it: its method, the
// path it is routed by, its query, and payload, the bytes Config.Fingerprint returned for it. The method and
// the target are covered so that a key reused on another route or with another query is told apart from a
// retry as well. c.Path() keeps /a%2Fb apart from /a/b where Fiber routes them apart. The query is the one the
// client spelled, which c.OriginalURL() shows, unless middleware before this one changed its arguments: then
// it is those arguments as the handler reads them.
func requestDigest(c fiber.Ctx, payload []byte) [sha256.Size]byte {
	d := acquireDigester()
	d.part(utils.UnsafeBytes(c.Method()))
	d.part(utils.UnsafeBytes(c.Path()))
	d.part(wiretarget.QueryOf(c.Request()))
	d.part(payload)
	sum := [sha256.Size]byte(d.h.Sum(d.sum[:0]))
	digesterPool.Put(d)
	return sum
}
