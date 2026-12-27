package database

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestRetryRepeatsOnlyCancelledTransactions(t *testing.T) {
	conflict := fmt.Errorf("commit: %w", &pgconn.PgError{Code: "40001"})
	deadlock := &pgconn.PgError{Code: "40P01"}
	other := &pgconn.PgError{Code: "23505"}
	for name, test := range map[string]struct {
		failures []error
		calls    int
		err      error
	}{
		"success":            {nil, 1, nil},
		"conflict, deadlock": {[]error{conflict, deadlock}, 3, nil},
		"other error":        {[]error{other}, 1, other},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			got, err := Retry(context.Background(), func() (int, error) {
				calls++
				if calls <= len(test.failures) {
					return 0, test.failures[calls-1]
				}
				return 7, nil
			})
			if calls != test.calls || !errors.Is(err, test.err) || (err == nil && got != 7) {
				t.Fatalf("calls=%d result=%d err=%v", calls, got, err)
			}
		})
	}
}

func TestRetryGivesUp(t *testing.T) {
	conflict := &pgconn.PgError{Code: "40001"}
	calls := 0
	_, err := Retry(context.Background(), func() (struct{}, error) { calls++; return struct{}{}, conflict })
	if calls != retryAttempts || !errors.Is(err, conflict) {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls = 0
	if _, err = Retry(ctx, func() (struct{}, error) { calls++; return struct{}{}, conflict }); calls != 1 || !errors.Is(err, conflict) {
		t.Fatalf("after cancellation: calls=%d err=%v", calls, err)
	}
}
