package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testmedia"
)

func TestParseCaptureMetadataEmitsResolvedDateTimeOriginalCandidate(t *testing.T) {
	t.Parallel()

	candidate, warnings := parseCaptureMetadata(metadataValues{
		fieldDateTimeOriginal:   "2026:08:04 12:34:56 (2026:08:04 12:34:56)",
		fieldOffsetTimeOriginal: "+02:00 (+02:00)",
		fieldSubSecTimeOriginal: "125 (125, 3 bytes)",
	})
	if candidate == nil || candidate.Status != CaptureDateStatusResolved || candidate.RuleVersion != CaptureDateRuleEXIFOriginalV1 ||
		candidate.ResolvedAt == nil || candidate.CapturedLocal == nil || candidate.OffsetMinutes == nil || candidate.RejectionCode != "" {
		t.Fatalf("candidate = %+v", candidate)
	}
	if got := candidate.ResolvedAt.Format("2006-01-02T15:04:05.000000000Z"); got != "2026-08-04T10:34:56.125000000Z" {
		t.Fatalf("ResolvedAt = %s", got)
	}
	if got := candidate.CapturedLocal.Format("2006-01-02T15:04:05.000000000"); got != "2026-08-04T12:34:56.125000000" {
		t.Fatalf("CapturedLocal = %s", got)
	}
	if *candidate.OffsetMinutes != 120 || len(warnings) != 0 {
		t.Fatalf("offset = %d, warnings = %v", *candidate.OffsetMinutes, warnings)
	}
}

func TestParseCaptureMetadataEmitsUnresolvedLocalCandidateWithoutValidOffset(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name        string
		offset      string
		wantWarning string
	}{
		{name: "missing"},
		{name: "invalid", offset: "+14:30", wantWarning: "capture_offset_invalid"},
		{name: "trailing digit", offset: "+02:000", wantWarning: "capture_offset_invalid"},
	} {
		t.Run(test.name, func(t *testing.T) {
			values := metadataValues{fieldDateTimeOriginal: "2026:08:04 12:34:56"}
			if test.offset != "" {
				values[fieldOffsetTimeOriginal] = test.offset
			}
			candidate, warnings := parseCaptureMetadata(values)
			if candidate == nil || candidate.Status != CaptureDateStatusUnresolvedLocal || candidate.RuleVersion != CaptureDateRuleEXIFOriginalV1 ||
				candidate.ResolvedAt != nil || candidate.CapturedLocal == nil || candidate.OffsetMinutes != nil {
				t.Fatalf("candidate = %+v", candidate)
			}
			if test.wantWarning == "" && candidate.RejectionCode != "" {
				t.Fatalf("candidate rejection = %q", candidate.RejectionCode)
			}
			if test.wantWarning != "" && candidate.RejectionCode != test.wantWarning {
				t.Fatalf("candidate rejection = %q", candidate.RejectionCode)
			}
			if test.wantWarning == "" && len(warnings) != 0 {
				t.Fatalf("warnings = %v", warnings)
			}
			if test.wantWarning != "" && (len(warnings) != 1 || warnings[0] != test.wantWarning) {
				t.Fatalf("warnings = %v", warnings)
			}
		})
	}
}

func TestParseCaptureMetadataEmitsRejectedCandidateForInvalidDateTimeOriginal(t *testing.T) {
	t.Parallel()

	for _, value := range []string{"2026:99:04 12:34:56", "2026:08:04 12:34:560", "0001:01:01 00:00:00", "1895:06:01 12:00:00"} {
		candidate, warnings := parseCaptureMetadata(metadataValues{fieldDateTimeOriginal: value})
		if candidate == nil || candidate.RuleVersion != CaptureDateRuleEXIFOriginalV1 || candidate.Status != CaptureDateStatusRejected ||
			candidate.CapturedLocal != nil || candidate.ResolvedAt != nil || candidate.OffsetMinutes != nil ||
			candidate.RejectionCode != CaptureDateRejectionDateTimeInvalid {
			t.Fatalf("value %q candidate = %+v", value, candidate)
		}
		if len(warnings) != 1 || warnings[0] != CaptureDateRejectionDateTimeInvalid {
			t.Fatalf("value %q warnings = %v", value, warnings)
		}
	}
}

