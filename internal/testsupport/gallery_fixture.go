package testsupport

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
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
}

// Original describes the file of a photo. It counts as a JPEG. What a test does
// not care about can be left out.
type Original struct {
	Name      string
	ObjectKey string
	SHA256    string
	Bytes     int64
	Width     int
	Height    int
	// Purpose of the blob, if the gallery does not keep the file itself.
	Purpose string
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
	photo, err := InsertPhoto(t.Context(), gallery.pool, gallery.LibraryID, original)
	if err != nil {
		t.Fatal(err)
	}
	return photo
}

// AddUpload adds a photo as if somebody had uploaded it into the gallery's own storage.
func (gallery *Gallery) AddUpload(t testing.TB, session Session, original Original) Photo {
	t.Helper()
	photo := gallery.AddPhoto(t, original)
	Exec(t, gallery.pool, `
		WITH job AS (
			INSERT INTO carlina.jobs (queue, kind, state, finished_at) VALUES ('test', 'test.upload', 'succeeded', clock_timestamp()) RETURNING job_id
		)
		INSERT INTO carlina.upload_intents (actor_user_id, actor_session_id, library_id, membership_revision, destination_kind, destination_id,
			filename, declared_media_type, state, job_id, asset_id, revision_id, idempotency_key, completed_at)
		SELECT $1::uuid, $2::uuid, $3::uuid, 1, 'managed_originals', 'originals', $4, 'image/jpeg', 'ready', job_id, $5::uuid, $6::uuid, $5, clock_timestamp()
		FROM job`, session.UserID, session.SessionID, gallery.LibraryID, original.Name, photo.AssetID, photo.RevisionID)
	return photo
}

// Beginner is a pool, or a transaction in which another one begins.
type Beginner interface {
	Begin(context.Context) (pgx.Tx, error)
}

// InsertPhoto adds a photo to any library.
func InsertPhoto(ctx context.Context, database Beginner, libraryID string, original Original) (photo Photo, err error) {
	err = pgx.BeginFunc(ctx, database, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.assets (library_id) VALUES ($1::uuid) RETURNING asset_id::text`, libraryID).Scan(&photo.AssetID); err != nil {
			return err
		}
		photo.RevisionID, err = InsertRevision(ctx, tx, photo.AssetID, original)
		return err
	})
	return photo, err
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
			preview_id, library_id, asset_id, revision_id, store_id, size, width, height, byte_length, sha256, made_with,
			format, quality
		)
		SELECT gen_random_uuid(), revision.library_id, revision.asset_id, revision.revision_id, library.preview_store_id,
			$2, 768, 512, $3, $4, 1, 'jpeg', 'balanced'
		FROM carlina.asset_revisions AS revision
		JOIN carlina.libraries AS library ON library.library_id = revision.library_id
		WHERE revision.revision_id = $1::uuid
		RETURNING preview_id::text`, revisionID, size, len(content), hex.EncodeToString(digest[:])).Scan(&previewID)
	return previewID, err
}

