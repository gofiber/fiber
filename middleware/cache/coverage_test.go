package cache

import (
	"bytes"
	"container/heap"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3/internal/redact"
	"github.com/gofiber/fiber/v3/internal/storagetest"
	"github.com/stretchr/testify/require"
	"github.com/tinylib/msgp/msgp"
	"github.com/valyala/fasthttp"
)

var errCacheWriteBudget = errors.New("write budget exhausted")

// alwaysErrWriter fails on every write.
type alwaysErrWriter struct{}

func (alwaysErrWriter) Write([]byte) (int, error) { return 0, errCacheWriteBudget }

// encodeMsgErrorSweep drives the per-write error branches of an EncodeMsg
// implementation. The msgp writer enforces an 18-byte minimum buffer, so a
// single failing writer only surfaces an error at fixed flush boundaries.
// Sweeping the buffer size moves the first flush through the encode sequence,
// exercising a different write's error branch on each iteration.
func encodeMsgErrorSweep(t *testing.T, marshaledLen int, encode func(*msgp.Writer) error) {
	t.Helper()

	// An always-failing writer must surface an error for every buffer size,
	// either on the first mid-encode flush or on the final Flush, so assert per
	// iteration rather than once overall.
	for sz := 18; sz <= marshaledLen+18; sz++ {
		w := msgp.NewWriterSize(alwaysErrWriter{}, sz)
		err := encode(w)
		if err == nil {
			err = w.Flush()
		}
		require.Error(t, err, "expected writer failure for buffer size %d", sz)
	}
}

// cacheTestCDecoder is the pointer to a T that decodes itself from bytes and from
// a reader, as the generated msgp code lets item and cachedHeader do.
type cacheTestCDecoder[T any] interface {
	*T
	UnmarshalMsg(bts []byte) ([]byte, error)
	DecodeMsg(dc *msgp.Reader) error
}

// cacheTestCRequireLimitExceeded requires both decoders of a T to refuse raw for
// exceeding a limit of the generated code.
func cacheTestCRequireLimitExceeded[T any, P cacheTestCDecoder[T]](t *testing.T, raw []byte, msgAndArgs ...any) {
	t.Helper()

	var out T
	_, err := P(&out).UnmarshalMsg(raw)
	require.ErrorIs(t, err, msgp.ErrLimitExceeded, msgAndArgs...)

	var dec T
	require.ErrorIs(t, P(&dec).DecodeMsg(msgp.NewReader(bytes.NewReader(raw))), msgp.ErrLimitExceeded, msgAndArgs...)
}

// cacheTestCBytesField returns a map of the one field, holding size zero bytes.
func cacheTestCBytesField(field string, size int) []byte {
	var raw []byte
	raw = msgp.AppendMapHeader(raw, 1)
	raw = msgp.AppendString(raw, field)
	return msgp.AppendBytes(raw, make([]byte, size))
}

func populatedItem() item {
	return item{
		headers:         []cachedHeader{{key: []byte("X-A"), value: []byte("1")}, {key: []byte("X-B"), value: []byte("two")}},
		body:            []byte("response body"),
		ctype:           []byte("text/plain"),
		cencoding:       []byte("gzip"),
		cacheControl:    []byte("max-age=60"),
		expires:         []byte("Wed, 21 Oct 2026 07:28:00 GMT"),
		etag:            []byte(`"abc123"`),
		vary:            []byte("Accept-Encoding"),
		date:            1,
		status:          200,
		age:             2,
		exp:             3,
		ttl:             4,
		forceRevalidate: true,
		revalidate:      true,
		shareable:       true,
		private:         true,
		heapidx:         5,
	}
}

func Test_item_MarshalUnmarshal_Populated(t *testing.T) {
	t.Parallel()
	v := populatedItem()
	bts, err := v.MarshalMsg(nil)
	require.NoError(t, err)

	var out item
	left, err := out.UnmarshalMsg(bts)
	require.NoError(t, err)
	require.Empty(t, left)
	require.Equal(t, v, out)
}

