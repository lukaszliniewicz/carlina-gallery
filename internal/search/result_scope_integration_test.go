//go:build integration

package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testlibrary"
)

// testEmbedder turns every text into the vector that all test photos have.
type testEmbedder struct {
	calls     int
	mutex     sync.Mutex
	meanwhile func()
}

func (embedder *testEmbedder) EmbedText(_ context.Context, space Space, _ string) ([]float32, error) {
	embedder.mutex.Lock()
	defer embedder.mutex.Unlock()
	embedder.calls++
	if meanwhile := embedder.meanwhile; meanwhile != nil {
		embedder.meanwhile = nil
		meanwhile()
	}
	return testVector(space), nil
}

func (f *searchFixture) results(t *testing.T, embedder TextEmbedder) *ResultScopeRepository {
	t.Helper()
	results, err := NewResultScopeRepository(f.pool, embedder)
	if err != nil {
		t.Fatal(err)
	}
	return results
}

func (f *searchFixture) session(t *testing.T, userID, name string) ResultScopeActor {
	t.Helper()
	actor := ResultScopeActor{UserID: userID}
	if err := f.pool.QueryRow(t.Context(), `
		INSERT INTO carlina.sessions (user_id, token_hash, csrf_hash, auth_revision, idle_expires_at, absolute_expires_at)
		SELECT user_id, $2, repeat('b', 64), auth_revision, now() + interval '30 minutes', now() + interval '1 hour'
		FROM carlina.users WHERE user_id = $1::uuid RETURNING session_id::text`, userID, hexDigest(name)).Scan(&actor.SessionID); err != nil {
		t.Fatal(err)
	}
	return actor
}

// find searches in all libraries and returns the numbers of the found photos.
func (f *searchFixture) find(t *testing.T, actor ResultScopeActor) ([]int, error) {
	t.Helper()
	result, err := f.results(t, &testEmbedder{}).CreateResultScope(t.Context(), ResultScopeCreateInput{Actor: actor, Query: "a garden"})
	if err != nil {
		return nil, err
	}
	rows, _ := f.pool.Query(t.Context(), `SELECT asset_id::text FROM carlina.search_result_scope_items WHERE result_id = $1::uuid`, result.ID)
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	numbers := []int{}
	for number, assetID := range f.AssetIDs {
		if slices.Contains(found, assetID) {
			numbers = append(numbers, number)
		}
	}
	return numbers, nil
}

func TestSearchFindsOnlyWhatMayBeSeen(t *testing.T) {
	f := newSearchFixture(t, false)
	actor := f.session(t, f.UserID, "owner")
	f.fill(t, f.space)
	expect := func(want ...int) {
		t.Helper()
		if found, err := f.find(t, actor); err != nil || !slices.Equal(found, want) {
			t.Errorf("found %v, %v, want %v", found, err, want)
		}
	}
	expect(0, 1)
	for name, statements := range map[string][2]string{
		"account of the source disabled": {
			`UPDATE carlina.users SET state = 'disabled', disabled_at = now() WHERE user_id = '` + f.nextcloud.SourceOwnerID + `'`,
			`UPDATE carlina.users SET state = 'active', disabled_at = NULL WHERE user_id = '` + f.nextcloud.SourceOwnerID + `'`,
		},
		"owner of the source left the library": {
			`UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE user_id = '` + f.nextcloud.SourceOwnerID + `'`,
			`UPDATE carlina.library_memberships SET state = 'active', revoked_at = NULL WHERE user_id = '` + f.nextcloud.SourceOwnerID + `'`,
		},
		"file is gone": {
			`UPDATE carlina.source_objects SET state = 'missing', missing_at = now()`,
			`UPDATE carlina.source_objects SET state = 'active', missing_at = NULL`,
		},
		"folder withdrawn": {
			`UPDATE carlina.source_grants SET state = 'revoked', revoked_at = now()`,
			`UPDATE carlina.source_grants SET state = 'active', revoked_at = NULL`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f.exec(t, statements[0])
			expect(0)
			f.exec(t, statements[1])
			expect(0, 1)
		})
	}
	// An edited photo is shown, and found, as it was until the new version is read.
	f.exec(t, `UPDATE carlina.source_objects SET handled_version = ''`)
	expect(0, 1)
	f.exec(t, `DELETE FROM carlina.source_objects WHERE source_object_id = $1::uuid`, f.nextcloud.SourceObjectID)
	expect(0)

	// An administrator who is no member finds nothing, and neither does a member
	// of a library without search.
	admin := f.member(t, "admin", "")
	f.exec(t, `UPDATE carlina.users SET system_role = 'admin' WHERE user_id = $1::uuid`, admin)
	if _, err := f.find(t, f.session(t, admin, "admin")); !errors.Is(err, ErrResultScopeUnavailable) {
		t.Errorf("an administrator who is no member: %v", err)
	}
	if err := f.repository.SetLibrary(t.Context(), Actor{UserID: f.UserID}, f.LibraryID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.find(t, actor); !errors.Is(err, ErrResultScopeUnavailable) {
		t.Errorf("a library without search: %v", err)
	}
}

