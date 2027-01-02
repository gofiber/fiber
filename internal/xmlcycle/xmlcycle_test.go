package xmlcycle

import (
	"encoding/xml"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type (
	// Self embeds a pointer to itself.
	Self struct {
		*Self
		Text string
	}
	// Ping and Pong embed each other.
	Ping struct{ *Pong }
	Pong struct{ *Ping }

	tree []tree
	// pointers leads to itself through nothing but pointers, which encoding/xml refuses by itself.
	pointers *pointers

	node struct {
		At     time.Time
		Parent *node
		Kids   []node
	}
	skipped struct {
		*skipped `xml:"-"` //nolint:unused // only its type matters
		Text     string
	}
	hides struct {
		top Self //nolint:unused // only its type matters
	}
	custom struct{ *custom }
	// customTop loses its method in a struct that embeds another type with one.
	customTop struct{ Top Self }
)

func (*custom) UnmarshalXML(d *xml.Decoder, _ xml.StartElement) error {
	return d.Skip() //nolint:wrapcheck // the error is xml's to return
}

func (*customTop) UnmarshalText([]byte) error { return nil }

func Test_Check(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		v      any
		cyclic bool
	}{
		"nil":                        {},
		"scalar":                     {v: 1},
		"embeds itself":              {v: new(Self), cyclic: true},
		"embeds itself in two steps": {v: Ping{}, cyclic: true},
		"in a field":                 {v: new(struct{ Top Self }), cyclic: true},
		"in a slice":                 {v: new([]*Self), cyclic: true},
		"in a struct in a slice":     {v: new(struct{ All []struct{ Top *Self } }), cyclic: true},
		"in an embedded struct":      {v: new(struct{ Pong }), cyclic: true},
		"slice of itself":            {v: new(tree), cyclic: true},
		"slice of itself in a field": {v: new(struct{ Tree tree }), cyclic: true},
		"below an embedded type whose method is hidden": {v: new(struct {
			customTop
			time.Time
		}), cyclic: true},
		"named field":             {v: new(node)},
		"skipped by its tag":      {v: new(skipped)},
		"hidden field":            {v: new(hides)},
		"codes itself":            {v: new(custom)},
		"slice that codes itself": {v: new([]custom)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for range 2 { // the second answer comes from the cache
				err := Check(tc.v)
				if !tc.cyclic {
					require.NoError(t, err)
					continue
				}
				var unsupported *xml.UnsupportedTypeError
				require.ErrorAs(t, err, &unsupported)
			}
		})
	}
	// What the check lets through ends in encoding/xml as well.
	for _, v := range []any{new(node), new(skipped), new(custom), new([]custom), new(hides)} {
		require.NoError(t, xml.Unmarshal([]byte("<a><Kids/></a>"), v))
	}
	require.NotPanics(t, func() { _ = Check(new(pointers)) }) //nolint:errcheck // it only has to return
}
