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
	"github.com/lukaszliniewicz/carlina-gallery/internal/capturetime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/locationauthority"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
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

// CompleteInspection shows a photo that was read: its facts, its place and the
// pictures that were made on the way, all in one transaction that also ends the
// job.
func (repository *Repository) CompleteInspection(
	ctx context.Context,
	lease jobs.Lease,
	target InspectionTarget,
	inspection media.Inspection,
	pictures previews.Finished,
) (jobs.Job, error) {
	if target.JobID != lease.JobID {
		return jobs.Job{}, fmt.Errorf("media inspection target does not match the claimed job")
	}
	if err := validateInspection(target, inspection); err != nil {
		return jobs.Job{}, err
	}
	captureDate, err := normalizedInspectionCaptureDate(inspection)
	if err != nil {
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

	transaction, err := repository.pool.Begin(ctx)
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

	if err := appendRevisionCaptureDateCandidates(ctx, transaction, lease, target); err != nil {
		return jobs.Job{}, err
	}
	_, err = replaceInspectionCaptureDateFact(ctx, transaction, target, captureDate)
	if err != nil {
		return jobs.Job{}, err
	}
	if repository.captureTimezonePublisher != nil {
		if _, err := repository.captureTimezonePublisher.PublishActiveCaptureFact(ctx, transaction, capturetime.ActiveFactInput{
			RevisionID: target.RevisionID, AssetID: target.AssetID, LibraryID: target.LibraryID,
		}); err != nil {
			return jobs.Job{}, fmt.Errorf("publish active capture timezone result: %w", err)
		}
	}

	command, err := transaction.Exec(ctx, `
		UPDATE carlina.asset_revisions
		SET state = 'ready',
			source_width = $5, source_height = $6,
			width = $7, height = $8, orientation = $9,
			captured_at = $10, captured_local = $11,
			captured_offset_minutes = $12,
			inspection_version = $13, inspection_error_code = NULL,
			inspection_warnings = $14, inspected_at = clock_timestamp()
		WHERE revision_id = $1::uuid AND asset_id = $2::uuid
		  AND library_id = $3::uuid AND inspection_job_id = $4::uuid
		  AND state = 'pending_metadata'
	`, target.RevisionID, target.AssetID, target.LibraryID, lease.JobID,
		inspection.SourceWidth, inspection.SourceHeight, inspection.Width,
		inspection.Height, inspection.Orientation, captureDateResolvedAt(captureDate),
		captureDateLocal(captureDate), captureDateOffset(captureDate),
		inspection.Version, warnings)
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

	var locationPoint *locationauthority.Point
	if place := inspection.Details.Location; place != nil {
		locationPoint = &locationauthority.Point{Latitude: place.Latitude, Longitude: place.Longitude}
	}
	if err := locationauthority.PublishEXIFFact(ctx, transaction, target.AssetID, target.LibraryID,
		target.RevisionID, inspection.Version, locationPoint); err != nil {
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
	job, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{Result: resultDocument})
	if err != nil {
		return jobs.Job{}, err
	}

	if err := transaction.Commit(ctx); err != nil {
		return jobs.Job{}, fmt.Errorf("commit media inspection completion: %w", err)
	}
	return job, nil
}

// appendRevisionCaptureDateCandidates derives only from immutable revision
// fields while the inspection completion fence is held. Neither the worker nor
// a later source-object lookup receives or decides these candidate facts.
func appendRevisionCaptureDateCandidates(ctx context.Context, transaction pgx.Tx, lease jobs.Lease,
	target InspectionTarget,
) error {
	var filename string
	var sourceModifiedAt *time.Time
	err := transaction.QueryRow(ctx, `
		SELECT source_filename, source_modified_at
		FROM carlina.asset_revisions
		WHERE revision_id = $1::uuid AND asset_id = $2::uuid AND library_id = $3::uuid
		  AND inspection_job_id = $4::uuid AND state = 'pending_metadata'
		FOR KEY SHARE
	`, target.RevisionID, target.AssetID, target.LibraryID, lease.JobID).Scan(&filename, &sourceModifiedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("load revision capture date candidates: inspection target is stale")
	}
	if err != nil {
		return fmt.Errorf("load revision capture date candidates: %w", err)
	}
	if candidate := capturedate.FilenameV1(filename); candidate != nil {
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.asset_revision_date_facts (
				revision_id, asset_id, library_id, source, rule_version, status,
				confidence, captured_local, precision
			)
			VALUES ($1::uuid, $2::uuid, $3::uuid, 'filename', 'filename-date-v1', 'unresolved_local',
				'filename_structured', $4, $5)
			ON CONFLICT (revision_id, source, rule_version) DO NOTHING
		`, target.RevisionID, target.AssetID, target.LibraryID, candidate.CapturedLocal, candidate.Precision); err != nil {
			return fmt.Errorf("publish filename date fact: %w", err)
		}
	}
	if sourceModifiedAt != nil {
		resolvedAt := sourceModifiedAt.Round(0).UTC().Truncate(time.Second)
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.asset_revision_date_facts (
				revision_id, asset_id, library_id, source, rule_version, status,
				confidence, resolved_at, precision
			)
			VALUES ($1::uuid, $2::uuid, $3::uuid, 'source', 'source-modified-v1', 'resolved',
				'source_reported', $4, 'second')
			ON CONFLICT (revision_id, source, rule_version) DO NOTHING
		`, target.RevisionID, target.AssetID, target.LibraryID, resolvedAt); err != nil {
			return fmt.Errorf("publish source modified date fact: %w", err)
		}
	}
	return nil
}

