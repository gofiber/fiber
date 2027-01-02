package fieldname

import (
	"bufio"
	"bytes"
	"fmt"
	"net/textproto"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/valyala/fasthttp"
)

// readRequestHeader parses raw as a request, which is the only way to build the
// two-line shapes below: they are what a peer or an intermediary puts on the
// wire, not something the setters express directly.
//
//nolint:revive // flag-parameter: canonical is a property of the header store
func readRequestHeader(tb testing.TB, raw string, canonical bool) *fasthttp.RequestHeader {
	tb.Helper()

	h := &fasthttp.RequestHeader{}
	if !canonical {
		h.DisableNormalizing()
	}
	require.NoError(tb, h.Read(bufio.NewReader(bytes.NewBufferString(raw))))
	return h
}

// readRequest parses raw, trailer section included, into a request that normalizes header names if canonical.
//
//nolint:revive // flag-parameter: canonical is a property of the header store
func readRequest(tb testing.TB, raw string, canonical bool) *fasthttp.Request {
	tb.Helper()

	req := &fasthttp.Request{}
	if !canonical {
		req.Header.DisableNormalizing()
	}
	require.NoError(tb, req.Read(bufio.NewReader(strings.NewReader(raw))))
	return req
}

// readResponse parses raw, trailer section included, into a response that normalizes header names if canonical.
//
//nolint:revive // flag-parameter: canonical is a property of the header store
func readResponse(tb testing.TB, raw string, canonical bool) *fasthttp.Response {
	tb.Helper()

	resp := &fasthttp.Response{}
	if !canonical {
		resp.Header.DisableNormalizing()
	}
	require.NoError(tb, resp.Read(bufio.NewReader(strings.NewReader(raw))))
	return resp
}

// lineValues converts header lines to strings, nil where there are none.
func lineValues(lines [][]byte) []string {
	var out []string
	for _, line := range lines {
		out = append(out, string(line))
	}
	return out
}

// Test_First_EmptyLineInUnusedSlot covers fasthttp storing an empty value as nil in a slot that never held one.
func Test_First_EmptyLineInUnusedSlot(t *testing.T) {
	t.Parallel()
	const origin, private = "http://other.example", "private"

	for before := range 41 {
		pad := apptest.FieldLines("X-Pad-", "x", before)

		h := readRequestHeader(t, "GET / HTTP/1.1\r\nHost: app.example\r\n"+pad+"Origin:\r\nOrigin: "+origin+"\r\n\r\n", true)
		require.Equal(t, origin, string(First(h, fasthttp.HeaderOrigin, true)), "request, %d lines before", before)
		require.Nil(t, First(h, "Absent", true))

		resp := readResponse(t, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n"+pad+"Cache-Control:\r\nCache-Control: "+private+"\r\n\r\n", true)
		require.Equal(t, private, string(First(&resp.Header, fasthttp.HeaderCacheControl, true)), "response, %d lines before", before)
		require.Nil(t, First(&resp.Header, "Absent", true))
	}
}

// Test_First_EmptyLineDoesNotHideTheValue covers the read First exists for: a
// field name carried twice, the first line empty. Peek reports that first line
// whatever it holds, so the value beside it was invisible to every caller — a
// response's "Cache-Control: private" behind an empty line of the same name
// read as a response that said nothing about caching.
//
// Origin is used here only because it is a name fasthttp keeps no slot for, the
// same as the response fields this now serves; the request-side reads that must
// refuse a repeated field rather than resolve it go through headerlookup.Value.
func Test_First_EmptyLineDoesNotHideTheValue(t *testing.T) {
	t.Parallel()
	const origin = "http://other.example"

	tests := []struct {
		name      string
		lines     string // the field lines after Host
		want      string
		canonical bool
	}{
		{"empty line ahead of the value", "Origin:\r\nOrigin: " + origin + "\r\n", origin, true},
		{"empty line ahead of another spelling", "Origin:\r\norigin: " + origin + "\r\n", origin, false},
		{"another spelling alone", "origin: " + origin + "\r\n", origin, false},
		{"the ordinary single line", "Origin: " + origin + "\r\n", origin, true},
		// Present and empty is still nothing a caller can act on, so it
		// reads as absent rather than as a value of "".
		{"only an empty line", "Origin:\r\n", "", true},
		{"absent", "", "", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := readRequestHeader(t, "GET / HTTP/1.1\r\nHost: app.example\r\n"+tc.lines+"\r\n", tc.canonical)
			require.Equal(t, tc.want, string(First(h, fasthttp.HeaderOrigin, tc.canonical)))
		})
	}
}

func Test_Has(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		set  func(h *fasthttp.ResponseHeader)
		name string
		want bool
	}{
		{name: "absent", set: func(h *fasthttp.ResponseHeader) { h.Set("X-Other", "1") }},
		{name: "set", set: func(h *fasthttp.ResponseHeader) { h.Set("Cache-Control", "private") }, want: true},
		{name: "lower case", set: func(h *fasthttp.ResponseHeader) { h.SetCanonical([]byte("cache-control"), nil) }, want: true},
		// the padding puts the empty line in a spare slot append left zeroed, where it peeks as nil
		{name: "empty in a fresh slot", set: func(h *fasthttp.ResponseHeader) {
			for _, pad := range []string{"X-Pad-1", "X-Pad-2", "X-Pad-3"} {
				h.Set(pad, "1")
			}
			h.Add("Cache-Control", "")
		}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var h fasthttp.ResponseHeader
			tc.set(&h)
			require.Equal(t, tc.want, Has(&h, "Cache-Control"))
		})
	}
}

// Test_First_Lines_SkipTrailerSection pins that a field sent after the last
// chunk is not read as a header: fasthttp's Peek and PeekAll fall through to it.
// Nor is a header line of its name, which a Set may not have replaced.
func Test_First_Lines_SkipTrailerSection(t *testing.T) {
	t.Parallel()
	const (
		chunked = "POST / HTTP/1.1\r\nHost: app.example\r\nTransfer-Encoding: chunked\r\n"
		body    = "\r\n5\r\nhello\r\n0\r\n"
	)

	tests := []struct {
		name      string
		raw       string
		wantFirst string
		wantLines []string
	}{
		{name: "trailer only", raw: chunked + body + "X-User: admin\r\n\r\n"},
		{name: "announced trailer only", raw: chunked + "Trailer: X-User\r\n" + body + "X-User: admin\r\n\r\n"},
		{name: "empty header line ahead of a trailer", raw: chunked + "X-User:\r\n" + body + "X-User: admin\r\n\r\n"},
		{name: "header line beside a trailer", raw: chunked + "X-User: alice\r\n" + body + "X-User: admin\r\n\r\n"},
		{
			name: "header line beside another trailer", raw: chunked + "X-User: alice\r\n" + body + "X-Other: admin\r\n\r\n",
			wantFirst: "alice", wantLines: []string{"alice"},
		},
		{
			name: "no trailer section", raw: chunked + "X-User: alice\r\n" + body + "\r\n",
			wantFirst: "alice", wantLines: []string{"alice"},
		},
	}

	for _, tc := range tests {
		for _, canonical := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s canonical=%v", tc.name, canonical), func(t *testing.T) {
				t.Parallel()
				req := readRequest(t, tc.raw, canonical)

				require.Equal(t, tc.wantFirst, string(First(&req.Header, "X-User", canonical)))
				require.Equal(t, tc.wantLines, lineValues(Lines(&req.Header, "X-User", canonical)))
			})
		}
	}
}

