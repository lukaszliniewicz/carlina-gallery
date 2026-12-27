//go:build integration

package runtimeconfig

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

const (
	runtimeConfigBearer        = "runtimeconfig-integration-bearer-material-0001"
	runtimeConfigRotatedBearer = "runtimeconfig-integration-bearer-material-0002"
)

func TestInitialBrowserRuntimeConfigurationStagingAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	testInitialBrowserRuntimeConfigurationStagingAgainstPostgreSQL(t, databaseURL, InitialBrowserRuntimePresetSigLIP2CPU, initialBrowserRuntimeCPUProviderKey)
}

func TestInitialBrowserRuntimeVertexConfigurationStagingAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	testInitialBrowserRuntimeConfigurationStagingAgainstPostgreSQL(t, databaseURL, InitialBrowserRuntimePresetVertex, initialBrowserRuntimeVertexProviderKey)
}

func testInitialBrowserRuntimeConfigurationStagingAgainstPostgreSQL(t *testing.T, databaseURL, preset, providerKey string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 4, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	service, repository := newRuntimeConfigIntegrationService(t, ctx, pool)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	adminID := insertRuntimeConfigAdmin(t, ctx, pool, "initial."+suffix)
	sessionID := insertRuntimeConfigSession(t, ctx, pool, adminID, time.Now().UTC().Add(time.Hour))
	credential := []byte("initial-runtimeconfig-service-account-credential")
	staged, err := service.StageBrowserRuntimeInitial(ctx, adminID, sessionID, preset, credential, "runtimeconfig-browser-initial-"+suffix)
	if err != nil || staged.RevisionID == "" || staged.SupersedesID != "" || len(staged.Providers) != 1 ||
		staged.Providers[0].Key != providerKey || staged.Providers[0].CredentialState != "set" ||
		len(staged.Providers[0].Spaces) != 1 || staged.Providers[0].Spaces[0].Dimension != 768 || staged.Validation.Status != "unvalidated" {
		t.Fatalf("StageBrowserRuntimeInitial() = %+v, %v", staged, err)
	}
	var slotKey, purpose, kind string
	var version int64
	var ciphertext []byte
	if err := pool.QueryRow(ctx, `SELECT s.slot_key,s.purpose,s.kind,m.material_version,m.ciphertext
 FROM carlina.runtime_secret_slots s JOIN carlina.runtime_secret_materials m USING(secret_slot_id)
 JOIN carlina.runtime_revision_secret_materials r USING(secret_slot_id,material_version)
 WHERE r.revision_id=$1::uuid`, staged.RevisionID).Scan(&slotKey, &purpose, &kind, &version, &ciphertext); err != nil {
		t.Fatal(err)
	}
	defer clear(ciphertext)
	stored, err := service.settings.GetRevision(ctx, staged.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	document, err := DecodeDocument(stored.Document)
	if err != nil {
		t.Fatal(err)
	}
	expectedSlot, err := slotMetadata(document.Providers[0].Kind, providerKey)
	if err != nil {
		t.Fatal(err)
	}
	if slotKey != expectedSlot.Key || purpose != expectedSlot.Purpose || kind != expectedSlot.Kind || version != 1 || len(ciphertext) <= len(credential) || bytes.Contains(ciphertext, []byte("initial-runtimeconfig-service-account-credential")) {
		t.Fatal("initial secret persistence identity/encryption invariant failed")
	}
	var borrowed []byte
	if err := repository.WithRuntimeRevision(ctx, staged.RevisionID, func(_ settings.ResolvedRuntime, materials []settings.RuntimeSecretMaterial) error {
		if len(materials) != 1 || string(materials[0].Plaintext()) != "initial-runtimeconfig-service-account-credential" {
			t.Fatal("initial credential did not decrypt through its immutable reference")
		}
		borrowed = materials[0].Plaintext()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, value := range borrowed {
		if value != 0 {
			t.Fatal("resolved initial credential not wiped")
		}
	}

	for _, value := range credential {
		if value != 0 {
			t.Fatal("initial runtimeconfig stage did not wipe credential")
		}
	}
	if _, err := service.StageBrowserRuntimeInitial(ctx, adminID, sessionID, InitialBrowserRuntimePresetVertex, []byte("second"), "runtimeconfig-browser-initial-second-"+suffix); !errors.Is(err, settings.ErrConflict) {
		t.Fatalf("second StageBrowserRuntimeInitial() error = %v, want settings.ErrConflict", err)
	}
}

func TestRuntimeConfigurationImportValidationActivationAndResolver(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	service, settingsRepository := newRuntimeConfigIntegrationService(t, ctx, pool)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	adminID := insertRuntimeConfigAdmin(t, ctx, pool, suffix)
	ordinaryID := insertRuntimeConfigUser(t, ctx, pool, suffix, "user")

	var providerRequests atomic.Int32
	providerModels := []struct {
		ID        string `json:"id"`
		Revision  string `json:"revision"`
		Dimension int    `json:"dimension"`
	}{
		{ID: runtimeConfigModelID("alpha." + suffix), Revision: "runtime-test-revision", Dimension: 128},
		{ID: runtimeConfigModelID("bravo." + suffix), Revision: "runtime-test-revision", Dimension: 128},
	}
	modelResponse, err := json.Marshal(struct {
		Models any `json:"models"`
	}{Models: providerModels})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		providerRequests.Add(1)
		if authorization := request.Header.Get("Authorization"); authorization != "Bearer "+runtimeConfigBearer && authorization != "Bearer "+runtimeConfigRotatedBearer {
			http.Error(writer, "unauthorized", http.StatusUnauthorized)
			return
		}
		if request.URL.Path != "/v1/models" {
			http.NotFound(writer, request)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write(modelResponse)
	}))
	t.Cleanup(server.Close)

	directory := t.TempDir()
	firstManifest, secondManifest, firstCredentials, secondCredentials := runtimeConfigLegacyFiles(t, directory, server.URL, suffix)
	if _, err := service.ImportLegacy(ctx, ordinaryID, filepath.Join(directory, "must-not-be-read.manifest"), "runtimeconfig-import-forbidden-"+suffix); !errors.Is(err, settings.ErrForbidden) {
		t.Fatalf("unauthorized ImportLegacy() error = %v, want settings.ErrForbidden", err)
	}
	if providerRequests.Load() != 0 {
		t.Fatalf("unauthorized import made %d provider requests", providerRequests.Load())
	}
	firstImport, err := service.ImportLegacy(ctx, adminID, firstManifest, "runtimeconfig-import-"+suffix)
	if err != nil {
		t.Fatalf("first ImportLegacy() error = %v", err)
	}
	secondImport, err := service.ImportLegacy(ctx, adminID, secondManifest, "runtimeconfig-import-"+suffix)
	if err != nil {
		t.Fatalf("second ImportLegacy() error = %v", err)
	}
	if firstImport.RevisionID != secondImport.RevisionID || firstImport.RuntimeDigest != secondImport.RuntimeDigest ||
		len(firstImport.Slots) != 2 || len(secondImport.Slots) != 2 {
		t.Fatalf("path/order-independent imports differ: first=%+v second=%+v", firstImport, secondImport)
	}
	revision, err := settingsRepository.GetRevision(ctx, firstImport.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	for _, protected := range []string{firstManifest, secondManifest, firstCredentials[0], firstCredentials[1], secondCredentials[0], secondCredentials[1], runtimeConfigBearer} {
		if strings.Contains(string(revision.Document), protected) {
			t.Fatal("stored runtime document exposed a protected legacy fact")
		}
	}
	assertRuntimeConfigMaterialVersions(t, ctx, pool, firstImport.Slots, 1)
	if _, err := service.Validate(ctx, ordinaryID, firstImport.RevisionID, "runtimeconfig-validation-forbidden-"+suffix); !errors.Is(err, settings.ErrForbidden) {
		t.Fatalf("unauthorized Validate() error = %v, want settings.ErrForbidden", err)
	}
	if providerRequests.Load() != 0 {
		t.Fatalf("unauthorized validation made %d provider requests", providerRequests.Load())
	}

	firstValidation, err := service.Validate(ctx, adminID, firstImport.RevisionID, "runtimeconfig-validation-"+suffix)
	if err != nil || firstValidation.Status != "ok" || firstValidation.DefinitionSetDigest == "" {
		t.Fatalf("first Validate() = %+v, %v", firstValidation, err)
	}
	active, err := settingsRepository.ReadActiveRuntime(ctx)
	if err != nil {
		t.Fatal(err)
	}
	providerKeys := runtimeConfigDocumentProviderKeys(t, revision.Document)
	if _, err := service.Activate(ctx, adminID, "not-a-uuid", active.ActivationGeneration,
		firstImport.RevisionID, firstValidation.ValidationID, "must rollback", "runtimeconfig-activate-rollback-"+suffix); !errors.Is(err, settings.ErrInvalidInput) {
		t.Fatalf("failed-finalize Activate() error = %v, want settings.ErrInvalidInput", err)
	}
	assertRuntimeConfigActiveUnchanged(t, ctx, settingsRepository, active)
	assertRuntimeConfigDefinitionsAbsent(t, ctx, pool, providerKeys)
	newerBuildService, err := NewService(settingsRepository, service.search, "runtimeconfig.integration.v2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newerBuildService.Activate(ctx, adminID, "", active.ActivationGeneration,
		firstImport.RevisionID, firstValidation.ValidationID, "stale build", "runtimeconfig-stale-build-"+suffix); !errors.Is(err, settings.ErrConflict) {
		t.Fatalf("activation with stale adapter build error = %v, want settings.ErrConflict", err)
	}
	firstActivation, err := service.Activate(ctx, adminID, "", active.ActivationGeneration,
		firstImport.RevisionID, firstValidation.ValidationID, "initial qualification", "runtimeconfig-activate-"+suffix)
	if err != nil {
		t.Fatalf("first Activate() error = %v", err)
	}
	resolver, err := NewResolver(settingsRepository, service.adapterBuild)
	if err != nil {
		t.Fatal(err)
	}
	firstSnapshot, err := resolver.Resolve(ctx)
	if err != nil || firstSnapshot.Registry == nil || firstSnapshot.RevisionID != firstImport.RevisionID ||
		firstSnapshot.ActivationGeneration != firstActivation.ActivationGeneration ||
		firstSnapshot.AdapterBuild != service.adapterBuild {
		t.Fatalf("first Resolve() = %+v, %v", firstSnapshot, err)
	}
	wrongBuildResolver, err := NewResolver(settingsRepository, "runtimeconfig.integration.wrong-build")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wrongBuildResolver.Resolve(ctx); !errors.Is(err, ErrRevalidationRequired) {
		t.Fatalf("Resolve(wrong adapter build) error = %v, want ErrRevalidationRequired", err)
	}
	cachedFirstSnapshot, err := resolver.Resolve(ctx)
	if err != nil || cachedFirstSnapshot.Registry != firstSnapshot.Registry || cachedFirstSnapshot.ActivationGeneration != firstSnapshot.ActivationGeneration {
		t.Fatalf("cached Resolve() = %+v, %v", cachedFirstSnapshot, err)
	}

	if err := os.WriteFile(firstCredentials[0], []byte(runtimeConfigRotatedBearer+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rotatedImport, err := service.ImportLegacy(ctx, adminID, firstManifest, "runtimeconfig-rotate-"+suffix)
	if err != nil {
		t.Fatalf("rotated ImportLegacy() error = %v", err)
	}
	if rotatedImport.RevisionID == firstImport.RevisionID || rotatedImport.RuntimeDigest != firstImport.RuntimeDigest {
		t.Fatalf("credential rotation changed the wrong revision identity facts: first=%+v rotated=%+v", firstImport, rotatedImport)
	}
	emptyManifest := runtimeConfigLegacyManifest(server.URL, firstCredentials, false, 1001, suffix)
	emptyManifest.Providers[0].APIKeyFile = ""
	emptyManifestPath := filepath.Join(directory, "empty-bearer.manifest.json")
	writeRuntimeConfigManifest(t, emptyManifestPath, emptyManifest)
	emptyImport, err := service.ImportLegacy(ctx, adminID, emptyManifestPath, "runtimeconfig-empty-bearer-"+suffix)
	if err != nil {
		t.Fatalf("empty bearer ImportLegacy() error = %v", err)
	}
	if slotProjectionState(emptyImport.Slots, "alpha."+suffix) != "unset" || slotProjectionState(emptyImport.Slots, "bravo."+suffix) != "set" {
		t.Fatalf("empty bearer slot projections = %+v, want alpha unset and bravo set", emptyImport.Slots)
	}
	rotatedValidation, err := service.Validate(ctx, adminID, rotatedImport.RevisionID, "runtimeconfig-validation-rotated-"+suffix)
	if err != nil || rotatedValidation.Status != "ok" {
		t.Fatalf("rotated Validate() = %+v, %v", rotatedValidation, err)
	}
	secondActivation := activateRuntimeConfigConcurrently(t, ctx, service, adminID, firstActivation.ActivationGeneration,
		rotatedImport.RevisionID, rotatedValidation.ValidationID, suffix)
	rotatedSnapshot, err := resolver.Resolve(ctx)
	if err != nil || rotatedSnapshot.Registry == firstSnapshot.Registry ||
		rotatedSnapshot.ActivationGeneration != secondActivation.ActivationGeneration || rotatedSnapshot.RevisionID != rotatedImport.RevisionID {
		t.Fatalf("resolver refresh after activation = %+v, %v", rotatedSnapshot, err)
	}
	rollbackValidation, err := service.Validate(ctx, adminID, firstImport.RevisionID, "runtimeconfig-validation-rollback-"+suffix)
	if err != nil || rollbackValidation.Status != "ok" {
		t.Fatalf("rollback Validate() = %+v, %v", rollbackValidation, err)
	}
	rollback, err := service.Activate(ctx, adminID, "", secondActivation.ActivationGeneration,
		firstImport.RevisionID, rollbackValidation.ValidationID, "rollback", "runtimeconfig-rollback-"+suffix)
	if err != nil {
		t.Fatalf("rollback Activate() error = %v", err)
	}
	if rollback.ActivationGeneration <= secondActivation.ActivationGeneration || rollback.RevisionID != firstImport.RevisionID {
		t.Fatalf("rollback activation = %+v after %+v", rollback, secondActivation)
	}
	rollbackSnapshot, err := resolver.Resolve(ctx)
	if err != nil || rollbackSnapshot.ActivationGeneration != rollback.ActivationGeneration || rollbackSnapshot.RevisionID != firstImport.RevisionID {
		t.Fatalf("resolver refresh after rollback = %+v, %v", rollbackSnapshot, err)
	}

	if err := os.WriteFile(firstManifest, []byte(`{"not":"a manifest"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	restartedResolver, err := NewResolver(settingsRepository, service.adapterBuild)
	if err != nil {
		t.Fatal(err)
	}
	restartedSnapshot, err := restartedResolver.Resolve(ctx)
	if err != nil || restartedSnapshot.RevisionID != firstImport.RevisionID ||
		restartedSnapshot.ActivationGeneration != rollback.ActivationGeneration || restartedSnapshot.Registry == nil {
		t.Fatalf("resolver after legacy edit = %+v, %v", restartedSnapshot, err)
	}
}

func TestBrowserRuntimeConfigurationStagingAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	poolConfig, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	poolConfig.MaxConns = 8
	poolConfig.MinConns = 0
	poolConfig.ConnConfig.ConnectTimeout = 5 * time.Second
	// The stage owns its isolation contract: waiting for the draft-head fence
	// must observe the prior writer even under a stricter connection default.
	poolConfig.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	service, settingsRepository := newRuntimeConfigIntegrationService(t, ctx, pool)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	adminID := insertRuntimeConfigAdmin(t, ctx, pool, "browser."+suffix)
	sessionID := insertRuntimeConfigSession(t, ctx, pool, adminID, time.Now().UTC().Add(time.Hour))
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	var relayTargetCalls atomic.Int32
	relayTarget := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		relayTargetCalls.Add(1)
		http.NotFound(writer, request)
	}))
	t.Cleanup(relayTarget.Close)
	directory := t.TempDir()
	manifest, _, _, _ := runtimeConfigLegacyFiles(t, directory, server.URL, "browser."+suffix)
	imported, err := service.ImportLegacy(ctx, adminID, manifest, "browser-import-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	untrustedService, err := NewService(settingsRepository, service.search, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := untrustedService.ValidateBrowser(ctx, adminID, sessionID, imported.RevisionID, "browser-untrusted-validate-"+suffix); !errors.Is(err, ErrAdapterBuildProvenance) {
		t.Fatalf("untrusted ValidateBrowser error = %v, want ErrAdapterBuildProvenance", err)
	}
	if _, err := untrustedService.ActivateBrowser(ctx, adminID, sessionID, 0, imported.RevisionID, 1, "untrusted", "browser-untrusted-activate-"+suffix); !errors.Is(err, ErrAdapterBuildProvenance) {
		t.Fatalf("untrusted ActivateBrowser error = %v, want ErrAdapterBuildProvenance", err)
	}
	var activationCountBefore int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM carlina.runtime_configuration_activations
		WHERE actor_user_id = $1::uuid`, adminID).Scan(&activationCountBefore); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ActivateBrowser(ctx, adminID, sessionID, 0,
		"ffffffff-ffff-4fff-8fff-ffffffffffff", 1, "missing", "browser-missing-activate-"+suffix); !errors.Is(err, settings.ErrConflict) {
		t.Fatalf("ActivateBrowser(missing exact revision) error = %v, want settings.ErrConflict", err)
	}
	if _, err := service.ActivateBrowser(ctx, adminID, sessionID, 0,
		"not-a-uuid", 1, "invalid", "browser-invalid-activate-"+suffix); !errors.Is(err, settings.ErrInvalidInput) {
		t.Fatalf("ActivateBrowser(invalid revision) error = %v, want settings.ErrInvalidInput", err)
	}
	var activationCountAfter int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM carlina.runtime_configuration_activations
		WHERE actor_user_id = $1::uuid`, adminID).Scan(&activationCountAfter); err != nil {
		t.Fatal(err)
	}
	if activationCountAfter != activationCountBefore {
		t.Fatalf("candidate activation errors created %d activations, want no mutation", activationCountAfter-activationCountBefore)
	}

	currentValidation, err := settingsRepository.RecordValidation(ctx, adminID, settings.RecordValidationInput{
		RevisionID: imported.RevisionID, AdapterBuild: service.adapterBuild, Status: "ok",
		DefinitionSetDigest: strings.Repeat("a", 64), Details: settings.ValidationDetails{Code: "runtime.ready"},
	}, "browser-current-validation-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settingsRepository.RecordValidation(ctx, adminID, settings.RecordValidationInput{
		RevisionID: imported.RevisionID, AdapterBuild: "runtimeconfig.integration.old", Status: "ok",
		DefinitionSetDigest: strings.Repeat("b", 64), Details: settings.ValidationDetails{Code: "runtime.ready"},
	}, "browser-old-validation-"+suffix); err != nil {
		t.Fatal(err)
	}

	status, err := service.BrowserStatus(ctx, adminID, sessionID)
	if err != nil || status.LatestRevisionID != imported.RevisionID {
		t.Fatalf("BrowserStatus() = %+v, %v", status, err)
	}
	importedSummary, found := browserRevisionSummaryByID(status, imported.RevisionID)
	if !found {
		t.Fatalf("BrowserStatus() omitted this test's imported revision %s: %+v", imported.RevisionID, status)
	}
	if !status.AdapterAvailable || importedSummary.Validation.ValidationID != currentValidation.ID ||
		importedSummary.Validation.Status != "ok" || importedSummary.Validation.CreatedAt == nil ||
		!importedSummary.Validation.CreatedAt.Equal(currentValidation.CreatedAt) {
		t.Fatalf("current-build browser validation = %+v, want validation %d at %s", importedSummary.Validation, currentValidation.ID, currentValidation.CreatedAt)
	}
	untrustedStatus, err := untrustedService.BrowserStatus(ctx, adminID, sessionID)
	untrustedImportedSummary, found := browserRevisionSummaryByID(untrustedStatus, imported.RevisionID)
	if err != nil || !found || untrustedStatus.AdapterAvailable ||
		untrustedImportedSummary.Validation.Status != "adapter_unavailable" || untrustedImportedSummary.Validation.ValidationID != 0 {
		t.Fatalf("untrusted BrowserStatus() = %+v, %v", untrustedStatus, err)
	}
	base, err := untrustedService.BrowserRevision(ctx, adminID, sessionID, imported.RevisionID)
	if err != nil || len(base.Providers) != 2 {
		t.Fatalf("BrowserRevision() = %+v, %v", base, err)
	}
	if base.Validation.Status != "adapter_unavailable" || base.AdapterAvailable {
		t.Fatalf("untrusted BrowserRevision validation = %+v", base.Validation)
	}
	trustedBase, err := service.BrowserRevision(ctx, adminID, sessionID, imported.RevisionID)
	if err != nil || trustedBase.Validation.ValidationID != currentValidation.ID || trustedBase.Validation.CreatedAt == nil ||
		!trustedBase.Validation.CreatedAt.Equal(currentValidation.CreatedAt) {
		t.Fatalf("trusted BrowserRevision validation = %+v, %v", trustedBase.Validation, err)
	}
	baseCredentials := make(map[string]BrowserProvider, len(base.Providers))
	for _, provider := range base.Providers {
		if provider.CredentialState != "set" {
			t.Fatalf("base browser credential state for %q = %q, want set", provider.Key, provider.CredentialState)
		}
		if provider.CredentialFingerprint == "" || provider.CredentialCreatedAt == nil {
			t.Fatalf("base browser credential metadata for %q = %+v, want fingerprint and material creation time", provider.Key, provider)
		}
		fingerprint, createdAt := browserRevisionMaterialMetadata(t, ctx, pool, settingsRepository, imported.RevisionID, provider.Key)
		if provider.CredentialFingerprint != fingerprint || !provider.CredentialCreatedAt.Equal(createdAt) {
			t.Fatalf("base browser credential metadata for %q = %+v, want exact revision material %s at %s", provider.Key, provider, fingerprint, createdAt)
		}
		baseCredentials[provider.Key] = provider
	}

	// Carrying an unchanged set credential to the same canonical endpoint is
	// allowed. This also gives the later relay rejection a current linear base.
	sameEndpointInput := browserStageInput(base, status.ActivationGeneration, nil, nil)
	sameEndpointInput.Providers[0].DisplayName += " same endpoint"
	sameEndpoint, err := untrustedService.StageBrowser(ctx, adminID, sessionID, sameEndpointInput, "browser-same-endpoint-"+suffix)
	if err != nil {
		t.Fatalf("StageBrowser(same endpoint unchanged) error = %v", err)
	}
	for _, provider := range sameEndpoint.Providers {
		want := baseCredentials[provider.Key]
		if provider.CredentialFingerprint != want.CredentialFingerprint || provider.CredentialCreatedAt == nil ||
			!provider.CredentialCreatedAt.Equal(*want.CredentialCreatedAt) {
			t.Fatalf("same-endpoint unchanged credential for %q = %+v, want %+v", provider.Key, provider, want)
		}
	}

	// A stage must fail before provider construction/network if it would relay a
	// still-set bearer to a new endpoint with credential_action=unchanged.
	relayInput := browserStageInput(sameEndpoint, status.ActivationGeneration, nil, nil)
	setBrowserStageEndpoint(t, &relayInput, sameEndpoint.Providers[0].Key, relayTarget.URL)
	if _, err := untrustedService.StageBrowser(ctx, adminID, sessionID, relayInput, "browser-endpoint-relay-rejected-"+suffix); !errors.Is(err, settings.ErrConflict) {
		t.Fatalf("StageBrowser(endpoint change unchanged) error = %v, want settings.ErrConflict", err)
	}
	if relayTargetCalls.Load() != 0 {
		t.Fatalf("rejected endpoint relay made %d provider calls", relayTargetCalls.Load())
	}

	rotatedCredential := []byte("browser-rotated-credential-" + suffix)
	rotatedProviderKey := sameEndpoint.Providers[0].Key
	rotateInput := browserStageInput(sameEndpoint, status.ActivationGeneration,
		map[string]BrowserCredentialAction{rotatedProviderKey: BrowserCredentialRotate}, map[string][]byte{rotatedProviderKey: rotatedCredential})
	setBrowserStageEndpoint(t, &rotateInput, rotatedProviderKey, relayTarget.URL)
	rotated, err := untrustedService.StageBrowser(ctx, adminID, sessionID, rotateInput, "browser-rotate-"+suffix)
	if err != nil || rotated.RevisionID == imported.RevisionID || rotated.Providers[0].CredentialState != "set" {
		t.Fatalf("StageBrowser(rotate) = %+v, %v", rotated, err)
	}
	rotatedCredentials := make(map[string]BrowserProvider, len(rotated.Providers))
	for _, provider := range rotated.Providers {
		baseProvider := baseCredentials[provider.Key]
		if provider.CredentialState != "set" || provider.CredentialFingerprint == "" || provider.CredentialCreatedAt == nil {
			t.Fatalf("rotated browser credential metadata for %q = %+v, want set fingerprint/time", provider.Key, provider)
		}
		if provider.Key == rotatedProviderKey && provider.CredentialFingerprint == baseProvider.CredentialFingerprint {
			t.Fatalf("rotated browser credential metadata for %q = %+v, want fresh material distinct from %+v", provider.Key, provider, baseProvider)
		}
		if provider.Key != rotatedProviderKey &&
			(provider.CredentialFingerprint != baseProvider.CredentialFingerprint || !provider.CredentialCreatedAt.Equal(*baseProvider.CredentialCreatedAt)) {
			t.Fatalf("unchanged browser credential metadata for %q = %+v, want %+v", provider.Key, provider, baseProvider)
		}
		fingerprint, createdAt := browserRevisionMaterialMetadata(t, ctx, pool, settingsRepository, rotated.RevisionID, provider.Key)
		if provider.CredentialFingerprint != fingerprint || !provider.CredentialCreatedAt.Equal(createdAt) {
			t.Fatalf("rotated browser credential metadata for %q = %+v, want exact revision material %s at %s", provider.Key, provider, fingerprint, createdAt)
		}
		rotatedCredentials[provider.Key] = provider
	}
	if relayTargetCalls.Load() != 0 {
		t.Fatalf("endpoint rotation made %d provider calls during stage", relayTargetCalls.Load())
	}

	// The provider normalizer strips one trailing slash. This is a canonical
	// endpoint equivalent, so an otherwise mutable stage may retain the set
	// credential without a redundant rotation.
	equivalentInput := browserStageInput(rotated, status.ActivationGeneration, nil, nil)
	setBrowserStageEndpoint(t, &equivalentInput, rotatedProviderKey, relayTarget.URL+"/")
	equivalentInput.Providers[0].DisplayName += " canonical endpoint"
	equivalent, err := untrustedService.StageBrowser(ctx, adminID, sessionID, equivalentInput, "browser-equivalent-endpoint-"+suffix)
	if err != nil {
		t.Fatalf("StageBrowser(canonical equivalent endpoint unchanged) error = %v", err)
	}
	for _, provider := range equivalent.Providers {
		want := rotatedCredentials[provider.Key]
		if provider.CredentialFingerprint != want.CredentialFingerprint || provider.CredentialCreatedAt == nil ||
			!provider.CredentialCreatedAt.Equal(*want.CredentialCreatedAt) {
			t.Fatalf("canonical-equivalent unchanged credential for %q = %+v, want %+v", provider.Key, provider, want)
		}
	}
	if equivalent.Providers[0].Endpoint != relayTarget.URL {
		t.Fatalf("canonical-equivalent endpoint = %q, want %q", equivalent.Providers[0].Endpoint, relayTarget.URL)
	}
	for _, value := range rotatedCredential {
		if value != 0 {
			t.Fatal("StageBrowser did not wipe the rotated credential")
		}
	}
	var materialCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM carlina.runtime_secret_materials AS material
		JOIN carlina.runtime_revision_secret_materials AS reference
		  ON reference.secret_slot_id = material.secret_slot_id
		 AND reference.material_version = material.material_version
		WHERE reference.revision_id = $1::uuid`, rotated.RevisionID).Scan(&materialCount); err != nil || materialCount != 2 {
		t.Fatalf("rotated revision material count = %d, %v; want 2", materialCount, err)
	}
	var retained []byte
	if err := settingsRepository.WithRuntimeRevision(ctx, imported.RevisionID, func(_ settings.ResolvedRuntime, materials []settings.RuntimeSecretMaterial) error {
		if len(materials) != 2 {
			return fmt.Errorf("original revision material count = %d", len(materials))
		}
		retained = materials[0].Plaintext()
		return nil
	}); err != nil {
		t.Fatalf("original revision stopped being readable after rotate: %v", err)
	}
	for _, value := range retained {
		if value != 0 {
			t.Fatal("original revision plaintext escaped its callback")
		}
	}

	clearedTarget := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(clearedTarget.Close)
	clearInput := browserStageInput(equivalent, status.ActivationGeneration,
		map[string]BrowserCredentialAction{rotatedProviderKey: BrowserCredentialClear}, nil)
	setBrowserStageEndpoint(t, &clearInput, rotatedProviderKey, clearedTarget.URL)
	cleared, err := service.StageBrowser(ctx, adminID, sessionID, clearInput, "browser-clear-"+suffix)
	if err != nil {
		t.Fatalf("StageBrowser(endpoint change clear) error = %v", err)
	}
	if cleared.Providers[0].CredentialState != "unset" || cleared.Providers[1].CredentialState != "set" {
		t.Fatalf("clear credential states = %+v", cleared.Providers)
	}
	if cleared.Providers[0].Endpoint != clearedTarget.URL {
		t.Fatalf("clear endpoint = %q, want %q", cleared.Providers[0].Endpoint, clearedTarget.URL)
	}
	for _, provider := range cleared.Providers {
		if provider.Key == rotatedProviderKey {
			if provider.CredentialFingerprint != "" || provider.CredentialCreatedAt != nil {
				t.Fatalf("cleared browser credential metadata for %q = %+v, want no material metadata", provider.Key, provider)
			}
			continue
		}
		rotatedProvider := rotatedCredentials[provider.Key]
		if provider.CredentialFingerprint != rotatedProvider.CredentialFingerprint || provider.CredentialCreatedAt == nil ||
			!provider.CredentialCreatedAt.Equal(*rotatedProvider.CredentialCreatedAt) {
			t.Fatalf("unchanged credential after clear for %q = %+v, want %+v", provider.Key, provider, rotatedProvider)
		}
	}
	// Historical revision projections must follow each revision's exact
	// material reference, not the now-unset mutable slot pointer. This keeps a
	// rollback candidate's public material fingerprint/time stable after clear.
	rollbackBase, err := service.BrowserRevision(ctx, adminID, sessionID, imported.RevisionID)
	if err != nil {
		t.Fatalf("BrowserRevision(base after clear) error = %v", err)
	}
	rollbackRotated, err := service.BrowserRevision(ctx, adminID, sessionID, rotated.RevisionID)
	if err != nil {
		t.Fatalf("BrowserRevision(rotated after clear) error = %v", err)
	}
	for _, rollback := range []BrowserRevision{rollbackBase, rollbackRotated} {
		expected := baseCredentials
		if rollback.RevisionID == rotated.RevisionID {
			expected = rotatedCredentials
		}
		for _, provider := range rollback.Providers {
			want := expected[provider.Key]
			if provider.CredentialFingerprint != want.CredentialFingerprint || provider.CredentialCreatedAt == nil ||
				!provider.CredentialCreatedAt.Equal(*want.CredentialCreatedAt) {
				t.Fatalf("rollback revision %s credential metadata for %q = %+v, want %+v", rollback.RevisionID, provider.Key, provider, want)
			}
		}
	}
	if err := settingsRepository.WithRuntimeRevision(ctx, imported.RevisionID, func(_ settings.ResolvedRuntime, materials []settings.RuntimeSecretMaterial) error {
		if len(materials) != 2 {
			return fmt.Errorf("original revision material count after clear = %d", len(materials))
		}
		return nil
	}); err != nil {
		t.Fatalf("original revision stopped being readable after clear: %v", err)
	}

	unsetTarget := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(unsetTarget.Close)
	unsetEndpointInput := browserStageInput(cleared, status.ActivationGeneration, nil, nil)
	setBrowserStageEndpoint(t, &unsetEndpointInput, rotatedProviderKey, unsetTarget.URL)
	unsetEndpointChanged, err := untrustedService.StageBrowser(ctx, adminID, sessionID, unsetEndpointInput, "browser-unset-endpoint-"+suffix)
	if err != nil {
		t.Fatalf("StageBrowser(unset endpoint change unchanged) error = %v", err)
	}
	for _, provider := range unsetEndpointChanged.Providers {
		if provider.Key == rotatedProviderKey &&
			(provider.CredentialState != "unset" || provider.CredentialFingerprint != "" || provider.CredentialCreatedAt != nil || provider.Endpoint != unsetTarget.URL) {
			t.Fatalf("unset endpoint change projection for %q = %+v", provider.Key, provider)
		}
	}

	// Hold the global fence shared and all provider slots exclusive. Before
	// the draft-head writer fence, both stages pass the head comparison and wait
	// on the first ordered slot. With that fence, they wait on installation instead. Releasing
	// only after both are blocked makes the same-base CAS race deterministic.
	baseRaw, err := settingsRepository.GetRevision(ctx, unsetEndpointChanged.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	baseDocument, err := DecodeDocument(baseRaw.Document)
	if err != nil || len(baseDocument.Providers) == 0 {
		t.Fatalf("decode concurrent-stage base: %v", err)
	}
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(context.Background()) //nolint:errcheck
	var blockerPID int32
	var singleton bool
	var slotID string
	if err := blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
		t.Fatal(err)
	}
	if err := blocker.QueryRow(ctx, `SELECT singleton FROM carlina.installation WHERE singleton FOR SHARE`).Scan(&singleton); err != nil || !singleton {
		t.Fatalf("lock concurrent-stage installation: %v", err)
	}
	slotIDs := make([]string, 0, len(baseDocument.Providers))
	for _, provider := range baseDocument.Providers {
		slotIDs = append(slotIDs, provider.CredentialSlotID)
	}
	sort.Strings(slotIDs) // Match the staging transaction's secret-slot order.
	for _, id := range slotIDs {
		if err := blocker.QueryRow(ctx, `SELECT secret_slot_id::text FROM carlina.runtime_secret_slots WHERE secret_slot_id=$1::uuid FOR UPDATE`, id).Scan(&slotID); err != nil {
			t.Fatal(err)
		}
	}

	start := make(chan struct{})
	type concurrentStageResult struct{ err error }
	results := make(chan concurrentStageResult, 2)
	var group sync.WaitGroup
	for index := range 2 {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			<-start
			input := browserStageInput(unsetEndpointChanged, status.ActivationGeneration, nil, nil)
			input.Providers[0].DisplayName += " concurrent " + strconv.Itoa(index)
			_, stageErr := service.StageBrowser(ctx, adminID, sessionID, input, "browser-concurrent-"+suffix+"-"+strconv.Itoa(index))
			results <- concurrentStageResult{err: stageErr}
		}(index)
	}
	close(start)
	waitContext, waitCancel := context.WithTimeout(ctx, 10*time.Second)
	defer waitCancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked int
		if err := pool.QueryRow(waitContext, `WITH RECURSIVE blocked(pid) AS (
			SELECT $1::integer
			UNION
			SELECT activity.pid FROM pg_stat_activity AS activity
			JOIN blocked ON blocked.pid=ANY(pg_blocking_pids(activity.pid))
			WHERE activity.datname=current_database()
		) SELECT count(*) FROM blocked WHERE pid<>$1::integer`, blockerPID).Scan(&blocked); err != nil {
			t.Fatalf("observe concurrent stages blocked before release: %v", err)
		}
		if blocked == 2 {
			break
		}
		select {
		case <-waitContext.Done():
			t.Fatal("both concurrent stages did not reach the held database fence")
		case <-ticker.C:
		}
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	group.Wait()
	close(results)
	successes, conflicts := 0, 0
	for result := range results {
		switch {
		case result.err == nil:
			successes++
		case errors.Is(result.err, settings.ErrConflict):
			conflicts++
		default:
			t.Fatalf("concurrent BrowserStage error = %v", result.err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("concurrent BrowserStage outcomes = %d success, %d conflicts; want 1/1", successes, conflicts)
	}
	latestStatus, err := service.BrowserStatus(ctx, adminID, sessionID)
	if err != nil || latestStatus.LatestRevisionID == "" {
		t.Fatalf("BrowserStatus after concurrent stage = %+v, %v", latestStatus, err)
	}
	latest, err := service.BrowserRevision(ctx, adminID, sessionID, latestStatus.LatestRevisionID)
	if err != nil {
		t.Fatalf("BrowserRevision after concurrent stage = %v", err)
	}
	commitSessionID := insertRuntimeConfigSession(t, ctx, pool, adminID, time.Now().UTC().Add(time.Hour))
	var stageHookErr error
	stageHookCalled := false
	service.browserStageCommitted = func() {
		stageHookCalled = true
		_, stageHookErr = pool.Exec(ctx, `
			UPDATE carlina.sessions
			SET revoked_at = clock_timestamp(), revocation_reason = 'browser_stage_committed'
			WHERE session_id = $1::uuid`, commitSessionID)
	}
	t.Cleanup(func() { service.browserStageCommitted = nil })
	committedInput := browserStageInput(latest, latestStatus.ActivationGeneration, nil, nil)
	committedInput.Providers[0].DisplayName += " committed return"
	committed, err := service.StageBrowser(ctx, adminID, commitSessionID, committedInput, "browser-committed-return-"+suffix)
	service.browserStageCommitted = nil
	if err != nil || !stageHookCalled || stageHookErr != nil || committed.RevisionID == latest.RevisionID ||
		committed.Validation.Status != "unvalidated" {
		t.Fatalf("StageBrowser after immediate post-commit revoke = %+v, stage=%v hook=%v called=%t", committed, err, stageHookErr, stageHookCalled)
	}

	if _, err := service.StageBrowser(ctx, adminID, sessionID, browserStageInput(base, status.ActivationGeneration, nil, nil), "browser-stale-"+suffix); !errors.Is(err, settings.ErrConflict) {
		t.Fatalf("stale BrowserStage error = %v, want settings.ErrConflict", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at = clock_timestamp(), revocation_reason = 'browser_test' WHERE session_id = $1::uuid`, sessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.BrowserStatus(ctx, adminID, sessionID); !errors.Is(err, settings.ErrForbidden) {
		t.Fatalf("revoked BrowserStatus error = %v, want settings.ErrForbidden", err)
	}
	expiredSessionID := insertRuntimeConfigSession(t, ctx, pool, adminID, time.Now().UTC().Add(-time.Minute))
	if _, err := service.StageBrowser(ctx, adminID, expiredSessionID, browserStageInput(cleared, status.ActivationGeneration, nil, nil), "browser-expired-"+suffix); !errors.Is(err, settings.ErrForbidden) {
		t.Fatalf("expired BrowserStage error = %v, want settings.ErrForbidden", err)
	}

	var auditDetails string
	if err := pool.QueryRow(ctx, `
		SELECT coalesce(string_agg(details::text, ' '), '')
		FROM carlina.audit_events
		WHERE request_id IN ($1, $2)`, "browser-rotate-"+suffix, "browser-clear-"+suffix).Scan(&auditDetails); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"browser-rotated-credential-" + suffix, server.URL, "material_version", "secret_slot_id", "public_fingerprint"} {
		if strings.Contains(auditDetails, forbidden) {
			t.Fatalf("browser stage audit disclosed %q: %s", forbidden, auditDetails)
		}
	}
}

func browserRevisionMaterialMetadata(t *testing.T, ctx context.Context, pool *pgxpool.Pool, settingsRepository *settings.Repository,
	revisionID, providerKey string,
) (string, time.Time) {
	t.Helper()
	revision, err := settingsRepository.GetRevision(ctx, revisionID)
	if err != nil {
		t.Fatal(err)
	}
	document, err := DecodeDocument(revision.Document)
	if err != nil {
		t.Fatal(err)
	}
	var slotID string
	for _, provider := range document.Providers {
		if provider.Key == providerKey {
			slotID = provider.CredentialSlotID
			break
		}
	}
	if slotID == "" {
		t.Fatalf("provider %q is absent from revision %s", providerKey, revisionID)
	}
	var fingerprint string
	var createdAt time.Time
	if err := pool.QueryRow(ctx, `
		SELECT material.public_fingerprint::text, material.created_at
		FROM carlina.runtime_revision_secret_materials AS reference
		JOIN carlina.runtime_secret_materials AS material
		  ON material.secret_slot_id = reference.secret_slot_id
		 AND material.material_version = reference.material_version
		WHERE reference.revision_id = $1::uuid AND reference.secret_slot_id = $2::uuid`, revisionID, slotID).Scan(&fingerprint, &createdAt); err != nil {
		t.Fatal(err)
	}
	return fingerprint, createdAt
}

func browserRevisionSummaryByID(status BrowserStatus, revisionID string) (BrowserRevisionSummary, bool) {
	for _, summary := range status.Revisions {
		if summary.RevisionID == revisionID {
			return summary, true
		}
	}
	return BrowserRevisionSummary{}, false
}

func setBrowserStageEndpoint(t *testing.T, input *BrowserStageInput, providerKey, endpoint string) {
	t.Helper()
	for index := range input.Providers {
		if input.Providers[index].Key == providerKey {
			input.Providers[index].Endpoint = endpoint
			return
		}
	}
	t.Fatalf("provider %q is absent from browser stage input", providerKey)
}

func browserStageInput(revision BrowserRevision, generation int64, actions map[string]BrowserCredentialAction, credentials map[string][]byte) BrowserStageInput {
	input := BrowserStageInput{
		ExpectedActivationGeneration: generation, ExpectedBaseRevisionID: revision.RevisionID,
		Providers: make([]BrowserProviderStage, 0, len(revision.Providers)),
	}
	for _, provider := range revision.Providers {
		action := BrowserCredentialUnchanged
		if selected, found := actions[provider.Key]; found {
			action = selected
		}
		input.Providers = append(input.Providers, BrowserProviderStage{
			Key: provider.Key, DisplayName: provider.DisplayName, Endpoint: provider.Endpoint,
			RequestTimeout: provider.RequestTimeout, MaxImageBytes: provider.MaxImageBytes,
			CredentialAction: action, Credential: credentials[provider.Key],
		})
	}
	return input
}

func insertRuntimeConfigSession(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID string, expiry time.Time) string {
	t.Helper()
	var authRevision int64
	if err := pool.QueryRow(ctx, `SELECT auth_revision FROM carlina.users WHERE user_id = $1::uuid`, userID).Scan(&authRevision); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(-time.Second)
	if !expiry.After(now) {
		now = expiry.Add(-time.Hour)
	}
	var sessionID string
	seed := time.Now().UnixNano()
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.sessions (
			user_id, token_hash, csrf_hash, auth_revision, client_label, created_at, last_seen_at,
			rotated_at, idle_expires_at, absolute_expires_at
		) VALUES ($1::uuid, $2, $3, $4, 'runtimeconfig-browser-test', $5, $5, $5, $6, $6)
		RETURNING session_id::text`, userID, fmt.Sprintf("%064x", seed), fmt.Sprintf("%064x", seed+1), authRevision, now, expiry).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return sessionID
}

func newRuntimeConfigIntegrationService(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (*Service, *settings.Repository) {
	t.Helper()
	cipher, err := identity.NewCredentialCipher("runtimeconfig-test-key", []byte("0123456789abcdef0123456789abcdef"))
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
	settingsRepository, err := settings.NewRepository(pool, keyring)
	if err != nil {
		t.Fatal(err)
	}
	searchRepository, err := search.NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(settingsRepository, searchRepository, "runtimeconfig.integration.v1")
	if err != nil {
		t.Fatal(err)
	}
	return service, settingsRepository
}

func insertRuntimeConfigAdmin(t *testing.T, ctx context.Context, pool *pgxpool.Pool, suffix string) string {
	return insertRuntimeConfigUser(t, ctx, pool, suffix, "admin")
}

func insertRuntimeConfigUser(t *testing.T, ctx context.Context, pool *pgxpool.Pool, suffix, role string) string {
	t.Helper()
	var userID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, state, system_role)
		VALUES ($1, $2, 'active', $3)
		RETURNING user_id::text`, "runtimeconfig."+role+"."+suffix, "Runtime configuration integration "+role, role).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	return userID
}

func runtimeConfigLegacyFiles(t *testing.T, directory, endpoint, suffix string) (string, string, []string, []string) {
	t.Helper()
	firstCredentials := []string{filepath.Join(directory, "first-a.credential"), filepath.Join(directory, "first-b.credential")}
	secondCredentials := []string{filepath.Join(directory, "second-a.credential"), filepath.Join(directory, "second-b.credential")}
	for _, credential := range append(append([]string{}, firstCredentials...), secondCredentials...) {
		if err := os.WriteFile(credential, []byte(runtimeConfigBearer+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	first := runtimeConfigLegacyManifest(endpoint, firstCredentials, false, 7, suffix)
	second := runtimeConfigLegacyManifest(endpoint, secondCredentials, true, 999, suffix)
	firstPath, secondPath := filepath.Join(directory, "first.manifest.json"), filepath.Join(directory, "second.manifest.json")
	writeRuntimeConfigManifest(t, firstPath, first)
	writeRuntimeConfigManifest(t, secondPath, second)
	return firstPath, secondPath, firstCredentials, secondCredentials
}

func runtimeConfigLegacyManifest(endpoint string, credentialPaths []string, reverse bool, generation int64, suffix string) providers.Manifest {
	providersList := []providers.ProviderConfig{
		runtimeConfigLegacyProvider("alpha."+suffix, "Alpha", endpoint, credentialPaths[0], []string{"image", "text"}),
		runtimeConfigLegacyProvider("bravo."+suffix, "Bravo", endpoint, credentialPaths[1], []string{"image", "text"}),
	}
	if reverse {
		providersList[0], providersList[1] = providersList[1], providersList[0]
		for index := range providersList {
			providersList[index].Spaces[0], providersList[index].Spaces[1] = providersList[index].Spaces[1], providersList[index].Spaces[0]
		}
	}
	return providers.Manifest{Version: 1, Generation: generation, Providers: providersList}
}

func runtimeConfigLegacyProvider(key, displayName, endpoint, credentialPath string, spaceKeys []string) providers.ProviderConfig {
	spaces := make([]providers.SpaceConfig, 0, len(spaceKeys))
	for _, spaceKey := range spaceKeys {
		spaces = append(spaces, providers.SpaceConfig{
			Key: spaceKey, Version: 1, DisplayName: displayName + " " + spaceKey,
			ModelID: runtimeConfigModelID(key), ModelRevision: "runtime-test-revision",
			Dimension: 128, NativeDimension: 128, AdapterContract: "runtime-test-v1",
			Preprocessing:  json.RawMessage(`{"normalization":"model-default","resize":224}`),
			InputRecipeKey: "catalogue", InputFormatKey: "jpeg",
		})
	}
	return providers.ProviderConfig{
		Key: key, Kind: search.ProviderOpenCLIP, DisplayName: displayName, Endpoint: endpoint,
		APIKeyFile: credentialPath, RequestTimeout: "5s", MaxImageBytes: 1 << 20, Spaces: spaces,
	}
}

func runtimeConfigModelID(providerKey string) string {
	return fmt.Sprintf("runtime-test-model:%s", providerKey)
}

func writeRuntimeConfigManifest(t *testing.T, path string, manifest providers.Manifest) {
	t.Helper()
	encoded, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertRuntimeConfigMaterialVersions(t *testing.T, ctx context.Context, pool *pgxpool.Pool, slots []SlotProjection, want int) {
	t.Helper()
	for _, slot := range slots {
		var count int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM carlina.runtime_secret_materials WHERE secret_slot_id = $1::uuid`, slot.SlotID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != want {
			t.Fatalf("secret slot %q material versions = %d, want %d", slot.ProviderKey, count, want)
		}
	}
}

func runtimeConfigDocumentProviderKeys(t *testing.T, encoded []byte) []string {
	t.Helper()
	document, err := DecodeDocument(encoded)
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(document.Providers))
	for _, provider := range document.Providers {
		keys = append(keys, provider.Key)
	}
	return keys
}

func assertRuntimeConfigActiveUnchanged(t *testing.T, ctx context.Context, repository *settings.Repository, want settings.ActiveRuntime) {
	t.Helper()
	actual, err := repository.ReadActiveRuntime(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if actual.ActivationGeneration != want.ActivationGeneration || !sameOptionalString(actual.RevisionID, want.RevisionID) ||
		!sameOptionalString(actual.RuntimeDigest, want.RuntimeDigest) || !sameOptionalString(actual.DefinitionSetDigest, want.DefinitionSetDigest) {
		t.Fatalf("active runtime changed after rollback: got=%+v want=%+v", actual, want)
	}
}

func sameOptionalString(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func assertRuntimeConfigDefinitionsAbsent(t *testing.T, ctx context.Context, pool *pgxpool.Pool, providerKeys []string) {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.embedding_provider_profiles WHERE provider_key = ANY($1::text[])`, providerKeys).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("failed activation committed %d provider definitions", count)
	}
}

func slotProjectionState(slots []SlotProjection, providerKey string) string {
	for _, slot := range slots {
		if slot.ProviderKey == providerKey {
			return slot.State
		}
	}
	return ""
}

func activateRuntimeConfigConcurrently(t *testing.T, ctx context.Context, service *Service, adminID string,
	expectedGeneration int64, revisionID string, validationID int64, suffix string,
) ActivationResult {
	t.Helper()
	concurrentContext, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	type result struct {
		activation ActivationResult
		err        error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	var group sync.WaitGroup
	for index := range 2 {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			<-start
			activation, err := service.Activate(concurrentContext, adminID, "", expectedGeneration, revisionID, validationID,
				"concurrent activation", "runtimeconfig-concurrent-"+suffix+"-"+strconv.Itoa(index))
			results <- result{activation: activation, err: err}
		}(index)
	}
	close(start)
	group.Wait()
	close(results)
	var success ActivationResult
	successes, conflicts := 0, 0
	for result := range results {
		if result.err == nil {
			successes++
			success = result.activation
			continue
		}
		if errors.Is(result.err, settings.ErrConflict) {
			conflicts++
			continue
		}
		t.Fatalf("concurrent Activate() error = %v", result.err)
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("concurrent activation results: successes=%d conflicts=%d", successes, conflicts)
	}
	return success
}
