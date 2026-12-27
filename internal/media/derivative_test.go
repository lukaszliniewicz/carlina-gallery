package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

func TestFocalCropPreservesAspectAndClamps(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                      string
		sourceWidth, sourceHeight int
		targetWidth, targetHeight int
		focalX, focalY            float64
		left, top, width, height  int
	}{
		{name: "wide center", sourceWidth: 120, sourceHeight: 80, targetWidth: 96, targetHeight: 96,
			focalX: 0.5, focalY: 0.5, left: 20, top: 0, width: 80, height: 80},
		{name: "wide left edge", sourceWidth: 120, sourceHeight: 80, targetWidth: 320, targetHeight: 320,
			focalX: 0, focalY: 0.5, left: 0, top: 0, width: 80, height: 80},
		{name: "portrait bottom edge", sourceWidth: 80, sourceHeight: 120, targetWidth: 96, targetHeight: 96,
			focalX: 0.5, focalY: 1, left: 0, top: 40, width: 80, height: 80},
		{name: "same ratio", sourceWidth: 600, sourceHeight: 400, targetWidth: 300, targetHeight: 200,
			focalX: 0.1, focalY: 0.9, left: 0, top: 0, width: 600, height: 400},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			left, top, width, height := focalCrop(test.sourceWidth, test.sourceHeight,
				test.targetWidth, test.targetHeight, test.focalX, test.focalY)
			if left != test.left || top != test.top || width != test.width || height != test.height {
				t.Fatalf("focalCrop() = %d,%d %dx%d, want %d,%d %dx%d",
					left, top, width, height, test.left, test.top, test.width, test.height)
			}
		})
	}
}

func TestDerivativeOutputSpecIsTyped(t *testing.T) {
	t.Parallel()

	effort := 7
	tests := []struct {
		format DerivativeFormat
		want   []string
	}{
		{
			format: DerivativeFormat{Key: "jxl", MediaType: "image/jxl", Extension: "jxl", Quality: 88, Effort: &effort},
			want:   []string{"output.jxl[", "Q=88", "effort=7", "lossless=false", "keep=none", "profile=srgb.icc"},
		},
		{
			format: DerivativeFormat{Key: "avif", MediaType: "image/avif", Extension: "avif", Quality: 55, Effort: &effort},
			want:   []string{"output.avif[", "Q=55", "compression=av1", "bitdepth=10", "lossless=false"},
		},
		{
			format: DerivativeFormat{Key: "jpeg", MediaType: "image/jpeg", Extension: "jpg", Quality: 88, Progressive: true},
			want:   []string{"output.jpg[", "Q=88", "optimize-coding=true", "interlace=true"},
		},
	}
	for _, test := range tests {
		spec, err := derivativeOutputSpec("output."+test.format.Extension, "srgb.icc", test.format)
		if err != nil {
			t.Fatalf("derivativeOutputSpec(%s) error = %v", test.format.Key, err)
		}
		for _, want := range test.want {
			if !strings.Contains(spec, want) {
				t.Errorf("derivativeOutputSpec(%s) = %q, want containing %q", test.format.Key, spec, want)
			}
		}
	}

	for _, invalid := range []DerivativeFormat{
		{Key: "webp", MediaType: "image/webp", Extension: "webp", Quality: 80},
		{Key: "jpeg", MediaType: "image/jpeg", Extension: "jpg", Quality: 88, Effort: &effort},
		{Key: "jxl", MediaType: "image/avif", Extension: "jxl", Quality: 88},
	} {
		if _, err := derivativeOutputSpec("output", "profile", invalid); err == nil {
			t.Errorf("derivativeOutputSpec(%+v) error = nil", invalid)
		}
	}
}

func TestDerivativeRequestValidationRejectsUnsafeFacts(t *testing.T) {
	t.Parallel()

	valid := DerivativeRequest{
		Source: DerivativeSource{Reader: bytes.NewReader([]byte("source")), Bytes: 6,
			SHA256: strings.Repeat("a", 64), Width: 120, Height: 80, Format: imageformat.FormatJPEG},
		Recipe: DerivativeRecipe{Key: "dense", Width: 320, Height: 320, Fit: "cover"},
		Format: DerivativeFormat{Key: "jxl", MediaType: "image/jxl", Extension: "jxl", Quality: 88},
		Focal:  FocalPoint{X: 0.5, Y: 0.5},
	}
	if err := validateDerivativeRequest(valid, 1024); err != nil {
		t.Fatalf("validateDerivativeRequest(valid) error = %v", err)
	}

	invalidFocal := valid
	invalidFocal.Focal.X = 1.1
	if err := validateDerivativeRequest(invalidFocal, 1024); err == nil {
		t.Fatal("validateDerivativeRequest(invalid focal) error = nil")
	}
	invalidFit := valid
	invalidFit.Recipe.Fit = "stretch"
	if err := validateDerivativeRequest(invalidFit, 1024); err == nil {
		t.Fatal("validateDerivativeRequest(invalid fit) error = nil")
	}
	invalidFormat := valid
	invalidFormat.Source.Format = imageformat.FormatUnknown
	if err := validateDerivativeRequest(invalidFormat, 1024); err == nil {
		t.Fatal("validateDerivativeRequest(invalid format) error = nil")
	}
}

