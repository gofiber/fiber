package fieldname

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// forwardingName is the strict set of the tests: the X-Forwarded-* fields.
func forwardingName(name []byte) bool {
	return utils.HasPrefixFold(utils.UnsafeString(name), "X-Forwarded-")
}

// storedLines returns every line of h as "name: value", in stored order, with the name in lower case.
func storedLines(h Peeker) []string {
	var lines []string
	h.VisitAll(func(k, v []byte) { lines = append(lines, strings.ToLower(string(k))+": "+string(v)) })
	return lines
}

// valuesOf returns the values of the lines of h named name, whatever their case, in stored order.
func valuesOf(h Peeker, name string) []string {
	return lineValues(Lines(h, name, false))
}

// Test_KeepLineOrder pins that the lines of any repeated name go back to received order after fasthttp's Del moved
// the last line into a removed one's slot, and what is left as it is stored.
func Test_KeepLineOrder(t *testing.T) {
	t.Parallel()
	const head = "GET / HTTP/1.1\r\nHost: app.example\r\nX-Junk: 1\r\n"

	for _, canonical := range []bool{true, false} {
		t.Run(fmt.Sprintf("canonical=%v", canonical), func(t *testing.T) {
			t.Parallel()
			const raw = head + "Via: 1.0 a\r\nX-Forwarded-For: client\r\nCache-Control: no-cache\r\nvia: 1.1 b\r\n" +
				"Accept: */*\r\nX-Forwarded-For: proxy\r\nCache-Control: no-store\r\nVia: 1.1 c\r\n\r\n"

			h := readRequestHeader(t, raw, canonical)
			before := h.String()
			require.True(t, KeepLineOrder(h, h.RawHeaders(), forwardingName))
			require.Equal(t, before, h.String(), "nothing to restore")

			Del(h, "X-Junk", canonical)
			require.Equal(t, []string{"1.1 c", "1.0 a", "1.1 b"}, valuesOf(h, "Via"), "the store lost the order")
			kept := storedLines(h)
			require.True(t, KeepLineOrder(h, h.RawHeaders(), forwardingName))
			require.Equal(t, []string{"1.0 a", "1.1 b", "1.1 c"}, valuesOf(h, "Via"))
			require.Equal(t, []string{"no-cache", "no-store"}, valuesOf(h, "Cache-Control"))
			require.Equal(t, []string{"client", "proxy"}, valuesOf(h, "X-Forwarded-For"))
			require.ElementsMatch(t, kept, storedLines(h), "no line is lost or made up")

			// A line added in code follows the received ones, even once a Del moved it in front of them.
			h = readRequestHeader(t, raw, canonical)
			h.Add("Via", "1.1 app")
			Del(h, "X-Junk", canonical)
			require.Equal(t, []string{"1.1 app", "1.0 a", "1.1 b", "1.1 c"}, valuesOf(h, "Via"))
			require.True(t, KeepLineOrder(h, h.RawHeaders(), forwardingName))
			require.Equal(t, []string{"1.0 a", "1.1 b", "1.1 c", "1.1 app"}, valuesOf(h, "Via"))

			// Without a received block there is no order to put back.
			h = readRequestHeader(t, raw, canonical)
			Del(h, "X-Junk", canonical)
			before = h.String()
			require.True(t, KeepLineOrder(h, nil, forwardingName))
			require.Equal(t, before, h.String())
		})
	}

	// fasthttp joins the cookies of every line and holds one Connection value: neither is written anew.
	t.Run("names fasthttp files itself", func(t *testing.T) {
		t.Parallel()
		h := readRequestHeader(t, head+"Cookie: a=1\r\nVia: 1.0 a\r\nConnection: keep-alive\r\nCookie: b=2\r\n"+
			"Via: 1.1 b\r\nConnection: close\r\n\r\n", true)
		h.Del("X-Junk")
		require.Equal(t, []string{"1.1 b", "1.0 a"}, valuesOf(h, "Via"))
		cookie, closes := string(h.Peek("Cookie")), h.ConnectionClose()
		require.True(t, KeepLineOrder(h, h.RawHeaders(), forwardingName))
		require.Equal(t, []string{"1.0 a", "1.1 b"}, valuesOf(h, "Via"))
		require.Equal(t, cookie, string(h.Peek("Cookie")))
		require.Equal(t, closes, h.ConnectionClose())
	})

	// A line added under a name the trailer section announces would be filed with that section.
	t.Run("trailer section", func(t *testing.T) {
		t.Parallel()
		req := readRequest(t, "POST / HTTP/1.1\r\nHost: app.example\r\nX-Junk: 1\r\nX-Junk-2: 2\r\n"+
			"X-Forwarded-For: client\r\nVia: 1.0 a\r\nTrailer: Via\r\nTransfer-Encoding: chunked\r\n"+
			"X-Forwarded-For: proxy\r\nVia: 1.1 b\r\n\r\n1\r\nx\r\n0\r\nVia: 1.1 t\r\n\r\n", true)
		h := &req.Header
		h.Del("X-Junk")
		h.Del("X-Junk-2")
		moved := []string{"via: 1.1 b", "x-forwarded-for: proxy", "x-forwarded-for: client", "via: 1.0 a"}
		require.Subset(t, storedLines(h), moved)
		require.True(t, KeepLineOrder(h, h.RawHeaders(), forwardingName))
		stored := storedLines(h)
		client, proxy := slices.Index(stored, moved[2]), slices.Index(stored, moved[1])
		require.Less(t, client, proxy, "the strict name is put back: %q", stored)
		second, first := slices.Index(stored, moved[0]), slices.Index(stored, moved[3])
		require.Less(t, second, first, "the other name stays as stored: %q", stored)
		require.Equal(t, "1.1 t", string(h.PeekTrailer("Via")))
	})

	t.Run("too many lines", func(t *testing.T) {
		t.Parallel()
		var forwarded strings.Builder
		for i := range MaxOrderedLines + 1 {
			fmt.Fprintf(&forwarded, "X-Forwarded-%d: v\r\n", i%2)
		}

		// Of the names a recipient decides by: refused, and left alone.
		h := readRequestHeader(t, head+forwarded.String()+"\r\n", true)
		h.Del("X-Junk")
		before := h.String()
		require.False(t, KeepLineOrder(h, h.RawHeaders(), forwardingName))
		require.Equal(t, before, h.String())

		// Of other names: those stay as stored, and the strict ones are put back alone.
		items := strings.Repeat("X-Item: i\r\n", MaxOrderedLines)
		h = readRequestHeader(t, head+"X-Forwarded-For: client\r\n"+items+"X-Forwarded-For: proxy\r\n\r\n", true)
		h.Del("X-Junk")
		require.Equal(t, []string{"proxy", "client"}, valuesOf(h, "X-Forwarded-For"))
		kept := storedLines(h)
		require.True(t, KeepLineOrder(h, h.RawHeaders(), forwardingName))
		require.Equal(t, []string{"client", "proxy"}, valuesOf(h, "X-Forwarded-For"))
		require.ElementsMatch(t, kept, storedLines(h))
	})
}

