// Package imageformat defines the closed set of image formats Carlina accepts
// at its external boundaries. It intentionally does not consult the host MIME
// database: persisted values and synthetic filenames must be deterministic.
package imageformat

import (
	"fmt"
	"mime"
	"path"
	"strings"
)

// Format identifies a supported original image format. Values outside this
// closed set have no descriptor and must not be persisted or materialized.
type Format uint8

const (
	FormatUnknown Format = iota
	FormatAVIF
	FormatHEIC
	FormatHEIF
	FormatJPEG
	FormatJXL
	FormatPNG
	FormatWebP
	FormatNEF
	FormatDNG
	FormatCR2
	FormatCR3
	FormatARW
	FormatRAF
	FormatORF
	FormatRW2
	FormatRAW
	FormatTIFF
)

// Descriptor is the canonical representation of one supported format. MIME
// is the only value that may be persisted; Suffix is the fixed synthetic file
// suffix used where Carlina must create a filename.
type Descriptor struct {
	Format       Format
	MIME         string
	Suffix       string
	Raw          bool
	ResponseMIME string
}

var descriptors = [...]Descriptor{
	FormatAVIF: {Format: FormatAVIF, MIME: "image/avif", Suffix: ".avif", ResponseMIME: "image/avif"},
	FormatHEIC: {Format: FormatHEIC, MIME: "image/heic", Suffix: ".heic", ResponseMIME: "image/heic"},
	FormatHEIF: {Format: FormatHEIF, MIME: "image/heif", Suffix: ".heif", ResponseMIME: "image/heif"},
	FormatJPEG: {Format: FormatJPEG, MIME: "image/jpeg", Suffix: ".jpg", ResponseMIME: "image/jpeg"},
	FormatJXL:  {Format: FormatJXL, MIME: "image/jxl", Suffix: ".jxl", ResponseMIME: "image/jxl"},
	FormatPNG:  {Format: FormatPNG, MIME: "image/png", Suffix: ".png", ResponseMIME: "image/png"},
	FormatTIFF: {Format: FormatTIFF, MIME: "image/tiff", Suffix: ".tif", ResponseMIME: "image/tiff"},
	FormatWebP: {Format: FormatWebP, MIME: "image/webp", Suffix: ".webp", ResponseMIME: "image/webp"},
	FormatNEF:  {Format: FormatNEF, MIME: "image/x-carlina-nef", Suffix: ".nef", Raw: true, ResponseMIME: "application/octet-stream"},
	FormatDNG:  {Format: FormatDNG, MIME: "image/x-carlina-dng", Suffix: ".dng", Raw: true, ResponseMIME: "application/octet-stream"},
	FormatCR2:  {Format: FormatCR2, MIME: "image/x-carlina-cr2", Suffix: ".cr2", Raw: true, ResponseMIME: "application/octet-stream"},
	FormatCR3:  {Format: FormatCR3, MIME: "image/x-carlina-cr3", Suffix: ".cr3", Raw: true, ResponseMIME: "application/octet-stream"},
	FormatARW:  {Format: FormatARW, MIME: "image/x-carlina-arw", Suffix: ".arw", Raw: true, ResponseMIME: "application/octet-stream"},
	FormatRAF:  {Format: FormatRAF, MIME: "image/x-carlina-raf", Suffix: ".raf", Raw: true, ResponseMIME: "application/octet-stream"},
	FormatORF:  {Format: FormatORF, MIME: "image/x-carlina-orf", Suffix: ".orf", Raw: true, ResponseMIME: "application/octet-stream"},
	FormatRW2:  {Format: FormatRW2, MIME: "image/x-carlina-rw2", Suffix: ".rw2", Raw: true, ResponseMIME: "application/octet-stream"},
	// Several makers have used this ending, so the file itself has to say what it is.
	FormatRAW: {Format: FormatRAW, MIME: "image/x-carlina-raw", Suffix: ".raw", Raw: true, ResponseMIME: "application/octet-stream"},
}

var formatsBySuffix = map[string]Format{
	".avif": FormatAVIF,
	".heic": FormatHEIC,
	".heif": FormatHEIF,
	".jpg":  FormatJPEG,
	".jpeg": FormatJPEG,
	".jxl":  FormatJXL,
	".png":  FormatPNG,
	".tif":  FormatTIFF,
	".tiff": FormatTIFF,
	".webp": FormatWebP,
	".nef":  FormatNEF,
	".dng":  FormatDNG,
	".cr2":  FormatCR2,
	".cr3":  FormatCR3,
	".arw":  FormatARW,
	".raf":  FormatRAF,
	".orf":  FormatORF,
	".rw2":  FormatRW2,
	".raw":  FormatRAW,
}

