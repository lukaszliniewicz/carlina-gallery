package source

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

// cloudTrash begins the place of a folder in the trash of Nextcloud. The ID of the folder
// follows, because nobody knows before what Nextcloud will call it there. No path of a
// file begins like this.
const cloudTrash = "//trash/"

// inCloudTrash takes such a place apart: the ID of the folder that somebody has deleted,
// and what is below it.
func inCloudTrash(place string) (id, below string, is bool) {
	place, is = strings.CutPrefix(place, cloudTrash)
	if index := strings.Index(place, "/"); index >= 0 {
		place, below = place[:index], place[index:]
	}
	id, _, _ = strings.Cut(place, ".")
	return id, below, is
}

// davChangingClient is what it takes to change files and folders in Nextcloud.
type davChangingClient interface {
	davMutationClient
	StatDAVEntry(ctx context.Context, userID, loginName string, password []byte, path string) (nextcloud.DAVEntry, error)
	MoveDAVEntry(ctx context.Context, userID, loginName string, password []byte, move nextcloud.DAVMoveRequest) error
	MakeDAVDirectory(ctx context.Context, userID, loginName string, password []byte, directory string) error
	DeleteDAVDirectory(ctx context.Context, userID, loginName string, password []byte, directory string) error
	FindDAVEntry(ctx context.Context, userID, loginName string, password []byte, fileID string) (nextcloud.DAVEntry, error)
	ListDAVTrashDirectory(ctx context.Context, userID, loginName string, password []byte, href string) ([]nextcloud.DAVEntry, error)
}

// changingCloud is a folder in Nextcloud for somebody who changes its files. Requests go
// out one after another. Each names the file that the gallery knows by its ID or its
// ETag, so that nothing happens to another one.
type changingCloud struct {
	coordinator *Coordinator
	source      sourceAccess
	tree        *nextcloudTree
	client      davChangingClient
	binding     nextcloudBinding
	*cloudMemory
}

// cloudMemory is what somebody has seen in Nextcloud while they move many photos, some at
// a time. A long folder is not listed again each time. That a listing can be old does no
// harm: Nextcloud compares the ETag of a file when it moves, and replaces nothing.
type cloudMemory struct {
	// folders has the entries of folders by their names.
	folders map[string]map[string]LocalEntry
	// silent is there after Nextcloud has not answered. Nobody waits for that twice.
	silent error
}

func newCloudMemory() *cloudMemory { return &cloudMemory{folders: map[string]map[string]LocalEntry{}} }

var (
	_ changingSource        = (*changingCloud)(nil)
	_ sourcemutation.Folder = (*photoInCloudTrash)(nil)
)

func (coordinator *Coordinator) openChangingCloud(ctx context.Context, sourceID string, source sourceAccess, memory *cloudMemory) (*changingCloud, error) {
	if memory.silent != nil {
		return nil, memory.silent
	}
	tree, binding, err := coordinator.openTree(ctx, source)
	if err != nil {
		return nil, cloudAway(err)
	}
	cloud := &changingCloud{coordinator: coordinator, source: source, tree: tree.(*nextcloudTree), binding: binding, cloudMemory: memory}
	var able bool
	if cloud.client, able = binding.DAV().(davChangingClient); !able {
		tree.Close()
		return nil, ErrInvalidInput
	}
	waiting, done := context.WithTimeout(ctx, nextcloudMutationRemoteBudget)
	defer done()
	if err := coordinator.acquireRemote(waiting); err != nil {
		tree.Close()
		return nil, cmp.Or(ctx.Err(), refuse(FolderBusy))
	}
	if _, err := coordinator.reach(waiting, coordinator.repository.pool, sourceID, source, tree); err != nil {
		cloud.Close()
		return nil, cloud.unanswered(ctx, cloudAway(err))
	}
	return cloud, nil
}

func (cloud *changingCloud) Close() {
	cloud.coordinator.releaseRemote()
	cloud.tree.Close()
}

// Publish refuses what a server has said that is not the Nextcloud of this gallery any
// more. So nobody knows what has become of the files.
func (cloud *changingCloud) Publish(ctx context.Context, tx pgx.Tx) error {
	err := publish(ctx, tx, cloud.binding)
	if errors.Is(err, nextcloudsettings.ErrChanged) || errors.Is(err, nextcloudsettings.ErrSwitchedOff) {
		return cloudRefuses(sourcemutation.NoAnswer, err)
	}
	return err
}

