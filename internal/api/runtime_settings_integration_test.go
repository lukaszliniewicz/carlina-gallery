//go:build integration

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimeconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// TestRuntimeSettingsHTTPAgainstPostgreSQL covers the complete browser path:
// cookie session + CSRF/origin checks, typed stage, loopback-only validation,
// and generation-fenced activation. Fixture identities and provider model IDs
// are unique, so audit/count assertions remain usable on a shared disposable
// integration database.
func TestRuntimeSettingsHTTPAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 10, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	passwordHasher, err := identity.NewArgon2idHasher(identity.Argon2Parameters{
		Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := identity.NewCredentialCipher("api-runtime-integration-key", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	credentialKeyService, err := credentialkeys.NewService(pool, jobRepository, keyring)
	if err != nil {
		t.Fatal(err)
	}
	if err := credentialKeyService.Synchronize(ctx); err != nil {
		t.Fatal(err)
	}
	credentialKeyStatus, err := credentialKeyService.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !credentialKeyStatus.Initialized || !credentialKeyStatus.ConfiguredAuthorityMatches ||
		!credentialKeyStatus.AttestationReady || credentialKeyStatus.Generation != 1 {
		t.Fatalf("credential key authority status = %+v", credentialKeyStatus)
	}
	identityRepository, err := identity.NewWithOptions(pool, passwordHasher, identity.SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: 2 * time.Minute,
		PasswordConcurrency: 2, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}, identity.RepositoryOptions{CredentialKeyring: keyring})
	if err != nil {
		t.Fatal(err)
	}
	settingsRepository, err := settings.NewRepository(pool, keyring)
	if err != nil {
		t.Fatal(err)
	}
	searchRepository, err := search.NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	runtimeService, err := runtimeconfig.NewService(settingsRepository, searchRepository, "api.runtime.integration.v1")
	if err != nil {
		t.Fatal(err)
	}

	adminUsername, adminPassword := apiRuntimeHTTPUser(t, ctx, pool, passwordHasher, suffix, "admin")
	ordinaryUsername, ordinaryPassword := apiRuntimeHTTPUser(t, ctx, pool, passwordHasher, suffix, "user")
	defer clear(adminPassword)
	defer clear(ordinaryPassword)
	adminIssued, err := identityRepository.AuthenticateLocal(ctx, adminUsername, adminPassword, "runtime-settings-http", "api-runtime-login-admin-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	ordinaryIssued, err := identityRepository.AuthenticateLocal(ctx, ordinaryUsername, ordinaryPassword, "runtime-settings-http", "api-runtime-login-user-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	handler := New(Dependencies{
		Config:   config.Config{Environment: "test", WebDirectory: t.TempDir(), PublicURL: "https://gallery.example.test"},
		Identity: identityRepository, RuntimeSettings: runtimeService,
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	initialCredential := "api-runtime-initial-credential-must-not-escape"
	initialResponse := apiRuntimeHTTPCall(t, handler, adminIssued, true, http.MethodPost,
		"/api/v1/admin/settings/runtime/initial", []byte(`{"preset":"siglip2_cpu","credential":"`+initialCredential+`"}`), "")
	if initialResponse.Code != http.StatusCreated || initialResponse.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("initial browser stage = %d, cache=%q body=%s", initialResponse.Code, initialResponse.Header().Get("Cache-Control"), initialResponse.Body.String())
	}
	initial := apiRuntimeDecode[runtimeconfig.BrowserRevision](t, initialResponse)
	if initial.RevisionID == "" || initial.SupersedesID != "" || len(initial.Providers) != 1 ||
		initial.Providers[0].Key != "openclip-siglip2-local" || initial.Providers[0].CredentialState != "set" ||
		len(initial.Providers[0].Spaces) != 1 || initial.Providers[0].Spaces[0].Dimension != 768 || initial.Validation.Status != "unvalidated" {
		t.Fatalf("initial browser stage projection = %+v", initial)
	}
	if strings.Contains(initialResponse.Body.String(), initialCredential) || strings.Contains(logs.String(), initialCredential) {
		t.Fatal("initial runtime credential escaped through HTTP or logs")
	}

	oldBearer := []byte(strings.Repeat("a", 32))
	newBearer := []byte(strings.Repeat("b", 32))
	defer clear(oldBearer)
	defer clear(newBearer)
	modelID := "api-runtime-model-" + suffix
	oldProvider := apiRuntimeLoopbackProvider(t, modelID, oldBearer)
	newProvider := apiRuntimeLoopbackProvider(t, modelID, newBearer)

	directory := t.TempDir()
	credentialPath := filepath.Join(directory, "api-runtime-credential")
	if err := os.WriteFile(credentialPath, oldBearer, 0o600); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(directory, "api-runtime-manifest.json")
	providerKey := "api-runtime-" + suffix
	manifest := providers.Manifest{
		Version: 1, Generation: 1,
		Providers: []providers.ProviderConfig{{
			Key: providerKey, Kind: search.ProviderOpenCLIP, DisplayName: "HTTP integration provider",
			Endpoint: oldProvider.server.URL, APIKeyFile: credentialPath, RequestTimeout: "5s", MaxImageBytes: 1 << 20,
			Spaces: []providers.SpaceConfig{{
				Key: "image", Version: 1, DisplayName: "HTTP integration image", ModelID: modelID, ModelRevision: "integration-v1",
				Dimension: 128, NativeDimension: 128, AdapterContract: "integration-v1",
				Preprocessing:  json.RawMessage(`{"private_preprocessing_marker":"never-expose","resize":224}`),
				InputRecipeKey: "catalogue", InputFormatKey: "jpeg",
			}},
		}},
	}
	encodedManifest, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, encodedManifest, 0o600); err != nil {
		t.Fatal(err)
	}
	imported, err := runtimeService.ImportLegacy(ctx, adminIssued.Session.User.ID, manifestPath, "api-runtime-import-"+suffix)
	if err != nil {
		t.Fatal(err)
	}

	statusResponse := apiRuntimeHTTPCall(t, handler, adminIssued, false, http.MethodGet, "/api/v1/admin/settings/runtime", nil, "")
	if statusResponse.Code != http.StatusOK || statusResponse.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("initial status = %d, cache=%q", statusResponse.Code, statusResponse.Header().Get("Cache-Control"))
	}
	initialStatus := apiRuntimeDecode[runtimeconfig.BrowserStatus](t, statusResponse)
	if initialStatus.LatestRevisionID != imported.RevisionID || initialStatus.ActivationGeneration < 0 {
		t.Fatalf("initial status does not select imported revision")
	}
	apiRuntimeAssertNoPrivateHTTPFacts(t, statusResponse.Body.String(), logs.String(), oldBearer, newBearer, credentialPath)

	ordinaryResponse := apiRuntimeHTTPCall(t, handler, ordinaryIssued, false, http.MethodGet, "/api/v1/admin/settings/runtime", nil, "")
	if ordinaryResponse.Code != http.StatusForbidden || ordinaryResponse.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("ordinary status = %d, cache=%q", ordinaryResponse.Code, ordinaryResponse.Header().Get("Cache-Control"))
	}
	apiRuntimeAssertNoPrivateHTTPFacts(t, ordinaryResponse.Body.String(), logs.String(), oldBearer, newBearer, credentialPath)

	baseResponse := apiRuntimeHTTPCall(t, handler, adminIssued, false, http.MethodGet,
		"/api/v1/admin/settings/runtime/revisions/"+imported.RevisionID, nil, "")
	if baseResponse.Code != http.StatusOK || baseResponse.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("base revision = %d, cache=%q", baseResponse.Code, baseResponse.Header().Get("Cache-Control"))
	}
	base := apiRuntimeDecode[runtimeconfig.BrowserRevision](t, baseResponse)
	if base.RevisionID != imported.RevisionID || len(base.Providers) != 1 || base.Providers[0].CredentialState != "set" {
		t.Fatalf("base revision did not expose the expected safe profile")
	}
	apiRuntimeAssertNoPrivateHTTPFacts(t, baseResponse.Body.String(), logs.String(), oldBearer, newBearer, credentialPath)
	baselineRevisions := apiRuntimeRevisionCount(t, ctx, pool, adminIssued.Session.User.ID)

	for _, test := range []struct {
		name   string
		issued identity.IssuedSession
		csrf   bool
		origin string
	}{
		{name: "missing csrf", issued: adminIssued},
		{name: "wrong csrf", issued: adminIssued, csrf: true},
		{name: "wrong origin", issued: adminIssued, csrf: true, origin: "https://attacker.example.test"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			body := apiRuntimeStageJSON(t, initialStatus.ActivationGeneration, base, "rejected mutation", oldProvider.server.URL,
				runtimeconfig.BrowserCredentialUnchanged, nil)
			defer clear(body)
			request := apiRuntimeHTTPRequest(t, test.issued, test.csrf, http.MethodPost,
				"/api/v1/admin/settings/runtime/revisions", body, test.origin)
			if test.name == "wrong csrf" {
				// Replace the otherwise valid token to exercise database-bound CSRF
				// rejection before the runtime service can begin a transaction.
				request.Header.Set("X-CSRF-Token", strings.Repeat("z", len(test.issued.CSRFToken)))
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusForbidden || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("rejected mutation = %d, cache=%q", response.Code, response.Header().Get("Cache-Control"))
			}
			if got := apiRuntimeRevisionCount(t, ctx, pool, adminIssued.Session.User.ID); got != baselineRevisions ||
				oldProvider.calls.Load() != 0 || newProvider.calls.Load() != 0 {
				t.Fatal("rejected browser mutation changed persistent or provider state")
			}
			apiRuntimeAssertNoPrivateHTTPFacts(t, response.Body.String(), logs.String(), oldBearer, newBearer, credentialPath)
		})
	}

	// Existing bearer material must never be relayed to a changed endpoint.
	unchangedEndpointBody := apiRuntimeStageJSON(t, initialStatus.ActivationGeneration, base, "blocked endpoint change", newProvider.server.URL,
		runtimeconfig.BrowserCredentialUnchanged, nil)
	defer clear(unchangedEndpointBody)
	unchangedEndpoint := apiRuntimeHTTPCall(t, handler, adminIssued, true, http.MethodPost,
		"/api/v1/admin/settings/runtime/revisions", unchangedEndpointBody, "")
	if unchangedEndpoint.Code != http.StatusConflict || unchangedEndpoint.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unchanged credential endpoint change = %d", unchangedEndpoint.Code)
	}
	if got := apiRuntimeRevisionCount(t, ctx, pool, adminIssued.Session.User.ID); got != baselineRevisions ||
		oldProvider.calls.Load() != 0 || newProvider.calls.Load() != 0 {
		t.Fatal("blocked endpoint change created a revision or contacted a provider")
	}
	apiRuntimeAssertNoPrivateHTTPFacts(t, unchangedEndpoint.Body.String(), logs.String(), oldBearer, newBearer, credentialPath)

	rotatedStageBody := apiRuntimeStageJSON(t, initialStatus.ActivationGeneration, base, "rotated endpoint", newProvider.server.URL,
		runtimeconfig.BrowserCredentialRotate, newBearer)
	defer clear(rotatedStageBody)
	stagedResponse := apiRuntimeHTTPCall(t, handler, adminIssued, true, http.MethodPost,
		"/api/v1/admin/settings/runtime/revisions", rotatedStageBody, "")
	if stagedResponse.Code != http.StatusCreated || stagedResponse.Header().Get("Cache-Control") != "no-store" ||
		stagedResponse.Header().Get("X-Request-ID") == "" {
		t.Fatalf("rotated stage = %d", stagedResponse.Code)
	}
	stagedRequestID := stagedResponse.Header().Get("X-Request-ID")
	staged := apiRuntimeDecode[runtimeconfig.BrowserRevision](t, stagedResponse)
	if staged.RevisionID == imported.RevisionID || len(staged.Providers) != 1 || staged.Providers[0].Endpoint != newProvider.server.URL ||
		staged.Providers[0].CredentialState != "set" {
		t.Fatal("rotated stage did not return the expected safe canonical projection")
	}
	if got := apiRuntimeRevisionCount(t, ctx, pool, adminIssued.Session.User.ID); got != baselineRevisions+1 ||
		oldProvider.calls.Load() != 0 || newProvider.calls.Load() != 0 {
		t.Fatal("stage persistence/provider boundary is incorrect")
	}
	apiRuntimeAssertNoPrivateHTTPFacts(t, stagedResponse.Body.String(), logs.String(), oldBearer, newBearer, credentialPath)

	staleStageBody := apiRuntimeStageJSON(t, initialStatus.ActivationGeneration, base, "stale stage", oldProvider.server.URL,
		runtimeconfig.BrowserCredentialUnchanged, nil)
	defer clear(staleStageBody)
	staleStage := apiRuntimeHTTPCall(t, handler, adminIssued, true, http.MethodPost,
		"/api/v1/admin/settings/runtime/revisions", staleStageBody, "")
	if staleStage.Code != http.StatusConflict || apiRuntimeRevisionCount(t, ctx, pool, adminIssued.Session.User.ID) != baselineRevisions+1 {
		t.Fatal("stale stage did not conflict without creating a revision")
	}
	apiRuntimeAssertNoPrivateHTTPFacts(t, staleStage.Body.String(), logs.String(), oldBearer, newBearer, credentialPath)

	validateResponse := apiRuntimeHTTPCall(t, handler, adminIssued, true, http.MethodPost,
		"/api/v1/admin/settings/runtime/revisions/"+staged.RevisionID+"/validate", nil, "")
	if validateResponse.Code != http.StatusOK || validateResponse.Header().Get("Cache-Control") != "no-store" ||
		validateResponse.Header().Get("X-Request-ID") == "" {
		t.Fatalf("validate = %d", validateResponse.Code)
	}
	validationRequestID := validateResponse.Header().Get("X-Request-ID")
	validation := apiRuntimeDecode[runtimeconfig.BrowserValidationResult](t, validateResponse)
	if validation.RevisionID != staged.RevisionID || validation.ValidationID < 1 || validation.Status != "ok" {
		t.Fatal("validation did not bind the staged revision")
	}
	if oldProvider.calls.Load() != 0 || newProvider.calls.Load() < 1 || newProvider.wrongAuthorization.Load() != 0 {
		t.Fatal("validation did not restrict the rotated bearer to the new endpoint")
	}
	apiRuntimeAssertNoPrivateHTTPFacts(t, validateResponse.Body.String(), logs.String(), oldBearer, newBearer, credentialPath)

	activationCount := apiRuntimeActivationCount(t, ctx, pool, adminIssued.Session.User.ID)
	wrongValidationBody, err := json.Marshal(runtimeActivateRequest{
		ExpectedActivationGeneration: initialStatus.ActivationGeneration, RevisionID: staged.RevisionID,
		ValidationID: validation.ValidationID + 1, Reason: "wrong validation binding",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer clear(wrongValidationBody)
	wrongValidation := apiRuntimeHTTPCall(t, handler, adminIssued, true, http.MethodPost,
		"/api/v1/admin/settings/runtime/activate", wrongValidationBody, "")
	if wrongValidation.Code != http.StatusConflict ||
		apiRuntimeActivationCount(t, ctx, pool, adminIssued.Session.User.ID) != activationCount {
		t.Fatal("activation accepted a validation that was not bound to the staged revision")
	}
	apiRuntimeAssertNoPrivateHTTPFacts(t, wrongValidation.Body.String(), logs.String(), oldBearer, newBearer, credentialPath)

	activateBody, err := json.Marshal(runtimeActivateRequest{
		ExpectedActivationGeneration: initialStatus.ActivationGeneration, RevisionID: staged.RevisionID,
		ValidationID: validation.ValidationID, Reason: "http integration activation",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer clear(activateBody)
	activateResponse := apiRuntimeHTTPCall(t, handler, adminIssued, true, http.MethodPost,
		"/api/v1/admin/settings/runtime/activate", activateBody, "")
	if activateResponse.Code != http.StatusOK || activateResponse.Header().Get("Cache-Control") != "no-store" ||
		activateResponse.Header().Get("X-Request-ID") == "" {
		t.Fatalf("activate = %d", activateResponse.Code)
	}
	activateRequestID := activateResponse.Header().Get("X-Request-ID")
	activation := apiRuntimeDecode[runtimeconfig.BrowserActivationResult](t, activateResponse)
	if activation.RevisionID != staged.RevisionID || activation.ActivationGeneration != initialStatus.ActivationGeneration+1 {
		t.Fatal("activation did not advance the expected generation")
	}
	apiRuntimeAssertNoPrivateHTTPFacts(t, activateResponse.Body.String(), logs.String(), oldBearer, newBearer, credentialPath)

	finalStatusResponse := apiRuntimeHTTPCall(t, handler, adminIssued, false, http.MethodGet, "/api/v1/admin/settings/runtime", nil, "")
	if finalStatusResponse.Code != http.StatusOK || finalStatusResponse.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("final status = %d", finalStatusResponse.Code)
	}
	finalStatus := apiRuntimeDecode[runtimeconfig.BrowserStatus](t, finalStatusResponse)
	if finalStatus.ActiveRevisionID != staged.RevisionID || finalStatus.ActivationGeneration != activation.ActivationGeneration {
		t.Fatal("final status did not expose the activated revision")
	}
	apiRuntimeAssertNoPrivateHTTPFacts(t, finalStatusResponse.Body.String(), logs.String(), oldBearer, newBearer, credentialPath)

	finalRevisionResponse := apiRuntimeHTTPCall(t, handler, adminIssued, false, http.MethodGet,
		"/api/v1/admin/settings/runtime/revisions/"+staged.RevisionID, nil, "")
	if finalRevisionResponse.Code != http.StatusOK || finalRevisionResponse.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("final revision = %d", finalRevisionResponse.Code)
	}
	finalRevision := apiRuntimeDecode[runtimeconfig.BrowserRevision](t, finalRevisionResponse)
	if finalRevision.Validation.ValidationID != validation.ValidationID || finalRevision.Validation.Status != "ok" ||
		len(finalRevision.Providers) != 1 || finalRevision.Providers[0].Endpoint != newProvider.server.URL {
		t.Fatal("final revision did not retain safe current-build validation/profile state")
	}
	apiRuntimeAssertNoPrivateHTTPFacts(t, finalRevisionResponse.Body.String(), logs.String(), oldBearer, newBearer, credentialPath)

	var sessionLinkedAudits int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM carlina.audit_events
		WHERE actor_user_id = $1::uuid AND actor_session_id = $2::uuid
		  AND request_id = ANY($3::text[])`, adminIssued.Session.User.ID, adminIssued.Session.ID,
		[]string{stagedRequestID, validationRequestID, activateRequestID}).Scan(&sessionLinkedAudits); err != nil {
		t.Fatal(err)
	}
	if sessionLinkedAudits < 3 {
		t.Fatalf("session-linked runtime audit events = %d, want at least 3", sessionLinkedAudits)
	}
	var auditDetails string
	if err := pool.QueryRow(ctx, `
		SELECT coalesce(string_agg(details::text, ' '), '')
		FROM carlina.audit_events
		WHERE request_id = ANY($1::text[])`, []string{stagedRequestID, validationRequestID, activateRequestID}).Scan(&auditDetails); err != nil {
		t.Fatal(err)
	}
	apiRuntimeAssertNoPrivateHTTPFacts(t, auditDetails, logs.String(), oldBearer, newBearer, credentialPath)
}

type apiRuntimeLoopback struct {
	server             *httptest.Server
	calls              atomic.Int32
	wrongAuthorization atomic.Int32
}

func apiRuntimeLoopbackProvider(t *testing.T, modelID string, expectedBearer []byte) *apiRuntimeLoopback {
	t.Helper()
	provider := &apiRuntimeLoopback{}
	provider.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		provider.calls.Add(1)
		if request.URL.Path != "/v1/models" || request.Header.Get("Authorization") != "Bearer "+string(expectedBearer) {
			provider.wrongAuthorization.Add(1)
			http.Error(writer, "provider-body-private-sentinel", http.StatusUnauthorized)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"models":[{"id":"`+modelID+`","revision":"integration-v1","dimension":128}]}`)
	}))
	t.Cleanup(provider.server.Close)
	return provider
}

