package catalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepublication"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
)

const (
	derivativeOperationMiB int64 = 1 << 20
)

// DerivativeOperationTarget is the closed shared input for one claimed typed
// automatic operation. Native work is deliberately outside database
// transactions; every Item is durably published before the next render.
type DerivativeOperationTarget struct {
	JobID                   string
	OperationID             string
	RevisionID              string
	AssetID                 string
	LibraryID               string
	PolicyID                string
	PolicyVersion           int
	DefinitionDigest        string
	PolicyBindingID         string
	PolicyBindingGeneration int64
	SourceFocalRevision     int64
	SourceBackendKey        string
	SourceObjectKey         string
	SourceSHA256            string
	SourceBytes             int64
	SourceWidth             int
	SourceHeight            int
	SourceFormat            imageformat.Format
	DestinationBackendKey   string
	Focal                   media.FocalPoint
	MemoryEstimateBytes     int64
	TotalTargets            int
	CompletedTargets        int
	Items                   []DerivativeOperationItem
}

// DerivativeOperationItem is one ordered unfinished member of a typed
// operation. The operation target supplies the shared source and focal facts.
type DerivativeOperationItem struct {
	DerivativeID      string
	VariantID         string
	Generation        int
	Ordinal           int
	ServiceLevel      string
	Recipe            media.DerivativeRecipe
	Format            media.DerivativeFormat
	GeneratorContract string
}

type derivativeOperationPlanEntry struct {
	VariantID    string `json:"variant_id"`
	RecipeKey    string `json:"recipe_key"`
	FormatKey    string `json:"format_key"`
	ServiceLevel string `json:"service_level"`
	Priority     int16  `json:"priority"`
}

type derivativeOperationState struct {
	OperationID         string
	Generation          int
	JobID               string
	JobState            string
	SourceFocalRevision int64
	SourceBlobID        string
	SourceSHA256        string
	DefinitionDigest    string
	RenderContract      string
	TargetCount         int
	MemberCount         int
	CompletedCount      int
	AvailableCount      int
}

type derivativeOperationExistingAttempt struct {
	DerivativeID        string
	JobID               string
	Direct              bool
	Generation          int
	SourceFocalRevision int64
	HasAvailableBlob    bool
	JobState            sql.NullString
}

// canonicalDerivativeOperationDigest hashes the exact automatic target set in
// planner publication order. JSON is intentionally a typed slice (not a map)
// so member ordering and field names are stable persistence input.
func canonicalDerivativeOperationDigest(variants []derivativeVariant) (string, error) {
	if len(variants) < 1 || len(variants) > 21 {
		return "", invalidAutomaticV2Policy("planned target count is out of range")
	}
	entries := make([]derivativeOperationPlanEntry, 0, len(variants))
	seen := make(map[string]struct{}, len(variants))
	for _, variant := range variants {
		if !uuidPattern.MatchString(variant.ID) || !identifierPattern.MatchString(variant.RecipeKey) ||
			!identifierPattern.MatchString(variant.FormatKey) || !automaticDerivativeOperationServiceLevel(variant.ServiceLevel) {
			return "", invalidAutomaticV2Policy("planned target has invalid identity")
		}
		key := automaticV2VariantKey(variant.RecipeKey, variant.FormatKey)
		if _, exists := seen[key]; exists {
			return "", invalidAutomaticV2Policy("planned target is duplicated")
		}
		seen[key] = struct{}{}
		entries = append(entries, derivativeOperationPlanEntry{
			VariantID: variant.ID, RecipeKey: variant.RecipeKey, FormatKey: variant.FormatKey,
			ServiceLevel: variant.ServiceLevel, Priority: variant.Priority,
		})
	}
	canonical, err := json.Marshal(entries)
	if err != nil {
		return "", fmt.Errorf("encode automatic derivative operation target set: %w", err)
	}
	digest := sha256.Sum256(canonical)
	return hex.EncodeToString(digest[:]), nil
}

// derivativeOperationMemoryEstimate bounds the native decode hint to the
// corrected inspected pixel area. It checks multiplication before capping so
// corrupted catalog dimensions can never wrap into an under-sized hint.
func derivativeOperationMemoryEstimate(width, height int) (int64, int, error) {
	estimate, err := media.EstimateDerivativeDecodeMemory(width, height)
	if err != nil {
		return 0, 0, invalidAutomaticV2Policy("corrected source memory estimate is invalid")
	}
	mib := (estimate + derivativeOperationMiB - 1) / derivativeOperationMiB
	if mib < 512 || mib > 2560 {
		return 0, 0, invalidAutomaticV2Policy("corrected source memory estimate is out of range")
	}
	return estimate, int(mib), nil
}

func automaticDerivativeOperationServiceLevel(value string) bool {
	switch value {
	case "immediate_catalogue", "browsing", "rich_background":
		return true
	default:
		return false
	}
}

// scheduleAutomaticDerivativeOperation creates at most one parent job for an
// exact versioned plan. It first locks the full target set, then each variant in
// planner order, so competing automatic and exact schedulers cannot fan out
// duplicate work or deadlock on a different subset order.
//
// An empty result is intentional: all planned variants were attributable only
// to older member attempts, so callers must not claim a causal operation.
type derivativeOperationScheduleResult struct {
	OperationID string
	Created     bool
}

