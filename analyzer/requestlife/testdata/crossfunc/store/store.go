// Package store keeps what it is given, so the facts the analyzer exports for it reach its importers.
package store

var kept []string

// Keep stores s in a package-level slice.
func Keep(s string) { // want Keep:`leaks s through a package-level variable`
	kept = append(kept, s)
}

// Keeper keeps values behind an interface.
type Keeper struct{}

// Keep stores s in a package-level slice.
func (Keeper) Keep(s string) { // want Keep:`leaks s through a package-level variable`
	kept = append(kept, s)
}
