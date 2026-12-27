package source

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
)

func TestBrowseNextcloudDirectoryReturnsCanonicalSortedImmediateCollections(t *testing.T) {
	t.Parallel()
	connectorID := "00000000-0000-4000-8000-000000000101"
	password := []byte("directory browse app password")
	loader := &browseCredentialLoader{credential: browseCredential(connectorID, password)}
	dav := &browseDAV{entries: []nextcloud.DAVEntry{
		{Path: "/Photos", Name: "Photos", IsCollection: true},
		{Path: "/Photos/zebra", Name: "wrong remote name", IsCollection: true},
		{Path: "/Photos/alpha", Name: "alpha", IsCollection: true},
		{Path: "/Photos/photo.jpg", Name: "photo.jpg"},
		{Path: "/Photos/alpha/nested", Name: "nested", IsCollection: true},
		{Path: "/Elsewhere", Name: "Elsewhere", IsCollection: true},
		{Path: "/Photos/alpha/", Name: "duplicate canonical alpha", IsCollection: true},
	}}
	coordinator := browseCoordinator(t, loader, dav, 1)

	result, err := coordinator.BrowseNextcloudDirectory(t.Context(), browseSession(), connectorID, "/Photos/")
	if err != nil {
		t.Fatal(err)
	}
	if result.Path != "/Photos" || result.NextCursor != "" || result.PreviousCursor != "" || !slices.Equal(result.Directories, []NextcloudDirectory{
		{Name: "alpha", Path: "/Photos/alpha"},
		{Name: "zebra", Path: "/Photos/zebra"},
	}) {
		t.Fatalf("BrowseNextcloudDirectory() = %+v", result)
	}
	if dav.directory != "/Photos" || dav.user != "nextcloud-user" || dav.login != "nextcloud-login" ||
		!slices.Equal(dav.password, []byte("directory browse app password")) {
		t.Fatalf("DAV input directory=%q user=%q login=%q password=%q", dav.directory, dav.user, dav.login, dav.password)
	}
	if !allZero(password) {
		t.Fatalf("loaded app password was not wiped: %q", password)
	}
}

func TestBrowseNextcloudDirectoryPaginatesStableSnapshot(t *testing.T) {
	t.Parallel()
	connectorID := "00000000-0000-4000-8000-000000000102"
	entries := make([]nextcloud.DAVEntry, 0, browseDirectoryCapacityHint+2)
	entries = append(entries, nextcloud.DAVEntry{Path: "/", Name: "/", IsCollection: true})
	for index := browseDirectoryCapacityHint; index >= 0; index-- {
		entries = append(entries, nextcloud.DAVEntry{Path: fmt.Sprintf("/Folder%04d", index), IsCollection: true})
	}
	dav := &browseDAV{entries: entries}
	coordinator := browseCoordinator(t, &browseCredentialLoader{credential: browseCredential(connectorID,
		[]byte("directory browse app password"))}, dav, 1)

	result, err := coordinator.BrowseNextcloudDirectory(t.Context(), browseSession(), connectorID, "/")
	if err != nil {
		t.Fatal(err)
	}
	if result.NextCursor == "" || result.PreviousCursor != "" || len(result.Directories) != maximumBrowseDirectoryPage ||
		result.Directories[0].Path != "/Folder0000" || result.Directories[len(result.Directories)-1].Path != "/Folder0249" {
		t.Fatalf("BrowseNextcloudDirectory() first page = %+v", result)
	}
	firstCursor := result.NextCursor
	dav.entries = append(dav.entries, nextcloud.DAVEntry{Path: "/Folder9999", IsCollection: true})
	second, err := coordinator.ContinueNextcloudDirectory(t.Context(), browseSession(), connectorID, firstCursor)
	if err != nil {
		t.Fatal(err)
	}
	if dav.calls != 1 || second.PreviousCursor == "" || len(second.Directories) != maximumBrowseDirectoryPage ||
		second.Directories[0].Path != "/Folder0250" || second.Directories[len(second.Directories)-1].Path != "/Folder0499" {
		t.Fatalf("BrowseNextcloudDirectory() second page = %+v DAV calls=%d", second, dav.calls)
	}
	allDirectories := append([]NextcloudDirectory{}, result.Directories...)
	page := second
	allDirectories = append(allDirectories, page.Directories...)
	for page.NextCursor != "" {
		page, err = coordinator.ContinueNextcloudDirectory(t.Context(), browseSession(), connectorID, page.NextCursor)
		if err != nil {
			t.Fatal(err)
		}
		allDirectories = append(allDirectories, page.Directories...)
	}
	if len(allDirectories) != 1001 {
		t.Fatalf("snapshot page coverage=%d, want 1001", len(allDirectories))
	}
	for index, directory := range allDirectories {
		wantPath := fmt.Sprintf("/Folder%04d", index)
		if directory.Path != wantPath {
			t.Fatalf("snapshot directory[%d]=%q, want %q", index, directory.Path, wantPath)
		}
	}
	if dav.calls != 1 {
		t.Fatalf("continuation made DAV calls=%d, want 1", dav.calls)
	}
	if _, err := coordinator.ContinueNextcloudDirectory(t.Context(), browseSession(), connectorID, firstCursor); err != nil {
		t.Fatalf("reusing read cursor: %v", err)
	}
}

