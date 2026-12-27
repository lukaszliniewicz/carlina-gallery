//go:build integration

package search

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// TestSearchResultScopePostgreSQLAcceptance is intentionally an end-to-end
// check of the private result boundary. It exercises scope publication,
// actor/session resolution, bounded paging authority, source/revision fences,
// cleanup, and the immutable database snapshot guards. It must use a fresh
// disposable PostgreSQL database; no shared or Nextcloud database is valid.
func TestSearchResultScopePostgreSQLAcceptance(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	p, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 48, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	jobRepository, err := jobs.New(p, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(p, jobRepository)
	if err != nil {
		t.Fatal(err)
	}

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	fixture := insertEmbeddingFixture(t, ctx, p, "result-scope."+suffix)
	spaceID := configureSearchResultFixture(t, ctx, p, repository, jobRepository, fixture, suffix)
	activationGeneration := nextRuntimeActivationGeneration(t, ctx, p)
	var definitionSetDigest string
	if err := p.QueryRow(ctx, `SELECT embedding_manifest_digest FROM carlina.installation WHERE singleton`).Scan(&definitionSetDigest); err != nil {
		t.Fatal(err)
	}
	activateRuntimeForSearchTest(t, ctx, p, fixture.UserID, activationGeneration, definitionSetDigest)
	defer resetRuntimeActivationForSearchTest(t, ctx, p)
	sessionID := insertSearchResultSession(t, ctx, p, fixture.UserID, suffix+"-owner")
	foreignUserID := insertSearchResultUser(t, ctx, p, suffix+"-foreign")
	foreignSessionID := insertSearchResultSession(t, ctx, p, foreignUserID, suffix+"-foreign")

	resultRepository, err := NewResultScopeRepository(p, repository, acceptanceTextRuntime{activationGeneration: activationGeneration})
	if err != nil {
		t.Fatal(err)
	}
	actor := ResultScopeActor{UserID: fixture.UserID, SessionID: sessionID}
	result, err := resultRepository.CreateResultScope(ctx, ResultScopeCreateInput{
		Actor: actor, Query: "  family cafe  ", Options: SearchOptions{LibraryIDs: []string{fixture.LibraryID}, Limit: 1},
	})
	if err != nil {
		t.Fatalf("CreateResultScope() error = %v", err)
	}
	if result.ID == "" {
		t.Fatalf("CreateResultScope() = %+v, want opaque result ID", result)
	}
	serialized, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if string(serialized) != fmt.Sprintf(`{"result_id":%q}`, result.ID) ||
		strings.Contains(string(serialized), "family") {
		t.Fatalf("browser result projection = %s, contains private selector", serialized)
	}
	var selectorDigest string
	var itemCount int
	if err := p.QueryRow(ctx, `
		SELECT selector_digest, (SELECT count(*) FROM carlina.search_result_scope_items WHERE result_id=scope.result_id)
		FROM carlina.search_result_scopes AS scope WHERE result_id=$1::uuid
	`, result.ID).Scan(&selectorDigest, &itemCount); err != nil {
		t.Fatal(err)
	}
	if len(selectorDigest) != 64 || itemCount != 2 || selectorDigest == "family cafe" {
		t.Fatalf("private result storage digest=%q items=%d", selectorDigest, itemCount)
	}
	var scopeColumns []string
	rows, err := p.Query(ctx, `
		SELECT column_name FROM information_schema.columns
		WHERE table_schema='carlina' AND table_name IN ('search_result_scopes','search_result_scope_bindings','search_result_scope_items')
		ORDER BY table_name, ordinal_position
	`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			t.Fatal(err)
		}
		scopeColumns = append(scopeColumns, column)
	}
	rows.Close()
	for _, forbidden := range []string{"query", "vector", "score", "similarity", "model"} {
		for _, column := range scopeColumns {
			if strings.Contains(strings.ToLower(column), forbidden) {
				t.Fatalf("search result schema exposes forbidden selector column %q", column)
			}
		}
	}

	resolved := resolveSearchResultScope(t, ctx, p, resultRepository, actor, result.ID)
	if resolved.ResultID != result.ID || resolved.UserID != fixture.UserID || resolved.SessionID != sessionID || resolved.SelectorDigest != selectorDigest {
		t.Fatalf("resolved scope = %+v", resolved)
	}
	for name, candidate := range map[string]ResultScopeActor{
		"foreign user":    {UserID: foreignUserID, SessionID: sessionID},
		"foreign session": {UserID: fixture.UserID, SessionID: foreignSessionID},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := resolveSearchResultScopeE(ctx, p, resultRepository, candidate, result.ID); !errors.Is(err, ErrResultScopeUnavailable) {
				t.Fatalf("ResolveResultTimelineScopeInTransaction() = %v, want opaque unavailable", err)
			}
		})
	}
	if _, err := resolveSearchResultScopeE(ctx, p, resultRepository, actor, "00000000-0000-4000-8000-000000000001"); !errors.Is(err, ErrResultScopeUnavailable) {
		t.Fatalf("unknown result error = %v, want opaque unavailable", err)
	}
	if _, err := resultRepository.CreateResultScope(ctx, ResultScopeCreateInput{Actor: ResultScopeActor{UserID: fixture.UserID, SessionID: foreignSessionID}, Query: "family"}); !errors.Is(err, ErrResultScopeUnavailable) {
		t.Fatalf("foreign create error = %v, want opaque unavailable", err)
	}
	if _, err := p.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveSearchResultScopeE(ctx, p, resultRepository, actor, result.ID); !errors.Is(err, ErrResultScopeUnavailable) {
		t.Fatalf("revoked membership result scope error = %v, want opaque unavailable", err)
	}
	if _, err := p.Exec(ctx, `UPDATE carlina.library_memberships SET state='active',revoked_at=NULL WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}

	// SQL guards are part of the contract, not merely application convention.
	for _, statement := range []string{
		`UPDATE carlina.search_result_scopes SET selector_digest=selector_digest WHERE result_id=$1::uuid`,
		`UPDATE carlina.search_result_scope_bindings SET library_id=library_id WHERE result_id=$1::uuid`,
		`UPDATE carlina.search_result_scope_items SET ordinal=ordinal WHERE result_id=$1::uuid`,
	} {
		_, updateErr := p.Exec(ctx, statement, result.ID)
		assertSearchResultSQLState(t, updateErr, "55000")
	}
	if _, err := p.Exec(ctx, `TRUNCATE carlina.search_result_scope_items`); err == nil {
		t.Fatal("TRUNCATE search_result_scope_items unexpectedly succeeded")
	} else {
		assertSearchResultSQLState(t, err, "55000")
	}

	// Deleting a selected child invalidates the whole immutable snapshot rather
	// than silently presenting a partial ranked result.
	if _, err := p.Exec(ctx, `DELETE FROM carlina.search_result_scope_items WHERE result_id=$1::uuid AND ordinal=1`, result.ID); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := p.QueryRow(ctx, `SELECT count(*) FROM carlina.search_result_scopes WHERE result_id=$1::uuid`, result.ID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("scope remains after child deletion: %d", remaining)
	}

	// Publication is sealed: a parent without a binding cannot commit.
	if err := assertSearchResultPublicationSeal(t, ctx, p, actor, spaceID, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}

	// Create a second valid scope, then verify session cascade and bounded
	// cleanup on independent expired rows.
	second, err := resultRepository.CreateResultScope(ctx, ResultScopeCreateInput{Actor: actor, Query: "family"})
	if err != nil {
		t.Fatalf("second CreateResultScope() error = %v", err)
	}
	expiredIDs := insertExpiredSearchResultScopes(t, ctx, p, second.ID, fixture.UserID, sessionID, 2)
	if _, err := resolveSearchResultScopeE(ctx, p, resultRepository, actor, expiredIDs[0]); !errors.Is(err, ErrResultScopeUnavailable) {
		t.Fatalf("expired result error = %v, want opaque unavailable", err)
	}
	cleaned, err := resultRepository.CleanupExpiredResultScopes(ctx, 1)
	if err != nil || cleaned != len(expiredIDs) {
		t.Fatalf("CleanupExpiredResultScopes(max=1) = %d, %v; want %d", cleaned, err, len(expiredIDs))
	}
	if _, err := p.Exec(ctx, `DELETE FROM carlina.sessions WHERE session_id=$1::uuid`, sessionID); err != nil {
		t.Fatal(err)
	}
	if err := p.QueryRow(ctx, `SELECT count(*) FROM carlina.search_result_scopes WHERE session_id=$1::uuid`, sessionID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("session cascade left %d result scopes", remaining)
	}

	// Re-create a session for concurrency/capacity acceptance. The same
	// session lock serializes 34 creators; at most the contract's 32 live
	// scopes may be published and losers are ordinary unavailable responses.
	capSession := insertSearchResultSession(t, ctx, p, fixture.UserID, suffix+"-cap")
	capActor := ResultScopeActor{UserID: fixture.UserID, SessionID: capSession}
	const contenders = 34
	results := make(chan ResultScope, contenders)
	errs := make(chan error, contenders)
	var group sync.WaitGroup
	for i := 0; i < contenders; i++ {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			value, createErr := resultRepository.CreateResultScope(ctx, ResultScopeCreateInput{
				Actor: capActor, Query: fmt.Sprintf("parallel-%d", index), Options: SearchOptions{LibraryIDs: []string{fixture.LibraryID}},
			})
			if createErr != nil {
				errs <- createErr
				return
			}
			results <- value
		}(i)
	}
	group.Wait()
	close(results)
	close(errs)
	created := 0
	for range results {
		created++
	}
	for err := range errs {
		if !errors.Is(err, ErrResultScopeUnavailable) && !database.IsTransactionConflict(err) {
			t.Errorf("concurrent CreateResultScope() error = %v", err)
		}
	}
	if created == 0 || created > 32 {
		t.Fatalf("concurrent creators published %d scopes, want 1..32", created)
	}
	if err := p.QueryRow(ctx, `SELECT count(*) FROM carlina.search_result_scopes WHERE session_id=$1::uuid AND expires_at>clock_timestamp()`, capSession).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining > 32 {
		t.Fatalf("active scope cap = %d, want <=32", remaining)
	}
}

type acceptanceTextRuntime struct{ activationGeneration int64 }

func (runtime acceptanceTextRuntime) ResolveTextRuntime(context.Context) (TextRuntime, error) {
	return TextRuntime{ActivationGeneration: runtime.activationGeneration, Embedder: acceptanceTextEmbedder{}}, nil
}

type acceptanceTextEmbedder struct{}

func (acceptanceTextEmbedder) EmbedText(_ context.Context, space Space, _ string) ([]float32, error) {
	vector := make([]float32, space.Dimension)
	vector[0] = 1
	return vector, nil
}

func configureSearchResultFixture(t *testing.T, ctx context.Context, p *pgxpool.Pool, repository *Repository, jobRepository *jobs.Repository, fixture embeddingFixture, suffix string) string {
	t.Helper()
	providerKey := "result-provider." + suffix
	spaceKey := "result-space." + suffix
	spaces, err := repository.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, p), []ProviderDefinition{{
		Key: providerKey, Kind: ProviderOpenCLIP, DisplayName: "Result provider " + suffix,
		ConfigDigest: strings.Repeat("a", 64), Capabilities: json.RawMessage(`{"image":true,"text":true}`),
	}}, []SpaceDefinition{{
		ProviderKey: providerKey, Key: spaceKey, Version: 1,
		DisplayName: "Result space " + suffix, ModelID: "result-model", ModelRevision: "result-revision",
		Dimension: 128, NativeDimension: 128, AdapterContract: "result-test-v1",
		PreprocessingDigest: strings.Repeat("b", 64), InputRecipeKey: "catalogue", InputFormatKey: "jpeg",
		DefinitionDigest: hexDigest("result-space:" + suffix),
	}})
	if err != nil || len(spaces) != 1 {
		t.Fatalf("SyncDefinitions() = %+v, %v", spaces, err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID, strings.Repeat("a", 64), spaces[0].DefinitionDigest, true); err != nil {
		t.Fatal(err)
	}
	run := buildEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaces[0].ID, true)
	if run.State != RunReady || !run.Active {
		t.Fatalf("embedding fixture run = %+v", run)
	}
	return spaces[0].ID
}

func insertSearchResultUser(t *testing.T, ctx context.Context, p *pgxpool.Pool, suffix string) string {
	t.Helper()
	var userID string
	if err := p.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name) VALUES($1,$2) RETURNING user_id::text`, "result."+suffix, "Search result "+suffix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	return userID
}

