package session

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/storagetest"
	"github.com/stretchr/testify/require"
)

// plainGobUserID is a type defined from a predeclared one, which gob registers under a
// name of its own: not a plain value.
type plainGobUserID int

// plainGobProfile is a struct, which gob describes before it sends one.
type plainGobProfile struct {
	Name string
	Age  int
}

// registerPlainGobTypes registers what the tests of this file store: the two types of
// the session, which a store registers, and the types that are not plain.
func registerPlainGobTypes() {
	NewStore()
	gob.Register(plainGobUserID(0))
	gob.Register(plainGobProfile{})
	gob.Register([]string{})
	gob.Register(map[string]any{})
	gob.Register(time.Duration(0))
}

// plainGobSessions are sessions of plain values: every type, at its bounds, under every
// kind of key, and with the deadline of an absolute timeout.
func plainGobSessions() map[string]map[any]any {
	fixed := time.FixedZone("", 2*60*60)
	odd := time.FixedZone("odd", 90*60+30)
	at := time.Date(2026, time.November, 4, 12, 0, 0, 7, time.UTC)
	sessions := map[string]map[any]any{
		"empty":       {},
		"one string":  {"john": "doe"},
		"one int":     {"visits": 42},
		"one bool":    {"admin": true},
		"one float":   {"score": 1.5},
		"one bytes":   {"raw": []byte("xyz")},
		"one nil":     {"gone": nil},
		"typical":     {"user_id": 123, "name": "john", "authenticated": true},
		"empty names": {"": "", "zero": 0, "false": false, "no bytes": []byte{}, "nil bytes": []byte(nil)},
		"signed": {
			"int": math.MinInt, "int max": math.MaxInt, "int8": int8(math.MinInt8), "int8 max": int8(math.MaxInt8),
			"int16": int16(math.MinInt16), "int16 max": int16(math.MaxInt16), "int32": int32(math.MinInt32),
			"int32 max": int32(math.MaxInt32), "int64": int64(math.MinInt64), "int64 max": int64(math.MaxInt64), "minus one": -1,
		},
		"unsigned": {
			"uint": uint(math.MaxUint), "uint8": uint8(math.MaxUint8), "uint16": uint16(math.MaxUint16),
			"uint32": uint32(math.MaxUint32), "uint64": uint64(math.MaxUint64), "uintptr": uintptr(math.MaxUint), "128": uint(128),
		},
		"floats": {
			"nan": math.NaN(), "inf": math.Inf(1), "minus inf": math.Inf(-1), "minus zero": math.Copysign(0, -1),
			"max": math.MaxFloat64, "small": math.SmallestNonzeroFloat64, "float32": float32(math.MaxFloat32),
			"float32 nan": float32(math.NaN()), "float32 inf": float32(math.Inf(-1)), "third": float32(1) / 3,
		},
		"complex": {
			"complex128": complex(1.5, -2.5), "complex64": complex64(complex(3, 4)), "nan": complex(math.NaN(), math.Inf(1)),
			"zero": complex(0, 0), "max": complex64(complex(math.MaxFloat32, -math.MaxFloat32)),
		},
		"keys":            {1: "int", int64(2): "int64", uint8(3): "uint8", true: "bool", 2.5: "float", nil: "nil", "s": "string", complex(1, 1): "complex"},
		"deadline":        {absExpirationKey: at},
		"deadline first":  {absExpirationKey: at, "john": "doe", "visits": 42},
		"times":           {"utc": at, "local": at.In(time.Local), "fixed": at.In(fixed), "odd": at.In(odd), "zero": time.Time{}, at: "a key"},
		"long string":     {"long": strings.Repeat("x", 300), "longer": strings.Repeat("y", 60_000), strings.Repeat("k", 200): 1},
		"long bytes":      {"long": bytes.Repeat([]byte{0, 0xff}, 30_000)},
		"over the limit":  {"longest": strings.Repeat("z", 70_000), "bytes": bytes.Repeat([]byte{0, 0xff}, 40_000)},
		"binary":          {"bytes": []byte{0, 0x7f, 0x80, 0xff}, "string": "\x00\xff\n\"", "gob": "\x0d\x7f\x04\x01\x02"},
		"session of note": {"csrf": "0123456789abcdef0123456789abcdef", "theme": "dark", "locale": "en-US", "cart": int64(7), "ratio": 0.25},
	}
	many := make(map[any]any, 300)
	for i := range 300 {
		many[i] = strings.Repeat("v", i)
	}
	sessions["many entries"] = many
	return sessions
}

