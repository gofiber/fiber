package headerlist

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_Weight(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]float64{
		// The grammar of RFC 9110 Section 12.4.2.
		"0": 0, "0.": 0, "0.000": 0, "0.5": 0.5, "0.125": 0.125, "1": 1, "1.000": 1,
		// Not a qvalue, but a number: read as one, and held to 1.
		".5": 0.5, "0.0000": 0, "0.1234": 0.1234, "1.001": 1, "1.5": 1, "5": 1, "1000": 1,
		// No number at all, as a weight left out.
		"": 1, "bogus": 1, "-1": 1, "NaN": 1, "Inf": 1, "0.5x": 1,
	} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			require.InDelta(t, want, Weight([]byte(value)), 1e-9)
		})
	}
}
