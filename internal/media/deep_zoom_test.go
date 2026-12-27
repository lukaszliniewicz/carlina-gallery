package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

func TestDeepZoomPlanForDimensionsHasExactGeometryAndBound(t *testing.T) {
	t.Parallel()

	plan, err := DeepZoomPlanForDimensions(1025, 769)
	if err != nil {
		t.Fatalf("DeepZoomPlanForDimensions() error = %v", err)
	}
	if got, want := plan.ScaleFactors, []int{1, 2, 4}; !equalDeepZoomScales(got, want) || plan.TileCount != 9 {
		t.Fatalf("plan scales=%v tiles=%d, want %v and 9", got, plan.TileCount, want)
	}
	tiles, err := validateDeepZoomPlan(plan)
	if err != nil {
		t.Fatalf("validateDeepZoomPlan() error = %v", err)
	}
	if len(tiles) != 9 || tiles[0] != (DeepZoomTile{ScaleFactor: 1, X: 0, Y: 0, Width: 512, Height: 512}) ||
		tiles[5] != (DeepZoomTile{ScaleFactor: 1, X: 2, Y: 1, Width: 1, Height: 257}) ||
		tiles[6] != (DeepZoomTile{ScaleFactor: 2, X: 0, Y: 0, Width: 512, Height: 385}) ||
		tiles[8] != (DeepZoomTile{ScaleFactor: 4, X: 0, Y: 0, Width: 257, Height: 193}) {
		t.Fatalf("tiles = %#v", tiles)
	}

	// A very long image is accepted when its complete static inventory is
	// still below the cardinality guard: there is deliberately no long-edge cap.
	boundedPlan, err := DeepZoomPlanForDimensions(512*2048, 1)
	if err != nil {
		t.Fatalf("long bounded plan error = %v", err)
	}
	if boundedPlan.TileCount != DeepZoomMaximumTiles-1 {
		t.Fatalf("long bounded plan tiles=%d, want %d", boundedPlan.TileCount, DeepZoomMaximumTiles-1)
	}
	if _, err := DeepZoomPlanForDimensions(512*2049, 1); err == nil {
		t.Fatal("over-bound plan error = nil")
	}
	invalid := plan
	invalid.ScaleFactors = []int{1, 3, 4}
	if _, err := validateDeepZoomPlan(invalid); err == nil {
		t.Fatal("validateDeepZoomPlan(invalid) error = nil")
	}
}

func TestDeepZoomPlanDeduplicatesCanonicalIIIFRemainderPaths(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name                 string
		width, height, count int
		kept, dropped        []DeepZoomTile
	}{
		{
			name: "two axis remainder", width: 1025, height: 1025, count: 13,
			kept:    []DeepZoomTile{{ScaleFactor: 1, X: 2, Y: 2, Width: 1, Height: 1}},
			dropped: []DeepZoomTile{{ScaleFactor: 2, X: 1, Y: 1, Width: 1, Height: 1}},
		},
		{
			name: "one axis explicit sizes remain distinct", width: 1025, height: 512, count: 6,
			kept: []DeepZoomTile{
				{ScaleFactor: 1, X: 2, Y: 0, Width: 1, Height: 512},
				{ScaleFactor: 2, X: 1, Y: 0, Width: 1, Height: 256},
			},
		},
		{
			name: "thin edge", width: 1025, height: 1, count: 5,
			kept:    []DeepZoomTile{{ScaleFactor: 1, X: 2, Y: 0, Width: 1, Height: 1}},
			dropped: []DeepZoomTile{{ScaleFactor: 2, X: 1, Y: 0, Width: 1, Height: 1}},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			plan, err := DeepZoomPlanForDimensions(testCase.width, testCase.height)
			if err != nil {
				t.Fatal(err)
			}
			if plan.TileCount != testCase.count || !equalDeepZoomScales(plan.ScaleFactors, []int{1, 2, 4}) {
				t.Fatalf("plan = %#v, want %d canonical tiles at [1 2 4]", plan, testCase.count)
			}
			tiles, err := validateDeepZoomPlan(plan)
			if err != nil {
				t.Fatal(err)
			}
			seenPaths := make(map[string]DeepZoomTile, len(tiles))
			seenTiles := make(map[string]struct{}, len(tiles))
			for _, tile := range tiles {
				canonicalPath, pathErr := iiif3TilePath(plan, tile)
				if pathErr != nil {
					t.Fatal(pathErr)
				}
				if previous, duplicate := seenPaths[canonicalPath]; duplicate {
					t.Fatalf("duplicate canonical path %q for %#v and %#v", canonicalPath, previous, tile)
				}
				seenPaths[canonicalPath] = tile
				seenTiles[deepZoomTileIdentity(tile)] = struct{}{}
			}
			for _, kept := range testCase.kept {
				if _, exists := seenTiles[deepZoomTileIdentity(kept)]; !exists {
					t.Fatalf("canonical tile %#v is missing from %#v", kept, tiles)
				}
			}
			for _, dropped := range testCase.dropped {
				if _, exists := seenTiles[deepZoomTileIdentity(dropped)]; exists {
					t.Fatalf("duplicate higher-scale canonical tile %#v remains in %#v", dropped, tiles)
				}
			}
		})
	}
}

