package source

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/announce"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

// moveKind says what a fileMove is about, as in the database.
type moveKind string

const (
	moveFiles   moveKind = "files"
	moveFolder  moveKind = "folder"
	moveTrash   moveKind = "trash"
	moveRestore moveKind = "restore"
)

// timeToMove is how long somebody works on a move, and how long after that something can
// still happen that they have asked for. Nobody else touches the files until both are
// over. Then a scan finds out what has become of them. Nextcloud goes on with a request
// also when nobody waits for the answer any more.
func timeToMove(kind string) (work, late time.Duration) {
	if kind == "nextcloud_dav" {
		return 5 * time.Minute, 10 * time.Minute
	}
	return 2 * time.Minute, 0
}

// changingSource changes the files and folders of a source, named by their paths there.
type changingSource interface {
	// Names are those of everything in a folder, also of what the gallery leaves out.
	Names(ctx context.Context, folder string) ([]string, error)
	// At describes a file or folder, or returns ErrNotFound. ErrChanged means that
	// something else is there.
	At(ctx context.Context, path string) (LocalEntry, error)
	// Walk calls visit for everything below a folder. In the trash of Nextcloud nothing
	// has an ETag.
	Walk(ctx context.Context, folder string, visit func(LocalEntry) error) error
	MakeFolder(ctx context.Context, path string) (LocalEntry, error)
	// RemoveFolder returns ErrChanged if something is in the folder.
	RemoveFolder(ctx context.Context, path string) error
	// Move gives what has this mark another place. It never replaces anything, and does
	// not begin when ctx is over.
	Move(ctx context.Context, from, to, mark string) error
	// PlaceInTrash is where a folder goes in the trash, but none of the places that are
	// taken although nothing is there.
	PlaceInTrash(path, mark string, taken []string) (string, error)
	// Elsewhere is where something is that has left the trash and not arrived, or empty.
	Elsewhere(ctx context.Context, mark string) (string, error)
	// Publish comes first in a transaction that stores what has become of the files.
	Publish(ctx context.Context, tx pgx.Tx) error
	Close()
}

var _ changingSource = (*changingFolder)(nil)

// openChanging opens a source for changes, and makes sure that it is there.
func (coordinator *Coordinator) openChanging(ctx context.Context, sourceID string) (changingSource, error) {
	return coordinator.openWithMemory(ctx, sourceID, newCloudMemory())
}

