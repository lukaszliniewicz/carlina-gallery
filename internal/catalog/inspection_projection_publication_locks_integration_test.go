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
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestInspectionProjectionPublicationLockOrderPostgreSQL(t *testing.T) {
	ctx, pool := openProjectionPublicationLockDatabase(t)
	for _, recovery := range []bool{false, true} {
		t.Run(fmt.Sprintf("terminal recovery=%t waits for epoch without holding stage", recovery), func(t *testing.T) {
			fixture, prepared, stageID := newInspectionProjectionLockFixture(t, ctx, pool)
			if recovery {
				expirePublicationJob(t, ctx, pool, prepared.lease.JobID)
			}
			holder := holdPublicationRow(t, ctx, pool, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid FOR UPDATE`, fixture.LibraryID)
			done := startPublicationOperation(t, ctx, func(action context.Context) error {
				if recovery {
					count, err := prepared.repository.ReapExpiredInspections(action, 100)
					if err == nil && count != 1 {
						return fmt.Errorf("recovery count=%d, want1", count)
					}
					return err
				}
				_, err := prepared.repository.FailInspection(action, prepared.lease, media.InspectionVersion, jobs.Failure{Code: "media.test_terminal", Retryable: false})
				return err
			})
			waitPublicationBlockedBy(t, ctx, pool, holder)
			probePublicationRowAvailable(t, ctx, pool, `SELECT preparation_id FROM carlina.source_preparation_stage_projections WHERE preparation_id=$1::uuid FOR UPDATE NOWAIT`, stageID)
			// Source publication holds E before dirtying S. It must complete
			// while inspection settlement is still waiting for E.
			if _, err := holder.Exec(ctx, `UPDATE carlina.source_preparation_stage_projections SET dirty_generation=dirty_generation+1 WHERE preparation_id=$1::uuid`, stageID); err != nil {
				t.Fatal(err)
			}
			if err := holder.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			awaitPublicationOperation(t, ctx, done)
			assertInspectionPublicationState(t, ctx, pool, prepared, "dead", "failed")
			var failures int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.job_attempts WHERE job_id=$1::uuid AND status='failed'`, prepared.lease.JobID).Scan(&failures); err != nil || failures != 1 {
				t.Fatalf("terminal attempts=%d error=%v", failures, err)
			}
			var before, after int64
			if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&before); err != nil {
				t.Fatal(err)
			}
			if _, err := prepared.repository.FailInspection(ctx, prepared.lease, media.InspectionVersion, jobs.Failure{Code: "media.test_terminal"}); !errors.Is(err, jobs.ErrLeaseLost) {
				t.Fatalf("duplicate terminal settlement=%v", err)
			}
			if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&after); err != nil || before != after {
				t.Fatalf("duplicate settlement changed epoch: %d->%d error=%v", before, after, err)
			}
		})
	}

	for _, recovery := range []bool{false, true} {
		t.Run(fmt.Sprintf("library barrier precedes job recovery=%t", recovery), func(t *testing.T) {
			fixture, prepared, _ := newInspectionProjectionLockFixture(t, ctx, pool)
			if recovery {
				expirePublicationJob(t, ctx, pool, prepared.lease.JobID)
			}
			holder := holdPublicationRow(t, ctx, pool, `SELECT library_id FROM carlina.libraries WHERE library_id=$1::uuid FOR UPDATE`, fixture.LibraryID)
			done := startPublicationOperation(t, ctx, func(action context.Context) error {
				if recovery {
					_, err := prepared.repository.ReapExpiredInspections(action, 100)
					return err
				}
				_, err := prepared.repository.FailInspection(action, prepared.lease, media.InspectionVersion, jobs.Failure{Code: "media.test_terminal"})
				return err
			})
			waitPublicationBlockedBy(t, ctx, pool, holder)
			probePublicationRowAvailable(t, ctx, pool, `SELECT job_id FROM carlina.jobs WHERE job_id=$1::uuid FOR UPDATE NOWAIT`, prepared.lease.JobID)
			if err := holder.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			awaitPublicationOperation(t, ctx, done)
		})
	}

	for _, mode := range []string{"retry", "cancel", "stale", "expired", "recovery retry", "recovery cancel"} {
		t.Run(mode+" preserves pending revision", func(t *testing.T) {
			_, prepared, _ := newInspectionProjectionLockFixture(t, ctx, pool)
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

	t.Run("lease expires while waiting for epoch without publication", func(t *testing.T) {
		fixture, prepared, _ := newInspectionProjectionLockFixture(t, ctx, pool)
		if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()+interval '300 milliseconds' WHERE job_id=$1::uuid`, prepared.lease.JobID); err != nil {
			t.Fatal(err)
		}
		holder := holdPublicationRow(t, ctx, pool, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid FOR UPDATE`, fixture.LibraryID)
		done := startPublicationOperation(t, ctx, func(action context.Context) error {
			_, err := prepared.repository.FailInspection(action, prepared.lease, media.InspectionVersion, jobs.Failure{Code: "media.test_terminal"})
			if errors.Is(err, jobs.ErrLeaseLost) {
				return nil
			}
			return fmt.Errorf("expired-after-wait failure=%v", err)
		})
		waitPublicationBlockedBy(t, ctx, pool, holder)
		if _, err := holder.Exec(ctx, `SELECT pg_sleep(0.4)`); err != nil {
			t.Fatal(err)
		}
		if err := holder.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		awaitPublicationOperation(t, ctx, done)
		assertInspectionPublicationState(t, ctx, pool, prepared, "running", "pending_metadata")
	})

	t.Run("renewed recovery candidate has no effects", func(t *testing.T) {
		_, prepared, _ := newInspectionProjectionLockFixture(t, ctx, pool)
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

	t.Run("undated completion locks epoch before revision mutation", func(t *testing.T) {
		fixture, prepared, _ := newInspectionProjectionLockFixture(t, ctx, pool)
		holder := holdPublicationRow(t, ctx, pool, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid FOR UPDATE`, fixture.LibraryID)
		done := startPublicationOperation(t, ctx, func(action context.Context) error {
			_, err := prepared.repository.CompleteInspection(action, prepared.lease, prepared.target, media.Inspection{Version: media.InspectionVersion, SourceWidth: 32, SourceHeight: 24, Width: 32, Height: 24, Orientation: 1})
			return err
		})
		waitPublicationBlockedBy(t, ctx, pool, holder)
		probePublicationRowAvailable(t, ctx, pool, `SELECT revision_id FROM carlina.asset_revisions WHERE revision_id=$1::uuid FOR UPDATE NOWAIT`, prepared.target.RevisionID)
		if err := holder.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		awaitPublicationOperation(t, ctx, done)
		assertInspectionPublicationState(t, ctx, pool, prepared, "succeeded", "ready")
	})

	t.Run("missing epoch starts at zero without an invalidation", func(t *testing.T) {
		fixture, prepared, _ := newInspectionProjectionLockFixture(t, ctx, pool)
		if _, err := pool.Exec(ctx, `DELETE FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, fixture.LibraryID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET max_attempts=2 WHERE job_id=$1::uuid`, prepared.lease.JobID); err != nil {
			t.Fatal(err)
		}
		if _, err := prepared.repository.FailInspection(ctx, prepared.lease, media.InspectionVersion, jobs.Failure{Code: "media.test_retry", Retryable: true}); err != nil {
			t.Fatal(err)
		}
		var generation int64
		if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&generation); err != nil || generation != 0 {
			t.Fatalf("locking missing epoch generation=%d error=%v", generation, err)
		}
	})

	for _, payload := range []string{`{}`, `{"revision_id":17}`} {
		t.Run("unlinked inspection keeps job-only settlement "+payload, func(t *testing.T) {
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
			var before, after int64
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.library_derivative_preparation_execution_visibility_epochs`).Scan(&before); err != nil {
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
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.library_derivative_preparation_execution_visibility_epochs`).Scan(&after); err != nil || before != after {
				t.Fatalf("unlinked settlement changed epoch rows: %d->%d error=%v", before, after, err)
			}
		})
	}
}

func TestCompleteInspectionSourceAuthorityPrecedesProjectionEpochPostgreSQL(t *testing.T) {
	ctx, pool := openProjectionPublicationLockDatabase(t)
	for _, test := range []struct {
		name   string
		revoke bool
	}{
		{name: "normal source publication"},
		{name: "concurrent connector revocation", revoke: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, prepared, _ := newInspectionProjectionLockFixture(t, ctx, pool)
			// Different source bindings can share one connector account. A
			// source-cache publication holds that connector row before its
			// trigger updates the library epoch CompleteInspection also needs.
			holder := holdPublicationRow(
				t,
				ctx,
				pool,
				`SELECT connector_account_id FROM carlina.connector_accounts WHERE connector_account_id=$1::uuid FOR UPDATE`,
				fixture.ConnectorAccountID,
			)
			done := startPublicationOperation(t, ctx, func(action context.Context) error {
				_, err := prepared.repository.CompleteInspection(
					action,
					prepared.lease,
					prepared.target,
					media.Inspection{
						Version: media.InspectionVersion, SourceWidth: 32, SourceHeight: 24,
						Width: 32, Height: 24, Orientation: 1,
					},
				)
				return err
			})
			waitPublicationBlockedBy(t, ctx, pool, holder)
			probePublicationRowAvailable(
				t,
				ctx,
				pool,
				`SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid FOR UPDATE NOWAIT`,
				fixture.LibraryID,
			)

			if test.revoke {
				command, err := holder.Exec(ctx, `UPDATE carlina.connector_accounts
					SET state='revoked', revoked_at=clock_timestamp(), updated_at=clock_timestamp()
					WHERE connector_account_id=$1::uuid`, fixture.ConnectorAccountID)
				if err != nil || command.RowsAffected() != 1 {
					t.Fatalf("revoke connector rows=%d error=%v", command.RowsAffected(), err)
				}
			} else {
				command, err := holder.Exec(ctx, `UPDATE carlina.library_derivative_preparation_execution_visibility_epochs
					SET generation=generation+1 WHERE library_id=$1::uuid`, fixture.LibraryID)
				if err != nil || command.RowsAffected() != 1 {
					t.Fatalf("advance visibility epoch rows=%d error=%v", command.RowsAffected(), err)
				}
			}
			if err := holder.Commit(ctx); err != nil {
				t.Fatal(err)
			}

			if test.revoke {
				select {
				case err := <-done:
					if !errors.Is(err, ErrSourceAuthorityLost) {
						t.Fatalf("publication error=%v, want ErrSourceAuthorityLost", err)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				assertInspectionPublicationState(t, ctx, pool, prepared, "running", "pending_metadata")
				var inspectionVersion string
				var dateFacts int
				if err := pool.QueryRow(ctx, `SELECT COALESCE(revision.inspection_version, ''),
					(SELECT count(*) FROM carlina.asset_revision_date_facts AS fact
					 WHERE fact.revision_id=revision.revision_id)
					FROM carlina.asset_revisions AS revision
					WHERE revision.revision_id=$1::uuid`, prepared.target.RevisionID).Scan(
					&inspectionVersion, &dateFacts,
				); err != nil {
					t.Fatal(err)
				}
				if inspectionVersion != "" || dateFacts != 0 {
					t.Fatalf("revoked inspection published facts: version=%q date_facts=%d", inspectionVersion, dateFacts)
				}
			} else {
				awaitPublicationOperation(t, ctx, done)
				assertInspectionPublicationState(t, ctx, pool, prepared, "succeeded", "ready")
			}
		})
	}
}

func openProjectionPublicationLockDatabase(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	dsn := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	pool, err := database.Open(ctx, dsn, database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal("open isolated publication-lock fixture failed")
	}
	t.Cleanup(pool.Close)
	return ctx, pool
}

func newInspectionProjectionLockFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (catalogSourceVisibilityFixture, inspectionAuthorityPublication, string) {
	t.Helper()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, "publication-lock-"+suffix, "publication.lock."+suffix)
	prepared := prepareInspectionAuthorityPublication(t, ctx, pool, fixture, suffix, true)
	keepPublicationJobLiveOnCleanup(t, pool, prepared.lease.JobID)
	var scanID, stageID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.source_scans(source_grant_id,grant_revision,source_binding_id,authority_revision,selection_policy_id,selection_generation,selection_digest,pending_paths,started_by,state,completed_at)
		SELECT binding.source_binding_id,binding.authority_revision,binding.source_binding_id,binding.authority_revision,policy.policy_id,binding.selection_generation,policy.definition_digest,'{}'::text[],$2::uuid,'completed',clock_timestamp()
		FROM carlina.source_bindings binding JOIN carlina.source_selection_policies policy ON policy.policy_id=binding.active_policy_id WHERE binding.source_binding_id=$1::uuid RETURNING scan_id::text`, fixture.SourceGrantID, fixture.SourceOwnerID).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_objects SET seen_scan_id=$2::uuid WHERE source_object_id=$1::uuid`, fixture.SourceObjectID, scanID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&stageID); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"preparation_id": stageID, "run_revision": 1, "sequence": 1})
	if err != nil {
		t.Fatal(err)
	}
	job, err := prepared.repository.jobs.Enqueue(ctx, jobs.EnqueueRequest{Queue: "source", Kind: "source.prepare", Payload: payload, IdempotencyKey: "publication-stage-" + suffix})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.source_preparations(preparation_id,source_binding_id,scan_id,selection_policy_id,selection_generation,selection_digest,authority_revision,requested_by,prepare_job_id)
		SELECT $1::uuid,binding.source_binding_id,$2::uuid,policy.policy_id,binding.selection_generation,policy.definition_digest,binding.authority_revision,$3::uuid,$4::uuid
		FROM carlina.source_bindings binding JOIN carlina.source_selection_policies policy ON policy.policy_id=binding.active_policy_id WHERE binding.source_binding_id=$5::uuid`, stageID, scanID, fixture.SourceOwnerID, job.Job.ID, fixture.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	var current bool
	if err := pool.QueryRow(ctx, `SELECT carlina.source_preparation_stage_projection_is_current($1::uuid)`, stageID).Scan(&current); err != nil || !current {
		t.Fatalf("source stage fixture is not authoritative: current=%t error=%v", current, err)
	}
	return fixture, prepared, stageID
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

func probePublicationRowAvailable(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query, id string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, query, id); err != nil {
		t.Fatalf("publication waited while retaining an inverted row lock: %v", err)
	}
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
