//go:build integration

package catalog

import (
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/faces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
)

// The camera knows best, then the name of the file, then the file itself. Only
// that last one needs the time zone of the library.
func TestWhereTheDateOfAPhotoComesFrom(t *testing.T) {
	ctx, pool := openInspectionAuthorityTestDatabase(t)
	clock, offset := time.Date(2024, 7, 1, 23, 30, 0, 125_000_000, time.UTC), int16(120)
	modified := time.Date(2024, 1, 31, 23, 30, 0, 0, time.UTC)
	for name, test := range map[string]struct {
		file     string
		modified *time.Time
		clock    *time.Time
		offset   *int16
		want     string
	}{
		"camera":                    {"IMG_20200102_030405.jpg", &modified, &clock, &offset, "2024-07-01 23:30:00.125 120 camera"},
		"camera without an offset":  {"IMG_20200102_030405.jpg", &modified, &clock, nil, "2024-07-01 23:30:00.125 camera"},
		"name":                      {"IMG_20200102_030405.jpg", &modified, nil, nil, "2020-01-02 03:04:05 name"},
		"only the day in the name":  {"IMG-20200102-WA0001.jpg", &modified, nil, nil, "2020-01-02 00:00:00 day in name"},
		"file, already a month on":  {"lake.jpg", &modified, nil, nil, "2024-02-01 00:30:00 60 file"},
		"nothing but its own entry": {"lake.jpg", nil, nil, nil, "import"},
	} {
		t.Run(name, func(t *testing.T) {
			suffix := "dates-" + time.Now().Format("150405.000000000")
			fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, "catalog."+suffix, test.file)
			mustCatalogVisibilityExec(t, ctx, pool, `UPDATE carlina.libraries SET time_zone = 'Europe/Warsaw' WHERE library_id = $1::uuid`, fixture.LibraryID)
			mustCatalogVisibilityExec(t, ctx, pool, `
				UPDATE carlina.asset_revisions SET source_modified_at = $2 WHERE revision_id = $1::uuid`, fixture.SourceRevisionID, test.modified)
			prepared := prepareInspectionAuthorityPublication(t, ctx, pool, fixture, suffix, true)
			target, err := prepared.repository.LoadInspectionTarget(ctx, prepared.lease, prepared.target.RevisionID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := prepared.repository.CompleteInspection(ctx, prepared.lease, target, media.Inspection{
				Version: media.InspectionVersion, SourceWidth: 32, SourceHeight: 24, Width: 32, Height: 24, Orientation: 1,
				CapturedLocal: test.clock, CapturedOffsetMinutes: test.offset,
			}, previews.Finished{}, faces.Finished{}); err != nil {
				t.Fatal(err)
			}
			var shown string
			if err := pool.QueryRow(ctx, `
				SELECT CASE WHEN taken_from <> 'import' THEN concat_ws(' ', taken_at, taken_offset, taken_from)
					WHEN taken_at = added_at AT TIME ZONE 'UTC' - interval '2000 years' THEN taken_from END
				FROM carlina.listed_photos WHERE asset_id = $1::uuid`, fixture.SourceAssetID).Scan(&shown); err != nil || shown != test.want {
				t.Errorf("shown is %q, %v, want %q", shown, err, test.want)
			}
		})
	}
}
