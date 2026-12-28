package binder

import (
	"mime/multipart"
	"slices"
	"sync"

	"github.com/gofiber/fiber/v3/internal/bodystream"
	"github.com/gofiber/fiber/v3/internal/mediatype"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

const MIMEMultipartForm string = "multipart/form-data"

var (
	bindDataPool = sync.Pool{
		New: func() any {
			return &bindData{values: make(map[string][]string, 8)}
		},
	}
	formFileMapPool = sync.Pool{
		New: func() any {
			return make(map[string][]*multipart.FileHeader)
		},
	}
)

// Keep oversized maps and pair slices out of the pool so a rare large bind
// doesn't get retained and reused across subsequent requests.
const (
	maxPoolableDataMapSize = 256
	maxPoolablePairs       = 1024
)

// FormBinding is the form binder for form request body.
type FormBinding struct {
	EnableSplitting bool
	MaxBodySize     int
	// MaxDecompressedSize takes the place of MaxBodySize for a multipart form that is sent compressed, unless it is 0.
	// If it is negative, such a form is refused.
	MaxDecompressedSize int
}

// Name returns the binding name.
func (*FormBinding) Name() string {
	return "form"
}

// Bind parses the request body and returns the result.
func (b *FormBinding) Bind(req *fasthttp.Request, out any) error {
	// Callers reaching the binder directly skip Fiber's normalization, and
	// comparing case-insensitively is not enough: PostArgs and MultipartForm match
	// the media type and "boundary=" case-sensitively. Guarded — the fold writes.
	if mediatype.IsForm(req.Header.ContentType()) {
		mediatype.NormalizeRequestContentType(&req.Header)
	}
	if !mediatype.FormCodingAgrees(&req.Header) {
		return ErrFormContentEncoding
	}

	// Handle multipart form. Media types are case-insensitive
	// (RFC 9110 Section 8.3.1), so compare accordingly.
	if utils.EqualFold(FilterFlags(utils.UnsafeString(req.Header.ContentType())), MIMEMultipartForm) {
		return b.bindMultipart(req, out)
	}

	// PostArgs drains a streamed urlencoded body whatever its size and never reads any other.
	if mediatype.ParsesPostArgs(req.Header.ContentType()) {
		if err := bodystream.Buffer(req, b.MaxBodySize); err != nil {
			return err
		}
	}

	args := req.PostArgs()
	data := acquireBindData(out, args.Len())
	defer releaseBindData(data)

	for key, val := range args.All() {
		k := utils.UnsafeString(key)
		v := utils.UnsafeString(val)
		if err := data.bind(b.Name(), out, k, v, b.EnableSplitting, true); err != nil {
			return err
		}
	}

	return data.parse(b.Name(), out)
}

// bindMultipart parses the request body and returns the result.
func (b *FormBinding) bindMultipart(req *fasthttp.Request, out any) error {
	limit := b.MaxBodySize
	if b.MaxDecompressedSize != 0 && mediatype.IsCompressedForm(&req.Header) {
		limit = b.MaxDecompressedSize
		if limit < 0 {
			return ErrFormContentEncoding
		}
	}
	multipartForm, err := bodystream.MultipartForm(req, limit)
	if err != nil {
		return err
	}

	data := acquireBindDataMode(bindModeFor(out))
	defer releaseBindData(data)

	// The parts come in maps, so they are filed in sorted name order: of the names that give one field, the same one
	// wins on every bind.
	data.names = sortedKeys(data.names, multipartForm.Value)
	for _, name := range data.names {
		if err := data.bindAll(b.Name(), out, name, multipartForm.Value[name], b.EnableSplitting, true); err != nil {
			return err
		}
	}

	files := acquireFileHeaderMap()
	defer releaseFileHeaderMap(files)

	data.names = sortedKeys(data.names, multipartForm.File)
	for _, name := range data.names {
		if err := bindFiles(files, name, multipartForm.File[name]); err != nil {
			return err
		}
	}

	switch data.mode {
	case bindPairs:
		return parseValuesToStruct(b.Name(), out, data.keys, data.pairValues, files)
	case bindLast:
		// A map[string]string keeps no files: parseToMap ignores them too.
		return data.parse(b.Name(), out)
	default:
		return parse(b.Name(), out, data.values, files)
	}
}

// sortedKeys returns the keys of m sorted, in dst's array.
func sortedKeys[V any](dst []string, m map[string]V) []string {
	// A shorter list would leave the old keys past its end, out of reach of reset.
	clear(dst)
	dst = dst[:0]
	for key := range m {
		dst = append(dst, key)
	}
	slices.Sort(dst)
	return dst
}

// Reset resets the FormBinding binder.
func (b *FormBinding) Reset() {
	b.EnableSplitting = false
	b.MaxBodySize = 0
	b.MaxDecompressedSize = 0
}

// acquireBindData returns a pooled bindData for a bind into out of n pairs,
// 0 when the count is not known up front. A bind into a struct keeps its
// pairs in two slices, which get room for n here, so that a large bind
// allocates them once rather than growing them by appending: splitting can
// file more pairs than n, and append makes room for those.
func acquireBindData(out any, n int) *bindData {
	d := acquireBindDataMode(bindModeFor(out))
	if d.mode == bindPairs && n > cap(d.keys) {
		d.keys = make([]string, 0, n)
		d.pairValues = make([]string, 0, n)
	}
	return d
}

// acquireBindDataMode returns a pooled bindData that keeps its values as mode
// says.
func acquireBindDataMode(mode bindMode) *bindData {
	d, ok := bindDataPool.Get().(*bindData)
	if !ok {
		d = &bindData{values: make(map[string][]string, 8)}
	}
	if mode == bindLast && d.last == nil {
		d.last = make(map[string]string, 8)
	}
	d.mode = mode
	return d
}

func releaseBindData(d *bindData) {
	if len(d.values) > maxPoolableDataMapSize || len(d.last) > maxPoolableDataMapSize ||
		len(d.seen) > maxPoolableDataMapSize || cap(d.keys) > maxPoolablePairs || cap(d.names) > maxPoolablePairs {
		return
	}

	d.reset()
	bindDataPool.Put(d)
}

// reset empties d for another bind, dropping the strings it held so they do
// not keep request memory alive while d sits in the pool.
func (d *bindData) reset() {
	clearDataMap(d.values)
	// A map in use for another mode is empty, and clear would still call
	// into the runtime for it.
	if len(d.last) > 0 {
		clear(d.last)
	}
	if len(d.seen) > 0 {
		clear(d.seen)
	}
	clear(d.few[:d.nFew])
	d.nFew = 0
	clear(d.keys)
	clear(d.pairValues)
	clear(d.names)
	d.keys, d.pairValues, d.names = d.keys[:0], d.pairValues[:0], d.names[:0]
}

func acquireFileHeaderMap() map[string][]*multipart.FileHeader {
	m, ok := formFileMapPool.Get().(map[string][]*multipart.FileHeader)
	if !ok {
		m = make(map[string][]*multipart.FileHeader)
	}
	return m
}

func releaseFileHeaderMap(m map[string][]*multipart.FileHeader) {
	if len(m) > maxPoolableDataMapSize {
		return
	}

	clearFileHeaderMap(m)
	formFileMapPool.Put(m)
}

func clearDataMap(m map[string][]string) {
	clear(m)
}

func clearFileHeaderMap(m map[string][]*multipart.FileHeader) {
	clear(m)
}
