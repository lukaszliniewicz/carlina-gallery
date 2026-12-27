//go:build integration

package workers

import (
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/locationauthority"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photodetails"
)

func TestDetailsAreShownToThoseWhoMaySeeThem(t *testing.T) {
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
	read := func(userID string) (details catalog.PhotoDetails) {
		t.Helper()
		f.in(t, func(tx pgx.Tx) (err error) {
			details, err = catalog.ReadPhotoDetails(t.Context(), tx, userID, photo.RevisionID)
			return err
		})
		return details
	}
	want := catalog.PhotoDetails{
		Camera: "Example One", Lens: "50mm", FocalLengthMM: new(50.0), FocalLength35MM: new(75), Aperture: new(2.8),
		ExposureSeconds: new(0.004), ISO: new(400), Flash: new(false), Software: "Editor", Title: "The lake", Description: "Two boats",
		Creator: "Somebody", Copyright: "Free",
	}
	withPlace := want
	withPlace.AltitudeM, withPlace.Direction = new(-2.5), new(0.0)
	if _, err := f.pool.Exec(t.Context(), `UPDATE carlina.library_memberships SET location_precision = 'exact' WHERE user_id = $1::uuid`, f.UserID); err != nil {
		t.Fatal(err)
	}
	if got := read(f.UserID); !reflect.DeepEqual(got, withPlace) {
		t.Errorf("details = %+v, want %+v", got, withPlace)
	}
	viewer := f.AddMember(t, "viewer", "viewer")
	if _, err := f.pool.Exec(t.Context(), `UPDATE carlina.library_memberships SET location_precision = 'coarse' WHERE user_id = $1::uuid`, viewer); err != nil {
		t.Fatal(err)
	}
	if got := read(viewer); !reflect.DeepEqual(got, want) {
		t.Errorf("details for somebody who sees places roughly = %+v, want %+v", got, want)
	}

	places, err := locationauthority.NewRepository(f.pool)
	if err != nil {
		t.Fatal(err)
	}
	person := locationauthority.Actor(f.SignIn(t, f.UserID))
	hidden, err := places.Apply(t.Context(), person, locationauthority.Input{
		AssetID: photo.AssetID, RevisionID: photo.RevisionID, Operation: locationauthority.OperationSource, ReleasePolicy: "coarse", IdempotencyKey: "rough",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := read(f.UserID); !reflect.DeepEqual(got, want) {
		t.Errorf("details of a photo with a rough place = %+v, want %+v", got, want)
	}
	if _, err := places.Apply(t.Context(), person, locationauthority.Input{
		AssetID: photo.AssetID, RevisionID: photo.RevisionID, ExpectedGeneration: hidden.Generation, Operation: locationauthority.OperationSet,
		Latitude: new(50.0), Longitude: new(8.0), ReleasePolicy: "exact", IdempotencyKey: "moved",
	}); err != nil {
		t.Fatal(err)
	}
	if got := read(f.UserID); !reflect.DeepEqual(got, want) {
		t.Errorf("details of a photo in another place = %+v, want %+v", got, want)
	}
}
