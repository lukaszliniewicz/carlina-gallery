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

// jpegOptions tell libvips how to write previews and cut-outs. Transparent parts
// become white.
const jpegOptions = "Q=85,keep=none,background=255,optimize-coding=true"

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
	directory, input, err := renderer.prepare(ctx, source)
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)

	largest := 0
	for _, size := range sizes {
		largest = max(largest, previewEdge(size, source.Width, source.Height))
	}
	picture := filepath.Join(directory, "preview.v")
	if shared := source.decoded; shared != nil && largest <= faceSearchEdge {
		picture = shared.picture
	} else if err := renderer.upright(ctx, directory, input, picture, largest); err != nil {
		return err
	}
	path := func(size PreviewSize) string { return filepath.Join(directory, string(size)+".jpg") }
	wanted := []string{""} // The picture has the right colours already.
	for _, size := range sizes {
		wanted = append(wanted, picture, path(size)+"["+jpegOptions+",profile="+profilePath(directory)+"]", strconv.Itoa(previewEdge(size, source.Width, source.Height)))
	}
	if err := renderer.run(ctx, renderer.options.PicturesCommand, wanted...); err != nil {
		return err
	}
	for _, size := range sizes {
		if err := usePreview(path(size), size, previewEdge(size, source.Width, source.Height), use); err != nil {
			return err
		}
	}
	return nil
}

// prepare makes a private directory with the sRGB profile and a checked copy of
// the original, if there is none on the local disk yet. input is what libvips
// loads.
func (renderer *Renderer) prepare(ctx context.Context, source Original) (directory, input string, err error) {
	if err := validateOriginal(source, renderer.options.MaximumSourceBytes); err != nil {
		return "", "", err
	}
	temporaryRoot, err := filepath.Abs(renderer.options.TemporaryRoot)
	if renderer.options.TemporaryRoot == "" {
		temporaryRoot, err = os.TempDir(), nil
	}
	if err != nil {
		return "", "", previewStorageFailure()
	}
	made, err := os.MkdirTemp(temporaryRoot, "carlina-preview-")
	if err != nil {
		return "", "", previewStorageFailure()
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(made)
		}
	}()
	if err := writePrivateFile(profilePath(made), renderer.profile); err != nil {
		return "", "", previewStorageFailure()
	}
	if source.decoded != nil {
		return made, source.decoded.stored, nil
	}
	descriptor, _ := sourceDescriptor(source.Format)
	original := source.verified
	if original == "" {
		original = stagedSourcePath(made, descriptor)
		if err := copyVerifiedSource(ctx, original, InspectionSource{
			Reader: source.Reader, Bytes: source.Bytes, SHA256: source.SHA256, Format: source.Format,
		}, renderer.options.MaximumSourceBytes); err != nil {
			return "", "", err
		}
	}
	return made, sourceLoadSpec(original, descriptor.Raw), nil
}

func profilePath(directory string) string { return filepath.Join(directory, "preview-srgb.icc") }

// upright reads an original: it turns the photo upright, converts it to 8-bit sRGB
// and shrinks it to the given length of the longer side. libvips lets the decoder
// of a JPEG do a part of the shrinking, which saves most of the work.
func (renderer *Renderer) upright(ctx context.Context, directory, input, output string, edge int) error {
	length := strconv.Itoa(edge)
	return renderer.run(ctx, renderer.options.VIPSCommand, "thumbnail", input, output, length, "--height", length, "--size", "down",
		"--output-profile", profilePath(directory), "--fail-on", "error")
}

func (renderer *Renderer) run(ctx context.Context, command string, arguments ...string) error {
	if message, err := renderer.runner.Run(ctx, command, arguments...); err != nil {
		return classifyRenderCommandFailure(ctx, err, message)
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
