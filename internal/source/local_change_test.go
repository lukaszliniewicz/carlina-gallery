//go:build linux

package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

// ContentOf gives every file and link below a folder, with what is in it.
func ContentOf(t *testing.T, root string) map[string]string {
	t.Helper()
	content := make(map[string]string)
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		name, _ := filepath.Rel(root, path)
		if entry.Type()&fs.ModeSymlink != 0 {
			content[name], err = os.Readlink(path)
			return err
		}
		document, err := os.ReadFile(path)
		content[name] = string(document)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return content
}

// IdentityOf gives the identity that a scan sees for a file.
func IdentityOf(t *testing.T, root, name string) string {
	t.Helper()
	file, err := openTestFolder(t, root, "/").look("/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return file.ExternalID
}

func wantContent(t *testing.T, root, when string, want map[string]string) {
	t.Helper()
	if got := ContentOf(t, root); !maps.Equal(got, want) {
		t.Fatalf("%s: the folder has %v, want %v", when, got, want)
	}
}

func fill(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		writeLocalFile(t, content, root, name)
	}
}

func etagOf(t *testing.T, folder *localFolder, path string) string {
	t.Helper()
	file, err := folder.look(path)
	if err != nil {
		t.Fatal(err)
	}
	return file.ETag
}

func TestAFileGoesToTheTrashAndBack(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fill(t, root, map[string]string{"chosen/2024/Italy/a.jpg": "first", "chosen/b.jpg": "b", "outside.jpg": "outside"})
	folder := openTestFolder(t, root, "/chosen")
	trash := "/chosen/" + trashFolder

	for number, name := range []string{"a.jpg", "a (2).jpg"} {
		place, err := folder.free(trash+"/2024/Italy/a.jpg", nil)
		if err != nil || place != trash+"/2024/Italy/"+name {
			t.Fatalf("a place in the trash = %s, %v", place, err)
		}
		moved, err := folder.move(t.Context(), "/chosen/2024/Italy/a.jpg", place, etagOf(t, folder, "/chosen/2024/Italy/a.jpg"))
		if err != nil || moved.Path != place {
			t.Fatalf("move = %+v, %v", moved, err)
		}
		if number == 0 {
			fill(t, root, map[string]string{"chosen/2024/Italy/a.jpg": "second"})
		}
	}
	wantContent(t, root, "after two moves", map[string]string{"chosen/.carlina-trash/2024/Italy/a.jpg": "first",
		"chosen/.carlina-trash/2024/Italy/a (2).jpg": "second", "chosen/b.jpg": "b", "outside.jpg": "outside"})
	if info, err := os.Stat(filepath.Join(root, trash)); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("others can look into the trash: %v, %v", info.Mode(), err)
	}
	if entries, err := folder.list(t.Context(), "/chosen", false); err != nil || len(entries) != 2 {
		t.Errorf("a scan sees the trash: %+v, %v", entries, err)
	}

	// Somebody has removed the folder, which was empty.
	if err := os.RemoveAll(filepath.Join(root, "chosen/2024")); err != nil {
		t.Fatal(err)
	}
	if _, err := folder.move(t.Context(), trash+"/2024/Italy/a (2).jpg", "/chosen/2024/Italy/a.jpg", etagOf(t, folder, trash+"/2024/Italy/a (2).jpg")); err != nil {
		t.Fatal(err)
	}
	folder.tidyTrash(trash + "/2024/Italy/a (2).jpg")
	wantContent(t, root, "after a restore", map[string]string{"chosen/.carlina-trash/2024/Italy/a.jpg": "first",
		"chosen/2024/Italy/a.jpg": "second", "chosen/b.jpg": "b", "outside.jpg": "outside"})

	unwanted := openInTrash(t, folder, trash+"/2024/Italy/a.jpg")
	if err := unwanted.Delete(); err != nil || unwanted.SHA256() != "a7937b64b8caa58f03721bb6bacf5c78cb235febe0e70b1b84cd99541461a08e" {
		t.Fatal(unwanted.SHA256(), err)
	}
	wantContent(t, root, "after a deletion", map[string]string{"chosen/2024/Italy/a.jpg": "second", "chosen/b.jpg": "b", "outside.jpg": "outside"})
	if _, err := os.Lstat(filepath.Join(root, trash)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the empty trash is still there: %v", err)
	}
}

