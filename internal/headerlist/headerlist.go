// Package headerlist walks the comma-separated list values that RFC 9110
// Section 5.6.1 defines, and joins the field lines that Section 5.3 says are
// equivalent to one.
//
// Seven scanners used to spell this out separately: three in the core
// (helpers.go, ctx.go, res.go) and four in middleware (adaptor, proxy, compress,
// cache). They agreed on splitting at commas and trimming OWS, and disagreed on
// everything after that, so the divergences are named here rather than left to
// be rediscovered per call site:
//
//   - Case. [Contains] compares exactly, [ContainsFold] under ASCII case
//     folding. [AppendUnique] and [AppendUniqueFold] follow the same split.
//     [Append] echoes list members as written. Vary members are HTTP field
//     names and must match however they arrive (RFC 9110 Section 5.1).
//   - Quoting. [All] treats every comma as a separator, which is what a list of
//     bare tokens wants. [AllQuoted] keeps commas that sit inside a quoted
//     string, which is what a list of entity tags or media-type parameters
//     needs, since those may contain one.
//   - Whitespace. [All] and its siblings trim with utils.TrimSpace, which also
//     takes CR, LF, VT and FF. [TrimOWS] takes only SP and HTAB, the OWS of
//     RFC 9110 Section 5.6.3, for a caller that validates what is left.
//
// The iterators and [First] skip empty elements: "a,,b" yields "a" and "b". A list is
// permitted to carry them (RFC 9110 Section 5.6.1 allows the empty element for
// legacy reasons). [Next] and [Prev] expose raw elements, including empty ones,
// for callers with their own whitespace, validation and traversal policies.
package headerlist

import (
	"iter"

	"github.com/gofiber/utils/v2"
)

// Next returns the raw comma-separated element starting at start and the next
// start position. The element aliases list; whitespace and empty elements are
// preserved. Every comma separates, including commas inside quotes.
//
// start must be between zero and len(list), inclusive. The returned position
// exceeds len(list) after the final element, allowing callers to stop early
// without allocating a slice of all elements.
func Next(list string, start int) (element string, next int) { //nolint:nonamedreturns // names distinguish the element from the next position
	// A loop, not utils.CutByte: its generic body does not inline, and a call per element made comma-padded lists 4x slower.
	end := start
	for end < len(list) && list[end] != ',' {
		end++
	}
	return list[start:end], end + 1
}

// First returns the first non-empty element of list, trimmed as [All] trims it,
// or "" when list has none.
func First(list string) string {
	for start := 0; start <= len(list); {
		var element string
		element, start = Next(list, start)
		if element = utils.TrimSpace(element); element != "" {
			return element
		}
	}
	return ""
}

// Prev is the reverse of Next. It returns the raw element ending just before
// end and the next end position. end must be between zero and len(list),
// inclusive. The returned position is negative after the first element.
func Prev(list string, end int) (element string, prev int) { //nolint:nonamedreturns // names distinguish the element from the previous position
	start := end
	for start > 0 && list[start-1] != ',' {
		start--
	}
	return list[start:end], start - 1
}

// All yields each non-empty element of a comma-separated list value, with
// leading and trailing whitespace removed.
//
// Every comma separates. Use [AllQuoted] for a list whose elements may contain
// a quoted comma.
func All(list string) iter.Seq[string] {
	return func(yield func(string) bool) {
		start := 0
		for i := range len(list) {
			if list[i] != ',' {
				continue
			}
			if element := utils.TrimSpace(list[start:i]); element != "" {
				if !yield(element) {
					return
				}
			}
			start = i + 1
		}
		if element := utils.TrimSpace(list[start:]); element != "" {
			yield(element)
		}
	}
}

// AllQuoted is [All] for lists whose elements may contain a comma inside a
// quoted string, such as If-None-Match, where the opaque-tag `"v1,v2"` is one
// entity tag and not two elements (RFC 9110 Section 8.8.3).
//
// Only '"' and ',' can affect where an element ends, so the walk jumps between
// them instead of visiting every byte. A quoted string left open by a malformed
// value swallows the rest of the list, which keeps a truncated field from
// splitting into elements the sender did not write.
func AllQuoted(list string) iter.Seq[string] {
	return func(yield func(string) bool) {
		start, pos := 0, 0
		inQuotes := false
		for {
			i := utils.IndexAny2(list[pos:], '"', ',')
			if i == -1 {
				break
			}
			i += pos
			pos = i + 1

			if list[i] == '"' {
				inQuotes = !inQuotes
				continue
			}
			if inQuotes {
				continue
			}
			if element := utils.TrimSpace(list[start:i]); element != "" {
				if !yield(element) {
					return
				}
			}
			start = i + 1
		}
		if element := utils.TrimSpace(list[start:]); element != "" {
			yield(element)
		}
	}
}

