//go:build integration

package workers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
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

// Embedding only ObjectStore deliberately hides the concrete store's optional
// CommitPair method, exercising the ordinary-store compatibility path.
type operationSingleCountingStore struct {
	storage.ObjectStore
	singles atomic.Int64
}

func (store *operationSingleCountingStore) Commit(ctx context.Context, stage storage.StagedObject, key string) (storage.ObjectInfo, error) {
	store.singles.Add(1)
	return store.ObjectStore.Commit(ctx, stage, key)
}

type operationPairCountingStore struct {
	*operationSingleCountingStore
	local *storage.LocalStore
	pairs atomic.Int64
}

func (store *operationPairCountingStore) CommitPair(ctx context.Context, stages [2]storage.StagedObject, keys [2]string) ([2]storage.ObjectInfo, error) {
	store.pairs.Add(1)
	return store.local.CommitPair(ctx, stages, keys)
}

type operationPairTransformer struct {
	fixedDerivativeTransformer
	before func(int, media.DerivativeBatchTarget) error
}

func (transformer operationPairTransformer) BeginBatch(ctx context.Context, source media.DerivativeSource, targets []media.DerivativeBatchTarget) (media.DerivativeBatch, error) {
	batch, err := transformer.fixedDerivativeTransformer.BeginBatch(ctx, source, targets)
	if err != nil {
		return nil, err
	}
	return &operationPairBatch{DerivativeBatch: batch, before: transformer.before}, nil
}

type operationPairBatch struct {
	media.DerivativeBatch
	before func(int, media.DerivativeBatchTarget) error
	index  int
}

func (batch *operationPairBatch) Transform(ctx context.Context, target media.DerivativeBatchTarget) (media.DerivativeOutput, error) {
	index := batch.index
	batch.index++
	if err := batch.before(index, target); err != nil {
		return media.DerivativeOutput{}, err
	}
	return batch.DerivativeBatch.Transform(ctx, target)
}

type operationPairFixture struct {
	libraryID      string
	revisionID     string
	operationID    string
	jobID          string
	members        [3]string
	originalKey    string
	originalBytes  []byte
	original       *storage.LocalStore
	derivative     *storage.LocalStore
	derivativeRoot string
}