func TestVIPSDerivativeTransformerStagesClosedFormatWithSyntheticSuffix(t *testing.T) {
	t.Parallel()

	source := []byte("source")
	digest := sha256.Sum256(source)
	for _, test := range []struct {
		name         string
		format       imageformat.Format
		wantSuffix   string
		wantBitdepth bool
	}{
		{name: "raw", format: imageformat.FormatNEF, wantSuffix: "source.nef", wantBitdepth: true},
		{name: "browser", format: imageformat.FormatJPEG, wantSuffix: "source.jpg"},
		{name: "tiff", format: imageformat.FormatTIFF, wantSuffix: "source.tif"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			profilePath := filepath.Join(root, "srgb.icc")
			if err := os.WriteFile(profilePath, testICCProfile(), 0o600); err != nil {
				t.Fatalf("write profile: %v", err)
			}
			runner := &failingAutorotRunner{}
			transformer, err := newVIPSDerivativeTransformer(DerivativeOptions{
				VIPSCommand: "test-vips", VIPSHeaderCommand: "test-vipsheader", ICCProfile: profilePath,
				MaximumSourceBytes: 1024, MaximumOutputBytes: 1024, TemporaryRoot: root,
			}, runner)
			if err != nil {
				t.Fatalf("newVIPSDerivativeTransformer() error = %v", err)
			}
			_, err = transformer.Transform(context.Background(), DerivativeRequest{
				Source: DerivativeSource{
					Reader: bytes.NewReader(source), Bytes: int64(len(source)), SHA256: hex.EncodeToString(digest[:]),
					Width: 120, Height: 80, Format: test.format,
				},
				Recipe: DerivativeRecipe{Key: "dense", Width: 320, Height: 320, Fit: "cover"},
				Format: DerivativeFormat{Key: "jpeg", MediaType: "image/jpeg", Extension: "jpg", Quality: 88},
				Focal:  FocalPoint{X: 0.5, Y: 0.5},
			})
			code, message, retryable := ClassifyDerivativeError(err)
			if code != "media.derivative_encode" || message != "media derivative could not be encoded" || !retryable ||
				strings.Contains(message, "private") || strings.Contains(message, "secret") {
				t.Fatalf("Transform() error = %v code=%q message=%q retryable=%t", err, code, message, retryable)
			}
			if len(runner.commands) != 1 || runner.commands[0].command != "test-vips" ||
				len(runner.commands[0].args) != 3 || runner.commands[0].args[0] != "autorot" {
				t.Fatalf("commands = %+v", runner.commands)
			}
			loadSpec := runner.commands[0].args[1]
			if !strings.Contains(loadSpec, test.wantSuffix) || strings.Contains(loadSpec, "..") ||
				strings.Contains(loadSpec, "bitdepth=16") != test.wantBitdepth {
				t.Fatalf("autorot load spec = %q", loadSpec)
			}
			entries, readErr := os.ReadDir(root)
			if readErr != nil || len(entries) != 1 || entries[0].Name() != "srgb.icc" {
				t.Fatalf("derivative temporary root entries = %v, %v", entries, readErr)
			}
		})
	}
}

func TestVIPSDerivativeTransformerRejectsUnknownFormatBeforeNativeCommands(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	profilePath := filepath.Join(root, "srgb.icc")
	if err := os.WriteFile(profilePath, testICCProfile(), 0o600); err != nil {
		t.Fatalf("write profile: %v", err)
	}
	runner := &failingAutorotRunner{}
	transformer, err := newVIPSDerivativeTransformer(DerivativeOptions{
		ICCProfile: profilePath, MaximumSourceBytes: 1024, MaximumOutputBytes: 1024, TemporaryRoot: root,
	}, runner)
	if err != nil {
		t.Fatalf("newVIPSDerivativeTransformer() error = %v", err)
	}
	_, err = transformer.Transform(context.Background(), DerivativeRequest{
		Source: DerivativeSource{Reader: strings.NewReader("source"), Bytes: 6, SHA256: strings.Repeat("a", 64),
			Width: 120, Height: 80, Format: imageformat.Format(255)},
		Recipe: DerivativeRecipe{Key: "dense", Width: 320, Height: 320, Fit: "cover"},
		Format: DerivativeFormat{Key: "jpeg", MediaType: "image/jpeg", Extension: "jpg", Quality: 88},
		Focal:  FocalPoint{X: 0.5, Y: 0.5},
	})
	code, message, retryable := ClassifyDerivativeError(err)
	if code != "media.source_facts" || message != "media derivative source facts are invalid" || retryable || len(runner.commands) != 0 {
		t.Fatalf("Transform() error = %v code=%q message=%q retryable=%t commands=%+v", err, code, message, retryable, runner.commands)
	}
}

func TestNewDerivativeTransformerPinsConfiguredProfile(t *testing.T) {
	t.Parallel()

	profilePath := filepath.Join(t.TempDir(), "srgb.icc")
	if err := os.WriteFile(profilePath, testICCProfile(), 0o600); err != nil {
		t.Fatalf("write profile: %v", err)
	}
	transformer, err := newVIPSDerivativeTransformer(DerivativeOptions{ICCProfile: profilePath}, fixedCommandRunner{})
	if err != nil {
		t.Fatalf("newVIPSDerivativeTransformer() error = %v", err)
	}
	if transformer.profileDigest == "" || len(transformer.profile) != len(testICCProfile()) {
		t.Fatalf("transformer profile digest=%q bytes=%d", transformer.profileDigest, len(transformer.profile))
	}
}

