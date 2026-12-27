package setupapply

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

const (
	candidateReadinessHealthPath  = "/api/v1/health/ready"
	candidateReadinessVersionPath = "/api/v1/version"

	maximumCandidateReadinessResponseBytes int64 = 64 << 10
	// candidateReadinessOverallTimeout bounds the lower freshness edge: checked_at
	// cannot predate probe start by more than one complete probe window. The
	// upper edge is measured at health-body receipt, with a tiny future allowance
	// for same-host scheduler granularity.
	candidateReadinessOverallTimeout = 10 * time.Second
	candidateReadinessRequestTimeout = 3 * time.Second
	candidateReadinessConnectTimeout = 2 * time.Second
	candidateReadinessRetryInterval  = 200 * time.Millisecond
	candidateReadinessFutureSkew     = time.Second
)

var candidateReadinessRevisionPattern = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// CandidateReadinessStatus is the closed outcome of a complete fixed
// candidate probe. It is intentionally not a release-state transition.
type CandidateReadinessStatus string

const (
	CandidateReadinessStatusReady CandidateReadinessStatus = "ready"
)

// CandidateReadinessResult contains no endpoint, response, revision, or host
// detail. A later lifecycle coordinator alone decides what to do with a ready
// observation.
type CandidateReadinessResult struct {
	Status CandidateReadinessStatus
}

type candidateReadinessHTTPClient interface {
	Do(*http.Request) (*http.Response, error)
}

type candidateReadinessConfig struct {
	client          candidateReadinessHTTPClient
	now             func() time.Time
	overallTimeout  time.Duration
	requestTimeout  time.Duration
	retryInterval   time.Duration
	futureSkew      time.Duration
	maximumResponse int64
}

// ObserveCandidateReadiness observes only the fixed loopback health and
// version endpoints derived from sealed installation authority. It neither
// starts a service nor writes release state; ready/accept coordination remains
// a later explicit lifecycle operation.
func ObserveCandidateReadiness(ctx context.Context, plan InitialPlan, expectedRevision string) (CandidateReadinessResult, error) {
	return observeCandidateReadiness(ctx, plan, expectedRevision, productionCandidateReadinessConfig())
}

// ObserveInstalledReadiness observes the same fixed loopback health/version
// contract for one sealed installed authority and its selected release
// revision. Unlike initial-candidate readiness, it does not require the live
// release-state or local-root generations to be zero. It reconstructs and
// compares the only supported initial-layout document solely to retain the
// existing readiness plan validation; it neither loads state nor mutates it.
func ObserveInstalledReadiness(ctx context.Context, document setup.InstallationDocument, expectedRevision string) (CandidateReadinessResult, error) {
	return observeInstalledReadiness(ctx, document, expectedRevision, productionCandidateReadinessConfig())
}

func observeInstalledReadiness(ctx context.Context, document setup.InstallationDocument, expectedRevision string, config candidateReadinessConfig) (CandidateReadinessResult, error) {
	plan, err := installedReadinessPlan(document)
	if err != nil {
		return CandidateReadinessResult{}, ErrInvalidInput
	}
	return observeCandidateReadiness(ctx, plan, expectedRevision, config)
}

func installedReadinessPlan(document setup.InstallationDocument) (InitialPlan, error) {
	actual, err := setup.MarshalInstallationDocument(document)
	if err != nil {
		return InitialPlan{}, ErrInvalidInput
	}
	plan, err := BuildInitialPlan(InitialOptions{
		Profile:                 document.Profile,
		DataRoot:                document.DataRoot,
		PublicOrigin:            document.PublicOrigin,
		ListenOrigin:            document.ListenOrigin,
		AllowedNextcloudOrigins: append([]string(nil), document.AllowedNextcloudOrigins...),
		ReleaseTrustKeyID:       document.ReleaseTrustKeyID,
		ActiveKeyID:             document.ActiveKeyID,
		MapProfile:              document.MapProfile,
		MapOpenVector:           document.MapOpenVector,
	})
	if err != nil {
		return InitialPlan{}, ErrInvalidInput
	}
	expected, err := setup.MarshalInstallationDocument(plan.Authority.Installation)
	if err != nil || !bytes.Equal(actual, expected) {
		return InitialPlan{}, ErrInvalidInput
	}
	return plan, nil
}

