package database

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Transaction is the deliberately small database surface shared by repository
// operations that participate in a caller-owned transaction. It omits
// Begin/Commit/Rollback so only the orchestration layer can control lifecycle.
// pgx.Tx satisfies this interface.
type Transaction interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}
