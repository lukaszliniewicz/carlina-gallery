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
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sys/unix"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

// Reasons why a photo stays where it is. Problems with the disk or with Nextcloud have
// the reason of a CannotChange.
const (
	PhotoGone         = "gone" // also for a photo that the person may not see
	PhotoNameTaken    = "taken"
	PhotoOtherDrive   = "other_drive"
	PhotoLeftOut      = "left_out"
	PhotoBusy         = "busy"
	PhotoChangedSince = "changed_since"
)

// ReceivingFolder is a folder into which somebody may put photos.
type ReceivingFolder struct {
	folder storedFolder
	seen   *cloudMemory
}

// ReceivingFolder finds one for people who add photos to its library.
func (coordinator *Coordinator) ReceivingFolder(ctx context.Context, session identity.Session, folderID string) (receiving ReceivingFolder, err error) {
	receiving.seen = newCloudMemory()
	err = coordinator.inTransaction(ctx, func(tx pgx.Tx) (err error) {
		receiving.folder, err = coordinator.usableFolder(ctx, tx, session, folderID, true)
		return err
	})
	return receiving, err
}

// ReceivingFolderAgain also makes the folder again if it is gone, at the place where it
// was.
func (coordinator *Coordinator) ReceivingFolderAgain(ctx context.Context, session identity.Session, before PhotoPlace) (receiving ReceivingFolder, err error) {
	receiving.seen = newCloudMemory()
	receiving.folder, err = coordinator.folderAgain(ctx, session, before.Source, before.Folder, before.Path, true)
	return receiving, err
}

// FolderOf is where a photo is now. It returns ErrNotFound if that is no folder in which
// the gallery may change files.
func (coordinator *Coordinator) FolderOf(ctx context.Context, session identity.Session, photoID string) (ReceivingFolder, error) {
	var folderID string
	err := coordinator.repository.pool.QueryRow(ctx, `
		SELECT file.folder_id::text FROM carlina.source_assets AS shown JOIN carlina.source_objects AS file USING (source_object_id)
		JOIN carlina.source_bindings AS source_binding ON source_binding.source_binding_id = file.source_binding_id
		JOIN `+access.SourceOwnerSQL+`
		JOIN carlina.library_memberships AS member ON member.library_id = source_binding.library_id AND member.user_id = $2::uuid AND member.state = 'active'
		WHERE shown.asset_id = $1::uuid AND file.folder_id IS NOT NULL AND source_binding.may_change AND `+access.PermittedSourceSQL,
		photoID, session.User.ID).Scan(&folderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ReceivingFolder{}, ErrNotFound
	}
	if err != nil {
		return ReceivingFolder{}, fmt.Errorf("find the folder of a photo: %w", err)
	}
	return coordinator.ReceivingFolder(ctx, session, folderID)
}

// PhotoPlace is where a photo was, for the undo.
type PhotoPlace struct {
	Source string `json:"source"`
	Folder string `json:"folder"`
	Path   string `json:"path"`
	// Name is without the ending, and only there if the photo has got another one.
	Name string `json:"name,omitempty"`
}

// PhotosToMove are some photos that go to a folder, each with what belongs to it.
type PhotosToMove struct {
	Session   identity.Session
	RequestID string
	To        ReceivingFolder
	// Name is the new one without its ending, or empty.
	Name string
	// Number gives a photo a number if its name is taken.
	Number bool
	Photos []string
	// Chosen says which photos somebody has asked for. Those that are not in Photos
	// have their turn later, or go along.
	Chosen map[string]bool
	// LeftAs is what the change that is undone has made of the photos.
	LeftAs map[string]int64
	// May holds photos until the end of the transaction, and says why this person cannot
	// move some of them.
	May func(ctx context.Context, tx pgx.Tx, photos []string) (map[string]string, error)
	// Entry is what the log says, or nil for an undo.
	Entry *changelog.Entry
}

// PhotosMoved says what has become of photos, also of those that went along.
type PhotosMoved struct {
	Moved, Unchanged []string
	Refused          map[string]string
	// Along counts the files that nobody has chosen.
	Along int
}

// fileOfPhoto is a file that the gallery knows, with its photo if it shows one.
type fileOfPhoto struct{ ID, Path, ETag, State, Folder, Photo string }

const filesOfPhotos = `
	SELECT file.source_object_id::text, file.path, COALESCE(file.etag, ''), file.mutation_state, COALESCE(file.folder_id::text, ''), COALESCE(shown.asset_id::text, '')
	FROM carlina.source_objects AS file LEFT JOIN carlina.source_assets AS shown USING (source_object_id)
	WHERE file.source_binding_id = $1::uuid AND file.state = 'active' AND `

