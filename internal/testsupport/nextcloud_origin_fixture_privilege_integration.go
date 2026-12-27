//go:build integration

package testsupport

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// This is the existing privileged integration-fixture escape hatch, explicit
// at the schema-68 boundary. Production builds do not compile this file.
// Ordinary application direct DML remains rejected by schema-68 acceptance.
func enableNextcloudOriginFixturePrivilege(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role='replica'`); err != nil {
		return fmt.Errorf("enable privileged Nextcloud origin fixture mode: %w", err)
	}
	return nil
}
func restoreNextcloudOriginFixturePrivilege(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SET LOCAL session_replication_role='origin'`)
	return err
}
