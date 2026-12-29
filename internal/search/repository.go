package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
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
// spaces of it, available for work. Other spaces of this provider retire. If no
// connected model answers searches, the first space does from now on.
func (repository *Repository) SaveProviderTx(ctx context.Context, transaction pgx.Tx,
	provider ProviderDefinition, spaces []SpaceDefinition,
) error {
	provider, err := normalizeProviderDefinition(provider)
	if err != nil {
		return err
	}
	if err := lockModelsTx(ctx, transaction); err != nil {
		return err
	}
	// Everything that touches a provider and its spaces locks the provider first.
	var providerID string
	state := "active"
	if provider.Unready {
		state = "unavailable"
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.embedding_provider_profiles (
			provider_key, kind, display_name, config_digest, capabilities, requires_disclosure,
			state, last_probe_at, last_probe_status
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7,
			CASE $7 WHEN 'active' THEN clock_timestamp() END, CASE $7 WHEN 'active' THEN 'ok' END)
		ON CONFLICT (provider_key) DO UPDATE
		SET kind = EXCLUDED.kind, display_name = EXCLUDED.display_name, config_digest = EXCLUDED.config_digest,
			capabilities = EXCLUDED.capabilities, requires_disclosure = EXCLUDED.requires_disclosure,
			state = EXCLUDED.state, last_probe_at = EXCLUDED.last_probe_at,
			last_probe_status = EXCLUDED.last_probe_status,
			last_seen_at = clock_timestamp(), updated_at = clock_timestamp()
		RETURNING provider_id::text
	`, provider.Key, provider.Kind, provider.DisplayName, provider.ConfigDigest,
		[]byte(provider.Capabilities), provider.RequiresDisclosure, state).Scan(&providerID); err != nil {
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
				$1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16
			)
			ON CONFLICT (provider_id, space_key, version) DO UPDATE
			SET state = EXCLUDED.state, problem = '', last_seen_at = clock_timestamp(), updated_at = clock_timestamp()
			WHERE stored.definition_digest = EXCLUDED.definition_digest
			RETURNING space_id::text
		`, providerID, space.Key, space.Version, space.DisplayName,
			space.ModelID, space.ModelRevision, space.Dimension,
			space.NativeDimension, space.AdapterContract,
			space.PreprocessingDigest, space.InputRecipeKey, space.InputFormatKey,
			space.QueryInstruction, space.DocumentInstruction, space.DefinitionDigest, state).Scan(&spaceID)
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
	fallback := ""
	if len(spaceIDs) != 0 {
		fallback = spaceIDs[0]
	}
	return settleModelsTx(ctx, transaction, providerID, fallback)
}

// RetireProviderTx stops the use of a provider. Its spaces and vectors stay, so
// that they count again when somebody connects the same model later.
func (repository *Repository) RetireProviderTx(ctx context.Context, transaction pgx.Tx, providerKey string) error {
	if err := lockModelsTx(ctx, transaction); err != nil {
		return err
	}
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
	return settleModelsTx(ctx, transaction, "", "")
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
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit embedding space probe: %w", err)
	}
	return nil
}

// selectSpaces is for scanSpace.
const selectSpaces = `
	SELECT space.space_id::text, provider.provider_id::text, provider.provider_key,
		provider.kind, provider.display_name, provider.config_digest, provider.requires_disclosure, space.space_key, space.version, space.display_name,
		space.model_id, space.model_revision, space.dimension, space.native_dimension,
		space.normalization, space.distance, space.adapter_contract,
		space.preprocessing_digest, space.input_recipe_key, space.input_format_key,
		space.query_instruction, space.document_instruction, space.definition_digest,
		CASE WHEN provider.state = 'active' THEN space.state ELSE provider.state END, space.created_at
	FROM carlina.embedding_spaces AS space
	JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id = space.provider_id`

// ListSpaces lists the connected spaces.
func (repository *Repository) ListSpaces(ctx context.Context) ([]Space, error) {
	return readSpaces(ctx, repository.pool, `
		WHERE provider.state <> 'disabled' AND space.state <> 'retired'
		ORDER BY space.display_name, space.version DESC, space.space_id`)
}

type querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

func readSpaces(ctx context.Context, database querier, condition string, arguments ...any) ([]Space, error) {
	rows, err := database.Query(ctx, selectSpaces+condition, arguments...)
	if err != nil {
		return nil, fmt.Errorf("list embedding spaces: %w", err)
	}
	spaces, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Space, error) { return scanSpace(row) })
	if err != nil {
		return nil, fmt.Errorf("read embedding spaces: %w", err)
	}
	return spaces, nil
}

func scanSpace(row pgx.Row) (Space, error) {
	var space Space
	err := row.Scan(
		&space.ID, &space.ProviderID, &space.ProviderKey, &space.ProviderKind,
		&space.ProviderName, &space.ProviderConfigDigest, &space.External,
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
			JOIN carlina.libraries AS library ON library.library_id = $2::uuid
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

func rollback(transaction pgx.Tx) {
	rollbackContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = transaction.Rollback(rollbackContext)
}
