package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepublication"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

const (
	derivativeSchedulingSeed int64 = 0x4465726976417474
	// Typed-policy preparation operations occupy the closed 700..100 background band.
	// Exact feature dependencies and visible browser requests must outrank that
	// backlog while remaining below media inspection (priority 1000).
	derivativeDependencyPriority  int16 = 800
	derivativeInteractivePriority int16 = 900
)

type derivativeRevision struct {
	RevisionID    string
	AssetID       string
	LibraryID     string
	FocalRevision int64
}

// derivativePolicyScope is the immutable library activation authority carried
// by every policy-dependent attempt.  A policy UUID is intentionally not a
// sufficient authority: activating the same policy again under a new runtime
// must never revive work or output from the earlier binding generation.
type derivativePolicyScope struct {
	BindingID        string
	Generation       int64
	PolicyID         string
	PolicyVersion    int
	DefinitionDigest string
}

func loadExecutableDerivativePolicyScope(ctx context.Context, queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, libraryID string) (derivativePolicyScope, error) {
	var scope derivativePolicyScope
	err := queryer.QueryRow(ctx, `
		SELECT binding.binding_id::text, binding.generation, binding.policy_id::text,
			policy.version, binding.policy_definition_digest
		FROM carlina.library_derivative_policy_executable_current AS binding
		JOIN carlina.derivative_policies AS policy
		  ON policy.policy_id=binding.policy_id
		 AND policy.definition_digest=binding.policy_definition_digest
		WHERE binding.library_id = $1::uuid
	`, libraryID).Scan(&scope.BindingID, &scope.Generation, &scope.PolicyID, &scope.PolicyVersion, &scope.DefinitionDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return derivativePolicyScope{}, ErrDerivativeTargetStale
	}
	if err != nil {
		return derivativePolicyScope{}, fmt.Errorf("load executable derivative policy scope: %w", err)
	}
	if !uuidPattern.MatchString(scope.BindingID) || scope.Generation < 1 ||
		!uuidPattern.MatchString(scope.PolicyID) || !digestPattern.MatchString(scope.DefinitionDigest) {
		return derivativePolicyScope{}, ErrConfigurationConflict
	}
	return scope, nil
}

// requireExecutableDerivativePolicyScope takes the same installation-first,
// library-second, policy-head lock path as activation and publication.  The
// database function repeats the exact executable-view check after acquiring
// those locks, so a dependency cannot schedule against a stale repeatable-read
// snapshot of the library head.
func requireExecutableDerivativePolicyScope(ctx context.Context, transaction pgx.Tx,
	libraryID string, scope derivativePolicyScope,
) error {
	if !uuidPattern.MatchString(libraryID) || !uuidPattern.MatchString(scope.BindingID) ||
		scope.Generation < 1 || !uuidPattern.MatchString(scope.PolicyID) ||
		(scope.PolicyVersion != derivativepolicy.V2Version && scope.PolicyVersion != derivativepolicy.Version) ||
		!digestPattern.MatchString(scope.DefinitionDigest) {
		return ErrConfigurationConflict
	}
	if _, err := transaction.Exec(ctx, `
		SELECT carlina.require_executable_derivative_policy_binding(
			$1::uuid, $2::uuid, $3, $4::uuid, $5
		)
	`, libraryID, scope.BindingID, scope.Generation, scope.PolicyID, scope.DefinitionDigest); err != nil {
		var postgresError *pgconn.PgError
		if errors.As(err, &postgresError) && postgresError.Code == "23514" {
			return ErrDerivativeTargetStale
		}
		return fmt.Errorf("require executable derivative policy scope: %w", err)
	}
	return nil
}

type derivativeVariant struct {
	ID                string
	Priority          int16
	RecipeKey         string
	FormatKey         string
	ServiceLevel      string
	Ordinal           int16
	GeneratorContract string
}

// DerivativeDependencyRequest identifies the exact policy variant an
// embedding space requires for one revision. The immutable binding tuple is
// pinned so a later library-policy or media-runtime change cannot silently
// alter model preprocessing or revive an earlier derivative attempt.
type DerivativeDependencyRequest struct {
	RevisionID              string
	AssetID                 string
	LibraryID               string
	PolicyID                string
	PolicyBindingID         string
	PolicyBindingGeneration int64
	PolicyDefinitionDigest  string
	RecipeKey               string
	FormatKey               string
}

// DerivativeTarget binds a claimed durable job to one immutable revision,
// policy variant, source object, destination store, and focal-point revision.
type DerivativeTarget struct {
	JobID               string
	DerivativeID        string
	RevisionID          string
	AssetID             string
	LibraryID           string
	VariantID           string
	Generation          int
	SourceFocalRevision int64
	SourceBackendKey    string
	SourceObjectKey     string
	SourceSHA256        string
	SourceBytes         int64
	SourceWidth         int
	SourceHeight        int
	// SourceFormat is the closed normalized source format. The persisted
	// filename and media type never cross the catalog/worker boundary.
	SourceFormat            imageformat.Format
	DestinationBackendKey   string
	Recipe                  media.DerivativeRecipe
	Format                  media.DerivativeFormat
	Focal                   media.FocalPoint
	GeneratorContract       string
	PolicyBindingID         string
	PolicyBindingGeneration int64
}

// DerivativeArtifact contains verified facts about a committed immutable
// object. Paths and native command output never cross this boundary.
type DerivativeArtifact struct {
	BackendKey     string
	ObjectKey      string
	SHA256         string
	Bytes          int64
	MediaType      string
	Width          int
	Height         int
	Encoder        string
	EncoderVersion string
	ProfileSHA256  string
}

