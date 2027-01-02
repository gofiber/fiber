package sse

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/fiber/v3/middleware/compress"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

const dataFrameOverhead = len("data: \n\n")

// sseTestOpening is what a stream without a Retry starts with: the comment that takes the
// response header to the client before the handler has an event to send.
const sseTestOpening = ":\n\n"

type panicStringer struct{}

func (*panicStringer) String() string {
	panic("String must not be called for SSE data")
}

// sseTestFrame writes event with writeEvent and returns what reached the writer.
func sseTestFrame(t *testing.T, event Event) string {
	t.Helper()

	var buf bytes.Buffer
	w := bufio.NewWriter(&buf)
	require.NoError(t, writeEvent(w, event))
	require.NoError(t, w.Flush())
	return buf.String()
}

// sseTestStream returns a stream that writes to the returned buffer and is
// closed when the test ends.
func sseTestStream(t *testing.T) (*Stream, *bytes.Buffer) {
	t.Helper()

	var buf bytes.Buffer
	stream := newStream(context.Background(), bufio.NewWriter(&buf), "")
	t.Cleanup(stream.closeStream)
	return stream, &buf
}

// sseTestOnClose serves handler behind an OnClose hook and returns the error
// the hook received. The test fails if the hook is not called.
func sseTestOnClose(t *testing.T, handler func(fiber.Ctx, *Stream) error) error {
	t.Helper()

	closed := make(chan error, 1)

	app := fiber.New()
	app.Get("/events", New(Config{
		DisableHeartbeat: true,
		Handler:          handler,
		OnClose:          func(_ fiber.Ctx, err error) { closed <- err },
	}))

	apptest.Expect(t, app, "/events", fiber.StatusOK)
	return apptest.Recv(t, closed, time.Second, "OnClose was not called")
}

// sseTestConn serves app on an in-memory listener and returns a connection that
// has sent GET /events. Unlike the connection of app.Test, its pipe honors the write
// deadlines of the server, and a client that does not read blocks the server.
func sseTestConn(t *testing.T, app *fiber.App) net.Conn {
	t.Helper()

	conn := apptest.Dial(t, apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true}))
	_, err := io.WriteString(conn, "GET /events HTTP/1.1\r\nHost: x\r\n\r\n")
	require.NoError(t, err)
	return conn
}

// sseTestTCPConn serves app on loopback TCP and returns a connection that has sent
// GET /events. Unlike the pipe of sseTestConn, a socket fails a write past its deadline
// at once, even when its buffer has room.
func sseTestTCPConn(t *testing.T, app *fiber.App) net.Conn {
	t.Helper()

	ln, err := net.Listen(fiber.NetworkTCP4, "127.0.0.1:0")
	require.NoError(t, err)
	served := make(chan error, 1)
	go func() { served <- app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
	conn, err := net.Dial(fiber.NetworkTCP4, ln.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, conn.Close())
		require.NoError(t, app.Shutdown())
		<-served
	})
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = io.WriteString(conn, "GET /events HTTP/1.1\r\nHost: x\r\n\r\n")
	require.NoError(t, err)
	return conn
}

// Test_SSE_EventFrames covers the frame writeEvent writes for an event.
func Test_SSE_EventFrames(t *testing.T) {
	t.Parallel()
	longLine := strings.Repeat("x", 5000)
	for _, tc := range []struct {
		name  string
		want  string
		event Event
	}{
		{
			name:  "writes frame",
			event: Event{ID: " 42 ", Name: "update", Data: "one\r\ntwo", Retry: 2500 * time.Millisecond},
			want:  "id: 42\nevent: update\nretry: 2500\ndata: one\ndata: two\n\n",
		},
		{name: "omits whitespace-only fields", event: Event{ID: "   ", Name: "   ", Data: "ok"}, want: "data: ok\n\n"},
		// panicStringer.String panics: a typed nil must be JSON encoded, never stringified.
		{name: "JSON encodes typed nil stringer", event: Event{Data: (*panicStringer)(nil)}, want: "data: null\n\n"},
		{name: "omits data for untyped nil", event: Event{ID: "42"}, want: "id: 42\n\n"},
		// Only an id must not hold NUL: a client keeps it in an event name or the data.
		{name: "keeps NUL in name and data", event: Event{Name: "a\x00b", Data: "c\x00d"}, want: "event: a\x00b\ndata: c\x00d\n\n"},
		{name: "writes UTF-8 id", event: Event{ID: "évé-1", Data: "x"}, want: "id: évé-1\ndata: x\n\n"},
		{name: "trims tabs around id only", event: Event{ID: "\t 4\t2 \t", Data: "x"}, want: "id: 4\t2\ndata: x\n\n"},
		{name: "writes raw JSON data", event: Event{Data: json.RawMessage(`{"hello":"world"}`)}, want: "data: {\"hello\":\"world\"}\n\n"},
		{name: "writes byte slice data", event: Event{Data: []byte("hello\nworld")}, want: "data: hello\ndata: world\n\n"},
		{name: "writes typed nil byte slice", event: Event{Data: []byte(nil)}, want: "data: \n\n"},
		{
			name: "splits mixed line breaks in byte slices", event: Event{Data: []byte("one\r\ntwo\rthree\n\r\n")},
			want: "data: one\ndata: two\ndata: three\ndata: \ndata: \n\n",
		},
		{
			name: "splits raw JSON lines", event: Event{Data: json.RawMessage("{\r\n\"x\":1\r}")},
			want: "data: {\ndata: \"x\":1\ndata: }\n\n",
		},
		{name: "preserves trailing data newline", event: Event{Data: "hello\n"}, want: "data: hello\ndata: \n\n"},
		{name: "preserves intentional blank data line", event: Event{Data: "hello\n\n"}, want: "data: hello\ndata: \ndata: \n\n"},
		{
			name:  "JSON encodes data",
			event: Event{Name: "message", Data: map[string]string{"hello": "world"}},
			want:  "event: message\ndata: {\"hello\":\"world\"}\n\n",
		},
		{
			name: "sub-millisecond retry rounds up", event: Event{Data: "x", Retry: 500 * time.Microsecond},
			want: "retry: 1\ndata: x\n\n",
		},
		{
			name:  "large second data line preserves preceding fields",
			event: Event{ID: "42", Name: "update", Retry: time.Second, Data: "first\r\n" + longLine + "\n"},
			want:  "id: 42\nevent: update\nretry: 1000\ndata: first\ndata: " + longLine + "\ndata: \n\n",
		},
		{
			name:  "large ID and name preserve all fields",
			event: Event{ID: longLine, Name: longLine, Retry: time.Duration(math.MaxInt64), Data: ""},
			want:  "id: " + longLine + "\nevent: " + longLine + "\nretry: 9223372036855\ndata: \n\n",
		},
		{
			name:  "writes oversized byte-backed data",
			event: Event{Data: []byte(longLine + "\nlast")},
			want:  "data: " + longLine + "\ndata: last\n\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, sseTestFrame(t, tc.event))
		})
	}
}

// Test_SSE_EventFrameSizes checks frame output around the writer's buffer capacity.
func Test_SSE_EventFrameSizes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		size         int
		fromCapacity bool
	}{
		{name: "1 KiB", size: 1 << 10},
		{name: "below capacity", size: -1, fromCapacity: true},
		{name: "at capacity", fromCapacity: true},
		{name: "above capacity", size: 1, fromCapacity: true},
		{name: "8 KiB", size: 8 << 10},
		{name: "64 KiB", size: 64 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			w := bufio.NewWriter(&buf)
			size := tc.size
			if tc.fromCapacity {
				size += w.Available() - dataFrameOverhead
			}
			data := strings.Repeat("x", size)
			require.NoError(t, writeEvent(w, Event{Data: data}))
			require.NoError(t, w.Flush())
			require.Equal(t, "data: "+data+"\n\n", buf.String())
		})
	}
}

// Test_SSE_EventAllocations stays sequential because AllocsPerRun cannot run in a parallel test.
func Test_SSE_EventAllocations(t *testing.T) {
	w := bufio.NewWriter(io.Discard)
	stream := newStream(context.Background(), w, "")
	t.Cleanup(stream.closeStream)
	for _, tc := range []struct {
		name  string
		event Event
	}{
		{name: "data", event: Event{Data: "hello"}},
		{name: "multiline", event: Event{ID: "42", Name: "update", Retry: time.Second, Data: "one\ntwo"}},
		{name: "at capacity", event: Event{Data: strings.Repeat("x", w.Size()-dataFrameOverhead)}},
		{name: "large multiline", event: Event{Data: strings.Repeat(strings.Repeat("x", 1023)+"\n", 64)}},
		{name: "large CRLF", event: Event{Data: strings.Repeat(strings.Repeat("x", 1022)+"\r\n", 64)}},
		{name: "byte slice", event: Event{Data: []byte("one\r\ntwo")}},
		{name: "raw JSON", event: Event{Data: json.RawMessage(`{"status":"ready"}`)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			allocs := apptest.FewestAllocs(3, 100, func() { require.NoError(t, stream.Event(tc.event)) })
			require.Zero(t, allocs)
		})
	}
}

// Test_SSE_EventRejectsFieldInjection verifies that an invalid ID or name leaves no frame behind.
func Test_SSE_EventRejectsFieldInjection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		want  error
		name  string
		event Event
	}{
		{name: "invalid id", event: Event{ID: "42\nretry: 1", Data: "ignored"}, want: errInvalidField},
		{name: "invalid name", event: Event{ID: "42", Name: "update\rretry: 1", Data: "ignored"}, want: errInvalidField},
		// A client ignores an id that holds NUL, and decodes one that is not UTF-8 into
		// another, so neither comes back in Last-Event-ID as it was written. The server answers
		// one that holds another ASCII control character with 400, and EventSource then gives up.
		{name: "id with NUL", event: Event{ID: "4\x002", Data: "ignored"}, want: errInvalidID},
		{name: "id not UTF-8", event: Event{ID: "42\xff", Data: "ignored"}, want: errInvalidID},
		{name: "id with control character", event: Event{ID: "4\x012", Data: "ignored"}, want: errInvalidID},
		{name: "id with DEL", event: Event{ID: "4\x7f2", Data: "ignored"}, want: errInvalidID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			w := bufio.NewWriter(&buf)
			require.ErrorIs(t, writeEvent(w, tc.event), tc.want)
			require.NoError(t, w.Flush())
			require.Empty(t, buf.String())
		})
	}
}

