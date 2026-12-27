package media

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProbeCodecsPassesRealRoundTripContractWithRunner(t *testing.T) {
	t.Parallel()

	checkedAt := time.Date(2026, 8, 3, 21, 0, 0, 0, time.FixedZone("test", 2*60*60))
	report := probeCodecs(
		context.Background(),
		DoctorOptions{VIPSCommand: "test-vips", LibRawCapabilitiesCommand: "test-libraw-capabilities"},
		fakeVIPSRunner{},
		func() time.Time { return checkedAt },
	)

	if !report.Healthy() {
		t.Fatalf("report = %+v, want healthy", report)
	}
	if report.CheckedAt.Location() != time.UTC || !report.CheckedAt.Equal(checkedAt) {
		t.Fatalf("CheckedAt = %v, want %v in UTC", report.CheckedAt, checkedAt)
	}
	if report.Tool.Command != "test-vips" || report.Tool.Version != expectedVIPSVersion {
		t.Fatalf("Tool = %+v", report.Tool)
	}
	if report.LibRaw.Status != "ok" || report.LibRaw.Version != expectedLibRawVersion ||
		!report.LibRaw.RAWEnabled || !report.LibRaw.DCRawLoadRegistered ||
		!report.LibRaw.CompressedDNGSupported || report.LibRaw.RawDecodeQualified {
		t.Fatalf("LibRaw = %+v", report.LibRaw)
	}
	if report.Suite != DoctorSuiteQuick || report.Corpus != "" || report.ColorProfile != nil {
		t.Fatalf("unexpected quick-suite report metadata: %+v", report)
	}
	if len(report.Codecs) != len(codecProbes) {
		t.Fatalf("len(Codecs) = %d, want %d", len(report.Codecs), len(codecProbes))
	}
	for _, codec := range report.Codecs {
		if codec.Status != "ok" || codec.Width != 16 || codec.Height != 12 {
			t.Errorf("codec = %+v", codec)
		}
		if codec.EncodedBytes == 0 || len(codec.SHA256) != 64 {
			t.Errorf("codec artifact facts = %+v", codec)
		}
	}
}

func TestProbeCodecsReportsOneCodecFailureAndContinues(t *testing.T) {
	t.Parallel()

	report := probeCodecs(
		context.Background(),
		DoctorOptions{LibRawCapabilitiesCommand: "test-libraw-capabilities"},
		fakeVIPSRunner{failExtension: ".jxl"},
		time.Now,
	)

	if report.Healthy() {
		t.Fatalf("report = %+v, want error", report)
	}
	for _, codec := range report.Codecs {
		if codec.Name == "jpeg-xl" {
			if codec.Status != "error" || !strings.Contains(codec.Message, "synthetic encode failure") {
				t.Fatalf("jpeg-xl = %+v", codec)
			}
			continue
		}
		if codec.Status != "ok" {
			t.Errorf("codec = %+v, want continued successful probe", codec)
		}
	}
}

func TestProbeCodecsReportsMissingVIPSWithoutCreatingCodecArtifacts(t *testing.T) {
	t.Parallel()

	report := probeCodecs(
		context.Background(),
		DoctorOptions{},
		missingVIPSRunner{},
		time.Now,
	)

	if report.Healthy() || report.Tool.Status != "error" {
		t.Fatalf("report = %+v, want tool error", report)
	}
	if len(report.Codecs) != len(codecProbes) {
		t.Fatalf("Codecs = %+v", report.Codecs)
	}
	for _, codec := range report.Codecs {
		if codec.Status != "not_run" {
			t.Errorf("codec = %+v, want not_run", codec)
		}
	}
}

func TestProbeCodecsHonorsCancellation(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	report := probeCodecs(ctx, DoctorOptions{}, fakeVIPSRunner{}, time.Now)
	if report.Healthy() || report.Tool.Message != context.Canceled.Error() {
		t.Fatalf("report = %+v, want cancellation", report)
	}
}

