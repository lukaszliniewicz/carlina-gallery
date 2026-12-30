package source

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sys/unix"
	"golang.org/x/text/unicode/norm"

	"github.com/lukaszliniewicz/carlina-gallery/internal/announce"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

// FolderRefused says why a folder stays as it is. Problems with the disk or with
// Nextcloud are a CannotChange.
type FolderRefused struct {
	Reason string
	// Contents are what is in the folder, for FolderNotConfirmed.
	Contents FolderContents
}

func (refused *FolderRefused) Error() string { return "the folder stays as it is: " + refused.Reason }

const (
	FolderNameTaken     = "name_taken"
	FolderChosen        = "chosen_folder"  // it is the folder of the source
	FolderUsedElsewhere = "used_elsewhere" // another library has it, or one in it, as a source
	FolderInsideItself  = "inside_itself"
	FolderLeftOut       = "left_out" // the rules of the source would show other photos than before
	FolderBusy          = "busy"
	FolderTooLarge      = "too_many_photos"
	FolderOtherDrive    = "other_drive"
	// FolderInTrash is the only one after which the folder is not where it was: something
	// in it has changed at the last moment, and it could not go back.
	FolderInTrash      = "in_trash"
	FolderNotConfirmed = "not_confirmed"
)

func refuse(reason string) error { return &FolderRefused{Reason: reason} }

// FolderContents counts what goes to the trash with a folder.
type FolderContents struct {
	Photos int `json:"photos"`
	// OtherFiles are all that are not a photo in this library.
	OtherFiles int `json:"other_files"`
	Folders    int `json:"folders"`
}

// Confirmed is what somebody expects to go to the trash with a folder. What they have not
// said is nil.
type Confirmed struct {
	Photos     *int `json:"photos"`
	OtherFiles *int `json:"other_files"`
}

func (confirmed Confirmed) is(contents FolderContents) bool {
	return confirmed.Photos != nil && *confirmed.Photos == contents.Photos &&
		confirmed.OtherFiles != nil && *confirmed.OtherFiles == contents.OtherFiles
}

// FolderChange is what has become of a folder, with the entry in the log that takes it
// back.
type FolderChange struct {
	Folder string `json:"folder"`
	Change string `json:"change,omitempty"`
}

// folderEntry is a change of a folder in the log.
type folderEntry struct {
	What string `json:"what"`
	Name string `json:"name"`
	// To is the new name, or for a folder that has moved the one above it.
	To string `json:"to,omitempty"`
	// NewName is there if a folder has moved and got another name.
	NewName string `json:"new_name,omitempty"`
}

const (
	folderCreated = "created"
	folderRenamed = "renamed"
	folderMoved   = "moved"
	folderTrashed = "trashed"
)

// folderUndo takes a change of a folder back.
type folderUndo struct {
	What   string `json:"what"`
	Source string `json:"source"`
	Folder string `json:"folder,omitempty"`
	// Above and Name say where the change has left the folder.
	Above string `json:"above,omitempty"`
	Name  string `json:"name,omitempty"`
	// OldAbove and OldPath say where it was. The folder above can have moved since, or be gone.
	OldAbove string `json:"old_above,omitempty"`
	OldPath  string `json:"old_path,omitempty"`
	// InTrash is where a folder is in the trash, with so many photos.
	InTrash string `json:"in_trash,omitempty"`
	Photos  int    `json:"photos,omitempty"`
}

// maximumTrashedFiles is how many files a folder can have that goes to the trash. Each
// photo gets an entry in its history there, in one transaction.
const maximumTrashedFiles = 10_000

// storedFolder is a folder that somebody may change.
type storedFolder struct{ ID, SourceID, Kind, RootID, AboveID, Path string }

// name is what people call the folder.
func (folder storedFolder) name() string {
	switch {
	case folder.Path != "/":
		return path.Base(folder.Path)
	case folder.Kind == "nextcloud_dav":
		return "Nextcloud"
	}
	return folder.RootID
}

// actorOf is a person with their session, as a move remembers them.
func actorOf(session identity.Session, requestID string) sourcemutation.Actor {
	return sourcemutation.Actor{UserID: session.User.ID, SessionID: session.ID, RequestID: requestID}
}

