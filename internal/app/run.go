// Package app wires Carlina Gallery's process dependencies and lifecycle.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/aisettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
	"github.com/lukaszliniewicz/carlina-gallery/internal/api"
	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/capturedate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/capturetime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/encryptionkey"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/librarypreferences"
	"github.com/lukaszliniewicz/carlina-gallery/internal/locationauthority"
	"github.com/lukaszliniewicz/carlina-gallery/internal/managedpurge"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mapsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photosurfacepreferences"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
	"github.com/lukaszliniewicz/carlina-gallery/internal/preferences"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/readiness"
	"github.com/lukaszliniewicz/carlina-gallery/internal/retention"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/smartalbums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/upload"
)

// Run starts galleryd and blocks until the context is cancelled or the HTTP
// server fails. Cancellation triggers a bounded graceful shutdown.
func Run(ctx context.Context, cfg config.Config, build buildinfo.Info, logger *slog.Logger) error {
	if cfg.ObservabilityAddress != "" {
		registry, err := observability.New("api")
		if err != nil {
			return err
		}
		shutdown, err := observability.StartServer(ctx, cfg.ObservabilityAddress, registry, cfg.ObservabilityProfiling)
		if err != nil {
			return err
		}
		defer shutdown()
		ctx = observability.WithRegistry(ctx, registry)
	}
	derivativeStore, err := storage.NewLocalStore(cfg.DerivativeStoreKey, cfg.DerivativeDirectory)
	if err != nil {
		return fmt.Errorf("prepare derivative store: %w", err)
	}
	browserStores := []storage.ObjectStore{derivativeStore}
	var managedOriginalStore storage.ObjectStore
	if cfg.ManagedOriginalDirectory != "" {
		originalStore, storeErr := storage.NewLocalStore(cfg.ManagedOriginalStoreKey, cfg.ManagedOriginalDirectory)
		if storeErr != nil {
			return fmt.Errorf("prepare managed-original store: %w", storeErr)
		}
		managedOriginalStore = originalStore
		browserStores = append(browserStores, originalStore)
	}
	localRoots, err := source.OpenServerFolders(cfg.PhotoDirectory, cfg.LocalSourceRootsFile,
		source.LocalRootOptions{},
		cfg.ManagedOriginalDirectory, cfg.DerivativeDirectory)
	if err != nil {
		return fmt.Errorf("load local read-only source roots: %w", err)
	}
	defer localRoots.Close() //nolint:errcheck

	var databaseProbe readiness.DatabasePinger
	var mapSettings api.MapSettings
	var placesService places.ViewportService
	var placesFilmstripService places.FilmstripService
	var placesFilmstripPool api.PlacesFilmstripTransactionPool
	var placesFilmstripCatalog api.PlacesFilmstripTimelineCatalog
	var placesResultService places.ResultScopeService
	var placesResultScopes api.PlacesResultScopeResolver
	var placesResultPool api.PlacesResultTransactionPool
	var placesResultCatalog api.PlacesResultTimelineCatalog
	var identityService identity.Service
	var firstAdministratorService api.FirstAdministratorService
	var administrationService identity.AdministrationService
	var onboardingService identity.OnboardingService
	var nextcloudSettings api.NextcloudSettings
	var nextcloudService nextcloud.Service
	var nextcloudCoordinator *nextcloud.Coordinator
	var sourceService source.Service
	var galleryService catalog.GalleryService
	var analysisService analysis.Service
	var directAnalysisService analysis.DirectService
	var semanticSearchService search.QueryService
	var searchResultService search.ResultScopeService
	var searchResultScopes api.SearchResultScopeResolver
	var searchResultPool api.SearchResultTransactionPool
	var searchResultCatalog api.SearchResultTimelineCatalog
	var embeddingAdministration search.AdministrationService
	var aiSettings *aisettings.Service
	var uploadService upload.Service
	var captureTimezoneService capturetime.Service
	var captureDateService capturedate.Service
	var locationAuthorityService locationauthority.Service
	var candidateBackfillService catalog.CandidateBackfillService
	var backgroundPregenerationService catalog.BackgroundPregenerationService
	var reviewPregenerationService catalog.ReviewPregenerationService
	var tagsService tags.Service
	var albumsService albums.Service
	var smartAlbumsService smartalbums.Service
	var preferencesService preferences.Service
	var libraryPreferencesService librarypreferences.Service
	var photoSurfacePreferencesService photosurfacepreferences.Service
	var retentionService retention.Service
	var derivativePolicyService derivativepolicy.Service
	var managedPurgeService managedpurge.Service
	var sourceMutationService sourcemutation.Service
	var managedUploadIngestor *catalog.Ingestor
	var importSettings api.ImportSettings
	if cfg.DatabaseURL != "" {
		databaseContext, cancel := context.WithTimeout(ctx, cfg.DatabaseConnect)
		pool, err := database.Open(databaseContext, cfg.DatabaseURL, database.PoolSettings{
			MaxConnections: cfg.DatabaseMaxConns,
			MinConnections: cfg.DatabaseMinConns,
			ConnectTimeout: cfg.DatabaseConnect,
		})
		cancel()
		if err != nil {
			return fmt.Errorf("open database: %w", err)
		}
		defer pool.Close()

		preflightContext, preflightCancel := context.WithTimeout(ctx, cfg.DatabaseConnect)
		err = database.RequireCurrent(preflightContext, pool)
		preflightCancel()
		if err != nil {
			return fmt.Errorf("database preflight: %w", err)
		}
		settingRecords := settings.NewRecords(pool)
		mapSettings = mapsettings.New(settingRecords)
		importSettings = importsettings.New(settingRecords)
		captureTimezoneResolver, resolverErr := capturetime.NewProductionResolver()
		if resolverErr != nil {
			return fmt.Errorf("prepare capture timezone resolver: %w", resolverErr)
		}
		credentialCipher, credentialErr := encryptionkey.Load(ctx, pool, cfg.CredentialKeyFile)
		if credentialErr != nil {
			return credentialErr
		}
		jobRepository, jobsErr := jobs.New(pool, jobs.Options{})
		if jobsErr != nil {
			return fmt.Errorf("prepare job repository: %w", jobsErr)
		}
		sourceMutationRepository, sourceMutationErr := sourcemutation.NewRepository(pool, jobRepository)
		if sourceMutationErr != nil {
			return fmt.Errorf("prepare source mutation repository: %w", sourceMutationErr)
		}
		sourceMutationService = sourceMutationRepository
		captureTimezoneRepository, captureTimezoneErr := capturetime.NewRepository(pool, captureTimezoneResolver, jobRepository)
		if captureTimezoneErr != nil {
			return fmt.Errorf("prepare capture timezone policy repository: %w", captureTimezoneErr)
		}
		captureTimezoneService = captureTimezoneRepository
		captureDateRepository, captureDateErr := capturedate.NewRepository(pool)
		if captureDateErr != nil {
			return fmt.Errorf("prepare capture date correction repository: %w", captureDateErr)
		}
		captureDateService = captureDateRepository
		locationAuthorityRepository, locationAuthorityErr := locationauthority.NewRepository(pool)
		if locationAuthorityErr != nil {
			return fmt.Errorf("prepare location authority repository: %w", locationAuthorityErr)
		}
		locationAuthorityService = locationAuthorityRepository
		tagsRepository, tagsErr := tags.NewRepository(pool)
		if tagsErr != nil {
			return fmt.Errorf("prepare taxonomy and user tags repository: %w", tagsErr)
		}
		tagsService = tagsRepository
		albumsRepository, albumsErr := albums.NewRepository(pool)
		if albumsErr != nil {
			return fmt.Errorf("prepare albums repository: %w", albumsErr)
		}
		albumsService = albumsRepository
		preferencesRepository, preferencesErr := preferences.NewRepository(pool)
		if preferencesErr != nil {
			return fmt.Errorf("prepare preferences repository: %w", preferencesErr)
		}
		preferencesService = preferencesRepository
		libraryPreferencesRepository, libraryPreferencesErr := librarypreferences.NewRepository(pool)
		if libraryPreferencesErr != nil {
			return fmt.Errorf("prepare library preferences repository: %w", libraryPreferencesErr)
		}
		libraryPreferencesService = libraryPreferencesRepository
		photoSurfacePreferencesRepository, photoSurfacePreferencesErr := photosurfacepreferences.NewRepository(pool)
		if photoSurfacePreferencesErr != nil {
			return fmt.Errorf("prepare photo surface preferences repository: %w", photoSurfacePreferencesErr)
		}
		photoSurfacePreferencesService = photoSurfacePreferencesRepository
		databaseProbe = database.HealthProbe{Pool: pool, Timeout: cfg.DatabaseHealth}
		browserCatalog, catalogErr := catalog.NewBrowserCatalog(pool, browserStores)
		if catalogErr != nil {
			return fmt.Errorf("prepare browser catalog: %w", catalogErr)
		}
		galleryService = browserCatalog
		analysisRepository, analysisErr := analysis.NewRepository(pool)
		if analysisErr != nil {
			return fmt.Errorf("prepare analysis repository: %w", analysisErr)
		}
		analysisService, analysisErr = analysis.NewService(analysisRepository, browserCatalog)
		if analysisErr != nil {
			return fmt.Errorf("prepare analysis service: %w", analysisErr)
		}
		smartAlbumsRepository, smartAlbumsErr := smartalbums.NewRepositoryWithCatalog(pool, browserCatalog)
		if smartAlbumsErr != nil {
			return fmt.Errorf("prepare smart albums catalog projection: %w", smartAlbumsErr)
		}
		smartAlbumsService = smartAlbumsRepository
		catalogRepository, repositoryErr := catalog.New(pool)
		if repositoryErr != nil {
			return fmt.Errorf("prepare catalog repository: %w", repositoryErr)
		}
		candidateBackfillService = catalogRepository
		backgroundPregenerationService = catalogRepository
		reviewPregenerationService = browserCatalog
		if managedOriginalStore != nil {
			managedIngestor, ingestorErr := catalog.NewIngestor(catalogRepository, managedOriginalStore)
			if ingestorErr != nil {
				return fmt.Errorf("prepare browser upload ingestor: %w", ingestorErr)
			}
			managedUploadIngestor = managedIngestor
		}
		placesRepository, repositoryErr := places.New(pool)
		if repositoryErr != nil {
			return fmt.Errorf("prepare Places repository: %w", repositoryErr)
		}
		placesService = placesRepository
		placesFilmstripService = placesRepository
		placesFilmstripPool = pool
		passwordHasher, hasherErr := identity.NewArgon2idHasher(identity.DefaultArgon2Parameters())
		if hasherErr != nil {
			return fmt.Errorf("prepare password hasher: %w", hasherErr)
		}
		identityRepository, identityErr := identity.NewWithOptions(pool, passwordHasher, identity.SessionPolicy{
			IdleTimeout: cfg.AuthSessionIdle, AbsoluteTimeout: cfg.AuthSessionAbsolute,
			MapFilterTTL: cfg.AuthMapFilterTTL, LoginFailureLimit: int(cfg.AuthLoginFailureLimit),
			LoginLockDuration: cfg.AuthLoginLockDuration, PasswordConcurrency: int(cfg.AuthPasswordConcurrency),
		}, identity.RepositoryOptions{
			CredentialCipher:        credentialCipher,
			ManagedOriginalStoreKey: cfg.ManagedOriginalStoreKey,
			DerivativeStoreKey:      cfg.DerivativeStoreKey,
		})
		if identityErr != nil {
			return fmt.Errorf("prepare identity repository: %w", identityErr)
		}
		identityService = identityRepository
		firstAdministratorService = identityRepository
		administrationService = identityRepository
		onboardingService = identityRepository
		retentionRepository, retentionErr := retention.NewRepository(pool)
		if retentionErr != nil {
			return fmt.Errorf("prepare retention repository: %w", retentionErr)
		}
		retentionService = retentionRepository
		derivativePolicyRepository, derivativePolicyErr := derivativepolicy.NewRepository(pool)
		if derivativePolicyErr != nil {
			return fmt.Errorf("prepare derivative policy repository: %w", derivativePolicyErr)
		}
		derivativePolicyService = derivativePolicyRepository
		managedPurgeRepository, managedPurgeErr := managedpurge.New(pool, jobRepository)
		if managedPurgeErr != nil {
			return fmt.Errorf("prepare managed purge repository: %w", managedPurgeErr)
		}
		managedPurgeService = managedPurgeRepository
		placesResultRepository, placesResultErr := places.NewResultRepository(pool, identityRepository)
		if placesResultErr != nil {
			return fmt.Errorf("prepare Places result repository: %w", placesResultErr)
		}
		placesResultService = placesResultRepository
		placesResultScopes = placesResultRepository
		placesResultPool = pool
		placesResultCatalog = browserCatalog
		placesFilmstripCatalog = browserCatalog
		searchRepository, searchErr := search.NewRepository(pool, jobRepository)
		if searchErr != nil {
			return fmt.Errorf("prepare semantic-search repository: %w", searchErr)
		}
		aiSettings = aisettings.New(pool, credentialCipher, searchRepository)
		// Settings that cannot be used must not keep the gallery from starting: an
		// administrator can put them right in the running app.
		if _, err := aiSettings.Registry(ctx); err != nil {
			logger.Error("search by meaning is off because its settings cannot be used", "error", err)
		}
		// Health is intentionally fail-closed across an API-process restart. The
		// checks run asynchronously so a slow provider cannot delay the listener.
		if searchErr = searchRepository.MarkSpacesUnverified(ctx); searchErr != nil {
			return fmt.Errorf("reset embedding provider health: %w", searchErr)
		}
		directAnalysisService, analysisErr = analysis.NewDirectService(analysisRepository, analysisService, aiSettings, logger)
		if analysisErr != nil {
			return fmt.Errorf("prepare direct analysis service: %w", analysisErr)
		}
		semanticSearchService, searchErr = search.NewService(searchRepository, aiSettings)
		if searchErr != nil {
			return fmt.Errorf("prepare semantic-search service: %w", searchErr)
		}
		resultRepository, resultErr := search.NewResultScopeRepository(pool, searchRepository, aiSettings)
		if resultErr != nil {
			return fmt.Errorf("prepare Search result repository: %w", resultErr)
		}
		searchResultService = resultRepository
		searchResultScopes = resultRepository
		searchResultPool = pool
		searchResultCatalog = browserCatalog
		embeddingAdministration = searchRepository
		chosenNextcloud := nextcloudsettings.New(settingRecords, identityRepository)
		nextcloudSettings = chosenNextcloud
		nextcloudServers, nextcloudErr := nextcloud.NewServers(chosenNextcloud, cfg.NextcloudRequestTimeout)
		if nextcloudErr != nil {
			return fmt.Errorf("prepare Nextcloud connection: %w", nextcloudErr)
		}
		defer nextcloudServers.Close()
		nextcloudCoordinator, nextcloudErr = nextcloud.NewCoordinator(identityRepository, nextcloudServers, logger,
			int(cfg.NextcloudConcurrency))
		if nextcloudErr != nil {
			return fmt.Errorf("prepare Nextcloud coordinator: %w", nextcloudErr)
		}
		nextcloudService = nextcloudCoordinator
		sourceRepository, sourceErr := source.NewRepository(pool)
		if sourceErr != nil {
			return fmt.Errorf("prepare source repository: %w", sourceErr)
		}
		// Synchronize even when this API instance has no configured roots. A
		// restart after manifest removal must hide existing local cache entries.
		if sourceErr := sourceRepository.SyncLocalRootRuntime(ctx, localRoots); sourceErr != nil {
			return fmt.Errorf("synchronize local source root runtime: %w", sourceErr)
		}
		options := source.CoordinatorOptions{
			RemoteConcurrency: int(cfg.NextcloudConcurrency), ImportLimits: importSettings,
			OriginalTimeout: cfg.SourceOriginalTimeout, LocalRoots: localRoots,
			LocalOriginalSpoolDirectory: cfg.DerivativeDirectory,
		}
		sourceCoordinator, sourceErr := source.NewCoordinatorWithOptions(sourceRepository, identityRepository, nextcloudServers, options)
		if sourceErr != nil {
			return fmt.Errorf("prepare source coordinator: %w", sourceErr)
		}
		sourceService = sourceCoordinator
		if managedUploadIngestor != nil {
			spoolRoot, absoluteErr := filepath.Abs(cfg.BrowserUploadSpoolDirectory)
			if absoluteErr != nil {
				return fmt.Errorf("prepare browser upload spool reference: %w", absoluteErr)
			}
			spool, spoolErr := upload.NewSpool(spoolRoot)
			if spoolErr != nil {
				return fmt.Errorf("prepare browser upload spool: %w", spoolErr)
			}
			uploadRepository, uploadErr := upload.NewWithOptions(pool, managedUploadIngestor, upload.Options{
				Nextcloud: sourceCoordinator, Spool: spool,
				ChunkThreshold: cfg.BrowserUploadChunkThreshold,
			})
			if uploadErr != nil {
				return fmt.Errorf("prepare browser upload service: %w", uploadErr)
			}
			uploadService = uploadRepository
		}
	}
	if nextcloudCoordinator != nil {
		cleanupContext, cleanupCancel := context.WithCancel(context.Background())
		cleanupDone := make(chan struct{})
		go func() {
			defer close(cleanupDone)
			nextcloudCoordinator.RunCredentialCleanup(cleanupContext, cfg.NextcloudCleanupInterval)
		}()
		defer func() {
			cleanupCancel()
			<-cleanupDone
		}()
	}
	if placesResultService != nil {
		resultCleanupContext, resultCleanupCancel := context.WithCancel(context.Background())
		resultCleanupDone := make(chan struct{})
		go func() {
			defer close(resultCleanupDone)
			runPlacesResultCleanupLoop(resultCleanupContext, placesResultService, time.Minute, logger)
		}()
		defer func() {
			resultCleanupCancel()
			<-resultCleanupDone
		}()
	}
	if directAnalysisService != nil {
		workerContext, workerCancel := context.WithCancel(ctx)
		workerDone := make(chan struct{})
		go func() {
			defer close(workerDone)
			if err := directAnalysisService.RunWorker(workerContext, "gallery-vertex-direct"); err != nil && !errors.Is(err, context.Canceled) {
				logger.Error("visual analysis worker stopped", "error", err)
			}
		}()
		defer func() { workerCancel(); <-workerDone }()
	}
	if searchResultService != nil {
		resultCleanupContext, resultCleanupCancel := context.WithCancel(context.Background())
		resultCleanupDone := make(chan struct{})
		go func() {
			defer close(resultCleanupDone)
			runSearchResultCleanupLoop(resultCleanupContext, searchResultService, time.Minute, logger)
		}()
		defer func() {
			resultCleanupCancel()
			<-resultCleanupDone
		}()
	}
	if managedPurgeService != nil {
		purgeCleanupContext, purgeCleanupCancel := context.WithCancel(context.Background())
		purgeCleanupDone := make(chan struct{})
		go func() {
			defer close(purgeCleanupDone)
			runManagedPurgeCleanupLoop(purgeCleanupContext, managedPurgeService, time.Minute, logger)
		}()
		defer func() {
			purgeCleanupCancel()
			<-purgeCleanupDone
		}()
	}
	if aiSettings != nil {
		probeContext, probeCancel := context.WithCancel(context.Background())
		probeDone := make(chan struct{})
		go func() {
			defer close(probeDone)
			runAIProviderChecks(probeContext, aiSettings, cfg.EmbeddingProbeInterval, logger)
		}()
		defer func() {
			probeCancel()
			<-probeDone
		}()
	}
	if cleaner, ok := reviewPregenerationService.(interface {
		CleanupReviewPregeneration(context.Context, int) error
	}); ok {
		cleanupContext, cleanupCancel := context.WithCancel(context.Background())
		cleanupDone := make(chan struct{})
		go func() {
			defer close(cleanupDone)
			runReviewPregenerationCleanupLoop(cleanupContext, cleaner, time.Minute, logger)
		}()
		defer func() { cleanupCancel(); <-cleanupDone }()
	}
	if reconciler, ok := backgroundPregenerationService.(interface {
		ReconcileBackgroundPregeneration(context.Context, int) error
	}); ok {
		reconcileContext, reconcileCancel := context.WithCancel(context.Background())
		reconcileDone := make(chan struct{})
		go func() {
			defer close(reconcileDone)
			runBackgroundPregenerationReconcileLoop(reconcileContext, reconciler, time.Minute, logger)
		}()
		defer func() { reconcileCancel(); <-reconcileDone }()
	}

	listener, err := net.Listen("tcp", cfg.ListenAddress)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.ListenAddress, err)
	}
	defer listener.Close()

	checker := readiness.New(cfg.DerivativeDirectory, databaseProbe)
	server := &http.Server{
		Handler: api.New(api.Dependencies{
			Analysis:       analysisService,
			DirectAnalysis: directAnalysisService,
			Config:         cfg, Build: build, Readiness: checker, MapSettings: mapSettings, Places: placesService, PlacesFilmstrip: placesFilmstripService,
			PlacesFilmstripPool: placesFilmstripPool, PlacesFilmstripCatalog: placesFilmstripCatalog, PlacesResults: placesResultService,
			PlacesResultScopes: placesResultScopes,
			PlacesResultPool:   placesResultPool, PlacesResultCatalog: placesResultCatalog,
			Identity: identityService, FirstAdministrator: firstAdministratorService, Admin: administrationService, Onboarding: onboardingService,
			Nextcloud: nextcloudService, NextcloudSettings: nextcloudSettings, ImportSettings: importSettings, Logger: logger,
			Sources:        sourceService,
			Gallery:        galleryService,
			SemanticSearch: semanticSearchService, SearchResults: searchResultService,
			SearchResultScopes: searchResultScopes, SearchResultPool: searchResultPool,
			SearchResultCatalog: searchResultCatalog, EmbeddingAdmin: embeddingAdministration,

			AISettings: aiSettings,

			Uploads:           uploadService,
			CaptureTimezone:   captureTimezoneService,
			CaptureDate:       captureDateService,
			LocationAuthority: locationAuthorityService,
			CandidateBackfill: candidateBackfillService,

			BackgroundPregeneration: backgroundPregenerationService,
			ReviewPregeneration:     reviewPregenerationService,

			Tags:               tagsService,
			Albums:             albumsService,
			SmartAlbums:        smartAlbumsService,
			Preferences:        preferencesService,
			LibraryPreferences: libraryPreferencesService,

			PhotoSurfacePreferences: photoSurfacePreferencesService,
			Retention:               retentionService,
			DerivativePolicy:        derivativePolicyService,
			ManagedPurge:            managedPurgeService,
			SourceMutation:          sourceMutationService,
		}),
		BaseContext: func(net.Listener) context.Context {
			// Keep HTTP shutdown semantics while carrying only the process registry.
			return observability.WithRegistry(context.Background(), observability.FromContext(ctx))
		},
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
	}

	serveErrors := make(chan error, 1)
	go func() {
		serveErrors <- server.Serve(listener)
	}()

	logger.Info("galleryd started",
		"address", listener.Addr().String(),
		"environment", cfg.Environment,
		"version", build.Version,
		"derivative_directory", cfg.DerivativeDirectory,
		"database_enabled", cfg.DatabaseURL != "",
		"nextcloud_enabled", nextcloudService != nil,
		"search_results_enabled", searchResultService != nil,
	)

	select {
	case err := <-serveErrors:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("serve HTTP: %w", err)
	case <-ctx.Done():
	}

	shutdownContext, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownContext); err != nil {
		return fmt.Errorf("shutdown HTTP server: %w", err)
	}

	select {
	case err := <-serveErrors:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve HTTP during shutdown: %w", err)
		}
	case <-time.After(cfg.ShutdownTimeout):
		return fmt.Errorf("HTTP server did not stop within %s", cfg.ShutdownTimeout)
	}

	logger.Info("galleryd stopped")
	return nil
}

