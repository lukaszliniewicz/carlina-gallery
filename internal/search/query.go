package search

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
)

func (repository *Repository) ActiveScopes(ctx context.Context, userID string,
	options SearchOptions,
) ([]ActiveScope, error) {
	if !uuidPattern.MatchString(userID) {
		return nil, ErrInvalidInput
	}
	options, err := normalizeSearchOptions(options)
	if err != nil {
		return nil, err
	}
	rows, err := repository.pool.Query(ctx, `
		SELECT binding.library_id::text, binding.run_id::text,
			space.space_id::text, provider.provider_id::text, provider.provider_key,
			provider.kind, provider.config_digest, space.space_key, space.version, space.display_name,
			space.model_id, space.model_revision, space.dimension, space.native_dimension,
			space.normalization, space.distance, space.adapter_contract,
			space.preprocessing_digest, space.input_recipe_key, space.input_format_key,
			space.query_instruction, space.document_instruction, space.definition_digest,
			space.state, provider.state, space.created_at
		FROM carlina.library_embedding_bindings AS binding
		JOIN carlina.embedding_runs AS run
		  ON run.run_id = binding.run_id AND run.library_id = binding.library_id
		 AND run.space_id = binding.space_id AND run.state IN ('ready', 'ready_partial')
		JOIN carlina.embedding_spaces AS space ON space.space_id = binding.space_id
		JOIN carlina.embedding_provider_profiles AS provider
		  ON provider.provider_id = space.provider_id
		LEFT JOIN carlina.library_memberships AS membership
		  ON membership.library_id = binding.library_id
		 AND membership.user_id = $1::uuid AND membership.state = 'active'
		JOIN carlina.users AS actor
		  ON actor.user_id = $1::uuid AND actor.state = 'active'
		WHERE (cardinality($2::text[]) = 0 OR binding.library_id::text = ANY($2::text[]))
		  AND (actor.system_role = 'admin' OR membership.user_id IS NOT NULL)
		ORDER BY binding.library_id
	`, userID, options.LibraryIDs)
	if err != nil {
		return nil, fmt.Errorf("list active embedding scopes: %w", err)
	}
	defer rows.Close()
	result := make([]ActiveScope, 0)
	for rows.Next() {
		var scope ActiveScope
		if err := rows.Scan(&scope.LibraryID, &scope.RunID,
			&scope.Space.ID, &scope.Space.ProviderID, &scope.Space.ProviderKey,
			&scope.Space.ProviderKind, &scope.Space.ProviderConfigDigest,
			&scope.Space.Key, &scope.Space.Version,
			&scope.Space.DisplayName, &scope.Space.ModelID, &scope.Space.ModelRevision,
			&scope.Space.Dimension, &scope.Space.NativeDimension,
			&scope.Space.Normalization, &scope.Space.Distance, &scope.Space.AdapterContract,
			&scope.Space.PreprocessingDigest, &scope.Space.InputRecipeKey,
			&scope.Space.InputFormatKey, &scope.Space.QueryInstruction,
			&scope.Space.DocumentInstruction, &scope.Space.DefinitionDigest,
			&scope.Space.State, &scope.ProviderState, &scope.Space.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan active embedding scope: %w", err)
		}
		result = append(result, scope)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active embedding scopes: %w", err)
	}
	for _, scope := range result {
		if scope.Space.State != "active" || scope.ProviderState != "active" {
			return nil, ErrEmbeddingUnavailable
		}
	}
	return result, nil
}

