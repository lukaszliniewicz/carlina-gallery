package source

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

// localBrowseDirectoryCache is deliberately separate from the DAV picker
// cache: local snapshots bind a configured-root fingerprint rather than a
// credential and must never accidentally acquire DAV continuation semantics.
type localBrowseDirectoryCache struct {
	mu          sync.Mutex
	snapshots   map[*localBrowseDirectorySnapshot]struct{}
	cursors     map[string]localBrowseDirectoryCursor
	totalBytes  int64
	accessOrder uint64
}

type localBrowseDirectorySnapshot struct {
	sessionID       string
	userID          string
	rootID          string
	rootFingerprint string
	parentPath      string
	expiresAt       time.Time
	directories     []LocalDirectory
	chargedBytes    int64
	lastAccess      uint64
	cursorByOffset  map[int]string
}

type localBrowseDirectoryCursor struct {
	snapshot *localBrowseDirectorySnapshot
	offset   int
}

func newLocalBrowseDirectoryCache() *localBrowseDirectoryCache {
	return &localBrowseDirectoryCache{
		snapshots: make(map[*localBrowseDirectorySnapshot]struct{}),
		cursors:   make(map[string]localBrowseDirectoryCursor),
	}
}

// BrowseLocalRootDirectory performs one descriptor-confined directory-only
// listing for an administrator. No file is read, hashed, or projected.
func (coordinator *Coordinator) BrowseLocalRootDirectory(ctx context.Context, session identity.Session, rootID,
	requestedPath string,
) (BrowseLocalDirectoryResult, error) {
	if coordinator.localRoots == nil {
		return BrowseLocalDirectoryResult{}, ErrNotFound
	}
	if err := coordinator.repository.validateSystemAdministrator(ctx, session); err != nil {
		return BrowseLocalDirectoryResult{}, err
	}
	canonicalPath, err := NormalizeLocalSourcePath(requestedPath)
	if err != nil {
		return BrowseLocalDirectoryResult{}, fmt.Errorf("%w: local directory path is invalid", ErrInvalidInput)
	}
	root, ok := coordinator.localRoots.Root(rootID)
	if !ok {
		return BrowseLocalDirectoryResult{}, ErrNotFound
	}
	entries, err := coordinator.localRoots.ListDirectories(rootID, canonicalPath)
	if err != nil {
		if errors.Is(err, ErrTooLarge) {
			return BrowseLocalDirectoryResult{}, ErrDirectoryBrowseTooLarge
		}
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrLocalUnsafe) {
			return BrowseLocalDirectoryResult{}, ErrNotFound
		}
		return BrowseLocalDirectoryResult{}, fmt.Errorf("browse configured local directory: %w", err)
	}
	if len(entries) > maximumBrowseDirectoryEntries {
		return BrowseLocalDirectoryResult{}, ErrDirectoryBrowseTooLarge
	}
	directories := make([]LocalDirectory, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsCollection || entry.Name == "" || entry.Path == "" {
			return BrowseLocalDirectoryResult{}, ErrNotFound
		}
		directories = append(directories, LocalDirectory{Name: entry.Name, Path: entry.Path})
	}
	sort.Slice(directories, func(left, right int) bool { return directories[left].Path < directories[right].Path })
	return coordinator.storeLocalBrowseDirectorySnapshot(session, rootID, root.Fingerprint, canonicalPath, directories)
}

