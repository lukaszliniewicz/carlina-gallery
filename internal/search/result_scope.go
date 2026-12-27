package search

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	defaultExpiredResultScopeCleanupSize = 256
	maximumExpiredResultScopeCleanupSize = 1_024
	// maximumResultScopesPerSession is how many searches a session can go back to.
	maximumResultScopesPerSession = 32
	resultScopeCreationBudget     = 30 * time.Second
)

// ErrResultScopeUnavailable deliberately conflates unknown, foreign, expired,
// and revoked result scopes. It is safe to map to an ordinary opaque
// empty/not-found HTTP response.
var ErrResultScopeUnavailable = errors.New("search result scope is unavailable")

// ResultScopeRepository searches, and keeps the photos that were found. They
// belong to the session and go with it.
type ResultScopeRepository struct {
	pool interface {
		BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
	}
	embedder TextEmbedder
	now      func() time.Time
}

func NewResultScopeRepository(pool interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}, embedder TextEmbedder) (*ResultScopeRepository, error) {
	if pool == nil || embedder == nil {
		return nil, fmt.Errorf("search result scope repository dependencies are required")
	}
	return &ResultScopeRepository{pool: pool, embedder: embedder, now: time.Now}, nil
}

// CreateResultScope finds the photos that fit a text best.
func (r *ResultScopeRepository) CreateResultScope(ctx context.Context, input ResultScopeCreateInput) (ResultScope, error) {
	actor, err := normalizeResultScopeActor(input.Actor)
	if err != nil {
		return ResultScope{}, ErrResultScopeUnavailable
	}
	query, err := normalizeResultScopeQuery(input.Query)
	if err != nil {
		return ResultScope{}, ErrInvalidInput
	}
	options, err := normalizeSearchOptions(input.Options)
	if err != nil || len(options.LibraryIDs) > maximumResultScopeLibraries {
		return ResultScope{}, ErrInvalidInput
	}
	creation, cancel := context.WithTimeout(ctx, resultScopeCreationBudget)
	defer cancel()
	for {
		result, err := r.create(creation, actor, query, options)
		switch {
		case err == nil:
			return result, nil
		case ctx.Err() != nil:
			return ResultScope{}, ctx.Err()
		case creation.Err() != nil:
			return ResultScope{}, ErrResultScopeUnavailable
		case !errors.Is(err, ErrProviderConfigChanged):
			return ResultScope{}, err
		}
		// The model changed while the text was on its way. Its vector only fits
		// the vectors of its own model, so the new one is asked.
	}
}

// create asks the model with no transaction open, and then searches.
func (r *ResultScopeRepository) create(ctx context.Context, actor ResultScopeActor, query string, options SearchOptions) (ResultScope, error) {
	var space Space
	if err := pgx.BeginTxFunc(ctx, r.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(transaction pgx.Tx) error {
		var err error
		if space, err = searchSpace(ctx, transaction); err != nil {
			return err
		}
		_, err = searchedLibraries(ctx, transaction, space, actor.UserID, options)
		return err
	}); err != nil {
		return ResultScope{}, err
	}
	vector, err := r.embedder.EmbedText(ctx, space, query)
	if err != nil {
		return ResultScope{}, fmt.Errorf("embed search result query: %w: %w", ErrEmbeddingUnavailable, err)
	}
	defer clearQueryVector(vector)

	var result ResultScope
	err = pgx.BeginTxFunc(ctx, r.pool, pgx.TxOptions{}, func(transaction pgx.Tx) error {
		current, err := searchSpace(ctx, transaction)
		if err != nil {
			return err
		}
		if current.ID != space.ID || current.ProviderConfigDigest != space.ProviderConfigDigest {
			return ErrProviderConfigChanged
		}
		libraries, err := searchedLibraries(ctx, transaction, space, actor.UserID, options)
		if err != nil {
			return err
		}
		found, err := nearestPhotos(ctx, transaction, space, libraries, vector, MaximumResults)
		if err != nil {
			return err
		}
		result, err = r.save(ctx, transaction, actor, found)
		return err
	})
	return result, err
}

