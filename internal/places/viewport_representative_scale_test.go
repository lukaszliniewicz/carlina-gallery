//go:build integration && scale

package places_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport/sessionpolicy"
)

const (
	representativePlacesScaleOptInEnv    = "CARLINA_PLACES_REPRESENTATIVE_SCALE"
	representativePlacesScaleDatabaseEnv = "CARLINA_PLACES_REPRESENTATIVE_DATABASE_URL"
	representativePlacesScaleUserEnv     = "CARLINA_PLACES_REPRESENTATIVE_USER_ID"
	representativePlacesScaleSessionEnv  = "CARLINA_PLACES_REPRESENTATIVE_SESSION_ID"
	representativePlacesScaleLibraryEnv  = "CARLINA_PLACES_REPRESENTATIVE_LIBRARY_ID"
	representativePlacesScaleTokenEnv    = "CARLINA_PLACES_REPRESENTATIVE_MAP_FILTER_TOKEN"
	representativePlacesScaleCasesEnv    = "CARLINA_PLACES_REPRESENTATIVE_CASES_JSON"
	representativePlacesScaleWarmup      = 8
	representativePlacesScaleSamples     = 30
	representativePlacesScaleMaxCaseName = 32
)

var (
	representativePlacesUUIDPattern   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	errRepresentativePlacesNotOptedIn = errors.New("representative Places measurement is not opted in")
	errRepresentativePlacesDatabase   = errors.New("representative Places measurement database is unavailable")
	errRepresentativePlacesAuthority  = errors.New("representative Places measurement authority is unavailable")
	errRepresentativePlacesManifest   = errors.New("representative Places measurement cases are invalid")
)

