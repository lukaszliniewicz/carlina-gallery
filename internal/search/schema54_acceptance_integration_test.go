//go:build integration

package search

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// TestSchema54RejectsNewAndFencesHistoricalEmbeddingWorkPostgreSQL covers
// the deliberate no-backfill contract. Existing completed search results keep
// their opaque read projection, but new runs and old unscoped building work
// cannot manufacture or wake derivative dependencies after schema 54.
func TestSchema54RejectsNewAndFencesHistoricalEmbeddingWorkPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	fixture, err := testsupport.NewSchema54Fixture(ctx, pool, testsupport.Schema54Suffix("search"))
	if err != nil {
		t.Fatal(err)
	}
	policyRepository, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := policyRepository.Activate(ctx, derivativepolicy.Actor{
		UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
		CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema55.search.activate",
	}, derivativepolicy.ActivationInput{
		LibraryID: fixture.LibraryID, ExpectedGeneration: 1,
		Selection:      derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended},
		IdempotencyKey: "schema55.search.activate",
	}); err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	spaceID := insertSchema54SearchDefinitions(t, ctx, pool, repository, testsupport.Schema54Suffix("definitions"))
	asset := insertSchema54SearchAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, testsupport.Schema54Suffix("asset"))
	resultID, selectorDigest, retainedReadyRun := insertSchema54ReadySearchResult(t, ctx, pool, fixture, asset, spaceID)

	// The retained current-version result scope remains readable.
	store, err := storage.NewLocalStore("schema54.search.browser", filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	browser, err := catalog.NewBrowserCatalogWithOptions(pool, []storage.ObjectStore{store}, catalog.BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	page, err := browser.SearchResultPageInTransaction(ctx, tx, catalog.SearchResultPageScope{
		ResultID: resultID, UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
		SelectorDigest: selectorDigest,
	}, "", 10)
	if rollbackErr := tx.Rollback(ctx); rollbackErr != nil {
		t.Fatal(rollbackErr)
	}
	if err != nil || len(page.Items) != 1 || page.Items[0].AssetID != asset.AssetID {
		t.Fatalf("existing search result page = %+v, %v; want one readable item", page, err)
	}
	// Current-version ready work remains an admissible searchable selection.
	if activated, err := repository.ActivateRun(ctx, fixture.Actor.UserID, retainedReadyRun, "schema55-historical-activate"); err != nil || !activated.Active {
		t.Fatalf("ActivateRun(historical ready) = %+v, %v", activated, err)
	}
	// Schema 55 persists the executable binding tuple, so a new run is now
	// admitted and can safely schedule only derivatives in that exact scope.
	created, err := repository.CreateRun(ctx, CreateRunRequest{AllowManaged: true, ApproveExternalProcessing: true,
		LibraryID: fixture.LibraryID, SpaceID: spaceID, CreatedBy: fixture.Actor.UserID,
		RequestID: "schema54-search-create",
	})
	if err != nil {
		t.Fatalf("new scoped embedding run: %v", err)
	}
	var scopeCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.embedding_runs WHERE run_id=$1::uuid AND derivative_policy_binding_id IS NOT NULL AND derivative_policy_binding_generation>0 AND derivative_policy_definition_digest IS NOT NULL`, created.ID).Scan(&scopeCount); err != nil {
		t.Fatal(err)
	}
	if scopeCount != 1 {
		t.Fatalf("new embedding run has no exact policy scope")
	}
	// A later explicit policy activation makes the still-building scoped run
	// stale. It must be terminalized, never retried under the successor scope.
	if _, err := policyRepository.Activate(ctx, derivativepolicy.Actor{
		UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
		CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema55.search.reactivate",
	}, derivativepolicy.ActivationInput{
		LibraryID: fixture.LibraryID, ExpectedGeneration: 2,
		Selection:      derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended},
		IdempotencyKey: "schema55.search.reactivate",
	}); err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `UPDATE carlina.embedding_runs SET state='ready' WHERE run_id=$1::uuid`, created.ID)
	assertSearchResultSQLState(t, err, "23514")
	if _, err := pool.Exec(ctx, `UPDATE carlina.embedding_runs SET total_items=1 WHERE run_id=$1::uuid`, created.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.embedding_run_items(run_id,library_id,space_id,generation_token,asset_id,revision_id,state)
		SELECT run.run_id,run.library_id,run.space_id,run.generation_token,$2::uuid,$3::uuid,'pending'
		FROM carlina.embedding_runs AS run WHERE run.run_id=$1::uuid
	`, created.ID, asset.AssetID, asset.RevisionID); err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `
		UPDATE carlina.embedding_run_items
		SET state='succeeded', finished_at=clock_timestamp()
		WHERE run_id=$1::uuid AND asset_id=$2::uuid
	`, created.ID, asset.AssetID)
	assertSearchResultSQLState(t, err, "23514")

	oldRun, rootJobID, assetJobID, dependencyJobID := insertSchema54BuildingRun(t, ctx, pool, fixture, asset, spaceID)
	fenced, err := repository.WakeReadyInputs(ctx, 100)
	if err != nil || fenced < 2 {
		t.Fatalf("WakeReadyInputs() = %d, %v; want historical and stale scoped runs fenced", fenced, err)
	}
	var staleScopedState string
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.embedding_runs WHERE run_id=$1::uuid`, created.ID).Scan(&staleScopedState); err != nil {
		t.Fatal(err)
	}
	if staleScopedState != string(RunFailed) {
		t.Fatalf("stale scoped run state = %q, want failed", staleScopedState)
	}
	var runState string
	var failedItems int
	if err := pool.QueryRow(ctx, `SELECT state, failed_items FROM carlina.embedding_runs WHERE run_id=$1::uuid`, oldRun).Scan(&runState, &failedItems); err != nil {
		t.Fatal(err)
	}
	if runState != string(RunFailed) || failedItems != 1 {
		t.Fatalf("historical embedding run = state %q failed_items %d; want failed/1", runState, failedItems)
	}
	for name, jobID := range map[string]string{"root": rootJobID, "asset": assetJobID} {
		var state, code string
		if err := pool.QueryRow(ctx, `SELECT state,last_error_code FROM carlina.jobs WHERE job_id=$1::uuid`, jobID).Scan(&state, &code); err != nil {
			t.Fatal(err)
		}
		if state != string(jobs.StateDead) || code != "embedding.policy_scope_stale" {
			t.Fatalf("historical %s job = state %q code %q; want dead/policy_scope_stale", name, state, code)
		}
	}
	var dependencyState string
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.jobs WHERE job_id=$1::uuid`, dependencyJobID).Scan(&dependencyState); err != nil {
		t.Fatal(err)
	}
	if dependencyState != string(jobs.StateQueued) {
		t.Fatalf("unrelated derivative dependency job state = %q; maintenance woke or terminalized it", dependencyState)
	}
}