func TestVIPSDerivativeBatchDecodesOnceAndPublishesOutputsInOrder(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	profilePath := filepath.Join(root, "srgb.icc")
	if err := os.WriteFile(profilePath, testICCProfile(), 0o600); err != nil {
		t.Fatalf("write profile: %v", err)
	}
	runner := &batchCommandRunner{}
	transformer, err := newVIPSDerivativeTransformer(DerivativeOptions{
		VIPSCommand: "test-vips", VIPSHeaderCommand: "test-vipsheader", ICCProfile: profilePath,
		MaximumSourceBytes: 1024, MaximumOutputBytes: 1024, TemporaryRoot: root,
	}, runner)
	if err != nil {
		t.Fatalf("newVIPSDerivativeTransformer() error = %v", err)
	}
	sourceBytes := []byte("one verified encoded source")
	digest := sha256.Sum256(sourceBytes)
	targets := []DerivativeBatchTarget{
		{
			Recipe: DerivativeRecipe{Key: "catalogue", Width: 100, Height: 100, Fit: "contain"},
			Format: DerivativeFormat{Key: "jpeg", MediaType: "image/jpeg", Extension: "jpg", Quality: 88, Progressive: true},
			Focal:  FocalPoint{X: 0.5, Y: 0.5},
		},
		{
			Recipe: DerivativeRecipe{Key: "dense", Width: 100, Height: 100, Fit: "cover"},
			Format: DerivativeFormat{Key: "avif", MediaType: "image/avif", Extension: "avif", Quality: 55, Effort: intPointer(6)},
			Focal:  FocalPoint{X: 0.5, Y: 0.5},
		},
		{
			Recipe: DerivativeRecipe{Key: "large", Width: 100, Height: 100, Fit: "cover"},
			Format: DerivativeFormat{Key: "jxl", MediaType: "image/jxl", Extension: "jxl", Quality: 88, Effort: intPointer(7)},
			Focal:  FocalPoint{X: 0.25, Y: 0.75},
		},
	}
	batch, err := transformer.BeginBatch(context.Background(), DerivativeSource{
		Reader: bytes.NewReader(sourceBytes), Bytes: int64(len(sourceBytes)), SHA256: hex.EncodeToString(digest[:]),
		Width: 120, Height: 80, Format: imageformat.FormatJPEG,
	}, targets)
	if err != nil {
		t.Fatalf("BeginBatch() error = %v", err)
	}
	native := batch.(*vipsDerivativeBatch)
	batchDirectory := native.directory
	for index, target := range targets {
		output, transformErr := batch.Transform(context.Background(), target)
		if transformErr != nil {
			t.Fatalf("Transform(%d) error = %v", index, transformErr)
		}
		if output.Width != 100 || output.Height != 67 || output.MediaType != target.Format.MediaType {
			t.Fatalf("Transform(%d) output = %+v", index, output)
		}
		if _, readErr := bytes.NewBuffer(nil).ReadFrom(output.Reader); readErr != nil {
			t.Fatalf("read output %d: %v", index, readErr)
		}
		if closeErr := output.Reader.Close(); closeErr != nil {
			t.Fatalf("close output %d: %v", index, closeErr)
		}
		if _, statErr := os.Stat(batchDirectory); statErr != nil {
			t.Fatalf("batch directory removed before batch close: %v", statErr)
		}
	}
	if len(runner.commands) != 10 || runner.count("autorot") != 1 || runner.count("thumbnail") != 3 ||
		runner.count("crop") != 2 || runner.count("--image-facts-json-v1") != 4 {
		t.Fatalf("native commands = %+v", runner.commands)
	}
	if runner.commands[0].args[0] != "autorot" || runner.commands[1].args[1] != "header" ||
		runner.commands[1].args[3] != "1099511627776" {
		t.Fatalf("shared source normalization = %+v", runner.commands[:2])
	}
	for _, command := range runner.commands {
		if command.args[0] == "thumbnail" && (!strings.Contains(command.args[1], ".v") ||
			!hasDerivativeArguments(command.args, "--output-profile", native.profilePath)) {
			t.Fatalf("fallback thumbnail arguments = %v", command.args)
		}
	}
	if err := batch.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if _, err := os.Stat(batchDirectory); !os.IsNotExist(err) {
		t.Fatalf("batch directory remains after close: %v", err)
	}
	if err := batch.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
}

