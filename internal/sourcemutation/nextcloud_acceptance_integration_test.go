//go:build integration

package sourcemutation

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// nextcloudMutationFixture is deliberately built through the same private
// source graph that the browser command locks. It uses inert encrypted
// credential bytes and never contacts Nextcloud.
type nextcloudMutationFixture struct {
	mutationFixture
	ConnectorID   string
	GrantID       string
	BindingID     string
	ObjectID      string
	CredentialID  string
	SelectionID   string
	ContributorID string
}

func TestNextcloudMutationLifecycleReplayAndPrivateProjectionPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertNextcloudMutationFixture(t, ctx, pool, "nextcloud-lifecycle")
	beforeBlob := blobFacts(t, ctx, pool, fixture.mutationFixture)
	initial, err := repository.Status(ctx, fixture.Actor, fixture.AssetID)
	if err != nil || initial.LifecycleState != Active || !initial.Editable || initial.Generation != 0 {
		t.Fatalf("initial nextcloud status=%+v err=%v", initial, err)
	}
	assertSafeMutationStatus(t, initial)

	trash := Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "nextcloud-trash"}
	pending, err := repository.Apply(ctx, fixture.Actor, trash)
	if err != nil || pending.LifecycleState != TrashPending || pending.Generation != 1 || pending.ActiveMutation == nil {
		t.Fatalf("nextcloud trash pending=%+v err=%v", pending, err)
	}
	assertSafeMutationStatus(t, pending)

	replayed, err := repository.Apply(ctx, fixture.Actor, trash)
	if err != nil || !replayed.Replayed || replayed.ActiveMutation == nil || replayed.ActiveMutation.MutationID != pending.ActiveMutation.MutationID {
		t.Fatalf("nextcloud exact replay=%+v err=%v", replayed, err)
	}
	divergent := trash
	divergent.Operation = Restore
	if _, err = repository.Apply(ctx, fixture.Actor, divergent); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("nextcloud divergent replay=%v, want ErrReplayConflict", err)
	}

	adapter := &acceptanceNextcloudAdapter{restoreMediaType: "image/heic"}
	processor, err := NewProcessor(repository, adapter)
	if err != nil {
		t.Fatal(err)
	}
	claimed := claimNextcloudMutationJob(t, ctx, pool, jobRepository, pending.ActiveMutation.MutationID, "nextcloud-trash-worker")
	if err = processor.ProcessSourceMutation(ctx, claimed); err != nil {
		t.Fatalf("nextcloud trash processor=%v", err)
	}
	if got := directLifecycleState(t, ctx, pool, fixture.AssetID); got.state != string(Trashed) || got.generation != 2 {
		t.Fatalf("nextcloud trashed state=%+v", got)
	}
	assertBlobFactsUnchanged(t, ctx, pool, fixture.mutationFixture, beforeBlob)
	assertNextcloudRemoteState(t, ctx, pool, pending.ActiveMutation.MutationID, "verified")
	assertNextcloudAuditPrivateProjection(t, ctx, pool, fixture.AssetID, pending.ActiveMutation.MutationID)

	restore := Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 2, Operation: Restore, IdempotencyKey: "nextcloud-restore"}
	restorePending, err := repository.Apply(ctx, fixture.Actor, restore)
	if err != nil || restorePending.LifecycleState != RestorePending || restorePending.Generation != 3 {
		t.Fatalf("nextcloud restore pending=%+v err=%v", restorePending, err)
	}
	claimed = claimNextcloudMutationJob(t, ctx, pool, jobRepository, restorePending.ActiveMutation.MutationID, "nextcloud-restore-worker")
	if err = processor.ProcessSourceMutation(ctx, claimed); err != nil {
		t.Fatalf("nextcloud restore processor=%v", err)
	}
	if got := directLifecycleState(t, ctx, pool, fixture.AssetID); got.state != string(Active) || got.generation != 4 {
		t.Fatalf("nextcloud restored state=%+v", got)
	}
	var restoredMediaType string
	if err = pool.QueryRow(ctx, `SELECT media_type FROM carlina.source_objects WHERE source_object_id=$1::uuid`, fixture.ObjectID).Scan(&restoredMediaType); err != nil {
		t.Fatal(err)
	}
	if restoredMediaType != "image/heic" {
		t.Fatalf("restore copied pinned media type=%q, want freshly requalified image/heic", restoredMediaType)
	}
	if status, statusErr := repository.Status(ctx, fixture.Actor, fixture.AssetID); statusErr != nil || status.LifecycleState != Active {
		t.Fatalf("restored requalification-gap Status()=%+v, %v", status, statusErr)
	}
	assertBlobFactsUnchanged(t, ctx, pool, fixture.mutationFixture, beforeBlob)
	assertNextcloudRemoteState(t, ctx, pool, restorePending.ActiveMutation.MutationID, "verified")
}

func TestNextcloudMutationRetrashAfterRestorePostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertNextcloudMutationFixture(t, ctx, pool, "nextcloud-retrash")
	processor, err := NewProcessor(repository, &acceptanceNextcloudAdapter{planRestoredMaterialization: true})
	if err != nil {
		t.Fatal(err)
	}
	trash, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "nextcloud-retrash-initial"})
	if err != nil || trash.ActiveMutation == nil {
		t.Fatalf("nextcloud initial trash=%+v err=%v", trash, err)
	}
	claimed := claimNextcloudMutationJob(t, ctx, pool, jobRepository, trash.ActiveMutation.MutationID, "nextcloud-retrash-initial-worker")
	if err = processor.ProcessSourceMutation(ctx, claimed); err != nil {
		t.Fatalf("nextcloud initial trash processor=%v", err)
	}
	restore, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 2, Operation: Restore, IdempotencyKey: "nextcloud-retrash-restore"})
	if err != nil || restore.ActiveMutation == nil {
		t.Fatalf("nextcloud restore=%+v err=%v", restore, err)
	}
	claimed = claimNextcloudMutationJob(t, ctx, pool, jobRepository, restore.ActiveMutation.MutationID, "nextcloud-retrash-restore-worker")
	if err = processor.ProcessSourceMutation(ctx, claimed); err != nil {
		t.Fatalf("nextcloud restore processor=%v", err)
	}
	retrash := Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 4, Operation: Trash, IdempotencyKey: "nextcloud-retrash-again"}
	retrashPending, err := repository.Apply(ctx, fixture.Actor, retrash)
	if err != nil || retrashPending.LifecycleState != TrashPending || retrashPending.Generation != 5 || retrashPending.ActiveMutation == nil {
		t.Fatalf("nextcloud retrash pending=%+v err=%v", retrashPending, err)
	}
	var restoreFromMutationID *string
	if err = pool.QueryRow(ctx, `SELECT restore_from_mutation_id::text FROM carlina.nextcloud_mutation_targets WHERE mutation_id=$1::uuid`, retrashPending.ActiveMutation.MutationID).Scan(&restoreFromMutationID); err != nil {
		t.Fatal(err)
	}
	if restoreFromMutationID != nil {
		t.Fatalf("nextcloud retrash restore provenance=%q, want NULL", *restoreFromMutationID)
	}
}