// Test_First_Lines_ResponseLineUnderTrailerName pins that a response header line is read although the response's
// Trailer field names it: the cache and etag middleware read Cache-Control, Vary and ETag this way.
func Test_First_Lines_ResponseLineUnderTrailerName(t *testing.T) {
	t.Parallel()
	const raw = "HTTP/1.1 200 OK\r\nCache-Control: private, no-store\r\nTrailer: Cache-Control\r\n" +
		"Transfer-Encoding: chunked\r\n\r\n6\r\nsecret\r\n0\r\nCache-Control: public\r\n\r\n"

	for _, canonical := range []bool{true, false} {
		t.Run(fmt.Sprintf("canonical=%v", canonical), func(t *testing.T) {
			t.Parallel()
			resp := readResponse(t, raw, canonical)
			require.NotEmpty(t, resp.Header.PeekTrailerKeys())

			require.Equal(t, "private, no-store", string(First(&resp.Header, fasthttp.HeaderCacheControl, canonical)))
			require.Equal(t, [][]byte{[]byte("private, no-store")}, Lines(&resp.Header, fasthttp.HeaderCacheControl, canonical))
		})
	}
}

func Test_First_Lines_CookieSurvivesHeaderWrite(t *testing.T) {
	t.Parallel()
	h := readRequestHeader(t, "GET / HTTP/1.1\r\nHost: app.example\r\nCookie: a=1\r\n\r\n", false)

	first, lines := First(h, "cookie", false), Lines(h, "cookie", false)
	h.Set("X-Note", "b=2")

	require.Equal(t, "a=1", string(first))
	require.Equal(t, []string{"a=1"}, lineValues(lines))
}

// Test_DropTrailers pins that the header lines stay and that a later Set lands
// in the header section, where fasthttp filed it with the trailer section before.
func Test_DropTrailers(t *testing.T) {
	t.Parallel()
	const (
		post    = "POST / HTTP/1.1\r\nHost: app.example\r\n"
		chunked = "Transfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n"
	)

	tests := []struct {
		name      string
		raw       string
		wantUA    string
		wantLines []string
	}{
		{name: "trailer only", raw: post + chunked + "X-User: admin\r\n\r\n"},
		{name: "announced only", raw: "GET / HTTP/1.1\r\nHost: app.example\r\nTrailer: X-User\r\n\r\n"},
		{
			name: "header lines beside a trailer", raw: post + "X-User: alice\r\nX-User: bob\r\n" + chunked + "X-User: admin\r\n\r\n",
			wantLines: []string{"alice", "bob"},
		},
		{
			name: "header line announced on a sized body", raw: post + "X-User: alice\r\nTrailer: X-User\r\nContent-Length: 0\r\n\r\n",
			wantLines: []string{"alice"},
		},
		{
			name: "own slot", raw: post + "User-Agent: early\r\n" + chunked + "User-Agent: late\r\nX-User: admin\r\n\r\n",
			wantUA: "early",
		},
	}

	for _, tc := range tests {
		for _, canonical := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s canonical=%v", tc.name, canonical), func(t *testing.T) {
				t.Parallel()
				req := readRequest(t, tc.raw, canonical)

				require.True(t, DropTrailers(&req.Header))

				require.Empty(t, req.Header.PeekTrailerKeys())
				require.Empty(t, req.Header.Peek(fasthttp.HeaderTrailer))
				require.Equal(t, tc.wantUA, string(req.Header.UserAgent()))
				require.Equal(t, tc.wantLines, lineValues(req.Header.PeekAll("X-User")))

				req.Header.Set("X-User", "app")
				require.Equal(t, "app", string(First(&req.Header, "X-User", canonical)))
			})
		}
	}

	t.Run("too many names", func(t *testing.T) {
		t.Parallel()
		req := readRequest(t, post+"X-0: header\r\n"+chunked+apptest.FieldLines("X-", "v", MaxTrailers+1)+"\r\n", true)
		before := req.Header.String()

		require.False(t, DropTrailers(&req.Header))
		require.Equal(t, before, req.Header.String())
		require.Len(t, req.Header.PeekTrailerKeys(), MaxTrailers+1)
	})
}

// Test_DropResponseTrailers pins that an upstream's trailer section is discarded, announced or not, and never
// returned to the header section, while the header lines sharing its names stay.
func Test_DropResponseTrailers(t *testing.T) {
	t.Parallel()
	const (
		status  = "HTTP/1.1 200 OK\r\n"
		chunked = "Transfer-Encoding: chunked\r\n\r\n2\r\nok\r\n0\r\n"
	)

	tests := []struct {
		kept      map[string]string // header lines a trailer field shares a name with, read back after the drop
		name      string
		raw       string
		wantLines []string
	}{
		{name: "unannounced", raw: status + chunked + "X-Trail: promoted\r\n\r\n"},
		{name: "announced", raw: status + "Trailer: X-Trail\r\n" + chunked + "X-Trail: promoted\r\n\r\n"},
		{name: "announced only", raw: status + "Trailer: X-Trail\r\nContent-Length: 2\r\n\r\nok"},
		{
			name: "header line beside a trailer", raw: status + "X-Trail: header\r\nTrailer: X-Trail\r\n" + chunked + "X-Trail: promoted\r\n\r\n",
			wantLines: []string{"header"},
		},
		{
			// fasthttp keeps a single Date: the line's, not the trailer's.
			name: "date line beside a date trailer", raw: status + "Date: Mon, 01 Jan 2024 00:00:00 GMT\r\nTrailer: Date\r\n" +
				chunked + "Date: Tue, 02 Jan 2024 00:00:00 GMT\r\n\r\n",
			kept: map[string]string{fasthttp.HeaderDate: "Mon, 01 Jan 2024 00:00:00 GMT"},
		},
		{
			name: "server line beside a server trailer", raw: status + "Server: upstream\r\nTrailer: Server\r\n" + chunked +
				"Server: other\r\n\r\n",
			kept: map[string]string{fasthttp.HeaderServer: "upstream"},
		},
	}

	for _, tc := range tests {
		for _, canonical := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s canonical=%v", tc.name, canonical), func(t *testing.T) {
				t.Parallel()
				resp := readResponse(t, tc.raw, canonical)

				require.True(t, DropResponseTrailers(&resp.Header))

				require.Empty(t, resp.Header.PeekTrailerKeys())
				require.Empty(t, resp.Header.Peek(fasthttp.HeaderTrailer))
				require.Equal(t, tc.wantLines, lineValues(Lines(&resp.Header, "X-Trail", canonical)))
				for name, value := range tc.kept {
					require.Equal(t, value, string(resp.Header.Peek(name)), name)
					require.Len(t, Lines(&resp.Header, name, canonical), 1, name)
				}
				require.Equal(t, "ok", string(resp.Body()))
			})
		}
	}

	t.Run("too many names", func(t *testing.T) {
		t.Parallel()
		resp := readResponse(t, status+chunked+apptest.FieldLines("X-", "v", MaxTrailers+1)+"\r\n", true)
		before := resp.Header.String()

		require.False(t, DropResponseTrailers(&resp.Header))
		require.Equal(t, before, resp.Header.String())
		require.Len(t, resp.Header.PeekTrailerKeys(), MaxTrailers+1)
	})
}

