//go:build integration

package workers

import (
	"reflect"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photodetails"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

func TestDetailsOfAFileAreKept(t *testing.T) {
	f := newPreviewFixture(t)
	f.worker.inspector = fixedInspector{result: media.Inspection{
		Version: media.InspectionVersion, SourceWidth: 3, SourceHeight: 2, Width: 3, Height: 2, Orientation: 1,
		Details: photodetails.Details{
			CameraMake: "EXAMPLE CORPORATION", CameraModel: "Example One", Lens: "50mm", FocalLength: new(50.0), FocalLength35mm: new(75), Aperture: new(2.8),
			ExposureSeconds: new(0.004), ISO: new(400), FlashFired: new(false), Software: "Editor", Title: "The lake", Description: "Two boats",
			Creator: "Somebody", Copyright: "Free", Rating: new(4),
			Location: &photodetails.Location{Latitude: 48.5, Longitude: 9.25, AltitudeM: new(-2.5), Direction: new(0.0)},
		},
	}}
	photo := f.upload(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	shown, err := photolist.New(f.pool).Details(t.Context(), f.UserID, photo.AssetID)
	if err != nil {
		t.Fatal(err)
	}
	camera := photolist.Camera{
		Make: "EXAMPLE CORPORATION", Model: "Example One", Lens: "50mm", FocalLength: new(50.0), FocalLength35mm: new(75), Aperture: new(2.8), Exposure: new(0.004), ISO: new(400),
	}
	if shown.Camera == nil || !reflect.DeepEqual(*shown.Camera, camera) || shown.Caption != "Two boats" {
		t.Errorf("the page shows %+v and %q", shown.Camera, shown.Caption)
	}
	var others string
	if err := f.pool.QueryRow(t.Context(), `
		SELECT concat_ws(' | ', title, software, creator, copyright, flash_fired, rating, altitude_m, direction)
		FROM carlina.photo_details WHERE revision_id = $1::uuid`, photo.RevisionID).Scan(&others); err != nil {
		t.Fatal(err)
	}
	if want := "The lake | Editor | Somebody | Free | f | 4 | -2.5 | 0"; others != want {
		t.Errorf("kept %q, want %q", others, want)
	}
}
