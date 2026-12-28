package extractors

import (
	"testing"
)

// FuzzIsValidToken68 holds isValidToken68 to the reference, on whatever the
// fuzzer can think of.
func FuzzIsValidToken68(f *testing.F) {
	for _, seed := range token68Samples {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, token string) {
		if isValidToken68(token) != isValidToken68Reference(token) {
			t.Fatalf("isValidToken68 and the reference disagree on %q", token)
		}
	})
}
