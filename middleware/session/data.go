package session

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/utils/v2"
)

// msgp -file="data.go" -o="data_msgp.go" -tests=true -unexported
// Session state should remain small to fit common storage payload limits.
//
//go:generate msgp -o=data_msgp.go -tests=true -unexported
//msgp:ignore data
type data struct {
	// format is how the session is stored: gob, or the record of the Codec of the store
	// the session belongs to. A session of a store with a codec is gob as well, when it
	// was stored before the codec was turned on, until it ends or is reset. With a
	// codec, Data holds an encodedValue for each string key, and the deadline under
	// absExpirationKey. It is set when the session is acquired, and read under the lock.
	// Only what runs once per request goes through it. A read does not ask for it, and
	// Set asks with a type test, not a call: a session without a codec, nearly every
	// session, pays a comparison. Every operation behind the interface was tried, and
	// measured with callgrind: 47 more instructions per Session.Get, 64 per GetAs and 36
	// per Set, 6 to 16%.
	format format

	Data map[any]any // Session key counts are expected to be bounded.

	// errs are the Sets under a codec that failed, by key. A save reports them, and a
	// later Set or Delete of the key forgets its error. Allocated by the first failure.
	errs map[any]error

	// readSet holds the keys of reads as well, once they are more than maxListedReads.
	readSet map[any]struct{}
	// reads are the keys the handler has read, under readMu as a Get holds the read lock only.
	reads []any

	sync.RWMutex `msg:"-"`

	// dirty is set by a Get or Keys returning a value the caller may change in place, so
	// the snapshot may be stale and the save encodes the data again. Only a decode clears
	// it; clearing after an encode would drop later in-place edits.
	dirty atomic.Bool
	// mutated is set by Set, Delete and Reset: the request changed the session, so its save
	// stands over a change another request stored meanwhile. Only a decode clears it.
	mutated atomic.Bool
	readMu  sync.Mutex // guards reads and readSet
}

// valueMayAlias reports whether the caller could mutate the session through v
// without calling Set. Scalars are copies; anything else may share memory with Data.
func valueMayAlias(v any) bool {
	switch v.(type) {
	case string, int, int64, bool:
		// What sessions mostly hold, told without reflection: this runs on every read.
		return false
	case time.Time:
		// A copy, and its *Location is a shared immutable. Excluded because the
		// absolute-timeout bookkeeping reads one on every session load.
		return false
	case *encodedValue:
		// What a read gets is decoded from it, so nothing it holds aliases the session.
		return false
	}
	t := reflect.TypeOf(v)
	// Matched on Kind so named scalars (type UserID int) are covered too.
	return t != nil && !scalarKind(t.Kind())
}

// scalarKind reports whether a value of the kind is a copy of itself that holds no other
// value: a boolean, a number or a string.
func scalarKind(kind reflect.Kind) bool {
	switch kind {
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		return true
	default:
		return false
	}
}

var dataPool = sync.Pool{
	New: func() any {
		d := new(data)
		d.Data = make(map[any]any)
		return d
	},
}

// acquireData returns a new data object from the pool.
//
// Returns:
//   - *data: The data object.
//
// Usage:
//
//	d := acquireData()
func acquireData() *data {
	obj := dataPool.Get()
	if d, ok := obj.(*data); ok {
		d.reset(gobStream)
		return d
	}
	// Handle unexpected type in the pool
	panic("unexpected type in data pool")
}

// releaseData resets the data object and returns it to the pool.
// d must not be used after calling this function.
// If d is nil, releaseData is a no-op.
func releaseData(d *data) {
	if d == nil {
		return
	}
	d.reset(gobStream)
	dataPool.Put(d)
}

// reset clears the data map and makes the data hold the format f, in one step: a
// session of a store with a codec starts over as a session of the store, whatever it
// was stored as, and no value is set in between that the codec has not encoded. Gob
// makes the data hold the values themselves, which is how a session that goes back to
// the pool lets go of the codec of the store it served.
//
// Usage:
//
//	d.reset(gobStream)
func (d *data) reset(f format) {
	d.Lock()
	defer d.Unlock()
	d.format = f
	// Dropping every value and every failed Set is a change of the request.
	d.mutated.Store(true)
	d.errs = nil
	clear(d.Data)
	d.readMu.Lock()
	if len(d.reads) > maxListedReads {
		clear(d.readSet)
	}
	clear(d.reads) // the keys may refer to a request
	d.reads = d.reads[:0]
	d.readMu.Unlock()
}

