package identity

import (
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
)

func TestOriginValidationClaimTTLIncludesCompleteRemoteOperationWindow(t *testing.T) {
	t.Parallel()
	// CandidateGate permits one Poll plus three sequential VerifyAccount
	// requests at its two-minute request ceiling. Cleanup has its own
	// thirty-second bounded DELETE window, followed by a generous margin for
	// bounded local journal retries and final state writes.
	wantMinimum := 4*2*time.Minute + 30*time.Second + 90*time.Second
	if originValidationClaimTTL < wantMinimum {
		t.Fatalf("origin validation claim TTL = %s, want at least %s", originValidationClaimTTL, wantMinimum)
	}
}

func TestOriginValidationEnvelopeRequiresSameCanonicalOrigin(t *testing.T) {
	t.Parallel()
	valid := OriginValidationPollEnvelope{PollURL: "https://cloud.example.test/login/v2/poll", PollToken: []byte(strings.Repeat("p", 32))}
	if !validOriginValidationEnvelope(valid, "https://cloud.example.test") {
		t.Fatal("valid same-origin poll envelope was rejected")
	}
	for name, input := range map[string]OriginValidationPollEnvelope{
		"cross origin": {PollURL: "https://other.example.test/poll", PollToken: valid.PollToken},
		"query":        {PollURL: "https://cloud.example.test/poll?secret=no", PollToken: valid.PollToken},
		"short token":  {PollURL: valid.PollURL, PollToken: []byte("short")},
	} {
		t.Run(name, func(t *testing.T) {
			if validOriginValidationEnvelope(input, "https://cloud.example.test") {
				t.Fatal("unsafe poll envelope was accepted")
			}
		})
	}
}

func TestOriginValidationCandidateShape(t *testing.T) {
	t.Parallel()
	base := nextcloudorigin.CandidateFence{Fence: nextcloudorigin.Fence{
		OriginID:              "018f0c6e-6e55-7c68-91cc-9f50c5f09ba8",
		OriginRevisionID:      "018f0c6e-6e55-7c68-91cc-9f50c5f09ba9",
		LifecycleRevisionID:   "018f0c6e-6e55-7c68-91cc-9f50c5f09baa",
		LifecycleGeneration:   1,
		AuthorityGeneration:   1,
		AuthorityGenerationID: "018f0c6e-6e55-7c68-91cc-9f50c5f09bab",
		CanonicalOrigin:       "https://cloud.example.test",
		NetworkPolicy:         nextcloudorigin.NetworkPublic,
		State:                 nextcloudorigin.LifecycleStaged,
		ValidationState:       nextcloudorigin.ValidationUnvalidated,
	}}
	digest, err := nextcloudorigin.DefinitionDigest(base.CanonicalOrigin, base.NetworkPolicy)
	if err != nil {
		t.Fatal(err)
	}
	base.DefinitionDigest = digest
	base.AuthorityDigest = strings.Repeat("a", 64)
	if !validOriginValidationCandidate(base) {
		t.Fatal("valid unvalidated candidate was rejected")
	}
	base.ValidationID = 1
	if validOriginValidationCandidate(base) {
		t.Fatal("unvalidated candidate with fact ID was accepted")
	}
	base.ValidationState, base.ValidationID = nextcloudorigin.ValidationFailed, 1
	if !validOriginValidationCandidate(base) {
		t.Fatal("valid failed candidate was rejected")
	}
	base.AuthorityDigest = strings.Repeat("A", 64)
	if validOriginValidationCandidate(base) {
		t.Fatal("non-canonical digest was accepted")
	}
}
