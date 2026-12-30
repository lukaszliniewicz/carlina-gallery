package source

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
)

const (
	grantAdvisorySeed       int64 = 0x4361726c536f75
	selectionAdvisorySeed   int64 = 0x4361726c53656c
	selectionActivationPage       = 500
)

var (
	uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

type Repository struct {
	pool *pgxpool.Pool
	jobs *jobs.Repository
	now  func() time.Time
}

func NewRepository(pool *pgxpool.Pool) (*Repository, error) {
	if pool == nil {
		return nil, fmt.Errorf("source repository requires a database pool")
	}
	jobRepository, err := jobs.New(pool, jobs.Options{})
	if err != nil {
		return nil, fmt.Errorf("prepare source job repository: %w", err)
	}
	return &Repository{pool: pool, jobs: jobRepository, now: time.Now}, nil
}

func (repository *Repository) listBindings(ctx context.Context, session identity.Session) ([]Binding, error) {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin source binding listing: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return nil, err
	}
	// A Nextcloud account whose password was refused keeps its sources, so that its
	// owner can see what is wrong.
	rows, err := transaction.Query(ctx, bindingSelect+`
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = binding.library_id
		 AND membership.user_id = $1::uuid AND membership.state = 'active'
		JOIN carlina.library_memberships AS creator_membership
		  ON creator_membership.library_id = binding.library_id
		 AND creator_membership.user_id = binding.created_by AND creator_membership.state = 'active'
		WHERE binding.state = 'active'
		  AND creator_membership.role IN ('owner', 'manager', 'contributor')
		  AND (binding.kind = 'local_readonly' OR (
			binding.created_by = $1::uuid AND source_grant.state = 'active' AND connector.state <> 'revoked'))
		ORDER BY library.name, binding.kind, binding.root_reference, binding.source_binding_id
	`, session.User.ID)
	if err != nil {
		return nil, fmt.Errorf("list source bindings: %w", err)
	}
	defer rows.Close()
	bindings := make([]Binding, 0)
	for rows.Next() {
		binding, scanErr := scanBinding(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan source binding: %w", scanErr)
		}
		binding.seenBy(session.User.ID)
		bindings = append(bindings, binding)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate source bindings: %w", err)
	}
	if session.Program == nil {
		if err := addOtherLibraries(ctx, transaction, session.User.ID, bindings); err != nil {
			return nil, err
		}
		if err := addNextcloudFolders(ctx, transaction, session.User.ID, bindings); err != nil {
			return nil, err
		}
		if err := addDiskCopies(ctx, transaction, session.User.ID, bindings); err != nil {
			return nil, err
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit source binding listing: %w", err)
	}
	return bindings, nil
}

// addDiskCopies says which Nextcloud sources read their files from a folder on
// this server too. Only somebody who may change that sees it.
func addDiskCopies(ctx context.Context, transaction pgx.Tx, userID string, bindings []Binding) error {
	rows, _ := transaction.Query(ctx, `
		SELECT binding.source_binding_id::text, binding.disk_root_reference, binding.disk_path
		FROM carlina.source_bindings AS binding
		JOIN carlina.library_memberships AS member
		  ON member.library_id = binding.library_id AND member.user_id = $1::uuid
		JOIN carlina.users AS person ON person.user_id = member.user_id
		WHERE binding.kind = 'nextcloud_dav' AND binding.state = 'active'
		  AND binding.disk_root_reference IS NOT NULL AND binding.disk_path IS NOT NULL
		  AND member.state = 'active' AND member.role IN ($2, $3) AND person.system_role = $4
		ORDER BY binding.source_binding_id`, userID, identity.MembershipRoleOwner, identity.MembershipRoleManager,
		identity.SystemRoleAdmin)
	var sourceID, rootID, path string
	if _, err := pgx.ForEachRow(rows, []any{&sourceID, &rootID, &path}, func() error {
		if index := slices.IndexFunc(bindings, func(binding Binding) bool { return binding.ID == sourceID }); index >= 0 {
			// ListBindings replaces the root reference with its configured label.
			bindings[index].DiskCopy = &DiskCopy{RootLabel: rootID, Path: path}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("look for disk copies of sources: %w", err)
	}
	return nil
}

// addNextcloudFolders says which Nextcloud folder shows the same files as a folder
// of the server. Only somebody who decides about MayChange sees it.
func addNextcloudFolders(ctx context.Context, transaction pgx.Tx, userID string, bindings []Binding) error {
	rows, _ := transaction.Query(ctx, `
		SELECT listener.source_binding_id::text, account.connector_account_id::text,
			COALESCE(NULLIF(account.display_name, ''), account.login_name), listener.nextcloud_path,
			listener.worked_at, COALESCE(listener.problem, '')
		FROM carlina.change_listeners AS listener
		JOIN carlina.source_bindings AS source ON source.source_binding_id = listener.source_binding_id
		JOIN carlina.connector_accounts AS account ON account.connector_account_id = listener.connector_account_id
		JOIN carlina.library_memberships AS member ON member.library_id = source.library_id AND member.user_id = $1::uuid
		JOIN carlina.users AS person ON person.user_id = member.user_id
		WHERE listener.source_binding_id IS NOT NULL AND source.kind = 'local_readonly'
		  AND source.state = 'active' AND source.may_change
		  AND member.state = 'active' AND member.role IN ($2, $3) AND person.system_role = $4
		ORDER BY listener.source_binding_id`, userID, identity.MembershipRoleOwner, identity.MembershipRoleManager,
		identity.SystemRoleAdmin)
	var sourceID string
	var folder NextcloudFolder
	if _, err := pgx.ForEachRow(rows, []any{&sourceID, &folder.ConnectorAccountID, &folder.Account, &folder.Path,
		&folder.WorkedAt, &folder.Problem}, func() error {
		if index := slices.IndexFunc(bindings, func(binding Binding) bool { return binding.ID == sourceID }); index >= 0 {
			copy := folder
			bindings[index].NextcloudFolder = &copy
		}
		return nil
	}); err != nil {
		return fmt.Errorf("look for Nextcloud folders of sources: %w", err)
	}
	return nil
}

// addOtherLibraries says which other libraries have the folder of a source, a part of it
// or a folder around it. It is for whoever may let the gallery change the folder, because
// their photos can go to the trash then too.
func addOtherLibraries(ctx context.Context, transaction pgx.Tx, userID string, bindings []Binding) error {
	rows, _ := transaction.Query(ctx, `
		SELECT source.source_binding_id::text, array_agg(DISTINCT library.name ORDER BY library.name)
		FROM carlina.source_bindings AS source
		JOIN carlina.library_memberships AS member ON member.library_id = source.library_id AND member.user_id = $1::uuid
		JOIN carlina.users AS person ON person.user_id = member.user_id
		JOIN carlina.source_bindings AS other ON other.root_reference = source.root_reference AND other.library_id <> source.library_id
		JOIN carlina.libraries AS library ON library.library_id = other.library_id
		WHERE source.kind = 'local_readonly' AND source.state = 'active' AND other.kind = 'local_readonly' AND other.state = 'active'
		  AND member.state = 'active' AND member.role IN ($2, $3) AND person.system_role = $4
		  AND (starts_with(rtrim(other.local_root_path, '/') || '/', rtrim(source.local_root_path, '/') || '/')
			OR starts_with(rtrim(source.local_root_path, '/') || '/', rtrim(other.local_root_path, '/') || '/'))
		GROUP BY source.source_binding_id`, userID, identity.MembershipRoleOwner, identity.MembershipRoleManager, identity.SystemRoleAdmin)
	var sourceID string
	var libraries []string
	if _, err := pgx.ForEachRow(rows, []any{&sourceID, &libraries}, func() error {
		if index := slices.IndexFunc(bindings, func(binding Binding) bool { return binding.ID == sourceID }); index >= 0 {
			bindings[index].AlsoIn = libraries
		}
		return nil
	}); err != nil {
		return fmt.Errorf("look for other libraries with the same folder: %w", err)
	}
	return nil
}

func (repository *Repository) createLocalBinding(ctx context.Context, session identity.Session,
	input CreateLocalBindingInput, root LocalRoot, requestID string,
) (CreateBindingResult, error) {
	input.LibraryID = strings.ToLower(strings.TrimSpace(input.LibraryID))
	input.RootID = strings.TrimSpace(input.RootID)
	if !uuidPattern.MatchString(input.LibraryID) || input.RootID == "" || input.RootID != root.ID ||
		!localRootIDPattern.MatchString(input.RootID) {
		return CreateBindingResult{}, ErrInvalidInput
	}
	canonicalRootPath, err := NormalizeLocalSourcePath(input.RootPath)
	if err != nil || canonicalRootPath != input.RootPath {
		return CreateBindingResult{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return CreateBindingResult{}, fmt.Errorf("begin local source binding creation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return CreateBindingResult{}, err
	}
	var systemRole, membershipRole string
	err = transaction.QueryRow(ctx, `
		SELECT user_record.system_role, membership.role
		FROM carlina.users AS user_record
		JOIN carlina.library_memberships AS membership
		  ON membership.user_id = user_record.user_id
		WHERE user_record.user_id = $1::uuid AND user_record.state = 'active'
		  AND membership.library_id = $2::uuid AND membership.state = 'active'
		FOR KEY SHARE OF user_record, membership
	`, session.User.ID, input.LibraryID).Scan(&systemRole, &membershipRole)
	if errors.Is(err, pgx.ErrNoRows) {
		return CreateBindingResult{}, ErrForbidden
	}
	if err != nil {
		return CreateBindingResult{}, fmt.Errorf("authorize local source binding creation: %w", err)
	}
	if systemRole != identity.SystemRoleAdmin ||
		(membershipRole != identity.MembershipRoleOwner && membershipRole != identity.MembershipRoleManager) {
		return CreateBindingResult{}, ErrForbidden
	}
	if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, $2))`,
		input.LibraryID+":"+input.RootID, grantAdvisorySeed); err != nil {
		return CreateBindingResult{}, fmt.Errorf("lock local source binding namespace: %w", err)
	}
	rows, _ := transaction.Query(ctx, `
		SELECT source_binding_id::text, local_root_path
		FROM carlina.source_bindings
		WHERE library_id = $1::uuid AND kind = 'local_readonly' AND root_reference = $2 AND state = 'active'
		ORDER BY source_binding_id FOR UPDATE`, input.LibraryID, input.RootID)
	var bindingID, otherID, otherPath string
	overlaps := false
	if _, err := pgx.ForEachRow(rows, []any{&otherID, &otherPath}, func() error {
		if otherPath == canonicalRootPath {
			bindingID = otherID
		}
		overlaps = overlaps || pathsOverlap(otherPath, canonicalRootPath)
		return nil
	}); err != nil {
		return CreateBindingResult{}, fmt.Errorf("look for folders of the library on the same disk: %w", err)
	}
	created := false
	if bindingID != "" {
		// It is there already.
	} else if overlaps {
		return CreateBindingResult{}, fmt.Errorf("%w: this folder, or one above or below it, is already in the library", ErrConflict)
	} else if bindingID, err = reviveLocalBinding(ctx, transaction, input, session.User.ID); err != nil {
		return CreateBindingResult{}, err
	} else if bindingID != "" {
		created = true
		input.Selection = cmp.Or(input.Selection, &everything)
	} else {
		var policyID string
		if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&bindingID); err != nil {
			return CreateBindingResult{}, fmt.Errorf("allocate local source binding identity: %w", err)
		}
		if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&policyID); err != nil {
			return CreateBindingResult{}, fmt.Errorf("allocate local source selection policy identity: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.source_bindings (
				source_binding_id, library_id, kind, root_reference, local_root_path, local_folder_identity,
				state, active_policy_id, selection_generation, created_by, provenance
			) VALUES ($1::uuid, $2::uuid, 'local_readonly', $3, $4, $5, 'active', $6::uuid, 1, $7::uuid, 'operator-manifest')
		`, bindingID, input.LibraryID, input.RootID, canonicalRootPath, input.folderIdentity, policyID, session.User.ID); err != nil {
			return CreateBindingResult{}, fmt.Errorf("create local source binding: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.source_selection_policies (
				policy_id, source_binding_id, version, name, default_action, case_mode,
				definition_digest, created_by
			) VALUES ($1::uuid, $2::uuid, 1, 'All folders', 'include', 'sensitive',
				'e546332b72dbb9c048b90c8b99e22f228607fab3f96ac288c6925b69a80387ff', $3::uuid)
		`, policyID, bindingID, session.User.ID); err != nil {
			return CreateBindingResult{}, fmt.Errorf("create local source default selection policy: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.source_selection_activations (
				source_binding_id, previous_policy_id, new_policy_id, generation, activated_by, request_id
			) VALUES ($1::uuid, NULL, $2::uuid, 1, $3::uuid, 'local-source-initial')
		`, bindingID, policyID, session.User.ID); err != nil {
			return CreateBindingResult{}, fmt.Errorf("activate local source default selection policy: %w", err)
		}
		created = true
	}
	if created {
		if err := insertAudit(ctx, transaction, session, input.LibraryID, "source.binding_created", "source_binding",
			bindingID, requestID, map[string]any{"kind": "local_readonly", "root_id": input.RootID}); err != nil {
			return CreateBindingResult{}, err
		}
		if err := repository.selectFromNew(ctx, transaction, session, bindingID, input.Selection, requestID); err != nil {
			return CreateBindingResult{}, err
		}
		if err := logFolder(ctx, transaction, session, bindingID, true); err != nil {
			return CreateBindingResult{}, err
		}
	}
	binding, err := queryBinding(ctx, transaction, bindingID)
	if err != nil {
		return CreateBindingResult{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return CreateBindingResult{}, fmt.Errorf("commit local source binding creation: %w", err)
	}
	binding.seenBy(session.User.ID)
	binding.RootLabel = root.Label
	return CreateBindingResult{Binding: binding, Created: created}, nil
}

// reviveLocalBinding brings a folder back that was removed from the library, if there is
// one. Its photos then keep their albums, tags and corrections, as those of a folder in
// Nextcloud do. It belongs to whoever adds it, because the person from before may have
// left the library.
func reviveLocalBinding(ctx context.Context, transaction pgx.Tx, input CreateLocalBindingInput, userID string) (id string, err error) {
	err = transaction.QueryRow(ctx, `
		UPDATE carlina.source_bindings
		SET state = 'active', authority_revision = authority_revision + 1, local_folder_identity = $4, created_by = $5::uuid, updated_at = clock_timestamp(),
			next_scan_at = clock_timestamp(), full_check_at = NULL, unavailable_since = NULL, unavailable_reason = NULL
		WHERE source_binding_id = (
			SELECT source_binding_id FROM carlina.source_bindings
			WHERE library_id = $1::uuid AND kind = 'local_readonly' AND root_reference = $2 AND local_root_path = $3 AND state = 'revoked'
			ORDER BY updated_at DESC LIMIT 1)
		RETURNING source_binding_id::text`, input.LibraryID, input.RootID, input.RootPath, input.folderIdentity, userID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("bring a removed folder back: %w", err)
	}
	return id, nil
}

func (repository *Repository) revokeBinding(ctx context.Context, session identity.Session, bindingID, requestID string) error {
	if !uuidPattern.MatchString(bindingID) {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin source binding revocation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return err
	}
	kind, libraryID, administers, err := lockBinding(ctx, transaction, session.User.ID, bindingID)
	if err != nil {
		return err
	}
	if kind == "nextcloud_dav" {
		if err := transaction.Rollback(ctx); err != nil {
			return fmt.Errorf("release generic source binding lock before DAV revocation: %w", err)
		}
		return repository.revokeGrant(ctx, session, bindingID, requestID)
	}
	if kind != "local_readonly" || !administers {
		return ErrForbidden
	}
	if err := logFolder(ctx, transaction, session, bindingID, false); err != nil {
		return err
	}
	now := repository.now().UTC()
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_bindings
		SET state = 'revoked', may_change = FALSE, authority_revision = authority_revision + 1, updated_at = $2
		WHERE source_binding_id = $1::uuid`, bindingID, now); err != nil {
		return fmt.Errorf("revoke local source binding: %w", err)
	}
	if _, err := transaction.Exec(ctx, `DELETE FROM carlina.change_listeners WHERE source_binding_id = $1::uuid`, bindingID); err != nil {
		return fmt.Errorf("tell Nextcloud nothing more: %w", err)
	}
	if _, err := transaction.Exec(ctx, `DELETE FROM carlina.unheard_changes WHERE source_binding_id = $1::uuid`, bindingID); err != nil {
		return fmt.Errorf("forget what was waiting for others: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_objects SET state = 'missing', missing_at = $2, updated_at = $2
		WHERE source_binding_id = $1::uuid AND state = 'active'
	`, bindingID, now); err != nil {
		return fmt.Errorf("hide revoked local source objects: %w", err)
	}
	if err := photos.RefreshSources(ctx, transaction, []string{bindingID}); err != nil {
		return err
	}
	if err := insertAudit(ctx, transaction, session, libraryID, "source.binding_revoked", "source_binding",
		bindingID, requestID, map[string]any{"kind": kind}); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit local source binding revocation: %w", err)
	}
	return nil
}