func TestAMoveNeverReplacesAnything(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	files := map[string]string{"a.jpg": "a", "taken.jpg": "taken", "folder.jpg/inside.jpg": "inside"}
	fill(t, root, files)
	if err := os.Symlink("nowhere", filepath.Join(root, "link.jpg")); err != nil {
		t.Fatal(err)
	}
	files["link.jpg"] = "nowhere"
	folder := openTestFolder(t, root, "/")
	for _, to := range []string{"/taken.jpg", "/folder.jpg", "/link.jpg", "/a.jpg"} {
		if _, err := folder.move(t.Context(), "/a.jpg", to, etagOf(t, folder, "/a.jpg")); !errors.Is(err, sourcemutation.ErrTaken) {
			t.Errorf("move to %s = %v", to, err)
		}
		if place, err := folder.free(to, nil); err != nil || place != strings.TrimSuffix(to, ".jpg")+" (2).jpg" {
			t.Errorf("a free place for %s = %s, %v", to, place, err)
		}
	}
	wantContent(t, root, "after four refusals", files)
}

func TestOnlyTheKnownFileMoves(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fill(t, root, map[string]string{"a.jpg": "known", "b/c.jpg": "c"})
	folder := openTestFolder(t, root, "/")
	known := etagOf(t, folder, "/a.jpg")

	writeLocalFile(t, "edited", root, "a.jpg")
	if _, err := folder.move(t.Context(), "/a.jpg", "/moved.jpg", known); !errors.Is(err, ErrChanged) {
		t.Errorf("move another file = %v", err)
	}
	if _, err := folder.move(t.Context(), "/gone.jpg", "/new/gone.jpg", known); !errors.Is(err, ErrNotFound) {
		t.Errorf("move no file = %v", err)
	}
	if _, err := folder.move(t.Context(), "/b", "/moved", known); !errors.Is(err, ErrChanged) {
		t.Errorf("move a folder = %v", err)
	}
	wantContent(t, root, "after three refusals", map[string]string{"a.jpg": "edited", "b/c.jpg": "c"})
	if _, err := os.Lstat(filepath.Join(root, "new")); !errors.Is(err, os.ErrNotExist) {
		t.Error("a refusal made a folder")
	}
}

