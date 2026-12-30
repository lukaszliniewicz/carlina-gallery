package source

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

const changeOverSampleLimit = 1000

type changeOverAuthority struct {
	BindingID   string
	LibraryID   string
	CreatedBy   string
	GrantID     string
	ConnectorID string
	OldRoot     string
	// HasRestorableTrash lets change-over refuse early when the trash still holds
	// files that can be restored, even if nothing active is left to compare.
	HasRestorableTrash bool
}

type changeOverSample struct {
	Path       string
	Bytes      *int64
	ModifiedAt *time.Time
}

func changeOverPath(oldRoot, newRoot, place string) (string, error) {
	if place == "" {
		return "", nil
	}
	if place == "/" {
		return newRoot, nil
	}
	if oldRoot == "/" {
		if newRoot == "/" {
			return place, nil
		}
		return newRoot + place, nil
	}
	if place != oldRoot && !strings.HasPrefix(place, oldRoot+"/") {
		return "", fmt.Errorf("%w: a path is outside the source root", ErrConflict)
	}
	relative := strings.TrimPrefix(place, oldRoot)
	if relative == "" {
		return newRoot, nil
	}
	if newRoot == "/" {
		return relative, nil
	}
	return newRoot + relative, nil
}

func usableLocalObjectPath(place string) bool {
	canonical, err := NormalizeSelectionPath(place)
	if err != nil || canonical != place || len(place) > maximumLocalPathBytes {
		return false
	}
	if strings.ContainsAny(place, "\\") || strings.ContainsFunc(place, func(letter rune) bool { return letter < 0x20 || letter == 0x7f }) {
		return false
	}
	if strings.Contains(place, "//") {
		return false
	}
	for _, segment := range strings.Split(strings.Trim(place, "/"), "/") {
		if segment == ".carlina-trash" {
			return false
		}
	}
	return true
}

func (repository *Repository) preauthorizeChangeOver(ctx context.Context, session identity.Session,
	bindingID string,
) (changeOverAuthority, error) {
	return repository.preauthorizeNextcloudFolder(ctx, session, bindingID, true)
}

// preauthorizeNextcloudFolder checks an administrator who looks after a Nextcloud
// source. Only a change-over needs the Nextcloud account to be their own.
func (repository *Repository) preauthorizeNextcloudFolder(ctx context.Context, session identity.Session,
	bindingID string, ownAccount bool,
) (changeOverAuthority, error) {
	var authority changeOverAuthority
	if !uuidPattern.MatchString(bindingID) {
		return authority, ErrInvalidInput
	}
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return authority, fmt.Errorf("begin change-over authorization: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, tx, session); err != nil {
		return authority, err
	}
	var kind, state string
	err = tx.QueryRow(ctx, `
		SELECT source_binding_id::text, library_id::text, created_by::text, kind, state, root_reference,
			EXISTS (SELECT FROM carlina.source_objects
				WHERE source_binding_id = $1::uuid AND mutation_state = 'trashed' AND trash_emptied_at IS NULL)
			OR EXISTS (SELECT FROM carlina.source_folders
				WHERE source_binding_id = $1::uuid AND in_trash)
		FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`, bindingID).Scan(
		&authority.BindingID, &authority.LibraryID, &authority.CreatedBy, &kind, &state, &authority.OldRoot,
		&authority.HasRestorableTrash)
	if errors.Is(err, pgx.ErrNoRows) {
		return changeOverAuthority{}, ErrNotFound
	}
	if err != nil {
		return changeOverAuthority{}, fmt.Errorf("read a source for change-over: %w", err)
	}
	if state != "active" {
		return changeOverAuthority{}, ErrNotFound
	}
	if kind != "nextcloud_dav" {
		return changeOverAuthority{}, fmt.Errorf("%w: only a source in Nextcloud can do this", ErrConflict)
	}
	var systemRole, membershipRole string
	err = tx.QueryRow(ctx, `
		SELECT person.system_role, membership.role
		FROM carlina.users AS person
		JOIN carlina.library_memberships AS membership
		  ON membership.user_id = person.user_id AND membership.library_id = $2::uuid AND membership.state = 'active'
		WHERE person.user_id = $1::uuid AND person.state = 'active'`, session.User.ID, authority.LibraryID).Scan(
		&systemRole, &membershipRole)
	if errors.Is(err, pgx.ErrNoRows) {
		return changeOverAuthority{}, ErrForbidden
	}
	if err != nil {
		return changeOverAuthority{}, fmt.Errorf("authorize a change-over: %w", err)
	}
	if systemRole != identity.SystemRoleAdmin ||
		(membershipRole != identity.MembershipRoleOwner && membershipRole != identity.MembershipRoleManager) {
		return changeOverAuthority{}, ErrForbidden
	}
	var grantState string
	var changedOver *time.Time
	var connectorOwner, provider, connectorState string
	err = tx.QueryRow(ctx, `
		SELECT source_grant.source_grant_id::text, source_grant.connector_account_id::text,
			source_grant.root_path, source_grant.state, source_grant.changed_over_at,
			account.user_id::text, account.provider, account.state
		FROM carlina.source_bindings AS binding
		JOIN carlina.source_grants AS source_grant
		  ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
		JOIN carlina.connector_accounts AS account
		  ON account.connector_account_id = source_grant.connector_account_id
		WHERE binding.source_binding_id = $1::uuid`, bindingID).Scan(
		&authority.GrantID, &authority.ConnectorID, new(string), &grantState, &changedOver,
		&connectorOwner, &provider, &connectorState)
	if errors.Is(err, pgx.ErrNoRows) {
		return changeOverAuthority{}, ErrConflict
	}
	if err != nil {
		return changeOverAuthority{}, fmt.Errorf("read the Nextcloud grant of a source: %w", err)
	}
	if grantState != "active" || changedOver != nil {
		return changeOverAuthority{}, ErrConflict
	}
	if provider != "nextcloud" || connectorState == "revoked" ||
		(ownAccount && (authority.CreatedBy != session.User.ID || connectorOwner != session.User.ID)) {
		return changeOverAuthority{}, ErrForbidden
	}
	return authority, nil
}

