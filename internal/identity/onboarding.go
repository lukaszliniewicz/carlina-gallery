package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
)

const (
	initialLibraryKey = "photos"
)

// CreateInitialLibrary atomically creates the fixed first Photos library and
// its active owner membership. Only an exact replay by the same current admin
// is accepted after creation; another library or a changed topology conflicts.
func (repository *Repository) CreateInitialLibrary(ctx context.Context, session Session,
	input CreateInitialLibraryInput, requestID string,
) (OnboardingLibraryResult, error) {
	name, err := normalizeInitialLibraryName(input.Name)
	if err != nil {
		return OnboardingLibraryResult{}, err
	}
	definition, err := derivativepolicy.Build(input.DerivativePolicy)
	if err != nil {
		if errors.Is(err, derivativepolicy.ErrInvalidPlan) {
			return OnboardingLibraryResult{}, ErrInvalidInput
		}
		return OnboardingLibraryResult{}, err
	}
	if !repository.initialLibraryStoresConfigured() {
		return OnboardingLibraryResult{}, ErrOnboardingUnavailable
	}

	result, err := database.Retry(ctx, func() (OnboardingLibraryResult, error) {
		return repository.createInitialLibraryOnce(ctx, session, name, definition, requestID)
	})
	if database.IsTransactionConflict(err) {
		return OnboardingLibraryResult{}, ErrOnboardingUnavailable
	}
	return result, err
}