func (repository *Repository) scheduleAutomaticDerivativeOperation(
	ctx context.Context,
	transaction pgx.Tx,
	target InspectionTarget,
	scope derivativePolicyScope,
	variants []derivativeVariant,
) (derivativeOperationScheduleResult, error) {
	planDigest, err := canonicalDerivativeOperationDigest(variants)
	if err != nil {
		return derivativeOperationScheduleResult{}, err
	}
	if !uuidPattern.MatchString(scope.PolicyID) || !digestPattern.MatchString(scope.DefinitionDigest) ||
		!uuidPattern.MatchString(scope.BindingID) || scope.Generation < 1 ||
		(scope.PolicyVersion != 2 && scope.PolicyVersion != 3) {
		return derivativeOperationScheduleResult{}, invalidAutomaticV2Policy("operation policy identity is invalid")
	}
	if _, err := transaction.Exec(ctx, `
		SELECT pg_advisory_xact_lock(hashtextextended($1, $2))
	`, "media.derivative_operation:"+target.RevisionID+":"+planDigest, derivativeSchedulingSeed); err != nil {
		return derivativeOperationScheduleResult{}, fmt.Errorf("lock automatic derivative operation target set: %w", err)
	}
	for _, variant := range variants {
		if _, err := transaction.Exec(ctx, `
			SELECT pg_advisory_xact_lock(hashtextextended($1, $2))
		`, target.RevisionID+":"+variant.ID, derivativeSchedulingSeed); err != nil {
			return derivativeOperationScheduleResult{}, fmt.Errorf("lock automatic derivative operation variant: %w", err)
		}
	}

	var revision derivativeRevision
	var sourceBlobID, sourceSHA256, renderContract string
	err = transaction.QueryRow(ctx, `
		SELECT revision.revision_id::text, revision.asset_id::text,
			revision.library_id::text, asset.focal_revision,
			revision.blob_id::text, revision.sha256,
			CASE policy.version
			  WHEN 2 THEN (SELECT definition.definition ->> 'render_contract' FROM carlina.derivative_policy_v2_definitions definition WHERE definition.policy_id=policy.policy_id AND definition.definition_digest=policy.definition_digest)
			  WHEN 3 THEN (SELECT definition.definition ->> 'render_contract' FROM carlina.derivative_policy_v3_definitions definition WHERE definition.policy_id=policy.policy_id AND definition.definition_digest=policy.definition_digest)
			END
		FROM carlina.asset_revisions AS revision
		JOIN carlina.assets AS asset
		  ON asset.asset_id = revision.asset_id AND asset.library_id = revision.library_id
		JOIN carlina.libraries AS library ON library.library_id = revision.library_id
		JOIN carlina.library_derivative_policy_executable_current AS binding ON binding.library_id = library.library_id
		JOIN carlina.derivative_policies AS policy
		  ON policy.policy_id = binding.policy_id
		 AND policy.definition_digest = binding.policy_definition_digest
		WHERE revision.revision_id = $1::uuid AND revision.asset_id = $2::uuid
		  AND revision.library_id = $3::uuid AND revision.state = 'ready'
		  AND asset.state = 'active' AND asset.current_revision_id = revision.revision_id
		  AND policy.policy_id = $4::uuid AND policy.version = $8
		  AND policy.definition_digest = $5
		  AND ((policy.version=2 AND EXISTS (SELECT 1 FROM carlina.derivative_policy_v2_definitions definition WHERE definition.policy_id=policy.policy_id AND definition.definition_digest=policy.definition_digest))
		    OR (policy.version=3 AND EXISTS (SELECT 1 FROM carlina.derivative_policy_v3_definitions definition WHERE definition.policy_id=policy.policy_id AND definition.definition_digest=policy.definition_digest)))
		  AND binding.binding_id = $6::uuid AND binding.generation = $7
		FOR SHARE OF revision, asset, library, policy
	`, target.RevisionID, target.AssetID, target.LibraryID, scope.PolicyID, scope.DefinitionDigest, scope.BindingID, scope.Generation, scope.PolicyVersion).Scan(
		&revision.RevisionID, &revision.AssetID, &revision.LibraryID, &revision.FocalRevision,
		&sourceBlobID, &sourceSHA256, &renderContract,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return derivativeOperationScheduleResult{}, ErrDerivativeTargetStale
	}
	if err != nil {
		return derivativeOperationScheduleResult{}, fmt.Errorf("load automatic derivative operation target: %w", err)
	}
	if sourceBlobID != target.BlobID || sourceSHA256 != target.SHA256 || renderContract != media.DerivativeGeneratorContract {
		return derivativeOperationScheduleResult{}, ErrConfigurationConflict
	}
	if err := requireCurrentAssetSourceAuthority(ctx, transaction, revision.AssetID, revision.LibraryID); err != nil {
		return derivativeOperationScheduleResult{}, err
	}
	_, memoryMiB, err := derivativeOperationMemoryEstimate(target.Width, target.Height)
	if err != nil {
		return derivativeOperationScheduleResult{}, err
	}

	latest, found, err := loadLatestDerivativeOperation(ctx, transaction, revision.RevisionID, scope, planDigest, true)
	if err != nil {
		return derivativeOperationScheduleResult{}, err
	}
	reusableOperationID := ""
	if found {
		if latest.DefinitionDigest != scope.DefinitionDigest || latest.RenderContract != renderContract {
			return derivativeOperationScheduleResult{}, ErrConfigurationConflict
		}
		if latest.SourceFocalRevision == revision.FocalRevision && latest.SourceBlobID == sourceBlobID && latest.SourceSHA256 == sourceSHA256 {
			switch latest.JobState {
			case string(jobs.StateQueued), string(jobs.StateRunning), string(jobs.StateWaiting):
				if latest.MemberCount != latest.TargetCount {
					return derivativeOperationScheduleResult{}, ErrConfigurationConflict
				}
				return derivativeOperationScheduleResult{OperationID: latest.OperationID}, nil
			case string(jobs.StateSucceeded):
				if latest.MemberCount != latest.TargetCount || latest.CompletedCount != latest.TargetCount {
					return derivativeOperationScheduleResult{}, ErrConfigurationConflict
				}
				if latest.AvailableCount == latest.TargetCount {
					reusableOperationID = latest.OperationID
					if latest.TargetCount == len(variants) {
						return derivativeOperationScheduleResult{OperationID: latest.OperationID}, nil
					}
				}
				// Keep the completed attempt immutable. Missing available outputs
				// get new members below under the full requested plan identity.
				// A succeeded subset must also recheck its older reused siblings.
			case string(jobs.StateCancelled), string(jobs.StateDead):
				// A terminal operation is superseded below only for still-missing
				// targets. A full-ready rerun intentionally creates no new job.
			default:
				return derivativeOperationScheduleResult{}, ErrConfigurationConflict
			}
		}
	}

	existing, memberMaximumGeneration, err := loadAutomaticDerivativeAttempts(ctx, transaction, revision, scope, variants)
	if err != nil {
		return derivativeOperationScheduleResult{}, err
	}
	missing := make([]derivativeVariant, 0, len(variants))
	for _, variant := range variants {
		attempt, present := existing[variant.ID]
		if present && attempt.SourceFocalRevision == revision.FocalRevision &&
			(attempt.HasAvailableBlob || (attempt.JobState.Valid && derivativeOperationLiveJobState(attempt.JobState.String))) {
			if attempt.Direct && attempt.JobState.Valid && attempt.JobState.String == string(jobs.StateQueued) {
				if _, err := transaction.Exec(ctx, `UPDATE carlina.review_pregeneration_origins SET protected_at=COALESCE(protected_at,clock_timestamp()) WHERE derivative_id=$1::uuid AND job_id=$2::uuid`, attempt.DerivativeID, attempt.JobID); err != nil {
					return derivativeOperationScheduleResult{}, fmt.Errorf("protect automatic reuse of review derivative: %w", err)
				}
			}
			continue
		}
		missing = append(missing, variant)
	}
	if len(missing) == 0 {
		return derivativeOperationScheduleResult{OperationID: reusableOperationID}, nil
	}

	operationMaximumGeneration, err := loadMaximumDerivativeOperationGeneration(ctx, transaction, revision.RevisionID, scope.PolicyID, planDigest)
	if err != nil {
		return derivativeOperationScheduleResult{}, err
	}
	maximumGeneration := memberMaximumGeneration
	if operationMaximumGeneration > maximumGeneration {
		maximumGeneration = operationMaximumGeneration
	}
	generation := maximumGeneration + 1
	if found && (latest.JobState == string(jobs.StateCancelled) || latest.JobState == string(jobs.StateDead)) && generation <= latest.Generation {
		generation = latest.Generation + 1
	}
	if generation < 1 {
		generation = 1
	}
	if generation > 2_147_483_647 {
		return derivativeOperationScheduleResult{}, ErrConfigurationConflict
	}

	var operationID string
	if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&operationID); err != nil {
		return derivativeOperationScheduleResult{}, fmt.Errorf("allocate automatic derivative operation identity: %w", err)
	}
	payload, err := json.Marshal(map[string]string{"operation_id": operationID})
	if err != nil {
		return derivativeOperationScheduleResult{}, fmt.Errorf("encode automatic derivative operation job: %w", err)
	}
	priority := missing[0].Priority
	for _, variant := range missing[1:] {
		if variant.Priority > priority {
			priority = variant.Priority
		}
	}
	job, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
		Queue: "media", Kind: "media.derivative_operation", Payload: payload,
		Priority: priority, MaxAttempts: 5,
		IdempotencyKey: "media.derivative_operation:" + revision.RevisionID + ":" + scope.BindingID + ":" + fmt.Sprint(scope.Generation) + ":" + planDigest + ":" + fmt.Sprint(generation),
	})
	if err != nil {
		return derivativeOperationScheduleResult{}, fmt.Errorf("enqueue automatic derivative operation: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.derivative_operations (
			operation_id, revision_id, asset_id, library_id, policy_id, policy_version,
			policy_definition_digest, plan_digest, render_contract, source_focal_revision,
			source_blob_id, source_sha256, generation, memory_mib, target_count, job_id,
			derivative_policy_binding_id, derivative_policy_binding_generation
		)
		VALUES (
			$1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6,
			$7, $8, $9, $10, $11::uuid, $12, $13, $14, $15, $16::uuid, $17::uuid, $18
		)
	`, operationID, revision.RevisionID, revision.AssetID, revision.LibraryID, scope.PolicyID,
		scope.PolicyVersion, scope.DefinitionDigest, planDigest, renderContract, revision.FocalRevision, sourceBlobID,
		sourceSHA256, generation, memoryMiB, len(missing), job.Job.ID, scope.BindingID, scope.Generation); err != nil {
		return derivativeOperationScheduleResult{}, fmt.Errorf("create automatic derivative operation: %w", err)
	}
	for _, variant := range missing {
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.derivatives (
				revision_id, asset_id, library_id, variant_id, generation,
				source_focal_revision, operation_id, ordinal, service_level,
				derivative_policy_binding_id, derivative_policy_binding_generation
			)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6, $7::uuid, $8, $9, $10::uuid, $11)
		`, revision.RevisionID, revision.AssetID, revision.LibraryID, variant.ID, generation,
			revision.FocalRevision, operationID, variant.Ordinal, variant.ServiceLevel, scope.BindingID, scope.Generation); err != nil {
			return derivativeOperationScheduleResult{}, fmt.Errorf("create automatic derivative operation member: %w", err)
		}
	}
	return derivativeOperationScheduleResult{OperationID: operationID, Created: true}, nil
}

