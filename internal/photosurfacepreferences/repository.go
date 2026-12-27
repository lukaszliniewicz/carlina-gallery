package photosurfacepreferences

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Repository is the PostgreSQL implementation of the current-user snapshot.
type Repository struct {
	pool *pgxpool.Pool
}

func NewRepository(pool *pgxpool.Pool) (*Repository, error) {
	if pool == nil {
		return nil, fmt.Errorf("photo surface preference repository requires a database")
	}
	return &Repository{pool: pool}, nil
}

func (repository *Repository) PreferenceStatus(ctx context.Context, actor Actor) (Preferences, error) {
	actor, err := normalizeActor(actor)
	if err != nil {
		return Preferences{}, err
	}
	// Status uses a normal transaction because PostgreSQL does not permit row
	// locks in a read-only transaction.  Explicit user-then-session authority
	// locks match identity's DisableUser order and keep a concurrent replace or
	// authorization mutation from changing the snapshot mid-read.
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Preferences{}, fmt.Errorf("begin photo surface preference status: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck

	if err := lockStatusActor(ctx, transaction, actor); err != nil {
		return Preferences{}, err
	}
	status, err := readPreference(ctx, transaction, actor.UserID, "FOR SHARE")
	if err != nil {
		return Preferences{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Preferences{}, fmt.Errorf("commit photo surface preference status: %w", err)
	}
	return status, nil
}

func (repository *Repository) ReplacePreference(ctx context.Context, actor Actor, input Input) (Preferences, error) {
	var err error
	if actor, err = normalizeActor(actor); err != nil {
		return Preferences{}, err
	}
	if input, err = normalizeInput(input); err != nil {
		return Preferences{}, err
	}

	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Preferences{}, fmt.Errorf("begin photo surface preference replace: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck

	// This lock order is deliberate and matches identity.DisableUser: lock the
	// user first, then the exact session, then the preference row.  The user lock
	// serializes writes when the preference row has not been created yet and
	// avoids a user/session lock-order inversion with account disable or auth
	// revision changes.
	if err := lockCurrentActor(ctx, transaction, actor); err != nil {
		return Preferences{}, err
	}
	preference, found, err := readPreferenceRow(ctx, transaction, actor.UserID, "FOR UPDATE")
	if err != nil {
		return Preferences{}, err
	}
	if err := validateCurrentActor(ctx, transaction, actor); err != nil {
		return Preferences{}, err
	}
	if !found {
		preference = Defaults()
	}
	if preference.Generation != input.ExpectedGeneration {
		return Preferences{}, ErrGeneration
	}
	if sameSnapshot(preference, input) {
		if err := transaction.Commit(ctx); err != nil {
			return Preferences{}, fmt.Errorf("commit unchanged photo surface preference: %w", err)
		}
		return preference, nil
	}

	nextGeneration := preference.Generation + 1
	if !found {
		_, err = transaction.Exec(ctx, `
			INSERT INTO carlina.user_photo_surface_preferences
				(user_id, generation, layout, thumbnail_size, show_details)
			VALUES ($1::uuid, $2, $3, $4, $5)`, actor.UserID, nextGeneration,
			input.Layout, input.ThumbnailSize, input.ShowDetails)
		if err != nil {
			return Preferences{}, fmt.Errorf("insert photo surface preference: %w", err)
		}
	} else {
		result, updateErr := transaction.Exec(ctx, `
			UPDATE carlina.user_photo_surface_preferences
			SET generation = $2, layout = $3, thumbnail_size = $4,
				show_details = $5, updated_at = clock_timestamp()
			WHERE user_id = $1::uuid AND generation = $6`, actor.UserID,
			nextGeneration, input.Layout, input.ThumbnailSize, input.ShowDetails,
			input.ExpectedGeneration)
		if updateErr != nil {
			return Preferences{}, fmt.Errorf("update photo surface preference: %w", updateErr)
		}
		if result.RowsAffected() != 1 {
			return Preferences{}, ErrGeneration
		}
	}

	if err := validateCurrentActor(ctx, transaction, actor); err != nil {
		return Preferences{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Preferences{}, fmt.Errorf("commit photo surface preference: %w", err)
	}
	return input.snapshot(nextGeneration), nil
}

// lockCurrentActor takes the canonical user FOR UPDATE then exact session FOR
// SHARE sequence. It intentionally does not trust the User projection carried
// in a request or rely only on the API's earlier session resolution.
func lockCurrentActor(ctx context.Context, transaction pgx.Tx, actor Actor) error {
	if err := lockUser(ctx, transaction, actor.UserID, "FOR UPDATE"); err != nil {
		return err
	}
	var sessionID string
	err := transaction.QueryRow(ctx, `
		SELECT s.session_id::text
		FROM carlina.sessions AS s
		WHERE s.session_id = $1::uuid AND s.user_id = $2::uuid AND s.csrf_hash = $3
		FOR SHARE`, actor.SessionID, actor.UserID, actor.CSRFHash).Scan(&sessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnauthenticated
	}
	if err != nil {
		return fmt.Errorf("lock photo surface preference session: %w", err)
	}
	return validateCurrentActor(ctx, transaction, actor)
}

// lockStatusActor follows the same canonical user-then-session order using
// share locks. Keeping these statements explicit avoids relying on a planner's
// join row-lock acquisition order.
func lockStatusActor(ctx context.Context, transaction pgx.Tx, actor Actor) error {
	if err := lockUser(ctx, transaction, actor.UserID, "FOR SHARE"); err != nil {
		return err
	}
	var sessionID string
	err := transaction.QueryRow(ctx, `
		SELECT s.session_id::text
		FROM carlina.sessions AS s
		WHERE s.session_id = $1::uuid AND s.user_id = $2::uuid AND s.csrf_hash = $3
		FOR SHARE`, actor.SessionID, actor.UserID, actor.CSRFHash).Scan(&sessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnauthenticated
	}
	if err != nil {
		return fmt.Errorf("lock photo surface preference session: %w", err)
	}
	return validateCurrentActor(ctx, transaction, actor)
}

func lockUser(ctx context.Context, transaction pgx.Tx, userID, lockClause string) error {
	var state string
	err := transaction.QueryRow(ctx, `SELECT state FROM carlina.users WHERE user_id = $1::uuid `+lockClause, userID).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnauthenticated
	}
	if err != nil {
		return fmt.Errorf("lock photo surface preference user: %w", err)
	}
	if state != "active" {
		return ErrUnauthenticated
	}
	return nil
}

// validateCurrentActor is called after every potentially waiting lock. It
// checks the same current auth revision, active-user state, CSRF binding, and
// both expiry boundaries as identity.ResolveSession, without exposing
// identity facts.
func validateCurrentActor(ctx context.Context, transaction pgx.Tx, actor Actor) error {
	var sessionRevision, userRevision int64
	var state string
	err := transaction.QueryRow(ctx, `
		SELECT s.auth_revision, u.auth_revision, u.state
		FROM carlina.sessions AS s
		JOIN carlina.users AS u ON u.user_id = s.user_id
		WHERE s.session_id = $1::uuid AND s.user_id = $2::uuid
		  AND s.csrf_hash = $3
		  AND s.revoked_at IS NULL
		  AND s.auth_revision = u.auth_revision
		  AND s.idle_expires_at > clock_timestamp()
		  AND s.absolute_expires_at > clock_timestamp()
		  AND u.state = 'active'`, actor.SessionID, actor.UserID, actor.CSRFHash).Scan(&sessionRevision, &userRevision, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnauthenticated
	}
	if err != nil {
		return fmt.Errorf("validate photo surface preference session: %w", err)
	}
	if state != "active" || sessionRevision != userRevision {
		return ErrUnauthenticated
	}
	return nil
}

func readPreference(ctx context.Context, transaction pgx.Tx, userID, lockClause string) (Preferences, error) {
	preference, found, err := readPreferenceRow(ctx, transaction, userID, lockClause)
	if err != nil {
		return Preferences{}, err
	}
	if !found {
		return Defaults(), nil
	}
	return preference, nil
}

func readPreferenceRow(ctx context.Context, transaction pgx.Tx, userID, lockClause string) (Preferences, bool, error) {
	var preference Preferences
	err := transaction.QueryRow(ctx, `
		SELECT generation, layout, thumbnail_size, show_details
		FROM carlina.user_photo_surface_preferences
		WHERE user_id = $1::uuid `+lockClause, userID).Scan(
		&preference.Generation, &preference.Layout, &preference.ThumbnailSize, &preference.ShowDetails)
	if errors.Is(err, pgx.ErrNoRows) {
		return Preferences{}, false, nil
	}
	if err != nil {
		return Preferences{}, false, fmt.Errorf("read photo surface preference: %w", err)
	}
	return preference, true, nil
}
