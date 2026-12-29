package testsupport

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"
)

// AddPerson adds somebody to the people of the library. Without a name it is a group.
func (gallery *Gallery) AddPerson(t testing.TB, name string) (personID string) {
	t.Helper()
	gallery.in(t, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO carlina.people (library_id, name) VALUES ($1::uuid, $2) RETURNING person_id::text`, gallery.LibraryID, name).Scan(&personID)
	})
	return personID
}

// AddJoined adds somebody who was joined into a person, of whom only the ID is left.
func (gallery *Gallery) AddJoined(t testing.TB, personID string) (goneID string) {
	t.Helper()
	gallery.in(t, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO carlina.people_joined (gone_id, person_id) VALUES (gen_random_uuid(), $1::uuid) RETURNING gone_id::text`, personID).Scan(&goneID)
	})
	return goneID
}

// AddFace says that somebody is in a photo. x is the left side of the face. The file of
// the cut-out does not exist, but it would have the text "face".
func (gallery *Gallery) AddFace(t testing.TB, photo Photo, personID string, x float64) (faceID string) {
	t.Helper()
	gallery.in(t, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO carlina.face_searches (revision_id, asset_id, library_id, detector)
			SELECT $1::uuid, asset_id, library_id, 'test' FROM carlina.assets WHERE asset_id = $2::uuid ON CONFLICT DO NOTHING`,
			photo.RevisionID, photo.AssetID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.faces (face_id, revision_id, x, y, width, height, landmarks, score, pixels, store_id,
				cutout_x, cutout_y, cutout_width, cutout_height, byte_length, sha256)
			VALUES (gen_random_uuid(), $1::uuid, $2, 0.25, 0.125, 0.25, array_fill(0.5::real, ARRAY[10]), 0.9, 300, $3::uuid, 0, 0, 1, 1, 4,
				encode(sha256('face'), 'hex'))
			RETURNING face_id::text`, photo.RevisionID, x, gallery.StoreID).Scan(&faceID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO carlina.person_faces (face_id, person_id, asset_id, origin_id, again)
			SELECT $1::uuid, $2::uuid, asset_id, CASE WHEN trashed_at IS NULL THEN origin_id END,
				EXISTS (SELECT FROM carlina.person_faces WHERE person_id = $2::uuid AND asset_id = $3::uuid)
			FROM carlina.listed_photos WHERE asset_id = $3::uuid`, faceID, personID, photo.AssetID)
		return err
	})
	return faceID
}

// WriteFaceFile writes the file of a cut-out into the folder of its store.
func WriteFaceFile(t testing.TB, folder, faceID string) {
	t.Helper()
	path := filepath.Join(folder, "faces", faceID[:2], faceID+".jpg")
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o750), os.WriteFile(path, []byte("face"), 0o600)); err != nil {
		t.Fatal(err)
	}
}
