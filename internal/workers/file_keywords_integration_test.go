//go:build integration

package workers

import (
	"fmt"
	"slices"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/librarypreferences"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photodetails"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// readAgain gives a photo a new version of its file and reads it.
func (f *previewFixture) readAgain(t *testing.T, photo testsupport.Photo, details photodetails.Details) testsupport.Photo {
	t.Helper()
	f.worker.inspector = fixedInspector{result: media.Inspection{Version: media.InspectionVersion,
		SourceWidth: 3, SourceHeight: 2, Width: 3, Height: 2, Orientation: 1, Details: details}}
	next := f.ReplaceOriginal(t, photo.AssetID, f.original(t))
	if _, err := f.pool.Exec(t.Context(), `
		WITH unread AS (
			UPDATE carlina.asset_revisions
			SET state = 'pending_metadata', width = NULL, height = NULL, source_width = NULL, source_height = NULL,
				orientation = NULL, inspection_version = NULL, inspected_at = NULL
			WHERE revision_id = $1::uuid RETURNING revision_id, inspection_job_id
		)
		UPDATE carlina.jobs AS job
		SET state = 'queued', finished_at = NULL, priority = 1000, payload = jsonb_build_object('revision_id', unread.revision_id)
		FROM unread WHERE job.job_id = unread.inspection_job_id`, next.RevisionID); err != nil {
		t.Fatal(err)
	}
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	return next
}

func TestKeywordsAndStarsOfAFileStayApartFromThoseOfPeople(t *testing.T) {
	f := newPreviewFixture(t)
	ctx := t.Context()
	person := f.SignIn(t, f.UserID)
	descriptions, err := analysis.NewRepository(f.pool)
	if err != nil {
		t.Fatal(err)
	}
	tagged, err := tags.NewRepository(f.pool)
	if err != nil {
		t.Fatal(err)
	}
	ratings, err := librarypreferences.NewRepository(f.pool)
	if err != nil {
		t.Fatal(err)
	}
	browser, err := catalog.NewBrowserCatalog(f.pool, []storage.ObjectStore{f.store})
	if err != nil {
		t.Fatal(err)
	}
	photo := f.readAgain(t, f.unseenPhoto(t), photodetails.Details{Keywords: [][]string{{"Places", "Berlin"}, {"Holiday"}}, Rating: new(4)})
	f.readAgain(t, f.unseenPhoto(t), photodetails.Details{Keywords: [][]string{{"places", "berlin"}}, Rating: new(-1)})

	// keywords returns the IDs of the keywords that a search finds.
	keywords := func(search string) (paths []string, ids map[string]string) {
		t.Helper()
		page, err := tagged.FileKeywords(ctx, tags.Actor(person), f.LibraryID, search)
		if err != nil || page.More {
			t.Fatalf("keywords = %+v, %v", page, err)
		}
		ids = make(map[string]string)
		for _, keyword := range page.Keywords {
			paths, ids[keyword.Label] = append(paths, fmt.Sprint(keyword.Path)), keyword.NodeID
		}
		return paths, ids
	}
	all, ids := keywords("")
	if want := []string{"[Holiday]", "[Places]", "[Places Berlin]"}; !slices.Equal(all, want) {
		t.Fatalf("keywords = %q, want %q", all, want)
	}
	if found, _ := keywords("BERL"); !slices.Equal(found, []string{"[Places Berlin]"}) {
		t.Errorf("search for a keyword = %q", found)
	}
	count := func(name string, filter catalog.CatalogFilter, want int) {
		t.Helper()
		page, err := browser.Timeline(ctx, f.UserID, catalog.TimelineOptions{Limit: 10, Filter: filter})
		if err != nil || len(page.Items) != want {
			t.Errorf("%s finds %d photos, %v, want %d", name, len(page.Items), err, want)
		}
	}
	count("the keyword", catalog.CatalogFilter{ExactTagNodeIDs: []string{ids["Berlin"]}}, 2)
	count("a general keyword on its own", catalog.CatalogFilter{ExactTagNodeIDs: []string{ids["Places"]}}, 0)
	count("a general keyword", catalog.CatalogFilter{TagBranchNodeIDs: []string{ids["Places"]}}, 2)
	count("both keywords", catalog.CatalogFilter{ExactTagNodeIDs: []string{ids["Holiday"]}, TagBranchNodeIDs: []string{ids["Places"]}}, 1)
	count("a word", catalog.CatalogFilter{TextTerms: []string{"places"}}, 2)
	expression := catalog.CatalogExpression{Version: catalog.CatalogExpressionVersion, Root: catalog.CatalogExpressionRoot{AnyOf: []catalog.CatalogExpressionClause{
		{TagBranchIDs: []string{ids["Places"]}, TagIDs: []string{ids["Holiday"]}}, {FilenameTerms: []string{"no such name"}}}}}
	page, err := browser.Timeline(ctx, f.UserID, catalog.TimelineOptions{Limit: 10, Expression: &expression})
	if err != nil || len(page.Items) != 1 {
		t.Errorf("the expression finds %d photos, %v", len(page.Items), err)
	}

	fileTags := func() (labels []string, blocked int) {
		t.Helper()
		details, err := descriptions.AssetAnalysis(ctx, analysis.HumanActor(person), analysis.ReviewTarget{AssetID: photo.AssetID, RevisionID: photo.RevisionID})
		if err != nil {
			t.Fatal(err)
		}
		for _, tag := range details.Tags {
			if tag.Source == "file" {
				labels = append(labels, fmt.Sprint(tag.Path))
			}
		}
		slices.Sort(labels)
		return labels, len(details.BlockedTags)
	}
	if labels, _ := fileTags(); !slices.Equal(labels, []string{"[Holiday]", "[Places Berlin]"}) {
		t.Errorf("tags of the photo = %q", labels)
	}
	// Somebody removes a keyword. It stays away when the file changes.
	if _, err := descriptions.WriteReview(ctx, analysis.HumanActor(person), analysis.ReviewInput{
		AssetID: photo.AssetID, RevisionID: photo.RevisionID, RequestKey: "remove", BlockedNodeIDs: []string{ids["Berlin"]},
	}); err != nil {
		t.Fatal(err)
	}
	count("the removed keyword", catalog.CatalogFilter{ExactTagNodeIDs: []string{ids["Berlin"]}}, 1)
	photo = f.readAgain(t, photo, photodetails.Details{Keywords: [][]string{{"Places", "Berlin"}, {"Places", "Potsdam"}}, Rating: new(5)})
	if labels, blocked := fileTags(); !slices.Equal(labels, []string{"[Places Potsdam]"}) || blocked != 1 {
		t.Errorf("tags after the file changed = %q and %d removed", labels, blocked)
	}
	count("a keyword that is gone", catalog.CatalogFilter{ExactTagNodeIDs: []string{ids["Holiday"]}}, 0)
	if status, err := tagged.UserTagStatus(ctx, tags.Actor(person), photo.AssetID); err != nil || status.Generation != 0 || len(status.Tags) != 0 {
		t.Errorf("tags of people = %+v, %v", status, err)
	}

	testsupport.CheckPhotoTags(t, f.pool)

	// The stars of the file count until a person rates the photo.
	generation := int64(0)
	rate := func(operation librarypreferences.Operation, favourite bool, rating *int) {
		t.Helper()
		status, err := ratings.ApplyPreference(ctx, librarypreferences.Actor(person), librarypreferences.PreferenceInput{
			AssetID: photo.AssetID, ExpectedRevisionID: photo.RevisionID, ExpectedGeneration: generation, Operation: operation,
			Favorite: favourite, Rating: rating, IdempotencyKey: fmt.Sprint("rating-", generation),
		})
		if err != nil {
			t.Fatal(err)
		}
		generation = status.Generation
	}
	fromFile := func(want int) {
		t.Helper()
		status, err := ratings.PreferenceStatus(ctx, librarypreferences.Actor(person), photo.AssetID)
		got := 0
		if status.FileRating != nil {
			got = *status.FileRating
		}
		if err != nil || got != want {
			t.Errorf("stars of the file = %d, %v, want %d", got, err, want)
		}
	}
	fromFile(5)
	count("five stars in the file", catalog.CatalogFilter{LibraryRatingMin: 5}, 1)
	count("a favourite with stars", catalog.CatalogFilter{LibraryRatingMin: 5, LibraryFavorite: true}, 0)
	rate(librarypreferences.Set, true, nil)
	fromFile(5)
	count("a favourite with stars", catalog.CatalogFilter{LibraryRatingMin: 5, LibraryFavorite: true}, 1)
	rate(librarypreferences.Set, true, new(2))
	fromFile(0)
	count("five stars after a person gave two", catalog.CatalogFilter{LibraryRatingMin: 3}, 0)
	count("two stars from a person", catalog.CatalogFilter{LibraryRatingMin: 2}, 1)
	photo = f.readAgain(t, photo, photodetails.Details{Rating: new(5)})
	fromFile(0)
	rate(librarypreferences.Clear, false, nil)
	fromFile(0)
	count("stars after a person took them away", catalog.CatalogFilter{LibraryRatingMin: 1}, 0)
}
