//go:build integration

package workers

import (
	"bytes"
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testmedia"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// TestMediaWorkerRetriesInspectionWhenRuntimeChangesPostClaimPostgreSQL
// exercises the public worker path: the old snapshot admits the claim, a
// stricter replacement profile is activated while native inspection is in
// flight, and the publication fence turns the job into a stable retryable
// media.runtime_stale failure without publishing catalog facts.
func TestMediaWorkerRetriesInspectionWhenRuntimeChangesPostClaimPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 16, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	catalogRepository, err := catalog.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute, RetryBase: time.Millisecond, RetryMax: time.Millisecond, ReapLimit: 20})
	if err != nil {
		t.Fatal(err)
	}
	runtimeRepository, err := mediaruntime.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := mediaRuntimeWorkerAcceptanceActor(t, ctx, pool)
	oldSnapshot, replacementProfile, replacementValidation := stageMediaRuntimeWorkerSnapshots(t, ctx, runtimeRepository, actor)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	originalStoreKey := "media.runtime.worker.originals." + suffix
	derivativeStoreKey := "media.runtime.worker.derivatives." + suffix
	bootstrap, err := bootstrapWorkerLibraryFixture(ctx, pool, "media.runtime.worker."+suffix, "Media runtime worker acceptance", originalStoreKey, derivativeStoreKey)
	if err != nil {
		t.Fatal(err)
	}
	originalStore, err := storage.NewLocalStore(originalStoreKey, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	derivativeStore, err := storage.NewLocalStore(derivativeStoreKey, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ingestor, err := catalog.NewIngestor(catalogRepository, originalStore, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	fixtureBytes, err := testmedia.InspectionJPEG()
	if err != nil {
		t.Fatal(err)
	}
	ingest, err := ingestor.Ingest(ctx, catalog.UploadRequest{
		LibraryID: bootstrap.Library.ID, IdempotencyKey: "media-runtime-worker:" + suffix,
		Filename: "runtime.jpg", MediaType: "image/jpeg",
	}, bytes.NewReader(fixtureBytes))
	if err != nil {
		t.Fatal(err)
	}
	prioritizeFixtureMediaJob(t, ctx, pool, ingest.JobID)

	inspector := &runtimeAcceptanceBlockingInspector{
		entered: make(chan struct{}), release: make(chan struct{}),
		result: media.Inspection{Version: media.InspectionVersion, SourceWidth: 24, SourceHeight: 16, Width: 24, Height: 16, Orientation: 1},
	}
	worker, err := NewMedia(catalogRepository, jobRepository, []storage.ObjectStore{originalStore, derivativeStore}, inspector, MediaOptions{
		WorkerID: "media-runtime-worker-" + suffix, JobTimeout: 30 * time.Second,
		MaximumConcurrentJobs: 1, RuntimeSnapshot: oldSnapshot, RuntimeCheck: runtimeRepository.CheckActiveInTransaction,
	})
	if err != nil {
		t.Fatal(err)
	}

	result := make(chan struct {
		summary MediaSummary
		err     error
	}, 1)
	go func() {
		summary, runErr := worker.RunOnce(ctx, 1)
		result <- struct {
			summary MediaSummary
			err     error
		}{summary: summary, err: runErr}
	}()
	select {
	case <-inspector.entered:
	case outcome := <-result:
		t.Fatalf("worker completed before native inspection: summary=%+v error=%v", outcome.summary, outcome.err)
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not reach native inspection")
	}
	var claimedState string
	var claimedAttempts int32
	if err := pool.QueryRow(ctx, `SELECT state,attempt_count FROM carlina.jobs WHERE job_id=$1::uuid`, ingest.JobID).Scan(&claimedState, &claimedAttempts); err != nil {
		t.Fatal(err)
	}
	if claimedState != string(jobs.StateRunning) || claimedAttempts != 1 {
		t.Fatalf("pre-activation claimed job state=%s attempts=%d, want running/1", claimedState, claimedAttempts)
	}
	status, err := runtimeRepository.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeRepository.Activate(ctx, actor, mediaruntime.ActivateInput{
		ExpectedGeneration: status.ActivationGeneration, ProfileID: replacementProfile.ProfileID,
		ValidationID: replacementValidation.ValidationID, Reason: "worker-runtime-fence-interleave",
	}); err != nil {
		t.Fatal(err)
	}
	close(inspector.release)
	select {
	case outcome := <-result:
		if outcome.err != nil {
			t.Fatalf("RunOnce() error = %v", outcome.err)
		}
		if outcome.summary.Claimed != 1 || outcome.summary.Retried != 1 || outcome.summary.Succeeded != 0 {
			t.Fatalf("RunOnce() summary = %+v, want one claimed/retried and no success", outcome.summary)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("worker did not finish stale publication")
	}

	var state, errorCode, errorMessage string
	var failureCount, attemptCount int32
	if err := pool.QueryRow(ctx, `SELECT state,last_error_code,last_error_message,failure_count,attempt_count FROM carlina.jobs WHERE job_id=$1::uuid`, ingest.JobID).Scan(&state, &errorCode, &errorMessage, &failureCount, &attemptCount); err != nil {
		t.Fatal(err)
	}
	if state != string(jobs.StateQueued) || errorCode != "media.runtime_stale" || errorMessage != "media runtime changed before catalog publication" || failureCount != 1 || attemptCount != 1 {
		t.Fatalf("stale inspection job state=%s code=%s message=%s failures=%d attempts=%d", state, errorCode, errorMessage, failureCount, attemptCount)
	}
	var revisionState string
	var readyEvents int
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.asset_revisions WHERE revision_id=$1::uuid`, ingest.RevisionID).Scan(&revisionState); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.outbox WHERE idempotency_key=$1`, "media.inspect:"+ingest.JobID).Scan(&readyEvents); err != nil {
		t.Fatal(err)
	}
	if revisionState != "pending_metadata" || readyEvents != 0 {
		t.Fatalf("stale inspection publication revision=%s ready_events=%d, want pending_metadata/0", revisionState, readyEvents)
	}
}

type runtimeAcceptanceBlockingInspector struct {
	entered chan struct{}
	release chan struct{}
	result  media.Inspection
}

func (inspector *runtimeAcceptanceBlockingInspector) Inspect(ctx context.Context, source media.InspectionSource) (media.Inspection, error) {
	if source.Format != imageformat.FormatJPEG {
		return media.Inspection{}, &media.InspectionError{Code: "media.source_facts", Message: "runtime acceptance source format mismatch", Retryable: false}
	}
	close(inspector.entered)
	select {
	case <-inspector.release:
		return inspector.result, nil
	case <-ctx.Done():
		return media.Inspection{}, ctx.Err()
	}
}

func stageMediaRuntimeWorkerSnapshots(t *testing.T, ctx context.Context, repository *mediaruntime.Repository, actor mediaruntime.Actor) (mediaruntime.Snapshot, mediaruntime.Profile, mediaruntime.Validation) {
	t.Helper()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	oldInput := mediaruntime.ProfileInput{MediaStackIdentity: "galleryd.runtime.worker-old-" + suffix, Limits: mediaruntime.Limits{
		MaximumInspectionSourceBytes: mediaruntime.DefaultMaximumInspectionSourceBytes, MaximumSourcePixels: mediaruntime.DefaultMaximumSourcePixels,
		MaximumSourceDimension: mediaruntime.DefaultMaximumSourceDimension, MaximumDerivativeBytes: mediaruntime.DefaultMaximumDerivativeBytes,
		MaximumDecodeBytes: mediaruntime.DefaultMaximumDecodeBytes, MaximumActiveMediaJobs: mediaruntime.DefaultMaximumActiveMediaJobs, MaximumNativeThreadsPerJob: mediaruntime.DefaultMaximumNativeThreadsPerJob,
	}}
	oldProfile, err := repository.StageProfile(ctx, actor, oldInput)
	if err != nil {
		t.Fatal(err)
	}
	oldValidation, err := repository.RecordValidation(ctx, actor, mediaruntime.ValidationInput{ProfileID: oldProfile.ProfileID, ExpectedMediaStackIdentity: oldProfile.MediaStackIdentity, Status: "ok", ArtifactDigest: testsupport.SyntheticMediaRuntimeArtifactDigest, Facts: completeWorkerRuntimeFacts()})
	if err != nil {
		t.Fatal(err)
	}
	status, err := repository.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	oldSnapshot, err := repository.Activate(ctx, actor, mediaruntime.ActivateInput{ExpectedGeneration: status.ActivationGeneration, ProfileID: oldProfile.ProfileID, ValidationID: oldValidation.ValidationID, Reason: "worker-acceptance"})
	if err != nil {
		t.Fatal(err)
	}
	replacementInput := oldInput
	replacementInput.MediaStackIdentity = "galleryd.runtime.worker-stricter-" + suffix
	replacementInput.Limits.MaximumSourcePixels = 100_000_000
	replacementInput.Limits.MaximumSourceDimension = 32_768
	replacementInput.Limits.MaximumDerivativeBytes = 256 << 20
	replacementProfile, err := repository.StageProfile(ctx, actor, replacementInput)
	if err != nil {
		t.Fatal(err)
	}
	replacementValidation, err := repository.RecordValidation(ctx, actor, mediaruntime.ValidationInput{ProfileID: replacementProfile.ProfileID, ExpectedMediaStackIdentity: replacementProfile.MediaStackIdentity, Status: "ok", ArtifactDigest: testsupport.SyntheticMediaRuntimeArtifactDigest, Facts: completeWorkerRuntimeFacts()})
	if err != nil {
		t.Fatal(err)
	}
	return oldSnapshot, replacementProfile, replacementValidation
}

func completeWorkerRuntimeFacts() mediaruntime.CapabilityFacts {
	return mediaruntime.CapabilityFacts{ReleaseSuiteSuccess: true, JPEGQualified: true, WebPQualified: true, AVIFQualified: true, JPEGXLQualified: true, ICCQualified: true, RAWQualified: true}
}

func mediaRuntimeWorkerAcceptanceActor(t *testing.T, ctx context.Context, pool *pgxpool.Pool) mediaruntime.Actor {
	t.Helper()
	var userID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name,system_role) VALUES($1,'Media runtime worker acceptance','admin') RETURNING user_id::text`, "media-runtime-worker-"+strconv.FormatInt(time.Now().UnixNano(), 36)).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	return mediaruntime.Actor{UserID: userID, RequestID: "media-runtime-worker-acceptance"}
}
