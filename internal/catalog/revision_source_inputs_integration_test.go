//go:build integration

package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestRevisionSourceInputLifecycleIntegration(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 32, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal("open configured disposable PostgreSQL database failed")
	}
	t.Cleanup(pool.Close)
	jobRepository, err := jobs.New(pool, jobs.Options{
		LeaseDuration: time.Minute, RetryBase: 2 * time.Millisecond,
		RetryMax: 2 * time.Millisecond, ReapLimit: 100,
	})
	if err != nil {
		t.Fatalf("create jobs repository: %v", err)
	}
	repository, err := NewWithJobs(pool, jobRepository)
	if err != nil {
		t.Fatalf("create catalog repository: %v", err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)

	t.Run("pending inspection and ready concurrent consumers hold one exact input", func(t *testing.T) {
		fixture := newRevisionSourceInputFixture(t, ctx, pool, repository, suffix+"a", true)
		pendingLease := newRevisionSourceInputInspectionLease(t, ctx, pool, jobRepository, fixture, suffix+"-pending")
		pendingInput, err := repository.AcquireRevisionSourceInput(ctx, pendingLease, fixture.RevisionID)
		if pendingInput.Hold != nil {
			fixture.trackHold(*pendingInput.Hold)
		}
		if err != nil || pendingInput.Hold == nil || pendingInput.DeferredJob != nil {
			t.Fatalf("AcquireRevisionSourceInput(pending inspection) = %+v, %v", pendingInput, err)
		}
		if pendingInput.ObjectKey != fixture.InputObjectKey || pendingInput.BackendKey != fixture.BackendKey {
			t.Fatalf("pending inspection physical input = %q/%q, want exact reserved object", pendingInput.BackendKey, pendingInput.ObjectKey)
		}

		readyFixture := newRevisionSourceInputFixture(t, ctx, pool, repository, suffix+"b", true)
		first := newRevisionSourceInputDerivativeLease(t, ctx, pool, jobRepository, readyFixture, suffix+"-derivative-a", 2)
		second := newRevisionSourceInputDerivativeLease(t, ctx, pool, jobRepository, readyFixture, suffix+"-derivative-b", 3)
		leases := []jobs.Lease{first, second}
		results := make([]RevisionSourceInput, len(leases))
		errorsByIndex := make([]error, len(leases))
		start := make(chan struct{})
		var wait sync.WaitGroup
		for index := range leases {
			wait.Add(1)
			go func(index int) {
				defer wait.Done()
				<-start
				results[index], errorsByIndex[index] = repository.AcquireRevisionSourceInput(ctx, leases[index], readyFixture.RevisionID)
			}(index)
		}
		close(start)
		wait.Wait()
		for index, result := range results {
			if result.Hold != nil {
				readyFixture.trackHold(*result.Hold)
			}
			if errorsByIndex[index] != nil || result.Hold == nil || result.DeferredJob != nil {
				t.Fatalf("concurrent ready acquisition %d = %+v, %v", index, result, errorsByIndex[index])
			}
			if result.Hold.InputID != readyFixture.InputID || result.ObjectKey != readyFixture.InputObjectKey {
				t.Fatalf("concurrent acquisition %d returned a different physical input: %+v", index, result)
			}
		}
		if results[0].Hold.HoldID == results[1].Hold.HoldID {
			t.Fatal("distinct live consumers received the same hold identity")
		}
		var holds int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_input_holds WHERE input_id=$1::uuid`, readyFixture.InputID).Scan(&holds); err != nil || holds != 2 {
			t.Fatalf("concurrent input holds = %d, %v; want 2", holds, err)
		}
	})

	t.Run("unowned media lease and stale source are rejected", func(t *testing.T) {
		fixture := newRevisionSourceInputFixture(t, ctx, pool, repository, suffix+"c", true)
		unowned := newRevisionSourceInputJobLease(t, ctx, pool, jobRepository, fixture, "media.derivative", suffix+"-unowned")
		if _, err := repository.AcquireRevisionSourceInput(ctx, unowned, fixture.RevisionID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unowned derivative lease acquired revision input: %v", err)
		}

		owned := newRevisionSourceInputDerivativeLease(t, ctx, pool, jobRepository, fixture, suffix+"-stale-source", 2)
		if _, err := pool.Exec(ctx, `
			UPDATE carlina.source_objects SET etag='"changed"', updated_at=clock_timestamp()
			WHERE source_object_id=$1::uuid
		`, fixture.SourceObjectID); err != nil {
			t.Fatalf("change current source observation: %v", err)
		}
		if _, err := repository.AcquireRevisionSourceInput(ctx, owned, fixture.RevisionID); !errors.Is(err, ErrSourceAuthorityLost) {
			t.Fatalf("AcquireRevisionSourceInput(after source change) = %v, want ErrSourceAuthorityLost", err)
		}
	})

	t.Run("concurrent missing-input consumers share one reacquisition and defer neutrally", func(t *testing.T) {
		fixture := newRevisionSourceInputFixture(t, ctx, pool, repository, suffix+"d", false)
		first := newRevisionSourceInputDerivativeLease(t, ctx, pool, jobRepository, fixture, suffix+"-pending-a", 2)
		second := newRevisionSourceInputDerivativeLease(t, ctx, pool, jobRepository, fixture, suffix+"-pending-b", 3)
		before := []jobs.Lease{first, second}
		start := make(chan struct{})
		results := make([]RevisionSourceInput, 2)
		callErrors := make([]error, 2)
		var wait sync.WaitGroup
		for index, lease := range before {
			wait.Add(1)
			go func(index int, lease jobs.Lease) {
				defer wait.Done()
				<-start
				results[index], callErrors[index] = repository.AcquireRevisionSourceInput(ctx, lease, fixture.RevisionID)
			}(index, lease)
		}
		close(start)
		wait.Wait()
		for index, result := range results {
			if callErrors[index] != nil || result.DeferredJob == nil || result.Hold != nil {
				t.Fatalf("neutral source-input deferral %d = %+v, %v", index, result, callErrors[index])
			}
			if result.DeferredJob.FailureCount != 0 || result.DeferredJob.LastErrorCode != sourceInputPendingCode ||
				result.DeferredJob.AttemptCount != 1 {
				t.Fatalf("deferred consumer %d changed failure budget or reason: %+v", index, result.DeferredJob)
			}
			assertRevisionSourceInputDeferralDelay(t, *result.DeferredJob)
		}
		var generation int64
		var acquisitionJobID, state string
		if err := pool.QueryRow(ctx, `
			SELECT head.acquisition_generation::bigint, head.acquisition_job_id::text, job.state
			FROM carlina.source_revision_inputs AS head
			JOIN carlina.jobs AS job ON job.job_id=head.acquisition_job_id
			WHERE head.revision_id=$1::uuid
		`, fixture.RevisionID).Scan(&generation, &acquisitionJobID, &state); err != nil {
			t.Fatal(err)
		}
		if generation != 2 || state != "queued" || acquisitionJobID == fixture.InitialAcquisitionJobID {
			t.Fatalf("reacquisition head = generation %d job %s state %s", generation, acquisitionJobID, state)
		}
		var jobsForGeneration int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM carlina.jobs
			WHERE idempotency_key=$1
		`, fmt.Sprintf("source.input:%s:2", fixture.RevisionID)).Scan(&jobsForGeneration); err != nil || jobsForGeneration != 1 {
			t.Fatalf("generation-2 source.input jobs = %d, %v; want exactly one", jobsForGeneration, err)
		}
		makeRevisionSourceInputJobAvailable(t, ctx, pool, before[0].JobID)
		repeatedLease := claimRevisionSourceInputJobByID(t, ctx, pool, jobRepository,
			before[0].JobID, "media", "media.derivative", suffix+"-pending-repeat")
		repeated, err := repository.AcquireRevisionSourceInput(ctx, repeatedLease, fixture.RevisionID)
		if err != nil || repeated.DeferredJob == nil || repeated.Hold != nil {
			t.Fatalf("AcquireRevisionSourceInput(repeated pending handoff) = %+v, %v", repeated, err)
		}
		if repeated.DeferredJob.AttemptCount != 2 || repeated.DeferredJob.FailureCount != 0 ||
			repeated.DeferredJob.LastErrorCode != sourceInputPendingCode {
			t.Fatalf("repeated deferred consumer changed attempt/failure budget or reason: %+v", repeated.DeferredJob)
		}
		assertRevisionSourceInputDeferralDelay(t, *repeated.DeferredJob)
		var headRevisionAfter, acquisitionJobAfter string
		var generationAfter int64
		if err := pool.QueryRow(ctx, `
			SELECT revision_id::text, acquisition_job_id::text, acquisition_generation::bigint
			FROM carlina.source_revision_inputs WHERE revision_id=$1::uuid
		`, fixture.RevisionID).Scan(&headRevisionAfter, &acquisitionJobAfter, &generationAfter); err != nil {
			t.Fatalf("read source input head after repeated handoff: %v", err)
		}
		if headRevisionAfter != fixture.RevisionID || acquisitionJobAfter != acquisitionJobID || generationAfter != generation {
			t.Fatalf("repeated handoff changed revision/input head: before=%s/%s/%d after=%s/%s/%d",
				fixture.RevisionID, acquisitionJobID, generation, headRevisionAfter, acquisitionJobAfter, generationAfter)
		}
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM carlina.jobs WHERE idempotency_key=$1
		`, fmt.Sprintf("source.input:%s:2", fixture.RevisionID)).Scan(&jobsForGeneration); err != nil || jobsForGeneration != 1 {
			t.Fatalf("generation-2 source.input jobs after repeated handoff = %d, %v; want exactly one", jobsForGeneration, err)
		}
		for _, lease := range before {
			var failureCount int16
			var lastErrorCode string
			if err := pool.QueryRow(ctx, `SELECT failure_count, last_error_code FROM carlina.jobs WHERE job_id=$1::uuid`, lease.JobID).Scan(&failureCount, &lastErrorCode); err != nil || failureCount != 0 || lastErrorCode != sourceInputPendingCode {
				t.Fatalf("consumer neutral handoff state = failure_count %d error_code %q err %v", failureCount, lastErrorCode, err)
			}
		}
		generatedProducer := claimRevisionSourceInputJobByID(t, ctx, pool, jobRepository, acquisitionJobID, "source", "source.input", suffix+"-cleanup-source")
		if _, err := jobRepository.Complete(ctx, generatedProducer, jobs.Completion{}); err != nil {
			t.Fatalf("complete generated source.input fixture job: %v", err)
		}
		for _, lease := range before {
			makeRevisionSourceInputJobAvailable(t, ctx, pool, lease.JobID)
		}
		for _, lease := range before {
			claimed := claimRevisionSourceInputJobByID(t, ctx, pool, jobRepository, lease.JobID, "media", "media.derivative", suffix+"-cleanup-consumer")
			if _, err := jobRepository.Complete(ctx, claimed, jobs.Completion{}); err != nil {
				t.Fatalf("complete deferred consumer fixture %s: %v", lease.JobID, err)
			}
			var state string
			if err := pool.QueryRow(ctx, `SELECT state FROM carlina.jobs WHERE job_id=$1::uuid`, lease.JobID).Scan(&state); err != nil || state != "succeeded" {
				t.Fatalf("deferred consumer fixture %s state = %q, %v; want succeeded", lease.JobID, state, err)
			}
		}
	})

	t.Run("reacquisition publishes exact current selection and replaces input for same revision", func(t *testing.T) {
		fixture := newRevisionSourceInputFixture(t, ctx, pool, repository, suffix+"e", true)
		data := bytes.Repeat([]byte("r"), 128)
		digest := sha256.Sum256(data)
		sha := hex.EncodeToString(digest[:])
		witnessKey, err := storage.SourceWitnessKey(fixture.LibraryID, sha)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			UPDATE carlina.blobs SET sha256=$2, object_key=$3 WHERE blob_id=$1::uuid
		`, fixture.SourceBlobID, sha, witnessKey); err != nil {
			t.Fatalf("align disposable source fixture digest to staged bytes: %v", err)
		}
		if _, err := pool.Exec(ctx, `
			UPDATE carlina.asset_revisions SET sha256=$2 WHERE revision_id=$1::uuid
		`, fixture.RevisionID, sha); err != nil {
			t.Fatalf("align disposable revision digest to staged bytes: %v", err)
		}
		if _, err := pool.Exec(ctx, `
			UPDATE carlina.source_input_reservations SET sha256=$2 WHERE input_id=$1::uuid
		`, fixture.InputID, sha); err != nil {
			t.Fatalf("align disposable reservation digest to staged bytes: %v", err)
		}
		fixture.SHA256 = sha
		fixture.WitnessKey = witnessKey
		if _, err := pool.Exec(ctx, `
			UPDATE carlina.source_input_reservations
			SET ready_at=clock_timestamp()-interval '1 hour'
			WHERE input_id=$1::uuid
		`, fixture.InputID); err != nil {
			t.Fatal(err)
		}
		claims, err := repository.ClaimSourceInputReclamation(ctx, fixture.BackendKey, 1)
		if err != nil || len(claims) != 1 {
			t.Fatalf("claim old fixture input: claims=%d error=%v", len(claims), err)
		}
		objectStore, err := storage.NewLocalStore(fixture.BackendKey, filepath.Join(t.TempDir(), "source-input-objects"))
		if err != nil {
			t.Fatal(err)
		}
		if err := objectStore.DeleteSourceInput(ctx, fixture.InputID); err != nil {
			t.Fatalf("confirm missing old physical source input: %v", err)
		}
		if err := repository.CompleteSourceInputReclamation(ctx, claims[0]); err != nil {
			t.Fatalf("complete old source input reclamation: %v", err)
		}
		consumer := newRevisionSourceInputDerivativeLease(t, ctx, pool, jobRepository, fixture, suffix+"-replacement-pending", 2)
		pending, err := repository.AcquireRevisionSourceInput(ctx, consumer, fixture.RevisionID)
		if err != nil || pending.DeferredJob == nil {
			t.Fatalf("AcquireRevisionSourceInput(after reclaim) = %+v, %v", pending, err)
		}
		var nextJobID string
		if err := pool.QueryRow(ctx, `SELECT acquisition_job_id::text FROM carlina.source_revision_inputs WHERE revision_id=$1::uuid`, fixture.RevisionID).Scan(&nextJobID); err != nil {
			t.Fatal(err)
		}
		consumer = claimRevisionSourceInputJobByID(t, ctx, pool, jobRepository, pending.DeferredJob.ID, "media", "media.derivative", suffix+"-replacement-reader")
		producer := claimRevisionSourceInputJobByID(t, ctx, pool, jobRepository, nextJobID, "source", "source.input", suffix+"-replacement")
		reservation, err := repository.ReserveSourceInput(ctx, producer, fixture.BackendKey, int64(len(data)))
		if err != nil {
			t.Fatalf("reserve replacement source input: %v", err)
		}
		staged, err := objectStore.StageSourceInput(ctx, reservation.InputID, bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatalf("stage replacement source input: %v", err)
		}
		if _, err := objectStore.CommitSourceInput(ctx, reservation.InputID, staged); err != nil {
			t.Fatalf("commit replacement source input: %v", err)
		}
		request := revisionSourceInputRequestFromDB(t, ctx, pool, fixture)
		request.Publication = &revisionSourceInputPublication{}
		if err := repository.PublishReacquiredSourceInput(ctx, producer, request, reservation); err != nil {
			t.Fatalf("PublishReacquiredSourceInput(replacement): %v", err)
		}
		if _, err := jobRepository.Get(ctx, producer.JobID); err != nil {
			t.Fatalf("read completed source.input producer: %v", err)
		}
		replacement, err := repository.AcquireRevisionSourceInput(ctx, consumer, fixture.RevisionID)
		if err != nil || replacement.Hold == nil || replacement.DeferredJob != nil {
			t.Fatalf("AcquireRevisionSourceInput(same revision after replacement) = %+v, %v", replacement, err)
		}
		if replacement.Hold.InputID == fixture.InputID || replacement.ObjectKey == fixture.InputObjectKey || replacement.ObjectKey != reservation.ObjectKey {
			t.Fatalf("same revision did not acquire a distinct replacement input: old=%s/%s new=%s/%s", fixture.InputID, fixture.InputObjectKey, replacement.Hold.InputID, replacement.ObjectKey)
		}
		fixture.trackHold(*replacement.Hold)
		if err := repository.ReleaseSourceInput(ctx, *replacement.Hold); err != nil {
			t.Fatalf("release replacement hold fixture: %v", err)
		}
		if _, err := jobRepository.Complete(ctx, consumer, jobs.Completion{}); err != nil {
			t.Fatalf("complete replacement consumer fixture: %v", err)
		}
	})

	t.Run("reacquisition publication rejects stale lease head selection and hash", func(t *testing.T) {
		fixture := newRevisionSourceInputFixture(t, ctx, pool, repository, suffix+"f", false)
		producer := newRevisionSourceInputProducerLease(t, ctx, pool, jobRepository, fixture, suffix+"-stale-publisher")
		if _, err := pool.Exec(ctx, `
			UPDATE carlina.source_revision_inputs
			SET acquisition_job_id=$2::uuid, acquisition_generation=2
			WHERE revision_id=$1::uuid
		`, fixture.RevisionID, producer.JobID); err != nil {
			t.Fatal(err)
		}
		reservation, err := repository.ReserveSourceInput(ctx, producer, fixture.BackendKey, fixture.Bytes)
		if err != nil {
			t.Fatalf("reserve stale-publication fixture input: %v", err)
		}
		request := revisionSourceInputRequestFromDB(t, ctx, pool, fixture)
		publication := &revisionSourceInputPublication{}
		request.Publication = publication
		staleLease := producer
		staleLease.Token = "123e4567-e89b-42d3-a456-426614174099"
		if err := repository.PublishReacquiredSourceInput(ctx, staleLease, request, reservation); !errors.Is(err, ErrSourceAuthorityLost) {
			t.Fatalf("PublishReacquiredSourceInput(stale lease) = %v, want ErrSourceAuthorityLost", err)
		}
		wrongSelection := request
		wrongSelection.SelectionGeneration++
		if err := repository.PublishReacquiredSourceInput(ctx, producer, wrongSelection, reservation); !errors.Is(err, ErrSourceAuthorityLost) {
			t.Fatalf("PublishReacquiredSourceInput(stale selection) = %v, want ErrSourceAuthorityLost", err)
		}
		wrongHash := request
		wrongHash.SHA256 = strings.Repeat("f", 64)
		if err := repository.PublishReacquiredSourceInput(ctx, producer, wrongHash, reservation); !errors.Is(err, ErrSourceAuthorityLost) {
			t.Fatalf("PublishReacquiredSourceInput(stale hash) = %v, want ErrSourceAuthorityLost", err)
		}
		other := newRevisionSourceInputProducerLease(t, ctx, pool, jobRepository, fixture, suffix+"-new-head")
		if _, err := pool.Exec(ctx, `
			UPDATE carlina.source_revision_inputs
			SET acquisition_job_id=$2::uuid, acquisition_generation=3
			WHERE revision_id=$1::uuid
		`, fixture.RevisionID, other.JobID); err != nil {
			t.Fatal(err)
		}
		if err := repository.PublishReacquiredSourceInput(ctx, producer, request, reservation); !errors.Is(err, ErrSourceAuthorityLost) {
			t.Fatalf("PublishReacquiredSourceInput(stale head) = %v, want ErrSourceAuthorityLost", err)
		}
		if publication.calls != 4 {
			t.Fatalf("opaque publication witness calls = %d, want call before locks on every attempt", publication.calls)
		}
	})

	t.Run("budget wait does not hold head against reclamation nulling", func(t *testing.T) {
		fixture := newRevisionSourceInputFixture(t, ctx, pool, repository, suffix+"g", true)
		consumer := newRevisionSourceInputDerivativeLease(t, ctx, pool, jobRepository, fixture, suffix+"-lock-race", 2)
		if _, err := pool.Exec(ctx, `
			UPDATE carlina.source_input_reservations
			SET ready_at=clock_timestamp()-interval '1 hour'
			WHERE input_id=$1::uuid
		`, fixture.InputID); err != nil {
			t.Fatal(err)
		}
		claims, err := repository.ClaimSourceInputReclamation(ctx, fixture.BackendKey, 1)
		if err != nil || len(claims) != 1 {
			t.Fatalf("claim lock-race input: claims=%d error=%v", len(claims), err)
		}
		objectStore, err := storage.NewLocalStore(fixture.BackendKey, filepath.Join(t.TempDir(), "lock-race-objects"))
		if err != nil {
			t.Fatal(err)
		}
		if err := objectStore.DeleteSourceInput(ctx, fixture.InputID); err != nil {
			t.Fatalf("confirm lock-race physical object missing: %v", err)
		}
		reclaimTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = reclaimTx.Rollback(context.Background()) }()
		var storeID string
		if err := reclaimTx.QueryRow(ctx, `
			SELECT budget.store_id::text
			FROM carlina.source_input_budgets AS budget
			JOIN carlina.stores AS store ON store.store_id=budget.store_id
			WHERE store.backend_key=$1
			FOR UPDATE OF budget
		`, fixture.BackendKey).Scan(&storeID); err != nil {
			t.Fatal(err)
		}
		type acquireResult struct {
			value RevisionSourceInput
			err   error
		}
		acquired := make(chan acquireResult, 1)
		go func() {
			value, err := repository.AcquireRevisionSourceInput(ctx, consumer, fixture.RevisionID)
			acquired <- acquireResult{value: value, err: err}
		}()
		waitForRevisionSourceInputBudgetWait(t, ctx, pool)
		deleteFinished := make(chan error, 1)
		go func() {
			_, err := reclaimTx.Exec(ctx, `
				DELETE FROM carlina.source_input_reservations
				WHERE input_id=$1::uuid AND store_id=$2::uuid AND state='reclaiming'
			`, fixture.InputID, storeID)
			deleteFinished <- err
		}()
		select {
		case err := <-deleteFinished:
			if err != nil {
				t.Fatalf("reclamation budget->head nulling: %v", err)
			}
		case <-time.After(3 * time.Second):
			_ = reclaimTx.Rollback(context.Background())
			t.Fatal("reclamation FK head-nulling blocked while AcquireRevisionSourceInput waited for budget")
		}
		if err := reclaimTx.Commit(ctx); err != nil {
			t.Fatalf("commit reclamation head nulling: %v", err)
		}
		select {
		case result := <-acquired:
			if result.err != nil || result.value.DeferredJob == nil {
				t.Fatalf("acquisition after reclamation head nulling = %+v, %v", result.value, result.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("AcquireRevisionSourceInput did not continue after budget-serialized reclamation")
		}
		var headInput sql.NullString
		if err := pool.QueryRow(ctx, `SELECT input_id::text FROM carlina.source_revision_inputs WHERE revision_id=$1::uuid`, fixture.RevisionID).Scan(&headInput); err != nil || headInput.Valid {
			t.Fatalf("reclaimed head input = %+v, %v; want null before reacquisition", headInput, err)
		}
	})
}

