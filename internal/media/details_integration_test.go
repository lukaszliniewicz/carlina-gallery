//go:build integration

package media

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testmedia"
)

// TestDetailsWithLibvips needs the image tools, as TestRenderPreviewsWithLibvips
// does.
func TestDetailsWithLibvips(t *testing.T) {
	if os.Getenv("CARLINA_PREVIEW_TEST_ENABLED") != "1" {
		t.Skip("CARLINA_PREVIEW_TEST_ENABLED is not set")
	}
	inspector, err := NewVIPSInspector(InspectionOptions{
		VIPSHeaderCommand: "carlina-vipsheader-fields", RawCaptureMetadataCommand: "carlina-libraw-capabilities", TemporaryRoot: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	xmp := []byte(`<x:xmpmeta xmlns:x="adobe:ns:meta/"><rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">
		<rdf:Description xmlns:xmp="http://ns.adobe.com/xap/1.0/" xmp:Rating="4"/></rdf:RDF></x:xmpmeta>` + strings.Repeat(" ", 60_000))
	iptc := testmedia.IPTC(5, "The lake")
	photo := []testmedia.EXIFField{{Tag: 0x010f, Value: "Example"}, {Tag: 0x0110, Value: "Example One"}}
	camera := []testmedia.EXIFField{{Tag: 0x829d, Value: testmedia.Fractions{{28, 10}}}, {Tag: 0xa434, Value: "Example \xe950mm"}}
	place := []testmedia.EXIFField{
		{Tag: 1, Value: "N"}, {Tag: 2, Value: testmedia.Fractions{{48, 1}, {30, 1}, {0, 1}}},
		{Tag: 3, Value: "E"}, {Tag: 4, Value: testmedia.Fractions{{9, 1}, {15, 1}, {0, 1}}}, {Tag: 6, Value: testmedia.Fractions{{5, 2}}},
	}
	jpeg := testmedia.JPEGWithMetadata(previewJPEG(t, previewPhoto(image.NewNRGBA(image.Rect(0, 0, 64, 48)), previewRed, previewBlue)),
		// The orientation does not exist, which is no reason to refuse the photo.
		testmedia.EXIF("II*\x00", append(photo[:len(photo):len(photo)], testmedia.EXIFField{Tag: 0x0112, Value: uint16(9)}), camera, place), xmp, iptc)
	converted := func(suffix string) []byte {
		t.Helper()
		directory := t.TempDir()
		input, output := filepath.Join(directory, "input.jpg"), filepath.Join(directory, "output"+suffix)
		if err := os.WriteFile(input, jpeg, 0o600); err != nil {
			t.Fatal(err)
		}
		if message, err := exec.CommandContext(t.Context(), "vips", "copy", input, output).CombinedOutput(); err != nil {
			t.Fatalf("vips copy: %v: %s", err, message)
		}
		contents, err := os.ReadFile(output)
		if err != nil {
			t.Fatal(err)
		}
		return contents
	}
	edited := append(photo[:len(photo):len(photo)], testmedia.EXIFField{Tag: 0x02bc, Value: testmedia.Undefined(xmp)},
		testmedia.EXIFField{Tag: 0x83bb, Value: testmedia.Undefined(iptc)})

	for _, test := range []struct {
		name     string
		contents []byte
		format   imageformat.Format
		// libvips writes IPTC only into some formats.
		title string
	}{
		{"JPEG", jpeg, imageformat.FormatJPEG, "The lake"},
		{"WebP", converted(".webp"), imageformat.FormatWebP, ""},
		{"PNG", converted(".png"), imageformat.FormatPNG, ""},
		{"JPEG XL", converted(".jxl"), imageformat.FormatJXL, ""},
		{"AVIF", converted(".avif"), imageformat.FormatAVIF, ""},
		{"HEIC", converted(".heic"), imageformat.FormatHEIC, ""},
		{"TIFF", testmedia.EXIF("II*\x00", testmedia.WithPicture(edited, false), camera, place), imageformat.FormatTIFF, "The lake"},
		{"DNG", testmedia.EXIF("II*\x00", testmedia.WithPicture(edited, true), camera, place), imageformat.FormatDNG, "The lake"},
		// As some phones write it.
		{"DNG with one directory", testmedia.EXIF("II*\x00", append(testmedia.WithPicture(edited, true), camera...), nil, place), imageformat.FormatDNG, "The lake"},
	} {
		t.Run(test.name, func(t *testing.T) {
			digest := sha256.Sum256(test.contents)
			inspection, err := inspector.Inspect(t.Context(), InspectionSource{
				Reader: bytes.NewReader(test.contents), Bytes: int64(len(test.contents)), SHA256: hex.EncodeToString(digest[:]), Format: test.format,
			})
			if err != nil {
				t.Fatal(err)
			}
			details := inspection.Details
			if inspection.Width != 64 || inspection.Height != 48 || inspection.Orientation != 1 {
				t.Errorf("the photo is %dx%d, orientation %d", inspection.Width, inspection.Height, inspection.Orientation)
			}
			if details.CameraMake != "Example" || details.CameraModel != "Example One" || details.Lens != "Example é50mm" ||
				details.Aperture == nil || *details.Aperture != 2.8 || details.Rating == nil || *details.Rating != 4 || details.Title != test.title {
				t.Errorf("details = %+v", details)
			}
			if place := details.Location; place == nil || place.Latitude != 48.5 || place.Longitude != 9.25 || place.AltitudeM == nil || *place.AltitudeM != 2.5 {
				t.Errorf("place = %+v", place)
			}
		})
	}
}
