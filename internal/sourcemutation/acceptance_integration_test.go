//go:build integration

package sourcemutation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testmedia"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// These tests deliberately exercise the repository and source.mutation worker
// boundaries against a disposable PostgreSQL database. They never create or
// mutate a Nextcloud source; source-backed coverage only builds a local binding
// fixture whose runtime authority is entirely synthetic and disposable.

type mutationFixture struct {
	LibraryID  string
	AssetID    string
	RevisionID string
	BlobID     string
	UserID     string
	Actor      Actor
	Store      storage.ObjectStore
}

func openMutationAcceptance(t *testing.T) (context.Context, *pgxpool.Pool, *Repository, *jobs.Repository) {
	t.Helper()
	url := testdb.URL(t)
	timeout := 3 * time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	t.Cleanup(cancel)
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 40, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: 2 * time.Second, RetryBase: time.Millisecond, RetryMax: time.Second, ReapLimit: 100})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, pool, repository, jobRepository
}

func TestManagedSourceMutationLifecycleReplayAndWorkerAuthorityPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertMutationFixture(t, ctx, pool, "lifecycle")

	beforeBlob := blobFacts(t, ctx, pool, fixture)
	initial, err := repository.Status(ctx, fixture.Actor, fixture.AssetID)
	if err != nil || initial.LifecycleState != Active || initial.Generation != 0 || !initial.Editable || len(initial.History) != 0 {
		t.Fatalf("initial status = %+v, %v", initial, err)
	}
	trash := Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "lifecycle-trash"}
	pending, err := repository.Apply(ctx, fixture.Actor, trash)
	if err != nil || pending.LifecycleState != TrashPending || pending.Generation != 1 || pending.ActiveMutation == nil {
		t.Fatalf("trash pending = %+v, %v", pending, err)
	}
	replayed, err := repository.Apply(ctx, fixture.Actor, trash)
	if err != nil || !replayed.Replayed || replayed.ActiveMutation == nil || replayed.ActiveMutation.MutationID != pending.ActiveMutation.MutationID {
		t.Fatalf("same replay = %+v, %v", replayed, err)
	}
	divergent := trash
	divergent.Operation = Restore
	if _, err = repository.Apply(ctx, fixture.Actor, divergent); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("divergent replay = %v, want ErrReplayConflict", err)
	}
	staleRevision := trash
	staleRevision.IdempotencyKey = "stale-revision"
	staleRevision.ExpectedRevisionID = "00000000-0000-4000-8000-000000000001"
	if _, err = repository.Apply(ctx, fixture.Actor, staleRevision); !errors.Is(err, ErrRevision) {
		t.Fatalf("stale revision = %v, want ErrRevision", err)
	}
	staleGeneration := trash
	staleGeneration.IdempotencyKey = "stale-generation"
	staleGeneration.ExpectedGeneration = 0
	if _, err = repository.Apply(ctx, fixture.Actor, staleGeneration); !errors.Is(err, ErrGeneration) {
		t.Fatalf("stale generation = %v, want ErrGeneration", err)
	}

	claimed := claimMutationJob(t, ctx, jobRepository, "lifecycle-worker")
	if err = repository.ProcessSourceMutation(ctx, claimed); err != nil {
		t.Fatalf("trash worker = %v", err)
	}
	trashed := directLifecycleState(t, ctx, pool, fixture.AssetID)
	if trashed.state != string(Trashed) || trashed.generation != 2 {
		t.Fatalf("trashed state = %+v, want generation 2", trashed)
	}
	assertBlobFactsUnchanged(t, ctx, pool, fixture, beforeBlob)
	assertMutationLedger(t, ctx, pool, fixture.AssetID, 1, 2, "completed", "trash")

	// The browser command is fenced by its current session. The durable worker
	// intentionally is not: it revalidates current user/membership authority,
	// allowing an in-flight job to finish after ordinary browser expiry.
	if _, err = pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='acceptance' WHERE session_id=$1::uuid`, fixture.Actor.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 2, Operation: Restore, IdempotencyKey: "expired-restore"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired session restore = %v, want ErrNotFound", err)
	}
	workerActor := newMutationActor(t, ctx, pool, fixture.UserID, fixture.LibraryID, "restore-worker")
	restore := Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 2, Operation: Restore, IdempotencyKey: "lifecycle-restore"}
	pending, err = repository.Apply(ctx, workerActor, restore)
	if err != nil || pending.LifecycleState != RestorePending || pending.Generation != 3 {
		t.Fatalf("restore pending = %+v, %v", pending, err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='worker-survives-session-expiry' WHERE session_id=$1::uuid`, workerActor.SessionID); err != nil {
		t.Fatal(err)
	}
	claimed = claimMutationJob(t, ctx, jobRepository, "restore-worker")
	if err = repository.ProcessSourceMutation(ctx, claimed); err != nil {
		t.Fatalf("restore worker after session expiry = %v", err)
	}
	active := directLifecycleState(t, ctx, pool, fixture.AssetID)
	if active.state != string(Active) || active.generation != 4 {
		t.Fatalf("restored state = %+v, want active generation 4", active)
	}
	assertBlobFactsUnchanged(t, ctx, pool, fixture, beforeBlob)
	assertMutationLedger(t, ctx, pool, fixture.AssetID, 3, 4, "completed", "restore")
}

