package jobs

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// StateCount is an operator-facing queue/state cardinality.
type StateCount struct {
	Queue string `json:"queue"`
	State State  `json:"state"`
	Count int64  `json:"count"`
}

// OutboxStateCount is an operator-facing outbox state cardinality.
type OutboxStateCount struct {
	State OutboxState `json:"state"`
	Count int64       `json:"count"`
}

// DeadJobSummary omits payloads and idempotency keys while retaining enough
// information for an operator to locate a failed unit of work.
type DeadJobSummary struct {
	ID         string     `json:"id"`
	Queue      string     `json:"queue"`
	Kind       string     `json:"kind"`
	Attempts   int16      `json:"attempts"`
	ErrorCode  string     `json:"error_code,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// DeadEventSummary omits event payloads and aggregate identifiers.
type DeadEventSummary struct {
	ID        int64      `json:"id"`
	Topic     string     `json:"topic"`
	Attempts  int16      `json:"attempts"`
	ErrorCode string     `json:"error_code,omitempty"`
	DeadAt    *time.Time `json:"dead_at,omitempty"`
}

// DoctorReport is a read-only consistency and backlog snapshot.
type DoctorReport struct {
	Status                  string             `json:"status"`
	CheckedAt               time.Time          `json:"checked_at"`
	Jobs                    []StateCount       `json:"jobs"`
	Outbox                  []OutboxStateCount `json:"outbox"`
	DeadJobs                []DeadJobSummary   `json:"dead_jobs"`
	DeadEvents              []DeadEventSummary `json:"dead_events"`
	ExpiredJobLeases        int64              `json:"expired_job_leases"`
	ExpiredOutboxLeases     int64              `json:"expired_outbox_leases"`
	InconsistentJobAttempts int64              `json:"inconsistent_job_attempts"`
	Warnings                []string           `json:"warnings"`
	Message                 string             `json:"message,omitempty"`
}

// Healthy reports whether queue invariants can be trusted. Dead letters are
// warnings that require inspection, not evidence of schema corruption.
func (report DoctorReport) Healthy() bool {
	return report.Status == "ok" || report.Status == "warning"
}

// Inspect performs a read-only queue/outbox deep check.
func Inspect(ctx context.Context, pool *pgxpool.Pool) DoctorReport {
	report := DoctorReport{
		Status:     "error",
		CheckedAt:  time.Now().UTC(),
		Jobs:       make([]StateCount, 0),
		Outbox:     make([]OutboxStateCount, 0),
		DeadJobs:   make([]DeadJobSummary, 0),
		DeadEvents: make([]DeadEventSummary, 0),
		Warnings:   make([]string, 0),
	}
	if pool == nil {
		report.Message = "database pool is not configured"
		return report
	}

	rows, err := pool.Query(ctx, `
		SELECT queue, state, count(*)
		FROM carlina.jobs
		GROUP BY queue, state
		ORDER BY queue, state
	`)
	if err != nil {
		report.Message = fmt.Sprintf("inspect job state counts: %v", err)
		return report
	}
	for rows.Next() {
		var count StateCount
		var state string
		if err := rows.Scan(&count.Queue, &state, &count.Count); err != nil {
			rows.Close()
			report.Message = fmt.Sprintf("scan job state counts: %v", err)
			return report
		}
		count.State = State(state)
		report.Jobs = append(report.Jobs, count)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		report.Message = fmt.Sprintf("iterate job state counts: %v", err)
		return report
	}
	rows.Close()

	rows, err = pool.Query(ctx, `
		SELECT state, count(*)
		FROM carlina.outbox
		GROUP BY state
		ORDER BY state
	`)
	if err != nil {
		report.Message = fmt.Sprintf("inspect outbox state counts: %v", err)
		return report
	}
	for rows.Next() {
		var count OutboxStateCount
		var state string
		if err := rows.Scan(&state, &count.Count); err != nil {
			rows.Close()
			report.Message = fmt.Sprintf("scan outbox state counts: %v", err)
			return report
		}
		count.State = OutboxState(state)
		report.Outbox = append(report.Outbox, count)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		report.Message = fmt.Sprintf("iterate outbox state counts: %v", err)
		return report
	}
	rows.Close()

	err = pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.jobs
			 WHERE state = 'running' AND lease_expires_at <= clock_timestamp()),
			(SELECT count(*) FROM carlina.outbox
			 WHERE state = 'leased' AND lease_expires_at <= clock_timestamp()),
			(SELECT count(*) FROM (
				SELECT attempt.job_id
				FROM carlina.job_attempts AS attempt
				LEFT JOIN carlina.jobs AS job
				  ON job.job_id = attempt.job_id
				 AND job.attempt_count = attempt.attempt_number
				 AND job.lease_token = attempt.lease_token
				 AND job.state = 'running'
				WHERE attempt.status = 'running' AND job.job_id IS NULL
				UNION ALL
				SELECT job.job_id
				FROM carlina.jobs AS job
				LEFT JOIN carlina.job_attempts AS attempt
				  ON attempt.job_id = job.job_id
				 AND attempt.attempt_number = job.attempt_count
				 AND attempt.lease_token = job.lease_token
				 AND attempt.status = 'running'
				WHERE job.state = 'running' AND attempt.job_id IS NULL
			) AS inconsistent)
	`).Scan(
		&report.ExpiredJobLeases,
		&report.ExpiredOutboxLeases,
		&report.InconsistentJobAttempts,
	)
	if err != nil {
		report.Message = fmt.Sprintf("inspect durable lease consistency: %v", err)
		return report
	}

	rows, err = pool.Query(ctx, `
		SELECT job_id::text, queue, kind, attempt_count,
		       COALESCE(last_error_code, ''), finished_at
		FROM carlina.jobs
		WHERE state = 'dead'
		ORDER BY finished_at DESC, job_id
		LIMIT 20
	`)
	if err != nil {
		report.Message = fmt.Sprintf("inspect dead-letter jobs: %v", err)
		return report
	}
	for rows.Next() {
		var summary DeadJobSummary
		if err := rows.Scan(&summary.ID, &summary.Queue, &summary.Kind, &summary.Attempts,
			&summary.ErrorCode, &summary.FinishedAt); err != nil {
			rows.Close()
			report.Message = fmt.Sprintf("scan dead-letter jobs: %v", err)
			return report
		}
		report.DeadJobs = append(report.DeadJobs, summary)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		report.Message = fmt.Sprintf("iterate dead-letter jobs: %v", err)
		return report
	}
	rows.Close()

	rows, err = pool.Query(ctx, `
		SELECT event_id, topic, attempt_count,
		       COALESCE(last_error_code, ''), dead_at
		FROM carlina.outbox
		WHERE state = 'dead'
		ORDER BY dead_at DESC, event_id
		LIMIT 20
	`)
	if err != nil {
		report.Message = fmt.Sprintf("inspect dead-letter outbox events: %v", err)
		return report
	}
	for rows.Next() {
		var summary DeadEventSummary
		if err := rows.Scan(&summary.ID, &summary.Topic, &summary.Attempts,
			&summary.ErrorCode, &summary.DeadAt); err != nil {
			rows.Close()
			report.Message = fmt.Sprintf("scan dead-letter outbox events: %v", err)
			return report
		}
		report.DeadEvents = append(report.DeadEvents, summary)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		report.Message = fmt.Sprintf("iterate dead-letter outbox events: %v", err)
		return report
	}
	rows.Close()

	var deadJobs int64
	for _, count := range report.Jobs {
		if count.State == StateDead {
			deadJobs += count.Count
		}
	}
	var deadEvents int64
	for _, count := range report.Outbox {
		if count.State == OutboxDead {
			deadEvents += count.Count
		}
	}
	if deadJobs > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d dead-letter job(s) require inspection", deadJobs))
	}
	if deadEvents > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d dead-letter outbox event(s) require inspection", deadEvents))
	}
	if report.ExpiredJobLeases > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d expired job lease(s) await recovery", report.ExpiredJobLeases))
	}
	if report.ExpiredOutboxLeases > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d expired outbox lease(s) await recovery", report.ExpiredOutboxLeases))
	}
	if report.InconsistentJobAttempts > 0 {
		report.Message = fmt.Sprintf("%d running attempt(s) have no matching live job lease", report.InconsistentJobAttempts)
		return report
	}
	if len(report.Warnings) > 0 {
		report.Status = "warning"
	} else {
		report.Status = "ok"
	}
	return report
}