// LoadDerivativeTarget accepts only the exact live lease linked to an
// unfinished derivative. Policy, current revision, focal revision, source,
// and store availability are revalidated immediately before native decoding.
func (repository *Repository) LoadDerivativeTarget(ctx context.Context, lease jobs.Lease, derivativeID string) (DerivativeTarget, error) {
	if !uuidPattern.MatchString(derivativeID) || !uuidPattern.MatchString(lease.JobID) ||
		lease.WorkerID == "" || !uuidPattern.MatchString(lease.Token) {
		return DerivativeTarget{}, ErrNotFound
	}
	var target DerivativeTarget
	var effort sql.NullInt16
	var sourceFilename, sourceMediaType string
	err := repository.pool.QueryRow(ctx, `
		SELECT
			job.job_id::text, derivative.derivative_id::text,
			revision.revision_id::text, revision.asset_id::text,
			revision.library_id::text, variant.variant_id::text,
			derivative.generation, derivative.source_focal_revision,
			source_store.backend_key, source_blob.object_key,
			revision.sha256, revision.byte_length, revision.width, revision.height,
			revision.source_filename, revision.media_type,
			destination_store.backend_key,
			recipe.recipe_key, recipe.width, recipe.height, recipe.fit, recipe.allow_upscale,
			format.format_key, format.media_type, format.file_extension,
			format.quality, format.effort, format.lossless, format.progressive,
			asset.focal_x, asset.focal_y, variant.generator_contract,
			derivative.derivative_policy_binding_id::text, derivative.derivative_policy_binding_generation
		FROM carlina.derivatives AS derivative
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = derivative.revision_id
		 AND revision.asset_id = derivative.asset_id
		 AND revision.library_id = derivative.library_id
		JOIN carlina.assets AS asset
		  ON asset.asset_id = revision.asset_id
		 AND asset.library_id = revision.library_id
		JOIN carlina.blobs AS source_blob
		  ON source_blob.blob_id = revision.blob_id
		 AND source_blob.library_id = revision.library_id
		JOIN carlina.stores AS source_store ON source_store.store_id = source_blob.store_id
		JOIN carlina.libraries AS library ON library.library_id = revision.library_id
		JOIN carlina.library_derivative_policy_executable_current AS binding ON binding.library_id = library.library_id
		 AND binding.binding_id = derivative.derivative_policy_binding_id
		 AND binding.generation = derivative.derivative_policy_binding_generation
		JOIN carlina.stores AS destination_store ON destination_store.store_id = library.derivative_store_id
		JOIN carlina.derivative_variants AS variant
		  ON variant.variant_id = derivative.variant_id
		 AND variant.policy_id = binding.policy_id
		JOIN carlina.derivative_recipes AS recipe
		  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
		JOIN carlina.derivative_formats AS format
		  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
		JOIN carlina.jobs AS job ON job.job_id = derivative.job_id
		WHERE derivative.derivative_id = $1::uuid
		  AND derivative.job_id = $2::uuid
		  AND derivative.blob_id IS NULL
		  AND revision.state = 'ready'
		  AND asset.state = 'active'
		  AND asset.current_revision_id = revision.revision_id
		  AND asset.focal_revision = derivative.source_focal_revision
		  AND source_blob.state = 'available'
		  AND source_store.state IN ('active', 'read_only')
		  AND destination_store.state = 'active'
		  AND job.queue = 'media' AND job.kind = 'media.derivative'
		  AND job.state = 'running'
		  AND job.lease_owner = $3 AND job.lease_token = $4::uuid
	`, derivativeID, lease.JobID, lease.WorkerID, lease.Token).Scan(
		&target.JobID, &target.DerivativeID, &target.RevisionID, &target.AssetID,
		&target.LibraryID, &target.VariantID, &target.Generation, &target.SourceFocalRevision,
		&target.SourceBackendKey, &target.SourceObjectKey, &target.SourceSHA256,
		&target.SourceBytes, &target.SourceWidth, &target.SourceHeight,
		&sourceFilename, &sourceMediaType,
		&target.DestinationBackendKey,
		&target.Recipe.Key, &target.Recipe.Width, &target.Recipe.Height,
		&target.Recipe.Fit, &target.Recipe.AllowUpscale,
		&target.Format.Key, &target.Format.MediaType, &target.Format.Extension,
		&target.Format.Quality, &effort, &target.Format.Lossless, &target.Format.Progressive,
		&target.Focal.X, &target.Focal.Y, &target.GeneratorContract,
		&target.PolicyBindingID, &target.PolicyBindingGeneration,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		// The row may exist but be historical/unscoped or pending after a
		// policy/runtime activation. Treat that as stale rather than malformed
		// so a claimed old job terminates with the stable target-stale class.
		return DerivativeTarget{}, ErrDerivativeTargetStale
	}
	if err != nil {
		return DerivativeTarget{}, fmt.Errorf("load media derivative target: %w", err)
	}
	if effort.Valid {
		value := int(effort.Int16)
		target.Format.Effort = &value
	}
	sourceFormat, err := resolveTargetSourceFormat(sourceFilename, sourceMediaType)
	if err != nil {
		return DerivativeTarget{}, ErrNotFound
	}
	target.SourceFormat = sourceFormat
	if target.GeneratorContract != media.DerivativeGeneratorContract {
		return DerivativeTarget{}, ErrNotFound
	}
	if err := requireCurrentAssetSourceAuthority(ctx, repository.pool, target.AssetID, target.LibraryID); err != nil {
		return DerivativeTarget{}, err
	}
	return target, nil
}

type sourceAuthorityQueryRower = access.SourceAuthorityQueryRower

// These wrappers preserve catalog's established helpers and sentinel while the
// lock graph now lives in access for every transactional caller.
func requireCurrentAssetSourceAuthority(ctx context.Context, query sourceAuthorityQueryRower, assetID, libraryID string) error {
	return access.RequireCurrentAssetSourceAuthority(ctx, query, assetID, libraryID)
}

func lockDerivativeSourceBinding(ctx context.Context, transaction pgx.Tx, assetID, libraryID string) (string, error) {
	return access.LockDerivativeSourceBinding(ctx, transaction, assetID, libraryID)
}

func lockCurrentAssetSourceAuthority(ctx context.Context, transaction pgx.Tx, assetID, libraryID, bindingKind string) error {
	return access.LockCurrentAssetSourceAuthority(ctx, transaction, assetID, libraryID, bindingKind)
}

