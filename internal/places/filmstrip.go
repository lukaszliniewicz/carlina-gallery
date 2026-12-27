package places

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/capturedate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
)

var (
	photoFeatureIDPattern   = regexp.MustCompile(`^photo:[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}:[1-9][0-9]*$`)
	clusterFeatureIDPattern = regexp.MustCompile(`^cluster:[0-9a-f]{32}$`)
)

// FilmstripInTransaction validates the opaque current overlay identity, then
// returns only a private, capped current-revision member frontier. Catalog
// hydration belongs to the API composition layer and happens in this exact
// repeatable-read snapshot.
func (repository *Repository) FilmstripInTransaction(ctx context.Context, tx pgx.Tx, scope Scope, input FilmstripInput) (Filmstrip, error) {
	if tx == nil {
		return Filmstrip{}, ErrFilmstripUnavailable
	}
	normalizedScope, err := normalizeScope(scope)
	if err != nil {
		return Filmstrip{}, ErrFilmstripUnavailable
	}
	normalized, query, err := normalizeFilmstripInput(input)
	if err != nil {
		return Filmstrip{}, ErrFilmstripUnavailable
	}
	rows, err := queryViewportRows(ctx, tx, normalizedScope, query)
	if err != nil {
		return Filmstrip{}, err
	}
	// The ordinary viewport is capped. A feature after its cap was never issued
	// to the renderer and therefore cannot be selected through this endpoint.
	if len(rows) > query.Limit {
		rows = rows[:query.Limit]
	}

	selectedRows := make([]viewportRow, 0, maximumFilmstripItems)
	featureBySource := make(map[string]string, maximumFilmstripItems)
	if normalized.Kind == "points" {
		byID := make(map[string]viewportRow, len(rows))
		for _, row := range rows {
			feature := row.feature(normalizedScope.CacheKey, query.Zoom)
			if feature.Properties.Kind == "photo" && row.AssetID.Valid && row.RevisionID.Valid && row.LibraryID.Valid {
				byID[feature.ID] = row
			}
		}
		for _, featureID := range normalized.FeatureIDs {
			row, ok := byID[featureID]
			if !ok {
				return Filmstrip{}, ErrFilmstripUnavailable
			}
			selectedRows = append(selectedRows, row)
			featureBySource[filmstripSourceKey(row.AssetID.String, row.RevisionID.String)] = featureID
		}
	} else {
		for _, row := range rows {
			feature := row.feature(normalizedScope.CacheKey, query.Zoom)
			if feature.Properties.Kind == "cluster" && feature.ID == normalized.FeatureID {
				selectedRows = append(selectedRows, row)
				break
			}
		}
		if len(selectedRows) != 1 {
			return Filmstrip{}, ErrFilmstripUnavailable
		}
	}

	assetIDs := make([]string, 0, len(selectedRows))
	if normalized.Kind == "points" {
		for _, row := range selectedRows {
			assetIDs = append(assetIDs, row.AssetID.String)
		}
	}
	frontier, err := queryFilmstripFrontier(
		ctx, tx, normalizedScope, query,
		normalized.Kind == "cluster", selectedRows[0].CellX, selectedRows[0].CellY,
		assetIDs,
	)
	if err != nil {
		return Filmstrip{}, err
	}
	if normalized.Kind == "points" && len(frontier) != len(selectedRows) {
		return Filmstrip{}, ErrFilmstripUnavailable
	}

	result := Filmstrip{Kind: normalized.Kind, Members: make([]FilmstripMember, 0, len(frontier))}
	if normalized.Kind == "points" {
		result.ReleasedCount = int64(len(frontier))
	} else {
		result.FeatureID = normalized.FeatureID
		result.ReleasedCount = selectedRows[0].Count
		result.Truncated = selectedRows[0].Count > int64(len(frontier))
	}
	for _, row := range frontier {
		// A cluster's requested feature ID describes the aggregate, not an
		// individual card. Cards receive their fresh per-location feature
		// identity so the wire response remains uniquely keyed; a coincident
		// member may still be absent from the current overlay and the browser
		// will honestly ask the user to zoom rather than inventing a marker.
		featureID := "photo:" + row.AssetID + ":" + strconv.FormatInt(row.LocationRevision, 10)
		if normalized.Kind == "points" {
			featureID = featureBySource[filmstripSourceKey(row.AssetID, row.RevisionID)]
			if featureID == "" {
				return Filmstrip{}, ErrFilmstripUnavailable
			}
		}
		result.Members = append(result.Members, FilmstripMember{
			FeatureID: featureID, AssetID: row.AssetID, RevisionID: row.RevisionID, LibraryID: row.LibraryID,
		})
	}
	return result, nil
}

