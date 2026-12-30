package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/announce"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

const folderUploadPrefix = "local_folder:"

var _ FolderUploads = (*Coordinator)(nil)

// FolderUploadDestinations implements FolderUploads.
func (coordinator *Coordinator) FolderUploadDestinations(ctx context.Context, session identity.Session) ([]UploadDestination, error) {
	var destinations []UploadDestination
	err := pgx.BeginFunc(ctx, coordinator.repository.pool, func(tx pgx.Tx) error {
		if err := coordinator.repository.validateSession(ctx, tx, session); err != nil {
			return err
		}
		rows, _ := tx.Query(ctx, `
			SELECT library.library_id::text, library.name, folder.folder_id::text, folder.path, source.root_reference
			FROM carlina.source_bindings AS source
			JOIN carlina.source_folders AS folder ON folder.source_binding_id = source.source_binding_id AND folder.parent_id IS NULL
			JOIN carlina.libraries AS library ON library.library_id = source.library_id
			JOIN carlina.library_memberships AS member ON member.library_id = library.library_id AND member.user_id = $1::uuid
			WHERE source.kind = 'local_readonly' AND source.may_change AND `+readableSource+`
			  AND member.state = 'active' AND member.role IN ('owner', 'manager', 'contributor')
			ORDER BY library.name, folder.path, folder.folder_id`, session.User.ID)
		var destination UploadDestination
		var folder, rootID string
		_, err := pgx.ForEachRow(rows, []any{&destination.LibraryID, &destination.LibraryName, &destination.FolderID, &folder, &rootID}, func() error {
			destination.FolderName = path.Base(folder)
			if folder == "/" {
				root, _ := coordinator.localRoots.Root(rootID)
				destination.FolderName = root.Label
			}
			destinations = append(destinations, destination)
			return nil
		})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list the folders for uploads: %w", err)
	}
	return destinations, nil
}

// ResolveFolderUpload implements FolderUploads.
func (coordinator *Coordinator) ResolveFolderUpload(ctx context.Context, session identity.Session, input UploadTargetInput) (UploadTarget, error) {
	var target UploadTarget
	err := pgx.BeginFunc(ctx, coordinator.repository.pool, func(tx pgx.Tx) (err error) {
		target, _, err = coordinator.lockFolderUpload(ctx, tx, session, input)
		return err
	})
	return target, err
}

// lockFolderUpload finds out where a new file goes, if the person may put it there and
// the rules of the source do not leave it out.
func (coordinator *Coordinator) lockFolderUpload(ctx context.Context, tx pgx.Tx, session identity.Session, input UploadTargetInput) (UploadTarget, *scan, error) {
	sourceID, found := strings.CutPrefix(input.DestinationID, folderUploadPrefix)
	if !found || !uuidPattern.MatchString(sourceID) || input.Filename == "" || len(input.Filename) > maximumLocalNameBytes ||
		strings.Contains(input.Filename, "/") || input.Filename == trashFolder || strings.HasSuffix(input.Filename, partSuffix) {
		return UploadTarget{}, nil, ErrInvalidInput
	}
	// In a folder, only its name says what a file is. A scan would leave this one out.
	if _, known := imageformat.FromFilename(input.Filename); !known {
		return UploadTarget{}, nil, ErrInvalidInput
	}
	if err := coordinator.repository.validateSession(ctx, tx, session); err != nil {
		return UploadTarget{}, nil, err
	}
	if err := authorizeSource(ctx, tx, sourceID, session.User.ID); err != nil {
		return UploadTarget{}, nil, err
	}
	var mayChange bool
	if err := tx.QueryRow(ctx, `
		SELECT may_change FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`, sourceID).Scan(&mayChange); err != nil {
		return UploadTarget{}, nil, fmt.Errorf("read whether a folder may change: %w", err)
	}
	if !mayChange {
		return UploadTarget{}, nil, ErrForbidden
	}
	rules, err := coordinator.rulesOf(ctx, tx, sourceID)
	if err != nil {
		return UploadTarget{}, nil, err
	}
	target := UploadTarget{DestinationID: input.DestinationID, SourceBindingID: sourceID, LibraryID: rules.libraryID,
		RelativeChild: input.RelativeChild, Filename: input.Filename, ParentPath: rules.source.FolderPath}
	if input.RelativeChild != "/" {
		target.ParentPath = joinLocalPath(target.ParentPath, strings.TrimPrefix(input.RelativeChild, "/"))
	}
	target.FinalPath = joinLocalPath(target.ParentPath, target.Filename)
	if _, err := NormalizeLocalSourcePath(target.FinalPath); err != nil {
		return UploadTarget{}, nil, ErrInvalidInput
	}
	relative, err := RootRelativeSelectionPath(rules.source.FolderPath, target.FinalPath)
	if err != nil {
		return UploadTarget{}, nil, err
	}
	decision, err := rules.selection.Decide(relative)
	if err != nil {
		return UploadTarget{}, nil, err
	}
	if !decision.Included {
		return UploadTarget{}, nil, errUploadExcluded
	}
	return target, rules, nil
}

// WriteUpload implements FolderUploads.
func (coordinator *Coordinator) WriteUpload(ctx context.Context, target UploadTarget, part string, content io.Reader,
	ready func(etag string, bytes int64, sha256 string) error,
) error {
	folder, err := coordinator.openChangingFolder(ctx, target.SourceBindingID)
	if err != nil {
		return err
	}
	defer folder.Close()
	// The empty place of a drive that is not there takes files, too.
	if err := folder.confirm(ctx); err != nil {
		return err
	}
	return cannotChange(folder.tree.folder.add(target.FinalPath, part, content, func(file LocalEntry, digest string) error {
		return ready(file.ETag, file.Size, digest)
	}))
}

// HasUpload implements FolderUploads.
func (coordinator *Coordinator) HasUpload(ctx context.Context, target UploadTarget, etag string) (bool, error) {
	folder, err := coordinator.openChangingFolder(ctx, target.SourceBindingID)
	if err != nil {
		return false, err
	}
	defer folder.Close()
	identity, err := folder.Look(ctx, target.FinalPath, etag)
	return identity != "", err
}

// RemovePart implements FolderUploads.
func (coordinator *Coordinator) RemovePart(ctx context.Context, sourceID, finalPath, part string) error {
	folder, err := coordinator.openChangingFolder(ctx, sourceID)
	if err != nil {
		return err
	}
	defer folder.Close()
	return cannotChange(folder.tree.folder.removePart(joinLocalPath(path.Dir(finalPath), part)))
}

// RecordFolderUpload implements FolderUploads. It does what a scan would do later, so
// that the photo is there at once.
func (coordinator *Coordinator) RecordFolderUpload(ctx context.Context, session identity.Session, target UploadTarget,
	etag, requestID string,
) (UploadReconcileResult, error) {
	folder, err := coordinator.openChangingFolder(ctx, target.SourceBindingID)
	if err != nil {
		return UploadReconcileResult{}, err
	}
	defer folder.Close()
	return database.Retry(ctx, func() (result UploadReconcileResult, err error) {
		err = pgx.BeginTxFunc(ctx, coordinator.repository.pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
			current, rules, err := coordinator.lockFolderUpload(ctx, tx, session, UploadTargetInput{
				DestinationID: target.DestinationID, RelativeChild: target.RelativeChild, Filename: target.Filename})
			if err != nil {
				return err
			}
			if current != target {
				return ErrConflict
			}
			// A scan or a move can have had the source until now, and the file with it.
			file, err := folder.tree.folder.look(target.FinalPath)
			if errors.Is(err, ErrNotFound) || err == nil && file.ETag != etag {
				return ErrChanged // The next scan finds it where it is now.
			}
			if err != nil {
				return err
			}
			if result.SourceObjectID, err = rules.storeUpload(ctx, tx, file); err != nil {
				return err
			}
			if err := announce.Write(ctx, tx, target.SourceBindingID, announce.Change{To: file.Path}); err != nil {
				return err
			}
			if result.Materialization, err = coordinator.repository.requestImport(ctx, tx, result.SourceObjectID, priorityWaited); err != nil {
				return err
			}
			return insertAudit(ctx, tx, session, target.LibraryID, "source.upload_reconciled", "source_object", result.SourceObjectID, requestID,
				map[string]any{"destination_id": target.DestinationID, "byte_length": file.Size})
		})
		return result, err
	})
}