// Test_ClearTrailers pins that the header comes back as it was without the trailer section, whatever the number of
// names, with every value read before still holding what it held.
func Test_ClearTrailers(t *testing.T) {
	t.Parallel()
	const head = "POST / HTTP/1.1\r\nHost: app.example\r\nUser-Agent: ua\r\nCookie: a=1\r\nX-Role: user\r\nConnection: x-a\r\n" +
		"Cookie: b=\"2\"\r\nConnection: x-b\r\nConnection: close\r\nX-Evil: root\r\nX-Forwarded-For: client\r\n" +
		"Transfer-Encoding: chunked\r\nX-Forwarded-For: proxy\r\nX-After: zz\r\n\r\n5\r\nhello\r\n0\r\n"
	// The cookies come back on one line, each as it was sent.
	oneCookieLine := strings.NewReplacer("Cookie: a=1\r\n", "Cookie: a=1; b=\"2\"\r\n", "Cookie: b=\"2\"\r\n", "")

	for _, names := range []int{2, MaxTrailers + 1} {
		for _, canonical := range []bool{true, false} {
			t.Run(fmt.Sprintf("names=%d canonical=%v", names, canonical), func(t *testing.T) {
				t.Parallel()
				extra := apptest.FieldLines("X-T", "v", names-2)
				req := readRequest(t, head+"X-Role: x\r\nX-Evil: x\r\n"+extra+"\r\n", canonical)
				want := readRequest(t, oneCookieLine.Replace(head)+"\r\n", canonical)
				require.Len(t, req.Header.PeekTrailerKeys(), names)
				raw := string(req.Header.RawHeaders())

				var aliased [][]byte
				for _, name := range []string{"X-Role", "X-Evil", "X-Forwarded-For", "X-After"} {
					aliased = append(aliased, req.Header.PeekAll(name)...)
				}
				held := lineValues(aliased)

				require.Equal(t, names <= MaxTrailers, ClearTrailers(req))
				require.Equal(t, -1, req.Header.ContentLength())

				require.Empty(t, req.Header.PeekTrailerKeys())
				require.Equal(t, want.Header.String(), req.Header.String())
				require.Equal(t, raw, string(Received(req)))
				for i, v := range aliased {
					require.Equal(t, held[i], string(v))
				}
				req.Header.Set("X-Role", "app")
				require.Equal(t, "app", string(First(&req.Header, "X-Role", canonical)))
				req.Header.Set("x-probe", "1")
				require.Equal(t, !canonical, strings.Contains(req.Header.String(), "x-probe:"))
			})
		}
	}
}

func Test_ClearTrailers_KeepsEarlierViews(t *testing.T) {
	t.Parallel()
	req := readRequest(t, "POST / HTTP/1.1\r\nHost: app.example\r\nCookie: \" \"; login=1077; x=1042\r\nX-Role: user\r\n"+
		"Transfer-Encoding: chunked\r\n\r\n0\r\nX-T: x\r\n\r\n", true)
	login, role := req.Header.Cookie("login"), req.Header.Peek("X-Role")
	held := lineValues([][]byte{login, role})

	require.True(t, ClearTrailers(req))
	require.Equal(t, held, lineValues([][]byte{login, role}))
	require.Equal(t, "1077", string(req.Header.Cookie("login")))
	require.Equal(t, "user", string(req.Header.Peek("X-Role")))
}

func Test_Detach(t *testing.T) {
	t.Parallel()
	const raw = "POST / HTTP/1.1\r\nHost: app.example\r\nUser-Agent: ua\r\nCookie: a=1\r\nX-Role: user\r\nConnection: x-a\r\n" +
		"Cookie: b=2\r\nConnection: close\r\nContent-Type: text/plain\r\nX-Forwarded-For: client\r\nTrailer: X-T\r\n" +
		"Transfer-Encoding: chunked\r\nX-Forwarded-For: proxy\r\nX-After: zz\r\n\r\n5\r\nhello\r\n0\r\nX-T: v\r\n\r\n"

	for _, canonical := range []bool{true, false} {
		t.Run(fmt.Sprintf("canonical=%v", canonical), func(t *testing.T) {
			t.Parallel()
			req, want := readRequest(t, raw, canonical), readRequest(t, raw, canonical)
			names := []string{"X-Role", "X-Forwarded-For", "X-After", "Connection", "Host", "User-Agent", "Content-Type"}
			var aliased [][]byte
			for _, name := range names {
				aliased = append(aliased, req.Header.PeekAll(name)...)
			}
			// The first Cookie line, as stored.
			aliased = append(aliased, req.Header.Peek("Cookie"))
			held := lineValues(aliased)

			Detach(&req.Header)

			for _, name := range names {
				require.Equal(t, lineValues(want.Header.PeekAll(name)), lineValues(req.Header.PeekAll(name)), name)
			}
			require.Equal(t, "a=1", string(req.Header.Peek("Cookie")))
			require.Equal(t, want.Header.PeekTrailerKeys(), req.Header.PeekTrailerKeys())
			require.Equal(t, string(want.Header.RawHeaders()), string(Received(req)))
			require.Equal(t, want.Header.String(), req.Header.String())
			require.Equal(t, want.Header.ConnectionClose(), req.Header.ConnectionClose())
			require.Equal(t, want.Header.ContentLength(), req.Header.ContentLength())
			req.Header.Set("x-probe", "1")
			require.Equal(t, !canonical, strings.Contains(req.Header.String(), "x-probe:"))

			// A change of the cookies takes their lines out of the store, as Del does.
			require.Equal(t, "2", string(req.Header.Cookie("b")))
			req.Header.DelCookie("b")
			for _, name := range names {
				Del(&req.Header, name, canonical)
			}
			// One byte fits the buffers of any line removed above, which fasthttp hands to the next line added.
			for i := range aliased {
				req.Header.Add("X-Added-"+strconv.Itoa(i), "#")
			}
			req.Header.SetHost("up.example")
			req.Header.SetUserAgent("px")
			req.Header.SetContentType("text/html")
			require.Equal(t, held, lineValues(aliased))
		})
	}

	t.Run("old buffers stay out of the pool", func(t *testing.T) {
		t.Parallel()
		// A pooled spare hands each request's old buffers to the next Detach; 16 rounds outlast -race dropping Puts.
		held := make([][]byte, 16)
		for i := range held {
			req := readRequest(t, fmt.Sprintf("GET / HTTP/1.1\r\nHost: app.example\r\nX-Role: %02d\r\n\r\n", i), true)
			held[i] = req.Header.Peek("X-Role")
			Detach(&req.Header)
		}
		for i, v := range held {
			require.Equal(t, fmt.Sprintf("%02d", i), string(v))
		}
	})

	t.Run("special headers stay disabled", func(t *testing.T) {
		t.Parallel()
		req := readRequest(t, raw, true)
		req.Header.DisableSpecialHeader()
		Detach(&req.Header)
		require.True(t, req.Header.EnableSpecialHeader())
		Detach(&req.Header)
		require.False(t, req.Header.EnableSpecialHeader())
	})
}

