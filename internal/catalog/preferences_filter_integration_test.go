//go:build integration

package catalog

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/preferences"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestBrowserCatalogPreferencePredicatesUseCurrentStateAndFenceCursors(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.preference-filter." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	browser, err := NewBrowserCatalogWithOptions(pool, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	actor := catalogTagFixtureActor(t, ctx, pool, fixture.UserID, fixture.LibraryID, suffix)
	preferenceRepository, err := preferences.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	ratingFive := 5
	ratingFour := 4
	for _, input := range []preferences.PreferenceInput{
		{AssetID: fixture.ManagedAssetID, ExpectedRevisionID: fixture.ManagedRevisionID, ExpectedGeneration: 0, Operation: preferences.Set, Favorite: true, Rating: &ratingFive, IdempotencyKey: "catalog-preference-set-managed-" + suffix},
		{AssetID: fixture.SourceAssetID, ExpectedRevisionID: fixture.SourceRevisionID, ExpectedGeneration: 0, Operation: preferences.Set, Favorite: true, Rating: &ratingFour, IdempotencyKey: "catalog-preference-set-source-" + suffix},
	} {
		if _, err := preferenceRepository.ApplyPreference(ctx, actorToPreferenceActor(actor), input); err != nil {
			t.Fatalf("apply preference for %s: %v", input.AssetID, err)
		}
	}

	for _, test := range []struct {
		name   string
		filter CatalogFilter
		want   []string
	}{
		{name: "favorite", filter: CatalogFilter{Favorite: true}, want: []string{fixture.SourceAssetID, fixture.ManagedAssetID}},
		{name: "rating minimum", filter: CatalogFilter{RatingMin: 5}, want: []string{fixture.ManagedAssetID}},
		{name: "combined", filter: CatalogFilter{Favorite: true, RatingMin: 5}, want: []string{fixture.ManagedAssetID}},
	} {
		t.Run(test.name, func(t *testing.T) {
			page, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: test.filter, Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			assertTimelineAssetSet(t, page, test.want)
		})
	}
	folderFavorite, err := browser.Folders(ctx, fixture.UserID, FolderOptions{SourceID: fixture.SourceGrantID, Path: "/", Filter: CatalogFilter{Favorite: true}, Limit: 10})
	if err != nil || len(folderFavorite.Entries) != 1 || folderFavorite.Entries[0].Item == nil || folderFavorite.Entries[0].Item.AssetID != fixture.SourceAssetID {
		t.Fatalf("favorite Folders = %+v, %v; want source parity", folderFavorite, err)
	}
	folderFive, err := browser.Folders(ctx, fixture.UserID, FolderOptions{SourceID: fixture.SourceGrantID, Path: "/", Filter: CatalogFilter{RatingMin: 5}, Limit: 10})
	if err != nil || len(folderFive.Entries) != 0 {
		t.Fatalf("rating Folders = %+v, %v; want no source item", folderFive, err)
	}

	preferenceFilter := CatalogFilter{Favorite: true}
	page, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: preferenceFilter, Limit: 1})
	if err != nil || len(page.Items) != 1 || page.NextCursor == "" {
		t.Fatalf("preference first page = %+v, %v; want cursor", page, err)
	}
	preferenceScopeBefore := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, preferenceFilter)
	noPreferenceScopeBefore := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, CatalogFilter{})
	if _, err := preferenceRepository.ApplyPreference(ctx, actorToPreferenceActor(actor), preferences.PreferenceInput{
		AssetID: fixture.ManagedAssetID, ExpectedRevisionID: fixture.ManagedRevisionID, ExpectedGeneration: 1,
		Operation: preferences.Set, Favorite: true, Rating: &ratingFour, IdempotencyKey: "catalog-preference-update-managed-" + suffix,
	}); err != nil {
		t.Fatal(err)
	}
	if after := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, preferenceFilter); after == preferenceScopeBefore {
		t.Fatal("preference projection epoch did not invalidate preference cursor")
	}
	if after := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, CatalogFilter{}); after != noPreferenceScopeBefore {
		t.Fatal("preference mutation changed no-filter date cursor authority")
	}
	if _, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: preferenceFilter, Limit: 1, Cursor: page.NextCursor}); !errors.Is(err, ErrInvalidTimelineQuery) {
		t.Fatalf("stale preference cursor error = %v, want invalid", err)
	}
}

func assertTimelineAssetSet(t *testing.T, page TimelinePage, want []string) {
	t.Helper()
	got := make(map[string]bool, len(page.Items))
	for _, item := range page.Items {
		got[item.AssetID] = true
	}
	if len(got) != len(want) {
		t.Fatalf("timeline assets = %v, want %v", got, want)
	}
	for _, assetID := range want {
		if !got[assetID] {
			t.Fatalf("timeline assets = %v, missing %s", got, assetID)
		}
	}
}

func actorToPreferenceActor(actor tags.Actor) preferences.Actor {
	return preferences.Actor{UserID: actor.UserID, SessionID: actor.SessionID, CSRFHash: actor.CSRFHash, RequestID: actor.RequestID}
}