func TestNextcloudMutationAuthorityFencesPostgreSQL(t *testing.T) {
	ctx, pool, repository, _ := openMutationAcceptance(t)
	for _, test := range []struct {
		name   string
		mutate func(context.Context, *pgxpool.Pool, nextcloudMutationFixture)
		want   error
	}{
		{name: "connector owner revoked", mutate: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture) {
			_, _ = pool.Exec(ctx, `UPDATE carlina.connector_accounts SET state='revoked',revoked_at=clock_timestamp() WHERE connector_account_id=$1::uuid`, f.ConnectorID)
		}, want: ErrNotFound},
		{name: "grant revoked", mutate: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture) {
			_, _ = pool.Exec(ctx, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp(),grant_revision=grant_revision+1 WHERE source_grant_id=$1::uuid`, f.GrantID)
		}, want: ErrNotFound},
		{name: "binding authority superseded", mutate: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture) {
			_, _ = pool.Exec(ctx, `UPDATE carlina.source_bindings SET authority_revision=authority_revision+1 WHERE source_binding_id=$1::uuid`, f.BindingID)
		}, want: ErrNotFound},
		{name: "credential revoked", mutate: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture) {
			_, _ = pool.Exec(ctx, `UPDATE carlina.connector_credentials SET state='revoked',revoked_at=clock_timestamp(),key_id=NULL,nonce=NULL,ciphertext=NULL,envelope_version=envelope_version+1 WHERE credential_id=$1::uuid`, f.CredentialID)
		}, want: ErrNotFound},
		{name: "materialization failed", mutate: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture) {
			_, _ = pool.Exec(ctx, `UPDATE carlina.source_materializations SET state='failed',cache_blob_id=NULL,revision_id=NULL,inspection_job_id=NULL,failure_code='acceptance.failed',completed_at=clock_timestamp() WHERE source_object_id=$1::uuid`, f.ObjectID)
		}, want: ErrNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := insertNextcloudMutationFixture(t, ctx, pool, "authority-"+strings.ReplaceAll(test.name, " ", "-"))
			test.mutate(ctx, pool, f)
			if _, err := repository.Apply(ctx, f.Actor, Input{AssetID: f.AssetID, ExpectedRevisionID: f.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "authority-fence"}); err == nil || (!errors.Is(err, test.want) && !(test.name == "binding authority superseded" && errors.Is(err, ErrUnsupported))) {
				t.Fatalf("Apply()=%v, want %v", err, test.want)
			}
			if state := directLifecycleState(t, ctx, pool, f.AssetID); state.state != string(Active) || state.generation != 0 {
				t.Fatalf("fenced authority changed lifecycle=%+v", state)
			}
		})
	}
}

func TestNextcloudMutationDirectSQLGuardsPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertNextcloudMutationFixture(t, ctx, pool, "nextcloud-sql-guards")
	pending, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "nextcloud-sql-guards"})
	if err != nil || pending.ActiveMutation == nil {
		t.Fatalf("guard fixture Apply=%+v err=%v", pending, err)
	}
	mutationID := pending.ActiveMutation.MutationID

	if _, err = pool.Exec(ctx, `INSERT INTO carlina.nextcloud_mutation_targets(mutation_id,library_id,source_binding_id,source_grant_id,connector_account_id,source_object_id,source_attachment_generation,binding_authority_revision,grant_revision,selection_policy_id,selection_generation,selection_digest,file_id,source_path,source_name,source_etag,source_byte_length,source_media_type) VALUES(gen_random_uuid(),$1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,1,1,1,$6::uuid,1,repeat('a',64),'file','/Photos/a.jpg','a.jpg','"etag"',11,'image/jpeg')`, fixture.LibraryID, fixture.BindingID, fixture.GrantID, fixture.ConnectorID, fixture.ObjectID, fixture.SelectionID); err == nil {
		t.Fatal("orphan nextcloud mutation target was accepted")
	}
	if _, err = pool.Exec(ctx, `INSERT INTO carlina.nextcloud_mutation_remote_evidence(mutation_id,evidence_kind,remote_file_id,private_href,observed_path,observed_name,observed_etag,observed_byte_length,observed_media_type) VALUES(gen_random_uuid(),'trashbin_verified','file','/trash/a.d1','/Photos/a.jpg','a.jpg','"etag"',11,'image/jpeg')`); err == nil {
		t.Fatal("orphan nextcloud remote evidence was accepted")
	}
	if _, err = pool.Exec(ctx, `DELETE FROM carlina.nextcloud_mutation_remote_states WHERE mutation_id=$1::uuid`, mutationID); err == nil {
		t.Fatal("direct nextcloud remote-state delete was accepted")
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.nextcloud_mutation_targets SET source_path='/forged.jpg' WHERE mutation_id=$1::uuid`, mutationID); err == nil {
		t.Fatal("immutable nextcloud target rewrite was accepted")
	}
	if _, err = pool.Exec(ctx, `INSERT INTO carlina.nextcloud_mutation_remote_evidence(mutation_id,evidence_kind,remote_file_id,private_href,observed_path,observed_name,observed_etag,observed_byte_length,observed_media_type,observed_permissions) VALUES($1::uuid,'trashbin_verified','file','/trash/a.d1','/Photos/a.jpg','a.jpg','"etag"',11,'image/jpeg','RDNVCKD')`, mutationID); err == nil {
		t.Fatal("remote evidence publication without terminal remote state was accepted")
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.nextcloud_mutation_remote_states SET state='verified',verified_at=clock_timestamp(),generation=generation+1 WHERE mutation_id=$1::uuid`, mutationID); err == nil {
		t.Fatal("false verified remote state was accepted before request_started")
	}
	var sourcePath string
	if err = pool.QueryRow(ctx, `SELECT path FROM carlina.source_objects WHERE source_object_id=$1::uuid`, fixture.ObjectID).Scan(&sourcePath); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.source_objects SET path='/stale-scan.jpg',name='stale-scan.jpg',etag='"stale"' WHERE source_object_id=$1::uuid`, fixture.ObjectID); err != nil {
		t.Fatalf("stale scan update unexpectedly failed: %v", err)
	}
	var preservedPath string
	if err = pool.QueryRow(ctx, `SELECT path FROM carlina.source_objects WHERE source_object_id=$1::uuid`, fixture.ObjectID).Scan(&preservedPath); err != nil {
		t.Fatal(err)
	}
	if preservedPath != sourcePath {
		t.Fatalf("stale scan republished path=%q, want pinned %q", preservedPath, sourcePath)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.source_materializations SET state='cached' WHERE source_object_id=$1::uuid`, fixture.ObjectID); err == nil {
		t.Fatal("materialization republished while source object mutation pending")
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.source_objects SET mutation_generation=mutation_generation+1,mutation_state='trashed',mutation_id=$2::uuid WHERE source_object_id=$1::uuid`, fixture.ObjectID, mutationID); err == nil {
		t.Fatal("false terminal source-object publication was accepted")
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.assets SET state='trashed',lifecycle_generation=2,lifecycle_mutation_id=$2::uuid,trashed_at=clock_timestamp() WHERE asset_id=$1::uuid`, fixture.AssetID, mutationID); err == nil {
		t.Fatal("false terminal asset publication was accepted")
	}
	claimed := claimNextcloudMutationJob(t, ctx, pool, jobRepository, mutationID, "nextcloud-sql-guards-worker")
	if _, err = pool.Exec(ctx, `UPDATE carlina.nextcloud_mutation_remote_states SET state='request_started',request_started_at=clock_timestamp(),request_started_job_id=$2::uuid,request_started_attempt=$3,request_started_lease_token=$4::uuid,generation=generation+1 WHERE mutation_id=$1::uuid`, mutationID, claimed.ID, claimed.AttemptCount, claimed.LeaseToken); err != nil {
		t.Fatalf("request_started transition=%v", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.nextcloud_mutation_remote_states SET state='not_sent',request_started_at=NULL,generation=generation+1 WHERE mutation_id=$1::uuid`, mutationID); err == nil {
		t.Fatal("rollback after request_started was accepted")
	}
}

func TestNextcloudMutationPostMarkerNoEffectClaimsRemainReconciliationRequiredPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	adapter := &acceptanceNextcloudAdapter{notApplied: true}
	processor, err := NewProcessor(repository, adapter)
	if err != nil {
		t.Fatal(err)
	}

	trashFixture := insertNextcloudMutationFixture(t, ctx, pool, "nextcloud-not-applied-trash")
	pending, err := repository.Apply(ctx, trashFixture.Actor, Input{AssetID: trashFixture.AssetID, ExpectedRevisionID: trashFixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "nextcloud-not-applied-trash"})
	if err != nil || pending.ActiveMutation == nil {
		t.Fatalf("not-applied trash Apply=%+v err=%v", pending, err)
	}
	claimed := claimNextcloudMutationJob(t, ctx, pool, jobRepository, pending.ActiveMutation.MutationID, "nextcloud-not-applied-trash-worker")
	if err = processor.ProcessSourceMutation(ctx, claimed); err != nil {
		t.Fatalf("ambiguous trash processor=%v", err)
	}
	if got := directLifecycleState(t, ctx, pool, trashFixture.AssetID); got.state != string(TrashPending) || got.generation != 1 {
		t.Fatalf("ambiguous trash local state=%+v, want pending generation 1", got)
	}
	assertNextcloudRemoteState(t, ctx, pool, pending.ActiveMutation.MutationID, "reconcile_required")
	assertNextcloudPendingWithoutTerminal(t, ctx, pool, trashFixture.AssetID, pending.ActiveMutation.MutationID, claimed.ID)

	// Build a verified trash first. A still-present exact Trashbin entry after
	// request_started is not causal proof that MOVE never happened.
	restoreFixture := insertNextcloudMutationFixture(t, ctx, pool, "nextcloud-not-applied-restore")
	adapter.notApplied = false
	trashPending, err := repository.Apply(ctx, restoreFixture.Actor, Input{AssetID: restoreFixture.AssetID, ExpectedRevisionID: restoreFixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "nextcloud-not-applied-restore-trash"})
	if err != nil || trashPending.ActiveMutation == nil {
		t.Fatalf("restore lane trash Apply=%v", err)
	}
	claimed = claimNextcloudMutationJob(t, ctx, pool, jobRepository, trashPending.ActiveMutation.MutationID, "nextcloud-not-applied-restore-trash-worker")
	if err = processor.ProcessSourceMutation(ctx, claimed); err != nil {
		t.Fatalf("restore lane trash processor=%v", err)
	}
	assertNextcloudRemoteState(t, ctx, pool, trashPending.ActiveMutation.MutationID, "verified")
	adapter.notApplied = true
	restorePending, err := repository.Apply(ctx, restoreFixture.Actor, Input{AssetID: restoreFixture.AssetID, ExpectedRevisionID: restoreFixture.RevisionID, ExpectedGeneration: 2, Operation: Restore, IdempotencyKey: "nextcloud-not-applied-restore"})
	if err != nil || restorePending.ActiveMutation == nil || restorePending.LifecycleState != RestorePending {
		t.Fatalf("not-applied restore Apply=%+v err=%v", restorePending, err)
	}
	claimed = claimNextcloudMutationJob(t, ctx, pool, jobRepository, restorePending.ActiveMutation.MutationID, "nextcloud-not-applied-restore-worker")
	if err = processor.ProcessSourceMutation(ctx, claimed); err != nil {
		t.Fatalf("ambiguous restore processor=%v", err)
	}
	if got := directLifecycleState(t, ctx, pool, restoreFixture.AssetID); got.state != string(RestorePending) || got.generation != 3 {
		t.Fatalf("ambiguous restore local state=%+v, want pending generation 3", got)
	}
	assertNextcloudRemoteState(t, ctx, pool, restorePending.ActiveMutation.MutationID, "reconcile_required")
	assertNextcloudPendingWithoutTerminal(t, ctx, pool, restoreFixture.AssetID, restorePending.ActiveMutation.MutationID, claimed.ID)
}

