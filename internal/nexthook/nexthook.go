// Package nexthook lets a middleware take over c.Next(), for one that runs other handlers as a part of the chain.
//
// A handler lets its request through by calling c.Next(). What it returns and what it writes do not tell whether it
// did, so middleware/combine, which lets a request through when one of its handlers does, or when all of them do, has
// to be what that call runs. A Ctx wrapped around the handlers' own cannot be: c.Status(200) returns the context
// inside the wrapper, so c.Status(200).Next() would run the handler behind the group and skip the rest of the group.
// The hook is part of the context itself, where every c.Next() ends up. The same middleware undoes what a handler that
// refused the request changed, some of which only the context knows too.
//
// Only package fiber can reach that part of a context, and importing fiber here would create a cycle, so fiber installs
// the accessor, as it installs the reader of clientip.
package nexthook

import (
	"sync"
)

// Hook is what c.Next() runs in place of the next handler while it is installed.
type Hook interface {
	Next() error
}

// Ctx is the part of a fiber.Ctx that a middleware needs to run other handlers and cannot reach through its API.
type Ctx interface {
	// Is reports whether c is the context itself, as the router hands it to a handler. One that a handler wrapped around
	// it, or made of the same type, is not, and may have a Next that does not lead here.
	Is(c any) bool
	// Next is the Next of the context itself. A custom context may have one of its own, which leads here.
	Next() error
	// Hook returns the hook that is installed, or nil.
	Hook() Hook
	// SetHook installs hook in place of the one that is installed, or takes that one off when hook is nil. While
	// c.RestartRouting() has another route run, none is installed: that route runs from its start.
	SetHook(hook Hook)
	// Resume is SetHook for when handlers that ran without hook have returned. abandons is the count from before them. If
	// the context was abandoned since, one of them may still run on it, as after a timeout. Resume then leaves the hook
	// alone, calls Stop and reports false: the chain is wherever that handler got to.
	Resume(hook Hook, abandons uint32) bool
	// Stop has c.Next() and c.RestartRouting() return an error from there on, rather than run a handler.
	Stop()
	// Restarts returns how often c.RestartRouting() was called on this context, for this request or one before it.
	Restarts() int
	// Abandons returns the same of c.Abandon(). Unlike c.IsAbandoned(), it tells a context that was abandoned since
	// some point from one that already was. It may be called on any goroutine, as c.Abandon() may.
	Abandons() uint32
	// Settings returns what handlers set on the context itself for the rest of the request: the variables of ViewBind,
	// and the messages, status and options that Redirect and Bind keep. It returns nil when there is nothing.
	Settings() any
	// RestoreSettings puts back what Settings returned.
	RestoreSettings(settings any)
}

var (
	// access answers Of. Every caller holds a fiber.Ctx and so has imported fiber, whose init is ordered before them.
	access = func(any) Ctx { return nil }
	// accessOnce makes "installed once, before main" true of the code rather than of a comment: without it any package
	// could decide which handlers every app runs, and could do it while requests are being served.
	accessOnce sync.Once
)

// SetAccessor installs the function Of answers with. The first call wins, later calls and a nil accessor are ignored.
//
// Package fiber calls this from its init. Nothing else should call it.
func SetAccessor(fn func(c any) Ctx) {
	if fn == nil {
		return
	}
	accessOnce.Do(func() { access = fn })
}

// Of returns that part of c, which must be a fiber.Ctx.
func Of(c any) Ctx {
	return access(c)
}