// ManagesFiles says whether there is a folder in which the gallery may change files.
func (coordinator *Coordinator) ManagesFiles(ctx context.Context) (manages bool, err error) {
	if err := coordinator.repository.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT FROM carlina.source_bindings WHERE may_change AND state = 'active')`).Scan(&manages); err != nil {
		return false, fmt.Errorf("look for folders that may change: %w", err)
	}
	return manages, nil
}

// changeableFolder finds a folder for somebody who may make, rename, move and delete
// folders there: whoever may delete every photo in it.
func (coordinator *Coordinator) changeableFolder(ctx context.Context, tx pgx.Tx, session identity.Session, folderID string) (storedFolder, error) {
	return coordinator.usableFolder(ctx, tx, session, folderID, false)
}

// usableFolder is changeableFolder, or with onlyPhotos for somebody who puts photos there.
// What is in Nextcloud belongs to one person, and only they change it from here.
func (coordinator *Coordinator) usableFolder(ctx context.Context, tx pgx.Tx, session identity.Session, folderID string, onlyPhotos bool) (storedFolder, error) {
	folder := storedFolder{ID: folderID}
	if !uuidPattern.MatchString(folderID) {
		return folder, ErrNotFound
	}
	if err := coordinator.repository.validateSession(ctx, tx, session); err != nil {
		return folder, err
	}
	var allowed bool
	err := tx.QueryRow(ctx, `
		SELECT folder.source_binding_id::text, source.kind, source.root_reference, COALESCE(folder.parent_id::text, ''), folder.path,
			source.may_change AND (source.kind = 'local_readonly' OR source.created_by = member.user_id)
				AND (member.role IN ('owner', 'manager') OR $3 AND member.role = 'contributor')
		FROM carlina.source_folders AS folder
		JOIN carlina.source_bindings AS source USING (source_binding_id)
		JOIN carlina.library_memberships AS member ON member.library_id = source.library_id AND member.user_id = $2::uuid AND member.state = 'active'
		JOIN carlina.users AS person ON person.user_id = member.user_id AND person.state = 'active'
		WHERE folder.folder_id = $1::uuid AND source.state = 'active' AND NOT folder.in_trash
		FOR SHARE OF member`, folderID, session.User.ID, onlyPhotos).Scan(
		&folder.SourceID, &folder.Kind, &folder.RootID, &folder.AboveID, &folder.Path, &allowed)
	if errors.Is(err, pgx.ErrNoRows) {
		return folder, ErrNotFound
	}
	if err != nil {
		return folder, fmt.Errorf("find a folder to change: %w", err)
	}
	if !allowed {
		return folder, ErrForbidden
	}
	return folder, nil
}

// IsName says whether a file or folder can have a name.
func IsName(name string) bool {
	_, err := checkName(name)
	return err == nil
}

// checkName returns a name for a file or folder in the form that most programs write.
func checkName(name string) (string, error) {
	name = norm.NFC.String(name)
	if name == "" || name == "." || name == ".." || len(name) > maximumLocalNameBytes || name != strings.TrimSpace(name) ||
		strings.Contains(name, "/") || strings.ContainsFunc(name, unicode.IsControl) || strings.HasSuffix(name, partSuffix) {
		return "", fmt.Errorf("%w: this cannot be a name", ErrInvalidInput)
	}
	return name, nil
}

// checkPlace makes sure that the paths of the gallery can name a place.
func checkPlace(place string) error {
	if _, err := NormalizeLocalSourcePath(place); err != nil {
		return fmt.Errorf("%w: this cannot be a name there", ErrInvalidInput)
	}
	return nil
}

// sameName is for names that some drives take for the same.
func sameName(first, second string) bool { return foldName(first) == foldName(second) }

func foldName(name string) string { return FoldSelection(norm.NFC.String(name)) }

// checkFree says whether a place is free for what is at from. The name can be the same
// but for capital letters or the form of its accents. On a drive that takes both for the
// same name, via is a free one in between.
func checkFree(ctx context.Context, files changingSource, from, to string) (via string, err error) {
	names, err := files.Names(ctx, path.Dir(to))
	if err != nil {
		return "", err
	}
	for _, name := range names {
		if sameName(name, path.Base(to)) && joinLocalPath(path.Dir(to), name) != from {
			return "", sourcemutation.ErrTaken
		}
	}
	there, err := files.At(ctx, to)
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	// Its own name is all that is there, so this is the thing itself.
	if from == "" || !sameName(path.Base(from), path.Base(to)) || path.Dir(from) != path.Dir(to) {
		return "", sourcemutation.ErrTaken
	}
	for number := 2; ; number++ {
		name := numbered(there.Name, number)
		if !slices.ContainsFunc(names, func(other string) bool { return sameName(other, name) }) {
			return joinLocalPath(path.Dir(to), name), nil
		}
	}
}

// patiently tries again for some seconds while something in a folder is busy.
func patiently[T any](ctx context.Context, try func() (T, error)) (T, error) {
	for tries := 1; ; tries++ {
		result, err := try()
		var refused *FolderRefused
		if tries == busyTries || !errors.As(err, &refused) || refused.Reason != FolderBusy {
			return result, err
		}
		select {
		case <-ctx.Done():
			return result, err
		case <-time.After(busyWait):
		}
	}
}

const (
	busyTries = 20
	busyWait  = 250 * time.Millisecond
)

// folderProblem gives an error of a move the reason that people get to see.
func folderProblem(err error) error {
	switch {
	case errors.Is(err, sourcemutation.ErrTaken):
		return refuse(FolderNameTaken)
	case errors.Is(err, unix.EXDEV):
		return refuse(FolderOtherDrive)
	case errors.Is(err, errTakenOver), errors.Is(err, context.DeadlineExceeded) && !isSilent(err):
		return refuse(FolderBusy)
	}
	return cannotChange(err)
}

// inTransaction runs something that others can get in the way of. Each statement sees
// what is there at that moment, so what was read before lockFolder can be old.
func (coordinator *Coordinator) inTransaction(ctx context.Context, do func(pgx.Tx) error) error {
	_, err := database.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, pgx.BeginFunc(ctx, coordinator.repository.pool, do)
	})
	return err
}

func (coordinator *Coordinator) newID(ctx context.Context) (id string, err error) {
	if err := coordinator.repository.pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
		return "", fmt.Errorf("make an ID: %w", err)
	}
	return id, nil
}

func (undo folderUndo) entry(id string, shown folderEntry) *changelog.Entry {
	step, _ := json.Marshal(undo) // it has only texts and a number
	return &changelog.Entry{ID: id, About: changelog.Folder, Change: shown, Undo: []changelog.Step{{Photos: []string{}, Change: step}}}
}

// MakeFolder makes a folder in another one.
func (coordinator *Coordinator) MakeFolder(ctx context.Context, session identity.Session, aboveID, name, requestID string) (FolderChange, error) {
	name, err := checkName(name)
	if err != nil {
		return FolderChange{}, err
	}
	var above storedFolder
	if err := coordinator.inTransaction(ctx, func(tx pgx.Tx) (err error) {
		above, err = coordinator.changeableFolder(ctx, tx, session, aboveID)
		return err
	}); err != nil {
		return FolderChange{}, err
	}
	place := joinLocalPath(above.Path, name)
	if err := checkPlace(place); err != nil {
		return FolderChange{}, err
	}
	files, err := coordinator.openChanging(ctx, above.SourceID)
	if err != nil {
		return FolderChange{}, err
	}
	defer files.Close()
	if _, err := checkFree(ctx, files, "", place); err != nil {
		return FolderChange{}, folderProblem(err)
	}
	changeID, err := coordinator.newID(ctx)
	if err != nil {
		return FolderChange{}, err
	}
	made, err := files.MakeFolder(ctx, place)
	if hasNoAnswer(err) {
		return FolderChange{}, coordinator.surprised(ctx, above.SourceID, err)
	}
	if err != nil {
		return FolderChange{}, folderProblem(err)
	}
	change := FolderChange{Change: changeID}
	err = coordinator.inTransaction(ctx, func(tx pgx.Tx) (err error) {
		if err := files.Publish(ctx, tx); err != nil {
			return err
		}
		if err := lockFolder(ctx, tx, above.SourceID); err != nil {
			return err
		}
		if now, err := coordinator.changeableFolder(ctx, tx, session, above.ID); err != nil || now != above {
			return cmp.Or(err, refuse(FolderBusy))
		}
		if change.Folder, err = coordinator.storeFolder(ctx, tx, above, made); err != nil {
			return err
		}
		undo := folderUndo{What: folderCreated, Source: above.SourceID, Folder: change.Folder, Above: above.ID, Name: name}
		if err := changelog.Write(ctx, tx, changelog.Actor{UserID: session.User.ID}, *undo.entry(changeID, folderEntry{What: folderCreated, Name: name})); err != nil {
			return err
		}
		return coordinator.auditFolder(ctx, tx, session, above.SourceID, "folder.created", change.Folder, requestID)
	})
	if err != nil {
		// A folder that nobody has asked for would be there without an entry in the log.
		return FolderChange{}, errors.Join(err, ignoreGone(files.RemoveFolder(ctx, place)))
	}
	return change, nil
}

func ignoreGone(err error) error {
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrChanged) {
		return nil
	}
	return err
}

func (coordinator *Coordinator) auditFolder(ctx context.Context, tx pgx.Tx, session identity.Session, sourceID, event, folderID, requestID string) error {
	var libraryID string
	if err := tx.QueryRow(ctx, `SELECT library_id::text FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`, sourceID).Scan(&libraryID); err != nil {
		return fmt.Errorf("find the library of a folder: %w", err)
	}
	return insertAudit(ctx, tx, session, libraryID, event, "source_folder", folderID, requestID, map[string]any{})
}

// storeFolder records a folder that the gallery has just made, as a scan would do later.
func (coordinator *Coordinator) storeFolder(ctx context.Context, tx pgx.Tx, above storedFolder, made LocalEntry) (string, error) {
	ids := map[string]string{}
	folders := &scan{coordinator: coordinator, sourceID: above.SourceID}
	if err := folders.writeFolders(ctx, tx, scanFolder{ID: above.ID}, []found{{ExternalID: made.ExternalID, Path: made.Path}}, ids); err != nil {
		return "", fmt.Errorf("record a folder: %w", err)
	}
	return ids[made.ExternalID], announce.Write(ctx, tx, above.SourceID, announce.Change{To: made.Path, IsFolder: true})
}

// ChangeFolder gives a folder another name, or puts it into another folder, or both.
func (coordinator *Coordinator) ChangeFolder(ctx context.Context, session identity.Session, folderID, name, aboveID, requestID string) (FolderChange, error) {
	if name != "" {
		var err error
		if name, err = checkName(name); err != nil {
			return FolderChange{}, err
		}
	}
	changeID, err := coordinator.newID(ctx)
	if err != nil {
		return FolderChange{}, err
	}
	return patiently(ctx, func() (FolderChange, error) {
		var folder, above storedFolder
		if err := coordinator.inTransaction(ctx, func(tx pgx.Tx) (err error) {
			if folder, err = coordinator.changeableFolder(ctx, tx, session, folderID); err == nil && folder.AboveID == "" {
				err = refuse(FolderChosen)
			}
			if err == nil {
				above, err = coordinator.changeableFolder(ctx, tx, session, cmp.Or(aboveID, folder.AboveID))
			}
			return err
		}); err != nil {
			return FolderChange{}, err
		}
		oldName := path.Base(folder.Path)
		newName := cmp.Or(name, oldName)
		shown := folderEntry{What: folderRenamed, Name: oldName, To: newName}
		if above.ID != folder.AboveID {
			shown = folderEntry{What: folderMoved, Name: oldName, To: above.name()}
			if newName != oldName {
				shown.NewName = newName
			}
		}
		undo := folderUndo{What: folderMoved, Source: folder.SourceID, Folder: folder.ID, Above: above.ID, Name: newName,
			OldAbove: folder.AboveID, OldPath: folder.Path}
		moved, err := coordinator.placeFolder(ctx, session, folder, above, newName, undo.entry(changeID, shown), requestID)
		if err != nil || !moved {
			return FolderChange{Folder: folder.ID}, err
		}
		return FolderChange{Folder: folder.ID, Change: changeID}, nil
	})
}

// placeFolder moves a folder. It reports false if the folder is there already.
func (coordinator *Coordinator) placeFolder(ctx context.Context, session identity.Session, folder, above storedFolder, name string,
	entry *changelog.Entry, requestID string,
) (bool, error) {
	if above.SourceID != folder.SourceID {
		return false, refuse(FolderOtherDrive)
	}
	if _, inside := below(above.Path, folder.Path, ""); inside {
		return false, refuse(FolderInsideItself)
	}
	to := joinLocalPath(above.Path, name)
	if to == folder.Path {
		return false, nil
	}
	if err := checkPlace(to); err != nil {
		return false, err
	}
	files, err := coordinator.openChanging(ctx, folder.SourceID)
	if err != nil {
		return false, err
	}
	defer files.Close()
	there, err := files.At(ctx, folder.Path)
	if err != nil {
		return false, coordinator.surprised(ctx, folder.SourceID, err)
	}
	if !there.IsCollection {
		return false, coordinator.surprised(ctx, folder.SourceID, ErrChanged)
	}
	via, err := checkFree(ctx, files, folder.Path, to)
	if err != nil {
		return false, folderProblem(err)
	}
	move := &fileMove{SourceID: folder.SourceID, Kind: moveFolder, Actor: actorOf(session, requestID), Entry: entry,
		Parts: []movedPart{{From: folder.Path, To: to, Via: via, Mark: there.mark()}}}
	if err := coordinator.beginFolder(ctx, session, folder, move, func(tx pgx.Tx) error {
		if now, err := coordinator.changeableFolder(ctx, tx, session, above.ID); err != nil || now != above {
			return cmp.Or(err, refuse(FolderBusy))
		}
		return coordinator.checkRules(ctx, tx, move)
	}); err != nil {
		return false, err
	}
	return true, coordinator.carryFolder(ctx, files, move, nil)
}

// surprised asks for a scan, because the folder is not as the gallery thought.
func (coordinator *Coordinator) surprised(ctx context.Context, sourceID string, problem error) error {
	return cmp.Or(coordinator.inTransaction(ctx, func(tx pgx.Tx) error { return askForScan(ctx, tx, sourceID) }), folderProblem(problem))
}

// beginFolder writes down the move of a folder, if nothing speaks against it. For one
// that comes out of the trash, folder is the one above.
func (coordinator *Coordinator) beginFolder(ctx context.Context, session identity.Session, folder storedFolder, move *fileMove, also func(pgx.Tx) error) error {
	return coordinator.inTransaction(ctx, func(tx pgx.Tx) error {
		begun := time.Now()
		if err := lockToMove(ctx, tx, folder.SourceID); err != nil {
			return err
		}
		if folder.ID != "" {
			if now, err := coordinator.changeableFolder(ctx, tx, session, folder.ID); err != nil || now != folder {
				return cmp.Or(err, refuse(FolderBusy))
			}
		}
		var elsewhere, busy bool
		if err := tx.QueryRow(ctx, `
			WITH source AS (
				SELECT source_binding_id, COALESCE(local_root_path, root_reference) AS chosen, state FROM carlina.source_bindings
				WHERE source_binding_id IN (SELECT carlina.same_files($1::uuid))
			)
			SELECT
				EXISTS (SELECT FROM source WHERE (chosen = $2 OR starts_with(chosen, $2 || '/')) AND (state = 'active' OR EXISTS (
					SELECT FROM carlina.source_objects AS file WHERE file.source_binding_id = source.source_binding_id AND file.trash_path IS NOT NULL))),
				EXISTS (SELECT FROM source JOIN carlina.source_objects AS file USING (source_binding_id)
					CROSS JOIN LATERAL unnest(ARRAY[file.path, file.trash_path, file.moving_to]) AS known (place)
					WHERE file.mutation_state IN ('trash_pending', 'restore_pending') AND (starts_with(known.place, $2 || '/') OR starts_with(known.place, $3 || '/') OR known.place = $3))
				OR EXISTS (SELECT FROM source JOIN carlina.file_moves AS move USING (source_binding_id)
					CROSS JOIN unnest(move.from_paths || move.to_paths) AS moved (path) CROSS JOIN unnest(ARRAY[$2, $3]) AS mine (path)
					WHERE move.done_at IS NULL AND (starts_with(moved.path || '/', mine.path || '/') OR starts_with(mine.path || '/', moved.path || '/')))
				OR EXISTS (SELECT FROM source JOIN carlina.upload_intents AS upload USING (source_binding_id)
					WHERE upload.state IN ('publishing', 'reconciling') AND upload.updated_at > clock_timestamp() - $4::interval
					  AND starts_with(upload.remote_final_path, $2 || '/'))`,
			move.SourceID, move.Parts[0].From, move.Parts[0].To, uploadArrives).Scan(&elsewhere, &busy); err != nil {
			return fmt.Errorf("check whether a folder can move: %w", err)
		}
		switch {
		case elsewhere:
			return refuse(FolderUsedElsewhere)
		case busy:
			return refuse(FolderBusy)
		}
		if err := also(tx); err != nil {
			return err
		}
		return move.writeDown(ctx, tx, begun, folder.Kind)
	})
}

// uploadArrives is how long a folder waits for an upload whose last byte has come. It
// only takes the rename of the file and an entry in the database.
const uploadArrives = time.Minute

// checkRules refuses a move that would change which photos the rules of the source
// leave out. Somebody can have left out a folder by its name because of what is in it.
func (coordinator *Coordinator) checkRules(ctx context.Context, tx pgx.Tx, move *fileMove) error {
	rules, err := coordinator.rulesOf(ctx, tx, move.SourceID)
	if err != nil {
		return err
	}
	for _, part := range move.Parts {
		rows, _ := tx.Query(ctx, `
			SELECT path FROM carlina.source_objects
			WHERE source_binding_id = $1::uuid AND state = 'active' AND (path = $2 OR starts_with(path, $2 || '/'))`, move.SourceID, part.From)
		var place string
		if _, err := pgx.ForEachRow(rows, []any{&place}, func() error {
			moved, _ := below(place, part.From, part.To)
			before, err := rules.shows(place)
			if err != nil {
				return err
			}
			after, err := rules.shows(moved)
			if err == nil && before != after {
				err = refuse(FolderLeftOut)
			}
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// shows says whether the rules of a source leave a file in.
func (scan *scan) shows(place string) (bool, error) {
	relative, err := RootRelativeSelectionPath(scan.source.chosen(), place)
	if err != nil {
		return false, err
	}
	decision, err := scan.selection.Decide(relative)
	return decision.Included, err
}

// carryFolder moves a folder and records where it is. check can still say no when the
// folder has arrived, and then it goes back if it can. If it is where it was, the error
// says why.
func (coordinator *Coordinator) carryFolder(ctx context.Context, files changingSource, move *fileMove, check func() error) error {
	problem := move.run(ctx, files)
	if problem != nil {
		if err := move.settle(ctx, files, problem); err != nil {
			return errors.Join(folderProblem(problem), err)
		}
	}
	var refusal error
	if check != nil && move.arrived() {
		if refusal = check(); refusal != nil {
			problem = refusal
			// Nothing goes out to a Nextcloud that has not answered before. So the folder stays
			// in the trash then.
			if err := move.goBack(ctx, files); err != nil && (hasNoAnswer(err) || !isSilent(err)) {
				return errors.Join(problem, err)
			}
		}
	}
	if err := coordinator.record(ctx, files, cannotChange(problem), move); err != nil {
		return folderProblem(err)
	}
	if !move.arrived() {
		return folderProblem(problem)
	}
	if refusal != nil {
		return refuse(FolderInTrash)
	}
	return nil
}

// TrashedFolder is the answer about a folder that is in the trash.
type TrashedFolder struct {
	Change     string `json:"change"`
	Photos     int    `json:"photos"`
	OtherFiles int    `json:"other_files"`
}

// photosOf are the files of the photos in a folder, by their paths.
type photosOf map[string]photoInFolder

type photoInFolder struct {
	ID, Identity, ETag string
	Size               int64
}

// is says whether an entry is the file that the gallery knows. In the trash of Nextcloud
// it has no ETag, but there nobody can write to it.
func (photo photoInFolder) is(entry LocalEntry) bool {
	if entry.ETag == "" {
		return photo.Identity == entry.ExternalID && photo.Size == entry.Size
	}
	return photo.ETag == entry.ETag
}

// TrashFolder moves a folder to the trash with everything in it. Whoever wants that has
// to know how many photos and other files these are. Otherwise nothing happens, and the
// error has the numbers.
func (coordinator *Coordinator) TrashFolder(ctx context.Context, session identity.Session, folderID string, confirmed Confirmed, requestID string) (TrashedFolder, error) {
	changeID, err := coordinator.newID(ctx)
	if err != nil {
		return TrashedFolder{}, err
	}
	return patiently(ctx, func() (TrashedFolder, error) {
		var folder storedFolder
		var known photosOf
		if err := coordinator.inTransaction(ctx, func(tx pgx.Tx) (err error) {
			if folder, err = coordinator.changeableFolder(ctx, tx, session, folderID); err == nil && folder.AboveID == "" {
				err = refuse(FolderChosen)
			}
			if err == nil {
				known, err = readPhotosOf(ctx, tx, folder)
			}
			return err
		}); err != nil {
			return TrashedFolder{}, err
		}
		files, err := coordinator.openChanging(ctx, folder.SourceID)
		if err != nil {
			return TrashedFolder{}, err
		}
		defer files.Close()
		there, err := files.At(ctx, folder.Path)
		if err != nil {
			return TrashedFolder{}, coordinator.surprised(ctx, folder.SourceID, err)
		}
		contents, err := known.count(ctx, files, folder.Path, folder.Path)
		if errors.Is(err, ErrChanged) || errors.Is(err, ErrNotFound) {
			return TrashedFolder{}, coordinator.surprised(ctx, folder.SourceID, err)
		}
		if err != nil {
			return TrashedFolder{}, folderProblem(err)
		}
		if !confirmed.is(contents) {
			return TrashedFolder{}, &FolderRefused{Reason: FolderNotConfirmed, Contents: contents}
		}
		move := &fileMove{SourceID: folder.SourceID, Kind: moveTrash, Actor: actorOf(session, requestID),
			Parts: []movedPart{{From: folder.Path, Mark: there.mark()}}}
		undo := folderUndo{What: folderTrashed, Source: folder.SourceID, Folder: folder.ID, OldAbove: folder.AboveID, OldPath: folder.Path, Photos: contents.Photos}
		var taken []string
		for {
			place, err := files.PlaceInTrash(folder.Path, there.mark(), taken)
			if err != nil {
				return TrashedFolder{}, folderProblem(err)
			}
			move.Parts[0].To, undo.InTrash = place, place
			move.Entry = undo.entry(changeID, folderEntry{What: folderTrashed, Name: path.Base(folder.Path)})
			err = coordinator.beginFolder(ctx, session, folder, move, func(tx pgx.Tx) error { return known.begin(ctx, tx, move) })
			if errors.Is(err, sourcemutation.ErrTaken) {
				taken = append(taken, place)
				continue
			}
			if err != nil {
				return TrashedFolder{}, err
			}
			break
		}
		if err := coordinator.carryFolder(ctx, files, move, func() error {
			// Somebody can have saved something in there since.
			now, err := known.count(ctx, files, folder.Path, move.Parts[0].To)
			if err == nil && now != contents {
				err = &FolderRefused{Reason: FolderNotConfirmed, Contents: now}
			}
			return err
		}); err != nil {
			return TrashedFolder{}, err
		}
		return TrashedFolder{Change: changeID, Photos: contents.Photos, OtherFiles: contents.OtherFiles}, nil
	})
}

// readPhotosOf finds the photos that people see in a folder and below it.
func readPhotosOf(ctx context.Context, tx pgx.Tx, folder storedFolder) (photosOf, error) {
	rows, _ := tx.Query(ctx, `
		SELECT file.source_object_id::text, file.external_id, COALESCE(file.etag, ''), COALESCE(file.content_length, 0), file.path FROM carlina.source_objects AS file
		JOIN carlina.source_assets AS shown USING (source_object_id)
		JOIN carlina.listed_photos AS photo ON photo.asset_id = shown.asset_id AND photo.trashed_at IS NULL
		WHERE file.source_binding_id = $1::uuid AND file.state = 'active' AND file.mutation_state = 'active' AND starts_with(file.path, $2 || '/')
		LIMIT $3`, folder.SourceID, folder.Path, maximumTrashedFiles+1)
	photos := photosOf{}
	var place string
	var file photoInFolder
	if _, err := pgx.ForEachRow(rows, []any{&file.ID, &file.Identity, &file.ETag, &file.Size, &place}, func() error {
		photos[place] = file
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read the photos in a folder: %w", err)
	}
	if len(photos) > maximumTrashedFiles {
		return nil, refuse(FolderTooLarge)
	}
	return photos, nil
}

// count looks at everything in the folder, which is at a place now. ErrChanged means
// that a photo is not there, or not the one that the gallery knows.
func (photos photosOf) count(ctx context.Context, files changingSource, folder, now string) (FolderContents, error) {
	var contents FolderContents
	err := files.Walk(ctx, now, func(entry LocalEntry) error {
		place, _ := below(entry.Path, now, folder)
		photo, known := photos[place]
		switch {
		case entry.Foreign:
			return cloudRefuses(sourcemutation.NoTrash, nil)
		case entry.IsCollection:
			contents.Folders++
		case known && !photo.is(entry):
			return ErrChanged
		case known:
			contents.Photos++
		default:
			contents.OtherFiles++
		}
		if contents.OtherFiles > maximumTrashedFiles {
			return refuse(FolderTooLarge)
		}
		return nil
	})
	if err == nil && contents.Photos != len(photos) {
		err = ErrChanged
	}
	return contents, err
}

// begin writes down that the photos go to the trash with their folder. A place in the
// trash belongs to a photo also after somebody has taken its file out by hand.
func (photos photosOf) begin(ctx context.Context, tx pgx.Tx, move *fileMove) error {
	part := move.Parts[0]
	var taken bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT FROM carlina.source_objects
			WHERE trash_path IS NOT NULL AND starts_with(lower(normalize(trash_path)) || '/', lower(normalize($2)) || '/')
			  AND source_binding_id IN (SELECT carlina.same_files($1::uuid)))`,
		move.SourceID, part.To).Scan(&taken); err != nil {
		return fmt.Errorf("look for a photo that has a place already: %w", err)
	}
	if taken {
		return sourcemutation.ErrTaken
	}
	together := sourcemutation.Together{Operation: sourcemutation.Trash}
	for place, photo := range photos {
		inTrash, _ := below(place, part.From, part.To)
		together.Files, together.Places = append(together.Files, photo.ID), append(together.Places, inTrash)
	}
	return beginTogether(ctx, tx, together, move.Actor)
}

