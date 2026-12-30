package upload

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

// folderUpload is an upload into a folder on this server that the gallery may change.
type folderUpload struct {
	id     string
	target source.UploadTarget
	part   string
	// again: there was an earlier request. earlier is the part of that one.
	again   bool
	earlier string
	// What has been stored about the file, if it was there already.
	outcome, etag, sha256 string
	// imported: the gallery has the file, and what becomes of it is up to the import.
	imported bool
}

func partName(token string) string { return ".carlina-upload-" + token + ".part" }

// createInFolder writes a file into the folder where it is to stay, as a part that
// scans and Nextcloud leave alone. It gets its name when all of it is there and what it
// is has been stored. So if the gallery stops at any moment and the browser sends the
// file again, the upload goes on, and there is one file.
func (repository *Repository) createInFolder(ctx context.Context, session identity.Session, request CreateRequest, content io.Reader) (Status, error) {
	if repository.folders == nil {
		return Status{}, ErrForbidden
	}
	request, format, err := normalizeSourceRequest(request, DestinationKindLocalFolder)
	if err != nil {
		return Status{}, err
	}
	if request.ContentLength > request.MaximumBytes {
		return Status{}, ErrTooLarge
	}
	target, err := repository.folders.ResolveFolderUpload(ctx, session, source.UploadTargetInput{
		DestinationID: request.DestinationID, RelativeChild: request.RelativeChild, Filename: request.Filename})
	if err != nil {
		return Status{}, mapSourceError(err)
	}
	upload, err := repository.beginFolderUpload(ctx, session, request, target)
	if err != nil {
		return Status{}, err
	}
	arrived := upload.outcome == "verified"
	if !arrived && upload.etag != "" {
		if arrived, err = repository.folders.HasUpload(ctx, target, upload.etag); err != nil {
			return Status{}, mapSourceError(err)
		}
	}
	if arrived {
		err = upload.compare(content, request)
	} else {
		err = repository.writeIntoFolder(ctx, session, request, format, &upload, content)
	}
	if err != nil {
		return Status{}, err
	}
	if upload.imported {
		return repository.Get(ctx, session, upload.id)
	}
	if _, err := repository.pool.Exec(ctx, `
		UPDATE carlina.upload_intents SET remote_outcome = 'verified', state = 'reconciling', updated_at = clock_timestamp()
		WHERE upload_id = $1::uuid AND remote_outcome = 'pending' AND remote_etag = $2`, upload.id, upload.etag); err != nil {
		return Status{}, fmt.Errorf("record that a file is in its folder: %w", err)
	}
	recorded, err := repository.folders.RecordFolderUpload(ctx, session, target, upload.etag, request.RequestID)
	if errors.Is(err, source.ErrChanged) || errors.Is(err, source.ErrConflict) {
		return Status{}, repository.endFolderUpload(ctx, session, request, upload, StateConflict, "changed", ErrConflict)
	}
	if err != nil {
		return Status{}, mapSourceError(err)
	}
	if err := repository.recordReconciliation(ctx, session, request, upload.id, target.LibraryID, recorded); err != nil {
		return Status{}, err
	}
	return repository.Get(ctx, session, upload.id)
}

