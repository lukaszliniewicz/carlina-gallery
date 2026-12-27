package places

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/capturedate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
)

const (
	webMercatorCircumference = 40075016.68557849
	mapTileSize              = 512.0
	clusterRadiusPixels      = 60.0
)

// Repository performs bounded authorization-scoped spatial queries.
type Repository struct {
	pool *pgxpool.Pool
}

// New constructs a Places repository.
func New(pool *pgxpool.Pool) (*Repository, error) {
	if pool == nil {
		return nil, fmt.Errorf("places database pool is required")
	}
	return &Repository{pool: pool}, nil
}

// Viewport returns stable grid clusters and individual points after applying
// both the caller's authorization precision and each location's release cap.
func (repository *Repository) Viewport(ctx context.Context, scope Scope, query ViewportQuery) (Viewport, error) {
	normalizedScope, err := normalizeScope(scope)
	if err != nil {
		return Viewport{}, err
	}
	normalizedQuery, err := normalizeQuery(query)
	if err != nil {
		return Viewport{}, err
	}

	rows, err := queryViewportRows(ctx, repository.pool, normalizedScope, normalizedQuery)
	if err != nil {
		return Viewport{}, err
	}

	result := Viewport{
		Type:            "FeatureCollection",
		ContractVersion: ContractVersion,
		Zoom:            normalizedQuery.Zoom,
		Bounds: [4]float64{
			normalizedQuery.Bounds.West,
			normalizedQuery.Bounds.South,
			normalizedQuery.Bounds.East,
			normalizedQuery.Bounds.North,
		},
		Features: make([]Feature, 0),
	}
	for _, row := range rows {
		if len(result.Features) == normalizedQuery.Limit {
			result.Truncated = true
			continue
		}
		result.Features = append(result.Features, row.feature(normalizedScope.CacheKey, normalizedQuery.Zoom))
	}
	return result, nil
}

type viewportQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// queryViewportRows is the one private implementation of the authorized
// viewport relation. Both GeoJSON rendering and filmstrip selection use it so
// a feature cannot be accepted under a weaker or merely similar predicate.
func queryViewportRows(ctx context.Context, querier viewportQuerier, scope Scope, query ViewportQuery) ([]viewportRow, error) {
	statement, arguments, err := buildViewportQuery(scope, query)
	if err != nil {
		return nil, err
	}
	result, err := querier.Query(ctx, statement, arguments...)
	if err != nil {
		return nil, fmt.Errorf("query authorized map viewport: %w", err)
	}
	defer result.Close()
	rows := make([]viewportRow, 0, min(query.Limit+1, 256))
	for result.Next() {
		var row viewportRow
		if err := result.Scan(
			&row.CellX, &row.CellY, &row.Count, &row.Longitude, &row.Latitude,
			&row.Precision, &row.LocationRevision, &row.AssetID, &row.RevisionID,
			&row.LibraryID, &row.CapturedAt, &row.Width, &row.Height,
		); err != nil {
			return nil, fmt.Errorf("scan authorized map viewport: %w", err)
		}
		rows = append(rows, row)
	}
	if err := result.Err(); err != nil {
		return nil, fmt.Errorf("iterate authorized map viewport: %w", err)
	}
	return rows, nil
}

type viewportRow struct {
	CellX            int64
	CellY            int64
	Count            int64
	Longitude        float64
	Latitude         float64
	Precision        string
	LocationRevision int64
	AssetID          sql.NullString
	RevisionID       sql.NullString
	LibraryID        sql.NullString
	CapturedAt       sql.NullTime
	Width            sql.NullInt64
	Height           sql.NullInt64
}

func (row viewportRow) feature(cacheKey string, zoom int) Feature {
	properties := FeatureProperties{
		Kind:      "cluster",
		Count:     row.Count,
		Precision: Precision(row.Precision),
	}
	id := clusterFeatureID(cacheKey, zoom, row.CellX, row.CellY, row.LocationRevision, row.Count)
	if row.Count == 1 && row.AssetID.Valid && row.RevisionID.Valid {
		properties.Kind = "photo"
		properties.AssetID = row.AssetID.String
		properties.RevisionID = row.RevisionID.String
		if row.CapturedAt.Valid {
			capturedAt := row.CapturedAt.Time.UTC()
			properties.CapturedAt = &capturedAt
		}
		if row.Width.Valid {
			properties.Width = int(row.Width.Int64)
		}
		if row.Height.Valid {
			properties.Height = int(row.Height.Int64)
		}
		id = "photo:" + row.AssetID.String + ":" + strconv.FormatInt(row.LocationRevision, 10)
	}
	return Feature{
		Type: "Feature",
		ID:   id,
		Geometry: Geometry{
			Type:        "Point",
			Coordinates: [2]float64{row.Longitude, row.Latitude},
		},
		Properties: properties,
	}
}