func TestSourceMutationConcurrentWritersAndMembershipRollbackPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertMutationFixture(t, ctx, pool, "race")
	actors := make([]Actor, 0, 8)
	actors = append(actors, fixture.Actor)
	for i := 1; i < 8; i++ {
		actors = append(actors, newMutationActor(t, ctx, pool, fixture.UserID, fixture.LibraryID, "race-"+strconv.Itoa(i)))
	}
	// A contributor membership is sufficient for all eight distinct browser
	// principals; the exact asset/revision generation remains the single CAS.
	var group sync.WaitGroup
	results := make(chan Status, len(actors))
	errorsFound := make(chan error, len(actors))
	for i, actor := range actors {
		group.Add(1)
		go func(index int, principal Actor) {
			defer group.Done()
			status, err := repository.Apply(ctx, principal, Input{
				AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0,
				Operation: Trash, IdempotencyKey: fmt.Sprintf("race-%d", index),
			})
			if err != nil {
				errorsFound <- err
				return
			}
			results <- status
		}(i, actor)
	}
	group.Wait()
	close(results)
	close(errorsFound)
	var successes []Status
	for status := range results {
		successes = append(successes, status)
	}
	for err := range errorsFound {
		if !errors.Is(err, ErrGeneration) {
			t.Errorf("concurrent writer error = %v, want ErrGeneration", err)
		}
	}
	if len(successes) != 1 {
		t.Fatalf("concurrent writers succeeded=%d, want exactly one", len(successes))
	}
	if state := directLifecycleState(t, ctx, pool, fixture.AssetID); state.state != string(TrashPending) || state.generation != 1 {
		t.Fatalf("post-race asset state = %+v, want pending generation 1", state)
	}
	claimed := claimMutationJob(t, ctx, jobRepository, "race-worker")
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, claimed.ID); err != nil {
		t.Fatal(err)
	}
	if reaped, err := repository.ReapExpiredSourceMutations(ctx, 10); err != nil || reaped.Retried != 1 || reaped.Dead != 0 || reaped.Cancelled != 0 {
		t.Fatalf("reap expired source mutation = %+v, %v; want one retry", reaped, err)
	}
	time.Sleep(20 * time.Millisecond)
	claimed = claimMutationJob(t, ctx, jobRepository, "race-worker-reclaimed")
	if err := repository.ProcessSourceMutation(ctx, claimed); err != nil {
		t.Fatal(err)
	}

	// A worker blocked behind a membership revocation must not publish a
	// successful trash. It records a bounded rollback and leaves the asset live.
	second := insertMutationFixture(t, ctx, pool, "rollback")
	pending, err := repository.Apply(ctx, second.Actor, Input{AssetID: second.AssetID, ExpectedRevisionID: second.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "rollback-trash"})
	if err != nil || pending.LifecycleState != TrashPending {
		t.Fatalf("rollback pending = %+v, %v", pending, err)
	}
	claimed = claimMutationJob(t, ctx, jobRepository, "rollback-worker")
	lock := holdMembershipUpdate(t, ctx, pool, second.UserID, second.LibraryID)
	workerDone := make(chan error, 1)
	go func() { workerDone <- repository.ProcessSourceMutation(ctx, claimed) }()
	select {
	case err := <-workerDone:
		t.Fatalf("worker completed before membership lock release: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if _, err = lock.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, second.LibraryID, second.UserID); err != nil {
		t.Fatal(err)
	}
	if err = lock.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-workerDone; err != nil {
		// PostgreSQL correctly aborts a serializable worker that started before
		// the membership revocation committed. The real source worker reports
		// this as retryable durable-job failure; exercise that retry fence here
		// and then run the next claimed attempt to its rollback terminal state.
		if !strings.Contains(err.Error(), "40001") {
			t.Fatalf("rollback worker = %v", err)
		}
		if _, failErr := repository.FailSourceMutation(ctx, claimed, jobs.Failure{Code: "source.mutation_serialization", Message: "retryable acceptance contention", Retryable: true}); failErr != nil {
			t.Fatalf("record retryable rollback failure = %v", failErr)
		}
		time.Sleep(20 * time.Millisecond)
		claimed = claimMutationJob(t, ctx, jobRepository, "rollback-worker-retry")
		if err = repository.ProcessSourceMutation(ctx, claimed); err != nil {
			t.Fatalf("rollback retry worker = %v", err)
		}
	}
	rolledBack := directLifecycleState(t, ctx, pool, second.AssetID)
	if rolledBack.state != string(Active) || rolledBack.generation != 2 {
		t.Fatalf("membership rollback state = %+v, want active generation 2", rolledBack)
	}
	assertMutationLedger(t, ctx, pool, second.AssetID, 1, 2, "rolled_back", "trash")
}

func TestSourceMutationRejectsDirectSQLAndSourceBackedAdapterEffectsPostgreSQL(t *testing.T) {
	ctx, pool, repository, _ := openMutationAcceptance(t)
	fixture := insertMutationFixture(t, ctx, pool, "guards")
	pending, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "guards-trash"})
	if err != nil || pending.ActiveMutation == nil {
		t.Fatalf("guard pending = %+v, %v", pending, err)
	}
	mutationID := pending.ActiveMutation.MutationID
	if _, err = pool.Exec(ctx, `UPDATE carlina.source_mutation_intents SET request_id='forged' WHERE mutation_id=$1::uuid`, mutationID); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("direct intent update = %v, want immutable rejection", err)
	}
	if _, err = pool.Exec(ctx, `DELETE FROM carlina.asset_lifecycle_events WHERE mutation_id=$1::uuid`, mutationID); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("direct lifecycle delete = %v, want immutable rejection", err)
	}
	// A forged audit row cannot authorize an unlinked asset publication. The
	// deferred transition trigger still requires the exact lifecycle event and
	// same-transaction audit generated by the real command/worker.
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = transaction.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,'source_mutation.trash','source_mutation',$4,'success','forged',jsonb_build_object('transition','completed','generation',2))`, fixture.UserID, fixture.Actor.SessionID, fixture.LibraryID, mutationID); err != nil {
		t.Fatal(err)
	}
	if _, err = transaction.Exec(ctx, `UPDATE carlina.assets SET state='trashed',lifecycle_generation=2,lifecycle_mutation_id=$2::uuid,trashed_at=clock_timestamp() WHERE asset_id=$1::uuid`, fixture.AssetID, mutationID); err != nil {
		t.Fatal(err)
	}
	if err = transaction.Commit(ctx); err == nil || !strings.Contains(err.Error(), "unlinked") {
		t.Fatalf("forged asset publication commit = %v, want unlinked rejection", err)
	}

	// A source-backed asset remains read-visible only through its source
	// authority and is not silently converted into a managed-original mutation.
	sourceAsset := insertMutationFixture(t, ctx, pool, "local-source")
	insertLocalSourceAuthority(t, ctx, pool, sourceAsset)
	var attachmentGeneration int64
	if err = pool.QueryRow(ctx, `SELECT source_attachment_generation FROM carlina.assets WHERE asset_id=$1::uuid`, sourceAsset.AssetID).Scan(&attachmentGeneration); err != nil {
		t.Fatal(err)
	}
	if attachmentGeneration != 1 {
		t.Fatalf("source attachment generation=%d, want 1 after source-assets insertion", attachmentGeneration)
	}
	for name, statement := range map[string]string{
		"reset":     `UPDATE carlina.assets SET source_attachment_generation=0 WHERE asset_id=$1::uuid`,
		"arbitrary": `UPDATE carlina.assets SET source_attachment_generation=99 WHERE asset_id=$1::uuid`,
	} {
		t.Run("source attachment generation "+name, func(t *testing.T) {
			if _, guardErr := pool.Exec(ctx, statement, sourceAsset.AssetID); guardErr == nil || !strings.Contains(guardErr.Error(), "source attachment generation") {
				t.Fatalf("direct source attachment generation %s = %v, want guard rejection", name, guardErr)
			}
		})
	}
	before := directLifecycleState(t, ctx, pool, sourceAsset.AssetID)
	if _, err = repository.Apply(ctx, sourceAsset.Actor, Input{AssetID: sourceAsset.AssetID, ExpectedRevisionID: sourceAsset.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "local-unsupported"}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("local source trash = %v, want ErrUnsupported", err)
	}
	after := directLifecycleState(t, ctx, pool, sourceAsset.AssetID)
	if after != before {
		t.Fatalf("unsupported source mutation changed asset: before=%+v after=%+v", before, after)
	}
	var intents int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_mutation_intents WHERE asset_id=$1::uuid`, sourceAsset.AssetID).Scan(&intents); err != nil {
		t.Fatal(err)
	}
	if intents != 0 {
		t.Fatalf("unsupported source mutation intents=%d, want 0", intents)
	}
}

