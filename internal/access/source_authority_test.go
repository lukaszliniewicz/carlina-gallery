package access

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type sourceAuthorityTestTx struct {
	pgx.Tx
	row       pgx.Row
	queryRows int
}

func (transaction *sourceAuthorityTestTx) QueryRow(context.Context, string, ...any) pgx.Row {
	transaction.queryRows++
	return transaction.row
}

type sourceAuthorityTestRow struct {
	locked bool
	err    error
}

func (row sourceAuthorityTestRow) Scan(destinations ...any) error {
	if row.err != nil {
		return row.err
	}
	if len(destinations) != 1 {
		return errors.New("unexpected source-authority scan shape")
	}
	locked, ok := destinations[0].(*bool)
	if !ok {
		return errors.New("source-authority scan destination is not bool")
	}
	*locked = row.locked
	return nil
}

func TestLockCurrentSourceAuthority(t *testing.T) {
	deadlockErr := &pgconn.PgError{Code: "40P01"}
	tests := []struct {
		name      string
		lock      func(context.Context, pgx.Tx, string, string, string) error
		binding   string
		row       pgx.Row
		wantLost  bool
		wantQuery int
		wantErr   error
		wantSQL   string
	}{
		{name: "inspection DAV succeeds", lock: LockCurrentInspectionSourceAuthority, binding: "nextcloud_dav", row: sourceAuthorityTestRow{locked: true}, wantQuery: 1},
		{name: "asset DAV succeeds", lock: LockCurrentAssetSourceAuthority, binding: "nextcloud_dav", row: sourceAuthorityTestRow{locked: true}, wantQuery: 1},
		{name: "inspection local succeeds", lock: LockCurrentInspectionSourceAuthority, binding: "local_readonly", row: sourceAuthorityTestRow{locked: true}, wantQuery: 1},
		{name: "asset local succeeds", lock: LockCurrentAssetSourceAuthority, binding: "local_readonly", row: sourceAuthorityTestRow{locked: true}, wantQuery: 1},
		{name: "inspection missing DAV witness", lock: LockCurrentInspectionSourceAuthority, binding: "nextcloud_dav", row: sourceAuthorityTestRow{err: pgx.ErrNoRows}, wantLost: true, wantQuery: 1},
		{name: "asset missing local witness", lock: LockCurrentAssetSourceAuthority, binding: "local_readonly", row: sourceAuthorityTestRow{err: pgx.ErrNoRows}, wantLost: true, wantQuery: 1},
		{name: "inspection false lock result", lock: LockCurrentInspectionSourceAuthority, binding: "local_readonly", row: sourceAuthorityTestRow{locked: false}, wantLost: true, wantQuery: 1},
		{name: "asset false lock result", lock: LockCurrentAssetSourceAuthority, binding: "nextcloud_dav", row: sourceAuthorityTestRow{locked: false}, wantLost: true, wantQuery: 1},
		{name: "inspection preserves deadlock", lock: LockCurrentInspectionSourceAuthority, binding: "nextcloud_dav", row: sourceAuthorityTestRow{err: deadlockErr}, wantQuery: 1, wantErr: deadlockErr, wantSQL: "40P01"},
		{name: "asset preserves deadline", lock: LockCurrentAssetSourceAuthority, binding: "local_readonly", row: sourceAuthorityTestRow{err: context.DeadlineExceeded}, wantQuery: 1, wantErr: context.DeadlineExceeded},
		{name: "ready managed source remains bypassed", lock: LockCurrentAssetSourceAuthority, binding: "", wantQuery: 0},
		{name: "pending managed source checks asset", lock: LockCurrentInspectionSourceAuthority, binding: "", row: sourceAuthorityTestRow{locked: true}, wantQuery: 1},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			transaction := &sourceAuthorityTestTx{row: test.row}
			err := test.lock(context.Background(), transaction, "asset-id", "library-id", test.binding)
			if transaction.queryRows != test.wantQuery {
				t.Fatalf("QueryRow calls = %d, want %d", transaction.queryRows, test.wantQuery)
			}
			if test.wantLost {
				if !errors.Is(err, ErrSourceAuthorityLost) {
					t.Fatalf("lock error = %v, want ErrSourceAuthorityLost", err)
				}
				return
			}
			if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("lock error = %v, want errors.Is(%v)", err, test.wantErr)
				}
				if test.wantSQL != "" {
					var pgErr *pgconn.PgError
					if !errors.As(err, &pgErr) || pgErr.Code != test.wantSQL {
						t.Fatalf("lock error = %v, want PostgreSQL SQLSTATE %s", err, test.wantSQL)
					}
				}
				if errors.Is(err, ErrSourceAuthorityLost) {
					t.Fatalf("lock error %v was collapsed into ErrSourceAuthorityLost", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("lock error = %v, want nil", err)
			}
		})
	}
}
