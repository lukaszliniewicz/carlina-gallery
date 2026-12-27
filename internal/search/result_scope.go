package search

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
)

const (
	defaultExpiredResultScopeCleanupSize = 256
	maximumExpiredResultScopeCleanupSize = 1_024
	maximumActiveResultScopesPerSession  = 32
	resultScopeSerializationBudget       = 2 * time.Second
	resultScopeCreationBudget            = 30 * time.Second
)

// ErrResultScopeUnavailable deliberately conflates unknown, foreign, expired,
// revoked, and incomplete result scopes. It is safe to map to an ordinary
// opaque empty/not-found HTTP response.
var ErrResultScopeUnavailable = errors.New("search result scope is unavailable")

// ResultScopeRepository publishes private frozen semantic frontiers. It keeps
// the old one-shot Service available for callers that have not yet moved to
// opaque result URLs.
type ResultScopeRepository struct {
	pool interface {
		BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
	}
	repository     *Repository
	runtime        TextRuntimeResolver
	now            func() time.Time
	creationBudget time.Duration
}

func NewResultScopeRepository(pool interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}, repository *Repository, runtime TextRuntimeResolver) (*ResultScopeRepository, error) {
	if pool == nil || repository == nil || runtime == nil {
		return nil, fmt.Errorf("search result scope repository dependencies are required")
	}
	return &ResultScopeRepository{pool: pool, repository: repository, runtime: runtime, now: time.Now, creationBudget: resultScopeCreationBudget}, nil
}

func (r *ResultScopeRepository) CreateResultScope(ctx context.Context, input ResultScopeCreateInput) (ResultScope, error) {
	actor, err := normalizeResultScopeActor(input.Actor)
	if err != nil {
		return ResultScope{}, ErrResultScopeUnavailable
	}
	query, err := normalizeResultScopeQuery(input.Query)
	if err != nil {
		return ResultScope{}, ErrInvalidInput
	}
	options, err := normalizeResultScopeOptions(input.Options)
	if err != nil {
		return ResultScope{}, err
	}
	// This opaque nonce is intentionally unrelated to query text. A scope has
	// no idempotency/replay contract, so a deterministic query hash would only
	// create an unnecessary offline dictionary oracle in private storage.
	selector, err := randomResultScopeSelectorDigest()
	if err != nil {
		return ResultScope{}, fmt.Errorf("generate search result selector: %w", err)
	}
	creationBudget := r.creationBudget
	if creationBudget <= 0 {
		creationBudget = resultScopeCreationBudget
	}
	creationCtx, cancel := context.WithTimeout(ctx, creationBudget)
	defer cancel()
	for {
		if err := creationCtx.Err(); err != nil {
			return ResultScope{}, resultScopeCreationContextError(ctx, err)
		}
		// Provider resolution and embedding deliberately inherit the caller's
		// request timeout. They are not database serialization contention and
		// must not be preempted by the short publication retry budget.
		runtime, resolveErr := r.runtime.ResolveTextRuntime(creationCtx)
		if resolveErr != nil || runtime.ActivationGeneration < 1 || runtime.Embedder == nil {
			if resolveErr != nil {
				if creationCtx.Err() != nil {
					return ResultScope{}, resultScopeCreationContextError(ctx, creationCtx.Err())
				}
				return ResultScope{}, resolveErr
			}
			return ResultScope{}, ErrEmbeddingUnavailable
		}
		prepared, prepareErr := r.prepareCandidates(creationCtx, actor.UserID, query, options, runtime)
		if prepareErr != nil {
			if creationCtx.Err() != nil {
				return ResultScope{}, resultScopeCreationContextError(ctx, creationCtx.Err())
			}
			return ResultScope{}, prepareErr
		}
		result, createErr := r.publishPrepared(creationCtx, actor, selector, options, runtime, prepared)
		prepared.clear()
		if createErr == nil {
			return result, nil
		}
		if errors.Is(createErr, ErrProviderConfigChanged) {
			// A runtime activation or binding changed while publication was
			// fenced. Reacquire a current runtime and fresh vectors under the
			// caller context; never reuse a vector across that identity change.
			if creationCtx.Err() != nil {
				return ResultScope{}, resultScopeCreationContextError(ctx, creationCtx.Err())
			}
			continue
		}
		if creationCtx.Err() != nil {
			return ResultScope{}, resultScopeCreationContextError(ctx, creationCtx.Err())
		}
		return ResultScope{}, createErr
	}
}