// TestViewportRepresentativeScaleAuthorized measures the current authorized
// Places projection against a private, operator-supplied corpus. It is an
// explicit observation lane, not a normal test and not HTTP, browser,
// filmstrip-hydration, or result-opening evidence.
//
// The lane is intentionally closed unless all of the following are supplied:
// CARLINA_PLACES_REPRESENTATIVE_SCALE=1,
// CARLINA_PLACES_REPRESENTATIVE_DATABASE_URL,
// CARLINA_PLACES_REPRESENTATIVE_USER_ID,
// CARLINA_PLACES_REPRESENTATIVE_SESSION_ID,
// CARLINA_PLACES_REPRESENTATIVE_LIBRARY_ID,
// CARLINA_PLACES_REPRESENTATIVE_MAP_FILTER_TOKEN, and
// CARLINA_PLACES_REPRESENTATIVE_CASES_JSON. The cases value is a private JSON
// manifest and is never printed. The database URL must not resolve to either
// ordinary test database target. The map token is resolved and rebound to the
// exact supplied user and session before the selected library is accepted.
// Every timed sample follows eight warmups and is labelled accordingly; cold
// process/connection/HTTP evidence belongs to the separate live protocol.
func TestViewportRepresentativeScaleAuthorized(t *testing.T) {
	configuration, err := representativePlacesScaleConfigFromEnv(os.Getenv)
	if errors.Is(err, errRepresentativePlacesNotOptedIn) {
		t.Skip("representative Places measurement is opt-in only")
	}
	if err != nil {
		t.Fatal("representative Places measurement configuration is closed")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, configuration.DatabaseURL, database.PoolSettings{
		MaxConnections: 2, MinConnections: 0, ConnectTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal("representative Places measurement database is unavailable")
	}
	t.Cleanup(pool.Close)
	if err := verifyRepresentativePlacesDatabase(ctx, pool, configuration.DatabaseName); err != nil {
		t.Fatal("representative Places measurement database identity is unavailable")
	}

	repository, err := places.New(pool)
	if err != nil {
		t.Fatal("representative Places repository is unavailable")
	}
	identityRepository, err := newRepresentativeIdentityRepository(pool)
	if err != nil {
		t.Fatal("representative Places authority resolver is unavailable")
	}
	scope, err := identityRepository.ResolveResultMapAccess(ctx, configuration.MapFilterToken, configuration.UserID, configuration.SessionID)
	if err != nil || scope.UserID != configuration.UserID || len(scope.Libraries) != 1 || scope.Libraries[0].LibraryID != configuration.LibraryID {
		t.Fatal("representative Places authority did not resolve to the selected actor and library")
	}

	for _, testCase := range configuration.Cases {
		t.Run(testCase.Name, func(t *testing.T) {
			stats, err := measureRepresentativeViewportScaleCase(ctx, repository, scope, testCase)
			if err != nil {
				t.Fatal("representative Places viewport measurement failed")
			}
			explain, err := explainRepresentativeViewportScaleCase(ctx, pool, scope, testCase)
			if err != nil {
				t.Fatal("representative Places viewport plan measurement failed")
			}
			t.Log(formatRepresentativeViewportScaleLog(testCase.Name, stats, explain))
		})
	}
}

type representativePlacesScaleConfig struct {
	DatabaseURL    string
	DatabaseName   string
	UserID         string
	SessionID      string
	LibraryID      string
	MapFilterToken string
	Cases          []representativePlacesScaleCase
}

type representativePlacesScaleCase struct {
	Name  string
	Query places.ViewportQuery
}

type representativePlacesScaleManifest struct {
	Cases []representativePlacesScaleManifestCase `json:"cases"`
}

type representativePlacesScaleManifestCase struct {
	Name   string                                  `json:"name"`
	Bounds representativePlacesScaleManifestBounds `json:"bounds"`
	Zoom   int                                     `json:"zoom"`
	Limit  int                                     `json:"limit,omitempty"`
}

type representativePlacesScaleManifestBounds struct {
	West  float64 `json:"west"`
	South float64 `json:"south"`
	East  float64 `json:"east"`
	North float64 `json:"north"`
}

type representativePlacesScaleStats struct {
	FeatureCount   int
	SummedCount    int
	Truncated      bool
	JSONBytes      int
	QueryDurations []time.Duration
	JSONDurations  []time.Duration
}

type representativePlacesScaleExplain struct {
	ExecutionMS       float64
	PlanningMS        float64
	SharedHitBlocks   int64
	SharedReadBlocks  int64
	PlanNodes         int
	MaxActualRows     int64
	LocationGiSTUsed  bool
	LocationIndexUsed bool
	LocationSeqScan   bool
}

func representativePlacesScaleConfigFromEnv(getenv func(string) string) (representativePlacesScaleConfig, error) {
	if getenv(representativePlacesScaleOptInEnv) != "1" {
		return representativePlacesScaleConfig{}, errRepresentativePlacesNotOptedIn
	}
	databaseURL := strings.TrimSpace(getenv(representativePlacesScaleDatabaseEnv))
	databaseTarget, ok := representativePlacesDatabaseTarget(databaseURL)
	if !ok || representativePlacesOrdinaryDatabaseTarget(databaseTarget, getenv) {
		return representativePlacesScaleConfig{}, errRepresentativePlacesDatabase
	}
	userID, ok := representativePlacesUUID(getenv(representativePlacesScaleUserEnv))
	if !ok {
		return representativePlacesScaleConfig{}, errRepresentativePlacesAuthority
	}
	sessionID, ok := representativePlacesUUID(getenv(representativePlacesScaleSessionEnv))
	if !ok {
		return representativePlacesScaleConfig{}, errRepresentativePlacesAuthority
	}
	libraryID, ok := representativePlacesUUID(getenv(representativePlacesScaleLibraryEnv))
	if !ok {
		return representativePlacesScaleConfig{}, errRepresentativePlacesAuthority
	}
	mapFilterToken := strings.TrimSpace(getenv(representativePlacesScaleTokenEnv))
	if mapFilterToken == "" {
		return representativePlacesScaleConfig{}, errRepresentativePlacesAuthority
	}
	cases, err := decodeRepresentativePlacesScaleCases(getenv(representativePlacesScaleCasesEnv))
	if err != nil {
		return representativePlacesScaleConfig{}, errRepresentativePlacesManifest
	}
	return representativePlacesScaleConfig{
		DatabaseURL: databaseURL, DatabaseName: databaseTarget.Database, UserID: userID,
		SessionID: sessionID, LibraryID: libraryID, MapFilterToken: mapFilterToken, Cases: cases,
	}, nil
}

type representativePlacesDatabaseIdentity struct {
	Host     string
	Port     uint16
	Database string
}

func representativePlacesDatabaseTarget(raw string) (representativePlacesDatabaseIdentity, bool) {
	if strings.TrimSpace(raw) == "" {
		return representativePlacesDatabaseIdentity{}, false
	}
	configuration, err := pgxpool.ParseConfig(raw)
	if err != nil || configuration.ConnConfig.Database == "" {
		return representativePlacesDatabaseIdentity{}, false
	}
	databaseName := configuration.ConnConfig.Database
	if databaseName == "postgres" || databaseName == "template0" || databaseName == "template1" {
		return representativePlacesDatabaseIdentity{}, false
	}
	return representativePlacesDatabaseIdentity{
		Host:     canonicalRepresentativePlacesDatabaseHost(configuration.ConnConfig.Host),
		Port:     configuration.ConnConfig.Port,
		Database: databaseName,
	}, true
}

func canonicalRepresentativePlacesDatabaseHost(host string) string {
	normalized := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	switch normalized {
	case "localhost", "127.0.0.1", "::1":
		return "loopback"
	default:
		return normalized
	}
}

func representativePlacesOrdinaryDatabaseTarget(target representativePlacesDatabaseIdentity, getenv func(string) string) bool {
	for _, environmentName := range []string{"CARLINA_TEST_DATABASE_URL", "CARLINA_SCALE_TEST_DATABASE_URL"} {
		ordinary, ok := representativePlacesDatabaseTarget(strings.TrimSpace(getenv(environmentName)))
		if ok && ordinary == target {
			return true
		}
	}
	return false
}

func verifyRepresentativePlacesDatabase(ctx context.Context, pool *pgxpool.Pool, expectedName string) error {
	var actualName string
	if err := pool.QueryRow(ctx, `SELECT current_database()`).Scan(&actualName); err != nil {
		return err
	}
	if actualName != expectedName {
		return errRepresentativePlacesDatabase
	}
	return nil
}

func representativePlacesUUID(raw string) (string, bool) {
	value := strings.ToLower(strings.TrimSpace(raw))
	return value, representativePlacesUUIDPattern.MatchString(value)
}

func decodeRepresentativePlacesScaleCases(raw string) ([]representativePlacesScaleCase, error) {
	canonical, err := settings.CanonicalizeDocumentJSON([]byte(strings.TrimSpace(raw)))
	if err != nil {
		return nil, errRepresentativePlacesManifest
	}
	decoder := json.NewDecoder(bytes.NewReader(canonical.JSON()))
	decoder.DisallowUnknownFields()
	var manifest representativePlacesScaleManifest
	if err := decoder.Decode(&manifest); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errRepresentativePlacesManifest
	}
	if len(manifest.Cases) != 4 {
		return nil, errRepresentativePlacesManifest
	}
	wantedNames := map[string]struct{}{
		"world": {}, "mid": {}, "default-high": {}, "hard-high": {},
	}
	seenNames := make(map[string]struct{}, len(manifest.Cases))
	cases := make([]representativePlacesScaleCase, 0, len(manifest.Cases))
	for _, declared := range manifest.Cases {
		name := strings.TrimSpace(declared.Name)
		if name == "" || len(name) > representativePlacesScaleMaxCaseName || name != declared.Name {
			return nil, errRepresentativePlacesManifest
		}
		if _, ok := wantedNames[name]; !ok {
			return nil, errRepresentativePlacesManifest
		}
		if _, duplicate := seenNames[name]; duplicate {
			return nil, errRepresentativePlacesManifest
		}
		seenNames[name] = struct{}{}
		query, err := canonicalRepresentativePlacesScaleQuery(places.ViewportQuery{
			Bounds: places.Bounds{West: declared.Bounds.West, South: declared.Bounds.South, East: declared.Bounds.East, North: declared.Bounds.North},
			Zoom:   declared.Zoom, Limit: declared.Limit,
		})
		if err != nil {
			return nil, errRepresentativePlacesManifest
		}
		cases = append(cases, representativePlacesScaleCase{Name: name, Query: query})
	}
	if len(seenNames) != len(wantedNames) {
		return nil, errRepresentativePlacesManifest
	}
	sort.Slice(cases, func(left, right int) bool { return cases[left].Name < cases[right].Name })
	return cases, nil
}

