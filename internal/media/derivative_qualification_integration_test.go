//go:build integration

package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testmedia"
)

const qualificationContract = "carlina-derivative-qualification-v1"

const qualificationReferenceEncoding = "independent-autorot-icc-crop-resize-jpeg-q88-progressive-optimized-keep-none-pinned-srgb-decoded"

type qualificationFixture struct {
	Name   string `json:"name"`
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Bytes  int    `json:"bytes"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Adobe  bool   `json:"adobe"`
	Gray   bool   `json:"gray"`
	path   string
	points []image.Point
}

type qualificationOutput struct {
	Recipe  string `json:"recipe"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	Bytes   int    `json:"bytes"`
	encoded []byte
}

type qualificationSample struct {
	Fixture      string                `json:"fixture"`
	Profile      string                `json:"profile"`
	Sample       int                   `json:"sample"`
	WallMS       float64               `json:"wall_ms"`
	ChildCPUMS   float64               `json:"child_cpu_ms"`
	CommandCount int                   `json:"command_count"`
	Outputs      []qualificationOutput `json:"outputs"`
}

type qualificationQuality struct {
	Fixture           string               `json:"fixture"`
	Profile           string               `json:"profile"`
	Recipe            string               `json:"recipe"`
	MAE               float64              `json:"mae_rgb_units"`
	RMSE              float64              `json:"rmse_rgb_units"`
	MaximumPatchError float64              `json:"maximum_patch_channel_error"`
	PatchCount        int                  `json:"patch_count"`
	Width             int                  `json:"width"`
	Height            int                  `json:"height"`
	Bytes             int                  `json:"bytes"`
	Crop              [4]int               `json:"crop_source_xywh"`
	Patches           []qualificationPatch `json:"patches"`
	UncompressedMAE   float64              `json:"uncompressed_reference_mae_rgb_units_informational"`
	UncompressedRMSE  float64              `json:"uncompressed_reference_rmse_rgb_units_informational"`
}

type qualificationPatch struct {
	X                   int        `json:"x"`
	Y                   int        `json:"y"`
	Gold                [3]float64 `json:"gold_rgb"`
	Actual              [3]float64 `json:"actual_rgb"`
	MaximumChannelError float64    `json:"maximum_channel_error"`
}

type qualificationReport struct {
	Contract          string                 `json:"contract"`
	Label             string                 `json:"label"`
	Case              string                 `json:"case"`
	Passed            bool                   `json:"passed"`
	Correctness       string                 `json:"correctness"`
	ReferenceEncoding string                 `json:"reference_encoding"`
	Fixtures          []qualificationFixture `json:"fixtures"`
	Warmups           int                    `json:"warmups_excluded"`
	Samples           []qualificationSample  `json:"samples"`
	Quality           []qualificationQuality `json:"quality"`
	RejectedSources   []string               `json:"rejected_sources"`
}

// These tests intentionally run separately: the parent runs correctness once
// per binary, then alternates baseline/candidate timing processes. Every process
// needs its own report path; reports and fixture files are never overwritten.
func TestVIPSDerivativeQualificationCorrectness(t *testing.T) {
	ctx, cancel, runner, transformer, scratch := qualificationEnvironment(t)
	defer cancel()
	report := qualificationReport{Contract: qualificationContract, Label: os.Getenv("CARLINA_DERIVATIVE_QUALIFICATION_LABEL"),
		Case: "correctness", Correctness: "full-pixel-gold", ReferenceEncoding: qualificationReferenceEncoding,
		Samples: []qualificationSample{}, Quality: []qualificationQuality{}}
	defer qualificationWriteReport(t, &report)
	fixtures := qualificationFixtures(t, true)
	report.Fixtures = fixtures
	for _, fixture := range fixtures {
		t.Run(fixture.Name, func(t *testing.T) {
			goldRoot := t.TempDir()
			fullGold := qualificationGoldSource(t, ctx, runner, transformer, fixture, goldRoot)
			profiles := []string{"single", "three"}
			if fixture.Name == "panorama" {
				profiles = append(profiles, "three-focal-zero", "three-focal-one")
			}
			for _, profile := range profiles {
				targets := qualificationTargets(profile)
				outputs, _, err := qualificationRunBatch(ctx, transformer, runner, scratch, fixture, targets, true)
				if err != nil {
					t.Fatalf("%s batch failed: %v", profile, err)
				}
				for index, output := range outputs {
					qualificationCheckOutput(t, ctx, runner, fixture, targets[index], output)
					quality := qualificationCompareGold(t, ctx, runner, fixture, profile, targets[index], output, fullGold)
					report.Quality = append(report.Quality, quality)
				}
				qualificationAssertSource(t, fixture)
			}
		})
	}
	for _, malformed := range []string{"truncated", "wrong-dimensions"} {
		t.Run(malformed, func(t *testing.T) {
			fixture := fixtures[0]
			if malformed == "truncated" {
				data := qualificationReadFile(t, fixture.path)
				fixture = qualificationWriteFixture(t, t.TempDir(), "truncated", data[:len(data)/2], fixture.Width, fixture.Height, false, false)
			} else {
				fixture.Width++
			}
			outputs, _, err := qualificationRunBatch(ctx, transformer, runner, scratch, fixture, qualificationTargets("single"), true)
			if err == nil || len(outputs) != 0 {
				t.Fatalf("%s source accepted an output", malformed)
			}
			qualificationAssertEmpty(t, scratch)
			report.RejectedSources = append(report.RejectedSources, malformed)
		})
	}
}

