//go:build integration

package analysis

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// The lists read one table of tags. Whatever happens to a photo, the table says
// what its sources say.
func TestPhotoTagsFollowEveryChange(t *testing.T) {
	f := newAnalysisFixture(t, 1)
	tagged, err := tags.NewRepository(f.pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := tags.Actor{UserID: f.fx.Actor.UserID, SessionID: f.fx.Actor.SessionID, CSRFHash: f.fx.Actor.CSRFHash, RequestID: "photo-tags"}
	node := func(key string) (id string) {
		t.Helper()
		if err := f.pool.QueryRow(f.ctx, `SELECT node_id::text FROM carlina.taxonomy_stable_nodes WHERE library_id = $1::uuid AND node_key = $2`,
			f.fx.LibraryID, key).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	subject, food, animal, plant := node("subject"), node("subject.food"), node("subject.animal"), node("subject.plant")
	photograph, painting := node("media.photograph"), node("media.painting")
	photo := ReviewTarget{AssetID: f.assets[0], RevisionID: f.revisions[0]}
	assertTags := func(want map[string]string) {
		t.Helper()
		testsupport.CheckPhotoTags(t, f.pool)
		got := make(map[string]string)
		rows, err := f.pool.Query(f.ctx, `SELECT tag_id::text, origin FROM carlina.photo_tags WHERE asset_id = $1::uuid`, photo.AssetID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, origin string
			if err := rows.Scan(&id, &origin); err != nil {
				t.Fatal(err)
			}
			got[id] = origin
		}
		if len(got) != len(want) {
			t.Fatalf("tags = %v, want %v", got, want)
		}
		for id, origin := range want {
			if got[id] != origin {
				t.Fatalf("tags = %v, want %v", got, want)
			}
		}
	}
	generation := int64(0)
	tag := func(taxonomy int64, ids ...string) error {
		_, err := tagged.ApplyUserTags(f.ctx, actor, tags.UserTagInput{
			AssetID: photo.AssetID, RevisionID: photo.RevisionID, ExpectedGeneration: generation, ExpectedTaxonomyGeneration: taxonomy,
			Operation: tags.TagSet, NodeIDs: ids, IdempotencyKey: "tags-" + string(rune('a'+generation)),
		})
		generation++
		return err
	}
	describe := func(key string, ids ...string) error {
		run, err := f.repo.CreateRun(f.ctx, f.actor, CreateRunInput{RequestKey: key, AssetIDs: f.assets, Model: "synthetic-v1", Components: []Component{Tags}})
		if err != nil {
			return err
		}
		batch, err := f.repo.Claim(f.ctx, f.actor, ClaimInput{RunID: run.ID, RequestKey: key + "-claim", WorkerID: "photo-tags"})
		if err != nil {
			return err
		}
		payload := TagPayload{Status: "ok"}
		for _, id := range ids {
			payload.Assertions = append(payload.Assertions, TagAssertion{NodeID: id})
		}
		input := submissionFor(batch, key+"-submit", "")
		input.Items[0].Components = map[Component]json.RawMessage{Tags: jsonBytes(payload)}
		_, err = f.repo.Submit(f.ctx, f.actor, input)
		return err
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	must(tag(1, food))
	assertTags(map[string]string{food: "person"})
	must(describe("first", food, animal, photograph))
	assertTags(map[string]string{food: "person", animal: "ai", photograph: "ai"})
	must(tag(1, painting))
	assertTags(map[string]string{food: "ai", animal: "ai", painting: "person"})
	review := ReviewInput{AssetID: photo.AssetID, RevisionID: photo.RevisionID, RequestKey: "hide", BlockedNodeIDs: []string{animal}}
	_, err = f.repo.WriteReview(f.ctx, f.human(), review)
	must(err)
	assertTags(map[string]string{food: "ai", painting: "person"})

	// Whoever hides a tag hides what is below it, also after the tag has moved.
	review.RequestKey, review.ExpectedGeneration, review.BlockedNodeIDs = "hide-branch", 1, []string{subject}
	_, err = f.repo.WriteReview(f.ctx, f.human(), review)
	must(err)
	assertTags(map[string]string{painting: "person"})
	scene := node("scene")
	_, err = tagged.ApplyTaxonomy(f.ctx, actor, tags.TaxonomyInput{LibraryID: f.fx.LibraryID, ExpectedGeneration: 1,
		Operation: tags.TaxonomyMove, NodeID: animal, ParentNodeID: scene, IdempotencyKey: "move"})
	must(err)
	assertTags(map[string]string{painting: "person", animal: "ai"})
	review.RequestKey, review.ExpectedGeneration, review.BlockedNodeIDs = "hide-nothing", 2, []string{}
	_, err = f.repo.WriteReview(f.ctx, f.human(), review)
	must(err)
	must(tag(2, plant))
	assertTags(map[string]string{food: "ai", animal: "ai", photograph: "ai", plant: "person"})

	// A person takes a tag away while an AI service gives the photo the same one.
	holder, err := f.pool.Begin(f.ctx)
	must(err)
	defer holder.Rollback(f.ctx) //nolint:errcheck
	_, err = holder.Exec(f.ctx, `SELECT FROM carlina.library_analysis_projection_epochs FOR UPDATE`)
	must(err)
	waiting := func(want int) {
		t.Helper()
		for range 200 {
			var count int
			must(f.pool.QueryRow(f.ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&count))
			if count == want {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("there are never %d writers waiting", want)
	}
	described, untagged := make(chan error, 1), make(chan error, 1)
	go func() { described <- describe("second", plant) }()
	waiting(1)
	go func() { untagged <- tag(2) }()
	waiting(2)
	must(holder.Commit(f.ctx))
	must(<-described)
	must(<-untagged)
	assertTags(map[string]string{plant: "ai"})
}
