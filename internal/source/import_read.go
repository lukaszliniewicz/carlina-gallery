package source

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
)

// Why the content of a file could not be imported. These codes are stored and
// shown to the owner of the source. The catalog adds those of photos that were
// fetched but cannot be read.
const (
	failedMissing    = "not_found"
	failedForbidden  = "not_permitted"
	FailedChanged    = "changed"
	FailedUnreadable = "unreadable"
	FailedBroken     = "broken"
)

// SourceInputAdmission reserves aggregate temporary-input capacity for the
// exact producer lease before source bytes are read. The acquisition pipeline
// may call Admit again while preparing the same lease; implementations must
// make that admission idempotent for the producer.
type SourceInputAdmission interface {
	Admit(context.Context, jobs.Lease, string, int64) error
}

// SourceInputOriginal is an authorized stream for reacquiring one immutable
// externally-owned revision. ExpectedSHA256 comes from that immutable revision;
// the caller must verify the complete stream before committing staged bytes.
type SourceInputOriginal struct {
	MaterializationOriginal
	RevisionID     string
	ExpectedSHA256 string
}

// sourceAccess is where a source is and what it takes to read from it.
type sourceAccess struct {
	Kind              string
	RootReference     string
	FolderPath        string
	DiskRootReference string
	DiskPath          string
	RootIdentity      string
	GrantID           string
	ConnectorID       string
	ConnectorUpdated  time.Time
	CanonicalUserID   string
	AuthorityRevision int64
}

// chosen is the path of the folder that somebody has chosen.
func (access sourceAccess) chosen() string { return cmp.Or(access.FolderPath, access.RootReference) }

const (
	sourceAccessColumns = `source.kind, source.root_reference, COALESCE(source.local_root_path, ''),
			COALESCE(source.disk_root_reference, ''), COALESCE(source.disk_path, ''),
			COALESCE((SELECT root.external_id FROM carlina.source_folders AS root
				WHERE root.source_binding_id = source.source_binding_id AND root.parent_id IS NULL), source.local_folder_identity),
			COALESCE(source.nextcloud_source_grant_id::text, ''),
			COALESCE(account.connector_account_id::text, ''),
			COALESCE(account.updated_at, 'epoch'), COALESCE(account.external_subject, ''),
			source.authority_revision`
	sourceAccessJoins = `
		LEFT JOIN carlina.source_grants AS source_grant ON source_grant.source_grant_id = source.nextcloud_source_grant_id
		LEFT JOIN carlina.connector_accounts AS account ON account.connector_account_id = source_grant.connector_account_id`
)

func (access *sourceAccess) columns() []any {
	return []any{&access.Kind, &access.RootReference, &access.FolderPath,
		&access.DiskRootReference, &access.DiskPath, &access.RootIdentity, &access.GrantID,
		&access.ConnectorID, &access.ConnectorUpdated, &access.CanonicalUserID, &access.AuthorityRevision}
}

// importTarget is a file that a job may read.
type importTarget struct {
	sourceAccess
	MaterializationID string
	SourceObjectID    string
	AssetID           string
	LibraryID         string
	BackendKey        string
	Path              string
	Name              string
	MediaType         string
	ETag              string
	Version           string
	Bytes             int64
	ModifiedAt        *time.Time
	RevisionID        string
	ExpectedSHA256    string
}

// importTargetSelect needs a join and a condition for the job, whose ID and lease
// are $2 to $4.
const (
	importTargetSelect = `
		SELECT import.materialization_id::text, file.source_object_id::text, asset.asset_id::text,
			asset.library_id::text, store.backend_key,
			file.path, file.name, COALESCE(file.media_type, ''), COALESCE(file.etag, ''), file.version,
			COALESCE(file.content_length, 0), file.modified_at,
			COALESCE(revision.revision_id::text, ''), COALESCE(revision.sha256, ''),
			` + sourceAccessColumns + `
		FROM carlina.source_materializations AS import
		JOIN carlina.source_objects AS file ON file.source_object_id = import.source_object_id
		JOIN carlina.source_bindings AS source ON source.source_binding_id = file.source_binding_id
		JOIN carlina.assets AS asset ON asset.asset_id = import.asset_id
		JOIN carlina.libraries AS library ON library.library_id = asset.library_id
		JOIN carlina.stores AS store ON store.store_id = library.preview_store_id
		LEFT JOIN carlina.asset_revisions AS revision ON revision.revision_id = import.revision_id` + sourceAccessJoins + `
		JOIN carlina.jobs AS job ON job.job_id = $2::uuid AND job.state = 'running' AND job.lease_owner = $3
		 AND job.lease_token = $4::uuid AND job.lease_expires_at > clock_timestamp() AND job.cancel_requested_at IS NULL`
	importTargetWhere = ` AND file.state = 'active' AND file.mutation_state = 'active'
		  AND asset.state = 'active' AND store.kind = 'local' AND store.state = 'active'
		  AND ` + readableSource + ` AND ` + selectedFile
)

