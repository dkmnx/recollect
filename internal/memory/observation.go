// observation.go — what counts as an observed date. A host clock that never
// set a timestamp reports the Unix epoch, which means "unknown", not a claim
// about when the knowledge was learned.

package memory

import "time"

// observationFloor is the first year a captured-on value can name. Values
// below it come from an unset clock rather than a real observation. Keep it
// in sync with PLAUSIBLE_TIME_MS in adapters/opencode/src/events.ts.
const observationFloor = 2000

// ValidObservation reports whether t can name a real observation date.
// Callers treat an invalid value as absent and fall back to the store clock.
func ValidObservation(t time.Time) bool {
	return !t.IsZero() && t.Year() >= observationFloor
}
