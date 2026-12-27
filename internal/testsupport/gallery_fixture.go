package testsupport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

// Gallery is a library with one owner and one store, for tests that need
// photos. It keeps to the tables; files are up to the test.
type Gallery struct {
	UserID    string
	LibraryID string
	StoreID   string

	pool      *pgxpool.Pool
	bindingID string // the server folder, once a photo needs it
	scanID    string
}

// Original describes the file of a photo. It counts as a JPEG.
type Original struct {
	ObjectKey string
	SHA256    string
	Bytes     int64
	Width     int
	Height    int
}

// Photo is a photo that has been read and can be shown.
type Photo struct {
	AssetID    string
	RevisionID string
}

func NewGallery(t testing.TB, pool *pgxpool.Pool, storeKey string) *Gallery {
	t.Helper()
	gallery := &Gallery{pool: pool}
	gallery.in(t, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.stores (backend_key, kind) VALUES ($1, 'local') RETURNING store_id::text`,
			storeKey).Scan(&gallery.StoreID); err != nil {
			return err
		}
		var err error
		gallery.LibraryID, err = InsertLibrary(ctx, tx, storeKey, "Photos", gallery.StoreID, gallery.StoreID)
		return err
	})
	gallery.UserID = gallery.AddMember(t, storeKey+".owner", "owner")
	return gallery
}

// AddMember adds a user with a role in the library.
func (gallery *Gallery) AddMember(t testing.TB, username, role string) string {
	t.Helper()
	var userID string
	gallery.in(t, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.users (username, display_name) VALUES ($1, $1) RETURNING user_id::text`,
			username).Scan(&userID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
			VALUES ($1::uuid, $2::uuid, $3, $2::uuid)`, gallery.LibraryID, userID, role)
		return err
	})
	return userID
}

// AddPhoto adds a photo whose original the gallery keeps itself.
func (gallery *Gallery) AddPhoto(t testing.TB, original Original) Photo {
	t.Helper()
	var photo Photo
	gallery.in(t, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.assets (library_id) VALUES ($1::uuid) RETURNING asset_id::text`,
			gallery.LibraryID).Scan(&photo.AssetID); err != nil {
			return err
		}
		var err error
		photo.RevisionID, err = gallery.insertRevision(ctx, tx, photo.AssetID, original, "original")
		return err
	})
	return photo
}

// AddPreview gives a photo a finished preview, instead of an older one if there
// is one, and returns its ID. Its file does not exist.
func (gallery *Gallery) AddPreview(t testing.TB, photo Photo, size string) string {
	t.Helper()
	var previewID string
	gallery.in(t, func(ctx context.Context, tx pgx.Tx) (err error) {
		previewID, err = InsertPreview(ctx, tx, photo.RevisionID, size, size)
		return err
	})
	return previewID
}

// InsertPreview records a finished preview of a revision that has the given
// content and 768 by 512 pixels. WritePreviewFile makes its file.
func InsertPreview(ctx context.Context, tx pgx.Tx, revisionID, size, content string) (previewID string, err error) {
	if _, err := tx.Exec(ctx, `
		DELETE FROM carlina.previews WHERE revision_id = $1::uuid AND size = $2`, revisionID, size); err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(content))
	err = tx.QueryRow(ctx, `
		INSERT INTO carlina.previews (
			preview_id, library_id, asset_id, revision_id, store_id, size, width, height, byte_length, sha256, made_with
		)
		SELECT gen_random_uuid(), revision.library_id, revision.asset_id, revision.revision_id, library.preview_store_id,
			$2, 768, 512, $3, $4, 1
		FROM carlina.asset_revisions AS revision
		JOIN carlina.libraries AS library ON library.library_id = revision.library_id
		WHERE revision.revision_id = $1::uuid
		RETURNING preview_id::text`, revisionID, size, len(content), hex.EncodeToString(digest[:])).Scan(&previewID)
	return previewID, err
}

// WritePreviewFile writes the file of a preview into the folder of its store.
func WritePreviewFile(t testing.TB, folder, previewID, content string) {
	t.Helper()
	key, err := storage.PreviewObjectKey(previewID)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, filepath.FromSlash(key))
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o750), os.WriteFile(path, []byte(content), 0o600)); err != nil {
		t.Fatal(err)
	}
}