// CompleteDerivative atomically attaches one already-committed object,
// completes its fenced job, and emits a path-free availability event.
func (repository *Repository) CompleteDerivative(ctx context.Context, lease jobs.Lease, target DerivativeTarget, artifact DerivativeArtifact) (jobs.Job, error) {
	if target.JobID != lease.JobID || target.DerivativeID == "" {
		return jobs.Job{}, fmt.Errorf("media derivative target does not match the claimed job")
	}
	if err := validateDerivativeArtifact(target, artifact); err != nil {
		return jobs.Job{}, err
	}
	resultDocument, err := json.Marshal(map[string]any{
		"derivative_id": target.DerivativeID,
		"revision_id":   target.RevisionID,
		"variant_id":    target.VariantID,
		"width":         artifact.Width,
		"height":        artifact.Height,
		"media_type":    artifact.MediaType,
	})
	if err != nil {
		return jobs.Job{}, fmt.Errorf("encode media derivative result: %w", err)
	}
	eventDocument, err := json.Marshal(map[string]string{
		"asset_id": target.AssetID, "library_id": target.LibraryID,
		"revision_id": target.RevisionID, "derivative_id": target.DerivativeID,
		"variant_id": target.VariantID,
	})
	if err != nil {
		return jobs.Job{}, fmt.Errorf("encode media derivative event: %w", err)
	}

	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("begin media derivative completion: %w", err)
	}
	defer rollback(transaction)
	if err := repository.checkMediaRuntime(ctx, transaction); err != nil {
		return jobs.Job{}, err
	}
	// Serialize publication with embedding jobs deciding whether to wait for
	// this revision. This closes the event/check race even when the derivative
	// target row was created concurrently.
	if _, err := transaction.Exec(ctx, `
		SELECT pg_advisory_xact_lock(hashtextextended('carlina.embedding-input:' || $1, 0))
	`, target.RevisionID); err != nil {
		return jobs.Job{}, fmt.Errorf("lock derivative dependency publication: %w", err)
	}
	bindingKind, err := lockDerivativeSourceBinding(ctx, transaction, target.AssetID, target.LibraryID)
	if err != nil {
		return jobs.Job{}, err
	}

	// Lock every mutable catalog row that decides whether these bytes may still
	// become current. In particular, a focal-point or current-revision change
	// must not race a long encode and publish a stale cover image.
	var destinationStoreID string
	if err := transaction.QueryRow(ctx, `
		SELECT store.store_id::text
		FROM carlina.derivatives AS derivative
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = derivative.revision_id
		 AND revision.asset_id = derivative.asset_id
		 AND revision.library_id = derivative.library_id
		JOIN carlina.assets AS asset
		  ON asset.asset_id = derivative.asset_id
		 AND asset.library_id = derivative.library_id
		JOIN carlina.libraries AS library ON library.library_id = derivative.library_id
		JOIN carlina.library_derivative_policy_executable_current AS binding ON binding.library_id = library.library_id
		 AND binding.binding_id = derivative.derivative_policy_binding_id
		 AND binding.generation = derivative.derivative_policy_binding_generation
		JOIN carlina.derivative_variants AS variant
		  ON variant.variant_id = derivative.variant_id
		 AND variant.policy_id = binding.policy_id
		JOIN carlina.stores AS store ON store.store_id = library.derivative_store_id
		WHERE derivative.derivative_id = $1::uuid
		  AND derivative.job_id = $2::uuid
		  AND derivative.revision_id = $3::uuid
		  AND derivative.variant_id = $4::uuid
		  AND derivative.generation = $5
		  AND derivative.source_focal_revision = $6
		  AND derivative.derivative_policy_binding_id = $8::uuid
		  AND derivative.derivative_policy_binding_generation = $9
		  AND derivative.blob_id IS NULL
		  AND revision.state = 'ready'
		  AND asset.state = 'active'
		  AND asset.current_revision_id = revision.revision_id
		  AND asset.focal_revision = derivative.source_focal_revision
		  AND store.backend_key = $7 AND store.state = 'active'
		FOR UPDATE OF derivative
		FOR SHARE OF revision, asset, library, store
	`, target.DerivativeID, lease.JobID, target.RevisionID, target.VariantID,
		target.Generation, target.SourceFocalRevision, artifact.BackendKey,
		target.PolicyBindingID, target.PolicyBindingGeneration).Scan(&destinationStoreID); errors.Is(err, pgx.ErrNoRows) {
		return jobs.Job{}, ErrDerivativeTargetStale
	} else if err != nil {
		return jobs.Job{}, fmt.Errorf("validate media derivative store: %w", err)
	}
	// A derivative object may have been committed while native processing was
	// underway. Recheck authority inside the publication transaction before a
	// blob row, derivative attachment, job success, or availability event can
	// become visible.
	if err := lockCurrentAssetSourceAuthority(ctx, transaction, target.AssetID, target.LibraryID, bindingKind); err != nil {
		return jobs.Job{}, err
	}
	if err := requireCurrentAssetSourceAuthority(ctx, transaction, target.AssetID, target.LibraryID); err != nil {
		return jobs.Job{}, err
	}
	blobID, err := ensureDerivativeBlob(ctx, transaction, target.LibraryID, destinationStoreID, artifact)
	if err != nil {
		return jobs.Job{}, err
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.derivatives
		SET blob_id = $5::uuid, output_width = $6, output_height = $7,
			encoder = $8, encoder_version = $9, color_profile_sha256 = $10,
			completed_at = clock_timestamp()
		WHERE derivative_id = $1::uuid AND revision_id = $2::uuid
		  AND variant_id = $3::uuid AND job_id = $4::uuid
		  AND generation = $11 AND source_focal_revision = $12
		  AND blob_id IS NULL
		  AND derivative_policy_binding_id = $13::uuid
		  AND derivative_policy_binding_generation = $14
	`, target.DerivativeID, target.RevisionID, target.VariantID, lease.JobID,
		blobID, artifact.Width, artifact.Height, artifact.Encoder,
		artifact.EncoderVersion, artifact.ProfileSHA256,
		target.Generation, target.SourceFocalRevision, target.PolicyBindingID, target.PolicyBindingGeneration)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("publish media derivative artifact: %w", err)
	}
	if command.RowsAffected() != 1 {
		return jobs.Job{}, fmt.Errorf("publish media derivative artifact: expected one unfinished derivative, updated %d", command.RowsAffected())
	}
	// Embedding runs predate binding generations and cannot prove that this
	// output belongs to their exact policy/runtime scope. Do not wake them;
	// a later embedding-specific migration must carry that authority.
	job, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{
		Result: resultDocument,
		Events: []jobs.NewEvent{{
			Topic: "derivative.ready", AggregateType: "derivative", AggregateID: target.DerivativeID,
			Payload: eventDocument, IdempotencyKey: "media.derivative:" + lease.JobID,
		}},
	})
	if err != nil {
		return jobs.Job{}, err
	}
	if err := derivativepublication.Notify(ctx, transaction); err != nil {
		return jobs.Job{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return jobs.Job{}, fmt.Errorf("commit media derivative completion: %w", err)
	}
	return job, nil
}

// FailDerivative fences a classified generation failure. Artifact state is
// derived from its durable job until a successful blob is attached.
func (repository *Repository) FailDerivative(ctx context.Context, lease jobs.Lease, failure jobs.Failure) (jobs.Job, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("begin media derivative failure: %w", err)
	}
	defer rollback(transaction)
	job, err := repository.jobs.FailTx(ctx, transaction, lease, failure)
	if err != nil {
		return jobs.Job{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return jobs.Job{}, fmt.Errorf("commit media derivative failure: %w", err)
	}
	return job, nil
}

func (repository *Repository) enqueueAutomaticDerivatives(ctx context.Context, transaction pgx.Tx, target InspectionTarget) error {
	if err := requireCurrentAssetSourceAuthority(ctx, transaction, target.AssetID, target.LibraryID); err != nil {
		if errors.Is(err, ErrSourceAuthorityLost) {
			return nil
		}
		return fmt.Errorf("check automatic derivative source authority: %w", err)
	}
	// V3 deliberately publishes no import-time ordinary derivative work.
	// Visible requests retain the normal executable-binding path; speculative
	// policy-controlled pre-generation is a later explicit controller.
	var activePolicyVersion int
	err := transaction.QueryRow(ctx, `SELECT policy.version
		FROM carlina.library_derivative_policy_executable_current AS binding
		JOIN carlina.derivative_policies AS policy ON policy.policy_id=binding.policy_id AND policy.definition_digest=binding.policy_definition_digest
		WHERE binding.library_id=$1::uuid`, target.LibraryID).Scan(&activePolicyVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load automatic derivative policy version: %w", err)
	}
	if activePolicyVersion == derivativepolicy.Version {
		return nil
	}
	scope, policy, hasTypedPolicy, err := loadAutomaticDerivativePolicy(ctx, transaction, target.LibraryID)
	if err != nil {
		return err
	}
	// Schema 54 makes a typed activation pinned to the active runtime the sole
	// scheduling authority. Inspections still publish their own facts when a
	// library is pending or legacy, but they fan out no derivative work.
	if !hasTypedPolicy {
		return nil
	}

	source, err := automaticDerivativeSourceFacts(target)
	if err != nil {
		return err
	}
	plan, err := derivativepolicy.Automatic(source, policy)
	if err != nil {
		return fmt.Errorf("plan automatic derivatives: %w", err)
	}
	policyVariants, err := loadAutomaticV2Variants(ctx, transaction, scope.PolicyID)
	if err != nil {
		return err
	}
	variants, err := automaticV2ScheduledVariants(plan, policyVariants)
	if err != nil {
		return err
	}
	_, err = repository.scheduleAutomaticDerivativeOperation(ctx, transaction, target, scope, variants)
	return err
}

// enqueueLegacyAutomaticDerivatives preserves the released v1 scheduler, its
// selection query, and its stored priorities byte-for-behavior. Policy v2 is
// an opt-in sidecar and must never reinterpret an installed v1 root.
//
//lint:ignore U1000 Deliberately retained only as historical scheduler reference; schema 54 never calls it.
func (repository *Repository) enqueueLegacyAutomaticDerivatives(ctx context.Context, transaction pgx.Tx, target InspectionTarget) error {
	scope, err := loadExecutableDerivativePolicyScope(ctx, transaction, target.LibraryID)
	if errors.Is(err, ErrDerivativeTargetStale) {
		return nil
	}
	if err != nil {
		return err
	}
	rows, err := transaction.Query(ctx, `
		SELECT variant.variant_id::text, variant.priority
		FROM carlina.libraries AS library
		JOIN carlina.library_derivative_policy_current AS binding ON binding.library_id = library.library_id
		JOIN carlina.derivative_variants AS variant
		  ON variant.policy_id = binding.policy_id
		WHERE library.library_id = $1::uuid
		  AND library.derivative_store_id IS NOT NULL
		  AND variant.generation_mode IN ('eager', 'background')
		ORDER BY variant.priority DESC, variant.variant_id
	`, target.LibraryID)
	if err != nil {
		return fmt.Errorf("list automatic derivative variants: %w", err)
	}
	variants := make([]derivativeVariant, 0, 12)
	for rows.Next() {
		var variant derivativeVariant
		if err := rows.Scan(&variant.ID, &variant.Priority); err != nil {
			rows.Close()
			return fmt.Errorf("scan automatic derivative variant: %w", err)
		}
		variants = append(variants, variant)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate automatic derivative variants: %w", err)
	}
	rows.Close()
	return repository.scheduleAutomaticDerivativeVariants(ctx, transaction, target, scope, variants)
}

//lint:ignore U1000 Deliberately retained only as historical scheduler reference; schema 54 never calls it.
func (repository *Repository) scheduleAutomaticDerivativeVariants(ctx context.Context, transaction pgx.Tx, target InspectionTarget, scope derivativePolicyScope, variants []derivativeVariant) error {
	if len(variants) == 0 {
		return nil
	}
	var focalRevision int64
	if err := transaction.QueryRow(ctx, `
			SELECT focal_revision FROM carlina.assets
			WHERE asset_id = $1::uuid AND library_id = $2::uuid
	`, target.AssetID, target.LibraryID).Scan(&focalRevision); err != nil {
		return fmt.Errorf("load derivative focal revision: %w", err)
	}
	revision := derivativeRevision{
		RevisionID: target.RevisionID, AssetID: target.AssetID,
		LibraryID: target.LibraryID, FocalRevision: focalRevision,
	}
	for _, variant := range variants {
		if _, _, err := scheduleDerivativeAttempt(ctx, transaction, repository.jobs, revision, variant, scope, 1); err != nil {
			return fmt.Errorf("enqueue automatic media derivative: %w", err)
		}
	}
	return nil
}

// loadAutomaticDerivativePolicy finds the active library policy while
// holding the library root stable for the scheduling transaction. An absent
// sidecar deliberately selects the released v1 path only. Any typed root must
// have its exact immutable sidecar; a missing or invalid sidecar is a
// configuration failure, never a permissive fallback.
func loadAutomaticDerivativePolicy(ctx context.Context, transaction pgx.Tx, libraryID string) (derivativePolicyScope, derivativepolicy.Policy, bool, error) {
	var definition derivativePolicyDefinitionRow
	err := transaction.QueryRow(ctx, `
		SELECT policy.policy_id::text, policy.version, policy.definition_digest,
			CASE WHEN definition_v3.policy_id IS NOT NULL THEN 3 WHEN definition_v2.policy_id IS NOT NULL THEN 2 END,
			COALESCE(definition_v3.policy_id::text, definition_v2.policy_id::text),
			COALESCE(definition_v3.selection_mode, definition_v2.selection_mode),
			COALESCE(definition_v3.preferred_format, definition_v2.preferred_format),
			COALESCE(definition_v3.catalogue_format, definition_v2.catalogue_format),
			COALESCE(definition_v3.jpeg_compatibility, definition_v2.jpeg_compatibility),
			definition_v2.prewarm_browsing, definition_v2.prewarm_full_screen,
			COALESCE(definition_v3.fallback_formats, definition_v2.fallback_formats),
			COALESCE(definition_v3.quality, definition_v2.quality),
			COALESCE(definition_v3.canonical_definition, definition_v2.canonical_definition),
			COALESCE(definition_v3.definition_digest, definition_v2.definition_digest),
			((definition_v3.policy_id IS NOT NULL)::int + (definition_v2.policy_id IS NOT NULL)::int)
		FROM carlina.libraries AS library
		JOIN carlina.library_derivative_policy_executable_current AS binding ON binding.library_id = library.library_id
		JOIN carlina.derivative_policies AS policy
		  ON policy.policy_id = binding.policy_id
		 AND policy.definition_digest = binding.policy_definition_digest
		LEFT JOIN carlina.derivative_policy_v2_definitions AS definition_v2
		  ON definition_v2.policy_id = policy.policy_id
		LEFT JOIN carlina.derivative_policy_v3_definitions AS definition_v3
		  ON definition_v3.policy_id = policy.policy_id
		WHERE library.library_id = $1::uuid
		  AND library.derivative_store_id IS NOT NULL
		FOR SHARE OF library, policy
	`, libraryID).Scan(
		&definition.PolicyID, &definition.PolicyVersion, &definition.RootDefinitionDigest, &definition.SidecarVersion,
		&definition.SidecarPolicyID, &definition.SelectionMode,
		&definition.PreferredFormat, &definition.CatalogueFormat, &definition.JPEGCompatibility, &definition.PrewarmBrowsing,
		&definition.PrewarmFullScreen, &definition.FallbackFormats, &definition.Quality, &definition.CanonicalDefinition,
		&definition.SidecarDigest, &definition.SidecarCount,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return derivativePolicyScope{}, derivativepolicy.Policy{}, false, nil
	}
	if err != nil {
		return derivativePolicyScope{}, derivativepolicy.Policy{}, false, fmt.Errorf("load automatic derivative policy: %w", err)
	}
	policy, hasTypedPolicy, err := definition.policy()
	if err != nil {
		return derivativePolicyScope{}, derivativepolicy.Policy{}, false, err
	}
	if hasTypedPolicy && !digestPattern.MatchString(definition.RootDefinitionDigest) {
		return derivativePolicyScope{}, derivativepolicy.Policy{}, false, invalidAutomaticV2Policy("definition digest is missing or malformed")
	}
	scope, err := loadExecutableDerivativePolicyScope(ctx, transaction, libraryID)
	if err != nil {
		return derivativePolicyScope{}, derivativepolicy.Policy{}, false, err
	}
	if scope.PolicyID != definition.PolicyID || scope.DefinitionDigest != definition.RootDefinitionDigest {
		return derivativePolicyScope{}, derivativepolicy.Policy{}, false, ErrDerivativeTargetStale
	}
	return scope, policy, hasTypedPolicy, nil
}

func validateAutomaticV2SidecarVersion(policyVersion int, sidecarPresent bool) error {
	if !sidecarPresent && policyVersion == 1 {
		return nil
	}
	if !sidecarPresent {
		return invalidAutomaticV2Policy("v2-or-later policy root has no sidecar")
	}
	if policyVersion != derivativepolicy.V2Version {
		return invalidAutomaticV2Policy("sidecar policy root has an unsupported version")
	}
	return nil
}

func parseAutomaticV2Policy(
	selectionMode string,
	preferredFormat string,
	catalogueFormat string,
	jpegCompatibility string,
	prewarmBrowsing bool,
	prewarmFullScreen bool,
	fallbackFormats string,
	quality string,
) (derivativepolicy.Policy, error) {
	preferred, ok := automaticV2OutputFormat(preferredFormat)
	if !ok {
		return derivativepolicy.Policy{}, invalidAutomaticV2Policy("preferred format is invalid")
	}
	catalogue, ok := automaticV2OutputFormat(catalogueFormat)
	if !ok {
		return derivativepolicy.Policy{}, invalidAutomaticV2Policy("catalogue format is invalid")
	}
	fallbacks, ok := automaticV2FallbackFormats(fallbackFormats)
	if !ok {
		return derivativepolicy.Policy{}, invalidAutomaticV2Policy("fallback formats are not canonically encoded")
	}
	policy := derivativepolicy.Policy{
		Version:                 derivativepolicy.V2Version,
		PreferredBrowsingFormat: preferred,
		CatalogueFormat:         catalogue,
		JPEGCompatibility:       derivativepolicy.JPEGCompatibility(jpegCompatibility),
		PrewarmBrowsing:         prewarmBrowsing,
		PrewarmFullScreen:       prewarmFullScreen,
		OnDemandFallbacks:       fallbacks,
		Quality:                 derivativepolicy.QualityTier(quality),
	}
	if _, err := derivativepolicy.DeriveBrowserDerivativeNegotiation(policy); err != nil {
		return derivativepolicy.Policy{}, invalidAutomaticV2Policy("fields are invalid: %v", err)
	}
	switch selectionMode {
	case "recommended":
		recommended := derivativepolicy.Policy{
			Version: derivativepolicy.V2Version, PreferredBrowsingFormat: derivativepolicy.FormatAVIF,
			CatalogueFormat: derivativepolicy.FormatJPEG, JPEGCompatibility: derivativepolicy.JPEGCatalogue,
			PrewarmBrowsing: true, OnDemandFallbacks: []derivativepolicy.OutputFormat{derivativepolicy.FormatJPEG},
			Quality: derivativepolicy.QualityBalanced,
		}
		if !sameAutomaticV2Policy(policy, recommended) {
			return derivativepolicy.Policy{}, invalidAutomaticV2Policy("recommended fields differ from the fixed safe default")
		}
	case "advanced":
		if policy.CatalogueFormat != policy.PreferredBrowsingFormat {
			return derivativepolicy.Policy{}, invalidAutomaticV2Policy("advanced catalogue format must match the preferred format")
		}
	default:
		return derivativepolicy.Policy{}, invalidAutomaticV2Policy("selection mode is invalid")
	}
	return policy, nil
}

func automaticV2OutputFormat(value string) (derivativepolicy.OutputFormat, bool) {
	switch derivativepolicy.OutputFormat(value) {
	case derivativepolicy.FormatJPEG, derivativepolicy.FormatAVIF, derivativepolicy.FormatJXL:
		return derivativepolicy.OutputFormat(value), true
	default:
		return "", false
	}
}

func automaticV2FallbackFormats(value string) ([]derivativepolicy.OutputFormat, bool) {
	switch value {
	case "":
		return nil, true
	case "jxl":
		return []derivativepolicy.OutputFormat{derivativepolicy.FormatJXL}, true
	case "avif":
		return []derivativepolicy.OutputFormat{derivativepolicy.FormatAVIF}, true
	case "jpeg":
		return []derivativepolicy.OutputFormat{derivativepolicy.FormatJPEG}, true
	case "jxl,avif":
		return []derivativepolicy.OutputFormat{derivativepolicy.FormatJXL, derivativepolicy.FormatAVIF}, true
	case "jxl,jpeg":
		return []derivativepolicy.OutputFormat{derivativepolicy.FormatJXL, derivativepolicy.FormatJPEG}, true
	case "avif,jpeg":
		return []derivativepolicy.OutputFormat{derivativepolicy.FormatAVIF, derivativepolicy.FormatJPEG}, true
	default:
		return nil, false
	}
}

func sameAutomaticV2Policy(left, right derivativepolicy.Policy) bool {
	if left.Version != right.Version || left.PreferredBrowsingFormat != right.PreferredBrowsingFormat ||
		left.CatalogueFormat != right.CatalogueFormat || left.JPEGCompatibility != right.JPEGCompatibility ||
		left.PrewarmBrowsing != right.PrewarmBrowsing || left.PrewarmFullScreen != right.PrewarmFullScreen ||
		left.Quality != right.Quality || len(left.OnDemandFallbacks) != len(right.OnDemandFallbacks) {
		return false
	}
	for index := range left.OnDemandFallbacks {
		if left.OnDemandFallbacks[index] != right.OnDemandFallbacks[index] {
			return false
		}
	}
	return true
}

func automaticDerivativeSourceFacts(target InspectionTarget) (derivativepolicy.SourceFacts, error) {
	descriptor, ok := imageformat.Describe(target.SourceFormat)
	if !ok {
		return derivativepolicy.SourceFacts{}, fmt.Errorf("automatic v2 source format is invalid")
	}
	class := derivativepolicy.ClassUnknown
	if descriptor.Raw {
		class = derivativepolicy.ClassCameraRAW
	}
	return derivativepolicy.SourceFacts{
		RevisionID:   target.RevisionID,
		Format:       target.SourceFormat,
		Bytes:        target.Bytes,
		SourceWidth:  target.SourceWidth,
		SourceHeight: target.SourceHeight,
		Width:        target.Width,
		Height:       target.Height,
		Orientation:  target.Orientation,
		Alpha:        derivativepolicy.FactUnknown,
		HDR:          derivativepolicy.FactUnknown,
		BitDepth:     0,
		Class:        class,
		ColorFamily:  derivativepolicy.ColorUnknown,
		Transfer:     derivativepolicy.TransferUnknown,
	}, nil
}

func loadAutomaticV2Variants(ctx context.Context, transaction pgx.Tx, policyID string) ([]derivativeVariant, error) {
	rows, err := transaction.Query(ctx, `
		SELECT variant.variant_id::text, recipe.recipe_key, format.format_key,
			variant.generator_contract
		FROM carlina.derivative_variants AS variant
		JOIN carlina.derivative_recipes AS recipe
		  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
		JOIN carlina.derivative_formats AS format
		  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
		WHERE variant.policy_id = $1::uuid
		ORDER BY recipe.recipe_key, format.format_key, variant.variant_id
	`, policyID)
	if err != nil {
		return nil, fmt.Errorf("list automatic v2 derivative variants: %w", err)
	}
	defer rows.Close()
	variants := make([]derivativeVariant, 0, 21)
	for rows.Next() {
		var variant derivativeVariant
		if err := rows.Scan(&variant.ID, &variant.RecipeKey, &variant.FormatKey,
			&variant.GeneratorContract); err != nil {
			return nil, fmt.Errorf("scan automatic v2 derivative variant: %w", err)
		}
		variants = append(variants, variant)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate automatic v2 derivative variants: %w", err)
	}
	return variants, nil
}

// automaticV2ScheduledVariants asserts that the immutable database definition
// has exactly its versioned closed 7-by-3 or 6-by-3 shape. Stored generation modes
// and priorities are intentionally ignored: source-aware policy decisions and
// this closed priority table are the sole automatic scheduling authority.
func automaticV2ScheduledVariants(plan derivativepolicy.Plan, variants []derivativeVariant) ([]derivativeVariant, error) {
	expectedDecisions := 21
	if plan.Version == derivativepolicy.Version {
		expectedDecisions = 18
	} else if plan.Version != derivativepolicy.V2Version {
		return nil, invalidAutomaticV2Policy("planner version is invalid")
	}
	if len(plan.Decisions) != expectedDecisions {
		return nil, invalidAutomaticV2Policy("planner shape is invalid")
	}
	if derivativepolicy.RenderContract != media.DerivativeGeneratorContract {
		return nil, invalidAutomaticV2Policy("planner render contract is unsupported by the media worker")
	}
	expected := make(map[string]derivativepolicy.Decision, len(plan.Decisions))
	for _, decision := range plan.Decisions {
		key := automaticV2VariantKey(decision.RecipeKey, string(decision.Format))
		if _, exists := expected[key]; exists || !identifierPattern.MatchString(decision.RecipeKey) ||
			!identifierPattern.MatchString(string(decision.Format)) {
			return nil, invalidAutomaticV2Policy("planner contains a duplicate or malformed variant key")
		}
		expected[key] = decision
	}
	byKey := make(map[string]derivativeVariant, len(variants))
	for _, variant := range variants {
		key := automaticV2VariantKey(variant.RecipeKey, variant.FormatKey)
		if !uuidPattern.MatchString(variant.ID) || !identifierPattern.MatchString(variant.RecipeKey) ||
			!identifierPattern.MatchString(variant.FormatKey) {
			return nil, invalidAutomaticV2Policy("stored variant key is malformed")
		}
		if variant.GeneratorContract != derivativepolicy.RenderContract {
			return nil, invalidAutomaticV2Policy("stored variant render contract is unsupported")
		}
		if _, known := expected[key]; !known {
			return nil, invalidAutomaticV2Policy("stored variant does not belong to the versioned planner shape")
		}
		if _, duplicate := byKey[key]; duplicate {
			return nil, invalidAutomaticV2Policy("stored variant key is duplicated")
		}
		byKey[key] = variant
	}
	if len(byKey) != len(expected) {
		return nil, invalidAutomaticV2Policy("stored variants do not cover the versioned planner shape")
	}
	scheduled := make([]derivativeVariant, 0, 4)
	for _, decision := range plan.Decisions {
		variant, ok := byKey[automaticV2VariantKey(decision.RecipeKey, string(decision.Format))]
		if !ok {
			return nil, invalidAutomaticV2Policy("planner decision has no stored variant")
		}
		if decision.Action != derivativepolicy.ActionGenerate {
			continue
		}
		priority, err := automaticV2JobPriority(decision.RecipeKey)
		if err != nil {
			return nil, err
		}
		if !automaticDerivativeOperationServiceLevel(string(decision.Service)) {
			return nil, invalidAutomaticV2Policy("planner automatic service level is unsupported")
		}
		variant.Priority = priority
		variant.ServiceLevel = string(decision.Service)
		variant.Ordinal = int16(len(scheduled))
		scheduled = append(scheduled, variant)
	}
	return scheduled, nil
}

func automaticV2VariantKey(recipeKey, formatKey string) string {
	return recipeKey + "\x00" + formatKey
}

func automaticV2JobPriority(recipeKey string) (int16, error) {
	switch recipeKey {
	case "catalogue":
		return 700, nil
	case "dense":
		return 600, nil
	case "micro":
		return 500, nil
	case "screen":
		return 400, nil
	case "lightbox":
		return 300, nil
	case "tile":
		return 200, nil
	case "zoom":
		return 100, nil
	default:
		return 0, invalidAutomaticV2Policy("planner recipe has no bounded job priority")
	}
}

func invalidAutomaticV2Policy(format string, arguments ...any) error {
	return fmt.Errorf("%w: invalid typed automatic derivative policy: "+format, append([]any{ErrConfigurationConflict}, arguments...)...)
}

// EnsureDerivativeDependencyTx schedules the exact input derivative required
// by a semantic run, including lazy/on-demand variants. It returns false only
// when the snapshotted asset revision is no longer current; configuration or
// storage drift is an explicit error so the build job can fail instead of
// parking every item forever.
func EnsureDerivativeDependencyTx(ctx context.Context, transaction pgx.Tx,
	jobRepository *jobs.Repository, request DerivativeDependencyRequest,
) (bool, error) {
	if transaction == nil || jobRepository == nil || !uuidPattern.MatchString(request.RevisionID) ||
		!uuidPattern.MatchString(request.AssetID) || !uuidPattern.MatchString(request.LibraryID) ||
		!uuidPattern.MatchString(request.PolicyID) || !uuidPattern.MatchString(request.PolicyBindingID) ||
		request.PolicyBindingGeneration < 1 || !digestPattern.MatchString(request.PolicyDefinitionDigest) ||
		!identifierPattern.MatchString(request.RecipeKey) || !identifierPattern.MatchString(request.FormatKey) {
		return false, fmt.Errorf("media derivative dependency is invalid")
	}

	// The binding identity is immutable, but callers still provide the policy
	// identity separately. Reject a cross-wired request as configuration rather
	// than accidentally treating a valid binding as the requested policy.
	var bindingPolicyID, bindingDigest string
	var bindingPolicyVersion int
	err := transaction.QueryRow(ctx, `
		SELECT binding.policy_id::text, binding.policy_definition_digest, policy.version
		FROM carlina.library_derivative_policy_bindings AS binding
		JOIN carlina.derivative_policies AS policy
		  ON policy.policy_id = binding.policy_id
		 AND policy.definition_digest = binding.policy_definition_digest
		WHERE binding.binding_id = $1::uuid AND binding.library_id = $2::uuid AND binding.generation = $3
	`, request.PolicyBindingID, request.LibraryID, request.PolicyBindingGeneration).
		Scan(&bindingPolicyID, &bindingDigest, &bindingPolicyVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrDerivativeTargetStale
	}
	if err != nil {
		return false, fmt.Errorf("load media derivative dependency policy binding: %w", err)
	}
	if bindingPolicyID != request.PolicyID || bindingDigest != request.PolicyDefinitionDigest {
		return false, ErrConfigurationConflict
	}

	requestedScope := derivativePolicyScope{
		BindingID:        request.PolicyBindingID,
		Generation:       request.PolicyBindingGeneration,
		PolicyID:         request.PolicyID,
		PolicyVersion:    bindingPolicyVersion,
		DefinitionDigest: request.PolicyDefinitionDigest,
	}
	currentScope, err := loadExecutableDerivativePolicyScope(ctx, transaction, request.LibraryID)
	if errors.Is(err, ErrDerivativeTargetStale) {
		return false, ErrDerivativeTargetStale
	}
	if err != nil {
		return false, err
	}
	if currentScope != requestedScope {
		return false, ErrDerivativeTargetStale
	}
	if err := requireExecutableDerivativePolicyScope(ctx, transaction, request.LibraryID, requestedScope); err != nil {
		return false, err
	}

	// Source authority has its own binding-first lock graph. Acquire it before
	// taking any revision/asset/store witness locks: source writers follow the
	// same binding -> asset order, and reversing these two steps can deadlock a
	// dependency against a concurrent source mutation.
	bindingKind, err := lockDerivativeSourceBinding(ctx, transaction, request.AssetID, request.LibraryID)
	if err != nil {
		return false, err
	}
	if err := lockCurrentAssetSourceAuthority(ctx, transaction, request.AssetID, request.LibraryID, bindingKind); err != nil {
		return false, err
	}

	var revision derivativeRevision
	var storeState string
	err = transaction.QueryRow(ctx, `
		SELECT revision.revision_id::text, revision.asset_id::text,
			revision.library_id::text, asset.focal_revision, store.state
		FROM carlina.asset_revisions AS revision
		JOIN carlina.assets AS asset
		  ON asset.asset_id = revision.asset_id AND asset.library_id = revision.library_id
		JOIN carlina.libraries AS library ON library.library_id = revision.library_id
		JOIN carlina.stores AS store ON store.store_id = library.derivative_store_id
		WHERE revision.revision_id = $1::uuid AND revision.asset_id = $2::uuid
		  AND revision.library_id = $3::uuid AND revision.state = 'ready'
		  AND asset.state = 'active' AND asset.current_revision_id = revision.revision_id
		FOR SHARE OF revision, asset, library, store
	`, request.RevisionID, request.AssetID, request.LibraryID).Scan(
		&revision.RevisionID, &revision.AssetID, &revision.LibraryID, &revision.FocalRevision,
		&storeState,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("load media derivative dependency target: %w", err)
	}
	if storeState != "active" {
		return false, ErrConfigurationConflict
	}

	// The target witness was read only after the binding-first locks above. The
	// final predicate recheck closes the gap between those locks and scheduling.
	if err := requireCurrentAssetSourceAuthority(ctx, transaction, revision.AssetID, revision.LibraryID); err != nil {
		return false, err
	}

	var variant derivativeVariant
	var policyVersion int
	err = transaction.QueryRow(ctx, `
		SELECT variant.variant_id::text, variant.priority, policy.version
		FROM carlina.derivative_variants AS variant
		JOIN carlina.derivative_policies AS policy
		  ON policy.policy_id = variant.policy_id
		JOIN carlina.derivative_recipes AS recipe
		  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
		JOIN carlina.derivative_formats AS format
		  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
		JOIN carlina.library_derivative_policy_bindings AS binding
		  ON binding.binding_id = $1::uuid AND binding.library_id = $2::uuid
		 AND binding.generation = $3 AND binding.policy_id = policy.policy_id
		 AND binding.policy_definition_digest = $4
		WHERE variant.policy_id = $5::uuid
		  AND recipe.recipe_key = $6 AND format.format_key = $7
	`, request.PolicyBindingID, request.LibraryID, request.PolicyBindingGeneration,
		request.PolicyDefinitionDigest, request.PolicyID, request.RecipeKey, request.FormatKey).
		Scan(&variant.ID, &variant.Priority, &policyVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrConfigurationConflict
	}
	if err != nil {
		return false, fmt.Errorf("load media derivative dependency variant: %w", err)
	}
	if policyVersion == derivativepolicy.Version {
		variant.Priority = derivativeDependencyPriority
	}
	if _, _, err := scheduleDerivativeAttempt(ctx, transaction, jobRepository, revision, variant, requestedScope, 0); err != nil {
		return false, fmt.Errorf("schedule media derivative dependency: %w", err)
	}
	return true, nil
}

// scheduleDerivativeAttempt serializes one exact revision/variant/generation
// identity. This makes ingestion, backfill, and browser-triggered generation
// converge on one durable job without request stampedes. Reconciliation calls
// may supersede a terminal unfinished attempt, but never duplicate a live or
// materialized attempt for the same focal-point revision.
func scheduleDerivativeAttempt(
	ctx context.Context,
	transaction pgx.Tx,
	jobRepository *jobs.Repository,
	revision derivativeRevision,
	variant derivativeVariant,
	scope derivativePolicyScope,
	generation int,
) (string, bool, error) {
	result, err := scheduleDerivativeAttemptResultWithPurpose(ctx, transaction, jobRepository, revision, variant, scope, generation, "ordinary")
	return result.DerivativeID, result.Created, err
}

// scheduleDerivativeAttemptResult is the private structured form used by the
// review desired-state domain.  Directness is deliberately derived from the
// persisted shape, never inferred from a caller's intent.
func scheduleDerivativeAttemptResult(
	ctx context.Context,
	transaction pgx.Tx,
	jobRepository *jobs.Repository,
	revision derivativeRevision,
	variant derivativeVariant,
	scope derivativePolicyScope,
	generation int,
) (derivativeAttemptResult, error) {
	return scheduleDerivativeAttemptResultWithPurpose(ctx, transaction, jobRepository, revision, variant, scope, generation, "review_desired")
}

func scheduleDerivativeAttemptResultWithPurpose(
	ctx context.Context,
	transaction pgx.Tx,
	jobRepository *jobs.Repository,
	revision derivativeRevision,
	variant derivativeVariant,
	scope derivativePolicyScope,
	generation int,
	purpose string,
) (derivativeAttemptResult, error) {
	if purpose != "ordinary" && purpose != "review_desired" {
		return derivativeAttemptResult{}, ErrConfigurationConflict
	}
	if generation < 0 || !uuidPattern.MatchString(scope.BindingID) || scope.Generation < 1 ||
		!uuidPattern.MatchString(scope.PolicyID) || !digestPattern.MatchString(scope.DefinitionDigest) {
		return derivativeAttemptResult{}, fmt.Errorf("media derivative generation must not be negative")
	}
	// Generation is globally unique for a revision/variant in the persisted
	// schema. The scope is part of idempotency and reuse, never this lock: a
	// reactivation of the same policy must allocate above historical scopes.
	if err := lockDerivativeSchedulingIdentity(ctx, transaction, revision.RevisionID, variant.ID); err != nil {
		return derivativeAttemptResult{}, err
	}
	var latestID string
	var latestFocalRevision int64
	var latestHasAvailableBlob bool
	var latestJobState string
	var latestJobID string
	var latestDirect bool
	err := transaction.QueryRow(ctx, `
		SELECT derivative.derivative_id::text, derivative.source_focal_revision,
			COALESCE(blob.state = 'available', false),
			COALESCE(job.state, operation_job.state),
			COALESCE(job.job_id, operation_job.job_id)::text,
			derivative.operation_id IS NULL
		FROM carlina.derivatives AS derivative
		LEFT JOIN carlina.blobs AS blob ON blob.blob_id = derivative.blob_id AND blob.library_id = derivative.library_id
		LEFT JOIN carlina.jobs AS job ON job.job_id = derivative.job_id
		LEFT JOIN carlina.derivative_operations AS operation ON operation.operation_id = derivative.operation_id
		LEFT JOIN carlina.jobs AS operation_job ON operation_job.job_id = operation.job_id
		WHERE derivative.revision_id = $1::uuid AND derivative.variant_id = $2::uuid
		  AND derivative.derivative_policy_binding_id = $3::uuid
		  AND derivative.derivative_policy_binding_generation = $4
		ORDER BY derivative.generation DESC
		LIMIT 1
	`, revision.RevisionID, variant.ID, scope.BindingID, scope.Generation).Scan(
		&latestID, &latestFocalRevision, &latestHasAvailableBlob, &latestJobState, &latestJobID, &latestDirect,
	)
	if err == nil {
		if latestFocalRevision == revision.FocalRevision &&
			(latestHasAvailableBlob || derivativeOperationLiveJobState(latestJobState)) {
			if !latestHasAvailableBlob && latestJobState == "queued" {
				if _, err := transaction.Exec(ctx, `
					UPDATE carlina.jobs
					SET priority = GREATEST(priority, $2), updated_at = clock_timestamp()
					WHERE job_id = $1::uuid AND state = 'queued'
				`, latestJobID, variant.Priority); err != nil {
					return derivativeAttemptResult{}, fmt.Errorf("promote queued media derivative work: %w", err)
				}
			}
			// Any ordinary scheduler that adopts a direct Review-origin attempt
			// makes it shared work.  The one-way mark prevents a concurrent Review
			// desired-set cleanup from cancelling a target it no longer exclusively
			// owns.  Operation members are intentionally excluded by the origin FK.
			if latestDirect && purpose != "review_desired" {
				if _, err := transaction.Exec(ctx, `UPDATE carlina.review_pregeneration_origins SET protected_at=COALESCE(protected_at,clock_timestamp()) WHERE derivative_id=$1::uuid`, latestID); err != nil {
					return derivativeAttemptResult{}, fmt.Errorf("protect adopted review derivative: %w", err)
				}
			}
			return derivativeAttemptResult{DerivativeID: latestID, JobID: latestJobID, Direct: latestDirect}, nil
		}
	} else if errors.Is(err, pgx.ErrNoRows) {
	} else {
		return derivativeAttemptResult{}, fmt.Errorf("read latest media derivative identity: %w", err)
	}

	var maximumGeneration int
	if err := transaction.QueryRow(ctx, `
		SELECT COALESCE(MAX(generation), 0)
		FROM carlina.derivatives
		WHERE revision_id = $1::uuid AND variant_id = $2::uuid
	`, revision.RevisionID, variant.ID).Scan(&maximumGeneration); err != nil {
		return derivativeAttemptResult{}, fmt.Errorf("read global media derivative generation: %w", err)
	}
	if maximumGeneration >= 2_147_483_647 {
		return derivativeAttemptResult{}, ErrConfigurationConflict
	}
	// Caller-supplied generations are retained only as a lower bound for the
	// original initial attempt contract. Every new scope still advances above
	// global history, including inert pre-schema54 rows.
	generation = maximumGeneration + 1

	var derivativeID string
	if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&derivativeID); err != nil {
		return derivativeAttemptResult{}, fmt.Errorf("allocate media derivative identity: %w", err)
	}
	payload, err := json.Marshal(map[string]string{"derivative_id": derivativeID})
	if err != nil {
		return derivativeAttemptResult{}, fmt.Errorf("encode media derivative job: %w", err)
	}
	job, err := jobRepository.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
		Queue: "media", Kind: "media.derivative", Payload: payload,
		Priority:       variant.Priority,
		IdempotencyKey: "media.derivative:" + revision.RevisionID + ":" + variant.ID + ":" + scope.BindingID + ":" + fmt.Sprint(scope.Generation) + ":" + fmt.Sprint(generation),
		MaxAttempts:    5,
	})
	if err != nil {
		return derivativeAttemptResult{}, err
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.derivatives (
			derivative_id, revision_id, asset_id, library_id, variant_id,
			generation, source_focal_revision, job_id, derivative_policy_binding_id,
			derivative_policy_binding_generation
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, $7, $8::uuid, $9::uuid, $10)
	`, derivativeID, revision.RevisionID, revision.AssetID, revision.LibraryID,
		variant.ID, generation, revision.FocalRevision, job.Job.ID, scope.BindingID, scope.Generation); err != nil {
		return derivativeAttemptResult{}, fmt.Errorf("create media derivative attempt: %w", err)
	}
	return derivativeAttemptResult{DerivativeID: derivativeID, JobID: job.Job.ID, Created: true, Direct: true}, nil
}

