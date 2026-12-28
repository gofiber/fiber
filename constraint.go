package fiber

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gofiber/utils/v2"
	"github.com/gofiber/utils/v2/swar"
	"github.com/google/uuid"
)

type regexMatcher interface {
	MatchString(s string) bool
}

var (
	regexMatcherType = reflect.TypeFor[regexMatcher]()
	stringType       = reflect.TypeFor[string]()
)

func isNilRegexMatcher(matcher regexMatcher) bool {
	if matcher == nil {
		return true
	}
	matcherValue := reflect.ValueOf(matcher)
	switch matcherValue.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return matcherValue.IsNil()
	default:
		return false
	}
}

func compileRegex(handler any, pattern string) regexMatcher {
	if deferring, ok := handler.(*deferringRegexHandler); ok {
		return deferring.stub(pattern)
	}
	result := reflect.ValueOf(handler).Call([]reflect.Value{reflect.ValueOf(pattern)})
	matcher, ok := reflect.TypeAssert[regexMatcher](result[0])
	if !ok {
		panic("fiber: Config.RegexHandler return type must support MatchString(string) bool")
	}
	if isNilRegexMatcher(matcher) {
		panic("fiber: Config.RegexHandler must not return nil")
	}
	return matcher
}

// deferringRegexHandler stands in for a RegexHandler where routes are parsed under an app's router lock, as
// when an app expands its mounts at startup. The handler is user code that may call locking App methods
// (GetRoutes, RegisterCustomConstraint), so it is not called there: each pattern gets a deferredConstraint,
// compiled once the lock is released (resolveDeferredConstraints), or at its first match at the latest. The
// Analyze of a custom constraint parsed there is user code too, and is deferred the same way.
type deferringRegexHandler struct {
	handler any
	pending *[]*deferredConstraint // the caller holds the lock that guards it; nil defers the regex() matchers alone
}

func (d *deferringRegexHandler) stub(pattern string) regexMatcher {
	stub := &deferredConstraint{handler: d.handler, pattern: pattern}
	if d.pending != nil {
		*d.pending = append(*d.pending, stub)
	}
	return stub
}

// deferredConstraint is the user code a constraint parsed under a router lock waits to run, see
// deferringRegexHandler: the RegexHandler call of a regex() matcher, or the Analyze of a custom constraint.
type deferredConstraint struct {
	handler     any
	matcher     regexMatcher
	recovered   any                // what the handler panicked with, re-raised by every later use
	analyzer    ConstraintAnalyzer // a custom constraint's own Analyze; nil for a regex() matcher
	analyzeErr  error              // what analyzer returned: the constraint then gets no typed data, as at registration
	pattern     string
	args        []string      // the arguments analyzer reads
	constraints []*Constraint // the constraints built on it, given the result once it is resolved
	once        sync.Once
}

func (d *deferredConstraint) resolve() regexMatcher {
	d.once.Do(func() {
		defer func() { d.recovered = recover() }()
		if d.analyzer != nil {
			_, d.analyzeErr = d.analyzer.Analyze(d.args)
			return
		}
		d.matcher = compileRegex(d.handler, d.pattern)
	})
	if d.recovered != nil {
		panic(d.recovered)
	}
	return d.matcher
}

// MatchString implements regexMatcher.
func (d *deferredConstraint) MatchString(s string) bool {
	return d.resolve().MatchString(s)
}