func TestAnExternalModelGetsNoQueryWithoutApproval(t *testing.T) {
	f := newSearchFixture(t, true)
	actor, embedder := f.session(t, f.UserID, "owner"), &testEmbedder{}
	input := ResultScopeCreateInput{Actor: actor, Query: "a garden"}
	if _, err := f.results(t, embedder).CreateResultScope(t.Context(), input); !errors.Is(err, ErrResultScopeUnavailable) || embedder.calls != 0 {
		t.Fatalf("search without approval: %v after %d calls", err, embedder.calls)
	}
	f.allow(t, f.space)
	if _, err := f.results(t, embedder).CreateResultScope(t.Context(), input); err != nil || embedder.calls != 1 {
		t.Fatalf("search with approval: %v after %d calls", err, embedder.calls)
	}
	// The approval was for another address or key.
	f.exec(t, `UPDATE carlina.search_approvals SET provider_config_digest = repeat('0', 64)`)
	if _, err := f.results(t, embedder).CreateResultScope(t.Context(), input); !errors.Is(err, ErrResultScopeUnavailable) || embedder.calls != 1 {
		t.Fatalf("search with an outdated approval: %v after %d calls", err, embedder.calls)
	}
}

func TestAModelThatChangesDuringASearchIsAskedAgain(t *testing.T) {
	f := newSearchFixture(t, false)
	f.fill(t, f.space)
	actor, embedder := f.session(t, f.UserID, "owner"), &testEmbedder{}
	embedder.meanwhile = func() {
		provider, definition := testProvider("first", false)
		provider.ConfigDigest = hexDigest("other")
		f.save(t, provider, definition)
	}
	if _, err := f.results(t, embedder).CreateResultScope(t.Context(), ResultScopeCreateInput{Actor: actor, Query: "a garden"}); err != nil || embedder.calls != 2 {
		t.Fatalf("search during a change: %v after %d calls, want 2", err, embedder.calls)
	}
	f.exec(t, `UPDATE carlina.embedding_spaces SET state = 'unavailable'`)
	if _, err := f.find(t, actor); !errors.Is(err, ErrEmbeddingUnavailable) {
		t.Fatalf("search with a model that does not work: %v", err)
	}
}

