package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourceversion"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

// SourceCacher stages an authorization-revalidated external original in the
// derivative store, verifies its signature and exact byte count, and attaches
// the immutable cache to the catalog through a fenced source job.
type SourceCacher struct {
	repository   *Repository
	store        storage.ObjectStore
	maximumBytes int64
}

func NewSourceCacher(repository *Repository, store storage.ObjectStore, maximumBytes int64) (*SourceCacher, error) {
	if repository == nil || store == nil {
		return nil, fmt.Errorf("source cacher requires catalog and storage dependencies")
	}
	if maximumBytes == 0 {
		maximumBytes = DefaultMaximumOriginalBytes
	}
	if maximumBytes < 1 {
		return nil, fmt.Errorf("source cache byte limit must be positive")
	}
	return &SourceCacher{repository: repository, store: store, maximumBytes: maximumBytes}, nil
}

func (cacher *SourceCacher) Cache(ctx context.Context, lease jobs.Lease, request SourceCacheRequest,
	source io.ReadCloser) (SourceCacheResult, error) {
	if source == nil {
		return SourceCacheResult{}, fmt.Errorf("source cache stream is nil")
	}
	closed := false
	defer func() {
		if !closed {
			_ = source.Close()
		}
	}()
	request, err := normalizeSourceCacheRequest(request)
	if err != nil {
		return SourceCacheResult{}, err
	}
	if request.BackendKey != cacher.store.BackendKey() {
		return SourceCacheResult{}, ErrStoreMismatch
	}
	if request.Bytes > cacher.maximumBytes {
		return SourceCacheResult{}, storage.ErrObjectTooLarge
	}
	staged, stageErr := cacher.store.Stage(ctx, source, request.Bytes)
	closeErr := source.Close()
	closed = true
	if stageErr != nil {
		// The request was already admitted against the configured maximum. An
		// overrun here means the upstream body contradicted its pinned length,
		// not that the operator's cache policy rejected the discovered object.
		if errors.Is(stageErr, storage.ErrObjectTooLarge) {
			return SourceCacheResult{}, ErrSourceVersionChanged
		}
		return SourceCacheResult{}, fmt.Errorf("stage source cache: %w", stageErr)
	}
	if closeErr != nil {
		return SourceCacheResult{}, fmt.Errorf("close source cache stream: %w", closeErr)
	}
	defer func() {
		cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = cacher.store.Abort(cleanupContext, staged)
	}()
	if staged.Bytes != request.Bytes {
		return SourceCacheResult{}, ErrSourceVersionChanged
	}
	header, err := cacher.store.ReadStagedPrefix(ctx, staged, stagedHeaderBytes)
	if err != nil {
		return SourceCacheResult{}, fmt.Errorf("read source cache header: %w", err)
	}
	descriptor, ok := imageformat.FromMediaType(request.MediaType)
	if !ok {
		return SourceCacheResult{}, fmt.Errorf("normalized source cache media type is unsupported")
	}
	if err := validateMediaHeader(descriptor.Format, header); err != nil {
		return SourceCacheResult{}, fmt.Errorf("%w: %v", ErrInvalidMedia, err)
	}
	objectKey, err := storage.CacheObjectKey(request.LibraryID, staged.SHA256)
	if err != nil {
		return SourceCacheResult{}, err
	}
	object, err := cacher.store.Commit(ctx, staged, objectKey)
	if err != nil {
		return SourceCacheResult{}, fmt.Errorf("commit source cache: %w", err)
	}
	return cacher.repository.AttachSourceCache(ctx, lease, CachedSource{
		SourceCacheRequest: request, ObjectKey: object.Key, SHA256: staged.SHA256,
	})
}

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

	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return SourceCacheResult{}, fmt.Errorf("begin source cache attachment: %w", err)
	}
	defer rollback(transaction)
	// A remote read is only publishable while the exact origin witness remains
	// current. Do this before the canonical source-binding lock: OriginGate
	// revalidation holds its origin-head share lock for this transaction, and
	// source authority transitions take that lock before their binding graph.
	// Local materialization intentionally carries no witness.
	if cached.Publication != nil {
		if err := cached.Publication.Publish(ctx, transaction); err != nil {
			return SourceCacheResult{}, fmt.Errorf("%w: revalidate remote source cache publication: %v", ErrSourceAuthorityLost, err)
		}
	}
	var storeID, backendKey, storeKind, storeState string
	var selection sourceCacheSelectionSnapshot
	var bindingID string
	// Lock the canonical binding before the materialization graph. Revocation
	// and local-runtime fences take this same lock before they update source
	// objects or materialization work, so taking a materialization lock first
	// would invert the order and permit a deadlock. Do not require the binding
	// to still be active here: the later authority fence must preserve its
	// ErrSourceAuthorityLost contract for a revoked or unavailable source.
	err = transaction.QueryRow(ctx, `
		SELECT binding.source_binding_id::text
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
	`, cached.MaterializationID, cached.SourceObjectID, cached.AssetID, cached.LibraryID).Scan(&bindingID)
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
			sm.source_binding_id::text, sm.selection_policy_id::text,
			sm.selection_generation, sm.selection_digest
		FROM carlina.source_materializations AS sm
		JOIN carlina.source_assets AS sa
		  ON sa.source_object_id = sm.source_object_id AND sa.asset_id = sm.asset_id
		 AND sa.library_id = sm.library_id AND sa.source_binding_id = sm.source_binding_id
		JOIN carlina.source_objects AS o
		  ON o.source_object_id = sm.source_object_id AND o.source_binding_id = sa.source_binding_id
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = o.source_binding_id AND binding.library_id = o.library_id
		JOIN carlina.users AS u ON u.user_id = binding.created_by
		JOIN carlina.library_memberships AS m
		  ON m.library_id = binding.library_id AND m.user_id = binding.created_by
		JOIN carlina.libraries AS l ON l.library_id = sm.library_id
		JOIN carlina.stores AS d ON d.store_id = l.derivative_store_id
		JOIN carlina.assets AS a ON a.asset_id = sm.asset_id AND a.library_id = sm.library_id
		JOIN carlina.jobs AS j ON j.job_id = sm.materialization_job_id
		WHERE sm.materialization_id = $1::uuid AND sm.source_object_id = $2::uuid
		  AND sm.asset_id = $3::uuid AND sm.library_id = $4::uuid
		  AND sm.materialization_job_id = $5::uuid AND sm.state = 'requested'
		  AND sm.source_etag = $6 AND sm.source_byte_length = $7
		  AND sm.source_media_type = $8
		  AND sm.source_name = $9
		  AND sm.source_modified_at IS NOT DISTINCT FROM $10::timestamptz
		  AND o.name = sm.source_name
		  AND o.etag = sm.source_etag AND o.content_length = sm.source_byte_length
		  AND o.media_type = sm.source_media_type
		  AND a.state = 'active'
		  AND j.queue = 'source' AND j.kind = 'source.materialize' AND j.state = 'running'
		  AND j.lease_owner = $11 AND j.lease_token = $12::uuid
		  AND binding.source_binding_id = $13::uuid
		-- These rows are authority/store witnesses only in this statement. Keep
		-- library before membership, matching the writers that update this graph.
		FOR UPDATE OF sm, sa, o, a, j
		FOR SHARE OF l, d, u, m
	`, cached.MaterializationID, cached.SourceObjectID, cached.AssetID, cached.LibraryID,
		lease.JobID, cached.ETag, cached.Bytes, cached.MediaType, cached.Filename, cached.SourceModifiedAt,
		lease.WorkerID, lease.Token, bindingID).Scan(
		&storeID, &backendKey, &storeKind, &storeState,
		&selection.BindingID, &selection.PolicyID, &selection.Generation, &selection.Digest)
	if errors.Is(err, pgx.ErrNoRows) {
		return SourceCacheResult{}, ErrNotFound
	}
	if err != nil {
		return SourceCacheResult{}, fmt.Errorf("validate source cache attachment: %w", err)
	}
	if err := requireCurrentSourceCacheAuthority(ctx, transaction, cached, selection, cached.Publication); err != nil {
		return SourceCacheResult{}, err
	}
	if backendKey != cached.BackendKey || storeKind != "local" || storeState != "active" {
		return SourceCacheResult{}, ErrStoreMismatch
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
		IdempotencyKey: "source.inspect:" + cached.MaterializationID, MaxAttempts: 5,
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
	eventDocument, err := json.Marshal(map[string]string{
		"asset_id": result.AssetID, "library_id": result.LibraryID,
		"revision_id": result.RevisionID, "source_object_id": result.SourceObjectID,
	})
	if err != nil {
		return SourceCacheResult{}, fmt.Errorf("encode source materialization event: %w", err)
	}
	if _, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{
		Result: resultDocument,
		Events: []jobs.NewEvent{{
			Topic: "source.cached", AggregateType: "asset", AggregateID: result.AssetID,
			Payload: eventDocument, IdempotencyKey: "source.materialize:" + cached.MaterializationID,
		}},
	}); err != nil {
		return SourceCacheResult{}, err
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.asset_revisions (
			revision_id, asset_id, library_id, blob_id, revision_number,
			source_filename, source_modified_at, media_type, byte_length, sha256, inspection_job_id
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6, $7, $8, $9, $10, $11::uuid)
	`, result.RevisionID, result.AssetID, result.LibraryID, result.BlobID, revisionNumber,
		cached.Filename, cached.SourceModifiedAt, cached.MediaType, cached.Bytes, cached.SHA256, result.InspectionJobID); err != nil {
		return SourceCacheResult{}, fmt.Errorf("create source asset revision: %w", err)
	}
	if command, err := transaction.Exec(ctx, `
		UPDATE carlina.assets
		SET current_revision_id = $2::uuid, updated_at = clock_timestamp()
		WHERE asset_id = $1::uuid AND library_id = $3::uuid AND state = 'active'
	`, result.AssetID, result.RevisionID, result.LibraryID); err != nil {
		return SourceCacheResult{}, fmt.Errorf("select current source revision: %w", err)
	} else if command.RowsAffected() != 1 {
		return SourceCacheResult{}, fmt.Errorf("select current source revision: expected one asset, updated %d", command.RowsAffected())
	}
	if command, err := transaction.Exec(ctx, `
		UPDATE carlina.source_materializations
		SET state = 'cached', cache_blob_id = $2::uuid, revision_id = $3::uuid,
			inspection_job_id = $4::uuid, completed_at = clock_timestamp(),
			updated_at = clock_timestamp()
		WHERE materialization_id = $1::uuid AND materialization_job_id = $5::uuid
		  AND state = 'requested'
	`, result.MaterializationID, result.BlobID, result.RevisionID,
		result.InspectionJobID, lease.JobID); err != nil {
		return SourceCacheResult{}, fmt.Errorf("complete source materialization record: %w", err)
	} else if command.RowsAffected() != 1 {
		return SourceCacheResult{}, fmt.Errorf("complete source materialization record: expected one row, updated %d", command.RowsAffected())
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

type sourceCacheSelectionSnapshot struct {
	BindingID  string
	PolicyID   string
	Generation int64
	Digest     string
}

// requireCurrentSourceCacheAuthority is the publication fence after the cache
// transaction has locked its catalog target. The source worker opened bytes
// against an earlier snapshot; publication is allowed only if that exact
// selection snapshot still matches the live binding and the full source
// authority chain remains active. Binding, decision, and credential locks
// serialize a concurrent activation, selection update, or credential revoke
// with the rest of this transaction.
func requireCurrentSourceCacheAuthority(ctx context.Context, transaction pgx.Tx, cached CachedSource,
	selection sourceCacheSelectionSnapshot, publication SourceCachePublication,
) error {
	var found bool
	var bindingKind string
	var sourceModifiedAt *time.Time
	err := transaction.QueryRow(ctx, `
	SELECT TRUE, binding.kind, o.modified_at
		FROM carlina.source_materializations AS sm
		JOIN carlina.source_assets AS sa
		  ON sa.source_object_id = sm.source_object_id AND sa.asset_id = sm.asset_id
		 AND sa.library_id = sm.library_id AND sa.source_binding_id = sm.source_binding_id
		JOIN carlina.source_objects AS o ON o.source_object_id = sm.source_object_id
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = o.source_binding_id
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id
		 AND policy.source_binding_id = binding.source_binding_id
		JOIN carlina.source_selection_decisions AS decision
		  ON decision.source_object_id = o.source_object_id
		 AND decision.policy_id = policy.policy_id
		 AND decision.source_binding_id = binding.source_binding_id
		JOIN carlina.users AS u ON u.user_id = binding.created_by
		JOIN carlina.library_memberships AS m
		  ON m.library_id = binding.library_id AND m.user_id = binding.created_by
		LEFT JOIN carlina.source_grants AS g ON g.source_grant_id = binding.nextcloud_source_grant_id
		LEFT JOIN carlina.connector_accounts AS c ON c.connector_account_id = g.connector_account_id
		WHERE sm.materialization_id = $1::uuid AND sm.source_object_id = $2::uuid
		  AND sm.asset_id = $3::uuid AND sm.library_id = $4::uuid
		  AND sm.source_binding_id = $5::uuid AND sm.selection_policy_id = $6::uuid
		  AND sm.selection_generation = $7 AND sm.selection_digest = $8
		  AND sm.source_etag = $9 AND sm.source_byte_length = $10 AND sm.source_media_type = $11
		  AND sm.source_name = $12
		  AND sm.source_modified_at IS NOT DISTINCT FROM $13::timestamptz
		  AND binding.source_binding_id = sm.source_binding_id
		  AND policy.policy_id = sm.selection_policy_id
		  AND binding.selection_generation = sm.selection_generation
		  AND policy.definition_digest = sm.selection_digest
		  AND o.etag = sm.source_etag AND o.content_length = sm.source_byte_length
		  AND o.media_type = sm.source_media_type
		  AND o.name = sm.source_name
		  AND o.state = 'active' AND o.mutation_state = 'active' AND NOT o.is_collection
		  AND binding.state = 'active'
		  AND (binding.kind = 'nextcloud_dav' OR binding.runtime_available)
		  AND decision.action = 'include'
		  AND u.state = 'active'
		  AND m.state = 'active' AND m.role IN ('owner', 'manager', 'contributor')
		  AND (binding.kind = 'local_readonly' OR (
			binding.kind = 'nextcloud_dav' AND g.state = 'active' AND c.state = 'active'
			AND c.user_id = binding.created_by
			AND EXISTS (
				SELECT 1 FROM carlina.connector_credentials AS credential
				WHERE credential.connector_account_id = c.connector_account_id
				  AND credential.secret_kind = 'app_password' AND credential.state = 'active'
			)
		  ))
		FOR UPDATE OF sm, o, binding, decision
	`, cached.MaterializationID, cached.SourceObjectID, cached.AssetID, cached.LibraryID,
		selection.BindingID, selection.PolicyID, selection.Generation, selection.Digest,
		cached.ETag, cached.Bytes, cached.MediaType, cached.Filename, cached.SourceModifiedAt).Scan(&found, &bindingKind, &sourceModifiedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSourceAuthorityLost
	}
	if err != nil {
		return fmt.Errorf("fence source cache publication against current authority: %w", err)
	}
	// o is locked by this authoritative query. The source worker may only
	// publish a revision if the exact nullable modification witness it opened
	// still agrees with that locked source object; neither a later lookup nor a
	// response header is allowed to supply or replace this immutable snapshot.
	if !sourceversion.EqualModifiedAt(cached.SourceModifiedAt, sourceModifiedAt) {
		return ErrSourceVersionChanged
	}
	if bindingKind == "nextcloud_dav" {
		// A Nextcloud materialization has consumed remote bytes. It must carry
		// the opaque publication witness returned by that exact read; accepting
		// a zero value would silently turn an origin-gated remote publication
		// into a local one. This check happens after the durable kind fence
		// identifies the source, but before any catalog write.
		if publication == nil {
			return ErrSourceAuthorityLost
		}
		// The provider-neutral lock above cannot lock a nullable DAV join. Lock
		// the exact grant/account/active credential after the binding fence so a
		// concurrent credential revoke cannot publish a stale DAV cache result.
		var locked bool
		err := transaction.QueryRow(ctx, `
			SELECT TRUE
			FROM carlina.source_bindings AS binding
			JOIN carlina.source_grants AS source_grant
			  ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
			JOIN carlina.connector_accounts AS connector
			  ON connector.connector_account_id = source_grant.connector_account_id
			JOIN carlina.connector_credentials AS credential
			  ON credential.connector_account_id = connector.connector_account_id
			WHERE binding.source_binding_id = $1::uuid AND binding.kind = 'nextcloud_dav'
			  AND binding.state = 'active' AND source_grant.state = 'active'
			  AND connector.state = 'active' AND connector.user_id = binding.created_by
			  AND credential.secret_kind = 'app_password' AND credential.state = 'active'
			FOR UPDATE OF source_grant, connector, credential
		`, selection.BindingID).Scan(&locked)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSourceAuthorityLost
		}
		if err != nil {
			return fmt.Errorf("lock DAV source cache credential authority: %w", err)
		}
		if !locked {
			return ErrSourceAuthorityLost
		}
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
	var objectKey, digest, mediaType, state string
	var bytes int64
	if err := transaction.QueryRow(ctx, `
		SELECT blob_id::text, object_key, sha256, byte_length, media_type, state
		FROM carlina.blobs
		WHERE library_id = $1::uuid AND store_id = $2::uuid
		  AND purpose = $4 AND sha256 = $3
		FOR KEY SHARE
	`, cached.LibraryID, storeID, cached.SHA256, purpose).Scan(
		&blobID, &objectKey, &digest, &bytes, &mediaType, &state); err != nil {
		return "", fmt.Errorf("read existing source cache blob: %w", err)
	}
	if objectKey != cached.ObjectKey || digest != cached.SHA256 || bytes != cached.Bytes ||
		mediaType != cached.MediaType || state != "available" {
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
	filename, err := normalizeSourceFilename(request.Filename)
	if err != nil {
		return SourceCacheRequest{}, err
	}
	request.Filename = filename
	descriptor, err := imageformat.Resolve(request.Filename, request.MediaType)
	if err != nil {
		return SourceCacheRequest{}, err
	}
	request.MediaType = descriptor.MIME
	request.ETag = strings.TrimSpace(request.ETag)
	if len(request.ETag) < 2 || len(request.ETag) > 1024 {
		return SourceCacheRequest{}, fmt.Errorf("source cache ETag is invalid")
	}
	request.SourceModifiedAt = sourceversion.NormalizeModifiedAt(request.SourceModifiedAt)
	return request, nil
}
