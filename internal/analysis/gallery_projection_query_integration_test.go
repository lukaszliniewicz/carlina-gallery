//go:build integration

package analysis

import (
	"encoding/json"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
)

func TestAListFindsTheWordsOfAnAnalysis(t *testing.T) {
	f, _ := galleryProjectionFixture(t, 3)
	galleryPublish(t, f, "query-initial", f.assets, map[Component]json.RawMessage{Caption: jsonBytes(CaptionPayload{Status: "ok", Text: "galleryneedle matching caption"})})
	binding := f.localBinding(t, true)
	f.actor = f.sourceGrant(t, binding)
	assertMatches := func(words string, want int) {
		t.Helper()
		if found := f.photos(t, `{"words":"`+words+`"}`); found != want {
			t.Fatalf("%q finds %d photos, want %d", words, found, want)
		}
	}
	assertMatches("galleryneedle", 3)
	correction := "replacement caption"
	if _, e := f.repo.WriteReview(f.ctx, f.human(), ReviewInput{AssetID: f.assets[0], RevisionID: f.revisions[0], RequestKey: "query-correction", CaptionOverride: &correction}); e != nil {
		t.Fatal(e)
	}
	assertMatches("galleryneedle", 2)
	var person, subject string
	if e := f.pool.QueryRow(f.ctx, `SELECT n.node_id::text,n.parent_node_id::text FROM carlina.taxonomy_states s JOIN carlina.taxonomy_version_nodes n ON n.taxonomy_version_id=s.active_taxonomy_version_id JOIN carlina.taxonomy_stable_nodes stable ON stable.node_id=n.node_id AND stable.library_id=n.library_id WHERE s.library_id=$1::uuid AND stable.node_key='subject.person'`, f.fx.LibraryID).Scan(&person, &subject); e != nil {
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
	assertMatches("textneedle", 3)
	if _, e = f.repo.WriteReview(f.ctx, f.human(), ReviewInput{AssetID: f.assets[0], RevisionID: f.revisions[0], ExpectedGeneration: 1, RequestKey: "query-mask", CaptionOverride: &correction, BlockedNodeIDs: []string{subject}}); e != nil {
		t.Fatal(e)
	}
	assertMatches("textneedle", 2)
	assertMatches("neverproposal", 0)
}