func TestParseCaptureMetadataRejectsOverlongSubsecondToken(t *testing.T) {
	t.Parallel()

	candidate, warnings := parseCaptureMetadata(metadataValues{
		fieldDateTimeOriginal:   "2026:08:04 12:34:56",
		fieldOffsetTimeOriginal: "+02:00",
		fieldSubSecTimeOriginal: "1234567890123456789",
	})
	if candidate == nil || candidate.Status != CaptureDateStatusResolved || candidate.CapturedLocal == nil || candidate.CapturedLocal.Nanosecond() != 0 {
		t.Fatalf("candidate = %+v", candidate)
	}
	if len(warnings) != 1 || warnings[0] != "capture_subsecond_invalid" {
		t.Fatalf("warnings = %v", warnings)
	}
}

func TestParseCaptureMetadataOmitsCandidateWhenDateTimeOriginalIsAbsent(t *testing.T) {
	t.Parallel()

	candidate, warnings := parseCaptureMetadata(metadataValues{})
	if candidate != nil || len(warnings) != 0 {
		t.Fatalf("candidate = %+v warnings=%v", candidate, warnings)
	}
}

func TestVIPSInspectorVerifiesSourceAndNormalizesAllowlistedFields(t *testing.T) {
	t.Parallel()

	fixture, err := testmedia.InspectionJPEG()
	if err != nil {
		t.Fatalf("InspectionJPEG() error = %v", err)
	}
	hash := sha256.Sum256(fixture)
	runner := &fakeInspectionRunner{fields: inspectionFieldFixture()}
	inspector, err := newVIPSInspector(InspectionOptions{
		VIPSCommand: "test-vips", VIPSHeaderCommand: "test-vipsheader", RawCaptureMetadataCommand: "test-libraw",
		MaximumBytes: 1 << 20, MaximumPixels: 1_000_000, MaximumDimension: 1_000,
	}, runner)
	if err != nil {
		t.Fatalf("newVIPSInspector() error = %v", err)
	}
	result, err := inspector.Inspect(context.Background(), InspectionSource{
		Reader: bytes.NewReader(fixture), Bytes: int64(len(fixture)), SHA256: hex.EncodeToString(hash[:]),
		Format: imageformat.FormatJPEG,
	})
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}
	if !runner.decoded || runner.headerCalls != 1 || runner.calls != 2 || result.Version != InspectionVersion || result.SourceWidth != 24 ||
		result.SourceHeight != 16 || result.Width != 16 || result.Height != 24 || result.Orientation != 6 {
		t.Fatalf("result = %+v decoded = %v header calls = %d calls = %d", result, runner.decoded, runner.headerCalls, runner.calls)
	}
	if result.CaptureDate == nil || result.CaptureDate.Status != CaptureDateStatusResolved || result.CapturedAt == nil || result.CapturedAt.Hour() != 10 || len(result.Warnings) != 0 {
		t.Fatalf("result = %+v", result)
	}
	if len(runner.commands) != 2 || runner.commands[0].command != "test-vipsheader" ||
		len(runner.commands[0].args) != 4 || runner.commands[0].args[0] != "--inspection-json-v1" ||
		runner.commands[0].args[1] != "raster" || runner.commands[0].args[2] != "1048576" ||
		!filepath.IsAbs(runner.commands[0].args[3]) || len(runner.commands[1].args) == 0 || runner.commands[1].args[0] != "avg" {
		t.Fatalf("header command = %+v", runner.commands)
	}
}

func TestVIPSInspectorRejectsIntegrityMismatchBeforeNativeCommands(t *testing.T) {
	t.Parallel()

	runner := &fakeInspectionRunner{fields: inspectionFieldFixture()}
	inspector, err := newVIPSInspector(InspectionOptions{MaximumBytes: 1024}, runner)
	if err != nil {
		t.Fatalf("newVIPSInspector() error = %v", err)
	}
	_, err = inspector.Inspect(context.Background(), InspectionSource{
		Reader: strings.NewReader("image"), Bytes: 5, SHA256: strings.Repeat("0", 64),
		Format: imageformat.FormatJPEG,
	})
	code, _, retryable := ClassifyInspectionError(err)
	if code != "media.source_integrity" || retryable || runner.calls != 0 {
		t.Fatalf("error = %v code=%q retryable=%v calls=%d", err, code, retryable, runner.calls)
	}
}

