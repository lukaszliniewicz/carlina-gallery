package analysis

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestApprovedSourceProcessingScopeJSON(t *testing.T) {
	var previous approvedSource
	if err := json.Unmarshal([]byte(`{"id":"binding","policy_id":"general","selection":1,"authority":1,"kind":"local_readonly"}`), &previous); err != nil {
		t.Fatal(err)
	}
	if previous.ProcessingGeneration != 0 || previous.ProcessingPolicyID != "" {
		t.Fatalf("old grant scope defaults = generation %d policy %q", previous.ProcessingGeneration, previous.ProcessingPolicyID)
	}
	encoded, err := json.Marshal(previous)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"processing_generation":0`) || strings.Contains(string(encoded), `"processing_policy_id"`) {
		t.Fatalf("default scope JSON = %s", encoded)
	}

	current := approvedSource{ID: "binding", ProcessingGeneration: 3, ProcessingPolicyID: "purpose-policy"}
	encoded, err = json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"processing_generation":3`) || !strings.Contains(string(encoded), `"processing_policy_id":"purpose-policy"`) {
		t.Fatalf("active scope JSON = %s", encoded)
	}
}

func TestProcessingEligibilityInputValidation(t *testing.T) {
	uuid := func(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012x", n) }
	valid := ProcessingEligibilityInput{LibraryID: uuid(1)}
	if err := validateProcessingEligibilityInput(valid); err != nil {
		t.Fatalf("empty selection should be valid: %v", err)
	}

	cases := []struct {
		name  string
		input ProcessingEligibilityInput
	}{
		{name: "invalid library", input: ProcessingEligibilityInput{LibraryID: "not-a-uuid"}},
		{name: "invalid asset", input: ProcessingEligibilityInput{LibraryID: uuid(1), AssetIDs: []string{"not-a-uuid"}}},
		{name: "duplicate asset", input: ProcessingEligibilityInput{LibraryID: uuid(1), AssetIDs: []string{uuid(2), uuid(2)}}},
		{name: "invalid source", input: ProcessingEligibilityInput{LibraryID: uuid(1), SourceBindingIDs: []string{"not-a-uuid"}}},
		{name: "duplicate source", input: ProcessingEligibilityInput{LibraryID: uuid(1), SourceBindingIDs: []string{uuid(2), uuid(2)}}},
	}
	tooManyAssets := ProcessingEligibilityInput{LibraryID: uuid(1)}
	for index := 2; index < 103; index++ {
		tooManyAssets.AssetIDs = append(tooManyAssets.AssetIDs, uuid(index))
	}
	cases = append(cases, struct {
		name  string
		input ProcessingEligibilityInput
	}{name: "asset limit", input: tooManyAssets})
	tooManySources := ProcessingEligibilityInput{LibraryID: uuid(1)}
	for index := 2; index < 67; index++ {
		tooManySources.SourceBindingIDs = append(tooManySources.SourceBindingIDs, uuid(index))
	}
	cases = append(cases, struct {
		name  string
		input ProcessingEligibilityInput
	}{name: "source limit", input: tooManySources})

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if err := validateProcessingEligibilityInput(test.input); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("validation error = %v, want ErrInvalidInput", err)
			}
		})
	}
}