// beginFolderUpload gives each request a part of its own. That of an earlier one is
// deleted before its name is forgotten: if the folder is not there just now, somebody can
// still delete it later.
func (repository *Repository) beginFolderUpload(ctx context.Context, session identity.Session, request CreateRequest,
	target source.UploadTarget,
) (folderUpload, error) {
	for {
		upload, err := database.Retry(ctx, func() (folderUpload, error) {
			return repository.prepareFolderUpload(ctx, session, request, target)
		})
		if err != nil || !upload.again {
			return upload, err
		}
		if upload.earlier != "" {
			// The earlier request can still be at work. Without its part it cannot come
			// to an end any more, unless the file has got its name just now.
			if err := repository.folders.RemovePart(ctx, target.SourceBindingID, target.FinalPath, partName(upload.earlier)); err != nil {
				return folderUpload{}, mapSourceError(err)
			}
		}
		err = pgx.BeginFunc(ctx, repository.pool, func(tx pgx.Tx) error {
			if err := repository.mayPutThere(ctx, tx, session, target); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `
				UPDATE carlina.upload_intents SET spool_token = $2
				WHERE upload_id = $1::uuid AND spool_token IS NOT DISTINCT FROM NULLIF($3, '')
				RETURNING COALESCE(remote_outcome, ''), COALESCE(remote_etag, ''), COALESCE(sha256, ''), materialization_id IS NOT NULL`,
				upload.id, upload.part, upload.earlier).Scan(&upload.outcome, &upload.etag, &upload.sha256, &upload.imported)
		})
		if errors.Is(err, pgx.ErrNoRows) {
			continue // One more request has come in between, and has a part as well.
		}
		if err != nil {
			return folderUpload{}, fmt.Errorf("go on with an upload: %w", err)
		}
		return upload, nil
	}
}

// mayPutThere checks the session, the library and the folder of an upload, and holds them
// until the end of the transaction.
func (repository *Repository) mayPutThere(ctx context.Context, tx pgx.Tx, session identity.Session, target source.UploadTarget) error {
	if err := repository.requireCurrentSession(ctx, tx, session, true); err != nil {
		return err
	}
	if _, err := requireWriteMembership(ctx, tx, session.User.ID, target.LibraryID); err != nil {
		return err
	}
	var mayChange bool
	if err := tx.QueryRow(ctx, `
		SELECT source.may_change AND `+source.ReadableSourceSQL+` FROM carlina.source_bindings AS source
		WHERE source.source_binding_id = $1::uuid FOR SHARE OF source`, target.SourceBindingID).Scan(&mayChange); err != nil {
		return fmt.Errorf("check the folder of an upload: %w", err)
	}
	if !mayChange {
		return ErrForbidden
	}
	return nil
}