func Test_SSE_NewUsesAppJSONEncoder(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{
		JSONEncoder: func(any) ([]byte, error) { return []byte(`{"encoded":"custom"}`), nil },
	})
	app.Get("/events", New(Config{
		DisableHeartbeat: true,
		Handler: func(_ fiber.Ctx, stream *Stream) error {
			return stream.Event(Event{Data: map[string]string{"hello": "world"}})
		},
	}))

	apptest.ExpectBody(t, app, "/events", fiber.StatusOK, sseTestOpening+"data: {\"encoded\":\"custom\"}\n\n")
}

func Test_SSE_EventDoesNotWritePartialFrameWhenDataMarshalFails(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	w := bufio.NewWriter(&buf)

	require.Error(t, writeEvent(w, Event{ID: "42", Name: "broken", Data: func() {}}))
	require.NoError(t, w.Flush())

	require.Empty(t, buf.String())
}

func Test_SSE_CommentSanitizesLines(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		comment string
		want    string
	}{
		{name: "empty", want: ":\n\n"},
		{name: "spaces", comment: "  ", want: ":\n\n"},
		{name: "single line", comment: " first ", want: ": first\n\n"},
		{name: "mixed endings", comment: " a\r\nb \r c\nd", want: ": a\n: b\n: c\n: d\n\n"},
		{name: "empty lines", comment: " \r\n \r ", want: ": \n: \n: \n\n"},
		{name: "keep tabs", comment: " \t \n ", want: ": \t\n: \n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			w := bufio.NewWriterSize(&buf, 8)
			require.NoError(t, writeComment(w, tc.comment))
			require.NoError(t, w.Flush())
			require.Equal(t, tc.want, buf.String())
		})
	}
}

// Test_SSE_FrameWritersReturnWriterError covers the frame writers on a writer that fails.
func Test_SSE_FrameWritersReturnWriterError(t *testing.T) {
	t.Parallel()
	eventWriter := func(event Event) func(*bufio.Writer) error {
		return func(w *bufio.Writer) error { return writeEvent(w, event) }
	}
	for _, tc := range []struct {
		write         func(*bufio.Writer) error
		name          string
		size          int
		alreadyFailed bool
	}{
		{name: "oversized event", size: 1, write: eventWriter(Event{ID: "42", Name: "update", Data: "hello\nworld"})},
		{name: "final blank line", size: 12, write: eventWriter(Event{Data: "hello"})},
		{name: "latched error", size: 16, alreadyFailed: true, write: eventWriter(Event{Retry: time.Second})},
		{name: "heartbeat", size: 1, write: func(w *bufio.Writer) error { return writeComment(w, "") }},
		{name: "comment line", size: 1, write: func(w *bufio.Writer) error { return writeComment(w, "abc") }},
		{name: "comment final blank line", size: 6, write: func(w *bufio.Writer) error { return writeComment(w, "abc") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			writeErr := errors.New("write failed")
			w := bufio.NewWriterSize(errWriter{err: writeErr}, tc.size)
			if tc.alreadyFailed {
				// An oversized write reaches the underlying writer and latches its error.
				_, err := w.Write(make([]byte, tc.size+1))
				require.ErrorIs(t, err, writeErr)
			}
			require.ErrorIs(t, tc.write(w), writeErr)
		})
	}
}

func Test_SSE_NewWritesHeadersAndEvents(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	var capturedLastEventID string
	app.Get("/events", New(Config{
		Retry:            time.Second,
		DisableHeartbeat: true,
		Handler: func(_ fiber.Ctx, stream *Stream) error {
			capturedLastEventID = stream.LastEventID()
			return stream.Event(Event{Name: "ready", Data: "ok"})
		},
	}))

	req := httptest.NewRequest(fiber.MethodGet, "/events", http.NoBody)
	req.Header.Set("Last-Event-ID", "last-1")
	resp := apptest.Do(t, app, req)
	require.Equal(t, "last-1", capturedLastEventID)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, fiber.MIMETextEventStream, resp.Header.Get(fiber.HeaderContentType))
	require.Equal(t, "no-cache", resp.Header.Get(fiber.HeaderCacheControl))
	require.Equal(t, "no", resp.Header.Get("X-Accel-Buffering"))

	require.Equal(t, "retry: 1000\n\nevent: ready\ndata: ok\n\n", apptest.Body(t, resp))
}

// A client that reconnects sends back the last ID it got. Whatever character the ID holds, the
// server has to take it, and LastEventID to return it as the client got it.
func Test_SSE_ReconnectSendsBackTheID(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/events", New(Config{
		DisableHeartbeat: true,
		Handler: func(c fiber.Ctx, stream *Stream) error {
			if last := stream.LastEventID(); last != "" {
				return stream.Event(Event{Data: last})
			}
			return stream.Event(Event{ID: c.Query("id")})
		},
	}))

	reconnects := 0
	for char := range rune(0x100) {
		target := "/events?id=" + url.QueryEscape(fmt.Sprintf("%c4%c2%c", char, char, char))
		_, field, sent := strings.Cut(apptest.Body(t, apptest.Expect(t, app, target, fiber.StatusOK)), "id: ")
		if !sent {
			continue // Event refused the ID, so the client has none to send back
		}
		id, _, _ := strings.Cut(field, "\n")
		req := apptest.Req(fiber.MethodGet, target, apptest.WithHeader(fiber.HeaderLastEventID, id))
		apptest.ExpectBody(t, app, req, fiber.StatusOK, sseTestOpening+"data: "+id+"\n\n")
		reconnects++
	}
	require.Equal(t, 0x100-32, reconnects, "Event refuses every ASCII control character but a tab")
}

// The server says whether the connection persists: nothing for HTTP/1.1, where it is the
// default, keep-alive for an HTTP/1.0 client that asked for it, close otherwise. A stream
// adds no Connection field of its own, which would contradict a close.
func Test_SSE_ConnectionHeaderFollowsTheConnection(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/events", New(Config{
		DisableHeartbeat: true,
		Handler:          func(_ fiber.Ctx, stream *Stream) error { return stream.Comment("open") },
	}))
	ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})

	for _, tc := range []struct {
		name    string
		request string
		want    []string
	}{
		{name: "HTTP/1.1", request: "GET /events HTTP/1.1\r\nHost: x\r\n\r\n"},
		{name: "HTTP/1.1 close", request: "GET /events HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", want: []string{"close"}},
		// fasthttp frames the stream chunked for these two as well, which RFC 9112, Section 6.1
		// rules out for an HTTP/1.0 request: a deviation the middleware cannot undo, named in the docs.
		{name: "HTTP/1.0", request: "GET /events HTTP/1.0\r\n\r\n", want: []string{"close"}},
		{name: "HTTP/1.0 keep-alive", request: "GET /events HTTP/1.0\r\nConnection: keep-alive\r\n\r\n", want: []string{"keep-alive"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conn := apptest.Dial(t, ln)
			_, err := io.WriteString(conn, tc.request)
			require.NoError(t, err)
			// Not http.ReadResponse, which drops a Connection field that holds close.
			response := textproto.NewReader(bufio.NewReader(conn))
			_, err = response.ReadLine()
			require.NoError(t, err)
			header, err := response.ReadMIMEHeader()
			require.NoError(t, err)
			require.Equal(t, tc.want, header.Values(fiber.HeaderConnection))
		})
	}
}

// The client gets the response header, so EventSource fires open, while the handler
// has nothing to send yet, not with the first event or heartbeat.
func Test_SSE_HeaderGoesOutBeforeTheFirstEvent(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	app := fiber.New()
	app.Get("/events", New(Config{
		DisableHeartbeat: true,
		Handler: func(_ fiber.Ctx, stream *Stream) error {
			<-release
			return stream.Event(Event{Data: "first"})
		},
	}))

	conn := sseTestTCPConn(t, app)
	t.Cleanup(func() { close(release) })
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err, "the header waited for the first event")
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, fiber.MIMETextEventStream, resp.Header.Get(fiber.HeaderContentType))
}

func Test_SSE_NewWritesHeartbeat(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/events", New(Config{
		HeartbeatInterval: 5 * time.Millisecond,
		Handler: func(_ fiber.Ctx, stream *Stream) error {
			select {
			case <-time.After(150 * time.Millisecond):
				return nil
			case <-stream.Done():
				return stream.Err()
			}
		},
	}))

	resp := apptest.Do(t, app, "/events")
	body := apptest.Body(t, resp)
	require.Contains(t, body, ":\n\n")
}

func Test_SSE_OnCloseReceivesNilAfterNormalClose(t *testing.T) {
	t.Parallel()
	require.NoError(t, sseTestOnClose(t, func(_ fiber.Ctx, stream *Stream) error { return stream.Event(Event{Data: "ok"}) }))
}

func Test_SSE_StreamComment(t *testing.T) {
	t.Parallel()
	stream, buf := sseTestStream(t)

	require.NoError(t, stream.Comment("hello"))
	require.Equal(t, ": hello\n\n", buf.String())
}

// An empty id field clears the last event ID of the client, so it reconnects without
// Last-Event-ID, though the frame dispatches no event.
func Test_SSE_StreamResetLastEventID(t *testing.T) {
	t.Parallel()
	stream, buf := sseTestStream(t)
	require.NoError(t, stream.ResetLastEventID())
	require.Equal(t, "id: \n\n", buf.String())
}

func Test_SSE_StreamRetryIgnoresNonPositiveDuration(t *testing.T) {
	t.Parallel()
	stream, buf := sseTestStream(t)

	require.NoError(t, stream.Retry(0))
	require.NoError(t, stream.Retry(-time.Second))
	require.Empty(t, buf.String())
}

// Test_SSE_StreamRetryWithSmallBuffer checks retry frames that fit or span writes after formatting.
func Test_SSE_StreamRetryWithSmallBuffer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		want  string
		retry time.Duration
		size  int
	}{
		{name: "fits after formatting", size: 16, retry: 1500 * time.Microsecond, want: "retry: 2\n\n"},
		{name: "spans writes", size: 1, retry: 1500 * time.Microsecond, want: "retry: 2\n\n"},
		{name: "long delay spans writes", size: 16, retry: math.MaxInt64, want: "retry: 9223372036855\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			stream := newStream(context.Background(), bufio.NewWriterSize(&buf, tc.size), "")
			t.Cleanup(stream.closeStream)
			require.NoError(t, stream.Retry(tc.retry))
			require.Equal(t, tc.want, buf.String())
		})
	}
}

