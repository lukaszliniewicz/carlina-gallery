package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

func rawCaptureTestJSON(dateState, date, offsetState, offset, subsecondState, subsecond string) []byte {
	entry := func(state, value string) map[string]string {
		result := map[string]string{"state": state}
		if state == "present" {
			result["value"] = value
		}
		return result
	}
	output, _ := json.Marshal(map[string]any{"contract": RawCaptureMetadataContract, "fields": map[string]any{
		"datetime_original": entry(dateState, date), "offset_original": entry(offsetState, offset), "subsecond_original": entry(subsecondState, subsecond),
	}})
	return output
}

func TestRawCaptureMetadataNormalizedOriginalTags(t *testing.T) {
	for _, test := range []struct {
		name, dateState, date, offsetState, offset, subsecState, subsec, clock, wantOffset, warning string
	}{
		{name: "resolved", dateState: "present", date: "2026:08:04 12:34:56", offsetState: "present", offset: "+02:00", subsecState: "present", subsec: "123456789123", clock: "2026-08-04T12:34:56.123456789", wantOffset: "120"},
		{name: "no offset", dateState: "present", date: "2026:08:04 12:34:56", offsetState: "absent", subsecState: "absent", clock: "2026-08-04T12:34:56"},
		{name: "no original", dateState: "absent", offsetState: "present", offset: "+02:00", subsecState: "present", subsec: "123"},
		{name: "sentinel", dateState: "present", date: "0000:00:00 00:00:00", offsetState: "absent", subsecState: "absent", warning: "capture_datetime_invalid"},
		{name: "invalid date", dateState: "invalid", offsetState: "absent", subsecState: "absent", warning: "capture_datetime_invalid"},
		{name: "ambiguous date", dateState: "ambiguous", offsetState: "absent", subsecState: "absent", warning: "capture_datetime_invalid"},
		{name: "invalid offset", dateState: "present", date: "2026:08:04 12:34:56", offsetState: "invalid", subsecState: "absent", warning: "capture_offset_invalid", clock: "2026-08-04T12:34:56"},
		{name: "ambiguous offset", dateState: "present", date: "2026:08:04 12:34:56", offsetState: "ambiguous", subsecState: "absent", warning: "capture_offset_invalid", clock: "2026-08-04T12:34:56"},
		{name: "invalid subsecond", dateState: "present", date: "2026:08:04 12:34:56", offsetState: "absent", subsecState: "invalid", warning: "capture_subsecond_invalid", clock: "2026-08-04T12:34:56"},
		{name: "ambiguous subsecond", dateState: "present", date: "2026:08:04 12:34:56", offsetState: "absent", subsecState: "ambiguous", warning: "capture_subsecond_invalid", clock: "2026-08-04T12:34:56"},
		{name: "date junk", dateState: "present", date: "2026:08:04 12:34:56 (annotation)", offsetState: "absent", subsecState: "absent", warning: "capture_datetime_invalid"},
		{name: "offset junk", dateState: "present", date: "2026:08:04 12:34:56", offsetState: "present", offset: "+02:00 junk", subsecState: "absent", warning: "capture_offset_invalid", clock: "2026-08-04T12:34:56"},
		{name: "subsecond junk", dateState: "present", date: "2026:08:04 12:34:56", offsetState: "absent", subsecState: "present", subsec: "123 junk", warning: "capture_subsecond_invalid", clock: "2026-08-04T12:34:56"},
	} {
		t.Run(test.name, func(t *testing.T) {
			values, err := parseRawCaptureMetadata(rawCaptureTestJSON(test.dateState, test.date, test.offsetState, test.offset, test.subsecState, test.subsec))
			if err != nil {
				t.Fatal(err)
			}
			if clock, offset, warning := readClock(values); clock != test.clock || offset != test.wantOffset || warning != test.warning {
				t.Errorf("clock %q, offset %q, warnings %q", clock, offset, warning)
			}
		})
	}
}