func TestVIPSDerivativeBatchFusesJPEGCoversIntoSixCommands(t *testing.T) {
	t.Parallel()
	runner := &batchCommandRunner{}
	transformer := newDerivativeTestTransformer(t, runner)
	transformer.options.VIPSConcurrency = 3
	source := syntheticDerivativeSource()
	reader := &derivativeCountingReader{Reader: source.Reader}
	source.Reader = reader
	catalogue := jpegContainDerivativeTarget()
	dense := jpegContainDerivativeTarget()
	dense.Recipe = DerivativeRecipe{Key: "dense", Width: 64, Height: 64, Fit: "cover"}
	dense.Format.Progressive = true
	dense.Focal = FocalPoint{X: 0.75, Y: 0.25}
	micro := jpegContainDerivativeTarget()
	micro.Recipe = DerivativeRecipe{Key: "micro", Width: 32, Height: 16, Fit: "cover", AllowUpscale: true}
	micro.Format.Quality = 81
	micro.Focal = FocalPoint{X: 0.25, Y: 0.75}
	targets := []DerivativeBatchTarget{catalogue, dense, micro}
	batch, err := transformer.BeginBatch(context.Background(), source, targets)
	if err != nil {
		t.Fatal(err)
	}
	defer batch.Close() //nolint:errcheck
	native := batch.(*vipsDerivativeBatch)
	if native.direct || native.orientedPath != filepath.Join(native.directory, "oriented.v") ||
		len(runner.commands) != 2 || runner.commands[0].args[0] != "autorot" ||
		runner.commands[1].args[1] != "header" || runner.commands[1].args[6] != native.orientedPath {
		t.Fatalf("shared source commands = %+v", runner.commands)
	}
	staged, err := os.ReadFile(filepath.Join(native.directory, "source.jpg"))
	if err != nil || string(staged) != "verified synthetic source" || reader.bytes != int(source.Bytes) {
		t.Fatalf("staged source=%q error=%v copied bytes=%d", staged, err, reader.bytes)
	}
	readsAfterStage := reader.reads
	var lastReader io.ReadCloser
	for index, target := range targets {
		output, err := batch.Transform(context.Background(), target)
		if err != nil {
			t.Fatalf("Transform(%d): %v", index, err)
		}
		wantWidth, wantHeight := target.Recipe.Width, target.Recipe.Height
		if index == 0 {
			wantHeight = 67
		}
		if output.Width != wantWidth || output.Height != wantHeight || output.EncoderVersion != expectedVIPSVersion ||
			output.MediaType != "image/jpeg" || output.ProfileSHA256 != transformer.profileDigest || reader.reads != readsAfterStage {
			t.Fatalf("Transform(%d) output=%+v source reads=%d", index, output, reader.reads)
		}
		contents, err := io.ReadAll(output.Reader)
		if err != nil || string(contents) != "encoded output" {
			t.Fatalf("read output %d=%q error=%v", index, contents, err)
		}
		entries, err := os.ReadDir(native.directory)
		if err != nil || len(entries) != 4 {
			t.Fatalf("open output files=%v error=%v", entries, err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "cropped-") {
				t.Fatalf("fused path retained crop file %q", entry.Name())
			}
		}
		if index == 0 {
			commandsBefore := len(runner.commands)
			if _, err := batch.Transform(context.Background(), dense); err == nil || len(runner.commands) != commandsBefore {
				t.Fatal("outstanding reader did not block the next target")
			}
		}
		if index < len(targets)-1 {
			if err := output.Reader.Close(); err != nil {
				t.Fatal(err)
			}
		} else {
			lastReader = output.Reader
		}
	}
	if len(runner.commands) != 6 || runner.count("autorot") != 1 || runner.count("thumbnail") != 1 ||
		runner.count("--image-facts-json-v1") != 2 || runner.count("--jpeg-crop-render-json-v1") != 2 || runner.count("crop") != 0 {
		t.Fatalf("fused native commands = %+v", runner.commands)
	}
	for index, expected := range [][]string{
		{"120", "80", "40", "0", "80", "80", "64", "64", "0", "88", "1", "1024"},
		{"120", "80", "0", "20", "120", "60", "32", "16", "1", "81", "0", "1024"},
	} {
		command := runner.commands[4+index]
		args := command.args
		if command.command != "test-vipsheader" || len(args) != 18 || args[0] != "--jpeg-crop-render-json-v1" ||
			args[1] != "3" || args[2] != "1099511627776" || strings.Join(args[3:15], ",") != strings.Join(expected, ",") ||
			args[15] != native.orientedPath || args[16] != filepath.Join(native.directory, "derivative-00"+strconv.Itoa(index+2)+".jpg") ||
			args[17] != native.profilePath {
			t.Fatalf("fused crop/render command %d = %+v", index, command)
		}
	}
	if err := batch.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := lastReader.Read(make([]byte, 1)); err == nil {
		t.Fatal("batch close left fused output reader open")
	}
	if err := lastReader.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(native.directory); !os.IsNotExist(err) {
		t.Fatalf("closed batch directory stat = %v", err)
	}
	if err := batch.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestVIPSDerivativeFusedJPEGNormalizesRelativeTemporaryRoot(t *testing.T) {
	t.Parallel()
	runner := &batchCommandRunner{}
	transformer := newDerivativeTestTransformer(t, runner)
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	relativeRoot, err := filepath.Rel(workingDirectory, root)
	if err != nil {
		t.Fatal(err)
	}
	transformer.options.TemporaryRoot = relativeRoot
	target := jpegContainDerivativeTarget()
	target.Recipe.Fit = "cover"
	batch, err := transformer.BeginBatch(context.Background(), syntheticDerivativeSource(), []DerivativeBatchTarget{target})
	if err != nil {
		t.Fatal(err)
	}
	defer batch.Close() //nolint:errcheck
	native := batch.(*vipsDerivativeBatch)
	if !filepath.IsAbs(native.directory) {
		t.Fatalf("batch directory is relative: %q", native.directory)
	}
	output, err := batch.Transform(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	if len(runner.commands) != 3 || runner.commands[2].args[0] != "--jpeg-crop-render-json-v1" {
		t.Fatalf("relative-root render commands = %+v", runner.commands)
	}
	for _, path := range runner.commands[2].args[15:18] {
		if !filepath.IsAbs(path) {
			t.Fatalf("fused path is relative: %q", path)
		}
	}
	if err := output.Reader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := batch.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("relative temporary root cleanup: entries=%v error=%v", entries, err)
	}
}

func TestVIPSDerivativeFusedJPEGRejectsInvalidNativeResultsAndCleansUp(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, from, to, want string
		nativeError, cancel  bool
	}{
		{name: "malformed facts", from: `"bands":3`, to: `"unexpected":3`, want: "media.tool_invalid"},
		{name: "wrong version", from: "vips-8.18.5", to: "vips-8.18.6", want: "media.tool_invalid"},
		{name: "missing ICC", from: `"icc_profile":true`, to: `"icc_profile":false`, want: "media.derivative_profile"},
		{name: "oversized dimensions", from: `"width":80`, to: `"width":101`, want: "media.derivative_dimensions"},
		{name: "native error", nativeError: true, want: "media.derivative_encode"},
		{name: "cancel after render", cancel: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			base := &batchCommandRunner{}
			transformer := newDerivativeTestTransformer(t, commandRunnerFunc(func(ctx context.Context, name string, args ...string) ([]byte, error) {
				contents, err := base.Run(ctx, name, args...)
				if len(args) == 18 && args[0] == "--jpeg-crop-render-json-v1" && err == nil {
					if test.nativeError {
						return []byte("/private/secret: failed render"), errors.New("native failure")
					}
					if test.cancel {
						cancel()
					} else {
						contents = []byte(strings.Replace(string(contents), test.from, test.to, 1))
					}
				}
				return contents, err
			}))
			target := jpegContainDerivativeTarget()
			target.Recipe.Fit = "cover"
			_, err := transformer.Transform(ctx, DerivativeRequest{
				Source: syntheticDerivativeSource(), Recipe: target.Recipe, Format: target.Format, Focal: target.Focal,
			})
			code, message, _ := ClassifyDerivativeError(err)
			if err == nil || (test.cancel && !errors.Is(err, context.Canceled)) || (!test.cancel && code != test.want) ||
				strings.Contains(message, "private") || strings.Contains(message, "secret") {
				t.Fatalf("Transform() error=%v code=%q want=%q", err, code, test.want)
			}
			entries, readErr := os.ReadDir(transformer.options.TemporaryRoot)
			if readErr != nil || len(entries) != 1 || len(base.commands) != 3 || base.count("--jpeg-crop-render-json-v1") != 1 ||
				base.count("--image-facts-json-v1") != 1 {
				t.Fatalf("failed render cleanup: entries=%v error=%v commands=%+v", entries, readErr, base.commands)
			}
		})
	}
}

