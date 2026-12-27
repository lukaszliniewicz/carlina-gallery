//go:build integration && scale

package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

const (
	sharedExactQueryPlanCount     = 10_000
	sharedExactQueryPlanDimension = 768
)

// TestSharedExactQueryPlan10k is a disposable real-PostgreSQL structural
// regression for the exact search. The one-hot vector exists only to exercise
// query shape; timings are diagnostic and make no retrieval, WAL, storage, or
// model-throughput claim.
func TestSharedExactQueryPlan10k(t *testing.T) {
	if os.Getenv("CARLINA_SEARCH_QUERY_PLAN_10K") != "1" {
		t.Skip("CARLINA_SEARCH_QUERY_PLAN_10K=1 is required for the 10k exact-query plan gate")
	}
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	tracer := &sharedExactQueryTracer{}
	p, err := openSharedExactQueryPlanPool(ctx, databaseURL, tracer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	fixture := seedSearchResultScaleCorpusN(t, ctx, p, sharedExactQueryPlanCount, sharedExactQueryPlanDimension)
	for _, relation := range []string{
		"assets", "asset_revisions", "blobs", "embedding_facts", "asset_embeddings",
		"embedding_runs", "embedding_run_items", "library_embedding_bindings",
		"library_memberships", "jobs", "embedding_spaces", "embedding_provider_profiles",
		"libraries", "users",
	} {
		if _, err := p.Exec(ctx, "ANALYZE carlina."+relation); err != nil {
			t.Fatalf("analyze %s: %v", relation, err)
		}
	}
	var memberIsTable bool
	var memberHasPayload bool
	if err := p.QueryRow(ctx, `
		SELECT relation.relkind='r', EXISTS (
			SELECT 1 FROM pg_catalog.pg_attribute AS attribute
			WHERE attribute.attrelid=relation.oid AND attribute.attname='embedding' AND NOT attribute.attisdropped
		)
		FROM pg_catalog.pg_class AS relation
		JOIN pg_catalog.pg_namespace AS namespace ON namespace.oid=relation.relnamespace
		WHERE namespace.nspname='carlina' AND relation.relname='asset_embeddings'`,
	).Scan(&memberIsTable, &memberHasPayload); err != nil {
		t.Fatalf("inspect shared embedding member schema: %v", err)
	}
	if !memberIsTable || memberHasPayload {
		t.Fatalf("asset_embeddings must be a thin table without an embedding payload column (table=%t payload=%t)", memberIsTable, memberHasPayload)
	}
	if err := assertSharedExactPoolProfile(ctx, p, "after corpus seed"); err != nil {
		t.Fatal(err)
	}

	jobRepository, err := jobs.New(p, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(p, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := activeScope(ctx, repository, fixture.UserID, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	if scope.LibraryID != fixture.LibraryID || scope.RunID != fixture.RunID || scope.Space.ID != fixture.SpaceID || scope.Space.Dimension != sharedExactQueryPlanDimension {
		t.Fatalf("unexpected active index: library=%q run=%q space=%q dimension=%d", scope.LibraryID, scope.RunID, scope.Space.ID, scope.Space.Dimension)
	}
	expected := expectedSharedExactQueryResult(t, ctx, p, fixture.RunID)
	queryVector := make([]float32, sharedExactQueryPlanDimension)
	queryVector[0] = 1
	tracer.reset()

	transaction, err := p.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := assertSharedExactTransactionProfile(ctx, transaction, "before searchExactInTransaction", "off"); err != nil {
		_ = transaction.Rollback(ctx)
		t.Fatal(err)
	}
	started := time.Now()
	results, err := searchExactInTransaction(ctx, transaction, fixture.UserID, scope, queryVector, 1)
	elapsed := time.Since(started)
	if err != nil {
		_ = transaction.Rollback(ctx)
		t.Fatalf("searchExactInTransaction(limit=1): %v", err)
	}
	if err := assertSharedExactTransactionProfile(ctx, transaction, "inside searchExactInTransaction", "off"); err != nil {
		_ = transaction.Rollback(ctx)
		t.Fatal(err)
	}
	if len(results) != 1 || results[0] != expected {
		t.Fatalf("searchExactInTransaction() = %+v, want %+v", results, expected)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatalf("commit read-only exact-search transaction: %v", err)
	}
	if err := assertSharedExactPoolProfile(ctx, p, "after searchExactInTransaction commit"); err != nil {
		t.Fatal(err)
	}
	coreQueries := tracer.coreQueries()
	if len(coreQueries) != 1 {
		t.Fatalf("captured %d exact-search SELECTs, want one", len(coreQueries))
	}
	query := coreQueries[0]
	assertSharedExactQueryContract(t, query)
	// Test output is retained as a private VM receipt; the query contains only
	// synthetic opaque IDs and the one-hot vector, never the database URL.
	t.Logf("exact-search SELECT:\n%s", query.SQL)
	t.Logf("exact-search SELECT args: %#v", query.Args)
	plan, explained := explainSharedExactQueryPlan(t, ctx, p, query)
	assertSharedExactRevisionPlan(t, plan)
	t.Logf("shared exact 10k EXPLAIN planning_ms=%.3f execution_ms=%.3f elapsed_ms=%.3f", plan.PlanningMS, plan.ExecutionMS, explained.Seconds()*1000)
	t.Logf("shared exact 10k result latency_ms: %.3f; no timing threshold", elapsed.Seconds()*1000)
}

type sharedExactQueryTrace struct {
	SQL  string
	Args []any
}

type sharedExactQueryTracer struct {
	mu      sync.Mutex
	queries []sharedExactQueryTrace
}

var _ pgx.QueryTracer = (*sharedExactQueryTracer)(nil)

func (tracer *sharedExactQueryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if isSharedExactCoreSelect(data.SQL) {
		tracer.mu.Lock()
		tracer.queries = append(tracer.queries, sharedExactQueryTrace{SQL: data.SQL, Args: append([]any(nil), data.Args...)})
		tracer.mu.Unlock()
	}
	return ctx
}

func (*sharedExactQueryTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (tracer *sharedExactQueryTracer) reset() {
	tracer.mu.Lock()
	tracer.queries = nil
	tracer.mu.Unlock()
}

func (tracer *sharedExactQueryTracer) coreQueries() []sharedExactQueryTrace {
	tracer.mu.Lock()
	defer tracer.mu.Unlock()
	queries := make([]sharedExactQueryTrace, len(tracer.queries))
	for index, query := range tracer.queries {
		queries[index] = sharedExactQueryTrace{SQL: query.SQL, Args: append([]any(nil), query.Args...)}
	}
	return queries
}

func isSharedExactCoreSelect(statement string) bool {
	normalized := normalizedExactSQL(statement)
	return strings.HasPrefix(normalized, "select embedding.asset_id::text, embedding.revision_id::text") &&
		strings.Contains(normalized, "join carlina.embedding_facts as fact") &&
		strings.Contains(normalized, "order by fact.embedding <=> $5::vector, embedding.asset_id")
}

func openSharedExactQueryPlanPool(ctx context.Context, databaseURL string, tracer *sharedExactQueryTracer) (*pgxpool.Pool, error) {
	configuration, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, errors.New("parse PostgreSQL query-plan URL")
	}
	configuration.MaxConns = 1
	configuration.MinConns = 0
	configuration.ConnConfig.ConnectTimeout = 10 * time.Second
	if configuration.ConnConfig.RuntimeParams == nil {
		configuration.ConnConfig.RuntimeParams = make(map[string]string)
	}
	configuration.ConnConfig.RuntimeParams["application_name"] = "carlina-search-query-plan-10k"
	configuration.ConnConfig.RuntimeParams["join_collapse_limit"] = "4"
	configuration.ConnConfig.RuntimeParams["jit"] = "off"
	configuration.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctx, configuration)
	if err != nil {
		return nil, errors.New("create PostgreSQL query-plan pool")
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, errors.New("connect to PostgreSQL query-plan database")
	}
	return pool, nil
}

func expectedSharedExactQueryResult(t *testing.T, ctx context.Context, pool *pgxpool.Pool, runID string) result {
	t.Helper()
	var expected result
	err := pool.QueryRow(ctx, `
		SELECT asset_id::text, revision_id::text, library_id::text, run_id::text, space_id::text
		FROM carlina.asset_embeddings
		WHERE run_id=$1::uuid
		ORDER BY asset_id
		LIMIT 1`, runID).Scan(&expected.AssetID, &expected.RevisionID, &expected.LibraryID, &expected.RunID, &expected.SpaceID)
	if err != nil {
		t.Fatalf("read deterministic top-result witness: %v", err)
	}
	return expected
}

func assertSharedExactPoolProfile(ctx context.Context, pool *pgxpool.Pool, phase string) error {
	var jit, collapse string
	if err := pool.QueryRow(ctx, `SELECT current_setting('jit'),current_setting('join_collapse_limit')`).Scan(&jit, &collapse); err != nil {
		return fmt.Errorf("read pool profile %s: %w", phase, err)
	}
	if jit != "off" || collapse != "4" {
		return fmt.Errorf("pool profile %s is jit=%q join_collapse_limit=%q, want off and 4", phase, jit, collapse)
	}
	return nil
}

func assertSharedExactTransactionProfile(ctx context.Context, transaction pgx.Tx, phase, wantJIT string) error {
	var jit, collapse string
	if err := transaction.QueryRow(ctx, `SELECT current_setting('jit'),current_setting('join_collapse_limit')`).Scan(&jit, &collapse); err != nil {
		return fmt.Errorf("read transaction profile %s: %w", phase, err)
	}
	if jit != wantJIT || collapse != "4" {
		return fmt.Errorf("transaction profile %s is jit=%q join_collapse_limit=%q, want %q and 4", phase, jit, collapse, wantJIT)
	}
	return nil
}

func assertSharedExactQueryContract(t *testing.T, query sharedExactQueryTrace) {
	t.Helper()
	normalized := normalizedExactSQL(query.SQL)
	visibility := normalizedExactSQL(access.CurrentAssetSourceVisibilitySQL)
	if !strings.Contains(normalized, visibility) {
		t.Fatal("exact-search SELECT omitted current source visibility")
	}
	for _, predicate := range []string{
		"join carlina.embedding_facts as fact",
		"library_memberships as membership",
		"order by fact.embedding <=> $5::vector, embedding.asset_id limit $6",
	} {
		if !strings.Contains(normalized, predicate) {
			t.Fatalf("exact-search SELECT omitted %q", predicate)
		}
	}
	if strings.Contains(normalized, "offset") || strings.Contains(normalized, "derivative") || strings.Contains(normalized, "history") {
		t.Fatal("exact-search SELECT widened beyond the current bounded query path")
	}
	if len(query.Args) != 6 {
		t.Fatalf("exact-search SELECT captured %d args, want six", len(query.Args))
	}
}

func normalizedExactSQL(statement string) string {
	return strings.Join(strings.Fields(strings.ToLower(statement)), " ")
}

type sharedExactPlan struct {
	Document    map[string]any
	PlanningMS  float64
	ExecutionMS float64
}

func explainSharedExactQueryPlan(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query sharedExactQueryTrace) (sharedExactPlan, time.Duration) {
	t.Helper()
	transaction, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := assertSharedExactTransactionProfile(ctx, transaction, "inside query-plan EXPLAIN", "off"); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	var raw []byte
	if err := transaction.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, SETTINGS, FORMAT JSON) "+query.SQL, query.Args...).Scan(&raw); err != nil {
		t.Fatalf("explain actual exact-search query: %v", err)
	}
	elapsed := time.Since(started)
	var documents []map[string]any
	if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
		t.Fatalf("decode query-plan EXPLAIN JSON: %v", err)
	}
	document := documents[0]
	var plan sharedExactPlan
	plan.Document = document
	plan.PlanningMS, _ = document["Planning Time"].(float64)
	plan.ExecutionMS, _ = document["Execution Time"].(float64)
	settings, ok := document["Settings"].(map[string]any)
	if !ok || settings["jit"] != "off" || settings["join_collapse_limit"] != "4" {
		t.Fatalf("query-plan EXPLAIN settings=%v, want jit=off and join_collapse_limit=4", document["Settings"])
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatalf("commit query-plan read-only EXPLAIN transaction: %v", err)
	}
	if err := assertSharedExactPoolProfile(ctx, pool, "after EXPLAIN commit"); err != nil {
		t.Fatal(err)
	}
	return plan, elapsed
}