func Test_SSE_StreamReturnsWriterError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		write func(*Stream) error
		name  string
	}{
		{name: "comment", write: func(s *Stream) error { return s.Comment("hello") }},
		{name: "retry", write: func(s *Stream) error { return s.Retry(time.Second) }},
		{name: "reset last event ID", write: func(s *Stream) error { return s.ResetLastEventID() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			writeErr := errors.New("write failed")
			stream := newStream(context.Background(), bufio.NewWriterSize(errWriter{err: writeErr}, 1), "")

			require.ErrorIs(t, tc.write(stream), writeErr)
			require.ErrorIs(t, stream.Err(), writeErr)
		})
	}
}

func Test_SSE_StreamConcurrentWrites(t *testing.T) {
	t.Parallel()
	stream, buf := sseTestStream(t)

	const writers = 16
	errs := make(chan error, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() { errs <- stream.Event(Event{Name: "message", Data: i}) })
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}

	require.Equal(t, writers, strings.Count(buf.String(), "event: message\n"))
	require.Equal(t, writers, strings.Count(buf.String(), "data: "))
}

func Test_SSE_StreamContextCanceledOnClose(t *testing.T) {
	t.Parallel()
	stream, _ := sseTestStream(t)
	stream.closeStream()

	apptest.Recv(t, stream.Context().Done(), time.Second, "stream context was not canceled")
}

func Test_SSE_NewStreamUsesBackgroundContextWhenNil(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	stream := newStream(nil, bufio.NewWriter(&buf), "") //nolint:staticcheck // Covers the nil fallback branch in newStream.
	defer stream.closeStream()

	require.NotNil(t, stream.Context())
	require.NoError(t, stream.Context().Err())
}

func Test_SSE_StreamErrAfterNormalClose(t *testing.T) {
	t.Parallel()
	stream, _ := sseTestStream(t)
	stream.closeStream()

	require.NoError(t, stream.Err())
	require.ErrorIs(t, stream.Event(Event{Data: "late"}), errStreamClosed)
}

func Test_SSE_StreamReturnsLatchedError(t *testing.T) {
	t.Parallel()
	writeErr := errors.New("write failed")
	stream := newStream(context.Background(), bufio.NewWriter(errWriter{err: writeErr}), "")

	require.ErrorIs(t, stream.Event(Event{Data: "hello"}), writeErr)
	require.ErrorIs(t, stream.Event(Event{Data: "again"}), writeErr)
}

func Test_SSE_StreamWriteError(t *testing.T) {
	t.Parallel()
	writeErr := errors.New("write failed")
	stream := newStream(context.Background(), bufio.NewWriter(errWriter{err: writeErr}), "")

	require.ErrorIs(t, stream.Event(Event{Data: "hello"}), writeErr)
	require.ErrorIs(t, stream.Err(), writeErr)
	apptest.Recv(t, stream.Done(), time.Second, "stream was not closed after write error")
}

// Test_SSE_OversizeFrameWriteFailure checks that a partial write closes the stream and latches the error.
func Test_SSE_OversizeFrameWriteFailure(t *testing.T) {
	t.Parallel()
	writeErr := errors.New("write failed")
	var output bytes.Buffer
	w := bufio.NewWriterSize(sseWriteFunc(func(p []byte) (int, error) {
		if output.Len() > 0 {
			return 0, writeErr
		}
		return output.Write(p)
	}), 16)
	stream := newStream(context.Background(), w, "")
	t.Cleanup(stream.closeStream)
	require.ErrorIs(t, stream.Event(Event{ID: "42", Data: strings.Repeat("x", 100)}), writeErr)
	require.Equal(t, "id: 42\ndata: xxx", output.String())
	apptest.Recv(t, stream.Done(), time.Second, "stream was not closed after write error")
	require.ErrorIs(t, stream.Event(Event{Data: "again"}), writeErr)
	require.Equal(t, "id: 42\ndata: xxx", output.String())
}

func Test_SSE_InterruptedClientClosesStream(t *testing.T) {
	t.Parallel()
	const (
		testTimeout                  = time.Second
		disconnectObservationTimeout = 2 * time.Second
	)

	app := fiber.New()
	handlerDone := make(chan error, 1)
	onCloseDone := make(chan error, 1)

	app.Get("/events", New(Config{
		HeartbeatInterval: 100 * time.Millisecond,
		Handler: func(_ fiber.Ctx, stream *Stream) error {
			if err := stream.Event(Event{Data: "ready"}); err != nil {
				handlerDone <- err
				return err
			}

			<-stream.Done()
			err := stream.Err()
			handlerDone <- err
			return err
		},
		OnClose: func(_ fiber.Ctx, err error) { onCloseDone <- err },
	}))

	resp := apptest.Do(t, app, "/events", fiber.TestConfig{FailOnTimeout: false, Timeout: testTimeout})
	require.Equal(t, fiber.StatusOK, resp.StatusCode)

	// conventions:ignore body-read: a stream cut by the timeout ends with io.ErrUnexpectedEOF, which is expected
	body, err := io.ReadAll(resp.Body)
	require.True(t, err == nil || errors.Is(err, io.ErrUnexpectedEOF))
	require.Contains(t, string(body), "data: ready\n\n")

	const wait = disconnectObservationTimeout
	require.Error(t, apptest.Recv(t, handlerDone, wait, "handler did not observe the interrupted client"))
	require.Error(t, apptest.Recv(t, onCloseDone, wait, "OnClose was not called after the interrupted client"))
}

// A client that keeps its connection open without reading blocks the write to it
// instead of failing it, until WriteTimeout closes the connection.
func Test_SSE_WriteTimeoutCutsAClientThatStopsReading(t *testing.T) {
	t.Parallel()
	for name, handler := range map[string]Handler{
		// The handler is in a write that waits for the server when the connection is cut.
		"writing": func(_ fiber.Ctx, stream *Stream) error {
			for {
				if err := stream.Event(Event{Data: strings.Repeat("x", 1024)}); err != nil {
					return err
				}
			}
		},
		// The server took the whole event from the handler, which waits for the next one.
		"waiting": func(_ fiber.Ctx, stream *Stream) error {
			if err := stream.Event(Event{Data: strings.Repeat("x", 64<<10)}); err != nil {
				return err
			}
			<-stream.Done()
			return stream.Err()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			handlerErr, closeErr := make(chan error, 1), make(chan error, 1)
			app := fiber.New()
			app.Get("/events", New(Config{
				DisableHeartbeat: true,
				WriteTimeout:     50 * time.Millisecond,
				Handler: func(c fiber.Ctx, stream *Stream) error {
					err := handler(c, stream)
					handlerErr <- err
					return err
				},
				OnClose: func(_ fiber.Ctx, err error) { closeErr <- err },
			}))

			conn := sseTestConn(t, app)
			require.ErrorIs(t, apptest.Recv(t, handlerErr, time.Second, "the handler did not end"), ErrWriteTimeout)
			require.ErrorIs(t, apptest.Recv(t, closeErr, time.Second, "OnClose was not called"), ErrWriteTimeout)
			// The server closed the connection: what it wrote before the cut ends in EOF.
			_, err := io.Copy(io.Discard, conn)
			require.NoError(t, err)
		})
	}
}

// The connection of a client that did not take a write is closed at once, not when a
// handler that does not watch the stream gets around to returning.
func Test_SSE_WriteTimeoutClosesTheConnectionOfABusyHandler(t *testing.T) {
	t.Parallel()
	cut, release := make(chan struct{}), make(chan struct{})
	app := fiber.New()
	app.Get("/events", New(Config{
		DisableHeartbeat: true,
		WriteTimeout:     50 * time.Millisecond,
		Handler: func(_ fiber.Ctx, stream *Stream) error {
			go func() {
				<-stream.Done()
				close(cut)
			}()
			if err := stream.Event(Event{Data: strings.Repeat("x", 64<<10)}); err != nil {
				return err
			}
			<-release // a call that does not watch the stream
			return nil
		},
	}))

	conn := sseTestConn(t, app)
	t.Cleanup(func() { close(release) })
	apptest.Recv(t, cut, time.Second, "the write to the client that does not read did not time out")
	// Only now does the client read: what the server wrote before the cut, then EOF.
	_, err := io.Copy(io.Discard, conn)
	require.NoError(t, err, "the connection stayed open while the handler ran")
}

// stallingListener serves stallingConns.
type stallingListener struct {
	net.Listener
	conns chan *stallingConn
}

func (l stallingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err //nolint:wrapcheck // the listener's own error
	}
	stalling := &stallingConn{Conn: conn, closed: make(chan struct{})}
	l.conns <- stalling
	return stalling, nil
}

// stallingConn holds every write made once stalled until its deadline, or without one until
// it is closed, as a client that stopped reading does, and reports its Close.
type stallingConn struct {
	net.Conn
	closed chan struct{}
	// deadline is the write deadline in Unix nanoseconds, 0 without one.
	deadline  atomic.Int64
	closeOnce sync.Once
	stalled   atomic.Bool
}

func (c *stallingConn) SetWriteDeadline(deadline time.Time) error {
	var dueNs int64
	if !deadline.IsZero() {
		dueNs = deadline.UnixNano()
	}
	c.deadline.Store(dueNs)
	return c.Conn.SetWriteDeadline(deadline) //nolint:wrapcheck // the connection's own error
}

func (c *stallingConn) Write(p []byte) (int, error) {
	if !c.stalled.Load() {
		return c.Conn.Write(p) //nolint:wrapcheck // the connection's own error
	}
	if dueNs := c.deadline.Load(); dueNs != 0 {
		time.Sleep(time.Until(time.Unix(0, dueNs)))
		return 0, os.ErrDeadlineExceeded
	}
	<-c.closed
	return 0, net.ErrClosed
}

func (c *stallingConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close() //nolint:wrapcheck // the connection's own error
}

// blockingJSON holds the stream lock while it is encoded, as a MarshalJSON that waits
// for other work does.
type blockingJSON struct{ encoding, release chan struct{} }

func (b blockingJSON) MarshalJSON() ([]byte, error) {
	close(b.encoding)
	<-b.release
	return []byte(`"late"`), nil
}