func TestIIIF3TilePathMatchesPinnedVIPSContract(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name          string
		width, height int
		tile          DeepZoomTile
		want          string
	}{
		{
			name: "whole one tile image", width: 512, height: 512,
			tile: DeepZoomTile{ScaleFactor: 1, X: 0, Y: 0, Width: 512, Height: 512},
			want: "full/512,512/0/default.jpg",
		},
		{
			name: "one axis right edge", width: 1025, height: 513,
			tile: DeepZoomTile{ScaleFactor: 2, X: 1, Y: 0, Width: 1, Height: 257},
			want: "1024,0,1,513/1,257/0/default.jpg",
		},
		{
			name: "multi-level whole region", width: 1025, height: 769,
			tile: DeepZoomTile{ScaleFactor: 4, X: 0, Y: 0, Width: 257, Height: 193},
			want: "full/257,193/0/default.jpg",
		},
		{
			name: "thin right edge", width: 1025, height: 1,
			tile: DeepZoomTile{ScaleFactor: 1, X: 2, Y: 0, Width: 1, Height: 1},
			want: "1024,0,1,1/1,1/0/default.jpg",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			plan, err := DeepZoomPlanForDimensions(testCase.width, testCase.height)
			if err != nil {
				t.Fatal(err)
			}
			got, err := iiif3TilePath(plan, testCase.tile)
			if err != nil || got != testCase.want {
				t.Fatalf("iiif3TilePath(%#v) = %q, %v; want %q", testCase.tile, got, err, testCase.want)
			}
		})
	}
}

func TestFakeDeepZoomRunnerWritesPinnedIIIF3Paths(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name          string
		width, height int
		wantPath      string
	}{
		{name: "whole one tile", width: 512, height: 512, wantPath: "full/512,512/0/default.jpg"},
		{name: "one axis right edge", width: 1025, height: 513, wantPath: "1024,0,1,513/1,257/0/default.jpg"},
		{name: "multi-level whole region", width: 1025, height: 769, wantPath: "full/257,193/0/default.jpg"},
		{name: "thin right edge", width: 1025, height: 1, wantPath: "1024,0,1,1/1,1/0/default.jpg"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			plan, err := DeepZoomPlanForDimensions(testCase.width, testCase.height)
			if err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			if err := (&fakeDeepZoomRunner{plan: plan}).writePyramid(root); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(testCase.wantPath))); err != nil {
				t.Fatalf("pinned IIIF3 path %q: %v", testCase.wantPath, err)
			}
		})
	}
}

func TestSupportsDeepZoomDimensionsUsesFixedPlanAndAggregateBudget(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name          string
		width, height int
		supported     bool
	}{
		{name: "ordinary multi-level image", width: 1025, height: 769, supported: true},
		{name: "canonical remainder dedupe", width: 1025, height: 1025, supported: true},
		{name: "aggregate output budget", width: 16000, height: 16000, supported: false},
		{name: "structural tile budget", width: 512 * 2049, height: 1, supported: false},
		{name: "invalid dimensions", width: 0, height: 512, supported: false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if got := SupportsDeepZoomDimensions(testCase.width, testCase.height); got != testCase.supported {
				t.Fatalf("SupportsDeepZoomDimensions(%d, %d) = %t, want %t", testCase.width, testCase.height, got, testCase.supported)
			}
		})
	}
}