func assertSharedExactRevisionPlan(t *testing.T, plan sharedExactPlan) {
	t.Helper()
	root, ok := plan.Document["Plan"].(map[string]any)
	if !ok {
		t.Fatal("query-plan EXPLAIN omitted its Plan")
	}
	settings, ok := plan.Document["Settings"].(map[string]any)
	if !ok || settings["jit"] != "off" || settings["join_collapse_limit"] != "4" {
		t.Fatalf("query-plan EXPLAIN settings=%v, want jit=off and join_collapse_limit=4", plan.Document["Settings"])
	}
	indexedRevisionLookup := false
	walkSharedExactPlan(root, func(node map[string]any) {
		relation, _ := node["Relation Name"].(string)
		if relation != "asset_revisions" {
			return
		}
		nodeType, _ := node["Node Type"].(string)
		loops, _ := node["Actual Loops"].(float64)
		rows, _ := node["Actual Rows"].(float64)
		if nodeType == "Seq Scan" && loops > 1 {
			t.Errorf("query-plan EXPLAIN repeats an asset_revisions sequential scan %.0f times", loops)
		}
		if nodeType == "Index Scan" || nodeType == "Index Only Scan" || nodeType == "Bitmap Heap Scan" {
			indexedRevisionLookup = true
			if rows > 1 {
				t.Errorf("query-plan EXPLAIN indexed asset_revisions lookup returns %.2f rows per loop", rows)
			}
		}
	})
	if !indexedRevisionLookup {
		t.Fatal("query-plan EXPLAIN has no indexed asset_revisions lookup")
	}
}

func walkSharedExactPlan(node map[string]any, visit func(map[string]any)) {
	visit(node)
	plans, _ := node["Plans"].([]any)
	for _, child := range plans {
		if childNode, ok := child.(map[string]any); ok {
			walkSharedExactPlan(childNode, visit)
		}
	}
}
