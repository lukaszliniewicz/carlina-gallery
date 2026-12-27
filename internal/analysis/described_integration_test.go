//go:build integration

package analysis

import (
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/descriptions"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// Search finds what a model has seen, until a person says something else.
func TestSearchFindsWhatPeopleHaveLeft(t *testing.T) {
	f := newAnalysisFixture(t, 1)
	galleryPublish(t, f, "seen", f.assets, map[Component]json.RawMessage{
		Caption: jsonBytes(CaptionPayload{Status: "ok", Text: "A quiet harbour"}),
		OCR:     jsonBytes(OCRPayload{Status: "ok", Assessment: "readable", Text: "Fish\n  market", Languages: []string{"en"}}),
		Landmarks: jsonBytes(LandmarkPayload{Status: "ok", Candidates: []Landmark{
			{Name: "Old Lighthouse", Context: "direct"}, {Name: "New Bridge", Context: "direct"}}}),
	})
	generation := int64(0)
	correct := func(change ReviewInput) {
		t.Helper()
		change.AssetID, change.RevisionID, change.RequestKey, change.ExpectedGeneration = f.assets[0], f.revisions[0], "correction-"+string(rune('a'+generation)), generation
		if _, err := f.repo.WriteReview(f.ctx, f.human(), change); err != nil {
			t.Fatal(err)
		}
		generation++
	}
	finds := func(words string, want bool) {
		t.Helper()
		text, _ := json.Marshal(map[string]string{"words": words})
		selection, err := photolist.ParseSelection(string(text))
		if err != nil {
			t.Fatal(err)
		}
		page, err := photolist.New(f.pool).Page(f.ctx, f.fx.Actor.UserID, photolist.Query{Selection: selection, Limit: 5})
		if err != nil || (len(page.Photos) == 1) != want {
			t.Errorf("%s: found %d photos, %v", words, len(page.Photos), err)
		}
	}
	for _, words := range []string{"harbour", `"FISH market"`, "lighthouse", "bridge", "quiet market bridge"} {
		finds(words, true)
	}
	boat, nothing := "Our boat", ""
	correct(ReviewInput{CaptionOverride: &boat, BlockedLandmarkNames: []string{"old lighthouse"}})
	finds("harbour", false)
	finds("boat", true)
	finds("lighthouse", false)
	finds("market bridge", true)
	correct(ReviewInput{TextOverride: &nothing, LandmarkOverride: &[]string{}})
	finds("harbour", true)
	finds("market", false)
	finds("bridge", false)
}

// The page of a photo shows the results of the queue like the older ones, and the
// corrections of people on top.
func TestAnalysisHasTheResultsOfTheQueue(t *testing.T) {
	f := newAnalysisFixture(t, 1)
	galleryPublish(t, f, "before", f.assets, map[Component]json.RawMessage{
		Caption:   jsonBytes(CaptionPayload{Status: "ok", Text: "Before"}),
		Landmarks: jsonBytes(LandmarkPayload{Status: "ok", Candidates: []Landmark{{Name: "Before", Context: "direct"}}}),
	})
	var tag string
	if err := f.pool.QueryRow(f.ctx, `SELECT node_id::text FROM carlina.taxonomy_stable_nodes WHERE library_id = $1::uuid AND node_key = 'subject.food'`, f.fx.LibraryID).Scan(&tag); err != nil {
		t.Fatal(err)
	}
	var entry string
	if err := f.pool.QueryRow(f.ctx, `
		INSERT INTO carlina.queue_entries (user_id, name, selection, details, language, instructions, condition, facts, size, live, again, turn)
		VALUES ($1::uuid, 'Everything', '{}', '{caption,tags,text}', 'en', '', '', '{}', 'medium', FALSE, FALSE, 1)
		RETURNING entry_id::text`, f.fx.Actor.UserID).Scan(&entry); err != nil {
		t.Fatal(err)
	}
	result := descriptions.Result{PhotoID: f.assets[0], Version: f.revisions[0], Entry: &entry, Model: "example-large"}
	var results []descriptions.Result
	for detail, text := range map[string]string{descriptions.Tags: "", descriptions.Caption: "Lunch by the sea", descriptions.Text: "Menu\nSoup"} {
		result.Detail, result.Text, result.Tags = detail, text, nil
		if detail == descriptions.Tags {
			result.Tags, result.Proposed = []string{tag}, []string{"Soup"}
		}
		results = append(results, result)
	}
	if err := pgx.BeginFunc(f.ctx, f.pool, func(tx pgx.Tx) error { return descriptions.Store(f.ctx, tx, results) }); err != nil {
		t.Fatal(err)
	}
	testsupport.CheckPhotoTags(t, f.pool)
	correction := "Our menu"
	if _, err := f.repo.WriteReview(f.ctx, f.human(), ReviewInput{AssetID: f.assets[0], RevisionID: f.revisions[0], RequestKey: "correct", TextOverride: &correction}); err != nil {
		t.Fatal(err)
	}
	seen := galleryRead(t, f, 0)
	for component, want := range map[Component]string{
		Tags:      `{"status":"ok","assertions":[{"node_id":"` + tag + `"}]}`,
		Caption:   `{"status":"ok","text":"Lunch by the sea"}`,
		OCR:       `{"status":"ok","assessment":"readable","text":"Our menu","languages":[],"truncated":false}`,
		Landmarks: `{"status":"ok","candidates":[{"name":"Before","context":"direct"}]}`,
	} {
		if got := string(seen.Components[component].Data); got != want {
			t.Errorf("%s: got %s, want %s", component, got, want)
		}
	}
	if len(seen.Tags) != 1 || seen.Tags[0].NodeID != tag || seen.Tags[0].Source != "model" {
		t.Errorf("tags %+v", seen.Tags)
	}
	if seen.Provenance[Caption].Model != "example-large" || seen.Provenance[Caption].PublishedAt.IsZero() || seen.Provenance[Landmarks].Model != "synthetic-v1" {
		t.Errorf("provenance %+v", seen.Provenance)
	}
}