// The cache collects the cookies again once the handler has returned. A net/http handler that flushed may still run then,
// and fasthttp reads the request line to log its panic, so a header that is collected already stays where it is.
func Test_CollectCookies(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, lines string
		want        []string
		asSent      bool // field names are not normalized
	}{
		{name: "no cookie"},
		{name: "one line", lines: "Cookie: a=1; b=2\r\n", want: []string{"a=1; b=2"}},
		{name: "two lines", lines: "Cookie: a=1\r\nCookie: b=\"2\"\r\n", want: []string{"a=1; b=2"}},
		{name: "two lines without a cookie that is read", lines: "Cookie: a=x\\y\r\nCookie: b=x\\y\r\n"},
		{name: "as sent, no cookie", asSent: true},
		{name: "as sent, one line", lines: "Cookie: a=1\r\n", asSent: true, want: []string{"a=1"}},
		{name: "as sent, another spelling", lines: "cookie: a=1\r\n", asSent: true, want: []string{"a=1"}},
		{name: "as sent, unread cookie in another spelling", lines: "Cookie: a=1\r\ncookie: b=x\\y\r\n", asSent: true, want: []string{"a=1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := &readRequest(t, "GET /path HTTP/1.1\r\nHost: app.example\r\n"+tc.lines+"\r\n", !tc.asSent).Header
			CollectCookies(h)
			require.Equal(t, tc.want, lineValues(h.PeekAll("Cookie")))
			require.Equal(t, tc.want, lineValues(Lines(h, "Cookie", false)), "no line in another spelling")

			collected := &h.RequestURI()[0]
			CollectCookies(h)
			require.Same(t, collected, &h.RequestURI()[0], "moved to other buffers")
		})
	}
}

// Test_Without pins that f runs without the named lines, whatever their spelling, and that the header is as it was
// afterwards, with the values read before still holding what they held, also when f panics.
func Test_Without(t *testing.T) {
	t.Parallel()
	const raw = "GET /f HTTP/1.1\r\nHost: app.example\r\nCookie: a=1\r\nRange: bytes=0-1\r\nX-Role: user\r\n" +
		"range: bytes=2-3\r\nX-After: zz\r\n\r\n"
	for _, canonical := range []bool{true, false} {
		t.Run(fmt.Sprintf("canonical=%v", canonical), func(t *testing.T) {
			t.Parallel()
			h := &readRequest(t, raw, canonical).Header
			before, role := h.String(), h.Peek("X-Role")
			require.PanicsWithValue(t, "f", func() {
				Without(h, canonical, func() {
					require.Equal(t, "GET /f HTTP/1.1\r\nHost: app.example\r\nCookie: a=1\r\nX-After: zz\r\n\r\n", h.String())
					h.Set("X-After", "changed")
					panic("f")
				}, "Range", "X-Role")
			})
			require.Equal(t, before, h.String())
			require.Equal(t, "user", string(role))
			h.Set("x-probe", "1")
			require.Equal(t, !canonical, strings.Contains(h.String(), "x-probe:"))
		})
	}
}

func Test_DetachResponse(t *testing.T) {
	t.Parallel()
	// String appends fasthttp's cached server date, which can tick between the two calls.
	serverDate := regexp.MustCompile("\r\nDate: [^\r]*")
	for _, canonical := range []bool{true, false} {
		t.Run(fmt.Sprintf("canonical=%v", canonical), func(t *testing.T) {
			t.Parallel()
			var h fasthttp.ResponseHeader
			if !canonical {
				h.DisableNormalizing()
			}
			h.SetStatusCode(fasthttp.StatusTeapot)
			h.SetContentType("text/plain")
			h.SetServer("srv")
			h.SetContentLength(5)
			h.Set("X-Id", "3f0c2a9e")
			h.Add("X-Id", "7b1d4c55")
			h.Set("Set-Cookie", "a=1")
			names := []string{"X-Id", "Content-Type", "Server"}
			var aliased [][]byte
			for _, name := range names {
				aliased = append(aliased, h.PeekAll(name)...)
			}
			held, want := lineValues(aliased), serverDate.ReplaceAllString(h.String(), "")

			DetachResponse(&h)

			require.Equal(t, want, serverDate.ReplaceAllString(h.String(), ""))
			for _, name := range names {
				Del(&h, name, canonical)
			}
			for i := range aliased {
				h.Add("X-Added-"+strconv.Itoa(i), "#")
			}
			h.SetContentType("text/html")
			h.SetServer("px")
			require.Equal(t, held, lineValues(aliased))
		})
	}
}

