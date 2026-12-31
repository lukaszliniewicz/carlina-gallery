package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

// CachedSource is accepted only after immutable storage commit. An uncertain
// database result leaves an unreferenced cache for later reconciliation.
type CachedSource struct {
	SourceCacheRequest
	ObjectKey string
	SHA256    string
}

func (repository *Repository) AttachSourceCache(ctx context.Context, lease jobs.Lease,
	cached CachedSource) (SourceCacheResult, error) {
	return repository.attachSourceContent(ctx, lease, cached, nil)
}

// PreparedSource carries a verified temporary input and its durable content
// identity. Its logical ObjectKey must never be opened as a physical blob.
type PreparedSource struct {
	CachedSource
	Reservation SourceInputReservation
}

func (repository *Repository) AttachPreparedSource(ctx context.Context, lease jobs.Lease,
	prepared PreparedSource) (SourceCacheResult, error) {
	return repository.attachSourceContent(ctx, lease, prepared.CachedSource, &prepared.Reservation)
}

func (repository *Repository) attachSourceContent(ctx context.Context, lease jobs.Lease,
	cached CachedSource, reservation *SourceInputReservation) (SourceCacheResult, error) {
	request, err := normalizeSourceCacheRequest(cached.SourceCacheRequest)
	if err != nil {
		return SourceCacheResult{}, err
	}
	cached.SourceCacheRequest = request
	cached.ObjectKey = strings.TrimSpace(cached.ObjectKey)
	cached.SHA256 = strings.ToLower(strings.TrimSpace(cached.SHA256))
	if !digestPattern.MatchString(cached.SHA256) {
		return SourceCacheResult{}, fmt.Errorf("source cache SHA-256 is invalid")
	}
	purpose := "cache"
	expectedKey, err := storage.CacheObjectKey(cached.LibraryID, cached.SHA256)
	if reservation != nil {
		purpose = "source"
		expectedKey, err = storage.SourceWitnessKey(cached.LibraryID, cached.SHA256)
		if reservation.BackendKey != cached.BackendKey || reservation.ReservedBytes != cached.Bytes {
			return SourceCacheResult{}, ErrInvalidSourceInput
		}
	}
	if err != nil || cached.ObjectKey != expectedKey {
		return SourceCacheResult{}, fmt.Errorf("source cache object key is not canonical")
	}
	if !uuidPattern.MatchString(lease.JobID) || !uuidPattern.MatchString(lease.Token) ||
		strings.TrimSpace(lease.WorkerID) == "" {
		return SourceCacheResult{}, ErrNotFound
	}

	transaction, err := repository.pool.BeginTx(ctx, database.Repeatable)
	if err != nil {
		return SourceCacheResult{}, fmt.Errorf("begin source cache attachment: %w", err)
	}
	defer rollback(transaction)
	// What was read from Nextcloud may only be stored while its server is still
	// the saved one. This has to come before the lock on the binding, because a
	// change of the server takes its locks in that order. A local file has no
	// publication.
	if cached.Publication != nil {
		if err := cached.Publication.Publish(ctx, transaction); err != nil {
			return SourceCacheResult{}, fmt.Errorf("%w: publish remote source cache: %w", ErrSourceAuthorityLost, err)
		}
	}
	var storeID, backendKey, storeKind, storeState string
	var bindingID, bindingKind, currentVersion, filename string
	var current currentContent
	var modifiedAt *time.Time
	// Lock the canonical binding before the materialization graph. Revocation
	// takes this same lock before it updates source objects or materialization
	// work, so taking a materialization lock first would invert the order and
	// permit a deadlock. Do not require the binding to still be active here: the
	// later authority fence must preserve its ErrSourceAuthorityLost contract.
	err = transaction.QueryRow(ctx, `
		SELECT binding.source_binding_id::text, binding.kind
		FROM carlina.source_materializations AS sm
		JOIN carlina.source_objects AS o
		  ON o.source_object_id = sm.source_object_id
		 AND o.source_binding_id = sm.source_binding_id
		 AND o.library_id = sm.library_id
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = sm.source_binding_id
		 AND binding.library_id = sm.library_id
		WHERE sm.materialization_id = $1::uuid AND sm.source_object_id = $2::uuid
		  AND sm.asset_id = $3::uuid AND sm.library_id = $4::uuid
		FOR UPDATE OF binding
	`, cached.MaterializationID, cached.SourceObjectID, cached.AssetID, cached.LibraryID).Scan(&bindingID, &bindingKind)
	if errors.Is(err, pgx.ErrNoRows) {
		return SourceCacheResult{}, ErrNotFound
	}
	if err != nil {
		return SourceCacheResult{}, fmt.Errorf("lock canonical source cache binding: %w", err)
	}
	// Take the library barrier explicitly after the binding and before the
	// remaining authority graph, so a wait here cannot retain membership locks.
	var lockedLibraryID string
	err = transaction.QueryRow(ctx, `
		SELECT library_id::text
		FROM carlina.libraries
		WHERE library_id = $1::uuid
		FOR SHARE
	`, cached.LibraryID).Scan(&lockedLibraryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return SourceCacheResult{}, ErrNotFound
	}
	if err != nil {
		return SourceCacheResult{}, fmt.Errorf("lock source cache library: %w", err)
	}
	err = transaction.QueryRow(ctx, `
		SELECT d.store_id::text, d.backend_key, d.kind, d.state,
			o.version, o.name, o.modified_at,
			COALESCE(shown.revision_id::text, ''), COALESCE(shown.blob_id::text, ''),
			COALESCE(shown.inspection_job_id::text, ''), COALESCE(shown.sha256, '')
		FROM carlina.source_materializations AS sm
		JOIN carlina.source_assets AS sa
		  ON sa.source_object_id = sm.source_object_id AND sa.asset_id = sm.asset_id
		 AND sa.library_id = sm.library_id AND sa.source_binding_id = sm.source_binding_id
		JOIN carlina.source_objects AS o
		  ON o.source_object_id = sm.source_object_id AND o.source_binding_id = sa.source_binding_id
		JOIN carlina.libraries AS l ON l.library_id = sm.library_id
		JOIN carlina.stores AS d ON d.store_id = l.preview_store_id
		JOIN carlina.assets AS a ON a.asset_id = sm.asset_id AND a.library_id = sm.library_id
		LEFT JOIN carlina.asset_revisions AS shown
		  ON shown.revision_id = a.current_revision_id AND shown.state = 'ready'
		JOIN carlina.jobs AS j ON j.job_id = sm.materialization_job_id
		WHERE sm.materialization_id = $1::uuid AND sm.source_object_id = $2::uuid
		  AND sm.asset_id = $3::uuid AND sm.library_id = $4::uuid
		  AND sm.materialization_job_id = $5::uuid AND sm.state = 'requested'
		  AND sm.source_version = $6
		  AND a.state = 'active'
		  AND j.queue = 'source' AND j.kind = 'source.materialize' AND j.state = 'running'
		  AND j.lease_owner = $7 AND j.lease_token = $8::uuid
		  AND o.source_binding_id = $9::uuid
		FOR UPDATE OF sm, sa, o, a, j
		FOR SHARE OF l, d
	`, cached.MaterializationID, cached.SourceObjectID, cached.AssetID, cached.LibraryID,
		lease.JobID, cached.Version, lease.WorkerID, lease.Token, bindingID).Scan(
		&storeID, &backendKey, &storeKind, &storeState,
		&currentVersion, &filename, &modifiedAt,
		&current.RevisionID, &current.BlobID, &current.InspectionJobID, &current.SHA256)
	if errors.Is(err, pgx.ErrNoRows) {
		return SourceCacheResult{}, ErrNotFound
	}
	if err != nil {
		return SourceCacheResult{}, fmt.Errorf("validate source cache attachment: %w", err)
	}
	// What comes from Nextcloud always brings its publication along. Without this
	// check a forgotten one would pass as a local file.
	if bindingKind == "nextcloud_dav" && cached.Publication == nil {
		return SourceCacheResult{}, ErrSourceAuthorityLost
	}
	if err := access.LockPermittedSource(ctx, transaction, cached.AssetID, cached.LibraryID); errors.Is(err, access.ErrSourceAuthorityLost) {
		return SourceCacheResult{}, ErrSourceAuthorityLost
	} else if err != nil {
		return SourceCacheResult{}, err
	}
	if currentVersion != cached.Version {
		return SourceCacheResult{}, ErrSourceVersionChanged
	}
	if backendKey != cached.BackendKey || storeKind != "local" || storeState != "active" {
		return SourceCacheResult{}, ErrStoreMismatch
	}
	if current.SHA256 == cached.SHA256 {
		return repository.keepCurrentContent(ctx, transaction, lease, cached, current)
	}
	if reservation != nil {
		if err := repository.PublishSourceInputTx(ctx, transaction, lease, *reservation, cached.SHA256, cached.Bytes); err != nil {
			return SourceCacheResult{}, err
		}
	}
	blobID, err := ensureSourceContentBlob(ctx, transaction, cached, storeID, purpose)
	if err != nil {
		return SourceCacheResult{}, err
	}
	var revisionNumber int
	if err := transaction.QueryRow(ctx, `
		SELECT COALESCE(max(revision_number), 0) + 1
		FROM carlina.asset_revisions
		WHERE asset_id = $1::uuid`, cached.AssetID).Scan(&revisionNumber); err != nil {
		return SourceCacheResult{}, fmt.Errorf("allocate source revision number: %w", err)
	}
	var revisionID string
	if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&revisionID); err != nil {
		return SourceCacheResult{}, fmt.Errorf("allocate source revision identity: %w", err)
	}
	payload, err := json.Marshal(map[string]string{"revision_id": revisionID})
	if err != nil {
		return SourceCacheResult{}, fmt.Errorf("encode source inspection job: %w", err)
	}
	inspection, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
		Queue: "media", Kind: "media.inspect", Payload: payload, Priority: mediaInspectionPriority,
		IdempotencyKey: "source.inspect:" + revisionID, MaxAttempts: 5,
	})
	if err != nil {
		return SourceCacheResult{}, fmt.Errorf("enqueue source media inspection: %w", err)
	}
	result := SourceCacheResult{
		MaterializationID: cached.MaterializationID, SourceObjectID: cached.SourceObjectID,
		AssetID: cached.AssetID, LibraryID: cached.LibraryID, BlobID: blobID,
		RevisionID: revisionID, InspectionJobID: inspection.Job.ID,
		ObjectKey: cached.ObjectKey, SHA256: cached.SHA256, Bytes: cached.Bytes, MediaType: cached.MediaType,
	}
	resultDocument, err := json.Marshal(map[string]string{
		"asset_id": result.AssetID, "revision_id": result.RevisionID,
		"blob_id": result.BlobID, "inspection_job_id": result.InspectionJobID,
	})
	if err != nil {
		return SourceCacheResult{}, fmt.Errorf("encode source materialization result: %w", err)
	}
	if _, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{Result: resultDocument}); err != nil {
		return SourceCacheResult{}, err
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.asset_revisions (
			revision_id, asset_id, library_id, blob_id, revision_number,
			source_filename, source_modified_at, media_type, byte_length, sha256, inspection_job_id
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6, $7, $8, $9, $10, $11::uuid)
	`, result.RevisionID, result.AssetID, result.LibraryID, result.BlobID, revisionNumber,
		filename, modifiedAt, cached.MediaType, cached.Bytes, cached.SHA256, result.InspectionJobID); err != nil {
		return SourceCacheResult{}, fmt.Errorf("create source asset revision: %w", err)
	}
	// An older picture stays until this one is inspected.
	if current.RevisionID == "" {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.assets SET current_revision_id = $2::uuid, updated_at = clock_timestamp()
			WHERE asset_id = $1::uuid`, result.AssetID, result.RevisionID); err != nil {
			return SourceCacheResult{}, fmt.Errorf("select current source revision: %w", err)
		}
	}
	if err := finishSourceMaterialization(ctx, transaction, lease, result); err != nil {
		return SourceCacheResult{}, err
	}
	if reservation != nil {
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.source_revision_inputs
				(revision_id, library_id, materialization_id, acquisition_job_id, input_id)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid)
		`, result.RevisionID, result.LibraryID, result.MaterializationID, lease.JobID, reservation.InputID); err != nil {
			return SourceCacheResult{}, fmt.Errorf("attach prepared source input: %w", err)
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return SourceCacheResult{}, fmt.Errorf("commit source cache attachment: %w", err)
	}
	return result, nil
}

// currentContent is what a photo shows now. It is empty if there is nothing yet.
type currentContent struct {
	RevisionID, BlobID, InspectionJobID, SHA256 string
}

// keepCurrentContent ends an import that found the content which the photo has
// already. Somebody has only touched the file, or saved it as it was.
func (repository *Repository) keepCurrentContent(ctx context.Context, transaction pgx.Tx, lease jobs.Lease,
	cached CachedSource, current currentContent) (SourceCacheResult, error) {
	result := SourceCacheResult{
		MaterializationID: cached.MaterializationID, SourceObjectID: cached.SourceObjectID,
		AssetID: cached.AssetID, LibraryID: cached.LibraryID, BlobID: current.BlobID,
		RevisionID: current.RevisionID, InspectionJobID: current.InspectionJobID,
		ObjectKey: cached.ObjectKey, SHA256: cached.SHA256, Bytes: cached.Bytes, MediaType: cached.MediaType,
	}
	if _, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{}); err != nil {
		return SourceCacheResult{}, err
	}
	if err := finishSourceMaterialization(ctx, transaction, lease, result); err != nil {
		return SourceCacheResult{}, err
	}
	if err := showSourceVersion(ctx, transaction, result.RevisionID); err != nil {
		return SourceCacheResult{}, err
	}
	if err := photos.Refresh(ctx, transaction, []string{result.AssetID}); err != nil {
		return SourceCacheResult{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return SourceCacheResult{}, fmt.Errorf("commit unchanged source content: %w", err)
	}
	return result, nil
}

func finishSourceMaterialization(ctx context.Context, transaction pgx.Tx, lease jobs.Lease, result SourceCacheResult) error {
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.source_materializations
		SET state = 'cached', cache_blob_id = $2::uuid, revision_id = $3::uuid,
			inspection_job_id = $4::uuid, completed_at = clock_timestamp(),
			updated_at = clock_timestamp()
		WHERE materialization_id = $1::uuid AND materialization_job_id = $5::uuid
		  AND state = 'requested'
	`, result.MaterializationID, result.BlobID, result.RevisionID, result.InspectionJobID, lease.JobID)
	if err != nil {
		return fmt.Errorf("complete source materialization record: %w", err)
	}
	if command.RowsAffected() != 1 {
		return fmt.Errorf("complete source materialization record: expected one row, updated %d", command.RowsAffected())
	}
	return nil
}

