//go:build linux

package source

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
)

type listedFolder struct {
	davClient
	entries []nextcloud.DAVEntry
}

func (folder listedFolder) ListDAVDirectory(context.Context, string, string, []byte, string) ([]nextcloud.DAVEntry, error) {
	return folder.entries, nil
}

// The format of a photo does not depend on where it is.
func TestBothKindsOfSourcesFindTheSameFormats(t *testing.T) {
	t.Parallel()
	want := map[string]string{"Camera.NEF": "image/x-carlina-nef", "Scan.TIFF": "image/tiff"}
	check := func(where string, tree tree, path string, wantSkipped map[string]int) {
		t.Helper()
		listing, err := tree.List(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		formats, skipped := make(map[string]string), make(map[string]int)
		for _, file := range listing.files {
			formats[file.Name] = file.MediaType
		}
		for _, entry := range listing.skipped {
			skipped[entry.Reason] = entry.Count
		}
		if !maps.Equal(formats, want) || !maps.Equal(skipped, wantSkipped) || len(listing.folders) != 1 || listing.folders[0].Name != "Album" {
			t.Errorf("%s: %v, folders %v, left out %v", where, formats, listing.folders, skipped)
		}
	}

	length, nothing := int64(5), int64(0)
	check("Nextcloud", &nextcloudTree{client: listedFolder{entries: []nextcloud.DAVEntry{
		{Path: "/", FileID: "9", IsCollection: true},
		{Path: "/Album", Name: "Album", FileID: "1", IsCollection: true},
		{Path: "/Camera.NEF", Name: "Camera.NEF", FileID: "2", ETag: `"2"`, ContentLength: &length, MediaType: "image/x-dcraw"},
		{Path: "/Scan.TIFF", Name: "Scan.TIFF", FileID: "3", ETag: `"3"`, ContentLength: &length, MediaType: "application/tiff"},
		{Path: "/installer.dmg", Name: "installer.dmg", FileID: "4", ETag: `"4"`, ContentLength: &length, MediaType: "application/octet-stream"},
		{Path: "/photo.jpg", Name: "photo.jpg", FileID: "5", ETag: `"5"`, ContentLength: &length, MediaType: "image/x-nikon-nef"},
		{Path: "/copying.jpg", Name: "copying.jpg", FileID: "6", ETag: `"6"`, ContentLength: &nothing, MediaType: "image/jpeg"},
		{Path: "/broken.jpg", Name: "broken.jpg", Unreadable: true},
	}}}, "/", map[string]int{"unsupported": 2, "empty": 1, "unreadable": 1})

	root := t.TempDir()
	for name, content := range map[string]string{"Camera.NEF": "image", "Scan.TIFF": "image", "installer.dmg": "tool", "copying.jpg": ""} {
		writeLocalFile(t, content, root, name)
	}
	if err := os.Mkdir(filepath.Join(root, "Album"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("Camera.NEF", filepath.Join(root, "link.jpg")); err != nil {
		t.Fatal(err)
	}
	check("server", &localTree{folder: openTestFolder(t, root, "/")}, "/", map[string]int{"unsupported": 1, "empty": 1, "link": 1})
}