func TestProbeCodecsReportsDeadlineExceeded(t *testing.T) {
	t.Parallel()

	report := probeCodecs(
		context.Background(),
		DoctorOptions{Timeout: 100 * time.Millisecond, LibRawCapabilitiesCommand: "test-libraw-capabilities"},
		deadlineVIPSRunner{},
		time.Now,
	)

	if report.Healthy() {
		t.Fatalf("report = %+v, want deadline failure", report)
	}
	if report.Tool.Status != "ok" {
		t.Fatalf("Tool = %+v, want available tool", report.Tool)
	}
	if len(report.Codecs) != len(codecProbes) {
		t.Fatalf("Codecs = %+v", report.Codecs)
	}
	if got := report.Codecs[0].Message; !strings.Contains(got, context.DeadlineExceeded.Error()) {
		t.Fatalf("first codec message = %q, want deadline exceeded", got)
	}
}

func TestValidateSignature(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		codec string
		data  []byte
	}{
		{name: "jxl codestream", codec: "jpeg-xl", data: []byte{0xff, 0x0a}},
		{name: "jxl container", codec: "jpeg-xl", data: signatureFor("jpeg-xl")},
		{name: "avif", codec: "avif", data: signatureFor("avif")},
		{name: "avif compatible brand", codec: "avif", data: []byte{
			0, 0, 0, 24, 'f', 't', 'y', 'p', 'm', 'i', 'f', '1', 0, 0, 0, 0, 'a', 'v', 'i', 'f', 0, 0, 0, 0,
		}},
		{name: "jpeg", codec: "jpeg", data: signatureFor("jpeg")},
		{name: "webp", codec: "webp", data: signatureFor("webp")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if err := validateSignature(test.codec, test.data); err != nil {
				t.Fatalf("validateSignature() error = %v", err)
			}
		})
	}
	if err := validateSignature("jpeg-xl", []byte("not an image")); err == nil {
		t.Fatal("validateSignature() error = nil, want invalid signature")
	}
}