func resultScopeCreationContextError(caller context.Context, _ error) error {
	if caller.Err() != nil {
		return caller.Err()
	}
	return ErrResultScopeUnavailable
}

// publishPrepared confines the small retry budget to serializable PostgreSQL
// publication. A 40001 repeats only the database work against the already
// prepared immutable binding/vector set; it never calls an external provider.
func (r *ResultScopeRepository) publishPrepared(ctx context.Context, actor ResultScopeActor, selector string, options SearchOptions, runtime TextRuntime, prepared preparedSearchCandidates) (ResultScope, error) {
	publicationCtx, cancel := context.WithTimeout(ctx, resultScopeSerializationBudget)
	defer cancel()
	for attempt := 0; ; attempt++ {
		result, err := r.createOnce(publicationCtx, actor, selector, options, runtime, prepared)
		if err == nil {
			return result, nil
		}
		if errors.Is(err, ErrProviderConfigChanged) {
			return ResultScope{}, ErrProviderConfigChanged
		}
		if !database.IsTransactionConflict(err) {
			if publicationCtx.Err() != nil {
				return ResultScope{}, ErrResultScopeUnavailable
			}
			return ResultScope{}, err
		}
		if err := waitSearchResultScopeRetry(publicationCtx, attempt, selector); err != nil {
			return ResultScope{}, ErrResultScopeUnavailable
		}
	}
}

func normalizeResultScopeOptions(options SearchOptions) (SearchOptions, error) {
	options, err := normalizeSearchOptions(options)
	if err != nil {
		return SearchOptions{}, err
	}
	if len(options.LibraryIDs) > MaximumResultScopeLibraries {
		return SearchOptions{}, ErrInvalidInput
	}
	// Scope creation always fetches the complete bounded candidate frontier;
	// caller paging is relevance-scoped and cannot widen it later.
	options.Limit = MaximumResultScopeItems
	return options, nil
}