func TestVIPSDerivativeTransformerBuildsAndCleansDeepZoomPyramid(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	transformer := newDeepZoomTestTransformer(t, root)
	plan, err := DeepZoomPlanForDimensions(1025, 769)
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeDeepZoomRunner{plan: plan}
	transformer.deepZoomRunner = runner
	source := deepZoomTestSource(1025, 769)
	pyramid, err := transformer.BeginDeepZoom(context.Background(), source, plan)
	if err != nil {
		t.Fatalf("BeginDeepZoom() error = %v", err)
	}
	native, ok := pyramid.(*vipsDeepZoomPyramid)
	if !ok {
		t.Fatalf("pyramid type = %T", pyramid)
	}
	if pyramid.EncoderVersion() != "vips-8.17.0" || !equalDeepZoomScales(pyramid.Plan().ScaleFactors, []int{1, 2, 4}) {
		t.Fatalf("pyramid facts = version %q plan %#v", pyramid.EncoderVersion(), pyramid.Plan())
	}
	if got, want := len(runner.calls), 4; got != want {
		t.Fatalf("native calls = %#v, want %d", runner.calls, want)
	}
	if runner.calls[0].command != "/qualified/carlina-vips" || !equalStrings(runner.calls[0].args, []string{"--version"}) ||
		!equalStrings(runner.calls[1].args[:1], []string{"autorot"}) ||
		!equalStrings(runner.calls[2].args[:1], []string{"thumbnail"}) {
		t.Fatalf("unexpected fixed native calls = %#v", runner.calls)
	}
	wantDZSave := []string{"dzsave", filepath.Join(native.directory, "normalized-srgb.v"), filepath.Join(native.directory, "pyramid"),
		"--layout", "iiif3", "--tile-size", "512", "--overlap", "0", "--depth", "onetile", "--suffix", ".jpg[Q=88,strip]"}
	if !equalStrings(runner.calls[3].args, wantDZSave) {
		t.Fatalf("dzsave args = %#v, want %#v", runner.calls[3].args, wantDZSave)
	}
	if !strings.Contains(runner.calls[1].args[1], "source.jpg[access=sequential,fail-on=error]") ||
		strings.Contains(strings.Join(runner.calls[1].args, " "), "source-never-leaks") {
		t.Fatalf("autorot args = %#v", runner.calls[1].args)
	}

	tile := pyramid.Tiles()[0]
	relative := native.files[deepZoomTileIdentity(tile)]
	reader, err := pyramid.OpenTile(context.Background(), tile)
	if err != nil {
		t.Fatalf("OpenTile() error = %v", err)
	}
	if _, err := io.Copy(io.Discard, reader); err != nil {
		t.Fatalf("read tile: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("close tile: %v", err)
	}
	if _, err := os.Stat(filepath.Join(native.pyramidDirectory, filepath.FromSlash(relative))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("closed tile still exists: %v", err)
	}
	if err := pyramid.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if _, err := os.Stat(native.directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private pyramid directory remains: %v", err)
	}
}

func TestVIPSDerivativeTransformerRejectsMalformedDeepZoomOutputAndCleansUp(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	transformer := newDeepZoomTestTransformer(t, root)
	plan, err := DeepZoomPlanForDimensions(512, 512)
	if err != nil {
		t.Fatal(err)
	}
	transformer.deepZoomRunner = &fakeDeepZoomRunner{plan: plan, malformed: "unexpected-file"}
	_, err = transformer.BeginDeepZoom(context.Background(), deepZoomTestSource(512, 512), plan)
	code, message, retryable := ClassifyDerivativeError(err)
	if code != "media.deep_zoom_output" || message != "media deep-zoom pyramid output is invalid" || retryable {
		t.Fatalf("error=%v code=%q message=%q retryable=%t", err, code, message, retryable)
	}
	entries, readErr := os.ReadDir(root)
	if readErr != nil || len(entries) != 1 || entries[0].Name() != "srgb.icc" {
		t.Fatalf("temporary entries = %#v, %v", entries, readErr)
	}
}

func TestVIPSDerivativeTransformerDeepZoomBoundsAggregatePrivateOutput(t *testing.T) {
	t.Parallel()

	t.Run("preflight estimate", func(t *testing.T) {
		root := t.TempDir()
		transformer := newDeepZoomTestTransformer(t, root)
		plan, err := DeepZoomPlanForDimensions(16000, 16000)
		if err != nil {
			t.Fatal(err)
		}
		runner := &fakeDeepZoomRunner{plan: plan}
		transformer.deepZoomRunner = runner
		_, err = transformer.BeginDeepZoom(context.Background(), deepZoomTestSource(plan.Width, plan.Height), plan)
		code, message, retryable := ClassifyDerivativeError(err)
		if code != "media.deep_zoom_output" || message != "media deep-zoom pyramid exceeds the output budget" || retryable {
			t.Fatalf("error=%v code=%q message=%q retryable=%t", err, code, message, retryable)
		}
		if len(runner.calls) != 0 {
			t.Fatalf("preflight estimate invoked vips: %#v", runner.calls)
		}
		assertDeepZoomTestScratchClean(t, root)
	})

	t.Run("final tree validation", func(t *testing.T) {
		root := t.TempDir()
		transformer := newDeepZoomTestTransformer(t, root)
		transformer.options.MaximumOutputBytes = DeepZoomMaximumPyramidOutputBytes + 1
		plan, err := DeepZoomPlanForDimensions(512, 512)
		if err != nil {
			t.Fatal(err)
		}
		transformer.deepZoomRunner = &fakeDeepZoomRunner{plan: plan, malformed: "aggregate-excess"}
		_, err = transformer.BeginDeepZoom(context.Background(), deepZoomTestSource(512, 512), plan)
		code, message, retryable := ClassifyDerivativeError(err)
		if code != "media.deep_zoom_output" || message != "media deep-zoom pyramid exceeds the output budget" || retryable {
			t.Fatalf("error=%v code=%q message=%q retryable=%t", err, code, message, retryable)
		}
		assertDeepZoomTestScratchClean(t, root)
	})
}

func assertDeepZoomTestScratchClean(t *testing.T, root string) {
	t.Helper()
	entries, readErr := os.ReadDir(root)
	if readErr != nil || len(entries) != 1 || entries[0].Name() != "srgb.icc" {
		t.Fatalf("temporary entries = %#v, %v", entries, readErr)
	}
}

func TestVIPSDerivativeTransformerDeepZoomRejectsCancellationAndUnqualifiedCommand(t *testing.T) {
	t.Parallel()

	plan, err := DeepZoomPlanForDimensions(512, 512)
	if err != nil {
		t.Fatal(err)
	}
	transformer := newDeepZoomTestTransformer(t, t.TempDir())
	runner := &fakeDeepZoomRunner{plan: plan}
	transformer.deepZoomRunner = runner
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := transformer.BeginDeepZoom(ctx, deepZoomTestSource(512, 512), plan); !errors.Is(err, context.Canceled) || len(runner.calls) != 0 {
		t.Fatalf("cancelled BeginDeepZoom error=%v calls=%d", err, len(runner.calls))
	}
	transformer.options.VIPSCommand = "vips"
	_, err = transformer.BeginDeepZoom(context.Background(), deepZoomTestSource(512, 512), plan)
	code, _, retryable := ClassifyDerivativeError(err)
	if code != "media.deep_zoom_tool" || !retryable || len(runner.calls) != 0 {
		t.Fatalf("unqualified command error=%v code=%q retryable=%t calls=%d", err, code, retryable, len(runner.calls))
	}
}

func TestValidateDeepZoomJPEGMarkersRejectsPrivateApplicationSegments(t *testing.T) {
	t.Parallel()

	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 1, 1)), &jpeg.Options{Quality: 88}); err != nil {
		t.Fatal(err)
	}
	withAPP15 := make([]byte, 0, encoded.Len()+6)
	withAPP15 = append(withAPP15, encoded.Bytes()[:2]...)
	withAPP15 = append(withAPP15, 0xff, 0xef, 0, 4, 'x', 'y')
	withAPP15 = append(withAPP15, encoded.Bytes()[2:]...)
	if err := validateDeepZoomJPEGMarkers(bytes.NewReader(withAPP15)); err == nil {
		t.Fatal("validateDeepZoomJPEGMarkers(APP15) error = nil")
	}
}

