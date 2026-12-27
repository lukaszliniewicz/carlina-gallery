//go:build integration

package catalog

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestOpenDerivativeDeliveryTelemetryPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.telemetry." + strings.ReplaceAll(time.Now().UTC().Format("150405.000000000"), ".", "")
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	browser, err := NewBrowserCatalogWithOptions(pool, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var objectKey string
	if err = pool.QueryRow(ctx, `
		SELECT blob.object_key
		FROM carlina.derivatives derivative
		JOIN carlina.blobs blob ON blob.blob_id=derivative.blob_id
		WHERE derivative.derivative_id=$1::uuid`, fixture.SourceDerivativeID).Scan(&objectKey); err != nil {
		t.Fatal(err)
	}
	staged, err := store.Stage(ctx, strings.NewReader(strings.Repeat("d", 64)), 64)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Commit(ctx, staged, objectKey); err != nil {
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
	defer delivery.Reader.Close()
	if delivery.Original || delivery.Telemetry.Recipe != "catalogue" || delivery.Telemetry.Format != "jpeg" ||
		delivery.Telemetry.AuthorizationDuration < 0 || delivery.Telemetry.SourceOpenDuration < 0 {
		t.Fatalf("derivative delivery telemetry=%+v original=%t", delivery.Telemetry, delivery.Original)
	}

	if err = store.Delete(ctx, objectKey); err != nil {
		t.Fatal(err)
	}
	authorization, err = browser.AuthorizeDerivative(ctx, fixture.UserID, fixture.SourceDerivativeID, ByteRange{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = browser.OpenDerivative(ctx, authorization); !errors.Is(err, storage.ErrObjectNotFound) {
		t.Fatalf("OpenDerivative(store failure) error=%v, want store not found", err)
	} else if telemetry, ok := DeliveryTelemetryFromError(err); !ok || telemetry.Recipe != "catalogue" || telemetry.Format != "jpeg" || telemetry.AuthorizationDuration < 0 || telemetry.SourceOpenDuration < 0 {
		t.Fatalf("store-failure telemetry=(%+v,%t), want safe derivative timings", telemetry, ok)
	}
	if _, err = browser.AuthorizeDerivative(ctx, fixture.UserID, fixture.SourceDerivativeID, ByteRange{Present: true, Start: 64, End: -1}); !errors.Is(err, storage.ErrRangeNotSatisfiable) {
		t.Fatalf("OpenDerivative(range failure) error=%v, want range-not-satisfiable", err)
	} else if _, ok := DeliveryTelemetryFromError(err); ok {
		t.Fatal("range failure unexpectedly carried telemetry")
	}
	otherStore, err := storage.NewLocalStore(storeKey+".missing", filepath.Join(t.TempDir(), "other-objects"))
	if err != nil {
		t.Fatal(err)
	}
	missingStoreBrowser, err := NewBrowserCatalogWithOptions(pool, []storage.ObjectStore{otherStore}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = missingStoreBrowser.AuthorizeDerivative(ctx, fixture.UserID, fixture.SourceDerivativeID, ByteRange{}); err == nil || err.Error() != "gallery object store is unavailable" {
		t.Fatalf("OpenDerivative(missing configured store) error=%v, want unchanged unavailable error", err)
	} else if telemetry, ok := DeliveryTelemetryFromError(err); !ok || telemetry.Recipe != "catalogue" || telemetry.Format != "jpeg" || telemetry.AuthorizationDuration < 0 || telemetry.SourceOpenDuration != 0 {
		t.Fatalf("missing-store telemetry=(%+v,%t), want safe authorization-only telemetry", telemetry, ok)
	}
	if _, err = browser.AuthorizeDerivative(ctx, fixture.UserID, "00000000-0000-4000-8000-000000000001", ByteRange{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenDerivative(unauthorized) error=%v, want opaque not found", err)
	} else if _, ok := DeliveryTelemetryFromError(err); ok {
		t.Fatal("authorization failure unexpectedly carried telemetry")
	}
	if _, err = browser.OpenDerivative(ctx, DerivativeAuthorization{
		MediaType: "image/jpeg", SHA256: strings.Repeat("a", 64), Bytes: 64, Length: 64,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenDerivative(fabricated authorization) error=%v, want opaque not found", err)
	}
}