// The connection of a client that did not take a write is closed also while the handler
// encodes its next event, which holds the stream lock.
func Test_SSE_WriteTimeoutClosesTheConnectionWhileAnEventIsEncoded(t *testing.T) {
	t.Parallel()
	data := blockingJSON{encoding: make(chan struct{}), release: make(chan struct{})}
	conns := make(chan *stallingConn, 1)
	app := fiber.New()
	app.Get("/events", New(Config{
		DisableHeartbeat: true,
		WriteTimeout:     100 * time.Millisecond,
		Handler: func(c fiber.Ctx, stream *Stream) error {
			conn, ok := c.RequestCtx().Conn().(*stallingConn)
			if !ok {
				return errors.New("not a stallingConn")
			}
			conn.stalled.Store(true)
			if err := stream.Event(Event{Data: "first"}); err != nil {
				return err
			}
			return stream.Event(Event{Data: data})
		},
	}))

	ln, err := net.Listen(fiber.NetworkTCP4, "127.0.0.1:0")
	require.NoError(t, err)
	served := make(chan error, 1)
	go func() {
		served <- app.Listener(stallingListener{Listener: ln, conns: conns}, fiber.ListenConfig{DisableStartupMessage: true})
	}()
	client, err := net.Dial(fiber.NetworkTCP4, ln.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() {
		close(data.release)
		require.NoError(t, client.Close())
		require.NoError(t, app.Shutdown())
		<-served
	})
	_, err = io.WriteString(client, "GET /events HTTP/1.1\r\nHost: x\r\n\r\n")
	require.NoError(t, err)

	conn := apptest.Recv(t, conns, time.Second, "the server did not accept the connection")
	apptest.Recv(t, data.encoding, time.Second, "the second event was not encoded")
	apptest.Recv(t, conn.closed, time.Second, "the connection stayed open while an event was encoded")
}

// A client that stopped reading before the stream opened is cut as well: the response
// header leaves with the first write of the stream, so WriteTimeout bounds it too.
func Test_SSE_WriteTimeoutCoversTheResponseHeader(t *testing.T) {
	t.Parallel()
	closeErr := make(chan error, 1)
	conns := make(chan *stallingConn, 1)
	app := fiber.New()
	app.Get("/events", func(c fiber.Ctx) error {
		conn, ok := c.RequestCtx().Conn().(*stallingConn)
		if !ok {
			return errors.New("not a stallingConn")
		}
		conn.stalled.Store(true)
		return c.Next()
	}, New(Config{
		DisableHeartbeat: true,
		WriteTimeout:     50 * time.Millisecond,
		Handler: func(_ fiber.Ctx, stream *Stream) error {
			<-stream.Done()
			return stream.Err()
		},
		OnClose: func(_ fiber.Ctx, err error) { closeErr <- err },
	}))

	ln, err := net.Listen(fiber.NetworkTCP4, "127.0.0.1:0")
	require.NoError(t, err)
	served := make(chan error, 1)
	go func() {
		served <- app.Listener(stallingListener{Listener: ln, conns: conns}, fiber.ListenConfig{DisableStartupMessage: true})
	}()
	client, err := net.Dial(fiber.NetworkTCP4, ln.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, client.Close())
		require.NoError(t, app.Shutdown())
		<-served
	})
	_, err = io.WriteString(client, "GET /events HTTP/1.1\r\nHost: x\r\n\r\n")
	require.NoError(t, err)

	conn := apptest.Recv(t, conns, time.Second, "the server did not accept the connection")
	// Frees a write that no deadline bounds, so that the shutdown of the cleanup can finish.
	t.Cleanup(func() { _ = conn.Close() }) //nolint:errcheck // closed by the server already when the write was bounded
	require.ErrorIs(t, apptest.Recv(t, closeErr, time.Second, "the write of the response header was not bounded"), ErrWriteTimeout)
}

// The handler learns of the cut at once also over TLS, whose Close can wait up to
// 5 seconds to send close_notify to a client that does not read.
func Test_SSE_WriteTimeoutCutsATLSClientAtOnce(t *testing.T) {
	t.Parallel()
	cert, err := tls.LoadX509KeyPair("../../.github/testdata/ssl.pem", "../../.github/testdata/ssl.key")
	require.NoError(t, err)
	handlerErr := make(chan error, 1)
	app := fiber.New()
	app.Get("/events", New(Config{
		DisableHeartbeat: true,
		WriteTimeout:     50 * time.Millisecond,
		Handler: func(_ fiber.Ctx, stream *Stream) error {
			for {
				if writeErr := stream.Event(Event{Data: strings.Repeat("x", 1024)}); writeErr != nil {
					handlerErr <- writeErr
					return writeErr
				}
			}
		},
	}))

	ln, err := net.Listen(fiber.NetworkTCP4, "127.0.0.1:0")
	require.NoError(t, err)
	served := make(chan error, 1)
	go func() {
		tlsLn := tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
		served <- app.Listener(tlsLn, fiber.ListenConfig{DisableStartupMessage: true})
	}()
	conn, err := tls.Dial(fiber.NetworkTCP4, ln.Addr().String(), &tls.Config{InsecureSkipVerify: true})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, conn.Close())
		require.NoError(t, app.Shutdown())
		<-served
	})
	_, err = io.WriteString(conn, "GET /events HTTP/1.1\r\nHost: x\r\n\r\n")
	require.NoError(t, err)
	require.ErrorIs(t, apptest.Recv(t, handlerErr, 2*time.Second, "the handler waited for the close of the connection"), ErrWriteTimeout)
}

// Test_SSE_End pins that End returns in the handler, which writes the body of the response that is sent.
func Test_SSE_End(t *testing.T) {
	t.Parallel()
	app, ended := fiber.New(), make(chan error, 1)
	app.Get("/", New(Config{
		DisableHeartbeat: true,
		Handler: func(c fiber.Ctx, stream *Stream) error {
			ended <- c.End()
			return stream.Event(Event{Data: "one"})
		},
	}))
	apptest.ExpectBody(t, app, "/", fiber.StatusOK, sseTestOpening+"data: one\n\n")
	require.ErrorIs(t, apptest.Recv(t, ended, 5*time.Second, "End waits for the stream"), net.ErrClosed)
}

// Test_SSE_HTTP2 pins that over HTTP/2, too, WriteTimeout bounds a write and not the wait for the next event, and that a
// shutdown of the server alone ends a stream.
func Test_SSE_HTTP2(t *testing.T) {
	t.Parallel()
	const writeTimeout = 100 * time.Millisecond
	app, closeErr := fiber.New(), make(chan error, 1)
	app.Get("/events", New(Config{
		DisableHeartbeat: true,
		WriteTimeout:     writeTimeout,
		Handler: func(c fiber.Ctx, stream *Stream) error {
			time.Sleep(3 * writeTimeout)
			if err := c.End(); err == nil {
				return errors.New("End sent another response, or waited for this one")
			}
			if err := stream.Event(Event{Data: "one"}); err != nil {
				return err
			}
			<-stream.Done()
			return nil
		},
		OnClose: func(_ fiber.Ctx, err error) { closeErr <- err },
	}))
	target, client := apptest.ServeHTTP2(t, app, fiber.ListenConfig{HTTP2: true, DisableStartupMessage: true})

	resp, err := client.Get(target + "/events") //nolint:noctx // the client has a timeout
	require.NoError(t, err)
	require.Equal(t, 2, resp.ProtoMajor)
	const want = sseTestOpening + "data: one\n\n"
	got := make([]byte, len(want))
	_, err = io.ReadFull(resp.Body, got)
	require.NoError(t, err, "the stream ended while it waited for the event")
	require.Equal(t, want, string(got))

	require.NoError(t, app.Server().Shutdown())
	require.ErrorIs(t, apptest.Recv(t, closeErr, 5*time.Second, "the stream went on"), ErrShutdown)
	require.NoError(t, resp.Body.Close())
}

// Test_SSE_HTTP2_ClientLeft pins that a stream ends as its client gives it up over HTTP/2, and not with the next write only:
// until then it counts for the requests the client can run at once.
func Test_SSE_HTTP2_ClientLeft(t *testing.T) {
	t.Parallel()
	app, closeErr := fiber.New(), make(chan error, 1)
	app.Get("/events", New(Config{
		DisableHeartbeat:   true,
		KeepOpenOnShutdown: true,
		Handler: func(_ fiber.Ctx, stream *Stream) error {
			<-stream.Done()
			return nil
		},
		OnClose: func(_ fiber.Ctx, err error) { closeErr <- err },
	}))
	target, client := apptest.ServeHTTP2(t, app, fiber.ListenConfig{HTTP2: true, DisableStartupMessage: true})
	resp, err := client.Get(target + "/events") //nolint:noctx // the client has a timeout
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.ErrorIs(t, apptest.Recv(t, closeErr, 5*time.Second, "the stream went on"), errStreamClosed)
}

// Test_SSE_FiberApp pins that a stream behind a net/http server ends as its client leaves, once the client did not take a write
// within WriteTimeout, and with a shutdown of the server that calls the one of the app.
func Test_SSE_FiberApp(t *testing.T) {
	t.Parallel()
	wait := func(_ fiber.Ctx, stream *Stream) error {
		<-stream.Done()
		return nil
	}
	for want, handler := range map[error]Handler{
		errStreamClosed: wait,
		ErrShutdown:     wait,
		ErrWriteTimeout: func(_ fiber.Ctx, stream *Stream) error {
			for stream.Event(Event{Data: strings.Repeat("x", 64<<10)}) == nil {
				continue
			}
			return nil
		},
	} {
		for _, http2 := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v, HTTP/2: %t", want, http2), func(t *testing.T) {
				t.Parallel()
				app, closeErr := fiber.New(), make(chan error, 1)
				app.Get("/", New(Config{
					DisableHeartbeat: true,
					WriteTimeout:     100 * time.Millisecond,
					Handler:          handler,
					OnClose:          func(_ fiber.Ctx, err error) { closeErr <- err },
				}))
				srv := httptest.NewUnstartedServer(adaptor.FiberApp(app))
				if srv.EnableHTTP2 = http2; http2 {
					srv.StartTLS()
				} else {
					srv.Start() // over TLS, net/http waits five seconds as it closes the connection of such a client
				}
				t.Cleanup(srv.Close)
				resp, err := srv.Client().Get(srv.URL) //nolint:noctx // the server is local
				require.NoError(t, err)
				leave := sync.OnceFunc(func() { assert.NoError(t, resp.Body.Close()) })
				t.Cleanup(leave)
				if errors.Is(want, errStreamClosed) {
					leave()
				}
				if errors.Is(want, ErrShutdown) {
					srv.Config.RegisterOnShutdown(func() { assert.NoError(t, app.Shutdown()) })
					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					require.NoError(t, srv.Config.Shutdown(ctx), "the server waited for the stream")
				}
				require.ErrorIs(t, apptest.Recv(t, closeErr, 5*time.Second, "the stream went on"), want)
			})
		}
	}
}

