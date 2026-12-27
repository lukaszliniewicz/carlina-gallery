// Package places implements authorization-scoped spatial queries for photo
// locations. Renderers consume these types; they never authorize assets.
package places

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
)

const (
	// ContractVersion changes when viewport identity or response semantics change.
	ContractVersion = "places-v1"
	// MapLibreVersion is the exact browser renderer version tested with this contract.
	MapLibreVersion = "6.4.1"
	// MaxMercatorLatitude is the finite latitude limit of Web Mercator.
	MaxMercatorLatitude = 85.05112878
	defaultFeatureLimit = 2_000
	maximumFeatureLimit = 5_000
	// FilmstripContractVersion is deliberately separate from the renderer
	// contract. It contains hydrated card metadata rather than GeoJSON.
	FilmstripContractVersion = "places-filmstrip-v1"
	maximumFilmstripItems    = 64
)

var (
	ErrUnauthenticated = errors.New("map access requires authentication")
	ErrForbidden       = errors.New("map access is forbidden")
	// ErrFilmstripUnavailable conflates an unknown, foreign, stale, or no-longer
	// selectable overlay identity. It intentionally carries no location detail.
	ErrFilmstripUnavailable = errors.New("map filmstrip is unavailable")
	uuidPattern             = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

// Precision is the maximum coordinate precision an authorized scope may emit.
type Precision string

const (
	PrecisionExact  Precision = "exact"
	PrecisionCoarse Precision = "coarse"
	PrecisionHidden Precision = "hidden"
)

// LibraryAccess is an already-authorized library projection. It must be
// produced by the authorization layer, never directly from request input.
type LibraryAccess struct {
	LibraryID string    `json:"library_id"`
	Precision Precision `json:"precision"`
}

// Scope is the immutable authorization result for one map filter token.
// CacheKey must be a non-secret digest/revision, not a session or filter token.
type Scope struct {
	CacheKey string
	// UserID and Selector are private resolver output. They never enter a map
	// response, feature identity, URL, or persistent public projection.
	UserID              string
	Selector            catalogpredicate.Selector
	SelectorDigest      string
	Libraries           []LibraryAccess
	CoarseGeohashLength int
}

// Bounds describes one WGS84 viewport. West greater than east represents an
// antimeridian-crossing viewport.
type Bounds struct {
	West  float64
	South float64
	East  float64
	North float64
}

// ViewportQuery controls bounded server-side clustering.
type ViewportQuery struct {
	Bounds Bounds
	Zoom   int
	Limit  int
}

// Geometry is a GeoJSON point.
type Geometry struct {
	Type        string     `json:"type"`
	Coordinates [2]float64 `json:"coordinates"`
}

// FeatureProperties contains either one authorized photo or an aggregate.
type FeatureProperties struct {
	Kind       string     `json:"kind"`
	Count      int64      `json:"count"`
	Precision  Precision  `json:"precision"`
	AssetID    string     `json:"asset_id,omitempty"`
	RevisionID string     `json:"revision_id,omitempty"`
	CapturedAt *time.Time `json:"captured_at,omitempty"`
	Width      int        `json:"width,omitempty"`
	Height     int        `json:"height,omitempty"`
}

// Feature is a renderer-neutral GeoJSON feature.
type Feature struct {
	Type       string            `json:"type"`
	ID         string            `json:"id"`
	Geometry   Geometry          `json:"geometry"`
	Properties FeatureProperties `json:"properties"`
}

// Viewport is the complete private response for one authorized query.
type Viewport struct {
	Type            string     `json:"type"`
	ContractVersion string     `json:"contract_version"`
	Zoom            int        `json:"zoom"`
	Bounds          [4]float64 `json:"bounds"`
	Features        []Feature  `json:"features"`
	Truncated       bool       `json:"truncated"`
}

// AccessResolver exchanges a short-lived opaque filter token for an immutable
// server-side scope. Implementations must bind the token to the current user or
// share before returning.
type AccessResolver interface {
	ResolveMapAccess(context.Context, string) (Scope, error)
}

// ViewportService is implemented by the PostGIS repository.
type ViewportService interface {
	Viewport(context.Context, Scope, ViewportQuery) (Viewport, error)
}

// FilmstripInput is an already-decoded bounded selection from the current map
// viewport. Browser input never supplies asset, revision, library, coordinate,
// or grid identity beyond an opaque feature identity that is revalidated in the
// transaction snapshot.
type FilmstripInput struct {
	Kind       string
	Bounds     Bounds
	Zoom       int
	FeatureIDs []string
	FeatureID  string
}

// FilmstripMember is the private hand-off from Places to the API composition
// layer. It is not marshalled: only catalog may turn it into an authorized
// Timeline item, and the API later wraps that safe item with FeatureID.
type FilmstripMember struct {
	FeatureID  string
	AssetID    string
	RevisionID string
	LibraryID  string
}

// Filmstrip is a bounded private selection frontier. ReleasedCount is the
// number of currently released entries represented by the feature selection;
// Truncated reports when the returned member frontier is capped.
type Filmstrip struct {
	Kind          string
	FeatureID     string
	ReleasedCount int64
	Truncated     bool
	Members       []FilmstripMember
}

// FilmstripService validates a browser selection against the exact current
// viewport relation in the caller's repeatable-read transaction. The API owns
// catalog hydration so Places never imports catalog.
type FilmstripService interface {
	FilmstripInTransaction(context.Context, pgx.Tx, Scope, FilmstripInput) (Filmstrip, error)
}

func normalizeScope(scope Scope) (Scope, error) {
	scope.CacheKey = strings.TrimSpace(scope.CacheKey)
	if len(scope.CacheKey) < 1 || len(scope.CacheKey) > 256 {
		return Scope{}, fmt.Errorf("map scope cache key must contain 1 to 256 characters")
	}
	if len(scope.Libraries) < 1 || len(scope.Libraries) > 1_000 {
		return Scope{}, fmt.Errorf("map scope must contain 1 to 1000 libraries")
	}
	if scope.CoarseGeohashLength == 0 {
		scope.CoarseGeohashLength = 5
	}
	if scope.CoarseGeohashLength < 4 || scope.CoarseGeohashLength > 8 {
		return Scope{}, fmt.Errorf("coarse map precision must be a geohash length from 4 to 8")
	}
	// Direct repository fixtures historically construct a bare scope. Treat it
	// as the exact empty scalar selector; token and result paths always carry a
	// strict v7 selector and digest.
	if scope.Selector.Version == 0 && scope.Selector.Scalar == nil && scope.Selector.Expression == nil {
		scope.Selector = catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Scalar: &catalogpredicate.Filter{}}
	}
	selector, err := catalogpredicate.NormalizeSelector(scope.Selector)
	if err != nil {
		return Scope{}, fmt.Errorf("map scope selector: %w", err)
	}
	digest, err := catalogpredicate.SelectorDigest(selector)
	if err != nil {
		return Scope{}, fmt.Errorf("map scope selector digest: %w", err)
	}
	if scope.SelectorDigest != "" && scope.SelectorDigest != digest {
		return Scope{}, fmt.Errorf("map scope selector digest is invalid")
	}
	scope.Selector, scope.SelectorDigest = selector, digest
	scope.UserID = strings.ToLower(strings.TrimSpace(scope.UserID))
	if scope.UserID != "" && !uuidPattern.MatchString(scope.UserID) {
		return Scope{}, fmt.Errorf("map scope contains an invalid user identity")
	}
	if selector.Descriptor().Features&(catalogpredicate.HasAnalysisTags|catalogpredicate.HasText|catalogpredicate.HasTags|catalogpredicate.HasAlbum|catalogpredicate.HasPrivatePreferences|catalogpredicate.HasLibraryPreferences) != 0 && scope.UserID == "" {
		return Scope{}, fmt.Errorf("map scope selector requires a user identity")
	}

	// Access resolvers may cache immutable scopes between requests. Copy before
	// canonicalizing so validation cannot mutate shared authorization state.
	scope.Libraries = append([]LibraryAccess(nil), scope.Libraries...)
	seen := make(map[string]struct{}, len(scope.Libraries))
	for index := range scope.Libraries {
		access := &scope.Libraries[index]
		access.LibraryID = strings.ToLower(strings.TrimSpace(access.LibraryID))
		if !uuidPattern.MatchString(access.LibraryID) {
			return Scope{}, fmt.Errorf("map scope contains an invalid library identity")
		}
		if !access.Precision.valid() {
			return Scope{}, fmt.Errorf("map scope contains an invalid location precision")
		}
		if _, duplicate := seen[access.LibraryID]; duplicate {
			return Scope{}, fmt.Errorf("map scope contains a duplicate library")
		}
		seen[access.LibraryID] = struct{}{}
	}
	sort.Slice(scope.Libraries, func(left, right int) bool {
		return scope.Libraries[left].LibraryID < scope.Libraries[right].LibraryID
	})
	return scope, nil
}

