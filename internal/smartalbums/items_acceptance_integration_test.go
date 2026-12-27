//go:build integration

package smartalbums

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// TestSmartAlbumItemsParityAndCursorDomains runs the smart item projection
// against the same catalog executor as ordinary Timeline. It deliberately
// mutates the current static album and user-tag projections after minting a
// cursor: the smart cursor must then be rejected by the exact dynamic
// authority scope, while an unrelated smart head must not invalidate it.
func TestSmartAlbumItemsParityAndCursorDomains(t *testing.T) {
	fixture := openSmartAlbumFixture(t)
	ctx := context.Background()
	store, err := storage.NewLocalStore("smart-items-test", filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	browser, err := catalog.NewBrowserCatalog(fixture.Pool, []storage.ObjectStore{store})
	if err != nil {
		t.Fatal(err)
	}
	smartRepository, err := NewRepositoryWithCatalog(fixture.Pool, browser)
	if err != nil {
		t.Fatal(err)
	}
	firstAsset, firstRevision := insertSmartCatalogAsset(t, ctx, fixture, "photo-alpha.jpg", time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	secondAsset, secondRevision := insertSmartCatalogAsset(t, ctx, fixture, "photo-beta.jpg", time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC))

	staticRepository, err := albums.NewRepository(fixture.Pool)
	if err != nil {
		t.Fatal(err)
	}
	staticActor := albums.Actor{UserID: fixture.Owner.UserID, SessionID: fixture.Owner.SessionID, CSRFHash: fixture.Owner.CSRFHash, RequestID: "smart-items-static"}
	staticAlbum, err := staticRepository.Apply(ctx, staticActor, albums.Input{LibraryID: fixture.Library, Operation: albums.Create, Name: "Current members", IdempotencyKey: "smart-items-static-create"})
	if err != nil {
		t.Fatal(err)
	}
	staticAlbum, err = staticRepository.Apply(ctx, staticActor, albums.Input{AlbumID: staticAlbum.Album.ID, AssetID: firstAsset, RevisionID: firstRevision, ExpectedGeneration: 1, Operation: albums.Add, IdempotencyKey: "smart-items-static-add-first"})
	if err != nil {
		t.Fatal(err)
	}
	staticAlbum, err = staticRepository.Apply(ctx, staticActor, albums.Input{AlbumID: staticAlbum.Album.ID, AssetID: secondAsset, RevisionID: secondRevision, ExpectedGeneration: 2, Operation: albums.Add, IdempotencyKey: "smart-items-static-add-second"})
	if err != nil {
		t.Fatal(err)
	}

	created, err := smartRepository.Apply(ctx, fixture.Owner, Input{
		LibraryID: fixture.Library, Operation: Create, Name: "Static current smart",
		Expression: Expression{StaticAlbumID: staticAlbum.Album.ID, Sort: SortCaptureOldest}, IdempotencyKey: "smart-items-create",
	})
	if err != nil {
		t.Fatal(err)
	}
	firstPage, err := smartRepository.Items(ctx, fixture.Owner, created.Album.ID, "", 1)
	if err != nil || len(firstPage.Items) != 1 || firstPage.NextCursor == "" {
		t.Fatalf("smart first page = %+v, %v; want one item and cursor", firstPage, err)
	}
	ordinary, err := browser.Timeline(ctx, fixture.Owner.UserID, catalog.TimelineOptions{LibraryIDs: []string{fixture.Library}, Sort: string(SortCaptureOldest), Filter: catalog.CatalogFilter{AlbumID: staticAlbum.Album.ID}, Limit: 10})
	if err != nil || len(ordinary.Items) != 2 {
		t.Fatalf("ordinary static parity = %+v, %v", ordinary, err)
	}
	if ordinary.Items[0].AssetID != firstPage.Items[0].AssetID {
		t.Fatalf("smart first item=%s ordinary first=%s", firstPage.Items[0].AssetID, ordinary.Items[0].AssetID)
	}
	if _, err := browser.Timeline(ctx, fixture.Owner.UserID, catalog.TimelineOptions{LibraryIDs: []string{fixture.Library}, Sort: string(SortCaptureOldest), Filter: catalog.CatalogFilter{AlbumID: staticAlbum.Album.ID}, Cursor: firstPage.NextCursor, Limit: 1}); !errors.Is(err, catalog.ErrInvalidTimelineQuery) {
		t.Fatalf("smart cursor accepted by ordinary Timeline: %v", err)
	}

	// A mutation of the matching static album generation must invalidate the
	// cursor even though the smart expression itself is unchanged.
	staticAlbum, err = staticRepository.Apply(ctx, staticActor, albums.Input{AlbumID: staticAlbum.Album.ID, AssetID: secondAsset, RevisionID: secondRevision, ExpectedGeneration: 3, Operation: albums.Remove, IdempotencyKey: "smart-items-static-remove-second"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := smartRepository.Items(ctx, fixture.Owner, created.Album.ID, firstPage.NextCursor, 1); !errors.Is(err, ErrCursor) {
		t.Fatalf("cursor after static album generation advance = %v, want ErrCursor", err)
	}

	// An unrelated smart head is not part of the first smart album's cursor
	// scope. The new head remains independently readable.
	other, err := smartRepository.Apply(ctx, fixture.Owner, Input{LibraryID: fixture.Library, Operation: Create, Name: "Other smart", Expression: Expression{FilenameTerms: []string{"beta"}, Sort: SortCaptureOldest}, IdempotencyKey: "smart-items-other-create"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := smartRepository.Items(ctx, fixture.Owner, other.Album.ID, "", 10); err != nil {
		t.Fatalf("unrelated smart head Items = %v", err)
	}
	if _, err := smartRepository.Items(ctx, fixture.Owner, other.Album.ID, firstPage.NextCursor, 1); !errors.Is(err, ErrCursor) {
		t.Fatalf("cursor from another smart head accepted: %v", err)
	}
	if _, err := fixture.Pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.Library, fixture.Owner.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := smartRepository.Items(ctx, fixture.Owner, other.Album.ID, "", 10); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked membership Items error = %v, want ErrNotFound", err)
	}
}

// TestSmartAlbumItemsTagAndCaptureAuthorityRebinding proves that catalog
// selector epochs remain part of the smart item cursor scope. Unresolved wall
// times are also checked through a UTC range: they may be projected as local
// descriptive data but must not match a UTC range or order.
func TestSmartAlbumItemsTagAndCaptureAuthorityRebinding(t *testing.T) {
	fixture := openSmartAlbumFixture(t)
	ctx := context.Background()
	store, err := storage.NewLocalStore("smart-items-dynamic-test", filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	browser, err := catalog.NewBrowserCatalog(fixture.Pool, []storage.ObjectStore{store})
	if err != nil {
		t.Fatal(err)
	}
	smartRepository, err := NewRepositoryWithCatalog(fixture.Pool, browser)
	if err != nil {
		t.Fatal(err)
	}
	firstAsset, firstRevision := insertSmartCatalogAsset(t, ctx, fixture, "tagged-alpha.jpg", time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC))
	secondAsset, secondRevision := insertSmartCatalogAsset(t, ctx, fixture, "tagged-beta.jpg", time.Date(2026, 8, 4, 0, 0, 0, 0, time.UTC))
	unresolvedAsset, unresolvedRevision := insertSmartCatalogAsset(t, ctx, fixture, "20260329-0230.jpg", time.Date(2026, 8, 5, 0, 0, 0, 0, time.UTC))
	if _, err := fixture.Pool.Exec(ctx, `UPDATE carlina.asset_revisions SET captured_at=NULL WHERE revision_id=$1::uuid`, unresolvedRevision); err != nil {
		t.Fatal(err)
	}

	tagRepository, err := tags.NewRepository(fixture.Pool)
	if err != nil {
		t.Fatal(err)
	}
	tagActor := tags.Actor{UserID: fixture.Owner.UserID, SessionID: fixture.Owner.SessionID, CSRFHash: fixture.Owner.CSRFHash, RequestID: "smart-items-tags"}
	taxonomy, err := tagRepository.TaxonomyStatus(ctx, tagActor, fixture.Library)
	if err != nil {
		t.Fatal(err)
	}
	var nodeID string
	for _, node := range taxonomy.Nodes {
		if node.Label == "animal" {
			nodeID = node.ID
			break
		}
	}
	if nodeID == "" {
		t.Fatal("default taxonomy has no animal node")
	}
	for index, asset := range []struct{ id, revision string }{{firstAsset, firstRevision}, {secondAsset, secondRevision}} {
		if _, err := tagRepository.ApplyUserTags(ctx, tagActor, tags.UserTagInput{AssetID: asset.id, RevisionID: asset.revision, ExpectedGeneration: 0, ExpectedTaxonomyGeneration: taxonomy.Generation, Operation: tags.TagSet, NodeIDs: []string{nodeID}, IdempotencyKey: fmt.Sprintf("smart-items-tag-%d", index)}); err != nil {
			t.Fatal(err)
		}
	}
	created, err := smartRepository.Apply(ctx, fixture.Owner, Input{LibraryID: fixture.Library, Operation: Create, Name: "Tagged smart", Expression: Expression{ExactTagNodeIDs: []string{nodeID}, Sort: SortCaptureOldest}, IdempotencyKey: "smart-items-tagged-create"})
	if err != nil {
		t.Fatal(err)
	}
	page, err := smartRepository.Items(ctx, fixture.Owner, created.Album.ID, "", 1)
	if err != nil || len(page.Items) != 1 || page.NextCursor == "" {
		t.Fatalf("tagged smart first page = %+v, %v", page, err)
	}
	if _, err := tagRepository.ApplyUserTags(ctx, tagActor, tags.UserTagInput{AssetID: secondAsset, RevisionID: secondRevision, ExpectedGeneration: 1, ExpectedTaxonomyGeneration: taxonomy.Generation, Operation: tags.TagSet, NodeIDs: nil, IdempotencyKey: "smart-items-tag-clear-second"}); err != nil {
		t.Fatal(err)
	}
	if _, err := smartRepository.Items(ctx, fixture.Owner, created.Album.ID, page.NextCursor, 1); !errors.Is(err, ErrCursor) {
		t.Fatalf("tag cursor after current tag head advance = %v, want ErrCursor", err)
	}

	// An unresolved local wall time must remain descriptive and cannot enter a
	// UTC range. The smart expression's UTC range therefore excludes this row.
	unresolvedLocal := time.Date(2026, 3, 29, 2, 30, 0, 0, time.UTC)
	if _, err := fixture.Pool.Exec(ctx, `INSERT INTO carlina.asset_revision_date_facts(revision_id,asset_id,library_id,source,rule_version,status,confidence,captured_local) VALUES($1::uuid,$2::uuid,$3::uuid,'exif','exif-original-v1','unresolved_local','camera_reported',$4)`, unresolvedRevision, unresolvedAsset, fixture.Library, unresolvedLocal); err != nil {
		t.Fatal(err)
	}
	allItems, err := browser.Timeline(ctx, fixture.Owner.UserID, catalog.TimelineOptions{LibraryIDs: []string{fixture.Library}, CaptureFactProjection: true, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	var unresolvedSeen bool
	for _, item := range allItems.Items {
		if item.AssetID == unresolvedAsset {
			unresolvedSeen = true
			if item.CapturedAt != nil || item.CapturedLocal != unresolvedLocal.Format("2006-01-02T15:04:05") {
				t.Fatalf("unresolved item projection = %+v", item)
			}
		}
	}
	if !unresolvedSeen {
		t.Fatalf("unresolved asset %s was not visible in descriptive Timeline projection", unresolvedAsset)
	}
	after := time.Date(2026, 3, 29, 2, 0, 0, 0, time.UTC)
	before := after.Add(time.Hour)
	localSmart, err := smartRepository.Apply(ctx, fixture.Owner, Input{LibraryID: fixture.Library, Operation: Create, Name: "Unresolved range", Expression: Expression{CaptureAfter: &after, CaptureBefore: &before, Sort: SortCaptureOldest}, IdempotencyKey: "smart-items-unresolved-range"})
	if err != nil {
		t.Fatal(err)
	}
	localPage, err := smartRepository.Items(ctx, fixture.Owner, localSmart.Album.ID, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range localPage.Items {
		if item.AssetID == firstAsset || item.AssetID == unresolvedAsset {
			t.Fatalf("unresolved local wall time entered UTC range: %+v", item)
		}
	}
	if len(localPage.Items) != 0 {
		t.Fatalf("UTC range unexpectedly matched rows with no resolved instant: %+v", localPage.Items)
	}
}

func insertSmartCatalogAsset(t *testing.T, ctx context.Context, fixture smartAlbumFixture, filename string, capturedAt time.Time) (string, string) {
	t.Helper()
	photo, err := testsupport.InsertPhoto(ctx, fixture.Pool, fixture.Library, testsupport.Original{Name: filename})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Pool.Exec(ctx, `UPDATE carlina.asset_revisions SET captured_at=$2 WHERE revision_id=$1::uuid`, photo.RevisionID, capturedAt); err != nil {
		t.Fatal(err)
	}
	return photo.AssetID, photo.RevisionID
}
