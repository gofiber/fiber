package combine

import (
	"slices"
	"sync/atomic"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/requestwatch"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
)

// member is the context that the handlers of a group get. It wraps the one that the group got, so that c.Next() leads
// into the group instead of past it. It is part of the run of the group, which has that Next.
//
// Without the other methods here, a handler could get to the context inside: c.Status(200).Next() would skip the rest
// of the group. If fiber.Ctx gets another method of that kind, Test_Next fails until it is covered here too.
//
// A run is not reused for another request. A handler can store its context for one that runs after the group, and that
// one would find somebody else's request there.
type member struct {
	fiber.Ctx                    // what the group got
	run              fiber.Ctx   // what this is a part of
	res              memberRes   // what Res returns
	abandoned        atomic.Bool // whether a handler of the group called Abandon
	abandonedInFront bool        // whether the context was abandoned before the group got it
	answeredInFront  bool        // whether a timeout had answered the request before that
	restarted        bool        // whether a handler of the group called RestartRouting
	ended            bool        // whether a handler of the group called End
}

// wrap makes m, a part of run, the context that wraps c.
func (m *member) wrap(c, run fiber.Ctx) {
	m.Ctx, m.run = c, run
	m.abandonedInFront = c.IsAbandoned()
	m.answeredInFront = m.abandonedInFront && timeoutAnswers(c)
}

// errGivenUp is what c.Next() returns in a group once the request was given up on, and then the client already has its
// answer.
var errGivenUp = fiber.ErrServiceUnavailable

// givenUp reports whether the context was abandoned while the group ran, as timeout.New does when it stops waiting for
// a handler. That handler still runs, so whatever returns in the meantime has to leave the run alone.
//
// A context that was abandoned in front of the group does not count, since the request went on after that.
func (m *member) givenUp() bool {
	if !m.abandonedInFront {
		return m.IsAbandoned()
	}
	return m.abandoned.Load() || m.timedOut()
}

// timedOut reports whether a timeout answered the request while the group ran. If it did so in front of the group, a
// handler there went on with the request, for example with an error page, and the group decides about that as usual.
func (m *member) timedOut() bool {
	return !m.answeredInFront && timeoutAnswers(m.Ctx)
}

// timeoutAnswers reports whether fasthttp was given an answer to send in place of the response, as after a timeout.
func timeoutAnswers(c fiber.Ctx) bool {
	// A timeout.New in front answers on another goroutine, possibly right now, and holds this mutex while it does.
	if answer, ok := c.Locals(wiretarget.TimeoutAnswerKey).(*wiretarget.TimeoutAnswer); ok {
		if !answer.Mu.TryLock() {
			return true
		}
		defer answer.Mu.Unlock()
	}
	return c.RequestCtx().LastTimeoutErrorResponse() != nil
}

// Abandon keeps the call in mind, since IsAbandoned does not tell whether it came before the group.
func (m *member) Abandon() {
	m.abandoned.Store(true)
	m.Ctx.Abandon()
}

// RestartRouting keeps the call in mind, since its result is the answer.
func (m *member) RestartRouting() error {
	if m.givenUp() {
		return errGivenUp
	}
	m.restarted = true
	return m.Ctx.RestartRouting()
}

// End keeps the call in mind, since the client has its answer after that.
func (m *member) End() error {
	m.ended = true
	return m.Ctx.End()
}

// Status sets the status like that of the context inside.
func (m *member) Status(status int) fiber.Ctx {
	m.Ctx.Status(status)
	return m.run
}

// Type sets the Content-Type like that of the context inside.
func (m *member) Type(extension string, charset ...string) fiber.Ctx {
	m.Ctx.Type(extension, charset...)
	return m.run
}

// Format picks one of handlers like that of the context inside.
func (m *member) Format(handlers ...fiber.ResFmt) error {
	return m.Ctx.Format(m.formats(handlers)...)
}

// formats returns a copy of handlers that call each one with the context of the group.
func (m *member) formats(handlers []fiber.ResFmt) []fiber.ResFmt {
	handlers = slices.Clone(handlers)
	for i := range handlers {
		if handler := handlers[i].Handler; handler != nil { // Format returns an error for a missing one
			handlers[i].Handler = func(fiber.Ctx) error { return handler(m.run) }
		}
	}
	return handlers
}

// Res returns the response part of the context.
func (m *member) Res() fiber.Res {
	m.res = memberRes{Res: m.Ctx.Res(), m: m}
	return &m.res
}

// Wrapped returns the context inside, so that openapi.Learn sees what handlers read with functions like fiber.Query.
func (m *member) Wrapped(requestwatch.Token) fiber.Ctx { return m.Ctx }

// memberRes is the Res of a member.
type memberRes struct {
	fiber.Res
	m *member
}

// Status sets the status.
func (r *memberRes) Status(status int) fiber.Ctx {
	r.Res.Status(status)
	return r.m.run
}

// Type sets the Content-Type.
func (r *memberRes) Type(extension string, charset ...string) fiber.Ctx {
	r.Res.Type(extension, charset...)
	return r.m.run
}

// Format picks one of handlers.
func (r *memberRes) Format(handlers ...fiber.ResFmt) error {
	return r.Res.Format(r.m.formats(handlers)...)
}

// End closes the connection after the response.
func (r *memberRes) End() error {
	r.m.ended = true
	return r.Res.End()
}
