//go:build integration

package source

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

var errSourceInputAdmissionDeniedForTest = errors.New("test source-input admission denied")

type sourceInputAdmissionProbe struct {
	calls     int
	lastLease jobs.Lease
	backend   string
	bytes     int64
}

func (probe *sourceInputAdmissionProbe) Admit(_ context.Context, lease jobs.Lease,
	backend string, bytes int64,
) error {
	probe.calls++
	probe.lastLease = lease
	probe.backend = backend
	probe.bytes = bytes
	return errSourceInputAdmissionDeniedForTest
}

func TestOpenSourceInputFencesAndReopensCurrentRevisionPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	var originalStoreID, derivativeStoreID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind) VALUES ($1, 'local') RETURNING store_id::text`,
		"source.input.original."+suffix).Scan(&originalStoreID); err != nil {
		t.Fatal(err)
	}
	derivativeBackend := "source.input.derivative." + suffix
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind) VALUES ($1, 'local') RETURNING store_id::text`,
		derivativeBackend).Scan(&derivativeStoreID); err != nil {
		t.Fatal(err)
	}
	libraryID, err := testsupport.InsertLibraryWithMigrationBinding(ctx, pool,
		"source.input."+suffix, "Source input integration", originalStoreID, derivativeStoreID, "")
	if err != nil {
		t.Fatal(err)
	}
	hasher, err := identity.NewArgon2idHasher(identity.Argon2Parameters{
		Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	adminPassword := []byte("source input integration password")
	adminHash, err := hasher.Hash(adminPassword)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		WITH inserted AS (
			INSERT INTO carlina.users (username, display_name, system_role)
			VALUES ($1, 'Source Input', 'admin') RETURNING user_id
		), credential AS (
			INSERT INTO carlina.local_credentials (user_id, password_hash)
			SELECT user_id, $2 FROM inserted
		)
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		SELECT $3::uuid, user_id, 'owner', user_id FROM inserted`,
		"source.input."+suffix, adminHash, libraryID); err != nil {
		t.Fatal(err)
	}
	identities, err := identity.NewWithOptions(pool, hasher, identity.SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: 2 * time.Minute,
		PasswordConcurrency: 2, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}, identity.RepositoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	issued, err := identities.AuthenticateLocal(ctx, "source.input."+suffix, adminPassword,
		"source input integration", "source-input-integration")
	if err != nil {
		t.Fatal(err)
	}
	session, err := identities.ResolveSession(ctx, issued.Token)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: 2 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	fixtureJobIDs := make([]string, 0, 8)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		seen := make(map[string]struct{}, len(fixtureJobIDs))
		for _, jobID := range fixtureJobIDs {
			if _, exists := seen[jobID]; exists {
				continue
			}
			seen[jobID] = struct{}{}
			job, getErr := jobRepository.Get(cleanupCtx, jobID)
			if getErr != nil {
				t.Errorf("read exact source-input fixture job for cleanup: %v", getErr)
				continue
			}
			switch job.State {
			case jobs.StateQueued, jobs.StateWaiting:
				if _, cancelErr := jobRepository.RequestCancellation(cleanupCtx, jobID); cancelErr != nil {
					t.Errorf("cancel exact queued source-input fixture job: %v", cancelErr)
				}
			case jobs.StateRunning:
				requested, cancelErr := jobRepository.RequestCancellation(cleanupCtx, jobID)
				if cancelErr != nil {
					t.Errorf("request cancellation for exact source-input fixture job: %v", cancelErr)
					continue
				}
				if _, updateErr := pool.Exec(cleanupCtx, `
					UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()+interval '1 minute'
					WHERE job_id=$1::uuid AND state='running' AND lease_owner=$2 AND lease_token=$3::uuid`,
					requested.ID, requested.LeaseOwner, requested.LeaseToken); updateErr != nil {
					t.Errorf("refresh exact source-input fixture lease for cleanup: %v", updateErr)
					continue
				}
				if _, acknowledgeErr := jobRepository.AcknowledgeCancellation(cleanupCtx, requested.CurrentLease()); acknowledgeErr != nil {
					t.Errorf("acknowledge exact source-input fixture cancellation: %v", acknowledgeErr)
				}
			}
		}
	})
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	fixturePath := filepath.Join(root, "original.jpg")
	if err := os.WriteFile(fixturePath, localIntegrationOriginalBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(LocalRootManifest{Roots: []LocalRootManifestEntry{{
		ID: "photos", Label: "Generated test photos", HostPath: root,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(t.TempDir(), "roots.json")
	if err := os.WriteFile(manifestPath, manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	spool := t.TempDir()
	roots, err := LoadLocalRootsWithOptions(manifestPath,
		LocalRootOptions{MaximumFileBytes: 1 << 20}, spool)
	if err != nil {
		t.Fatal(err)
	}
	defer roots.Close() //nolint:errcheck
	coordinator, err := NewCoordinatorWithOptions(repository, nil, nil, CoordinatorOptions{
		LocalRoots: roots, OriginalMaxBytes: 1 << 20, LocalOriginalSpoolDirectory: spool,
	})
	if err != nil {
		t.Fatal(err)
	}
	admissionProbe := &sourceInputAdmissionProbe{}
	deniedCoordinator, err := NewCoordinatorWithOptions(repository, nil, nil, CoordinatorOptions{
		LocalRoots: roots, OriginalMaxBytes: 1 << 20, LocalOriginalSpoolDirectory: spool,
		SourceInputAdmission: admissionProbe,
	})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := coordinator.CreateLocalBinding(ctx, session,
		CreateLocalBindingInput{LibraryID: libraryID, RootID: "photos", RootPath: "/"}, "source-input-binding")
	if err != nil || !binding.Created {
		t.Fatalf("CreateLocalBinding() = %+v, %v", binding, err)
	}
	scan, err := coordinator.ReconcileBatch(ctx, session, binding.Binding.ID, "source-input-scan")
	if err != nil || scan.State != "completed" || scan.ObjectsSeen != 1 {
		t.Fatalf("ReconcileBatch() = %+v, %v", scan, err)
	}
	cancelLatestPreparation(t, ctx, coordinator, session, binding.Binding.ID)
	objects, err := coordinator.ListObjects(ctx, session, binding.Binding.ID, 10)
	if err != nil || len(objects) != 1 {
		t.Fatalf("ListObjects() = %+v, %v", objects, err)
	}
	materialization, err := coordinator.RequestMaterialization(ctx, session, binding.Binding.ID,
		objects[0].ID, "source-input-materialize")
	if err != nil || !materialization.Created {
		t.Fatalf("RequestMaterialization() = %+v, %v", materialization, err)
	}
	fixtureJobIDs = append(fixtureJobIDs, materialization.Materialization.JobID)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.jobs SET priority=32767, available_at=clock_timestamp()-interval '100 years'
		WHERE job_id=$1::uuid AND state='queued'`, materialization.Materialization.JobID); err != nil {
		t.Fatal(err)
	}
	materializeJob, found, err := jobRepository.ClaimKind(ctx, "source", "source.materialize", "source-input-materializer")
	if err != nil || !found || materializeJob.ID != materialization.Materialization.JobID {
		t.Fatalf("ClaimKind(source.materialize) = %+v, %t, %v", materializeJob, found, err)
	}
	if _, err := deniedCoordinator.OpenMaterialization(ctx, materializeJob.CurrentLease(), materialization.Materialization.ID); !errors.Is(err, errSourceInputAdmissionDeniedForTest) {
		t.Fatalf("OpenMaterialization(admission denied) = %v, want admission error", err)
	}
	if admissionProbe.calls != 1 || admissionProbe.lastLease != materializeJob.CurrentLease() ||
		admissionProbe.backend != derivativeBackend || admissionProbe.bytes != int64(len(localIntegrationOriginalBytes)) {
		t.Fatalf("materialization admission = calls=%d lease=%+v backend=%q bytes=%d",
			admissionProbe.calls, admissionProbe.lastLease, admissionProbe.backend, admissionProbe.bytes)
	}
	materialized, err := coordinator.OpenMaterialization(ctx, materializeJob.CurrentLease(), materialization.Materialization.ID)
	if err != nil {
		t.Fatal(err)
	}
	inputStore, err := storage.NewLocalStore(derivativeBackend, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	catalogRepository, err := catalog.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	if err := catalogRepository.ConfigureSourceInputBudget(ctx, derivativeBackend, 1<<20, 4, 60); err != nil {
		t.Fatal(err)
	}
	reservation, err := catalogRepository.ReserveSourceInput(ctx, materializeJob.CurrentLease(),
		derivativeBackend, materialized.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	staged, stageErr := inputStore.StageSourceInput(ctx, reservation.InputID, materialized.Body, reservation.ReservedBytes)
	closeErr := materialized.Body.Close()
	if stageErr != nil || closeErr != nil {
		t.Fatalf("StageSourceInput() = %v, close=%v", stageErr, closeErr)
	}
	if _, err := inputStore.CommitSourceInput(ctx, reservation.InputID, staged); err != nil {
		t.Fatal(err)
	}
	witnessKey, err := storage.SourceWitnessKey(materialized.LibraryID, staged.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	attached, err := catalogRepository.AttachPreparedSource(ctx, materializeJob.CurrentLease(), catalog.PreparedSource{
		CachedSource: catalog.CachedSource{SourceCacheRequest: catalog.SourceCacheRequest{
			MaterializationID: materialized.MaterializationID, SourceObjectID: materialized.SourceObjectID,
			AssetID: materialized.AssetID, LibraryID: materialized.LibraryID, BackendKey: materialized.BackendKey,
			ETag: materialized.ETag, Bytes: materialized.Bytes, MediaType: materialized.MediaType,
			Filename: materialized.Name, SourceModifiedAt: materialized.SourceModifiedAt,
		}, ObjectKey: witnessKey, SHA256: staged.SHA256}, Reservation: reservation,
	})
	if err != nil || attached.RevisionID == "" {
		t.Fatalf("AttachPreparedSource() = %+v, %v", attached, err)
	}
	if attached.SHA256 != fmt.Sprintf("%x", sha256.Sum256(localIntegrationOriginalBytes)) {
		t.Fatalf("prepared source digest = %s, want generated fixture digest", attached.SHA256)
	}
	var healthyProducerID string
	var healthyGeneration int64
	var healthyInputID sql.NullString
	if err := pool.QueryRow(ctx, `
		SELECT acquisition_job_id::text, acquisition_generation, input_id::text
		FROM carlina.source_revision_inputs WHERE revision_id=$1::uuid`, attached.RevisionID).Scan(
		&healthyProducerID, &healthyGeneration, &healthyInputID); err != nil {
		t.Fatal(err)
	}
	if !healthyInputID.Valid || healthyInputID.String != reservation.InputID {
		t.Fatalf("prepared source input head = %v, want reservation %s", healthyInputID, reservation.InputID)
	}
	healthyProducer, err := jobRepository.Get(ctx, healthyProducerID)
	if err != nil || healthyProducer.State != jobs.StateSucceeded {
		t.Fatalf("prepared source producer = %+v, %v; want succeeded", healthyProducer, err)
	}
	sourceInputJobIDs := func() []string {
		t.Helper()
		rows, err := pool.Query(ctx, `
			SELECT job_id::text FROM carlina.jobs
			WHERE queue='source' AND kind='source.input' AND payload->>'revision_id'=$1
			ORDER BY job_id`, attached.RevisionID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	jobsBeforeReclaimedReplay := sourceInputJobIDs()
	reclaimTag, err := pool.Exec(ctx, `
		UPDATE carlina.source_revision_inputs SET input_id=NULL
		WHERE revision_id=$1::uuid AND acquisition_job_id=$2::uuid
			AND acquisition_generation=$3 AND input_id=$4::uuid`,
		attached.RevisionID, healthyProducerID, healthyGeneration, reservation.InputID)
	if err != nil {
		t.Fatal(err)
	}
	if reclaimTag.RowsAffected() != 1 {
		t.Fatalf("reclaim healthy source input association = %d rows", reclaimTag.RowsAffected())
	}
	defer func() {
		_, _ = pool.Exec(context.Background(), `
			UPDATE carlina.source_revision_inputs SET input_id=$4::uuid
			WHERE revision_id=$1::uuid AND acquisition_job_id=$2::uuid
				AND acquisition_generation=$3 AND input_id IS NULL`,
			attached.RevisionID, healthyProducerID, healthyGeneration, reservation.InputID)
	}()
	for _, requestID := range []string{"source-input-healthy-reclaimed-once", "source-input-healthy-reclaimed-twice"} {
		replayed, err := coordinator.RequestMaterialization(ctx, session, binding.Binding.ID, objects[0].ID, requestID)
		if err != nil || replayed.Created || replayed.Materialization.ID != attached.MaterializationID ||
			replayed.Materialization.RevisionID != attached.RevisionID || replayed.Materialization.BlobID != attached.BlobID ||
			replayed.Materialization.State != "cached" {
			t.Fatalf("RequestMaterialization(healthy reclaimed input) = %+v, %v", replayed, err)
		}
	}
	var replayedProducerID string
	var replayedGeneration int64
	var replayedInputID sql.NullString
	if err := pool.QueryRow(ctx, `
		SELECT acquisition_job_id::text, acquisition_generation, input_id::text
		FROM carlina.source_revision_inputs WHERE revision_id=$1::uuid`, attached.RevisionID).Scan(
		&replayedProducerID, &replayedGeneration, &replayedInputID); err != nil {
		t.Fatal(err)
	}
	if replayedProducerID != healthyProducerID || replayedGeneration != healthyGeneration || replayedInputID.Valid {
		t.Fatalf("healthy reclaimed input replay changed head: job=%s generation=%d input=%v",
			replayedProducerID, replayedGeneration, replayedInputID)
	}
	jobsAfterReclaimedReplay := sourceInputJobIDs()
	beforeReclaimedReplay := make(map[string]struct{}, len(jobsBeforeReclaimedReplay))
	for _, id := range jobsBeforeReclaimedReplay {
		beforeReclaimedReplay[id] = struct{}{}
	}
	for _, id := range jobsAfterReclaimedReplay {
		if _, ok := beforeReclaimedReplay[id]; !ok {
			fixtureJobIDs = append(fixtureJobIDs, id)
		}
	}
	jobsChanged := len(jobsAfterReclaimedReplay) != len(jobsBeforeReclaimedReplay)
	if !jobsChanged {
		for index := range jobsBeforeReclaimedReplay {
			if jobsAfterReclaimedReplay[index] != jobsBeforeReclaimedReplay[index] {
				jobsChanged = true
				break
			}
		}
	}
	if jobsChanged {
		t.Fatalf("healthy reclaimed input replay changed source.input jobs: before=%v after=%v",
			jobsBeforeReclaimedReplay, jobsAfterReclaimedReplay)
	}
	restoreTag, err := pool.Exec(ctx, `
		UPDATE carlina.source_revision_inputs SET input_id=$4::uuid
		WHERE revision_id=$1::uuid AND acquisition_job_id=$2::uuid
			AND acquisition_generation=$3 AND input_id IS NULL`,
		attached.RevisionID, healthyProducerID, healthyGeneration, reservation.InputID)
	if err != nil {
		t.Fatal(err)
	}
	if restoreTag.RowsAffected() != 1 {
		t.Fatalf("restore healthy source input association = %d rows", restoreTag.RowsAffected())
	}

	// Change the active include policy after the immutable materialization was
	// recorded. Reacquisition must carry this current policy snapshot rather
	// than requiring the old materialization selection witness to remain active.
	newPolicy, err := coordinator.CreateSelectionPolicy(ctx, session, binding.Binding.ID,
		CreateSelectionPolicyInput{Definition: SelectionDefinition{Name: "Current input policy",
			DefaultAction: SelectionInclude, CaseMode: SelectionCaseFolded}}, "source-input-new-policy")
	if err != nil || !newPolicy.Created {
		t.Fatalf("CreateSelectionPolicy() = %+v, %v", newPolicy, err)
	}
	if _, err := coordinator.ActivateSelectionPolicy(ctx, session, binding.Binding.ID,
		newPolicy.Policy.ID, "source-input-new-policy"); err != nil {
		t.Fatal(err)
	}
	selection, err := coordinator.GetSelection(ctx, session, binding.Binding.ID)
	if err != nil || selection.ActivePolicy.ID != newPolicy.Policy.ID {
		t.Fatalf("GetSelection() = %+v, %v", selection, err)
	}

	inputJob := enqueueAndClaimSourceInputTestJob(t, ctx, jobRepository, suffix, "pending", &fixtureJobIDs)
	setSourceInputHeadJob(t, ctx, pool, attached.RevisionID, inputJob.ID)
	if _, err := deniedCoordinator.OpenSourceInput(ctx, inputJob.CurrentLease(), attached.RevisionID); !errors.Is(err, errSourceInputAdmissionDeniedForTest) {
		t.Fatalf("OpenSourceInput(admission denied) = %v, want admission error", err)
	}
	if admissionProbe.calls != 2 || admissionProbe.lastLease != inputJob.CurrentLease() ||
		admissionProbe.backend != derivativeBackend || admissionProbe.bytes != int64(len(localIntegrationOriginalBytes)) {
		t.Fatalf("source-input admission = calls=%d lease=%+v backend=%q bytes=%d",
			admissionProbe.calls, admissionProbe.lastLease, admissionProbe.backend, admissionProbe.bytes)
	}
	assertSourceInputOpens(t, ctx, coordinator, inputJob.CurrentLease(), attached.RevisionID,
		attached.SHA256, selection)
	markSourceIntegrationRevisionReady(t, ctx, pool, attached.RevisionID)
	readyJob := enqueueAndClaimSourceInputTestJob(t, ctx, jobRepository, suffix, "ready", &fixtureJobIDs)
	setSourceInputHeadJob(t, ctx, pool, attached.RevisionID, readyJob.ID)
	assertSourceInputOpens(t, ctx, coordinator, readyJob.CurrentLease(), attached.RevisionID,
		attached.SHA256, selection)
	excludedPolicy, err := coordinator.CreateSelectionPolicy(ctx, session, binding.Binding.ID,
		CreateSelectionPolicyInput{Definition: SelectionDefinition{Name: "Exclude source inputs",
			DefaultAction: SelectionExclude, CaseMode: SelectionCaseFolded}}, "source-input-exclude-policy")
	if err != nil || !excludedPolicy.Created {
		t.Fatalf("CreateSelectionPolicy(excluded target) = %+v, %v", excludedPolicy, err)
	}
	if _, err := coordinator.ActivateSelectionPolicy(ctx, session, binding.Binding.ID,
		excludedPolicy.Policy.ID, "source-input-exclude-policy"); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.OpenSourceInput(ctx, readyJob.CurrentLease(), attached.RevisionID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenSourceInput(excluded current source) = %v, want ErrNotFound", err)
	}
	if _, err := coordinator.ActivateSelectionPolicy(ctx, session, binding.Binding.ID,
		newPolicy.Policy.ID, "source-input-reactivate-policy"); err != nil {
		t.Fatal(err)
	}
	selection, err = coordinator.GetSelection(ctx, session, binding.Binding.ID)
	if err != nil || selection.ActivePolicy.ID != newPolicy.Policy.ID || selection.SelectionGeneration <= 2 {
		t.Fatalf("GetSelection(re-activated input policy) = %+v, %v", selection, err)
	}
	assertSourceInputOpens(t, ctx, coordinator, readyJob.CurrentLease(), attached.RevisionID,
		attached.SHA256, selection)

	if _, err := coordinator.OpenSourceInput(ctx, jobs.Lease{
		JobID: readyJob.ID, WorkerID: "wrong-owner", Token: readyJob.LeaseToken,
	}, attached.RevisionID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenSourceInput(wrong owner) = %v, want ErrNotFound", err)
	}
	if _, err := coordinator.OpenSourceInput(ctx, jobs.Lease{
		JobID: readyJob.ID, WorkerID: readyJob.LeaseOwner, Token: "11111111-1111-4111-8111-111111111111",
	}, attached.RevisionID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenSourceInput(wrong token) = %v, want ErrNotFound", err)
	}
	otherInputJob := enqueueAndClaimSourceInputTestJob(t, ctx, jobRepository, suffix, "head-mismatch", &fixtureJobIDs)
	if _, err := coordinator.OpenSourceInput(ctx, otherInputJob.CurrentLease(), attached.RevisionID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenSourceInput(stale acquisition head) = %v, want ErrNotFound", err)
	}
	wrongKind := enqueueAndClaimSourceInputTestKindJob(t, ctx, jobRepository, suffix, &fixtureJobIDs)
	setSourceInputHeadJob(t, ctx, pool, attached.RevisionID, wrongKind.ID)
	if _, err := coordinator.OpenSourceInput(ctx, wrongKind.CurrentLease(), attached.RevisionID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenSourceInput(wrong kind) = %v, want ErrNotFound", err)
	}
	setSourceInputHeadJob(t, ctx, pool, attached.RevisionID, readyJob.ID)

	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE job_id = $1::uuid`, readyJob.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.OpenSourceInput(ctx, readyJob.CurrentLease(), attached.RevisionID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenSourceInput(expired lease) = %v, want ErrNotFound", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at = clock_timestamp() + interval '1 minute' WHERE job_id = $1::uuid`, readyJob.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET cancel_requested_at = clock_timestamp() WHERE job_id = $1::uuid`, readyJob.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.OpenSourceInput(ctx, readyJob.CurrentLease(), attached.RevisionID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenSourceInput(cancelled lease) = %v, want ErrNotFound", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET cancel_requested_at = NULL WHERE job_id = $1::uuid`, readyJob.ID); err != nil {
		t.Fatal(err)
	}

	var sourceETag string
	if err := pool.QueryRow(ctx, `SELECT etag FROM carlina.source_objects WHERE source_object_id = $1::uuid`,
		attached.SourceObjectID).Scan(&sourceETag); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_objects SET etag = '"changed"' WHERE source_object_id = $1::uuid`,
		attached.SourceObjectID); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.OpenSourceInput(ctx, readyJob.CurrentLease(), attached.RevisionID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenSourceInput(changed observation) = %v, want ErrNotFound", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_objects SET etag = $2 WHERE source_object_id = $1::uuid`,
		attached.SourceObjectID, sourceETag); err != nil {
		t.Fatal(err)
	}
	deadProducer, err := jobRepository.Fail(ctx, readyJob.CurrentLease(), jobs.Failure{
		Code: "source_input_fixture_failure", Message: "synthetic terminal producer failure",
	})
	if err != nil || deadProducer.State != jobs.StateDead {
		t.Fatalf("Fail(source.input fixture producer) = %+v, %v", deadProducer, err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_revision_inputs SET input_id = NULL WHERE revision_id = $1::uuid`, attached.RevisionID); err != nil {
		t.Fatal(err)
	}

	type retryFacts struct {
		materializationID, revisionID, libraryID, blobID, sha256 string
		etag, mediaType, sourceName, sourceModifiedAt            string
		bytes                                                    int64
		selectionPolicyID, selectionDigest                       string
		selectionGeneration                                      int64
	}
	readRetryFacts := func() retryFacts {
		t.Helper()
		var facts retryFacts
		if err := pool.QueryRow(ctx, `
			SELECT head.materialization_id::text, revision.revision_id::text, revision.library_id::text,
				revision.blob_id::text, revision.sha256, sm.source_etag, sm.source_media_type,
				sm.source_name, COALESCE(sm.source_modified_at::text, ''), sm.source_byte_length,
				sm.selection_policy_id::text, sm.selection_digest, sm.selection_generation
			FROM carlina.source_revision_inputs head
			JOIN carlina.asset_revisions revision ON revision.revision_id=head.revision_id
			JOIN carlina.source_materializations sm ON sm.materialization_id=head.materialization_id
			WHERE head.revision_id=$1::uuid`, attached.RevisionID).Scan(
			&facts.materializationID, &facts.revisionID, &facts.libraryID, &facts.blobID, &facts.sha256,
			&facts.etag, &facts.mediaType, &facts.sourceName, &facts.sourceModifiedAt, &facts.bytes,
			&facts.selectionPolicyID, &facts.selectionDigest, &facts.selectionGeneration); err != nil {
			t.Fatal(err)
		}
		return facts
	}
	factsBeforeRetry := readRetryFacts()
	firstRetry, err := coordinator.RequestMaterialization(ctx, session, binding.Binding.ID,
		objects[0].ID, "source-input-retry")
	if err != nil || firstRetry.Created || firstRetry.Materialization.ID != attached.MaterializationID ||
		firstRetry.Materialization.RevisionID != attached.RevisionID || firstRetry.Materialization.BlobID != attached.BlobID ||
		firstRetry.Materialization.State != "cached" {
		t.Fatalf("RequestMaterialization(reacquire dead source input) = %+v, %v", firstRetry, err)
	}
	var retryJobID string
	var retryGeneration int64
	var retryInputID sql.NullString
	if err := pool.QueryRow(ctx, `
		SELECT acquisition_job_id::text, acquisition_generation, input_id::text
		FROM carlina.source_revision_inputs WHERE revision_id=$1::uuid`, attached.RevisionID).Scan(
		&retryJobID, &retryGeneration, &retryInputID); err != nil {
		t.Fatal(err)
	}
	fixtureJobIDs = append(fixtureJobIDs, retryJobID)
	wantRetryKey := fmt.Sprintf("source.input:%s:2", attached.RevisionID)
	retryJob, err := jobRepository.Get(ctx, retryJobID)
	if err != nil || retryJob.Queue != "source" || retryJob.Kind != "source.input" ||
		retryJob.State != jobs.StateQueued || retryJob.Priority != 70 || retryJob.IdempotencyKey != wantRetryKey ||
		retryGeneration != 2 || retryInputID.Valid {
		t.Fatalf("reacquired source-input head/job = %+v generation=%d input=%v err=%v",
			retryJob, retryGeneration, retryInputID, err)
	}
	var retryPayload struct {
		RevisionID string `json:"revision_id"`
	}
	if err := json.Unmarshal(retryJob.Payload, &retryPayload); err != nil || retryPayload.RevisionID != attached.RevisionID {
		t.Fatalf("reacquisition payload = %s, %v", retryJob.Payload, err)
	}
	var retryKeyCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs WHERE idempotency_key=$1`, wantRetryKey).Scan(&retryKeyCount); err != nil || retryKeyCount != 1 {
		t.Fatalf("reacquisition producer key count = %d, %v", retryKeyCount, err)
	}
	secondRetry, err := coordinator.RequestMaterialization(ctx, session, binding.Binding.ID,
		objects[0].ID, "source-input-retry-queued")
	if err != nil || secondRetry.Created || secondRetry.Materialization.ID != firstRetry.Materialization.ID {
		t.Fatalf("RequestMaterialization(queued reacquisition replay) = %+v, %v", secondRetry, err)
	}
	var replayJobID string
	var replayGeneration int64
	var replayInputID sql.NullString
	if err := pool.QueryRow(ctx, `
		SELECT acquisition_job_id::text, acquisition_generation, input_id::text
		FROM carlina.source_revision_inputs WHERE revision_id=$1::uuid`, attached.RevisionID).Scan(
		&replayJobID, &replayGeneration, &replayInputID); err != nil {
		t.Fatal(err)
	}
	if replayJobID != retryJobID || replayGeneration != retryGeneration || replayInputID.Valid {
		t.Fatalf("queued reacquisition replay changed head: job=%s generation=%d input=%v",
			replayJobID, replayGeneration, replayInputID)
	}
	factsAfterRetry := readRetryFacts()
	if factsAfterRetry != factsBeforeRetry {
		t.Fatalf("reacquisition changed immutable revision/materialization facts: before=%+v after=%+v",
			factsBeforeRetry, factsAfterRetry)
	}
	if err := coordinator.RevokeBinding(ctx, session, binding.Binding.ID, "source-input-revoke"); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.RequestMaterialization(ctx, session, binding.Binding.ID,
		objects[0].ID, "source-input-retry-revoked"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RequestMaterialization(revoked source) = %v, want ErrNotFound", err)
	}
	var afterRevocationJobID string
	var afterRevocationGeneration int64
	var afterRevocationInputID sql.NullString
	if err := pool.QueryRow(ctx, `
		SELECT acquisition_job_id::text, acquisition_generation, input_id::text
		FROM carlina.source_revision_inputs WHERE revision_id=$1::uuid`, attached.RevisionID).Scan(
		&afterRevocationJobID, &afterRevocationGeneration, &afterRevocationInputID); err != nil {
		t.Fatal(err)
	}
	if afterRevocationJobID != retryJobID || afterRevocationGeneration != retryGeneration || afterRevocationInputID.Valid {
		t.Fatalf("revoked replay advanced source-input head: job=%s generation=%d input=%v",
			afterRevocationJobID, afterRevocationGeneration, afterRevocationInputID)
	}
	revokedJob := enqueueAndClaimSourceInputTestJob(t, ctx, jobRepository, suffix, "revoked", &fixtureJobIDs)
	setSourceInputHeadJob(t, ctx, pool, attached.RevisionID, revokedJob.ID)
	if _, err := coordinator.OpenSourceInput(ctx, revokedJob.CurrentLease(), attached.RevisionID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenSourceInput(revoked binding) = %v, want ErrNotFound", err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_input_reservations
		SET last_used_at=clock_timestamp()-interval '2 minutes'
		WHERE input_id=$1::uuid`, reservation.InputID); err != nil {
		t.Fatal(err)
	}
	inputClaims, err := catalogRepository.ClaimSourceInputReclamation(ctx, derivativeBackend, 16)
	if err != nil || len(inputClaims) != 1 || inputClaims[0].InputID != reservation.InputID {
		t.Fatalf("ClaimSourceInputReclamation(test source) = %+v, %v", inputClaims, err)
	}
	if err := inputStore.DeleteSourceInput(ctx, reservation.InputID); err != nil {
		t.Fatal(err)
	}
	if err := catalogRepository.CompleteSourceInputReclamation(ctx, inputClaims[0]); err != nil {
		t.Fatal(err)
	}
}

func enqueueAndClaimSourceInputTestJob(t *testing.T, ctx context.Context, repository *jobs.Repository,
	suffix, label string, fixtureJobIDs *[]string,
) jobs.Job {
	t.Helper()
	workerID := "source-input-" + suffix + "-" + label
	key := "source-input-test:" + suffix + ":" + label
	enqueued, err := repository.Enqueue(ctx, jobs.EnqueueRequest{
		Queue: "source", Kind: "source.input", Payload: []byte(`{"fixture":true}`),
		Priority: 32767, AvailableAt: time.Unix(0, 0).UTC(), IdempotencyKey: key, MaxAttempts: 3,
	})
	if err != nil {
		t.Fatalf("enqueue source.input %s: %v", label, err)
	}
	*fixtureJobIDs = append(*fixtureJobIDs, enqueued.Job.ID)
	claimed, found, err := repository.ClaimKind(ctx, "source", "source.input", workerID)
	if err != nil || !found || claimed.ID != enqueued.Job.ID {
		t.Fatalf("claim source.input %s = %+v found=%t err=%v", label, claimed, found, err)
	}
	return claimed
}

func enqueueAndClaimSourceInputTestKindJob(t *testing.T, ctx context.Context, repository *jobs.Repository,
	suffix string, fixtureJobIDs *[]string,
) jobs.Job {
	t.Helper()
	workerID := "source-input-" + suffix + "-wrong-kind"
	enqueued, err := repository.Enqueue(ctx, jobs.EnqueueRequest{
		Queue: "source", Kind: "source.other", Payload: []byte(`{}`),
		Priority: 32767, AvailableAt: time.Unix(0, 0).UTC(),
		IdempotencyKey: "source-input-test:" + suffix + ":wrong-kind", MaxAttempts: 3,
	})
	if err != nil {
		t.Fatalf("enqueue wrong-kind source job: %v", err)
	}
	*fixtureJobIDs = append(*fixtureJobIDs, enqueued.Job.ID)
	claimed, found, err := repository.ClaimKind(ctx, "source", "source.other", workerID)
	if err != nil || !found || claimed.ID != enqueued.Job.ID {
		t.Fatalf("claim wrong-kind source job = %+v found=%t err=%v", claimed, found, err)
	}
	return claimed
}

func setSourceInputHeadJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	revisionID, jobID string,
) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_revision_inputs
		SET acquisition_job_id = $2::uuid
		WHERE revision_id = $1::uuid`, revisionID, jobID); err != nil {
		t.Fatal(err)
	}
}

func assertSourceInputOpens(t *testing.T, ctx context.Context, coordinator *Coordinator,
	lease jobs.Lease, revisionID, expectedSHA256 string, selection SelectionState,
) {
	t.Helper()
	opened, err := coordinator.OpenSourceInput(ctx, lease, revisionID)
	if err != nil {
		t.Fatalf("OpenSourceInput(%s) = %v", revisionID, err)
	}
	actual, readErr := io.ReadAll(opened.Body)
	closeErr := opened.Body.Close()
	if readErr != nil || closeErr != nil || !bytes.Equal(actual, localIntegrationOriginalBytes) {
		t.Fatalf("OpenSourceInput body differs: bytes=%v read=%v close=%v", actual, readErr, closeErr)
	}
	if opened.RevisionID != revisionID || opened.ExpectedSHA256 != expectedSHA256 ||
		opened.SelectionPolicyID != selection.ActivePolicy.ID ||
		opened.SelectionGeneration != selection.SelectionGeneration ||
		opened.SelectionDigest != selection.ActivePolicy.Digest ||
		opened.Name != "original.jpg" || opened.Bytes != int64(len(localIntegrationOriginalBytes)) {
		t.Fatalf("OpenSourceInput current facts = %+v", opened)
	}
}
