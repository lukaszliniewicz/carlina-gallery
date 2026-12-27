//go:build integration

package sourcemutation

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Keep the hold's narrow database contract independently covered from the
// broader worker acceptance file.  None of these statements use DAV facts;
// they exercise only the private retention fence that protects a rotated
// credential until remote truth has a terminal local lifecycle.
func TestNextcloudMutationCredentialHoldDirectSQLGuardsPostgreSQL(t *testing.T) {
	ctx, pool, repository, _ := openMutationAcceptance(t)
	fixture := insertNextcloudMutationFixture(t, ctx, pool, "nextcloud-credential-hold-guards")
	pending, err := repository.Apply(ctx, fixture.Actor, Input{
		AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID,
		ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "credential-hold-guards",
	})
	if err != nil || pending.ActiveMutation == nil {
		t.Fatalf("Apply() = %+v, %v", pending, err)
	}
	mutationID := pending.ActiveMutation.MutationID

	if _, err = pool.Exec(ctx, `DELETE FROM carlina.nextcloud_mutation_credential_holds WHERE mutation_id=$1::uuid`, mutationID); err == nil {
		t.Fatal("direct credential-hold delete was accepted")
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.nextcloud_mutation_credential_holds SET credential_id=gen_random_uuid() WHERE mutation_id=$1::uuid`, mutationID); err == nil {
		t.Fatal("direct credential-hold reassignment was accepted")
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.nextcloud_mutation_credential_holds SET released_at=clock_timestamp() WHERE mutation_id=$1::uuid`, mutationID); err == nil {
		t.Fatal("credential-hold release without terminal lifecycle/job was accepted")
	}
	var releasedAt *string
	if err = pool.QueryRow(ctx, `SELECT released_at::text FROM carlina.nextcloud_mutation_credential_holds WHERE mutation_id=$1::uuid`, mutationID).Scan(&releasedAt); err != nil {
		t.Fatal(err)
	}
	if releasedAt != nil {
		t.Fatalf("failed direct hold release persisted released_at=%q", *releasedAt)
	}
}

func TestNextcloudMutationCredentialHoldReleasesWithVerifiedTerminalPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertNextcloudMutationFixture(t, ctx, pool, "nextcloud-credential-hold-release")
	pending, err := repository.Apply(ctx, fixture.Actor, Input{
		AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID,
		ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "credential-hold-release",
	})
	if err != nil || pending.ActiveMutation == nil {
		t.Fatalf("Apply() = %+v, %v", pending, err)
	}
	processor, err := NewProcessor(repository, holdTerminalAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	claimed := claimNextcloudMutationJob(t, ctx, pool, jobRepository, pending.ActiveMutation.MutationID, "nextcloud-credential-hold-release-worker")
	if err = processor.ProcessSourceMutation(ctx, claimed); err != nil {
		t.Fatalf("ProcessSourceMutation() = %v", err)
	}
	var released bool
	if err = pool.QueryRow(ctx, `SELECT released_at IS NOT NULL FROM carlina.nextcloud_mutation_credential_holds WHERE mutation_id=$1::uuid`, pending.ActiveMutation.MutationID).Scan(&released); err != nil {
		t.Fatal(err)
	}
	if !released {
		var remoteState, jobState string
		if err = pool.QueryRow(ctx, `SELECT rs.state,j.state FROM carlina.nextcloud_mutation_remote_states rs JOIN carlina.jobs j ON j.idempotency_key='source.mutation.'||rs.mutation_id::text WHERE rs.mutation_id=$1::uuid`, pending.ActiveMutation.MutationID).Scan(&remoteState, &jobState); err != nil {
			t.Fatal(err)
		}
		t.Fatalf("verified terminal mutation retained its credential hold (remote=%s job=%s)", remoteState, jobState)
	}
	var targetFileID, evidenceFileID, sourceExternalID string
	if err = pool.QueryRow(ctx, `SELECT t.file_id,e.remote_file_id,o.external_id FROM carlina.nextcloud_mutation_targets t JOIN carlina.nextcloud_mutation_remote_evidence e ON e.mutation_id=t.mutation_id AND e.evidence_kind='trashbin_verified' JOIN carlina.source_objects o ON o.source_object_id=t.source_object_id AND o.source_binding_id=t.source_binding_id WHERE t.mutation_id=$1::uuid`, pending.ActiveMutation.MutationID).Scan(&targetFileID, &evidenceFileID, &sourceExternalID); err != nil {
		t.Fatal(err)
	}
	if targetFileID != evidenceFileID {
		t.Fatalf("verified evidence file identity=%q, want pinned %q", evidenceFileID, targetFileID)
	}
	if sourceExternalID != "fileid:"+targetFileID {
		t.Fatalf("source external identity=%q, want canonical fileid:%s while DAV target stays raw", sourceExternalID, targetFileID)
	}
}

