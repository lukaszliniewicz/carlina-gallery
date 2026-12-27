//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	galleryapp "github.com/lukaszliniewicz/carlina-gallery/internal/app"
	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimeconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourceconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/workers"
)

const (
	cliSettingsIntegrationBearer = "cli-settings-integration-bearer-material-0123456789"
	cliSettingsProviderRawReply  = "provider-raw-response-must-not-leak"
	cliSettingsKeyID             = "cli-settings-test-key"
)

// TestSettingsCLIImportActivationAndDatabaseBackedDoctor exercises the
// operator-only CLI contract against its own database.
func TestSettingsCLIImportActivationAndDatabaseBackedDoctor(t *testing.T) {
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
	// A fresh installation seals an empty Nextcloud authority while migrating,
	// which the API needs before it can start.
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return sourceconfig.InitializeEmptyIfFreshTx(ctx, tx)
	}); err != nil {
		t.Fatalf("initialize the empty Nextcloud authority: %v", err)
	}

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	adminID := insertCLISettingsAdministrator(t, ctx, pool, suffix)
	directory := t.TempDir()
	installationKey := strings.Repeat("k", 32)
	keyPath := filepath.Join(directory, "installation.key")
	if err := os.WriteFile(keyPath, []byte(installationKey), 0o600); err != nil {
		t.Fatal(err)
	}
	bearerPath := filepath.Join(directory, "provider.bearer")
	if err := os.WriteFile(bearerPath, []byte(cliSettingsIntegrationBearer+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	derivativeDirectory := filepath.Join(directory, "derivatives")
	if err := os.Mkdir(derivativeDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(derivativeDirectory, ".staging"), 0o700); err != nil {
		t.Fatal(err)
	}

	var providerRequests atomic.Int32
	modelID := "cli-settings-model-" + suffix
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		providerRequests.Add(1)
		if request.Method != http.MethodGet || request.URL.Path != "/v1/models" {
			http.NotFound(writer, request)
			return
		}
		if authorization := request.Header.Get("Authorization"); authorization != "Bearer "+cliSettingsIntegrationBearer {
			http.Error(writer, "provider authentication response must not leak", http.StatusUnauthorized)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"models":     []map[string]any{{"id": modelID, "revision": "cli-settings-test-revision", "dimension": 128}},
			"diagnostic": cliSettingsProviderRawReply,
		})
	}))
	t.Cleanup(server.Close)

	manifestPath := filepath.Join(directory, "legacy-provider.manifest.json")
	writeCLISettingsLegacyManifest(t, manifestPath, server.URL, bearerPath, modelID, suffix)
	retiredEnvironmentPath := filepath.Join(directory, "retired-manifest-environment-path")
	configureCLISettingsEnvironment(t, databaseURL, keyPath, retiredEnvironmentPath)
	t.Setenv("CARLINA_DERIVATIVE_DIRECTORY", derivativeDirectory)
	build := buildinfo.NewWithProvenance("cli-settings-integration", "test-commit",
		"intentionally-not-an-adapter-input", "0123456789abcdef0123456789abcdef01234567", buildinfo.SourceStateClean)
	protected := []string{
		manifestPath, bearerPath, keyPath, retiredEnvironmentPath,
		cliSettingsIntegrationBearer, installationKey, cliSettingsKeyID,
		cliSettingsProviderRawReply, "ciphertext", "nonce", "material_version", "public_fingerprint",
	}

	statusInactive := runCLISettingsJSON(t, []string{"status", "--timeout", "15s", "--json"}, protected)
	if statusInactive.State != "inactive" || statusInactive.ActivationGeneration != 0 ||
		statusInactive.RevisionID != "" || statusInactive.RuntimeDigest != "" || statusInactive.DefinitionSetDigest != "" {
		t.Fatalf("initial settings status = %+v, want inactive generation 0", statusInactive)
	}
	if got := providerRequests.Load(); got != 0 {
		t.Fatalf("inactive status made %d provider requests", got)
	}

	imported := runCLISettingsImport(t, []string{
		"import-provider-manifest", "--actor-user-id", adminID, "--file", manifestPath, "--timeout", "30s", "--json",
	}, protected)
	if imported.RevisionID == "" || imported.RuntimeDigest == "" || imported.CreationSequence < 1 || len(imported.Providers) != 1 ||
		imported.Providers[0].ProviderKey != "cli.settings."+suffix || imported.Providers[0].State != "set" {
		t.Fatalf("settings import projection = %+v", imported)
	}
	if strings.Contains(fmt.Sprintf("%+v", imported), bearerPath) {
		t.Fatalf("settings import projection retained protected reference: %+v", imported)
	}

	validated := runCLISettingsValidation(t, []string{
		"validate", "--actor-user-id", adminID, "--revision-id", imported.RevisionID, "--timeout", "30s", "--json",
	}, protected)
	if validated.RevisionID != imported.RevisionID || validated.ValidationID < 1 || validated.Status != "ok" ||
		validated.Code != "runtime.ready" || validated.DefinitionSetDigest == "" {
		t.Fatalf("settings validation = %+v", validated)
	}
	if got := providerRequests.Load(); got != 1 {
		t.Fatalf("validation provider requests = %d, want 1", got)
	}

	activated := runCLISettingsActivation(t, []string{
		"activate", "--actor-user-id", adminID, "--revision-id", imported.RevisionID,
		"--validation-id", strconv.FormatInt(validated.ValidationID, 10), "--expected-generation", "0",
		"--reason", "disposable CLI acceptance", "--timeout", "30s", "--json",
	}, protected)
	if activated.RevisionID != imported.RevisionID || activated.RuntimeDigest != imported.RuntimeDigest || activated.ActivationGeneration != 1 ||
		activated.DefinitionSetDigest != validated.DefinitionSetDigest || activated.RestartRequired {
		t.Fatalf("settings activation = %+v, validation = %+v", activated, validated)
	}
	assertCLISettingsActivePointer(t, ctx, pool, imported.RevisionID, activated.ActivationGeneration, validated.DefinitionSetDigest)

	if err := os.Remove(manifestPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(bearerPath); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{manifestPath, bearerPath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("protected legacy input %q remains after removal: %v", path, err)
		}
	}

	statusActive := runCLISettingsJSON(t, []string{"status", "--timeout", "15s", "--json"}, protected)
	if statusActive.State != "active" || statusActive.ActivationGeneration != activated.ActivationGeneration ||
		statusActive.RevisionID != imported.RevisionID || statusActive.RuntimeDigest != imported.RuntimeDigest ||
		statusActive.DefinitionSetDigest != validated.DefinitionSetDigest {
		t.Fatalf("database-backed status after legacy removal = %+v", statusActive)
	}
	assertCLISettingsActivePointer(t, ctx, pool, imported.RevisionID, activated.ActivationGeneration, validated.DefinitionSetDigest)

	var doctorOutput, doctorError bytes.Buffer
	if err := runEmbeddingDoctor([]string{"--timeout", "30s", "--json"}, &doctorOutput, &doctorError); err != nil {
		assertCLISettingsNoProtectedOutput(t, append(protected, "provider authentication response must not leak"), doctorOutput.String(), doctorError.String(), err.Error())
		t.Fatalf("runEmbeddingDoctor() after legacy removal error = %v; stderr = %q", err, doctorError.String())
	}
	assertCLISettingsNoProtectedOutput(t, append(protected, "provider authentication response must not leak"), doctorOutput.String(), doctorError.String())
	var report embeddingDoctorReport
	if err := json.Unmarshal(doctorOutput.Bytes(), &report); err != nil {
		t.Fatalf("decode embedding doctor JSON: %v; output = %q", err, doctorOutput.String())
	}
	if !report.Healthy() || len(report.Spaces) != 1 || report.Spaces[0].ProviderKey != "cli.settings."+suffix ||
		report.Spaces[0].Code != "ok" || report.Spaces[0].Dimension != 128 {
		t.Fatalf("embedding doctor report = %+v", report)
	}
	if got := providerRequests.Load(); got != 2 {
		t.Fatalf("provider requests after database-backed doctor = %d, want 2", got)
	}

	// A fresh worker construction must resolve the same database snapshot after
	// the legacy files are gone. The fresh database has no embedding jobs, so
	// this proves authority/bootstrap wiring without sending image data.
	var workerOutput, workerError bytes.Buffer
	if err := runEmbeddingWorker([]string{
		"--max-jobs", "1", "--worker-id", "cli-settings-integration", "--job-timeout", "5s", "--json",
	}, &workerOutput, &workerError); err != nil {
		assertCLISettingsNoProtectedOutput(t, protected, workerOutput.String(), workerError.String(), err.Error())
		t.Fatalf("runEmbeddingWorker() after legacy removal error = %v; stderr = %q", err, workerError.String())
	}
	assertCLISettingsNoProtectedOutput(t, protected, workerOutput.String(), workerError.String())
	var summary workers.EmbeddingSummary
	if err := json.Unmarshal(workerOutput.Bytes(), &summary); err != nil {
		t.Fatalf("decode embedding worker JSON: %v; output = %q", err, workerOutput.String())
	}
	if summary != (workers.EmbeddingSummary{}) {
		t.Fatalf("empty-database embedding worker summary = %+v, want zero", summary)
	}
	if got := providerRequests.Load(); got != 2 {
		t.Fatalf("empty embedding worker made %d total provider requests, want 2", got)
	}

	var hotActivation safeActivationResult
	assertCLISettingsDatabaseBackedAPIStarts(t, build, directory, protected, func() {
		hotValidation := runCLISettingsValidation(t, []string{
			"validate", "--actor-user-id", adminID, "--revision-id", imported.RevisionID,
			"--timeout", "30s", "--json",
		}, protected)
		hotActivation = runCLISettingsActivation(t, []string{
			"activate", "--actor-user-id", adminID, "--revision-id", imported.RevisionID,
			"--validation-id", strconv.FormatInt(hotValidation.ValidationID, 10),
			"--expected-generation", strconv.FormatInt(activated.ActivationGeneration, 10),
			"--reason", "live generation-aware refresh", "--timeout", "30s", "--json",
		}, protected)
		if hotActivation.RestartRequired || hotActivation.ActivationGeneration <= activated.ActivationGeneration {
			t.Fatalf("hot activation = %+v after %+v", hotActivation, activated)
		}
		jobRepository, err := jobs.New(pool, jobs.Options{})
		if err != nil {
			t.Fatal(err)
		}
		searchRepository, err := search.NewRepository(pool, jobRepository)
		if err != nil {
			t.Fatal(err)
		}
		spaces, err := searchRepository.ListSpaces(ctx)
		if err != nil || len(spaces) != 1 {
			t.Fatalf("ListSpaces() = %+v, %v", spaces, err)
		}
		if err := searchRepository.MarkSpacesUnverified(ctx, []string{spaces[0].ID}); err != nil {
			t.Fatal(err)
		}
		assertCLISettingsProbeRefreshesGeneration(t, ctx, searchRepository, hotActivation.ActivationGeneration)
	})
	assertCLISettingsActivePointer(t, ctx, pool, imported.RevisionID,
		hotActivation.ActivationGeneration, validated.DefinitionSetDigest)
}