func TestVIPSDerivativeQualificationTimings(t *testing.T) {
	ctx, cancel, runner, transformer, scratch := qualificationEnvironment(t)
	defer cancel()
	report := qualificationReport{Contract: qualificationContract, Label: os.Getenv("CARLINA_DERIVATIVE_QUALIFICATION_LABEL"),
		Case: "timings", Correctness: "pixel-gold-not-run-in-this-process; dimensions-signatures-source-integrity-cleanup-checked",
		ReferenceEncoding: qualificationReferenceEncoding, Samples: []qualificationSample{}, Quality: []qualificationQuality{}}
	defer qualificationWriteReport(t, &report)
	fixtures := qualificationFixtures(t, false)
	report.Fixtures = fixtures
	first, last := 0, 5
	if value, present := os.LookupEnv("CARLINA_DERIVATIVE_QUALIFICATION_SAMPLE"); present {
		index, err := strconv.Atoi(value)
		if err != nil || index < 0 || index > 5 {
			t.Fatal("CARLINA_DERIVATIVE_QUALIFICATION_SAMPLE must be an integer from 0 through 5")
		}
		first, last = index, index
	}
	for _, fixture := range fixtures {
		for _, profile := range []string{"single", "three"} {
			targets := qualificationTargets(profile)
			for index := first; index <= last; index++ {
				outputs, sample, err := qualificationRunBatch(ctx, transformer, runner, scratch, fixture, targets, false)
				if err != nil {
					t.Fatalf("%s/%s sample %d failed: %v", fixture.Name, profile, index, err)
				}
				// All validation below is outside the measured interval.
				for targetIndex, output := range outputs {
					qualificationCheckOutput(t, ctx, runner, fixture, targets[targetIndex], output)
				}
				qualificationAssertSource(t, fixture)
				if index == 0 {
					report.Warmups++
					continue
				}
				sample.Fixture, sample.Profile, sample.Sample = fixture.Name, profile, index
				report.Samples = append(report.Samples, sample)
			}
		}
	}
}

type qualificationCommandRunner struct {
	vips     string
	header   string
	commands int
	cpu      time.Duration
}

func (runner *qualificationCommandRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == runner.vips && (len(args) == 0 || !strings.HasPrefix(args[0], "--vips-concurrency=")) {
		args = append([]string{"--vips-concurrency=1"}, args...)
	}
	command := exec.CommandContext(ctx, name, args...)
	command.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
	command.WaitDelay = 2 * time.Second
	stdout, stderr := newBoundedOutput(64<<10), newBoundedOutput(64<<10)
	command.Stdout, command.Stderr = stdout, stderr
	runner.commands++
	err := command.Run()
	if command.ProcessState != nil {
		runner.cpu += command.ProcessState.UserTime() + command.ProcessState.SystemTime()
	}
	if stdout.truncated || stderr.truncated {
		return nil, fmt.Errorf("qualification native command exceeded its output bound")
	}
	return stdout.Bytes(), err
}

