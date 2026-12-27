package catalog

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
)

const derivativeNegotiationTestPolicyID = "00000000-0000-4000-8000-000000000701"

func TestDerivativePolicyDefinitionRowFailsClosedAndProjectsLegacy(t *testing.T) {
	t.Parallel()

	legacy, hasTyped, err := (derivativePolicyDefinitionRow{PolicyID: derivativeNegotiationTestPolicyID, PolicyVersion: 1}).policy()
	if err != nil || hasTyped || legacy.Version != 0 || legacy.PreferredBrowsingFormat != "" ||
		legacy.CatalogueFormat != "" || len(legacy.OnDemandFallbacks) != 0 {
		t.Fatalf("v1 sidecar row = %+v, hasTyped=%t, err=%v", legacy, hasTyped, err)
	}
	projection := derivativeNegotiationProjection(derivativepolicy.LegacyBrowserDerivativeNegotiation())
	if projection.PolicyVersion != 1 || strings.Join(projection.CatalogueFormats, ",") != "jxl,avif,jpeg" ||
		strings.Join(projection.BrowsingFormats, ",") != "jxl,avif,jpeg" {
		t.Fatalf("legacy browser projection = %+v", projection)
	}

	policy, hasTyped, err := recommendedDerivativePolicyDefinitionRow().policy()
	if err != nil || !hasTyped {
		t.Fatalf("valid v3 sidecar = %+v, hasTyped=%t, err=%v", policy, hasTyped, err)
	}
	negotiation, err := derivativepolicy.DeriveBrowserDerivativeNegotiation(policy)
	if err != nil {
		t.Fatal(err)
	}
	projection = derivativeNegotiationProjection(negotiation)
	if projection.PolicyVersion != 3 || strings.Join(projection.CatalogueFormats, ",") != "jpeg" ||
		strings.Join(projection.BrowsingFormats, ",") != "avif,jpeg" {
		t.Fatalf("v3 browser projection = %+v", projection)
	}

	missing := derivativePolicyDefinitionRow{PolicyID: derivativeNegotiationTestPolicyID, PolicyVersion: derivativepolicy.Version}
	if _, _, err := missing.policy(); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("missing v3 sidecar error = %v, want configuration conflict", err)
	}
	malformed := recommendedDerivativePolicyDefinitionRow()
	malformed.FallbackFormats = sql.NullString{String: "jpeg,avif", Valid: true}
	if _, _, err := malformed.policy(); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("malformed v3 sidecar error = %v, want configuration conflict", err)
	}
}

func TestBrowserRequestedFormatsIsStrictForV3AndNarrowForLegacy(t *testing.T) {
	t.Parallel()

	negotiation, err := derivativepolicy.DeriveBrowserDerivativeNegotiation(derivativepolicy.Recommended())
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name       string
		request    DerivativeRequest
		normalized []string
		want       string
		wantError  bool
	}{
		{
			name: "v3 allowed one", request: DerivativeRequest{Recipe: "screen", Formats: []string{"avif"}, ClientNegotiationVersion: 3},
			normalized: []string{"avif"}, want: "avif",
		},
		{
			name: "v3 disallowed", request: DerivativeRequest{Recipe: "screen", Formats: []string{"jxl"}, ClientNegotiationVersion: 3},
			normalized: []string{"jxl"}, wantError: true,
		},
		{
			name: "v3 fanout", request: DerivativeRequest{Recipe: "screen", Formats: []string{"avif", "jpeg"}, ClientNegotiationVersion: 3},
			normalized: []string{"avif", "jpeg"}, wantError: true,
		},
		{
			name: "legacy historic fanout becomes one jpeg", request: DerivativeRequest{Recipe: "screen", Formats: []string{"jxl", "avif", "jpeg"}},
			normalized: []string{"avif", "jpeg", "jxl"}, want: "jpeg",
		},
		{
			name: "stripped header keeps one allowed format", request: DerivativeRequest{Recipe: "screen", Formats: []string{"avif"}},
			normalized: []string{"avif"}, want: "avif",
		},
		{
			name: "legacy has no arbitrary efficient bypass", request: DerivativeRequest{Recipe: "screen", Formats: []string{"jxl"}},
			normalized: []string{"jxl"}, wantError: true,
		},
		{
			name: "old version", request: DerivativeRequest{Recipe: "screen", Formats: []string{"avif"}, ClientNegotiationVersion: 2},
			normalized: []string{"avif"}, wantError: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := browserRequestedV2Formats(test.request, test.normalized, negotiation)
			if test.wantError {
				if !errors.Is(err, ErrUnsupportedDerivativeVariant) {
					t.Fatalf("error = %v, want unsupported", err)
				}
				return
			}
			if err != nil || len(got) != 1 || got[0] != test.want {
				t.Fatalf("formats/error = %v/%v, want [%s]/nil", got, err, test.want)
			}
		})
	}
}