func (repository *Repository) loadImportTarget(ctx context.Context, lease jobs.Lease, query, id string) (importTarget, error) {
	if !uuidPattern.MatchString(id) || !uuidPattern.MatchString(lease.JobID) || !uuidPattern.MatchString(lease.Token) {
		return importTarget{}, ErrNotFound
	}
	var target importTarget
	err := repository.pool.QueryRow(ctx, importTargetSelect+query+importTargetWhere,
		id, lease.JobID, lease.WorkerID, lease.Token).Scan(append([]any{
		&target.MaterializationID, &target.SourceObjectID, &target.AssetID, &target.LibraryID, &target.BackendKey,
		&target.Path, &target.Name, &target.MediaType, &target.ETag, &target.Version, &target.Bytes, &target.ModifiedAt,
		&target.RevisionID, &target.ExpectedSHA256}, target.columns()...)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return importTarget{}, ErrNotFound
	}
	if err != nil {
		return importTarget{}, fmt.Errorf("load file to import: %w", err)
	}
	return target, nil
}

// OpenMaterialization opens the file that an import is for. The answer is
// ErrNotFound if the photo is not wanted any more, or not in this version.
func (coordinator *Coordinator) OpenMaterialization(ctx context.Context, lease jobs.Lease,
	materializationID string) (MaterializationOriginal, error) {
	target, err := coordinator.repository.loadImportTarget(ctx, lease, `
		WHERE import.materialization_id = $1::uuid AND import.materialization_job_id = job.job_id
		  AND job.kind = '`+ImportJobKind+`' AND import.state = 'requested' AND import.source_version = file.version`,
		materializationID)
	if err != nil {
		return MaterializationOriginal{}, err
	}
	return coordinator.openImportTarget(ctx, lease, target)
}

// OpenSourceInput opens the file of a photo again whose temporary copy is gone.
func (coordinator *Coordinator) OpenSourceInput(ctx context.Context, lease jobs.Lease,
	revisionID string) (SourceInputOriginal, error) {
	target, err := coordinator.repository.loadImportTarget(ctx, lease, `
		JOIN carlina.source_revision_inputs AS input
		  ON input.revision_id = $1::uuid AND input.acquisition_job_id = job.job_id
		WHERE import.materialization_id = input.materialization_id AND job.kind = 'source.input'
		  AND import.state = 'cached' AND revision.state IN ('pending_metadata', 'ready')
		  AND revision.revision_id = input.revision_id
		  AND file.version IN (import.source_version, file.handled_version)
		  AND file.content_length = revision.byte_length AND file.media_type = revision.media_type`, revisionID)
	if err != nil {
		return SourceInputOriginal{}, err
	}
	original, err := coordinator.openImportTarget(ctx, lease, target)
	return SourceInputOriginal{MaterializationOriginal: original,
		RevisionID: target.RevisionID, ExpectedSHA256: target.ExpectedSHA256}, err
}

func (coordinator *Coordinator) openImportTarget(ctx context.Context, lease jobs.Lease, target importTarget) (MaterializationOriginal, error) {
	// A failure is recorded for the version of the file that comes with it.
	original := MaterializationOriginal{
		MaterializationID: target.MaterializationID, SourceObjectID: target.SourceObjectID,
		AssetID: target.AssetID, LibraryID: target.LibraryID, BackendKey: target.BackendKey,
		Name: target.Name, MediaType: target.MediaType, Version: target.Version, ETag: target.ETag, Bytes: target.Bytes,
	}
	largest, err := coordinator.largestFile(ctx)
	if err != nil {
		return original, err
	}
	if target.Bytes > largest {
		return original, ErrTooLarge
	}
	if target.Bytes < 1 || !validMaterializationETag(target.ETag) || !materializableMediaType(target.MediaType) {
		return original, &ImportFault{Code: FailedUnreadable, cause: ErrConflict}
	}
	if coordinator.sourceInputAdmission != nil {
		if err := coordinator.sourceInputAdmission.Admit(ctx, lease, target.BackendKey, target.Bytes); err != nil {
			return original, err
		}
	}
	if target.Kind == "local_readonly" {
		file, err := coordinator.localRoots.openFile(target.RootReference, target.FolderPath, target.Path, target.ETag)
		if err != nil {
			return original, sourceFault(err)
		}
		original.Body = &importedFile{ReadCloser: file}
		return original, nil
	}
	credential, binding, err := coordinator.sourceCredential(ctx, target.sourceAccess)
	defer clearBytes(credential.AppPassword)
	if err != nil {
		return original, err
	}
	if file := coordinator.openDiskCopy(ctx, target.sourceAccess, target.Path, target.Bytes, target.ModifiedAt); file != nil {
		original.Body = &importedFile{ReadCloser: file}
		original.Publication = NextcloudPublication{binding: binding}
		return original, nil
	}
	body, err := coordinator.openNextcloudFileWithCredential(ctx, target, credential, binding)
	if err != nil {
		return original, err
	}
	original.Body, original.Publication = &importedFile{ReadCloser: body}, NextcloudPublication{binding: binding}
	return original, nil
}