// AllQuotedPairs is [AllQuoted] for quoted strings that may carry a quoted-pair
// (RFC 9110 Section 5.6.4), such as Cache-Control directive arguments: inside
// quotes a backslash escapes the next byte, so `ext="a\"", no-transform` has two
// elements. Entity tags have no quoted-pair and keep using [AllQuoted].
func AllQuotedPairs(list string) iter.Seq[string] {
	return func(yield func(string) bool) {
		data := utils.UnsafeBytes(list)
		for start := 0; start <= len(data); {
			raw, next := NextQuoted(data, start)
			start = next
			if element := utils.TrimSpace(utils.UnsafeString(raw)); element != "" && !yield(element) {
				return
			}
		}
	}
}

// NextQuoted is [Next] for byte lists whose elements may carry a quoted-string with
// quoted-pairs (RFC 9110 Section 5.6.4), the walk under [AllQuotedPairs]: a
// comma inside quotes does not separate, and inside quotes a backslash escapes
// the next byte. A quoted string left open swallows the rest of the list.
//
// Like [Next], the element is raw and aliases list, whitespace and empty
// elements are preserved, start must be between zero and len(list), inclusive,
// and the returned position exceeds len(list) after the final element.
func NextQuoted(list []byte, start int) (element []byte, next int) { //nolint:nonamedreturns // names distinguish the element from the next position
	end := start
	for end < len(list) {
		// Outside quotes, backslashes are ordinary bytes.
		i := utils.IndexAny2(list[end:], '"', ',')
		if i == -1 {
			return list[start:], len(list) + 1
		}
		end += i
		if list[end] == ',' {
			break
		}
		end++ // opening quote
		for end < len(list) {
			// Inside quotes, commas are ordinary bytes, and a
			// backslash escapes exactly the next byte.
			i = utils.IndexAny2(list[end:], '"', '\\')
			if i == -1 {
				return list[start:], len(list) + 1
			}
			end += i + 1
			if list[end-1] == '"' {
				break
			}
			if end < len(list) {
				end++
			}
		}
	}
	return list[start:end], end + 1
}

// AllLines yields the elements of every field line in order, so that a header
// sent as one line and the same header sent as several read alike (RFC 9110
// Section 5.3).
//
// The lines are read as-is; the caller keeps whatever storage they alias.
func AllLines(lines [][]byte) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, line := range lines {
			for element := range All(utils.UnsafeString(line)) {
				if !yield(element) {
					return
				}
			}
		}
	}
}

// TrimOWS removes the optional whitespace around a list element or a field
// value: SP and HTAB, which is all RFC 9110 Section 5.6.3 allows. CR, LF, VT
// and FF are not OWS, so they stay for a validating caller to reject, as does
// a tab inside the value.
//
// The result aliases s.
func TrimOWS[S ~string | ~[]byte](s S) S {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t') {
		end--
	}
	return s[start:end]
}

// Contains reports whether list has an element equal to value, compared byte
// for byte. An empty value is never present.
//
// value is matched against the elements [All] yields, so it is expected to be
// one element and to carry no OWS of its own: " gzip " is not an element of
// " gzip ", though "gzip" is.
//
// Use [ContainsFold] to match a token whose case the sender chose.
//
// It walks the elements [All] yields rather than ranging over All, whose
// iterator leaks list to the heap: a caller passing a view of a stack buffer
// would pay an allocation for it. The empty elements All skips cannot equal
// value, which is never empty here.
func Contains(list, value string) bool {
	if value == "" {
		return false
	}

	start := 0
	for i := range len(list) {
		if list[i] != ',' {
			continue
		}
		if utils.TrimSpace(list[start:i]) == value {
			return true
		}
		start = i + 1
	}
	return utils.TrimSpace(list[start:]) == value
}

// ContainsFold reports whether list has an element equal to value under ASCII
// case folding. An empty value is never present. It walks the list as
// [Contains] does.
func ContainsFold(list, value string) bool {
	if value == "" {
		return false
	}

	start := 0
	for i := range len(list) {
		if list[i] != ',' {
			continue
		}
		if utils.EqualFold(utils.TrimSpace(list[start:i]), value) {
			return true
		}
		start = i + 1
	}
	return utils.EqualFold(utils.TrimSpace(list[start:]), value)
}