func newDeepZoomTestTransformer(t *testing.T, root string) *VIPSDerivativeTransformer {
	t.Helper()
	profilePath := filepath.Join(root, "srgb.icc")
	if err := os.WriteFile(profilePath, testICCProfile(), 0o600); err != nil {
		t.Fatalf("write profile: %v", err)
	}
	transformer, err := newVIPSDerivativeTransformer(DerivativeOptions{
		VIPSCommand: "/qualified/carlina-vips", VIPSHeaderCommand: "test-vipsheader", ICCProfile: profilePath,
		MaximumSourceBytes: 1 << 20, MaximumOutputBytes: 1 << 20, TemporaryRoot: root,
	}, fixedCommandRunner{})
	if err != nil {
		t.Fatalf("newVIPSDerivativeTransformer() error = %v", err)
	}
	return transformer
}

func deepZoomTestSource(width, height int) DerivativeSource {
	contents := []byte("bounded deep zoom source")
	digest := sha256.Sum256(contents)
	return DerivativeSource{Reader: bytes.NewReader(contents), Bytes: int64(len(contents)), SHA256: hex.EncodeToString(digest[:]),
		Width: width, Height: height, Format: imageformat.FormatJPEG}
}

type fakeDeepZoomCall struct {
	command string
	args    []string
}

