//go:build integration

package catalog

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// countingStore counts how often somebody asks for a file.
type countingStore struct {
	storage.ObjectStore
	opens int
}

func (store *countingStore) Open(ctx context.Context, key string, offset, length int64) (storage.ReadResult, error) {
	store.opens++
	return store.ObjectStore.Open(ctx, key, offset, length)
}

func TestPreviewFileIsOpenedOnlyForSomebodyWithAccessPostgreSQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	const storeKey = "catalog.delivery"
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, "delivery", storeKey)
	local, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	store := &countingStore{ObjectStore: local}
	browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store})
	if err != nil {
		t.Fatal(err)
	}
	var objectKey string
	if err := pool.QueryRow(ctx, `
		SELECT blob.object_key FROM carlina.derivatives AS derivative
		JOIN carlina.blobs AS blob ON blob.blob_id = derivative.blob_id
		WHERE derivative.derivative_id = $1::uuid`, fixture.SourceDerivativeID).Scan(&objectKey); err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("d", 64)
	staged, err := store.Stage(ctx, strings.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Commit(ctx, staged, objectKey); err != nil {
		t.Fatal(err)
	}

	authorization, err := browser.AuthorizeDerivative(ctx, fixture.UserID, fixture.SourceDerivativeID, ByteRange{})
	if err != nil {
		t.Fatal(err)
	}
	if store.opens != 0 {
		t.Fatalf("checking access opened the file %d times", store.opens)
	}
	delivery, err := browser.OpenDerivative(ctx, authorization)
	if err != nil {
		t.Fatal(err)
	}
	read, readErr := io.ReadAll(delivery.Reader)
	if err := errors.Join(readErr, delivery.Reader.Close()); err != nil || string(read) != body || store.opens != 1 {
		t.Fatalf("delivered %q after %d opens: %v", read, store.opens, err)
	}
	if _, err := browser.AuthorizeDerivative(ctx, fixture.UserID, fixture.SourceDerivativeID,
		ByteRange{Present: true, Start: 64, End: -1}); !errors.Is(err, storage.ErrRangeNotSatisfiable) {
		t.Fatalf("range behind the end: error = %v", err)
	}

	const nobody = "00000000-0000-4000-8000-000000000001"
	if _, err := browser.AuthorizeDerivative(ctx, nobody, fixture.SourceDerivativeID, ByteRange{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("somebody without an account: error = %v, want ErrNotFound", err)
	}
	if _, err := browser.AuthorizeDerivative(ctx, fixture.UserID, nobody, ByteRange{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown preview: error = %v, want ErrNotFound", err)
	}
	if _, err := browser.OpenDerivative(ctx, DerivativeAuthorization{
		MediaType: authorization.MediaType, SHA256: authorization.SHA256, Bytes: 64, Length: 64,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("made-up authorisation: error = %v, want ErrNotFound", err)
	}
	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.library_memberships
		SET state = 'revoked', revoked_at = clock_timestamp(),
			membership_revision = membership_revision + 1, updated_at = clock_timestamp()
		WHERE library_id = $1::uuid AND user_id = $2::uuid`, fixture.LibraryID, fixture.UserID)
	if _, err := browser.AuthorizeDerivative(ctx, fixture.UserID, fixture.SourceDerivativeID, ByteRange{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after the membership ended: error = %v, want ErrNotFound", err)
	}
	if store.opens != 1 {
		t.Fatalf("the store was asked %d times, want only the one permitted time", store.opens)
	}

	if err := store.Delete(ctx, objectKey); err != nil {
		t.Fatal(err)
	}
	if _, err := browser.OpenDerivative(ctx, authorization); !errors.Is(err, storage.ErrObjectNotFound) {
		t.Fatalf("file gone from the disk: error = %v, want ErrObjectNotFound", err)
	}
}