// Test_KeepLineOrder_DoesNotAllocate pins the two shapes nearly every request has: no name on several lines, and
// a client's line with the one a front proxy appended, in received order.
// Not parallel: AllocsPerRun panics in a parallel test.
func Test_KeepLineOrder_DoesNotAllocate(t *testing.T) {
	for name, lines := range map[string]string{
		"no name repeats": "Accept: */*\r\nAccept-Encoding: gzip\r\nCookie: a=1; b=2\r\nX-Forwarded-For: client\r\n",
		"in order":        "X-Forwarded-For: client\r\nVia: a\r\nAccept: */*\r\nX-Forwarded-For: proxy\r\nVia: b\r\n",
	} {
		h := readRequestHeader(t, "GET / HTTP/1.1\r\nHost: app.example\r\n"+lines+"\r\n", true)
		allocs := testing.AllocsPerRun(100, func() {
			if !KeepLineOrder(h, h.RawHeaders(), forwardingName) {
				t.Fatal("refused")
			}
		})
		require.Zero(t, allocs, name)
	}
}

// Test_KeepStoredOrder pins that the lines of a response's repeated names go back to the order RepeatedLines read
// them in after fasthttp's Del moved the last line into a removed one's slot.
func Test_KeepStoredOrder(t *testing.T) {
	t.Parallel()
	const (
		status = "HTTP/1.1 401 Unauthorized\r\nServer: up\r\nContent-Length: 0\r\n"
		hops   = "Connection: keep-alive\r\nKeep-Alive: timeout=5\r\n"
		raw    = status + hops + "WWW-Authenticate: Negotiate\r\nSet-Cookie: a=1\r\nLink: </a>\r\nVary: Accept\r\n" +
			"www-authenticate: Basic\r\nSet-Cookie: b=2\r\nLink: </b>\r\nLink: </c>\r\n\r\n"
	)

	for _, canonical := range []bool{true, false} {
		t.Run(fmt.Sprintf("canonical=%v", canonical), func(t *testing.T) {
			t.Parallel()
			h := &readResponse(t, raw, canonical).Header
			stored := RepeatedLines(h)
			require.Equal(t, 5, bytes.Count(stored, []byte("\r\n")), "%q", stored)
			before := h.String()
			KeepStoredOrder(h, stored)
			require.Equal(t, before, h.String(), "nothing to restore")

			Del(h, "Connection", canonical)
			Del(h, "Keep-Alive", canonical)
			require.Equal(t, []string{"</c>", "</b>", "</a>"}, valuesOf(h, "Link"), "the store lost the order")
			kept := storedLines(h)
			KeepStoredOrder(h, stored)
			require.Equal(t, []string{"</a>", "</b>", "</c>"}, valuesOf(h, "Link"))
			require.Equal(t, []string{"Negotiate", "Basic"}, valuesOf(h, "WWW-Authenticate"))
			require.Equal(t, []string{"a=1", "b=2"}, valuesOf(h, "Set-Cookie"))
			require.ElementsMatch(t, kept, storedLines(h), "no line is lost or made up")

			// A line added since follows the stored ones, a name removed since stays removed, and a changed one
			// keeps its new value.
			h = &readResponse(t, raw, canonical).Header
			stored = RepeatedLines(h)
			h.Add("Link", "</app>")
			Del(h, "Connection", canonical)
			Del(h, "WWW-Authenticate", canonical)
			h.Set("Vary", "Origin")
			KeepStoredOrder(h, stored)
			require.Equal(t, []string{"</a>", "</b>", "</c>", "</app>"}, valuesOf(h, "Link"))
			require.Empty(t, valuesOf(h, "WWW-Authenticate"))
			require.Equal(t, []string{"Origin"}, valuesOf(h, "Vary"))
		})
	}

	// A line added under a name the trailer section announces would be filed with that section.
	t.Run("trailer section", func(t *testing.T) {
		t.Parallel()
		h := &readResponse(t, "HTTP/1.1 200 OK\r\nConnection: keep-alive\r\nTrailer: Link\r\n"+
			"Transfer-Encoding: chunked\r\nLink: </a>\r\nLink: </b>\r\n\r\n0\r\nLink: </t>\r\n\r\n", true).Header
		stored := RepeatedLines(h)
		require.Equal(t, "Link: </a>\r\nLink: </b>\r\n", string(stored))
		h.Del("Connection")
		moved := storedLines(h)
		KeepStoredOrder(h, stored)
		require.Equal(t, moved, storedLines(h))
		require.Equal(t, "</t>", string(h.PeekTrailer("Link")))

		// Once the section is dropped, as the proxy drops it, the lines go back in order.
		require.True(t, DropResponseTrailers(h))
		KeepStoredOrder(h, stored)
		require.Equal(t, []string{"</a>", "</b>"}, valuesOf(h, "Link"))
	})

	t.Run("nothing to read", func(t *testing.T) {
		t.Parallel()
		// No name on several lines but Set-Cookie, which fasthttp stores apart, in order.
		h := &readResponse(t, status+hops+"Set-Cookie: a=1\r\nVary: Accept\r\nSet-Cookie: b=2\r\n\r\n", true).Header
		require.Nil(t, RepeatedLines(h))

		// More lines than are matched against the stored ones.
		h = &readResponse(t, status+strings.Repeat("Link: </a>\r\n", MaxOrderedLines+1)+"\r\n", true).Header
		require.Nil(t, RepeatedLines(h))

		before := h.String()
		KeepStoredOrder(h, nil)
		require.Equal(t, before, h.String())
	})
}

