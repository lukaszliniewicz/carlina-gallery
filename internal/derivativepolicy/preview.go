package derivativepolicy

const (
	// PreviewStorageEstimateMediaRequired and PreviewDurationEstimateMeasurementsRequired
	// deliberately describe what cannot be known without representative media and
	// measurements. They are not estimates of bytes or wall-clock duration.
	PreviewStorageEstimateMediaRequired               = "media_required"
	PreviewDurationEstimateMeasurementsRequired       = "measurements_required"
	previewInitialAutomaticOutputs                    = 0
	previewInitialGeneratedStorageBytes         int64 = 0
)

// PreviewEnvelope is the safe, scalar onboarding summary. It intentionally
// contains no paths, capacities, worker details, codec commands, policy
// identity, or made-up byte/duration estimates.
type PreviewEnvelope struct {
	InitialAutomaticOutputs      int    `json:"initial_automatic_outputs"`
	InitialGeneratedStorageBytes int64  `json:"initial_generated_storage_bytes"`
	FutureAutomaticOutputsMax    int    `json:"future_automatic_outputs_max"`
	FutureStorageEstimate        string `json:"future_storage_estimate"`
	FutureDurationEstimate       string `json:"future_duration_estimate"`
}

// AutomaticOutputUpperBound returns the maximum automatic output count for a
// sufficiently large future eligible revision under one closed policy. V3 is
// deliberately demand-only until the later pre-generation checkpoint owns a
// separately configurable scheduler, so its truthful upper bound is zero.
func AutomaticOutputUpperBound(policy Policy) (int, error) {
	if err := validatePolicyForVersion(policy); err != nil {
		return 0, err
	}
	if policy.Version == Version {
		return 0, nil
	}

	count := 3 // micro, dense, and catalogue in the catalogue format.
	if policy.CatalogueFormat != FormatJPEG && policy.JPEGCompatibility == JPEGCatalogue {
		count += 3 // JPEG compatibility for the same three catalogue recipes.
	}
	if policy.PrewarmBrowsing {
		count++
	}
	if policy.PrewarmFullScreen {
		count++
	}
	return count, nil
}

// Preview builds the canonical closed v3 policy before deriving its safe
// onboarding envelope. Invalid selections therefore follow the same validation
// path and constraints as library creation.
func Preview(selection Selection) (PreviewEnvelope, error) {
	definition, err := Build(selection)
	if err != nil {
		return PreviewEnvelope{}, err
	}
	maximum, err := AutomaticOutputUpperBound(definition.Policy)
	if err != nil {
		return PreviewEnvelope{}, err
	}
	return PreviewEnvelope{
		InitialAutomaticOutputs:      previewInitialAutomaticOutputs,
		InitialGeneratedStorageBytes: previewInitialGeneratedStorageBytes,
		FutureAutomaticOutputsMax:    maximum,
		FutureStorageEstimate:        PreviewStorageEstimateMediaRequired,
		FutureDurationEstimate:       PreviewDurationEstimateMeasurementsRequired,
	}, nil
}
