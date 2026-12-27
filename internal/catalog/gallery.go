package catalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/deliverytelemetry"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativecache"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

var (
	ErrAccessDenied                 = errors.New("catalog access is not permitted")
	ErrUnsupportedDerivativeVariant = errors.New("derivative recipe or format is not available in the active policy")
)

const maximumTimelinePage = 200

type TimelineOptions struct {
	LibraryIDs []string
	Limit      int
	Cursor     string
	// CaptureFactProjection is an explicit compatibility gate. Older browser
	// decoders keep the v1 item shape until they opt into these extra fields.
	CaptureFactProjection bool
	// CaptureFactProjectionV2 permits policy-derived provenance and canonical
	// timezone only with the exact v2 header; v1 retains its frozen shape.
	CaptureFactProjectionV2 bool
	// CaptureFactProjectionV3 permits the user-correction authority and its
	// explicit fixed UTC offset. Absent, v1, and v2 projections stay frozen.
	CaptureFactProjectionV3 bool
	DateBasis               string
	Direction               string
	// Sort is the closed successor ordering vocabulary. An absent value derives
	// from the legacy DateBasis/Direction pair.
	Sort   string
	After  *time.Time
	Before *time.Time
	Filter CatalogFilter
	// Expression is the bounded v1 OR-of-AND catalog successor. It is kept
	// separate from Filter so the older scalar contract remains stable.
	Expression *CatalogExpression
	SourceKind string
	SourceID   string
	Folder     string
	Location   string
	// folderDefaulted distinguishes the canonical root produced from an absent
	// browser folder from an explicitly supplied root. The API normalizes once
	// before BrowserCatalog normalizes defensively a second time.
	folderDefaulted bool
}

type TimelinePage struct {
	Items      []TimelineItem `json:"items"`
	NextCursor string         `json:"next_cursor,omitempty"`
	// Sort is present only for an opaque Places-result page, where the
	// server projects the sealed ordering used by the browser grouping.
	Sort string `json:"sort,omitempty"`
}

type TimelineItem struct {
	AssetID     string     `json:"asset_id"`
	RevisionID  string     `json:"revision_id"`
	LibraryID   string     `json:"library_id"`
	LibraryName string     `json:"library_name"`
	Filename    string     `json:"filename"`
	Width       int        `json:"width"`
	Height      int        `json:"height"`
	CapturedAt  *time.Time `json:"captured_at,omitempty"`
	// CapturedLocal is a camera wall timestamp formatted without a timezone.
	// It is present only through the explicit date-fact projection.
	CapturedLocal         string                 `json:"captured_local,omitempty"`
	CaptureProvenance     string                 `json:"capture_provenance,omitempty"`
	CaptureTimezone       string                 `json:"capture_timezone,omitempty"`
	CapturePrecision      string                 `json:"capture_precision,omitempty"`
	CaptureOffsetMinutes  *int16                 `json:"capture_offset_minutes,omitempty"`
	CreatedAt             time.Time              `json:"created_at"`
	DateBasis             string                 `json:"date_basis"`
	SortAt                time.Time              `json:"-"`
	CaptureRank           int                    `json:"-"`
	SortFilename          string                 `json:"-"`
	FocalX                float64                `json:"focal_x"`
	FocalY                float64                `json:"focal_y"`
	Derivatives           []GalleryDerivative    `json:"derivatives"`
	DerivativeNegotiation *DerivativeNegotiation `json:"derivative_negotiation,omitempty"`
}

