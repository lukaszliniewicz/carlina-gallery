package search

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/consents"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

// Photo is a photo that a model does not know yet, with the permission it had
// when it was listed.
type Photo struct {
	AssetID    string
	RevisionID string
	attachment int64
	permission consents.Part
}

// errExcluded means that the rules for search of a source leave the photo out.
var errExcluded = fmt.Errorf("%w: its folder is left out of search", ErrNotPermitted)

// maximumAttempts is how often a model may fail on a photo before the photo
// counts as failed. The pauses in between are 1 minute, 6 minutes, 36 minutes and
// 3.6 hours. After that it is still tried every 3.6 hours: the model may have been
// switched off for a night.
const maximumAttempts = 5

// photosOfModel joins the active photos with what the model $1 knows of them.
const photosOfModel = `
	FROM carlina.assets AS asset
	JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id AND revision.state = 'ready'
	LEFT JOIN carlina.photo_vectors AS vector ON vector.revision_id = asset.current_revision_id AND vector.space_id = $1::uuid
	LEFT JOIN carlina.previews AS picture ON picture.revision_id = asset.current_revision_id AND picture.size = 'medium'
	LEFT JOIN carlina.source_assets AS attached ON attached.asset_id = asset.asset_id AND attached.library_id = asset.library_id
	WHERE asset.state = 'active'`

// exclusion identifies the rules for search that count for a photo, and the path
// that they were applied to.
const exclusion = `(
	SELECT md5(rules.active_policy_id || decision.normalized_path)
	FROM carlina.source_bindings AS binding
	JOIN carlina.source_processing_bindings AS rules ON rules.source_binding_id = binding.source_binding_id AND rules.purpose = 'embedding'
	JOIN carlina.source_selection_decisions AS decision ON decision.policy_id = binding.active_policy_id
	WHERE binding.source_binding_id = attached.source_binding_id AND decision.source_object_id = attached.source_object_id)`

// unknownPhoto selects photos without a vector that the model may have: the
// uploaded ones of the libraries $2, and those of the sources $3.
const unknownPhoto = `vector.embedding IS NULL
	AND CASE WHEN attached.source_binding_id IS NULL THEN asset.source_attachment_generation = 0 AND asset.library_id = ANY($2::uuid[])
		ELSE attached.source_binding_id = ANY($3::uuid[]) END
	AND (vector.excluded_by IS NULL OR vector.excluded_by IS DISTINCT FROM ` + exclusion + `)`

const notFailed = `(vector.failure IS NULL OR vector.attempts < 5)`

// unknownPhotos is a sub-query for unknown photos, called asset by the query around
// it. That one adds visible.
const unknownPhotos = `
	SELECT asset.asset_id, asset.library_id, asset.current_revision_id, asset.source_attachment_generation,
		COALESCE(revision.captured_local AT TIME ZONE 'UTC', asset.created_at) AS taken_at, attached.source_binding_id, revision.blob_id` + photosOfModel + ` AND ` + unknownPhoto

const hasPicture = `picture.preview_id IS NOT NULL`

// visible is true for a photo whose source still lets people see it. The others
// would only be refused later, and keep the rest from getting their turn. As a
// sub-select it is checked for one photo at a time, and only as often as needed.
const visible = `(
	SELECT ` + access.CurrentAssetSourceVisibilitySQL + ` FROM carlina.blobs AS current_revision_blob
	WHERE current_revision_blob.blob_id = asset.blob_id AND current_revision_blob.state = 'available')`

// Alone does work that only one process should do at a time. It does nothing if
// another one is at it, so a second worker sends no photo twice.
func (repository *Repository) Alone(ctx context.Context, work func(context.Context) error) error {
	return repository.alone(ctx, "carlina.search.worker", work)
}

func (repository *Repository) alone(ctx context.Context, name string, work func(context.Context) error) error {
	connection, err := repository.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("connect for search by meaning: %w", err)
	}
	defer connection.Release()
	var free bool
	if err := connection.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, name).Scan(&free); err != nil {
		return fmt.Errorf("look for another search worker: %w", err)
	}
	if !free {
		return nil
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := connection.Exec(cleanup, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, name); err != nil {
			// The lock ends with the connection.
			_ = connection.Conn().Close(cleanup)
		}
	}()
	return work(ctx)
}

