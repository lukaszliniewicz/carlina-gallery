package source

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func TestLocalDirectoryBrowseSnapshotPagesAreStableBoundedAndExpire(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	coordinator := &Coordinator{
		repository:                &Repository{now: func() time.Time { return now }},
		localBrowseDirectoryCache: newLocalBrowseDirectoryCache(),
	}
	session := identity.Session{ID: "session", User: identity.User{ID: "user"}}
	directories := make([]LocalDirectory, 0, maximumBrowseDirectoryPage+1)
	for index := 0; index <= maximumBrowseDirectoryPage; index++ {
		directories = append(directories, LocalDirectory{Name: fmt.Sprintf("directory-%03d", index), Path: fmt.Sprintf("/directory-%03d", index)})
	}
	first, err := coordinator.storeLocalBrowseDirectorySnapshot(session, "photos", "fingerprint", "/", directories)
	if err != nil || len(first.Directories) != maximumBrowseDirectoryPage || first.NextCursor == "" || first.PreviousCursor != "" {
		t.Fatalf("storeLocalBrowseDirectorySnapshot() = %+v, %v", first, err)
	}
	if len(first.NextCursor) != 43 {
		t.Fatalf("opaque cursor length = %d, want 43", len(first.NextCursor))
	}
	entry := coordinator.localBrowseDirectoryCache.cursors[first.NextCursor]
	second, err := coordinator.localBrowseDirectoryPage(entry.snapshot, first.NextCursor, entry.offset)
	if err != nil || len(second.Directories) != 1 || second.Directories[0].Path != "/directory-250" || second.PreviousCursor == "" || second.NextCursor != "" {
		t.Fatalf("localBrowseDirectoryPage() = %+v, %v", second, err)
	}
	now = now.Add(browseDirectorySnapshotTTL + time.Nanosecond)
	if _, err := coordinator.localBrowseDirectoryPage(entry.snapshot, first.NextCursor, entry.offset); !errors.Is(err, ErrDirectoryBrowseCursor) {
		t.Fatalf("expired localBrowseDirectoryPage() error = %v, want ErrDirectoryBrowseCursor", err)
	}
}

func TestLocalDirectoryBrowseSnapshotEvictsWholeCursorSet(t *testing.T) {
	t.Parallel()
	cache := newLocalBrowseDirectoryCache()
	snapshot := &localBrowseDirectorySnapshot{chargedBytes: 1, cursorByOffset: map[int]string{0: "first", 250: "second"}}
	cache.snapshots[snapshot] = struct{}{}
	cache.cursors["first"] = localBrowseDirectoryCursor{snapshot: snapshot}
	cache.cursors["second"] = localBrowseDirectoryCursor{snapshot: snapshot, offset: 250}
	cache.totalBytes = 1
	cache.removeSnapshotLocked(snapshot)
	if len(cache.snapshots) != 0 || len(cache.cursors) != 0 || cache.totalBytes != 0 {
		t.Fatalf("removeSnapshotLocked() snapshots=%d cursors=%d bytes=%d", len(cache.snapshots), len(cache.cursors), cache.totalBytes)
	}
}