type fakeDeepZoomRunner struct {
	plan      DeepZoomPlan
	malformed string

	mu    sync.Mutex
	calls []fakeDeepZoomCall
}

func (runner *fakeDeepZoomRunner) RunDeepZoom(ctx context.Context, _ string, command string, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	runner.mu.Lock()
	runner.calls = append(runner.calls, fakeDeepZoomCall{command: command, args: append([]string(nil), args...)})
	runner.mu.Unlock()
	if command != "/qualified/carlina-vips" || len(args) == 0 {
		return nil, errors.New("unexpected deep-zoom command")
	}
	switch args[0] {
	case "--version":
		return []byte("vips-8.17.0\n"), nil
	case "autorot":
		if len(args) != 3 {
			return nil, errors.New("unexpected normalization command")
		}
		return nil, os.WriteFile(args[2], []byte("private normalized image"), 0o600)
	case "thumbnail":
		if len(args) != 10 || args[3] != strconv.Itoa(runner.plan.Width) || args[8] != "--output-profile" {
			return nil, errors.New("unexpected color normalization command")
		}
		return nil, os.WriteFile(args[2], []byte("private normalized image"), 0o600)
	case "dzsave":
		if len(args) != 13 || args[1] == "" || args[2] == "" {
			return nil, errors.New("unexpected dzsave command")
		}
		return nil, runner.writePyramid(args[2])
	default:
		return nil, errors.New("unexpected deep-zoom operation")
	}
}

func (runner *fakeDeepZoomRunner) writePyramid(root string) error {
	tiles, err := validateDeepZoomPlan(runner.plan)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	info := map[string]any{
		"@context": "http://iiif.io/api/image/3/context.json", "id": "private-but-allowed-extra-field",
		"type": "ImageService3", "profile": "level0", "protocol": "http://iiif.io/api/image",
		"width": runner.plan.Width, "height": runner.plan.Height,
		"tiles": []map[string]any{{"width": runner.plan.TileSize, "scaleFactors": runner.plan.ScaleFactors}},
	}
	encodedInfo, err := json.Marshal(info)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, "info.json"), encodedInfo, 0o600); err != nil {
		return err
	}
	firstTileFilename := ""
	for _, tile := range tiles {
		relative, err := iiif3TilePath(runner.plan, tile)
		if err != nil {
			return err
		}
		filename := filepath.Join(root, filepath.FromSlash(relative))
		if err := os.MkdirAll(filepath.Dir(filename), 0o700); err != nil {
			return err
		}
		if err := writeDeepZoomTestJPEG(filename, tile.Width, tile.Height); err != nil {
			return err
		}
		if firstTileFilename == "" {
			firstTileFilename = filename
		}
	}
	if runner.malformed == "aggregate-excess" {
		return os.Truncate(firstTileFilename, DeepZoomMaximumPyramidOutputBytes+1)
	}
	if runner.malformed == "unexpected-file" {
		return os.WriteFile(filepath.Join(root, "not-a-tile.txt"), []byte("not a tile"), 0o600)
	}
	return nil
}

func writeDeepZoomTestJPEG(filename string, width, height int) error {
	file, err := os.OpenFile(filename, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	encoded := jpeg.Encode(file, image.NewNRGBA(image.Rect(0, 0, width, height)), &jpeg.Options{Quality: 88})
	closeErr := file.Close()
	if encoded != nil {
		return encoded
	}
	return closeErr
}

func equalDeepZoomScales(first, second []int) bool {
	if len(first) != len(second) {
		return false
	}
	for index := range first {
		if first[index] != second[index] {
			return false
		}
	}
	return true
}

func equalStrings(first, second []string) bool {
	if len(first) != len(second) {
		return false
	}
	for index := range first {
		if first[index] != second[index] {
			return false
		}
	}
	return true
}