func canonicalRepresentativePlacesScaleQuery(query places.ViewportQuery) (places.ViewportQuery, error) {
	normalized, err := places.NormalizeViewportQueryForMeasurement(query)
	if err != nil {
		return places.ViewportQuery{}, err
	}
	normalized.Bounds.West = canonicalRepresentativePlacesScaleZero(normalized.Bounds.West)
	normalized.Bounds.South = canonicalRepresentativePlacesScaleZero(normalized.Bounds.South)
	normalized.Bounds.East = canonicalRepresentativePlacesScaleZero(normalized.Bounds.East)
	normalized.Bounds.North = canonicalRepresentativePlacesScaleZero(normalized.Bounds.North)
	return normalized, nil
}

func canonicalRepresentativePlacesScaleZero(value float64) float64 {
	if value == 0 {
		return 0
	}
	return value
}

func measureRepresentativeViewportScaleCase(ctx context.Context, repository *places.Repository, scope places.Scope, testCase representativePlacesScaleCase) (representativePlacesScaleStats, error) {
	for index := 0; index < representativePlacesScaleWarmup; index++ {
		if _, err := repository.Viewport(ctx, scope, testCase.Query); err != nil {
			return representativePlacesScaleStats{}, err
		}
	}
	stats := representativePlacesScaleStats{
		QueryDurations: make([]time.Duration, 0, representativePlacesScaleSamples),
		JSONDurations:  make([]time.Duration, 0, representativePlacesScaleSamples),
	}
	for index := 0; index < representativePlacesScaleSamples; index++ {
		queryStart := time.Now()
		viewport, err := repository.Viewport(ctx, scope, testCase.Query)
		queryDuration := time.Since(queryStart)
		if err != nil {
			return representativePlacesScaleStats{}, err
		}
		featureCount, summedCount := representativePlacesViewportFacts(viewport)
		var encoded bytes.Buffer
		encodeStart := time.Now()
		if err := json.NewEncoder(&encoded).Encode(viewport); err != nil {
			return representativePlacesScaleStats{}, err
		}
		encodeDuration := time.Since(encodeStart)
		if encoded.Len() == 0 || encoded.Bytes()[encoded.Len()-1] != '\n' {
			return representativePlacesScaleStats{}, errors.New("representative Places JSON encoding was empty")
		}
		if index == 0 {
			stats.FeatureCount = featureCount
			stats.SummedCount = summedCount
			stats.Truncated = viewport.Truncated
			stats.JSONBytes = encoded.Len()
		} else if featureCount != stats.FeatureCount || summedCount != stats.SummedCount || viewport.Truncated != stats.Truncated || encoded.Len() != stats.JSONBytes {
			return representativePlacesScaleStats{}, errors.New("representative Places output shape changed during measurement")
		}
		stats.QueryDurations = append(stats.QueryDurations, queryDuration)
		stats.JSONDurations = append(stats.JSONDurations, encodeDuration)
	}
	return stats, nil
}

