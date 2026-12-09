package session

import (
	"bytes"
	"encoding/gob"
	"math"
	"math/bits"
	"reflect"
	"sync"
	"time"
)

// A store without a Codec keeps a session as the gob stream of its map[any]any. A gob
// stream describes its types before it uses them, and encoding/gob prepares anew, for
// every stream, what reads or writes them: a decoder parses the descriptions and builds
// its decoding engines by reflection before it reads the first value, which took 10 µs
// and 170 allocations to load a session of one string, and an encoder builds and sends
// the descriptions again, 2 µs and 21 allocations to save it. A request pays for both,
// and what a session mostly holds needs neither: a user ID, a name, a flag.
//
// So the stream of a session of plain values is read and written here, without
// encoding/gob. A plain value is one gob sends without a description of its type, a
// boolean, a number, a string or a []byte, of the predeclared type and not of a type
// defined from one, or the two values the session itself keeps: the deadline of an
// absolute timeout, a time.Time, and the key it is kept under. Such a stream has one
// shape, which is all decodePlainGob reads and all encodePlainGob writes:
//
//	message: the description of map[interface{}]interface{}, which gives the type its id
//	message: the id of the map, a zero byte, the number of entries, then the entries
//
// An entry is a key and a value, each an interface{}: a zero byte for nil, or else
//
//	uint n, n bytes     the name gob registered the type of the value under
//	int                 the id of the type on the wire
//	uint n, n bytes     the value: a zero byte, then the value as gob encodes it
//
// A time.Time is the one plain value that has a description, since it encodes itself.
// Gob sends it where the stream first needs it, in place of the id, which ends the
// message it interrupts: the id and the rest of the entries follow in one more message.
//
// Everything else stays with encoding/gob, as before: a value of any other type, and a
// stream of any other shape. Nothing is decided here that gob decides differently. What
// decodePlainGob returns is what gob.Decoder returns for the same bytes, and what it
// does not read gob reads; what encodePlainGob returns is a stream a gob.Encoder could
// have written for the same values, which every gob.Decoder reads, the one of an
// instance without this code included. Test_PlainGob_MatchesGob and the two fuzz tests
// hold the pair to that.

// The ids gob gives its predeclared types on the wire, and the first id a stream may
// define a type under (see encoding/gob, type.go). They are part of the format.
const (
	gobBool        = 1
	gobInt         = 2
	gobUint        = 3
	gobFloat       = 4
	gobBytes       = 5
	gobString      = 6
	gobComplex     = 7
	gobFirstUserID = 64

	// gobTooBig is the size from which gob refuses a message, on the platforms where it
	// refuses the smallest. No stream that long is written here.
	gobTooBig = 1 << 30

	// plainGobLimit is the longest stream decodePlainGob reads. The set-up of a
	// gob.Decoder, which is what reading a stream here saves, costs little next to
	// reading a longer one, so gob reads it from the start.
	plainGobLimit = 64 << 10
)

// The description of map[interface{}]interface{} as gob writes it, around the id of the
// type: the map member of a wireType, its CommonType with the id and no name, and
// interface{}, whose id of 8 is the byte 0x10, as the type of the keys and of the elements.
const (
	gobMapDefHead = "\x04\x01\x02"
	gobMapDefTail = "\x00\x01\x10\x01\x10\x00\x00"
)

// The description of time.Time as gob writes it, around the id of the type: the
// GobEncoder member of a wireType and its CommonType, named Time.
const (
	gobTimeDefHead = "\x05\x01\x01\x04Time\x01"
	gobTimeDefTail = "\x00\x00\x00"

	// gobTimeName is the name gob registers time.Time under.
	gobTimeName = "time.Time"
)

// absExpirationGobName is the name gob registers the key of the deadline under: the
// import path of the package and the name of the type, as gob.Register spells it.
var absExpirationGobName = func() string {
	t := reflect.TypeFor[absExpirationKeyType]()
	return t.PkgPath() + "." + t.Name()
}()

// gobCursor reads what gob writes off the front of b.
type gobCursor struct {
	b []byte
}