func TestWriteDoctorText(t *testing.T) {
	t.Parallel()

	report := probeCodecs(context.Background(), DoctorOptions{LibRawCapabilitiesCommand: "test-libraw-capabilities"}, fakeVIPSRunner{}, time.Now)
	maximumDelta := 0
	report.Checks = []CorpusProbe{
		{
			Name: "icc/preserve", Codec: "jpeg-xl", Status: "ok",
			Outcome: "accepted_progressive", ProfileEquivalent: true, MaxChannelDelta: &maximumDelta,
		},
	}
	var output strings.Builder
	if err := WriteDoctorText(&output, report); err != nil {
		t.Fatalf("WriteDoctorText() error = %v", err)
	}
	text := output.String()
	for _, expected := range []string{
		"Media doctor: ok", expectedVIPSVersion, "LibRaw: ok", "compressed DNG=true", "jpeg-xl: ok", "avif: ok",
		"accepted_progressive", "ICC equivalent (max channel delta 0)",
	} {
		if !strings.Contains(text, expected) {
			t.Errorf("output %q does not contain %q", text, expected)
		}
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if !strings.Contains(string(encoded), `"libraw":{"status":"ok"`) ||
		strings.Contains(string(encoded), "test-libraw-capabilities") {
		t.Fatalf("JSON report = %s", encoded)
	}
}

func TestBoundedOutputTruncatesWithoutShortWrite(t *testing.T) {
	t.Parallel()

	output := newBoundedOutput(4)
	if count, err := output.Write([]byte("abcdef")); err != nil || count != 6 {
		t.Fatalf("Write() = %d, %v; want 6, nil", count, err)
	}
	if got := string(output.Bytes()); got != "abcd\n[command output truncated]" {
		t.Fatalf("Bytes() = %q", got)
	}
}

func TestIsolatedExecCommandRunnerUsesFixedChildContract(t *testing.T) {
	runner := isolatedExecCommandRunner{}
	if _, err := runner.Run(context.Background(), "/bin/sh", "-c", `test "$PWD" = / && test "$LC_ALL" = C && test "$LANG" = C && test "$PATH" = /usr/bin:/bin`); err != nil {
		t.Fatalf("isolated runner contract error = %v", err)
	}
}

func TestVIPSHeaderHealthyIsolatedRequiresPinnedVersionAndInspectionContract(t *testing.T) {
	good := writeVIPSHeaderProbeScript(t, `case "$1" in
--version) printf 'vips-8.18.5\n' ;;
--inspection-contract) printf 'libvips-inspection-header-v1\n' ;;
--image-facts-contract) printf 'libvips-image-facts-v1\n' ;;
--jpeg-crop-render-contract) printf 'libvips-jpeg-crop-render-v1\n' ;;
*) exit 17 ;;
esac`)
	if !VIPSHeaderHealthyIsolated(context.Background(), good) {
		t.Fatal("pinned vipsheader wrapper contract was rejected")
	}
	for _, test := range []struct {
		name    string
		command string
		ctx     context.Context
	}{
		{name: "missing", command: filepath.Join(t.TempDir(), "carlina-vipsheader"), ctx: context.Background()},
		{name: "broken", command: writeVIPSHeaderProbeScript(t, "exit 1"), ctx: context.Background()},
		{name: "other spelling", command: writeVIPSHeaderProbeScript(t, "printf 'vipsheader 8.18.5\\n'"), ctx: context.Background()},
		{name: "wrong version", command: writeVIPSHeaderProbeScript(t, "printf 'vips-8.18.4\\n'"), ctx: context.Background()},
		{name: "repeated", command: writeVIPSHeaderProbeScript(t, "printf 'vips-8.18.5\\nvips-8.18.5\\n'"), ctx: context.Background()},
		{name: "trailing data", command: writeVIPSHeaderProbeScript(t, "printf 'vips-8.18.5\\nunexpected'"), ctx: context.Background()},
		{name: "double newline", command: writeVIPSHeaderProbeScript(t, "printf 'vips-8.18.5\\n\\n'"), ctx: context.Background()},
		{name: "missing inspection contract", command: writeVIPSHeaderProbeScript(t, `if [ "$1" = --version ]; then printf 'vips-8.18.5\n'; else exit 1; fi`), ctx: context.Background()},
		{name: "wrong inspection contract", command: writeVIPSHeaderProbeScript(t, `if [ "$1" = --version ]; then printf 'vips-8.18.5\n'; else printf 'libvips-inspection-header-v0\n'; fi`), ctx: context.Background()},
		{name: "extra inspection contract data", command: writeVIPSHeaderProbeScript(t, `if [ "$1" = --version ]; then printf 'vips-8.18.5\n'; else printf 'libvips-inspection-header-v1\nextra'; fi`), ctx: context.Background()},
		{name: "missing image facts contract", command: writeVIPSHeaderProbeScript(t, `case "$1" in --version) printf 'vips-8.18.5\n';; --inspection-contract) printf 'libvips-inspection-header-v1\n';; *) exit 1;; esac`), ctx: context.Background()},
		{name: "wrong image facts contract", command: writeVIPSHeaderProbeScript(t, `case "$1" in --version) printf 'vips-8.18.5\n';; --inspection-contract) printf 'libvips-inspection-header-v1\n';; *) printf 'libvips-image-facts-v0\n';; esac`), ctx: context.Background()},
		{name: "extra image facts contract data", command: writeVIPSHeaderProbeScript(t, `case "$1" in --version) printf 'vips-8.18.5\n';; --inspection-contract) printf 'libvips-inspection-header-v1\n';; *) printf 'libvips-image-facts-v1\nextra';; esac`), ctx: context.Background()},
		{name: "missing JPEG render contract", command: writeVIPSHeaderProbeScript(t, `case "$1" in --version) printf 'vips-8.18.5\n';; --inspection-contract) printf 'libvips-inspection-header-v1\n';; --image-facts-contract) printf 'libvips-image-facts-v1\n';; *) exit 1;; esac`), ctx: context.Background()},
		{name: "wrong JPEG render contract", command: writeVIPSHeaderProbeScript(t, `case "$1" in --version) printf 'vips-8.18.5\n';; --inspection-contract) printf 'libvips-inspection-header-v1\n';; --image-facts-contract) printf 'libvips-image-facts-v1\n';; *) printf 'libvips-jpeg-crop-render-v0\n';; esac`), ctx: context.Background()},
		{name: "trailing JPEG render contract data", command: writeVIPSHeaderProbeScript(t, `case "$1" in --version) printf 'vips-8.18.5\n';; --inspection-contract) printf 'libvips-inspection-header-v1\n';; --image-facts-contract) printf 'libvips-image-facts-v1\n';; *) printf 'libvips-jpeg-crop-render-v1\nextra';; esac`), ctx: context.Background()},
		{name: "duplicate JPEG render contract", command: writeVIPSHeaderProbeScript(t, `case "$1" in --version) printf 'vips-8.18.5\n';; --inspection-contract) printf 'libvips-inspection-header-v1\n';; --image-facts-contract) printf 'libvips-image-facts-v1\n';; *) printf 'libvips-jpeg-crop-render-v1\nlibvips-jpeg-crop-render-v1\n';; esac`), ctx: context.Background()},
		{name: "not wrapper", command: writeNamedVIPSHeaderProbeScript(t, "other", "printf 'vips-8.18.5\\n'"), ctx: context.Background()},
	} {
		t.Run(test.name, func(t *testing.T) {
			if VIPSHeaderHealthyIsolated(test.ctx, test.command) {
				t.Fatal("unhealthy vipsheader wrapper was accepted")
			}
		})
	}
	timeout, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	if VIPSHeaderHealthyIsolated(timeout, writeVIPSHeaderProbeScript(t, "exec sleep 1")) {
		t.Fatal("timed-out vipsheader wrapper was accepted")
	}
}

func writeVIPSHeaderProbeScript(t *testing.T, body string) string {
	t.Helper()
	return writeNamedVIPSHeaderProbeScript(t, "carlina-vipsheader", body)
}

func writeNamedVIPSHeaderProbeScript(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLibRawCapabilitiesCommandOnlyDerivesForPrivateWrapper(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		vips       string
		configured string
		want       string
		ok         bool
	}{
		{name: "private wrapper", vips: "/var/tmp/stack/bin/carlina-vips", want: "/var/tmp/stack/bin/carlina-libraw-capabilities", ok: true},
		{name: "wrapper on PATH", vips: "carlina-vips", want: "carlina-libraw-capabilities", ok: true},
		{name: "system vips", vips: "/usr/bin/vips", ok: false},
		{name: "explicit command", vips: "/usr/bin/vips", configured: "/opt/private/caps", want: "/opt/private/caps", ok: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, ok := libRawCapabilitiesCommand(test.vips, test.configured)
			if got != test.want || ok != test.ok {
				t.Fatalf("libRawCapabilitiesCommand(%q, %q) = %q, %t; want %q, %t", test.vips, test.configured, got, ok, test.want, test.ok)
			}
		})
	}
}