// viaGob returns what a gob.Decoder reads from stream.
func viaGob(tb testing.TB, stream []byte) map[any]any {
	tb.Helper()
	read := map[any]any{}
	require.NoError(tb, decodeGob(bytes.NewReader(stream), &read))
	return read
}

// requireReadAsGobReads holds decodePlainGob to gob for stream: a stream it reads is one
// gob reads into the same values, and one it does not read leaves the map empty. It
// reports whether the stream was read.
func requireReadAsGobReads(tb testing.TB, stream []byte) bool {
	tb.Helper()
	read := map[any]any{}
	if !decodePlainGob(stream, read) {
		require.Empty(tb, read, "a stream that is not read leaves nothing behind")
		return false
	}
	fromGob := map[any]any{}
	require.NoError(tb, decodeGob(bytes.NewReader(stream), &fromGob), "gob reads what is read here: % x", stream)
	requireSameSession(tb, fromGob, read)
	return true
}

// requireSameSession requires two sessions to hold the same values, of the same types,
// bit for bit: a NaN is the NaN it was stored as, and a negative zero is no zero. The
// entries are compared as text, since a map finds neither a NaN among its keys nor a
// time.Time whose zone another decode made.
func requireSameSession(tb testing.TB, want, got map[any]any) {
	tb.Helper()
	require.Equal(tb, sessionEntries(want), sessionEntries(got))
}

// sessionEntries returns the entries of a session as text, in order.
func sessionEntries(values map[any]any) []string {
	entries := make([]string, 0, len(values))
	for key, value := range values {
		entries = append(entries, plainValueText(key)+" => "+plainValueText(value))
	}
	slices.Sort(entries)
	return entries
}

// plainValueText spells a value of a session with its type and every bit it holds.
func plainValueText(v any) string {
	switch v := v.(type) {
	case float64:
		return fmt.Sprintf("float64 %016x", math.Float64bits(v))
	case float32:
		return fmt.Sprintf("float32 %08x", math.Float32bits(v))
	case complex128:
		return fmt.Sprintf("complex128 %016x %016x", math.Float64bits(real(v)), math.Float64bits(imag(v)))
	case complex64:
		return fmt.Sprintf("complex64 %08x %08x", math.Float32bits(real(v)), math.Float32bits(imag(v)))
	case []byte:
		return fmt.Sprintf("[]byte nil=%t %x", v == nil, v)
	case time.Time:
		// What gob sends of a time, and which of the two zones it knows it is in.
		sent, err := v.MarshalBinary()
		if err != nil {
			return "time.Time " + err.Error()
		}
		name, _ := v.Zone()
		return fmt.Sprintf("time.Time %x %q utc=%t local=%t", sent, name, v.Location() == time.UTC, v.Location() == time.Local)
	default:
		return fmt.Sprintf("%T %#v", v, v)
	}
}