// lockBinding locks a source for one of the people of its library. The person
// administers it as a folder on this server if they administer both the gallery and
// the library.
func lockBinding(ctx context.Context, transaction pgx.Tx, userID, bindingID string) (kind, libraryID string, administers bool, err error) {
	err = transaction.QueryRow(ctx, `
		SELECT binding.kind, binding.library_id::text, user_record.system_role = $3 AND membership.role IN ($4, $5)
		FROM carlina.source_bindings AS binding
		JOIN carlina.users AS user_record ON user_record.user_id = $2::uuid
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = binding.library_id AND membership.user_id = user_record.user_id
		WHERE binding.source_binding_id = $1::uuid AND binding.state = 'active'
		  AND user_record.state = 'active' AND membership.state = 'active'
		FOR UPDATE OF binding, membership
		FOR SHARE OF user_record`, bindingID, userID,
		identity.SystemRoleAdmin, identity.MembershipRoleOwner, identity.MembershipRoleManager).Scan(&kind, &libraryID, &administers)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, ErrNotFound
	}
	if err != nil {
		return "", "", false, fmt.Errorf("authorize somebody for a source: %w", err)
	}
	return kind, libraryID, administers, nil
}

func (repository *Repository) createGrant(ctx context.Context, session identity.Session, input CreateGrantInput,
	requestID string) (CreateGrantResult, error) {
	input, err := normalizeCreateGrant(input)
	if err != nil {
		return CreateGrantResult{}, err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return CreateGrantResult{}, fmt.Errorf("begin source grant creation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := identity.LockNextcloudConnectorMutation(ctx, transaction, input.ConnectorAccountID); err != nil {
		return CreateGrantResult{}, err
	}
	if err := lockNextcloudConnectorBindings(ctx, transaction, input.ConnectorAccountID); err != nil {
		return CreateGrantResult{}, err
	}
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return CreateGrantResult{}, err
	}
	var membershipRole string
	if err := transaction.QueryRow(ctx, `
		SELECT role FROM carlina.library_memberships
		WHERE library_id = $1::uuid AND user_id = $2::uuid AND state = 'active'
		FOR KEY SHARE`, input.LibraryID, session.User.ID).Scan(&membershipRole); errors.Is(err, pgx.ErrNoRows) {
		return CreateGrantResult{}, ErrForbidden
	} else if err != nil {
		return CreateGrantResult{}, fmt.Errorf("load source library membership: %w", err)
	}
	if !roleMayContribute(membershipRole) {
		return CreateGrantResult{}, ErrForbidden
	}
	var connectorState string
	if err := transaction.QueryRow(ctx, `
		SELECT c.state FROM carlina.connector_accounts AS c
		WHERE c.connector_account_id = $1::uuid AND c.user_id = $2::uuid AND c.provider = 'nextcloud'
		  AND EXISTS (
			SELECT 1 FROM carlina.connector_credentials AS k
			WHERE k.connector_account_id = c.connector_account_id
			  AND k.secret_kind = 'app_password' AND k.state = 'active'
		  )
		FOR UPDATE OF c`, input.ConnectorAccountID, session.User.ID).Scan(&connectorState); errors.Is(err, pgx.ErrNoRows) {
		return CreateGrantResult{}, ErrForbidden
	} else if err != nil {
		return CreateGrantResult{}, fmt.Errorf("load source connector: %w", err)
	}
	if connectorState != "active" {
		return CreateGrantResult{}, ErrConflict
	}
	if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, $2))`,
		input.ConnectorAccountID+":"+input.LibraryID, grantAdvisorySeed); err != nil {
		return CreateGrantResult{}, fmt.Errorf("lock source grant namespace: %w", err)
	}
	rows, err := transaction.Query(ctx, `
		SELECT source_grant_id::text, root_path, state
		FROM carlina.source_grants
		WHERE connector_account_id = $1::uuid AND library_id = $2::uuid
		  AND changed_over_at IS NULL
		FOR UPDATE`, input.ConnectorAccountID, input.LibraryID)
	if err != nil {
		return CreateGrantResult{}, fmt.Errorf("inspect source grant roots: %w", err)
	}
	var exactID, exactState string
	for rows.Next() {
		var grantID, rootPath, state string
		if err := rows.Scan(&grantID, &rootPath, &state); err != nil {
			rows.Close()
			return CreateGrantResult{}, fmt.Errorf("scan source grant root: %w", err)
		}
		if rootPath == input.RootPath {
			exactID, exactState = grantID, state
			continue
		}
		if state == "active" && pathsOverlap(rootPath, input.RootPath) {
			rows.Close()
			return CreateGrantResult{}, fmt.Errorf("%w: source roots for one connector and library must not overlap", ErrConflict)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return CreateGrantResult{}, fmt.Errorf("inspect source grant roots: %w", err)
	}
	rows.Close()
	created := false
	grantID := exactID
	if exactID == "" {
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.source_grants (connector_account_id, library_id, root_path)
			VALUES ($1::uuid, $2::uuid, $3)
			RETURNING source_grant_id::text`, input.ConnectorAccountID, input.LibraryID, input.RootPath).Scan(&grantID); err != nil {
			return CreateGrantResult{}, fmt.Errorf("create source grant: %w", err)
		}
		created = true
	} else if exactState == "revoked" {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_grants
			SET state = 'active', grant_revision = grant_revision + 1,
				updated_at = clock_timestamp(), revoked_at = NULL
			WHERE source_grant_id = $1::uuid`, exactID); err != nil {
			return CreateGrantResult{}, fmt.Errorf("restore source grant: %w", err)
		}
		if command, err := transaction.Exec(ctx, `
			UPDATE carlina.source_bindings AS binding
			SET state = 'active', authority_revision = source_grant.grant_revision, updated_at = source_grant.updated_at,
				next_scan_at = clock_timestamp(), full_check_at = NULL, unavailable_since = NULL, unavailable_reason = NULL
			FROM carlina.source_grants AS source_grant
			WHERE binding.nextcloud_source_grant_id = source_grant.source_grant_id
			  AND binding.source_binding_id = source_grant.source_grant_id
			  AND binding.kind = 'nextcloud_dav' AND source_grant.source_grant_id = $1::uuid
			  AND binding.state = source_grant.state`, exactID); err != nil {
			return CreateGrantResult{}, fmt.Errorf("restore DAV source binding: %w", err)
		} else if command.RowsAffected() != 1 {
			return CreateGrantResult{}, ErrConflict
		}
		created = true
		input.Selection = cmp.Or(input.Selection, &everything)
	}
	if created {
		// What the gallery may do there is for Nextcloud to say.
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_bindings SET may_change = TRUE WHERE source_binding_id = $1::uuid`, grantID); err != nil {
			return CreateGrantResult{}, fmt.Errorf("let the gallery change files in Nextcloud: %w", err)
		}
		if err := insertAudit(ctx, transaction, session, input.LibraryID, "source.grant_created", "source_grant",
			grantID, requestID, map[string]any{"root_path": input.RootPath, "connector_account_id": input.ConnectorAccountID}); err != nil {
			return CreateGrantResult{}, err
		}
		if err := repository.selectFromNew(ctx, transaction, session, grantID, input.Selection, requestID); err != nil {
			return CreateGrantResult{}, err
		}
		if err := logFolder(ctx, transaction, session, grantID, true); err != nil {
			return CreateGrantResult{}, err
		}
	}
	grant, err := queryBinding(ctx, transaction, grantID)
	if err != nil {
		return CreateGrantResult{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return CreateGrantResult{}, fmt.Errorf("commit source grant creation: %w", err)
	}
	grant.seenBy(session.User.ID)
	return CreateGrantResult{Grant: grant, Created: created}, nil
}

