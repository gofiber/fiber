// Package filecompress sends the files of fasthttp's file server compressed, for the static middleware and SendFile.
//
// fasthttp writes the compressed copy of a file on disk next to it, under the name of the file and a suffix, and sends
// whatever it finds under that name. There, a copy is a file of its own: a route that guards the file does not cover
// the name of the copy, the copy stays when the file is deleted, and a file that someone else put there is sent for the
// one it is named after. Here the file server sends the files as they are stored, and they are compressed in memory: a
// copy has no name, and only a request that the file server answers with the file gets it. Nothing is written to a
// directory that is served, and nothing is deleted there. All copies in the process share a limit on the memory they
// take, and so do the files that are being compressed. A file whose copy has no room goes out as it is stored.
//
// A copy that the app put next to a file itself, under a suffix it configured for that, is still sent, see siblings.
// Listings are compressed by fasthttp, which writes no copy of those.
package filecompress

import (
	"bytes"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"io/fs"
	"maps"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/filestream"
	"github.com/gofiber/fiber/v3/internal/fspath"
)

// The limits of fasthttp's own compression: a larger file goes out as it is stored, and so does one whose first
// sampleSize bytes do not get smaller than maxRatio of their size.
const (
	maxFile    = 8 << 20
	sampleSize = 4096
	maxRatio   = 0.8
)

// errBusy is the reason why a file is not compressed while others are, or their copies are sent, that take too much
// memory already.
var errBusy = errors.New("filecompress: too many files at once")

// encoding is a coding that files are sent in.
type encoding struct {
	compress func(dst, src []byte, level int) []byte
	name     string
	level    int
}

// encodings are the codings a file is sent in, the preferred one first, at the levels of fasthttp's file server.
var encodings = [...]encoding{
	{name: "br", compress: fasthttp.AppendBrotliBytesLevel, level: fasthttp.CompressDefaultCompression},
	{name: "zstd", compress: fasthttp.AppendZstdBytesLevel, level: fasthttp.CompressZstdDefault},
	{name: "gzip", compress: fasthttp.AppendGzipBytesLevel, level: fasthttp.CompressDefaultCompression},
}

// contentSeed is the seed of the sums that tell whether a file still holds what its copy was made of.
var contentSeed = maphash.MakeSeed()

// buffer holds a part of a file that is summed up. Buffers are used again, as files may be read for each request.
type buffer [32 << 10]byte

var buffers = sync.Pool{New: func() any { return new(buffer) }}

// servers counts the file servers, to tell the paths of one from those of another.
var servers atomic.Uint64

// server sends the files of a file server compressed.
type server struct {
	stored   fasthttp.RequestHandler  // sends a file as it is stored
	siblings fasthttp.RequestHandler  // sends the copy of a file that the app made, or a listing compressed; nil without either
	path     fasthttp.PathRewriteFunc // returns the path that both open
	disk     *disk
	copies   *copies
	suffixes [len(encodings)]string // of the copies that the app makes, empty for an encoding it configured none for
	made     []string               // the suffixes that are set in suffixes
	lifetime time.Duration          // for which the file server keeps a file open, 0 if it opens it for each request
	id       uint64
}

// Handler returns the request handler of the file server that files configures, which it takes over. With Compress
// set, a file is sent in the first of brotli, zstd and gzip that the client accepts, and CompressedFileSuffixes are
// the ones under which a copy that the app made is looked for. The caller says Vary: Accept-Encoding, which has to
// be on the answers that are not compressed as well. It also says whether the handler is reused: the copies of one that
// serves a single request go with it, unless their paths name the files for every file server.
func Handler(files *fasthttp.FS, reused bool) fasthttp.RequestHandler { //nolint:revive // reused is what the caller does
	copies := kept
	if !reused && files.FS != nil {
		copies = kept.own()
	}
	return newHandler(files, copies)
}