func (coordinator *Coordinator) openWithMemory(ctx context.Context, sourceID string, memory *cloudMemory) (changingSource, error) {
	source, err := coordinator.accessTo(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	if source.Kind == "nextcloud_dav" {
		return coordinator.openChangingCloud(ctx, sourceID, source, memory)
	}
	folder, err := coordinator.openChangingFolder(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	// The empty place of a drive that is not there takes files, too.
	if err := folder.confirm(ctx); err != nil {
		folder.Close()
		return nil, err
	}
	return folder, nil
}

func (folder *changingFolder) Names(_ context.Context, directory string) ([]string, error) {
	return folder.tree.folder.names(directory)
}

func (folder *changingFolder) At(_ context.Context, path string) (LocalEntry, error) {
	return folder.tree.folder.at(path)
}

func (folder *changingFolder) Walk(ctx context.Context, directory string, visit func(LocalEntry) error) error {
	return folder.tree.folder.walk(ctx, directory, visit)
}

func (folder *changingFolder) MakeFolder(_ context.Context, path string) (LocalEntry, error) {
	return folder.tree.folder.makeFolder(path)
}

func (folder *changingFolder) RemoveFolder(_ context.Context, path string) error {
	return folder.tree.folder.removeFolder(path)
}

func (folder *changingFolder) PlaceInTrash(path, _ string, taken []string) (string, error) {
	return folder.FreeInTrash(path, taken)
}

// Elsewhere finds nothing, because here a folder leaves the trash in one step.
func (*changingFolder) Elsewhere(context.Context, string) (string, error) { return "", nil }

func (*changingFolder) Publish(context.Context, pgx.Tx) error { return nil }

// fileMove is something that moves as a whole or not at all: a photo with the files that
// belong to it, or a folder. Each part has a step of its own. If one of them cannot be
// done, the others go back, also when somebody dies in between. Going on instead would
// need the reason to go away by itself: a name that is taken, or a file that has changed,
// can stay like that. And the photos are where people have left them, so a change that
// has not come to an end looks like one that has not begun.
type fileMove struct {
	ID       string
	SourceID string
	Kind     moveKind
	Actor    sourcemutation.Actor
	Parts    []movedPart
	// Entry is for the log when everything has moved. An undo has none.
	Entry *changelog.Entry

	// until is stored, and deadline the same moment for this process.
	until    time.Time
	deadline time.Time
}

type movedPart struct {
	From, To string
	// Via is a name in between, or empty.
	Via  string
	Mark string
	// now is where the part was seen last, or empty if it is gone.
	now string
}

// below gives a path another beginning. It reports false if the path is not at or below
// the first one.
func below(place, from, to string) (string, bool) {
	rest, found := strings.CutPrefix(place, from)
	if !found || rest != "" && rest[0] != '/' {
		return "", false
	}
	return to + rest, true
}

// lockFolder holds all sources about the same files, in the order in which everybody
// takes them.
func lockFolder(ctx context.Context, tx pgx.Tx, sourceID string) error {
	if _, err := tx.Exec(ctx, `
		SELECT FROM carlina.source_bindings
		WHERE source_binding_id IN (SELECT carlina.same_files($1::uuid)) ORDER BY source_binding_id FOR UPDATE`, sourceID); err != nil {
		return fmt.Errorf("lock the sources with a folder: %w", err)
	}
	return nil
}

// lockToMove is lockFolder for somebody who is going to write down a move. A serializable
// transaction that waits for the folder has a picture from before that. The change of
// the rows makes it begin again.
func lockToMove(ctx context.Context, tx pgx.Tx, sourceID string) error {
	if err := lockFolder(ctx, tx, sourceID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.source_bindings SET updated_at = clock_timestamp()
		WHERE source_binding_id IN (SELECT carlina.same_files($1::uuid))`, sourceID); err != nil {
		return fmt.Errorf("touch the sources with a folder: %w", err)
	}
	return nil
}

// movedPlaces are those that a move is about.
type movedPlaces struct {
	files   map[string]bool
	folders []string
}

func (moved movedPlaces) covers(place string) bool {
	return moved.files[place] || slices.ContainsFunc(moved.folders, func(folder string) bool {
		_, inside := below(place, folder, "")
		return inside
	})
}

// movesSince finds what is moving among the files of a source, or has done so since a
// moment. For a single place there is carlina.is_moving.
func movesSince(ctx context.Context, tx pgx.Tx, sourceID string, since *time.Time) (movedPlaces, error) {
	rows, _ := tx.Query(ctx, `
		SELECT move.kind = 'files', array_remove(move.from_paths || move.via_paths || move.to_paths, '')
		FROM carlina.file_moves AS move
		WHERE (move.done_at IS NULL OR move.done_at >= $2) AND move.source_binding_id IN (SELECT carlina.same_files($1::uuid))`,
		sourceID, since)
	moved := movedPlaces{files: map[string]bool{}}
	var isFile bool
	var places []string
	if _, err := pgx.ForEachRow(rows, []any{&isFile, &places}, func() error {
		if !isFile {
			moved.folders = append(moved.folders, places...)
			return nil
		}
		for _, place := range places {
			moved.files[place] = true
		}
		return nil
	}); err != nil {
		return moved, fmt.Errorf("read what is moving: %w", err)
	}
	return moved, nil
}

// writeDown stores a move before the first file moves. begun is from before the
// transaction, so that this process stops in time.
func (move *fileMove) writeDown(ctx context.Context, tx pgx.Tx, begun time.Time, kind string) error {
	work, late := timeToMove(kind)
	var from, to, via, marks []string
	for _, part := range move.Parts {
		from, to, via, marks = append(from, part.From), append(to, part.To), append(via, part.Via), append(marks, part.Mark)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.file_moves (source_binding_id, kind, from_paths, to_paths, via_paths, marks, user_id, session_id, request_id, entry, until)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7::uuid, $8::uuid, $9, $10, clock_timestamp() + $11::interval)
		RETURNING move_id::text, until`, move.SourceID, move.Kind, from, to, via, marks, move.Actor.UserID, move.Actor.SessionID,
		move.Actor.RequestID, move.Entry, work+late).Scan(&move.ID, &move.until); err != nil {
		return fmt.Errorf("write down a move: %w", err)
	}
	move.deadline = begun.Add(work)
	return nil
}

// run moves all parts. If one of them cannot move, that is the end of it.
func (move *fileMove) run(ctx context.Context, files changingSource) error {
	ctx, done := context.WithDeadline(ctx, move.deadline)
	defer done()
	for index := range move.Parts {
		move.Parts[index].now = move.Parts[index].From
	}
	for index := range move.Parts {
		part := &move.Parts[index]
		for _, place := range []string{part.Via, part.To} {
			if place == "" {
				continue
			}
			if err := files.Move(ctx, part.now, place, part.Mark); err != nil {
				return err
			}
			part.now = place
		}
	}
	return nil
}

// arrived says whether every part is where it was to go.
func (move *fileMove) arrived() bool {
	return !slices.ContainsFunc(move.Parts, func(part movedPart) bool { return part.now != part.To })
}

// find looks for every part, after something has gone wrong.
func (move *fileMove) find(ctx context.Context, files changingSource) (err error) {
	for index := range move.Parts {
		part := &move.Parts[index]
		if err := part.find(ctx, files); err != nil {
			return err
		}
		if part.now == "" && move.Kind == moveRestore {
			if part.now, err = files.Elsewhere(ctx, part.Mark); err != nil {
				return err
			}
		}
	}
	return nil
}

// find looks at the new place first and at the end once more, because the rename of
// somebody who hangs can take effect between two looks.
func (part *movedPart) find(ctx context.Context, files changingSource) error {
	part.now = ""
	others := map[string]string{}
	for _, place := range []string{part.To, part.Via, part.From, part.To} {
		if place == "" {
			continue
		}
		entry, err := files.At(ctx, place)
		if err == nil && part.Via != "" {
			// Where "beach" and "Beach" are the same, only the folder says which it is.
			var names []string
			if names, err = files.Names(ctx, path.Dir(place)); err == nil && !slices.Contains(names, path.Base(place)) {
				err = ErrNotFound
			}
		}
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrChanged) {
			continue
		}
		if err != nil {
			return err
		}
		if entry.mark() == part.Mark {
			part.now = place
			return nil
		}
		if !isAnother(entry.mark(), part.Mark) {
			others[place] = entry.mark()
		}
	}
	// Nothing had the new place before. So this is the part, and somebody has written to
	// it since.
	for _, place := range []string{part.From, part.To} {
		if mark := others[place]; mark != "" {
			part.now, part.Mark = place, mark
			return nil
		}
	}
	return nil
}

// isAnother says whether two marks are certainly not of the same file or folder. In
// Nextcloud it keeps its ID when somebody writes to it.
func isAnother(first, second string) bool {
	first, _, _ = strings.Cut(first, " ")
	second, _, _ = strings.Cut(second, " ")
	return strings.HasPrefix(first, cloudIdentity) && first != second
}

// goBack returns every part to where it was. One that cannot go back stays where it is,
// and the gallery gets to know it there.
func (move *fileMove) goBack(ctx context.Context, files changingSource) error {
	ctx, done := context.WithDeadline(ctx, move.deadline)
	defer done()
	for index := range move.Parts {
		part := &move.Parts[index]
		way := []string{part.From}
		if part.Via != "" && part.now == part.To {
			way = []string{part.Via, part.From}
		}
		for _, place := range way {
			if part.now == "" || part.now == part.From {
				break
			}
			err := files.Move(ctx, part.now, place, part.Mark)
			var stays *CannotChange
			if errors.Is(err, sourcemutation.ErrTaken) || errors.As(err, &stays) && !isSilent(err) {
				break
			}
			if err != nil {
				return err
			}
			part.now = place
		}
	}
	return nil
}

// settle finds out what has become of a move, and brings back what has moved if not
// everything has. problem is what has stopped it. After an error of settle, the move
// stays open until a scan settles it.
func (move *fileMove) settle(ctx context.Context, files changingSource, problem error) error {
	if isSilent(problem) && !hasNoAnswer(problem) && !slices.ContainsFunc(move.Parts, func(part movedPart) bool { return part.now != part.From }) {
		return nil // Nothing has gone out, and nobody would answer now.
	}
	if err := move.find(ctx, files); err != nil || move.arrived() {
		return err
	}
	if hasNoAnswer(problem) {
		// What was asked can still happen. Whoever brings something back now could do so
		// a moment too early.
		return problem
	}
	return move.goBack(ctx, files)
}

// errTakenOver means that somebody else finds out by now what has become of a move.
var errTakenOver = errors.New("a move has taken too long")

// record stores where everything is now, in all libraries with these files. All moves
// are from the same source. problem is why they have not arrived, if they have not.
func (coordinator *Coordinator) record(ctx context.Context, files changingSource, problem error, moves ...*fileMove) error {
	return coordinator.inTransaction(ctx, func(tx pgx.Tx) error {
		if err := files.Publish(ctx, tx); err != nil {
			return err
		}
		if err := lockFolder(ctx, tx, moves[0].SourceID); err != nil {
			return err
		}
		var from, to []string
		for _, move := range moves {
			if err := coordinator.recordMove(ctx, tx, move, problem); err != nil {
				return err
			}
			for _, part := range move.Parts {
				if move.Kind == moveFiles && part.now != "" && part.now != part.From {
					from, to = append(from, part.From), append(to, part.now)
				}
			}
		}
		if len(from) > 0 {
			if err := coordinator.relocate(ctx, tx, moves[0].SourceID, func(ctx context.Context, rules *scan) error {
				return rules.relocateFiles(ctx, tx, from, to)
			}); err != nil {
				return err
			}
		}
		return logMoves(ctx, tx, slices.DeleteFunc(slices.Clone(moves), func(move *fileMove) bool { return !move.arrived() }))
	})
}

// logMoves writes down what has moved, all of it by one person at once.
func logMoves(ctx context.Context, tx pgx.Tx, moves []*fileMove) error {
	if len(moves) == 0 {
		return nil
	}
	first, files := moves[0], 0
	var entry changelog.Entry
	for _, move := range moves {
		files += len(move.Parts)
		if move.Entry == nil {
			continue
		}
		entry.ID, entry.About, entry.Change = move.Entry.ID, move.Entry.About, move.Entry.Change
		entry.Photos = append(entry.Photos, move.Entry.Photos...)
		for _, step := range move.Entry.Undo {
			same := slices.IndexFunc(entry.Undo, func(other changelog.Step) bool { return bytes.Equal(other.Change, step.Change) })
			if same < 0 {
				entry.Undo = append(entry.Undo, step)
				continue
			}
			entry.Undo[same].Photos = append(entry.Undo[same].Photos, step.Photos...)
			entry.Undo[same].LeftAs = append(entry.Undo[same].LeftAs, step.LeftAs...)
		}
	}
	if entry.ID != "" {
		if err := changelog.Write(ctx, tx, changelog.Actor{UserID: first.Actor.UserID}, entry); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.audit_events (actor_user_id, actor_session_id, library_id, event_type, subject_type, subject_id, outcome, request_id, details)
		SELECT $2::uuid, $3::uuid, library_id, 'files.moved', 'source_binding', source_binding_id::text, 'success', $4, jsonb_build_object('kind', $5::text, 'files', $6::integer)
		FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`,
		first.SourceID, first.Actor.UserID, first.Actor.SessionID, first.Actor.RequestID, first.Kind, files); err != nil {
		return fmt.Errorf("write a move to the audit log: %w", err)
	}
	return nil
}

func (coordinator *Coordinator) recordMove(ctx context.Context, tx pgx.Tx, move *fileMove, problem error) error {
	ended, err := tx.Exec(ctx, `
		UPDATE carlina.file_moves SET done_at = clock_timestamp() WHERE move_id = $1::uuid AND done_at IS NULL AND until = $2`, move.ID, move.until)
	if err != nil {
		return fmt.Errorf("end a move: %w", err)
	}
	if ended.RowsAffected() == 0 {
		return errTakenOver
	}
	var changes []announce.Change
	for _, part := range move.Parts {
		if part.now != "" && part.now != part.From {
			changes = append(changes, announce.Change{From: part.From, To: part.now, IsFolder: move.Kind != moveFiles})
		}
	}
	if err := announce.Write(ctx, tx, move.SourceID, changes...); err != nil {
		return err
	}
	arrived, part := move.arrived(), move.Parts[0]
	switch {
	case move.Kind == moveTrash, move.Kind == moveRestore:
		err = coordinator.recordTrash(ctx, tx, move, problem)
	case move.Kind == moveFolder && arrived:
		err = coordinator.relocate(ctx, tx, move.SourceID, func(ctx context.Context, rules *scan) error {
			if known, err := rules.relocateFolders(ctx, tx, moveFolder, part.From, part.To); err != nil || !known {
				return err
			}
			return rules.relocateFilesBelow(ctx, tx, part.From, part.To)
		})
	}
	if err != nil {
		return err
	}
	if !arrived {
		// Something in the folder is not as the gallery thought.
		return askForScan(ctx, tx, move.SourceID)
	}
	return nil
}

func askForScan(ctx context.Context, tx pgx.Tx, sourceID string) error {
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp() WHERE source_binding_id = $1::uuid`, sourceID); err != nil {
		return fmt.Errorf("ask for a scan: %w", err)
	}
	return nil
}

// relocate changes something in every library that has the files of a source.
func (coordinator *Coordinator) relocate(ctx context.Context, tx pgx.Tx, sourceID string, change func(context.Context, *scan) error) error {
	rows, _ := tx.Query(ctx, `
		SELECT source_binding_id::text FROM carlina.source_bindings
		WHERE source_binding_id IN (SELECT carlina.same_files($1::uuid)) AND state <> 'revoked'
		ORDER BY source_binding_id`, sourceID)
	sources, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("find the libraries with a folder: %w", err)
	}
	for _, id := range sources {
		rules, err := coordinator.rulesOf(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := change(ctx, rules); err != nil {
			return err
		}
	}
	return nil
}

// relocateFolders gives a folder and those below it their new paths. It reports false if
// this library does not have the folder, or not where it is now. Then its photos are
// gone for it, or the next scan finds them.
func (scan *scan) relocateFolders(ctx context.Context, tx pgx.Tx, kind moveKind, from, to string) (known bool, err error) {
	type folder struct{ ID, Identity, Path string }
	rows, _ := tx.Query(ctx, `
		SELECT folder_id::text, external_id, path FROM carlina.source_folders
		WHERE source_binding_id = $1::uuid AND (path = $2 OR starts_with(path, $2 || '/'))`, scan.sourceID, from)
	folders, err := pgx.CollectRows(rows, pgx.RowToStructByPos[folder])
	if err != nil {
		return false, fmt.Errorf("read the folders that have moved: %w", err)
	}
	// Whatever the gallery knew at the new place was gone before.
	if _, err := tx.Exec(ctx, `
		DELETE FROM carlina.source_folders WHERE source_binding_id = $1::uuid AND (path = $2 OR starts_with(path, $2 || '/'))`, scan.sourceID, to); err != nil {
		return false, fmt.Errorf("forget the folders in the way: %w", err)
	}
	var parent string
	above := path.Dir(to)
	if kind == moveTrash {
		above = scan.source.chosen() // the folders of the trash itself are not known
	}
	err = tx.QueryRow(ctx, `
		SELECT folder_id::text FROM carlina.source_folders WHERE source_binding_id = $1::uuid AND path = $2 LIMIT 1`, scan.sourceID, above).Scan(&parent)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("find the folder above: %w", err)
	}
	var ids, identities, paths []string
	for _, folder := range folders {
		place, _ := below(folder.Path, from, to)
		ids, identities, paths = append(ids, folder.ID), append(identities, movedIdentity(folder.Identity, folder.Path, place)), append(paths, place)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.source_folders AS folder
		SET path = moved.path, external_id = moved.identity, absent_since = NULL, in_trash = $6,
			parent_id = CASE WHEN moved.path = $4 THEN $5::uuid ELSE folder.parent_id END
		FROM unnest($1::uuid[], $2::text[], $3::text[]) AS moved (id, identity, path)
		WHERE folder.folder_id = moved.id`, ids, identities, paths, to, parent, kind == moveTrash); err != nil {
		return false, fmt.Errorf("record where folders are now: %w", err)
	}
	// What an upload has left there when it stopped has to be found, so that it goes.
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.upload_intents SET remote_final_path = $3 || substr(remote_final_path, length($2) + 1)
		WHERE source_binding_id = $1::uuid AND destination_kind = 'local_folder' AND spool_token IS NOT NULL
		  AND starts_with(remote_final_path, $2 || '/')`, scan.sourceID, from, to); err != nil {
		return false, fmt.Errorf("record where uploads are now: %w", err)
	}
	return len(folders) > 0, nil
}