func readFilesOfPhotos(ctx context.Context, database queryer, which, sourceID string, wanted []string) (map[string]fileOfPhoto, error) {
	rows, err := database.Query(ctx, filesOfPhotos+which, sourceID, wanted)
	if err != nil {
		return nil, fmt.Errorf("read the files of photos: %w", err)
	}
	files, err := pgx.CollectRows(rows, pgx.RowToStructByPos[fileOfPhoto])
	if err != nil {
		return nil, fmt.Errorf("read the files of photos: %w", err)
	}
	byPath := make(map[string]fileOfPhoto, len(files))
	for _, file := range files {
		byPath[file.Path] = file
	}
	return byPath, nil
}

const (
	withPhotos = `shown.asset_id = ANY($2::uuid[])`
	withPaths  = `file.path = ANY($2::text[]) AND file.mutation_state <> 'trashed'`
)

// photoGroup are photos with one name, and all that belongs to them.
type photoGroup struct {
	// photos are those that the gallery shows, and chosen those that somebody has asked for.
	photos, chosen []string
	move           *fileMove
	// reason is why they stay according to the plan, stays the same under the locks, and
	// there says that they are where they are to go.
	reason, stays string
	there         bool
}

func (group *photoGroup) moves() bool {
	return group.reason == "" && group.stays == "" && !group.there
}

// MovePhotos gives some photos another folder, another name, or both. They all come from
// the source of that folder.
func (coordinator *Coordinator) MovePhotos(ctx context.Context, wish PhotosToMove) (PhotosMoved, error) {
	files, err := coordinator.openWithMemory(ctx, wish.To.folder.SourceID, wish.To.seen)
	if err != nil {
		return wish.refuseAll(err)
	}
	defer files.Close()
	plan, err := coordinator.planPhotos(ctx, wish, files)
	if err != nil {
		return wish.refuseAll(err)
	}
	if err := coordinator.beginPhotos(ctx, plan); err != nil {
		return wish.refuseAll(err)
	}
	var moves []*fileMove
	for _, group := range plan.groups {
		if !group.moves() {
			continue
		}
		if problem := group.move.run(ctx, files); problem != nil {
			group.stays = photoProblem(problem)
			if err := group.move.settle(ctx, files, problem); err != nil {
				if isSilent(err) {
					group.stays = sourcemutation.NoAnswer // Some of its files can have moved.
				}
				continue // A scan finds out when the time of the move is over.
			}
			if group.move.arrived() {
				group.stays = "" // Only the answer was lost.
			}
		}
		moves = append(moves, group.move)
	}
	if len(moves) == 0 {
		return plan.result(), nil
	}
	err = coordinator.record(ctx, files, nil, moves...)
	if hasNoAnswer(err) {
		return wish.refuseAll(err)
	}
	if errors.Is(err, errTakenOver) {
		// It has taken so long that a scan has begun to find out about some of them.
		err = nil
		for _, group := range plan.groups {
			if !group.moves() {
				continue
			}
			if one := coordinator.record(ctx, files, nil, group.move); errors.Is(one, errTakenOver) {
				group.stays = PhotoBusy
			} else {
				err = errors.Join(err, one)
			}
		}
	}
	return plan.result(), err
}

// refuseAll is for a folder that cannot change at the moment. Any other error stays one.
func (wish PhotosToMove) refuseAll(err error) (PhotosMoved, error) {
	var problem *CannotChange
	var refused *FolderRefused
	reason := PhotoBusy // the folder has just moved
	if errors.As(cannotChange(err), &problem) {
		reason = problem.Reason
	} else if !errors.As(err, &refused) {
		return PhotosMoved{}, err
	}
	moved := PhotosMoved{Refused: map[string]string{}}
	for _, id := range wish.Photos {
		moved.Refused[id] = reason
	}
	return moved, nil
}

func (plan *photoPlan) result() PhotosMoved {
	moved := PhotosMoved{Refused: map[string]string{}}
	for _, group := range plan.groups {
		reason := cmp.Or(group.stays, group.reason)
		switch {
		case reason != "":
			for _, id := range group.chosen {
				moved.Refused[id] = reason
			}
		case group.there:
			moved.Unchanged = append(moved.Unchanged, group.chosen...)
		default:
			moved.Moved = append(moved.Moved, group.chosen...)
			moved.Along += len(group.move.Parts) - len(group.chosen)
		}
	}
	return moved
}