func TestVIPSInspectorAgainstConfiguredCommands(t *testing.T) {
	vipsCommand := os.Getenv("CARLINA_TEST_VIPS_COMMAND")
	vipsHeaderCommand := os.Getenv("CARLINA_TEST_VIPSHEADER_COMMAND")
	if vipsCommand == "" || vipsHeaderCommand == "" {
		t.Skip("CARLINA_TEST_VIPS_COMMAND and CARLINA_TEST_VIPSHEADER_COMMAND are not set")
	}
	fixture, err := testmedia.InspectionJPEG()
	if err != nil {
		t.Fatalf("InspectionJPEG() error = %v", err)
	}
	hash := sha256.Sum256(fixture)
	inspector, err := NewVIPSInspector(InspectionOptions{
		VIPSCommand: vipsCommand, VIPSHeaderCommand: vipsHeaderCommand, MaximumBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("NewVIPSInspector() error = %v", err)
	}
	result, err := inspector.Inspect(context.Background(), InspectionSource{
		Reader: bytes.NewReader(fixture), Bytes: int64(len(fixture)), SHA256: hex.EncodeToString(hash[:]),
		Format: imageformat.FormatJPEG,
	})
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}
	if result.SourceWidth != 24 || result.SourceHeight != 16 || result.Width != 16 || result.Height != 24 ||
		result.Orientation != 6 || result.CaptureDate == nil || result.CapturedAt == nil || result.Details.Location == nil ||
		!closeFloat(result.Details.Location.Latitude, 50.05833333333333) ||
		!closeFloat(result.Details.Location.Longitude, 19.9375) || result.Details.Location.AltitudeM == nil ||
		!closeFloat(*result.Details.Location.AltitudeM, 250.3) || len(result.Warnings) != 0 {
		t.Fatalf("result = %+v", result)
	}
}

func TestVIPSInspectorRejectsTruncatedJPEGAgainstConfiguredCommands(t *testing.T) {
	vipsCommand := os.Getenv("CARLINA_TEST_VIPS_COMMAND")
	vipsHeaderCommand := os.Getenv("CARLINA_TEST_VIPSHEADER_COMMAND")
	if vipsCommand == "" || vipsHeaderCommand == "" {
		t.Skip("CARLINA_TEST_VIPS_COMMAND and CARLINA_TEST_VIPSHEADER_COMMAND are not set")
	}
	fixture, err := testmedia.InspectionJPEG()
	if err != nil {
		t.Fatal(err)
	}
	fixture = fixture[:len(fixture)-100]
	root := t.TempDir()
	inspector, err := NewVIPSInspector(InspectionOptions{
		VIPSCommand: vipsCommand, VIPSHeaderCommand: vipsHeaderCommand, MaximumBytes: 1 << 20, TemporaryRoot: root,
	})
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(fixture)
	_, err = inspector.Inspect(context.Background(), InspectionSource{
		Reader: bytes.NewReader(fixture), Bytes: int64(len(fixture)), SHA256: hex.EncodeToString(digest[:]),
		Format: imageformat.FormatJPEG,
	})
	code, message, retryable := ClassifyInspectionError(err)
	if code != "media.decode_failed" || message != "media could not be decoded completely" || retryable {
		t.Fatalf("truncated JPEG = %v code = %q retryable = %t", err, code, retryable)
	}
	entries, readErr := os.ReadDir(root)
	if readErr != nil || len(entries) != 0 {
		t.Fatalf("inspection temporary root entries = %v, %v", entries, readErr)
	}
}

