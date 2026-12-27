package testsupport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Schema54Actor is somebody with a current session.
type Schema54Actor struct {
	UserID    string
	SessionID string
	CSRFHash  string
	RequestID string
}

// Schema54Fixture is a new library whose owner is also an administrator.
type Schema54Fixture struct {
	LibraryID         string
	OriginalStoreID   string
	DerivativeStoreID string
	Actor             Schema54Actor
}

// NewSchema54Fixture adds a library with two local stores and its owner.
func NewSchema54Fixture(ctx context.Context, pool *pgxpool.Pool, suffix string) (Schema54Fixture, error) {
	suffix = strings.TrimSpace(suffix)
	if suffix == "" {
		return Schema54Fixture{}, fmt.Errorf("schema54 fixture suffix is empty")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return Schema54Fixture{}, fmt.Errorf("begin schema54 fixture: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var originalStoreID, derivativeStoreID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ($1, 'local') RETURNING store_id::text`, "schema54.original."+suffix).Scan(&originalStoreID); err != nil {
		return Schema54Fixture{}, fmt.Errorf("insert schema54 original store: %w", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ($1, 'local') RETURNING store_id::text`, "schema54.derivative."+suffix).Scan(&derivativeStoreID); err != nil {
		return Schema54Fixture{}, fmt.Errorf("insert schema54 derivative store: %w", err)
	}
	libraryID, err := InsertLibrary(ctx, tx,
		"schema54.library."+suffix, "Schema 54 library "+suffix,
		originalStoreID, derivativeStoreID)
	if err != nil {
		return Schema54Fixture{}, err
	}

	var userID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, system_role)
		VALUES ($1, $2, 'admin') RETURNING user_id::text`,
		"schema54."+suffix, "Schema 54 owner "+suffix).Scan(&userID); err != nil {
		return Schema54Fixture{}, fmt.Errorf("insert schema54 owner: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES ($1::uuid, $2::uuid, 'owner', $2::uuid)`, libraryID, userID); err != nil {
		return Schema54Fixture{}, fmt.Errorf("insert schema54 owner membership: %w", err)
	}
	csrfSum := sha256.Sum256([]byte("schema54.csrf." + suffix))
	csrfHash := hex.EncodeToString(csrfSum[:])
	tokenSum := sha256.Sum256([]byte("schema54.token." + suffix))
	tokenHash := hex.EncodeToString(tokenSum[:])
	var sessionID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.sessions
			(user_id, token_hash, csrf_hash, auth_revision, idle_expires_at, absolute_expires_at)
		SELECT user_id, $2, $3, auth_revision, clock_timestamp()+interval '1 hour',
			clock_timestamp()+interval '2 hours'
		FROM carlina.users WHERE user_id=$1::uuid
		RETURNING session_id::text`, userID, tokenHash, csrfHash).Scan(&sessionID); err != nil {
		return Schema54Fixture{}, fmt.Errorf("insert schema54 owner session: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Schema54Fixture{}, fmt.Errorf("commit schema54 identity fixture: %w", err)
	}

	return Schema54Fixture{
		LibraryID: libraryID, OriginalStoreID: originalStoreID, DerivativeStoreID: derivativeStoreID,
		Actor: Schema54Actor{UserID: userID, SessionID: sessionID, CSRFHash: csrfHash, RequestID: "schema54.request." + suffix},
	}, nil
}

// Schema54Suffix returns a collision-resistant test suffix without exposing
// time handling in each caller.
func Schema54Suffix(prefix string) string {
	return fmt.Sprintf("%s-%x", strings.TrimSpace(prefix), time.Now().UnixNano())
}
