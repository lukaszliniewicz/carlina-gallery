//go:build linux

package source

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

// Everything here changes files of somebody else. So each step begins at the open
// folder and holds the folders open in which it changes something: whatever anybody
// does to a path meanwhile, the step cannot end up elsewhere.

// openParent opens the folder in which something is to change.
func (folder *localFolder) openParent(entryPath string) (int, error) {
	return folder.openInside(path.Dir(entryPath), unix.O_RDONLY|unix.O_DIRECTORY)
}

// openParentOf opens the folder of a known file. If a link or another drive has taken
// the place of a folder, what was in there is not there any more.
func (folder *localFolder) openParentOf(filePath string) (int, error) {
	parent, err := folder.openParent(filePath)
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.EXDEV) {
		return -1, ErrNotFound
	}
	return parent, err
}

// look describes the file at a path. ErrChanged means that something else is there.
func (folder *localFolder) look(filePath string) (LocalEntry, error) {
	parent, err := folder.openParentOf(filePath)
	if err != nil {
		return LocalEntry{}, err
	}
	defer unix.Close(parent) //nolint:errcheck
	return folder.lookIn(parent, filePath)
}

func (folder *localFolder) lookIn(parent int, filePath string) (LocalEntry, error) {
	entry, err := folder.describe(parent, filePath)
	if err == nil && entry.IsCollection {
		return LocalEntry{}, ErrChanged
	}
	return entry, err
}

// describe is lookIn for files and folders.
func (folder *localFolder) describe(parent int, entryPath string) (LocalEntry, error) {
	stat, err := statLocal(parent, path.Base(entryPath))
	if err != nil {
		return LocalEntry{}, err
	}
	if kind := stat.Mode & unix.S_IFMT; kind != unix.S_IFREG && kind != unix.S_IFDIR || stat.Mnt_id != folder.mount {
		return LocalEntry{}, ErrChanged
	}
	return folder.entry(entryPath, stat), nil
}

// at describes the file or folder at a path.
func (folder *localFolder) at(entryPath string) (LocalEntry, error) {
	parent, err := folder.openParentOf(entryPath)
	if err != nil {
		return LocalEntry{}, err
	}
	defer unix.Close(parent) //nolint:errcheck
	return folder.describe(parent, entryPath)
}

// names are those of everything in a folder, also of what the gallery leaves out.
func (folder *localFolder) names(directory string) ([]string, error) {
	fd, err := folder.openInside(directory, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return nil, err
	}
	opened := os.NewFile(uintptr(fd), "folder")
	defer opened.Close() //nolint:errcheck
	return opened.Readdirnames(-1)
}