func clusterFeatureID(cacheKey string, zoom int, cellX, cellY, revision, count int64) string {
	hash := sha256.New()
	for _, part := range []string{
		ContractVersion, cacheKey, strconv.Itoa(zoom), strconv.FormatInt(cellX, 10),
		strconv.FormatInt(cellY, 10), strconv.FormatInt(revision, 10), strconv.FormatInt(count, 10),
	} {
		_, _ = hash.Write([]byte(part))
		_, _ = hash.Write([]byte{0})
	}
	return "cluster:" + hex.EncodeToString(hash.Sum(nil)[:16])
}

func buildViewportQuery(scope Scope, query ViewportQuery) (string, []any, error) {
	permissionJSON, err := json.Marshal(scope.Libraries)
	if err != nil {
		return "", nil, fmt.Errorf("encode map scope: %w", err)
	}
	cellSize := webMercatorCircumference / math.Exp2(float64(query.Zoom)) / mapTileSize * clusterRadiusPixels
	margin := coarsePrefilterMargin(scope.CoarseGeohashLength)
	prefilter := `
		location.point && ST_MakeEnvelope(
			GREATEST(-180.0, $5::double precision - $9::double precision),
			GREATEST(-90.0, $3::double precision - $9::double precision),
			LEAST(180.0, $6::double precision + $9::double precision),
			LEAST(90.0, $4::double precision + $9::double precision), 4326
		)`
	longitudeFilter := `ST_X(display_point) >= $5 AND ST_X(display_point) <= $6`
	if query.Bounds.West > query.Bounds.East {
		prefilter = `(
			location.point && ST_MakeEnvelope(
				GREATEST(-180.0, $5::double precision - $9::double precision),
				GREATEST(-90.0, $3::double precision - $9::double precision),
				180.0,
				LEAST(90.0, $4::double precision + $9::double precision), 4326
			)
			OR location.point && ST_MakeEnvelope(
				-180.0,
				GREATEST(-90.0, $3::double precision - $9::double precision),
				LEAST(180.0, $6::double precision + $9::double precision),
				LEAST(90.0, $4::double precision + $9::double precision), 4326
			)
		)`
		longitudeFilter = `(ST_X(display_point) >= $5 OR ST_X(display_point) <= $6)`
	}

	selectorCTEs, selectorJoins, selectorPredicate, selectorArguments, err := compileViewportSelector(scope)
	if err != nil {
		return "", nil, err
	}
	statement := fmt.Sprintf(viewportSQL, capturedate.EffectiveSelectorSQL, selectorJoins, selectorPredicate, prefilter, longitudeFilter)
	statement = catalogpredicate.InjectCTEs(statement, selectorCTEs)
	arguments := []any{
		permissionJSON,
		scope.CoarseGeohashLength,
		query.Bounds.South,
		query.Bounds.North,
		query.Bounds.West,
		query.Bounds.East,
		cellSize,
		query.Limit + 1,
		margin,
	}
	arguments = append(arguments, selectorArguments...)
	return statement, arguments, nil
}

