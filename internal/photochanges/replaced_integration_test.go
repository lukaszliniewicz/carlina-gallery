//go:build integration

package photochanges_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photoplaces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// Somebody edits a file outside the gallery. Everything that people did to the
// photo in the gallery is still there, and still finds it.
func TestWorkOfPeopleStaysWhenTheFileChanges(t *testing.T) {
	f := open(t)
	original := func(letter string) testsupport.Original {
		return testsupport.Original{Name: "photo.jpg", ObjectKey: "originals/" + letter, SHA256: strings.Repeat(letter, 64)}
	}
	photo := f.AddPhoto(t, original("a"))
	descriptions, err := analysis.NewRepository(f.pool)
	if err != nil {
		t.Fatal(err)
	}
	travel := f.query(`SELECT node_id::text FROM carlina.active_tags WHERE label = 'travel'`)
	if _, err := descriptions.WriteReview(t.Context(), analysis.HumanActor(f.owner), analysis.ReviewInput{
		AssetID: photo.AssetID, RevisionID: photo.RevisionID, RequestKey: "landmark", BlockedNodeIDs: []string{travel}, LandmarkOverride: &[]string{"Lighthouse"},
	}); err != nil {
		t.Fatal(err)
	}
	holiday, err := albums.NewRepository(f.pool).Create(t.Context(), albums.Actor{UserID: f.UserID}, albums.New{Name: "Holiday", Library: f.LibraryID})
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{
		`{"add_tags":["travel"]}`, `{"favourite":true}`, `{"rating":4}`, `{"library_favourite":true}`, `{"add_to_album":"` + holiday + `"}`,
		`{"taken":{"at":"1999-08-11T12:35:00","offset":120}}`, `{"location":{"latitude":48.5,"longitude":9.25}}`, `{"caption":"Boats on the lakeshore"}`,
	} {
		f.apply(f.owner, change, photo.AssetID)
	}
	if err := albums.NewRepository(f.pool).Change(t.Context(), albums.Actor{UserID: f.UserID}, holiday, albums.Change{Cover: &photo.AssetID}); err != nil {
		t.Fatal(err)
	}
	isFound := func(when string) {
		t.Helper()
		for _, text := range []string{
			`{"tag":"` + travel + `"}`, `{"words":"travel"}`, `{"words":"lakeshore"}`, `{"words":"lighthouse"}`,
			`{"favourite":"mine"}`, `{"favourite":"library"}`, `{"rating":{"min":4}}`, `{"taken":"1999-08-11"}`, `{"album":"` + holiday + `"}`,
		} {
			selection, err := photolist.ParseSelection(text)
			if err != nil {
				t.Fatal(err)
			}
			page, err := photolist.New(f.pool).Page(t.Context(), f.UserID, photolist.Query{Selection: selection, Limit: 10})
			if err != nil || len(page.Photos) != 1 {
				t.Errorf("%s, %s finds %d photos, %v", when, text, len(page.Photos), err)
			}
		}
	}
	before := f.everything()
	isFound("before")

	f.ReplaceOriginal(t, photo.AssetID, original("b"))
	testsupport.Change(t, f.pool, func(ctx context.Context, tx pgx.Tx) error {
		return photoplaces.Refresh(ctx, tx, []string{photo.AssetID})
	})
	f.sameAs("after the file has changed", before)
	isFound("afterwards")
	testsupport.CheckPhotoTags(t, f.pool)

	// The next change continues the same history.
	for _, change := range []string{`{"add_tags":["Sea"]}`, `{"favourite":false}`, `{"library_favourite":false}`, `{"taken":null}`, `{"location":null}`, `{"caption":null}`} {
		if result := f.apply(f.owner, change, photo.AssetID); result.Changed != 1 {
			t.Errorf("%s: %+v", change, result)
		}
	}
}