// Get retrieves a value from the data map by key. The value of a session with a codec is
// decoded once the lock is let go, since a codec is not called with a lock held: the
// deferred call does it, which spares the read a call of its own.
//
// Parameters:
//   - key: The key to retrieve.
//
// Returns:
//   - any: The value associated with the key.
//
// Usage:
//
//	value := d.Get("key")
func (d *data) Get(key any) (value any) { //nolint:nonamedreturns // the deferred call decodes the value once the lock is let go
	d.RLock()
	defer func() {
		d.RUnlock()
		value = readValue(value)
	}()

	v := d.Data[key]
	d.handOut(v)
	return v
}

// fetch returns what is stored under key and whether there is a value under key. An
// encoded value is returned as it is, for the caller to decode outside the lock.
func (d *data) fetch(key any) (any, bool) {
	d.RLock()
	defer d.RUnlock()
	v, ok := d.Data[key]
	d.handOut(v)
	return v, ok
}

// handOut notes that v, a value read from the data, is handed to the caller. One that
// can alias the session lets the caller change the session without calling Set, so the
// bytes it was loaded from are no longer its snapshot.
func (d *data) handOut(v any) {
	if valueMayAlias(v) {
		d.dirty.Store(true)
	}
}

// getRaw returns what is stored under key as it is held: for a session of a store with
// a codec an *encodedValue, except for the deadline of the session, which is not encoded.
// It is asked for that and for what middleware keep in the session, and neither is changed
// in place.
func (d *data) getRaw(key any) any {
	d.RLock()
	defer d.RUnlock()
	return d.Data[key]
}

// Set updates or creates a new key-value pair in the data map.
//
// Parameters:
//   - key: The key to set.
//   - value: The value to set.
//
// Usage:
//
//	d.Set("key", "value")
func (d *data) Set(key, value any) {
	d.Lock()
	// A type test, not a call through format: see there.
	if codec, ok := d.format.(*namedCodec); ok {
		d.Unlock()
		d.setEncoded(codec, key, value)
		return
	}
	defer d.Unlock()
	d.mutated.Store(true)
	d.Data[key] = value
}

// setRaw stores value under key as it is, whatever the codec: the bookkeeping of
// the session itself is not encoded.
func (d *data) setRaw(key, value any) {
	d.Lock()
	defer d.Unlock()
	d.mutated.Store(true)
	d.Data[key] = value
}

// setEncoded is Set under a codec: it encodes value now, outside the lock, so a
// later change to what value refers to is not stored, and keeps the result. A key
// that is not a string, or a value the codec cannot encode, is remembered and
// fails the save, until the key is set again or deleted.
func (d *data) setEncoded(codec *namedCodec, key, value any) {
	name, ok := key.(string)
	if !ok {
		d.rememberFailedSet(codec, key, fmt.Errorf("%w, got a key of type %T", errNonStringKey, key))
		return
	}
	encoded, err := codec.Marshal(value)
	if err != nil {
		d.rememberFailedSet(codec, key, fmt.Errorf("failed to encode session value %q: %w", name, err))
		return
	}
	// The session keeps its own copy: a codec may hand out a buffer that it reuses.
	owned := utils.CopyBytes(encoded)

	d.Lock()
	defer d.Unlock()
	if !d.holds(codec) {
		return
	}
	d.mutated.Store(true)
	d.Data[name] = &encodedValue{codec: codec, bytes: owned}
	delete(d.errs, name)
}

// holds reports whether the data still is the one codec was asked for. The codec runs
// without the lock, and the session can be released, and so handed to another request,
// or reset into another format while it does: what it encoded is not for the data then.
// The caller holds the lock.
func (d *data) holds(codec *namedCodec) bool {
	held, ok := d.format.(*namedCodec)
	return ok && held == codec
}

// heldAsGob reports whether the data is held as gob, as that of a store without a Codec
// is, and that of a session a store with one read as gob. The caller holds the lock.
func (d *data) heldAsGob() bool {
	_, ok := d.format.(gobFormat)
	return ok
}

// rememberFailedSet remembers that the Set of key under codec failed with err.
func (d *data) rememberFailedSet(codec *namedCodec, key any, err error) {
	d.Lock()
	defer d.Unlock()
	if !d.holds(codec) {
		return
	}
	d.mutated.Store(true)
	if d.errs == nil {
		d.errs = make(map[any]error)
	}
	d.errs[key] = err
}

