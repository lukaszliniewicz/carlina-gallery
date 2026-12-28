//go:build integration

package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testmedia"
)

func TestRendererRealDeepZoom(t *testing.T) {
	if os.Getenv("CARLINA_DEEP_ZOOM_TEST_ENABLED") != "1" {
		t.Skip("CARLINA_DEEP_ZOOM_TEST_ENABLED is not set")
	}
	vipsCommand := strings.TrimSpace(os.Getenv("CARLINA_DEEP_ZOOM_TEST_VIPS"))
	if !filepath.IsAbs(vipsCommand) {
		t.Fatal("CARLINA_DEEP_ZOOM_TEST_VIPS must be an absolute qualified vips command")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	renderer, err := NewRenderer(RendererOptions{
		VIPSCommand: vipsCommand, ICCProfile: os.Getenv("CARLINA_PREVIEW_TEST_ICC_PROFILE"),
		MaximumSourceBytes: 16 << 20, MaximumOutputBytes: 16 << 20, TemporaryRoot: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewRenderer() error = %v", err)
	}
	orientedFixture, err := testmedia.InspectionJPEG()
	if err != nil {
		t.Fatalf("InspectionJPEG() error = %v", err)
	}
	t.Run("EXIF orientation", func(t *testing.T) {
		assertNativeDeepZoomPyramid(t, ctx, renderer, orientedFixture, 16, 24, []int{1}, 1,
			map[string]string{"s1/0/0": "full/16,24/0/default.jpg"}, nil)
	})
	t.Run("whole one tile IIIF3 path", func(t *testing.T) {
		fixture := deterministicDeepZoomIntegrationJPEG(t, 512, 512)
		assertNativeDeepZoomPyramid(t, ctx, renderer, fixture, 512, 512, []int{1}, 1,
			map[string]string{"s1/0/0": "full/512,512/0/default.jpg"}, nil)
	})
	t.Run("one axis explicit right edge", func(t *testing.T) {
		fixture := deterministicDeepZoomIntegrationJPEG(t, 1025, 513)
		assertNativeDeepZoomPyramid(t, ctx, renderer, fixture, 1025, 513, []int{1, 2, 4}, 9,
			map[string]string{"s2/1/0": "1024,0,1,513/1,257/0/default.jpg"}, nil)
	})
	t.Run("multi-level IIIF3 inventory", func(t *testing.T) {
		fixture := deterministicDeepZoomIntegrationJPEG(t, 1025, 769)
		assertNativeDeepZoomPyramid(t, ctx, renderer, fixture, 1025, 769, []int{1, 2, 4}, 9,
			map[string]string{"s4/0/0": "full/257,193/0/default.jpg"}, nil)
	})
	t.Run("thin edge canonical dedupe", func(t *testing.T) {
		fixture := deterministicDeepZoomIntegrationJPEG(t, 1025, 1)
		assertNativeDeepZoomPyramid(t, ctx, renderer, fixture, 1025, 1, []int{1, 2, 4}, 5,
			map[string]string{"s1/2/0": "1024,0,1,1/1,1/0/default.jpg"}, []string{"s2/1/0"})
	})
	t.Run("wide gamut colours", func(t *testing.T) {
		// This red has the numbers 200, 60, 60 in Display P3, the colour space of
		// phone photos. In sRGB the same colour is about 216, 47, 53.
		assertDeepZoomConvertsDisplayP3(t, ctx, vipsCommand, renderer)
	})
	t.Run("transparent parts", func(t *testing.T) {
		// The left half shows nothing. It is white in the previews as well.
		half := previewPhoto(image.NewNRGBA(image.Rect(0, 0, 64, 64)), color.NRGBA{R: 30, G: 200, B: 30}, previewBlue)
		plan, err := DeepZoomPlanForDimensions(64, 64)
		if err != nil {
			t.Fatal(err)
		}
		pyramid, err := renderer.BeginDeepZoom(ctx, previewSource(previewPNG(t, half), 64, 64, imageformat.FormatPNG), plan)
		if err != nil {
			t.Fatal(err)
		}
		defer pyramid.Close() //nolint:errcheck
		reader, err := pyramid.OpenTile(ctx, pyramid.Tiles()[0])
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close() //nolint:errcheck
		tile, err := jpeg.Decode(reader)
		if err != nil {
			t.Fatal(err)
		}
		if got := color.NRGBAModel.Convert(tile.At(8, 32)).(color.NRGBA); !colorNear(got, previewWhite, 6) {
			t.Errorf("a transparent part is %v", got)
		}
	})
}

func assertDeepZoomConvertsDisplayP3(t *testing.T, ctx context.Context, vipsCommand string, renderer *Renderer) {
	t.Helper()
	flat := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	draw.Draw(flat, flat.Bounds(), image.NewUniform(color.NRGBA{R: 200, G: 60, B: 60, A: 255}), image.Point{}, draw.Src)
	directory := t.TempDir()
	plain, tagged := filepath.Join(directory, "plain.png"), filepath.Join(directory, "p3.jpg")
	file, err := os.Create(plain)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(png.Encode(file, flat), file.Close()); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(ctx, vipsCommand, "jpegsave", plain, tagged, "--Q", "98", "--profile", "p3").CombinedOutput(); err != nil {
		t.Fatalf("tag the fixture: %v: %s", err, output)
	}
	fixture, err := os.ReadFile(tagged)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := DeepZoomPlanForDimensions(64, 64)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(fixture)
	pyramid, err := renderer.BeginDeepZoom(ctx, Original{
		Reader: bytes.NewReader(fixture), Bytes: int64(len(fixture)), SHA256: hex.EncodeToString(digest[:]),
		Width: 64, Height: 64, Format: imageformat.FormatJPEG,
	}, plan)
	if err != nil {
		t.Fatal(err)
	}
	defer pyramid.Close() //nolint:errcheck
	reader, err := pyramid.OpenTile(ctx, pyramid.Tiles()[0])
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close() //nolint:errcheck
	tile, err := jpeg.Decode(reader)
	if err != nil {
		t.Fatal(err)
	}
	red, green, blue, _ := tile.At(32, 32).RGBA()
	if red>>8 < 210 || green>>8 > 54 || blue>>8 > 58 {
		t.Fatalf("zoomed colour = %d, %d, %d, want about 216, 47, 53", red>>8, green>>8, blue>>8)
	}
}

func assertNativeDeepZoomPyramid(t *testing.T, ctx context.Context, renderer *Renderer,
	fixture []byte, width, height int, scales []int, tileCount int, expectedPaths map[string]string, absentPaths []string,
) {
	t.Helper()
	digest := sha256.Sum256(fixture)
	plan, err := DeepZoomPlanForDimensions(width, height)
	if err != nil {
		t.Fatalf("DeepZoomPlanForDimensions() error = %v", err)
	}
	pyramid, err := renderer.BeginDeepZoom(ctx, Original{
		Reader: bytes.NewReader(fixture), Bytes: int64(len(fixture)), SHA256: hex.EncodeToString(digest[:]),
		Width: width, Height: height, Format: imageformat.FormatJPEG,
	}, plan)
	if err != nil {
		t.Fatalf("BeginDeepZoom() error = %v", err)
	}
	defer func() {
		if err := pyramid.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}()
	if pyramid.EncoderVersion() == "" || len(pyramid.Tiles()) != tileCount || !equalDeepZoomScales(pyramid.Plan().ScaleFactors, scales) {
		t.Fatalf("pyramid facts = version %q plan %#v tiles %#v", pyramid.EncoderVersion(), pyramid.Plan(), pyramid.Tiles())
	}
	native, ok := pyramid.(*vipsDeepZoomPyramid)
	if !ok {
		t.Fatalf("pyramid type = %T", pyramid)
	}
	for identity, want := range expectedPaths {
		if got := native.files[identity]; got != want {
			t.Fatalf("native path[%q] = %q, want %q", identity, got, want)
		}
	}
	for _, identity := range absentPaths {
		if got, exists := native.files[identity]; exists {
			t.Fatalf("duplicate native path %q remains as %q", identity, got)
		}
	}
	for _, tile := range pyramid.Tiles() {
		reader, err := pyramid.OpenTile(ctx, tile)
		if err != nil {
			t.Fatalf("OpenTile(%#v) error = %v", tile, err)
		}
		if err := reader.Close(); err != nil {
			t.Fatalf("tile Close() error = %v", err)
		}
	}
}

func deterministicDeepZoomIntegrationJPEG(t *testing.T, width, height int) []byte {
	t.Helper()
	fixture := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			fixture.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x*17 + y*3) % 256), G: uint8((x*5 + y*11) % 256), B: uint8((x + y*7) % 256), A: 255,
			})
		}
	}
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, fixture, &jpeg.Options{Quality: 88}); err != nil {
		t.Fatalf("encode deterministic deep-zoom JPEG: %v", err)
	}
	if encoded.Len() > 16<<20 {
		t.Fatalf("deterministic deep-zoom JPEG is unexpectedly large: %d", encoded.Len())
	}
	return encoded.Bytes()
}