type aiProviderChecker interface {
	CheckAll(context.Context) ([]providers.ProbeResult, error)
}

// runAIProviderChecks tries the connected providers now and then every interval.
// A provider that somebody connects in between was tested when it was saved.
func runAIProviderChecks(ctx context.Context, checker aiProviderChecker, interval time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		results, err := checker.CheckAll(ctx)
		if err != nil && ctx.Err() == nil {
			logger.Error("check the AI providers", "error", err)
		}
		for _, result := range results {
			if result.Healthy {
				logger.Debug("AI provider works", "provider", result.ProviderKey,
					"kind", result.Kind, "dimension", result.Dimension, "latency_ms", result.LatencyMS)
			} else if result.Code != "" {
				logger.Warn("AI provider does not work", "provider", result.ProviderKey,
					"kind", result.Kind, "code", result.Code, "latency_ms", result.LatencyMS)
			}
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

type placesResultScopeCleaner interface {
	CleanupExpiredResultScopes(context.Context, int) (int, error)
}

const (
	placesResultCleanupBatchSize = 256
	placesResultCleanupTimeout   = time.Minute
)

// runPlacesResultCleanupLoop performs the bounded result-scope maintenance
// pass in the gallery process. The production caller uses a one-minute
// interval so expired private selectors are drained independently of browser
// traffic; tests may supply a shorter interval deterministically.
func runPlacesResultCleanupLoop(ctx context.Context, cleaner placesResultScopeCleaner,
	interval time.Duration, logger *slog.Logger,
) {
	if cleaner == nil {
		return
	}
	if interval <= 0 {
		interval = time.Minute
	}
	runPass := func() {
		cleanupContext, cancel := context.WithTimeout(ctx, placesResultCleanupTimeout)
		deleted, err := cleaner.CleanupExpiredResultScopes(cleanupContext, placesResultCleanupBatchSize)
		cancel()
		if err != nil {
			if ctx.Err() == nil && logger != nil {
				logger.Warn("Places result scope cleanup failed", "error", err)
			}
			return
		}
		if deleted > 0 && ctx.Err() == nil && logger != nil {
			logger.Info("Places result scopes expired", "count", deleted)
		}
	}
	runPass()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runPass()
		}
	}
}