type GalleryDerivative struct {
	ID        string `json:"id"`
	Recipe    string `json:"recipe"`
	Format    string `json:"format"`
	MediaType string `json:"media_type"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	Bytes     int64  `json:"bytes"`
}

// DerivativeNegotiation is the safe policy projection a browser uses to
// select one allowed derivative format for a named recipe class. It contains
// no policy digest, storage, scheduler, or encoder details.
type DerivativeNegotiation struct {
	PolicyVersion    int      `json:"policy_version"`
	CatalogueFormats []string `json:"catalogue_formats"`
	BrowsingFormats  []string `json:"browsing_formats"`
}

type DerivativeRequest struct {
	Recipe  string   `json:"recipe"`
	Formats []string `json:"formats,omitempty"`
	// Intent is absent for the compatibility/default visible request. An
	// explicitly supplied intent must be one of the closed values accepted by
	// the active derivative-policy generation.
	Intent                   *string `json:"intent,omitempty"`
	ClientNegotiationVersion int     `json:"-"`
}

type DerivativeRequestItem struct {
	Format     string             `json:"format"`
	MediaType  string             `json:"media_type"`
	State      string             `json:"state"`
	Derivative *GalleryDerivative `json:"derivative,omitempty"`
}

type DerivativeRequestResult struct {
	AssetID    string                  `json:"asset_id"`
	RevisionID string                  `json:"revision_id"`
	Recipe     string                  `json:"recipe"`
	Created    bool                    `json:"created"`
	Items      []DerivativeRequestItem `json:"items"`
}

// ByteRange is one normalized single range. End=-1 means through EOF. When
// Suffix is true, Start is the requested suffix length.
type ByteRange struct {
	Present bool
	Start   int64
	End     int64
	Suffix  bool
}

type Delivery struct {
	Reader      io.ReadCloser
	MediaType   string
	Filename    string
	SHA256      string
	Bytes       int64
	Offset      int64
	Length      int64
	Original    bool
	Telemetry   DeliveryTelemetry `json:"-"`
	cacheFill   *derivativeCacheFill
	cacheReader io.Reader
}

// DerivativeAuthorization is the safe, normalized projection of one current
// derivative delivery authorization. The public fields are sufficient for an
// HTTP response; the private binding is the only authority that may open the
// corresponding object store body.
type DerivativeAuthorization struct {
	MediaType string
	SHA256    string
	Bytes     int64
	Offset    int64
	Length    int64

	private *derivativeAuthorization
}

type derivativeAuthorization struct {
	owner          *BrowserCatalog
	backendKey     string
	objectKey      string
	store          storage.ObjectStore
	openLength     int64
	filename       string
	telemetry      DeliveryTelemetry
	mediaType      string
	sha256         string
	bytes          int64
	offset         int64
	length         int64
	requestedRange bool
	cacheKey       derivativecache.Key
}

// DeliveryTelemetry is private, ephemeral request instrumentation for a
// successfully authorized derivative delivery. It intentionally contains only
// closed classification labels and local durations: never object keys, stores,
// identities, raw errors, or bytes.
type DeliveryTelemetry struct {
	Recipe                string        `json:"-"`
	Format                string        `json:"-"`
	Source                string        `json:"-"`
	AuthorizationDuration time.Duration `json:"-"`
	CacheLookupDuration   time.Duration `json:"-"`
	CacheLookupObserved   bool          `json:"-"`
	SourceOpenDuration    time.Duration `json:"-"`
	SourceOpenObserved    bool          `json:"-"`
}

type derivativeCacheFill struct {
	fill     *derivativecache.Fill
	digest   hash.Hash
	expected [sha256.Size]byte
	bytes    int64
	active   bool
}

type derivativeCacheReader struct {
	reader *Delivery
}

func (reader *derivativeCacheReader) Read(buffer []byte) (int, error) {
	read, err := reader.reader.Reader.Read(buffer)
	fill := reader.reader.cacheFill
	if read > 0 && fill != nil && fill.active {
		written, fillErr := fill.fill.Write(buffer[:read])
		if fillErr != nil || written != read {
			_ = fill.fill.Abort()
			fill.active = false
		} else {
			_, _ = fill.digest.Write(buffer[:read])
			fill.bytes += int64(read)
		}
	}
	return read, err
}

// DerivativeReader returns the body reader with an optional cache-fill tee.
// Cache-write failures are deliberately swallowed so they cannot change a
// successful visible delivery.
func (delivery *Delivery) DerivativeReader() io.Reader {
	if delivery == nil || delivery.cacheFill == nil {
		if delivery == nil {
			return nil
		}
		return delivery.Reader
	}
	if delivery.cacheReader == nil {
		delivery.cacheReader = &derivativeCacheReader{reader: delivery}
	}
	return delivery.cacheReader
}

// FinalizeDerivativeCache publishes a fill only after the complete body was
// accepted by the HTTP writer and its digest/length match the authorized
// immutable blob. Every other path aborts the reservation.
func (delivery *Delivery) FinalizeDerivativeCache(success bool, accepted int64) {
	if delivery == nil || delivery.cacheFill == nil {
		return
	}
	fill := delivery.cacheFill
	delivery.cacheFill = nil
	if !success || accepted != delivery.Length || !fill.active || fill.bytes != delivery.Bytes ||
		!equalDigest(fill.digest.Sum(nil), fill.expected[:]) {
		_ = fill.fill.Abort()
		return
	}
	if err := fill.fill.Commit(); err != nil {
		_ = fill.fill.Abort()
	}
}

func equalDigest(left, right []byte) bool {
	if len(left) != len(right) {
		return false
	}
	var difference byte
	for index := range left {
		difference |= left[index] ^ right[index]
	}
	return difference == 0
}

// deliveryTelemetryError preserves the storage error's ordinary wrapping
// semantics while carrying the safe, private telemetry that was established
// after catalog authorization succeeded.
type deliveryTelemetryError struct {
	err       error
	telemetry DeliveryTelemetry
}

func (err *deliveryTelemetryError) Error() string { return err.err.Error() }
func (err *deliveryTelemetryError) Unwrap() error { return err.err }

// DeliveryTelemetryFromError returns telemetry only for a store-open failure
// that followed a fully authorized derivative delivery. It never turns an
// authorization, malformed, stale, original, or deep-zoom failure into a
// timing observation.
func DeliveryTelemetryFromError(err error) (DeliveryTelemetry, bool) {
	var telemetryError *deliveryTelemetryError
	if !errors.As(err, &telemetryError) {
		return DeliveryTelemetry{}, false
	}
	return telemetryError.telemetry, true
}

// DownloadOptions is the deliberately small, revision-bound download manifest.
// The original remains a distinct byte-identical action. Derived choices are
// limited to executable v3 full-frame variants and contain no source, storage,
// policy, runtime, job, or object-key facts.
type DownloadOptions struct {
	AssetID                  string                     `json:"asset_id"`
	RevisionID               string                     `json:"revision_id"`
	Filename                 string                     `json:"filename"`
	MediaType                string                     `json:"media_type"`
	Bytes                    int64                      `json:"bytes"`
	Width                    int                        `json:"width"`
	Height                   int                        `json:"height"`
	RangeSupported           bool                       `json:"range_supported"`
	DerivativeDownloadsState string                     `json:"derivative_downloads_state"`
	Derivatives              []DerivativeDownloadChoice `json:"derivatives"`
}

// DerivativeDownloadChoice is one exact, server-authorized full-frame
// download. URL and byte facts exist only for a published output. A missing
// enabled output is queueable; no request identity or failure detail is
// released to the browser.
type DerivativeDownloadChoice struct {
	Purpose   string `json:"purpose"`
	Recipe    string `json:"recipe"`
	Format    string `json:"format"`
	MediaType string `json:"media_type"`
	State     string `json:"state"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	Bytes     int64  `json:"bytes,omitempty"`
	URL       string `json:"url,omitempty"`
}

