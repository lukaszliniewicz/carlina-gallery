package upload

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

const (
	nextcloudUploadChunkBytes = int64(16 << 20)
	spoolHeaderBytes          = int64(4096)
)

type nextcloudPreparedIntent struct {
	UploadID          string
	LibraryID         string
	SourceBindingID   string
	SpoolToken        string
	RemoteUploadID    string
	RemoteFinalPath   string
	Transport         string
	RemoteOutcome     string
	RemoteETag        string
	RemoteFileID      string
	State             string
	Bytes             int64
	SHA256            string
	MediaType         string
	SourceObjectID    string
	MaterializationID string
	FailureCode       string
	Resume            bool
}

func (repository *Repository) createNextcloud(ctx context.Context, session identity.Session, request CreateRequest,
	content io.Reader,
) (Status, error) {
	if repository.nextcloud == nil || repository.spool == nil || content == nil {
		return Status{}, ErrUnsupported
	}
	normalized, descriptor, err := normalizeSourceRequest(request, DestinationKindNextcloudDAV)
	if err != nil {
		return Status{}, err
	}
	if normalized.ContentLength > normalized.MaximumBytes {
		return Status{}, ErrTooLarge
	}
	target, err := repository.nextcloud.ResolveNextcloudUploadTarget(ctx, session, source.UploadTargetInput{
		DestinationID: normalized.DestinationID, RelativeChild: normalized.RelativeChild, Filename: normalized.Filename,
	})
	if err != nil {
		return Status{}, mapSourceError(err)
	}
	prepared, err := database.Retry(ctx, func() (nextcloudPreparedIntent, error) {
		return repository.prepareNextcloudIntent(ctx, session, normalized, target)
	})
	if err != nil {
		return Status{}, err
	}
	object, err := repository.spool.Receive(ctx, prepared.SpoolToken, content, normalized.MaximumBytes)
	if err != nil {
		switch {
		case errors.Is(err, ErrTooLarge):
			if !prepared.Resume {
				_ = repository.markNextcloudFailed(ctx, prepared.UploadID, session, normalized.RequestID, "too_large")
			}
		}
		return Status{}, err
	}
	if object.Bytes != normalized.ContentLength {
		if prepared.Resume {
			return Status{}, ErrConflict
		}
		_ = repository.markNextcloudFailed(ctx, prepared.UploadID, session, normalized.RequestID, "length_mismatch")
		_ = repository.spool.Remove(context.Background(), prepared.SpoolToken)
		return Status{}, ErrInvalidContent
	}
	file, err := repository.spool.Open(ctx, object)
	if err != nil {
		return Status{}, err
	}
	header, readErr := io.ReadAll(io.LimitReader(file, spoolHeaderBytes))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil {
		return Status{}, ErrSpoolUnavailable
	}
	if err := imageformat.ValidateHeader(descriptor.Format, header); err != nil {
		_ = repository.markNextcloudFailed(ctx, prepared.UploadID, session, normalized.RequestID, "invalid_content")
		_ = repository.spool.Remove(context.Background(), prepared.SpoolToken)
		return Status{}, ErrInvalidContent
	}
	status, err := database.Retry(ctx, func() (status Status, err error) {
		prepared, status, err = repository.recordNextcloudStage(ctx, session, normalized, prepared, object)
		return status, err
	})
	if err != nil {
		return Status{}, err
	}
	if status.State == StateReady {
		_ = repository.spool.Remove(context.Background(), prepared.SpoolToken)
		return status, nil
	}

	var verified source.VerifiedNextcloudUploadObject
	if prepared.RemoteOutcome == "verified" {
		verified = source.VerifiedNextcloudUploadObject{
			Path: prepared.RemoteFinalPath, FileID: prepared.RemoteFileID, ETag: prepared.RemoteETag,
			Bytes: prepared.Bytes, MediaType: prepared.MediaType,
		}
	} else {
		file, err = repository.spool.Open(ctx, object)
		if err != nil {
			return Status{}, err
		}
		publish := source.NextcloudUploadPublishRequest{
			Resume: prepared.Resume, Content: file, Bytes: object.Bytes,
			MediaType: normalized.DeclaredMedia, SHA256: object.SHA256,
		}
		switch prepared.Transport {
		case "ordinary":
			stagingName, err := nextcloud.DAVUploadStagingName(target.FinalPath, prepared.RemoteUploadID, descriptor.Suffix)
			if err != nil {
				_ = file.Close()
				return Status{}, ErrConflict
			}
			publish.Mode = source.NextcloudUploadPublishOrdinary
			publish.StagingName = stagingName
			publish.StagingSuffix = descriptor.Suffix
		case "chunked_v2":
			publish.Mode = source.NextcloudUploadPublishChunkedV2
			publish.UploadID = prepared.RemoteUploadID
			publish.ChunkBytes = nextcloudUploadChunkBytes
		default:
			_ = file.Close()
			return Status{}, ErrConflict
		}
		verified, err = repository.nextcloud.PublishNextcloudUpload(ctx, session, target, publish)
		closeErr = file.Close()
		if closeErr != nil && err == nil {
			err = ErrSpoolUnavailable
		}
		if err != nil {
			return repository.handleNextcloudPublishError(ctx, session, normalized, prepared, verified, err)
		}
		prepared, status, err = repository.recordNextcloudVerified(ctx, session, normalized, prepared, verified)
		if err != nil {
			return Status{}, err
		}
	}

	reconciled, err := repository.nextcloud.ReconcileUploadedNextcloudObject(ctx, session, target, verified,
		normalized.RequestID)
	if errors.Is(err, source.ErrChanged) && reconciled.Publication.Valid() {
		// The file is gone, so trying again would not help.
		verified.Publication = reconciled.Publication
		return repository.handleNextcloudPublishError(ctx, session, normalized, prepared, verified, err)
	}
	if err != nil {
		// There is no background reconciler for a remote object that has not yet
		// been linked to a source materialization. Surface transient failure so
		// the browser retains its idempotency key and offers a safe retry instead
		// of polling a state that cannot advance on its own.
		return status, mapSourceError(err)
	}
	status, err = repository.recordReconciliation(ctx, session, normalized, prepared.UploadID, prepared.LibraryID, reconciled)
	if err != nil {
		return Status{}, err
	}
	if err := repository.spool.Remove(context.Background(), prepared.SpoolToken); err != nil {
		// The durable remote/source facts are authoritative. A leftover exact
		// spool is bounded cleanup work, not grounds to replay publication.
		return status, nil
	}
	return status, nil
}