func qualificationEnvironment(t *testing.T) (context.Context, context.CancelFunc, *qualificationCommandRunner, *VIPSDerivativeTransformer, string) {
	t.Helper()
	if os.Getenv("CARLINA_DERIVATIVE_QUALIFICATION_ENABLED") != "1" {
		t.Skip("CARLINA_DERIVATIVE_QUALIFICATION_ENABLED is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	vips, header := strings.TrimSpace(os.Getenv("CARLINA_DERIVATIVE_TEST_VIPS")), strings.TrimSpace(os.Getenv("CARLINA_DERIVATIVE_TEST_VIPSHEADER"))
	if vips == "" {
		vips = "vips"
	}
	if header == "" {
		header = "vipsheader"
	}
	runner := &qualificationCommandRunner{vips: vips, header: header}
	scratch := t.TempDir()
	transformer, err := newVIPSDerivativeTransformer(DerivativeOptions{VIPSCommand: vips, VIPSHeaderCommand: header,
		VIPSConcurrency: 1, ICCProfile: os.Getenv("CARLINA_DERIVATIVE_TEST_ICC_PROFILE"),
		MaximumSourceBytes: 64 << 20, MaximumOutputBytes: 16 << 20, TemporaryRoot: scratch}, runner)
	if err != nil {
		t.Fatalf("qualification transformer setup failed: %v", err)
	}
	return ctx, cancel, runner, transformer, scratch
}

func qualificationTargets(profile string) []DerivativeBatchTarget {
	focal := FocalPoint{X: 0.5, Y: 0.5}
	if profile == "three-focal-zero" {
		focal = FocalPoint{}
	}
	if profile == "three-focal-one" {
		focal = FocalPoint{X: 1, Y: 1}
	}
	format := DerivativeFormat{Key: "jpeg", MediaType: "image/jpeg", Extension: "jpg", Quality: 88, Progressive: true}
	targets := []DerivativeBatchTarget{{Recipe: DerivativeRecipe{Key: "catalogue", Width: 768, Height: 768, Fit: "contain"}, Format: format, Focal: focal}}
	if profile != "single" {
		targets = append(targets,
			DerivativeBatchTarget{Recipe: DerivativeRecipe{Key: "dense", Width: 320, Height: 320, Fit: "cover"}, Format: format, Focal: focal},
			DerivativeBatchTarget{Recipe: DerivativeRecipe{Key: "micro", Width: 96, Height: 96, Fit: "cover"}, Format: format, Focal: focal})
	}
	return targets
}

// The single BeginBatch call is the sole baseline/candidate source adapter.
// Fixture I/O, references and validation are outside the timed interval.
func qualificationRunBatch(ctx context.Context, transformer *VIPSDerivativeTransformer, runner *qualificationCommandRunner,
	scratch string, fixture qualificationFixture, targets []DerivativeBatchTarget, checkReaderCleanup bool) ([]qualificationOutput, qualificationSample, error) {
	encoded, err := os.ReadFile(fixture.path)
	if err != nil {
		return nil, qualificationSample{}, fmt.Errorf("read synthetic fixture")
	}
	source := DerivativeSource{Reader: bytes.NewReader(encoded), Bytes: int64(len(encoded)), SHA256: fixture.SHA256,
		Width: fixture.Width, Height: fixture.Height, Format: imageformat.FormatJPEG}
	commands, cpu := runner.commands, runner.cpu
	started := time.Now()
	batch, err := transformer.BeginBatch(ctx, source, targets)
	if err != nil {
		return nil, qualificationSample{}, err
	}
	outputs := make([]qualificationOutput, 0, len(targets))
	for _, target := range targets {
		output, err := batch.Transform(ctx, target)
		if err != nil {
			_ = batch.Close()
			return nil, qualificationSample{}, err
		}
		data, readErr := io.ReadAll(io.LimitReader(output.Reader, (16<<20)+1))
		closeErr := output.Reader.Close()
		if readErr != nil || closeErr != nil || len(data) > 16<<20 {
			_ = batch.Close()
			return nil, qualificationSample{}, fmt.Errorf("read or close bounded qualification output")
		}
		outputs = append(outputs, qualificationOutput{Recipe: target.Recipe.Key, Width: output.Width, Height: output.Height, Bytes: len(data), encoded: data})
		if checkReaderCleanup {
			if err := qualificationNoTargetFiles(scratch); err != nil {
				_ = batch.Close()
				return nil, qualificationSample{}, err
			}
		}
	}
	if err := batch.Close(); err != nil {
		return nil, qualificationSample{}, fmt.Errorf("close qualification batch")
	}
	sample := qualificationSample{WallMS: float64(time.Since(started)) / float64(time.Millisecond),
		ChildCPUMS: float64(runner.cpu-cpu) / float64(time.Millisecond), CommandCount: runner.commands - commands, Outputs: outputs}
	entries, err := os.ReadDir(scratch)
	if err != nil || len(entries) != 0 {
		return nil, sample, fmt.Errorf("qualification batch retained scratch")
	}
	return outputs, sample, nil
}

func qualificationNoTargetFiles(scratch string) error {
	return filepath.WalkDir(scratch, func(_ string, entry os.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("inspect qualification scratch")
		}
		if strings.HasPrefix(entry.Name(), "derivative-") || strings.HasPrefix(entry.Name(), "cropped-") {
			return fmt.Errorf("closed output reader retained target scratch")
		}
		return nil
	})
}

func qualificationAssertEmpty(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatal("qualification retained scratch after rejection")
	}
}