type searchResultScopeCleaner interface {
	CleanupExpiredResultScopes(context.Context, int) (int, error)
}

type managedPurgeConfirmationCleaner interface {
	CleanupExpiredConfirmations(context.Context, int) (int, error)
}

type reviewPregenerationCleaner interface {
	CleanupReviewPregeneration(context.Context, int) error
}

type backgroundPregenerationReconciler interface {
	ReconcileBackgroundPregeneration(context.Context, int) error
}

func runBackgroundPregenerationReconcileLoop(ctx context.Context, reconciler backgroundPregenerationReconciler, interval time.Duration, logger *slog.Logger) {
	if interval <= 0 {
		interval = time.Minute
	}
	run := func() {
		pass, cancel := context.WithTimeout(ctx, time.Minute)
		err := reconciler.ReconcileBackgroundPregeneration(pass, 256)
		cancel()
		if err != nil && ctx.Err() == nil && logger != nil {
			logger.Warn("background pre-generation reconciliation failed", "error", err)
		}
	}
	run()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

func runReviewPregenerationCleanupLoop(ctx context.Context, cleaner reviewPregenerationCleaner, interval time.Duration, logger *slog.Logger) {
	if interval <= 0 {
		interval = time.Minute
	}
	run := func() {
		pass, cancel := context.WithTimeout(ctx, time.Minute)
		err := cleaner.CleanupReviewPregeneration(pass, 256)
		cancel()
		if err != nil && ctx.Err() == nil && logger != nil {
			logger.Warn("Review pre-generation cleanup failed", "error", err)
		}
	}
	run()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

const managedPurgeCleanupBatchSize = 256

// runSearchResultCleanupLoop drains expired private Search result scopes in
// bounded batches. Search result scopes are created only with an active
// embedding runtime, so the loop is started only when that service is wired.
func runSearchResultCleanupLoop(ctx context.Context, cleaner searchResultScopeCleaner,
	interval time.Duration, logger *slog.Logger,
) {
	if cleaner == nil {
		return
	}
	if interval <= 0 {
		interval = time.Minute
	}
	runPass := func() {
		cleanupContext, cancel := context.WithTimeout(ctx, placesResultCleanupTimeout)
		deleted, err := cleaner.CleanupExpiredResultScopes(cleanupContext, placesResultCleanupBatchSize)
		cancel()
		if err != nil {
			if ctx.Err() == nil && logger != nil {
				logger.Warn("Search result scope cleanup failed", "error", err)
			}
			return
		}
		if deleted > 0 && ctx.Err() == nil && logger != nil {
			logger.Info("Search result scopes expired", "count", deleted)
		}
	}
	runPass()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runPass()
		}
	}
}

// runManagedPurgeCleanupLoop performs bounded best-effort confirmation cleanup
// in the ordinary process maintenance cadence. It never handles purge jobs or
// touches managed-original bytes.
func runManagedPurgeCleanupLoop(ctx context.Context, cleaner managedPurgeConfirmationCleaner,
	interval time.Duration, logger *slog.Logger,
) {
	if cleaner == nil {
		return
	}
	if interval <= 0 {
		interval = time.Minute
	}
	runPass := func() {
		cleanupContext, cancel := context.WithTimeout(ctx, placesResultCleanupTimeout)
		cleaned, err := cleaner.CleanupExpiredConfirmations(cleanupContext, managedPurgeCleanupBatchSize)
		cancel()
		if err != nil {
			if ctx.Err() == nil && logger != nil {
				logger.Warn("managed purge confirmation cleanup failed", "error", err)
			}
			return
		}
		if cleaned > 0 && ctx.Err() == nil && logger != nil {
			logger.Info("managed purge confirmations expired", "count", cleaned)
		}
	}
	runPass()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runPass()
		}
	}
}