type GalleryService interface {
	Timeline(context.Context, string, TimelineOptions) (TimelinePage, error)
	Folders(context.Context, string, FolderOptions) (FolderPage, error)
	RequestDerivatives(context.Context, string, string, DerivativeRequest) (DerivativeRequestResult, error)
	AuthorizeDerivative(context.Context, string, string, ByteRange) (DerivativeAuthorization, error)
	OpenDerivative(context.Context, DerivativeAuthorization) (Delivery, error)
	OpenOriginal(context.Context, string, string, ByteRange) (Delivery, error)
	OpenOriginalRevision(context.Context, string, string, string, ByteRange) (Delivery, error)
	DownloadOptions(context.Context, string, string) (DownloadOptions, error)
	PrepareDeepZoom(context.Context, string, string) (DeepZoomInfo, error)
	ReclaimDeepZoomCache(context.Context, string, string) (DeepZoomReclaimResult, error)
	DeepZoomInfo(context.Context, string, string) (DeepZoomInfo, error)
	OpenDeepZoomTile(context.Context, string, string, DeepZoomIIIFRequest) (Delivery, error)
}

// BrowserCatalog is the authorization-aware read side for the web client. It
// resolves opaque blob keys only after current membership checks and owns no
// source credentials.
type BrowserCatalog struct {
	pool   *pgxpool.Pool
	jobs   *jobs.Repository
	stores map[string]storage.ObjectStore
	cache  *derivativecache.Cache
}

type BrowserCatalogOptions struct {
	DerivativeCache *derivativecache.Cache
}

func NewBrowserCatalog(pool *pgxpool.Pool, stores []storage.ObjectStore) (*BrowserCatalog, error) {
	return NewBrowserCatalogWithOptions(pool, stores, BrowserCatalogOptions{})
}

func NewBrowserCatalogWithOptions(pool *pgxpool.Pool, stores []storage.ObjectStore, options BrowserCatalogOptions) (*BrowserCatalog, error) {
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
	return &BrowserCatalog{pool: pool, jobs: jobRepository, stores: storeMap, cache: options.DerivativeCache}, nil
}