// resolveDeferredConstraints compiles deferred matchers, then sets RegexCompiler on their constraints under app's
// router lock, as newConstraint does for the default engine. The caller holds no router lock.
func (app *App) resolveDeferredConstraints(pending []*deferredConstraint) {
	if len(pending) == 0 {
		return
	}
	for i, stub := range pending {
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					// The failed matcher and the ones after it stay pending, so the next start fails or compiles them.
					app.mutex.Lock()
					app.mountFields.deferredConstraints = append(slices.Clone(pending[i:]), app.mountFields.deferredConstraints...)
					app.mutex.Unlock()
					panic(recovered)
				}
			}()
			stub.resolve()
		}()
	}
	app.mutex.Lock()
	defer app.mutex.Unlock()
	for _, stub := range pending {
		if stub.analyzer != nil {
			for _, c := range stub.constraints {
				// The stub held the constraint's place in its typed data until Analyze ran; a failed Analyze leaves no
				// typed data, as the same failure at registration does.
				if len(c.typedData) == 2 && c.typedData[1] == any(stub) {
					c.typedData = c.typedData[:1:1]
					if stub.analyzeErr != nil {
						c.typedData = nil
					}
				}
			}
			continue
		}
		re, isRegexp := stub.matcher.(*regexp.Regexp)
		for _, c := range stub.constraints {
			// The compiled matcher replaces the stub, so a request never goes through its sync.Once.
			if len(c.typedData) > 0 && c.typedData[0] == regexMatcher(stub) {
				c.typedData = []any{stub.matcher}
			}
			if isRegexp {
				c.RegexCompiler = re
			}
		}
	}
}

func validateRegexHandler(handler any) any {
	if handler == nil {
		return regexp.MustCompile
	}
	handlerValue := reflect.ValueOf(handler)
	handlerType := handlerValue.Type()
	if handlerType.Kind() != reflect.Func || handlerValue.IsNil() {
		panic("fiber: Config.RegexHandler must be a non-nil function")
	}
	if handlerType.NumIn() != 1 || handlerType.In(0) != stringType || handlerType.NumOut() != 1 {
		panic("fiber: Config.RegexHandler must have signature func(string) T")
	}
	if !handlerType.Out(0).Implements(regexMatcherType) {
		panic("fiber: Config.RegexHandler return type must support MatchString(string) bool")
	}
	return handler
}

// ConstraintHandler is the interface that all constraints must implement.
// Built-in and custom constraints are treated uniformly through this interface.
type ConstraintHandler interface {
	// Name returns the constraint identifier used in route patterns (e.g. "int", "minLen", "regex").
	Name() string

	// Execute validates a request parameter value against the constraint.
	// param is the request parameter value to check.
	// data contains the pre-typed constraint data produced by Analyze() at registration time.
	Execute(param string, data []any) bool
}

// ConstraintAnalyzer is an optional interface that constraints can implement
// to preprocess data at route registration time. The returned values are stored
// in Constraint.Data and passed to Execute() on every request, avoiding repeated parsing.
type ConstraintAnalyzer interface {
	// Analyze preprocesses constraint data at route registration time.
	// Returns pre-typed values that will be stored in Constraint.Data.
	Analyze(args []string) ([]any, error)
}

// CustomConstraint is the legacy interface for user-defined constraints.
// It is kept for backward compatibility. CustomConstraint implementations
// are automatically wrapped to satisfy the ConstraintHandler interface.
type CustomConstraint interface {
	Name() string
	Execute(param string, args ...string) bool
}

type customConstraintWrapper struct {
	CustomConstraint
	// deferred, when set, holds the route being parsed under a router lock: Analyze is then left for after it.
	deferred *[]*deferredConstraint
}

func (w *customConstraintWrapper) Analyze(args []string) ([]any, error) {
	parsedArgs := args
	// A regex pattern keeps the text as written, including backslashes and
	// commas, like the built-in regex constraint.
	if !utils.EqualFold(w.CustomConstraint.Name(), ConstraintRegex) {
		parsedArgs = parseConstraintArgs(args)
	}
	if analyzer, ok := w.CustomConstraint.(ConstraintAnalyzer); ok && w.deferred != nil {
		stub := &deferredConstraint{analyzer: analyzer, args: parsedArgs}
		*w.deferred = append(*w.deferred, stub)
		return []any{parsedArgs, stub}, nil // Execute reads only the arguments; the stub marks the constraint to settle
	}
	if analyzer, ok := w.CustomConstraint.(ConstraintAnalyzer); ok {
		if _, err := analyzer.Analyze(parsedArgs); err != nil {
			return nil, err
		}
	}
	return []any{parsedArgs}, nil
}