// readUint reads an unsigned integer: a byte below 128 is the number, any other byte is the
// negated count of the bytes that hold it, most significant first. A number gob wrote
// with more bytes than it needs is read as gob reads it.
func (c *gobCursor) readUint() (uint64, bool) {
	b := c.b
	if len(b) == 0 {
		return 0, false
	}
	if b[0] <= 0x7f {
		c.b = b[1:]
		return uint64(b[0]), true
	}
	n := -int(int8(b[0])) //nolint:gosec // G115 - the sign is the point: the byte is a negated count
	if n > 8 || len(b) <= n {
		return 0, false
	}
	var x uint64
	for _, digit := range b[1 : 1+n] {
		x = x<<8 | uint64(digit)
	}
	c.b = b[1+n:]
	return x, true
}

// readInt reads a signed integer, an unsigned one whose lowest bit says whether the others
// are complemented.
func (c *gobCursor) readInt() (int64, bool) {
	x, ok := c.readUint()
	if x&1 != 0 {
		return ^int64(x >> 1), ok
	}
	return int64(x >> 1), ok
}

// readBytes reads a count and that many bytes, which alias b.
func (c *gobCursor) readBytes() ([]byte, bool) {
	n, ok := c.readUint()
	if !ok || n > uint64(len(c.b)) {
		return nil, false
	}
	read := c.b[:n:n]
	c.b = c.b[n:]
	return read, true
}

// readLiteral reads the bytes of s, and nothing else.
func (c *gobCursor) readLiteral(s string) bool {
	if len(c.b) < len(s) || string(c.b[:len(s)]) != s {
		return false
	}
	c.b = c.b[len(s):]
	return true
}

// readDefinition reads the description of a type that head and tail spell around its id,
// which is the id the message announces, and nothing after it. It returns the id.
func (c *gobCursor) readDefinition(announced int64, head, tail string) (int64, bool) {
	// A stream defines its types under the ids from gobFirstUserID on, and gob keeps an
	// id in 32 bits: a larger one is another id to it.
	if announced > -gobFirstUserID || announced < -math.MaxInt32 || !c.readLiteral(head) {
		return 0, false
	}
	if id, ok := c.readInt(); !ok || id != -announced || string(c.b) != tail {
		return 0, false
	}
	c.b = nil
	return -announced, true
}

// plainGobReader reads the entries of a stream of plain values.
type plainGobReader struct {
	msg    gobCursor // what is left of the message being read
	rest   []byte    // the stream behind that message
	mapID  int64     // the id the stream defined the map under
	timeID int64     // the id the stream defined time.Time under, 0 until it has
	// scan goes through the stream without making anything of it: it checks that every
	// key and value is of a plain type, and looks no further into a value, which the read
	// that follows checks. decodePlainGob scans a stream before it reads it.
	scan bool
}

// nextMessage makes the message the stream goes on with the one being read.
func (r *plainGobReader) nextMessage() bool {
	stream := gobCursor{b: r.rest}
	msg, ok := stream.readBytes()
	r.msg.b, r.rest = msg, stream.b
	return ok
}

// decodePlainGob reads raw, the gob stream of a session, into into, which is empty, if
// it is the stream of a session of plain values (see the head of the file) of no more
// than plainGobLimit bytes. It reports whether it did: a stream it does not read is one
// for encoding/gob, and leaves into empty. The values are copies that share nothing with
// raw.
func decodePlainGob(raw []byte, into map[any]any) bool {
	if len(raw) > plainGobLimit {
		return false
	}
	// Scanned first, which makes nothing: a session that holds a struct after a few
	// strings goes to gob without the strings copied out of it for nothing. A stream the
	// scan passes and the read refuses, for a value gob refuses too, is one no encoder
	// wrote: what was read of it is dropped.
	if scan := (plainGobReader{rest: raw, scan: true}); !scan.read(nil) {
		return false
	}
	r := plainGobReader{rest: raw}
	if !r.read(into) {
		clear(into)
		return false
	}
	return true
}

