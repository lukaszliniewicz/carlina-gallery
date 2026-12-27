package catalog

import "github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"

// validateMediaHeader performs a bounded preflight only. The isolated decoder
// remains the final authority for formats whose family headers are shared.
func validateMediaHeader(format imageformat.Format, header []byte) error {
	return imageformat.ValidateHeader(format, header)
}
