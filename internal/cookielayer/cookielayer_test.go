package cookielayer_test

import (
	"bufio"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/cookielayer"
	"github.com/gofiber/fiber/v3/internal/cookielayer/cookielayertest"
)

// request returns the context of a request with the given header lines, as it arrives.
func request(tb testing.TB, lines ...string) *fasthttp.RequestCtx {
	tb.Helper()
	ctx := new(fasthttp.RequestCtx)
	read(tb, ctx, lines...)
	return ctx
}

func read(tb testing.TB, ctx *fasthttp.RequestCtx, lines ...string) {
	tb.Helper()
	raw := strings.Join(append([]string{"GET / HTTP/1.1", "Host: example.com"}, lines...), "\r\n") + "\r\n\r\n"
	require.NoError(tb, ctx.Request.Read(bufio.NewReader(strings.NewReader(raw))))
}

func set(ctx *fasthttp.RequestCtx, line string) {
	ctx.Response.Header.Add(fasthttp.HeaderSetCookie, line)
}

// sent returns the Set-Cookie lines of the response.
func sent(ctx *fasthttp.RequestCtx) []string {
	var lines []string
	for _, line := range ctx.Response.Header.Cookies() {
		lines = append(lines, string(line))
	}
	return lines
}

func cookies(ctx *fasthttp.RequestCtx) string {
	return string(ctx.Request.Header.Peek(fasthttp.HeaderCookie))
}

// Test_PutOn pins that a response sent from behind the middleware has its cookies encrypted, and is on the way back as if it
// had not been sent.
func Test_PutOn(t *testing.T) {
	t.Parallel()
	ctx := request(t, "Cookie: id=xya")
	outer := cookielayertest.Codec("x", nil).Enter(ctx)
	inner := cookielayertest.Codec("y", nil).Enter(ctx)
	require.Equal(t, "id=a", cookies(ctx))
	set(ctx, "id=b; path=/")
	set(ctx, "skipped=c")

	takeOff := cookielayer.Keep(ctx)
	require.NoError(t, cookielayer.PutOn(ctx))
	require.Equal(t, []string{"id=xyb; path=/", "skipped=c"}, sent(ctx))
	takeOff()
	require.Equal(t, []string{"id=b; path=/", "skipped=c"}, sent(ctx))

	require.NoError(t, inner.Leave(ctx))
	takeOff = cookielayer.Keep(ctx)
	require.NoError(t, cookielayer.PutOn(ctx))
	require.Equal(t, []string{"id=xyb; path=/", "skipped=c"}, sent(ctx), "from between the two")
	takeOff()
	require.NoError(t, outer.Leave(ctx))
	takeOff = cookielayer.Keep(ctx)
	require.NoError(t, cookielayer.PutOn(ctx))
	takeOff()
	require.Equal(t, []string{"id=xyb; path=/", "skipped=c"}, sent(ctx), "from in front of them")
}

// Test_PutBack pins that a response which Ctx.End has sent gets the cookies back that it was sent with, whatever was done to them
// since, each with the layers that it has by then, and gets the others once on the rest of the way.
func Test_PutBack(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(header *fasthttp.ResponseHeader){
		"not changed": func(*fasthttp.ResponseHeader) {},
		"removed":     func(header *fasthttp.ResponseHeader) { header.DelAllCookies() },
		"replaced": func(header *fasthttp.ResponseHeader) {
			header.DelAllCookies()
			header.Add(fasthttp.HeaderSetCookie, "id=late")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := request(t, "Cookie: id=xya")
			outer := cookielayertest.Codec("x", nil).Enter(ctx)
			inner := cookielayertest.Codec("y", nil).Enter(ctx)
			set(ctx, "id=b; path=/")
			set(ctx, "skipped=c")

			takeOff, response := cookielayer.Keep(ctx), new(fasthttp.Response)
			require.NoError(t, cookielayer.Send(ctx))
			ctx.Response.CopyTo(response)
			takeOff()
			putBack := func(want string) {
				change(&ctx.Response.Header)
				cookielayer.PutBack(ctx, response)
				require.Equal(t, []string{want, "skipped=c"}, sent(ctx))
				require.Equal(t, "id=b; path=/", cookielayer.AsSet(ctx, want))
			}
			putBack("id=b; path=/")
			require.NoError(t, inner.Leave(ctx))
			putBack("id=yb; path=/")
			require.NoError(t, outer.Leave(ctx))
			putBack("id=xyb; path=/")
		})
	}
}

