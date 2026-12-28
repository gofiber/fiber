package binder

import (
	"encoding"
	"fmt"
	"iter"
	"maps"
	"mime/multipart"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
	"github.com/valyala/bytebufferpool"

	"github.com/gofiber/schema"
)

// ParserConfig form decoder config for SetParserDecoder
type ParserConfig struct {
	// SetAliasTag is ignored: every binder decodes with the tag of its own source.
	SetAliasTag       string
	ParserType        []ParserType
	IgnoreUnknownKeys bool
	ZeroEmpty         bool
}

// ParserType configures a converter for the type of CustomType.
// ConverterE takes precedence over Converter when both are set.
type ParserType struct {
	CustomType any
	Converter  func(string) reflect.Value
	ConverterE func(string) (reflect.Value, error)
}

// tags is used to classify parser's pool; a tag's position is its index in
// decoderPoolSet
var tags = [...]string{bindingHeader, bindingRespHeader, bindingCookie, bindingQuery, bindingForm, bindingURI}

// decoderPoolSet holds the decoder pool and field cache of each tag, at the
// tag's index in tags. A set is never written once published: SetParserDecoder
// publishes a new one (resetting field caches when custom converters change),
// so a bind finds its pool or cache with one atomic load instead of the read
// lock every bind used to take.
type decoderPoolSet struct {
	pools       [len(tags)]*sync.Pool
	fieldCaches [len(tags)]fieldCache
}

var (
	// decoderPools is the published decoderPoolSet
	decoderPools atomic.Pointer[decoderPoolSet]
	// decoderPoolsMu serializes SetParserDecoder
	decoderPoolsMu sync.Mutex
)

// tagIndex returns the index of tag in tags, or -1.
func tagIndex(tag string) int {
	switch tag {
	case bindingHeader:
		return 0
	case bindingRespHeader:
		return 1
	case bindingCookie:
		return 2
	case bindingQuery:
		return 3
	case bindingForm:
		return 4
	case bindingURI:
		return 5
	}
	return -1
}

func getDecoderPool(tag string) *sync.Pool {
	if i := tagIndex(tag); i >= 0 {
		return decoderPools.Load().pools[i]
	}
	panic(fmt.Sprintf("decoder pool not initialized for tag %q", tag))
}

// newDecoderPools returns a decoderPoolSet whose decoders are built with
// parserConfig.
func newDecoderPools(parserConfig ParserConfig) *decoderPoolSet {
	var customTypes map[reflect.Type]struct{}
	if len(parserConfig.ParserType) > 0 {
		customTypes = make(map[reflect.Type]struct{}, len(parserConfig.ParserType))
		for _, v := range parserConfig.ParserType {
			if v.CustomType != nil {
				customTypes[reflect.TypeOf(v.CustomType)] = struct{}{}
			}
		}
	}

	var set decoderPoolSet
	for i, tag := range tags {
		set.pools[i] = &sync.Pool{New: func() any {
			return decoderBuilder(tag, parserConfig)
		}}
		set.fieldCaches[i].customTypes = customTypes
	}
	return &set
}

// SetParserDecoder allow globally change the option of form decoder, update decoderPool
func SetParserDecoder(parserConfig ParserConfig) {
	decoderPoolsMu.Lock()
	defer decoderPoolsMu.Unlock()

	decoderPools.Store(newDecoderPools(parserConfig))
}

func decoderBuilder(aliasTag string, parserConfig ParserConfig) any {
	decoder := schema.NewDecoder()
	decoder.IgnoreUnknownKeys(parserConfig.IgnoreUnknownKeys)
	// Bake the per-source tag once (pools are keyed per tag); doing it per
	// request reset the decoder's type cache. ParserConfig.SetAliasTag is not
	// honored here: one global tag is incompatible with per-source binding.
	decoder.SetAliasTag(aliasTag)
	// A cookie binds as c.Cookies reads it: by its name as written.
	decoder.ExactNames(aliasTag == bindingCookie)
	for _, v := range parserConfig.ParserType {
		customType := reflect.ValueOf(v.CustomType).Interface()
		if v.ConverterE != nil {
			decoder.RegisterConverterE(customType, v.ConverterE)
		} else {
			decoder.RegisterConverter(customType, v.Converter)
		}
	}
	decoder.ZeroEmpty(parserConfig.ZeroEmpty)
	return &pooledDecoder{Decoder: decoder, types: make(map[reflect.Type]*boundType)}
}

// pooledDecoder is a pooled schema.Decoder and the nested keys it was given: schema
// caches a parsed path per destination type and key spelling for the decoder's lifetime.
type pooledDecoder struct {
	*schema.Decoder
	types    map[reflect.Type]*boundType
	bound    *boundType // the current bind's destination, set by its first nested key
	keyBytes int
	elements int // counted elements summed over the current bind
}

// boundType is what a pooledDecoder keeps per destination type.
type boundType struct {
	keys  map[string]int // nested key -> its counted elements
	shape bindShape
}

// A decoder whose cached keys, charged with what schema and the decoder keep per
// key, pass maxDecoderKeyBytes is left to the GC instead of being pooled again.
const (
	maxDecoderKeyBytes = 4 << 20 // about 5,000 form keys; a form past it rebuilds schema's path cache every bind
	cachedKeyOverhead  = 320
	cachedSegmentBytes = 160
)

// cachedKeyBytes is what caching key costs; schema keeps a path hop per segment.
func cachedKeyBytes(key string) int {
	return 2*len(key) + cachedKeyOverhead + cachedSegmentBytes*(strings.Count(key, ".")+1)
}

// admit checks key before d decodes it into out and adds its counted elements to d.elements.
func (d *pooledDecoder) admit(out any, key string) error {
	if err := checkKeyDepth(key); err != nil {
		return err
	}
	// schema never caches a key without a dot.
	if strings.IndexByte(key, '.') < 0 {
		return nil
	}
	if d.bound == nil {
		d.bound = d.boundType(reflect.TypeOf(out))
	}
	n, ok := d.bound.keys[key]
	if !ok {
		n = d.bound.shape.elements(key)
		d.bound.keys[strings.Clone(key)] = n
		d.keyBytes += cachedKeyBytes(key)
	}
	d.elements += n
	return nil
}