// lockDerivativeSchedulingIdentity is the single transaction lock shared by
// every path that can create, reuse, promote, protect, or orphan-cancel one
// revision/variant attempt.  Keeping this lock in one helper is important:
// an orphan cleanup that uses a different lock can still race a scheduler
// between its final inspection and cancellation request.
func lockDerivativeSchedulingIdentity(ctx context.Context, transaction pgx.Tx, revisionID, variantID string) error {
	if !uuidPattern.MatchString(revisionID) || !uuidPattern.MatchString(variantID) {
		return ErrConfigurationConflict
	}
	lockKey := revisionID + ":" + variantID
	if _, err := transaction.Exec(ctx, `
		SELECT pg_advisory_xact_lock(hashtextextended($1, $2))
	`, lockKey, derivativeSchedulingSeed); err != nil {
		return fmt.Errorf("lock media derivative identity: %w", err)
	}
	return nil
}

// ensureDerivativeBlob is publication-only: callers must have durably committed
// the validated native artifact and fenced current authority before calling it.
func ensureDerivativeBlob(ctx context.Context, transaction pgx.Tx, libraryID, storeID string, artifact DerivativeArtifact) (string, error) {
	var blobID string
	err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.blobs (
			library_id, store_id, purpose, object_key, sha256, byte_length, media_type
		)
		VALUES ($1::uuid, $2::uuid, 'derivative', $3, $4, $5, $6)
		ON CONFLICT (library_id, store_id, purpose, sha256) DO NOTHING
		RETURNING blob_id::text
	`, libraryID, storeID, artifact.ObjectKey, artifact.SHA256,
		artifact.Bytes, artifact.MediaType).Scan(&blobID)
	if err == nil {
		return blobID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("create derivative blob record: %w", err)
	}
	var objectKey, digest, mediaType, state string
	var bytes int64
	if err := transaction.QueryRow(ctx, `
		SELECT blob_id::text, object_key, sha256, byte_length, media_type, state
		FROM carlina.blobs
		WHERE library_id = $1::uuid AND store_id = $2::uuid
		  AND purpose = 'derivative' AND sha256 = $3
		FOR UPDATE
	`, libraryID, storeID, artifact.SHA256).Scan(
		&blobID, &objectKey, &digest, &bytes, &mediaType, &state,
	); err != nil {
		return "", fmt.Errorf("read existing derivative blob record: %w", err)
	}
	if objectKey != artifact.ObjectKey || digest != artifact.SHA256 || bytes != artifact.Bytes ||
		mediaType != artifact.MediaType || (state != "available" && state != "orphaned") {
		return "", ErrConfigurationConflict
	}
	if state == "orphaned" {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.blobs
			SET state = 'available', verified_at = clock_timestamp()
			WHERE blob_id = $1::uuid AND purpose = 'derivative' AND state = 'orphaned'
		`, blobID); err != nil {
			return "", fmt.Errorf("restore committed derivative blob availability: %w", err)
		}
	}
	return blobID, nil
}