func productionCandidateReadinessConfig() candidateReadinessConfig {
	return candidateReadinessConfig{
		client:          newCandidateReadinessHTTPClient(candidateReadinessRequestTimeout),
		now:             time.Now,
		overallTimeout:  candidateReadinessOverallTimeout,
		requestTimeout:  candidateReadinessRequestTimeout,
		retryInterval:   candidateReadinessRetryInterval,
		futureSkew:      candidateReadinessFutureSkew,
		maximumResponse: maximumCandidateReadinessResponseBytes,
	}
}

func newCandidateReadinessHTTPClient(requestTimeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: min(requestTimeout, candidateReadinessConnectTimeout), KeepAlive: 30 * time.Second}
	return &http.Client{
		Timeout: requestTimeout,
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           dialer.DialContext,
			DisableCompression:    true,
			ForceAttemptHTTP2:     false,
			MaxIdleConns:          2,
			MaxIdleConnsPerHost:   1,
			IdleConnTimeout:       30 * time.Second,
			ResponseHeaderTimeout: requestTimeout,
		},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func observeCandidateReadiness(ctx context.Context, plan InitialPlan, expectedRevision string, config candidateReadinessConfig) (CandidateReadinessResult, error) {
	if err := validateCandidateReadinessInvocation(ctx, plan, expectedRevision, config); err != nil {
		return CandidateReadinessResult{}, err
	}
	healthEndpoint, versionEndpoint, ok := candidateReadinessEndpoints(plan.Authority.Installation.ListenOrigin)
	if !ok {
		return CandidateReadinessResult{}, ErrInvalidInput
	}
	start, startOK := candidateReadinessClockNow(config.now)
	if !startOK {
		return CandidateReadinessResult{}, ErrUnavailable
	}
	probeContext, cancel := context.WithTimeout(ctx, config.overallTimeout)
	defer cancel()
	for {
		retryable, err := observeCandidateReadinessAttempt(probeContext, healthEndpoint, versionEndpoint, start, expectedRevision, config)
		if err == nil {
			return CandidateReadinessResult{Status: CandidateReadinessStatusReady}, nil
		}
		if !retryable || probeContext.Err() != nil {
			return CandidateReadinessResult{}, err
		}
		if !candidateReadinessWaitRetry(probeContext, config.retryInterval) {
			return CandidateReadinessResult{}, ErrUnavailable
		}
	}
}

// observeCandidateReadinessAttempt makes one complete health/version probe.
// Only startup-shaped failures are retryable: an unavailable loopback service,
// a request interrupted while it starts, a 503 readiness response, or a
// syntactically valid health response that says it is not ready. Malformed or
// mismatched responses stay terminal so setup never accepts a different
// release by persistence.
func observeCandidateReadinessAttempt(ctx context.Context, healthEndpoint, versionEndpoint string, start time.Time, expectedRevision string, config candidateReadinessConfig) (bool, error) {
	healthBody, retryable, err := candidateReadinessGET(ctx, healthEndpoint, config)
	if err != nil {
		return retryable, err
	}
	observedAt, observedOK := candidateReadinessClockNow(config.now)
	if !observedOK || observedAt.Before(start) {
		return false, ErrUnavailable
	}
	if err := validateCandidateReadinessHealth(healthBody, start, observedAt, config); err != nil {
		return errors.Is(err, ErrUnavailable), err
	}
	versionBody, retryable, err := candidateReadinessGET(ctx, versionEndpoint, config)
	if err != nil {
		return retryable, err
	}
	if err := validateCandidateReadinessVersion(versionBody, expectedRevision); err != nil {
		return false, err
	}
	return false, nil
}