func TestDerivativeRequestPriorityIsClosedForV3AndPreservesV1(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name          string
		policyVersion int
		intent        *string
		want          int16
		wantError     bool
	}{
		{name: "v3 omitted is visible", policyVersion: derivativepolicy.Version, want: derivativeInteractivePriority},
		{name: "v3 visible", policyVersion: derivativepolicy.Version, intent: derivativeRequestIntent("visible"), want: derivativeInteractivePriority},
		{name: "v3 pregenerate", policyVersion: derivativepolicy.Version, intent: derivativeRequestIntent("pregenerate"), want: derivativePregeneratePriority},
		{name: "v3 empty", policyVersion: derivativepolicy.Version, intent: derivativeRequestIntent(""), wantError: true},
		{name: "v3 unknown", policyVersion: derivativepolicy.Version, intent: derivativeRequestIntent("background"), wantError: true},
		{name: "v3 noncanonical", policyVersion: derivativepolicy.Version, intent: derivativeRequestIntent("PREGENERATE"), wantError: true},
		{name: "v1 ignores new intent", policyVersion: 1, intent: derivativeRequestIntent("pregenerate"), want: 0},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, err := derivativeRequestPriority(test.policyVersion, test.intent)
			if test.wantError {
				if !errors.Is(err, ErrUnsupportedDerivativeVariant) {
					t.Fatalf("priority/error = %d/%v, want unsupported", got, err)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("priority/error = %d/%v, want %d/nil", got, err, test.want)
			}
		})
	}
}

func derivativeRequestIntent(value string) *string {
	return &value
}

func recommendedDerivativePolicyDefinitionRow() derivativePolicyDefinitionRow {
	definition, _ := derivativepolicy.Build(derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
	return derivativePolicyDefinitionRow{
		PolicyID:             derivativeNegotiationTestPolicyID,
		PolicyVersion:        derivativepolicy.Version,
		RootDefinitionDigest: definition.Digest,
		SidecarVersion:       sql.NullInt64{Int64: derivativepolicy.Version, Valid: true},
		SidecarPolicyID:      sql.NullString{String: derivativeNegotiationTestPolicyID, Valid: true},
		SelectionMode:        sql.NullString{String: "recommended", Valid: true},
		PreferredFormat:      sql.NullString{String: "avif", Valid: true},
		CatalogueFormat:      sql.NullString{String: "jpeg", Valid: true},
		JPEGCompatibility:    sql.NullString{String: "catalogue", Valid: true},
		FallbackFormats:      sql.NullString{String: "jpeg", Valid: true},
		Quality:              sql.NullString{String: "balanced", Valid: true},
		CanonicalDefinition:  sql.NullString{String: string(definition.CanonicalJSON), Valid: true},
		SidecarDigest:        sql.NullString{String: definition.Digest, Valid: true},
		SidecarCount:         1,
	}
}

func TestBrowserPreparationNegotiationPrefersPreparedFormatAndKeepsAuthority(t *testing.T) {
	for _, test := range []struct {
		name      string
		policy    derivativepolicy.Policy
		catalogue string
		browsing  string
	}{
		{"recommended", derivativepolicy.Recommended(), "avif,jpeg", "avif,jpeg"},
		{"advanced-jxl", derivativepolicy.Policy{Version: 3, PreferredBrowsingFormat: derivativepolicy.FormatJXL, CatalogueFormat: derivativepolicy.FormatJXL, JPEGCompatibility: derivativepolicy.JPEGOnDemand, OnDemandFallbacks: []derivativepolicy.OutputFormat{derivativepolicy.FormatJPEG}, Quality: derivativepolicy.QualityBalanced}, "jxl,jpeg", "jxl,jpeg"},
		{"advanced-jpeg", derivativepolicy.Policy{Version: 3, PreferredBrowsingFormat: derivativepolicy.FormatJPEG, CatalogueFormat: derivativepolicy.FormatJPEG, JPEGCompatibility: derivativepolicy.JPEGOnDemand, Quality: derivativepolicy.QualityBalanced}, "jpeg", "jpeg"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := browserPreparationNegotiation(test.policy)
			if err != nil {
				t.Fatal(err)
			}
			projection := derivativeNegotiationProjection(got)
			if strings.Join(projection.CatalogueFormats, ",") != test.catalogue || strings.Join(projection.BrowsingFormats, ",") != test.browsing {
				t.Fatalf("read order=%+v", projection)
			}
			for _, format := range []string{"jpeg", "avif", "jxl"} {
				_, err := browserRequestedV2Formats(DerivativeRequest{Recipe: "micro", Formats: []string{format}, ClientNegotiationVersion: 3}, []string{format}, got)
				wantAllowed := strings.Contains(","+test.catalogue+",", ","+format+",")
				if (err == nil) != wantAllowed {
					t.Fatalf("format %q allowed=%t, want %t", format, err == nil, wantAllowed)
				}
			}
		})
	}
}

func TestBrowserPreparationNegotiationPreservesV2(t *testing.T) {
	policy := derivativepolicy.Recommended()
	policy.Version = derivativepolicy.V2Version
	got, err := browserPreparationNegotiation(policy)
	if err != nil {
		t.Fatal(err)
	}
	projection := derivativeNegotiationProjection(got)
	if projection.PolicyVersion != derivativepolicy.V2Version || strings.Join(projection.CatalogueFormats, ",") != "jpeg" || strings.Join(projection.BrowsingFormats, ",") != "avif,jpeg" {
		t.Fatalf("historical v2 negotiation changed: %+v", projection)
	}
}