func loadTimelineDerivatives(ctx context.Context, transaction pgx.Tx, items []TimelineItem) error {
	if len(items) == 0 {
		return nil
	}
	revisionIDs := make([]string, 0, len(items))
	itemByRevision := make(map[string]int, len(items))
	for index := range items {
		revisionIDs = append(revisionIDs, items[index].RevisionID)
		itemByRevision[items[index].RevisionID] = index
	}
	rows, err := transaction.Query(ctx, `
		SELECT DISTINCT ON (derivative.revision_id, recipe.recipe_key, format.format_key)
			derivative.revision_id::text, derivative.derivative_id::text,
			recipe.recipe_key, format.format_key, format.media_type,
			derivative.output_width, derivative.output_height, blob.byte_length
		FROM carlina.derivatives AS derivative
		JOIN carlina.assets AS asset
		  ON asset.asset_id = derivative.asset_id
		 AND asset.library_id = derivative.library_id
		 AND asset.current_revision_id = derivative.revision_id
		 AND asset.focal_revision = derivative.source_focal_revision
		JOIN carlina.blobs AS blob
		  ON blob.blob_id = derivative.blob_id
		 AND blob.library_id = derivative.library_id
		 AND blob.purpose = 'derivative' AND blob.state = 'available'
		JOIN carlina.libraries AS library ON library.library_id = derivative.library_id
		JOIN carlina.library_derivative_policy_executable_current AS binding ON binding.library_id = library.library_id
		 AND binding.binding_id = derivative.derivative_policy_binding_id
		 AND binding.generation = derivative.derivative_policy_binding_generation
		JOIN carlina.derivative_variants AS variant
		  ON variant.variant_id = derivative.variant_id
		 AND variant.policy_id = binding.policy_id
		JOIN carlina.derivative_recipes AS recipe
		  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
		JOIN carlina.derivative_formats AS format
		  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
		WHERE derivative.revision_id = ANY($1::uuid[])
		  AND asset.state = 'active'
		ORDER BY derivative.revision_id, recipe.recipe_key, format.format_key,
			derivative.generation DESC, derivative.completed_at DESC
	`, revisionIDs)
	if err != nil {
		return fmt.Errorf("query gallery derivatives: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var revisionID string
		var derivative GalleryDerivative
		if err := rows.Scan(&revisionID, &derivative.ID, &derivative.Recipe,
			&derivative.Format, &derivative.MediaType, &derivative.Width,
			&derivative.Height, &derivative.Bytes); err != nil {
			return fmt.Errorf("scan gallery derivative: %w", err)
		}
		if index, exists := itemByRevision[revisionID]; exists {
			items[index].Derivatives = append(items[index].Derivatives, derivative)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate gallery derivatives: %w", err)
	}
	if err := loadTimelineDerivativeNegotiations(ctx, transaction, items); err != nil {
		return fmt.Errorf("load gallery derivative negotiation: %w", err)
	}
	return nil
}

func (catalog *BrowserCatalog) AuthorizeDerivative(ctx context.Context, userID, derivativeID string, requested ByteRange) (DerivativeAuthorization, error) {
	if !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(derivativeID) {
		return DerivativeAuthorization{}, ErrNotFound
	}
	var backendKey, objectKey, recipeKey, formatKey string
	var filename string
	var authorization DerivativeAuthorization
	authorizationStarted := time.Now()
	err := catalog.pool.QueryRow(ctx, `
		SELECT store.backend_key, blob.object_key, blob.sha256, blob.byte_length,
			blob.media_type, revision.source_filename, recipe.recipe_key, format.format_key
		FROM carlina.derivatives AS derivative
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = derivative.revision_id
		 AND revision.asset_id = derivative.asset_id
		 AND revision.library_id = derivative.library_id
		JOIN carlina.assets AS asset
		  ON asset.asset_id = revision.asset_id AND asset.current_revision_id = revision.revision_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id
		 AND current_revision_blob.library_id = revision.library_id
		JOIN carlina.libraries AS library ON library.library_id = derivative.library_id
		JOIN carlina.library_derivative_policy_executable_current AS binding ON binding.library_id = library.library_id
		 AND binding.binding_id = derivative.derivative_policy_binding_id
		 AND binding.generation = derivative.derivative_policy_binding_generation
		JOIN carlina.derivative_variants AS variant
		  ON variant.variant_id = derivative.variant_id AND variant.policy_id = binding.policy_id
		JOIN carlina.derivative_recipes AS recipe
		  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
		JOIN carlina.derivative_formats AS format
		  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
		JOIN carlina.blobs AS blob
		  ON blob.blob_id = derivative.blob_id AND blob.library_id = derivative.library_id
		JOIN carlina.stores AS store ON store.store_id = blob.store_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = derivative.library_id
		 AND membership.user_id = $2::uuid AND membership.state = 'active'
		JOIN carlina.users AS gallery_user
		  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
		WHERE derivative.derivative_id = $1::uuid
		  AND derivative.blob_id IS NOT NULL
		  AND asset.state = 'active' AND revision.state = 'ready'
		  AND asset.focal_revision = derivative.source_focal_revision
		  AND blob.purpose = 'derivative' AND blob.state = 'available'
		  AND store.state IN ('active', 'read_only')
		  AND `+access.CurrentAssetSourceVisibilitySQL+`
	`, derivativeID, userID).Scan(
		&backendKey, &objectKey, &authorization.SHA256, &authorization.Bytes,
		&authorization.MediaType, &filename, &recipeKey, &formatKey,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return DerivativeAuthorization{}, ErrNotFound
	}
	if err != nil {
		return DerivativeAuthorization{}, fmt.Errorf("authorize gallery object delivery: %w", err)
	}
	telemetry := DeliveryTelemetry{
		Recipe:                normalizeDeliveryTelemetryRecipe(recipeKey),
		Format:                normalizeDeliveryTelemetryFormat(formatKey),
		Source:                deliverytelemetry.SourcePersistentStore,
		AuthorizationDuration: time.Since(authorizationStarted),
	}
	offset, openLength, err := normalizeByteRange(requested, authorization.Bytes)
	if err != nil {
		return DerivativeAuthorization{}, err
	}
	decodedSHA, decodeErr := hex.DecodeString(authorization.SHA256)
	if decodeErr != nil || len(decodedSHA) != sha256.Size {
		return DerivativeAuthorization{}, ErrNotFound
	}
	var cacheSHA [sha256.Size]byte
	copy(cacheSHA[:], decodedSHA)
	store, exists := catalog.stores[backendKey]
	if !exists {
		return DerivativeAuthorization{}, &deliveryTelemetryError{
			err:       fmt.Errorf("gallery object store is unavailable"),
			telemetry: telemetry,
		}
	}
	length := openLength
	if length < 0 {
		length = authorization.Bytes
	}
	authorization.Offset = offset
	authorization.Length = length
	authorization.private = &derivativeAuthorization{
		owner:          catalog,
		backendKey:     backendKey,
		objectKey:      objectKey,
		store:          store,
		openLength:     openLength,
		filename:       filename,
		telemetry:      telemetry,
		mediaType:      authorization.MediaType,
		sha256:         authorization.SHA256,
		bytes:          authorization.Bytes,
		offset:         authorization.Offset,
		length:         authorization.Length,
		requestedRange: requested.Present,
		cacheKey: derivativecache.Key{
			BackendKey: backendKey, ObjectKey: objectKey, SHA256: cacheSHA, Bytes: authorization.Bytes,
		},
	}
	return authorization, nil
}

func (catalog *BrowserCatalog) OpenDerivative(ctx context.Context, authorization DerivativeAuthorization) (Delivery, error) {
	private := authorization.private
	if private == nil || private.owner != catalog || private.store == nil ||
		private.backendKey == "" || private.objectKey == "" ||
		authorization.MediaType != private.mediaType || authorization.SHA256 != private.sha256 ||
		authorization.Bytes != private.bytes || authorization.Offset != private.offset ||
		authorization.Length != private.length || private.store.BackendKey() != private.backendKey {
		return Delivery{}, ErrNotFound
	}
	store, exists := catalog.stores[private.backendKey]
	if !exists || store.BackendKey() != private.backendKey {
		return Delivery{}, ErrNotFound
	}
	telemetry := private.telemetry
	if catalog.cache != nil && catalog.cache.Stats().Enabled {
		lookupStarted := time.Now()
		cached, lookupErr := catalog.cache.Lookup(private.cacheKey, authorization.Offset, authorization.Length)
		telemetry.CacheLookupDuration = time.Since(lookupStarted)
		telemetry.CacheLookupObserved = true
		if lookupErr == nil {
			telemetry.Source = deliverytelemetry.SourceRAMCache
			return Delivery{
				Reader:    cached,
				MediaType: authorization.MediaType,
				Filename:  private.filename,
				SHA256:    authorization.SHA256,
				Bytes:     authorization.Bytes,
				Offset:    authorization.Offset,
				Length:    authorization.Length,
				Telemetry: telemetry,
			}, nil
		}
	}
	var fill *derivativeCacheFill
	if catalog.cache != nil && !private.requestedRange && authorization.Offset == 0 && authorization.Length == authorization.Bytes && catalog.cache.Stats().Enabled {
		if token, fillErr := catalog.cache.BeginFill(private.cacheKey, derivativecache.Ordinary); fillErr == nil {
			fill = &derivativeCacheFill{fill: token, digest: sha256.New(), expected: private.cacheKey.SHA256, active: true}
		}
	}
	openStarted := time.Now()
	object, err := private.store.Open(ctx, private.objectKey, authorization.Offset, private.openLength)
	telemetry.SourceOpenDuration = time.Since(openStarted)
	telemetry.SourceOpenObserved = true
	if err != nil {
		if fill != nil {
			_ = fill.fill.Abort()
		}
		return Delivery{}, &deliveryTelemetryError{err: err, telemetry: telemetry}
	}
	return Delivery{
		Reader:    object.Reader,
		MediaType: authorization.MediaType,
		Filename:  private.filename,
		SHA256:    authorization.SHA256,
		Bytes:     authorization.Bytes,
		Offset:    authorization.Offset,
		Length:    authorization.Length,
		Telemetry: telemetry,
		cacheFill: fill,
	}, nil
}

func (catalog *BrowserCatalog) OpenOriginal(ctx context.Context, userID, assetID string, requested ByteRange) (Delivery, error) {
	if !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(assetID) {
		return Delivery{}, ErrNotFound
	}
	return catalog.openAuthorized(ctx, requested, true, `
		SELECT store.backend_key, current_revision_blob.object_key,
			current_revision_blob.sha256, current_revision_blob.byte_length,
			current_revision_blob.media_type, revision.source_filename
	`+currentOriginalAuthorizationSQL(false), assetID, userID)
}

// OpenOriginalRevision reads the original only when expectedRevisionID still
// names the asset's current ready revision. It lets a browser bind a download
// action to the metadata it has just confirmed rather than silently crossing a
// revision change between that confirmation and the byte request.
func (catalog *BrowserCatalog) OpenOriginalRevision(ctx context.Context, userID, assetID, expectedRevisionID string, requested ByteRange) (Delivery, error) {
	if !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(assetID) || !uuidPattern.MatchString(expectedRevisionID) {
		return Delivery{}, ErrNotFound
	}
	return catalog.openAuthorized(ctx, requested, true, `
		SELECT store.backend_key, current_revision_blob.object_key,
			current_revision_blob.sha256, current_revision_blob.byte_length,
			current_revision_blob.media_type, revision.source_filename
	`+currentOriginalAuthorizationSQL(true), assetID, userID, expectedRevisionID)
}

// DownloadOptions returns only the browser-safe facts needed to decide how an
// authenticated library member should request the current original. Its
// predicate and row locks intentionally match OpenOriginal so a download UI
// cannot observe an original that the delivery endpoint would subsequently
// conceal.
func (catalog *BrowserCatalog) DownloadOptions(ctx context.Context, userID, assetID string) (DownloadOptions, error) {
	if !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(assetID) {
		return DownloadOptions{}, ErrNotFound
	}
	transaction, err := catalog.pool.Begin(ctx)
	if err != nil {
		return DownloadOptions{}, fmt.Errorf("begin download manifest: %w", err)
	}
	defer rollback(transaction)
	// Runtime activation locks this singleton first; policy activation then
	// locks the library. Use the same order so the executable-current view
	// cannot change between the manifest's policy and variant reads.
	var installationLocked bool
	if err := transaction.QueryRow(ctx, `
		SELECT singleton FROM carlina.installation WHERE singleton FOR SHARE
	`).Scan(&installationLocked); err != nil || !installationLocked {
		if err == nil || errors.Is(err, pgx.ErrNoRows) {
			return DownloadOptions{}, ErrConfigurationConflict
		}
		return DownloadOptions{}, fmt.Errorf("lock download manifest runtime authority: %w", err)
	}
	var options DownloadOptions
	var libraryID string
	err = transaction.QueryRow(ctx, `
		SELECT asset.asset_id::text, revision.revision_id::text,
			revision.source_filename, current_revision_blob.media_type,
			current_revision_blob.byte_length, revision.width, revision.height,
			asset.library_id::text
	`+currentOriginalAuthorizationSQL(false), assetID, userID).Scan(
		&options.AssetID, &options.RevisionID, &options.Filename,
		&options.MediaType, &options.Bytes, &options.Width, &options.Height, &libraryID,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return DownloadOptions{}, ErrNotFound
	}
	if err != nil {
		return DownloadOptions{}, fmt.Errorf("authorize original download options: %w", err)
	}
	options.RangeSupported = true
	options.DerivativeDownloadsState = "unavailable"
	options.Derivatives = []DerivativeDownloadChoice{}

	// A library can be browsed before its policy is executable. Keep that state
	// explicit instead of turning absent output into a misleading queueable
	// variant. This remains v3-only: historical policy shapes have no successor
	// download contract.
	var executableV3 bool
	err = transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM carlina.library_derivative_policy_executable_current AS binding
			JOIN carlina.derivative_policies AS policy
			  ON policy.policy_id = binding.policy_id
			 AND policy.definition_digest = binding.policy_definition_digest
			WHERE binding.library_id = $1::uuid AND policy.version = 3
		)
	`, libraryID).Scan(&executableV3)
	if err != nil {
		return DownloadOptions{}, fmt.Errorf("check executable download policy: %w", err)
	}
	if executableV3 {
		policies, err := loadBrowserDerivativePolicies(ctx, transaction, []string{libraryID})
		if err != nil {
			return DownloadOptions{}, err
		}
		policy, exists := policies[libraryID]
		if !exists || policy.Negotiation.PolicyVersion != derivativepolicy.Version {
			return DownloadOptions{}, ErrConfigurationConflict
		}
		choices, err := loadDerivativeDownloadChoices(ctx, transaction, assetID, userID, policy)
		if err != nil {
			return DownloadOptions{}, err
		}
		if len(choices) > 0 {
			options.DerivativeDownloadsState = "available"
			options.Derivatives = choices
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return DownloadOptions{}, fmt.Errorf("commit download manifest: %w", err)
	}
	return options, nil
}

func loadDerivativeDownloadChoices(ctx context.Context, transaction pgx.Tx, assetID, userID string, policy browserDerivativePolicy) ([]DerivativeDownloadChoice, error) {
	rows, err := transaction.Query(ctx, `
		SELECT derivative_store.state, recipe.recipe_key, format.format_key, format.media_type,
			derivative.derivative_id::text, derivative.output_width, derivative.output_height,
			CASE WHEN published_store.store_id IS NOT NULL THEN blob.byte_length END,
			COALESCE(job.state, operation_job.state)
		FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = asset.current_revision_id
		 AND revision.asset_id = asset.asset_id AND revision.library_id = asset.library_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id AND current_revision_blob.library_id = revision.library_id
		JOIN carlina.libraries AS library ON library.library_id = asset.library_id
		LEFT JOIN carlina.stores AS derivative_store
		  ON derivative_store.store_id = library.derivative_store_id
		JOIN carlina.library_derivative_policy_executable_current AS binding ON binding.library_id = library.library_id
		JOIN carlina.derivative_policies AS policy
		  ON policy.policy_id = binding.policy_id AND policy.definition_digest = binding.policy_definition_digest AND policy.version = 3
		JOIN carlina.derivative_variants AS variant ON variant.policy_id = policy.policy_id
		JOIN carlina.derivative_recipes AS recipe
		  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = policy.policy_id
		JOIN carlina.derivative_formats AS format
		  ON format.format_id = variant.format_id AND format.policy_id = policy.policy_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = asset.library_id AND membership.user_id = $2::uuid AND membership.state = 'active'
		JOIN carlina.users AS gallery_user
		  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
		LEFT JOIN LATERAL (
			SELECT candidate.*
			FROM carlina.derivatives AS candidate
			WHERE candidate.revision_id = revision.revision_id AND candidate.variant_id = variant.variant_id
			  AND candidate.source_focal_revision = asset.focal_revision
			  AND candidate.derivative_policy_binding_id = binding.binding_id
			  AND candidate.derivative_policy_binding_generation = binding.generation
			ORDER BY candidate.generation DESC
			LIMIT 1
		) AS derivative ON true
		LEFT JOIN carlina.jobs AS job ON job.job_id = derivative.job_id
		LEFT JOIN carlina.derivative_operations AS operation ON operation.operation_id = derivative.operation_id
		LEFT JOIN carlina.jobs AS operation_job ON operation_job.job_id = operation.job_id
		LEFT JOIN carlina.blobs AS blob
		  ON blob.blob_id = derivative.blob_id
		 AND blob.library_id = derivative.library_id
		 AND blob.purpose = 'derivative' AND blob.state = 'available'
		LEFT JOIN carlina.stores AS published_store
		  ON published_store.store_id = blob.store_id
		 AND published_store.state IN ('active', 'read_only')
		WHERE asset.asset_id = $1::uuid AND asset.state = 'active' AND revision.state = 'ready'
		  AND current_revision_blob.state = 'available'
		  AND recipe.recipe_key IN ('catalogue', 'lightbox', 'screen')
		  AND `+access.CurrentAssetSourceVisibilitySQL+`
		ORDER BY CASE recipe.recipe_key WHEN 'catalogue' THEN 1 WHEN 'lightbox' THEN 2 ELSE 3 END,
			format.sort_order, format.format_key
	`, assetID, userID)
	if err != nil {
		return nil, fmt.Errorf("list derivative download choices: %w", err)
	}
	defer rows.Close()
	choices := make([]DerivativeDownloadChoice, 0, 9)
	for rows.Next() {
		var choice DerivativeDownloadChoice
		var derivativeStoreState, derivativeID, jobState sql.NullString
		var width, height sql.NullInt32
		var bytes sql.NullInt64
		if err := rows.Scan(&derivativeStoreState, &choice.Recipe, &choice.Format, &choice.MediaType, &derivativeID, &width, &height, &bytes, &jobState); err != nil {
			return nil, fmt.Errorf("scan derivative download choice: %w", err)
		}
		if !policy.Negotiation.AllowsRecipeFormat(choice.Recipe, derivativepolicy.OutputFormat(choice.Format)) {
			continue
		}
		choice.Purpose = derivativeDownloadPurpose(choice.Recipe)
		if derivativeID.Valid && width.Valid && width.Int32 > 0 && height.Valid && height.Int32 > 0 && bytes.Valid && bytes.Int64 > 0 {
			choice.State = "ready"
			choice.Width, choice.Height, choice.Bytes = int(width.Int32), int(height.Int32), bytes.Int64
			choice.URL = "/api/v1/gallery/derivatives/" + derivativeID.String
		} else if derivativeStoreState.String != "active" {
			// A read-only/offline destination cannot accept a new generation.
			// Published artifacts remain visible above when their own blob store is
			// deliverable, but missing or unfinished choices are not actionable.
			continue
		} else if !derivativeID.Valid {
			choice.State = "queueable"
		} else if jobState.String == "queued" || jobState.String == "waiting" {
			choice.State = "queued"
		} else if jobState.String == "running" {
			choice.State = "processing"
		} else {
			choice.State = "failed"
		}
		choices = append(choices, choice)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate derivative download choices: %w", err)
	}
	return choices, nil
}

func derivativeDownloadPurpose(recipe string) string {
	switch recipe {
	case "catalogue":
		return "library_preview"
	case "lightbox":
		return "review_size"
	case "screen":
		return "screen_size"
	default:
		return ""
	}
}

// currentOriginalAuthorizationSQL contains the shared current-revision,
// membership, and source-authority check for original metadata and byte
// delivery. The locks prevent a concurrent row mutation from interleaving with
// either authorization projection within this statement.
func currentOriginalAuthorizationSQL(revisionBound bool) string {
	revisionConstraint := ""
	if revisionBound {
		revisionConstraint = "\n\t\t  AND revision.revision_id = $3::uuid"
	}
	return `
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
		  AND ` + access.CurrentAssetSourceVisibilitySQL + revisionConstraint + `
		FOR SHARE OF asset, revision, current_revision_blob, library, store, membership, gallery_user
`
}

func (catalog *BrowserCatalog) openAuthorized(ctx context.Context, requested ByteRange, original bool,
	query string, arguments ...any,
) (Delivery, error) {
	var backendKey, objectKey string
	var delivery Delivery
	err := catalog.pool.QueryRow(ctx, query, arguments...).Scan(
		&backendKey, &objectKey, &delivery.SHA256, &delivery.Bytes,
		&delivery.MediaType, &delivery.Filename,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Delivery{}, ErrNotFound
	}
	if err != nil {
		return Delivery{}, fmt.Errorf("authorize gallery object delivery: %w", err)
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

func normalizeDeliveryTelemetryRecipe(recipe string) string {
	normalized := strings.ToLower(strings.TrimSpace(recipe))
	switch normalized {
	case "micro", "dense", "catalogue", "tile", "screen", "lightbox":
		return normalized
	default:
		return "other"
	}
}

func normalizeDeliveryTelemetryFormat(format string) string {
	normalized := strings.ToLower(strings.TrimSpace(format))
	switch normalized {
	case "jpeg", "jxl", "avif":
		return normalized
	default:
		return "other"
	}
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

func normalizeGalleryLibraryIDs(values []string) ([]string, error) {
	if len(values) > 1000 {
		return nil, fmt.Errorf("at most 1000 libraries may be selected")
	}
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if !uuidPattern.MatchString(value) {
			return nil, fmt.Errorf("library ID is invalid")
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	sort.Strings(result)
	return result, nil
}