// walk calls visit for everything below a folder. Links and other drives are there, but
// it does not go into them.
func (folder *localFolder) walk(ctx context.Context, directory string, visit func(LocalEntry) error) error {
	names, err := folder.names(directory)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		entryPath := joinLocalPath(directory, name)
		entry, err := folder.at(entryPath)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if errors.Is(err, ErrChanged) {
			entry, err = LocalEntry{Path: entryPath, Name: name, Skipped: skippedSpecial}, nil
		}
		if err == nil {
			err = visit(entry)
		}
		if err == nil && entry.IsCollection {
			err = folder.walk(ctx, entryPath, visit)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (folder *localFolder) makeFolder(directory string) (LocalEntry, error) {
	parent, err := folder.openParentOf(directory)
	if err != nil {
		return LocalEntry{}, err
	}
	defer unix.Close(parent) //nolint:errcheck
	if err := unix.Mkdirat(parent, path.Base(directory), 0o777); errors.Is(err, unix.EEXIST) {
		return LocalEntry{}, sourcemutation.ErrTaken
	} else if err != nil {
		return LocalEntry{}, err
	}
	if err := syncFolder(parent); err != nil {
		return LocalEntry{}, err
	}
	return folder.describe(parent, directory)
}

// removeFolder removes an empty folder. ErrChanged means that something is in it.
func (folder *localFolder) removeFolder(directory string) error {
	parent, err := folder.openParentOf(directory)
	if err != nil {
		return err
	}
	defer unix.Close(parent) //nolint:errcheck
	switch err := unix.Unlinkat(parent, path.Base(directory), unix.AT_REMOVEDIR); {
	case errors.Is(err, unix.ENOTEMPTY), errors.Is(err, unix.EEXIST), errors.Is(err, unix.ENOTDIR):
		return ErrChanged
	case errors.Is(err, unix.ENOENT):
		return ErrNotFound
	case err != nil:
		return err
	}
	return syncFolder(parent)
}

// free gives the path itself if nothing is there and it is not taken, or else one with a
// number.
func (folder *localFolder) free(wanted string, taken []string) (string, error) {
	parent, err := folder.openParent(wanted)
	empty := errors.Is(err, ErrNotFound) // move makes the folder
	if err != nil && !empty {
		return "", err
	}
	if !empty {
		defer unix.Close(parent) //nolint:errcheck
	}
	for number := 1; ; number++ {
		name := numbered(path.Base(wanted), number)
		place := joinLocalPath(path.Dir(wanted), name)
		if slices.Contains(taken, place) {
			continue
		}
		if empty {
			return place, nil
		}
		if _, err := statLocal(parent, name); errors.Is(err, ErrNotFound) {
			return place, nil
		} else if err != nil {
			return "", err
		}
	}
}

// move gives the file or folder with this mark another place in the folder, and makes
// the folders that are missing there. It never replaces anything, and does not begin when
// ctx is over. If the error has a reason for cannotChange, nothing has moved.
func (folder *localFolder) move(ctx context.Context, from, to, mark string) (LocalEntry, error) {
	source, err := folder.openParentOf(from)
	if err != nil {
		return LocalEntry{}, err
	}
	defer unix.Close(source) //nolint:errcheck
	file, err := folder.describe(source, from)
	if err != nil {
		return LocalEntry{}, err
	}
	if file.mark() != mark {
		return LocalEntry{}, ErrChanged
	}
	target, err := folder.makeFolders(path.Dir(to))
	if err != nil {
		return LocalEntry{}, err
	}
	defer unix.Close(target) //nolint:errcheck
	return folder.moveBetween(ctx, source, target, from, to, mark)
}

// moveBetween looks again after the move, because somebody can have put something
// else in the place of the file since the first look.
func (folder *localFolder) moveBetween(ctx context.Context, source, target int, from, to, mark string) (LocalEntry, error) {
	if err := ctx.Err(); err != nil {
		return LocalEntry{}, err
	}
	err := renameToNew(source, path.Base(from), target, path.Base(to))
	if errors.Is(err, ErrNotFound) {
		if _, err := folder.describe(source, from); err == nil {
			return LocalEntry{}, errors.New("somebody removed the folder that a file was to go to")
		}
	}
	if err != nil {
		return LocalEntry{}, err
	}
	file, err := folder.describe(target, to)
	switch {
	case err == nil && file.mark() == mark:
		if err := errors.Join(syncFolder(target), syncFolder(source)); err != nil {
			return file, fmt.Errorf("sync the folders of a file that has moved: %v", err) //nolint:errorlint
		}
		return file, nil
	case errors.Is(err, ErrNotFound):
		return LocalEntry{}, ErrChanged // somebody has moved it on already
	case err != nil && !errors.Is(err, ErrChanged):
		return LocalEntry{}, fmt.Errorf("look at a file that has moved: %v", err) //nolint:errorlint
	}
	return LocalEntry{}, errors.Join(ErrChanged, putBackBetween(source, target, from, to))
}

// putBackBetween returns something to where it was, under another name if there is
// something again.
func putBackBetween(source, target int, from, to string) error {
	for number := 1; ; number++ {
		err := renameToNew(target, path.Base(to), source, numbered(path.Base(from), number))
		if !errors.Is(err, sourcemutation.ErrTaken) {
			return err
		}
	}
}

// putBack is for a worker that finds something at the new place of a file which is not
// that file. It makes the old folder again if that is gone.
func (folder *localFolder) putBack(from, to string) error {
	target, err := folder.openParentOf(to)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(target) //nolint:errcheck
	if _, err := statLocal(target, path.Base(to)); errors.Is(err, ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	source, err := folder.makeFolders(path.Dir(from))
	if err != nil {
		return err
	}
	defer unix.Close(source) //nolint:errcheck
	if err := putBackBetween(source, target, from, to); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if err := errors.Join(syncFolder(source), syncFolder(target)); err != nil {
		return err
	}
	folder.tidyTrash(to)
	return nil
}

// makeFolders opens a folder, and makes what is missing on the way to it.
func (folder *localFolder) makeFolders(directory string) (int, error) {
	relative, err := localPathRelativeTo(folder.path, directory)
	if err != nil {
		return -1, err
	}
	current, err := openLocalPath(folder.fd, ".", unix.O_RDONLY|unix.O_DIRECTORY, unix.RESOLVE_NO_XDEV)
	if err != nil {
		return -1, err
	}
	for _, name := range strings.FieldsFunc(relative, func(letter rune) bool { return letter == '/' }) {
		next, err := openLocalPath(current, name, unix.O_RDONLY|unix.O_DIRECTORY, unix.RESOLVE_NO_XDEV)
		if errors.Is(err, ErrNotFound) {
			mode := uint32(0o777)
			if name == trashFolder {
				// The folders in it can be ones that were not for everybody.
				mode = 0o700
			}
			if err = unix.Mkdirat(current, name, mode); err == nil || errors.Is(err, unix.EEXIST) {
				if err = syncFolder(current); err == nil {
					next, err = openLocalPath(current, name, unix.O_RDONLY|unix.O_DIRECTORY, unix.RESOLVE_NO_XDEV)
				}
			}
		}
		_ = unix.Close(current)
		if err != nil {
			return -1, err
		}
		current = next
	}
	return current, nil
}

// fileInTrash is a file in the trash that somebody wants to delete for good. It stays
// open between the look at what is in it and the deletion.
type fileInTrash struct {
	folder *localFolder
	parent int
	file   *localFile
	digest string
	// decided: the file is closed, so nobody can look again, and answer is what came of it.
	decided bool
	answer  error
}

// openInTrash reads what is at a place in the trash of the folder.
func (folder *localFolder) openInTrash(ctx context.Context, filePath string) (*fileInTrash, error) {
	if !strings.HasPrefix(filePath, joinLocalPath(folder.path, trashFolder)+"/") {
		return nil, ErrLocalPath
	}
	parent, err := folder.openParentOf(filePath)
	if err != nil {
		return nil, err
	}
	found := &fileInTrash{folder: folder, parent: parent}
	if _, err = folder.lookIn(parent, filePath); err == nil {
		found.file, err = folder.open(filePath)
	}
	if err == nil {
		// Reading a long video ends when the worker has to.
		defer context.AfterFunc(ctx, func() { _ = found.file.Close() })()
		hash := sha256.New()
		_, err = io.Copy(hash, found.file)
		found.digest = hex.EncodeToString(hash.Sum(nil))
	} else if errors.Is(err, ErrChanged) {
		return found, nil // a link or a folder
	}
	if err != nil {
		found.Close()
		return nil, err
	}
	return found, nil
}

// SHA256 is empty if there is something else than a file.
func (found *fileInTrash) SHA256() string { return found.digest }

// Delete deletes the file that was read. ErrChanged means that there is another one by
// now, or that somebody has written to it. The second call has the answer of the first.
func (found *fileInTrash) Delete() error {
	if found.file == nil {
		return ErrChanged
	}
	if !found.decided {
		found.answer = found.delete()
		found.decided = true
	}
	return found.answer
}

func (found *fileInTrash) delete() error {
	filePath := found.file.entry.Path
	read, err := statLocal(int(found.file.file.Fd()), "")
	if err != nil {
		return err
	}
	// Some network drives do not delete a file that is open. It is closed before the last
	// look, so that nothing comes between that and the deletion.
	_ = found.file.Close()
	now, err := statLocal(found.parent, path.Base(filePath))
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if now.Ino != read.Ino || now.Ctime != found.file.changedAt || found.folder.entry(filePath, now).ETag != found.file.entry.ETag {
		return ErrChanged
	}
	if err := unix.Unlinkat(found.parent, path.Base(filePath), 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	// The file is gone, also if the disk has a problem with writing that down. Whoever
	// tried again would find no file, so an error here would only say that it is there.
	_ = syncFolder(found.parent)
	found.folder.tidyTrash(filePath)
	return nil
}

func (found *fileInTrash) Close() {
	_ = unix.Close(found.parent)
	if found.file != nil {
		_ = found.file.Close()
	}
}

// tidyTrash removes the folders in the trash that are empty now that a file has
// left them, and then the trash itself.
func (folder *localFolder) tidyTrash(filePath string) {
	trash := joinLocalPath(folder.path, trashFolder)
	for directory := path.Dir(filePath); directory == trash || strings.HasPrefix(directory, trash+"/"); directory = path.Dir(directory) {
		parent, err := folder.openParent(directory)
		if err != nil {
			return
		}
		err = unix.Unlinkat(parent, path.Base(directory), unix.AT_REMOVEDIR)
		_ = unix.Close(parent)
		if err != nil {
			return
		}
	}
}

// add makes a new file. It is written under the name of a part in the same folder, and
// gets its own when all of it is on the disk and ready has agreed. The folder stays open
// meanwhile, so if somebody moves it, the file goes with it. Nothing is replaced.
func (folder *localFolder) add(filePath, part string, content io.Reader, ready func(file LocalEntry, digest string) error) (err error) {
	if !strings.HasSuffix(part, partSuffix) || strings.Contains(part, "/") {
		return ErrLocalPath
	}
	parent, err := folder.openParent(filePath)
	if errors.Is(err, ErrNotFound) {
		return &CannotChange{Reason: sourcemutation.FolderAway, Cause: err}
	}
	if err != nil {
		return err
	}
	defer unix.Close(parent) //nolint:errcheck
	if _, err := statLocal(parent, path.Base(filePath)); err == nil {
		return sourcemutation.ErrTaken
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	fd, err := unix.Openat(parent, part, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o666)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), "new-photo")
	defer func() {
		_ = file.Close()
		if err != nil {
			_ = unix.Unlinkat(parent, part, 0)
		}
	}()
	hash := sha256.New()
	if _, err := io.Copy(io.MultiWriter(file, hash), content); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	stat, err := statLocal(int(file.Fd()), "")
	if err != nil {
		return err
	}
	if err := ready(folder.entry(filePath, stat), hex.EncodeToString(hash.Sum(nil))); err != nil {
		return err
	}
	if err := renameToNew(parent, part, parent, path.Base(filePath)); err != nil {
		return err
	}
	return syncFolder(parent)
}

// removePart deletes what is left of an upload that did not come to an end.
func (folder *localFolder) removePart(filePath string) error {
	if !strings.HasSuffix(filePath, partSuffix) {
		return ErrLocalPath
	}
	parent, err := folder.openParent(filePath)
	if err == nil {
		defer unix.Close(parent) //nolint:errcheck
		err = unix.Unlinkat(parent, path.Base(filePath), 0)
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, unix.ENOENT) {
		return nil
	}
	return err
}

// tryChanges finds out whether the gallery may do in a folder what it does with
// photos. It uses small files with names of its own, and leaves nothing behind.
func (folder *localFolder) tryChanges(ctx context.Context) (err error) {
	name := ".carlina-" + rand.Text()
	first, second := joinLocalPath(folder.path, name+"-1"+partSuffix), joinLocalPath(folder.path, name+"-2"+partSuffix)
	inTrash := joinLocalPath(joinLocalPath(folder.path, trashFolder), name+partSuffix)
	defer func() {
		for _, file := range []string{first, second, inTrash} {
			err = errors.Join(err, folder.removePart(file))
		}
		folder.tidyTrash(inTrash)
	}()
	moveNew := func(path string) error {
		var etag string
		if err := folder.add(path, name+partSuffix, strings.NewReader("Carlina Gallery tries whether it may change files here."),
			func(file LocalEntry, _ string) error { etag = file.ETag; return nil }); err != nil {
			return err
		}
		_, err := folder.move(ctx, path, inTrash, etag)
		return err
	}
	if err := moveNew(first); err != nil {
		return err
	}
	// A drive that replaces a file although it was told not to is not safe.
	if err := moveNew(second); !errors.Is(err, sourcemutation.ErrTaken) {
		return errors.Join(unix.EOPNOTSUPP, err)
	}
	return nil
}

func renameToNew(fromFolder int, from string, toFolder int, to string) error {
	err := unix.Renameat2(fromFolder, from, toFolder, to, unix.RENAME_NOREPLACE)
	switch {
	case errors.Is(err, unix.EEXIST):
		return sourcemutation.ErrTaken
	case errors.Is(err, unix.ENOENT):
		return ErrNotFound
	}
	return err
}

// syncFolder makes sure that the names in a folder are on the disk. Some network
// drives cannot do that for a folder.
func syncFolder(fd int) error {
	if err := unix.Fsync(fd); err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.EOPNOTSUPP) {
		return fmt.Errorf("sync a folder: %w", err)
	}
	return nil
}