func TestRawCaptureMetadataRejectsMalformedClosedPayload(t *testing.T) {
	valid := string(rawCaptureTestJSON("present", "2026:08:04 12:34:56", "absent", "", "absent", ""))
	for name, input := range map[string]string{
		"empty": "", "oversized": strings.Repeat(" ", maximumRawCaptureOutput+1), "array": "[]", "trailing": valid + "{}", "contract": strings.Replace(valid, RawCaptureMetadataContract, "unknown", 1),
		"duplicate root":   strings.Replace(valid, `"contract":`, `"contract":"libraw-exif-capture-v1","contract":`, 1),
		"unknown root":     strings.Replace(valid, `"contract":`, `"unexpected":true,"contract":`, 1),
		"null root":        strings.Replace(valid, `"fields":{`, `"fields":null,"other":{`, 1),
		"missing field":    strings.Replace(valid, `"offset_original":{"state":"absent"},`, "", 1),
		"unknown field":    strings.Replace(valid, `"offset_original":`, `"timestamp":{},"offset_original":`, 1),
		"duplicate field":  strings.Replace(valid, `"offset_original":`, `"offset_original":{},"offset_original":`, 1),
		"duplicate state":  strings.Replace(valid, `"state":"present"`, `"state":"present","state":"present"`, 1),
		"null value":       strings.Replace(valid, `"value":"2026:08:04 12:34:56"`, `"value":null`, 1),
		"numeric value":    strings.Replace(valid, `"value":"2026:08:04 12:34:56"`, `"value":7`, 1),
		"missing value":    strings.Replace(valid, `,"value":"2026:08:04 12:34:56"`, "", 1),
		"value for absent": strings.Replace(valid, `"state":"absent"`, `"state":"absent","value":"x"`, 1),
		"unknown state":    strings.Replace(valid, `"state":"present"`, `"state":"unknown"`, 1),
		"null state":       strings.Replace(valid, `"state":"present"`, `"state":null`, 1),
		"unknown entry":    strings.Replace(valid, `"state":"present"`, `"state":"present","path":"private"`, 1),
		"control":          strings.Replace(valid, `2026:08:04 12:34:56`, `2026:08:04\n12:34:56`, 1),
		"non ascii":        strings.Replace(valid, `2026:08:04 12:34:56`, `ó`, 1),
		"long value":       strings.Replace(valid, `2026:08:04 12:34:56`, strings.Repeat("x", 65), 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseRawCaptureMetadata([]byte(input)); err == nil {
				t.Fatal("malformed payload accepted")
			}
		})
	}
}

func TestRawInspectorUsesOnlyHelperOriginalTagsAfterStrictDecode(t *testing.T) {
	base := &fakeInspectionRunner{fields: inspectionFieldFixture()}
	helperCalls := 0
	runner := commandRunnerFunc(func(ctx context.Context, command string, args ...string) ([]byte, error) {
		if command != "private-helper" {
			return base.Run(ctx, command, args...)
		}
		if args[0] == "--camera-picture" {
			return nil, nil
		}
		helperCalls++
		if !base.decoded || len(args) != 3 || args[0] != "--capture-metadata" || args[1] != "1024" || !strings.HasSuffix(args[2], "source.nef") || strings.Contains(args[2], "[") {
			t.Fatalf("helper arguments=%v decoded=%v", args, base.decoded)
		}
		return rawCaptureTestJSON("absent", "", "present", "+02:00", "present", "123"), nil
	})
	inspector, err := newVIPSInspector(InspectionOptions{VIPSCommand: "test-vips", VIPSHeaderCommand: "test-header", RawCaptureMetadataCommand: " private-helper ", MaximumBytes: 1024}, runner)
	if err != nil {
		t.Fatal(err)
	}
	result, err := inspector.Inspect(context.Background(), rawInspectionSource(imageformat.FormatNEF))
	if err != nil || result.CapturedLocal != nil || result.CapturedOffsetMinutes != nil || helperCalls != 1 {
		t.Fatalf("result=%+v error=%v calls=%d", result, err, helperCalls)
	}
	if base.headerCalls != 1 || !base.rawHeaderTimestampsNull {
		t.Fatalf("RAW header calls = %d, timestamp fields null = %t", base.headerCalls, base.rawHeaderTimestampsNull)
	}
	if len(base.commands) != 2 || len(base.commands[0].args) != 4 || base.commands[0].args[0] != "--inspection-json-v1" ||
		base.commands[0].args[1] != "raw" || base.commands[0].args[2] != "1024" {
		t.Fatalf("RAW header command = %+v", base.commands)
	}
	if _, err := inspector.Inspect(context.Background(), rawInspectionSource(imageformat.FormatJPEG)); err != nil || helperCalls != 1 {
		t.Fatalf("nonRAW helper calls=%d error=%v", helperCalls, err)
	}
	if len(base.commands) != 4 || base.commands[2].args[1] != "raster" {
		t.Fatalf("raster header command = %+v", base.commands)
	}
	bad := rawInspectionSource(imageformat.FormatNEF)
	bad.SHA256 = strings.Repeat("0", 64)
	if _, err := inspector.Inspect(context.Background(), bad); err == nil || helperCalls != 1 {
		t.Fatalf("integrity error=%v helperCalls=%d", err, helperCalls)
	}
}

