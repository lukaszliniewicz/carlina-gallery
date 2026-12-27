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
	"github.com/lukaszliniewicz/carlina-gallery/internal/librarypreferences"
	"github.com/lukaszliniewicz/carlina-gallery/internal/preferences"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestBrowserCatalogLibraryPreferencePredicatesUseCurrentStateAndFenceOnlyTheirCursors(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.library-preference-filter." + suffix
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
	libraryRepository, err := librarypreferences.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	privateRepository, err := preferences.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	ratingFive, ratingFour := 5, 4
	for _, input := range []librarypreferences.PreferenceInput{
		{AssetID: fixture.ManagedAssetID, ExpectedRevisionID: fixture.ManagedRevisionID, ExpectedGeneration: 0, Operation: librarypreferences.Set, Favorite: true, Rating: &ratingFive, IdempotencyKey: "catalog-library-preference-managed-" + suffix},
		{AssetID: fixture.SourceAssetID, ExpectedRevisionID: fixture.SourceRevisionID, ExpectedGeneration: 0, Operation: librarypreferences.Set, Favorite: true, Rating: &ratingFour, IdempotencyKey: "catalog-library-preference-source-" + suffix},
	} {
		if _, err := libraryRepository.ApplyPreference(ctx, libraryPreferenceActor(actor), input); err != nil {
			t.Fatalf("apply library preference for %s: %v", input.AssetID, err)
		}
	}
	if _, err := privateRepository.ApplyPreference(ctx, actorToPreferenceActor(actor), preferences.PreferenceInput{
		AssetID: fixture.ManagedAssetID, ExpectedRevisionID: fixture.ManagedRevisionID, ExpectedGeneration: 0,
		Operation: preferences.Set, Favorite: true, Rating: &ratingFive, IdempotencyKey: "catalog-private-preference-managed-" + suffix,
	}); err != nil {
		t.Fatalf("apply private preference: %v", err)
	}

	for _, test := range []struct {
		name   string
		filter CatalogFilter
		want   []string
	}{
		{name: "library favorite", filter: CatalogFilter{LibraryFavorite: true}, want: []string{fixture.SourceAssetID, fixture.ManagedAssetID}},
		{name: "library rating minimum", filter: CatalogFilter{LibraryRatingMin: 5}, want: []string{fixture.ManagedAssetID}},
		{name: "library combined", filter: CatalogFilter{LibraryFavorite: true, LibraryRatingMin: 5}, want: []string{fixture.ManagedAssetID}},
		{name: "private and library conjunctive", filter: CatalogFilter{Favorite: true, RatingMin: 5, LibraryFavorite: true, LibraryRatingMin: 5}, want: []string{fixture.ManagedAssetID}},
	} {
		t.Run(test.name, func(t *testing.T) {
			page, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: test.filter, Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			assertTimelineAssetSet(t, page, test.want)
		})
	}
	folders, err := browser.Folders(ctx, fixture.UserID, FolderOptions{SourceID: fixture.SourceGrantID, Path: "/", Filter: CatalogFilter{LibraryFavorite: true}, Limit: 10})
	if err != nil || len(folders.Entries) != 1 || folders.Entries[0].Item == nil || folders.Entries[0].Item.AssetID != fixture.SourceAssetID {
		t.Fatalf("library favorite Folders = %+v, %v; want source parity", folders, err)
	}

	libraryFilter := CatalogFilter{LibraryFavorite: true}
	privateFilter := CatalogFilter{Favorite: true}
	combinedFilter := CatalogFilter{Favorite: true, LibraryFavorite: true}
	libraryPage, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: libraryFilter, Limit: 1})
	if err != nil || len(libraryPage.Items) != 1 || libraryPage.NextCursor == "" {
		t.Fatalf("library preference first page = %+v, %v; want cursor", libraryPage, err)
	}
	libraryScopeBefore := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, libraryFilter)
	privateScopeBefore := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, privateFilter)
	combinedScopeBefore := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, combinedFilter)
	if _, err := libraryRepository.ApplyPreference(ctx, libraryPreferenceActor(actor), librarypreferences.PreferenceInput{
		AssetID: fixture.ManagedAssetID, ExpectedRevisionID: fixture.ManagedRevisionID, ExpectedGeneration: 1,
		Operation: librarypreferences.Set, Favorite: true, Rating: &ratingFour, IdempotencyKey: "catalog-library-preference-update-" + suffix,
	}); err != nil {
		t.Fatal(err)
	}
	if after := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, libraryFilter); after == libraryScopeBefore {
		t.Fatal("library preference projection epoch did not invalidate library cursor")
	}
	if after := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, privateFilter); after != privateScopeBefore {
		t.Fatal("library preference mutation changed private-only cursor authority")
	}
	if after := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, combinedFilter); after == combinedScopeBefore {
		t.Fatal("library preference mutation did not invalidate combined cursor authority")
	}
	if _, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Filter: libraryFilter, Limit: 1, Cursor: libraryPage.NextCursor}); !errors.Is(err, ErrInvalidTimelineQuery) {
		t.Fatalf("stale library preference cursor error = %v, want invalid", err)
	}

	libraryScopeAfterLibraryMutation := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, libraryFilter)
	if _, err := privateRepository.ApplyPreference(ctx, actorToPreferenceActor(actor), preferences.PreferenceInput{
		AssetID: fixture.ManagedAssetID, ExpectedRevisionID: fixture.ManagedRevisionID, ExpectedGeneration: 1,
		Operation: preferences.Set, Favorite: true, Rating: &ratingFour, IdempotencyKey: "catalog-private-preference-update-" + suffix,
	}); err != nil {
		t.Fatal(err)
	}
	if after := catalogCursorScopeForTest(t, ctx, pool, fixture.UserID, []string{fixture.LibraryID}, libraryFilter); after != libraryScopeAfterLibraryMutation {
		t.Fatal("private preference mutation changed library-only cursor authority")
	}
}

func libraryPreferenceActor(actor tags.Actor) librarypreferences.Actor {
	return librarypreferences.Actor{UserID: actor.UserID, SessionID: actor.SessionID, CSRFHash: actor.CSRFHash, RequestID: actor.RequestID}
}