func photoProblem(err error) string {
	var problem *CannotChange
	switch {
	case errors.Is(err, sourcemutation.ErrTaken):
		return PhotoNameTaken
	case errors.Is(err, unix.EXDEV):
		return PhotoOtherDrive
	case errors.As(cannotChange(err), &problem):
		return problem.Reason
	}
	return PhotoBusy
}

// stemOf is the name of a file without its last ending.
func stemOf(name string) string { return strings.TrimSuffix(name, path.Ext(name)) }

// partsOf finds the files that go with the chosen ones among those with the same name in
// a folder: a RAW file with its JPEG or HEIF, what other programs have written about a
// photo in "a.jpg.xmp" or "a.xmp", and the film of a Live Photo. What has only the name
// without the ending belongs to all photos of that name, so it stays if one of them does.
// byStem has the names of the folder without their last ending.
func partsOf(stem string, byStem map[string][]string, chosen map[string]bool) []string {
	about := func(name string) bool {
		ending := strings.ToLower(path.Ext(name))
		return ending == ".xmp" || ending == ".aae"
	}
	var photos, parts []string
	var raw, asked bool
	pair := func(name string) bool {
		format, _ := imageformat.FromFilename(name)
		return format.Raw || slices.Contains([]imageformat.Format{imageformat.FormatJPEG, imageformat.FormatHEIC, imageformat.FormatHEIF}, format.Format)
	}
	for _, name := range byStem[stem] {
		if format, isPhoto := imageformat.FromFilename(name); isPhoto {
			photos = append(photos, name)
			raw, asked = raw || format.Raw, asked || chosen[name] && pair(name)
		}
	}
	var picture bool
	for _, name := range photos {
		if chosen[name] || raw && asked && pair(name) {
			format, _ := imageformat.FromFilename(name)
			parts, picture = append(parts, name), picture || pair(name) && !format.Raw
		}
	}
	all := len(parts) == len(photos)
	for _, name := range slices.Clone(parts) {
		for _, other := range byStem[name] {
			if about(other) {
				parts = append(parts, other)
			}
		}
	}
	for _, name := range byStem[stem] {
		if all && (about(name) || picture && strings.EqualFold(path.Ext(name), ".mov")) {
			parts = append(parts, name)
		}
	}
	return parts
}

// photoPlan is what somebody wants with some photos, and what the disk has to say to it.
type photoPlan struct {
	PhotosToMove
	files changingSource
	// known are files of the gallery by their paths.
	known map[string]fileOfPhoto
	// taken are the names in the folder where the photos go, as foldName gives them.
	taken  map[string]bool
	groups []*photoGroup
}

// planPhotos decides what goes where. Nothing is certain before begin.
func (coordinator *Coordinator) planPhotos(ctx context.Context, wish PhotosToMove, files changingSource) (*photoPlan, error) {
	to := wish.To.folder
	names, err := files.Names(ctx, to.Path)
	if err != nil {
		return nil, err
	}
	plan := &photoPlan{PhotosToMove: wish, files: files, taken: map[string]bool{}}
	for _, name := range names {
		plan.taken[foldName(name)] = true
	}
	asked, err := readFilesOfPhotos(ctx, coordinator.repository.pool, withPhotos, to.SourceID, wish.Photos)
	if err != nil {
		return nil, err
	}
	places, folders, siblings := map[string]string{}, map[string]map[string][]string{}, []string{}
	for place, file := range asked {
		places[file.Photo] = place
		folder := path.Dir(place)
		if folders[folder] == nil {
			folders[folder] = map[string][]string{}
			if names, err = files.Names(ctx, folder); err != nil && !errors.Is(err, ErrNotFound) {
				return nil, err
			}
			for _, name := range names {
				folders[folder][stemOf(name)] = append(folders[folder][stemOf(name)], name)
			}
		}
		for _, name := range folders[folder][stemOf(path.Base(place))] {
			siblings = append(siblings, joinLocalPath(folder, name))
		}
	}
	if plan.known, err = readFilesOfPhotos(ctx, coordinator.repository.pool, withPaths, to.SourceID, siblings); err != nil {
		return nil, err
	}
	planned := map[string]bool{}
	for _, id := range wish.Photos {
		if planned[id] {
			continue // It goes with one before.
		}
		group := &photoGroup{photos: []string{id}, chosen: []string{id}, reason: PhotoOtherDrive}
		if place, inSource := places[id]; inSource {
			if group, err = plan.group(ctx, id, path.Dir(place), stemOf(path.Base(place)), folders[path.Dir(place)]); err != nil {
				return nil, err
			}
		}
		plan.groups = append(plan.groups, group)
		for _, id := range group.photos {
			planned[id] = true
		}
	}
	return plan, nil
}