// normalizeSourceRequest checks a request to put a file into a folder of a source.
func normalizeSourceRequest(request CreateRequest, kind string) (CreateRequest, imageformat.Descriptor, error) {
	request.DestinationID = strings.ToLower(strings.TrimSpace(request.DestinationID))
	if !strings.HasPrefix(request.DestinationID, kind+":") {
		return CreateRequest{}, imageformat.Descriptor{}, ErrInvalidInput
	}
	if _, err := normalizeUUID(strings.TrimPrefix(request.DestinationID, kind+":")); err != nil {
		return CreateRequest{}, imageformat.Descriptor{}, ErrInvalidInput
	}
	filename, err := normalizeFilename(request.Filename)
	if err != nil {
		return CreateRequest{}, imageformat.Descriptor{}, err
	}
	request.Filename = filename
	// A folder on a disk is what its name is, in whatever form of Unicode.
	if kind == DestinationKindNextcloudDAV {
		if request.RelativeChild, err = normalizeRelativeChild(request.RelativeChild); err != nil {
			return CreateRequest{}, imageformat.Descriptor{}, err
		}
	}
	descriptor, err := imageformat.Resolve(request.Filename, request.DeclaredMedia)
	if err != nil {
		return CreateRequest{}, imageformat.Descriptor{}, ErrInvalidInput
	}
	request.DeclaredMedia = descriptor.MIME
	request.IdempotencyKey = strings.TrimSpace(request.IdempotencyKey)
	request.RequestID = strings.TrimSpace(request.RequestID)
	if request.IdempotencyKey == "" || len(request.IdempotencyKey) > maximumIdempotency ||
		!utf8.ValidString(request.IdempotencyKey) || strings.IndexFunc(request.IdempotencyKey, unicode.IsControl) >= 0 ||
		request.ContentLength < 1 || request.RequestID != strings.TrimSpace(request.RequestID) ||
		len(request.RequestID) > maximumRequestID || !utf8.ValidString(request.RequestID) ||
		strings.IndexFunc(request.RequestID, unicode.IsControl) >= 0 {
		return CreateRequest{}, imageformat.Descriptor{}, ErrInvalidInput
	}
	return request, descriptor, nil
}

