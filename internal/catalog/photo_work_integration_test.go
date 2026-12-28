//go:build integration

package catalog_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
	"github.com/lukaszliniewicz/carlina-gallery/internal/capturedate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/librarypreferences"
	"github.com/lukaszliniewicz/carlina-gallery/internal/locationauthority"
	"github.com/lukaszliniewicz/carlina-gallery/internal/preferences"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// must is for calls that have to work.
func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

// Somebody edits a file outside the gallery. Everything that people did to the
// photo in the gallery is still there, and still finds it.
func TestWorkOfPeopleStaysWhenTheFileChanges(t *testing.T) {
	ctx := t.Context()
	pool := must(database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second}))
	t.Cleanup(pool.Close)
	gallery := testsupport.NewGallery(t, pool, "photo-work")
	person := gallery.SignIn(t, gallery.UserID)
	original := func(letter string) testsupport.Original {
		return testsupport.Original{ObjectKey: "originals/" + letter, SHA256: strings.Repeat(letter, 64), Bytes: 1, Width: 3, Height: 2}
	}
	photo := gallery.AddPhoto(t, original("a"))

	tagged := must(tags.NewRepository(pool))
	own := must(preferences.NewRepository(pool))
	shared := must(librarypreferences.NewRepository(pool))
	album := must(albums.NewRepository(pool))
	dates := must(capturedate.NewRepository(pool))
	locations := must(locationauthority.NewRepository(pool))
	descriptions := must(analysis.NewRepository(pool))
	store := must(storage.NewLocalStore("photo-work", t.TempDir()))
	browser := must(catalog.NewBrowserCatalog(pool, []storage.ObjectStore{store}))

	taxonomy := must(tagged.TaxonomyStatus(ctx, tags.Actor(person), gallery.LibraryID))
	var travel string
	for _, node := range taxonomy.Nodes {
		if node.Label == "travel" {
			travel = node.ID
		}
	}
	must(tagged.ApplyUserTags(ctx, tags.Actor(person), tags.UserTagInput{
		AssetID: photo.AssetID, RevisionID: photo.RevisionID, ExpectedTaxonomyGeneration: taxonomy.Generation,
		Operation: tags.TagSet, NodeIDs: []string{travel}, IdempotencyKey: "tags"}))
	four, five := 4, 5
	must(own.ApplyPreference(ctx, preferences.Actor(person), preferences.PreferenceInput{
		AssetID: photo.AssetID, ExpectedRevisionID: photo.RevisionID, Operation: preferences.Set, Favorite: true, Rating: &four, IdempotencyKey: "own"}))
	must(shared.ApplyPreference(ctx, librarypreferences.Actor(person), librarypreferences.PreferenceInput{
		AssetID: photo.AssetID, ExpectedRevisionID: photo.RevisionID, Operation: librarypreferences.Set, Rating: &five, IdempotencyKey: "shared"}))
	created := must(album.Apply(ctx, albums.Actor(person), albums.Input{
		LibraryID: gallery.LibraryID, Operation: albums.Create, Name: "Holiday", IdempotencyKey: "create"}))
	inAlbum := func(input albums.Input) {
		t.Helper()
		input.AlbumID, input.AssetID, input.RevisionID = created.Album.ID, photo.AssetID, photo.RevisionID
		input.ExpectedGeneration, input.IdempotencyKey = created.Album.Generation, string(input.Operation)
		created = must(album.Apply(ctx, albums.Actor(person), input))
	}
	inAlbum(albums.Input{Operation: albums.Add})
	inAlbum(albums.Input{Operation: albums.SetCaption, Caption: "The lake"})
	inAlbum(albums.Input{Operation: albums.SetCover})
	must(dates.Apply(ctx, capturedate.Actor(person), capturedate.Input{
		AssetID: photo.AssetID, RevisionID: photo.RevisionID, Operation: capturedate.OperationSet,
		CapturedLocal: "1999-08-11T12:35:00", OffsetMinutes: 120, IdempotencyKey: "date"}))
	latitude, longitude := 48.5, 9.25
	must(locations.Apply(ctx, locationauthority.Actor(person), locationauthority.Input{
		AssetID: photo.AssetID, RevisionID: photo.RevisionID, Operation: locationauthority.OperationSet,
		Latitude: &latitude, Longitude: &longitude, ReleasePolicy: "exact", IdempotencyKey: "place"}))
	caption, names := "Boats on the lakeshore", []string{"Lighthouse"}
	must(descriptions.WriteReview(ctx, analysis.HumanActor(person), analysis.ReviewInput{
		AssetID: photo.AssetID, RevisionID: photo.RevisionID, RequestKey: "description",
		BlockedNodeIDs: []string{travel}, CaptionOverride: &caption, LandmarkOverride: &names}))

	type work struct {
		Tags               []string
		TagHistory         int
		Own, Shared        int
		Favourite          bool
		Caption, Cover     string
		Date               string
		Latitude           float64
		Description        string
		Landmark           string
		Blocked            []string
		ReviewedGeneration int64
	}
	read := func() (found work) {
		t.Helper()
		status := must(tagged.UserTagStatus(ctx, tags.Actor(person), photo.AssetID))
		for _, tag := range status.Tags {
			found.Tags = append(found.Tags, tag.Label)
		}
		found.TagHistory = len(status.History)
		mine := must(own.PreferenceStatus(ctx, preferences.Actor(person), photo.AssetID))
		ours := must(shared.PreferenceStatus(ctx, librarypreferences.Actor(person), photo.AssetID))
		if mine.Rating != nil && ours.Rating != nil {
			found.Own, found.Shared, found.Favourite = *mine.Rating, *ours.Rating, mine.Favorite
		}
		written := must(album.CaptionStatus(ctx, albums.Actor(person), created.Album.ID, photo.AssetID))
		if written.Caption != nil {
			found.Caption = *written.Caption
		}
		if cover := must(album.StatusWithCover(ctx, albums.Actor(person), created.Album.ID)).Album.CoverAssetID; cover == photo.AssetID {
			found.Cover = "this photo"
		}
		if date := must(dates.Status(ctx, capturedate.Actor(person), photo.AssetID)).Active; date != nil && date.CapturedLocal != nil {
			found.Date = *date.CapturedLocal
		}
		if place := must(locations.Status(ctx, locationauthority.Actor(person), photo.AssetID)); place.Manual != nil {
			found.Latitude = place.Manual.Latitude
		}
		description := must(descriptions.AssetAnalysis(ctx, analysis.HumanActor(person),
			analysis.ReviewTarget{AssetID: photo.AssetID, RevisionID: photo.RevisionID}))
		var text analysis.CaptionPayload
		var seen analysis.LandmarkPayload
		if err := errors.Join(json.Unmarshal(description.Components[analysis.Caption].Data, &text),
			json.Unmarshal(description.Components[analysis.Landmarks].Data, &seen)); err != nil || len(seen.Candidates) != 1 {
			t.Fatalf("description = %+v, %v", description.Components, err)
		}
		found.Description, found.Landmark = text.Text, seen.Candidates[0].Name
		found.ReviewedGeneration = description.Review.Generation
		for _, tag := range description.BlockedTags {
			found.Blocked = append(found.Blocked, tag.Label)
		}
		for name, filter := range map[string]catalog.CatalogFilter{
			"tag": {ExactTagNodeIDs: []string{travel}}, "tag branch": {TagBranchNodeIDs: []string{travel}},
			"name of a tag": {TextTerms: []string{"travel"}}, "description": {TextTerms: []string{"lakeshore"}},
			"landmark": {TextTerms: []string{"lighthouse"}}, "favourite": {Favorite: true}, "rating": {LibraryRatingMin: 5},
		} {
			page := must(browser.Timeline(ctx, person.UserID, catalog.TimelineOptions{Limit: 10, Filter: filter}))
			if len(page.Items) != 1 {
				t.Errorf("the photo is not found by its %s", name)
			}
		}
		return found
	}
	before := read()
	photo = gallery.ReplaceOriginal(t, photo.AssetID, original("b"))
	if after := read(); !reflect.DeepEqual(after, before) {
		t.Errorf("after the file changed:\n%+v\nbefore:\n%+v", after, before)
	}
	testsupport.CheckPhotoTags(t, pool)
	// The next change continues the same history.
	must(tagged.ApplyUserTags(ctx, tags.Actor(person), tags.UserTagInput{
		AssetID: photo.AssetID, RevisionID: photo.RevisionID, ExpectedGeneration: 1, ExpectedTaxonomyGeneration: taxonomy.Generation,
		Operation: tags.TagSet, IdempotencyKey: "no tags"}))
	must(descriptions.WriteReview(ctx, analysis.HumanActor(person), analysis.ReviewInput{
		AssetID: photo.AssetID, RevisionID: photo.RevisionID, ExpectedGeneration: 1, RequestKey: "another-description",
		BlockedNodeIDs: []string{}, CaptionOverride: &caption}))
}
