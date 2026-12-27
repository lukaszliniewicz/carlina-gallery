//go:build integration && scale

package search

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

const (
	searchResultScaleCandidates = 140_000
	searchResultScaleDimension  = 128
)

// TestSearchResultScopeQueryPlan140k is an explicit opt-in scale gate. It
// publishes a real 140k exact-vector corpus, creates a result through the
// production repository, then records the candidate and relevance-page
// EXPLAIN (ANALYZE, BUFFERS) evidence. It does not force HNSW or claim that a
// broad unselective search is cheap; the logged planning/execution metrics are
// the acceptance evidence.
func TestSearchResultScopeQueryPlan140k(t *testing.T) {
	if os.Getenv("CARLINA_SEARCH_RESULT_SCALE") != "1" {
		t.Skip("CARLINA_SEARCH_RESULT_SCALE=1 is required for the 140k gate")
	}
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	p, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	fixture := seedSearchResultScaleCorpus(t, ctx, p)
	jobRepository, err := jobs.New(p, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(p, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	activationGeneration := nextRuntimeActivationGeneration(t, ctx, p)
	var definitionSetDigest string
	if err := p.QueryRow(ctx, `SELECT embedding_manifest_digest FROM carlina.installation WHERE singleton`).Scan(&definitionSetDigest); err != nil {
		t.Fatal(err)
	}
	activateRuntimeForSearchTest(t, ctx, p, fixture.UserID, activationGeneration, definitionSetDigest)
	defer resetRuntimeActivationForSearchTest(t, ctx, p)
	resultRepository, err := NewResultScopeRepository(p, repository, scaleTextRuntime{activationGeneration: activationGeneration})
	if err != nil {
		t.Fatal(err)
	}
	result, err := resultRepository.CreateResultScope(ctx, ResultScopeCreateInput{
		Actor: ResultScopeActor{UserID: fixture.UserID, SessionID: fixture.SessionID},
		Query: "scale semantic query", Options: SearchOptions{LibraryIDs: []string{fixture.LibraryID}},
	})
	if err != nil {
		t.Fatalf("CreateResultScope(140k) error = %v", err)
	}
	var itemCount, bindingCount int
	if err := p.QueryRow(ctx, `SELECT count(*) FROM carlina.search_result_scope_items WHERE result_id=$1::uuid`, result.ID).Scan(&itemCount); err != nil {
		t.Fatal(err)
	}
	if err := p.QueryRow(ctx, `SELECT count(*) FROM carlina.search_result_scope_bindings WHERE result_id=$1::uuid`, result.ID).Scan(&bindingCount); err != nil {
		t.Fatal(err)
	}
	if itemCount < 1 || itemCount > MaximumResultScopeItems || bindingCount != 1 {
		t.Fatalf("140k result counts items=%d bindings=%d, want 1..%d and one binding", itemCount, bindingCount, MaximumResultScopeItems)
	}

	candidateSQL := searchResultScaleCandidateSQL()
	if strings.Contains(strings.ToUpper(candidateSQL), "OFFSET") || strings.Contains(strings.ToLower(candidateSQL), "derivative") || strings.Contains(strings.ToLower(candidateSQL), "history") {
		t.Fatalf("candidate SQL widened beyond bounded vector authority: %s", candidateSQL)
	}
	candidatePlan := explainSearchResultScale(t, ctx, p, candidateSQL,
		fixture.UserID, fixture.LibraryID, fixture.RunID, fixture.SpaceID, searchResultScaleVectorLiteral(), MaximumResultScopeItems)
	assertSearchResultScalePlan(t, "candidate", candidatePlan, MaximumResultScopeItems)

	continuationSQL := `
		SELECT item.ordinal, item.asset_id::text, item.revision_id::text, item.library_id::text
		FROM carlina.search_result_scope_items AS item
		JOIN carlina.search_result_scopes AS scope ON scope.result_id=item.result_id
		JOIN carlina.search_result_scope_bindings AS binding ON binding.result_id=item.result_id
		 AND binding.library_id=item.library_id AND binding.run_id=item.run_id AND binding.space_id=item.space_id
		JOIN carlina.sessions AS session ON session.session_id=scope.session_id AND session.user_id=scope.user_id
		JOIN carlina.users AS gallery_user ON gallery_user.user_id=scope.user_id
		JOIN carlina.library_memberships AS membership ON membership.library_id=item.library_id AND membership.user_id=scope.user_id AND membership.state='active'
		WHERE item.result_id=$1::uuid AND scope.user_id=$2::uuid AND scope.session_id=$3::uuid
		  AND scope.selector_digest=$4 AND scope.expires_at>clock_timestamp()
		  AND session.revoked_at IS NULL AND session.idle_expires_at>clock_timestamp() AND session.absolute_expires_at>clock_timestamp()
		  AND session.auth_revision=gallery_user.auth_revision AND gallery_user.state='active'
		  AND item.ordinal>$5
		ORDER BY item.ordinal LIMIT $6`
	if strings.Contains(strings.ToUpper(continuationSQL), "OFFSET") || strings.Contains(strings.ToLower(continuationSQL), "derivative") || strings.Contains(strings.ToLower(continuationSQL), "history") {
		t.Fatalf("continuation SQL widened beyond bounded result frontier: %s", continuationSQL)
	}
	var selectorDigest string
	if err := p.QueryRow(ctx, `SELECT selector_digest FROM carlina.search_result_scopes WHERE result_id=$1::uuid`, result.ID).Scan(&selectorDigest); err != nil {
		t.Fatal(err)
	}
	continuationPlan := explainSearchResultScale(t, ctx, p, continuationSQL,
		result.ID, fixture.UserID, fixture.SessionID, selectorDigest, 100, 61)
	assertSearchResultScalePlan(t, "continuation", continuationPlan, 61)

	// Exercise the actual relevance page once as well; the EXPLAIN above is
	// deliberately independent evidence, while this checks the public catalog
	// continuation contract against the same scope.
	store, err := storage.NewLocalStore(fixture.StoreKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	browser, err := catalog.NewBrowserCatalogWithOptions(p, []storage.ObjectStore{store}, catalog.BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pageScope := catalog.SearchResultPageScope{ResultID: result.ID, UserID: fixture.UserID, SessionID: fixture.SessionID, SelectorDigest: selectorDigest}
	tx, err := p.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	page, err := browser.SearchResultPageInTransaction(ctx, tx, pageScope, "", 60)
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 60 || page.NextCursor == "" {
		t.Fatalf("140k relevance page = items %d cursor %q, want 60 and cursor", len(page.Items), page.NextCursor)
	}

}

type searchResultScaleFixture struct {
	StoreKey, UserID, LibraryID, SessionID, RunID, SpaceID string
}

type scaleTextRuntime struct{ activationGeneration int64 }

func (runtime scaleTextRuntime) ResolveTextRuntime(context.Context) (TextRuntime, error) {
	return TextRuntime{ActivationGeneration: runtime.activationGeneration, Embedder: scaleTextEmbedder{}}, nil
}

type scaleTextEmbedder struct{}

func (scaleTextEmbedder) EmbedText(_ context.Context, space Space, _ string) ([]float32, error) {
	vector := make([]float32, space.Dimension)
	vector[0] = 1
	return vector, nil
}

func seedSearchResultScaleCorpus(t *testing.T, ctx context.Context, p *pgxpool.Pool) searchResultScaleFixture {
	t.Helper()
	return seedSearchResultScaleCorpusN(t, ctx, p, searchResultScaleCandidates, searchResultScaleDimension)
}

func seedSearchResultScaleCorpusN(t *testing.T, ctx context.Context, p *pgxpool.Pool, count, dimension int) searchResultScaleFixture {
	t.Helper()
	if count < 1 || dimension < 1 {
		t.Fatalf("scale corpus count and dimension must be positive; got %d and %d", count, dimension)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	fixture := searchResultScaleFixture{}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name) VALUES($1,$2) RETURNING user_id::text`, "search-result-scale."+suffix, "Search result scale "+suffix).Scan(&fixture.UserID); err != nil {
		t.Fatal(err)
	}
	fixture.StoreKey = "search-result-scale." + suffix
	var storeID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, fixture.StoreKey).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if fixture.LibraryID, insertErr = testsupport.InsertLibraryWithMigrationBindingTx(ctx, tx,
		"search-result-scale."+suffix, "Search result scale "+suffix, storeID, "", ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,created_by) VALUES($1::uuid,$2::uuid,'owner',$2::uuid)`, fixture.LibraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,md5($2)||md5($2||'token'),md5($2)||md5($2||'csrf'),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '1 hour') RETURNING session_id::text`, fixture.UserID, suffix).Scan(&fixture.SessionID); err != nil {
		t.Fatal(err)
	}
	var providerID, definitionDigest, policyID string
	providerKey := "search-result-scale-provider." + suffix
	spaceKey := "search-result-scale-space." + suffix
	spaceDigest := sha256.Sum256([]byte("search-result-scale-space:" + suffix))
	definitionDigest = hex.EncodeToString(spaceDigest[:])
	providerDefinition := ProviderDefinition{Key: providerKey, Kind: ProviderOpenCLIP, DisplayName: "Scale provider " + suffix, ConfigDigest: strings.Repeat("1", 64), Capabilities: json.RawMessage(`{}`)}
	spaceDefinition := SpaceDefinition{ProviderKey: providerKey, Key: spaceKey, Version: 1, DisplayName: "Scale space " + suffix, ModelID: "scale-model", ModelRevision: "scale-revision", Dimension: dimension, NativeDimension: dimension, AdapterContract: "scale-v1", PreprocessingDigest: strings.Repeat("2", 64), InputRecipeKey: "catalogue", InputFormatKey: "jpeg", DefinitionDigest: definitionDigest}
	manifestDigest, err := DefinitionSetDigest([]ProviderDefinition{providerDefinition}, []SpaceDefinition{spaceDefinition})
	if err != nil {
		t.Fatal(err)
	}
	var manifestGeneration int64
	if err := tx.QueryRow(ctx, `SELECT embedding_manifest_generation+1 FROM carlina.installation WHERE singleton FOR UPDATE`).Scan(&manifestGeneration); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.installation SET embedding_manifest_generation=$1,embedding_manifest_digest=$2 WHERE singleton`, manifestGeneration, manifestDigest); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.embedding_provider_profiles(provider_key,kind,display_name,config_digest,capabilities,state,last_probe_at,last_probe_status) VALUES($1,'openclip',$2,repeat('1',64),'{}','active',clock_timestamp(),'ok') RETURNING provider_id::text`, providerKey, "Scale provider "+suffix).Scan(&providerID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.embedding_spaces(provider_id,space_key,version,display_name,model_id,model_revision,dimension,native_dimension,adapter_contract,preprocessing_digest,input_recipe_key,input_format_key,definition_digest,state) VALUES($1::uuid,$2,1,$3,'scale-model','scale-revision',$4,$4,'scale-v1',repeat('2',64),'catalogue','jpeg',$5,'active') RETURNING space_id::text`, providerID, spaceKey, "Scale space "+suffix, dimension, definitionDigest).Scan(&fixture.SpaceID); err != nil {
		t.Fatal(err)
	}
	var policyBindingID, policyBindingDigest string
	var policyBindingGeneration int64
	if err := tx.QueryRow(ctx, `SELECT state.policy_id::text,state.current_binding_id::text,state.generation,state.policy_definition_digest FROM carlina.library_derivative_policy_states AS state WHERE state.library_id=$1::uuid`, fixture.LibraryID).Scan(&policyID, &policyBindingID, &policyBindingGeneration, &policyBindingDigest); err != nil {
		t.Fatal(err)
	}
	// This synthetic query-plan corpus bypasses publication triggers because it
	// does not run the worker pipeline. It still stores current fact and member
	// identities with exact input, revision, policy, job, and lease witnesses.
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = 'replica'`); err != nil {
		t.Fatalf("enter synthetic query-plan fixture mode: %v", err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.embedding_runs(library_id,space_id,derivative_policy_id,derivative_policy_binding_id,derivative_policy_binding_generation,derivative_policy_definition_digest,dimension,generation,state,enumeration_complete,targets_snapshotted_at,total_items,succeeded_items,finished_at,created_by) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,$6,$7,1,'ready',true,clock_timestamp(),$8,$8,clock_timestamp(),$9::uuid) RETURNING run_id::text`, fixture.LibraryID, fixture.SpaceID, policyID, policyBindingID, policyBindingGeneration, policyBindingDigest, dimension, count, fixture.UserID).Scan(&fixture.RunID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE search_result_scale_ids(n integer PRIMARY KEY,asset_id uuid NOT NULL,revision_id uuid NOT NULL,inspect_job_id uuid NOT NULL,embedding_job_id uuid NOT NULL,lease_token uuid NOT NULL,fact_id uuid NOT NULL) ON COMMIT DROP`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO search_result_scale_ids SELECT n,gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),gen_random_uuid() FROM generate_series(1,$1::integer) AS n`, count); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.jobs(job_id,queue,kind,state,result,finished_at) SELECT inspect_job_id,'media','media.inspect','succeeded','{}'::jsonb,clock_timestamp() FROM search_result_scale_ids`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.jobs(job_id,queue,kind,state,result,finished_at) SELECT embedding_job_id,'embedding','embedding.asset','succeeded','{"embedded":true}'::jsonb,clock_timestamp() FROM search_result_scale_ids`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'original',$3,repeat('a',64),128,'image/jpeg')`, fixture.LibraryID, storeID, "search-result-scale/"+suffix+"/original.jpg"); err != nil {
		t.Fatal(err)
	}
	var blobID string
	if err := tx.QueryRow(ctx, `SELECT blob_id::text FROM carlina.blobs WHERE library_id=$1::uuid AND store_id=$2::uuid ORDER BY created_at DESC LIMIT 1`, fixture.LibraryID, storeID).Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.assets(asset_id,library_id) SELECT asset_id,$1::uuid FROM search_result_scale_ids`, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.asset_revisions(revision_id,asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) SELECT revision_id,asset_id,$1::uuid,$2::uuid,1,'search-scale-'||n||'.jpg','image/jpeg',128,repeat('a',64),'ready',32,24,32,24,1,'search-scale-v1',clock_timestamp(),inspect_job_id FROM search_result_scale_ids`, fixture.LibraryID, blobID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.assets AS asset SET current_revision_id=ids.revision_id FROM search_result_scale_ids AS ids WHERE asset.asset_id=ids.asset_id`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.embedding_run_items(run_id,library_id,space_id,generation_token,asset_id,revision_id,job_id,state,finished_at,input_sha256,input_byte_length,input_focal_revision,processing_eligible) SELECT $1::uuid,$2::uuid,$3::uuid,run.generation_token,ids.asset_id,ids.revision_id,ids.embedding_job_id,'succeeded',clock_timestamp(),repeat('a',64),128,asset.focal_revision,true FROM search_result_scale_ids AS ids JOIN carlina.embedding_runs AS run ON run.run_id=$1::uuid JOIN carlina.assets AS asset ON asset.asset_id=ids.asset_id`, fixture.RunID, fixture.LibraryID, fixture.SpaceID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.embedding_facts(fact_id,library_id,space_id,asset_id,revision_id,dimension,embedding,input_sha256,input_byte_length,origin_focal_revision,origin_run_id,origin_job_id,origin_lease_token,origin_runtime_generation,origin_actor_id,origin_processing_scope,provider_config_digest,derivative_policy_id,derivative_policy_binding_id,derivative_policy_binding_generation,derivative_policy_definition_digest) SELECT ids.fact_id,$1::uuid,$2::uuid,ids.asset_id,ids.revision_id,$3,$4::vector,repeat('a',64),128,asset.focal_revision,$5::uuid,ids.embedding_job_id,ids.lease_token,0,$6::uuid,jsonb_build_object('fixture','synthetic-managed-local-query-plan'),repeat('1',64),$7::uuid,$8::uuid,$9,$10 FROM search_result_scale_ids AS ids JOIN carlina.assets AS asset ON asset.asset_id=ids.asset_id`, fixture.LibraryID, fixture.SpaceID, dimension, searchResultScaleVectorLiteralN(dimension), fixture.RunID, fixture.UserID, policyID, policyBindingID, policyBindingGeneration, policyBindingDigest); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.asset_embeddings(run_id,library_id,space_id,asset_id,revision_id,dimension,fact_id,publication_job_id,publication_lease_token,publication_runtime_generation,input_sha256,input_byte_length,input_focal_revision) SELECT $1::uuid,$2::uuid,$3::uuid,ids.asset_id,ids.revision_id,$4,ids.fact_id,ids.embedding_job_id,ids.lease_token,0,repeat('a',64),128,asset.focal_revision FROM search_result_scale_ids AS ids JOIN carlina.assets AS asset ON asset.asset_id=ids.asset_id`, fixture.RunID, fixture.LibraryID, fixture.SpaceID, dimension); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.library_embedding_bindings(library_id,run_id,space_id,activated_by) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid)`, fixture.LibraryID, fixture.RunID, fixture.SpaceID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = 'origin'`); err != nil {
		t.Fatalf("leave synthetic query-plan fixture mode: %v", err)
	}
	// A new database has no statistics, and without them the check below runs
	// for many minutes.
	if _, err := tx.Exec(ctx, "ANALYZE"); err != nil {
		t.Fatalf("analyze the corpus: %v", err)
	}
	var consistentCount int
	if err := tx.QueryRow(ctx, `
		SELECT count(*)
		FROM carlina.asset_embeddings AS member
		JOIN carlina.embedding_facts AS fact
		  ON fact.fact_id=member.fact_id AND fact.library_id=member.library_id
		 AND fact.space_id=member.space_id AND fact.asset_id=member.asset_id
		 AND fact.revision_id=member.revision_id AND fact.dimension=member.dimension
		 AND fact.input_sha256=member.input_sha256 AND fact.input_byte_length=member.input_byte_length
		JOIN carlina.embedding_spaces AS space
		  ON space.space_id=member.space_id AND space.dimension=member.dimension
		JOIN carlina.embedding_runs AS run
		  ON run.run_id=member.run_id AND run.library_id=member.library_id
		 AND run.space_id=member.space_id AND run.derivative_policy_id=fact.derivative_policy_id
		 AND run.derivative_policy_binding_id=fact.derivative_policy_binding_id
		 AND run.derivative_policy_binding_generation=fact.derivative_policy_binding_generation
		 AND run.derivative_policy_definition_digest=fact.derivative_policy_definition_digest
		JOIN carlina.library_derivative_policy_bindings AS policy_binding
		  ON policy_binding.binding_id=fact.derivative_policy_binding_id
		 AND policy_binding.library_id=fact.library_id
		 AND policy_binding.generation=fact.derivative_policy_binding_generation
		 AND policy_binding.policy_id=fact.derivative_policy_id
		 AND policy_binding.policy_definition_digest=fact.derivative_policy_definition_digest
		JOIN carlina.library_embedding_bindings AS binding
		  ON binding.library_id=member.library_id AND binding.run_id=member.run_id
		 AND binding.space_id=member.space_id
		JOIN carlina.embedding_run_items AS item
		  ON item.run_id=member.run_id AND item.library_id=member.library_id
		 AND item.space_id=member.space_id AND item.asset_id=member.asset_id
		 AND item.revision_id=member.revision_id AND item.job_id=member.publication_job_id
		 AND item.input_sha256=member.input_sha256
		 AND item.input_byte_length=member.input_byte_length
		 AND item.input_focal_revision=member.input_focal_revision
		JOIN carlina.assets AS asset
		  ON asset.asset_id=member.asset_id AND asset.library_id=member.library_id
		 AND asset.current_revision_id=member.revision_id
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id=member.revision_id AND revision.asset_id=member.asset_id
		 AND revision.library_id=member.library_id AND revision.state='ready'
		JOIN carlina.blobs AS blob
		  ON blob.blob_id=revision.blob_id AND blob.library_id=revision.library_id
		 AND blob.state='available' AND blob.purpose='original'
		JOIN carlina.jobs AS job ON job.job_id=member.publication_job_id
		WHERE member.run_id=$1::uuid AND fact.origin_run_id=member.run_id
		  AND fact.origin_job_id=member.publication_job_id
		  AND fact.origin_lease_token=member.publication_lease_token
		  AND fact.origin_actor_id=$2::uuid AND job.queue='embedding'
		  AND job.kind='embedding.asset'`, fixture.RunID, fixture.UserID).Scan(&consistentCount); err != nil {
		t.Fatal(err)
	}
	if consistentCount != count {
		t.Fatalf("synthetic current fact/member provenance matched %d rows, want %d", consistentCount, count)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func searchResultScaleVectorLiteral() string {
	return searchResultScaleVectorLiteralN(searchResultScaleDimension)
}

func searchResultScaleVectorLiteralN(dimension int) string {
	values := make([]string, dimension)
	values[0] = "1"
	for index := 1; index < len(values); index++ {
		values[index] = "0"
	}
	return "[" + strings.Join(values, ",") + "]"
}

func searchResultScaleCandidateSQL() string {
	return `
		SELECT embedding.asset_id::text, embedding.revision_id::text, embedding.library_id::text,
			library.name, revision.source_filename, revision.width, revision.height, revision.captured_at,
			asset.focal_x, asset.focal_y, 1-(fact.embedding <=> $5::vector) AS similarity
		FROM carlina.asset_embeddings AS embedding
		JOIN carlina.embedding_facts AS fact ON fact.fact_id=embedding.fact_id
		JOIN carlina.library_embedding_bindings AS binding ON binding.library_id=embedding.library_id AND binding.run_id=embedding.run_id AND binding.space_id=embedding.space_id
		JOIN carlina.embedding_runs AS run ON run.run_id=embedding.run_id AND run.state IN ('ready','ready_partial')
		JOIN carlina.assets AS asset ON asset.asset_id=embedding.asset_id AND asset.library_id=embedding.library_id AND asset.current_revision_id=embedding.revision_id AND asset.state='active'
		` + embeddingRevisionJoinSQL + `
		JOIN carlina.blobs AS current_revision_blob ON current_revision_blob.blob_id=revision.blob_id AND current_revision_blob.library_id=revision.library_id AND current_revision_blob.state='available'
		JOIN carlina.libraries AS library ON library.library_id=embedding.library_id
		LEFT JOIN carlina.library_memberships AS membership ON membership.library_id=embedding.library_id AND membership.user_id=$1::uuid AND membership.state='active'
		JOIN carlina.users AS actor ON actor.user_id=$1::uuid AND actor.state='active'
		WHERE embedding.library_id=$2::uuid AND embedding.run_id=$3::uuid AND embedding.space_id=$4::uuid
		  AND (actor.system_role='admin' OR membership.user_id IS NOT NULL) AND ` + access.CurrentAssetSourceVisibilitySQL + `
		ORDER BY fact.embedding <=> $5::vector, embedding.asset_id LIMIT $6`
}

func explainSearchResultScale(t *testing.T, ctx context.Context, p *pgxpool.Pool, statement string, args ...any) map[string]any {
	t.Helper()
	tx, err := p.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var raw []byte
	if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, SETTINGS, FORMAT JSON) "+statement, args...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var documents []map[string]any
	if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
		t.Fatalf("decode plan: %v (%s)", err, raw)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	plan, _ := documents[0]["Plan"].(map[string]any)
	planningMS, _ := documents[0]["Planning Time"].(float64)
	executionMS, _ := documents[0]["Execution Time"].(float64)
	actualRows, _ := plan["Actual Rows"].(float64)
	sharedHits, _ := plan["Shared Hit Blocks"].(float64)
	sharedReads, _ := plan["Shared Read Blocks"].(float64)
	tempReads, _ := plan["Temp Read Blocks"].(float64)
	tempWrites, _ := plan["Temp Written Blocks"].(float64)
	t.Logf("search-result 140k plan: planning_ms=%.3f execution_ms=%.3f root=%s actual_rows=%.0f shared_hit=%0.f shared_read=%0.f temp_read=%0.f temp_written=%0.f", planningMS, executionMS, plan["Node Type"], actualRows, sharedHits, sharedReads, tempReads, tempWrites)
	return documents[0]
}

func assertSearchResultScalePlan(t *testing.T, name string, document map[string]any, maximumRows int) {
	t.Helper()
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"Planning Time", "Execution Time", "Plan"} {
		if _, exists := document[key]; !exists {
			t.Fatalf("%s plan omitted %q: %s", name, key, raw)
		}
	}
	if strings.Contains(strings.ToLower(string(raw)), "offset") || strings.Contains(strings.ToLower(string(raw)), "derivative") || strings.Contains(strings.ToLower(string(raw)), "history") {
		t.Fatalf("%s plan widened beyond bounded result path: %s", name, raw)
	}
	limitRows, limitNodes := searchResultScaleLimitRows(document["Plan"])
	if limitNodes == 0 {
		t.Fatalf("%s plan omitted a Limit frontier: %s", name, raw)
	}
	if limitRows > float64(maximumRows) {
		t.Fatalf("%s Limit frontier returned %.0f rows, want <=%d: %s", name, limitRows, maximumRows, raw)
	}
}

func searchResultScaleLimitRows(node any) (float64, int) {
	object, ok := node.(map[string]any)
	if !ok {
		return 0, 0
	}
	rows, nodes := 0.0, 0
	if object["Node Type"] == "Limit" {
		if value, ok := object["Actual Rows"].(float64); ok && value > rows {
			rows = value
		}
		nodes++
	}
	if plans, ok := object["Plans"].([]any); ok {
		for _, child := range plans {
			childRows, childNodes := searchResultScaleLimitRows(child)
			if childRows > rows {
				rows = childRows
			}
			nodes += childNodes
		}
	}
	return rows, nodes
}
