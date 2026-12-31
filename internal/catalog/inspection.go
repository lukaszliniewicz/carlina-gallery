package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/capturedate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/faces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photoplaces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/phototags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
)

var inspectionCodePattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)

// InspectionTarget binds one claimed job to one immutable source object.
type InspectionTarget struct {
	JobID      string
	RevisionID string
	AssetID    string
	LibraryID  string
	BlobID     string
	BackendKey string
	ObjectKey  string
	SHA256     string
	Bytes      int64
	// SourceFormat is the closed normalized source format. The persisted
	// filename and media type never cross the catalog/worker boundary.
	SourceFormat imageformat.Format
	// NameDate is the date in the name of the file.
	NameDate      *time.Time
	NameDateIsDay bool
}

// LoadInspectionTarget resolves only a currently leased media.inspect job and
// never exposes a storage path or user-supplied filename.
func (repository *Repository) LoadInspectionTarget(ctx context.Context, lease jobs.Lease, revisionID string) (InspectionTarget, error) {
	if !uuidPattern.MatchString(revisionID) || !uuidPattern.MatchString(lease.JobID) ||
		lease.WorkerID == "" || !uuidPattern.MatchString(lease.Token) {
		return InspectionTarget{}, ErrNotFound
	}
	var target InspectionTarget
	var sourceFilename, sourceMediaType string
	err := repository.pool.QueryRow(ctx, `
		SELECT j.job_id::text, r.revision_id::text, r.asset_id::text,
			r.library_id::text, r.blob_id::text, s.backend_key,
			b.object_key, r.sha256, r.byte_length, r.source_filename, r.media_type
		FROM carlina.asset_revisions AS r
		JOIN carlina.blobs AS b
		  ON b.blob_id = r.blob_id AND b.library_id = r.library_id
		JOIN carlina.stores AS s ON s.store_id = b.store_id
		JOIN carlina.jobs AS j ON j.job_id = r.inspection_job_id
		WHERE r.revision_id = $1::uuid
		  AND r.inspection_job_id = $2::uuid
		  AND r.state = 'pending_metadata'
		  AND b.state = 'available'
		  AND s.state IN ('active', 'read_only')
		  AND j.queue = 'media' AND j.kind = 'media.inspect'
		  AND j.state = 'running'
		  AND j.lease_owner = $3 AND j.lease_token = $4::uuid
	`, revisionID, lease.JobID, lease.WorkerID, lease.Token).Scan(
		&target.JobID, &target.RevisionID, &target.AssetID, &target.LibraryID,
		&target.BlobID, &target.BackendKey, &target.ObjectKey, &target.SHA256,
		&target.Bytes, &sourceFilename, &sourceMediaType,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return InspectionTarget{}, ErrNotFound
	}
	if err != nil {
		return InspectionTarget{}, fmt.Errorf("load media inspection target: %w", err)
	}
	format, err := resolveTargetSourceFormat(sourceFilename, sourceMediaType)
	if err != nil {
		return InspectionTarget{}, ErrNotFound
	}
	target.SourceFormat = format
	if date := capturedate.FilenameV1(sourceFilename); date != nil {
		target.NameDate, target.NameDateIsDay = &date.CapturedLocal, date.Precision == capturedate.PrecisionDay
	}
	return target, nil
}

// resolveTargetSourceFormat turns persisted source facts into the one closed
// format crossing from catalog persistence to native media work. A malformed,
// unsupported, or contradictory persisted pair is intentionally treated as a
// missing target so no source name, MIME, suffix, or loader option reaches a
// worker.
func resolveTargetSourceFormat(filename, mediaType string) (imageformat.Format, error) {
	if !imageformat.IsCanonicalMediaType(mediaType) {
		return imageformat.FormatUnknown, errors.New("source media type is not canonical")
	}
	descriptor, err := imageformat.Resolve(filename, mediaType)
	if err != nil {
		return imageformat.FormatUnknown, err
	}
	return descriptor.Format, nil
}