// automaticDerivativeOperationAlreadyScheduled is a nonlocking hint; callers
// must retain their source-authority check and let the ordinary scheduler
// handle every miss or inconsistent observation.
func automaticDerivativeOperationAlreadyScheduled(
	ctx context.Context,
	transaction pgx.Tx,
	target InspectionTarget,
	focalRevision int64,
	scope derivativePolicyScope,
	group []derivativeVariant,
) (bool, error) {
	planDigest, err := canonicalDerivativeOperationDigest(group)
	if err != nil {
		return false, err
	}
	if !uuidPattern.MatchString(scope.PolicyID) || !digestPattern.MatchString(scope.DefinitionDigest) ||
		!uuidPattern.MatchString(scope.BindingID) || scope.Generation < 1 ||
		(scope.PolicyVersion != 2 && scope.PolicyVersion != 3) {
		return false, nil
	}
	if _, _, err := derivativeOperationMemoryEstimate(target.Width, target.Height); err != nil {
		return false, nil
	}

	latest, found, err := loadLatestDerivativeOperation(ctx, transaction, target.RevisionID, scope, planDigest, false)
	if err != nil {
		return false, err
	}
	if !found || latest.DefinitionDigest != scope.DefinitionDigest ||
		latest.RenderContract != media.DerivativeGeneratorContract ||
		latest.SourceFocalRevision != focalRevision || latest.SourceBlobID != target.BlobID ||
		latest.SourceSHA256 != target.SHA256 || latest.TargetCount < 1 || latest.TargetCount > 21 ||
		latest.MemberCount != latest.TargetCount {
		return false, nil
	}
	switch latest.JobState {
	case string(jobs.StateQueued), string(jobs.StateRunning), string(jobs.StateWaiting):
		return true, nil
	case string(jobs.StateSucceeded):
		// A subset operation cannot establish availability of the earlier
		// attempts it reused; let the locked scheduler inspect the full plan.
		return latest.TargetCount == len(group) && latest.CompletedCount == latest.TargetCount && latest.AvailableCount == latest.TargetCount, nil
	default:
		return false, nil
	}
}

