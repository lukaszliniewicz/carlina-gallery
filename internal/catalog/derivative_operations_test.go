package catalog

import (
	"database/sql"
	"testing"
)

func TestDerivativeAttemptMatchesScopeRejectsNullableHistoricalScope(t *testing.T) {
	t.Parallel()
	scope := derivativePolicyScope{BindingID: "12345678-1234-4000-8000-000000000001", Generation: 2}
	if derivativeAttemptMatchesScope(sql.NullString{}, sql.NullInt64{}, scope) {
		t.Fatal("nullable historical policy scope was reusable")
	}
	if derivativeAttemptMatchesScope(sql.NullString{String: scope.BindingID, Valid: true}, sql.NullInt64{}, scope) {
		t.Fatal("partially nullable historical policy scope was reusable")
	}
	if !derivativeAttemptMatchesScope(sql.NullString{String: scope.BindingID, Valid: true}, sql.NullInt64{Int64: scope.Generation, Valid: true}, scope) {
		t.Fatal("exact policy scope was not reusable")
	}
}

func TestCanonicalDerivativeOperationDigestIncludesOrderedTargetIdentity(t *testing.T) {
	t.Parallel()

	plan := []derivativeVariant{
		{
			ID: "12345678-1234-4000-8000-000000000001", RecipeKey: "catalogue", FormatKey: "jpeg",
			ServiceLevel: "immediate_catalogue", Priority: 700,
		},
		{
			ID: "12345678-1234-4000-8000-000000000002", RecipeKey: "screen", FormatKey: "avif",
			ServiceLevel: "browsing", Priority: 400,
		},
	}
	digest, err := canonicalDerivativeOperationDigest(plan)
	if err != nil {
		t.Fatal(err)
	}
	const want = "56249dc3bdfa45f42ad26943a602b77e13d7e69313a36167dcfe539b5535ff16"
	if digest != want {
		t.Fatalf("canonical derivative operation digest = %q, want %q", digest, want)
	}

	reordered := []derivativeVariant{plan[1], plan[0]}
	changed, err := canonicalDerivativeOperationDigest(reordered)
	if err != nil {
		t.Fatal(err)
	}
	if changed == digest {
		t.Fatal("reordered planner targets retained the same digest")
	}
	plan[1].Priority++
	changed, err = canonicalDerivativeOperationDigest(plan)
	if err != nil {
		t.Fatal(err)
	}
	if changed == digest {
		t.Fatal("changed target priority retained the same digest")
	}
}

func TestDerivativeOperationMemoryEstimateBoundsAndChecksOverflow(t *testing.T) {
	t.Parallel()

	bytes, mib, err := derivativeOperationMemoryEstimate(6000, 4000)
	if err != nil {
		t.Fatal(err)
	}
	if bytes != 728_870_912 || mib != 696 {
		t.Fatalf("6000x4000 memory estimate = %d bytes / %d MiB, want 728870912 / 696", bytes, mib)
	}
	bytes, mib, err = derivativeOperationMemoryEstimate(100_000, 100_000)
	if err != nil {
		t.Fatal(err)
	}
	if bytes != 2_684_354_560 || mib != 2560 {
		t.Fatalf("capped memory estimate = %d bytes / %d MiB, want 2684354560 / 2560", bytes, mib)
	}
	maximumInt := int(^uint(0) >> 1)
	if _, _, err := derivativeOperationMemoryEstimate(maximumInt, 2); err == nil {
		t.Fatal("overflowing corrected dimensions were accepted")
	}
}