func TestBrowseNextcloudDirectoryFreshPathSeesMutation(t *testing.T) {
	t.Parallel()
	connectorID := "00000000-0000-4000-8000-000000000107"
	dav := &browseDAV{entries: []nextcloud.DAVEntry{{Path: "/Folder0000", IsCollection: true}}}
	coordinator := browseCoordinator(t, &browseCredentialLoader{credential: browseCredential(connectorID,
		[]byte("directory browse app password")), cloneAppPassword: true}, dav, 1)
	if _, err := coordinator.BrowseNextcloudDirectory(t.Context(), browseSession(), connectorID, "/"); err != nil {
		t.Fatal(err)
	}
	dav.entries = append(dav.entries, nextcloud.DAVEntry{Path: "/Folder0001", IsCollection: true})
	result, err := coordinator.BrowseNextcloudDirectory(t.Context(), browseSession(), connectorID, "/")
	if err != nil || len(result.Directories) != 2 || dav.calls != 2 {
		t.Fatalf("fresh path result=%+v err=%v DAV calls=%d", result, err, dav.calls)
	}
}

func TestBrowseNextcloudDirectoryRejectsCursorScopeAndExpiry(t *testing.T) {
	t.Parallel()
	connectorID := "00000000-0000-4000-8000-000000000108"
	entries := make([]nextcloud.DAVEntry, 0, 1200)
	for index := 0; index < 1200; index++ {
		entries = append(entries, nextcloud.DAVEntry{Path: fmt.Sprintf("/Folder%04d", index), IsCollection: true})
	}
	loader := &browseCredentialLoader{credential: browseCredential(connectorID, []byte("directory browse app password")), cloneAppPassword: true}
	coordinator := browseCoordinator(t, loader, &browseDAV{entries: entries}, 1)
	result, err := coordinator.BrowseNextcloudDirectory(t.Context(), browseSession(), connectorID, "/")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.ContinueNextcloudDirectory(t.Context(), browseSession(), "00000000-0000-4000-8000-000000000109", result.NextCursor); !errors.Is(err, ErrDirectoryBrowseCursor) {
		t.Fatalf("wrong connector cursor error=%v", err)
	}
	otherSession := browseSession()
	otherSession.ID = "00000000-0000-4000-8000-000000000203"
	if _, err := coordinator.ContinueNextcloudDirectory(t.Context(), otherSession, connectorID, result.NextCursor); !errors.Is(err, ErrDirectoryBrowseCursor) {
		t.Fatalf("wrong session cursor error=%v", err)
	}
	loader.credential.Account.UpdatedAt = time.Now().UTC()
	if _, err := coordinator.ContinueNextcloudDirectory(t.Context(), browseSession(), connectorID, result.NextCursor); !errors.Is(err, ErrDirectoryBrowseCursor) {
		t.Fatalf("reauthorized credential cursor error=%v", err)
	}
	coordinator.browseDirectoryCache.mu.Lock()
	for snapshot := range coordinator.browseDirectoryCache.snapshots {
		snapshot.expiresAt = time.Now().Add(-time.Second)
	}
	coordinator.browseDirectoryCache.mu.Unlock()
	if _, err := coordinator.ContinueNextcloudDirectory(t.Context(), browseSession(), connectorID, result.NextCursor); !errors.Is(err, ErrDirectoryBrowseCursor) {
		t.Fatalf("expired cursor error=%v", err)
	}
}