func TestNextcloudMutationEvidenceRejectsForgedFileIdentityPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertNextcloudMutationFixture(t, ctx, pool, "nextcloud-evidence-file-identity")
	pending, err := repository.Apply(ctx, fixture.Actor, Input{
		AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID,
		ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "nextcloud-evidence-file-identity",
	})
	if err != nil || pending.ActiveMutation == nil {
		t.Fatalf("Apply() = %+v, %v", pending, err)
	}
	claimed := claimNextcloudMutationJob(t, ctx, pool, jobRepository, pending.ActiveMutation.MutationID, "nextcloud-evidence-file-identity-worker")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	mutationID := pending.ActiveMutation.MutationID
	if _, err = tx.Exec(ctx, `UPDATE carlina.nextcloud_mutation_remote_states SET state='request_started',request_started_at=clock_timestamp(),request_started_job_id=$2::uuid,request_started_attempt=$3,request_started_lease_token=$4::uuid,generation=generation+1,updated_at=clock_timestamp() WHERE mutation_id=$1::uuid AND state='not_sent'`, mutationID, claimed.ID, claimed.AttemptCount, claimed.LeaseToken); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.nextcloud_mutation_remote_states SET state='verified',verified_at=clock_timestamp(),generation=generation+1,updated_at=clock_timestamp() WHERE mutation_id=$1::uuid AND state='request_started'`, mutationID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.nextcloud_mutation_remote_evidence(mutation_id,evidence_kind,remote_file_id,private_href,observed_path,observed_name,observed_etag,observed_byte_length,observed_media_type,observed_modified_at,observed_permissions) SELECT mutation_id,'trashbin_verified','forged-remote-file-id','/trash/private.d17',source_path,source_name,source_etag,source_byte_length,source_media_type,source_modified_at,source_permissions FROM carlina.nextcloud_mutation_targets WHERE mutation_id=$1::uuid`, mutationID); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err == nil || !strings.Contains(err.Error(), "pinned file identity") {
		t.Fatalf("forged evidence commit=%v, want pinned-file identity rejection", err)
	}
}