func filmstripSourceKey(assetID, revisionID string) string { return assetID + ":" + revisionID }

func normalizeFilmstripInput(input FilmstripInput) (FilmstripInput, ViewportQuery, error) {
	if input.Kind != strings.TrimSpace(input.Kind) || input.FeatureID != strings.TrimSpace(input.FeatureID) {
		return FilmstripInput{}, ViewportQuery{}, fmt.Errorf("filmstrip selection has surrounding whitespace")
	}
	query, err := normalizeQuery(ViewportQuery{Bounds: input.Bounds, Zoom: input.Zoom, Limit: defaultFeatureLimit})
	if err != nil {
		return FilmstripInput{}, ViewportQuery{}, err
	}
	switch input.Kind {
	case "points":
		if input.FeatureID != "" || len(input.FeatureIDs) == 0 || len(input.FeatureIDs) > maximumFilmstripItems {
			return FilmstripInput{}, ViewportQuery{}, fmt.Errorf("point filmstrip selection is invalid")
		}
		seen := make(map[string]struct{}, len(input.FeatureIDs))
		for index, value := range input.FeatureIDs {
			if value != strings.TrimSpace(value) || !photoFeatureIDPattern.MatchString(value) {
				return FilmstripInput{}, ViewportQuery{}, fmt.Errorf("point feature identity is invalid")
			}
			if _, duplicate := seen[value]; duplicate {
				return FilmstripInput{}, ViewportQuery{}, fmt.Errorf("point feature identity is duplicate")
			}
			seen[value] = struct{}{}
			input.FeatureIDs[index] = value
		}
	case "cluster":
		if len(input.FeatureIDs) != 0 || !clusterFeatureIDPattern.MatchString(input.FeatureID) {
			return FilmstripInput{}, ViewportQuery{}, fmt.Errorf("cluster filmstrip selection is invalid")
		}
	default:
		return FilmstripInput{}, ViewportQuery{}, fmt.Errorf("filmstrip selection kind is invalid")
	}
	return input, query, nil
}

type filmstripFrontierRow struct {
	AssetID, RevisionID, LibraryID string
	LocationRevision               int64
}

func queryFilmstripFrontier(ctx context.Context, tx pgx.Tx, scope Scope, query ViewportQuery, restrictCell bool, cellX, cellY int64, assetIDs []string) ([]filmstripFrontierRow, error) {
	statement, arguments, err := buildFilmstripFrontierQuery(scope, query, restrictCell, cellX, cellY, assetIDs)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, statement, arguments...)
	if err != nil {
		return nil, fmt.Errorf("query map filmstrip frontier: %w", err)
	}
	defer rows.Close()
	frontier := make([]filmstripFrontierRow, 0, maximumFilmstripItems)
	for rows.Next() {
		var row filmstripFrontierRow
		if err := rows.Scan(&row.AssetID, &row.RevisionID, &row.LibraryID, &row.LocationRevision); err != nil {
			return nil, fmt.Errorf("scan map filmstrip frontier: %w", err)
		}
		frontier = append(frontier, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate map filmstrip frontier: %w", err)
	}
	return frontier, nil
}

