package source

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"golang.org/x/text/unicode/norm"
)

const (
	nextcloudUploadDestinationPrefix = "nextcloud_dav:"
	nextcloudUploadAdvisorySeed      = int64(0x4361726c55706c)
)

var errNextcloudUploadPolicyExcluded = fmt.Errorf("%w: upload target excluded by selection policy", ErrForbidden)

type nextcloudUploadAuthority struct {
	destinationID       string
	sourceBindingID     string
	grantID             string
	connectorID         string
	canonicalUserID     string
	loginName           string
	libraryID           string
	libraryName         string
	rootPath            string
	authorityRevision   int64
	selectionPolicyID   string
	selectionGeneration int64
	selectionDigest     string
	selection           *CompiledSelection
}

type storedNextcloudUploadObject struct {
	id            string
	externalID    string
	identityKind  string
	path          string
	name          string
	mediaType     string
	etag          string
	bytes         int64
	modifiedAt    *time.Time
	permissions   string
	state         string
	sourceBinding string
}

func (repository *Repository) listNextcloudUploadDestinations(ctx context.Context,
	session identity.Session,
) ([]NextcloudUploadDestination, error) {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin Nextcloud upload destination listing: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return nil, err
	}
	rows, err := transaction.Query(ctx, `
		SELECT binding.source_binding_id::text, binding.library_id::text, library.name
		FROM carlina.source_bindings AS binding
		JOIN carlina.source_grants AS source_grant
		  ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
		JOIN carlina.connector_accounts AS connector
		  ON connector.connector_account_id = source_grant.connector_account_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = binding.library_id AND membership.user_id = $1::uuid
		JOIN carlina.libraries AS library ON library.library_id = binding.library_id
		WHERE binding.kind = 'nextcloud_dav' AND binding.state = 'active' AND binding.runtime_available
		  AND source_grant.state = 'active' AND source_grant.grant_revision = binding.authority_revision
		  AND connector.provider = 'nextcloud' AND connector.state = 'active'
		  AND connector.server_url = `+nextcloudsettings.SavedAddressSQL+`
		  AND connector.user_id = $1::uuid
		  AND membership.state = 'active' AND membership.role IN ('owner', 'manager', 'contributor')
		  AND EXISTS (
			SELECT 1 FROM carlina.connector_credentials AS credential
			WHERE credential.connector_account_id = connector.connector_account_id
			  AND credential.secret_kind = 'app_password' AND credential.state = 'active'
		  )
		ORDER BY library.name, binding.source_binding_id
	`, session.User.ID)
	if err != nil {
		return nil, fmt.Errorf("list Nextcloud upload destinations: %w", err)
	}
	defer rows.Close()
	destinations := make([]NextcloudUploadDestination, 0)
	for rows.Next() {
		var bindingID, libraryID, libraryName string
		if err := rows.Scan(&bindingID, &libraryID, &libraryName); err != nil {
			return nil, fmt.Errorf("scan Nextcloud upload destination: %w", err)
		}
		destinations = append(destinations, NextcloudUploadDestination{
			ID: nextcloudUploadDestinationPrefix + bindingID, Kind: "nextcloud_dav",
			LibraryID: libraryID, LibraryName: libraryName,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate Nextcloud upload destinations: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit Nextcloud upload destination listing: %w", err)
	}
	return destinations, nil
}

func (repository *Repository) resolveNextcloudUploadTarget(ctx context.Context, session identity.Session,
	input NextcloudUploadTargetInput,
) (NextcloudUploadTarget, error) {
	target, _, err := repository.resolveNextcloudUploadPublication(ctx, session, input)
	return target, err
}

func (repository *Repository) resolveNextcloudUploadPublication(ctx context.Context, session identity.Session,
	input NextcloudUploadTargetInput,
) (NextcloudUploadTarget, nextcloudUploadAuthority, error) {
	bindingID, err := parseNextcloudUploadDestination(input.DestinationID)
	if err != nil {
		return NextcloudUploadTarget{}, nextcloudUploadAuthority{}, err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return NextcloudUploadTarget{}, nextcloudUploadAuthority{}, fmt.Errorf("begin Nextcloud upload target resolution: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	authority, err := repository.lockNextcloudUploadAuthority(ctx, transaction, session, bindingID)
	if err != nil {
		return NextcloudUploadTarget{}, nextcloudUploadAuthority{}, err
	}
	target, err := buildNextcloudUploadTarget(authority, input)
	if err != nil {
		return NextcloudUploadTarget{}, nextcloudUploadAuthority{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return NextcloudUploadTarget{}, nextcloudUploadAuthority{}, fmt.Errorf("commit Nextcloud upload target resolution: %w", err)
	}
	return target, authority, nil
}

func (repository *Repository) reconcileUploadedNextcloudObject(ctx context.Context, session identity.Session,
	target NextcloudUploadTarget, object VerifiedNextcloudUploadObject, requestID string, publication NextcloudPublication,
) (NextcloudUploadReconcileResult, error) {
	bindingID, err := validateNextcloudUploadTarget(target)
	if err != nil {
		return NextcloudUploadReconcileResult{}, err
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return NextcloudUploadReconcileResult{}, fmt.Errorf("begin Nextcloud upload reconciliation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := publication.Publish(ctx, transaction); err != nil {
		return NextcloudUploadReconcileResult{}, fmt.Errorf("%w: %w", ErrConflict, err)
	}
	if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, $2))`,
		target.SourceBindingID+":"+target.FinalPath, nextcloudUploadAdvisorySeed); err != nil {
		return NextcloudUploadReconcileResult{}, fmt.Errorf("lock Nextcloud upload target: %w", err)
	}
	authority, err := repository.lockNextcloudUploadAuthority(ctx, transaction, session, bindingID)
	if err != nil {
		return NextcloudUploadReconcileResult{}, err
	}
	currentTarget, err := buildNextcloudUploadTarget(authority, NextcloudUploadTargetInput{
		DestinationID: target.DestinationID, RelativeChild: target.RelativeChild, Filename: target.Filename,
	})
	if err != nil {
		return NextcloudUploadReconcileResult{}, classifyNextcloudUploadReconcileTargetError(err)
	}
	if !sameNextcloudUploadTarget(target, currentTarget) {
		return NextcloudUploadReconcileResult{}, ErrConflict
	}
	verified, err := normalizeVerifiedNextcloudUploadObject(currentTarget, object)
	if err != nil {
		return NextcloudUploadReconcileResult{}, err
	}

	existing, found, err := repository.lockNextcloudUploadObject(ctx, transaction, authority.sourceBindingID,
		verified.externalID)
	if err != nil {
		return NextcloudUploadReconcileResult{}, err
	}
	if found && !sameStoredNextcloudUploadObject(existing, verified) {
		return NextcloudUploadReconcileResult{}, ErrConflict
	}
	if conflicting, err := repository.activeNextcloudUploadPathConflict(ctx, transaction,
		authority.sourceBindingID, verified.path, verified.externalID); err != nil {
		return NextcloudUploadReconcileResult{}, err
	} else if conflicting {
		return NextcloudUploadReconcileResult{}, ErrConflict
	}

	objectID := ""
	if found && existing.state == "active" {
		objectID = existing.id
	} else {
		scanID, scanErr := repository.recordTargetedNextcloudUploadObservation(ctx, transaction, authority, session)
		if scanErr != nil {
			return NextcloudUploadReconcileResult{}, scanErr
		}
		objectID, err = repository.upsertTargetedNextcloudUploadObject(ctx, transaction, authority, verified, scanID)
		if err != nil {
			return NextcloudUploadReconcileResult{}, err
		}
	}
	if err := repository.upsertTargetedNextcloudUploadSelectionDecision(ctx, transaction, authority, objectID,
		currentTarget.FinalPath); err != nil {
		return NextcloudUploadReconcileResult{}, err
	}
	materialization, created, requeued, err := repository.requestTargetedMaterialization(ctx, transaction,
		authority, session, objectID, verified)
	if err != nil {
		return NextcloudUploadReconcileResult{}, err
	}
	if !found || existing.state != "active" {
		if err := insertAudit(ctx, transaction, session, authority.libraryID, "source.upload_reconciled",
			"source_object", objectID, requestID, map[string]any{
				"destination_id": authority.destinationID, "byte_length": verified.bytes, "media_type": verified.mediaType,
			}); err != nil {
			return NextcloudUploadReconcileResult{}, err
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return NextcloudUploadReconcileResult{}, fmt.Errorf("commit Nextcloud upload reconciliation: %w", err)
	}
	return NextcloudUploadReconcileResult{
		SourceObjectID: objectID, Materialization: materialization, Created: created, Requeued: requeued,
	}, nil
}

// classifyNextcloudUploadReconcileTargetError distinguishes a fresh target
// request from a previously pinned one. Once authority was locked, a policy
// exclusion means that the target drifted and must not be retried as though
// the caller lacked permission to select it in the first place.
func classifyNextcloudUploadReconcileTargetError(err error) error {
	if errors.Is(err, errNextcloudUploadPolicyExcluded) {
		return ErrConflict
	}
	return err
}

func (repository *Repository) lockNextcloudUploadAuthority(ctx context.Context, transaction pgx.Tx,
	session identity.Session, bindingID string,
) (nextcloudUploadAuthority, error) {
	if !uuidPattern.MatchString(bindingID) {
		return nextcloudUploadAuthority{}, ErrInvalidInput
	}
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return nextcloudUploadAuthority{}, err
	}
	var authority nextcloudUploadAuthority
	var connectorState, grantState, role string
	err := transaction.QueryRow(ctx, `
		SELECT binding.source_binding_id::text, source_grant.source_grant_id::text,
			connector.connector_account_id::text, connector.external_subject, connector.login_name,
			binding.library_id::text, library.name,
			binding.root_reference, binding.authority_revision,
			policy.policy_id::text, binding.selection_generation, policy.definition_digest,
			connector.state, source_grant.state, membership.role
		FROM carlina.source_bindings AS binding
		JOIN carlina.source_grants AS source_grant
		  ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
		JOIN carlina.connector_accounts AS connector
		  ON connector.connector_account_id = source_grant.connector_account_id
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id
		 AND policy.source_binding_id = binding.source_binding_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = binding.library_id AND membership.user_id = $2::uuid
		JOIN carlina.libraries AS library ON library.library_id = binding.library_id
		JOIN carlina.users AS user_record ON user_record.user_id = connector.user_id
		WHERE binding.source_binding_id = $1::uuid AND binding.kind = 'nextcloud_dav'
		  AND binding.state = 'active' AND binding.runtime_available
		  AND source_grant.state = 'active' AND source_grant.grant_revision = binding.authority_revision
		  AND connector.provider = 'nextcloud' AND connector.user_id = $2::uuid
		  AND connector.state = 'active' AND user_record.state = 'active'
		  AND connector.server_url = `+nextcloudsettings.SavedAddressSQL+`
		  AND membership.state = 'active' AND membership.role IN ('owner', 'manager', 'contributor')
		  AND EXISTS (
			SELECT 1 FROM carlina.connector_credentials AS credential
			WHERE credential.connector_account_id = connector.connector_account_id
			  AND credential.secret_kind = 'app_password' AND credential.state = 'active'
		  )
		FOR UPDATE OF binding, source_grant, connector, policy, membership
		FOR SHARE OF user_record
	`, bindingID, session.User.ID).Scan(
		&authority.sourceBindingID, &authority.grantID, &authority.connectorID, &authority.canonicalUserID,
		&authority.loginName, &authority.libraryID, &authority.libraryName, &authority.rootPath, &authority.authorityRevision, &authority.selectionPolicyID,
		&authority.selectionGeneration, &authority.selectionDigest, &connectorState, &grantState, &role,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nextcloudUploadAuthority{}, ErrNotFound
	}
	if err != nil {
		return nextcloudUploadAuthority{}, fmt.Errorf("lock Nextcloud upload authority: %w", err)
	}
	if connectorState != "active" || grantState != "active" || !roleMayContribute(role) ||
		authority.authorityRevision < 1 || authority.selectionGeneration < 1 ||
		!uuidPattern.MatchString(authority.selectionPolicyID) || len(authority.selectionDigest) != 64 {
		return nextcloudUploadAuthority{}, ErrConflict
	}
	canonicalRoot, err := nextcloud.NormalizeDAVPath(authority.rootPath)
	if err != nil || canonicalRoot != authority.rootPath {
		return nextcloudUploadAuthority{}, ErrConflict
	}
	policy, err := loadSelectionPolicy(ctx, transaction, authority.sourceBindingID, authority.selectionPolicyID)
	if err != nil {
		return nextcloudUploadAuthority{}, err
	}
	compiled, err := compileStoredSelection(policy)
	if err != nil || compiled.Digest() != authority.selectionDigest {
		return nextcloudUploadAuthority{}, ErrConflict
	}
	authority.destinationID = nextcloudUploadDestinationPrefix + authority.sourceBindingID
	authority.selection = compiled
	return authority, nil
}

func buildNextcloudUploadTarget(authority nextcloudUploadAuthority,
	input NextcloudUploadTargetInput,
) (NextcloudUploadTarget, error) {
	bindingID, err := parseNextcloudUploadDestination(input.DestinationID)
	if err != nil || bindingID != authority.sourceBindingID || authority.selection == nil {
		return NextcloudUploadTarget{}, ErrInvalidInput
	}
	child, err := normalizeNextcloudUploadChild(input.RelativeChild)
	if err != nil {
		return NextcloudUploadTarget{}, err
	}
	filename, err := normalizeNextcloudUploadFilename(input.Filename)
	if err != nil {
		return NextcloudUploadTarget{}, err
	}
	parent := joinNextcloudUploadPath(authority.rootPath, child)
	finalPath := joinNextcloudUploadPath(parent, "/"+filename)
	canonicalFinal, err := nextcloud.NormalizeDAVPath(finalPath)
	if err != nil || canonicalFinal != finalPath || !pathWithin(authority.rootPath, canonicalFinal) {
		return NextcloudUploadTarget{}, ErrInvalidInput
	}
	relativeFinal, err := RootRelativeSelectionPath(authority.rootPath, canonicalFinal)
	if err != nil || relativeFinal != joinNextcloudUploadPath(child, "/"+filename) {
		return NextcloudUploadTarget{}, ErrInvalidInput
	}
	decision, err := authority.selection.Decide(relativeFinal)
	if err != nil {
		return NextcloudUploadTarget{}, err
	}
	if !decision.Included {
		return NextcloudUploadTarget{}, errNextcloudUploadPolicyExcluded
	}
	return NextcloudUploadTarget{
		DestinationID: authority.destinationID, SourceBindingID: authority.sourceBindingID, LibraryID: authority.libraryID,
		RelativeChild: child, Filename: filename, ParentPath: parent, FinalPath: canonicalFinal,
		AuthorityRevision: authority.authorityRevision, SelectionPolicyID: authority.selectionPolicyID,
		SelectionGeneration: authority.selectionGeneration, SelectionDigest: authority.selectionDigest,
	}, nil
}

func parseNextcloudUploadDestination(value string) (string, error) {
	if value != strings.TrimSpace(value) || !strings.HasPrefix(value, nextcloudUploadDestinationPrefix) {
		return "", ErrInvalidInput
	}
	bindingID := strings.TrimPrefix(value, nextcloudUploadDestinationPrefix)
	if !uuidPattern.MatchString(bindingID) {
		return "", ErrInvalidInput
	}
	return bindingID, nil
}

func normalizeNextcloudUploadChild(value string) (string, error) {
	value = norm.NFC.String(value)
	canonical, err := NormalizeSelectionPath(value)
	if err != nil || canonical != value || strings.ContainsAny(canonical, `%\`) || containsSelectionControl(canonical) {
		return "", ErrInvalidInput
	}
	for _, segment := range strings.Split(strings.TrimPrefix(canonical, "/"), "/") {
		if segment != "" && reservedNextcloudUploadSegment(segment) {
			return "", ErrInvalidInput
		}
	}
	return canonical, nil
}

func normalizeNextcloudUploadFilename(value string) (string, error) {
	if value == "" || value != strings.TrimSpace(value) || !utf8.ValidString(value) || len(value) > 1024 ||
		strings.ContainsAny(value, "/\\%") || value == "." || value == ".." {
		return "", ErrInvalidInput
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return "", ErrInvalidInput
		}
	}
	canonical := norm.NFC.String(value)
	if canonical != value || reservedNextcloudUploadSegment(canonical) {
		return "", ErrInvalidInput
	}
	return canonical, nil
}

func reservedNextcloudUploadSegment(value string) bool {
	return strings.HasPrefix(strings.ToLower(value), ".carlina-upload-")
}

func joinNextcloudUploadPath(parent, child string) string {
	if parent == "/" {
		return child
	}
	if child == "/" {
		return parent
	}
	return parent + child
}

func validateNextcloudUploadTarget(target NextcloudUploadTarget) (string, error) {
	bindingID, err := parseNextcloudUploadDestination(target.DestinationID)
	if err != nil || target.SourceBindingID != bindingID || !uuidPattern.MatchString(target.LibraryID) ||
		target.AuthorityRevision < 1 || !uuidPattern.MatchString(target.SelectionPolicyID) ||
		target.SelectionGeneration < 1 || len(target.SelectionDigest) != 64 {
		return "", ErrInvalidInput
	}
	if _, err := normalizeNextcloudUploadChild(target.RelativeChild); err != nil {
		return "", err
	}
	if _, err := normalizeNextcloudUploadFilename(target.Filename); err != nil {
		return "", err
	}
	if canonicalParent, err := nextcloud.NormalizeDAVPath(target.ParentPath); err != nil || canonicalParent != target.ParentPath {
		return "", ErrInvalidInput
	}
	if canonicalFinal, err := nextcloud.NormalizeDAVPath(target.FinalPath); err != nil || canonicalFinal != target.FinalPath ||
		!isNextcloudUploadImmediateChild(target.ParentPath, target.Filename, target.FinalPath) {
		return "", ErrInvalidInput
	}
	return bindingID, nil
}

// isNextcloudUploadImmediateChild compares an exact canonical child rather
// than constructing a lexical prefix. In particular, the Files root is "/",
// so parent+"/" would incorrectly become "//" and reject every root upload.
func isNextcloudUploadImmediateChild(parent, filename, candidate string) bool {
	return candidate == joinNextcloudUploadPath(parent, "/"+filename)
}

func sameNextcloudUploadTarget(left, right NextcloudUploadTarget) bool {
	return left.DestinationID == right.DestinationID && left.SourceBindingID == right.SourceBindingID &&
		left.LibraryID == right.LibraryID && left.RelativeChild == right.RelativeChild && left.Filename == right.Filename &&
		left.ParentPath == right.ParentPath && left.FinalPath == right.FinalPath &&
		left.AuthorityRevision == right.AuthorityRevision && left.SelectionPolicyID == right.SelectionPolicyID &&
		left.SelectionGeneration == right.SelectionGeneration && left.SelectionDigest == right.SelectionDigest
}

type normalizedVerifiedNextcloudUploadObject struct {
	externalID   string
	identityKind string
	path         string
	name         string
	etag         string
	bytes        int64
	mediaType    string
	modifiedAt   *time.Time
	permissions  string
}

func nextcloudFileExternalID(fileID string) string {
	return "fileid:" + fileID
}

func normalizeVerifiedNextcloudUploadObject(target NextcloudUploadTarget,
	object VerifiedNextcloudUploadObject,
) (normalizedVerifiedNextcloudUploadObject, error) {
	if canonical, err := nextcloud.NormalizeDAVPath(object.Path); err != nil || canonical != object.Path ||
		object.Path != target.FinalPath || object.Bytes < 1 || !validStrongNextcloudUploadETag(object.ETag) ||
		object.MediaType != strings.ToLower(strings.TrimSpace(object.MediaType)) || !materializableMediaType(object.MediaType) {
		return normalizedVerifiedNextcloudUploadObject{}, ErrInvalidInput
	}
	fileID := strings.TrimSpace(object.FileID)
	if object.FileID != fileID || (fileID != "" && (!utf8.ValidString(fileID) || len(fileID) > 512 ||
		strings.ContainsFunc(fileID, unicode.IsControl))) {
		return normalizedVerifiedNextcloudUploadObject{}, ErrInvalidInput
	}
	permissions := strings.TrimSpace(object.Permissions)
	if object.Permissions != permissions || (permissions != "" && (!utf8.ValidString(permissions) || len(permissions) > 256 ||
		strings.ContainsFunc(permissions, unicode.IsControl))) {
		return normalizedVerifiedNextcloudUploadObject{}, ErrInvalidInput
	}
	identityKind, identityValue := "fileid", fileID
	if identityValue == "" {
		identityKind, identityValue = "path", object.Path
	}
	externalID := identityKind + ":" + identityValue
	if len(externalID) > 1024 {
		return normalizedVerifiedNextcloudUploadObject{}, ErrInvalidInput
	}
	var modifiedAt *time.Time
	if object.ModifiedAt != nil {
		value := object.ModifiedAt.UTC()
		modifiedAt = &value
	}
	return normalizedVerifiedNextcloudUploadObject{
		externalID: externalID, identityKind: identityKind, path: object.Path, name: target.Filename,
		etag: object.ETag, bytes: object.Bytes, mediaType: object.MediaType, modifiedAt: modifiedAt,
		permissions: permissions,
	}, nil
}

func validStrongNextcloudUploadETag(value string) bool {
	return len(value) > 2 && validMaterializationETag(value) && !strings.HasPrefix(value, "W/")
}

func (repository *Repository) lockNextcloudUploadObject(ctx context.Context, transaction pgx.Tx, bindingID,
	externalID string,
) (storedNextcloudUploadObject, bool, error) {
	var object storedNextcloudUploadObject
	var modifiedAt sql.NullTime
	err := transaction.QueryRow(ctx, `
		SELECT source_object_id::text, external_id, identity_kind, path, name,
			COALESCE(media_type, ''), COALESCE(etag, ''), COALESCE(content_length, -1),
			modified_at, COALESCE(permissions, ''), state, source_binding_id::text
		FROM carlina.source_objects
		WHERE source_binding_id = $1::uuid AND external_id = $2
		FOR UPDATE
	`, bindingID, externalID).Scan(&object.id, &object.externalID, &object.identityKind, &object.path, &object.name,
		&object.mediaType, &object.etag, &object.bytes, &modifiedAt, &object.permissions, &object.state,
		&object.sourceBinding)
	if errors.Is(err, pgx.ErrNoRows) {
		return storedNextcloudUploadObject{}, false, nil
	}
	if err != nil {
		return storedNextcloudUploadObject{}, false, fmt.Errorf("lock Nextcloud upload source object: %w", err)
	}
	if modifiedAt.Valid {
		value := modifiedAt.Time.UTC()
		object.modifiedAt = &value
	}
	return object, true, nil
}

func sameStoredNextcloudUploadObject(stored storedNextcloudUploadObject,
	verified normalizedVerifiedNextcloudUploadObject,
) bool {
	return stored.externalID == verified.externalID && stored.identityKind == verified.identityKind &&
		stored.path == verified.path && stored.name == verified.name && stored.mediaType == verified.mediaType &&
		stored.etag == verified.etag && stored.bytes == verified.bytes && stored.permissions == verified.permissions &&
		sameModified(stored.modifiedAt, verified.modifiedAt)
}

func (repository *Repository) activeNextcloudUploadPathConflict(ctx context.Context, transaction pgx.Tx,
	bindingID, path, externalID string,
) (bool, error) {
	var conflict bool
	err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM carlina.source_objects
			WHERE source_binding_id = $1::uuid AND path = $2 AND state = 'active' AND mutation_state = 'active' AND external_id <> $3
			FOR KEY SHARE
		)
	`, bindingID, path, externalID).Scan(&conflict)
	if err != nil {
		return false, fmt.Errorf("check Nextcloud upload path conflict: %w", err)
	}
	return conflict, nil
}

func (repository *Repository) recordTargetedNextcloudUploadObservation(ctx context.Context, transaction pgx.Tx,
	authority nextcloudUploadAuthority, session identity.Session,
) (string, error) {
	var scanID string
	err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_scans (
			source_grant_id, grant_revision, source_binding_id, authority_revision,
			selection_policy_id, selection_generation, selection_digest,
			state, pending_paths, processed_paths, directories_processed, objects_seen, ignored_seen,
			started_by, completed_at
		)
		VALUES ($1::uuid, $2, $3::uuid, $4, $5::uuid, $6, $7,
			'completed', ARRAY[]::text[], ARRAY[]::text[], 0, 1, 0, $8::uuid, clock_timestamp())
		RETURNING scan_id::text
	`, authority.grantID, authority.authorityRevision, authority.sourceBindingID, authority.authorityRevision,
		authority.selectionPolicyID, authority.selectionGeneration, authority.selectionDigest, session.User.ID).Scan(&scanID)
	if err != nil {
		return "", fmt.Errorf("record targeted Nextcloud upload observation: %w", err)
	}
	return scanID, nil
}

func (repository *Repository) upsertTargetedNextcloudUploadObject(ctx context.Context, transaction pgx.Tx,
	authority nextcloudUploadAuthority, object normalizedVerifiedNextcloudUploadObject, scanID string,
) (string, error) {
	var objectID string
	err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_objects (
			source_binding_id, source_grant_id, connector_account_id, library_id,
			external_id, identity_kind, path, name, is_collection, media_type, etag,
			content_length, modified_at, permissions, state, seen_scan_id, missing_at
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6, $7, $8, FALSE,
			$9, $10, $11, $12, NULLIF($13, ''), 'active', $14::uuid, NULL)
		ON CONFLICT (source_binding_id, external_id) DO UPDATE SET
			identity_kind = EXCLUDED.identity_kind, path = EXCLUDED.path, name = EXCLUDED.name,
			is_collection = FALSE, media_type = EXCLUDED.media_type, etag = EXCLUDED.etag,
			content_length = EXCLUDED.content_length, modified_at = EXCLUDED.modified_at,
			permissions = EXCLUDED.permissions, state = 'active', seen_scan_id = EXCLUDED.seen_scan_id,
			updated_at = clock_timestamp(), missing_at = NULL
		RETURNING source_object_id::text
	`, authority.sourceBindingID, authority.grantID, authority.connectorID, authority.libraryID,
		object.externalID, object.identityKind, object.path, object.name, object.mediaType, object.etag,
		object.bytes, object.modifiedAt, object.permissions, scanID).Scan(&objectID)
	if err != nil {
		return "", fmt.Errorf("upsert targeted Nextcloud upload source object: %w", err)
	}
	return objectID, nil
}

func (repository *Repository) upsertTargetedNextcloudUploadSelectionDecision(ctx context.Context, transaction pgx.Tx,
	authority nextcloudUploadAuthority, objectID, absolutePath string,
) error {
	relativePath, err := RootRelativeSelectionPath(authority.rootPath, absolutePath)
	if err != nil {
		return err
	}
	decision, err := authority.selection.Decide(relativePath)
	if err != nil {
		return err
	}
	if !decision.Included {
		return ErrConflict
	}
	var winningRule any
	if decision.WinningRule != nil {
		winningRule = decision.WinningRule.Ordinal
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.source_selection_decisions (
			source_object_id, policy_id, source_binding_id, normalized_path,
			action, winning_rule_ordinal, evaluated_at
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, clock_timestamp())
		ON CONFLICT (source_object_id, policy_id) DO UPDATE
		SET source_binding_id = EXCLUDED.source_binding_id,
			normalized_path = EXCLUDED.normalized_path, action = EXCLUDED.action,
			winning_rule_ordinal = EXCLUDED.winning_rule_ordinal, evaluated_at = EXCLUDED.evaluated_at
	`, objectID, authority.selectionPolicyID, authority.sourceBindingID, decision.Path, decision.Action, winningRule); err != nil {
		return fmt.Errorf("persist targeted Nextcloud upload selection decision: %w", err)
	}
	return nil
}

func (repository *Repository) requestTargetedMaterialization(ctx context.Context, transaction pgx.Tx,
	authority nextcloudUploadAuthority, session identity.Session, objectID string,
	object normalizedVerifiedNextcloudUploadObject,
) (Materialization, bool, bool, error) {
	var previewBackend, previewKind, previewState string
	err := transaction.QueryRow(ctx, `
		SELECT store.backend_key, store.kind, store.state
		FROM carlina.libraries AS library
		JOIN carlina.stores AS store ON store.store_id = library.preview_store_id
		WHERE library.library_id = $1::uuid
		FOR KEY SHARE OF library, store
	`, authority.libraryID).Scan(&previewBackend, &previewKind, &previewState)
	if errors.Is(err, pgx.ErrNoRows) {
		return Materialization{}, false, false, ErrConflict
	}
	if err != nil {
		return Materialization{}, false, false, fmt.Errorf("lock targeted source materialization store: %w", err)
	}
	if previewKind != "local" || previewState != "active" || strings.TrimSpace(previewBackend) == "" {
		return Materialization{}, false, false, ErrConflict
	}
	var version string
	if err := transaction.QueryRow(ctx, `
		SELECT version FROM carlina.source_objects WHERE source_object_id = $1::uuid`, objectID).Scan(&version); err != nil {
		return Materialization{}, false, false, fmt.Errorf("read uploaded source version: %w", err)
	}
	assetID, err := ensureSourceAsset(ctx, transaction, objectID, authority.sourceBindingID, authority.grantID,
		authority.connectorID, authority.libraryID)
	if err != nil {
		return Materialization{}, false, false, err
	}
	if existing, found, replayable, err := queryMaterialization(ctx, transaction, objectID, version); err != nil {
		return Materialization{}, false, false, err
	} else if found && !replayable {
		return Materialization{}, false, false, fmt.Errorf("%w: targeted source materialization replay is no longer valid", ErrConflict)
	} else if found && existing.State != "failed" {
		if err := activateCachedMaterializationReplay(ctx, transaction, existing); err != nil {
			return Materialization{}, false, false, err
		}
		return existing, false, false, nil
	} else if found {
		nextRevision := existing.RequestRevision + 1
		payload, err := json.Marshal(map[string]string{"materialization_id": existing.ID})
		if err != nil {
			return Materialization{}, false, false, fmt.Errorf("encode retried targeted source materialization job: %w", err)
		}
		job, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
			Queue: "source", Kind: "source.materialize", Payload: payload, Priority: 20,
			IdempotencyKey: materializationJobKey(existing.ID, nextRevision), MaxAttempts: 5,
		})
		if err != nil {
			return Materialization{}, false, false, fmt.Errorf("requeue targeted source materialization: %w", err)
		}
		existing, err = scanMaterialization(transaction.QueryRow(ctx, `
			UPDATE carlina.source_materializations
			SET materialization_job_id = $2::uuid, request_revision = $3, requested_by = $4::uuid,
				state = 'requested', failure_code = NULL, completed_at = NULL,
				source_binding_id = $5::uuid, selection_policy_id = $6::uuid,
				selection_generation = $7, selection_digest = $8, updated_at = clock_timestamp()
			WHERE materialization_id = $1::uuid AND state IN ('failed', 'requested')
			RETURNING materialization_id::text, source_object_id::text, asset_id::text, library_id::text,
				materialization_job_id::text, request_revision, source_byte_length, source_media_type,
				state, cache_blob_id::text, revision_id::text, inspection_job_id::text, ''::text,
				failure_code, created_at, updated_at, completed_at
		`, existing.ID, job.Job.ID, nextRevision, session.User.ID, authority.sourceBindingID,
			authority.selectionPolicyID, authority.selectionGeneration, authority.selectionDigest))
		if err != nil {
			return Materialization{}, false, false, fmt.Errorf("restart targeted source materialization: %w", err)
		}
		return existing, false, true, nil
	}

	var materializationID string
	if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&materializationID); err != nil {
		return Materialization{}, false, false, fmt.Errorf("allocate targeted source materialization identity: %w", err)
	}
	payload, err := json.Marshal(map[string]string{"materialization_id": materializationID})
	if err != nil {
		return Materialization{}, false, false, fmt.Errorf("encode targeted source materialization job: %w", err)
	}
	job, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
		Queue: "source", Kind: "source.materialize", Payload: payload, Priority: 20,
		IdempotencyKey: materializationJobKey(materializationID, 1), MaxAttempts: 5,
	})
	if err != nil {
		return Materialization{}, false, false, fmt.Errorf("enqueue targeted source materialization: %w", err)
	}
	var materialization Materialization
	err = transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_materializations (
			materialization_id, source_object_id, asset_id, library_id, requested_by,
			materialization_job_id, source_etag, source_byte_length, source_media_type,
			source_name, source_modified_at, source_version
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid, $7, $8, $9, $10, $11::timestamptz, $12)
		RETURNING materialization_id::text, source_object_id::text, asset_id::text, library_id::text,
			materialization_job_id::text, request_revision, source_byte_length, source_media_type,
			state, created_at, updated_at
	`, materializationID, objectID, assetID, authority.libraryID, session.User.ID, job.Job.ID,
		object.etag, object.bytes, object.mediaType, object.name, object.modifiedAt, version).Scan(
		&materialization.ID, &materialization.SourceObjectID, &materialization.AssetID, &materialization.LibraryID,
		&materialization.JobID, &materialization.RequestRevision, &materialization.Bytes, &materialization.MediaType,
		&materialization.State, &materialization.CreatedAt, &materialization.UpdatedAt,
	)
	if err != nil {
		return Materialization{}, false, false, fmt.Errorf("record targeted source materialization: %w", err)
	}
	return materialization, true, false, nil
}

func publishNextcloudUpload(ctx context.Context, publisher davUploadPublisher,
	credential identity.ConnectorCredential, target NextcloudUploadTarget,
	request NextcloudUploadPublishRequest,
) (VerifiedNextcloudUploadObject, error) {
	if publisher == nil || request.Content == nil || request.Bytes < 1 ||
		request.MediaType != strings.ToLower(strings.TrimSpace(request.MediaType)) ||
		!materializableMediaType(request.MediaType) {
		return VerifiedNextcloudUploadObject{}, ErrInvalidInput
	}
	var verified VerifiedNextcloudUploadObject
	switch request.Mode {
	case NextcloudUploadPublishOrdinary:
		stagingName, err := normalizeNextcloudUploadStagingName(request.StagingName, target.FinalPath, request.StagingSuffix, request.MediaType)
		if err != nil || request.UploadID != "" || request.ChunkBytes != 0 {
			return VerifiedNextcloudUploadObject{}, ErrInvalidInput
		}
		stagingPath := joinNextcloudUploadPath(target.ParentPath, "/"+stagingName)
		var result nextcloud.DAVUploadResult
		if request.Resume {
			legacyToken := strings.TrimSuffix(strings.TrimPrefix(stagingName, ".carlina-upload-"), request.StagingSuffix)
			var legacyName string
			legacyName, err = nextcloud.DAVLegacyUploadStagingName(legacyToken)
			if err != nil {
				return VerifiedNextcloudUploadObject{}, ErrInvalidInput
			}
			legacyPath := joinNextcloudUploadPath(target.ParentPath, "/"+legacyName)
			_, legacyErr := publisher.RecoverLegacyDAVUpload(ctx, credential.Account.ExternalSubject, credential.LoginName,
				credential.AppPassword, nextcloud.DAVLegacyUploadRecoveryRequest{
					ParentPath: target.ParentPath, FinalPath: target.FinalPath, StagingPath: legacyPath,
					ContentLength: request.Bytes, MediaType: request.MediaType, SHA256: request.SHA256,
				})
			if legacyErr != nil && !errors.Is(legacyErr, nextcloud.ErrDAVNotFound) {
				return VerifiedNextcloudUploadObject{}, legacyErr
			}
			// A legacy success proves only that the old identity is clean. Always
			// reconcile the current suffixed identity as well, so a prior current
			// MOVE cannot leave retained staging evidence orphaned beside a final.
			result, err = publisher.RecoverDAVUpload(ctx, credential.Account.ExternalSubject, credential.LoginName,
				credential.AppPassword, nextcloud.DAVUploadRecoveryRequest{
					ParentPath: target.ParentPath, FinalPath: target.FinalPath, StagingPath: stagingPath,
					StagingSuffix: request.StagingSuffix, ContentLength: request.Bytes, MediaType: request.MediaType, SHA256: request.SHA256,
				})
		} else {
			err = nextcloud.ErrDAVNotFound
		}
		if errors.Is(err, nextcloud.ErrDAVNotFound) {
			result, err = publisher.UploadDAVFile(ctx, credential.Account.ExternalSubject, credential.LoginName,
				credential.AppPassword, nextcloud.DAVUploadRequest{
					ParentPath: target.ParentPath, FinalPath: target.FinalPath, StagingPath: stagingPath,
					StagingSuffix: request.StagingSuffix, Content: request.Content, ContentLength: request.Bytes, MediaType: request.MediaType, SHA256: request.SHA256,
				})
		}
		if err != nil {
			return VerifiedNextcloudUploadObject{}, err
		}
		verified = VerifiedNextcloudUploadObject{
			Path: result.Path, FileID: result.FileID, ETag: result.ETag,
			Bytes: result.ContentLength, MediaType: result.MediaType,
		}
	case NextcloudUploadPublishChunkedV2:
		if request.StagingName != "" || request.StagingSuffix != "" || request.ChunkBytes < 1 {
			return VerifiedNextcloudUploadObject{}, ErrInvalidInput
		}
		result, err := publisher.UploadDAVFileChunkedV2(ctx, credential.Account.ExternalSubject,
			credential.LoginName, credential.AppPassword, nextcloud.DAVChunkedUploadRequest{
				UploadID: request.UploadID, FinalPath: target.FinalPath, Content: request.Content,
				ContentLength: request.Bytes, MediaType: request.MediaType, SHA256: request.SHA256,
				ChunkSize: request.ChunkBytes, Resume: request.Resume,
			})
		if err != nil {
			return VerifiedNextcloudUploadObject{}, err
		}
		verified = VerifiedNextcloudUploadObject{
			Path: result.Path, FileID: result.FileID, ETag: result.ETag,
			Bytes: result.ContentLength, MediaType: result.MediaType,
		}
	default:
		return VerifiedNextcloudUploadObject{}, ErrInvalidInput
	}
	if verified.Path != target.FinalPath || verified.Bytes != request.Bytes || verified.MediaType != request.MediaType ||
		!validStrongNextcloudUploadETag(verified.ETag) {
		return VerifiedNextcloudUploadObject{}, ErrConflict
	}
	return verified, nil
}

// verifyPublishedNextcloudUpload turns the adapter's metadata verification
// into an exact content proof. The final GET is If-Match pinned to the strong
// ETag that publication returned, streams exactly the declared length, checks
// one additional byte for truncation/overrun, and compares the staged SHA-256.
// It runs before the caller can persist a source observation or enqueue work.
func verifyPublishedNextcloudUpload(ctx context.Context, reader davReader,
	credential identity.ConnectorCredential, target NextcloudUploadTarget,
	published VerifiedNextcloudUploadObject, expectedSHA256 string,
) (VerifiedNextcloudUploadObject, error) {
	if reader == nil || target.FinalPath == "" || published.Path != target.FinalPath || published.Bytes < 1 ||
		!validStrongNextcloudUploadETag(published.ETag) || !materializableMediaType(published.MediaType) {
		return VerifiedNextcloudUploadObject{}, ErrInvalidInput
	}
	expected, err := decodeNextcloudUploadSHA256(expectedSHA256)
	if err != nil {
		return VerifiedNextcloudUploadObject{}, err
	}
	defer clearBytes(expected)
	response, err := reader.OpenDAVFile(ctx, credential.Account.ExternalSubject, credential.LoginName,
		credential.AppPassword, nextcloud.DAVFileRequest{
			Method: http.MethodGet, Path: target.FinalPath, ExpectedETag: published.ETag, ExpectedBytes: published.Bytes,
		})
	if err != nil {
		return VerifiedNextcloudUploadObject{}, classifyNextcloudUploadFinalReadError(err)
	}
	if response.Body == nil {
		return VerifiedNextcloudUploadObject{}, ErrConflict
	}
	if response.StatusCode != http.StatusOK || response.ContentLength != published.Bytes ||
		response.TotalLength != published.Bytes || response.ETag != published.ETag ||
		(response.MediaType != "" && response.MediaType != published.MediaType) {
		_ = response.Body.Close()
		return VerifiedNextcloudUploadObject{}, ErrChanged
	}
	hash := sha256.New()
	bytesRead, readErr := io.Copy(hash, io.LimitReader(response.Body, published.Bytes))
	var extra [1]byte
	extraRead, extraErr := response.Body.Read(extra[:])
	closeErr := response.Body.Close()
	digest := hash.Sum(nil)
	defer clearBytes(digest)
	defer clearBytes(extra[:])
	if readErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return VerifiedNextcloudUploadObject{}, ctxErr
		}
		return VerifiedNextcloudUploadObject{}, fmt.Errorf("%w: verify uploaded Nextcloud content", ErrRemote)
	}
	if closeErr != nil {
		return VerifiedNextcloudUploadObject{}, fmt.Errorf("%w: close uploaded Nextcloud content", ErrRemote)
	}
	if bytesRead != published.Bytes || extraRead != 0 || !errors.Is(extraErr, io.EOF) ||
		subtle.ConstantTimeCompare(digest, expected) != 1 {
		return VerifiedNextcloudUploadObject{}, ErrConflict
	}
	if response.LastModified != nil {
		modifiedAt := response.LastModified.UTC()
		published.ModifiedAt = &modifiedAt
	}
	return published, nil
}