// Test_RepeatedLines_DoesNotAllocate pins the usual response: no name on several lines but Set-Cookie.
// Not parallel: AllocsPerRun panics in a parallel test.
func Test_RepeatedLines_DoesNotAllocate(t *testing.T) {
	h := &readResponse(t, "HTTP/1.1 200 OK\r\nServer: up\r\nContent-Type: text/html\r\nContent-Length: 0\r\n"+
		"Connection: keep-alive\r\nVary: Accept-Encoding\r\nCache-Control: no-cache\r\n"+
		"Set-Cookie: a=1\r\nSet-Cookie: b=2\r\n\r\n", true).Header
	allocs := testing.AllocsPerRun(100, func() {
		if stored := RepeatedLines(h); stored != nil {
			t.Fatalf("read %q", stored)
		}
		KeepStoredOrder(h, nil)
	})
	require.Zero(t, allocs)
}

// The names of Test_LineOrder_Random: ones removed between the read of the order and its restore, and ones whose
// lines must then be back in order, the strict ones among them.
var (
	lineOrderRemoved = []string{"Keep-Alive", "Upgrade", "X-Junk", "Proxy-Connection"}
	lineOrderKept    = []string{"Via", "Accept", "Cache-Control", "Link", "X-A", "X-Bb", "X-Forwarded-For"}
)

