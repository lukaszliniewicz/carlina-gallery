// Package testsupport contains setup-only helpers used by PostgreSQL
// integration tests. It is not imported by the application.
package testsupport

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// InsertLibrary adds a library without members and returns its ID. The store for
// previews may be empty.
func InsertLibrary(ctx context.Context, database interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, libraryKey, name, originalStoreID, previewStoreID string) (string, error) {
	var libraryID string
	if err := database.QueryRow(ctx, `
		INSERT INTO carlina.libraries (library_key, name, original_store_id, derivative_store_id)
		VALUES ($1, $2, $3::uuid, NULLIF($4, '')::uuid)
		RETURNING library_id::text`, libraryKey, name, originalStoreID, previewStoreID).Scan(&libraryID); err != nil {
		return "", fmt.Errorf("insert library fixture: %w", err)
	}
	return libraryID, nil
}