func cloudRefuses(reason string, cause error) error {
	return &CannotChange{Reason: reason, Cause: cause}
}

// hasNoAnswer is true if nobody knows what has become of a change, or will.
func hasNoAnswer(err error) bool {
	problem, ok := errors.AsType[*CannotChange](err)
	return ok && problem.Reason == sourcemutation.NoAnswer
}

// isSilent is true if there is no use in asking Nextcloud for more at the moment.
func isSilent(err error) bool {
	problem, ok := errors.AsType[*CannotChange](err)
	return ok && (problem.Reason == sourcemutation.NoAnswer || problem.Reason == sourcemutation.Unreachable || problem.Reason == sourcemutation.PasswordRefused)
}

// cloudAway says why the folder of a source cannot be reached.
func cloudAway(err error) error {
	problem := sourceUnavailable(err)
	if known, ok := errors.AsType[*unavailable](err); ok {
		problem = known
	}
	switch problem.reason {
	case unavailablePassword:
		return cloudRefuses(sourcemutation.PasswordRefused, err)
	case unavailableSilent, unavailableOff:
		return cloudRefuses(sourcemutation.Unreachable, err)
	}
	return cloudRefuses(sourcemutation.FolderAway, err)
}

// reading sorts the errors of requests that change nothing.
func (cloud *changingCloud) reading(ctx context.Context, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, nextcloud.ErrDAVNotFound):
		return ErrNotFound
	case errors.Is(err, nextcloud.ErrDAVForbidden):
		return cloudRefuses(sourcemutation.Refused, err)
	case errors.Is(err, nextcloud.ErrUnauthorized):
		return cloud.unanswered(ctx, cloudRefuses(sourcemutation.PasswordRefused, err))
	}
	return cloud.unanswered(ctx, cloudRefuses(sourcemutation.Unreachable, err))
}

// changing sorts the errors of requests that change something. NoAnswer means that nobody
// knows whether it has happened, or will. For an answer that says only that something has
// gone wrong, asBefore looks whether everything is still as it was. Nextcloud is done with
// the request then, and also gives this answer for some names that it does not allow.
func (cloud *changingCloud) changing(ctx context.Context, err error, asBefore func() bool) error {
	if err == nil {
		return nil
	}
	var remote *nextcloud.DAVRemoteError
	status := 0
	if errors.As(err, &remote) {
		status = remote.StatusCode
	}
	unsent, isNetwork := errors.AsType[*net.OpError](err)
	switch {
	case errors.Is(err, nextcloud.ErrDAVForbidden), status == http.StatusBadRequest, status == http.StatusMethodNotAllowed,
		status == http.StatusUnsupportedMediaType:
		return cloudRefuses(sourcemutation.Refused, err)
	case (status == http.StatusInternalServerError || status == http.StatusNotImplemented || status == http.StatusServiceUnavailable) && asBefore():
		return cloudRefuses(sourcemutation.Refused, err)
	case errors.Is(err, nextcloud.ErrDAVNotFound), errors.Is(err, nextcloud.ErrDAVPrecondition), status == http.StatusConflict:
		return ErrChanged // 409 is for a folder that is not there
	case errors.Is(err, nextcloud.ErrDAVInsufficientStorage):
		return cloudRefuses(sourcemutation.NoRoom, err)
	case status == http.StatusLocked:
		return cloudRefuses(sourcemutation.Locked, err)
	case errors.Is(err, nextcloud.ErrUnauthorized):
		return cloud.unanswered(ctx, cloudRefuses(sourcemutation.PasswordRefused, err))
	case status == http.StatusTooManyRequests, isNetwork && unsent.Op == "dial",
		errors.Is(err, nextcloudsettings.ErrChanged), errors.Is(err, nextcloudsettings.ErrSwitchedOff):
		return cloud.unanswered(ctx, cloudRefuses(sourcemutation.Unreachable, err))
	}
	return cloud.unanswered(ctx, cloudRefuses(sourcemutation.NoAnswer, err))
}

// unanswered remembers that there is no use in asking for more.
func (cloud *changingCloud) unanswered(ctx context.Context, problem error) error {
	if ctx.Err() == nil {
		if cloud.silent = problem; hasNoAnswer(problem) {
			cloud.silent = cloudRefuses(sourcemutation.Unreachable, problem)
		}
	}
	if errors.Is(problem, nextcloud.ErrUnauthorized) {
		// Its owner is asked for another password. That this has failed is no reason
		// to say something else here.
		_ = cloud.coordinator.passwordRejected(ctx, cloud.source, cloud.binding)
	}
	return problem
}

