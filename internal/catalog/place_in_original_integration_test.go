//go:build integration

package catalog

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photodetails"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photoplaces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// A file says where the camera was, to the metre. Whoever sees places only
// roughly, or not at all, must not find that out by downloading it.
func TestAnOriginalWithAPlaceIsOnlyForThoseWhoMayKnowIt(t *testing.T) {
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	gallery := testsupport.NewGallery(t, pool, "photos")
	store, err := storage.NewLocalStore("photos", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store}, nil)
	if err != nil {
		t.Fatal(err)
	}
	photos := map[string]testsupport.Photo{
		"kept by the gallery, with a place":    gallery.AddPhoto(t, testsupport.Original{SHA256: strings.Repeat("a", 64)}),
		"kept by the gallery, without a place": gallery.AddPhoto(t, testsupport.Original{SHA256: strings.Repeat("b", 64)}),
		"in a folder, with a place":            gallery.AddFolderPhoto(t, testsupport.Original{SHA256: strings.Repeat("c", 64)}),
		"in a folder, without a place":         gallery.AddFolderPhoto(t, testsupport.Original{SHA256: strings.Repeat("d", 64)}),
		"with a place that cannot be read":     gallery.AddPhoto(t, testsupport.Original{SHA256: strings.Repeat("e", 64)}),
		"that nobody has looked into":          gallery.AddPhoto(t, testsupport.Original{SHA256: strings.Repeat("f", 64)}),
	}
	for name, photo := range photos {
		var details photodetails.Details
		switch {
		case strings.HasPrefix(name, "that nobody"):
			continue
		case strings.HasSuffix(name, "with a place"):
			details.Location = &photodetails.Location{Latitude: 54.6001, Longitude: 18.8001}
			details.MentionsPlace = true
		case strings.HasPrefix(name, "with a place"):
			details.MentionsPlace = true
		}
		testsupport.Change(t, pool, func(ctx context.Context, tx pgx.Tx) error {
			if err := insertPhotoDetails(ctx, tx, photo.RevisionID, gallery.LibraryID, details); err != nil || details.Location == nil {
				return err
			}
			return photoplaces.SaveFromFile(ctx, tx, photo.AssetID, gallery.LibraryID, photo.RevisionID, "test", details.Location)
		})
	}
	member := gallery.AddMember(t, "member", "manager")
	check := func(precision string) {
		t.Helper()
		for name, photo := range photos {
			withheld := precision != "exact" && !strings.HasSuffix(name, "without a place")
			// A part behind the end is refused only after the permission, so the test
			// needs no files.
			behindTheEnd := ByteRange{Present: true, Start: 1 << 40, End: -1}
			_, external, err := browser.AuthorizeSourceOriginal(t.Context(), member, photo.AssetID, behindTheEnd)
			if err == nil && !external {
				_, err = browser.OpenOriginal(t.Context(), member, photo.AssetID, behindTheEnd)
			}
			if errors.Is(err, ErrPlaceWithheld) != withheld || !withheld && !errors.Is(err, storage.ErrRangeNotSatisfiable) {
				t.Errorf("%s, for a person with %s places: %v", name, precision, err)
			}
			if _, err := browser.OpenOriginal(t.Context(), member, photo.AssetID, behindTheEnd); errors.Is(err, ErrPlaceWithheld) != withheld {
				t.Errorf("%s, past the first question, for a person with %s places: %v", name, precision, err)
			}
			originals, err := photolist.New(pool).Originals(t.Context(), member, photolist.Which{Photos: []string{photo.AssetID}})
			if err != nil || len(originals) != 1 || originals[0].PlaceWithheld != withheld {
				t.Errorf("%s, in an archive for a person with %s places: %+v, %v", name, precision, originals, err)
			}
			details, err := photolist.New(pool).Details(t.Context(), member, photo.AssetID)
			if err != nil || details.May.Download == withheld || (details.May.NoDownload == photolist.PlaceWithheld) != withheld {
				t.Errorf("%s, on its page for a person with %s places: %+v, %v", name, precision, details.May, err)
			}
		}
	}
	for _, precision := range []string{"exact", "coarse", "hidden"} {
		testsupport.Exec(t, pool, `UPDATE carlina.library_memberships SET location_precision = $1 WHERE user_id = $2::uuid`, precision, member)
		check(precision)
	}
	// Taking a photo off the map does not take the place out of the file.
	testsupport.Exec(t, pool, `DELETE FROM carlina.asset_locations`)
	check("hidden")
}