func beginTogether(ctx context.Context, tx pgx.Tx, together sourcemutation.Together, actor sourcemutation.Actor) error {
	err := together.Begin(ctx, tx, actor)
	if errors.Is(err, sourcemutation.ErrUnsupported) {
		return refuse(FolderBusy)
	}
	return err
}

// TakeBackFolder undoes a change of a folder, if the folder is still as the change has
// left it.
func (coordinator *Coordinator) TakeBackFolder(ctx context.Context, session identity.Session, change changelog.Entry, requestID string) error {
	var undo folderUndo
	if len(change.Undo) != 1 || json.Unmarshal(change.Undo[0].Change, &undo) != nil {
		return changelog.ErrChangedSince
	}
	take := coordinator.putFolderBack
	switch undo.What {
	case folderCreated:
		take = coordinator.removeMadeFolder
	case folderTrashed:
		take = coordinator.returnFolder
	}
	_, err := patiently(ctx, func() (struct{}, error) { return struct{}{}, take(ctx, session, undo, requestID) })
	var refused *FolderRefused
	if errors.As(err, &refused) && refused.Reason != FolderBusy {
		return changelog.ErrChangedSince
	}
	if err != nil {
		return err
	}
	return changelog.Done(ctx, coordinator.repository.pool, change)
}

