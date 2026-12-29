package catalog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

var (
	ErrAccessDenied = errors.New("catalog access is not permitted")
	// ErrPlaceWithheld is about an original that says more about its place than
	// this person may know. The photo itself they can see.
	ErrPlaceWithheld = errors.New("the original has the exact place in it")
)

// ByteRange is one normalized single range. End=-1 means through EOF. When
// Suffix is true, Start is the requested suffix length.
type ByteRange struct {
	Present bool
	Start   int64
	End     int64
	Suffix  bool
}

type Delivery struct {
	Reader    io.ReadCloser
	MediaType string
	Filename  string
	SHA256    string
	Bytes     int64
	Offset    int64
	Length    int64
	Original  bool
}

type GalleryService interface {
	RequestPreviews(ctx context.Context, userID, sessionID string, assetIDs []string, large bool, priority int16) ([]PreviewedPhoto, error)
	OpenPreview(ctx context.Context, userID, previewID string, jxl bool) (Delivery, error)
	OpenPreviewFile(ctx context.Context, file previews.File) (Delivery, error)
	OpenOriginal(context.Context, string, string, ByteRange) (Delivery, error)
	PrepareDeepZoom(context.Context, string, string) (DeepZoomInfo, error)
	ReclaimDeepZoomCache(context.Context, string, string) (DeepZoomReclaimResult, error)
	DeepZoomInfo(context.Context, string, string) (DeepZoomInfo, error)
	OpenDeepZoomTile(context.Context, string, string, DeepZoomIIIFRequest) (Delivery, error)
}

// BrowserCatalog is the authorization-aware read side for the web client. It
// resolves opaque blob keys only after current membership checks and owns no
// source credentials.
type BrowserCatalog struct {
	pool     *pgxpool.Pool
	jobs     *jobs.Repository
	previews *previews.Repository
	stores   map[string]storage.ObjectStore
	// converter is for browsers and programs that cannot read JPEG XL.
	converter *media.Converter
}

func NewBrowserCatalog(pool *pgxpool.Pool, stores []storage.ObjectStore, converter *media.Converter) (*BrowserCatalog, error) {
	if pool == nil {
		return nil, fmt.Errorf("browser catalog requires a database pool")
	}
	storeMap := make(map[string]storage.ObjectStore, len(stores))
	for _, store := range stores {
		if store == nil || strings.TrimSpace(store.BackendKey()) == "" {
			return nil, fmt.Errorf("browser catalog store is invalid")
		}
		if _, exists := storeMap[store.BackendKey()]; exists {
			return nil, fmt.Errorf("browser catalog store key is duplicated")
		}
		storeMap[store.BackendKey()] = store
	}
	if len(storeMap) == 0 {
		return nil, fmt.Errorf("browser catalog requires at least one object store")
	}
	jobRepository, err := jobs.New(pool, jobs.Options{})
	if err != nil {
		return nil, fmt.Errorf("prepare browser catalog jobs: %w", err)
	}
	return &BrowserCatalog{
		pool: pool, jobs: jobRepository, previews: previews.New(pool, jobRepository), stores: storeMap, converter: converter,
	}, nil
}

func (catalog *BrowserCatalog) OpenOriginal(ctx context.Context, userID, assetID string, requested ByteRange) (Delivery, error) {
	if !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(assetID) {
		return Delivery{}, ErrNotFound
	}
	return catalog.openAuthorized(ctx, requested, true, `
		SELECT store.backend_key, current_revision_blob.object_key,
			current_revision_blob.sha256, current_revision_blob.byte_length,
			current_revision_blob.media_type, revision.source_filename, `+access.PlaceWithheldSQL+`
	`+currentOriginalAuthorizationSQL, assetID, userID)
}

// currentOriginalAuthorizationSQL contains the shared current-revision,
// membership, and source-authority check for original metadata and byte
// delivery. One statement sees one state of the database, so it needs no locks.
const currentOriginalAuthorizationSQL = `
		FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = asset.current_revision_id
		 AND revision.asset_id = asset.asset_id
		 AND revision.library_id = asset.library_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id
		 AND current_revision_blob.library_id = revision.library_id
		JOIN carlina.libraries AS library ON library.library_id = asset.library_id
		JOIN carlina.stores AS store ON store.store_id = current_revision_blob.store_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = asset.library_id
		 AND membership.user_id = $2::uuid AND membership.state = 'active'
		JOIN carlina.users AS gallery_user
		  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
		WHERE asset.asset_id = $1::uuid AND asset.state = 'active'
		  AND revision.state = 'ready' AND current_revision_blob.state = 'available'
		  AND current_revision_blob.purpose IN ('original', 'cache', 'source')
		  AND store.state IN ('active', 'read_only')
		  AND ` + access.CurrentAssetSourceVisibilitySQL

func (catalog *BrowserCatalog) openAuthorized(ctx context.Context, requested ByteRange, original bool,
	query string, arguments ...any,
) (Delivery, error) {
	var backendKey, objectKey string
	var placeWithheld bool
	var delivery Delivery
	err := catalog.pool.QueryRow(ctx, query, arguments...).Scan(
		&backendKey, &objectKey, &delivery.SHA256, &delivery.Bytes,
		&delivery.MediaType, &delivery.Filename, &placeWithheld,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Delivery{}, ErrNotFound
	}
	if err != nil {
		return Delivery{}, fmt.Errorf("authorize gallery object delivery: %w", err)
	}
	if placeWithheld {
		return Delivery{}, ErrPlaceWithheld
	}
	offset, length, err := normalizeByteRange(requested, delivery.Bytes)
	if err != nil {
		return Delivery{}, err
	}
	store, exists := catalog.stores[backendKey]
	if !exists {
		return Delivery{}, fmt.Errorf("gallery object store is unavailable")
	}
	object, err := store.Open(ctx, objectKey, offset, length)
	if err != nil {
		return Delivery{}, err
	}
	delivery.Reader = object.Reader
	delivery.Offset = object.Offset
	delivery.Length = object.Length
	delivery.Original = original
	return delivery, nil
}

func normalizeByteRange(requested ByteRange, total int64) (int64, int64, error) {
	if total < 1 {
		return 0, 0, storage.ErrRangeNotSatisfiable
	}
	if !requested.Present {
		return 0, -1, nil
	}
	if requested.Suffix {
		if requested.Start < 1 {
			return 0, 0, storage.ErrRangeNotSatisfiable
		}
		length := min(requested.Start, total)
		return total - length, length, nil
	}
	if requested.Start < 0 || requested.Start >= total || requested.End < -1 ||
		(requested.End >= 0 && requested.End < requested.Start) {
		return 0, 0, storage.ErrRangeNotSatisfiable
	}
	end := requested.End
	if end < 0 || end >= total {
		end = total - 1
	}
	return requested.Start, end - requested.Start + 1, nil
}
