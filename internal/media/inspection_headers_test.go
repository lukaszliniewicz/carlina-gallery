package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testmedia"
)

func inspectionHeaderJSON(values map[string]string) []byte {
	fields := make(map[string]any, len(inspectionHeaderFieldNames()))
	for _, name := range inspectionHeaderFieldNames() {
		if value, present := values[name]; present {
			fields[name] = value
		} else {
			fields[name] = nil
		}
	}
	output, _ := json.Marshal(map[string]any{"contract": vipsInspectionHeaderContract, "fields": fields,
		"blocks": map[string]any{"exif": nil, "xmp": nil, "iptc": nil}})
	return append(output, '\n')
}

func TestInspectionHeaderBoundaryAgainstConfiguredCommands(t *testing.T) {
	command := os.Getenv("CARLINA_TEST_VIPSHEADER_COMMAND")
	if command == "" {
		t.Skip("CARLINA_TEST_VIPSHEADER_COMMAND is not set")
	}
	fixture, err := testmedia.InspectionJPEG()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	path := filepath.Join(root, "source.jpg")
	if err := os.WriteFile(path, fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	maximumBytes := strconv.Itoa(len(fixture))
	for _, mode := range []string{"raster", "raw"} {
		output, err := exec.Command(command, "--inspection-json-v1", mode, maximumBytes, path).Output()
		if err != nil {
			t.Fatalf("%s mode: %v", mode, err)
		}
		fields, _, err := parseVIPSInspectionHeaderJSON(output)
		if err != nil || fields["width"] != "24" || fields["interpretation"] == "" {
			t.Fatalf("%s header contract: %v", mode, err)
		}
		for _, name := range []string{fieldDateTimeOriginal, fieldOffsetTimeOriginal, fieldSubSecTimeOriginal} {
			_, present := fields[name]
			if present != (mode == "raster") {
				t.Fatalf("%s capture field presence: %s", mode, name)
			}
		}
	}
	link := filepath.Join(root, "link.jpg")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		args []string
	}{
		{"input exceeds bound", []string{"--inspection-json-v1", "raster", strconv.Itoa(len(fixture) - 1), path}},
		{"zero bound", []string{"--inspection-json-v1", "raster", "0", path}},
		{"overflow", []string{"--inspection-json-v1", "raster", "18446744073709551616", path}},
		{"unknown mode", []string{"--inspection-json-v1", "other", maximumBytes, path}},
		{"relative path", []string{"--inspection-json-v1", "raster", maximumBytes, "source.jpg"}},
		{"symlink", []string{"--inspection-json-v1", "raster", maximumBytes, link}},
		{"extra argument", []string{"--inspection-json-v1", "raster", maximumBytes, path, "extra"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			child := exec.Command(command, test.args...)
			var output, diagnostic bytes.Buffer
			child.Stdout, child.Stderr = &output, &diagnostic
			if err := child.Run(); err == nil || output.Len() != 0 || diagnostic.String() != "media header inspection failed\n" {
				t.Fatalf("invalid invocation: error = %v stdout bytes = %d", err, output.Len())
			}
		})
	}
}

func TestParseVIPSInspectionHeaderJSONDistinguishesNullAndEmpty(t *testing.T) {
	values := inspectionFieldFixture()
	delete(values, fieldOffsetTimeOriginal)
	values[fieldRawLens] = ""

	fields, _, err := parseVIPSInspectionHeaderJSON(inspectionHeaderJSON(values))
	if err != nil {
		t.Fatal(err)
	}
	if _, present := fields[fieldOffsetTimeOriginal]; present {
		t.Fatal("null optional field was reported as present")
	}
	if value, present := fields[fieldRawLens]; !present || value != "" {
		t.Fatalf("empty field = %q present = %t", value, present)
	}
}

