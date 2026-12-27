package source

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

const maximumProcessingDefinitionBytes = 256 * 1024

func validProcessingTarget(bindingID string, purpose ProcessingPurpose) bool {
	return uuidPattern.MatchString(bindingID) && ValidProcessingPurpose(string(purpose))
}

func (coordinator *Coordinator) GetProcessingSelection(ctx context.Context, session identity.Session, bindingID string, purpose ProcessingPurpose) (ProcessingSelectionState, error) {
	if !validProcessingTarget(bindingID, purpose) {
		return ProcessingSelectionState{}, ErrInvalidInput
	}
	tx, err := coordinator.repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return ProcessingSelectionState{}, fmt.Errorf("begin processing selection lookup: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	authorization, err := coordinator.repository.authorizeSelection(ctx, tx, session, bindingID, false)
	if err != nil {
		return ProcessingSelectionState{}, err
	}
	state, err := loadProcessingState(ctx, tx, authorization, purpose)
	if err != nil {
		return ProcessingSelectionState{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ProcessingSelectionState{}, fmt.Errorf("commit processing selection lookup: %w", err)
	}
	return state, nil
}

// lockProcessingSelection retains the existing selection authorization and
// fences its mutable actor/connector witnesses after locking the binding first.
func (repository *Repository) lockProcessingSelection(ctx context.Context, tx pgx.Tx, session identity.Session, bindingID string) (selectionAuthorization, error) {
	var locked, libraryID, grantID, kind string
	err := tx.QueryRow(ctx, `SELECT source_binding_id::text,library_id::text,COALESCE(nextcloud_source_grant_id::text,''),kind
		FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, bindingID).Scan(&locked, &libraryID, &grantID, &kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return selectionAuthorization{}, ErrForbidden
	}
	if err != nil {
		return selectionAuthorization{}, fmt.Errorf("lock processing source binding: %w", err)
	}
	var live bool
	err = tx.QueryRow(ctx, `SELECT TRUE FROM carlina.sessions session JOIN carlina.users actor ON actor.user_id=session.user_id
		WHERE session.session_id=$1::uuid AND actor.user_id=$2::uuid AND actor.state='active'
		AND session.auth_revision=actor.auth_revision AND session.revoked_at IS NULL
		AND session.idle_expires_at>$3 AND session.absolute_expires_at>$3
		FOR SHARE OF session, actor`, session.ID, session.User.ID, repository.now().UTC()).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) {
		return selectionAuthorization{}, ErrForbidden
	}
	if err != nil {
		return selectionAuthorization{}, fmt.Errorf("lock processing selection actor: %w", err)
	}
	if kind == "nextcloud_dav" {
		// Connector replacement locks the connector before its credential.
		// Retain that order before authorizeSelection takes the credential's
		// shared witness. Permission reads remain compatible with publishers.
		err = tx.QueryRow(ctx, `SELECT TRUE FROM carlina.source_grants source_grant
			JOIN carlina.connector_accounts connector ON connector.connector_account_id=source_grant.connector_account_id
			WHERE source_grant.source_grant_id=$1::uuid AND source_grant.library_id=$2::uuid
			AND source_grant.state IN ('active','inaccessible') AND connector.user_id=$3::uuid AND connector.state='active'
			FOR SHARE OF source_grant, connector`, grantID, libraryID, session.User.ID).Scan(&live)
		if errors.Is(err, pgx.ErrNoRows) {
			return selectionAuthorization{}, ErrForbidden
		}
		if err != nil {
			return selectionAuthorization{}, fmt.Errorf("lock processing selection connector: %w", err)
		}
	}
	return repository.authorizeSelection(ctx, tx, session, bindingID, true)
}

func (coordinator *Coordinator) CreateProcessingSelectionPolicy(ctx context.Context, session identity.Session, bindingID string, purpose ProcessingPurpose, input CreateSelectionPolicyInput, requestID string) (CreateSelectionPolicyResult, error) {
	if !validProcessingTarget(bindingID, purpose) {
		return CreateSelectionPolicyResult{}, ErrInvalidInput
	}
	definition, err := normalizeSelectionDefinition(input.Definition)
	if err != nil {
		return CreateSelectionPolicyResult{}, err
	}
	compiled, err := CompileSelection(definition)
	if err != nil {
		return CreateSelectionPolicyResult{}, err
	}
	encoded, err := json.Marshal(compiled.Definition())
	if err != nil || len(encoded) > maximumProcessingDefinitionBytes {
		return CreateSelectionPolicyResult{}, ErrInvalidInput
	}
	requestID, err = normalizeSelectionRequestID(requestID)
	if err != nil {
		return CreateSelectionPolicyResult{}, err
	}
	tx, err := coordinator.repository.pool.Begin(ctx)
	if err != nil {
		return CreateSelectionPolicyResult{}, fmt.Errorf("begin processing policy creation: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	authorization, err := coordinator.repository.lockProcessingSelection(ctx, tx, session, bindingID)
	if err != nil {
		return CreateSelectionPolicyResult{}, err
	}
	var policyID string
	err = tx.QueryRow(ctx, `SELECT policy_id::text FROM carlina.source_processing_policies
		WHERE source_binding_id=$1::uuid AND purpose=$2 AND definition_digest=$3`, bindingID, purpose, compiled.Digest()).Scan(&policyID)
	created := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !created {
		return CreateSelectionPolicyResult{}, fmt.Errorf("find processing policy digest: %w", err)
	}
	if created {
		err = tx.QueryRow(ctx, `INSERT INTO carlina.source_processing_policies(source_binding_id,purpose,version,definition,definition_digest,created_by)
			SELECT $1::uuid,$2,COALESCE(max(version),0)+1,$3::jsonb,$4,$5::uuid FROM carlina.source_processing_policies
			WHERE source_binding_id=$1::uuid AND purpose=$2 RETURNING policy_id::text`, bindingID, purpose, encoded, compiled.Digest(), session.User.ID).Scan(&policyID)
		if err != nil {
			return CreateSelectionPolicyResult{}, fmt.Errorf("create processing policy: %w", err)
		}
	}
	policy, _, err := loadProcessingPolicy(ctx, tx, bindingID, purpose, policyID)
	if err != nil {
		return CreateSelectionPolicyResult{}, err
	}
	if created {
		if err := insertAudit(ctx, tx, session, authorization.LibraryID, "source.processing_policy_created", "source_processing_policy", policy.ID, requestID,
			map[string]any{"source_binding_id": bindingID, "purpose": purpose, "version": policy.Version, "rule_count": len(policy.Rules)}); err != nil {
			return CreateSelectionPolicyResult{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return CreateSelectionPolicyResult{}, fmt.Errorf("commit processing policy creation: %w", err)
	}
	return CreateSelectionPolicyResult{Policy: policy, Created: created}, nil
}

func loadProcessingPolicy(ctx context.Context, tx pgx.Tx, bindingID string, purpose ProcessingPurpose, policyID string) (SelectionPolicyVersion, *CompiledSelection, error) {
	var policy SelectionPolicyVersion
	var encoded []byte
	err := tx.QueryRow(ctx, `SELECT policy_id::text,source_binding_id::text,version,definition,definition_digest,created_by::text,created_at
		FROM carlina.source_processing_policies WHERE policy_id=$1::uuid AND source_binding_id=$2::uuid AND purpose=$3`, policyID, bindingID, purpose).Scan(
		&policy.ID, &policy.SourceBindingID, &policy.Version, &encoded, &policy.Digest, &policy.CreatedBy, &policy.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return SelectionPolicyVersion{}, nil, ErrNotFound
	}
	if err != nil {
		return SelectionPolicyVersion{}, nil, fmt.Errorf("load processing policy: %w", err)
	}
	compiled, err := compileProcessingDefinition(encoded, policy.Digest)
	if err != nil {
		return SelectionPolicyVersion{}, nil, err
	}
	definition := selectionPolicyFromDefinition(bindingID, compiled.Definition(), compiled.Digest())
	policy.Name, policy.DefaultAction, policy.CaseMode, policy.Rules = definition.Name, definition.DefaultAction, definition.CaseMode, definition.Rules
	return policy, compiled, nil
}

func compileProcessingDefinition(encoded []byte, digest string) (*CompiledSelection, error) {
	if len(encoded) > maximumProcessingDefinitionBytes {
		return nil, ErrConflict
	}
	var definition SelectionDefinition
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&definition); err != nil {
		return nil, ErrConflict
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, ErrConflict
	}
	if _, err := normalizeSelectionDefinition(definition); err != nil {
		return nil, ErrConflict
	}
	compiled, err := CompileSelection(definition)
	if err != nil || compiled.Digest() != digest || !reflect.DeepEqual(compiled.Definition(), definition) {
		return nil, ErrConflict
	}
	return compiled, nil
}

func loadProcessingState(ctx context.Context, tx pgx.Tx, authorization selectionAuthorization, purpose ProcessingPurpose) (ProcessingSelectionState, error) {
	state := ProcessingSelectionState{SourceBindingID: authorization.SourceBindingID, Purpose: purpose, State: authorization.State, Policies: make([]SelectionPolicyVersion, 0)}
	head, err := readProcessingHead(ctx, tx, authorization.SourceBindingID, purpose)
	if err != nil {
		return ProcessingSelectionState{}, err
	}
	state.SelectionGeneration = head.Generation
	if head.Generation > 0 {
		var activated time.Time
		if err := tx.QueryRow(ctx, `SELECT activated_at FROM carlina.source_processing_bindings WHERE source_binding_id=$1::uuid AND purpose=$2`, authorization.SourceBindingID, purpose).Scan(&activated); err != nil {
			return ProcessingSelectionState{}, fmt.Errorf("read processing activation time: %w", err)
		}
		state.ActivatedAt = &activated
	}
	rows, err := tx.Query(ctx, `SELECT policy_id::text FROM carlina.source_processing_policies WHERE source_binding_id=$1::uuid AND purpose=$2 ORDER BY version,policy_id`, authorization.SourceBindingID, purpose)
	if err != nil {
		return ProcessingSelectionState{}, fmt.Errorf("list processing policies: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return ProcessingSelectionState{}, fmt.Errorf("scan processing policy: %w", err)
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return ProcessingSelectionState{}, fmt.Errorf("iterate processing policies: %w", err)
	}
	for _, id := range ids {
		policy, _, err := loadProcessingPolicy(ctx, tx, authorization.SourceBindingID, purpose, id)
		if err != nil {
			return ProcessingSelectionState{}, err
		}
		state.Policies = append(state.Policies, policy)
		if id == head.PolicyID {
			state.ActivePolicy = &state.Policies[len(state.Policies)-1]
		}
	}
	if head.PolicyID != "" && state.ActivePolicy == nil {
		return ProcessingSelectionState{}, ErrConflict
	}
	return state, nil
}

func normalizeProcessingActivation(input ActivateProcessingSelectionInput) (ActivateProcessingSelectionInput, error) {
	input.PolicyID = strings.ToLower(strings.TrimSpace(input.PolicyID))
	if input.ExpectedGeneration < 0 || (input.PolicyID == "") == !input.FollowGeneral || (input.PolicyID != "" && !uuidPattern.MatchString(input.PolicyID)) {
		return ActivateProcessingSelectionInput{}, ErrInvalidInput
	}
	return input, nil
}

func (coordinator *Coordinator) ActivateProcessingSelection(ctx context.Context, session identity.Session, bindingID string, purpose ProcessingPurpose, input ActivateProcessingSelectionInput, requestID string) (ProcessingSelectionActivationResult, error) {
	if !validProcessingTarget(bindingID, purpose) {
		return ProcessingSelectionActivationResult{}, ErrInvalidInput
	}
	input, err := normalizeProcessingActivation(input)
	if err != nil {
		return ProcessingSelectionActivationResult{}, err
	}
	requestID, err = normalizeSelectionRequestID(requestID)
	if err != nil {
		return ProcessingSelectionActivationResult{}, err
	}
	tx, err := coordinator.repository.pool.Begin(ctx)
	if err != nil {
		return ProcessingSelectionActivationResult{}, fmt.Errorf("begin processing activation: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	authorization, err := coordinator.repository.lockProcessingSelection(ctx, tx, session, bindingID)
	if err != nil {
		return ProcessingSelectionActivationResult{}, err
	}
	head, err := readProcessingHead(ctx, tx, bindingID, purpose)
	if err != nil {
		return ProcessingSelectionActivationResult{}, err
	}
	if head.Generation != input.ExpectedGeneration {
		return ProcessingSelectionActivationResult{}, ErrConflict
	}
	if input.PolicyID != "" {
		if _, _, err := loadProcessingPolicy(ctx, tx, bindingID, purpose, input.PolicyID); err != nil {
			return ProcessingSelectionActivationResult{}, err
		}
	}
	result := ProcessingSelectionActivationResult{Activated: head.PolicyID != input.PolicyID}
	if result.Activated {
		if head.Generation == math.MaxInt64 {
			return ProcessingSelectionActivationResult{}, ErrConflict
		}
		result.AffectedRuns, result.AffectedItems, err = processingEffects(ctx, tx, bindingID, purpose)
		if err != nil {
			return ProcessingSelectionActivationResult{}, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO carlina.source_processing_bindings(source_binding_id,purpose,active_policy_id,generation,activated_by)
			VALUES($1::uuid,$2,NULLIF($3,'')::uuid,1,$4::uuid)
			ON CONFLICT(source_binding_id,purpose) DO UPDATE SET active_policy_id=EXCLUDED.active_policy_id,
			generation=source_processing_bindings.generation+1,activated_by=EXCLUDED.activated_by,activated_at=clock_timestamp()`, bindingID, purpose, input.PolicyID, session.User.ID)
		if err != nil {
			return ProcessingSelectionActivationResult{}, fmt.Errorf("activate processing selection: %w", err)
		}
		if err := insertAudit(ctx, tx, session, authorization.LibraryID, "source.processing_selection_activated", "source_binding", bindingID, requestID,
			map[string]any{"purpose": purpose, "generation": head.Generation + 1, "policy_id": input.PolicyID, "previous_policy_id": head.PolicyID, "affected_runs": result.AffectedRuns, "affected_items": result.AffectedItems}); err != nil {
			return ProcessingSelectionActivationResult{}, err
		}
	}
	result.State, err = loadProcessingState(ctx, tx, authorization, purpose)
	if err != nil {
		return ProcessingSelectionActivationResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ProcessingSelectionActivationResult{}, fmt.Errorf("commit processing activation: %w", err)
	}
	return result, nil
}

func processingEffects(ctx context.Context, tx pgx.Tx, bindingID string, purpose ProcessingPurpose) (int64, int64, error) {
	var runs, items int64
	query := `WITH live AS (
		SELECT run.run_id FROM carlina.embedding_runs run JOIN carlina.embedding_run_source_scopes scope ON scope.run_id=run.run_id
		WHERE scope.source_binding_id=$1::uuid AND run.state='building'
	) SELECT (SELECT count(*) FROM live),count(*) FROM carlina.embedding_run_items item
		JOIN live ON live.run_id=item.run_id JOIN carlina.source_assets attached ON attached.asset_id=item.asset_id AND attached.library_id=item.library_id
		WHERE attached.source_binding_id=$1::uuid AND item.state IN ('pending','queued','waiting','running')`
	if purpose == ProcessingVisualAnalysis {
		query = `WITH live AS (
			SELECT run.run_id FROM carlina.analysis_runs run JOIN carlina.analysis_run_states state ON state.run_id=run.run_id
			JOIN carlina.analysis_access_grants grant_record ON grant_record.access_id=run.access_id
			WHERE state.cancelled_at IS NULL
			AND grant_record.approved_sources @> jsonb_build_array(jsonb_build_object('id',$1::text))
			AND EXISTS(SELECT 1 FROM carlina.analysis_run_items item JOIN carlina.jobs job ON job.job_id=item.job_id WHERE item.run_id=run.run_id AND job.state IN ('queued','waiting','running'))
		) SELECT (SELECT count(*) FROM live),count(*) FROM carlina.analysis_run_items item
			JOIN live ON live.run_id=item.run_id JOIN carlina.jobs job ON job.job_id=item.job_id
			JOIN carlina.source_assets attached ON attached.asset_id=item.asset_id AND attached.library_id=item.library_id
			WHERE attached.source_binding_id=$1::uuid AND job.state IN ('queued','waiting','running')`
	}
	if err := tx.QueryRow(ctx, query, bindingID).Scan(&runs, &items); err != nil {
		return 0, 0, fmt.Errorf("count affected processing work: %w", err)
	}
	return runs, items, nil
}

func processingDecision(compiled *CompiledSelection, path string, generalIncluded bool) (ProcessingSelectionDecision, error) {
	decision, err := compiled.Decide(path)
	if err != nil {
		return ProcessingSelectionDecision{}, err
	}
	result := ProcessingSelectionDecision{SelectionDecision: decision, GeneralIncluded: generalIncluded, PurposeIncluded: decision.Included}
	result.Included = generalIncluded && decision.Included
	if !result.Included {
		result.Action = SelectionExclude
	}
	return result, nil
}

func (coordinator *Coordinator) PreviewProcessingSelection(ctx context.Context, session identity.Session, bindingID string, purpose ProcessingPurpose, input PreviewSelectionInput) (ProcessingSelectionPreview, error) {
	if !validProcessingTarget(bindingID, purpose) || len(input.Samples) > maximumPreviewSelectionSamples || (strings.TrimSpace(input.PolicyID) == "") == (input.Definition == nil) {
		return ProcessingSelectionPreview{}, ErrInvalidInput
	}
	tx, err := coordinator.repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return ProcessingSelectionPreview{}, fmt.Errorf("begin processing preview: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	authorization, err := coordinator.repository.authorizeSelection(ctx, tx, session, bindingID, false)
	if err != nil {
		return ProcessingSelectionPreview{}, err
	}
	var compiled *CompiledSelection
	var policyID string
	if input.Definition != nil {
		definition, normalizeErr := normalizeSelectionDefinition(*input.Definition)
		if normalizeErr != nil {
			return ProcessingSelectionPreview{}, normalizeErr
		}
		compiled, err = CompileSelection(definition)
	} else {
		policyID = strings.ToLower(strings.TrimSpace(input.PolicyID))
		if !uuidPattern.MatchString(policyID) {
			return ProcessingSelectionPreview{}, ErrInvalidInput
		}
		_, compiled, err = loadProcessingPolicy(ctx, tx, bindingID, purpose, policyID)
	}
	if err != nil {
		return ProcessingSelectionPreview{}, err
	}
	generalPolicy, err := loadSelectionPolicy(ctx, tx, bindingID, authorization.ActivePolicyID)
	if err != nil {
		return ProcessingSelectionPreview{}, err
	}
	general, err := compileStoredSelection(generalPolicy)
	if err != nil {
		return ProcessingSelectionPreview{}, err
	}
	result := ProcessingSelectionPreview{PolicyID: policyID, Definition: compiled.Definition(), Digest: compiled.Digest(), CallerDecisions: make([]ProcessingSelectionDecision, 0, len(input.Samples)), InventorySamples: make([]ProcessingSelectionPreviewPath, 0)}
	for _, path := range input.Samples {
		generalDecision, err := general.Decide(path)
		if err != nil {
			return ProcessingSelectionPreview{}, err
		}
		decision, err := processingDecision(compiled, path, generalDecision.Included)
		if err != nil {
			return ProcessingSelectionPreview{}, err
		}
		result.CallerDecisions = append(result.CallerDecisions, decision)
	}
	head, err := readProcessingHead(ctx, tx, bindingID, purpose)
	if err != nil {
		return ProcessingSelectionPreview{}, err
	}
	var previous *CompiledSelection
	if head.PolicyID != "" {
		_, previous, err = loadProcessingPolicy(ctx, tx, bindingID, purpose, head.PolicyID)
		if err != nil {
			return ProcessingSelectionPreview{}, err
		}
	}
	if err := previewProcessingInventory(ctx, tx, authorization, compiled, previous, &result); err != nil {
		return ProcessingSelectionPreview{}, err
	}
	result.AffectedRuns, result.AffectedItems, err = processingEffects(ctx, tx, bindingID, purpose)
	if err != nil {
		return ProcessingSelectionPreview{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ProcessingSelectionPreview{}, fmt.Errorf("commit processing preview: %w", err)
	}
	return result, nil
}

func previewProcessingInventory(ctx context.Context, tx pgx.Tx, authorization selectionAuthorization, compiled, previous *CompiledSelection, result *ProcessingSelectionPreview) error {
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM carlina.source_objects WHERE source_binding_id=$1::uuid AND state='active' AND mutation_state='active'`, authorization.SourceBindingID).Scan(&result.InventoryTotal); err != nil {
		return fmt.Errorf("count processing preview inventory: %w", err)
	}
	rows, err := tx.Query(ctx, `SELECT object.source_object_id::text,object.path,COALESCE(decision.action='include',FALSE)
		FROM carlina.source_objects object LEFT JOIN carlina.source_selection_decisions decision
		ON decision.source_object_id=object.source_object_id AND decision.source_binding_id=object.source_binding_id AND decision.policy_id=$2::uuid
		WHERE object.source_binding_id=$1::uuid AND object.state='active' AND object.mutation_state='active'
		ORDER BY object.path,object.source_object_id LIMIT $3`, authorization.SourceBindingID, authorization.ActivePolicyID, maximumPreviewSelectionObjects)
	if err != nil {
		return fmt.Errorf("list processing preview inventory: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var objectID, absolute string
		var general bool
		if err := rows.Scan(&objectID, &absolute, &general); err != nil {
			return fmt.Errorf("scan processing preview inventory: %w", err)
		}
		path, err := selectionRelativePath(authorization, absolute)
		if err != nil {
			return ErrConflict
		}
		decision, err := processingDecision(compiled, path, general)
		if err != nil {
			return ErrConflict
		}
		wasIncluded := general
		if previous != nil {
			prior, err := previous.Decide(path)
			if err != nil {
				return ErrConflict
			}
			wasIncluded = general && prior.Included
		}
		previousAction := SelectionExclude
		if wasIncluded {
			previousAction = SelectionInclude
		}
		result.Evaluation.Evaluated++
		if decision.Included {
			result.Evaluation.Included++
		} else {
			result.Evaluation.Excluded++
		}
		if wasIncluded != decision.Included {
			result.Evaluation.Changed++
			if wasIncluded {
				result.Evaluation.Hidden++
			} else {
				result.Evaluation.Reactivated++
			}
		}
		if len(result.InventorySamples) < maximumPreviewSelectionPaths {
			result.InventorySamples = append(result.InventorySamples, ProcessingSelectionPreviewPath{SourceObjectID: objectID, Decision: decision, PreviousAction: previousAction})
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate processing preview inventory: %w", err)
	}
	result.Evaluation.Truncated = int64(result.Evaluation.Evaluated) < result.InventoryTotal
	return nil
}
