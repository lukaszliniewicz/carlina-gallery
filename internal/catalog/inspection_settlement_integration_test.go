//go:build integration

package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
)

func TestInspectionSettlementPostgreSQL(t *testing.T) {
	ctx, pool := openInspectionAuthorityTestDatabase(t)
	for _, recovery := range []bool{false, true} {
		t.Run(fmt.Sprintf("terminal failure recovery=%t", recovery), func(t *testing.T) {
			_, prepared := newInspectionSettlementFixture(t, ctx, pool)
			if recovery {
				expirePublicationJob(t, ctx, pool, prepared.lease.JobID)
				if count, err := prepared.repository.ReapExpiredInspections(ctx, 100); err != nil || count != 1 {
					t.Fatalf("recovery count=%d error=%v", count, err)
				}
			} else if _, err := prepared.repository.FailInspection(ctx, prepared.lease, media.InspectionVersion, jobs.Failure{Code: "media.test_terminal", Retryable: false}); err != nil {
				t.Fatal(err)
			}
			assertInspectionPublicationState(t, ctx, pool, prepared, "dead", "failed")
			var failures int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.job_attempts WHERE job_id=$1::uuid AND status='failed'`, prepared.lease.JobID).Scan(&failures); err != nil || failures != 1 {
				t.Fatalf("terminal attempts=%d error=%v", failures, err)
			}
			if _, err := prepared.repository.FailInspection(ctx, prepared.lease, media.InspectionVersion, jobs.Failure{Code: "media.test_terminal"}); !errors.Is(err, jobs.ErrLeaseLost) {
				t.Fatalf("duplicate terminal settlement=%v", err)
			}
		})
	}

	for _, mode := range []string{"retry", "cancel", "stale", "expired", "recovery retry", "recovery cancel"} {
		t.Run(mode+" preserves pending revision", func(t *testing.T) {
			_, prepared := newInspectionSettlementFixture(t, ctx, pool)
			lease := prepared.lease
			want := "running"
			switch mode {
			case "retry", "recovery retry":
				if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET max_attempts=2 WHERE job_id=$1::uuid`, lease.JobID); err != nil {
					t.Fatal(err)
				}
				want = "queued"
			case "cancel", "recovery cancel":
				if _, err := prepared.repository.jobs.RequestCancellation(ctx, lease.JobID); err != nil {
					t.Fatal(err)
				}
				want = "cancelled"
			case "stale":
				lease.Token = "123e4567-e89b-42d3-a456-426614174099"
			case "expired":
				expirePublicationJob(t, ctx, pool, lease.JobID)
			}
			var err error
			if mode == "recovery retry" || mode == "recovery cancel" {
				expirePublicationJob(t, ctx, pool, lease.JobID)
				var count int
				count, err = prepared.repository.ReapExpiredInspections(ctx, 100)
				if err == nil && count != 1 {
					t.Fatalf("ordinary recovery count=%d, want1", count)
				}
			} else {
				_, err = prepared.repository.FailInspection(ctx, lease, media.InspectionVersion, jobs.Failure{Code: "media.test_retry", Retryable: true})
			}
			if mode == "stale" || mode == "expired" {
				if !errors.Is(err, jobs.ErrLeaseLost) {
					t.Fatalf("invalid live lease failure=%v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			assertInspectionPublicationState(t, ctx, pool, prepared, want, "pending_metadata")
			job, err := prepared.repository.jobs.Get(ctx, prepared.lease.JobID)
			wantFailures := int16(0)
			if mode == "retry" || mode == "recovery retry" {
				wantFailures = 1
			}
			if err != nil || job.AttemptCount != 1 || job.FailureCount != wantFailures {
				t.Fatalf("inspection retry accounting attempts=%d failures=%d error=%v", job.AttemptCount, job.FailureCount, err)
			}
		})
	}

	t.Run("renewed recovery candidate has no effects", func(t *testing.T) {
		_, prepared := newInspectionSettlementFixture(t, ctx, pool)
		expirePublicationJob(t, ctx, pool, prepared.lease.JobID)
		holder := holdPublicationRow(t, ctx, pool, `SELECT job_id FROM carlina.jobs WHERE job_id=$1::uuid FOR UPDATE`, prepared.lease.JobID)
		if _, err := holder.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()+interval '1 hour' WHERE job_id=$1::uuid`, prepared.lease.JobID); err != nil {
			t.Fatal(err)
		}
		done := startPublicationOperation(t, ctx, func(action context.Context) error {
			count, err := prepared.repository.ReapExpiredInspections(action, 100)
			if err == nil && count != 0 {
				return fmt.Errorf("renewed recovery count=%d, want0", count)
			}
			return err
		})
		waitPublicationBlockedBy(t, ctx, pool, holder)
		if err := holder.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		awaitPublicationOperation(t, ctx, done)
		assertInspectionPublicationState(t, ctx, pool, prepared, "running", "pending_metadata")
	})

	for _, payload := range []string{`{}`, `{"revision_id":17}`} {
		t.Run("inspection without a photo settles only its job "+payload, func(t *testing.T) {
			repository, err := New(pool)
			if err != nil {
				t.Fatal(err)
			}
			job, err := repository.jobs.Enqueue(ctx, jobs.EnqueueRequest{Queue: "media", Kind: "media.inspect", Payload: json.RawMessage(payload), MaxAttempts: 1})
			if err != nil {
				t.Fatal(err)
			}
			claimed, err := claimCatalogJobByID(ctx, pool, repository.jobs, job.Job.ID, "media", "media.inspect", "unlinked-publication", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if payload == `{}` {
				if _, err := repository.FailInspection(ctx, claimed.CurrentLease(), media.InspectionVersion, jobs.Failure{Code: "media.test_unlinked"}); err != nil {
					t.Fatal(err)
				}
			} else {
				expirePublicationJob(t, ctx, pool, claimed.ID)
				if count, err := repository.ReapExpiredInspections(ctx, 100); err != nil || count != 1 {
					t.Fatalf("unlinked recovery count=%d error=%v", count, err)
				}
			}
			if settled, err := repository.jobs.Get(ctx, claimed.ID); err != nil || settled.State != jobs.StateDead {
				t.Fatalf("unlinked settlement=%s error=%v", settled.State, err)
			}
		})
	}
}

// A folder that is disconnected while the inspection waits for it must win:
// nothing that was read through it may be published afterwards.
func TestCompleteInspectionChecksSourceAuthorityAfterWaitingPostgreSQL(t *testing.T) {
	ctx, pool := openInspectionAuthorityTestDatabase(t)
	for _, revoke := range []bool{false, true} {
		t.Run(fmt.Sprintf("folder disconnected=%t", revoke), func(t *testing.T) {
			fixture, prepared := newInspectionSettlementFixture(t, ctx, pool)
			holder := holdPublicationRow(t, ctx, pool, `SELECT source_binding_id FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, fixture.SourceGrantID)
			done := startPublicationOperation(t, ctx, func(action context.Context) error {
				_, err := prepared.repository.CompleteInspection(action, prepared.lease, prepared.target, media.Inspection{
					Version: media.InspectionVersion, SourceWidth: 32, SourceHeight: 24, Width: 32, Height: 24, Orientation: 1,
				}, previews.Finished{})
				if revoke {
					if errors.Is(err, ErrSourceAuthorityLost) {
						return nil
					}
					return fmt.Errorf("publication error=%w, want ErrSourceAuthorityLost", err)
				}
				return err
			})
			waitPublicationBlockedBy(t, ctx, pool, holder)
			if revoke {
				if _, err := holder.Exec(ctx, `UPDATE carlina.source_grants
					SET state='revoked', revoked_at=clock_timestamp(), updated_at=clock_timestamp()
					WHERE source_grant_id=$1::uuid`, fixture.SourceGrantID); err != nil {
					t.Fatal(err)
				}
			}
			if err := holder.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			awaitPublicationOperation(t, ctx, done)
			if !revoke {
				assertInspectionPublicationState(t, ctx, pool, prepared, "succeeded", "ready")
				return
			}
			assertInspectionPublicationState(t, ctx, pool, prepared, "running", "pending_metadata")
			var inspectionVersion string
			var dateFacts int
			if err := pool.QueryRow(ctx, `SELECT COALESCE(revision.inspection_version, ''),
				(SELECT count(*) FROM carlina.asset_revision_date_facts AS fact WHERE fact.revision_id=revision.revision_id)
				FROM carlina.asset_revisions AS revision WHERE revision.revision_id=$1::uuid`, prepared.target.RevisionID).Scan(&inspectionVersion, &dateFacts); err != nil {
				t.Fatal(err)
			}
			if inspectionVersion != "" || dateFacts != 0 {
				t.Fatalf("revoked inspection published facts: version=%q date_facts=%d", inspectionVersion, dateFacts)
			}
		})
	}
}

func newInspectionSettlementFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (catalogSourceVisibilityFixture, inspectionAuthorityPublication) {
	t.Helper()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, "settlement-"+suffix, "settlement."+suffix)
	prepared := prepareInspectionAuthorityPublication(t, ctx, pool, fixture, suffix, true)
	keepPublicationJobLiveOnCleanup(t, pool, prepared.lease.JobID)
	return fixture, prepared
}

func holdPublicationRow(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query, id string) pgx.Tx {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(ctx, query, id); err != nil {
		t.Fatal(err)
	}
	return tx
}

func waitPublicationBlockedBy(t *testing.T, ctx context.Context, pool *pgxpool.Pool, holder pgx.Tx) {
	t.Helper()
	var pid int32
	if err := holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		var waiting bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("publication did not reach its held-lock barrier")
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func startPublicationOperation(t *testing.T, ctx context.Context, action func(context.Context) error) <-chan error {
	t.Helper()
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- action(bounded) }()
	return done
}

func awaitPublicationOperation(t *testing.T, ctx context.Context, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func expirePublicationJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, jobID string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid AND state='running'`, jobID); err != nil {
		t.Fatal(err)
	}
}

func keepPublicationJobLiveOnCleanup(t *testing.T, pool *pgxpool.Pool, jobID string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()+interval '1 day' WHERE job_id=$1::uuid AND state='running'`, jobID); err != nil {
			t.Errorf("retain exact fixture lease outside other recovery scopes: %v", err)
		}
	})
}

func assertInspectionPublicationState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, prepared inspectionAuthorityPublication, wantJob, wantRevision string) {
	t.Helper()
	var jobState, revisionState string
	if err := pool.QueryRow(ctx, `SELECT job.state,revision.state FROM carlina.jobs job JOIN carlina.asset_revisions revision ON revision.inspection_job_id=job.job_id WHERE job.job_id=$1::uuid`, prepared.lease.JobID).Scan(&jobState, &revisionState); err != nil || jobState != wantJob || revisionState != wantRevision {
		t.Fatalf("inspection state=%s/%s want=%s/%s error=%v", jobState, revisionState, wantJob, wantRevision, err)
	}
}
