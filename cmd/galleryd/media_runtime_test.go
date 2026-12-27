package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
)

func TestNormalizeMediaRuntimeValidationRequiresExactReleaseFacts(t *testing.T) {
	t.Parallel()
	report := media.DoctorReport{
		Status: "ok", Suite: media.DoctorSuiteRelease,
		Tool:         media.ToolProbe{Command: "/private/carlina-vips", Message: "secret timing"},
		LibRaw:       media.LibRawProbe{CaptureMetadataContract: media.RawCaptureMetadataContract, Status: "ok", ZLIB: true, JPEG: true, DNGSDK: false, RAWEnabled: true, DCRawLoadRegistered: true, CompressedDNGSupported: false, RawDecodeQualified: false, Message: "private raw detail"},
		ColorProfile: &media.ColorProfileProbe{Status: "ok", Source: "/private/profile.icc", Message: "private profile detail"},
		Codecs: []media.CodecProbe{
			{Name: "webp", Status: "ok", Message: "private webp detail"},
			{Name: "jpeg-xl", Status: "ok"},
			{Name: "jpeg", Status: "ok"},
			{Name: "avif", Status: "ok", SHA256: strings.Repeat("a", 64)},
		},
	}
	input := normalizeMediaRuntimeValidation("00000000-0000-4000-8000-000000000001", report, strings.Repeat("d", 64))
	if input.Status != "ok" || !input.Facts.ReleaseSuiteSuccess || !input.Facts.RAWQualified {
		t.Fatalf("normalized input = %+v, want successful closed facts", input)
	}
	if input.ExpectedMediaStackIdentity != runtimecontract.MediaStackIdentity {
		t.Fatalf("stack identity = %q, want fixed runtime contract identity", input.ExpectedMediaStackIdentity)
	}
	encoded, err := json.Marshal(projectMediaRuntimeValidation(mediaruntime.Validation{
		ValidationID: 7, ProfileID: input.ProfileID, Status: input.Status,
		ValidationContract: mediaruntime.ValidationContract, Facts: input.Facts,
		ArtifactDigest: input.ArtifactDigest, ProfileDigest: strings.Repeat("b", 64), MediaStackIdentity: "/private/stack", CapabilityDigest: strings.Repeat("c", 64),
	}))
	if err != nil {
		t.Fatal(err)
	}
	output := string(encoded)
	for _, forbidden := range []string{strings.Repeat("d", 64), "artifact_digest", "private", "sha256", "profile_digest", "capability_digest", "media_stack_identity", "message", "timing", "/private"} {
		if strings.Contains(output, forbidden) {
			t.Fatalf("validation projection leaked %q: %s", forbidden, output)
		}
	}
}

func TestNormalizeMediaRuntimeValidationRejectsWrongOrIncompleteReport(t *testing.T) {
	t.Parallel()
	base := media.DoctorReport{
		Status: "ok", Suite: media.DoctorSuiteQuick,
		Codecs: []media.CodecProbe{{Name: "jpeg", Status: "ok"}},
	}
	input := normalizeMediaRuntimeValidation("00000000-0000-4000-8000-000000000001", base, strings.Repeat("d", 64))
	if input.Status != "error" {
		t.Fatalf("wrong suite status = %q, want error", input.Status)
	}
	if input.Facts.ReleaseSuiteSuccess || input.Facts.JPEGQualified {
		t.Fatalf("wrong suite facts = %+v, want closed error facts", input.Facts)
	}

	incomplete := media.DoctorReport{Status: "ok", Suite: media.DoctorSuiteRelease,
		ColorProfile: &media.ColorProfileProbe{Status: "ok"},
		LibRaw:       media.LibRawProbe{CaptureMetadataContract: media.RawCaptureMetadataContract, Status: "ok", RAWEnabled: true, DCRawLoadRegistered: true, CompressedDNGSupported: true},
		Codecs: []media.CodecProbe{
			{Name: "jpeg", Status: "ok"}, {Name: "webp", Status: "ok"},
			{Name: "avif", Status: "ok"}, // jpeg-xl is intentionally missing.
		},
	}
	input = normalizeMediaRuntimeValidation("00000000-0000-4000-8000-000000000001", incomplete, strings.Repeat("d", 64))
	if input.Status != "error" {
		t.Fatalf("incomplete release status = %q, want error", input.Status)
	}

	completeCodecs := []media.CodecProbe{
		{Name: "jpeg", Status: "ok"}, {Name: "webp", Status: "ok"},
		{Name: "avif", Status: "ok"}, {Name: "jpeg-xl", Status: "ok"},
	}
	for name, raw := range map[string]media.LibRawProbe{
		"missing capture contract": {Status: "ok", RAWEnabled: true, DCRawLoadRegistered: true},
		"wrong capture contract":   {Status: "ok", RAWEnabled: true, DCRawLoadRegistered: true, CaptureMetadataContract: "unknown"},
		"missing loader":           {Status: "ok", RAWEnabled: true, DCRawLoadRegistered: false, DNGSDK: false},
		"unhealthy helper":         {Status: "error", RAWEnabled: true, DCRawLoadRegistered: true, DNGSDK: false},
	} {
		report := media.DoctorReport{Status: "ok", Suite: media.DoctorSuiteRelease, LibRaw: raw,
			ColorProfile: &media.ColorProfileProbe{Status: "ok"}, Codecs: completeCodecs}
		input = normalizeMediaRuntimeValidation("00000000-0000-4000-8000-000000000001", report, strings.Repeat("d", 64))
		if input.Status != "error" || input.Facts.RAWQualified {
			t.Fatalf("%s normalized input = %+v, want RAW release fact failure", name, input)
		}
	}
}