// A shutdown behind a net/http server is over at once, here before the stream has started.
func Test_SSE_FiberApp_ShutdownBeforeTheStreamStarts(t *testing.T) {
	t.Parallel()
	app, closeErr := fiber.New(), make(chan error, 1)
	app.Get("/", func(c fiber.Ctx) error {
		return errors.Join(c.Next(), app.Shutdown())
	}, New(Config{
		DisableHeartbeat: true,
		Handler: func(_ fiber.Ctx, stream *Stream) error {
			<-stream.Done()
			return nil
		},
		OnClose: func(_ fiber.Ctx, err error) { closeErr <- err },
	}))
	srv := httptest.NewServer(adaptor.FiberApp(app))
	t.Cleanup(srv.Close)
	resp, err := srv.Client().Get(srv.URL) //nolint:noctx // the server is local
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, resp.Body.Close()) })
	require.ErrorIs(t, apptest.Recv(t, closeErr, 5*time.Second, "the stream went on"), ErrShutdown)
}

// Test_SSE_HTTP2_ClientLeft_WriteTimeout pins that a stream says so when its client did not take a write, also if it learns
// first that the server has given up the request for that.
func Test_SSE_HTTP2_ClientLeft_WriteTimeout(t *testing.T) {
	t.Parallel()
	stream, _ := sseTestStream(t)
	body, left := &streamBody{stream: stream, base: time.Now().Add(-time.Second)}, make(chan struct{})
	body.writeDue.Store(1)
	close(left)
	body.endWithRequest(left)
	require.ErrorIs(t, stream.Err(), ErrWriteTimeout)
}

// WriteTimeout bounds a write, not the wait for the next event or the end: a client
// that reads gets the whole stream, and its connection serves the next request.
func Test_SSE_WriteTimeoutLeavesAReadingClient(t *testing.T) {
	t.Parallel()
	// Each write gets the deadline, so it must allow for a scheduler that is slow under load.
	const writeTimeout = 100 * time.Millisecond
	closeErr := make(chan error, 1)
	app := fiber.New()
	app.Get("/events", New(Config{
		DisableHeartbeat: true,
		WriteTimeout:     writeTimeout,
		Handler: func(_ fiber.Ctx, stream *Stream) error {
			for _, data := range []string{"one", "two"} {
				time.Sleep(2 * writeTimeout)
				if err := stream.Event(Event{Data: data}); err != nil {
					return err
				}
			}
			time.Sleep(2 * writeTimeout)
			return nil
		},
		OnClose: func(_ fiber.Ctx, err error) { closeErr <- err },
	}))
	app.Get("/ping", func(c fiber.Ctx) error { return c.SendString("pong") })

	conn := sseTestTCPConn(t, app)
	responses := bufio.NewReader(conn)
	resp, err := http.ReadResponse(responses, nil)
	require.NoError(t, err)
	require.Equal(t, sseTestOpening+"data: one\n\ndata: two\n\n", apptest.Body(t, resp))
	require.NoError(t, apptest.Recv(t, closeErr, time.Second, "OnClose was not called"))

	time.Sleep(2 * writeTimeout) // past the deadline of the last write of the stream
	_, err = io.WriteString(conn, "GET /ping HTTP/1.1\r\nHost: x\r\n\r\n")
	require.NoError(t, err)
	resp, err = http.ReadResponse(responses, nil)
	require.NoError(t, err, "the connection was closed")
	require.Equal(t, "pong", apptest.Body(t, resp))
}

// While the stream is sent, WriteTimeout takes the place of the server's WriteTimeout,
// which would end a stream once it had run that long.
func Test_SSE_WriteTimeoutReplacesTheServerWriteTimeout(t *testing.T) {
	t.Parallel()
	const serverTimeout = 50 * time.Millisecond
	app := fiber.New(fiber.Config{WriteTimeout: serverTimeout})
	app.Get("/events", New(Config{
		DisableHeartbeat: true,
		WriteTimeout:     time.Minute,
		Handler: func(_ fiber.Ctx, stream *Stream) error {
			for _, data := range []string{"one", "two", "three"} {
				time.Sleep(2 * serverTimeout)
				if err := stream.Event(Event{Data: data}); err != nil {
					return err
				}
			}
			return nil
		},
	}))

	resp, err := http.ReadResponse(bufio.NewReader(sseTestTCPConn(t, app)), nil)
	require.NoError(t, err)
	require.Equal(t, sseTestOpening+"data: one\n\ndata: two\n\ndata: three\n\n", apptest.Body(t, resp))
}

// A request without a connection, as a test builds one, takes no write deadline:
// nothing bounds its writes, so a body closed later is no write timeout.
func Test_SSE_WriteTimeoutWithoutAConnection(t *testing.T) {
	t.Parallel()
	for name, newRequest := range map[string]func() *fasthttp.RequestCtx{
		"no connection": func() *fasthttp.RequestCtx {
			fctx := &fasthttp.RequestCtx{}
			fctx.Request.SetRequestURI("/events")
			return fctx
		},
		// Init leaves a connection whose SetWriteDeadline panics.
		"built with Init": func() *fasthttp.RequestCtx {
			var req fasthttp.Request
			req.SetRequestURI("/events")
			fctx := &fasthttp.RequestCtx{}
			fctx.Init(&req, nil, nil)
			return fctx
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			closeErr := make(chan error, 1)
			app := fiber.New()
			app.Get("/events", New(Config{
				DisableHeartbeat: true,
				WriteTimeout:     time.Millisecond,
				Handler: func(_ fiber.Ctx, stream *Stream) error {
					if err := stream.Comment("open"); err != nil {
						return err
					}
					<-stream.Done()
					return stream.Err()
				},
				OnClose: func(_ fiber.Ctx, err error) { closeErr <- err },
			}))

			fctx := newRequest()
			app.Handler()(fctx)
			n, err := fctx.Response.BodyStream().Read(make([]byte, 64))
			require.NoError(t, err)
			require.Positive(t, n)
			time.Sleep(10 * time.Millisecond) // past the deadline the write would have had
			require.NoError(t, fctx.Response.CloseBodyStream())
			require.ErrorIs(t, apptest.Recv(t, closeErr, time.Second, "OnClose was not called"), errStreamClosed)
		})
	}
}

// deadlineRefusingListener serves connections that refuse a write deadline, as some net.Conn
// wrappers do, with small write buffers, so that a client that does not read blocks a write soon.
type deadlineRefusingListener struct{ net.Listener }

func (l deadlineRefusingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err //nolint:wrapcheck // the listener's own error
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		if err := tcp.SetWriteBuffer(4 << 10); err != nil {
			return nil, err //nolint:wrapcheck // the connection's own error
		}
	}
	return deadlineRefusingConn{conn}, nil
}

type deadlineRefusingConn struct{ net.Conn }

func (deadlineRefusingConn) SetWriteDeadline(time.Time) error {
	return errors.New("write deadlines are not supported")
}

// A connection that refuses the write deadline is served without one: a write to a client
// that stopped reading stays blocked, and its failure once the client is gone is no write timeout.
func Test_SSE_WriteTimeoutOnAConnectionThatRefusesIt(t *testing.T) {
	t.Parallel()
	closeErr := make(chan error, 1)
	app := fiber.New()
	app.Get("/events", New(Config{
		DisableHeartbeat: true,
		WriteTimeout:     time.Millisecond,
		Handler: func(_ fiber.Ctx, stream *Stream) error {
			for {
				if err := stream.Event(Event{Data: strings.Repeat("x", 64<<10)}); err != nil {
					return err
				}
			}
		},
		OnClose: func(_ fiber.Ctx, err error) { closeErr <- err },
	}))

	ln, err := net.Listen(fiber.NetworkTCP4, "127.0.0.1:0")
	require.NoError(t, err)
	served := make(chan error, 1)
	go func() {
		served <- app.Listener(deadlineRefusingListener{ln}, fiber.ListenConfig{DisableStartupMessage: true})
	}()
	t.Cleanup(func() {
		require.NoError(t, app.Shutdown())
		<-served
	})
	conn, err := net.Dial(fiber.NetworkTCP4, ln.Addr().String())
	require.NoError(t, err)
	tcp, ok := conn.(*net.TCPConn)
	require.True(t, ok)
	require.NoError(t, tcp.SetReadBuffer(4<<10))
	_, err = io.WriteString(conn, "GET /events HTTP/1.1\r\nHost: x\r\n\r\n")
	require.NoError(t, err)

	require.Never(t, func() bool { return len(closeErr) > 0 }, 100*time.Millisecond, 10*time.Millisecond,
		"the stream ended while its client was still connected")
	require.NoError(t, conn.Close())
	err = apptest.Recv(t, closeErr, time.Second, "OnClose was not called")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrWriteTimeout)
}

// A client that leaves fails the next write at once: that is no write timeout, also
// with a WriteTimeout so long that the deadline it gives overflows.
func Test_SSE_ClientThatLeavesIsNoWriteTimeout(t *testing.T) {
	t.Parallel()
	for name, writeTimeout := range map[string]time.Duration{"hour": time.Hour, "max": math.MaxInt64} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			closeErr := make(chan error, 1)
			app := fiber.New()
			app.Get("/events", New(Config{
				DisableHeartbeat: true,
				WriteTimeout:     writeTimeout,
				Handler: func(_ fiber.Ctx, stream *Stream) error {
					for {
						if err := stream.Event(Event{Data: "tick"}); err != nil {
							return err
						}
						time.Sleep(time.Millisecond)
					}
				},
				OnClose: func(_ fiber.Ctx, err error) { closeErr <- err },
			}))

			conn := sseTestConn(t, app)
			_, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err)
			require.NoError(t, conn.Close())

			err = apptest.Recv(t, closeErr, time.Second, "OnClose was not called")
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrWriteTimeout)
		})
	}
}

