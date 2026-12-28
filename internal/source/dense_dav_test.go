package source

import (
	"fmt"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
)

func TestConvertDenseDAVDirectoryListing(t *testing.T) {
	const (
		jpegCount        = 26681
		collectionCount  = 2
		unsupportedCount = 926
	)
	entries := make([]nextcloud.DAVEntry, 0, 1+jpegCount+collectionCount+unsupportedCount)
	entries = append(entries, nextcloud.DAVEntry{
		Path: "/Dense", Name: "Dense", FileID: "dense-root", ETag: "root-v1", IsCollection: true,
	})
	for index := 0; index < jpegCount; index++ {
		name := fmt.Sprintf("capture-%05d.jpg", index)
		entries = append(entries, nextcloud.DAVEntry{
			Path: "/Dense/" + name, Name: name, FileID: fmt.Sprintf("dense-file-%05d", index),
			ETag: fmt.Sprintf("etag-%05d", index), MediaType: "image/jpeg",
		})
	}
	for index, name := range []string{"EmptyA", "EmptyB"} {
		entries = append(entries, nextcloud.DAVEntry{
			Path: "/Dense/" + name, Name: name, FileID: fmt.Sprintf("dense-directory-%d", index),
			ETag: fmt.Sprintf("directory-%d", index), IsCollection: true,
		})
	}
	for index := 0; index < unsupportedCount; index++ {
		name := fmt.Sprintf("notes-%04d.txt", index)
		entries = append(entries, nextcloud.DAVEntry{
			Path: "/Dense/" + name, Name: name, FileID: fmt.Sprintf("dense-unsupported-%04d", index),
			ETag: fmt.Sprintf("unsupported-%04d", index), MediaType: "text/plain",
		})
	}

	if got, want := len(entries), 27610; got != want {
		t.Fatalf("synthetic DAV raw response count = %d, want %d", got, want)
	}
	// A second place for the same file is no second photo.
	twin := entries[1]
	twin.Path, twin.Name = "/Dense/twin.jpg", "twin.jpg"
	discovered, ignored := convertDAVEntries(append(entries, twin))
	if got, want := len(discovered), 26684; got != want {
		t.Fatalf("converted source-object count = %d, want %d", got, want)
	}
	if got, want := ignored, unsupportedCount+1; got != want {
		t.Fatalf("ignored count = %d, want %d", got, want)
	}
	if got, want := countCollections(discovered), collectionCount+1; got != want {
		t.Fatalf("converted collection count = %d, want %d", got, want)
	}
}

func countCollections(objects []discoveredObject) int {
	count := 0
	for _, object := range objects {
		if object.IsCollection {
			count++
		}
	}
	return count
}
