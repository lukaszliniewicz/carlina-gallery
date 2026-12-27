//go:build linux

package source

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPhotoDirectoryOffersEachFolderInIt(t *testing.T) {
	t.Parallel()
	photos := filepath.Join(t.TempDir(), "photos")
	for _, name := range []string{"family", "Père et Mère", "Pere et Mere", ".trash", "2019"} {
		if err := os.MkdirAll(filepath.Join(photos, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(photos, "note.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	roots, err := LoadPhotoDirectory(photos, LocalRootOptions{}, filepath.Join(filepath.Dir(photos), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer roots.Close() //nolint:errcheck
	labels := map[string]string{}
	for _, root := range roots.ConfiguredRoots() {
		labels[root.Label] = root.ID
	}
	if len(labels) != 4 || labels["family"] != "family" || labels["Père et Mère"] == labels["Pere et Mere"] || labels["2019"] == "" {
		t.Fatalf("folders: %v", labels)
	}

	missing, err := LoadPhotoDirectory(filepath.Join(photos, "missing"), LocalRootOptions{})
	if err != nil || len(missing.ConfiguredRoots()) != 0 {
		t.Fatalf("a missing directory: %v", err)
	}
	// Previews inside a photo folder would become photos themselves.
	if _, err := LoadPhotoDirectory(photos, LocalRootOptions{}, filepath.Join(photos, "family", "previews")); err == nil {
		t.Fatal("accepted a data folder inside a photo folder")
	}
	// A place where a disk is mounted is one folder, whatever it contains.
	entries, err := photoDirectoryEntries("/proc")
	if err != nil || len(entries) != 1 || entries[0].Label != "Photos" {
		t.Fatalf("a mounted directory: %v, %v", entries, err)
	}
}

func TestPhotoDirectoryTakesFoldersWithOddNames(t *testing.T) {
	photos := filepath.Join(t.TempDir(), "photos")
	long, broken := strings.Repeat("ż", 120), "two\nlines"
	for _, name := range []string{"family ", long, broken, "\xff"} {
		if err := os.MkdirAll(filepath.Join(photos, name), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	roots, err := LoadPhotoDirectory(photos, LocalRootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer roots.Close() //nolint:errcheck
	var labels []string
	for _, root := range roots.ConfiguredRoots() {
		labels = append(labels, root.Label)
	}
	slices.Sort(labels)
	if want := []string{"family", "two lines", strings.Repeat("ż", 100), "\uFFFD"}; !slices.Equal(labels, want) {
		t.Fatalf("folders: %q, want %q", labels, want)
	}
}
