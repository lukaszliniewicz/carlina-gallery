//go:build integration

package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

func TestExecutionProjectionPublicationLockOrderPostgreSQL(t *testing.T) {
	ctx, pool := openProjectionPublicationLockDatabase(t)
	t.Run("restarted epoch locks first-page binding before projection", func(t *testing.T) {
		suffix := fmt.Sprintf("projection-restart-%d", time.Now().UnixNano())
		fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, "projection.restart."+suffix)
		if _, err := pool.Exec(ctx, `DELETE FROM carlina.derivatives WHERE derivative_id=$1::uuid`, fixture.SourceDerivativeID); err != nil {
			t.Fatal(err)
		}
		ensureSchema57SourceSelectionIncluded(t, ctx, pool, fixture)
		secondBinding := insertExecutionRestartSibling(t, ctx, pool, fixture, suffix)
		repository, err := New(pool)
		if err != nil {
			t.Fatal(err)
		}
		actor := insertSchema56Actor(t, ctx, pool, fixture.LibraryID, "owner", suffix)
		runID := startAndDrainSchema57Run(t, ctx, pool, repository, actor, fixture.LibraryID, 0, suffix)
		var firstOrdinal, laterOrdinal int64
		if err := pool.QueryRow(ctx, `SELECT min(ordinal) FILTER(WHERE source_binding_id=$2::uuid),min(ordinal) FILTER(WHERE source_binding_id=$3::uuid) FROM carlina.library_derivative_preparation_work_items WHERE run_id=$1::uuid AND classification='scheduled'`, runID, fixture.SourceGrantID, secondBinding).Scan(&firstOrdinal, &laterOrdinal); err != nil || firstOrdinal <= 0 || laterOrdinal <= firstOrdinal {
			t.Fatalf("restart fixture ordinals=%d/%d error=%v", firstOrdinal, laterOrdinal, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, fixture.ManagedAssetID); err != nil {
			t.Fatal(err)
		}
		job := claimSchema57Projection(t, ctx, pool, runID, suffix)
		keepPublicationJobLiveOnCleanup(t, pool, job.ID)
		checkpoint, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = checkpoint.Rollback(context.Background()) }()
		// Use the real heartbeat proof required for mutable projection state;
		// retain an older observed generation and a nonzero prior checkpoint.
		if _, err := repository.jobs.HeartbeatTx(ctx, checkpoint, job.CurrentLease(), json.RawMessage(`{"phase":"restart_checkpoint"}`)); err != nil {
			t.Fatal(err)
		}
		if _, err := checkpoint.Exec(ctx, `UPDATE carlina.library_derivative_preparation_execution_states SET cursor_ordinal=$2,projection_lease_token=$3::uuid WHERE run_id=$1::uuid`, runID, firstOrdinal, job.LeaseToken); err != nil {
			t.Fatal(err)
		}
		if err := checkpoint.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		var restarting bool
		if err := pool.QueryRow(ctx, `SELECT projection.observed_visibility_generation<>epoch.generation FROM carlina.library_derivative_preparation_execution_states projection JOIN carlina.library_derivative_preparation_execution_visibility_epochs epoch USING(library_id) WHERE projection.run_id=$1::uuid`, runID).Scan(&restarting); err != nil || !restarting {
			t.Fatalf("fixture is not a restarted epoch: %t error=%v", restarting, err)
		}
		holder := holdPublicationRow(t, ctx, pool, `SELECT source_binding_id FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, fixture.SourceGrantID)
		done := startPublicationOperation(t, ctx, func(action context.Context) error {
			_, err := repository.ProcessDerivativePreparationExecutionProjection(action, job)
			return err
		})
		waitPublicationBlockedBy(t, ctx, pool, holder)
		probePublicationRowAvailable(t, ctx, pool, `SELECT run_id FROM carlina.library_derivative_preparation_execution_states WHERE run_id=$1::uuid FOR UPDATE NOWAIT`, runID)
		if err := holder.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		awaitPublicationOperation(t, ctx, done)
		var state string
		var queued, superseded int64
		if err := pool.QueryRow(ctx, `SELECT projection.state,COALESCE(sum(shard.queued_count),0),COALESCE(sum(shard.superseded_count),0) FROM carlina.library_derivative_preparation_execution_states projection LEFT JOIN carlina.library_derivative_preparation_execution_shards shard USING(run_id) WHERE projection.run_id=$1::uuid GROUP BY projection.state`, runID).Scan(&state, &queued, &superseded); err != nil || state != "clean" || queued != 2 || superseded != 1 {
			t.Fatalf("restarted projection=%s queued=%d superseded=%d error=%v", state, queued, superseded, err)
		}
	})
	for _, test := range []struct {
		operation string
		held      string
		probe     string
	}{{"process", "job", "projection"}, {"process", "projection", "epoch"}, {"failure", "epoch", "projection"}, {"failure", "projection", "job"}, {"recovery", "job", "projection"}, {"recovery", "epoch", "projection"}} {
		t.Run(test.operation+" held "+test.held+" leaves "+test.probe+" ordered", func(t *testing.T) {
			repository, job, libraryID, runID := newExecutionPublicationLockFixture(t, ctx, pool)
			if test.operation == "recovery" {
				expirePublicationJob(t, ctx, pool, job.ID)
			}
			holderQuery, holderID := executionPublicationLockRow(test.held, job.ID, libraryID, runID)
			holder := holdPublicationRow(t, ctx, pool, holderQuery+" FOR UPDATE", holderID)
			done := startPublicationOperation(t, ctx, func(action context.Context) error {
				switch test.operation {
				case "process":
					_, err := repository.ProcessDerivativePreparationExecutionProjection(action, job)
					return err
				case "failure":
					_, err := repository.FailDerivativePreparationExecutionProjection(action, job, jobs.Failure{Code: "projection.test_terminal"})
					return err
				default:
					count, err := repository.ReapExpiredDerivativePreparationExecutionProjections(action, 100)
					if err == nil && count != 1 {
						return fmt.Errorf("projection recovery count=%d, want1", count)
					}
					return err
				}
			})
			waitPublicationBlockedBy(t, ctx, pool, holder)
			probeQuery, probeID := executionPublicationLockRow(test.probe, job.ID, libraryID, runID)
			if test.operation == "failure" && test.held == "projection" {
				// Waiting for P must retain J and E, rather than acquiring E
				// after P when terminal settlement queues its successor.
				assertExecutionPublicationRowLocked(t, ctx, pool, probeQuery, probeID)
				epochQuery, epochID := executionPublicationLockRow("epoch", job.ID, libraryID, runID)
				assertExecutionPublicationRowLocked(t, ctx, pool, epochQuery, epochID)
			} else {
				probePublicationRowAvailable(t, ctx, pool, probeQuery+" FOR UPDATE NOWAIT", probeID)
			}
			if err := holder.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			awaitPublicationOperation(t, ctx, done)
			if test.operation != "process" {
				var current string
				if err := pool.QueryRow(ctx, `SELECT projection_job_id::text FROM carlina.library_derivative_preparation_execution_states WHERE run_id=$1::uuid`, runID).Scan(&current); err != nil || current == job.ID {
					t.Fatalf("terminal projection did not select a successor: error=%v", err)
				}
			}
		})
	}

	for _, recovery := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing-domain recovery=%t remains job-only", recovery), func(t *testing.T) {
			repository, err := New(pool)
			if err != nil {
				t.Fatal(err)
			}
			var libraryID, runID string
			if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text,gen_random_uuid()::text`).Scan(&libraryID, &runID); err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(derivativePreparationExecutionProjectionPayload{LibraryID: libraryID, RunID: runID, Epoch: 1})
			if err != nil {
				t.Fatal(err)
			}
			enqueued, err := repository.jobs.Enqueue(ctx, jobs.EnqueueRequest{Queue: "media", Kind: DerivativePreparationExecutionProjectionJobKind, Payload: payload, MaxAttempts: 1})
			if err != nil {
				t.Fatal(err)
			}
			job, err := claimCatalogJobByID(ctx, pool, repository.jobs, enqueued.Job.ID, "media", DerivativePreparationExecutionProjectionJobKind, "missing-projection", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if recovery {
				expirePublicationJob(t, ctx, pool, job.ID)
				if count, err := repository.ReapExpiredDerivativePreparationExecutionProjections(ctx, 100); err != nil || count != 1 {
					t.Fatalf("missing-domain recovery count=%d error=%v", count, err)
				}
			} else if _, err := repository.FailDerivativePreparationExecutionProjection(ctx, job, jobs.Failure{Code: "projection.test_terminal"}); err != nil {
				t.Fatal(err)
			}
			var epochs int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, libraryID).Scan(&epochs); err != nil || epochs != 0 {
				t.Fatalf("orphan settlement created epoch=%d error=%v", epochs, err)
			}
		})
	}
}

