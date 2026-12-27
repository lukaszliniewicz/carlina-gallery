package source

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ReadProcessingSelectionTx locks the binding before reading the purpose head.
// Callers retain all principal, disclosure, attachment, revision and lease checks.
func ReadProcessingSelectionTx(ctx context.Context, tx pgx.Tx, bindingID string, purpose ProcessingPurpose) (ProcessingSelectionSnapshot, error) {
	if !uuidPattern.MatchString(bindingID) || !ValidProcessingPurpose(string(purpose)) {
		return ProcessingSelectionSnapshot{}, ErrInvalidInput
	}
	var authorization selectionAuthorization
	err := tx.QueryRow(ctx, `SELECT binding.kind, binding.root_reference, COALESCE(binding.local_root_path, '')
		FROM carlina.source_bindings binding
		JOIN carlina.source_selection_policies policy ON policy.policy_id=binding.active_policy_id AND policy.source_binding_id=binding.source_binding_id
		WHERE binding.source_binding_id=$1::uuid AND binding.state='active'
		AND binding.selection_generation>0 AND binding.authority_revision>0
		AND binding.kind IN ('nextcloud_dav','local_readonly')
		FOR SHARE OF binding`, bindingID).Scan(&authorization.Kind, &authorization.RootPath, &authorization.LocalRootPath)
	if errors.Is(err, pgx.ErrNoRows) {
		return ProcessingSelectionSnapshot{}, ErrConflict
	}
	if err != nil {
		return ProcessingSelectionSnapshot{}, fmt.Errorf("read processing source binding: %w", err)
	}
	root := authorization.RootPath
	if authorization.Kind == "local_readonly" {
		root = authorization.LocalRootPath
	}
	if _, err := selectionRelativePath(authorization, root); err != nil {
		return ProcessingSelectionSnapshot{}, ErrConflict
	}
	return readProcessingHead(ctx, tx, bindingID, purpose)
}

func readProcessingHead(ctx context.Context, tx pgx.Tx, bindingID string, purpose ProcessingPurpose) (ProcessingSelectionSnapshot, error) {
	snapshot := ProcessingSelectionSnapshot{SourceBindingID: bindingID, Purpose: purpose}
	var validPolicy bool
	err := tx.QueryRow(ctx, `SELECT head.generation, COALESCE(head.active_policy_id::text,''),
		(head.active_policy_id IS NULL OR policy.policy_id IS NOT NULL)
		FROM carlina.source_processing_bindings head
		LEFT JOIN carlina.source_processing_policies policy ON policy.policy_id=head.active_policy_id
		AND policy.source_binding_id=head.source_binding_id AND policy.purpose=head.purpose
		WHERE head.source_binding_id=$1::uuid AND head.purpose=$2`, bindingID, purpose).Scan(&snapshot.Generation, &snapshot.PolicyID, &validPolicy)
	if errors.Is(err, pgx.ErrNoRows) {
		return snapshot, nil
	}
	if err != nil {
		return ProcessingSelectionSnapshot{}, fmt.Errorf("read processing selection head: %w", err)
	}
	if snapshot.Generation < 1 || !validPolicy {
		return ProcessingSelectionSnapshot{}, ErrConflict
	}
	return snapshot, nil
}