// Shutdown waits for every connection, so an open stream must end for it to finish: a handler
// that waits for its next event learns of the shutdown from Done. The stream of a mounted app
// ends with the shutdown of the app that serves it.
func Test_SSE_ShutdownEndsTheStream(t *testing.T) {
	t.Parallel()
	for name, mounted := range map[string]bool{"app": false, "mounted app": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			opened, handlerErr, closeErr := make(chan struct{}), make(chan error, 1), make(chan error, 1)
			events := New(Config{
				// Ends the stream once the client is gone, also when the shutdown does not.
				HeartbeatInterval: 50 * time.Millisecond,
				Handler: func(_ fiber.Ctx, stream *Stream) error {
					close(opened)
					<-stream.Done()
					handlerErr <- stream.Event(Event{Data: "late"})
					return nil // OnClose gets the error of the stream
				},
				OnClose: func(_ fiber.Ctx, err error) { closeErr <- err },
			})
			app := fiber.New()
			if mounted {
				sub := fiber.New()
				sub.Get("/events", events)
				app.Use("/", sub)
			} else {
				app.Get("/events", events)
			}

			_, err := http.ReadResponse(bufio.NewReader(sseTestTCPConn(t, app)), nil)
			require.NoError(t, err)
			apptest.Recv(t, opened, time.Second, "the stream did not start")
			// fasthttp looks for open connections every 100ms: leave a slow runner some of those.
			require.NoError(t, app.ShutdownWithTimeout(5*time.Second), "the shutdown waited for the stream")
			require.ErrorIs(t, apptest.Recv(t, handlerErr, time.Second, "the handler did not end"), ErrShutdown)
			require.ErrorIs(t, apptest.Recv(t, closeErr, time.Second, "OnClose was not called"), ErrShutdown)
		})
	}
}

func Test_SSE_KeepOpenOnShutdown(t *testing.T) {
	t.Parallel()
	opened, handlerErr := make(chan struct{}), make(chan error, 1)
	app := fiber.New()
	app.Get("/events", New(Config{
		DisableHeartbeat:   true,
		KeepOpenOnShutdown: true,
		Handler: func(c fiber.Ctx, stream *Stream) error {
			close(opened)
			<-c.RequestCtx().Done() // the server's shutdown has begun
			err := stream.Event(Event{Data: "last"})
			handlerErr <- err
			return err
		},
	}))

	resp, err := http.ReadResponse(bufio.NewReader(sseTestTCPConn(t, app)), nil)
	require.NoError(t, err)
	apptest.Recv(t, opened, time.Second, "the stream did not start")
	require.NoError(t, app.ShutdownWithTimeout(5*time.Second), "the shutdown did not wait for the handler")
	require.NoError(t, apptest.Recv(t, handlerErr, time.Second, "the handler did not end"))
	require.Contains(t, apptest.Body(t, resp), "data: last\n\n")
}

// sseTestGet sends GET /events on a new connection to ln and returns the response once its
// header has arrived, which a stream sends with its first bytes.
func sseTestGet(t *testing.T, ln *fasthttputil.InmemoryListener) *http.Response {
	t.Helper()

	conn := apptest.Dial(t, ln)
	_, err := io.WriteString(conn, "GET /events HTTP/1.1\r\nHost: x\r\n\r\n")
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	return resp
}

// A shutdown that gives up waiting, as one does for a handler that ignores it, leaves the
// server's own signal, RequestCtx.Done, closed for good. A stream opened once the app serves
// again stays open all the same, and ends with the next shutdown.
func Test_SSE_ShutdownSignalOutlastsAShutdownThatGaveUp(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	write, state, closeErr := make(chan struct{}, 1), make(chan error, 2), make(chan error, 2)
	app := fiber.New()
	app.Get("/stuck", func(fiber.Ctx) error {
		close(entered)
		<-release
		return nil
	})
	app.Get("/events", New(Config{
		DisableHeartbeat: true,
		// Reports a write the test asks for, or else the end of the stream.
		Handler: func(_ fiber.Ctx, stream *Stream) error {
			select {
			case <-write:
				state <- stream.Event(Event{Data: "still open"})
			case <-stream.Done():
				state <- stream.Err()
			}
			<-stream.Done()
			return stream.Err()
		},
		OnClose: func(_ fiber.Ctx, err error) { closeErr <- err },
	}))

	// A first stream, then a shutdown that gives up on /stuck.
	ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})
	// Also when the test fails: the shutdown that ends a run waits for /stuck.
	free := sync.OnceFunc(func() { close(release) })
	t.Cleanup(free)
	sseTestGet(t, ln)
	_, err := io.WriteString(apptest.Dial(t, ln), "GET /stuck HTTP/1.1\r\nHost: x\r\n\r\n")
	require.NoError(t, err)
	apptest.Recv(t, entered, time.Second, "the handler that ignores the shutdown did not start")
	require.ErrorIs(t, app.ShutdownWithTimeout(100*time.Millisecond), context.DeadlineExceeded)
	require.ErrorIs(t, apptest.Recv(t, state, time.Second, "the first stream did not end"), ErrShutdown)
	require.ErrorIs(t, apptest.Recv(t, closeErr, time.Second, "OnClose was not called"), ErrShutdown)

	ln = apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})
	t.Cleanup(free)
	sseTestGet(t, ln)
	write <- struct{}{}
	require.NoError(t, apptest.Recv(t, state, time.Second, "the stream did not write"), "the stream ended though the app serves again")
	free()
	require.NoError(t, app.ShutdownWithTimeout(5*time.Second))
	require.ErrorIs(t, apptest.Recv(t, closeErr, time.Second, "OnClose was not called"), ErrShutdown)
}

// A stream that starts while its app shuts down has ended when Handler runs, after the bytes
// that open it, so a client that connects then still learns the retry delay. Its request
// reaches the middleware once the server's own signal has closed, which the middleware cannot
// tell from one a shutdown that gave up left closed, so only the app's signal ends it.
func Test_SSE_StreamStartedDuringShutdownEndsAtOnce(t *testing.T) {
	t.Parallel()
	atStart, closeErr := make(chan error, 1), make(chan error, 1)
	app := fiber.New()
	app.Get("/events", func(c fiber.Ctx) error {
		<-c.RequestCtx().Done()
		return c.Next()
	}, New(Config{
		Retry:            time.Second,
		DisableHeartbeat: true,
		Handler: func(_ fiber.Ctx, stream *Stream) error {
			atStart <- stream.Err()
			<-stream.Done()
			return stream.Err()
		},
		OnClose: func(_ fiber.Ctx, err error) { closeErr <- err },
	}))

	ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})
	conn := apptest.Dial(t, ln)
	_, err := io.WriteString(conn, "GET /events HTTP/1.1\r\nHost: x\r\n\r\n")
	require.NoError(t, err)
	shutdown := make(chan error, 1)
	go func() { shutdown <- app.ShutdownWithTimeout(5 * time.Second) }()
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	require.Equal(t, "retry: 1000\n\n", apptest.Body(t, resp))
	require.ErrorIs(t, apptest.Recv(t, atStart, time.Second, "Handler did not run"), ErrShutdown)
	require.ErrorIs(t, apptest.Recv(t, closeErr, time.Second, "OnClose was not called"), ErrShutdown)
	require.NoError(t, apptest.Recv(t, shutdown, 6*time.Second, "the shutdown did not return"))
}

// The streams end after the app's pre-shutdown hooks, so a hook can still send a stream a
// last event, also one registered after the stream started.
func Test_SSE_PreShutdownHookWritesToAnOpenStream(t *testing.T) {
	t.Parallel()
	streams, closeErr := make(chan *Stream, 1), make(chan error, 1)
	app := fiber.New()
	app.Get("/events", New(Config{
		DisableHeartbeat: true,
		Handler: func(_ fiber.Ctx, stream *Stream) error {
			streams <- stream
			<-stream.Done()
			return stream.Err()
		},
		OnClose: func(_ fiber.Ctx, err error) { closeErr <- err },
	}))

	ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})
	resp := sseTestGet(t, ln)
	stream := apptest.Recv(t, streams, time.Second, "the stream did not start")
	var lastErr error
	app.Hooks().OnPreShutdown(func() error {
		lastErr = stream.Event(Event{Data: "bye"})
		return nil
	})
	require.NoError(t, app.ShutdownWithTimeout(5*time.Second))
	require.NoError(t, lastErr)
	require.Contains(t, apptest.Body(t, resp), "data: bye\n\n")
	require.ErrorIs(t, apptest.Recv(t, closeErr, time.Second, "OnClose was not called"), ErrShutdown)
}

// A stream that starts while a shutdown runs its pre-shutdown hooks stays open through them
// and ends with the shutdown all the same.
func Test_SSE_StreamStartedInAPreShutdownHookEnds(t *testing.T) {
	t.Parallel()
	atStart, closeErr := make(chan error, 1), make(chan error, 1)
	app := fiber.New()
	app.Get("/events", New(Config{
		// Ends the stream once the client is gone, also when the shutdown does not.
		HeartbeatInterval: 50 * time.Millisecond,
		Handler: func(_ fiber.Ctx, stream *Stream) error {
			atStart <- stream.Err()
			<-stream.Done()
			return stream.Err()
		},
		OnClose: func(_ fiber.Ctx, err error) { closeErr <- err },
	}))

	ln := apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true})
	app.Hooks().OnPreShutdown(func() error {
		sseTestGet(t, ln)
		require.NoError(t, apptest.Recv(t, atStart, time.Second, "Handler did not run"))
		return nil
	})
	require.NoError(t, app.ShutdownWithTimeout(5*time.Second), "the shutdown waited for the stream")
	require.ErrorIs(t, apptest.Recv(t, closeErr, time.Second, "OnClose was not called"), ErrShutdown)
}

// The shutdown watcher of a stream returns once the stream ends, so it does not outlive it.
func Test_SSE_ShutdownWatcherEndsWithTheStream(t *testing.T) {
	t.Parallel()
	stream, _ := sseTestStream(t)
	returned := make(chan struct{})
	go func() {
		stream.endOnShutdown(make(chan struct{}), make(chan struct{}))
		close(returned)
	}()
	stream.closeStream()
	apptest.Recv(t, returned, time.Second, "the watcher outlived the stream")
	require.NoError(t, stream.Err())
}

