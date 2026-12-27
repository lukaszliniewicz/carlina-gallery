//go:build integration

package upload

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/color"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

type inspectionLeaseFixture struct {
	ctx     context.Context
	pool    *pgxpool.Pool
	catalog *catalog.Repository
	jobs    *jobs.Repository
	uploads *Repository
	actor   identity.Session
	upload  Status
	claimed jobs.Job
}

func newInspectionLeaseFixture(t *testing.T) inspectionLeaseFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	queue, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.NewWithJobs(pool, queue)
	if err != nil {
		t.Fatal(err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	key := "lease.originals." + suffix
	var storeID string
	if err = pool.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, key).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	libraryID, err := testsupport.InsertLibrary(ctx, pool, "lease."+suffix, "Inspection recovery fixture", storeID, "")
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewLocalStore(key, filepath.Join(t.TempDir(), "originals"))
	if err != nil {
		t.Fatal(err)
	}
	ingestor, err := catalog.NewIngestor(cat, store)
	if err != nil {
		t.Fatal(err)
	}
	uploads, err := NewWithOptions(pool, ingestor, Options{})
	if err != nil {
		t.Fatal(err)
	}
	actor := insertUploadUserSession(t, ctx, pool, "lease-owner."+suffix, 1, false)
	if _, err = pool.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,state,location_precision,membership_revision,created_by) VALUES($1::uuid,$2::uuid,'owner','active','exact',1,$2::uuid)`, libraryID, actor.User.ID); err != nil {
		t.Fatal(err)
	}
	created, err := uploads.CreateManaged(ctx, actor, CreateManagedRequest{
		MaximumBytes:  1 << 20,
		DestinationID: managedDestinationID(libraryID), Filename: "lease.png", DeclaredMedia: "image/png",
		IdempotencyKey: "lease-upload-" + suffix, RequestID: "lease-test-" + suffix,
	}, bytes.NewReader(uploadPNGFixture(t, color.NRGBA{R: 32, G: 96, B: 192, A: 255})))
	if err != nil || created.State != StateInspecting {
		t.Fatalf("managed admission state=%q error=%v", created.State, err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET priority=32767 WHERE job_id=$1::uuid`, created.JobID); err != nil {
		t.Fatal(err)
	}
	claimed, found, err := queue.ClaimKind(ctx, "media", "media.inspect", "lease-fixture-"+suffix)
	if err != nil || !found || claimed.ID != created.JobID {
		t.Fatalf("claim exact fixture found=%t matches=%t error=%v", found, claimed.ID == created.JobID, err)
	}
	f := inspectionLeaseFixture{ctx, pool, cat, queue, uploads, actor, created, claimed}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		job, err := queue.Get(cleanup, claimed.ID)
		if err != nil {
			t.Errorf("read fixture cleanup state: %v", err)
			return
		}
		if job.State == jobs.StateRunning {
			if job.LeaseExpiresAt != nil && job.LeaseExpiresAt.After(time.Now()) {
				_, err = cat.FailInspection(cleanup, job.CurrentLease(), media.InspectionVersion, jobs.Failure{Code: "test.cleanup", Message: "synthetic fixture cleanup"})
			} else {
				_, err = queue.RequestCancellation(cleanup, claimed.ID)
				if err == nil {
					_, err = cat.ReapExpiredInspections(cleanup, 100)
				}
			}
		} else if job.State == jobs.StateQueued {
			_, err = queue.RequestCancellation(cleanup, claimed.ID)
		}
		if err != nil {
			t.Errorf("terminal fixture cleanup: %v", err)
		}
	})
	return f
}