func (repository *Repository) createInitialLibraryOnce(ctx context.Context, session Session, name string,
	definition derivativepolicy.Definition, requestID string,
) (OnboardingLibraryResult, error) {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return OnboardingLibraryResult{}, fmt.Errorf("begin initial-library creation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck

	// The transaction-scoped lock makes concurrent browser attempts converge on
	// one first-library shape. A retried transaction turns the
	// one possible stale snapshot into the exact replay path.
	if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('carlina.identity.initial_library'))`); err != nil {
		return OnboardingLibraryResult{}, fmt.Errorf("lock initial-library creation: %w", err)
	}
	if err := repository.requireCurrentAdminSessionLocked(ctx, transaction, session); err != nil {
		return OnboardingLibraryResult{}, err
	}
	libraries, err := readInitialLibraryShapes(ctx, transaction)
	if err != nil {
		return OnboardingLibraryResult{}, err
	}
	if len(libraries) == 1 {
		policyID, policyErr := resolveInitialDerivativePolicy(ctx, transaction, definition)
		if policyErr != nil {
			return OnboardingLibraryResult{}, policyErr
		}
		membership, replayErr := repository.exactInitialLibraryReplay(ctx, transaction, session.User.ID, name, definition, policyID, libraries[0])
		if replayErr != nil {
			return OnboardingLibraryResult{}, replayErr
		}
		if err := transaction.Commit(ctx); err != nil {
			return OnboardingLibraryResult{}, fmt.Errorf("commit initial-library replay: %w", err)
		}
		return OnboardingLibraryResult{Membership: membership, Created: false}, nil
	}
	if len(libraries) != 0 {
		return OnboardingLibraryResult{}, ErrConflict
	}
	policyID, err := ensureInitialDerivativePolicy(ctx, transaction, definition)
	if err != nil {
		return OnboardingLibraryResult{}, err
	}

	originalStoreID, err := ensureInitialLocalStore(ctx, transaction, repository.managedOriginalStoreKey)
	if err != nil {
		return OnboardingLibraryResult{}, err
	}
	derivativeStoreID, err := ensureInitialLocalStore(ctx, transaction, repository.derivativeStoreKey)
	if err != nil {
		return OnboardingLibraryResult{}, err
	}

	var libraryID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.libraries (
			library_key, name, original_store_id, derivative_store_id, derivative_policy_id
		)
		VALUES ($1, $2, $3::uuid, $4::uuid, $5::uuid)
		RETURNING library_id::text`, initialLibraryKey, name, originalStoreID, derivativeStoreID, policyID).Scan(&libraryID); err != nil {
		return OnboardingLibraryResult{}, fmt.Errorf("create initial library: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.library_memberships
			(library_id, user_id, role, state, location_precision, membership_revision, created_by)
		VALUES ($1::uuid, $2::uuid, 'owner', 'active', 'exact', 1, $2::uuid)`, libraryID, session.User.ID); err != nil {
		return OnboardingLibraryResult{}, fmt.Errorf("create initial-library owner membership: %w", err)
	}
	auditEventID, err := insertInitialLibraryAudit(ctx, transaction, session.User.ID, session.ID, libraryID, requestID, map[string]any{
		"derivative_policy_mode":   definition.Mode,
		"derivative_policy_digest": definition.Digest,
		"derivative_policy_key":    definition.Key,
	})
	if err != nil {
		return OnboardingLibraryResult{}, err
	}
	if err := publishInitialLibraryDerivativePolicyBinding(ctx, transaction, libraryID, policyID, definition.Digest,
		session.User.ID, session.ID, auditEventID); err != nil {
		return OnboardingLibraryResult{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return OnboardingLibraryResult{}, fmt.Errorf("commit initial-library creation: %w", err)
	}
	return OnboardingLibraryResult{Membership: Membership{
		LibraryID: libraryID, LibraryKey: initialLibraryKey, LibraryName: name,
		Role: MembershipRoleOwner, LocationPrecision: places.PrecisionExact, Revision: 1,
	}, Created: true}, nil
}

// insertInitialLibraryAudit creates the immutable audit witness consumed by
// schema 52's deferred initial-binding guard.  It intentionally stores the
// library relationship as well as the existing subject shape so the binding
// cannot be fabricated with an unrelated same-transaction audit event.
func insertInitialLibraryAudit(ctx context.Context, transaction pgx.Tx, actorUserID, actorSessionID, libraryID, requestID string,
	details map[string]any,
) (int64, error) {
	document, err := json.Marshal(details)
	if err != nil {
		return 0, fmt.Errorf("encode initial-library audit details: %w", err)
	}
	var eventID int64
	err = transaction.QueryRow(ctx, `
		INSERT INTO carlina.audit_events
			(actor_user_id, actor_session_id, library_id, event_type, subject_type, subject_id, outcome, request_id, details)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'identity.initial_library_created', 'library', $3::uuid::text, 'success', NULLIF($4, ''), $5::jsonb)
		RETURNING event_id`, actorUserID, actorSessionID, libraryID, requestID, document).Scan(&eventID)
	if err != nil {
		return 0, fmt.Errorf("write initial-library audit event: %w", err)
	}
	return eventID, nil
}

// publishInitialLibraryDerivativePolicyBinding establishes the one allowed
// schema-52 application publication: an audited, unvalidated generation-one
// initial policy fact. Later activation/rollback is deliberately unavailable
// until shared media-runtime validation exists.
func publishInitialLibraryDerivativePolicyBinding(ctx context.Context, transaction pgx.Tx, libraryID, policyID, definitionDigest,
	actorUserID, actorSessionID string, auditEventID int64,
) error {
	var bindingID string
	err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.library_derivative_policy_bindings
			(library_id, generation, policy_id, policy_definition_digest, origin, activation_validation_state,
			 actor_user_id, actor_session_id, audit_event_id)
		VALUES ($1::uuid, 1, $2::uuid, $3, 'initial', 'unvalidated', $4::uuid, $5::uuid, $6)
		RETURNING binding_id::text`, libraryID, policyID, definitionDigest, actorUserID, actorSessionID, auditEventID).Scan(&bindingID)
	if err != nil {
		return fmt.Errorf("publish initial-library derivative binding: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.library_derivative_policy_states
			(library_id, current_binding_id, generation, policy_id, policy_definition_digest)
		VALUES ($1::uuid, $2::uuid, 1, $3::uuid, $4)`, libraryID, bindingID, policyID, definitionDigest); err != nil {
		return fmt.Errorf("publish initial-library derivative policy head: %w", err)
	}
	return nil
}

// resolveInitialDerivativePolicy finds and verifies the exact v3 definition
// requested on an idempotent replay. It deliberately never reinterprets a
// historical root as the current policy.
func resolveInitialDerivativePolicy(ctx context.Context, transaction pgx.Tx, definition derivativepolicy.Definition) (string, error) {
	var policyID string
	err := transaction.QueryRow(ctx, `
		SELECT policy_id::text
		FROM carlina.derivative_policies
		WHERE definition_digest = $1
		FOR SHARE`, definition.Digest).Scan(&policyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrConflict
	}
	if err != nil {
		return "", fmt.Errorf("resolve initial-library derivative policy: %w", err)
	}
	if err := verifyInitialDerivativePolicy(ctx, transaction, policyID, definition); err != nil {
		return "", err
	}
	return policyID, nil
}

// ensureInitialDerivativePolicy persists a complete v3 root before a library
// can reference it. The first-library advisory lock serializes normal callers;
// the digest uniqueness constraint also makes an independent future caller
// converge safely on the same immutable definition.
func ensureInitialDerivativePolicy(ctx context.Context, transaction pgx.Tx, definition derivativepolicy.Definition) (string, error) {
	var policyID string
	err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.derivative_policies (policy_key, version, name, definition_digest)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (definition_digest) DO NOTHING
		RETURNING policy_id::text`, definition.Key, derivativepolicy.Version, definition.Name, definition.Digest).Scan(&policyID)
	if err == nil {
		if err := persistInitialDerivativePolicyDefinition(ctx, transaction, policyID, definition); err != nil {
			return "", err
		}
		if err := verifyInitialDerivativePolicy(ctx, transaction, policyID, definition); err != nil {
			return "", err
		}
		return policyID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("create v3 derivative policy root: %w", err)
	}
	return resolveInitialDerivativePolicy(ctx, transaction, definition)
}

