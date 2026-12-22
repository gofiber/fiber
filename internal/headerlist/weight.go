package headerlist

import (
	"github.com/valyala/fasthttp"
)

// Weight returns the weight that the value of a "q" parameter gives its list
// element (RFC 9110 Section 12.4.2), from 0 to 1.
//
// A number that breaks the qvalue grammar still counts for what it says, so
// "0.0000" stays a refusal, but for no more than 1: "5" must not outrank an
// element the client accepts in full. What is no number at all counts as 1, as
// a weight left out does.
func Weight(value []byte) float64 {
	if q, err := fasthttp.ParseQvalue(value); err == nil {
		return q
	}
	if q, err := fasthttp.ParseUfloat(value); err == nil {
		return min(q, 1)
	}
	return 1
}