// group finds out what goes with a photo, and where to.
func (plan *photoPlan) group(ctx context.Context, id, folder, stem string, byStem map[string][]string) (*photoGroup, error) {
	chosen := map[string]bool{}
	for _, name := range byStem[stem] {
		photo := plan.known[joinLocalPath(folder, name)].Photo
		chosen[name] = photo != "" && (photo == id || plan.Chosen[photo])
	}
	group := &photoGroup{move: &fileMove{SourceID: plan.To.folder.SourceID, Kind: moveFiles, Actor: actorOf(plan.Session, plan.RequestID)}}
	longest := 0
	for _, name := range partsOf(stem, byStem, chosen) {
		place := joinLocalPath(folder, name)
		file, known := plan.known[place]
		entry, err := plan.files.At(ctx, place)
		if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrChanged) {
			return nil, err
		}
		if other := err != nil || entry.IsCollection; other && !known {
			continue // for example a folder with the name "a.xmp"
		} else if other || known && file.ETag != entry.ETag || entry.ETag == "" {
			group.reason = sourcemutation.FileChanged // Without an ETag, nobody could tell later.
		}
		if file.Photo != "" {
			group.photos = append(group.photos, file.Photo)
			if chosen[name] {
				group.chosen = append(group.chosen, file.Photo)
			}
		}
		longest = max(longest, len(name)-len(stem))
		group.move.Parts = append(group.move.Parts, movedPart{From: place, Mark: entry.mark()})
	}
	if !slices.Contains(group.photos, id) { // It is not on the disk any more.
		return &photoGroup{photos: []string{id}, chosen: []string{id}, reason: sourcemutation.FileChanged}, nil
	}
	if group.reason != "" {
		return group, nil
	}
	wanted := cmp.Or(plan.Name, stem)
	if group.there = folder == plan.To.folder.Path && wanted == stem; group.there {
		return group, nil
	}
	for number := 1; ; number++ {
		err := plan.place(ctx, group.move.Parts, stem, numberedStem(wanted, number, longest))
		if errors.Is(err, sourcemutation.ErrTaken) && plan.Number {
			continue
		}
		if err != nil {
			group.reason = photoProblem(err)
			return group, nil
		}
		break
	}
	for _, part := range group.move.Parts {
		plan.taken[foldName(path.Base(part.To))] = true
	}
	return group, nil
}

// place gives the parts of a photo their new places, all with the same name but for the
// endings. ErrTaken means that one of them is not free.
func (plan *photoPlan) place(ctx context.Context, parts []movedPart, stem, name string) error {
	for index := range parts {
		part := &parts[index]
		part.To, part.Via = joinLocalPath(plan.To.folder.Path, name+strings.TrimPrefix(path.Base(part.From), stem)), ""
		if err := checkPlace(part.To); err != nil {
			return err
		}
		if path.Dir(part.From) != plan.To.folder.Path {
			if plan.taken[foldName(path.Base(part.To))] {
				return sourcemutation.ErrTaken
			}
			continue
		}
		var err error
		if part.Via, err = checkFree(ctx, plan.files, part.From, part.To); err != nil {
			return err
		}
	}
	return nil
}

// numberedStem is a name with a number that leaves room for an ending.
func numberedStem(stem string, number, ending int) string {
	addition := ""
	if number > 1 {
		addition = fmt.Sprintf(" (%d)", number)
	}
	for number > 1 && len(stem)+len(addition)+ending > maximumLocalNameBytes && stem != "" {
		_, last := utf8.DecodeLastRuneInString(stem)
		stem = stem[:len(stem)-last]
	}
	return stem + addition
}

