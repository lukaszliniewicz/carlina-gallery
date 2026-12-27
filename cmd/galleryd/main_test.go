package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/workers"
)

type staleMediaBatchRunner struct{ calls int }

func (runner *staleMediaBatchRunner) RunOnce(context.Context, int) (workers.MediaSummary, error) {
	runner.calls++
	return workers.MediaSummary{}, mediaruntime.ErrStale
}

type errorMediaBatchRunner struct {
	calls int
	err   error
}

func (runner *errorMediaBatchRunner) RunOnce(context.Context, int) (workers.MediaSummary, error) {
	runner.calls++
	return workers.MediaSummary{}, runner.err
}

func TestRunArgsVersion(t *testing.T) {
	t.Parallel()

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err := runArgs(
		[]string{"--version"},
		buildinfo.New("1.2.3", "abc123", "2026-08-03T21:00:00Z"),
		&stdout,
		&stderr,
	)
	if err != nil {
		t.Fatalf("runArgs() error = %v", err)
	}
	if got := stdout.String(); !strings.Contains(got, "Carlina Gallery 1.2.3") || !strings.Contains(got, "abc123") {
		t.Fatalf("stdout = %q", got)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestUsageRequiresMediaWorkerLibRawCapabilityWrapper(t *testing.T) {
	var stderr bytes.Buffer
	err := runArgs([]string{"--help"}, buildinfo.New("test", "none", "unknown"), &bytes.Buffer{}, &stderr)
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("runArgs(--help) error = %v, want flag.ErrHelp", err)
	}
	usage := stderr.String()
	if !strings.Contains(usage, "galleryd worker media") || !strings.Contains(usage, "--vips-command PATH") ||
		!strings.Contains(usage, "--vipsheader-command PATH") || !strings.Contains(usage, "--libraw-capabilities-command PATH") {
		t.Fatalf("media worker usage does not require LibRaw wrapper: %s", usage)
	}
}

func TestNormalizeMediaWorkerCommandsUsesOneCanonicalCommandTuple(t *testing.T) {
	commands := normalizeMediaWorkerCommands("  /qualified/carlina-vips  ", " /qualified/carlina-vipsheader ",
		" /qualified/carlina-libraw-capabilities ", " /qualified/srgb.icc ")
	if commands.VIPS != "/qualified/carlina-vips" || commands.VIPSHeader != "/qualified/carlina-vipsheader" ||
		commands.LibRawCapabilities != "/qualified/carlina-libraw-capabilities" || commands.ICCProfile != "/qualified/srgb.icc" || !commands.valid() {
		t.Fatalf("normalized media worker commands = %#v", commands)
	}
	for _, commands := range []mediaWorkerCommands{
		normalizeMediaWorkerCommands(" ", "header", "raw", ""),
		normalizeMediaWorkerCommands("vips", " ", "raw", ""),
		normalizeMediaWorkerCommands("vips", "header", " ", ""),
	} {
		if commands.valid() {
			t.Fatalf("incomplete normalized command tuple was accepted: %#v", commands)
		}
	}
}

func TestRunAdminRejectsInvalidArguments(t *testing.T) {
	t.Parallel()
	tests := []struct {
		args []string
		want string
	}{
		{args: nil, want: "requires a target"},
		{args: []string{"unknown"}, want: "unsupported admin target"},
		{args: []string{"bootstrap"}, want: "--username"},
		{args: []string{"bootstrap", "--username", "admin"}, want: "--display-name"},
		{args: []string{"bootstrap", "--username", "admin", "--display-name", "Admin"}, want: "--password-file"},
		{args: []string{"bootstrap", "--username", "admin", "--display-name", "Admin", "--password-file", "x", "--timeout", "0s"}, want: "positive"},
	}
	for _, test := range tests {
		if err := runAdmin(test.args, &bytes.Buffer{}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("runAdmin(%q) = %v, want containing %q", test.args, err, test.want)
		}
	}
}

func TestRunArgsSettingsDispatchRejectsMissingTargetBeforeConfiguration(t *testing.T) {
	// An invalid environment makes an accidental config load visible. The
	// settings dispatcher must parse its command before contacting any process
	// authority so operators get useful local usage errors.
	t.Setenv("CARLINA_ENVIRONMENT", "not-a-valid-environment")
	err := runArgs([]string{"settings"}, buildinfo.New("v1", "commit", "time"), &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "settings requires a target") {
		t.Fatalf("runArgs(settings) error = %v", err)
	}
}

func TestReadPasswordFileTrimsOneLineEnding(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(path, []byte("a sufficiently long password\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	password, err := readPasswordFile(path)
	if err != nil || string(password) != "a sufficiently long password" {
		t.Fatalf("readPasswordFile() = %q, %v", password, err)
	}
}

func TestReadPasswordFileRejectsSharedPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACLs are not represented by Unix mode bits")
	}
	path := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(path, []byte("a sufficiently long password\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := readPasswordFile(path); err == nil || !strings.Contains(err.Error(), "group or other") {
		t.Fatalf("readPasswordFile() error = %v", err)
	}
}

func TestRunDoctorRejectsMissingAndUnknownTargets(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "missing", args: nil, want: "requires a target"},
		{name: "unknown", args: []string{"cache"}, want: "unsupported doctor target"},
		{name: "non-positive timeout", args: []string{"media", "--timeout", "0s"}, want: "must be positive"},
		{name: "database non-positive timeout", args: []string{"database", "--timeout", "0s"}, want: "must be positive"},
		{name: "jobs non-positive timeout", args: []string{"jobs", "--timeout", "0s"}, want: "must be positive"},
		{name: "blank command", args: []string{"media", "--vips-command", "  "}, want: "must not be empty"},
		{name: "missing LibRaw command value", args: []string{"media", "--libraw-capabilities-command"}, want: "flag needs an argument"},
		{name: "invalid media suite", args: []string{"media", "--suite", "huge"}, want: "quick, release, or cohort"},
		{name: "cohort low iterations", args: []string{"media", "--suite", "cohort", "--iterations", "0"}, want: "between 1 and 20"},
		{name: "cohort high iterations", args: []string{"media", "--suite", "cohort", "--iterations", "21"}, want: "between 1 and 20"},
		{name: "cohort flags require suite", args: []string{"media", "--suite", "quick", "--include-lightbox"}, want: "require --suite cohort"},
		{name: "cohort raw flag requires suite", args: []string{"media", "--raw-fixture", "/private/input.nef"}, want: "require --suite cohort"},
		{name: "cohort target profile requires suite", args: []string{"media", "--cohort-target-profile", "recommended"}, want: "--cohort-target-profile require --suite cohort"},
		{name: "invalid cohort target profile", args: []string{"media", "--suite", "cohort", "--cohort-target-profile", "secret-profile"}, want: "--cohort-target-profile must be recommended or browsing-jpeg"},
		{name: "browsing JPEG excludes lightbox", args: []string{"media", "--suite", "cohort", "--cohort-target-profile", "browsing-jpeg", "--include-lightbox"}, want: "--include-lightbox cannot be combined with --cohort-target-profile browsing-jpeg"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			err := runDoctor(test.args, &bytes.Buffer{}, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestRunMediaDoctorCohortTargetProfileErrorsAreExact(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{
			name: "invalid value",
			args: []string{"media", "--suite", "cohort", "--cohort-target-profile", "private-profile"},
			want: "--cohort-target-profile must be recommended or browsing-jpeg",
		},
		{
			name: "browsing JPEG lightbox conflict",
			args: []string{"media", "--suite", "cohort", "--cohort-target-profile", "browsing-jpeg", "--include-lightbox"},
			want: "--include-lightbox cannot be combined with --cohort-target-profile browsing-jpeg",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			err := runDoctor(test.args, &bytes.Buffer{}, &bytes.Buffer{})
			if err == nil || err.Error() != test.want {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestRunMigrateRejectsInvalidArguments(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{{"--timeout", "0s"}, {"unexpected"}} {
		err := runMigrate(args, &bytes.Buffer{}, &bytes.Buffer{})
		if err == nil {
			t.Fatalf("runMigrate(%q) error = nil", args)
		}
	}
}

func TestRunCatalogRejectsInvalidArguments(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "missing target", args: nil, want: "requires a target"},
		{name: "unknown target", args: []string{"remove"}, want: "unsupported catalog target"},
		{name: "ingest library", args: []string{"ingest", "--file", "a.jpg", "--idempotency-key", "one"}, want: "--library-key"},
		{name: "ingest file", args: []string{"ingest", "--library-key", "photos", "--idempotency-key", "one"}, want: "--file"},
		{name: "ingest idempotency", args: []string{"ingest", "--library-key", "photos", "--file", "a.jpg"}, want: "--idempotency-key"},
		{name: "ingest timeout", args: []string{"ingest", "--library-key", "photos", "--file", "a.jpg", "--idempotency-key", "one", "--timeout", "0s"}, want: "positive"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			err := runCatalog(test.args, &bytes.Buffer{}, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestRunSourceWorkerRejectsInvalidArguments(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"--max-jobs", "0"}, {"--worker-id", " "}, {"--job-timeout", "0s"},
		{"--poll-interval", "0s"}, {"--watch", "--json"}, {"unexpected"},
	} {
		if err := runSourceWorker(args, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Errorf("runSourceWorker(%q) error = nil", args)
		}
	}
}

func TestRunMediaWorkerRejectsInvalidArguments(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"--max-jobs", "0"}, {"--worker-id", " "}, {"--job-timeout", "0s"},
		{"--poll-interval", "0s"}, {"--watch", "--json"}, {"--vips-command", " "},
		// Runtime-owned media limits are retired from this command; accepting
		// them would reintroduce a split authority with the guarded snapshot.
		{"--decode-memory-mib", "512"}, {"--concurrency", "2"}, {"--max-pixels", "250000000"},
		{"--max-dimension", "65535"}, {"unexpected"},
	} {
		if err := runMediaWorker(args, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Errorf("runMediaWorker(%q) error = nil", args)
		}
	}
}

func TestRunMediaWorkerBatchesStopsCleanlyOnStaleRuntime(t *testing.T) {
	runner := &staleMediaBatchRunner{}
	var stdout bytes.Buffer
	if err := runMediaWorkerBatches(context.Background(), runner, 1, true, 0, true, &stdout); err != nil {
		t.Fatalf("runMediaWorkerBatches() error = %v", err)
	}
	if runner.calls != 1 {
		t.Fatalf("RunOnce calls = %d, want exactly one after stale authority", runner.calls)
	}
	if got, want := stdout.String(), "{\n  \"state\": \"stale\"\n}\n"; got != want {
		t.Fatalf("safe stale JSON = %q, want %q", got, want)
	}
}

func TestRunMediaWorkerBatchesPreservesMediaProcessingErrors(t *testing.T) {
	for _, test := range []struct {
		name          string
		cause         error
		cancelContext bool
	}{
		{name: "cancelled parent", cause: context.Canceled, cancelContext: true},
		{name: "stale runtime", cause: mediaruntime.ErrStale},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.cancelContext {
				cancel()
			}
			runner := &errorMediaBatchRunner{err: errors.Join(workers.ErrMediaJobProcessing, test.cause)}
			var stdout bytes.Buffer
			err := runMediaWorkerBatches(ctx, runner, 1, true, 0, true, &stdout)
			if !errors.Is(err, workers.ErrMediaJobProcessing) || !errors.Is(err, test.cause) {
				t.Fatalf("runMediaWorkerBatches() error = %v, want processing and underlying causes", err)
			}
			if runner.calls != 1 || stdout.Len() != 0 {
				t.Fatalf("RunOnce calls = %d, stdout = %q; want one call and no clean-stop output", runner.calls, stdout.String())
			}
		})
	}
}

func TestRunMediaWorkerBatchesStopsCleanlyOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	runner := &errorMediaBatchRunner{err: context.Canceled}
	var stdout bytes.Buffer
	if err := runMediaWorkerBatches(ctx, runner, 1, true, 0, true, &stdout); err != nil {
		t.Fatalf("runMediaWorkerBatches() error = %v, want clean cancellation", err)
	}
	if runner.calls != 1 || stdout.Len() != 0 {
		t.Fatalf("RunOnce calls = %d, stdout = %q; want one call and no output", runner.calls, stdout.String())
	}
}

func TestQualifyMediaWorkerRuntimeRequiresExactReleaseFactsAndHeader(t *testing.T) {
	snapshot := setupMediaRuntimeProbeSnapshot(t)
	report := media.DoctorReport{Status: "ok", Suite: media.DoctorSuiteQuick,
		Codecs:       []media.CodecProbe{{Name: "jpeg", Status: "ok"}, {Name: "webp", Status: "ok"}, {Name: "avif", Status: "ok"}, {Name: "jpeg-xl", Status: "ok"}},
		ColorProfile: &media.ColorProfileProbe{Status: "ok"},
		LibRaw:       media.LibRawProbe{CaptureMetadataContract: media.RawCaptureMetadataContract, Status: "ok", RAWEnabled: true, DCRawLoadRegistered: true, CompressedDNGSupported: true},
	}
	qualify := func(headerHealthy bool) bool {
		return qualifyMediaWorkerRuntime(context.Background(), snapshot, media.DoctorOptions{VIPSConcurrency: 1}, "/qualified/carlina-vipsheader", mediaRuntimeChecks{
			capture: func(context.Context, media.RuntimeArtifactOptions) (string, error) {
				return snapshot.ArtifactDigest, nil
			},
			header: func(context.Context, string) bool { return headerHealthy },
			probe:  func(context.Context, media.DoctorOptions) media.DoctorReport { return report },
		})
	}
	if !qualify(true) {
		t.Fatal("qualified release runtime was rejected")
	}
	if qualify(false) {
		t.Fatal("unqualified vipsheader was accepted")
	}
	report.LibRaw.CaptureMetadataContract = ""
	if qualify(true) {
		t.Fatal("old helper without capture contract was accepted")
	}
	report.LibRaw.CaptureMetadataContract = media.RawCaptureMetadataContract
	report.Codecs[0].Status = "error"
	if qualify(true) {
		t.Fatal("mismatched release facts were accepted")
	}
	snapshot.Profile.MediaStackIdentity = "other-media-stack"
	if qualify(true) {
		t.Fatal("wrong media stack identity was accepted")
	}
}

func TestRunEmbeddingWorkerRejectsInvalidArguments(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"--max-jobs", "0"}, {"--worker-id", " "}, {"--job-timeout", "0s"},
		{"--expansion-size", "0"}, {"--purge-size", "0"}, {"--poll-interval", "0s"},
		{"--watch", "--json"}, {"unexpected"},
	} {
		if err := runEmbeddingWorker(args, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Errorf("runEmbeddingWorker(%q) error = nil", args)
		}
	}
}