// showSourceVersion notes that a photo now shows the version of its file that the
// last import of this revision was for. The file may have got another name in the
// meantime.
func showSourceVersion(ctx context.Context, transaction pgx.Tx, revisionID string) error {
	if _, err := transaction.Exec(ctx, `
		WITH import AS (
			SELECT source_object_id, source_version FROM carlina.source_materializations
			WHERE revision_id = $1::uuid ORDER BY completed_at DESC LIMIT 1
		), file AS (
			UPDATE carlina.source_objects AS object
			SET handled_version = import.source_version, failed_etag = NULL, failure = NULL, failed_at = NULL
			FROM import WHERE object.source_object_id = import.source_object_id
			RETURNING object.name
		)
		UPDATE carlina.asset_revisions AS revision SET source_filename = file.name
		FROM file WHERE revision.revision_id = $1::uuid AND revision.source_filename <> file.name`, revisionID); err != nil {
		return fmt.Errorf("mark source version as imported: %w", err)
	}
	return nil
}

// requireUnshownVersion returns ErrTargetStale if the photo shows the present version
// of its file already, with another revision. Somebody can undo an edit while it is
// inspected. The import of the old content then makes no new revision, and the edit
// must not come after it.
func requireUnshownVersion(ctx context.Context, transaction pgx.Tx, revisionID string) error {
	var stale bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT FROM carlina.source_materializations AS import
			JOIN carlina.source_objects AS file ON file.source_object_id = import.source_object_id
			JOIN carlina.assets AS photo ON photo.asset_id = import.asset_id
			WHERE import.revision_id = $1::uuid AND photo.current_revision_id <> import.revision_id
			  AND import.source_version <> file.version AND file.handled_version = file.version
		)`, revisionID).Scan(&stale); err != nil {
		return fmt.Errorf("compare with the shown source version: %w", err)
	}
	if stale {
		return ErrTargetStale
	}
	return nil
}

func ensureSourceContentBlob(ctx context.Context, transaction pgx.Tx, cached CachedSource, storeID, purpose string) (string, error) {
	var blobID string
	err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.blobs (
			library_id, store_id, purpose, object_key, sha256, byte_length, media_type
		)
		VALUES ($1::uuid, $2::uuid, $7, $3, $4, $5, $6)
		ON CONFLICT (library_id, store_id, purpose, sha256) DO NOTHING
		RETURNING blob_id::text
	`, cached.LibraryID, storeID, cached.ObjectKey, cached.SHA256, cached.Bytes, cached.MediaType, purpose).Scan(&blobID)
	if err == nil {
		return blobID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("create source cache blob: %w", err)
	}
	// The type is not compared. A copy of a photo can have another ending, and what
	// counts is the type of each photo, which its revision has.
	var objectKey, digest, state string
	var bytes int64
	if err := transaction.QueryRow(ctx, `
		SELECT blob_id::text, object_key, sha256, byte_length, state
		FROM carlina.blobs
		WHERE library_id = $1::uuid AND store_id = $2::uuid
		  AND purpose = $4 AND sha256 = $3
		FOR KEY SHARE
	`, cached.LibraryID, storeID, cached.SHA256, purpose).Scan(
		&blobID, &objectKey, &digest, &bytes, &state); err != nil {
		return "", fmt.Errorf("read existing source cache blob: %w", err)
	}
	if objectKey != cached.ObjectKey || digest != cached.SHA256 || bytes != cached.Bytes || state != "available" {
		return "", ErrConfigurationConflict
	}
	return blobID, nil
}