type revisionSourceInputFixture struct {
	LibraryID               string
	AssetID                 string
	RevisionID              string
	SourceObjectID          string
	SourceMaterializationID string
	SourceBlobID            string
	InitialAcquisitionJobID string
	BackendKey              string
	StoreID                 string
	SHA256                  string
	WitnessKey              string
	Bytes                   int64
	InputID                 string
	InputObjectKey          string
	cleanupJobs             *revisionSourceInputFixtureJobs
}

type revisionSourceInputFixtureJobs struct {
	jobIDs map[string]struct{}
	holds  []SourceInputHold
}

func (fixture revisionSourceInputFixture) trackJob(jobID string) {
	if fixture.cleanupJobs == nil || jobID == "" {
		return
	}
	fixture.cleanupJobs.jobIDs[jobID] = struct{}{}
}

func (fixture revisionSourceInputFixture) trackHold(hold SourceInputHold) {
	if fixture.cleanupJobs == nil || hold.HoldID == "" {
		return
	}
	fixture.cleanupJobs.holds = append(fixture.cleanupJobs.holds, hold)
}

func newRevisionSourceInputFixture(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	repository *Repository,
	suffix string,
	withReadyInput bool,
) revisionSourceInputFixture {
	t.Helper()
	return newRevisionSourceInputFixtureWithIdle(t, ctx, pool, repository, suffix, withReadyInput, 10)
}