func TestVIPSInspectorTIFFFixturesAgainstConfiguredCommands(t *testing.T) {
	vipsCommand := os.Getenv("CARLINA_TEST_VIPS_COMMAND")
	vipsHeaderCommand := os.Getenv("CARLINA_TEST_VIPSHEADER_COMMAND")
	if vipsCommand == "" || vipsHeaderCommand == "" {
		t.Skip("CARLINA_TEST_VIPS_COMMAND and CARLINA_TEST_VIPSHEADER_COMMAND are not set")
	}
	for _, test := range []struct {
		name    string
		options testmedia.TIFFOptions
	}{
		{name: "classic little endian grayscale 8 orientation ICC", options: testmedia.TIFFOptions{
			LittleEndian: true, Width: 4, Height: 3, SamplesPerPixel: 1, BitsPerSample: 8,
			Orientation: 6, Pages: 1, IncludeICC: true,
		}},
		{name: "classic big endian RGB 8", options: testmedia.TIFFOptions{
			Width: 4, Height: 3, SamplesPerPixel: 3, BitsPerSample: 8, Orientation: 1, Pages: 1,
		}},
		{name: "classic little endian grayscale 16", options: testmedia.TIFFOptions{
			LittleEndian: true, Width: 4, Height: 3, SamplesPerPixel: 1, BitsPerSample: 16,
			Orientation: 1, Pages: 1,
		}},
		{name: "classic big endian RGB 16", options: testmedia.TIFFOptions{
			Width: 4, Height: 3, SamplesPerPixel: 3, BitsPerSample: 16, Orientation: 1, Pages: 1,
		}},
		{name: "big little endian RGB 8", options: testmedia.TIFFOptions{
			LittleEndian: true, BigTIFF: true, Width: 4, Height: 3, SamplesPerPixel: 3, BitsPerSample: 8,
			Orientation: 1, Pages: 1,
		}},
		{name: "big big endian RGB 16 orientation ICC", options: testmedia.TIFFOptions{
			BigTIFF: true, Width: 4, Height: 3, SamplesPerPixel: 3, BitsPerSample: 16,
			Orientation: 6, Pages: 1, IncludeICC: true,
		}},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			fixture, fixtureErr := testmedia.TIFF(test.options)
			if fixtureErr != nil {
				t.Fatalf("testmedia.TIFF() error = %v", fixtureErr)
			}
			digest := sha256.Sum256(fixture)
			inspector, inspectorErr := NewVIPSInspector(InspectionOptions{
				VIPSCommand: vipsCommand, VIPSHeaderCommand: vipsHeaderCommand, MaximumBytes: 1 << 20,
			})
			if inspectorErr != nil {
				t.Fatalf("NewVIPSInspector() error = %v", inspectorErr)
			}
			result, inspectErr := inspector.Inspect(context.Background(), InspectionSource{
				Reader: bytes.NewReader(fixture), Bytes: int64(len(fixture)), SHA256: hex.EncodeToString(digest[:]),
				Format: imageformat.FormatTIFF,
			})
			if inspectErr != nil {
				t.Fatalf("Inspect() error = %v", inspectErr)
			}
			wantWidth, wantHeight := test.options.Width, test.options.Height
			if test.options.Orientation >= 5 {
				wantWidth, wantHeight = wantHeight, wantWidth
			}
			if result.SourceWidth != test.options.Width || result.SourceHeight != test.options.Height ||
				result.Width != wantWidth || result.Height != wantHeight || result.Orientation != test.options.Orientation {
				t.Fatalf("inspection result = %+v", result)
			}
		})
	}

	for _, test := range []struct {
		name    string
		options testmedia.TIFFOptions
	}{
		{name: "classic odd-payload multipage", options: testmedia.TIFFOptions{
			LittleEndian: true, Width: 3, Height: 3, SamplesPerPixel: 1, BitsPerSample: 8, Orientation: 1, Pages: 2,
		}},
		{name: "BigTIFF multipage", options: testmedia.TIFFOptions{
			BigTIFF: true, Width: 3, Height: 3, SamplesPerPixel: 1, BitsPerSample: 8, Orientation: 1, Pages: 2,
		}},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			fixture, fixtureErr := testmedia.TIFF(test.options)
			if fixtureErr != nil {
				t.Fatalf("testmedia.TIFF(multipage) error = %v", fixtureErr)
			}
			digest := sha256.Sum256(fixture)
			inspector, inspectorErr := NewVIPSInspector(InspectionOptions{
				VIPSCommand: vipsCommand, VIPSHeaderCommand: vipsHeaderCommand, MaximumBytes: 1 << 20,
			})
			if inspectorErr != nil {
				t.Fatalf("NewVIPSInspector() error = %v", inspectorErr)
			}
			_, inspectErr := inspector.Inspect(context.Background(), InspectionSource{
				Reader: bytes.NewReader(fixture), Bytes: int64(len(fixture)), SHA256: hex.EncodeToString(digest[:]), Format: imageformat.FormatTIFF,
			})
			code, _, retryable := ClassifyInspectionError(inspectErr)
			if code != "media.multiframe_unsupported" || retryable {
				t.Fatalf("Inspect(multipage TIFF) error = %v code=%q retryable=%t", inspectErr, code, retryable)
			}
		})
	}
}

