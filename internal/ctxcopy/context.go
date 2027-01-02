package ctxcopy

import (
	"context"
)

// Context is the context of a request for a copy of it, without the values that the copy leaves out.
type Context struct{ context.Context } //nolint:containedctx // it is that context

// Value returns nil for a value that Omits reports.
func (c Context) Value(key any) any {
	if value := c.Context.Value(key); !Omits(value) {
		return value
	}
	return nil
}