// read reads the stream into into. When it reports false, into holds the entries it read
// before the one it did not.
func (r *plainGobReader) read(into map[any]any) bool {
	// The description of the map, a message of its own.
	if !r.nextMessage() {
		return false
	}
	announced, ok := r.msg.readInt()
	if !ok {
		return false
	}
	if r.mapID, ok = r.msg.readDefinition(announced, gobMapDefHead, gobMapDefTail); !ok {
		return false
	}

	// The map: its id, the zero byte of a value that is no struct, and its entries.
	if !r.nextMessage() {
		return false
	}
	id, ok := r.msg.readInt()
	if !ok || id != r.mapID || !r.msg.readLiteral("\x00") {
		return false
	}
	count, ok := r.msg.readUint()
	if !ok {
		return false
	}
	// An entry is two bytes at least, so a count no stream of this length holds ends the
	// loop at the first entry that is not there.
	for ; count > 0; count-- {
		key, ok := r.readValue(true)
		if !ok {
			return false
		}
		value, ok := r.readValue(false)
		if !ok {
			return false
		}
		if !r.scan {
			into[key] = value
		}
	}
	// Gob does not look at what follows the last entry. This does, and leaves it to gob.
	return len(r.msg.b) == 0 && len(r.rest) == 0
}

// readValue reads a key or a value of the map: nil, or a plain value under the name of its
// type. A []byte is no key, since a map cannot hold one.
func (r *plainGobReader) readValue(isKey bool) (any, bool) { //nolint:revive // flag-parameter: a key is a value but for one type
	name, ok := r.msg.readBytes()
	if !ok {
		return nil, false
	}
	if len(name) == 0 {
		return nil, true
	}

	// The id each name is sent under: gob refuses a value whose id is of another kind.
	var kind int64
	switch string(name) {
	case "string":
		kind = gobString
	case "int", "int64", "int8", "int16", "int32":
		kind = gobInt
	case "bool":
		kind = gobBool
	case "float64", "float32":
		kind = gobFloat
	case "uint", "uint8", "uint16", "uint32", "uint64", "uintptr":
		kind = gobUint
	case "complex64", "complex128":
		kind = gobComplex
	case "[]uint8":
		if isKey {
			return nil, false
		}
		kind = gobBytes
	case gobTimeName:
		return r.readTime()
	default:
		if string(name) != absExpirationGobName {
			return nil, false
		}
		kind = gobInt
	}
	id, ok := r.msg.readInt()
	if !ok || id != kind {
		return nil, false
	}

	// The value is a message of its own within the entry: its length, the zero byte of
	// a value that is no struct, and the value, which has to fill it.
	body, ok := r.msg.readBytes()
	if !ok || len(body) == 0 || body[0] != 0 {
		return nil, false
	}
	if r.scan {
		return nil, true
	}
	v := gobCursor{b: body[1:]}
	var read any
	switch kind {
	case gobString:
		s, ok := v.readBytes()
		if !ok {
			return nil, false
		}
		read = string(s)
	case gobInt:
		i, ok := v.readInt()
		if !ok {
			return nil, false
		}
		if read, ok = plainGobInt(string(name), i); !ok {
			return nil, false
		}
	case gobBool:
		u, ok := v.readUint()
		if !ok {
			return nil, false
		}
		read = u != 0
	case gobFloat:
		f, ok := v.readFloat()
		if !ok {
			return nil, false
		}
		if string(name) == "float32" {
			if overflowsFloat32(f) {
				return nil, false
			}
			read = float32(f)
		} else {
			read = f
		}
	case gobUint:
		u, ok := v.readUint()
		if !ok {
			return nil, false
		}
		if read, ok = plainGobUint(string(name), u); !ok {
			return nil, false
		}
	case gobComplex:
		re, ok := v.readFloat()
		if !ok {
			return nil, false
		}
		im, ok := v.readFloat()
		if !ok {
			return nil, false
		}
		if string(name) == "complex64" {
			if overflowsFloat32(re) || overflowsFloat32(im) {
				return nil, false
			}
			read = complex64(complex(re, im))
		} else {
			read = complex(re, im)
		}
	default: // gobBytes
		b, ok := v.readBytes()
		if !ok {
			return nil, false
		}
		// Gob leaves the slice nil when there is nothing to put into it.
		var owned []byte
		if len(b) > 0 {
			owned = make([]byte, len(b))
			copy(owned, b)
		}
		read = owned
	}
	if len(v.b) != 0 {
		return nil, false
	}
	return read, true
}

