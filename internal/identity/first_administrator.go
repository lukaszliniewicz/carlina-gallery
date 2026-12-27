package identity

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
)

// NeedsAdministrator reports whether the gallery is new: nobody has an account.
func (repository *Repository) NeedsAdministrator(ctx context.Context) (bool, error) {
	return needsAdministrator(ctx, repository.pool)
}

func needsAdministrator(ctx context.Context, queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (needed bool, err error) {
	if err := queryer.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM carlina.users)`).Scan(&needed); err != nil {
		return false, fmt.Errorf("look for existing accounts: %w", err)
	}
	return needed, nil
}

// CreateFirstAdministrator creates the administrator of a new gallery and signs
// them in. It returns ErrAlreadyBootstrapped as soon as any account exists.
func (repository *Repository) CreateFirstAdministrator(ctx context.Context, input BootstrapInput, clientLabel, requestID string) (IssuedSession, error) {
	// Anyone can send this request, so a gallery that is already set up answers
	// before the expensive password hash.
	needed, err := repository.NeedsAdministrator(ctx)
	if err != nil {
		return IssuedSession{}, err
	}
	if !needed {
		return IssuedSession{}, ErrAlreadyBootstrapped
	}
	return createFirstAdministrator(ctx, repository, input, requestID,
		func(transaction pgx.Tx, user User) (IssuedSession, error) {
			return repository.insertSession(ctx, transaction, user, normalizeClientLabel(clientLabel), repository.now().UTC())
		})
}

// BootstrapAdmin creates the administrator of a new gallery from the command line.
func (repository *Repository) BootstrapAdmin(ctx context.Context, input BootstrapInput, requestID string) (User, error) {
	return createFirstAdministrator(ctx, repository, input, requestID,
		func(_ pgx.Tx, user User) (User, error) { return user, nil })
}

// createFirstAdministrator stores the account, and what finish adds to it, in
// one transaction.
func createFirstAdministrator[T any](
	ctx context.Context,
	repository *Repository,
	input BootstrapInput,
	requestID string,
	finish func(pgx.Tx, User) (T, error),
) (T, error) {
	var none T
	username, displayName, email, err := normalizeUserInput(input.Username, input.DisplayName, input.Email)
	if err != nil {
		return none, err
	}
	release, err := repository.acquirePasswordSlot(ctx)
	if err != nil {
		return none, err
	}
	passwordHash, err := repository.passwords.Hash(input.Password)
	release()
	if err != nil {
		return none, err
	}

	// The lock may have waited with an older snapshot. Running the transaction
	// again lets it see that somebody else was first.
	return database.Retry(ctx, func() (T, error) {
		transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
		if err != nil {
			return none, fmt.Errorf("begin first administrator: %w", err)
		}
		defer transaction.Rollback(ctx) //nolint:errcheck
		if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('carlina.identity.bootstrap'))`); err != nil {
			return none, fmt.Errorf("wait for another first administrator: %w", err)
		}
		needed, err := needsAdministrator(ctx, transaction)
		if err != nil {
			return none, err
		}
		if !needed {
			return none, ErrAlreadyBootstrapped
		}
		user, err := insertLocalUser(ctx, transaction, username, displayName, email, SystemRoleAdmin, passwordHash)
		if err != nil {
			return none, err
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.library_memberships
				(library_id, user_id, role, state, location_precision, membership_revision, created_by)
			SELECT library_id, $1::uuid, 'owner', 'active', 'exact', 1, $1::uuid
			FROM carlina.libraries
			ON CONFLICT (library_id, user_id) DO NOTHING`, user.ID); err != nil {
			return none, fmt.Errorf("claim existing libraries for the first administrator: %w", err)
		}
		if err := insertAudit(ctx, transaction, user.ID, "", "identity.admin_bootstrapped", "user", user.ID,
			"success", requestID, map[string]any{"username": username}); err != nil {
			return none, err
		}
		result, err := finish(transaction, user)
		if err != nil {
			return none, err
		}
		if err := transaction.Commit(ctx); err != nil {
			return none, fmt.Errorf("commit first administrator: %w", err)
		}
		return result, nil
	})
}

func normalizeClientLabel(label string) string {
	label = strings.TrimSpace(label)
	if len(label) > 200 {
		label = label[:200]
	}
	return label
}