// searchedLibraries returns the libraries of the user that can be searched. An
// external model gets the text of a search only if one of them has allowed it, at
// the address and with the key that it has now.
func searchedLibraries(ctx context.Context, transaction pgx.Tx, space Space, userID string, options SearchOptions) ([]string, error) {
	rows, err := transaction.Query(ctx, `
		SELECT setting.library_id::text
		FROM carlina.library_search AS setting
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = setting.library_id AND membership.user_id = $1::uuid AND membership.state = 'active'
		JOIN carlina.users AS actor ON actor.user_id = membership.user_id AND actor.state = 'active'
		WHERE setting.enabled AND (cardinality($2::text[]) = 0 OR setting.library_id::text = ANY($2::text[]))
		  AND (NOT $3 OR EXISTS (
			SELECT FROM carlina.search_approvals AS approval
			WHERE approval.library_id = setting.library_id AND approval.space_id = $4::uuid AND approval.provider_config_digest = $5))`,
		userID, options.LibraryIDs, space.External, space.ID, space.ProviderConfigDigest)
	if err != nil {
		return nil, fmt.Errorf("list libraries to search: %w", err)
	}
	libraries, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("list libraries to search: %w", err)
	}
	if len(libraries) == 0 {
		return nil, ErrResultScopeUnavailable
	}
	return libraries, nil
}

// foundPhoto is one photo that a search found.
type foundPhoto struct{ AssetID, RevisionID, LibraryID string }

// nearestPhotos compares the text with all vectors, and then looks at the photos
// behind the nearest ones only: whether they are in one of the libraries, and may
// be seen. If too few are left, it goes on with more.
func nearestPhotos(ctx context.Context, transaction pgx.Tx, space Space, libraries []string, vector []float32, limit int) ([]foundPhoto, error) {
	normalized, err := normalizeVector(vector, space.Dimension)
	if err != nil {
		return nil, err
	}
	defer clearQueryVector(normalized)
	for candidates := 20 * limit; ; candidates *= 30 {
		var compared int
		var found []foundPhoto
		rows, err := transaction.Query(ctx, `
			WITH nearest AS MATERIALIZED (
				SELECT revision_id, embedding <=> $3::halfvec AS distance
				FROM carlina.photo_vectors WHERE space_id = $1::uuid AND embedding IS NOT NULL
				ORDER BY distance, revision_id LIMIT $4
			), found AS (
				SELECT asset.asset_id, asset.current_revision_id, asset.library_id, asset.distance
				FROM (
					SELECT asset.asset_id, asset.current_revision_id, asset.library_id, revision.blob_id, nearest.distance
					FROM nearest
					JOIN carlina.asset_revisions AS revision ON revision.revision_id = nearest.revision_id AND revision.state = 'ready'
					JOIN carlina.assets AS asset ON asset.asset_id = revision.asset_id AND asset.current_revision_id = revision.revision_id
					WHERE asset.state = 'active' AND asset.library_id = ANY($2::uuid[])
					ORDER BY nearest.distance, asset.asset_id
				) AS asset
				WHERE `+visible+` ORDER BY asset.distance, asset.asset_id LIMIT $5
			)
			SELECT compared, COALESCE(asset_id::text, ''), COALESCE(current_revision_id::text, ''), COALESCE(library_id::text, '')
			FROM (SELECT count(*) AS compared FROM nearest) AS size LEFT JOIN found ON true
			ORDER BY distance, asset_id`, space.ID, libraries, vectorLiteral(normalized), candidates, limit)
		if err != nil {
			return nil, fmt.Errorf("search photos: %w", err)
		}
		var photo foundPhoto
		if _, err := pgx.ForEachRow(rows, []any{&compared, &photo.AssetID, &photo.RevisionID, &photo.LibraryID}, func() error {
			if photo.AssetID != "" {
				found = append(found, photo)
			}
			return nil
		}); err != nil {
			return nil, fmt.Errorf("search photos: %w", err)
		}
		if len(found) == limit || compared < candidates {
			return found, nil
		}
	}
}