func newRevisionSourceInputFixtureWithIdle(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	repository *Repository,
	suffix string,
	withReadyInput bool,
	idleSeconds int,
) revisionSourceInputFixture {
	t.Helper()
	backendKey := "revision.input." + suffix
	base := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, backendKey)
	fixture := revisionSourceInputFixture{
		LibraryID: base.LibraryID, AssetID: base.SourceAssetID, RevisionID: base.SourceRevisionID,
		SourceObjectID: base.SourceObjectID, SourceMaterializationID: base.SourceMaterializationID,
		BackendKey: backendKey, Bytes: 128,
		cleanupJobs: &revisionSourceInputFixtureJobs{jobIDs: make(map[string]struct{})},
	}
	t.Cleanup(func() {
		cleanupRevisionSourceInputFixture(t, pool, repository, fixture)
	})
	var sourceMaterializationJobID string
	if err := pool.QueryRow(ctx, `
		SELECT revision.blob_id::text, revision.sha256, revision.byte_length,
			materialization.materialization_job_id::text, blob.store_id::text
		FROM carlina.asset_revisions AS revision
		JOIN carlina.source_materializations AS materialization
		  ON materialization.revision_id=revision.revision_id
		JOIN carlina.blobs AS blob ON blob.blob_id=revision.blob_id
		WHERE revision.revision_id=$1::uuid AND materialization.materialization_id=$2::uuid
	`, fixture.RevisionID, fixture.SourceMaterializationID).Scan(
		&fixture.SourceBlobID, &fixture.SHA256, &fixture.Bytes,
		&sourceMaterializationJobID, &fixture.StoreID,
	); err != nil {
		t.Fatalf("read source fixture revision: %v", err)
	}
	fixture.InitialAcquisitionJobID = sourceMaterializationJobID
	witnessKey, err := storage.SourceWitnessKey(fixture.LibraryID, fixture.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	fixture.WitnessKey = witnessKey
	if err := repository.ConfigureSourceInputBudget(ctx, backendKey, 4096, 32, idleSeconds); err != nil {
		t.Fatalf("configure source input fixture budget: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.blobs SET purpose='source', object_key=$2
		WHERE blob_id=$1::uuid
	`, fixture.SourceBlobID, fixture.WitnessKey); err != nil {
		t.Fatalf("mark fixture source blob as logical source witness: %v", err)
	}
	if withReadyInput {
		if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&fixture.InputID); err != nil {
			t.Fatal(err)
		}
		fixture.InputObjectKey, err = storage.SourceInputObjectKey(fixture.InputID)
		if err != nil {
			t.Fatal(err)
		}
	}
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(context.Background()) }()
	if withReadyInput {
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.source_input_reservations (
				input_id, store_id, producer_job_id, producer_lease_token, producer_lease_owner,
				reserved_bytes, object_key, state, sha256, ready_at
			) VALUES ($1::uuid, $2::uuid, $3::uuid, gen_random_uuid(), 'fixture-source-materialize', $4, $5, 'ready', $6, clock_timestamp())
		`, fixture.InputID, fixture.StoreID, sourceMaterializationJobID,
			fixture.Bytes, fixture.InputObjectKey, fixture.SHA256); err != nil {
			t.Fatalf("insert ready input fixture: %v", err)
		}
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.source_revision_inputs (
			revision_id, library_id, materialization_id, acquisition_job_id, acquisition_generation, input_id
		) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 1, $5::uuid)
	`, fixture.RevisionID, fixture.LibraryID, fixture.SourceMaterializationID,
		sourceMaterializationJobID, revisionSourceInputNullableUUID(fixture.InputID)); err != nil {
		t.Fatalf("insert source revision input head fixture: %v", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatalf("commit source revision input fixture: %v", err)
	}
	return fixture
}

func cleanupRevisionSourceInputFixture(
	t *testing.T,
	pool *pgxpool.Pool,
	repository *Repository,
	fixture revisionSourceInputFixture,
) {
	t.Helper()
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, hold := range fixture.cleanupJobs.holds {
		if err := repository.ReleaseSourceInput(cleanupCtx, hold); err != nil {
			t.Errorf("release exact source-input fixture hold %s: %v", hold.HoldID, err)
		}
	}
	rows, err := pool.Query(cleanupCtx, `
		SELECT materialization.materialization_job_id::text
		FROM carlina.source_materializations AS materialization
		WHERE materialization.materialization_id=$1::uuid
		  AND materialization.library_id=$2::uuid AND materialization.materialization_job_id IS NOT NULL
		UNION
		SELECT head.acquisition_job_id::text
		FROM carlina.source_revision_inputs AS head
		WHERE head.revision_id=$3::uuid AND head.library_id=$2::uuid
		UNION
		SELECT revision.inspection_job_id::text
		FROM carlina.asset_revisions AS revision
		WHERE revision.revision_id=$3::uuid AND revision.library_id=$2::uuid
		  AND revision.inspection_job_id IS NOT NULL
		UNION
		SELECT derivative.job_id::text
		FROM carlina.derivatives AS derivative
		WHERE derivative.revision_id=$3::uuid AND derivative.library_id=$2::uuid
		  AND derivative.job_id IS NOT NULL
	`, fixture.SourceMaterializationID, fixture.LibraryID, fixture.RevisionID)
	if err != nil {
		t.Errorf("enumerate exact source-input fixture job IDs: %v", err)
		return
	}
	jobIDs := make(map[string]struct{}, len(fixture.cleanupJobs.jobIDs)+8)
	for jobID := range fixture.cleanupJobs.jobIDs {
		jobIDs[jobID] = struct{}{}
	}
	for rows.Next() {
		var jobID string
		if err := rows.Scan(&jobID); err != nil {
			t.Errorf("read exact source-input fixture job ID: %v", err)
			continue
		}
		jobIDs[jobID] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		t.Errorf("iterate exact source-input fixture job IDs: %v", err)
	}
	rows.Close()
	activeCount := 0
	for jobID := range jobIDs {
		job, err := repository.jobs.Get(cleanupCtx, jobID)
		if err != nil {
			t.Errorf("read exact source-input fixture job %s for cleanup: %v", jobID, err)
			continue
		}
		if job.State == jobs.StateQueued || job.State == jobs.StateWaiting || job.State == jobs.StateRunning {
			requested, err := repository.jobs.RequestCancellation(cleanupCtx, jobID)
			if err != nil {
				t.Errorf("request cancellation for exact source-input fixture job %s: %v", jobID, err)
				continue
			}
			switch requested.State {
			case jobs.StateQueued, jobs.StateWaiting:
				t.Errorf("exact source-input fixture job %s remained nonterminal after cancellation request: %s", jobID, requested.State)
				continue
			case jobs.StateRunning:
				if _, err := pool.Exec(cleanupCtx, `
					UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()+interval '1 minute'
					WHERE job_id=$1::uuid AND state='running' AND lease_owner=$2 AND lease_token=$3::uuid
				`, requested.ID, requested.LeaseOwner, requested.LeaseToken); err != nil {
					t.Errorf("refresh exact source-input fixture lease %s for cancellation: %v", jobID, err)
					continue
				}
				if _, err := repository.jobs.AcknowledgeCancellation(cleanupCtx, requested.CurrentLease()); err != nil {
					t.Errorf("acknowledge exact source-input fixture cancellation %s: %v", jobID, err)
					continue
				}
			case jobs.StateSucceeded, jobs.StateCancelled, jobs.StateDead:
			}
		}
		final, err := repository.jobs.Get(cleanupCtx, jobID)
		if err != nil {
			t.Errorf("verify terminal exact source-input fixture job %s: %v", jobID, err)
			continue
		}
		if final.State == jobs.StateQueued || final.State == jobs.StateWaiting || final.State == jobs.StateRunning {
			activeCount++
			t.Errorf("fixture job %s remains active after cleanup: %s", jobID, final.State)
		}
	}
	if activeCount != 0 {
		t.Errorf("exact source-input fixture cleanup left %d queued/waiting/running jobs", activeCount)
	}
}

func revisionSourceInputNullableUUID(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func newRevisionSourceInputJobLease(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	jobRepository *jobs.Repository,
	fixture revisionSourceInputFixture,
	kind, suffix string,
) jobs.Lease {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"revision_id": "123e4567-e89b-42d3-a456-426614174000"})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := jobRepository.Enqueue(ctx, jobs.EnqueueRequest{
		Queue: "media", Kind: kind, Payload: payload, Priority: 50,
		IdempotencyKey: "revision-source-input-test:" + suffix, MaxAttempts: 5,
	})
	if err != nil {
		t.Fatalf("enqueue %s fixture job: %v", kind, err)
	}
	fixture.trackJob(queued.Job.ID) // This helper is intentionally unowned; track only for exact test cleanup.
	return claimRevisionSourceInputJobByID(t, ctx, pool, jobRepository, queued.Job.ID, "media", kind, "revision-input-"+suffix)
}

func newRevisionSourceInputInspectionLease(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	jobRepository *jobs.Repository,
	fixture revisionSourceInputFixture,
	suffix string,
) jobs.Lease {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"revision_id": fixture.RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := jobRepository.Enqueue(ctx, jobs.EnqueueRequest{
		Queue: "media", Kind: "media.inspect", Payload: payload, Priority: 500,
		IdempotencyKey: "revision-source-input-inspection:" + suffix, MaxAttempts: 5,
	})
	if err != nil {
		t.Fatalf("enqueue inspection consumer: %v", err)
	}
	fixture.trackJob(queued.Job.ID)
	claimed := claimRevisionSourceInputJobByID(t, ctx, pool, jobRepository, queued.Job.ID, "media", "media.inspect", "revision-input-inspect-"+suffix)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.asset_revisions
		SET state='pending_metadata', inspection_job_id=$2::uuid
		WHERE revision_id=$1::uuid
	`, fixture.RevisionID, claimed.JobID); err != nil {
		t.Fatalf("make current source revision pending inspection: %v", err)
	}
	return claimed
}

