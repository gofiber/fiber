// Package cookielayer keeps track of the layers of encryption on the cookies of a request and its response. Each instance of
// encryptcookie takes a layer off those of the request and puts one on those of the response, which do not always come by the
// usual way: Ctx.End and timeout.New send a response past the middleware in front, and Ctx.RestartRouting sends the request
// through the middleware once more.
//
// Whichever way they take, a handler gets the cookies of the request without the layers of the instances in front of it, and a
// cookie that it sets gets these layers, each once.
package cookielayer

import (
	"errors"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// Codec is an instance of encryptcookie.
type Codec struct {
	decrypt func(header *fasthttp.RequestHeader) bool
	encrypt func(line string) (string, error)
	skips   func(line string) bool

	// Most requests come to one Codec only, and many have no cookies. What is the same for all of these is made once.
	first         *Layer
	entered, left *State
}

// New returns a Codec. decrypt takes its layer off the cookies of a request, and reports whether that has changed any. It
// leaves what was read of the header before as it was then (see fieldname.Detach). encrypt returns a Set-Cookie line with the
// layer on it, or as it is if it is for a cookie that gets none, which is what skips reports.
func New(decrypt func(header *fasthttp.RequestHeader) bool, encrypt func(line string) (string, error), skips func(line string) bool) *Codec {
	c := &Codec{decrypt: decrypt, encrypt: encrypt, skips: skips}
	c.first = &Layer{codec: c}
	c.entered = &State{round: []*Layer{c.first}, open: []*Layer{c.first}, off: []removed{{codec: c}}}
	c.left = &State{off: c.entered.off, last: &step{layer: c.first, round: c.entered.round}}
	return c
}

// Layer is the one that a Codec has taken off a request, and puts on its response. A request that comes to a Codec twice, as to
// one that is on two of its routes, has two of them.
type Layer struct {
	codec *Codec
	open  *Layer // the one that puts the layer on, if Ctx.RestartRouting was called behind that
}

// State is what is known about the cookies of a request and its response. It is never changed, only replaced: a copy of the
// locals, as timeout.New takes one, holds it as it was.
type State struct {
	last    *step     // of the response on the way back
	round   []*Layer  // in front of the request in this round through the middleware, the outermost first
	open    []*Layer  // of all rounds, that the response has yet to get on the way back, the outermost first
	off     []removed // that are off the cookies of the request, the outermost first
	cookies []cookie  // those of the response that are known, see know
	// isRestarted tells a round that Ctx.RestartRouting has begun, in which the layers in off are off already, from one that
	// begins with the cookies as they are: the first, and that of a handler that is given the same ctx once more.
	isRestarted bool
}

// removed is a layer that is off the cookies of a request.
type removed struct {
	codec     *Codec
	before    string // the cookies with it, for setCookies
	isChanged bool   // by taking it off
}

// step is one of a response on the way back: its cookies get a layer, or the layers that they have yet to get are noted, see settle.
type step struct {
	before *step
	layer  *Layer   // nil for the latter
	round  []*Layer // of the State then
}

// cookie is one of a response.
type cookie struct {
	line   string   // of Set-Cookie
	set    string   // the line as it was set, without a layer
	layers []*Layer // that it has yet to get
}

// is reports whether line is for the same cookie with the same value. A middleware may change the attributes on the way back.
func (c *cookie) is(line string) bool {
	known, _, _ := strings.Cut(c.line, ";")
	pair, _, _ := strings.Cut(line, ";")
	return pair == known
}

type stateKey struct{}

// Of returns the State of ctx, or nil if it has come to no Codec yet.
func Of(ctx *fasthttp.RequestCtx) *State {
	s, ok := ctx.UserValue(stateKey{}).(*State)
	if !ok {
		return nil
	}
	return s
}

// copyOf returns a copy of the State of ctx to change.
func copyOf(ctx *fasthttp.RequestCtx) *State {
	after := new(State)
	if s := Of(ctx); s != nil {
		*after = *s
	}
	return after
}

func (s *State) store(ctx *fasthttp.RequestCtx) { wiretarget.SetBeforeAnswer(ctx, stateKey{}, s) }

// Enter takes a layer off the cookies of the request, and returns it for Leave.
func (c *Codec) Enter(ctx *fasthttp.RequestCtx) *Layer {
	header := &ctx.Request.Header
	if s := Of(ctx); s == nil || (len(s.open) == 0 && !s.isRestarted) {
		cookies := receivedCookies
		if s != nil {
			cookies = cookiesOf
		}
		off := c.takeOff(header, cookies(header))
		if s == nil && !off.isChanged {
			c.entered.store(ctx)
			return c.first
		}
		after := *c.entered
		after.off = []removed{off}
		if s != nil {
			after.cookies = s.cookies
			if answer.RunOf(ctx) != nil { // in the same handler behind timeout.New, which may ask for all steps, see PutOnAgain
				after.last = s.last
			}
		}
		after.store(ctx)
		return c.first
	}

	s := copyOf(ctx)
	depth := len(s.round)
	if depth < len(s.off) && s.off[depth].codec == c {
		s.putBack(header, depth+1) // this layer is off since an earlier round
	} else {
		s.putBack(header, depth)
		s.off = append(s.off, c.takeOff(header, cookiesOf(header)))
	}

	// An open layer is for this round as well if the way to it is the same. Otherwise the response would get it too late.
	if depth < len(s.open) && s.open[depth].codec == c && slices.Equal(s.round, s.open[:depth]) {
		s.round = s.open[:depth+1]
		s.store(ctx)
		return &Layer{codec: c, open: s.open[depth]}
	}
	layer := &Layer{codec: c}
	s.round = append(slices.Clip(s.round), layer)
	s.open = append(slices.Clip(s.open), layer)
	s.store(ctx)
	return layer
}

func (c *Codec) takeOff(header *fasthttp.RequestHeader, before string) removed {
	if !c.decrypt(header) {
		return removed{codec: c}
	}
	return removed{codec: c, before: before, isChanged: true}
}

// putBack puts the layers from depth on back on the cookies of the request, by giving it those that it had before.
func (s *State) putBack(header *fasthttp.RequestHeader, depth int) {
	depth = min(depth, len(s.off))
	for _, r := range s.off[depth:] {
		if r.isChanged {
			setCookies(header, r.before)
			break
		}
	}
	s.off = slices.Clip(s.off[:depth])
}

// Leave puts the layer on the cookies of the response. If the Codec fails or panics, only those that it skips are left.
func (l *Layer) Leave(ctx *fasthttp.RequestCtx) error {
	header := &ctx.Response.Header
	if l.open != nil { // the response still comes back for that one
		s := copyOf(ctx)
		if n := slices.Index(s.round, l.open); n >= 0 {
			s.settle(header)
			s.round = s.round[:n]
			s.store(ctx)
		}
		return nil
	}
	cookies := cookiesIn(header)
	if len(cookies) == 0 && Of(ctx) == l.codec.entered {
		l.codec.left.store(ctx)
		return nil
	}
	s := copyOf(ctx)
	isReset := !slices.Contains(s.round, l)
	if isReset { // the locals were, and nothing tells which layers a cookie has yet to get: each instance in front puts its own on
		s.round, s.open, s.cookies = []*Layer{l}, []*Layer{l}, nil
	}
	s.last = &step{before: s.last, layer: l, round: s.round}
	defer func() {
		if isReset {
			s.cookies = nil
		}
		s.round, s.open = s.round[:slices.Index(s.round, l)], s.open[:slices.Index(s.open, l)]
		s.store(ctx)
	}()
	return s.putOn(l, header, cookies)
}

// putOn puts l on those of the cookies in header that have yet to get it.
func (s *State) putOn(l *Layer, header *fasthttp.ResponseHeader, cookies []cookie) error {
	isDone := false
	defer func() {
		if isDone {
			s.cookies = cookies
		} else { // a cookie may be left without its layer
			cookies = slices.DeleteFunc(cookies, func(c cookie) bool { return !l.codec.skips(c.line) })
			s.cookies = nil
		}
		setCookiesIn(header, cookies)
	}()
	for i := range cookies {
		c := &cookies[i]
		s.know(c)
		if n := slices.Index(c.layers, l); n >= 0 {
			line, err := l.codec.encrypt(c.line)
			if err != nil {
				return err
			}
			c.line, c.layers = line, c.layers[:n:n]
		}
	}
	isDone = true
	return nil
}

// know completes c, a cookie of the response of which only the line is given. One that is not known was set in this round. If
// that has no layers, it gets those of the rounds around it, to be on the safe side. One that is set to the same value in two
// rounds counts for the first, as nothing tells it from that.
func (s *State) know(c *cookie) {
	if i := s.index(c.line); i >= 0 {
		c.set, c.layers = s.cookies[i].set, s.cookies[i].layers
		return
	}
	c.set, c.layers = c.line, s.round
	if len(s.round) == 0 {
		c.layers = s.open
	}
}

// index returns the place of the cookie with line among those that are known, or -1.
func (s *State) index(line string) int {
	return slices.IndexFunc(s.cookies, func(c cookie) bool { return c.is(line) })
}

// AsSet returns line, a Set-Cookie line of the response of ctx, as it was set: without the layers that the cookie has got since.
func AsSet(ctx *fasthttp.RequestCtx, line string) string {
	if s := Of(ctx); s != nil {
		if i := s.index(line); i >= 0 {
			return s.cookies[i].set
		}
	}
	return line
}

// PutOn puts the layers on the cookies of the response that it is still to get on the way back, for one that is sent from
// here. It does not count as the way back: that puts them on once more, unless Keep has taken them off again.
func PutOn(ctx *fasthttp.RequestCtx) error { return Of(ctx).Encrypt(&ctx.Response.Header) }

// Encrypt is PutOn for header, that of another response to the request whose State s is. It may be nil.
func (s *State) Encrypt(header *fasthttp.ResponseHeader) error {
	if s == nil {
		return nil
	}
	return s.putOnOpen(header, func(int, []cookie) {})
}

// putOnOpen puts the open layers on. It calls done after each, with the number of those left and the cookies then.
func (s *State) putOnOpen(header *fasthttp.ResponseHeader, done func(left int, cookies []cookie)) error {
	var err error
	after := *s
	for left, l := range slices.Backward(after.open) {
		err = errors.Join(err, after.putOn(l, header, cookiesIn(header)))
		done(left, after.cookies)
	}
	return err
}

type sentKey struct{}

// CombineKeeps makes middleware/combine leave the cookies on record, as it does with the response that was sent.
func (sentKey) CombineKeeps() {}

// sentCookies are those of a response that Send was called for.
type sentCookies struct {
	open   []*Layer   // at that time
	behind [][]cookie // those that have yet to get the first n of open
}

// Send is PutOn for a response that Ctx.End sends, and keeps its cookies for PutBack. As the response still comes back to the
// middleware in front, call Keep before.
func Send(ctx *fasthttp.RequestCtx) error {
	s := Of(ctx)
	if s == nil || len(s.open) == 0 {
		if ctx.UserValue(sentKey{}) != nil { // of a response that an earlier call failed to send
			wiretarget.SetBeforeAnswer(ctx, sentKey{}, nil)
		}
		return nil
	}
	header := &ctx.Response.Header
	cookies := cookiesIn(header)
	for i := range cookies {
		s.know(&cookies[i])
	}
	sent := &sentCookies{open: s.open, behind: make([][]cookie, len(s.open)+1)}
	sent.behind[len(s.open)] = cookies
	wiretarget.SetBeforeAnswer(ctx, sentKey{}, sent)
	return s.putOnOpen(header, func(left int, cookies []cookie) { sent.behind[left] = cookies })
}

// Keep returns a function that gives the response of ctx the cookies back that it has now.
func Keep(ctx *fasthttp.RequestCtx) func() {
	if s := Of(ctx); s == nil || len(s.open) == 0 {
		return func() {}
	}
	header := &ctx.Response.Header
	cookies := cookiesIn(header)
	return func() { setCookiesIn(header, cookies) }
}

// PutBack gives ctx a response back that Ctx.End has sent, before it was back at the middleware in front. Its cookies are
// without the layers that these have still to put on.
func PutBack(ctx *fasthttp.RequestCtx, response *fasthttp.Response) {
	response.CopyTo(&ctx.Response)
	sent, ok := ctx.UserValue(sentKey{}).(*sentCookies)
	if !ok || Of(ctx) == nil {
		return
	}
	s, left := copyOf(ctx), 0
	for left < min(len(s.open), len(sent.open)) && s.open[left] == sent.open[left] {
		left++
	}
	s.cookies = sent.behind[left]
	s.store(ctx)
	setCookiesIn(&ctx.Response.Header, s.cookies)
}

// PutOnAgain is for a middleware that has put the header of the response back to what it was with the State since. It repeats the
// steps of the way back to there, in which its cookies get the layers from behind that.
func PutOnAgain(ctx *fasthttp.RequestCtx, since *State) error {
	if since == nil {
		since = new(State)
	}
	s, again, header := copyOf(ctx), *since, &ctx.Response.Header
	var steps []*step
	for at := s.last; at != nil && at != since.last; at = at.before {
		steps = append(steps, at)
	}
	var err error
	for _, at := range slices.Backward(steps) {
		again.round = at.round
		if at.layer == nil {
			again.settle(header)
		} else {
			err = errors.Join(err, again.putOn(at.layer, header, cookiesIn(header)))
		}
	}
	s.cookies = again.cookies
	s.store(ctx)
	return err
}

// InFront returns the number of the layers in front of ctx. In an app that has just been given ctx, these are the ones of
// another app.
func InFront(ctx *fasthttp.RequestCtx) int {
	if s := Of(ctx); s != nil {
		return len(s.round)
	}
	return 0
}

// Round is a way of a request through the middleware that Ctx.RestartRouting has left for another one.
type Round struct {
	state   *State
	cookies string // of the request, for setCookies
}

// BeginRound begins a new round, in which the request has only the first of its layers in front of it yet, as many as inFront
// says, and returns the one before. Its cookies stay without the layers that are off until it comes to a Codec: the handler of
// a route that has none may count on that, though it would get them encrypted of a request of its own.
func BeginRound(ctx *fasthttp.RequestCtx, inFront int) Round {
	s := Of(ctx)
	if s == nil {
		return Round{}
	}
	after := *s
	after.settle(&ctx.Response.Header)
	inFront = min(inFront, len(s.round))
	after.round, after.isRestarted = s.round[:inFront], true
	after.store(ctx)
	return Round{state: s, cookies: cookiesOf(&ctx.Request.Header)}
}

// BeginAgain begins a new round behind the layers in front of ctx, as BeginRound does, and at once puts the others back on the
// cookies of the request.
func BeginAgain(ctx *fasthttp.RequestCtx) {
	BeginRound(ctx, InFront(ctx))
	s := copyOf(ctx)
	s.putBack(&ctx.Request.Header, len(s.round))
	s.store(ctx)
}

// EndRound goes on with the round before. The cookies of the request are what they were then.
func EndRound(ctx *fasthttp.RequestCtx, before Round) {
	s := Of(ctx)
	if s == nil {
		return
	}
	inner, after, header := *s, new(State), &ctx.Request.Header
	inner.settle(&ctx.Response.Header)
	if before.state == nil { // no layer was off then
		inner.putBack(header, 0)
	} else {
		*after = *before.state
		if !slices.Equal(inner.off, after.off) {
			setCookies(header, before.cookies)
		}
	}
	after.cookies, after.last = inner.cookies, inner.last
	after.store(ctx)
}

// settle notes which layers the cookies that were set in this round have yet to get, before it goes on with others.
func (s *State) settle(header *fasthttp.ResponseHeader) {
	if len(s.round) == 0 {
		return
	}
	cookies := cookiesIn(header)
	for i := range cookies {
		s.know(&cookies[i])
	}
	s.cookies, s.last = cookies, &step{before: s.last, round: s.round}
}

// cookiesIn returns the cookies of a response, for know to complete.
func cookiesIn(header *fasthttp.ResponseHeader) []cookie {
	var cookies []cookie
	for _, line := range header.Cookies() {
		cookies = append(cookies, cookie{line: string(line)})
	}
	return cookies
}

func setCookiesIn(header *fasthttp.ResponseHeader, cookies []cookie) {
	header.DelAllCookies()
	for i := range cookies {
		header.Add(fasthttp.HeaderSetCookie, cookies[i].line)
	}
}

// receivedCookies is cookiesOf for cookies that are as they have arrived. It mostly returns a view of the field.
func receivedCookies(header *fasthttp.RequestHeader) string {
	if fields := header.PeekAll(fasthttp.HeaderCookie); len(fields) == 1 && !header.NormalizingDisabled() {
		return utils.UnsafeString(fields[0])
	}
	return cookiesOf(header)
}

// cookiesOf returns the cookies of a request for setCookies: a line for each name and each value. From the field, fasthttp
// would not read those again whose value holds a quote, as one that was encrypted can.
func cookiesOf(header *fasthttp.RequestHeader) string {
	var lines []byte
	for name, value := range header.Cookies() {
		lines = append(append(append(append(lines, name...), '\n'), value...), '\n')
	}
	return utils.UnsafeString(lines)
}

func setCookies(header *fasthttp.RequestHeader, cookies string) {
	fieldname.Detach(header) // a value read so far keeps its bytes
	header.DelAllCookies()
	if cookies != "" && !strings.HasSuffix(cookies, "\n") {
		header.Set(fasthttp.HeaderCookie, cookies)
		return
	}
	seen := map[string]bool{}
	for cookies != "" {
		var name, value string
		name, cookies, _ = strings.Cut(cookies, "\n")
		value, cookies, _ = strings.Cut(cookies, "\n")
		if seen[name] { // SetCookie would replace the one before
			header.Add(fasthttp.HeaderCookie, name+"="+value)
			continue
		}
		seen[name] = true
		header.SetCookie(name, value)
	}
}