// prepareFolderUpload stores an upload, or finds the one that the browser goes on with.
func (repository *Repository) prepareFolderUpload(ctx context.Context, session identity.Session, request CreateRequest,
	target source.UploadTarget,
) (folderUpload, error) {
	token, err := NewSpoolToken()
	if err != nil {
		return folderUpload{}, err
	}
	upload := folderUpload{target: target, part: token}
	err = pgx.BeginFunc(ctx, repository.pool, func(tx pgx.Tx) error {
		if err := repository.requireCurrentSession(ctx, tx, session, true); err != nil {
			return err
		}
		membershipRevision, err := requireWriteMembership(ctx, tx, session.User.ID, target.LibraryID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, $2))`,
			session.User.ID+":"+request.IdempotencyKey, intentAdvisorySeed); err != nil {
			return fmt.Errorf("lock an upload: %w", err)
		}
		var same bool
		var state, failure, earlier string
		err = tx.QueryRow(ctx, `
			SELECT upload_id::text, state, COALESCE(failure_code, ''), COALESCE(spool_token, ''),
				(destination_id, relative_child, filename, declared_media_type, remote_final_path) IS NOT DISTINCT FROM ($3, $4, $5, $6, $7)
			FROM carlina.upload_intents WHERE actor_user_id = $1::uuid AND idempotency_key = $2 FOR UPDATE`,
			session.User.ID, request.IdempotencyKey, request.DestinationID, request.RelativeChild, request.Filename, request.DeclaredMedia,
			target.FinalPath).Scan(&upload.id, &state, &failure, &earlier, &same)
		event := "upload.intent_replayed"
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			event = "upload.intent_accepted"
			if err := tx.QueryRow(ctx, `
				INSERT INTO carlina.upload_intents (
					actor_user_id, actor_session_id, library_id, membership_revision, destination_kind, destination_id, source_binding_id,
					relative_child, filename, declared_media_type, idempotency_key, initial_request_id, spool_token, remote_final_path, remote_outcome)
				VALUES ($1::uuid, $2::uuid, $3::uuid, $4, 'local_folder', $5, $6::uuid, $7, $8, $9, $10, NULLIF($11, ''), $12, $13, 'pending')
				RETURNING upload_id::text`, session.User.ID, session.ID, target.LibraryID, membershipRevision, request.DestinationID,
				target.SourceBindingID, request.RelativeChild, request.Filename, request.DeclaredMedia, request.IdempotencyKey, request.RequestID,
				token, target.FinalPath).Scan(&upload.id); err != nil {
				return fmt.Errorf("store an upload: %w", err)
			}
		case err != nil:
			return fmt.Errorf("read an upload: %w", err)
		case !same || state == StateConflict || state == StateCancelled:
			return ErrConflict
		case state == StateFailed && failure != failureExpired:
			return storedFailure(failure)
		default:
			upload.again, upload.earlier = true, earlier
			if err := goOn(ctx, tx, upload.id); err != nil {
				return err
			}
		}
		return insertAudit(ctx, tx, session, target.LibraryID, event, upload.id, request.RequestID,
			map[string]any{"destination_kind": DestinationKindLocalFolder, "membership_revision": membershipRevision})
	})
	return upload, err
}

// compare makes sure that a browser that sends a file again sends the same one.
func (upload folderUpload) compare(content io.Reader, request CreateRequest) error {
	hash := sha256.New()
	if _, err := io.Copy(hash, io.LimitReader(content, request.MaximumBytes+1)); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != upload.sha256 {
		return ErrConflict
	}
	return nil
}

func (repository *Repository) writeIntoFolder(ctx context.Context, session identity.Session, request CreateRequest,
	format imageformat.Descriptor, upload *folderUpload, content io.Reader,
) error {
	header := make([]byte, spoolHeaderBytes)
	read, err := io.ReadFull(content, header)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return err
	}
	header = header[:read]
	if imageformat.ValidateHeader(format.Format, header) != nil {
		return repository.endFolderUpload(ctx, session, request, *upload, StateFailed, "invalid_content", ErrInvalidContent)
	}
	whole := io.LimitReader(io.MultiReader(bytes.NewReader(header), content), request.MaximumBytes+1)
	err = repository.folders.WriteUpload(ctx, upload.target, partName(upload.part), whole, func(etag string, length int64, digest string) error {
		switch {
		case length > request.MaximumBytes:
			return ErrTooLarge
		case length != request.ContentLength:
			return ErrInvalidContent
		case upload.sha256 != "" && upload.sha256 != digest:
			return ErrConflict
		}
		upload.etag = etag
		return repository.recordWritten(ctx, session, request, *upload, length, digest)
	})
	switch {
	case errors.Is(err, ErrTooLarge):
		return repository.endFolderUpload(ctx, session, request, *upload, StateFailed, "too_large", ErrTooLarge)
	case errors.Is(err, ErrInvalidContent):
		return repository.endFolderUpload(ctx, session, request, *upload, StateFailed, "length_mismatch", ErrInvalidContent)
	case errors.Is(err, sourcemutation.ErrTaken):
		return repository.endFolderUpload(ctx, session, request, *upload, StateConflict, "taken", ErrConflict)
	case err == nil, errors.Is(err, ErrConflict), errors.Is(err, ErrForbidden):
		return err
	default:
		return mapSourceError(err)
	}
}

// recordWritten stores what a file is before it gets its name, if the person may still
// put it there and no other request has gone on with the upload.
func (repository *Repository) recordWritten(ctx context.Context, session identity.Session, request CreateRequest, upload folderUpload,
	length int64, digest string,
) error {
	return pgx.BeginFunc(ctx, repository.pool, func(tx pgx.Tx) error {
		if err := repository.mayPutThere(ctx, tx, session, upload.target); err != nil {
			return err
		}
		stored, err := tx.Exec(ctx, `
			UPDATE carlina.upload_intents
			SET state = 'publishing', byte_length = $3, sha256 = $4, detected_media_type = $5, remote_etag = $6, updated_at = clock_timestamp()
			WHERE upload_id = $1::uuid AND spool_token = $2 AND state IN ('receiving', 'publishing') AND remote_outcome = 'pending'
			  -- Somebody can have moved the folder, or put it into the trash, while the file came.
			  AND NOT carlina.is_moving(source_binding_id, remote_final_path, updated_at)`,
			upload.id, upload.part, length, digest, request.DeclaredMedia, upload.etag)
		if err != nil {
			return fmt.Errorf("record what has been uploaded: %w", err)
		}
		if stored.RowsAffected() == 0 {
			return ErrConflict
		}
		return nil
	})
}

// endFolderUpload ends an upload that sending the file again would not help, and
// returns the answer for the browser.
func (repository *Repository) endFolderUpload(ctx context.Context, session identity.Session, request CreateRequest, upload folderUpload,
	state, reason string, answer error,
) error {
	if err := pgx.BeginFunc(ctx, repository.pool, func(tx pgx.Tx) error {
		ended, err := tx.Exec(ctx, `
			UPDATE carlina.upload_intents
			SET state = $3, failure_code = CASE $3 WHEN 'failed' THEN $4 END, completed_at = clock_timestamp(), updated_at = clock_timestamp(),
				remote_outcome = CASE $3 WHEN 'conflict' THEN 'conflict' ELSE remote_outcome END
			WHERE upload_id = $1::uuid AND spool_token = $2 AND state IN ('receiving', 'publishing', 'reconciling')`,
			upload.id, upload.part, state, reason)
		if err != nil {
			return fmt.Errorf("end an upload: %w", err)
		}
		if ended.RowsAffected() == 0 {
			return nil // Another request goes on with it.
		}
		event := "upload.intent_failed"
		if state == StateConflict {
			event = "upload.intent_conflicted"
		}
		return insertAudit(ctx, tx, session, upload.target.LibraryID, event, upload.id, request.RequestID, map[string]any{"failure_code": reason})
	}); err != nil {
		return err
	}
	return answer
}

// removeLeftParts deletes what uploads that have failed have left in folders. If a
// folder is not there, the next call tries it again.
func (repository *Repository) removeLeftParts(ctx context.Context) error {
	if repository.folders == nil {
		return nil
	}
	type left struct{ ID, SourceID, Path, Token string }
	var problems error
	for last := "00000000-0000-0000-0000-000000000000"; ; {
		rows, _ := repository.pool.Query(ctx, `
			SELECT upload_id::text, source_binding_id::text, remote_final_path, spool_token FROM carlina.upload_intents
			WHERE destination_kind = 'local_folder' AND spool_token IS NOT NULL AND state IN ('failed', 'conflict') AND upload_id > $1::uuid
			ORDER BY upload_id LIMIT 1000`, last)
		parts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[left])
		if err != nil {
			return errors.Join(problems, fmt.Errorf("read what uploads have left in folders: %w", err))
		}
		if len(parts) == 0 {
			return problems
		}
		last = parts[len(parts)-1].ID
		for _, part := range parts {
			err := repository.folders.RemovePart(ctx, part.SourceID, part.Path, partName(part.Token))
			var away *source.CannotChange
			if errors.As(err, &away) {
				continue
			}
			if err == nil {
				_, err = repository.pool.Exec(ctx, `
					UPDATE carlina.upload_intents SET spool_token = NULL WHERE upload_id = $1::uuid AND spool_token = $2`, part.ID, part.Token)
			}
			if err != nil {
				problems = errors.Join(problems, fmt.Errorf("delete what an upload has left in a folder: %w", err))
			}
		}
	}
}
