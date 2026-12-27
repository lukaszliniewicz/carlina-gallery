package database

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	retryAttempts  = 12
	retryFirstWait = 5 * time.Millisecond
	retryLongest   = 250 * time.Millisecond
)

// Retry runs an operation again when PostgreSQL cancelled its transaction
// because of a concurrent one. Serializable transactions must expect this.
//
// The operation has to begin and commit its own transaction and must have no
// other effects, because it can run several times.
func Retry[T any](ctx context.Context, operation func() (T, error)) (T, error) {
	wait := retryFirstWait
	for attempt := 1; ; attempt++ {
		result, err := operation()
		if err == nil || attempt == retryAttempts || !IsTransactionConflict(err) {
			return result, err
		}
		// A random share of the wait keeps the same transactions from meeting again.
		timer := time.NewTimer(wait/2 + rand.N(wait/2+1))
		select {
		case <-ctx.Done():
			timer.Stop()
			return result, err
		case <-timer.C:
		}
		wait = min(wait*2, retryLongest)
	}
}

// IsTransactionConflict reports whether PostgreSQL cancelled a transaction that
// may succeed when it runs again: a serialization failure or a deadlock.
func IsTransactionConflict(err error) bool {
	var postgresError *pgconn.PgError
	return errors.As(err, &postgresError) && (postgresError.Code == "40001" || postgresError.Code == "40P01")
}
