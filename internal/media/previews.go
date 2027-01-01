package media

import (
	"context"
	"fmt"
	"image"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

// PreviewSize names one of the pictures that the gallery shows instead of an
// original. Every one is in sRGB and holds the whole photo.
type PreviewSize string

const (
	PreviewSmall  PreviewSize = "small"
	PreviewMedium PreviewSize = "medium"
	PreviewLarge  PreviewSize = "large"
	// PreviewFull has all pixels, for somebody who looks closely at a photo whose
	// original a browser cannot show.
	PreviewFull PreviewSize = "full"
)

// PreviewFormat is the format of the file of a preview.
type PreviewFormat string

const (
	PreviewJPEG PreviewFormat = "jpeg"
	PreviewJXL  PreviewFormat = "jxl"
)

// Ending is that of the name of the file.
func (format PreviewFormat) Ending() string {
	if format == PreviewJXL {
		return ".jxl"
	}
	return ".jpg"
}

// PreviewQuality is how much of a photo is left in its previews: one of those with a
// name, or "q" and a number for the program that writes the large ones, such as "q72".
type PreviewQuality string

const (
	QualityCompact  PreviewQuality = "compact"
	QualityBalanced PreviewQuality = "balanced"
	QualityFine     PreviewQuality = "fine"

	// Below the first number, everybody sees blocks. Above the second, the files grow
	// and nobody sees why.
	LowestQuality  = 50
	HighestQuality = 95
)

// OwnQuality is the quality with this number.
func OwnQuality(number int) PreviewQuality { return PreviewQuality("q" + strconv.Itoa(number)) }

// OwnNumber is the number that somebody has chosen in place of a name, or 0.
func (quality PreviewQuality) OwnNumber() int {
	text, own := strings.CutPrefix(string(quality), "q")
	number, err := strconv.Atoi(text)
	if !own || err != nil || number < LowestQuality || number > HighestQuality || len(text) != 2 {
		return 0
	}
	return number
}

// The formats and qualities that people can choose.
var (
	PreviewFormats = []PreviewFormat{PreviewJPEG, PreviewJXL}
	Qualities      = []PreviewQuality{QualityCompact, QualityBalanced, QualityFine} // those with a name
)

// PreviewEncoding is how previews are written.
type PreviewEncoding struct {
	Format  PreviewFormat  `json:"format"`
	Quality PreviewQuality `json:"quality"`
}

// encoderQualities are the numbers for jpegli and for libvips. With them, 37 photos have
// an SSIMULACRA 2 score of about 70, 75 and 81 on average, in both formats. The two
// smaller sizes have 75 at least: they take little space, and a grid of them shows
// blocks first. JPEG by libjpeg-turbo with quality 85, as the gallery wrote it before,
// has 79 when it is small and 81 when it is large. JPEG XL with 84 has not quite 81,
// and with 85 it has 83.
var encoderQualities = map[PreviewEncoding]map[PreviewSize]int{
	{PreviewJPEG, QualityBalanced}: {PreviewSmall: 83, PreviewMedium: 83, PreviewLarge: 79},
	{PreviewJPEG, QualityFine}:     {PreviewSmall: 90, PreviewMedium: 90, PreviewLarge: 88, PreviewFull: 88},
	{PreviewJPEG, QualityCompact}:  {PreviewLarge: 68},
	{PreviewJXL, QualityBalanced}:  {PreviewSmall: 77, PreviewMedium: 77, PreviewLarge: 76},
	{PreviewJXL, QualityFine}:      {PreviewSmall: 85, PreviewMedium: 85, PreviewLarge: 85},
	{PreviewJXL, QualityCompact}:   {PreviewLarge: 67},
}

// scores are the averages for the large ones.
var scores = map[PreviewQuality]int{QualityCompact: 70, QualityBalanced: 75, QualityFine: 81}

// Valid says whether the gallery can write previews like this.
func (encoding PreviewEncoding) Valid() bool {
	return slices.Contains(PreviewFormats, encoding.Format) && encoding.EncoderQuality() > 0
}

// For returns how the previews of one size are written. The smaller ones are never
// worse than balanced. That in full size is for those who look for details, and somebody
// waits for it: a JPEG XL would take several times as long.
func (encoding PreviewEncoding) For(size PreviewSize) PreviewEncoding {
	if size == PreviewFull {
		return PreviewEncoding{PreviewJPEG, QualityFine}
	}
	balanced := PreviewEncoding{encoding.Format, QualityBalanced}
	own := encoding.Quality.OwnNumber()
	if size != PreviewLarge && (encoding.Quality == QualityCompact || own > 0 && own < encoderQualities[balanced][size]) {
		return balanced
	}
	return encoding
}

// Score is the average SSIMULACRA 2 score of large previews like this, or 0 if it was not
// measured. For a number between two that were, it is estimated.
func (encoding PreviewEncoding) Score() int {
	own := encoding.Quality.OwnNumber()
	if own == 0 {
		return scores[encoding.Quality]
	}
	lower, upper, part := encoding.Between(PreviewLarge)
	if part < 0 || part > 1 {
		return 0
	}
	return int(math.Round(float64(scores[lower]) + part*float64(scores[upper]-scores[lower])))
}

// Between returns the two names next to an own number, and where it is from the first (0)
// to the second (1). Beyond both ends of the names it is less than 0 or more than 1.
func (encoding PreviewEncoding) Between(size PreviewSize) (lower, upper PreviewQuality, part float64) {
	number := func(quality PreviewQuality) float64 {
		return float64(encoderQualities[PreviewEncoding{encoding.Format, quality}][size])
	}
	own := float64(encoding.Quality.OwnNumber())
	lower, upper = QualityBalanced, QualityFine
	if size == PreviewLarge && own < number(QualityBalanced) {
		lower, upper = QualityCompact, QualityBalanced
	}
	return lower, upper, (own - number(lower)) / (number(upper) - number(lower))
}

// EncoderQuality is the number for the program that writes large previews like this.
func (encoding PreviewEncoding) EncoderQuality() int { return encoding.encoderQuality(PreviewLarge) }

func (encoding PreviewEncoding) encoderQuality(size PreviewSize) int {
	encoding = encoding.For(size)
	if own := encoding.Quality.OwnNumber(); own > 0 {
		return own
	}
	return encoderQualities[encoding][size]
}

// options are those for scripts/pictures.c.
func (encoding PreviewEncoding) options(size PreviewSize) string {
	quality := encoding.encoderQuality(size)
	if encoding.For(size).Format == PreviewJXL {
		return fmt.Sprintf("[Q=%d,effort=3,keep=none]", quality)
	}
	return fmt.Sprintf("[jpegli=%d]", quality)
}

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

// mostPixels is how large a preview in full size becomes. A browser needs 4 bytes for
// each of them, and one on a phone gives up when that is too much.
const mostPixels = 64_000_000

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
	case PreviewFull:
		// No side of a JPEG is longer than 65,535 pixels.
		scale := min(1, math.Sqrt(mostPixels/(float64(width)*float64(height))), 65_500/float64(longer))
		return max(1, int(float64(longer)*scale))
	default:
		return min(longer, 2560)
	}
}