func newRevisionSourceInputDerivativeLease(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	jobRepository *jobs.Repository,
	fixture revisionSourceInputFixture,
	suffix string,
	generation int,
) jobs.Lease {
	t.Helper()
	var derivativeID string
	if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&derivativeID); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]string{"derivative_id": derivativeID})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := jobRepository.Enqueue(ctx, jobs.EnqueueRequest{
		Queue: "media", Kind: "media.derivative", Payload: payload, Priority: 70,
		IdempotencyKey: "revision-source-input-derivative:" + suffix, MaxAttempts: 5,
	})
	if err != nil {
		t.Fatalf("enqueue derivative consumer: %v", err)
	}
	fixture.trackJob(queued.Job.ID)
	claimed := claimRevisionSourceInputJobByID(t, ctx, pool, jobRepository, queued.Job.ID, "media", "media.derivative", "revision-input-derivative-"+suffix)
	var bindingID, variantID string
	var bindingGeneration int64
	if err := pool.QueryRow(ctx, `
		SELECT binding.binding_id::text, binding.generation, variant.variant_id::text
		FROM carlina.library_derivative_policy_executable_current AS binding
		JOIN carlina.derivative_variants AS variant ON variant.policy_id=binding.policy_id
		JOIN carlina.derivative_recipes AS recipe ON recipe.recipe_id=variant.recipe_id
		JOIN carlina.derivative_formats AS format ON format.format_id=variant.format_id
		WHERE binding.library_id=$1::uuid AND recipe.recipe_key='catalogue' AND format.format_key='jpeg'
		ORDER BY variant.variant_id LIMIT 1
	`, fixture.LibraryID).Scan(&bindingID, &bindingGeneration, &variantID); err != nil {
		t.Fatalf("read executable fixture derivative policy: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.derivatives (
			derivative_id, revision_id, asset_id, library_id, variant_id, generation,
			source_focal_revision, job_id, derivative_policy_binding_id,
			derivative_policy_binding_generation
		)
		SELECT $1::uuid, revision.revision_id, revision.asset_id, revision.library_id,
			$2::uuid, $3, asset.focal_revision, $4::uuid, $5::uuid, $6
		FROM carlina.asset_revisions AS revision
		JOIN carlina.assets AS asset ON asset.asset_id=revision.asset_id AND asset.library_id=revision.library_id
		WHERE revision.revision_id=$7::uuid
	`, derivativeID, variantID, generation, claimed.JobID, bindingID, bindingGeneration, fixture.RevisionID); err != nil {
		t.Fatalf("insert current incomplete derivative target: %v", err)
	}
	return claimed
}

func newRevisionSourceInputProducerLease(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	jobRepository *jobs.Repository,
	fixture revisionSourceInputFixture,
	suffix string,
) jobs.Lease {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"revision_id": fixture.RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := jobRepository.Enqueue(ctx, jobs.EnqueueRequest{
		Queue: "source", Kind: "source.input", Payload: payload, Priority: 70,
		IdempotencyKey: "revision-source-input-producer:" + suffix, MaxAttempts: 5,
	})
	if err != nil {
		t.Fatalf("enqueue source.input producer: %v", err)
	}
	fixture.trackJob(queued.Job.ID)
	return claimRevisionSourceInputJobByID(t, ctx, pool, jobRepository, queued.Job.ID, "source", "source.input", "revision-input-producer-"+suffix)
}

func claimRevisionSourceInputJobByID(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	jobRepository *jobs.Repository,
	jobID, queue, kind, worker string,
) jobs.Lease {
	t.Helper()
	// Some of these jobs are due two seconds after they were put back.
	deadline := time.Now().Add(20 * time.Second)
	for {
		claimed, err := claimCatalogJobByID(ctx, pool, jobRepository, jobID, queue, kind, worker, time.Minute)
		if err == nil {
			return claimed.CurrentLease()
		}
		if !errors.Is(err, jobs.ErrNotFound) || time.Now().After(deadline) {
			t.Fatalf("claim exact %s/%s fixture %s: %v", queue, kind, jobID, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func assertRevisionSourceInputDeferralDelay(t *testing.T, job jobs.Job) {
	t.Helper()
	delay := job.AvailableAt.Sub(job.UpdatedAt)
	if delta := delay - 2*time.Second; delta < -200*time.Millisecond || delta > 200*time.Millisecond {
		t.Fatalf("media.input_pending delay = %s, want 2s ±200ms", delay)
	}
}

func makeRevisionSourceInputJobAvailable(t *testing.T, ctx context.Context, pool *pgxpool.Pool, jobID string) {
	t.Helper()
	result, err := pool.Exec(ctx, `
		UPDATE carlina.jobs SET available_at=clock_timestamp()
		WHERE job_id=$1::uuid AND state='queued'
	`, jobID)
	if err != nil || result.RowsAffected() != 1 {
		t.Fatalf("make exact deferred media job %s immediately available: rows=%d error=%v",
			jobID, result.RowsAffected(), err)
	}
}

func revisionSourceInputRequestFromDB(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	fixture revisionSourceInputFixture,
) SourceInputRequest {
	t.Helper()
	request := SourceInputRequest{}
	var sourceModifiedAt sql.NullTime
	err := pool.QueryRow(ctx, `
		SELECT materialization.materialization_id::text, materialization.source_object_id::text,
			materialization.asset_id::text, materialization.library_id::text,
			store.backend_key, materialization.source_etag, materialization.source_byte_length,
			materialization.source_media_type, materialization.source_name,
			materialization.source_modified_at, revision.revision_id::text, revision.sha256,
			binding.active_policy_id::text, binding.selection_generation, selection_policy.definition_digest
		FROM carlina.source_materializations AS materialization
		JOIN carlina.asset_revisions AS revision ON revision.revision_id=materialization.revision_id
		JOIN carlina.blobs AS blob ON blob.blob_id=revision.blob_id
		JOIN carlina.stores AS store ON store.store_id=blob.store_id
		JOIN carlina.source_assets AS source_asset ON source_asset.source_object_id=materialization.source_object_id
		 AND source_asset.asset_id=materialization.asset_id AND source_asset.library_id=materialization.library_id
		JOIN carlina.source_bindings AS binding ON binding.source_binding_id=source_asset.source_binding_id
		 AND binding.library_id=source_asset.library_id
		JOIN carlina.source_selection_policies AS selection_policy ON selection_policy.policy_id=binding.active_policy_id
		 AND selection_policy.source_binding_id=binding.source_binding_id
		WHERE materialization.materialization_id=$1::uuid AND revision.revision_id=$2::uuid
	`, fixture.SourceMaterializationID, fixture.RevisionID).Scan(
		&request.MaterializationID, &request.SourceObjectID, &request.AssetID, &request.LibraryID,
		&request.BackendKey, &request.ETag, &request.Bytes, &request.MediaType, &request.Filename,
		&sourceModifiedAt, &request.RevisionID, &request.SHA256,
		&request.SelectionPolicyID, &request.SelectionGeneration, &request.SelectionDigest,
	)
	if err != nil {
		t.Fatalf("build exact current source input request: %v", err)
	}
	if sourceModifiedAt.Valid {
		value := sourceModifiedAt.Time
		request.SourceModifiedAt = &value
	}
	return request
}

type revisionSourceInputPublication struct {
	calls int
}

func (publication *revisionSourceInputPublication) Publish(_ context.Context, _ pgx.Tx) error {
	publication.calls++
	return nil
}

func waitForRevisionSourceInputBudgetWait(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE wait_event_type='Lock' AND query ILIKE '%source_input_budgets%'
			)
		`).Scan(&waiting); err != nil {
			t.Fatalf("inspect bounded source-input lock wait: %v", err)
		}
		if waiting {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("source-input operation did not reach the serialized budget row")
}