// This oracle uses the documented display-coordinate crop and independent
// native resize, never the production crop helper or thumbnail operation.
func qualificationGeometry(fixture qualificationFixture, target DerivativeBatchTarget) (image.Rectangle, int, int) {
	w, h := fixture.Width, fixture.Height
	cw, ch := w, h
	if target.Recipe.Fit == "cover" {
		if int64(w)*int64(target.Recipe.Height) > int64(h)*int64(target.Recipe.Width) {
			cw = max(1, int(math.Round(float64(h)*float64(target.Recipe.Width)/float64(target.Recipe.Height))))
		} else {
			ch = max(1, int(math.Round(float64(w)*float64(target.Recipe.Height)/float64(target.Recipe.Width))))
		}
	}
	left := min(max(0, int(math.Round(target.Focal.X*float64(w)-float64(cw)/2))), w-cw)
	top := min(max(0, int(math.Round(target.Focal.Y*float64(h)-float64(ch)/2))), h-ch)
	scale := min(1.0, float64(target.Recipe.Width)/float64(cw), float64(target.Recipe.Height)/float64(ch))
	return image.Rect(left, top, left+cw, top+ch), max(1, int(math.Round(float64(cw)*scale))), max(1, int(math.Round(float64(ch)*scale)))
}

func qualificationCheckOutput(t *testing.T, ctx context.Context, runner *qualificationCommandRunner,
	fixture qualificationFixture, target DerivativeBatchTarget, output qualificationOutput) {
	t.Helper()
	_, width, height := qualificationGeometry(fixture, target)
	if output.Width != width || output.Height != height || output.Bytes == 0 || !matchesDerivativeSignature("jpeg", output.encoded) {
		t.Fatalf("%s/%s geometry/signature = %dx%d (%d bytes), want %dx%d", fixture.Name, target.Recipe.Key, output.Width, output.Height, output.Bytes, width, height)
	}
	root := t.TempDir()
	path := filepath.Join(root, "candidate.jpg")
	qualificationWriteExclusive(t, path, output.encoded)
	qualificationCheckDimensions(t, ctx, runner, path, width, height)
	metadata := qualificationHeaderFields(qualificationNative(t, ctx, runner, runner.header, "-a", path))
	if _, present := metadata["icc-profile-data"]; !present {
		t.Fatal("qualification output lacks ICC profile")
	}
	for key := range metadata {
		for _, prohibited := range []string{"exif", "iptc", "xmp", "gps"} {
			if strings.HasPrefix(key, prohibited) {
				t.Fatalf("qualification output retained %s metadata", prohibited)
			}
		}
	}
}

// Only field identifiers count as metadata. The summary line names the input
// file and may itself contain words such as EXIF/GPS in the test directory.
func qualificationHeaderFields(header []byte) map[string]string {
	fields := make(map[string]string)
	for _, line := range strings.Split(string(header), "\n") {
		key, value, found := strings.Cut(line, ":")
		key = strings.ToLower(strings.TrimSpace(key))
		if !found || key == "" {
			continue
		}
		identifier := true
		for _, character := range key {
			if !(character >= 'a' && character <= 'z' || character >= '0' && character <= '9' || character == '-' || character == '_') {
				identifier = false
				break
			}
		}
		if identifier {
			fields[key] = strings.TrimSpace(value)
		}
	}
	return fields
}

func qualificationGoldSource(t *testing.T, ctx context.Context, runner *qualificationCommandRunner,
	transformer *VIPSDerivativeTransformer, fixture qualificationFixture, root string) string {
	t.Helper()
	oriented := filepath.Join(root, "oriented.v")
	qualificationNative(t, ctx, runner, runner.vips, "autorot", fixture.path+"[access=sequential,fail-on=error]", oriented)
	qualificationCheckDimensions(t, ctx, runner, oriented, fixture.Width, fixture.Height)
	input := oriented
	if fixture.Gray {
		input = filepath.Join(root, "rgb.v")
		qualificationNative(t, ctx, runner, runner.vips, "colourspace", oriented, input, "srgb")
	}
	profile := filepath.Join(root, "srgb.icc")
	qualificationWriteExclusive(t, profile, transformer.profile)
	converted := filepath.Join(root, "converted.v")
	qualificationNative(t, ctx, runner, runner.vips, "icc_transform", input, converted, profile,
		"--embedded", "--input-profile", profile, "--depth", "8")
	return converted
}