// ContinueLocalRootDirectory returns one page from a stable snapshot. It
// revalidates the administrator session and current configured root identity,
// but it deliberately never repeats any filesystem listing.
func (coordinator *Coordinator) ContinueLocalRootDirectory(ctx context.Context, session identity.Session, rootID,
	cursor string,
) (BrowseLocalDirectoryResult, error) {
	if coordinator.localRoots == nil || cursor == "" {
		return BrowseLocalDirectoryResult{}, ErrDirectoryBrowseCursor
	}
	cache := coordinator.localBrowseDirectoryCache
	if cache == nil {
		return BrowseLocalDirectoryResult{}, ErrDirectoryBrowseCursor
	}
	now := coordinator.browseNow()
	cache.mu.Lock()
	cache.evictExpiredLocked(now)
	entry, ok := cache.cursors[cursor]
	if !ok || entry.snapshot == nil || !entry.snapshot.expiresAt.After(now) ||
		entry.snapshot.sessionID != session.ID || entry.snapshot.userID != session.User.ID ||
		entry.snapshot.rootID != rootID {
		cache.mu.Unlock()
		return BrowseLocalDirectoryResult{}, ErrDirectoryBrowseCursor
	}
	snapshot := entry.snapshot
	cache.accessOrder++
	snapshot.lastAccess = cache.accessOrder
	cache.mu.Unlock()

	if err := coordinator.repository.validateSystemAdministrator(ctx, session); err != nil {
		if errors.Is(err, ErrForbidden) || errors.Is(err, ErrNotFound) || errors.Is(err, identity.ErrForbidden) || errors.Is(err, identity.ErrUnauthenticated) {
			return BrowseLocalDirectoryResult{}, ErrDirectoryBrowseCursor
		}
		return BrowseLocalDirectoryResult{}, err
	}
	root, ok := coordinator.localRoots.Root(rootID)
	if !ok || root.Fingerprint != snapshot.rootFingerprint {
		return BrowseLocalDirectoryResult{}, ErrDirectoryBrowseCursor
	}
	return coordinator.localBrowseDirectoryPage(snapshot, cursor, entry.offset)
}

func localBrowseDirectorySnapshotCharge(session identity.Session, rootID, rootFingerprint, parentPath string,
	directories []LocalDirectory, pageCount int,
) int64 {
	stringBytes := int64(len(session.ID) + len(session.User.ID) + len(rootID) + len(rootFingerprint) + len(parentPath))
	for _, directory := range directories {
		stringBytes += int64(len(directory.Name) + len(directory.Path))
	}
	return stringBytes + browseSnapshotBaseCharge + browseSnapshotIndexCharge +
		int64(len(directories))*browseDirectoryEntryCharge +
		int64(pageCount)*(browseDirectoryPageCharge+browseDirectoryCursorCharge+browseDirectoryCursorTokenBytes)
}

func (coordinator *Coordinator) storeLocalBrowseDirectorySnapshot(session identity.Session, rootID, rootFingerprint,
	parentPath string, directories []LocalDirectory,
) (BrowseLocalDirectoryResult, error) {
	if len(directories) > maximumBrowseDirectoryEntries {
		return BrowseLocalDirectoryResult{}, ErrDirectoryBrowseTooLarge
	}
	if len(directories) <= maximumBrowseDirectoryPage {
		return BrowseLocalDirectoryResult{Path: parentPath, Directories: directories}, nil
	}
	retainedDirectories := make([]LocalDirectory, len(directories))
	copy(retainedDirectories, directories)
	directories = retainedDirectories
	pageCount := (len(directories) + maximumBrowseDirectoryPage - 1) / maximumBrowseDirectoryPage
	chargedBytes := localBrowseDirectorySnapshotCharge(session, rootID, rootFingerprint, parentPath, directories, pageCount)
	if chargedBytes > maximumBrowseSnapshotBytes {
		return BrowseLocalDirectoryResult{}, ErrDirectoryBrowseTooLarge
	}
	cache := coordinator.localBrowseDirectoryCache
	if cache == nil {
		return BrowseLocalDirectoryResult{}, ErrDirectoryBrowseTooLarge
	}
	now := coordinator.browseNow()
	snapshot := &localBrowseDirectorySnapshot{sessionID: session.ID, userID: session.User.ID, rootID: rootID,
		rootFingerprint: rootFingerprint, parentPath: parentPath, expiresAt: now.Add(browseDirectorySnapshotTTL),
		directories: directories, chargedBytes: chargedBytes, cursorByOffset: make(map[int]string)}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.evictExpiredLocked(now)
	for len(cache.snapshots) >= maximumBrowseDirectorySnapshots || cache.totalBytes+chargedBytes > maximumBrowseSnapshotTotalBytes {
		if !cache.evictOldestLocked() {
			return BrowseLocalDirectoryResult{}, ErrDirectoryBrowseTooLarge
		}
	}
	cache.accessOrder++
	snapshot.lastAccess = cache.accessOrder
	cache.snapshots[snapshot] = struct{}{}
	cache.totalBytes += chargedBytes
	for offset := 0; offset < len(directories); offset += maximumBrowseDirectoryPage {
		token, err := newBrowseDirectoryCursor()
		if err != nil {
			cache.removeSnapshotLocked(snapshot)
			return BrowseLocalDirectoryResult{}, fmt.Errorf("create local directory browse cursor: %w", err)
		}
		snapshot.cursorByOffset[offset] = token
		cache.cursors[token] = localBrowseDirectoryCursor{snapshot: snapshot, offset: offset}
	}
	return localBrowseDirectoryPageLocked(snapshot, 0), nil
}

