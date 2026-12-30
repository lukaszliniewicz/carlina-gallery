package source

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

type scanFolder struct {
	ID   string
	Path string
	// ExternalID is set in Nextcloud, where a folder can have moved since it was
	// put on the list.
	ExternalID string
	// External is true in external storage of Nextcloud, and Mount where such
	// storage begins.
	External, Mount bool
}

// knownFile is what the database knows about a file.
type knownFile struct {
	ID          string
	ExternalID  string
	Path        string
	ETag        string
	MediaType   string
	Bytes       int64
	ModifiedAt  *time.Time
	Permissions string
	Active      bool
	// Ours is false while the photo is in the trash of the gallery or on its way.
	// Then only the gallery decides about it.
	Ours bool
	// TrashedAt is set if the photo is in the trash, and not on its way.
	TrashedAt   *time.Time
	AbsentSince *time.Time
	Handled     bool
}

const knownFileColumns = `file.source_object_id::text, file.external_id, file.path, COALESCE(file.etag, ''),
	COALESCE(file.media_type, ''), COALESCE(file.content_length, 0), file.modified_at, COALESCE(file.permissions, ''),
	file.state = 'active', file.mutation_state = 'active',
	CASE WHEN file.mutation_state = 'trashed' THEN file.updated_at END, file.absent_since, file.handled_version IS NOT DISTINCT FROM file.version`

// fromNextcloud says that no scan has seen the file on the disk since its folder was
// changed over. Its time is that of Nextcloud, which has whole seconds only. The first
// scan that sees it gives it an ETag, also if that scan does not come to its end.
func (scan *scan) fromNextcloud(known knownFile) bool {
	return scan.compareWholeSeconds && known.ETag == ""
}

func (scan *scan) isKnown(known knownFile, file found) bool {
	return known.Active && known.Ours && known.AbsentSince == nil && known.Path == file.Path && known.ETag == file.ETag &&
		known.MediaType == file.MediaType && known.Permissions == file.Permissions && scan.sameContent(known, file)
}

func (scan *scan) sameContent(known knownFile, file found) bool {
	if known.Bytes == file.Bytes && scan.fromNextcloud(known) && known.ModifiedAt != nil && file.ModifiedAt != nil {
		return known.ModifiedAt.Truncate(time.Second).Equal(file.ModifiedAt.Truncate(time.Second))
	}
	return known.Bytes == file.Bytes && sameModified(known.ModifiedAt, file.ModifiedAt)
}

type knownFolder struct {
	ID          string
	ExternalID  string
	Path        string
	ETag        string
	External    bool
	AbsentSince *time.Time
}

func (known knownFolder) is(folder found) bool {
	return known.AbsentSince == nil && known.Path == folder.Path && known.ETag == folder.ETag && known.External == folder.External
}

// contents is what the database knows of one folder.
type contents struct {
	files   map[string]knownFile   // by identity
	folders map[string]knownFolder // by identity
	skipped skippedList
	// listed: the folder has been compared at its present ETag.
	listed bool
	// listedETag is empty if it has not been compared since something was missing.
	listedETag string
	readAt     time.Time
	// moved: the gallery has moved the folder or removed it since this scan began, or
	// is about to.
	moved bool
}

func (scan *scan) known(ctx context.Context, folder scanFolder) (contents, error) {
	known := contents{files: make(map[string]knownFile), folders: make(map[string]knownFolder)}
	err := scan.connection.QueryRow(ctx, `
		SELECT skipped, listed_etag IS NOT DISTINCT FROM etag, COALESCE(listed_etag, ''), clock_timestamp(), carlina.is_moving(source_binding_id, $2, $3)
		FROM carlina.source_folders WHERE folder_id = $1::uuid`, folder.ID, folder.Path, scan.startedAt).
		Scan(&known.skipped, &known.listed, &known.listedETag, &known.readAt, &known.moved)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && known.moved {
		return contents{moved: true}, nil
	}
	if err != nil {
		return contents{}, fmt.Errorf("read what is known of a folder: %w", err)
	}
	rows, err := scan.connection.Query(ctx, `
		SELECT `+knownFileColumns+` FROM carlina.source_objects AS file WHERE file.folder_id = $1::uuid`, folder.ID)
	if err == nil {
		var files []knownFile
		files, err = pgx.CollectRows(rows, pgx.RowToStructByPos[knownFile])
		for _, file := range files {
			known.files[file.ExternalID] = file
		}
	}
	if err != nil {
		return contents{}, fmt.Errorf("read the known files of a folder: %w", err)
	}
	rows, err = scan.connection.Query(ctx, `
		SELECT folder_id::text, external_id, path, etag, external_storage, absent_since
		FROM carlina.source_folders WHERE parent_id = $1::uuid AND NOT in_trash`, folder.ID)
	if err == nil {
		var folders []knownFolder
		folders, err = pgx.CollectRows(rows, pgx.RowToStructByPos[knownFolder])
		for _, inside := range folders {
			known.folders[inside.ExternalID] = inside
		}
	}
	if err != nil {
		return contents{}, fmt.Errorf("read the known folders in a folder: %w", err)
	}
	return known, nil
}