// Missing lists photos to send to a model, the newest ones first, as previews are
// made. A photo without a preview is not among them. It turns up as soon as it has one.
func (repository *Repository) Missing(ctx context.Context, space Space, limit int) ([]Photo, error) {
	allowed, err := readPermissions(ctx, repository.pool, space.ID, "")
	if err != nil {
		return nil, err
	}
	uploads, sources := allowed.Lists()
	rows, err := repository.pool.Query(ctx, `
		SELECT asset.asset_id::text, asset.current_revision_id::text, asset.source_attachment_generation,
			asset.library_id::text, COALESCE(asset.source_binding_id::text, '')
		FROM (`+unknownPhotos+` AND `+hasPicture+` AND (vector.failure IS NULL OR vector.retry_at <= clock_timestamp())
			ORDER BY taken_at DESC, asset_id DESC) AS asset
		WHERE `+visible+` LIMIT $4`, space.ID, uploads, sources, limit)
	if err != nil {
		return nil, fmt.Errorf("list photos that a search model does not know: %w", err)
	}
	var photos []Photo
	var photo Photo
	var libraryID, sourceID string
	if _, err := pgx.ForEachRow(rows, []any{&photo.AssetID, &photo.RevisionID, &photo.attachment, &libraryID, &sourceID}, func() error {
		index := slices.IndexFunc(allowed, func(one consents.Part) bool { return one.LibraryID == libraryID && one.SourceID == sourceID })
		if index >= 0 {
			photo.permission = allowed[index]
			photos = append(photos, photo)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("list photos that a search model does not know: %w", err)
	}
	return photos, nil
}

// requirePhotoTx makes sure that the model may have this photo at this moment.
// It is asked before the picture is read, right before it is sent, and once more
// when the vector is stored. Until the transaction ends, nobody can change the
// model, the provider, the permission, the source or the photo.
func requirePhotoTx(ctx context.Context, transaction pgx.Tx, space Space, photo Photo) error {
	if inUse, err := found(ctx, transaction, "model", `
		FROM carlina.installation
		WHERE singleton AND $1::uuid IN (search_space_id, next_search_space_id) FOR SHARE`, space.ID); err != nil {
		return err
	} else if !inUse {
		return ErrProviderConfigChanged
	}
	return requirePermissionTx(ctx, transaction, photo, space.ProviderID, func() (bool, error) {
		return found(ctx, transaction, "provider", `
			FROM carlina.embedding_spaces AS space
			JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id = space.provider_id
			WHERE space.space_id = $1::uuid AND space.state <> 'retired' AND provider.state <> 'disabled'
			  AND provider.config_digest = $2 AND provider.requires_disclosure = $3
			FOR SHARE`, space.ID, space.ProviderConfigDigest, space.External)
	})
}

// found says whether a query finds a row. What it is about is for the error.
func found(ctx context.Context, transaction pgx.Tx, what, query string, arguments ...any) (bool, error) {
	err := transaction.QueryRow(ctx, `SELECT true `+query, arguments...).Scan(new(bool))
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check the %s for search by meaning: %w", what, err)
	}
	return true, nil
}

// requirePermissionTx makes sure that a provider may have this photo for search at this
// moment. The function locks the provider and says whether it is still the same.
func requirePermissionTx(ctx context.Context, transaction pgx.Tx, photo Photo, providerID string, sameProvider func() (bool, error)) error {
	// This row also stands for the consents of the library.
	if on, err := found(ctx, transaction, "library", `
		FROM carlina.library_search WHERE library_id = $1::uuid AND enabled FOR SHARE`, photo.permission.LibraryID); err != nil {
		return err
	} else if !on {
		return ErrNotPermitted
	}
	if photo.permission.SourceID != "" {
		if exists, err := found(ctx, transaction, "source", `
			FROM carlina.source_bindings WHERE source_binding_id = $1::uuid FOR SHARE`, photo.permission.SourceID); err != nil {
			return err
		} else if !exists {
			return ErrNotPermitted
		}
	}
	if same, err := sameProvider(); err != nil {
		return err
	} else if !same {
		return ErrProviderConfigChanged
	}
	if same, err := found(ctx, transaction, "photo", `
		FROM carlina.assets AS asset
		WHERE asset.asset_id = $1::uuid AND asset.library_id = $2::uuid AND asset.current_revision_id = $3::uuid
		  AND asset.state = 'active' AND asset.source_attachment_generation = $4
		  AND CASE WHEN $5 = '' THEN asset.source_attachment_generation = 0 AND NOT EXISTS (
				SELECT FROM carlina.source_assets AS attached
				WHERE attached.asset_id = asset.asset_id AND attached.library_id = asset.library_id)
			ELSE EXISTS (
				SELECT FROM carlina.source_assets AS attached
				WHERE attached.asset_id = asset.asset_id AND attached.library_id = asset.library_id
				  AND attached.source_binding_id = NULLIF($5, '')::uuid) END
		FOR SHARE OF asset`, photo.AssetID, photo.permission.LibraryID, photo.RevisionID, photo.attachment, photo.permission.SourceID); err != nil {
		return err
	} else if !same {
		return ErrNotPermitted
	}
	err := access.RequireCurrentAssetSourceAuthority(ctx, transaction, photo.AssetID, photo.permission.LibraryID)
	if errors.Is(err, access.ErrSourceAuthorityLost) {
		return ErrNotPermitted
	}
	if err != nil {
		return err
	}
	allowed, err := permissionsOf(ctx, transaction, providerID, photo.permission.LibraryID)
	if err != nil {
		return err
	}
	if !slices.Contains(allowed, photo.permission) {
		return ErrNotPermitted
	}
	if photo.permission.SourceID == "" {
		return nil
	}
	included, err := source.ProcessingAssetEligibleTx(ctx, transaction, photo.AssetID, photo.permission.LibraryID,
		source.ProcessingSelectionSnapshot{
			SourceBindingID: photo.permission.SourceID, Purpose: source.ProcessingEmbedding,
			Generation: photo.permission.Processing, PolicyID: photo.permission.PolicyID,
		})
	switch {
	case errors.Is(err, source.ErrConflict): // The path does not fit the source.
		return ErrNotPermitted
	case err != nil:
		return err
	case included:
		return nil
	case photo.permission.PolicyID != "":
		return errExcluded
	default:
		return ErrNotPermitted
	}
}

// Open returns the picture of a photo for the model. A photo that the rules for
// search leave out is remembered, so that Missing does not list it again.
func (repository *Repository) Open(ctx context.Context, space Space, photo Photo) (previews.File, error) {
	var picture previews.File
	excluded := false
	err := pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		err := requirePhotoTx(ctx, transaction, space, photo)
		if excluded = errors.Is(err, errExcluded); excluded {
			_, err = transaction.Exec(ctx, `
				INSERT INTO carlina.photo_vectors AS vector (revision_id, space_id, excluded_by)
				SELECT $1::uuid, $2::uuid, `+exclusion+`
				FROM carlina.source_assets AS attached WHERE attached.asset_id = $3::uuid AND `+exclusion+` IS NOT NULL
				ON CONFLICT (revision_id, space_id) DO UPDATE
				SET excluded_by = excluded.excluded_by, failure = NULL, attempts = 0, retry_at = NULL
				WHERE vector.embedding IS NULL`, photo.RevisionID, space.ID, photo.AssetID)
			return err
		}
		if err != nil {
			return err
		}
		picture, err = previews.Find(ctx, transaction, photo.RevisionID, media.PreviewMedium)
		if errors.Is(err, previews.ErrNotFound) {
			return ErrNotPermitted
		}
		return err
	})
	if err == nil && excluded {
		err = errExcluded
	}
	return picture, err
}