// Between the look and the move, somebody has put something else in the place.
func TestFoldersOnTheDisk(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	files := map[string]string{"in/a.jpg": "a", "in/deep/.hidden": "h", "taken/b.jpg": "b", "file": "f"}
	fill(t, root, files)
	outside := t.TempDir()
	fill(t, outside, map[string]string{"private.jpg": "private"})
	for name, target := range map[string]string{"in/link": outside, "way": outside} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	folder := openTestFolder(t, root, "/")
	made, err := folder.makeFolder("/new")
	if err != nil || !made.IsCollection || made.Path != "/new" {
		t.Fatalf("make a folder = %+v, %v", made, err)
	}
	for place, want := range map[string]error{"/new": sourcemutation.ErrTaken, "/file": sourcemutation.ErrTaken, "/way": sourcemutation.ErrTaken,
		"/nowhere/new": ErrNotFound, "/way/new": ErrNotFound} {
		if _, err := folder.makeFolder(place); !errors.Is(err, want) {
			t.Errorf("make %s = %v, want %v", place, err, want)
		}
	}
	for place, want := range map[string]error{"/in": ErrChanged, "/file": ErrChanged, "/way": ErrChanged, "/nowhere": ErrNotFound, "/way/x": ErrNotFound} {
		if err := folder.removeFolder(place); !errors.Is(err, want) {
			t.Errorf("remove %s = %v, want %v", place, err, want)
		}
	}

	// A folder moves with all that is in it, but only the one that was seen.
	in, err := folder.at("/in")
	if err != nil {
		t.Fatal(err)
	}
	for to, want := range map[string]error{"/taken": sourcemutation.ErrTaken, "/file": sourcemutation.ErrTaken, "/way": sourcemutation.ErrTaken, "/way/in": ErrLocalUnsafe} {
		if _, err := folder.move(t.Context(), "/in", to, in.mark()); !errors.Is(err, want) {
			t.Errorf("move to %s = %v, want %v", to, err, want)
		}
	}
	for from, mark := range map[string]string{"/in": made.mark(), "/way": in.mark(), "/file": in.mark(), "/taken": in.mark()} {
		if _, err := folder.move(t.Context(), from, "/other", mark); !errors.Is(err, ErrChanged) {
			t.Errorf("move %s for another one = %v", from, err)
		}
	}
	if err := folder.removeFolder("/new"); err != nil {
		t.Fatal(err)
	}
	if moved, err := folder.move(t.Context(), "/in", "/new", in.mark()); err != nil || moved.mark() != in.mark() {
		t.Fatalf("move a folder = %+v, %v", moved, err)
	}
	var seen []string
	if err := folder.walk(t.Context(), "/new", func(entry LocalEntry) error {
		seen = append(seen, fmt.Sprintf("%s %t", entry.Path, entry.IsCollection))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(seen)
	if want := []string{"/new/a.jpg false", "/new/deep true", "/new/deep/.hidden false", "/new/link false"}; !slices.Equal(seen, want) {
		t.Errorf("in the folder is %q, want %q", seen, want)
	}
	wantContent(t, outside, "outside", map[string]string{"private.jpg": "private"})
}

func TestWhyAFolderStays(t *testing.T) {
	t.Parallel()
	for problem, want := range map[error]string{sourcemutation.ErrTaken: FolderNameTaken, unix.EXDEV: FolderOtherDrive, errTakenOver: FolderBusy, context.DeadlineExceeded: FolderBusy} {
		var refused *FolderRefused
		if err := folderProblem(fmt.Errorf("move: %w", problem)); !errors.As(err, &refused) || refused.Reason != want {
			t.Errorf("%v is %v, want %s", problem, err, want)
		}
	}
}

func TestAFileThatIsReplacedInBetweenGoesBack(t *testing.T) {
	t.Parallel()
	for name, replace := range map[string]func(string) error{
		"another file": func(place string) error { return os.WriteFile(place, []byte("another"), 0o600) },
		"a link":       func(place string) error { return os.Symlink("elsewhere", place) },
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			fill(t, root, map[string]string{"in/a.jpg": "known", "to/other.jpg": "other"})
			folder := openTestFolder(t, root, "/")
			known := etagOf(t, folder, "/in/a.jpg")
			source, err := folder.openParent("/in/a.jpg")
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(source) //nolint:errcheck
			target, err := folder.openParent("/to/a.jpg")
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(target) //nolint:errcheck

			place := filepath.Join(root, "in/a.jpg")
			if err := errors.Join(os.Remove(place), replace(place)); err != nil {
				t.Fatal(err)
			}
			before := ContentOf(t, root)
			if _, err := folder.moveBetween(t.Context(), source, target, "/in/a.jpg", "/to/a.jpg", known); !errors.Is(err, ErrChanged) {
				t.Errorf("move = %v", err)
			}
			wantContent(t, root, "afterwards", before)
		})
	}
}

// A link must not lead the gallery to somewhere else, whatever step it is at.
func TestAChangeStaysInTheFolder(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	files := map[string]string{"chosen/a.jpg": "a", "chosen/in/b.jpg": "b", "outside/b.jpg": "outside"}
	fill(t, root, files)
	folder := openTestFolder(t, root, "/chosen")
	etag := etagOf(t, folder, "/chosen/a.jpg")
	for _, link := range []string{"link", trashFolder} {
		if err := os.Symlink("../outside", filepath.Join(root, "chosen", link)); err != nil {
			t.Fatal(err)
		}
		files["chosen/"+link] = "../outside"
	}
	outside := openTestFolder(t, root, "/")
	outsideTag := etagOf(t, outside, "/outside/b.jpg")

	refused := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, ErrLocalUnsafe) && !errors.Is(err, ErrLocalPath) && !errors.Is(err, ErrNotFound) {
			t.Errorf("%s = %v", what, err)
		}
	}
	for _, to := range []string{"/chosen/link/a.jpg", "/chosen/" + trashFolder + "/a.jpg", "/outside/a.jpg", "/chosenelse/a.jpg"} {
		_, err := folder.move(t.Context(), "/chosen/a.jpg", to, etag)
		refused("move to "+to, err)
	}
	for _, from := range []string{"/chosen/link/b.jpg", "/outside/b.jpg"} {
		_, err := folder.move(t.Context(), from, "/chosen/moved.jpg", outsideTag)
		refused("move from "+from, err)
	}
	for _, path := range []string{"/chosen/" + trashFolder + "/b.jpg", "/chosen/in/b.jpg", "/outside/b.jpg"} {
		_, err := folder.openInTrash(t.Context(), path)
		refused("open "+path+" to delete it", err)
	}
	refused("write through a link", folder.add("/chosen/link/new.jpg", "new.part", strings.NewReader("new"), agree))
	refused("try changes through a link", folder.tryChanges(t.Context()))
	wantContent(t, root, "after all refusals", files)
}