// readTime reads a time.Time, behind its name: the id the stream defined the type under, or,
// for the first one, the description that defines it, which ends the message, and the id
// at the start of the next one.
func (r *plainGobReader) readTime() (any, bool) {
	id, ok := r.msg.readInt()
	if !ok {
		return nil, false
	}
	if id < 0 {
		// A type is defined once, and not under the id of another.
		if r.timeID != 0 || -id == r.mapID {
			return nil, false
		}
		if r.timeID, ok = r.msg.readDefinition(id, gobTimeDefHead, gobTimeDefTail); !ok {
			return nil, false
		}
		if !r.nextMessage() {
			return nil, false
		}
		if id, ok = r.msg.readInt(); !ok {
			return nil, false
		}
	}
	if r.timeID == 0 || id != r.timeID {
		return nil, false
	}

	body, ok := r.msg.readBytes()
	if !ok || len(body) == 0 || body[0] != 0 {
		return nil, false
	}
	if r.scan {
		return nil, true
	}
	v := gobCursor{b: body[1:]}
	encoded, ok := v.readBytes()
	if !ok || len(v.b) != 0 {
		return nil, false
	}
	// The method gob calls. It keeps nothing of the bytes.
	var t time.Time
	if t.GobDecode(encoded) != nil {
		return nil, false
	}
	return t, true
}

// readFloat reads a floating-point number, which gob sends as its bits with the bytes
// reversed, so that the exponent comes first and a small integer takes few bytes.
func (c *gobCursor) readFloat() (float64, bool) {
	u, ok := c.readUint()
	return math.Float64frombits(bits.ReverseBytes64(u)), ok
}

// overflowsFloat32 reports whether gob refuses f for a float32: it is finite and larger
// than a float32 holds.
func overflowsFloat32(f float64) bool {
	return math.Abs(f) > math.MaxFloat32 && math.Abs(f) <= math.MaxFloat64
}

// plainGobInt returns i as the signed integer type gob registered under name, or the key
// of the deadline, which is the one name left. It reports false for a number the type
// does not hold, which gob refuses.
func plainGobInt(name string, i int64) (any, bool) {
	switch name {
	case "int":
		return int(i), i >= math.MinInt && i <= math.MaxInt
	case "int64":
		return i, true
	case "int8":
		return int8(i), i >= math.MinInt8 && i <= math.MaxInt8 //nolint:gosec // G115 - the range is what is reported
	case "int16":
		return int16(i), i >= math.MinInt16 && i <= math.MaxInt16 //nolint:gosec // G115 - the range is what is reported
	case "int32":
		return int32(i), i >= math.MinInt32 && i <= math.MaxInt32 //nolint:gosec // G115 - the range is what is reported
	default:
		return absExpirationKeyType(i), i >= math.MinInt && i <= math.MaxInt
	}
}

// plainGobUint is plainGobInt for the unsigned integer types.
func plainGobUint(name string, u uint64) (any, bool) {
	switch name {
	case "uint":
		return uint(u), u <= math.MaxUint
	case "uint64":
		return u, true
	case "uint8":
		return uint8(u), u <= math.MaxUint8 //nolint:gosec // G115 - the range is what is reported
	case "uint16":
		return uint16(u), u <= math.MaxUint16 //nolint:gosec // G115 - the range is what is reported
	case "uint32":
		return uint32(u), u <= math.MaxUint32 //nolint:gosec // G115 - the range is what is reported
	default:
		return uintptr(u), u <= math.MaxUint
	}
}

// appendGobUint appends x as gob writes an unsigned integer, in as few bytes as it takes.
func appendGobUint(dst []byte, x uint64) []byte {
	if x <= 0x7f {
		return append(dst, byte(x))
	}
	n := (bits.Len64(x) + 7) / 8
	dst = append(dst, byte(-n)) //nolint:gosec // G115 - the byte is the negated count, 1 to 8
	for shift := 8 * (n - 1); shift >= 0; shift -= 8 {
		dst = append(dst, byte(x>>shift)) //nolint:gosec // G115 - one byte of the number at a time
	}
	return dst
}

