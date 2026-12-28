//go:build integration

package photochanges_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/descriptions"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// Search finds what a model has seen until a person says something else, and what
// people have written as they wrote it. Nobody asks a model again for that.
func TestWhatPeopleSayTakesThePlaceOfAModel(t *testing.T) {
	f := open(t)
	photo := f.AddPhoto(t, testsupport.Original{Name: "a.jpg"})
	sees := func(texts map[string]string) {
		t.Helper()
		var results []descriptions.Result
		for detail, text := range texts {
			results = append(results, descriptions.Result{PhotoID: photo.AssetID, Version: photo.RevisionID, Model: "example", Detail: detail, Text: text})
		}
		testsupport.Change(t, f.pool, func(ctx context.Context, tx pgx.Tx) error { return descriptions.Store(ctx, tx, results) })
	}
	finds := func(when string, want bool, all ...string) {
		t.Helper()
		for _, words := range all {
			text, _ := json.Marshal(map[string]string{"words": words})
			selection, err := photolist.ParseSelection(string(text))
			if err != nil {
				t.Fatal(err)
			}
			page, err := photolist.New(f.pool).Page(t.Context(), f.UserID, photolist.Query{Selection: selection, Limit: 5})
			if err != nil || (len(page.Photos) == 1) != want {
				t.Errorf("%s, %s finds %d photos, %v", when, words, len(page.Photos), err)
			}
		}
	}
	corrected := func(want string) {
		t.Helper()
		if got := f.query(`SELECT COALESCE(string_agg(detail, ' ' ORDER BY detail), '') FROM carlina.known_details
			WHERE asset_id = $1::uuid AND revision_id = (SELECT current_revision_id FROM carlina.assets WHERE asset_id = $1::uuid) AND made_at = 'infinity'`,
			photo.AssetID); got != want {
			t.Errorf("no model is asked for %q, want %q", got, want)
		}
	}

	f.apply(f.owner, `{"text":"Ahoy, Sailor"}`, photo.AssetID)
	finds("before a model has looked", true, `"ahoy, sailor"`)
	corrected("text")
	f.apply(f.owner, `{"text":null}`, photo.AssetID)
	finds("without the text", false, "sailor")

	sees(map[string]string{descriptions.Caption: "A quiet harbour", descriptions.Text: "Fish\n  market", descriptions.Landmarks: "Old Lighthouse\nNew Bridge"})
	finds("with a model", true, "harbour", `"FISH market"`, "lighthouse", "bridge", "quiet market bridge")
	corrected("")
	f.apply(f.owner, `{"caption":"Our  Boat, cafe`+"\u0301"+`"}`, photo.AssetID)
	f.apply(f.owner, `{"landmarks":["New Bridge"]}`, photo.AssetID)
	finds("with corrections", true, "boat", `"our boat, café"`, "market bridge")
	finds("with corrections", false, "harbour", "lighthouse")
	f.apply(f.owner, `{"text":""}`, photo.AssetID)
	f.apply(f.owner, `{"landmarks":[]}`, photo.AssetID)
	finds("with nothing in it", false, "market", "bridge")
	corrected("caption landmarks text")

	// Neither another answer nor another version of the file changes that.
	sees(map[string]string{descriptions.Caption: "A wide beach", descriptions.Landmarks: "Pier"})
	finds("after another answer", false, "beach", "pier")
	photo = f.ReplaceOriginal(t, photo.AssetID, testsupport.Original{Name: "a.jpg", ObjectKey: "originals/b", SHA256: strings.Repeat("b", 64)})
	sees(map[string]string{descriptions.Caption: "A steep mountain", descriptions.Text: "Hut"})
	finds("in another version", false, "mountain", "hut")
	finds("in another version", true, "boat")
	corrected("caption landmarks text")

	for _, change := range []string{`{"caption":null}`, `{"text":null}`} {
		f.apply(f.owner, change, photo.AssetID)
	}
	finds("without corrections", true, "mountain", "hut")
	corrected("landmarks")
}