// storeUpload stores a file that the gallery has just written, and returns its ID. A
// scan can have done that already.
func (scan *scan) storeUpload(ctx context.Context, tx pgx.Tx, file LocalEntry) (fileID string, err error) {
	format, err := imageformat.Resolve(file.Name, "")
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	err = tx.QueryRow(ctx, `
		SELECT source_object_id::text FROM carlina.source_objects
		WHERE source_binding_id = $1::uuid AND external_id = $2 AND path = $3 AND etag = $4 AND state = 'active' AND mutation_state = 'active'`,
		scan.sourceID, file.ExternalID, file.Path, file.ETag).Scan(&fileID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("look for an uploaded file: %w", err)
	}
	if err := sourcemutation.ClearPlaces(ctx, tx, scan.sourceID, []string{fileID}, []string{file.ExternalID}, []string{file.Path}); err != nil {
		return "", err
	}
	if fileID == "" {
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.source_objects (
				source_binding_id, library_id, folder_id, external_id, identity_kind, path, name, etag, media_type, content_length, modified_at)
			VALUES ($1::uuid, $2::uuid, (
				SELECT folder_id FROM carlina.source_folders
				WHERE source_binding_id = $1::uuid AND path = $3 AND absent_since IS NULL LIMIT 1),
				$4, 'local_statx', $5, $6, $7, $8, $9, $10)
			RETURNING source_object_id::text`, scan.sourceID, scan.libraryID, path.Dir(file.Path), file.ExternalID, file.Path, file.Name,
			file.ETag, format.MIME, file.Size, file.ModifiedAt).Scan(&fileID); err != nil {
			return "", fmt.Errorf("store an uploaded file: %w", err)
		}
	}
	if err := scan.decide(ctx, tx, []string{fileID}, []string{file.Path}); err != nil {
		return "", fmt.Errorf("decide about an uploaded file: %w", err)
	}
	return fileID, photos.RefreshFiles(ctx, tx, []string{fileID})
}
