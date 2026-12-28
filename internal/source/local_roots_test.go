//go:build linux

package source

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func writeLocalFile(t *testing.T, content string, path ...string) string {
	t.Helper()
	name := filepath.Join(path...)
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}

func openTestFolder(t *testing.T, root, chosen string) *localFolder {
	t.Helper()
	folder, err := openLocalFolder(root, chosen)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(folder.Close)
	return folder
}

func listTestFolder(t *testing.T, root, directory string) (map[string]LocalEntry, int) {
	t.Helper()
	entries, skipped, err := openTestFolder(t, root, "/").list(directory, false)
	if err != nil {
		t.Fatal(err)
	}
	byName := make(map[string]LocalEntry, len(entries))
	for _, entry := range entries {
		byName[entry.Name] = entry
	}
	return byName, skipped
}

// Nothing in a folder keeps the rest of it from being scanned.
func TestLocalFolderListsWhatCanBeAPhoto(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	names := []string{"photo.jpg", " spaces .jpg ", "tab\there.jpg", `back\slash.jpg`, "Cafe\u0301.jpg", "new\nline.jpg"}
	for _, name := range names {
		writeLocalFile(t, "image", root, name)
	}
	if err := os.Mkdir(filepath.Join(root, "folder"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeLocalFile(t, "image", root, "not valid text \xff.jpg")
	for link, target := range map[string]string{"link.jpg": "photo.jpg", "outside.jpg": "/etc/passwd", "loop": ".", "dangling": "missing"} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Mkfifo(filepath.Join(root, "pipe.jpg"), 0o600); err != nil {
		t.Fatal(err)
	}
	skippedWant := 6
	if os.Geteuid() != 0 { // root may read everything
		if err := os.Chmod(writeLocalFile(t, "image", root, "secret.jpg"), 0); err != nil {
			t.Fatal(err)
		}
		skippedWant++
	}
	entries, skipped := listTestFolder(t, root, "/")
	if skipped != skippedWant || len(entries) != len(names)+1 || !entries["folder"].IsCollection {
		t.Fatalf("skipped %d, want %d; entries = %+v", skipped, skippedWant, entries)
	}
	for _, name := range names {
		if entry := entries[name]; entry.Path != "/"+name || entry.Size != 5 || entry.ExternalID == "" || entry.ETag == "" {
			t.Errorf("%q = %+v", name, entry)
		}
	}
}

func TestLocalFolderHasNoLimits(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const files = 10500
	for index := range files {
		writeLocalFile(t, "", root, fmt.Sprintf("%05d.jpg", index))
	}
	for index := range 3 {
		if err := os.Truncate(filepath.Join(root, fmt.Sprintf("%05d.jpg", index)), 1<<30); err != nil {
			t.Fatal(err)
		}
	}
	if entries, skipped := listTestFolder(t, root, "/"); len(entries) != files || skipped != 0 {
		t.Fatalf("listed %d and skipped %d, want %d", len(entries), skipped, files)
	}
}

func TestLocalFolderKeepsToItself(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	root := filepath.Join(parent, "photos")
	if err := os.MkdirAll(filepath.Join(root, "chosen", "inside"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeLocalFile(t, "private", parent, "private.jpg")
	writeLocalFile(t, "neighbour", root, "neighbour.jpg")
	for link, target := range map[string]string{"up": "..", "file.jpg": "../neighbour.jpg", "far": parent} {
		if err := os.Symlink(target, filepath.Join(root, "chosen", link)); err != nil {
			t.Fatal(err)
		}
	}
	roots := localRootsForTest(t, root)
	for _, path := range []string{"/neighbour.jpg", "/chosen/../neighbour.jpg", "/chosen/file.jpg", "/chosen/up/neighbour.jpg",
		"/chosen/far/private.jpg", "/chosen/inside", "/chosen", "/chosen/missing.jpg"} {
		if file, err := roots.openFile("photos", "/chosen", path, localPin{}); err == nil {
			_ = file.Close()
			t.Errorf("opened %q", path)
		}
	}
	for _, chosen := range []string{"", "chosen", "/..", "/chosen/up", "/chosen/far", "/neighbour.jpg", "/missing"} {
		if folder, err := roots.openFolder("photos", chosen); err == nil {
			folder.Close()
			t.Errorf("opened the folder %q", chosen)
		}
	}
	if _, err := roots.openFolder("other", "/chosen"); !errors.Is(err, ErrNotFound) {
		t.Errorf("open a folder that nobody offers = %v", err)
	}
	directories, err := roots.ListDirectories("photos", "/chosen")
	if err != nil || !slices.Equal(directories, []LocalDirectory{{Name: "inside", Path: "/chosen/inside"}}) {
		t.Errorf("folders to choose from = %+v, %v", directories, err)
	}
}

func TestLocalFolderDoesNotEnterAnotherDrive(t *testing.T) {
	t.Parallel()
	// /proc and /dev are other drives than what they are in.
	folder := openTestFolder(t, "/", "/")
	entries, skipped, err := folder.list("/", false)
	if err != nil || skipped == 0 || slices.ContainsFunc(entries, func(entry LocalEntry) bool { return entry.Name == "proc" }) {
		t.Fatalf("skipped %d of %+v, %v", skipped, entries, err)
	}
	if _, _, err := folder.list("/proc", false); !errors.Is(err, ErrLocalUnsafe) {
		t.Fatalf("list another drive = %v", err)
	}
	// Somebody can choose one nevertheless.
	entries, _, err = folder.list("/", true)
	if err != nil || !slices.ContainsFunc(entries, func(entry LocalEntry) bool { return entry.Name == "proc" }) {
		t.Fatalf("folders to choose from = %+v, %v", entries, err)
	}
	openTestFolder(t, "/", "/proc")
}

func TestLocalFilesAreRecognised(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := writeLocalFile(t, "image", root, "photo.jpg")
	before, _ := listTestFolder(t, root, "/")
	photo := before["photo.jpg"]
	if openTestFolder(t, root, "/").identity == "" {
		t.Skip("this disk does not number its files for good")
	}

	if err := os.Rename(path, filepath.Join(root, "renamed.jpg")); err != nil {
		t.Fatal(err)
	}
	after, _ := listTestFolder(t, root, "/")
	if renamed := after["renamed.jpg"]; renamed.ExternalID != photo.ExternalID || renamed.ETag != photo.ETag {
		t.Errorf("a new name made another file of it: %+v, was %+v", renamed, photo)
	}

	writeLocalFile(t, "edited", root, "renamed.jpg")
	after, _ = listTestFolder(t, root, "/")
	edited := after["renamed.jpg"]
	if edited.ExternalID != photo.ExternalID || edited.ETag == photo.ETag {
		t.Errorf("the edited file = %+v, was %+v", edited, photo)
	}

	// A backup with hard links gives every file a second name.
	if err := os.Link(filepath.Join(root, "renamed.jpg"), filepath.Join(root, "backup.jpg")); err != nil {
		t.Fatal(err)
	}
	after, _ = listTestFolder(t, root, "/")
	if first, second := after["renamed.jpg"], after["backup.jpg"]; first.ExternalID == second.ExternalID ||
		first.ETag != edited.ETag || second.ETag != edited.ETag {
		t.Errorf("a file with two names = %+v and %+v", first, second)
	}

	// Some programs write a new file and set the old time.
	replacement := writeLocalFile(t, "EDITED", root, "replacement")
	if err := os.Chtimes(replacement, edited.ModifiedAt, edited.ModifiedAt); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, filepath.Join(root, "renamed.jpg")); err != nil {
		t.Fatal(err)
	}
	after, _ = listTestFolder(t, root, "/")
	if replaced := after["renamed.jpg"]; replaced.ETag == edited.ETag {
		t.Errorf("the replaced file looks unchanged: %+v", replaced)
	}
}

func TestLocalFilePin(t *testing.T) {
	t.Parallel()
	modified := time.Date(2024, time.May, 6, 7, 8, 9, 0, time.UTC)
	later := modified.Add(time.Second)
	entry := LocalEntry{ETag: `"local-v2-1"`, Size: 5, ModifiedAt: modified}
	for name, test := range map[string]struct {
		pin  localPin
		want bool
	}{
		"same":                     {localPin{ETag: `"local-v2-1"`}, true},
		"other content":            {localPin{ETag: `"local-v2-2"`, Size: 5, ModifiedAt: &modified}, false},
		"scanned before an update": {localPin{ETag: oldLocalETag + `x"`, Size: 5, ModifiedAt: &modified}, true},
		"edited since":             {localPin{ETag: oldLocalETag + `x"`, Size: 5, ModifiedAt: &later}, false},
		"other size since":         {localPin{ETag: oldLocalETag + `x"`, Size: 6, ModifiedAt: &modified}, false},
	} {
		if got := test.pin.matches(entry); got != test.want {
			t.Errorf("%s: matches = %t", name, got)
		}
	}
}

// A download that has begun cannot be taken back. It must not end as if it were
// complete, though.
func TestLocalFileEndsEarlyIfItChanges(t *testing.T) {
	t.Parallel()
	const content = "0123456789"
	for name, change := range map[string]func(path string, entry LocalEntry) error{
		"nothing": func(string, LocalEntry) error { return nil },
		"longer":  func(path string, _ LocalEntry) error { return os.WriteFile(path, []byte(content+"more"), 0o600) },
		"shorter": func(path string, _ LocalEntry) error { return os.Truncate(path, 7) },
		"other content with the old time": func(path string, entry LocalEntry) error {
			if err := os.WriteFile(path, []byte("abcdefghij"), 0o600); err != nil {
				return err
			}
			return os.Chtimes(path, entry.ModifiedAt, entry.ModifiedAt)
		},
	} {
		for _, part := range [][2]int64{{0, 10}, {2, 7}} {
			root := t.TempDir()
			path := writeLocalFile(t, content, root, "photo.jpg")
			file, err := openTestFolder(t, root, "/").open("/photo.jpg")
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close() //nolint:errcheck
			if err := file.section(part[0], part[1]); err != nil {
				t.Fatal(err)
			}
			first := make([]byte, 3)
			if _, err := io.ReadFull(file, first); err != nil {
				t.Fatal(err)
			}
			time.Sleep(10 * time.Millisecond) // file times are not finer than a tick of the kernel
			if err := change(path, file.entry); err != nil {
				t.Fatal(err)
			}
			rest, err := io.ReadAll(file)
			if name == "nothing" {
				if want := content[part[0] : part[0]+part[1]]; err != nil || string(first)+string(rest) != want {
					t.Errorf("read %q, %v, want %q", string(first)+string(rest), err, want)
				}
				continue
			}
			if !errors.Is(err, ErrChanged) || int64(len(first)+len(rest)) >= part[1] {
				t.Errorf("%s, bytes %v: read %d bytes and %v, want an early end", name, part, len(first)+len(rest), err)
			}
		}
	}
}

func TestReadLocalFolder(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	root := filepath.Join(parent, "photos")
	if err := os.MkdirAll(filepath.Join(root, "2024"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeLocalFile(t, "image", root, "2024", "photo.jpg")
	roots := localRootsForTest(t, root)
	first := localScanStep{RootID: "photos", LocalRootPath: "/", Directory: "/"}
	listing, fault := readLocalFolder(roots, first, 1<<20)
	if fault != "" || len(listing.objects) != 1 || listing.folder == "" {
		t.Fatalf("the chosen folder = %+v, %q", listing, fault)
	}
	first.FolderIdentity = listing.folder
	inside := first
	inside.Directory = "/2024"
	if listing, fault = readLocalFolder(roots, inside, 1<<20); fault != "" || len(listing.objects) != 1 || listing.unread {
		t.Fatalf("a folder in it = %+v, %q", listing, fault)
	}
	if listing, _ = readLocalFolder(roots, inside, 4); !listing.objects[0].TooLarge {
		t.Fatalf("a file over the limit = %+v", listing)
	}

	// A folder that cannot be read says nothing about its photos, unlike one that
	// is gone.
	if err := os.Rename(filepath.Join(root, "2024"), filepath.Join(parent, "2024")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../2024", filepath.Join(root, "2024")); err != nil {
		t.Fatal(err)
	}
	if listing, fault = readLocalFolder(roots, inside, 1<<20); fault != "" || !listing.unread {
		t.Fatalf("an unreadable folder = %+v, %q", listing, fault)
	}
	if err := os.Remove(filepath.Join(root, "2024")); err != nil {
		t.Fatal(err)
	}
	if listing, fault = readLocalFolder(roots, inside, 1<<20); fault != "" || listing.unread || len(listing.objects) != 0 {
		t.Fatalf("a deleted folder = %+v, %q", listing, fault)
	}
	// Somebody emptied the chosen folder itself.
	if listing, fault = readLocalFolder(roots, first, 1<<20); fault != "" || len(listing.objects) != 0 {
		t.Fatalf("an emptied folder = %+v, %q", listing, fault)
	}

	// The drive is away. Its place is an empty folder, or not there at all.
	if err := os.Rename(root, filepath.Join(parent, "drive")); err != nil {
		t.Fatal(err)
	}
	if _, fault = readLocalFolder(roots, first, 1<<20); fault != "local_folder_unavailable" {
		t.Fatalf("no folder: %q", fault)
	}
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, fault = readLocalFolder(roots, first, 1<<20); fault != "local_folder_empty" {
		t.Fatalf("the place of the drive: %q", fault)
	}
	if _, fault = readLocalFolder(roots, inside, 1<<20); fault != "local_folder_changed" {
		t.Fatalf("the drive went away during a scan: %q", fault)
	}
	// Another folder with photos is believed.
	writeLocalFile(t, "image", root, "other.jpg")
	if listing, fault = readLocalFolder(roots, first, 1<<20); fault != "" || listing.folder == first.FolderIdentity {
		t.Fatalf("another folder = %+v, %q", listing, fault)
	}
}

func TestNormalizeLocalSourcePath(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"/", "/2026/Trips", "/ Cafe\u0301\t\\ "} {
		if got, err := NormalizeLocalSourcePath(value); err != nil || got != value {
			t.Errorf("NormalizeLocalSourcePath(%q) = %q, %v", value, got, err)
		}
	}
	for _, value := range []string{"", "relative", "/../private", "/a//b", "/a/", "/a\x00b", "/\xff", "/" + strings.Repeat("a", 2048)} {
		if _, err := NormalizeLocalSourcePath(value); !errors.Is(err, ErrLocalPath) {
			t.Errorf("NormalizeLocalSourcePath(%q) error=%v, want ErrLocalPath", value, err)
		}
	}
}

func TestLocalRootManifestRejectsNonRegularFile(t *testing.T) {
	t.Parallel()
	manifest := filepath.Join(t.TempDir(), "roots.json")
	if err := unix.Mkfifo(manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadLocalRoots(manifest); err == nil {
		t.Fatal("LoadLocalRoots(FIFO manifest) error = nil")
	}
}

func TestLoadLocalRootsRejectsWhatItMustNotOffer(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	root, managed := filepath.Join(parent, "root"), filepath.Join(parent, "managed")
	for _, path := range []string{filepath.Join(root, "inside"), managed} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link, aliasParent, pipe := filepath.Join(parent, "link"), filepath.Join(t.TempDir(), "alias"), filepath.Join(parent, "pipe")
	if err := errors.Join(os.Symlink(root, link), os.Symlink(parent, aliasParent), unix.Mkfifo(pipe, 0o600)); err != nil {
		t.Fatal(err)
	}
	offer := func(paths ...string) (entries []LocalRootManifestEntry) {
		for index, path := range paths {
			entries = append(entries, LocalRootManifestEntry{ID: fmt.Sprintf("folder-%d", index), Label: "Folder", HostPath: path})
		}
		return entries
	}
	if _, err := localRootsWithManifest(t, offer(root), managed); err != nil {
		t.Fatalf("a folder next to a managed one = %v", err)
	}
	for name, test := range map[string]struct {
		entries []LocalRootManifestEntry
		managed string
	}{
		"a symbolic link":                {entries: offer(link)},
		"a path through a symbolic link": {entries: offer(filepath.Join(aliasParent, "root"))},
		"a pipe":                         {entries: offer(pipe)},
		"a managed folder":               {entries: offer(root), managed: root},
		"a folder with a managed one":    {entries: offer(root), managed: filepath.Join(root, "inside")},
		"a folder in a managed one":      {entries: offer(filepath.Join(root, "inside")), managed: root},
		"two folders, one in the other":  {entries: offer(root, filepath.Join(root, "inside"))},
	} {
		if _, err := localRootsWithManifest(t, test.entries, test.managed); !errors.Is(err, ErrLocalUnsafe) {
			t.Errorf("%s = %v, want ErrLocalUnsafe", name, err)
		}
	}
}

func localRootsForTest(t *testing.T, root string) *LocalRoots {
	t.Helper()
	roots, err := localRootsWithManifest(t, []LocalRootManifestEntry{{ID: "photos", Label: "Photos", HostPath: root}})
	if err != nil {
		t.Fatalf("LoadLocalRoots() error = %v", err)
	}
	return roots
}

func localRootsWithManifest(t *testing.T, entries []LocalRootManifestEntry, managed ...string) (*LocalRoots, error) {
	t.Helper()
	document, err := json.Marshal(LocalRootManifest{Roots: entries})
	if err != nil {
		t.Fatal(err)
	}
	return LoadLocalRoots(writeLocalFile(t, string(document), t.TempDir(), "roots.json"), managed...)
}