func qualificationCompareGold(t *testing.T, ctx context.Context, runner *qualificationCommandRunner,
	fixture qualificationFixture, profile string, target DerivativeBatchTarget, output qualificationOutput, fullGold string) qualificationQuality {
	t.Helper()
	root := t.TempDir()
	crop, width, height := qualificationGeometry(fixture, target)
	cropped, reference := filepath.Join(root, "crop.v"), filepath.Join(root, "reference.v")
	qualificationNative(t, ctx, runner, runner.vips, "crop", fullGold, cropped,
		strconv.Itoa(crop.Min.X), strconv.Itoa(crop.Min.Y), strconv.Itoa(crop.Dx()), strconv.Itoa(crop.Dy()))
	qualificationNative(t, ctx, runner, runner.vips, "resize", cropped, reference, qualificationFloat(float64(width)/float64(crop.Dx())),
		"--vscale", qualificationFloat(float64(height)/float64(crop.Dy())), "--kernel", "lanczos3")
	qualificationCheckDimensions(t, ctx, runner, reference, width, height)
	// The normative gold uses the same declared lossy encoding as the candidate,
	// after independently materializing orientation, color conversion and crop.
	// This retains color-conversion failures without charging the candidate for
	// the expected Q88 JPEG quantization/chroma error itself.
	referenceJPEG, referenceDecoded := filepath.Join(root, "reference.jpg"), filepath.Join(root, "reference-decoded.v")
	profilePath := filepath.Join(filepath.Dir(fullGold), "srgb.icc")
	qualificationNative(t, ctx, runner, runner.vips, "copy", reference,
		referenceJPEG+"[Q=88,optimize-coding=true,interlace=true,keep=none,profile="+profilePath+"]")
	qualificationNative(t, ctx, runner, runner.vips, "colourspace",
		referenceJPEG+"[access=sequential,fail-on=error]", referenceDecoded, "srgb")
	qualificationCheckDimensions(t, ctx, runner, referenceDecoded, width, height)
	candidate, decoded := filepath.Join(root, "candidate.jpg"), filepath.Join(root, "decoded.v")
	qualificationWriteExclusive(t, candidate, output.encoded)
	qualificationNative(t, ctx, runner, runner.vips, "colourspace", candidate+"[access=sequential,fail-on=error]", decoded, "srgb")
	actualFloat := filepath.Join(root, "actual-float.v")
	qualificationNative(t, ctx, runner, runner.vips, "cast", decoded, actualFloat, "float")
	mae, rmse := qualificationPixelErrors(t, ctx, runner, actualFloat, referenceDecoded, root, "normative")
	uncompressedMAE, uncompressedRMSE := qualificationPixelErrors(t, ctx, runner, actualFloat, reference, root, "uncompressed")
	quality := qualificationQuality{Fixture: fixture.Name, Profile: profile, Recipe: target.Recipe.Key, MAE: mae, RMSE: rmse,
		Width: width, Height: height, Bytes: output.Bytes, Crop: [4]int{crop.Min.X, crop.Min.Y, crop.Dx(), crop.Dy()},
		UncompressedMAE: uncompressedMAE, UncompressedRMSE: uncompressedRMSE}
	for _, point := range fixture.points {
		if !point.In(crop) {
			continue
		}
		x := min(width-1, max(0, int(math.Round((float64(point.X-crop.Min.X)+0.5)*float64(width)/float64(crop.Dx())-0.5))))
		y := min(height-1, max(0, int(math.Round((float64(point.Y-crop.Min.Y)+0.5)*float64(height)/float64(crop.Dy())-0.5))))
		gold := qualificationPoint(t, ctx, runner, referenceDecoded, x, y)
		actual := qualificationPoint(t, ctx, runner, decoded, x, y)
		patch := qualificationPatch{X: x, Y: y, Gold: gold, Actual: actual}
		for channel := range 3 {
			patch.MaximumChannelError = max(patch.MaximumChannelError, math.Abs(gold[channel]-actual[channel]))
		}
		quality.MaximumPatchError = max(quality.MaximumPatchError, patch.MaximumChannelError)
		quality.Patches = append(quality.Patches, patch)
		quality.PatchCount++
	}
	if quality.PatchCount == 0 {
		t.Fatal("qualification crop has no independent color probe")
	}
	if mae > 3 || rmse > 6 || quality.MaximumPatchError > 4 {
		t.Errorf("%s/%s/%s pixels: MAE %.4f (max 3), RMSE %.4f (max 6), patch %.4f (max 4)",
			fixture.Name, profile, target.Recipe.Key, mae, rmse, quality.MaximumPatchError)
	}
	return quality
}

func qualificationPixelErrors(t *testing.T, ctx context.Context, runner *qualificationCommandRunner,
	actualFloat, reference, root, prefix string) (float64, float64) {
	t.Helper()
	referenceFloat, difference := filepath.Join(root, prefix+"-reference-float.v"), filepath.Join(root, prefix+"-difference.v")
	absolute, squared := filepath.Join(root, prefix+"-absolute.v"), filepath.Join(root, prefix+"-squared.v")
	qualificationNative(t, ctx, runner, runner.vips, "cast", reference, referenceFloat, "float")
	qualificationNative(t, ctx, runner, runner.vips, "subtract", actualFloat, referenceFloat, difference)
	qualificationNative(t, ctx, runner, runner.vips, "abs", difference, absolute)
	qualificationNative(t, ctx, runner, runner.vips, "multiply", difference, difference, squared)
	mae := qualificationScalar(t, qualificationNative(t, ctx, runner, runner.vips, "avg", absolute))
	rmse := math.Sqrt(qualificationScalar(t, qualificationNative(t, ctx, runner, runner.vips, "avg", squared)))
	return mae, rmse
}

