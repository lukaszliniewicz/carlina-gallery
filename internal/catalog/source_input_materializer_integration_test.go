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
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestSourceInputMaterializerPublishesLogicalSourceAndReclaimsExactInputPostgreSQL(t *testing.T) {
	ctx, pool := openSourceInputMaterializerDatabase(t)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	backendKey := "catalog.source-input-materializer." + suffix
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, backendKey)
	storeRoot := filepath.Join(t.TempDir(), "derivatives")
	store, err := storage.NewLocalStore(backendKey, storeRoot)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewWithJobs(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	jpegBytes := sourceInputMaterializerJPEG(t)
	// Only one input of this size fits.
	if err := testsupport.SaveImportLimits(ctx, pool, int64(len(jpegBytes)), int64(len(jpegBytes))); err != nil {
		t.Fatal(err)
	}
	materializer, err := NewSourceInputMaterializer(repository, store)
	if err != nil {
		t.Fatal(err)
	}

	managedObjectKey, derivativeObjectKey := sourceInputMaterializerSentinelKeys(t, ctx, pool, fixture)
	managedSentinel := []byte("managed original outside temporary source-input namespace")
	derivativeSentinel := []byte("published derivative outside temporary source-input namespace")
	writeSourceInputMaterializerSentinel(t, ctx, store, managedObjectKey, managedSentinel)
	writeSourceInputMaterializerSentinel(t, ctx, store, derivativeObjectKey, derivativeSentinel)

	publication := &sourceCachePublicationTestDouble{}
	request, materializationJob, materializationID := enqueueSourceInputMaterializerRequest(
		t, ctx, pool, jobRepository, fixture, backendKey, suffix, "initial", int64(len(jpegBytes)), publication,
	)
	// The same materializer goes by the limit that is saved when a transfer begins.
	size := int64(len(jpegBytes))
	if err := testsupport.SaveImportLimits(ctx, pool, size-1, size); err != nil {
		t.Fatal(err)
	}
	if err := materializer.Admit(ctx, materializationJob.CurrentLease(), backendKey, size); !errors.Is(err, storage.ErrObjectTooLarge) {
		t.Fatalf("Admit(over the largest file) = %v, want ErrObjectTooLarge", err)
	}
	if err := testsupport.SaveImportLimits(ctx, pool, size, size); err != nil {
		t.Fatal(err)
	}
	result, err := materializer.Cache(ctx, materializationJob.CurrentLease(), request, io.NopCloser(bytes.NewReader(jpegBytes)))
	if err != nil {
		t.Fatalf("Cache(initial source materialization) = %+v, %v", result, err)
	}
	if publication.Calls() != 1 {
		t.Fatalf("opaque source publication calls = %d, want 1", publication.Calls())
	}

	witnessKey, err := storage.SourceWitnessKey(fixture.LibraryID, result.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	inputID, inputObjectKey := assertSourceInputMaterializerPublication(
		t, ctx, pool, store, request, materializationJob, materializationID, result, jpegBytes, witnessKey,
	)
	if _, err := store.Stat(ctx, witnessKey); !errors.Is(err, storage.ErrObjectNotFound) {
		t.Fatalf("logical source witness has a physical object: stat error = %v, want ErrObjectNotFound", err)
	}

	// A second request cannot reserve its input slot, so its stream must be
	// closed without being read and no revision/head publication may occur.
	secondPublication := &sourceCachePublicationTestDouble{}
	secondRequest, secondJob, secondMaterializationID := enqueueSourceInputMaterializerRequest(
		t, ctx, pool, jobRepository, fixture, backendKey, suffix, "capacity", int64(len(jpegBytes)), secondPublication,
	)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_objects
		SET etag=$2, content_length=$3, media_type=$4, name=$5, modified_at=$6
		WHERE source_object_id=$1::uuid`, fixture.SourceObjectID, request.ETag, request.Bytes,
		request.MediaType, request.Filename, request.SourceModifiedAt); err != nil {
		t.Fatalf("restore current source observation after capacity fixture: %v", err)
	}
	revisionsBefore, err := sourceInputMaterializerRevisionCount(ctx, pool, fixture.SourceAssetID)
	if err != nil {
		t.Fatal(err)
	}
	usedObjectsBefore, usedBytesBefore := sourceInputMaterializerUsage(t, ctx, pool, backendKey)
	tracked := &sourceInputMaterializerReader{reader: bytes.NewReader(jpegBytes)}
	if _, err := materializer.Cache(ctx, secondJob.CurrentLease(), secondRequest, tracked); !errors.Is(err, ErrSourceInputCapacity) {
		t.Fatalf("Cache(at full space) error = %v, want ErrSourceInputCapacity", err)
	}
	if tracked.readCalls != 0 || tracked.closeCalls != 1 {
		t.Fatalf("rejected source body read/close calls = %d/%d, want 0/1", tracked.readCalls, tracked.closeCalls)
	}
	usedObjectsAfter, usedBytesAfter := sourceInputMaterializerUsage(t, ctx, pool, backendKey)
	revisionsAfter, err := sourceInputMaterializerRevisionCount(ctx, pool, fixture.SourceAssetID)
	if err != nil {
		t.Fatal(err)
	}
	var secondState string
	var secondRevisionNull, secondHeadExists bool
	if err := pool.QueryRow(ctx, `
		SELECT materialization.state, materialization.revision_id IS NULL,
			EXISTS (SELECT 1 FROM carlina.source_revision_inputs AS input
				WHERE input.materialization_id=materialization.materialization_id)
		FROM carlina.source_materializations AS materialization
		WHERE materialization.materialization_id=$1::uuid`, secondMaterializationID).Scan(
		&secondState, &secondRevisionNull, &secondHeadExists,
	); err != nil {
		t.Fatal(err)
	}
	if usedObjectsAfter != usedObjectsBefore || usedBytesAfter != usedBytesBefore ||
		revisionsAfter != revisionsBefore || secondState != "requested" || !secondRevisionNull || secondHeadExists {
		t.Fatalf("capacity rejection effects: usage=%d/%d -> %d/%d revisions=%d -> %d materialization=%q revision_null=%t head=%t",
			usedObjectsBefore, usedBytesBefore, usedObjectsAfter, usedBytesAfter,
			revisionsBefore, revisionsAfter, secondState, secondRevisionNull, secondHeadExists)
	}
	if secondPublication.Calls() != 0 {
		t.Fatalf("capacity-rejected request invoked source publication %d times, want 0", secondPublication.Calls())
	}

	inspectionJob, err := claimCatalogJobByID(ctx, pool, jobRepository, result.InspectionJobID,
		"media", "media.inspect", "source-input-materializer-inspect-"+suffix, time.Minute)
	if err != nil {
		t.Fatalf("claim initial source inspection: %v", err)
	}
	inspectionTarget, err := repository.LoadInspectionTarget(ctx, inspectionJob.CurrentLease(), result.RevisionID)
	if err != nil {
		t.Fatalf("LoadInspectionTarget(source witness): %v", err)
	}
	acquired, err := repository.AcquireRevisionSourceInput(ctx, inspectionJob.CurrentLease(), result.RevisionID)
	if err != nil || acquired.Hold == nil || acquired.ObjectKey != inputObjectKey {
		t.Fatalf("AcquireRevisionSourceInput() = %+v, %v", acquired, err)
	}
	inputObject, err := store.Open(ctx, acquired.ObjectKey, 0, -1)
	if err != nil {
		t.Fatalf("open held source input: %v", err)
	}
	readback, readErr := io.ReadAll(inputObject.Reader)
	closeErr := inputObject.Reader.Close()
	if readErr != nil || closeErr != nil || !bytes.Equal(readback, jpegBytes) {
		t.Fatalf("held source input readback differs: read=%v close=%v equal=%t", readErr, closeErr, bytes.Equal(readback, jpegBytes))
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(readback))
	if err != nil {
		t.Fatalf("decode generated inspection JPEG: %v", err)
	}
	completed, err := repository.CompleteInspection(ctx, inspectionJob.CurrentLease(), inspectionTarget, media.Inspection{
		Version: media.InspectionVersion, SourceWidth: config.Width, SourceHeight: config.Height,
		Width: config.Width, Height: config.Height, Orientation: 1,
	})
	if err != nil || completed.State != jobs.StateSucceeded {
		t.Fatalf("CompleteInspection(source witness) = %+v, %v", completed, err)
	}
	if err := repository.ReleaseSourceInput(ctx, *acquired.Hold); err != nil {
		t.Fatalf("release inspection source-input hold: %v", err)
	}

	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_input_reservations
		SET last_used_at=clock_timestamp()-interval '31 seconds'
		WHERE input_id=$1::uuid`, inputID); err != nil {
		t.Fatal(err)
	}
	unknownPath := filepath.Join(storeRoot, filepath.FromSlash(filepath.Dir(inputObjectKey)), "unowned-test-file")
	unknownBytes := []byte("exactly owned test fixture entry")
	if err := os.WriteFile(unknownPath, unknownBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if reclaimed, err := materializer.Reclaim(ctx); reclaimed != 0 || err == nil {
		t.Fatalf("Reclaim(with unknown reservation-directory entry) = %d, %v; want 0 and an error", reclaimed, err)
	}
	if _, err := store.Stat(ctx, inputObjectKey); !errors.Is(err, storage.ErrObjectNotFound) {
		t.Fatalf("failed reclamation retained exact source-input bytes: stat error = %v", err)
	}
	if actual, err := os.ReadFile(unknownPath); err != nil || !bytes.Equal(actual, unknownBytes) {
		t.Fatalf("reclamation altered unknown directory entry: read=%v exact=%t", err, bytes.Equal(actual, unknownBytes))
	}
	chargedObjects, chargedBytes := sourceInputMaterializerUsage(t, ctx, pool, backendKey)
	var reclaiming int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_input_reservations AS reservation
		JOIN carlina.stores AS store ON store.store_id=reservation.store_id
		WHERE store.backend_key=$1 AND reservation.state='reclaiming'`, backendKey).Scan(&reclaiming); err != nil {
		t.Fatal(err)
	}
	if chargedObjects != 1 || chargedBytes != int64(len(jpegBytes)) || reclaiming != 1 {
		t.Fatalf("failed physical deletion released capacity: objects=%d bytes=%d reclaiming=%d", chargedObjects, chargedBytes, reclaiming)
	}
	assertSourceInputMaterializerSentinel(t, ctx, store, managedObjectKey, managedSentinel)
	assertSourceInputMaterializerSentinel(t, ctx, store, derivativeObjectKey, derivativeSentinel)

	if err := os.Remove(unknownPath); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_input_reservations
		SET reclaim_expires_at=clock_timestamp()-interval '1 second'
		WHERE input_id=$1::uuid AND state='reclaiming'`, inputID); err != nil {
		t.Fatal(err)
	}
	if reclaimed, err := materializer.Reclaim(ctx); err != nil || reclaimed != 1 {
		t.Fatalf("Reclaim(retry exact input) = %d, %v; want 1, nil", reclaimed, err)
	}
	if _, err := store.Stat(ctx, inputObjectKey); !errors.Is(err, storage.ErrObjectNotFound) {
		t.Fatalf("reclaimed source input remains physically present: %v", err)
	}
	if _, err := store.Stat(ctx, witnessKey); !errors.Is(err, storage.ErrObjectNotFound) {
		t.Fatalf("reclamation created/deleted a physical logical witness object: %v", err)
	}
	if objects, used := sourceInputMaterializerUsage(t, ctx, pool, backendKey); objects != 0 || used != 0 {
		t.Fatalf("reclaimed reservation remains charged: objects=%d bytes=%d", objects, used)
	}
	var headInput sql.NullString
	var revisionState, blobPurpose, blobObjectKey, revisionDigest string
	var revisionBytes int64
	if err := pool.QueryRow(ctx, `
		SELECT input.input_id::text, revision.state, blob.purpose, blob.object_key,
			revision.sha256, revision.byte_length
		FROM carlina.source_revision_inputs AS input
		JOIN carlina.asset_revisions AS revision ON revision.revision_id=input.revision_id
		JOIN carlina.blobs AS blob ON blob.blob_id=revision.blob_id
		WHERE input.revision_id=$1::uuid`, result.RevisionID).Scan(
		&headInput, &revisionState, &blobPurpose, &blobObjectKey, &revisionDigest, &revisionBytes,
	); err != nil {
		t.Fatal(err)
	}
	if headInput.Valid || revisionState != "ready" || blobPurpose != "source" ||
		blobObjectKey != witnessKey || revisionDigest != result.SHA256 || revisionBytes != int64(len(jpegBytes)) {
		t.Fatalf("physical-input reclaim changed immutable source facts: head=%+v revision=%q purpose=%q key=%q sha=%q bytes=%d",
			headInput, revisionState, blobPurpose, blobObjectKey, revisionDigest, revisionBytes)
	}
	assertSourceInputMaterializerSentinel(t, ctx, store, managedObjectKey, managedSentinel)
	assertSourceInputMaterializerSentinel(t, ctx, store, derivativeObjectKey, derivativeSentinel)

	browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store})
	if err != nil {
		t.Fatal(err)
	}
	authorization, allowed, err := browser.AuthorizeSourceOriginal(ctx, fixture.UserID,
		fixture.SourceAssetID, result.RevisionID, ByteRange{})
	if err != nil || !allowed || authorization.RevisionID != result.RevisionID ||
		authorization.SourceID != fixture.SourceGrantID || authorization.ObjectID != fixture.SourceObjectID ||
		authorization.ETag != request.ETag || authorization.Delivery.SHA256 != result.SHA256 ||
		authorization.Delivery.Bytes != int64(len(jpegBytes)) || authorization.Delivery.MediaType != "image/jpeg" {
		t.Fatalf("AuthorizeSourceOriginal(after input reclaim) = %+v, allowed=%t, err=%v", authorization, allowed, err)
	}
	optionsBeforeExclusion, err := browser.DownloadOptions(ctx, fixture.UserID, fixture.SourceAssetID)
	if err != nil || optionsBeforeExclusion.AssetID != fixture.SourceAssetID ||
		optionsBeforeExclusion.RevisionID != result.RevisionID || optionsBeforeExclusion.Filename != request.Filename ||
		optionsBeforeExclusion.MediaType != "image/jpeg" || optionsBeforeExclusion.Bytes != int64(len(jpegBytes)) ||
		!optionsBeforeExclusion.RangeSupported {
		t.Fatalf("DownloadOptions(after input reclaim) = %+v, %v", optionsBeforeExclusion, err)
	}

	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_selection_decisions
		SET action='exclude'
		WHERE source_object_id=$1::uuid
		  AND policy_id=(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=$2::uuid)`,
		fixture.SourceObjectID, fixture.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := browser.AuthorizeSourceOriginal(ctx, fixture.UserID, fixture.SourceAssetID, result.RevisionID, ByteRange{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("AuthorizeSourceOriginal(excluded object after reclaim) error = %v, want ErrNotFound", err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_selection_decisions
		SET action='include'
		WHERE source_object_id=$1::uuid
		  AND policy_id=(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=$2::uuid)`,
		fixture.SourceObjectID, fixture.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_grants
		SET state='revoked', revoked_at=clock_timestamp()
		WHERE source_grant_id=$1::uuid`, fixture.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := browser.AuthorizeSourceOriginal(ctx, fixture.UserID, fixture.SourceAssetID, result.RevisionID, ByteRange{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("AuthorizeSourceOriginal(revoked grant after reclaim) error = %v, want ErrNotFound", err)
	}
}

func TestSourceInputMaterializerReacquireRejectsChangedBytesPostgreSQL(t *testing.T) {
	for _, test := range []struct {
		name string
		body func([]byte) []byte
	}{
		{
			name: "overlong body",
			body: func(content []byte) []byte { return append(append([]byte(nil), content...), 0) },
		},
		{
			name: "same length wrong SHA-256",
			body: func(content []byte) []byte {
				wrong := append([]byte(nil), content...)
				wrong[len(wrong)-1] ^= 1
				return wrong
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, pool := openSourceInputMaterializerDatabase(t)
			suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
			backendKey := "catalog.source-input-reacquire." + suffix
			fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, backendKey)
			storeRoot := filepath.Join(t.TempDir(), "derivatives")
			store, err := storage.NewLocalStore(backendKey, storeRoot)
			if err != nil {
				t.Fatal(err)
			}
			jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			repository, err := NewWithJobs(pool, jobRepository)
			if err != nil {
				t.Fatal(err)
			}
			jpegBytes := sourceInputMaterializerJPEG(t)
			if err := testsupport.SaveImportLimits(ctx, pool, int64(len(jpegBytes)), int64(len(jpegBytes)*2)); err != nil {
				t.Fatal(err)
			}
			materializer, err := NewSourceInputMaterializer(repository, store)
			if err != nil {
				t.Fatal(err)
			}
			request, materializationJob, materializationID := enqueueSourceInputMaterializerRequest(
				t, ctx, pool, jobRepository, fixture, backendKey, suffix, "reacquire-base", int64(len(jpegBytes)),
				&sourceCachePublicationTestDouble{},
			)
			published, err := materializer.Cache(ctx, materializationJob.CurrentLease(), request,
				io.NopCloser(bytes.NewReader(jpegBytes)))
			if err != nil {
				t.Fatalf("Cache(reacquire base) = %+v, %v", published, err)
			}
			var policyID, policyDigest string
			var policyGeneration int64
			if err := pool.QueryRow(ctx, `
				SELECT selection_policy_id::text, selection_generation, selection_digest
				FROM carlina.source_materializations WHERE materialization_id=$1::uuid`, materializationID).Scan(
				&policyID, &policyGeneration, &policyDigest,
			); err != nil {
				t.Fatal(err)
			}
			revisionRequest := SourceInputRequest{
				SourceCacheRequest: request, RevisionID: published.RevisionID,
				SHA256: published.SHA256, SelectionPolicyID: policyID,
				SelectionGeneration: policyGeneration, SelectionDigest: policyDigest,
			}
			producer, err := enqueueSourceInputMaterializerJob(t, ctx, pool, jobRepository,
				"reacquire-"+suffix, "source.input", "source-input-reacquire-"+suffix)
			if err != nil {
				t.Fatal(err)
			}
			revisionCountBefore, err := sourceInputMaterializerRevisionCount(ctx, pool, fixture.SourceAssetID)
			if err != nil {
				t.Fatal(err)
			}
			inputIDBefore, acquisitionJobBefore, generationBefore := sourceInputMaterializerHead(t, ctx, pool, published.RevisionID)
			reader := &sourceInputMaterializerReader{reader: bytes.NewReader(test.body(jpegBytes))}
			if err := materializer.Reacquire(ctx, producer.CurrentLease(), revisionRequest, reader); !errors.Is(err, ErrSourceVersionChanged) {
				t.Fatalf("Reacquire(%s) error = %v, want ErrSourceVersionChanged", test.name, err)
			}
			if reader.readCalls == 0 || reader.closeCalls != 1 {
				t.Fatalf("changed source body read/close calls = %d/%d, want reads and one close", reader.readCalls, reader.closeCalls)
			}
			revisionCountAfter, err := sourceInputMaterializerRevisionCount(ctx, pool, fixture.SourceAssetID)
			if err != nil {
				t.Fatal(err)
			}
			inputIDAfter, acquisitionJobAfter, generationAfter := sourceInputMaterializerHead(t, ctx, pool, published.RevisionID)
			if revisionCountAfter != revisionCountBefore || inputIDAfter != inputIDBefore ||
				acquisitionJobAfter != acquisitionJobBefore || generationAfter != generationBefore {
				t.Fatalf("failed reacquisition changed revision/head: revisions %d -> %d, input %q -> %q, job %q -> %q, generation %d -> %d",
					revisionCountBefore, revisionCountAfter, inputIDBefore, inputIDAfter,
					acquisitionJobBefore, acquisitionJobAfter, generationBefore, generationAfter)
			}
			var materializationState, materializationRevision string
			if err := pool.QueryRow(ctx, `
				SELECT state, revision_id::text FROM carlina.source_materializations
				WHERE materialization_id=$1::uuid`, materializationID).Scan(
				&materializationState, &materializationRevision,
			); err != nil {
				t.Fatal(err)
			}
			if materializationState != "cached" || materializationRevision != published.RevisionID {
				t.Fatalf("failed reacquisition changed initial publication: state=%q revision=%q", materializationState, materializationRevision)
			}

			if _, err := jobRepository.Complete(ctx, producer.CurrentLease(), jobs.Completion{}); err != nil {
				t.Fatalf("complete mismatched reacquisition producer fixture: %v", err)
			}
			if reclaimed, err := materializer.Reclaim(ctx); err != nil || reclaimed != 1 {
				t.Fatalf("reclaim mismatched reacquisition reservation = %d, %v; want 1, nil", reclaimed, err)
			}
			if objects, used := sourceInputMaterializerUsage(t, ctx, pool, backendKey); objects != 1 || used != int64(len(jpegBytes)) {
				t.Fatalf("reacquire mismatch cleanup left incorrect quota: objects=%d bytes=%d", objects, used)
			}
		})
	}
}

func openSourceInputMaterializerDatabase(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 12, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("open isolated source-input integration database: %v", err)
	}
	t.Cleanup(pool.Close)
	return ctx, pool
}

func enqueueSourceInputMaterializerRequest(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	jobRepository *jobs.Repository, fixture catalogSourceVisibilityFixture, backendKey, suffix, label string,
	byteCount int64, publication SourceCachePublication,
) (SourceCacheRequest, jobs.Job, string) {
	t.Helper()
	etag := fmt.Sprintf(`"source-input-%s-%s"`, label, suffix)
	modifiedAt := time.Date(2024, time.June, 12, 14, 25, 36, 0, time.UTC)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_objects
		SET etag=$2, content_length=$3, media_type='image/jpeg', modified_at=$4
		WHERE source_object_id=$1::uuid`, fixture.SourceObjectID, etag, byteCount, modifiedAt); err != nil {
		t.Fatalf("pin source object for materializer fixture: %v", err)
	}
	var materializationID string
	if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&materializationID); err != nil {
		t.Fatal(err)
	}
	idempotencyKey := "source-input-materializer:" + label + ":" + suffix
	payload, err := json.Marshal(map[string]string{"materialization_id": materializationID})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := jobRepository.Enqueue(ctx, jobs.EnqueueRequest{
		Queue: "source", Kind: "source.materialize", Payload: payload,
		Priority: 20, IdempotencyKey: idempotencyKey, MaxAttempts: 2,
	})
	if err != nil {
		t.Fatalf("enqueue source materializer fixture: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.source_materializations (
			materialization_id, source_object_id, asset_id, library_id, requested_by,
			materialization_job_id, source_etag, source_byte_length, source_media_type,
			source_name, source_modified_at, source_binding_id, selection_policy_id,
			selection_generation, selection_digest
		)
		SELECT $1::uuid, object.source_object_id, $2::uuid, $3::uuid, $4::uuid,
			$5::uuid, object.etag, object.content_length, object.media_type,
			object.name, object.modified_at, binding.source_binding_id,
			binding.active_policy_id, binding.selection_generation, policy.definition_digest
		FROM carlina.source_objects AS object
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id=object.source_binding_id
		 AND binding.library_id=object.library_id
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id=binding.active_policy_id
		 AND policy.source_binding_id=binding.source_binding_id
		WHERE object.source_object_id=$6::uuid`,
		materializationID, fixture.SourceAssetID, fixture.LibraryID, fixture.SourceOwnerID,
		queued.Job.ID, fixture.SourceObjectID); err != nil {
		t.Fatalf("insert requested source materialization fixture: %v", err)
	}
	claimed, err := claimCatalogJobByID(ctx, pool, jobRepository, queued.Job.ID,
		"source", "source.materialize", "source-input-materializer-worker-"+label+"-"+suffix, time.Minute)
	if err != nil {
		t.Fatalf("claim requested source materialization %q: %v", queued.Job.ID, err)
	}
	var request SourceCacheRequest
	var sourceModifiedAt sql.NullTime
	if err := pool.QueryRow(ctx, `
		SELECT materialization.materialization_id::text, materialization.source_object_id::text,
			materialization.asset_id::text, materialization.library_id::text, store.backend_key,
			materialization.source_etag, materialization.source_byte_length,
			materialization.source_media_type, materialization.source_name,
			materialization.source_modified_at
		FROM carlina.source_materializations AS materialization
		JOIN carlina.libraries AS library ON library.library_id=materialization.library_id
		JOIN carlina.stores AS store ON store.store_id=library.derivative_store_id
		WHERE materialization.materialization_id=$1::uuid`, materializationID).Scan(
		&request.MaterializationID, &request.SourceObjectID, &request.AssetID,
		&request.LibraryID, &request.BackendKey, &request.ETag, &request.Bytes,
		&request.MediaType, &request.Filename, &sourceModifiedAt,
	); err != nil {
		t.Fatalf("read exact pinned source materialization request: %v", err)
	}
	if request.BackendKey != backendKey || request.Bytes != byteCount || !sourceModifiedAt.Valid ||
		!sourceModifiedAt.Time.Equal(modifiedAt) {
		t.Fatalf("source request differs from pinned fixture: %+v mtime=%+v", request, sourceModifiedAt)
	}
	request.SourceModifiedAt = &sourceModifiedAt.Time
	request.Publication = publication
	return request, claimed, materializationID
}

func enqueueSourceInputMaterializerJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, jobRepository *jobs.Repository,
	suffix, kind, worker string,
) (jobs.Job, error) {
	t.Helper()
	idempotencyKey := "source-input-materializer-job:" + suffix
	queued, err := jobRepository.Enqueue(ctx, jobs.EnqueueRequest{
		Queue: "source", Kind: kind, Payload: []byte(`{"test":true}`),
		IdempotencyKey: idempotencyKey, MaxAttempts: 2,
	})
	if err != nil {
		return jobs.Job{}, err
	}
	claimed, err := claimCatalogJobByID(ctx, pool, jobRepository, queued.Job.ID,
		"source", kind, worker, time.Minute)
	if err != nil {
		return jobs.Job{}, err
	}
	return claimed, nil
}

func sourceInputMaterializerJPEG(t *testing.T) []byte {
	t.Helper()
	imageData := image.NewRGBA(image.Rect(0, 0, 2, 2))
	imageData.Set(0, 0, color.RGBA{R: 230, G: 40, B: 20, A: 255})
	imageData.Set(1, 0, color.RGBA{R: 20, G: 220, B: 50, A: 255})
	imageData.Set(0, 1, color.RGBA{R: 30, G: 60, B: 230, A: 255})
	imageData.Set(1, 1, color.RGBA{R: 180, G: 170, B: 40, A: 255})
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, imageData, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

func assertSourceInputMaterializerPublication(t *testing.T, ctx context.Context,
	pool *pgxpool.Pool, store *storage.LocalStore, request SourceCacheRequest,
	materializationJob jobs.Job, materializationID string, result SourceCacheResult,
	wantBytes []byte, witnessKey string,
) (string, string) {
	t.Helper()
	wantDigestBytes := sha256.Sum256(wantBytes)
	wantDigest := hex.EncodeToString(wantDigestBytes[:])
	if result.SHA256 != wantDigest || result.Bytes != int64(len(wantBytes)) || result.ObjectKey != witnessKey ||
		result.MaterializationID != materializationID || result.SourceObjectID != request.SourceObjectID ||
		result.AssetID != request.AssetID || result.LibraryID != request.LibraryID {
		t.Fatalf("initial source materialization result = %+v", result)
	}
	var inputID, inputObjectKey, inputState, inputDigest string
	var acquisitionJobID, sourceJobState, materializationState, revisionState string
	var headGeneration int64
	var headInputID sql.NullString
	var blobPurpose, blobObjectKey, blobDigest string
	var blobBytes, revisionBytes, reservedBytes int64
	var blobMediaType string
	if err := pool.QueryRow(ctx, `
		SELECT input.input_id::text, reservation.object_key, reservation.state, reservation.sha256,
			input.acquisition_job_id::text, input.acquisition_generation, input.input_id::text,
			reservation.reserved_bytes, materialization.state, source_job.state,
			revision.state, blob.purpose, blob.object_key, blob.sha256, blob.byte_length,
			blob.media_type, revision.byte_length
		FROM carlina.source_revision_inputs AS input
		JOIN carlina.source_input_reservations AS reservation ON reservation.input_id=input.input_id
		JOIN carlina.source_materializations AS materialization
		  ON materialization.materialization_id=input.materialization_id
		JOIN carlina.jobs AS source_job ON source_job.job_id=materialization.materialization_job_id
		JOIN carlina.asset_revisions AS revision ON revision.revision_id=input.revision_id
		JOIN carlina.blobs AS blob ON blob.blob_id=revision.blob_id
		WHERE input.revision_id=$1::uuid AND input.materialization_id=$2::uuid`,
		result.RevisionID, materializationID).Scan(
		&inputID, &inputObjectKey, &inputState, &inputDigest, &acquisitionJobID,
		&headGeneration, &headInputID, &reservedBytes, &materializationState, &sourceJobState,
		&revisionState, &blobPurpose, &blobObjectKey, &blobDigest, &blobBytes,
		&blobMediaType, &revisionBytes,
	); err != nil {
		t.Fatalf("read published logical source and input head: %v", err)
	}
	expectedInputKey, err := storage.SourceInputObjectKey(inputID)
	if err != nil {
		t.Fatal(err)
	}
	if inputObjectKey != expectedInputKey || inputState != string(SourceInputReady) || inputDigest != wantDigest ||
		acquisitionJobID != materializationJob.ID || headGeneration != 1 || !headInputID.Valid || headInputID.String != inputID ||
		reservedBytes != int64(len(wantBytes)) || materializationState != "cached" || sourceJobState != string(jobs.StateSucceeded) ||
		revisionState != "pending_metadata" || blobPurpose != "source" || blobObjectKey != witnessKey ||
		blobDigest != wantDigest || blobBytes != int64(len(wantBytes)) || revisionBytes != int64(len(wantBytes)) ||
		blobMediaType != "image/jpeg" {
		t.Fatalf("published source input mismatch: input=%q/%q/%q/%q head=%q/%d/%+v budget=%d sm=%q job=%q revision=%q blob=%q/%q/%q/%d/%q",
			inputID, inputObjectKey, inputState, inputDigest, acquisitionJobID, headGeneration, headInputID,
			reservedBytes, materializationState, sourceJobState, revisionState,
			blobPurpose, blobObjectKey, blobDigest, blobBytes, blobMediaType)
	}
	read, err := store.Open(ctx, inputObjectKey, 0, -1)
	if err != nil {
		t.Fatalf("open exact reservation-owned original: %v", err)
	}
	actual, readErr := io.ReadAll(read.Reader)
	closeErr := read.Reader.Close()
	if readErr != nil || closeErr != nil || !bytes.Equal(actual, wantBytes) {
		t.Fatalf("reservation-owned original differs: read=%v close=%v exact=%t", readErr, closeErr, bytes.Equal(actual, wantBytes))
	}
	return inputID, inputObjectKey
}

func sourceInputMaterializerUsage(t *testing.T, ctx context.Context, pool *pgxpool.Pool, backendKey string) (int, int64) {
	t.Helper()
	var objects int
	var bytesUsed int64
	if err := pool.QueryRow(ctx, `
		SELECT count(*)::integer, COALESCE(sum(reservation.reserved_bytes), 0)::bigint
		FROM carlina.source_input_reservations AS reservation
	JOIN carlina.stores AS store ON store.store_id=reservation.store_id
		WHERE store.backend_key=$1`, backendKey).Scan(&objects, &bytesUsed); err != nil {
		t.Fatal(err)
	}
	return objects, bytesUsed
}

func sourceInputMaterializerRevisionCount(ctx context.Context, pool *pgxpool.Pool, assetID string) (int, error) {
	var count int
	err := pool.QueryRow(ctx, `
		SELECT count(*)::integer FROM carlina.asset_revisions WHERE asset_id=$1::uuid`, assetID).Scan(&count)
	return count, err
}

func sourceInputMaterializerHead(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	revisionID string,
) (string, string, int64) {
	t.Helper()
	var inputID, jobID string
	var generation int64
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(input_id::text, ''), acquisition_job_id::text, acquisition_generation
		FROM carlina.source_revision_inputs WHERE revision_id=$1::uuid`, revisionID).Scan(
		&inputID, &jobID, &generation,
	); err != nil {
		t.Fatal(err)
	}
	return inputID, jobID, generation
}