// compare brings the database up to date with one folder. What is known is read
// before the source is asked, because then it must be in the answer, or it is not
// there any more. A photo that is uploaded meanwhile was not known, so nobody can
// think that it is missing.
//
// It reports true if it left out a file or folder that may have replaced another one.
// This can be decided when the rest of the source has been looked at, with last set.
//
// An answer of Nextcloud can leave out something that is there. So a folder in
// which something is missing for the first time does not count as compared, and
// the next scan lists it again. The same goes for a folder with the file of a photo
// that the gallery is just moving to the trash or back.
func (scan *scan) compare(ctx context.Context, folder scanFolder, last bool) (held bool, err error) {
	known, err := scan.known(ctx, folder)
	if err != nil {
		return false, err
	}
	if known.moved {
		return false, scan.passOver(ctx, folder)
	}
	if err := scan.watch(folder); err != nil {
		return false, err
	}
	listing, err := scan.tree.List(ctx, folder.Path)
	if err == nil && folder.ExternalID != "" && folder.ExternalID != listing.folder.ExternalID {
		err = ErrNotFound // another folder is in its place
	}
	if err != nil {
		return false, scan.skip(ctx, folder, err)
	}
	if folder.Mount && len(listing.files)+len(listing.folders) == 0 && len(known.files)+len(known.folders) > 0 {
		return false, scan.leave(ctx, folder, skippedAway)
	}

	changed, moving := make([]found, 0), false
	listed := make(map[string]bool, len(listing.files))
	for _, file := range listing.files {
		listed[file.ExternalID] = true
		if known, exists := known.files[file.ExternalID]; exists && scan.isKnown(known, file) {
			continue
		}
		if scan.unfinished(file) {
			listing.unread[file.Path] = true
			continue
		}
		changed = append(changed, file)
	}
	if changed, err = scan.withoutTrashed(ctx, changed); err != nil {
		return false, err
	}
	for files := range slices.Chunk(changed, scanWrites) {
		if err := scan.write(ctx, func(tx pgx.Tx) error {
			files, err := scan.withoutMoved(ctx, tx, files, known.readAt)
			if err != nil {
				return err
			}
			someHeld, someMoving, err := scan.writeFiles(ctx, tx, folder, files, listed, known.readAt, last)
			held, moving = held || someHeld, moving || someMoving
			return err
		}); err != nil {
			return false, fmt.Errorf("record files: %w", err)
		}
	}

	ids, places := make(map[string]string, len(listing.folders)), make(map[string]bool, len(listing.folders))
	changed = changed[:0]
	for _, inside := range listing.folders {
		places[inside.Path] = true
		if known, exists := known.folders[inside.ExternalID]; exists && known.is(inside) {
			ids[inside.ExternalID] = known.ID
		} else {
			ids[inside.ExternalID] = ""
			changed = append(changed, inside)
		}
	}
	var wrapped map[string]bool
	if last {
		if wrapped, err = scan.wrapped(ctx, changed, known.folders, ids); err != nil {
			return false, err
		}
	}
	for folders := range slices.Chunk(changed, scanWrites) {
		if err := scan.write(ctx, func(tx pgx.Tx) error {
			folders, err := scan.withoutMoved(ctx, tx, folders, known.readAt)
			if err != nil {
				return err
			}
			folders, someHeld, err := scan.replaceFolders(ctx, tx, folders, known.folders, ids, wrapped, last)
			if err != nil {
				return err
			}
			held = held || someHeld
			return scan.writeFolders(ctx, tx, folder, folders, ids)
		}); err != nil {
			return false, fmt.Errorf("record folders: %w", err)
		}
	}

	var gone, goneFolders, gonePlaces, thereFolders []string
	missed := false // for the first time
	for _, id := range slices.Sorted(maps.Keys(known.files)) {
		file := known.files[id]
		if !file.Active || !file.Ours || listed[id] || listing.hides(file.Path) {
			continue
		}
		if file.AbsentSince == nil {
			gone = append(gone, file.ID)
		}
		missed = missed || scan.newlyAbsent(file.AbsentSince)
	}
	for _, id := range slices.Sorted(maps.Keys(known.folders)) {
		inside := known.folders[id]
		if _, there := ids[id]; there {
			continue
		}
		if listing.unread[inside.Path] {
			if inside.AbsentSince != nil {
				thereFolders = append(thereFolders, inside.ID)
			}
			continue
		}
		if inside.External && !folder.External && !places[inside.Path] {
			// Nextcloud does not list external storage that is out of reach.
			listing.skipped.add(skippedAway, inside.Path[strings.LastIndex(inside.Path, "/")+1:])
			continue
		}
		if inside.AbsentSince == nil {
			goneFolders, gonePlaces = append(goneFolders, inside.ID), append(gonePlaces, inside.Path)
		}
		missed = missed || scan.newlyAbsent(inside.AbsentSince)
	}
	for files := range slices.Chunk(gone, scanWrites) {
		if err := scan.write(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				UPDATE carlina.source_objects SET absent_since = clock_timestamp()
				WHERE source_object_id = ANY($1::uuid[]) AND folder_id = $2::uuid
				  AND state = 'active' AND mutation_state = 'active' AND absent_since IS NULL`, files, folder.ID)
			return err
		}); err != nil {
			return false, fmt.Errorf("mark files that are not there: %w", err)
		}
	}

	again := held || missed || moving
	// At the end, a file that is still held back waits for the next scan too.
	scan.again = scan.again || missed || (held && last)
	if !known.listed || again || len(listing.unread) > 0 || !slices.EqualFunc(known.skipped, listing.skipped, sameSkipped) ||
		scan.source.Kind != "local_readonly" {
		if err := scan.write(ctx, func(tx pgx.Tx) error {
			// The gallery can have moved one of them since the scan read what is known. In the
			// trash no scan looks for it, so nothing would take this back.
			if _, err := tx.Exec(ctx, `
				UPDATE carlina.source_folders AS folder SET absent_since = clock_timestamp()
				FROM unnest($1::uuid[], $3::text[]) AS gone (id, path)
				WHERE folder.folder_id = gone.id AND folder.path = gone.path AND folder.parent_id = $2::uuid AND folder.absent_since IS NULL`,
				goneFolders, folder.ID, gonePlaces); err != nil {
				return err
			}
			if err := scan.keepUnread(ctx, tx, folder, listing, thereFolders); err != nil {
				return err
			}
			// The ETag of the listing counts, not the one that was reported before:
			// something can have happened in between. If somebody has asked for another
			// look since then, this one does not count.
			_, err := tx.Exec(ctx, `
				UPDATE carlina.source_folders
				SET etag = $2, tried_at = CASE WHEN $3 THEN clock_timestamp() ELSE tried_at END, skipped = $4,
					listed_etag = CASE WHEN $3 THEN NULL WHEN COALESCE(listed_etag, '') <> $5 THEN listed_etag ELSE $2 END
				WHERE folder_id = $1::uuid`, folder.ID, listing.folder.ETag, again, listing.skipped, known.listedETag)
			return err
		}); err != nil {
			return false, fmt.Errorf("record that a folder was compared: %w", err)
		}
	}
	if scan.source.Kind == "local_readonly" {
		toList := listing.folders
		if last {
			toList = changed // the others have had their turn
		}
		for _, inside := range slices.Backward(toList) {
			if id := ids[inside.ExternalID]; id != "" { // or the gallery is moving it
				scan.waiting = append(scan.waiting, scanFolder{ID: id, Path: inside.Path})
			}
		}
	}
	return held, nil
}

// keepUnread notes that something is there, although it cannot be used at the moment.
// So it is not missing any more. An uploaded photo that no scan has found yet gets its
// place in this folder, even if it is further below, until its own can be read.
func (scan *scan) keepUnread(ctx context.Context, tx pgx.Tx, folder scanFolder, listing listing, folders []string) error {
	if len(listing.unread) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.source_folders SET absent_since = NULL
		WHERE folder_id = ANY($1::uuid[]) AND parent_id = $2::uuid`, folders, folder.ID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `
		UPDATE carlina.source_objects AS file SET folder_id = $2::uuid, absent_since = NULL
		WHERE file.source_binding_id = $1::uuid AND file.state = 'active' AND file.mutation_state = 'active'
		  AND (file.absent_since IS NOT NULL OR file.folder_id IS NULL) AND (file.folder_id = $2::uuid OR file.folder_id IS NULL)
		  AND EXISTS (SELECT FROM unnest($3::text[]) AS unread(path)
			WHERE file.path = unread.path OR starts_with(file.path, unread.path || '/'))`,
		scan.sourceID, folder.ID, slices.Sorted(maps.Keys(listing.unread)))
	return err
}

// newlyAbsent is true for what no complete scan has missed before.
func (scan *scan) newlyAbsent(since *time.Time) bool {
	return since == nil || !since.Before(scan.lastEnd)
}

func sameSkipped(first, second skippedEntry) bool {
	return first.Reason == second.Reason && first.Count == second.Count && slices.Equal(first.Examples, second.Examples)
}

// skip leaves out a folder that cannot be read, if the source as a whole can.
func (scan *scan) skip(ctx context.Context, folder scanFolder, problem error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if _, err := scan.coordinator.reach(ctx, scan.connection, scan.sourceID, scan.source, scan.tree); err != nil {
		return err
	}
	var moved bool
	if err := scan.connection.QueryRow(ctx, `SELECT carlina.is_moving($1::uuid, $2, $3)`, scan.sourceID, folder.Path, scan.startedAt).Scan(&moved); err != nil {
		return fmt.Errorf("read whether a folder has moved: %w", err)
	}
	if moved {
		return scan.passOver(ctx, folder)
	}
	reason := skippedUnreadable
	switch {
	case errors.Is(problem, nextcloud.ErrDAVForbidden), errors.Is(problem, ErrLocalUnsafe):
		reason = skippedForbidden
	case errors.Is(problem, nextcloud.ErrDAVNotFound), errors.Is(problem, ErrNotFound):
		reason = skippedMissing
	}
	return scan.leave(ctx, folder, reason)
}

// passOver leaves a folder that the gallery is moving, or has moved, to another scan.
func (scan *scan) passOver(ctx context.Context, folder scanFolder) error {
	scan.again = true
	if err := scan.write(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE carlina.source_folders SET tried_at = clock_timestamp() WHERE folder_id = $1::uuid`, folder.ID)
		return err
	}); err != nil {
		return fmt.Errorf("pass over a folder that has moved: %w", err)
	}
	return nil
}

// leave ends the look at a folder until the next scan. What is known of it stays.
// An empty name stands for the folder itself.
func (scan *scan) leave(ctx context.Context, folder scanFolder, reason string) error {
	var skipped skippedList
	skipped.add(reason, "")
	if err := scan.write(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE carlina.source_folders SET tried_at = clock_timestamp(), listed_etag = NULL, skipped = $2
			WHERE folder_id = $1::uuid`, folder.ID, skipped)
		return err
	}); err != nil {
		return fmt.Errorf("leave out a folder: %w", err)
	}
	return nil
}

