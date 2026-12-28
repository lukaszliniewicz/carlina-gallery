package source

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

// ImportJobKind is the kind of the jobs in the source queue that fetch a photo
// for the first time or after its file has changed.
const ImportJobKind = "source.materialize"

const (
	// A source gets more photos to import when fewer than importsBelow wait, so
	// that a new photo never waits behind a whole library.
	importsBelow = 30
	importsAdded = 60
	// maximumUnread is how many fetched photos may wait to be read and to get
	// previews. More copies of originals would only fill the disk.
	maximumUnread = 60

	// Priorities of imports. Fetching an original again for a photo that somebody
	// looks at has more than any of them.
	priorityWaited int16 = 60
	priorityImport int16 = 20
)

const (
	// fileToImport is true for files whose present content is not in the gallery
	// and has not been given up. The index source_objects_to_import has the same
	// condition.
	fileToImport = `file.state = 'active' AND file.mutation_state = 'active'
		AND file.handled_version IS DISTINCT FROM file.version AND file.failed_etag IS DISTINCT FROM COALESCE(file.etag, '')`
	// selectedFile is a sub-select, so that PostgreSQL looks at one file at a time.
	selectedFile = `(SELECT decision.action FROM carlina.source_selection_decisions AS decision
		WHERE decision.source_object_id = file.source_object_id AND decision.policy_id = source.active_policy_id) = 'include'`

	// readableSource is true while the gallery may read from a source.
	readableSource = ownedSource + ` AND ` + connectedSource

	// ownedSource: its owner may still add photos to the library.
	ownedSource = `source.state = 'active' AND EXISTS (
			SELECT FROM carlina.users AS owner
			JOIN carlina.library_memberships AS membership ON membership.user_id = owner.user_id
			WHERE owner.user_id = source.created_by AND owner.state = 'active'
			  AND membership.library_id = source.library_id AND membership.state = 'active'
			  AND membership.role IN ('owner', 'manager', 'contributor')
		)`

	// connectedSource: a Nextcloud account has a password for the saved server.
	connectedSource = `(source.kind = 'local_readonly' OR EXISTS (
			SELECT FROM carlina.source_grants AS source_grant
			JOIN carlina.connector_accounts AS account ON account.connector_account_id = source_grant.connector_account_id
			JOIN carlina.connector_credentials AS password ON password.connector_account_id = account.connector_account_id
			WHERE source_grant.source_grant_id = source.nextcloud_source_grant_id AND source_grant.state = 'active'
			  AND account.provider = 'nextcloud' AND account.state = 'active' AND account.user_id = source.created_by
			  AND account.server_url = ` + nextcloudsettings.SavedAddressSQL + `
			  AND password.secret_kind = 'app_password' AND password.state = 'active'
		))`

	// importUnderWay is true while an import will still have a result.
	importUnderWay = `((import.state = 'requested' AND EXISTS (
			SELECT FROM carlina.jobs AS job WHERE job.job_id = import.materialization_job_id
			  AND job.state IN ('queued', 'waiting', 'running') AND job.cancel_requested_at IS NULL
		)) OR (import.state = 'cached' AND EXISTS (
			SELECT FROM carlina.asset_revisions AS revision
			JOIN carlina.jobs AS job ON job.job_id = revision.inspection_job_id
			WHERE revision.revision_id = import.revision_id AND revision.state = 'pending_metadata'
			  AND job.state IN ('queued', 'waiting', 'running') AND job.cancel_requested_at IS NULL
		)))`

	importColumns = `import.materialization_id::text, import.source_object_id::text, import.asset_id::text,
		import.library_id::text, import.materialization_job_id::text, import.state,
		COALESCE(import.cache_blob_id::text, ''), COALESCE(import.revision_id::text, ''),
		COALESCE(import.inspection_job_id::text, ''),
		COALESCE((SELECT job.state FROM carlina.jobs AS job WHERE job.job_id = import.inspection_job_id), ''),
		COALESCE(import.failure_code, ''), import.created_at, import.updated_at, import.completed_at`
)