// pendingError returns the errors of the Sets that failed and have not been made up
// for, nil if there are none. They come in the order of their messages.
func (d *data) pendingError() error {
	if len(d.errs) == 0 {
		return nil
	}
	errs := slices.AppendSeq(make([]error, 0, len(d.errs)), maps.Values(d.errs))
	slices.SortFunc(errs, func(a, b error) int {
		return strings.Compare(a.Error(), b.Error())
	})
	return errors.Join(errs...)
}

// Delete removes a key-value pair from the data map.
//
// Parameters:
//   - key: The key to delete.
//
// Usage:
//
//	d.Delete("key")
func (d *data) Delete(key any) {
	d.Lock()
	defer d.Unlock()
	d.mutated.Store(true)
	delete(d.Data, key)
	delete(d.errs, key)
}

// Keys retrieves all keys in the data map, except the internal key that holds
// the absolute expiration.
//
// Returns:
//   - []any: A slice of the keys in the data map.
//
// Usage:
//
//	keys := d.Keys()
func (d *data) Keys() []any {
	d.RLock()
	defer d.RUnlock()
	keys, aliased := d.format.keys(d.Data)
	if aliased {
		// The caller can now mutate the session through a key without calling Set.
		d.dirty.Store(true)
	}
	return keys
}

// Len returns the number of key-value pairs in the data map.
//
// Returns:
//   - int: The number of key-value pairs.
//
// Usage:
//
//	length := d.Len()
func (d *data) Len() int {
	d.RLock()
	defer d.RUnlock()
	return len(d.Data)
}

// isEmpty reports whether nothing a handler stored is in the data: no value, and no
// Set that failed, which a save would report. The absolute-timeout deadline that
// every new session of a store with an AbsoluteTimeout carries is not a value.
func (d *data) isEmpty() bool {
	d.RLock()
	defer d.RUnlock()
	if len(d.errs) > 0 {
		return false
	}
	for key := range d.Data {
		if key != absExpirationKey {
			return false
		}
	}
	return true
}

// byteBufferPool reuses the buffers that gob reads from and writes to.
var byteBufferPool = sync.Pool{
	New: func() any {
		return new(bytes.Buffer)
	},
}

// decode replaces the data with rawData, a stored session, and returns the bytes it was
// decoded from, a copy the data owns, which a save writes back while the data is
// unchanged. A record is read with the format of the data, and its values stay encoded
// until they are read. Anything else is gob, and so stays the session of a store with
// a codec until it ends or is reset: its values are not converted, which could not be
// done without loss for every type.
//
// Gob merges into a map that holds keys and a record is loaded into the map it is given,
// so data that holds keys is decoded beside, which also leaves it as it was when the
// decode fails; the empty map of a session being loaded is decoded into in place, and
// emptied again when the decode fails. The caller holds the lock.
func (d *data) decode(rawData []byte) ([]byte, error) {
	// Copied before decoding: the storage owns rawData and may reuse it after Get
	// returns, so the decode and the snapshot Save writes back read the same bytes.
	raw := utils.CopyBytes(rawData)
	decoded := d.Data
	if len(decoded) > 0 {
		decoded = make(map[any]any, len(decoded))
	}
	if isRecord(raw) {
		// The caller has seen to it that the store can read the record, if it has a codec.
		codec, ok := d.format.(*namedCodec)
		if !ok {
			return nil, errRecordNeedsCodec
		}
		if err := codec.loadRecord(raw, decoded); err != nil {
			return nil, err
		}
	} else {
		// A session of plain values, which most are, is read without encoding/gob.
		if decoded == nil || !decodePlainGob(raw, decoded) {
			var err error
			if decoded, err = decodeGobInto(raw, decoded); err != nil {
				return nil, err
			}
		}
		d.format = gobStream
	}
	d.Data = decoded
	d.dirty.Store(false)
	d.mutated.Store(false)
	return raw, nil
}

// decodeGobInto reads raw, a gob stream, into decoded with encoding/gob, and returns the
// map that holds the values, which is decoded unless that is nil. It is a function of its
// own so that only a stream gob has to read pays for the buffer and for a map that
// escapes: gob needs its address.
func decodeGobInto(raw []byte, decoded map[any]any) (map[any]any, error) {
	byteBuffer := byteBufferPool.Get().(*bytes.Buffer) //nolint:forcetypeassert,errcheck // We store nothing else in the pool
	defer byteBufferPool.Put(byteBuffer)
	defer byteBuffer.Reset()
	_, _ = byteBuffer.Write(raw)
	if err := decodeGob(byteBuffer, &decoded); err != nil {
		// Gob keeps the entries it decoded before the one that failed, a value of a type
		// this process has not registered for instance. The map was empty, or is the one
		// made for this decode.
		clear(decoded)
		return nil, fmt.Errorf("failed to decode session data: %w", err)
	}
	return decoded, nil
}