func insertExecutionRestartSibling(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture catalogSourceVisibilityFixture, suffix string) string {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var storeID, bindingID, scanID, objectID string
	if err := tx.QueryRow(ctx, `SELECT original_store_id::text FROM carlina.libraries WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.source_grants(connector_account_id,library_id,root_path) VALUES($1::uuid,$2::uuid,'/Sibling') RETURNING source_grant_id::text`, fixture.ConnectorAccountID, fixture.LibraryID).Scan(&bindingID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.source_scans(source_grant_id,grant_revision,source_binding_id,authority_revision,selection_policy_id,selection_generation,selection_digest,pending_paths,started_by,state,completed_at)
		SELECT binding.source_binding_id,binding.authority_revision,binding.source_binding_id,binding.authority_revision,policy.policy_id,binding.selection_generation,policy.definition_digest,'{}'::text[],$2::uuid,'completed',clock_timestamp()
		FROM carlina.source_bindings binding JOIN carlina.source_selection_policies policy ON policy.policy_id=binding.active_policy_id WHERE binding.source_binding_id=$1::uuid RETURNING scan_id::text`, bindingID, fixture.SourceOwnerID).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.source_objects(source_grant_id,source_binding_id,connector_account_id,library_id,external_id,identity_kind,path,name,is_collection,media_type,etag,content_length,seen_scan_id)
		VALUES($1::uuid,$1::uuid,$2::uuid,$3::uuid,$4,'fileid','/Sibling/sibling.jpg','sibling.jpg',false,'image/jpeg','"catalog-v1"',128,$5::uuid) RETURNING source_object_id::text`, bindingID, fixture.ConnectorAccountID, fixture.LibraryID, suffix, scanID).Scan(&objectID); err != nil {
		t.Fatal(err)
	}
	assetID := insertCatalogVisibilityAsset(t, ctx, tx, fixture.LibraryID, storeID, "cache", suffix+"-sibling", "sibling.jpg")
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.source_assets(source_object_id,source_grant_id,source_binding_id,connector_account_id,library_id,asset_id) VALUES($1::uuid,$2::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid)`, objectID, bindingID, fixture.ConnectorAccountID, fixture.LibraryID, assetID); err != nil {
		t.Fatal(err)
	}
	var materializationJobID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('source','source.materialize','succeeded','{}'::jsonb,clock_timestamp()) RETURNING job_id::text`).Scan(&materializationJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.source_materializations(source_object_id,asset_id,library_id,requested_by,materialization_job_id,source_etag,source_byte_length,source_media_type,state,cache_blob_id,revision_id,inspection_job_id,source_binding_id,selection_policy_id,selection_generation,selection_digest,source_name,source_modified_at,completed_at)
		SELECT object.source_object_id,asset.asset_id,asset.library_id,$3::uuid,$4::uuid,object.etag,object.content_length,object.media_type,'cached',revision.blob_id,revision.revision_id,revision.inspection_job_id,binding.source_binding_id,policy.policy_id,binding.selection_generation,policy.definition_digest,object.name,object.modified_at,clock_timestamp()
		FROM carlina.source_objects object JOIN carlina.source_bindings binding ON binding.source_binding_id=object.source_binding_id JOIN carlina.source_selection_policies policy ON policy.policy_id=binding.active_policy_id JOIN carlina.assets asset ON asset.asset_id=$2::uuid JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id WHERE object.source_object_id=$1::uuid`, objectID, assetID, fixture.SourceOwnerID, materializationJobID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	sibling := fixture
	sibling.SourceGrantID, sibling.SourceObjectID = bindingID, objectID
	ensureSchema57SourceSelectionIncluded(t, ctx, pool, sibling)
	return bindingID
}

func newExecutionPublicationLockFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (*Repository, jobs.Job, string, string) {
	t.Helper()
	suffix := fmt.Sprintf("projection-lock-%d", time.Now().UnixNano())
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	_ = insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix)
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: suffix}
	runID := startAndDrainSchema57Run(t, ctx, pool, repository, actor, fixture.LibraryID, 0, suffix)
	if _, err := pool.Exec(ctx, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE library_id=$1::uuid`, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET max_attempts=1 WHERE job_id=(SELECT projection_job_id FROM carlina.library_derivative_preparation_execution_states WHERE run_id=$1::uuid)`, runID); err != nil {
		t.Fatal(err)
	}
	job := claimSchema57Projection(t, ctx, pool, runID, suffix)
	keepPublicationJobLiveOnCleanup(t, pool, job.ID)
	return repository, job, fixture.LibraryID, runID
}

func executionPublicationLockRow(kind, jobID, libraryID, runID string) (string, string) {
	switch kind {
	case "job":
		return `SELECT job_id FROM carlina.jobs WHERE job_id=$1::uuid`, jobID
	case "epoch":
		return `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, libraryID
	default:
		return `SELECT run_id FROM carlina.library_derivative_preparation_execution_states WHERE run_id=$1::uuid`, runID
	}
}

func assertExecutionPublicationRowLocked(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query, id string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(ctx, query+" FOR UPDATE NOWAIT", id)
	var state interface{ SQLState() string }
	if !errors.As(err, &state) || state.SQLState() != "55P03" {
		t.Fatalf("expected preceding publication lock, error=%v", err)
	}
}