func (materialization *Materialization) columns() []any {
	return []any{&materialization.ID, &materialization.SourceObjectID, &materialization.AssetID,
		&materialization.LibraryID, &materialization.JobID, &materialization.State,
		&materialization.BlobID, &materialization.RevisionID, &materialization.InspectionJobID,
		&materialization.InspectionState, &materialization.FailureCode, &materialization.CreatedAt,
		&materialization.UpdatedAt, &materialization.CompletedAt}
}

// TopUpImports gives every source that has photos to import some work, the
// newest photos first. It reports whether it found any.
func (coordinator *Coordinator) TopUpImports(ctx context.Context) (bool, error) {
	largest, err := coordinator.largestFile(ctx)
	if err != nil {
		return false, err
	}
	return coordinator.repository.topUpImports(ctx, largest)
}

func (repository *Repository) topUpImports(ctx context.Context, largest int64) (bool, error) {
	rows, err := repository.pool.Query(ctx, `
		SELECT source.source_binding_id::text FROM carlina.source_bindings AS source
		WHERE (
			SELECT count(*) FROM carlina.jobs
			WHERE queue = 'media' AND state = 'queued' AND priority >= $1 AND available_at <= clock_timestamp()
		) < $2 AND source.unavailable_since IS NULL AND `+readableSource+` AND EXISTS (
			SELECT FROM carlina.libraries AS library JOIN carlina.stores AS store ON store.store_id = library.preview_store_id
			WHERE library.library_id = source.library_id AND store.kind = 'local' AND store.state = 'active'
		  )
		  AND EXISTS (SELECT FROM carlina.source_objects AS file WHERE file.source_binding_id = source.source_binding_id AND `+fileToImport+`)
		  AND (
			SELECT count(*) FROM carlina.source_materializations AS import
			WHERE import.source_binding_id = source.source_binding_id AND import.state = 'requested'
		) < $3`, previews.PriorityNew, maximumUnread, importsBelow)
	if err != nil {
		return false, fmt.Errorf("find sources with photos to import: %w", err)
	}
	sources, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return false, fmt.Errorf("find sources with photos to import: %w", err)
	}
	added := false
	for _, sourceID := range sources {
		count, err := repository.topUpSource(ctx, sourceID, largest)
		if err != nil {
			return added, err
		}
		added = added || count > 0
	}
	return added, nil
}

// The inner ORDER BY lets PostgreSQL go through the photos in their final order
// and stop after enough of them. An import that has just ended without a result is
// not tried again at once, whatever the reason was.
const newestToImport = `
	SELECT file.source_object_id::text
	FROM (
		SELECT * FROM carlina.source_objects AS file
		WHERE file.source_binding_id = $1::uuid AND ` + fileToImport + `
		ORDER BY file.modified_at DESC NULLS LAST, file.source_object_id
	) AS file
	JOIN carlina.source_bindings AS source ON source.source_binding_id = file.source_binding_id
	WHERE file.content_length BETWEEN 1 AND $2 AND ` + selectedFile + `
	  AND NOT EXISTS (
		SELECT FROM carlina.source_materializations AS import
		WHERE import.source_object_id = file.source_object_id AND import.source_version = file.version
		  AND (import.completed_at > clock_timestamp() - interval '1 minute' OR ` + importUnderWay + `)
	  )
	ORDER BY file.modified_at DESC NULLS LAST, file.source_object_id
	LIMIT $3`

func (repository *Repository) topUpSource(ctx context.Context, sourceID string, largest int64) (count int, err error) {
	err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := lockSource(ctx, transaction, sourceID); err != nil {
			return err
		}
		// Its owner can have lost the right to add photos in the meantime.
		var readable bool
		if err := transaction.QueryRow(ctx, `
			SELECT `+readableSource+` FROM carlina.source_bindings AS source WHERE source.source_binding_id = $1::uuid`,
			sourceID).Scan(&readable); err != nil || !readable {
			return err
		}
		rows, err := transaction.Query(ctx, newestToImport, sourceID, largest, importsAdded)
		if err != nil {
			return err
		}
		objectIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		count = len(objectIDs)
		for _, objectID := range objectIDs {
			if _, err := repository.requestImport(ctx, transaction, objectID, priorityImport); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("add photos to import: %w", err)
	}
	return count, nil
}

