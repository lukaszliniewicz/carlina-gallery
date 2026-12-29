//go:build integration

package analysis

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/phototags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestGalleryAnalysisTagFiltersAgainstPostgreSQL(t *testing.T) {
	f := newAnalysisFixture(t, 3)
	nodes := map[string]string{}
	for _, key := range []string{"subject.plant", "subject", "subject.animal", "media.photograph", "media.painting", "media"} {
		var id string
		if err := f.pool.QueryRow(f.ctx, `SELECT node_id::text FROM carlina.taxonomy_stable_nodes WHERE library_id=$1::uuid AND node_key=$2`, f.fx.LibraryID, key).Scan(&id); err != nil {
			t.Fatal(err)
		}
		nodes[key] = id
	}
	payload := map[Component]json.RawMessage{Tags: jsonBytes(TagPayload{Status: "ok", Assertions: []TagAssertion{{NodeID: nodes["subject.plant"]}, {NodeID: nodes["media.photograph"]}}}), Caption: jsonBytes(CaptionPayload{Status: "ok", Text: "literal100%_done 日本語"})}
	f.publish(t, "ai-filters-initial", f.assets, payload)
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
	f.publish(t, "ai-filters-caption", f.assets, map[Component]json.RawMessage{Caption: jsonBytes(CaptionPayload{Status: "ok", Text: "replacement 日本語"})})
	f.hide(t, nodes["subject"])
	assertMatches(plant, 2)
	f.hide(t)
	assertMatches(plant, 3)
	tagRepo, err := tags.NewRepository(f.pool)
	if err != nil {
		t.Fatal(err)
	}
	tagActor := tags.Actor{UserID: f.fx.Actor.UserID, SessionID: f.fx.Actor.SessionID, CSRFHash: f.fx.Actor.CSRFHash, RequestID: "ai-filter-tags"}
	if err := testsupport.GiveTags(f.ctx, f.pool, f.fx.Actor.UserID, f.fx.Actor.SessionID, f.assets[0], nodes["subject.plant"]); err != nil {
		t.Fatal(err)
	}
	assertMatches(plant, 2)
	assertMatches(people, 1)
	assertMatches(`{"all":[`+people+`,`+plant+`]}`, 0)
	// A tag of a person stays when that of the model is hidden.
	for _, hidden := range [][]string{{nodes["subject"]}, nil} {
		f.hide(t, hidden...)
		assertMatches(plant, 2)
		assertMatches(people, 1)
		assertMatches(ai("media.photograph"), 3)
	}
	if err := testsupport.GiveTags(f.ctx, f.pool, f.fx.Actor.UserID, f.fx.Actor.SessionID, f.assets[0]); err != nil {
		t.Fatal(err)
	}
	assertMatches(plant, 3)
	if err := testsupport.GiveTags(f.ctx, f.pool, f.fx.Actor.UserID, f.fx.Actor.SessionID, f.assets[1], nodes["media.painting"]); err != nil {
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

// hide is for tags that somebody has removed from the first photo.
func (f *analysisFixture) hide(t *testing.T, ids ...string) {
	t.Helper()
	testsupport.Change(t, f.pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO carlina.photo_corrections (asset_id, hidden_tags, changed_by) VALUES ($1::uuid, COALESCE($2::uuid[], '{}'), $3::uuid)
			ON CONFLICT (asset_id) DO UPDATE SET hidden_tags = excluded.hidden_tags`, f.assets[0], ids, f.fx.Actor.UserID); err != nil {
			return err
		}
		return phototags.Refresh(ctx, tx, f.assets[:1])
	})
}

// publish gives these photos the same results, in a run of their own.
func (f *analysisFixture) publish(t *testing.T, key string, assetIDs []string, payloads map[Component]json.RawMessage) {
	t.Helper()
	components := []Component{}
	for _, c := range componentOrder {
		if _, ok := payloads[c]; ok {
			components = append(components, c)
		}
	}
	run, e := f.repo.CreateRun(f.ctx, f.actor, CreateRunInput{RequestKey: key, AssetIDs: assetIDs, Model: "synthetic-v1", Components: components})
	if e != nil {
		t.Fatal(e)
	}
	for {
		b, e := f.repo.Claim(f.ctx, f.actor, ClaimInput{RunID: run.ID, RequestKey: key + "-claim-" + string(rune('a'+run.Counts.Succeeded)), WorkerID: "fixture"})
		if e != nil {
			t.Fatal(e)
		}
		if len(b.Items) == 0 {
			break
		}
		in := SubmitInput{RunID: run.ID, BatchID: b.ID, BatchToken: b.Token, RequestKey: key + "-submit-" + b.ID, Items: []ItemSubmission{}}
		for _, i := range b.Items {
			in.Items = append(in.Items, ItemSubmission{ItemID: i.ID, LeaseToken: i.LeaseToken, InputSHA256: i.InputSHA256, Components: payloads})
		}
		if _, e = f.repo.Submit(f.ctx, f.actor, in); e != nil {
			t.Fatal(e)
		}
		run, e = f.repo.GetRun(f.ctx, f.actor, run.ID)
		if e != nil {
			t.Fatal(e)
		}
		if run.Counts.Queued+run.Counts.Running == 0 {
			break
		}
	}
}