// ReplaceOriginal gives a photo a new current revision.
func (gallery *Gallery) ReplaceOriginal(t testing.TB, assetID string, original Original) Photo {
	t.Helper()
	photo := Photo{AssetID: assetID}
	gallery.in(t, func(ctx context.Context, tx pgx.Tx) (err error) {
		photo.RevisionID, err = gallery.insertRevision(ctx, tx, assetID, original, "original")
		return err
	})
	return photo
}

// SetTrashed moves a photo to the trash or back. The triggers of the real move
// want its whole history, which these tests do not need.
func (gallery *Gallery) SetTrashed(t testing.TB, assetID string, trashed bool) {
	t.Helper()
	gallery.in(t, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			UPDATE carlina.assets
			SET state = CASE WHEN $2 THEN 'trashed' ELSE 'active' END, trashed_at = CASE WHEN $2 THEN now() END
			WHERE asset_id = $1::uuid`, assetID, trashed)
		return err
	})
}

// AddFolderPhoto adds a photo that stays in a folder on the server. Its
// original has not been fetched, and no job that could do it is running.
func (gallery *Gallery) AddFolderPhoto(t testing.TB, original Original) Photo {
	t.Helper()
	original.ObjectKey = "sources/" + gallery.LibraryID + "/" + original.SHA256
	photo := gallery.AddPhoto(t, original)
	gallery.in(t, func(ctx context.Context, tx pgx.Tx) error {
		if gallery.bindingID == "" {
			if err := gallery.insertFolder(ctx, tx); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE carlina.blobs SET purpose = 'source'
			WHERE blob_id = (SELECT blob_id FROM carlina.asset_revisions WHERE revision_id = $1::uuid)`, photo.RevisionID); err != nil {
			return err
		}
		var objectID, jobID, materializationID string
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.source_objects (
				source_binding_id, library_id, external_id, identity_kind, path, name, is_collection,
				media_type, etag, content_length, seen_scan_id
			) VALUES ($1::uuid, $2::uuid, $3, 'local_statx', '/' || $3 || '/photo.jpg', 'photo.jpg', false,
				'image/jpeg', '"1"', $4, $5::uuid)
			RETURNING source_object_id::text`,
			gallery.bindingID, gallery.LibraryID, photo.AssetID, original.Bytes, gallery.scanID).Scan(&objectID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO carlina.source_assets (source_object_id, source_binding_id, library_id, asset_id)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid)`,
			objectID, gallery.bindingID, gallery.LibraryID, photo.AssetID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.jobs (queue, kind) VALUES ('source', 'source.input') RETURNING job_id::text`).Scan(&jobID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.source_materializations (
				source_object_id, asset_id, library_id, requested_by, materialization_job_id, source_etag,
				source_byte_length, source_media_type, state, cache_blob_id, revision_id, inspection_job_id,
				source_binding_id, selection_policy_id, selection_generation, selection_digest,
				source_name, source_modified_at, completed_at
			)
			SELECT $1::uuid, revision.asset_id, revision.library_id, $2::uuid, $3::uuid, '"1"',
				revision.byte_length, revision.media_type, 'cached', revision.blob_id, revision.revision_id,
				revision.inspection_job_id, binding.source_binding_id, binding.active_policy_id, 1, repeat('a', 64),
				revision.source_filename, revision.source_modified_at, clock_timestamp()
			FROM carlina.asset_revisions AS revision, carlina.source_bindings AS binding
			WHERE revision.revision_id = $4::uuid AND binding.source_binding_id = $5::uuid
			RETURNING materialization_id::text`,
			objectID, gallery.UserID, jobID, photo.RevisionID, gallery.bindingID).Scan(&materializationID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO carlina.source_revision_inputs (revision_id, library_id, materialization_id, acquisition_job_id)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid)`,
			photo.RevisionID, gallery.LibraryID, materializationID, jobID)
		return err
	})
	return photo
}

// WithdrawFolder takes away the permission to use the server folder.
func (gallery *Gallery) WithdrawFolder(t testing.TB) {
	t.Helper()
	gallery.in(t, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE carlina.source_bindings SET state = 'revoked' WHERE source_binding_id = $1::uuid`, gallery.bindingID)
		return err
	})
}