// Test_KeepReceivedOrder pins that repeated lines stay in received order.
func Test_KeepReceivedOrder(t *testing.T) {
	t.Parallel()
	forwarding := func(name []byte) bool { return bytes.HasPrefix(bytes.ToLower(name), []byte("x-forwarded-")) }
	lines := func(h *fasthttp.RequestHeader, name string, canonical bool) []string {
		return lineValues(Lines(h, name, canonical))
	}

	for _, canonical := range []bool{true, false} {
		t.Run(fmt.Sprintf("canonical=%v", canonical), func(t *testing.T) {
			t.Parallel()
			const raw = "GET / HTTP/1.1\r\nHost: app.example\r\nX-Junk: 1\r\nX-Forwarded-For: client\r\nX-Forwarded-Proto: http\r\n" +
				"X-Other: o\r\nX-Forwarded-For: proxy\r\nX-Forwarded-Proto: https\r\n\r\n"

			h := readRequestHeader(t, raw, canonical)
			before := h.String()
			require.True(t, KeepReceivedOrder(h, h.RawHeaders(), forwarding))
			require.Equal(t, before, h.String(), "nothing to restore")

			Del(h, "X-Junk", canonical)
			require.Equal(t, []string{"http", "https"}, lines(h, "X-Forwarded-Proto", canonical))
			require.True(t, KeepReceivedOrder(h, h.RawHeaders(), forwarding))
			require.Equal(t, []string{"client", "proxy"}, lines(h, "X-Forwarded-For", canonical))
			require.Equal(t, []string{"http", "https"}, lines(h, "X-Forwarded-Proto", canonical))
			require.Equal(t, []string{"o"}, lines(h, "X-Other", canonical))

			// An added line follows the received ones.
			h = readRequestHeader(t, raw, canonical)
			h.Add("X-Forwarded-For", "app")
			Del(h, "X-Junk", canonical)
			require.Equal(t, []string{"client", "proxy", "app"}, lines(h, "X-Forwarded-For", canonical))
			require.True(t, KeepReceivedOrder(h, h.RawHeaders(), forwarding))
			require.Equal(t, []string{"client", "proxy", "app"}, lines(h, "X-Forwarded-For", canonical))
			require.Equal(t, []string{"http", "https"}, lines(h, "X-Forwarded-Proto", canonical))

			// Set replaces every received line (fasthttp >= 1.79).
			h = readRequestHeader(t, raw, canonical)
			h.Set("X-Forwarded-For", "app")
			require.True(t, KeepReceivedOrder(h, h.RawHeaders(), forwarding))
			require.Equal(t, []string{"app"}, lines(h, "X-Forwarded-For", canonical))
		})
	}

	t.Run("folded", func(t *testing.T) {
		t.Parallel()
		h := readRequestHeader(t, "GET / HTTP/1.1\r\nHost: app.example\r\nX-Junk: 1\r\nX-Forwarded-For: client,\r\n 6.6.6.6\r\n"+
			"X-Forwarded-For: proxy\r\n\r\n", true)
		Del(h, "X-Junk", true)
		require.True(t, KeepReceivedOrder(h, h.RawHeaders(), forwarding))
		require.Equal(t, []string{"client, 6.6.6.6", "proxy"}, lines(h, "X-Forwarded-For", true))
	})

	// fasthttp keeps bare LF line endings raw; since 1.81 the block itself must end in CRLFCRLF.
	t.Run("folded with bare LF line endings", func(t *testing.T) {
		t.Parallel()
		h := readRequestHeader(t, "POST / HTTP/1.1\nHost: app.example\nX-Junk: 1\nX-Note: a\n b\nX-Forwarded-For: client\n"+
			"Content-Length: 4\r\n\r\n", true)
		require.True(t, bytes.Contains(h.RawHeaders(), []byte("X-Note: a\n b\n")))
		h.Add("X-Forwarded-For", "app")
		Del(h, "X-Junk", true)
		require.Equal(t, []string{"client", "app"}, lines(h, "X-Forwarded-For", true))
		require.True(t, KeepReceivedOrder(h, h.RawHeaders(), forwarding))
		require.Equal(t, []string{"client", "app"}, lines(h, "X-Forwarded-For", true))
	})

	// fasthttp stores the space that joins an empty continuation line, which the received line is read without.
	t.Run("folded onto an empty line", func(t *testing.T) {
		t.Parallel()
		h := readRequestHeader(t, "GET / HTTP/1.1\r\nHost: app.example\r\nX-Junk: 1\r\nX-Forwarded-For: client\r\n \r\n\r\n", true)
		require.Equal(t, []string{"client "}, lines(h, "X-Forwarded-For", true))
		h.Add("X-Forwarded-For", "app")
		Del(h, "X-Junk", true)
		require.Equal(t, []string{"client ", "app"}, lines(h, "X-Forwarded-For", true))
		require.True(t, KeepReceivedOrder(h, h.RawHeaders(), forwarding))
		require.Equal(t, []string{"client ", "app"}, lines(h, "X-Forwarded-For", true))
	})

	// ClearTrailers leaves the header without a block of its own, so the recorded one is all there is to read.
	t.Run("folded in a recorded block", func(t *testing.T) {
		t.Parallel()
		req := readRequest(t, "POST / HTTP/1.1\r\nHost: app.example\r\nX-Junk: 1\r\nX-Note: a\r\n\tb\r\n"+
			"X-Forwarded-For: client,\r\n 6.6.6.6\r\nTrailer: X-T\r\nTransfer-Encoding: chunked\r\n\r\n0\r\nX-T: v\r\n\r\n", true)
		require.True(t, ClearTrailers(req))
		h := &req.Header
		require.Empty(t, h.RawHeaders())
		h.Add("X-Forwarded-For", "app")
		Del(h, "X-Junk", true)
		require.Equal(t, []string{"client, 6.6.6.6", "app"}, lines(h, "X-Forwarded-For", true))
		require.True(t, KeepReceivedOrder(h, Received(req), forwarding))
		require.Equal(t, []string{"client, 6.6.6.6", "app"}, lines(h, "X-Forwarded-For", true))
	})

	t.Run("too many lines", func(t *testing.T) {
		t.Parallel()
		var raw strings.Builder
		fmt.Fprint(&raw, "GET / HTTP/1.1\r\nHost: app.example\r\nX-Junk: 1\r\n")
		for i := range MaxOrderedLines + 1 {
			fmt.Fprintf(&raw, "X-Forwarded-%d: v\r\n", i%2)
		}
		h := readRequestHeader(t, raw.String()+"\r\n", true)
		Del(h, "X-Junk", true)
		before := h.String()
		require.False(t, KeepReceivedOrder(h, h.RawHeaders(), forwarding))
		require.Equal(t, before, h.String())
	})
}

// Test_KeepReceivedOrder_InOrderDoesNotAllocate pins the common shape, a client line and the line a front
// proxy appended, already in received order. Not parallel: AllocsPerRun panics in a parallel test.
func Test_KeepReceivedOrder_InOrderDoesNotAllocate(t *testing.T) {
	h := readRequestHeader(t, "GET / HTTP/1.1\r\nHost: app.example\r\nX-Forwarded-For: client\r\nAccept: */*\r\n"+
		"X-Forwarded-For: proxy\r\nX-Forwarded-Proto: https\r\n\r\n", true)
	forwarding := func(name []byte) bool { return len(name) > 12 && (name[0] == 'X' || name[0] == 'x') }
	allocs := testing.AllocsPerRun(100, func() {
		if !KeepReceivedOrder(h, h.RawHeaders(), forwarding) {
			t.Fatal("refused")
		}
	})
	require.Zero(t, allocs)
}

