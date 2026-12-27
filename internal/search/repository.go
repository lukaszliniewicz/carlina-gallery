package search

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

type Repository struct {
	pool *pgxpool.Pool
	jobs *jobs.Repository
}

func NewRepository(pool *pgxpool.Pool, jobRepository *jobs.Repository) (*Repository, error) {
	if pool == nil || jobRepository == nil {
		return nil, fmt.Errorf("semantic-search repository requires database and job repositories")
	}
	return &Repository{pool: pool, jobs: jobRepository}, nil
}

// SaveProviderTx makes a provider that has just passed its test, and the given
// spaces of it, available for new work. Other spaces of this provider retire
// and keep their vectors. Other providers are left alone, so their work goes on.
func (repository *Repository) SaveProviderTx(ctx context.Context, transaction pgx.Tx,
	provider ProviderDefinition, spaces []SpaceDefinition,
) error {
	provider, err := normalizeProviderDefinition(provider)
	if err != nil {
		return err
	}
	// Everything that touches a provider and its spaces locks the provider first.
	var providerID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.embedding_provider_profiles (
			provider_key, kind, display_name, config_digest, capabilities, requires_disclosure,
			state, last_probe_at, last_probe_status
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6, 'active', clock_timestamp(), 'ok')
		ON CONFLICT (provider_key) DO UPDATE
		SET kind = EXCLUDED.kind, display_name = EXCLUDED.display_name, config_digest = EXCLUDED.config_digest,
			capabilities = EXCLUDED.capabilities, requires_disclosure = EXCLUDED.requires_disclosure,
			state = EXCLUDED.state, last_probe_at = EXCLUDED.last_probe_at,
			last_probe_status = EXCLUDED.last_probe_status,
			last_seen_at = clock_timestamp(), updated_at = clock_timestamp()
		RETURNING provider_id::text
	`, provider.Key, provider.Kind, provider.DisplayName, provider.ConfigDigest,
		[]byte(provider.Capabilities), provider.RequiresDisclosure).Scan(&providerID); err != nil {
		return fmt.Errorf("save embedding provider %q: %w", provider.Key, err)
	}
	spaceIDs := make([]string, 0, len(spaces))
	for _, space := range spaces {
		space, err := normalizeSpaceDefinition(space)
		if err != nil {
			return err
		}
		if space.ProviderKey != provider.Key {
			return fmt.Errorf("%w: space belongs to another provider", ErrInvalidInput)
		}
		var spaceID string
		err = transaction.QueryRow(ctx, `
			INSERT INTO carlina.embedding_spaces AS stored (
				provider_id, space_key, version, display_name, model_id,
				model_revision, dimension, native_dimension, adapter_contract,
				preprocessing_digest, input_recipe_key, input_format_key,
				query_instruction, document_instruction, definition_digest, state
			) VALUES (
				$1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, 'active'
			)
			ON CONFLICT (provider_id, space_key, version) DO UPDATE
			SET state = 'active', problem = '', last_seen_at = clock_timestamp(), updated_at = clock_timestamp()
			WHERE stored.definition_digest = EXCLUDED.definition_digest
			RETURNING space_id::text
		`, providerID, space.Key, space.Version, space.DisplayName,
			space.ModelID, space.ModelRevision, space.Dimension,
			space.NativeDimension, space.AdapterContract,
			space.PreprocessingDigest, space.InputRecipeKey, space.InputFormatKey,
			space.QueryInstruction, space.DocumentInstruction, space.DefinitionDigest).Scan(&spaceID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: embedding space %q version %d has a different definition",
				ErrConflict, space.Key, space.Version)
		}
		if err != nil {
			return fmt.Errorf("save embedding space %q: %w", space.Key, err)
		}
		spaceIDs = append(spaceIDs, spaceID)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_spaces
		SET state = 'retired', updated_at = clock_timestamp()
		WHERE provider_id = $1::uuid AND NOT (space_id::text = ANY($2::text[])) AND state <> 'retired'
	`, providerID, spaceIDs); err != nil {
		return fmt.Errorf("retire former spaces of embedding provider %q: %w", provider.Key, err)
	}
	for _, spaceID := range spaceIDs {
		if err := retryAutomaticActivationsTx(ctx, transaction, spaceID); err != nil {
			return err
		}
	}
	return nil
}