func TestContinueNextcloudDirectoryPropagatesUnexpectedCredentialErrors(t *testing.T) {
	t.Parallel()
	connectorID := "00000000-0000-4000-8000-000000000114"
	entries := make([]nextcloud.DAVEntry, maximumBrowseDirectoryPage+1)
	for index := range entries {
		entries[index] = nextcloud.DAVEntry{Path: fmt.Sprintf("/Folder%04d", index), IsCollection: true}
	}
	loader := &browseCredentialLoader{credential: browseCredential(connectorID, []byte("directory browse app password")), cloneAppPassword: true}
	coordinator := browseCoordinator(t, loader, &browseDAV{entries: entries}, 1)
	result, err := coordinator.BrowseNextcloudDirectory(t.Context(), browseSession(), connectorID, "/")
	if err != nil {
		t.Fatal(err)
	}
	unavailable := errors.New("credential database unavailable")
	loader.err = unavailable
	if _, err := coordinator.ContinueNextcloudDirectory(t.Context(), browseSession(), connectorID, result.NextCursor); !errors.Is(err, unavailable) || errors.Is(err, ErrDirectoryBrowseCursor) {
		t.Fatalf("unexpected credential error=%v", err)
	}
	loader.err = context.DeadlineExceeded
	if _, err := coordinator.ContinueNextcloudDirectory(t.Context(), browseSession(), connectorID, result.NextCursor); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrDirectoryBrowseCursor) {
		t.Fatalf("credential deadline error=%v", err)
	}
}

func TestBrowseNextcloudDirectoryRejectsOversizeSnapshot(t *testing.T) {
	t.Parallel()
	connectorID := "00000000-0000-4000-8000-000000000110"
	entries := make([]nextcloud.DAVEntry, 0, 1200)
	for index := 0; index < 1200; index++ {
		entries = append(entries, nextcloud.DAVEntry{Path: "/" + strings.Repeat("x", 4000-index%3) + fmt.Sprintf("%04d", index), IsCollection: true})
	}
	coordinator := browseCoordinator(t, &browseCredentialLoader{credential: browseCredential(connectorID,
		[]byte("directory browse app password")), cloneAppPassword: true}, &browseDAV{entries: entries}, 1)
	if _, err := coordinator.BrowseNextcloudDirectory(t.Context(), browseSession(), connectorID, "/"); !errors.Is(err, ErrDirectoryBrowseTooLarge) {
		t.Fatalf("oversize snapshot error=%v", err)
	}
	if len(coordinator.browseDirectoryCache.snapshots) != 0 {
		t.Fatal("oversize snapshot was retained")
	}
}

func TestBrowseNextcloudDirectoryRejectsEntryCountBeyondDAVCeiling(t *testing.T) {
	t.Parallel()
	connectorID := "00000000-0000-4000-8000-000000000112"
	entries := make([]nextcloud.DAVEntry, maximumBrowseDAVEntries+1)
	for index := range entries {
		entries[index] = nextcloud.DAVEntry{Path: fmt.Sprintf("/Folder%05d", index), IsCollection: true}
	}
	dav := &browseDAV{entries: entries}
	coordinator := browseCoordinator(t, &browseCredentialLoader{credential: browseCredential(connectorID,
		[]byte("directory browse app password")), cloneAppPassword: true}, dav, 1)
	if _, err := coordinator.BrowseNextcloudDirectory(t.Context(), browseSession(), connectorID, "/"); !errors.Is(err, ErrDirectoryBrowseTooLarge) {
		t.Fatalf("entry ceiling error=%v", err)
	}
	if dav.calls != 1 || len(coordinator.browseDirectoryCache.snapshots) != 0 {
		t.Fatalf("entry ceiling DAV calls=%d snapshots=%d", dav.calls, len(coordinator.browseDirectoryCache.snapshots))
	}
}