func persistInitialDerivativePolicyDefinition(ctx context.Context, transaction pgx.Tx, policyID string, definition derivativepolicy.Definition) error {
	recipeIDs := make(map[string]string, len(definition.Recipes))
	for _, recipe := range definition.Recipes {
		var recipeID string
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.derivative_recipes
				(policy_id, recipe_key, width, height, fit, allow_upscale, sort_order)
			VALUES ($1::uuid, $2, $3, $4, $5, $6, $7)
			RETURNING recipe_id::text`, policyID, recipe.Key, recipe.Width, recipe.Height, recipe.Fit,
			recipe.AllowUpscale, recipe.SortOrder).Scan(&recipeID); err != nil {
			return fmt.Errorf("create v3 derivative recipe %s: %w", recipe.Key, err)
		}
		recipeIDs[recipe.Key] = recipeID
	}
	formatIDs := make(map[derivativepolicy.OutputFormat]string, len(definition.Formats))
	for _, format := range definition.Formats {
		var effort any
		if format.HasEffort {
			effort = format.Effort
		}
		var formatID string
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.derivative_formats
				(policy_id, format_key, media_type, file_extension, quality, effort, lossless, progressive, sort_order)
			VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9)
			RETURNING format_id::text`, policyID, string(format.Key), format.MediaType, format.Extension,
			format.Quality, effort, format.Lossless, format.Progressive, format.SortOrder).Scan(&formatID); err != nil {
			return fmt.Errorf("create v3 derivative format %s: %w", format.Key, err)
		}
		formatIDs[format.Key] = formatID
	}
	for _, variant := range definition.Variants {
		recipeID, recipeOK := recipeIDs[variant.RecipeKey]
		formatID, formatOK := formatIDs[variant.Format]
		if !recipeOK || !formatOK {
			return fmt.Errorf("v3 derivative definition is incomplete: %w", ErrConflict)
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.derivative_variants
				(policy_id, recipe_id, format_id, generation_mode, priority, generator_contract)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6)`, policyID, recipeID, formatID,
			variant.GenerationMode, variant.Priority, variant.RenderContract); err != nil {
			return fmt.Errorf("create v3 derivative variant %s/%s: %w", variant.RecipeKey, variant.Format, err)
		}
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.derivative_policy_v3_definitions (
			policy_id, selection_mode, preferred_format, catalogue_format,
			jpeg_compatibility, fallback_formats, quality, definition, canonical_definition, definition_digest
		)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10)`,
		policyID, string(definition.Mode), string(definition.Policy.PreferredBrowsingFormat),
		string(definition.Policy.CatalogueFormat), string(definition.Policy.JPEGCompatibility),
		definition.FallbackKey(),
		string(definition.Policy.Quality), string(definition.CanonicalJSON), string(definition.CanonicalJSON),
		definition.Digest); err != nil {
		return fmt.Errorf("create v3 derivative policy sidecar: %w", err)
	}
	return nil
}