func explainRepresentativeViewportScaleCase(ctx context.Context, pool *pgxpool.Pool, scope places.Scope, testCase representativePlacesScaleCase) (representativePlacesScaleExplain, error) {
	statement, arguments, err := places.BuildViewportQueryForMeasurement(scope, testCase.Query)
	if err != nil {
		return representativePlacesScaleExplain{}, err
	}
	var raw []byte
	if err := pool.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+statement, arguments...).Scan(&raw); err != nil {
		return representativePlacesScaleExplain{}, err
	}
	var documents []map[string]any
	if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
		return representativePlacesScaleExplain{}, errors.New("representative Places plan JSON was invalid")
	}
	return representativePlacesScaleExplainDocument(documents[0])
}

func representativePlacesScaleExplainDocument(document map[string]any) (representativePlacesScaleExplain, error) {
	evidence := representativePlacesScaleExplain{
		ExecutionMS: representativePlacesScaleNumber(document["Execution Time"]),
		PlanningMS:  representativePlacesScaleNumber(document["Planning Time"]),
	}
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		evidence.PlanNodes++
		actualRows := int64(representativePlacesScaleNumber(node["Actual Rows"]))
		if actualRows > evidence.MaxActualRows {
			evidence.MaxActualRows = actualRows
		}
		nodeType, _ := node["Node Type"].(string)
		relationName, _ := node["Relation Name"].(string)
		indexName, _ := node["Index Name"].(string)
		if relationName == "asset_locations" && nodeType == "Seq Scan" {
			evidence.LocationSeqScan = true
		}
		if indexName == "asset_locations_point_gist" {
			evidence.LocationGiSTUsed = true
			evidence.LocationIndexUsed = true
		}
		if indexName == "asset_locations_library_updated" {
			evidence.LocationIndexUsed = true
		}
		children, _ := node["Plans"].([]any)
		for _, child := range children {
			if childNode, ok := child.(map[string]any); ok {
				walk(childNode)
			}
		}
	}
	root, ok := document["Plan"].(map[string]any)
	if !ok {
		return representativePlacesScaleExplain{}, errors.New("representative Places plan root was invalid")
	}
	evidence.SharedHitBlocks = int64(representativePlacesScaleNumber(root["Shared Hit Blocks"]))
	evidence.SharedReadBlocks = int64(representativePlacesScaleNumber(root["Shared Read Blocks"]))
	walk(root)
	return evidence, nil
}