// replaceInspectionCaptureDateFact appends the exact current EXIF rule once.
// A revision's original inspection facts are immutable input to later policy
// derivations, so a replay can only observe the existing identical fact.
func replaceInspectionCaptureDateFact(ctx context.Context, transaction pgx.Tx, target InspectionTarget, candidate *media.CaptureDateCandidate) (bool, error) {
	if candidate == nil {
		return false, nil
	}
	command, err := transaction.Exec(ctx, `
		INSERT INTO carlina.asset_revision_date_facts (
			revision_id, asset_id, library_id, source, rule_version, status,
			confidence, captured_local, resolved_at, offset_minutes, rejection_code
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'exif', $4, $5, 'camera_reported', $6, $7, $8, $9)
		ON CONFLICT (revision_id, source, rule_version) DO NOTHING
	`, target.RevisionID, target.AssetID, target.LibraryID, candidate.RuleVersion, candidate.Status,
		candidate.CapturedLocal, candidate.ResolvedAt, candidate.OffsetMinutes, nullableInspectionCode(candidate.RejectionCode))
	if err != nil {
		return false, fmt.Errorf("publish EXIF date fact: %w", err)
	}
	return command.RowsAffected() == 1, nil
}

func captureDateResolvedAt(candidate *media.CaptureDateCandidate) *time.Time {
	if candidate == nil {
		return nil
	}
	return candidate.ResolvedAt
}

func captureDateLocal(candidate *media.CaptureDateCandidate) *time.Time {
	if candidate == nil {
		return nil
	}
	return candidate.CapturedLocal
}

func captureDateOffset(candidate *media.CaptureDateCandidate) *int16 {
	if candidate == nil {
		return nil
	}
	return candidate.OffsetMinutes
}

func nullableInspectionCode(value string) any {
	if value == "" {
		return nil
	}
	return value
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
	captureDate, err := normalizedInspectionCaptureDate(inspection)
	if err != nil {
		return err
	}
	if err := validateInspectionCaptureWarnings(captureDate, seen); err != nil {
		return err
	}
	return nil
}

func validateInspectionCaptureWarnings(candidate *media.CaptureDateCandidate, warnings map[string]struct{}) error {
	for _, code := range []string{
		media.CaptureDateRejectionDateTimeInvalid,
		media.CaptureDateRejectionOffsetInvalid,
	} {
		_, present := warnings[code]
		matches := candidate != nil && candidate.RejectionCode == code
		if present != matches {
			return fmt.Errorf("media capture date warning is inconsistent")
		}
	}
	return nil
}