// compileViewportSelector lowers the private canonical selector into the same
// current-revision/location relation used for map rendering. It never admits
// browser SQL or values; all references and placeholder positions are owned by
// this repository. The selector's sort deliberately has no map effect.
func compileViewportSelector(scope Scope) (ctes, joins, predicate string, arguments []any, err error) {
	libraryIDs := make([]string, len(scope.Libraries))
	for index, library := range scope.Libraries {
		libraryIDs[index] = library.LibraryID
	}
	if scope.Selector.Scalar != nil {
		filter := *scope.Selector.Scalar
		if !filter.HasAnyPredicates() {
			return "", "", "", nil, nil
		}
		nextArgument := 10
		userArgument, libraryArgument := 0, 0
		if filter.HasPrivatePreferencePredicates() || filter.HasLibraryPreferencePredicates() || filter.HasTagPredicates() || filter.HasAlbumPredicate() || filter.HasAnalysisPredicates() {
			userArgument, libraryArgument = nextArgument, nextArgument+1
			arguments = append(arguments, scope.UserID, libraryIDs)
			nextArgument += 2
		}
		filenameArguments := [catalogpredicate.MaxTerms]int{}
		for index := range filter.FilenameTerms {
			filenameArguments[index] = nextArgument
			nextArgument++
		}
		captureAfterArgument, captureBeforeArgument := 0, 0
		if filter.CaptureAfter != nil {
			captureAfterArgument = nextArgument
			nextArgument++
		}
		if filter.CaptureBefore != nil {
			captureBeforeArgument = nextArgument
			nextArgument++
		}
		albumArgument := 0
		if filter.HasAlbumPredicate() {
			albumArgument = nextArgument
			nextArgument++
		}
		exactTagArgument, branchTagArgument := 0, 0
		if filter.HasTagPredicates() {
			exactTagArgument, branchTagArgument = nextArgument, nextArgument+1
			nextArgument += 2
		}
		textArgument := 0
		if filter.HasTextPredicates() {
			textArgument = nextArgument
			nextArgument++
		}
		analysisExactArgument, analysisBranchArgument := 0, 0
		if filter.HasAnalysisTagPredicates() {
			analysisExactArgument, analysisBranchArgument = nextArgument, nextArgument+1
		}
		compiled, compileErr := catalogpredicate.CompileFilter(filter, catalogpredicate.FilterSQLReferences{
			Filename: "revision.source_filename", Capture: "capture_effective.captured_at", Asset: "asset.asset_id", Revision: "revision.revision_id", Library: "asset.library_id",
			UserArgument: userArgument, LibraryArgument: libraryArgument, FilenameArguments: filenameArguments,
			CaptureAfterArgument: captureAfterArgument, CaptureBeforeArgument: captureBeforeArgument,
			AlbumArgument: albumArgument, ExactTagArgument: exactTagArgument, BranchTagArgument: branchTagArgument, TextArgument: textArgument,
			AnalysisExactTagArgument: analysisExactArgument, AnalysisBranchTagArgument: analysisBranchArgument,
		})
		if compileErr != nil {
			return "", "", "", nil, fmt.Errorf("compile map scalar selector: %w", compileErr)
		}
		for _, bound := range compiled.Arguments {
			if bound.Position != 10+len(arguments) {
				return "", "", "", nil, fmt.Errorf("compile map scalar selector has non-contiguous argument layout")
			}
			arguments = append(arguments, bound.Value)
		}
		ctes = joinSelectorCTEs(compiled.PreferenceCTE, compiled.LibraryPreferenceCTE, compiled.TagCTE, compiled.AlbumCTE, compiled.TextCTE, compiled.AnalysisTagCTE)
		joins = compiled.AlbumJoin + compiled.TagJoin + compiled.TextJoin + compiled.AnalysisTagJoin + compiled.PreferenceJoin + compiled.LibraryPreferenceJoin
		return ctes, joins, compiled.Predicate, arguments, nil
	}
	if scope.Selector.Expression == nil {
		return "", "", "", nil, fmt.Errorf("map selector is unavailable")
	}
	firstArgument := 10
	userArgument, libraryArgument := 0, 0
	if scope.Selector.Expression.FeatureMask()&catalogpredicate.HasTags != 0 {
		userArgument, libraryArgument = firstArgument, firstArgument+1
		arguments = append(arguments, scope.UserID, libraryIDs)
		firstArgument += 2
	}
	compiled, compileErr := catalogpredicate.CompileExpression(scope.Selector.Expression, firstArgument, catalogpredicate.SQLReferences{
		Filename: "revision.source_filename", Capture: "capture_effective.captured_at", Asset: "asset.asset_id", Revision: "revision.revision_id", Library: "asset.library_id", UserArgument: userArgument, LibraryArgument: libraryArgument,
	})
	if compileErr != nil {
		return "", "", "", nil, fmt.Errorf("compile map expression selector: %w", compileErr)
	}
	return compiled.CTEs, "", compiled.Predicate, append(arguments, compiled.Arguments...), nil
}