// TestSchema55DirectEmbeddingPublicationGuardsPostgreSQL covers the database
// seal rather than just the repository happy path: a completed vector cannot
// be rewritten or deleted outside purge, and a run cannot be retargeted.
func TestSchema55DirectEmbeddingPublicationGuardsPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	suffix := testsupport.Schema54Suffix("search-seal")
	fixture := insertEmbeddingFixture(t, ctx, pool, suffix)
	spaceID := insertSchema54SearchDefinitions(t, ctx, pool, repository, suffix)
	run := buildEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, false)
	_, err = pool.Exec(ctx, `
		INSERT INTO carlina.embedding_runs(library_id,space_id,derivative_policy_id,dimension,generation,created_by)
		SELECT library_id,space_id,derivative_policy_id,dimension,generation+100,created_by
		FROM carlina.embedding_runs WHERE run_id=$1::uuid
	`, run.ID)
	assertSearchResultSQLState(t, err, "23514")
	_, err = pool.Exec(ctx, `
		INSERT INTO carlina.embedding_runs(
			library_id,space_id,derivative_policy_id,derivative_policy_binding_id,
			derivative_policy_binding_generation,derivative_policy_definition_digest,
			dimension,generation,created_by)
		SELECT library_id,space_id,derivative_policy_id,derivative_policy_binding_id,
			derivative_policy_binding_generation,repeat('0',64),dimension,generation+101,created_by
		FROM carlina.embedding_runs WHERE run_id=$1::uuid
	`, run.ID)
	assertSearchResultSQLState(t, err, "23514")

	_, err = pool.Exec(ctx, `
		UPDATE carlina.embedding_runs
		SET derivative_policy_binding_generation=derivative_policy_binding_generation+1
		WHERE run_id=$1::uuid
	`, run.ID)
	assertSearchResultSQLState(t, err, "55000")
	_, err = pool.Exec(ctx, `
		UPDATE carlina.asset_embeddings SET fact_id=gen_random_uuid()
		WHERE run_id=$1::uuid
	`, run.ID)
	assertSearchResultSQLState(t, err, "55000")
	_, err = pool.Exec(ctx, `DELETE FROM carlina.asset_embeddings WHERE run_id=$1::uuid`, run.ID)
	assertSearchResultSQLState(t, err, "55000")

	pendingRun, pendingJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, false)
	var pendingPayload AssetPayload
	if err := json.Unmarshal(pendingJobs[0].Payload, &pendingPayload); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.BeginAsset(ctx, pendingJobs[0].CurrentLease(), pendingPayload); err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO carlina.asset_embeddings(run_id,library_id,space_id,asset_id,revision_id,dimension,fact_id,
 publication_job_id,publication_lease_token,publication_runtime_generation,input_sha256,input_byte_length,input_focal_revision,reused_from_run_id)
 SELECT run.run_id,run.library_id,run.space_id,$2::uuid,$3::uuid,128,donor.fact_id,$4::uuid,gen_random_uuid(),0,
 donor.input_sha256,donor.input_byte_length,donor.input_focal_revision,donor.run_id
 FROM carlina.embedding_runs run JOIN carlina.asset_embeddings donor ON donor.run_id=$5::uuid AND donor.asset_id=$2::uuid
 WHERE run.run_id=$1::uuid`, pendingRun.ID, pendingPayload.AssetID, pendingPayload.RevisionID, pendingJobs[0].ID, run.ID)
	assertSearchResultSQLState(t, err, "23514")
	_, err = pool.Exec(ctx, `
		UPDATE carlina.jobs SET state='succeeded', result='{"embedded":true}'::jsonb
		WHERE job_id=$1::uuid
	`, pendingJobs[0].ID)
	assertSearchResultSQLState(t, err, "23514")

	if _, err := repository.PurgeRun(ctx, fixture.UserID, run.ID, "schema55-seal-purge"); err != nil {
		t.Fatal(err)
	}
	purgeJob, found, err := jobRepository.Claim(ctx, Queue, "schema55-seal-purger")
	if err != nil || !found || purgeJob.Kind != JobKindPurgeRun {
		t.Fatalf("claim purge job = %+v, %t, %v", purgeJob, found, err)
	}
	var purgePayload RunPayload
	if err := json.Unmarshal(purgeJob.Payload, &purgePayload); err != nil {
		t.Fatal(err)
	}
	if complete, _, err := repository.PurgeChunk(ctx, purgeJob.CurrentLease(), purgePayload, 100); err != nil || !complete {
		t.Fatalf("PurgeChunk() = complete %t, error %v", complete, err)
	}
	var remaining int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_embeddings WHERE run_id=$1::uuid`, run.ID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("purging run retained %d embeddings", remaining)
	}
}