func buildFilmstripFrontierQuery(scope Scope, query ViewportQuery, restrictCell bool, cellX, cellY int64, assetIDs []string) (string, []any, error) {
	permissionJSON, err := jsonMarshal(scope.Libraries)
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
			location.point && ST_MakeEnvelope(GREATEST(-180.0, $5::double precision - $9::double precision), GREATEST(-90.0, $3::double precision - $9::double precision), 180.0, LEAST(90.0, $4::double precision + $9::double precision), 4326)
			OR location.point && ST_MakeEnvelope(-180.0, GREATEST(-90.0, $3::double precision - $9::double precision), LEAST(180.0, $6::double precision + $9::double precision), LEAST(90.0, $4::double precision + $9::double precision), 4326)
		)`
		longitudeFilter = `(ST_X(display_point) >= $5 OR ST_X(display_point) <= $6)`
	}
	ctes, joins, predicate, selectorArguments, err := compileViewportSelector(scope)
	if err != nil {
		return "", nil, err
	}
	firstPrivateArgument := 10 + len(selectorArguments)
	order, err := filmstripOrderSQL(scope.Selector.Sort)
	if err != nil {
		return "", nil, err
	}
	statement := fmt.Sprintf(
		filmstripFrontierSQL,
		capturedate.EffectiveSelectorSQL, joins, predicate, prefilter, longitudeFilter,
		firstPrivateArgument, firstPrivateArgument, firstPrivateArgument+1,
		firstPrivateArgument+2, firstPrivateArgument+2,
		order,
	)
	statement = catalogpredicate.InjectCTEs(statement, ctes)
	arguments := []any{permissionJSON, scope.CoarseGeohashLength, query.Bounds.South, query.Bounds.North, query.Bounds.West, query.Bounds.East, cellSize, maximumFeatureLimit, margin}
	arguments = append(arguments, selectorArguments...)
	if restrictCell {
		arguments = append(arguments, cellX, cellY)
	} else {
		// A point request can contain singleton features from several grid
		// cells. Its already revalidated asset frontier is the restriction;
		// applying the clicked point's cell would silently drop the rest.
		arguments = append(arguments, nil, nil)
	}
	if len(assetIDs) == 0 {
		arguments = append(arguments, nil)
	} else {
		arguments = append(arguments, assetIDs)
	}
	return statement, arguments, nil
}

// filmstripOrderSQL deliberately mirrors the closed selector presentation
// vocabulary. It is private SQL over an already bounded grid cell; the API
// never accepts a sort value for this endpoint.
func filmstripOrderSQL(selectorSort string) (string, error) {
	switch selectorSort {
	case "", "capture_newest":
		return "CASE WHEN captured_at IS NULL THEN 1 ELSE 0 END ASC, COALESCE(captured_at, created_at) DESC, asset_id::uuid DESC", nil
	case "capture_oldest":
		return "CASE WHEN captured_at IS NULL THEN 1 ELSE 0 END ASC, COALESCE(captured_at, created_at) ASC, asset_id::uuid ASC", nil
	case "import_newest":
		return "created_at DESC, asset_id::uuid DESC", nil
	case "import_oldest":
		return "created_at ASC, asset_id::uuid ASC", nil
	case "filename_ascending":
		return "lower(normalize(source_filename, NFC)) ASC, asset_id::uuid ASC", nil
	default:
		return "", fmt.Errorf("filmstrip selector sort is invalid")
	}
}

// jsonMarshal is kept as a seam for direct SQL construction without making
// the exported API types depend on the encoding choice.
var jsonMarshal = func(value any) ([]byte, error) {
	return json.Marshal(value)
}

const filmstripFrontierSQL = `
WITH RECURSIVE permissions AS (
	SELECT library_id, precision FROM jsonb_to_recordset($1::jsonb) AS permission(library_id uuid, precision text)
), eligible AS MATERIALIZED (
	SELECT location.asset_id, location.revision_id, location.library_id, location.location_revision,
		capture_effective.captured_at, asset.created_at, revision.source_filename,
		CASE WHEN permission.precision = 'coarse' OR location.release_policy = 'coarse' THEN 'coarse' ELSE 'exact' END AS precision,
		CASE WHEN permission.precision = 'coarse' OR location.release_policy = 'coarse' THEN ST_SetSRID(ST_Centroid(ST_GeomFromGeoHash(ST_GeoHash(location.point, $2))), 4326) ELSE location.point END AS display_point
	FROM permissions AS permission
	JOIN carlina.asset_locations AS location ON location.library_id = permission.library_id
	JOIN carlina.assets AS asset ON asset.asset_id = location.asset_id AND asset.library_id = location.library_id AND asset.current_revision_id = location.revision_id
	JOIN carlina.asset_revisions AS revision ON revision.revision_id = location.revision_id AND revision.library_id = location.library_id
	JOIN carlina.blobs AS current_revision_blob ON current_revision_blob.blob_id = revision.blob_id AND current_revision_blob.library_id = revision.library_id
	%s
	%s
	WHERE permission.precision IN ('exact', 'coarse') AND location.release_policy IN ('exact', 'coarse')
		AND asset.state = 'active' AND revision.state = 'ready' AND ` + access.CurrentAssetSourceVisibilitySQL + `
		%s
		AND %s
), visible AS (
	SELECT eligible.*, ST_Transform(ST_SetSRID(ST_MakePoint(ST_X(display_point), GREATEST(-85.05112878, LEAST(85.05112878, ST_Y(display_point)))), 4326), 3857) AS projected_point
	FROM eligible WHERE ST_Y(display_point) >= $3 AND ST_Y(display_point) <= $4 AND %s
), cells AS (
	SELECT visible.*, floor((ST_X(projected_point) + 20037508.342789244) / $7)::bigint AS cell_x,
		floor((ST_Y(projected_point) + 20037508.342789244) / $7)::bigint AS cell_y
	FROM visible
)
SELECT asset_id::text, revision_id::text, library_id::text, location_revision
FROM cells
WHERE ($%d::bigint IS NULL OR (cell_x = $%d::bigint AND cell_y = $%d::bigint))
	AND ($%d::text[] IS NULL OR asset_id::text = ANY($%d::text[]))
ORDER BY %s
LIMIT LEAST(64, $8::integer)`