func newHandler(files *fasthttp.FS, copies *copies) fasthttp.RequestHandler {
	configured := files.CompressedFileSuffixes
	// The file server leaves the names with any suffix of the map out of its listings, those of former copies as well.
	files.CompressedFileSuffixes = make(map[string]string, len(configured)+len(fspath.CopySuffixes))
	maps.Copy(files.CompressedFileSuffixes, configured)
	for _, suffix := range fspath.CopySuffixes {
		files.CompressedFileSuffixes[suffix] = suffix
	}
	if !files.Compress {
		return files.NewRequestHandler()
	}

	// The suffixes under which former versions wrote their own copies, the defaults among them, are never looked up:
	// what lies under them was not put there by the app.
	s := &server{copies: copies, path: files.PathRewrite}
	for i := range encodings {
		if suffix := configured[encodings[i].name]; suffix != "" && !fspath.CompressedCopy([]byte(suffix)) {
			s.suffixes[i] = suffix
			s.made = append(s.made, suffix)
		}
	}

	s.disk = newDisk(files)
	if s.path == nil {
		s.path = (*fasthttp.RequestCtx).Path
	}
	if files.Root != "" || files.FS != nil {
		s.id = servers.Add(1)
	}
	if !files.SkipCache {
		s.lifetime = files.CacheDuration
		if s.lifetime <= 0 {
			s.lifetime = fasthttp.FSHandlerCacheDuration
		}
	}
	if len(s.made) > 0 || files.GenerateIndexPages {
		path := files.PathRewrite
		if s.disk.isFile {
			// The file server looks for no copy of what an empty path names, so the one file goes by its name there.
			name := []byte("/" + filepath.Base(s.disk.root))
			path = func(*fasthttp.RequestCtx) []byte { return name }
		}
		s.siblings = (&fasthttp.FS{
			FS: &siblings{disk: s.disk, suffixes: s.made}, AllowEmptyRoot: true, PathRewrite: path,
			IndexNames: files.IndexNames, GenerateIndexPages: files.GenerateIndexPages,
			Compress: true, CompressBrotli: true, CompressZstd: true, CompressedFileSuffixes: files.CompressedFileSuffixes,
			CacheDuration: files.CacheDuration, SkipCache: files.SkipCache, CleanStop: files.CleanStop,
		}).NewRequestHandler()
	}
	files.Compress = false
	s.stored = files.NewRequestHandler()
	return s.serve
}

// accepted returns the index of the encoding to send a file in, or -1 to send it as it is stored: a part of a file is
// cut from what is stored.
func accepted(ctx *fasthttp.RequestCtx) int {
	header := &ctx.Request.Header
	// In any spelling, as the file server reads both fields.
	if (ctx.IsGet() || ctx.IsHead()) && len(fieldname.First(header, fasthttp.HeaderRange, !header.NormalizingDisabled())) > 0 {
		return -1
	}
	for i := range encodings {
		if header.HasAcceptEncoding(encodings[i].name) {
			return i
		}
	}
	return -1
}

// codedKey is the user value under which serve records the encoding of a compressed file, for WeakenETag and for a
// second file sent for the same request.
type codedKey struct{}

// markCoded records the encoding of the compressed file that was sent, see codedKey.
func markCoded(ctx *fasthttp.RequestCtx) {
	for i := range encodings {
		if string(ctx.Response.Header.ContentEncoding()) == encodings[i].name {
			ctx.SetUserValue(codedKey{}, &encodings[i].name)
			return
		}
	}
}

// WeakenETag marks a strong ETag that was set ahead of the file server as weak if the file went out compressed or, for a
// 304, if the 200 to the same request does. The tag names the file as stored, from which a Range is served, so it is no
// strong validator of the compressed one (RFC 9110 Sections 8.8.1 and 8.8.3): a client that resumed that one under it
// would join bytes of both.
func WeakenETag(ctx *fasthttp.RequestCtx) {
	header := &ctx.Response.Header
	if ctx.UserValue(codedKey{}) == nil || !fieldname.Has(header, fasthttp.HeaderETag) {
		return
	}
	tag := fieldname.First(header, fasthttp.HeaderETag, false)
	if len(tag) == 0 || bytes.HasPrefix(tag, []byte("W/")) {
		return
	}
	weak := "W/" + string(tag)
	fieldname.Del(header, fasthttp.HeaderETag, false)
	header.Set(fasthttp.HeaderETag, weak)
}

