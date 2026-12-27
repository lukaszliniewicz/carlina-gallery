package catalog

import (
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
)

func TestNormalizedInspectionCaptureDateAcceptsClosedCandidateShapes(t *testing.T) {
	t.Parallel()

	local := time.Date(2026, 8, 4, 12, 34, 56, 125_000_000, time.UTC)
	resolved := time.Date(2026, 8, 4, 10, 34, 56, 125_000_000, time.UTC)
	offset := int16(120)
	for _, test := range []struct {
		name      string
		candidate *media.CaptureDateCandidate
	}{
		{name: "resolved", candidate: &media.CaptureDateCandidate{
			RuleVersion: media.CaptureDateRuleEXIFOriginalV1, Status: media.CaptureDateStatusResolved,
			CapturedLocal: &local, ResolvedAt: &resolved, OffsetMinutes: &offset,
		}},
		{name: "unresolved local", candidate: &media.CaptureDateCandidate{
			RuleVersion: media.CaptureDateRuleEXIFOriginalV1, Status: media.CaptureDateStatusUnresolvedLocal,
			CapturedLocal: &local,
		}},
		{name: "unresolved invalid offset", candidate: &media.CaptureDateCandidate{
			RuleVersion: media.CaptureDateRuleEXIFOriginalV1, Status: media.CaptureDateStatusUnresolvedLocal,
			CapturedLocal: &local, RejectionCode: media.CaptureDateRejectionOffsetInvalid,
		}},
		{name: "rejected date", candidate: &media.CaptureDateCandidate{
			RuleVersion: media.CaptureDateRuleEXIFOriginalV1, Status: media.CaptureDateStatusRejected,
			RejectionCode: media.CaptureDateRejectionDateTimeInvalid,
		}},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			inspection := inspectionWithCaptureCandidate(test.candidate)
			candidate, err := normalizedInspectionCaptureDate(inspection)
			if err != nil || candidate != test.candidate {
				t.Fatalf("normalizedInspectionCaptureDate() = %+v, %v", candidate, err)
			}
		})
	}
}

func TestNormalizedInspectionCaptureDateRejectsMalformedAndInconsistentCandidates(t *testing.T) {
	t.Parallel()

	local := time.Date(2026, 8, 4, 12, 34, 56, 0, time.UTC)
	resolved := time.Date(2026, 8, 4, 10, 34, 56, 0, time.UTC)
	offset := int16(120)
	for _, test := range []struct {
		name       string
		inspection media.Inspection
	}{
		{name: "wrong rule", inspection: inspectionWithCaptureCandidate(&media.CaptureDateCandidate{
			RuleVersion: "xmp-v1", Status: media.CaptureDateStatusResolved,
			CapturedLocal: &local, ResolvedAt: &resolved, OffsetMinutes: &offset,
		})},
		{name: "resolved missing offset", inspection: inspectionWithCaptureCandidate(&media.CaptureDateCandidate{
			RuleVersion: media.CaptureDateRuleEXIFOriginalV1, Status: media.CaptureDateStatusResolved,
			CapturedLocal: &local, ResolvedAt: &resolved,
		})},
		{name: "resolved instant disagrees with offset", inspection: inspectionWithCaptureCandidate(&media.CaptureDateCandidate{
			RuleVersion: media.CaptureDateRuleEXIFOriginalV1, Status: media.CaptureDateStatusResolved,
			CapturedLocal: &local, ResolvedAt: func() *time.Time {
				wrong := resolved.Add(time.Hour)
				return &wrong
			}(), OffsetMinutes: &offset,
		})},
		{name: "unresolved has instant", inspection: inspectionWithCaptureCandidate(&media.CaptureDateCandidate{
			RuleVersion: media.CaptureDateRuleEXIFOriginalV1, Status: media.CaptureDateStatusUnresolvedLocal,
			CapturedLocal: &local, ResolvedAt: &resolved,
		})},
		{name: "rejected leaks local", inspection: inspectionWithCaptureCandidate(&media.CaptureDateCandidate{
			RuleVersion: media.CaptureDateRuleEXIFOriginalV1, Status: media.CaptureDateStatusRejected,
			CapturedLocal: &local, RejectionCode: media.CaptureDateRejectionDateTimeInvalid,
		})},
		{name: "mirror mismatch", inspection: func() media.Inspection {
			candidate := &media.CaptureDateCandidate{
				RuleVersion: media.CaptureDateRuleEXIFOriginalV1, Status: media.CaptureDateStatusResolved,
				CapturedLocal: &local, ResolvedAt: &resolved, OffsetMinutes: &offset,
			}
			inspection := inspectionWithCaptureCandidate(candidate)
			wrong := int16(60)
			inspection.CapturedOffsetMinutes = &wrong
			return inspection
		}()},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if _, err := normalizedInspectionCaptureDate(test.inspection); err == nil {
				t.Fatal("normalizedInspectionCaptureDate() error = nil")
			}
		})
	}
}