func (w *customConstraintWrapper) Execute(param string, data []any) bool {
	if len(data) > 0 {
		if args, ok := data[0].([]string); ok {
			return w.CustomConstraint.Execute(param, args...)
		}
	}
	return w.CustomConstraint.Execute(param)
}

func stringArgsToAny(args []string) []any {
	raw := make([]any, len(args))
	for i, a := range args {
		raw[i] = a
	}
	return raw
}

func parseConstraintArgs(args []string) []string {
	if len(args) != 1 {
		return args
	}
	parsed := splitNonEscaped(args[0], paramConstraintDataSeparator)
	for i := range parsed {
		parsed[i] = RemoveEscapeChar(parsed[i])
	}
	return parsed
}

// errConstraintIntArg is returned for a numeric constraint argument that is not an integer.
var errConstraintIntArg = errors.New("parse constraint arg: not an integer")

// parseConstraintInt reads a numeric constraint argument. Surrounding whitespace is
// ignored, so `range(1, 10)` means the same as `range(1,10)`.
func parseConstraintInt(arg string) (int, error) {
	n, err := utils.ParseNativeInt(utils.TrimSpace(arg))
	if err != nil {
		return 0, errConstraintIntArg
	}
	return n, nil
}

// builtinConstraints is the registry of all built-in constraint handlers.
var builtinConstraints = []ConstraintHandler{
	intConstraintType{},
	boolConstraintType{},
	floatConstraintType{},
	alphaConstraintType{},
	datetimeConstraintType{},
	guidConstraintType{},
	minLenConstraintType{},
	maxLenConstraintType{},
	lenConstraintType{},
	betweenLenConstraintType{},
	minConstraintType{},
	maxConstraintType{},
	rangeConstraintType{},
}

// findConstraintHandler looks up a constraint handler by name from the merged
// list of custom and built-in constraints. Custom constraints take priority.
func findConstraintHandler(name string, regexHandler any, customs []CustomConstraint) ConstraintHandler {
	for _, cc := range customs {
		if cc.Name() == name {
			wrapper := &customConstraintWrapper{CustomConstraint: cc}
			if deferring, ok := regexHandler.(*deferringRegexHandler); ok {
				wrapper.deferred = deferring.pending
			}
			return wrapper
		}
	}
	// A built-in name matches however the pattern spells it: the pattern is now
	// adopted as written, where it used to arrive lowercased. Custom constraints
	// keep the exact match above, so two customs differing only in case stay
	// distinct and a custom cannot capture a built-in name in another case.
	if utils.EqualFold(name, ConstraintRegex) {
		return regexConstraintType{regexHandler: regexHandler}
	}
	for _, bc := range builtinConstraints {
		if utils.EqualFold(bc.Name(), name) {
			return bc
		}
	}
	return nil
}

// mergeCustomConstraints adds the constraints of a mounted app to the app its
// routes are being expanded into.
//
// Expanding a mount re-parses the sub-app's routes against the expanding app,
// so without this a constraint the sub-app registered stops resolving the
// moment its routes move up a level — findConstraintHandler returns nil and
// analyseParameterPart drops the constraint, leaving a route that silently
// validates nothing. A name the expanding app already defines keeps its own
// constraint, which is what its own routes were parsed with.
func mergeCustomConstraints(dst, src []CustomConstraint) []CustomConstraint {
	for _, constraint := range src {
		if slices.ContainsFunc(dst, func(existing CustomConstraint) bool { return existing.Name() == constraint.Name() }) {
			continue
		}

		dst = append(dst, constraint)
	}

	return dst
}

