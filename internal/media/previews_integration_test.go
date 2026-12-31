//go:build integration

package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"math/bits"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testmedia"
)

var (
	previewRed   = color.NRGBA{R: 220, G: 30, B: 30, A: 255}
	previewGreen = color.NRGBA{R: 30, G: 200, B: 30, A: 255}
	previewBlue  = color.NRGBA{R: 30, G: 30, B: 220, A: 255}
	previewWhite = color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	previewGrey  = color.NRGBA{R: 128, G: 128, B: 128, A: 255}
)

// previewPhoto has the colour left in its left half and the colour right in the
// other one.
func previewPhoto(picture draw.Image, left, right color.Color) image.Image {
	bounds := picture.Bounds()
	middle := bounds.Dx() / 2
	draw.Draw(picture, image.Rect(0, 0, middle, bounds.Dy()), image.NewUniform(left), image.Point{}, draw.Src)
	draw.Draw(picture, image.Rect(middle, 0, bounds.Dx(), bounds.Dy()), image.NewUniform(right), image.Point{}, draw.Src)
	return picture
}

func previewJPEG(t *testing.T, picture image.Image) []byte {
	t.Helper()
	var contents bytes.Buffer
	if err := jpeg.Encode(&contents, picture, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return contents.Bytes()
}

func previewPNG(t *testing.T, picture image.Image) []byte {
	t.Helper()
	var contents bytes.Buffer
	if err := png.Encode(&contents, picture); err != nil {
		t.Fatal(err)
	}
	return contents.Bytes()
}

// withColourProfile embeds a profile that fits into one segment of a JPEG.
func withColourProfile(t *testing.T, original, profile []byte) []byte {
	t.Helper()
	payload := append([]byte("ICC_PROFILE\x00\x01\x01"), profile...)
	length := len(payload) + 2
	if length > 0xffff {
		t.Fatal("the profile needs more than one segment")
	}
	contents := append([]byte{0xff, 0xd8, 0xff, 0xe2, byte(length >> 8), byte(length)}, payload...)
	return append(contents, original[2:]...)
}

func asJPEG(t *testing.T, contents []byte) []byte {
	t.Helper()
	converted, err := NewConverter(0).JPEG(t.Context(), "a preview", func(context.Context) ([]byte, error) { return contents, nil })
	if err != nil {
		t.Fatalf("%v: %s", err, Cause(err))
	}
	return converted
}

// TestRenderPreviewsWithLibvips needs the image tools; see the variables below.
// To make its HEIC file it needs an encoder, which the image does not have:
// .github/workflows/image.yml installs one.
func TestRenderPreviewsWithLibvips(t *testing.T) {
	if os.Getenv("CARLINA_PREVIEW_TEST_ENABLED") != "1" {
		t.Skip("CARLINA_PREVIEW_TEST_ENABLED is not set")
	}
	vips := os.Getenv("CARLINA_PREVIEW_TEST_VIPS")
	if vips == "" {
		vips = "vips"
	}
	root := t.TempDir()
	renderer, err := NewRenderer(RendererOptions{
		VIPSCommand: vips, PicturesCommand: "carlina-pictures", ICCProfile: os.Getenv("CARLINA_PREVIEW_TEST_ICC_PROFILE"), TemporaryRoot: root,
	})
	if err != nil {
		t.Fatal(err)
	}
	convert := func(contents []byte, suffix string, arguments ...string) []byte {
		t.Helper()
		directory := t.TempDir()
		input, output := filepath.Join(directory, "input.png"), filepath.Join(directory, "output"+suffix)
		if err := os.WriteFile(input, contents, 0o600); err != nil {
			t.Fatal(err)
		}
		command := append([]string{arguments[0], input, output}, arguments[1:]...)
		if message, err := exec.CommandContext(t.Context(), vips, command...).CombinedOutput(); err != nil {
			t.Fatalf("vips %s: %v: %s", arguments[0], err, message)
		}
		converted, err := os.ReadFile(output)
		if err != nil {
			t.Fatal(err)
		}
		return converted
	}

	colours := previewPhoto(image.NewNRGBA(image.Rect(0, 0, 1200, 800)), previewRed, previewBlue)
	plain := [3]image.Point{{X: 540, Y: 360}, {X: 768, Y: 512}, {X: 1200, Y: 800}}
	transparent := previewPhoto(image.NewNRGBA(image.Rect(0, 0, 1200, 800)), color.NRGBA{R: 30, G: 200, B: 30}, previewBlue)
	upright, err := injectEXIFOrientation(previewJPEG(t, colours), 6)
	if err != nil {
		t.Fatal(err)
	}
	// With the tags of red and blue exchanged, red in the file means blue.
	exchanged := bytes.Clone(renderer.profile)
	tags := exchanged[132 : 132+12*binary.BigEndian.Uint32(exchanged[128:])]
	for tag := tags; len(tag) > 0; tag = tag[12:] {
		switch string(tag[:4]) {
		case "rXYZ":
			copy(tag, "bXYZ")
		case "bXYZ":
			copy(tag, "rXYZ")
		}
	}

	for _, test := range []struct {
		name          string
		contents      []byte
		format        imageformat.Format
		width, height int
		want          [3]image.Point
		// The colours are those of the left and right end. In a photo that was
		// turned, they are at the top and bottom.
		first, last color.NRGBA
	}{
		{"JPEG", previewJPEG(t, colours), imageformat.FormatJPEG, 1200, 800, plain, previewRed, previewBlue},
		{"turned", upright, imageformat.FormatJPEG, 800, 1200,
			[3]image.Point{{X: 360, Y: 540}, {X: 512, Y: 768}, {X: 800, Y: 1200}}, previewRed, previewBlue},
		{"transparent", previewPNG(t, transparent), imageformat.FormatPNG, 1200, 800, plain, previewWhite, previewBlue},
		{"16 bit", previewPNG(t, previewPhoto(image.NewNRGBA64(image.Rect(0, 0, 1200, 800)), previewGreen, previewBlue)),
			imageformat.FormatPNG, 1200, 800, plain, previewGreen, previewBlue},
		{"grey", previewJPEG(t, previewPhoto(image.NewGray(image.Rect(0, 0, 1200, 800)), previewGrey, previewWhite)),
			imageformat.FormatJPEG, 1200, 800, plain, previewGrey, previewWhite},
		{"grey with 16 bit", previewPNG(t, previewPhoto(image.NewGray16(image.Rect(0, 0, 1200, 800)), previewGrey, previewWhite)),
			imageformat.FormatPNG, 1200, 800, plain, previewGrey, previewWhite},
		{"CMYK", convert(previewPNG(t, previewPhoto(image.NewNRGBA(image.Rect(0, 0, 1200, 800)), previewGrey, previewWhite)), ".jpg", "colourspace", "cmyk"),
			imageformat.FormatJPEG, 1200, 800, plain, previewGrey, previewWhite},
		{"another colour profile", withColourProfile(t, previewJPEG(t, colours), exchanged), imageformat.FormatJPEG, 1200, 800, plain,
			color.NRGBA{R: 30, G: 30, B: 220, A: 255}, color.NRGBA{R: 220, G: 30, B: 30, A: 255}},
		{"unusable colour profile", withColourProfile(t, previewJPEG(t, colours), testICCProfile()), imageformat.FormatJPEG, 1200, 800, plain,
			previewRed, previewBlue},
		{"panorama", previewJPEG(t, previewPhoto(image.NewNRGBA(image.Rect(0, 0, 6000, 600)), previewRed, previewBlue)), imageformat.FormatJPEG, 6000, 600,
			[3]image.Point{{X: 1080, Y: 108}, {X: 768, Y: 77}, {X: 2560, Y: 256}}, previewRed, previewBlue},
		{"tiny", previewPNG(t, previewPhoto(image.NewNRGBA(image.Rect(0, 0, 24, 16)), previewRed, previewBlue)), imageformat.FormatPNG, 24, 16,
			[3]image.Point{{X: 24, Y: 16}, {X: 24, Y: 16}, {X: 24, Y: 16}}, previewRed, previewBlue},
		{"TIFF", convert(previewPNG(t, colours), ".tif", "copy"), imageformat.FormatTIFF, 1200, 800, plain, previewRed, previewBlue},
		{"WebP", convert(previewPNG(t, colours), ".webp", "copy"), imageformat.FormatWebP, 1200, 800, plain, previewRed, previewBlue},
		{"AVIF", convert(previewPNG(t, colours), ".avif", "copy"), imageformat.FormatAVIF, 1200, 800, plain, previewRed, previewBlue},
		{"JPEG XL", convert(previewPNG(t, colours), ".jxl", "copy"), imageformat.FormatJXL, 1200, 800, plain, previewRed, previewBlue},
		{"HEIC", convert(previewPNG(t, colours), ".heic", "copy"), imageformat.FormatHEIC, 1200, 800, plain, previewRed, previewBlue},
	} {
		for _, format := range []PreviewFormat{PreviewJPEG, PreviewJXL} {
			t.Run(test.name+" as "+string(format), func(t *testing.T) {
				sizes := []PreviewSize{PreviewSmall, PreviewMedium, PreviewLarge}
				var got [3]image.Point
				err := renderer.RenderPreviews(t.Context(), previewSource(test.contents, test.width, test.height, test.format),
					sizes, PreviewEncoding{format, QualityBalanced}, func(file PreviewFile) error {
						contents, err := io.ReadAll(file.Reader)
						if err != nil {
							return err
						}
						if format == PreviewJXL {
							if !bytes.HasPrefix(contents, []byte{0xff, 0x0a}) {
								t.Errorf("%s: starts with %x, want JPEG XL without metadata", file.Size, contents[:2])
							}
							contents = asJPEG(t, contents)
						}
						picture, err := jpeg.Decode(bytes.NewReader(contents))
						if err != nil {
							return err
						}
						size := picture.Bounds().Size()
						if size != image.Pt(file.Width, file.Height) {
							t.Errorf("%s: reported as %dx%d, is %v", file.Size, file.Width, file.Height, size)
						}
						got[slices.Index(sizes, file.Size)] = size
						if picture.ColorModel() != color.YCbCrModel {
							t.Errorf("%s: colour model %T, want three channels", file.Size, picture.At(0, 0))
						}
						if !bytes.Contains(contents, []byte("ICC_PROFILE\x00")) || bytes.Contains(contents, []byte("Exif\x00")) {
							t.Errorf("%s: want the sRGB profile and no other metadata", file.Size)
						}
						first, last := picture.At(2, 2), picture.At(size.X-3, size.Y-3)
						if !colorNear(color.NRGBAModel.Convert(first).(color.NRGBA), test.first, 12) ||
							!colorNear(color.NRGBAModel.Convert(last).(color.NRGBA), test.last, 12) {
							t.Errorf("%s: colours %v and %v, want %v and %v", file.Size, first, last, test.first, test.last)
						}
						return nil
					})
				if err != nil {
					t.Fatal(err)
				}
				if got != test.want {
					t.Errorf("sizes = %v, want %v", got, test.want)
				}
			})
		}
	}

	// The pixels of this DNG are noise, so only reading and sizing are checked.
	t.Run("RAW", func(t *testing.T) {
		contents := testmedia.EXIF("II*\x00", testmedia.WithPicture(nil, true), nil, nil)
		var got []image.Point
		err := renderer.RenderPreviews(t.Context(), previewSource(contents, 64, 48, imageformat.FormatDNG),
			[]PreviewSize{PreviewSmall}, balancedJPEG, func(file PreviewFile) error {
				picture, err := jpeg.Decode(file.Reader)
				if err == nil {
					got = append(got, picture.Bounds().Size())
				}
				return err
			})
		if err != nil || len(got) != 1 || got[0] != image.Pt(64, 48) {
			t.Errorf("sizes = %v, %v", got, err)
		}
	})

	// A dark photo stays dark, and is lightened only by as much as all others or as
	// the file asks for.
	for stops, want := range map[int32]uint8{0: 58, 2: 117} {
		t.Run(fmt.Sprintf("light of a RAW photo, %d stops", stops), func(t *testing.T) {
			fields := append(testmedia.WithPicture(nil, true), testmedia.EXIFField{Tag: 0xc62a, Value: testmedia.SignedFractions{{stops, 1}}})
			pixels := slices.IndexFunc(fields, func(field testmedia.EXIFField) bool { return field.Tag == 0x0111 })
			fields[pixels].Value = uint32(len(testmedia.EXIF("II*\x00", fields, nil, nil)))
			contents := append(testmedia.EXIF("II*\x00", fields, nil, nil), bytes.Repeat([]byte{0, 8}, 64*48)...)
			err := renderer.RenderPreviews(t.Context(), previewSource(contents, 64, 48, imageformat.FormatDNG),
				[]PreviewSize{PreviewSmall}, balancedJPEG, func(file PreviewFile) error {
					picture, err := jpeg.Decode(file.Reader)
					if err != nil {
						return err
					}
					if got := color.GrayModel.Convert(picture.At(32, 24)).(color.Gray).Y; max(got, want)-min(got, want) > 6 {
						t.Errorf("light = %d, want about %d", got, want)
					}
					return nil
				})
			if err != nil {
				t.Fatal(err)
			}
		})
	}

	t.Run("incomplete file", func(t *testing.T) {
		contents := previewJPEG(t, colours)
		err := renderer.RenderPreviews(context.Background(),
			previewSource(contents[:len(contents)/2], 1200, 800, imageformat.FormatJPEG), []PreviewSize{PreviewSmall}, balancedJPEG,
			func(PreviewFile) error { return nil })
		if code, _, _ := ClassifyRenderError(err); code != "media.preview_encode" {
			t.Errorf("error = %v", err)
		}
	})
	assertEmptyDirectory(t, root)

	t.Run("samples", func(t *testing.T) {
		contents, photo := facePicture(t, "group.jpg")
		size := photo.Bounds().Size()
		for _, format := range PreviewFormats {
			samples, err := renderer.RenderSamples(t.Context(), previewSource(contents, size.X, size.Y, imageformat.FormatJPEG), format, []PreviewQuality{"q60", QualityCompact, QualityBalanced, "q80", QualityFine, "q95"})
			if err != nil {
				t.Fatal(err)
			}
			original, err := png.Decode(bytes.NewReader(samples.Original))
			if err != nil || original.Bounds().Size() != image.Pt(samples.Width, samples.Height) || max(samples.Width, samples.Height) != min(max(size.X, size.Y), 2560) {
				t.Fatalf("original of %d x %d, %v", samples.Width, samples.Height, err)
			}
			if bytes.Contains(samples.Original, []byte("eXIf")) || bytes.Contains(samples.Original, []byte("tEXt")) {
				t.Error("the original without loss has metadata")
			}
			smaller := 0
			for _, quality := range []PreviewQuality{"q60", QualityCompact, QualityBalanced, "q80", QualityFine, "q95"} {
				sample := samples.Pictures[quality]
				if len(sample) <= smaller || len(sample) >= len(samples.Original) {
					t.Errorf("%s as %s has %d bytes after %d", quality, format, len(sample), smaller)
				}
				smaller = len(sample)
				var picture image.Image
				if format == PreviewJXL {
					if sample, err = NewSampleMaker(NewConverter(0)).PNG(t.Context(), sample); err == nil {
						picture, err = png.Decode(bytes.NewReader(sample))
					}
				} else {
					picture, err = jpeg.Decode(bytes.NewReader(sample))
				}
				if err != nil {
					t.Fatal(err)
				}
				for _, place := range []image.Point{{X: 5, Y: 5}, {X: samples.Width / 2, Y: samples.Height / 2}, {X: samples.Width - 6, Y: samples.Height - 6}} {
					got, want := color.NRGBAModel.Convert(picture.At(place.X, place.Y)).(color.NRGBA), color.NRGBAModel.Convert(original.At(place.X, place.Y)).(color.NRGBA)
					if picture.Bounds() != original.Bounds() || !colorNear(got, want, 40) {
						t.Errorf("%s as %s: %v at %v, want about %v", quality, format, got, place, want)
					}
				}
			}
		}
	})
	assertEmptyDirectory(t, root)

	// Galleries have fingerprints of small previews that libjpeg-turbo wrote.
	t.Run("fingerprints", func(t *testing.T) {
		for _, name := range []string{"colour.jpg", "group.jpg"} {
			contents, photo := facePicture(t, name)
			size := photo.Bounds().Size()
			edge := strconv.Itoa(previewEdge(PreviewSmall, size.X, size.Y))
			before, err := jpeg.Decode(bytes.NewReader(convert(contents, ".jpg", "thumbnail", edge, "--height", edge)))
			if err != nil {
				t.Fatal(err)
			}
			for _, format := range []PreviewFormat{PreviewJPEG, PreviewJXL} {
				err := renderer.RenderPreviews(t.Context(), previewSource(contents, size.X, size.Y, imageformat.FormatJPEG),
					[]PreviewSize{PreviewSmall}, PreviewEncoding{format, QualityBalanced}, func(file PreviewFile) error {
						if differ := bits.OnesCount64(*file.Fingerprint ^ Fingerprint(before)); differ > 2 {
							t.Errorf("%s as %s: %d bits differ", name, format, differ)
						}
						return nil
					})
				if err != nil {
					t.Fatal(err)
				}
			}
		}
	})
}
