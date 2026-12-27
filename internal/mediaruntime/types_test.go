package mediaruntime

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestProfileAndCapabilityDigestsAreCanonicalAndBounded(t *testing.T) {
	t.Parallel()
	input := ProfileInput{MediaStackIdentity: "galleryd.media.test-v1", Limits: Limits{
		MaximumInspectionSourceBytes: DefaultMaximumInspectionSourceBytes,
		MaximumSourcePixels:          DefaultMaximumSourcePixels,
		MaximumSourceDimension:       DefaultMaximumSourceDimension,
		MaximumDerivativeBytes:       DefaultMaximumDerivativeBytes,
		MaximumDecodeBytes:           DefaultMaximumDecodeBytes,
		MaximumActiveMediaJobs:       DefaultMaximumActiveMediaJobs,
		MaximumNativeThreadsPerJob:   DefaultMaximumNativeThreadsPerJob,
	}}
	first, err := ProfileDigest(input)
	if err != nil || !validDigest(first) {
		t.Fatalf("ProfileDigest() = %q, %v", first, err)
	}
	second, err := ProfileDigest(input)
	if err != nil || first != second {
		t.Fatalf("ProfileDigest repeat = %q, %v; want %q", second, err, first)
	}
	input.Limits.MaximumActiveMediaJobs = 1
	changed, err := ProfileDigest(input)
	if err != nil || changed == first {
		t.Fatalf("changed ProfileDigest() = %q, %v; want a distinct digest", changed, err)
	}
	input.Limits.MaximumActiveMediaJobs = DefaultMaximumActiveMediaJobs
	input.Limits.MaximumNativeThreadsPerJob = 2
	nativeChanged, err := ProfileDigest(input)
	if err != nil || nativeChanged == first {
		t.Fatalf("native-thread ProfileDigest() = %q, %v; want a distinct digest", nativeChanged, err)
	}
	input.Limits.MaximumNativeThreadsPerJob = DefaultMaximumNativeThreadsPerJob
	input.Limits.MaximumInspectionSourceBytes = 1 << 40
	if _, err := ProfileDigest(input); err != nil {
		t.Fatalf("maximum source inspection limit rejected: %v", err)
	}
	input.Limits.MaximumInspectionSourceBytes++
	if _, err := ProfileDigest(input); err != ErrInvalidInput {
		t.Fatalf("oversized source inspection limit error = %v, want ErrInvalidInput", err)
	}
}

func TestCapabilityDigestBindsArtifactProof(t *testing.T) {
	t.Parallel()
	profileDigest := strings.Repeat("a", 64)
	facts := CapabilityFacts{ReleaseSuiteSuccess: true, JPEGQualified: true}
	first, err := CapabilityDigest(profileDigest, "galleryd.media.test-v1", strings.Repeat("b", 64), facts)
	if err != nil {
		t.Fatalf("CapabilityDigest(first proof) error = %v", err)
	}
	second, err := CapabilityDigest(profileDigest, "galleryd.media.test-v1", strings.Repeat("c", 64), facts)
	if err != nil || first == second {
		t.Fatalf("CapabilityDigest(changed proof) = %q, %v; want distinct digest", second, err)
	}
	missing, err := CapabilityDigest(profileDigest, "galleryd.media.test-v1", "", facts)
	if err != nil || missing == first {
		t.Fatalf("CapabilityDigest(missing proof) = %q, %v; want distinct error-observation digest", missing, err)
	}
	if _, err := CapabilityDigest(profileDigest, "galleryd.media.test-v1", "NOT-A-DIGEST", facts); err != ErrInvalidInput {
		t.Fatalf("CapabilityDigest(malformed proof) error = %v, want ErrInvalidInput", err)
	}
}

func TestValidationInputRequiresProofOnlyForSuccessfulObservations(t *testing.T) {
	t.Parallel()
	input := ValidationInput{
		ProfileID: "00000000-0000-4000-8000-000000000001", ExpectedMediaStackIdentity: "galleryd.media.test-v1",
		Status: "ok", ArtifactDigest: strings.Repeat("a", 64), Facts: CapabilityFacts{
			ReleaseSuiteSuccess: true, JPEGQualified: true, WebPQualified: true, AVIFQualified: true,
			JPEGXLQualified: true, ICCQualified: true, RAWQualified: true,
		},
	}
	if !input.valid() {
		t.Fatal("valid successful validation input rejected")
	}
	for _, proof := range []string{"", "not-hex", strings.Repeat("A", 64)} {
		input.ArtifactDigest = proof
		if input.valid() {
			t.Fatalf("successful validation accepted artifact digest %q", proof)
		}
	}
	input.Status, input.ArtifactDigest, input.Facts = "error", "", CapabilityFacts{}
	if !input.valid() {
		t.Fatal("failed validation without proof rejected")
	}
	input.ArtifactDigest = strings.Repeat("b", 64)
	if !input.valid() {
		t.Fatal("failed validation with valid proof rejected")
	}
	input.ArtifactDigest = "not-hex"
	if input.valid() {
		t.Fatal("failed validation accepted malformed artifact digest")
	}
}

func TestStatusJSONNeverExposesInternalAuthorityWhileInactive(t *testing.T) {
	t.Parallel()
	encoded, err := json.Marshal(Status{State: "inactive", RestartRequired: true})
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	for _, forbidden := range []string{"profile_id", "digest", "stack_identity", "limits", "capabilities"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("inactive status %s exposes %q", text, forbidden)
		}
	}
	if text != `{"state":"inactive","activation_generation":0,"restart_required":true}` {
		t.Fatalf("inactive status = %s", text)
	}
}

func TestSnapshotJSONIsRedacted(t *testing.T) {
	t.Parallel()
	proof := strings.Repeat("d", 64)
	snapshot := Snapshot{ActivationGeneration: 7, Profile: Profile{ProfileID: "private"}, ArtifactDigest: proof, CapabilityDigest: strings.Repeat("a", 64)}
	encoded, err := json.Marshal(snapshot)
	if err != nil || string(encoded) != `{}` {
		t.Fatalf("Snapshot JSON = %s, %v; want {}", encoded, err)
	}
	for _, formatted := range []string{snapshot.String(), fmt.Sprintf("%#v", snapshot)} {
		if strings.Contains(formatted, proof) {
			t.Fatalf("Snapshot formatting leaked artifact proof: %s", formatted)
		}
	}
}

func TestValidationJSONIsRedacted(t *testing.T) {
	t.Parallel()
	encoded, err := json.Marshal(Validation{
		ValidationID: 9, ProfileID: "private", ProfileDigest: strings.Repeat("b", 64),
		MediaStackIdentity: "private-stack", ArtifactDigest: strings.Repeat("d", 64), CapabilityDigest: strings.Repeat("c", 64),
	})
	if err != nil || string(encoded) != `{}` {
		t.Fatalf("Validation JSON = %s, %v; want {}", encoded, err)
	}
	inputJSON, err := json.Marshal(ValidationInput{ArtifactDigest: strings.Repeat("e", 64)})
	if err != nil || strings.Contains(string(inputJSON), strings.Repeat("e", 64)) {
		t.Fatalf("ValidationInput JSON leaked artifact proof: %s, %v", inputJSON, err)
	}
}
