//go:build integration

package source

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/locationauthority"
	"github.com/lukaszliniewicz/carlina-gallery/internal/phototags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// Somebody undoes an edit, so the file has a content that the gallery knows. It
// is not read again. The photo keeps the place that a person gave it, and the
// keywords of that content are back.
func TestAPhotoKeepsItsPlaceWhenAnEditIsUndone(t *testing.T) {
	ctx := t.Context()
	photo := openFolderPhoto(t)
	gallery := testsupport.NewGallery(t, photo.pool, "returning-file")
	person := gallery.SignIn(t, gallery.UserID)
	original := func(letter string) testsupport.Original {
		return testsupport.Original{ObjectKey: "originals/" + letter, SHA256: strings.Repeat(letter, 64), Bytes: 1, Width: 1, Height: 1}
	}
	first := gallery.AddFolderPhoto(t, original("a"))
	places, err := locationauthority.NewRepository(photo.pool)
	if err != nil {
		t.Fatal(err)
	}
	latitude, longitude := 48.5, 9.25
	if _, err := places.Apply(ctx, locationauthority.Actor(person), locationauthority.Input{
		AssetID: first.AssetID, RevisionID: first.RevisionID, Operation: locationauthority.OperationSet,
		Latitude: &latitude, Longitude: &longitude, ReleasePolicy: "exact", IdempotencyKey: "place",
	}); err != nil {
		t.Fatal(err)
	}
	onTheMap := func() (shown bool) {
		t.Helper()
		if err := photo.pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT FROM carlina.assets AS asset
				JOIN carlina.asset_locations AS place ON place.revision_id = asset.current_revision_id
				WHERE asset.asset_id = $1::uuid AND ST_Y(place.point) = $2)`, first.AssetID, latitude).Scan(&shown); err != nil {
			t.Fatal(err)
		}
		return shown
	}

	if err := pgx.BeginFunc(ctx, photo.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			WITH keyword AS (
				INSERT INTO carlina.file_keywords (keyword_id, library_id, path, ancestors)
				VALUES (gen_random_uuid(), $1::uuid, '{Lake}', '{}') RETURNING keyword_id
			)
			INSERT INTO carlina.revision_keywords (revision_id, keyword_id, library_id)
			SELECT $2::uuid, keyword_id, $1::uuid FROM keyword`, gallery.LibraryID, first.RevisionID); err != nil {
			return err
		}
		return phototags.Refresh(ctx, tx, []string{first.AssetID})
	}); err != nil {
		t.Fatal(err)
	}
	tagged := func() (count int) {
		t.Helper()
		if err := photo.pool.QueryRow(ctx, `SELECT count(*) FROM carlina.photo_tags WHERE asset_id = $1::uuid`, first.AssetID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}

	edited := gallery.ReplaceOriginal(t, first.AssetID, original("b"))
	if err := pgx.BeginFunc(ctx, photo.pool, func(tx pgx.Tx) error {
		return errors.Join(
			locationauthority.PublishEXIFFact(ctx, tx, edited.AssetID, gallery.LibraryID, edited.RevisionID, "exif-location-v1", nil),
			phototags.Refresh(ctx, tx, []string{edited.AssetID}))
	}); err != nil {
		t.Fatal(err)
	}
	if count := tagged(); count != 0 {
		t.Fatalf("the edited photo has %d keywords of the file before", count)
	}
	if !onTheMap() {
		t.Fatal("the edited photo has lost its place")
	}
	if err := pgx.BeginFunc(ctx, photo.pool, func(tx pgx.Tx) error {
		materialization := Materialization{State: "cached", AssetID: first.AssetID, RevisionID: first.RevisionID, LibraryID: gallery.LibraryID}
		if err := tx.QueryRow(ctx, `SELECT source_object_id::text FROM carlina.source_assets WHERE asset_id = $1::uuid`,
			first.AssetID).Scan(&materialization.SourceObjectID); err != nil {
			return err
		}
		return activateCachedMaterializationReplay(ctx, tx, materialization)
	}); err != nil {
		t.Fatal(err)
	}
	if !onTheMap() {
		t.Error("the photo has lost its place after the edit was undone")
	}
	if count := tagged(); count != 1 {
		t.Errorf("the photo has %d keywords after the edit was undone, want 1", count)
	}
}