// goneByPlace are the known folders that are not where they were, by that place.
func goneByPlace(known map[string]knownFolder, ids map[string]string) map[string]knownFolder {
	gone := make(map[string]knownFolder)
	for identity, old := range known {
		if _, there := ids[identity]; !there {
			gone[old.Path] = old
		}
	}
	return gone
}

// wrapped returns the folders that are gone, but are in the new one at their place, as
// after somebody has put a folder into another one with the same name. The scan has not
// been in there yet, because it does not know what the new one is.
func (scan *scan) wrapped(ctx context.Context, folders []found, known map[string]knownFolder, ids map[string]string) (map[string]bool, error) {
	wrapped := make(map[string]bool)
	gone := goneByPlace(known, ids)
	for _, folder := range folders {
		old, replaces := gone[folder.Path]
		if !replaces {
			continue
		}
		listing, err := scan.tree.List(ctx, folder.Path)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			continue // The scan finds out why when it goes there.
		}
		for _, inside := range listing.folders {
			if inside.ExternalID == old.ExternalID {
				wrapped[old.ExternalID] = true
			}
		}
	}
	return wrapped, nil
}

// replaceFolders is for new folders at the place of others that are gone. After somebody
// has restored a backup, or copied everything to a new disk, each folder has another
// identity. For people it is the same, and its address and the albums that show it have its
// ID. So the old one becomes the new one, but not before the rest of the source has been
// looked at: it can have moved, and then the new one is another folder. wrapped are those
// that have moved into the new one. It returns the folders that can be written now, and
// whether there are others.
func (scan *scan) replaceFolders(ctx context.Context, tx pgx.Tx, folders []found, known map[string]knownFolder, ids map[string]string,
	wrapped map[string]bool, last bool) (ready []found, held bool, err error) {
	gone := goneByPlace(known, ids)
	var identities []string
	for _, folder := range folders {
		if _, replaces := gone[folder.Path]; replaces {
			identities = append(identities, folder.ExternalID)
		}
	}
	if len(identities) == 0 {
		return folders, false, nil
	}
	rows, _ := tx.Query(ctx, `
		SELECT external_id FROM carlina.source_folders WHERE source_binding_id = $1::uuid AND external_id = ANY($2::text[])`, scan.sourceID, identities)
	moved, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, false, fmt.Errorf("read which folders are known: %w", err)
	}
	for _, folder := range folders {
		old, replaces := gone[folder.Path]
		if !replaces || wrapped[old.ExternalID] || slices.Contains(moved, folder.ExternalID) {
			ready = append(ready, folder)
			continue
		}
		ids[old.ExternalID] = "" // It is not gone.
		if !last {
			held = true
			continue
		}
		if _, err := tx.Exec(ctx, `
			UPDATE carlina.source_folders SET external_id = $2, listed_etag = NULL, tried_at = NULL
			WHERE folder_id = $1::uuid AND path = $3`, old.ID, folder.ExternalID, folder.Path); err != nil {
			return nil, false, fmt.Errorf("record that a folder was replaced: %w", err)
		}
		ready = append(ready, folder)
	}
	return ready, held, nil
}

