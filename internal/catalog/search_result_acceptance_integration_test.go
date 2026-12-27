//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// TestSearchResultPagePostgreSQLAcceptance exercises the public catalog side
// of an opaque semantic result. The catalog receives only the actor-bound
// result ID/digest and still rechecks current revision, blob, membership, and
// source authority on every page and continuation.
func TestSearchResultPagePostgreSQLAcceptance(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	p, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 10, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "search.result.catalog." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, p, suffix, storeKey)
	actorSession := insertCatalogSearchResultSession(t, ctx, p, fixture.UserID, suffix)
	resultID, selectorDigest := insertCatalogSearchResultSnapshot(t, ctx, p, fixture, actorSession, suffix)
	browser, err := NewBrowserCatalogWithOptions(p, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	scope := SearchResultPageScope{ResultID: resultID, UserID: fixture.UserID, SessionID: actorSession, SelectorDigest: selectorDigest}

	first, err := catalogSearchResultPage(t, ctx, p, browser, scope, "", 1)
	if err != nil {
		t.Fatalf("first SearchResultPageInTransaction() error = %v", err)
	}
	if len(first.Items) != 1 || first.NextCursor == "" {
		t.Fatalf("first search result page = %+v, want one item and continuation", first)
	}
	second, err := catalogSearchResultPage(t, ctx, p, browser, scope, first.NextCursor, 1)
	if err != nil {
		t.Fatalf("continuation SearchResultPageInTransaction() error = %v", err)
	}
	if len(second.Items) != 1 || second.Items[0].AssetID == first.Items[0].AssetID || second.NextCursor != "" {
		t.Fatalf("continuation page = %+v, want remaining item and no cursor", second)
	}
	if strings.Contains(first.NextCursor, fixture.ManagedAssetID) || strings.Contains(first.NextCursor, "model") || strings.Contains(first.NextCursor, "score") {
		t.Fatalf("cursor visibly contains private result identity: %q", first.NextCursor)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(first.NextCursor)
	if err != nil {
		t.Fatal(err)
	}
	var cursorFields map[string]json.RawMessage
	if err := json.Unmarshal(decoded, &cursorFields); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"asset", "rank", "model", "score", "vector"} {
		if _, exists := cursorFields[forbidden]; exists {
			t.Fatalf("cursor contains forbidden field %q: %s", forbidden, decoded)
		}
	}
	if _, err := catalogSearchResultPage(t, ctx, p, browser, scope, first.NextCursor+"x", 1); !errors.Is(err, ErrInvalidTimelineQuery) {
		t.Fatalf("tampered cursor error = %v, want ErrInvalidTimelineQuery", err)
	}
	foreignScope := scope
	foreignScope.SelectorDigest = strings.Repeat("f", 64)
	if _, err := catalogSearchResultPage(t, ctx, p, browser, foreignScope, first.NextCursor, 1); !errors.Is(err, ErrInvalidTimelineQuery) {
		t.Fatalf("scope-rebound cursor error = %v, want ErrInvalidTimelineQuery", err)
	}

	// The saved ranked item is not a media authorization. Current asset state,
	// current revision, and current blob authority are independently checked.
	mustCatalogVisibilityFixtureExec(t, ctx, p, `UPDATE carlina.assets SET state='trashed', trashed_at=clock_timestamp() WHERE asset_id=$1::uuid`, fixture.ManagedAssetID)
	page, err := catalogSearchResultPage(t, ctx, p, browser, scope, "", 1)
	if err != nil || len(page.Items) != 1 || page.Items[0].AssetID != fixture.SourceAssetID || page.NextCursor != "" {
		t.Fatalf("hidden first result page = %+v, %v; want ordinal 2 immediately and no cursor", page, err)
	}
	page, err = catalogSearchResultPage(t, ctx, p, browser, scope, "", 200)
	if err != nil || len(page.Items) != 1 || page.Items[0].AssetID != fixture.SourceAssetID {
		t.Fatalf("disabled managed asset page = %+v, %v; want source item only", page, err)
	}
	mustCatalogVisibilityFixtureExec(t, ctx, p, `UPDATE carlina.assets SET state='active', trashed_at=NULL WHERE asset_id=$1::uuid`, fixture.ManagedAssetID)
	mustCatalogVisibilityFixtureExec(t, ctx, p, `UPDATE carlina.source_objects SET state='missing', missing_at=clock_timestamp() WHERE source_object_id=$1::uuid`, fixture.SourceObjectID)
	page, err = catalogSearchResultPage(t, ctx, p, browser, scope, "", 200)
	if err != nil || len(page.Items) != 1 || page.Items[0].AssetID != fixture.ManagedAssetID {
		t.Fatalf("revoked source page = %+v, %v; want managed item only", page, err)
	}
	mustCatalogVisibilityFixtureExec(t, ctx, p, `UPDATE carlina.source_objects SET state='active', missing_at=NULL WHERE source_object_id=$1::uuid`, fixture.SourceObjectID)
	mustCatalogVisibilityFixtureExec(t, ctx, p, `UPDATE carlina.blobs SET state='deleting' WHERE blob_id=(SELECT blob_id FROM carlina.asset_revisions WHERE revision_id=$1::uuid)`, fixture.ManagedRevisionID)
	page, err = catalogSearchResultPage(t, ctx, p, browser, scope, "", 200)
	if err != nil || len(page.Items) != 1 || page.Items[0].AssetID != fixture.SourceAssetID {
		t.Fatalf("missing managed blob page = %+v, %v; want source item only", page, err)
	}

	// Direct DML cannot mutate or truncate the private result snapshot.
	for _, statement := range []string{
		`UPDATE carlina.search_result_scopes SET selector_digest=selector_digest WHERE result_id=$1::uuid`,
		`UPDATE carlina.search_result_scope_bindings SET library_id=library_id WHERE result_id=$1::uuid`,
		`UPDATE carlina.search_result_scope_items SET ordinal=ordinal WHERE result_id=$1::uuid`,
	} {
		_, updateErr := p.Exec(ctx, statement, resultID)
		assertCatalogSearchResultSQLState(t, updateErr, "55000")
	}
	_, err = p.Exec(ctx, `TRUNCATE carlina.search_result_scope_items`)
	assertCatalogSearchResultSQLState(t, err, "55000")
}

