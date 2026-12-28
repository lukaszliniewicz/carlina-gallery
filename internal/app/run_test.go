package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
)

func TestRunStopsCleanlyWhenContextIsCancelled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	cfg := config.Config{
		Environment:       "test",
		ListenAddress:     "127.0.0.1:0",
		WebDirectory:      filepath.Join(t.TempDir(), "web"),
		PreviewDirectory:  filepath.Join(t.TempDir(), "previews"),
		PreviewStoreKey:   "test-previews",
		LogFormat:         "text",
		ReadHeaderTimeout: time.Second,
		ReadTimeout:       time.Second,
		WriteTimeout:      time.Second,
		IdleTimeout:       time.Second,
		ShutdownTimeout:   2 * time.Second,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	if err := Run(ctx, cfg, buildinfo.New("test", "none", "unknown"), logger); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
}

func TestUpkeepGoesOnAfterAFailure(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	var log strings.Builder
	calls, forgotten := 0, 0
	runUpkeep(ctx, func(context.Context) (int, error) {
		calls++
		switch calls {
		case 1:
			return 0, errors.New("temporary failure")
		case 2:
			return 3, nil
		default:
			stop()
			return 0, nil
		}
	}, func(context.Context) error {
		if forgotten++; forgotten == 1 {
			return errors.New("no answer")
		}
		return nil
	}, time.Millisecond, slog.New(slog.NewTextHandler(&log, nil)))
	if forgotten != 3 || !strings.Contains(log.String(), "no answer") {
		t.Errorf("old changes were deleted %d times, log = %s", forgotten, log.String())
	}
	if calls != 3 || !strings.Contains(log.String(), "temporary failure") || !strings.Contains(log.String(), "photos=3") {
		t.Errorf("%d calls, log = %s", calls, log.String())
	}
}

func TestRunManagedPurgeCleanupLoopContinuesAfterFailureAndStops(t *testing.T) {
	cleaner := &fakeManagedPurgeConfirmationCleaner{
		calls:   make(chan context.Context, 4),
		errors:  []error{errors.New("temporary cleanup failure"), nil},
		deleted: []int{0, 1},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runManagedPurgeCleanupLoop(ctx, cleaner, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()

	select {
	case <-cleaner.calls:
	case <-time.After(time.Second):
		t.Fatal("initial managed purge confirmation cleanup pass did not run")
	}
	select {
	case <-cleaner.calls:
	case <-time.After(time.Second):
		t.Fatal("managed purge confirmation cleanup loop did not retry after failure")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("managed purge confirmation cleanup loop did not stop after cancellation")
	}
}

func TestRunSourceWiresEncryptionKeyAndAISettings(t *testing.T) {
	t.Parallel()

	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate app test source")
	}
	source, err := os.ReadFile(filepath.Join(filepath.Dir(filename), "run.go"))
	if err != nil {
		t.Fatalf("read run.go: %v", err)
	}
	if strings.Contains(string(source), "identity.LoadCredentialCipher(") {
		t.Error("run.go loads the encryption key without checking it")
	}
	for _, required := range []string{
		"cfg.CredentialKeyFile",
		"AISettings: aiSettings",
	} {
		if !strings.Contains(string(source), required) {
			t.Errorf("run.go does not wire the AI settings through %q", required)
		}
	}
}

func TestRunChecksTheEncryptionKeyBeforeItsConsumers(t *testing.T) {
	t.Parallel()

	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate app test source")
	}
	source, err := os.ReadFile(filepath.Join(filepath.Dir(filename), "run.go"))
	if err != nil {
		t.Fatalf("read run.go: %v", err)
	}
	contents := string(source)
	for _, call := range []string{
		"encryptionkey.Load(",
		"jobs.New(pool, jobs.Options{})",
	} {
		if count := strings.Count(contents, call); count != 1 {
			t.Fatalf("%s count = %d, want exactly one", call, count)
		}
	}
	assertSourceOrder(t, contents,
		"encryptionkey.Load(",
		"jobs.New(pool, jobs.Options{})",
		"identity.NewWithOptions(",
		"aisettings.New(pool, credentialCipher, searchRepository, ownModel)",
	)
}

type fakeManagedPurgeConfirmationCleaner struct {
	calls   chan context.Context
	errors  []error
	deleted []int
	index   int
}

func (cleaner *fakeManagedPurgeConfirmationCleaner) CleanupExpiredConfirmations(ctx context.Context, _ int) (int, error) {
	cleaner.calls <- ctx
	index := cleaner.index
	cleaner.index++
	if index >= len(cleaner.errors) {
		return 0, nil
	}
	return cleaner.deleted[index], cleaner.errors[index]
}

func assertSourceOrder(t *testing.T, source string, calls ...string) {
	t.Helper()
	from := 0
	for _, call := range calls {
		index := strings.Index(source[from:], call)
		if index < 0 {
			t.Fatalf("source does not contain %q", call)
		}
		from += index + len(call)
	}
}
