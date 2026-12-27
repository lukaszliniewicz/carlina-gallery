package derivativepolicy

import (
	"database/sql"
	"errors"
	"testing"
)

func TestProjectDerivativeStatusV3HistoricalV2AndLegacyAreClosed(t *testing.T) {
	recommended, err := Build(Selection{Mode: SelectionRecommended})
	if err != nil {
		t.Fatal(err)
	}
	v3Row := derivativeStatusRow{
		LibraryID: "library-1", RootPolicyID: "policy-1", PolicyVersion: Version, RootDigest: recommended.Digest,
		SidecarVersion:      sql.NullInt64{Int64: Version, Valid: true},
		SidecarPolicyID:     sql.NullString{String: "policy-1", Valid: true},
		SelectionMode:       sql.NullString{String: "recommended", Valid: true},
		PreferredFormat:     sql.NullString{String: string(recommended.Policy.PreferredBrowsingFormat), Valid: true},
		CatalogueFormat:     sql.NullString{String: string(recommended.Policy.CatalogueFormat), Valid: true},
		JPEGCompatibility:   sql.NullString{String: string(recommended.Policy.JPEGCompatibility), Valid: true},
		FallbackFormats:     sql.NullString{String: recommended.FallbackKey(), Valid: true},
		Quality:             sql.NullString{String: string(recommended.Policy.Quality), Valid: true},
		CanonicalDefinition: sql.NullString{String: string(recommended.CanonicalJSON), Valid: true},
		SidecarDigest:       sql.NullString{String: recommended.Digest, Valid: true},
		SidecarCount:        1,
	}
	status, err := projectDerivativeStatus(v3Row)
	if err != nil || status.State != StatePendingActivation || status.Selection == nil || status.Selection.Mode != SelectionRecommended || status.FutureAutomaticOutputsMax != 0 {
		t.Fatalf("recommended v3 status = %+v, %v", status, err)
	}
	if status.Selection.PreferredFormat != "" || status.Selection.FallbackFormats != nil {
		t.Fatalf("recommended v3 status leaked advanced choices: %+v", status.Selection)
	}

	historicalSelection := historicalV2Selection{Mode: SelectionRecommended}
	historical, err := buildHistoricalV2(historicalSelection)
	if err != nil {
		t.Fatal(err)
	}
	v2Row := derivativeStatusRow{
		LibraryID: "library-v2", RootPolicyID: "policy-v2", PolicyVersion: V2Version, RootDigest: historical.Digest,
		SidecarVersion:      sql.NullInt64{Int64: V2Version, Valid: true},
		SidecarPolicyID:     sql.NullString{String: "policy-v2", Valid: true},
		SelectionMode:       sql.NullString{String: string(historical.Mode), Valid: true},
		PreferredFormat:     sql.NullString{String: string(historical.Policy.PreferredBrowsingFormat), Valid: true},
		CatalogueFormat:     sql.NullString{String: string(historical.Policy.CatalogueFormat), Valid: true},
		JPEGCompatibility:   sql.NullString{String: string(historical.Policy.JPEGCompatibility), Valid: true},
		PrewarmBrowsing:     sql.NullBool{Bool: historical.Policy.PrewarmBrowsing, Valid: true},
		PrewarmFullScreen:   sql.NullBool{Bool: historical.Policy.PrewarmFullScreen, Valid: true},
		FallbackFormats:     sql.NullString{String: historical.FallbackKey(), Valid: true},
		Quality:             sql.NullString{String: string(historical.Policy.Quality), Valid: true},
		CanonicalDefinition: sql.NullString{String: string(historical.CanonicalJSON), Valid: true},
		SidecarDigest:       sql.NullString{String: historical.Digest, Valid: true},
		SidecarCount:        1,
	}
	historicalStatus, err := projectDerivativeStatus(v2Row)
	if err != nil || historicalStatus.State != StatePendingActivation || historicalStatus.Selection == nil || historicalStatus.Selection.Mode != SelectionRecommended || historicalStatus.FutureAutomaticOutputsMax != 4 {
		t.Fatalf("historical v2 status = %+v, %v", historicalStatus, err)
	}

	legacy, err := projectDerivativeStatus(derivativeStatusRow{PolicyVersion: 1, RootDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"})
	if err != nil || legacy.State != StateLegacy || legacy.Selection != nil {
		t.Fatalf("legacy status = %+v, %v", legacy, err)
	}

	advancedSelection := Selection{
		Mode: SelectionAdvanced, PreferredFormat: FormatJXL, JPEGCompatibility: JPEGCatalogue,
		FallbackFormats: []OutputFormat{FormatAVIF, FormatJPEG}, Quality: QualityMaximum,
	}
	advanced, err := Build(advancedSelection)
	if err != nil {
		t.Fatal(err)
	}
	advancedRow := v3Row
	advancedRow.RootPolicyID = "policy-advanced"
	advancedRow.SidecarPolicyID = sql.NullString{String: "policy-advanced", Valid: true}
	advancedRow.RootDigest = advanced.Digest
	advancedRow.SelectionMode = sql.NullString{String: string(advancedSelection.Mode), Valid: true}
	advancedRow.PreferredFormat = sql.NullString{String: string(advanced.Policy.PreferredBrowsingFormat), Valid: true}
	advancedRow.CatalogueFormat = sql.NullString{String: string(advanced.Policy.CatalogueFormat), Valid: true}
	advancedRow.JPEGCompatibility = sql.NullString{String: string(advanced.Policy.JPEGCompatibility), Valid: true}
	advancedRow.FallbackFormats = sql.NullString{String: advanced.FallbackKey(), Valid: true}
	advancedRow.Quality = sql.NullString{String: string(advanced.Policy.Quality), Valid: true}
	advancedRow.CanonicalDefinition = sql.NullString{String: string(advanced.CanonicalJSON), Valid: true}
	advancedRow.SidecarDigest = sql.NullString{String: advanced.Digest, Valid: true}
	advancedStatus, err := projectDerivativeStatus(advancedRow)
	if err != nil || advancedStatus.FutureAutomaticOutputsMax != 0 || advancedStatus.Selection == nil || advancedStatus.Selection.Mode != SelectionAdvanced || len(advancedStatus.Selection.FallbackFormats) != 2 {
		t.Fatalf("advanced v3 status = %+v, %v", advancedStatus, err)
	}
}

func TestProjectDerivativeStatusRejectsMalformedV3AndUnsupportedRoot(t *testing.T) {
	recommended, err := Build(Selection{Mode: SelectionRecommended})
	if err != nil {
		t.Fatal(err)
	}
	base := derivativeStatusRow{
		LibraryID: "library-1", RootPolicyID: "policy-1", PolicyVersion: Version, RootDigest: recommended.Digest,
		SidecarVersion: sql.NullInt64{Int64: Version, Valid: true}, SidecarPolicyID: sql.NullString{String: "policy-1", Valid: true},
		SelectionMode: sql.NullString{String: "recommended", Valid: true}, PreferredFormat: sql.NullString{String: "avif", Valid: true},
		CatalogueFormat: sql.NullString{String: "jpeg", Valid: true}, JPEGCompatibility: sql.NullString{String: "catalogue", Valid: true},
		FallbackFormats: sql.NullString{String: "jpeg", Valid: true}, Quality: sql.NullString{String: "balanced", Valid: true},
		CanonicalDefinition: sql.NullString{String: string(recommended.CanonicalJSON), Valid: true}, SidecarDigest: sql.NullString{String: recommended.Digest, Valid: true},
		SidecarCount: 1,
	}
	for name, mutate := range map[string]func(*derivativeStatusRow){
		"missing sidecar":       func(value *derivativeStatusRow) { value.SidecarPolicyID = sql.NullString{} },
		"incomplete sidecar":    func(value *derivativeStatusRow) { value.Quality = sql.NullString{} },
		"unsupported root":      func(value *derivativeStatusRow) { value.PolicyVersion = 4 },
		"cross wired sidecar":   func(value *derivativeStatusRow) { value.SidecarPolicyID.String = "policy-2" },
		"wrong sidecar version": func(value *derivativeStatusRow) { value.SidecarVersion.Int64 = V2Version },
		"wrong sidecar count":   func(value *derivativeStatusRow) { value.SidecarCount = 2 },
		"v3 prewarm value":      func(value *derivativeStatusRow) { value.PrewarmBrowsing = sql.NullBool{Bool: false, Valid: true} },
	} {
		t.Run(name, func(t *testing.T) {
			candidate := base
			mutate(&candidate)
			if _, err := projectDerivativeStatus(candidate); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("projectDerivativeStatus() error = %v, want unavailable", err)
			}
		})
	}
}
