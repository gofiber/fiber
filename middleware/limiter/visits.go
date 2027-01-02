package limiter

import (
	"hash/maphash"
	"slices"
	"sync"

	"github.com/valyala/fasthttp"
)

// visits lists the requests that are in a limiter, which they are as long as the handlers behind it run. With
// c.RestartRouting these can send a request there once more, and it is counted already then.
type visits [lockShards]struct {
	open []visit
	sync.Mutex
}

// visit is a request in a limiter.
type visit struct {
	id    uint64 // a hash of the request and its key
	limit int
}

func newVisit(ctx *fasthttp.RequestCtx, key string, limit int) visit {
	type request struct {
		ctx *fasthttp.RequestCtx
		key string
	}
	return visit{id: maphash.Comparable(keySeed, request{ctx: ctx, key: key}), limit: limit}
}

// enter adds v. It reports false if the request is there already, with the same key and a limit that is no higher.
func (l *visits) enter(v visit) bool {
	shard := &l[v.id&(lockShards-1)]
	shard.Lock()
	defer shard.Unlock()
	if slices.ContainsFunc(shard.open, func(open visit) bool { return open.id == v.id && open.limit <= v.limit }) {
		return false
	}
	shard.open = append(shard.open, v)
	return true
}

// leave removes v, which enter has added.
func (l *visits) leave(v visit) {
	shard := &l[v.id&(lockShards-1)]
	shard.Lock()
	defer shard.Unlock()
	last := len(shard.open) - 1
	shard.open[slices.Index(shard.open, v)] = shard.open[last]
	shard.open = shard.open[:last]
}
