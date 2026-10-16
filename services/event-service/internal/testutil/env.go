package testutil

import "os"

// Missing returns the first of names the environment does not set, or "".
//
// A suite that needs a dependency it cannot open itself asks this before it asks
// for anything else, so a host without one skips on the name of the variable
// that is absent rather than on whatever the first call against a missing
// dependency happens to fail with.
//
// What an absent name means is the caller's: it may skip, and it is the caller
// that says what the run needed the variable for. The smoke package records the
// name instead, because it boots one service for two tiers and a skip taken
// there would take the tier that could still have run.
func Missing(names ...string) string {
	for _, name := range names {
		if os.Getenv(name) == "" {
			return name
		}
	}
	return ""
}