// lockSource comes before every other lock on something that belongs to a source.
func lockSource(ctx context.Context, transaction pgx.Tx, sourceID string) error {
	if _, err := transaction.Exec(ctx, `
		SELECT FROM carlina.source_bindings WHERE source_binding_id = $1::uuid FOR UPDATE`, sourceID); err != nil {
		return fmt.Errorf("lock source: %w", err)
	}
	return nil
}

// authorizeSource locks a source for somebody who may change something about it:
// its owner, and for a folder on the server everybody who may add photos to the
// library.
func authorizeSource(ctx context.Context, transaction pgx.Tx, sourceID, userID string) error {
	var found bool
	err := transaction.QueryRow(ctx, `
		SELECT TRUE FROM carlina.source_bindings AS source
		JOIN carlina.library_memberships AS member ON member.library_id = source.library_id AND member.user_id = $2::uuid
		JOIN carlina.users AS actor ON actor.user_id = member.user_id
		WHERE source.source_binding_id = $1::uuid AND actor.state = 'active' AND member.state = 'active'
		  AND member.role IN ('owner', 'manager', 'contributor')
		  AND (source.kind = 'local_readonly' OR source.created_by = member.user_id) AND `+readableSource+`
		FOR UPDATE OF source FOR SHARE OF member, actor`, sourceID, userID).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("authorize source: %w", err)
	}
	return nil
}

// importNow imports a photo before the others, also one that was given up.
func (repository *Repository) importNow(ctx context.Context, session identity.Session, sourceID, objectID string) (MaterializationResult, error) {
	if !uuidPattern.MatchString(sourceID) || !uuidPattern.MatchString(objectID) {
		return MaterializationResult{}, ErrInvalidInput
	}
	var result MaterializationResult
	err := pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := repository.validateSession(ctx, transaction, session); err != nil {
			return err
		}
		if err := authorizeSource(ctx, transaction, sourceID, session.User.ID); err != nil {
			return err
		}
		var mediaType string
		var bytes int64
		err := transaction.QueryRow(ctx, `
			UPDATE carlina.source_objects AS file SET failed_etag = NULL, failure = NULL, failed_at = NULL
			FROM carlina.source_bindings AS source
			WHERE file.source_object_id = $1::uuid AND file.source_binding_id = $2::uuid
			  AND source.source_binding_id = file.source_binding_id AND file.state = 'active'
			  AND file.mutation_state = 'active' AND `+selectedFile+`
			RETURNING COALESCE(file.media_type, ''), COALESCE(file.content_length, 0)`,
			objectID, sourceID).Scan(&mediaType, &bytes)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("find file to import: %w", err)
		}
		if bytes < 1 || !materializableMediaType(mediaType) {
			return ErrConflict
		}
		result, err = repository.requestImport(ctx, transaction, objectID, priorityWaited)
		return err
	})
	return result, err
}

