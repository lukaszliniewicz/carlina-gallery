package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"image/jpeg"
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

func TestPreviewMemoryLeavesRoomForDecoders(t *testing.T) {
	t.Parallel()
	const mebibyte = 1 << 20
	for _, test := range []struct {
		name          string
		format        imageformat.Format
		width, height int
		measured      int64
	}{
		{"progressive JPEG", imageformat.FormatJPEG, 8192, 5464, 330 * mebibyte},
		{"JPEG XL", imageformat.FormatJXL, 8192, 5464, 301 * mebibyte},
		{"AVIF", imageformat.FormatAVIF, 8192, 5464, 680 * mebibyte},
		{"RAW", imageformat.FormatDNG, 8192, 5464, 756 * mebibyte},
		{"RAW with 24 megapixels", imageformat.FormatDNG, 6000, 4000, 417 * mebibyte},
	} {
		if got := PreviewMemory(test.format, test.width, test.height); got < test.measured || got > 2*test.measured {
			t.Errorf("%s: %d MiB, measured %d MiB", test.name, got/mebibyte, test.measured/mebibyte)
		}
	}
	if got := PreviewMemory(imageformat.FormatDNG, 60000, 60000); got != 64*mebibyte+2<<30 {
		t.Errorf("largest need = %d", got)
	}
}

// previewRunner takes the place of vips: it writes a JPEG of the asked size.
type previewRunner struct {
	calls [][]string
	fail  error
}

func (runner *previewRunner) Run(_ context.Context, _ string, arguments ...string) ([]byte, error) {
	arguments = arguments[slices.Index(arguments, "thumbnail"):]
	runner.calls = append(runner.calls, arguments)
	if runner.fail != nil {
		return []byte("secret detail of the decoder"), runner.fail
	}
	edge, err := strconv.Atoi(arguments[3])
	if err != nil {
		return nil, err
	}
	var picture bytes.Buffer
	if err := jpeg.Encode(&picture, image.NewGray(image.Rect(0, 0, edge, max(1, edge*2/3))), nil); err != nil {
		return nil, err
	}
	path, _, _ := strings.Cut(arguments[2], "[")
	return nil, os.WriteFile(path, picture.Bytes(), 0o600)
}

func previewTransformer(t *testing.T, runner commandRunner) (*VIPSDerivativeTransformer, string) {
	t.Helper()
	profile := filepath.Join(t.TempDir(), "srgb.icc")
	if err := os.WriteFile(profile, testICCProfile(), 0o600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	transformer, err := newVIPSDerivativeTransformer(DerivativeOptions{
		VIPSCommand: "test-vips", ICCProfile: profile, TemporaryRoot: root, MaximumSourceBytes: 1024,
	}, runner)
	if err != nil {
		t.Fatal(err)
	}
	return transformer, root
}

func previewSource(contents []byte, width, height int, format imageformat.Format) DerivativeSource {
	digest := sha256.Sum256(contents)
	return DerivativeSource{
		Reader: bytes.NewReader(contents), Bytes: int64(len(contents)), SHA256: hex.EncodeToString(digest[:]),
		Width: width, Height: height, Format: format,
	}
}

func TestRenderPreviewsReadsTheOriginalOnce(t *testing.T) {
	t.Parallel()
	runner := &previewRunner{}
	transformer, root := previewTransformer(t, runner)
	var got []PreviewFile
	err := transformer.RenderPreviews(t.Context(), previewSource([]byte("photo"), 6000, 4000, imageformat.FormatNEF),
		[]PreviewSize{PreviewSmall, PreviewMedium, PreviewLarge}, func(file PreviewFile) error {
			got = append(got, PreviewFile{Size: file.Size, Width: file.Width, Height: file.Height})
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	want := []PreviewFile{
		{Size: PreviewSmall, Width: 540, Height: 360},
		{Size: PreviewMedium, Width: 768, Height: 512},
		{Size: PreviewLarge, Width: 2560, Height: 1706},
	}
	if !slices.Equal(got, want) {
		t.Errorf("previews = %+v, want %+v", got, want)
	}
	if len(runner.calls) != 4 {
		t.Fatalf("vips ran %d times, want 4", len(runner.calls))
	}
	if input := runner.calls[0][1]; !strings.Contains(input, "source.nef[") || !strings.Contains(input, "bitdepth=16") {
		t.Errorf("the original was read as %q", input)
	}
	for _, call := range runner.calls[1:] {
		if strings.Contains(call[1], "source") {
			t.Errorf("the original was read again: %v", call)
		}
	}
	assertEmptyDirectory(t, root)
}

func TestRenderPreviewsReportsFailuresWithoutDetails(t *testing.T) {
	t.Parallel()
	sizes := []PreviewSize{PreviewSmall}
	ignore := func(PreviewFile) error { return nil }

	transformer, root := previewTransformer(t, &previewRunner{fail: errors.New("exit status 1")})
	err := transformer.RenderPreviews(t.Context(), previewSource([]byte("photo"), 60, 40, imageformat.FormatJPEG), sizes, ignore)
	if code, message, retryable := ClassifyDerivativeError(err); code != "media.derivative_encode" || !retryable || strings.Contains(message, "secret") {
		t.Errorf("a broken photo: %s, %q, retryable %t", code, message, retryable)
	}
	assertEmptyDirectory(t, root)

	runner := &previewRunner{}
	transformer, root = previewTransformer(t, runner)
	changed := previewSource([]byte("photo"), 60, 40, imageformat.FormatJPEG)
	changed.Reader = strings.NewReader("other")
	if err := transformer.RenderPreviews(t.Context(), changed, sizes, ignore); err == nil || len(runner.calls) != 0 {
		t.Errorf("a changed original was used: %v", err)
	}
	assertEmptyDirectory(t, root)

	full := errors.New("the store is full")
	err = transformer.RenderPreviews(t.Context(), previewSource([]byte("photo"), 60, 40, imageformat.FormatJPEG), sizes,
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