// ProcessingAssetEligibleTx checks attached-source scope only. It deliberately
// cannot authorize managed assets or replace CurrentAssetSourceVisibilitySQL.
func ProcessingAssetEligibleTx(ctx context.Context, tx pgx.Tx, assetID, libraryID string, snapshot ProcessingSelectionSnapshot) (bool, error) {
	if !uuidPattern.MatchString(assetID) || !uuidPattern.MatchString(libraryID) || snapshot.Generation < 0 ||
		(snapshot.PolicyID != "" && !uuidPattern.MatchString(snapshot.PolicyID)) {
		return false, ErrInvalidInput
	}
	current, err := ReadProcessingSelectionTx(ctx, tx, snapshot.SourceBindingID, snapshot.Purpose)
	if errors.Is(err, ErrConflict) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if current != snapshot {
		return false, nil
	}
	var authorization selectionAuthorization
	var absolute, generalPath string
	err = tx.QueryRow(ctx, `SELECT binding.kind, binding.root_reference, COALESCE(binding.local_root_path,''), object.path, decision.normalized_path
		FROM carlina.source_bindings binding
		JOIN carlina.source_assets attached ON attached.source_binding_id=binding.source_binding_id AND attached.library_id=binding.library_id
		JOIN carlina.assets asset ON asset.asset_id=attached.asset_id AND asset.library_id=attached.library_id
		JOIN carlina.source_objects object ON object.source_object_id=attached.source_object_id
		AND object.source_binding_id=attached.source_binding_id AND object.library_id=attached.library_id
		AND object.source_grant_id IS NOT DISTINCT FROM attached.source_grant_id
		AND object.connector_account_id IS NOT DISTINCT FROM attached.connector_account_id
		JOIN carlina.source_selection_decisions decision ON decision.source_binding_id=binding.source_binding_id
		AND decision.source_object_id=object.source_object_id AND decision.policy_id=binding.active_policy_id
		WHERE binding.source_binding_id=$1::uuid AND binding.library_id=$2::uuid AND attached.asset_id=$3::uuid
		AND binding.state='active' AND object.state='active' AND object.mutation_state='active'
		AND asset.state='active' AND decision.action='include'
		FOR SHARE OF attached, object, asset`, snapshot.SourceBindingID, libraryID, assetID).Scan(&authorization.Kind, &authorization.RootPath, &authorization.LocalRootPath, &absolute, &generalPath)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read processing source object: %w", err)
	}
	path, err := selectionRelativePath(authorization, absolute)
	if err != nil {
		return false, ErrConflict
	}
	if generalPath != path {
		return false, nil
	}
	if snapshot.PolicyID == "" {
		return true, nil
	}
	_, compiled, err := loadProcessingPolicy(ctx, tx, snapshot.SourceBindingID, snapshot.Purpose, snapshot.PolicyID)
	if err != nil {
		return false, err
	}
	decision, err := compiled.Decide(path)
	if err != nil {
		return false, ErrConflict
	}
	return decision.Included, nil
}

// LeftOut returns those of some photos that the folder rules of their sources leave
// out for a purpose. It takes no locks, so the answer is about this moment.
func LeftOut(ctx context.Context, tx pgx.Tx, purpose ProcessingPurpose, assetIDs []string) (map[string]bool, error) {
	type file struct{ Photo, Source, Policy, Path string }
	rows, _ := tx.Query(ctx, `
		SELECT attached.asset_id::text, binding.source_binding_id::text, rules.active_policy_id::text, COALESCE(decision.normalized_path, '')
		FROM carlina.source_processing_bindings AS rules
		JOIN carlina.source_bindings AS binding ON binding.source_binding_id = rules.source_binding_id
		JOIN carlina.source_assets AS attached ON attached.source_binding_id = rules.source_binding_id
		LEFT JOIN carlina.source_selection_decisions AS decision
		  ON decision.policy_id = binding.active_policy_id AND decision.source_object_id = attached.source_object_id
		WHERE rules.purpose = $1 AND rules.active_policy_id IS NOT NULL AND attached.asset_id = ANY($2::uuid[])`, purpose, assetIDs)
	files, err := pgx.CollectRows(rows, pgx.RowToStructByPos[file])
	if err != nil {
		return nil, fmt.Errorf("read the folders of photos: %w", err)
	}
	leftOut, policies := map[string]bool{}, map[string]*CompiledSelection{}
	for _, file := range files {
		policy, known := policies[file.Policy]
		if !known {
			if _, policy, err = loadProcessingPolicy(ctx, tx, file.Source, purpose, file.Policy); err != nil {
				return nil, err
			}
			policies[file.Policy] = policy
		}
		// A path that nobody knows is left out as well.
		if decision, err := policy.Decide(file.Path); err != nil || !decision.Included {
			leftOut[file.Photo] = true
		}
	}
	return leftOut, nil
}
