package source

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/managedpurge"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

// changingFolder is the open folder of a source for somebody who changes its files.
type changingFolder struct {
	coordinator *Coordinator
	sourceID    string
	source      sourceAccess
	tree        *localTree
	// same: it is certainly the folder that the gallery knows, and not an empty one
	// that is there while a drive is not.
	same bool
}

var (
	_ sourcemutation.Folders = (*Coordinator)(nil)
	_ managedpurge.Folders   = (*Coordinator)(nil)
)

// OpenFolder also opens the folder of a source that somebody has removed or closed for
// changes, because an earlier move can still have to be settled.
func (coordinator *Coordinator) OpenFolder(ctx context.Context, sourceID, identity string) (sourcemutation.Folder, error) {
	source, err := coordinator.accessTo(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	if source.Kind != "nextcloud_dav" {
		return coordinator.openChangingFolder(ctx, sourceID)
	}
	cloud, err := coordinator.openChangingCloud(ctx, sourceID, source, newCloudMemory())
	if err != nil {
		return nil, err
	}
	return &photoInCloudTrash{changingCloud: cloud, identity: identity}, nil
}

func (coordinator *Coordinator) accessTo(ctx context.Context, sourceID string) (source sourceAccess, err error) {
	err = coordinator.repository.pool.QueryRow(ctx, `
		SELECT `+sourceAccessColumns+` FROM carlina.source_bindings AS source`+sourceAccessJoins+`
		WHERE source.source_binding_id = $1::uuid`, sourceID).Scan(source.columns()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return source, ErrNotFound
	}
	if err != nil {
		return source, fmt.Errorf("read where a source is: %w", err)
	}
	return source, nil
}

func (coordinator *Coordinator) openChangingFolder(ctx context.Context, sourceID string) (*changingFolder, error) {
	source, err := coordinator.accessTo(ctx, sourceID)
	if err == nil && source.Kind != "local_readonly" {
		err = ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	folder := &changingFolder{coordinator: coordinator, sourceID: sourceID, source: source}
	folder.tree = &localTree{roots: coordinator.localRoots, rootID: source.RootReference, chosen: source.FolderPath}
	_, identity, err := folder.tree.Root(ctx)
	if err != nil {
		return nil, &CannotChange{Reason: sourcemutation.FolderAway, Cause: err}
	}
	folder.same = identity != "" && identity == folder.source.RootIdentity
	return folder, nil
}

func (folder *changingFolder) Close() { folder.tree.Close() }

// confirm makes sure that this is the right folder. A known file proves that by being
// there. Only if one is not there, somebody has to ask.
func (folder *changingFolder) confirm(ctx context.Context) error {
	if folder.same {
		return nil
	}
	_, err := folder.coordinator.reach(ctx, folder.coordinator.repository.pool, folder.sourceID, folder.source, folder.tree)
	var problem *unavailable
	if errors.As(err, &problem) {
		return &CannotChange{Reason: sourcemutation.FolderAway, Cause: err}
	}
	folder.same = err == nil
	return err
}

func (folder *changingFolder) FreeInTrash(path string, taken []string) (string, error) {
	return folder.Free(context.Background(), trashPlace(folder.source.FolderPath, path), taken)
}

func (folder *changingFolder) Free(_ context.Context, path string, taken []string) (string, error) {
	place, err := folder.tree.folder.free(path, taken)
	return place, cannotChange(err)
}

func (folder *changingFolder) Look(ctx context.Context, path, etag string) (identity string, err error) {
	file, err := folder.tree.folder.look(path)
	switch {
	case errors.Is(err, ErrNotFound):
		return "", folder.confirm(ctx)
	case errors.Is(err, ErrChanged), err == nil && file.ETag != etag:
		return "", nil
	}
	return file.ExternalID, err
}

func (folder *changingFolder) Move(ctx context.Context, from, to, etag string) error {
	_, err := folder.tree.folder.move(ctx, from, to, etag)
	if err == nil {
		folder.tree.folder.tidyTrash(from)
		return nil
	}
	if errors.Is(err, ErrNotFound) {
		if err := folder.confirm(ctx); err != nil {
			return err
		}
	}
	return cannotChange(err)
}

func (folder *changingFolder) PutBack(from, to string) error {
	return folder.tree.folder.putBack(from, to)
}

// trashedPhoto is a file in the trash together with its open folder.
type trashedPhoto struct {
	*fileInTrash
	folder *changingFolder
}

func (photo trashedPhoto) Close() {
	photo.fileInTrash.Close()
	photo.folder.Close()
}

// OpenInTrash implements managedpurge.Folders.
func (coordinator *Coordinator) OpenInTrash(ctx context.Context, sourceID, path string) (managedpurge.FileInTrash, error) {
	folder, err := coordinator.openChangingFolder(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	file, err := folder.tree.folder.openInTrash(ctx, path)
	if err == nil {
		return trashedPhoto{file, folder}, nil
	}
	defer folder.Close()
	if errors.Is(err, ErrNotFound) {
		return nil, folder.confirm(ctx)
	}
	return nil, cannotChange(err)
}

// trashPlace is where a file of a chosen folder goes in the trash of that folder.
func trashPlace(chosen, path string) string {
	return joinLocalPath(joinLocalPath(chosen, trashFolder), strings.TrimPrefix(strings.TrimPrefix(path, chosen), "/"))
}

// checkLocalTrash looks for every file in the trash of a folder on this server. As in
// the rest of a folder, one with the same size and time is the same file, for example
// after everything was copied to a new disk.
func (scan *scan) checkLocalTrash(ctx context.Context, tree *localTree, askedAt time.Time) error {
	type file struct {
		ID, Path, ETag string
		Bytes          int64
		ModifiedAt     *time.Time
		Emptied        bool
	}
	for last := (file{ID: "00000000-0000-0000-0000-000000000000"}); ; {
		rows, _ := scan.connection.Query(ctx, `
			SELECT source_object_id::text, trash_path, etag, content_length, modified_at, trash_emptied_at IS NOT NULL FROM carlina.source_objects
			WHERE source_binding_id = $1::uuid AND mutation_state = 'trashed' AND state = 'active' AND trash_path IS NOT NULL
			  AND source_object_id > $2::uuid
			ORDER BY source_object_id LIMIT $3`, scan.sourceID, last.ID, scanWrites)
		files, err := pgx.CollectRows(rows, pgx.RowToStructByPos[file])
		if err != nil {
			return fmt.Errorf("read what is in the trash: %w", err)
		}
		if len(files) == 0 {
			return scan.forgetEmptiedFolders(ctx, tree, askedAt)
		}
		last = files[len(files)-1]
		var different, etags []string
		var present []bool
		for _, file := range files {
			found, err := tree.folder.look(file.Path)
			if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrChanged) {
				continue
			}
			there := err == nil && found.Size == file.Bytes && sameModified(&found.ModifiedAt, file.ModifiedAt)
			if !there {
				found.ETag = file.ETag
			}
			if there == file.Emptied || found.ETag != file.ETag {
				different, etags, present = append(different, file.ID), append(etags, found.ETag), append(present, there)
			}
		}
		if len(different) == 0 {
			continue
		}
		if err := scan.write(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				UPDATE carlina.source_objects AS file
				SET etag = seen.etag, trash_emptied_at = CASE WHEN NOT seen.there THEN clock_timestamp() END
				FROM unnest($1::uuid[], $2::text[], $3::boolean[]) AS seen(id, etag, there)
				WHERE file.source_object_id = seen.id AND file.mutation_state = 'trashed' AND file.state = 'active' AND file.updated_at < $4`,
				different, etags, present, askedAt)
			return err
		}); err != nil {
			return fmt.Errorf("record what is no longer in the trash: %w", err)
		}
	}
}

// forgetEmptiedFolders is for folders that went to the trash as a whole and are not there
// any more, because everything in them has come back or is gone for good. One that is just
// coming back has left the trash as well, but keeps its row.
func (scan *scan) forgetEmptiedFolders(ctx context.Context, tree *localTree, askedAt time.Time) error {
	rows, _ := scan.connection.Query(ctx, `SELECT path FROM carlina.source_folders WHERE source_binding_id = $1::uuid AND in_trash`, scan.sourceID)
	paths, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("read which folders are in the trash: %w", err)
	}
	gone := slices.DeleteFunc(paths, func(path string) bool {
		_, err := tree.folder.at(path)
		return !errors.Is(err, ErrNotFound)
	})
	if len(gone) == 0 {
		return nil
	}
	return scan.write(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			DELETE FROM carlina.source_folders
			WHERE source_binding_id = $1::uuid AND in_trash AND path = ANY($2::text[]) AND NOT carlina.is_moving($1::uuid, path, $3)`, scan.sourceID, gone, askedAt)
		return err
	})
}

// PhotoReturned implements sourcemutation.Folders. The rules of a source can have
// changed while the photo was in the trash.
func (coordinator *Coordinator) PhotoReturned(ctx context.Context, tx pgx.Tx, fileID string) error {
	var sourceID, path string
	if err := tx.QueryRow(ctx, `
		SELECT source_binding_id::text, path FROM carlina.source_objects WHERE source_object_id = $1::uuid`, fileID).Scan(&sourceID, &path); err != nil {
		return fmt.Errorf("read a file that is back: %w", err)
	}
	rules, err := coordinator.rulesOf(ctx, tx, sourceID)
	if err != nil {
		return err
	}
	return coordinator.photosReturned(ctx, tx, rules, []string{fileID}, []string{path})
}

func (coordinator *Coordinator) photosReturned(ctx context.Context, tx pgx.Tx, rules *scan, fileIDs, paths []string) error {
	if err := rules.decide(ctx, tx, fileIDs, paths); err != nil {
		return fmt.Errorf("decide about files that are back: %w", err)
	}
	if err := photos.RefreshFiles(ctx, tx, fileIDs); err != nil {
		return err
	}
	rows, _ := tx.Query(ctx, `
		SELECT file.source_object_id::text
		FROM carlina.source_objects AS file JOIN carlina.source_bindings AS source USING (source_binding_id)
		WHERE file.source_object_id = ANY($1::uuid[]) AND `+fileToImport+` AND `+selectedFile, fileIDs)
	wanted, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("read which files to import that are back: %w", err)
	}
	for _, fileID := range wanted {
		if _, err := coordinator.repository.requestImport(ctx, tx, fileID, priorityWaited); err != nil {
			return err
		}
	}
	return nil
}

// rulesOf is as much of a scan as it takes to decide about a file.
func (coordinator *Coordinator) rulesOf(ctx context.Context, tx pgx.Tx, sourceID string) (*scan, error) {
	rules := &scan{coordinator: coordinator, sourceID: sourceID}
	if err := tx.QueryRow(ctx, `
		SELECT library_id::text, active_policy_id::text, root_reference, COALESCE(local_root_path, '')
		FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`, sourceID).Scan(
		&rules.libraryID, &rules.policyID, &rules.source.RootReference, &rules.source.FolderPath); err != nil {
		return nil, fmt.Errorf("read the rules of a source: %w", err)
	}
	policy, err := loadSelectionPolicy(ctx, tx, sourceID, rules.policyID)
	if err != nil {
		return nil, err
	}
	rules.selection, err = compileStoredSelection(policy)
	return rules, err
}
