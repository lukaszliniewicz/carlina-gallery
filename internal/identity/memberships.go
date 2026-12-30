package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
)

// ErrOwnFolders is the answer to a program. The folders that a member has added go with
// the membership, and nobody but the member could put them back.
var ErrOwnFolders = errors.New("folders of this person in Nextcloud would go too, so only a person can do this")

// ErrAccessChanged is the answer to somebody who has not seen how the access is now.
var ErrAccessChanged = errors.New("the access of this person has been changed since then")

// Access is what a member may do and see, as the log of changes has it.
type Access struct {
	Role              string            `json:"role"`
	LocationPrecision LocationPrecision `json:"location_precision"`
}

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
				Role: *role, LocationPrecision: LocationPrecision(*precision), Revision: *revision,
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

func (repository *Repository) SetMembership(ctx context.Context, session Session, libraryID, targetUserID string,
	input SetMembershipInput, requestID string) (Membership, error) {
	actorUserID := session.User.ID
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
		precision = LocationExact
	}
	if precision != LocationExact && precision != LocationCoarse && precision != LocationHidden {
		return Membership{}, fmt.Errorf("%w: unsupported location precision", ErrInvalidInput)
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Membership{}, fmt.Errorf("begin membership update: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.requireAdminSession(ctx, transaction, session); err != nil {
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
	var displayName string
	if err := transaction.QueryRow(ctx, `
		SELECT display_name FROM carlina.users WHERE user_id = $1::uuid AND state = 'active'`,
		targetUserID).Scan(&displayName); errors.Is(err, pgx.ErrNoRows) {
		return Membership{}, ErrInvalidInput
	} else if err != nil {
		return Membership{}, fmt.Errorf("validate membership user: %w", err)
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
	if input.Seen != nil {
		var now int64
		if priorState == "active" {
			now = priorRevision
		}
		if *input.Seen != now {
			return Membership{}, ErrAccessChanged
		}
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
	change := changelog.SettingChange{Of: changelog.Member, ID: libraryID + "/" + targetUserID, Name: libraryName + ": " + displayName,
		After: Access{role, precision}}
	if priorState == "active" {
		change.Before = Access{priorRole, LocationPrecision(priorPrecision)}
	}
	if err := changelog.LogSetting(ctx, transaction, actorUserID, session.ID, change); err != nil {
		return Membership{}, err
	}
	if err := insertAudit(ctx, transaction, actorUserID, session.ID, "identity.membership_set", "user",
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

func (repository *Repository) RevokeMembership(ctx context.Context, session Session, libraryID, targetUserID,
	requestID string) error {
	actorUserID := session.User.ID
	if !uuidPattern.MatchString(actorUserID) || !uuidPattern.MatchString(libraryID) || !uuidPattern.MatchString(targetUserID) {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin membership revocation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := lockCanonicalNextcloudSourceBindings(ctx, transaction, targetUserID, libraryID); err != nil {
		return err
	}
	if err := repository.requireAdminSession(ctx, transaction, session); err != nil {
		return err
	}
	var libraryName string
	if err := transaction.QueryRow(ctx, `
		SELECT name FROM carlina.libraries WHERE library_id = $1::uuid FOR UPDATE`, libraryID).Scan(&libraryName); errors.Is(err, pgx.ErrNoRows) {
		return ErrInvalidInput
	} else if err != nil {
		return fmt.Errorf("lock membership library: %w", err)
	}
	var before Access
	var displayName string
	if err := transaction.QueryRow(ctx, `
		SELECT membership.role, membership.location_precision, person.display_name
		FROM carlina.library_memberships AS membership JOIN carlina.users AS person USING (user_id)
		WHERE membership.library_id = $1::uuid AND membership.user_id = $2::uuid AND membership.state = 'active'
		FOR UPDATE OF membership`, libraryID, targetUserID).Scan(&before.Role, &before.LocationPrecision, &displayName); errors.Is(err, pgx.ErrNoRows) {
		return ErrConflict
	} else if err != nil {
		return fmt.Errorf("load membership for revocation: %w", err)
	}
	if session.Program != nil {
		// Whoever adds a folder holds the membership too, so this statement of its own sees
		// also one that came while this waited.
		var ownFolders bool
		if err := transaction.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT FROM carlina.source_grants AS source_grant JOIN carlina.connector_accounts AS account USING (connector_account_id)
				WHERE source_grant.library_id = $1::uuid AND source_grant.state = 'active' AND account.user_id = $2::uuid)`,
			libraryID, targetUserID).Scan(&ownFolders); err != nil {
			return fmt.Errorf("look for folders of a member: %w", err)
		}
		if ownFolders {
			return ErrOwnFolders
		}
	}
	if before.Role == MembershipRoleOwner {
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
	if err := changelog.LogSetting(ctx, transaction, actorUserID, session.ID, changelog.SettingChange{
		Of: changelog.Member, ID: libraryID + "/" + targetUserID, Name: libraryName + ": " + displayName, Before: before,
	}); err != nil {
		return err
	}
	if err := insertAudit(ctx, transaction, actorUserID, session.ID, "identity.membership_revoked", "user",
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
			SELECT 1 FROM carlina.library_memberships AS another
			JOIN carlina.users AS person ON person.user_id = another.user_id AND person.state = 'active'
			WHERE another.library_id = $1::uuid AND another.user_id <> $2::uuid
			  AND another.state = 'active' AND another.role = 'owner'
		)`, libraryID, excludedUserID).Scan(&another); err != nil {
		return fmt.Errorf("check remaining library owners: %w", err)
	}
	if !another {
		return fmt.Errorf("%w: a library must retain at least one owner who can sign in", ErrConflict)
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
	rows, err := transaction.Query(ctx, `
		SELECT g.source_grant_id::text FROM carlina.source_grants AS g
		JOIN carlina.connector_accounts AS c ON c.connector_account_id = g.connector_account_id
		WHERE g.library_id = $1::uuid AND c.user_id = $2::uuid`, libraryID, userID)
	if err != nil {
		return fmt.Errorf("list the Nextcloud sources of a person: %w", err)
	}
	sources, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("list the Nextcloud sources of a person: %w", err)
	}
	return photos.RefreshSources(ctx, transaction, sources)
}