func openInTrash(t *testing.T, folder *localFolder, path string) *fileInTrash {
	t.Helper()
	file, err := folder.openInTrash(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(file.Close)
	return file
}

// Only what was read is deleted, whatever happens between the two.
func TestOnlyTheFileThatWasReadIsDeleted(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(place string) error{
		"another file": func(place string) error {
			return errors.Join(os.Rename(place, place+"-taken"), os.WriteFile(place, []byte("b"), 0o600))
		},
		"the same content again": func(place string) error {
			info, err := os.Stat(place)
			return errors.Join(err, os.Rename(place, place+"-taken"), os.WriteFile(place, []byte("a"), 0o600), os.Chtimes(place, time.Time{}, info.ModTime()))
		},
		"a new version": func(place string) error { return os.WriteFile(place, []byte("b"), 0o600) },
		"a link":        func(place string) error { return errors.Join(os.Remove(place), os.Symlink("a.jpg-taken", place)) },
		"a folder":      func(place string) error { return errors.Join(os.Remove(place), os.Mkdir(place, 0o700)) },
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			fill(t, root, map[string]string{trashFolder + "/a.jpg": "a"})
			file := openInTrash(t, openTestFolder(t, root, "/"), "/"+trashFolder+"/a.jpg")
			time.Sleep(20 * time.Millisecond) // the clock of a disk has no finer steps
			if err := change(filepath.Join(root, trashFolder, "a.jpg")); err != nil {
				t.Fatal(err)
			}
			before := ContentOf(t, root)
			for range 2 { // The database can ask for a second try.
				if err := file.Delete(); !errors.Is(err, ErrChanged) {
					t.Errorf("delete = %v", err)
				}
			}
			wantContent(t, root, "afterwards", before)
		})
	}
}