func TestVIPSInspectorStagesClosedFormatWithSyntheticSuffix(t *testing.T) {
	t.Parallel()

	fixture, err := testmedia.InspectionJPEG()
	if err != nil {
		t.Fatalf("InspectionJPEG() error = %v", err)
	}
	digest := sha256.Sum256(fixture)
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
			runner := &fakeInspectionRunner{fields: inspectionFieldFixture()}
			inspector, newErr := newVIPSInspector(InspectionOptions{
				VIPSCommand: "test-vips", VIPSHeaderCommand: "test-vipsheader", RawCaptureMetadataCommand: "test-libraw",
				MaximumBytes: 1 << 20, MaximumPixels: 1_000_000, MaximumDimension: 1_000,
				TemporaryRoot: root,
			}, runner)
			if newErr != nil {
				t.Fatalf("newVIPSInspector() error = %v", newErr)
			}
			_, inspectErr := inspector.Inspect(context.Background(), InspectionSource{
				Reader: bytes.NewReader(fixture), Bytes: int64(len(fixture)), SHA256: hex.EncodeToString(digest[:]),
				Format: test.format,
			})
			if inspectErr != nil {
				t.Fatalf("Inspect() error = %v", inspectErr)
			}

			var loadSpec string
			for _, call := range runner.commands {
				for _, argument := range call.args {
					if strings.Contains(argument, "source.") && !strings.Contains(argument, test.wantSuffix) {
						t.Fatalf("command %q used an unexpected staged source %q", call.command, argument)
					}
				}
				if call.command == "test-vips" && len(call.args) == 2 && call.args[0] == "avg" {
					loadSpec = call.args[1]
				}
			}
			if !strings.Contains(loadSpec, test.wantSuffix) || strings.Contains(loadSpec, "..") {
				t.Fatalf("strict decode load spec = %q", loadSpec)
			}
			if strings.Contains(loadSpec, "bitdepth=16") != test.wantBitdepth {
				t.Fatalf("strict decode load spec = %q, want bitdepth=%t", loadSpec, test.wantBitdepth)
			}
			if strings.Count(loadSpec, "[") != 1 || strings.Count(loadSpec, "]") != 1 {
				t.Fatalf("strict decode load spec contains duplicate option blocks: %q", loadSpec)
			}
			entries, readErr := os.ReadDir(root)
			if readErr != nil || len(entries) != 0 {
				t.Fatalf("inspection temporary root entries = %v, %v", entries, readErr)
			}
		})
	}
}

func TestVIPSInspectorRejectsMultiPageTIFFBeforeDecode(t *testing.T) {
	t.Parallel()

	fixture, err := testmedia.TIFF(testmedia.TIFFOptions{
		LittleEndian: true, Width: 4, Height: 3, SamplesPerPixel: 1, BitsPerSample: 8,
		Orientation: 1, Pages: 2,
	})
	if err != nil {
		t.Fatalf("testmedia.TIFF() error = %v", err)
	}
	digest := sha256.Sum256(fixture)
	fields := inspectionFieldFixture()
	fields["n-pages"] = "2"
	runner := &fakeInspectionRunner{fields: fields}
	inspector, err := newVIPSInspector(InspectionOptions{MaximumBytes: 1 << 20}, runner)
	if err != nil {
		t.Fatalf("newVIPSInspector() error = %v", err)
	}
	_, err = inspector.Inspect(context.Background(), InspectionSource{
		Reader: bytes.NewReader(fixture), Bytes: int64(len(fixture)), SHA256: hex.EncodeToString(digest[:]),
		Format: imageformat.FormatTIFF,
	})
	code, message, retryable := ClassifyInspectionError(err)
	if code != "media.multiframe_unsupported" || message != "multi-frame media is not supported yet" || retryable || runner.decoded {
		t.Fatalf("Inspect() error=%v code=%q message=%q retryable=%t decoded=%t", err, code, message, retryable, runner.decoded)
	}
	var staged string
	for _, call := range runner.commands {
		for _, argument := range call.args {
			if strings.Contains(argument, "source.") {
				staged = argument
			}
		}
	}
	if !strings.Contains(staged, "source.tif") {
		t.Fatalf("TIFF header inspection did not use the closed synthetic suffix: %q", staged)
	}
}

func TestVIPSInspectorRejectsUnknownFormatBeforeNativeCommands(t *testing.T) {
	t.Parallel()

	fixture := []byte("image")
	digest := sha256.Sum256(fixture)
	runner := &fakeInspectionRunner{fields: inspectionFieldFixture()}
	inspector, err := newVIPSInspector(InspectionOptions{MaximumBytes: 1024}, runner)
	if err != nil {
		t.Fatalf("newVIPSInspector() error = %v", err)
	}
	_, err = inspector.Inspect(context.Background(), InspectionSource{
		Reader: bytes.NewReader(fixture), Bytes: int64(len(fixture)), SHA256: hex.EncodeToString(digest[:]),
		Format: imageformat.Format(255),
	})
	code, message, retryable := ClassifyInspectionError(err)
	if code != "media.source_facts" || message != "media source facts are invalid" || retryable || runner.calls != 0 {
		t.Fatalf("error = %v code=%q message=%q retryable=%v calls=%d", err, code, message, retryable, runner.calls)
	}
}

