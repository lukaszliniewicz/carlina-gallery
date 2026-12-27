//go:build integration && scale && places_http

package places_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

const (
	representativePlacesHTTPOptInEnv       = "CARLINA_PLACES_REPRESENTATIVE_HTTP"
	representativePlacesHTTPOriginEnv      = "CARLINA_PLACES_REPRESENTATIVE_HTTP_ORIGIN"
	representativePlacesHTTPAuthoritiesEnv = "CARLINA_PLACES_REPRESENTATIVE_HTTP_AUTHORITIES_JSON"
	representativePlacesHTTPCaseEnv        = "CARLINA_PLACES_REPRESENTATIVE_HTTP_CASE"

	representativePlacesHTTPAuthorityMin = 5
	representativePlacesHTTPAuthorityMax = 32
	representativePlacesHTTPResultCap    = 32

	representativePlacesHTTPMaxManifestBytes = 128 * 1024
	representativePlacesHTTPViewportBody     = 16 * 1024 * 1024
	representativePlacesHTTPFilmstripBody    = 8 * 1024 * 1024
	representativePlacesHTTPResultBody       = 8 * 1024 * 1024
	representativePlacesHTTPCreateBody       = 64 * 1024
	representativePlacesHTTPTimeout          = 30 * time.Second
	representativePlacesHTTPRunTimeout       = 3 * time.Minute
	representativePlacesHTTPResultLimit      = 60
)

var (
	representativePlacesHTTPPhotoFeatureID = regexp.MustCompile(`^photo:[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}:[1-9][0-9]*$`)
	representativePlacesHTTPClusterID      = regexp.MustCompile(`^cluster:[0-9a-f]{32}$`)
	errRepresentativePlacesHTTPNotOptedIn  = errors.New("representative Places HTTP measurement is not opted in")
	errRepresentativePlacesHTTPConfig      = errors.New("representative Places HTTP measurement configuration is closed")
	errRepresentativePlacesHTTPAuthority   = errors.New("representative Places HTTP measurement authority is unavailable")
	errRepresentativePlacesHTTPBody        = errors.New("representative Places HTTP response body is unavailable")
	errRepresentativePlacesHTTPResponse    = errors.New("representative Places HTTP response is unavailable")
)

// TestPlacesRepresentativeHTTPScaleAuthorized is an explicit live-protocol
// observation lane. It is deliberately test-only and closed unless the
// operator supplies a loopback service, a dedicated representative database,
// the existing four-case private manifest, and a pool of pre-existing
// authenticated authorities. It never logs private request or response data.
// Set CARLINA_PLACES_REPRESENTATIVE_HTTP_CASE to one of the four manifest case
// names and invoke this lane once per case; keeping each invocation short
// avoids exhausting the map-filter TTL while retaining complete-manifest
// validation on every run.
//
// The only intentional database mutation is the existing Places result-scope
// POST, which creates short-lived scopes so the complete result round trip can
// be measured. The service's normal authenticated session resolver may refresh
// last-seen timestamps as part of accepting those requests; this runner does
// not issue, revoke, or delete sessions, tokens, or scopes.
func TestPlacesRepresentativeHTTPScaleAuthorized(t *testing.T) {
	configuration, err := representativePlacesHTTPConfigFromEnv(os.Getenv)
	if errors.Is(err, errRepresentativePlacesHTTPNotOptedIn) {
		t.Skip("representative Places HTTP measurement is opt-in only")
	}
	if err != nil {
		t.Fatal("representative Places HTTP measurement configuration is closed")
	}

	ctx, cancel := context.WithTimeout(context.Background(), representativePlacesHTTPRunTimeout)
	defer cancel()
	pool, err := database.Open(ctx, configuration.DatabaseURL, database.PoolSettings{
		MaxConnections: 2, MinConnections: 0, ConnectTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal("representative Places HTTP measurement database is unavailable")
	}
	defer pool.Close()
	if err := verifyRepresentativePlacesDatabase(ctx, pool, configuration.DatabaseName); err != nil {
		t.Fatal("representative Places HTTP measurement database identity is unavailable")
	}
	if err := validateRepresentativePlacesHTTPAuthorities(ctx, pool, configuration.Authorities, configuration.LibraryID); err != nil {
		t.Fatal("representative Places HTTP measurement authority is unavailable")
	}
	if err := verifyRepresentativePlacesHTTPResultCapacity(ctx, pool, configuration.Authorities); err != nil {
		t.Fatal("representative Places HTTP result-scope capacity is unavailable")
	}

	runner, err := newRepresentativePlacesHTTPRunner(configuration.Origin, configuration.Authorities)
	if err != nil {
		t.Fatal("representative Places HTTP client is unavailable")
	}
	defer runner.close()

	t.Run(configuration.Case.Name, func(t *testing.T) {
		testCase := configuration.Case
		viewportAuthority := configuration.Authorities[0]
		selection, err := runner.firstAuthorizedViewport(ctx, viewportAuthority, testCase)
		if err != nil {
			t.Fatal("representative Places first authorized viewport is unavailable")
		}
		viewportStats, err := runner.measureViewport(ctx, viewportAuthority, testCase)
		if err != nil {
			t.Fatal("representative Places HTTP viewport measurement failed")
		}
		filmstripStats, err := runner.measureFilmstrip(ctx, viewportAuthority, testCase, selection)
		if err != nil {
			t.Fatal("representative Places HTTP filmstrip measurement failed")
		}
		resultCreateStats, resultPageStats, err := runner.measureResultRoundTrip(ctx, testCase)
		if err != nil {
			t.Fatal("representative Places HTTP result measurement failed")
		}
		t.Log(formatRepresentativePlacesHTTPLog(testCase.Name, viewportStats))
		t.Log(formatRepresentativePlacesHTTPLog(testCase.Name, filmstripStats))
		t.Log(formatRepresentativePlacesHTTPLog(testCase.Name, resultCreateStats))
		t.Log(formatRepresentativePlacesHTTPLog(testCase.Name, resultPageStats))
	})
	if runner.resultCalls != representativePlacesScaleWarmup+representativePlacesScaleSamples {
		t.Fatal("representative Places HTTP result-scope call count is not bounded")
	}
	for _, calls := range runner.resultCallsBySession {
		if calls > representativePlacesHTTPResultCap {
			t.Fatal("representative Places HTTP result-scope session cap was exceeded")
		}
	}
}

type representativePlacesHTTPConfig struct {
	DatabaseURL  string
	DatabaseName string
	Origin       string
	LibraryID    string
	Case         representativePlacesScaleCase
	Authorities  []representativePlacesHTTPAuthority
}

type representativePlacesHTTPAuthority struct {
	UserID         string `json:"user_id"`
	SessionID      string `json:"session_id"`
	LibraryID      string `json:"library_id"`
	SessionCookie  string `json:"session_cookie"`
	CSRFToken      string `json:"csrf_token"`
	MapFilterToken string `json:"map_filter_token"`
}

type representativePlacesHTTPAuthorityManifest struct {
	Authorities []representativePlacesHTTPAuthority `json:"authorities"`
}

func representativePlacesHTTPConfigFromEnv(getenv func(string) string) (representativePlacesHTTPConfig, error) {
	if getenv(representativePlacesHTTPOptInEnv) != "1" {
		return representativePlacesHTTPConfig{}, errRepresentativePlacesHTTPNotOptedIn
	}
	origin, ok := representativePlacesHTTPOrigin(getenv(representativePlacesHTTPOriginEnv))
	if !ok {
		return representativePlacesHTTPConfig{}, errRepresentativePlacesHTTPConfig
	}
	databaseURL := strings.TrimSpace(getenv(representativePlacesScaleDatabaseEnv))
	databaseTarget, ok := representativePlacesDatabaseTarget(databaseURL)
	if !ok || representativePlacesOrdinaryDatabaseTarget(databaseTarget, getenv) {
		return representativePlacesHTTPConfig{}, errRepresentativePlacesHTTPConfig
	}
	cases, err := decodeRepresentativePlacesScaleCases(getenv(representativePlacesScaleCasesEnv))
	if err != nil {
		return representativePlacesHTTPConfig{}, errRepresentativePlacesHTTPConfig
	}
	caseName := strings.TrimSpace(getenv(representativePlacesHTTPCaseEnv))
	if caseName == "" || caseName != getenv(representativePlacesHTTPCaseEnv) {
		return representativePlacesHTTPConfig{}, errRepresentativePlacesHTTPConfig
	}
	var selectedCase representativePlacesScaleCase
	for _, candidate := range cases {
		if candidate.Name == caseName {
			selectedCase = candidate
			break
		}
	}
	if selectedCase.Name == "" {
		return representativePlacesHTTPConfig{}, errRepresentativePlacesHTTPConfig
	}
	authorities, libraryID, err := decodeRepresentativePlacesHTTPAuthorities(getenv(representativePlacesHTTPAuthoritiesEnv))
	if err != nil {
		return representativePlacesHTTPConfig{}, errRepresentativePlacesHTTPAuthority
	}
	return representativePlacesHTTPConfig{
		DatabaseURL: databaseURL, DatabaseName: databaseTarget.Database, Origin: origin,
		LibraryID: libraryID, Case: selectedCase, Authorities: authorities,
	}, nil
}

func representativePlacesHTTPOrigin(raw string) (string, bool) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "http" || parsed.User != nil || parsed.Host == "" || parsed.Opaque != "" || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.RawPath != "" {
		return "", false
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return "", false
	}
	host := strings.ToLower(parsed.Hostname())
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return "", false
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil || port < 1 || port > 65535 {
		return "", false
	}
	parsed.Path = ""
	parsed.RawPath = ""
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String(), true
}