func TestParseLibRawCapabilitiesRequiresExactBoundedPayload(t *testing.T) {
	t.Parallel()

	payload, err := parseLibRawCapabilities(validLibRawCapabilitiesJSON())
	if err != nil {
		t.Fatalf("parseLibRawCapabilities() error = %v", err)
	}
	if payload.Version != expectedLibRawVersion || payload.VersionNumber != 140738 || payload.Capabilities != 31 ||
		!payload.ZLIB || !payload.JPEG || !payload.DNGSDK || payload.RAWSPEED || !payload.X3FTOOLS {
		t.Fatalf("payload = %+v", payload)
	}

	for name, input := range map[string][]byte{
		"unknown field":   []byte(`{"version":"0.22.2","version_number":140738,"capabilities":31,"zlib":true,"jpeg":true,"dngsdk":true,"rawspeed":false,"x3ftools":true,"unexpected":true}`),
		"duplicate field": []byte(`{"version":"0.22.2","version":"0.22.2","version_number":140738,"capabilities":31,"zlib":true,"jpeg":true,"dngsdk":true,"rawspeed":false,"x3ftools":true}`),
		"trailing data":   append(validLibRawCapabilitiesJSON()[:len(validLibRawCapabilitiesJSON())-1], []byte(` {}`)...),
		"wrong version":   []byte(`{"version":"0.22.1","version_number":140738,"capabilities":31,"zlib":true,"jpeg":true,"dngsdk":true,"rawspeed":false,"x3ftools":true}`),
		"unsafe version":  []byte(`{"version":"0.22.2/x","version_number":140738,"capabilities":31,"zlib":true,"jpeg":true,"dngsdk":true,"rawspeed":false,"x3ftools":true}`),
		"negative value":  []byte(`{"version":"0.22.2","version_number":-1,"capabilities":31,"zlib":true,"jpeg":true,"dngsdk":true,"rawspeed":false,"x3ftools":true}`),
		"oversized":       []byte("{" + strings.Repeat("x", maxLibRawCapabilitiesOutput) + "}"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := parseLibRawCapabilities(input); err == nil {
				t.Fatalf("parseLibRawCapabilities(%q) error = nil", input)
			}
		})
	}
}