func catalogSearchResultPage(t *testing.T, ctx context.Context, p *pgxpool.Pool, browser *BrowserCatalog, scope SearchResultPageScope, cursor string, limit int) (TimelinePage, error) {
	t.Helper()
	tx, err := p.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return TimelinePage{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	page, err := browser.SearchResultPageInTransaction(ctx, tx, scope, cursor, limit)
	if err != nil {
		return TimelinePage{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return TimelinePage{}, err
	}
	return page, nil
}

func insertCatalogSearchResultSession(t *testing.T, ctx context.Context, p *pgxpool.Pool, userID, suffix string) string {
	t.Helper()
	token := sha256.Sum256([]byte("catalog-search-result-session:" + suffix))
	var sessionID string
	if err := p.QueryRow(ctx, `
		INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at)
		VALUES($1::uuid,$2,$3,1,clock_timestamp()+interval '30 minutes',clock_timestamp()+interval '1 hour')
		RETURNING session_id::text
	`, userID, hex.EncodeToString(token[:]), strings.Repeat("a", 64)).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return sessionID
}

func insertCatalogSearchResultSnapshot(t *testing.T, ctx context.Context, p *pgxpool.Pool, fixture catalogSourceVisibilityFixture, sessionID, suffix string) (string, string) {
	t.Helper()
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	digest := sha256.Sum256([]byte("catalog-search-result-space:" + suffix))
	definitionDigest := hex.EncodeToString(digest[:])
	var providerID, providerConfigDigest, spaceID, runID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.embedding_provider_profiles(provider_key,kind,display_name,config_digest,capabilities,state,last_probe_at,last_probe_status)
		VALUES($1,'openclip',$2,repeat('1',64),'{}','active',clock_timestamp(),'ok') RETURNING provider_id::text, config_digest::text
	`, "catalog-search-provider."+suffix, "Catalog search provider "+suffix).Scan(&providerID, &providerConfigDigest); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.embedding_spaces(provider_id,space_key,version,display_name,model_id,model_revision,dimension,native_dimension,adapter_contract,preprocessing_digest,input_recipe_key,input_format_key,definition_digest,state)
		VALUES($1::uuid,$2,1,$3,'catalog-search-model','catalog-search-revision',128,128,'catalog-search-v1',repeat('2',64),'catalogue','jpeg',$4,'active') RETURNING space_id::text
	`, providerID, "catalog-search-space."+suffix, "Catalog search space "+suffix, definitionDigest).Scan(&spaceID); err != nil {
		t.Fatal(err)
	}
	var generation int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(max(generation),0)+1 FROM carlina.embedding_runs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	var policyBindingID, policyDefinitionDigest string
	var policyBindingGeneration int64
	if err := tx.QueryRow(ctx, `
		SELECT binding_id::text, generation, policy_definition_digest
		FROM carlina.library_derivative_policy_executable_current
		WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(
		&policyBindingID, &policyBindingGeneration, &policyDefinitionDigest); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.embedding_runs(
			library_id,space_id,derivative_policy_id,derivative_policy_binding_id,
			derivative_policy_binding_generation,derivative_policy_definition_digest,
			dimension,generation,state,enumeration_complete,targets_snapshotted_at,total_items,created_by,
			processing_scope_version,allow_managed,disclosure_approved,processing_provider_config_digest)
		VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,$6,128,$7,'building',true,clock_timestamp(),2,$8::uuid,1,true,true,$9)
		RETURNING run_id::text
	`, fixture.LibraryID, spaceID, fixture.PolicyID, policyBindingID, policyBindingGeneration,
		policyDefinitionDigest, generation, fixture.UserID, providerConfigDigest).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	// This fixture exercises result reads rather than an embedding worker, but
	// its synthetic publication must still capture the current immutable scope.
	var sourceBindingID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.embedding_run_source_scopes(
			run_id,library_id,source_binding_id,authority_revision,selection_policy_id,
			selection_generation,processing_generation,processing_policy_id)
		SELECT $1::uuid,binding.library_id,binding.source_binding_id,binding.authority_revision,
			binding.active_policy_id,binding.selection_generation,COALESCE(head.generation,0),head.active_policy_id
		FROM carlina.source_assets AS source_asset
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id=source_asset.source_binding_id AND binding.library_id=source_asset.library_id
		LEFT JOIN carlina.source_processing_bindings AS head
		  ON head.source_binding_id=binding.source_binding_id AND head.purpose='embedding'
		WHERE source_asset.asset_id=$2::uuid AND source_asset.library_id=$3::uuid
		RETURNING source_binding_id::text`, runID, fixture.SourceAssetID, fixture.LibraryID).Scan(&sourceBindingID); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct{ assetID, revisionID, sourceBindingID string }{
		{fixture.ManagedAssetID, fixture.ManagedRevisionID, ""},
		{fixture.SourceAssetID, fixture.SourceRevisionID, sourceBindingID},
	} {
		var jobID, leaseToken string
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.jobs(
				queue,kind,state,result,lease_owner,lease_token,lease_expires_at,started_at)
			VALUES('embedding','embedding.asset','running','{}'::jsonb,'catalog-search-fixture',gen_random_uuid(),clock_timestamp()+interval '5 minutes',clock_timestamp())
			RETURNING job_id::text, lease_token::text`).Scan(&jobID, &leaseToken); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO carlina.embedding_run_items(
				run_id,library_id,space_id,generation_token,asset_id,revision_id,job_id,state,
				source_attachment_generation,processing_source_binding_id,processing_eligible,input_sha256,input_byte_length,input_focal_revision)
			SELECT run.run_id,run.library_id,run.space_id,run.generation_token,asset.asset_id,$5::uuid,$6::uuid,'running',
				asset.source_attachment_generation,NULLIF($7::text,'')::uuid,true,revision.sha256,revision.byte_length,asset.focal_revision
			FROM carlina.embedding_runs AS run
			JOIN carlina.assets AS asset ON asset.asset_id=$4::uuid AND asset.library_id=run.library_id
 JOIN carlina.asset_revisions revision ON revision.revision_id=$5::uuid AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id
			WHERE run.run_id=$1::uuid AND run.library_id=$2::uuid AND run.space_id=$3::uuid`,
			runID, fixture.LibraryID, spaceID, item.assetID, item.revisionID, jobID, item.sourceBindingID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `WITH fact AS(INSERT INTO carlina.embedding_facts(library_id,space_id,asset_id,revision_id,dimension,embedding,input_sha256,input_byte_length,origin_focal_revision,
 origin_run_id,origin_job_id,origin_lease_token,origin_runtime_generation,provider_config_digest,derivative_policy_id,derivative_policy_binding_id,derivative_policy_binding_generation,derivative_policy_definition_digest,origin_actor_id,origin_processing_scope)
 SELECT item.library_id,item.space_id,item.asset_id,item.revision_id,run.dimension,$3::vector,item.input_sha256,item.input_byte_length,item.input_focal_revision,
 item.run_id,item.job_id,$4::uuid,installation.runtime_configuration_activation_generation,provider.config_digest,
 run.derivative_policy_id,run.derivative_policy_binding_id,run.derivative_policy_binding_generation,run.derivative_policy_definition_digest,run.created_by,carlina.embedding_fact_processing_origin(item.run_id,item.asset_id)
 FROM carlina.embedding_run_items item JOIN carlina.embedding_runs run ON run.run_id=item.run_id
 JOIN carlina.embedding_spaces space ON space.space_id=item.space_id JOIN carlina.embedding_provider_profiles provider ON provider.provider_id=space.provider_id CROSS JOIN carlina.installation installation
 WHERE item.run_id=$1::uuid AND item.asset_id=$2::uuid AND installation.singleton RETURNING *)
 INSERT INTO carlina.asset_embeddings(run_id,library_id,space_id,asset_id,revision_id,dimension,fact_id,publication_job_id,publication_lease_token,publication_runtime_generation,input_sha256,input_byte_length,input_focal_revision)
 SELECT origin_run_id,library_id,space_id,asset_id,revision_id,dimension,fact_id,origin_job_id,origin_lease_token,origin_runtime_generation,input_sha256,input_byte_length,origin_focal_revision FROM fact`, runID, item.assetID, catalogSearchVectorLiteral(), leaseToken); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE carlina.embedding_run_items
			SET state='succeeded', finished_at=clock_timestamp(), updated_at=clock_timestamp()
			WHERE run_id=$1::uuid AND asset_id=$2::uuid AND revision_id=$3::uuid`, runID, item.assetID, item.revisionID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE carlina.jobs
			SET state='succeeded', result='{"embedded":"true"}'::jsonb,
				lease_owner=NULL, lease_token=NULL, lease_expires_at=NULL,
				finished_at=clock_timestamp(), updated_at=clock_timestamp()
			WHERE job_id=$1::uuid`, jobID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.embedding_runs
		SET state='ready', succeeded_items=2, finished_at=clock_timestamp(), updated_at=clock_timestamp()
		WHERE run_id=$1::uuid`, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.library_embedding_bindings(library_id,run_id,space_id,activated_by) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid)`, fixture.LibraryID, runID, spaceID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	selectorDigest := strings.Repeat("4", 64)
	var resultID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.search_result_scopes(selector_digest,activation_generation,user_id,session_id,created_at,expires_at)
		VALUES($1,1,$2::uuid,$3::uuid,clock_timestamp(),clock_timestamp()+interval '5 minutes') RETURNING result_id::text
	`, selectorDigest, fixture.UserID, sessionID).Scan(&resultID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.search_result_scope_bindings(result_id,library_id,run_id,space_id,provider_id,provider_config_digest,space_definition_digest) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6,$7)`, resultID, fixture.LibraryID, runID, spaceID, providerID, providerConfigDigest, definitionDigest); err != nil {
		t.Fatal(err)
	}
	for ordinal, item := range []struct{ assetID, revisionID string }{{fixture.ManagedAssetID, fixture.ManagedRevisionID}, {fixture.SourceAssetID, fixture.SourceRevisionID}} {
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.search_result_scope_items(result_id,ordinal,asset_id,revision_id,library_id,run_id,space_id) VALUES($1::uuid,$2,$3::uuid,$4::uuid,$5::uuid,$6::uuid,$7::uuid)`, resultID, ordinal+1, item.assetID, item.revisionID, fixture.LibraryID, runID, spaceID); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return resultID, selectorDigest
}

func catalogSearchVectorLiteral() string {
	values := make([]string, 128)
	values[0] = "1"
	for i := 1; i < len(values); i++ {
		values[i] = "0"
	}
	return "[" + strings.Join(values, ",") + "]"
}

func assertCatalogSearchResultSQLState(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("SQL operation succeeded, want SQLSTATE %s", want)
	}
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) || postgresError.Code != want {
		t.Fatalf("SQL error = %v, want SQLSTATE %s", err, want)
	}
}
