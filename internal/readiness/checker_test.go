package readiness

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestCheckerReady(t *testing.T) {
	t.Parallel()

	checker := New(t.TempDir())
	checker.now = func() time.Time { return time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC) }
	report := checker.Check(context.Background())

	if !report.Ready() {
		t.Fatalf("report = %+v, want ready", report)
	}
	if len(report.Checks) != 1 || report.Checks[0].Status != "ok" {
		t.Fatalf("checks = %+v", report.Checks)
	}
}

func TestCheckerIncludesConfiguredDatabase(t *testing.T) {
	t.Parallel()

	checker := New(t.TempDir(), stubDatabasePinger{})
	report := checker.Check(context.Background())
	if !report.Ready() || len(report.Checks) != 2 || report.Checks[1].Name != "database" {
		t.Fatalf("report = %+v, want database ready", report)
	}
}

func TestCheckerNotReadyWhenDatabaseFails(t *testing.T) {
	t.Parallel()

	checker := New(t.TempDir(), stubDatabasePinger{err: errors.New("database unavailable")})
	report := checker.Check(context.Background())
	if report.Ready() || len(report.Checks) != 2 || report.Checks[1].Status != "error" {
		t.Fatalf("report = %+v, want database failure", report)
	}
}

type stubDatabasePinger struct {
	err error
}

func (pinger stubDatabasePinger) Ping(context.Context) error {
	return pinger.err
}

func TestCheckerNotReadyWhenStoreMissing(t *testing.T) {
	t.Parallel()

	checker := New(filepath.Join(t.TempDir(), "missing"))
	report := checker.Check(context.Background())
	if report.Ready() {
		t.Fatalf("report = %+v, want not ready", report)
	}
}

func TestCheckerHonorsCancellation(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	report := New(t.TempDir()).Check(ctx)
	if report.Ready() || report.Checks[0].Name != "request" {
		t.Fatalf("report = %+v, want cancellation failure", report)
	}
}