func (d *pooledDecoder) boundType(t reflect.Type) *boundType {
	b, ok := d.types[t]
	if !ok {
		b = &boundType{keys: make(map[string]int), shape: shapeOf(t)}
		d.types[t] = b
	}
	return b
}

// checkElements refuses the admitted keys, which keys yields again, when their
// counted indexes can make schema allocate more than maxNestedBytes.
func (d *pooledDecoder) checkElements(keys iter.Seq[string]) error {
	if d.elements == 0 {
		return nil
	}
	limit := maxNestedBytes / int(d.bound.shape.elemSize)
	if d.elements > limit && d.distinctElements(keys, limit) > limit {
		return ErrTooManyElements
	}
	return nil
}

// distinctElements is d.elements with each distinct prefix up to an index counted once,
// since a slice grows at most once per index; it stops once the sum passes limit.
func (d *pooledDecoder) distinctElements(keys iter.Seq[string], limit int) int {
	seen := make(map[string]struct{})
	n := 0
	for key := range keys {
		if d.bound.keys[key] == 0 {
			continue
		}
		for end, elems := range d.bound.shape.indexes(key) {
			if _, dup := seen[key[:end]]; dup {
				continue
			}
			seen[key[:end]] = struct{}{}
			if n += elems; n > limit {
				return n
			}
		}
	}
	return n
}

func putDecoder(pool *sync.Pool, d *pooledDecoder) {
	d.bound, d.elements = nil, 0
	if d.keyBytes <= maxDecoderKeyBytes {
		pool.Put(d)
	}
}

// maxNestedBytes bounds the slice elements the counted indexes of a bind's keys may allocate.
const maxNestedBytes = 8 << 20

// maxSliceIndex is schema's largest slice index; it refuses a key with a larger one.
const maxSliceIndex = 1000

// bindShape is what the element budget needs to know about a destination type.
type bindShape struct {
	// elemSize is the largest element of a slice a counted index can grow, 0 if none.
	elemSize uintptr
	// cyclic is set when a field leads back to a type on its path without passing
	// a slice, so the index-free paths to a slice have no bound.
	cyclic bool
}

// elements is how many slice elements the counted indexes of key can make schema allocate.
func (s bindShape) elements(key string) int {
	if s.elemSize == 0 {
		return 0
	}
	n := 0
	for _, elems := range s.indexes(key) {
		n += elems
	}
	return n
}

// indexes yields where each counted index of key ends and the length it grows its slice to.
// A first index is free after a root field or in an acyclic type: the type bounds its slices.
func (s bindShape) indexes(key string) iter.Seq2[int, int] {
	return func(yield func(int, int) bool) {
		end, pos, first := -1, 0, true
		for seg := range strings.SplitSeq(key, ".") {
			end += len(seg) + 1
			pos++
			// Checked first since ParseInt allocates the error for a field name.
			if pos == 1 || seg == "" || (seg[0] < '0' || seg[0] > '9') && seg[0] != '+' && seg[0] != '-' {
				continue
			}
			i, err := utils.ParseInt(seg)
			if err != nil || i < 0 {
				continue
			}
			if first {
				first = false
				if pos == 2 || !s.cyclic {
					continue
				}
			}
			if !yield(end, int(min(i, maxSliceIndex))+1) {
				return
			}
		}
	}
}

func shapeOf(t reflect.Type) bindShape {
	if t == nil {
		return bindShape{}
	}
	t = unwrapType(t)
	if t.Kind() != reflect.Struct {
		return bindShape{}
	}
	w := shapeWalk{path: make(map[reflect.Type]bool), inElem: make(map[reflect.Type]bool)}
	w.indexFree(t)
	s := bindShape{elemSize: w.nested, cyclic: w.cyclic}
	if s.cyclic {
		s.elemSize = max(s.elemSize, w.direct)
	}
	return s
}

// shapeWalk collects a bindShape from the struct types below a root.
type shapeWalk struct {
	path   map[reflect.Type]bool // reached without an index: true while on the path
	inElem map[reflect.Type]bool // reached through a slice element
	direct uintptr               // largest element of a slice reached without an index
	nested uintptr               // largest element of a slice inside a slice element
	cyclic bool
}

func (w *shapeWalk) indexFree(t reflect.Type) {
	w.path[t] = true
	for i := range t.NumField() {
		elem, size, slice := structElem(t.Field(i).Type)
		if elem == nil {
			continue
		}
		onPath, seen := w.path[elem]
		switch {
		case slice:
			w.direct = max(w.direct, size)
			w.inElement(elem)
		case onPath:
			w.cyclic = true
		case !seen:
			w.indexFree(elem)
		}
	}
	w.path[t] = false
}

func (w *shapeWalk) inElement(t reflect.Type) {
	if w.inElem[t] {
		return
	}
	w.inElem[t] = true
	for i := range t.NumField() {
		elem, size, slice := structElem(t.Field(i).Type)
		if elem == nil {
			continue
		}
		if slice {
			w.nested = max(w.nested, size)
		}
		w.inElement(elem)
	}
}

// structElem returns the struct type schema walks into through a field of type t and,
// for a slice, the bytes each element it grows can take. Maps end a path.
func structElem(t reflect.Type) (reflect.Type, uintptr, bool) {
	t = unwrapType(t)
	var size uintptr
	slice := t.Kind() == reflect.Slice
	if slice {
		e := t.Elem()
		size = e.Size()
		t = unwrapType(e)
		if e != t {
			size += t.Size() // a pointer element is allocated once a key reaches it
		}
	}
	if t.Kind() == reflect.Array {
		t = unwrapType(t.Elem())
	}
	if t.Kind() != reflect.Struct {
		return nil, 0, false
	}
	return t, size, slice
}