func TestVIPSDerivativeFusedJPEGPlanVerifiesSourceBeforeNativeWork(t *testing.T) {
	t.Parallel()
	for _, mismatch := range []string{"checksum", "length"} {
		t.Run(mismatch, func(t *testing.T) {
			runner := &batchCommandRunner{}
			transformer := newDerivativeTestTransformer(t, runner)
			source := syntheticDerivativeSource()
			if mismatch == "checksum" {
				source.SHA256 = strings.Repeat("a", 64)
			} else {
				source.Bytes++
			}
			target := jpegContainDerivativeTarget()
			target.Recipe.Fit = "cover"
			_, err := transformer.BeginBatch(context.Background(), source, []DerivativeBatchTarget{target})
			code, _, _ := ClassifyInspectionError(err)
			entries, readErr := os.ReadDir(transformer.options.TemporaryRoot)
			if err == nil || code != "media.source_integrity" || len(runner.commands) != 0 || readErr != nil || len(entries) != 1 {
				t.Fatalf("unverified source: error=%v code=%q commands=%+v entries=%v read error=%v", err, code, runner.commands, entries, readErr)
			}
		})
	}
}

func TestVIPSDerivativeBatchRequiresPreviousReaderClosed(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	profilePath := filepath.Join(root, "srgb.icc")
	if err := os.WriteFile(profilePath, testICCProfile(), 0o600); err != nil {
		t.Fatalf("write profile: %v", err)
	}
	transformer, err := newVIPSDerivativeTransformer(DerivativeOptions{
		ICCProfile: profilePath, MaximumSourceBytes: 1024, MaximumOutputBytes: 1024, TemporaryRoot: root,
	}, &batchCommandRunner{})
	if err != nil {
		t.Fatalf("newVIPSDerivativeTransformer() error = %v", err)
	}
	sourceBytes := []byte("source")
	digest := sha256.Sum256(sourceBytes)
	target := DerivativeBatchTarget{
		Recipe: DerivativeRecipe{Key: "catalogue", Width: 100, Height: 100, Fit: "contain"},
		Format: DerivativeFormat{Key: "jpeg", MediaType: "image/jpeg", Extension: "jpg", Quality: 88},
		Focal:  FocalPoint{X: 0.5, Y: 0.5},
	}
	batch, err := transformer.BeginBatch(context.Background(), DerivativeSource{
		Reader: bytes.NewReader(sourceBytes), Bytes: int64(len(sourceBytes)), SHA256: hex.EncodeToString(digest[:]),
		Width: 120, Height: 80, Format: imageformat.FormatJPEG,
	}, []DerivativeBatchTarget{target, target})
	if err != nil {
		t.Fatalf("BeginBatch() error = %v", err)
	}
	defer batch.Close() //nolint:errcheck
	output, err := batch.Transform(context.Background(), target)
	if err != nil {
		t.Fatalf("first Transform() error = %v", err)
	}
	if _, err := batch.Transform(context.Background(), target); err == nil {
		t.Fatal("Transform() with outstanding reader error = nil")
	}
	if err := output.Reader.Close(); err != nil {
		t.Fatalf("close first output: %v", err)
	}
	second, err := batch.Transform(context.Background(), target)
	if err != nil {
		t.Fatalf("Transform() after close error = %v", err)
	}
	if err := second.Reader.Close(); err != nil {
		t.Fatalf("close second output: %v", err)
	}
}

func TestVIPSDerivativeBatchBoundsTemporaryFilesAcrossFullTargetSet(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	profilePath := filepath.Join(root, "srgb.icc")
	if err := os.WriteFile(profilePath, testICCProfile(), 0o600); err != nil {
		t.Fatalf("write profile: %v", err)
	}
	transformer, err := newVIPSDerivativeTransformer(DerivativeOptions{
		VIPSCommand: "test-vips", VIPSHeaderCommand: "test-vipsheader", ICCProfile: profilePath,
		MaximumSourceBytes: 1024, MaximumOutputBytes: 1024, TemporaryRoot: root,
	}, &batchCommandRunner{})
	if err != nil {
		t.Fatalf("newVIPSDerivativeTransformer() error = %v", err)
	}
	sourceBytes := []byte("source")
	digest := sha256.Sum256(sourceBytes)
	target := DerivativeBatchTarget{
		Recipe: DerivativeRecipe{Key: "dense", Width: 100, Height: 100, Fit: "cover"},
		Format: DerivativeFormat{Key: "jpeg", MediaType: "image/jpeg", Extension: "jpg", Quality: 88},
		Focal:  FocalPoint{X: 0.5, Y: 0.5},
	}
	targets := make([]DerivativeBatchTarget, 21)
	for index := range targets {
		targets[index] = target
	}
	batch, err := transformer.BeginBatch(context.Background(), DerivativeSource{
		Reader: bytes.NewReader(sourceBytes), Bytes: int64(len(sourceBytes)), SHA256: hex.EncodeToString(digest[:]),
		Width: 120, Height: 80, Format: imageformat.FormatJPEG,
	}, targets)
	if err != nil {
		t.Fatalf("BeginBatch() error = %v", err)
	}
	native := batch.(*vipsDerivativeBatch)
	defer batch.Close() //nolint:errcheck
	for index := 0; index < 21; index++ {
		output, transformErr := batch.Transform(context.Background(), target)
		if transformErr != nil {
			t.Fatalf("Transform(%d) error = %v", index, transformErr)
		}
		entries, readErr := os.ReadDir(native.directory)
		if readErr != nil || len(entries) != 4 {
			t.Fatalf("Transform(%d) temporary entries = %v, %v; want three shared plus one output", index, entries, readErr)
		}
		if closeErr := output.Reader.Close(); closeErr != nil {
			t.Fatalf("close output %d: %v", index, closeErr)
		}
		entries, readErr = os.ReadDir(native.directory)
		if readErr != nil || len(entries) != 3 {
			t.Fatalf("close output %d temporary entries = %v, %v; want only shared inputs", index, entries, readErr)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "cropped-") || strings.HasPrefix(entry.Name(), "derivative-") {
				t.Fatalf("close output %d retained per-target temporary %q", index, entry.Name())
			}
		}
	}
}

