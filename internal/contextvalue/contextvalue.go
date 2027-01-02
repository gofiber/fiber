package contextvalue

import (
	"context"
	"reflect"
	"unsafe"

	"github.com/valyala/fasthttp"
)

type fiberLocalContext interface {
	Locals(key any, value ...any) any
}

type userValueContext interface {
	UserValue(key any) any
}

type valueContext interface {
	Value(key any) any
}

// Value retrieves a value stored under key from supported context types
// (fiber.Ctx, fiber.CustomCtx, context.Context, and *fasthttp.RequestCtx).
func Value[T any](ctx, key any) (T, bool) {
	// Prefer Value-style lookups before Locals/UserValue when a context exposes
	// multiple accessors so Fiber contexts follow context.Value semantics.
	switch typed := ctx.(type) {
	case *fasthttp.RequestCtx:
		val, ok := typed.Value(key).(T) // UserValue would read without a lock
		return val, ok
	case context.Context:
		val, ok := typed.Value(key).(T)
		return val, ok
	case valueContext:
		val, ok := typed.Value(key).(T)
		return val, ok
	case fiberLocalContext:
		val, ok := typed.Locals(key).(T)
		return val, ok
	case userValueContext:
		val, ok := typed.UserValue(key).(T)
		return val, ok
	default:
		var zero T
		return zero, false
	}
}

// IsKey reports whether a user value stored under key is found under it again: key is nil, or it can be compared and
// equals itself, which a NaN does not.
func IsKey(key any) bool {
	if key == nil {
		return true
	}
	t := reflect.TypeOf(key)
	if !t.Comparable() {
		return false
	}
	// A struct or an array can still hold an interface whose value cannot be compared. Value.Comparable finds that out,
	// but it allocates, so it is only asked where that is possible.
	kind := t.Kind()
	if (kind == reflect.Struct || kind == reflect.Array) && t.Size() > 0 && !reflect.ValueOf(key).Comparable() {
		return false
	}
	return key == key //nolint:gocritic,revive // a NaN does not equal itself
}

// Same reports whether a and b are one and the same value. It compares the two words of the interfaces: the type, and
// the pointer to the value. Values that only equal each other may not be the same. Unlike ==, it does not panic for a
// type that cannot be compared.
func Same(a, b any) bool {
	return words(a) == words(b)
}

// words returns the two words of an interface.
func words(v any) [2]uintptr {
	return *(*[2]uintptr)(unsafe.Pointer(&v)) //nolint:gosec // G103: only read, see Same
}