func loadLatestDerivativeOperation(ctx context.Context, transaction pgx.Tx, revisionID string, scope derivativePolicyScope, planDigest string, lock bool) (derivativeOperationState, bool, error) {
	var state derivativeOperationState
	query := `
		SELECT operation.operation_id::text, operation.generation, operation.job_id::text,
			job.state, operation.source_focal_revision, operation.source_blob_id::text,
			operation.source_sha256, operation.policy_definition_digest,
			operation.render_contract, operation.target_count,
			(SELECT COUNT(*) FROM carlina.derivatives AS member
			 WHERE member.operation_id = operation.operation_id),
			(SELECT COUNT(*) FROM carlina.derivatives AS member
			 WHERE member.operation_id = operation.operation_id AND member.blob_id IS NOT NULL),
			(SELECT COUNT(*) FROM carlina.derivatives AS member
			 JOIN carlina.blobs AS blob ON blob.blob_id = member.blob_id AND blob.library_id = member.library_id
			 WHERE member.operation_id = operation.operation_id AND blob.state = 'available')
		FROM carlina.derivative_operations AS operation
		JOIN carlina.jobs AS job ON job.job_id = operation.job_id
		WHERE operation.revision_id = $1::uuid AND operation.policy_id = $2::uuid
		  AND operation.derivative_policy_binding_id = $3::uuid
		  AND operation.derivative_policy_binding_generation = $4
		  AND operation.plan_digest = $5
		ORDER BY operation.generation DESC
		LIMIT 1
	`
	if lock {
		query += ` FOR UPDATE OF operation, job`
	}
	err := transaction.QueryRow(ctx, query, revisionID, scope.PolicyID, scope.BindingID, scope.Generation, planDigest).Scan(
		&state.OperationID, &state.Generation, &state.JobID, &state.JobState,
		&state.SourceFocalRevision, &state.SourceBlobID, &state.SourceSHA256,
		&state.DefinitionDigest, &state.RenderContract, &state.TargetCount,
		&state.MemberCount, &state.CompletedCount, &state.AvailableCount,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return derivativeOperationState{}, false, nil
	}
	if err != nil {
		return derivativeOperationState{}, false, fmt.Errorf("read automatic derivative operation: %w", err)
	}
	return state, true, nil
}