// newConstraint creates a Constraint with the given handler and data,
// calling Analyze() if the handler implements ConstraintAnalyzer.
// rawName is the constraint name as it appeared in the route pattern (e.g. "minlen").
func newConstraint(handler ConstraintHandler, rawName string, args []string) *Constraint {
	canonical := handler.Name()
	c := &Constraint{
		Name:    rawName,
		ID:      constraintNameToID[canonical],
		handler: handler,
		Data:    args,
	}
	if analyser, ok := handler.(ConstraintAnalyzer); ok {
		if typed, err := analyser.Analyze(args); err == nil {
			c.typedData = typed
		}
	}
	// Populate RegexCompiler for backward compat when using default engine.
	if canonical == ConstraintRegex && len(c.typedData) > 0 {
		switch matcher := c.typedData[0].(type) {
		case *regexp.Regexp:
			c.RegexCompiler = matcher
		case *deferredConstraint:
			matcher.constraints = append(matcher.constraints, c) // set when it compiles
		default:
		}
	}
	if len(c.typedData) == 2 {
		if stub, deferred := c.typedData[1].(*deferredConstraint); deferred {
			stub.constraints = append(stub.constraints, c) // a custom constraint whose Analyze runs later
		}
	}
	return c
}

// matchConstraint validates a parameter against this constraint.
func (c *Constraint) matchConstraint(param string) bool {
	handler := c.handler
	if handler == nil {
		handler = findConstraintHandler(c.Name, nil, nil)
		if handler == nil {
			handler = findConstraintHandler(resolveConstraintName(c.Name), nil, nil)
		}
		if handler == nil {
			return true
		}
		c.handler = handler
		if analyser, ok := handler.(ConstraintAnalyzer); ok {
			if typed, err := analyser.Analyze(c.Data); err == nil {
				c.typedData = typed
			}
		}
		c.ID = constraintNameToID[handler.Name()]
	}
	if len(c.typedData) > 0 {
		return handler.Execute(param, c.typedData)
	}
	return handler.Execute(param, stringArgsToAny(c.Data))
}

// --- Built-in constraint types ---

type intConstraintType struct{}

func (intConstraintType) Name() string { return ConstraintInt }

// The int-family constraints (int, min, max, range) use utils.ParseInt. The
// int64(int(n)) == n check rejects, like strconv.Atoi, a value that does not
// fit in an int on 32-bit platforms.
func (intConstraintType) Execute(param string, _ []any) bool {
	n, err := utils.ParseInt(param)
	return err == nil && int64(int(n)) == n
}

type boolConstraintType struct{}

func (boolConstraintType) Name() string { return ConstraintBool }
func (boolConstraintType) Execute(param string, _ []any) bool {
	_, err := strconv.ParseBool(param)
	return err == nil
}

type floatConstraintType struct{}

func (floatConstraintType) Name() string { return ConstraintFloat }
func (floatConstraintType) Execute(param string, _ []any) bool {
	// strconv.ParseFloat also accepts nan, inf, hex floats and underscores. A float route
	// parameter is a decimal number, so only the characters of one are let through.
	for i := range len(param) {
		switch c := param[i]; {
		case c >= '0' && c <= '9', c == '.', c == '+', c == '-', c == 'e', c == 'E':
		default:
			return false
		}
	}
	_, err := strconv.ParseFloat(param, 64)
	return err == nil
}

type alphaConstraintType struct{}

func (alphaConstraintType) Name() string { return ConstraintAlpha }
func (alphaConstraintType) Execute(param string, _ []any) bool {
	// SWAR fast path for the ASCII-common case; the first word containing a
	// non-ASCII byte defers the rest to the Unicode rune loop, and so does
	// the sub-word tail. The handoff happens only where every preceding
	// byte is ASCII, i.e. on a rune boundary.
	n := len(param)
	i := 0
	for ; i+swar.WordLen <= n; i += swar.WordLen {
		w := swar.Load8(param, i)
		if w&swar.HighBits != 0 {
			return isUnicodeAlpha(param[i:])
		}
		if swar.MatchRangeMask(w, 'A', 'Z')|swar.MatchRangeMask(w, 'a', 'z') != swar.HighBits {
			return false
		}
	}
	// Scalar tail rather than isUnicodeAlpha(param[i:]): short params are
	// the common case and skipping the rune decoding measures ~12% faster
	// on Benchmark_ConstraintExecution/alpha.
	for ; i < n; i++ {
		c := param[i]
		if c >= 0x80 {
			return isUnicodeAlpha(param[i:])
		}
		if lc := c | 0x20; lc < 'a' || lc > 'z' {
			return false
		}
	}
	return true
}

