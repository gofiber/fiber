package limiter

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func Test_item_hitBucket(t *testing.T) {
	t.Parallel()
	e := &item{currHits: 3, prevHits: 7}

	// Current window.
	require.Equal(t, &e.currHits, e.hitBucket(100, 50, 60))

	// Previous window.
	require.Equal(t, &e.prevHits, e.hitBucket(100, 130, 60))

	// Aged out.
	require.Nil(t, e.hitBucket(100, 200, 60))
}

func Test_item_refusalBucket(t *testing.T) {
	t.Parallel()
	e := &item{currHits: 3, prevHits: 7, exp: 100}

	// Current window.
	require.Equal(t, &e.currHits, e.refusalBucket(100, 50, 60))

	// Previous window, once rotation has moved the entry on a window.
	e.exp = 160
	require.Equal(t, &e.prevHits, e.refusalBucket(100, 130, 60))

	// Aged out.
	require.Nil(t, e.refusalBucket(100, 200, 60))

	// A later window of the same key in the same bucket position is not this hit's bucket.
	e.exp = 190
	require.Nil(t, e.refusalBucket(100, 130, 60))
	e.exp = 130
	require.Nil(t, e.refusalBucket(100, 50, 60))
}

func Test_item_rotateSliding(t *testing.T) {
	t.Parallel()
	// Fresh entry.
	e := &item{}
	require.Equal(t, uint64(10), e.rotateSliding(100, 10))
	require.Equal(t, uint64(110), e.exp)

	// Ended within a window: hits carry over.
	e = &item{currHits: 4, exp: 100}
	e.rotateSliding(105, 10)
	require.Equal(t, 4, e.prevHits)
	require.Equal(t, 0, e.currHits)
	require.Equal(t, uint64(110), e.exp)

	// Ended a window ago: reset.
	e = &item{currHits: 4, prevHits: 9, exp: 100}
	e.rotateSliding(200, 10)
	require.Equal(t, 0, e.prevHits)
	require.Equal(t, 0, e.currHits)
	require.Equal(t, uint64(210), e.exp)
}

func Test_item_rotateFixed(t *testing.T) {
	t.Parallel()
	// Fresh entry.
	e := &item{}
	e.rotateFixed(100, 10)
	require.Equal(t, uint64(110), e.exp)
	require.Equal(t, 0, e.currHits)

	// Open window.
	e = &item{currHits: 4, exp: 110}
	e.rotateFixed(109, 10)
	require.Equal(t, 4, e.currHits)
	require.Equal(t, uint64(110), e.exp)

	// Ended window.
	e = &item{currHits: 4, exp: 110}
	e.rotateFixed(110, 10)
	require.Equal(t, 0, e.currHits)
	require.Equal(t, uint64(120), e.exp)
}

func Test_item_rate(t *testing.T) {
	t.Parallel()
	e := &item{prevHits: 4, currHits: 2}

	// Weights 1, 1/2, 1/10 (rounded up) and 0.
	require.Equal(t, 6, e.rate(10, 10))
	require.Equal(t, 4, e.rate(5, 10))
	require.Equal(t, 3, e.rate(1, 10))
	require.Equal(t, 2, e.rate(0, 10))

	// Capped at the whole previous window.
	require.Equal(t, 6, e.rate(45, 10))
}

// admits reports whether a request at ts would be admitted, as SlidingWindow judges it. It counts the request on a
// copy of the entry.
func (e *item) admits(ts, windowSec uint64, limit int) bool {
	next := *e
	resetInSec := next.rotateSliding(ts, windowSec)
	next.currHits++
	return next.rate(resetInSec, windowSec) <= limit
}

// Test_item_retryAfter checks the wait a refused request is told against the limiter itself, for every entry a
// small limit and window can leave behind: a request sent that many seconds on is admitted, one sent a second
// sooner is not, and none sent later is refused.
func Test_item_retryAfter(t *testing.T) {
	t.Parallel()
	const ts = 1_700_000_000
	checked := 0
	for windowSec := uint64(1); windowSec <= 12; windowSec++ {
		for limit := 1; limit <= 6; limit++ {
			// Every pair of counts up to past twice the limit: prevHits from 0, currHits from 1.
			for counts := range (2*limit + 3) * (2*limit + 2) {
				prevHits, currHits := counts/(2*limit+2), 1+counts%(2*limit+2)
				// A window opened for a longer expiration than the request's has more than windowSec left.
				for resetInSec := uint64(1); resetInSec <= windowSec+2; resetInSec++ {
					e := item{currHits: currHits, prevHits: prevHits, exp: ts + resetInSec}
					if e.rate(resetInSec, windowSec) <= limit {
						continue // the request that left this entry was admitted
					}
					checked++
					left := e
					wait := e.retryAfter(ts, windowSec, limit)
					require.Equal(t, left, e, "the entry is left as it was")
					// Up to a second past the end of the window after the open one, when the entry is forgotten.
					for after := uint64(1); after <= resetInSec+windowSec+1; after++ {
						require.Equal(t, after >= wait, e.admits(ts+after, windowSec, limit),
							"%+v window %d limit %d: %d seconds on, told %d", e, windowSec, limit, after, wait)
					}
				}
			}
		}
	}
	require.Positive(t, checked)

	// A limit below one admits nothing: the wait is the end of the window after the open one.
	require.Equal(t, uint64(13), (&item{currHits: 1, exp: ts + 3}).retryAfter(ts, 10, -1))
}

// Test_item_retryAfter_LargeCounts is the same check where the weights are rounded: windows of up to a month and
// counts in the millions, drawn from a fixed seed. The wait is still the first second that admits.
func Test_item_retryAfter_LargeCounts(t *testing.T) {
	t.Parallel()
	const ts = 1_700_000_000
	rnd := rand.New(rand.NewPCG(1, 2))
	checked := 0
	for range 200_000 {
		windowSec := 1 + rnd.Uint64N(30*24*3600)
		limit := 1 + rnd.IntN(5_000_000)
		// Hits around the limit, where the weight decides, and far beyond it.
		prevHits, currHits := rnd.IntN(2*limit+2), 1+rnd.IntN(2*limit+2)
		if rnd.IntN(4) == 0 {
			currHits = 1 + rnd.IntN(64*limit)
		}
		resetInSec := 1 + rnd.Uint64N(windowSec)
		e := item{currHits: currHits, prevHits: prevHits, exp: ts + resetInSec}
		if e.rate(resetInSec, windowSec) <= limit {
			continue
		}
		checked++
		wait := e.retryAfter(ts, windowSec, limit)
		passes, sooner := e.admits(ts+wait, windowSec, limit), wait > 1 && e.admits(ts+wait-1, windowSec, limit)
		require.True(t, passes && !sooner, "%+v window %d limit %d: told to wait %d", e, windowSec, limit, wait)
	}
	require.Greater(t, checked, 10_000)
}

func Test_item_ttl(t *testing.T) {
	t.Parallel()
	// Until the window ends.
	require.Equal(t, 59*time.Second, (&item{exp: 60}).ttl(1))

	// At least a second.
	require.Equal(t, time.Second, (&item{exp: 60}).ttl(60))
	require.Equal(t, time.Second, (&item{exp: 60}).ttl(100))
}
