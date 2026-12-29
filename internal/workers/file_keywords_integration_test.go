//go:build integration

package workers

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photodetails"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/phototags"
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
	photo := f.readAgain(t, f.unseenPhoto(t), photodetails.Details{Keywords: [][]string{{"Places", "Berlin"}, {"Holiday"}}, Rating: new(4)})
	f.readAgain(t, f.unseenPhoto(t), photodetails.Details{Keywords: [][]string{{"places", "berlin"}}, Rating: new(-1)})

	// ids has the keywords by their name.
	ids := map[string]string{}
	rows, _ := f.pool.Query(ctx, `SELECT array_to_string(path, '/'), keyword_id::text FROM carlina.file_keywords WHERE library_id = $1::uuid`, f.LibraryID)
	var path, id string
	if _, err := pgx.ForEachRow(rows, []any{&path, &id}, func() error {
		ids[path] = id
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if all := slices.Sorted(maps.Keys(ids)); !slices.Equal(all, []string{"Holiday", "Places", "Places/Berlin"}) {
		t.Fatalf("keywords = %q", all)
	}
	count := func(name, selection string, want int) {
		t.Helper()
		chosen, err := photolist.ParseSelection(selection)
		if err != nil {
			t.Fatal(err)
		}
		page, err := photolist.New(f.pool).Page(ctx, f.UserID, photolist.Query{Selection: chosen, Limit: 10})
		if err != nil || len(page.Photos) != want {
			t.Errorf("%s finds %d photos, %v, want %d", name, len(page.Photos), err, want)
		}
	}
	berlin, holiday := `{"tag":"`+ids["Places/Berlin"]+`"}`, `{"tag":"`+ids["Holiday"]+`"}`
	placesBelow := `{"tag":"` + ids["Places"] + `","below":true}`
	count("the keyword", berlin, 2)
	count("a general keyword on its own", `{"tag":"`+ids["Places"]+`"}`, 0)
	count("a general keyword", placesBelow, 2)
	count("both keywords", `{"all":[`+holiday+`,`+placesBelow+`]}`, 1)
	count("a word", `{"words":"places"}`, 2)

	fileTags := func() (labels []string) {
		t.Helper()
		details, err := photolist.New(f.pool).Details(ctx, f.UserID, photo.AssetID)
		if err != nil {
			t.Fatal(err)
		}
		for _, tag := range details.Tags {
			labels = append(labels, tag.Name+" from the "+tag.From)
		}
		slices.Sort(labels)
		return labels
	}
	if labels := fileTags(); !slices.Equal(labels, []string{"Berlin from the file", "Holiday from the file"}) {
		t.Errorf("tags of the photo = %q", labels)
	}
	// Somebody removes a keyword. It stays away when the file changes.
	testsupport.Change(t, f.pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.photo_corrections (asset_id, hidden_tags, changed_by) VALUES ($1::uuid, ARRAY[$2::uuid], $3::uuid)`,
			photo.AssetID, ids["Places/Berlin"], f.UserID); err != nil {
			return err
		}
		return phototags.Refresh(ctx, tx, []string{photo.AssetID})
	})
	count("the removed keyword", berlin, 1)
	photo = f.readAgain(t, photo, photodetails.Details{Keywords: [][]string{{"Places", "Berlin"}, {"Places", "Potsdam"}}, Rating: new(5)})
	if labels := fileTags(); !slices.Equal(labels, []string{"Potsdam from the file"}) {
		t.Errorf("tags after the file changed = %q", labels)
	}
	count("a keyword that is gone", holiday, 0)
	testsupport.CheckPhotoTags(t, f.pool)

	stars := `{"rating":{"min":5}}`
	count("five stars in the file", stars, 1)
	photo = f.readAgain(t, photo, photodetails.Details{Rating: new(2)})
	count("five stars in the file that has two now", stars, 0)
	count("two stars in the file", `{"rating":{"min":2}}`, 1)
}
