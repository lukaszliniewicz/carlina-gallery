//go:build integration

package database

import (
	"context"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

// A batch may be waiting or running when the server is updated, also one whose
// worker is gone. Nobody would take it, so it must not stay open. The photos it
// had already come to move on with jobs of their own.
func TestMigration151CancelsOnlyTheJobsOfBatches(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := Open(ctx, testpg.Empty(t), PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := applyMigrationsThrough(ctx, pool, 150); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.jobs(queue,kind) VALUES('source','source.mutation.batch'),('source','source.mutation');
		WITH job AS (
			INSERT INTO carlina.jobs(queue,kind,state,attempt_count,lease_owner,lease_token,lease_expires_at,started_at)
			SELECT 'source',kind,'running',1,'worker',gen_random_uuid(),clock_timestamp()-interval '1 minute',clock_timestamp()-interval '1 hour'
			FROM unnest(ARRAY['source.mutation.batch','source.mutation']) AS kind
			RETURNING job_id,lease_owner,lease_token)
		INSERT INTO carlina.job_attempts(job_id,attempt_number,worker_id,lease_token,status)
		SELECT job_id,1,lease_owner,lease_token,'running' FROM job`); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyMigrations(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var cancelled, untouched, cancelledAttempts, runningAttempts int
	var batchesRecovered, movesRecovered bool
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM carlina.jobs WHERE kind='source.mutation.batch' AND state='cancelled' AND lease_token IS NULL AND finished_at IS NOT NULL),
		(SELECT count(*) FROM carlina.jobs WHERE kind='source.mutation' AND state IN ('queued','running')),
		(SELECT count(*) FROM carlina.job_attempts WHERE status='cancelled' AND finished_at IS NOT NULL),
		(SELECT count(*) FROM carlina.job_attempts WHERE status='running'),
		EXISTS(SELECT FROM carlina.domain_recovered_job_kinds WHERE kind='source.mutation.batch'),
		EXISTS(SELECT FROM carlina.domain_recovered_job_kinds WHERE kind='source.mutation')`).Scan(
		&cancelled, &untouched, &cancelledAttempts, &runningAttempts, &batchesRecovered, &movesRecovered); err != nil {
		t.Fatal(err)
	}
	if cancelled != 2 || untouched != 2 || cancelledAttempts != 1 || runningAttempts != 1 {
		t.Fatalf("jobs: cancelled=%d untouched=%d, attempts: cancelled=%d running=%d, want 2, 2, 1 and 1",
			cancelled, untouched, cancelledAttempts, runningAttempts)
	}
	if batchesRecovered || !movesRecovered {
		t.Fatalf("recovered elsewhere: batches=%t moves=%t, want only moves", batchesRecovered, movesRecovered)
	}
}