func TestReapExpiredNextcloudMutationHeartbeatWinsPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertNextcloudMutationFixture(t, ctx, pool, "nextcloud-reaper-heartbeat-wins")
	pending, err := repository.Apply(ctx, fixture.Actor, Input{
		AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID,
		ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "nextcloud-reaper-heartbeat-wins",
	})
	if err != nil || pending.ActiveMutation == nil {
		t.Fatalf("Apply() = %+v, %v", pending, err)
	}
	claimed := claimNextcloudMutationJob(t, ctx, pool, jobRepository, pending.ActiveMutation.MutationID, "nextcloud-reaper-heartbeat-wins-worker")
	deferOtherRunningSourceMutationRecovery(t, ctx, pool, claimed.ID)
	if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()+interval '500 milliseconds' WHERE job_id=$1::uuid`, claimed.ID); err != nil {
		t.Fatal(err)
	}
	heartbeatTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer heartbeatTx.Rollback(ctx) //nolint:errcheck
	// HeartbeatTx obtains the exact running-job lock while the lease is still
	// live, then keeps its renewal uncommitted. A reaper can legally snapshot
	// the old now-expired row, but must re-read after the heartbeat commits.
	if _, err = jobRepository.HeartbeatTx(ctx, heartbeatTx, claimed.CurrentLease(), nil); err != nil {
		t.Fatalf("HeartbeatTx() = %v", err)
	}
	waitForLeaseToExpire(t, ctx, pool, claimed.ID)
	processor, err := NewProcessor(repository, holdTerminalAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	type reapResult struct {
		summary ReapSummary
		err     error
	}
	reaped := make(chan reapResult, 1)
	go func() {
		summary, reapErr := processor.ReapExpiredSourceMutations(ctx, 1)
		reaped <- reapResult{summary: summary, err: reapErr}
	}()
	waitForNextcloudReaperJobLock(t, ctx, pool)
	if err = heartbeatTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	result := <-reaped
	if result.err != nil || result.summary != (ReapSummary{}) {
		t.Fatalf("ReapExpiredSourceMutations() = %+v, %v; want unchanged renewed lease", result.summary, result.err)
	}
	var state, token, remoteState string
	var attempt int32
	var unexpired bool
	if err = pool.QueryRow(ctx, `SELECT j.state,j.lease_token::text,j.attempt_count,j.lease_expires_at>clock_timestamp(),rs.state FROM carlina.jobs j JOIN carlina.nextcloud_mutation_remote_states rs ON rs.mutation_id=$2::uuid WHERE j.job_id=$1::uuid`, claimed.ID, pending.ActiveMutation.MutationID).Scan(&state, &token, &attempt, &unexpired, &remoteState); err != nil {
		t.Fatal(err)
	}
	if state != "running" || token != claimed.LeaseToken || attempt != claimed.AttemptCount || !unexpired || remoteState != "not_sent" {
		t.Fatalf("renewed job was recovered state=%s token=%s attempt=%d unexpired=%t remote=%s", state, token, attempt, unexpired, remoteState)
	}
}

func TestReapExpiredNextcloudMutationRecoversStillExpiredPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertNextcloudMutationFixture(t, ctx, pool, "nextcloud-reaper-expired")
	pending, err := repository.Apply(ctx, fixture.Actor, Input{
		AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID,
		ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "nextcloud-reaper-expired",
	})
	if err != nil || pending.ActiveMutation == nil {
		t.Fatalf("Apply() = %+v, %v", pending, err)
	}
	claimed := claimNextcloudMutationJob(t, ctx, pool, jobRepository, pending.ActiveMutation.MutationID, "nextcloud-reaper-expired-worker")
	deferOtherRunningSourceMutationRecovery(t, ctx, pool, claimed.ID)
	if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, claimed.ID); err != nil {
		t.Fatal(err)
	}
	processor, err := NewProcessor(repository, holdTerminalAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	summary, err := processor.ReapExpiredSourceMutations(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Retried != 1 || summary.Dead != 0 || summary.Cancelled != 0 {
		t.Fatalf("ReapExpiredSourceMutations() = %+v, want one retry", summary)
	}
	var state, remoteState string
	var failures int
	if err = pool.QueryRow(ctx, `SELECT j.state,j.failure_count,rs.state FROM carlina.jobs j JOIN carlina.nextcloud_mutation_remote_states rs ON rs.mutation_id=$2::uuid WHERE j.job_id=$1::uuid`, claimed.ID, pending.ActiveMutation.MutationID).Scan(&state, &failures, &remoteState); err != nil {
		t.Fatal(err)
	}
	if state != "queued" || failures != 1 || remoteState != "not_sent" {
		t.Fatalf("still-expired job recovery state=%s failures=%d remote=%s, want queued/1/not_sent", state, failures, remoteState)
	}
}

func waitForLeaseToExpire(t *testing.T, ctx context.Context, pool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, jobID string) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var expired bool
		err := pool.QueryRow(ctx, `SELECT lease_expires_at<=clock_timestamp() FROM carlina.jobs WHERE job_id=$1::uuid`, jobID).Scan(&expired)
		if err != nil {
			t.Fatal(err)
		}
		if expired {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("uncommitted heartbeat did not leave an expired durable lease")
		case <-ticker.C:
		}
	}
}

func deferOtherRunningSourceMutationRecovery(t *testing.T, ctx context.Context, pool interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, keepJobID string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()+interval '1 hour' WHERE queue='source' AND kind='source.mutation' AND state='running' AND job_id<>$1::uuid`, keepJobID); err != nil {
		t.Fatal(err)
	}
}

func waitForNextcloudReaperJobLock(t *testing.T, ctx context.Context, pool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%FROM carlina.jobs%')`).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("nextcloud reaper did not wait for the exact job lease")
		case <-ticker.C:
		}
	}
}