func verifyInitialDerivativePolicy(ctx context.Context, transaction pgx.Tx, policyID string, definition derivativepolicy.Definition) error {
	var key, name, digest string
	var version int
	err := transaction.QueryRow(ctx, `
		SELECT policy_key, version, name, definition_digest
		FROM carlina.derivative_policies
		WHERE policy_id = $1::uuid
		FOR SHARE`, policyID).Scan(&key, &version, &name, &digest)
	if errors.Is(err, pgx.ErrNoRows) {
		return initialDerivativePolicyConflict("root missing")
	}
	if err != nil {
		return fmt.Errorf("verify v3 derivative policy root: %w", err)
	}
	if key != definition.Key || version != derivativepolicy.Version || name != definition.Name || digest != definition.Digest {
		return initialDerivativePolicyConflict("root shape differs")
	}
	var mode, preferred, catalogue, compatibility, fallbacks, quality, canonical, sidecarDigest string
	err = transaction.QueryRow(ctx, `
		SELECT selection_mode, preferred_format, catalogue_format, jpeg_compatibility,
			fallback_formats, quality,
			canonical_definition, definition_digest
		FROM carlina.derivative_policy_v3_definitions
		WHERE policy_id = $1::uuid
		FOR SHARE`, policyID).Scan(&mode, &preferred, &catalogue, &compatibility,
		&fallbacks, &quality, &canonical, &sidecarDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return initialDerivativePolicyConflict("sidecar missing")
	}
	if err != nil {
		return fmt.Errorf("verify v3 derivative policy sidecar: %w", err)
	}
	for _, comparison := range []struct {
		field string
		equal bool
	}{
		{field: "sidecar mode", equal: mode == string(definition.Mode)},
		{field: "sidecar preferred format", equal: preferred == string(definition.Policy.PreferredBrowsingFormat)},
		{field: "sidecar catalogue format", equal: catalogue == string(definition.Policy.CatalogueFormat)},
		{field: "sidecar JPEG compatibility", equal: compatibility == string(definition.Policy.JPEGCompatibility)},
		{field: "sidecar fallback formats", equal: fallbacks == definition.FallbackKey()},
		{field: "sidecar quality", equal: quality == string(definition.Policy.Quality)},
		{field: "sidecar canonical definition", equal: canonical == string(definition.CanonicalJSON)},
		{field: "sidecar digest", equal: sidecarDigest == definition.Digest},
	} {
		if !comparison.equal {
			return initialDerivativePolicyConflict(comparison.field + " differs")
		}
	}
	if err := verifyInitialDerivativeRecipes(ctx, transaction, policyID, definition.Recipes); err != nil {
		return err
	}
	if err := verifyInitialDerivativeFormats(ctx, transaction, policyID, definition.Formats); err != nil {
		return err
	}
	return verifyInitialDerivativeVariants(ctx, transaction, policyID, definition.Variants)
}