func decodeRepresentativePlacesHTTPAuthorities(raw string) ([]representativePlacesHTTPAuthority, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > representativePlacesHTTPMaxManifestBytes {
		return nil, "", errRepresentativePlacesHTTPAuthority
	}
	canonical, err := settings.CanonicalizeDocumentJSON([]byte(trimmed))
	if err != nil {
		return nil, "", errRepresentativePlacesHTTPAuthority
	}
	decoder := json.NewDecoder(bytes.NewReader(canonical.JSON()))
	decoder.DisallowUnknownFields()
	var manifest representativePlacesHTTPAuthorityManifest
	if err := decoder.Decode(&manifest); err != nil {
		return nil, "", errRepresentativePlacesHTTPAuthority
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, "", errRepresentativePlacesHTTPAuthority
	}
	if len(manifest.Authorities) < representativePlacesHTTPAuthorityMin || len(manifest.Authorities) > representativePlacesHTTPAuthorityMax {
		return nil, "", errRepresentativePlacesHTTPAuthority
	}

	seenSessions := make(map[string]struct{}, len(manifest.Authorities))
	seenCookies := make(map[string]struct{}, len(manifest.Authorities))
	seenCSRF := make(map[string]struct{}, len(manifest.Authorities))
	seenMapTokens := make(map[string]struct{}, len(manifest.Authorities))
	var userID string
	var libraryID string
	for index := range manifest.Authorities {
		authority := &manifest.Authorities[index]
		var ok bool
		if authority.UserID, ok = representativePlacesUUID(authority.UserID); !ok {
			return nil, "", errRepresentativePlacesHTTPAuthority
		}
		if userID == "" {
			userID = authority.UserID
		} else if userID != authority.UserID {
			return nil, "", errRepresentativePlacesHTTPAuthority
		}
		if authority.SessionID, ok = representativePlacesUUID(authority.SessionID); !ok {
			return nil, "", errRepresentativePlacesHTTPAuthority
		}
		if authority.LibraryID, ok = representativePlacesUUID(authority.LibraryID); !ok {
			return nil, "", errRepresentativePlacesHTTPAuthority
		}
		if libraryID == "" {
			libraryID = authority.LibraryID
		} else if libraryID != authority.LibraryID {
			return nil, "", errRepresentativePlacesHTTPAuthority
		}
		for _, secret := range []*string{&authority.SessionCookie, &authority.CSRFToken, &authority.MapFilterToken} {
			if !representativePlacesHTTPSecret(*secret) {
				return nil, "", errRepresentativePlacesHTTPAuthority
			}
		}
		if _, duplicate := seenSessions[authority.SessionID]; duplicate {
			return nil, "", errRepresentativePlacesHTTPAuthority
		}
		if _, duplicate := seenCookies[authority.SessionCookie]; duplicate {
			return nil, "", errRepresentativePlacesHTTPAuthority
		}
		if _, duplicate := seenCSRF[authority.CSRFToken]; duplicate {
			return nil, "", errRepresentativePlacesHTTPAuthority
		}
		if _, duplicate := seenMapTokens[authority.MapFilterToken]; duplicate {
			return nil, "", errRepresentativePlacesHTTPAuthority
		}
		seenSessions[authority.SessionID] = struct{}{}
		seenCookies[authority.SessionCookie] = struct{}{}
		seenCSRF[authority.CSRFToken] = struct{}{}
		seenMapTokens[authority.MapFilterToken] = struct{}{}
	}
	return manifest.Authorities, libraryID, nil
}