func candidateReadinessWaitRetry(ctx context.Context, interval time.Duration) bool {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// candidateReadinessClockNow normalizes the private clock seam to one
// canonical UTC value. A zero value cannot safely bound an observation.
func candidateReadinessClockNow(now func() time.Time) (time.Time, bool) {
	if now == nil {
		return time.Time{}, false
	}
	value := now().UTC()
	if value.IsZero() || value.Location() != time.UTC || value.Format(time.RFC3339Nano) != value.UTC().Format(time.RFC3339Nano) {
		return time.Time{}, false
	}
	return value, true
}

func validateCandidateReadinessInvocation(ctx context.Context, plan InitialPlan, expectedRevision string, config candidateReadinessConfig) error {
	if err := validateRuntimePlan(plan); err != nil {
		return ErrInvalidInput
	}
	if !candidateReadinessRevisionPattern.MatchString(expectedRevision) {
		return ErrInvalidInput
	}
	if ctx == nil || ctx.Err() != nil || config.client == nil || config.now == nil || config.overallTimeout <= 0 || config.requestTimeout <= 0 ||
		config.requestTimeout > config.overallTimeout || config.retryInterval <= 0 || config.retryInterval > config.overallTimeout || config.futureSkew < 0 || config.maximumResponse < 1 {
		return ErrUnavailable
	}
	return nil
}

func candidateReadinessEndpoints(origin string) (string, string, bool) {
	parsed, err := url.Parse(origin)
	if err != nil || parsed.String() != origin || parsed.Scheme != "http" || parsed.User != nil || parsed.RawQuery != "" ||
		parsed.Fragment != "" || parsed.Path != "" || parsed.RawPath != "" || parsed.Host == "" {
		return "", "", false
	}
	host, portText := parsed.Hostname(), parsed.Port()
	if host == "" || portText == "" || (host != "127.0.0.1" && host != "::1") || strings.Contains(host, "%") {
		return "", "", false
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 || port == 80 || strconv.Itoa(port) != portText || parsed.Host != net.JoinHostPort(host, portText) {
		return "", "", false
	}
	base := url.URL{Scheme: "http", Host: net.JoinHostPort(host, portText)}
	health := base
	health.Path = candidateReadinessHealthPath
	version := base
	version.Path = candidateReadinessVersionPath
	return health.String(), version.String(), true
}

func candidateReadinessGET(ctx context.Context, endpoint string, config candidateReadinessConfig) ([]byte, bool, error) {
	requestContext, cancel := context.WithTimeout(ctx, config.requestTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestContext, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, ErrUnavailable
	}
	request.Header.Set("Accept", "application/json")
	response, err := config.client.Do(request)
	if err != nil || response == nil || response.Body == nil {
		return nil, true, ErrUnavailable
	}
	defer response.Body.Close() //nolint:errcheck
	if response.StatusCode == http.StatusServiceUnavailable {
		return nil, true, ErrUnavailable
	}
	if response.StatusCode != http.StatusOK {
		return nil, false, ErrUnavailable
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, config.maximumResponse+1))
	if err != nil {
		return nil, true, ErrUnavailable
	}
	if int64(len(body)) > config.maximumResponse {
		return nil, false, ErrConflict
	}
	return body, false, nil
}

func validateCandidateReadinessHealth(body []byte, start, observedAt time.Time, config candidateReadinessConfig) error {
	fields, ok := candidateReadinessJSONObject(body)
	if !ok || !candidateReadinessExactFields(fields, "status", "checked_at", "checks") {
		return ErrConflict
	}
	var status, checkedAtText string
	if json.Unmarshal(fields["status"], &status) != nil || json.Unmarshal(fields["checked_at"], &checkedAtText) != nil {
		return ErrConflict
	}
	if status != "ready" {
		return ErrUnavailable
	}
	if !candidateReadinessTimestampSane(checkedAtText, start, observedAt, config) {
		return ErrConflict
	}
	checks, ok := candidateReadinessJSONArray(fields["checks"])
	if !ok || len(checks) != 2 {
		return ErrConflict
	}
	foundDerivative, foundDatabase := false, false
	for _, raw := range checks {
		check, valid := decodeCandidateReadinessCheck(raw)
		if !valid || check.status != "ok" || check.message != "" {
			return ErrConflict
		}
		switch check.name {
		case "derivative_store":
			if foundDerivative {
				return ErrConflict
			}
			foundDerivative = true
		case "database":
			if foundDatabase {
				return ErrConflict
			}
			foundDatabase = true
		default:
			return ErrConflict
		}
	}
	if !foundDerivative || !foundDatabase {
		return ErrConflict
	}
	return nil
}

func candidateReadinessTimestampSane(value string, start, observedAt time.Time, config candidateReadinessConfig) bool {
	if !strings.HasSuffix(value, "Z") {
		return false
	}
	checkedAt, err := time.Parse(time.RFC3339Nano, value)
	if err != nil || checkedAt.IsZero() || checkedAt.Location() != time.UTC || checkedAt.Format(time.RFC3339Nano) != value {
		return false
	}
	return !checkedAt.Before(start.Add(-config.overallTimeout)) && !checkedAt.After(observedAt.Add(config.futureSkew))
}

type candidateReadinessCheck struct {
	name    string
	status  string
	message string
}

func decodeCandidateReadinessCheck(raw json.RawMessage) (candidateReadinessCheck, bool) {
	fields, ok := candidateReadinessJSONObject(raw)
	if !ok || (!candidateReadinessExactFields(fields, "name", "status") && !candidateReadinessExactFields(fields, "name", "status", "message")) {
		return candidateReadinessCheck{}, false
	}
	result := candidateReadinessCheck{}
	if json.Unmarshal(fields["name"], &result.name) != nil || json.Unmarshal(fields["status"], &result.status) != nil {
		return candidateReadinessCheck{}, false
	}
	if rawMessage, exists := fields["message"]; exists && json.Unmarshal(rawMessage, &result.message) != nil {
		return candidateReadinessCheck{}, false
	}
	return result, true
}

func validateCandidateReadinessVersion(body []byte, expectedRevision string) error {
	fields, ok := candidateReadinessJSONObject(body)
	if !ok || !candidateReadinessExactFields(fields, "name", "version", "commit", "build_time") {
		return ErrConflict
	}
	var name, version, commit, buildTime string
	if json.Unmarshal(fields["name"], &name) != nil || json.Unmarshal(fields["version"], &version) != nil ||
		json.Unmarshal(fields["commit"], &commit) != nil || json.Unmarshal(fields["build_time"], &buildTime) != nil {
		return ErrConflict
	}
	if name != "carlina-gallery" || strings.TrimSpace(version) == "" || strings.TrimSpace(buildTime) == "" || commit != expectedRevision {
		return ErrConflict
	}
	return nil
}

func candidateReadinessJSONObject(data []byte) (map[string]json.RawMessage, bool) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		token, tokenErr := decoder.Token()
		name, validName := token.(string)
		if tokenErr != nil || !validName || name == "" {
			return nil, false
		}
		if _, duplicate := fields[name]; duplicate {
			return nil, false
		}
		var value json.RawMessage
		if decoder.Decode(&value) != nil || len(value) == 0 {
			return nil, false
		}
		fields[name] = value
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') {
		return nil, false
	}
	var trailing any
	return fields, decoder.Decode(&trailing) == io.EOF
}

func candidateReadinessJSONArray(data []byte) ([]json.RawMessage, bool) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('[') {
		return nil, false
	}
	values := make([]json.RawMessage, 0, 2)
	for decoder.More() {
		var value json.RawMessage
		if decoder.Decode(&value) != nil || len(value) == 0 {
			return nil, false
		}
		values = append(values, value)
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim(']') {
		return nil, false
	}
	var trailing any
	return values, decoder.Decode(&trailing) == io.EOF
}

func candidateReadinessExactFields(fields map[string]json.RawMessage, expected ...string) bool {
	if len(fields) != len(expected) {
		return false
	}
	for _, name := range expected {
		if _, exists := fields[name]; !exists {
			return false
		}
	}
	return true
}