func lockNextcloudConnectorBindings(ctx context.Context, transaction pgx.Tx, connectorID string) error {
	rows, err := transaction.Query(ctx, `
		SELECT binding.source_binding_id::text
		FROM carlina.source_bindings AS binding
		JOIN carlina.source_grants AS source_grant
		  ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
		 AND source_grant.source_grant_id = binding.source_binding_id
		WHERE source_grant.connector_account_id = $1::uuid
		  AND binding.kind = 'nextcloud_dav'
		ORDER BY binding.source_binding_id
		FOR UPDATE OF binding
	`, connectorID)
	if err != nil {
		return fmt.Errorf("lock nextcloud connector source bindings: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var bindingID string
		if err := rows.Scan(&bindingID); err != nil {
			return fmt.Errorf("scan nextcloud connector source binding lock: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate nextcloud connector source binding locks: %w", err)
	}
	return nil
}

func (repository *Repository) revokeGrant(ctx context.Context, session identity.Session, grantID, requestID string) error {
	if !uuidPattern.MatchString(grantID) {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin source grant revocation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return err
	}
	now := repository.now().UTC()
	var lockedBindingID string
	if err := transaction.QueryRow(ctx, `
		SELECT binding.source_binding_id::text
		FROM carlina.source_bindings AS binding
		JOIN carlina.source_grants AS source_grant
		  ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
		JOIN carlina.connector_accounts AS connector
		  ON connector.connector_account_id = source_grant.connector_account_id
		WHERE binding.source_binding_id = $1::uuid AND binding.kind = 'nextcloud_dav'
		  AND binding.state = 'active'
		  AND source_grant.state = 'active'
		  AND connector.user_id = $2::uuid
		/* carlina:lock-dav-binding-for-revoke */
		FOR UPDATE OF binding
	`, grantID, session.User.ID).Scan(&lockedBindingID); errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return fmt.Errorf("lock canonical DAV source binding for revocation: %w", err)
	}
	if lockedBindingID != grantID {
		return ErrConflict
	}
	var libraryID string
	if err := transaction.QueryRow(ctx, `
		SELECT g.library_id::text
		FROM carlina.source_grants AS g
		JOIN carlina.connector_accounts AS c ON c.connector_account_id = g.connector_account_id
		WHERE g.source_grant_id = $1::uuid AND c.user_id = $2::uuid
		  AND g.state = 'active'
		FOR UPDATE OF g, c
	`, grantID, session.User.ID).Scan(&libraryID); errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return fmt.Errorf("authorize source grant revocation: %w", err)
	}
	if err := logFolder(ctx, transaction, session, grantID, false); err != nil {
		return err
	}
	if command, err := transaction.Exec(ctx, `
		UPDATE carlina.source_grants
		SET state = 'revoked', grant_revision = grant_revision + 1, updated_at = $2, revoked_at = $2
		WHERE source_grant_id = $1::uuid AND state = 'active'
	`, grantID, now); err != nil {
		return fmt.Errorf("revoke source grant: %w", err)
	} else if command.RowsAffected() != 1 {
		return ErrConflict
	}
	if command, err := transaction.Exec(ctx, `
		UPDATE carlina.source_bindings AS binding
		SET state = 'revoked', authority_revision = source_grant.grant_revision, updated_at = source_grant.updated_at
		FROM carlina.source_grants AS source_grant
		WHERE binding.nextcloud_source_grant_id = source_grant.source_grant_id
		  AND binding.source_binding_id = source_grant.source_grant_id
		  AND binding.kind = 'nextcloud_dav' AND source_grant.source_grant_id = $1::uuid
		  AND binding.state = source_grant.state`, grantID); err != nil {
		return fmt.Errorf("revoke DAV source binding: %w", err)
	} else if command.RowsAffected() != 1 {
		return ErrConflict
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_objects
		SET state = 'missing', missing_at = $2, updated_at = $2
		WHERE source_grant_id = $1::uuid AND state = 'active'`, grantID, now); err != nil {
		return fmt.Errorf("hide revoked source objects: %w", err)
	}
	if err := photos.RefreshSources(ctx, transaction, []string{grantID}); err != nil {
		return err
	}
	if err := insertAudit(ctx, transaction, session, libraryID, "source.grant_revoked", "source_grant",
		grantID, requestID, map[string]any{}); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit source grant revocation: %w", err)
	}
	return nil
}

func (repository *Repository) validateSystemAdministrator(ctx context.Context, session identity.Session) error {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return fmt.Errorf("begin source administrator validation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return err
	}
	var role string
	if err := transaction.QueryRow(ctx, `
		SELECT system_role FROM carlina.users
		WHERE user_id = $1::uuid AND state = 'active'`, session.User.ID).Scan(&role); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrForbidden
		}
		return fmt.Errorf("read source administrator role: %w", err)
	}
	if role != identity.SystemRoleAdmin {
		return ErrForbidden
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit source administrator validation: %w", err)
	}
	return nil
}

// preauthorizeLocalBindingCreate deliberately performs only current-session,
// system-role and library-membership checks. It runs before a caller can learn
// whether an operator configured root or a candidate descendant exists. The
// write transaction in createLocalBinding repeats the same authority check
// under its normal lock order before it persists anything.
func (repository *Repository) preauthorizeLocalBindingCreate(ctx context.Context, session identity.Session, libraryID string) error {
	libraryID = strings.ToLower(strings.TrimSpace(libraryID))
	if !uuidPattern.MatchString(libraryID) {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return fmt.Errorf("begin local source binding preauthorization: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return err
	}
	var systemRole, membershipRole string
	err = transaction.QueryRow(ctx, `
		SELECT user_record.system_role, membership.role
		FROM carlina.users AS user_record
		JOIN carlina.library_memberships AS membership
		  ON membership.user_id = user_record.user_id
		WHERE user_record.user_id = $1::uuid AND user_record.state = 'active'
		  AND membership.library_id = $2::uuid AND membership.state = 'active'
	`, session.User.ID, libraryID).Scan(&systemRole, &membershipRole)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrForbidden
	}
	if err != nil {
		return fmt.Errorf("preauthorize local source binding creation: %w", err)
	}
	if systemRole != identity.SystemRoleAdmin ||
		(membershipRole != identity.MembershipRoleOwner && membershipRole != identity.MembershipRoleManager) {
		return ErrForbidden
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit local source binding preauthorization: %w", err)
	}
	return nil
}

type selectionAuthorization struct {
	GrantID             string
	SourceBindingID     string
	State               string
	Kind                string
	ConnectorID         string
	LibraryID           string
	RootPath            string
	LocalRootPath       string
	SelectionGeneration int64
	ActivePolicyID      string
	ActiveDigest        string
	ActivatedAt         time.Time
	// Adding means that the choice is a part of adding the folder.
	Adding bool
}

// authorizeSelection keeps selection authority at owner/manager. DAV retains
// its connector owner and app-password fences; local sources require only a
// live binding and the caller's current library membership.
func (repository *Repository) authorizeSelection(ctx context.Context, transaction pgx.Tx,
	session identity.Session, grantID string, lock bool,
) (selectionAuthorization, error) {
	return repository.authorizeSelectionFor(ctx, transaction, session, grantID, lock, false)
}

// authorizeSelectionFor also lets somebody through who only adds photos, if adding says
// that the choice is a part of adding a folder of their own Nextcloud account.
func (repository *Repository) authorizeSelectionFor(ctx context.Context, transaction pgx.Tx,
	session identity.Session, grantID string, lock, adding bool,
) (selectionAuthorization, error) {
	if !uuidPattern.MatchString(grantID) {
		return selectionAuthorization{}, ErrInvalidInput
	}
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return selectionAuthorization{}, err
	}
	locking := ""
	if lock {
		// Selection writes mutate the binding, not its permission witnesses.
		// SHARE locks keep revocation fenced without conflicting with somebody
		// else's work that already holds the same membership SHARE lock.
		locking = " FOR UPDATE OF binding FOR SHARE OF membership, policy"
	}
	authorization := selectionAuthorization{Adding: adding}
	var role string
	err := transaction.QueryRow(ctx, `
		SELECT COALESCE(source_grant.source_grant_id::text, ''), binding.source_binding_id::text,
			binding.state, binding.kind, COALESCE(connector.connector_account_id::text, ''), binding.library_id::text,
			binding.root_reference, COALESCE(binding.local_root_path, ''), binding.selection_generation,
			binding.active_policy_id::text, policy.definition_digest, binding.activated_at,
			membership.role
		FROM carlina.source_bindings AS binding
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id
		 AND policy.source_binding_id = binding.source_binding_id
		LEFT JOIN carlina.source_grants AS source_grant
		  ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
		LEFT JOIN carlina.connector_accounts AS connector
		  ON connector.connector_account_id = source_grant.connector_account_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = binding.library_id
		 AND membership.user_id = $2::uuid
		WHERE binding.source_binding_id = $1::uuid AND binding.state = 'active'
		  AND membership.state = 'active'
		  AND (binding.kind = 'local_readonly' OR (
			binding.kind = 'nextcloud_dav' AND source_grant.state = 'active'
			AND connector.user_id = $2::uuid AND connector.state = 'active'
			AND EXISTS (
				SELECT 1 FROM carlina.connector_credentials AS credential
				WHERE credential.connector_account_id = connector.connector_account_id
				  AND credential.secret_kind = 'app_password' AND credential.state = 'active'
			)
		  ))`+locking, grantID, session.User.ID).Scan(
		&authorization.GrantID, &authorization.SourceBindingID, &authorization.State, &authorization.Kind, &authorization.ConnectorID, &authorization.LibraryID,
		&authorization.RootPath, &authorization.LocalRootPath, &authorization.SelectionGeneration,
		&authorization.ActivePolicyID, &authorization.ActiveDigest, &authorization.ActivatedAt, &role,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return selectionAuthorization{}, ErrForbidden
	}
	if err != nil {
		return selectionAuthorization{}, fmt.Errorf("authorize source selection: %w", err)
	}
	if role != identity.MembershipRoleOwner && role != identity.MembershipRoleManager &&
		!(adding && authorization.Kind == "nextcloud_dav" && roleMayContribute(role)) {
		return selectionAuthorization{}, ErrForbidden
	}
	if lock && authorization.Kind == "nextcloud_dav" {
		// Lock one deterministic active credential after the authorization
		// predicate has matched. This both rechecks the credential at the
		// current statement snapshot and serializes a policy mutation with a
		// concurrent credential retirement. We deliberately lock only one row:
		// more than one active app password is valid, and joining them above
		// would duplicate the authorization row.
		var credentialID string
		err := transaction.QueryRow(ctx, `
			SELECT credential_id::text
			FROM carlina.connector_credentials
			WHERE connector_account_id = $1::uuid
			  AND secret_kind = 'app_password' AND state = 'active'
			ORDER BY credential_id
			LIMIT 1
			FOR SHARE`, authorization.ConnectorID).Scan(&credentialID)
		if errors.Is(err, pgx.ErrNoRows) {
			return selectionAuthorization{}, ErrForbidden
		}
		if err != nil {
			return selectionAuthorization{}, fmt.Errorf("lock active source selection credential: %w", err)
		}
	}
	return authorization, nil
}

func normalizeSelectionDefinition(definition SelectionDefinition) (SelectionDefinition, error) {
	if definition.Name == "" || definition.Name != strings.TrimSpace(definition.Name) {
		return SelectionDefinition{}, fmt.Errorf("%w: selection policy name must be trimmed and non-empty", ErrInvalidInput)
	}
	return definition, nil
}

func normalizeSelectionRequestID(requestID string) (string, error) {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" || len(requestID) > 200 {
		return "", fmt.Errorf("%w: selection request id must contain 1 to 200 bytes", ErrInvalidInput)
	}
	return requestID, nil
}

func (repository *Repository) getSelection(ctx context.Context, session identity.Session,
	grantID string,
) (SelectionState, error) {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return SelectionState{}, fmt.Errorf("begin source selection lookup: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	authorization, err := repository.authorizeSelection(ctx, transaction, session, grantID, false)
	if err != nil {
		return SelectionState{}, err
	}
	policy, err := loadSelectionPolicy(ctx, transaction, authorization.SourceBindingID, authorization.ActivePolicyID)
	if err != nil {
		return SelectionState{}, err
	}
	if _, err := compileStoredSelection(policy); err != nil {
		return SelectionState{}, err
	}
	policies, err := listSelectionPolicies(ctx, transaction, authorization.SourceBindingID)
	if err != nil {
		return SelectionState{}, err
	}
	activation, err := loadLatestSelectionActivation(ctx, transaction, authorization.SourceBindingID)
	if err != nil {
		return SelectionState{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return SelectionState{}, fmt.Errorf("commit source selection lookup: %w", err)
	}
	state := selectionState(authorization, policy, policies)
	state.Activation = activation
	return state, nil
}

func (repository *Repository) createSelectionPolicy(ctx context.Context, session identity.Session,
	grantID string, input CreateSelectionPolicyInput, requestID string,
) (CreateSelectionPolicyResult, error) {
	definition, err := normalizeSelectionDefinition(input.Definition)
	if err != nil {
		return CreateSelectionPolicyResult{}, err
	}
	compiled, err := CompileSelection(definition)
	if err != nil {
		return CreateSelectionPolicyResult{}, err
	}
	requestID, err = normalizeSelectionRequestID(requestID)
	if err != nil {
		return CreateSelectionPolicyResult{}, err
	}
	if !uuidPattern.MatchString(grantID) {
		return CreateSelectionPolicyResult{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return CreateSelectionPolicyResult{}, fmt.Errorf("begin source selection creation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, $2))`,
		grantID, selectionAdvisorySeed); err != nil {
		return CreateSelectionPolicyResult{}, fmt.Errorf("lock source selection namespace: %w", err)
	}
	authorization, err := repository.authorizeSelection(ctx, transaction, session, grantID, true)
	if err != nil {
		return CreateSelectionPolicyResult{}, err
	}
	result, err := saveSelectionPolicy(ctx, transaction, session, authorization, compiled, requestID)
	if err != nil {
		return CreateSelectionPolicyResult{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return CreateSelectionPolicyResult{}, fmt.Errorf("commit source selection creation: %w", err)
	}
	return result, nil
}

// saveSelectionPolicy stores rules that are not in effect yet. The same rules are
// stored only once.
func saveSelectionPolicy(ctx context.Context, transaction pgx.Tx, session identity.Session,
	authorization selectionAuthorization, compiled *CompiledSelection, requestID string,
) (CreateSelectionPolicyResult, error) {
	policy, found, err := findSelectionPolicyByDigest(ctx, transaction, authorization.SourceBindingID, compiled.Digest())
	if err != nil || found {
		return CreateSelectionPolicyResult{Policy: policy}, err
	}
	var version int
	if err := transaction.QueryRow(ctx, `
		SELECT COALESCE(max(version), 0) + 1
		FROM carlina.source_selection_policies
		WHERE source_binding_id = $1::uuid`, authorization.SourceBindingID).Scan(&version); err != nil {
		return CreateSelectionPolicyResult{}, fmt.Errorf("allocate source selection version: %w", err)
	}
	canonical := compiled.Definition()
	err = transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_selection_policies (
			source_binding_id, version, name, default_action, case_mode,
			definition_digest, created_by
		) VALUES ($1::uuid, $2, $3, $4, $5, $6, $7::uuid)
		RETURNING policy_id::text, source_binding_id::text, version, name,
			default_action, case_mode, definition_digest, created_by::text, created_at
	`, authorization.SourceBindingID, version, canonical.Name, canonical.DefaultAction,
		canonical.CaseMode, compiled.Digest(), session.User.ID).Scan(
		&policy.ID, &policy.SourceBindingID, &policy.Version, &policy.Name,
		&policy.DefaultAction, &policy.CaseMode, &policy.Digest, &policy.CreatedBy, &policy.CreatedAt,
	)
	if err != nil {
		return CreateSelectionPolicyResult{}, fmt.Errorf("create source selection policy: %w", err)
	}
	policy.Rules = make([]SelectionPolicyRule, 0, len(canonical.Rules))
	for ordinal, rule := range canonical.Rules {
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.source_selection_rules (
				policy_id, source_binding_id, ordinal, action, matcher, pattern
			) VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6)
		`, policy.ID, authorization.SourceBindingID, ordinal, rule.Action, rule.Matcher, rule.Pattern); err != nil {
			return CreateSelectionPolicyResult{}, fmt.Errorf("create source selection rule: %w", err)
		}
		policy.Rules = append(policy.Rules, SelectionPolicyRule{
			Ordinal: ordinal, Action: rule.Action, Matcher: rule.Matcher, Pattern: rule.Pattern,
		})
	}
	if err := insertAudit(ctx, transaction, session, authorization.LibraryID, "source.selection_policy_created",
		"source_selection_policy", policy.ID, requestID,
		map[string]any{"version": policy.Version, "digest": policy.Digest, "rule_count": len(policy.Rules)}); err != nil {
		return CreateSelectionPolicyResult{}, err
	}
	return CreateSelectionPolicyResult{Policy: policy, Created: true}, nil
}