func TestVIPSInspectorSanitizesNativeOutputAndCleansUp(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	fixture := []byte("image")
	digest := sha256.Sum256(fixture)
	inspector, err := newVIPSInspector(InspectionOptions{RawCaptureMetadataCommand: "test-libraw", MaximumBytes: 1024, TemporaryRoot: root}, commandRunnerFunc(
		func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return []byte("/private/camera/very-secret.nef: decoder failure"), errors.New("exit status 1")
		},
	))
	if err != nil {
		t.Fatalf("newVIPSInspector() error = %v", err)
	}
	_, err = inspector.Inspect(context.Background(), InspectionSource{
		Reader: bytes.NewReader(fixture), Bytes: int64(len(fixture)), SHA256: hex.EncodeToString(digest[:]),
		Format: imageformat.FormatNEF,
	})
	code, message, retryable := ClassifyInspectionError(err)
	if code != "media.metadata_failed" || message != "media header inspection failed" || !retryable ||
		strings.Contains(message, "secret") || strings.Contains(message, "private") {
		t.Fatalf("error = %v code=%q message=%q retryable=%v", err, code, message, retryable)
	}
	entries, readErr := os.ReadDir(root)
	if readErr != nil || len(entries) != 0 {
		t.Fatalf("inspection temporary root entries = %v, %v", entries, readErr)
	}
}

type fakeInspectionRunner struct {
	fields                  map[string]string
	headerOutput            []byte
	headerError             error
	decodeError             error
	commands                []inspectionCommand
	decoded                 bool
	rawHeaderTimestampsNull bool
	headerCalls             int
	calls                   int
}

type inspectionCommand struct {
	command string
	args    []string
}

func (runner *fakeInspectionRunner) Run(ctx context.Context, command string, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	runner.calls++
	runner.commands = append(runner.commands, inspectionCommand{command: command, args: append([]string(nil), args...)})
	if command == "test-libraw" {
		return rawCaptureTestJSON("absent", "", "absent", "", "absent", ""), nil
	}
	if command == "test-vips" || (command == "vips" && len(args) > 0 && args[0] == "avg") {
		if len(args) != 2 || args[0] != "avg" || !strings.Contains(args[1], "fail-on=error") {
			return nil, errors.New("unexpected strict decode command")
		}
		runner.decoded = true
		if runner.decodeError != nil {
			return []byte("private decoder output"), runner.decodeError
		}
		return []byte("42\n"), nil
	}
	if len(args) != 4 || args[0] != "--inspection-json-v1" || (args[1] != "raster" && args[1] != "raw") {
		return nil, errors.New("unexpected header command")
	}
	runner.headerCalls++
	if runner.headerOutput != nil {
		return runner.headerOutput, runner.headerError
	}
	fields := make(map[string]string, len(runner.fields))
	for field, value := range runner.fields {
		fields[field] = value
	}
	if args[1] == "raw" {
		delete(fields, fieldDateTimeOriginal)
		delete(fields, fieldOffsetTimeOriginal)
		delete(fields, fieldSubSecTimeOriginal)
		runner.rawHeaderTimestampsNull = true
	}
	return inspectionHeaderJSON(fields), runner.headerError
}

type commandRunnerFunc func(context.Context, string, ...string) ([]byte, error)

func (function commandRunnerFunc) Run(ctx context.Context, command string, args ...string) ([]byte, error) {
	return function(ctx, command, args...)
}

func inspectionFieldFixture() map[string]string {
	return map[string]string{
		"width":                 "24",
		"height":                "16",
		"bands":                 "3",
		"interpretation":        "((VipsInterpretation) VIPS_INTERPRETATION_sRGB)",
		"orientation":           "6",
		fieldDateTimeOriginal:   "2026:08:04 12:34:56 (2026:08:04 12:34:56)",
		fieldOffsetTimeOriginal: "+02:00 (+02:00)",
		fieldSubSecTimeOriginal: "125 (125)",
	}
}

func closeFloat(first, second float64) bool {
	return math.Abs(first-second) < 1e-9
}