func normalizeQuery(query ViewportQuery) (ViewportQuery, error) {
	values := []float64{query.Bounds.West, query.Bounds.South, query.Bounds.East, query.Bounds.North}
	for _, value := range values {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return ViewportQuery{}, fmt.Errorf("map bounds must be finite")
		}
	}
	if query.Bounds.West < -180 || query.Bounds.West > 180 ||
		query.Bounds.East < -180 || query.Bounds.East > 180 ||
		query.Bounds.West == query.Bounds.East {
		return ViewportQuery{}, fmt.Errorf("map longitude bounds are invalid")
	}
	if query.Bounds.South < -MaxMercatorLatitude || query.Bounds.North > MaxMercatorLatitude ||
		query.Bounds.South >= query.Bounds.North {
		return ViewportQuery{}, fmt.Errorf("map latitude bounds are invalid")
	}
	if query.Zoom < 0 || query.Zoom > 22 {
		return ViewportQuery{}, fmt.Errorf("map zoom must be between 0 and 22")
	}
	if query.Limit == 0 {
		query.Limit = defaultFeatureLimit
	}
	if query.Limit < 1 || query.Limit > maximumFeatureLimit {
		return ViewportQuery{}, fmt.Errorf("map feature limit must be between 1 and %d", maximumFeatureLimit)
	}
	return query, nil
}

func (precision Precision) valid() bool {
	return precision == PrecisionExact || precision == PrecisionCoarse || precision == PrecisionHidden
}