func TestNextcloudMutationOriginPublicationFailureDefersWithoutTerminalEvidencePostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertNextcloudMutationFixture(t, ctx, pool, "origin-publication-failure")
	adapter := &acceptanceNextcloudAdapter{publicationErr: errors.New("origin fence lost")}
	processor, err := NewProcessor(repository, adapter)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "origin-publication-failure"})
	if err != nil || pending.ActiveMutation == nil {
		t.Fatalf("Apply=%+v err=%v", pending, err)
	}
	claimed := claimNextcloudMutationJob(t, ctx, pool, jobRepository, pending.ActiveMutation.MutationID, "origin-publication-failure-worker")
	if err = processor.ProcessSourceMutation(ctx, claimed); err != nil {
		t.Fatalf("publication-loss reconciliation=%v", err)
	}
	if adapter.markerCalls != 1 || adapter.remoteCalls != 1 {
		t.Fatalf("publication loss did not follow the remote effect: markers=%d remote=%d", adapter.markerCalls, adapter.remoteCalls)
	}
	assertNextcloudRemoteState(t, ctx, pool, pending.ActiveMutation.MutationID, "reconcile_required")
	assertNextcloudPendingWithoutTerminal(t, ctx, pool, fixture.AssetID, pending.ActiveMutation.MutationID, claimed.ID)
	var evidenceCount int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.nextcloud_mutation_remote_evidence WHERE mutation_id=$1::uuid`, pending.ActiveMutation.MutationID).Scan(&evidenceCount); err != nil {
		t.Fatal(err)
	}
	if evidenceCount != 0 {
		t.Fatalf("origin publication failure wrote %d remote evidence rows", evidenceCount)
	}
}

func assertNextcloudPendingWithoutTerminal(t *testing.T, ctx context.Context, pool *pgxpool.Pool, assetID, mutationID, jobID string) {
	t.Helper()
	var terminalEvents, terminalAudits int
	var jobState string
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE transition IN ('completed','rolled_back')), (SELECT count(*) FROM carlina.audit_events WHERE subject_id=$2 AND event_type LIKE 'source_mutation.%' AND details->>'transition' IN ('completed','rolled_back')), (SELECT state FROM carlina.jobs WHERE job_id=$3::uuid) FROM carlina.asset_lifecycle_events WHERE asset_id=$1::uuid AND mutation_id=$2::uuid`, assetID, mutationID, jobID).Scan(&terminalEvents, &terminalAudits, &jobState); err != nil {
		t.Fatal(err)
	}
	if terminalEvents != 0 || terminalAudits != 0 || jobState != "queued" {
		t.Fatalf("ambiguous DAV result terminal events=%d audits=%d job=%s, want no terminal publication and queued reconciliation", terminalEvents, terminalAudits, jobState)
	}
}

func TestNextcloudMutationMarkerAndAmbiguousRemoteAcceptancePostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertNextcloudMutationFixture(t, ctx, pool, "marker-acceptance")
	noEffectPending, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "marker-preflight"})
	if err != nil || noEffectPending.ActiveMutation == nil {
		t.Fatalf("preflight pending=%+v err=%v", noEffectPending, err)
	}
	noEffectAdapter := &acceptanceNextcloudAdapter{preflightErr: ErrRemoteTruthUncertain}
	noEffectProcessor, err := NewProcessor(repository, noEffectAdapter)
	if err != nil {
		t.Fatal(err)
	}
	noEffectJob := claimNextcloudMutationJob(t, ctx, pool, jobRepository, noEffectPending.ActiveMutation.MutationID, "marker-preflight-worker")
	if err = noEffectProcessor.ProcessSourceMutation(ctx, noEffectJob); !errors.Is(err, ErrRemoteTruthUncertain) {
		t.Fatalf("preflight error=%v, want remote-truth uncertainty", err)
	}
	if noEffectAdapter.markerCalls != 0 || noEffectAdapter.remoteCalls != 0 {
		t.Fatalf("preflight failure crossed remote marker/effect boundary: markers=%d remote=%d", noEffectAdapter.markerCalls, noEffectAdapter.remoteCalls)
	}
	assertNextcloudRemoteState(t, ctx, pool, noEffectPending.ActiveMutation.MutationID, "not_sent")
	if got := directLifecycleState(t, ctx, pool, fixture.AssetID); got.state != string(TrashPending) || got.generation != 1 {
		t.Fatalf("preflight failure changed lifecycle=%+v", got)
	}
	if _, err = noEffectProcessor.FailSourceMutation(ctx, noEffectJob, jobs.Failure{Code: "source.preflight_failed", Message: "preflight failed", Retryable: false}); err != nil {
		t.Fatalf("preflight terminal rollback=%v", err)
	}

	fixture = insertNextcloudMutationFixture(t, ctx, pool, "marker-ambiguity")
	pending, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "marker-ambiguity"})
	if err != nil || pending.ActiveMutation == nil {
		t.Fatalf("ambiguity pending=%+v err=%v", pending, err)
	}
	adapter := &acceptanceNextcloudAdapter{executeErr: ErrRemoteTruthUncertain}
	processor, err := NewProcessor(repository, adapter)
	if err != nil {
		t.Fatal(err)
	}
	job := claimNextcloudMutationJob(t, ctx, pool, jobRepository, pending.ActiveMutation.MutationID, "marker-ambiguity-worker")
	if err = processor.ProcessSourceMutation(ctx, job); err != nil {
		t.Fatalf("post-marker ambiguity defer=%v", err)
	}
	if adapter.markerCalls != 1 || adapter.remoteCalls != 1 {
		t.Fatalf("marker/effect ordering markers=%d remote=%d, want 1/1", adapter.markerCalls, adapter.remoteCalls)
	}
	assertNextcloudRemoteState(t, ctx, pool, pending.ActiveMutation.MutationID, "reconcile_required")
	if got := directLifecycleState(t, ctx, pool, fixture.AssetID); got.state != string(TrashPending) || got.generation != 1 {
		t.Fatalf("ambiguous response changed lifecycle=%+v", got)
	}
	adapter.executeErr = nil
	adapter.notApplied = true
	job = claimNextcloudMutationJob(t, ctx, pool, jobRepository, pending.ActiveMutation.MutationID, "marker-ambiguity-reconciler")
	if err = processor.ProcessSourceMutation(ctx, job); err != nil {
		t.Fatalf("causally ambiguous reconciliation=%v", err)
	}
	if got := directLifecycleState(t, ctx, pool, fixture.AssetID); got.state != string(TrashPending) || got.generation != 1 {
		t.Fatalf("causally ambiguous reconciliation changed lifecycle=%+v", got)
	}
	assertNextcloudRemoteState(t, ctx, pool, pending.ActiveMutation.MutationID, "reconcile_required")
	assertNextcloudJobState(t, ctx, pool, pending.ActiveMutation.MutationID, "queued", 0)
}

func TestNextcloudMutationCredentialHoldRotationAndPostMarkerRevocationPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)

	// A command retains the exact superseded envelope it published. Rotation
	// therefore cannot make a pending request silently switch credentials or
	// lose the cleanup hold before remote truth is terminal.
	rotated := insertNextcloudMutationFixture(t, ctx, pool, "credential-rotation")
	pending, err := repository.Apply(ctx, rotated.Actor, Input{AssetID: rotated.AssetID, ExpectedRevisionID: rotated.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "credential-rotation"})
	if err != nil || pending.ActiveMutation == nil {
		t.Fatalf("rotation Apply=%+v err=%v", pending, err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.connector_credentials SET state='superseded',revoked_at=clock_timestamp() WHERE credential_id=$1::uuid`, rotated.CredentialID); err != nil {
		t.Fatalf("supersede held credential=%v", err)
	}
	adapter := &acceptanceNextcloudAdapter{}
	processor, err := NewProcessor(repository, adapter)
	if err != nil {
		t.Fatal(err)
	}
	job := claimNextcloudMutationJob(t, ctx, pool, jobRepository, pending.ActiveMutation.MutationID, "credential-rotation-worker")
	if err = processor.ProcessSourceMutation(ctx, job); err != nil {
		t.Fatalf("superseded credential mutation=%v", err)
	}
	assertNextcloudRemoteState(t, ctx, pool, pending.ActiveMutation.MutationID, "verified")
	var released bool
	if err = pool.QueryRow(ctx, `SELECT released_at IS NOT NULL FROM carlina.nextcloud_mutation_credential_holds WHERE mutation_id=$1::uuid`, pending.ActiveMutation.MutationID).Scan(&released); err != nil {
		t.Fatal(err)
	}
	if !released {
		t.Fatal("verified mutation retained superseded credential hold")
	}

	// Once the marker commits, a concurrent revocation is no longer allowed to
	// erase the remote result. The terminal publication records the verified
	// truth while the ordinary live authority remains fenced for later commands.
	afterMarker := insertNextcloudMutationFixture(t, ctx, pool, "post-marker-revocation")
	pending, err = repository.Apply(ctx, afterMarker.Actor, Input{AssetID: afterMarker.AssetID, ExpectedRevisionID: afterMarker.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "post-marker-revocation"})
	if err != nil || pending.ActiveMutation == nil {
		t.Fatalf("post-marker Apply=%+v err=%v", pending, err)
	}
	postMarkerAdapter := &acceptanceNextcloudAdapter{afterMarker: func() error {
		_, callbackErr := pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='post-marker-acceptance' WHERE session_id=$1::uuid`, afterMarker.Actor.SessionID)
		if callbackErr != nil {
			return callbackErr
		}
		// Model a source-reconcile/revocation writer winning immediately after
		// request_started. Completion must still publish immutable remote truth;
		// the changed selection authority only affects later visibility.
		_, callbackErr = pool.Exec(ctx, `UPDATE carlina.source_selection_decisions SET action='exclude',evaluated_at=clock_timestamp() WHERE source_object_id=$1::uuid AND policy_id=$2::uuid`, afterMarker.ObjectID, afterMarker.SelectionID)
		return callbackErr
	}}
	processor, err = NewProcessor(repository, postMarkerAdapter)
	if err != nil {
		t.Fatal(err)
	}
	job = claimNextcloudMutationJob(t, ctx, pool, jobRepository, pending.ActiveMutation.MutationID, "post-marker-revocation-worker")
	if err = processor.ProcessSourceMutation(ctx, job); err != nil {
		t.Fatalf("post-marker revocation publication=%v", err)
	}
	assertNextcloudRemoteState(t, ctx, pool, pending.ActiveMutation.MutationID, "verified")
	if got := directLifecycleState(t, ctx, pool, afterMarker.AssetID); got.state != string(Trashed) || got.generation != 2 {
		t.Fatalf("post-marker revocation lifecycle=%+v", got)
	}
}