// normalizeChosenFolder checks the name of a configured root and the folder
// below it before anyone opens anything on the disk.
func normalizeChosenFolder(rootID, inputPath string) (string, string, error) {
	rootID = strings.TrimSpace(rootID)
	if !localRootIDPattern.MatchString(rootID) {
		return "", "", ErrInvalidInput
	}
	canonical, err := NormalizeLocalSourcePath(inputPath)
	if err != nil || canonical != inputPath {
		return "", "", ErrInvalidInput
	}
	return rootID, canonical, nil
}

type chosenFolder struct {
	root     LocalRoot
	folder   *localFolder
	identity string
}

func (chosen *chosenFolder) Close() {
	if chosen.folder != nil {
		chosen.folder.Close()
	}
}

func (coordinator *Coordinator) openChosenFolder(rootID, canonical string) (chosenFolder, error) {
	if coordinator.localRoots == nil {
		return chosenFolder{}, ErrNotFound
	}
	root, ok := coordinator.localRoots.Root(rootID)
	if !ok || root.ID != rootID {
		return chosenFolder{}, ErrNotFound
	}
	folder, err := coordinator.localRoots.openFolder(rootID, canonical)
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrLocalUnsafe) || errors.Is(err, ErrLocalPath) {
		return chosenFolder{}, ErrNotFound
	}
	if err != nil {
		return chosenFolder{}, fmt.Errorf("open the chosen folder: %w", err)
	}
	return chosenFolder{root: root, folder: folder, identity: folder.identity}, nil
}

// verifyChosenFolder makes sure the folder is still the same one after a
// comparison, before anything is saved.
func (coordinator *Coordinator) verifyChosenFolder(rootID, canonical, identity string) error {
	again, err := coordinator.openChosenFolder(rootID, canonical)
	if err != nil {
		return ErrNotFound
	}
	defer again.Close()
	if again.identity != identity {
		return ErrConflict
	}
	return nil
}

// foldersDifferTooMuch refuses a folder in which more than one in a hundred
// files are missing or different.
func foldersDifferTooMuch(look ChangeOverLook) bool {
	return (look.Missing+look.Different)*100 > look.LookedAt
}