// openNextcloudFileWithCredential waits for a free connection to read the file
// from WebDAV. Closing the body gives it back.
func (coordinator *Coordinator) openNextcloudFileWithCredential(ctx context.Context, target importTarget,
	credential identity.ConnectorCredential, binding nextcloudBinding,
) (io.ReadCloser, error) {
	remoteContext, cancelRemote := context.WithTimeout(ctx, coordinator.originalTimeout)
	if err := coordinator.acquireRemote(remoteContext); err != nil {
		cancelRemote()
		return nil, sourceFault(err)
	}
	release := newOriginalRelease(cancelRemote, coordinator.releaseRemote)
	reader := davBindingReader{client: binding.DAV(), user: target.CanonicalUserID,
		login: credential.LoginName, password: credential.AppPassword}
	response, err := reader.Open(remoteContext, pinnedReadRequest{Method: http.MethodGet, Path: target.Path,
		ExpectedETag: target.ETag, ExpectedBytes: target.Bytes})
	if err != nil {
		release()
		if errors.Is(err, nextcloud.ErrUnauthorized) {
			return nil, coordinator.passwordRejected(ctx, target.sourceAccess, binding)
		}
		return nil, sourceFault(err)
	}
	body := &originalReadCloser{ReadCloser: response.Body, release: release,
		stopRelease: context.AfterFunc(remoteContext, release)}
	if response.StatusCode != http.StatusOK || response.ContentLength != target.Bytes ||
		!sameModified(target.ModifiedAt, response.ModifiedAt) {
		_ = body.Close()
		return nil, &ImportFault{Code: FailedChanged, cause: ErrChanged}
	}
	return body, nil
}

// passwordRejected records that Nextcloud refused an app password, so that its
// owner is asked for another one. For everybody else, the file is not there.
func (coordinator *Coordinator) passwordRejected(ctx context.Context, source sourceAccess, binding nextcloudBinding) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := pgx.BeginFunc(ctx, coordinator.repository.pool, func(tx pgx.Tx) error {
		if err := publish(ctx, tx, binding); err != nil {
			return err
		}
		_, err := refusePassword(ctx, tx, source)
		return err
	}); err != nil {
		return err
	}
	return ErrNotFound
}

// rejected returns the error of a request that somebody made for themselves. If
// Nextcloud has refused the app password, the account needs another one, and nobody
// asks with this one again.
func (coordinator *Coordinator) rejected(ctx context.Context, credential identity.ConnectorCredential, binding nextcloudBinding, err error) error {
	if errors.Is(err, nextcloud.ErrUnauthorized) {
		if recordErr := coordinator.passwordRejected(ctx, sourceAccess{ConnectorID: credential.Account.ID, ConnectorUpdated: credential.Account.UpdatedAt}, binding); !errors.Is(recordErr, ErrNotFound) {
			return errors.Join(err, recordErr)
		}
	}
	return err
}

// ImportFault is an error of the source: it did not give the file away. An error
// of the gallery itself, such as a full disk, never becomes one.
type ImportFault struct {
	// Code says what is wrong with the file. It is empty if the source as a whole
	// may be out of reach.
	Code  string
	cause error
}

func (fault *ImportFault) Error() string { return "the source did not deliver a file" }
func (fault *ImportFault) Unwrap() error { return fault.cause }

func sourceFault(err error) error {
	fault := &ImportFault{cause: err}
	switch {
	case errors.Is(err, nextcloud.ErrDAVPrecondition), errors.Is(err, ErrChanged):
		fault.Code = FailedChanged
	case errors.Is(err, nextcloud.ErrDAVNotFound), errors.Is(err, ErrNotFound):
		fault.Code = failedMissing
	case errors.Is(err, nextcloud.ErrDAVForbidden), errors.Is(err, ErrLocalUnsafe), errors.Is(err, ErrLocalPath):
		fault.Code = failedForbidden
	}
	return fault
}

// importedFile marks an error while reading as one of the source.
type importedFile struct{ io.ReadCloser }

func (file *importedFile) Read(buffer []byte) (int, error) {
	count, err := file.ReadCloser.Read(buffer)
	if err != nil && !errors.Is(err, io.EOF) {
		err = sourceFault(err)
	}
	return count, err
}