func representativePlacesScaleNumber(value any) float64 {
	switch number := value.(type) {
	case float64:
		if math.IsNaN(number) || math.IsInf(number, 0) {
			return 0
		}
		return number
	case json.Number:
		parsed, err := number.Float64()
		if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
			return 0
		}
		return parsed
	default:
		return 0
	}
}

func formatRepresentativeViewportScaleLog(name string, stats representativePlacesScaleStats, explain representativePlacesScaleExplain) string {
	return "representative Places aggregate only: condition=warm-after-8 case=" + name +
		" features=" + strconv.Itoa(stats.FeatureCount) +
		" summed_count=" + strconv.Itoa(stats.SummedCount) +
		" truncated=" + strconv.FormatBool(stats.Truncated) +
		" json_bytes=" + strconv.Itoa(stats.JSONBytes) +
		" query_p50_ms=" + strconv.FormatFloat(representativePlacesMilliseconds(representativePlacesPercentileDuration(stats.QueryDurations, 0.50)), 'f', 3, 64) +
		" query_p95_ms=" + strconv.FormatFloat(representativePlacesMilliseconds(representativePlacesPercentileDuration(stats.QueryDurations, 0.95)), 'f', 3, 64) +
		" json_p50_ms=" + strconv.FormatFloat(representativePlacesMilliseconds(representativePlacesPercentileDuration(stats.JSONDurations, 0.50)), 'f', 3, 64) +
		" json_p95_ms=" + strconv.FormatFloat(representativePlacesMilliseconds(representativePlacesPercentileDuration(stats.JSONDurations, 0.95)), 'f', 3, 64) +
		" explain_execution_ms=" + strconv.FormatFloat(explain.ExecutionMS, 'f', 3, 64) +
		" explain_planning_ms=" + strconv.FormatFloat(explain.PlanningMS, 'f', 3, 64) +
		" explain_shared_hit_blocks=" + strconv.FormatInt(explain.SharedHitBlocks, 10) +
		" explain_shared_read_blocks=" + strconv.FormatInt(explain.SharedReadBlocks, 10) +
		" explain_plan_nodes=" + strconv.Itoa(explain.PlanNodes) +
		" explain_max_actual_rows=" + strconv.FormatInt(explain.MaxActualRows, 10) +
		" location_gist_used=" + strconv.FormatBool(explain.LocationGiSTUsed) +
		" location_index_used=" + strconv.FormatBool(explain.LocationIndexUsed) +
		" location_seq_scan=" + strconv.FormatBool(explain.LocationSeqScan) +
		" samples=" + strconv.Itoa(representativePlacesScaleSamples) +
		" warmups=" + strconv.Itoa(representativePlacesScaleWarmup) +
		"; not HTTP/browser/filmstrip-hydration/result-opening evidence"
}

