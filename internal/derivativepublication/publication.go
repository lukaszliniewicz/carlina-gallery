// Package derivativepublication supplies the closed post-publication wakeup
// used by process-local derivative warmers. Notifications carry no identity;
// durable catalog state remains the sole authority.
package derivativepublication

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
)

// Channel is deliberately static. The payload is always the empty string.
const Channel = "carlina_derivative_publication"

// TxExec is the narrow transaction capability required to publish a wakeup.
type TxExec interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

// Notify records an empty transactional PostgreSQL notification. A caller
// must invoke this only after its durable derivative attachment and outbox
// event were accepted; an error is returned so the enclosing transaction can
// roll back rather than publishing a wakeup for non-durable state.
func Notify(ctx context.Context, tx TxExec) error {
	if tx == nil {
		return fmt.Errorf("publish derivative wakeup: transaction is required")
	}
	if _, err := tx.Exec(ctx, "SELECT pg_notify($1, '')", Channel); err != nil {
		return fmt.Errorf("publish derivative wakeup: %w", err)
	}
	return nil
}