func TestProbeCodecsFailsClosedForRawGates(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		options  DoctorOptions
		runner   fakeVIPSRunner
		want     string
		toolWant bool
	}{
		{
			name:    "missing explicit helper for non-private vips",
			options: DoctorOptions{VIPSCommand: "test-vips"},
			want:    "must be explicit",
		},
		{
			name:    "wrong helper version",
			options: DoctorOptions{VIPSCommand: "test-vips", LibRawCapabilitiesCommand: "test-libraw-capabilities"},
			runner:  fakeVIPSRunner{helperOutput: []byte(`{"version":"0.22.1","version_number":140738,"capabilities":31,"zlib":true,"jpeg":true,"dngsdk":true,"rawspeed":false,"x3ftools":true}`)},
			want:    "helper output is invalid",
		},
		{
			name:    "missing helper executable",
			options: DoctorOptions{LibRawCapabilitiesCommand: "test-libraw-capabilities"},
			runner:  fakeVIPSRunner{helperError: errors.New("/tmp/carlina-media-doctor-secret")},
			want:    "capabilities helper failed",
		},
		{
			name:    "missing RAW config",
			options: DoctorOptions{LibRawCapabilitiesCommand: "test-libraw-capabilities"},
			runner:  fakeVIPSRunner{rawConfig: []byte("RAW load: libraw_r false\n")},
			want:    "not enabled",
		},
		{
			name:    "missing dcrawload",
			options: DoctorOptions{LibRawCapabilitiesCommand: "test-libraw-capabilities"},
			runner:  fakeVIPSRunner{foreignLoaders: []byte("VipsForeignLoadJpeg\n")},
			want:    "not registered",
		},
		{
			name:     "wrong libvips version",
			options:  DoctorOptions{LibRawCapabilitiesCommand: "test-libraw-capabilities"},
			runner:   fakeVIPSRunner{versionOutput: []byte("vips-8.18.4\n")},
			want:     "must be " + expectedVIPSVersion,
			toolWant: true,
		},
		{
			name:    "sanitized config failure",
			options: DoctorOptions{LibRawCapabilitiesCommand: "test-libraw-capabilities"},
			runner:  fakeVIPSRunner{rawConfigError: errors.New("/tmp/carlina-media-doctor-secret")},
			want:    "RAW configuration probe failed",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			report := probeCodecs(context.Background(), test.options, test.runner, time.Now)
			if report.Healthy() {
				t.Fatalf("report = %+v, want error", report)
			}
			message := report.LibRaw.Message
			if test.toolWant {
				message = report.Tool.Message
			}
			if !strings.Contains(message, test.want) {
				t.Fatalf("message = %q, want %q", message, test.want)
			}
			if strings.Contains(report.LibRaw.Message, "/tmp/carlina-media-doctor-secret") {
				t.Fatalf("LibRaw message leaks a path: %q", report.LibRaw.Message)
			}
		})
	}
}

