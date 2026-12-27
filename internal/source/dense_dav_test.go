package source

import (
	"context"
	"errors"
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
	discovered, ignored, err := convertDAVEntries(entries)
	if err != nil {
		t.Fatalf("convertDAVEntries(dense listing): %v", err)
	}
	if got, want := len(discovered), 26684; got != want {
		t.Fatalf("converted source-object count = %d, want %d", got, want)
	}
	if got, want := ignored, unsupportedCount; got != want {
		t.Fatalf("ignored unsupported count = %d, want %d", got, want)
	}
	if got, want := countCollections(discovered), collectionCount+1; got != want {
		t.Fatalf("converted collection count = %d, want %d", got, want)
	}
}

func TestConvertDAVEntriesRejectsRawOverflowBeforeFiltering(t *testing.T) {
	entries := make([]nextcloud.DAVEntry, nextcloud.MaxDAVDirectoryEntries+1)
	for index := range entries {
		name := fmt.Sprintf("unsupported-%05d.txt", index)
		entries[index] = nextcloud.DAVEntry{
			Path: "/Dense/" + name, Name: name, FileID: fmt.Sprintf("unsupported-%05d", index),
			MediaType: "text/plain",
		}
	}
	discovered, ignored, err := convertDAVEntries(entries)
	if !errors.Is(err, ErrRemote) {
		t.Fatalf("convertDAVEntries(%d raw entries) error = %v, want ErrRemote", len(entries), err)
	}
	if discovered != nil || ignored != 0 {
		t.Fatalf("overflow conversion returned partial results: objects=%d ignored=%d", len(discovered), ignored)
	}
}

func TestApplyStepRejectsDenseObjectOverflowBeforeDatabaseAccess(t *testing.T) {
	selection := mustCompileSelection(t, SelectionDefinition{
		Name: "Bound test", DefaultAction: SelectionExclude, CaseMode: SelectionCaseSensitive,
	})
	step := scanStep{
		ScanID:              "10000000-0000-4000-8000-000000000001",
		GrantID:             "10000000-0000-4000-8000-000000000002",
		SourceBindingID:     "10000000-0000-4000-8000-000000000003",
		SelectionPolicyID:   "10000000-0000-4000-8000-000000000004",
		SelectionGeneration: 1,
		SelectionDigest:     selection.Digest(),
		Selection:           selection,
		ConnectorID:         "10000000-0000-4000-8000-000000000005",
		LibraryID:           "10000000-0000-4000-8000-000000000006",
		RootPath:            "/Dense",
		Directory:           "/Dense",
		LeaseToken:          "10000000-0000-4000-8000-000000000007",
		ActorUserID:         "10000000-0000-4000-8000-000000000008",
		ActorSessionID:      "10000000-0000-4000-8000-000000000009",
	}
	if !validStep(step) {
		t.Fatal("test scan step is invalid")
	}
	objects := make([]discoveredObject, nextcloud.MaxDAVDirectoryEntries+1)
	_, err := (*Repository)(nil).applyStep(context.Background(), step, objects, 0, testDAVBinding{})
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("applyStep(%d objects) error = %v, want ErrInvalidInput before repository access", len(objects), err)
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