// serve is the handler of the file server. It records the encoding of a compressed file so a second file sent for the
// same request drops it, and for WeakenETag: a caller that answers 304 in place of a file, or that hid a Range it
// ignores, has another response and request by then.
func (s *server) serve(ctx *fasthttp.RequestCtx) {
	if name, ok := ctx.UserValue(codedKey{}).(*string); ok {
		// This file takes the place of one that was sent before for the same request.
		ctx.RemoveUserValue(codedKey{})
		if string(ctx.Response.Header.ContentEncoding()) == *name {
			ctx.Response.Header.Del(fasthttp.HeaderContentEncoding)
		}
	}
	tagged := fieldname.Has(&ctx.Response.Header, fasthttp.HeaderETag)
	coded := s.answer(ctx)
	if !tagged {
		if coded {
			markCoded(ctx)
		}
		return
	}
	header := &ctx.Request.Header
	unchanged := ctx.Response.StatusCode() == fasthttp.StatusNotModified && accepted(ctx) >= 0
	if unchanged {
		// The 304 carries the tag of the 200 (Section 15.4.5), and only that tells whether the file is worth compressing.
		ctx.Response.SetStatusCode(fasthttp.StatusOK)
		fieldname.Without(header, !header.NormalizingDisabled(), func() { coded = s.answer(ctx) }, fasthttp.HeaderIfModifiedSince)
	}
	if coded {
		markCoded(ctx)
	}
	if unchanged {
		ctx.NotModified()
	}
}