func (coordinator *Coordinator) compareSourceFolder(ctx context.Context, bindingID, oldRoot, newRoot string,
	folder *localFolder,
) (ChangeOverLook, error) {
	var look ChangeOverLook
	if coordinator.localRoots == nil || folder == nil {
		return look, ErrNotFound
	}
	rows, err := coordinator.repository.pool.Query(ctx, `
		WITH files AS (
			SELECT path, content_length, modified_at,
				row_number() OVER (ORDER BY path, source_object_id) - 1 AS number,
				count(*) OVER () AS total
			FROM carlina.source_objects
			WHERE source_binding_id = $1::uuid AND state = 'active' AND mutation_state = 'active'
		)
		SELECT path, content_length, modified_at
		FROM files
		WHERE total <= $2 OR number = 0 OR (number * $2 / total) <> ((number - 1) * $2 / total)
		ORDER BY number
		LIMIT $2`, bindingID, changeOverSampleLimit)
	if err != nil {
		return look, fmt.Errorf("choose files to compare: %w", err)
	}
	samples, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (changeOverSample, error) {
		var sample changeOverSample
		err := row.Scan(&sample.Path, &sample.Bytes, &sample.ModifiedAt)
		return sample, err
	})
	if err != nil {
		return look, fmt.Errorf("read files to compare: %w", err)
	}
	if len(samples) == 0 {
		return look, ErrNothingToCompare
	}
	look.LookedAt = len(samples)
	for _, sample := range samples {
		mapped, mapErr := changeOverPath(oldRoot, newRoot, sample.Path)
		if mapErr != nil {
			look.Missing++
			continue
		}
		file, openErr := folder.open(mapped)
		if openErr != nil {
			// A file that cannot be read or opened counts as missing.
			look.Missing++
			continue
		}
		entry := file.entry
		_ = file.Close()
		if sample.Bytes == nil || sample.ModifiedAt == nil || entry.Size != *sample.Bytes ||
			!entry.ModifiedAt.UTC().Truncate(time.Second).Equal(sample.ModifiedAt.UTC().Truncate(time.Second)) {
			look.Different++
			continue
		}
		look.Same++
	}
	return look, nil
}

