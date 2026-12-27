//go:build integration

package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativecache"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativewarming"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// TestDerivativeWarmingAdmitsCurrentPublishedV3DerivativePostgreSQL starts
// the real reconciliation service against a fresh v3 fixture. It therefore
// exercises the current executable binding, source-visibility predicate,
// ready/available blob fences, newest revision window, and bounded protected
// cache admission without constructing a second candidate selector in tests.
func TestDerivativeWarmingAdmitsCurrentPublishedV3DerivativePostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	p, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "warming." + suffix
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, p, "warming."+suffix, storeKey)
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(strings.Repeat("w", 64))
	digest := sha256.Sum256(body)
	digestText := hex.EncodeToString(digest[:])
	var objectKey string
	if err := p.QueryRow(ctx, `
		SELECT blob.object_key FROM carlina.derivatives AS derivative
		JOIN carlina.blobs AS blob ON blob.blob_id=derivative.blob_id
		WHERE derivative.derivative_id=$1::uuid`, fixture.SourceDerivativeID).Scan(&objectKey); err != nil {
		t.Fatal(err)
	}
	staged, err := store.Stage(ctx, strings.NewReader(string(body)), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Commit(ctx, staged, objectKey); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(ctx, `UPDATE carlina.blobs SET sha256=$2 WHERE object_key=$1`, objectKey, digestText); err != nil {
		t.Fatal(err)
	}

	cache, err := derivativecache.NewWithOptions(derivativecache.Options{
		Capacity: 256, MaxEntry: 128, CurationSmallTarget: 192, CurationLightboxTarget: 64,
	})
	if err != nil {
		t.Fatal(err)
	}
	scopeTrace := &warmingPlanningTrace{t: t}
	cfg := p.Config()
	cfg.ConnConfig.Tracer = scopeTrace
	warmPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(warmPool.Close)
	warming, err := derivativewarming.New(warmPool, cache, store, derivativewarming.Options{
		RecentWindow: 24 * time.Hour, ReconcileInterval: time.Hour,
		DatabaseURL: databaseURL, BatchSize: 16,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		warming.Run(runCtx)
		close(done)
	}()
	defer func() {
		stop()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("derivative warming did not stop after cancellation")
		}
	}()

	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	for {
		stats := cache.Stats()
		if stats.Entries > 0 {
			if stats.CurationSmallEntries != 1 || stats.CurationSmallBytes != int64(len(body)) ||
				stats.CurationSmallBytes > stats.CurationSmallTarget || stats.ResidentBytes > stats.Capacity {
				t.Fatalf("warming cache stats = %+v, want one bounded curation-small entry", stats)
			}
			break
		}
		select {
		case <-deadline.C:
			t.Fatalf("warming did not admit the current published derivative; final stats=%+v", cache.Stats())
		case <-time.After(20 * time.Millisecond):
		}
	}

	shaText := digestText
	decoded, err := hex.DecodeString(shaText)
	if err != nil {
		t.Fatal(err)
	}
	var cacheSHA [sha256.Size]byte
	copy(cacheSHA[:], decoded)
	reader, err := cache.Lookup(derivativecache.Key{
		BackendKey: storeKey, ObjectKey: objectKey, SHA256: cacheSHA, Bytes: int64(len(body)),
	}, 0, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	got, readErr := io.ReadAll(reader)
	closeErr := reader.Close()
	if readErr != nil || closeErr != nil || string(got) != string(body) {
		t.Fatalf("warmed bytes=%d read=%v close=%v", len(got), readErr, closeErr)
	}
	stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("warming did not stop")
	}
	if scopeTrace.queries.Load() == 0 {
		t.Fatal("current warmer selector was not observed")
	}
}