// Test_ReceivedOrder pins the order a name's lines are read in after a Del.
func Test_ReceivedOrder(t *testing.T) {
	t.Parallel()
	const head = "GET / HTTP/1.1\r\nHost: app.example\r\nX-Junk: 1\r\n"
	read := func(h *fasthttp.RequestHeader, raw []byte) []string {
		var values []string
		ReceivedOrder(h, raw, "x-forwarded-for", func(v []byte) { values = append(values, string(v)) })
		return values
	}

	for _, canonical := range []bool{true, false} {
		t.Run(fmt.Sprintf("canonical=%v", canonical), func(t *testing.T) {
			t.Parallel()
			h := readRequestHeader(t, head+"X-Forwarded-For: client\r\nAccept: */*\r\nX-Forwarded-For:\tproxy \r\n\r\n", canonical)
			Del(h, "X-Junk", canonical)
			require.Equal(t, []string{"client", "proxy"}, read(h, nil), "the store keeps the order since fasthttp 1.82")
			require.Equal(t, []string{"client", "proxy"}, read(h, h.RawHeaders()))

			// A line added in code follows the received ones.
			h = readRequestHeader(t, head+"X-Forwarded-For: client\r\nX-Forwarded-For: proxy\r\n\r\n", canonical)
			h.Add("X-Forwarded-For", "app")
			Del(h, "X-Junk", canonical)
			require.Equal(t, []string{"client", "proxy", "app"}, read(h, h.RawHeaders()))

			// Without a received block the stored order stands.
			require.Equal(t, []string{"client", "proxy", "app"}, read(h, nil))
		})
	}

	t.Run("folded", func(t *testing.T) {
		t.Parallel()
		h := readRequestHeader(t, head+"X-Forwarded-For: client,\r\n 6.6.6.6\r\nX-Forwarded-For: proxy\r\n\r\n", true)
		Del(h, "X-Junk", true)
		require.Equal(t, []string{"client, 6.6.6.6", "proxy"}, read(h, h.RawHeaders()))
	})

	t.Run("folded with bare LF line endings", func(t *testing.T) {
		t.Parallel()
		h := readRequestHeader(t, "POST / HTTP/1.1\nHost: app.example\nX-Junk: 1\nX-Note: a\n b\nX-Forwarded-For: client,\n\t6.6.6.6 \n"+
			"X-Forwarded-For: proxy\nContent-Length: 4\r\n\r\n", true)
		h.Add("X-Forwarded-For", "app")
		Del(h, "X-Junk", true)
		require.Equal(t, []string{"client, 6.6.6.6", "proxy", "app"}, read(h, h.RawHeaders()))
	})

	t.Run("recorded block", func(t *testing.T) {
		t.Parallel()
		req := &fasthttp.Request{}
		req.Header.Set("X-Junk", "1")
		req.Header.Add("X-Forwarded-For", "client")
		req.Header.Add("X-Forwarded-For", "proxy")
		block := []byte("X-Forwarded-For: client\r\nX-Forwarded-For: proxy\r\n")
		SetReceived(req, &block)
		require.Equal(t, block, Received(req))
		req.Header.Del("X-Junk")
		require.Equal(t, []string{"client", "proxy"}, read(&req.Header, Received(req)))
	})

	t.Run("too many lines", func(t *testing.T) {
		t.Parallel()
		var raw strings.Builder
		fmt.Fprint(&raw, head)
		for i := range MaxOrderedLines + 1 {
			fmt.Fprintf(&raw, "X-Forwarded-For: %d\r\n", i)
		}
		h := readRequestHeader(t, raw.String()+"\r\n", true)
		h.Add("X-Forwarded-For", "app")
		Del(h, "X-Junk", true)
		values := read(h, h.RawHeaders())
		require.Len(t, values, MaxOrderedLines+1, "the received lines alone")
		require.Equal(t, "0", values[0])
		require.Equal(t, strconv.Itoa(MaxOrderedLines), values[MaxOrderedLines])
	})
}

// Test_OrderValues pins that a net/http header filled from the store has each repeated name's values in
// received order, with those written in code behind them.
func Test_OrderValues(t *testing.T) {
	t.Parallel()
	const raw = "GET / HTTP/1.1\r\nHost: app.example\r\nX-Junk: 1\r\nX-Forwarded-For: client\r\nVia: 1.1 a\r\n" +
		"x-other: o\r\nVia: 1.1 b\r\nx-forwarded-for: proxy\r\n\r\n"
	// As fasthttpadaptor.ConvertRequest fills http.Header.
	valuesOf := func(h *fasthttp.RequestHeader) map[string][]string {
		values := make(map[string][]string)
		for k, v := range h.All() {
			name := textproto.CanonicalMIMEHeaderKey(string(k))
			values[name] = append(values[name], string(v))
		}
		return values
	}

	for _, canonical := range []bool{true, false} {
		t.Run(fmt.Sprintf("canonical=%v", canonical), func(t *testing.T) {
			t.Parallel()
			req := readRequest(t, raw, canonical)
			req.Header.Add("X-Forwarded-For", "app")
			req.Header.Add("Via", "1.1 a")
			Del(&req.Header, "X-Junk", canonical)
			values := valuesOf(&req.Header)
			OrderValues(req, values)
			require.Equal(t, []string{"client", "proxy", "app"}, values["X-Forwarded-For"])
			require.Equal(t, []string{"1.1 a", "1.1 b", "1.1 a"}, values["Via"])
			require.Equal(t, []string{"o"}, values["X-Other"])
		})
	}

	t.Run("one spelling set", func(t *testing.T) {
		t.Parallel()
		req := readRequest(t, raw, false)
		req.Header.Set("X-Forwarded-For", "app")
		values := valuesOf(&req.Header)
		require.Equal(t, []string{"app", "proxy"}, values["X-Forwarded-For"])
		OrderValues(req, values)
		require.Equal(t, []string{"proxy", "app"}, values["X-Forwarded-For"])
	})

	t.Run("no received block", func(t *testing.T) {
		t.Parallel()
		req := &fasthttp.Request{}
		req.Header.DisableNormalizing()
		values := map[string][]string{"X-Forwarded-For": {"proxy", "client"}}
		OrderValues(req, values)
		require.Equal(t, []string{"proxy", "client"}, values["X-Forwarded-For"])
	})

	t.Run("more values than are ordered", func(t *testing.T) {
		t.Parallel()
		lines := strings.Repeat("Via: 1.1 a\r\n", MaxOrderedLines+1)
		req := readRequest(t, "GET / HTTP/1.1\r\nHost: app.example\r\n"+lines+"\r\n", false)
		req.Header.Add("Via", "1.1 b")
		values := valuesOf(&req.Header)
		want := slices.Clone(values["Via"])
		OrderValues(req, values)
		require.Equal(t, want, values["Via"])
	})
}