func TestBrowseNextcloudDirectoryProjectsDenseMixedDAVListing(t *testing.T) {
	t.Parallel()
	connectorID := "00000000-0000-4000-8000-000000000113"
	entries := make([]nextcloud.DAVEntry, 0, 27610)
	entries = append(entries, nextcloud.DAVEntry{Path: "/Photos", IsCollection: true},
		nextcloud.DAVEntry{Path: "/Photos/zebra", IsCollection: true},
		nextcloud.DAVEntry{Path: "/Photos/alpha", IsCollection: true})
	for len(entries) < cap(entries) {
		entries = append(entries, nextcloud.DAVEntry{Path: fmt.Sprintf("/Photos/capture-%05d.jpg", len(entries))})
	}
	dav := &browseDAV{entries: entries}
	coordinator := browseCoordinator(t, &browseCredentialLoader{credential: browseCredential(connectorID,
		[]byte("directory browse app password")), cloneAppPassword: true}, dav, 1)
	result, err := coordinator.BrowseNextcloudDirectory(t.Context(), browseSession(), connectorID, "/Photos")
	if err != nil || !slices.Equal(result.Directories, []NextcloudDirectory{
		{Name: "alpha", Path: "/Photos/alpha"}, {Name: "zebra", Path: "/Photos/zebra"},
	}) || result.NextCursor != "" || len(coordinator.browseDirectoryCache.snapshots) != 0 {
		t.Fatalf("dense directory projection = %+v, error=%v", result, err)
	}
	if remaining := time.Until(dav.deadline); remaining < 20*time.Second || remaining > batchRemoteBudget {
		t.Fatalf("dense directory remote budget = %s; want the bounded discovery budget", remaining)
	}
}

func TestBrowseNextcloudDirectoryPreservesFolderCountBound(t *testing.T) {
	t.Parallel()
	connectorID := "00000000-0000-4000-8000-000000000114"
	entries := make([]nextcloud.DAVEntry, maximumBrowseDirectoryEntries+1)
	for index := range entries {
		entries[index] = nextcloud.DAVEntry{Path: fmt.Sprintf("/Folder%05d", index), IsCollection: true}
	}
	coordinator := browseCoordinator(t, &browseCredentialLoader{credential: browseCredential(connectorID,
		[]byte("directory browse app password")), cloneAppPassword: true}, &browseDAV{entries: entries}, 1)
	if _, err := coordinator.BrowseNextcloudDirectory(t.Context(), browseSession(), connectorID, "/"); !errors.Is(err, ErrDirectoryBrowseTooLarge) {
		t.Fatalf("retained folder ceiling error=%v", err)
	}
	if len(coordinator.browseDirectoryCache.snapshots) != 0 {
		t.Fatal("over-limit folder snapshot was retained")
	}
}

func TestBrowseNextcloudDirectoryChargesRetainedShapeAndTotalCeiling(t *testing.T) {
	t.Parallel()
	connectorID := "00000000-0000-4000-8000-000000000113"
	coordinator := browseCoordinator(t, &browseCredentialLoader{credential: browseCredential(connectorID,
		[]byte("directory browse app password")), cloneAppPassword: true}, &browseDAV{}, 1)
	directories := make([]NextcloudDirectory, 850)
	for index := range directories {
		directories[index] = NextcloudDirectory{
			Name: strings.Repeat("n", 2000),
			Path: "/" + strings.Repeat("p", 1995) + fmt.Sprintf("%05d", index),
		}
	}
	rawBytes := int64(0)
	for _, directory := range directories {
		rawBytes += int64(len(directory.Name) + len(directory.Path))
	}
	charge := browseDirectorySnapshotCharge(browseSession(), connectorID, "/", browseCredentialBindingFor(browseCredential(connectorID, nil)), directories, 4)
	if charge <= rawBytes {
		t.Fatalf("charged bytes=%d, raw strings=%d; retained shape was not charged", charge, rawBytes)
	}
	var oldestCursor string
	for index := 0; index < 5; index++ {
		result, err := coordinator.storeBrowseDirectorySnapshot(browseSession(), connectorID,
			fmt.Sprintf("/Large%02d", index), browseCredentialBindingFor(browseCredential(connectorID, nil)), directories)
		if err != nil {
			t.Fatal(err)
		}
		if index == 0 {
			oldestCursor = result.NextCursor
		}
	}
	if _, err := coordinator.ContinueNextcloudDirectory(t.Context(), browseSession(), connectorID, oldestCursor); !errors.Is(err, ErrDirectoryBrowseCursor) {
		t.Fatalf("total-ceiling cursor error=%v", err)
	}
	coordinator.browseDirectoryCache.mu.Lock()
	defer coordinator.browseDirectoryCache.mu.Unlock()
	if coordinator.browseDirectoryCache.totalBytes > maximumBrowseSnapshotTotalBytes {
		t.Fatalf("charged cache bytes=%d, want <=%d", coordinator.browseDirectoryCache.totalBytes, maximumBrowseSnapshotTotalBytes)
	}
	if len(coordinator.browseDirectoryCache.snapshots) >= 5 {
		t.Fatalf("total ceiling retained %d snapshots", len(coordinator.browseDirectoryCache.snapshots))
	}
}