func validateDerivativeArtifact(target DerivativeTarget, artifact DerivativeArtifact) error {
	artifact.BackendKey = strings.TrimSpace(artifact.BackendKey)
	artifact.ObjectKey = strings.TrimSpace(artifact.ObjectKey)
	artifact.SHA256 = strings.ToLower(strings.TrimSpace(artifact.SHA256))
	artifact.MediaType = strings.TrimSpace(artifact.MediaType)
	artifact.Encoder = strings.TrimSpace(artifact.Encoder)
	artifact.EncoderVersion = strings.TrimSpace(artifact.EncoderVersion)
	artifact.ProfileSHA256 = strings.ToLower(strings.TrimSpace(artifact.ProfileSHA256))
	if artifact.BackendKey != target.DestinationBackendKey ||
		artifact.MediaType != target.Format.MediaType || artifact.Bytes < 1 ||
		!digestPattern.MatchString(artifact.SHA256) || !digestPattern.MatchString(artifact.ProfileSHA256) ||
		!identifierPattern.MatchString(artifact.Encoder) || artifact.EncoderVersion == "" || len(artifact.EncoderVersion) > 200 ||
		artifact.Width < 1 || artifact.Height < 1 ||
		artifact.Width > target.Recipe.Width || artifact.Height > target.Recipe.Height ||
		(!target.Recipe.AllowUpscale && (artifact.Width > target.SourceWidth || artifact.Height > target.SourceHeight)) {
		return fmt.Errorf("media derivative artifact facts are invalid")
	}
	for _, character := range artifact.EncoderVersion {
		if character < 0x20 || character == 0x7f {
			return fmt.Errorf("media derivative artifact facts are invalid")
		}
	}
	expectedKey, err := storage.DerivativeObjectKey(target.LibraryID, target.Format.Key,
		target.Format.Extension, artifact.SHA256)
	if err != nil || artifact.ObjectKey != expectedKey {
		return fmt.Errorf("media derivative object key is not canonical")
	}
	return nil
}