func representativePlacesViewportFacts(viewport places.Viewport) (featureCount, summedCount int) {
	for _, feature := range viewport.Features {
		featureCount++
		summedCount += int(feature.Properties.Count)
	}
	return featureCount, summedCount
}

func representativePlacesPercentileDuration(values []time.Duration, percentile float64) time.Duration {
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

func representativePlacesMilliseconds(duration time.Duration) float64 {
	return float64(duration) / float64(time.Millisecond)
}

// The representative lane only needs identity's read-only map resolver. A
// test hasher avoids allocating the production Argon2 memory budget while
// preserving the constructor's ordinary dependency shape; no password path is
// reachable from this test.
type representativePlacesPasswordHasher struct{}

func (representativePlacesPasswordHasher) Hash([]byte) (string, error) {
	return "representative-test-hash", nil
}

func (representativePlacesPasswordHasher) Verify([]byte, string) (bool, error) { return false, nil }

func newRepresentativeIdentityRepository(pool *pgxpool.Pool) (*identity.Repository, error) {
	return identity.New(pool, representativePlacesPasswordHasher{}, sessionpolicy.Default())
}

func TestRepresentativePlacesScaleConfigClosedByDefault(t *testing.T) {
	if _, err := representativePlacesScaleConfigFromEnv(func(string) string { return "" }); !errors.Is(err, errRepresentativePlacesNotOptedIn) {
		t.Fatalf("closed representative config error = %v", err)
	}
}

func TestRepresentativePlacesScaleConfigRejectsOrdinaryDatabaseAndMissingScope(t *testing.T) {
	valid := representativePlacesScaleTestEnv()
	valid.values[representativePlacesScaleDatabaseEnv] = "postgresql://representative@127.0.0.1/ordinary_test?application_name=measurement&sslmode=disable"
	valid.values["CARLINA_TEST_DATABASE_URL"] = "postgres://other@localhost:5432/ordinary_test?sslmode=disable&application_name=tests"
	if _, err := representativePlacesScaleConfigFromEnv(valid.lookup); !errors.Is(err, errRepresentativePlacesDatabase) {
		t.Fatalf("ordinary database error = %v", err)
	}
	valid = representativePlacesScaleTestEnv()
	delete(valid.values, representativePlacesScaleSessionEnv)
	if _, err := representativePlacesScaleConfigFromEnv(valid.lookup); !errors.Is(err, errRepresentativePlacesAuthority) {
		t.Fatalf("missing session error = %v", err)
	}
}

func TestRepresentativePlacesScaleExplainReportsLocationPlanShape(t *testing.T) {
	document := map[string]any{
		"Execution Time": float64(4),
		"Planning Time":  float64(2),
		"Plan": map[string]any{
			"Node Type":          "Aggregate",
			"Actual Rows":        float64(3),
			"Shared Hit Blocks":  float64(11),
			"Shared Read Blocks": float64(5),
			"Plans": []any{
				map[string]any{
					"Node Type":   "Bitmap Index Scan",
					"Index Name":  "asset_locations_point_gist",
					"Actual Rows": float64(17),
				},
				map[string]any{
					"Node Type":     "Seq Scan",
					"Relation Name": "asset_locations",
					"Actual Rows":   float64(9),
				},
			},
		},
	}
	evidence, err := representativePlacesScaleExplainDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	if !evidence.LocationGiSTUsed || !evidence.LocationIndexUsed || !evidence.LocationSeqScan {
		t.Fatalf("location plan shape = %+v", evidence)
	}
	if evidence.MaxActualRows != 17 || evidence.PlanNodes != 3 || evidence.SharedHitBlocks != 11 || evidence.SharedReadBlocks != 5 {
		t.Fatalf("aggregate plan evidence = %+v", evidence)
	}
}

func TestRepresentativePlacesScaleConfigValidatesCanonicalDistinctCases(t *testing.T) {
	valid := representativePlacesScaleTestEnv()
	configuration, err := representativePlacesScaleConfigFromEnv(valid.lookup)
	if err != nil || len(configuration.Cases) != 4 {
		t.Fatalf("valid representative config = %+v, %v", configuration, err)
	}
	if configuration.Cases[0].Name != "default-high" || configuration.Cases[1].Name != "hard-high" || configuration.Cases[2].Name != "mid" || configuration.Cases[3].Name != "world" {
		t.Fatalf("cases were not canonically ordered: %+v", configuration.Cases)
	}
	if math.Signbit(configuration.Cases[3].Query.Bounds.West) {
		t.Fatal("canonical zero retained a negative sign")
	}
	invalid := representativePlacesScaleTestEnv()
	invalid.values[representativePlacesScaleCasesEnv] = `{"cases":[{"name":"world","bounds":{"west":0,"south":0,"east":1,"north":1},"zoom":0},{"name":"mid","bounds":{"west":0,"south":0,"east":1,"north":1},"zoom":1},{"name":"default-high","bounds":{"west":0,"south":0,"east":1,"north":1},"zoom":2},{"name":"default-high","bounds":{"west":0,"south":0,"east":1,"north":1},"zoom":3}]}`
	if _, err := representativePlacesScaleConfigFromEnv(invalid.lookup); !errors.Is(err, errRepresentativePlacesManifest) {
		t.Fatalf("duplicate case error = %v", err)
	}
}

func TestRepresentativePlacesScaleLogContainsAggregatesOnly(t *testing.T) {
	stats := representativePlacesScaleStats{
		FeatureCount: 2, SummedCount: 3, JSONBytes: 128,
		QueryDurations: []time.Duration{time.Millisecond, 2 * time.Millisecond},
		JSONDurations:  []time.Duration{time.Microsecond, 2 * time.Microsecond},
	}
	output := formatRepresentativeViewportScaleLog("world", stats, representativePlacesScaleExplain{ExecutionMS: 1, PlanningMS: 2, PlanNodes: 3})
	for _, forbidden := range []string{"asset_id", "revision_id", "library_id", "session-id", "map-token", "19.123456", "SELECT", "coordinates"} {
		if strings.Contains(output, forbidden) {
			t.Fatalf("aggregate log contains forbidden %q: %s", forbidden, output)
		}
	}
	if !strings.Contains(output, "condition=warm-after-8") || !strings.Contains(output, "features=2") || !strings.Contains(output, "summed_count=3") || !strings.Contains(output, "samples=30") || !strings.Contains(output, "warmups=8") {
		t.Fatalf("aggregate log omitted required facts: %s", output)
	}
}

type representativePlacesScaleTestEnvironment struct {
	values map[string]string
}

func (environment representativePlacesScaleTestEnvironment) lookup(name string) string {
	return environment.values[name]
}

func representativePlacesScaleTestEnv() representativePlacesScaleTestEnvironment {
	return representativePlacesScaleTestEnvironment{values: map[string]string{
		representativePlacesScaleOptInEnv:    "1",
		representativePlacesScaleDatabaseEnv: "postgres://representative@representative-db.invalid:5432/carlina_representative",
		representativePlacesScaleUserEnv:     "11111111-1111-4111-8111-111111111111",
		representativePlacesScaleSessionEnv:  "22222222-2222-4222-8222-222222222222",
		representativePlacesScaleLibraryEnv:  "33333333-3333-4333-8333-333333333333",
		representativePlacesScaleTokenEnv:    "opaque-test-token",
		representativePlacesScaleCasesEnv:    `{"cases":[{"name":"world","bounds":{"west":-0.0,"south":-85.05112878,"east":180,"north":85.05112878},"zoom":0},{"name":"mid","bounds":{"west":-10,"south":40,"east":10,"north":60},"zoom":8},{"name":"default-high","bounds":{"west":-1,"south":49,"east":1,"north":51},"zoom":18},{"name":"hard-high","bounds":{"west":-0.5,"south":49.5,"east":0.5,"north":50.5},"zoom":22,"limit":5000}]}`,
	}}
}