func (r *ResultScopeRepository) createOnce(ctx context.Context, actor ResultScopeActor, selector string, options SearchOptions, runtime TextRuntime, prepared preparedSearchCandidates) (ResultScope, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return ResultScope{}, fmt.Errorf("begin search result scope: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	now := r.now().UTC()
	if _, err := purgeExpiredResultScopes(ctx, tx, now, defaultExpiredResultScopeCleanupSize); err != nil {
		return ResultScope{}, fmt.Errorf("purge expired search result scopes: %w", err)
	}
	var sessionID string
	if err := tx.QueryRow(ctx, `SELECT session_id::text FROM carlina.sessions WHERE session_id=$1::uuid AND user_id=$2::uuid FOR UPDATE`, actor.SessionID, actor.UserID).Scan(&sessionID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ResultScope{}, ErrResultScopeUnavailable
		}
		return ResultScope{}, fmt.Errorf("lock search result session: %w", err)
	}
	var active int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM carlina.search_result_scopes WHERE session_id=$1::uuid AND expires_at>$2`, actor.SessionID, now).Scan(&active); err != nil {
		return ResultScope{}, fmt.Errorf("count active search result scopes: %w", err)
	}
	if active >= maximumActiveResultScopesPerSession {
		return ResultScope{}, ErrResultScopeUnavailable
	}
	// Lock the installation witness before any provider/run lookup. Runtime
	// activation takes installation FOR UPDATE before changing those rows, so
	// this preserves the canonical lock order and prevents a stale embedder
	// from publishing a fresh result scope across a cutover.
	if err := lockRuntimeActivationGenerationTx(ctx, tx, runtime.ActivationGeneration); err != nil {
		return ResultScope{}, err
	}

	scopes, err := activeScopesInTransaction(ctx, tx, actor.UserID, options)
	if err != nil {
		return ResultScope{}, err
	}
	if len(scopes) == 0 {
		return ResultScope{}, ErrResultScopeUnavailable
	}
	libraries := make(map[string]struct{}, len(scopes))
	for _, candidate := range scopes {
		libraries[candidate.LibraryID] = struct{}{}
	}
	if len(libraries) > MaximumResultScopeLibraries {
		// An omitted library filter is still bounded. Refuse rather than
		// publishing a silently truncated authority set.
		return ResultScope{}, ErrInvalidInput
	}
	if !sameActiveScopeSet(prepared.scopes, scopes) {
		return ResultScope{}, ErrProviderConfigChanged
	}
	var scope ResultScope
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.search_result_scopes(selector_digest,activation_generation,user_id,session_id,created_at,expires_at)
		SELECT $1,$2,$3::uuid,$4::uuid,$5,LEAST($6, session.idle_expires_at, session.absolute_expires_at)
		FROM carlina.sessions AS session JOIN carlina.users AS gallery_user ON gallery_user.user_id=session.user_id
		WHERE session.session_id=$4::uuid AND session.user_id=$3::uuid AND session.revoked_at IS NULL
		  AND session.idle_expires_at>$5 AND session.absolute_expires_at>$5
		  AND session.auth_revision=gallery_user.auth_revision AND gallery_user.state='active'
		RETURNING result_id::text`, selector, runtime.ActivationGeneration, actor.UserID, actor.SessionID, now, now.Add(ResultScopeTTL)).Scan(&scope.ID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ResultScope{}, ErrResultScopeUnavailable
		}
		return ResultScope{}, fmt.Errorf("create search result scope: %w", err)
	}

	for _, binding := range scopes {
		command, err := tx.Exec(ctx, `
			INSERT INTO carlina.search_result_scope_bindings(result_id,library_id,run_id,space_id,provider_id,provider_config_digest,space_definition_digest)
			SELECT $1::uuid, binding.library_id, binding.run_id, binding.space_id, provider.provider_id, provider.config_digest, space.definition_digest
			FROM carlina.library_embedding_bindings AS binding
			JOIN carlina.embedding_runs AS run ON run.run_id=binding.run_id AND run.library_id=binding.library_id AND run.space_id=binding.space_id AND run.state IN ('ready','ready_partial')
			JOIN carlina.embedding_spaces AS space ON space.space_id=binding.space_id AND space.state='active'
			JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id=space.provider_id AND provider.state='active'
			JOIN carlina.library_memberships AS membership ON membership.library_id=binding.library_id AND membership.user_id=$2::uuid AND membership.state='active'
			WHERE binding.library_id=$3::uuid AND binding.run_id=$4::uuid AND binding.space_id=$5::uuid`, scope.ID, actor.UserID, binding.LibraryID, binding.RunID, binding.Space.ID)
		if err != nil {
			return ResultScope{}, fmt.Errorf("store search result binding: %w", err)
		}
		if command.RowsAffected() != 1 {
			return ResultScope{}, ErrResultScopeUnavailable
		}
	}

	candidates, err := collectPreparedCandidates(ctx, tx, actor.UserID, scopes, prepared.vectors)
	if err != nil {
		return ResultScope{}, err
	}
	for ordinal, candidate := range candidates {
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.search_result_scope_items(result_id,ordinal,asset_id,revision_id,library_id,run_id,space_id) VALUES($1::uuid,$2,$3::uuid,$4::uuid,$5::uuid,$6::uuid,$7::uuid)`, scope.ID, ordinal+1, candidate.AssetID, candidate.RevisionID, candidate.LibraryID, candidate.RunID, candidate.SpaceID); err != nil {
			return ResultScope{}, fmt.Errorf("store search result candidate: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return ResultScope{}, fmt.Errorf("commit search result scope: %w", err)
	}
	return scope, nil
}

type preparedSearchCandidates struct {
	scopes  []ActiveScope
	vectors map[string][]float32
}

func (prepared preparedSearchCandidates) clear() {
	for _, vector := range prepared.vectors {
		clearQueryVector(vector)
	}
}

// prepareCandidates closes its short read transaction before calling the
// external provider. Result publication later re-reads and exactly compares
// active binding identities under the activation/session locks, so a runtime
// or binding change turns into a safe retry rather than holding DB locks while
// an embedder performs network I/O.
func (r *ResultScopeRepository) prepareCandidates(ctx context.Context, userID, query string, options SearchOptions, runtime TextRuntime) (preparedSearchCandidates, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return preparedSearchCandidates{}, fmt.Errorf("begin search result preparation: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	scopes, err := activeScopesInTransaction(ctx, tx, userID, options)
	if err != nil {
		return preparedSearchCandidates{}, err
	}
	if len(scopes) == 0 {
		return preparedSearchCandidates{}, ErrResultScopeUnavailable
	}
	libraries := make(map[string]struct{}, len(scopes))
	for _, scope := range scopes {
		libraries[scope.LibraryID] = struct{}{}
	}
	if len(libraries) > MaximumResultScopeLibraries {
		return preparedSearchCandidates{}, ErrInvalidInput
	}
	if err := tx.Commit(ctx); err != nil {
		return preparedSearchCandidates{}, fmt.Errorf("commit search result preparation: %w", err)
	}
	vectors, err := prepareResultScopeVectors(ctx, scopes, query, runtime.Embedder)
	if err != nil {
		return preparedSearchCandidates{}, err
	}
	prepared := preparedSearchCandidates{scopes: scopes, vectors: vectors}
	return prepared, nil
}

// prepareResultScopeVectors intentionally groups only by the immutable
// provider configuration and space definition—not by library/run binding—so
// one request embeds once even when many libraries share the same space.
func prepareResultScopeVectors(ctx context.Context, scopes []ActiveScope, query string, embedder TextEmbedder) (map[string][]float32, error) {
	vectors := make(map[string][]float32, len(scopes))
	for _, scope := range scopes {
		identity := vectorScopeIdentity(scope)
		if _, exists := vectors[identity]; exists {
			continue
		}
		vector, err := embedder.EmbedText(ctx, scope.Space, query)
		if err != nil {
			for _, existing := range vectors {
				clearQueryVector(existing)
			}
			return nil, fmt.Errorf("embed search result query: %w: %w", ErrEmbeddingUnavailable, err)
		}
		vectors[identity] = vector
	}
	return vectors, nil
}

type rankedCandidate struct {
	Result
	rank int
}

func collectPreparedCandidates(ctx context.Context, tx pgx.Tx, userID string, scopes []ActiveScope, vectors map[string][]float32) ([]rankedCandidate, error) {
	all := make([]rankedCandidate, 0, len(scopes)*MaximumResultScopeItems)
	for _, scope := range scopes {
		vector := vectors[vectorScopeIdentity(scope)]
		if vector == nil {
			return nil, ErrProviderConfigChanged
		}
		results, err := searchExactInTransaction(ctx, tx, userID, scope, vector, MaximumResultScopeItems)
		if err != nil {
			return nil, err
		}
		for rank, result := range results {
			all = append(all, rankedCandidate{Result: result, rank: rank + 1})
		}
	}
	return fuseRankedCandidates(all), nil
}

func activeScopeIdentity(scope ActiveScope) string {
	return strings.Join([]string{scope.LibraryID, scope.RunID, scope.Space.ID, scope.Space.ProviderID, scope.Space.ProviderConfigDigest, scope.Space.DefinitionDigest}, "\x00")
}

func vectorScopeIdentity(scope ActiveScope) string {
	return scope.Space.ProviderConfigDigest + ":" + scope.Space.DefinitionDigest
}

func sameActiveScopeSet(prepared, current []ActiveScope) bool {
	if len(prepared) != len(current) {
		return false
	}
	for index := range prepared {
		if activeScopeIdentity(prepared[index]) != activeScopeIdentity(current[index]) {
			return false
		}
	}
	return true
}

// fuseRankedCandidates implements the versioned rrf-60-v1 contract. A
// logical asset's contribution is summed across its selected bindings; raw
// similarity is deliberately never a cross-space tie breaker. A result row
// still needs one binding FK, so a duplicate's representative is the
// deterministic lowest (run_id, space_id) tuple. Every input is already
// current-revision fenced by searchExactInTransaction, hence the chosen
// representative preserves the exact revision rather than rebinding it.
func fuseRankedCandidates(candidates []rankedCandidate) []rankedCandidate {
	type aggregate struct {
		candidate rankedCandidate
		score     float64
	}
	byAsset := make(map[string]*aggregate, len(candidates))
	for _, candidate := range candidates {
		key := candidate.LibraryID + "\x00" + candidate.AssetID
		entry, exists := byAsset[key]
		if !exists {
			entry = &aggregate{candidate: candidate}
			byAsset[key] = entry
		} else if candidate.RunID < entry.candidate.RunID ||
			(candidate.RunID == entry.candidate.RunID && candidate.SpaceID < entry.candidate.SpaceID) {
			entry.candidate = candidate
		}
		entry.score += 1.0 / float64(60+candidate.rank)
	}
	result := make([]*aggregate, 0, len(byAsset))
	for _, entry := range byAsset {
		result = append(result, entry)
	}
	sort.Slice(result, func(left, right int) bool {
		first, second := result[left], result[right]
		if first.score != second.score {
			return first.score > second.score
		}
		if first.candidate.LibraryID != second.candidate.LibraryID {
			return first.candidate.LibraryID < second.candidate.LibraryID
		}
		if first.candidate.RunID != second.candidate.RunID {
			return first.candidate.RunID < second.candidate.RunID
		}
		if first.candidate.SpaceID != second.candidate.SpaceID {
			return first.candidate.SpaceID < second.candidate.SpaceID
		}
		return first.candidate.AssetID < second.candidate.AssetID
	})
	if len(result) > MaximumResultScopeItems {
		result = result[:MaximumResultScopeItems]
	}
	fused := make([]rankedCandidate, 0, len(result))
	for _, entry := range result {
		fused = append(fused, entry.candidate)
	}
	return fused
}

func randomResultScopeSelectorDigest() (string, error) {
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(nonce[:]), nil
}

func (r *ResultScopeRepository) CleanupExpiredResultScopes(ctx context.Context, maximum int) (int, error) {
	if maximum == 0 {
		maximum = defaultExpiredResultScopeCleanupSize
	}
	if maximum < 1 || maximum > maximumExpiredResultScopeCleanupSize {
		return 0, ErrInvalidInput
	}
	total := 0
	for {
		tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return total, fmt.Errorf("begin search result cleanup: %w", err)
		}
		deleted, err := purgeExpiredResultScopes(ctx, tx, r.now().UTC(), maximum)
		if err != nil {
			tx.Rollback(ctx)
			return total, err
		}
		if err := tx.Commit(ctx); err != nil {
			return total, fmt.Errorf("commit search result cleanup: %w", err)
		}
		total += deleted
		if deleted < maximum {
			return total, nil
		}
	}
}

// ResolveResultTimelineScopeInTransaction revalidates the opaque scope in the
// caller's repeatable-read page transaction. Selector/rank/model details stay
// private; the catalog reader receives only the opaque ID and a cursor digest.
func (r *ResultScopeRepository) ResolveResultTimelineScopeInTransaction(ctx context.Context, tx pgx.Tx, actor ResultScopeActor, resultID string) (ResultTimelineScope, error) {
	actor, err := normalizeResultScopeActor(actor)
	if err != nil || !uuidPattern.MatchString(strings.ToLower(strings.TrimSpace(resultID))) {
		return ResultTimelineScope{}, ErrResultScopeUnavailable
	}
	resultID = strings.ToLower(strings.TrimSpace(resultID))
	var selector string
	err = tx.QueryRow(ctx, `
		SELECT scope.selector_digest
		FROM carlina.search_result_scopes AS scope
		JOIN carlina.sessions AS session ON session.session_id=scope.session_id AND session.user_id=scope.user_id
		JOIN carlina.users AS gallery_user ON gallery_user.user_id=scope.user_id
		WHERE scope.result_id=$1::uuid AND scope.user_id=$2::uuid AND scope.session_id=$3::uuid AND scope.expires_at>$4
		  AND session.revoked_at IS NULL AND session.idle_expires_at>$4 AND session.absolute_expires_at>$4
		  AND session.auth_revision=gallery_user.auth_revision AND gallery_user.state='active'
		  AND EXISTS (SELECT 1 FROM carlina.search_result_scope_bindings binding WHERE binding.result_id=scope.result_id)
		  AND NOT EXISTS (
			SELECT 1 FROM carlina.search_result_scope_bindings AS binding
			LEFT JOIN carlina.library_memberships AS membership
			  ON membership.library_id=binding.library_id AND membership.user_id=scope.user_id AND membership.state='active'
			WHERE binding.result_id=scope.result_id AND membership.library_id IS NULL
		  )`, resultID, actor.UserID, actor.SessionID, r.now().UTC()).Scan(&selector)
	if errors.Is(err, pgx.ErrNoRows) {
		return ResultTimelineScope{}, ErrResultScopeUnavailable
	}
	if err != nil {
		return ResultTimelineScope{}, fmt.Errorf("resolve search result scope: %w", err)
	}
	return ResultTimelineScope{ResultID: resultID, UserID: actor.UserID, SessionID: actor.SessionID, SelectorDigest: selector}, nil
}

func purgeExpiredResultScopes(ctx context.Context, tx pgx.Tx, now time.Time, maximum int) (int, error) {
	command, err := tx.Exec(ctx, `WITH expired AS (SELECT result_id FROM carlina.search_result_scopes WHERE expires_at <= $1 ORDER BY expires_at,result_id LIMIT $2 FOR UPDATE SKIP LOCKED) DELETE FROM carlina.search_result_scopes scope USING expired WHERE scope.result_id=expired.result_id`, now, maximum)
	return int(command.RowsAffected()), err
}

func waitSearchResultScopeRetry(ctx context.Context, attempt int, digest string) error {
	delay := 5 * time.Millisecond << min(attempt, 3)
	if delay > 50*time.Millisecond {
		delay = 50 * time.Millisecond
	}
	delay += time.Duration((int(digest[0])+attempt*17)%11) * time.Millisecond
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func activeScopesInTransaction(ctx context.Context, tx pgx.Tx, userID string, options SearchOptions) ([]ActiveScope, error) {
	rows, err := tx.Query(ctx, `
		SELECT binding.library_id::text, binding.run_id::text, space.space_id::text, provider.provider_id::text,
			provider.provider_key, provider.kind, provider.config_digest, space.space_key, space.version, space.display_name,
			space.model_id, space.model_revision, space.dimension, space.native_dimension, space.normalization, space.distance,
			space.adapter_contract, space.preprocessing_digest, space.input_recipe_key, space.input_format_key,
			space.query_instruction, space.document_instruction, space.definition_digest, space.state, provider.state, space.created_at
		FROM carlina.library_embedding_bindings AS binding
		JOIN carlina.embedding_runs AS run ON run.run_id=binding.run_id AND run.library_id=binding.library_id AND run.space_id=binding.space_id AND run.state IN ('ready','ready_partial')
		JOIN carlina.embedding_spaces AS space ON space.space_id=binding.space_id
		JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id=space.provider_id
		JOIN carlina.library_memberships AS membership ON membership.library_id=binding.library_id AND membership.user_id=$1::uuid AND membership.state='active'
		JOIN carlina.users AS actor ON actor.user_id=$1::uuid AND actor.state='active'
		WHERE (cardinality($2::text[])=0 OR binding.library_id::text=ANY($2::text[]))
		ORDER BY binding.library_id,binding.run_id,binding.space_id`, userID, options.LibraryIDs)
	if err != nil {
		return nil, fmt.Errorf("list active search scope bindings: %w", err)
	}
	defer rows.Close()
	result := make([]ActiveScope, 0)
	for rows.Next() {
		var scope ActiveScope
		if err := rows.Scan(&scope.LibraryID, &scope.RunID, &scope.Space.ID, &scope.Space.ProviderID, &scope.Space.ProviderKey, &scope.Space.ProviderKind, &scope.Space.ProviderConfigDigest, &scope.Space.Key, &scope.Space.Version, &scope.Space.DisplayName, &scope.Space.ModelID, &scope.Space.ModelRevision, &scope.Space.Dimension, &scope.Space.NativeDimension, &scope.Space.Normalization, &scope.Space.Distance, &scope.Space.AdapterContract, &scope.Space.PreprocessingDigest, &scope.Space.InputRecipeKey, &scope.Space.InputFormatKey, &scope.Space.QueryInstruction, &scope.Space.DocumentInstruction, &scope.Space.DefinitionDigest, &scope.Space.State, &scope.ProviderState, &scope.Space.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan active search scope binding: %w", err)
		}
		if scope.Space.State != "active" || scope.ProviderState != "active" {
			return nil, ErrEmbeddingUnavailable
		}
		result = append(result, scope)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active search scope bindings: %w", err)
	}
	return result, nil
}

func searchExactInTransaction(ctx context.Context, tx pgx.Tx, userID string, scope ActiveScope, vector []float32, limit int) ([]Result, error) {
	normalized, err := normalizeVector(vector, scope.Space.Dimension)
	if err != nil {
		return nil, err
	}
	defer clearQueryVector(normalized)
	rows, err := tx.Query(ctx, `
		SELECT embedding.asset_id::text, embedding.revision_id::text, embedding.library_id::text, library.name,
			revision.source_filename, revision.width, revision.height, revision.captured_at, asset.focal_x, asset.focal_y,
			1-(fact.embedding <=> $5::vector) AS similarity
		FROM carlina.asset_embeddings AS embedding
		JOIN carlina.embedding_facts AS fact ON fact.fact_id=embedding.fact_id
		JOIN carlina.library_embedding_bindings AS binding ON binding.library_id=embedding.library_id AND binding.run_id=embedding.run_id AND binding.space_id=embedding.space_id
		JOIN carlina.embedding_runs AS run ON run.run_id=embedding.run_id AND run.state IN ('ready','ready_partial')
		JOIN carlina.assets AS asset ON asset.asset_id=embedding.asset_id AND asset.library_id=embedding.library_id AND asset.current_revision_id=embedding.revision_id AND asset.state='active'
		`+embeddingRevisionJoinSQL+`
		JOIN carlina.blobs AS current_revision_blob ON current_revision_blob.blob_id=revision.blob_id AND current_revision_blob.library_id=revision.library_id AND current_revision_blob.state='available'
		JOIN carlina.libraries AS library ON library.library_id=embedding.library_id
		JOIN carlina.library_memberships AS membership ON membership.library_id=embedding.library_id AND membership.user_id=$1::uuid AND membership.state='active'
		JOIN carlina.users AS actor ON actor.user_id=$1::uuid AND actor.state='active'
		WHERE embedding.library_id=$2::uuid AND embedding.run_id=$3::uuid AND embedding.space_id=$4::uuid
		  AND `+access.CurrentAssetSourceVisibilitySQL+`
		ORDER BY fact.embedding <=> $5::vector, embedding.asset_id LIMIT $6`, userID, scope.LibraryID, scope.RunID, scope.Space.ID, vectorLiteral(normalized), limit)
	if err != nil {
		return nil, fmt.Errorf("query search result candidate: %w", err)
	}
	defer rows.Close()
	result := make([]Result, 0, limit)
	for rows.Next() {
		var row Result
		if err := rows.Scan(&row.AssetID, &row.RevisionID, &row.LibraryID, &row.LibraryName, &row.Filename, &row.Width, &row.Height, &row.CapturedAt, &row.FocalX, &row.FocalY, &row.Similarity); err != nil {
			return nil, fmt.Errorf("scan search result candidate: %w", err)
		}
		row.RunID, row.SpaceID = scope.RunID, scope.Space.ID
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate search result candidate: %w", err)
	}
	return result, nil
}