// requestImport queues the import of the present version of a file, unless it is
// under way or done. The caller holds the lock on the source.
func (repository *Repository) requestImport(ctx context.Context, transaction pgx.Tx, objectID string, priority int16) (MaterializationResult, error) {
	var sourceID, libraryID, version string
	var grantID, accountID *string
	if err := transaction.QueryRow(ctx, `
		SELECT source_binding_id::text, source_grant_id::text, connector_account_id::text, library_id::text, version
		FROM carlina.source_objects WHERE source_object_id = $1::uuid FOR UPDATE`, objectID).Scan(
		&sourceID, &grantID, &accountID, &libraryID, &version); err != nil {
		return MaterializationResult{}, fmt.Errorf("lock file to import: %w", err)
	}
	var existing Materialization
	var underWay, done bool
	err := transaction.QueryRow(ctx, `
		SELECT `+importUnderWay+`, import.state = 'cached' AND file.handled_version IS NOT DISTINCT FROM file.version, `+importColumns+`
		FROM carlina.source_materializations AS import
		JOIN carlina.source_objects AS file ON file.source_object_id = import.source_object_id
		WHERE import.source_object_id = $1::uuid AND import.source_version = file.version`, objectID).Scan(
		append([]any{&underWay, &done}, existing.columns()...)...)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return MaterializationResult{}, fmt.Errorf("read earlier import: %w", err)
	}
	if underWay || done {
		return MaterializationResult{Materialization: existing}, nil
	}
	assetID, err := ensureSourceAsset(ctx, transaction, objectID, sourceID, grantID, accountID, libraryID)
	if err != nil {
		return MaterializationResult{}, err
	}
	importID := existing.ID
	if importID == "" {
		if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&importID); err != nil {
			return MaterializationResult{}, fmt.Errorf("allocate import: %w", err)
		}
	} else if _, err := transaction.Exec(ctx, `
		DELETE FROM carlina.source_revision_inputs WHERE materialization_id = $1::uuid`, importID); err != nil {
		return MaterializationResult{}, fmt.Errorf("forget earlier import: %w", err)
	}
	payload, err := json.Marshal(map[string]string{"source_id": sourceID, "materialization_id": importID})
	if err != nil {
		return MaterializationResult{}, fmt.Errorf("encode import job: %w", err)
	}
	job, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
		Queue: "source", Kind: ImportJobKind, Payload: payload, Priority: priority,
	})
	if err != nil {
		return MaterializationResult{}, fmt.Errorf("queue import: %w", err)
	}
	var requested Materialization
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_materializations AS import (
			materialization_id, source_object_id, source_binding_id, asset_id, library_id, materialization_job_id, source_version
		) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid, $7)
		ON CONFLICT (source_object_id, source_version) DO UPDATE
		SET materialization_job_id = EXCLUDED.materialization_job_id, state = 'requested', failure_code = NULL,
			cache_blob_id = NULL, revision_id = NULL, inspection_job_id = NULL, completed_at = NULL,
			updated_at = clock_timestamp()
		RETURNING `+importColumns, importID, objectID, sourceID, assetID, libraryID, job.Job.ID, version).Scan(
		requested.columns()...); err != nil {
		return MaterializationResult{}, fmt.Errorf("record import: %w", err)
	}
	return MaterializationResult{Materialization: requested, Created: existing.ID == "", Requeued: existing.ID != ""}, nil
}

func ensureSourceAsset(ctx context.Context, transaction pgx.Tx, objectID, bindingID string, grantID, connectorID *string,
	libraryID string) (string, error) {
	var assetID string
	err := transaction.QueryRow(ctx, `
		SELECT asset_id::text FROM carlina.source_assets
		WHERE source_object_id = $1::uuid
		FOR UPDATE`, objectID).Scan(&assetID)
	if err == nil {
		return assetID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("read source asset mapping: %w", err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.assets (library_id)
		VALUES ($1::uuid)
		RETURNING asset_id::text`, libraryID).Scan(&assetID); err != nil {
		return "", fmt.Errorf("create source catalog asset: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.source_assets (
			source_object_id, source_binding_id, source_grant_id, connector_account_id, library_id, asset_id
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid)
	`, objectID, bindingID, grantID, connectorID, libraryID, assetID); err != nil {
		return "", fmt.Errorf("create source asset mapping: %w", err)
	}
	return assetID, nil
}

// FailImport records that an import attempt failed because of the file. When no
// attempt is left, or none makes sense, the photo is given up until its file
// changes or somebody asks for it again. The code of the failure then says why.
// A scan may know the file by another ETag than the one that was tried. Then the
// photo is only put off.
func (coordinator *Coordinator) FailImport(ctx context.Context, lease jobs.Lease, etag string, failure jobs.Failure) (jobs.Job, error) {
	return coordinator.repository.endImport(ctx, lease, func(transaction pgx.Tx) (jobs.Job, error) {
		return coordinator.repository.jobs.FailTx(ctx, transaction, lease, failure)
	}, failure.Code, etag)
}

// CancelImport ends an import that is not wanted any more, or not as it was
// asked for. If the photo still has to come in, it is asked for again.
func (coordinator *Coordinator) CancelImport(ctx context.Context, lease jobs.Lease) (jobs.Job, error) {
	return coordinator.repository.endImport(ctx, lease, func(transaction pgx.Tx) (jobs.Job, error) {
		return coordinator.repository.jobs.CancelTx(ctx, transaction, lease)
	}, "cancelled", "")
}

func (repository *Repository) endImport(ctx context.Context, lease jobs.Lease, end func(pgx.Tx) (jobs.Job, error),
	reason, etag string) (job jobs.Job, err error) {
	err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		var sourceID, objectID, version sql.NullString
		err := transaction.QueryRow(ctx, `
			SELECT source_binding_id::text, source_object_id::text, source_version FROM carlina.source_materializations
			WHERE materialization_job_id = $1::uuid AND state = 'requested'`, lease.JobID).Scan(&sourceID, &objectID, &version)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if sourceID.Valid {
			if err := lockSource(ctx, transaction, sourceID.String); err != nil {
				return err
			}
		}
		if job, err = end(transaction); err != nil {
			return err
		}
		if !sourceID.Valid || (job.State != jobs.StateDead && job.State != jobs.StateCancelled) {
			return nil
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_materializations
			SET state = 'failed', failure_code = $2, completed_at = clock_timestamp(), updated_at = clock_timestamp()
			WHERE materialization_job_id = $1::uuid AND state = 'requested'`, lease.JobID, reason); err != nil {
			return err
		}
		if job.State == jobs.StateCancelled {
			return nil
		}
		// The next scan finds out what happened to a file that is not as expected.
		_, err = transaction.Exec(ctx, `
			WITH file AS (
				UPDATE carlina.source_objects
				SET failed_etag = $4, failure = $2, failed_at = clock_timestamp()
				WHERE source_object_id = $1::uuid AND version = $3 AND COALESCE(etag, '') = $4 RETURNING folder_id
			), folder AS (
				UPDATE carlina.source_folders AS folder SET listed_etag = `+sourcemutation.LookAgainSQL+`
				FROM file WHERE folder.folder_id = file.folder_id AND $5
			)
			UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp()
			WHERE source_binding_id = $6::uuid AND $5`, objectID, reason, version, etag,
			reason == failedMissing || reason == failedForbidden || reason == FailedChanged, sourceID)
		return err
	})
	if err != nil {
		return jobs.Job{}, fmt.Errorf("end import: %w", err)
	}
	return job, nil
}

// followRenames gives photos the present names of their files. Nothing else
// about a photo changes with its name.
func followRenames(ctx context.Context, transaction pgx.Tx, objectIDs []string) error {
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.asset_revisions AS revision
		SET source_filename = object.name
		FROM carlina.source_objects AS object
		JOIN carlina.source_assets AS source_asset ON source_asset.source_object_id = object.source_object_id
		JOIN carlina.assets AS asset ON asset.asset_id = source_asset.asset_id
		WHERE object.source_object_id = ANY($1::uuid[]) AND object.handled_version = object.version
		  AND revision.revision_id = asset.current_revision_id AND revision.source_filename <> object.name`,
		objectIDs); err != nil {
		return fmt.Errorf("rename photos: %w", err)
	}
	return nil
}

func validMaterializationETag(value string) bool {
	value = strings.TrimSpace(value)
	if len(value) < 2 || len(value) > 1024 || value[0] != '"' || value[len(value)-1] != '"' {
		return false
	}
	for index := 1; index < len(value)-1; index++ {
		character := value[index]
		if character == '"' || character < 0x21 || character == 0x7f {
			return false
		}
	}
	return true
}

func materializableMediaType(value string) bool {
	return imageformat.IsCanonicalMediaType(value)
}