func TestSourceMutationMalformedPayloadDeadLetterRollsBackPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertMutationFixture(t, ctx, pool, "malformed-payload")
	status, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "malformed-payload-trash"})
	if err != nil || status.ActiveMutation == nil {
		t.Fatalf("malformed payload pending = %+v, %v", status, err)
	}
	claimed := claimMutationJob(t, ctx, jobRepository, "malformed-payload-worker")
	claimed.Payload = json.RawMessage(fmt.Sprintf(`{"mutation_id":%q,"execution_generation":999}`, status.ActiveMutation.MutationID))
	if err = repository.ProcessSourceMutation(ctx, claimed); err == nil || (!errors.Is(err, ErrNotFound) && !errors.Is(err, ErrGeneration) && !errors.Is(err, ErrInvalidPayload)) {
		t.Fatalf("malformed payload ProcessSourceMutation = %v, want a fenced payload rejection", err)
	}
	if _, err = repository.FailSourceMutation(ctx, claimed, jobs.Failure{Code: "source.mutation_invalid", Message: "malformed acceptance payload", Retryable: false}); err != nil {
		t.Fatalf("malformed payload terminal failure = %v", err)
	}
	state := directLifecycleState(t, ctx, pool, fixture.AssetID)
	if state.state != string(Active) || state.generation != 2 {
		t.Fatalf("malformed payload rollback state = %+v, want active generation 2", state)
	}
}

func TestSourceMutationDomainLeaseRecoveryAndCancellationPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertMutationFixture(t, ctx, pool, "domain-reaper")
	pending, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "domain-reaper-trash"})
	if err != nil || pending.ActiveMutation == nil {
		t.Fatalf("domain reaper pending = %+v, %v", pending, err)
	}
	claimed := claimMutationJob(t, ctx, jobRepository, "domain-reaper-first")
	if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, claimed.ID); err != nil {
		t.Fatal(err)
	}
	if generic, genericErr := jobRepository.ReapExpiredJobs(ctx); genericErr != nil || generic != 0 {
		t.Fatalf("generic reaper source mutation = %d, %v; want registered kind skipped", generic, genericErr)
	}
	first, err := repository.ReapExpiredSourceMutations(ctx, 10)
	if err != nil || first.Retried != 1 || first.Dead != 0 || first.Cancelled != 0 {
		t.Fatalf("first source mutation recovery = %+v, %v", first, err)
	}
	for attempt := 0; attempt < 4; attempt++ {
		time.Sleep(25 * time.Millisecond)
		claimed = claimMutationJob(t, ctx, jobRepository, fmt.Sprintf("domain-reaper-%d", attempt+2))
		if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, claimed.ID); err != nil {
			t.Fatal(err)
		}
		recovered, recoverErr := repository.ReapExpiredSourceMutations(ctx, 10)
		if recoverErr != nil {
			t.Fatal(recoverErr)
		}
		if attempt < 3 && recovered.Retried != 1 {
			t.Fatalf("retry %d recovery = %+v, want retry", attempt+2, recovered)
		}
		if attempt == 3 && recovered.Dead != 1 {
			t.Fatalf("terminal recovery = %+v, want dead", recovered)
		}
	}
	state := directLifecycleState(t, ctx, pool, fixture.AssetID)
	if state.state != string(Active) || state.generation != 2 {
		t.Fatalf("terminal lease recovery state = %+v, want active generation 2", state)
	}
	assertMutationLedger(t, ctx, pool, fixture.AssetID, 1, 2, "rolled_back", "trash")

	cancelFixture := insertMutationFixture(t, ctx, pool, "domain-reaper-cancel")
	cancelPending, err := repository.Apply(ctx, cancelFixture.Actor, Input{AssetID: cancelFixture.AssetID, ExpectedRevisionID: cancelFixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "domain-reaper-cancel-trash"})
	if err != nil || cancelPending.ActiveMutation == nil {
		t.Fatalf("cancellation pending = %+v, %v", cancelPending, err)
	}
	// A generic queued cancellation is intentionally rejected at commit: the
	// asset remains pending until the source-mutation owner finalizes it.
	var cancelJobID string
	if err = pool.QueryRow(ctx, `SELECT job_id::text FROM carlina.jobs WHERE idempotency_key='source.mutation.'||$1`, cancelPending.ActiveMutation.MutationID).Scan(&cancelJobID); err != nil {
		t.Fatal(err)
	}
	if _, err = jobRepository.RequestCancellation(ctx, cancelJobID); err == nil || !strings.Contains(err.Error(), "terminal lifecycle publication") {
		t.Fatalf("generic queued cancellation = %v, want terminal lifecycle rejection", err)
	}
	if got := directLifecycleState(t, ctx, pool, cancelFixture.AssetID); got.state != string(TrashPending) || got.generation != 1 {
		t.Fatalf("queued cancellation changed pending asset = %+v", got)
	}
	claimed = claimMutationJob(t, ctx, jobRepository, "domain-reaper-cancel")
	if _, err = jobRepository.RequestCancellation(ctx, claimed.ID); err != nil {
		t.Fatalf("request running cancellation = %v", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, claimed.ID); err != nil {
		t.Fatal(err)
	}
	cancelled, err := repository.ReapExpiredSourceMutations(ctx, 10)
	if err != nil || cancelled.Cancelled != 1 || cancelled.Retried != 0 || cancelled.Dead != 0 {
		t.Fatalf("cancelled source mutation recovery = %+v, %v", cancelled, err)
	}
	if got := directLifecycleState(t, ctx, pool, cancelFixture.AssetID); got.state != string(Active) || got.generation != 2 {
		t.Fatalf("cancelled recovery state = %+v, want active generation 2", got)
	}
	assertMutationLedger(t, ctx, pool, cancelFixture.AssetID, 1, 2, "rolled_back", "trash")
}