// gobUintLen is the number of bytes appendGobUint appends for x.
func gobUintLen(x uint64) int {
	if x <= 0x7f {
		return 1
	}
	return 1 + (bits.Len64(x)+7)/8
}

// gobIntBits returns the unsigned integer gob writes for i.
func gobIntBits(i int64) uint64 {
	if i < 0 {
		return uint64(^i<<1) | 1 //nolint:gosec // G115 - the complement of a negative number is not negative
	}
	return uint64(i << 1)
}

// gobFloatBits returns the unsigned integer gob writes for f.
func gobFloatBits(f float64) uint64 {
	return bits.ReverseBytes64(math.Float64bits(f))
}

// plainGobWords is what a stream of plain values says about one of its two types, as
// the gob of this process says it. Gob numbers a type when a process first uses it, so
// the id of a type differs from one process to the next, and the stream a session is
// stored as has always carried the ids of the process that wrote it.
type plainGobWords struct {
	// def defines the type. For the map it is the first message of the stream, with its
	// length; for time.Time it is what stands in the place of the id of the first one.
	def string
	// value opens a value of the type: its id, and for the map the zero byte gob puts in
	// front of a value that is no struct.
	value string
}

// gobDefinition returns the description of a type as gob writes it: the id it is defined
// under, negated, and the id again between head and tail.
func gobDefinition(id int64, head, tail string) string {
	def := appendGobUint(nil, gobIntBits(-id))
	def = append(def, head...)
	def = appendGobUint(def, gobIntBits(id))
	return string(append(def, tail...))
}

// gobStreamOf returns the stream a gob.Encoder writes for values, nil if it writes none.
func gobStreamOf(values map[any]any) []byte {
	var stream bytes.Buffer
	if gob.NewEncoder(&stream).Encode(values) != nil {
		return nil
	}
	return stream.Bytes()
}

// The words of the two types, learned once each: see gobMapWords and gobTimeWords.
var (
	gobMapOnce, gobTimeOnce       sync.Once
	gobMapLearned, gobTimeLearned *plainGobWords
)

// gobMapWords returns the words of the map. They are learned from the stream a
// gob.Encoder writes for a session without values, the first time a session is encoded,
// which is when gob gave the map its id before. It returns nil, and nothing is encoded
// here, if that stream is not, byte for byte, the one encodePlainGob writes with them:
// the shape this file knows would not be the one gob writes any more.
func gobMapWords() *plainGobWords {
	gobMapOnce.Do(func() {
		empty := map[any]any{}
		stream := gobStreamOf(empty)
		r := plainGobReader{rest: stream}
		if !r.read(empty) {
			return
		}
		def := gobDefinition(r.mapID, gobMapDefHead, gobMapDefTail)
		words := &plainGobWords{
			def:   string(appendGobUint(nil, uint64(len(def)))) + def,
			value: string(appendGobUint(nil, gobIntBits(r.mapID))) + "\x00",
		}
		if written, ok := encodePlainGobWith(empty, words, &plainGobWriter{}); ok && bytes.Equal(written, stream) {
			gobMapLearned = words
		}
	})
	return gobMapLearned
}

// gobTimeWords is gobMapWords for time.Time, learned from the stream of a session that
// holds nothing but a deadline, the first time a time.Time is encoded.
func gobTimeWords() *plainGobWords {
	gobTimeOnce.Do(func() {
		mapWords := gobMapWords()
		if mapWords == nil {
			return
		}
		deadline := map[any]any{absExpirationKey: time.Time{}}
		stream := gobStreamOf(deadline)
		r := plainGobReader{rest: stream}
		if !r.read(map[any]any{}) || r.timeID == 0 {
			return
		}
		words := &plainGobWords{
			def:   gobDefinition(r.timeID, gobTimeDefHead, gobTimeDefTail),
			value: string(appendGobUint(nil, gobIntBits(r.timeID))),
		}
		if written, ok := encodePlainGobWith(deadline, mapWords, &plainGobWriter{time: words}); ok && bytes.Equal(written, stream) {
			gobTimeLearned = words
		}
	})
	return gobTimeLearned
}