func (coordinator *Coordinator) localBrowseDirectoryPage(snapshot *localBrowseDirectorySnapshot, cursor string,
	offset int,
) (BrowseLocalDirectoryResult, error) {
	cache := coordinator.localBrowseDirectoryCache
	if cache == nil {
		return BrowseLocalDirectoryResult{}, ErrDirectoryBrowseCursor
	}
	now := coordinator.browseNow()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.evictExpiredLocked(now)
	entry, ok := cache.cursors[cursor]
	if !ok || entry.snapshot != snapshot || entry.offset != offset || !snapshot.expiresAt.After(now) {
		return BrowseLocalDirectoryResult{}, ErrDirectoryBrowseCursor
	}
	cache.accessOrder++
	snapshot.lastAccess = cache.accessOrder
	return localBrowseDirectoryPageLocked(snapshot, offset), nil
}

func localBrowseDirectoryPageLocked(snapshot *localBrowseDirectorySnapshot, offset int) BrowseLocalDirectoryResult {
	end := offset + maximumBrowseDirectoryPage
	if end > len(snapshot.directories) {
		end = len(snapshot.directories)
	}
	result := BrowseLocalDirectoryResult{Path: snapshot.parentPath, Directories: snapshot.directories[offset:end]}
	if nextOffset := end; nextOffset < len(snapshot.directories) {
		result.NextCursor = snapshot.cursorByOffset[nextOffset]
	}
	if previousOffset := offset - maximumBrowseDirectoryPage; previousOffset >= 0 {
		result.PreviousCursor = snapshot.cursorByOffset[previousOffset]
	}
	return result
}

func (cache *localBrowseDirectoryCache) evictExpiredLocked(now time.Time) {
	for snapshot := range cache.snapshots {
		if !snapshot.expiresAt.After(now) {
			cache.removeSnapshotLocked(snapshot)
		}
	}
}

func (cache *localBrowseDirectoryCache) evictOldestLocked() bool {
	var oldest *localBrowseDirectorySnapshot
	for snapshot := range cache.snapshots {
		if oldest == nil || snapshot.lastAccess < oldest.lastAccess {
			oldest = snapshot
		}
	}
	if oldest == nil {
		return false
	}
	cache.removeSnapshotLocked(oldest)
	return true
}

func (cache *localBrowseDirectoryCache) removeSnapshotLocked(snapshot *localBrowseDirectorySnapshot) {
	if _, present := cache.snapshots[snapshot]; !present {
		return
	}
	delete(cache.snapshots, snapshot)
	cache.totalBytes -= snapshot.chargedBytes
	if cache.totalBytes < 0 {
		cache.totalBytes = 0
	}
	for _, token := range snapshot.cursorByOffset {
		delete(cache.cursors, token)
	}
}