func TestVIPSInspectorAllowsAbsentOptionalHeaderFields(t *testing.T) {
	values := map[string]string{"width": "24", "height": "16", "bands": "3", "interpretation": "srgb"}
	runner := &fakeInspectionRunner{fields: values}
	inspector, err := newVIPSInspector(InspectionOptions{
		VIPSCommand: "test-vips", VIPSHeaderCommand: "test-vipsheader", MaximumBytes: 1024,
	}, runner)
	if err != nil {
		t.Fatal(err)
	}
	source := []byte("image")
	digest := sha256.Sum256(source)
	result, err := inspector.Inspect(context.Background(), InspectionSource{
		Reader: bytes.NewReader(source), Bytes: int64(len(source)), SHA256: hex.EncodeToString(digest[:]), Format: imageformat.FormatJPEG,
	})
	if err != nil || result.Orientation != 1 || result.CapturedLocal != nil || result.Details.Location != nil {
		t.Fatalf("result = %+v error = %v", result, err)
	}
}

func TestParseVIPSInspectionHeaderJSONRejectsMalformedClosedPayload(t *testing.T) {
	valid := string(inspectionHeaderJSON(inspectionFieldFixture()))
	invalidUTF8 := append([]byte(valid), 0xff)
	invalidInputs := map[string][]byte{
		"empty":              nil,
		"oversized":          bytes.Repeat([]byte(" "), maximumInspectionHeaderOutput+1),
		"invalid UTF-8":      invalidUTF8,
		"root is not object": []byte("null"),
		"wrong contract":     []byte(strings.Replace(valid, vipsInspectionHeaderContract, "unknown-contract", 1)),
		"duplicate root":     []byte(strings.Replace(valid, `{"blocks":`, `{"contract":"libvips-inspection-header-v2","blocks":`, 1)),
		"unknown root":       []byte(strings.Replace(valid, `{"blocks":`, `{"unexpected":true,"blocks":`, 1)),
		"null contract":      []byte(strings.Replace(valid, `"contract":"libvips-inspection-header-v2"`, `"contract":null`, 1)),
		"null fields":        []byte(`{"contract":"libvips-inspection-header-v2","fields":null}`),
		"missing field":      []byte(strings.Replace(valid, `,"width":"24"`, "", 1)),
		"unknown field":      []byte(strings.Replace(valid, `"fields":{`, `"fields":{"unexpected":"x",`, 1)),
		"duplicate field":    []byte(strings.Replace(valid, `"width":"24"`, `"width":"24","width":"24"`, 1)),
		"wrong field type":   []byte(strings.Replace(valid, `"width":"24"`, `"width":24`, 1)),
		"unknown block":      []byte(strings.Replace(valid, `"exif":null`, `"exif":null,"other":null`, 1)),
		"block of text":      []byte(strings.Replace(valid, `"exif":null`, `"exif":"%"`, 1)),
		"trailing data":      []byte(valid + `{}`),
		"truncated object":   []byte(valid[:len(valid)-4]),
	}
	for name, input := range invalidInputs {
		t.Run(name, func(t *testing.T) {
			if _, _, err := parseVIPSInspectionHeaderJSON(input); err == nil {
				t.Fatal("malformed header payload accepted")
			}
		})
	}
}

func TestVIPSInspectorRejectsShapeLimitsBeforeStrictDecode(t *testing.T) {
	for _, test := range []struct {
		name, field, value, wantCode string
	}{
		{name: "dimensions", field: "width", value: "1001", wantCode: "media.dimensions_exceeded"},
		{name: "bands", field: "bands", value: "9", wantCode: "media.bands_exceeded"},
		{name: "pages", field: "n-pages", value: "2", wantCode: "media.multiframe_unsupported"},
	} {
		t.Run(test.name, func(t *testing.T) {
			values := inspectionFieldFixture()
			values[test.field] = test.value
			runner := &fakeInspectionRunner{fields: values}
			inspector, err := newVIPSInspector(InspectionOptions{
				VIPSCommand: "test-vips", VIPSHeaderCommand: "test-vipsheader", MaximumBytes: 1024,
				MaximumPixels: 1_000_000, MaximumDimension: 1000, MaximumBands: 8,
			}, runner)
			if err != nil {
				t.Fatal(err)
			}
			source := []byte("image")
			digest := sha256.Sum256(source)
			_, err = inspector.Inspect(context.Background(), InspectionSource{
				Reader: bytes.NewReader(source), Bytes: int64(len(source)), SHA256: hex.EncodeToString(digest[:]), Format: imageformat.FormatJPEG,
			})
			code, _, _ := ClassifyInspectionError(err)
			if code != test.wantCode || runner.headerCalls != 1 || runner.decoded {
				t.Fatalf("error = %v code = %q header calls = %d decoded = %t", err, code, runner.headerCalls, runner.decoded)
			}
		})
	}
}

