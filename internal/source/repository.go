package source

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

const (
	scanLeaseDuration             = 2 * time.Minute
	grantAdvisorySeed       int64 = 0x4361726c536f75
	selectionAdvisorySeed   int64 = 0x4361726c53656c
	maximumScanPaths              = 100000
	selectionActivationPage       = 500
)

var (
	uuidPattern        = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	failureCodePattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)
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

func (repository *Repository) listGrants(ctx context.Context, session identity.Session) ([]Grant, error) {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin source grant listing: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return nil, err
	}
	rows, err := transaction.Query(ctx, grantSelect+`
		WHERE c.user_id = $1::uuid AND g.state IN ('active', 'inaccessible') AND c.state = 'active'
		  AND EXISTS (
			SELECT 1 FROM carlina.library_memberships AS m
			WHERE m.library_id = g.library_id AND m.user_id = $1::uuid AND m.state = 'active'
		  )
		ORDER BY l.name, g.root_path, g.source_grant_id`, session.User.ID)
	if err != nil {
		return nil, fmt.Errorf("list source grants: %w", err)
	}
	defer rows.Close()
	grants := make([]Grant, 0)
	for rows.Next() {
		grant, scanErr := scanGrant(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan source grant: %w", scanErr)
		}
		grants = append(grants, grant)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list source grants: %w", err)
	}
	rows.Close()
	if err := transaction.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit source grant listing: %w", err)
	}
	return grants, nil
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
	rows, err := transaction.Query(ctx, `
		SELECT binding.source_binding_id::text, binding.kind,
			COALESCE(source_grant.connector_account_id::text, ''),
			COALESCE(connector.display_name, ''), COALESCE(connector.login_name, ''),
			binding.library_id::text, library.library_key, library.name,
			binding.root_reference, binding.state, binding.runtime_available, binding.authority_revision,
			binding.created_at, binding.updated_at, binding.next_reconcile_at,
			binding.reconcile_generation, COALESCE(job.state, ''),
			scan.scan_id::text, scan.source_grant_id::text, scan.state, cardinality(scan.pending_paths),
			scan.directories_processed, scan.objects_seen, scan.ignored_seen, scan.created_at,
			scan.updated_at, scan.completed_at, scan.failure_code
		FROM carlina.source_bindings AS binding
		JOIN carlina.libraries AS library ON library.library_id = binding.library_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = binding.library_id
		 AND membership.user_id = $1::uuid AND membership.state = 'active'
		LEFT JOIN carlina.source_grants AS source_grant
		  ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
		LEFT JOIN carlina.connector_accounts AS connector
		  ON connector.connector_account_id = source_grant.connector_account_id
		LEFT JOIN carlina.library_memberships AS owner_membership
		  ON owner_membership.library_id = binding.library_id
		 AND owner_membership.user_id = connector.user_id AND owner_membership.state = 'active'
		LEFT JOIN carlina.users AS binding_creator ON binding_creator.user_id = binding.created_by
		LEFT JOIN carlina.library_memberships AS creator_membership
		  ON creator_membership.library_id = binding.library_id
		 AND creator_membership.user_id = binding.created_by AND creator_membership.state = 'active'
		LEFT JOIN carlina.jobs AS job ON job.job_id = binding.reconcile_job_id
		LEFT JOIN LATERAL (
			SELECT scan_id, source_grant_id, state, pending_paths, directories_processed,
				objects_seen, ignored_seen, created_at, updated_at, completed_at, failure_code
			FROM carlina.source_scans
			WHERE source_binding_id = binding.source_binding_id
			ORDER BY created_at DESC, scan_id DESC
			LIMIT 1
		) AS scan ON true
		WHERE ((binding.kind = 'local_readonly' AND binding.state = 'active' AND binding_creator.state = 'active'
			AND creator_membership.role IN ('owner', 'manager', 'contributor')) OR (
			binding.kind = 'nextcloud_dav' AND binding.state IN ('active', 'inaccessible')
			AND source_grant.state IN ('active', 'inaccessible')
			AND connector.state = 'active' AND connector.user_id = $1::uuid
			AND owner_membership.role IN ('owner', 'manager', 'contributor')
			AND EXISTS (
				SELECT 1 FROM carlina.connector_credentials AS credential
				WHERE credential.connector_account_id = connector.connector_account_id
				  AND credential.secret_kind = 'app_password' AND credential.state = 'active'
			)
		  ))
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
		bindings = append(bindings, binding)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate source bindings: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit source binding listing: %w", err)
	}
	return bindings, nil
}

// SyncLocalRootRuntime records whether this process has the exact configured
// local root identity for every persisted local binding.  It runs at API and
// worker startup so a removed or replaced operator root fails closed before a
// cached original, derivative, gallery row, search result, or queued scan can
// be reused.
func (repository *Repository) SyncLocalRootRuntime(ctx context.Context, roots *LocalRoots) error {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin local root runtime synchronization: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	type bindingRuntime struct {
		id, rootID, fingerprint, directoryFingerprint string
		available                                     bool
		jobID                                         *string
	}
	rows, err := transaction.Query(ctx, `
		SELECT source_binding_id::text, root_reference, root_fingerprint, local_root_directory_fingerprint,
			runtime_available, reconcile_job_id::text
		FROM carlina.source_bindings
		WHERE kind = 'local_readonly'
		FOR UPDATE`)
	if err != nil {
		return fmt.Errorf("lock local source bindings for runtime synchronization: %w", err)
	}
	bindings := make([]bindingRuntime, 0)
	for rows.Next() {
		var binding bindingRuntime
		if err := rows.Scan(&binding.id, &binding.rootID, &binding.fingerprint, &binding.directoryFingerprint, &binding.available, &binding.jobID); err != nil {
			return fmt.Errorf("scan local source binding runtime: %w", err)
		}
		bindings = append(bindings, binding)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate local source binding runtime: %w", err)
	}
	rows.Close()
	configured := roots.runtimeFingerprints()
	now := repository.now().UTC()
	for _, binding := range bindings {
		expected := qualifiedLocalDirectoryFingerprint(binding.directoryFingerprint) &&
			configured[binding.rootID] != "" && configured[binding.rootID] == binding.fingerprint
		if binding.available == expected {
			continue
		}
		if binding.jobID != nil && *binding.jobID != "" {
			if err := cancelSourceJob(ctx, transaction, *binding.jobID, now); err != nil {
				return fmt.Errorf("cancel unavailable local source reconciliation: %w", err)
			}
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_bindings
			SET runtime_available = $2, authority_revision = authority_revision + 1,
				reconcile_generation = reconcile_generation + 1, reconcile_job_id = NULL,
				next_reconcile_at = $3, updated_at = $3
			WHERE source_binding_id = $1::uuid`, binding.id, expected, now); err != nil {
			return fmt.Errorf("update local source runtime availability: %w", err)
		}
		if expected && !binding.available {
			// A matching manifest proves only that the root descriptor is back,
			// not that cached inventory still names the same bytes. Keep every
			// prior local object (and therefore every derivative/cache) hidden
			// until one complete fresh reconciliation reactivates its current
			// scan snapshot.
			if _, err := transaction.Exec(ctx, `
				UPDATE carlina.source_objects
				SET state = 'missing', missing_at = $2, updated_at = $2
				WHERE source_binding_id = $1::uuid AND state = 'active'`, binding.id, now); err != nil {
				return fmt.Errorf("hide local source objects pending safe reconciliation: %w", err)
			}
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_scans SET state = 'cancelled', completed_at = $2, updated_at = $2,
				lease_token = NULL, lease_expires_at = NULL
			WHERE source_binding_id = $1::uuid AND state = 'running'`, binding.id, now); err != nil {
			return fmt.Errorf("cancel unavailable local source scans: %w", err)
		}
		if err := cancelSourceMaterializationJobs(ctx, transaction, binding.id, now); err != nil {
			return fmt.Errorf("cancel unavailable local source materializations: %w", err)
		}
		if err := cancelSourcePreparationJobs(ctx, transaction, binding.id, now); err != nil {
			return fmt.Errorf("cancel unavailable local source preparations: %w", err)
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit local root runtime synchronization: %w", err)
	}
	return nil
}

func (repository *Repository) createLocalBinding(ctx context.Context, session identity.Session,
	input CreateLocalBindingInput, root LocalRoot, requestID string,
) (CreateBindingResult, error) {
	input.LibraryID = strings.ToLower(strings.TrimSpace(input.LibraryID))
	input.RootID = strings.TrimSpace(input.RootID)
	input.RootPath = strings.TrimSpace(input.RootPath)
	input.RootDirectoryFingerprint = strings.TrimSpace(input.RootDirectoryFingerprint)
	if !uuidPattern.MatchString(input.LibraryID) || input.RootID == "" || input.RootID != root.ID ||
		!localRootIDPattern.MatchString(input.RootID) || len(root.Fingerprint) != 64 || !qualifiedLocalDirectoryFingerprint(input.RootDirectoryFingerprint) {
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
	var existingID, existingFingerprint, existingRootPath, existingDirectoryFingerprint string
	err = transaction.QueryRow(ctx, `
		SELECT source_binding_id::text, root_fingerprint, local_root_path, local_root_directory_fingerprint
		FROM carlina.source_bindings
		WHERE library_id = $1::uuid AND kind = 'local_readonly' AND root_reference = $2 AND state = 'active'
		FOR UPDATE
	`, input.LibraryID, input.RootID).Scan(&existingID, &existingFingerprint, &existingRootPath, &existingDirectoryFingerprint)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return CreateBindingResult{}, fmt.Errorf("inspect local source binding: %w", err)
	}
	created := false
	bindingID := existingID
	if existingID != "" {
		if existingFingerprint != root.Fingerprint || existingRootPath != canonicalRootPath ||
			existingDirectoryFingerprint != input.RootDirectoryFingerprint {
			return CreateBindingResult{}, ErrConflict
		}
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
				source_binding_id, library_id, kind, root_reference, local_root_path, root_fingerprint, local_root_directory_fingerprint,
				state, active_policy_id, selection_generation, created_by, provenance, runtime_available
			) VALUES ($1::uuid, $2::uuid, 'local_readonly', $3, $4, $5, $6, 'active', $7::uuid, 1, $8::uuid, 'operator-manifest', TRUE)
		`, bindingID, input.LibraryID, input.RootID, canonicalRootPath, root.Fingerprint, input.RootDirectoryFingerprint, policyID, session.User.ID); err != nil {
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
	}
	binding, err := queryBinding(ctx, transaction, bindingID)
	if err != nil {
		return CreateBindingResult{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return CreateBindingResult{}, fmt.Errorf("commit local source binding creation: %w", err)
	}
	binding.RootLabel = root.Label
	return CreateBindingResult{Binding: binding, Created: created}, nil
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
	var kind, libraryID, systemRole, membershipRole string
	var reconcileJobID *string
	err = transaction.QueryRow(ctx, `
		SELECT binding.kind, binding.library_id::text, user_record.system_role, membership.role,
			binding.reconcile_job_id::text
		FROM carlina.source_bindings AS binding
		JOIN carlina.users AS user_record ON user_record.user_id = $2::uuid
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = binding.library_id AND membership.user_id = user_record.user_id
		WHERE binding.source_binding_id = $1::uuid AND binding.state = 'active'
		  AND user_record.state = 'active' AND membership.state = 'active'
		FOR UPDATE OF binding, membership
		FOR SHARE OF user_record
	`, bindingID, session.User.ID).Scan(&kind, &libraryID, &systemRole, &membershipRole, &reconcileJobID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("authorize source binding revocation: %w", err)
	}
	if kind == "nextcloud_dav" {
		if err := transaction.Rollback(ctx); err != nil {
			return fmt.Errorf("release generic source binding lock before DAV revocation: %w", err)
		}
		return repository.revokeGrant(ctx, session, bindingID, requestID)
	}
	if kind != "local_readonly" || systemRole != identity.SystemRoleAdmin ||
		(membershipRole != identity.MembershipRoleOwner && membershipRole != identity.MembershipRoleManager) {
		return ErrForbidden
	}
	now := repository.now().UTC()
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_bindings
		SET state = 'revoked', authority_revision = authority_revision + 1,
			reconcile_generation = reconcile_generation + 1, reconcile_job_id = NULL,
			next_reconcile_at = $2, updated_at = $2
		WHERE source_binding_id = $1::uuid`, bindingID, now); err != nil {
		return fmt.Errorf("revoke local source binding: %w", err)
	}
	if reconcileJobID != nil && *reconcileJobID != "" {
		if err := cancelSourceJob(ctx, transaction, *reconcileJobID, now); err != nil {
			return fmt.Errorf("cancel revoked local source reconciliation: %w", err)
		}
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_scans SET state = 'cancelled', completed_at = $2, updated_at = $2,
			lease_token = NULL, lease_expires_at = NULL
		WHERE source_binding_id = $1::uuid AND state = 'running'
	`, bindingID, now); err != nil {
		return fmt.Errorf("cancel revoked local source scans: %w", err)
	}
	if err := cancelSourceMaterializationJobs(ctx, transaction, bindingID, now); err != nil {
		return fmt.Errorf("cancel revoked local source materializations: %w", err)
	}
	if err := cancelSourcePreparationJobs(ctx, transaction, bindingID, now); err != nil {
		return fmt.Errorf("cancel revoked local source preparations: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_objects SET state = 'missing', missing_at = $2, updated_at = $2
		WHERE source_binding_id = $1::uuid AND state = 'active'
	`, bindingID, now); err != nil {
		return fmt.Errorf("hide revoked local source objects: %w", err)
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
		if (state == "active" || state == "inaccessible") && pathsOverlap(rootPath, input.RootPath) {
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
			SET state = 'active', authority_revision = source_grant.grant_revision,
				next_reconcile_at = source_grant.next_reconcile_at,
				reconcile_generation = source_grant.reconcile_generation,
				reconcile_job_id = source_grant.reconcile_job_id, updated_at = source_grant.updated_at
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
	}
	if created {
		if err := insertAudit(ctx, transaction, session, input.LibraryID, "source.grant_created", "source_grant",
			grantID, requestID, map[string]any{"root_path": input.RootPath, "connector_account_id": input.ConnectorAccountID}); err != nil {
			return CreateGrantResult{}, err
		}
	}
	grant, err := queryGrant(ctx, transaction, grantID)
	if err != nil {
		return CreateGrantResult{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return CreateGrantResult{}, fmt.Errorf("commit source grant creation: %w", err)
	}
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
		  AND binding.state IN ('active', 'inaccessible')
		  AND source_grant.state IN ('active', 'inaccessible')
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
	var reconcileJobID *string
	if err := transaction.QueryRow(ctx, `
		SELECT g.library_id::text, g.reconcile_job_id::text
		FROM carlina.source_grants AS g
		JOIN carlina.connector_accounts AS c ON c.connector_account_id = g.connector_account_id
		WHERE g.source_grant_id = $1::uuid AND c.user_id = $2::uuid
		  AND g.state IN ('active', 'inaccessible')
		FOR UPDATE OF g, c
	`, grantID, session.User.ID).Scan(&libraryID, &reconcileJobID); errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return fmt.Errorf("authorize source grant revocation: %w", err)
	}
	if command, err := transaction.Exec(ctx, `
		UPDATE carlina.source_grants
		SET state = 'revoked', grant_revision = grant_revision + 1,
			reconcile_generation = reconcile_generation + 1, reconcile_job_id = NULL,
			next_reconcile_at = $2, updated_at = $2, revoked_at = $2
		WHERE source_grant_id = $1::uuid AND state IN ('active', 'inaccessible')
	`, grantID, now); err != nil {
		return fmt.Errorf("revoke source grant: %w", err)
	} else if command.RowsAffected() != 1 {
		return ErrConflict
	}
	if command, err := transaction.Exec(ctx, `
		UPDATE carlina.source_bindings AS binding
		SET state = 'revoked', authority_revision = source_grant.grant_revision,
			next_reconcile_at = source_grant.next_reconcile_at,
			reconcile_generation = source_grant.reconcile_generation,
			reconcile_job_id = source_grant.reconcile_job_id, updated_at = source_grant.updated_at
		FROM carlina.source_grants AS source_grant
		WHERE binding.nextcloud_source_grant_id = source_grant.source_grant_id
		  AND binding.source_binding_id = source_grant.source_grant_id
		  AND binding.kind = 'nextcloud_dav' AND source_grant.source_grant_id = $1::uuid
		  AND binding.state = source_grant.state`, grantID); err != nil {
		return fmt.Errorf("revoke DAV source binding: %w", err)
	} else if command.RowsAffected() != 1 {
		return ErrConflict
	}
	if reconcileJobID != nil && *reconcileJobID != "" {
		if err := cancelSourceJob(ctx, transaction, *reconcileJobID, now); err != nil {
			return fmt.Errorf("cancel revoked DAV source reconciliation: %w", err)
		}
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_scans
		SET state = 'cancelled', completed_at = $2, updated_at = $2,
			lease_token = NULL, lease_expires_at = NULL
		WHERE source_grant_id = $1::uuid AND state = 'running'`, grantID, now); err != nil {
		return fmt.Errorf("cancel revoked source scans: %w", err)
	}
	if err := cancelSourceMaterializationJobs(ctx, transaction, grantID, now); err != nil {
		return fmt.Errorf("cancel revoked DAV source materializations: %w", err)
	}
	if err := cancelSourcePreparationJobs(ctx, transaction, grantID, now); err != nil {
		return fmt.Errorf("cancel revoked DAV source preparations: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_objects
		SET state = 'missing', missing_at = $2, updated_at = $2
		WHERE source_grant_id = $1::uuid AND state = 'active'`, grantID, now); err != nil {
		return fmt.Errorf("hide revoked source objects: %w", err)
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
}

// authorizeSelection keeps selection authority at owner/manager. DAV retains
// its connector owner and app-password fences; local sources require only a
// live binding and the caller's current library membership.
func (repository *Repository) authorizeSelection(ctx context.Context, transaction pgx.Tx,
	session identity.Session, grantID string, lock bool,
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
		// SHARE locks keep revocation fenced without conflicting with an
		// analysis publisher that already holds the same membership SHARE lock.
		locking = " FOR UPDATE OF binding FOR SHARE OF membership, policy"
	}
	var authorization selectionAuthorization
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
		WHERE binding.source_binding_id = $1::uuid AND binding.state IN ('active', 'inaccessible')
		  AND membership.state = 'active'
		  AND (binding.kind = 'local_readonly' OR (
			binding.kind = 'nextcloud_dav' AND source_grant.state IN ('active', 'inaccessible')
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
	if role != identity.MembershipRoleOwner && role != identity.MembershipRoleManager {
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
	policy, found, err := findSelectionPolicyByDigest(ctx, transaction, authorization.SourceBindingID, compiled.Digest())
	if err != nil {
		return CreateSelectionPolicyResult{}, err
	}
	if found {
		if err := transaction.Commit(ctx); err != nil {
			return CreateSelectionPolicyResult{}, fmt.Errorf("commit source selection idempotency lookup: %w", err)
		}
		return CreateSelectionPolicyResult{Policy: policy, Created: false}, nil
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
	if err := transaction.Commit(ctx); err != nil {
		return CreateSelectionPolicyResult{}, fmt.Errorf("commit source selection creation: %w", err)
	}
	return CreateSelectionPolicyResult{Policy: policy, Created: true}, nil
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
		CallerDecisions:  make([]SelectionDecision, 0, len(input.Samples)),
		InventorySamples: make([]SelectionPreviewPath, 0, maximumPreviewSelectionPaths)}
	for _, sample := range input.Samples {
		decision, decisionErr := compiled.Decide(sample)
		if decisionErr != nil {
			return PreviewSelectionResult{}, decisionErr
		}
		result.CallerDecisions = append(result.CallerDecisions, decision)
	}
	if err := repository.previewSelectionInventory(ctx, transaction, authorization, compiled, &result); err != nil {
		return PreviewSelectionResult{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return PreviewSelectionResult{}, fmt.Errorf("commit source selection preview: %w", err)
	}
	return result, nil
}

func (repository *Repository) previewSelectionInventory(ctx context.Context, transaction pgx.Tx,
	authorization selectionAuthorization, compiled *CompiledSelection, result *PreviewSelectionResult,
) error {
	rows, err := transaction.Query(ctx, `
		SELECT object.source_object_id::text, object.path,
			COALESCE(previous.action, 'exclude')
		FROM carlina.source_objects AS object
		LEFT JOIN carlina.source_selection_decisions AS previous
		  ON previous.source_object_id = object.source_object_id
		 AND previous.policy_id = $2::uuid
		WHERE object.source_binding_id = $1::uuid AND object.state = 'active' AND object.mutation_state = 'active'
		ORDER BY object.path, object.source_object_id
		LIMIT $3
	`, authorization.SourceBindingID, authorization.ActivePolicyID, maximumPreviewSelectionObjects+1)
	if err != nil {
		return fmt.Errorf("list source selection preview inventory: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var objectID, absolutePath string
		var previousAction SelectionAction
		if err := rows.Scan(&objectID, &absolutePath, &previousAction); err != nil {
			return fmt.Errorf("scan source selection preview object: %w", err)
		}
		if result.Evaluation.Evaluated == maximumPreviewSelectionObjects {
			result.Evaluation.Truncated = true
			break
		}
		path, err := selectionRelativePath(authorization, absolutePath)
		if err != nil {
			return err
		}
		decision, err := compiled.Decide(path)
		if err != nil {
			return err
		}
		result.Evaluation.Evaluated++
		if decision.Included {
			result.Evaluation.Included++
		} else {
			result.Evaluation.Excluded++
		}
		if previousAction != decision.Action {
			result.Evaluation.Changed++
			if previousAction == SelectionInclude {
				result.Evaluation.Hidden++
			} else {
				result.Evaluation.Reactivated++
			}
		}
		if len(result.InventorySamples) < maximumPreviewSelectionPaths {
			result.InventorySamples = append(result.InventorySamples, SelectionPreviewPath{
				SourceObjectID: objectID, Decision: decision, PreviousAction: previousAction,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate source selection preview inventory: %w", err)
	}
	return nil
}

func (repository *Repository) activateSelectionPolicy(ctx context.Context, session identity.Session,
	grantID, policyID, requestID string,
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
	authorization, err = repository.flipSelectionAuthority(ctx, transaction, session, authorization, policy, requestID, result.Evaluation, true)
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
		return localSelectionPath(authorization.LocalRootPath, path)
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
	requestID string, evaluation SelectionEvaluation, eagerCleanup bool,
) (selectionAuthorization, error) {
	now := repository.now().UTC()
	newGeneration := authorization.SelectionGeneration + 1
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_scans
		SET state = 'cancelled', completed_at = $2, updated_at = $2,
			lease_token = NULL, lease_expires_at = NULL
		WHERE source_binding_id = $1::uuid AND state = 'running'
	`, authorization.SourceBindingID, now); err != nil {
		return selectionAuthorization{}, fmt.Errorf("cancel superseded source scans: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.jobs AS job
		SET state = 'cancelled', cancel_requested_at = $2, finished_at = $2, updated_at = $2
		WHERE job.job_id IN (
			SELECT reconcile_job_id FROM carlina.source_bindings WHERE source_binding_id = $1::uuid
		) AND job.queue = 'source' AND job.kind = 'source.reconcile'
		  AND job.state IN ('queued', 'waiting')
	`, authorization.SourceBindingID, now); err != nil {
		return selectionAuthorization{}, fmt.Errorf("cancel queued superseded source reconciliations: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.jobs AS job
		SET cancel_requested_at = COALESCE(cancel_requested_at, $2), updated_at = $2
		WHERE job.job_id IN (
			SELECT reconcile_job_id FROM carlina.source_bindings WHERE source_binding_id = $1::uuid
		) AND job.queue = 'source' AND job.kind = 'source.reconcile'
		  AND job.state = 'running'
	`, authorization.SourceBindingID, now); err != nil {
		return selectionAuthorization{}, fmt.Errorf("request cancellation of running source reconciliation: %w", err)
	}
	if eagerCleanup {
		if _, err := transaction.Exec(ctx, `
		WITH cancelled AS (
			UPDATE carlina.jobs AS job
			SET state = 'cancelled', cancel_requested_at = $2, finished_at = $2, updated_at = $2
			FROM carlina.source_materializations AS materialization
			JOIN carlina.source_objects AS object
			  ON object.source_object_id = materialization.source_object_id
			WHERE job.job_id = materialization.materialization_job_id
			  AND object.source_binding_id = $1::uuid
			  AND materialization.state = 'requested'
			  AND materialization.source_binding_id = $3::uuid
			  AND (materialization.selection_policy_id <> $4::uuid
				OR materialization.selection_generation <> $5
				OR materialization.selection_digest <> $6)
			  AND job.queue = 'source' AND job.kind = 'source.materialize'
			  AND job.state IN ('queued', 'waiting')
			RETURNING job.job_id
		)
		UPDATE carlina.source_materializations AS materialization
		SET state = 'failed', failure_code = 'source.cancelled', completed_at = $2, updated_at = $2
		FROM cancelled
		WHERE materialization.materialization_job_id = cancelled.job_id
		  AND materialization.state = 'requested'
	`, authorization.SourceBindingID, now, authorization.SourceBindingID, policy.ID, newGeneration, policy.Digest); err != nil {
			return selectionAuthorization{}, fmt.Errorf("cancel queued superseded source materializations: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
		UPDATE carlina.jobs AS job
		SET cancel_requested_at = COALESCE(cancel_requested_at, $2), updated_at = $2
		FROM carlina.source_materializations AS materialization
		JOIN carlina.source_objects AS object
		  ON object.source_object_id = materialization.source_object_id
		WHERE job.job_id = materialization.materialization_job_id
		  AND object.source_binding_id = $1::uuid
		  AND materialization.state = 'requested'
		  AND materialization.source_binding_id = $3::uuid
		  AND (materialization.selection_policy_id <> $4::uuid
			OR materialization.selection_generation <> $5
			OR materialization.selection_digest <> $6)
		  AND job.queue = 'source' AND job.kind = 'source.materialize'
		  AND job.state = 'running'
	`, authorization.SourceBindingID, now, authorization.SourceBindingID, policy.ID, newGeneration, policy.Digest); err != nil {
			return selectionAuthorization{}, fmt.Errorf("request cancellation of running superseded source materializations: %w", err)
		}
		if err := cancelSourcePreparationJobs(ctx, transaction, authorization.SourceBindingID, now); err != nil {
			return selectionAuthorization{}, fmt.Errorf("cancel superseded source preparations: %w", err)
		}
	}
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
		WHERE source_binding_id = $1::uuid AND state IN ('active', 'inaccessible')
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
		SET authority_revision = authority_revision + 1, reconcile_generation = reconcile_generation + 1,
			reconcile_job_id = NULL, next_reconcile_at = $2, updated_at = $2
		WHERE source_binding_id = $1::uuid AND state IN ('active', 'inaccessible')
	`, authorization.SourceBindingID, now); err != nil {
		return selectionAuthorization{}, fmt.Errorf("fence source reconciliation after selection activation: %w", err)
	}
	if authorization.Kind == "nextcloud_dav" {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_grants
			SET grant_revision = grant_revision + 1, reconcile_generation = reconcile_generation + 1,
				reconcile_job_id = NULL, next_reconcile_at = $2, updated_at = $2
			WHERE source_grant_id = $1::uuid AND state IN ('active', 'inaccessible')
		`, authorization.GrantID, now); err != nil {
			return selectionAuthorization{}, fmt.Errorf("fence DAV source reconciliation after selection activation: %w", err)
		}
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

type scanStep struct {
	ScanID              string
	GrantID             string
	GrantRevision       int64
	SourceBindingID     string
	SelectionPolicyID   string
	SelectionGeneration int64
	SelectionDigest     string
	Selection           *CompiledSelection
	ConnectorID         string
	ConnectorUpdatedAt  time.Time
	LibraryID           string
	RootPath            string
	Directory           string
	CanonicalUserID     string
	LeaseToken          string
	ActorUserID         string
	ActorSessionID      string
	RequestID           string
	PendingPaths        []string
	ProcessedPaths      []string
	Directories         int
	Objects             int
	Ignored             int
	ScanCreatedAt       time.Time
	ScanUpdatedAt       time.Time
	Scheduled           bool
	ScheduledJobID      string
	ScheduledWorker     string
	ScheduledLease      string
	Generation          int64
	Interval            time.Duration
	CompletedScan       *Scan
}

// lockDAVScanBinding preserves the repository-wide source-binding-first lock
// order before a DAV scan locks its grant, selection, connector, membership,
// or job witnesses. Derivative publication takes the same binding first and
// only then locks those source-authority rows; relying on a joined FOR UPDATE
// query to choose that order permits a reconcile/publication deadlock.
func lockDAVScanBinding(ctx context.Context, transaction pgx.Tx, bindingID string) error {
	var lockedID string
	err := transaction.QueryRow(ctx, `
		SELECT binding.source_binding_id::text
		FROM carlina.source_bindings AS binding
		WHERE binding.source_binding_id = $1::uuid
		  AND binding.kind = 'nextcloud_dav'
		/* carlina:lock-dav-binding-for-reconcile */
		FOR UPDATE OF binding
	`, bindingID).Scan(&lockedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("lock DAV source binding for scan: %w", err)
	}
	if lockedID != bindingID {
		return ErrConflict
	}
	return nil
}

func (repository *Repository) acquireStep(ctx context.Context, session identity.Session, grantID, requestID string) (scanStep, error) {
	if !uuidPattern.MatchString(grantID) {
		return scanStep{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return scanStep{}, fmt.Errorf("begin source scan step: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return scanStep{}, err
	}
	if err := lockDAVScanBinding(ctx, transaction, grantID); errors.Is(err, ErrNotFound) {
		return scanStep{}, ErrForbidden
	} else if err != nil {
		return scanStep{}, err
	}
	var step scanStep
	step.GrantID, step.ActorUserID, step.ActorSessionID, step.RequestID = grantID, session.User.ID, session.ID, requestID
	var role, grantState, connectorState string
	if err := transaction.QueryRow(ctx, `
		SELECT g.grant_revision, g.connector_account_id::text, g.library_id::text, g.root_path, g.state,
			binding.source_binding_id::text, binding.selection_generation,
			policy.policy_id::text, policy.definition_digest,
			c.external_subject, c.state, c.updated_at, m.role
		FROM carlina.source_grants AS g
		JOIN carlina.source_bindings AS binding
		  ON binding.nextcloud_source_grant_id = g.source_grant_id
		 AND binding.source_binding_id = g.source_grant_id
		 AND binding.kind = 'nextcloud_dav'
		 AND binding.authority_revision = g.grant_revision
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id
		 AND policy.source_binding_id = binding.source_binding_id
		JOIN carlina.connector_accounts AS c ON c.connector_account_id = g.connector_account_id
		JOIN carlina.library_memberships AS m ON m.library_id = g.library_id AND m.user_id = c.user_id
		WHERE g.source_grant_id = $1::uuid AND c.user_id = $2::uuid AND c.provider = 'nextcloud'
		  AND binding.state IN ('active', 'inaccessible')
		  AND m.state = 'active'
		  AND EXISTS (
			SELECT 1 FROM carlina.connector_credentials AS k
			WHERE k.connector_account_id = c.connector_account_id
			  AND k.secret_kind = 'app_password' AND k.state = 'active'
		  )
		FOR UPDATE OF g, binding, policy
		FOR SHARE OF c, m`, grantID, session.User.ID).Scan(
		&step.GrantRevision, &step.ConnectorID, &step.LibraryID, &step.RootPath, &grantState,
		&step.SourceBindingID, &step.SelectionGeneration, &step.SelectionPolicyID, &step.SelectionDigest,
		&step.CanonicalUserID, &connectorState, &step.ConnectorUpdatedAt, &role); errors.Is(err, pgx.ErrNoRows) {
		return scanStep{}, ErrForbidden
	} else if err != nil {
		return scanStep{}, fmt.Errorf("authorize source scan: %w", err)
	}
	if (grantState != "active" && grantState != "inaccessible") || connectorState != "active" {
		return scanStep{}, ErrConflict
	}
	if !roleMayContribute(role) {
		return scanStep{}, ErrForbidden
	}
	if err := repository.loadStepSelection(ctx, transaction, &step); err != nil {
		return scanStep{}, err
	}
	if err := repository.requireNoActivePreparation(ctx, transaction, step.SourceBindingID); err != nil {
		return scanStep{}, err
	}
	return repository.acquireScanLease(ctx, transaction, step, "")
}

func (repository *Repository) acquireScheduledStep(ctx context.Context, lease jobs.Lease,
	target ScheduledReconcile) (scanStep, error) {
	if !validScheduledReconcile(lease, target) {
		return scanStep{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return scanStep{}, fmt.Errorf("begin scheduled source scan step: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := lockDAVScanBinding(ctx, transaction, target.GrantID); err != nil {
		return scanStep{}, err
	}

	step := scanStep{
		GrantID: target.GrantID, ActorSessionID: "", RequestID: "source-reconcile:" + lease.JobID,
		Scheduled: true, ScheduledJobID: lease.JobID, ScheduledWorker: lease.WorkerID,
		ScheduledLease: lease.Token, Generation: target.Generation,
		Interval: time.Duration(target.IntervalSeconds) * time.Second,
	}
	var role string
	if err := transaction.QueryRow(ctx, `
		SELECT g.grant_revision, g.connector_account_id::text, g.library_id::text, g.root_path,
			binding.source_binding_id::text, binding.selection_generation,
			policy.policy_id::text, policy.definition_digest,
			c.external_subject, c.updated_at, c.user_id::text, m.role
		FROM carlina.source_grants AS g
		JOIN carlina.source_bindings AS binding
		  ON binding.nextcloud_source_grant_id = g.source_grant_id
		 AND binding.source_binding_id = g.source_grant_id
		 AND binding.kind = 'nextcloud_dav'
		 AND binding.authority_revision = g.grant_revision
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id
		 AND policy.source_binding_id = binding.source_binding_id
		JOIN carlina.connector_accounts AS c ON c.connector_account_id = g.connector_account_id
		JOIN carlina.users AS u ON u.user_id = c.user_id
		JOIN carlina.library_memberships AS m
		  ON m.library_id = g.library_id AND m.user_id = c.user_id
		JOIN carlina.jobs AS job ON job.job_id = g.reconcile_job_id
		WHERE g.source_grant_id = $1::uuid AND g.grant_revision = $2
		  AND g.reconcile_generation = $3 AND g.reconcile_job_id = $4::uuid
		  AND g.state IN ('active', 'inaccessible') AND binding.state IN ('active', 'inaccessible')
		  AND c.provider = 'nextcloud' AND c.state = 'active'
		  AND u.state = 'active' AND m.state = 'active'
		  AND job.queue = 'source' AND job.kind = 'source.reconcile' AND job.state = 'running'
		  AND job.job_id = $4::uuid AND job.lease_owner = $5 AND job.lease_token = $6::uuid
		  AND job.lease_expires_at > clock_timestamp() AND job.cancel_requested_at IS NULL
		  AND EXISTS (
			SELECT 1 FROM carlina.connector_credentials AS credential
			WHERE credential.connector_account_id = c.connector_account_id
			  AND credential.secret_kind = 'app_password' AND credential.state = 'active'
		  )
		FOR UPDATE OF g, binding, policy, job
		FOR SHARE OF c, u, m`, target.GrantID, target.GrantRevision,
		target.Generation, lease.JobID, lease.WorkerID, lease.Token).Scan(
		&step.GrantRevision, &step.ConnectorID, &step.LibraryID, &step.RootPath,
		&step.SourceBindingID, &step.SelectionGeneration, &step.SelectionPolicyID, &step.SelectionDigest,
		&step.CanonicalUserID, &step.ConnectorUpdatedAt, &step.ActorUserID, &role); errors.Is(err, pgx.ErrNoRows) {
		return scanStep{}, ErrNotFound
	} else if err != nil {
		return scanStep{}, fmt.Errorf("authorize scheduled source scan: %w", err)
	}
	if !roleMayContribute(role) {
		return scanStep{}, ErrNotFound
	}
	if err := repository.loadStepSelection(ctx, transaction, &step); err != nil {
		return scanStep{}, err
	}

	var existing Scan
	var completedAt sql.NullTime
	var failureCode sql.NullString
	var existingBindingID, existingPolicyID, existingDigest string
	var existingGeneration int64
	err = transaction.QueryRow(ctx, `
		SELECT scan_id::text, state, cardinality(pending_paths), directories_processed,
			objects_seen, ignored_seen, created_at, updated_at, completed_at, failure_code,
			source_binding_id::text, selection_policy_id::text, selection_generation, selection_digest
		FROM carlina.source_scans
		WHERE source_grant_id = $1::uuid AND reconcile_job_id = $2::uuid
		FOR UPDATE`, target.GrantID, lease.JobID).Scan(
		&existing.ID, &existing.State, &existing.PendingDirectories,
		&existing.DirectoriesProcessed, &existing.ObjectsSeen, &existing.IgnoredSeen,
		&existing.CreatedAt, &existing.UpdatedAt, &completedAt, &failureCode,
		&existingBindingID, &existingPolicyID, &existingGeneration, &existingDigest)
	if err == nil {
		if existingBindingID != step.SourceBindingID || existingPolicyID != step.SelectionPolicyID ||
			existingGeneration != step.SelectionGeneration || existingDigest != step.SelectionDigest {
			return scanStep{}, ErrConflict
		}
		existing.GrantID = target.GrantID
		existing.FailureCode = failureCode.String
		if completedAt.Valid {
			existing.CompletedAt = &completedAt.Time
		}
		switch existing.State {
		case "completed":
			step.CompletedScan = &existing
			if err := transaction.Commit(ctx); err != nil {
				return scanStep{}, fmt.Errorf("commit completed scheduled source scan lookup: %w", err)
			}
			return step, nil
		case "running":
			// acquireScanLease resumes this exact scan below.
		default:
			return scanStep{}, ErrConflict
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return scanStep{}, fmt.Errorf("load scheduled source scan: %w", err)
	}
	if err := repository.requireNoActivePreparation(ctx, transaction, step.SourceBindingID); err != nil {
		return scanStep{}, err
	}
	return repository.acquireScanLease(ctx, transaction, step, lease.JobID)
}

func (repository *Repository) loadStepSelection(ctx context.Context, transaction pgx.Tx, step *scanStep) error {
	if step == nil || step.SourceBindingID == "" || step.SelectionPolicyID == "" ||
		step.SelectionGeneration < 1 || step.SelectionDigest == "" {
		return ErrConflict
	}
	policy, err := loadSelectionPolicy(ctx, transaction, step.SourceBindingID, step.SelectionPolicyID)
	if err != nil {
		return err
	}
	compiled, err := compileStoredSelection(policy)
	if err != nil {
		return err
	}
	if compiled.Digest() != step.SelectionDigest {
		return ErrConflict
	}
	step.Selection = compiled
	return nil
}

func (repository *Repository) acquireScanLease(ctx context.Context, transaction pgx.Tx, step scanStep,
	scheduledJobID string) (scanStep, error) {
	now := repository.now().UTC()
	var leaseToken sql.NullString
	var leaseExpires, scanConnectorUpdated sql.NullTime
	var scanBindingID, scanPolicyID, scanDigest string
	var scanGeneration int64
	err := transaction.QueryRow(ctx, `
		SELECT scan_id::text, pending_paths, processed_paths, directories_processed,
			objects_seen, ignored_seen, lease_token::text, lease_expires_at, created_at, updated_at,
			source_binding_id::text, selection_policy_id::text, selection_generation, selection_digest,
			connector_updated_at
		FROM carlina.source_scans
		WHERE source_grant_id = $1::uuid AND state = 'running'
		FOR UPDATE`, step.GrantID).Scan(&step.ScanID, &step.PendingPaths, &step.ProcessedPaths,
		&step.Directories, &step.Objects, &step.Ignored, &leaseToken, &leaseExpires,
		&step.ScanCreatedAt, &step.ScanUpdatedAt, &scanBindingID,
		&scanPolicyID, &scanGeneration, &scanDigest, &scanConnectorUpdated)
	createScan := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !createScan {
		return scanStep{}, fmt.Errorf("resume source scan: %w", err)
	}
	if !createScan {
		if leaseToken.Valid && leaseExpires.Valid && leaseExpires.Time.After(now) {
			return scanStep{}, ErrBusy
		}
		if scanBindingID != step.SourceBindingID || scanPolicyID != step.SelectionPolicyID ||
			scanGeneration != step.SelectionGeneration || scanDigest != step.SelectionDigest {
			return scanStep{}, ErrConflict
		}
		if !scanConnectorUpdated.Valid || !scanConnectorUpdated.Time.Equal(step.ConnectorUpdatedAt) {
			if err := repository.lockCurrentScheduledDAVStep(ctx, transaction, step); err != nil {
				return scanStep{}, err
			}
			if err := repository.retireDAVCredentialStep(ctx, transaction, step, now); err != nil {
				return scanStep{}, err
			}
			if step.Scheduled {
				if err := transaction.Commit(ctx); err != nil {
					return scanStep{}, err
				}
				return scanStep{}, ErrConflict
			}
			createScan = true
		}
	}
	if step.SourceBindingID == "" || step.SelectionPolicyID == "" || step.SelectionGeneration < 1 ||
		step.SelectionDigest == "" || step.Selection == nil || step.ConnectorUpdatedAt.IsZero() {
		return scanStep{}, ErrConflict
	}
	if createScan {
		step.PendingPaths, step.ProcessedPaths = []string{step.RootPath}, []string{}
		step.Directories, step.Objects, step.Ignored = 0, 0, 0
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.source_scans
				(source_grant_id, grant_revision, source_binding_id, authority_revision, selection_policy_id,
				 selection_generation, selection_digest, pending_paths, processed_paths, started_by, reconcile_job_id, connector_updated_at)
			VALUES ($1::uuid, $2, $3::uuid, $2, $4::uuid, $5, $6, $7::text[], ARRAY[]::text[], $8::uuid, NULLIF($9, '')::uuid, $10)
			RETURNING scan_id::text, created_at, updated_at`, step.GrantID, step.GrantRevision,
			step.SourceBindingID, step.SelectionPolicyID, step.SelectionGeneration, step.SelectionDigest,
			step.PendingPaths, step.ActorUserID, scheduledJobID, step.ConnectorUpdatedAt).Scan(
			&step.ScanID, &step.ScanCreatedAt, &step.ScanUpdatedAt); err != nil {
			return scanStep{}, fmt.Errorf("start source scan: %w", err)
		}
	}
	if len(step.PendingPaths) == 0 {
		return scanStep{}, fmt.Errorf("%w: running source scan has no pending path", ErrConflict)
	}
	step.Directory = step.PendingPaths[0]
	if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&step.LeaseToken); err != nil {
		return scanStep{}, err
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.source_scans SET lease_token=$2::uuid, lease_expires_at=$3, updated_at=$4,
		 reconcile_job_id=CASE WHEN NULLIF($5,'')::uuid IS NULL THEN reconcile_job_id ELSE NULLIF($5,'')::uuid END
		WHERE scan_id=$1::uuid`, step.ScanID, step.LeaseToken, now.Add(scanLeaseDuration), now, scheduledJobID)
	if err != nil {
		return scanStep{}, err
	}
	if command.RowsAffected() != 1 {
		return scanStep{}, ErrBusy
	}
	step.ScanUpdatedAt = now
	if err := transaction.Commit(ctx); err != nil {
		return scanStep{}, fmt.Errorf("commit source scan lease: %w", err)
	}
	return step, nil
}

// lockCurrentScheduledDAVStep is the publication fence for an acquired DAV
// directory. Binding and current source authority locks must already be held.
func (repository *Repository) lockCurrentScheduledDAVStep(ctx context.Context, transaction pgx.Tx, step scanStep) error {
	if !step.Scheduled {
		return nil
	}
	var expires time.Time
	err := transaction.QueryRow(ctx, `
		SELECT job.lease_expires_at FROM carlina.jobs job
		JOIN carlina.source_grants g ON g.reconcile_job_id=job.job_id
		JOIN carlina.source_bindings b ON b.source_binding_id=g.source_grant_id
		 AND b.nextcloud_source_grant_id=g.source_grant_id AND b.kind='nextcloud_dav'
		WHERE g.source_grant_id=$1::uuid AND b.source_binding_id=$2::uuid
		 AND g.reconcile_generation=$3 AND b.reconcile_generation=$3
		 AND g.grant_revision=$4 AND b.authority_revision=$4
		 AND job.job_id=$5::uuid AND b.reconcile_job_id=job.job_id
		 AND job.queue='source' AND job.kind='source.reconcile' AND job.state='running'
		 AND job.lease_owner=$6 AND job.lease_token=$7::uuid
		 AND job.cancel_requested_at IS NULL
		FOR UPDATE OF job`, step.GrantID, step.SourceBindingID, step.Generation, step.GrantRevision,
		step.ScheduledJobID, step.ScheduledWorker, step.ScheduledLease).Scan(&expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return fmt.Errorf("lock current scheduled DAV publication: %w", err)
	}
	var now time.Time
	if err := transaction.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return fmt.Errorf("read locked scheduled DAV publication clock: %w", err)
	}
	if !expires.After(now) {
		return ErrConflict
	}
	return nil
}

// retireDAVCredentialStep retires only the locked old scan and its exact current
// scheduled job. Its caller holds the binding, source authority and job fences.
func (repository *Repository) retireDAVCredentialStep(ctx context.Context, transaction pgx.Tx, step scanStep, now time.Time) error {
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_scans SET state='failed', failure_code='connector_credential_changed',
		 completed_at=$2, updated_at=$2, lease_token=NULL, lease_expires_at=NULL
		WHERE scan_id=$1::uuid`, step.ScanID, now); err != nil {
		return err
	}
	if !step.Scheduled {
		return nil
	}
	if err := cancelSourceJob(ctx, transaction, step.ScheduledJobID, now); err != nil {
		return err
	}
	command, err := transaction.Exec(ctx, `UPDATE carlina.source_grants
	 SET reconcile_generation=reconcile_generation+1,reconcile_job_id=NULL,next_reconcile_at=$4,updated_at=$4
	 WHERE source_grant_id=$1::uuid AND reconcile_job_id=$2::uuid AND reconcile_generation=$3`, step.GrantID, step.ScheduledJobID, step.Generation, now)
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return ErrConflict
	}
	command, err = transaction.Exec(ctx, `UPDATE carlina.source_bindings
	 SET reconcile_generation=reconcile_generation+1,reconcile_job_id=NULL,next_reconcile_at=$4,updated_at=$4
	 WHERE source_binding_id=$1::uuid AND reconcile_job_id=$2::uuid AND reconcile_generation=$3`, step.SourceBindingID, step.ScheduledJobID, step.Generation, now)
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}

type discoveredObject struct {
	ExternalID    string
	IdentityKind  string
	Path          string
	Name          string
	IsCollection  bool
	MediaType     string
	ETag          string
	ContentLength *int64
	ModifiedAt    *time.Time
	Permissions   string
	OwnerID       string
	MountType     string
	Encrypted     *bool
	// TooLarge is set for a local file over the size limit. It was not read.
	TooLarge bool
}

func (repository *Repository) applyStep(ctx context.Context, step scanStep, objects []discoveredObject,
	ignored int, binding nextcloudBinding) (Scan, error) {
	if !validStep(step) || step.Selection == nil || ignored < 0 || len(objects) == 0 || len(objects) > nextcloud.MaxDAVDirectoryEntries {
		return Scan{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Scan{}, fmt.Errorf("begin source scan reconciliation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := publish(ctx, transaction, binding); err != nil {
		return Scan{}, err
	}
	if err := lockDAVScanBinding(ctx, transaction, step.SourceBindingID); err != nil {
		if errors.Is(err, ErrNotFound) {
			return Scan{}, ErrConflict
		}
		return Scan{}, err
	}
	var pending, processed []string
	var state string
	var authorityRevision, grantRevision int64
	var directories, objectsSeen, ignoredSeen int
	var connectorUpdated time.Time
	if err := transaction.QueryRow(ctx, `
		SELECT s.state, s.authority_revision, s.grant_revision, s.pending_paths, s.processed_paths,
			s.directories_processed, s.objects_seen, s.ignored_seen, c.updated_at
		FROM carlina.source_scans AS s
		JOIN carlina.source_grants AS g ON g.source_grant_id = s.source_grant_id
		JOIN carlina.connector_accounts AS c ON c.connector_account_id = g.connector_account_id
		JOIN carlina.source_bindings AS binding
		  ON binding.nextcloud_source_grant_id = g.source_grant_id
		 AND binding.source_binding_id = g.source_grant_id
		 AND binding.kind = 'nextcloud_dav'
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id
		 AND policy.source_binding_id = binding.source_binding_id
		WHERE s.scan_id = $1::uuid AND s.source_grant_id = $2::uuid
		  AND s.lease_token = $3::uuid AND s.lease_expires_at > $9
		  AND s.connector_updated_at = $8 AND g.state IN ('active', 'inaccessible')
		  AND binding.state IN ('active', 'inaccessible')
		  AND c.state = 'active'
		  AND EXISTS (SELECT 1 FROM carlina.connector_credentials credential
		    WHERE credential.connector_account_id = c.connector_account_id
		      AND credential.secret_kind = 'app_password' AND credential.state = 'active')
		  AND s.source_binding_id = binding.source_binding_id
		  AND s.authority_revision = binding.authority_revision
		  AND g.grant_revision = s.grant_revision
		  AND binding.authority_revision = g.grant_revision
		  AND s.selection_policy_id = policy.policy_id
		  AND s.selection_generation = binding.selection_generation
		  AND s.selection_digest = policy.definition_digest
		  AND s.source_binding_id = $4::uuid
		  AND s.selection_policy_id = $5::uuid
		  AND s.selection_generation = $6
		  AND s.selection_digest = $7
		FOR UPDATE OF s, g, binding, policy
		FOR SHARE OF c`, step.ScanID, step.GrantID, step.LeaseToken,
		step.SourceBindingID, step.SelectionPolicyID, step.SelectionGeneration, step.SelectionDigest, step.ConnectorUpdatedAt, repository.now().UTC()).Scan(
		&state, &authorityRevision, &grantRevision, &pending, &processed, &directories, &objectsSeen, &ignoredSeen, &connectorUpdated); errors.Is(err, pgx.ErrNoRows) {
		return Scan{}, ErrConflict
	} else if err != nil {
		return Scan{}, fmt.Errorf("lock source scan reconciliation: %w", err)
	}
	if state != "running" || grantRevision != step.GrantRevision || len(pending) == 0 || pending[0] != step.Directory {
		return Scan{}, ErrConflict
	}
	if err := repository.lockCurrentScheduledDAVStep(ctx, transaction, step); err != nil {
		return Scan{}, err
	}

	if !connectorUpdated.Equal(step.ConnectorUpdatedAt) {
		if err := repository.retireDAVCredentialStep(ctx, transaction, step, repository.now().UTC()); err != nil {
			return Scan{}, err
		}
		if err := transaction.Commit(ctx); err != nil {
			return Scan{}, fmt.Errorf("commit changed DAV credential retirement: %w", err)
		}
		return Scan{}, ErrConflict
	}
	type selectedObject struct {
		discoveredObject
		decision SelectionDecision
	}
	selected := make([]selectedObject, 0, len(objects))
	paths := make([]string, 0, len(objects))
	externalIDs := make(map[string]struct{}, len(objects))
	directoryPresent := false
	for _, object := range objects {
		if err := validateDiscoveredObject(object, step); err != nil {
			return Scan{}, err
		}
		if _, duplicate := externalIDs[object.ExternalID]; duplicate {
			return Scan{}, fmt.Errorf("%w: duplicate external object identity", ErrInvalidInput)
		}
		externalIDs[object.ExternalID] = struct{}{}
		relativePath, err := RootRelativeSelectionPath(step.RootPath, object.Path)
		if err != nil {
			return Scan{}, err
		}
		decision, err := step.Selection.Decide(relativePath)
		if err != nil {
			return Scan{}, err
		}
		selected = append(selected, selectedObject{discoveredObject: object, decision: decision})
		paths = append(paths, object.Path)
		if object.Path == step.Directory && object.IsCollection {
			directoryPresent = true
		}
	}
	if !directoryPresent {
		return Scan{}, fmt.Errorf("%w: DAV listing omitted its requested collection", ErrInvalidInput)
	}
	if err := sourcemutation.ReturnFoundPhotos(ctx, transaction, step.GrantID, slices.Collect(maps.Keys(externalIDs))); err != nil {
		return Scan{}, err
	}
	now := repository.now().UTC()
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_objects
		SET state = 'missing', missing_at = $3, updated_at = $3
		WHERE source_grant_id = $1::uuid AND path = ANY($2::text[]) AND state = 'active' AND mutation_state = 'active'`,
		step.GrantID, paths, now); err != nil {
		return Scan{}, fmt.Errorf("prepare source path reconciliation: %w", err)
	}
	// Bound each statement while retaining the entire directory's transaction.
	// Statement-level invalidation callbacks then run once per page, rather than
	// once for every discovered object.
	const reconciliationPageSize = 512
	objectIDs := make([]string, len(selected))
	for start := 0; start < len(selected); start += reconciliationPageSize {
		end := min(start+reconciliationPageSize, len(selected))
		var statement strings.Builder
		statement.WriteString(`
			INSERT INTO carlina.source_objects (
				source_binding_id, source_grant_id, connector_account_id, library_id, external_id, identity_kind,
				path, name, is_collection, media_type, etag, content_length, modified_at,
				permissions, owner_id, mount_type, encrypted, state, seen_scan_id,
				first_seen_at, updated_at, missing_at
			) VALUES `)
		arguments := make([]any, 0, 6+13*(end-start))
		arguments = append(arguments, step.SourceBindingID, step.GrantID, step.ConnectorID,
			step.LibraryID, step.ScanID, now)
		pageIndexes := make(map[string]int, end-start)
		for index := start; index < end; index++ {
			object := selected[index]
			if index > start {
				statement.WriteByte(',')
			}
			parameter := len(arguments) + 1
			fmt.Fprintf(&statement, `($1::uuid, $2::uuid, $3::uuid, $4::uuid, $%d, $%d, $%d, $%d, $%d,
				NULLIF($%d, ''), NULLIF($%d, ''), $%d, $%d, NULLIF($%d, ''),
				NULLIF($%d, ''), NULLIF($%d, ''), $%d, 'active', $5::uuid, $6, $6, NULL)`,
				parameter, parameter+1, parameter+2, parameter+3, parameter+4,
				parameter+5, parameter+6, parameter+7, parameter+8, parameter+9,
				parameter+10, parameter+11, parameter+12)
			arguments = append(arguments, object.ExternalID, object.IdentityKind, object.Path, object.Name,
				object.IsCollection, object.MediaType, object.ETag, object.ContentLength, object.ModifiedAt,
				object.Permissions, object.OwnerID, object.MountType, object.Encrypted)
			pageIndexes[object.ExternalID] = index
		}
		statement.WriteString(`
			ON CONFLICT (source_grant_id, external_id) DO UPDATE SET
				source_binding_id = EXCLUDED.source_binding_id,
				connector_account_id = EXCLUDED.connector_account_id,
				library_id = EXCLUDED.library_id,
				identity_kind = EXCLUDED.identity_kind,
				path = EXCLUDED.path,
				name = EXCLUDED.name,
				is_collection = EXCLUDED.is_collection,
				media_type = EXCLUDED.media_type,
				etag = EXCLUDED.etag,
				content_length = EXCLUDED.content_length,
				modified_at = EXCLUDED.modified_at,
				permissions = EXCLUDED.permissions,
				owner_id = EXCLUDED.owner_id,
				mount_type = EXCLUDED.mount_type,
				encrypted = EXCLUDED.encrypted,
				state = 'active',
				seen_scan_id = EXCLUDED.seen_scan_id,
				updated_at = EXCLUDED.updated_at,
				missing_at = NULL
			RETURNING external_id, source_object_id::text`)
		rows, err := transaction.Query(ctx, statement.String(), arguments...)
		if err != nil {
			return Scan{}, fmt.Errorf("reconcile source object page: %w", err)
		}
		returned := 0
		for rows.Next() {
			var externalID, objectID string
			if err := rows.Scan(&externalID, &objectID); err != nil {
				rows.Close()
				return Scan{}, fmt.Errorf("read reconciled source object identity: %w", err)
			}
			index, expected := pageIndexes[externalID]
			if !expected || objectIDs[index] != "" || objectID == "" {
				rows.Close()
				return Scan{}, fmt.Errorf("%w: invalid reconciled source object identity", ErrConflict)
			}
			objectIDs[index] = objectID
			returned++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return Scan{}, fmt.Errorf("finish source object reconciliation page: %w", err)
		}
		if returned != end-start {
			return Scan{}, fmt.Errorf("%w: incomplete reconciled source object identities", ErrConflict)
		}
	}
	for start := 0; start < len(selected); start += reconciliationPageSize {
		end := min(start+reconciliationPageSize, len(selected))
		var statement strings.Builder
		statement.WriteString(`
			INSERT INTO carlina.source_selection_decisions (
				source_object_id, policy_id, source_binding_id, normalized_path,
				action, winning_rule_ordinal, evaluated_at
			) VALUES `)
		arguments := make([]any, 0, 3+4*(end-start))
		arguments = append(arguments, step.SelectionPolicyID, step.SourceBindingID, now)
		for index := start; index < end; index++ {
			object := selected[index]
			var winningOrdinal any
			if object.decision.WinningRule != nil {
				winningOrdinal = object.decision.WinningRule.Ordinal
			}
			if index > start {
				statement.WriteByte(',')
			}
			parameter := len(arguments) + 1
			fmt.Fprintf(&statement, "($%d::uuid, $1::uuid, $2::uuid, $%d, $%d, $%d, $3)",
				parameter, parameter+1, parameter+2, parameter+3)
			arguments = append(arguments, objectIDs[index], object.decision.Path,
				object.decision.Action, winningOrdinal)
		}
		statement.WriteString(`
			ON CONFLICT (source_object_id, policy_id) DO UPDATE
			SET source_binding_id = EXCLUDED.source_binding_id,
				normalized_path = EXCLUDED.normalized_path, action = EXCLUDED.action,
				winning_rule_ordinal = EXCLUDED.winning_rule_ordinal,
				evaluated_at = EXCLUDED.evaluated_at`)
		if _, err := transaction.Exec(ctx, statement.String(), arguments...); err != nil {
			return Scan{}, fmt.Errorf("persist source scan selection decision page: %w", err)
		}
	}
	pending = append([]string(nil), pending[1:]...)
	if pending == nil {
		pending = []string{}
	}
	processed = append(processed, step.Directory)
	known := make(map[string]struct{}, len(pending)+len(processed))
	for _, value := range pending {
		known[value] = struct{}{}
	}
	for _, value := range processed {
		known[value] = struct{}{}
	}
	children := make([]string, 0)
	for _, object := range objects {
		if !object.IsCollection || object.Path == step.Directory {
			continue
		}
		if _, exists := known[object.Path]; !exists {
			known[object.Path] = struct{}{}
			children = append(children, object.Path)
		}
	}
	sort.Strings(children)
	pending = append(pending, children...)
	if len(pending)+len(processed) > maximumScanPaths {
		return Scan{}, fmt.Errorf("%w: source scan exceeds %d directories", ErrConflict, maximumScanPaths)
	}
	directories++
	objectsSeen += len(objects)
	ignoredSeen += ignored
	completed := len(pending) == 0
	if completed {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_objects
			SET state = 'missing', missing_at = $3, updated_at = $3
			WHERE source_grant_id = $1::uuid AND seen_scan_id <> $2::uuid AND state = 'active'`,
			step.GrantID, step.ScanID, now); err != nil {
			return Scan{}, fmt.Errorf("reconcile missing source objects: %w", err)
		}
		// Only this complete, current scan may restore DAV authority. The
		// acquired revision remains unchanged so its completion snapshot stays exact.
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_grants SET state = 'active', updated_at = $3
			WHERE source_grant_id = $1::uuid AND grant_revision = $2 AND state = 'inaccessible'`,
			step.GrantID, step.GrantRevision, now); err != nil {
			return Scan{}, fmt.Errorf("restore completed DAV source authority: %w", err)
		}
		if step.Scheduled {
			command, err := transaction.Exec(ctx, `
				UPDATE carlina.source_grants
				SET next_reconcile_at = $5
				WHERE source_grant_id = $1::uuid AND grant_revision = $2
				  AND reconcile_generation = $3 AND reconcile_job_id = $4::uuid
				  AND state = 'active'`, step.GrantID, step.GrantRevision,
				step.Generation, step.ScheduledJobID, now.Add(step.Interval))
			if err != nil {
				return Scan{}, fmt.Errorf("advance completed source reconciliation schedule: %w", err)
			}
			if command.RowsAffected() != 1 {
				return Scan{}, ErrConflict
			}
		}
	}
	result := Scan{
		ID: step.ScanID, GrantID: step.GrantID, SourceBindingID: step.SourceBindingID,
		State: "running", PendingDirectories: len(pending),
		DirectoriesProcessed: directories, ObjectsSeen: objectsSeen, IgnoredSeen: ignoredSeen,
		CreatedAt: step.ScanCreatedAt, UpdatedAt: now,
	}
	if completed {
		result.State = "completed"
		result.CompletedAt = &now
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_scans
		SET state = $2::text, pending_paths = $3::text[], processed_paths = $4::text[],
			directories_processed = $5, objects_seen = $6, ignored_seen = $7,
			lease_token = NULL, lease_expires_at = NULL, updated_at = $8::timestamptz,
			completed_at = CASE WHEN $2::text = 'completed' THEN $8::timestamptz ELSE NULL END
		WHERE scan_id = $1::uuid`, step.ScanID, result.State, pending, processed,
		directories, objectsSeen, ignoredSeen, now); err != nil {
		return Scan{}, fmt.Errorf("advance source scan: %w", err)
	}
	if completed {
		if err := insertAudit(ctx, transaction, identity.Session{ID: step.ActorSessionID, User: identity.User{ID: step.ActorUserID}},
			step.LibraryID, "source.scan_completed", "source_scan", step.ScanID, step.RequestID,
			map[string]any{"directories": directories, "objects": objectsSeen, "ignored": ignoredSeen}); err != nil {
			return Scan{}, err
		}
		if _, err := repository.startPreparationTx(ctx, transaction, step.ScanID, preparationSnapshot{
			BindingID: step.SourceBindingID, LibraryID: step.LibraryID, Kind: "nextcloud_dav",
			PolicyID: step.SelectionPolicyID, SelectionGeneration: step.SelectionGeneration,
			SelectionDigest: step.SelectionDigest, AuthorityRevision: authorityRevision,
		}, identity.Session{ID: step.ActorSessionID, User: identity.User{ID: step.ActorUserID}}, step.RequestID); err != nil {
			return Scan{}, fmt.Errorf("start automatic DAV source preparation: %w", err)
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return Scan{}, fmt.Errorf("commit source scan reconciliation: %w", err)
	}
	return result, nil
}

type stepFailure struct {
	Code                 string
	Terminal             bool
	InvalidateGrant      bool
	ReauthorizeConnector bool
}

// lockDAVDenialScope follows the binding-before-authority order used by publication.
func lockDAVDenialScope(ctx context.Context, transaction pgx.Tx, grantID, connectorID string, connectorWide bool) error {
	if connectorWide {
		if err := identity.LockNextcloudConnectorMutation(ctx, transaction, connectorID); err != nil {
			return err
		}
		return lockNextcloudConnectorBindings(ctx, transaction, connectorID)
	}
	return lockDAVScanBinding(ctx, transaction, grantID)
}

// denyDAVAuthority changes only authority and aggregate work. Inventory and
// materializations remain intact; their readers require active authority.
// The caller holds every affected canonical binding before authority rows.
func (repository *Repository) denyDAVAuthority(ctx context.Context, transaction pgx.Tx,
	grantID, connectorID string, connectorWide bool, now time.Time,
) error {
	rows, err := transaction.Query(ctx, `
		SELECT source_grant_id::text, reconcile_job_id::text
		FROM carlina.source_grants
		WHERE connector_account_id = $1::uuid AND state = 'active'
		  AND ($2 OR source_grant_id = $3::uuid)
		ORDER BY source_grant_id FOR UPDATE`, connectorID, connectorWide, grantID)
	if err != nil {
		return fmt.Errorf("lock DAV source denial grants: %w", err)
	}
	type deniedGrant struct {
		id    string
		jobID *string
	}
	var grants []deniedGrant
	for rows.Next() {
		var grant deniedGrant
		if err := rows.Scan(&grant.id, &grant.jobID); err != nil {
			rows.Close()
			return err
		}
		grants = append(grants, grant)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, grant := range grants {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_grants
			SET state = 'inaccessible', grant_revision = grant_revision + 1,
			    reconcile_generation = reconcile_generation + 1,
			    reconcile_job_id = NULL, next_reconcile_at = $2, updated_at = $2
			WHERE source_grant_id = $1::uuid AND state = 'active'`, grant.id, now); err != nil {
			return fmt.Errorf("deny DAV source grant: %w", err)
		}
		command, err := transaction.Exec(ctx, `
			UPDATE carlina.source_bindings binding
			SET authority_revision = source_grant.grant_revision,
			    reconcile_generation = source_grant.reconcile_generation,
			    reconcile_job_id = NULL, next_reconcile_at = $2, updated_at = $2
			FROM carlina.source_grants source_grant
			WHERE source_grant.source_grant_id = $1::uuid
			  AND binding.source_binding_id = source_grant.source_grant_id
			  AND binding.nextcloud_source_grant_id = source_grant.source_grant_id
			  AND binding.kind = 'nextcloud_dav' AND binding.state = source_grant.state`, grant.id, now)
		if err != nil {
			return fmt.Errorf("fence denied DAV source binding: %w", err)
		}
		if command.RowsAffected() != 1 {
			return ErrConflict
		}
		if grant.jobID != nil {
			if err := cancelSourceJob(ctx, transaction, *grant.jobID, now); err != nil {
				return err
			}
		}
		if err := cancelSourcePreparationJobs(ctx, transaction, grant.id, now); err != nil {
			return err
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_scans SET state = 'failed', failure_code = 'source_inaccessible',
			    completed_at = $2, updated_at = $2, lease_token = NULL, lease_expires_at = NULL
			WHERE source_grant_id = $1::uuid AND state = 'running'`, grant.id, now); err != nil {
			return fmt.Errorf("fence denied DAV source scans: %w", err)
		}
	}
	if connectorWide {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.connector_accounts SET state = 'reauthorization_required', updated_at = $2
			WHERE connector_account_id = $1::uuid AND state = 'active'`, connectorID, now); err != nil {
			return fmt.Errorf("require DAV connector reauthorization: %w", err)
		}
	}
	return nil
}

func (repository *Repository) recordStepFailure(ctx context.Context, step scanStep, failure stepFailure, binding nextcloudBinding) error {
	if !validStep(step) || !failureCodePattern.MatchString(failure.Code) || step.ConnectorUpdatedAt.IsZero() {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin source scan failure: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	// Without a binding nothing has been read from Nextcloud.
	if binding != nil {
		if err := publish(ctx, transaction, binding); err != nil {
			return err
		}
	}
	if err := lockDAVDenialScope(ctx, transaction, step.GrantID, step.ConnectorID, failure.ReauthorizeConnector); err != nil {
		return err
	}
	var connectorState string
	var connectorUpdated time.Time
	connectorLock := " FOR SHARE OF c"
	if failure.ReauthorizeConnector {
		connectorLock = " FOR UPDATE OF c"
	}
	if err := transaction.QueryRow(ctx, `
		SELECT c.state, c.updated_at
		FROM carlina.source_scans scan
		JOIN carlina.source_grants g ON g.source_grant_id = scan.source_grant_id
		JOIN carlina.source_bindings b ON b.source_binding_id = g.source_grant_id
		 AND b.nextcloud_source_grant_id = g.source_grant_id AND b.kind = 'nextcloud_dav'
		JOIN carlina.source_selection_policies policy ON policy.policy_id = b.active_policy_id
		 AND policy.source_binding_id = b.source_binding_id
		JOIN carlina.connector_accounts c ON c.connector_account_id = g.connector_account_id
		WHERE scan.scan_id = $1::uuid AND g.source_grant_id = $2::uuid
		 AND scan.lease_token = $3::uuid AND scan.state = 'running'
		 AND scan.lease_expires_at > $11 AND scan.connector_updated_at = $10
		 AND g.connector_account_id = $4::uuid AND g.grant_revision = $5
		 AND scan.grant_revision = g.grant_revision AND scan.authority_revision = b.authority_revision
		 AND b.authority_revision = g.grant_revision AND scan.source_binding_id = $6::uuid
		 AND b.source_binding_id = $6::uuid AND g.state IN ('active','inaccessible') AND b.state = g.state
		 AND scan.selection_policy_id = policy.policy_id AND scan.selection_policy_id = $7::uuid
		 AND scan.selection_generation = b.selection_generation AND scan.selection_generation = $8
		 AND scan.selection_digest = policy.definition_digest AND scan.selection_digest = $9
		FOR UPDATE OF scan, g, policy`+connectorLock, step.ScanID, step.GrantID, step.LeaseToken,
		step.ConnectorID, step.GrantRevision, step.SourceBindingID, step.SelectionPolicyID,
		step.SelectionGeneration, step.SelectionDigest, step.ConnectorUpdatedAt, repository.now().UTC()).Scan(&connectorState, &connectorUpdated); errors.Is(err, pgx.ErrNoRows) {
		return ErrConflict
	} else if err != nil {
		return fmt.Errorf("lock current DAV failure witnesses: %w", err)
	}
	if err := repository.lockCurrentScheduledDAVStep(ctx, transaction, step); err != nil {
		return err
	}
	now := repository.now().UTC()
	if !connectorUpdated.Equal(step.ConnectorUpdatedAt) {
		if err := repository.retireDAVCredentialStep(ctx, transaction, step, now); err != nil {
			return err
		}
		if err := transaction.Commit(ctx); err != nil {
			return fmt.Errorf("commit changed DAV failure credential retirement: %w", err)
		}
		return nil
	}
	if failure.Terminal {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_scans SET state = 'failed', failure_code = $2,
			 completed_at = $3, updated_at = $3, lease_token = NULL, lease_expires_at = NULL
			WHERE scan_id = $1::uuid`, step.ScanID, failure.Code, now); err != nil {
			return err
		}
	} else {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_scans SET lease_token = NULL, lease_expires_at = NULL, updated_at = $2
			WHERE scan_id = $1::uuid`, step.ScanID, now); err != nil {
			return err
		}
	}
	// A replaced credential may close its exact old scan, but cannot deny
	// authority belonging to the newly verified connector.
	currentCredential := connectorState == "active" && connectorUpdated.Equal(step.ConnectorUpdatedAt)
	if currentCredential && (failure.InvalidateGrant || failure.ReauthorizeConnector) {
		if err := repository.denyDAVAuthority(ctx, transaction, step.GrantID, step.ConnectorID, failure.ReauthorizeConnector, now); err != nil {
			return err
		}
	}
	if failure.Terminal {
		if err := insertAudit(ctx, transaction, identity.Session{ID: step.ActorSessionID, User: identity.User{ID: step.ActorUserID}},
			step.LibraryID, "source.scan_failed", "source_scan", step.ScanID, step.RequestID,
			map[string]any{"failure_code": failure.Code}); err != nil {
			return err
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit source scan failure: %w", err)
	}
	return nil
}

func (repository *Repository) listObjects(ctx context.Context, session identity.Session, grantID string,
	limit int) ([]Object, error) {
	if !uuidPattern.MatchString(grantID) || limit < 1 || limit > 500 {
		return nil, ErrInvalidInput
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin source object listing: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return nil, err
	}
	rows, err := transaction.Query(ctx, `
		SELECT o.source_object_id::text, o.source_grant_id::text, binding.source_binding_id::text, o.library_id::text,
			o.external_id, o.identity_kind, o.path, o.name, o.is_collection,
			COALESCE(o.media_type, ''), COALESCE(o.etag, ''), o.content_length, o.modified_at,
			COALESCE(o.permissions, ''), COALESCE(o.owner_id, ''), COALESCE(o.mount_type, ''),
			o.encrypted, o.state, o.first_seen_at, o.updated_at,
			(
				SELECT jsonb_strip_nulls(jsonb_build_object(
					'id', sm.materialization_id::text,
					'source_object_id', sm.source_object_id::text,
					'asset_id', sm.asset_id::text,
					'library_id', sm.library_id::text,
					'job_id', sm.materialization_job_id::text,
					'request_revision', sm.request_revision,
					'bytes', sm.source_byte_length,
					'media_type', sm.source_media_type,
					'state', sm.state,
					'blob_id', sm.cache_blob_id::text,
					'revision_id', sm.revision_id::text,
					'inspection_job_id', sm.inspection_job_id::text,
					'inspection_state', (
						SELECT inspection.state FROM carlina.jobs AS inspection
						WHERE inspection.job_id = sm.inspection_job_id
					),
					'failure_code', sm.failure_code,
					'created_at', sm.created_at,
					'updated_at', sm.updated_at,
					'completed_at', sm.completed_at
				))
				FROM carlina.source_materializations AS sm
				WHERE sm.source_object_id = o.source_object_id
				  AND sm.source_binding_id = binding.source_binding_id
				  AND sm.selection_policy_id = policy.policy_id
				  AND sm.selection_generation = binding.selection_generation
				  AND sm.selection_digest = policy.definition_digest
				ORDER BY sm.created_at DESC, sm.materialization_id DESC
				LIMIT 1
			) AS materialization
		FROM carlina.source_objects AS o
		JOIN carlina.source_grants AS g ON g.source_grant_id = o.source_grant_id
		JOIN carlina.source_bindings AS binding
		  ON binding.nextcloud_source_grant_id = g.source_grant_id
		 AND binding.source_binding_id = g.source_grant_id
		 AND binding.kind = 'nextcloud_dav'
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id
		 AND policy.source_binding_id = binding.source_binding_id
		JOIN carlina.source_selection_decisions AS decision
		  ON decision.source_object_id = o.source_object_id
		 AND decision.policy_id = policy.policy_id
		 AND decision.source_binding_id = binding.source_binding_id
		JOIN carlina.connector_accounts AS c ON c.connector_account_id = g.connector_account_id
		JOIN carlina.library_memberships AS m ON m.library_id = g.library_id AND m.user_id = c.user_id
		WHERE o.source_grant_id = $1::uuid AND c.user_id = $2::uuid
		  AND g.state = 'active' AND binding.state = 'active' AND c.state = 'active' AND m.state = 'active'
		  AND decision.action = 'include'
		  AND o.state = 'active' AND o.mutation_state = 'active' AND o.is_collection = false
		  AND EXISTS (
			SELECT 1 FROM carlina.connector_credentials AS credential
			WHERE credential.connector_account_id = c.connector_account_id
			  AND credential.secret_kind = 'app_password' AND credential.state = 'active'
		  )
		ORDER BY o.path, o.source_object_id
		LIMIT $3`, grantID, session.User.ID, limit)
	if err != nil {
		return nil, fmt.Errorf("list source objects: %w", err)
	}
	defer rows.Close()
	objects := make([]Object, 0)
	for rows.Next() {
		var object Object
		var materializationDocument []byte
		if err := rows.Scan(&object.ID, &object.GrantID, &object.SourceBindingID, &object.LibraryID, &object.ExternalID,
			&object.IdentityKind, &object.Path, &object.Name, &object.IsCollection, &object.MediaType,
			&object.ETag, &object.ContentLength, &object.ModifiedAt, &object.Permissions, &object.OwnerID,
			&object.MountType, &object.Encrypted, &object.State, &object.FirstSeenAt, &object.UpdatedAt,
			&materializationDocument); err != nil {
			return nil, fmt.Errorf("scan source object: %w", err)
		}
		if len(materializationDocument) > 0 {
			var materialization Materialization
			if err := json.Unmarshal(materializationDocument, &materialization); err != nil {
				return nil, fmt.Errorf("decode source object materialization: %w", err)
			}
			object.Materialization = &materialization
		}
		objects = append(objects, object)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list source objects: %w", err)
	}
	rows.Close()
	if err := transaction.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit source object listing: %w", err)
	}
	return objects, nil
}

type originalTarget struct {
	ObjectID           string
	GrantID            string
	GrantRevision      int64
	ConnectorID        string
	ConnectorUpdatedAt time.Time
	CanonicalUserID    string
	Path               string
	Name               string
	MediaType          string
	ETag               string
	Bytes              int64
	ModifiedAt         *time.Time
}

func (repository *Repository) resolveOriginal(ctx context.Context, session identity.Session, grantID,
	objectID string) (originalTarget, error) {
	if !uuidPattern.MatchString(grantID) || !uuidPattern.MatchString(objectID) {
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
		SELECT o.source_object_id::text, o.source_grant_id::text, o.connector_account_id::text, g.grant_revision, c.external_subject,
			o.path, o.name, COALESCE(o.media_type, ''), COALESCE(o.etag, ''),
			COALESCE(o.content_length, -1), o.modified_at
		FROM carlina.source_objects AS o
		JOIN carlina.source_grants AS g ON g.source_grant_id = o.source_grant_id
		JOIN carlina.source_bindings AS binding
		  ON binding.nextcloud_source_grant_id = g.source_grant_id
		 AND binding.source_binding_id = g.source_grant_id
		 AND binding.kind = 'nextcloud_dav'
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id
		 AND policy.source_binding_id = binding.source_binding_id
		JOIN carlina.source_selection_decisions AS decision
		  ON decision.source_object_id = o.source_object_id
		 AND decision.policy_id = policy.policy_id
		 AND decision.source_binding_id = binding.source_binding_id
		JOIN carlina.connector_accounts AS c ON c.connector_account_id = g.connector_account_id
		JOIN carlina.library_memberships AS m
		  ON m.library_id = g.library_id AND m.user_id = c.user_id
		WHERE g.source_grant_id = $1::uuid AND o.source_object_id = $2::uuid
		  AND c.user_id = $3::uuid AND g.state = 'active' AND binding.state = 'active' AND c.state = 'active'
		  AND m.state = 'active' AND o.state = 'active' AND o.mutation_state = 'active' AND o.is_collection = false
		  AND decision.action = 'include'
		  AND EXISTS (
			SELECT 1 FROM carlina.connector_credentials AS credential
			WHERE credential.connector_account_id = c.connector_account_id
			  AND credential.secret_kind = 'app_password' AND credential.state = 'active'
		  )`, grantID, objectID, session.User.ID).Scan(
		&target.ObjectID, &target.GrantID, &target.ConnectorID, &target.GrantRevision, &target.CanonicalUserID, &target.Path, &target.Name,
		&target.MediaType, &target.ETag, &target.Bytes, &target.ModifiedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return originalTarget{}, ErrNotFound
	}
	if err != nil {
		return originalTarget{}, fmt.Errorf("resolve source original: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return originalTarget{}, fmt.Errorf("commit source original resolution: %w", err)
	}
	return target, nil
}

// invalidateOriginalGrant handles access loss; precondition/version failures
// continue to use invalidateOriginal's single-object CAS.
func (repository *Repository) invalidateOriginalGrant(ctx context.Context, target originalTarget, binding nextcloudBinding) error {
	return repository.denyOriginalAuthority(ctx, target, false, binding)
}

func (repository *Repository) denyOriginalAuthority(ctx context.Context, target originalTarget, connectorWide bool, binding nextcloudBinding) error {
	if !uuidPattern.MatchString(target.GrantID) || !uuidPattern.MatchString(target.ConnectorID) ||
		!uuidPattern.MatchString(target.ObjectID) || target.GrantRevision < 1 || target.ConnectorUpdatedAt.IsZero() {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin original access denial: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := publish(ctx, transaction, binding); err != nil {
		return err
	}
	if err := lockDAVDenialScope(ctx, transaction, target.GrantID, target.ConnectorID, connectorWide); err != nil {
		return err
	}
	var current bool
	err = transaction.QueryRow(ctx, `
		SELECT TRUE FROM carlina.source_grants g
		JOIN carlina.source_bindings b ON b.source_binding_id = g.source_grant_id
		 AND b.nextcloud_source_grant_id = g.source_grant_id AND b.kind = 'nextcloud_dav'
		JOIN carlina.connector_accounts c ON c.connector_account_id = g.connector_account_id
		WHERE g.source_grant_id = $1::uuid AND g.connector_account_id = $2::uuid
		 AND g.grant_revision = $3 AND b.authority_revision = g.grant_revision
		 AND g.state IN ('active','inaccessible') AND b.state = g.state
		 AND c.state = 'active' AND c.updated_at = $4
		 AND EXISTS (SELECT 1 FROM carlina.connector_credentials credential
		  WHERE credential.connector_account_id = c.connector_account_id
		   AND credential.secret_kind = 'app_password' AND credential.state = 'active')
		 AND EXISTS (SELECT 1 FROM carlina.source_objects o WHERE o.source_object_id = $5::uuid
		  AND o.source_grant_id = g.source_grant_id AND o.state = 'active'
		  AND o.path = $6 AND COALESCE(o.etag,'') = $7 AND COALESCE(o.content_length,-1) = $8)
		FOR UPDATE OF g, c`, target.GrantID, target.ConnectorID, target.GrantRevision, target.ConnectorUpdatedAt,
		target.ObjectID, target.Path, target.ETag, target.Bytes).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return transaction.Commit(ctx)
	}
	if err != nil {
		return fmt.Errorf("check current original access-denial witnesses: %w", err)
	}
	if !current {
		return ErrConflict
	}
	if err := repository.denyDAVAuthority(ctx, transaction, target.GrantID, target.ConnectorID, connectorWide, repository.now().UTC()); err != nil {
		return err
	}
	return transaction.Commit(ctx)
}

func (repository *Repository) invalidateOriginal(ctx context.Context, target originalTarget,
	connectorUnauthorized bool, binding nextcloudBinding) error {
	if connectorUnauthorized {
		return repository.denyOriginalAuthority(ctx, target, true, binding)
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin source original invalidation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := publish(ctx, transaction, binding); err != nil {
		return err
	}
	if err := lockDAVScanBinding(ctx, transaction, target.GrantID); err != nil {
		return err
	}
	now := repository.now().UTC()
	if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_objects
			SET state = 'missing', missing_at = $2, updated_at = $2
			WHERE source_object_id = $1::uuid AND source_grant_id = $3::uuid AND state = 'active'
			  AND path = $4 AND COALESCE(etag, '') = $5 AND COALESCE(content_length, -1) = $6`,
		target.ObjectID, now, target.GrantID, target.Path, target.ETag, target.Bytes); err != nil {
		return fmt.Errorf("hide stale source original: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit source original invalidation: %w", err)
	}
	return nil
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

const grantSelect = `
	SELECT g.source_grant_id::text, g.connector_account_id::text,
		COALESCE(NULLIF(c.display_name, ''), c.login_name), c.login_name,
		g.library_id::text, l.library_key, l.name, g.root_path, g.state,
		g.grant_revision, g.created_at, g.updated_at,
		g.next_reconcile_at, g.reconcile_generation, current_job.state,
		s.scan_id::text, s.state, cardinality(s.pending_paths), s.directories_processed,
		s.objects_seen, s.ignored_seen, s.created_at, s.updated_at, s.completed_at,
		s.failure_code
	FROM carlina.source_grants AS g
	JOIN carlina.connector_accounts AS c ON c.connector_account_id = g.connector_account_id
	JOIN carlina.libraries AS l ON l.library_id = g.library_id
	LEFT JOIN carlina.jobs AS current_job ON current_job.job_id = g.reconcile_job_id
	LEFT JOIN LATERAL (
		SELECT scan_id, state, pending_paths, directories_processed, objects_seen,
			ignored_seen, created_at, updated_at, completed_at, failure_code
		FROM carlina.source_scans
		WHERE source_grant_id = g.source_grant_id
		ORDER BY created_at DESC, scan_id DESC
		LIMIT 1
	) AS s ON true
`

func queryGrant(ctx context.Context, querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, grantID string) (Grant, error) {
	grant, err := scanGrant(querier.QueryRow(ctx, grantSelect+` WHERE g.source_grant_id = $1::uuid`, grantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Grant{}, ErrNotFound
	}
	if err != nil {
		return Grant{}, fmt.Errorf("load source grant: %w", err)
	}
	return grant, nil
}

type rowScanner interface {
	Scan(...any) error
}

func scanGrant(row rowScanner) (Grant, error) {
	var grant Grant
	var reconcileJobState, scanID, scanState, failureCode sql.NullString
	var pending, directories, objects, ignored sql.NullInt64
	var scanCreated, scanUpdated, scanCompleted sql.NullTime
	if err := row.Scan(&grant.ID, &grant.ConnectorAccountID, &grant.ConnectorDisplayName,
		&grant.ConnectorLoginName, &grant.LibraryID, &grant.LibraryKey, &grant.LibraryName,
		&grant.RootPath, &grant.State, &grant.Revision, &grant.CreatedAt, &grant.UpdatedAt,
		&grant.NextReconcileAt, &grant.ReconcileGeneration, &reconcileJobState,
		&scanID, &scanState, &pending, &directories, &objects, &ignored,
		&scanCreated, &scanUpdated, &scanCompleted, &failureCode); err != nil {
		return Grant{}, err
	}
	grant.SourceBindingID = grant.ID
	grant.Kind = "nextcloud_dav"
	grant.RootReference = grant.RootPath
	grant.AuthorityRevision = grant.Revision
	grant.ReconcileJobState = reconcileJobState.String
	if scanID.Valid {
		grant.LatestScan = &Scan{
			ID: scanID.String, GrantID: grant.ID, SourceBindingID: grant.ID, State: scanState.String,
			PendingDirectories: int(pending.Int64), DirectoriesProcessed: int(directories.Int64),
			ObjectsSeen: int(objects.Int64), IgnoredSeen: int(ignored.Int64),
			CreatedAt: scanCreated.Time, UpdatedAt: scanUpdated.Time, FailureCode: failureCode.String,
		}
		if scanCompleted.Valid {
			grant.LatestScan.CompletedAt = &scanCompleted.Time
		}
	}
	return grant, nil
}

func queryBinding(ctx context.Context, querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, bindingID string) (Binding, error) {
	binding, err := scanBinding(querier.QueryRow(ctx, `
		SELECT binding.source_binding_id::text, binding.kind,
			COALESCE(source_grant.connector_account_id::text, ''),
			COALESCE(connector.display_name, ''), COALESCE(connector.login_name, ''),
			binding.library_id::text, library.library_key, library.name,
			binding.root_reference, binding.state, binding.runtime_available, binding.authority_revision,
			binding.created_at, binding.updated_at, binding.next_reconcile_at,
			binding.reconcile_generation, COALESCE(job.state, ''),
			scan.scan_id::text, scan.source_grant_id::text, scan.state, cardinality(scan.pending_paths),
			scan.directories_processed, scan.objects_seen, scan.ignored_seen, scan.created_at,
			scan.updated_at, scan.completed_at, scan.failure_code
		FROM carlina.source_bindings AS binding
		JOIN carlina.libraries AS library ON library.library_id = binding.library_id
		LEFT JOIN carlina.source_grants AS source_grant
		  ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
		LEFT JOIN carlina.connector_accounts AS connector
		  ON connector.connector_account_id = source_grant.connector_account_id
		LEFT JOIN carlina.jobs AS job ON job.job_id = binding.reconcile_job_id
		LEFT JOIN LATERAL (
			SELECT scan_id, source_grant_id, state, pending_paths, directories_processed,
				objects_seen, ignored_seen, created_at, updated_at, completed_at, failure_code
			FROM carlina.source_scans
			WHERE source_binding_id = binding.source_binding_id
			ORDER BY created_at DESC, scan_id DESC
			LIMIT 1
		) AS scan ON true
		WHERE binding.source_binding_id = $1::uuid
	`, bindingID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Binding{}, ErrNotFound
	}
	if err != nil {
		return Binding{}, fmt.Errorf("load source binding: %w", err)
	}
	return binding, nil
}

func scanBinding(row rowScanner) (Binding, error) {
	var binding Binding
	var reconcileJobState, scanID, scanGrantID, scanState, failureCode sql.NullString
	var pending, directories, objects, ignored sql.NullInt64
	var scanCreated, scanUpdated, scanCompleted sql.NullTime
	if err := row.Scan(&binding.ID, &binding.Kind, &binding.ConnectorAccountID,
		&binding.ConnectorDisplayName, &binding.ConnectorLoginName,
		&binding.LibraryID, &binding.LibraryKey, &binding.LibraryName,
		&binding.RootReference, &binding.State, &binding.RuntimeAvailable, &binding.AuthorityRevision,
		&binding.CreatedAt, &binding.UpdatedAt, &binding.NextReconcileAt,
		&binding.ReconcileGeneration, &reconcileJobState,
		&scanID, &scanGrantID, &scanState, &pending, &directories, &objects, &ignored,
		&scanCreated, &scanUpdated, &scanCompleted, &failureCode); err != nil {
		return Binding{}, err
	}
	binding.SourceBindingID = binding.ID
	binding.Revision = binding.AuthorityRevision
	binding.ReconcileJobState = reconcileJobState.String
	if binding.Kind == "nextcloud_dav" {
		binding.RootPath = binding.RootReference
	}
	if scanID.Valid {
		binding.LatestScan = &Scan{
			ID: scanID.String, GrantID: scanGrantID.String, SourceBindingID: binding.ID, State: scanState.String,
			PendingDirectories: int(pending.Int64), DirectoriesProcessed: int(directories.Int64),
			ObjectsSeen: int(objects.Int64), IgnoredSeen: int(ignored.Int64),
			CreatedAt: scanCreated.Time, UpdatedAt: scanUpdated.Time, FailureCode: failureCode.String,
		}
		if scanCompleted.Valid {
			binding.LatestScan.CompletedAt = &scanCompleted.Time
		}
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

func validStep(step scanStep) bool {
	validActor := uuidPattern.MatchString(step.ActorSessionID)
	if step.Scheduled {
		validActor = step.ActorSessionID == "" && uuidPattern.MatchString(step.ScheduledJobID) &&
			strings.TrimSpace(step.ScheduledWorker) != "" && len(strings.TrimSpace(step.ScheduledWorker)) <= 200 &&
			uuidPattern.MatchString(step.ScheduledLease) &&
			step.Generation > 0 && step.Interval >= minimumReconcileInterval &&
			step.Interval <= maximumReconcileInterval
	}
	return uuidPattern.MatchString(step.ScanID) && uuidPattern.MatchString(step.GrantID) &&
		uuidPattern.MatchString(step.SourceBindingID) && uuidPattern.MatchString(step.SelectionPolicyID) &&
		step.SelectionGeneration > 0 && len(step.SelectionDigest) == 64 && step.Selection != nil &&
		step.Selection.Digest() == step.SelectionDigest &&
		uuidPattern.MatchString(step.ConnectorID) && uuidPattern.MatchString(step.LibraryID) &&
		uuidPattern.MatchString(step.LeaseToken) && uuidPattern.MatchString(step.ActorUserID) &&
		validActor && step.Directory != "" && step.RootPath != ""
}

func validScheduledReconcile(lease jobs.Lease, target ScheduledReconcile) bool {
	common := uuidPattern.MatchString(lease.JobID) && uuidPattern.MatchString(lease.Token) &&
		strings.TrimSpace(lease.WorkerID) != "" && len(strings.TrimSpace(lease.WorkerID)) <= 200 &&
		target.Generation > 0 &&
		target.IntervalSeconds >= int64(minimumReconcileInterval/time.Second) &&
		target.IntervalSeconds <= int64(maximumReconcileInterval/time.Second)
	if !common {
		return false
	}
	newTarget := strings.TrimSpace(target.SourceBindingID) != "" || target.AuthorityRevision != 0
	legacyTarget := strings.TrimSpace(target.GrantID) != "" || target.GrantRevision != 0
	if newTarget == legacyTarget {
		return false
	}
	if newTarget {
		return uuidPattern.MatchString(target.SourceBindingID) && target.AuthorityRevision > 0 &&
			strings.TrimSpace(target.GrantID) == "" && target.GrantRevision == 0
	}
	return uuidPattern.MatchString(target.GrantID) && target.GrantRevision > 0 &&
		strings.TrimSpace(target.SourceBindingID) == "" && target.AuthorityRevision == 0
}

func validateDiscoveredObject(object discoveredObject, step scanStep) error {
	if object.ExternalID == "" || len(object.ExternalID) > 1024 ||
		(object.IdentityKind != "fileid" && object.IdentityKind != "path") ||
		object.Name == "" || len(object.Name) > 1024 {
		return ErrInvalidInput
	}
	canonical, err := nextcloud.NormalizeDAVPath(object.Path)
	if err != nil || canonical != object.Path || !pathWithin(step.RootPath, object.Path) {
		return ErrInvalidInput
	}
	if object.Path != step.Directory {
		prefix := step.Directory
		if prefix != "/" {
			prefix += "/"
		}
		child := strings.TrimPrefix(object.Path, prefix)
		if child == object.Path || child == "" || strings.Contains(child, "/") {
			return ErrInvalidInput
		}
	}
	if object.ContentLength != nil && *object.ContentLength < 0 {
		return ErrInvalidInput
	}
	return nil
}

func pathWithin(root, candidate string) bool {
	return root == "/" || candidate == root || strings.HasPrefix(candidate, root+"/")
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
