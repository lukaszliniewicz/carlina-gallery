package media

import (
	"path/filepath"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

const stagedSourceBasename = "source"

// sourceDescriptor validates the sole format fact allowed to reach native
// media work. Suffixes and loader options are derived here rather than copied
// from any persisted or provider-controlled value.
func sourceDescriptor(format imageformat.Format) (imageformat.Descriptor, bool) {
	descriptor, ok := imageformat.Describe(format)
	if !ok || descriptor.Format != format || descriptor.Suffix == "" {
		return imageformat.Descriptor{}, false
	}
	return descriptor, true
}

func stagedSourcePath(directory string, descriptor imageformat.Descriptor) string {
	return filepath.Join(directory, stagedSourceBasename+descriptor.Suffix)
}

// sourceLoadSpec is deliberately constructed from an internally generated
// path and a closed descriptor. Filename loading uses the fixed suffix to
// select libvips' registered loader. RAW inputs request the highest practical
// decoded precision; non-RAW inputs, including TIFF scans, retain the generic
// load spec so they are never routed through LibRaw.
func sourceLoadSpec(path string, raw bool) string {
	options := []string{"access=sequential", "fail-on=error"}
	if raw {
		options = append(options, "bitdepth=16")
	}
	return path + "[" + strings.Join(options, ",") + "]"
}
