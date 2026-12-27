package catalog

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

func TestSourceInputMethodsRejectMalformedRequestsWithoutDatabase(t *testing.T) {
	ctx := context.Background()
	repository := &Repository{}
	validReservation := SourceInputReservation{
		InputID:            "11111111-1111-4111-8111-111111111111",
		StoreID:            "22222222-2222-4222-8222-222222222222",
		BackendKey:         "input.test",
		ProducerJobID:      "33333333-3333-4333-8333-333333333333",
		ProducerLeaseToken: "44444444-4444-4444-8444-444444444444",
		ProducerLeaseOwner: "producer",
		ReservedBytes:      12,
		ObjectKey:          "inputs/11111111-1111-4111-8111-111111111111/original",
		State:              SourceInputStaging,
	}
	validHold := SourceInputHold{
		HoldID:      "55555555-5555-4555-8555-555555555555",
		InputID:     validReservation.InputID,
		JobID:       "66666666-6666-4666-8666-666666666666",
		LeaseToken:  "77777777-7777-4777-8777-777777777777",
		LeaseOwner:  "consumer",
		Reservation: validReservation,
	}
	validClaim := SourceInputReclaim{
		InputID:      validReservation.InputID,
		ObjectKey:    validReservation.ObjectKey,
		BackendKey:   validReservation.BackendKey,
		ReclaimToken: "88888888-8888-4888-8888-888888888888",
	}

	checks := []struct {
		name string
		err  error
	}{
		{"invalid backend key", repository.ConfigureSourceInputBudget(ctx, "../private", 1, 1, 1)},
		{"zero byte limit", repository.ConfigureSourceInputBudget(ctx, "input.test", 0, 1, 1)},
		{"zero object limit", repository.ConfigureSourceInputBudget(ctx, "input.test", 1, 0, 1)},
		{"object limit too high", repository.ConfigureSourceInputBudget(ctx, "input.test", 1, 257, 1)},
		{"idle limit too low", repository.ConfigureSourceInputBudget(ctx, "input.test", 1, 1, 0)},
		{"idle limit too high", repository.ConfigureSourceInputBudget(ctx, "input.test", 1, 1, 601)},
		{"invalid reservation byte count", func() error {
			_, err := repository.ReserveSourceInput(ctx, jobs.Lease{}, "input.test", 0)
			return err
		}()},
		{"invalid reservation backend", func() error {
			_, err := repository.ReserveSourceInput(ctx, jobs.Lease{}, "input.test/../cache", 1)
			return err
		}()},
		{"invalid publication witness", repository.PublishSourceInputTx(ctx, nil, jobs.Lease{}, SourceInputReservation{}, "BAD", 1)},
		{"invalid hold input ID", func() error {
			_, err := repository.HoldSourceInputTx(ctx, nil, jobs.Lease{}, "not-a-uuid")
			return err
		}()},
		{"invalid hold witness", repository.ReleaseSourceInput(ctx, SourceInputHold{})},
		{"invalid reclaim limit", func() error {
			_, err := repository.ClaimSourceInputReclamation(ctx, "input.test", 0)
			return err
		}()},
		{"invalid reclamation witness", repository.CompleteSourceInputReclamation(ctx, SourceInputReclaim{})},
		{"noncanonical reservation key", repository.PublishSourceInputTx(ctx, nil, jobs.Lease{}, SourceInputReservation{
			InputID:            validReservation.InputID,
			StoreID:            validReservation.StoreID,
			BackendKey:         validReservation.BackendKey,
			ProducerJobID:      validReservation.ProducerJobID,
			ProducerLeaseToken: validReservation.ProducerLeaseToken,
			ReservedBytes:      validReservation.ReservedBytes,
			ObjectKey:          "cache/legacy-original",
		}, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 12)},
		{"hold has mismatched input witness", repository.ReleaseSourceInput(ctx, func() SourceInputHold {
			hold := validHold
			hold.InputID = "99999999-9999-4999-8999-999999999999"
			return hold
		}())},
		{"claim has noncanonical key", repository.CompleteSourceInputReclamation(ctx, func() SourceInputReclaim {
			claim := validClaim
			claim.ObjectKey = "cache/legacy-original"
			return claim
		}())},
	}

	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			if !errors.Is(check.err, ErrInvalidSourceInput) {
				t.Fatalf("error = %v, want ErrInvalidSourceInput", check.err)
			}
			if check.err.Error() != ErrInvalidSourceInput.Error() {
				t.Fatalf("invalid request error leaked details: %q", check.err)
			}
		})
	}
}

func TestSourceInputErrorsAreClosedAndStable(t *testing.T) {
	for name, err := range map[string]error{
		"capacity":    ErrSourceInputCapacity,
		"unavailable": ErrSourceInputUnavailable,
	} {
		t.Run(name, func(t *testing.T) {
			if err == nil || err.Error() == "" {
				t.Fatal("expected a nonempty closed error")
			}
			for _, sensitive := range []string{"/private", "input_id", "backend_key", "source/path"} {
				if strings.Contains(err.Error(), sensitive) {
					t.Fatalf("closed error leaked %q: %q", sensitive, err)
				}
			}
		})
	}
}
