//go:build integration

package sourcemutation

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

// This focused acceptance proves the parent is only an atomic issuer: it
// publishes the normal child intent/job, then finishes without consuming the
// child. Full API and mixed-adapter matrices belong to the integration slice.
func TestSourceMutationBatchIssuesOrdinaryChildPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertMutationFixture(t, ctx, pool, "batch-issue")
	in := BatchInput{IdempotencyKey: "batch-issue", Items: []BatchItemInput{{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID}}}
	started, err := repository.StartBatch(ctx, fixture.Actor, in)
	if err != nil || started.Total != 1 || started.Queued != 1 || started.Generation != 1 {
		t.Fatalf("StartBatch() = %+v, %v", started, err)
	}
	replayed, err := repository.StartBatch(ctx, fixture.Actor, in)
	if err != nil || !replayed.Replayed || replayed.BatchID != started.BatchID {
		t.Fatalf("StartBatch replay = %+v, %v", replayed, err)
	}
	conflict := in
	conflict.Items[0].ExpectedRevisionID = "00000000-0000-4000-8000-000000000001"
	if _, err = repository.StartBatch(ctx, fixture.Actor, conflict); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("StartBatch divergent replay = %v, want ErrReplayConflict", err)
	}
	driver, found, err := jobRepository.ClaimKind(ctx, "source", BatchJobKind, "batch-issue-worker")
	if err != nil || !found {
		t.Fatalf("claim batch driver = %+v, found=%t, err=%v", driver, found, err)
	}
	if err = repository.ProcessSourceMutationBatch(ctx, driver); err != nil {
		t.Fatalf("ProcessSourceMutationBatch() = %v", err)
	}
	status, err := repository.BatchStatus(ctx, fixture.Actor, started.BatchID)
	if err != nil || status.Issued != 1 || status.Queued != 0 || status.State != "completed" || len(status.Items) != 1 || status.Items[0].State != "issued" {
		t.Fatalf("BatchStatus() = %+v, %v", status, err)
	}
	child, found, err := jobRepository.ClaimKind(ctx, "source", "source.mutation", "batch-child-worker")
	if err != nil || !found {
		t.Fatalf("claim ordinary child = %+v, found=%t, err=%v", child, found, err)
	}
	if err = repository.ProcessSourceMutation(ctx, child); err != nil {
		t.Fatalf("ProcessSourceMutation child = %v", err)
	}
	if got := directLifecycleState(t, ctx, pool, fixture.AssetID); got.state != string(Trashed) || got.generation != 2 {
		t.Fatalf("child lifecycle = %+v", got)
	}
	var batchAudits int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE subject_type='source_mutation_batch' AND subject_id=$1`, started.BatchID).Scan(&batchAudits); err != nil {
		t.Fatal(err)
	}
	if batchAudits != 1 {
		t.Fatalf("batch audit cardinality = %d, want 1", batchAudits)
	}
}

func TestSourceMutationBatchCancelRetryIgnoresStaleDriverPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertMutationFixture(t, ctx, pool, "batch-stale-driver")
	started, err := repository.StartBatch(ctx, fixture.Actor, BatchInput{
		IdempotencyKey: "batch-stale-driver-start",
		Items:          []BatchItemInput{{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cancelled, err := repository.ApplyBatchCommand(ctx, fixture.Actor, BatchCommandInput{
		BatchID: started.BatchID, ExpectedGeneration: 1, Operation: BatchCancel, IdempotencyKey: "batch-stale-driver-cancel",
	})
	if err != nil || cancelled.State != "cancelled" || cancelled.Generation != 2 || cancelled.Cancelled != 1 {
		t.Fatalf("cancelled = %+v, %v", cancelled, err)
	}
	retried, err := repository.ApplyBatchCommand(ctx, fixture.Actor, BatchCommandInput{
		BatchID: started.BatchID, ExpectedGeneration: 2, Operation: BatchRetry, IdempotencyKey: "batch-stale-driver-retry",
	})
	if err != nil || retried.State != "queued" || retried.Generation != 3 || retried.Queued != 1 {
		t.Fatalf("retried = %+v, %v", retried, err)
	}

	stale := claimBatchJob(t, ctx, jobRepository, "batch-stale-driver-old")
	payload, err := decodeBatchPayload(stale.Payload)
	if err != nil || payload.Generation != 1 {
		t.Fatalf("stale payload = %+v, %v", payload, err)
	}
	if err = repository.ProcessSourceMutationBatch(ctx, stale); err != nil {
		t.Fatalf("stale driver = %v", err)
	}
	afterStale, err := repository.BatchStatus(ctx, fixture.Actor, started.BatchID)
	if err != nil || afterStale.State != "queued" || afterStale.Generation != 3 || afterStale.Queued != 1 {
		t.Fatalf("after stale driver = %+v, %v", afterStale, err)
	}

	current := claimBatchJob(t, ctx, jobRepository, "batch-stale-driver-current")
	payload, err = decodeBatchPayload(current.Payload)
	if err != nil || payload.Generation != 3 {
		t.Fatalf("current payload = %+v, %v", payload, err)
	}
	if err = repository.ProcessSourceMutationBatch(ctx, current); err != nil {
		t.Fatalf("current driver = %v", err)
	}
	completed, err := repository.BatchStatus(ctx, fixture.Actor, started.BatchID)
	if err != nil || completed.State != "completed" || completed.Issued != 1 || completed.Failed != 0 {
		t.Fatalf("completed = %+v, %v", completed, err)
	}
	if got := directLifecycleState(t, ctx, pool, fixture.AssetID); got.state != string(TrashPending) || got.generation != 1 {
		t.Fatalf("issued lifecycle = %+v", got)
	}
}

func TestSourceMutationBatchRetryFreshAuthorityPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertMutationFixture(t, ctx, pool, "batch-fresh-retry")
	started, err := repository.StartBatch(ctx, fixture.Actor, BatchInput{
		IdempotencyKey: "batch-fresh-retry-start",
		Items:          []BatchItemInput{{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	first := claimBatchJob(t, ctx, jobRepository, "batch-fresh-retry-failed")
	if err = repository.ProcessSourceMutationBatch(ctx, first); err != nil {
		t.Fatal(err)
	}
	failed, err := repository.BatchStatus(ctx, fixture.Actor, started.BatchID)
	if err != nil || failed.State != "completed" || failed.Failed != 1 || len(failed.Items) != 0 {
		t.Fatalf("failed hidden status = %+v, %v", failed, err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='active',revoked_at=NULL WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	retried, err := repository.ApplyBatchCommand(ctx, fixture.Actor, BatchCommandInput{
		BatchID: started.BatchID, ExpectedGeneration: 1, Operation: BatchRetry, IdempotencyKey: "batch-fresh-retry-command",
	})
	if err != nil || retried.Generation != 2 || retried.Queued != 1 {
		t.Fatalf("retry = %+v, %v", retried, err)
	}
	second := claimBatchJob(t, ctx, jobRepository, "batch-fresh-retry-success")
	if err = repository.ProcessSourceMutationBatch(ctx, second); err != nil {
		t.Fatal(err)
	}
	completed, err := repository.BatchStatus(ctx, fixture.Actor, started.BatchID)
	if err != nil || completed.State != "completed" || completed.Issued != 1 || completed.Queued != 0 {
		t.Fatalf("retry completed = %+v, %v", completed, err)
	}
}

func TestSourceMutationBatchRetryUsesFreshSessionPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertMutationFixture(t, ctx, pool, "batch-fresh-session")
	started, err := repository.StartBatch(ctx, fixture.Actor, BatchInput{
		IdempotencyKey: "batch-fresh-session-start",
		Items:          []BatchItemInput{{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='batch.test' WHERE session_id=$1::uuid`, fixture.Actor.SessionID); err != nil {
		t.Fatal(err)
	}
	first := claimBatchJob(t, ctx, jobRepository, "batch-fresh-session-failed")
	if err = repository.ProcessSourceMutationBatch(ctx, first); err != nil {
		t.Fatal(err)
	}
	freshActor := newMutationActor(t, ctx, pool, fixture.UserID, fixture.LibraryID, "batch-fresh-session-retry")
	failed, err := repository.BatchStatus(ctx, freshActor, started.BatchID)
	if err != nil || failed.State != "completed" || failed.Failed != 1 {
		t.Fatalf("fresh-session status = %+v, %v", failed, err)
	}
	retried, err := repository.ApplyBatchCommand(ctx, freshActor, BatchCommandInput{
		BatchID: started.BatchID, ExpectedGeneration: 1, Operation: BatchRetry, IdempotencyKey: "batch-fresh-session-command",
	})
	if err != nil || retried.State != "queued" || retried.Generation != 2 || retried.Queued != 1 {
		t.Fatalf("fresh-session retry = %+v, %v", retried, err)
	}
	second := claimBatchJob(t, ctx, jobRepository, "batch-fresh-session-success")
	if err = repository.ProcessSourceMutationBatch(ctx, second); err != nil {
		t.Fatal(err)
	}
	completed, err := repository.BatchStatus(ctx, freshActor, started.BatchID)
	if err != nil || completed.State != "completed" || completed.Issued != 1 || completed.Failed != 0 {
		t.Fatalf("fresh-session completed = %+v, %v", completed, err)
	}
}

func TestSourceMutationBatchContinuationBoundPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	// The helper keeps all assets in one authorized library while producing
	// exact ready revisions and deliverable originals.
	base := insertMutationFixture(t, ctx, pool, "batch-continuation")
	fixtures := []mutationFixture{base}
	for index := 1; index < batchDriverLimit+1; index++ {
		fixtures = append(fixtures, insertMutationAssetInLibrary(t, ctx, pool, base, fmt.Sprintf("batch-continuation-%d", index)))
	}
	items := make([]BatchItemInput, len(fixtures))
	for index, fixture := range fixtures {
		items[index] = BatchItemInput{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID}
	}
	started, err := repository.StartBatch(ctx, base.Actor, BatchInput{Items: items, IdempotencyKey: "batch-continuation-start"})
	if err != nil {
		t.Fatal(err)
	}
	first := claimBatchJob(t, ctx, jobRepository, "batch-continuation-first")
	if err = repository.ProcessSourceMutationBatch(ctx, first); err != nil {
		t.Fatal(err)
	}
	middle, err := repository.BatchStatus(ctx, base.Actor, started.BatchID)
	if err != nil || middle.State != "queued" || middle.Issued != batchDriverLimit || middle.Queued != 1 {
		t.Fatalf("middle = %+v, %v", middle, err)
	}
	second := claimBatchJob(t, ctx, jobRepository, "batch-continuation-second")
	if err = repository.ProcessSourceMutationBatch(ctx, second); err != nil {
		t.Fatal(err)
	}
	completed, err := repository.BatchStatus(ctx, base.Actor, started.BatchID)
	if err != nil || completed.State != "completed" || completed.Issued != int64(len(items)) || completed.Queued != 0 {
		t.Fatalf("completed = %+v, %v", completed, err)
	}
}