// Test_Leave_Fails pins that no cookie is left without its layer.
func Test_Leave_Fails(t *testing.T) {
	t.Parallel()
	ctx, failed := request(t), errors.New("failed")
	layer := cookielayertest.Codec("x", failed).Enter(ctx)
	set(ctx, "id=a")
	set(ctx, "skipped=b")
	require.ErrorIs(t, layer.Leave(ctx), failed)
	require.Equal(t, []string{"skipped=b"}, sent(ctx))
}

// Test_Leave_AfterReset pins that the cookies are encrypted as well if something has reset the locals of the request.
func Test_Leave_AfterReset(t *testing.T) {
	t.Parallel()
	ctx := request(t)
	outer, inner := cookielayertest.Codec("x", nil).Enter(ctx), cookielayertest.Codec("y", nil).Enter(ctx)
	set(ctx, "id=a")
	ctx.ResetUserValues()
	require.NoError(t, errors.Join(inner.Leave(ctx), outer.Leave(ctx)))
	require.Equal(t, []string{"id=xya"}, sent(ctx))
}

// Test_Enter_ReusedContext pins that a context which is given to an app once more, without a reset, counts as a new request:
// its cookies are decrypted again, and nothing piles up.
func Test_Enter_ReusedContext(t *testing.T) {
	t.Parallel()
	ctx, codec, states := request(t), cookielayertest.Codec("x", nil), []*cookielayer.State(nil)
	for range 3 {
		ctx.Request.Header.SetCookie("id", "xa")
		ctx.Response.Reset()
		layer := codec.Enter(ctx)
		require.Equal(t, "id=a", cookies(ctx))
		set(ctx, "id=b")
		require.NoError(t, layer.Leave(ctx))
		require.Equal(t, []string{"id=xb"}, sent(ctx))
		states = append(states, cookielayer.Of(ctx))
	}
	require.Equal(t, states[1], states[2])
}

// Test_Round_Cookies pins that a middleware with another key gets the cookies as they arrived once the routing has restarted,
// also if they came on several lines, or under another spelling of the name, and that the round before goes on with those that
// it had, also with one that would not be read if it came like that.
func Test_Round_Cookies(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		lines  []string
		asSent bool
	}{
		"one line":      {lines: []string{"Cookie: a=x1; b=y2"}},
		"several lines": {lines: []string{"Cookie: a=x1", "Cookie: b=y2"}},
		"other name":    {lines: []string{"cookie: a=x1; b=y2"}, asSent: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := new(fasthttp.RequestCtx)
			if tc.asSent {
				ctx.Request.Header.DisableNormalizing()
			}
			read(t, ctx, tc.lines...)
			require.NotNil(t, cookielayertest.Codec("x", nil).Enter(ctx))
			require.Equal(t, "a=1", cookies(ctx))
			ctx.Request.Header.SetCookie("c", `"3"`)
			ctx.Request.Header.SetCookie("d", "")
			ctx.Request.Header.Add(fasthttp.HeaderCookie, "d=4")
			value := ctx.Request.Header.Cookie("a")
			before := cookielayer.BeginRound(ctx, 0)
			require.Equal(t, `a=1; c="3"; d=; d=4`, cookies(ctx), "a route without the middleware still has them decrypted")
			require.NotNil(t, cookielayertest.Codec("y", nil).Enter(ctx))
			require.Equal(t, "b=2", cookies(ctx))
			cookielayer.EndRound(ctx, before)
			require.Equal(t, `a=1; c="3"; d=; d=4`, cookies(ctx))
			require.Equal(t, "1", string(value), "a value that was read before is as it was")
		})
	}
}