// save keeps the found photos until the session ends, and forgets the oldest
// searches of a session that has too many.
func (r *ResultScopeRepository) save(ctx context.Context, transaction pgx.Tx, actor ResultScopeActor, found []foundPhoto) (ResultScope, error) {
	// The selector has nothing to do with the text of the search, which is never
	// stored, not even as a hash that somebody could guess.
	selector, err := randomResultScopeSelectorDigest()
	if err != nil {
		return ResultScope{}, fmt.Errorf("generate search result selector: %w", err)
	}
	now := r.now().UTC()
	var scope ResultScope
	err = transaction.QueryRow(ctx, `
		INSERT INTO carlina.search_result_scopes (selector_digest, user_id, session_id, created_at, expires_at)
		SELECT $1, session.user_id, session.session_id, $4, session.absolute_expires_at
		FROM carlina.sessions AS session
		JOIN carlina.users AS gallery_user ON gallery_user.user_id = session.user_id
		WHERE session.session_id = $3::uuid AND session.user_id = $2::uuid AND session.revoked_at IS NULL
		  AND session.idle_expires_at > $4 AND session.absolute_expires_at > $4
		  AND session.auth_revision = gallery_user.auth_revision AND gallery_user.state = 'active'
		FOR UPDATE OF session
		RETURNING result_id::text`, selector, actor.UserID, actor.SessionID, now).Scan(&scope.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ResultScope{}, ErrResultScopeUnavailable
	}
	if err != nil {
		return ResultScope{}, fmt.Errorf("create search result scope: %w", err)
	}
	columns := [3][]string{}
	for _, photo := range found {
		columns[0] = append(columns[0], photo.AssetID)
		columns[1] = append(columns[1], photo.RevisionID)
		columns[2] = append(columns[2], photo.LibraryID)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.search_result_scope_items (result_id, ordinal, asset_id, revision_id, library_id)
		SELECT $1::uuid, ordinal, asset_id, revision_id, library_id
		FROM unnest($2::uuid[], $3::uuid[], $4::uuid[]) WITH ORDINALITY AS found (asset_id, revision_id, library_id, ordinal)`,
		scope.ID, columns[0], columns[1], columns[2]); err != nil {
		return ResultScope{}, fmt.Errorf("store search result: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		DELETE FROM carlina.search_result_scopes WHERE result_id IN (
			SELECT result_id FROM carlina.search_result_scopes WHERE session_id = $1::uuid
			ORDER BY created_at DESC, result_id OFFSET $2
			FOR UPDATE SKIP LOCKED)`, actor.SessionID, maximumResultScopesPerSession); err != nil {
		return ResultScope{}, fmt.Errorf("forget old search results: %w", err)
	}
	return scope, nil
}

func randomResultScopeSelectorDigest() (string, error) {
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(nonce[:]), nil
}

// CleanupExpiredResultScopes removes the results of sessions that have ended.
func (r *ResultScopeRepository) CleanupExpiredResultScopes(ctx context.Context, maximum int) (int, error) {
	if maximum == 0 {
		maximum = defaultExpiredResultScopeCleanupSize
	}
	if maximum < 1 || maximum > maximumExpiredResultScopeCleanupSize {
		return 0, ErrInvalidInput
	}
	total := 0
	for {
		var deleted int
		if err := pgx.BeginTxFunc(ctx, r.pool, pgx.TxOptions{}, func(transaction pgx.Tx) error {
			command, err := transaction.Exec(ctx, `
				DELETE FROM carlina.search_result_scopes WHERE result_id IN (
					SELECT result_id FROM carlina.search_result_scopes WHERE expires_at <= $1
					ORDER BY expires_at, result_id LIMIT $2 FOR UPDATE SKIP LOCKED)`, r.now().UTC(), maximum)
			deleted = int(command.RowsAffected())
			return err
		}); err != nil {
			return total, fmt.Errorf("clean up search results: %w", err)
		}
		total += deleted
		if deleted < maximum {
			return total, nil
		}
	}
}

// ResolveResultTimelineScopeInTransaction revalidates the opaque scope in the
// caller's repeatable-read page transaction. The catalog reader receives only
// the opaque ID and a cursor digest, and checks every photo itself.
func (r *ResultScopeRepository) ResolveResultTimelineScopeInTransaction(ctx context.Context, tx pgx.Tx, actor ResultScopeActor, resultID string) (ResultTimelineScope, error) {
	actor, err := normalizeResultScopeActor(actor)
	resultID = strings.ToLower(strings.TrimSpace(resultID))
	if err != nil || !uuidPattern.MatchString(resultID) {
		return ResultTimelineScope{}, ErrResultScopeUnavailable
	}
	var selector string
	err = tx.QueryRow(ctx, `
		SELECT scope.selector_digest
		FROM carlina.search_result_scopes AS scope
		JOIN carlina.sessions AS session ON session.session_id=scope.session_id AND session.user_id=scope.user_id
		JOIN carlina.users AS gallery_user ON gallery_user.user_id=scope.user_id
		WHERE scope.result_id=$1::uuid AND scope.user_id=$2::uuid AND scope.session_id=$3::uuid AND scope.expires_at>$4
		  AND session.revoked_at IS NULL AND session.idle_expires_at>$4 AND session.absolute_expires_at>$4
		  AND session.auth_revision=gallery_user.auth_revision AND gallery_user.state='active'`,
		resultID, actor.UserID, actor.SessionID, r.now().UTC()).Scan(&selector)
	if errors.Is(err, pgx.ErrNoRows) {
		return ResultTimelineScope{}, ErrResultScopeUnavailable
	}
	if err != nil {
		return ResultTimelineScope{}, fmt.Errorf("resolve search result scope: %w", err)
	}
	return ResultTimelineScope{ResultID: resultID, UserID: actor.UserID, SessionID: actor.SessionID, SelectorDigest: selector}, nil
}

func clearQueryVector(vector []float32) {
	clear(vector)
}