// If the nearest photos may not be seen, the search goes on behind them.
func TestSearchGoesOnBehindHiddenPhotos(t *testing.T) {
	library := testlibrary.New(t, 10_000)
	queue, err := jobs.New(library.Pool, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(library.Pool, queue)
	if err != nil {
		t.Fatal(err)
	}
	f := &searchFixture{pool: library.Pool, repository: repository}
	f.space = f.connect(t, "first", false)
	f.exec(t, `INSERT INTO carlina.library_search (library_id, enabled, changed_by) VALUES ($1::uuid, true, $2::uuid)`, testlibrary.ID("library", 1), testlibrary.ID("person", 1))
	// Those of the largest source are the nearest. It belongs to the first person.
	f.exec(t, `
		INSERT INTO carlina.photo_vectors (revision_id, space_id, embedding)
		SELECT asset.current_revision_id, $1::uuid, l2_normalize((ARRAY[1, row_number() OVER (
			ORDER BY attached.source_binding_id IS NOT DISTINCT FROM $2::uuid DESC, asset.asset_id) / 1000.0]::real[] || array_fill(0::real, ARRAY[126]))::halfvec)
		FROM carlina.assets AS asset LEFT JOIN carlina.source_assets AS attached ON attached.asset_id = asset.asset_id`,
		f.space.ID, testlibrary.ID("source", 1))
	f.exec(t, `UPDATE carlina.users SET state = 'disabled', disabled_at = now() WHERE user_id = $1::uuid`, testlibrary.ID("person", 1))
	result, err := f.results(t, &testEmbedder{}).CreateResultScope(t.Context(), ResultScopeCreateInput{
		Actor: ResultScopeActor{UserID: testlibrary.ID("person", 2), SessionID: testlibrary.ID("session", 2)}, Query: "a garden",
	})
	if err != nil {
		t.Fatal(err)
	}
	var found, hidden int
	if err := f.pool.QueryRow(t.Context(), `
		SELECT count(*), count(*) FILTER (WHERE attached.source_binding_id = $2::uuid)
		FROM carlina.search_result_scope_items AS item LEFT JOIN carlina.source_assets AS attached ON attached.asset_id = item.asset_id
		WHERE item.result_id = $1::uuid`, result.ID, testlibrary.ID("source", 1)).Scan(&found, &hidden); err != nil {
		t.Fatal(err)
	}
	if found != MaximumResults || hidden != 0 {
		t.Fatalf("found %d photos, %d of them hidden, want %d and none", found, hidden, MaximumResults)
	}
}

func TestSearchResultsBelongToTheirSession(t *testing.T) {
	f := newSearchFixture(t, false)
	f.fill(t, f.space)
	actor := f.session(t, f.UserID, "owner")
	other := f.session(t, f.nextcloud.SourceOwnerID, "manager")
	results := f.results(t, &testEmbedder{})
	create := func(actor ResultScopeActor, query string) (ResultScope, error) {
		return results.CreateResultScope(t.Context(), ResultScopeCreateInput{Actor: actor, Query: query})
	}
	resolve := func(actor ResultScopeActor, resultID string) (scope ResultTimelineScope, err error) {
		err = pgx.BeginTxFunc(t.Context(), f.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
			scope, err = results.ResolveResultTimelineScopeInTransaction(t.Context(), tx, actor, resultID)
			return err
		})
		return scope, err
	}
	result, err := create(actor, "  family cafe  ")
	if err != nil {
		t.Fatal(err)
	}
	if answer, err := json.Marshal(result); err != nil || string(answer) != fmt.Sprintf(`{"result_id":%q}`, result.ID) {
		t.Fatalf("answer = %s, %v", answer, err)
	}
	// Neither the text nor anything that is made from it is stored.
	rows, _ := f.pool.Query(t.Context(), `
		SELECT column_name FROM information_schema.columns
		WHERE table_schema = 'carlina' AND table_name IN ('search_result_scopes', 'search_result_scope_items')`)
	columns, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(columns) == 0 {
		t.Fatalf("columns = %v, %v", columns, err)
	}
	for _, column := range columns {
		for _, forbidden := range []string{"query", "vector", "score", "similarity", "model"} {
			if strings.Contains(column, forbidden) {
				t.Errorf("a result has the column %s", column)
			}
		}
	}

	if scope, err := resolve(actor, result.ID); err != nil || scope.ResultID != result.ID || len(scope.SelectorDigest) != 64 {
		t.Fatalf("scope = %+v, %v", scope, err)
	}
	// It lasts as long as the session.
	var lasts bool
	if err := f.pool.QueryRow(t.Context(), `
		SELECT scope.expires_at = session.absolute_expires_at FROM carlina.search_result_scopes AS scope
		JOIN carlina.sessions AS session USING (session_id) WHERE result_id = $1::uuid`, result.ID).Scan(&lasts); err != nil || !lasts {
		t.Fatalf("the result ends before the session: %v", err)
	}
	for name, stranger := range map[string]ResultScopeActor{
		"another person":          other,
		"a mix of two sessions":   {UserID: f.UserID, SessionID: other.SessionID},
		"another session of mine": f.session(t, f.UserID, "another"),
	} {
		if _, err := resolve(stranger, result.ID); !errors.Is(err, ErrResultScopeUnavailable) {
			t.Errorf("%s: %v, want ErrResultScopeUnavailable", name, err)
		}
	}
	if _, err := create(ResultScopeActor{UserID: f.UserID, SessionID: other.SessionID}, "family"); !errors.Is(err, ErrResultScopeUnavailable) {
		t.Errorf("a search with a foreign session: %v", err)
	}

	for _, statement := range []string{
		`UPDATE carlina.search_result_scopes SET selector_digest = selector_digest`,
		`UPDATE carlina.search_result_scope_items SET ordinal = ordinal`,
		`TRUNCATE carlina.search_result_scope_items`,
	} {
		var refused *pgconn.PgError
		if _, err := f.pool.Exec(t.Context(), statement); !errors.As(err, &refused) || refused.Code != "55000" {
			t.Errorf("%s: %v", statement, err)
		}
	}

	// A session keeps its latest searches, also if they come all at once.
	var group sync.WaitGroup
	for index := range maximumResultScopesPerSession + 4 {
		group.Go(func() {
			if _, err := create(actor, fmt.Sprint("garden ", index)); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	latest, err := create(actor, "garden")
	if err != nil {
		t.Fatal(err)
	}
	var kept int
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM carlina.search_result_scopes WHERE session_id = $1::uuid`, actor.SessionID).Scan(&kept); err != nil || kept != maximumResultScopesPerSession {
		t.Fatalf("%d results are kept, %v, want %d", kept, err, maximumResultScopesPerSession)
	}
	if _, err := resolve(actor, latest.ID); err != nil {
		t.Errorf("the latest search is gone: %v", err)
	}
	if _, err := resolve(actor, result.ID); !errors.Is(err, ErrResultScopeUnavailable) {
		t.Errorf("the oldest search is still there: %v", err)
	}

	results.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	if _, err := resolve(actor, latest.ID); !errors.Is(err, ErrResultScopeUnavailable) {
		t.Errorf("a result after the end of its session: %v", err)
	}
	if removed, err := results.CleanupExpiredResultScopes(t.Context(), 10); err != nil || removed != maximumResultScopesPerSession {
		t.Errorf("removed %d results, %v, want %d", removed, err, maximumResultScopesPerSession)
	}
}
