package requesthold

import (
	"io"
	"slices"

	"github.com/gofiber/fiber/v3/internal/contextvalue"
	"github.com/valyala/fasthttp"
)

type lentKey struct{}

// CombineKeeps makes middleware/combine leave the lent as it is, as holdKey does. It may list values that are gone.
func (lentKey) CombineKeeps() {}

// lent lists what Lend has stored on a request.
type lent struct {
	ctx   *fasthttp.RequestCtx
	loans []loan
}

// loan is a user value that Lend has stored, and the one of the request that it has replaced.
type loan struct{ key, value, own any }

// CtxCopyOmits leaves it out of a copy of the request (see fiber.CopyCtx), which closes none of its values.
func (*lent) CtxCopyOmits() bool { return true }

// Lend stores value as a user value of ctx, which does not close it: others own it, and may use it for more than the request.
// fasthttp closes each user value that is an io.Closer as it resets the request, and still does so with one that value replaces.
func Lend(ctx *fasthttp.RequestCtx, key, value any) {
	own := ctx.Value(key)
	ctx.SetUserValue(key, value)
	_, closesValue := value.(io.Closer)
	if _, closesOwn := own.(io.Closer); (!closesValue && !closesOwn) || contextvalue.Same(own, value) {
		return
	}
	l := lentOf(ctx)
	if l == nil {
		l = &lent{ctx: ctx}
		ctx.SetUserValue(lentKey{}, l)
		place := 0
		if first, _ := userValueAt(ctx, 0); first == (holdKey{}) {
			place = 1
		}
		moveLast(ctx, lentKey{}, place)
	}
	l.loans = append(l.loans, loan{key: key, value: value, own: own})
}

// lentOf returns what Lend has stored on ctx, or nil. It does not go by the list of another request whose user values were copied, as
// OnTimeout of timeout.New has them.
func lentOf(ctx *fasthttp.RequestCtx) *lent {
	l, ok := ctx.Value(lentKey{}).(*lent)
	if !ok || l.ctx != ctx {
		return nil
	}
	return l
}

// IsLent reports whether Lend has stored value under key, or one that is equal to it, as fasthttp compares them.
func IsLent(ctx *fasthttp.RequestCtx, key, value any) bool {
	l := lentOf(ctx)
	return l != nil && slices.ContainsFunc(l.loans, func(lent loan) bool {
		return lent.key == key && contextvalue.Same(lent.value, value)
	})
}

// Close puts the request's own values back in place of those that are lent and still there. fasthttp calls it ahead of what it closes
// otherwise, see moveLast.
func (l *lent) Close() error {
	for _, lent := range slices.Backward(l.loans) {
		if contextvalue.Same(l.ctx.Value(lent.key), lent.value) {
			l.ctx.SetUserValue(lent.key, lent.own)
		}
	}
	l.loans = nil
	return nil
}

// Follow is called once the user values of another RequestCtx were copied to ctx, which closes them from now on.
func Follow(ctx *fasthttp.RequestCtx) {
	if l, ok := ctx.Value(lentKey{}).(*lent); ok {
		l.ctx = ctx
	}
}

// moveLast moves the user value of key, the last one of ctx, to place. fasthttp closes the user values of a request in their order: the
// hold comes first, and what lent takes off after it. The order lasts, since neither of them is removed: RemoveUserValue moves the last
// value into the slot of the one removed.
func moveLast(ctx *fasthttp.RequestCtx, key any, place int) {
	if at, value := userValueAt(ctx, place); at != key {
		ctx.RemoveUserValue(at)
		ctx.SetUserValue(at, value)
	}
}

// userValueAt returns the user value of ctx at place, with its key, which are nil if there are fewer.
func userValueAt(ctx *fasthttp.RequestCtx, place int) (key, value any) { //nolint:nonamedreturns // gocritic unnamedResult prefers naming the two
	ctx.VisitUserValuesAll(func(k, v any) {
		if place == 0 {
			key, value = k, v
		}
		place--
	})
	return key, value
}