type schema54SearchAsset struct {
	AssetID, RevisionID, BlobID, InspectionJobID, SHA256 string
}

func insertSchema54SearchDefinitions(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, suffix string,
) string {
	t.Helper()
	provider := ProviderDefinition{Key: "schema54.search.provider." + suffix, Kind: ProviderOpenCLIP,
		DisplayName: "Schema 54 search provider", ConfigDigest: strings.Repeat("a", 64), Capabilities: json.RawMessage(`{"image":true,"text":true}`)}
	space := SpaceDefinition{ProviderKey: provider.Key, Key: "schema54.search.space." + suffix, Version: 1,
		DisplayName: "Schema 54 search space", ModelID: "schema54-search-model", ModelRevision: "schema54-search-v1",
		Dimension: 128, NativeDimension: 128, AdapterContract: "schema54-search-v1", PreprocessingDigest: strings.Repeat("b", 64),
		InputRecipeKey: "catalogue", InputFormatKey: "jpeg", DefinitionDigest: schema54SearchDigest("space:" + suffix)}
	manifest := nextEmbeddingManifestGeneration(t, context.Background(), pool)
	spaces, err := repository.SyncDefinitions(ctx, manifest, []ProviderDefinition{provider}, []SpaceDefinition{space})
	if err != nil || len(spaces) != 1 {
		t.Fatalf("SyncDefinitions() = %+v, %v", spaces, err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID, provider.ConfigDigest, spaces[0].DefinitionDigest, true); err != nil {
		t.Fatal(err)
	}
	return spaces[0].ID
}

func insertSchema54SearchAsset(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, storeID, suffix string) schema54SearchAsset {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	digest := sha256.Sum256([]byte("schema54.search.asset." + suffix))
	asset := schema54SearchAsset{SHA256: hex.EncodeToString(digest[:])}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'original',$3,$4,128,'image/jpeg') RETURNING blob_id::text`, libraryID, storeID, "schema54/search/"+suffix, asset.SHA256).Scan(&asset.BlobID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, libraryID).Scan(&asset.AssetID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.inspect','succeeded','{}',clock_timestamp()) RETURNING job_id::text`).Scan(&asset.InspectionJobID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) VALUES($1::uuid,$2::uuid,$3::uuid,1,'schema54-search.jpg','image/jpeg',128,$4,'ready',32,24,32,24,1,'test-v1',clock_timestamp(),$5::uuid) RETURNING revision_id::text`, asset.AssetID, libraryID, asset.BlobID, asset.SHA256, asset.InspectionJobID).Scan(&asset.RevisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, asset.AssetID, asset.RevisionID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return asset
}

func insertSchema54ReadySearchResult(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture testsupport.Schema54Fixture, asset schema54SearchAsset, spaceID string) (string, string, string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Current-version retained index, published under exact scoped synthetic
	// input/lease proof before the subsequent policy activation fences new work.
	var runID, generationToken, providerID, definitionDigest, jobID, leaseToken string
	if err := tx.QueryRow(ctx, `SELECT provider_id::text,definition_digest FROM carlina.embedding_spaces WHERE space_id=$1::uuid`, spaceID).Scan(&providerID, &definitionDigest); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.embedding_runs(library_id,space_id,derivative_policy_id,derivative_policy_binding_id,derivative_policy_binding_generation,derivative_policy_definition_digest,
 dimension,generation,state,enumeration_complete,targets_snapshotted_at,total_items,created_by,processing_scope_version,allow_managed,disclosure_approved,processing_provider_config_digest)
 SELECT binding.library_id,$2::uuid,binding.policy_id,binding.binding_id,binding.generation,binding.policy_definition_digest,128,1,'building',true,clock_timestamp(),1,$3::uuid,1,true,true,provider.config_digest
 FROM carlina.library_derivative_policy_executable_current binding JOIN carlina.embedding_spaces space ON space.space_id=$2::uuid
 JOIN carlina.embedding_provider_profiles provider ON provider.provider_id=space.provider_id
 WHERE binding.library_id=$1::uuid RETURNING run_id::text,generation_token::text`, fixture.LibraryID, spaceID, fixture.Actor.UserID).Scan(&runID, &generationToken); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,lease_owner,lease_token,lease_expires_at,started_at)
 VALUES('embedding','embedding.asset','running','scoped-read-fixture',gen_random_uuid(),clock_timestamp()+interval '5 minutes',clock_timestamp()) RETURNING job_id::text,lease_token::text`).Scan(&jobID, &leaseToken); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.embedding_run_items(run_id,library_id,space_id,generation_token,asset_id,revision_id,job_id,state,source_attachment_generation,processing_eligible,input_sha256,input_byte_length,input_focal_revision)
 SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid,asset.asset_id,$6::uuid,$7::uuid,'running',asset.source_attachment_generation,true,$8,128,asset.focal_revision FROM carlina.assets asset WHERE asset.asset_id=$5::uuid`, runID, fixture.LibraryID, spaceID, generationToken, asset.AssetID, asset.RevisionID, jobID, asset.SHA256); err != nil {
		t.Fatal(err)
	}
	publishSyntheticEmbeddingFactTx(t, ctx, tx, runID, asset.AssetID, schema54SearchVector())
	if _, err := tx.Exec(ctx, `UPDATE carlina.embedding_run_items SET state='succeeded',finished_at=clock_timestamp() WHERE run_id=$1::uuid`, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.jobs SET state='succeeded',result='{"embedded":true}',lease_owner=NULL,lease_token=NULL,lease_expires_at=NULL,finished_at=clock_timestamp() WHERE job_id=$1::uuid`, jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.embedding_runs SET state='ready',succeeded_items=1,finished_at=clock_timestamp() WHERE run_id=$1::uuid`, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.library_embedding_bindings(library_id,run_id,space_id,activated_by) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid)`, fixture.LibraryID, runID, spaceID, fixture.Actor.UserID); err != nil {
		t.Fatal(err)
	}
	selectorDigest := strings.Repeat("c", 64)
	var resultID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.search_result_scopes(selector_digest,activation_generation,user_id,session_id,created_at,expires_at) VALUES($1,1,$2::uuid,$3::uuid,clock_timestamp(),clock_timestamp()+interval '5 minutes') RETURNING result_id::text`, selectorDigest, fixture.Actor.UserID, fixture.Actor.SessionID).Scan(&resultID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.search_result_scope_bindings(result_id,library_id,run_id,space_id,provider_id,provider_config_digest,space_definition_digest) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,(SELECT config_digest FROM carlina.embedding_provider_profiles WHERE provider_id=$5::uuid),$6)`, resultID, fixture.LibraryID, runID, spaceID, providerID, definitionDigest); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.search_result_scope_items(result_id,ordinal,asset_id,revision_id,library_id,run_id,space_id) VALUES($1::uuid,1,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6::uuid)`, resultID, asset.AssetID, asset.RevisionID, fixture.LibraryID, runID, spaceID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return resultID, selectorDigest, runID
}

