//go:build integration

package analysis

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
)

func TestGalleryAnalysisTagFiltersAgainstPostgreSQL(t *testing.T) {
	f, _ := galleryProjectionFixture(t, 3)
	nodes := map[string]string{}
	for _, key := range []string{"subject.plant", "subject", "subject.animal", "media.photograph", "media.painting", "media"} {
		var id string
		if err := f.pool.QueryRow(f.ctx, `SELECT node_id::text FROM carlina.taxonomy_stable_nodes WHERE library_id=$1::uuid AND node_key=$2`, f.fx.LibraryID, key).Scan(&id); err != nil {
			t.Fatal(err)
		}
		nodes[key] = id
	}
	payload := map[Component]json.RawMessage{Tags: jsonBytes(TagPayload{Status: "ok", Assertions: []TagAssertion{{NodeID: nodes["subject.plant"]}, {NodeID: nodes["media.photograph"]}}}), Caption: jsonBytes(CaptionPayload{Status: "ok", Text: "literal100%_done 日本語"})}
	galleryPublish(t, f, "ai-filters-initial", f.assets, payload)
	binding := f.localBinding(t, true)
	f.actor = f.sourceGrant(t, binding)
	store, err := storage.NewLocalStore("analysis-tag-filter-fixture", filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	browser, err := catalog.NewBrowserCatalogWithOptions(f.pool, []storage.ObjectStore{store}, catalog.BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	plant := catalog.CatalogFilter{AnalysisTagNodeIDs: []string{nodes["subject.plant"]}}
	assertMatches := func(filter catalog.CatalogFilter, want int) {
		t.Helper()
		page, err := browser.Timeline(f.ctx, f.fx.Actor.UserID, catalog.TimelineOptions{LibraryIDs: []string{f.fx.LibraryID}, Filter: filter, Limit: 10})
		if err != nil || len(page.Items) != want {
			t.Fatalf("AI timeline want%d got%d err=%v", want, len(page.Items), err)
		}
		root, err := browser.Folders(f.ctx, f.fx.Actor.UserID, catalog.FolderOptions{LibraryIDs: []string{f.fx.LibraryID}, Filter: filter, Limit: 10})
		var count int64
		for _, source := range root.Sources {
			count += source.PhotoCount
		}
		if err != nil || count != int64(want) {
			t.Fatalf("AI folder count want%d got%d err=%v", want, count, err)
		}
		folder, err := browser.Folders(f.ctx, f.fx.Actor.UserID, catalog.FolderOptions{LibraryIDs: []string{f.fx.LibraryID}, SourceID: binding, Path: "/", Filter: filter, Limit: 10})
		if err != nil || len(folder.Entries) != want {
			t.Fatalf("AI subfolder presence want%d got%d err=%v", want, len(folder.Entries), err)
		}
	}
	fence := func(label string, mutate func()) {
		t.Helper()
		timelineOptions := catalog.TimelineOptions{LibraryIDs: []string{f.fx.LibraryID}, Filter: plant, Limit: 1}
		folderOptions := catalog.FolderOptions{LibraryIDs: []string{f.fx.LibraryID}, SourceID: binding, Path: "/", Filter: plant, Limit: 1}
		page, err := browser.Timeline(f.ctx, f.fx.Actor.UserID, timelineOptions)
		if err != nil || page.NextCursor == "" {
			t.Fatalf("%s timeline cursor=%v", label, err)
		}
		folder, err := browser.Folders(f.ctx, f.fx.Actor.UserID, folderOptions)
		if err != nil || folder.NextCursor == "" {
			t.Fatalf("%s folder cursor=%v", label, err)
		}
		mutate()
		timelineOptions.Cursor = page.NextCursor
		if _, err := browser.Timeline(f.ctx, f.fx.Actor.UserID, timelineOptions); !errors.Is(err, catalog.ErrInvalidTimelineQuery) {
			t.Fatalf("%s timeline fence=%v", label, err)
		}
		folderOptions.Cursor = folder.NextCursor
		if _, err := browser.Folders(f.ctx, f.fx.Actor.UserID, folderOptions); !errors.Is(err, catalog.ErrInvalidFolderQuery) {
			t.Fatalf("%s folder fence=%v", label, err)
		}
	}
	assertMatches(plant, 3)
	assetFolder, err := browser.Folders(f.ctx, f.fx.Actor.UserID, catalog.FolderOptions{LibraryIDs: []string{f.fx.LibraryID}, SourceID: binding, Path: "/" + f.assets[0] + "/", Filter: plant, Limit: 10})
	if err != nil || len(assetFolder.Entries) != 1 || assetFolder.Entries[0].Item == nil || assetFolder.Entries[0].Item.AssetID != f.assets[0] {
		t.Fatalf("analysis-tag asset folder page=%+v err=%v", assetFolder, err)
	}
	assertMatches(catalog.CatalogFilter{AnalysisTagBranchNodeIDs: []string{nodes["subject"]}}, 3)
	assertMatches(catalog.CatalogFilter{AnalysisTagNodeIDs: []string{nodes["subject.plant"], nodes["media.photograph"]}, AnalysisTagBranchNodeIDs: []string{nodes["subject"]}, TextTerms: []string{"100%_done", "日本語"}}, 3)
	assertMatches(catalog.CatalogFilter{AnalysisTagNodeIDs: []string{"00000000-0000-4000-8000-000000000999"}}, 0)
	assertMatches(catalog.CatalogFilter{AnalysisTagBranchNodeIDs: []string{nodes["subject.animal"]}}, 0)
	fence("publication", func() {
		galleryPublish(t, f, "ai-filters-caption", f.assets, map[Component]json.RawMessage{Caption: jsonBytes(CaptionPayload{Status: "ok", Text: "replacement 日本語"})})
	})
	fence("review hide", func() {
		if _, err := f.repo.WriteReview(f.ctx, f.human(), ReviewInput{AssetID: f.assets[0], RevisionID: f.revisions[0], RequestKey: "ai-hide", BlockedNodeIDs: []string{nodes["subject"]}}); err != nil {
			t.Fatal(err)
		}
	})
	assertMatches(plant, 2)
	assetFolder, err = browser.Folders(f.ctx, f.fx.Actor.UserID, catalog.FolderOptions{LibraryIDs: []string{f.fx.LibraryID}, SourceID: binding, Path: "/" + f.assets[0] + "/", Filter: plant, Limit: 10})
	if err != nil || len(assetFolder.Entries) != 0 {
		t.Fatalf("hidden analysis-tag asset folder page=%+v err=%v", assetFolder, err)
	}
	fence("review restore", func() {
		if _, err := f.repo.WriteReview(f.ctx, f.human(), ReviewInput{AssetID: f.assets[0], RevisionID: f.revisions[0], ExpectedGeneration: 1, RequestKey: "ai-restore"}); err != nil {
			t.Fatal(err)
		}
	})
	assertMatches(plant, 3)
	tagRepo, err := tags.NewRepository(f.pool)
	if err != nil {
		t.Fatal(err)
	}
	tagActor := tags.Actor{UserID: f.fx.Actor.UserID, SessionID: f.fx.Actor.SessionID, CSRFHash: f.fx.Actor.CSRFHash, RequestID: "ai-filter-tags"}
	fence("human duplicate", func() {
		if _, err := tagRepo.ApplyUserTags(f.ctx, tagActor, tags.UserTagInput{AssetID: f.assets[0], RevisionID: f.revisions[0], ExpectedTaxonomyGeneration: 1, Operation: tags.TagSet, NodeIDs: []string{nodes["subject.plant"]}, IdempotencyKey: "ai-human-duplicate"}); err != nil {
			t.Fatal(err)
		}
	})
	assertMatches(plant, 2)
	assertMatches(catalog.CatalogFilter{ExactTagNodeIDs: []string{nodes["subject.plant"]}}, 1)
	assertMatches(catalog.CatalogFilter{ExactTagNodeIDs: []string{nodes["subject.plant"]}, AnalysisTagNodeIDs: []string{nodes["subject.plant"]}}, 0)
	// Hiding/restoring model assertions must retain the human duplicate.
	for generation, key := range []string{"ai-human-hide", "ai-human-restore"} {
		blocked := []string{nodes["subject"]}
		if generation == 1 {
			blocked = nil
		}
		if _, err := f.repo.WriteReview(f.ctx, f.human(), ReviewInput{AssetID: f.assets[0], RevisionID: f.revisions[0], ExpectedGeneration: int64(2 + generation), RequestKey: key, BlockedNodeIDs: blocked}); err != nil {
			t.Fatal(err)
		}
		assertMatches(plant, 2)
		if out := galleryRead(t, f, 0); len(out.Tags) != 2 {
			t.Fatal("human duplicate or independent media lost")
		}
	}
	fence("human clear", func() {
		if _, err := tagRepo.ApplyUserTags(f.ctx, tagActor, tags.UserTagInput{AssetID: f.assets[0], RevisionID: f.revisions[0], ExpectedGeneration: 1, ExpectedTaxonomyGeneration: 1, Operation: tags.TagSet, NodeIDs: []string{}, IdempotencyKey: "ai-human-clear"}); err != nil {
			t.Fatal(err)
		}
	})
	assertMatches(plant, 3)
	fence("human media", func() {
		if _, err := tagRepo.ApplyUserTags(f.ctx, tagActor, tags.UserTagInput{AssetID: f.assets[1], RevisionID: f.revisions[1], ExpectedTaxonomyGeneration: 1, Operation: tags.TagSet, NodeIDs: []string{nodes["media.painting"]}, IdempotencyKey: "ai-human-media"}); err != nil {
			t.Fatal(err)
		}
	})
	assertMatches(catalog.CatalogFilter{AnalysisTagNodeIDs: []string{nodes["media.photograph"]}}, 2)
	fence("taxonomy rename", func() {
		if _, err := tagRepo.ApplyTaxonomy(f.ctx, tagActor, tags.TaxonomyInput{LibraryID: f.fx.LibraryID, ExpectedGeneration: 1, Operation: tags.TaxonomyRename, NodeID: nodes["subject.plant"], Label: "Renamed generated plant", IdempotencyKey: "ai-rename"}); err != nil {
			t.Fatal(err)
		}
	})
	assertMatches(catalog.CatalogFilter{AnalysisTagNodeIDs: []string{nodes["subject.plant"]}, TextTerms: []string{"Renamed generated plant"}}, 3)
	fence("taxonomy move", func() {
		if _, err := tagRepo.ApplyTaxonomy(f.ctx, tagActor, tags.TaxonomyInput{LibraryID: f.fx.LibraryID, ExpectedGeneration: 2, Operation: tags.TaxonomyMove, NodeID: nodes["subject.plant"], ParentNodeID: nodes["subject.animal"], IdempotencyKey: "ai-move"}); err != nil {
			t.Fatal(err)
		}
	})
	assertMatches(catalog.CatalogFilter{AnalysisTagBranchNodeIDs: []string{nodes["subject.animal"]}}, 3)
	// Read authority remains current even though projections and selectors persist.
	if _, err := f.pool.Exec(f.ctx, `UPDATE carlina.assets SET current_revision_id=NULL WHERE asset_id=$1::uuid`, f.assets[0]); err != nil {
		t.Fatal(err)
	}
	assertMatches(plant, 2)
	if _, err := f.pool.Exec(f.ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, f.assets[0], f.revisions[0]); err != nil {
		t.Fatal(err)
	}
	assertMatches(plant, 3)
	if _, err := f.pool.Exec(f.ctx, `UPDATE carlina.source_bindings SET runtime_available=false WHERE source_binding_id=$1::uuid`, binding); err != nil {
		t.Fatal(err)
	}
	page, err := browser.Timeline(f.ctx, f.fx.Actor.UserID, catalog.TimelineOptions{LibraryIDs: []string{f.fx.LibraryID}, Filter: plant})
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("source denial=%v count%d", err, len(page.Items))
	}
	root, err := browser.Folders(f.ctx, f.fx.Actor.UserID, catalog.FolderOptions{LibraryIDs: []string{f.fx.LibraryID}, Filter: plant})
	if err != nil || len(root.Sources) != 0 {
		t.Fatalf("folder source denial=%v", err)
	}
	if _, err := f.pool.Exec(f.ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp(),membership_revision=membership_revision+1 WHERE user_id=$1::uuid AND library_id=$2::uuid`, f.fx.Actor.UserID, f.fx.LibraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := browser.Timeline(f.ctx, f.fx.Actor.UserID, catalog.TimelineOptions{LibraryIDs: []string{f.fx.LibraryID}, Filter: plant}); !errors.Is(err, catalog.ErrAccessDenied) {
		t.Fatalf("membership denial=%v", err)
	}
	if _, err := browser.Folders(f.ctx, f.fx.Actor.UserID, catalog.FolderOptions{LibraryIDs: []string{f.fx.LibraryID}, Filter: plant}); !errors.Is(err, catalog.ErrAccessDenied) {
		t.Fatalf("folder membership denial=%v", err)
	}
}