// describeCloud describes something as if it were on this server.
func describeCloud(entry nextcloud.DAVEntry, place string) LocalEntry {
	item := nextcloudEntry(entry)
	return LocalEntry{Path: place, Name: entry.Name, IsCollection: entry.IsCollection, ExternalID: item.ExternalID, ETag: item.ETag, Size: item.Bytes,
		Foreign: strings.ContainsAny(entry.Permissions, "SM")}
}

// list lists a folder, once for everybody who has the same memory.
func (cloud *changingCloud) list(ctx context.Context, folder string) (map[string]LocalEntry, error) {
	if known, listed := cloud.folders[folder]; listed {
		return known, nil
	}
	entries, err := cloud.client.ListDAVDirectory(ctx, cloud.tree.user, cloud.tree.login, cloud.tree.password, folder)
	if err != nil {
		return nil, cloud.reading(ctx, err)
	}
	inside := make(map[string]LocalEntry, len(entries))
	for _, entry := range entries[1:] {
		inside[entry.Name] = describeCloud(entry, joinLocalPath(folder, entry.Name))
	}
	cloud.folders[folder] = inside
	return inside, nil
}

func (cloud *changingCloud) Names(ctx context.Context, folder string) ([]string, error) {
	inside, err := cloud.list(ctx, folder)
	return slices.Collect(maps.Keys(inside)), err
}

func (cloud *changingCloud) At(ctx context.Context, place string) (LocalEntry, error) {
	if id, _, inTrash := inCloudTrash(place); inTrash {
		entry, err := cloud.trashed(ctx, id)
		return LocalEntry{Path: place, Name: entry.Filename, IsCollection: true, ExternalID: cloudIdentity + id}, err
	}
	if inside, listed := cloud.folders[path.Dir(place)]; listed && place != "/" {
		entry, there := inside[path.Base(place)]
		if !there {
			return entry, ErrNotFound
		}
		return entry, nil
	}
	return cloud.look(ctx, place)
}

// look asks Nextcloud in any case.
func (cloud *changingCloud) look(ctx context.Context, place string) (LocalEntry, error) {
	entry, err := cloud.client.StatDAVEntry(ctx, cloud.tree.user, cloud.tree.login, cloud.tree.password, place)
	if err != nil {
		return LocalEntry{}, cloud.reading(ctx, err)
	}
	if entry.Unreadable || entry.FileID == "" {
		return LocalEntry{}, ErrChanged
	}
	return describeCloud(entry, place), nil
}

// stays says whether something is still where it was.
func (cloud *changingCloud) stays(ctx context.Context, place, mark string) error {
	there, err := cloud.look(ctx, place)
	if err == nil && there.mark() != mark {
		err = ErrChanged
	}
	return err
}

// trashed finds something directly in the trash of Nextcloud by its ID.
func (cloud *changingCloud) trashed(ctx context.Context, id string) (nextcloud.DAVTrashEntry, error) {
	entries, err := cloud.client.ListDAVTrash(ctx, cloud.tree.user, cloud.tree.login, cloud.tree.password)
	if err != nil {
		return nextcloud.DAVTrashEntry{}, cloud.reading(ctx, err)
	}
	for _, entry := range entries {
		if entry.FileID == id && !entry.Unreadable {
			return entry, nil
		}
		if entry.Unreadable && (entry.FileID == "" || entry.FileID == id) {
			err = cloudRefuses(sourcemutation.Unreachable, errors.New("something in the trash of Nextcloud cannot be read"))
		}
	}
	return nextcloud.DAVTrashEntry{}, cmp.Or(err, ErrNotFound)
}

func (cloud *changingCloud) Walk(ctx context.Context, folder string, visit func(LocalEntry) error) error {
	var stopped error // by visit, and not by Nextcloud
	id, _, inTrash := inCloudTrash(folder)
	describe := func(below string, entry nextcloud.DAVEntry) error {
		item := describeCloud(entry, folder+below)
		if inTrash {
			item.ETag = "" // There it is only the time when it was deleted.
		}
		stopped = visit(item)
		return stopped
	}
	var err error
	if inTrash {
		var there nextcloud.DAVTrashEntry
		if there, err = cloud.trashed(ctx, id); err != nil {
			return err
		}
		err = cloud.tree.walkTrash(ctx, cloud.client, there.Href, describe)
	} else {
		err = walkCloud(func(below string) ([]nextcloud.DAVEntry, error) {
			return cloud.client.ListDAVDirectory(ctx, cloud.tree.user, cloud.tree.login, cloud.tree.password, folder+below)
		}, describe)
	}
	if stopped != nil {
		return stopped
	}
	return cloud.reading(ctx, err)
}

