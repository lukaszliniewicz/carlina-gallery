package analysis

import (
	"context"
	"errors"
	"sort"
)

// ProcessingEligibilityInput describes the caller's current source and asset
// selection. It does not create or persist disclosure approval.
type ProcessingEligibilityInput struct {
	LibraryID        string   `json:"library_id"`
	AssetIDs         []string `json:"asset_ids"`
	SourceBindingIDs []string `json:"source_binding_ids"`
	AllowManaged     bool     `json:"allow_managed"`
}

// ProcessingEligibility lists selected assets that pass current metadata
// authority checks for visual analysis.
type ProcessingEligibility struct {
	EligibleAssetIDs []string `json:"eligible_asset_ids"`
}

func validateProcessingEligibilityInput(input ProcessingEligibilityInput) error {
	if !ValidUUID(input.LibraryID) || len(input.AssetIDs) > 100 || len(input.SourceBindingIDs) > 64 {
		return ErrInvalidInput
	}
	for _, values := range [][]string{input.AssetIDs, input.SourceBindingIDs} {
		seen := make(map[string]struct{}, len(values))
		for _, value := range values {
			if !ValidUUID(value) {
				return ErrInvalidInput
			}
			if _, exists := seen[value]; exists {
				return ErrInvalidInput
			}
			seen[value] = struct{}{}
		}
	}
	return nil
}

// EligibleAssets reports which selected assets currently pass source,
// attachment, general selection and visual-analysis-purpose checks. It reads
// metadata only; Create remains responsible for authoritative run creation.
func (s *directService) EligibleAssets(ctx context.Context, actor HumanActor, input ProcessingEligibilityInput) (ProcessingEligibility, error) {
	if s == nil || s.repo == nil {
		return ProcessingEligibility{}, ErrInvalidInput
	}
	if err := validateProcessingEligibilityInput(input); err != nil {
		return ProcessingEligibility{}, err
	}

	tx, err := begin(ctx, s.repo)
	if err != nil {
		return ProcessingEligibility{}, err
	}
	defer end(tx)
	if err = lockDirectHuman(ctx, tx, actor, input.LibraryID, true); err != nil {
		return ProcessingEligibility{}, err
	}

	sourceIDs := append([]string(nil), input.SourceBindingIDs...)
	sort.Strings(sourceIDs)
	sources := make([]approvedSource, 0, len(sourceIDs))
	for _, id := range sourceIDs {
		approved, readErr := readSource(ctx, tx, actor.UserID, input.LibraryID, id)
		if readErr != nil {
			return ProcessingEligibility{}, readErr
		}
		sources = append(sources, approved)
	}

	grant := grant{
		AccessContext: AccessContext{LibraryID: input.LibraryID},
		UserID:        actor.UserID,
		AllowManaged:  input.AllowManaged,
		Sources:       sources,
	}
	assetIDs := append([]string(nil), input.AssetIDs...)
	sort.Strings(assetIDs)
	eligible := make(map[string]struct{}, len(assetIDs))
	for _, id := range assetIDs {
		if lockErr := lockAsset(ctx, tx, grant, id); lockErr != nil {
			if errors.Is(lockErr, ErrAccessDenied) {
				continue
			}
			return ProcessingEligibility{}, lockErr
		}
		eligible[id] = struct{}{}
	}
	if err = commit(ctx, tx); err != nil {
		return ProcessingEligibility{}, err
	}

	result := ProcessingEligibility{EligibleAssetIDs: make([]string, 0, len(eligible))}
	for _, id := range input.AssetIDs {
		if _, ok := eligible[id]; ok {
			result.EligibleAssetIDs = append(result.EligibleAssetIDs, id)
		}
	}
	return result, nil
}