func TestSourceMutationBatchConcurrentIdenticalStartPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertMutationFixture(t, ctx, pool, "batch-concurrent-start")
	input := BatchInput{Items: []BatchItemInput{{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID}}, IdempotencyKey: "batch-concurrent-start"}
	const writers = 8
	statuses := make(chan BatchStatus, writers)
	errorsFound := make(chan error, writers)
	var group sync.WaitGroup
	for range writers {
		group.Add(1)
		go func() {
			defer group.Done()
			status, err := repository.StartBatch(ctx, fixture.Actor, input)
			if err != nil {
				errorsFound <- err
				return
			}
			statuses <- status
		}()
	}
	group.Wait()
	close(errorsFound)
	close(statuses)
	for err := range errorsFound {
		t.Fatalf("concurrent start = %v", err)
	}
	batchID := ""
	for status := range statuses {
		if batchID == "" {
			batchID = status.BatchID
		}
		if status.BatchID != batchID {
			t.Fatalf("concurrent batch IDs differ: %q and %q", batchID, status.BatchID)
		}
	}
	var roots, commands, drivers int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.source_mutation_batches WHERE created_by_user_id=$1::uuid AND idempotency_key=$2),(SELECT count(*) FROM carlina.source_mutation_batch_commands WHERE batch_id=$3::uuid AND command='start'),(SELECT count(*) FROM carlina.source_mutation_batch_jobs WHERE batch_id=$3::uuid)`, fixture.UserID, input.IdempotencyKey, batchID).Scan(&roots, &commands, &drivers); err != nil {
		t.Fatal(err)
	}
	if roots != 1 || commands != 1 || drivers != 1 {
		t.Fatalf("concurrent cardinality roots=%d commands=%d drivers=%d", roots, commands, drivers)
	}
	driver := claimBatchJob(t, ctx, jobRepository, "batch-concurrent-start-driver")
	if err := repository.ProcessSourceMutationBatch(ctx, driver); err != nil {
		t.Fatal(err)
	}
}

func TestSourceMutationBatchDirectSQLSealingPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertMutationFixture(t, ctx, pool, "batch-direct-sql")
	started, err := repository.StartBatch(ctx, fixture.Actor, BatchInput{
		Items: []BatchItemInput{{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID}}, IdempotencyKey: "batch-direct-sql-start",
	})
	if err != nil {
		t.Fatal(err)
	}
	otherSession := newMutationActor(t, ctx, pool, fixture.UserID, fixture.LibraryID, "batch-direct-other-session")
	expectBatchSQLFailure(t, ctx, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE carlina.source_mutation_batches SET created_by_session_id=$2::uuid,generation=generation+1 WHERE batch_id=$1::uuid`, started.BatchID, otherSession.SessionID)
		return err
	})
	expectBatchSQLFailure(t, ctx, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO carlina.source_mutation_batch_items(batch_id,ordinal,asset_id,expected_revision_id) VALUES($1::uuid,2,'00000000-0000-4000-8000-000000000011'::uuid,'00000000-0000-4000-8000-000000000012'::uuid)`, started.BatchID)
		return err
	})
	expectBatchSQLFailure(t, ctx, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE carlina.source_mutation_batch_item_states SET state='failed',code='unavailable' WHERE batch_id=$1::uuid AND ordinal=1`, started.BatchID)
		return err
	})
	expectBatchSQLFailure(t, ctx, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO carlina.source_mutation_batches(state,generation,item_count,created_by_user_id,created_by_session_id,request_id,command_sha256,idempotency_key) VALUES('queued',1,1,$1::uuid,$2::uuid,'batch-orphan',$3,'batch-orphan')`, fixture.UserID, fixture.Actor.SessionID, strings.Repeat("a", 64))
		return err
	})
	expectBatchSQLFailure(t, ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.source_mutation_batch_commands(batch_id,command,expected_generation,resulting_generation,command_sha256,actor_user_id,actor_session_id,request_id,idempotency_key) VALUES($1::uuid,'cancel',1,2,$2,$3::uuid,$4::uuid,'batch-forged-no-audit','batch-forged-no-audit')`, started.BatchID, strings.Repeat("b", 64), fixture.UserID, fixture.Actor.SessionID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE carlina.source_mutation_batch_item_states SET state='cancelled',code='cancelled' WHERE batch_id=$1::uuid`, started.BatchID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE carlina.source_mutation_batches SET state='cancelled',generation=2,completed_at=clock_timestamp() WHERE batch_id=$1::uuid`, started.BatchID)
		return err
	})

	driver := claimBatchJob(t, ctx, jobRepository, "batch-direct-sql-driver")
	if err = repository.ProcessSourceMutationBatch(ctx, driver); err != nil {
		t.Fatal(err)
	}
	var mutationID string
	if err = pool.QueryRow(ctx, `SELECT mutation_id::text FROM carlina.source_mutation_batch_item_states WHERE batch_id=$1::uuid AND ordinal=1`, started.BatchID).Scan(&mutationID); err != nil {
		t.Fatal(err)
	}
	second, err := repository.StartBatch(ctx, fixture.Actor, BatchInput{
		Items: []BatchItemInput{{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID}}, IdempotencyKey: "batch-direct-sql-second",
	})
	if err != nil {
		t.Fatal(err)
	}
	expectBatchSQLFailure(t, ctx, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE carlina.source_mutation_batch_item_states SET state='issued',mutation_id=$2::uuid WHERE batch_id=$1::uuid AND ordinal=1`, second.BatchID, mutationID)
		return err
	})
	secondDriver := claimBatchJob(t, ctx, jobRepository, "batch-direct-sql-second-driver")
	if err = repository.ProcessSourceMutationBatch(ctx, secondDriver); err != nil {
		t.Fatal(err)
	}
}

func TestSourceMutationBatchDomainLeaseRecoveryPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertMutationFixture(t, ctx, pool, "batch-domain-reaper")
	started, err := repository.StartBatch(ctx, fixture.Actor, BatchInput{
		Items: []BatchItemInput{{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID}}, IdempotencyKey: "batch-domain-reaper-start",
	})
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 5; attempt++ {
		if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET available_at=clock_timestamp() WHERE queue='source' AND kind=$1 AND state='queued'`, BatchJobKind); err != nil {
			t.Fatal(err)
		}
		claimed := claimBatchJob(t, ctx, jobRepository, fmt.Sprintf("batch-domain-reaper-%d", attempt))
		if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, claimed.ID); err != nil {
			t.Fatal(err)
		}
		if attempt == 1 {
			if generic, genericErr := jobRepository.ReapExpiredJobs(ctx); genericErr != nil || generic != 0 {
				t.Fatalf("generic reaper source mutation batch = %d, %v; want registered kind skipped", generic, genericErr)
			}
		}
		recovered, recoverErr := repository.ReapExpiredSourceMutationBatches(ctx, 10)
		if recoverErr != nil {
			t.Fatal(recoverErr)
		}
		if attempt < 5 && (recovered.Retried != 1 || recovered.Dead != 0 || recovered.Cancelled != 0) {
			t.Fatalf("recovery %d = %+v, want one retry", attempt, recovered)
		}
		if attempt == 5 && (recovered.Retried != 0 || recovered.Dead != 1 || recovered.Cancelled != 0) {
			t.Fatalf("terminal recovery = %+v, want one dead", recovered)
		}
	}
	status, err := repository.BatchStatus(ctx, fixture.Actor, started.BatchID)
	if err != nil || status.State != "dead" || status.Queued != 0 || status.Failed != 1 || len(status.Items) != 1 || status.Items[0].Code != "driver_failed" {
		t.Fatalf("terminal batch status = %+v, %v", status, err)
	}
	var childIntents, attempts int
	if err = pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.source_mutation_intents WHERE asset_id=$1::uuid),(SELECT attempt_count FROM carlina.jobs WHERE idempotency_key='source.mutation.batch.'||$2||'.1.0')`, fixture.AssetID, started.BatchID).Scan(&childIntents, &attempts); err != nil {
		t.Fatal(err)
	}
	if childIntents != 0 || attempts != 5 {
		t.Fatalf("terminal recovery child intents=%d attempts=%d, want 0/5", childIntents, attempts)
	}
}

func TestSourceMutationBatchMixedTargetsRemainIndependentPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	nextcloud := insertNextcloudMutationFixture(t, ctx, pool, "batch-mixed")
	managed := insertMutationAssetInLibrary(t, ctx, pool, nextcloud.mutationFixture, "batch-mixed-managed")
	local := insertMutationAssetInLibrary(t, ctx, pool, nextcloud.mutationFixture, "batch-mixed-local")
	insertLocalSourceAuthority(t, ctx, pool, local)
	stale := insertMutationAssetInLibrary(t, ctx, pool, nextcloud.mutationFixture, "batch-mixed-stale")

	started, err := repository.StartBatch(ctx, nextcloud.Actor, BatchInput{
		IdempotencyKey: "batch-mixed-start",
		Items: []BatchItemInput{
			{AssetID: nextcloud.AssetID, ExpectedRevisionID: nextcloud.RevisionID},
			{AssetID: managed.AssetID, ExpectedRevisionID: managed.RevisionID},
			{AssetID: local.AssetID, ExpectedRevisionID: local.RevisionID},
			{AssetID: stale.AssetID, ExpectedRevisionID: "00000000-0000-4000-8000-000000000021"},
			{AssetID: "00000000-0000-4000-8000-000000000022", ExpectedRevisionID: "00000000-0000-4000-8000-000000000023"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	driver := claimBatchJob(t, ctx, jobRepository, "batch-mixed-driver")
	if err = repository.ProcessSourceMutationBatch(ctx, driver); err != nil {
		t.Fatal(err)
	}
	status, err := repository.BatchStatus(ctx, nextcloud.Actor, started.BatchID)
	if err != nil || status.State != "completed" || status.Issued != 2 || status.Failed != 3 || status.Queued != 0 || len(status.Items) != 4 {
		t.Fatalf("mixed batch status = %+v, %v", status, err)
	}
	var managedIntents, nextcloudIntents, localIntents, staleIntents int
	if err = pool.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE asset_id=$1::uuid AND target_kind='managed_original'),
		count(*) FILTER (WHERE asset_id=$2::uuid AND target_kind='nextcloud_dav'),
		count(*) FILTER (WHERE asset_id=$3::uuid),
		count(*) FILTER (WHERE asset_id=$4::uuid)
		FROM carlina.source_mutation_intents`, managed.AssetID, nextcloud.AssetID, local.AssetID, stale.AssetID).Scan(&managedIntents, &nextcloudIntents, &localIntents, &staleIntents); err != nil {
		t.Fatal(err)
	}
	if managedIntents != 1 || nextcloudIntents != 1 || localIntents != 0 || staleIntents != 0 {
		t.Fatalf("mixed child intents managed=%d nextcloud=%d local=%d stale=%d", managedIntents, nextcloudIntents, localIntents, staleIntents)
	}
}

