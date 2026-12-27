package capturedate

import (
	"errors"
	"testing"
	"time"
)

func TestDeriveInstantRequiresExplicitCivilTimeAndOffset(t *testing.T) {
	local, resolved, err := deriveInstant("2026-08-20T12:34:56", 120, OperationSet)
	if err != nil {
		t.Fatal(err)
	}
	if got := local.Format(dateLayout); got != "2026-08-20T12:34:56" {
		t.Fatalf("local = %q", got)
	}
	if want := time.Date(2026, 8, 20, 10, 34, 56, 0, time.UTC); !resolved.Equal(want) {
		t.Fatalf("resolved = %s, want %s", resolved, want)
	}
	for _, input := range []struct {
		local  string
		offset int
	}{
		{local: "2026-08-20T12:34:56Z", offset: 120},
		{local: "0000-08-20T12:34:56", offset: 120},
		{local: "2026-02-30T12:34:56", offset: 120},
		{local: "2026-08-20T12:34:56", offset: 841},
		{local: "2026-08-20T12:34:56", offset: -841},
	} {
		if _, _, err := deriveInstant(input.local, input.offset, OperationSet); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("deriveInstant(%q, %d) error = %v, want invalid input", input.local, input.offset, err)
		}
	}
	if local, resolved, err := deriveInstant("", 0, OperationClear); err != nil || !local.IsZero() || !resolved.IsZero() {
		t.Fatalf("clear derivation = local=%s resolved=%s err=%v", local, resolved, err)
	}
}

func TestNormalizeIdempotencyKeyRejectsUnsafeOrOversizedValues(t *testing.T) {
	for _, value := range []string{"", "\nunsafe", "\x00unsafe", string(make([]byte, maximumIdempotencyKey+1))} {
		if _, err := normalizeIdempotencyKey(value); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("normalizeIdempotencyKey(%q) error = %v", value, err)
		}
	}
	if got, err := normalizeIdempotencyKey("  review-42  "); err != nil || got != "review-42" {
		t.Fatalf("normalizeIdempotencyKey() = %q, %v", got, err)
	}
}

func TestCommandDigestBindsRevisionGenerationAndOperation(t *testing.T) {
	base := Input{AssetID: "00000000-0000-4000-8000-000000000001", RevisionID: "00000000-0000-4000-8000-000000000002", ExpectedGeneration: 3, Operation: OperationSet, CapturedLocal: "2026-08-20T12:34:56", OffsetMinutes: 120}
	if commandDigest(base) == commandDigest(Input{AssetID: base.AssetID, RevisionID: base.RevisionID, ExpectedGeneration: 4, Operation: base.Operation, CapturedLocal: base.CapturedLocal, OffsetMinutes: base.OffsetMinutes}) {
		t.Fatal("generation was not bound into command digest")
	}
	if commandDigest(base) == commandDigest(Input{AssetID: base.AssetID, RevisionID: base.RevisionID, ExpectedGeneration: base.ExpectedGeneration, Operation: OperationClear}) {
		t.Fatal("operation was not bound into command digest")
	}
}