func TestVIPSInspectorPreservesStrictDecodeFailure(t *testing.T) {
	values := inspectionFieldFixture()
	runner := &fakeInspectionRunner{fields: values, decodeError: errors.New("private decoder output")}
	inspector, err := newVIPSInspector(InspectionOptions{
		VIPSCommand: "test-vips", VIPSHeaderCommand: "test-vipsheader", MaximumBytes: 1024,
	}, runner)
	if err != nil {
		t.Fatal(err)
	}
	source := []byte("image")
	digest := sha256.Sum256(source)
	_, err = inspector.Inspect(context.Background(), InspectionSource{
		Reader: bytes.NewReader(source), Bytes: int64(len(source)), SHA256: hex.EncodeToString(digest[:]), Format: imageformat.FormatJPEG,
	})
	code, message, retryable := ClassifyInspectionError(err)
	if code != "media.decode_failed" || message != "media could not be decoded completely" || retryable || !runner.decoded {
		t.Fatalf("error = %v code = %q message = %q retryable = %t decoded = %t", err, code, message, retryable, runner.decoded)
	}
}

func TestVIPSInspectorMalformedBatchFailureIsSanitizedAndCleansUp(t *testing.T) {
	root := t.TempDir()
	source := []byte("image")
	digest := sha256.Sum256(source)
	runner := &fakeInspectionRunner{headerOutput: []byte("/private/camera/secret.nef invalid JSON")}
	inspector, err := newVIPSInspector(InspectionOptions{
		VIPSCommand: "test-vips", VIPSHeaderCommand: "test-vipsheader", MaximumBytes: 1024, TemporaryRoot: root,
	}, runner)
	if err != nil {
		t.Fatal(err)
	}
	_, err = inspector.Inspect(context.Background(), InspectionSource{
		Reader: bytes.NewReader(source), Bytes: int64(len(source)), SHA256: hex.EncodeToString(digest[:]), Format: imageformat.FormatJPEG,
	})
	code, message, retryable := ClassifyInspectionError(err)
	if code != "media.metadata_failed" || message != "media header inspection failed" || !retryable ||
		strings.Contains(message, "private") || strings.Contains(message, "secret") || runner.decoded {
		t.Fatalf("error = %v code = %q message = %q retryable = %t decoded = %t", err, code, message, retryable, runner.decoded)
	}
	entries, readErr := os.ReadDir(root)
	if readErr != nil || len(entries) != 0 {
		t.Fatalf("inspection temporary root entries = %v, %v", entries, readErr)
	}
}

func TestVIPSInspectorHeaderCancellationPropagatesAndCleansUp(t *testing.T) {
	root := t.TempDir()
	source := []byte("image")
	digest := sha256.Sum256(source)
	base := &fakeInspectionRunner{fields: inspectionFieldFixture()}
	ctx, cancel := context.WithCancel(context.Background())
	runner := commandRunnerFunc(func(ctx context.Context, command string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "--inspection-json-v1" {
			cancel()
			return []byte("private header output"), errors.New("private command failure")
		}
		return base.Run(ctx, command, args...)
	})
	inspector, err := newVIPSInspector(InspectionOptions{
		VIPSCommand: "test-vips", VIPSHeaderCommand: "test-vipsheader", MaximumBytes: 1024, TemporaryRoot: root,
	}, runner)
	if err != nil {
		t.Fatal(err)
	}
	_, err = inspector.Inspect(ctx, InspectionSource{
		Reader: bytes.NewReader(source), Bytes: int64(len(source)), SHA256: hex.EncodeToString(digest[:]), Format: imageformat.FormatJPEG,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("inspection cancellation = %v", err)
	}
	entries, readErr := os.ReadDir(root)
	if readErr != nil || len(entries) != 0 {
		t.Fatalf("inspection temporary root entries = %v, %v", entries, readErr)
	}
}