func verifyInitialDerivativeRecipes(ctx context.Context, transaction pgx.Tx, policyID string, expected []derivativepolicy.RecipeSpec) error {
	rows, err := transaction.Query(ctx, `
		SELECT recipe_key, width, height, fit, allow_upscale, sort_order
		FROM carlina.derivative_recipes
		WHERE policy_id = $1::uuid`, policyID)
	if err != nil {
		return fmt.Errorf("verify v3 derivative recipes: %w", err)
	}
	defer rows.Close()
	actual := make(map[string]derivativepolicy.RecipeSpec, len(expected))
	for rows.Next() {
		var spec derivativepolicy.RecipeSpec
		if err := rows.Scan(&spec.Key, &spec.Width, &spec.Height, &spec.Fit, &spec.AllowUpscale, &spec.SortOrder); err != nil {
			return fmt.Errorf("scan v3 derivative recipe: %w", err)
		}
		actual[spec.Key] = spec
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("verify v3 derivative recipes: %w", err)
	}
	if len(actual) != len(expected) {
		return initialDerivativePolicyConflict("recipe count differs")
	}
	for _, spec := range expected {
		if actual[spec.Key] != spec {
			return initialDerivativePolicyConflict("recipe differs")
		}
	}
	return nil
}

func verifyInitialDerivativeFormats(ctx context.Context, transaction pgx.Tx, policyID string, expected []derivativepolicy.FormatSpec) error {
	rows, err := transaction.Query(ctx, `
		SELECT format_key, media_type, file_extension, quality, COALESCE(effort, -1),
			lossless, progressive, sort_order
		FROM carlina.derivative_formats
		WHERE policy_id = $1::uuid`, policyID)
	if err != nil {
		return fmt.Errorf("verify v3 derivative formats: %w", err)
	}
	defer rows.Close()
	actual := make(map[derivativepolicy.OutputFormat]derivativepolicy.FormatSpec, len(expected))
	for rows.Next() {
		var key string
		var spec derivativepolicy.FormatSpec
		var effort int
		if err := rows.Scan(&key, &spec.MediaType, &spec.Extension, &spec.Quality, &effort,
			&spec.Lossless, &spec.Progressive, &spec.SortOrder); err != nil {
			return fmt.Errorf("scan v3 derivative format: %w", err)
		}
		spec.Key = derivativepolicy.OutputFormat(key)
		spec.HasEffort = effort >= 0
		if spec.HasEffort {
			spec.Effort = effort
		}
		actual[spec.Key] = spec
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("verify v3 derivative formats: %w", err)
	}
	if len(actual) != len(expected) {
		return initialDerivativePolicyConflict("format count differs")
	}
	for _, spec := range expected {
		if actual[spec.Key] != spec {
			return initialDerivativePolicyConflict("format differs")
		}
	}
	return nil
}

func verifyInitialDerivativeVariants(ctx context.Context, transaction pgx.Tx, policyID string, expected []derivativepolicy.VariantSpec) error {
	rows, err := transaction.Query(ctx, `
		SELECT recipe.recipe_key, format.format_key, variant.generation_mode,
			variant.priority, variant.generator_contract
		FROM carlina.derivative_variants AS variant
		JOIN carlina.derivative_recipes AS recipe ON recipe.recipe_id = variant.recipe_id
		JOIN carlina.derivative_formats AS format ON format.format_id = variant.format_id
		WHERE variant.policy_id = $1::uuid`, policyID)
	if err != nil {
		return fmt.Errorf("verify v3 derivative variants: %w", err)
	}
	defer rows.Close()
	actual := make(map[string]derivativepolicy.VariantSpec, len(expected))
	for rows.Next() {
		var key string
		var spec derivativepolicy.VariantSpec
		var format string
		if err := rows.Scan(&spec.RecipeKey, &format, &spec.GenerationMode, &spec.Priority,
			&spec.RenderContract); err != nil {
			return fmt.Errorf("scan v3 derivative variant: %w", err)
		}
		spec.Format = derivativepolicy.OutputFormat(format)
		key = spec.RecipeKey + "/" + format
		actual[key] = spec
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("verify v3 derivative variants: %w", err)
	}
	if len(actual) != len(expected) {
		return initialDerivativePolicyConflict("variant count differs")
	}
	for _, spec := range expected {
		if actual[spec.RecipeKey+"/"+string(spec.Format)] != spec {
			return initialDerivativePolicyConflict("variant differs")
		}
	}
	return nil
}