// CompleteInspection shows a photo that was read: its facts, its place, and the
// previews and faces from on the way, all in one transaction that also ends the job.
func (repository *Repository) CompleteInspection(
	ctx context.Context,
	lease jobs.Lease,
	target InspectionTarget,
	inspection media.Inspection,
	pictures previews.Finished,
	found faces.Finished,
) (jobs.Job, error) {
	if target.JobID != lease.JobID {
		return jobs.Job{}, fmt.Errorf("media inspection target does not match the claimed job")
	}
	if err := validateInspection(target, inspection); err != nil {
		return jobs.Job{}, err
	}
	warnings := inspection.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	resultDocument, err := json.Marshal(map[string]any{
		"revision_id": target.RevisionID,
		"width":       inspection.Width,
		"height":      inspection.Height,
		"orientation": inspection.Orientation,
		"warnings":    warnings,
	})
	if err != nil {
		return jobs.Job{}, fmt.Errorf("encode media inspection result: %w", err)
	}

	transaction, err := repository.pool.BeginTx(ctx, database.Repeatable)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("begin media inspection completion: %w", err)
	}
	defer rollback(transaction)
	bindingKind, err := access.LockInspectionSourceBinding(ctx, transaction, target.AssetID, target.LibraryID)
	if errors.Is(err, access.ErrSourceAuthorityLost) {
		return jobs.Job{}, ErrSourceAuthorityLost
	}
	if err != nil {
		return jobs.Job{}, fmt.Errorf("lock inspection source binding: %w", err)
	}

	// Source materialization locks the library and then changes the asset. This
	// transaction locks the asset and may then insert background work whose
	// foreign keys take a key-share lock on the library. Taking that lock first
	// keeps one order, so the two cannot deadlock while photos are coming in.
	var libraryCurrent bool
	err = transaction.QueryRow(ctx, `
		SELECT TRUE
		FROM carlina.libraries AS library
		WHERE library.library_id=$1::uuid
		FOR KEY SHARE OF library /* inspection_publication_library_lock */
	`, target.LibraryID).Scan(&libraryCurrent)
	if errors.Is(err, pgx.ErrNoRows) {
		return jobs.Job{}, ErrTargetStale
	}
	if err != nil {
		return jobs.Job{}, fmt.Errorf("lock inspection library: %w", err)
	}

	// A claimed inspection is not allowed to publish facts or schedule fresh
	// previews after a logical source mutation has hidden the asset. Lock the
	// asset before any append-only inspection side effect so a concurrent managed
	// trash command either wins first (making this target stale) or waits until
	// this bounded publication completes. The revision is the current one
	// already, or it takes the place of an older one.
	var active bool
	err = transaction.QueryRow(ctx, `
		SELECT TRUE FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS shown ON shown.revision_id=asset.current_revision_id
		JOIN carlina.asset_revisions AS inspected
		  ON inspected.revision_id=$3::uuid AND inspected.asset_id=asset.asset_id
		WHERE asset.asset_id=$1::uuid AND asset.library_id=$2::uuid
		  AND inspected.revision_number>=shown.revision_number AND asset.state='active'
		FOR NO KEY UPDATE OF asset
	`, target.AssetID, target.LibraryID, target.RevisionID).Scan(&active)
	if errors.Is(err, pgx.ErrNoRows) {
		return jobs.Job{}, ErrTargetStale
	}
	if err != nil {
		return jobs.Job{}, fmt.Errorf("lock active inspection asset lifecycle: %w", err)
	}

	// Recovery and failure lock the job before its revision; completion must
	// take that same order before appending facts or publishing metadata.
	if _, err := repository.jobs.LockLiveLeaseTx(ctx, transaction, lease); err != nil {
		return jobs.Job{}, err
	}
	if err := access.LockInspectionSourceAuthority(ctx, transaction, target.AssetID, target.LibraryID, bindingKind); errors.Is(err, access.ErrSourceAuthorityLost) {
		return jobs.Job{}, ErrSourceAuthorityLost
	} else if err != nil {
		return jobs.Job{}, fmt.Errorf("lock current inspection source authority: %w", err)
	}
	if bindingKind != "" {
		if err := requireUnshownVersion(ctx, transaction, target.RevisionID); err != nil {
			return jobs.Job{}, err
		}
	}

	command, err := transaction.Exec(ctx, `
		UPDATE carlina.asset_revisions
		SET state = 'ready',
			source_width = $5, source_height = $6,
			width = $7, height = $8, orientation = $9,
			captured_local = $10, captured_offset_minutes = $11,
			name_date = $12, name_date_is_day = $15,
			inspection_version = $13, inspection_error_code = NULL,
			inspection_warnings = $14, camera_picture = $16, inspected_at = clock_timestamp()
		WHERE revision_id = $1::uuid AND asset_id = $2::uuid
		  AND library_id = $3::uuid AND inspection_job_id = $4::uuid
		  AND state = 'pending_metadata'
	`, target.RevisionID, target.AssetID, target.LibraryID, lease.JobID,
		inspection.SourceWidth, inspection.SourceHeight, inspection.Width,
		inspection.Height, inspection.Orientation, inspection.CapturedLocal, inspection.CapturedOffsetMinutes,
		target.NameDate, inspection.Version, warnings, target.NameDateIsDay, inspection.CameraPicture)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("publish media inspection facts: %w", err)
	}
	if command.RowsAffected() != 1 {
		return jobs.Job{}, fmt.Errorf("publish media inspection facts: expected one pending revision, updated %d", command.RowsAffected())
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.assets SET current_revision_id = $2::uuid, updated_at = clock_timestamp()
		WHERE asset_id = $1::uuid AND current_revision_id <> $2::uuid`, target.AssetID, target.RevisionID); err != nil {
		return jobs.Job{}, fmt.Errorf("show inspected revision: %w", err)
	}
	if bindingKind != "" {
		if err := showSourceVersion(ctx, transaction, target.RevisionID); err != nil {
			return jobs.Job{}, err
		}
	}
	if err := photos.Refresh(ctx, transaction, []string{target.AssetID}); err != nil {
		return jobs.Job{}, err
	}

	if err := photoplaces.SaveFromFile(ctx, transaction, target.AssetID, target.LibraryID,
		target.RevisionID, inspection.Version, inspection.Details.Location); err != nil {
		return jobs.Job{}, err
	}
	if err := insertPhotoDetails(ctx, transaction, target.RevisionID, target.LibraryID, inspection.Details); err != nil {
		return jobs.Job{}, err
	}
	if err := insertPhotoKeywords(ctx, transaction, target.RevisionID, target.LibraryID, inspection.Details.Keywords); err != nil {
		return jobs.Job{}, err
	}
	if err := phototags.Refresh(ctx, transaction, []string{target.AssetID}); err != nil {
		return jobs.Job{}, err
	}
	if err := previews.PublishNew(ctx, transaction, target.AssetID, pictures); err != nil {
		return jobs.Job{}, err
	}
	if err := faces.PublishNew(ctx, transaction, target.AssetID, found); err != nil {
		return jobs.Job{}, err
	}
	job, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{Result: resultDocument})
	if err != nil {
		return jobs.Job{}, err
	}

	if err := transaction.Commit(ctx); err != nil {
		return jobs.Job{}, fmt.Errorf("commit media inspection completion: %w", err)
	}
	return job, nil
}

// InspectionTargetInvalid is the failure of an inspection that is no longer
// wanted: the photo is gone, its folder was left out, or its file has changed.
const InspectionTargetInvalid = "media.target_invalid"

// FailInspection fences a classified attempt failure. Only a terminal dead job
// marks its linked revision failed; retry and cancellation leave it pending.
func (repository *Repository) FailInspection(
	ctx context.Context,
	lease jobs.Lease,
	inspectionVersion string,
	failure jobs.Failure,
) (jobs.Job, error) {
	if inspectionVersion != media.InspectionVersion {
		return jobs.Job{}, fmt.Errorf("unsupported media inspection version")
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("begin media inspection failure: %w", err)
	}
	defer rollback(transaction)

	if err := lockInspectedSource(ctx, transaction, lease.JobID); err != nil {
		return jobs.Job{}, err
	}
	if _, err := repository.jobs.LockLiveLeaseTx(ctx, transaction, lease); err != nil {
		return jobs.Job{}, err
	}
	job, err := repository.jobs.FailTx(ctx, transaction, lease, failure)
	if err != nil {
		return jobs.Job{}, err
	}
	if job.State == jobs.StateDead {
		if err := markInspectionFailedTx(ctx, transaction, lease.JobID, inspectionVersion, failure.Code); err != nil {
			return jobs.Job{}, err
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return jobs.Job{}, fmt.Errorf("commit media inspection failure: %w", err)
	}
	return job, nil
}

// lockInspectedSource locks the source of the photo that a job inspects, which
// comes before the job in the order of locks.
func lockInspectedSource(ctx context.Context, transaction pgx.Tx, jobID string) error {
	if _, err := transaction.Exec(ctx, `
		SELECT FROM carlina.source_bindings WHERE source_binding_id = (
			SELECT source_asset.source_binding_id
			FROM carlina.asset_revisions AS revision
			JOIN carlina.source_assets AS source_asset ON source_asset.asset_id = revision.asset_id
			WHERE revision.inspection_job_id = $1::uuid
		) FOR UPDATE`, jobID); err != nil {
		return fmt.Errorf("lock source of a failed inspection: %w", err)
	}
	return nil
}

func markInspectionFailedTx(ctx context.Context, transaction pgx.Tx, jobID, inspectionVersion, errorCode string) error {
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.asset_revisions
		SET state = 'failed', inspection_version = $2,
			inspection_error_code = $3, inspected_at = clock_timestamp()
		WHERE inspection_job_id = $1::uuid AND state = 'pending_metadata'
	`, jobID, inspectionVersion, errorCode); err != nil {
		return fmt.Errorf("mark terminal media inspection failure: %w", err)
	}
	if errorCode == InspectionTargetInvalid {
		return nil // The photo is imported again when it is wanted again.
	}
	reason := "broken"
	switch errorCode {
	case "media.dimensions_exceeded", "media.bands_exceeded":
		reason = "too_many_pixels"
	case "media.multiframe_unsupported":
		reason = "unsupported"
	case codeLeaseExpired, SourceInputLost:
		reason = "interrupted"
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_objects AS file
		SET failed_etag = COALESCE(file.etag, ''), failure = $2, failed_at = clock_timestamp()
		FROM carlina.source_materializations AS import
		WHERE import.inspection_job_id = $1::uuid AND import.source_object_id = file.source_object_id
		  AND import.source_version = file.version`, jobID, reason); err != nil {
		return fmt.Errorf("mark a file that cannot be imported: %w", err)
	}
	return nil
}

func validateInspection(target InspectionTarget, inspection media.Inspection) error {
	if !uuidPattern.MatchString(target.JobID) || !uuidPattern.MatchString(target.RevisionID) ||
		!uuidPattern.MatchString(target.AssetID) || !uuidPattern.MatchString(target.LibraryID) ||
		!uuidPattern.MatchString(target.BlobID) || target.Bytes < 1 ||
		!digestPattern.MatchString(target.SHA256) || target.ObjectKey == "" || target.BackendKey == "" {
		return fmt.Errorf("media inspection target facts are invalid")
	}
	if inspection.Version != media.InspectionVersion || inspection.SourceWidth < 1 ||
		inspection.SourceHeight < 1 || inspection.Width < 1 || inspection.Height < 1 ||
		inspection.Orientation < 1 || inspection.Orientation > 8 {
		return fmt.Errorf("media inspection result facts are invalid")
	}
	wantWidth, wantHeight := inspection.SourceWidth, inspection.SourceHeight
	if inspection.Orientation >= 5 {
		wantWidth, wantHeight = wantHeight, wantWidth
	}
	if inspection.Width != wantWidth || inspection.Height != wantHeight {
		return fmt.Errorf("media inspection oriented dimensions are inconsistent")
	}
	if len(inspection.Warnings) > 32 {
		return fmt.Errorf("media inspection has too many warnings")
	}
	seen := make(map[string]struct{}, len(inspection.Warnings))
	for _, warning := range inspection.Warnings {
		if !inspectionCodePattern.MatchString(warning) {
			return fmt.Errorf("media inspection warning is invalid")
		}
		if _, exists := seen[warning]; exists {
			return fmt.Errorf("media inspection warning is duplicated")
		}
		seen[warning] = struct{}{}
	}
	return nil
}