// RetireProviderTx stops the use of a provider. Its spaces and vectors stay, so
// that they count again when somebody connects the same model later.
func (repository *Repository) RetireProviderTx(ctx context.Context, transaction pgx.Tx, providerKey string) error {
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_provider_profiles
		SET state = 'disabled', updated_at = clock_timestamp()
		WHERE provider_key = $1 AND state <> 'disabled'
	`, providerKey); err != nil {
		return fmt.Errorf("disable embedding provider %q: %w", providerKey, err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_spaces AS space
		SET state = 'retired', updated_at = clock_timestamp()
		FROM carlina.embedding_provider_profiles AS provider
		WHERE provider.provider_id = space.provider_id AND provider.provider_key = $1 AND space.state <> 'retired'
	`, providerKey); err != nil {
		return fmt.Errorf("retire spaces of embedding provider %q: %w", providerKey, err)
	}
	return nil
}

// RememberedSpaces lists the spaces that a provider has or ever had, the latest
// first.
func (repository *Repository) RememberedSpaces(ctx context.Context, providerKey string) ([]RememberedSpace, error) {
	rows, err := repository.pool.Query(ctx, `
		SELECT space.version, space.query_instruction, space.document_instruction, space.definition_digest
		FROM carlina.embedding_spaces AS space
		JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id = space.provider_id
		WHERE provider.provider_key = $1
		ORDER BY space.last_seen_at DESC, space.version DESC
	`, providerKey)
	if err != nil {
		return nil, fmt.Errorf("list remembered embedding spaces: %w", err)
	}
	remembered, err := pgx.CollectRows(rows, pgx.RowToStructByPos[RememberedSpace])
	if err != nil {
		return nil, fmt.Errorf("read remembered embedding spaces: %w", err)
	}
	return remembered, nil
}

// CheckedSpaces lists the connected spaces with the outcome of their last check.
func (repository *Repository) CheckedSpaces(ctx context.Context) ([]CheckedSpace, error) {
	rows, err := repository.pool.Query(ctx, `
		SELECT space.space_id::text, provider.provider_key, space.space_key, space.version,
			space.state = 'active' AND provider.state = 'active', provider.last_probe_at IS NOT NULL, space.problem
		FROM carlina.embedding_spaces AS space
		JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id = space.provider_id
		WHERE provider.state <> 'disabled' AND space.state <> 'retired'
	`)
	if err != nil {
		return nil, fmt.Errorf("list checked embedding spaces: %w", err)
	}
	spaces, err := pgx.CollectRows(rows, pgx.RowToStructByPos[CheckedSpace])
	if err != nil {
		return nil, fmt.Errorf("read checked embedding spaces: %w", err)
	}
	return spaces, nil
}