var formatsByMIME = map[string]Format{
	"image/avif":             FormatAVIF,
	"image/avif-sequence":    FormatAVIF,
	"image/heic":             FormatHEIC,
	"image/heic-sequence":    FormatHEIC,
	"image/x-heic":           FormatHEIC,
	"image/heif":             FormatHEIF,
	"image/heif-sequence":    FormatHEIF,
	"image/x-heif":           FormatHEIF,
	"image/jpeg":             FormatJPEG,
	"image/jpg":              FormatJPEG,
	"image/pjpeg":            FormatJPEG,
	"image/x-jpeg":           FormatJPEG,
	"image/jxl":              FormatJXL,
	"image/png":              FormatPNG,
	"image/x-png":            FormatPNG,
	"image/tiff":             FormatTIFF,
	"image/x-tiff":           FormatTIFF,
	"application/tiff":       FormatTIFF,
	"image/webp":             FormatWebP,
	"image/x-carlina-nef":    FormatNEF,
	"image/x-nikon-nef":      FormatNEF,
	"image/x-carlina-dng":    FormatDNG,
	"image/x-adobe-dng":      FormatDNG,
	"image/x-carlina-cr2":    FormatCR2,
	"image/x-canon-cr2":      FormatCR2,
	"image/x-carlina-cr3":    FormatCR3,
	"image/x-canon-cr3":      FormatCR3,
	"image/x-carlina-arw":    FormatARW,
	"image/x-sony-arw":       FormatARW,
	"image/x-carlina-raf":    FormatRAF,
	"image/x-fuji-raf":       FormatRAF,
	"image/x-carlina-orf":    FormatORF,
	"image/x-olympus-orf":    FormatORF,
	"image/x-carlina-rw2":    FormatRW2,
	"image/x-panasonic-rw2":  FormatRW2,
	"image/x-panasonic-raw2": FormatRW2,
	"image/x-carlina-raw":    FormatRAW,
	"image/x-panasonic-raw":  FormatRAW, // What Linux calls every file with this ending.
	"image/x-panasonic-rw":   FormatRAW,
}

// Describe returns the descriptor for a supported Format.
func Describe(format Format) (Descriptor, bool) {
	if format == FormatUnknown || int(format) >= len(descriptors) {
		return Descriptor{}, false
	}
	descriptor := descriptors[format]
	return descriptor, descriptor.Format != FormatUnknown
}

// RawMediaTypes returns the canonical MIME values of all RAW formats.
func RawMediaTypes() []string {
	var types []string
	for _, descriptor := range descriptors {
		if descriptor.Raw {
			types = append(types, descriptor.MIME)
		}
	}
	return types
}

// FromFilename returns the descriptor matched by a case-insensitive filename
// suffix. It never invents a MIME type for an unrecognized suffix.
func FromFilename(filename string) (Descriptor, bool) {
	format, ok := formatsBySuffix[strings.ToLower(path.Ext(strings.TrimSpace(filename)))]
	if !ok {
		return Descriptor{}, false
	}
	return Describe(format)
}

// FromMediaType recognizes canonical persisted MIME values and the explicit,
// unambiguous provider aliases accepted at external boundaries.
func FromMediaType(value string) (Descriptor, bool) {
	mediaType, err := parsedMediaType(value)
	if err != nil {
		return Descriptor{}, false
	}
	format, ok := formatsByMIME[mediaType]
	if !ok {
		return Descriptor{}, false
	}
	return Describe(format)
}

// IsCanonicalMediaType reports whether value is a canonical persisted MIME,
// rather than merely an accepted provider alias.
func IsCanonicalMediaType(value string) bool {
	mediaType, err := parsedMediaType(value)
	if err != nil {
		return false
	}
	format, ok := formatsByMIME[mediaType]
	if !ok {
		return false
	}
	descriptor, _ := Describe(format)
	return mediaType == descriptor.MIME
}

// Resolve reconciles a filename and a supplied MIME value into one canonical
// descriptor. Empty or generic MIME values may use a known suffix; a supplied
// supported MIME and suffix must agree. Explicitly typed extensionless files
// are retained, but arbitrary or unsupported suffixes are never accepted.
func Resolve(filename, mediaType string) (Descriptor, error) {
	name := strings.TrimSpace(filename)
	byName, nameKnown := FromFilename(name)
	if extension := path.Ext(name); extension != "" && !nameKnown {
		return Descriptor{}, fmt.Errorf("unsupported filename extension %q", extension)
	}

	parsed, err := parsedMediaType(mediaType)
	if err != nil {
		return Descriptor{}, err
	}
	if isGenericMediaType(parsed) {
		if !nameKnown {
			return Descriptor{}, fmt.Errorf("a supported filename extension or media type is required")
		}
		if parsed == "image/x-dcraw" && !byName.Raw {
			return Descriptor{}, fmt.Errorf("generic RAW media type requires a supported RAW filename extension")
		}
		return byName, nil
	}
	byMIME, mimeKnown := FromMediaType(parsed)
	if !mimeKnown {
		return Descriptor{}, fmt.Errorf("unsupported original media type %q", parsed)
	}
	if nameKnown && byName.Format != byMIME.Format {
		return Descriptor{}, fmt.Errorf("filename extension and media type identify different formats")
	}
	return byMIME, nil
}

func parsedMediaType(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	mediaType, parameters, err := mime.ParseMediaType(strings.ToLower(value))
	if err != nil || len(parameters) != 0 {
		return "", fmt.Errorf("media type must be parameter-free")
	}
	return mediaType, nil
}

func isGenericMediaType(value string) bool {
	return value == "" || value == "application/octet-stream" || value == "binary/octet-stream" || value == "image/x-dcraw"
}