func (cloud *changingCloud) MakeFolder(ctx context.Context, place string) (LocalEntry, error) {
	err := cloud.client.MakeDAVDirectory(ctx, cloud.tree.user, cloud.tree.login, cloud.tree.password, place)
	cloud.forget()
	if remote, ok := errors.AsType[*nextcloud.DAVRemoteError](err); ok && remote.StatusCode == http.StatusMethodNotAllowed {
		return LocalEntry{}, sourcemutation.ErrTaken
	}
	if err = cloud.changing(ctx, err, func() bool { _, err := cloud.look(ctx, place); return errors.Is(err, ErrNotFound) }); err != nil && !hasNoAnswer(err) {
		return LocalEntry{}, err
	}
	// If the answer was lost, the folder can be there all the same.
	made, lookErr := cloud.look(ctx, place)
	switch {
	case lookErr == nil && made.IsCollection:
		return made, nil
	case err == nil && !errors.Is(lookErr, ErrNotFound):
		err = cloudRefuses(sourcemutation.NoAnswer, lookErr) // It is there, and a scan finds it.
	}
	return LocalEntry{}, cmp.Or(err, lookErr)
}

// RemoveFolder lets an empty folder go to the trash, because Nextcloud cannot delete one
// only if it is empty. If somebody has saved something in there at the last moment, it
// comes back. If it cannot, it stays in the trash with that, and a scan has to look.
func (cloud *changingCloud) RemoveFolder(ctx context.Context, place string) error {
	cloud.forget()
	there, err := cloud.At(ctx, place)
	if err != nil {
		return err
	}
	empty := func(folder string) error {
		return cloud.Walk(ctx, folder, func(LocalEntry) error { return ErrChanged })
	}
	if err := empty(place); err != nil {
		return err
	}
	inTrash, _ := cloud.PlaceInTrash(place, there.mark(), nil)
	if err := cloud.Move(ctx, place, inTrash, there.mark()); err != nil {
		return err
	}
	if err = empty(inTrash); err != nil {
		if stays := cloud.Move(ctx, inTrash, place, there.mark()); stays != nil {
			return cloudRefuses(sourcemutation.NoAnswer, stays)
		}
	}
	return err
}

// PlaceInTrash has a number if a photo that was in the same folder before still has the
// place without one.
func (cloud *changingCloud) PlaceInTrash(_, mark string, taken []string) (string, error) {
	place := cloudTrash + strings.TrimPrefix(mark, cloudIdentity)
	if len(taken) > 0 {
		place += fmt.Sprintf(".%d", len(taken)+1)
	}
	return place, nil
}

func (cloud *changingCloud) Move(ctx context.Context, from, to, mark string) error {
	if err := cmp.Or(ctx.Err(), cloud.silent); err != nil {
		return err
	}
	var err error
	_, _, goes := inCloudTrash(to)
	id, _, comes := inCloudTrash(from)
	switch {
	case goes:
		err = cloud.toTrash(ctx, from, mark)
	case comes:
		if err = cloud.takes(ctx, to, mark); err == nil {
			err = cloud.outOfTrash(ctx, to, mark, func() (nextcloud.DAVTrashEntry, error) { return cloud.trashed(ctx, id) })
		}
	default:
		err = cloud.place(ctx, from, to, mark)
	}
	if err != nil {
		cloud.forget()
	}
	return err
}

func (cloud *changingCloud) forget() { clear(cloud.folders) }

