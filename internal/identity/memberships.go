package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
)

func (repository *Repository) ListLibraryDirectory(ctx context.Context, actorUserID string) ([]LibraryDirectory, error) {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin library directory listing: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.requireAdmin(ctx, transaction, actorUserID); err != nil {
		return nil, err
	}
	rows, err := transaction.Query(ctx, `
		SELECT l.library_id::text, l.library_key, l.name,
			m.user_id::text, u.username, u.display_name, u.state,
			m.role, m.location_precision, m.membership_revision
		FROM carlina.libraries AS l
		LEFT JOIN carlina.library_memberships AS m
		  ON m.library_id = l.library_id AND m.state = 'active'
		LEFT JOIN carlina.users AS u ON u.user_id = m.user_id
		ORDER BY l.name, l.library_id, u.display_name NULLS LAST, m.user_id`)
	if err != nil {
		return nil, fmt.Errorf("list library directory: %w", err)
	}
	defer rows.Close()
	directories := make([]LibraryDirectory, 0)
	byID := make(map[string]int)
	for rows.Next() {
		var libraryID, libraryKey, name string
		var userID, username, displayName, userState, role, precision *string
		var revision *int64
		if err := rows.Scan(&libraryID, &libraryKey, &name, &userID, &username, &displayName,
			&userState, &role, &precision, &revision); err != nil {
			return nil, fmt.Errorf("scan library directory: %w", err)
		}
		index, exists := byID[libraryID]
		if !exists {
			index = len(directories)
			byID[libraryID] = index
			directories = append(directories, LibraryDirectory{
				LibraryID: libraryID, LibraryKey: libraryKey, Name: name, Members: make([]LibraryMember, 0),
			})
		}
		if userID != nil {
			member := LibraryMember{
				UserID: *userID, Username: username, DisplayName: *displayName, UserState: *userState,
				Role: *role, LocationPrecision: places.Precision(*precision), Revision: *revision,
			}
			directories[index].Members = append(directories[index].Members, member)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list library directory: %w", err)
	}
	rows.Close()
	if err := transaction.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit library directory listing: %w", err)
	}
	return directories, nil
}

