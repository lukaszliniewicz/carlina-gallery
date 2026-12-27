package identity

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestNormalizeUserInput(t *testing.T) {
	t.Parallel()
	username, name, email, err := normalizeUserInput("  Carlina.Admin ", "  Carlina Admin  ", " ADMIN@EXAMPLE.COM ")
	if err != nil || username != "carlina.admin" || name != "Carlina Admin" || email != "admin@example.com" {
		t.Fatalf("normalizeUserInput() = %q, %q, %q, %v", username, name, email, err)
	}
	for _, input := range []BootstrapInput{
		{Username: "x", DisplayName: "Name"},
		{Username: "valid-name", DisplayName: ""},
		{Username: "valid-name", DisplayName: "Name", Email: "invalid"},
	} {
		_, _, _, err := normalizeUserInput(input.Username, input.DisplayName, input.Email)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("normalizeUserInput(%+v) = %v", input, err)
		}
	}
}

func TestPasswordConcurrencyIsContextBounded(t *testing.T) {
	t.Parallel()
	repository := &Repository{passwordSlots: make(chan struct{}, 1)}
	release, err := repository.acquirePasswordSlot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := repository.acquirePasswordSlot(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("second acquire = %v", err)
	}
	release()
	release, err = repository.acquirePasswordSlot(context.Background())
	if err != nil {
		t.Fatalf("acquire after release = %v", err)
	}
	release()
}

func TestSessionPolicyBounds(t *testing.T) {
	t.Parallel()
	if err := validateSessionPolicy(validSessionPolicy()); err != nil {
		t.Fatal(err)
	}
	invalid := validSessionPolicy()
	invalid.AbsoluteTimeout = invalid.IdleTimeout - time.Second
	if err := validateSessionPolicy(invalid); err == nil {
		t.Fatal("absolute timeout shorter than idle timeout accepted")
	}
}

func validSessionPolicy() SessionPolicy {
	return SessionPolicy{
		IdleTimeout:         30 * time.Minute,
		AbsoluteTimeout:     24 * time.Hour,
		MapFilterTTL:        5 * time.Minute,
		PasswordConcurrency: 2,
		LoginFailureLimit:   5,
		LoginLockDuration:   15 * time.Minute,
	}
}
