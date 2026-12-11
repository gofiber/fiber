package idempotency

import (
	"crypto/sha256"
	"hash"
	"sync"

	"github.com/gofiber/utils/v2"

	"github.com/gofiber/fiber/v3"
)

// digester is a SHA-256 hash with room for its sum, pooled so a fingerprint costs no allocation.
type digester struct {
	h   hash.Hash
	sum [sha256.Size]byte
}

var digesterPool = sync.Pool{New: func() any { return &digester{h: sha256.New()} }}

// nul separates the parts of a digest: neither a method nor a request target holds one.
var nul = []byte{0}

// requestDigest returns the SHA-256 digest of the request c makes: its method, its path and query, and
// payload, the bytes Config.Fingerprint returned for it. The method and the target are covered so that a
// key reused on another route or with another query is told apart from a retry as well.
func requestDigest(c fiber.Ctx, payload []byte) [sha256.Size]byte {
	d, ok := digesterPool.Get().(*digester)
	if !ok {
		d = &digester{h: sha256.New()}
	}
	d.h.Reset()
	_, _ = d.h.Write(utils.UnsafeBytes(c.Method()))  //nolint:errcheck // hash.Hash.Write for std hashes never errors
	_, _ = d.h.Write(nul)                            //nolint:errcheck // hash.Hash.Write for std hashes never errors
	_, _ = d.h.Write(c.Request().URI().RequestURI()) //nolint:errcheck // hash.Hash.Write for std hashes never errors
	_, _ = d.h.Write(nul)                            //nolint:errcheck // hash.Hash.Write for std hashes never errors
	_, _ = d.h.Write(payload)                        //nolint:errcheck // hash.Hash.Write for std hashes never errors
	sum := [sha256.Size]byte(d.h.Sum(d.sum[:0]))
	digesterPool.Put(d)
	return sum
}