func TestNormalizedInspectionCaptureDateSupportsOnlyExactLegacyWorkerCompatibility(t *testing.T) {
	t.Parallel()

	local := time.Date(2026, 8, 4, 12, 34, 56, 0, time.UTC)
	resolved := time.Date(2026, 8, 4, 10, 34, 56, 0, time.UTC)
	offset := int16(120)
	candidate, err := normalizedInspectionCaptureDate(media.Inspection{
		CapturedAt: &resolved, CapturedLocal: &local, CapturedOffsetMinutes: &offset,
	})
	if err != nil || candidate == nil || candidate.Status != media.CaptureDateStatusResolved || candidate.RuleVersion != media.CaptureDateRuleEXIFOriginalV1 {
		t.Fatalf("legacy worker compatibility = %+v, %v", candidate, err)
	}
	if _, err := normalizedInspectionCaptureDate(media.Inspection{CapturedAt: &resolved}); err == nil {
		t.Fatal("partial legacy worker facts error = nil")
	}
}

func TestNormalizedInspectionCaptureDateTreatsTheNewCandidateAsAuthoritativeWhenMirrorsAreAbsent(t *testing.T) {
	t.Parallel()

	local := time.Date(2026, 8, 4, 12, 34, 56, 0, time.UTC)
	candidate := &media.CaptureDateCandidate{
		RuleVersion: media.CaptureDateRuleEXIFOriginalV1, Status: media.CaptureDateStatusUnresolvedLocal,
		CapturedLocal: &local,
	}
	normalized, err := normalizedInspectionCaptureDate(media.Inspection{CaptureDate: candidate})
	if err != nil || normalized != candidate {
		t.Fatalf("candidate-only inspection = %+v, %v", normalized, err)
	}
}

func TestValidateInspectionCaptureWarningsRequiresExactRejectionMirror(t *testing.T) {
	t.Parallel()

	local := time.Date(2026, 8, 4, 12, 34, 56, 0, time.UTC)
	candidate := &media.CaptureDateCandidate{
		RuleVersion: media.CaptureDateRuleEXIFOriginalV1, Status: media.CaptureDateStatusUnresolvedLocal,
		CapturedLocal: &local, RejectionCode: media.CaptureDateRejectionOffsetInvalid,
	}
	matching := map[string]struct{}{media.CaptureDateRejectionOffsetInvalid: {}}
	if err := validateInspectionCaptureWarnings(candidate, matching); err != nil {
		t.Fatalf("matching warning error = %v", err)
	}
	if err := validateInspectionCaptureWarnings(candidate, map[string]struct{}{}); err == nil {
		t.Fatal("missing rejection warning error = nil")
	}
	if err := validateInspectionCaptureWarnings(nil, matching); err == nil {
		t.Fatal("orphan rejection warning error = nil")
	}
	wrong := map[string]struct{}{media.CaptureDateRejectionDateTimeInvalid: {}}
	if err := validateInspectionCaptureWarnings(candidate, wrong); err == nil {
		t.Fatal("mismatched rejection warning error = nil")
	}
}

func inspectionWithCaptureCandidate(candidate *media.CaptureDateCandidate) media.Inspection {
	inspection := media.Inspection{CaptureDate: candidate}
	if candidate == nil {
		return inspection
	}
	inspection.CapturedAt = candidate.ResolvedAt
	inspection.CapturedLocal = candidate.CapturedLocal
	inspection.CapturedOffsetMinutes = candidate.OffsetMinutes
	return inspection
}