func loadAutomaticDerivativeAttempts(ctx context.Context, transaction pgx.Tx, revision derivativeRevision, scope derivativePolicyScope, variants []derivativeVariant) (map[string]derivativeOperationExistingAttempt, int, error) {
	variantIDs := make([]string, 0, len(variants))
	for _, variant := range variants {
		variantIDs = append(variantIDs, variant.ID)
	}
	rows, err := transaction.Query(ctx, `
		SELECT derivative.variant_id::text, derivative.derivative_id::text,
			COALESCE(legacy_job.job_id, operation_job.job_id)::text, derivative.operation_id IS NULL, derivative.generation,
			derivative.derivative_policy_binding_id::text, derivative.derivative_policy_binding_generation,
			derivative.source_focal_revision, COALESCE(blob.state = 'available', false),
			COALESCE(legacy_job.state, operation_job.state)
		FROM carlina.derivatives AS derivative
		LEFT JOIN carlina.blobs AS blob ON blob.blob_id = derivative.blob_id AND blob.library_id = derivative.library_id
		LEFT JOIN carlina.jobs AS legacy_job ON legacy_job.job_id = derivative.job_id
		LEFT JOIN carlina.derivative_operations AS operation ON operation.operation_id = derivative.operation_id
		LEFT JOIN carlina.jobs AS operation_job ON operation_job.job_id = operation.job_id
		WHERE derivative.revision_id = $1::uuid AND derivative.asset_id = $2::uuid
		  AND derivative.library_id = $3::uuid AND derivative.variant_id::text = ANY($4::text[])
		ORDER BY derivative.variant_id, derivative.generation DESC
		FOR UPDATE OF derivative
	`, revision.RevisionID, revision.AssetID, revision.LibraryID, variantIDs)
	if err != nil {
		return nil, 0, fmt.Errorf("list automatic derivative attempts: %w", err)
	}
	defer rows.Close()
	attempts := make(map[string]derivativeOperationExistingAttempt, len(variants))
	maximumGeneration := 0
	for rows.Next() {
		var variantID string
		var bindingID sql.NullString
		var bindingGeneration sql.NullInt64
		var attempt derivativeOperationExistingAttempt
		if err := rows.Scan(&variantID, &attempt.DerivativeID, &attempt.JobID, &attempt.Direct, &attempt.Generation, &bindingID, &bindingGeneration, &attempt.SourceFocalRevision, &attempt.HasAvailableBlob, &attempt.JobState); err != nil {
			return nil, 0, fmt.Errorf("scan automatic derivative attempt: %w", err)
		}
		if attempt.Generation > maximumGeneration {
			maximumGeneration = attempt.Generation
		}
		if !derivativeAttemptMatchesScope(bindingID, bindingGeneration, scope) {
			continue
		}
		current, found := attempts[variantID]
		if !found || (attempt.SourceFocalRevision == revision.FocalRevision &&
			(attempt.HasAvailableBlob || (attempt.JobState.Valid && derivativeOperationLiveJobState(attempt.JobState.String)))) {
			attempts[variantID] = attempt
		} else if current.SourceFocalRevision != revision.FocalRevision {
			attempts[variantID] = attempt
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate automatic derivative attempts: %w", err)
	}
	return attempts, maximumGeneration, nil
}

// derivativeAttemptMatchesScope deliberately rejects historical nullable
// scope fields. Such rows participate only in global generation allocation.
func derivativeAttemptMatchesScope(bindingID sql.NullString, bindingGeneration sql.NullInt64, scope derivativePolicyScope) bool {
	return bindingID.Valid && bindingGeneration.Valid &&
		bindingID.String == scope.BindingID && bindingGeneration.Int64 == scope.Generation
}

func loadMaximumDerivativeOperationGeneration(ctx context.Context, transaction pgx.Tx, revisionID, policyID, planDigest string) (int, error) {
	var maximumGeneration int
	if err := transaction.QueryRow(ctx, `
		SELECT COALESCE(MAX(generation), 0)
		FROM carlina.derivative_operations
		WHERE revision_id = $1::uuid AND policy_id = $2::uuid AND plan_digest = $3
	`, revisionID, policyID, planDigest).Scan(&maximumGeneration); err != nil {
		return 0, fmt.Errorf("read global automatic derivative operation generation: %w", err)
	}
	return maximumGeneration, nil
}

func derivativeOperationLiveJobState(state string) bool {
	return state == string(jobs.StateQueued) || state == string(jobs.StateWaiting) || state == string(jobs.StateRunning)
}

func derivativeOperationItemTarget(target DerivativeOperationTarget, item DerivativeOperationItem) DerivativeTarget {
	return DerivativeTarget{
		JobID: target.JobID, DerivativeID: item.DerivativeID, RevisionID: target.RevisionID,
		AssetID: target.AssetID, LibraryID: target.LibraryID, VariantID: item.VariantID,
		Generation: item.Generation, SourceFocalRevision: target.SourceFocalRevision,
		PolicyBindingID: target.PolicyBindingID, PolicyBindingGeneration: target.PolicyBindingGeneration,
		SourceBackendKey: target.SourceBackendKey, SourceObjectKey: target.SourceObjectKey,
		SourceSHA256: target.SourceSHA256, SourceBytes: target.SourceBytes,
		SourceWidth: target.SourceWidth, SourceHeight: target.SourceHeight, SourceFormat: target.SourceFormat,
		DestinationBackendKey: target.DestinationBackendKey, Recipe: item.Recipe,
		Format: item.Format, Focal: target.Focal, GeneratorContract: item.GeneratorContract,
	}
}

func operationDerivativeReadyEvent(target DerivativeOperationTarget, item DerivativeOperationItem) (json.RawMessage, jobs.NewEvent, error) {
	eventDocument, err := json.Marshal(map[string]string{
		"asset_id": target.AssetID, "library_id": target.LibraryID,
		"revision_id": target.RevisionID, "derivative_id": item.DerivativeID,
		"variant_id": item.VariantID,
	})
	if err != nil {
		return nil, jobs.NewEvent{}, fmt.Errorf("encode automatic derivative operation event: %w", err)
	}
	return eventDocument, jobs.NewEvent{
		Topic: "derivative.ready", AggregateType: "derivative", AggregateID: item.DerivativeID,
		Payload:        eventDocument,
		IdempotencyKey: "media.derivative_operation:" + target.OperationID + ":" + fmt.Sprint(item.Ordinal),
	}, nil
}

func validateDerivativeOperationCurrentness(ctx context.Context, transaction pgx.Tx, lease jobs.Lease, target DerivativeOperationTarget, lock bool) (string, error) {
	bindingKind := ""
	if lock {
		var err error
		bindingKind, err = lockDerivativeSourceBinding(ctx, transaction, target.AssetID, target.LibraryID)
		if err != nil {
			return "", err
		}
	}
	lockSuffix := ""
	if lock {
		lockSuffix = ` FOR UPDATE OF operation, job
			FOR SHARE OF revision, asset, source_blob, source_store, library,
				destination_store, policy`
	}
	var destinationStoreID string
	query := `
		SELECT destination_store.store_id::text
		FROM carlina.derivative_operations AS operation
		JOIN carlina.jobs AS job ON job.job_id = operation.job_id
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = operation.revision_id
		 AND revision.asset_id = operation.asset_id AND revision.library_id = operation.library_id
		JOIN carlina.assets AS asset
		  ON asset.asset_id = operation.asset_id AND asset.library_id = operation.library_id
		JOIN carlina.blobs AS source_blob
		  ON source_blob.blob_id = revision.blob_id AND source_blob.library_id = revision.library_id
		JOIN carlina.stores AS source_store ON source_store.store_id = source_blob.store_id
		JOIN carlina.libraries AS library ON library.library_id = operation.library_id
		JOIN carlina.library_derivative_policy_executable_current AS binding ON binding.library_id = library.library_id
		 AND binding.binding_id = operation.derivative_policy_binding_id
		 AND binding.generation = operation.derivative_policy_binding_generation
		JOIN carlina.stores AS destination_store ON destination_store.store_id = library.derivative_store_id
		JOIN carlina.derivative_policies AS policy
		  ON policy.policy_id = binding.policy_id
		 AND policy.definition_digest = binding.policy_definition_digest
		WHERE operation.operation_id = $1::uuid AND operation.job_id = $2::uuid
		  AND operation.revision_id = $3::uuid AND operation.asset_id = $4::uuid
		  AND operation.library_id = $5::uuid AND operation.policy_id = $6::uuid
		  AND operation.policy_version = $16 AND operation.policy_definition_digest = $7
		  AND operation.derivative_policy_binding_id = $14::uuid
		  AND operation.derivative_policy_binding_generation = $15
		  AND operation.source_focal_revision = $8
		  AND operation.source_sha256 = $9 AND operation.render_contract = $10
		  AND revision.blob_id = operation.source_blob_id AND revision.sha256 = operation.source_sha256
		  AND revision.state = 'ready' AND asset.state = 'active'
		  AND asset.current_revision_id = revision.revision_id
		  AND asset.focal_revision = operation.source_focal_revision
		  AND policy.policy_id = operation.policy_id AND policy.version = operation.policy_version
		  AND ((policy.version=2 AND EXISTS (SELECT 1 FROM carlina.derivative_policy_v2_definitions definition WHERE definition.policy_id=policy.policy_id AND definition.definition_digest=operation.policy_definition_digest AND definition.definition ->> 'render_contract'=operation.render_contract))
		    OR (policy.version=3 AND EXISTS (SELECT 1 FROM carlina.derivative_policy_v3_definitions definition WHERE definition.policy_id=policy.policy_id AND definition.definition_digest=operation.policy_definition_digest AND definition.definition ->> 'render_contract'=operation.render_contract)))
		  AND source_blob.state = 'available' AND source_store.state IN ('active', 'read_only')
		  AND destination_store.backend_key = $11 AND destination_store.state = 'active'
		  AND job.queue = 'media' AND job.kind = 'media.derivative_operation'
		  AND job.state = 'running' AND job.lease_owner = $12 AND job.lease_token = $13::uuid` + lockSuffix
	err := transaction.QueryRow(ctx, query,
		target.OperationID, lease.JobID, target.RevisionID, target.AssetID, target.LibraryID,
		target.PolicyID, target.DefinitionDigest, target.SourceFocalRevision, target.SourceSHA256,
		media.DerivativeGeneratorContract, target.DestinationBackendKey, lease.WorkerID, lease.Token,
		target.PolicyBindingID, target.PolicyBindingGeneration, target.PolicyVersion,
	).Scan(&destinationStoreID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrDerivativeTargetStale
	}
	if err != nil {
		return "", fmt.Errorf("validate automatic derivative operation currentness: %w", err)
	}
	if lock {
		if err := lockCurrentAssetSourceAuthority(ctx, transaction, target.AssetID, target.LibraryID, bindingKind); err != nil {
			return "", err
		}
	}
	if err := requireCurrentAssetSourceAuthority(ctx, transaction, target.AssetID, target.LibraryID); err != nil {
		return "", err
	}
	return destinationStoreID, nil
}

// LoadDerivativeOperationTarget revalidates a live parent lease and all
// current source/policy/store authority before handing closed source facts and
// ordered unfinished members to a worker.
func (repository *Repository) LoadDerivativeOperationTarget(ctx context.Context, lease jobs.Lease, operationID string) (DerivativeOperationTarget, error) {
	if !uuidPattern.MatchString(operationID) || !uuidPattern.MatchString(lease.JobID) ||
		lease.WorkerID == "" || !uuidPattern.MatchString(lease.Token) {
		return DerivativeOperationTarget{}, ErrNotFound
	}
	var target DerivativeOperationTarget
	var sourceFilename, sourceMediaType string
	var memoryMiB int
	err := repository.pool.QueryRow(ctx, `
		SELECT operation.job_id::text, operation.operation_id::text,
			operation.revision_id::text, operation.asset_id::text, operation.library_id::text,
			operation.policy_id::text, operation.policy_version, operation.policy_definition_digest,
			operation.derivative_policy_binding_id::text, operation.derivative_policy_binding_generation,
			operation.source_focal_revision, source_store.backend_key, source_blob.object_key,
			operation.source_sha256, revision.byte_length, revision.width, revision.height,
			revision.source_filename, revision.media_type, destination_store.backend_key,
			asset.focal_x, asset.focal_y, operation.memory_mib, operation.target_count,
			(SELECT COUNT(*) FROM carlina.derivatives AS member
			 WHERE member.operation_id = operation.operation_id AND member.blob_id IS NOT NULL)
		FROM carlina.derivative_operations AS operation
		JOIN carlina.jobs AS job ON job.job_id = operation.job_id
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = operation.revision_id
		 AND revision.asset_id = operation.asset_id AND revision.library_id = operation.library_id
		JOIN carlina.assets AS asset
		  ON asset.asset_id = operation.asset_id AND asset.library_id = operation.library_id
		JOIN carlina.blobs AS source_blob
		  ON source_blob.blob_id = revision.blob_id AND source_blob.library_id = revision.library_id
		JOIN carlina.stores AS source_store ON source_store.store_id = source_blob.store_id
		JOIN carlina.libraries AS library ON library.library_id = operation.library_id
		JOIN carlina.library_derivative_policy_executable_current AS binding ON binding.library_id = library.library_id
		 AND binding.binding_id = operation.derivative_policy_binding_id
		 AND binding.generation = operation.derivative_policy_binding_generation
		JOIN carlina.stores AS destination_store ON destination_store.store_id = library.derivative_store_id
		JOIN carlina.derivative_policies AS policy
		  ON policy.policy_id = binding.policy_id
		 AND policy.definition_digest = binding.policy_definition_digest
		WHERE operation.operation_id = $1::uuid AND operation.job_id = $2::uuid
		  AND revision.state = 'ready' AND asset.state = 'active'
		  AND asset.current_revision_id = revision.revision_id
		  AND asset.focal_revision = operation.source_focal_revision
		  AND revision.blob_id = operation.source_blob_id AND revision.sha256 = operation.source_sha256
		  AND policy.policy_id = operation.policy_id AND policy.version = operation.policy_version
		  AND ((policy.version=2 AND EXISTS (SELECT 1 FROM carlina.derivative_policy_v2_definitions definition WHERE definition.policy_id=policy.policy_id AND definition.definition_digest=operation.policy_definition_digest AND definition.definition ->> 'render_contract'=operation.render_contract))
		    OR (policy.version=3 AND EXISTS (SELECT 1 FROM carlina.derivative_policy_v3_definitions definition WHERE definition.policy_id=policy.policy_id AND definition.definition_digest=operation.policy_definition_digest AND definition.definition ->> 'render_contract'=operation.render_contract)))
		  AND operation.render_contract = $3
		  AND source_blob.state = 'available' AND source_store.state IN ('active', 'read_only')
		  AND destination_store.state = 'active'
		  AND job.queue = 'media' AND job.kind = 'media.derivative_operation'
		  AND job.state = 'running' AND job.lease_owner = $4 AND job.lease_token = $5::uuid
	`, operationID, lease.JobID, media.DerivativeGeneratorContract, lease.WorkerID, lease.Token).Scan(
		&target.JobID, &target.OperationID, &target.RevisionID, &target.AssetID, &target.LibraryID,
		&target.PolicyID, &target.PolicyVersion, &target.DefinitionDigest, &target.PolicyBindingID, &target.PolicyBindingGeneration, &target.SourceFocalRevision,
		&target.SourceBackendKey, &target.SourceObjectKey, &target.SourceSHA256,
		&target.SourceBytes, &target.SourceWidth, &target.SourceHeight, &sourceFilename, &sourceMediaType,
		&target.DestinationBackendKey, &target.Focal.X, &target.Focal.Y, &memoryMiB,
		&target.TotalTargets, &target.CompletedTargets,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return DerivativeOperationTarget{}, ErrDerivativeTargetStale
	}
	if err != nil {
		return DerivativeOperationTarget{}, fmt.Errorf("load automatic derivative operation target: %w", err)
	}
	maximumTargets := 21
	if target.PolicyVersion == 3 {
		maximumTargets = 18
	}
	if (target.PolicyVersion != 2 && target.PolicyVersion != 3) || target.TotalTargets < 1 || target.TotalTargets > maximumTargets ||
		target.CompletedTargets < 0 || target.CompletedTargets > target.TotalTargets ||
		memoryMiB < 512 || memoryMiB > 2560 {
		return DerivativeOperationTarget{}, ErrConfigurationConflict
	}
	memoryEstimateBytes, computedMemoryMiB, err := derivativeOperationMemoryEstimate(target.SourceWidth, target.SourceHeight)
	if err != nil {
		return DerivativeOperationTarget{}, err
	}
	if computedMemoryMiB != memoryMiB {
		return DerivativeOperationTarget{}, ErrConfigurationConflict
	}
	target.MemoryEstimateBytes = memoryEstimateBytes
	sourceFormat, err := resolveTargetSourceFormat(sourceFilename, sourceMediaType)
	if err != nil {
		return DerivativeOperationTarget{}, ErrNotFound
	}
	target.SourceFormat = sourceFormat
	if err := requireCurrentAssetSourceAuthority(ctx, repository.pool, target.AssetID, target.LibraryID); err != nil {
		return DerivativeOperationTarget{}, err
	}
	items, err := loadDerivativeOperationItems(ctx, repository.pool, target)
	if err != nil {
		return DerivativeOperationTarget{}, err
	}
	target.Items = items
	if len(target.Items) != target.TotalTargets-target.CompletedTargets {
		return DerivativeOperationTarget{}, ErrConfigurationConflict
	}
	return target, nil
}

type derivativeOperationItemQueryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func loadDerivativeOperationItems(ctx context.Context, queryer derivativeOperationItemQueryer, target DerivativeOperationTarget) ([]DerivativeOperationItem, error) {
	rows, err := queryer.Query(ctx, `
		SELECT derivative.derivative_id::text, derivative.variant_id::text,
			derivative.generation, derivative.ordinal, derivative.service_level,
			recipe.recipe_key, recipe.width, recipe.height, recipe.fit, recipe.allow_upscale,
			format.format_key, format.media_type, format.file_extension, format.quality,
			format.effort, format.lossless, format.progressive, variant.generator_contract
		FROM carlina.derivatives AS derivative
		JOIN carlina.derivative_operations AS operation ON operation.operation_id = derivative.operation_id
		JOIN carlina.derivative_variants AS variant ON variant.variant_id = derivative.variant_id
		 AND variant.policy_id = operation.policy_id
		JOIN carlina.derivative_recipes AS recipe
		  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
		JOIN carlina.derivative_formats AS format
		  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
		WHERE derivative.operation_id = $1::uuid AND derivative.job_id IS NULL
		  AND derivative.generation = operation.generation
		  AND derivative.derivative_policy_binding_id = operation.derivative_policy_binding_id
		  AND derivative.derivative_policy_binding_generation = operation.derivative_policy_binding_generation
		  AND derivative.source_focal_revision = operation.source_focal_revision
		  AND derivative.blob_id IS NULL
		ORDER BY derivative.ordinal
	`, target.OperationID)
	if err != nil {
		return nil, fmt.Errorf("list automatic derivative operation members: %w", err)
	}
	defer rows.Close()
	items := make([]DerivativeOperationItem, 0, target.TotalTargets-target.CompletedTargets)
	for rows.Next() {
		var item DerivativeOperationItem
		var effort sql.NullInt16
		if err := rows.Scan(
			&item.DerivativeID, &item.VariantID, &item.Generation, &item.Ordinal, &item.ServiceLevel,
			&item.Recipe.Key, &item.Recipe.Width, &item.Recipe.Height, &item.Recipe.Fit, &item.Recipe.AllowUpscale,
			&item.Format.Key, &item.Format.MediaType, &item.Format.Extension, &item.Format.Quality,
			&effort, &item.Format.Lossless, &item.Format.Progressive, &item.GeneratorContract,
		); err != nil {
			return nil, fmt.Errorf("scan automatic derivative operation member: %w", err)
		}
		if !automaticDerivativeOperationServiceLevel(item.ServiceLevel) || item.GeneratorContract != media.DerivativeGeneratorContract {
			return nil, ErrConfigurationConflict
		}
		if effort.Valid {
			value := int(effort.Int16)
			item.Format.Effort = &value
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate automatic derivative operation members: %w", err)
	}
	return items, nil
}

// PublishDerivativeOperationTarget attaches one verified artifact and emits
// the same derivative.ready event as legacy work, but intentionally leaves the
// parent job live so later items can survive process crashes independently.
func (repository *Repository) PublishDerivativeOperationTarget(
	ctx context.Context,
	lease jobs.Lease,
	target DerivativeOperationTarget,
	item DerivativeOperationItem,
	artifact DerivativeArtifact,
) error {
	if target.JobID != lease.JobID || target.OperationID == "" || item.DerivativeID == "" {
		return fmt.Errorf("automatic derivative operation target does not match the claimed job")
	}
	itemTarget := derivativeOperationItemTarget(target, item)
	if err := validateDerivativeArtifact(itemTarget, artifact); err != nil {
		return err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin automatic derivative operation publication: %w", err)
	}
	defer rollback(transaction)
	if err := repository.checkMediaRuntime(ctx, transaction); err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `
		SELECT pg_advisory_xact_lock(hashtextextended('carlina.embedding-input:' || $1, 0))
	`, target.RevisionID); err != nil {
		return fmt.Errorf("lock derivative dependency publication: %w", err)
	}
	destinationStoreID, err := validateDerivativeOperationCurrentness(ctx, transaction, lease, target, true)
	if err != nil {
		return err
	}
	// A member publication is a durable domain mutation even though it does not
	// complete the parent job. Fence it with the same live-lease check used by
	// ordinary derivative completion, and extend the lease while the catalog
	// rows are already locked. A cancellation request must roll the publication
	// back so the worker can acknowledge it without exposing a late member.
	heartbeat, err := repository.jobs.HeartbeatTx(ctx, transaction, lease, nil)
	if err != nil {
		return err
	}
	if heartbeat.CancelRequestedAt != nil {
		return jobs.ErrCancellationRequested
	}
	if err := validateDerivativeOperationItem(ctx, transaction, target, item); err != nil {
		return err
	}
	blobID, err := ensureDerivativeBlob(ctx, transaction, target.LibraryID, destinationStoreID, artifact)
	if err != nil {
		return err
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.derivatives AS derivative
		SET blob_id = $5::uuid, output_width = $6, output_height = $7,
			encoder = $8, encoder_version = $9, color_profile_sha256 = $10,
			completed_at = clock_timestamp()
		FROM carlina.derivative_operations AS operation
		WHERE operation.operation_id = $2::uuid AND derivative.operation_id = operation.operation_id
		  AND derivative.derivative_id = $1::uuid
		  AND derivative.variant_id = $3::uuid AND derivative.ordinal = $4
		  AND derivative.generation = operation.generation
		  AND derivative.source_focal_revision = operation.source_focal_revision
		  AND derivative.blob_id IS NULL
	`, item.DerivativeID, target.OperationID, item.VariantID, item.Ordinal,
		blobID, artifact.Width, artifact.Height, artifact.Encoder, artifact.EncoderVersion,
		artifact.ProfileSHA256)
	if err != nil {
		return fmt.Errorf("publish automatic derivative operation artifact: %w", err)
	}
	published := command.RowsAffected() == 1
	if command.RowsAffected() == 0 {
		if err := validateDerivativeOperationPublicationReplay(ctx, transaction, target, item, artifact); err != nil {
			return err
		}
	} else if !published {
		return ErrConfigurationConflict
	}
	// See CompleteDerivative: schema-54 outputs must not wake legacy
	// embedding runs that only pin policy_id.
	_, event, err := operationDerivativeReadyEvent(target, item)
	if err != nil {
		return err
	}
	if _, _, err := repository.jobs.AppendEventTx(ctx, transaction, event); err != nil {
		return fmt.Errorf("append automatic derivative operation event: %w", err)
	}
	if published {
		if err := derivativepublication.Notify(ctx, transaction); err != nil {
			return err
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit automatic derivative operation publication: %w", err)
	}
	return nil
}

func validateDerivativeOperationItem(ctx context.Context, transaction pgx.Tx, target DerivativeOperationTarget, item DerivativeOperationItem) error {
	var found bool
	err := transaction.QueryRow(ctx, `
		SELECT TRUE
		FROM carlina.derivatives AS derivative
		JOIN carlina.derivative_operations AS operation ON operation.operation_id = derivative.operation_id
		WHERE derivative.derivative_id = $1::uuid AND derivative.operation_id = $2::uuid
		  AND derivative.variant_id = $3::uuid AND derivative.ordinal = $4
		  AND derivative.generation = $5 AND derivative.source_focal_revision = $6
		  AND derivative.service_level = $7 AND derivative.job_id IS NULL
		  AND operation.revision_id = $8::uuid AND operation.asset_id = $9::uuid
		  AND operation.library_id = $10::uuid AND operation.policy_id = $11::uuid
		  AND operation.policy_definition_digest = $12
		  AND operation.derivative_policy_binding_id = $13::uuid
		  AND operation.derivative_policy_binding_generation = $14
		  AND derivative.derivative_policy_binding_id = operation.derivative_policy_binding_id
		  AND derivative.derivative_policy_binding_generation = operation.derivative_policy_binding_generation
		FOR UPDATE OF derivative
	`, item.DerivativeID, target.OperationID, item.VariantID, item.Ordinal,
		item.Generation, target.SourceFocalRevision, item.ServiceLevel, target.RevisionID,
		target.AssetID, target.LibraryID, target.PolicyID, target.DefinitionDigest,
		target.PolicyBindingID, target.PolicyBindingGeneration).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrDerivativeTargetStale
	}
	if err != nil {
		return fmt.Errorf("validate automatic derivative operation member: %w", err)
	}
	return nil
}

func validateDerivativeOperationPublicationReplay(ctx context.Context, transaction pgx.Tx, target DerivativeOperationTarget, item DerivativeOperationItem, artifact DerivativeArtifact) error {
	var objectKey, sha256Value, mediaType, encoder, encoderVersion, profileSHA256 string
	var byteLength int64
	var width, height int
	err := transaction.QueryRow(ctx, `
		SELECT blob.object_key, blob.sha256, blob.byte_length, blob.media_type,
			derivative.output_width, derivative.output_height, derivative.encoder,
			derivative.encoder_version, derivative.color_profile_sha256
		FROM carlina.derivatives AS derivative
		JOIN carlina.blobs AS blob ON blob.blob_id = derivative.blob_id AND blob.library_id = derivative.library_id
		WHERE derivative.derivative_id = $1::uuid AND derivative.operation_id = $2::uuid
		  AND derivative.variant_id = $3::uuid AND derivative.ordinal = $4
		  AND derivative.generation = $5 AND derivative.source_focal_revision = $6
		  AND derivative.blob_id IS NOT NULL
	`, item.DerivativeID, target.OperationID, item.VariantID, item.Ordinal,
		item.Generation, target.SourceFocalRevision).Scan(
		&objectKey, &sha256Value, &byteLength, &mediaType, &width, &height,
		&encoder, &encoderVersion, &profileSHA256,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrDerivativeTargetStale
	}
	if err != nil {
		return fmt.Errorf("read automatic derivative operation publication replay: %w", err)
	}
	if objectKey != strings.TrimSpace(artifact.ObjectKey) || sha256Value != strings.ToLower(strings.TrimSpace(artifact.SHA256)) ||
		byteLength != artifact.Bytes || mediaType != strings.TrimSpace(artifact.MediaType) || width != artifact.Width ||
		height != artifact.Height || encoder != strings.TrimSpace(artifact.Encoder) ||
		encoderVersion != strings.TrimSpace(artifact.EncoderVersion) || profileSHA256 != strings.ToLower(strings.TrimSpace(artifact.ProfileSHA256)) {
		return ErrConfigurationConflict
	}
	return nil
}

// CompleteDerivativeOperation marks the parent job succeeded only after every
// exact stored member is published and source/policy/store authority remains
// current. Calling it after a crash following the final publish is safe.
func (repository *Repository) CompleteDerivativeOperation(ctx context.Context, lease jobs.Lease, target DerivativeOperationTarget) (jobs.Job, error) {
	if target.JobID != lease.JobID || target.OperationID == "" {
		return jobs.Job{}, fmt.Errorf("automatic derivative operation target does not match the claimed job")
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("begin automatic derivative operation completion: %w", err)
	}
	defer rollback(transaction)
	if err := repository.checkMediaRuntime(ctx, transaction); err != nil {
		return jobs.Job{}, err
	}
	if _, err := validateDerivativeOperationCurrentness(ctx, transaction, lease, target, true); err != nil {
		return jobs.Job{}, err
	}
	var memberCount, completedCount, targetCount int
	err = transaction.QueryRow(ctx, `
		SELECT operation.target_count,
			(SELECT COUNT(*) FROM carlina.derivatives AS member
			 WHERE member.operation_id = operation.operation_id),
			(SELECT COUNT(*) FROM carlina.derivatives AS member
			 WHERE member.operation_id = operation.operation_id AND member.blob_id IS NOT NULL)
		FROM carlina.derivative_operations AS operation
		WHERE operation.operation_id = $1::uuid AND operation.job_id = $2::uuid
		FOR UPDATE OF operation
	`, target.OperationID, lease.JobID).Scan(&targetCount, &memberCount, &completedCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return jobs.Job{}, ErrDerivativeTargetStale
	}
	if err != nil {
		return jobs.Job{}, fmt.Errorf("check automatic derivative operation completion: %w", err)
	}
	if targetCount != target.TotalTargets || memberCount != targetCount || completedCount != targetCount {
		return jobs.Job{}, ErrConfigurationConflict
	}
	result, err := json.Marshal(map[string]any{
		"operation_id": target.OperationID, "revision_id": target.RevisionID,
		"target_count": targetCount,
	})
	if err != nil {
		return jobs.Job{}, fmt.Errorf("encode automatic derivative operation result: %w", err)
	}
	job, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{Result: result})
	if err != nil {
		return jobs.Job{}, err
	}
	if err := repository.releaseBackgroundPregenerationCapacityWaiter(ctx, transaction, target.LibraryID); err != nil {
		return jobs.Job{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return jobs.Job{}, fmt.Errorf("commit automatic derivative operation completion: %w", err)
	}
	return job, nil
}

// FailDerivativeOperation delegates parent lifecycle handling to the durable
// jobs repository. Published members remain durable; a terminal retry creates
// only the still-unfinished next generation.
func (repository *Repository) FailDerivativeOperation(ctx context.Context, lease jobs.Lease, failure jobs.Failure) (jobs.Job, error) {
	return repository.FailDerivative(ctx, lease, failure)
}