func TestSourceMutationRejectsNonCanonicalInitialAssetLifecycleStatePostgreSQL(t *testing.T) {
	ctx, pool, _, _ := openMutationAcceptance(t)
	fixture := insertMutationFixture(t, ctx, pool, "initial-guard")
	for name, statement := range map[string]string{
		"initial trashed":    `INSERT INTO carlina.assets(library_id,state,trashed_at) VALUES($1::uuid,'trashed',clock_timestamp())`,
		"initial generation": `INSERT INTO carlina.assets(library_id,lifecycle_generation) VALUES($1::uuid,1)`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := pool.Exec(ctx, statement, fixture.LibraryID); err == nil || !strings.Contains(err.Error(), "initialize active") {
				t.Fatalf("invalid initial asset insert = %v, want source-mutation initial-state rejection", err)
			}
		})
	}
}

func TestSourceMutationIntentRequiresCompositeSessionUserProvenancePostgreSQL(t *testing.T) {
	ctx, pool, _, _ := openMutationAcceptance(t)
	fixture := insertMutationFixture(t, ctx, pool, "intent-provenance")
	other := insertMutationFixture(t, ctx, pool, "intent-provenance-other")
	digest := digestInput(Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 1, Operation: Trash, IdempotencyKey: "forged-session-user"})
	_, err := pool.Exec(ctx, `INSERT INTO carlina.source_mutation_intents(asset_id,library_id,observed_revision_id,execution_generation,operation,target_kind,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,2,'trash','managed_original',$4::uuid,$5::uuid,'forged-session-user','forged-session-user',$6)`, fixture.AssetID, fixture.LibraryID, fixture.RevisionID, fixture.UserID, other.Actor.SessionID, digest)
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "session") {
		t.Fatalf("forged intent session/user provenance = %v, want composite-authority rejection", err)
	}
}

func TestSourceMutationIntentRequiresSameTransactionQueuedJobPostgreSQL(t *testing.T) {
	ctx, pool, _, _ := openMutationAcceptance(t)
	fixture := insertMutationFixture(t, ctx, pool, "missing-mutation-job")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var mutationID string
	if err = tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&mutationID); err != nil {
		t.Fatal(err)
	}
	const requestID = "forged-missing-mutation-job"
	if _, err = tx.Exec(ctx, `
		INSERT INTO carlina.source_mutation_intents(
			mutation_id,asset_id,library_id,observed_revision_id,execution_generation,
			operation,target_kind,created_by_user_id,created_by_session_id,
			request_id,idempotency_key,command_sha256
		) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,1,'trash','managed_original',$5::uuid,$6::uuid,$7,$7,repeat('a',64))
	`, mutationID, fixture.AssetID, fixture.LibraryID, fixture.RevisionID, fixture.UserID, fixture.Actor.SessionID, requestID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `
		INSERT INTO carlina.asset_lifecycle_events(asset_id,library_id,mutation_id,generation,operation,transition,from_state,to_state,observed_revision_id)
		VALUES($1::uuid,$2::uuid,$3::uuid,1,'trash','requested','active','trash_pending',$4::uuid)
	`, fixture.AssetID, fixture.LibraryID, mutationID, fixture.RevisionID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `
		INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details)
		VALUES($1::uuid,$2::uuid,$3::uuid,'source_mutation.trash','source_mutation',$4,'success',$5,jsonb_build_object('operation','trash','transition','requested','generation',1))
	`, fixture.UserID, fixture.Actor.SessionID, fixture.LibraryID, mutationID, requestID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `
		UPDATE carlina.assets
		SET state='trash_pending',lifecycle_generation=1,lifecycle_mutation_id=$2::uuid,
			trashed_at=clock_timestamp(),updated_at=clock_timestamp()
		WHERE asset_id=$1::uuid
	`, fixture.AssetID, mutationID); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err == nil || !strings.Contains(err.Error(), "queued job") {
		t.Fatalf("forged mutation without queued job commit = %v, want queued-job rejection", err)
	}
}

func TestSourceAttachmentGenerationReassignmentPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	source := insertMutationFixture(t, ctx, pool, "attachment-reassign-source")
	insertLocalSourceAuthority(t, ctx, pool, source)
	// The fixture's cached materialization is correctly keyed to the first
	// mapping, so remove that disposable dependent before exercising the schema's
	// otherwise supported mapping reassignment path.
	if _, err := pool.Exec(ctx, `DELETE FROM carlina.source_materializations WHERE asset_id=$1::uuid`, source.AssetID); err != nil {
		t.Fatal(err)
	}
	var targetID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, source.LibraryID).Scan(&targetID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_assets SET asset_id=$2::uuid WHERE asset_id=$1::uuid`, source.AssetID, targetID); err != nil {
		t.Fatalf("reassign source asset to pristine target = %v", err)
	}
	var targetGeneration int64
	if err := pool.QueryRow(ctx, `SELECT source_attachment_generation FROM carlina.assets WHERE asset_id=$1::uuid`, targetID).Scan(&targetGeneration); err != nil {
		t.Fatal(err)
	}
	if targetGeneration != 1 {
		t.Fatalf("reassigned target attachment generation=%d, want 1", targetGeneration)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_assets SET asset_id=asset_id WHERE asset_id=$1::uuid`, targetID); err != nil {
		t.Fatalf("no-op source asset reassignment = %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT source_attachment_generation FROM carlina.assets WHERE asset_id=$1::uuid`, targetID).Scan(&targetGeneration); err != nil || targetGeneration != 1 {
		t.Fatalf("no-op reassignment generation=%d, err=%v; want 1", targetGeneration, err)
	}

	pending := insertMutationAssetInLibrary(t, ctx, pool, source, "attachment-reassign-pending")
	if _, err := repository.Apply(ctx, pending.Actor, Input{AssetID: pending.AssetID, ExpectedRevisionID: pending.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "attachment-reassign-pending"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_assets SET asset_id=$2::uuid WHERE asset_id=$1::uuid`, targetID, pending.AssetID); err == nil || !strings.Contains(err.Error(), "pristine active asset") {
		t.Fatalf("reassign source asset to pending target = %v, want pristine lifecycle rejection", err)
	}
	// Leave the shared package acceptance database with no runnable mutation
	// from this fixture. Later worker-facing tests must not accidentally claim
	// this deliberately-created pending command instead of their own child.
	pendingJob := claimMutationJob(t, ctx, jobRepository, "attachment-reassign-cleanup")
	if err := repository.ProcessSourceMutation(ctx, pendingJob); err != nil {
		t.Fatalf("complete pending reassignment fixture = %v", err)
	}
	if got := directLifecycleState(t, ctx, pool, pending.AssetID); got.state != string(Trashed) || got.generation != 2 {
		t.Fatalf("completed pending reassignment fixture = %+v", got)
	}
}

func TestSourceAttachmentGenerationRepeatableReadLifecycleRacePostgreSQL(t *testing.T) {
	ctx, pool, _, _ := openMutationAcceptance(t)
	repeatablePool := openMutationRepeatableReadPool(t, ctx, pool.Config().ConnString())
	jobRepository, err := jobs.New(repeatablePool, jobs.Options{LeaseDuration: time.Second, RetryBase: time.Millisecond, RetryMax: time.Second, ReapLimit: 20})
	if err != nil {
		t.Fatal(err)
	}
	mutationRepository, err := NewRepository(repeatablePool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("source attachment acquires asset first", func(t *testing.T) {
		fixture, sourceObjectID := insertUnattachedSourceRaceFixture(t, ctx, pool, "race-src-first")
		sourceTx, err := repeatablePool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sourceTx.Rollback(ctx) }()
		if _, err = sourceTx.Exec(ctx, `SELECT asset_id FROM carlina.assets WHERE asset_id=$1::uuid FOR UPDATE`, fixture.AssetID); err != nil {
			t.Fatal(err)
		}
		insertSourceAssetRaceRow(t, ctx, sourceTx, sourceObjectID, fixture)

		applyDone := make(chan error, 1)
		go func() {
			_, applyErr := mutationRepository.Apply(ctx, fixture.Actor, Input{
				AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID,
				ExpectedGeneration: 0, Operation: Trash,
				IdempotencyKey: "attachment-race-source-first",
			})
			applyDone <- applyErr
		}()
		select {
		case applyErr := <-applyDone:
			t.Fatalf("lifecycle command acquired before source attachment commit: %v", applyErr)
		case <-time.After(150 * time.Millisecond):
		}
		if err = sourceTx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if applyErr := <-applyDone; applyErr == nil || (!strings.Contains(applyErr.Error(), "40001") && !errors.Is(applyErr, ErrNotFound) && !errors.Is(applyErr, ErrUnsupported)) {
			t.Fatalf("lifecycle command after source attachment commit = %v, want fenced serialization/authority rejection", applyErr)
		}
		assertSourceAttachmentRaceState(t, ctx, pool, fixture, "active", 0, 1)
	})

	t.Run("lifecycle acquires asset first", func(t *testing.T) {
		fixture, sourceObjectID := insertUnattachedSourceRaceFixture(t, ctx, pool, "race-life-first")
		sourceTx, err := repeatablePool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sourceTx.Rollback(ctx) }()
		// Establish the source session's Repeatable Read snapshot before the
		// lifecycle transaction acquires and commits its valid request.
		if _, err = sourceTx.Exec(ctx, `SELECT asset_id FROM carlina.assets WHERE asset_id=$1::uuid`, fixture.AssetID); err != nil {
			t.Fatal(err)
		}
		status, err := mutationRepository.Apply(ctx, fixture.Actor, Input{
			AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID,
			ExpectedGeneration: 0, Operation: Trash,
			IdempotencyKey: "attachment-race-lifecycle-first",
		})
		if err != nil || status.LifecycleState != TrashPending {
			t.Fatalf("valid lifecycle request before source attachment = %+v, %v", status, err)
		}
		if status.ActiveMutation == nil || status.ActiveMutation.MutationID == "" {
			t.Fatalf("valid lifecycle request did not expose active mutation: %+v", status)
		}
		// The acceptance database may contain unrelated queued jobs from other
		// cases. Make this exact mutation the worker's next candidate without
		// forging its lifecycle/job state; ClaimKind still performs the normal
		// lease and authority checks.
		if _, err = pool.Exec(ctx, `
			UPDATE carlina.jobs
			SET priority=32767
			WHERE queue='source' AND kind='source.mutation'
			  AND idempotency_key='source.mutation.'||$1
		`, status.ActiveMutation.MutationID); err != nil {
			t.Fatalf("prioritize exact lifecycle race job: %v", err)
		}
		if _, err = sourceTx.Exec(ctx, `
			INSERT INTO carlina.source_assets(source_object_id,source_binding_id,library_id,asset_id)
			SELECT $1::uuid,source_binding_id,$2::uuid,$3::uuid
			FROM carlina.source_objects WHERE source_object_id=$1::uuid
		`, sourceObjectID, fixture.LibraryID, fixture.AssetID); err == nil || !strings.Contains(err.Error(), "40001") {
			t.Fatalf("source attachment after lifecycle commit = %v, want Repeatable Read serialization failure", err)
		}
		_ = sourceTx.Rollback(ctx)
		assertSourceAttachmentRaceState(t, ctx, pool, fixture, "trash_pending", 1, 0)
		claimed := claimMutationJob(t, ctx, jobRepository, "attachment-race-lifecycle-worker")
		if want := "source.mutation." + status.ActiveMutation.MutationID; claimed.IdempotencyKey != want {
			t.Fatalf("claimed lifecycle race job key = %q, want exact %q", claimed.IdempotencyKey, want)
		}
		if err = mutationRepository.ProcessSourceMutation(ctx, claimed); err != nil {
			t.Fatal(err)
		}
		assertSourceAttachmentRaceState(t, ctx, pool, fixture, "trashed", 2, 0)
	})
}

func openMutationRepeatableReadPool(t *testing.T, ctx context.Context, databaseURL string) *pgxpool.Pool {
	t.Helper()
	configuration, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	configuration.MaxConns = 20
	configuration.MinConns = 0
	configuration.AfterConnect = func(connectContext context.Context, connection *pgx.Conn) error {
		_, err := connection.Exec(connectContext, `SET default_transaction_isolation='repeatable read'`)
		return err
	}
	repeatablePool, err := pgxpool.NewWithConfig(ctx, configuration)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(repeatablePool.Close)
	return repeatablePool
}

func insertUnattachedSourceRaceFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, label string) (mutationFixture, string) {
	t.Helper()
	source := insertMutationFixture(t, ctx, pool, label+"-source")
	insertLocalSourceAuthority(t, ctx, pool, source)
	var sourceObjectID string
	if err := pool.QueryRow(ctx, `SELECT source_object_id::text FROM carlina.source_assets WHERE asset_id=$1::uuid`, source.AssetID).Scan(&sourceObjectID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM carlina.source_materializations WHERE asset_id=$1::uuid`, source.AssetID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM carlina.source_assets WHERE asset_id=$1::uuid`, source.AssetID); err != nil {
		t.Fatal(err)
	}
	return insertMutationAssetInLibrary(t, ctx, pool, source, label+"-target"), sourceObjectID
}

func insertSourceAssetRaceRow(t *testing.T, ctx context.Context, transaction pgx.Tx, sourceObjectID string, fixture mutationFixture) {
	t.Helper()
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.source_assets(source_object_id,source_binding_id,library_id,asset_id)
		SELECT $1::uuid,source_binding_id,$2::uuid,$3::uuid
		FROM carlina.source_objects WHERE source_object_id=$1::uuid
	`, sourceObjectID, fixture.LibraryID, fixture.AssetID); err != nil {
		t.Fatal(err)
	}
}

func assertSourceAttachmentRaceState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture mutationFixture, wantState string, wantLifecycleGeneration, wantAttachmentGeneration int64) {
	t.Helper()
	var state string
	var lifecycleGeneration, attachmentGeneration int64
	if err := pool.QueryRow(ctx, `SELECT state,lifecycle_generation,source_attachment_generation FROM carlina.assets WHERE asset_id=$1::uuid`, fixture.AssetID).Scan(&state, &lifecycleGeneration, &attachmentGeneration); err != nil {
		t.Fatal(err)
	}
	if state != wantState || lifecycleGeneration != wantLifecycleGeneration || attachmentGeneration != wantAttachmentGeneration {
		t.Fatalf("source attachment race state=%s/%d/%d, want %s/%d/%d", state, lifecycleGeneration, attachmentGeneration, wantState, wantLifecycleGeneration, wantAttachmentGeneration)
	}
	var mappings int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_assets WHERE asset_id=$1::uuid`, fixture.AssetID).Scan(&mappings); err != nil {
		t.Fatal(err)
	}
	wantMappings := 0
	if wantAttachmentGeneration != 0 {
		wantMappings = 1
	}
	if mappings != wantMappings {
		t.Fatalf("source attachment race mappings=%d, want %d", mappings, wantMappings)
	}
}

func TestSourceMutationTimelineActivePartialIndexPlanPostgreSQL(t *testing.T) {
	if os.Getenv("CARLINA_SOURCE_MUTATION_SCALE") != "1" {
		t.Skip("CARLINA_SOURCE_MUTATION_SCALE is not set")
	}
	ctx, pool, _, _ := openMutationAcceptance(t)
	fixture := insertMutationFixture(t, ctx, pool, "scale")
	// The scale lane intentionally creates a large active-state frontier with
	// no source-mutation history rows. The browser Timeline predicate must use
	// the active partial index and never probe lifecycle history per row.
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.assets(library_id,created_at) SELECT $1::uuid,clock_timestamp()-(g * interval '1 second') FROM generate_series(1,140000) AS g`, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.assets WHERE library_id=$1::uuid AND state='active'`, fixture.LibraryID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count < 140001 {
		t.Fatalf("active scale count=%d, want at least 140001", count)
	}
	var plan string
	if err := pool.QueryRow(ctx, `EXPLAIN (ANALYZE, COSTS OFF, FORMAT JSON) SELECT asset_id FROM carlina.assets WHERE library_id=$1::uuid AND state='active' ORDER BY created_at DESC,asset_id LIMIT 80`, fixture.LibraryID).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "assets_library_timeline") || strings.Contains(strings.ToLower(plan), "source_mutation") || strings.Contains(strings.ToLower(plan), "lifecycle_history") {
		t.Fatalf("unexpected active Timeline plan: %s", plan)
	}
}

type lifecycleState struct {
	state      string
	generation int64
}

type blobFact struct {
	blobID, objectKey, sha256         string
	revisionID, filename, revisionSHA string
	width, height                     int
	byteLength                        int64
}

func insertMutationFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, label string) mutationFixture {
	t.Helper()
	suffix := strings.ToLower(label) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	catalogRepository, err := catalog.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	storeKey := "mutation.originals." + strings.ReplaceAll(suffix, "_", "-")
	var storeID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ($1, 'local') RETURNING store_id::text`, storeKey).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	libraryID, err := testsupport.InsertLibraryWithMigrationBinding(ctx, pool,
		"mutation."+strings.ReplaceAll(suffix, "_", "-"), "Source mutation acceptance", storeID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	localStore, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "originals"))
	if err != nil {
		t.Fatal(err)
	}
	ingestor, err := catalog.NewIngestor(catalogRepository, localStore)
	if err != nil {
		t.Fatal(err)
	}
	mediaBytes, err := testmedia.InspectionJPEG()
	if err != nil {
		t.Fatal(err)
	}
	ingested, err := ingestor.Ingest(ctx, catalog.UploadRequest{MaximumBytes: 1 << 20, LibraryID: libraryID, IdempotencyKey: "mutation:" + suffix, Filename: "acceptance.jpg", MediaType: "image/jpeg"}, bytes.NewReader(mediaBytes))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.asset_revisions SET state='ready',inspection_version='acceptance-v1',inspected_at=clock_timestamp(),source_width=24,source_height=16,width=24,height=16,orientation=1 WHERE revision_id=$1::uuid`, ingested.RevisionID); err != nil {
		t.Fatal(err)
	}
	var userID string
	if err = pool.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name,system_role) VALUES($1,$2,'user') RETURNING user_id::text`, "mutation-user."+suffix, "Mutation Acceptance").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,state,location_precision,membership_revision,created_by) VALUES($1::uuid,$2::uuid,'owner','active','exact',1,$2::uuid)`, libraryID, userID); err != nil {
		t.Fatal(err)
	}
	actor := newMutationActor(t, ctx, pool, userID, libraryID, "primary")
	return mutationFixture{LibraryID: libraryID, AssetID: ingested.AssetID, RevisionID: ingested.RevisionID, BlobID: ingested.BlobID, UserID: userID, Actor: actor, Store: localStore}
}

func insertMutationAssetInLibrary(t *testing.T, ctx context.Context, pool *pgxpool.Pool, base mutationFixture, label string) mutationFixture {
	t.Helper()
	catalogRepository, err := catalog.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	ingestor, err := catalog.NewIngestor(catalogRepository, base.Store)
	if err != nil {
		t.Fatal(err)
	}
	mediaBytes, err := testmedia.InspectionJPEG()
	if err != nil {
		t.Fatal(err)
	}
	ingested, err := ingestor.Ingest(ctx, catalog.UploadRequest{
		MaximumBytes: 1 << 20,
		LibraryID:    base.LibraryID, IdempotencyKey: "mutation-reassign:" + label + ":" + strconv.FormatInt(time.Now().UnixNano(), 36), Filename: "reassign.jpg", MediaType: "image/jpeg",
	}, bytes.NewReader(mediaBytes))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.asset_revisions SET state='ready',inspection_version='acceptance-v1',inspected_at=clock_timestamp(),source_width=24,source_height=16,width=24,height=16,orientation=1 WHERE revision_id=$1::uuid`, ingested.RevisionID); err != nil {
		t.Fatal(err)
	}
	return mutationFixture{LibraryID: base.LibraryID, AssetID: ingested.AssetID, RevisionID: ingested.RevisionID, BlobID: ingested.BlobID, UserID: base.UserID, Actor: base.Actor, Store: base.Store}
}