// everything replaces the rules that a folder had before it was removed, if it is added
// again without any.
var everything = SelectionDefinition{Name: "All folders", DefaultAction: SelectionInclude, CaseMode: "sensitive"}

// selectFromNew puts the rules of a source into effect in the transaction that adds
// it, so that no scan sees the source without them.
func (repository *Repository) selectFromNew(ctx context.Context, transaction pgx.Tx, session identity.Session,
	sourceID string, wanted *SelectionDefinition, requestID string,
) error {
	if wanted == nil {
		return nil
	}
	definition, err := normalizeSelectionDefinition(*wanted)
	if err != nil {
		return err
	}
	compiled, err := CompileSelection(definition)
	if err != nil {
		return err
	}
	if requestID, err = normalizeSelectionRequestID(requestID); err != nil {
		return err
	}
	authorization, err := repository.lockSelectionFor(ctx, transaction, session, sourceID, true)
	if err != nil {
		return err
	}
	saved, err := saveSelectionPolicy(ctx, transaction, session, authorization, compiled, requestID)
	if err != nil || saved.Policy.ID == authorization.ActivePolicyID {
		return err
	}
	// A source that is connected again can hold more photos than fit into one
	// transaction. Then this goes on in the background.
	pending, err := repository.startSelectionActivationIfNeeded(ctx, transaction, session, authorization, saved.Policy, requestID)
	if err != nil || pending != nil {
		return err
	}
	var evaluation SelectionEvaluation
	if err := repository.activateSelectionDecisions(ctx, transaction, authorization, saved.Policy, compiled, &evaluation); err != nil {
		return err
	}
	_, err = repository.flipSelectionAuthority(changelog.Quietly(ctx), transaction, session, authorization, saved.Policy, requestID, evaluation)
	return err
}