// beginPhotos checks under the locks what has been planned, and writes down what is to move.
func (coordinator *Coordinator) beginPhotos(ctx context.Context, plan *photoPlan) error {
	return coordinator.inTransaction(ctx, func(tx pgx.Tx) error {
		begun, to := time.Now(), plan.To.folder
		if err := lockToMove(ctx, tx, to.SourceID); err != nil {
			return err
		}
		photos, places := slices.Clone(plan.Photos), []string{}
		for _, group := range plan.groups {
			photos = append(photos, group.photos...)
			if group.reason != "" {
				continue
			}
			for _, part := range group.move.Parts {
				if places = append(places, part.From); !group.there {
					places = append(places, part.To)
				}
			}
		}
		slices.Sort(photos)
		refused, err := plan.May(ctx, tx, slices.Compact(photos))
		if err != nil {
			return err
		}
		if now, err := coordinator.usableFolder(ctx, tx, plan.Session, to.ID, true); err != nil || now != to {
			return cmp.Or(err, refuse(FolderBusy))
		}
		known, err := readFilesOfPhotos(ctx, tx, withPaths, to.SourceID, places)
		if err != nil {
			return err
		}
		busy, err := coordinator.busyPlaces(ctx, tx, to.SourceID, places)
		if err != nil {
			return err
		}
		rules, err := coordinator.rulesOf(ctx, tx, to.SourceID)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(plan.groups, func(group *photoGroup) bool { return group.reason == sourcemutation.FileChanged }) {
			if err := askForScan(ctx, tx, to.SourceID); err != nil {
				return err
			}
		}
		for _, group := range plan.groups {
			if group.stays, err = group.check(plan, refused, known, busy, rules); err != nil {
				return err
			}
			if !group.moves() {
				continue
			}
			group.move.Entry = group.entry(plan)
			if err := group.move.writeDown(ctx, tx, begun, to.Kind); err != nil {
				return err
			}
		}
		return nil
	})
}

// check says why a group has to stay, now that nobody else changes it.
func (group *photoGroup) check(plan *photoPlan, refused map[string]string, known map[string]fileOfPhoto, busy map[string]bool, rules *scan) (string, error) {
	for _, id := range group.photos {
		if reason := refused[id]; reason == PhotoGone || reason != "" && group.reason == "" && !group.there {
			return reason, nil
		}
	}
	if group.reason != "" {
		return group.reason, nil
	}
	for _, part := range group.move.Parts {
		file, isKnown := known[part.From]
		if group.there {
			if file != plan.known[part.From] || busy[part.From] {
				return PhotoBusy, nil // It has just left.
			}
			continue
		}
		if left, was := plan.LeftAs[file.Photo]; was && left != leftAs(file.Folder, part.From) {
			return PhotoChangedSince, nil
		}
		if file != plan.known[part.From] || isKnown && file.State != string(sourcemutation.Active) || busy[part.From] || busy[part.To] {
			return PhotoBusy, nil
		}
		if !isKnown {
			continue
		}
		before, err := rules.shows(part.From)
		if err != nil {
			return "", err
		}
		if after, err := rules.shows(part.To); err != nil || before != after {
			return PhotoLeftOut, err
		}
	}
	return "", nil
}

// leftAs is what an undo compares: the folder of a photo, and its name.
func leftAs(folderID, place string) int64 {
	return changelog.Hash(map[string]any{"folder": folderID, "name": path.Base(place)})
}

// entry is what the log says about a group, with its way back.
func (group *photoGroup) entry(plan *photoPlan) *changelog.Entry {
	if plan.Entry == nil {
		return nil
	}
	entry, step := *plan.Entry, changelog.Step{Photos: group.chosen}
	var back PhotoPlace
	for _, part := range group.move.Parts {
		file := plan.known[part.From]
		if !slices.Contains(group.chosen, file.Photo) {
			continue
		}
		back = PhotoPlace{Source: plan.To.folder.SourceID, Folder: file.Folder, Path: path.Dir(part.From)}
		if stem := stemOf(path.Base(part.From)); stem != stemOf(path.Base(part.To)) {
			back.Name = stem
		}
		step.LeftAs = append(step.LeftAs, leftAs(plan.To.folder.ID, part.To))
	}
	step.Change, _ = json.Marshal(map[string]any{"back_to": back}) // it has only texts
	entry.Photos, entry.Undo = group.chosen, []changelog.Step{step}
	return &entry
}

// busyPlaces are those where something is moving, or to which a photo comes back from
// the trash.
func (coordinator *Coordinator) busyPlaces(ctx context.Context, tx pgx.Tx, sourceID string, places []string) (map[string]bool, error) {
	moving, err := movesSince(ctx, tx, sourceID, nil)
	if err != nil {
		return nil, err
	}
	busy := map[string]bool{}
	for _, place := range places {
		busy[place] = moving.covers(place)
	}
	rows, _ := tx.Query(ctx, `
		SELECT moving_to FROM carlina.source_objects
		WHERE source_binding_id IN (SELECT carlina.same_files($1::uuid)) AND moving_to = ANY($2::text[])`, sourceID, places)
	var place string
	if _, err := pgx.ForEachRow(rows, []any{&place}, func() error {
		busy[place] = true
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read which photos come back: %w", err)
	}
	return busy, nil
}
