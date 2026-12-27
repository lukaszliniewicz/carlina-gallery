package search

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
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

type canonicalProviderDefinition struct {
	RequiresDisclosure bool            `json:"requires_disclosure"`
	Key                string          `json:"key"`
	Kind               ProviderKind    `json:"kind"`
	DisplayName        string          `json:"display_name"`
	ConfigDigest       string          `json:"config_digest"`
	Capabilities       json.RawMessage `json:"capabilities"`
}

type canonicalSpaceDefinition struct {
	ProviderKey         string `json:"provider_key"`
	Key                 string `json:"key"`
	Version             int    `json:"version"`
	DisplayName         string `json:"display_name"`
	ModelID             string `json:"model_id"`
	ModelRevision       string `json:"model_revision"`
	Dimension           int    `json:"dimension"`
	NativeDimension     int    `json:"native_dimension"`
	AdapterContract     string `json:"adapter_contract"`
	PreprocessingDigest string `json:"preprocessing_digest"`
	InputRecipeKey      string `json:"input_recipe_key"`
	InputFormatKey      string `json:"input_format_key"`
	QueryInstruction    string `json:"query_instruction"`
	DocumentInstruction string `json:"document_instruction"`
	DefinitionDigest    string `json:"definition_digest"`
}

// canonicalDefinitionSetDigest binds every value reconciled by
// SyncDefinitions while making manifest array order irrelevant. The versioned
// domain deliberately excludes the monotonic manifest generation: a set may
// be republished at a higher generation, but one generation may name only one
// exact normalized set.
func canonicalDefinitionSetDigest(providers []ProviderDefinition, spaces []SpaceDefinition) (string, error) {
	providers = append([]ProviderDefinition(nil), providers...)
	spaces = append([]SpaceDefinition(nil), spaces...)
	sort.Slice(providers, func(left, right int) bool {
		return providers[left].Key < providers[right].Key
	})
	sort.Slice(spaces, func(left, right int) bool {
		if spaces[left].ProviderKey != spaces[right].ProviderKey {
			return spaces[left].ProviderKey < spaces[right].ProviderKey
		}
		if spaces[left].Key != spaces[right].Key {
			return spaces[left].Key < spaces[right].Key
		}
		return spaces[left].Version < spaces[right].Version
	})
	canonicalProviders := make([]canonicalProviderDefinition, 0, len(providers))
	for _, provider := range providers {
		if provider.Kind != ProviderOpenCLIP {
			provider.RequiresDisclosure = true
		}
		canonicalProviders = append(canonicalProviders, canonicalProviderDefinition(provider))
	}
	canonicalSpaces := make([]canonicalSpaceDefinition, 0, len(spaces))
	for _, space := range spaces {
		canonicalSpaces = append(canonicalSpaces, canonicalSpaceDefinition(space))
	}
	payload, err := json.Marshal(struct {
		Domain    string                        `json:"domain"`
		Providers []canonicalProviderDefinition `json:"providers"`
		Spaces    []canonicalSpaceDefinition    `json:"spaces"`
	}{
		Domain:    "carlina.embedding-definition-set.v1",
		Providers: canonicalProviders,
		Spaces:    canonicalSpaces,
	})
	if err != nil {
		return "", fmt.Errorf("canonicalize embedding definition set: %w", err)
	}
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:]), nil
}

type preparedDefinitionSet struct {
	providers           []ProviderDefinition
	spaces              []SpaceDefinition
	definitionSetDigest string
}

// DefinitionSetDigest validates and normalizes an embedding definition set
// before returning its order-independent canonical digest. It performs no
// database access, so runtime configuration validation can use the same
// compatibility fence that SyncDefinitionsTx records.
func DefinitionSetDigest(providers []ProviderDefinition, spaces []SpaceDefinition) (string, error) {
	prepared, err := prepareDefinitionSet(providers, spaces)
	if err != nil {
		return "", err
	}
	return prepared.definitionSetDigest, nil
}