func joinSelectorCTEs(parts ...string) string {
	accepted := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			accepted = append(accepted, trimmed)
		}
	}
	return strings.Join(accepted, ",\n")
}

func coarsePrefilterMargin(length int) float64 {
	switch length {
	case 4:
		return 0.5
	case 5:
		return 0.06
	case 6:
		return 0.02
	case 7:
		return 0.003
	default:
		return 0.001
	}
}

const viewportSQL = `
WITH RECURSIVE permissions AS (
	SELECT library_id, precision
	FROM jsonb_to_recordset($1::jsonb)
		AS permission(library_id uuid, precision text)
), eligible AS MATERIALIZED (
	SELECT
		location.asset_id,
		location.revision_id,
		location.library_id,
		location.location_revision,
		capture_effective.captured_at,
		revision.width,
		revision.height,
		CASE
			WHEN permission.precision = 'coarse' OR location.release_policy = 'coarse'
				THEN 'coarse'
			ELSE 'exact'
		END AS precision,
		CASE
			WHEN permission.precision = 'coarse' OR location.release_policy = 'coarse'
				THEN ST_SetSRID(ST_Centroid(ST_GeomFromGeoHash(ST_GeoHash(location.point, $2))), 4326)
			ELSE location.point
		END AS display_point
	FROM permissions AS permission
	JOIN carlina.asset_locations AS location
		ON location.library_id = permission.library_id
	JOIN carlina.assets AS asset
		ON asset.asset_id = location.asset_id
		AND asset.library_id = location.library_id
		AND asset.current_revision_id = location.revision_id
	JOIN carlina.asset_revisions AS revision
		ON revision.revision_id = location.revision_id
		AND revision.library_id = location.library_id
	JOIN carlina.blobs AS current_revision_blob
		ON current_revision_blob.blob_id = revision.blob_id
		AND current_revision_blob.library_id = revision.library_id
	%s
	%s
	WHERE permission.precision IN ('exact', 'coarse')
		AND location.release_policy IN ('exact', 'coarse')
		AND asset.state = 'active'
		AND revision.state = 'ready'
		AND ` + access.CurrentAssetSourceVisibilitySQL + `
		%s
		AND %s
), visible AS (
	SELECT eligible.*,
		ST_Transform(
			ST_SetSRID(ST_MakePoint(
				ST_X(display_point),
				GREATEST(-85.05112878, LEAST(85.05112878, ST_Y(display_point)))
			), 4326),
			3857
		) AS projected_point
	FROM eligible
	WHERE ST_Y(display_point) >= $3
		AND ST_Y(display_point) <= $4
		AND %s
), cells AS (
	SELECT visible.*,
		floor((ST_X(projected_point) + 20037508.342789244) / $7)::bigint AS cell_x,
		floor((ST_Y(projected_point) + 20037508.342789244) / $7)::bigint AS cell_y
	FROM visible
), grouped AS (
	SELECT
		cell_x,
		cell_y,
		count(*)::bigint AS item_count,
		ST_X(ST_Centroid(ST_Collect(display_point))) AS longitude,
		ST_Y(ST_Centroid(ST_Collect(display_point))) AS latitude,
		CASE WHEN bool_and(precision = 'exact') THEN 'exact' ELSE 'coarse' END AS precision,
		max(location_revision)::bigint AS location_revision,
		min(asset_id::text) AS asset_id,
		min(revision_id::text) AS revision_id,
		min(library_id::text) AS library_id,
		min(captured_at) AS captured_at,
		min(width) AS width,
		min(height) AS height
	FROM cells
	GROUP BY cell_x, cell_y
	ORDER BY cell_x, cell_y
	LIMIT $8
)
SELECT
	cell_x, cell_y, item_count, longitude, latitude, precision,
	location_revision,
	CASE WHEN item_count = 1 THEN asset_id END,
	CASE WHEN item_count = 1 THEN revision_id END,
	CASE WHEN item_count = 1 THEN library_id END,
	CASE WHEN item_count = 1 THEN captured_at END,
	CASE WHEN item_count = 1 THEN width END,
	CASE WHEN item_count = 1 THEN height END
FROM grouped
ORDER BY cell_x, cell_y
`
