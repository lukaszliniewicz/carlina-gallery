package sourceversion

import (
	"testing"
	"time"
)

func TestNormalizeAndEqualModifiedAt(t *testing.T) {
	t.Parallel()

	instant := time.Date(2024, time.February, 29, 23, 59, 59, 123_000_000, time.FixedZone("source", 2*60*60))
	equalUTC := instant.UTC()
	different := equalUTC.Add(time.Nanosecond)

	normalized := NormalizeModifiedAt(&instant)
	if normalized == nil || normalized == &instant || normalized.Location() != time.UTC || !normalized.Equal(equalUTC) {
		t.Fatalf("NormalizeModifiedAt() = %v; want detached UTC %v", normalized, equalUTC)
	}
	if !EqualModifiedAt(&instant, &equalUTC) {
		t.Fatal("EqualModifiedAt(equal instants) = false; want true")
	}
	if EqualModifiedAt(&instant, &different) {
		t.Fatal("EqualModifiedAt(different precision) = true; want false")
	}
	if !EqualModifiedAt(nil, nil) {
		t.Fatal("EqualModifiedAt(nil, nil) = false; want true")
	}
	if EqualModifiedAt(&instant, nil) || EqualModifiedAt(nil, &instant) {
		t.Fatal("EqualModifiedAt(absence/presence disagreement) = true; want false")
	}
}