func initialDerivativePolicyConflict(reason string) error {
	return fmt.Errorf("%w: v3 derivative policy %s", ErrConflict, reason)
}

type initialLibraryShape struct {
	libraryID               string
	libraryKey              string
	name                    string
	derivativePolicyID      string
	derivativePolicyKey     string
	derivativePolicyVersion int
	originalStoreKey        string
	originalStoreKind       string
	originalStoreState      string
	derivativeStoreKey      string
	derivativeStoreKind     string
	derivativeStoreState    string
}

func readInitialLibraryShapes(ctx context.Context, transaction pgx.Tx) ([]initialLibraryShape, error) {
	rows, err := transaction.Query(ctx, `
	SELECT l.library_id::text, l.library_key, l.name,
			policy.policy_id::text, policy.policy_key, policy.version,
			o.backend_key, o.kind, o.state,
			COALESCE(d.backend_key, ''), COALESCE(d.kind, ''), COALESCE(d.state, '')
		FROM carlina.libraries AS l
		JOIN carlina.library_derivative_policy_current AS binding ON binding.library_id = l.library_id
		JOIN carlina.derivative_policies AS policy
		  ON policy.policy_id = binding.policy_id
		 AND policy.definition_digest = binding.policy_definition_digest
		JOIN carlina.stores AS o ON o.store_id = l.original_store_id
		LEFT JOIN carlina.stores AS d ON d.store_id = l.derivative_store_id
		ORDER BY l.library_id
		FOR UPDATE OF l, o`)
	if err != nil {
		return nil, fmt.Errorf("inspect initial-library topology: %w", err)
	}
	defer rows.Close()
	shapes := make([]initialLibraryShape, 0, 1)
	for rows.Next() {
		var shape initialLibraryShape
		if err := rows.Scan(&shape.libraryID, &shape.libraryKey, &shape.name,
			&shape.derivativePolicyID, &shape.derivativePolicyKey, &shape.derivativePolicyVersion,
			&shape.originalStoreKey, &shape.originalStoreKind, &shape.originalStoreState,
			&shape.derivativeStoreKey, &shape.derivativeStoreKind, &shape.derivativeStoreState); err != nil {
			return nil, fmt.Errorf("scan initial-library topology: %w", err)
		}
		shapes = append(shapes, shape)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("inspect initial-library topology: %w", err)
	}
	return shapes, nil
}