// asLeft finds a folder that is still where a change has left it.
func (coordinator *Coordinator) asLeft(ctx context.Context, session identity.Session, undo folderUndo) (folder storedFolder, err error) {
	err = coordinator.inTransaction(ctx, func(tx pgx.Tx) (err error) {
		folder, err = coordinator.changeableFolder(ctx, tx, session, undo.Folder)
		return err
	})
	if err == nil && (folder.AboveID != undo.Above || path.Base(folder.Path) != undo.Name) {
		err = changelog.ErrChangedSince
	}
	return folder, err
}

func (coordinator *Coordinator) removeMadeFolder(ctx context.Context, session identity.Session, undo folderUndo, requestID string) error {
	folder, err := coordinator.asLeft(ctx, session, undo)
	if err != nil {
		return err
	}
	files, err := coordinator.openChanging(ctx, folder.SourceID)
	if err != nil {
		return err
	}
	defer files.Close()
	if err := files.RemoveFolder(ctx, folder.Path); errors.Is(err, ErrChanged) {
		return changelog.ErrChangedSince
	} else if hasNoAnswer(err) {
		return coordinator.surprised(ctx, folder.SourceID, err)
	} else if err != nil {
		return folderProblem(ignoreGone(err))
	}
	return coordinator.inTransaction(ctx, func(tx pgx.Tx) error {
		if err := files.Publish(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM carlina.source_folders WHERE folder_id = $1::uuid AND path = $2`, folder.ID, folder.Path); err != nil {
			return fmt.Errorf("forget a folder: %w", err)
		}
		if err := announce.Write(ctx, tx, folder.SourceID, announce.Change{From: folder.Path, IsFolder: true}); err != nil {
			return err
		}
		return coordinator.auditFolder(ctx, tx, session, folder.SourceID, "folder.removed", folder.ID, requestID)
	})
}

func (coordinator *Coordinator) putFolderBack(ctx context.Context, session identity.Session, undo folderUndo, requestID string) error {
	folder, err := coordinator.asLeft(ctx, session, undo)
	if err != nil {
		return err
	}
	above, err := coordinator.folderAgain(ctx, session, undo.Source, undo.OldAbove, path.Dir(undo.OldPath), false)
	if err != nil {
		return err
	}
	_, err = coordinator.placeFolder(ctx, session, folder, above, path.Base(undo.OldPath), nil, requestID)
	return err
}

// returnFolder brings a folder back from the trash, if all its photos are still in there.
func (coordinator *Coordinator) returnFolder(ctx context.Context, session identity.Session, undo folderUndo, requestID string) error {
	above, err := coordinator.folderAgain(ctx, session, undo.Source, undo.OldAbove, path.Dir(undo.OldPath), false)
	if err != nil {
		return err
	}
	files, err := coordinator.openChanging(ctx, undo.Source)
	if err != nil {
		return err
	}
	defer files.Close()
	there, err := files.At(ctx, undo.InTrash)
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrChanged) {
		return changelog.ErrChangedSince
	}
	if err != nil {
		return folderProblem(err)
	}
	to := joinLocalPath(above.Path, path.Base(undo.OldPath))
	if _, err := checkFree(ctx, files, "", to); err != nil {
		return folderProblem(err)
	}
	move := &fileMove{SourceID: undo.Source, Kind: moveRestore, Actor: actorOf(session, requestID),
		Parts: []movedPart{{From: undo.InTrash, To: to, Mark: there.mark()}}}
	if err := coordinator.beginFolder(ctx, session, above, move, func(tx pgx.Tx) error {
		together := sourcemutation.Together{Operation: sourcemutation.Restore}
		rows, _ := tx.Query(ctx, `
			SELECT source_object_id::text, trash_path FROM carlina.source_objects
			WHERE source_binding_id = $1::uuid AND mutation_state = 'trashed' AND trash_emptied_at IS NULL AND starts_with(trash_path, $2 || '/')`,
			undo.Source, undo.InTrash)
		var id, inTrash string
		if _, err := pgx.ForEachRow(rows, []any{&id, &inTrash}, func() error {
			place, _ := below(inTrash, undo.InTrash, to)
			together.Files, together.Places = append(together.Files, id), append(together.Places, place)
			return nil
		}); err != nil {
			return fmt.Errorf("read the photos of a folder in the trash: %w", err)
		}
		if len(together.Files) != undo.Photos {
			return changelog.ErrChangedSince
		}
		return beginTogether(ctx, tx, together, move.Actor)
	}); err != nil {
		return err
	}
	return coordinator.carryFolder(ctx, files, move, nil)
}

// folderAgain finds a folder by its ID, wherever it is now. If it is gone, it makes it
// again at the place where it was, and what was above it too. onlyPhotos is as in
// usableFolder.
func (coordinator *Coordinator) folderAgain(ctx context.Context, session identity.Session, sourceID, folderID, place string, onlyPhotos bool) (storedFolder, error) {
	var folder storedFolder
	var top, chosen string
	find := func(tx pgx.Tx) (err error) {
		if folder, err = coordinator.usableFolder(ctx, tx, session, folderID, onlyPhotos); !errors.Is(err, ErrNotFound) {
			return err
		}
		err = tx.QueryRow(ctx, `
			SELECT folder_id::text, path FROM carlina.source_folders WHERE source_binding_id = $1::uuid AND parent_id IS NULL`,
			sourceID).Scan(&top, &chosen)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("find the folder of a source: %w", err)
		}
		folder, err = coordinator.usableFolder(ctx, tx, session, top, onlyPhotos)
		return err
	}
	if err := coordinator.inTransaction(ctx, find); err != nil || chosen == "" {
		return folder, err
	}
	missing, inside := below(place, strings.TrimSuffix(chosen, "/"), "")
	if !inside {
		return storedFolder{}, changelog.ErrChangedSince
	}
	files, err := coordinator.openChanging(ctx, sourceID)
	if err != nil {
		return storedFolder{}, err
	}
	defer files.Close()
	for _, name := range strings.FieldsFunc(missing, func(letter rune) bool { return letter == '/' }) {
		next := joinLocalPath(folder.Path, name)
		made, err := files.MakeFolder(ctx, next)
		if errors.Is(err, sourcemutation.ErrTaken) {
			if made, err = files.At(ctx, next); err == nil && !made.IsCollection {
				return storedFolder{}, changelog.ErrChangedSince
			}
		}
		if err != nil {
			return storedFolder{}, folderProblem(err)
		}
		if err := coordinator.inTransaction(ctx, func(tx pgx.Tx) error {
			if err := files.Publish(ctx, tx); err != nil {
				return err
			}
			if err := lockFolder(ctx, tx, sourceID); err != nil {
				return err
			}
			id, err := coordinator.storeFolder(ctx, tx, folder, made)
			if err == nil {
				folder, err = coordinator.usableFolder(ctx, tx, session, id, onlyPhotos)
			}
			return err
		}); err != nil {
			return storedFolder{}, err
		}
	}
	return folder, nil
}
