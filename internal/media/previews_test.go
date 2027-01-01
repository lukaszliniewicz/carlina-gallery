package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

func TestPreviewEdge(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                 string
		width, height        int
		small, medium, large int
	}{
		{"landscape", 6000, 4000, 540, 768, 2560},
		{"portrait", 4000, 6000, 540, 768, 2560},
		{"square", 3000, 3000, 360, 768, 2560},
		{"panorama", 12000, 1500, 1080, 768, 2560},
		{"narrow strip", 9000, 10, 1080, 768, 2560},
		{"between small and medium", 600, 500, 432, 600, 600},
		{"tiny", 24, 16, 24, 24, 24},
		{"one pixel", 1, 1, 1, 1, 1},
	} {
		got := [3]int{
			previewEdge(PreviewSmall, test.width, test.height),
			previewEdge(PreviewMedium, test.width, test.height),
			previewEdge(PreviewLarge, test.width, test.height),
		}
		if want := [3]int{test.small, test.medium, test.large}; got != want {
			t.Errorf("%s: edges = %v, want %v", test.name, got, want)
		}
	}
}

// The numbers in MiB are what the programs of the gallery needed at most for such a file.
func TestPreviewInFullSizeHasAllPixelsUpToALimit(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ width, height, want int }{
		{6000, 4000, 6000},
		{4000, 6000, 6000},
		{9600, 6600, 9600},  // 63 megapixels
		{12000, 9000, 9237}, // 108 megapixels become 64
		{70000, 500, 65500}, // as long as a JPEG can be
		{1, 1, 1},
	} {
		if got := previewEdge(PreviewFull, test.width, test.height); got != test.want {
			t.Errorf("%dx%d: %d pixels, want %d", test.width, test.height, got, test.want)
		}
	}
}

func TestPhotoMemoryIsEnoughForTheHardestFiles(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		format        imageformat.Format
		width, height int
		plain         bool
		measured      int64
	}{
		{"progressive JPEG in CMYK", imageformat.FormatJPEG, 6000, 4000, false, 301},
		{"large progressive JPEG in CMYK", imageformat.FormatJPEG, 12000, 8000, false, 782},
		{"interlaced PNG with 16 bits", imageformat.FormatPNG, 12000, 8000, false, 818},
		{"TIFF with floating point", imageformat.FormatTIFF, 12000, 8000, false, 207},
		{"WebP", imageformat.FormatWebP, 12000, 8000, false, 747},
		{"RAW", imageformat.FormatNEF, 12000, 8000, false, 1502},
		{"RAW with X-Trans", imageformat.FormatRAF, 6000, 4000, false, 566},
		{"large RAW with X-Trans", imageformat.FormatRAF, 12000, 8000, false, 1809},
		{"progressive JPEG XL", imageformat.FormatJXL, 6000, 4000, true, 505},
		{"large progressive JPEG XL", imageformat.FormatJXL, 8192, 5464, true, 800},
		{"progressive JPEG XL with 16 bits and transparency", imageformat.FormatJXL, 6000, 4000, false, 1071},
		{"HEIC", imageformat.FormatHEIC, 6000, 4000, true, 217},
		{"HEIC with 10 bits", imageformat.FormatHEIC, 6000, 4000, false, 467},
		{"AVIF", imageformat.FormatAVIF, 8192, 5464, true, 305},
		{"AVIF with all colours", imageformat.FormatAVIF, 6000, 4000, true, 317},
		{"AVIF with 12 bits and transparency", imageformat.FormatAVIF, 6000, 4000, false, 629},
		{"small photo with previews in JPEG XL", imageformat.FormatJPEG, 1000, 1000, true, 183},
	} {
		if got := PhotoMemory(test.format, test.width, test.height, test.plain) >> 20; got < test.measured {
			t.Errorf("%s: %d MiB, measured %d MiB", test.name, got, test.measured)
		}
	}
	if got := PhotoMemory(imageformat.FormatJPEG, 0, 4000, true); got != 0 {
		t.Errorf("a photo of unknown size: %d", got)
	}
}

// previewRunner takes the place of vips and of the program that makes several
// pictures: it writes grey pictures of the asked sizes, and the names of the others
// into their files.
type previewRunner struct {
	calls [][]string
	fail  error
}