func qualificationNative(t *testing.T, ctx context.Context, runner *qualificationCommandRunner, command string, arguments ...string) []byte {
	t.Helper()
	output, err := runner.Run(ctx, command, arguments...)
	if err != nil {
		t.Fatalf("qualification native operation %q failed: %v", arguments[0], err)
	}
	return output
}

func qualificationCheckDimensions(t *testing.T, ctx context.Context, runner *qualificationCommandRunner, path string, width, height int) {
	t.Helper()
	for _, dimension := range []struct {
		field string
		want  int
	}{{"width", width}, {"height", height}} {
		got, err := strconv.Atoi(strings.TrimSpace(string(qualificationNative(t, ctx, runner, runner.header, "-f", dimension.field, path))))
		if err != nil || got != dimension.want {
			t.Fatalf("qualification %s=%d, want %d", dimension.field, got, dimension.want)
		}
	}
}

func qualificationScalar(t *testing.T, value []byte) float64 {
	t.Helper()
	number, err := strconv.ParseFloat(strings.TrimSpace(string(value)), 64)
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) || number < 0 {
		t.Fatal("qualification native scalar is invalid")
	}
	return number
}

func qualificationPoint(t *testing.T, ctx context.Context, runner *qualificationCommandRunner, path string, x, y int) [3]float64 {
	t.Helper()
	values := strings.Fields(string(qualificationNative(t, ctx, runner, runner.vips, "getpoint", path, strconv.Itoa(x), strconv.Itoa(y))))
	if len(values) != 3 {
		t.Fatalf("qualification color probe returned %d channels, want 3", len(values))
	}
	var result [3]float64
	for index, value := range values {
		result[index] = qualificationScalar(t, []byte(value))
	}
	return result
}

func qualificationFloat(value float64) string { return strconv.FormatFloat(value, 'g', 17, 64) }

type qualificationManifest struct {
	Contract           string                 `json:"contract"`
	AdobeProfileSHA256 string                 `json:"adobe_profile_sha256"`
	Fixtures           []qualificationFixture `json:"fixtures"`
}