// normalizedInspectionCaptureDate is the catalog boundary for the closed
// parser candidate. The legacy compact fields are accepted only as a narrow
// test-worker compatibility shim, then immediately normalized into the same
// candidate used for every persisted date fact and revision capture column.
func normalizedInspectionCaptureDate(inspection media.Inspection) (*media.CaptureDateCandidate, error) {
	candidate := inspection.CaptureDate
	if candidate == nil {
		var err error
		candidate, err = legacyInspectionCaptureDate(inspection)
		if err != nil {
			return nil, err
		}
	}
	if candidate == nil {
		return nil, nil
	}
	if candidate.RuleVersion != media.CaptureDateRuleEXIFOriginalV1 {
		return nil, fmt.Errorf("media capture date rule is invalid")
	}
	if !equalCaptureDateMirrors(inspection, candidate) {
		return nil, fmt.Errorf("media capture date mirrors are inconsistent")
	}
	switch candidate.Status {
	case media.CaptureDateStatusResolved:
		if candidate.CapturedLocal == nil || candidate.ResolvedAt == nil || candidate.OffsetMinutes == nil ||
			candidate.RejectionCode != "" || candidate.CapturedLocal.Location() != time.UTC || candidate.ResolvedAt.Location() != time.UTC ||
			*candidate.OffsetMinutes < -840 || *candidate.OffsetMinutes > 840 {
			return nil, fmt.Errorf("media resolved capture date facts are invalid")
		}
		local := candidate.CapturedLocal
		zone := time.FixedZone("capture-offset", int(*candidate.OffsetMinutes)*60)
		resolved := time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), local.Minute(), local.Second(), local.Nanosecond(), zone).UTC()
		if !candidate.ResolvedAt.Equal(resolved) {
			return nil, fmt.Errorf("media resolved capture date facts are inconsistent")
		}
	case media.CaptureDateStatusUnresolvedLocal:
		if candidate.CapturedLocal == nil || candidate.ResolvedAt != nil || candidate.OffsetMinutes != nil ||
			candidate.CapturedLocal.Location() != time.UTC ||
			(candidate.RejectionCode != "" && candidate.RejectionCode != media.CaptureDateRejectionOffsetInvalid) {
			return nil, fmt.Errorf("media unresolved capture date facts are invalid")
		}
	case media.CaptureDateStatusRejected:
		if candidate.CapturedLocal != nil || candidate.ResolvedAt != nil || candidate.OffsetMinutes != nil ||
			candidate.RejectionCode != media.CaptureDateRejectionDateTimeInvalid {
			return nil, fmt.Errorf("media rejected capture date facts are invalid")
		}
	default:
		return nil, fmt.Errorf("media capture date status is invalid")
	}
	return candidate, nil
}

func legacyInspectionCaptureDate(inspection media.Inspection) (*media.CaptureDateCandidate, error) {
	if inspection.CapturedAt == nil && inspection.CapturedLocal == nil && inspection.CapturedOffsetMinutes == nil {
		return nil, nil
	}
	if inspection.CapturedAt != nil && inspection.CapturedLocal != nil && inspection.CapturedOffsetMinutes != nil {
		return &media.CaptureDateCandidate{
			RuleVersion:   media.CaptureDateRuleEXIFOriginalV1,
			Status:        media.CaptureDateStatusResolved,
			CapturedLocal: inspection.CapturedLocal,
			ResolvedAt:    inspection.CapturedAt,
			OffsetMinutes: inspection.CapturedOffsetMinutes,
		}, nil
	}
	if inspection.CapturedAt == nil && inspection.CapturedLocal != nil && inspection.CapturedOffsetMinutes == nil {
		return &media.CaptureDateCandidate{
			RuleVersion:   media.CaptureDateRuleEXIFOriginalV1,
			Status:        media.CaptureDateStatusUnresolvedLocal,
			CapturedLocal: inspection.CapturedLocal,
		}, nil
	}
	return nil, fmt.Errorf("media capture timestamp facts are invalid")
}

func equalCaptureDateMirrors(inspection media.Inspection, candidate *media.CaptureDateCandidate) bool {
	if inspection.CapturedAt == nil && inspection.CapturedLocal == nil && inspection.CapturedOffsetMinutes == nil {
		return true
	}
	return equalInspectionTime(inspection.CapturedAt, candidate.ResolvedAt) &&
		equalInspectionTime(inspection.CapturedLocal, candidate.CapturedLocal) &&
		equalInspectionOffset(inspection.CapturedOffsetMinutes, candidate.OffsetMinutes)
}

func equalInspectionTime(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
}

func equalInspectionOffset(left, right *int16) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}