// A stream whose first write fails still runs Handler, which finds it ended: OnClose, which
// gets the error, never runs for a stream Handler did not see.
func Test_SSE_HandlerRunsWhenTheFirstWriteFails(t *testing.T) {
	t.Parallel()
	for name, retry := range map[string]time.Duration{"comment": 0, "retry field": time.Second} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			writeErr := errors.New("write failed")
			handlerErr, closeErr := make(chan error, 1), make(chan error, 1)
			app := fiber.New()
			app.Get("/events", New(Config{
				Retry:            retry,
				DisableHeartbeat: true,
				Handler: func(_ fiber.Ctx, stream *Stream) error {
					handlerErr <- stream.Err()
					return nil
				},
				OnClose: func(_ fiber.Ctx, err error) { closeErr <- err },
			}))

			fctx := &fasthttp.RequestCtx{}
			fctx.Request.SetRequestURI("/events")
			app.Handler()(fctx)
			body, ok := fctx.Response.BodyStream().(*streamBody)
			require.True(t, ok)
			body.stream.end(writeErr) // the state a failed write leaves, which fails the first one
			n, err := body.Read(make([]byte, 64))
			require.ErrorIs(t, err, io.EOF)
			require.Zero(t, n)
			require.NoError(t, fctx.Response.CloseBodyStream())
			require.ErrorIs(t, apptest.Recv(t, handlerErr, time.Second, "Handler did not run"), writeErr)
			require.ErrorIs(t, apptest.Recv(t, closeErr, time.Second, "OnClose was not called"), writeErr)
		})
	}
}

func Test_SSE_HandlerErrorCallsOnClose(t *testing.T) {
	t.Parallel()
	handlerErr := errors.New("boom")
	require.ErrorIs(t, sseTestOnClose(t, func(fiber.Ctx, *Stream) error { return handlerErr }), handlerErr)
}

func Test_SSE_HandlerPanicCallsOnClose(t *testing.T) {
	t.Parallel()
	require.EqualError(t, sseTestOnClose(t, func(fiber.Ctx, *Stream) error { panic("boom") }), "sse: handler panic: boom")
}

func Test_SSE_NewPanicsWithoutHandler(t *testing.T) {
	t.Parallel()
	require.PanicsWithValue(t, "sse: Handler must not be nil", func() { New() })
}

func Test_SSE_StopHeartbeatIsIdempotent(t *testing.T) {
	t.Parallel()
	stream, _ := sseTestStream(t)

	stop := stream.startHeartbeat(time.Hour)
	require.NotNil(t, stop)
	require.NotPanics(t, stop)
	require.NotPanics(t, stop)
}

func Test_SSE_StartHeartbeatReturnsNilForNonPositiveInterval(t *testing.T) {
	t.Parallel()
	stream, _ := sseTestStream(t)

	require.Nil(t, stream.startHeartbeat(0))
	require.Nil(t, stream.startHeartbeat(-time.Second))
}

type errWriter struct {
	err error
}

type sseWriteFunc func([]byte) (int, error)

func (fn sseWriteFunc) Write(p []byte) (int, error) { return fn(p) }

func (w errWriter) Write([]byte) (int, error) {
	return 0, fmt.Errorf("test writer: %w", w.err)
}

// Benchmark_SSE_StreamEvent measures frame encoding and flushing across event formats and sizes.
func Benchmark_SSE_StreamEvent(b *testing.B) {
	w := bufio.NewWriter(io.Discard)
	maxBufferedData := w.Size() - dataFrameOverhead
	line := strings.Repeat("x", 1023) + "\n"
	for _, tc := range []struct {
		name  string
		event Event
	}{
		{name: "data", event: Event{Data: "hello"}},
		{
			name:  "multiline",
			event: Event{ID: "42", Name: "update", Retry: 2500 * time.Millisecond, Data: "first line\nsecond line\n"},
		},
		{name: "json", event: Event{Data: struct{ Status string }{Status: "ready"}}},
		{name: "bytes", event: Event{Data: []byte("hello")}},
		{name: "raw_json", event: Event{Data: json.RawMessage(`{"status":"ready"}`)}},
		{name: "payload_1k", event: Event{Data: strings.Repeat("x", 1<<10)}},
		{name: "below_boundary", event: Event{Data: strings.Repeat("x", maxBufferedData-1)}},
		{name: "at_boundary", event: Event{Data: strings.Repeat("x", maxBufferedData)}},
		{name: "above_boundary", event: Event{Data: strings.Repeat("x", maxBufferedData+1)}},
		{name: "payload_4k", event: Event{Data: strings.Repeat("x", 4<<10)}},
		{name: "large", event: Event{Data: strings.Repeat("x", 8<<10)}},
		{name: "payload_64k", event: Event{Data: strings.Repeat("x", 64<<10)}},
		{name: "multiline_64k", event: Event{Data: strings.Repeat(line, 64)}},
		{name: "multiline_1m", event: Event{Data: strings.Repeat(line, 1024)}},
		{name: "multiline_crlf_1m", event: Event{Data: strings.Repeat(strings.Repeat("x", 1022)+"\r\n", 1024)}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			stream := newStream(context.Background(), w, "")
			b.Cleanup(stream.closeStream)
			b.ReportAllocs()
			for b.Loop() {
				if err := stream.Event(tc.event); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Benchmark_SSE_StreamComment measures writing and flushing SSE comments and heartbeats.
func Benchmark_SSE_StreamComment(b *testing.B) {
	for _, tc := range []struct {
		name    string
		comment string
	}{
		{name: "heartbeat"},
		{name: "single_line", comment: " connected "},
		{name: "multiline_lf", comment: " first line \n second line \n third line "},
		{name: "multiline_crlf", comment: " first line \r\n second line \r\n third line "},
		{name: "multiline_64k", comment: strings.Repeat(strings.Repeat("x", 1023)+"\n", 64)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			stream := newStream(context.Background(), bufio.NewWriter(io.Discard), "")
			b.Cleanup(stream.closeStream)
			b.ReportAllocs()
			for b.Loop() {
				if err := stream.Comment(tc.comment); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func Benchmark_sanitizeField(b *testing.B) {
	inputs := []string{
		"tick",                                 // short: scalar path
		"6ba7b810-9dad-11d1-80b4-00c04fd430c8", // typical event ID
		"a longer event name for dashboards",
	}
	var s string
	var err error
	b.ReportAllocs()
	for b.Loop() {
		for _, in := range inputs {
			s, err = sanitizeField(in)
		}
	}
	_, _ = s, err
}

func Test_SSE_RetryMillisecondsStaysPositive(t *testing.T) {
	t.Parallel()
	// Rounding must not overflow into a negative "retry:" value.
	require.Positive(t, retryMilliseconds(time.Duration(math.MaxInt64)))
	require.Positive(t, retryMilliseconds(time.Duration(math.MaxInt64)-1))
	require.Equal(t, int64(1), retryMilliseconds(time.Nanosecond))
	require.Equal(t, int64(2), retryMilliseconds(time.Millisecond+time.Nanosecond))
}

// Middleware still uses c after c.Next, and reading the request rearranges its
// header store, so Handler must not get c before the chain has returned.
func Test_SSE_HandlerStartsAfterMiddlewareChain(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(compress.New())
	var isUnwound atomic.Bool
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		time.Sleep(5 * time.Millisecond)
		c.IPs() // walks the headers, which moves the cookies out of the header store
		isUnwound.Store(true)
		return err
	})
	app.Get("/events", New(Config{
		DisableHeartbeat: true,
		Handler: func(c fiber.Ctx, stream *Stream) error {
			return stream.Event(Event{Name: c.Cookies("theme"), Data: isUnwound.Load()})
		},
	}))

	for _, coding := range []string{"", "gzip"} {
		isUnwound.Store(false)
		cookie := apptest.WithHeader(fiber.HeaderCookie, "theme=dark")
		req := apptest.Req(fiber.MethodGet, "/events", cookie, apptest.WithHeader(fiber.HeaderAcceptEncoding, coding))
		resp := apptest.Do(t, app, req)

		// compress leaves an event stream alone, so it goes out as written whatever the client accepts
		require.Empty(t, resp.Header.Get(fiber.HeaderContentEncoding), coding)
		require.Equal(t, sseTestOpening+"event: dark\ndata: true\n\n", apptest.Body(t, resp), coding)
	}
}

// fasthttp closes a HEAD response's body unread: OnDiscard runs instead of
// Handler and OnClose, and the connection is free for the next request at once.
func Test_SSE_UnreadBodyRunsOnDiscard(t *testing.T) {
	t.Parallel()
	var handlers, closes, discards atomic.Int32
	app := fiber.New()
	app.Get("/events", New(Config{
		DisableHeartbeat: true,
		Handler: func(_ fiber.Ctx, stream *Stream) error {
			handlers.Add(1)
			return stream.Comment("open")
		},
		OnClose: func(fiber.Ctx, error) { closes.Add(1) },
		OnDiscard: func(c fiber.Ctx) {
			if c.Method() == fiber.MethodHead {
				discards.Add(1)
			}
		},
	}))

	for range 20 {
		resp := apptest.Expect(t, app, apptest.Req(fiber.MethodHead, "/events"), fiber.StatusOK)
		require.Equal(t, fiber.MIMETextEventStream, resp.Header.Get(fiber.HeaderContentType))
	}

	apptest.ExpectBody(t, app, "/events", fiber.StatusOK, sseTestOpening+": open\n\n")
	require.Equal(t, int32(1), handlers.Load())
	require.Equal(t, int32(1), closes.Load(), "the body ends after OnClose")
	require.Equal(t, int32(20), discards.Load(), "the response ends after OnDiscard")
}

// A middleware or the error handler that replaces the response closes the body of
// the stream unread, which runs OnDiscard with the stream's request.
func Test_SSE_ReplacedResponseRunsOnDiscard(t *testing.T) {
	t.Parallel()
	discarded := make(chan any, 1)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("user", "alice")
		if err := c.Next(); err != nil {
			return err
		}
		return c.Status(fiber.StatusBadGateway).SendString("replaced")
	})
	app.Get("/events", New(Config{
		Handler: func(fiber.Ctx, *Stream) error {
			t.Error("Handler ran for a discarded stream")
			return nil
		},
		OnClose: func(fiber.Ctx, error) { t.Error("OnClose ran for a discarded stream") },
		OnDiscard: func(c fiber.Ctx) {
			discarded <- c.Locals("user")
			// Closes the body of the stream again, which must not wait for this call.
			require.NoError(t, c.SendString("discarded"))
		},
	}))

	apptest.ExpectBody(t, app, "/events", fiber.StatusBadGateway, "replaced")
	require.Equal(t, "alice", apptest.Recv(t, discarded, time.Second, "OnDiscard was not called"))
}

// The server resets the request before a response that it has not sent, as after c.Drop: OnDiscard reads the request all the
// same, and what it reads is not left on the context, by which the next request would be routed.
func Test_SSE_UnsentResponseRunsOnDiscard(t *testing.T) {
	t.Parallel()
	var job string
	app := fiber.New()
	app.Get("/events", New(Config{
		Handler:   func(fiber.Ctx, *Stream) error { return nil },
		OnDiscard: func(c fiber.Ctx) { job = c.Query("job") },
	}))
	fctx := new(fasthttp.RequestCtx)
	fctx.Request.SetRequestURI("/events?job=7")
	app.Handler()(fctx)
	fctx.Request.Reset()
	fctx.Response.Reset()
	require.Equal(t, "7", job)
}

// Test_SSE_ContextOfTheApp pins that a stream has the deadline of the context that the app gives the request, and ends with that and for
// the same cause, at once if it was over before the handler ran or the stream began.
func Test_SSE_ContextOfTheApp(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		want   error
		isOver bool // as the stream begins
	}{
		"canceled before":                {want: context.Canceled},
		"a deadline":                     {want: context.DeadlineExceeded},
		"a deadline before it has begun": {want: context.DeadlineExceeded, isOver: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeoutCause(t.Context(), 100*time.Millisecond, io.ErrNoProgress)
			defer cancel()
			if errors.Is(tc.want, context.Canceled) {
				cancel()
			}
			ended := make(chan error, 2)
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.SetContext(ctx)
				err := c.Next()
				if tc.isOver {
					<-ctx.Done()
				}
				return err
			})
			app.Get("/", New(Config{Handler: func(_ fiber.Ctx, stream *Stream) error {
				if _, hasDeadline := stream.Context().Deadline(); !hasDeadline {
					t.Error("the stream has no deadline")
				}
				select {
				case <-stream.Context().Done():
				case <-time.After(500 * time.Millisecond): // the test notices
				}
				ended <- stream.Context().Err()
				ended <- context.Cause(stream.Context())
				return nil
			}}))
			apptest.Expect(t, app, "/", fiber.StatusOK)
			require.Equal(t, tc.want, apptest.Recv(t, ended, 5*time.Second))
			require.Equal(t, context.Cause(ctx), apptest.Recv(t, ended, 5*time.Second))
		})
	}
}