func TestVIPSDerivativeDirectJPEGContainUsesThreeCommands(t *testing.T) {
	t.Parallel()
	runner := &batchCommandRunner{}
	transformer := newDerivativeTestTransformer(t, runner)
	profile := append([]byte(nil), transformer.profile...)
	if err := os.WriteFile(transformer.options.ICCProfile, []byte("changed after activation"), 0o600); err != nil {
		t.Fatal(err)
	}
	source := syntheticDerivativeSource()
	reader := &derivativeCountingReader{Reader: source.Reader}
	source.Reader = reader
	target := jpegContainDerivativeTarget()
	batch, err := transformer.BeginBatch(context.Background(), source, []DerivativeBatchTarget{target})
	if err != nil {
		t.Fatalf("BeginBatch() error = %v", err)
	}
	native := batch.(*vipsDerivativeBatch)
	defer batch.Close() //nolint:errcheck
	if !native.direct || native.orientedPath != "" || len(runner.commands) != 1 {
		t.Fatalf("direct=%t oriented=%q commands=%+v", native.direct, native.orientedPath, runner.commands)
	}
	factsCommand := runner.commands[0]
	if factsCommand.command != "test-vipsheader" || factsCommand.args[1] != "oriented-decode" ||
		factsCommand.args[2] != "1" || factsCommand.args[3] != "1024" ||
		factsCommand.args[4] != "120" || factsCommand.args[5] != "80" {
		t.Fatalf("source facts invocation = %+v", factsCommand)
	}
	staged, err := os.ReadFile(factsCommand.args[6])
	if err != nil || string(staged) != "verified synthetic source" || reader.bytes != int(source.Bytes) {
		t.Fatalf("staged source = %q, error=%v, copied bytes=%d", staged, err, reader.bytes)
	}
	pinnedProfile, err := os.ReadFile(native.profilePath)
	if err != nil || !bytes.Equal(pinnedProfile, profile) {
		t.Fatalf("profile snapshot differs: error=%v", err)
	}
	readsAfterStage := reader.reads
	output, err := batch.Transform(context.Background(), target)
	if err != nil {
		t.Fatalf("Transform() error = %v", err)
	}
	if len(runner.commands) != 3 || runner.count("autorot") != 0 || runner.count("avg") != 0 ||
		runner.commands[1].args[0] != "thumbnail" || runner.commands[2].args[1] != "decode" {
		t.Fatalf("direct native commands = %+v", runner.commands)
	}
	thumbnail := runner.commands[1].args
	if thumbnail[1] != factsCommand.args[6]+"[access=sequential,fail-on=error]" ||
		!hasDerivativeArguments(thumbnail, "--output-profile", native.profilePath) ||
		!hasDerivativeArguments(thumbnail, "--fail-on", "error") || strings.Contains(strings.Join(thumbnail, " "), "--rotate") {
		t.Fatalf("direct thumbnail arguments = %v", thumbnail)
	}
	outputFacts := runner.commands[2].args
	if outputFacts[3] != "1024" || outputFacts[4] != "100" || outputFacts[5] != "100" ||
		output.EncoderVersion != "vips-8.18.5" || reader.reads != readsAfterStage {
		t.Fatalf("output facts=%v encoder=%q source reads=%d, want %d", outputFacts, output.EncoderVersion, reader.reads, readsAfterStage)
	}
	if err := output.Reader.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(native.directory)
	if err != nil || len(entries) != 2 {
		t.Fatalf("direct shared files = %v, error=%v", entries, err)
	}
}

func TestVIPSDerivativeBatchDirectPathRequiresEntireJPEGContainPlan(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name         string
		sourceFormat imageformat.Format
		fit          string
		format       DerivativeFormat
		direct       bool
	}{
		{name: "JPEG contain", sourceFormat: imageformat.FormatJPEG, fit: "contain", format: jpegContainDerivativeTarget().Format, direct: true},
		{name: "JPEG cover", sourceFormat: imageformat.FormatJPEG, fit: "cover", format: jpegContainDerivativeTarget().Format},
		{name: "PNG contain", sourceFormat: imageformat.FormatPNG, fit: "contain", format: jpegContainDerivativeTarget().Format},
		{name: "TIFF contain", sourceFormat: imageformat.FormatTIFF, fit: "contain", format: jpegContainDerivativeTarget().Format},
		{name: "RAW contain", sourceFormat: imageformat.FormatNEF, fit: "contain", format: jpegContainDerivativeTarget().Format},
		{name: "AVIF output", sourceFormat: imageformat.FormatJPEG, fit: "contain", format: DerivativeFormat{Key: "avif", MediaType: "image/avif", Extension: "avif", Quality: 55}},
		{name: "JXL output", sourceFormat: imageformat.FormatJPEG, fit: "contain", format: DerivativeFormat{Key: "jxl", MediaType: "image/jxl", Extension: "jxl", Quality: 88}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			runner := &batchCommandRunner{}
			transformer := newDerivativeTestTransformer(t, runner)
			source := syntheticDerivativeSource()
			source.Format = test.sourceFormat
			first, second := jpegContainDerivativeTarget(), jpegContainDerivativeTarget()
			second.Recipe.Fit, second.Format = test.fit, test.format
			batch, err := transformer.BeginBatch(context.Background(), source, []DerivativeBatchTarget{first, second})
			if err != nil {
				t.Fatalf("BeginBatch() error = %v", err)
			}
			defer batch.Close() //nolint:errcheck
			if batch.(*vipsDerivativeBatch).direct != test.direct || runner.count("autorot") != boolDerivativeCount(!test.direct) {
				t.Fatalf("direct=%t commands=%+v", batch.(*vipsDerivativeBatch).direct, runner.commands)
			}
			for _, target := range []DerivativeBatchTarget{first, second} {
				output, err := batch.Transform(context.Background(), target)
				if err != nil {
					t.Fatalf("Transform() error = %v", err)
				}
				if err := output.Reader.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if runner.count("autorot") != boolDerivativeCount(!test.direct) {
				t.Fatalf("per-target source normalization: %+v", runner.commands)
			}
		})
	}
}