func representativePlacesHTTPSecret(value string) bool {
	if len(value) != 43 || value != strings.TrimSpace(value) {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	return err == nil && len(decoded) == 32
}

func validateRepresentativePlacesHTTPAuthorities(ctx context.Context, pool *pgxpool.Pool, authorities []representativePlacesHTTPAuthority, libraryID string) error {
	identityRepository, err := newRepresentativeIdentityRepository(pool)
	if err != nil {
		return errRepresentativePlacesHTTPAuthority
	}
	var expectedUserID, expectedSelectorDigest, expectedCacheKey string
	for _, authority := range authorities {
		if authority.LibraryID != libraryID {
			return errRepresentativePlacesHTTPAuthority
		}
		scope, err := identityRepository.ResolveResultMapAccess(ctx, authority.MapFilterToken, authority.UserID, authority.SessionID)
		if err != nil || scope.UserID != authority.UserID || len(scope.Libraries) != 1 || scope.Libraries[0].LibraryID != libraryID {
			return errRepresentativePlacesHTTPAuthority
		}
		if expectedUserID == "" {
			expectedUserID, expectedSelectorDigest, expectedCacheKey = scope.UserID, scope.SelectorDigest, scope.CacheKey
		} else if scope.UserID != expectedUserID || scope.SelectorDigest != expectedSelectorDigest || scope.CacheKey != expectedCacheKey {
			return errRepresentativePlacesHTTPAuthority
		}
		if err := verifyRepresentativePlacesHTTPSession(ctx, pool, authority); err != nil {
			return errRepresentativePlacesHTTPAuthority
		}
		if err := verifyRepresentativePlacesHTTPMapFilterLifetime(ctx, pool, authority); err != nil {
			return errRepresentativePlacesHTTPAuthority
		}
	}
	return nil
}

// verifyRepresentativePlacesHTTPSession is a read-only witness for the exact
// cookie/CSRF pair. The public identity resolver intentionally refreshes a
// session's idle timestamp, which is appropriate for service requests but not
// for this preflight. The hash format is the repository's fixed SHA-256
// opaque-secret format and the query performs no write.
func verifyRepresentativePlacesHTTPSession(ctx context.Context, pool *pgxpool.Pool, authority representativePlacesHTTPAuthority) error {
	sessionDigest := sha256.Sum256([]byte(authority.SessionCookie))
	csrfDigest := sha256.Sum256([]byte(authority.CSRFToken))
	var valid bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM carlina.sessions AS session
			JOIN carlina.users AS gallery_user ON gallery_user.user_id=session.user_id
			WHERE session.session_id=$1::uuid AND session.user_id=$2::uuid
			  AND session.token_hash=$3 AND session.csrf_hash=$4
			  AND session.revoked_at IS NULL
			  AND session.auth_revision=gallery_user.auth_revision
			  AND gallery_user.state='active'
			  AND session.idle_expires_at>clock_timestamp()+interval '3 minutes 30 seconds'
			  AND session.absolute_expires_at>clock_timestamp()+interval '3 minutes 30 seconds'
		)`, authority.SessionID, authority.UserID, hex.EncodeToString(sessionDigest[:]), hex.EncodeToString(csrfDigest[:])).Scan(&valid)
	if err != nil || !valid {
		return errRepresentativePlacesHTTPAuthority
	}
	return nil
}

func verifyRepresentativePlacesHTTPMapFilterLifetime(ctx context.Context, pool *pgxpool.Pool, authority representativePlacesHTTPAuthority) error {
	digest := sha256.Sum256([]byte(authority.MapFilterToken))
	var valid bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM carlina.map_filter_tokens
			WHERE token_hash=$1 AND revoked_at IS NULL
			  AND expires_at > clock_timestamp() + interval '3 minutes 30 seconds'
		)`, hex.EncodeToString(digest[:])).Scan(&valid)
	if err != nil || !valid {
		return errRepresentativePlacesHTTPAuthority
	}
	return nil
}