// answer sends the file and reports whether it replaced the stored file with a compressed copy. The file as it is stored
// is asked for first, which says whether there is one for this request. That answer goes out if there is no compressed
// copy to replace its body with.
func (s *server) answer(ctx *fasthttp.RequestCtx) bool {
	header := &ctx.Response.Header
	date := string(header.PeekCanonical(lastModifiedKey)) // set by the app, before the file server writes its own
	s.stored(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusOK || header.ContentLength() <= 0 {
		return false
	}
	to := accepted(ctx)
	if to < 0 {
		return false
	}
	e := s.copies.entry(key{path: utils.UnsafeString(s.path(ctx)), suffix: s.suffixes[to], server: s.id, encoding: to})
	v, since := e.version.Load(), time.Now().Add(-s.lifetime)
	if !v.current(header, since) {
		if s.suffixes[to] != "" {
			if answered, coded := s.serveSibling(ctx, date); answered {
				return coded
			}
		}
		v = s.refresh(header, e, since)
	}
	switch {
	case v == nil && s.siblings != nil:
		_, coded := s.serveSibling(ctx, date) // a listing
		return coded
	case v != nil && v.body != nil:
		return s.send(ctx, v, encodings[to].name, date)
	}
	return false
}

// send replaces the body of the response with the compressed copy in v, and the date with the one of the file that the
// copy is of: the file server may still have the file open that this one replaced. The copy is read, not handed over:
// it is sent again. Without room for it, the file goes out as it is stored.
func (s *server) send(ctx *fasthttp.RequestCtx, v *version, name, appDate string) bool {
	if ctx.LastTimeoutErrorResponse() != nil {
		return false // this response is not sent, and may never be closed, which would give the room of the copy back
	}
	var body *sending
	if !ctx.IsHead() {
		if body = s.copies.send(v.body); body == nil {
			return false
		}
	}
	header := &ctx.Response.Header
	header.SetContentEncoding(name)
	resetDate(header, appDate)
	// The zero time and the Unix epoch stand for a date that is not known, for which the file server sends none.
	if date := v.info.ModTime(); !date.IsZero() && !date.Equal(time.Unix(0, 0)) {
		header.SetLastModified(date)
	}
	if body == nil {
		header.SetContentLength(len(v.body.data))
		return true
	}
	ctx.Response.SetBodyStream(body, len(v.body.data))
	return true
}

// resetDate takes off the date that the file server gave, which can be the one of a file that was replaced, and puts back
// appDate, the one that the app set, if any. What is sent instead keeps that one if its own date is not known.
func resetDate(header *fasthttp.ResponseHeader, appDate string) {
	header.Del(fasthttp.HeaderLastModified)
	if appDate != "" {
		header.Set(fasthttp.HeaderLastModified, appDate)
	}
}

// serveSibling answers with the copy of the file that the app made, or with the listing compressed. It reports whether
// it answered and whether the response was sent compressed. It reports false for both, with the file as it is stored, if
// there is neither, or only a copy that is older than the file.
func (s *server) serveSibling(ctx *fasthttp.RequestCtx, appDate string) (answered, coded bool) { //nolint:nonamedreturns // gocritic unnamedResult requires naming the pair
	// Asked for by its own name, a copy is a file as any other, which the file server would compress for each request.
	if isCopy(utils.UnsafeString(s.path(ctx)), s.made) {
		return false, false
	}
	resp := &ctx.Response
	resetDate(&resp.Header, appDate) // before the header is kept: a file asked for again has its own date, or none
	before := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(before)
	resp.Header.CopyTo(&before.Header)
	appEncoding := string(before.Header.ContentEncoding())
	resp.Header.Del(fasthttp.HeaderContentEncoding)
	s.siblings(ctx)
	if status := resp.StatusCode(); status == fasthttp.StatusOK || status == fasthttp.StatusNotModified {
		coded = status == fasthttp.StatusOK && len(resp.Header.ContentEncoding()) > 0
		if len(resp.Header.ContentEncoding()) == 0 && appEncoding != "" {
			resp.Header.SetContentEncoding(appEncoding)
		}
		return true, coded
	}
	before.Header.CopyTo(&resp.Header) // the refusal took it away
	s.stored(ctx)
	if resp.StatusCode() != fasthttp.StatusOK {
		// Deleted since the answer before, so what that one said of the file describes nothing.
		resp.ResetBody()
		filestream.DropBodyFields(&resp.Header)
	}
	return false, false
}

// refresh returns what the file of e holds now, for a request that the file server answered with header. It returns nil
// if there is no file to open, as for a listing. The file is not read from the body of the answer: the file server may
// have opened it before another one took its name, and for one more reader it opens the name again, but reads no more
// of what it finds than the length of the first file.
func (s *server) refresh(header *fasthttp.ResponseHeader, e *entry, since time.Time) *version {
	file, info, err := s.disk.openServed(e.key.path)
	if err != nil {
		return nil
	}
	defer file.Close() //nolint:errcheck // it was only read
	if v := e.version.Load(); v != nil && v.unchanged(info, time.Now()) {
		return v
	}
	content, ok := file.(io.ReaderAt)
	if !ok {
		content = sought{file}
	}
	return s.update(content, info, header, e, since)
}

// update reads file into a new version of e, unless another request did so while this one waited for it.
func (s *server) update(file io.ReaderAt, info fs.FileInfo, header *fasthttp.ResponseHeader, e *entry, since time.Time) *version {
	e.mu.Lock()
	defer e.mu.Unlock()
	last := e.version.Load()
	if last.current(header, since) {
		return last
	}
	v := &version{
		checked: time.Now(), date: string(header.PeekCanonical(lastModifiedKey)), length: header.ContentLength(),
	}
	v.info, v.read = info, v.checked
	if err := s.read(file, v, last, &encodings[e.key.encoding]); err != nil {
		return v // without a copy, and not kept
	}
	s.copies.keep(e, v)
	return v
}

// holds reports whether sum is the one of what file holds.
func holds(file io.ReaderAt, length int64, sum uint64) bool {
	buf, ok := buffers.Get().(*buffer)
	if !ok {
		buf = new(buffer)
	}
	defer buffers.Put(buf)
	var now maphash.Hash
	now.SetSeed(contentSeed)
	_, err := io.CopyBuffer(&now, io.NewSectionReader(file, 0, length), buf[:])
	return err == nil && now.Sum64() == sum
}

// readStart fills p with what file starts with. An io.ReaderAt may report io.EOF along with the last bytes of a file.
func readStart(file io.ReaderAt, p []byte) error {
	if n, err := file.ReadAt(p, 0); n < len(p) {
		return fmt.Errorf("filecompress: %w", err)
	}
	return nil
}

// read gives v the compressed copy of file, which v.info describes, or the one of last if the file holds what that was
// made of. It gives v none for a file that is not worth compressing, and returns an error for one that cannot be
// compressed now.
func (s *server) read(file io.ReaderAt, v, last *version, to *encoding) error {
	length := v.info.Size()
	if last != nil && last.body != nil && last.info.Size() == length && holds(file, length, last.sum) {
		v.body, v.sum = last.body, last.sum
		return nil
	}

	if length > maxFile {
		return nil
	}
	sample := make([]byte, min(length, sampleSize))
	if err := readStart(file, sample); err != nil {
		return err
	}
	zipped := fasthttp.AppendGzipBytesLevel(nil, sample, fasthttp.CompressDefaultCompression)
	if float64(len(zipped)) >= maxRatio*float64(len(sample)) {
		return nil
	}

	defer s.copies.busy.Add(-length)
	if s.copies.busy.Add(length) > int64(s.copies.limit) {
		return errBusy
	}
	content := make([]byte, length)
	if err := readStart(file, content); err != nil {
		return err
	}
	v.body, v.sum = &body{data: bytes.Clone(to.compress(nil, content, to.level))}, maphash.Bytes(contentSeed, content)
	return nil
}