// Gob reads what encodePlainGob writes, and decodePlainGob reads what gob writes, into the
// values gob reads, up to plainGobLimit: the two streams are one format. A session of one
// entry has one encoding, and that is the one a gob.Encoder writes, byte for byte.
func Test_PlainGob_MatchesGob(t *testing.T) {
	t.Parallel()
	registerPlainGobTypes()
	for name, values := range plainGobSessions() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// A map is written in no fixed order, so each run is another stream.
			for range 8 {
				fromGob := gobStreamOf(values)
				require.NotNil(t, fromGob)
				require.Equal(t, len(fromGob) <= plainGobLimit, requireReadAsGobReads(t, fromGob), "the stream of a gob.Encoder is read")

				written, ok := encodePlainGob(values)
				require.True(t, ok, "a session of plain values is encoded")
				requireSameSession(t, viaGob(t, fromGob), viaGob(t, written))
				require.Equal(t, len(written) <= plainGobLimit, requireReadAsGobReads(t, written), "what is written here is read here")
				if len(values) <= 1 {
					require.Equal(t, fromGob, written, "one entry has one encoding")
				}
			}
		})
	}
}

// A stream names its own ids, and gob numbers a type when a process first uses it: the
// stream of another process, with other ids, is read as gob reads it.
func Test_PlainGob_ReadsTheIDsOfAnotherProcess(t *testing.T) {
	t.Parallel()
	registerPlainGobTypes()
	values := map[any]any{absExpirationKey: time.Unix(1_700_000_000, 5).UTC(), "john": "doe", "visits": 42}
	for _, ids := range [][2]int64{{64, 65}, {65, 64}, {70, 300}, {127, 128}, {40_000, 100_000}, {math.MaxInt32 - 1, math.MaxInt32}} {
		mapDef := gobDefinition(ids[0], gobMapDefHead, gobMapDefTail)
		mapWords := &plainGobWords{
			def:   string(appendGobUint(nil, uint64(len(mapDef)))) + mapDef,
			value: string(appendGobUint(nil, gobIntBits(ids[0]))) + "\x00",
		}
		timeWords := &plainGobWords{
			def:   gobDefinition(ids[1], gobTimeDefHead, gobTimeDefTail),
			value: string(appendGobUint(nil, gobIntBits(ids[1]))),
		}
		for range 8 {
			stream, ok := encodePlainGobWith(values, mapWords, &plainGobWriter{time: timeWords})
			require.True(t, ok)
			require.True(t, requireReadAsGobReads(t, stream), "ids %v", ids)
			requireSameSession(t, values, viaGob(t, stream))
		}
	}
}

// A value that is not plain is not encoded here, and its stream is not read here: both
// are gob's, alone and beside plain values. Gob sends what a pointer points to, so the
// stream of a pointer to a plain value is one of plain values, and read as gob reads it.
func Test_PlainGob_LeavesTheRestToGob(t *testing.T) {
	t.Parallel()
	registerPlainGobTypes()
	name := "bob"
	for label, value := range map[string]any{
		"a defined int":      plainGobUserID(7),
		"a duration":         time.Minute,
		"a struct":           plainGobProfile{Name: "bob", Age: 41},
		"a slice of strings": []string{"a", "b"},
		"a map":              map[string]any{"a": 1},
		"a pointer":          &name,
	} {
		t.Run(label, func(t *testing.T) {
			t.Parallel()
			for _, values := range []map[any]any{{"k": value}, {"k": value, "plain": "value", absExpirationKey: time.Unix(1, 0)}} {
				_, ok := encodePlainGob(values)
				require.False(t, ok)
				stream := gobStreamOf(values)
				require.NotNil(t, stream)
				require.Equal(t, label == "a pointer", requireReadAsGobReads(t, stream))
			}
		})
	}

	// A key of a defined type is as little a plain value as a value of one.
	_, ok := encodePlainGob(map[any]any{plainGobUserID(1): "value"})
	require.False(t, ok)
	require.False(t, requireReadAsGobReads(t, gobStreamOf(map[any]any{plainGobUserID(1): "value"})))

	// Gob does not send a zone a minute short of UTC, and neither does this.
	unsendable := map[any]any{"at": time.Unix(1, 0).In(time.FixedZone("", -60))}
	_, ok = encodePlainGob(unsendable)
	require.False(t, ok)
	require.Nil(t, gobStreamOf(unsendable))
}