func TestNextcloudMutationAuthorityDriftBeforeMarkerPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	cases := []struct {
		name   string
		mutate func(context.Context, *pgxpool.Pool, nextcloudMutationFixture) error
	}{
		{name: "session", mutate: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture) error {
			_, err := pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='before-marker' WHERE session_id=$1::uuid`, f.Actor.SessionID)
			return err
		}},
		{name: "membership", mutate: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture) error {
			_, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp(),membership_revision=membership_revision+1 WHERE library_id=$1::uuid AND user_id=$2::uuid`, f.LibraryID, f.UserID)
			return err
		}},
		{name: "grant", mutate: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture) error {
			_, err := pool.Exec(ctx, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp(),grant_revision=grant_revision+1 WHERE source_grant_id=$1::uuid`, f.GrantID)
			return err
		}},
		{name: "selection", mutate: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture) error {
			_, err := pool.Exec(ctx, `UPDATE carlina.source_selection_decisions SET action='exclude',evaluated_at=clock_timestamp() WHERE source_object_id=$1::uuid AND policy_id=$2::uuid`, f.ObjectID, f.SelectionID)
			return err
		}},
		{name: "credential", mutate: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture) error {
			_, err := pool.Exec(ctx, `UPDATE carlina.connector_credentials SET state='revoked',revoked_at=clock_timestamp(),key_id=NULL,nonce=NULL,ciphertext=NULL,envelope_version=envelope_version+1 WHERE credential_id=$1::uuid`, f.CredentialID)
			return err
		}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			fixture := insertNextcloudMutationFixture(t, ctx, pool, "before-marker-"+test.name)
			pending, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "before-marker-" + test.name})
			if err != nil || pending.ActiveMutation == nil {
				t.Fatalf("Apply=%+v err=%v", pending, err)
			}
			if err = test.mutate(ctx, pool, fixture); err != nil {
				t.Fatalf("mutate authority=%v", err)
			}
			adapter := &acceptanceNextcloudAdapter{}
			processor, err := NewProcessor(repository, adapter)
			if err != nil {
				t.Fatal(err)
			}
			job := claimNextcloudMutationJob(t, ctx, pool, jobRepository, pending.ActiveMutation.MutationID, "before-marker-"+test.name)
			if err = processor.ProcessSourceMutation(ctx, job); err == nil {
				t.Fatal("stale authority crossed request marker")
			}
			if adapter.remoteCalls != 0 {
				t.Fatalf("stale authority crossed DAV effect boundary: marker=%d effect=%d", adapter.markerCalls, adapter.remoteCalls)
			}
			assertNextcloudRemoteState(t, ctx, pool, pending.ActiveMutation.MutationID, "not_sent")
			if got := directLifecycleState(t, ctx, pool, fixture.AssetID); got.state != string(TrashPending) || got.generation != 1 {
				t.Fatalf("stale authority changed lifecycle=%+v", got)
			}
			if _, err = processor.FailSourceMutation(ctx, job, jobs.Failure{Code: "source.authority_stale", Message: "authority changed before remote marker", Retryable: false}); err != nil {
				t.Fatalf("stale authority rollback=%v", err)
			}
		})
	}
}

func TestNextcloudMutationSourceObservationDriftPreservedAndAuditedPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertNextcloudMutationFixture(t, ctx, pool, "source-observation-drift")
	pending, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "source-observation-drift"})
	if err != nil || pending.ActiveMutation == nil {
		t.Fatalf("Apply=%+v err=%v", pending, err)
	}
	var pinnedPath, pinnedName, pinnedETag, pinnedPermissions string
	var pinnedModified *time.Time
	if err = pool.QueryRow(ctx, `SELECT path,name,etag,permissions,modified_at FROM carlina.source_objects WHERE source_object_id=$1::uuid`, fixture.ObjectID).Scan(&pinnedPath, &pinnedName, &pinnedETag, &pinnedPermissions, &pinnedModified); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.source_objects SET path='/stale/path.jpg',name='stale-path.jpg',etag='"stale-etag"',permissions='R',modified_at=clock_timestamp() WHERE source_object_id=$1::uuid`, fixture.ObjectID); err != nil {
		t.Fatalf("stale observation update=%v", err)
	}
	var gotPath, gotName, gotETag, gotPermissions string
	var gotModified *time.Time
	if err = pool.QueryRow(ctx, `SELECT path,name,etag,permissions,modified_at FROM carlina.source_objects WHERE source_object_id=$1::uuid`, fixture.ObjectID).Scan(&gotPath, &gotName, &gotETag, &gotPermissions, &gotModified); err != nil {
		t.Fatal(err)
	}
	if gotPath != pinnedPath || gotName != pinnedName || gotETag != pinnedETag || gotPermissions != pinnedPermissions || !sameAcceptanceTime(gotModified, pinnedModified) {
		t.Fatalf("pending scan republished pinned source facts: got=%q/%q/%q/%q/%v want=%q/%q/%q/%q/%v", gotPath, gotName, gotETag, gotPermissions, gotModified, pinnedPath, pinnedName, pinnedETag, pinnedPermissions, pinnedModified)
	}
	adapter := &acceptanceNextcloudAdapter{}
	processor, err := NewProcessor(repository, adapter)
	if err != nil {
		t.Fatal(err)
	}
	job := claimNextcloudMutationJob(t, ctx, pool, jobRepository, pending.ActiveMutation.MutationID, "source-observation-drift-worker")
	if err = processor.ProcessSourceMutation(ctx, job); err != nil {
		t.Fatalf("pinned source observation processing=%v", err)
	}
	assertNextcloudRemoteState(t, ctx, pool, pending.ActiveMutation.MutationID, "verified")
}

func sameAcceptanceTime(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
}