// WritePreviewFile writes the file of a preview into the folder of its store.
func WritePreviewFile(t testing.TB, folder, previewID, content string) {
	t.Helper()
	key, err := storage.PreviewObjectKey(previewID, ".jpg")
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
	var err error
	if photo.RevisionID, err = InsertRevision(t.Context(), gallery.pool, assetID, original); err != nil {
		t.Fatal(err)
	}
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
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE carlina.source_objects SET mutation_state = CASE WHEN $2 THEN 'trashed' ELSE 'active' END
			WHERE source_object_id = (SELECT source_object_id FROM carlina.source_assets WHERE asset_id = $1::uuid)`, assetID, trashed); err != nil {
			return err
		}
		return list(ctx, tx, assetID)
	})
}

// AddFolderPhoto adds a photo that stays in a folder on the server. Its
// original has not been fetched, and no job that could do it is running.
func (gallery *Gallery) AddFolderPhoto(t testing.TB, original Original) Photo {
	t.Helper()
	original.SHA256 = cmp.Or(original.SHA256, randomDigest())
	original.ObjectKey, original.Purpose = "sources/"+gallery.LibraryID+"/"+original.SHA256, "source"
	photo := gallery.AddPhoto(t, original)
	gallery.in(t, func(ctx context.Context, tx pgx.Tx) error {
		if gallery.bindingID == "" {
			if err := gallery.insertFolder(ctx, tx); err != nil {
				return err
			}
		}
		var objectID, jobID, materializationID string
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.source_objects (
				source_binding_id, library_id, external_id, identity_kind, path, name, media_type, etag, content_length
			) VALUES ($1::uuid, $2::uuid, $3, 'local_statx', '/' || $3 || '/photo.jpg', 'photo.jpg', 'image/jpeg', '"1"', $4)
			RETURNING source_object_id::text`,
			gallery.bindingID, gallery.LibraryID, photo.AssetID, original.Bytes).Scan(&objectID); err != nil {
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
				source_object_id, source_binding_id, source_version, asset_id, library_id, materialization_job_id,
				state, cache_blob_id, revision_id, inspection_job_id, completed_at
			)
			SELECT object.source_object_id, object.source_binding_id, object.version, revision.asset_id, revision.library_id, $2::uuid,
				'cached', revision.blob_id, revision.revision_id, revision.inspection_job_id, clock_timestamp()
			FROM carlina.source_objects AS object, carlina.asset_revisions AS revision
			WHERE object.source_object_id = $1::uuid AND revision.revision_id = $3::uuid
			RETURNING materialization_id::text`,
			objectID, jobID, photo.RevisionID).Scan(&materializationID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO carlina.source_revision_inputs (revision_id, library_id, materialization_id, acquisition_job_id)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid)`,
			photo.RevisionID, gallery.LibraryID, materializationID, jobID)
		if err != nil {
			return err
		}
		return list(ctx, tx, photo.AssetID)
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

func randomDigest() string {
	random := make([]byte, sha256.Size)
	_, _ = rand.Read(random)
	return hex.EncodeToString(random)
}

// InsertRevision gives a photo a new version, which has been read, and shows it.
func InsertRevision(ctx context.Context, database Beginner, assetID string, original Original) (revisionID string, err error) {
	digest := cmp.Or(original.SHA256, randomDigest())
	err = pgx.BeginFunc(ctx, database, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
		WITH asset AS (
			SELECT asset.asset_id, asset.library_id, library.original_store_id FROM carlina.assets AS asset
			JOIN carlina.libraries AS library USING (library_id) WHERE asset_id = $1::uuid
		), blob AS (
			INSERT INTO carlina.blobs (library_id, store_id, purpose, object_key, sha256, byte_length, media_type)
			SELECT library_id, original_store_id, $2, $3, $4, $5, 'image/jpeg' FROM asset RETURNING blob_id
		), job AS (
			INSERT INTO carlina.jobs (queue, kind, state, finished_at)
			VALUES ('media', 'media.inspect', 'succeeded', clock_timestamp()) RETURNING job_id
		)
		INSERT INTO carlina.asset_revisions (
			asset_id, library_id, blob_id, revision_number, source_filename, media_type, byte_length, sha256,
			state, width, height, source_width, source_height, orientation, inspection_version, inspected_at, inspection_job_id
		)
		SELECT asset_id, library_id, blob_id, 1 + (SELECT count(*) FROM carlina.asset_revisions WHERE asset_id = $1::uuid),
			$6, 'image/jpeg', $5, $4, 'ready', $7, $8, $7, $8, 1, 'test', clock_timestamp(), job_id
		FROM asset, blob, job
		RETURNING revision_id::text`,
			assetID, cmp.Or(original.Purpose, "original"), cmp.Or(original.ObjectKey, "test/"+digest), digest, max(original.Bytes, 1),
			cmp.Or(original.Name, "photo.jpg"), max(original.Width, 1), max(original.Height, 1)).Scan(&revisionID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
		UPDATE carlina.assets SET current_revision_id = $2::uuid WHERE asset_id = $1::uuid`, assetID, revisionID); err != nil {
			return err
		}
		return list(ctx, tx, assetID)
	})
	return revisionID, err
}

// Exec changes the database behind the back of the gallery.
func Exec(t testing.TB, pool *pgxpool.Pool, statement string, arguments ...any) {
	t.Helper()
	Change(t, pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, statement, arguments...)
		return err
	})
}