// Test_Round_InFront pins that a request which comes to the middleware for the first time in a restarted round is as it was
// for the one that goes on: a Next then comes to the middleware with encrypted cookies.
func Test_Round_InFront(t *testing.T) {
	t.Parallel()
	ctx, codec := request(t, "Cookie: id=xa"), cookielayertest.Codec("x", nil)
	before := cookielayer.BeginRound(ctx, 0)
	require.NoError(t, codec.Enter(ctx).Leave(ctx))
	require.Equal(t, "id=a", cookies(ctx))
	cookielayer.EndRound(ctx, before)
	require.Equal(t, "id=xa", cookies(ctx))
	require.NotNil(t, codec.Enter(ctx))
	require.Equal(t, "id=a", cookies(ctx))
	cookielayer.EndRound(request(t), cookielayer.BeginRound(request(t), 0)) // there is nothing to do for one without the middleware
}

// Test_Round_Behind pins that a restart behind the middleware leaves the layer on the way back to do its part: until then, a
// cookie that is set in the new round is as plain as any other. One sent from there has the layer, also if the request has not
// come by the middleware in this round.
func Test_Round_Behind(t *testing.T) {
	t.Parallel()
	ctx, codec := request(t, "Cookie: id=xa"), cookielayertest.Codec("x", nil)
	layer := codec.Enter(ctx)
	before := cookielayer.BeginRound(ctx, 0)
	set(ctx, "early=b")
	takeOff := cookielayer.Keep(ctx)
	require.NoError(t, cookielayer.PutOn(ctx))
	require.Equal(t, []string{"early=xb"}, sent(ctx))
	takeOff()

	again := codec.Enter(ctx)
	require.Equal(t, "id=a", cookies(ctx))
	set(ctx, "late=c")
	require.NoError(t, again.Leave(ctx))
	cookielayer.EndRound(ctx, before)
	require.Equal(t, []string{"early=b", "late=c"}, sent(ctx))
	require.NoError(t, layer.Leave(ctx))
	require.Equal(t, []string{"early=xb", "late=xc"}, sent(ctx))
}

// Test_Round_ChangedAttributes pins that a cookie keeps its layers if a middleware in front has changed its attributes before
// the ErrorHandler restarts the routing.
func Test_Round_ChangedAttributes(t *testing.T) {
	t.Parallel()
	ctx, codec := request(t), cookielayertest.Codec("x", nil)
	layer := codec.Enter(ctx)
	set(ctx, "id=a")
	require.NoError(t, layer.Leave(ctx))
	ctx.Response.Header.DelAllCookies()
	set(ctx, "id=xa; Secure")

	before := cookielayer.BeginRound(ctx, 0)
	layer = codec.Enter(ctx)
	set(ctx, "new=b")
	require.NoError(t, layer.Leave(ctx))
	cookielayer.EndRound(ctx, before)
	require.Equal(t, []string{"id=xa; Secure", "new=xb"}, sent(ctx))
}

// Test_PutOnAgain pins that the cookies from in front of a middleware which puts the header of the response back get the
// layers from behind it, which the response has had on already, and once. One that was encrypted then stays as it is.
func Test_PutOnAgain(t *testing.T) {
	t.Parallel()
	for name, isInFront := range map[string]bool{"in front as well": true, "only behind": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, want := request(t), "yz"
			first := cookielayertest.Codec("w", nil).Enter(ctx)
			set(ctx, "old=a")
			require.NoError(t, first.Leave(ctx))
			before := cookielayer.BeginRound(ctx, 0)
			var front *cookielayer.Layer
			if isInFront {
				front, want = cookielayertest.Codec("x", nil).Enter(ctx), "xyz"
			}
			set(ctx, "id=b")

			since, header := cookielayer.Of(ctx), new(fasthttp.ResponseHeader)
			ctx.Response.Header.CopyTo(header)
			outer, inner := cookielayertest.Codec("y", nil).Enter(ctx), cookielayertest.Codec("z", nil).Enter(ctx)
			set(ctx, "gone=c")
			require.NoError(t, errors.Join(inner.Leave(ctx), outer.Leave(ctx)))
			header.CopyTo(&ctx.Response.Header)
			require.NoError(t, cookielayer.PutOnAgain(ctx, since))
			require.Equal(t, []string{"old=wa", "id=yzb"}, sent(ctx))
			if isInFront {
				require.NoError(t, front.Leave(ctx))
			}
			cookielayer.EndRound(ctx, before)
			require.Equal(t, []string{"old=wa", "id=" + want + "b"}, sent(ctx))
		})
	}
}

