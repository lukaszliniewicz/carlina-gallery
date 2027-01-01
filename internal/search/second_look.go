package search

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/consents"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

// Looking is a person who lets a provider look again at the results of a search.
type Looking struct {
	Actor
	// Provider and Digest are the key and the address of the provider.
	Provider, Digest string
	// Album is the library of the smart album that the words come from, if they do.
	Album string
}

// LookLibraries returns those of a person's libraries whose photos and searches a provider
// for a second look may have, all of them or a part. The first look decides about the
// libraries in the same way.
func (repository *Repository) LookLibraries(ctx context.Context, userID, provider, digest string) ([]string, error) {
	_, libraries, err := lookLibraries(ctx, repository.pool, userID, provider, digest)
	return libraries, err
}

func lookLibraries(ctx context.Context, database querier, userID, provider, digest string) (Space, []string, error) {
	found, err := lookProvider(ctx, database, provider, digest)
	if err != nil {
		return Space{}, nil, err
	}
	libraries, err := searchedLibraries(ctx, database, found, userID)
	return found, libraries, err
}

// lookProvider returns a space that has only what belongs to the provider.
func lookProvider(ctx context.Context, database querier, provider, digest string) (Space, error) {
	var found Space
	err := database.QueryRow(ctx, `
		SELECT provider_id::text, requires_disclosure FROM carlina.embedding_provider_profiles
		WHERE provider_key = $1 AND config_digest = $2 AND kind = 'second_look' AND state <> 'disabled'`, provider, digest).Scan(&found.ProviderID, &found.External)
	if errors.Is(err, pgx.ErrNoRows) {
		return Space{}, ErrProviderConfigChanged
	}
	if err != nil {
		return Space{}, fmt.Errorf("find a provider for a second look: %w", err)
	}
	return found, nil
}

// ToLookAt returns those of some photos that the provider may have, in the same order. What
// the folder rules say about a single photo, only AuthorizeLook knows.
func (repository *Repository) ToLookAt(ctx context.Context, looking Looking, assetIDs []string) ([]Photo, error) {
	var photos []Photo
	err := pgx.BeginTxFunc(ctx, repository.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(transaction pgx.Tx) error {
		provider, libraries, err := lookLibraries(ctx, transaction, looking.UserID, looking.Provider, looking.Digest)
		if err != nil || looking.Album != "" && !slices.Contains(libraries, looking.Album) {
			return err
		}
		allowed, err := permissionsOf(ctx, transaction, provider.ProviderID, "")
		if err != nil {
			return err
		}
		rows, _ := transaction.Query(ctx, `
			SELECT asset.asset_id::text, asset.current_revision_id::text, asset.source_attachment_generation,
				asset.library_id::text, COALESCE(attached.source_binding_id::text, '')
			FROM unnest($1::uuid[]) WITH ORDINALITY AS wanted (asset_id, position)
			JOIN carlina.assets AS asset ON asset.asset_id = wanted.asset_id AND asset.state = 'active' AND asset.library_id = ANY($2::uuid[])
			LEFT JOIN carlina.source_assets AS attached ON attached.asset_id = asset.asset_id AND attached.library_id = asset.library_id
			ORDER BY wanted.position`, assetIDs, libraries)
		var photo Photo
		var libraryID, sourceID string
		_, err = pgx.ForEachRow(rows, []any{&photo.AssetID, &photo.RevisionID, &photo.attachment, &libraryID, &sourceID}, func() error {
			index := slices.IndexFunc(allowed, func(one consents.Part) bool { return one.LibraryID == libraryID && one.SourceID == sourceID })
			if index >= 0 {
				photo.permission = allowed[index]
				photos = append(photos, photo)
			}
			return nil
		})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list photos for a second look: %w", err)
	}
	return photos, nil
}

// AuthorizeLook is the last check before a photo and the words of a search leave for the
// provider: the person is signed in and sees the photo, and the provider may have both. The
// error is ErrNotPermitted if it is only about this photo.
func (repository *Repository) AuthorizeLook(ctx context.Context, looking Looking, photo Photo) error {
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := access.RequireSession(ctx, transaction, looking.UserID, looking.SessionID); err != nil {
			return err
		}
		// Whoever changes a provider holds this row as well, so nobody waits for each other.
		if _, err := transaction.Exec(ctx, `SELECT FROM carlina.installation WHERE singleton FOR SHARE`); err != nil {
			return fmt.Errorf("lock the models for a second look: %w", err)
		}
		provider, err := lookProvider(ctx, transaction, looking.Provider, looking.Digest)
		if err != nil {
			return err
		}
		if seen, err := photolist.See(ctx, transaction, looking.UserID, []string{photo.AssetID}); err != nil {
			return err
		} else if len(seen) == 0 {
			return ErrNotPermitted
		}
		if err := requirePermissionTx(ctx, transaction, photo, provider.ProviderID, func() (bool, error) {
			return found(ctx, transaction, "provider", `
				FROM carlina.embedding_provider_profiles
				WHERE provider_id = $1::uuid AND state <> 'disabled' AND config_digest = $2 AND requires_disclosure = $3
				FOR SHARE`, provider.ProviderID, looking.Digest, provider.External)
		}); err != nil {
			return err
		}
		// Now nobody can take back a consent until the transaction ends. The words belong to
		// the library of the photo, and to that of the album that has them.
		libraries, err := searchedLibraries(ctx, transaction, provider, looking.UserID)
		if err != nil {
			return err
		}
		if !slices.Contains(libraries, photo.permission.LibraryID) || looking.Album != "" && !slices.Contains(libraries, looking.Album) {
			return ErrNotPermitted
		}
		return nil
	})
}