func init() {
	decoderPools.Store(newDecoderPools(ParserConfig{
		IgnoreUnknownKeys: true,
		ZeroEmpty:         true,
	}))
}

// parse data into the map or struct
func parse(aliasTag string, out any, data map[string][]string, files ...map[string][]*multipart.FileHeader) error {
	ptrVal := reflect.ValueOf(out)

	// Get pointer value
	if ptrVal.Kind() == reflect.Pointer {
		ptrVal = ptrVal.Elem()
	}

	// Parse into the map
	if ptrVal.Kind() == reflect.Map && ptrVal.Type().Key().Kind() == reflect.String {
		return parseToMap(ptrVal, data)
	}

	// Parse into the struct
	return parseToStruct(aliasTag, out, data, files...)
}

// maxKeySegments is the most segments a key decoded into a struct may have
// ("a.0.b" has three). The decoder recurses and walks prefixes per segment, and
// a type that contains itself puts no other bound on the depth.
const maxKeySegments = 64

// checkKeyDepth refuses a key of more than maxKeySegments segments. Map
// destinations never reach the decoder, so their keys are not limited.
func checkKeyDepth(key string) error {
	// A key shorter than the limit cannot hold that many dots.
	if len(key) >= maxKeySegments && strings.Count(key, ".") >= maxKeySegments {
		return ErrKeyTooDeep
	}
	return nil
}

// Parse data into the struct with gofiber/schema
func parseToStruct(aliasTag string, out any, data map[string][]string, files ...map[string][]*multipart.FileHeader) error {
	// Only a file part fills a *multipart.FileHeader, see fileHeaders.
	if g := guardFileHeaders(out, files); g != nil {
		defer g.restore(out)
	}

	// Get decoder from pool
	pool := getDecoderPool(aliasTag)
	schemaDecoder := pool.Get().(*pooledDecoder) //nolint:errcheck,forcetypeassert // not needed
	defer putDecoder(pool, schemaDecoder)

	for key := range formKeys(nil, data, files) {
		if err := schemaDecoder.admit(out, key); err != nil {
			return err
		}
	}
	if err := schemaDecoder.checkElements(formKeys(nil, data, files)); err != nil {
		return err
	}

	// Alias tag is baked in at build time (see decoderBuilder); setting it here
	// would reset the decoder's type cache on every request.
	if err := schemaDecoder.Decode(out, data, files...); err != nil {
		return err //nolint:wrapcheck // a wrap adds no context and costs a formatted message per failed bind
	}

	return nil
}

// formKeys yields keys, the keys of data and those of each of files.
func formKeys(keys []string, data map[string][]string, files []map[string][]*multipart.FileHeader) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, key := range keys {
			if !yield(key) {
				return
			}
		}
		for key := range data {
			if !yield(key) {
				return
			}
		}
		for _, f := range files {
			for key := range f {
				if !yield(key) {
					return
				}
			}
		}
	}
}

// parseValuesToStruct is parseToStruct for key/value pairs: values[i] is a
// value of keys[i].
func parseValuesToStruct(aliasTag string, out any, keys, values []string, files ...map[string][]*multipart.FileHeader) error {
	if g := guardFileHeaders(out, files); g != nil {
		defer g.restore(out)
	}

	pool := getDecoderPool(aliasTag)
	schemaDecoder := pool.Get().(*pooledDecoder) //nolint:errcheck,forcetypeassert // not needed
	defer putDecoder(pool, schemaDecoder)

	for _, key := range keys {
		if err := schemaDecoder.admit(out, key); err != nil {
			return err
		}
	}
	for _, f := range files {
		for key := range f {
			if err := schemaDecoder.admit(out, key); err != nil {
				return err
			}
		}
	}
	if err := schemaDecoder.checkElements(formKeys(keys, nil, files)); err != nil {
		return err
	}

	if err := schemaDecoder.DecodeValues(out, keys, values, files...); err != nil {
		return err //nolint:wrapcheck // a wrap adds no context and costs a formatted message per failed bind
	}

	return nil
}

// parseLast is parse for a map[string]string destination, from the last value
// filed under each key, which is all parseToMap keeps of a key's values. It
// handles the two types bindModeFor gives bindLast as parseToMap would, and a
// nil pointer to one as parse does, by handing it to the struct decoder.
func parseLast(aliasTag string, out any, last map[string]string) error {
	switch m := out.(type) {
	case *map[string]string:
		if m != nil {
			if *m == nil {
				*m = make(map[string]string, len(last))
			}
			maps.Copy(*m, last)
			return nil
		}
	case map[string]string:
		if m == nil {
			return ErrMapNilDestination
		}
		maps.Copy(m, last)
		return nil
	}
	return parse(aliasTag, out, nil)
}

// Parse data into the map
// thanks to https://github.com/gin-gonic/gin/blob/master/binding/binding.go
func parseToMap(target reflect.Value, data map[string][]string) error {
	if !target.IsValid() {
		return ErrInvalidDestinationValue
	}

	if target.Kind() == reflect.Interface && !target.IsNil() {
		target = target.Elem()
	}

	if target.Kind() != reflect.Map || target.Type().Key().Kind() != reflect.String {
		return nil // nothing to do for non-map destinations
	}

	if target.IsNil() {
		if !target.CanSet() {
			return ErrMapNilDestination
		}
		target.Set(reflect.MakeMap(target.Type()))
	}

	switch target.Type().Elem().Kind() {
	case reflect.Slice:
		newMap, ok := reflect.TypeAssert[map[string][]string](target)
		if !ok {
			return ErrMapNotConvertible
		}

		// The value slices are the caller's to keep: the binders append them
		// as any slice is appended, and drop them from their pooled map on
		// release (see bindData).
		maps.Copy(newMap, data)
	case reflect.String:
		newMap, ok := reflect.TypeAssert[map[string]string](target)
		if !ok {
			return ErrMapNotConvertible
		}

		for k, v := range data {
			if len(v) == 0 {
				newMap[k] = ""
				continue
			}
			newMap[k] = v[len(v)-1]
		}
	default:
		// Interface element maps (e.g. map[string]any) are left untouched because
		// the binder cannot safely infer element conversions without mutating
		// caller-provided values. These destinations therefore see a successful
		// no-op parse.
		return nil // it's not necessary to check all types
	}

	return nil
}