func (scan *scan) writeFolders(ctx context.Context, tx pgx.Tx, parent scanFolder, folders []found, ids map[string]string) error {
	var identities, paths, etags []string
	var external []bool
	for _, folder := range folders {
		identities, paths = append(identities, folder.ExternalID), append(paths, folder.Path)
		etags, external = append(etags, folder.ETag), append(external, folder.External)
	}
	// Nextcloud changes the ETag of what a folder was moved out of and into, but
	// not its own. Everything below it has another path now. If this scan has
	// already asked for it at the old one, that does not count.
	rows, err := tx.Query(ctx, `
		INSERT INTO carlina.source_folders AS folder (source_binding_id, parent_id, external_id, path, etag, external_storage)
		SELECT $1::uuid, $2::uuid, found.* FROM unnest($3::text[], $4::text[], $5::text[], $6::boolean[]) AS found
		ON CONFLICT (source_binding_id, external_id) DO UPDATE
		SET parent_id = EXCLUDED.parent_id, path = EXCLUDED.path, etag = EXCLUDED.etag,
			external_storage = EXCLUDED.external_storage, absent_since = NULL, in_trash = false,
			listed_etag = CASE WHEN folder.path = EXCLUDED.path THEN folder.listed_etag END,
			tried_at = CASE WHEN folder.path = EXCLUDED.path THEN folder.tried_at END
		RETURNING folder.external_id, folder.folder_id::text`, scan.sourceID, parent.ID, identities, paths, etags, external)
	if err != nil {
		return err
	}
	var identity, id string
	_, err = pgx.ForEachRow(rows, []any{&identity, &id}, func() error {
		ids[identity] = id
		return nil
	})
	return err
}