func (repository *Repository) exactInitialLibraryReplay(ctx context.Context, transaction pgx.Tx, actorUserID, name string,
	definition derivativepolicy.Definition, policyID string, shape initialLibraryShape,
) (Membership, error) {
	if shape.libraryKey != initialLibraryKey || shape.name != name ||
		shape.derivativePolicyID != policyID || shape.derivativePolicyKey != definition.Key || shape.derivativePolicyVersion != derivativepolicy.Version ||
		shape.originalStoreKey != repository.managedOriginalStoreKey || shape.originalStoreKind != "local" || shape.originalStoreState != "active" ||
		shape.derivativeStoreKey != repository.derivativeStoreKey || shape.derivativeStoreKind != "local" || shape.derivativeStoreState != "active" {
		return Membership{}, ErrConflict
	}
	var role, state, precision, createdBy string
	var revision int64
	err := transaction.QueryRow(ctx, `
		SELECT role, state, location_precision, membership_revision, COALESCE(created_by::text, '')
		FROM carlina.library_memberships
		WHERE library_id = $1::uuid AND user_id = $2::uuid
		FOR SHARE`, shape.libraryID, actorUserID).Scan(&role, &state, &precision, &revision, &createdBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return Membership{}, ErrConflict
	}
	if err != nil {
		return Membership{}, fmt.Errorf("inspect initial-library owner membership: %w", err)
	}
	if role != MembershipRoleOwner || state != "active" || precision != string(places.PrecisionExact) || revision != 1 || createdBy != actorUserID {
		return Membership{}, ErrConflict
	}
	return Membership{LibraryID: shape.libraryID, LibraryKey: shape.libraryKey, LibraryName: shape.name,
		Role: role, LocationPrecision: places.Precision(precision), Revision: revision}, nil
}

func ensureInitialLocalStore(ctx context.Context, transaction pgx.Tx, backendKey string) (string, error) {
	var storeID string
	err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ($1, 'local')
		ON CONFLICT (backend_key) DO NOTHING
		RETURNING store_id::text`, backendKey).Scan(&storeID)
	if err == nil {
		return storeID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("upsert initial-library store: %w", err)
	}
	var kind, state string
	if err := transaction.QueryRow(ctx, `
		SELECT store_id::text, kind, state
		FROM carlina.stores
		WHERE backend_key = $1
		FOR SHARE`, backendKey).Scan(&storeID, &kind, &state); err != nil {
		return "", fmt.Errorf("verify initial-library store: %w", err)
	}
	if kind != "local" || state != "active" {
		return "", ErrConflict
	}
	return storeID, nil
}

func (repository *Repository) requireCurrentAdminSessionLocked(ctx context.Context, transaction pgx.Tx, session Session) error {
	if !uuidPattern.MatchString(session.ID) || !uuidPattern.MatchString(session.User.ID) || session.User.AuthRevision < 1 {
		return ErrUnauthenticated
	}
	now := repository.now().UTC()
	var sessionRevision, userRevision int64
	var state, role string
	err := transaction.QueryRow(ctx, `
		SELECT s.auth_revision, u.auth_revision, u.state, u.system_role
		FROM carlina.sessions AS s
		JOIN carlina.users AS u ON u.user_id = s.user_id
		WHERE s.session_id = $1::uuid AND s.user_id = $2::uuid
		  AND s.revoked_at IS NULL
		  AND s.idle_expires_at > $3 AND s.absolute_expires_at > $3
		FOR SHARE OF s, u`, session.ID, session.User.ID, now).Scan(&sessionRevision, &userRevision, &state, &role)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnauthenticated
	}
	if err != nil {
		return fmt.Errorf("validate current administrator session: %w", err)
	}
	if sessionRevision != session.User.AuthRevision || userRevision != session.User.AuthRevision {
		return ErrUnauthenticated
	}
	if state != "active" || role != SystemRoleAdmin {
		return ErrForbidden
	}
	return nil
}

func (repository *Repository) initialLibraryStoresConfigured() bool {
	return repository.managedOriginalStoreKey != repository.derivativeStoreKey &&
		onboardingStoreKeyValid(repository.managedOriginalStoreKey) && onboardingStoreKeyValid(repository.derivativeStoreKey)
}

func onboardingStoreKeyValid(key string) bool {
	if len(key) == 0 || len(key) > 100 {
		return false
	}
	for index, character := range key {
		if (character >= 'a' && character <= 'z') || (index > 0 && character >= '0' && character <= '9') ||
			(index > 0 && (character == '.' || character == '_' || character == '-')) {
			continue
		}
		return false
	}
	return true
}

func normalizeInitialLibraryName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 200 {
		return "", ErrInvalidInput
	}
	return name, nil
}