func apiRuntimeHTTPUser(t *testing.T, ctx context.Context, pool *pgxpool.Pool, hasher identity.PasswordHasher,
	suffix, role string,
) (string, []byte) {
	t.Helper()
	username := "apirt." + role + "." + suffix
	password := []byte("api-runtime-http-password-" + suffix + "-" + role)
	hash, err := hasher.Hash(password)
	if err != nil {
		t.Fatal(err)
	}
	var userID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, state, system_role)
		VALUES ($1, $2, 'active', $3)
		RETURNING user_id::text`, username, "API runtime HTTP "+role, role).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.local_credentials (user_id, password_hash) VALUES ($1::uuid, $2)`, userID, hash); err != nil {
		t.Fatal(err)
	}
	return username, password
}

func apiRuntimeHTTPCall(t *testing.T, handler http.Handler, issued identity.IssuedSession, csrf bool,
	method, path string, body []byte, origin string,
) *httptest.ResponseRecorder {
	t.Helper()
	request := apiRuntimeHTTPRequest(t, issued, csrf, method, path, body, origin)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func apiRuntimeHTTPRequest(t *testing.T, issued identity.IssuedSession, csrf bool,
	method, path string, body []byte, origin string,
) *http.Request {
	t.Helper()
	request := httptest.NewRequest(method, path, bytes.NewReader(body))
	request.AddCookie(&http.Cookie{Name: "carlina-session", Value: issued.Token})
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if csrf {
		request.AddCookie(&http.Cookie{Name: "carlina-csrf", Value: issued.CSRFToken})
		request.Header.Set("X-CSRF-Token", issued.CSRFToken)
	}
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	return request
}

func apiRuntimeStageJSON(t *testing.T, generation int64, base runtimeconfig.BrowserRevision,
	displayName, endpoint string, action runtimeconfig.BrowserCredentialAction, credential []byte,
) []byte {
	t.Helper()
	providers := make([]runtimeProviderStageRequest, 0, len(base.Providers))
	for index, provider := range base.Providers {
		candidateDisplayName, candidateEndpoint := provider.DisplayName, provider.Endpoint
		candidateAction := runtimeconfig.BrowserCredentialUnchanged
		candidateCredential := ""
		if index == 0 {
			candidateDisplayName, candidateEndpoint, candidateAction = displayName, endpoint, action
			candidateCredential = string(credential)
		}
		providers = append(providers, runtimeProviderStageRequest{
			Key: provider.Key, DisplayName: candidateDisplayName, Endpoint: candidateEndpoint,
			RequestTimeout: provider.RequestTimeout, MaxImageBytes: provider.MaxImageBytes,
			CredentialAction: string(candidateAction), Credential: candidateCredential,
		})
	}
	encoded, err := json.Marshal(runtimeStageRequest{
		ExpectedActivationGeneration: generation, ExpectedBaseRevisionID: base.RevisionID, Providers: providers,
	})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func apiRuntimeRevisionCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID string) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.runtime_configuration_revisions WHERE created_by = $1::uuid`, userID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func apiRuntimeActivationCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID string) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.runtime_configuration_activations WHERE actor_user_id = $1::uuid`, userID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func apiRuntimeAssertNoPrivateHTTPFacts(t *testing.T, body, logs string, oldBearer, newBearer []byte, credentialPath string) {
	t.Helper()
	for _, forbidden := range []string{
		string(oldBearer), string(newBearer), credentialPath, "private_preprocessing_marker", "never-expose",
		"provider-body-private-sentinel", "credential_slot_id", "secret_slot_id", "material_version",
		"runtime_digest", "secret_material_set_digest", "adapter_build", "ciphertext", "nonce",
	} {
		if forbidden != "" && (strings.Contains(body, forbidden) || strings.Contains(logs, forbidden)) {
			t.Fatalf("private runtime fact escaped through HTTP or logs")
		}
	}
}

func apiRuntimeDecode[T any](t *testing.T, response *httptest.ResponseRecorder) T {
	t.Helper()
	var decoded T
	if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}