func TestNextcloudRestoreQuarantinesOutOfRootFallbackPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertNextcloudMutationFixture(t, ctx, pool, "nextcloud-restore-root-quarantine")
	trash, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "root-quarantine-trash"})
	if err != nil || trash.ActiveMutation == nil {
		t.Fatalf("trash Apply() = %+v, %v", trash, err)
	}
	processor, err := NewProcessor(repository, holdTerminalAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	claimed := claimMutationJob(t, ctx, jobRepository, "root-quarantine-trash-worker")
	if err = processor.ProcessSourceMutation(ctx, claimed); err != nil {
		t.Fatalf("trash ProcessSourceMutation() = %v", err)
	}
	restore, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 2, Operation: Restore, IdempotencyKey: "root-quarantine-restore"})
	if err != nil || restore.ActiveMutation == nil {
		t.Fatalf("restore Apply() = %+v, %v", restore, err)
	}
	processor, err = NewProcessor(repository, rootFallbackRestoreAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	claimed = claimMutationJob(t, ctx, jobRepository, "root-quarantine-restore-worker")
	if err = processor.ProcessSourceMutation(ctx, claimed); err != nil {
		t.Fatalf("restore ProcessSourceMutation() = %v", err)
	}
	var objectState, mutationState, restoredPath, assetState string
	if err = pool.QueryRow(ctx, `SELECT so.state,so.mutation_state,so.path,a.state FROM carlina.source_objects so JOIN carlina.source_assets sa ON sa.source_object_id=so.source_object_id JOIN carlina.assets a ON a.asset_id=sa.asset_id AND a.library_id=sa.library_id WHERE so.source_object_id=$1::uuid`, fixture.ObjectID).Scan(&objectState, &mutationState, &restoredPath, &assetState); err != nil {
		t.Fatal(err)
	}
	if objectState != "missing" || mutationState != "active" || restoredPath != "/Photos/a.jpg" || assetState != "active" {
		t.Fatalf("root fallback publication object=(%s,%s,%s) asset=%s, want quarantined old in-root facts with truthful active lifecycle", objectState, mutationState, restoredPath, assetState)
	}
	var visible int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_objects so JOIN carlina.source_selection_decisions sd ON sd.source_object_id=so.source_object_id WHERE so.source_object_id=$1::uuid AND so.state='active' AND sd.action='include'`, fixture.ObjectID).Scan(&visible); err != nil {
		t.Fatal(err)
	}
	if visible != 0 {
		t.Fatal("root fallback remained source-visible through stale include decision")
	}
	if _, err = repository.Status(ctx, fixture.Actor, fixture.AssetID); err != ErrNotFound {
		t.Fatalf("root fallback Status()=%v, want hidden source ErrNotFound", err)
	}
}

type holdTerminalAdapter struct{}

func (holdTerminalAdapter) PreflightNextcloudMutation(context.Context, NextcloudMutationRequest) error {
	return nil
}

func (holdTerminalAdapter) PreflightAndExecuteNextcloudMutation(ctx context.Context, request NextcloudMutationRequest, mark func(context.Context) error) (NextcloudMutationExecution, error) {
	if err := mark(ctx); err != nil {
		return NextcloudMutationExecution{}, err
	}
	return testNextcloudMutationExecution(holdTerminalEvidence(request)), nil
}

func (holdTerminalAdapter) ExecuteNextcloudMutation(_ context.Context, request NextcloudMutationRequest) (NextcloudMutationExecution, error) {
	return testNextcloudMutationExecution(holdTerminalEvidence(request)), nil
}

func (holdTerminalAdapter) PlanRestoredMaterialization(context.Context, pgx.Tx, NextcloudMutationRequest, NextcloudMutationEvidence) error {
	return nil
}

func holdTerminalEvidence(request NextcloudMutationRequest) NextcloudMutationEvidence {
	return NextcloudMutationEvidence{
		RemoteFileID: request.FileID, PrivateHref: "/trash/hold.d17",
		ObservedPath: request.Path, ObservedName: request.Name, ObservedETag: request.ETag,
		ObservedBytes: request.Bytes, ObservedMediaType: request.MediaType,
		ObservedModifiedAt: request.ModifiedAt, ObservedPermissions: request.Permissions,
	}
}

type rootFallbackRestoreAdapter struct{}

func (rootFallbackRestoreAdapter) PreflightNextcloudMutation(context.Context, NextcloudMutationRequest) error {
	return nil
}

func (rootFallbackRestoreAdapter) PreflightAndExecuteNextcloudMutation(ctx context.Context, request NextcloudMutationRequest, mark func(context.Context) error) (NextcloudMutationExecution, error) {
	if err := mark(ctx); err != nil {
		return NextcloudMutationExecution{}, err
	}
	return testNextcloudMutationExecution(rootFallbackRestoreEvidence(request)), nil
}

func (rootFallbackRestoreAdapter) ExecuteNextcloudMutation(_ context.Context, request NextcloudMutationRequest) (NextcloudMutationExecution, error) {
	return testNextcloudMutationExecution(rootFallbackRestoreEvidence(request)), nil
}

func (rootFallbackRestoreAdapter) PlanRestoredMaterialization(context.Context, pgx.Tx, NextcloudMutationRequest, NextcloudMutationEvidence) error {
	return nil
}

func rootFallbackRestoreEvidence(request NextcloudMutationRequest) NextcloudMutationEvidence {
	return NextcloudMutationEvidence{RemoteFileID: request.FileID, PrivateHref: "/restored-a.jpg", ObservedPath: "/restored-a.jpg", ObservedName: "restored-a.jpg", ObservedETag: `"fresh"`, ObservedBytes: request.Bytes, ObservedMediaType: request.MediaType, ObservedPermissions: "R"}
}