func (gallery *Gallery) insertRevision(
	ctx context.Context, tx pgx.Tx, assetID string, original Original, purpose string,
) (string, error) {
	var blobID, jobID, revisionID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.blobs (library_id, store_id, purpose, object_key, sha256, byte_length, media_type)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, 'image/jpeg') RETURNING blob_id::text`,
		gallery.LibraryID, gallery.StoreID, purpose, original.ObjectKey, original.SHA256, original.Bytes).Scan(&blobID); err != nil {
		return "", err
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.jobs (queue, kind, state, finished_at)
		VALUES ('media', 'media.inspect', 'succeeded', clock_timestamp()) RETURNING job_id::text`).Scan(&jobID); err != nil {
		return "", err
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.asset_revisions (
			asset_id, library_id, blob_id, revision_number, source_filename, media_type, byte_length, sha256,
			state, width, height, source_width, source_height, orientation, inspection_version, inspected_at, inspection_job_id
		)
		SELECT $1::uuid, $2::uuid, $3::uuid, count(*) + 1, 'photo.jpg', 'image/jpeg', $4, $5,
			'ready', $6, $7, $6, $7, 1, 'test', clock_timestamp(), $8::uuid
		FROM carlina.asset_revisions WHERE asset_id = $1::uuid
		RETURNING revision_id::text`,
		assetID, gallery.LibraryID, blobID, original.Bytes, original.SHA256, original.Width, original.Height, jobID).Scan(&revisionID); err != nil {
		return "", err
	}
	_, err := tx.Exec(ctx, `
		UPDATE carlina.assets SET current_revision_id = $2::uuid WHERE asset_id = $1::uuid`, assetID, revisionID)
	return revisionID, err
}

func (gallery *Gallery) insertFolder(ctx context.Context, tx pgx.Tx) error {
	var policyID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.source_bindings (
			library_id, kind, root_reference, local_root_path,
			active_policy_id, created_by, provenance, runtime_available
		) VALUES ($1::uuid, 'local_readonly', 'photos', '/',
			gen_random_uuid(), $2::uuid, 'test', true)
		RETURNING source_binding_id::text, active_policy_id::text`,
		gallery.LibraryID, gallery.UserID).Scan(&gallery.bindingID, &policyID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.source_selection_policies (
			policy_id, source_binding_id, version, name, default_action, case_mode, definition_digest, created_by
		) VALUES ($1::uuid, $2::uuid, 1, 'Everything', 'include', 'sensitive', repeat('a', 64), $3::uuid)`,
		policyID, gallery.bindingID, gallery.UserID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.source_selection_activations (source_binding_id, new_policy_id, generation, activated_by, request_id)
		VALUES ($1::uuid, $2::uuid, 1, $3::uuid, 'test')`, gallery.bindingID, policyID, gallery.UserID); err != nil {
		return err
	}
	return tx.QueryRow(ctx, `
		INSERT INTO carlina.source_scans (source_binding_id, authority_revision, pending_paths, started_by, state, completed_at)
		VALUES ($1::uuid, 1, ARRAY[]::text[], $2::uuid, 'completed', clock_timestamp())
		RETURNING scan_id::text`, gallery.bindingID, gallery.UserID).Scan(&gallery.scanID)
}

func (gallery *Gallery) in(t testing.TB, change func(context.Context, pgx.Tx) error) {
	t.Helper()
	ctx := t.Context()
	if err := pgx.BeginFunc(ctx, gallery.pool, func(tx pgx.Tx) error { return change(ctx, tx) }); err != nil {
		t.Fatal(err)
	}
}

// Session is a person who is signed in.
type Session struct {
	UserID    string
	SessionID string
	CSRFHash  string
	RequestID string
}

// SignIn gives a user a session.
func (gallery *Gallery) SignIn(t testing.TB, userID string) Session {
	t.Helper()
	session := Session{UserID: userID, CSRFHash: strings.Repeat("c", 64), RequestID: "test"}
	gallery.in(t, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO carlina.sessions (user_id, token_hash, csrf_hash, auth_revision, idle_expires_at, absolute_expires_at)
			SELECT user_id, encode(sha256(user_id::text::bytea), 'hex'), $2, auth_revision, now() + interval '1 hour', now() + interval '1 day'
			FROM carlina.users WHERE user_id = $1::uuid
			RETURNING session_id::text`, userID, session.CSRFHash).Scan(&session.SessionID)
	})
	return session
}