func assertCLISettingsDatabaseBackedAPIStarts(t *testing.T, build buildinfo.Info, root string,
	protected []string, whileRunning func(),
) {
	t.Helper()
	webDirectory := filepath.Join(root, "web")
	if err := os.Mkdir(webDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webDirectory, "index.html"), []byte("carlina integration"), 0o600); err != nil {
		t.Fatal(err)
	}
	reservation, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := reservation.Addr().String()
	if err := reservation.Close(); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.ListenAddress = address
	cfg.WebDirectory = webDirectory
	cfg.DatabaseMinConns = 0
	cfg.ShutdownTimeout = 2 * time.Second
	cfg.EmbeddingProbeInterval = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- galleryapp.Run(ctx, cfg, build, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	t.Cleanup(cancel)

	client := &http.Client{Timeout: time.Second}
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	started := false
	for !started {
		select {
		case runErr := <-done:
			assertCLISettingsNoProtectedOutput(t, protected, fmt.Sprint(runErr))
			t.Fatalf("database-backed API returned before startup: %v", runErr)
		case <-deadline.C:
			t.Fatal("database-backed API did not start within ten seconds")
		case <-ticker.C:
			response, requestErr := client.Get("http://" + address + "/api/v1/config/public")
			if requestErr != nil {
				continue
			}
			var public map[string]any
			decodeErr := json.NewDecoder(response.Body).Decode(&public)
			_ = response.Body.Close()
			if decodeErr == nil && response.StatusCode == http.StatusOK && public["search_results_enabled"] == true {
				started = true
			}
		}
	}
	if whileRunning != nil {
		whileRunning()
	}
	select {
	case runErr := <-done:
		assertCLISettingsNoProtectedOutput(t, protected, fmt.Sprint(runErr))
		t.Fatalf("database-backed API returned during hot activation: %v", runErr)
	default:
	}
	cancel()
	select {
	case runErr := <-done:
		if runErr != nil {
			assertCLISettingsNoProtectedOutput(t, protected, runErr.Error())
			t.Fatalf("database-backed API shutdown error = %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("database-backed API did not stop after cancellation")
	}
}

func assertCLISettingsProbeRefreshesGeneration(t *testing.T, ctx context.Context,
	repository *search.Repository, generation int64,
) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			t.Fatalf("wait for generation %d probe refresh: %v", generation, ctx.Err())
		case <-deadline.C:
			t.Fatalf("running API did not publish provider health under activation generation %d", generation)
		case <-ticker.C:
			spaces, err := repository.ListSpaces(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(spaces) == 1 && spaces[0].State == "active" {
				return
			}
		}
	}
}

