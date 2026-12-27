package jobs

import (
	"testing"
	"time"
)

func TestValidateDeferralDelayBounds(t *testing.T) {
	for _, delay := range []time.Duration{time.Millisecond, 24 * time.Hour} {
		if err := validateDeferralDelay(delay); err != nil {
			t.Errorf("validateDeferralDelay(%s) error = %v", delay, err)
		}
	}
	for _, delay := range []time.Duration{0, -time.Nanosecond, time.Microsecond, 24*time.Hour + time.Nanosecond} {
		if err := validateDeferralDelay(delay); err == nil {
			t.Errorf("validateDeferralDelay(%s) error = nil", delay)
		}
	}
}