func (repository *Repository) previewSelection(ctx context.Context, session identity.Session,
	grantID string, input PreviewSelectionInput,
) (PreviewSelectionResult, error) {
	if !uuidPattern.MatchString(grantID) || len(input.Samples) > maximumPreviewSelectionSamples ||
		(strings.TrimSpace(input.PolicyID) == "" && input.Definition == nil) ||
		(strings.TrimSpace(input.PolicyID) != "" && input.Definition != nil) {
		return PreviewSelectionResult{}, ErrInvalidInput
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return PreviewSelectionResult{}, fmt.Errorf("begin source selection preview: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	authorization, err := repository.authorizeSelection(ctx, transaction, session, grantID, false)
	if err != nil {
		return PreviewSelectionResult{}, err
	}
	var policy SelectionPolicyVersion
	var compiled *CompiledSelection
	if input.Definition != nil {
		definition, normalizeErr := normalizeSelectionDefinition(*input.Definition)
		if normalizeErr != nil {
			return PreviewSelectionResult{}, normalizeErr
		}
		compiled, err = CompileSelection(definition)
		if err != nil {
			return PreviewSelectionResult{}, err
		}
		policy = selectionPolicyFromDefinition(authorization.SourceBindingID, compiled.Definition(), compiled.Digest())
	} else {
		policyID := strings.ToLower(strings.TrimSpace(input.PolicyID))
		if !uuidPattern.MatchString(policyID) {
			return PreviewSelectionResult{}, ErrInvalidInput
		}
		policy, err = loadSelectionPolicy(ctx, transaction, authorization.SourceBindingID, policyID)
		if err != nil {
			return PreviewSelectionResult{}, err
		}
		compiled, err = compileStoredSelection(policy)
		if err != nil {
			return PreviewSelectionResult{}, err
		}
	}
	result := PreviewSelectionResult{PolicyID: policy.ID, Definition: selectionDefinition(policy), Digest: compiled.Digest(),
		CallerDecisions: make([]SelectionDecision, 0, len(input.Samples))}
	for _, sample := range input.Samples {
		decision, decisionErr := compiled.Decide(sample)
		if decisionErr != nil {
			return PreviewSelectionResult{}, decisionErr
		}
		result.CallerDecisions = append(result.CallerDecisions, decision)
	}
	result.SelectionEffect, err = effectOf(ctx, transaction, authorization, func(path string, inGallery bool) (bool, bool, error) {
		decision, err := compiled.Decide(path)
		return inGallery, decision.Included, err
	})
	if err != nil {
		return PreviewSelectionResult{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return PreviewSelectionResult{}, fmt.Errorf("commit source selection preview: %w", err)
	}
	return result, nil
}

func (repository *Repository) activateSelectionPolicy(ctx context.Context, session identity.Session,
	grantID, policyID, requestID string, expected *int64,
) (SelectionActivationResult, error) {
	grantID, policyID = strings.ToLower(strings.TrimSpace(grantID)), strings.ToLower(strings.TrimSpace(policyID))
	if !uuidPattern.MatchString(grantID) || !uuidPattern.MatchString(policyID) {
		return SelectionActivationResult{}, ErrInvalidInput
	}
	requestID, err := normalizeSelectionRequestID(requestID)
	if err != nil {
		return SelectionActivationResult{}, err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return SelectionActivationResult{}, fmt.Errorf("begin source selection activation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, $2))`,
		grantID, selectionAdvisorySeed); err != nil {
		return SelectionActivationResult{}, fmt.Errorf("lock source selection activation: %w", err)
	}
	authorization, err := repository.lockProcessingSelection(ctx, transaction, session, grantID)
	if err != nil {
		return SelectionActivationResult{}, err
	}
	if expected != nil && *expected != authorization.SelectionGeneration {
		return SelectionActivationResult{}, fmt.Errorf("%w: other rules have taken effect since", ErrConflict)
	}
	policy, err := loadSelectionPolicy(ctx, transaction, authorization.SourceBindingID, policyID)
	if err != nil {
		return SelectionActivationResult{}, err
	}
	compiled, err := compileStoredSelection(policy)
	if err != nil {
		return SelectionActivationResult{}, err
	}
	if authorization.ActivePolicyID == policy.ID {
		policies, err := listSelectionPolicies(ctx, transaction, authorization.SourceBindingID)
		if err != nil {
			return SelectionActivationResult{}, err
		}
		activation, err := loadLatestSelectionActivation(ctx, transaction, authorization.SourceBindingID)
		if err != nil {
			return SelectionActivationResult{}, err
		}
		state := selectionState(authorization, policy, policies)
		state.Activation = activation
		if err := transaction.Commit(ctx); err != nil {
			return SelectionActivationResult{}, fmt.Errorf("commit already-active source selection: %w", err)
		}
		return SelectionActivationResult{State: state, Activation: activation}, nil
	}
	pending, err := repository.startSelectionActivationIfNeeded(ctx, transaction, session, authorization, policy, requestID)
	if err != nil {
		return SelectionActivationResult{}, err
	}
	if pending != nil {
		active, err := loadSelectionPolicy(ctx, transaction, authorization.SourceBindingID, authorization.ActivePolicyID)
		if err != nil {
			return SelectionActivationResult{}, err
		}
		policies, err := listSelectionPolicies(ctx, transaction, authorization.SourceBindingID)
		if err != nil {
			return SelectionActivationResult{}, err
		}
		state := selectionState(authorization, active, policies)
		state.Activation = pending
		if err := transaction.Commit(ctx); err != nil {
			return SelectionActivationResult{}, err
		}
		return SelectionActivationResult{State: state, Activation: pending, PreviousPolicyID: authorization.ActivePolicyID}, nil
	}
	result := SelectionActivationResult{Activated: true, PreviousPolicyID: authorization.ActivePolicyID}
	if err := repository.activateSelectionDecisions(ctx, transaction, authorization, policy, compiled, &result.Evaluation); err != nil {
		return SelectionActivationResult{}, err
	}
	authorization, err = repository.flipSelectionAuthority(ctx, transaction, session, authorization, policy, requestID, result.Evaluation)
	if err != nil {
		return SelectionActivationResult{}, err
	}
	policies, err := listSelectionPolicies(ctx, transaction, authorization.SourceBindingID)
	if err != nil {
		return SelectionActivationResult{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return SelectionActivationResult{}, fmt.Errorf("commit source selection activation: %w", err)
	}
	result.State = selectionState(authorization, policy, policies)
	return result, nil
}

func findSelectionPolicyByDigest(ctx context.Context, transaction pgx.Tx, bindingID,
	digest string,
) (SelectionPolicyVersion, bool, error) {
	var policyID string
	err := transaction.QueryRow(ctx, `
		SELECT policy_id::text
		FROM carlina.source_selection_policies
		WHERE source_binding_id = $1::uuid AND definition_digest = $2
	`, bindingID, digest).Scan(&policyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return SelectionPolicyVersion{}, false, nil
	}
	if err != nil {
		return SelectionPolicyVersion{}, false, fmt.Errorf("find source selection policy digest: %w", err)
	}
	policy, err := loadSelectionPolicy(ctx, transaction, bindingID, policyID)
	if err != nil {
		return SelectionPolicyVersion{}, false, err
	}
	return policy, true, nil
}

func loadSelectionPolicy(ctx context.Context, transaction pgx.Tx, bindingID,
	policyID string,
) (SelectionPolicyVersion, error) {
	var policy SelectionPolicyVersion
	err := transaction.QueryRow(ctx, `
		SELECT policy_id::text, source_binding_id::text, version, name,
			default_action, case_mode, definition_digest, created_by::text, created_at
		FROM carlina.source_selection_policies
		WHERE source_binding_id = $1::uuid AND policy_id = $2::uuid
	`, bindingID, policyID).Scan(
		&policy.ID, &policy.SourceBindingID, &policy.Version, &policy.Name,
		&policy.DefaultAction, &policy.CaseMode, &policy.Digest, &policy.CreatedBy, &policy.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return SelectionPolicyVersion{}, ErrNotFound
	}
	if err != nil {
		return SelectionPolicyVersion{}, fmt.Errorf("load source selection policy: %w", err)
	}
	rows, err := transaction.Query(ctx, `
		SELECT ordinal, action, matcher, pattern
		FROM carlina.source_selection_rules
		WHERE source_binding_id = $1::uuid AND policy_id = $2::uuid
		ORDER BY ordinal
	`, bindingID, policyID)
	if err != nil {
		return SelectionPolicyVersion{}, fmt.Errorf("list source selection rules: %w", err)
	}
	defer rows.Close()
	policy.Rules = make([]SelectionPolicyRule, 0)
	for rows.Next() {
		var rule SelectionPolicyRule
		if err := rows.Scan(&rule.Ordinal, &rule.Action, &rule.Matcher, &rule.Pattern); err != nil {
			return SelectionPolicyVersion{}, fmt.Errorf("scan source selection rule: %w", err)
		}
		policy.Rules = append(policy.Rules, rule)
	}
	if err := rows.Err(); err != nil {
		return SelectionPolicyVersion{}, fmt.Errorf("iterate source selection rules: %w", err)
	}
	return policy, nil
}

func listSelectionPolicies(ctx context.Context, transaction pgx.Tx, bindingID string) ([]SelectionPolicyVersion, error) {
	rows, err := transaction.Query(ctx, `
		SELECT policy_id::text
		FROM carlina.source_selection_policies
		WHERE source_binding_id = $1::uuid
		ORDER BY version, policy_id
	`, bindingID)
	if err != nil {
		return nil, fmt.Errorf("list source selection policy versions: %w", err)
	}
	policyIDs := make([]string, 0)
	for rows.Next() {
		var policyID string
		if err := rows.Scan(&policyID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan source selection policy version: %w", err)
		}
		policyIDs = append(policyIDs, policyID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate source selection policy versions: %w", err)
	}
	rows.Close()
	policies := make([]SelectionPolicyVersion, 0, len(policyIDs))
	for _, policyID := range policyIDs {
		policy, err := loadSelectionPolicy(ctx, transaction, bindingID, policyID)
		if err != nil {
			return nil, err
		}
		policies = append(policies, policy)
	}
	return policies, nil
}

func selectionDefinition(policy SelectionPolicyVersion) SelectionDefinition {
	definition := SelectionDefinition{
		Name: policy.Name, DefaultAction: policy.DefaultAction, CaseMode: policy.CaseMode,
		Rules: make([]SelectionRule, 0, len(policy.Rules)),
	}
	for ordinal, rule := range policy.Rules {
		// The database's immutable uniqueness constraint plus this guard makes a
		// malformed stored ordering fail closed instead of silently reordering it.
		if rule.Ordinal != ordinal {
			return SelectionDefinition{}
		}
		definition.Rules = append(definition.Rules, SelectionRule{
			Action: rule.Action, Matcher: rule.Matcher, Pattern: rule.Pattern,
		})
	}
	return definition
}

func selectionPolicyFromDefinition(bindingID string, definition SelectionDefinition,
	digest string,
) SelectionPolicyVersion {
	policy := SelectionPolicyVersion{
		SourceBindingID: bindingID, Name: definition.Name, DefaultAction: definition.DefaultAction,
		CaseMode: definition.CaseMode, Digest: digest, Rules: make([]SelectionPolicyRule, 0, len(definition.Rules)),
	}
	for ordinal, rule := range definition.Rules {
		policy.Rules = append(policy.Rules, SelectionPolicyRule{
			Ordinal: ordinal, Action: rule.Action, Matcher: rule.Matcher, Pattern: rule.Pattern,
		})
	}
	return policy
}

func compileStoredSelection(policy SelectionPolicyVersion) (*CompiledSelection, error) {
	definition := selectionDefinition(policy)
	if definition.Name == "" {
		return nil, fmt.Errorf("%w: stored source selection rule order is invalid", ErrConflict)
	}
	compiled, err := CompileSelection(definition)
	if err != nil {
		return nil, fmt.Errorf("compile stored source selection policy: %w", err)
	}
	if compiled.Digest() != policy.Digest {
		return nil, fmt.Errorf("%w: stored source selection digest does not match its rules", ErrConflict)
	}
	return compiled, nil
}

func selectionState(authorization selectionAuthorization, policy SelectionPolicyVersion,
	policies ...[]SelectionPolicyVersion,
) SelectionState {
	versions := []SelectionPolicyVersion{policy}
	if len(policies) == 1 {
		versions = append([]SelectionPolicyVersion(nil), policies[0]...)
	}
	return SelectionState{
		GrantID: authorization.GrantID, SourceBindingID: authorization.SourceBindingID,
		State: authorization.State, SelectionGeneration: authorization.SelectionGeneration,
		ActivePolicy: policy, Policies: versions, ActivatedAt: authorization.ActivatedAt,
	}
}

func selectionRelativePath(authorization selectionAuthorization, path string) (string, error) {
	if authorization.Kind == "local_readonly" {
		return RootRelativeSelectionPath(authorization.LocalRootPath, path)
	}
	return RootRelativeSelectionPath(authorization.RootPath, path)
}

func (repository *Repository) activateSelectionDecisions(ctx context.Context, transaction pgx.Tx,
	authorization selectionAuthorization, policy SelectionPolicyVersion, compiled *CompiledSelection,
	evaluation *SelectionEvaluation,
) error {
	cursor := ""
	for {
		next, count, err := repository.activateSelectionDecisionPage(ctx, transaction, authorization, policy, compiled, evaluation, cursor)
		if err != nil {
			return err
		}
		if count < selectionActivationPage {
			return nil
		}
		cursor = next
	}
}

func (repository *Repository) activateSelectionDecisionPage(ctx context.Context, transaction pgx.Tx,
	authorization selectionAuthorization, policy SelectionPolicyVersion, compiled *CompiledSelection,
	evaluation *SelectionEvaluation, lastObjectID string,
) (string, int, error) {
	rows, err := transaction.Query(ctx, `
			SELECT object.source_object_id::text, object.path,
				COALESCE(previous.action, 'exclude')
			FROM carlina.source_objects AS object
			LEFT JOIN carlina.source_selection_decisions AS previous
			  ON previous.source_object_id = object.source_object_id
			 AND previous.policy_id = $2::uuid
			WHERE object.source_binding_id = $1::uuid AND object.state = 'active' AND object.mutation_state = 'active'
			  AND (NULLIF($3, '')::uuid IS NULL OR object.source_object_id > NULLIF($3, '')::uuid)
			ORDER BY object.source_object_id
			LIMIT $4
		`, authorization.SourceBindingID, authorization.ActivePolicyID, lastObjectID, selectionActivationPage)
	if err != nil {
		return "", 0, fmt.Errorf("list source selection activation page: %w", err)
	}
	type activationObject struct {
		id       string
		path     string
		previous SelectionAction
		decision SelectionDecision
	}
	objects := make([]activationObject, 0, selectionActivationPage)
	for rows.Next() {
		var object activationObject
		if err := rows.Scan(&object.id, &object.path, &object.previous); err != nil {
			rows.Close()
			return "", 0, fmt.Errorf("scan source selection activation object: %w", err)
		}
		relative, err := selectionRelativePath(authorization, object.path)
		if err != nil {
			rows.Close()
			return "", 0, err
		}
		object.decision, err = compiled.Decide(relative)
		if err != nil {
			rows.Close()
			return "", 0, err
		}
		objects = append(objects, object)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", 0, fmt.Errorf("iterate source selection activation page: %w", err)
	}
	rows.Close()
	if len(objects) == 0 {
		return lastObjectID, 0, nil
	}
	objectIDs := make([]pgtype.UUID, 0, len(objects))
	normalizedPaths := make([]string, 0, len(objects))
	actions := make([]string, 0, len(objects))
	winningOrdinals := make([]pgtype.Int2, 0, len(objects))
	for _, object := range objects {
		var objectID pgtype.UUID
		if err := objectID.Scan(object.id); err != nil {
			return "", 0, fmt.Errorf("%w: source selection activation object identifier is invalid", ErrConflict)
		}
		var winningOrdinal pgtype.Int2
		if object.decision.WinningRule != nil {
			winningOrdinal = pgtype.Int2{Int16: int16(object.decision.WinningRule.Ordinal), Valid: true}
		}
		objectIDs = append(objectIDs, objectID)
		normalizedPaths = append(normalizedPaths, object.decision.Path)
		actions = append(actions, string(object.decision.Action))
		winningOrdinals = append(winningOrdinals, winningOrdinal)
		if object.decision.Included {
			evaluation.Included++
		} else {
			evaluation.Excluded++
		}
		if object.previous != object.decision.Action {
			evaluation.Changed++
			if object.previous == SelectionInclude {
				evaluation.Hidden++
			} else {
				evaluation.Reactivated++
			}
		}
		evaluation.Evaluated++
	}
	command, err := transaction.Exec(ctx, `
			INSERT INTO carlina.source_selection_decisions (
				source_object_id, policy_id, source_binding_id, normalized_path,
				action, winning_rule_ordinal, evaluated_at
			)
			SELECT decision.source_object_id, $5::uuid, $6::uuid,
				decision.normalized_path, decision.action, decision.winning_rule_ordinal,
				clock_timestamp()
			FROM unnest($1::uuid[], $2::text[], $3::text[], $4::smallint[])
				AS decision(source_object_id, normalized_path, action, winning_rule_ordinal)
			ON CONFLICT (source_object_id, policy_id) DO UPDATE
			SET source_binding_id = EXCLUDED.source_binding_id,
				normalized_path = EXCLUDED.normalized_path, action = EXCLUDED.action,
				winning_rule_ordinal = EXCLUDED.winning_rule_ordinal,
				evaluated_at = EXCLUDED.evaluated_at
		`, objectIDs, normalizedPaths, actions, winningOrdinals, policy.ID, authorization.SourceBindingID)
	if err != nil {
		return "", 0, fmt.Errorf("persist source selection activation decision page: %w", err)
	}
	if command.RowsAffected() != int64(len(objects)) {
		return "", 0, ErrConflict
	}
	return objects[len(objects)-1].id, len(objects), nil
}

func (repository *Repository) flipSelectionAuthority(ctx context.Context, transaction pgx.Tx,
	session identity.Session, authorization selectionAuthorization, policy SelectionPolicyVersion,
	requestID string, evaluation SelectionEvaluation,
) (selectionAuthorization, error) {
	now := repository.now().UTC()
	newGeneration := authorization.SelectionGeneration + 1
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.source_selection_activations (
			source_binding_id, previous_policy_id, new_policy_id, generation, activated_by, request_id
		) VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5::uuid, $6)
	`, authorization.SourceBindingID, authorization.ActivePolicyID, policy.ID, newGeneration, session.User.ID, requestID); err != nil {
		return selectionAuthorization{}, fmt.Errorf("append source selection activation: %w", err)
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.source_bindings
		SET active_policy_id = $2::uuid, selection_generation = $3,
			activated_at = $4, updated_at = $4
		WHERE source_binding_id = $1::uuid AND state = 'active'
		  AND active_policy_id = $5::uuid AND selection_generation = $6
	`, authorization.SourceBindingID, policy.ID, newGeneration, now,
		authorization.ActivePolicyID, authorization.SelectionGeneration)
	if err != nil {
		return selectionAuthorization{}, fmt.Errorf("activate source selection binding: %w", err)
	}
	if command.RowsAffected() != 1 {
		return selectionAuthorization{}, ErrConflict
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_bindings
		SET authority_revision = authority_revision + 1, updated_at = $2
		WHERE source_binding_id = $1::uuid AND state = 'active'
	`, authorization.SourceBindingID, now); err != nil {
		return selectionAuthorization{}, fmt.Errorf("advance source authority after selection activation: %w", err)
	}
	if authorization.Kind == "nextcloud_dav" {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_grants
			SET grant_revision = grant_revision + 1, updated_at = $2
			WHERE source_grant_id = $1::uuid AND state = 'active'
		`, authorization.GrantID, now); err != nil {
			return selectionAuthorization{}, fmt.Errorf("advance DAV source authority after selection activation: %w", err)
		}
	}
	if err := photos.RefreshSources(ctx, transaction, []string{authorization.SourceBindingID}); err != nil {
		return selectionAuthorization{}, err
	}
	folder, rootID := authorization.RootPath, ""
	if authorization.Kind == "local_readonly" {
		folder, rootID = authorization.LocalRootPath, authorization.RootPath
	}
	if err := changelog.LogSetting(ctx, transaction, session.User.ID, session.ID, changelog.SettingChange{
		Of: changelog.Rules, ID: authorization.SourceBindingID, Name: folderName(folder, rootID),
		Before: authorization.ActivePolicyID, After: policy.ID,
	}); err != nil {
		return selectionAuthorization{}, err
	}
	if err := insertAudit(ctx, transaction, session, authorization.LibraryID, "source.selection_activated",
		"source_selection_policy", policy.ID, requestID,
		map[string]any{"previous_policy_id": authorization.ActivePolicyID, "generation": newGeneration,
			"included": evaluation.Included, "excluded": evaluation.Excluded,
			"hidden": evaluation.Hidden, "reactivated": evaluation.Reactivated}); err != nil {
		return selectionAuthorization{}, err
	}
	authorization.ActivePolicyID, authorization.ActiveDigest = policy.ID, policy.Digest
	authorization.SelectionGeneration, authorization.ActivatedAt = newGeneration, now
	return authorization, nil
}

// originalTarget is the file of a photo that somebody wants to have.
type originalTarget struct {
	sourceAccess
	ObjectID   string
	Path       string
	Name       string
	MediaType  string
	ETag       string
	Bytes      int64
	ModifiedAt *time.Time
}

// resolveOriginal finds the file of a photo for somebody who sees the photo.
// Whose Nextcloud account it is in does not matter.
func (repository *Repository) resolveOriginal(ctx context.Context, session identity.Session, sourceID,
	objectID string) (originalTarget, error) {
	if !uuidPattern.MatchString(sourceID) || !uuidPattern.MatchString(objectID) {
		return originalTarget{}, ErrInvalidInput
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return originalTarget{}, fmt.Errorf("begin source original resolution: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return originalTarget{}, err
	}
	var target originalTarget
	err = transaction.QueryRow(ctx, `
		SELECT source_object.source_object_id::text, source_object.path, source_object.name, COALESCE(source_object.media_type, ''),
			COALESCE(source_object.etag, ''), COALESCE(source_object.content_length, -1), source_object.modified_at,
			`+sourceAccessColumns+`
		FROM carlina.source_objects AS source_object
		JOIN carlina.source_bindings AS source ON source.source_binding_id = source_object.source_binding_id
		JOIN carlina.source_bindings AS source_binding ON source_binding.source_binding_id = source.source_binding_id
		JOIN `+access.SourceOwnerSQL+`
		JOIN carlina.source_selection_decisions AS source_selection_decision
		  ON source_selection_decision.source_object_id = source_object.source_object_id
		 AND source_selection_decision.policy_id = source_binding.active_policy_id
		JOIN carlina.library_memberships AS viewer ON viewer.library_id = source_binding.library_id`+sourceAccessJoins+`
		WHERE source.source_binding_id = $1::uuid AND source_object.source_object_id = $2::uuid
		  AND viewer.user_id = $3::uuid AND viewer.state = 'active'
		  AND `+access.PermittedFileSQL+` AND `+access.PermittedSourceSQL+` AND `+nextcloudsettings.ConnectedSourceSQL,
		sourceID, objectID, session.User.ID).Scan(append([]any{&target.ObjectID, &target.Path, &target.Name,
		&target.MediaType, &target.ETag, &target.Bytes, &target.ModifiedAt}, target.columns()...)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return originalTarget{}, ErrNotFound
	}
	if err != nil {
		return originalTarget{}, fmt.Errorf("resolve source original: %w", err)
	}
	return target, nil
}

func (repository *Repository) validateSession(ctx context.Context, querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, session identity.Session) error {
	if !uuidPattern.MatchString(session.ID) || !uuidPattern.MatchString(session.User.ID) {
		return ErrForbidden
	}
	var valid bool
	now := repository.now().UTC()
	if err := querier.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM carlina.sessions AS s
			JOIN carlina.users AS u ON u.user_id = s.user_id
			WHERE s.session_id = $1::uuid AND s.user_id = $2::uuid
			  AND s.revoked_at IS NULL AND s.auth_revision = u.auth_revision
			  AND s.idle_expires_at > $3 AND s.absolute_expires_at > $3 AND u.state = 'active'
		)`, session.ID, session.User.ID, now).Scan(&valid); err != nil {
		return fmt.Errorf("validate source session: %w", err)
	}
	if !valid {
		return ErrForbidden
	}
	return nil
}

type rowScanner interface {
	Scan(...any) error
}

const bindingSelect = `
	SELECT binding.source_binding_id::text, binding.kind,
		COALESCE(source_grant.connector_account_id::text, ''),
		COALESCE(connector.display_name, ''), COALESCE(connector.login_name, ''),
		binding.library_id::text, library.library_key, library.name,
		COALESCE(binding.local_root_path, binding.root_reference), binding.root_reference, binding.state, binding.authority_revision,
		binding.created_at, binding.updated_at, binding.folders_left, binding.scan_finished_at, binding.changes_after_seconds,
		binding.unavailable_since, COALESCE(binding.unavailable_reason, ''),
		binding.photos, binding.waiting, binding.failed, binding.skipped, binding.created_by::text, binding.may_change,
		EXISTS (SELECT FROM carlina.users AS creator WHERE creator.user_id = binding.created_by AND creator.state = 'disabled')
	FROM carlina.source_bindings AS binding
	JOIN carlina.libraries AS library ON library.library_id = binding.library_id
	LEFT JOIN carlina.source_grants AS source_grant
	  ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
	LEFT JOIN carlina.connector_accounts AS connector
	  ON connector.connector_account_id = source_grant.connector_account_id`

func queryBinding(ctx context.Context, querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, bindingID string) (Binding, error) {
	binding, err := scanBinding(querier.QueryRow(ctx, bindingSelect+` WHERE binding.source_binding_id = $1::uuid`, bindingID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Binding{}, ErrNotFound
	}
	if err != nil {
		return Binding{}, fmt.Errorf("load source binding: %w", err)
	}
	return binding, nil
}

// seenBy leaves out what only the owner of a source may see.
func (binding *Binding) seenBy(userID string) {
	if binding.Yours = binding.createdBy == userID; !binding.Yours {
		binding.Status.Skipped = nil
	}
}

func scanBinding(row rowScanner) (Binding, error) {
	var binding Binding
	var foldersLeft *int
	var unavailableSince *time.Time
	var unavailableReason string
	if err := row.Scan(&binding.ID, &binding.Kind, &binding.ConnectorAccountID,
		&binding.ConnectorDisplayName, &binding.ConnectorLoginName,
		&binding.LibraryID, &binding.LibraryKey, &binding.LibraryName,
		&binding.RootPath, &binding.RootReference, &binding.State, &binding.AuthorityRevision,
		&binding.CreatedAt, &binding.UpdatedAt, &foldersLeft, &binding.Status.CheckedAt, &binding.Status.ChangesAfterSeconds,
		&unavailableSince, &unavailableReason,
		&binding.Status.Photos, &binding.Status.Waiting, &binding.Status.Failed, &binding.Status.Skipped, &binding.createdBy, &binding.MayChange, &binding.Status.Paused); err != nil {
		return Binding{}, err
	}
	binding.SourceBindingID = binding.ID
	binding.Revision = binding.AuthorityRevision
	if foldersLeft != nil && !binding.Status.Paused {
		binding.Status.Checking = &Checking{FoldersLeft: *foldersLeft}
	}
	if unavailableSince != nil {
		binding.Status.Unavailable = &Unavailable{Since: *unavailableSince, Reason: unavailableReason}
	}
	return binding, nil
}

func normalizeCreateGrant(input CreateGrantInput) (CreateGrantInput, error) {
	input.ConnectorAccountID = strings.ToLower(strings.TrimSpace(input.ConnectorAccountID))
	input.LibraryID = strings.ToLower(strings.TrimSpace(input.LibraryID))
	if !uuidPattern.MatchString(input.ConnectorAccountID) || !uuidPattern.MatchString(input.LibraryID) {
		return CreateGrantInput{}, ErrInvalidInput
	}
	root, err := nextcloud.NormalizeDAVPath(input.RootPath)
	if err != nil || len(root) > 2048 {
		return CreateGrantInput{}, fmt.Errorf("%w: root path must be a canonical DAV path of at most 2048 bytes", ErrInvalidInput)
	}
	input.RootPath = root
	return input, nil
}

func pathsOverlap(first, second string) bool {
	if first == second || first == "/" || second == "/" {
		return true
	}
	return strings.HasPrefix(first, second+"/") || strings.HasPrefix(second, first+"/")
}

func roleMayContribute(role string) bool {
	return role == identity.MembershipRoleOwner || role == identity.MembershipRoleManager ||
		role == identity.MembershipRoleContributor
}

func insertAudit(ctx context.Context, transaction pgx.Tx, session identity.Session, libraryID, eventType,
	subjectType, subjectID, requestID string, details map[string]any) error {
	document, err := json.Marshal(details)
	if err != nil {
		return fmt.Errorf("encode source audit details: %w", err)
	}
	requestID = strings.TrimSpace(requestID)
	if len(requestID) > 128 {
		requestID = requestID[:128]
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.audit_events (
			actor_user_id, actor_session_id, library_id, event_type, subject_type,
			subject_id, outcome, request_id, details
		)
		VALUES ($1::uuid, NULLIF($2, '')::uuid, $3::uuid, $4, $5, $6, 'success', NULLIF($7, ''), $8::jsonb)`,
		session.User.ID, session.ID, libraryID, eventType, subjectType, subjectID, requestID, document); err != nil {
		return fmt.Errorf("record source audit event: %w", err)
	}
	return nil
}
