//go:build integration

package analysis

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

func TestAnalysisInputPinsOrdinaryDerivativeReclamationPostgreSQL(t *testing.T) {
	media := newDerivativeReclaimConsumerMedia(t)
	repository, err := NewRepository(media.pool)
	if err != nil {
		t.Fatal(err)
	}
	access, err := repository.IssueAccess(media.ctx, media.fx.Actor.UserID, AccessSpec{LibraryID: media.fx.LibraryID, Destination: "synthetic reclamation executor", Recipe: "catalogue", ApproveExternal: true, AllowManaged: true})
	if err != nil {
		t.Fatal(err)
	}
	actor, err := ActorForToken(access.Token)
	if err != nil {
		t.Fatal(err)
	}
	fixture := &analysisFixture{pool: media.pool, repo: repository, ctx: media.ctx, fx: media.fx, actor: actor, assets: []string{media.assetID}}
	old := media.publish(t, "public synthetic old visual analysis input")
	// A real submission creates terminal caption/receipt facts on the same input.
	completed := fixture.run(t, "reclaim-completed", Caption)
	batch := fixture.claim(t, completed, "reclaim-completed-claim")
	if _, err := repository.Submit(media.ctx, actor, submissionFor(batch, "reclaim-completed-submit", "Synthetic retained caption")); err != nil {
		t.Fatal(err)
	}
	active := fixture.run(t, "reclaim-active", Caption)
	replacement := media.replacement(t)
	var protected bool
	if err := media.pool.QueryRow(media.ctx, `SELECT EXISTS(SELECT 1 FROM carlina.analysis_run_items input JOIN carlina.jobs job USING(job_id) WHERE input.run_id=$1::uuid AND input.derivative_id=$2::uuid AND input.input_sha256=$3 AND input.input_bytes=$4 AND job.kind='analysis-asset-v1' AND job.state='queued')`, active.ID, old.derivativeID, old.artifact.SHA256, old.artifact.Bytes).Scan(&protected); err != nil {
		t.Fatal(err)
	}
	if !protected {
		t.Fatal("actual queued analysis job does not pin the exact old input")
	}
	service, err := catalog.NewDerivativeReclaimer(media.catalog, media.store)
	if err != nil {
		t.Fatal(err)
	}
	before := media.facts(t, "analysis_runs", "analysis_run_states", "analysis_run_items", "analysis_batches", "analysis_batch_items", "analysis_submissions", "analysis_component_results")
	preview, err := service.Preview(media.ctx, catalog.DerivativeReclaimRequest{LibraryID: media.fx.LibraryID})
	if err != nil || preview.State != "preview" || preview.Candidates != 0 {
		t.Fatalf("active analysis preview=%+v error=%v", preview, err)
	}
	media.assertObject(t, media.store, old.blobID, old.artifact.ObjectKey, old.body)
	for i, fact := range media.facts(t, "analysis_runs", "analysis_run_states", "analysis_run_items", "analysis_batches", "analysis_batch_items", "analysis_submissions", "analysis_component_results") {
		if before[i] != fact {
			t.Fatal("protected preview changed analysis or publication facts")
		}
	}
	cancelled, err := repository.Cancel(media.ctx, actor, RunCommand{RunID: active.ID})
	if err != nil || cancelled.State != "cancelled" || cancelled.Counts.Cancelled != 1 {
		t.Fatalf("cancel analysis consumer state=%s error=%v", cancelled.State, err)
	}
	var results, terminal int
	if err := media.pool.QueryRow(media.ctx, `SELECT (SELECT count(*) FROM carlina.analysis_component_results WHERE run_id=$1::uuid), (SELECT count(*) FROM carlina.analysis_run_items input JOIN carlina.jobs job USING(job_id) WHERE input.run_id=$2::uuid AND job.state='cancelled')`, completed.ID, active.ID).Scan(&results, &terminal); err != nil {
		t.Fatal(err)
	}
	if results != 1 || terminal != 1 {
		t.Fatal("terminal analysis result or cancelled job is missing")
	}
	media.reclaim(t, service, old, replacement, "analysis_runs", "analysis_run_states", "analysis_run_items", "analysis_batches", "analysis_batch_items", "analysis_submissions", "analysis_component_results")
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