// Change is Exec for more than one statement. The list of photos follows. It has
// to be right before, or a writer of the gallery that forgets it would not be
// noticed any more.
func Change(t testing.TB, pool *pgxpool.Pool, change func(context.Context, pgx.Tx) error) {
	t.Helper()
	ctx := t.Context()
	if wrong, err := photos.Differences(ctx, pool); err != nil || len(wrong) != 0 {
		t.Fatalf("the list is wrong about %v before the test changes anything, %v", wrong, err)
	}
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return change(ctx, tx) }); err != nil {
		t.Fatal(err)
	}
	if _, err := photos.Repair(ctx, pool); err != nil {
		t.Fatal(err)
	}
}

// Relist brings the list of photos up to date after a test has changed something
// about them without the code that would do it.
func Relist(t testing.TB, database Beginner, assetIDs ...string) {
	t.Helper()
	if err := pgx.BeginFunc(t.Context(), database, func(tx pgx.Tx) error {
		return photos.Refresh(t.Context(), tx, assetIDs)
	}); err != nil {
		t.Fatal(err)
	}
}

// list does what every change of a photo does. A test of an older migration has
// no list yet.
func list(ctx context.Context, tx pgx.Tx, assetID string) error {
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('carlina.person_faces') IS NOT NULL`).Scan(&exists); err != nil || !exists {
		return err
	}
	return photos.Refresh(ctx, tx, []string{assetID})
}

func (gallery *Gallery) insertFolder(ctx context.Context, tx pgx.Tx) error {
	var policyID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.source_bindings (
			library_id, kind, root_reference, local_root_path,
			active_policy_id, created_by, provenance
		) VALUES ($1::uuid, 'local_readonly', 'photos', '/',
			gen_random_uuid(), $2::uuid, 'test')
		RETURNING source_binding_id::text, active_policy_id::text`,
		gallery.LibraryID, gallery.UserID).Scan(&gallery.bindingID, &policyID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.source_selection_policies (
			policy_id, source_binding_id, version, name, default_action, case_mode, definition_digest, created_by
		) VALUES ($1::uuid, $2::uuid, 1, 'All folders', 'include', 'sensitive',
			'e546332b72dbb9c048b90c8b99e22f228607fab3f96ac288c6925b69a80387ff', $3::uuid)`,
		policyID, gallery.bindingID, gallery.UserID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO carlina.source_selection_activations (source_binding_id, new_policy_id, generation, activated_by, request_id)
		VALUES ($1::uuid, $2::uuid, 1, $3::uuid, 'test')`, gallery.bindingID, policyID, gallery.UserID)
	return err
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

// SignedIn gives somebody a session and returns its ID, for tests without a Gallery.
func SignedIn(t testing.TB, pool *pgxpool.Pool, userID string) (sessionID string) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), `
		INSERT INTO carlina.sessions (user_id, token_hash, csrf_hash, auth_revision, idle_expires_at, absolute_expires_at)
		SELECT user_id, encode(sha256(gen_random_uuid()::text::bytea), 'hex'), repeat('c', 64), auth_revision, now() + interval '1 hour', now() + interval '1 day'
		FROM carlina.users WHERE user_id = $1::uuid
		RETURNING session_id::text`, userID).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return sessionID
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

// ConnectProgram lets a program with some name work for a user. Each call gives it
// another key.
func (gallery *Gallery) ConnectProgram(t testing.TB, userID, name string) Session {
	t.Helper()
	session := Session{UserID: userID, CSRFHash: strings.Repeat("d", 64), RequestID: "program"}
	gallery.in(t, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			WITH session AS (
				INSERT INTO carlina.sessions (kind, user_id, token_hash, csrf_hash, auth_revision, idle_expires_at, absolute_expires_at)
				SELECT 'program', user_id, encode(sha256(gen_random_uuid()::text::bytea), 'hex'), $2, auth_revision, now() + interval '1 day', now() + interval '1 day'
				FROM carlina.users WHERE user_id = $1::uuid
				RETURNING session_id
			)
			INSERT INTO carlina.programs (session_id, name, scopes) SELECT session_id, $3, '{organise}' FROM session
			RETURNING session_id::text`, userID, session.CSRFHash, name).Scan(&session.SessionID)
	})
	return session
}
