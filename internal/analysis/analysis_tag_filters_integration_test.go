//go:build integration

package analysis

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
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
	ai := func(key string) string { return fmt.Sprintf(`{"tag":%q,"from":"ai"}`, nodes[key]) }
	aiBelow := func(key string) string { return fmt.Sprintf(`{"tag":%q,"from":"ai","below":true}`, nodes[key]) }
	people := fmt.Sprintf(`{"tag":%q,"from":"people"}`, nodes["subject.plant"])
	plant := ai("subject.plant")
	assertMatches := func(selection string, want int) {
		t.Helper()
		if found := f.photos(t, selection); found != want {
			t.Fatalf("%s finds %d photos, want %d", selection, found, want)
		}
	}
	assertMatches(plant, 3)
	assertMatches(aiBelow("subject"), 3)
	assertMatches(`{"all":[`+plant+`,`+ai("media.photograph")+`,`+aiBelow("subject")+`,{"words":"100%_done 日本語"}]}`, 3)
	assertMatches(`{"tag":"00000000-0000-4000-8000-000000000999","from":"ai"}`, 0)
	assertMatches(aiBelow("subject.animal"), 0)
	galleryPublish(t, f, "ai-filters-caption", f.assets, map[Component]json.RawMessage{Caption: jsonBytes(CaptionPayload{Status: "ok", Text: "replacement 日本語"})})
	if _, err := f.repo.WriteReview(f.ctx, f.human(), ReviewInput{AssetID: f.assets[0], RevisionID: f.revisions[0], RequestKey: "ai-hide", BlockedNodeIDs: []string{nodes["subject"]}}); err != nil {
		t.Fatal(err)
	}
	assertMatches(plant, 2)
	if _, err := f.repo.WriteReview(f.ctx, f.human(), ReviewInput{AssetID: f.assets[0], RevisionID: f.revisions[0], ExpectedGeneration: 1, RequestKey: "ai-restore"}); err != nil {
		t.Fatal(err)
	}
	assertMatches(plant, 3)
	tagRepo, err := tags.NewRepository(f.pool)
	if err != nil {
		t.Fatal(err)
	}
	tagActor := tags.Actor{UserID: f.fx.Actor.UserID, SessionID: f.fx.Actor.SessionID, CSRFHash: f.fx.Actor.CSRFHash, RequestID: "ai-filter-tags"}
	if _, err := tagRepo.ApplyUserTags(f.ctx, tagActor, tags.UserTagInput{AssetID: f.assets[0], RevisionID: f.revisions[0], ExpectedTaxonomyGeneration: 1, Operation: tags.TagSet, NodeIDs: []string{nodes["subject.plant"]}, IdempotencyKey: "ai-human-duplicate"}); err != nil {
		t.Fatal(err)
	}
	assertMatches(plant, 2)
	assertMatches(people, 1)
	assertMatches(`{"all":[`+people+`,`+plant+`]}`, 0)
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
	if _, err := tagRepo.ApplyUserTags(f.ctx, tagActor, tags.UserTagInput{AssetID: f.assets[0], RevisionID: f.revisions[0], ExpectedGeneration: 1, ExpectedTaxonomyGeneration: 1, Operation: tags.TagSet, NodeIDs: []string{}, IdempotencyKey: "ai-human-clear"}); err != nil {
		t.Fatal(err)
	}
	assertMatches(plant, 3)
	if _, err := tagRepo.ApplyUserTags(f.ctx, tagActor, tags.UserTagInput{AssetID: f.assets[1], RevisionID: f.revisions[1], ExpectedTaxonomyGeneration: 1, Operation: tags.TagSet, NodeIDs: []string{nodes["media.painting"]}, IdempotencyKey: "ai-human-media"}); err != nil {
		t.Fatal(err)
	}
	assertMatches(ai("media.photograph"), 2)
	if _, err := tagRepo.ApplyTaxonomy(f.ctx, tagActor, tags.TaxonomyInput{LibraryID: f.fx.LibraryID, ExpectedGeneration: 1, Operation: tags.TaxonomyRename, NodeID: nodes["subject.plant"], Label: "Renamed generated plant", IdempotencyKey: "ai-rename"}); err != nil {
		t.Fatal(err)
	}
	assertMatches(`{"all":[`+plant+`,{"words":"\"Renamed generated plant\""}]}`, 3)
	if _, err := tagRepo.ApplyTaxonomy(f.ctx, tagActor, tags.TaxonomyInput{LibraryID: f.fx.LibraryID, ExpectedGeneration: 2, Operation: tags.TaxonomyMove, NodeID: nodes["subject.plant"], ParentNodeID: nodes["subject.animal"], IdempotencyKey: "ai-move"}); err != nil {
		t.Fatal(err)
	}
	assertMatches(aiBelow("subject.animal"), 3)
	// Read authority remains current even though projections and selectors persist.
	if _, err := f.pool.Exec(f.ctx, `UPDATE carlina.assets SET current_revision_id=NULL WHERE asset_id=$1::uuid`, f.assets[0]); err != nil {
		t.Fatal(err)
	}
	assertMatches(plant, 2)
	if _, err := f.pool.Exec(f.ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, f.assets[0], f.revisions[0]); err != nil {
		t.Fatal(err)
	}
	assertMatches(plant, 3)
	if _, err := f.pool.Exec(f.ctx, `UPDATE carlina.source_bindings SET state='revoked' WHERE source_binding_id=$1::uuid`, binding); err != nil {
		t.Fatal(err)
	}
	assertMatches(plant, 0)
}

// photos counts what a list shows to the person of the fixture. The list of
// photos itself has to be right at that moment, too.
func (f *analysisFixture) photos(t *testing.T, selection string) int {
	t.Helper()
	chosen, err := photolist.ParseSelection(selection)
	if err != nil {
		t.Fatal(err)
	}
	page, err := photolist.New(f.pool).Page(f.ctx, f.fx.Actor.UserID, photolist.Query{Selection: chosen, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	return len(page.Photos)
}