// A file that is gone is gone, also if the disk does not confirm it.
func TestADiskThatDoesNotConfirmADeletion(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fill(t, root, map[string]string{trashFolder + "/a.jpg": "a"})
	file := openInTrash(t, openTestFolder(t, root, "/"), "/"+trashFolder+"/a.jpg")
	// A folder that is open like this can lose files, but not be synced.
	parent, err := unix.Open(filepath.Join(root, trashFolder), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = unix.Close(file.parent)
	file.parent = parent
	if err := syncFolder(parent); err == nil {
		t.Fatal("the disk confirms everything")
	}
	if err := file.Delete(); err != nil {
		t.Errorf("delete = %v", err)
	}
	wantContent(t, root, "afterwards", map[string]string{})
}

func TestAFileThatIsNotInTheTrash(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fill(t, root, map[string]string{"a.jpg": "a", trashFolder + "/b.jpg": "b", trashFolder + "/folder.jpg/c.jpg": "c"})
	folder := openTestFolder(t, root, "/")
	if err := os.Symlink("../a.jpg", filepath.Join(root, trashFolder, "link.jpg")); err != nil {
		t.Fatal(err)
	}
	files := ContentOf(t, root)
	for _, name := range []string{"link.jpg", "folder.jpg"} {
		file := openInTrash(t, folder, "/"+trashFolder+"/"+name)
		if err := file.Delete(); !errors.Is(err, ErrChanged) || file.SHA256() != "" {
			t.Errorf("delete %s = %v", name, err)
		}
	}
	wantContent(t, root, "after two refusals", files)

	// Somebody empties the trash by hand, before and after the gallery has looked.
	file := openInTrash(t, folder, "/"+trashFolder+"/b.jpg")
	if err := os.RemoveAll(filepath.Join(root, trashFolder)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := file.Delete(); err != nil {
			t.Errorf("delete a file that is gone = %v", err)
		}
	}
	if _, err := folder.openInTrash(t.Context(), "/"+trashFolder+"/b.jpg"); !errors.Is(err, ErrNotFound) {
		t.Errorf("open a file that is gone = %v", err)
	}
	wantContent(t, root, "after the trash was emptied by hand", map[string]string{"a.jpg": "a"})
}

// Only a file with this ending is one that is still being written.
func TestAFolderMayBeCalledPart(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fill(t, root, map[string]string{"first.part/a.jpg": "a", "b.jpg.part": "b"})
	folder := openTestFolder(t, root, "/")
	if entries, err := folder.list(t.Context(), "/", false); err != nil || len(entries) != 1 || entries[0].Path != "/first.part" || entries[0].Skipped != "" {
		t.Errorf("the folder has %+v, %v", entries, err)
	}
}

func TestTryingAFolderLeavesNothingBehind(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fill(t, root, map[string]string{"a.jpg": "a", trashFolder + "/b.jpg": "b"})
	folder := openTestFolder(t, root, "/")
	if err := folder.tryChanges(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantContent(t, root, "after the attempt", map[string]string{"a.jpg": "a", trashFolder + "/b.jpg": "b"})

	if os.Geteuid() == 0 {
		t.Skip("root may write anywhere")
	}
	if err := os.Chmod(root, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(root, 0o700) //nolint:errcheck
	var problem *CannotChange
	if err := cannotChange(folder.tryChanges(t.Context())); !errors.As(err, &problem) || problem.Reason != sourcemutation.FolderNotPermitted {
		t.Errorf("a folder of somebody else = %v", err)
	}
}

func agree(LocalEntry, string) error { return nil }

func TestANewFileIsThereAsAWholeOrNotAtAll(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fill(t, root, map[string]string{"in/taken.jpg": "taken"})
	folder := openTestFolder(t, root, "/")
	var written LocalEntry
	if err := folder.add("/in/new.jpg", "new.part", strings.NewReader("content"), func(file LocalEntry, digest string) error {
		written = file
		if digest != "ed7002b439e9ac845f22357d822bac1444730fbdb6016d3ec9432297b9ec9f73" || file.Size != 7 {
			t.Errorf("it is written as %+v with the digest %s", file, digest)
		}
		if entries, err := folder.list(t.Context(), "/in", false); err != nil || len(entries) != 1 {
			t.Errorf("a scan sees a file that is still being written: %+v, %v", entries, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if finished, err := folder.look("/in/new.jpg"); err != nil || finished != written {
		t.Errorf("it was announced as %+v, and is %+v, %v", written, finished, err)
	}
	want := map[string]string{"in/taken.jpg": "taken", "in/new.jpg": "content"}

	stopped := errors.New("somebody stopped")
	for what, test := range map[string]struct {
		name    string
		content io.Reader
		ready   func(LocalEntry, string) error
		want    error
	}{
		"a browser that stops":  {"half.jpg", &brokenReader{err: stopped}, agree, stopped},
		"nobody wants the file": {"unwanted.jpg", strings.NewReader("x"), func(LocalEntry, string) error { return stopped }, stopped},
		"a name that is taken":  {"taken.jpg", strings.NewReader("x"), agree, sourcemutation.ErrTaken},
		"a name that somebody takes": {"late.jpg", strings.NewReader("x"), func(LocalEntry, string) error {
			fill(t, root, map[string]string{"in/late.jpg": "late"})
			want["in/late.jpg"] = "late"
			return nil
		}, sourcemutation.ErrTaken},
	} {
		if err := folder.add("/in/"+test.name, "other.part", test.content, test.ready); !errors.Is(err, test.want) {
			t.Errorf("%s = %v", what, err)
		}
		wantContent(t, root, what, want)
	}

	if err := folder.add("/in/moved.jpg", "moved.part", strings.NewReader("moved"), func(LocalEntry, string) error {
		return os.Rename(filepath.Join(root, "in"), filepath.Join(root, "elsewhere"))
	}); err != nil {
		t.Errorf("somebody moves the folder meanwhile = %v", err)
	}
	wantContent(t, root, "after somebody moved the folder", map[string]string{"elsewhere/taken.jpg": "taken", "elsewhere/new.jpg": "content",
		"elsewhere/late.jpg": "late", "elsewhere/moved.jpg": "moved"})
	if err := folder.removePart("/elsewhere/new.jpg"); !errors.Is(err, ErrLocalPath) {
		t.Errorf("remove a photo as if it were unfinished = %v", err)
	}
}

type brokenReader struct{ err error }

func (reader *brokenReader) Read(buffer []byte) (int, error) { return copy(buffer, "half"), reader.err }

// drive is a drive for a test that needs one of its own. Docker can provide them all
// to a container that has nothing else:
//
//	go test -c -o source.test ./internal/source
//	docker run --rm --network none --env CARLINA_TEST_DRIVES=/drives \
//	  --tmpfs /drives/small:size=64k --tmpfs /drives/readonly:ro --tmpfs /drives/folder/other:size=64k \
//	  --volume "$PWD/source.test:/source.test:ro" debian:stable-slim /source.test -test.v -test.run Drive
func drive(t *testing.T, name string) string {
	t.Helper()
	drives := os.Getenv("CARLINA_TEST_DRIVES")
	if drives == "" {
		t.Skip("there are no drives to test with")
	}
	return filepath.Join(drives, name)
}

func TestADriveThatIsFull(t *testing.T) {
	root := drive(t, "small")
	fill(t, root, map[string]string{"a.jpg": "a"})
	folder := openTestFolder(t, root, "/")
	reasonOf := func(err error) string {
		var problem *CannotChange
		if errors.As(cannotChange(err), &problem) {
			return problem.Reason
		}
		return ""
	}
	err := folder.add("/big.jpg", "big.part", strings.NewReader(strings.Repeat("big", 100_000)), agree)
	if reasonOf(err) != sourcemutation.DiskFull {
		t.Errorf("write to a full disk = %v", err)
	}
	wantContent(t, root, "after a file that was too big", map[string]string{"a.jpg": "a"})

	filling, err := os.Create(filepath.Join(root, "filling"))
	if err != nil {
		t.Fatal(err)
	}
	for err == nil {
		_, err = filling.Write(make([]byte, 4096))
	}
	_ = filling.Close()
	if err := folder.tryChanges(t.Context()); reasonOf(err) != sourcemutation.DiskFull {
		t.Errorf("try changes on a full disk = %v", err)
	}
	// The photo is where it was, or in the trash if there was room for its folder.
	_, err = folder.move(t.Context(), "/a.jpg", "/"+trashFolder+"/a.jpg", etagOf(t, folder, "/a.jpg"))
	after := ContentOf(t, root)
	if err == nil && after[trashFolder+"/a.jpg"] != "a" || err != nil && (reasonOf(err) != sourcemutation.DiskFull || after["a.jpg"] != "a") {
		t.Errorf("move on a full disk = %v, %v", err, slices.Sorted(maps.Keys(after)))
	}
}

func TestADriveInsideTheFolder(t *testing.T) {
	root := drive(t, "folder")
	fill(t, root, map[string]string{"a.jpg": "a", "other/b.jpg": "b"})
	folder := openTestFolder(t, root, "/")
	if _, err := folder.move(t.Context(), "/a.jpg", "/other/a.jpg", etagOf(t, folder, "/a.jpg")); !errors.Is(err, ErrLocalUnsafe) {
		t.Errorf("move to another drive = %v", err)
	}
	if _, err := folder.move(t.Context(), "/other/b.jpg", "/b.jpg", "any"); !errors.Is(err, ErrNotFound) {
		t.Errorf("move from another drive = %v", err)
	}
	wantContent(t, root, "after two refusals", map[string]string{"a.jpg": "a", "other/b.jpg": "b"})
}

func TestADriveThatCanOnlyBeRead(t *testing.T) {
	var problem *CannotChange
	if err := cannotChange(openTestFolder(t, drive(t, "readonly"), "/").tryChanges(t.Context())); !errors.As(err, &problem) || problem.Reason != sourcemutation.FolderReadOnly {
		t.Errorf("a folder that can only be read = %v", err)
	}
}

func TestNumbered(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{"a.jpg": "a (2).jpg", "a.b.jpg": "a.b (2).jpg", ".jpg": ".jpg (2)", "a": "a (2)",
		strings.Repeat("ł", 125) + ".jpg": strings.Repeat("ł", 123) + " (2).jpg"} {
		if got := numbered(name, 2); got != want || len(got) > maximumLocalNameBytes {
			t.Errorf("numbered(%s) = %s", name, got)
		}
		if got := numbered(name, 1); got != name {
			t.Errorf("the first number of %s = %s", name, got)
		}
	}
}
