package identity

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
)

// InitialOnboardingStatus returns the fixed first-library owner's optional-AI
// progress. It deliberately reads the active runtime pointer directly: no
// client-supplied or persisted "complete" flag can claim AI is configured.
func (repository *Repository) InitialOnboardingStatus(ctx context.Context, session Session) (InitialOnboardingStatus, error) {
	status, err := database.Retry(ctx, func() (InitialOnboardingStatus, error) {
		return repository.initialOnboardingStatusOnce(ctx, session)
	})
	if database.IsTransactionConflict(err) {
		return InitialOnboardingStatus{}, ErrOnboardingUnavailable
	}
	return status, err
}

// SkipInitialLibraryAI durably records the only optional-AI choice. It is
// idempotent and refuses to write a contradictory skip once an active runtime
// exists, keeping completed state derived solely from the installation pointer.
func (repository *Repository) SkipInitialLibraryAI(ctx context.Context, session Session, requestID string) (InitialOnboardingStatus, error) {
	status, err := database.Retry(ctx, func() (InitialOnboardingStatus, error) {
		return repository.skipInitialLibraryAIOnce(ctx, session, requestID)
	})
	if database.IsTransactionConflict(err) {
		return InitialOnboardingStatus{}, ErrOnboardingUnavailable
	}
	return status, err
}

func (repository *Repository) initialOnboardingStatusOnce(ctx context.Context, session Session) (InitialOnboardingStatus, error) {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return InitialOnboardingStatus{}, fmt.Errorf("begin initial onboarding status: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck

	libraryID, err := repository.requireCurrentInitialLibraryOwnerSessionLocked(ctx, transaction, session)
	if err != nil {
		return InitialOnboardingStatus{}, err
	}
	status, err := readInitialOnboardingAIStatus(ctx, transaction, libraryID, session.User.ID)
	if err != nil {
		return InitialOnboardingStatus{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return InitialOnboardingStatus{}, fmt.Errorf("commit initial onboarding status: %w", err)
	}
	return status, nil
}

func (repository *Repository) skipInitialLibraryAIOnce(ctx context.Context, session Session, requestID string) (InitialOnboardingStatus, error) {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return InitialOnboardingStatus{}, fmt.Errorf("begin initial onboarding AI skip: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck

	libraryID, err := repository.requireCurrentInitialLibraryOwnerSessionLocked(ctx, transaction, session)
	if err != nil {
		return InitialOnboardingStatus{}, err
	}
	active, err := initialOnboardingAIActive(ctx, transaction)
	if err != nil {
		return InitialOnboardingStatus{}, err
	}
	if active {
		if err := transaction.Commit(ctx); err != nil {
			return InitialOnboardingStatus{}, fmt.Errorf("commit active initial onboarding AI status: %w", err)
		}
		return InitialOnboardingStatus{AIActive: true}, nil
	}

	var inserted bool
	err = transaction.QueryRow(ctx, `
		INSERT INTO carlina.initial_library_onboarding_ai_skips (library_id, user_id)
		VALUES ($1::uuid, $2::uuid)
		ON CONFLICT (library_id, user_id) DO NOTHING
		RETURNING true`, libraryID, session.User.ID).Scan(&inserted)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return InitialOnboardingStatus{}, fmt.Errorf("record initial onboarding AI skip: %w", err)
	}
	if inserted {
		if err := insertAudit(ctx, transaction, session.User.ID, session.ID, "identity.initial_library_ai_skipped", "library", libraryID,
			"success", requestID, map[string]any{}); err != nil {
			return InitialOnboardingStatus{}, err
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return InitialOnboardingStatus{}, fmt.Errorf("commit initial onboarding AI skip: %w", err)
	}
	return InitialOnboardingStatus{AISkipped: true}, nil
}

// requireCurrentInitialLibraryOwnerSessionLocked establishes all three
// authorities in the same serializable transaction: a current admin session,
// the fixed photos library, and its still-active creating owner membership.
func (repository *Repository) requireCurrentInitialLibraryOwnerSessionLocked(ctx context.Context, transaction pgx.Tx, session Session) (string, error) {
	if err := repository.requireCurrentAdminSessionLocked(ctx, transaction, session); err != nil {
		return "", err
	}
	var libraryID string
	err := transaction.QueryRow(ctx, `
		SELECT library.library_id::text
		FROM carlina.libraries AS library
		JOIN carlina.library_memberships AS membership
			ON membership.library_id = library.library_id
		WHERE library.library_key = $1
			AND membership.user_id = $2::uuid
			AND membership.role = 'owner'
			AND membership.state = 'active'
			AND membership.created_by = $2::uuid
		FOR SHARE OF library, membership`, initialLibraryKey, session.User.ID).Scan(&libraryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrForbidden
	}
	if err != nil {
		return "", fmt.Errorf("verify initial-library owner: %w", err)
	}
	return libraryID, nil
}

func readInitialOnboardingAIStatus(ctx context.Context, transaction pgx.Tx, libraryID, userID string) (InitialOnboardingStatus, error) {
	active, err := initialOnboardingAIActive(ctx, transaction)
	if err != nil {
		return InitialOnboardingStatus{}, err
	}
	var skipped bool
	err = transaction.QueryRow(ctx, `
		SELECT true
		FROM carlina.initial_library_onboarding_ai_skips
		WHERE library_id = $1::uuid AND user_id = $2::uuid
		FOR SHARE`, libraryID, userID).Scan(&skipped)
	if errors.Is(err, pgx.ErrNoRows) {
		skipped = false
	} else if err != nil {
		return InitialOnboardingStatus{}, fmt.Errorf("read initial onboarding AI skip: %w", err)
	}
	if active {
		// An old deferred row is harmless but never competes with the authoritative
		// runtime pointer in the browser contract.
		skipped = false
	}
	return InitialOnboardingStatus{AIActive: active, AISkipped: skipped}, nil
}

func initialOnboardingAIActive(ctx context.Context, transaction pgx.Tx) (bool, error) {
	var active bool
	err := transaction.QueryRow(ctx, `
		SELECT runtime_configuration_activation_generation > 0
		FROM carlina.installation
		WHERE singleton
		FOR SHARE`).Scan(&active)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrOnboardingUnavailable
	}
	if err != nil {
		return false, fmt.Errorf("read active runtime for initial onboarding: %w", err)
	}
	return active, nil
}
