package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimeconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

func TestRunStopsCleanlyWhenContextIsCancelled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	cfg := config.Config{
		Environment:         "test",
		ListenAddress:       "127.0.0.1:0",
		WebDirectory:        filepath.Join(t.TempDir(), "web"),
		DerivativeDirectory: filepath.Join(t.TempDir(), "derivatives"),
		DerivativeStoreKey:  "test-derivatives",
		LogFormat:           "text",
		ReadHeaderTimeout:   time.Second,
		ReadTimeout:         time.Second,
		WriteTimeout:        time.Second,
		IdleTimeout:         time.Second,
		ShutdownTimeout:     2 * time.Second,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	if err := Run(ctx, cfg, buildinfo.New("test", "none", "unknown"), logger); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
}

func TestRunPlacesResultCleanupLoopContinuesAfterFailureAndStops(t *testing.T) {
	cleaner := &fakePlacesResultScopeCleaner{
		calls:   make(chan context.Context, 4),
		errors:  []error{errors.New("temporary cleanup failure"), nil},
		deleted: []int{0, 1},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runPlacesResultCleanupLoop(ctx, cleaner, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()

	select {
	case <-cleaner.calls:
	case <-time.After(time.Second):
		t.Fatal("initial Places result cleanup pass did not run")
	}
	select {
	case <-cleaner.calls:
	case <-time.After(time.Second):
		t.Fatal("Places result cleanup loop did not retry after failure")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Places result cleanup loop did not stop after cancellation")
	}
}

func TestRunSearchResultCleanupLoopContinuesAfterFailureAndStops(t *testing.T) {
	cleaner := &fakeSearchResultScopeCleaner{
		calls:   make(chan context.Context, 4),
		errors:  []error{errors.New("temporary cleanup failure"), nil},
		deleted: []int{0, 1},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runSearchResultCleanupLoop(ctx, cleaner, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()

	select {
	case <-cleaner.calls:
	case <-time.After(time.Second):
		t.Fatal("initial Search result cleanup pass did not run")
	}
	select {
	case <-cleaner.calls:
	case <-time.After(time.Second):
		t.Fatal("Search result cleanup loop did not retry after failure")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Search result cleanup loop did not stop after cancellation")
	}
}

func TestRunManagedPurgeCleanupLoopContinuesAfterFailureAndStops(t *testing.T) {
	cleaner := &fakeManagedPurgeConfirmationCleaner{
		calls:   make(chan context.Context, 4),
		errors:  []error{errors.New("temporary cleanup failure"), nil},
		deleted: []int{0, 1},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runManagedPurgeCleanupLoop(ctx, cleaner, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()

	select {
	case <-cleaner.calls:
	case <-time.After(time.Second):
		t.Fatal("initial managed purge confirmation cleanup pass did not run")
	}
	select {
	case <-cleaner.calls:
	case <-time.After(time.Second):
		t.Fatal("managed purge confirmation cleanup loop did not retry after failure")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("managed purge confirmation cleanup loop did not stop after cancellation")
	}
}

func TestRunWiresBrowserIdentityAuthoritiesAlongsideIdentityRepository(t *testing.T) {
	t.Parallel()

	source, err := os.ReadFile("run.go")
	if err != nil {
		t.Fatalf("read run.go: %v", err)
	}
	contents := string(source)
	for _, required := range []string{
		"var firstAdministratorService api.FirstAdministratorService",
		"var mapRuntimeService api.MapRuntimeService",
		"var mapRuntimeAdminService api.MapRuntimeAdminService",
		"var mapRuntimeValidationService api.MapRuntimeValidationService",
		"mapruntime.NewRepository(pool)",
		"MapRuntime: mapRuntimeService",
		"mapRuntimeAdminService = mapRuntimeRepository",
		"mapruntime.NewValidator(mapRuntimeRepository, cfg.PublicURL)",
		"MapRuntimeAdmin: mapRuntimeAdminService",
		"MapRuntimeValidation: mapRuntimeValidationService",
		"firstAdministratorService = identityRepository",
		"FirstAdministrator: firstAdministratorService",
		"var onboardingService identity.OnboardingService",
		"onboardingService = identityRepository",
		"Onboarding: onboardingService",
		"ManagedOriginalStoreKey: cfg.ManagedOriginalStoreKey",
		"DerivativeStoreKey:      cfg.DerivativeStoreKey",
		"var tagsService tags.Service",
		"tags.NewRepository(pool)",
		"Tags:",
		"var preferencesService preferences.Service",
		"preferences.NewRepository(pool)",
		"Preferences:",
		"var smartAlbumsService smartalbums.Service",
		"smartalbums.NewRepositoryWithCatalog(pool, browserCatalog)",
		"SmartAlbums:",
		"var libraryPreferencesService librarypreferences.Service",
		"librarypreferences.NewRepository(pool)",
		"LibraryPreferences:",
		"var photoSurfacePreferencesService photosurfacepreferences.Service",
		"photosurfacepreferences.NewRepository(pool)",
		"PhotoSurfacePreferences:",
		"var sourceMutationService sourcemutation.Service",
		"sourcemutation.NewRepository(pool, jobRepository)",
		"SourceMutation:",
		"var searchResultService search.ResultScopeService",
		"search.NewResultScopeRepository(pool, searchRepository",
		"SearchResults: searchResultService",
		"runSearchResultCleanupLoop(resultCleanupContext, searchResultService",
		"var retentionService retention.Service",
		"retention.NewRepository(pool)",
		"Retention:               retentionService",
		"var derivativePolicyService derivativepolicy.Service",
		"derivativepolicy.NewRepository(pool)",
		"DerivativePolicy:        derivativePolicyService",
		"var managedPurgeService managedpurge.Service",
		"managedpurge.New(pool, jobRepository)",
		"ManagedPurge:            managedPurgeService",
		"var mediaRuntimeService api.MediaRuntimeStatusService",
		"mediaruntime.NewRepository(pool)",
		"MediaRuntime:            mediaRuntimeService",
		"var nextcloudOriginService api.NextcloudOriginAdminService",
		"nextcloudorigin.NewRepository(pool)",
		"NextcloudOrigins:          nextcloudOriginService",
		"var nextcloudOriginRepository *nextcloudorigin.Repository",
		"nextcloud.NewCandidateGate(pool, cfg.NextcloudRequestTimeout)",
		"nextcloud.NewValidationCleanupGate(identityRepository, cfg.NextcloudRequestTimeout)",
		"nextcloud.NewOriginValidationCoordinator(",
		"NextcloudOriginValidation: nextcloudOriginValidationService",
		"NextcloudOriginActivation: nextcloudOriginActivationService",
		"RunExpiration(expirationContext, cfg.NextcloudCleanupInterval)",
		"runManagedPurgeCleanupLoop(purgeCleanupContext, managedPurgeService",
	} {
		if !strings.Contains(contents, required) {
			t.Errorf("run.go does not wire bootstrap authority %q", required)
		}
	}
}

func TestUnusableSearchSettingsDoNotStopTheGallery(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name       string
		err        error
		wantActive bool
		wantLog    string
	}{
		{name: "working", wantActive: true},
		{name: "not set up", err: fmt.Errorf("wrapped: %w", settings.ErrInactive)},
		{name: "changed adapters", err: runtimeconfig.ErrRevalidationRequired, wantLog: "checked and activated again"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var log bytes.Buffer
			active := startupRuntimeActive(context.Background(), fakeStartupRuntimeResolver{err: test.err}, slog.New(slog.NewTextHandler(&log, nil)))
			if active != test.wantActive {
				t.Fatalf("active = %t, want %t", active, test.wantActive)
			}
			if (test.wantLog == "") != (log.Len() == 0) || !strings.Contains(log.String(), test.wantLog) {
				t.Fatalf("log = %q, want %q", log.String(), test.wantLog)
			}
		})
	}
}

func TestLoadRuntimeCredentialMaterialNamesTheMissingFile(t *testing.T) {
	t.Parallel()

	missing := filepath.Join(t.TempDir(), "credential.key")
	_, err := loadRuntimeCredentialMaterial(config.Config{CredentialKeyFile: missing, CredentialKeyID: "primary"})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error = %v, want the missing file", err)
	}
}

func TestLoadRuntimeCredentialMaterialLoadsConfiguredPreviousKey(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	activePath := filepath.Join(directory, "active.key")
	previousPath := filepath.Join(directory, "previous.key")
	manifestPath := filepath.Join(directory, "previous-keys.json")
	if err := os.WriteFile(activePath, []byte(strings.Repeat("a", 32)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(previousPath, []byte(strings.Repeat("b", 32)), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{"version":1,"keys":[{"key_id":"previous-2025","file":%q}]}`, previousPath)
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}

	keyring, err := loadRuntimeCredentialMaterial(config.Config{
		CredentialKeyFile: activePath, CredentialKeyID: "active-2026",
		CredentialPreviousKeysFile: manifestPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if keyring.ActiveKeyID() != "active-2026" || !keyring.ContainsKey("previous-2025") {
		t.Fatalf("configured keyring did not retain the previous key")
	}
	if got := keyring.PreviousKeyIDs(); len(got) != 1 || got[0] != "previous-2025" {
		t.Fatalf("PreviousKeyIDs() = %q, want [previous-2025]", got)
	}
}

func TestSemanticRuntimeResolverAcquiresCurrentSnapshotPerCall(t *testing.T) {
	t.Parallel()
	firstRegistry := new(providers.Registry)
	secondRegistry := new(providers.Registry)
	underlying := &sequenceRuntimeResolver{snapshots: []runtimeconfig.Snapshot{
		{ActivationGeneration: 1, Registry: firstRegistry},
		{ActivationGeneration: 2, Registry: secondRegistry},
	}}
	resolver := semanticRuntimeResolver{resolver: underlying}
	first, err := resolver.ResolveTextRuntime(context.Background())
	if err != nil || first.ActivationGeneration != 1 || first.Embedder != firstRegistry {
		t.Fatalf("first ResolveTextRuntime() = %+v, %v", first, err)
	}
	second, err := resolver.ResolveTextRuntime(context.Background())
	if err != nil || second.ActivationGeneration != 2 || second.Embedder != secondRegistry {
		t.Fatalf("second ResolveTextRuntime() = %+v, %v", second, err)
	}
	if underlying.calls != 2 {
		t.Fatalf("underlying resolver calls = %d, want 2", underlying.calls)
	}
}

func TestProbeSupervisorTreatsInactiveRuntimeAsIdle(t *testing.T) {
	t.Parallel()
	repository := &fakeEmbeddingProbeRepository{}
	resolver := fakeStartupRuntimeResolver{err: settings.ErrInactive}
	if err := probeEmbeddingProviders(context.Background(), repository, resolver,
		slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("probeEmbeddingProviders(inactive) error = %v", err)
	}
	if repository.listCalls != 0 || repository.recordCalls != 0 {
		t.Fatalf("inactive probe touched repository: list %d record %d",
			repository.listCalls, repository.recordCalls)
	}
}

func TestRunSourceWiresCredentialAndRuntimeSettingsAuthority(t *testing.T) {
	t.Parallel()

	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate app test source")
	}
	source, err := os.ReadFile(filepath.Join(filepath.Dir(filename), "run.go"))
	if err != nil {
		t.Fatalf("read run.go: %v", err)
	}
	for _, forbidden := range []string{"identity.LoadCredentialCipher(", "identity.NewCredentialKeyring("} {
		if strings.Contains(string(source), forbidden) {
			t.Errorf("run.go retains active-only credential construction %q", forbidden)
		}
	}
	if count := strings.Count(string(source), "identity.LoadCredentialKeyring("); count != 1 {
		t.Errorf("credential keyring load count = %d, want exactly one", count)
	}
	for _, required := range []string{
		"cfg.CredentialPreviousKeysFile",
		"RuntimeSettings: runtimeSettingsService",
	} {
		if !strings.Contains(string(source), required) {
			t.Errorf("run.go does not wire browser runtime settings through %q", required)
		}
	}
}

func TestRunConstructsCredentialAuthorityBeforeRuntimeConsumers(t *testing.T) {
	t.Parallel()

	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate app test source")
	}
	source, err := os.ReadFile(filepath.Join(filepath.Dir(filename), "run.go"))
	if err != nil {
		t.Fatalf("read run.go: %v", err)
	}
	contents := string(source)
	for _, call := range []string{
		"identity.LoadCredentialKeyring(",
		"jobs.New(pool, jobs.Options{})",
		"credentialkeys.NewService(",
		"credentialKeyAuthority.Synchronize(synchronizeContext)",
	} {
		if count := strings.Count(contents, call); count != 1 {
			t.Fatalf("%s count = %d, want exactly one", call, count)
		}
	}
	if strings.Contains(contents, "nextcloud.NewClient(") {
		t.Fatal("run.go retains a raw Nextcloud client construction")
	}
	if count := strings.Count(contents, "nextcloud.NewOriginGate("); count != 1 {
		t.Fatalf("nextcloud.NewOriginGate count = %d, want exactly one", count)
	}
	if count := strings.Count(contents, "nextcloud.NewValidationCleanupGate("); count != 1 {
		t.Fatalf("nextcloud.NewValidationCleanupGate count = %d, want exactly one", count)
	}
	assertSourceOrder(t, contents,
		"loadRuntimeCredentialMaterial(cfg)",
		"jobs.New(pool, jobs.Options{})",
		"credentialkeys.NewService(",
		"context.WithTimeout(ctx, cfg.CredentialAuthorityTimeout)",
		"credentialKeyAuthority.Synchronize(synchronizeContext)",
		"settings.NewRepository(",
		"identity.NewWithOptions(",
		"nextcloud.NewCandidateGate(pool, cfg.NextcloudRequestTimeout)",
		"nextcloud.NewValidationCleanupGate(identityRepository, cfg.NextcloudRequestTimeout)",
		"nextcloud.NewOriginValidationCoordinator(",
		"nextcloud.NewOriginGate(pool, cfg.NextcloudRequestTimeout, defaultOriginRevisionID)",
		"nextcloud.NewCoordinator(identityRepository, maintenanceOriginGate, validationCleanupGate",
		"source.NewRepository(",
		"source.NewCoordinatorWithOptions(sourceRepository, identityRepository, nextcloudOriginGate, options)",
	)
	coordinatorIndex := strings.Index(contents, "nextcloudCoordinator, clientErr = nextcloud.NewCoordinator(identityRepository, maintenanceOriginGate")
	serviceIndex := strings.Index(contents, "nextcloudService = nextcloudCoordinator")
	if coordinatorIndex < 0 || serviceIndex < 0 {
		t.Fatal("credential cleanup coordinator or normal Nextcloud service wiring is missing")
	}
	activeStart := strings.LastIndex(contents[:serviceIndex], "if nextcloudRuntime.Active {")
	if activeStart <= coordinatorIndex {
		t.Fatal("credential cleanup coordinator must initialize before the active-bootstrap API binding")
	}
	if !strings.Contains(contents[activeStart:serviceIndex], "nextcloudOriginGate = maintenanceOriginGate") {
		t.Fatal("normal Nextcloud origin and service bindings must remain conditional on active bootstrap")
	}
}

type fakeStartupRuntimeResolver struct {
	snapshot runtimeconfig.Snapshot
	err      error
}

type fakePlacesResultScopeCleaner struct {
	calls   chan context.Context
	errors  []error
	deleted []int
	index   int
}

type fakeSearchResultScopeCleaner struct {
	calls   chan context.Context
	errors  []error
	deleted []int
	index   int
}

type fakeManagedPurgeConfirmationCleaner struct {
	calls   chan context.Context
	errors  []error
	deleted []int
	index   int
}

func (cleaner *fakeSearchResultScopeCleaner) CleanupExpiredResultScopes(ctx context.Context, _ int) (int, error) {
	cleaner.calls <- ctx
	index := cleaner.index
	cleaner.index++
	if index >= len(cleaner.errors) {
		return 0, nil
	}
	return cleaner.deleted[index], cleaner.errors[index]
}

func (cleaner *fakePlacesResultScopeCleaner) CleanupExpiredResultScopes(ctx context.Context, _ int) (int, error) {
	cleaner.calls <- ctx
	index := cleaner.index
	cleaner.index++
	if index >= len(cleaner.errors) {
		return 0, nil
	}
	return cleaner.deleted[index], cleaner.errors[index]
}

func (cleaner *fakeManagedPurgeConfirmationCleaner) CleanupExpiredConfirmations(ctx context.Context, _ int) (int, error) {
	cleaner.calls <- ctx
	index := cleaner.index
	cleaner.index++
	if index >= len(cleaner.errors) {
		return 0, nil
	}
	return cleaner.deleted[index], cleaner.errors[index]
}

func assertSourceOrder(t *testing.T, source string, calls ...string) {
	t.Helper()
	from := 0
	for _, call := range calls {
		index := strings.Index(source[from:], call)
		if index < 0 {
			t.Fatalf("source does not contain %q", call)
		}
		from += index + len(call)
	}
}

func (resolver fakeStartupRuntimeResolver) Resolve(context.Context) (runtimeconfig.Snapshot, error) {
	return resolver.snapshot, resolver.err
}

type sequenceRuntimeResolver struct {
	snapshots []runtimeconfig.Snapshot
	calls     int
}

func (resolver *sequenceRuntimeResolver) Resolve(context.Context) (runtimeconfig.Snapshot, error) {
	if resolver.calls >= len(resolver.snapshots) {
		return runtimeconfig.Snapshot{}, errors.New("unexpected runtime resolution")
	}
	snapshot := resolver.snapshots[resolver.calls]
	resolver.calls++
	return snapshot, nil
}

type fakeEmbeddingProbeRepository struct {
	listCalls   int
	recordCalls int
}

func (repository *fakeEmbeddingProbeRepository) ListSpaces(context.Context) ([]search.Space, error) {
	repository.listCalls++
	return nil, nil
}

func (repository *fakeEmbeddingProbeRepository) RecordSpaceProbe(context.Context, int64,
	string, string, string, bool,
) error {
	repository.recordCalls++
	return nil
}

type finitePreparationLoopStub struct {
	cancel                 context.CancelFunc
	background, refinement int
}

func (s *finitePreparationLoopStub) ReconcileBackgroundPregeneration(context.Context, int) error {
	s.background++
	return errors.New("private diagnostic")
}
func (s *finitePreparationLoopStub) ReconcileDerivativePreparationRefinement(_ context.Context, limit int) error {
	if limit != 256 {
		panic("unbounded refinement pass")
	}
	s.refinement++
	s.cancel()
	return nil
}
func TestExistingBackgroundLoopReconcilesFinitePreparationAtStartup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stub := &finitePreparationLoopStub{cancel: cancel}
	runBackgroundPregenerationReconcileLoop(ctx, stub, time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if stub.background != 1 || stub.refinement != 1 {
		t.Fatalf("passes background=%d refinement=%d", stub.background, stub.refinement)
	}
}