func parseParamSquareBrackets(k string) (string, error) {
	bb := bytebufferpool.Get()
	defer bytebufferpool.Put(bb)

	kbytes := []byte(k)
	openBracketsCount := 0

	for i, b := range kbytes {
		if b == '[' {
			openBracketsCount++
			if i+1 < len(kbytes) && kbytes[i+1] != ']' {
				if err := bb.WriteByte('.'); err != nil {
					return "", err //nolint:wrapcheck // unnecessary to wrap it
				}
			}
			continue
		}

		if b == ']' {
			openBracketsCount--
			if openBracketsCount < 0 {
				return "", ErrUnmatchedBrackets
			}
			continue
		}

		if err := bb.WriteByte(b); err != nil {
			return "", err //nolint:wrapcheck // unnecessary to wrap it
		}
	}

	if openBracketsCount > 0 {
		return "", ErrUnmatchedBrackets
	}

	return bb.String(), nil
}

func isExported(f *reflect.StructField) bool {
	if f == nil {
		return false
	}
	return f.PkgPath == ""
}

var textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()

func hasConverter(t reflect.Type, customTypes map[reflect.Type]struct{}) bool {
	if len(customTypes) == 0 {
		return false
	}
	_, ok := customTypes[t]
	return ok
}

// decodesWhole reports whether schema decodes a type from its own key
// (TextUnmarshaler or registered converter), so none of its struct fields is promoted.
func decodesWhole(t reflect.Type, customTypes map[reflect.Type]struct{}) bool {
	return t.Implements(textUnmarshalerType) || reflect.PointerTo(t).Implements(textUnmarshalerType) || hasConverter(t, customTypes)
}

func isBuiltinKind(k reflect.Kind) bool {
	switch k {
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64,
		reflect.String:
		return true
	default:
		return false
	}
}

func indirectOne(t reflect.Type) reflect.Type {
	if t.Kind() == reflect.Pointer {
		return t.Elem()
	}
	return t
}

// isSupportedField reports whether gofiber/schema accepts a field of type t
// (struct, map, builtin scalar, TextUnmarshaler, registered converter,
// or pointer/slice/array of those) rather than returning nil in createField.
func isSupportedField(t reflect.Type, customTypes map[reflect.Type]struct{}) bool {
	if t.Kind() == reflect.Map || decodesWhole(t, customTypes) {
		return true
	}
	ft := indirectOne(t)
	if ft.Kind() == reflect.Slice {
		ft = indirectOne(ft.Elem())
	}
	one := ft
	if ft.Kind() == reflect.Array {
		ft = indirectOne(ft.Elem())
	}
	if ft.Kind() == reflect.Struct {
		return true
	}
	return isBuiltinKind(ft.Kind()) || hasConverter(ft, customTypes) || hasConverter(one, customTypes) || hasConverter(indirectOne(t), customTypes)
}

// reaches reports whether struct type from is target or reaches it through
// struct values and anonymous embedded struct pointers (matching schema's leadsBack).
func reaches(from, target reflect.Type, aliasTag string, customTypes map[reflect.Type]struct{}, seen map[reflect.Type]struct{}) bool {
	if from == target {
		return true
	}
	if _, ok := seen[from]; ok {
		return false
	}
	seen[from] = struct{}{}
	for i := range from.NumField() {
		sf := from.Field(i)
		ft := sf.Type
		if sf.Anonymous && ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() != reflect.Struct {
			continue
		}
		if alias, _ := fieldName(&sf, aliasTag); alias == "-" {
			continue
		}
		if decodesWhole(ft, customTypes) {
			continue
		}
		if reaches(ft, target, aliasTag, customTypes, seen) {
			return true
		}
	}
	return false
}

// fieldName returns the alias a field is matched by and whether it came from
// the struct tag: the name before any comma in the tag, or the Go field name
// when the tag carries none.
func fieldName(f *reflect.StructField, aliasTag string) (string, bool) {
	if f == nil {
		return "", false
	}

	name := f.Tag.Get(aliasTag)
	if first, _, found := utils.CutByte(name, ','); found {
		name = first
	}
	if name != "" {
		return name, true
	}

	return f.Name, false
}

// maxFoldSegmentLen is the stack buffer size for ASCII case-folding a key
// segment during field lookup without allocating. Longer segments fall back
// to utilsstrings.ToLower.
const maxFoldSegmentLen = 64

// foldASCIILower writes the ASCII-lowercased form of s into buf and reports
// whether any byte changed. The caller guarantees len(buf) >= len(s).
func foldASCIILower(buf []byte, s string) bool {
	changed := false
	for i := range len(s) {
		ch := s[i]
		if ch >= 'A' && ch <= 'Z' {
			ch += 'a' - 'A'
			changed = true
		}
		buf[i] = ch
	}
	return changed
}

// fieldEntry holds the resolved type metadata for a single addressable field.
type fieldEntry struct {
	typ    reflect.Type
	tagged bool // alias came from a struct tag (exact-match only under ExactNames)
	whole  bool // struct decoded as a whole (TextUnmarshaler); keys do not descend into it
}

// fieldInfo describes how the keys of one struct type resolve to fields, so a
// slice field can be told from a scalar sharing a struct with one. Cached per type.
type fieldInfo struct {
	fields      map[string]fieldEntry
	namesakes   map[string]fieldEntry
	nestedKinds map[reflect.Kind]struct{}
	id          uintptr // typeID of the type it describes, which the slot of the cache is checked against
	exact       bool    // matches schema.Decoder.ExactNames (true for cookie binding)
}