func decodeNextcloudUploadSHA256(value string) ([]byte, error) {
	if value != strings.TrimSpace(value) || len(value) != sha256.Size*2 || value != strings.ToLower(value) {
		return nil, ErrInvalidInput
	}
	decoded, err := hex.DecodeString(value)
	if err != nil || len(decoded) != sha256.Size {
		clearBytes(decoded)
		return nil, ErrInvalidInput
	}
	return decoded, nil
}

func classifyNextcloudUploadFinalReadError(err error) error {
	switch {
	case errors.Is(err, nextcloud.ErrDAVPrecondition):
		return ErrChanged
	case errors.Is(err, nextcloud.ErrDAVForbidden), errors.Is(err, nextcloud.ErrDAVNotFound),
		errors.Is(err, nextcloud.ErrUnauthorized):
		return ErrConflict
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	default:
		return fmt.Errorf("%w: reopen uploaded Nextcloud object", ErrRemote)
	}
}

func normalizeNextcloudUploadStagingName(value, finalPath, stagingSuffix, mediaType string) (string, error) {
	if value == "" || value != strings.TrimSpace(value) || !utf8.ValidString(value) || len(value) > 200 ||
		strings.ContainsAny(value, "/\\%") || !strings.HasPrefix(value, ".carlina-upload-") {
		return "", ErrInvalidInput
	}
	if stagingSuffix == "" || !strings.HasSuffix(value, stagingSuffix) {
		return "", ErrInvalidInput
	}
	descriptor, err := imageformat.Resolve("", mediaType)
	if err != nil || stagingSuffix != descriptor.Suffix {
		return "", ErrInvalidInput
	}
	token := strings.TrimSuffix(strings.TrimPrefix(value, ".carlina-upload-"), stagingSuffix)
	if len(token) < 32 || len(token) > 128 {
		return "", ErrInvalidInput
	}
	canonical, err := nextcloud.DAVUploadStagingName(finalPath, token, stagingSuffix)
	if err != nil || canonical != value || canonical != norm.NFC.String(value) {
		return "", ErrInvalidInput
	}
	return canonical, nil
}