func TestProbeCodecsReportsCompressedDNGOnlyWithDNGSDK(t *testing.T) {
	t.Parallel()

	report := probeCodecs(
		context.Background(),
		DoctorOptions{LibRawCapabilitiesCommand: "test-libraw-capabilities"},
		fakeVIPSRunner{helperOutput: []byte(`{"version":"0.22.2","version_number":140738,"capabilities":3,"zlib":true,"jpeg":true,"dngsdk":false,"rawspeed":false,"x3ftools":false}`)},
		time.Now,
	)
	if !report.Healthy() || report.LibRaw.DNGSDK || report.LibRaw.CompressedDNGSupported {
		t.Fatalf("report = %+v", report)
	}
}

func validLibRawCapabilitiesJSON() []byte {
	return []byte(`{"version":"0.22.2","version_number":140738,"capabilities":31,"zlib":true,"jpeg":true,"dngsdk":true,"rawspeed":false,"x3ftools":true,"capture_metadata_contract":"libraw-exif-capture-v1"}` + "\n")
}

type fakeVIPSRunner struct {
	failExtension  string
	versionOutput  []byte
	rawConfig      []byte
	foreignLoaders []byte
	helperOutput   []byte
	rawConfigError error
	foreignError   error
	helperError    error
}

func (runner fakeVIPSRunner) Run(ctx context.Context, _ string, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(args) == 0 {
		if runner.helperError != nil {
			return []byte("helper failure /tmp/carlina-media-doctor-secret"), runner.helperError
		}
		if runner.helperOutput != nil {
			return runner.helperOutput, nil
		}
		return validLibRawCapabilitiesJSON(), nil
	}
	if len(args) == 1 && args[0] == "--version" {
		if runner.versionOutput != nil {
			return runner.versionOutput, nil
		}
		return []byte(expectedVIPSVersion + "\n"), nil
	}
	if len(args) == 1 && args[0] == "--vips-config" {
		if runner.rawConfigError != nil {
			return []byte("raw config /tmp/carlina-media-doctor-secret"), runner.rawConfigError
		}
		if runner.rawConfig != nil {
			return runner.rawConfig, nil
		}
		return []byte("RAW load: libraw_r true\n"), nil
	}
	if len(args) == 2 && args[0] == "-l" && args[1] == "foreign" {
		if runner.foreignError != nil {
			return []byte("foreign loaders /tmp/carlina-media-doctor-secret"), runner.foreignError
		}
		if runner.foreignLoaders != nil {
			return runner.foreignLoaders, nil
		}
		return []byte("VipsForeignLoadDcRaw\n"), nil
	}
	if len(args) < 3 {
		return nil, errors.New("unexpected fake vips arguments")
	}

	operation := args[0]
	source := args[1]
	destination := args[2]
	if runner.failExtension != "" && strings.HasSuffix(destination, runner.failExtension) {
		return []byte("synthetic encode failure"), errors.New("exit status 1")
	}
	if strings.HasSuffix(operation, "load") {
		if err := writeProbePNG(destination); err != nil {
			return nil, err
		}
		return nil, nil
	}

	codec := codecForExtension(filepath.Ext(destination))
	if codec == "" {
		return nil, errors.New("unknown destination codec")
	}
	if !strings.HasSuffix(operation, "save") {
		return nil, errors.New("unexpected fake vips operation")
	}
	if _, err := os.Stat(source); err != nil {
		return nil, err
	}
	if err := os.WriteFile(destination, signatureFor(codec), 0o600); err != nil {
		return nil, err
	}
	return nil, nil
}

type missingVIPSRunner struct{}

func (missingVIPSRunner) Run(context.Context, string, ...string) ([]byte, error) {
	return nil, errors.New("executable file not found")
}

type deadlineVIPSRunner struct{}