// resolvedField is a build-time field descriptor mirroring gofiber/schema's
// struct-field indexing, promotion, and case-twin rules.
type resolvedField struct {
	typ         reflect.Type
	alias       string
	aliasLower  string
	depth       int
	tagged      bool
	promotes    bool
	whole       bool
	spelledOnly bool
}

type builtStruct struct {
	byName    map[string]int
	namesakes map[string]int
	fields    []resolvedField
	exact     bool
}

func unwrapType(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	return t
}

// fieldCache holds the field information of the struct types bound through
// one alias tag. It is consulted for every key of every bound request, and the
// interface-keyed hash of a sync.Map lookup was most of what that cost, so a
// small direct-mapped cache in front answers a type seen before in a few
// loads. A collision only falls through to the map; nothing is ever wrong,
// just slower, and a slot is filled with the field information the map holds,
// so it costs no allocation.
type fieldCache struct {
	slots       [fieldCacheSlots]atomic.Pointer[fieldInfo]
	types       sync.Map // reflect.Type -> *fieldInfo
	customTypes map[reflect.Type]struct{}
}

// fieldCacheSlots is a power of two, so a slot is a mask rather than a division.
const fieldCacheSlots = 64

func getFieldCache(aliasTag string) *fieldCache {
	if i := tagIndex(aliasTag); i >= 0 {
		return &decoderPools.Load().fieldCaches[i]
	}

	panic("unknown alias tag: " + aliasTag)
}

func (b *builtStruct) key(f *resolvedField) string {
	if b.exact && f.tagged {
		return f.alias
	}
	return f.aliasLower
}

// addByName indexes fields not marked spelledOnly from start onward; first field wins.
// Under ExactNames, embedded structs are left out so promoted fields take precedence.
func (b *builtStruct) addByName(start int) {
	for i := start; i < len(b.fields); i++ {
		f := &b.fields[i]
		if f.spelledOnly || (b.exact && f.promotes) {
			continue
		}
		k := b.key(f)
		if _, exists := b.byName[k]; !exists {
			b.byName[k] = i
		}
	}
}

// addEmbeddedByName indexes promoting embedded structs into any unoccupied slots
// under ExactNames, matching gofiber/schema's second pass before namesake analysis.
func (b *builtStruct) addEmbeddedByName() {
	for i := range b.fields {
		f := &b.fields[i]
		if f.spelledOnly || !f.promotes {
			continue
		}
		k := b.key(f)
		if _, exists := b.byName[k]; !exists {
			b.byName[k] = i
		}
	}
}

// addNamesakes indexes fields whose names differ only in case from the first
// field in byName (or spelledOnly promoted fields), so an exact spelling reaches them.
func (b *builtStruct) addNamesakes() {
	for i := range b.fields {
		f := &b.fields[i]
		if f.promotes {
			continue
		}
		if !f.spelledOnly {
			if firstIdx, ok := b.byName[b.key(f)]; ok {
				first := &b.fields[firstIdx]
				if first.alias == f.alias || first.promotes {
					continue
				}
			}
		}
		if gIdx, ok := b.byName[f.alias]; ok {
			g := &b.fields[gIdx]
			if g.alias == f.alias && !g.promotes {
				continue // a tag, which under ExactNames comes before a Go name
			}
		}
		if _, exists := b.namesakes[f.alias]; exists {
			continue
		}
		if b.namesakes == nil {
			b.namesakes = make(map[string]int)
		}
		b.namesakes[f.alias] = i
	}
}

// resolvesTo reports whether b resolves b.fields[fi].alias back to index fi.
func (b *builtStruct) resolvesTo(fi int) bool {
	f := &b.fields[fi]
	if idx, ok := b.namesakes[f.alias]; ok {
		return idx == fi
	}
	if idx, ok := b.byName[f.alias]; ok {
		return idx == fi
	}
	if idx, ok := b.byName[f.aliasLower]; ok {
		return idx == fi
	}
	return false
}

// containsAlias reports whether any struct in infos takes the key of f.
// Under ExactNames an embedded struct takes none.
func containsAlias(infos []*builtStruct, f *resolvedField) bool {
	for _, info := range infos {
		if gIdx, ok := info.byName[info.key(f)]; ok && (!info.exact || !info.fields[gIdx].promotes) {
			return true
		}
	}
	return false
}

// containsSpelling reports whether f cannot be promoted as a namesake beside
// the structs in infos (same exact spelling, different depth, or an embedded struct).
func containsSpelling(infos []*builtStruct, f *resolvedField) bool {
	if f.promotes {
		return true
	}
	for _, info := range infos {
		if gIdx, ok := info.byName[info.key(f)]; ok {
			g := &info.fields[gIdx]
			if g.alias == f.alias || g.promotes || g.depth != f.depth {
				return true
			}
		}
		for alias, gIdx := range info.namesakes {
			g := &info.fields[gIdx]
			if alias == f.alias || (g.depth != f.depth && utils.EqualFold(alias, f.alias)) {
				return true
			}
		}
	}
	return false
}