func newMutationActor(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, libraryID, label string) Actor {
	t.Helper()
	tokenDigest := sha256.Sum256([]byte("mutation-token:" + userID + ":" + label + ":" + strconv.FormatInt(time.Now().UnixNano(), 36)))
	csrfDigest := sha256.Sum256([]byte("mutation-csrf:" + userID + ":" + label + ":" + strconv.FormatInt(time.Now().UnixNano(), 36)))
	csrf := hex.EncodeToString(csrfDigest[:])
	var sessionID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) SELECT user_id,$2,$3,auth_revision,clock_timestamp()+interval '30 minutes',clock_timestamp()+interval '2 hours' FROM carlina.users WHERE user_id=$1::uuid RETURNING session_id::text`, userID, hex.EncodeToString(tokenDigest[:]), csrf).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return Actor{UserID: userID, SessionID: sessionID, CSRFHash: csrf, RequestID: "mutation-" + label}
}

func claimMutationJob(t *testing.T, ctx context.Context, repository *jobs.Repository, workerID string) jobs.Job {
	t.Helper()
	job, found, err := repository.ClaimKind(ctx, "source", "source.mutation", workerID)
	if err != nil || !found {
		t.Fatalf("ClaimKind(source.mutation) = %+v, found=%t, err=%v", job, found, err)
	}
	return job
}

func directLifecycleState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, assetID string) lifecycleState {
	t.Helper()
	var state lifecycleState
	if err := pool.QueryRow(ctx, `SELECT state,lifecycle_generation FROM carlina.assets WHERE asset_id=$1::uuid`, assetID).Scan(&state.state, &state.generation); err != nil {
		t.Fatal(err)
	}
	return state
}

func blobFacts(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture mutationFixture) blobFact {
	t.Helper()
	var fact blobFact
	if err := pool.QueryRow(ctx, `SELECT blob.blob_id::text,blob.object_key,blob.sha256,blob.byte_length,revision.revision_id::text,revision.source_filename,revision.sha256,revision.width,revision.height FROM carlina.blobs AS blob JOIN carlina.asset_revisions AS revision ON revision.blob_id=blob.blob_id AND revision.library_id=blob.library_id WHERE blob.blob_id=$1::uuid AND revision.revision_id=(SELECT current_revision_id FROM carlina.assets WHERE asset_id=$2::uuid)`, fixture.BlobID, fixture.AssetID).Scan(&fact.blobID, &fact.objectKey, &fact.sha256, &fact.byteLength, &fact.revisionID, &fact.filename, &fact.revisionSHA, &fact.width, &fact.height); err != nil {
		t.Fatal(err)
	}
	return fact
}

func assertBlobFactsUnchanged(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture mutationFixture, want blobFact) {
	t.Helper()
	if got := blobFacts(t, ctx, pool, fixture); got != want {
		t.Fatalf("immutable original changed: before=%+v after=%+v", want, got)
	}
}

func assertMutationLedger(t *testing.T, ctx context.Context, pool *pgxpool.Pool, assetID string, requestGeneration, terminalGeneration int64, transition string, operation string) {
	t.Helper()
	var requested, terminal int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE generation=$2 AND transition='requested'),count(*) FILTER (WHERE generation=$3 AND transition=$4 AND operation=$5) FROM carlina.asset_lifecycle_events WHERE asset_id=$1::uuid`, assetID, requestGeneration, terminalGeneration, transition, operation).Scan(&requested, &terminal); err != nil {
		t.Fatal(err)
	}
	if requested != 1 || terminal != 1 {
		t.Fatalf("lifecycle ledger requested=%d terminal=%d, want one each", requested, terminal)
	}
	var audits int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events AS audit JOIN carlina.source_mutation_intents AS intent ON intent.mutation_id::text=audit.subject_id WHERE intent.asset_id=$1::uuid AND intent.execution_generation=$2 AND audit.subject_type='source_mutation' AND audit.outcome='success'`, assetID, requestGeneration).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 2 {
		t.Fatalf("source mutation audit count=%d, want requested and terminal audit", audits)
	}
}

func holdMembershipUpdate(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, libraryID string) pgx.Tx {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `SELECT 1 FROM carlina.library_memberships WHERE library_id=$1::uuid AND user_id=$2::uuid FOR UPDATE`, libraryID, userID); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	return tx
}

func insertLocalSourceAuthority(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture mutationFixture) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var bindingID string
	var policyID string
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.source_bindings(library_id,kind,root_reference,local_root_path,local_root_directory_fingerprint,state,active_policy_id,selection_generation,created_by,provenance,authority_revision,next_reconcile_at,reconcile_generation,root_fingerprint,runtime_available) VALUES($1::uuid,'local_readonly','fixture-root','/',repeat('b',64),'active',gen_random_uuid(),1,$2::uuid,'acceptance-fixture',1,clock_timestamp(),0,repeat('a',64),true) RETURNING source_binding_id::text,active_policy_id::text`, fixture.LibraryID, fixture.UserID).Scan(&bindingID, &policyID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_selection_policies(policy_id,source_binding_id,version,name,default_action,case_mode,definition_digest,created_by) VALUES($1::uuid,$2::uuid,1,'Fixture all','include','sensitive',repeat('b',64),$3::uuid)`, policyID, bindingID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_selection_activations(source_binding_id,new_policy_id,generation,activated_by,request_id) VALUES($1::uuid,$2::uuid,1,$3::uuid,'acceptance-fixture')`, bindingID, policyID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	var scanID string
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.source_scans(source_grant_id,grant_revision,source_binding_id,authority_revision,pending_paths,started_by,state,completed_at) VALUES(NULL,NULL,$1::uuid,1,ARRAY[]::text[],$2::uuid,'completed',clock_timestamp()) RETURNING scan_id::text`, bindingID, fixture.UserID).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	var objectID string
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.source_objects(source_grant_id,connector_account_id,library_id,source_binding_id,external_id,identity_kind,path,name,is_collection,media_type,etag,content_length,seen_scan_id) SELECT NULL,NULL,$1::uuid,$2::uuid,$3,'local_statx','/fixture.jpg',source_filename,false,'image/jpeg','"fixture"',128,$4::uuid FROM carlina.asset_revisions WHERE revision_id=$5::uuid RETURNING source_object_id::text`, fixture.LibraryID, bindingID, "source-"+fixture.AssetID, scanID, fixture.RevisionID).Scan(&objectID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_assets(source_object_id,source_grant_id,source_binding_id,connector_account_id,library_id,asset_id) VALUES($1::uuid,NULL,$2::uuid,NULL,$3::uuid,$4::uuid)`, objectID, bindingID, fixture.LibraryID, fixture.AssetID); err != nil {
		t.Fatal(err)
	}
	var materializationJob string
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('source','source.materialize','succeeded','{}'::jsonb,clock_timestamp()) RETURNING job_id::text`).Scan(&materializationJob); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_materializations(source_object_id,asset_id,library_id,requested_by,materialization_job_id,source_etag,source_byte_length,source_media_type,state,cache_blob_id,revision_id,inspection_job_id,source_binding_id,selection_policy_id,selection_generation,selection_digest,source_name,source_modified_at,completed_at) SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,'"fixture"',128,'image/jpeg','cached',$6::uuid,$7::uuid,$8::uuid,$9::uuid,$10::uuid,(SELECT selection_generation FROM carlina.source_bindings WHERE source_binding_id=$9::uuid),(SELECT definition_digest FROM carlina.source_selection_policies WHERE policy_id=$10::uuid),(SELECT source_filename FROM carlina.asset_revisions WHERE revision_id=$7::uuid),(SELECT source_modified_at FROM carlina.asset_revisions WHERE revision_id=$7::uuid),clock_timestamp()`, objectID, fixture.AssetID, fixture.LibraryID, fixture.UserID, materializationJob, fixture.BlobID, fixture.RevisionID, materializationJob, bindingID, policyID); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}