func (deadlineVIPSRunner) Run(ctx context.Context, _ string, args ...string) ([]byte, error) {
	if len(args) == 0 {
		return validLibRawCapabilitiesJSON(), nil
	}
	if len(args) == 1 && args[0] == "--version" {
		return []byte(expectedVIPSVersion + "\n"), nil
	}
	if len(args) == 1 && args[0] == "--vips-config" {
		return []byte("RAW load: libraw_r true\n"), nil
	}
	if len(args) == 2 && args[0] == "-l" && args[1] == "foreign" {
		return []byte("VipsForeignLoadDcRaw\n"), nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func codecForExtension(extension string) string {
	for _, codec := range codecProbes {
		if codec.Extension == extension {
			return codec.Name
		}
	}
	return ""
}

func signatureFor(codec string) []byte {
	switch codec {
	case "jpeg-xl":
		return []byte{0, 0, 0, 12, 'J', 'X', 'L', ' ', 13, 10, 0x87, 10, 1}
	case "avif":
		return []byte{0, 0, 0, 16, 'f', 't', 'y', 'p', 'a', 'v', 'i', 'f', 0, 0, 0, 0}
	case "jpeg":
		return []byte{0xff, 0xd8, 0xff, 0xd9}
	case "webp":
		return []byte{'R', 'I', 'F', 'F', 4, 0, 0, 0, 'W', 'E', 'B', 'P'}
	default:
		return nil
	}
}

func TestLibRawCaptureContractOptionalDiagnosticAndRequiredRelease(t *testing.T) {
	legacy := []byte(strings.Replace(string(validLibRawCapabilitiesJSON()), `,"capture_metadata_contract":"libraw-exif-capture-v1"`, "", 1))
	payload, err := parseLibRawCapabilities(legacy)
	if err != nil || payload.CaptureMetadataContract != "" {
		t.Fatalf("legacy diagnostic payload = %+v/%v", payload, err)
	}
	for name, output := range map[string][]byte{
		"unknown":       []byte(strings.Replace(string(validLibRawCapabilitiesJSON()), RawCaptureMetadataContract, "unknown", 1)),
		"null":          []byte(strings.Replace(string(validLibRawCapabilitiesJSON()), `"capture_metadata_contract":"libraw-exif-capture-v1"`, `"capture_metadata_contract":null`, 1)),
		"duplicate":     []byte(strings.Replace(string(validLibRawCapabilitiesJSON()), `"capture_metadata_contract":"libraw-exif-capture-v1"`, `"capture_metadata_contract":"libraw-exif-capture-v1","capture_metadata_contract":"libraw-exif-capture-v1"`, 1)),
		"wrong type":    []byte(strings.Replace(string(validLibRawCapabilitiesJSON()), `"capture_metadata_contract":"libraw-exif-capture-v1"`, `"capture_metadata_contract":true`, 1)),
		"null required": []byte(strings.Replace(string(validLibRawCapabilitiesJSON()), `"zlib":true`, `"zlib":null`, 1)),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseLibRawCapabilities(output); err == nil {
				t.Fatal("invalid capability contract accepted")
			}
		})
	}
	quick := probeCodecs(context.Background(), DoctorOptions{Suite: DoctorSuiteQuick, LibRawCapabilitiesCommand: "test-libraw-capabilities"}, fakeVIPSRunner{helperOutput: legacy}, time.Now)
	if !quick.Healthy() || quick.LibRaw.Status != "ok" || quick.LibRaw.CaptureMetadataContract != "" {
		t.Fatalf("legacy quick report = %+v", quick)
	}
	release := probeCodecs(context.Background(), DoctorOptions{Suite: DoctorSuiteRelease, LibRawCapabilitiesCommand: "test-libraw-capabilities"}, fakeVIPSRunner{helperOutput: legacy}, time.Now)
	if release.Healthy() || release.LibRaw.Status != "error" || release.LibRaw.Message != "LibRaw capture metadata contract is unavailable" {
		t.Fatalf("legacy release raw report = %+v", release.LibRaw)
	}
}
