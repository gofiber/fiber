package idempotency

import (
	"crypto/sha256"
	"hash"
	"sync"

	"github.com/gofiber/utils/v2"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
)

// digester is a SHA-256 hash with room for its sum, pooled so a fingerprint costs no allocation.
type digester struct {
	h   hash.Hash
	sum [sha256.Size]byte
}

var digesterPool = sync.Pool{New: func() any { return &digester{h: sha256.New()} }}

// nul separates the parts of a digest: neither a method nor a request target holds one.
var nul = []byte{0}

// querySep joins the path and the query, which a path cannot hold.
var querySep = []byte{'?'}

// requestDigest returns the SHA-256 digest of the request c makes, as the handler sees it: its method, the
// path it is routed by, its query, and payload, the bytes Config.Fingerprint returned for it. The method and
// the target are covered so that a key reused on another route or with another query is told apart from a
// retry as well. c.Path() keeps /a%2Fb apart from /a/b where Fiber routes them apart. The query is the one the
// client spelled, which c.OriginalURL() shows, unless middleware before this one changed its arguments: then
// it is those arguments as the handler reads them.
func requestDigest(c fiber.Ctx, payload []byte) [sha256.Size]byte {
	d, ok := digesterPool.Get().(*digester)
	if !ok {
		d = &digester{h: sha256.New()}
	}
	d.h.Reset()
	_, _ = d.h.Write(utils.UnsafeBytes(c.Method()))   //nolint:errcheck // hash.Hash.Write for std hashes never errors
	_, _ = d.h.Write(nul)                             //nolint:errcheck // hash.Hash.Write for std hashes never errors
	_, _ = d.h.Write(utils.UnsafeBytes(c.Path()))     //nolint:errcheck // hash.Hash.Write for std hashes never errors
	_, _ = d.h.Write(querySep)                        //nolint:errcheck // hash.Hash.Write for std hashes never errors
	_, _ = d.h.Write(wiretarget.QueryOf(c.Request())) //nolint:errcheck // hash.Hash.Write for std hashes never errors
	_, _ = d.h.Write(nul)                             //nolint:errcheck // hash.Hash.Write for std hashes never errors
	_, _ = d.h.Write(payload)                         //nolint:errcheck // hash.Hash.Write for std hashes never errors
	sum := [sha256.Size]byte(d.h.Sum(d.sum[:0]))
	digesterPool.Put(d)
	return sum
}