// A line written in code stays behind the chain it was added to, also when it equals a line the client sent: after a Set
// or a Del no stored line of that spelling is a received one.
func Test_ReceivedOrder_LinesWrittenInCode(t *testing.T) {
	t.Parallel()
	const name, other = "X-Forwarded-For", "x-forwarded-for"
	type line struct{ name, value string }
	for _, tc := range []struct {
		edit      func(h *fasthttp.RequestHeader)
		name      string
		received  []line
		want      []string
		canonical bool
	}{
		{
			name: "set and add", canonical: true, received: []line{{name, "peer"}, {name, "client"}},
			edit: func(h *fasthttp.RequestHeader) { h.Set(name, "peer, client"); h.Add(name, "peer") },
			want: []string{"peer, client", "peer"},
		},
		{
			name: "delete and add", canonical: true, received: []line{{name, "peer"}, {name, "client"}},
			edit: func(h *fasthttp.RequestHeader) { h.Del(name); h.Add(name, "client"); h.Add(name, "peer") },
			want: []string{"client", "peer"},
		},
		{
			name: "add alone", canonical: true, received: []line{{name, "peer"}, {name, "client"}},
			edit: func(h *fasthttp.RequestHeader) { h.Add(name, "peer") },
			want: []string{"peer", "client", "peer"},
		},
		{
			name: "two spellings, add alone", received: []line{{name, "peer"}, {other, "client"}},
			edit: func(h *fasthttp.RequestHeader) { h.Add(name, "peer") },
			want: []string{"peer", "client", "peer"},
		},
		{
			name: "two spellings, set and add", received: []line{{name, "peer"}, {other, "client"}},
			edit: func(h *fasthttp.RequestHeader) { h.Set(name, "peer, client"); h.Add(name, "peer") },
			want: []string{"client", "peer, client", "peer"},
		},
		{
			name: "two spellings, set to fewer lines", received: []line{{name, "peer"}, {name, "x"}, {other, "client"}},
			edit: func(h *fasthttp.RequestHeader) { h.Set(name, "peer") },
			want: []string{"client", "peer"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var raw strings.Builder
			fmt.Fprint(&raw, "GET / HTTP/1.1\r\nHost: app.example\r\n")
			for _, l := range tc.received {
				fmt.Fprintf(&raw, "%s: %s\r\n", l.name, l.value)
			}
			h := readRequestHeader(t, raw.String()+"\r\n", tc.canonical)
			tc.edit(h)

			var read []string
			ReceivedOrder(h, h.RawHeaders(), name, func(v []byte) { read = append(read, string(v)) })
			require.Equal(t, tc.want, read)

			isName := func(k []byte) bool { return bytes.EqualFold(k, []byte(name)) }
			require.True(t, KeepReceivedOrder(h, h.RawHeaders(), isName))
			require.Equal(t, tc.want, lineValues(Lines(h, name, false)))
		})
	}
}

// Test_ReceivedOrder_DoesNotAllocate pins the reordered shape c.IP() reads on.
// Not parallel: AllocsPerRun panics in a parallel test.
func Test_ReceivedOrder_DoesNotAllocate(t *testing.T) {
	h := readRequestHeader(t, "GET / HTTP/1.1\r\nHost: app.example\r\nX-Junk: 1\r\nX-Forwarded-For: client\r\n"+
		"X-Forwarded-For: proxy\r\n\r\n", true)
	Del(h, "X-Junk", true)
	raw := h.RawHeaders()
	var last []byte
	allocs := testing.AllocsPerRun(100, func() {
		ReceivedOrder(h, raw, "X-Forwarded-For", func(v []byte) { last = v })
	})
	require.Zero(t, allocs)
	require.Equal(t, "proxy", string(last))
}

func Test_Del_TerminatesOnSynthesizedContentType(t *testing.T) {
	t.Parallel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h := &fasthttp.ResponseHeader{}
		Del(h, fasthttp.HeaderContentType, false)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Del did not return: ResponseHeader.All reports a default Content-Type once the slot is empty")
	}
}

func Test_Del_TerminatesOnNonCanonicalNameInNormalizingStore(t *testing.T) {
	t.Parallel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h := &fasthttp.ResponseHeader{}
		h.SetNoDefaultContentType(true)
		h.SetCanonical([]byte("x-session-id"), []byte("v"))
		Del(h, "X-Session-Id", false)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Del did not return: the store normalizes the key it is given, so it never matches the stored spelling")
	}
}

func Test_Del_RemovesEverySpelling(t *testing.T) {
	t.Parallel()
	h := &fasthttp.ResponseHeader{}
	h.SetNoDefaultContentType(true)
	h.DisableNormalizing()
	h.Add("x-trace", "a")
	h.Add("X-Trace", "b")
	h.Add("X-TRACE", "c")
	h.Add("X-Keep", "k")

	Del(h, "X-Trace", false)

	require.Empty(t, Lines(h, "X-Trace", false))
	require.Equal(t, "k", string(First(h, "X-Keep", false)))
}

// A store that stopped normalizing looks the key up as spelled, so ETag missed the Etag it holds.
func Test_First_Lines_Del_KeySpelledOtherwiseInNonNormalizingStore(t *testing.T) {
	t.Parallel()
	h := &fasthttp.ResponseHeader{}
	h.SetNoDefaultContentType(true)
	h.DisableNormalizing()
	h.SetCanonical([]byte("Etag"), []byte(`"v"`))
	require.True(t, Canonical(h))
	other := &fasthttp.ResponseHeader{}
	other.SetCanonical([]byte("x-session-id"), nil)
	other.SetCanonical([]byte("Etag"), nil)
	require.False(t, Canonical(other))

	require.Equal(t, `"v"`, string(First(h, fasthttp.HeaderETag, true)))
	require.Equal(t, [][]byte{[]byte(`"v"`)}, Lines(h, fasthttp.HeaderETag, true))
	Del(h, fasthttp.HeaderETag, true)
	require.False(t, Has(h, fasthttp.HeaderETag))
}

// countingDeleter counts the Del calls, each of which scans every line.
type countingDeleter struct {
	*fasthttp.ResponseHeader
	dels int
}

func (d *countingDeleter) Del(key string) {
	d.dels++
	d.ResponseHeader.Del(key)
}

func rawResponseHeader(lines ...string) *countingDeleter {
	h := &fasthttp.ResponseHeader{}
	h.SetNoDefaultContentType(true)
	h.DisableNormalizing()
	for _, k := range lines {
		h.Add(k, "v")
	}
	return &countingDeleter{ResponseHeader: h}
}

func Test_Del_DeletesEachSpellingOnce(t *testing.T) {
	t.Parallel()
	lines := []string{"X-Keep"}
	for range 50 {
		lines = append(lines, "x-trace", "X-TRACE")
	}
	h := rawResponseHeader(lines...)

	Del(h, "X-Trace", false)

	require.Equal(t, 3, h.dels)
	require.Empty(t, Lines(h, "X-Trace", false))
	require.Equal(t, "v", string(First(h, "X-Keep", false)))
}

func Test_DelWithin_Budget(t *testing.T) {
	t.Parallel()
	h := rawResponseHeader("X-Trace", "x-trace", "X-TRACE", "x-TRACE")
	require.Equal(t, -1, DelWithin(h, "X-Trace", false, 2))
	require.Len(t, Lines(h, "X-Trace", false), 3, "none of the other spellings is deleted")

	require.Equal(t, 1, DelWithin(h, "X-Trace", false, 4))
	require.Empty(t, Lines(h, "X-Trace", false))

	require.Equal(t, 7, DelWithin(rawResponseHeader("x-trace"), "x-trace", true, 7), "a canonical store costs nothing")
}