func prepareDefinitionSet(providers []ProviderDefinition, spaces []SpaceDefinition) (preparedDefinitionSet, error) {
	normalizedProviders := make([]ProviderDefinition, 0, len(providers))
	providerKeys := make(map[string]struct{}, len(providers))
	for _, definition := range providers {
		normalized, err := normalizeProviderDefinition(definition)
		if err != nil {
			return preparedDefinitionSet{}, err
		}
		if _, duplicate := providerKeys[normalized.Key]; duplicate {
			return preparedDefinitionSet{}, fmt.Errorf("%w: duplicate provider key", ErrInvalidInput)
		}
		providerKeys[normalized.Key] = struct{}{}
		normalizedProviders = append(normalizedProviders, normalized)
	}
	normalizedSpaces := make([]SpaceDefinition, 0, len(spaces))
	spaceKeys := make(map[string]struct{}, len(spaces))
	definitionDigests := make(map[string]struct{}, len(spaces))
	for _, definition := range spaces {
		normalized, err := normalizeSpaceDefinition(definition)
		if err != nil {
			return preparedDefinitionSet{}, err
		}
		if _, exists := providerKeys[normalized.ProviderKey]; !exists {
			return preparedDefinitionSet{}, fmt.Errorf("%w: space references an unknown provider", ErrInvalidInput)
		}
		identity := normalized.ProviderKey + ":" + normalized.Key + ":" + fmt.Sprint(normalized.Version)
		if _, duplicate := spaceKeys[identity]; duplicate {
			return preparedDefinitionSet{}, fmt.Errorf("%w: duplicate embedding space", ErrInvalidInput)
		}
		if _, duplicate := definitionDigests[normalized.DefinitionDigest]; duplicate {
			return preparedDefinitionSet{}, fmt.Errorf("%w: duplicate embedding definition digest", ErrInvalidInput)
		}
		spaceKeys[identity] = struct{}{}
		definitionDigests[normalized.DefinitionDigest] = struct{}{}
		normalizedSpaces = append(normalizedSpaces, normalized)
	}
	definitionSetDigest, err := canonicalDefinitionSetDigest(normalizedProviders, normalizedSpaces)
	if err != nil {
		return preparedDefinitionSet{}, err
	}
	return preparedDefinitionSet{
		providers:           normalizedProviders,
		spaces:              normalizedSpaces,
		definitionSetDigest: definitionSetDigest,
	}, nil
}

// DefinitionSyncHook runs inside a caller-owned definition-sync transaction
// after the installation manifest fence is locked and before any embedding
// provider profile is locked or changed. It must not commit or roll back the
// supplied transaction.
type DefinitionSyncHook func(context.Context, database.Transaction) error

// DefinitionSyncResult describes the immutable definition-set fence and the
// configured space identities reconciled by SyncDefinitionsTx. Space IDs are
// available without issuing a separate read outside the caller's transaction.
type DefinitionSyncResult struct {
	DefinitionSetDigest string
	ConfiguredSpaceIDs  []string
}

func (repository *Repository) SyncDefinitions(ctx context.Context, manifestGeneration int64,
	providers []ProviderDefinition, spaces []SpaceDefinition,
) ([]Space, error) {
	if manifestGeneration < 1 {
		return nil, fmt.Errorf("%w: embedding manifest generation must be positive", ErrInvalidInput)
	}
	if _, err := DefinitionSetDigest(providers, spaces); err != nil {
		return nil, err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin embedding definition sync: %w", err)
	}
	defer rollback(transaction)
	result, err := repository.SyncDefinitionsTx(ctx, transaction, manifestGeneration, providers, spaces, nil)
	if err != nil {
		return nil, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit embedding definition sync: %w", err)
	}
	if len(result.ConfiguredSpaceIDs) == 0 {
		return []Space{}, nil
	}
	return repository.listSpaces(ctx, result.ConfiguredSpaceIDs)
}