// movedIdentity is what a scan knows something by at its new place. If the disk cannot
// tell, that is the place itself.
func movedIdentity(identity, from, to string) string {
	if identity == localPathIdentity(from) {
		return localPathIdentity(to)
	}
	return identity
}

// placedFile is as much of a known file as a move needs.
type placedFile struct{ ID, Identity, Path string }

const placedFiles = `
	SELECT source_object_id::text, external_id, path FROM carlina.source_objects
	WHERE source_binding_id = $1::uuid AND state = 'active' AND mutation_state = 'active' AND `

// relocateFilesBelow is relocateFiles for a whole folder, some at a time.
func (scan *scan) relocateFilesBelow(ctx context.Context, tx pgx.Tx, from, to string) error {
	for last := "00000000-0000-0000-0000-000000000000"; ; {
		rows, _ := tx.Query(ctx, placedFiles+`starts_with(path, $2 || '/') AND source_object_id > $3::uuid
			ORDER BY source_object_id LIMIT $4`, scan.sourceID, from, last, scanWrites)
		files, err := pgx.CollectRows(rows, pgx.RowToStructByPos[placedFile])
		if err != nil {
			return fmt.Errorf("read the files of a folder that has moved: %w", err)
		}
		if len(files) == 0 {
			return nil
		}
		last = files[len(files)-1].ID
		places := make([]string, len(files))
		for index, file := range files {
			places[index], _ = below(file.Path, from, to)
		}
		if err := scan.storePlaces(ctx, tx, files, places); err != nil {
			return err
		}
	}
}