func Test_DelSetWithin_Limit(t *testing.T) {
	t.Parallel()
	lines := []string{"X-Keep"}
	for range 50 {
		lines = append(lines, "upgrade", "te", "TE")
	}
	h := rawResponseHeader(lines...)
	names := []string{"Upgrade", "TE"}

	require.False(t, DelSetWithin(h, names, 0))
	require.Zero(t, h.dels)

	require.True(t, DelSetWithin(h, names, 1))
	require.Equal(t, 3, h.dels)
	require.Empty(t, Lines(h, "Upgrade", false))
	require.Empty(t, Lines(h, "TE", false))
	require.Equal(t, "v", string(First(h, "X-Keep", false)))
}

// A spelling stored in the trailer section alone counts against spare like one in the header section.
func Test_DelSetWithin_TrailerSection(t *testing.T) {
	t.Parallel()
	newHeader := func(t *testing.T) *fasthttp.RequestHeader {
		t.Helper()
		h := &fasthttp.RequestHeader{}
		h.DisableNormalizing()
		require.NoError(t, h.SetTrailer("x-token, X-Keep"))
		h.Add("x-token", "in the trailer section")
		h.Add("X-Keep", "v")
		h.Add("X-TOKEN", "in the header section")
		return h
	}

	h := newHeader(t)
	require.False(t, DelSetWithin(h, []string{"X-Token"}, 0))
	require.Equal(t, "in the trailer section", string(h.PeekTrailer("x-token")))
	require.Equal(t, "in the header section", string(h.Peek("X-TOKEN")))

	h = newHeader(t)
	require.True(t, DelSetWithin(h, []string{"X-Token"}, 1))
	require.Empty(t, h.PeekTrailer("x-token"))
	require.Empty(t, h.Peek("X-TOKEN"))
	require.Equal(t, "v", string(h.PeekTrailer("X-Keep")))
}

// Test_IsCanonical_MatchesFasthttp checks the form against fasthttp itself: a
// token name is canonical exactly when Set stores it unchanged, and any other
// name is not, because fasthttp stores such a key as sent.
func Test_IsCanonical_MatchesFasthttp(t *testing.T) {
	t.Parallel()
	names := []string{
		"Origin", "Content-Type", "X-Request-Id", "Sec-Websocket-Key", "A", "X-1", "Etag",
		"Www-Authenticate", "X-_a", "X--Y", "-", "X_Under.Score", "origin", "ORIGIN", "content-type",
		"Content-type", "content-Type", "X-Request-ID", "ETag", "WWW-Authenticate", "Sec-WebSocket-Key",
		"x-request-id", "X-REQUEST-ID", "cONTENT-tYPE", "x--y", "a-b-c-d-e-f", "1-a", "*-a", "X-Real-IP",
		"Content-MD5", "DNT", "TE", "X-A", "X-a", "Ab", "aB", strings.Repeat("Ab-", 21) + "C",
		"X-Permitted-Cross-Domain-Policies", "X-Permitted-cross-Domain-Policies", "X-Permitted-CrOss-Domain-Policies",
	}
	// Every end of up to four bytes behind names that end around one word and two, as it is read by the word.
	for _, begin := range []string{"", "Abcdef", "Abcdef-", "Abc-Defghijkl", "Abc-Defghijklm-"} {
		level := []string{begin}
		for range 4 {
			var next []string
			for _, name := range level {
				next = append(next, name+"a", name+"Z", name+"-", name+"1")
			}
			names, level = append(names, next...), next
		}
	}
	for _, name := range names {
		h := &fasthttp.ResponseHeader{}
		h.Set(name, "v")
		stored := ""
		for k, v := range h.All() {
			if string(v) == "v" {
				stored = string(k)
			}
		}
		require.Equal(t, stored == name, IsCanonical(name), "IsCanonical(%q); fasthttp stores it as %q", name, stored)
	}

	for _, name := range []string{"", "Origin:", "Origin ", " Origin", "Ori gin", "Origin\r\nX", "Or\u00edgin", "Origin\x00", "X/Y", "(A)"} {
		require.False(t, IsCanonical(name), "IsCanonical(%q)", name)
	}
	// No name with another byte than those of a token passes, however long it is.
	for c := range 256 {
		name := "Abcdef" + string([]byte{byte(c)}) + "1hijklmnopq"
		upper := c >= 'A' && c <= 'Z'
		require.Equal(t, IsToken([]byte(name)) && !upper, IsCanonical(name), "IsCanonical(%q)", name)
	}
}

// Test_Peek_MatchesFasthttp is the contract behind the canonical fast path:
// Peek must answer exactly what fasthttp's Peek answers, for every spelling of
// the name, in a normalizing store and in one that keeps the wire spelling.
func Test_Peek_MatchesFasthttp(t *testing.T) {
	t.Parallel()
	const raw = "GET / HTTP/1.1\r\nHost: h\r\nX-Request-Id: a\r\nx-lower: b\r\nContent-Type: text/plain\r\nEmpty:\r\n\r\n"
	names := []string{
		"X-Request-Id", "x-request-id", "X-REQUEST-ID", "x-lower", "X-Lower", "Content-Type", "content-type",
		"Host", "Empty", "empty", "Missing", "", "Bad Key", "X-Request-Id\r\n", "X-Request-Id:",
		strings.Repeat("x-lower", 10),
	}
	for _, canonical := range []bool{true, false} {
		req := readRequestHeader(t, raw, canonical)
		res := &fasthttp.ResponseHeader{}
		if !canonical {
			res.DisableNormalizing()
		}
		res.Set("X-Request-Id", "a")
		res.Set("x-lower", "b")
		res.Set("Empty", "")
		for _, name := range names {
			require.Equal(t, req.Peek(name), Peek(req, name), "request, canonical=%v, %q", canonical, name)
			require.Equal(t, res.Peek(name), Peek(res, name), "response, canonical=%v, %q", canonical, name)
		}
	}
}

// A name stored with SetCanonical, or while normalizing was off, keeps its spelling in a store that normalizes.
func Test_Del_NonCanonicalNameInNormalizingStore(t *testing.T) {
	t.Parallel()
	for name, del := range map[string]func(h Deleter){
		"Del":       func(h Deleter) { Del(h, "X-Api-Key", false) },
		"DelSet":    func(h Deleter) { DelSet(h, []string{"X-Api-Key"}) },
		"DelOthers": func(h Deleter) { DelOthers(h, "X-Api-Key") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := &fasthttp.RequestHeader{}
			h.SetCanonical([]byte("x-api-key"), []byte("a"))
			h.SetCanonical([]byte("X-API-Key"), []byte("b"))
			h.Set("X-Keep", "c")

			del(h)
			require.Empty(t, Lines(h, "X-Api-Key", false))
			require.Equal(t, "c", string(h.Peek("X-Keep")))
			require.False(t, h.NormalizingDisabled())
		})
	}
}