func (runner *previewRunner) Run(_ context.Context, command string, arguments ...string) ([]byte, error) {
	if command != "test-pictures" {
		arguments = arguments[slices.Index(arguments, "thumbnail"):]
	}
	runner.calls = append(runner.calls, arguments)
	if runner.fail != nil {
		return []byte("secret detail of the decoder"), runner.fail
	}
	wanted := arguments[1:]
	if command != "test-pictures" {
		wanted = wanted[:3]
	}
	var printed bytes.Buffer
	for picture := range slices.Chunk(wanted, 3) {
		longest, _, _ := strings.Cut(picture[2], ",")
		width, err := strconv.Atoi(longest)
		if err != nil {
			return nil, err
		}
		height := max(1, width*2/3)
		path, _, _ := strings.Cut(picture[1], "[")
		contents := []byte(filepath.Base(picture[1]))
		if filepath.Ext(path) == ".v" {
			contents = libvipsFile(width, height, 3, make([]byte, 3*width*height))
		}
		if err := os.WriteFile(path, contents, 0o600); err != nil {
			return nil, err
		}
		fmt.Fprintln(&printed, width, height)
	}
	return printed.Bytes(), nil
}

func previewRenderer(t *testing.T, runner commandRunner) (*Renderer, string) {
	t.Helper()
	profile := filepath.Join(t.TempDir(), "srgb.icc")
	if err := os.WriteFile(profile, testICCProfile(), 0o600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	renderer, err := newRenderer(RendererOptions{
		VIPSCommand: "test-vips", PicturesCommand: "test-pictures", ICCProfile: profile, TemporaryRoot: root, MaximumSourceBytes: 1024,
	}, runner)
	if err != nil {
		t.Fatal(err)
	}
	return renderer, root
}

func previewSource(contents []byte, width, height int, format imageformat.Format) Original {
	digest := sha256.Sum256(contents)
	return Original{
		Reader: bytes.NewReader(contents), Bytes: int64(len(contents)), SHA256: hex.EncodeToString(digest[:]),
		Width: width, Height: height, Format: format,
	}
}

var balancedJPEG = PreviewEncoding{Format: PreviewJPEG, Quality: QualityBalanced}

func TestRenderPreviewsReadsTheOriginalOnce(t *testing.T) {
	t.Parallel()
	runner := &previewRunner{}
	renderer, root := previewRenderer(t, runner)
	var got []PreviewFile
	err := renderer.RenderPreviews(t.Context(), previewSource([]byte("photo"), 6000, 4000, imageformat.FormatNEF),
		[]PreviewSize{PreviewSmall, PreviewMedium, PreviewLarge}, balancedJPEG, func(file PreviewFile) error {
			if (file.Fingerprint != nil) != (file.Size == PreviewSmall) {
				t.Errorf("%s: fingerprint = %v", file.Size, file.Fingerprint)
			}
			got = append(got, PreviewFile{Size: file.Size, Width: file.Width, Height: file.Height})
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	want := []PreviewFile{ // With the largest first, the program needs less memory.
		{Size: PreviewLarge, Width: 2560, Height: 1706},
		{Size: PreviewMedium, Width: 768, Height: 512},
		{Size: PreviewSmall, Width: 540, Height: 360},
	}
	if !slices.Equal(got, want) {
		t.Errorf("previews = %+v, want %+v", got, want)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("%d programs ran, want 2", len(runner.calls))
	}
	if input := runner.calls[0][1]; !strings.Contains(input, "source.nef[") || !strings.Contains(input, "bitdepth=16") {
		t.Errorf("the original was read as %q", input)
	}
	if strings.Contains(runner.calls[1][1], "source") {
		t.Errorf("the original was read again: %v", runner.calls[1])
	}
	assertEmptyDirectory(t, root)
}

func TestSamplesAreTheLargePreviewInEveryQuality(t *testing.T) {
	t.Parallel()
	for format, want := range map[PreviewFormat][]string{
		PreviewJPEG: {"compact.jpg[jpegli=68]", "balanced.jpg[jpegli=79]", "fine.jpg[jpegli=88]", "q72.jpg[jpegli=72]"},
		PreviewJXL:  {"compact.jxl[Q=67,effort=3,keep=none]", "balanced.jxl[Q=76,effort=3,keep=none]", "fine.jxl[Q=85,effort=3,keep=none]", "q72.jxl[Q=72,effort=3,keep=none]"},
	} {
		runner := &previewRunner{}
		renderer, root := previewRenderer(t, runner)
		qualities := append(slices.Clone(Qualities), "q72")
		samples, err := renderer.RenderSamples(t.Context(), previewSource([]byte("photo"), 6000, 4000, imageformat.FormatNEF), format, qualities)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, quality := range qualities {
			got = append(got, string(samples.Pictures[quality]))
		}
		if original := string(samples.Original); samples.Width != 2560 || samples.Height != 1706 || original != "original.png"+losslessPNG || !slices.Equal(got, want) {
			t.Errorf("%s: %d x %d, %q, %q", format, samples.Width, samples.Height, original, got)
		}
		if len(runner.calls) != 2 {
			t.Errorf("%s: %d programs ran, want 2", format, len(runner.calls))
		}
		assertEmptyDirectory(t, root)
	}
}

func TestPreviewsAreWrittenAsChosen(t *testing.T) {
	t.Parallel()
	for _, format := range []PreviewFormat{PreviewJPEG, PreviewJXL} {
		written := map[PreviewQuality][]string{}
		for _, quality := range []PreviewQuality{QualityCompact, QualityBalanced, QualityFine} {
			chosen := PreviewEncoding{format, quality}
			if !chosen.Valid() {
				t.Errorf("%v is not valid", chosen)
			}
			renderer, _ := previewRenderer(t, &previewRunner{})
			err := renderer.RenderPreviews(t.Context(), previewSource([]byte("photo"), 6000, 4000, imageformat.FormatJPEG),
				[]PreviewSize{PreviewSmall, PreviewMedium, PreviewLarge, PreviewFull}, chosen, func(file PreviewFile) error {
					name, err := io.ReadAll(file.Reader)
					if file.Size == PreviewFull {
						if want := "full.jpg[jpegli=88]"; !strings.HasPrefix(string(name), want) {
							t.Errorf("%v: %s, want %s", chosen, name, want)
						}
						return err
					}
					if want := string(file.Size) + format.Ending() + "["; !strings.HasPrefix(string(name), want) {
						t.Errorf("%v: %s, want %s", chosen, name, want)
					}
					written[quality] = append(written[quality], string(name))
					return err
				})
			if err != nil {
				t.Fatal(err)
			}
		}
		compact, balanced, fine := written[QualityCompact], written[QualityBalanced], written[QualityFine]
		if !slices.Equal(compact[1:], balanced[1:]) || compact[0] == balanced[0] || fine[0] == balanced[0] || fine[2] == balanced[2] {
			t.Errorf("%s: compact %v, balanced %v, fine %v", format, compact, balanced, fine)
		}
	}
	for _, unknown := range []PreviewEncoding{
		{}, {"webp", QualityFine}, {"webp", "q72"}, {PreviewJPEG, "libjpeg-85"},
		{PreviewJPEG, "q49"}, {PreviewJPEG, "q96"}, {PreviewJPEG, "q072"}, {PreviewJPEG, "q+72"}, {PreviewJPEG, "72"}, {PreviewJPEG, "q7,effort=9"},
	} {
		if unknown.Valid() {
			t.Errorf("%v is valid", unknown)
		}
	}
}

func TestAnOwnNumberIsForLargePreviewsAndNeverSpoilsTheGrid(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		format        PreviewFormat
		quality       PreviewQuality
		small, large  string
		score         int
		smallIsNumber bool
	}{
		{PreviewJPEG, "q50", "[jpegli=83]", "[jpegli=50]", 0, false},
		{PreviewJPEG, "q68", "[jpegli=83]", "[jpegli=68]", 70, false},
		{PreviewJPEG, "q74", "[jpegli=83]", "[jpegli=74]", 73, false},
		{PreviewJPEG, "q82", "[jpegli=83]", "[jpegli=82]", 77, false},
		{PreviewJPEG, "q88", "[jpegli=88]", "[jpegli=88]", 81, true},
		{PreviewJXL, "q95", "[Q=95,effort=3,keep=none]", "[Q=95,effort=3,keep=none]", 0, true},
	} {
		encoding := PreviewEncoding{test.format, test.quality}
		if !encoding.Valid() {
			t.Errorf("%v is not valid", encoding)
		}
		small, large := encoding.options(PreviewSmall), encoding.options(PreviewLarge)
		if small != test.small || large != test.large || encoding.Score() != test.score {
			t.Errorf("%v: small %s, large %s, score %d, want %s, %s, %d", encoding, small, large, encoding.Score(), test.small, test.large, test.score)
		}
		// What is saved about a file has to say how it was made.
		if own := encoding.For(PreviewSmall).Quality == test.quality; own != test.smallIsNumber {
			t.Errorf("%v: the small one is saved as %s", encoding, encoding.For(PreviewSmall).Quality)
		}
	}
}

func TestPictureSizes(t *testing.T) {
	t.Parallel()
	if got, err := pictureSizes([]byte("(process:7): a warning\n540 360\n540 360\n2560 1707\n"), 2); err != nil || got[0] != image.Pt(540, 360) || got[1] != image.Pt(2560, 1707) {
		t.Errorf("sizes = %v, %v", got, err)
	}
	for _, printed := range []string{"", "540 360\n", "540 360\nwide\n"} {
		if got, err := pictureSizes([]byte(printed), 2); err == nil {
			t.Errorf("%q: sizes = %v", printed, got)
		}
	}
}

// A photo that is read for the first time is not copied again for its previews.
func TestInspectorHandsOverItsVerifiedCopy(t *testing.T) {
	t.Parallel()
	source := previewSource([]byte("photo"), 16, 24, imageformat.FormatJPEG)
	inspect := func(runner *fakeInspectionRunner, then func(Original)) error {
		inspector, err := newVIPSInspector(InspectionOptions{TemporaryRoot: t.TempDir()}, runner)
		if err != nil {
			t.Fatal(err)
		}
		_, err = inspector.Inspect(t.Context(), InspectionSource{
			Reader: bytes.NewReader([]byte("photo")), Bytes: source.Bytes, SHA256: source.SHA256, Format: source.Format, Then: then,
		})
		return err
	}
	runner := &previewRunner{}
	renderer, root := previewRenderer(t, runner)
	var copied string
	if err := inspect(&fakeInspectionRunner{fields: inspectionFieldFixture()}, func(original Original) {
		contents, err := io.ReadAll(original.Reader)
		if err != nil || string(contents) != "photo" || original.Width != 16 || original.Height != 24 {
			t.Errorf("original = %+v with %q, %v", original, contents, err)
		}
		copied = original.verified.path
		if err := renderer.RenderPreviews(t.Context(), original, []PreviewSize{PreviewSmall}, balancedJPEG, func(PreviewFile) error { return nil }); err != nil {
			t.Error(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 2 || !strings.HasPrefix(runner.calls[0][1], copied+"[") {
		t.Errorf("the previews were made with %v, want %s", runner.calls, copied)
	}
	if _, err := os.Stat(copied); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the copy is still there: %v", err)
	}
	assertEmptyDirectory(t, root)

	if err := inspect(&fakeInspectionRunner{fields: inspectionFieldFixture(), decodeError: errors.New("cut off")}, func(Original) {
		t.Error("got the original of a photo that cannot be read")
	}); err == nil {
		t.Error("the damaged photo was accepted")
	}
}

func TestRenderPreviewsReportsFailuresWithoutDetails(t *testing.T) {
	t.Parallel()
	sizes := []PreviewSize{PreviewSmall}
	ignore := func(PreviewFile) error { return nil }

	renderer, root := previewRenderer(t, &previewRunner{fail: errors.New("exit status 1")})
	err := renderer.RenderPreviews(t.Context(), previewSource([]byte("photo"), 60, 40, imageformat.FormatJPEG), sizes, balancedJPEG, ignore)
	if code, message, retryable := ClassifyRenderError(err); code != "media.preview_encode" || !retryable || strings.Contains(message, "secret") {
		t.Errorf("a broken photo: %s, %q, retryable %t", code, message, retryable)
	}
	if got := Cause(err); got != "exit status 1: secret detail of the decoder" {
		t.Errorf("cause for the log = %q", got)
	}
	assertEmptyDirectory(t, root)

	runner := &previewRunner{}
	renderer, root = previewRenderer(t, runner)
	changed := previewSource([]byte("photo"), 60, 40, imageformat.FormatJPEG)
	changed.Reader = strings.NewReader("other")
	if err := renderer.RenderPreviews(t.Context(), changed, sizes, balancedJPEG, ignore); err == nil || len(runner.calls) != 0 {
		t.Errorf("a changed original was used: %v", err)
	}
	assertEmptyDirectory(t, root)

	full := errors.New("the store is full")
	err = renderer.RenderPreviews(t.Context(), previewSource([]byte("photo"), 60, 40, imageformat.FormatJPEG), sizes, balancedJPEG,
		func(PreviewFile) error { return full })
	if !errors.Is(err, full) {
		t.Errorf("error = %v, want the error of the caller", err)
	}
	assertEmptyDirectory(t, root)
}

func assertEmptyDirectory(t *testing.T, directory string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 0 {
		t.Errorf("files left behind: %v, %v", entries, err)
	}
}