func longestEdge(sizes []PreviewSize, width, height int) int {
	longest := 0
	for _, size := range sizes {
		longest = max(longest, previewEdge(size, width, height))
	}
	return longest
}

// PhotoMemory is the memory that has to be free while a photo is decoded and its previews
// are written, or 0 if nobody knows its size. plain says that it has 8 bits for a colour
// and nothing transparent.
//
// The bytes for a pixel are a little more than the hardest files of 24 to 96 megapixels
// needed that each format allows, such as a progressive JPEG in CMYK, an interlaced PNG or
// a progressive JPEG XL. That is on top of about 100 MiB. Writing previews comes after that
// and takes up to 183 MiB, or 300 MiB for one in full size.
func PhotoMemory(format imageformat.Format, width, height int, plain bool) int64 {
	if width < 1 || height < 1 {
		return 0
	}
	perPixel := int64(8)
	descriptor, _ := sourceDescriptor(format)
	switch {
	case descriptor.Raw, format == imageformat.FormatJXL && plain:
		perPixel = 20
	case format == imageformat.FormatJXL:
		perPixel = 44
	case format == imageformat.FormatAVIF, format == imageformat.FormatHEIC, format == imageformat.FormatHEIF:
		perPixel = 28
		if plain {
			perPixel = 10
		}
	}
	return max(128<<20+int64(width)*int64(height)*perPixel, 192<<20)
}

// RenderPreviews makes the given previews of one original and hands each of
// them to use. The original is decoded once.
func (renderer *Renderer) RenderPreviews(
	ctx context.Context, source Original, sizes []PreviewSize, encoding PreviewEncoding, use func(PreviewFile) error,
) error {
	directory, input, err := renderer.prepare(ctx, source)
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)

	largest := longestEdge(sizes, source.Width, source.Height)
	picture := filepath.Join(directory, "preview.v")
	if shared := source.decoded; shared != nil && largest <= shared.edge {
		picture = shared.picture
	} else if err := renderer.upright(ctx, directory, input, picture, largest); err != nil {
		return err
	}
	// The program needs less memory when the largest one comes first.
	sizes = slices.SortedStableFunc(slices.Values(sizes), func(one, other PreviewSize) int {
		return previewEdge(other, source.Width, source.Height) - previewEdge(one, source.Width, source.Height)
	})
	edge := func(size PreviewSize) string { return strconv.Itoa(previewEdge(size, source.Width, source.Height)) }
	path := func(size PreviewSize) string {
		return filepath.Join(directory, string(size)+encoding.For(size).Format.Ending())
	}
	wanted := []string{""} // The picture has the right colours already.
	// The fingerprint comes from the pixels, so that it is the same for every format.
	var small string
	if slices.Contains(sizes, PreviewSmall) {
		small = filepath.Join(directory, "small.v")
		wanted = append(wanted, picture, small, edge(PreviewSmall))
	}
	for _, size := range sizes {
		from := picture
		if size == PreviewSmall {
			from = small
		}
		wanted = append(wanted, from, path(size)+encoding.options(size), edge(size))
	}
	printed, err := renderer.output(ctx, renderer.options.PicturesCommand, wanted...)
	if err != nil {
		return err
	}
	made, err := pictureSizes(printed, len(sizes))
	if err != nil {
		return err
	}
	for index, size := range sizes {
		if max(made[index].X, made[index].Y) != previewEdge(size, source.Width, source.Height) {
			return renderFailure("media.source_dimensions", "media source dimensions changed after inspection", false)
		}
		file := PreviewFile{Size: size, Width: made[index].X, Height: made[index].Y}
		if size == PreviewSmall {
			pixels, err := readRGB(small)
			if err != nil {
				return err
			}
			file.Fingerprint = new(Fingerprint(pixels))
		}
		if err := usePreview(path(size), file, use); err != nil {
			return err
		}
	}
	return nil
}

