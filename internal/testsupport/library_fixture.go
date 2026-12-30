// Package testsupport contains setup-only helpers used by PostgreSQL
// integration tests. It is not imported by the application.
package testsupport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// InsertLibrary adds a library without members and returns its ID. The store for
// previews may be empty.
func InsertLibrary(ctx context.Context, database interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, libraryKey, name, originalStoreID, previewStoreID string) (string, error) {
	var libraryID string
	if err := database.QueryRow(ctx, `
		INSERT INTO carlina.libraries (library_key, name, original_store_id, preview_store_id)
		VALUES ($1, $2, $3::uuid, NULLIF($4, '')::uuid)
		RETURNING library_id::text`, libraryKey, name, originalStoreID, previewStoreID).Scan(&libraryID); err != nil {
		return "", fmt.Errorf("insert library fixture: %w", err)
	}
	return libraryID, nil
}

// LibraryOwner is somebody with a current session.
type LibraryOwner struct {
	UserID    string
	SessionID string
	CSRFHash  string
	RequestID string
}

// LibraryFixture is a new library whose owner is also an administrator.
type LibraryFixture struct {
	LibraryID       string
	OriginalStoreID string
	PreviewStoreID  string
	Actor           LibraryOwner
}

// NewLibraryFixture adds a library with two local stores and its owner.
func NewLibraryFixture(ctx context.Context, pool *pgxpool.Pool, suffix string) (LibraryFixture, error) {
	suffix = strings.TrimSpace(suffix)
	if suffix == "" {
		return LibraryFixture{}, fmt.Errorf("fixture suffix is empty")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return LibraryFixture{}, fmt.Errorf("begin fixture: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var originalStoreID, previewStoreID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ($1, 'local') RETURNING store_id::text`, "library-test.original."+suffix).Scan(&originalStoreID); err != nil {
		return LibraryFixture{}, fmt.Errorf("insert original store: %w", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ($1, 'local') RETURNING store_id::text`, "library-test.preview."+suffix).Scan(&previewStoreID); err != nil {
		return LibraryFixture{}, fmt.Errorf("insert preview store: %w", err)
	}
	libraryID, err := InsertLibrary(ctx, tx,
		"library-test.library."+suffix, "Library "+suffix,
		originalStoreID, previewStoreID)
	if err != nil {
		return LibraryFixture{}, err
	}

	var userID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, system_role)
		VALUES ($1, $2, 'admin') RETURNING user_id::text`,
		"library-test."+suffix, "Owner "+suffix).Scan(&userID); err != nil {
		return LibraryFixture{}, fmt.Errorf("insert owner: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES ($1::uuid, $2::uuid, 'owner', $2::uuid)`, libraryID, userID); err != nil {
		return LibraryFixture{}, fmt.Errorf("insert owner membership: %w", err)
	}
	csrfSum := sha256.Sum256([]byte("library-test.csrf." + suffix))
	csrfHash := hex.EncodeToString(csrfSum[:])
	tokenSum := sha256.Sum256([]byte("library-test.token." + suffix))
	tokenHash := hex.EncodeToString(tokenSum[:])
	var sessionID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.sessions
			(user_id, token_hash, csrf_hash, auth_revision, idle_expires_at, absolute_expires_at)
		SELECT user_id, $2, $3, auth_revision, clock_timestamp()+interval '1 hour',
			clock_timestamp()+interval '2 hours'
		FROM carlina.users WHERE user_id=$1::uuid
		RETURNING session_id::text`, userID, tokenHash, csrfHash).Scan(&sessionID); err != nil {
		return LibraryFixture{}, fmt.Errorf("insert owner session: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return LibraryFixture{}, fmt.Errorf("commit identity fixture: %w", err)
	}

	return LibraryFixture{
		LibraryID: libraryID, OriginalStoreID: originalStoreID, PreviewStoreID: previewStoreID,
		Actor: LibraryOwner{UserID: userID, SessionID: sessionID, CSRFHash: csrfHash, RequestID: "library-test.request." + suffix},
	}, nil
}

// LibrarySuffix returns a collision-resistant test suffix without exposing
// time handling in each caller.
func LibrarySuffix(prefix string) string {
	return fmt.Sprintf("%s-%x", strings.TrimSpace(prefix), time.Now().UnixNano())
}
