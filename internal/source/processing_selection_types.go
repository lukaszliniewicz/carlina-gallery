package source

import "time"

// ProcessingPurpose separates folder processing choices from source visibility.
type ProcessingPurpose string

const (
	ProcessingEmbedding      ProcessingPurpose = "embedding"
	ProcessingVisualAnalysis ProcessingPurpose = "visual_analysis"
)

func ValidProcessingPurpose(value string) bool {
	return value == string(ProcessingEmbedding) || value == string(ProcessingVisualAnalysis)
}

// ProcessingSelectionSnapshot is a scope witness, not principal or disclosure authorization.
type ProcessingSelectionSnapshot struct {
	SourceBindingID string            `json:"source_binding_id"`
	Purpose         ProcessingPurpose `json:"purpose"`
	Generation      int64             `json:"generation"`
	PolicyID        string            `json:"policy_id,omitempty"`
}

type ProcessingSelectionState struct {
	SourceBindingID     string                   `json:"source_binding_id"`
	Purpose             ProcessingPurpose        `json:"purpose"`
	State               string                   `json:"state"`
	SelectionGeneration int64                    `json:"selection_generation"`
	ActivePolicy        *SelectionPolicyVersion  `json:"active_policy"`
	Policies            []SelectionPolicyVersion `json:"policies"`
	ActivatedAt         *time.Time               `json:"activated_at,omitempty"`
}

type ActivateProcessingSelectionInput struct {
	PolicyID           string `json:"policy_id,omitempty"`
	FollowGeneral      bool   `json:"follow_general,omitempty"`
	ExpectedGeneration int64  `json:"expected_generation"`
}

type ProcessingSelectionActivationResult struct {
	State         ProcessingSelectionState `json:"state"`
	Activated     bool                     `json:"activated"`
	AffectedRuns  int64                    `json:"affected_runs"`
	AffectedItems int64                    `json:"affected_items"`
}

// ProcessingSelectionDecision reports the effective intersection; WinningRule belongs to the purpose policy.
type ProcessingSelectionDecision struct {
	SelectionDecision
	GeneralIncluded bool `json:"general_included"`
	PurposeIncluded bool `json:"purpose_included"`
}

type ProcessingSelectionPreviewPath struct {
	SourceObjectID string                      `json:"source_object_id,omitempty"`
	Decision       ProcessingSelectionDecision `json:"decision"`
	PreviousAction SelectionAction             `json:"previous_action"`
}

type ProcessingSelectionPreview struct {
	PolicyID         string                           `json:"policy_id,omitempty"`
	Definition       SelectionDefinition              `json:"definition"`
	Digest           string                           `json:"digest"`
	CallerDecisions  []ProcessingSelectionDecision    `json:"caller_decisions"`
	InventorySamples []ProcessingSelectionPreviewPath `json:"inventory_samples"`
	Evaluation       SelectionEvaluation              `json:"evaluation"`
	InventoryTotal   int64                            `json:"inventory_total"`
	AffectedRuns     int64                            `json:"affected_runs"`
	AffectedItems    int64                            `json:"affected_items"`
}