func normalizeSourceCacheRequest(request SourceCacheRequest) (SourceCacheRequest, error) {
	if !uuidPattern.MatchString(strings.ToLower(strings.TrimSpace(request.MaterializationID))) ||
		!uuidPattern.MatchString(strings.ToLower(strings.TrimSpace(request.SourceObjectID))) ||
		!uuidPattern.MatchString(strings.ToLower(strings.TrimSpace(request.AssetID))) ||
		!uuidPattern.MatchString(strings.ToLower(strings.TrimSpace(request.LibraryID))) {
		return SourceCacheRequest{}, fmt.Errorf("source cache identities must be UUIDs")
	}
	request.MaterializationID = strings.ToLower(strings.TrimSpace(request.MaterializationID))
	request.SourceObjectID = strings.ToLower(strings.TrimSpace(request.SourceObjectID))
	request.AssetID = strings.ToLower(strings.TrimSpace(request.AssetID))
	request.LibraryID = strings.ToLower(strings.TrimSpace(request.LibraryID))
	request.BackendKey = strings.TrimSpace(request.BackendKey)
	if !identifierPattern.MatchString(request.BackendKey) {
		return SourceCacheRequest{}, fmt.Errorf("source cache backend key is invalid")
	}
	if request.Bytes < 1 {
		return SourceCacheRequest{}, fmt.Errorf("source cache byte length must be positive")
	}
	descriptor, err := imageformat.Resolve(request.Filename, request.MediaType)
	if err != nil {
		return SourceCacheRequest{}, err
	}
	request.MediaType = descriptor.MIME
	if request.Version == "" {
		return SourceCacheRequest{}, fmt.Errorf("source cache version is missing")
	}
	return request, nil
}