func Test_item_EncodeDecode_Populated(t *testing.T) {
	t.Parallel()
	v := populatedItem()
	var buf bytes.Buffer
	w := msgp.NewWriter(&buf)
	require.NoError(t, v.EncodeMsg(w))
	require.NoError(t, w.Flush())

	var out item
	require.NoError(t, out.DecodeMsg(msgp.NewReader(&buf)))
	require.Equal(t, v, out)
}

func Test_item_Decode_Truncated(t *testing.T) {
	t.Parallel()
	v := populatedItem()
	full, err := v.MarshalMsg(nil)
	require.NoError(t, err)

	for i := range len(full) {
		prefix := full[:i]

		var out item
		_, uerr := out.UnmarshalMsg(prefix)
		require.Error(t, uerr, "UnmarshalMsg should fail on prefix len %d", i)

		var dec item
		require.Error(t, dec.DecodeMsg(msgp.NewReader(bytes.NewReader(prefix))))
	}
}

func Test_item_EncodeMsg_WriterErrors(t *testing.T) {
	t.Parallel()
	v := populatedItem()
	full, err := v.MarshalMsg(nil)
	require.NoError(t, err)

	encodeMsgErrorSweep(t, len(full), v.EncodeMsg)
}

func Test_item_Decode_UnknownField(t *testing.T) {
	t.Parallel()
	var raw []byte
	raw = msgp.AppendMapHeader(raw, 2)
	raw = msgp.AppendString(raw, "unknownField")
	raw = msgp.AppendString(raw, "ignored")
	raw = msgp.AppendString(raw, "status")
	raw = msgp.AppendInt(raw, 204)

	var out item
	_, err := out.UnmarshalMsg(raw)
	require.NoError(t, err)
	require.Equal(t, 204, out.status)

	var dec item
	require.NoError(t, dec.DecodeMsg(msgp.NewReader(bytes.NewReader(raw))))
	require.Equal(t, 204, dec.status)
}

func Test_item_Decode_LimitExceeded(t *testing.T) {
	t.Parallel()
	// headers array exceeds the configured limit of 1024.
	var raw []byte
	raw = msgp.AppendMapHeader(raw, 1)
	raw = msgp.AppendString(raw, "headers")
	raw = msgp.AppendArrayHeader(raw, 1025)

	cacheTestCRequireLimitExceeded[item](t, raw)
}

func Test_cachedHeader_Roundtrip_Populated(t *testing.T) {
	t.Parallel()
	v := cachedHeader{key: []byte("Content-Type"), value: []byte("text/html")}
	bts, err := v.MarshalMsg(nil)
	require.NoError(t, err)

	var out cachedHeader
	_, err = out.UnmarshalMsg(bts)
	require.NoError(t, err)
	require.Equal(t, v, out)

	for i := range len(bts) {
		var trunc cachedHeader
		_, terr := trunc.UnmarshalMsg(bts[:i])
		require.Error(t, terr)

		var dec cachedHeader
		require.Error(t, dec.DecodeMsg(msgp.NewReader(bytes.NewReader(bts[:i]))))
	}
}

func Test_cachedHeader_EncodeDecode(t *testing.T) {
	t.Parallel()
	v := cachedHeader{key: []byte("Content-Type"), value: []byte("text/html")}

	var buf bytes.Buffer
	w := msgp.NewWriter(&buf)
	require.NoError(t, v.EncodeMsg(w))
	require.NoError(t, w.Flush())

	var out cachedHeader
	require.NoError(t, out.DecodeMsg(msgp.NewReader(&buf)))
	require.Equal(t, v, out)

	full, err := v.MarshalMsg(nil)
	require.NoError(t, err)
	encodeMsgErrorSweep(t, len(full), v.EncodeMsg)
}