// writeFiles stores files that are new, or not as the database knows them. In
// this order a file is:
//   - the photo with the same identity, wherever that was;
//   - the photo that was at this path with the same size and time, for example on
//     a new disk or after a backup was restored;
//   - the photo that was at this path, with new content, if its own file is gone:
//     many programs save by writing another file. After an upload there can be two,
//     and then it is the later one;
//   - a new photo.
func (scan *scan) writeFiles(ctx context.Context, tx pgx.Tx, folder scanFolder, files []found, listed map[string]bool,
	listedAt time.Time, last bool) (held, moving bool, err error) {
	var identities, paths []string
	for _, file := range files {
		identities, paths = append(identities, file.ExternalID), append(paths, file.Path)
	}
	if err := sourcemutation.ReturnFoundPhotos(ctx, tx, scan.sourceID, identities, listedAt); err != nil {
		return false, false, err
	}
	// A first scan begins with empty tables. A plan from then, or one that relies on
	// statistics, would soon read all files of the source each time. So this is
	// planned anew each time, and OFFSET 0 makes it one look-up per file.
	rows, err := tx.Query(ctx, `
		SELECT `+knownFileColumns+`
		FROM (
			SELECT known.* FROM unnest($2::text[]) AS found(external_id) CROSS JOIN LATERAL (
				SELECT * FROM carlina.source_objects
				WHERE source_binding_id = $1::uuid AND external_id = found.external_id OFFSET 0) AS known
			UNION ALL
			SELECT known.* FROM unnest($3::text[]) AS found(path) CROSS JOIN LATERAL (
				SELECT * FROM carlina.source_objects
				WHERE source_binding_id = $1::uuid AND path = found.path OFFSET 0) AS known
		) AS file
		ORDER BY file.state = 'active' DESC, file.missing_at DESC, file.updated_at DESC, file.source_object_id`, pgx.QueryExecModeCacheDescribe, scan.sourceID, identities, paths)
	if err != nil {
		return false, false, err
	}
	known, err := pgx.CollectRows(rows, pgx.RowToStructByPos[knownFile])
	if err != nil {
		return false, false, err
	}
	byIdentity, byPath := make(map[string]knownFile, len(known)), make(map[string][]knownFile)
	for _, file := range known {
		if _, twice := byIdentity[file.ExternalID]; twice {
			continue
		}
		byIdentity[file.ExternalID] = file
		// A file that is listed under another name now has left its old one.
		if file.Ours && !listed[file.ExternalID] {
			byPath[file.Path] = append(byPath[file.Path], file)
		}
	}

	var created, updated []found
	var updatedIDs, renewedIDs, displaced []string
	for _, file := range files {
		photo, exists := byIdentity[file.ExternalID]
		if exists && scan.fromNextcloud(photo) && photo.Handled && scan.sameContent(photo, file) {
			renewedIDs = append(renewedIDs, photo.ID) // Only the disk knows the fraction of the second.
		} else if !exists {
			others := byPath[file.Path]
			index := slices.IndexFunc(others, func(other knownFile) bool { return scan.sameContent(other, file) })
			switch {
			case index >= 0:
				photo, exists = others[index], true
				if photo.Handled {
					// The content is the same, but the file has a new identity or store
					// metadata. Keep what the photo shows and record the new observation.
					renewedIDs = append(renewedIDs, photo.ID)
				}
			case len(others) > 0 && others[0].Active:
				photo, exists = others[0], true
				if !last || scan.newlyAbsent(photo.AbsentSince) {
					held, displaced = true, append(displaced, photo.ID)
					continue
				}
			}
		}
		switch {
		case !exists:
			created = append(created, file)
		case photo.Ours:
			updated, updatedIDs = append(updated, file), append(updatedIDs, photo.ID)
		case photo.TrashedAt == nil || !photo.TrashedAt.Before(listedAt):
			moving = true // so this can be the file from before that
		}
	}

	if created, err = scan.withoutMoving(ctx, tx, created, listedAt); err != nil {
		return false, false, err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE carlina.source_objects SET absent_since = clock_timestamp()
		WHERE source_object_id = ANY($1::uuid[]) AND absent_since IS NULL`, displaced); err != nil {
		return false, false, err
	}
	values := columnsOf(updated)
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.source_objects AS file
		SET folder_id = $1::uuid, external_id = found.external_id, identity_kind = found.kind, path = found.path, name = found.name,
			etag = NULLIF(found.etag, ''), media_type = found.media_type, content_length = found.bytes,
			modified_at = found.modified_at, permissions = NULLIF(found.permissions, ''),
			state = 'active', missing_at = NULL, absent_since = NULL, updated_at = clock_timestamp(),
			failed_etag = CASE WHEN file.path = found.path THEN file.failed_etag END,
			failure = CASE WHEN file.path = found.path THEN file.failure END,
			failed_at = CASE WHEN file.path = found.path THEN file.failed_at END
		FROM unnest($2::uuid[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[], $9::bigint[], $10::timestamptz[], $11::text[])
			AS found(id, external_id, kind, path, name, etag, media_type, bytes, modified_at, permissions)
		WHERE file.source_object_id = found.id`, append([]any{folder.ID, updatedIDs}, values...)...); err != nil {
		return false, false, err
	}
	if len(renewedIDs) > 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE carlina.source_objects SET handled_version = version WHERE source_object_id = ANY($1::uuid[])`, renewedIDs); err != nil {
			return false, false, err
		}
	}
	if err := followRenames(ctx, tx, updatedIDs); err != nil {
		return false, false, err
	}
	rows, err = tx.Query(ctx, `
		INSERT INTO carlina.source_objects (
			source_binding_id, source_grant_id, connector_account_id, library_id, folder_id,
			external_id, identity_kind, path, name, etag, media_type, content_length, modified_at, permissions
		)
		SELECT $1::uuid, NULLIF($2, '')::uuid, NULLIF($3, '')::uuid, $4::uuid, $5::uuid,
			found.external_id, found.kind, found.path, found.name, NULLIF(found.etag, ''), found.media_type, found.bytes,
			found.modified_at, NULLIF(found.permissions, '')
		FROM unnest($6::text[], $7::text[], $8::text[], $9::text[], $10::text[], $11::text[], $12::bigint[], $13::timestamptz[], $14::text[])
			AS found(external_id, kind, path, name, etag, media_type, bytes, modified_at, permissions)
		RETURNING source_object_id::text, path`,
		append([]any{scan.sourceID, scan.source.GrantID, scan.source.ConnectorID, scan.libraryID, folder.ID}, columnsOf(created)...)...)
	if err != nil {
		return false, false, err
	}
	ids, stored := updatedIDs, make([]string, 0, len(updated)+len(created))
	for _, file := range updated {
		stored = append(stored, file.Path)
	}
	var id, path string
	if _, err := pgx.ForEachRow(rows, []any{&id, &path}, func() error {
		ids, stored = append(ids, id), append(stored, path)
		return nil
	}); err != nil {
		return false, false, err
	}
	if err := scan.decide(ctx, tx, ids, stored); err != nil {
		return false, false, err
	}
	return held, moving, photos.RefreshFiles(ctx, tx, ids)
}

// withoutTrashed leaves out files that are the same as one that is still in the trash of
// the gallery. In a snapshot of a Btrfs disk, a file has the identity of the original.
func (scan *scan) withoutTrashed(ctx context.Context, files []found) ([]found, error) {
	tree, local := scan.tree.(*localTree)
	if !local || len(files) == 0 {
		return files, nil
	}
	identities := make([]string, 0, len(files))
	for _, file := range files {
		identities = append(identities, file.ExternalID)
	}
	rows, _ := scan.connection.Query(ctx, `
		SELECT external_id, trash_path, etag FROM carlina.source_objects
		WHERE source_binding_id = $1::uuid AND external_id = ANY($2::text[]) AND mutation_state = 'trashed' AND trash_path IS NOT NULL`,
		scan.sourceID, identities)
	inTrash := make(map[string]bool)
	var identity, path, etag string
	if _, err := pgx.ForEachRow(rows, []any{&identity, &path, &etag}, func() error {
		file, err := tree.folder.look(path)
		left := errors.Is(err, ErrNotFound) || errors.Is(err, ErrChanged) || err == nil && file.ETag != etag
		inTrash[identity] = !left
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read which files are in the trash: %w", err)
	}
	return slices.DeleteFunc(files, func(file found) bool { return inTrash[file.ExternalID] }), nil
}

// withoutMoving leaves out files that only seem to be new, because the gallery is
// moving a photo out of the trash to this place, or has moved one from there into the
// trash since the folder was listed. The next scan sees what has become of them. Nobody
// asks for one at once, because a move can wait for a drive for days.
func (scan *scan) withoutMoving(ctx context.Context, tx pgx.Tx, files []found, listedAt time.Time) ([]found, error) {
	if scan.source.Kind != "local_readonly" || len(files) == 0 {
		return files, nil
	}
	paths := make([]string, 0, len(files))
	for _, file := range files {
		paths = append(paths, file.Path)
	}
	rows, _ := tx.Query(ctx, `
		SELECT moving_to FROM carlina.source_objects WHERE source_binding_id = $1::uuid AND moving_to = ANY($2::text[])
		UNION ALL
		SELECT path FROM carlina.source_objects
		WHERE source_binding_id = $1::uuid AND path = ANY($2::text[]) AND mutation_state = 'trashed' AND updated_at >= $3`,
		scan.sourceID, paths, listedAt)
	moving, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read which files are moving: %w", err)
	}
	return slices.DeleteFunc(files, func(file found) bool { return slices.Contains(moving, file.Path) }), nil
}

// withoutMoved leaves out files and folders that the gallery is moving, or has moved
// since the folder was listed. What it knows of them by now is newer than the listing,
// and on some disks a file would seem to be a new one at its old place.
func (scan *scan) withoutMoved(ctx context.Context, tx pgx.Tx, entries []found, listedAt time.Time) ([]found, error) {
	if len(entries) == 0 {
		return entries, nil
	}
	moved, err := movesSince(ctx, tx, scan.sourceID, &listedAt)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(entries), func(entry found) bool { return moved.covers(entry.Path) }), nil
}

// columnsOf turns files into one array per column.
func columnsOf(files []found) []any {
	var identities, kinds, paths, names, etags, mediaTypes, permissions []string
	var bytes []int64
	var times []*time.Time
	for _, file := range files {
		kind, _, _ := strings.Cut(file.ExternalID, ":")
		if strings.HasPrefix(kind, "local-") {
			kind = "local_statx"
		}
		identities, kinds = append(identities, file.ExternalID), append(kinds, kind)
		paths, names = append(paths, file.Path), append(names, file.Name)
		etags, mediaTypes = append(etags, file.ETag), append(mediaTypes, file.MediaType)
		bytes, times = append(bytes, file.Bytes), append(times, file.ModifiedAt)
		permissions = append(permissions, file.Permissions)
	}
	return []any{identities, kinds, paths, names, etags, mediaTypes, bytes, times, permissions}
}

// decide records whether the chosen folders of the source include some files.
func (scan *scan) decide(ctx context.Context, tx pgx.Tx, ids, paths []string) error {
	chosen := scan.source.chosen()
	var normalized, actions []string
	var rules []*int
	for _, path := range paths {
		relative, err := RootRelativeSelectionPath(chosen, path)
		if err != nil {
			return err
		}
		decision, err := scan.selection.Decide(relative)
		if err != nil {
			return err
		}
		var rule *int
		if decision.WinningRule != nil {
			rule = &decision.WinningRule.Ordinal
		}
		normalized, actions, rules = append(normalized, decision.Path), append(actions, string(decision.Action)), append(rules, rule)
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO carlina.source_selection_decisions AS decision (
			source_object_id, policy_id, source_binding_id, normalized_path, action, winning_rule_ordinal, evaluated_at)
		SELECT found.id, $1::uuid, $2::uuid, found.path, found.action, found.rule, clock_timestamp()
		FROM unnest($3::uuid[], $4::text[], $5::text[], $6::integer[]) AS found(id, path, action, rule)
		ON CONFLICT (source_object_id, policy_id) DO UPDATE
		SET normalized_path = EXCLUDED.normalized_path, action = EXCLUDED.action,
			winning_rule_ordinal = EXCLUDED.winning_rule_ordinal, evaluated_at = EXCLUDED.evaluated_at
		WHERE (decision.normalized_path, decision.action, decision.winning_rule_ordinal)
			IS DISTINCT FROM (EXCLUDED.normalized_path, EXCLUDED.action, EXCLUDED.winning_rule_ordinal)`,
		scan.policyID, scan.sourceID, ids, normalized, actions, rules)
	return err
}