// WriteDoctorText prints a compact operator snapshot without payloads, keys,
// coordinates, or other potentially private job input.
func WriteDoctorText(writer io.Writer, report DoctorReport) error {
	if _, err := fmt.Fprintf(writer, "Jobs doctor: %s\n", report.Status); err != nil {
		return err
	}
	for _, count := range report.Jobs {
		if _, err := fmt.Fprintf(writer, "jobs %s/%s: %d\n", count.Queue, count.State, count.Count); err != nil {
			return err
		}
	}
	for _, count := range report.Outbox {
		if _, err := fmt.Fprintf(writer, "outbox %s: %d\n", count.State, count.Count); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(writer, "expired leases: jobs=%d outbox=%d\n",
		report.ExpiredJobLeases, report.ExpiredOutboxLeases); err != nil {
		return err
	}
	for _, warning := range report.Warnings {
		if _, err := fmt.Fprintf(writer, "warning: %s\n", warning); err != nil {
			return err
		}
	}
	for _, dead := range report.DeadJobs {
		if _, err := fmt.Fprintf(writer, "dead job %s %s/%s attempts=%d code=%s\n",
			dead.ID, dead.Queue, dead.Kind, dead.Attempts, dead.ErrorCode); err != nil {
			return err
		}
	}
	for _, dead := range report.DeadEvents {
		if _, err := fmt.Fprintf(writer, "dead outbox %d %s attempts=%d code=%s\n",
			dead.ID, dead.Topic, dead.Attempts, dead.ErrorCode); err != nil {
			return err
		}
	}
	if report.Message != "" {
		_, err := fmt.Fprintf(writer, "error: %s\n", report.Message)
		return err
	}
	return nil
}
