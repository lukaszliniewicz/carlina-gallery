//go:build integration

package media

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"os"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testmedia"
)

// TestCameraPicturesWithLibvips needs the image tools, as TestRenderPreviewsWithLibvips
// does.
func TestCameraPicturesWithLibvips(t *testing.T) {
	if os.Getenv("CARLINA_PREVIEW_TEST_ENABLED") != "1" {
		t.Skip("CARLINA_PREVIEW_TEST_ENABLED is not set")
	}
	vips, profile, root := os.Getenv("CARLINA_DEEP_ZOOM_TEST_VIPS"), os.Getenv("CARLINA_PREVIEW_TEST_ICC_PROFILE"), t.TempDir()
	inspector, err := NewVIPSInspector(InspectionOptions{
		VIPSCommand: vips, VIPSHeaderCommand: "carlina-vipsheader-fields", RawCaptureMetadataCommand: "carlina-libraw-capabilities",
		PicturesCommand: PicturesProgram, ICCProfile: profile, TemporaryRoot: root,
	})
	if err != nil {
		t.Fatal(err)
	}
	renderer, err := NewRenderer(RendererOptions{
		VIPSCommand: vips, PicturesCommand: PicturesProgram, ICCProfile: profile, CameraPictureCommand: "carlina-libraw-capabilities",
		TemporaryRoot: root,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The camera was held upright: its left side is the top of the photo.
	held := []testmedia.EXIFField{{Tag: 0x0112, Value: uint16(6)}}
	picture := func(width, height int) []byte {
		return previewJPEG(t, previewPhoto(image.NewNRGBA(image.Rect(0, 0, width, height)), previewRed, previewBlue))
	}
	whole, small, same := picture(62, 46), picture(32, 24), picture(64, 48)
	for _, test := range []struct {
		name          string
		contents      []byte
		width, height int
		fromCamera    bool
	}{
		{"whole photo", testmedia.DNGWithJPEG(held, whole, 62, 46), 46, 62, true},
		{"picture for the screen of the camera", testmedia.DNGWithJPEG(held, small, 32, 24), 48, 64, false},
		{"damaged JPEG", testmedia.DNGWithJPEG(held, whole[:len(whole)-40], 62, 46), 48, 64, false},
		{"JPEG of the same size", testmedia.DNGWithJPEG(held, same, 64, 48), 48, 64, true},
		{"damaged JPEG of the same size", testmedia.DNGWithJPEG(held, same[:len(same)-40], 64, 48), 48, 64, false},
		{"no JPEG", testmedia.EXIF("II*\x00", testmedia.WithPicture(held, true), nil, nil), 48, 64, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			looks := func(what string, content io.Reader) {
				t.Helper()
				picture, err := jpeg.Decode(content)
				if err != nil {
					t.Errorf("%s: %v", what, err)
					return
				}
				size := picture.Bounds().Size()
				if size != image.Pt(test.width, test.height) {
					t.Errorf("%s: the picture has %v pixels", what, size)
				}
				reddish := func(at color.Color) bool { r, _, b, _ := at.RGBA(); return r > 2*b }
				bluish := func(at color.Color) bool { r, _, b, _ := at.RGBA(); return b > 2*r }
				upright := reddish(picture.At(size.X/2, size.Y/8)) && bluish(picture.At(size.X/2, size.Y*7/8))
				if upright != test.fromCamera {
					t.Errorf("%s: the picture of the camera is there and upright: %v", what, upright)
				}
			}
			previews := func(what string, original Original) {
				t.Helper()
				if err := renderer.RenderPreviews(t.Context(), original, []PreviewSize{PreviewSmall}, balancedJPEG, func(file PreviewFile) error {
					looks(what, file.Reader)
					return nil
				}); err != nil {
					t.Errorf("%s: %v: %s", what, err, Cause(err))
				}
			}
			original := previewSource(test.contents, test.width, test.height, imageformat.FormatDNG)
			original.CameraPicture = test.fromCamera
			for _, keep := range []bool{false, true} {
				inspection, err := inspector.Inspect(t.Context(), InspectionSource{
					Reader: bytes.NewReader(test.contents), Bytes: original.Bytes, SHA256: original.SHA256, Format: original.Format,
					KeepPixels: keep, Then: func(original Original) { previews("the first previews", original) },
				})
				if err != nil {
					t.Fatalf("%v: %s", err, Cause(err))
				}
				if inspection.Width != test.width || inspection.Height != test.height || inspection.CameraPicture != test.fromCamera {
					t.Errorf("the photo is %dx%d, from the camera: %v", inspection.Width, inspection.Height, inspection.CameraPicture)
				}
			}
			previews("previews made again", original)

			original.Reader = bytes.NewReader(test.contents)
			samples, err := NewSampleMaker(NewConverter(0)).Make(t.Context(), original, PreviewJPEG, Qualities)
			if err != nil {
				t.Fatalf("%v: %s", err, Cause(err))
			}
			looks("comparison of the qualities", bytes.NewReader(samples.Pictures[QualityBalanced]))

			plan, err := DeepZoomPlanForDimensions(test.width, test.height)
			if err != nil {
				t.Fatal(err)
			}
			original.Reader = bytes.NewReader(test.contents)
			pyramid, err := renderer.BeginDeepZoom(t.Context(), original, plan)
			if err != nil {
				t.Fatalf("%v: %s", err, Cause(err))
			}
			defer pyramid.Close() //nolint:errcheck
			tile, err := pyramid.OpenTile(t.Context(), pyramid.Tiles()[0])
			if err != nil {
				t.Fatal(err)
			}
			defer tile.Close() //nolint:errcheck
			looks("zoom", tile)
		})
	}
	assertEmptyDirectory(t, root)
}