// randomLines returns n lines under the names of Test_LineOrder_Random, each with a value of its own unless a
// value is repeated on purpose, and the names spelled in either case.
func randomLines(rnd *rand.Rand, n int) string {
	var b strings.Builder
	for i := range n {
		names := lineOrderKept
		if rnd.IntN(3) == 0 {
			names = lineOrderRemoved
		}
		name := names[rnd.IntN(len(names))]
		if rnd.IntN(4) == 0 {
			name = strings.ToLower(name)
		}
		value := strconv.Itoa(i)
		if rnd.IntN(8) == 0 {
			value = "same"
		}
		fmt.Fprintf(&b, "%s: %s\r\n", name, value)
	}
	return b.String()
}

// valuesByName returns the values of each kept name in lines, a header block, in the order it holds them.
func valuesByName(lines string) map[string][]string {
	byName := make(map[string][]string)
	for line := range strings.SplitSeq(lines, "\r\n") {
		name, value, _ := strings.Cut(line, ": ")
		for _, kept := range lineOrderKept {
			if strings.EqualFold(name, kept) {
				byName[kept] = append(byName[kept], value)
			}
		}
	}
	return byName
}

// Test_LineOrder_Random checks both directions on messages made up at random: whichever lines are removed, the
// lines of every other name are stored in the order they were received in, with the lines added since behind them.
func Test_LineOrder_Random(t *testing.T) {
	t.Parallel()
	rnd := rand.New(rand.NewPCG(1, 2))
	for round := range 2000 {
		canonical := rnd.IntN(2) == 0
		received := randomLines(rnd, rnd.IntN(MaxOrderedLines/2))
		want := valuesByName(received)

		const request, response = "GET / HTTP/1.1\r\nHost: app.example\r\n", "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n"
		req := readRequestHeader(t, request+"Cookie: a=1\r\n"+received+"Cookie: b=2\r\n\r\n", canonical)
		resp := &readResponse(t, response+"Set-Cookie: a=1\r\n"+received+"Set-Cookie: b=2\r\n\r\n", canonical).Header
		// A request's line is added between the removals, so that it is moved as a received one is. A response's is
		// there when the order is read: only a name stored on several lines by then is put back.
		for i := range lineOrderRemoved {
			if rnd.IntN(2) == 0 {
				resp.Add(lineOrderKept[rnd.IntN(len(lineOrderKept))], "added"+strconv.Itoa(i))
			}
		}
		stored := RepeatedLines(resp)
		for i, name := range lineOrderRemoved {
			if rnd.IntN(2) == 0 {
				req.Add(lineOrderKept[rnd.IntN(len(lineOrderKept))], "added"+strconv.Itoa(i))
			}
			Del(req, name, canonical)
			Del(resp, name, canonical)
		}
		reqLines, respLines := storedLines(req), storedLines(resp)

		require.True(t, KeepLineOrder(req, req.RawHeaders(), forwardingName), "round %d", round)
		KeepStoredOrder(resp, stored)
		require.ElementsMatch(t, reqLines, storedLines(req), "round %d: a request line is lost or made up", round)
		require.ElementsMatch(t, respLines, storedLines(resp), "round %d: a response line is lost or made up", round)
		for _, name := range lineOrderKept {
			for kind, h := range map[string]Peeker{"request": req, "response": resp} {
				got, n := valuesOf(h, name), len(want[name])
				at := fmt.Sprintf("round %d: %s %s: %q of %q", round, kind, name, got, received)
				require.GreaterOrEqual(t, len(got), n, at)
				require.True(t, slices.Equal(want[name], got[:n]), at)
				for _, added := range got[n:] {
					require.True(t, strings.HasPrefix(added, "added"), at)
				}
			}
		}
		require.Equal(t, "a=1; b=2", string(req.Peek("Cookie")), "round %d", round)
		require.Equal(t, []string{"a=1", "b=2"}, valuesOf(resp, "Set-Cookie"), "round %d", round)
	}
}