// place moves something from one folder to another. Nextcloud looks at the ETag of a file
// itself at that moment, but not at that of a folder.
func (cloud *changingCloud) place(ctx context.Context, from, to, mark string) error {
	if _, err := nextcloud.NormalizeDAVPath(to); err != nil {
		return cloudRefuses(sourcemutation.Refused, err)
	}
	_, etag, isFile := strings.Cut(mark, " ")
	if isFile && etag == "" {
		return ErrChanged // Nextcloud would move whatever is there.
	}
	if !isFile {
		if err := cloud.stays(ctx, from, mark); err != nil {
			return err
		}
	}
	err := cloud.client.MoveDAVEntry(ctx, cloud.tree.user, cloud.tree.login, cloud.tree.password, nextcloud.DAVMoveRequest{From: from, To: to, ExpectedETag: etag})
	if errors.Is(err, nextcloud.ErrDAVPrecondition) {
		// It has the same answer for a file that has changed and for a name that is taken.
		if _, err := cloud.look(ctx, to); !errors.Is(err, ErrNotFound) {
			return cmp.Or(err, sourcemutation.ErrTaken)
		}
	}
	if err != nil {
		return cloud.changing(ctx, err, func() bool { return cloud.stays(ctx, from, mark) == nil })
	}
	moved := cloud.folders[path.Dir(from)][path.Base(from)]
	delete(cloud.folders[path.Dir(from)], path.Base(from))
	if inside, listed := cloud.folders[path.Dir(to)]; listed {
		moved.Path, moved.Name = to, path.Base(to)
		inside[moved.Name] = moved
	}
	return nil
}

// toTrash deletes a folder, if Nextcloud keeps what is deleted. That is the last question
// before, because the answer can change.
func (cloud *changingCloud) toTrash(ctx context.Context, folder, mark string) error {
	there, err := cloud.look(ctx, folder)
	if err == nil && there.mark() != mark {
		err = ErrChanged
	}
	if err != nil {
		return err
	}
	keeps, err := cloud.client.KeepsDeletedFiles(ctx, cloud.tree.login, cloud.tree.password)
	if err != nil {
		return cloud.reading(ctx, err)
	}
	if !keeps || there.Foreign {
		return cloudRefuses(sourcemutation.NoTrash, nil)
	}
	err = cloud.client.DeleteDAVDirectory(ctx, cloud.tree.user, cloud.tree.login, cloud.tree.password, folder)
	return cloud.changing(ctx, err, func() bool { return cloud.stays(ctx, folder, mark) == nil })
}

// takes says whether something can go from the trash to a place. Nextcloud takes it out
// first, so it could not stay in the trash if the name is taken.
func (cloud *changingCloud) takes(ctx context.Context, place, mark string) error {
	there, err := cloud.look(ctx, place)
	switch {
	case errors.Is(err, ErrNotFound), err == nil && !isAnother(there.mark(), mark):
		return nil
	case err == nil, errors.Is(err, ErrChanged):
		return sourcemutation.ErrTaken
	}
	return err
}

// outOfTrash brings something back in two steps. Nextcloud alone decides where it goes at
// first: to its old folder, under another name if its own is taken, or to the top of the
// account if the folder is gone. From there it goes where it is wanted. If the gallery has
// stopped in between, it is not in the trash any more, and only the second step is left.
func (cloud *changingCloud) outOfTrash(ctx context.Context, to, mark string, find func() (nextcloud.DAVTrashEntry, error)) error {
	entry, err := find()
	if err == nil {
		err = cloud.client.RestoreDAVTrashObject(ctx, cloud.tree.user, cloud.tree.login, cloud.tree.password, entry)
		err = cloud.changing(ctx, err, func() bool { _, err := find(); return err == nil })
	}
	if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrChanged) {
		return err
	}
	if err = cloud.bringTo(ctx, to, mark); isSilent(err) {
		return cloudRefuses(sourcemutation.NoAnswer, err) // Only the first step is certain.
	}
	return err
}

// bringTo moves something from wherever it is.
func (cloud *changingCloud) bringTo(ctx context.Context, to, mark string) error {
	// Nextcloud says that it has restored something also if it has not.
	place, err := cloud.Elsewhere(ctx, mark)
	switch {
	case err != nil || place == to:
		return err
	case place == "":
		return ErrChanged
	}
	there, err := cloud.look(ctx, place)
	if err == nil && isAnother(there.mark(), mark) {
		err = ErrChanged // Somebody was faster.
	}
	if err != nil {
		return err
	}
	return cloud.place(ctx, place, to, there.mark())
}

// Elsewhere looks for something by its ID in the whole account.
func (cloud *changingCloud) Elsewhere(ctx context.Context, mark string) (string, error) {
	id, _, _ := strings.Cut(strings.TrimPrefix(mark, cloudIdentity), " ")
	entry, err := cloud.client.FindDAVEntry(ctx, cloud.tree.user, cloud.tree.login, cloud.tree.password, id)
	if errors.Is(err, nextcloud.ErrDAVNotFound) {
		return "", nil
	}
	return entry.Path, cloud.reading(ctx, err)
}