// ChangeOver turns a Nextcloud folder into a folder on this server, keeping the
// source, its files and its photos. The answer also says what the comparison found.
func (coordinator *Coordinator) ChangeOver(ctx context.Context, session identity.Session, bindingID string,
	input ChangeOverInput, requestID string,
) (ChangeOverLook, Binding, error) {
	var look ChangeOverLook
	var noBinding Binding
	authority, err := coordinator.repository.preauthorizeChangeOver(ctx, session, bindingID)
	if err != nil {
		return look, noBinding, err
	}
	rootID, canonical, err := normalizeChosenFolder(input.RootID, input.Path)
	if err != nil {
		return look, noBinding, err
	}
	if authority.HasRestorableTrash {
		return look, noBinding, ErrTrashNotEmpty
	}
	chosen, err := coordinator.openChosenFolder(rootID, canonical)
	if err != nil {
		return look, noBinding, err
	}
	defer chosen.Close()
	folderIdentity := chosen.identity
	look, err = coordinator.compareSourceFolder(ctx, authority.BindingID, authority.OldRoot, canonical, chosen.folder)
	if err != nil {
		return look, noBinding, err
	}
	if foldersDifferTooMuch(look) {
		return look, noBinding, ErrNotTheSame
	}
	err = pgx.BeginFunc(ctx, coordinator.repository.pool, func(tx pgx.Tx) error {
		if err := access.RequireSession(ctx, tx, session.User.ID, session.ID); err != nil {
			if errors.Is(err, access.ErrSignedOut) {
				return ErrForbidden
			}
			return fmt.Errorf("check the session of a change-over: %w", err)
		}
		if err := identity.LockNextcloudConnectorMutation(ctx, tx, authority.ConnectorID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, $2))`,
			authority.LibraryID+":"+rootID, grantAdvisorySeed); err != nil {
			return fmt.Errorf("lock local source binding namespace: %w", err)
		}
		var kind, state, libraryID, createdBy, oldRoot, grantID string
		if err := tx.QueryRow(ctx, `
			SELECT kind, state, library_id::text, created_by::text, root_reference,
				COALESCE(nextcloud_source_grant_id::text, '')
			FROM carlina.source_bindings
			WHERE source_binding_id = $1::uuid FOR UPDATE`, bindingID).Scan(
			&kind, &state, &libraryID, &createdBy, &oldRoot, &grantID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("lock a source for change-over: %w", err)
		}
		if state != "active" {
			return ErrNotFound
		}
		if kind != "nextcloud_dav" || grantID == "" || grantID != authority.GrantID ||
			libraryID != authority.LibraryID || createdBy != authority.CreatedBy ||
			oldRoot != authority.OldRoot {
			return ErrConflict
		}
		var systemRole, membershipRole, membershipState string
		if err := tx.QueryRow(ctx, `
			SELECT person.system_role, membership.role, membership.state
			FROM carlina.users AS person
			JOIN carlina.library_memberships AS membership
			  ON membership.user_id = person.user_id AND membership.library_id = $2::uuid
			WHERE person.user_id = $1::uuid AND person.state = 'active'
			FOR SHARE OF person, membership`, session.User.ID, libraryID).Scan(
			&systemRole, &membershipRole, &membershipState); errors.Is(err, pgx.ErrNoRows) {
			return ErrForbidden
		} else if err != nil {
			return fmt.Errorf("lock the person of a change-over: %w", err)
		}
		if systemRole != identity.SystemRoleAdmin || membershipState != "active" ||
			(membershipRole != identity.MembershipRoleOwner && membershipRole != identity.MembershipRoleManager) {
			return ErrForbidden
		}
		var grantConnector, grantState, grantRoot string
		var changedOver *time.Time
		if err := tx.QueryRow(ctx, `
			SELECT connector_account_id::text, state, root_path, changed_over_at
			FROM carlina.source_grants
			WHERE source_grant_id = $1::uuid FOR UPDATE`, grantID).Scan(
			&grantConnector, &grantState, &grantRoot, &changedOver); errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		} else if err != nil {
			return fmt.Errorf("lock the Nextcloud grant of a change-over: %w", err)
		}
		if grantConnector != authority.ConnectorID || grantState != "active" || changedOver != nil || grantRoot != oldRoot {
			return ErrConflict
		}
		var connectorOwner, provider, connectorState string
		if err := tx.QueryRow(ctx, `
			SELECT user_id::text, provider, state
			FROM carlina.connector_accounts
			WHERE connector_account_id = $1::uuid FOR SHARE`, authority.ConnectorID).Scan(
			&connectorOwner, &provider, &connectorState); errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		} else if err != nil {
			return fmt.Errorf("lock the Nextcloud account of a change-over: %w", err)
		}
		if connectorOwner != session.User.ID || provider != "nextcloud" || connectorState == "revoked" {
			return ErrForbidden
		}
		rows, err := tx.Query(ctx, `
			SELECT source_binding_id::text, local_root_path
			FROM carlina.source_bindings
			WHERE library_id = $1::uuid AND kind = 'local_readonly' AND root_reference = $2
			  AND state = 'active' AND source_binding_id <> $3::uuid
			ORDER BY source_binding_id FOR UPDATE`, libraryID, rootID, bindingID)
		if err != nil {
			return fmt.Errorf("lock local folders beside the chosen one: %w", err)
		}
		var otherID, otherPath string
		if _, err := pgx.ForEachRow(rows, []any{&otherID, &otherPath}, func() error {
			if pathsOverlap(otherPath, canonical) {
				return fmt.Errorf("%w: this folder, or one above or below it, is already in the library", ErrConflict)
			}
			return nil
		}); err != nil {
			return err
		}
		if err := coordinator.verifyChosenFolder(rootID, canonical, folderIdentity); err != nil {
			return err
		}
		var busy bool
		if err := tx.QueryRow(ctx, `
			SELECT
				EXISTS (SELECT FROM carlina.source_objects
					WHERE source_binding_id = $1::uuid AND mutation_state IN ('trash_pending', 'restore_pending'))
				OR EXISTS (SELECT FROM carlina.file_moves
					WHERE done_at IS NULL AND source_binding_id IN (SELECT carlina.same_files($1::uuid)))
				OR EXISTS (
					SELECT FROM carlina.nextcloud_mutation_targets AS target
					LEFT JOIN carlina.nextcloud_mutation_remote_states AS remote ON remote.mutation_id = target.mutation_id
					LEFT JOIN carlina.nextcloud_mutation_credential_holds AS hold ON hold.mutation_id = target.mutation_id
					WHERE target.source_binding_id = $1::uuid
					  AND (COALESCE(remote.state, '') IN ('request_started', 'reconcile_required') OR hold.released_at IS NULL)
				)
				OR EXISTS (
					SELECT FROM carlina.upload_intents
					WHERE source_binding_id = $1::uuid AND destination_kind = 'nextcloud_dav'
					  AND (remote_outcome = 'pending' OR state IN ('receiving', 'publishing', 'inspecting', 'reconciling'))
				)
				OR EXISTS (
					SELECT FROM carlina.source_assets AS attached
					JOIN carlina.assets AS photo ON photo.asset_id = attached.asset_id AND photo.library_id = attached.library_id
					WHERE attached.source_binding_id = $1::uuid
					  AND photo.state IN ('trash_pending', 'restore_pending', 'purge_pending')
				)`, bindingID).Scan(&busy); err != nil {
			return fmt.Errorf("look for work of a source that is under way: %w", err)
		}
		if busy {
			return ErrStillBusy
		}
		var trash bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT FROM carlina.source_objects
					WHERE source_binding_id = $1::uuid AND mutation_state = 'trashed' AND trash_emptied_at IS NULL)
				OR EXISTS (SELECT FROM carlina.source_folders
					WHERE source_binding_id = $1::uuid AND in_trash)`, bindingID).Scan(&trash); err != nil {
			return fmt.Errorf("look into the trash of a source: %w", err)
		}
		if trash {
			return ErrTrashNotEmpty
		}
		var unusable int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM carlina.source_objects
			WHERE source_binding_id = $1::uuid AND state = 'active' AND mutation_state = 'active'
			  AND NOT carlina.local_object_path_usable(carlina.changed_over_path($2, $3, path))`,
			bindingID, oldRoot, canonical).Scan(&unusable); err != nil {
			return fmt.Errorf("count names that a local folder cannot keep: %w", err)
		}
		if unusable > 0 {
			return &UnusableNamesError{Files: unusable}
		}
		if _, err := tx.Exec(ctx, `SET CONSTRAINTS carlina.source_assets_dav_source_identity_fk DEFERRED`); err != nil {
			return fmt.Errorf("defer the source identity check: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE carlina.source_grants
			SET state = 'revoked', revoked_at = clock_timestamp(), updated_at = clock_timestamp(),
				changed_over_at = clock_timestamp(), grant_revision = grant_revision + 1
			WHERE source_grant_id = $1::uuid AND state = 'active'`, grantID); err != nil {
			return fmt.Errorf("mark the Nextcloud grant as changed over: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE carlina.source_bindings
			SET state = 'active', kind = 'local_readonly', nextcloud_source_grant_id = NULL,
				disk_root_reference = NULL, disk_path = NULL,
				root_reference = $2, local_root_path = $3, local_folder_identity = $4,
				may_change = FALSE, authority_revision = authority_revision + 1, updated_at = clock_timestamp(),
				next_scan_at = clock_timestamp(), full_check_at = NULL,
				scan_started_at = NULL, scan_finished_at = NULL, folders_left = NULL,
				unavailable_since = NULL, unavailable_reason = NULL, trash_checked_at = NULL,
				changes_after_seconds = NULL, compare_in_whole_seconds = TRUE,
				waiting = 0, failed = 0, skipped = '[]'
			WHERE source_binding_id = $1::uuid`, bindingID, rootID, canonical, folderIdentity); err != nil {
			return fmt.Errorf("change the kind of a source: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			WITH mapped AS (
				SELECT folder_id, carlina.changed_over_path($2, $3, path) AS new_path
				FROM carlina.source_folders WHERE source_binding_id = $1::uuid
			)
			UPDATE carlina.source_folders AS folder
			SET path = mapped.new_path,
				external_id = CASE WHEN folder.parent_id IS NULL THEN $4
					ELSE 'local-v2-' || encode(sha256(convert_to('changed-over-folder', 'UTF8') || decode('00', 'hex') || convert_to(folder.folder_id::text, 'UTF8')), 'hex') END,
				etag = '', listed_etag = NULL, tried_at = NULL, absent_since = NULL,
				external_storage = FALSE, in_trash = FALSE, skipped = '[]'
			FROM mapped WHERE folder.folder_id = mapped.folder_id`, bindingID, oldRoot, canonical,
			cmp.Or(folderIdentity, localPathIdentity(canonical))); err != nil {
			return fmt.Errorf("rewrite the folders of a source: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			WITH first AS (
				SELECT *, carlina.changed_over_path($2, $3, path) AS mapped_path
				FROM carlina.source_objects WHERE source_binding_id = $1::uuid
			), calc AS (
				SELECT *,
					CASE WHEN carlina.local_object_path_usable(mapped_path) THEN mapped_path
						ELSE (CASE WHEN $3 = '/' THEN '' ELSE $3 END) || '/.unusable-' || source_object_id::text END AS final_path
				FROM first
			), final AS (
				SELECT *,
					CASE WHEN state = 'active' AND mutation_state = 'active'
						THEN 'local-v2-' || encode(sha256(convert_to('path', 'UTF8') || decode('00', 'hex') || convert_to(final_path, 'UTF8')), 'hex')
						ELSE 'local-v2-' || encode(sha256(convert_to('changed-over', 'UTF8') || decode('00', 'hex') || convert_to(source_object_id::text, 'UTF8')), 'hex') END AS new_identity,
					CASE WHEN mutation_state = 'trashed' AND trash_emptied_at IS NOT NULL
						THEN COALESCE(etag, '"local-v2-changed-over"') ELSE NULL END AS new_etag,
					(CASE WHEN $3 = '/' THEN '' ELSE $3 END) || '/.carlina-trash/.changed-over-' || source_object_id::text AS new_trash_path
				FROM calc
			)
			UPDATE carlina.source_objects AS file
			SET path = final.final_path, external_id = final.new_identity, identity_kind = 'local_statx',
				etag = final.new_etag, permissions = NULL, source_grant_id = NULL, connector_account_id = NULL,
				trash_path = CASE WHEN file.mutation_state = 'trashed' AND file.trash_emptied_at IS NOT NULL
					THEN final.new_trash_path ELSE NULL END,
				moving_to = NULL, absent_since = NULL, failed_etag = NULL, failure = NULL, failed_at = NULL,
				handled_version = CASE WHEN file.handled_version IS NOT DISTINCT FROM file.version
					THEN COALESCE(file.content_length::text, '') || ' '
						|| COALESCE(EXTRACT(epoch FROM file.modified_at AT TIME ZONE 'UTC')::text, final.new_etag, '') || ' '
						|| COALESCE(file.media_type, '') || ' ' || final.new_identity
					ELSE file.handled_version END
			FROM final WHERE file.source_object_id = final.source_object_id`, bindingID, oldRoot, canonical); err != nil {
			return fmt.Errorf("rewrite the files of a source: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE carlina.source_assets
			SET source_grant_id = NULL, connector_account_id = NULL
			WHERE source_binding_id = $1::uuid AND (source_grant_id IS NOT NULL OR connector_account_id IS NOT NULL)`, bindingID); err != nil {
			return fmt.Errorf("remove Nextcloud provenance from the photos of a source: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			WITH mapped AS (
				SELECT move_id,
					ARRAY(SELECT carlina.changed_over_path($2, $3, place) FROM unnest(from_paths) WITH ORDINALITY AS p(place, number) ORDER BY number) AS from_paths,
					ARRAY(SELECT carlina.changed_over_path($2, $3, place) FROM unnest(to_paths) WITH ORDINALITY AS p(place, number) ORDER BY number) AS to_paths,
					ARRAY(SELECT carlina.changed_over_path($2, $3, place) FROM unnest(via_paths) WITH ORDINALITY AS p(place, number) ORDER BY number) AS via_paths
				FROM carlina.file_moves
				WHERE source_binding_id = $1::uuid AND done_at IS NOT NULL
			)
			UPDATE carlina.file_moves AS move
			SET from_paths = mapped.from_paths, to_paths = mapped.to_paths, via_paths = mapped.via_paths
			FROM mapped WHERE move.move_id = mapped.move_id`, bindingID, oldRoot, canonical); err != nil {
			return fmt.Errorf("rewrite recent moves of a source: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM carlina.unheard_changes WHERE source_binding_id = $1::uuid`, bindingID); err != nil {
			return fmt.Errorf("forget what a Nextcloud folder was to hear: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO carlina.change_listeners AS listener (source_binding_id, connector_account_id, nextcloud_path)
			VALUES ($1::uuid, $2::uuid, $3)
			ON CONFLICT (source_binding_id) DO UPDATE
			SET connector_account_id = EXCLUDED.connector_account_id, nextcloud_path = EXCLUDED.nextcloud_path,
				worked_at = NULL, problem = NULL, failures = 0, next_try_at = clock_timestamp()`,
			bindingID, authority.ConnectorID, oldRoot); err != nil {
			return fmt.Errorf("remember the Nextcloud folder of a changed-over source: %w", err)
		}
		if err := insertAudit(ctx, tx, session, libraryID, "source.binding_changed_over", "source_binding",
			bindingID, requestID, map[string]any{"from": "nextcloud_dav", "to": "local_readonly"}); err != nil {
			return err
		}
		binding, err := queryBinding(ctx, tx, bindingID)
		if err != nil {
			return err
		}
		binding.seenBy(session.User.ID)
		binding.RootLabel = chosen.root.Label
		noBinding = binding
		return nil
	})
	if err != nil {
		return look, Binding{}, err
	}
	return look, noBinding, nil
}