// Test_Slots_MatchFasthttp keeps requestSlot and responseSlot in step with fasthttp: a name is one exactly when
// two lines added under it are not stored as those two lines, in that order, which is what writing a name anew
// relies on. Set-Cookie is stored as two lines, apart from the others.
func Test_Slots_MatchFasthttp(t *testing.T) {
	t.Parallel()
	names := []string{
		"Accept", "Accept-Encoding", "Accept-Language", "Accept-Ranges", "Age", "Allow", "Alt-Svc", "Authorization",
		"Cache-Control", "Connection", "Content-Disposition", "Content-Encoding", "Content-Language", "Content-Length",
		"Content-Location", "Content-Md5", "Content-Range", "Content-Security-Policy", "Content-Type", "Cookie", "Date",
		"Etag", "Expect", "Expires", "Forwarded", "From", "Host", "If-Match", "If-None-Match", "Keep-Alive",
		"Last-Modified", "Link", "Location", "Max-Forwards", "Origin", "Pragma", "Proxy-Authenticate",
		"Proxy-Authorization", "Proxy-Connection", "Range", "Referer", "Retry-After", "Server", "Server-Timing",
		"Set-Cookie", "Strict-Transport-Security", "Te", "Trailer", "Transfer-Encoding", "Upgrade", "User-Agent",
		"Vary", "Via", "Warning", "Www-Authenticate", "X-Forwarded-For", "X-Real-Ip", "X-Request-Id",
	}
	type header interface {
		Peeker
		Add(key, value string)
	}
	twoLines := func(h header, name string) bool {
		h.Add(name, "a")
		h.Add(name, "b")
		return slices.Equal(valuesOf(h, name), []string{"a", "b"})
	}
	for _, name := range names {
		inRequest := !twoLines(&fasthttp.RequestHeader{}, name)
		inResponse := !twoLines(&fasthttp.ResponseHeader{}, name) || name == fasthttp.HeaderSetCookie
		for _, spelling := range []string{name, strings.ToLower(name), strings.ToUpper(name)} {
			require.Equal(t, inRequest, requestSlot([]byte(spelling)), "request %s", spelling)
			require.Equal(t, inResponse, responseSlot([]byte(spelling)), "response %s", spelling)
		}
	}
	require.False(t, requestSlot(nil))
	require.False(t, responseSlot(nil))
}

// Test_nameSet pins what the walks rely on: a name that was added is found again, in whatever case.
func Test_nameSet(t *testing.T) {
	t.Parallel()
	names := []string{"", "X", "TE", "Via", "Host", "Accept", "Sec-Fetch-Mode", "Sec-Fetch-Site", "x_real-ip"}
	for i := range 200 {
		names = append(names, "X-Name-"+strconv.Itoa(i*7919))
	}
	var set nameSet
	for _, name := range names {
		known := set.has([]byte(name))
		require.Equal(t, known, set.add([]byte(name)), name)
	}
	for _, name := range names {
		for _, spelling := range []string{name, strings.ToLower(name), strings.ToUpper(name)} {
			require.True(t, set.has([]byte(spelling)), spelling)
			require.True(t, set.add([]byte(spelling)), spelling)
		}
	}
	require.False(t, (&nameSet{}).has([]byte("Via")))
}
