package settings

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
)

func TestLockRuntimeSecretMaterialWriteAuthorityFailsClosed(t *testing.T) {
	transaction := &installationTransaction{activationGeneration: 9}
	generation, err := (&Repository{}).lockRuntimeSecretMaterialWriteAuthority(context.Background(), transaction)
	if err != nil || generation != 9 {
		t.Fatalf("lockRuntimeSecretMaterialWriteAuthority() = %d, %v", generation, err)
	}
	if !strings.Contains(transaction.query, "FOR SHARE") {
		t.Fatalf("lock query = %q, want the installation FOR SHARE", transaction.query)
	}
	transaction.queryErr = errors.New("database connection unavailable")
	_, err = (&Repository{}).lockRuntimeSecretMaterialWriteAuthority(context.Background(), transaction)
	if !errors.Is(err, ErrConflict) || err.Error() != ErrConflict.Error() {
		t.Fatalf("lockRuntimeSecretMaterialWriteAuthority() error = %v, want stable ErrConflict", err)
	}
}

type installationTransaction struct {
	activationGeneration int64
	queryErr             error
	query                string
}

var _ database.Transaction = (*installationTransaction)(nil)

func (transaction *installationTransaction) Exec(_ context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, fmt.Errorf("unexpected Exec query")
}

func (transaction *installationTransaction) Query(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
	return nil, fmt.Errorf("unexpected Query call")
}

func (transaction *installationTransaction) QueryRow(_ context.Context, query string, _ ...any) pgx.Row {
	transaction.query = query
	return installationRow{scan: func(destinations ...any) error {
		if transaction.queryErr != nil {
			return transaction.queryErr
		}
		if len(destinations) != 1 {
			return fmt.Errorf("installation scan destinations = %d, want 1", len(destinations))
		}
		generation, ok := destinations[0].(*int64)
		if !ok {
			return fmt.Errorf("installation scan destination type is invalid")
		}
		*generation = transaction.activationGeneration
		return nil
	}}
}

type installationRow struct {
	scan func(...any) error
}

func (row installationRow) Scan(destinations ...any) error {
	return row.scan(destinations...)
}