// buildStruct recursively builds struct field metadata matching gofiber/schema's
// own-field, promotion, case-twin, and ExactNames precedence. visiting stops
// cycles and is scoped to the current embedding chain so diamond embeddings are
// walked through each branch.
func buildStruct(t reflect.Type, aliasTag string, customTypes map[reflect.Type]struct{}, visiting map[reflect.Type]struct{}) builtStruct {
	exact := aliasTag == bindingCookie
	b := builtStruct{exact: exact}
	visiting[t] = struct{}{}
	defer delete(visiting, t)

	var embeddedInfos []builtStruct
	for i := range t.NumField() {
		f := t.Field(i)
		alias, tagged := fieldName(&f, aliasTag)
		if alias == "-" {
			continue
		}
		if !isSupportedField(f.Type, customTypes) {
			continue
		}
		fieldType := unwrapType(f.Type)
		isStruct := fieldType.Kind() == reflect.Struct
		whole := isStruct && decodesWhole(fieldType, customTypes)
		_, cyclic := visiting[fieldType]
		leadsBack := f.Anonymous && f.Type.Kind() == reflect.Pointer && isStruct && !whole &&
			reaches(fieldType, t, aliasTag, customTypes, make(map[reflect.Type]struct{}))
		promotes := f.Anonymous && isStruct && !whole && !cyclic && !leadsBack
		if !promotes && !isExported(&f) {
			continue
		}
		b.fields = append(b.fields, resolvedField{
			typ:        fieldType,
			alias:      alias,
			aliasLower: utilsstrings.ToLower(alias),
			depth:      1,
			tagged:     tagged,
			promotes:   promotes,
			whole:      whole,
		})
		if promotes {
			embeddedInfos = append(embeddedInfos, buildStruct(fieldType, aliasTag, customTypes, visiting))
		}
	}

	b.byName = make(map[string]int, len(b.fields))
	b.addByName(0)
	b.addNamesakes()

	own := len(b.fields)
	if len(embeddedInfos) > 0 {
		others := make([]*builtStruct, 0, len(embeddedInfos))
		for i := range embeddedInfos {
			a := &embeddedInfos[i]
			others = others[:0]
			others = append(others, &b)
			for j := range embeddedInfos {
				if j != i {
					others = append(others, &embeddedInfos[j])
				}
			}
			for fi := range a.fields {
				f := &a.fields[fi]
				if containsAlias(others[:1], f) {
					continue // t's own field takes the name in any case (or exact tag under ExactNames)
				}
				shadowed := f.spelledOnly || containsAlias(others, f)
				if !shadowed || (a.resolvesTo(fi) && !containsSpelling(others, f)) {
					pf := *f
					pf.spelledOnly = shadowed
					pf.depth++
					b.fields = append(b.fields, pf)
				}
			}
		}
	}

	b.addByName(own)
	if exact {
		b.addEmbeddedByName()
	}
	b.namesakes = nil
	b.addNamesakes()

	return b
}

func buildFieldInfo(t reflect.Type, aliasTag string) fieldInfo {
	return buildFieldInfoWithConverters(t, aliasTag, nil)
}

func buildFieldInfoWithConverters(t reflect.Type, aliasTag string, customTypes map[reflect.Type]struct{}) fieldInfo {
	built := buildStruct(t, aliasTag, customTypes, make(map[reflect.Type]struct{}))
	info := fieldInfo{
		fields:      make(map[string]fieldEntry, len(built.byName)),
		nestedKinds: make(map[reflect.Kind]struct{}),
		exact:       built.exact,
	}

	for k, idx := range built.byName {
		f := &built.fields[idx]
		if built.exact && f.promotes {
			continue // ExactNames never resolves a key through an embedded struct's name
		}
		info.fields[k] = fieldEntry{typ: f.typ, tagged: f.tagged, whole: f.whole}
	}
	if len(built.namesakes) > 0 {
		info.namesakes = make(map[string]fieldEntry, len(built.namesakes))
		for alias, idx := range built.namesakes {
			f := &built.fields[idx]
			info.namesakes[alias] = fieldEntry{typ: f.typ, tagged: f.tagged, whole: f.whole}
		}
	}

	if built.exact {
		// Record refused spellings (other cases of tagged fields and embedded
		// struct names) as nil-type sentinels so ExactNames refuses them
		// instead of falling back to nestedKinds.
		for i := range built.fields {
			f := &built.fields[i]
			if !f.promotes && !f.tagged {
				continue
			}
			if _, exists := info.fields[f.aliasLower]; !exists {
				info.fields[f.aliasLower] = fieldEntry{}
			}
		}
	}

	for i := range built.fields {
		f := &built.fields[i]
		if f.promotes {
			continue
		}
		if f.depth > 1 {
			info.nestedKinds[f.typ.Kind()] = struct{}{}
			continue
		}
		if f.typ.Kind() == reflect.Struct && !f.whole {
			for j := range f.typ.NumField() {
				sf := f.typ.Field(j)
				sfType := unwrapType(sf.Type)
				if !isExported(&sf) && (!sf.Anonymous || sfType.Kind() != reflect.Struct) {
					continue
				}
				info.nestedKinds[sfType.Kind()] = struct{}{}
			}
		}
	}

	return info
}

// typeID identifies a type by the address of its descriptor, which is stable
// and unique for the life of the program. It is the data word of the
// interface, read directly: reflect.ValueOf(t).Pointer() yields the same
// word at several times the cost, and this runs for every key of every
// bound request.
func typeID(t reflect.Type) uintptr {
	return (*[2]uintptr)(unsafe.Pointer(&t))[1] //nolint:gosec // G103: reading the interface's data word, see above
}

// slot returns the direct-mapped slot a type hashes to.
func (c *fieldCache) slot(t reflect.Type) *atomic.Pointer[fieldInfo] {
	return &c.slots[(typeID(t)>>4)&(fieldCacheSlots-1)]
}

// get returns the field information of a struct type, building it on first use.
func (c *fieldCache) get(t reflect.Type, aliasTag string) (*fieldInfo, bool) {
	id := typeID(t)
	slot := &c.slots[(id>>4)&(fieldCacheSlots-1)]
	if info := slot.Load(); info != nil && info.id == id {
		return info, true
	}

	val, ok := c.types.Load(t)
	if !ok {
		info := buildFieldInfoWithConverters(t, aliasTag, c.customTypes)
		info.id = id
		val, _ = c.types.LoadOrStore(t, &info)
	}

	info, ok := val.(*fieldInfo)
	if ok {
		slot.Store(info)
	}
	return info, ok
}