func TestNextcloudMutationCancellationAndLeaseRecoveryPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)

	// A cancellation before request_started is definite no-effect. It may
	// consume the normal queue terminal transition and rolls back the paired
	// local pending heads in that same transaction.
	cancelFixture := insertNextcloudMutationFixture(t, ctx, pool, "cancel-before-marker")
	cancelPending, err := repository.Apply(ctx, cancelFixture.Actor, Input{AssetID: cancelFixture.AssetID, ExpectedRevisionID: cancelFixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "cancel-before-marker"})
	if err != nil || cancelPending.ActiveMutation == nil {
		t.Fatalf("cancel Apply=%+v err=%v", cancelPending, err)
	}
	cancelAdapter := &acceptanceNextcloudAdapter{}
	cancelProcessor, err := NewProcessor(repository, cancelAdapter)
	if err != nil {
		t.Fatal(err)
	}
	cancelJob := claimNextcloudMutationJob(t, ctx, pool, jobRepository, cancelPending.ActiveMutation.MutationID, "cancel-before-marker-worker")
	if _, err = jobRepository.RequestCancellation(ctx, cancelJob.ID); err != nil {
		t.Fatalf("request cancellation=%v", err)
	}
	if _, err = cancelProcessor.FailSourceMutation(ctx, cancelJob, jobs.Failure{Code: "source.cancelled", Message: "acceptance cancellation", Retryable: false}); err != nil {
		t.Fatalf("cancel rollback=%v", err)
	}
	assertNextcloudRemoteState(t, ctx, pool, cancelPending.ActiveMutation.MutationID, "not_sent")
	if got := directLifecycleState(t, ctx, pool, cancelFixture.AssetID); got.state != string(Active) || got.generation != 2 {
		t.Fatalf("cancelled local lifecycle=%+v", got)
	}
	assertNextcloudJobState(t, ctx, pool, cancelPending.ActiveMutation.MutationID, "cancelled", 0)

	// Reaping a not_sent lease at the retry boundary has the same definite
	// no-effect rollback; no request_started truth is invented.
	reapFixture := insertNextcloudMutationFixture(t, ctx, pool, "reap-not-sent")
	reapPending, err := repository.Apply(ctx, reapFixture.Actor, Input{AssetID: reapFixture.AssetID, ExpectedRevisionID: reapFixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "reap-not-sent"})
	if err != nil || reapPending.ActiveMutation == nil {
		t.Fatalf("reap not-sent Apply=%+v err=%v", reapPending, err)
	}
	reapJob := claimNextcloudMutationJob(t, ctx, pool, jobRepository, reapPending.ActiveMutation.MutationID, "reap-not-sent-worker")
	if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET failure_count=max_attempts-1,lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, reapJob.ID); err != nil {
		t.Fatal(err)
	}
	reapProcessor, err := NewProcessor(repository, &acceptanceNextcloudAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	summary, err := reapProcessor.ReapExpiredSourceMutations(ctx, 20)
	if err != nil || summary.Dead != 1 {
		t.Fatalf("not-sent reaper summary=%+v err=%v", summary, err)
	}
	assertNextcloudRemoteState(t, ctx, pool, reapPending.ActiveMutation.MutationID, "not_sent")
	if got := directLifecycleState(t, ctx, pool, reapFixture.AssetID); got.state != string(Active) || got.generation != 2 {
		t.Fatalf("reaped not-sent lifecycle=%+v", got)
	}
	assertNextcloudJobState(t, ctx, pool, reapPending.ActiveMutation.MutationID, "dead", 5)

	// Once request_started is durable, lease recovery only requeues truth
	// reconciliation and must not spend the failure budget or roll back local
	// state. A later source-present observation remains causally ambiguous: an
	// external actor could have restored the object after Carlina's DELETE.
	startedFixture := insertNextcloudMutationFixture(t, ctx, pool, "reap-request-started")
	startedPending, err := repository.Apply(ctx, startedFixture.Actor, Input{AssetID: startedFixture.AssetID, ExpectedRevisionID: startedFixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "reap-request-started"})
	if err != nil || startedPending.ActiveMutation == nil {
		t.Fatalf("request-started Apply=%+v err=%v", startedPending, err)
	}
	startedJob := claimNextcloudMutationJob(t, ctx, pool, jobRepository, startedPending.ActiveMutation.MutationID, "reap-request-started-worker")
	if _, err = pool.Exec(ctx, `UPDATE carlina.nextcloud_mutation_remote_states SET state='request_started',request_started_at=clock_timestamp(),request_started_job_id=$2::uuid,request_started_attempt=$3,request_started_lease_token=$4::uuid,generation=generation+1 WHERE mutation_id=$1::uuid`, startedPending.ActiveMutation.MutationID, startedJob.ID, startedJob.AttemptCount, startedJob.LeaseToken); err != nil {
		t.Fatalf("request-started marker fixture=%v", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, startedJob.ID); err != nil {
		t.Fatal(err)
	}
	startedProcessor, err := NewProcessor(repository, &acceptanceNextcloudAdapter{notApplied: true})
	if err != nil {
		t.Fatal(err)
	}
	summary, err = startedProcessor.ReapExpiredSourceMutations(ctx, 20)
	if err != nil || summary.Retried != 1 || summary.Dead != 0 || summary.Cancelled != 0 {
		t.Fatalf("request-started reaper summary=%+v err=%v", summary, err)
	}
	assertNextcloudRemoteState(t, ctx, pool, startedPending.ActiveMutation.MutationID, "request_started")
	if got := directLifecycleState(t, ctx, pool, startedFixture.AssetID); got.state != string(TrashPending) || got.generation != 1 {
		t.Fatalf("request-started reaper rolled back=%+v", got)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET priority=32767,available_at=clock_timestamp() WHERE job_id=$1::uuid`, startedJob.ID); err != nil {
		t.Fatal(err)
	}
	reconciledJob := claimNextcloudMutationJob(t, ctx, pool, jobRepository, startedPending.ActiveMutation.MutationID, "reap-request-started-reconciler")
	if err = startedProcessor.ProcessSourceMutation(ctx, reconciledJob); err != nil {
		t.Fatalf("request-started causally ambiguous reconciliation=%v", err)
	}
	assertNextcloudRemoteState(t, ctx, pool, startedPending.ActiveMutation.MutationID, "reconcile_required")
	if got := directLifecycleState(t, ctx, pool, startedFixture.AssetID); got.state != string(TrashPending) || got.generation != 1 {
		t.Fatalf("request-started reconciliation changed lifecycle=%+v", got)
	}
	assertNextcloudJobState(t, ctx, pool, startedPending.ActiveMutation.MutationID, "queued", 0)
}

func assertNextcloudJobState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, mutationID, wantState string, wantFailureCount int) {
	t.Helper()
	var state string
	var failureCount int
	if err := pool.QueryRow(ctx, `SELECT state,failure_count FROM carlina.jobs WHERE idempotency_key='source.mutation.'||$1::text`, mutationID).Scan(&state, &failureCount); err != nil {
		t.Fatal(err)
	}
	if state != wantState || failureCount != wantFailureCount {
		t.Fatalf("mutation job state=%s failure_count=%d, want %s/%d", state, failureCount, wantState, wantFailureCount)
	}
}

func TestNextcloudMutationRestoreMaterializationHistoricalTuplePostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)

	// A fresh restore observation (including the actual requalified media type,
	// ETag and renamed path) applies the current root and selection policy, then
	// atomically queues ordinary fenced materialization. The immutable original
	// blob remains untouched.
	fresh := insertNextcloudMutationFixture(t, ctx, pool, "restore-materialization-fresh")
	freshAdapter := &acceptanceNextcloudAdapter{planRestoredMaterialization: true, restorePath: "/Photos/renamed-a.jpg", restoreName: "renamed-a.jpg", restoreETag: `"fresh-etag"`, restoreBytes: 19, restoreMediaType: "image/heic", restorePermissions: "RDNVCKD"}
	processor, err := NewProcessor(repository, freshAdapter)
	if err != nil {
		t.Fatal(err)
	}
	trash, err := repository.Apply(ctx, fresh.Actor, Input{AssetID: fresh.AssetID, ExpectedRevisionID: fresh.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "restore-materialization-fresh-trash"})
	if err != nil || trash.ActiveMutation == nil {
		t.Fatalf("fresh trash Apply=%+v err=%v", trash, err)
	}
	job := claimNextcloudMutationJob(t, ctx, pool, jobRepository, trash.ActiveMutation.MutationID, "restore-materialization-fresh-trash")
	if err = processor.ProcessSourceMutation(ctx, job); err != nil {
		t.Fatalf("fresh trash=%v", err)
	}
	restore, err := repository.Apply(ctx, fresh.Actor, Input{AssetID: fresh.AssetID, ExpectedRevisionID: fresh.RevisionID, ExpectedGeneration: 2, Operation: Restore, IdempotencyKey: "restore-materialization-fresh"})
	if err != nil || restore.ActiveMutation == nil {
		t.Fatalf("fresh restore Apply=%+v err=%v", restore, err)
	}
	job = claimNextcloudMutationJob(t, ctx, pool, jobRepository, restore.ActiveMutation.MutationID, "restore-materialization-fresh-worker")
	if err = processor.ProcessSourceMutation(ctx, job); err != nil {
		t.Fatalf("fresh restore=%v", err)
	}
	if freshAdapter.plannedReconciliations != 0 || freshAdapter.plannedMaterializations != 1 {
		t.Fatalf("fresh restore requalification plan=%d materializations=%d, want reconcile 0/materialization 1", freshAdapter.plannedReconciliations, freshAdapter.plannedMaterializations)
	}
	if freshAdapter.restoredObjectState != "active" {
		t.Fatalf("fresh restore requalification observed source state=%q, want active", freshAdapter.restoredObjectState)
	}
	var restoredState, restoredPath, restoredETag, restoredMediaType string
	if err = pool.QueryRow(ctx, `SELECT state,path,etag,media_type FROM carlina.source_objects WHERE source_object_id=$1::uuid`, fresh.ObjectID).Scan(&restoredState, &restoredPath, &restoredETag, &restoredMediaType); err != nil {
		t.Fatal(err)
	}
	if restoredState != "active" || restoredPath != "/Photos/renamed-a.jpg" || restoredETag != `"fresh-etag"` || restoredMediaType != "image/heic" {
		t.Fatalf("fresh restored source projection=%q/%q/%q/%q", restoredState, restoredPath, restoredETag, restoredMediaType)
	}
	var count int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_materializations WHERE source_object_id=$1::uuid AND asset_id=$2::uuid`, fresh.ObjectID, fresh.AssetID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("fresh restore materialization history=%d, want historical cache plus one fenced refresh", count)
	}
	var reconcileJobs int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs WHERE queue='source' AND kind='source.reconcile' AND payload->>'source_object_id'=$1`, fresh.ObjectID).Scan(&reconcileJobs); err != nil {
		t.Fatal(err)
	}
	if reconcileJobs != 0 {
		t.Fatalf("fresh restore unexpectedly queued periodic reconciliation jobs=%d", reconcileJobs)
	}
	freshStatus, err := repository.Status(ctx, fresh.Actor, fresh.AssetID)
	if err != nil {
		t.Fatalf("fresh restore materialization-gap Status=%v", err)
	}
	if freshStatus.Editable || len(freshStatus.AllowedOperations) != 0 {
		t.Fatalf("fresh restore materialization-gap status=%+v, want readable but non-editable", freshStatus)
	}

	// The same historical tuple remains a valid current cache only when its
	// immutable revision filename and Last-Modified witness also match. Current
	// policy requalification still activates the object, but it must not enqueue
	// a duplicate materialization row that would silently suppress the cache.
	historical := insertNextcloudMutationFixture(t, ctx, pool, "restore-materialization-historical")
	historicalAdapter := &acceptanceNextcloudAdapter{planRestoredMaterialization: true}
	processor, err = NewProcessor(repository, historicalAdapter)
	if err != nil {
		t.Fatal(err)
	}
	trash, err = repository.Apply(ctx, historical.Actor, Input{AssetID: historical.AssetID, ExpectedRevisionID: historical.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "restore-materialization-historical-trash"})
	if err != nil || trash.ActiveMutation == nil {
		t.Fatalf("historical trash Apply=%+v err=%v", trash, err)
	}
	job = claimNextcloudMutationJob(t, ctx, pool, jobRepository, trash.ActiveMutation.MutationID, "restore-materialization-historical-trash")
	if err = processor.ProcessSourceMutation(ctx, job); err != nil {
		t.Fatalf("historical trash=%v", err)
	}
	restore, err = repository.Apply(ctx, historical.Actor, Input{AssetID: historical.AssetID, ExpectedRevisionID: historical.RevisionID, ExpectedGeneration: 2, Operation: Restore, IdempotencyKey: "restore-materialization-historical"})
	if err != nil || restore.ActiveMutation == nil {
		t.Fatalf("historical restore Apply=%+v err=%v", restore, err)
	}
	job = claimNextcloudMutationJob(t, ctx, pool, jobRepository, restore.ActiveMutation.MutationID, "restore-materialization-historical-worker")
	if err = processor.ProcessSourceMutation(ctx, job); err != nil {
		t.Fatalf("historical restore=%v", err)
	}
	if historicalAdapter.plannedReconciliations != 0 || historicalAdapter.plannedMaterializations != 0 {
		t.Fatalf("historical exact cache materializations=%d reconciliations=%d, want no duplicate work", historicalAdapter.plannedMaterializations, historicalAdapter.plannedReconciliations)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_materializations WHERE source_object_id=$1::uuid AND asset_id=$2::uuid`, historical.ObjectID, historical.AssetID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("historical exact tuple materializations=%d, want 1", count)
	}
	historicalStatus, err := repository.Status(ctx, historical.Actor, historical.AssetID)
	if err != nil {
		t.Fatalf("historical exact cache Status=%v", err)
	}
	if !historicalStatus.Editable || len(historicalStatus.AllowedOperations) != 1 || historicalStatus.AllowedOperations[0] != Trash {
		t.Fatalf("historical exact cache status=%+v, want editable trash", historicalStatus)
	}
}