// pictureSizes reads the width and height of the last files that scripts/pictures.c
// has made.
func pictureSizes(printed []byte, count int) ([]image.Point, error) {
	lines := strings.Split(strings.TrimSpace(string(printed)), "\n")
	sizes := make([]image.Point, count)
	for index := range sizes {
		line := len(lines) - count + index
		if line < 0 {
			return nil, renderFailure("media.preview_output", "the program for pictures has not made all of them", true)
		}
		if _, err := fmt.Sscanf(lines[line], "%d %d", &sizes[index].X, &sizes[index].Y); err != nil {
			return nil, renderFailure("media.preview_output", "the program for pictures has not made all of them", true)
		}
	}
	return sizes, nil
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
	made, err := privateFolder(temporaryRoot, "preview")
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
	if source.decoded != nil && source.decoded.stored != "" {
		return made, source.decoded.stored, nil
	}
	descriptor, _ := sourceDescriptor(source.Format)
	photo := source.verified
	if photo.path == "" {
		photo = photoFile{stagedSourcePath(made, descriptor), descriptor.Raw}
		if err := copyVerifiedSource(ctx, photo.path, InspectionSource{
			Reader: source.Reader, Bytes: source.Bytes, SHA256: source.SHA256, Format: source.Format,
		}, renderer.options.MaximumSourceBytes); err != nil {
			return "", "", err
		}
		if photo, err = renderer.fromCamera(ctx, photo, source); err != nil {
			return "", "", err
		}
	}
	return made, photo.spec(), nil
}

// fromCamera returns the JPEG of the camera in place of a RAW file if the photo was
// inspected with it.
func (renderer *Renderer) fromCamera(ctx context.Context, photo photoFile, source Original) (photoFile, error) {
	if !photo.raw || !source.CameraPicture {
		return photo, nil
	}
	path, size, output, err := cameraPicture(ctx, renderer.runner, renderer.options.CameraPictureCommand,
		renderer.options.MaximumSourceBytes, photo.path)
	if err != nil {
		return photo, classifyRenderCommandFailure(ctx, err, output)
	}
	if path != "" && size == image.Pt(source.Width, source.Height) {
		return photoFile{path: path}, nil
	}
	return photo, nil
}

func profilePath(directory string) string { return filepath.Join(directory, "preview-srgb.icc") }

// upright reads an original: it turns the photo upright, converts it to 8-bit sRGB
// and shrinks it to the given length of the longer side. libvips lets the decoder
// of a JPEG do a part of the shrinking, which saves most of the work.
func (renderer *Renderer) upright(ctx context.Context, directory, input, output string, edge int) error {
	return renderer.run(ctx, renderer.options.VIPSCommand, uprightArguments(input, output, profilePath(directory), edge)...)
}

func uprightArguments(input, output, profile string, edge int) []string {
	length := strconv.Itoa(edge)
	return []string{"thumbnail", input, output, length, "--height", length, "--size", "down", "--output-profile", profile, "--fail-on", "error"}
}

func (renderer *Renderer) run(ctx context.Context, command string, arguments ...string) error {
	_, err := renderer.output(ctx, command, arguments...)
	return err
}

func (renderer *Renderer) output(ctx context.Context, command string, arguments ...string) ([]byte, error) {
	printed, err := renderer.runner.Run(ctx, command, arguments...)
	if err != nil {
		return nil, classifyRenderCommandFailure(ctx, err, printed)
	}
	return printed, nil
}

func usePreview(path string, preview PreviewFile, use func(PreviewFile) error) error {
	file, err := os.Open(path)
	if err != nil {
		return previewStorageFailure()
	}
	defer file.Close()
	preview.Reader = file
	return use(preview)
}

func previewStorageFailure() error {
	return renderFailure("media.temporary_storage", "preview temporary storage is unavailable", true)
}