func qualificationFixtures(t *testing.T, includeSmall bool) []qualificationFixture {
	t.Helper()
	adobe, err := readICCProfile("/usr/share/color/icc/compatibleWithAdobeRGB1998.icc")
	if err != nil {
		t.Fatal("required installed Adobe RGB fixture profile is unavailable or invalid")
	}
	adobeHash := sha256.Sum256(adobe)
	root := os.Getenv("CARLINA_DERIVATIVE_QUALIFICATION_FIXTURES")
	if root == "" {
		root = t.TempDir()
	}
	qualificationRequireDirectory(t, root)
	manifestPath := filepath.Join(root, "carlina-derivative-qualification-v1.json")
	var fixtures []qualificationFixture
	if _, err := os.Lstat(manifestPath); err == nil {
		contents := qualificationReadFile(t, manifestPath)
		var manifest qualificationManifest
		decoder := json.NewDecoder(bytes.NewReader(contents))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&manifest); err != nil {
			t.Fatal("invalid qualification fixture manifest")
		}
		var trailing any
		if decoder.Decode(&trailing) != io.EOF || manifest.Contract != qualificationContract ||
			manifest.AdobeProfileSHA256 != hex.EncodeToString(adobeHash[:]) || len(manifest.Fixtures) != 2 {
			t.Fatal("qualification fixture manifest does not match this protocol/profile")
		}
		fixtures = manifest.Fixtures
		for index := range fixtures {
			expected := []string{"rgb-12mp", "adobe-12mp"}[index]
			fixture := &fixtures[index]
			if fixture.Name != expected || fixture.File != "carlina-q-v1-"+expected+".jpg" || fixture.Width != 4000 || fixture.Height != 3000 ||
				fixture.Adobe != (index == 1) || fixture.Gray {
				t.Fatal("qualification fixture manifest has unexpected entries")
			}
			fixture.path = filepath.Join(root, fixture.File)
			fixture.points = qualificationPatternPoints(4000, 3000, 1)
			qualificationAssertSource(t, *fixture)
		}
		if !bytes.Equal(qualificationAttachICC(t, qualificationReadFile(t, fixtures[0].path), adobe), qualificationReadFile(t, fixtures[1].path)) {
			t.Fatal("qualification Adobe fixture does not preserve the plain fixture's encoded RGB pixels")
		}
	} else if !os.IsNotExist(err) {
		t.Fatal("cannot inspect qualification fixture manifest")
	} else {
		plain := qualificationPatternJPEG(t, 4000, 3000, false)
		fixtures = []qualificationFixture{
			qualificationWriteFixture(t, root, "rgb-12mp", plain, 4000, 3000, false, false),
			qualificationWriteFixture(t, root, "adobe-12mp", qualificationAttachICC(t, plain, adobe), 4000, 3000, true, false),
		}
		manifest := qualificationManifest{Contract: qualificationContract, AdobeProfileSHA256: hex.EncodeToString(adobeHash[:]), Fixtures: fixtures}
		contents, err := json.MarshalIndent(manifest, "", "  ")
		if err != nil {
			t.Fatal("encode qualification fixture manifest")
		}
		qualificationWriteExclusive(t, manifestPath, contents)
	}
	if !includeSmall {
		return fixtures
	}
	smallRoot := t.TempDir()
	original := qualificationPatternJPEG(t, 640, 480, false)
	for _, orientation := range []int{2, 6, 8} {
		width, height := 640, 480
		if orientation == 6 || orientation == 8 {
			width, height = height, width
		}
		fixture := qualificationWriteFixture(t, smallRoot, "orientation-"+strconv.Itoa(orientation), qualificationAttachOrientation(original, uint16(orientation)), width, height, false, false)
		fixture.points = qualificationPatternPoints(640, 480, orientation)
		fixtures = append(fixtures, fixture)
	}
	// Odd-sized quarter turns expose out-of-order source reads during the
	// direct JPEG path's full, display-oriented validation decode.
	odd := qualificationPatternJPEG(t, 1201, 801, false)
	for _, orientation := range []int{1, 6, 8} {
		encoded, width, height := odd, 1201, 801
		if orientation != 1 {
			encoded = qualificationAttachOrientation(odd, uint16(orientation))
			width, height = height, width
		}
		fixture := qualificationWriteFixture(t, smallRoot, "odd-orientation-"+strconv.Itoa(orientation), encoded, width, height, false, false)
		fixture.points = qualificationPatternPoints(1201, 801, orientation)
		fixtures = append(fixtures, fixture)
	}
	fixtures = append(fixtures,
		qualificationWriteFixture(t, smallRoot, "tiny", qualificationPatternJPEG(t, 128, 96, false), 128, 96, false, false),
		qualificationWriteFixture(t, smallRoot, "panorama", qualificationPatternJPEG(t, 4000, 400, false), 4000, 400, false, false),
		qualificationWriteFixture(t, smallRoot, "grayscale", qualificationPatternJPEG(t, 640, 480, true), 640, 480, false, true))
	metadata, err := testmedia.InspectionJPEG()
	if err != nil {
		t.Fatal("generate synthetic EXIF/GPS fixture")
	}
	fixture := qualificationWriteFixture(t, smallRoot, "exif-gps", metadata, 16, 24, false, false)
	fixture.points = []image.Point{{X: 8, Y: 12}}
	return append(fixtures, fixture)
}

func qualificationPatternJPEG(t *testing.T, width, height int, gray bool) []byte {
	t.Helper()
	pattern := image.NewNRGBA(image.Rect(0, 0, width, height))
	markers := []color.NRGBA{{R: 200, G: 40, B: 40, A: 255}, {R: 40, G: 170, B: 40, A: 255}, {R: 40, G: 40, B: 200, A: 255}, {R: 200, G: 170, B: 40, A: 255}}
	for y := range height {
		for x := range width {
			pixel := color.NRGBA{R: uint8(40 + 160*x/max(1, width-1)), G: uint8(30 + 170*y/max(1, height-1)),
				B: uint8(40 + 100*(x+y)/max(1, width+height-2)), A: 255}
			if x < width/6 && y < height/6 {
				pixel = markers[0]
			}
			if x >= width-width/6 && y < height/6 {
				pixel = markers[1]
			}
			if x < width/6 && y >= height-height/6 {
				pixel = markers[2]
			}
			if x >= width-width/6 && y >= height-height/6 {
				pixel = markers[3]
			}
			if x >= width*45/100 && x < width*55/100 && y >= height*45/100 && y < height*55/100 {
				pixel = color.NRGBA{R: 150, G: 95, B: 60, A: 255}
			}
			pattern.SetNRGBA(x, y, pixel)
		}
	}
	var source image.Image = pattern
	if gray {
		converted := image.NewGray(pattern.Bounds())
		for y := range height {
			for x := range width {
				converted.Set(x, y, pattern.At(x, y))
			}
		}
		source = converted
	}
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, source, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal("encode deterministic qualification JPEG")
	}
	return encoded.Bytes()
}