func Test_cachedHeader_Decode_UnknownAndLimits(t *testing.T) {
	t.Parallel()
	t.Run("unknown field is skipped", func(t *testing.T) {
		t.Parallel()
		var raw []byte
		raw = msgp.AppendMapHeader(raw, 2)
		raw = msgp.AppendString(raw, "zz")
		raw = msgp.AppendString(raw, "ignored")
		raw = msgp.AppendString(raw, "key")
		raw = msgp.AppendBytes(raw, []byte("X-Test"))

		var out cachedHeader
		_, err := out.UnmarshalMsg(raw)
		require.NoError(t, err)
		require.Equal(t, []byte("X-Test"), out.key)

		var dec cachedHeader
		require.NoError(t, dec.DecodeMsg(msgp.NewReader(bytes.NewReader(raw))))
		require.Equal(t, []byte("X-Test"), dec.key)
	})

	for _, tc := range []struct {
		name  string
		field string
		size  int
	}{
		{name: "key over the 512-byte limit", field: "key", size: 513},
		{name: "value over the 16384-byte limit", field: "value", size: 16385},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cacheTestCRequireLimitExceeded[cachedHeader](t, cacheTestCBytesField(tc.field, tc.size))
		})
	}
}

// Test_item_Decode_FieldLimits covers the per-field ErrLimitExceeded branches
// of the item byte fields.
func Test_item_Decode_FieldLimits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		field string
		size  int
	}{
		{"ctype", 257},
		{"cencoding", 129},
		{"cacheControl", 2049},
		{"expires", 129},
		{"etag", 257},
	} {
		t.Run(tc.field, func(t *testing.T) {
			t.Parallel()
			cacheTestCRequireLimitExceeded[item](t, cacheTestCBytesField(tc.field, tc.size), "field %s", tc.field)
		})
	}
}

// Pins each constant decodable compares against to its msgp tag.
func Test_item_decodable_MatchesUnmarshal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		set   func(e *item, n int)
		field string
		limit int
	}{
		{field: "headers", limit: maxStoredHeaders, set: func(e *item, n int) { e.headers = make([]cachedHeader, n) }},
		{field: "header key", limit: maxStoredHeaderKey, set: func(e *item, n int) { e.headers = []cachedHeader{{key: make([]byte, n)}} }},
		{field: "header value", limit: maxStoredHeaderValue, set: func(e *item, n int) { e.headers = []cachedHeader{{value: make([]byte, n)}} }},
		{field: "ctype", limit: maxStoredContentType, set: func(e *item, n int) { e.ctype = make([]byte, n) }},
		{field: "cencoding", limit: maxStoredContentEncoding, set: func(e *item, n int) { e.cencoding = make([]byte, n) }},
		{field: "cacheControl", limit: maxStoredCacheControl, set: func(e *item, n int) { e.cacheControl = make([]byte, n) }},
		{field: "expires", limit: maxStoredExpires, set: func(e *item, n int) { e.expires = make([]byte, n) }},
		{field: "etag", limit: maxStoredETag, set: func(e *item, n int) { e.etag = make([]byte, n) }},
		{field: "vary", limit: maxVaryLen, set: func(e *item, n int) { e.vary = make([]byte, n) }},
	} {
		for _, over := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s/%d", tc.field, tc.limit+over), func(t *testing.T) {
				t.Parallel()
				var e, out item
				tc.set(&e, tc.limit+over)
				raw, err := e.MarshalMsg(nil)
				require.NoError(t, err)

				_, err = out.UnmarshalMsg(raw)
				if over == 0 {
					require.NoError(t, err, "at the limit")
					require.True(t, e.decodable(), "at the limit")
					return
				}
				require.ErrorIs(t, err, msgp.ErrLimitExceeded, "past the limit")
				require.False(t, e.decodable(), "past the limit")
			})
		}
	}
}

func Test_indexedHeap_PushAndOps(t *testing.T) {
	t.Parallel()
	h := &indexedHeap{}

	h.put("a", 30, 30, 1, "", purgeTag{})
	h.put("b", 10, 10, 2, "", purgeTag{})
	idxC := h.put("c", 20, 20, 3, "", purgeTag{})
	require.Equal(t, 3, h.Len())

	// The lowest expiration must come out first.
	key, _ := h.removeFirst()
	require.Equal(t, "b", key)

	key, _ = h.remove(idxC)
	require.Equal(t, "c", key)

	// Directly exercise the heap.Interface Push method (not used by put()).
	h2 := &indexedHeap{indices: []int{0}}
	heap.Push(h2, heapEntry{key: "z", exp: 5, idx: 0})
	require.Equal(t, 1, h2.Len())
	require.Equal(t, "z", h2.entries[0].key)
}

