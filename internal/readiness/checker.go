// Package readiness evaluates dependencies required to serve gallery traffic.
package readiness

import (
	"context"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

// Check is one readiness dependency result.
type Check struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

// Report is returned by the readiness API.
type Report struct {
	Status    string    `json:"status"`
	CheckedAt time.Time `json:"checked_at"`
	Checks    []Check   `json:"checks"`
}

// Ready reports whether every required dependency passed its probe.
func (report Report) Ready() bool {
	return report.Status == "ready"
}

// Provider lets the API use either the production checker or deterministic
// test doubles.
type Provider interface {
	Check(context.Context) Report
}

// DatabasePinger is implemented by the bounded PostgreSQL health probe.
type DatabasePinger interface {
	Ping(context.Context) error
}

// Checker probes the configured runtime dependencies.
type Checker struct {
	derivativeDirectory string
	database            DatabasePinger
	now                 func() time.Time
}

// New creates the production readiness checker.
func New(derivativeDirectory string, database ...DatabasePinger) Checker {
	checker := Checker{derivativeDirectory: derivativeDirectory, now: time.Now}
	if len(database) > 0 {
		checker.database = database[0]
	}
	return checker
}

// Check verifies cancellation and the derivative store's availability.
func (checker Checker) Check(ctx context.Context) Report {
	report := Report{
		Status:    "ready",
		CheckedAt: checker.now().UTC(),
		Checks:    make([]Check, 0, 2),
	}

	select {
	case <-ctx.Done():
		report.Status = "not_ready"
		report.Checks = append(report.Checks, Check{Name: "request", Status: "error", Message: "readiness check cancelled"})
		return report
	default:
	}

	if err := storage.ProbeLocalDirectory(checker.derivativeDirectory); err != nil {
		report.Status = "not_ready"
		report.Checks = append(report.Checks, Check{Name: "derivative_store", Status: "error", Message: err.Error()})
		return report
	}

	report.Checks = append(report.Checks, Check{Name: "derivative_store", Status: "ok"})
	if checker.database != nil {
		if err := checker.database.Ping(ctx); err != nil {
			report.Status = "not_ready"
			report.Checks = append(report.Checks, Check{Name: "database", Status: "error", Message: err.Error()})
			return report
		}
		report.Checks = append(report.Checks, Check{Name: "database", Status: "ok"})
	}
	return report
}