// SyncDefinitionsTx reconciles an embedding manifest inside a caller-owned
// transaction. It neither starts nor finishes that transaction and does not
// list configured spaces outside it; callers own rollback/commit after this
// method returns.
func (repository *Repository) SyncDefinitionsTx(ctx context.Context, transaction database.Transaction,
	manifestGeneration int64, providers []ProviderDefinition, spaces []SpaceDefinition, hook DefinitionSyncHook,
) (DefinitionSyncResult, error) {
	if manifestGeneration < 1 {
		return DefinitionSyncResult{}, fmt.Errorf("%w: embedding manifest generation must be positive", ErrInvalidInput)
	}
	prepared, err := prepareDefinitionSet(providers, spaces)
	if err != nil {
		return DefinitionSyncResult{}, err
	}
	if transaction == nil {
		return DefinitionSyncResult{}, fmt.Errorf("embedding definition sync requires a transaction")
	}
	// The API process and embedding worker may start together. Serialize the
	// definition reconciliation so neither process can retire rows while the
	// other is restoring the same manifest.
	if _, err := transaction.Exec(ctx, `
		SELECT pg_advisory_xact_lock(hashtextextended('carlina.embedding-definitions', 0))
	`); err != nil {
		return DefinitionSyncResult{}, fmt.Errorf("lock embedding definition sync: %w", err)
	}
	// The manifest generation fences the complete normalized definition set,
	// including omissions. Per-provider and per-space digests remain the
	// narrower runtime and probe fences; this global value is used only during
	// reconciliation so an old replica cannot roll back a newer manifest.
	var storedManifestGeneration int64
	var storedDefinitionSetDigest string
	if err := transaction.QueryRow(ctx, `
		SELECT embedding_manifest_generation, embedding_manifest_digest
		FROM carlina.installation
		WHERE singleton
		FOR UPDATE
	`).Scan(&storedManifestGeneration, &storedDefinitionSetDigest); err != nil {
		return DefinitionSyncResult{}, fmt.Errorf("lock embedding manifest generation: %w", err)
	}
	if manifestGeneration < storedManifestGeneration {
		return DefinitionSyncResult{}, fmt.Errorf("%w: embedding manifest generation %d is older than applied generation %d",
			ErrConflict, manifestGeneration, storedManifestGeneration)
	}
	if manifestGeneration == storedManifestGeneration && prepared.definitionSetDigest != storedDefinitionSetDigest {
		return DefinitionSyncResult{}, fmt.Errorf("%w: embedding manifest generation %d has conflicting definitions",
			ErrConflict, manifestGeneration)
	}
	if hook != nil {
		if err := hook(ctx, transaction); err != nil {
			return DefinitionSyncResult{}, fmt.Errorf("run embedding definition sync hook: %w", err)
		}
	}
	// RecordSpaceProbe locks provider profiles before changing a space. Take all
	// existing provider locks before this sync can touch any spaces so stale-row
	// retirement uses the same provider -> space ordering.
	if err := lockEmbeddingProvidersForDefinitionSync(ctx, transaction); err != nil {
		return DefinitionSyncResult{}, err
	}
	providerIDs := make(map[string]string, len(prepared.providers))
	providerNeedsProbe := make(map[string]bool, len(prepared.providers))
	for _, definition := range prepared.providers {
		var providerID, storedDigest, storedState string
		var storedKind ProviderKind
		err := transaction.QueryRow(ctx, `
			SELECT provider_id::text, kind, config_digest, state
			FROM carlina.embedding_provider_profiles
			WHERE provider_key = $1
			FOR UPDATE
		`, definition.Key).Scan(&providerID, &storedKind, &storedDigest, &storedState)
		if errors.Is(err, pgx.ErrNoRows) {
			err = transaction.QueryRow(ctx, `
				INSERT INTO carlina.embedding_provider_profiles (
					provider_key, kind, display_name, config_digest, capabilities, requires_disclosure, state
				) VALUES ($1, $2, $3, $4, $5::jsonb, $6, 'unavailable')
				RETURNING provider_id::text
			`, definition.Key, definition.Kind, definition.DisplayName, definition.ConfigDigest,
				[]byte(definition.Capabilities), definition.RequiresDisclosure).Scan(&providerID)
			providerNeedsProbe[definition.Key] = true
		} else if err == nil {
			if storedKind != definition.Kind {
				return DefinitionSyncResult{}, fmt.Errorf("%w: embedding provider %q cannot change adapter kind", ErrConflict, definition.Key)
			}
			resetHealth := storedDigest != definition.ConfigDigest || storedState == "disabled"
			state := storedState
			if resetHealth {
				state = "unavailable"
			}
			_, err = transaction.Exec(ctx, `
				UPDATE carlina.embedding_provider_profiles
				SET display_name = $2, config_digest = $3, capabilities = $4::jsonb,
					state = $5, requires_disclosure = $7,
					last_probe_at = CASE WHEN $6 THEN NULL ELSE last_probe_at END,
					last_probe_status = CASE WHEN $6 THEN NULL ELSE last_probe_status END,
					last_seen_at = clock_timestamp(), updated_at = clock_timestamp()
				WHERE provider_id = $1::uuid
			`, providerID, definition.DisplayName, definition.ConfigDigest,
				[]byte(definition.Capabilities), state, resetHealth, definition.RequiresDisclosure)
			providerNeedsProbe[definition.Key] = resetHealth
		}
		if err != nil {
			return DefinitionSyncResult{}, fmt.Errorf("sync embedding provider %q: %w", definition.Key, err)
		}
		providerIDs[definition.Key] = providerID
	}
	configuredSpaceIDs := make([]string, 0, len(prepared.spaces))
	for _, definition := range prepared.spaces {
		providerID := providerIDs[definition.ProviderKey]
		var spaceID, storedDigest, storedDisplayName, storedState string
		err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.embedding_spaces (
				provider_id, space_key, version, display_name, model_id,
				model_revision, dimension, native_dimension, adapter_contract,
				preprocessing_digest, input_recipe_key, input_format_key,
				query_instruction, document_instruction,
				definition_digest,
				state
			) VALUES (
				$1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15,
				'unavailable'
			)
			ON CONFLICT (provider_id, space_key, version) DO NOTHING
			RETURNING space_id::text, definition_digest, display_name, state
		`, providerID, definition.Key, definition.Version, definition.DisplayName,
			definition.ModelID, definition.ModelRevision, definition.Dimension,
			definition.NativeDimension, definition.AdapterContract,
			definition.PreprocessingDigest, definition.InputRecipeKey, definition.InputFormatKey,
			definition.QueryInstruction,
			definition.DocumentInstruction, definition.DefinitionDigest).Scan(
			&spaceID, &storedDigest, &storedDisplayName, &storedState)
		if errors.Is(err, pgx.ErrNoRows) {
			err = transaction.QueryRow(ctx, `
				SELECT space_id::text, definition_digest, display_name, state
				FROM carlina.embedding_spaces
				WHERE provider_id = $1::uuid AND space_key = $2 AND version = $3
				FOR UPDATE
			`, providerID, definition.Key, definition.Version).Scan(
				&spaceID, &storedDigest, &storedDisplayName, &storedState)
		}
		if err != nil {
			return DefinitionSyncResult{}, fmt.Errorf("sync embedding space %q: %w", definition.Key, err)
		}
		if storedDigest != definition.DefinitionDigest {
			return DefinitionSyncResult{}, fmt.Errorf("%w: embedding space %q version %d has a different immutable definition",
				ErrConflict, definition.Key, definition.Version)
		}
		if storedDisplayName != definition.DisplayName {
			return DefinitionSyncResult{}, fmt.Errorf("%w: embedding space %q version %d has a different immutable display name",
				ErrConflict, definition.Key, definition.Version)
		}
		state := storedState
		if storedState == "retired" || providerNeedsProbe[definition.ProviderKey] {
			state = "unavailable"
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.embedding_spaces
			SET state = $2, last_seen_at = clock_timestamp(), updated_at = clock_timestamp()
			WHERE space_id = $1::uuid
		`, spaceID, state); err != nil {
			return DefinitionSyncResult{}, fmt.Errorf("restore configured embedding space %q: %w", definition.Key, err)
		}
		configuredSpaceIDs = append(configuredSpaceIDs, spaceID)
	}
	configuredProviderKeys := make([]string, 0, len(prepared.providers))
	for _, definition := range prepared.providers {
		configuredProviderKeys = append(configuredProviderKeys, definition.Key)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_spaces
		SET state = 'retired', updated_at = clock_timestamp()
		WHERE NOT (space_id::text = ANY($1::text[])) AND state <> 'retired'
	`, configuredSpaceIDs); err != nil {
		return DefinitionSyncResult{}, fmt.Errorf("retire stale embedding spaces: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_provider_profiles
		SET state = 'disabled', updated_at = clock_timestamp()
		WHERE NOT (provider_key = ANY($1::text[])) AND state <> 'disabled'
	`, configuredProviderKeys); err != nil {
		return DefinitionSyncResult{}, fmt.Errorf("disable stale embedding providers: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_provider_profiles AS provider
		SET state = 'unavailable', updated_at = clock_timestamp()
		WHERE provider.provider_key = ANY($1::text[])
		  AND NOT EXISTS (
			SELECT 1 FROM carlina.embedding_spaces AS space
			WHERE space.provider_id = provider.provider_id AND space.state <> 'retired'
		  )
	`, configuredProviderKeys); err != nil {
		return DefinitionSyncResult{}, fmt.Errorf("mark empty embedding providers unavailable: %w", err)
	}
	result, err := transaction.Exec(ctx, `
		UPDATE carlina.installation
		SET embedding_manifest_generation = $1,
			embedding_manifest_digest = $2
		WHERE singleton
	`, manifestGeneration, prepared.definitionSetDigest)
	if err != nil {
		return DefinitionSyncResult{}, fmt.Errorf("record embedding manifest generation: %w", err)
	}
	if result.RowsAffected() != 1 {
		return DefinitionSyncResult{}, fmt.Errorf("record embedding manifest generation: installation singleton is missing")
	}
	return DefinitionSyncResult{
		DefinitionSetDigest: prepared.definitionSetDigest,
		ConfiguredSpaceIDs:  append([]string{}, configuredSpaceIDs...),
	}, nil
}

func lockEmbeddingProvidersForDefinitionSync(ctx context.Context, transaction database.Transaction) error {
	rows, err := transaction.Query(ctx, `
		SELECT provider_id
		FROM carlina.embedding_provider_profiles
		ORDER BY provider_id
		FOR UPDATE
	`)
	if err != nil {
		return fmt.Errorf("lock embedding providers for definition sync: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var providerID string
		if err := rows.Scan(&providerID); err != nil {
			return fmt.Errorf("scan embedding provider lock: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate embedding provider locks: %w", err)
	}
	return nil
}

func (repository *Repository) MarkSpacesUnverified(ctx context.Context, spaceIDs []string) error {
	if len(spaceIDs) == 0 {
		return nil
	}
	for _, spaceID := range spaceIDs {
		if !uuidPattern.MatchString(spaceID) {
			return ErrInvalidInput
		}
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin embedding health reset: %w", err)
	}
	defer rollback(transaction)
	if _, err := transaction.Exec(ctx, `
		SELECT pg_advisory_xact_lock(hashtextextended('carlina.embedding-definitions', 0))
	`); err != nil {
		return fmt.Errorf("lock embedding health reset: %w", err)
	}
	rows, err := transaction.Query(ctx, `
		SELECT provider.provider_id::text
		FROM carlina.embedding_provider_profiles AS provider
		WHERE provider.provider_id IN (
			SELECT space.provider_id FROM carlina.embedding_spaces AS space
			WHERE space.space_id::text = ANY($1::text[])
		)
		ORDER BY provider.provider_id
		FOR UPDATE OF provider
	`, spaceIDs)
	if err != nil {
		return fmt.Errorf("lock unverified embedding providers: %w", err)
	}
	providerIDs := make([]string, 0)
	for rows.Next() {
		var providerID string
		if err := rows.Scan(&providerID); err != nil {
			rows.Close()
			return fmt.Errorf("scan unverified embedding provider: %w", err)
		}
		providerIDs = append(providerIDs, providerID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate unverified embedding providers: %w", err)
	}
	rows.Close()
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_spaces
		SET state = 'unavailable', updated_at = clock_timestamp()
		WHERE space_id::text = ANY($1::text[]) AND state <> 'retired'
	`, spaceIDs); err != nil {
		return fmt.Errorf("mark embedding spaces unverified: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_provider_profiles AS provider
		SET state = CASE WHEN EXISTS (
				SELECT 1 FROM carlina.embedding_spaces AS space
				WHERE space.provider_id = provider.provider_id AND space.state = 'active'
			) THEN 'active' ELSE 'unavailable' END,
			last_probe_at = NULL, last_probe_status = NULL,
			updated_at = clock_timestamp()
		WHERE provider.provider_id::text = ANY($1::text[])
		  AND provider.state <> 'disabled'
	`, providerIDs); err != nil {
		return fmt.Errorf("aggregate unverified embedding providers: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit embedding health reset: %w", err)
	}
	return nil
}

func (repository *Repository) RecordSpaceProbe(ctx context.Context, runtimeActivationGeneration int64,
	spaceID, providerConfigDigest, spaceDefinitionDigest string, healthy bool,
) error {
	spaceID = stringTrim(spaceID)
	providerConfigDigest = stringTrim(providerConfigDigest)
	spaceDefinitionDigest = stringTrim(spaceDefinitionDigest)
	if runtimeActivationGeneration < 0 || !uuidPattern.MatchString(spaceID) || !digestPattern.MatchString(providerConfigDigest) ||
		!digestPattern.MatchString(spaceDefinitionDigest) {
		return ErrInvalidInput
	}
	status := "error"
	state := "unavailable"
	if healthy {
		status = "ok"
		state = "active"
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin embedding space probe: %w", err)
	}
	defer rollback(transaction)
	// Runtime activation takes the installation row FOR UPDATE before touching
	// provider definitions. Take its compatible lock first so a probe either
	// publishes entirely before that activation or observes its new generation;
	// do not invert this with the provider lock below.
	if err := lockRuntimeActivationGenerationTx(ctx, transaction, runtimeActivationGeneration); err != nil {
		return err
	}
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
		SET state = $2, updated_at = clock_timestamp()
		WHERE space_id = $1::uuid AND provider_id = $3::uuid AND state <> 'retired'
	`, spaceID, state, providerID)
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
	if healthy {
		if err := retryAutomaticActivationsTx(ctx, transaction, spaceID); err != nil {
			return err
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit embedding space probe: %w", err)
	}
	return nil
}

// lockRuntimeActivationGenerationTx fences a bounded provider operation to the
// immutable runtime activation snapshot acquired by its caller. The
// installation row is deliberately locked before provider and run rows: an
// activation locks installation FOR UPDATE and then reconciles providers, so
// this order serializes the two flows without a lock inversion. The existing
// ErrProviderConfigChanged remains the neutral handoff signal for every
// provider/runtime cutover, including a same-digest reactivation.
func lockRuntimeActivationGenerationTx(ctx context.Context, transaction pgx.Tx, runtimeActivationGeneration int64) error {
	if runtimeActivationGeneration < 0 {
		return ErrInvalidInput
	}
	var currentActivationGeneration int64
	err := transaction.QueryRow(ctx, `
		SELECT runtime_configuration_activation_generation
		FROM carlina.installation
		WHERE singleton
		FOR SHARE
	`).Scan(&currentActivationGeneration)
	if err != nil {
		return fmt.Errorf("lock runtime activation generation: %w", err)
	}
	if currentActivationGeneration != runtimeActivationGeneration {
		return ErrProviderConfigChanged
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
	return repository.listSpaces(ctx, nil)
}

func (repository *Repository) listSpaces(ctx context.Context, ids []string) ([]Space, error) {
	if ids == nil {
		ids = []string{}
	}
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
		WHERE (cardinality($1::text[]) = 0 OR space.space_id::text = ANY($1::text[]))
		  AND provider.state <> 'disabled' AND space.state <> 'retired'
		ORDER BY space.display_name, space.version DESC, space.space_id
	`, ids)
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
	// above so a concurrent manifest sync cannot change the approval envelope.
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

func stringTrim(value string) string {
	for len(value) > 0 && (value[0] == ' ' || value[0] == '\t' || value[0] == '\n' || value[0] == '\r') {
		value = value[1:]
	}
	for len(value) > 0 {
		last := value[len(value)-1]
		if last != ' ' && last != '\t' && last != '\n' && last != '\r' {
			break
		}
		value = value[:len(value)-1]
	}
	return value
}
