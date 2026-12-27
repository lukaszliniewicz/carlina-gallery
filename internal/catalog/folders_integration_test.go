//go:build integration

package catalog

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestBrowserCatalogFoldersListsDirectVisibleSourcePhoto(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.folders." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store})
	if err != nil {
		t.Fatal(err)
	}
	capturedAt := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	setTimelineFixtureDates(t, ctx, pool, fixture.SourceAssetID, capturedAt.Add(24*time.Hour), &capturedAt)

	roots, err := browser.Folders(ctx, fixture.UserID, FolderOptions{Limit: 10})
	if err != nil {
		t.Fatalf("Folders(source roots) error = %v", err)
	}
	if len(roots.Sources) != 1 || roots.Sources[0].ID != fixture.SourceGrantID || roots.Sources[0].PhotoCount != 1 {
		t.Fatalf("Folders(source roots) = %+v, want one safe visible source", roots)
	}
	filteredRoots, err := browser.Folders(ctx, fixture.UserID, FolderOptions{Filter: CatalogFilter{FilenameTerms: []string{"SOURCE"}}, Limit: 10})
	if err != nil || len(filteredRoots.Sources) != 1 || filteredRoots.Sources[0].PhotoCount != 1 {
		t.Fatalf("Folders(filtered source roots) = %+v, %v", filteredRoots, err)
	}
	rangeAfter := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	rangeBefore := time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)
	rangeRoots, err := browser.Folders(ctx, fixture.UserID, FolderOptions{
		Filter: CatalogFilter{CaptureAfter: &rangeAfter, CaptureBefore: &rangeBefore}, Limit: 10,
	})
	if err != nil || len(rangeRoots.Sources) != 1 || rangeRoots.Sources[0].PhotoCount != 1 {
		t.Fatalf("Folders(capture range roots) = %+v, %v", rangeRoots, err)
	}
	emptySource, err := browser.Folders(ctx, fixture.UserID, FolderOptions{
		SourceID: fixture.SourceGrantID, Path: "/", Filter: CatalogFilter{FilenameTerms: []string{"missing"}}, Limit: 10,
	})
	if err != nil || emptySource.Source == nil || emptySource.Source.PhotoCount != 0 || len(emptySource.Entries) != 0 {
		t.Fatalf("Folders(empty authorized source) = %+v, %v", emptySource, err)
	}

	page, err := browser.Folders(ctx, fixture.UserID, FolderOptions{
		LibraryIDs: []string{fixture.LibraryID}, SourceID: fixture.SourceGrantID, Path: "/", Limit: 10,
	})
	if err != nil {
		t.Fatalf("Folders(source root) error = %v", err)
	}
	if page.Source == nil || page.Source.ID != fixture.SourceGrantID || len(page.Breadcrumbs) != 0 || len(page.Entries) != 1 {
		t.Fatalf("Folders(source root) = %+v, want source root with one direct photo", page)
	}
	entry := page.Entries[0]
	if entry.Kind != "photo" || entry.Name != "source.jpg" || entry.Path != "/source.jpg" || entry.Item == nil ||
		entry.Item.AssetID != fixture.SourceAssetID {
		t.Fatalf("Folders(source root) entry = %+v, want direct source photo", entry)
	}

	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.source_selection_decisions
		SET normalized_path = '/Trips/source.jpg'
		WHERE source_object_id = $1::uuid`, fixture.SourceObjectID)
	var chosen, trips string
	if err := pool.QueryRow(ctx, `
		WITH chosen AS (
			INSERT INTO carlina.source_folders (source_binding_id, external_id, path) VALUES ($1::uuid, 'chosen', '/Photos') RETURNING folder_id
		)
		INSERT INTO carlina.source_folders (source_binding_id, parent_id, external_id, path)
		SELECT $1::uuid, folder_id, 'trips', '/Photos/Trips' FROM chosen
		RETURNING parent_id::text, folder_id::text`, fixture.SourceGrantID).Scan(&chosen, &trips); err != nil {
		t.Fatal(err)
	}
	rootWithFolder, err := browser.Folders(ctx, fixture.UserID, FolderOptions{
		SourceID: fixture.SourceGrantID, Path: "/", Limit: 10,
	})
	if err != nil {
		t.Fatalf("Folders(root with nested photo) error = %v", err)
	}
	if len(rootWithFolder.Entries) != 1 || rootWithFolder.Entries[0].Kind != "folder" ||
		rootWithFolder.Entries[0].Name != "Trips" || rootWithFolder.Entries[0].Path != "/Trips" ||
		rootWithFolder.Entries[0].PhotoCount != 1 || rootWithFolder.Entries[0].Item != nil {
		t.Fatalf("Folders(root with nested photo) entries = %+v, want one immediate Trips folder", rootWithFolder.Entries)
	}
	nested, err := browser.Folders(ctx, fixture.UserID, FolderOptions{
		SourceID: fixture.SourceGrantID, Path: "/Trips", Limit: 10,
	})
	if err != nil {
		t.Fatalf("Folders(nested direct photo) error = %v", err)
	}
	if len(nested.Breadcrumbs) != 1 || nested.Breadcrumbs[0] != (FolderBreadcrumb{Name: "Trips", Path: "/Trips"}) ||
		len(nested.Entries) != 1 || nested.Entries[0].Kind != "photo" || nested.Entries[0].Name != "source.jpg" ||
		nested.Entries[0].Path != "/Trips/source.jpg" || nested.Entries[0].Item == nil ||
		nested.Entries[0].Item.AssetID != fixture.SourceAssetID {
		t.Fatalf("Folders(nested direct photo) = %+v, want nested direct source photo", nested)
	}
	if rootWithFolder.FolderID != chosen || nested.FolderID != trips {
		t.Errorf("the folders are %q and %q, want %q and %q", rootWithFolder.FolderID, nested.FolderID, chosen, trips)
	}
}

func TestBrowserCatalogFoldersPreservesUnfilteredSourceOrdinals(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	base := strconv.FormatInt(time.Now().UnixNano(), 36)
	type ordinalFixture struct {
		visibility catalogSourceVisibilityFixture
		store      storage.ObjectStore
	}
	fixtures := make([]ordinalFixture, 0, 3)
	for index, filename := range []string{"shared-one.jpg", "hidden-two.jpg", "shared-three.jpg"} {
		suffix := fmt.Sprintf("ordinal-%d-%s", index+1, base)
		storeKey := "catalog.folders." + suffix
		store, storeErr := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
		if storeErr != nil {
			t.Fatal(storeErr)
		}
		fixtures = append(fixtures, ordinalFixture{
			visibility: insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey, filename),
			store:      store,
		})
	}
	for _, fixture := range fixtures[1:] {
		mustCatalogVisibilityExec(t, ctx, pool, `
			INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
			VALUES ($1::uuid, $2::uuid, 'viewer', $2::uuid)`,
			fixture.visibility.LibraryID, fixtures[0].visibility.UserID)
	}
	stores := make([]storage.ObjectStore, 0, len(fixtures))
	for _, fixture := range fixtures {
		stores = append(stores, fixture.store)
	}
	browser, err := NewBrowserCatalog(pool, stores)
	if err != nil {
		t.Fatal(err)
	}

	filter := CatalogFilter{FilenameTerms: []string{"shared"}}
	root, err := browser.Folders(ctx, fixtures[0].visibility.UserID, FolderOptions{Filter: filter, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(root.Sources) != 2 || root.Sources[0].ID != fixtures[0].visibility.SourceGrantID ||
		root.Sources[0].Label != "Nextcloud source 1" || root.Sources[1].ID != fixtures[2].visibility.SourceGrantID ||
		root.Sources[1].Label != "Nextcloud source 3" {
		t.Fatalf("filtered source ordinals = %+v", root.Sources)
	}
	selected, err := browser.Folders(ctx, fixtures[0].visibility.UserID, FolderOptions{
		SourceID: fixtures[2].visibility.SourceGrantID, Path: "/", Filter: filter, Limit: 10,
	})
	if err != nil || selected.Source == nil || selected.Source.Label != "Nextcloud source 3" {
		t.Fatalf("selected source ordinal = %+v, %v", selected.Source, err)
	}
}

func TestBrowserCatalogSelectiveFoldersDoNotEnumerateExcludedOrStaleSources(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.folders.stale." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store})
	if err != nil {
		t.Fatal(err)
	}
	filter := CatalogFilter{FilenameTerms: []string{"source"}}
	assertAbsent := func(reason string) {
		t.Helper()
		roots, rootsErr := browser.Folders(ctx, fixture.UserID, FolderOptions{Filter: filter, Limit: 10})
		if rootsErr != nil || len(roots.Sources) != 0 {
			t.Fatalf("%s roots = %+v, %v; want no source enumeration", reason, roots, rootsErr)
		}
		if _, sourceErr := browser.Folders(ctx, fixture.UserID, FolderOptions{SourceID: fixture.SourceGrantID, Path: "/", Filter: filter, Limit: 10}); !errors.Is(sourceErr, ErrAccessDenied) {
			t.Fatalf("%s selected source error = %v, want ErrAccessDenied", reason, sourceErr)
		}
	}

	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.source_selection_decisions SET action='exclude'
		WHERE source_object_id=$1::uuid`, fixture.SourceObjectID)
	assertAbsent("excluded occurrence")
	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.source_selection_decisions SET action='include'
		WHERE source_object_id=$1::uuid`, fixture.SourceObjectID)
	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.source_objects SET state='missing', missing_at=clock_timestamp()
		WHERE source_object_id=$1::uuid`, fixture.SourceObjectID)
	assertAbsent("stale occurrence")
}
