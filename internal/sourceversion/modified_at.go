// Package sourceversion preserves the exact, provider-revalidated source
// object witnesses that may cross the source-to-catalog boundary.
package sourceversion

import "time"

// NormalizeModifiedAt returns a detached UTC instant with no monotonic clock
// reading. It deliberately preserves the provider-reported precision: source
// version equality must not silently coarsen a witness.
func NormalizeModifiedAt(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	normalized := value.Round(0).UTC()
	return &normalized
}

// EqualModifiedAt compares two nullable source-version witnesses after their
// canonical normalization. A missing witness is equal only to another missing
// witness; absence/presence disagreement is a version mismatch.
func EqualModifiedAt(left, right *time.Time) bool {
	normalizedLeft := NormalizeModifiedAt(left)
	normalizedRight := NormalizeModifiedAt(right)
	if normalizedLeft == nil || normalizedRight == nil {
		return normalizedLeft == nil && normalizedRight == nil
	}
	return normalizedLeft.Equal(*normalizedRight)
}
