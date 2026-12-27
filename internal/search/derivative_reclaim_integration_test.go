//go:build integration

package search

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestEmbeddingInputPinsOrdinaryDerivativeReclamationPostgreSQL(t *testing.T) {
	media := newDerivativeReclaimConsumerMedia(t)
	repository, err := NewRepository(media.pool, media.jobs)
	if err != nil {
		t.Fatal(err)
	}
	spaceID := insertSchema54SearchDefinitions(t, media.ctx, media.pool, repository, "reclaim-consumer")
	old := media.publish(t, "public synthetic old embedding input")
	begin := func() (Run, jobs.Job, AssetPayload, EmbeddingInput) {
		t.Helper()
		run, err := repository.CreateRun(media.ctx, CreateRunRequest{LibraryID: media.fx.LibraryID, SpaceID: spaceID, CreatedBy: media.fx.Actor.UserID, AllowManaged: true, ApproveExternalProcessing: true, RequestID: "reclaim-consumer"})
		if err != nil {
			t.Fatal(err)
		}
		root, found, err := media.jobs.Claim(media.ctx, Queue, "reclaim-root")
		if err != nil || !found || root.Kind != JobKindBuildRun {
			t.Fatalf("claim embedding root found=%t error=%v", found, err)
		}
		var rootPayload RunPayload
		if err := json.Unmarshal(root.Payload, &rootPayload); err != nil {
			t.Fatal(err)
		}
		if rootPayload.RunID != run.ID {
			t.Fatal("unexpected embedding root")
		}
		expansion, err := repository.ExpandRun(media.ctx, root.CurrentLease(), rootPayload, 10)
		if err != nil || !expansion.EnumerationComplete || expansion.CreatedItems != 1 || expansion.ReusedItems != 0 {
			t.Fatalf("expand exact embedding job=%+v error=%v", expansion, err)
		}
		job, found, err := media.jobs.Claim(media.ctx, Queue, "reclaim-embedding-consumer")
		if err != nil || !found || job.Kind != JobKindEmbedAsset {
			t.Fatalf("claim embedding input found=%t error=%v", found, err)
		}
		var payload AssetPayload
		if err := json.Unmarshal(job.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		input, err := repository.BeginAsset(media.ctx, job.CurrentLease(), payload)
		if err != nil {
			t.Fatal(err)
		}
		if payload.RunID != run.ID || input.ObjectKey != old.artifact.ObjectKey || input.SHA256 != old.artifact.SHA256 || input.ByteLength != old.artifact.Bytes || input.Space.InputRecipeKey != "catalogue" || input.Space.InputFormatKey != "jpeg" {
			t.Fatal("embedding producer captured the wrong input witness")
		}
		return run, job, payload, input
	}
	active, job, _, _ := begin()
	// Complete another genuine consumer before focal drift. Its terminal vector
	// fact and membership must survive reclamation of these same input bytes.
	completed, terminalJob, terminalPayload, terminalInput := begin()
	vector := make([]float32, 128)
	vector[0] = 1
	if err := repository.CompleteAsset(media.ctx, terminalJob.CurrentLease(), terminalPayload, 0, terminalInput.Space.ProviderConfigDigest, vector); err != nil {
		t.Fatal(err)
	}
	replacement := media.replacement(t)
	var protected bool
	if err := media.pool.QueryRow(media.ctx, `SELECT EXISTS(SELECT 1 FROM carlina.embedding_run_items input JOIN carlina.embedding_runs run ON run.run_id=input.run_id JOIN carlina.embedding_spaces space ON space.space_id=run.space_id JOIN carlina.jobs job ON job.job_id=input.job_id JOIN carlina.derivatives derivative ON derivative.derivative_id=$2::uuid WHERE input.run_id=$1::uuid AND input.asset_id=derivative.asset_id AND input.revision_id=derivative.revision_id AND input.input_sha256=$3 AND input.input_byte_length=$4 AND input.input_focal_revision=derivative.source_focal_revision AND run.derivative_policy_binding_id=derivative.derivative_policy_binding_id AND run.derivative_policy_binding_generation=derivative.derivative_policy_binding_generation AND space.input_recipe_key='catalogue' AND space.input_format_key='jpeg' AND run.state='building' AND input.state='running' AND job.state='running')`, active.ID, old.derivativeID, old.artifact.SHA256, old.artifact.Bytes).Scan(&protected); err != nil {
		t.Fatal(err)
	}
	if !protected {
		t.Fatal("actual running embedding job does not pin the exact old input")
	}
	service, err := catalog.NewDerivativeReclaimer(media.catalog, media.store)
	if err != nil {
		t.Fatal(err)
	}
	before := media.facts(t, "embedding_runs", "embedding_run_items", "asset_embeddings", "embedding_facts")
	preview, err := service.Preview(media.ctx, catalog.DerivativeReclaimRequest{LibraryID: media.fx.LibraryID})
	if err != nil || preview.State != "preview" || preview.Candidates != 0 {
		t.Fatalf("active embedding preview=%+v error=%v", preview, err)
	}
	media.assertObject(t, media.store, old.blobID, old.artifact.ObjectKey, old.body)
	for i, fact := range media.facts(t, "embedding_runs", "embedding_run_items", "asset_embeddings", "embedding_facts") {
		if before[i] != fact {
			t.Fatal("protected preview changed embedding or publication facts")
		}
	}
	cancelled, err := repository.CancelRun(media.ctx, media.fx.Actor.UserID, active.ID, "reclaim-consumer-cancel")
	if err != nil || cancelled.State != RunCancelled {
		t.Fatalf("cancel embedding consumer state=%s error=%v", cancelled.State, err)
	}
	if _, err := media.jobs.AcknowledgeCancellation(media.ctx, job.CurrentLease()); err != nil {
		t.Fatal(err)
	}
	var terminal, memberships, facts int
	if err := media.pool.QueryRow(media.ctx, `SELECT (SELECT count(*) FROM carlina.jobs WHERE job_id=$1::uuid AND state='cancelled'), (SELECT count(*) FROM carlina.asset_embeddings WHERE run_id=$2::uuid), (SELECT count(*) FROM carlina.embedding_facts WHERE origin_run_id=$2::uuid)`, job.ID, completed.ID).Scan(&terminal, &memberships, &facts); err != nil {
		t.Fatal(err)
	}
	if terminal != 1 || memberships != 1 || facts != 1 {
		t.Fatal("terminal embedding job or published vector facts are missing")
	}
	media.reclaim(t, service, old, replacement, "embedding_runs", "embedding_run_items", "asset_embeddings", "embedding_facts")
}

// Database-only fixture: the unchanged Schema54 fixture supplies synthetic
// native-runtime attestation. This does not qualify native decoding or encoding.
// Original and derivative SHA/length/key tuples, physical commits, scheduling,
// job leases, publication and consumer witnesses are real.
type derivativeReclaimConsumerMedia struct {
	ctx                                                            context.Context
	pool                                                           *pgxpool.Pool
	fx                                                             testsupport.Schema54Fixture
	catalog                                                        *catalog.Repository
	jobs                                                           *jobs.Repository
	store, originalStore                                           *storage.LocalStore
	assetID, revisionID, originalBlobID, originalKey, originalBody string
}

type derivativeReclaimConsumerOutput struct {
	artifact                   catalog.DerivativeArtifact
	derivativeID, blobID, body string
}

func newDerivativeReclaimConsumerMedia(t *testing.T) *derivativeReclaimConsumerMedia {
	t.Helper()
	dsn := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	pool, err := database.Open(ctx, dsn, database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal("open isolated consumer reclamation database")
	}
	t.Cleanup(pool.Close)
	fx, err := testsupport.NewSchema54Fixture(ctx, pool, testsupport.Schema54Suffix("reclaim-consumer"))
	if err != nil {
		t.Fatal(err)
	}
	policies, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := policies.Activate(ctx, derivativepolicy.Actor{UserID: fx.Actor.UserID, SessionID: fx.Actor.SessionID, CSRFHash: fx.Actor.CSRFHash, RequestID: "reclaim-consumer"}, derivativepolicy.ActivationInput{LibraryID: fx.LibraryID, ExpectedGeneration: 1, Selection: derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended}, IdempotencyKey: "reclaim-consumer"}); err != nil {
		t.Fatal(err)
	}
	repo, err := catalog.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := mediaruntime.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := runtime.ResolveActive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	repo.SetMediaRuntimeFence(func(ctx context.Context, tx pgx.Tx) error { return runtime.CheckActiveInTransaction(ctx, tx, snapshot) })
	queue, err := jobs.New(pool, jobs.Options{LeaseDuration: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	var backend, originalBackend string
	if err := pool.QueryRow(ctx, `SELECT derived.backend_key, original.backend_key FROM carlina.stores derived CROSS JOIN carlina.stores original WHERE derived.store_id=$1::uuid AND original.store_id=$2::uuid`, fx.DerivativeStoreID, fx.OriginalStoreID).Scan(&backend, &originalBackend); err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewLocalStore(backend, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	originalStore, err := storage.NewLocalStore(originalBackend, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &derivativeReclaimConsumerMedia{ctx: ctx, pool: pool, fx: fx, catalog: repo, jobs: queue, store: store, originalStore: originalStore, originalBody: strings.Repeat("public synthetic original ", 8)}
	hash := sha256.Sum256([]byte(f.originalBody))
	digest := hex.EncodeToString(hash[:])
	f.originalKey, err = storage.OriginalObjectKey(fx.LibraryID, digest)
	if err != nil {
		t.Fatal(err)
	}
	f.commit(t, originalStore, f.originalKey, f.originalBody)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'original',$3,$4,$5,'image/jpeg') RETURNING blob_id::text`, fx.LibraryID, fx.OriginalStoreID, f.originalKey, digest, len(f.originalBody)).Scan(&f.originalBlobID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, fx.LibraryID).Scan(&f.assetID); err != nil {
		t.Fatal(err)
	}
	var inspectionID string
	// Initial ready media follows the existing integration fixture convention;
	// no already-published derivative or validation fact is rewritten.
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.inspect','succeeded','{}',clock_timestamp()) RETURNING job_id::text`).Scan(&inspectionID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) VALUES($1::uuid,$2::uuid,$3::uuid,1,'synthetic-reclaim.jpg','image/jpeg',$4,$5,'ready',32,24,32,24,1,'reclaim-fixture-v1',clock_timestamp(),$6::uuid) RETURNING revision_id::text`, f.assetID, fx.LibraryID, f.originalBlobID, len(f.originalBody), digest, inspectionID).Scan(&f.revisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, f.assetID, f.revisionID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *derivativeReclaimConsumerMedia) commit(t *testing.T, store storage.ObjectStore, key, body string) {
	t.Helper()
	stage, err := store.Stage(f.ctx, strings.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Commit(f.ctx, stage, key); err != nil {
		t.Fatal(err)
	}
}

func (f *derivativeReclaimConsumerMedia) publish(t *testing.T, body string) derivativeReclaimConsumerOutput {
	t.Helper()
	request := catalog.DerivativeDependencyRequest{LibraryID: f.fx.LibraryID, AssetID: f.assetID, RevisionID: f.revisionID, RecipeKey: "catalogue", FormatKey: "jpeg"}
	if err := f.pool.QueryRow(f.ctx, `SELECT policy_id::text,binding_id::text,generation,policy_definition_digest FROM carlina.library_derivative_policy_executable_current WHERE library_id=$1::uuid`, f.fx.LibraryID).Scan(&request.PolicyID, &request.PolicyBindingID, &request.PolicyBindingGeneration, &request.PolicyDefinitionDigest); err != nil {
		t.Fatal(err)
	}
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	if scheduled, err := catalog.EnsureDerivativeDependencyTx(f.ctx, tx, f.jobs, request); err != nil || !scheduled {
		t.Fatalf("schedule exact derivative: scheduled=%t error=%v", scheduled, err)
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	job, found, err := f.jobs.Claim(f.ctx, "media", "reclaim-consumer-publisher")
	if err != nil || !found || job.Kind != "media.derivative" {
		t.Fatalf("claim scheduled derivative: found=%t error=%v", found, err)
	}
	var derivativeID string
	if err := f.pool.QueryRow(f.ctx, `SELECT derivative_id::text FROM carlina.derivatives WHERE job_id=$1::uuid`, job.ID).Scan(&derivativeID); err != nil {
		t.Fatal(err)
	}
	target, err := f.catalog.LoadDerivativeTarget(f.ctx, job.CurrentLease(), derivativeID)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte(body))
	digest := hex.EncodeToString(hash[:])
	key, err := storage.DerivativeObjectKey(f.fx.LibraryID, target.Format.Key, target.Format.Extension, digest)
	if err != nil {
		t.Fatal(err)
	}
	f.commit(t, f.store, key, body)
	artifact := catalog.DerivativeArtifact{BackendKey: f.store.BackendKey(), ObjectKey: key, SHA256: digest, Bytes: int64(len(body)), MediaType: target.Format.MediaType, Width: min(target.SourceWidth, target.Recipe.Width), Height: min(target.SourceHeight, target.Recipe.Height), Encoder: "synthetic", EncoderVersion: "reclaim-consumer-v1", ProfileSHA256: strings.Repeat("b", 64)}
	if _, err := f.catalog.CompleteDerivative(f.ctx, job.CurrentLease(), target, artifact); err != nil {
		t.Fatal(err)
	}
	output := derivativeReclaimConsumerOutput{artifact: artifact, derivativeID: derivativeID, body: body}
	if err := f.pool.QueryRow(f.ctx, `SELECT blob_id::text FROM carlina.derivatives WHERE derivative_id=$1::uuid`, derivativeID).Scan(&output.blobID); err != nil {
		t.Fatal(err)
	}
	return output
}

func (f *derivativeReclaimConsumerMedia) replacement(t *testing.T) derivativeReclaimConsumerOutput {
	t.Helper()
	// Controlled focal drift is fixture state, not a source/UI mutation test.
	if _, err := f.pool.Exec(f.ctx, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, f.assetID); err != nil {
		t.Fatal(err)
	}
	return f.publish(t, "public synthetic replacement with different bytes")
}

func (f *derivativeReclaimConsumerMedia) assertObject(t *testing.T, store storage.ObjectStore, blobID, key, body string) {
	t.Helper()
	var state string
	if err := f.pool.QueryRow(f.ctx, `SELECT state FROM carlina.blobs WHERE blob_id=$1::uuid`, blobID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "available" {
		t.Fatalf("preserved object state=%s", state)
	}
	read, err := store.Open(f.ctx, key, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	got, readErr := io.ReadAll(io.LimitReader(read.Reader, int64(len(body)+1)))
	closeErr := read.Reader.Close()
	if readErr != nil || closeErr != nil || string(got) != body {
		t.Fatal("preserved object bytes changed")
	}
}

func (f *derivativeReclaimConsumerMedia) facts(t *testing.T, consumerTables ...string) []string {
	t.Helper()
	// fixed table names are never input.
	tables := append([]string{"assets", "asset_revisions", "derivatives", "jobs", "job_attempts"}, consumerTables...)
	facts := make([]string, len(tables))
	for i, table := range tables {
		if err := f.pool.QueryRow(f.ctx, `SELECT COALESCE(jsonb_agg(to_jsonb(fact) ORDER BY to_jsonb(fact)::text),'[]'::jsonb)::text FROM carlina.`+table+` fact`).Scan(&facts[i]); err != nil {
			t.Fatal(err)
		}
	}
	return facts
}

func (f *derivativeReclaimConsumerMedia) reclaim(t *testing.T, service *catalog.DerivativeReclaimer, old, replacement derivativeReclaimConsumerOutput, consumerTables ...string) {
	t.Helper()
	before := f.facts(t, consumerTables...)
	preview, err := service.Preview(f.ctx, catalog.DerivativeReclaimRequest{LibraryID: f.fx.LibraryID})
	if err != nil || preview.State != "preview" || preview.Candidates != 1 || preview.LogicalBytes != old.artifact.Bytes {
		t.Fatalf("terminal input preview=%+v error=%v", preview, err)
	}
	f.assertObject(t, f.store, old.blobID, old.artifact.ObjectKey, old.body)
	result, err := service.Execute(f.ctx, catalog.DerivativeReclaimRequest{LibraryID: f.fx.LibraryID, ConfirmDigest: preview.Digest})
	if err != nil || result.State != "completed" || result.Reclaimed != 1 || result.AlreadyMissing != 0 || result.Retained != 0 || result.ReclaimedLogicalBytes != old.artifact.Bytes {
		t.Fatalf("confirmed reclamation=%+v error=%v", result, err)
	}
	var state string
	if err := f.pool.QueryRow(f.ctx, `SELECT state FROM carlina.blobs WHERE blob_id=$1::uuid`, old.blobID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "orphaned" {
		t.Fatalf("reclaimed input state=%s", state)
	}
	if _, err := f.store.Stat(f.ctx, old.artifact.ObjectKey); !errors.Is(err, storage.ErrObjectNotFound) {
		t.Fatal("reclaimed old input still exists or storage check failed")
	}
	f.assertObject(t, f.store, replacement.blobID, replacement.artifact.ObjectKey, replacement.body)
	f.assertObject(t, f.originalStore, f.originalBlobID, f.originalKey, f.originalBody)
	after := f.facts(t, consumerTables...)
	for i := range before {
		if before[i] != after[i] {
			t.Fatal("cleanup changed publication, consumer, result or job metadata")
		}
	}
	if preview, err := service.Preview(f.ctx, catalog.DerivativeReclaimRequest{LibraryID: f.fx.LibraryID}); err != nil || preview.Candidates != 0 {
		t.Fatalf("post-cleanup preview=%+v error=%v", preview, err)
	}
}