// nextKeySegment returns the next segment of a key in dot, bracket or mixed
// notation ("a.b", "a[b]", "a[b].c") and the remainder; empty segments are skipped.
func nextKeySegment(key string) (segment, rest string, ok bool) { //nolint:nonamedreturns // gocritic unnamedResult requires naming the three results for clarity
	for key != "" {
		i := 0
		for i < len(key) && key[i] != '.' && key[i] != '[' && key[i] != ']' {
			i++
		}
		segment, rest := key[:i], key[i:]
		if rest != "" {
			rest = rest[1:]
		}
		if segment != "" {
			return segment, rest, true
		}
		key = rest
	}

	return "", "", false
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// structKeyKind reports whether the field a key names in a struct type has the
// given kind. An unknown first segment falls back to the coarse nested-kind
// check. t is a struct type; equalFieldType has established that.
func structKeyKind(cache *fieldCache, t reflect.Type, kind reflect.Kind, key, aliasTag string) bool {
	segment, rest, ok := nextKeySegment(key)
	if !ok {
		return kind == reflect.Struct
	}
	// A key naming a field of this struct directly is the common case: resolve
	// it without entering the multi-segment walk.
	if rest == "" {
		info, found := cache.get(t, aliasTag)
		if !found {
			return false
		}
		if e, resolved := info.resolve(segment); resolved {
			return e.typ != nil && e.typ.Kind() == kind
		}
		_, nested := info.nestedKinds[kind]
		return nested
	}

	exact := aliasTag == bindingCookie
	cur, curKind := t, reflect.Struct
	first := true
	for {
		nextSegment, nextRest, hasMore := nextKeySegment(rest)

		switch curKind {
		case reflect.Struct:
			info, found := cache.get(cur, aliasTag)
			if !found {
				return false
			}
			e, resolved := info.resolve(segment)
			if !resolved {
				if first {
					_, nested := info.nestedKinds[kind]
					return nested
				}
				return false
			}
			if e.typ == nil || (hasMore && e.whole) {
				return false
			}
			cur = e.typ
		case reflect.Slice, reflect.Array:
			// Elements are addressed by index before their fields. Under
			// ExactNames, schema rejects leading zeros (e.g. "00").
			if !isDigits(segment) || (exact && len(segment) > 1 && segment[0] == '0') {
				return false
			}
			cur = unwrapType(cur.Elem())
		case reflect.Map:
			// The decoder reads the rest of the key as one map key.
			return unwrapType(cur.Elem()).Kind() == kind
		default:
			// A scalar has nothing below it.
			return false
		}
		curKind = cur.Kind()

		if !hasMore {
			break
		}
		segment, rest = nextSegment, nextRest
		first = false
	}

	return curKind == kind
}

// resolve returns the field a key segment names within this struct, honoring
// exact case-twin matches before falling back to case-folded lookup. When ok
// is true and entry.typ is nil, the segment is a spelling explicitly refused
// by ExactNames (wrong case of a tagged field or an embedded struct name) and
// must not fall back to nestedKinds.
func (info *fieldInfo) resolve(segment string) (fieldEntry, bool) {
	if info.namesakes != nil {
		if e, ok := info.namesakes[segment]; ok {
			return e, true
		}
	}
	if e, ok := info.fields[segment]; ok {
		return e, true
	}
	if len(segment) <= maxFoldSegmentLen {
		var buf [maxFoldSegmentLen]byte
		if !foldASCIILower(buf[:], segment) {
			return fieldEntry{}, false
		}
		if e, ok := info.fields[string(buf[:len(segment)])]; ok {
			if info.exact && e.tagged {
				return fieldEntry{}, true
			}
			return e, true
		}
		return fieldEntry{}, false
	}
	lower := utilsstrings.ToLower(segment)
	if lower == segment {
		return fieldEntry{}, false
	}
	if e, ok := info.fields[lower]; ok {
		if info.exact && e.tagged {
			return fieldEntry{}, true
		}
		return e, true
	}
	return fieldEntry{}, false
}

// equalFieldType reports whether the value bound under key can hold the pieces
// of a split value: a slice field of a struct, or a slice-valued map.
func equalFieldType(out any, kind reflect.Kind, key, aliasTag string) bool {
	if out == nil {
		return false
	}

	// The type answers everything here; a reflect.Value is only taken to tell
	// a nil map from one the decoder can fill.
	typ := reflect.TypeOf(out)
	typKind := typ.Kind()
	isPointer := typKind == reflect.Pointer
	for typKind == reflect.Pointer {
		typ = typ.Elem()
		typKind = typ.Kind()
	}

	switch typKind {
	case reflect.Map:
		// Only a slice-valued map can hold more than one value per key. A nil
		// map counts when a pointer to it was passed, since the decoder
		// allocates it before filling it; a nil one by value stays unfillable.
		if !isPointer && reflect.ValueOf(out).IsNil() {
			return false
		}
		return typ.Key().Kind() == reflect.String &&
			typ.Elem().Kind() == reflect.Slice && kind == reflect.Slice
	case reflect.Struct:
		// A struct is decoded through a pointer; a plain value cannot be set.
		if !isPointer {
			return false
		}
	default:
		return false
	}

	return structKeyKind(getFieldCache(aliasTag), typ, kind, key, aliasTag)
}

// FilterFlags returns the media type value by trimming any parameters from a Content-Type header.
// The media type ends at the ';' or the space or tab before it, as fasthttp's form readers end it.
func FilterFlags(content string) string {
	if i := utils.IndexAny3(content, ' ', '\t', ';'); i >= 0 {
		return content[:i]
	}
	return content
}

// bindKey returns key as the binders file it: rewritten from bracket notation
// to dots when the source supports that notation and key uses it.
func bindKey(key string, supportBracketNotation bool) (string, error) { //nolint:revive // the flag is the source's setting
	if supportBracketNotation && strings.IndexByte(key, '[') >= 0 {
		return parseParamSquareBrackets(key)
	}
	return key, nil
}

// bindFiles files a multipart form's headers under key, which is rewritten
// from bracket notation as a form's value keys are.
func bindFiles(files map[string][]*multipart.FileHeader, key string, headers []*multipart.FileHeader) error {
	key, err := bindKey(key, true)
	if err != nil {
		return err
	}
	files[key] = append(files[key], headers...)
	return nil
}

// bindData is what a string binder files the values it reads under, pooled
// so that filing a value costs no allocation of its own. What it keeps
// depends on the destination, see bindMode: a struct is decoded straight from
// the key/value pairs in the order read, a map[string]string gets the last
// value of each key, and any other map gets the source map parseToMap copies.
type bindData struct {
	// values is the source map, for a map destination other than a
	// map[string]string
	values map[string][]string
	// last is the last value filed under each key, for a map[string]string
	// destination
	last map[string]string
	// seen is the names a source whose first value wins has filed past the
	// first len(few), see firstOf
	seen map[string]struct{}
	// few is the first names firstOf saw, nFew of them
	few [8]string
	// keys and pairValues are the pairs, for a struct destination
	keys, pairValues []string
	// names is a multipart form's part names, sorted
	names []string
	nFew  int
	mode  bindMode
}

// bindMode is how a bindData keeps what is filed in it.
type bindMode uint8

const (
	// bindPairs keeps key/value pairs for schema.Decoder.DecodeValues, which
	// groups them itself: nothing has to build or hash a map.
	bindPairs bindMode = iota
	// bindMap keeps a map of the values filed under each key, appended as
	// any slice is: a map of slices keeps those slices (see parseToMap).
	bindMap
	// bindLast keeps the last value filed under each key, which is all
	// parseToMap puts in a map[string]string: its other values need no
	// slice to be kept in.
	bindLast
)

// bindModeFor returns how a bind into out keeps its values. It dispatches as
// parse does: a map with string keys, or a pointer to one, gets a map, and
// everything else is decoded as a struct.
func bindModeFor(out any) bindMode {
	switch out.(type) {
	case *map[string][]string, map[string][]string:
		return bindMap
	case *map[string]string, map[string]string:
		return bindLast
	}
	t := reflect.TypeOf(out)
	if t == nil {
		return bindPairs
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Map || t.Key().Kind() != reflect.String {
		return bindPairs
	}
	return bindMap
}

// parse decodes what was filed into out.
func (d *bindData) parse(aliasTag string, out any) error {
	switch d.mode {
	case bindPairs:
		return parseValuesToStruct(aliasTag, out, d.keys, d.pairValues)
	case bindLast:
		return parseLast(aliasTag, out, d.last)
	default:
		return parse(aliasTag, out, d.values)
	}
}

// bind files value under key: a key in bracket notation is rewritten to dots
// first when supportBracketNotation is set, and a comma-separated value is
// split when splitting is on and the key names a slice.
func (d *bindData) bind(aliasTag string, out any, key, value string, enableSplitting, supportBracketNotation bool) error { //nolint:revive // the flags are the binder's settings
	key, err := bindKey(key, supportBracketNotation)
	if err != nil {
		return err
	}
	d.split(aliasTag, out, key, value, enableSplitting)
	return nil
}

// bindAll is bind for several values of one key, rewriting the key once.
func (d *bindData) bindAll(aliasTag string, out any, key string, values []string, enableSplitting, supportBracketNotation bool) error { //nolint:revive // the flags are the binder's settings
	key, err := bindKey(key, supportBracketNotation)
	if err != nil {
		return err
	}
	for _, value := range values {
		d.split(aliasTag, out, key, value, enableSplitting)
	}
	return nil
}

// maxSplitKeyBytes is the longest key whose value is split: every piece is filed
// under the whole key, so splitting costs the key's length times its commas.
const maxSplitKeyBytes = 1 << 10

// split files value under key, split at its commas when splitting is on and
// the key, at most maxSplitKeyBytes long, names a slice of out's.
func (d *bindData) split(aliasTag string, out any, key, value string, enableSplitting bool) { //nolint:revive // the flag is the binder's setting
	if enableSplitting && len(key) <= maxSplitKeyBytes && strings.IndexByte(value, ',') >= 0 &&
		equalFieldType(out, reflect.Slice, key, aliasTag) {
		// A header value is a comma-separated list (RFC 9110 Section 5.6.1): its
		// elements carry no surrounding OWS, and empty ones are ignored. Quoted
		// strings are not parsed, so a comma inside one still splits.
		list := aliasTag == bindingHeader || aliasTag == bindingRespHeader
		added := false
		for v := range strings.SplitSeq(value, ",") {
			if list {
				if v = headerlist.TrimOWS(v); v == "" {
					continue
				}
			}
			d.add(key, v)
			added = true
		}
		if !added {
			// Only empty elements: bind it as an empty value, so that the header
			// still replaces what was bound.
			d.add(key, "")
		}
		return
	}
	d.add(key, value)
}

// firstOf reports whether name is new to this bind. A map destination files each name under itself and is looked up;
// for a struct the first names are scanned in few, which costs less than hashing them, and past len(few) the map holds
// them all, so a long list stays linear.
func (d *bindData) firstOf(name string) bool {
	switch d.mode {
	case bindMap:
		_, filed := d.values[name]
		return !filed
	case bindLast:
		_, filed := d.last[name]
		return !filed
	default:
	}
	if len(d.seen) == 0 {
		if slices.Contains(d.few[:d.nFew], name) {
			return false
		}
		if d.nFew < len(d.few) {
			d.few[d.nFew] = name
			d.nFew++
			return true
		}
		if d.seen == nil {
			d.seen = make(map[string]struct{}, 2*len(d.few))
		}
		for _, f := range d.few {
			d.seen[f] = struct{}{}
		}
	}
	n := len(d.seen)
	d.seen[name] = struct{}{}
	return len(d.seen) > n
}

// filedNames returns how many names a map destination holds.
func (d *bindData) filedNames() int {
	if d.mode == bindLast {
		return len(d.last)
	}
	return len(d.values)
}

// add appends value to the values of key.
func (d *bindData) add(key, value string) {
	switch d.mode {
	case bindPairs:
		d.keys = append(d.keys, key)
		d.pairValues = append(d.pairValues, value)
	case bindLast:
		d.last[key] = value
	default:
		d.values[key] = append(d.values[key], value)
	}
}
