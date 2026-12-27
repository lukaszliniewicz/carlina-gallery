package testsupport

import (
	"context"

	"github.com/jackc/pgx/v5/pgconn"
)

// SaveImportLimits saves limits for importing without an administrator and
// without the checks of the settings, so that a test can use a few bytes.
func SaveImportLimits(ctx context.Context, database interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, largestFileBytes, temporarySpaceBytes int64) error {
	_, err := database.Exec(ctx, `
		INSERT INTO carlina.settings (topic, value)
		VALUES ('importing', jsonb_build_object('largest_file_bytes', $1::bigint, 'temporary_space_bytes', $2::bigint))
		ON CONFLICT (topic) DO UPDATE SET value = EXCLUDED.value`, largestFileBytes, temporarySpaceBytes)
	return err
}
