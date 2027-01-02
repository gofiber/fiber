package binder

import (
	"cmp"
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

// tags is used to classify the decoders; a tag's position is its index in
// decoderSet
var tags = [...]string{bindingHeader, bindingRespHeader, bindingCookie, bindingQuery, bindingForm, bindingURI}

// decoderSet holds the decoders of each tag, at the tag's index in tags. A set
// is never replaced in part once published: SetParserDecoder publishes a new
// one, so a bind finds its decoders with one atomic load instead of the read
// lock every bind used to take, whose shared reader count every core contended
// on.
type decoderSet [len(tags)]tagDecoders

// tagDecoders decodes the keys of one tag.
type tagDecoders struct {
	// flat decodes every bind without a key that has a dot. Decoders can be
	// shared, and what one keeps for such keys is bounded by the types it
	// decodes into, whatever keys a client sends.
	flat *schema.Decoder
	// nested has a pooledDecoder for each of the other binds.
	nested sync.Pool
}

var (
	// decoders is the published decoderSet
	decoders atomic.Pointer[decoderSet]
	// decodersMu serializes SetParserDecoder
	decodersMu sync.Mutex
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

func getDecoders(tag string) *tagDecoders {
	if i := tagIndex(tag); i >= 0 {
		return &decoders.Load()[i]
	}
	panic(fmt.Sprintf("decoders not initialized for tag %q", tag))
}

// newDecoderSet returns a decoderSet whose decoders are built with parserConfig.
func newDecoderSet(parserConfig ParserConfig) *decoderSet {
	set := new(decoderSet)
	for i, tag := range tags {
		set[i].flat = newDecoder(tag, parserConfig)
		set[i].nested.New = func() any { return newPooledDecoder(tag, parserConfig) }
	}
	return set
}

// SetParserDecoder allow globally change the option of form decoder, update decoders
func SetParserDecoder(parserConfig ParserConfig) {
	decodersMu.Lock()
	defer decodersMu.Unlock()

	decoders.Store(newDecoderSet(parserConfig))
}

func newDecoder(aliasTag string, parserConfig ParserConfig) *schema.Decoder {
	decoder := schema.NewDecoder()
	decoder.IgnoreUnknownKeys(parserConfig.IgnoreUnknownKeys)
	// Bake the per-source tag once (a set has decoders for each tag); doing it per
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
	return decoder
}

func newPooledDecoder(aliasTag string, parserConfig ParserConfig) *pooledDecoder {
	return &pooledDecoder{Decoder: newDecoder(aliasTag, parserConfig), types: make(map[reflect.Type]*boundType)}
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
	decoders.Store(newDecoderSet(ParserConfig{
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
	if g := guardFileHeaders(aliasTag, out, files); g != nil {
		defer g.restore(out)
	}

	// Get decoder from pool
	pool := &getDecoders(aliasTag).nested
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

	// Alias tag is baked in at build time (see newDecoder); setting it here
	// would reset the decoder's type cache on every request.
	return ownKeys(schemaDecoder.Decode(out, data, files...))
}

// ownKeys copies the request keys a decode error names, which lie in buffers that the next request overwrites: the
// application may keep the error, and its text is only built when it is asked for.
func ownKeys(err error) error {
	multiErr, ok := err.(schema.MultiError) //nolint:errorlint // schema returns it unwrapped
	if !ok {
		return err
	}
	owned := make(schema.MultiError, len(multiErr))
	for key, fieldErr := range multiErr {
		key = strings.Clone(key)
		switch e := fieldErr.(type) { //nolint:errorlint // as above
		case schema.ConversionError:
			e.Key = strings.Clone(e.Key)
			fieldErr = e
		case schema.UnknownKeyError:
			e.Key = strings.Clone(e.Key)
			fieldErr = e
		}
		owned[key] = fieldErr
	}
	return owned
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
	if g := guardFileHeaders(aliasTag, out, files); g != nil {
		defer g.restore(out)
	}

	d := getDecoders(aliasTag)
	if !anyNested(keys, files) {
		return ownKeys(d.flat.DecodeValues(out, keys, values, files...))
	}

	schemaDecoder := d.nested.Get().(*pooledDecoder) //nolint:errcheck,forcetypeassert // not needed
	defer putDecoder(&d.nested, schemaDecoder)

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

	return ownKeys(schemaDecoder.DecodeValues(out, keys, values, files...))
}

// anyNested reports whether one of keys, or of those of files, has a dot, as each does that
// leads below a field.
func anyNested(keys []string, files []map[string][]*multipart.FileHeader) bool {
	for _, key := range keys {
		if strings.IndexByte(key, '.') >= 0 {
			return true
		}
	}
	for _, f := range files {
		for key := range f {
			if strings.IndexByte(key, '.') >= 0 {
				return true
			}
		}
	}
	return false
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

// parseParamSquareBrackets rewrites the brackets of a name to dots: foo[bar] is foo.bar. An empty pair marks a list at
// the end of the name and is dropped there. Anywhere else it stays, so that the name matches no field.
func parseParamSquareBrackets(k string) (string, error) {
	k = strings.TrimSuffix(k, "[]")
	out := make([]byte, 0, 64) // stays on the stack unless the key is longer
	openBracketsCount := 0

	for i := 0; i < len(k); i++ {
		b := k[i]
		if b == '[' {
			if i+1 < len(k) && k[i+1] == ']' {
				out = append(out, "[]"...)
				i++
				continue
			}
			openBracketsCount++
			out = append(out, '.')
			continue
		}

		if b == ']' {
			openBracketsCount--
			if openBracketsCount < 0 {
				return "", ErrUnmatchedBrackets
			}
			continue
		}

		out = append(out, b)
	}

	if openBracketsCount > 0 {
		return "", ErrUnmatchedBrackets
	}

	return string(out), nil
}

func isExported(f *reflect.StructField) bool {
	if f == nil {
		return false
	}
	return f.PkgPath == ""
}

var textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()

// decodesWhole reports whether schema decodes a struct from its own key, so none of its fields is promoted.
func decodesWhole(t reflect.Type) bool {
	return t.Implements(textUnmarshalerType) || reflect.PointerTo(t).Implements(textUnmarshalerType)
}

// fieldName returns the lowercased name a field is matched by: the alias from
// its tag, or the Go field name when the tag carries none.
func fieldName(f *reflect.StructField, aliasTag string) string {
	if f == nil {
		return ""
	}
	return utilsstrings.ToLower(fieldAlias(f, aliasTag))
}

// fieldAlias is fieldName as it is written.
func fieldAlias(f *reflect.StructField, aliasTag string) string {
	name, _, _ := utils.CutByte(f.Tag.Get(aliasTag), ',')
	return cmp.Or(name, f.Name)
}

// fieldInfo describes how the keys of one struct type resolve to fields, so a
// slice field can be told from a scalar sharing a struct with one. Cached per type.
type fieldInfo struct {
	fields      map[string]reflect.Type
	embedded    map[string]reflect.Type
	promoted    map[string]promotedField
	kinds       map[string]reflect.Kind
	nestedKinds map[reflect.Kind]struct{}
	id          uintptr // typeID of the type it describes, which the slot of the cache is checked against
}

type promotedField struct {
	typ   reflect.Type
	depth int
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
	slots [fieldCacheSlots]atomic.Pointer[fieldInfo]
	types sync.Map // reflect.Type -> *fieldInfo
}

// fieldCacheSlots is a power of two, so a slot is a mask rather than a division.
const fieldCacheSlots = 64

var (
	headerFieldCache     fieldCache
	respHeaderFieldCache fieldCache
	cookieFieldCache     fieldCache
	queryFieldCache      fieldCache
	formFieldCache       fieldCache
	uriFieldCache        fieldCache
)

func getFieldCache(aliasTag string) *fieldCache {
	switch aliasTag {
	case bindingHeader:
		return &headerFieldCache
	case bindingRespHeader:
		return &respHeaderFieldCache
	case bindingCookie:
		return &cookieFieldCache
	case bindingForm:
		return &formFieldCache
	case bindingURI:
		return &uriFieldCache
	case bindingQuery:
		return &queryFieldCache
	}

	panic("unknown alias tag: " + aliasTag)
}

func buildFieldInfo(t reflect.Type, aliasTag string) fieldInfo {
	info := fieldInfo{
		fields:      make(map[string]reflect.Type),
		embedded:    make(map[string]reflect.Type),
		promoted:    make(map[string]promotedField),
		nestedKinds: make(map[reflect.Kind]struct{}),
	}

	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name := fieldName(&f, aliasTag)
		if name == "-" {
			continue
		}
		fieldType := unwrapType(f.Type)
		if f.Anonymous && fieldType.Kind() == reflect.Struct {
			info.embedded[name] = fieldType
			if !decodesWhole(fieldType) {
				info.collectPromoted(fieldType, aliasTag, 1, map[reflect.Type]struct{}{t: {}})
			}
			continue
		}
		if !isExported(&f) {
			continue
		}

		info.fields[name] = fieldType
		if fieldType.Kind() == reflect.Struct {
			for j := 0; j < fieldType.NumField(); j++ {
				sf := fieldType.Field(j)
				sfType := unwrapType(sf.Type)
				if !isExported(&sf) && (!sf.Anonymous || sfType.Kind() != reflect.Struct) {
					continue
				}
				info.nestedKinds[sfType.Kind()] = struct{}{}
			}
		}
	}

	for _, p := range info.promoted {
		if p.typ != nil {
			info.nestedKinds[p.typ.Kind()] = struct{}{}
		}
	}
	info.resolveKinds()

	return info
}

// resolveKinds records what resolve answers for a key naming a single field, so
// that common lookup costs one map hit rather than a walk down the type. It asks
// resolve rather than reading the maps, keeping the precedence in one place; an
// unresolvable name is kept as reflect.Invalid, which a missing one is not.
func (info *fieldInfo) resolveKinds() {
	info.kinds = make(map[string]reflect.Kind, len(info.fields)+len(info.embedded)+len(info.promoted))
	record := func(name string) {
		if _, done := info.kinds[name]; done {
			return
		}
		kind := reflect.Invalid
		if t, ok := info.resolve(name, false); ok {
			kind = t.Kind()
		}
		info.kinds[name] = kind
	}
	for name := range info.fields {
		record(name)
	}
	for name := range info.embedded {
		record(name)
	}
	for name := range info.promoted {
		record(name)
	}
}

// collectPromoted records the fields of an embedded struct, and of the structs
// it embeds, as promoted fields of the outer type. visited stops cycles, and is
// scoped to the path being walked: a type two sibling branches both embed has
// to be seen through each of them for the alias to come out ambiguous.
func (info *fieldInfo) collectPromoted(t reflect.Type, aliasTag string, depth int, visited map[reflect.Type]struct{}) {
	if _, seen := visited[t]; seen {
		return
	}
	visited[t] = struct{}{}
	defer delete(visited, t)

	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name := fieldName(&f, aliasTag)
		if name == "-" {
			continue
		}
		fieldType := unwrapType(f.Type)
		if f.Anonymous && fieldType.Kind() == reflect.Struct {
			if !decodesWhole(fieldType) {
				info.collectPromoted(fieldType, aliasTag, depth+1, visited)
			}
			continue
		}
		if !isExported(&f) {
			continue
		}

		switch existing, ok := info.promoted[name]; {
		case !ok || existing.depth > depth:
			info.promoted[name] = promotedField{typ: fieldType, depth: depth}
		case existing.depth == depth:
			// Declared at the same depth by two embedded structs: ambiguous.
			info.promoted[name] = promotedField{depth: depth}
		}
	}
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
		info := buildFieldInfo(t, aliasTag)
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
	// A key naming a field of this struct directly is the common case, and
	// resolveKinds already answered it: no walk down the type, and no second
	// pass over the key to find out there is nothing after this segment.
	if rest == "" {
		info, found := cache.get(t, aliasTag)
		if !found {
			return false
		}
		if k, resolved := info.kinds[segment]; resolved && k != reflect.Invalid {
			return k == kind
		}
		_, ok := info.nestedKinds[kind]
		return ok
	}
	// One segment of lookahead: whether a segment has more after it decides how
	// an embedded struct's own alias resolves, and it ends the walk. The kind
	// travels with the type, so each level asks it once.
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
			next, resolved := info.resolve(segment, hasMore)
			if !resolved {
				if first {
					_, ok := info.nestedKinds[kind]
					return ok
				}
				return false
			}
			cur = next
		case reflect.Slice, reflect.Array:
			// Elements are addressed by index before their fields.
			if !isDigits(segment) {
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

// resolve returns the type a key segment names within this struct: its own
// fields first, then an embedded struct's alias or a promoted field.
func (info *fieldInfo) resolve(segment string, hasMore bool) (reflect.Type, bool) { //nolint:revive // flag-parameter: hasMore is the position of the segment in the key, not a mode switch
	if t, ok := info.fields[segment]; ok {
		return t, true
	}
	if hasMore {
		if t, ok := info.embedded[segment]; ok {
			return t, true
		}
	}
	if p, ok := info.promoted[segment]; ok {
		if p.typ == nil {
			// Ambiguous alias: treated as unresolved.
			return nil, false
		}
		return p.typ, true
	}
	if t, ok := info.embedded[segment]; ok {
		return t, true
	}

	return nil, false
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

	// Lower the key only once a struct lookup is needed.
	return structKeyKind(getFieldCache(aliasTag), typ, kind, utilsstrings.ToLower(key), aliasTag)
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