func TestVIPSDerivativeBatchFreezesTargetsAndEnforcesExactOrder(t *testing.T) {
	t.Parallel()
	runner := &batchCommandRunner{}
	transformer := newDerivativeTestTransformer(t, runner)
	first := jpegContainDerivativeTarget()
	first.Format = DerivativeFormat{Key: "jxl", MediaType: "image/jxl", Extension: "jxl", Quality: 88, Effort: intPointer(6)}
	second := jpegContainDerivativeTarget()
	second.Recipe.Key = "second"
	targets := []DerivativeBatchTarget{first, second}
	batch, err := transformer.BeginBatch(context.Background(), syntheticDerivativeSource(), targets)
	if err != nil {
		t.Fatalf("BeginBatch() error = %v", err)
	}
	defer batch.Close() //nolint:errcheck
	commandsAfterStage := len(runner.commands)
	targets[0].Recipe.Width = 99
	*first.Format.Effort = 7
	for _, wrong := range []DerivativeBatchTarget{second, targets[0], first} {
		if _, err := batch.Transform(context.Background(), wrong); err == nil {
			t.Fatalf("Transform(%+v) accepted an unplanned target", wrong)
		}
	}
	if len(runner.commands) != commandsAfterStage {
		t.Fatalf("unplanned target launched native work: %+v", runner.commands)
	}
	first.Format.Effort = intPointer(6)
	for _, target := range []DerivativeBatchTarget{first, second} {
		output, err := batch.Transform(context.Background(), target)
		if err != nil {
			t.Fatalf("Transform(equal values) error = %v", err)
		}
		if err := output.Reader.Close(); err != nil {
			t.Fatal(err)
		}
	}
	commandsAfterPlan := len(runner.commands)
	if _, err := batch.Transform(context.Background(), second); err == nil || len(runner.commands) != commandsAfterPlan {
		t.Fatalf("Transform(extra) error=%v commands=%+v", err, runner.commands)
	}
}

