//go:build integration && scale

package places

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

const (
	placesViewportScaleAssets  = 10_000
	placesViewportScaleWarmup  = 8
	placesViewportScaleSamples = 30
)

// TestViewportSyntheticScaleBoundedness measures the bounded Places viewport
// query and GeoJSON encoding against a deliberately synthetic 10,000-item
// managed-local corpus. It is an engineering boundedness check only, not
// representative production or SLO evidence.
func TestViewportSyntheticScaleBoundedness(t *testing.T) {
	if os.Getenv("CARLINA_PLACES_SCALE") != "1" {
		t.Skip("synthetic Places boundedness only: CARLINA_PLACES_SCALE=1 is required; this is not production/SLO evidence")
	}
	databaseURL := testdb.URL(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 4,
		MinConnections: 0,
		ConnectTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	libraryID := insertMapLibrary(t, ctx, pool, suffix+".viewport-scale")
	seedViewportScaleCorpus(t, ctx, pool, libraryID, suffix)
	for _, relation := range []string{"asset_locations", "assets", "asset_revisions", "blobs", "jobs"} {
		if _, err := pool.Exec(ctx, "ANALYZE carlina."+relation); err != nil {
			t.Fatalf("analyze %s: %v", relation, err)
		}
	}

	var assetCount, locationCount, sourceAssetCount int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.assets WHERE library_id = $1::uuid),
			(SELECT count(*) FROM carlina.asset_locations WHERE library_id = $1::uuid),
			(SELECT count(*) FROM carlina.source_assets WHERE library_id = $1::uuid)
	`, libraryID).Scan(&assetCount, &locationCount, &sourceAssetCount); err != nil {
		t.Fatal(err)
	}
	if assetCount != placesViewportScaleAssets || locationCount != placesViewportScaleAssets || sourceAssetCount != 0 {
		t.Fatalf("synthetic Places corpus assets=%d locations=%d source_assets=%d, want %d/%d/0", assetCount, locationCount, sourceAssetCount, placesViewportScaleAssets, placesViewportScaleAssets)
	}

	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{
		CacheKey: "synthetic-places-scale-" + suffix,
		Libraries: []LibraryAccess{{
			LibraryID: libraryID,
			Precision: PrecisionExact,
		}},
		CoarseGeohashLength: 5,
	}
	seededBounds := Bounds{West: 19.89, South: 49.99, East: 20.02, North: 50.11}
	cases := []placesViewportScaleCase{
		{
			Name: "world_zoom_0",
			Query: ViewportQuery{
				Bounds: Bounds{West: -180, South: -MaxMercatorLatitude, East: 180, North: MaxMercatorLatitude},
				Zoom:   0,
			},
			WantSum:       placesViewportScaleAssets,
			WantTruncated: false,
		},
		{
			Name: "seeded_extent_mid_zoom",
			Query: ViewportQuery{
				Bounds: seededBounds,
				Zoom:   10,
			},
			WantSum:       placesViewportScaleAssets,
			WantTruncated: false,
		},
		{
			Name: "seeded_extent_high_zoom_default_2000",
			Query: ViewportQuery{
				Bounds: seededBounds,
				Zoom:   22,
			},
			WantMaxFeatures: 2_000,
			WantTruncated:   true,
		},
		{
			Name: "seeded_extent_high_zoom_hard_5000",
			Query: ViewportQuery{
				Bounds: seededBounds,
				Zoom:   22,
				Limit:  5_000,
			},
			WantMaxFeatures: 5_000,
			WantTruncated:   true,
		},
	}

	t.Log("synthetic boundedness only: Places viewport timings are not representative production or SLO evidence")
	for _, testCase := range cases {
		t.Run(testCase.Name, func(t *testing.T) {
			stats := measureViewportScaleCase(t, ctx, repository, scope, testCase)
			t.Logf("synthetic boundedness only: features=%d summed_count=%d truncated=%t json_bytes=%d query_p50_ms=%.3f query_p95_ms=%.3f json_p50_ms=%.3f json_p95_ms=%.3f samples=%d warmups=%d; not representative production/SLO evidence",
				stats.FeatureCount, stats.SummedCount, stats.Truncated, stats.JSONBytes,
				milliseconds(percentileDuration(stats.QueryDurations, 0.50)),
				milliseconds(percentileDuration(stats.QueryDurations, 0.95)),
				milliseconds(percentileDuration(stats.JSONDurations, 0.50)),
				milliseconds(percentileDuration(stats.JSONDurations, 0.95)),
				placesViewportScaleSamples, placesViewportScaleWarmup)
		})
	}

	filmstripQuery := ViewportQuery{
		Bounds: Bounds{West: 19.8949, South: 50.1049, East: 19.8951, North: 50.1051},
		Zoom:   22,
	}
	filmstripViewport, err := repository.Viewport(ctx, scope, filmstripQuery)
	if err != nil || len(filmstripViewport.Features) != 1 ||
		filmstripViewport.Features[0].Properties.Kind != "cluster" ||
		filmstripViewport.Features[0].Properties.Count != 66 {
		t.Fatalf("synthetic coincident viewport = %+v, %v", filmstripViewport, err)
	}
	filmstripStats := measureFilmstripFrontierScaleCase(t, ctx, pool, repository, scope, FilmstripInput{
		Kind: "cluster", Bounds: filmstripQuery.Bounds, Zoom: filmstripQuery.Zoom,
		FeatureID: filmstripViewport.Features[0].ID,
	})
	t.Logf("synthetic boundedness only: filmstrip_frontier_members=%d released_count=%d truncated=%t identity_frontier_json_bytes=%d frontier_query_p50_ms=%.3f frontier_query_p95_ms=%.3f identity_json_p50_ms=%.3f identity_json_p95_ms=%.3f samples=%d warmups=%d; catalog hydration and full endpoint response encoding are not measured; not representative production/SLO evidence",
		filmstripStats.MemberCount, filmstripStats.ReleasedCount, filmstripStats.Truncated, filmstripStats.JSONBytes,
		milliseconds(percentileDuration(filmstripStats.QueryDurations, 0.50)),
		milliseconds(percentileDuration(filmstripStats.QueryDurations, 0.95)),
		milliseconds(percentileDuration(filmstripStats.JSONDurations, 0.50)),
		milliseconds(percentileDuration(filmstripStats.JSONDurations, 0.95)),
		placesViewportScaleSamples, placesViewportScaleWarmup)
}

type placesViewportScaleCase struct {
	Name            string
	Query           ViewportQuery
	WantSum         int
	WantMaxFeatures int
	WantTruncated   bool
}

type placesViewportScaleStats struct {
	FeatureCount   int
	SummedCount    int
	Truncated      bool
	JSONBytes      int
	QueryDurations []time.Duration
	JSONDurations  []time.Duration
}

type placesFilmstripFrontierScaleStats struct {
	MemberCount    int
	ReleasedCount  int64
	Truncated      bool
	JSONBytes      int
	QueryDurations []time.Duration
	JSONDurations  []time.Duration
}

type placesFilmstripFrontierScaleWire struct {
	ContractVersion string                             `json:"contract_version"`
	Kind            string                             `json:"kind"`
	FeatureID       string                             `json:"feature_id"`
	ReleasedCount   int64                              `json:"released_count"`
	Truncated       bool                               `json:"truncated"`
	Items           []placesFilmstripFrontierScaleItem `json:"items"`
}

type placesFilmstripFrontierScaleItem struct {
	FeatureID string `json:"feature_id"`
}

func measureViewportScaleCase(t *testing.T, ctx context.Context, repository *Repository, scope Scope, testCase placesViewportScaleCase) placesViewportScaleStats {
	t.Helper()
	for index := 0; index < placesViewportScaleWarmup; index++ {
		if _, err := repository.Viewport(ctx, scope, testCase.Query); err != nil {
			t.Fatalf("warmup %d: %v", index+1, err)
		}
	}

	stats := placesViewportScaleStats{
		QueryDurations: make([]time.Duration, 0, placesViewportScaleSamples),
		JSONDurations:  make([]time.Duration, 0, placesViewportScaleSamples),
	}
	for index := 0; index < placesViewportScaleSamples; index++ {
		queryStart := time.Now()
		viewport, err := repository.Viewport(ctx, scope, testCase.Query)
		queryDuration := time.Since(queryStart)
		if err != nil {
			t.Fatalf("sample %d query: %v", index+1, err)
		}
		featureCount, summedCount := viewportFacts(viewport)
		if testCase.WantSum > 0 && summedCount != testCase.WantSum {
			t.Fatalf("sample %d summed count=%d, want %d", index+1, summedCount, testCase.WantSum)
		}
		if testCase.WantMaxFeatures > 0 && featureCount > testCase.WantMaxFeatures {
			t.Fatalf("sample %d feature count=%d, want <=%d", index+1, featureCount, testCase.WantMaxFeatures)
		}
		if viewport.Truncated != testCase.WantTruncated {
			t.Fatalf("sample %d truncated=%t, want %t", index+1, viewport.Truncated, testCase.WantTruncated)
		}

		var encoded bytes.Buffer
		encodeStart := time.Now()
		if err := json.NewEncoder(&encoded).Encode(viewport); err != nil {
			t.Fatalf("sample %d JSON encode: %v", index+1, err)
		}
		encodeDuration := time.Since(encodeStart)
		if encoded.Len() == 0 || encoded.Bytes()[encoded.Len()-1] != '\n' {
			t.Fatalf("sample %d JSON encoding did not include Encoder newline", index+1)
		}

		if index == 0 {
			stats.FeatureCount = featureCount
			stats.SummedCount = summedCount
			stats.Truncated = viewport.Truncated
			stats.JSONBytes = encoded.Len()
		} else if featureCount != stats.FeatureCount || summedCount != stats.SummedCount ||
			viewport.Truncated != stats.Truncated || encoded.Len() != stats.JSONBytes {
			t.Fatalf("sample %d changed output shape: features=%d/%d summed=%d/%d truncated=%t/%t bytes=%d/%d",
				index+1, featureCount, stats.FeatureCount, summedCount, stats.SummedCount,
				viewport.Truncated, stats.Truncated, encoded.Len(), stats.JSONBytes)
		}
		stats.QueryDurations = append(stats.QueryDurations, queryDuration)
		stats.JSONDurations = append(stats.JSONDurations, encodeDuration)
	}
	return stats
}

func measureFilmstripFrontierScaleCase(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, scope Scope, input FilmstripInput) placesFilmstripFrontierScaleStats {
	t.Helper()
	measure := func(sample int) (Filmstrip, time.Duration) {
		t.Helper()
		transaction, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatalf("sample %d begin filmstrip: %v", sample, err)
		}
		defer transaction.Rollback(ctx) //nolint:errcheck
		started := time.Now()
		filmstrip, err := repository.FilmstripInTransaction(ctx, transaction, scope, input)
		duration := time.Since(started)
		if err != nil {
			t.Fatalf("sample %d filmstrip: %v", sample, err)
		}
		return filmstrip, duration
	}
	for index := 0; index < placesViewportScaleWarmup; index++ {
		measure(-(index + 1))
	}

	stats := placesFilmstripFrontierScaleStats{
		QueryDurations: make([]time.Duration, 0, placesViewportScaleSamples),
		JSONDurations:  make([]time.Duration, 0, placesViewportScaleSamples),
	}
	for index := 0; index < placesViewportScaleSamples; index++ {
		filmstrip, duration := measure(index + 1)
		if filmstrip.Kind != "cluster" || filmstrip.FeatureID != input.FeatureID ||
			filmstrip.ReleasedCount != 66 || !filmstrip.Truncated || len(filmstrip.Members) != maximumFilmstripItems {
			t.Fatalf("sample %d filmstrip shape = %+v", index+1, filmstrip)
		}
		wire := placesFilmstripFrontierScaleWire{
			ContractVersion: FilmstripContractVersion, Kind: filmstrip.Kind,
			FeatureID: filmstrip.FeatureID, ReleasedCount: filmstrip.ReleasedCount,
			Truncated: filmstrip.Truncated, Items: make([]placesFilmstripFrontierScaleItem, len(filmstrip.Members)),
		}
		for memberIndex, member := range filmstrip.Members {
			wire.Items[memberIndex] = placesFilmstripFrontierScaleItem{FeatureID: member.FeatureID}
		}
		var encoded bytes.Buffer
		encodeStart := time.Now()
		if err := json.NewEncoder(&encoded).Encode(wire); err != nil {
			t.Fatalf("sample %d filmstrip JSON: %v", index+1, err)
		}
		encodeDuration := time.Since(encodeStart)
		if index == 0 {
			stats.MemberCount = len(filmstrip.Members)
			stats.ReleasedCount = filmstrip.ReleasedCount
			stats.Truncated = filmstrip.Truncated
			stats.JSONBytes = encoded.Len()
		} else if len(filmstrip.Members) != stats.MemberCount || filmstrip.ReleasedCount != stats.ReleasedCount ||
			filmstrip.Truncated != stats.Truncated || encoded.Len() != stats.JSONBytes {
			t.Fatalf("sample %d changed filmstrip shape: members=%d/%d released=%d/%d truncated=%t/%t bytes=%d/%d",
				index+1, len(filmstrip.Members), stats.MemberCount, filmstrip.ReleasedCount, stats.ReleasedCount,
				filmstrip.Truncated, stats.Truncated, encoded.Len(), stats.JSONBytes)
		}
		stats.QueryDurations = append(stats.QueryDurations, duration)
		stats.JSONDurations = append(stats.JSONDurations, encodeDuration)
	}
	return stats
}

func viewportFacts(viewport Viewport) (featureCount, summedCount int) {
	for _, feature := range viewport.Features {
		featureCount++
		summedCount += int(feature.Properties.Count)
	}
	return featureCount, summedCount
}

func percentileDuration(values []time.Duration, percentile float64) time.Duration {
	ordered := append([]time.Duration(nil), values...)
	sort.Slice(ordered, func(left, right int) bool { return ordered[left] < ordered[right] })
	if len(ordered) == 0 {
		return 0
	}
	index := int(math.Ceil(percentile*float64(len(ordered)))) - 1
	if index < 0 {
		index = 0
	}
	if index >= len(ordered) {
		index = len(ordered) - 1
	}
	return ordered[index]
}

func milliseconds(duration time.Duration) float64 {
	return float64(duration) / float64(time.Millisecond)
}

func seedViewportScaleCorpus(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, suffix string) {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()

	// This is a disposable synthetic corpus. Bypass row-level projection and
	// epoch triggers so the seed measures viewport work, not 10,000 unrelated
	// setup-side effects. Constraints still validate all supplied columns.
	if _, err := transaction.Exec(ctx, `SET LOCAL session_replication_role = 'replica'`); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		CREATE TEMP TABLE places_viewport_scale_ids (
			n integer PRIMARY KEY,
			asset_id uuid NOT NULL,
			revision_id uuid NOT NULL,
			blob_id uuid NOT NULL,
			job_id uuid NOT NULL
		) ON COMMIT DROP`); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO places_viewport_scale_ids(n, asset_id, revision_id, blob_id, job_id)
		SELECT n, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), gen_random_uuid()
		FROM generate_series(0, $1::integer - 1) AS n`, placesViewportScaleAssets); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.jobs(job_id, queue, kind, state, result, finished_at)
		SELECT job_id, 'media', 'media.inspect', 'succeeded', '{}'::jsonb, clock_timestamp()
		FROM places_viewport_scale_ids`); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.blobs(
			blob_id, library_id, store_id, purpose, object_key, sha256, byte_length, media_type
		)
		SELECT ids.blob_id, $1::uuid, library.original_store_id, 'original',
			'places-scale/' || $2 || '/' || ids.n || '.jpg',
			lpad(md5($2 || ':' || ids.n::text), 64, '0'), 128, 'image/jpeg'
		FROM places_viewport_scale_ids AS ids
		CROSS JOIN carlina.libraries AS library
		WHERE library.library_id = $1::uuid`, libraryID, suffix); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.assets(asset_id, library_id, created_at)
		SELECT asset_id, $1::uuid,
			'2024-06-01T00:00:00Z'::timestamptz + n * interval '1 second'
		FROM places_viewport_scale_ids`, libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.asset_revisions(
			revision_id, asset_id, library_id, blob_id, revision_number, source_filename,
			media_type, byte_length, sha256, state, width, height, source_width,
			source_height, orientation, captured_at, captured_local, captured_offset_minutes,
			inspection_version, inspected_at, inspection_job_id
		)
		SELECT ids.revision_id, ids.asset_id, $1::uuid, ids.blob_id, 1,
			'places-scale-' || ids.n || '.jpg', 'image/jpeg', 128,
			lpad(md5($2 || ':' || ids.n::text), 64, '0'), 'ready', 100, 100, 100, 100, 1,
			'2024-06-01T00:00:00Z'::timestamptz + ids.n * interval '1 second',
			'2024-06-01 00:00:00'::timestamp + ids.n * interval '1 second', 0,
			'places-scale-v1', clock_timestamp(), ids.job_id
		FROM places_viewport_scale_ids AS ids`, libraryID, suffix); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.assets AS asset
		SET current_revision_id = ids.revision_id
		FROM places_viewport_scale_ids AS ids
		WHERE asset.asset_id = ids.asset_id AND asset.library_id = $1::uuid`, libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.asset_locations(
			revision_id, asset_id, library_id, source, source_revision, point, release_policy
		)
		SELECT ids.revision_id, ids.asset_id, $1::uuid, 'exif', 'places-scale-v1',
			ST_SetSRID(ST_MakePoint(
				CASE WHEN ids.n < 66 THEN 19.895
					ELSE 19.90 + (ids.n % 100) * 0.001 + ((ids.n * 17) % 100) * 0.000001 END,
				CASE WHEN ids.n < 66 THEN 50.105
					ELSE 50.00 + (ids.n / 100) * 0.001 + ((ids.n * 31) % 100) * 0.000001 END
			), 4326), 'exact'
		FROM places_viewport_scale_ids AS ids`, libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `SET LOCAL session_replication_role = 'origin'`); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatalf("commit synthetic Places corpus: %v", err)
	}
}