func Test_parseUintDirective(t *testing.T) {
	t.Parallel()
	v, ok := parseUintDirective([]byte("60"))
	require.True(t, ok)
	require.Equal(t, uint64(60), v)

	_, ok = parseUintDirective(nil)
	require.False(t, ok)

	// Not a delta-seconds, whether or not its digits overflow: still ignored, with a zero value.
	for _, val := range []string{"not-a-number", "99999999999999999999x", "-99999999999999999999", "1e99"} {
		v, ok = parseUintDirective([]byte(val))
		require.False(t, ok, val)
		require.Zero(t, v, val)
	}

	// A value too large to parse counts as the greatest one, so the order is kept.
	v, ok = parseUintDirective([]byte("2147483647"))
	require.True(t, ok)
	require.Equal(t, uint64(math.MaxInt32), v)
	v, ok = parseUintDirective([]byte("2200000000"))
	require.True(t, ok)
	require.Equal(t, uint64(2200000000), v, "above math.MaxInt on 386")
	v, ok = parseUintDirective([]byte("99999999999999999999"))
	require.True(t, ok)
	require.Equal(t, uint64(math.MaxUint64), v)

	// Invalid max-age values are ignored when parsing full directives.
	parsed := parseResponseCacheControl([]byte("max-age=abc, s-maxage=xyz"))
	require.False(t, parsed.maxAgeSet)
	require.False(t, parsed.sMaxAgeSet)

	// A repeated directive keeps its smallest valid occurrence (RFC 9111 §4.2.1).
	for _, cc := range []string{
		"max-age=0, max-age=3600, s-maxage=1, s-maxage=60",
		"max-age=3600, max-age=0, s-maxage=60, s-maxage=1",
		"max-age=abc, max-age=0, s-maxage=xyz, s-maxage=1",
	} {
		parsed = parseResponseCacheControl([]byte(cc))
		require.True(t, parsed.maxAgeSet)
		require.Zero(t, parsed.maxAge)
		require.True(t, parsed.sMaxAgeSet)
		require.Equal(t, uint64(1), parsed.sMaxAge)
	}
}

func Test_allowsSharedCacheDirectives(t *testing.T) {
	t.Parallel()
	require.False(t, allowsSharedCacheDirectives(responseCacheControl{hasPrivate: true}))
	require.True(t, allowsSharedCacheDirectives(responseCacheControl{hasPublic: true}))
	require.True(t, allowsSharedCacheDirectives(responseCacheControl{sMaxAgeSet: true}))
	require.True(t, allowsSharedCacheDirectives(responseCacheControl{mustRevalidate: true}))
	// RFC 9111 Section 3.5 names the three above; proxy-revalidate alone allows nothing (Section 5.2.2.8).
	require.False(t, allowsSharedCacheDirectives(responseCacheControl{proxyRevalidate: true}))
	require.True(t, allowsSharedCacheDirectives(responseCacheControl{proxyRevalidate: true, hasPublic: true}))
	require.False(t, allowsSharedCacheDirectives(responseCacheControl{}))
}

func Test_allowsSharedCacheStorage(t *testing.T) {
	t.Parallel()
	require.True(t, allowsSharedCacheStorage(responseCacheControl{hasPublic: true}))
	require.True(t, allowsSharedCacheStorage(responseCacheControl{sMaxAgeSet: true}))
	require.False(t, allowsSharedCacheStorage(responseCacheControl{}))

	// must-revalidate parts company with allowsSharedCacheDirectives, which
	// refuses proxy-revalidate too: they say when a stale entry may be reused,
	// not that the body is impersonal, and this middleware never revalidates.
	require.False(t, allowsSharedCacheStorage(responseCacheControl{mustRevalidate: true}))
	require.False(t, allowsSharedCacheStorage(responseCacheControl{proxyRevalidate: true}))

	// private wins over an accompanying opt-in. The store path rejects private
	// well before the cookie gate, so this is the predicate holding its own
	// contract rather than a reachable branch.
	require.False(t, allowsSharedCacheStorage(responseCacheControl{hasPrivate: true, hasPublic: true}))
	require.False(t, allowsSharedCacheStorage(responseCacheControl{hasPrivate: true, sMaxAgeSet: true}))
}