// Authorize is the last check before the picture leaves for the provider. It
// does not keep a transaction open while the picture is on its way: that would
// neither stop a request that has been sent nor make it part of the transaction.
func (repository *Repository) Authorize(ctx context.Context, space Space, photo Photo) error {
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		return requirePhotoTx(ctx, transaction, space, photo)
	})
}

// Store saves the vector of a photo. From then on the photo can be found.
func (repository *Repository) Store(ctx context.Context, space Space, photo Photo, vector []float32) error {
	normalized, err := normalizeVector(vector, space.Dimension)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := requirePhotoTx(ctx, transaction, space, photo); err != nil {
			return err
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.photo_vectors (revision_id, space_id, embedding) VALUES ($1::uuid, $2::uuid, $3::halfvec)
			ON CONFLICT (revision_id, space_id) DO UPDATE
			SET embedding = excluded.embedding, failure = NULL, attempts = 0, retry_at = NULL, excluded_by = NULL`,
			photo.RevisionID, space.ID, vectorLiteral(normalized)); err != nil {
			return fmt.Errorf("store the vector of a photo: %w", err)
		}
		return nil
	})
}

// Fail notes that the model could not make a vector of the photo. With again, it
// will get more chances. If the model may not have the photo any more, or its
// provider has changed, the failure means nothing and is forgotten.
func (repository *Repository) Fail(ctx context.Context, space Space, photo Photo, code string, again bool) error {
	attempts := maximumAttempts
	if again {
		attempts = 1
	}
	err := pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := requirePhotoTx(ctx, transaction, space, photo); err != nil {
			return err
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.photo_vectors AS vector (revision_id, space_id, failure, attempts, retry_at)
			VALUES ($1::uuid, $2::uuid, $3::text, $4::smallint, CASE WHEN $6::boolean THEN clock_timestamp() + interval '1 minute' END)
			ON CONFLICT (revision_id, space_id) DO UPDATE
			SET failure = excluded.failure, excluded_by = NULL, attempts = least(vector.attempts + $4::smallint, $5::smallint),
				retry_at = CASE WHEN $6::boolean THEN clock_timestamp() + interval '1 minute' * power(6, least(vector.attempts, 3)) END
			WHERE vector.embedding IS NULL`, photo.RevisionID, space.ID, code, attempts, maximumAttempts, again); err != nil {
			return fmt.Errorf("note that a search model failed: %w", err)
		}
		return nil
	})
	if errors.Is(err, ErrNotPermitted) || errors.Is(err, ErrProviderConfigChanged) {
		return nil
	}
	return err
}

// PictureLost replaces a preview whose file is not in its store.
func (repository *Repository) PictureLost(ctx context.Context, previewID string) error {
	return previews.New(repository.pool, repository.jobs).MissingFile(ctx, previewID)
}