func qualificationPatternPoints(width, height, orientation int) []image.Point {
	points := []image.Point{{X: width / 12, Y: height / 12}, {X: width - width/12, Y: height / 12},
		{X: width / 12, Y: height - height/12}, {X: width - width/12, Y: height - height/12}, {X: width / 2, Y: height / 2}}
	for index, point := range points {
		switch orientation {
		case 2:
			points[index] = image.Pt(width-1-point.X, point.Y)
		case 6:
			points[index] = image.Pt(height-1-point.Y, point.X)
		case 8:
			points[index] = image.Pt(point.Y, width-1-point.X)
		}
	}
	return points
}

func qualificationAttachOrientation(original []byte, orientation uint16) []byte {
	tiff := make([]byte, 26)
	copy(tiff, "II")
	binary.LittleEndian.PutUint16(tiff[2:], 42)
	binary.LittleEndian.PutUint32(tiff[4:], 8)
	binary.LittleEndian.PutUint16(tiff[8:], 1)
	binary.LittleEndian.PutUint16(tiff[10:], 0x0112)
	binary.LittleEndian.PutUint16(tiff[12:], 3)
	binary.LittleEndian.PutUint32(tiff[14:], 1)
	binary.LittleEndian.PutUint16(tiff[18:], orientation)
	payload := append([]byte("Exif\x00\x00"), tiff...)
	length := len(payload) + 2
	result := append([]byte(nil), original[:2]...)
	result = append(result, 0xff, 0xe1, byte(length>>8), byte(length))
	result = append(result, payload...)
	return append(result, original[2:]...)
}

func qualificationAttachICC(t *testing.T, original, profile []byte) []byte {
	t.Helper()
	const chunkSize = 65519
	chunks := (len(profile) + chunkSize - 1) / chunkSize
	if len(original) < 2 || original[0] != 0xff || original[1] != 0xd8 || chunks < 1 || chunks > 255 {
		t.Fatal("invalid qualification ICC injection input")
	}
	result := append([]byte(nil), original[:2]...)
	for index := 0; index < chunks; index++ {
		payload := append([]byte("ICC_PROFILE\x00"), byte(index+1), byte(chunks))
		payload = append(payload, profile[index*chunkSize:min(len(profile), (index+1)*chunkSize)]...)
		length := len(payload) + 2
		result = append(result, 0xff, 0xe2, byte(length>>8), byte(length))
		result = append(result, payload...)
	}
	return append(result, original[2:]...)
}

func qualificationWriteFixture(t *testing.T, root, name string, data []byte, width, height int, adobe, gray bool) qualificationFixture {
	t.Helper()
	file := "carlina-q-v1-" + name + ".jpg"
	path := filepath.Join(root, file)
	qualificationWriteExclusive(t, path, data)
	hash := sha256.Sum256(data)
	return qualificationFixture{Name: name, File: file, SHA256: hex.EncodeToString(hash[:]), Bytes: len(data), Width: width, Height: height,
		Adobe: adobe, Gray: gray, path: path, points: qualificationPatternPoints(width, height, 1)}
}

func qualificationAssertSource(t *testing.T, fixture qualificationFixture) {
	t.Helper()
	data := qualificationReadFile(t, fixture.path)
	hash := sha256.Sum256(data)
	if len(data) != fixture.Bytes || hex.EncodeToString(hash[:]) != fixture.SHA256 {
		t.Fatal("qualification source bytes changed")
	}
}

func qualificationReadFile(t *testing.T, path string) []byte {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > 64<<20 {
		t.Fatal("qualification file is absent, linked or outside byte bounds")
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal("open qualification file")
	}
	data, readErr := io.ReadAll(io.LimitReader(file, (64<<20)+1))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil || len(data) > 64<<20 {
		t.Fatal("read bounded qualification file")
	}
	return data
}

func qualificationRequireDirectory(t *testing.T, root string) {
	t.Helper()
	real, err := filepath.EvalSymlinks(root)
	info, statErr := os.Lstat(root)
	if !filepath.IsAbs(root) || err != nil || statErr != nil || !info.IsDir() || filepath.Clean(real) != filepath.Clean(root) {
		t.Fatal("qualification directory must be an existing absolute directory without symlinks")
	}
}

func qualificationWriteExclusive(t *testing.T, path string, data []byte) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal("qualification refuses to overwrite an existing file or symlink")
	}
	_, writeErr := file.Write(data)
	syncErr := file.Sync()
	closeErr := file.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		t.Fatal("write and sync qualification file")
	}
}

func qualificationWriteReport(t *testing.T, report *qualificationReport) {
	t.Helper()
	path := os.Getenv("CARLINA_DERIVATIVE_QUALIFICATION_REPORT")
	if path == "" {
		return
	}
	if !filepath.IsAbs(path) {
		t.Error("qualification report must have an absolute path")
		return
	}
	qualificationRequireDirectory(t, filepath.Dir(path))
	report.Passed = !t.Failed()
	contents, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Error("encode qualification report")
		return
	}
	qualificationWriteExclusive(t, path, append(contents, '\n'))
}
