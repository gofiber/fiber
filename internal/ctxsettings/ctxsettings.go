// Package ctxsettings saves and restores what handlers set on a fiber.Ctx itself for the rest of the request, such as
// the variables of c.ViewBind(). middleware/combine undoes these when a handler refuses the request.
//
// Only package fiber can reach the fields that hold them, and importing fiber here would create a cycle, so fiber
// installs the accessor, as it installs the reader of clientip.
package ctxsettings

import (
	"sync"
)

// Accessor reads and writes the settings of a fiber.Ctx.
type Accessor interface {
	// Save returns the settings of c: the variables of ViewBind, the messages and the status of Redirect, the options
	// of Bind, and the notes that tell which sub-app the next error or page belongs to. It returns nil if there are
	// none.
	Save(c any) any
	// Restore puts back the settings of c that Save returned.
	Restore(c, settings any)
	// IsParamOverridden reports whether the value of the route parameter name was set with OverrideParam.
	IsParamOverridden(c any, name string) bool
}

var (
	// accessor is set before the first request: whoever has a fiber.Ctx has imported fiber, whose init installs it.
	accessor Accessor
	// once makes "installed once, before main" true of the code rather than of a comment.
	once sync.Once
)

// SetAccessor installs the accessor. The first call wins, later calls and a nil accessor are ignored.
//
// Package fiber calls this from its init. Nothing else should call it.
func SetAccessor(a Accessor) {
	if a == nil {
		return
	}
	once.Do(func() { accessor = a })
}

// Save returns the settings of c, which must be a fiber.Ctx, or nil if there are none.
func Save(c any) any {
	return accessor.Save(c)
}

// IsParamOverridden reports whether the value of the route parameter name of c, a fiber.Ctx, was set with OverrideParam,
// and so is not text of the path, which may be escaped.
func IsParamOverridden(c any, name string) bool {
	return accessor != nil && accessor.IsParamOverridden(c, name) // the tests of a package can run without fiber
}

// Restore puts back the settings of c that Save returned.
func Restore(c, settings any) {
	accessor.Restore(c, settings)
}