func TestMediaRuntimeValidationFailureIsNonZeroAfterPersistedSafeResult(t *testing.T) {
	t.Parallel()
	if err := mediaRuntimeValidationOperationError("error", nil); !errors.Is(err, errMediaRuntimeValidationFailed) {
		t.Fatalf("persisted error operation = %v, want validation failure", err)
	}
	if err := mediaRuntimeValidationOperationError("ok", nil); err != nil {
		t.Fatalf("successful operation = %v", err)
	}
}

func TestExactReleaseCodecSetRejectsDuplicatesAndExtras(t *testing.T) {
	t.Parallel()
	valid := []media.CodecProbe{{Name: "jpeg", Status: "ok"}, {Name: "webp", Status: "ok"}, {Name: "avif", Status: "ok"}, {Name: "jpeg-xl", Status: "ok"}}
	if !exactReleaseCodecSet(valid) {
		t.Fatal("exact release codec set rejected a complete set")
	}
	for _, candidate := range [][]media.CodecProbe{
		{{Name: "jpeg", Status: "ok"}, {Name: "jpeg", Status: "ok"}, {Name: "avif", Status: "ok"}, {Name: "jpeg-xl", Status: "ok"}},
		{{Name: "jpeg", Status: "ok"}, {Name: "webp", Status: "ok"}, {Name: "avif", Status: "ok"}, {Name: "png", Status: "ok"}},
		{{Name: "jpeg", Status: "ok"}, {Name: "webp", Status: "ok"}, {Name: "avif", Status: "error"}, {Name: "jpeg-xl", Status: "ok"}},
	} {
		if exactReleaseCodecSet(candidate) {
			t.Fatalf("invalid codec set accepted: %+v", candidate)
		}
	}
}

func TestValidateMediaRuntimeLimitsBoundsTypedBytes(t *testing.T) {
	t.Parallel()
	valid := mediaruntime.Limits{
		MaximumInspectionSourceBytes: mediaruntime.DefaultMaximumInspectionSourceBytes,
		MaximumSourcePixels:          mediaruntime.DefaultMaximumSourcePixels,
		MaximumSourceDimension:       mediaruntime.DefaultMaximumSourceDimension,
		MaximumDerivativeBytes:       mediaruntime.DefaultMaximumDerivativeBytes,
		MaximumDecodeBytes:           mediaruntime.DefaultMaximumDecodeBytes,
		MaximumActiveMediaJobs:       mediaruntime.DefaultMaximumActiveMediaJobs,
		MaximumNativeThreadsPerJob:   mediaruntime.DefaultMaximumNativeThreadsPerJob,
	}
	if err := validateMediaRuntimeLimits(valid); err != nil {
		t.Fatalf("default limits rejected: %v", err)
	}
	invalid := valid
	invalid.MaximumInspectionSourceBytes = 0
	if err := validateMediaRuntimeLimits(invalid); err == nil {
		t.Fatal("zero inspection source bytes accepted")
	}
	invalid = valid
	invalid.MaximumDecodeBytes = 512 << 20
	if err := validateMediaRuntimeLimits(invalid); err == nil {
		t.Fatal("decode reservation violation accepted")
	}
	invalid = valid
	invalid.MaximumDerivativeBytes = 2<<30 + 1
	if err := validateMediaRuntimeLimits(invalid); err == nil {
		t.Fatal("oversized derivative bytes accepted")
	}
}

func TestRunMediaRuntimeDispatchRejectsInvalidArgumentsBeforeConfiguration(t *testing.T) {
	t.Parallel()
	tests := []struct {
		args []string
		want string
	}{
		{nil, "requires a target"},
		{[]string{"unknown"}, "unsupported media-runtime target"},
		{[]string{"stage"}, "administrator UUID"},
		{[]string{"validate", "--actor-user-id", "00000000-0000-4000-8000-000000000001"}, "profile UUID"},
		{[]string{"activate", "--actor-user-id", "00000000-0000-4000-8000-000000000001", "--profile-id", "00000000-0000-4000-8000-000000000002"}, "validation-id"},
		{[]string{"status", "--timeout", "0s"}, "between 1s"},
	}
	for _, test := range tests {
		if err := runMediaRuntime(test.args, nil, nil); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("runMediaRuntime(%q) = %v, want error containing %q", test.args, err, test.want)
		}
	}
}

func TestRunArgsDispatchesMediaRuntime(t *testing.T) {
	t.Parallel()
	err := runArgs([]string{"media-runtime"}, buildinfo.New("test", "none", "unknown"), &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "media-runtime requires a target") {
		t.Fatalf("runArgs(media-runtime) = %v, want media-runtime dispatcher error", err)
	}
}
