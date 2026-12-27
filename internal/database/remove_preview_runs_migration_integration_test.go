//go:build integration

package database

import (
	"context"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

// Work of the removed runs may be waiting or running when the server is
// updated. No worker would take it, so it must not stay open.
func TestMigration106CancelsOnlyTheWorkOfPreviewRuns(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := Open(ctx, testpg.Empty(t), PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := applyMigrationsThrough(ctx, pool, 105); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.jobs(queue,kind) VALUES
			('media','media.derivative_backfill'),('media','media.derivative'),('source','media.derivative_backfill');
		WITH job AS (
			INSERT INTO carlina.jobs(queue,kind,state,attempt_count,lease_owner,lease_token,lease_expires_at,started_at)
			VALUES('media','media.derivative_backfill','running',1,'worker',gen_random_uuid(),clock_timestamp()+interval '1 hour',clock_timestamp())
			RETURNING job_id,lease_owner,lease_token)
		INSERT INTO carlina.job_attempts(job_id,attempt_number,worker_id,lease_token,status)
		SELECT job_id,1,lease_owner,lease_token,'running' FROM job`); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyMigrationsWithPhases(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}
	var cancelled, untouched, attempts int
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM carlina.jobs WHERE queue='media' AND kind='media.derivative_backfill' AND state='cancelled' AND lease_token IS NULL AND finished_at IS NOT NULL),
		(SELECT count(*) FROM carlina.jobs WHERE state='queued'),
		(SELECT count(*) FROM carlina.job_attempts WHERE status='cancelled' AND finished_at IS NOT NULL)`).Scan(&cancelled, &untouched, &attempts); err != nil {
		t.Fatal(err)
	}
	if cancelled != 2 || untouched != 2 || attempts != 1 {
		t.Fatalf("cancelled=%d untouched=%d attempts=%d, want 2, 2 and 1", cancelled, untouched, attempts)
	}
}