func TestOpenEmbeddingStoresUsesPreexistingReadOnlyStores(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	originals := filepath.Join(root, "originals")
	derivatives := filepath.Join(root, "derivatives")
	for _, directory := range []string{originals, derivatives} {
		if err := os.MkdirAll(filepath.Join(directory, ".staging"), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	stores, err := openEmbeddingStores(config.Config{
		ManagedOriginalDirectory: originals,
		ManagedOriginalStoreKey:  "originals.test",
		DerivativeDirectory:      derivatives,
		DerivativeStoreKey:       "derivatives.test",
	})
	if err != nil {
		t.Fatalf("openEmbeddingStores() error = %v", err)
	}
	if len(stores) != 2 {
		t.Fatalf("openEmbeddingStores() returned %d stores, want 2", len(stores))
	}
	for _, store := range stores {
		if _, err := store.Stage(context.Background(), strings.NewReader("x"), 1); !errors.Is(err, storage.ErrReadOnlyStore) {
			t.Errorf("embedding store Stage() error = %v, want ErrReadOnlyStore", err)
		}
	}
}

func TestRunEmbeddingDoctorRejectsInvalidArguments(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"--timeout", "0s"}, {"--timeout", "11m"}, {"unexpected"}} {
		if err := runEmbeddingDoctor(args, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Errorf("runEmbeddingDoctor(%q) error = nil", args)
		}
	}
}

func TestInferOriginalMediaType(t *testing.T) {
	t.Parallel()

	for filePath, want := range map[string]string{
		"carlina.JPG":  "image/jpeg",
		"carlina.jxl":  "image/jxl",
		"carlina.avif": "image/avif",
		"carlina.heic": "image/heic",
		"carlina.NEF":  "image/x-carlina-nef",
		"carlina.cr3":  "image/x-carlina-cr3",
	} {
		got, err := inferOriginalMediaType(filePath)
		if err != nil || got != want {
			t.Errorf("inferOriginalMediaType(%q) = %q, %v; want %q", filePath, got, err, want)
		}
	}
	if _, err := inferOriginalMediaType("carlina.raw"); err == nil {
		t.Fatal("inferOriginalMediaType(raw) error = nil")
	}
}