// Test_AsSet pins that the line a cookie was set with stays known, whichever layers it has got.
func Test_AsSet(t *testing.T) {
	t.Parallel()
	ctx := request(t)
	require.Equal(t, "id=a", cookielayer.AsSet(ctx, "id=a"), "no layer is known")
	outer, inner := cookielayertest.Codec("x", nil).Enter(ctx), cookielayertest.Codec("y", nil).Enter(ctx)
	set(ctx, "id=a; path=/")
	require.NoError(t, errors.Join(inner.Leave(ctx), outer.Leave(ctx)))
	require.Equal(t, []string{"id=xya; path=/"}, sent(ctx))
	require.Equal(t, "id=a; path=/", cookielayer.AsSet(ctx, "id=xya; path=/"))
	require.Equal(t, "id=b", cookielayer.AsSet(ctx, "id=b"), "the cookie is not known")
}

// Test_PutOnAgain_AfterReset pins that a cookie still gets the layer from in front if something has reset the locals of the request.
func Test_PutOnAgain_AfterReset(t *testing.T) {
	t.Parallel()
	ctx := request(t)
	layer := cookielayertest.Codec("x", nil).Enter(ctx)
	since := cookielayer.Of(ctx)
	ctx.ResetUserValues()
	set(ctx, "id=a")
	require.NoError(t, errors.Join(cookielayer.PutOnAgain(ctx, since), layer.Leave(ctx)))
	require.Equal(t, []string{"id=xa"}, sent(ctx))
}

// Test_PutOnAgain_AfterRestart pins that these cookies get the layers that they had got, each once, if a handler behind the middleware
// has restarted the routing: those of the place where it did, or else those of the first new route that has any. So it is if the handler
// has given the request to other apps itself.
func Test_PutOnAgain_AfterRestart(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		behind, want string
		routes       []string
		isGivenOn    bool
	}{
		"one restart":                    {routes: []string{"y"}, want: "y"},
		"two restarts":                   {routes: []string{"y", "z"}, want: "y"},
		"a route without a layer":        {routes: []string{"", "z"}, want: "z"},
		"from behind a layer":            {behind: "x", routes: []string{"y"}, want: "x"},
		"to a route without a layer too": {behind: "x", routes: []string{""}, want: "x"},
		"two other apps":                 {isGivenOn: true, routes: []string{"y", "z"}, want: "y"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, header := request(t), new(fasthttp.ResponseHeader)
			ctx.SetUserValue(answer.RunKey, new(answer.Run)) // as in a handler behind timeout.New
			set(ctx, "id=b")
			since := cookielayer.Of(ctx)
			ctx.Response.Header.CopyTo(header)
			pass := func(mark string, behind func()) {
				if mark == "" {
					behind()
					return
				}
				layer := cookielayertest.Codec(mark, nil).Enter(ctx)
				behind()
				require.NoError(t, layer.Leave(ctx))
			}
			pass(tc.behind, func() {
				for _, mark := range tc.routes {
					if tc.isGivenOn {
						pass(mark, func() {})
						continue
					}
					before := cookielayer.BeginRound(ctx, 0)
					pass(mark, func() {})
					cookielayer.EndRound(ctx, before)
				}
			})
			require.Equal(t, []string{"id=" + tc.want + "b"}, sent(ctx), "without a timeout")
			header.CopyTo(&ctx.Response.Header)
			require.NoError(t, cookielayer.PutOnAgain(ctx, since))
			require.Equal(t, []string{"id=" + tc.want + "b"}, sent(ctx))
		})
	}
}