func insertSearchResultSession(t *testing.T, ctx context.Context, p *pgxpool.Pool, userID, suffix string) string {
	t.Helper()
	digest := sha256.Sum256([]byte("search-result-session:" + suffix))
	var sessionID string
	if err := p.QueryRow(ctx, `
		INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at)
		VALUES($1::uuid,$2,$3,1,clock_timestamp()+interval '30 minutes',clock_timestamp()+interval '1 hour')
		RETURNING session_id::text
	`, userID, hex.EncodeToString(digest[:]), strings.Repeat("b", 64)).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return sessionID
}

func resolveSearchResultScope(t *testing.T, ctx context.Context, p *pgxpool.Pool, repository *ResultScopeRepository, actor ResultScopeActor, resultID string) ResultTimelineScope {
	t.Helper()
	scope, err := resolveSearchResultScopeE(ctx, p, repository, actor, resultID)
	if err != nil {
		t.Fatalf("ResolveResultTimelineScopeInTransaction() error = %v", err)
	}
	return scope
}

func resolveSearchResultScopeE(ctx context.Context, p *pgxpool.Pool, repository *ResultScopeRepository, actor ResultScopeActor, resultID string) (ResultTimelineScope, error) {
	tx, err := p.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return ResultTimelineScope{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	scope, err := repository.ResolveResultTimelineScopeInTransaction(ctx, tx, actor, resultID)
	if err != nil {
		return ResultTimelineScope{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ResultTimelineScope{}, err
	}
	return scope, nil
}

func insertExpiredSearchResultScopes(t *testing.T, ctx context.Context, p *pgxpool.Pool, sourceResultID, userID, sessionID string, count int) []string {
	t.Helper()
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var libraryID, runID, spaceID, providerID, providerDigest, definitionDigest string
	if err := tx.QueryRow(ctx, `
		SELECT library_id::text,run_id::text,space_id::text,provider_id::text,provider_config_digest,space_definition_digest
		FROM carlina.search_result_scope_bindings WHERE result_id=$1::uuid
	`, sourceResultID).Scan(&libraryID, &runID, &spaceID, &providerID, &providerDigest, &definitionDigest); err != nil {
		t.Fatal(err)
	}
	resultIDs := make([]string, 0, count)
	for index := 0; index < count; index++ {
		var resultID string
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.search_result_scopes(selector_digest,activation_generation,user_id,session_id,created_at,expires_at)
			VALUES($1,1,$2::uuid,$3::uuid,clock_timestamp()-interval '2 minutes',clock_timestamp()-interval '1 minute')
			RETURNING result_id::text
		`, fmt.Sprintf("%064x", index+1), userID, sessionID).Scan(&resultID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO carlina.search_result_scope_bindings(result_id,library_id,run_id,space_id,provider_id,provider_config_digest,space_definition_digest)
			VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6,$7)
		`, resultID, libraryID, runID, spaceID, providerID, providerDigest, definitionDigest); err != nil {
			t.Fatal(err)
		}
		resultIDs = append(resultIDs, resultID)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return resultIDs
}

func assertSearchResultSQLState(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("SQL operation succeeded, want SQLSTATE %s", want)
	}
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) || postgresError.Code != want {
		t.Fatalf("SQL error = %v, want SQLSTATE %s", err, want)
	}
}

func assertSearchResultPublicationSeal(t *testing.T, ctx context.Context, p *pgxpool.Pool, actor ResultScopeActor, spaceID, libraryID string) error {
	t.Helper()
	tx, err := p.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var resultID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.search_result_scopes(selector_digest,activation_generation,user_id,session_id,created_at,expires_at)
		VALUES(repeat('c',64),1,$1::uuid,$2::uuid,clock_timestamp(),clock_timestamp()+interval '5 minutes')
		RETURNING result_id::text
	`, actor.UserID, actor.SessionID).Scan(&resultID); err != nil {
		return err
	}
	err = tx.Commit(ctx)
	if err == nil {
		return fmt.Errorf("parent-only scope %s committed", resultID)
	}
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) || postgresError.Code != "23514" {
		return fmt.Errorf("parent-only publication error = %v, want SQLSTATE 23514", err)
	}
	_ = spaceID
	_ = libraryID
	return nil
}
