package catalog

import (
	"errors"
	"testing"
	"time"
)

func TestDerivativePreparationMeasurementsGateFixedWindowAndConcurrency(t *testing.T) {
	now := time.Date(2026, time.August, 22, 12, 0, 0, 0, time.UTC)
	gate := newDerivativePreparationMeasurementsGate(6, 1, func() time.Time { return now })
	release, err := gate.acquire("user-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = gate.acquire("user-b"); err == nil {
		t.Fatal("second concurrent request was admitted")
	} else {
		assertDerivativePreparationMeasurementsRetry(t, err, 1)
	}
	release()

	gate = newDerivativePreparationMeasurementsGate(6, 1, func() time.Time { return now })
	for attempt := 0; attempt < 6; attempt++ {
		release, acquireErr := gate.acquire("user-a")
		if acquireErr != nil {
			t.Fatalf("attempt %d unexpectedly rejected: %v", attempt+1, acquireErr)
		}
		release()
	}
	if _, err = gate.acquire("user-a"); err == nil {
		t.Fatal("seventh request in a fixed minute was admitted")
	} else {
		assertDerivativePreparationMeasurementsRetry(t, err, 60)
	}
	now = now.Add(derivativePreparationMeasurementsAdmissionWindowDuration)
	release, err = gate.acquire("user-a")
	if err != nil {
		t.Fatalf("new fixed window was not admitted: %v", err)
	}
	release()
}

func assertDerivativePreparationMeasurementsRetry(t *testing.T, err error, want int64) {
	t.Helper()
	if !errors.Is(err, ErrDerivativePreparationMeasurementsRateLimited) {
		t.Fatalf("error=%v, want rate-limit sentinel", err)
	}
	var limited *DerivativePreparationMeasurementsRateLimitError
	if !errors.As(err, &limited) || limited.RetryAfterSeconds != want {
		t.Fatalf("rate-limit error=%+v, want retry after %d", limited, want)
	}
}
