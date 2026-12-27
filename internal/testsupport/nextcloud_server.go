package testsupport

import (
	"context"

	"github.com/jackc/pgx/v5/pgconn"
)

// SaveNextcloudServer saves the address of the Nextcloud server as an
// administrator does in the settings, but without an administrator. An empty
// address switches Nextcloud off.
func SaveNextcloudServer(ctx context.Context, database interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, address string) error {
	_, err := database.Exec(ctx, `
		INSERT INTO carlina.settings (topic, value)
		VALUES ('nextcloud', jsonb_build_object('url', $1::text, 'own_network', false))
		ON CONFLICT (topic) DO UPDATE SET value = EXCLUDED.value`, address)
	return err
}