func configureCLISettingsEnvironment(t *testing.T, databaseURL, keyPath, retiredManifestPath string) {
	t.Helper()
	t.Setenv("CARLINA_ENVIRONMENT", "test")
	t.Setenv("CARLINA_DATABASE_URL", databaseURL)
	t.Setenv("CARLINA_CREDENTIAL_KEY_FILE", keyPath)
	t.Setenv("CARLINA_CREDENTIAL_KEY_ID", cliSettingsKeyID)
	// This deliberately invalid, absent path must be inert after the authority
	// cutover. No CLI/doctor flow is allowed to discover or read it.
	t.Setenv("CARLINA_EMBEDDING_CONFIG_FILE", retiredManifestPath)
}

func writeCLISettingsLegacyManifest(t *testing.T, path, endpoint, bearerPath, modelID, suffix string) {
	t.Helper()
	manifest := providers.Manifest{
		Version:    1,
		Generation: 1,
		Providers: []providers.ProviderConfig{{
			Key:            "cli.settings." + suffix,
			Kind:           search.ProviderOpenCLIP,
			DisplayName:    "CLI settings integration provider",
			Endpoint:       endpoint,
			APIKeyFile:     bearerPath,
			RequestTimeout: "5s",
			MaxImageBytes:  1 << 20,
			Spaces: []providers.SpaceConfig{{
				Key:             "image",
				Version:         1,
				DisplayName:     "CLI settings integration image",
				ModelID:         modelID,
				ModelRevision:   "cli-settings-test-revision",
				Dimension:       128,
				NativeDimension: 128,
				AdapterContract: "cli-settings-test-v1",
				Preprocessing:   json.RawMessage(`{"normalization":"model-default","resize":224}`),
				InputRecipeKey:  "catalogue",
				InputFormatKey:  "jpeg",
			}},
		}},
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
}

func runCLISettingsJSON(t *testing.T, args, protected []string) safeRuntimeStatus {
	t.Helper()
	var output, errors bytes.Buffer
	if err := runSettings(args, &output, &errors); err != nil {
		assertCLISettingsNoProtectedOutput(t, protected, output.String(), errors.String(), err.Error())
		t.Fatalf("runSettings(%q) error = %v; stderr = %q", args, err, errors.String())
	}
	assertCLISettingsNoProtectedOutput(t, protected, output.String(), errors.String())
	var result safeRuntimeStatus
	if err := json.Unmarshal(output.Bytes(), &result); err != nil {
		t.Fatalf("decode settings status JSON: %v; output = %q", err, output.String())
	}
	return result
}

func runCLISettingsImport(t *testing.T, args, protected []string) safeImportResult {
	t.Helper()
	var output, errors bytes.Buffer
	if err := runSettings(args, &output, &errors); err != nil {
		assertCLISettingsNoProtectedOutput(t, protected, output.String(), errors.String(), err.Error())
		t.Fatalf("runSettings(%q) error = %v; stderr = %q", args, err, errors.String())
	}
	assertCLISettingsNoProtectedOutput(t, protected, output.String(), errors.String())
	var result safeImportResult
	if err := json.Unmarshal(output.Bytes(), &result); err != nil {
		t.Fatalf("decode settings import JSON: %v; output = %q", err, output.String())
	}
	return result
}

func runCLISettingsValidation(t *testing.T, args, protected []string) runtimeconfig.ValidationResult {
	t.Helper()
	var output, errors bytes.Buffer
	if err := runSettings(args, &output, &errors); err != nil {
		assertCLISettingsNoProtectedOutput(t, protected, output.String(), errors.String(), err.Error())
		t.Fatalf("runSettings(%q) error = %v; stderr = %q", args, err, errors.String())
	}
	assertCLISettingsNoProtectedOutput(t, protected, output.String(), errors.String())
	var result runtimeconfig.ValidationResult
	if err := json.Unmarshal(output.Bytes(), &result); err != nil {
		t.Fatalf("decode settings validation JSON: %v; output = %q", err, output.String())
	}
	return result
}

func runCLISettingsActivation(t *testing.T, args, protected []string) safeActivationResult {
	t.Helper()
	var output, errors bytes.Buffer
	if err := runSettings(args, &output, &errors); err != nil {
		assertCLISettingsNoProtectedOutput(t, protected, output.String(), errors.String(), err.Error())
		t.Fatalf("runSettings(%q) error = %v; stderr = %q", args, err, errors.String())
	}
	assertCLISettingsNoProtectedOutput(t, protected, output.String(), errors.String())
	var result safeActivationResult
	if err := json.Unmarshal(output.Bytes(), &result); err != nil {
		t.Fatalf("decode settings activation JSON: %v; output = %q", err, output.String())
	}
	return result
}

func assertCLISettingsNoProtectedOutput(t *testing.T, protected []string, values ...string) {
	t.Helper()
	for _, value := range values {
		for _, forbidden := range protected {
			if forbidden != "" && strings.Contains(value, forbidden) {
				t.Fatalf("CLI output leaked protected value %q in %q", forbidden, value)
			}
		}
	}
}

func assertCLISettingsActivePointer(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	revisionID string, generation int64, definitionSetDigest string,
) {
	t.Helper()
	var gotGeneration int64
	var gotRevisionID, gotDefinitionSetDigest *string
	if err := pool.QueryRow(ctx, `
		SELECT runtime_configuration_activation_generation,
			runtime_configuration_revision_id::text,
			runtime_configuration_definition_set_digest
		FROM carlina.installation WHERE singleton`).Scan(&gotGeneration, &gotRevisionID, &gotDefinitionSetDigest); err != nil {
		t.Fatal(err)
	}
	if gotGeneration != generation || gotRevisionID == nil || *gotRevisionID != revisionID ||
		gotDefinitionSetDigest == nil || *gotDefinitionSetDigest != definitionSetDigest {
		t.Fatalf("active pointer = generation %d revision %v definition %v; want generation %d revision %s definition %s",
			gotGeneration, gotRevisionID, gotDefinitionSetDigest, generation, revisionID, definitionSetDigest)
	}
}

func insertCLISettingsAdministrator(t *testing.T, ctx context.Context, pool *pgxpool.Pool, suffix string) string {
	t.Helper()
	var userID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, state, system_role)
		VALUES ($1, $2, 'active', 'admin')
		RETURNING user_id::text`, "cli.settings.admin."+suffix, "CLI settings integration administrator").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	return userID
}