// Append appends the elements of list to dst and returns it, reusing dst's
// storage. It returns nil for an empty list, leaving dst untouched.
//
// This is the allocation-free counterpart to [All], for the callers that need
// the elements to outlive the walk. It is written as a loop rather than over
// [All] because it sits on the per-request Accept-Encoding path.
func Append(dst []string, list string) []string {
	if list == "" {
		return nil
	}

	dst = dst[:0]
	start := 0
	for i := range len(list) {
		if list[i] != ',' {
			continue
		}
		if element := utils.TrimSpace(list[start:i]); element != "" {
			dst = append(dst, element)
		}
		start = i + 1
	}
	if element := utils.TrimSpace(list[start:]); element != "" {
		dst = append(dst, element)
	}

	return dst
}

// Join renders the field lines of one header as the single combined value that
// RFC 9110 Section 5.3 says they are equivalent to, separated by a bare comma.
//
// A lone line is returned as it stands, so the result aliases the caller's
// storage and must not be retained past it. Only the multi-line case allocates,
// and that case is rare.
func Join(lines [][]byte) []byte {
	switch len(lines) {
	case 0:
		return nil
	case 1:
		return lines[0]
	}

	n := len(lines) - 1
	for _, line := range lines {
		n += len(line)
	}

	joined := make([]byte, 0, n)
	for i, line := range lines {
		if i > 0 {
			joined = appendJoinedLine(joined, line)
			continue
		}
		joined = append(joined, line...)
	}
	return joined
}

func appendJoinedLine(dst, line []byte) []byte {
	dst = append(dst, ',')
	return append(dst, line...)
}

// JoinNext adds a field line to a value built during a streaming header walk.
// The first line aliases the caller's storage. On the second line the result
// takes ownership of a new buffer; later lines reuse it when capacity permits.
// Use [Join] when all lines are already available so it can size that buffer
// once. The bool reports whether at least two lines have been joined.
//
//nolint:revive // multiple tracks ownership of combined, not a caller-selected mode.
func JoinNext(combined, line []byte, multiple bool) ([]byte, bool) {
	if combined == nil {
		if line == nil {
			return []byte{}, false
		}
		return line, false
	}
	if !multiple {
		joined := make([]byte, 0, len(combined)+1+len(line))
		joined = append(joined, combined...)
		return appendJoinedLine(joined, line), true
	}
	return appendJoinedLine(combined, line), true
}

// AppendUnique adds each value that list does not already carry, separated by
// ", ", and returns the result. It returns "" when nothing was added, so a
// caller can tell "unchanged" from "changed" without comparing the strings.
//
// Presence is decided by [Contains], byte for byte: a value already listed in
// another case is added again rather than silently dropped, since the field
// this serves is echoed to the client as written.
//
// Use [AppendUniqueFold] when the members are HTTP field names.
func AppendUnique(list string, values []string) string {
	return appendIfAbsent(list, values, Contains)
}

// AppendUniqueFold is [AppendUnique] with presence decided by [ContainsFold].
// Use it when the list members are HTTP field names, which RFC 9110 Section 5.1
// treats as case-insensitive. The first spelling is kept.
func AppendUniqueFold(list string, values []string) string {
	return appendIfAbsent(list, values, ContainsFold)
}

// AppendDirectives is [AppendUnique] for a field of cache directives, whose arguments may be quoted strings: presence
// is decided over the elements of [AllQuotedPairs], and each value is added with [AddDirective].
func AppendDirectives(list string, values []string) string {
	original := list
	for _, value := range values {
		if value != "" && !containsQuoted(list, value) {
			list = AddDirective(list, value)
		}
	}
	if list == original {
		return ""
	}
	return list
}

// AddDirective adds a cache directive to list. It goes in front of a list that leaves a quoted string open, which would
// swallow it at the end; the order of directives has no meaning.
func AddDirective(list, directive string) string {
	switch {
	case list == "":
		return directive
	case leavesQuoteOpen(list):
		return directive + ", " + list
	default:
		return list + ", " + directive
	}
}

func containsQuoted(list, value string) bool {
	for element := range AllQuotedPairs(list) {
		if element == value {
			return true
		}
	}
	return false
}

func leavesQuoteOpen(list string) bool {
	open := false
	for i := 0; i < len(list); i++ {
		switch {
		case list[i] == '"':
			open = !open
		case open && list[i] == '\\':
			i++ // skips the escaped byte
		}
	}
	return open
}

func appendIfAbsent(list string, values []string, present func(list, value string) bool) string {
	original := list
	for _, value := range values {
		if value == "" {
			continue
		}
		switch {
		case list == "":
			list = value
		case !present(list, value):
			list += ", " + value
		}
	}

	if list == original {
		return ""
	}
	return list
}
