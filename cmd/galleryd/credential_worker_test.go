package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/workers"
)

func TestCredentialWorkerDispatchUsageAndArgumentBounds(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	if err := runArgs([]string{"--help"}, buildinfo.New("test", "none", "unknown"), &stdout, &stderr); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("runArgs(--help) = %v, want flag.ErrHelp", err)
	}
	if !strings.Contains(stderr.String(), "galleryd worker credential") {
		t.Fatalf("usage does not advertise credential worker: %q", stderr.String())
	}
	if err := runWorker([]string{"credential", "--max-jobs", "0"}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "--max-jobs") {
		t.Fatalf("credential worker dispatch error = %v, want max-jobs validation", err)
	}
	if err := runWorker(nil, &bytes.Buffer{}, &bytes.Buffer{}); err == nil ||
		!strings.Contains(err.Error(), "credential") {
		t.Fatalf("worker target usage = %v, want credential target listed", err)
	}

	for _, args := range [][]string{
		{"--max-jobs", "10001"},
		{"--worker-id", " "},
		{"--job-timeout", "0s"},
		{"--job-timeout", "24h"},
		{"--batch-size", "0"},
		{"--batch-size", "501"},
		{"--poll-interval", "99ms"},
		{"--poll-interval", "6m"},
		{"--watch", "--json"},
		{"unexpected"},
	} {
		if err := runCredentialWorker(args, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Errorf("runCredentialWorker(%q) error = nil", args)
		}
	}
}

func TestCredentialWorkerSaysWhyItsKeyCannotBeUsed(t *testing.T) {
	t.Parallel()

	_, err := loadCredentialWorkerKeyring(config.Config{
		CredentialKeyFile: filepath.Join(t.TempDir(), "missing.key"), CredentialKeyID: "primary",
	})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("loadCredentialWorkerKeyring() error = %v, want the missing file", err)
	}
}

func TestCredentialWorkerStartupSynchronizeUsesConfiguredDeadline(t *testing.T) {
	t.Parallel()

	source, err := os.ReadFile("worker.go")
	if err != nil {
		t.Fatal(err)
	}
	credentialWorker := gallerydFunctionSource(t, string(source), "func runCredentialWorker(", "func loadCredentialWorkerKeyring(")
	for _, call := range []string{
		"context.WithTimeout(ctx, cfg.CredentialAuthorityTimeout)",
		"credentialKeyAuthority.Synchronize(synchronizeContext)",
	} {
		if count := strings.Count(credentialWorker, call); count != 1 {
			t.Fatalf("credential worker %s count = %d, want exactly one", call, count)
		}
	}
	assertGallerydSourceOrder(t, credentialWorker,
		"credentialkeys.NewService(",
		"context.WithTimeout(ctx, cfg.CredentialAuthorityTimeout)",
		"credentialKeyAuthority.Synchronize(synchronizeContext)",
		"workers.NewCredential(",
	)
}

func TestCredentialWorkerBatchOutputAndWatchCancellation(t *testing.T) {
	t.Parallel()

	worker := newCredentialWorkerForCommandTest(t)
	var jsonOutput bytes.Buffer
	if err := runCredentialWorkerBatches(context.Background(), worker, 1, false, time.Second, true, &jsonOutput); err != nil {
		t.Fatal(err)
	}
	var summary workers.CredentialSummary
	if err := json.Unmarshal(jsonOutput.Bytes(), &summary); err != nil {
		t.Fatalf("decode credential worker JSON = %v; output = %q", err, jsonOutput.String())
	}
	if summary != (workers.CredentialSummary{}) {
		t.Fatalf("credential worker JSON summary = %+v, want zero aggregate", summary)
	}

	worker = newCredentialWorkerForCommandTest(t)
	var textOutput bytes.Buffer
	if err := runCredentialWorkerBatches(context.Background(), worker, 1, false, time.Second, false, &textOutput); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"claimed 0", "succeeded 0", "retried 0", "dead 0", "cancelled 0", "batches 0", "envelopes 0"} {
		if !strings.Contains(textOutput.String(), field) {
			t.Fatalf("credential worker text output %q does not include %q", textOutput.String(), field)
		}
	}

	claimed := make(chan struct{}, 1)
	worker = newCredentialWorkerForCommandTestWithJobs(t, credentialWorkerCommandJobs{claimed: claimed})
	ctx, cancel := context.WithCancel(context.Background())
	var watchOutput bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- runCredentialWorkerBatches(ctx, worker, 1, true, time.Hour, false, &watchOutput)
	}()
	select {
	case <-claimed:
	case <-time.After(time.Second):
		t.Fatal("credential worker watch did not complete its first empty batch")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("credential worker watch cancellation = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("credential worker watch did not stop after cancellation")
	}
	if watchOutput.Len() != 0 {
		t.Fatalf("cancelled credential worker watch wrote output: %q", watchOutput.String())
	}
}

func newCredentialWorkerForCommandTest(t *testing.T) *workers.CredentialWorker {
	return newCredentialWorkerForCommandTestWithJobs(t, credentialWorkerCommandJobs{})
}

func newCredentialWorkerForCommandTestWithJobs(t *testing.T, jobRepository credentialWorkerCommandJobs) *workers.CredentialWorker {
	t.Helper()
	worker, err := workers.NewCredential(credentialWorkerCommandProcessor{}, jobRepository, workers.CredentialOptions{
		WorkerID: "credential-worker-command-test", JobTimeout: time.Second, BatchSize: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

type credentialWorkerCommandProcessor struct{}

func (credentialWorkerCommandProcessor) ProcessRewrap(context.Context, jobs.Job, int) (credentialkeys.RewrapBatchResult, error) {
	return credentialkeys.RewrapBatchResult{}, errors.New("unexpected credential rewrap")
}

type credentialWorkerCommandJobs struct {
	claimed chan<- struct{}
}

func (repository credentialWorkerCommandJobs) Claim(context.Context, string, string) (jobs.Job, bool, error) {
	if repository.claimed != nil {
		select {
		case repository.claimed <- struct{}{}:
		default:
		}
	}
	return jobs.Job{}, false, nil
}

func (credentialWorkerCommandJobs) Fail(context.Context, jobs.Lease, jobs.Failure) (jobs.Job, error) {
	return jobs.Job{}, errors.New("unexpected credential failure")
}

func (credentialWorkerCommandJobs) AcknowledgeCancellation(context.Context, jobs.Lease) (jobs.Job, error) {
	return jobs.Job{}, errors.New("unexpected credential cancellation")
}
