// Package routematch matches the path a request has now against the route that runs, for middleware/static: a handler in
// front of it can have changed the path.
//
// Only package fiber can reach the compiled route, with the custom constraints and the RegexHandler of the app it was
// registered on, and importing fiber here would create a cycle, so fiber installs the matcher, as in ctxsettings.
package routematch

import (
	"sync"
)

var (
	// lastParam is set before the first request: whoever has a fiber.Ctx has imported fiber, whose init installs it.
	lastParam func(c any) (string, bool)
	// once makes "installed once, before main" true of the code rather than of a comment.
	once sync.Once
)

// SetLastParam installs the function LastParam answers with. The first call wins, later calls and nil are ignored.
//
// Package fiber calls this from its init. Nothing else should call it.
func SetLastParam(fn func(c any) (string, bool)) {
	if fn == nil {
		return
	}
	once.Do(func() { lastParam = fn })
}

// LastParam returns what the last parameter of the running route takes from the path that c, a fiber.Ctx, has now, and
// whether the path still matches the route. It leaves c.Params as it is.
func LastParam(c any) (string, bool) {
	return lastParam(c)
}