func TestRawInspectorRejectsHeaderTimestampValuesBeforeDecode(t *testing.T) {
	fields := inspectionFieldFixture()
	base := &fakeInspectionRunner{fields: fields, headerOutput: inspectionHeaderJSON(fields)}
	helperCalls := 0
	runner := commandRunnerFunc(func(ctx context.Context, command string, args ...string) ([]byte, error) {
		if command == "helper" {
			helperCalls++
			return rawCaptureTestJSON("absent", "", "absent", "", "absent", ""), nil
		}
		return base.Run(ctx, command, args...)
	})
	inspector, err := newVIPSInspector(InspectionOptions{
		VIPSCommand: "test-vips", VIPSHeaderCommand: "test-header", RawCaptureMetadataCommand: "helper", MaximumBytes: 1024,
	}, runner)
	if err != nil {
		t.Fatal(err)
	}
	_, err = inspector.Inspect(context.Background(), rawInspectionSource(imageformat.FormatNEF))
	code, message, retryable := ClassifyInspectionError(err)
	if code != "media.metadata_failed" || message != "media header inspection failed" || !retryable ||
		base.decoded || base.headerCalls != 1 || helperCalls != 0 {
		t.Fatalf("error = %v code = %q retryable = %t decoded = %t header calls = %d helper calls = %d",
			err, code, retryable, base.decoded, base.headerCalls, helperCalls)
	}
}

func rawInspectionSource(format imageformat.Format) InspectionSource {
	data := []byte("private camera bytes")
	digest := sha256.Sum256(data)
	return InspectionSource{Reader: bytes.NewReader(data), Bytes: int64(len(data)), SHA256: hex.EncodeToString(digest[:]), Format: format}
}

func TestRawInspectorCommandFailuresArePrivateAndRetryable(t *testing.T) {
	for _, test := range []struct {
		name   string
		output []byte
		err    error
		code   string
	}{
		{name: "malformed", output: []byte("private source/path output"), code: "media.metadata_failed"},
		{name: "oversized", output: bytes.Repeat([]byte("x"), maximumRawCaptureOutput+1), code: "media.metadata_failed"},
		{name: "failed", output: []byte("private source/path output"), err: errors.New("private source/path failure"), code: "media.metadata_failed"},
		{name: "missing executable", err: &exec.Error{Name: "private/path", Err: exec.ErrNotFound}, code: "media.tool_unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := &fakeInspectionRunner{fields: inspectionFieldFixture()}
			inspector, _ := newVIPSInspector(InspectionOptions{RawCaptureMetadataCommand: "helper"}, commandRunnerFunc(func(ctx context.Context, command string, args ...string) ([]byte, error) {
				if command == "helper" {
					return test.output, test.err
				}
				return base.Run(ctx, command, args...)
			}))
			_, err := inspector.Inspect(context.Background(), rawInspectionSource(imageformat.FormatNEF))
			code, message, retryable := ClassifyInspectionError(err)
			if code != test.code || !retryable || strings.Contains(message, "private") || strings.Contains(message, "path") {
				t.Fatalf("code=%s message=%s retryable=%v", code, message, retryable)
			}
		})
	}
	base := &fakeInspectionRunner{fields: inspectionFieldFixture()}
	inspector, _ := newVIPSInspector(InspectionOptions{}, base)
	_, err := inspector.Inspect(context.Background(), rawInspectionSource(imageformat.FormatNEF))
	code, _, retryable := ClassifyInspectionError(err)
	if code != "media.tool_unavailable" || !retryable || base.calls != 0 {
		t.Fatalf("missing helper error=%v calls=%d", err, base.calls)
	}
	ctx, cancel := context.WithCancel(context.Background())
	inspector, _ = newVIPSInspector(InspectionOptions{RawCaptureMetadataCommand: "helper"}, commandRunnerFunc(func(ctx context.Context, command string, args ...string) ([]byte, error) {
		if command == "helper" {
			cancel()
			return nil, errors.New("private failure")
		}
		return base.Run(ctx, command, args...)
	}))
	if _, err := inspector.Inspect(ctx, rawInspectionSource(imageformat.FormatNEF)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation=%v", err)
	}
}