func TestNextcloudMutationRestoreQualificationExclusionRootAndRevocationPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	for _, test := range []struct {
		name        string
		restorePath string
		afterMarker func(context.Context, *pgxpool.Pool, nextcloudMutationFixture, string) error
	}{
		{name: "excluded", restorePath: "/Photos/excluded.jpg", afterMarker: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture, _ string) error {
			_, err := pool.Exec(ctx, `UPDATE carlina.source_selection_decisions SET action='exclude',evaluated_at=clock_timestamp() WHERE source_object_id=$1::uuid AND policy_id=$2::uuid`, f.ObjectID, f.SelectionID)
			return err
		}},
		{name: "outside-root", restorePath: "/Outside/restored.jpg"},
		{name: "revoked", restorePath: "/Photos/revoked.jpg", afterMarker: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture, _ string) error {
			_, err := pool.Exec(ctx, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp(),grant_revision=grant_revision+1 WHERE source_grant_id=$1::uuid`, f.GrantID)
			return err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := insertNextcloudMutationFixture(t, ctx, pool, "restore-qualification-"+test.name)
			trashAdapter := &acceptanceNextcloudAdapter{}
			processor, err := NewProcessor(repository, trashAdapter)
			if err != nil {
				t.Fatal(err)
			}
			trash, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "restore-qualification-" + test.name + "-trash"})
			if err != nil || trash.ActiveMutation == nil {
				t.Fatalf("trash Apply=%+v err=%v", trash, err)
			}
			job := claimNextcloudMutationJob(t, ctx, pool, jobRepository, trash.ActiveMutation.MutationID, "restore-qualification-"+test.name+"-trash")
			if err = processor.ProcessSourceMutation(ctx, job); err != nil {
				t.Fatalf("trash=%v", err)
			}
			restore, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 2, Operation: Restore, IdempotencyKey: "restore-qualification-" + test.name + "-restore"})
			if err != nil || restore.ActiveMutation == nil {
				t.Fatalf("restore Apply=%+v err=%v", restore, err)
			}
			requalificationAdapter := &acceptanceNextcloudAdapter{planRestoredMaterialization: true, restorePath: test.restorePath, restoreName: "requalified.jpg", restoreETag: `"requalified"`, restoreBytes: 23, restoreMediaType: "image/heic", restorePermissions: "RDNVCKD"}
			if test.name == "excluded" {
				// The worker's marker fence must still observe the pinned include
				// decision. The current-policy exclusion is supplied only to the
				// post-effect qualification phase.
				requalificationAdapter.restoreSelectionAction = "exclude"
			}
			if test.afterMarker != nil {
				requalificationAdapter.afterMarker = func() error {
					return test.afterMarker(ctx, pool, fixture, restore.ActiveMutation.MutationID)
				}
			}
			processor, err = NewProcessor(repository, requalificationAdapter)
			if err != nil {
				t.Fatal(err)
			}
			job = claimNextcloudMutationJob(t, ctx, pool, jobRepository, restore.ActiveMutation.MutationID, "restore-qualification-"+test.name+"-restore")
			if err = processor.ProcessSourceMutation(ctx, job); err != nil {
				t.Fatalf("restore=%v", err)
			}
			if requalificationAdapter.plannedMaterializations != 0 {
				t.Fatalf("%s unexpectedly materialized=%d", test.name, requalificationAdapter.plannedMaterializations)
			}
			if got := directLifecycleState(t, ctx, pool, fixture.AssetID); got.state != string(Active) || got.generation != 4 {
				t.Fatalf("%s lifecycle=%+v, want active generation 4", test.name, got)
			}
			var objectState string
			if err = pool.QueryRow(ctx, `SELECT state FROM carlina.source_objects WHERE source_object_id=$1::uuid`, fixture.ObjectID).Scan(&objectState); err != nil {
				t.Fatal(err)
			}
			if objectState != "missing" {
				t.Fatalf("%s source object state=%q, want hidden missing", test.name, objectState)
			}
			var materializations int
			if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_materializations WHERE source_object_id=$1::uuid`, fixture.ObjectID).Scan(&materializations); err != nil {
				t.Fatal(err)
			}
			if materializations != 1 {
				t.Fatalf("%s materialization history=%d, want unchanged 1", test.name, materializations)
			}
		})
	}
}

func TestNextcloudMutationConcurrentApplyCASPostgreSQL(t *testing.T) {
	ctx, pool, repository, _ := openMutationAcceptance(t)
	fixture := insertNextcloudMutationFixture(t, ctx, pool, "concurrent-cas")
	start := make(chan struct{})
	results := make(chan Status, 2)
	errorsFound := make(chan error, 2)
	var group sync.WaitGroup
	for _, key := range []string{"concurrent-cas-a", "concurrent-cas-b"} {
		group.Add(1)
		go func(idempotencyKey string) {
			defer group.Done()
			<-start
			status, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: idempotencyKey})
			if err != nil {
				errorsFound <- err
				return
			}
			results <- status
		}(key)
	}
	close(start)
	group.Wait()
	close(results)
	close(errorsFound)
	var successes int
	for range results {
		successes++
	}
	var failed int
	for err := range errorsFound {
		failed++
		if !errors.Is(err, ErrGeneration) && !strings.Contains(err.Error(), "40001") && !strings.Contains(strings.ToLower(err.Error()), "serialization") {
			t.Fatalf("concurrent divergent Apply error=%v", err)
		}
	}
	if successes != 1 || failed != 1 {
		t.Fatalf("concurrent divergent Apply successes=%d failures=%d, want 1/1", successes, failed)
	}
	var intents int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_mutation_intents WHERE asset_id=$1::uuid AND target_kind='nextcloud_dav'`, fixture.AssetID).Scan(&intents); err != nil {
		t.Fatal(err)
	}
	if intents != 1 {
		t.Fatalf("concurrent divergent Apply intent count=%d, want 1", intents)
	}
	if got := directLifecycleState(t, ctx, pool, fixture.AssetID); got.state != string(TrashPending) || got.generation != 1 {
		t.Fatalf("concurrent divergent lifecycle=%+v", got)
	}
}

// A test may have several mutations queued, so this claims the named one and
// checks that the lease is for it.
func claimNextcloudMutationJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *jobs.Repository, mutationID, workerID string) jobs.Job {
	t.Helper()
	return claimExactMutationJob(t, ctx, pool, repository, mutationID, workerID)
}

func claimExactMutationJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *jobs.Repository, mutationID, workerID string) jobs.Job {
	t.Helper()
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET priority=-32768 WHERE queue='source' AND kind='source.mutation' AND state='queued' AND idempotency_key IS DISTINCT FROM $1`, "source.mutation."+mutationID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET priority=32767,available_at=clock_timestamp() WHERE queue='source' AND kind='source.mutation' AND idempotency_key=$1`, "source.mutation."+mutationID); err != nil {
		t.Fatal(err)
	}
	job := claimMutationJob(t, ctx, repository, workerID)
	if job.IdempotencyKey != "source.mutation."+mutationID {
		t.Fatalf("claimed source mutation %q, want %q", job.IdempotencyKey, "source.mutation."+mutationID)
	}
	return job
}

func assertSafeMutationStatus(t *testing.T, status Status) {
	t.Helper()
	encoded, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"/Photos/", "fileid", "etag", "href", "password", "ciphertext"} {
		if strings.Contains(strings.ToLower(string(encoded)), strings.ToLower(private)) {
			t.Fatalf("status exposed private source fact %q: %s", private, encoded)
		}
	}
}

func assertNextcloudRemoteState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, mutationID, want string) {
	t.Helper()
	var state string
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.nextcloud_mutation_remote_states WHERE mutation_id=$1::uuid`, mutationID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != want {
		t.Fatalf("remote state=%q, want %q", state, want)
	}
}