// A stream that is cut short, or goes on, or is changed in any byte, is read as gob reads
// it or not at all: nothing is read here that gob reads otherwise, or refuses.
func Test_PlainGob_DamagedStreams(t *testing.T) {
	t.Parallel()
	registerPlainGobTypes()
	for name, values := range map[string]map[any]any{
		"typical":  {"user_id": 123, "name": "john", "authenticated": true},
		"deadline": {absExpirationKey: time.Unix(1_700_000_000, 5).UTC(), "f": 1.5, "b": []byte("xy")},
		"numbers":  {"u8": uint8(200), "i16": int16(-300), "c": complex64(complex(1, 2)), "f32": float32(0.5), nil: nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stream := gobStreamOf(values)
			require.True(t, requireReadAsGobReads(t, stream))

			for cut := range stream {
				require.False(t, requireReadAsGobReads(t, stream[:cut]), "cut to %d bytes", cut)
			}
			for _, more := range []string{"\x00", "\x01\x00", string(stream)} {
				require.False(t, requireReadAsGobReads(t, append(bytes.Clone(stream), more...)), "followed by %q", more)
			}

			damaged := bytes.Clone(stream)
			for at := range damaged {
				was := damaged[at]
				for b := range 256 {
					damaged[at] = byte(b)
					requireReadAsGobReads(t, damaged)
				}
				damaged[at] = was
			}
		})
	}
}