// MarkSpacesUnverified closes every space until the first check after a start
// has shown that it works.
func (repository *Repository) MarkSpacesUnverified(ctx context.Context) error {
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if _, err := transaction.Exec(ctx, `
			WITH locked AS (
				SELECT provider_id FROM carlina.embedding_provider_profiles
				WHERE state <> 'disabled' ORDER BY provider_id FOR UPDATE
			)
			UPDATE carlina.embedding_provider_profiles AS provider
			SET state = 'unavailable', last_probe_at = NULL, last_probe_status = NULL, updated_at = clock_timestamp()
			FROM locked WHERE locked.provider_id = provider.provider_id
		`); err != nil {
			return fmt.Errorf("mark embedding providers unverified: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.embedding_spaces
			SET state = 'unavailable', problem = '', updated_at = clock_timestamp()
			WHERE state <> 'retired'
		`); err != nil {
			return fmt.Errorf("mark embedding spaces unverified: %w", err)
		}
		return nil
	})
}

// RecordSpaceProbe saves the outcome of a check. An empty problem means that
// the space works. The digests are those of the checked configuration, and
// ErrConflict means that the provider has changed since.
func (repository *Repository) RecordSpaceProbe(ctx context.Context,
	spaceID, providerConfigDigest, spaceDefinitionDigest, problem string,
) error {
	if !uuidPattern.MatchString(spaceID) || !digestPattern.MatchString(providerConfigDigest) ||
		!digestPattern.MatchString(spaceDefinitionDigest) {
		return ErrInvalidInput
	}
	state, status := "active", "ok"
	if problem != "" {
		state, status = "unavailable", "error"
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin embedding space probe: %w", err)
	}
	defer rollback(transaction)
	var providerID, storedProviderDigest, storedSpaceDigest string
	err = transaction.QueryRow(ctx, `
		SELECT provider.provider_id::text, provider.config_digest, space.definition_digest
		FROM carlina.embedding_spaces AS space
		JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id = space.provider_id
		WHERE space.space_id = $1::uuid AND space.state <> 'retired'
		  AND provider.state <> 'disabled'
		FOR UPDATE OF provider
	`, spaceID).Scan(&providerID, &storedProviderDigest, &storedSpaceDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("lock embedding provider probe: %w", err)
	}
	if storedProviderDigest != providerConfigDigest || storedSpaceDigest != spaceDefinitionDigest {
		return ErrConflict
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_spaces
		SET state = $2, problem = $4, updated_at = clock_timestamp()
		WHERE space_id = $1::uuid AND provider_id = $3::uuid AND state <> 'retired'
	`, spaceID, state, providerID, problem)
	if err != nil {
		return fmt.Errorf("record embedding space probe: %w", err)
	}
	if command.RowsAffected() != 1 {
		return ErrNotFound
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_provider_profiles AS provider
		SET state = CASE WHEN EXISTS (
				SELECT 1 FROM carlina.embedding_spaces AS space
				WHERE space.provider_id = provider.provider_id AND space.state = 'active'
			) THEN 'active' ELSE 'unavailable' END,
			last_probe_at = clock_timestamp(),
			last_probe_status = CASE WHEN EXISTS (
				SELECT 1 FROM carlina.embedding_spaces AS space
				WHERE space.provider_id = provider.provider_id AND space.state = 'active'
			) THEN 'ok' ELSE $2 END,
			updated_at = clock_timestamp()
		WHERE provider.provider_id = $1::uuid AND provider.state <> 'disabled'
	`, providerID, status); err != nil {
		return fmt.Errorf("aggregate embedding provider probe: %w", err)
	}
	if problem == "" {
		if err := retryAutomaticActivationsTx(ctx, transaction, spaceID); err != nil {
			return err
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit embedding space probe: %w", err)
	}
	return nil
}

// retryAutomaticActivationsTx closes the startup/provider-outage race where a
// run becomes ready while its space is fail-closed. It activates only the
// newest still-authorized auto-activation candidate per library, and never
// replaces a binding that already points at a newer generation.
func retryAutomaticActivationsTx(ctx context.Context, transaction pgx.Tx, spaceID string) error {
	if _, err := transaction.Exec(ctx, `
		WITH candidate_rows AS MATERIALIZED (
			SELECT run.library_id, run.run_id, run.space_id, run.created_by, run.generation, run.created_at, run.finished_at
			FROM carlina.embedding_runs AS run
			JOIN carlina.users AS actor
			  ON actor.user_id = run.created_by AND actor.state = 'active'
			LEFT JOIN carlina.library_memberships AS membership
			  ON membership.library_id = run.library_id
			 AND membership.user_id = actor.user_id AND membership.state = 'active'
			JOIN carlina.embedding_spaces AS space ON space.space_id = run.space_id
			JOIN carlina.embedding_provider_profiles AS provider
			  ON provider.provider_id = space.provider_id
			WHERE run.space_id = $1::uuid
			  AND run.activate_when_ready AND run.activated_at IS NULL
 AND (run.maintenance_generation IS NULL OR EXISTS (SELECT 1 FROM carlina.embedding_cpu_maintenance maintenance WHERE maintenance.library_id=run.library_id AND maintenance.enabled AND maintenance.generation=run.maintenance_generation AND maintenance.current_run_id=run.run_id))
			  AND run.state IN ('ready', 'ready_partial')
			  AND (run.total_items = 0 OR run.succeeded_items > 0)
			  AND (actor.system_role = 'admin' OR membership.role IN ('owner', 'manager'))
			  AND space.state = 'active' AND provider.state = 'active'
			FOR UPDATE OF run
		), candidates AS (
			SELECT DISTINCT ON (candidate_rows.library_id)
				candidate_rows.library_id, candidate_rows.run_id, candidate_rows.space_id,
				candidate_rows.created_by, candidate_rows.generation, candidate_rows.created_at, candidate_rows.finished_at
			FROM candidate_rows
			ORDER BY candidate_rows.library_id, candidate_rows.generation DESC, candidate_rows.run_id
		), activated AS (
			INSERT INTO carlina.library_embedding_bindings (
				library_id, run_id, space_id, activated_by, activation_source
			)
			SELECT library_id, run_id, space_id, created_by, 'automatic' FROM candidates
			ON CONFLICT (library_id) DO UPDATE
			SET run_id = EXCLUDED.run_id, space_id = EXCLUDED.space_id,
				activated_by = EXCLUDED.activated_by, activation_source = 'automatic', activated_at = clock_timestamp()
			WHERE EXISTS (
				SELECT 1 FROM carlina.embedding_runs AS active_run
				WHERE active_run.run_id = carlina.library_embedding_bindings.run_id
				  AND active_run.generation < (
					SELECT candidate.generation FROM candidates AS candidate
					WHERE candidate.run_id = EXCLUDED.run_id
				  )
			)
			AND (
				carlina.library_embedding_bindings.activation_source = 'automatic'
				OR carlina.library_embedding_bindings.activated_at < (
					SELECT candidate.created_at FROM candidates AS candidate
					WHERE candidate.run_id = EXCLUDED.run_id
				)
			)
			RETURNING run_id
		)
		UPDATE carlina.embedding_runs AS run
		SET activated_at = CASE WHEN activated.run_id IS NOT NULL THEN clock_timestamp() ELSE run.activated_at END,
			activate_when_ready = CASE WHEN activated.run_id IS NULL THEN false ELSE run.activate_when_ready END,
			updated_at = clock_timestamp()
		FROM candidate_rows
		LEFT JOIN activated ON activated.run_id = candidate_rows.run_id
		WHERE run.run_id = candidate_rows.run_id
	`, spaceID); err != nil {
		return fmt.Errorf("retry automatic embedding activation: %w", err)
	}
	return nil
}

func (repository *Repository) ListProviders(ctx context.Context) ([]ProviderProfile, error) {
	rows, err := repository.pool.Query(ctx, `
		SELECT provider_id::text, provider_key, kind, display_name, capabilities,
			state, last_seen_at, last_probe_at, COALESCE(last_probe_status, ''), requires_disclosure
		FROM carlina.embedding_provider_profiles
		ORDER BY display_name, provider_key
	`)
	if err != nil {
		return nil, fmt.Errorf("list embedding providers: %w", err)
	}
	defer rows.Close()
	result := make([]ProviderProfile, 0)
	for rows.Next() {
		var profile ProviderProfile
		var lastProbe sql.NullTime
		if err := rows.Scan(&profile.ID, &profile.Key, &profile.Kind, &profile.DisplayName,
			&profile.Capabilities, &profile.State, &profile.LastSeenAt, &lastProbe,
			&profile.LastProbeStatus, &profile.RequiresDisclosure); err != nil {
			return nil, fmt.Errorf("scan embedding provider: %w", err)
		}
		if lastProbe.Valid {
			value := lastProbe.Time
			profile.LastProbeAt = &value
		}
		result = append(result, profile)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate embedding providers: %w", err)
	}
	return result, nil
}

func (repository *Repository) ListSpaces(ctx context.Context) ([]Space, error) {
	rows, err := repository.pool.Query(ctx, `
		SELECT space.space_id::text, provider.provider_id::text, provider.provider_key,
			provider.kind, provider.config_digest, space.space_key, space.version, space.display_name,
			space.model_id, space.model_revision, space.dimension, space.native_dimension,
			space.normalization, space.distance, space.adapter_contract,
			space.preprocessing_digest, space.input_recipe_key, space.input_format_key,
			space.query_instruction, space.document_instruction, space.definition_digest,
			space.state, space.created_at
		FROM carlina.embedding_spaces AS space
		JOIN carlina.embedding_provider_profiles AS provider
		  ON provider.provider_id = space.provider_id
		WHERE provider.state <> 'disabled' AND space.state <> 'retired'
		ORDER BY space.display_name, space.version DESC, space.space_id
	`)
	if err != nil {
		return nil, fmt.Errorf("list embedding spaces: %w", err)
	}
	defer rows.Close()
	result := make([]Space, 0)
	for rows.Next() {
		space, err := scanSpace(rows)
		if err != nil {
			return nil, fmt.Errorf("scan embedding space: %w", err)
		}
		result = append(result, space)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate embedding spaces: %w", err)
	}
	return result, nil
}

func (repository *Repository) CreateRun(ctx context.Context, request CreateRunRequest) (Run, error) {
	request, err := normalizeCreateRun(request)
	if err != nil {
		return Run{}, err
	}
	runID, err := database.Retry(ctx, func() (string, error) {
		return repository.createRunOnce(ctx, request)
	})
	if err != nil {
		return Run{}, err
	}
	return repository.GetRun(ctx, request.CreatedBy, runID)
}

func (repository *Repository) createRunOnce(ctx context.Context, request CreateRunRequest) (string, error) {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return "", fmt.Errorf("begin embedding run creation: %w", err)
	}
	defer rollback(transaction)
	if err := lockCPUMaintenanceLibraryTx(ctx, transaction, request.LibraryID); err != nil {
		return "", err
	}
	runID, err := repository.createRunTx(ctx, transaction, request, nil)
	if err != nil {
		return "", err
	}
	if err := transaction.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit embedding run creation: %w", err)
	}
	return runID, nil
}

// createRunTx is shared by explicit builds and current-generation maintenance.
// The caller holds installation and library locks before entering this path.
func (repository *Repository) createRunTx(ctx context.Context, transaction pgx.Tx, request CreateRunRequest, maintenanceGeneration *int64) (string, error) {
	if err := authorizeLibraryManagement(ctx, transaction, request.CreatedBy, request.LibraryID); err != nil {
		return "", err
	}
	installed54, err := schema54ActivationInstalled(ctx, transaction)
	if err != nil {
		return "", err
	}
	var scope embeddingPolicyScope
	if installed54 {
		// The helper locks installation → library → state/binding before this
		// transaction touches a provider, space or run row.
		scope, err = lockNewEmbeddingScopeTx(ctx, transaction, request.LibraryID)
		if err != nil {
			return "", err
		}
	}
	if !installed54 {
		return "", ErrConflict
	}
	if maintenanceGeneration == nil {
		if _, err := transaction.Exec(ctx, `SELECT 1 FROM carlina.embedding_cpu_maintenance WHERE library_id=$1::uuid FOR UPDATE`, request.LibraryID); err != nil {
			return "", err
		}
	}
	var dimension int
	var requiresDisclosure bool
	var providerConfigDigest string
	var inputRecipeKey, inputFormatKey, providerState, spaceState string
	if err := transaction.QueryRow(ctx, `
		SELECT space.dimension, space.input_recipe_key, space.input_format_key,
			provider.state, space.state, provider.requires_disclosure, provider.config_digest
		FROM carlina.embedding_spaces AS space
		JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id = space.provider_id
		WHERE space.space_id = $1::uuid
		  AND provider.state <> 'disabled' AND space.state <> 'retired'
	`, request.SpaceID).Scan(&dimension, &inputRecipeKey, &inputFormatKey,
		&providerState, &spaceState, &requiresDisclosure, &providerConfigDigest); errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	} else if err != nil {
		return "", fmt.Errorf("read embedding space for run: %w", err)
	}
	if providerState != "active" || spaceState != "active" {
		return "", ErrEmbeddingUnavailable
	}
	sourceScopes, err := captureEmbeddingSourcesTx(ctx, transaction, request, requiresDisclosure)
	if err != nil {
		return "", err
	}
	// Source locks precede the destination lock. Recheck the exact config read
	// above so a concurrent change of the provider cannot change the approval envelope.
	var lockedDigest string
	if err := transaction.QueryRow(ctx, `SELECT provider.config_digest FROM carlina.embedding_spaces space
 JOIN carlina.embedding_provider_profiles provider ON provider.provider_id=space.provider_id
 WHERE space.space_id=$1::uuid FOR SHARE OF provider,space`, request.SpaceID).Scan(&lockedDigest); err != nil {
		return "", err
	}
	if lockedDigest != providerConfigDigest {
		return "", ErrConflict
	}
	var derivativePolicyID string
	var derivativeStoreReady bool
	if installed54 {
		derivativePolicyID = scope.PolicyID
		if err := transaction.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM carlina.stores AS store
				WHERE store.store_id=library.derivative_store_id AND store.state='active'
			)
			FROM carlina.libraries AS library
			WHERE library.library_id=$1::uuid FOR UPDATE
		`, request.LibraryID).Scan(&derivativeStoreReady); errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		} else if err != nil {
			return "", fmt.Errorf("lock embedding run library: %w", err)
		}
	} else if err := transaction.QueryRow(ctx, `
		SELECT binding.policy_id::text,
			EXISTS (
				SELECT 1 FROM carlina.stores AS store
				WHERE store.store_id = library.derivative_store_id AND store.state = 'active'
			)
		FROM carlina.libraries AS library
		JOIN carlina.library_derivative_policy_current AS binding
		  ON binding.library_id = library.library_id
		WHERE library.library_id = $1::uuid FOR UPDATE
	`, request.LibraryID).Scan(&derivativePolicyID, &derivativeStoreReady); errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	} else if err != nil {
		return "", fmt.Errorf("lock embedding run library: %w", err)
	}
	if !derivativeStoreReady {
		return "", ErrConflict
	}
	var inputVariantExists bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM carlina.derivative_variants AS variant
			JOIN carlina.derivative_recipes AS recipe
			  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
			JOIN carlina.derivative_formats AS format
			  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
			WHERE variant.policy_id = $1::uuid
			  AND recipe.recipe_key = $2 AND format.format_key = $3
		)
	`, derivativePolicyID, inputRecipeKey, inputFormatKey).Scan(&inputVariantExists); err != nil {
		return "", fmt.Errorf("validate embedding input derivative variant: %w", err)
	}
	if !inputVariantExists {
		return "", fmt.Errorf("%w: embedding input derivative variant is not present in the library policy", ErrConflict)
	}
	var runID, generationToken string
	var generation int64
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.embedding_runs (
			library_id, space_id, derivative_policy_id, derivative_policy_binding_id,
			derivative_policy_binding_generation, derivative_policy_definition_digest, dimension, generation,
			activate_when_ready, created_by, processing_scope_version, allow_managed, disclosure_approved, processing_provider_config_digest, maintenance_generation
		) SELECT $1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6::character(64), $7,
			COALESCE(max(existing.generation), 0) + 1, $8, $9::uuid, 1, $10, $11, $12::character(64), $13
		FROM carlina.embedding_runs AS existing
		WHERE existing.library_id = $1::uuid
		RETURNING run_id::text, generation_token::text, generation
	`, request.LibraryID, request.SpaceID, derivativePolicyID, scope.BindingID, scope.Generation,
		scope.DefinitionDigest, dimension, request.ActivateWhenReady, request.CreatedBy, request.AllowManaged, requiresDisclosure && request.ApproveExternalProcessing, providerConfigDigest, maintenanceGeneration).Scan(&runID, &generationToken, &generation); err != nil {
		return "", fmt.Errorf("create embedding run: %w", err)
	}
	if err := insertEmbeddingSourcesTx(ctx, transaction, runID, request.LibraryID, sourceScopes); err != nil {
		return "", err
	}
	payload, _ := json.Marshal(RunPayload{RunID: runID, GenerationToken: generationToken})
	enqueued, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
		Queue: Queue, Kind: JobKindBuildRun, Payload: payload, Priority: 10,
		IdempotencyKey: "embedding.run_build:" + runID + ":" + generationToken + ":start",
		MaxAttempts:    5,
	})
	if err != nil {
		return "", fmt.Errorf("enqueue embedding run build: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_runs SET root_job_id = $2::uuid, updated_at = clock_timestamp()
		WHERE run_id = $1::uuid
	`, runID, enqueued.Job.ID); err != nil {
		return "", fmt.Errorf("attach embedding root job: %w", err)
	}
	if err := insertAudit(ctx, transaction, request.CreatedBy, request.LibraryID,
		"embedding.run_created", "embedding_run", runID, request.RequestID,
		map[string]any{"space_id": request.SpaceID, "generation": generation,
			"activate_when_ready": request.ActivateWhenReady}); err != nil {
		return "", err
	}
	if maintenanceGeneration == nil {
		if err := pauseCPUMaintenanceTx(ctx, transaction, request.LibraryID, "manual_control", ""); err != nil {
			return "", err
		}
	}
	return runID, nil
}

func (repository *Repository) GetRun(ctx context.Context, userID, runID string) (Run, error) {
	if !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(runID) {
		return Run{}, ErrNotFound
	}
	run, err := scanRun(repository.pool.QueryRow(ctx, runSelectSQL+`
		WHERE run.run_id = $1::uuid AND `+runAccessSQL("$2")+`
	`, runID, userID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Run{}, ErrNotFound
	}
	if err != nil {
		return Run{}, fmt.Errorf("read embedding run: %w", err)
	}
	return run, nil
}

func (repository *Repository) ListRuns(ctx context.Context, userID, libraryID string) ([]Run, error) {
	if !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(libraryID) {
		return nil, ErrInvalidInput
	}
	rows, err := repository.pool.Query(ctx, runSelectSQL+`
		WHERE run.library_id = $1::uuid AND `+runAccessSQL("$2")+`
		ORDER BY (binding.run_id IS NOT NULL) DESC, run.generation DESC, run.run_id
		LIMIT 100
	`, libraryID, userID)
	if err != nil {
		return nil, fmt.Errorf("list embedding runs: %w", err)
	}
	defer rows.Close()
	result := make([]Run, 0)
	for rows.Next() {
		run, err := scanRun(rows)
		if err != nil {
			return nil, fmt.Errorf("scan embedding run: %w", err)
		}
		result = append(result, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate embedding runs: %w", err)
	}
	return result, nil
}

const runSelectSQL = `
SELECT run.run_id::text, run.library_id::text, run.derivative_policy_id::text,
		space.space_id::text, provider.provider_id::text, provider.provider_key,
		provider.kind, provider.config_digest, space.space_key, space.version, space.display_name,
		space.model_id, space.model_revision, space.dimension, space.native_dimension,
		space.normalization, space.distance, space.adapter_contract,
		space.preprocessing_digest, space.input_recipe_key, space.input_format_key,
		space.query_instruction, space.document_instruction,
		space.definition_digest, space.state, space.created_at,
		run.generation, run.state, run.activate_when_ready,
		run.enumeration_complete, run.targets_snapshotted_at,
		run.total_items, run.succeeded_items, run.reused_items,
		run.failed_items, run.skipped_items,
		binding.run_id IS NOT NULL AS active, run.created_by::text,
		run.created_at, run.updated_at, run.finished_at, run.activated_at,
		run.purge_requested_at, run.purged_at, run.processing_scope_version, run.allow_managed, run.disclosure_approved
	FROM carlina.embedding_runs AS run
	JOIN carlina.embedding_spaces AS space ON space.space_id = run.space_id
	JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id = space.provider_id
	LEFT JOIN carlina.library_embedding_bindings AS binding
	  ON binding.library_id = run.library_id AND binding.run_id = run.run_id
`

func runAccessSQL(userArgument string) string {
	return `EXISTS (
		SELECT 1 FROM carlina.users AS actor
		LEFT JOIN carlina.library_memberships AS membership
		  ON membership.library_id = run.library_id
		 AND membership.user_id = actor.user_id AND membership.state = 'active'
		WHERE actor.user_id = ` + userArgument + `::uuid AND actor.state = 'active'
		  AND (actor.system_role = 'admin' OR membership.user_id IS NOT NULL)
	)`
}

func scanRun(scanner rowScanner) (Run, error) {
	var run Run
	var snapshottedAt, finishedAt, activatedAt, purgeRequestedAt, purgedAt sql.NullTime
	err := scanner.Scan(
		&run.ID, &run.LibraryID, &run.DerivativePolicyID,
		&run.Space.ID, &run.Space.ProviderID, &run.Space.ProviderKey,
		&run.Space.ProviderKind, &run.Space.ProviderConfigDigest,
		&run.Space.Key, &run.Space.Version,
		&run.Space.DisplayName, &run.Space.ModelID, &run.Space.ModelRevision,
		&run.Space.Dimension, &run.Space.NativeDimension, &run.Space.Normalization,
		&run.Space.Distance, &run.Space.AdapterContract, &run.Space.PreprocessingDigest,
		&run.Space.InputRecipeKey, &run.Space.InputFormatKey,
		&run.Space.QueryInstruction, &run.Space.DocumentInstruction,
		&run.Space.DefinitionDigest, &run.Space.State, &run.Space.CreatedAt,
		&run.Generation, &run.State, &run.ActivateWhenReady,
		&run.EnumerationComplete, &snapshottedAt, &run.TotalItems, &run.SucceededItems, &run.ReusedItems,
		&run.FailedItems, &run.SkippedItems, &run.Active, &run.CreatedBy,
		&run.CreatedAt, &run.UpdatedAt, &finishedAt, &activatedAt,
		&purgeRequestedAt, &purgedAt, &run.ProcessingScopeVersion, &run.AllowManaged, &run.DisclosureApproved,
	)
	if snapshottedAt.Valid {
		run.TargetsSnapshottedAt = &snapshottedAt.Time
	}
	if finishedAt.Valid {
		run.FinishedAt = &finishedAt.Time
	}
	if activatedAt.Valid {
		run.ActivatedAt = &activatedAt.Time
	}
	if purgeRequestedAt.Valid {
		run.PurgeRequestedAt = &purgeRequestedAt.Time
	}
	if purgedAt.Valid {
		run.PurgedAt = &purgedAt.Time
	}
	return run, err
}

func scanSpace(scanner rowScanner) (Space, error) {
	var space Space
	err := scanner.Scan(
		&space.ID, &space.ProviderID, &space.ProviderKey, &space.ProviderKind,
		&space.ProviderConfigDigest,
		&space.Key, &space.Version, &space.DisplayName, &space.ModelID,
		&space.ModelRevision, &space.Dimension, &space.NativeDimension,
		&space.Normalization, &space.Distance, &space.AdapterContract,
		&space.PreprocessingDigest, &space.InputRecipeKey, &space.InputFormatKey,
		&space.QueryInstruction, &space.DocumentInstruction, &space.DefinitionDigest,
		&space.State, &space.CreatedAt,
	)
	return space, err
}

func authorizeLibraryManagement(ctx context.Context, transaction pgx.Tx, userID, libraryID string) error {
	var authorized bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM carlina.users AS actor
			LEFT JOIN carlina.library_memberships AS membership
			  ON membership.library_id = $2::uuid
			 AND membership.user_id = actor.user_id AND membership.state = 'active'
			WHERE actor.user_id = $1::uuid AND actor.state = 'active'
			  AND (actor.system_role = 'admin' OR membership.role IN ('owner', 'manager'))
		)
	`, userID, libraryID).Scan(&authorized); err != nil {
		return fmt.Errorf("authorize embedding administration: %w", err)
	}
	if !authorized {
		return ErrForbidden
	}
	return nil
}

func insertAudit(ctx context.Context, transaction pgx.Tx, actorID, libraryID, eventType,
	subjectType, subjectID, requestID string, details map[string]any,
) error {
	document, err := json.Marshal(details)
	if err != nil {
		return fmt.Errorf("encode embedding audit details: %w", err)
	}
	var requestValue any
	if requestID != "" {
		requestValue = requestID
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.audit_events (
			actor_user_id, library_id, event_type, subject_type,
			subject_id, request_id, details
		) VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7::jsonb)
	`, actorID, libraryID, eventType, subjectType, subjectID, requestValue,
		document); err != nil {
		return fmt.Errorf("record embedding audit event: %w", err)
	}
	return nil
}

type rowScanner interface {
	Scan(...any) error
}

func rollback(transaction pgx.Tx) {
	rollbackContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = transaction.Rollback(rollbackContext)
}