// relocateFiles gives files that have moved their new paths, if this library has them.
func (scan *scan) relocateFiles(ctx context.Context, tx pgx.Tx, from, to []string) error {
	rows, _ := tx.Query(ctx, placedFiles+`path = ANY($2::text[])`, scan.sourceID, from)
	files, err := pgx.CollectRows(rows, pgx.RowToStructByPos[placedFile])
	if err != nil {
		return fmt.Errorf("read files that have moved: %w", err)
	}
	places := make([]string, 0, len(files))
	files = slices.DeleteFunc(files, func(file placedFile) bool {
		place := to[slices.Index(from, file.Path)]
		// Another library can have only the folder that the file has left.
		_, inside := below(place, strings.TrimSuffix(scan.source.chosen(), "/"), "")
		if inside {
			places = append(places, place)
		}
		return !inside
	})
	return scan.storePlaces(ctx, tx, files, places)
}

// storePlaces does for files that the gallery has moved what a scan would do later. The
// photos stay the same, also on a disk that cannot tell one file from another.
func (scan *scan) storePlaces(ctx context.Context, tx pgx.Tx, files []placedFile, places []string) error {
	if len(files) == 0 {
		return nil
	}
	var ids, identities, names, folders []string
	for index, file := range files {
		ids, identities = append(ids, file.ID), append(identities, movedIdentity(file.Identity, file.Path, places[index]))
		names, folders = append(names, path.Base(places[index])), append(folders, path.Dir(places[index]))
	}
	if err := sourcemutation.ClearPlaces(ctx, tx, scan.sourceID, ids, identities, places); err != nil {
		return err
	}
	rows, _ := tx.Query(ctx, `
		UPDATE carlina.source_objects AS file
		SET external_id = moved.identity, path = moved.path, name = moved.name,
			folder_id = (SELECT folder_id FROM carlina.source_folders WHERE source_binding_id = $1::uuid AND path = moved.folder LIMIT 1),
			absent_since = NULL, failed_etag = NULL, failure = NULL, failed_at = NULL, updated_at = clock_timestamp()
		FROM unnest($2::uuid[], $3::text[], $4::text[], $5::text[], $6::text[]) AS moved (id, identity, path, name, folder)
		WHERE file.source_object_id = moved.id
		RETURNING file.source_object_id::text, old.handled_version IS NOT DISTINCT FROM old.version`,
		scan.sourceID, ids, identities, places, names, folders)
	var handled []string
	var id string
	var same bool
	if _, err := pgx.ForEachRow(rows, []any{&id, &same}, func() error {
		if same {
			handled = append(handled, id)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("record where files are now: %w", err)
	}
	if err := sourcemutation.KeepVersions(ctx, tx, handled); err != nil {
		return err
	}
	if err := followRenames(ctx, tx, ids); err != nil {
		return err
	}
	if err := scan.decide(ctx, tx, ids, places); err != nil {
		return fmt.Errorf("decide about files that have moved: %w", err)
	}
	return photos.RefreshFiles(ctx, tx, ids)
}

// recordTrash ends the way of a folder to the trash or back. Other libraries miss their
// photos, or find them again, with the next scan.
func (coordinator *Coordinator) recordTrash(ctx context.Context, tx pgx.Tx, move *fileMove, problem error) error {
	together := sourcemutation.Together{Operation: sourcemutation.Trash}
	if move.Kind == moveRestore {
		together.Operation = sourcemutation.Restore
	}
	part := move.Parts[0]
	rows, _ := tx.Query(ctx, `
		SELECT source_object_id::text, external_id, path, moving_to FROM carlina.source_objects
		WHERE source_binding_id = $1::uuid AND starts_with(moving_to, $2 || '/')`, move.SourceID, part.To)
	var id, identity, place, goingTo string
	if _, err := pgx.ForEachRow(rows, []any{&id, &identity, &place, &goingTo}, func() error {
		switch {
		case move.Kind == moveRestore && strings.HasPrefix(identity, leftIdentity):
			identity = localPathIdentity(goingTo)
		case move.Kind == moveTrash && identity == localPathIdentity(place):
			// The next file with this name gets it.
			identity = leftIdentity + id
		}
		together.Files, together.Places = append(together.Files, id), append(together.Places, goingTo)
		together.Identities = append(together.Identities, identity)
		return nil
	}); err != nil {
		return fmt.Errorf("read the photos of a folder: %w", err)
	}
	if !move.arrived() {
		reason := sourcemutation.FileChanged
		var known *CannotChange
		if errors.As(problem, &known) {
			reason = known.Reason
		}
		return together.End(ctx, tx, "source."+reason)
	}
	rules, err := coordinator.rulesOf(ctx, tx, move.SourceID)
	if err != nil {
		return err
	}
	if _, err := rules.relocateFolders(ctx, tx, move.Kind, part.From, part.To); err != nil {
		return err
	}
	if move.Kind == moveRestore {
		if err := sourcemutation.ClearPlaces(ctx, tx, move.SourceID, together.Files, together.Identities, together.Places); err != nil {
			return err
		}
		if err := together.End(ctx, tx, ""); err != nil {
			return err
		}
		return coordinator.photosReturned(ctx, tx, rules, together.Files, together.Places)
	}
	if err := together.End(ctx, tx, ""); err != nil {
		return err
	}
	// Files without a photo are in the trash too. If they come back, a scan finds them.
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.source_objects SET state = 'missing', missing_at = clock_timestamp(), absent_since = NULL, updated_at = clock_timestamp()
		WHERE source_binding_id = $1::uuid AND starts_with(path, $2 || '/') AND state = 'active' AND mutation_state = 'active'`,
		move.SourceID, part.From); err != nil {
		return fmt.Errorf("record the other files of a folder: %w", err)
	}
	return nil
}

// leftIdentity begins what a file in the trash is known by if its disk cannot tell it
// from the next file with its name.
const leftIdentity = "trashed:"

// settledHereSQL is about a move and a source with the same files: whether a scan of the
// source can find out what has become of it. A folder on this server only opens what is in
// it, so the moves in a folder beside it wait for a scan of that one.
const settledHereSQL = `(source.kind = 'nextcloud_dav' OR NOT EXISTS (
	SELECT FROM unnest(move.from_paths || move.to_paths) AS moved (path)
	WHERE NOT starts_with(moved.path, rtrim(source.local_root_path, '/') || '/')))`

// settleMoves ends what somebody has begun and not brought to an end, also through
// another source about the same files, which can be gone by now.
func (coordinator *Coordinator) settleMoves(ctx context.Context, sourceID, kind string, authority int64) error {
	begun := time.Now()
	work, late := timeToMove(kind)
	var moves []*fileMove
	err := pgx.BeginFunc(ctx, coordinator.repository.pool, func(tx pgx.Tx) error {
		if err := lockSource(ctx, tx, sourceID); err != nil {
			return err
		}
		var current int64
		if err := tx.QueryRow(ctx, `
			SELECT authority_revision FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`, sourceID).Scan(&current); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errScanOver
			}
			return fmt.Errorf("check the source of moves: %w", err)
		}
		if current != authority {
			return errScanOver
		}
		rows, err := tx.Query(ctx, `
			UPDATE carlina.file_moves AS move SET until = clock_timestamp() + $2::interval
			FROM carlina.source_bindings AS source
			WHERE source.source_binding_id = $1::uuid
			  AND move.source_binding_id IN (SELECT carlina.same_files($1::uuid)) AND move.done_at IS NULL AND move.until < clock_timestamp()
			  AND `+settledHereSQL+`
			RETURNING move.move_id::text, move.source_binding_id::text, move.kind, move.from_paths, move.to_paths, move.via_paths, move.marks,
				move.user_id::text, move.session_id::text, move.request_id, move.entry, move.until`, sourceID, work+late)
		if err != nil {
			return fmt.Errorf("find moves that have not come to an end: %w", err)
		}
		moves, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (*fileMove, error) {
			move := &fileMove{deadline: begun.Add(work)}
			var from, to, via, marks []string
			var entry []byte
			if err := row.Scan(&move.ID, &move.SourceID, &move.Kind, &from, &to, &via, &marks, &move.Actor.UserID, &move.Actor.SessionID, &move.Actor.RequestID,
				&entry, &move.until); err != nil {
				return nil, err
			}
			for index := range from {
				move.Parts = append(move.Parts, movedPart{From: from[index], To: to[index], Via: via[index], Mark: marks[index]})
			}
			if entry == nil {
				return move, nil
			}
			return move, json.Unmarshal(entry, &move.Entry)
		})
		if err != nil {
			return fmt.Errorf("find moves that have not come to an end: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(moves) == 0 {
		return nil
	}
	files, err := coordinator.openChanging(ctx, sourceID)
	if err != nil {
		return err
	}
	defer files.Close()
	var problems error
	for _, move := range moves {
		err := move.settle(ctx, files, nil)
		if err == nil {
			err = coordinator.record(ctx, files, nil, move)
		}
		if err != nil {
			problems = errors.Join(problems, fmt.Errorf("find out what has become of a move: %w", err))
		}
	}
	return problems
}