// What a stream can say that gob refuses or reads otherwise is not read here.
func Test_PlainGob_RefusesWhatGobRefuses(t *testing.T) {
	t.Parallel()
	registerPlainGobTypes()
	mapWords := gobMapWords()
	require.NotNil(t, mapWords, "the map is written as gob writes it")
	timeWords := gobTimeWords()
	require.NotNil(t, timeWords, "time.Time is written as gob writes it")

	uv := func(x uint64) string { return string(appendGobUint(nil, x)) }
	iv := func(i int64) string { return uv(gobIntBits(i)) }
	message := func(body string) string { return uv(uint64(len(body))) + body }
	// value is an interface{} of the type registered under name, sent under id.
	value := func(name string, id int64, body string) string {
		return message(name) + iv(id) + message("\x00"+body)
	}
	str := func(s string) string { return value("string", gobString, message(s)) }
	session := func(count uint64, entries ...string) string {
		return mapWords.def + message(mapWords.value+uv(count)+strings.Join(entries, ""))
	}
	at, err := time.Unix(1, 0).UTC().GobEncode()
	require.NoError(t, err)
	timeValue := message(gobTimeName) + timeWords.value + message("\x00"+message(string(at)))
	firstTime := func(def string) string { return message(gobTimeName) + def }

	for name, stream := range map[string]string{
		"well formed":                    session(1, str("k"), str("v")),
		"a count of more than there is":  session(2, str("k"), str("v")),
		"a count of less than there is":  session(0, str("k"), str("v")),
		"a count no stream holds":        session(math.MaxUint64, str("k"), str("v")),
		"a name gob does not know":       session(1, str("k"), value("strin", gobString, message("v"))), // cspell:disable-line
		"a string under the id of ints":  session(1, str("k"), value("string", gobInt, message("v"))),
		"an int under the id of strings": session(1, str("k"), value("int", gobString, uv(2))),
		"an id of more than 32 bits":     session(1, str("k"), value("string", gobString+1<<32, message("v"))),
		"an int8 out of range":           session(1, str("k"), value("int8", gobInt, iv(200))),
		"a uint8 out of range":           session(1, str("k"), value("uint8", gobUint, uv(256))),
		"a float32 out of range":         session(1, str("k"), value("float32", gobFloat, uv(gobFloatBits(math.MaxFloat64)))),
		"a complex64 out of range":       session(1, str("k"), value("complex64", gobComplex, uv(gobFloatBits(1))+uv(gobFloatBits(1e300)))),
		"a []byte for a key":             session(1, value("[]uint8", gobBytes, message("k")), str("v")),
		"a value longer than it says":    session(1, str("k"), message("string")+iv(gobString)+message("\x00"+uv(5)+"v")),
		"a value shorter than it says":   session(1, str("k"), message("string")+iv(gobString)+message("\x00"+message("v")+"x")),
		"a value that is a struct":       session(1, str("k"), message("string")+iv(gobString)+message("\x01"+message("v"))),
		"a number of nine bytes":         session(1, str("k"), value("uint64", gobUint, "\xf7\x01\x02\x03\x04\x05\x06\x07\x08\x09")),
		"a number longer than it needs":  session(1, str("k"), value("uint64", gobUint, "\xfe\x00\x07")),
		"the map under another id":       mapWords.def + message(iv(99)+"\x00"+uv(0)),
		"the map as a struct":            mapWords.def + message(mapWords.value[:len(mapWords.value)-1]+"\x01"+uv(0)),
		"a time before its description":  session(1, str("k"), timeValue),
		"a time described twice":         session(2, str("a"), firstTime(timeWords.def)) + message(timeWords.value+message("\x00"+message(string(at)))+str("b")+firstTime(timeWords.def)),
		"a time under the id of the map": session(1, str("k"), firstTime(gobDefinition(gobIDOf(t, mapWords.value), gobTimeDefHead, gobTimeDefTail))),
		"a time under a reserved id":     session(1, str("k"), firstTime(gobDefinition(63, gobTimeDefHead, gobTimeDefTail))),
		"a time that does not decode":    session(1, str("k"), firstTime(timeWords.def)) + message(timeWords.value+message("\x00"+message("\x09"))),
		"a description that goes on":     session(1, str("k"), firstTime(timeWords.def)+"\x00") + message(timeWords.value+message("\x00"+message(string(at)))),
		"a description and no value":     session(1, str("k"), firstTime(timeWords.def)),
		"a map of another type":          message(gobDefinition(64, gobMapDefHead, "\x00\x01\x0c\x01\x10\x00\x00")) + message(iv(64)+"\x00"+uv(0)),
		"a map under a reserved id":      message(gobDefinition(8, gobMapDefHead, gobMapDefTail)) + message(iv(8)+"\x00"+uv(0)),
		"no stream":                      "",
		"the description alone":          mapWords.def,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			read := requireReadAsGobReads(t, []byte(stream))
			require.Equal(t, name == "well formed" || name == "a number longer than it needs", read)
		})
	}
}

// gobIDOf returns the id a value opens with.
func gobIDOf(tb testing.TB, opening string) int64 {
	tb.Helper()
	c := gobCursor{b: []byte(opening)}
	id, ok := c.readInt()
	require.True(tb, ok)
	return id
}

// A stream longer than plainGobLimit is left to gob, which reads it, and one that is not is
// read here.
func Test_PlainGob_LeavesLongStreamsToGob(t *testing.T) {
	t.Parallel()
	registerPlainGobTypes()
	// The streams of a session of one string, the longest within the limit and the shortest
	// over it: the overhead grows with the string, so not every length is one of them.
	var under, over []byte
	for n := plainGobLimit - 256; n <= plainGobLimit; n++ {
		stream, ok := encodePlainGob(map[any]any{"k": strings.Repeat("x", n)})
		require.True(t, ok)
		if len(stream) <= plainGobLimit {
			under = stream
		} else if over == nil {
			over = stream
		}
	}
	require.Greater(t, len(under), plainGobLimit-8)
	require.Less(t, len(over), plainGobLimit+8)

	require.True(t, requireReadAsGobReads(t, under), "a stream of %d bytes is read", len(under))
	require.False(t, requireReadAsGobReads(t, over), "a stream of %d bytes is left to gob", len(over))
	require.Contains(t, viaGob(t, over), "k", "gob reads it")
}