func assertNextcloudAuditPrivateProjection(t *testing.T, ctx context.Context, pool *pgxpool.Pool, assetID, mutationID string) {
	t.Helper()
	var details string
	if err := pool.QueryRow(ctx, `SELECT coalesce(string_agg(details::text,E'\n'),'') FROM carlina.audit_events WHERE subject_type='source_mutation' AND subject_id=$1`, mutationID).Scan(&details); err != nil {
		t.Fatal(err)
	}
	if details == "" || strings.Contains(strings.ToLower(details), "path") || strings.Contains(strings.ToLower(details), "href") || strings.Contains(strings.ToLower(details), "etag") || strings.Contains(strings.ToLower(details), "fileid") {
		t.Fatalf("private source facts entered audit details for asset %s: %s", assetID, details)
	}
}

type acceptanceNextcloudAdapter struct {
	preflightCalls int
	executeCalls   int
	markerCalls    int
	remoteCalls    int
	preflightErr   error
	executeErr     error
	publicationErr error
	notApplied     bool
	afterMarker    func() error
	// restoreMediaType is deliberately different from the pinned request's
	// media type in the restore acceptance lane. It models fresh remote
	// requalification after a renamed/root-fallback MOVE.
	restoreMediaType            string
	restorePath                 string
	restoreName                 string
	restoreETag                 string
	restoreBytes                int64
	restoreModified             *time.Time
	restorePermissions          string
	planRestoredMaterialization bool
	plannedMaterializations     int
	plannedReconciliations      int
	restoredObjectState         string
	restoreSelectionAction      string
}

func (a *acceptanceNextcloudAdapter) PreflightNextcloudMutation(context.Context, NextcloudMutationRequest) error {
	a.preflightCalls++
	return nil
}