// plainGobWriter is what the values of one stream share while they are written.
type plainGobWriter struct {
	// time is the words of time.Time, which the first one of the stream asks for.
	time *plainGobWords
	// timeAt is where the message of the values ends, behind the description of
	// time.Time, which interrupts it. It is 0 for a stream without one.
	timeAt int
}

// appendGobType appends what opens a value that is not nil: the name of its type and
// the id the type is sent under, one of the predeclared ones, which take a byte.
func appendGobType(dst []byte, name string, id byte) []byte {
	dst = appendGobUint(dst, uint64(len(name)))
	dst = append(dst, name...)
	return append(dst, id<<1)
}

// appendGobNumber appends a value gob sends as one unsigned integer.
func appendGobNumber(dst []byte, name string, id byte, x uint64) []byte {
	dst = appendGobType(dst, name, id)
	dst = append(dst, byte(1+gobUintLen(x)), 0) //nolint:gosec // G115 - ten bytes at most
	return appendGobUint(dst, x)
}

// appendGobCounted appends what gob sends as a count and that many bytes, as the value
// of an interface{}: the length of the value, the zero byte, and the two.
func appendGobCounted[S ~string | ~[]byte](dst []byte, s S) []byte {
	n := uint64(len(s))
	dst = appendGobUint(dst, 1+uint64(gobUintLen(n))+n) //nolint:gosec // G115 - a length of one to nine bytes
	dst = append(dst, 0)
	dst = appendGobUint(dst, n)
	return append(dst, s...)
}

// appendGobBytes appends a string or a []byte.
func appendGobBytes[S ~string | ~[]byte](dst []byte, name string, id byte, s S) []byte {
	return appendGobCounted(appendGobType(dst, name, id), s)
}

// appendGobComplex appends a complex number, which gob sends as its two parts.
func appendGobComplex(dst []byte, name string, c complex128) []byte {
	re, im := gobFloatBits(real(c)), gobFloatBits(imag(c))
	dst = appendGobType(dst, name, gobComplex)
	dst = append(dst, byte(1+gobUintLen(re)+gobUintLen(im)), 0) //nolint:gosec // G115 - nineteen bytes at most
	dst = appendGobUint(dst, re)
	return appendGobUint(dst, im)
}

// appendTime appends a time.Time behind its name: the id of the type, or, for the first
// one of the stream, its description, which ends the message, and then the id. It
// reports false for a time gob does not encode, and where gob writes the type otherwise
// than this file knows.
func (w *plainGobWriter) appendTime(dst []byte, t time.Time) ([]byte, bool) {
	// The method gob calls. It fails for a zone gob cannot send.
	encoded, err := t.GobEncode()
	if err != nil {
		return dst, false
	}
	if w.time == nil {
		if w.time = gobTimeWords(); w.time == nil {
			return dst, false
		}
	}
	dst = append(dst, byte(len(gobTimeName)))
	dst = append(dst, gobTimeName...)
	if w.timeAt == 0 {
		dst = append(dst, w.time.def...)
		w.timeAt = len(dst)
	}
	return appendGobCounted(append(dst, w.time.value...), encoded), true
}

// isPlainGobValue reports whether appendValue writes v: whether it is nil or a plain
// value. A time.Time it may still refuse, for a zone gob cannot send.
func isPlainGobValue(v any) bool {
	switch v.(type) {
	case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, uintptr,
		float32, float64, complex64, complex128, []byte, time.Time, absExpirationKeyType:
		return true
	default:
		return false
	}
}