// photoInCloudTrash is a photo that has gone to the trash of Nextcloud with its folder,
// and comes back alone. Its place in the trash begins with that of the folder.
type photoInCloudTrash struct {
	*changingCloud
	// identity is what a scan knows the file by.
	identity string
}

func (*photoInCloudTrash) FreeInTrash(string, []string) (string, error) {
	return "", sourcemutation.ErrUnsupported // Nextcloud has another way for one photo.
}

func (*photoInCloudTrash) PutBack(string, string) error { return nil }

// Free also takes the place where the photo is already, because somebody can have restored
// it in Nextcloud.
func (photo *photoInCloudTrash) Free(ctx context.Context, wanted string, taken []string) (string, error) {
	for number := 1; ; number++ {
		name := joinLocalPath(path.Dir(wanted), numbered(path.Base(wanted), number))
		if slices.Contains(taken, name) {
			continue
		}
		there, err := photo.look(ctx, name)
		if errors.Is(err, ErrNotFound) || err == nil && there.ExternalID == photo.identity {
			return name, nil
		}
		if err != nil {
			return "", err
		}
	}
}

// find looks for the photo in the folder with which it has gone to the trash.
func (photo *photoInCloudTrash) find(ctx context.Context, place string) (nextcloud.DAVTrashEntry, error) {
	id, below, _ := inCloudTrash(place)
	folder, err := photo.trashed(ctx, id)
	if err != nil {
		return folder, err
	}
	entries, err := photo.client.ListDAVTrashDirectory(ctx, photo.tree.user, photo.tree.login, photo.tree.password, folder.Href+strings.TrimSuffix(path.Dir(below), "/"))
	if err != nil {
		return nextcloud.DAVTrashEntry{}, photo.reading(ctx, err)
	}
	for _, entry := range entries[1:] {
		if nextcloudEntry(entry).ExternalID == photo.identity {
			return nextcloud.DAVTrashEntry{Href: entry.Path, FileID: entry.FileID, Filename: entry.Name}, nil
		}
	}
	return nextcloud.DAVTrashEntry{}, ErrNotFound
}

// Look also finds the photo in its old place, the trash, when it has left that and is not
// yet where it is to go. Then only the last step is left for Move.
func (photo *photoInCloudTrash) Look(ctx context.Context, place, _ string) (string, error) {
	var err error
	if _, _, inTrash := inCloudTrash(place); !inTrash {
		var there LocalEntry
		if there, err = photo.look(ctx, place); err == nil && there.ExternalID != photo.identity {
			err = ErrChanged
		}
	} else if _, err = photo.find(ctx, place); errors.Is(err, ErrNotFound) {
		var elsewhere string
		if elsewhere, err = photo.Elsewhere(ctx, photo.identity); err == nil && elsewhere == "" {
			err = ErrNotFound
		}
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrChanged) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return photo.identity, nil
}

func (photo *photoInCloudTrash) Move(ctx context.Context, from, to, _ string) error {
	if err := photo.makeFolders(ctx, path.Dir(to)); hasNoAnswer(err) {
		return cloudRefuses(sourcemutation.Unreachable, err) // That was not about the photo.
	} else if err != nil {
		return err
	}
	find := func() (nextcloud.DAVTrashEntry, error) { return photo.find(ctx, from) }
	err := cannotChange(photo.outOfTrash(ctx, to, photo.identity, find))
	if hasNoAnswer(err) {
		return fmt.Errorf("%w: %s", sourcemutation.ErrMayStillMove, err) //nolint:errorlint
	}
	if _, refused := errors.AsType[*CannotChange](err); refused {
		// Whoever says why a photo cannot move says that it is where it was.
		if _, left := find(); left != nil {
			return fmt.Errorf("a photo has not come all the way out of the trash: %s", err) //nolint:errorlint
		}
	}
	return err
}

// makeFolders makes a folder again that is gone.
func (cloud *changingCloud) makeFolders(ctx context.Context, folder string) error {
	if folder == "/" {
		return nil
	}
	_, err := cloud.look(ctx, folder)
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	if err := cloud.makeFolders(ctx, path.Dir(folder)); err != nil {
		return err
	}
	if _, err = cloud.MakeFolder(ctx, folder); errors.Is(err, sourcemutation.ErrTaken) {
		return nil
	}
	return err
}