func TestBrowseNextcloudDirectoryEvictsOldestSnapshotAndCursorMappings(t *testing.T) {
	t.Parallel()
	connectorID := "00000000-0000-4000-8000-000000000111"
	coordinator := browseCoordinator(t, &browseCredentialLoader{credential: browseCredential(connectorID,
		[]byte("directory browse app password")), cloneAppPassword: true}, &browseDAV{}, 1)
	directories := make([]NextcloudDirectory, maximumBrowseDirectoryPage+1)
	for index := range directories {
		directories[index] = NextcloudDirectory{Name: fmt.Sprintf("Folder%04d", index), Path: fmt.Sprintf("/Folder%04d", index)}
	}
	var oldestCursor string
	for index := 0; index < maximumBrowseDirectorySnapshots+1; index++ {
		result, err := coordinator.storeBrowseDirectorySnapshot(browseSession(), connectorID,
			fmt.Sprintf("/Root%02d", index), browseCredentialBindingFor(browseCredential(connectorID, nil)), directories)
		if err != nil {
			t.Fatal(err)
		}
		if index == 0 {
			oldestCursor = result.NextCursor
		}
	}
	if _, err := coordinator.ContinueNextcloudDirectory(t.Context(), browseSession(), connectorID, oldestCursor); !errors.Is(err, ErrDirectoryBrowseCursor) {
		t.Fatalf("evicted cursor error=%v", err)
	}
	coordinator.browseDirectoryCache.mu.Lock()
	defer coordinator.browseDirectoryCache.mu.Unlock()
	if got := len(coordinator.browseDirectoryCache.snapshots); got != maximumBrowseDirectorySnapshots {
		t.Fatalf("snapshot count=%d, want %d", got, maximumBrowseDirectorySnapshots)
	}
	if coordinator.browseDirectoryCache.totalBytes > maximumBrowseSnapshotTotalBytes {
		t.Fatalf("cache bytes=%d, want <=%d", coordinator.browseDirectoryCache.totalBytes, maximumBrowseSnapshotTotalBytes)
	}
}

func TestBrowseNextcloudDirectoryHidesUnavailableConnectorAndWipesMismatchCredential(t *testing.T) {
	t.Parallel()
	connectorID := "00000000-0000-4000-8000-000000000103"
	for _, test := range []struct {
		name   string
		loader *browseCredentialLoader
	}{
		{name: "other owner", loader: &browseCredentialLoader{err: identity.ErrForbidden}},
		{name: "inactive session", loader: &browseCredentialLoader{err: identity.ErrUnauthenticated}},
		{name: "wrong connector", loader: &browseCredentialLoader{credential: browseCredential("00000000-0000-4000-8000-000000000104",
			[]byte("directory browse app password"))}},
		{name: "wrong provider", loader: &browseCredentialLoader{credential: identity.ConnectorCredential{
			Account:   identity.ConnectorAccount{ID: connectorID, Provider: "other", State: "active", ExternalSubject: "other-user"},
			LoginName: "other-login", AppPassword: []byte("directory browse app password"),
		}}},
		{name: "inactive connector", loader: &browseCredentialLoader{credential: identity.ConnectorCredential{
			Account:   identity.ConnectorAccount{ID: connectorID, Provider: "nextcloud", State: "reauthorization_required", ExternalSubject: "other-user"},
			LoginName: "other-login", AppPassword: []byte("directory browse app password"),
		}}},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			dav := &browseDAV{entries: []nextcloud.DAVEntry{{Path: "/", IsCollection: true}}}
			coordinator := browseCoordinator(t, test.loader, dav, 1)
			_, err := coordinator.BrowseNextcloudDirectory(t.Context(), browseSession(), connectorID, "/")
			if !errors.Is(err, ErrNotFound) || dav.calls != 0 {
				t.Fatalf("BrowseNextcloudDirectory() error=%v DAV calls=%d", err, dav.calls)
			}
			if !allZero(test.loader.credential.AppPassword) {
				t.Fatalf("mismatched credential password was not wiped: %q", test.loader.credential.AppPassword)
			}
		})
	}
}