func (repository *Repository) SearchExact(ctx context.Context, userID string, scope ActiveScope,
	vector []float32, limit int,
) ([]Result, error) {
	if !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(scope.LibraryID) ||
		!uuidPattern.MatchString(scope.RunID) || !uuidPattern.MatchString(scope.Space.ID) {
		return nil, ErrInvalidInput
	}
	if limit == 0 {
		limit = DefaultSearchLimit
	}
	if limit < 1 || limit > MaximumSearchLimit {
		return nil, ErrInvalidInput
	}
	normalized, err := normalizeVector(vector, scope.Space.Dimension)
	if err != nil {
		return nil, err
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin exact search: %w", err)
	}
	defer rollback(transaction)
	rows, err := transaction.Query(ctx, `
		SELECT embedding.asset_id::text, embedding.revision_id::text,
			embedding.library_id::text, library.name, revision.source_filename,
			revision.width, revision.height, revision.captured_at,
			asset.focal_x, asset.focal_y,
			1 - (fact.embedding <=> $5::vector) AS similarity
		FROM carlina.asset_embeddings AS embedding
		JOIN carlina.embedding_facts AS fact ON fact.fact_id = embedding.fact_id
		JOIN carlina.library_embedding_bindings AS binding
		  ON binding.library_id = embedding.library_id
		 AND binding.run_id = embedding.run_id AND binding.space_id = embedding.space_id
		JOIN carlina.embedding_runs AS run
		  ON run.run_id = embedding.run_id AND run.state IN ('ready', 'ready_partial')
		JOIN carlina.assets AS asset
		  ON asset.asset_id = embedding.asset_id AND asset.library_id = embedding.library_id
		 AND asset.current_revision_id = embedding.revision_id AND asset.state = 'active'
		`+embeddingRevisionJoinSQL+`
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id
		 AND current_revision_blob.library_id = revision.library_id
		JOIN carlina.libraries AS library ON library.library_id = embedding.library_id
		LEFT JOIN carlina.library_memberships AS membership
		  ON membership.library_id = embedding.library_id
		 AND membership.user_id = $1::uuid AND membership.state = 'active'
		JOIN carlina.users AS actor
		  ON actor.user_id = $1::uuid AND actor.state = 'active'
		WHERE embedding.library_id = $2::uuid AND embedding.run_id = $3::uuid
		  AND embedding.space_id = $4::uuid
		  AND (actor.system_role = 'admin' OR membership.user_id IS NOT NULL)
		  AND `+access.CurrentAssetSourceVisibilitySQL+`
		ORDER BY fact.embedding <=> $5::vector, embedding.asset_id
		LIMIT $6
	`, userID, scope.LibraryID, scope.RunID, scope.Space.ID,
		vectorLiteral(normalized), limit)
	if err != nil {
		return nil, fmt.Errorf("query semantic embedding results: %w", err)
	}
	results := make([]Result, 0, limit)
	for rows.Next() {
		var result Result
		var capturedAt sql.NullTime
		if err := rows.Scan(&result.AssetID, &result.RevisionID, &result.LibraryID,
			&result.LibraryName, &result.Filename, &result.Width, &result.Height,
			&capturedAt, &result.FocalX, &result.FocalY, &result.Similarity); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan semantic embedding result: %w", err)
		}
		if capturedAt.Valid {
			value := capturedAt.Time
			result.CapturedAt = &value
		}
		result.SpaceID = scope.Space.ID
		result.RunID = scope.RunID
		result.RankScore = 1.0 / float64(60+len(results)+1)
		result.Derivatives = make([]Derivative, 0)
		results = append(results, result)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate semantic embedding results: %w", err)
	}
	rows.Close()
	if err := transaction.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit exact search: %w", err)
	}
	if err := repository.loadSearchDerivatives(ctx, results); err != nil {
		return nil, err
	}
	return results, nil
}

func (repository *Repository) loadSearchDerivatives(ctx context.Context, results []Result) error {
	if len(results) == 0 {
		return nil
	}
	revisionIDs := make([]string, 0, len(results))
	resultByRevision := make(map[string]int, len(results))
	for index := range results {
		revisionIDs = append(revisionIDs, results[index].RevisionID)
		resultByRevision[results[index].RevisionID] = index
	}
	rows, err := repository.pool.Query(ctx, `
		SELECT DISTINCT ON (derivative.revision_id, recipe.recipe_key, format.format_key)
			derivative.revision_id::text, derivative.derivative_id::text,
			recipe.recipe_key, format.format_key, format.media_type,
			derivative.output_width, derivative.output_height, blob.byte_length
		FROM carlina.derivatives AS derivative
		JOIN carlina.assets AS asset
		  ON asset.asset_id = derivative.asset_id
		 AND asset.library_id = derivative.library_id
		 AND asset.current_revision_id = derivative.revision_id
		 AND asset.focal_revision = derivative.source_focal_revision
		JOIN carlina.blobs AS blob
		  ON blob.blob_id = derivative.blob_id AND blob.library_id = derivative.library_id
		 AND blob.purpose = 'derivative' AND blob.state = 'available'
		JOIN carlina.libraries AS library ON library.library_id = derivative.library_id
		JOIN carlina.library_derivative_policy_executable_current AS binding
		  ON binding.library_id = library.library_id
		 AND binding.binding_id = derivative.derivative_policy_binding_id
		 AND binding.generation = derivative.derivative_policy_binding_generation
		JOIN carlina.derivative_variants AS variant
		  ON variant.variant_id = derivative.variant_id AND variant.policy_id = binding.policy_id
		JOIN carlina.derivative_recipes AS recipe
		  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
		JOIN carlina.derivative_formats AS format
		  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
		WHERE derivative.revision_id = ANY($1::uuid[])
		  AND asset.state = 'active'
		ORDER BY derivative.revision_id, recipe.recipe_key, format.format_key,
			derivative.generation DESC, derivative.completed_at DESC
	`, revisionIDs)
	if err != nil {
		return fmt.Errorf("query semantic result derivatives: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var revisionID string
		var derivative Derivative
		if err := rows.Scan(&revisionID, &derivative.ID, &derivative.Recipe,
			&derivative.Format, &derivative.MediaType, &derivative.Width,
			&derivative.Height, &derivative.Bytes); err != nil {
			return fmt.Errorf("scan semantic result derivative: %w", err)
		}
		if index, exists := resultByRevision[revisionID]; exists {
			results[index].Derivatives = append(results[index].Derivatives, derivative)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate semantic result derivatives: %w", err)
	}
	return nil
}

func (repository *Repository) ActiveRunForLibrary(ctx context.Context, userID,
	libraryID string,
) (ActiveScope, error) {
	scopes, err := repository.ActiveScopes(ctx, userID, SearchOptions{LibraryIDs: []string{libraryID}, Limit: 1})
	if err != nil {
		return ActiveScope{}, err
	}
	if len(scopes) == 0 {
		return ActiveScope{}, ErrNotFound
	}
	return scopes[0], nil
}
