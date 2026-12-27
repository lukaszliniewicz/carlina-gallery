//go:build integration

package search

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// TestTheDatabaseGuardsVectors writes past the repository: a published vector
// cannot be changed or deleted, a run keeps its model, and nothing counts as done
// without a vector.
func TestTheDatabaseGuardsVectors(t *testing.T) {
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
	suffix := "guards"
	fixture := insertEmbeddingFixture(t, ctx, pool, suffix)
	spaceID := insertTestSpace(t, ctx, pool, repository, suffix)
	run := buildEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, false)
	_, err = pool.Exec(ctx, `UPDATE carlina.embedding_runs SET generation = generation + 1 WHERE run_id = $1::uuid`, run.ID)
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
	_, err = pool.Exec(ctx, `
		INSERT INTO carlina.asset_embeddings (run_id, library_id, space_id, asset_id, revision_id, dimension, fact_id, publication_job_id, publication_lease_token)
		SELECT $1::uuid, library_id, space_id, asset_id, revision_id, dimension, fact_id, $3::uuid, gen_random_uuid()
		FROM carlina.embedding_facts WHERE revision_id = $2::uuid`,
		pendingRun.ID, pendingPayload.RevisionID, pendingJobs[0].ID)
	assertSearchResultSQLState(t, err, "23514")
	_, err = pool.Exec(ctx, `
		UPDATE carlina.jobs SET state='succeeded', result='{"embedded":true}'::jsonb
		WHERE job_id=$1::uuid
	`, pendingJobs[0].ID)
	assertSearchResultSQLState(t, err, "23514")

	if _, err := repository.PurgeRun(ctx, fixture.UserID, run.ID, "guards-purge"); err != nil {
		t.Fatal(err)
	}
	purgeJob, found, err := jobRepository.Claim(ctx, Queue, "guards-purger")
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

func insertTestSpace(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, suffix string,
) string {
	t.Helper()
	provider := ProviderDefinition{Key: "provider." + suffix, Kind: ProviderOpenCLIP,
		DisplayName: "Test provider", ConfigDigest: strings.Repeat("a", 64), Capabilities: json.RawMessage(`{"image":true,"text":true}`)}
	space := SpaceDefinition{ProviderKey: provider.Key, Key: "space." + suffix, Version: 1,
		DisplayName: "Test space", ModelID: "test-model", ModelRevision: "test-v1",
		Dimension: 128, NativeDimension: 128, AdapterContract: "test-v1", PreprocessingDigest: strings.Repeat("b", 64),
		InputRecipeKey: "catalogue", InputFormatKey: "jpeg", DefinitionDigest: hexDigest("space:" + suffix)}
	spaces, err := saveTestProviders(ctx, repository, []ProviderDefinition{provider}, []SpaceDefinition{space})
	if err != nil || len(spaces) != 1 {
		t.Fatalf("saveTestProviders() = %+v, %v", spaces, err)
	}
	if err := repository.RecordSpaceProbe(ctx, spaces[0].ID, provider.ConfigDigest, spaces[0].DefinitionDigest, ""); err != nil {
		t.Fatal(err)
	}
	return spaces[0].ID
}