// Test_SSE_ContextBehindACancelingMiddleware pins that a stream has an open context as it begins, although a middleware in front
// cancels its own as the handlers return, before that. One that is still open then ends that of the stream with it. The stream has
// the values that its handler had, also a nil in place of one from in front.
func Test_SSE_ContextBehindACancelingMiddleware(t *testing.T) {
	t.Parallel()
	type key string
	with := func(name key, value any) fiber.Handler {
		return func(c fiber.Ctx) error { c.SetContext(context.WithValue(c.Context(), name, value)); return c.Next() }
	}
	for name, inFront := range map[string]fiber.Handler{
		"timeout.New": timeout.New(func(c fiber.Ctx) error { return c.Next() }, timeout.Config{Timeout: time.Minute}),
		"cancel on return": func(c fiber.Ctx) error {
			ctx, cancel := context.WithCancel(c.Context())
			defer cancel()
			c.SetContext(ctx)
			return c.Next()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			outer, cancelOuter := context.WithCancel(t.Context())
			defer cancelOuter()
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error { c.SetContext(outer); return c.Next() }, with("in front", 1), with("masked", outer))
			app.Get("/", inFront, with("behind", 3), with("masked", nil), New(Config{Handler: func(_ fiber.Ctx, stream *Stream) error {
				if err := stream.Context().Err(); err != nil {
					t.Errorf("the context has ended: %v", err)
				}
				for name, want := range map[key]any{"in front": 1, "behind": 3, "masked": nil, "neither": nil} {
					if got := stream.Context().Value(name); got != want {
						t.Errorf("%s: %v", name, got)
					}
				}
				if name == "timeout.New" { // which has given c its context back
					cancelOuter()
					<-stream.Context().Done()
				}
				return stream.Comment("ok")
			}}))
			apptest.ExpectBody(t, app, "/", fiber.StatusOK, ":\n\n: ok\n\n")
		})
	}
}

// A handler that calls this one may set a context for the stream alone, and take it off c again before the stream starts.
func Test_SSE_ContextOfACallerEndsTheStream(t *testing.T) {
	t.Parallel()
	cause := make(chan error, 1)
	stream := New(Config{Handler: func(_ fiber.Ctx, stream *Stream) error {
		select {
		case <-stream.Context().Done():
			cause <- context.Cause(stream.Context())
		case <-time.After(5 * time.Second):
			cause <- nil
		}
		return nil
	}})
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		parent := c.Context()
		ctx, cancel := context.WithTimeout(parent, 50*time.Millisecond)
		t.Cleanup(cancel)
		c.SetContext(ctx)
		err := stream(c)
		c.SetContext(parent)
		return err
	})
	apptest.Expect(t, app, "/", fiber.StatusOK)
	require.ErrorIs(t, apptest.Recv(t, cause, 6*time.Second, "the handler did not run"), context.DeadlineExceeded)
}

// The timeout middleware answers a request whose handler set up a stream too late,
// and once the handler is done the body that was never sent is closed: OnDiscard
// still gets the stream's request, before its ctx goes back to the pool.
func Test_SSE_TimedOutRequestRunsOnDiscard(t *testing.T) {
	t.Parallel()
	type seen struct {
		user      any
		abandoned bool
	}
	discarded := make(chan seen, 1)
	stream := New(Config{
		Handler: func(fiber.Ctx, *Stream) error {
			t.Error("Handler ran for a discarded stream")
			return nil
		},
		OnDiscard: func(c fiber.Ctx) {
			got := seen{abandoned: c.IsAbandoned()}
			if got.abandoned { // a pooled ctx has no request to read
				got.user = c.Locals("user")
			}
			discarded <- got
		},
	})
	app := fiber.New()
	app.Get("/events", timeout.New(func(c fiber.Ctx) error {
		c.Locals("user", "alice")
		err := stream(c)
		<-c.Context().Done() // the deadline passes while the handler runs
		return err
	}, timeout.Config{Timeout: 20 * time.Millisecond}))

	apptest.Expect(t, app, "/events", fiber.StatusServiceUnavailable)
	require.Equal(t, seen{user: "alice", abandoned: true}, apptest.Recv(t, discarded, time.Second, "OnDiscard was not called"))
}

// fasthttp reuses the RequestCtx once it has closed the response body, which it
// does when the client is gone.
func Test_SSE_CloseWaitsForCallbacks(t *testing.T) {
	t.Parallel()
	type seen struct {
		user          any
		authorization string
	}
	started := make(chan *Stream, 1)
	handlerSaw := make(chan seen, 1)
	onCloseSaw := make(chan seen, 1)
	onCloseErr := make(chan error, 1)

	app := fiber.New()
	app.Get("/events", New(Config{
		DisableHeartbeat: true,
		Handler: func(c fiber.Ctx, stream *Stream) error {
			started <- stream
			<-stream.Done()
			handlerSaw <- seen{user: c.Locals("user"), authorization: utils.CopyString(c.Get(fiber.HeaderAuthorization))}
			return stream.Err()
		},
		OnClose: func(c fiber.Ctx, err error) {
			onCloseSaw <- seen{user: c.Locals("user"), authorization: utils.CopyString(c.Get(fiber.HeaderAuthorization))}
			onCloseErr <- err
		},
	}))

	fctx := &fasthttp.RequestCtx{}
	fctx.Request.SetRequestURI("/events")
	fctx.Request.Header.Set(fiber.HeaderLastEventID, "first-request")
	fctx.Request.Header.Set(fiber.HeaderAuthorization, "Bearer first")
	fctx.SetUserValue("user", "first")
	app.Handler()(fctx)

	// The server sends part of the stream, fails to write to the gone client,
	// closes the body and parses the next request into the same RequestCtx.
	n, err := fctx.Response.BodyStream().Read(make([]byte, 64))
	require.NoError(t, err)
	require.Positive(t, n)
	require.NoError(t, fctx.Response.CloseBodyStream())
	fctx.Request.Reset()
	fctx.Request.Header.Set(fiber.HeaderAuthorization, "Bearer other")
	fctx.Request.Header.Set(fiber.HeaderLastEventID, "other-request")
	fctx.SetUserValue("user", "other")

	first := seen{user: "first", authorization: "Bearer first"}
	select {
	case got := <-handlerSaw:
		require.Equal(t, first, got)
	default:
		t.Fatal("Handler was still running after the body was closed")
	}
	select {
	case got := <-onCloseSaw:
		require.Equal(t, first, got)
		require.ErrorIs(t, <-onCloseErr, errStreamClosed)
	default:
		t.Fatal("OnClose had not run when the body was closed")
	}
	require.Equal(t, "first-request", (<-started).LastEventID())
}

func Test_SSE_KeepsAnEarlierCacheControl(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Get("/events", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderCacheControl, "private")
		return c.Next()
	}, New(Config{Handler: func(fiber.Ctx, *Stream) error { return nil }}))
	resp := apptest.Expect(t, app, "/events", fiber.StatusOK)
	require.Equal(t, fiber.MIMETextEventStream, resp.Header.Get(fiber.HeaderContentType))
	require.Equal(t, []string{"private, no-cache"}, resp.Header.Values(fiber.HeaderCacheControl))
}

// Test_SSE_CallbackPanics pins that a panic in a callback that runs once the handlers have returned does not end the process.
func Test_SSE_CallbackPanics(t *testing.T) {
	t.Parallel()
	app, called := fiber.New(), make(chan string, 2)
	call := func(name string) { called <- name; panic("boom") }
	app.Get("/", New(Config{
		Handler:   func(fiber.Ctx, *Stream) error { return nil },
		OnClose:   func(fiber.Ctx, error) { call("OnClose") },
		OnDiscard: func(fiber.Ctx) { call("OnDiscard") },
	}))
	apptest.Body(t, apptest.Expect(t, app, "/", fiber.StatusOK))
	require.Equal(t, "OnClose", apptest.Recv(t, called, 5*time.Second))
	apptest.Do(t, app, apptest.Req(fiber.MethodHead, "/"))
	require.Equal(t, "OnDiscard", apptest.Recv(t, called, 5*time.Second))
	apptest.Expect(t, app, "/missing", fiber.StatusNotFound)
}
