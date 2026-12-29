// Package bufpool pools the buffers that log lines and response bodies are built in.
package bufpool

import (
	"sync"
)

// Log lines and pages do not share a pool, because the logger keeps its buffer while it writes the line. With a slow
// output, one buffer per request is in use at the same time, and in a shared pool each of them would grow to the size
// of a page sooner or later.
var (
	// Logs holds the buffers for log lines.
	Logs = Pool{maxCap: 64 << 10}
	// Pages holds the buffers for rendered pages and other response bodies.
	Pages = Pool{maxCap: 1 << 20}
)

// Pool is a pool of buffers. It drops buffers with more than maxCap bytes of capacity, since a pool of any size would
// otherwise keep the memory of the largest one ever used (https://go.dev/issue/23199).
type Pool struct {
	pool   sync.Pool
	maxCap int
}

// Get returns an empty buffer.
func (p *Pool) Get() *Buffer {
	if b, ok := p.pool.Get().(*Buffer); ok {
		return b
	}
	return &Buffer{}
}

// Put returns b to the pool. Neither b nor its bytes may be used afterwards.
func (p *Pool) Put(b *Buffer) {
	if cap(b.B) > p.maxCap {
		return
	}
	b.Reset()
	p.pool.Put(b)
}
