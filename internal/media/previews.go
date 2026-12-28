package media

import (
	"context"
	"image/jpeg"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

// PreviewSize names one of the pictures that the gallery shows instead of an
// original. Every one is a JPEG in sRGB that holds the whole photo.
type PreviewSize string

const (
	PreviewSmall  PreviewSize = "small"
	PreviewMedium PreviewSize = "medium"
	PreviewLarge  PreviewSize = "large"
)

// previewQuality is the JPEG quality of every preview.
const previewQuality = 85

// PreviewFile is one finished picture. Its Reader works until the function that
// received it returns.
type PreviewFile struct {
	Size   PreviewSize
	Width  int
	Height int
	Reader io.Reader
	// Fingerprint is there for the small preview only.
	Fingerprint *uint64
}

// previewEdge is the length of the longer side of a preview. A photo that is
// smaller keeps its own size.
func previewEdge(size PreviewSize, width, height int) int {
	longer, shorter := max(width, height), min(width, height)
	switch size {
	case PreviewSmall:
		// Tiles in the grid need a shorter side of 360 pixels. The limit keeps a
		// panorama from becoming the largest file of all.
		return min(longer, max(1, (longer*360+shorter/2)/shorter), 1080)
	case PreviewMedium:
		return min(longer, 768)
	default:
		return min(longer, 2560)
	}
}

// PreviewMemory is the memory that has to be free before RenderPreviews starts.
// Measured with 24 and 45 megapixels: a progressive JPEG and a JPEG XL need up to
// 8 bytes for a pixel, AVIF and RAW up to 18.
func PreviewMemory(format imageformat.Format, width, height int) int64 {
	perPixel := int64(8)
	descriptor, _ := sourceDescriptor(format)
	if descriptor.Raw || format == imageformat.FormatAVIF || format == imageformat.FormatHEIC || format == imageformat.FormatHEIF {
		perPixel = 18
	}
	return 64<<20 + min(int64(width)*int64(height)*perPixel, 2<<30)
}

// RenderPreviews makes the given previews of one original and hands each of
// them to use. The original is decoded once.
func (renderer *Renderer) RenderPreviews(
	ctx context.Context, source Original, sizes []PreviewSize, use func(PreviewFile) error,
) error {
	if err := validateOriginal(source, renderer.options.MaximumSourceBytes); err != nil {
		return err
	}
	temporaryRoot, err := filepath.Abs(renderer.options.TemporaryRoot)
	if renderer.options.TemporaryRoot == "" {
		temporaryRoot, err = os.TempDir(), nil
	}
	if err != nil {
		return previewStorageFailure()
	}
	directory, err := os.MkdirTemp(temporaryRoot, "carlina-preview-")
	if err != nil {
		return previewStorageFailure()
	}
	defer os.RemoveAll(directory)
	descriptor, _ := sourceDescriptor(source.Format)
	original := source.verified
	if original == "" {
		original = stagedSourcePath(directory, descriptor)
		if err := copyVerifiedSource(ctx, original, InspectionSource{
			Reader: source.Reader, Bytes: source.Bytes, SHA256: source.SHA256, Format: source.Format,
		}, renderer.options.MaximumSourceBytes); err != nil {
			return err
		}
	}
	return renderer.renderPreviews(ctx, directory, original, descriptor, source.Width, source.Height, sizes, use)
}

// renderPreviews reads a checked original on the local disk and works in the
// private directory. The width and height are those of the upright photo.
func (renderer *Renderer) renderPreviews(
	ctx context.Context, directory, original string, format imageformat.Descriptor, width, height int,
	sizes []PreviewSize, use func(PreviewFile) error,
) error {
	profile := filepath.Join(directory, "preview-srgb.icc")
	if err := writePrivateFile(profile, renderer.profile); err != nil {
		return previewStorageFailure()
	}
	thumbnail := func(input, output string, edge int, options ...string) error {
		length := strconv.Itoa(edge)
		arguments := append([]string{"thumbnail", input, output, length, "--height", length, "--size", "down"}, options...)
		if message, err := renderer.runner.Run(ctx, renderer.options.VIPSCommand, arguments...); err != nil {
			return classifyRenderCommandFailure(ctx, err, message)
		}
		return nil
	}

	largest := 0
	for _, size := range sizes {
		largest = max(largest, previewEdge(size, width, height))
	}
	// This step reads the original: it turns the photo upright, converts it to
	// 8-bit sRGB and shrinks it to the largest preview. libvips lets the decoder
	// of a JPEG do a part of the shrinking, which saves most of the work.
	picture := filepath.Join(directory, "preview.v")
	if err := thumbnail(sourceLoadSpec(original, format.Raw), picture, largest,
		"--output-profile", profile, "--fail-on", "error"); err != nil {
		return err
	}
	for _, size := range sizes {
		path := filepath.Join(directory, "preview.jpg")
		// Transparent parts become white.
		saved := path + "[Q=" + strconv.Itoa(previewQuality) + ",keep=none,background=255,optimize-coding=true,profile=" + profile + "]"
		edge := previewEdge(size, width, height)
		if err := thumbnail(picture, saved, edge); err != nil {
			return err
		}
		if err := usePreview(path, size, edge, use); err != nil {
			return err
		}
	}
	return nil
}

func usePreview(path string, size PreviewSize, edge int, use func(PreviewFile) error) error {
	file, err := os.Open(path)
	if err != nil {
		return previewStorageFailure()
	}
	defer file.Close()
	config, err := jpeg.DecodeConfig(file)
	if err != nil {
		return renderFailure("media.preview_output", "the preview is not a JPEG", true)
	}
	if max(config.Width, config.Height) != edge {
		return renderFailure("media.source_dimensions", "media source dimensions changed after inspection", false)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return previewStorageFailure()
	}
	finished := PreviewFile{Size: size, Width: config.Width, Height: config.Height, Reader: file}
	if size == PreviewSmall {
		picture, err := jpeg.Decode(file)
		if err != nil {
			return renderFailure("media.preview_output", "the preview is not a JPEG", true)
		}
		finished.Fingerprint = new(Fingerprint(picture))
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return previewStorageFailure()
		}
	}
	return use(finished)
}

func previewStorageFailure() error {
	return renderFailure("media.temporary_storage", "preview temporary storage is unavailable", true)
}