// decodeRecord is decode for a record that takes the place of data held as gob: the
// session was stored before the store had its codec, and another request has started it
// over as a session of the store since, under the same ID. The data becomes a session
// of codec, the codec of the store, nil if it has none; it stays what it was when the
// record does not load. The caller holds the lock.
func (d *data) decodeRecord(rawData []byte, codec *namedCodec) ([]byte, error) {
	if codec == nil {
		return nil, errRecordNeedsCodec
	}
	held := d.format
	d.format = codec
	snapshot, err := d.decode(rawData)
	if err != nil {
		d.format = held
	}
	return snapshot, err
}

// maxListedReads is up to how many keys a list finds a key as fast as a map.
const maxListedReads = 16

// noteRead notes that the handler was given the value under key, or was told that there is none. It comes after that read,
// which panics for a key that cannot be compared.
func (d *data) noteRead(key any) {
	d.readMu.Lock()
	defer d.readMu.Unlock()
	if len(d.reads) <= maxListedReads {
		if slices.Contains(d.reads, key) {
			return
		}
		d.reads = append(d.reads, key)
		if len(d.reads) <= maxListedReads {
			return
		}
		if d.readSet == nil {
			d.readSet = make(map[any]struct{})
		}
		for _, read := range d.reads {
			d.readSet[read] = struct{}{}
		}
		return
	}
	if _, ok := d.readSet[key]; !ok {
		d.readSet[key] = struct{}{}
		d.reads = append(d.reads, key)
	}
}

// heldData is what hold returns of a data.
type heldData struct {
	format  format
	values  map[any]any
	isDirty bool
}

// hold returns what a decode replaces, for putBack.
func (d *data) hold() heldData {
	d.RLock()
	defer d.RUnlock()
	held := heldData{format: d.format, values: d.Data, isDirty: d.dirty.Load()}
	if len(held.values) == 0 { // a decode would fill this map
		held.values = make(map[any]any)
	}
	return held
}

// putBack undoes the decodes since hold returned held.
func (d *data) putBack(held heldData) {
	d.Lock()
	defer d.Unlock()
	d.format, d.Data = held.format, held.values
	d.dirty.Store(held.isDirty)
}

// dropMissing deletes the keys from values that the data does not have, and reports whether there were any.
func (d *data) dropMissing(values map[any]any) bool {
	d.RLock()
	defer d.RUnlock()
	before := len(values)
	maps.DeleteFunc(values, func(key, _ any) bool {
		_, ok := d.Data[key]
		return !ok
	})
	return len(values) != before
}

// sameReads reports whether the values that the handler has read are the same in before, which it read them from.
func (d *data) sameReads(before map[any]any) bool {
	d.RLock()
	defer d.RUnlock()
	d.readMu.Lock()
	defer d.readMu.Unlock()
	read, now := make(map[any]any, len(d.reads)), make(map[any]any, len(d.reads))
	for _, key := range d.reads {
		if value, ok := before[key]; ok {
			read[key] = value
		}
		if value, ok := d.Data[key]; ok {
			now[key] = value
		}
	}
	return sameData(read, now)
}

// editedSince reports whether the data differs from snapshot, the bytes it was decoded
// from, as it does once a value a read returned was changed in place. Gob writes a map in
// no fixed order, so the snapshot is decoded again and compared as data rather than as
// bytes, a NaN being the same as a NaN (see sameData); one that no longer decodes counts
// as edited, which keeps the data of the request. Only data held as gob can be edited that
// way: what a codec decodes is a copy.
func (d *data) editedSince(snapshot []byte) bool {
	before := make(map[any]any)
	if err := decodeGob(bytes.NewReader(snapshot), &before); err != nil {
		return true
	}
	d.RLock()
	defer d.RUnlock()
	copyKept(before, d.Data) // what a middleware keeps in the session is not changed that way
	if len(before) == 0 && len(d.Data) == 0 {
		return false
	}
	return !sameData(before, d.Data)
}

// encode returns the data as the bytes to store: a record under a codec, a gob stream
// otherwise. The caller holds the read lock.
func (d *data) encode() ([]byte, error) {
	// A Set that failed fails the save, whatever the format: only a codec fails one.
	if err := d.pendingError(); err != nil {
		return nil, err
	}
	return d.format.encode(d.Data)
}