// A session of plain values is stored and loaded without encoding/gob, with the values, and
// the types, it was given; one that holds anything else is stored and loaded as before.
func Test_Session_PlainValuesAreStoredAsGob(t *testing.T) {
	t.Parallel()
	registerPlainGobTypes()
	for name, values := range map[string]map[any]any{
		"plain":    {"name": "john", "visits": 42, "admin": true, "ratio": 0.5, "raw": []byte("xyz"), 7: int64(8)},
		"deadline": {"name": "john"},
		"mixed":    {"name": "john", "profile": plainGobProfile{Name: "bob", Age: 41}, "roles": []string{"a"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			mem := storagetest.New()
			cfg := Config{Storage: mem}
			if name == "deadline" {
				cfg.AbsoluteTimeout = time.Hour
			}
			store := NewStore(cfg)
			app := fiber.New()
			id := seedSession(t, app, store, func(s *Session) {
				for key, value := range values {
					s.Set(key, value)
				}
			})

			stored, err := mem.Get(string(store.storageKey(id)))
			require.NoError(t, err)
			fromGob := viaGob(t, stored)
			if name == "deadline" {
				require.IsType(t, time.Time{}, fromGob[absExpirationKey])
				delete(fromGob, absExpirationKey)
			}
			require.Equal(t, values, fromGob)
			require.Equal(t, name != "mixed", requireReadAsGobReads(t, stored))

			sess := loadSession(t, app, store, id)
			for key, value := range values {
				require.Equal(t, value, sess.Get(key))
			}
			require.Len(t, sess.Keys(), len(values))
		})
	}
}

// A session a gob.Encoder stored, as every release before this one did, is loaded with the
// values it holds, and saved again as the stream a gob.Decoder reads.
func Test_Session_LoadsWhatGobStored(t *testing.T) {
	t.Parallel()
	registerPlainGobTypes()
	mem := storagetest.New()
	store := NewStore(Config{Storage: mem})
	app := fiber.New()
	id := seedSession(t, app, store, func(s *Session) { s.Set("seed", true) })

	values := map[any]any{"name": "john", "visits": 42, "admin": true, absExpirationKey: time.Now().Add(time.Hour)}
	require.NoError(t, mem.Set(string(store.storageKey(id)), gobStreamOf(values), time.Hour))

	c := apptest.Ctx(t, app)
	c.Request().Header.SetCookie("session_id", id)
	sess, err := store.Get(c)
	require.NoError(t, err)
	defer sess.Release()
	require.Equal(t, "john", sess.Get("name"))
	require.Equal(t, 42, sess.Get("visits"))
	require.Equal(t, true, sess.Get("admin"))
	require.ElementsMatch(t, []any{"name", "visits", "admin"}, sess.Keys())

	sess.Set("visits", 43)
	require.NoError(t, sess.Save())
	stored, err := mem.Get(string(store.storageKey(id)))
	require.NoError(t, err)
	fromGob := viaGob(t, stored)
	require.Equal(t, 43, fromGob["visits"])
	require.Equal(t, "john", fromGob["name"])
	require.IsType(t, time.Time{}, fromGob[absExpirationKey])
}

// Saving and loading a session of plain values takes a few allocations, where gob takes tens
// to save it and hundreds to load it. gobFormat.encode and data.decode are what Save and Get
// call, so either of them handing such a session to gob fails here, which the tests of the
// stream alone would not notice.
//
// Intentionally not parallel: apptest.FewestAllocs runs testing.AllocsPerRun, which panics in a parallel test.
func Test_Session_PlainValuesSkipGob(t *testing.T) {
	registerPlainGobTypes()
	values := map[any]any{"user_id": 123, "name": "john", "authenticated": true, absExpirationKey: time.Unix(1_700_000_000, 0).UTC()}
	raw, err := (gobFormat{}).encode(values)
	require.NoError(t, err)

	saved := apptest.FewestAllocs(5, 100, func() {
		if _, err := (gobFormat{}).encode(values); err != nil {
			t.Fatal(err)
		}
	})
	loaded := apptest.FewestAllocs(5, 100, func() {
		d := acquireData()
		if _, err := d.decode(raw); err != nil {
			t.Fatal(err)
		}
		releaseData(d)
	})
	require.LessOrEqual(t, saved, float64(10), "gob takes over 30 to save it")
	require.LessOrEqual(t, loaded, float64(40), "gob takes over 200 to load it")
}