func Test_secondsConversions_Overflow(t *testing.T) {
	t.Parallel()
	// secondsToTime clamps values beyond math.MaxInt64.
	require.Equal(t, time.Unix(math.MaxInt64, 0).UTC(), secondsToTime(math.MaxUint64))
	require.Equal(t, time.Unix(5, 0).UTC(), secondsToTime(5))

	// secondsToDuration clamps on overflow.
	require.Equal(t, time.Duration(math.MaxInt64), secondsToDuration(math.MaxUint64))
	require.Equal(t, 5*time.Second, secondsToDuration(5))
}

// authDigest is what appendAuthHash makes of the lines.
func authDigest(lines ...string) string {
	framed := make([][]byte, len(lines))
	for i, line := range lines {
		framed[i] = []byte(line)
	}
	return string(appendAuthHash(nil, framed))
}

func Test_appendAuthHash(t *testing.T) {
	t.Parallel()
	got := authDigest("Bearer token")
	require.Len(t, got, hexLen)
	// Stable for the same input, and reuses the pooled framing buffer on the
	// second call.
	require.Equal(t, got, authDigest("Bearer token"))

	// Appended to whatever the caller is already building, not returned alone.
	require.Equal(t, "key|auth="+got, string(appendAuthHash([]byte("key|auth="), [][]byte{[]byte("Bearer token")})))

	// Length-prefixed, so a split that concatenates to the same bytes does not
	// land on the same digest.
	require.NotEqual(t, authDigest("ab"), authDigest("a", "b"))
	require.NotEqual(t, authDigest("a", "bc"), authDigest("ab", "c"))
	require.NotEqual(t, authDigest(""), authDigest(), "absent and present-empty are different")
	require.NotEqual(t, authDigest("", ""), authDigest(""))
	// A line that spells its own framing cannot fake a boundary.
	require.NotEqual(t, authDigest("\x01a\x01b"), authDigest("a", "b"))
	// The framing itself: a uvarint length before each line.
	sum := sha256.Sum256([]byte("\x01a\x01b"))
	require.Equal(t, hex.EncodeToString(sum[:]), authDigest("a", "b"))
}

// The framing is hashed from the stack when it fits and from the pooled buffer when it does not;
// the digest is the same either way.
func Test_appendAuthHash_FramingSizes(t *testing.T) {
	t.Parallel()
	reference := func(lines ...string) string {
		var framed []byte
		for _, line := range lines {
			framed = binary.AppendUvarint(framed, uint64(len(line)))
			framed = append(framed, line...)
		}
		sum := sha256.Sum256(framed)
		return hex.EncodeToString(sum[:])
	}

	// One line of 254 bytes frames to the 256 the stack holds, and one of 255 to a byte more.
	for _, n := range []int{0, 1, 127, 128, 200, 253, 254, 255, 256, 1000, maxAuthScratch + 1} {
		line := strings.Repeat("x", n)
		require.Equal(t, reference(line), authDigest(line), "one line of %d bytes", n)
	}
	for _, n := range []int{120, 125, 126, 127, 128, 200} {
		lines := []string{strings.Repeat("a", n), strings.Repeat("b", 126)}
		require.Equal(t, reference(lines...), authDigest(lines...), "two lines, the first of %d bytes", n)
	}
}

func Test_framedLen(t *testing.T) {
	t.Parallel()
	// Each length is a uvarint: a byte more at 128, at 16384, and so on.
	for _, n := range []int{0, 1, 126, 127, 128, 254, 255, 16383, 16384} {
		line := make([]byte, n)
		require.Equal(t, len(binary.AppendUvarint(nil, uint64(n)))+n, framedLen([][]byte{line}), "one line of %d bytes", n)
	}
	require.Equal(t, (1+1)+(2+300), framedLen([][]byte{make([]byte, 1), make([]byte, 300)}))
	require.Zero(t, framedLen(nil))
}

