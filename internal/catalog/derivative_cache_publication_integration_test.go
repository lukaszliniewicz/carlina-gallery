//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativecache"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepublication"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// TestDerivativePublicationWakeupCoversBothPublicationPathsPostgreSQL proves
// that the LISTEN payload is deliberately empty and transactional. The
// durable publication methods are the only callers under test; this is not a
// second notification implementation in the integration suite.
func TestDerivativePublicationWakeupCoversBothPublicationPathsPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	p, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, p, "publication-wakeup."+suffix, "publication-wakeup."+suffix)
	store, err := storage.NewLocalStore("publication-wakeup."+suffix, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	repository, err := New(p)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(p, jobs.Options{LeaseDuration: time.Minute, RetryBase: time.Millisecond, RetryMax: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	listener := openDerivativePublicationListener(t, ctx, databaseURL)

	browser, err := NewBrowserCatalogWithOptions(p, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	requested, err := browser.RequestDerivatives(ctx, fixture.UserID, fixture.SourceAssetID, DerivativeRequest{
		Recipe: "lightbox", Formats: []string{"jpeg"},
	})
	if err != nil || len(requested.Items) != 1 {
		t.Fatalf("RequestDerivatives(lightbox) = %+v, %v", requested, err)
	}
	var derivativeID, jobID string
	if err := p.QueryRow(ctx, `
		SELECT derivative.derivative_id::text, derivative.job_id::text
		FROM carlina.derivatives AS derivative
		JOIN carlina.derivative_variants AS variant ON variant.variant_id=derivative.variant_id
		JOIN carlina.derivative_recipes AS recipe ON recipe.recipe_id=variant.recipe_id
		JOIN carlina.derivative_formats AS format ON format.format_id=variant.format_id
		WHERE derivative.revision_id=$1::uuid AND derivative.blob_id IS NULL
		  AND recipe.recipe_key='lightbox' AND format.format_key='jpeg'
		ORDER BY derivative.generation DESC LIMIT 1`, requested.RevisionID).Scan(&derivativeID, &jobID); err != nil {
		t.Fatal(err)
	}
	claimed, err := claimCatalogJobByID(ctx, p, jobRepository, jobID,
		"media", "media.derivative", "publication-wakeup-legacy", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	target, err := repository.LoadDerivativeTarget(ctx, claimed.CurrentLease(), derivativeID)
	if err != nil {
		t.Fatal(err)
	}
	legacySHA := strings.Repeat("a", 64)
	legacyObjectKey, err := storage.DerivativeObjectKey(target.LibraryID, target.Format.Key, target.Format.Extension, legacySHA)
	if err != nil {
		t.Fatal(err)
	}
	artifact := DerivativeArtifact{
		BackendKey: target.DestinationBackendKey,
		ObjectKey:  legacyObjectKey,
		SHA256:     legacySHA, Bytes: 64,
		MediaType: target.Format.MediaType,
		Width:     min(target.SourceWidth, target.Recipe.Width), Height: min(target.SourceHeight, target.Recipe.Height),
		Encoder: "fixture", EncoderVersion: "publication-wakeup", ProfileSHA256: strings.Repeat("b", 64),
	}
	if _, err := repository.CompleteDerivative(ctx, claimed.CurrentLease(), target, artifact); err != nil {
		t.Fatalf("CompleteDerivative() error = %v", err)
	}
	assertDerivativePublicationPayload(t, ctx, listener)

	// A current typed operation uses the grouped member path. Replaying the
	// same member and rejecting a later member after source-authority loss must
	// not publish another wakeup.
	inspectionTarget := inspectionTargetFixture(t, ctx, p, fixture.SourceRevisionID)
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scheduleTypedDerivativePlanForTestTx(ctx, repository, tx, inspectionTarget); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var operationID, operationJobID string
	if err := p.QueryRow(ctx, `
		SELECT operation_id::text, job_id::text
		FROM carlina.derivative_operations
		WHERE revision_id=$1::uuid ORDER BY generation DESC LIMIT 1`, fixture.SourceRevisionID).Scan(&operationID, &operationJobID); err != nil {
		t.Fatal(err)
	}
	groupClaim, err := claimCatalogJobByID(ctx, p, jobRepository, operationJobID,
		"media", "media.derivative_operation", "publication-wakeup-grouped", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	operation, err := repository.LoadDerivativeOperationTarget(ctx, groupClaim.CurrentLease(), operationID)
	if err != nil || len(operation.Items) < 2 {
		t.Fatalf("LoadDerivativeOperationTarget() = %+v, %v; want at least two members", operation, err)
	}
	first := operation.Items[0]
	firstArtifact := derivativeOperationFixtureArtifact(t, operation, first)
	if err := repository.PublishDerivativeOperationTarget(ctx, groupClaim.CurrentLease(), operation, first, firstArtifact); err != nil {
		t.Fatalf("PublishDerivativeOperationTarget(first) error = %v", err)
	}
	assertDerivativePublicationPayload(t, ctx, listener)
	if err := repository.PublishDerivativeOperationTarget(ctx, groupClaim.CurrentLease(), operation, first, firstArtifact); err != nil {
		t.Fatalf("PublishDerivativeOperationTarget(replay) error = %v", err)
	}
	assertNoDerivativePublication(t, ctx, listener)

	if _, err := p.Exec(ctx, `
		UPDATE carlina.source_grants SET state='revoked', revoked_at=clock_timestamp()
		WHERE source_grant_id=$1::uuid`, fixture.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	second := operation.Items[1]
	if err := repository.PublishDerivativeOperationTarget(ctx, groupClaim.CurrentLease(), operation, second,
		derivativeOperationFixtureArtifact(t, operation, second)); !errors.Is(err, ErrSourceAuthorityLost) {
		t.Fatalf("PublishDerivativeOperationTarget(stale source) error = %v, want ErrSourceAuthorityLost", err)
	}
	assertNoDerivativePublication(t, ctx, listener)
}

// TestDerivativeAuthorizationPrecedesRAMCacheLookupPostgreSQL fills one
// ordinary derivative, revokes the viewer's membership, and then proves that
// the failed authorization did not touch the cache hit/miss counters.
func TestDerivativeAuthorizationPrecedesRAMCacheLookupPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	p, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "cache-auth." + suffix
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, p, "cache-auth."+suffix, storeKey)
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(strings.Repeat("d", 64))
	var objectKey string
	digest := sha256.Sum256(body)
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
	if _, err := p.Exec(ctx, `UPDATE carlina.blobs SET sha256=$2 WHERE object_key=$1`, objectKey, digestHex(digest)); err != nil {
		t.Fatal(err)
	}
	cache, err := derivativecache.New(1024, 1024)
	if err != nil {
		t.Fatal(err)
	}
	browser, err := NewBrowserCatalogWithOptions(p, []storage.ObjectStore{store}, BrowserCatalogOptions{DerivativeCache: cache})
	if err != nil {
		t.Fatal(err)
	}
	authorization, err := browser.AuthorizeDerivative(ctx, fixture.UserID, fixture.SourceDerivativeID, ByteRange{})
	if err != nil {
		t.Fatal(err)
	}
	delivery, err := browser.OpenDerivative(ctx, authorization)
	if err != nil {
		t.Fatal(err)
	}
	read, readErr := io.ReadAll(delivery.DerivativeReader())
	closeErr := delivery.Reader.Close()
	delivery.FinalizeDerivativeCache(readErr == nil && closeErr == nil, int64(len(read)))
	if readErr != nil || closeErr != nil || string(read) != string(body) {
		t.Fatalf("initial cached delivery bytes=%d read=%v close=%v", len(read), readErr, closeErr)
	}
	before := cache.Stats()
	if before.FillCommitted != 1 || before.Entries != 1 {
		t.Fatalf("cache after fill = %+v, want one committed entry", before)
	}
	if _, err := p.Exec(ctx, `
		UPDATE carlina.library_memberships
		SET state='revoked', revoked_at=clock_timestamp(), membership_revision=membership_revision+1, updated_at=clock_timestamp()
		WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := browser.AuthorizeDerivative(ctx, fixture.UserID, fixture.SourceDerivativeID, ByteRange{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("AuthorizeDerivative(after revoke) error = %v, want ErrNotFound", err)
	}
	after := cache.Stats()
	if after.Hits != before.Hits || after.Misses != before.Misses {
		t.Fatalf("cache counters changed after failed authorization: before hits/misses=%d/%d after=%d/%d", before.Hits, before.Misses, after.Hits, after.Misses)
	}
}

func digestHex(digest [sha256.Size]byte) string {
	return fmt.Sprintf("%x", digest[:])
}

func openDerivativePublicationListener(t *testing.T, ctx context.Context, databaseURL string) *pgx.Conn {
	t.Helper()
	listener, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = listener.Close(closeCtx)
	})
	if _, err := listener.Exec(ctx, "LISTEN "+derivativepublication.Channel); err != nil {
		t.Fatal(err)
	}
	return listener
}

func assertDerivativePublicationPayload(t *testing.T, ctx context.Context, listener *pgx.Conn) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	notification, err := listener.WaitForNotification(waitCtx)
	if err != nil {
		t.Fatalf("WaitForNotification() error = %v", err)
	}
	if notification.Channel != derivativepublication.Channel || notification.Payload != "" {
		t.Fatalf("notification = channel %q payload %q, want static channel and empty payload", notification.Channel, notification.Payload)
	}
}

func assertNoDerivativePublication(t *testing.T, ctx context.Context, listener *pgx.Conn) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	notification, err := listener.WaitForNotification(waitCtx)
	if err == nil {
		t.Fatalf("unexpected derivative publication notification: channel=%q payload=%q", notification.Channel, notification.Payload)
	}
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitForNotification() error = %v, want timeout", err)
	}
}
