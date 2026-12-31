//go:build integration

package media

import (
	"bytes"
	"cmp"
	"errors"
	"image"
	"image/color"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

// A new JPEG is read once for its check and its previews. That has to find the same
// damage, and make the same previews, as reading it twice. It needs the image tools, as
// TestRenderPreviewsWithLibvips does.
func TestANewJPEGReadOnceIsLikeReadTwice(t *testing.T) {
	if os.Getenv("CARLINA_PREVIEW_TEST_ENABLED") != "1" {
		t.Skip("CARLINA_PREVIEW_TEST_ENABLED is not set")
	}
	vips, profile, root := cmp.Or(os.Getenv("CARLINA_DEEP_ZOOM_TEST_VIPS"), "vips"), os.Getenv("CARLINA_PREVIEW_TEST_ICC_PROFILE"), t.TempDir()
	inspector, err := NewVIPSInspector(InspectionOptions{
		VIPSCommand: vips, VIPSHeaderCommand: "carlina-vipsheader-fields", RawCaptureMetadataCommand: "carlina-libraw-capabilities",
		PicturesCommand: PicturesProgram, ICCProfile: profile, TemporaryRoot: root,
	})
	if err != nil {
		t.Fatal(err)
	}
	renderer, err := NewRenderer(RendererOptions{VIPSCommand: vips, PicturesCommand: PicturesProgram, ICCProfile: profile, TemporaryRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	const width, height = 2400, 1600
	random := rand.New(rand.NewPCG(1, 2))
	noisy := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			noisy.SetNRGBA(x, y, color.NRGBA{R: uint8(x / 10), G: uint8(y / 7), B: uint8(random.IntN(256)), A: 255})
		}
	}
	plain := previewJPEG(t, noisy)
	turned, err := injectEXIFOrientation(plain, 6)
	if err != nil {
		t.Fatal(err)
	}
	progressive := func() []byte {
		folder := t.TempDir()
		input, output := filepath.Join(folder, "input.jpg"), filepath.Join(folder, "output.jpg")
		if err := os.WriteFile(input, plain, 0o600); err != nil {
			t.Fatal(err)
		}
		if message, err := exec.CommandContext(t.Context(), vips, "copy", input, output+"[interlace]").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, message)
		}
		contents, err := os.ReadFile(output)
		if err != nil {
			t.Fatal(err)
		}
		return contents
	}()
	broken := func(contents []byte, change func([]byte) []byte) []byte { return change(bytes.Clone(contents)) }
	half := func(contents []byte) []byte { return contents[:len(contents)/2] }
	erased := func(contents []byte) []byte {
		clear(contents[len(contents)/2 : len(contents)/2+4096])
		return contents
	}

	sizes := []PreviewSize{PreviewSmall, PreviewMedium}
	for _, test := range []struct {
		name     string
		contents []byte
		width    int
		height   int
		once     bool // whether one pass is enough
		refused  bool
	}{
		{"plain", plain, width, height, true, false},
		{"turned", turned, height, width, true, false},
		{"progressive", progressive, width, height, true, false},
		{"unusable colour profile", withColourProfile(t, plain, testICCProfile()), width, height, true, false},
		{"small", previewJPEG(t, previewPhoto(image.NewNRGBA(image.Rect(0, 0, 60, 40)), previewRed, previewBlue)), 60, 40, true, false},
		{"half of it", broken(plain, half), width, height, false, true},
		{"half of a progressive one", broken(progressive, half), width, height, false, true},
		{"a part erased, which no decoder notices", broken(plain, erased), width, height, true, false},
		{"a part of a progressive one erased", broken(progressive, erased), width, height, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := previewSource(test.contents, test.width, test.height, imageformat.FormatJPEG)
			read := func(wanted []PreviewSize) (files [][]byte, once bool, err error) {
				_, err = inspector.Inspect(t.Context(), InspectionSource{
					Reader: bytes.NewReader(test.contents), Bytes: source.Bytes, SHA256: source.SHA256, Format: source.Format, Previews: wanted,
					Then: func(original Original) {
						once = original.decoded != nil
						if err := renderer.RenderPreviews(t.Context(), original, sizes, PreviewEncoding{PreviewJXL, QualityBalanced}, func(file PreviewFile) error {
							contents, err := io.ReadAll(file.Reader)
							files = append(files, contents)
							return err
						}); err != nil {
							t.Errorf("%v: %s", err, Cause(err))
						}
					},
				})
				return files, once, err
			}
			twice, once, err := read(nil)
			if once {
				t.Error("the photo was read once although nobody said which previews it gets")
			}
			fast, once, fastErr := read(sizes)
			if once != test.once {
				t.Errorf("read once: %v, want %v", once, test.once)
			}
			if refused := err != nil; refused != test.refused || (fastErr != nil) != refused {
				t.Fatalf("read twice: %v (%s), read once: %v (%s)", err, Cause(err), fastErr, Cause(fastErr))
			}
			if err != nil {
				var first, second *InspectionError
				if !errors.As(err, &first) || !errors.As(fastErr, &second) || first.Code != second.Code {
					t.Errorf("read twice: %v, read once: %v", err, fastErr)
				}
				return
			}
			if len(fast) != len(sizes) || len(twice) != len(sizes) {
				t.Fatalf("made %d and %d previews", len(twice), len(fast))
			}
			for index := range sizes {
				if !bytes.Equal(twice[index], fast[index]) {
					t.Errorf("%s differs", sizes[index])
				}
			}
		})
	}
	assertEmptyDirectory(t, root)
}