// appendValue appends v, a key or a value of a session, as gob sends an interface{} that
// holds it. It reports false for a value that is not plain.
func (w *plainGobWriter) appendValue(dst []byte, v any) ([]byte, bool) {
	switch v := v.(type) {
	case nil:
		dst = append(dst, 0)
	case string:
		dst = appendGobBytes(dst, "string", gobString, v)
	case int:
		dst = appendGobNumber(dst, "int", gobInt, gobIntBits(int64(v)))
	case bool:
		var x uint64
		if v {
			x = 1
		}
		dst = appendGobNumber(dst, "bool", gobBool, x)
	case int64:
		dst = appendGobNumber(dst, "int64", gobInt, gobIntBits(v))
	case float64:
		dst = appendGobNumber(dst, "float64", gobFloat, gobFloatBits(v))
	case time.Time:
		return w.appendTime(dst, v)
	case absExpirationKeyType:
		dst = appendGobNumber(dst, absExpirationGobName, gobInt, gobIntBits(int64(v)))
	case []byte:
		dst = appendGobBytes(dst, "[]uint8", gobBytes, v)
	case int8:
		dst = appendGobNumber(dst, "int8", gobInt, gobIntBits(int64(v)))
	case int16:
		dst = appendGobNumber(dst, "int16", gobInt, gobIntBits(int64(v)))
	case int32:
		dst = appendGobNumber(dst, "int32", gobInt, gobIntBits(int64(v)))
	case uint:
		dst = appendGobNumber(dst, "uint", gobUint, uint64(v))
	case uint8:
		dst = appendGobNumber(dst, "uint8", gobUint, uint64(v))
	case uint16:
		dst = appendGobNumber(dst, "uint16", gobUint, uint64(v))
	case uint32:
		dst = appendGobNumber(dst, "uint32", gobUint, uint64(v))
	case uint64:
		dst = appendGobNumber(dst, "uint64", gobUint, v)
	case uintptr:
		dst = appendGobNumber(dst, "uintptr", gobUint, uint64(v))
	case float32:
		dst = appendGobNumber(dst, "float32", gobFloat, gobFloatBits(float64(v)))
	case complex64:
		dst = appendGobComplex(dst, "complex64", complex128(v))
	case complex128:
		dst = appendGobComplex(dst, "complex128", v)
	default:
		return dst, false
	}
	return dst, true
}

// encodePlainGob returns values, the values of a session, as a gob stream, if all of
// them, and their keys, are plain values (see the head of the file). It reports whether
// they are: a session that holds anything else is one for encoding/gob.
func encodePlainGob(values map[any]any) ([]byte, bool) {
	// Every key and value is looked at before anything is written: gob encodes a session
	// that holds anything else, and a long string or []byte in front of that would have
	// been copied here for nothing.
	for key, value := range values {
		if !isPlainGobValue(key) || !isPlainGobValue(value) {
			return nil, false
		}
	}
	mapWords := gobMapWords()
	if mapWords == nil {
		return nil, false
	}
	var w plainGobWriter
	return encodePlainGobWith(values, mapWords, &w)
}

// encodePlainGobWith is encodePlainGob with the words of the map, and a writer that may
// bring those of time.Time: the two are how the words are tried before they are used.
func encodePlainGobWith(values map[any]any, mapWords *plainGobWords, w *plainGobWriter) ([]byte, bool) {
	// The messages of the values, without their lengths, which are known once they are
	// written. A session of plain values is small, and mostly fits.
	var scratch [256]byte
	body := append(scratch[:0], mapWords.value...)
	body = appendGobUint(body, uint64(len(values)))
	for key, value := range values {
		var ok bool
		if body, ok = w.appendValue(body, key); !ok {
			return nil, false
		}
		if body, ok = w.appendValue(body, value); !ok {
			return nil, false
		}
	}
	if len(body) >= gobTooBig {
		return nil, false
	}

	// One message, or the two the description of time.Time makes of it.
	first, second := body, []byte(nil)
	size := len(mapWords.def) + gobUintLen(uint64(len(first))) + len(first)
	if w.timeAt > 0 {
		first, second = body[:w.timeAt], body[w.timeAt:]
		size = len(mapWords.def) + gobUintLen(uint64(len(first))) + len(first) + gobUintLen(uint64(len(second))) + len(second)
	}
	encoded := make([]byte, 0, size)
	encoded = append(encoded, mapWords.def...)
	encoded = appendGobUint(encoded, uint64(len(first)))
	encoded = append(encoded, first...)
	if w.timeAt > 0 {
		encoded = appendGobUint(encoded, uint64(len(second)))
		encoded = append(encoded, second...)
	}
	return encoded, true
}