func TestManagedInspectionLeaseExhaustionRecoveryPostgreSQL(t *testing.T) {
	f := newInspectionLeaseFixture(t)
	if _, err := f.pool.Exec(f.ctx, `UPDATE carlina.jobs SET failure_count=max_attempts-1,lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, f.claimed.ID); err != nil {
		t.Fatal(err)
	}
	count, err := f.catalog.ReapExpiredInspections(f.ctx, 10)
	if err != nil || count != 1 {
		t.Fatalf("recovery count=%d error=%v", count, err)
	}
	job, err := f.jobs.Get(f.ctx, f.claimed.ID)
	if err != nil || job.State != jobs.StateDead {
		t.Fatalf("recovered job state=%q error=%v", job.State, err)
	}
	var revisionState string
	if err = f.pool.QueryRow(f.ctx, `SELECT state FROM carlina.asset_revisions WHERE revision_id=$1::uuid`, f.upload.RevisionID).Scan(&revisionState); err != nil {
		t.Fatal(err)
	}
	status, err := f.uploads.Get(f.ctx, f.actor, f.upload.UploadID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("after exhausted lease: job=%s revision=%s upload=%s", job.State, revisionState, status.State)
	if revisionState != "failed" || status.State != StateFailed {
		t.Fatalf("terminal recovery left revision=%s upload=%s; want failed/failed", revisionState, status.State)
	}
}

func (f inspectionLeaseFixture) expire(t *testing.T, exhausted bool) {
	t.Helper()
	query := `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`
	if exhausted {
		query = `UPDATE carlina.jobs SET failure_count=max_attempts-1,lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`
	}
	if _, err := f.pool.Exec(f.ctx, query, f.claimed.ID); err != nil {
		t.Fatal(err)
	}
}

func (f inspectionLeaseFixture) assertStates(t *testing.T, jobState jobs.State, revisionState, uploadState string) {
	t.Helper()
	job, err := f.jobs.Get(f.ctx, f.claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	var state string
	if err = f.pool.QueryRow(f.ctx, `SELECT state FROM carlina.asset_revisions WHERE revision_id=$1::uuid`, f.upload.RevisionID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	status, err := f.uploads.Get(f.ctx, f.actor, f.upload.UploadID)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != jobState || state != revisionState || status.State != uploadState {
		t.Fatalf("states=%s/%s/%s, want %s/%s/%s", job.State, state, status.State, jobState, revisionState, uploadState)
	}
}

func inspectionLeaseResult() media.Inspection {
	return media.Inspection{Version: media.InspectionVersion, SourceWidth: 2, SourceHeight: 2, Width: 2, Height: 2, Orientation: 1}
}

func TestManagedInspectionLeaseRecoveryPostgreSQL(t *testing.T) {
	t.Run("live lease and original remain unchanged", func(t *testing.T) {
		f := newInspectionLeaseFixture(t)
		var beforeHash string
		if err := f.pool.QueryRow(f.ctx, `SELECT sha256 FROM carlina.asset_revisions WHERE revision_id=$1::uuid`, f.upload.RevisionID).Scan(&beforeHash); err != nil {
			t.Fatal(err)
		}
		if n, err := f.catalog.ReapExpiredInspections(f.ctx, 10); err != nil || n != 0 {
			t.Fatalf("live recovery=%d,%v", n, err)
		}
		f.assertStates(t, jobs.StateRunning, "pending_metadata", StateInspecting)
		job, err := f.jobs.Get(f.ctx, f.claimed.ID)
		if err != nil {
			t.Fatal(err)
		}
		var afterHash string
		if err = f.pool.QueryRow(f.ctx, `SELECT sha256 FROM carlina.asset_revisions WHERE revision_id=$1::uuid`, f.upload.RevisionID).Scan(&afterHash); err != nil {
			t.Fatal(err)
		}
		if job.LeaseToken != f.claimed.LeaseToken || job.LeaseExpiresAt == nil || !job.LeaseExpiresAt.Equal(*f.claimed.LeaseExpiresAt) || beforeHash != afterHash {
			t.Fatal("live lease or original changed")
		}
	})
	t.Run("retry fences old attempt and fresh attempt publishes once", func(t *testing.T) {
		f := newInspectionLeaseFixture(t)
		target, err := f.catalog.LoadInspectionTarget(f.ctx, f.claimed.CurrentLease(), f.upload.RevisionID)
		if err != nil {
			t.Fatal(err)
		}
		f.expire(t, false)
		if n, err := f.catalog.ReapExpiredInspections(f.ctx, 10); err != nil || n != 1 {
			t.Fatalf("retry recovery=%d,%v", n, err)
		}
		f.assertStates(t, jobs.StateQueued, "pending_metadata", StateInspecting)
		if _, err = f.catalog.CompleteInspection(f.ctx, f.claimed.CurrentLease(), target, inspectionLeaseResult(), previews.Finished{}); !errors.Is(err, jobs.ErrLeaseLost) {
			t.Fatalf("stale completion error=%v", err)
		}
		var facts int
		if err = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM carlina.asset_revision_date_facts WHERE revision_id=$1::uuid`, f.upload.RevisionID).Scan(&facts); err != nil || facts != 0 {
			t.Fatalf("stale attempt facts=%d,%v", facts, err)
		}
		if _, err = f.pool.Exec(f.ctx, `UPDATE carlina.jobs SET available_at=clock_timestamp() WHERE job_id=$1::uuid`, f.claimed.ID); err != nil {
			t.Fatal(err)
		}
		next, found, err := f.jobs.ClaimKind(f.ctx, "media", "media.inspect", "lease-fresh")
		if err != nil || !found || next.ID != f.claimed.ID || next.LeaseToken == f.claimed.LeaseToken {
			t.Fatalf("fresh claim found=%t matches=%t error=%v", found, next.ID == f.claimed.ID, err)
		}
		if _, err = f.catalog.CompleteInspection(f.ctx, next.CurrentLease(), target, inspectionLeaseResult(), previews.Finished{}); err != nil {
			t.Fatal(err)
		}
		f.assertStates(t, jobs.StateSucceeded, "ready", StateReady)
		if _, err = f.catalog.CompleteInspection(f.ctx, next.CurrentLease(), target, inspectionLeaseResult(), previews.Finished{}); !errors.Is(err, jobs.ErrLeaseLost) {
			t.Fatalf("duplicate completion error=%v", err)
		}
	})
	t.Run("competing reapers recover one exact exhausted lease", func(t *testing.T) {
		f := newInspectionLeaseFixture(t)
		sentinel, err := f.jobs.Enqueue(f.ctx, jobs.EnqueueRequest{Queue: "media", Kind: "test.sentinel", IdempotencyKey: "lease-sentinel-" + f.claimed.ID})
		if err != nil {
			t.Fatal(err)
		}
		other, found, err := f.jobs.ClaimKind(f.ctx, "media", "test.sentinel", "lease-sentinel")
		if err != nil || !found || other.ID != sentinel.Job.ID {
			t.Fatal("claim isolated unrelated sentinel")
		}
		if _, err = f.pool.Exec(f.ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, other.ID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := f.jobs.RequestCancellation(ctx, other.ID); err != nil {
				t.Errorf("cancel sentinel: %v", err)
			}
			if _, err := f.jobs.ReapExpiredJobs(ctx); err != nil {
				t.Errorf("reap sentinel: %v", err)
			}
		})
		f.expire(t, true)
		type result struct {
			count int
			err   error
		}
		results := make(chan result, 2)
		start := make(chan struct{})
		for range 2 {
			go func() { <-start; n, err := f.catalog.ReapExpiredInspections(f.ctx, 10); results <- result{n, err} }()
		}
		close(start)
		total := 0
		for range 2 {
			r := <-results
			if r.err != nil {
				t.Fatal(r.err)
			}
			total += r.count
		}
		if total != 1 {
			t.Fatalf("committed recoveries=%d, want 1", total)
		}
		f.assertStates(t, jobs.StateDead, "failed", StateFailed)
		preserved, err := f.jobs.Get(f.ctx, other.ID)
		if err != nil || preserved.State != jobs.StateRunning || preserved.LeaseToken != other.LeaseToken {
			t.Fatal("inspection recovery changed unrelated expired job")
		}
	})
	t.Run("terminal revision failure rolls back job recovery", func(t *testing.T) {
		f := newInspectionLeaseFixture(t)
		f.expire(t, true)
		statement := fmt.Sprintf(`ALTER TABLE carlina.asset_revisions ADD CONSTRAINT inspection_lease_failure_guard CHECK(revision_id<>'%s'::uuid OR state<>'failed') NOT VALID`, f.upload.RevisionID)
		if _, err := f.pool.Exec(f.ctx, statement); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := f.pool.Exec(ctx, `ALTER TABLE carlina.asset_revisions DROP CONSTRAINT IF EXISTS inspection_lease_failure_guard`); err != nil {
				t.Errorf("remove fixture guard: %v", err)
			}
		})
		if n, err := f.catalog.ReapExpiredInspections(f.ctx, 10); err == nil || n != 0 {
			t.Fatalf("failed transaction=%d,%v", n, err)
		}
		f.assertStates(t, jobs.StateRunning, "pending_metadata", StateInspecting)
		var failures int
		if err := f.pool.QueryRow(f.ctx, `SELECT failure_count FROM carlina.jobs WHERE job_id=$1::uuid`, f.claimed.ID).Scan(&failures); err != nil || failures != int(f.claimed.MaxAttempts)-1 {
			t.Fatalf("rollback failure count=%d,%v", failures, err)
		}
	})
	t.Run("completion acquires job before revision", func(t *testing.T) {
		f := newInspectionLeaseFixture(t)
		target, err := f.catalog.LoadInspectionTarget(f.ctx, f.claimed.CurrentLease(), f.upload.RevisionID)
		if err != nil {
			t.Fatal(err)
		}
		blocker, err := f.pool.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = blocker.Rollback(context.Background()) }()
		if _, err = blocker.Exec(f.ctx, `SELECT job_id FROM carlina.jobs WHERE job_id=$1::uuid FOR UPDATE`, f.claimed.ID); err != nil {
			t.Fatal(err)
		}
		complete := make(chan error, 1)
		go func() {
			_, err := f.catalog.CompleteInspection(f.ctx, f.claimed.CurrentLease(), target, inspectionLeaseResult(), previews.Finished{})
			complete <- err
		}()
		deadline := time.Now().Add(5 * time.Second)
		for {
			var waiting bool
			if err = f.pool.QueryRow(f.ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%FROM carlina.jobs%' AND query LIKE '%FOR UPDATE%')`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("completion did not wait on the held job lock")
			}
			time.Sleep(10 * time.Millisecond)
		}
		probe, err := f.pool.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = probe.Exec(f.ctx, `SELECT revision_id FROM carlina.asset_revisions WHERE revision_id=$1::uuid FOR UPDATE NOWAIT`, f.upload.RevisionID)
		_ = probe.Rollback(f.ctx)
		if err != nil {
			t.Fatalf("completion locked revision before job: %v", err)
		}
		if err = blocker.Rollback(f.ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case err = <-complete:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("completion did not finish after releasing job")
		}
		f.assertStates(t, jobs.StateSucceeded, "ready", StateReady)
	})
}
