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

func TestGalleryAnalysisProjectionTimelineAndFoldersAgainstPostgreSQL(t *testing.T) {
	f, _ := galleryProjectionFixture(t, 3)
	galleryPublish(t, f, "query-initial", f.assets, map[Component]json.RawMessage{Caption: jsonBytes(CaptionPayload{Status: "ok", Text: "galleryneedle matching caption"})})
	binding := f.localBinding(t, true)
	f.actor = f.sourceGrant(t, binding)
	store, e := storage.NewLocalStore("query-fixture", filepath.Join(t.TempDir(), "objects"))
	if e != nil {
		t.Fatal(e)
	}
	browser, e := catalog.NewBrowserCatalogWithOptions(f.pool, []storage.ObjectStore{store}, catalog.BrowserCatalogOptions{})
	if e != nil {
		t.Fatal(e)
	}
	timelineOptions := catalog.TimelineOptions{LibraryIDs: []string{f.fx.LibraryID}, Filter: catalog.CatalogFilter{TextTerms: []string{"galleryneedle"}}, Limit: 1}
	timeline, e := browser.Timeline(f.ctx, f.fx.Actor.UserID, timelineOptions)
	if e != nil || len(timeline.Items) != 1 || timeline.NextCursor == "" {
		t.Fatalf("metadata timeline page=%+v err=%v", timeline, e)
	}
	folderOptions := catalog.FolderOptions{LibraryIDs: []string{f.fx.LibraryID}, Filter: catalog.CatalogFilter{TextTerms: []string{"galleryneedle"}}, Limit: 1}
	root, e := browser.Folders(f.ctx, f.fx.Actor.UserID, folderOptions)
	if e != nil || len(root.Sources) != 1 || root.Sources[0].PhotoCount != 3 {
		t.Fatalf("metadata folder counts=%+v err=%v", root, e)
	}
	folderOptions.SourceID = root.Sources[0].ID
	folderOptions.Path = "/"
	folder, e := browser.Folders(f.ctx, f.fx.Actor.UserID, folderOptions)
	if e != nil || len(folder.Entries) != 1 || folder.NextCursor == "" {
		t.Fatalf("metadata folder page=%+v err=%v", folder, e)
	}
	correction := "replacement caption"
	if _, e = f.repo.WriteReview(f.ctx, f.human(), ReviewInput{AssetID: f.assets[0], RevisionID: f.revisions[0], RequestKey: "query-correction", CaptionOverride: &correction}); e != nil {
		t.Fatal(e)
	}
	timelineOptions.Cursor = timeline.NextCursor
	if _, e = browser.Timeline(f.ctx, f.fx.Actor.UserID, timelineOptions); !errors.Is(e, catalog.ErrInvalidTimelineQuery) {
		t.Fatalf("stale metadata timeline cursor=%v", e)
	}
	folderOptions.Cursor = folder.NextCursor
	if _, e = browser.Folders(f.ctx, f.fx.Actor.UserID, folderOptions); !errors.Is(e, catalog.ErrInvalidFolderQuery) {
		t.Fatalf("stale metadata folder cursor=%v", e)
	}
	folderOptions.Cursor = ""
	folderOptions.SourceID = ""
	folderOptions.Path = ""
	root, e = browser.Folders(f.ctx, f.fx.Actor.UserID, folderOptions)
	if e != nil || len(root.Sources) != 1 || root.Sources[0].PhotoCount != 2 {
		t.Fatalf("corrected caption folder counts=%+v err=%v", root, e)
	}
	var person, subject string
	if e = f.pool.QueryRow(f.ctx, `SELECT n.node_id::text,n.parent_node_id::text FROM carlina.taxonomy_states s JOIN carlina.taxonomy_version_nodes n ON n.taxonomy_version_id=s.active_taxonomy_version_id JOIN carlina.taxonomy_stable_nodes stable ON stable.node_id=n.node_id AND stable.library_id=n.library_id WHERE s.library_id=$1::uuid AND stable.node_key='subject.person'`, f.fx.LibraryID).Scan(&person, &subject); e != nil {
		t.Fatal(e)
	}
	tagRepo, e := tags.NewRepository(f.pool)
	if e != nil {
		t.Fatal(e)
	}
	// Publish under the eligible original taxonomy, then resolve the retained
	// assertions through its current renamed label without another publication.
	galleryPublish(t, f, "query-tags", f.assets, map[Component]json.RawMessage{Tags: jsonBytes(TagPayload{Status: "ok", Assertions: []TagAssertion{{NodeID: person}}, Proposals: []Proposal{{Label: "neverproposal"}}})})
	if _, e = tagRepo.ApplyTaxonomy(f.ctx, tags.Actor{UserID: f.fx.Actor.UserID, SessionID: f.fx.Actor.SessionID, CSRFHash: f.fx.Actor.CSRFHash, RequestID: "query-rename"}, tags.TaxonomyInput{LibraryID: f.fx.LibraryID, ExpectedGeneration: 1, Operation: tags.TaxonomyRename, NodeID: person, Label: "Generated textneedle", IdempotencyKey: "query-rename"}); e != nil {
		t.Fatal(e)
	}
	timelineOptions.Cursor = ""
	timelineOptions.Limit = 10
	timelineOptions.Filter.TextTerms = []string{"textneedle"}
	timeline, e = browser.Timeline(f.ctx, f.fx.Actor.UserID, timelineOptions)
	if e != nil || len(timeline.Items) != 3 {
		t.Fatalf("generated current label timeline=%+v err=%v", timeline, e)
	}
	folderOptions.Filter.TextTerms = []string{"textneedle"}
	root, e = browser.Folders(f.ctx, f.fx.Actor.UserID, folderOptions)
	if e != nil || len(root.Sources) != 1 || root.Sources[0].PhotoCount != 3 {
		t.Fatalf("generated current label folders=%+v err=%v", root, e)
	}
	if _, e = f.repo.WriteReview(f.ctx, f.human(), ReviewInput{AssetID: f.assets[0], RevisionID: f.revisions[0], ExpectedGeneration: 1, RequestKey: "query-mask", CaptionOverride: &correction, BlockedNodeIDs: []string{subject}}); e != nil {
		t.Fatal(e)
	}
	timeline, e = browser.Timeline(f.ctx, f.fx.Actor.UserID, timelineOptions)
	if e != nil || len(timeline.Items) != 2 {
		t.Fatalf("current model branch mask=%+v err=%v", timeline, e)
	}
	timelineOptions.Filter.TextTerms = []string{"neverproposal"}
	timeline, e = browser.Timeline(f.ctx, f.fx.Actor.UserID, timelineOptions)
	if e != nil || len(timeline.Items) != 0 {
		t.Fatalf("proposal text was searched=%+v err=%v", timeline, e)
	}
}
