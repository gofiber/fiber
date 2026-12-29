// Package muxpattern reads the paths of net/http's ServeMux patterns for what Fiber does itself in an app that routes
// with ServeMux: covering the paths below a Use route, reading the parameters of the route ServeMux picked, finding out
// which methods can have a path, and spelling a pattern for code that knows those of Fiber's own router.
package muxpattern

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

type kind uint8

const (
	literal kind = iota
	param        // {name}
	rest         // {name...}, nameless for a path that ends in a slash
	end          // {$}
)

// segment is one segment of a pattern.
type segment struct {
	text   string // the literal text, decoded as ServeMux decodes it, and a slash for {$}, which it does not tell from %2F
	name   string // of a wildcard
	kind   kind
	isWide bool // a {name} that takes any segment, see ParsePrefix
}

// Pattern is the path of a ServeMux pattern.
type Pattern []segment

// Check returns why path cannot be the path of a route, or nil. It is no net/http pattern, or one with a segment that
// Fiber's own router reads as a parameter, which ServeMux takes for text and so never matches.
func Check(path string) error {
	return checkSegments(path, func(seg string) bool {
		return seg == "+" || strings.HasPrefix(seg, ":") || strings.ContainsAny(seg, `*\`)
	})
}

// CheckPrefix is Check for the path of a Use route. It refuses a ":" and a "+" in the middle of a segment too, which
// the path of a route may hold: a route left on "/v:version" answers nothing, but nobody notices a guard left on it.
func CheckPrefix(path string) error {
	if strings.HasSuffix(path, "...}") || strings.HasSuffix(path, "/{$}") {
		return errors.New("a Use route covers every path below its own, which takes no {name...} or {$}")
	}
	return checkSegments(path, func(seg string) bool { return strings.ContainsAny(seg, `:+*\`) })
}

func checkSegments(path string, isFiber func(seg string) bool) error {
	if path == "" || path[0] != '/' {
		return errors.New("the path does not start with a slash")
	}
	for seg := range strings.SplitSeq(path, "/") {
		if isFiber(seg) {
			return fmt.Errorf("%q is a pattern of Fiber's own router: write {name} or {name...}, or %%3A, %%2A, %%2B or %%5C for the character itself", seg)
		}
	}
	return refusal(path)
}

// refusal returns the error ServeMux panics with when it is given path, or nil.
func refusal(path string) (err error) { //nolint:nonamedreturns // set once ServeMux panicked
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("%v", rec)
		}
	}()
	http.NewServeMux().Handle(http.MethodGet+" "+path, http.NotFoundHandler())
	return nil
}

// Parse reads a path that passed Check.
func Parse(path string) Pattern {
	if path == "" {
		return nil
	}
	var p Pattern
	for text := range strings.SplitSeq(path[1:], "/") {
		name, isWildcard := strings.CutPrefix(text, "{")
		name = strings.TrimSuffix(name, "}")
		switch stem, isRest := strings.CutSuffix(name, "..."); {
		case text == "":
			p = append(p, segment{kind: rest})
		case !isWildcard:
			if plain, err := url.PathUnescape(text); err == nil {
				text = plain
			}
			p = append(p, segment{text: text})
		case name == "$":
			p = append(p, segment{text: "/", kind: end})
		case isRest:
			p = append(p, segment{name: stem, kind: rest})
		default:
			p = append(p, segment{name: name, kind: param})
		}
	}
	return p
}

// ParsePrefix reads the path of a Use route, which passed CheckPrefix. A slash at its end changes nothing. A {name} in it
// also takes a segment that is empty or an escaped slash. ServeMux takes "/a//b" and "/a/%2F/b" for no "/a/{x}/", but
// there can be a handler on "/a/{rest...}" for them, and a guard on "/a/{x}" must not miss that.
func ParsePrefix(path string) Pattern {
	p := Parse(strings.TrimRight(path, "/"))
	for i := range p {
		p[i].isWide = p[i].kind == param
	}
	return p
}

// Prefix returns p without what stands for the rest of a path at its end: a {name...}, a {$} or a slash.
func (p Pattern) Prefix() Pattern {
	if n := len(p); n > 0 && (p[n-1].kind == rest || p[n-1].kind == end) {
		return p[:n-1]
	}
	return p
}

// Equal reports whether p and q match the same paths, whatever their wildcards are called.
func (p Pattern) Equal(q Pattern) bool {
	return slices.EqualFunc(p, q, func(a, b segment) bool { return a.kind == b.kind && a.text == b.text })
}

// Names returns the names of the wildcards, in the order Match gives their values.
func (p Pattern) Names() []string {
	var names []string
	for _, seg := range p {
		if seg.name != "" {
			names = append(names, seg.name)
		}
	}
	return names
}

// Match reports whether path, which starts with a slash, is one p stands for or lies below such a path, and where the
// part p stands for ends. It compares the segments as ServeMux does, decoded, so it agrees with ServeMux on every
// spelling of a path. unescaped says that path is decoded already (Config.UnescapePath). The text of the wildcards is
// put into values as path spells it, unless values is nil.
func (p Pattern) Match(path string, unescaped bool, values []string) (int, bool) { //nolint:revive // flag-parameter: mirrors UnescapePath
	at, n := 0, 0
	for _, seg := range p {
		if at == len(path) {
			return 0, false
		}
		text := path[at+1:]
		if i := strings.IndexByte(text, '/'); i >= 0 && seg.kind != rest {
			text = text[:i]
		}
		if seg.isWide && at+1 == len(path) || !seg.isWide && seg.kind != rest && !seg.is(text, unescaped) {
			return 0, false
		}
		if seg.name != "" && values != nil {
			values[n] = text
			n++
		}
		at += 1 + len(text)
	}
	return at, true
}

// is reports whether text, a segment of a path, is one that seg, a literal, a {name} or a {$}, stands for. ServeMux reads
// one that is just an escaped slash as the slash at the end of a path, behind which text is empty.
func (seg segment) is(text string, unescaped bool) bool {
	if text == "" {
		return seg.text == "/"
	}
	if seg.kind == param {
		return decoded(text, unescaped) != "/"
	}
	return decoded(text, unescaped) == seg.text
}

// decoded returns text, a segment of a path, as ServeMux compares it.
func decoded(text string, unescaped bool) string { //nolint:revive // flag-parameter: mirrors UnescapePath
	if !unescaped && strings.IndexByte(text, '%') >= 0 {
		if plain, err := url.PathUnescape(text); err == nil {
			return plain
		}
	}
	return text
}

// Tree finds the patterns that match a path among many, also among those that a ServeMux would not take side by side.
type Tree struct {
	texts map[string]*Tree // what follows a literal segment, or a {$}
	param *Tree            // what follows a {name}
	here  []string         // the methods of the patterns that end here
	below []string         // of those that go on with {name...} or a slash
}

// Add has Find return method for the paths p matches.
func (t *Tree) Add(p Pattern, method string) {
	for _, seg := range p {
		var next *Tree
		switch seg.kind {
		case rest:
			t.below = append(t.below, method)
			return
		case param:
			if t.param == nil {
				t.param = &Tree{}
			}
			next = t.param
		default:
			if next = t.texts[seg.text]; next == nil {
				if t.texts == nil {
					t.texts = make(map[string]*Tree)
				}
				next = &Tree{}
				t.texts[seg.text] = next
			}
		}
		t = next
	}
	t.here = append(t.here, method)
}

// Find appends to found the methods of all patterns that match path, or that ServeMux would redirect it to with a slash
// at its end. It may add one several times. unescaped is that of Match. A nil Tree has no patterns.
func (t *Tree) Find(found []string, path string, unescaped bool) []string { //nolint:revive // flag-parameter: mirrors UnescapePath
	if t == nil {
		return found
	}
	found = append(found, t.below...)
	if path == "" {
		found = append(found, t.here...)
	}
	if path == "" || path == "/" {
		if end := t.texts["/"]; end != nil {
			found = append(found, end.here...)
		}
		return found
	}
	text, path := path[1:], ""
	if i := strings.IndexByte(text, '/'); i >= 0 {
		text, path = text[:i], text[i:]
	}
	text = decoded(text, unescaped)
	found = t.texts[text].Find(found, path, unescaped)
	if text == "/" { // no {name}, see segment.is
		return found
	}
	return t.param.Find(found, path, unescaped)
}

// fiberLiteral escapes what Fiber's parser reads in literal text; url.PathEscape has encoded the other signs.
var fiberLiteral = strings.NewReplacer(":", `\:`, "+", `\+`)

// Fiber spells p as the pattern of Fiber's own router that has the same segments. A {name...} becomes "*", which has
// no name of its own.
func (p Pattern) Fiber() string {
	if len(p) == 0 {
		return "/"
	}
	var spelled []byte
	for _, seg := range p {
		spelled = append(spelled, '/')
		switch {
		case seg.kind == literal:
			spelled = append(spelled, fiberLiteral.Replace(url.PathEscape(seg.text))...)
		case seg.kind == param:
			spelled = append(append(spelled, ':'), seg.name...)
		case seg.name != "":
			spelled = append(spelled, '*')
		default: // the slash is all there is of "{$}" and of a slash at the end
		}
	}
	return string(spelled)
}