func TestBrowseNextcloudDirectoryClassifiesInvalidPathsRemoteAndDeadline(t *testing.T) {
	t.Parallel()
	connectorID := "00000000-0000-4000-8000-000000000105"
	for _, test := range []struct {
		name    string
		path    string
		davErr  error
		wantErr error
	}{
		{name: "invalid path", path: "Photos", wantErr: ErrInvalidInput},
		{name: "remote unauthorized", path: "/Photos", davErr: nextcloud.ErrUnauthorized, wantErr: ErrRemote},
		{name: "remote malformed", path: "/Photos", davErr: nextcloud.ErrInvalidResponse, wantErr: ErrRemote},
		{name: "deadline", path: "/Photos", davErr: context.DeadlineExceeded, wantErr: context.DeadlineExceeded},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			connector := browseCredential(connectorID, []byte("directory browse app password"))
			dav := &browseDAV{err: test.davErr}
			coordinator := browseCoordinator(t, &browseCredentialLoader{credential: connector}, dav, 1)
			_, err := coordinator.BrowseNextcloudDirectory(t.Context(), browseSession(), connectorID, test.path)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("BrowseNextcloudDirectory() error=%v, want %v", err, test.wantErr)
			}
			if test.wantErr == ErrInvalidInput && dav.calls != 0 {
				t.Fatalf("invalid path made %d DAV calls", dav.calls)
			}
			if !allZero(connector.AppPassword) && test.wantErr != ErrInvalidInput {
				t.Fatalf("app password was not wiped: %q", connector.AppPassword)
			}
		})
	}
}

func TestBrowseNextcloudDirectoryUsesCoordinatorRemoteSlot(t *testing.T) {
	t.Parallel()
	connectorID := "00000000-0000-4000-8000-000000000106"
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	dav := &browseDAV{entries: []nextcloud.DAVEntry{{Path: "/", IsCollection: true}}, started: started, release: release}
	coordinator := browseCoordinator(t, &browseCredentialLoader{credential: browseCredential(connectorID,
		[]byte("directory browse app password")), cloneAppPassword: true}, dav, 1)

	firstDone := make(chan error, 1)
	go func() {
		_, err := coordinator.BrowseNextcloudDirectory(context.Background(), browseSession(), connectorID, "/")
		firstDone <- err
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first DAV request did not start")
	}
	secondDone := make(chan error, 1)
	go func() {
		_, err := coordinator.BrowseNextcloudDirectory(context.Background(), browseSession(), connectorID, "/")
		secondDone <- err
	}()
	select {
	case err := <-secondDone:
		t.Fatalf("second browse bypassed remote slot: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first browse error = %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second browse error = %v", err)
	}
}

func browseCoordinator(t *testing.T, loader credentialLoader, dav davClient, remoteConcurrency int) *Coordinator {
	t.Helper()
	coordinator, err := newCoordinatorWithBinder(&Repository{}, loader, testDAVBinder{client: dav}, CoordinatorOptions{RemoteConcurrency: remoteConcurrency})
	if err != nil {
		t.Fatal(err)
	}
	return coordinator
}

func browseCoordinatorWithBinder(t *testing.T, loader credentialLoader, binder nextcloudBinder, remoteConcurrency int) *Coordinator {
	t.Helper()
	coordinator, err := newCoordinatorWithBinder(&Repository{}, loader, binder, CoordinatorOptions{RemoteConcurrency: remoteConcurrency})
	if err != nil {
		t.Fatal(err)
	}
	return coordinator
}

