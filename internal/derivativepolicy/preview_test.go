package derivativepolicy

import (
	"errors"
	"testing"
)

func TestPreviewRecommendedGolden(t *testing.T) {
	t.Parallel()

	preview, err := Preview(Selection{Mode: SelectionRecommended})
	if err != nil {
		t.Fatal(err)
	}
	want := PreviewEnvelope{
		InitialAutomaticOutputs:      0,
		InitialGeneratedStorageBytes: 0,
		FutureAutomaticOutputsMax:    0,
		FutureStorageEstimate:        PreviewStorageEstimateMediaRequired,
		FutureDurationEstimate:       PreviewDurationEstimateMeasurementsRequired,
	}
	if preview != want {
		t.Fatalf("recommended preview = %+v, want %+v", preview, want)
	}
}

func TestPreviewAdvancedMaximumDoesNotPromiseImportWork(t *testing.T) {
	t.Parallel()

	for _, compatibility := range []JPEGCompatibility{JPEGOnDemand, JPEGCatalogue} {
		preview, err := Preview(Selection{
			Mode: SelectionAdvanced, PreferredFormat: FormatJXL,
			JPEGCompatibility: compatibility, FallbackFormats: []OutputFormat{FormatAVIF, FormatJPEG},
			Quality: QualityMaximum,
		})
		if err != nil {
			t.Fatal(err)
		}
		if preview.FutureAutomaticOutputsMax != 0 {
			t.Fatalf("compatibility %q preview = %+v, want max 0", compatibility, preview)
		}
	}
}

func TestPreviewIntermediatePoliciesHaveZeroAutomaticUpperBound(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		selection Selection
	}{
		{
			name: "jpeg catalogue only",
			selection: Selection{
				Mode: SelectionAdvanced, PreferredFormat: FormatJPEG,
				JPEGCompatibility: JPEGOnDemand, Quality: QualityBalanced,
			},
		},
		{
			name: "non-jpeg catalogue without compatibility",
			selection: Selection{
				Mode: SelectionAdvanced, PreferredFormat: FormatAVIF,
				JPEGCompatibility: JPEGOnDemand, FallbackFormats: []OutputFormat{FormatJPEG},
				Quality: QualityBalanced,
			},
		},
		{
			name: "compatibility only",
			selection: Selection{
				Mode: SelectionAdvanced, PreferredFormat: FormatAVIF,
				JPEGCompatibility: JPEGCatalogue, FallbackFormats: []OutputFormat{FormatJPEG},
				Quality: QualityBalanced,
			},
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			preview, err := Preview(test.selection)
			if err != nil {
				t.Fatal(err)
			}
			if preview.FutureAutomaticOutputsMax != 0 {
				t.Fatalf("preview = %+v, want max 0", preview)
			}
		})
	}
}

func TestPreviewDoesNotPromiseImportAutomaticOutputs(t *testing.T) {
	t.Parallel()

	for _, selection := range []Selection{
		{Mode: SelectionRecommended},
		{
			Mode: SelectionAdvanced, PreferredFormat: FormatJXL, JPEGCompatibility: JPEGCatalogue,
			FallbackFormats: []OutputFormat{FormatAVIF, FormatJPEG}, Quality: QualityMaximum,
		},
	} {
		preview, err := Preview(selection)
		if err != nil {
			t.Fatal(err)
		}
		if preview.InitialAutomaticOutputs != 0 || preview.FutureAutomaticOutputsMax != 0 {
			t.Fatalf("preview = %+v, want no promised import work", preview)
		}
	}
}

func TestPreviewRejectsInvalidSelectionsAndPolicies(t *testing.T) {
	t.Parallel()

	if _, err := Preview(Selection{}); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("invalid selection error = %v, want ErrInvalidPlan", err)
	}
	if _, err := AutomaticOutputUpperBound(Policy{
		Version: Version, PreferredBrowsingFormat: FormatAVIF,
		CatalogueFormat: FormatAVIF, JPEGCompatibility: JPEGOnDemand,
		OnDemandFallbacks: []OutputFormat{FormatAVIF}, Quality: QualityBalanced,
	}); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("invalid policy error = %v, want ErrInvalidPlan", err)
	}
}
