package catalog

import "github.com/lukaszliniewicz/carlina-gallery/internal/capturedate"

// Keep catalogue's established private names byte-identical for existing SQL
// assembly and cursor domains; capturedate now owns the shared definition.
const effectiveCaptureDateSelectorVersion = capturedate.EffectiveSelectorVersion
const effectiveCaptureDateSelectorSQL = capturedate.EffectiveSelectorSQL

// captureFactProjectionV1Allowed retains the exact released v1 vocabulary.
// Header v1 used to omit policy-derived facts entirely; source and filename
// candidates must receive the same treatment until they opt into v2.
func captureFactProjectionV1Allowed(provenance string) bool {
	switch provenance {
	case "exif_offset", "exif_local_unresolved", "legacy_resolved":
		return true
	default:
		return false
	}
}

// captureFactProjectionV2Allowed freezes the released v2 vocabulary. A user
// correction still changes effective ordering and captured_at, but its new
// descriptive fields are visible only to an explicit v3 reader.
func captureFactProjectionV2Allowed(provenance string) bool {
	switch provenance {
	case "exif_offset", "exif_local_unresolved", "legacy_resolved",
		"exif_timezone_resolved", "filename_timezone_resolved", "source_modified",
		"exif_timezone_ambiguous", "exif_timezone_nonexistent", "filename_local_unresolved":
		return true
	default:
		return false
	}
}

func captureFactProjectionAllowed(provenance string, v2, v3 bool) bool {
	if v3 {
		return provenance == "user_correction" || captureFactProjectionV2Allowed(provenance)
	}
	if v2 {
		return captureFactProjectionV2Allowed(provenance)
	}
	return captureFactProjectionV1Allowed(provenance)
}