func insertSchema54BuildingRun(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture testsupport.Schema54Fixture, asset schema54SearchAsset, spaceID string) (string, string, string, string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Construct a historical pre-schema-55 building run only for maintenance
	// acceptance; normal writes are fenced by the migration.
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role='replica'`); err != nil {
		t.Fatal(err)
	}
	var policyID, runID, generationToken string
	if err := tx.QueryRow(ctx, `SELECT derivative_policy_id::text FROM carlina.libraries WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&policyID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.embedding_runs(library_id,space_id,derivative_policy_id,dimension,generation,state,total_items,created_by) VALUES($1::uuid,$2::uuid,$3::uuid,128,3,'building',1,$4::uuid) RETURNING run_id::text,generation_token::text`, fixture.LibraryID, spaceID, policyID, fixture.Actor.UserID).Scan(&runID, &generationToken); err != nil {
		t.Fatal(err)
	}
	rootPayload, _ := json.Marshal(RunPayload{RunID: runID, GenerationToken: generationToken})
	var rootJobID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,payload,state,priority,max_attempts) VALUES('embedding','embedding.run_build',$1::jsonb,'queued',10,5) RETURNING job_id::text`, rootPayload).Scan(&rootJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.embedding_runs SET root_job_id=$2::uuid WHERE run_id=$1::uuid`, runID, rootJobID); err != nil {
		t.Fatal(err)
	}
	var assetJobID string
	assetPayload, _ := json.Marshal(AssetPayload{RunID: runID, GenerationToken: generationToken, AssetID: asset.AssetID, RevisionID: asset.RevisionID})
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,payload,state,priority,max_attempts) VALUES('embedding','embedding.asset',$1::jsonb,'queued',0,5) RETURNING job_id::text`, assetPayload).Scan(&assetJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.embedding_run_items(run_id,library_id,space_id,generation_token,asset_id,revision_id,job_id,state) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6::uuid,$7::uuid,'queued')`, runID, fixture.LibraryID, spaceID, generationToken, asset.AssetID, asset.RevisionID, assetJobID); err != nil {
		t.Fatal(err)
	}
	var dependencyJobID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,payload,state,priority,max_attempts) VALUES('media','media.derivative','{}'::jsonb,'queued',700,5) RETURNING job_id::text`).Scan(&dependencyJobID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return runID, rootJobID, assetJobID, dependencyJobID
}

func schema54SearchDigest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func schema54SearchVector() string {
	values := make([]string, 128)
	values[0] = "1"
	for index := 1; index < len(values); index++ {
		values[index] = "0"
	}
	return "[" + strings.Join(values, ",") + "]"
}