// A credential whose framing fits the stack is hashed without an allocation, whatever the pool holds.
// Sequential: testing.AllocsPerRun panics during a parallel test.
func Test_appendAuthHash_DoesNotAllocate(t *testing.T) {
	// 254 bytes is the longest line that fits.
	for _, n := range []int{71, 254} {
		lines := [][]byte{[]byte(strings.Repeat("t", n))}
		dst := make([]byte, 0, 128)
		require.Zero(t, testing.AllocsPerRun(100, func() { dst = appendAuthHash(dst[:0], lines) }), "one line of %d bytes", n)
	}
}

func Test_manager_get_StorageErrors(t *testing.T) {
	t.Parallel()
	// Storage GetWithContext returns an error.
	storage := storagetest.New()
	storage.SetErr(storagetest.OpGet, "k", errors.New("boom"))
	m := newManager(storage, true)
	_, err := m.get(context.Background(), "k")
	require.ErrorContains(t, err, redact.Placeholder)

	// Stored bytes fail to unmarshal.
	storage2 := storagetest.New()
	storage2.Data["k"] = []byte{0xff, 0xff, 0xff}
	m2 := newManager(storage2, false)
	_, err = m2.get(context.Background(), "k")
	require.ErrorContains(t, err, "unmarshal")

	m3 := newManager(storagetest.New(), false)
	_, err = m3.get(context.Background(), "missing")
	require.ErrorIs(t, err, errCacheMiss)

	// Memory-backed unexpected type.
	m4 := newManager(nil, false)
	m4.memory.Set("k", "not-an-item", time.Minute)
	_, err = m4.get(context.Background(), "k")
	require.ErrorContains(t, err, "unexpected entry type")
}

func Test_manager_getRaw_Paths(t *testing.T) {
	t.Parallel()
	// Storage error.
	storage := storagetest.New()
	storage.SetErr(storagetest.OpGet, "k", errors.New("boom"))
	m := newManager(storage, false)
	_, err := m.getRaw(context.Background(), "k")
	require.ErrorContains(t, err, "boom")

	storage2 := storagetest.New()
	storage2.Data["k"] = []byte("raw-value")
	m2 := newManager(storage2, false)
	raw, err := m2.getRaw(context.Background(), "k")
	require.NoError(t, err)
	require.Equal(t, []byte("raw-value"), raw)

	m3 := newManager(nil, false)
	require.NoError(t, m3.setRaw(context.Background(), "k", []byte("mem"), time.Minute))
	raw, err = m3.getRaw(context.Background(), "k")
	require.NoError(t, err)
	require.Equal(t, []byte("mem"), raw)

	// Memory unexpected raw type.
	m4 := newManager(nil, false)
	m4.memory.Set("k", 12345, time.Minute)
	_, err = m4.getRaw(context.Background(), "k")
	require.ErrorContains(t, err, "unexpected raw entry type")

	m5 := newManager(storagetest.New(), false)
	_, err = m5.getRaw(context.Background(), "missing")
	require.ErrorIs(t, err, errCacheMiss)
}

func Test_manager_set_StorageError(t *testing.T) {
	t.Parallel()
	storage := storagetest.New()
	storage.SetErr(storagetest.OpSet, "k", errors.New("boom"))
	m := newManager(storage, false)

	it := m.acquire()
	it.status = 200
	require.ErrorContains(t, m.set(context.Background(), "k", it, time.Minute), "boom")

	require.ErrorContains(t, m.setRaw(context.Background(), "k", []byte("v"), time.Minute), "boom")
}

func Test_manager_get_StorageRoundTrip(t *testing.T) {
	t.Parallel()
	storage := storagetest.New()
	m := newManager(storage, false)

	it := m.acquire()
	it.status = 201
	it.body = []byte("hello")
	require.NoError(t, m.set(context.Background(), "k", it, time.Minute))

	got, err := m.get(context.Background(), "k")
	require.NoError(t, err)
	require.Equal(t, 201, got.status)
	require.Equal(t, []byte("hello"), got.body)
}