// A session that holds a struct is handed to gob with nothing made of the plain values in
// front of it: the stream is scanned before anything is read out of it. Copying them first,
// to be read again by gob, made such a load allocate more than gob alone.
//
// Intentionally not parallel: apptest.FewestAllocs runs testing.AllocsPerRun, which panics in a parallel test.
func Test_PlainGob_GivesUpWithoutAllocating(t *testing.T) {
	registerPlainGobTypes()
	mixed := map[any]any{"plain_first": strings.Repeat("x", 512), "struct_after": plainGobProfile{Name: "a", Age: 1}}
	var stream []byte
	for range 1000 {
		candidate := gobStreamOf(mixed)
		if bytes.Index(candidate, []byte("plain_first")) < bytes.Index(candidate, []byte("struct_after")) {
			stream = candidate
			break
		}
	}
	require.NotNil(t, stream, "a stream with the plain value first")

	into := map[any]any{}
	allocs := apptest.FewestAllocs(5, 100, func() {
		if decodePlainGob(stream, into) {
			t.Fatal("a session that holds a struct is read here")
		}
	})
	require.Zero(t, allocs)
	require.Empty(t, into)
}

func FuzzPlainGobDecode(f *testing.F) {
	registerPlainGobTypes()
	for _, values := range plainGobSessions() {
		if stream := gobStreamOf(values); len(stream) < 4096 {
			f.Add(stream)
		}
	}
	f.Add([]byte(nil))
	f.Fuzz(func(t *testing.T, stream []byte) {
		requireReadAsGobReads(t, stream)
	})
}

func FuzzPlainGobEncode(f *testing.F) {
	registerPlainGobTypes()
	f.Add("name", "john", int64(42), 1.5, true, []byte("raw"), int64(1_700_000_000), 0, uint8(0))
	f.Add("", "", int64(math.MinInt64), math.NaN(), false, []byte(nil), int64(-1), 3600, uint8(255))
	f.Add("k", strings.Repeat("v", 200), int64(-1), math.Inf(-1), true, []byte{0}, int64(0), -60, uint8(7))
	f.Fuzz(func(t *testing.T, key, s string, i int64, fl float64, b bool, raw []byte, sec int64, zone int, shape uint8) {
		at := time.Unix(sec, 0).In(time.FixedZone("", zone%(24*60*60)))
		values := map[any]any{key: s, i: fl, b: raw}
		if shape&1 != 0 {
			values[absExpirationKey] = at
		}
		if shape&2 != 0 {
			values["numbers"] = int8(i)
			values[uint16(i)] = float32(fl)
			values[fl] = complex(fl, float64(i))
		}
		if shape&4 != 0 {
			values[at] = nil
			values[nil] = uint64(i)
		}

		fromGob := gobStreamOf(values)
		written, ok := encodePlainGob(values)
		if fromGob == nil {
			// Gob does not encode the zone, and neither does this.
			require.False(t, ok)
			return
		}
		require.True(t, ok)
		require.Equal(t, len(fromGob) <= plainGobLimit, requireReadAsGobReads(t, fromGob))
		require.Equal(t, len(written) <= plainGobLimit, requireReadAsGobReads(t, written))
		requireSameSession(t, viaGob(t, fromGob), viaGob(t, written))
	})
}