func TestSeveralNextcloudPhotosGoToTheTrashTogether(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	first := insertNextcloudMutationFixture(t, ctx, pool, "batch-nextcloud")
	second := first
	second.mutationFixture = insertMutationAssetInLibrary(t, ctx, pool, first.mutationFixture, "batch-nextcloud-second")
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE carlina.asset_revisions SET source_filename='b.jpg',source_modified_at=NULL WHERE revision_id=$1::uuid`, second.RevisionID); err != nil {
			return err
		}
		var scanID string
		if err := tx.QueryRow(ctx, `SELECT seen_scan_id::text FROM carlina.source_objects WHERE source_object_id=$1::uuid`, first.ObjectID).Scan(&scanID); err != nil {
			return err
		}
		second.ObjectID = attachNextcloudFile(t, ctx, tx, second, scanID, "remote-file-18", "b.jpg")
		// Another name since the import is no obstacle.
		_, err := tx.Exec(ctx, `UPDATE carlina.source_objects SET name='c.jpg',path='/Photos/c.jpg' WHERE source_object_id=$1::uuid`, second.ObjectID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	visible := func(photo nextcloudMutationFixture) (visible bool) {
		if err := pool.QueryRow(ctx, `SELECT carlina.asset_source_permitted($1::uuid)`, photo.AssetID).Scan(&visible); err != nil {
			t.Fatal(err)
		}
		return visible
	}
	if !visible(first) || !visible(second) {
		t.Fatal("a photo is hidden before it goes to the trash")
	}

	started, err := repository.StartBatch(ctx, first.Actor, BatchInput{IdempotencyKey: "batch-nextcloud-start", Items: []BatchItemInput{
		{AssetID: first.AssetID, ExpectedRevisionID: first.RevisionID},
		{AssetID: second.AssetID, ExpectedRevisionID: second.RevisionID},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err = repository.ProcessSourceMutationBatch(ctx, claimBatchJob(t, ctx, jobRepository, "batch-nextcloud")); err != nil {
		t.Fatal(err)
	}
	if status, err := repository.BatchStatus(ctx, first.Actor, started.BatchID); err != nil || status.Issued != 2 || status.Failed != 0 {
		t.Fatalf("batch of two photos = %+v, %v", status, err)
	}
	// The first photo still reaches the trash after the second was asked for.
	operations := photoOperations{t: t, ctx: ctx, pool: pool, repository: repository, jobs: jobRepository, photo: first}
	for _, photo := range []nextcloudMutationFixture{first, second} {
		var mutationID string
		if err := pool.QueryRow(ctx, `SELECT mutation_id::text FROM carlina.source_mutation_intents WHERE asset_id=$1::uuid`, photo.AssetID).Scan(&mutationID); err != nil {
			t.Fatal(err)
		}
		operations.run(mutationID, holdTerminalAdapter{})
		if got := directLifecycleState(t, ctx, pool, photo.AssetID); got.state != string(Trashed) {
			t.Fatalf("a photo of the batch is %s, want trashed", got.state)
		}
		if visible(photo) {
			t.Fatal("a photo in the trash is still visible")
		}
	}
}

func claimBatchJob(t *testing.T, ctx context.Context, repository *jobs.Repository, workerID string) jobs.Job {
	t.Helper()
	job, found, err := repository.ClaimKind(ctx, "source", BatchJobKind, workerID)
	if err != nil || !found {
		t.Fatalf("ClaimKind(source.mutation.batch) = %+v, found=%t, err=%v", job, found, err)
	}
	return job
}

func expectBatchSQLFailure(t *testing.T, ctx context.Context, pool *pgxpool.Pool, operation func(pgx.Tx) error) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	err = operation(tx)
	if err == nil {
		err = tx.Commit(ctx)
	}
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) || (postgresError.Code != "23514" && postgresError.Code != "55000") {
		t.Fatalf("direct SQL error = %v, want SQLSTATE 23514/55000", err)
	}
}