// isUnicodeAlpha reports whether s consists only of Unicode letters.
func isUnicodeAlpha(s string) bool {
	for _, r := range s {
		if !unicode.IsLetter(r) {
			return false
		}
	}
	return true
}

type guidConstraintType struct{}

func (guidConstraintType) Name() string { return ConstraintGUID }
func (guidConstraintType) Execute(param string, _ []any) bool {
	// Not uuid.Parse: it skips the first and last byte of a 38-byte value without checking that they are braces.
	return uuid.Validate(param) == nil
}

type datetimeConstraintType struct{}

func (datetimeConstraintType) Name() string { return ConstraintDatetime }
func (datetimeConstraintType) Analyze(args []string) ([]any, error) {
	args = parseConstraintArgs(args)
	if len(args) == 0 {
		return nil, errors.New("datetime constraint requires a layout argument")
	}
	return []any{args[0]}, nil
}

func (datetimeConstraintType) Execute(param string, data []any) bool {
	if len(data) == 0 {
		return false
	}
	layout, ok := data[0].(string)
	if !ok || layout == "" {
		return false
	}
	_, err := time.Parse(layout, param)
	return err == nil
}

type minLenConstraintType struct{}

func (minLenConstraintType) Name() string { return ConstraintMinLen }
func (minLenConstraintType) Analyze(args []string) ([]any, error) {
	args = parseConstraintArgs(args)
	if len(args) == 0 {
		return nil, errors.New("minLen constraint requires an argument")
	}
	n, err := parseConstraintInt(args[0])
	if err != nil {
		return nil, err
	}
	return []any{n}, nil
}

func (minLenConstraintType) Execute(param string, data []any) bool {
	if len(data) == 0 {
		return false
	}
	limit, ok := data[0].(int)
	if !ok {
		return false
	}
	return len(param) >= limit
}

type maxLenConstraintType struct{}

func (maxLenConstraintType) Name() string { return ConstraintMaxLen }
func (maxLenConstraintType) Analyze(args []string) ([]any, error) {
	args = parseConstraintArgs(args)
	if len(args) == 0 {
		return nil, errors.New("maxLen constraint requires an argument")
	}
	n, err := parseConstraintInt(args[0])
	if err != nil {
		return nil, err
	}
	return []any{n}, nil
}

func (maxLenConstraintType) Execute(param string, data []any) bool {
	if len(data) == 0 {
		return false
	}
	limit, ok := data[0].(int)
	if !ok {
		return false
	}
	return len(param) <= limit
}

type lenConstraintType struct{}

func (lenConstraintType) Name() string { return ConstraintLen }
func (lenConstraintType) Analyze(args []string) ([]any, error) {
	args = parseConstraintArgs(args)
	if len(args) == 0 {
		return nil, errors.New("len constraint requires an argument")
	}
	n, err := parseConstraintInt(args[0])
	if err != nil {
		return nil, err
	}
	return []any{n}, nil
}

func (lenConstraintType) Execute(param string, data []any) bool {
	if len(data) == 0 {
		return false
	}
	limit, ok := data[0].(int)
	if !ok {
		return false
	}
	return len(param) == limit
}

type betweenLenConstraintType struct{}

func (betweenLenConstraintType) Name() string { return ConstraintBetweenLen }
func (betweenLenConstraintType) Analyze(args []string) ([]any, error) {
	args = parseConstraintArgs(args)
	if len(args) < 2 {
		return nil, errors.New("betweenLen constraint requires two arguments")
	}
	lo, err := parseConstraintInt(args[0])
	if err != nil {
		return nil, err
	}
	hi, err := parseConstraintInt(args[1])
	if err != nil {
		return nil, err
	}
	return []any{lo, hi}, nil
}