// This is SQL-only runtime/inspection metadata qualification. All original and
// output bytes still travel through real LocalStore and catalog publication.
func TestMediaWorkerDerivativeOperationPairPostgreSQL(t *testing.T) {
	dsn := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, dsn, database.PoolSettings{MaxConnections: 16, MinConnections: 0, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	queue, err := jobs.New(pool, jobs.Options{LeaseDuration: 16 * time.Minute, RetryBase: time.Millisecond, RetryMax: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := catalog.NewWithJobs(pool, queue)
	if err != nil {
		t.Fatal(err)
	}
	runtimeRepository, err := mediaruntime.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"success", "unsupported_pair", "last_transform_fails", "cancel_during_last_transform", "runtime_changes_during_last_transform"} {
		t.Run(kind, func(t *testing.T) {
			suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
			if _, err := testsupport.EnsureSchema54Runtime(ctx, pool, "pair-worker-"+suffix); err != nil {
				t.Fatal(err)
			}
			var actor mediaruntime.Actor
			var replacementProfile mediaruntime.Profile
			var replacementValidation mediaruntime.Validation
			if kind == "runtime_changes_during_last_transform" {
				actor = mediaRuntimeWorkerAcceptanceActor(t, ctx, pool)
				_, replacementProfile, replacementValidation = stageMediaRuntimeWorkerSnapshots(t, ctx, runtimeRepository, actor)
			}
			snapshot, err := runtimeRepository.ResolveActive(ctx)
			if err != nil {
				t.Fatal(err)
			}
			sentinel := enqueueMediaSentinel(t, ctx, pool, queue, "pair-"+suffix)
			fixture := newOperationPairFixture(t, ctx, pool, repository, queue, runtimeRepository, snapshot, suffix)
			cleanupOperationPairJob(t, queue, fixture.jobID)
			assertOperationPairOriginal(t, ctx, fixture)
			single := &operationSingleCountingStore{ObjectStore: fixture.derivative}
			pair := &operationPairCountingStore{operationSingleCountingStore: single, local: fixture.derivative}
			var destination storage.ObjectStore = pair
			if kind == "unsupported_pair" {
				destination = single
				if _, ok := destination.(storage.PairCommitter); ok {
					t.Fatal("unsupported wrapper exposes optional pair capability")
				}
			}
			var callbackErr error
			transforms := 0
			transformer := operationPairTransformer{fixedDerivativeTransformer: fixedDerivativeTransformer{sourceFormat: imageformat.FormatJPEG}}
			transformer.before = func(index int, target media.DerivativeBatchTarget) error {
				transforms++
				check := func() error {
					if index < 0 || index >= 3 || target.Recipe.Key != []string{"dense", "catalogue", "micro"}[index] || target.Format.Key != "jpeg" {
						return fmt.Errorf("unexpected ordered target")
					}
					job, err := queue.Get(ctx, fixture.jobID)
					if err != nil {
						return err
					}
					if job.State != jobs.StateRunning || job.CancelRequestedAt != nil {
						return fmt.Errorf("target transform not inside uncancelled running lease")
					}
					var progress struct {
						Completed int `json:"completed"`
						Total     int `json:"total"`
					}
					if err := json.Unmarshal(job.Progress, &progress); err != nil {
						return err
					}
					expectedCompleted := 0
					if index > 0 {
						expectedCompleted = 1
					}
					if kind == "unsupported_pair" && index == 2 {
						expectedCompleted = 2
					}
					if progress.Completed != expectedCompleted || progress.Total != 3 {
						return fmt.Errorf("pre-transform heartbeat progress differs")
					}
					if index == 0 {
						return operationPairStageCount(fixture.derivativeRoot, 0)
					}
					if err := operationPairPublished(ctx, pool, fixture.operationID, 0, true); err != nil {
						return err
					}
					if err := operationPairRead(ctx, fixture.derivative, fixture.libraryID, "dense"); err != nil {
						return err
					}
					if index == 1 {
						return operationPairStageCount(fixture.derivativeRoot, 0)
					}
					wantSecond := kind == "unsupported_pair"
					if err := operationPairPublished(ctx, pool, fixture.operationID, 1, wantSecond); err != nil {
						return err
					}
					wantStages := 1
					if wantSecond {
						wantStages = 0
					}
					if err := operationPairStageCount(fixture.derivativeRoot, wantStages); err != nil {
						return err
					}
					switch kind {
					case "cancel_during_last_transform":
						requested, err := queue.RequestCancellation(ctx, fixture.jobID)
						if err != nil {
							return err
						}
						if requested.State != jobs.StateRunning || requested.CancelRequestedAt == nil {
							return fmt.Errorf("real running cancellation was not recorded")
						}
					case "runtime_changes_during_last_transform":
						status, err := runtimeRepository.Status(ctx)
						if err != nil {
							return err
						}
						_, err = runtimeRepository.Activate(ctx, actor, mediaruntime.ActivateInput{ExpectedGeneration: status.ActivationGeneration, ProfileID: replacementProfile.ProfileID, ValidationID: replacementValidation.ValidationID, Reason: "pair-worker-publication-interleave"})
						if err != nil {
							return err
						}
					}
					return nil
				}
				if err := check(); err != nil {
					callbackErr = err
					return err
				}
				if kind == "last_transform_fails" && index == 2 {
					return &media.DerivativeError{Code: "media.pair_fixture_transform", Message: "synthetic final transform failure", Retryable: false}
				}
				return nil
			}
			worker, err := NewMedia(repository, queue, []storage.ObjectStore{fixture.original, destination}, fixedInspector{}, MediaOptions{WorkerID: "pair-operation-" + suffix, JobTimeout: 15 * time.Minute, MaximumConcurrentJobs: 1, DerivativeTransformer: transformer, DerivativeBatchTransformer: transformer, RuntimeSnapshot: snapshot, RuntimeCheck: runtimeRepository.CheckActiveInTransaction})
			if err != nil {
				t.Fatal(err)
			}
			prioritizeFixtureMediaJob(t, ctx, pool, fixture.jobID)
			summary, err := worker.RunOnce(ctx, 1)
			if callbackErr != nil {
				t.Fatalf("transform boundary assertion: %v", callbackErr)
			}
			if err != nil {
				t.Fatal(err)
			}
			if summary.Claimed != 1 || transforms != 3 {
				t.Fatalf("worker did not execute exact operation: summary=%+v transforms=%d", summary, transforms)
			}
			job, err := queue.Get(ctx, fixture.jobID)
			if err != nil {
				t.Fatal(err)
			}
			wantPublications := 3
			wantSingles := int64(1)
			wantPairs := int64(1)
			switch kind {
			case "success":
				if job.State != jobs.StateSucceeded || summary.Succeeded != 1 {
					t.Fatalf("success job=%s summary=%+v", job.State, summary)
				}
			case "unsupported_pair":
				wantSingles = 3
				wantPairs = 0
				if job.State != jobs.StateSucceeded || summary.Succeeded != 1 {
					t.Fatalf("fallback job=%s summary=%+v", job.State, summary)
				}
			case "last_transform_fails":
				wantPublications = 2
				wantSingles = 2
				wantPairs = 0
				if job.State != jobs.StateDead || summary.Dead != 1 || job.LastErrorCode != "media.pair_fixture_transform" {
					t.Fatalf("transform failure job=%s code=%s summary=%+v", job.State, job.LastErrorCode, summary)
				}
			case "cancel_during_last_transform":
				wantPublications = 1
				if job.State != jobs.StateCancelled || summary.Cancelled != 1 || summary.UnreferencedDerivativeArtifacts != 2 {
					t.Fatalf("cancellation job=%s summary=%+v", job.State, summary)
				}
			case "runtime_changes_during_last_transform":
				wantPublications = 1
				if job.State != jobs.StateQueued || summary.Retried != 1 || job.LastErrorCode != "media.runtime_stale" || summary.UnreferencedDerivativeArtifacts != 2 {
					t.Fatalf("runtime drift job=%s code=%s summary=%+v", job.State, job.LastErrorCode, summary)
				}
			}
			if single.singles.Load() != wantSingles || pair.pairs.Load() != wantPairs {
				t.Fatalf("commit counts singles=%d pairs=%d want %d/%d", single.singles.Load(), pair.pairs.Load(), wantSingles, wantPairs)
			}
			for ordinal, recipe := range []string{"dense", "catalogue", "micro"} {
				published := ordinal < wantPublications
				if err := operationPairPublished(ctx, pool, fixture.operationID, ordinal, published); err != nil {
					t.Fatal(err)
				}
				if published {
					if err := operationPairRead(ctx, fixture.derivative, fixture.libraryID, recipe); err != nil {
						t.Fatal(err)
					}
				}
			}
			if kind == "success" || kind == "unsupported_pair" || kind == "last_transform_fails" {
				if summary.UnreferencedDerivativeArtifacts != 0 {
					t.Fatal("unexpected unreferenced artifact count")
				}
			}
			if kind == "cancel_during_last_transform" || kind == "runtime_changes_during_last_transform" {
				for _, recipe := range []string{"catalogue", "micro"} {
					if err := operationPairRead(ctx, fixture.derivative, fixture.libraryID, recipe); err != nil {
						t.Fatalf("fenced physical tail artifact: %v", err)
					}
				}
			}
			if err := operationPairStageCount(fixture.derivativeRoot, 0); err != nil {
				t.Fatal(err)
			}
			assertOperationPairOriginal(t, ctx, fixture)
			assertMediaSentinelUnchanged(t, ctx, pool, sentinel.ID)
		})
	}
}

func newOperationPairFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *catalog.Repository, queue *jobs.Repository, runtimeRepository *mediaruntime.Repository, snapshot mediaruntime.Snapshot, suffix string) operationPairFixture {
	t.Helper()
	originalKey := "pair.originals." + suffix
	derivativeKey := "pair.derivatives." + suffix
	bootstrap, err := bootstrapWorkerLibraryFixture(ctx, pool, "pair.library."+suffix, "Pair worker integration", originalKey, derivativeKey)
	if err != nil {
		t.Fatal(err)
	}
	original, err := storage.NewLocalStore(originalKey, filepath.Join(t.TempDir(), "originals"))
	if err != nil {
		t.Fatal(err)
	}
	derivativeRoot := filepath.Join(t.TempDir(), "derivatives")
	derivative, err := storage.NewLocalStore(derivativeKey, derivativeRoot)
	if err != nil {
		t.Fatal(err)
	}
	fixtureBytes, err := testmedia.InspectionJPEG()
	if err != nil {
		t.Fatal(err)
	}
	ingestor, err := catalog.NewIngestor(repository, original, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	ingest, err := ingestor.Ingest(ctx, catalog.UploadRequest{LibraryID: bootstrap.Library.ID, IdempotencyKey: "pair-ingest-" + suffix, Filename: "pair.jpg", MediaType: "image/jpeg"}, bytes.NewReader(fixtureBytes))
	if err != nil {
		t.Fatal(err)
	}
	cleanupQueuedWorkerFixtureDerivativeJobs(t, pool, ingest.RevisionID)
	cleanupOperationPairJob(t, queue, ingest.JobID)
	prioritizeFixtureMediaJob(t, ctx, pool, ingest.JobID)
	inspector := fixedInspector{sourceFormat: imageformat.FormatJPEG, result: media.Inspection{Version: media.InspectionVersion, SourceWidth: 24, SourceHeight: 16, Width: 24, Height: 16, Orientation: 1}}
	inspectionWorker, err := NewMedia(repository, queue, []storage.ObjectStore{original, derivative}, inspector, MediaOptions{WorkerID: "pair-inspection-" + suffix, JobTimeout: 15 * time.Minute, MaximumConcurrentJobs: 1, RuntimeSnapshot: snapshot, RuntimeCheck: runtimeRepository.CheckActiveInTransaction})
	if err != nil {
		t.Fatal(err)
	}
	summary, err := inspectionWorker.RunOnce(ctx, 1)
	if err != nil || summary.Claimed != 1 || summary.Succeeded != 1 {
		t.Fatalf("ordinary inspection summary=%+v error=%v", summary, err)
	}
	inspected, err := queue.Get(ctx, ingest.JobID)
	if err != nil || inspected.State != jobs.StateSucceeded {
		t.Fatal("owned managed-original inspection did not succeed")
	}
	activateCurrentWorkerPolicy(t, ctx, pool, bootstrap.Library.ID, suffix)
	fixture := operationPairFixture{libraryID: bootstrap.Library.ID, revisionID: ingest.RevisionID, originalKey: ingest.ObjectKey, originalBytes: fixtureBytes, original: original, derivative: derivative, derivativeRoot: derivativeRoot}
	createOperationPairRows(t, ctx, pool, &fixture)
	return fixture
}

func createOperationPairRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture *operationPairFixture) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var assetID, blobID, sourceSHA, policyID, bindingID, definitionDigest, renderContract string
	var bindingGeneration, focalRevision int64
	var width, height, policyVersion, operationGeneration int
	err = tx.QueryRow(ctx, `SELECT revision.asset_id::text,revision.blob_id::text,revision.sha256,revision.width,revision.height,asset.focal_revision,binding.policy_id::text,binding.binding_id::text,binding.generation,policy.version,binding.policy_definition_digest,definition.definition->>'render_contract' FROM carlina.asset_revisions revision JOIN carlina.assets asset ON asset.asset_id=revision.asset_id AND asset.library_id=revision.library_id JOIN carlina.library_derivative_policy_executable_current binding ON binding.library_id=revision.library_id JOIN carlina.derivative_policies policy ON policy.policy_id=binding.policy_id AND policy.definition_digest=binding.policy_definition_digest JOIN carlina.derivative_policy_v3_definitions definition ON definition.policy_id=policy.policy_id AND definition.definition_digest=binding.policy_definition_digest WHERE revision.revision_id=$1::uuid AND revision.state='ready' AND asset.current_revision_id=revision.revision_id`, fixture.revisionID).Scan(&assetID, &blobID, &sourceSHA, &width, &height, &focalRevision, &policyID, &bindingID, &bindingGeneration, &policyVersion, &definitionDigest, &renderContract)
	if err != nil {
		t.Fatal(err)
	}
	if renderContract != media.DerivativeGeneratorContract {
		t.Fatal("current render contract is not implemented")
	}
	memory, err := media.EstimateDerivativeDecodeMemory(width, height)
	if err != nil {
		t.Fatal(err)
	}
	memoryMiB := (memory + (1 << 20) - 1) / (1 << 20)
	if err := tx.QueryRow(ctx, `SELECT COALESCE(max(generation),0)+1 FROM carlina.derivative_operations WHERE revision_id=$1::uuid AND policy_id=$2::uuid`, fixture.revisionID, policyID).Scan(&operationGeneration); err != nil {
		t.Fatal(err)
	}
	type planEntry struct {
		VariantID    string `json:"variant_id"`
		RecipeKey    string `json:"recipe_key"`
		FormatKey    string `json:"format_key"`
		ServiceLevel string `json:"service_level"`
		Priority     int16  `json:"priority"`
	}
	plan := make([]planEntry, 0, 3)
	var memberGenerations [3]int
	for ordinal, recipe := range []string{"dense", "catalogue", "micro"} {
		var variant string
		var priority int16
		var recipeWidth, recipeHeight int
		var fit string
		if err := tx.QueryRow(ctx, `SELECT variant.variant_id::text,variant.priority,recipe.width,recipe.height,recipe.fit FROM carlina.derivative_variants variant JOIN carlina.derivative_recipes recipe ON recipe.recipe_id=variant.recipe_id AND recipe.policy_id=variant.policy_id JOIN carlina.derivative_formats format ON format.format_id=variant.format_id AND format.policy_id=variant.policy_id WHERE variant.policy_id=$1::uuid AND recipe.recipe_key=$2 AND format.format_key='jpeg' AND variant.generator_contract=$3`, policyID, recipe, renderContract).Scan(&variant, &priority, &recipeWidth, &recipeHeight, &fit); err != nil {
			t.Fatal(err)
		}
		expectedSize := []int{320, 768, 96}[ordinal]
		expectedFit := []string{"cover", "contain", "cover"}[ordinal]
		if recipeWidth != expectedSize || recipeHeight != expectedSize || fit != expectedFit {
			t.Fatal("current small-card recipe shape differs")
		}
		if err := tx.QueryRow(ctx, `SELECT COALESCE(max(generation),0)+1 FROM carlina.derivatives WHERE revision_id=$1::uuid AND variant_id=$2::uuid`, fixture.revisionID, variant).Scan(&memberGenerations[ordinal]); err != nil {
			t.Fatal(err)
		}
		if memberGenerations[ordinal] != operationGeneration {
			t.Fatal("fixture operation/member next generations cannot satisfy current loader")
		}
		plan = append(plan, planEntry{VariantID: variant, RecipeKey: recipe, FormatKey: "jpeg", ServiceLevel: "browsing", Priority: priority})
	}
	canonical, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(canonical)
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,payload,state) VALUES('media','media.derivative_operation','{}'::jsonb,'queued') RETURNING job_id::text`).Scan(&fixture.jobID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.derivative_operations(revision_id,asset_id,library_id,policy_id,policy_version,policy_definition_digest,plan_digest,render_contract,source_focal_revision,source_blob_id,source_sha256,generation,memory_mib,target_count,job_id,derivative_policy_binding_id,derivative_policy_binding_generation) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,$6,$7,$8,$9,$10::uuid,$11,$12,$13,3,$14::uuid,$15::uuid,$16) RETURNING operation_id::text`, fixture.revisionID, assetID, fixture.libraryID, policyID, policyVersion, definitionDigest, hex.EncodeToString(digest[:]), renderContract, focalRevision, blobID, sourceSHA, operationGeneration, memoryMiB, fixture.jobID, bindingID, bindingGeneration).Scan(&fixture.operationID); err != nil {
		t.Fatal(err)
	}
	for ordinal, entry := range plan {
		if err := tx.QueryRow(ctx, `INSERT INTO carlina.derivatives(revision_id,asset_id,library_id,variant_id,generation,source_focal_revision,operation_id,ordinal,service_level,derivative_policy_binding_id,derivative_policy_binding_generation) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,$6,$7::uuid,$8,'browsing',$9::uuid,$10) RETURNING derivative_id::text`, fixture.revisionID, assetID, fixture.libraryID, entry.VariantID, memberGenerations[ordinal], focalRevision, fixture.operationID, ordinal, bindingID, bindingGeneration).Scan(&fixture.members[ordinal]); err != nil {
			t.Fatal(err)
		}
	}
	payload, err := json.Marshal(map[string]string{"operation_id": fixture.operationID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.jobs SET payload=$2::jsonb WHERE job_id=$1::uuid`, fixture.jobID, payload); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func cleanupOperationPairJob(t *testing.T, queue *jobs.Repository, jobID string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), workerIntegrationCleanupTimeout)
		defer cancel()
		job, err := queue.Get(ctx, jobID)
		if err != nil {
			t.Error(err)
			return
		}
		if job.State != jobs.StateQueued && job.State != jobs.StateWaiting && job.State != jobs.StateRunning {
			return
		}
		requested, err := queue.RequestCancellation(ctx, jobID)
		if err != nil {
			t.Error(err)
			return
		}
		if requested.State == jobs.StateRunning {
			if _, err := queue.AcknowledgeCancellation(ctx, requested.CurrentLease()); err != nil {
				t.Error(err)
			}
		}
	})
}

func operationPairStageCount(root string, want int) error {
	entries, err := os.ReadDir(filepath.Join(root, ".staging"))
	if err != nil {
		return err
	}
	if len(entries) != want {
		return fmt.Errorf("staging count=%d want=%d", len(entries), want)
	}
	return nil
}
func operationPairPublished(ctx context.Context, pool *pgxpool.Pool, operation string, ordinal int, want bool) error {
	var hasBlob bool
	var events int
	if err := pool.QueryRow(ctx, `SELECT member.blob_id IS NOT NULL,(SELECT count(*) FROM carlina.outbox event WHERE event.topic='derivative.ready' AND event.aggregate_id=member.derivative_id::text) FROM carlina.derivatives member WHERE member.operation_id=$1::uuid AND member.ordinal=$2`, operation, ordinal).Scan(&hasBlob, &events); err != nil {
		return err
	}
	wantEvents := 0
	if want {
		wantEvents = 1
	}
	if hasBlob != want || events != wantEvents {
		return fmt.Errorf("ordinal%d publication=%t events=%d want=%t/%d", ordinal, hasBlob, events, want, wantEvents)
	}
	return nil
}
func operationPairRead(ctx context.Context, store storage.ObjectStore, libraryID, recipe string) error {
	body := []byte(recipe + ":jpeg")
	digest := sha256.Sum256(body)
	key, err := storage.DerivativeObjectKey(libraryID, "jpeg", "jpg", hex.EncodeToString(digest[:]))
	if err != nil {
		return err
	}
	object, err := store.Open(ctx, key, 0, -1)
	if err != nil {
		return err
	}
	actual, readErr := io.ReadAll(io.LimitReader(object.Reader, int64(len(body)+1)))
	closeErr := object.Reader.Close()
	if readErr != nil {
		return readErr
	}
	if closeErr != nil {
		return closeErr
	}
	if !bytes.Equal(actual, body) {
		return fmt.Errorf("published fixture bytes differ")
	}
	return nil
}
func assertOperationPairOriginal(t *testing.T, ctx context.Context, fixture operationPairFixture) {
	t.Helper()
	object, err := fixture.original.Open(ctx, fixture.originalKey, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	actual, readErr := io.ReadAll(io.LimitReader(object.Reader, int64(len(fixture.originalBytes)+1)))
	closeErr := object.Reader.Close()
	if readErr != nil || closeErr != nil || !bytes.Equal(actual, fixture.originalBytes) {
		t.Fatal("managed original changed")
	}
}