func Test_varyManifest_StoreLoad(t *testing.T) {
	t.Parallel()
	m := newManager(storagetest.New(), false)
	ctx := context.Background()

	// Empty names is a no-op store.
	require.NoError(t, storeVaryManifest(ctx, m, "mk", nil, time.Minute))

	// Missing manifest -> no names, no error.
	names, ok, err := loadVaryManifest(ctx, m, "mk")
	require.NoError(t, err)
	require.False(t, ok)
	require.Nil(t, names)

	require.NoError(t, storeVaryManifest(ctx, m, "mk", []string{"accept", "accept-encoding"}, time.Minute))
	names, ok, err = loadVaryManifest(ctx, m, "mk")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []string{"accept", "accept-encoding"}, names)

	// A wildcard manifest is treated as uncacheable.
	require.NoError(t, m.setRaw(ctx, "star", []byte("*"), time.Minute))
	names, ok, err = loadVaryManifest(ctx, m, "star")
	require.NoError(t, err)
	require.False(t, ok)
	require.Nil(t, names)

	// Storage error propagates.
	storage := storagetest.New()
	storage.SetErr(storagetest.OpGet, "mk", errors.New("boom"))
	mErr := newManager(storage, false)
	_, _, err = loadVaryManifest(ctx, mErr, "mk")
	require.ErrorContains(t, err, "boom")
}

func Test_appendVaryKey(t *testing.T) {
	t.Parallel()
	fn := func(names []string, hdr *fasthttp.RequestHeader, normalized bool) string {
		return string(appendVaryKey(nil, names, hdr, normalized))
	}

	var hdr fasthttp.RequestHeader
	hdr.Set("Accept", "application/json")
	hdr.Set("Accept-Encoding", "gzip")

	key := fn([]string{"accept", "accept-encoding"}, &hdr, true)
	require.Contains(t, key, "|vary|")
	// Deterministic for the same inputs.
	require.Equal(t, key, fn([]string{"accept", "accept-encoding"}, &hdr, true))
	// varyKey is the same suffix appended to a base key, in one allocation.
	require.Equal(t, "base"+key, varyKey("base", []string{"accept", "accept-encoding"}, &hdr, true))
}

// Test_appendVaryKey_RepeatedFieldLines pins that every field line of a
// Vary'd header reaches the key.
//
// A name may arrive on more than one line, and the split is equivalent to the
// comma-joined form on the wire (RFC 9110 Section 5.2). The key used to hash
// only the first line, so a request carrying two X-Tenant lines and one
// carrying just the first shared an entry — the exact cross-request mixing
// Vary exists to prevent.
func Test_appendVaryKey_RepeatedFieldLines(t *testing.T) {
	t.Parallel()
	key := func(values ...string) string {
		var hdr fasthttp.RequestHeader
		for _, v := range values {
			hdr.Add("X-Tenant", v)
		}
		return string(appendVaryKey(nil, []string{"x-tenant"}, &hdr, true))
	}

	both := key("public", "acme-private")
	require.NotEqual(t, both, key("public"), "a dropped field line must change the key")
	require.NotEqual(t, both, key("acme-private"))
	require.NotEqual(t, both, key(), "an absent header must not key like a present one")
	// Order is part of the value, so a reordering is a different variant.
	require.NotEqual(t, both, key("acme-private", "public"))
	// The framing is injective: two lines must not hash like one joined line.
	require.NotEqual(t, both, key("publicacme-private"))
	require.NotEqual(t, both, key("public,acme-private"))
	// And the per-value length prefix is what makes it so. The assertions above
	// differ in how many lines there are, which is hashed on its own, so they
	// hold even without the prefix; these two split the same bytes the same
	// number of ways and collide without it.
	require.NotEqual(t, key("ab", "c"), key("a", "bc"))
	require.NotEqual(t, key("a", "bb", "c"), key("aa", "b", "c"))
	// Same input, same key.
	require.Equal(t, both, key("public", "acme-private"))
}