func (betweenLenConstraintType) Execute(param string, data []any) bool {
	if len(data) < 2 {
		return false
	}
	lo, ok := data[0].(int)
	if !ok {
		return false
	}
	hi, ok := data[1].(int)
	if !ok {
		return false
	}
	length := len(param)
	return length >= lo && length <= hi
}

type minConstraintType struct{}

func (minConstraintType) Name() string { return ConstraintMin }
func (minConstraintType) Analyze(args []string) ([]any, error) {
	args = parseConstraintArgs(args)
	if len(args) == 0 {
		return nil, errors.New("min constraint requires an argument")
	}
	n, err := parseConstraintInt(args[0])
	if err != nil {
		return nil, err
	}
	return []any{n}, nil
}

func (minConstraintType) Execute(param string, data []any) bool {
	if len(data) == 0 {
		return false
	}
	limit, ok := data[0].(int)
	if !ok {
		return false
	}
	n, err := utils.ParseInt(param)
	return err == nil && int64(int(n)) == n && int(n) >= limit
}

type maxConstraintType struct{}

func (maxConstraintType) Name() string { return ConstraintMax }
func (maxConstraintType) Analyze(args []string) ([]any, error) {
	args = parseConstraintArgs(args)
	if len(args) == 0 {
		return nil, errors.New("max constraint requires an argument")
	}
	n, err := parseConstraintInt(args[0])
	if err != nil {
		return nil, err
	}
	return []any{n}, nil
}

func (maxConstraintType) Execute(param string, data []any) bool {
	if len(data) == 0 {
		return false
	}
	limit, ok := data[0].(int)
	if !ok {
		return false
	}
	n, err := utils.ParseInt(param)
	return err == nil && int64(int(n)) == n && int(n) <= limit
}

type rangeConstraintType struct{}

func (rangeConstraintType) Name() string { return ConstraintRange }
func (rangeConstraintType) Analyze(args []string) ([]any, error) {
	args = parseConstraintArgs(args)
	if len(args) < 2 {
		return nil, errors.New("range constraint requires two arguments")
	}
	lo, err := parseConstraintInt(args[0])
	if err != nil {
		return nil, err
	}
	hi, err := parseConstraintInt(args[1])
	if err != nil {
		return nil, err
	}
	return []any{lo, hi}, nil
}

func (rangeConstraintType) Execute(param string, data []any) bool {
	if len(data) < 2 {
		return false
	}
	lo, ok := data[0].(int)
	if !ok {
		return false
	}
	hi, ok := data[1].(int)
	if !ok {
		return false
	}
	n, err := utils.ParseInt(param)
	return err == nil && int64(int(n)) == n && int(n) >= lo && int(n) <= hi
}

type regexConstraintType struct {
	regexHandler any
}

func (regexConstraintType) Name() string { return ConstraintRegex }
func (r regexConstraintType) Analyze(args []string) ([]any, error) {
	if len(args) == 0 {
		return nil, errors.New("regex constraint requires a pattern argument")
	}
	if r.regexHandler == nil {
		re, err := regexp.Compile(args[0])
		if err != nil {
			return nil, fmt.Errorf("parse constraint arg: %w", err)
		}
		return []any{re}, nil
	}
	matcher := compileRegex(r.regexHandler, args[0])
	return []any{matcher}, nil
}

func (regexConstraintType) Execute(param string, data []any) bool {
	if len(data) == 0 {
		return false
	}
	matcher, ok := data[0].(regexMatcher)
	if !ok || matcher == nil {
		return false
	}
	return matcher.MatchString(param)
}

// resolveConstraintName handles case-insensitive and alias matching for constraint names.
func resolveConstraintName(name string) string {
	// strings.ToLower (not the ASCII-only utils variant) so aliases keep
	// Unicode simple case folding, e.g. Turkish-locale "MİNLEN" -> "minlen".
	switch strings.ToLower(name) {
	case "minlen":
		return ConstraintMinLen
	case "maxlen":
		return ConstraintMaxLen
	case "betweenlen":
		return ConstraintBetweenLen
	default:
		return name
	}
}