// TestDerivativeWarmingAuthoritativeReconciliationRepairsCommitOrderPostgreSQL
// proves why the periodic pass cannot be a completion-frontier scan. A holds
// an older completed_at update while B commits and warms first. A then commits
// with an even older completion but a newer revision-created ordering fact.
// A full recent-window reconciliation must recover the desired newest byte-
// bounded resident despite the already-advanced B frontier.
func TestDerivativeWarmingAuthoritativeReconciliationRepairsCommitOrderPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	p, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "warming.commit-order." + suffix
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, p, "warming.commit-order."+suffix, storeKey)
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}

	// First make A's old completion durable. Transaction A below then moves it
	// further back and holds that newer revision-order update uncommitted.
	anchor := time.Now().UTC().Truncate(time.Microsecond)
	oldACompletion := anchor.Add(-2 * time.Hour)
	if _, err := p.Exec(ctx, `
		UPDATE carlina.derivatives SET completed_at=$2::timestamptz
		WHERE derivative_id=$1::uuid`, fixture.SourceDerivativeID, oldACompletion); err != nil {
		t.Fatal(err)
	}
	txA, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	committedA := false
	defer func() {
		if !committedA {
			_ = txA.Rollback(context.Background())
		}
	}()
	lateACompletion := anchor.Add(-3 * time.Hour)
	newestRevisionCreatedAt := anchor.Add(2 * time.Hour)
	if _, err := txA.Exec(ctx, `
		UPDATE carlina.derivatives SET completed_at=$2::timestamptz
		WHERE derivative_id=$1::uuid`, fixture.SourceDerivativeID, lateACompletion); err != nil {
		t.Fatal(err)
	}
	if _, err := txA.Exec(ctx, `
		UPDATE carlina.asset_revisions SET created_at=$2::timestamptz
		WHERE revision_id=$1::uuid`, fixture.SourceRevisionID, newestRevisionCreatedAt); err != nil {
		t.Fatal(err)
	}

	// B is committed while A is still held. Its revision is newer than A's
	// committed revision for the first pass, and its completion is newer than
	// A's committed old completion, so the first full scan warms B and advances
	// the service frontier past A's completion.
	txB, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var storeID string
	if err := p.QueryRow(ctx, `SELECT store_id::text FROM carlina.stores WHERE backend_key=$1`, storeKey).Scan(&storeID); err != nil {
		_ = txB.Rollback(ctx)
		t.Fatal(err)
	}
	derivativeB := insertCatalogVisibilityDerivative(t, ctx, txB, fixture.LibraryID, storeID, fixture.ManagedAssetID,
		"commit-order-b-"+suffix)
	if _, err := txB.Exec(ctx, `
		UPDATE carlina.derivatives SET completed_at=$2::timestamptz
		WHERE derivative_id=$1::uuid`, derivativeB, anchor.Add(-time.Hour)); err != nil {
		_ = txB.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := txB.Exec(ctx, `
		UPDATE carlina.asset_revisions SET created_at=$2::timestamptz
		WHERE revision_id=$1::uuid`, fixture.ManagedRevisionID, anchor.Add(time.Hour)); err != nil {
		_ = txB.Rollback(ctx)
		t.Fatal(err)
	}
	if err := txB.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	aBody := bytes.Repeat([]byte("a"), 64)
	bBody := bytes.Repeat([]byte("b"), 64)
	var aObjectKey, bObjectKey string
	if err := p.QueryRow(ctx, `
		SELECT blob.object_key FROM carlina.derivatives AS derivative
		JOIN carlina.blobs AS blob ON blob.blob_id=derivative.blob_id
		WHERE derivative.derivative_id=$1::uuid`, fixture.SourceDerivativeID).Scan(&aObjectKey); err != nil {
		t.Fatal(err)
	}
	if err := p.QueryRow(ctx, `
		SELECT blob.object_key FROM carlina.derivatives AS derivative
		JOIN carlina.blobs AS blob ON blob.blob_id=derivative.blob_id
		WHERE derivative.derivative_id=$1::uuid`, derivativeB).Scan(&bObjectKey); err != nil {
		t.Fatal(err)
	}
	commitObject := func(key string, body []byte) {
		t.Helper()
		staged, stageErr := store.Stage(ctx, bytes.NewReader(body), int64(len(body)))
		if stageErr != nil {
			t.Fatal(stageErr)
		}
		if _, commitErr := store.Commit(ctx, staged, key); commitErr != nil {
			t.Fatal(commitErr)
		}
		digest := sha256.Sum256(body)
		if _, updateErr := p.Exec(ctx, `UPDATE carlina.blobs SET sha256=$2 WHERE object_key=$1`, key, hex.EncodeToString(digest[:])); updateErr != nil {
			t.Fatal(updateErr)
		}
	}
	commitObject(aObjectKey, aBody)
	commitObject(bObjectKey, bBody)

	cache, err := derivativecache.NewWithOptions(derivativecache.Options{
		Capacity: 64, MaxEntry: 64, CurationSmallTarget: 64, CurationLightboxTarget: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	warming, err := derivativewarming.New(p, cache, store, derivativewarming.Options{
		RecentWindow: 24 * time.Hour, ReconcileInterval: 30 * time.Second,
		DatabaseURL: databaseURL, BatchSize: 16,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cacheKey := func(objectKey string, body []byte) derivativecache.Key {
		return derivativecache.Key{BackendKey: storeKey, ObjectKey: objectKey, SHA256: sha256.Sum256(body), Bytes: int64(len(body))}
	}
	aKey, bKey := cacheKey(aObjectKey, aBody), cacheKey(bObjectKey, bBody)
	waitForResident := func(key derivativecache.Key, want bool, timeout time.Duration) {
		t.Helper()
		deadline := time.NewTimer(timeout)
		defer deadline.Stop()
		for {
			_, found := cache.Inspect(key)
			if found == want {
				return
			}
			select {
			case <-deadline.C:
				t.Fatalf("cache residency did not become %t for %s; stats=%+v", want, key.ObjectKey, cache.Stats())
			default:
				runtime.Gosched()
			}
		}
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		warming.Run(runCtx)
		close(done)
	}()
	defer func() {
		stop()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("warming run did not stop after cancellation")
		}
	}()

	// Transaction A remains open here while the first full startup pass sees B
	// and advances the frontier. It must not be visible yet.
	waitForResident(bKey, true, 10*time.Second)
	if _, found := cache.Inspect(aKey); found {
		t.Fatal("held late candidate A became visible before transaction commit")
	}
	if err := txA.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	committedA = true

	// A now has the newest revision-created ordering fact but an older
	// completed_at than the already-warmed B. The same running service must
	// recover A on its next authoritative periodic pass; a frontier-only pass
	// would filter A permanently.
	waitForResident(aKey, true, 40*time.Second)
	if _, found := cache.Inspect(aKey); !found {
		t.Fatalf("authoritative reconciliation did not admit late-committed A; stats=%+v B=%v", cache.Stats(), func() bool { _, ok := cache.Inspect(bKey); return ok }())
	}
	if _, found := cache.Inspect(bKey); found {
		t.Fatal("older B remained after authoritative newest-set replacement")
	}
}

// The tracer runs before the main query uses the connection. Its nested settings
// read observes the real transaction rather than copying selector SQL into a test.
type warmingPlanningTrace struct {
	t       *testing.T
	queries atomic.Int64
}

func (trace *warmingPlanningTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(data.SQL, "WITH candidates AS (") || !strings.Contains(data.SQL, "FROM preferred") {
		return ctx
	}
	trace.queries.Add(1)
	var readOnly, isolation string
	if err := conn.QueryRow(ctx, `SELECT current_setting('transaction_read_only'),current_setting('transaction_isolation')`).Scan(&readOnly, &isolation); err != nil {
		trace.t.Errorf("observe warmer query transaction: %v", err)
		return ctx
	}
	if readOnly != "on" || isolation != "read committed" {
		trace.t.Errorf("warmer query transaction = %s/%s", readOnly, isolation)
	}
	if len(data.Args) == 0 || data.Args[0] != pgx.QueryExecModeExec {
		trace.t.Error("warmer may reuse a generic main-query plan")
	}
	return ctx
}
func (*warmingPlanningTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