func TestBrowseNextcloudDirectoryRejectsOriginBindBeforeDAV(t *testing.T) {
	connectorID := "00000000-0000-4000-8000-000000000299"
	dav := &browseDAV{entries: []nextcloud.DAVEntry{{Path: "/Photos", IsCollection: true}}}
	denied := errors.New("origin unavailable")
	coordinator := browseCoordinatorWithBinder(t, &browseCredentialLoader{credential: browseCredential(connectorID, []byte("secret"))},
		testDAVBinder{client: dav, bind: func(context.Context, identity.ConnectorCredential) error { return denied }}, 1)
	if _, err := coordinator.BrowseNextcloudDirectory(t.Context(), browseSession(), connectorID, "/"); !errors.Is(err, ErrRemote) {
		t.Fatalf("BrowseNextcloudDirectory() error=%v, want ErrRemote", err)
	}
	if dav.calls != 0 {
		t.Fatalf("DAV calls=%d after bind denial, want 0", dav.calls)
	}
}

func TestContinueNextcloudDirectoryRejectsOriginPinDrift(t *testing.T) {
	connectorID := "00000000-0000-4000-8000-000000000298"
	loader := &browseCredentialLoader{credential: browseCredential(connectorID, []byte("secret"))}
	dav := &browseDAV{entries: make([]nextcloud.DAVEntry, maximumBrowseDirectoryPage+1)}
	for index := range dav.entries {
		dav.entries[index] = nextcloud.DAVEntry{Path: fmt.Sprintf("/Folder%04d", index), IsCollection: true}
	}
	coordinator := browseCoordinator(t, loader, dav, 1)
	first, err := coordinator.BrowseNextcloudDirectory(t.Context(), browseSession(), connectorID, "/")
	if err != nil || first.NextCursor == "" {
		t.Fatalf("BrowseNextcloudDirectory() = %+v, %v", first, err)
	}
	loader.credential.Account.OriginRevisionID = "00000000-0000-4000-8000-000000000297"
	if _, err := coordinator.ContinueNextcloudDirectory(t.Context(), browseSession(), connectorID, first.NextCursor); !errors.Is(err, ErrDirectoryBrowseCursor) {
		t.Fatalf("ContinueNextcloudDirectory() error=%v, want ErrDirectoryBrowseCursor", err)
	}
	if dav.calls != 1 {
		t.Fatalf("DAV calls=%d after cursor origin drift, want 1", dav.calls)
	}
}

func browseCredential(connectorID string, password []byte) identity.ConnectorCredential {
	return identity.ConnectorCredential{
		Account: identity.ConnectorAccount{
			ID: connectorID, Provider: "nextcloud", State: "active", ExternalSubject: "nextcloud-user",
		},
		LoginName: "nextcloud-login", AppPassword: password,
	}
}

func browseSession() identity.Session {
	return identity.Session{ID: "00000000-0000-4000-8000-000000000201", User: identity.User{
		ID: "00000000-0000-4000-8000-000000000202",
	}}
}

type browseCredentialLoader struct {
	credential       identity.ConnectorCredential
	err              error
	cloneAppPassword bool
}

func (loader *browseCredentialLoader) LoadNextcloudCredential(context.Context, identity.Session,
	string,
) (identity.ConnectorCredential, error) {
	credential := loader.credential
	if loader.cloneAppPassword {
		credential.AppPassword = slices.Clone(credential.AppPassword)
	}
	return credential, loader.err
}

func (loader *browseCredentialLoader) LoadNextcloudCredentialForWorker(context.Context, string) (identity.ConnectorCredential, error) {
	return identity.ConnectorCredential{}, errors.New("not used by directory browse")
}

type browseDAV struct {
	mu        sync.Mutex
	entries   []nextcloud.DAVEntry
	err       error
	calls     int
	directory string
	user      string
	login     string
	password  []byte
	deadline  time.Time
	started   chan struct{}
	release   chan struct{}
}

func (dav *browseDAV) ListDAVDirectory(ctx context.Context, user, login string, password []byte,
	directory string,
) ([]nextcloud.DAVEntry, error) {
	dav.mu.Lock()
	dav.calls++
	dav.directory, dav.user, dav.login = directory, user, login
	dav.password = slices.Clone(password)
	dav.deadline, _ = ctx.Deadline()
	started, release := dav.started, dav.release
	dav.mu.Unlock()
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return dav.entries, dav.err
}

func (dav *browseDAV) OpenDAVFile(context.Context, string, string, []byte,
	nextcloud.DAVFileRequest,
) (nextcloud.DAVFileResponse, error) {
	return nextcloud.DAVFileResponse{}, errors.New("not used by directory browse")
}

func allZero(value []byte) bool {
	for _, item := range value {
		if item != 0 {
			return false
		}
	}
	return true
}