func TestVIPSDerivativeBatchValidatesWholePlanBeforeStaging(t *testing.T) {
	t.Parallel()
	invalid := jpegContainDerivativeTarget()
	invalid.Recipe.Fit = "stretch"
	for _, targets := range [][]DerivativeBatchTarget{
		nil, make([]DerivativeBatchTarget, 65), {jpegContainDerivativeTarget(), invalid},
	} {
		runner := &batchCommandRunner{}
		transformer := newDerivativeTestTransformer(t, runner)
		source := syntheticDerivativeSource()
		reader := &derivativeCountingReader{Reader: source.Reader}
		source.Reader = reader
		if _, err := transformer.BeginBatch(context.Background(), source, targets); err == nil {
			t.Fatalf("BeginBatch(%d targets) error = nil", len(targets))
		}
		entries, err := os.ReadDir(transformer.options.TemporaryRoot)
		if err != nil || len(entries) != 1 || len(runner.commands) != 0 || reader.reads != 0 {
			t.Fatalf("invalid plan staged work: entries=%v error=%v commands=%+v reads=%d", entries, err, runner.commands, reader.reads)
		}
	}
	targets := make([]DerivativeBatchTarget, 64)
	for index := range targets {
		targets[index] = jpegContainDerivativeTarget()
	}
	transformer := newDerivativeTestTransformer(t, &batchCommandRunner{})
	batch, err := transformer.BeginBatch(context.Background(), syntheticDerivativeSource(), targets)
	if err != nil {
		t.Fatalf("BeginBatch(64 targets) error = %v", err)
	}
	if err := batch.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestVIPSDerivativeBatchCloseClosesOutstandingReader(t *testing.T) {
	t.Parallel()
	transformer := newDerivativeTestTransformer(t, &batchCommandRunner{})
	target := jpegContainDerivativeTarget()
	batch, err := transformer.BeginBatch(context.Background(), syntheticDerivativeSource(), []DerivativeBatchTarget{target})
	if err != nil {
		t.Fatal(err)
	}
	output, err := batch.Transform(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	directory := batch.(*vipsDerivativeBatch).directory
	if err := batch.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := output.Reader.Read(make([]byte, 1)); err == nil {
		t.Fatal("reader remained open after batch close")
	}
	if err := output.Reader.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatalf("closed batch directory stat = %v", err)
	}
	if _, err := batch.Transform(context.Background(), target); err == nil {
		t.Fatal("closed batch accepted a target")
	}
}

func newDerivativeTestTransformer(t *testing.T, runner commandRunner) *VIPSDerivativeTransformer {
	t.Helper()
	root := t.TempDir()
	profilePath := filepath.Join(root, "srgb.icc")
	if err := os.WriteFile(profilePath, testICCProfile(), 0o600); err != nil {
		t.Fatal(err)
	}
	transformer, err := newVIPSDerivativeTransformer(DerivativeOptions{
		VIPSCommand: "test-vips", VIPSHeaderCommand: "test-vipsheader", ICCProfile: profilePath,
		MaximumSourceBytes: 1024, MaximumOutputBytes: 1024, TemporaryRoot: root,
	}, runner)
	if err != nil {
		t.Fatal(err)
	}
	return transformer
}

func syntheticDerivativeSource() DerivativeSource {
	contents := []byte("verified synthetic source")
	digest := sha256.Sum256(contents)
	return DerivativeSource{Reader: bytes.NewReader(contents), Bytes: int64(len(contents)), SHA256: hex.EncodeToString(digest[:]),
		Width: 120, Height: 80, Format: imageformat.FormatJPEG}
}

func jpegContainDerivativeTarget() DerivativeBatchTarget {
	return DerivativeBatchTarget{
		Recipe: DerivativeRecipe{Key: "catalogue", Width: 100, Height: 100, Fit: "contain"},
		Format: DerivativeFormat{Key: "jpeg", MediaType: "image/jpeg", Extension: "jpg", Quality: 88},
		Focal:  FocalPoint{X: 0.5, Y: 0.5},
	}
}

type derivativeCountingReader struct {
	io.Reader
	reads int
	bytes int
}

func (reader *derivativeCountingReader) Read(contents []byte) (int, error) {
	reader.reads++
	count, err := reader.Reader.Read(contents)
	reader.bytes += count
	return count, err
}

func boolDerivativeCount(value bool) int {
	if value {
		return 1
	}
	return 0
}

func TestClassifyDerivativeErrorIsBounded(t *testing.T) {
	t.Parallel()

	code, message, retryable := ClassifyDerivativeError(&DerivativeError{
		Code: "media.derivative_format", Message: "media derivative format is invalid", Retryable: false,
	})
	if code != "media.derivative_format" || message != "media derivative format is invalid" || retryable {
		t.Fatalf("ClassifyDerivativeError() = %q, %q, %t", code, message, retryable)
	}
	code, message, retryable = ClassifyDerivativeError(errors.New("secret native error"))
	if code != "media.derivative_failed" || strings.Contains(message, "secret") || !retryable {
		t.Fatalf("ClassifyDerivativeError(unknown) = %q, %q, %t", code, message, retryable)
	}
}

type fixedCommandRunner struct{}

func (fixedCommandRunner) Run(_ context.Context, _ string, _ ...string) ([]byte, error) {
	return nil, nil
}

type derivativeCommand struct {
	command string
	args    []string
}

type failingAutorotRunner struct {
	commands []derivativeCommand
}

type batchCommandRunner struct {
	commands []derivativeCommand
}

func (runner *batchCommandRunner) Run(ctx context.Context, command string, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	runner.commands = append(runner.commands, derivativeCommand{command: command, args: append([]string(nil), args...)})
	if command == "vipsheader" || command == "test-vipsheader" {
		if len(args) > 0 && args[0] == "--jpeg-crop-render-json-v1" {
			if len(args) != 18 || !filepath.IsAbs(args[15]) || !filepath.IsAbs(args[16]) ||
				!strings.HasSuffix(args[15], "oriented.v") {
				return nil, errors.New("unexpected JPEG crop/render invocation")
			}
			width, widthErr := strconv.Atoi(args[9])
			height, heightErr := strconv.Atoi(args[10])
			cropWidth, cropWidthErr := strconv.Atoi(args[7])
			cropHeight, cropHeightErr := strconv.Atoi(args[8])
			maximumBytes, bytesErr := strconv.ParseInt(args[14], 10, 64)
			if widthErr != nil || heightErr != nil || cropWidthErr != nil || cropHeightErr != nil || bytesErr != nil ||
				width < 1 || height < 1 || cropWidth < 1 || cropHeight < 1 || maximumBytes < int64(len("encoded output")) {
				return nil, errors.New("invalid JPEG crop/render bounds")
			}
			if args[11] == "0" {
				width, height = min(width, cropWidth), min(height, cropHeight)
			}
			if err := os.WriteFile(args[16], []byte("encoded output"), 0o600); err != nil {
				return nil, err
			}
			return []byte(`{"contract":"libvips-image-facts-v1","encoder_version":"vips-8.18.5","width":` +
				strconv.Itoa(width) + `,"height":` + strconv.Itoa(height) + `,"bands":3,"pages":1,"icc_profile":true}`), nil
		}
		if len(args) != 7 || args[0] != "--image-facts-json-v1" || !filepath.IsAbs(args[6]) {
			return nil, errors.New("unexpected image facts invocation")
		}
		threads, threadsErr := strconv.Atoi(args[2])
		maximumBytes, bytesErr := strconv.ParseInt(args[3], 10, 64)
		maximumWidth, widthErr := strconv.Atoi(args[4])
		maximumHeight, heightErr := strconv.Atoi(args[5])
		if threadsErr != nil || bytesErr != nil || widthErr != nil || heightErr != nil || threads < 1 ||
			maximumBytes < 1 || maximumWidth < 1 || maximumHeight < 1 {
			return nil, errors.New("invalid image facts bounds")
		}
		info, statErr := os.Stat(args[6])
		if statErr != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > maximumBytes {
			return nil, errors.New("image facts byte bound exceeded")
		}
		width, height := 120, 80
		switch args[1] {
		case "oriented-decode":
			if !strings.HasSuffix(args[6], "source.jpg") {
				return nil, errors.New("unexpected direct source")
			}
		case "header":
			if !strings.HasSuffix(args[6], "oriented.v") {
				return nil, errors.New("unexpected normalized source")
			}
		case "decode":
			width, height = 100, 67
		default:
			return nil, errors.New("unexpected image facts mode")
		}
		if width > maximumWidth || height > maximumHeight {
			return nil, errors.New("image facts geometry bound exceeded")
		}
		return []byte(`{"contract":"libvips-image-facts-v1","encoder_version":"vips-8.18.5","width":` +
			strconv.Itoa(width) + `,"height":` + strconv.Itoa(height) + `,"bands":3,"pages":1,"icc_profile":true}`), nil
	}
	if len(args) == 0 {
		return nil, errors.New("missing vips operation")
	}
	switch args[0] {
	case "autorot":
		return nil, os.WriteFile(args[2], []byte("oriented"), 0o600)
	case "crop":
		return nil, os.WriteFile(args[2], []byte("cropped"), 0o600)
	case "thumbnail":
		outputPath := strings.SplitN(args[2], "[", 2)[0]
		return nil, os.WriteFile(outputPath, []byte("encoded output"), 0o600)
	default:
		return nil, errors.New("unexpected vips operation")
	}
}

func (runner *batchCommandRunner) count(operation string) int {
	count := 0
	for _, command := range runner.commands {
		if len(command.args) > 0 && command.args[0] == operation {
			count++
		}
	}
	return count
}

func intPointer(value int) *int { return &value }

func (runner *failingAutorotRunner) Run(ctx context.Context, command string, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	runner.commands = append(runner.commands, derivativeCommand{command: command, args: append([]string(nil), args...)})
	if len(args) > 0 && args[0] == "autorot" {
		return []byte("/private/camera/very-secret.nef: decoder failure"), errors.New("exit status 1")
	}
	return nil, errors.New("unexpected native invocation")
}

func hasDerivativeArguments(arguments []string, key, value string) bool {
	for index := 0; index+1 < len(arguments); index++ {
		if arguments[index] == key && arguments[index+1] == value {
			return true
		}
	}
	return false
}