func (repository *Repository) SetMembership(ctx context.Context, actorUserID, libraryID, targetUserID string,
	input SetMembershipInput, requestID string) (Membership, error) {
	if !uuidPattern.MatchString(actorUserID) || !uuidPattern.MatchString(libraryID) || !uuidPattern.MatchString(targetUserID) {
		return Membership{}, ErrInvalidInput
	}
	role := strings.TrimSpace(input.Role)
	if role != MembershipRoleOwner && role != MembershipRoleManager && role != MembershipRoleContributor &&
		role != MembershipRoleViewer {
		return Membership{}, fmt.Errorf("%w: unsupported library role", ErrInvalidInput)
	}
	precision := input.LocationPrecision
	if precision == "" {
		precision = places.PrecisionExact
	}
	if precision != places.PrecisionExact && precision != places.PrecisionCoarse && precision != places.PrecisionHidden {
		return Membership{}, fmt.Errorf("%w: unsupported location precision", ErrInvalidInput)
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Membership{}, fmt.Errorf("begin membership update: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.requireAdminLocked(ctx, transaction, actorUserID); err != nil {
		return Membership{}, err
	}
	var libraryKey, libraryName string
	if err := transaction.QueryRow(ctx, `
		SELECT library_key, name FROM carlina.libraries
		WHERE library_id = $1::uuid FOR UPDATE`, libraryID).Scan(&libraryKey, &libraryName); errors.Is(err, pgx.ErrNoRows) {
		return Membership{}, ErrInvalidInput
	} else if err != nil {
		return Membership{}, fmt.Errorf("lock membership library: %w", err)
	}
	var targetActive bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM carlina.users WHERE user_id = $1::uuid AND state = 'active')`,
		targetUserID).Scan(&targetActive); err != nil {
		return Membership{}, fmt.Errorf("validate membership user: %w", err)
	}
	if !targetActive {
		return Membership{}, ErrInvalidInput
	}
	var priorRole, priorState, priorPrecision string
	var priorRevision int64
	err = transaction.QueryRow(ctx, `
		SELECT role, state, location_precision, membership_revision
		FROM carlina.library_memberships
		WHERE library_id = $1::uuid AND user_id = $2::uuid
		FOR UPDATE`, libraryID, targetUserID).Scan(&priorRole, &priorState, &priorPrecision, &priorRevision)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Membership{}, fmt.Errorf("load existing membership: %w", err)
	}
	if err == nil && priorState == "active" && priorRole == role && priorPrecision == string(precision) {
		if err := transaction.Commit(ctx); err != nil {
			return Membership{}, fmt.Errorf("commit membership replay: %w", err)
		}
		return Membership{LibraryID: libraryID, LibraryKey: libraryKey, LibraryName: libraryName,
			Role: role, LocationPrecision: precision, Revision: priorRevision}, nil
	}
	if err == nil && priorState == "active" && priorRole == MembershipRoleOwner && role != MembershipRoleOwner {
		if err := requireAnotherOwner(ctx, transaction, libraryID, targetUserID); err != nil {
			return Membership{}, err
		}
	}
	var revision int64
	if errors.Is(err, pgx.ErrNoRows) {
		revision = 1
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.library_memberships (
				library_id, user_id, role, state, location_precision, membership_revision, created_by
			) VALUES ($1::uuid, $2::uuid, $3, 'active', $4, 1, $5::uuid)`,
			libraryID, targetUserID, role, precision, actorUserID); err != nil {
			return Membership{}, fmt.Errorf("create library membership: %w", err)
		}
	} else {
		revision = priorRevision + 1
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.library_memberships
			SET role = $3, state = 'active', location_precision = $4,
				membership_revision = membership_revision + 1, updated_at = clock_timestamp(), revoked_at = NULL
			WHERE library_id = $1::uuid AND user_id = $2::uuid`,
			libraryID, targetUserID, role, precision); err != nil {
			return Membership{}, fmt.Errorf("update library membership: %w", err)
		}
	}
	if err := insertAudit(ctx, transaction, actorUserID, "", "identity.membership_set", "user",
		targetUserID, "success", requestID, map[string]any{
			"library_id": libraryID, "role": role, "location_precision": precision,
		}); err != nil {
		return Membership{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Membership{}, fmt.Errorf("commit membership update: %w", err)
	}
	return Membership{LibraryID: libraryID, LibraryKey: libraryKey, LibraryName: libraryName,
		Role: role, LocationPrecision: precision, Revision: revision}, nil
}

func (repository *Repository) RevokeMembership(ctx context.Context, actorUserID, libraryID, targetUserID,
	requestID string) error {
	if !uuidPattern.MatchString(actorUserID) || !uuidPattern.MatchString(libraryID) || !uuidPattern.MatchString(targetUserID) {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin membership revocation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := lockCanonicalNextcloudSourceBindings(ctx, transaction, targetUserID, &libraryID); err != nil {
		return err
	}
	if err := repository.requireAdminLocked(ctx, transaction, actorUserID); err != nil {
		return err
	}
	var exists bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM carlina.libraries WHERE library_id = $1::uuid FOR UPDATE)`, libraryID).Scan(&exists); err != nil {
		return fmt.Errorf("lock membership library: %w", err)
	}
	if !exists {
		return ErrInvalidInput
	}
	var role string
	if err := transaction.QueryRow(ctx, `
		SELECT role FROM carlina.library_memberships
		WHERE library_id = $1::uuid AND user_id = $2::uuid AND state = 'active'
		FOR UPDATE`, libraryID, targetUserID).Scan(&role); errors.Is(err, pgx.ErrNoRows) {
		return ErrConflict
	} else if err != nil {
		return fmt.Errorf("load membership for revocation: %w", err)
	}
	if role == MembershipRoleOwner {
		if err := requireAnotherOwner(ctx, transaction, libraryID, targetUserID); err != nil {
			return err
		}
	}
	now := repository.now().UTC()
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.library_memberships
		SET state = 'revoked', membership_revision = membership_revision + 1,
			updated_at = $3, revoked_at = $3
		WHERE library_id = $1::uuid AND user_id = $2::uuid`, libraryID, targetUserID, now); err != nil {
		return fmt.Errorf("revoke library membership: %w", err)
	}
	if err := revokeMemberSources(ctx, transaction, libraryID, targetUserID, now); err != nil {
		return err
	}
	if err := insertAudit(ctx, transaction, actorUserID, "", "identity.membership_revoked", "user",
		targetUserID, "success", requestID, map[string]any{"library_id": libraryID}); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit membership revocation: %w", err)
	}
	return nil
}

func requireAnotherOwner(ctx context.Context, transaction pgx.Tx, libraryID, excludedUserID string) error {
	var another bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM carlina.library_memberships
			WHERE library_id = $1::uuid AND user_id <> $2::uuid
			  AND state = 'active' AND role = 'owner'
		)`, libraryID, excludedUserID).Scan(&another); err != nil {
		return fmt.Errorf("check remaining library owners: %w", err)
	}
	if !another {
		return fmt.Errorf("%w: a library must retain at least one active owner", ErrConflict)
	}
	return nil
}

func revokeMemberSources(ctx context.Context, transaction pgx.Tx, libraryID, userID string, now any) error {
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_grants AS g
		SET state = 'revoked', grant_revision = grant_revision + 1,
			updated_at = $3, revoked_at = $3
		FROM carlina.connector_accounts AS c
		WHERE g.connector_account_id = c.connector_account_id
		  AND g.library_id = $1::uuid AND c.user_id = $2::uuid AND g.state = 'active'`,
		libraryID, userID, now); err != nil {
		return fmt.Errorf("revoke member source grants: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_objects AS o
		SET state = 'missing', missing_at = $3, updated_at = $3
		FROM carlina.connector_accounts AS c
		WHERE o.connector_account_id = c.connector_account_id
		  AND o.library_id = $1::uuid AND c.user_id = $2::uuid AND o.state = 'active'`,
		libraryID, userID, now); err != nil {
		return fmt.Errorf("hide member source objects: %w", err)
	}
	return refreshNextcloudPhotos(ctx, transaction, userID, libraryID)
}

// refreshNextcloudPhotos brings the list of photos up to date after the files of
// a person's Nextcloud accounts were hidden, in one library or, without one, in all.
func refreshNextcloudPhotos(ctx context.Context, transaction pgx.Tx, userID, libraryID string) error {
	rows, err := transaction.Query(ctx, `
		SELECT g.source_grant_id::text FROM carlina.source_grants AS g
		JOIN carlina.connector_accounts AS c ON c.connector_account_id = g.connector_account_id
		WHERE c.user_id = $1::uuid AND ($2 = '' OR g.library_id::text = $2)`, userID, libraryID)
	if err != nil {
		return fmt.Errorf("list the Nextcloud sources of a person: %w", err)
	}
	sources, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("list the Nextcloud sources of a person: %w", err)
	}
	return photos.RefreshSources(ctx, transaction, sources)
}
