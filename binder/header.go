package binder

import (
	"slices"

	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
	"github.com/valyala/fasthttp"
)

// HeaderBinding is the binder implementation used to populate values from HTTP headers.
type HeaderBinding struct {
	EnableSplitting bool
}

// Name returns the binding name.
func (*HeaderBinding) Name() string {
	return bindingHeader
}

// Bind parses the request header and returns the result.
func (b *HeaderBinding) Bind(req *fasthttp.Request, out any) error {
	data := acquireBindData(out, 0)
	defer releaseBindData(data)

	for key, val := range req.Header.All() {
		k := utils.UnsafeString(key)
		if throughEmbedded(out, k, b.Name()) {
			continue
		}
		v := utils.UnsafeString(fieldname.Retain(key, val))
		if err := data.bind(b.Name(), out, k, v, b.EnableSplitting, false); err != nil {
			return err
		}
	}

	data.uniteLines()
	return data.parse(b.Name(), out)
}

// uniteLines files the lines of one header under the name of its first line. schema takes names that differ in case for
// separate keys, of which the last one replaces the others. A map keeps the names as sent.
func (d *bindData) uniteLines() {
	if d.mode != bindPairs || !slices.ContainsFunc(d.keys, func(key string) bool { return !fieldname.IsCanonical(key) }) {
		return
	}
	names := make(map[string]string, len(d.keys))
	for i, key := range d.keys {
		lower := utilsstrings.ToLower(key)
		if name, ok := names[lower]; ok {
			d.keys[i] = name
		} else {
			names[lower] = key
		}
	}
}

// Reset resets the HeaderBinding binder.
func (b *HeaderBinding) Reset() {
	b.EnableSplitting = false
}
