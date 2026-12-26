// Package nexthook lets a middleware that runs other handlers as part of the chain take over their c.Next().
//
// middleware/combine needs that to find out whether a handler let the request through. A handler does so by calling
// c.Next(), and neither what it returns nor what it writes tells whether it did. Wrapping the Ctx would not work:
// c.Status(200) returns the context inside the wrapper, so c.Status(200).Next() would skip the rest of the group and
// run the handler behind it. The hook is part of the context itself, where every c.Next() ends up.
//
// The same middleware undoes the changes of a handler that refused the request. Some of them are only known to the
// context, so this package gives access to those as well.
//
// Only package fiber can reach that part of a context, and importing fiber here would create a cycle, so fiber installs
// the accessor, as it installs the reader of clientip.
package nexthook

import (
	"sync"
)

// Hook is what c.Next() runs instead of the next handler while the hook is installed.
type Hook interface {
	Next() error
}

// Ctx is the part of a fiber.Ctx that a middleware needs to run other handlers, and that the API of fiber.Ctx does not
// offer.
type Ctx interface {
	// Is reports whether c is the context itself, as the router hands it to a handler. A wrapper around it is not, nor
	// is a second context of the same type that a handler created, and the Next of either may not lead here.
	Is(c any) bool
	// Next calls the Next of the context itself. A custom context may have its own Next, which leads here.
	Next() error
	// Hook returns the hook that is installed, or nil.
	Hook() Hook
	// SetHook replaces the installed hook with hook, or removes it if hook is nil. No hook is installed while
	// c.RestartRouting() runs another route, since that route runs from its start.
	SetHook(hook Hook)
	// Resume installs hook again after handlers that ran without it have returned. abandons is what Abandons returned
	// before they ran. If the context was abandoned since, one of them may still be running on it, as after a timeout,
	// and the chain is wherever that handler got to. Resume then leaves the hook alone, calls Stop and returns false.
	Resume(hook Hook, abandons uint32) bool
	// Stop makes c.Next() and c.RestartRouting() return an error from then on, without running a handler.
	Stop()
	// Restarts returns how often c.RestartRouting() was called on this context, in this request and earlier ones.
	Restarts() int
	// Abandons returns the same count for c.Abandon(). Unlike c.IsAbandoned(), it shows whether the context was
	// abandoned after some point or already before it. Like c.Abandon(), it may be called on any goroutine.
	Abandons() uint32
	// Settings returns what handlers set on the context itself for the rest of the request: the variables of ViewBind,
	// the messages and the status of Redirect, and the options of Bind. It returns nil if they set nothing.
	Settings() any
	// RestoreSettings puts back the settings that Settings returned.
	RestoreSettings(settings any)
}

var (
	// access answers Of. Every caller holds a fiber.Ctx, so it has imported fiber, whose init has run by then.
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

// Of returns the Ctx of c, which must be a fiber.Ctx.
func Of(c any) Ctx {
	return access(c)
}