func (repository *Repository) prepareNextcloudIntent(ctx context.Context, session identity.Session,
	request CreateRequest, target source.UploadTarget,
) (nextcloudPreparedIntent, error) {
	spoolToken, err := NewSpoolToken()
	if err != nil {
		return nextcloudPreparedIntent{}, err
	}
	remoteUploadID, err := NewSpoolToken()
	if err != nil {
		return nextcloudPreparedIntent{}, err
	}
	transport := "ordinary"
	if request.ContentLength >= repository.chunkThreshold {
		transport = "chunked_v2"
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return nextcloudPreparedIntent{}, fmt.Errorf("begin Nextcloud upload intent: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.requireCurrentSession(ctx, transaction, session, true); err != nil {
		return nextcloudPreparedIntent{}, err
	}
	if err := requireNextcloudFolder(ctx, transaction, session.User.ID, target.SourceBindingID); err != nil {
		return nextcloudPreparedIntent{}, err
	}
	membershipRevision, err := requireWriteMembership(ctx, transaction, session.User.ID, target.LibraryID)
	if err != nil {
		return nextcloudPreparedIntent{}, err
	}
	if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, $2))`,
		session.User.ID+":"+request.IdempotencyKey, intentAdvisorySeed); err != nil {
		return nextcloudPreparedIntent{}, fmt.Errorf("lock Nextcloud upload intent: %w", err)
	}
	prepared, found, err := queryNextcloudPrepared(transaction.QueryRow(ctx, `
		SELECT upload_id::text, library_id::text, source_binding_id::text, spool_token,
			remote_upload_id, remote_final_path, remote_transport, remote_outcome,
			COALESCE(remote_etag, ''), COALESCE(remote_file_id, ''), state,
			COALESCE(byte_length, 0), COALESCE(sha256, ''), COALESCE(detected_media_type, ''),
			COALESCE(source_object_id::text, ''), COALESCE(materialization_id::text, ''),
			COALESCE(failure_code, ''), destination_id, relative_child, filename, declared_media_type
		FROM carlina.upload_intents
		WHERE actor_user_id = $1::uuid AND idempotency_key = $2
		FOR UPDATE`, session.User.ID, request.IdempotencyKey), request, target)
	if err != nil {
		return nextcloudPreparedIntent{}, err
	}
	if !found {
		err = transaction.QueryRow(ctx, `
			INSERT INTO carlina.upload_intents (
				actor_user_id, actor_session_id, library_id, membership_revision,
				destination_kind, destination_id, source_binding_id, relative_child, filename,
				declared_media_type, idempotency_key, initial_request_id,
				remote_transport, spool_token, remote_upload_id, remote_final_path, remote_outcome
			)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4, 'nextcloud_dav', $5, $6::uuid, $7, $8,
				$9, $10, NULLIF($11, ''), $12, $13, $14, $15, 'pending')
			RETURNING upload_id::text`, session.User.ID, session.ID, target.LibraryID, membershipRevision,
			request.DestinationID, target.SourceBindingID, request.RelativeChild, request.Filename,
			request.DeclaredMedia, request.IdempotencyKey, request.RequestID, transport, spoolToken,
			remoteUploadID, target.FinalPath).Scan(&prepared.UploadID)
		if err != nil {
			return nextcloudPreparedIntent{}, fmt.Errorf("create Nextcloud upload intent: %w", err)
		}
		prepared.LibraryID, prepared.SourceBindingID = target.LibraryID, target.SourceBindingID
		prepared.SpoolToken, prepared.RemoteUploadID = spoolToken, remoteUploadID
		prepared.RemoteFinalPath, prepared.Transport = target.FinalPath, transport
		prepared.RemoteOutcome, prepared.State = "pending", StateReceiving
		if err := insertAudit(ctx, transaction, session, target.LibraryID, "upload.intent_accepted", prepared.UploadID,
			request.RequestID, map[string]any{"destination_kind": DestinationKindNextcloudDAV,
				"membership_revision": membershipRevision, "transport": transport}); err != nil {
			return nextcloudPreparedIntent{}, err
		}
	} else if prepared.State == StateFailed && prepared.FailureCode != failureExpired {
		return nextcloudPreparedIntent{}, storedFailure(prepared.FailureCode)
	} else if prepared.State == StateConflict || prepared.State == StateCancelled {
		return nextcloudPreparedIntent{}, ErrConflict
	} else {
		prepared.Resume = true
		if err := goOn(ctx, transaction, prepared.UploadID); err != nil {
			return nextcloudPreparedIntent{}, err
		}
		if err := insertAudit(ctx, transaction, session, target.LibraryID, "upload.intent_replayed",
			prepared.UploadID, request.RequestID, map[string]any{
				"destination_kind": DestinationKindNextcloudDAV, "membership_revision": membershipRevision,
			}); err != nil {
			return nextcloudPreparedIntent{}, err
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return nextcloudPreparedIntent{}, fmt.Errorf("commit Nextcloud upload intent: %w", err)
	}
	return prepared, nil
}

// requireNextcloudFolder makes sure that the library still has the folder, and the person
// their account, until the end of the transaction. The locks have the same order as where
// package source resolves the target.
func requireNextcloudFolder(ctx context.Context, transaction pgx.Tx, userID, sourceID string) error {
	var there bool
	err := transaction.QueryRow(ctx, `
		SELECT TRUE FROM carlina.source_bindings AS binding
		JOIN carlina.source_grants AS source_grant ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
		JOIN carlina.connector_accounts AS connector ON connector.connector_account_id = source_grant.connector_account_id
		WHERE binding.source_binding_id = $1::uuid AND binding.state = 'active'
		  AND source_grant.state = 'active' AND source_grant.grant_revision = binding.authority_revision
		  AND connector.user_id = $2::uuid AND connector.state = 'active'
		FOR SHARE OF binding, source_grant, connector`, sourceID, userID).Scan(&there)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrForbidden
	}
	if err != nil {
		return fmt.Errorf("check the folder of a Nextcloud upload: %w", err)
	}
	return nil
}

func queryNextcloudPrepared(row pgx.Row, request CreateRequest,
	target source.UploadTarget,
) (nextcloudPreparedIntent, bool, error) {
	var prepared nextcloudPreparedIntent
	var destinationID, relativeChild, filename, declaredMedia string
	err := row.Scan(&prepared.UploadID, &prepared.LibraryID, &prepared.SourceBindingID, &prepared.SpoolToken,
		&prepared.RemoteUploadID, &prepared.RemoteFinalPath, &prepared.Transport, &prepared.RemoteOutcome,
		&prepared.RemoteETag, &prepared.RemoteFileID, &prepared.State, &prepared.Bytes, &prepared.SHA256,
		&prepared.MediaType, &prepared.SourceObjectID, &prepared.MaterializationID,
		&prepared.FailureCode, &destinationID, &relativeChild, &filename, &declaredMedia)
	if errors.Is(err, pgx.ErrNoRows) {
		return nextcloudPreparedIntent{}, false, nil
	}
	if err != nil {
		return nextcloudPreparedIntent{}, false, fmt.Errorf("load Nextcloud upload intent: %w", err)
	}
	if prepared.LibraryID != target.LibraryID || prepared.SourceBindingID != target.SourceBindingID ||
		prepared.RemoteFinalPath != target.FinalPath || destinationID != request.DestinationID ||
		relativeChild != request.RelativeChild || filename != request.Filename || declaredMedia != request.DeclaredMedia {
		return nextcloudPreparedIntent{}, false, ErrConflict
	}
	return prepared, true, nil
}

func (repository *Repository) recordNextcloudStage(ctx context.Context, session identity.Session, request CreateRequest,
	prepared nextcloudPreparedIntent, object SpoolObject,
) (nextcloudPreparedIntent, Status, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return prepared, Status{}, fmt.Errorf("begin Nextcloud upload stage record: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.requireCurrentSession(ctx, transaction, session, true); err != nil {
		return prepared, Status{}, err
	}
	status, err := scanStatus(transaction.QueryRow(ctx, `
		UPDATE carlina.upload_intents
		SET state = CASE WHEN state = 'receiving' THEN 'publishing' ELSE state END,
			byte_length = COALESCE(byte_length, $2), sha256 = COALESCE(sha256, $3),
			detected_media_type = COALESCE(detected_media_type, $4), updated_at = clock_timestamp()
		WHERE upload_id = $1::uuid AND actor_user_id = $5::uuid AND destination_kind = 'nextcloud_dav'
		  AND spool_token = $6 AND remote_upload_id = $7 AND remote_final_path = $8
		  AND state NOT IN ('failed', 'conflict', 'cancelled')
		  AND (byte_length IS NULL OR byte_length = $2)
		  AND (sha256 IS NULL OR sha256 = $3)
		  AND (detected_media_type IS NULL OR detected_media_type = $4)
		RETURNING upload_id::text, state, COALESCE(job_id::text, ''), COALESCE(asset_id::text, ''),
			COALESCE(revision_id::text, ''), COALESCE(byte_length, 0),
			COALESCE(detected_media_type, ''), filename, created_at, updated_at`,
		prepared.UploadID, object.Bytes, object.SHA256, request.DeclaredMedia, session.User.ID,
		prepared.SpoolToken, prepared.RemoteUploadID, prepared.RemoteFinalPath))
	if errors.Is(err, pgx.ErrNoRows) {
		return prepared, Status{}, ErrConflict
	}
	if err != nil {
		return prepared, Status{}, fmt.Errorf("record Nextcloud upload stage: %w", err)
	}
	prepared.Bytes, prepared.SHA256, prepared.MediaType, prepared.State = object.Bytes, object.SHA256,
		request.DeclaredMedia, status.State
	if err := transaction.Commit(ctx); err != nil {
		return prepared, Status{}, fmt.Errorf("commit Nextcloud upload stage: %w", err)
	}
	return prepared, status, nil
}

func (repository *Repository) recordNextcloudVerified(ctx context.Context, session identity.Session,
	request CreateRequest, prepared nextcloudPreparedIntent, verified source.VerifiedNextcloudUploadObject,
) (nextcloudPreparedIntent, Status, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return prepared, Status{}, fmt.Errorf("begin Nextcloud verification record: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	// What Nextcloud answered may only be stored while its server is still the
	// saved one. A change of the server takes its locks in the same order, so
	// this comes before every other lock.
	if !verified.Publication.Valid() {
		return prepared, Status{}, ErrFailed
	}
	if err := verified.Publication.Publish(ctx, transaction); err != nil {
		return prepared, Status{}, failed(err)
	}
	status, err := scanStatus(transaction.QueryRow(ctx, `
		UPDATE carlina.upload_intents
		SET remote_outcome = 'verified', remote_etag = $2, remote_file_id = NULLIF($3, ''),
			state = 'reconciling', updated_at = clock_timestamp()
		WHERE upload_id = $1::uuid AND actor_user_id = $4::uuid
		  AND destination_kind = 'nextcloud_dav' AND remote_final_path = $5
		  AND byte_length = $6 AND detected_media_type = $7
		  AND state IN ('publishing', 'reconciling')
		  AND (remote_outcome = 'pending' OR (remote_outcome = 'verified' AND remote_etag = $2
			AND COALESCE(remote_file_id, '') = $3))
		RETURNING upload_id::text, state, COALESCE(job_id::text, ''), COALESCE(asset_id::text, ''),
			COALESCE(revision_id::text, ''), COALESCE(byte_length, 0),
			COALESCE(detected_media_type, ''), filename, created_at, updated_at`, prepared.UploadID,
		verified.ETag, verified.FileID, session.User.ID, verified.Path, verified.Bytes, verified.MediaType))
	if errors.Is(err, pgx.ErrNoRows) {
		return prepared, Status{}, ErrConflict
	}
	if err != nil {
		return prepared, Status{}, fmt.Errorf("record verified Nextcloud upload: %w", err)
	}
	prepared.RemoteOutcome, prepared.RemoteETag, prepared.RemoteFileID = "verified", verified.ETag, verified.FileID
	prepared.State = StateReconciling
	if err := insertAudit(ctx, transaction, session, prepared.LibraryID, "upload.remote_verified", prepared.UploadID,
		request.RequestID, map[string]any{"transport": prepared.Transport, "byte_length": verified.Bytes}); err != nil {
		return prepared, Status{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return prepared, Status{}, fmt.Errorf("commit verified Nextcloud upload: %w", err)
	}
	return prepared, status, nil
}

// recordReconciliation connects an upload with the file and the import that it has
// become. What becomes of the import later is written down by triggers. They do not know
// the upload before, so the import counts as it is now: it can be over already.
//
// Nobody has to have the right to upload here. The file is in its folder and was recorded
// for somebody who had it, and this only says what has become of it.
func (repository *Repository) recordReconciliation(ctx context.Context, session identity.Session,
	request CreateRequest, uploadID, libraryID string, result source.UploadReconcileResult,
) (Status, error) {
	materialization := result.Materialization
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Status{}, fmt.Errorf("begin the record of an upload: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	// Whoever ends the import or the inspection waits, and then finds the upload.
	var imported, assetID, revisionID, jobID string
	err = transaction.QueryRow(ctx, `
		SELECT state, asset_id::text, COALESCE(revision_id::text, ''), COALESCE(inspection_job_id::text, '')
		FROM carlina.source_materializations WHERE materialization_id = $1::uuid FOR SHARE`, materialization.ID).Scan(
		&imported, &assetID, &revisionID, &jobID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, ErrConflict
	}
	if err != nil {
		return Status{}, fmt.Errorf("read the import of an upload: %w", err)
	}
	state, failure := StateReconciling, ""
	switch imported {
	case "cached":
		var inspected string
		if err := transaction.QueryRow(ctx, `
			SELECT state FROM carlina.asset_revisions WHERE revision_id = $1::uuid FOR SHARE`, revisionID).Scan(&inspected); err != nil {
			return Status{}, fmt.Errorf("read the photo of an upload: %w", err)
		}
		switch inspected {
		case "ready":
			state = StateReady
		case "failed":
			state, failure = StateFailed, "inspection_failed"
		default:
			state = StateInspecting
		}
	case "failed":
		state, failure = StateFailed, "source_materialization_failed"
		assetID, revisionID, jobID = "", "", ""
	default:
		assetID, revisionID, jobID = "", "", ""
	}
	status, err := scanStatus(transaction.QueryRow(ctx, `
		UPDATE carlina.upload_intents
		SET source_object_id = $2::uuid, materialization_id = $3::uuid, state = $4,
			asset_id = NULLIF($5, '')::uuid, revision_id = NULLIF($6, '')::uuid,
			job_id = NULLIF($7, '')::uuid, failure_code = NULLIF($8, ''),
			completed_at = CASE WHEN $4 IN ('ready', 'failed') THEN clock_timestamp() ELSE NULL END,
			updated_at = clock_timestamp()
		WHERE upload_id = $1::uuid AND actor_user_id = $9::uuid
		  AND remote_outcome = 'verified'
		  AND state IN ('reconciling', 'inspecting')
		  AND (source_object_id IS NULL OR source_object_id = $2::uuid)
		  AND (materialization_id IS NULL OR materialization_id = $3::uuid)
		RETURNING upload_id::text, state, COALESCE(job_id::text, ''), COALESCE(asset_id::text, ''),
			COALESCE(revision_id::text, ''), COALESCE(byte_length, 0),
			COALESCE(detected_media_type, ''), filename, created_at, updated_at`,
		uploadID, result.SourceObjectID, materialization.ID, state, assetID, revisionID, jobID,
		failure, session.User.ID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, ErrConflict
	}
	if err != nil {
		return Status{}, fmt.Errorf("record the file of an upload: %w", err)
	}
	if err := insertAudit(ctx, transaction, session, libraryID, "upload.source_reconciled", uploadID,
		request.RequestID, map[string]any{"materialization_id": materialization.ID}); err != nil {
		return Status{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Status{}, fmt.Errorf("commit the file of an upload: %w", err)
	}
	return status, nil
}

func (repository *Repository) handleNextcloudPublishError(ctx context.Context, session identity.Session,
	request CreateRequest, prepared nextcloudPreparedIntent, verified source.VerifiedNextcloudUploadObject,
	publishErr error,
) (Status, error) {
	if failureCode, conflict := nextcloudUploadConflictFailureCode(publishErr); conflict {
		// A terminal conflict is durable remote truth. It is admissible only
		// after the source has crossed its exact binding and returned the
		// matching publication capability. Pre-remote/read-only/ambiguous
		// failures retain the publishing intent for a safe retry.
		if !verified.Publication.Valid() {
			status, err := repository.Get(ctx, session, prepared.UploadID)
			if err != nil {
				return Status{}, failed(err)
			}
			return status, ErrConflict
		}
		status, err := repository.markNextcloudConflict(ctx, prepared.UploadID, session, request.RequestID, failureCode,
			verified.Publication)
		if err != nil {
			return Status{}, err
		}
		_ = repository.spool.Remove(context.Background(), prepared.SpoolToken)
		return status, ErrConflict
	}
	if errors.Is(publishErr, nextcloud.ErrDAVUploadPending) || errors.Is(publishErr, nextcloud.ErrDAVUnavailable) ||
		errors.Is(publishErr, nextcloud.ErrDAVCleanupAmbiguous) || errors.Is(publishErr, context.Canceled) ||
		errors.Is(publishErr, context.DeadlineExceeded) {
		if ctx.Err() != nil {
			return Status{}, ctx.Err()
		}
		status, err := repository.Get(ctx, session, prepared.UploadID)
		if err != nil {
			return Status{}, failed(err)
		}
		// Publication ambiguity is durable and recoverable only when the client
		// repeats this exact idempotent POST. Do not acknowledge it as accepted,
		// because a status poll alone cannot drive remote reconciliation.
		return status, failed(publishErr)
	}
	if errors.Is(publishErr, nextcloud.ErrUnauthorized) || errors.Is(publishErr, nextcloud.ErrDAVForbidden) {
		return Status{}, ErrForbidden
	}
	return Status{}, mapSourceError(publishErr)
}

func (repository *Repository) markNextcloudConflict(ctx context.Context, uploadID string, session identity.Session,
	requestID, failureCode string, publication source.NextcloudPublication,
) (Status, error) {
	return repository.markNextcloudTerminal(ctx, uploadID, session, requestID, StateConflict, "", failureCode, &publication)
}

func (repository *Repository) markNextcloudFailed(ctx context.Context, uploadID string, session identity.Session,
	requestID, failure string,
) error {
	_, err := repository.markNextcloudTerminal(ctx, uploadID, session, requestID, StateFailed, failure, failure, nil)
	return err
}

func (repository *Repository) markNextcloudTerminal(ctx context.Context, uploadID string, session identity.Session,
	requestID, state, storedFailure, auditFailure string, publication *source.NextcloudPublication,
) (Status, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Status{}, fmt.Errorf("begin terminal Nextcloud upload record: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if state == StateConflict {
		if publication == nil || !publication.Valid() {
			return Status{}, ErrFailed
		}
		// This has to come before every other lock, as in recordNextcloudVerified.
		if err := publication.Publish(ctx, transaction); err != nil {
			return Status{}, failed(err)
		}
	}
	if err := repository.requireCurrentSession(ctx, transaction, session, true); err != nil {
		return Status{}, err
	}
	var libraryID string
	err = transaction.QueryRow(ctx, `
		SELECT library_id::text FROM carlina.upload_intents WHERE upload_id = $1::uuid AND actor_user_id = $2::uuid`,
		uploadID, session.User.ID).Scan(&libraryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, ErrConflict
	}
	if err != nil {
		return Status{}, fmt.Errorf("read the library of an upload: %w", err)
	}
	if _, err := requireWriteMembership(ctx, transaction, session.User.ID, libraryID); err != nil {
		return Status{}, err
	}
	var status Status
	err = transaction.QueryRow(ctx, `
		UPDATE carlina.upload_intents
		SET state = $2, failure_code = NULLIF($3, ''), completed_at = clock_timestamp(),
			remote_outcome = CASE WHEN $2 = 'conflict' THEN 'conflict' ELSE remote_outcome END,
			remote_etag = CASE WHEN $2 = 'conflict' THEN NULL ELSE remote_etag END,
			remote_file_id = CASE WHEN $2 = 'conflict' THEN NULL ELSE remote_file_id END,
			source_object_id = CASE WHEN $2 = 'conflict' THEN NULL ELSE source_object_id END,
			materialization_id = CASE WHEN $2 = 'conflict' THEN NULL ELSE materialization_id END,
			updated_at = clock_timestamp()
		WHERE upload_id = $1::uuid AND actor_user_id = $4::uuid
		  AND destination_kind = 'nextcloud_dav' AND state IN ('receiving', 'publishing', 'reconciling')
		RETURNING upload_id::text, state, COALESCE(job_id::text, ''), COALESCE(asset_id::text, ''),
			COALESCE(revision_id::text, ''), COALESCE(byte_length, 0),
			COALESCE(detected_media_type, ''), filename, created_at, updated_at`,
		uploadID, state, storedFailure, session.User.ID).Scan(&status.UploadID, &status.State, &status.JobID,
		&status.AssetID, &status.RevisionID, &status.Bytes, &status.MediaType, &status.Filename,
		&status.CreatedAt, &status.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, ErrConflict
	}
	if err != nil {
		return Status{}, fmt.Errorf("record terminal Nextcloud upload: %w", err)
	}
	eventType := "upload.intent_failed"
	if state == StateConflict {
		eventType = "upload.intent_conflicted"
	} else if state == StateCancelled {
		eventType = "upload.intent_cancelled"
	}
	if err := insertAudit(ctx, transaction, session, libraryID, eventType, uploadID, requestID,
		map[string]any{"failure_code": auditFailure}); err != nil {
		return Status{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Status{}, fmt.Errorf("commit terminal Nextcloud upload: %w", err)
	}
	return status, nil
}

func mapSourceError(err error) error {
	var folder *source.CannotChange
	switch {
	case errors.As(err, &folder):
		return err
	case errors.Is(err, source.ErrInvalidInput):
		return ErrInvalidInput
	case errors.Is(err, source.ErrForbidden), errors.Is(err, source.ErrNotFound):
		return ErrForbidden
	case errors.Is(err, source.ErrConflict), errors.Is(err, source.ErrChanged):
		return ErrConflict
	case errors.Is(err, source.ErrTooLarge):
		return ErrTooLarge
	default:
		return failed(err)
	}
}
