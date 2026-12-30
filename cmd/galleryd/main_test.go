package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/workers"
)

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
		t.Fatalf("media worker usage does not name the image tools: %s", usage)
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
		{args: []string{"reset-password"}, want: "--username"},
		{args: []string{"reset-password", "--username", "admin", "--timeout", "0s"}, want: "positive"},
	}
	for _, test := range tests {
		if err := runAdmin(test.args, &bytes.Buffer{}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("runAdmin(%q) = %v, want containing %q", test.args, err, test.want)
		}
	}
}

func TestANewPasswordComesFromTheInput(t *testing.T) {
	t.Parallel()
	for input, want := range map[string]string{"a sufficiently long password\nmore\n": "a sufficiently long password", "without a line ending": "without a line ending", "short\n": "", "": ""} {
		path := filepath.Join(t.TempDir(), "input")
		if err := os.WriteFile(path, []byte(input), 0o600); err != nil {
			t.Fatal(err)
		}
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		password, err := askForPassword(file, &bytes.Buffer{})
		file.Close()
		if string(password) != want || (err == nil) != (want != "") {
			t.Errorf("%q gives %q, %v", input, password, err)
		}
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
		{name: "invalid media suite", args: []string{"media", "--suite", "huge"}, want: "quick or release"},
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
		{"--poll-interval", "0s"}, {"--watch", "--json"},
		// The limits for photos are fixed.
		{"--decode-memory-mib", "512"}, {"--concurrency", "2"}, {"--max-pixels", "250000000"},
		{"--max-dimension", "65535"}, {"unexpected"},
	} {
		if err := runMediaWorker(args, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Errorf("runMediaWorker(%q) error = nil", args)
		}
	}
}

func TestRunMediaWorkerBatchesPreservesMediaProcessingErrors(t *testing.T) {
	for _, test := range []struct {
		name          string
		cause         error
		cancelContext bool
	}{
		{name: "cancelled parent", cause: context.Canceled, cancelContext: true},
		{name: "failure", cause: io.ErrUnexpectedEOF},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.cancelContext {
				cancel()
			}
			runner := &errorMediaBatchRunner{err: errors.Join(workers.ErrMediaJobProcessing, test.cause)}
			var stdout bytes.Buffer
			err := runMediaWorkerBatches(ctx, runner, 1, true, 0, nil, true, &stdout)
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
	if err := runMediaWorkerBatches(ctx, runner, 1, true, 0, nil, true, &stdout); err != nil {
		t.Fatalf("runMediaWorkerBatches() error = %v, want clean cancellation", err)
	}
	if runner.calls != 1 || stdout.Len() != 0 {
		t.Fatalf("RunOnce calls = %d, stdout = %q; want one call and no output", runner.calls, stdout.String())
	}
}

type mediaRunnerFunc func()

func (look mediaRunnerFunc) RunOnce(context.Context, int) (workers.MediaSummary, error) {
	look()
	return workers.MediaSummary{}, nil
}

func TestAnUrgentJobEndsThePauseOfTheMediaWorker(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var looks atomic.Int32
		urgent, done, started := make(chan struct{}, 1), make(chan error), time.Now()
		go func() {
			done <- runMediaWorkerBatches(ctx, mediaRunnerFunc(func() { looks.Add(1) }), 1, true, time.Hour, urgent, false, io.Discard)
		}()
		synctest.Wait()
		urgent <- struct{}{}
		synctest.Wait()
		if looks.Load() != 2 || time.Since(started) != 0 {
			t.Errorf("%d looks after %s, want a second one at once", looks.Load(), time.Since(started))
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if looks.Load() != 3 {
			t.Errorf("%d looks, want one more after the pause", looks.Load())
		}
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}

type stoppingPreviewKeeper struct {
	stop func()
	kept int
}

func (keeper *stoppingPreviewKeeper) MaintainPreviews(context.Context) error {
	if keeper.kept++; keeper.kept == 3 {
		keeper.stop()
		return nil
	}
	return errors.New("no database")
}

func TestTheUpkeepOfPreviewsGoesOnAfterAFailure(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	keeper := &stoppingPreviewKeeper{stop: stop}
	var stderr bytes.Buffer
	if err := keepPreviewsUp(ctx, keeper, time.Millisecond, &stderr); err != nil {
		t.Fatal(err)
	}
	if keeper.kept != 3 || strings.Count(stderr.String(), "no database") != 2 {
		t.Fatalf("upkeep ran %d times, want 3; stderr = %q", keeper.kept, stderr.String())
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
	previews := filepath.Join(root, "previews")
	for _, directory := range []string{originals, previews} {
		if err := os.MkdirAll(filepath.Join(directory, ".staging"), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	stores, err := openEmbeddingStores(config.Config{
		ManagedOriginalDirectory: originals,
		ManagedOriginalStoreKey:  "originals.test",
		PreviewDirectory:         previews,
		PreviewStoreKey:          "previews.test",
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
		"carlina.raw":  "image/x-carlina-raw",
	} {
		got, err := inferOriginalMediaType(filePath)
		if err != nil || got != want {
			t.Errorf("inferOriginalMediaType(%q) = %q, %v; want %q", filePath, got, err, want)
		}
	}
	if _, err := inferOriginalMediaType("carlina.txt"); err == nil {
		t.Fatal("inferOriginalMediaType(txt) error = nil")
	}
}