func verifyRepresentativePlacesHTTPResultCapacity(ctx context.Context, pool *pgxpool.Pool, authorities []representativePlacesHTTPAuthority) error {
	planned := make([]int, len(authorities))
	plannedCalls := representativePlacesScaleWarmup + representativePlacesScaleSamples
	for call := 0; call < plannedCalls; call++ {
		planned[call%len(planned)]++
	}
	for index, authority := range authorities {
		var active int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.places_result_scopes WHERE session_id=$1::uuid AND expires_at>clock_timestamp()`, authority.SessionID).Scan(&active); err != nil {
			return errRepresentativePlacesHTTPAuthority
		}
		if active+planned[index] > representativePlacesHTTPResultCap {
			return errRepresentativePlacesHTTPAuthority
		}
	}
	return nil
}

type representativePlacesHTTPSelection struct {
	Kind       string
	FeatureID  string
	FeatureIDs []string
}

type representativePlacesHTTPRunner struct {
	origin               url.URL
	client               *http.Client
	authorities          []representativePlacesHTTPAuthority
	resultCalls          int
	resultCallsBySession map[string]int
}

func newRepresentativePlacesHTTPRunner(rawOrigin string, authorities []representativePlacesHTTPAuthority) (*representativePlacesHTTPRunner, error) {
	origin, ok := representativePlacesHTTPOrigin(rawOrigin)
	if !ok {
		return nil, errRepresentativePlacesHTTPConfig
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return nil, errRepresentativePlacesHTTPConfig
	}
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errRepresentativePlacesHTTPConfig
	}
	transport = transport.Clone()
	transport.Proxy = nil
	return &representativePlacesHTTPRunner{
		origin: *parsed,
		client: &http.Client{
			Transport: transport,
			Timeout:   representativePlacesHTTPTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		authorities:          authorities,
		resultCallsBySession: make(map[string]int, len(authorities)),
	}, nil
}

func (runner *representativePlacesHTTPRunner) close() {
	runner.client.CloseIdleConnections()
}

type representativePlacesHTTPSample struct {
	Duration      time.Duration
	Status        int
	ResponseBytes int
	Count         int
	ReleasedCount int64
	Truncated     bool
	HasCount      bool
	HasTruncated  bool
}

type representativePlacesHTTPStats struct {
	Operation  string
	CountLabel string
	Samples    []representativePlacesHTTPSample
}

func (runner *representativePlacesHTTPRunner) request(ctx context.Context, authority representativePlacesHTTPAuthority, method, path string, query url.Values, body []byte, maxBody int) (representativePlacesHTTPSample, []byte, error) {
	endpoint := runner.origin
	endpoint.Path = path
	endpoint.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(ctx, method, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return representativePlacesHTTPSample{}, nil, errRepresentativePlacesHTTPResponse
	}
	request.Header.Set("Accept", "application/json")
	cookie := "carlina-session=" + authority.SessionCookie
	if path == "/api/v1/places/results" {
		request.Header.Set("X-Carlina-Map-Filter", authority.MapFilterToken)
		cookie += "; carlina-csrf=" + authority.CSRFToken
	}
	if path == "/api/v1/maps/viewport" || path == "/api/v1/maps/filmstrip" {
		request.Header.Set("X-Carlina-Map-Filter", authority.MapFilterToken)
	}
	request.Header.Set("Cookie", cookie)
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
	}
	if path == "/api/v1/places/results" {
		request.Header.Set("X-CSRF-Token", authority.CSRFToken)
	}
	if strings.HasPrefix(path, "/api/v1/places/results/") {
		request.Header.Set("X-Carlina-Derivative-Negotiation", "3")
		request.Header.Set("X-Carlina-Capture-Facts", "3")
	}
	started := time.Now()
	response, err := runner.client.Do(request)
	if err != nil {
		return representativePlacesHTTPSample{Duration: time.Since(started)}, nil, errRepresentativePlacesHTTPResponse
	}
	defer response.Body.Close()
	payload, err := readRepresentativePlacesHTTPBody(response.Body, maxBody)
	sample := representativePlacesHTTPSample{Duration: time.Since(started), Status: response.StatusCode, ResponseBytes: len(payload)}
	if err != nil {
		return sample, nil, errRepresentativePlacesHTTPBody
	}
	return sample, payload, nil
}

func readRepresentativePlacesHTTPBody(reader io.Reader, maxBody int) ([]byte, error) {
	if maxBody < 1 {
		return nil, errRepresentativePlacesHTTPBody
	}
	payload, err := io.ReadAll(io.LimitReader(reader, int64(maxBody)+1))
	if err != nil || len(payload) > maxBody {
		return nil, errRepresentativePlacesHTTPBody
	}
	return payload, nil
}

func (runner *representativePlacesHTTPRunner) firstAuthorizedViewport(ctx context.Context, authority representativePlacesHTTPAuthority, testCase representativePlacesScaleCase) (representativePlacesHTTPSelection, error) {
	sample, payload, err := runner.request(ctx, authority, http.MethodGet, "/api/v1/maps/viewport", representativePlacesHTTPViewportQuery(testCase.Query), nil, representativePlacesHTTPViewportBody)
	if err != nil || sample.Status != http.StatusOK {
		return representativePlacesHTTPSelection{}, errRepresentativePlacesHTTPResponse
	}
	selection, _, err := decodeRepresentativePlacesHTTPViewport(payload)
	if err != nil {
		return representativePlacesHTTPSelection{}, errRepresentativePlacesHTTPResponse
	}
	return selection, nil
}

func (runner *representativePlacesHTTPRunner) measureViewport(ctx context.Context, authority representativePlacesHTTPAuthority, testCase representativePlacesScaleCase) (representativePlacesHTTPStats, error) {
	stats := representativePlacesHTTPStats{Operation: "viewport", CountLabel: "feature_count", Samples: make([]representativePlacesHTTPSample, 0, representativePlacesScaleSamples)}
	for index := 0; index < representativePlacesScaleWarmup; index++ {
		sample, payload, err := runner.request(ctx, authority, http.MethodGet, "/api/v1/maps/viewport", representativePlacesHTTPViewportQuery(testCase.Query), nil, representativePlacesHTTPViewportBody)
		if err != nil || sample.Status != http.StatusOK {
			return representativePlacesHTTPStats{}, errRepresentativePlacesHTTPResponse
		}
		if _, _, err := decodeRepresentativePlacesHTTPViewport(payload); err != nil {
			return representativePlacesHTTPStats{}, errRepresentativePlacesHTTPResponse
		}
	}
	for index := 0; index < representativePlacesScaleSamples; index++ {
		sample, payload, err := runner.request(ctx, authority, http.MethodGet, "/api/v1/maps/viewport", representativePlacesHTTPViewportQuery(testCase.Query), nil, representativePlacesHTTPViewportBody)
		if err != nil || sample.Status != http.StatusOK {
			return representativePlacesHTTPStats{}, errRepresentativePlacesHTTPResponse
		}
		_, facts, err := decodeRepresentativePlacesHTTPViewport(payload)
		if err != nil {
			return representativePlacesHTTPStats{}, errRepresentativePlacesHTTPResponse
		}
		sample.Count, sample.ReleasedCount, sample.Truncated, sample.HasCount, sample.HasTruncated = facts.Count, facts.ReleasedCount, facts.Truncated, true, true
		stats.Samples = append(stats.Samples, sample)
	}
	return stats, nil
}

func (runner *representativePlacesHTTPRunner) measureFilmstrip(ctx context.Context, authority representativePlacesHTTPAuthority, testCase representativePlacesScaleCase, selection representativePlacesHTTPSelection) (representativePlacesHTTPStats, error) {
	body, err := json.Marshal(representativePlacesHTTPFilmstripRequest(testCase.Query, selection))
	if err != nil {
		return representativePlacesHTTPStats{}, errRepresentativePlacesHTTPResponse
	}
	stats := representativePlacesHTTPStats{Operation: "filmstrip", CountLabel: "item_count", Samples: make([]representativePlacesHTTPSample, 0, representativePlacesScaleSamples)}
	for index := 0; index < representativePlacesScaleWarmup; index++ {
		sample, payload, requestErr := runner.request(ctx, authority, http.MethodPost, "/api/v1/maps/filmstrip", nil, body, representativePlacesHTTPFilmstripBody)
		if requestErr != nil || sample.Status != http.StatusOK {
			return representativePlacesHTTPStats{}, errRepresentativePlacesHTTPResponse
		}
		if _, err := decodeRepresentativePlacesHTTPFilmstrip(payload); err != nil {
			return representativePlacesHTTPStats{}, errRepresentativePlacesHTTPResponse
		}
	}
	for index := 0; index < representativePlacesScaleSamples; index++ {
		sample, payload, requestErr := runner.request(ctx, authority, http.MethodPost, "/api/v1/maps/filmstrip", nil, body, representativePlacesHTTPFilmstripBody)
		if requestErr != nil || sample.Status != http.StatusOK {
			return representativePlacesHTTPStats{}, errRepresentativePlacesHTTPResponse
		}
		facts, err := decodeRepresentativePlacesHTTPFilmstrip(payload)
		if err != nil {
			return representativePlacesHTTPStats{}, errRepresentativePlacesHTTPResponse
		}
		sample.Count, sample.ReleasedCount, sample.Truncated, sample.HasCount, sample.HasTruncated = facts.Count, facts.ReleasedCount, facts.Truncated, true, true
		stats.Samples = append(stats.Samples, sample)
	}
	return stats, nil
}

func (runner *representativePlacesHTTPRunner) measureResultRoundTrip(ctx context.Context, testCase representativePlacesScaleCase) (representativePlacesHTTPStats, representativePlacesHTTPStats, error) {
	createStats := representativePlacesHTTPStats{Operation: "result-create", Samples: make([]representativePlacesHTTPSample, 0, representativePlacesScaleSamples)}
	pageStats := representativePlacesHTTPStats{Operation: "result-page", CountLabel: "item_count", Samples: make([]representativePlacesHTTPSample, 0, representativePlacesScaleSamples)}
	for index := 0; index < representativePlacesScaleWarmup; index++ {
		if err := runner.measureOneResult(ctx, testCase, nil, nil); err != nil {
			return representativePlacesHTTPStats{}, representativePlacesHTTPStats{}, errRepresentativePlacesHTTPResponse
		}
	}
	for index := 0; index < representativePlacesScaleSamples; index++ {
		var createSample, pageSample representativePlacesHTTPSample
		if err := runner.measureOneResult(ctx, testCase, &createSample, &pageSample); err != nil {
			return representativePlacesHTTPStats{}, representativePlacesHTTPStats{}, errRepresentativePlacesHTTPResponse
		}
		createStats.Samples = append(createStats.Samples, createSample)
		pageStats.Samples = append(pageStats.Samples, pageSample)
	}
	return createStats, pageStats, nil
}

func (runner *representativePlacesHTTPRunner) measureOneResult(ctx context.Context, testCase representativePlacesScaleCase, createSample, pageSample *representativePlacesHTTPSample) error {
	authority := runner.authorities[runner.resultCalls%len(runner.authorities)]
	runner.resultCalls++
	runner.resultCallsBySession[authority.SessionID]++
	body, err := json.Marshal(struct {
		Kind   string     `json:"kind"`
		Bounds [4]float64 `json:"bbox"`
	}{
		Kind:   "viewport",
		Bounds: [4]float64{testCase.Query.Bounds.West, testCase.Query.Bounds.South, testCase.Query.Bounds.East, testCase.Query.Bounds.North},
	})
	if err != nil {
		return errRepresentativePlacesHTTPResponse
	}
	create, payload, err := runner.request(ctx, authority, http.MethodPost, "/api/v1/places/results", nil, body, representativePlacesHTTPCreateBody)
	if err != nil || create.Status != http.StatusCreated {
		return errRepresentativePlacesHTTPResponse
	}
	resultID, ok := decodeRepresentativePlacesHTTPResultID(payload)
	if !ok {
		return errRepresentativePlacesHTTPResponse
	}
	path := "/api/v1/places/results/" + resultID
	page, pagePayload, err := runner.request(ctx, authority, http.MethodGet, path, url.Values{"limit": {strconv.Itoa(representativePlacesHTTPResultLimit)}}, nil, representativePlacesHTTPResultBody)
	resultID = ""
	if err != nil || page.Status != http.StatusOK {
		return errRepresentativePlacesHTTPResponse
	}
	facts, err := decodeRepresentativePlacesHTTPResultPage(pagePayload)
	if err != nil {
		return errRepresentativePlacesHTTPResponse
	}
	page.Count, page.ReleasedCount, page.HasCount = facts.Count, facts.ReleasedCount, true
	if createSample != nil {
		*createSample = create
	}
	if pageSample != nil {
		*pageSample = page
	}
	return nil
}

func representativePlacesHTTPViewportQuery(query places.ViewportQuery) url.Values {
	return url.Values{
		"bbox": {strings.Join([]string{
			strconv.FormatFloat(query.Bounds.West, 'g', -1, 64),
			strconv.FormatFloat(query.Bounds.South, 'g', -1, 64),
			strconv.FormatFloat(query.Bounds.East, 'g', -1, 64),
			strconv.FormatFloat(query.Bounds.North, 'g', -1, 64),
		}, ",")},
		"zoom": {strconv.Itoa(query.Zoom)},
	}
}

func representativePlacesHTTPFilmstripRequest(query places.ViewportQuery, selection representativePlacesHTTPSelection) any {
	bounds := [4]float64{query.Bounds.West, query.Bounds.South, query.Bounds.East, query.Bounds.North}
	if selection.Kind == "cluster" {
		return struct {
			Kind      string     `json:"kind"`
			Bounds    [4]float64 `json:"bbox"`
			Zoom      int        `json:"zoom"`
			FeatureID string     `json:"feature_id"`
		}{"cluster", bounds, query.Zoom, selection.FeatureID}
	}
	return struct {
		Kind       string     `json:"kind"`
		Bounds     [4]float64 `json:"bbox"`
		Zoom       int        `json:"zoom"`
		FeatureIDs []string   `json:"feature_ids"`
	}{"points", bounds, query.Zoom, selection.FeatureIDs}
}

type representativePlacesHTTPViewportFacts struct {
	Count         int
	ReleasedCount int64
	Truncated     bool
}

func decodeRepresentativePlacesHTTPViewport(raw []byte) (representativePlacesHTTPSelection, representativePlacesHTTPViewportFacts, error) {
	var payload struct {
		Features []struct {
			ID         string `json:"id"`
			Properties struct {
				Kind  string `json:"kind"`
				Count int64  `json:"count"`
			} `json:"properties"`
		} `json:"features"`
		Truncated bool `json:"truncated"`
	}
	if json.Unmarshal(raw, &payload) != nil || len(payload.Features) == 0 {
		return representativePlacesHTTPSelection{}, representativePlacesHTTPViewportFacts{}, errRepresentativePlacesHTTPResponse
	}
	facts := representativePlacesHTTPViewportFacts{Count: len(payload.Features), Truncated: payload.Truncated}
	points := make([]string, 0, minInt(len(payload.Features), 64))
	clusterID := ""
	for _, feature := range payload.Features {
		if feature.Properties.Count < 0 {
			return representativePlacesHTTPSelection{}, representativePlacesHTTPViewportFacts{}, errRepresentativePlacesHTTPResponse
		}
		facts.ReleasedCount += feature.Properties.Count
		switch feature.Properties.Kind {
		case "cluster":
			if feature.Properties.Count < 2 || !representativePlacesHTTPClusterID.MatchString(feature.ID) {
				return representativePlacesHTTPSelection{}, representativePlacesHTTPViewportFacts{}, errRepresentativePlacesHTTPResponse
			}
			if clusterID == "" {
				clusterID = feature.ID
			}
		case "photo":
			if feature.Properties.Count != 1 || !representativePlacesHTTPPhotoFeatureID.MatchString(feature.ID) {
				return representativePlacesHTTPSelection{}, representativePlacesHTTPViewportFacts{}, errRepresentativePlacesHTTPResponse
			}
			if len(points) < 64 {
				points = append(points, feature.ID)
			}
		default:
			return representativePlacesHTTPSelection{}, representativePlacesHTTPViewportFacts{}, errRepresentativePlacesHTTPResponse
		}
	}
	if clusterID != "" {
		return representativePlacesHTTPSelection{Kind: "cluster", FeatureID: clusterID}, facts, nil
	}
	if len(points) == 0 {
		return representativePlacesHTTPSelection{}, representativePlacesHTTPViewportFacts{}, errRepresentativePlacesHTTPResponse
	}
	return representativePlacesHTTPSelection{Kind: "points", FeatureIDs: points}, facts, nil
}

func decodeRepresentativePlacesHTTPFilmstrip(raw []byte) (representativePlacesHTTPViewportFacts, error) {
	var payload struct {
		ReleasedCount int64             `json:"released_count"`
		Truncated     bool              `json:"truncated"`
		Items         []json.RawMessage `json:"items"`
	}
	if json.Unmarshal(raw, &payload) != nil || payload.ReleasedCount < 0 || len(payload.Items) == 0 || len(payload.Items) > 64 || payload.ReleasedCount < int64(len(payload.Items)) {
		return representativePlacesHTTPViewportFacts{}, errRepresentativePlacesHTTPResponse
	}
	return representativePlacesHTTPViewportFacts{Count: len(payload.Items), ReleasedCount: payload.ReleasedCount, Truncated: payload.Truncated}, nil
}

func decodeRepresentativePlacesHTTPResultID(raw []byte) (string, bool) {
	var payload struct {
		ID string `json:"result_id"`
	}
	if json.Unmarshal(raw, &payload) != nil || !representativePlacesUUIDPattern.MatchString(payload.ID) {
		return "", false
	}
	return payload.ID, true
}

func decodeRepresentativePlacesHTTPResultPage(raw []byte) (representativePlacesHTTPViewportFacts, error) {
	var payload struct {
		Items []json.RawMessage `json:"items"`
	}
	if json.Unmarshal(raw, &payload) != nil || len(payload.Items) > representativePlacesHTTPResultLimit {
		return representativePlacesHTTPViewportFacts{}, errRepresentativePlacesHTTPResponse
	}
	return representativePlacesHTTPViewportFacts{Count: len(payload.Items), ReleasedCount: int64(len(payload.Items))}, nil
}

func formatRepresentativePlacesHTTPLog(caseName string, stats representativePlacesHTTPStats) string {
	if len(stats.Samples) == 0 {
		return "representative Places HTTP aggregate only: condition=warm-after-8 case=" + caseName + " operation=" + stats.Operation + " samples=0"
	}
	status := make(map[int]int)
	for _, sample := range stats.Samples {
		status[sample.Status]++
	}
	statusParts := make([]string, 0, len(status))
	for code, count := range status {
		statusParts = append(statusParts, strconv.Itoa(code)+"="+strconv.Itoa(count))
	}
	sort.Strings(statusParts)
	result := "representative Places HTTP aggregate only: condition=warm-after-8 case=" + caseName +
		" operation=" + stats.Operation + " samples=" + strconv.Itoa(len(stats.Samples)) +
		" warmups=" + strconv.Itoa(representativePlacesScaleWarmup) +
		" status=" + strings.Join(statusParts, ",") +
		" response_bytes_p50=" + strconv.Itoa(representativePlacesHTTPIntPercentile(stats.Samples, func(sample representativePlacesHTTPSample) int { return sample.ResponseBytes }, 0.50)) +
		" response_bytes_p95=" + strconv.Itoa(representativePlacesHTTPIntPercentile(stats.Samples, func(sample representativePlacesHTTPSample) int { return sample.ResponseBytes }, 0.95)) +
		" duration_p50_ms=" + strconv.FormatFloat(representativePlacesHTTPDurationPercentile(stats.Samples, 0.50), 'f', 3, 64) +
		" duration_p95_ms=" + strconv.FormatFloat(representativePlacesHTTPDurationPercentile(stats.Samples, 0.95), 'f', 3, 64)
	if stats.CountLabel != "" {
		result += " " + stats.CountLabel + "_p50=" + strconv.Itoa(representativePlacesHTTPIntPercentile(stats.Samples, func(sample representativePlacesHTTPSample) int { return sample.Count }, 0.50)) +
			" " + stats.CountLabel + "_p95=" + strconv.Itoa(representativePlacesHTTPIntPercentile(stats.Samples, func(sample representativePlacesHTTPSample) int { return sample.Count }, 0.95)) +
			" released_count_p50=" + strconv.FormatInt(representativePlacesHTTPInt64Percentile(stats.Samples, func(sample representativePlacesHTTPSample) int64 { return sample.ReleasedCount }, 0.50), 10) +
			" released_count_p95=" + strconv.FormatInt(representativePlacesHTTPInt64Percentile(stats.Samples, func(sample representativePlacesHTTPSample) int64 { return sample.ReleasedCount }, 0.95), 10)
		truncated := false
		for _, sample := range stats.Samples {
			truncated = truncated || (sample.HasTruncated && sample.Truncated)
		}
		result += " truncated_any=" + strconv.FormatBool(truncated)
	}
	return result + "; excludes cold/process/connection, browser/render/JS-heap/frame, and cache evidence"
}

func representativePlacesHTTPDurationPercentile(samples []representativePlacesHTTPSample, percentile float64) float64 {
	values := make([]time.Duration, 0, len(samples))
	for _, sample := range samples {
		values = append(values, sample.Duration)
	}
	sort.Slice(values, func(left, right int) bool { return values[left] < values[right] })
	if len(values) == 0 {
		return 0
	}
	index := int(math.Ceil(percentile*float64(len(values)))) - 1
	if index < 0 {
		index = 0
	}
	if index >= len(values) {
		index = len(values) - 1
	}
	return float64(values[index]) / float64(time.Millisecond)
}

func representativePlacesHTTPIntPercentile(samples []representativePlacesHTTPSample, value func(representativePlacesHTTPSample) int, percentile float64) int {
	values := make([]int, 0, len(samples))
	for _, sample := range samples {
		values = append(values, value(sample))
	}
	sort.Ints(values)
	if len(values) == 0 {
		return 0
	}
	index := int(math.Ceil(percentile*float64(len(values)))) - 1
	if index < 0 {
		index = 0
	}
	if index >= len(values) {
		index = len(values) - 1
	}
	return values[index]
}

func representativePlacesHTTPInt64Percentile(samples []representativePlacesHTTPSample, value func(representativePlacesHTTPSample) int64, percentile float64) int64 {
	values := make([]int64, 0, len(samples))
	for _, sample := range samples {
		values = append(values, value(sample))
	}
	sort.Slice(values, func(left, right int) bool { return values[left] < values[right] })
	if len(values) == 0 {
		return 0
	}
	index := int(math.Ceil(percentile*float64(len(values)))) - 1
	if index < 0 {
		index = 0
	}
	if index >= len(values) {
		index = len(values) - 1
	}
	return values[index]
}

func minInt(left, right int) int {
	if left < right {
		return left
	}
	return right
}

func TestRepresentativePlacesHTTPConfigClosedByDefault(t *testing.T) {
	if _, err := representativePlacesHTTPConfigFromEnv(func(string) string { return "" }); !errors.Is(err, errRepresentativePlacesHTTPNotOptedIn) {
		t.Fatalf("closed HTTP config error = %v", err)
	}
}

func TestRepresentativePlacesHTTPConfigRejectsExternalOriginAndAuthorityDuplicates(t *testing.T) {
	environment := representativePlacesHTTPTestEnv()
	environment.values[representativePlacesHTTPOriginEnv] = "https://127.0.0.1:8088"
	if _, err := representativePlacesHTTPConfigFromEnv(environment.lookup); !errors.Is(err, errRepresentativePlacesHTTPConfig) {
		t.Fatalf("HTTPS origin error = %v", err)
	}
	environment = representativePlacesHTTPTestEnv()
	environment.values[representativePlacesHTTPAuthoritiesEnv] = strings.Replace(environment.values[representativePlacesHTTPAuthoritiesEnv], representativePlacesHTTPTestSecret(2), representativePlacesHTTPTestSecret(1), 1)
	if _, err := representativePlacesHTTPConfigFromEnv(environment.lookup); !errors.Is(err, errRepresentativePlacesHTTPAuthority) {
		t.Fatalf("duplicate authority secret error = %v", err)
	}
	environment = representativePlacesHTTPTestEnv()
	var manifest representativePlacesHTTPAuthorityManifest
	if err := json.Unmarshal([]byte(environment.values[representativePlacesHTTPAuthoritiesEnv]), &manifest); err != nil {
		t.Fatal(err)
	}
	manifest.Authorities[1].UserID = "99999999-9999-4999-8999-999999999999"
	document, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	environment.values[representativePlacesHTTPAuthoritiesEnv] = string(document)
	if _, err := representativePlacesHTTPConfigFromEnv(environment.lookup); !errors.Is(err, errRepresentativePlacesHTTPAuthority) {
		t.Fatalf("mixed-user authority error = %v", err)
	}
}

func TestRepresentativePlacesHTTPOriginAndBodyBoundaries(t *testing.T) {
	for _, test := range []struct {
		raw string
		ok  bool
	}{
		{"http://127.0.0.1:8088", true},
		{"http://[::1]:8088", true},
		{"http://localhost:8088/", false},
		{"http://192.0.2.1:8088", false},
		{"http://127.0.0.1", false},
		{"https://127.0.0.1:8088", false},
		{"http://127.0.0.1:8088/gallery", false},
	} {
		if _, ok := representativePlacesHTTPOrigin(test.raw); ok != test.ok {
			t.Fatalf("origin %q accepted=%v want=%v", test.raw, ok, test.ok)
		}
	}
	if _, err := readRepresentativePlacesHTTPBody(strings.NewReader(strings.Repeat("x", representativePlacesHTTPCreateBody+1)), representativePlacesHTTPCreateBody); !errors.Is(err, errRepresentativePlacesHTTPBody) {
		t.Fatalf("oversized body error = %v", err)
	}
}

func TestRepresentativePlacesHTTPRedirectsAreNotFollowed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/next" {
			t.Error("redirect was followed")
			return
		}
		http.Redirect(writer, request, "/next", http.StatusFound)
	}))
	defer server.Close()
	runner, err := newRepresentativePlacesHTTPRunner(server.URL, representativePlacesHTTPTestAuthorities()[:representativePlacesHTTPAuthorityMin])
	if err != nil {
		t.Fatal(err)
	}
	defer runner.close()
	sample, _, err := runner.request(context.Background(), representativePlacesHTTPTestAuthorities()[0], http.MethodGet, "/", nil, nil, representativePlacesHTTPCreateBody)
	if err != nil || sample.Status != http.StatusFound {
		t.Fatalf("redirect sample status=%d err=%v", sample.Status, err)
	}
}

func TestRepresentativePlacesHTTPViewportDecoderAggregatesBeforeSelecting(t *testing.T) {
	payload := []byte(`{"features":[` +
		`{"id":"photo:11111111-1111-4111-8111-111111111111:1","properties":{"kind":"photo","count":1}},` +
		`{"id":"cluster:0123456789abcdef0123456789abcdef","properties":{"kind":"cluster","count":6}},` +
		`{"id":"photo:22222222-2222-4222-8222-222222222222:2","properties":{"kind":"photo","count":1}}` +
		`],"truncated":true}`)
	selection, facts, err := decodeRepresentativePlacesHTTPViewport(payload)
	if err != nil {
		t.Fatal(err)
	}
	if selection.Kind != "cluster" || selection.FeatureID != "cluster:0123456789abcdef0123456789abcdef" || facts.Count != 3 || facts.ReleasedCount != 8 || !facts.Truncated {
		t.Fatalf("decoded aggregate = selection=%+v facts=%+v", selection, facts)
	}
}

func TestRepresentativePlacesHTTPLogsAndErrorsContainAggregatesOnly(t *testing.T) {
	secret := representativePlacesHTTPTestSecret(9)
	stats := representativePlacesHTTPStats{Operation: "viewport", CountLabel: "feature_count", Samples: []representativePlacesHTTPSample{{Status: http.StatusOK, ResponseBytes: 32, Duration: time.Millisecond, Count: 2, ReleasedCount: 7, HasCount: true, HasTruncated: true}}}
	log := formatRepresentativePlacesHTTPLog("world", stats)
	for _, forbidden := range []string{secret, "asset_id", "revision_id", "library_id", "session", "map_filter", "coordinates", "bbox", "SELECT", "filename"} {
		if strings.Contains(log, forbidden) {
			t.Fatalf("aggregate log contains forbidden %q: %s", forbidden, log)
		}
	}
	if !strings.Contains(log, "condition=warm-after-8") || !strings.Contains(log, "duration_p95_ms=") || !strings.Contains(log, "released_count_p95=7") || !strings.Contains(log, "excludes cold/process") {
		t.Fatalf("aggregate log omitted required facts: %s", log)
	}
	if !strings.Contains(errRepresentativePlacesHTTPResponse.Error(), "unavailable") || strings.Contains(errRepresentativePlacesHTTPResponse.Error(), secret) {
		t.Fatalf("generic error was not redacted: %v", errRepresentativePlacesHTTPResponse)
	}
}

type representativePlacesHTTPTestEnvironment struct {
	values map[string]string
}

func (environment representativePlacesHTTPTestEnvironment) lookup(name string) string {
	return environment.values[name]
}

func representativePlacesHTTPTestEnv() representativePlacesHTTPTestEnvironment {
	manifest, err := json.Marshal(representativePlacesHTTPAuthorityManifest{Authorities: representativePlacesHTTPTestAuthorities()})
	if err != nil {
		panic(err)
	}
	return representativePlacesHTTPTestEnvironment{values: map[string]string{
		representativePlacesHTTPOptInEnv:       "1",
		representativePlacesHTTPOriginEnv:      "http://127.0.0.1:8088",
		representativePlacesHTTPCaseEnv:        "world",
		representativePlacesScaleDatabaseEnv:   "postgres://representative@representative-db.invalid:5432/carlina_representative",
		representativePlacesScaleCasesEnv:      representativePlacesScaleTestEnv().lookup(representativePlacesScaleCasesEnv),
		representativePlacesHTTPAuthoritiesEnv: string(manifest),
	}}
}

func representativePlacesHTTPTestAuthorities() []representativePlacesHTTPAuthority {
	const userID = "11111111-1111-4111-8111-111111111111"
	const libraryID = "33333333-3333-4333-8333-333333333333"
	authorities := make([]representativePlacesHTTPAuthority, representativePlacesHTTPAuthorityMin)
	for index := range authorities {
		authorities[index] = representativePlacesHTTPAuthority{
			UserID:         userID,
			SessionID:      fmt.Sprintf("22222222-2222-4222-8222-22222222222%d", index+1),
			LibraryID:      libraryID,
			SessionCookie:  representativePlacesHTTPTestSecret(byte(index + 1)),
			CSRFToken:      representativePlacesHTTPTestSecret(byte(index + 11)),
			MapFilterToken: representativePlacesHTTPTestSecret(byte(index + 21)),
		}
	}
	return authorities
}

func representativePlacesHTTPTestSecret(seed byte) string {
	return base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{seed}, 32))
}