func (a *acceptanceNextcloudAdapter) PlanRestoredMaterialization(ctx context.Context, tx pgx.Tx, request NextcloudMutationRequest, evidence NextcloudMutationEvidence) error {
	if !a.planRestoredMaterialization {
		return nil
	}
	if err := tx.QueryRow(ctx, `SELECT state FROM carlina.source_objects WHERE source_object_id=$1::uuid`, request.SourceObjectID).Scan(&a.restoredObjectState); err != nil {
		return err
	}
	var rootPath, bindingID, policyID, selectionDigest string
	var selectionGeneration int64
	if err := tx.QueryRow(ctx, `SELECT sg.root_path,binding.source_binding_id::text,binding.active_policy_id::text,binding.selection_generation,policy.definition_digest
		FROM carlina.source_bindings binding
		JOIN carlina.source_grants sg ON sg.source_grant_id=binding.nextcloud_source_grant_id
		JOIN carlina.source_selection_policies policy ON policy.policy_id=binding.active_policy_id AND policy.source_binding_id=binding.source_binding_id
		WHERE binding.source_binding_id=$1::uuid AND sg.source_grant_id=$2::uuid AND sg.connector_account_id=$3::uuid
		  AND binding.state='active' AND sg.state='active'`, request.SourceBindingID, request.SourceGrantID, request.ConnectorID).Scan(&rootPath, &bindingID, &policyID, &selectionGeneration, &selectionDigest); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	if evidence.ObservedPath != rootPath && !strings.HasPrefix(evidence.ObservedPath, rootPath+"/") {
		return nil
	}
	action := a.restoreSelectionAction
	if action == "" {
		if err := tx.QueryRow(ctx, `SELECT action FROM carlina.source_selection_decisions WHERE source_object_id=$1::uuid AND policy_id=$2::uuid`, request.SourceObjectID, policyID).Scan(&action); errors.Is(err, pgx.ErrNoRows) {
			action = "include"
		} else if err != nil {
			return err
		}
	}
	if action != "include" {
		return nil
	}
	relativePath := strings.TrimPrefix(evidence.ObservedPath, rootPath)
	if relativePath == "" {
		relativePath = "/"
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.source_selection_decisions SET normalized_path=$3,action='include',evaluated_at=clock_timestamp() WHERE source_object_id=$1::uuid AND policy_id=$2::uuid`, request.SourceObjectID, policyID, relativePath); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.source_objects SET external_id='fileid:'||$3,path=$4,name=$5,etag=$6,content_length=$7,media_type=$8,modified_at=$9,permissions=$10,state='active',missing_at=NULL,updated_at=clock_timestamp() WHERE source_object_id=$1::uuid AND source_binding_id=$2::uuid AND mutation_id=$11::uuid AND mutation_state='active'`, request.SourceObjectID, bindingID, evidence.RemoteFileID, evidence.ObservedPath, evidence.ObservedName, evidence.ObservedETag, evidence.ObservedBytes, evidence.ObservedMediaType, evidence.ObservedModifiedAt, evidence.ObservedPermissions, request.MutationID); err != nil {
		return err
	}
	a.restoredObjectState = "active"
	var current bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1
		FROM carlina.source_materializations sm
		JOIN carlina.assets asset ON asset.asset_id=sm.asset_id AND asset.library_id=sm.library_id
		JOIN carlina.asset_revisions revision ON revision.revision_id=sm.revision_id AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id
		JOIN carlina.blobs blob ON blob.blob_id=revision.blob_id AND blob.library_id=revision.library_id
		WHERE sm.source_object_id=$1::uuid AND sm.asset_id=asset.asset_id AND sm.state='cached'
		  AND sm.revision_id=asset.current_revision_id AND revision.state='ready' AND blob.state='available'
		  AND sm.source_etag=$2 AND sm.source_byte_length=$3 AND sm.source_media_type=$4
		  AND sm.source_name=$5 AND sm.source_modified_at IS NOT DISTINCT FROM $6::timestamptz
		  AND revision.source_filename=$5 AND revision.source_modified_at IS NOT DISTINCT FROM $6::timestamptz
	)`, request.SourceObjectID, evidence.ObservedETag, evidence.ObservedBytes, evidence.ObservedMediaType, evidence.ObservedName, evidence.ObservedModifiedAt).Scan(&current); err != nil {
		return err
	}
	if current {
		return nil
	}
	var materializationID, jobID string
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&materializationID); err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]string{"materialization_id": materializationID})
	if err != nil {
		return err
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,payload,priority,max_attempts) VALUES('source','source.materialize',$1::jsonb,20,5) RETURNING job_id::text`, payload).Scan(&jobID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_materializations(materialization_id,source_object_id,asset_id,library_id,requested_by,materialization_job_id,source_etag,source_byte_length,source_media_type,source_name,source_modified_at,source_binding_id,selection_policy_id,selection_generation,selection_digest) SELECT $1::uuid,sa.source_object_id,sa.asset_id,sa.library_id,$2::uuid,$3::uuid,$4,$5,$6,$7,$8::timestamptz,$9::uuid,$10::uuid,$11,$12 FROM carlina.source_assets sa WHERE sa.source_object_id=$13::uuid AND sa.asset_id=(SELECT i.asset_id FROM carlina.source_mutation_intents i WHERE i.mutation_id=$14::uuid)`, materializationID, request.ActorUserID, jobID, evidence.ObservedETag, evidence.ObservedBytes, evidence.ObservedMediaType, evidence.ObservedName, evidence.ObservedModifiedAt, bindingID, policyID, selectionGeneration, selectionDigest, request.SourceObjectID, request.MutationID); err != nil {
		return err
	}
	a.plannedMaterializations++
	return nil
}

func (a *acceptanceNextcloudAdapter) PreflightAndExecuteNextcloudMutation(ctx context.Context, request NextcloudMutationRequest, mark func(context.Context) error) (NextcloudMutationExecution, error) {
	a.preflightCalls++
	if a.preflightErr != nil {
		return NextcloudMutationExecution{}, a.preflightErr
	}
	a.markerCalls++
	if err := mark(ctx); err != nil {
		return NextcloudMutationExecution{}, err
	}
	if a.afterMarker != nil {
		if err := a.afterMarker(); err != nil {
			return NextcloudMutationExecution{}, err
		}
	}
	a.remoteCalls++
	if a.executeErr != nil {
		return NextcloudMutationExecution{}, a.executeErr
	}
	return a.ExecuteNextcloudMutation(ctx, request)
}

func (a *acceptanceNextcloudAdapter) ExecuteNextcloudMutation(_ context.Context, request NextcloudMutationRequest) (NextcloudMutationExecution, error) {
	a.executeCalls++
	mediaType := request.MediaType
	if request.Operation == Restore && a.restoreMediaType != "" {
		mediaType = a.restoreMediaType
	}
	if request.Operation == Restore {
		path, name, etag, bytes, modified, permissions := request.Path, request.Name, request.ETag, request.Bytes, request.ModifiedAt, request.Permissions
		if a.restorePath != "" {
			path = a.restorePath
		}
		if a.restoreName != "" {
			name = a.restoreName
		}
		if a.restoreETag != "" {
			etag = a.restoreETag
		}
		if a.restoreBytes != 0 {
			bytes = a.restoreBytes
		}
		if a.restoreModified != nil {
			modified = a.restoreModified
		}
		if a.restorePermissions != "" {
			permissions = a.restorePermissions
		}
		evidence := NextcloudMutationEvidence{RemoteFileID: request.FileID, PrivateHref: path, ObservedPath: path, ObservedName: name, ObservedETag: etag, ObservedBytes: bytes, ObservedMediaType: mediaType, ObservedModifiedAt: modified, ObservedPermissions: permissions, NotApplied: a.notApplied}
		if a.publicationErr != nil {
			return failingTestNextcloudMutationExecution(evidence, a.publicationErr), nil
		}
		return testNextcloudMutationExecution(evidence), nil
	}
	evidence := NextcloudMutationEvidence{RemoteFileID: request.FileID, PrivateHref: "/trash/a.d17", ObservedPath: request.Path, ObservedName: request.Name, ObservedETag: request.ETag, ObservedBytes: request.Bytes, ObservedMediaType: mediaType, ObservedModifiedAt: request.ModifiedAt, ObservedPermissions: request.Permissions, NotApplied: a.notApplied}
	if a.publicationErr != nil {
		return failingTestNextcloudMutationExecution(evidence, a.publicationErr), nil
	}
	return testNextcloudMutationExecution(evidence), nil
}

func insertNextcloudMutationFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, label string) nextcloudMutationFixture {
	t.Helper()
	// Keep the inherited catalog fixture's username below the 64-byte identity
	// limit even when a focused subtest has a descriptive long label.
	base := insertMutationFixture(t, ctx, pool, "nc")
	suffix := strings.ToLower(label) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// The source-backed current revision is part of the same immutable
	// observation tuple as the attached source object. Keep its filename and
	// Last-Modified witness aligned so a restore can make an exact cache
	// decision without inventing a successor revision.
	if _, err = tx.Exec(ctx, `UPDATE carlina.asset_revisions SET source_filename='a.jpg',source_modified_at=NULL WHERE revision_id=$1::uuid AND asset_id=$2::uuid`, base.RevisionID, base.AssetID); err != nil {
		t.Fatal(err)
	}
	var connectorID string
	capabilities := `{"files":{"undelete":true}}`
	originRevisionID, err := testsupport.EnsureNextcloudOriginPin(ctx, tx, "https://nextcloud.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.connector_accounts(user_id,provider,server_url,origin_revision_id,external_subject,login_name,display_name,capabilities,state) VALUES($1::uuid,'nextcloud','https://nextcloud.example.test',$2::uuid,'remote-'||$3,'login-'||$3,'Fixture Nextcloud',$4::jsonb,'active') RETURNING connector_account_id::text`, base.UserID, originRevisionID, suffix, capabilities).Scan(&connectorID); err != nil {
		t.Fatal(err)
	}
	var activeKey *string
	if err = tx.QueryRow(ctx, `SELECT credential_active_key_id FROM carlina.installation WHERE singleton FOR UPDATE`).Scan(&activeKey); err != nil {
		t.Fatal(err)
	}
	if activeKey == nil {
		key := "nextcloud-source-test-key"
		if _, err = tx.Exec(ctx, `UPDATE carlina.installation SET credential_active_key_id=$1,credential_key_generation=1 WHERE singleton`, key); err != nil {
			t.Fatal(err)
		}
		activeKey = &key
	}
	var credentialID string
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.connector_credentials(connector_account_id,secret_kind,key_id,nonce,ciphertext,envelope_version,state) VALUES($1::uuid,'app_password',$2,decode(repeat('a',24),'hex'),decode(repeat('b',34),'hex'),1,'active') RETURNING credential_id::text`, connectorID, *activeKey).Scan(&credentialID); err != nil {
		t.Fatal(err)
	}
	var grantID string
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.source_grants(source_grant_id,connector_account_id,library_id,root_path,state,grant_revision) VALUES(gen_random_uuid(),$1::uuid,$2::uuid,'/Photos','active',1) RETURNING source_grant_id::text`, connectorID, base.LibraryID).Scan(&grantID); err != nil {
		t.Fatal(err)
	}
	var bindingID, policyID string
	if err = tx.QueryRow(ctx, `SELECT source_binding_id::text,active_policy_id::text FROM carlina.source_bindings WHERE nextcloud_source_grant_id=$1::uuid`, grantID).Scan(&bindingID, &policyID); err != nil {
		t.Fatal(err)
	}
	var scanID string
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.source_scans(source_grant_id,grant_revision,pending_paths,started_by,state,completed_at,source_binding_id,selection_policy_id,selection_generation,selection_digest,authority_revision) VALUES($1::uuid,1,ARRAY[]::text[],$2::uuid,'completed',clock_timestamp(),$3::uuid,$4::uuid,1,'e546332b72dbb9c048b90c8b99e22f228607fab3f96ac288c6925b69a80387ff',1) RETURNING scan_id::text`, grantID, base.UserID, bindingID, policyID).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	var objectID string
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.source_objects(source_grant_id,connector_account_id,library_id,source_binding_id,external_id,identity_kind,path,name,is_collection,media_type,etag,content_length,permissions,seen_scan_id) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,'fileid:remote-file-17','fileid','/Photos/a.jpg','a.jpg',false,'image/jpeg','"etag"',11,'RDNVCKD',$5::uuid) RETURNING source_object_id::text`, grantID, connectorID, base.LibraryID, bindingID, scanID).Scan(&objectID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_assets(source_object_id,source_grant_id,connector_account_id,source_binding_id,library_id,asset_id) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6::uuid)`, objectID, grantID, connectorID, bindingID, base.LibraryID, base.AssetID); err != nil {
		t.Fatal(err)
	}
	var materializationJob, inspectionJob string
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('source','source.materialize','succeeded','{}'::jsonb,clock_timestamp()) RETURNING job_id::text`).Scan(&materializationJob); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('source','source.inspect','succeeded','{}'::jsonb,clock_timestamp()) RETURNING job_id::text`).Scan(&inspectionJob); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_materializations(source_object_id,asset_id,library_id,requested_by,materialization_job_id,source_etag,source_byte_length,source_media_type,state,cache_blob_id,revision_id,inspection_job_id,source_binding_id,selection_policy_id,selection_generation,selection_digest,source_name,source_modified_at,completed_at) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,'"etag"',11,'image/jpeg','cached',$6::uuid,$7::uuid,$8::uuid,$9::uuid,$10::uuid,(SELECT selection_generation FROM carlina.source_bindings WHERE source_binding_id=$9::uuid),(SELECT definition_digest FROM carlina.source_selection_policies WHERE policy_id=$10::uuid),(SELECT source_filename FROM carlina.asset_revisions WHERE revision_id=$7::uuid),(SELECT source_modified_at FROM carlina.asset_revisions WHERE revision_id=$7::uuid),clock_timestamp())`, objectID, base.AssetID, base.LibraryID, base.UserID, materializationJob, base.BlobID, base.RevisionID, inspectionJob, bindingID, policyID); err != nil {
		t.Fatal(err)
	}
	var materializationCount int
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM carlina.source_materializations WHERE source_object_id=$1::uuid AND asset_id=$2::uuid`, objectID, base.AssetID).Scan(&materializationCount); err != nil {
		t.Fatal(err)
	}
	if materializationCount != 1 {
		t.Fatalf("nextcloud fixture materialization count=%d, want 1", materializationCount)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var attachmentGeneration int64
	if err = pool.QueryRow(ctx, `SELECT source_attachment_generation FROM carlina.assets WHERE asset_id=$1::uuid`, base.AssetID).Scan(&attachmentGeneration); err != nil {
		t.Fatal(err)
	}
	if attachmentGeneration != 1 {
		t.Fatalf("nextcloud fixture attachment generation=%d, want 1", attachmentGeneration)
	}
	// The shared package also has legacy generic ClaimKind acceptance lanes.
	// Keep unrelated queued source mutations behind this newly-created fixture
	// so those lanes cannot accidentally execute a prior fixture's command.
	if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET priority=-32768 WHERE queue='source' AND kind='source.mutation' AND state='queued'`); err != nil {
		t.Fatal(err)
	}
	return nextcloudMutationFixture{mutationFixture: base, ConnectorID: connectorID, GrantID: grantID, BindingID: bindingID, ObjectID: objectID, CredentialID: credentialID, SelectionID: policyID}
}