func sourceInputMaterializerSentinelKeys(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	fixture catalogSourceVisibilityFixture,
) (string, string) {
	t.Helper()
	var managedKey, derivativeKey string
	if err := pool.QueryRow(ctx, `
		SELECT blob.object_key FROM carlina.asset_revisions AS revision
		JOIN carlina.blobs AS blob ON blob.blob_id=revision.blob_id
		WHERE revision.revision_id=$1::uuid`, fixture.ManagedRevisionID).Scan(&managedKey); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT blob.object_key FROM carlina.derivatives AS derivative
		JOIN carlina.blobs AS blob ON blob.blob_id=derivative.blob_id
		WHERE derivative.derivative_id=$1::uuid`, fixture.SourceDerivativeID).Scan(&derivativeKey); err != nil {
		t.Fatal(err)
	}
	return managedKey, derivativeKey
}

func writeSourceInputMaterializerSentinel(t *testing.T, ctx context.Context,
	store *storage.LocalStore, objectKey string, content []byte,
) {
	t.Helper()
	staged, err := store.Stage(ctx, bytes.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatalf("stage protected storage sentinel: %v", err)
	}
	if _, err := store.Commit(ctx, staged, objectKey); err != nil {
		t.Fatalf("commit protected storage sentinel: %v", err)
	}
}

func assertSourceInputMaterializerSentinel(t *testing.T, ctx context.Context,
	store *storage.LocalStore, objectKey string, want []byte,
) {
	t.Helper()
	object, err := store.Open(ctx, objectKey, 0, -1)
	if err != nil {
		t.Fatalf("open protected storage sentinel %q: %v", objectKey, err)
	}
	actual, readErr := io.ReadAll(object.Reader)
	closeErr := object.Reader.Close()
	if readErr != nil || closeErr != nil || !bytes.Equal(actual, want) {
		t.Fatalf("protected storage sentinel %q changed: read=%v close=%v exact=%t", objectKey, readErr, closeErr, bytes.Equal(actual, want))
	}
}

type sourceInputMaterializerReader struct {
	reader     *bytes.Reader
	readCalls  int
	closeCalls int
}

func (reader *sourceInputMaterializerReader) Read(target []byte) (int, error) {
	reader.readCalls++
	return reader.reader.Read(target)
}

func (reader *sourceInputMaterializerReader) Close() error {
	reader.closeCalls++
	return nil
}
