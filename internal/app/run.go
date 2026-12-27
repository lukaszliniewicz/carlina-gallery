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

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
	"github.com/lukaszliniewicz/carlina-gallery/internal/api"
	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/capturedate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/capturetime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/deliverytelemetry"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativecache"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativewarming"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/librarypreferences"
	"github.com/lukaszliniewicz/carlina-gallery/internal/locationauthority"
	"github.com/lukaszliniewicz/carlina-gallery/internal/managedpurge"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mapruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photosurfacepreferences"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
	"github.com/lukaszliniewicz/carlina-gallery/internal/preferences"
	"github.com/lukaszliniewicz/carlina-gallery/internal/readiness"
	"github.com/lukaszliniewicz/carlina-gallery/internal/retention"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimeconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/smartalbums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourceconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/upload"
	"golang.org/x/sync/errgroup"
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
	localRoots, err := source.LoadLocalRootsWithOptions(cfg.LocalSourceRootsFile,
		source.LocalRootOptions{MaximumFileBytes: cfg.SourceOriginalMaxBytes},
		cfg.ManagedOriginalDirectory, cfg.DerivativeDirectory)
	if err != nil {
		return fmt.Errorf("load local read-only source roots: %w", err)
	}
	defer localRoots.Close() //nolint:errcheck
	cacheMaxEntry := cfg.DerivativeRAMCacheMaxEntryBytes
	// A few direct app tests intentionally use a zero-value Config rather than
	// Config.Load. Treat the all-zero cache shape as the documented disabled
	// setting while keeping a nonzero invalid max-entry closed in normal config.
	if cfg.DerivativeRAMCacheBytes == 0 && cacheMaxEntry == 0 {
		cacheMaxEntry = config.DefaultDerivativeRAMCacheMaxEntryBytes
	}
	derivativeRAMCache, err := derivativecache.New(cfg.DerivativeRAMCacheBytes, cacheMaxEntry)
	if err != nil {
		return fmt.Errorf("prepare derivative RAM cache: %w", err)
	}

	var databaseProbe readiness.DatabasePinger
	var mapRuntimeService api.MapRuntimeService
	var mapRuntimeAdminService api.MapRuntimeAdminService
	var mapRuntimeValidationService api.MapRuntimeValidationService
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
	var nextcloudService nextcloud.Service
	var nextcloudOriginRepository *nextcloudorigin.Repository
	var nextcloudOriginService api.NextcloudOriginAdminService
	var nextcloudOriginValidationService api.NextcloudOriginValidationService
	var nextcloudOriginActivationService api.NextcloudOriginActivationService
	var nextcloudCoordinator *nextcloud.Coordinator
	var originValidationCoordinator *nextcloud.OriginValidationCoordinator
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
	var embeddingRepository *search.Repository
	var embeddingRuntimeResolver *runtimeconfig.Resolver
	var runtimeSettingsService *runtimeconfig.Service
	var uploadService upload.Service
	var captureTimezoneService capturetime.Service
	var captureDateService capturedate.Service
	var locationAuthorityService locationauthority.Service
	var candidateBackfillService catalog.CandidateBackfillService
	var derivativePreparationService catalog.DerivativePreparationService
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
	var mediaRuntimeService api.MediaRuntimeStatusService
	var managedUploadIngestor *catalog.Ingestor
	var derivativeWarming *derivativewarming.Service
	var nextcloudOriginGate *nextcloud.OriginGate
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
		mapRuntimeRepository, mapRuntimeErr := mapruntime.NewRepository(pool)
		if mapRuntimeErr != nil {
			return fmt.Errorf("prepare map runtime authority: %w", mapRuntimeErr)
		}
		mapRuntimeService = mapRuntimeRepository
		mapRuntimeAdminService = mapRuntimeRepository
		if cfg.PublicURL != "" {
			mapRuntimeValidator, validatorErr := mapruntime.NewValidator(mapRuntimeRepository, cfg.PublicURL)
			if validatorErr != nil {
				return fmt.Errorf("prepare map runtime validator: %w", validatorErr)
			}
			mapRuntimeValidationService = mapRuntimeValidator
		}
		nextcloudOriginRepository = nextcloudorigin.NewRepository(pool)
		nextcloudOriginService = nextcloudOriginRepository
		captureTimezoneResolver, resolverErr := capturetime.NewProductionResolver()
		if resolverErr != nil {
			return fmt.Errorf("prepare capture timezone resolver: %w", resolverErr)
		}
		nextcloudRuntime, runtimeErr := sourceconfig.ReadSupported(ctx, pool, cfg.NextcloudURL)
		if runtimeErr != nil {
			return fmt.Errorf("resolve Nextcloud runtime authority: %w", runtimeErr)
		}
		credentialKeyring, credentialErr := loadRuntimeCredentialMaterial(cfg)
		if credentialErr != nil {
			return fmt.Errorf("prepare runtime credential material: %w", credentialErr)
		}
		jobRepository, jobsErr := jobs.New(pool, jobs.Options{})
		if jobsErr != nil {
			return fmt.Errorf("prepare credential key authority: %w", jobsErr)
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
		credentialKeyAuthority, authorityErr := credentialkeys.NewService(pool, jobRepository, credentialKeyring)
		if authorityErr != nil {
			return fmt.Errorf("prepare credential key authority: %w", authorityErr)
		}
		// This is the ordinary startup barrier. A future protected rotation flow
		// must use its dedicated authority mutation sequence instead of attempting
		// to synchronize a newly configured active key through normal startup.
		synchronizeContext, synchronizeCancel := context.WithTimeout(ctx, cfg.CredentialAuthorityTimeout)
		authorityErr = credentialKeyAuthority.Synchronize(synchronizeContext)
		synchronizeCancel()
		if authorityErr != nil {
			return fmt.Errorf("synchronize credential key authority: %w", authorityErr)
		}
		settingsRepository, settingsErr := settings.NewRepository(pool, credentialKeyring)
		if settingsErr != nil {
			return fmt.Errorf("prepare runtime settings repository: %w", settingsErr)
		}
		runtimeResolver, resolverErr := runtimeconfig.NewResolver(settingsRepository, runtimeconfig.AdapterContract)
		if resolverErr != nil {
			return fmt.Errorf("prepare active embedding runtime: %w", resolverErr)
		}
		semanticRuntimeActive := startupRuntimeActive(ctx, runtimeResolver, logger)
		databaseProbe = database.HealthProbe{Pool: pool, Timeout: cfg.DatabaseHealth}
		browserCatalog, catalogErr := catalog.NewBrowserCatalogWithOptions(pool, browserStores, catalog.BrowserCatalogOptions{
			DerivativeCache: derivativeRAMCache,
		})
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
		directAnalysisService, analysisErr = analysis.NewDirectService(analysisRepository, analysisService, runtimeResolver, logger)
		if analysisErr != nil {
			return fmt.Errorf("prepare direct analysis service: %w", analysisErr)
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
		derivativePreparationService = catalogRepository
		backgroundPregenerationService = catalogRepository
		reviewPregenerationService = browserCatalog
		if cfg.DerivativeRAMCacheWarming && derivativeRAMCache.Stats().Enabled {
			warming, warmingErr := derivativewarming.New(pool, derivativeRAMCache, derivativeStore, derivativewarming.Options{
				RecentWindow:      cfg.DerivativeRAMCacheWarmRecentWindow,
				ReconcileInterval: cfg.DerivativeRAMCacheWarmReconcileInterval,
				DatabaseURL:       cfg.DatabaseURL,
			}, logger)
			if warmingErr != nil {
				return fmt.Errorf("prepare derivative cache warming: %w", warmingErr)
			}
			derivativeWarming = warming
		}
		if managedOriginalStore != nil {
			managedIngestor, ingestorErr := catalog.NewIngestor(catalogRepository,
				managedOriginalStore, cfg.BrowserUploadMaxBytes)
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
			CredentialKeyring:       credentialKeyring,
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
		candidateGate, candidateGateErr := nextcloud.NewCandidateGate(pool, cfg.NextcloudRequestTimeout)
		if candidateGateErr != nil {
			return fmt.Errorf("prepare Nextcloud origin validation candidate gate: %w", candidateGateErr)
		}
		validationCleanupGate, candidateGateErr := nextcloud.NewValidationCleanupGate(identityRepository, cfg.NextcloudRequestTimeout)
		if candidateGateErr != nil {
			return fmt.Errorf("prepare Nextcloud validation cleanup gate: %w", candidateGateErr)
		}
		originValidationCoordinator, candidateGateErr = nextcloud.NewOriginValidationCoordinator(
			identityRepository, nextcloudOriginRepository, candidateGate, validationCleanupGate, logger, min(int(cfg.NextcloudConcurrency), 8),
		)
		if candidateGateErr != nil {
			return fmt.Errorf("prepare Nextcloud origin validation coordinator: %w", candidateGateErr)
		}
		nextcloudOriginValidationService = originValidationCoordinator
		nextcloudOriginActivationService = nextcloudOriginRepository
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
		mediaRuntimeRepository, mediaRuntimeErr := mediaruntime.NewRepository(pool)
		if mediaRuntimeErr != nil {
			return fmt.Errorf("prepare media runtime repository: %w", mediaRuntimeErr)
		}
		mediaRuntimeService = mediaRuntimeRepository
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
		runtimeSettingsService, searchErr = runtimeconfig.NewService(settingsRepository, searchRepository, runtimeconfig.AdapterContract)
		if searchErr != nil {
			return fmt.Errorf("prepare runtime settings service: %w", searchErr)
		}
		if semanticRuntimeActive {
			spaces, searchErr := searchRepository.ListSpaces(ctx)
			if searchErr != nil {
				return fmt.Errorf("list active embedding spaces: %w", searchErr)
			}
			spaceIDs := make([]string, 0, len(spaces))
			for _, space := range spaces {
				spaceIDs = append(spaceIDs, space.ID)
			}
			// Health is intentionally fail-closed across an API-process restart.
			// Remote canaries run asynchronously so a slow provider cannot delay
			// the HTTP listener.
			if searchErr = searchRepository.MarkSpacesUnverified(ctx, spaceIDs); searchErr != nil {
				return fmt.Errorf("reset embedding provider health: %w", searchErr)
			}
		}
		semanticSearchService, searchErr = search.NewService(searchRepository,
			semanticRuntimeResolver{resolver: runtimeResolver})
		if searchErr != nil {
			return fmt.Errorf("prepare semantic-search service: %w", searchErr)
		}
		embeddingRuntimeResolver = runtimeResolver
		resultRepository, resultErr := search.NewResultScopeRepository(pool, searchRepository,
			semanticRuntimeResolver{resolver: runtimeResolver})
		if resultErr != nil {
			return fmt.Errorf("prepare Search result repository: %w", resultErr)
		}
		searchResultService = resultRepository
		searchResultScopes = resultRepository
		searchResultPool = pool
		searchResultCatalog = browserCatalog
		embeddingAdministration = searchRepository
		embeddingRepository = searchRepository
		defaultOriginRevisionID := ""
		if nextcloudRuntime.Active {
			defaultOriginRevisionID = nextcloudRuntime.OriginRevisionID
		}
		maintenanceOriginGate, clientErr := nextcloud.NewOriginGate(pool, cfg.NextcloudRequestTimeout, defaultOriginRevisionID)
		if clientErr != nil {
			return fmt.Errorf("prepare Nextcloud origin gate: %w", clientErr)
		}
		defer maintenanceOriginGate.Close() //nolint:errcheck
		nextcloudCoordinator, clientErr = nextcloud.NewCoordinator(identityRepository, maintenanceOriginGate, validationCleanupGate, logger,
			int(cfg.NextcloudConcurrency))
		if clientErr != nil {
			return fmt.Errorf("prepare Nextcloud coordinator: %w", clientErr)
		}
		if nextcloudRuntime.Active {
			nextcloudOriginGate = maintenanceOriginGate
			nextcloudService = nextcloudCoordinator
		}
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
			RemoteConcurrency: int(cfg.NextcloudConcurrency), OriginalMaxBytes: cfg.SourceOriginalMaxBytes,
			OriginalTimeout: cfg.SourceOriginalTimeout, LocalRoots: localRoots,
			LocalOriginalSpoolDirectory: cfg.DerivativeDirectory,
		}
		var sourceCoordinator *source.Coordinator
		if nextcloudOriginGate != nil {
			sourceCoordinator, sourceErr = source.NewCoordinatorWithOptions(sourceRepository, identityRepository, nextcloudOriginGate, options)
		} else {
			sourceCoordinator, sourceErr = source.NewCoordinatorWithOptions(sourceRepository, nil, nil, options)
		}
		if sourceErr != nil {
			return fmt.Errorf("prepare source coordinator: %w", sourceErr)
		}
		sourceService = sourceCoordinator
		if managedUploadIngestor != nil {
			uploadOptions := upload.Options{}
			if nextcloudOriginGate != nil {
				spoolRoot, absoluteErr := filepath.Abs(cfg.BrowserUploadSpoolDirectory)
				if absoluteErr != nil {
					return fmt.Errorf("prepare browser upload spool reference: %w", absoluteErr)
				}
				spool, spoolErr := upload.NewSpool(spoolRoot)
				if spoolErr != nil {
					return fmt.Errorf("prepare browser upload spool: %w", spoolErr)
				}
				uploadOptions = upload.Options{
					Nextcloud: sourceCoordinator, Spool: spool,
					MaximumBytes: cfg.BrowserUploadMaxBytes, ChunkThreshold: cfg.BrowserUploadChunkThreshold,
				}
			}
			uploadRepository, uploadErr := upload.NewWithOptions(pool, managedUploadIngestor, uploadOptions)
			if uploadErr != nil {
				return fmt.Errorf("prepare browser upload service: %w", uploadErr)
			}
			uploadService = uploadRepository
		}
	}
	if originValidationCoordinator != nil {
		expirationContext, expirationCancel := context.WithCancel(context.Background())
		expirationDone := make(chan struct{})
		go func() {
			defer close(expirationDone)
			originValidationCoordinator.RunExpiration(expirationContext, cfg.NextcloudCleanupInterval)
		}()
		defer func() {
			expirationCancel()
			<-expirationDone
		}()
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
	if embeddingRuntimeResolver != nil && embeddingRepository != nil {
		probeContext, probeCancel := context.WithCancel(context.Background())
		probeDone := make(chan struct{})
		go func() {
			defer close(probeDone)
			runEmbeddingProbeLoop(probeContext, embeddingRepository, embeddingRuntimeResolver,
				cfg.EmbeddingProbeInterval, logger)
		}()
		defer func() {
			probeCancel()
			<-probeDone
		}()
	}
	if derivativeWarming != nil {
		warmingContext, warmingCancel := context.WithCancel(context.Background())
		warmingDone := make(chan struct{})
		go func() {
			defer close(warmingDone)
			derivativeWarming.Run(warmingContext)
		}()
		defer func() {
			warmingCancel()
			<-warmingDone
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
	deliveryTelemetryRegistry := deliverytelemetry.New(time.Now)
	server := &http.Server{
		Handler: api.New(api.Dependencies{
			Analysis:       analysisService,
			DirectAnalysis: directAnalysisService,
			Config:         cfg, Build: build, Readiness: checker, MapRuntime: mapRuntimeService, MapRuntimeAdmin: mapRuntimeAdminService, MapRuntimeValidation: mapRuntimeValidationService, Places: placesService, PlacesFilmstrip: placesFilmstripService,
			PlacesFilmstripPool: placesFilmstripPool, PlacesFilmstripCatalog: placesFilmstripCatalog, PlacesResults: placesResultService,
			PlacesResultScopes: placesResultScopes,
			PlacesResultPool:   placesResultPool, PlacesResultCatalog: placesResultCatalog,
			Identity: identityService, FirstAdministrator: firstAdministratorService, Admin: administrationService, Onboarding: onboardingService,
			Nextcloud: nextcloudService, Logger: logger,
			NextcloudOrigins:          nextcloudOriginService,
			NextcloudOriginValidation: nextcloudOriginValidationService,
			NextcloudOriginActivation: nextcloudOriginActivationService,
			Sources:                   sourceService,
			Gallery:                   galleryService,
			SemanticSearch:            semanticSearchService, SearchResults: searchResultService,
			SearchResultScopes: searchResultScopes, SearchResultPool: searchResultPool,
			SearchResultCatalog: searchResultCatalog, EmbeddingAdmin: embeddingAdministration,

			RuntimeSettings: runtimeSettingsService,

			Uploads:           uploadService,
			CaptureTimezone:   captureTimezoneService,
			CaptureDate:       captureDateService,
			LocationAuthority: locationAuthorityService,
			CandidateBackfill: candidateBackfillService,

			DerivativePreparation:   derivativePreparationService,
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
			MediaRuntime:            mediaRuntimeService,
			DeliveryTelemetry:       deliveryTelemetryRegistry,
			DerivativeCache:         derivativeRAMCache,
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

type embeddingProbeRepository interface {
	ListSpaces(context.Context) ([]search.Space, error)
	RecordSpaceProbe(context.Context, int64, string, string, string, bool) error
}

func probeEmbeddingProviders(ctx context.Context, repository embeddingProbeRepository,
	resolver startupRuntimeResolver, logger *slog.Logger,
) error {
	snapshot, err := resolver.Resolve(ctx)
	if errors.Is(err, settings.ErrInactive) {
		return nil
	}
	if err != nil || snapshot.ActivationGeneration < 1 || snapshot.Registry == nil {
		return search.ErrEmbeddingUnavailable
	}
	return probeEmbeddingProviderSnapshot(ctx, repository, snapshot, logger)
}

func probeEmbeddingProviderSnapshot(ctx context.Context, repository embeddingProbeRepository,
	snapshot runtimeconfig.Snapshot, logger *slog.Logger,
) error {
	spaces, err := repository.ListSpaces(ctx)
	if err != nil {
		return err
	}
	group, groupContext := errgroup.WithContext(ctx)
	group.SetLimit(2)
	for _, space := range spaces {
		space := space
		group.Go(func() error {
			result := snapshot.Registry.Probe(groupContext, space)
			if result.Healthy {
				logger.Debug("embedding provider probe succeeded", "provider", result.ProviderKey,
					"kind", result.Kind, "dimension", result.Dimension, "latency_ms", result.LatencyMS)
			} else {
				logger.Warn("embedding provider probe failed", "provider", result.ProviderKey,
					"kind", result.Kind, "code", result.Code, "latency_ms", result.LatencyMS)
			}
			return repository.RecordSpaceProbe(groupContext, snapshot.ActivationGeneration, space.ID,
				result.ObservedProviderConfigDigest, result.ObservedSpaceDefinitionDigest,
				result.Healthy)
		})
	}
	return group.Wait()
}

const embeddingRuntimeObservationInterval = 5 * time.Second

func runEmbeddingProbeLoop(ctx context.Context, repository *search.Repository,
	resolver startupRuntimeResolver, interval time.Duration, logger *slog.Logger,
) {
	healthTicker := time.NewTicker(interval)
	defer healthTicker.Stop()
	authorityTicker := time.NewTicker(embeddingRuntimeObservationInterval)
	defer authorityTicker.Stop()
	runEmbeddingProbeLoopTicks(ctx, repository, resolver, healthTicker.C, authorityTicker.C, logger)
}

// runEmbeddingProbeLoopTicks keeps authority observation and provider probing in
// one sequential loop. The observed generation records an attempted cycle, not
// provider health: same-generation retries belong to the configured health tick.
func runEmbeddingProbeLoopTicks(ctx context.Context, repository embeddingProbeRepository,
	resolver startupRuntimeResolver, healthTicks, authorityTicks <-chan time.Time, logger *slog.Logger,
) {
	var observedGeneration int64
	cycle := func(periodic bool) {
		snapshot, err := resolver.Resolve(ctx)
		if errors.Is(err, settings.ErrInactive) {
			observedGeneration = 0
			return
		}
		if err != nil || snapshot.ActivationGeneration < 1 || snapshot.Registry == nil {
			// Five-second observations must not turn an unavailable runtime into a
			// repeated error stream. Preserve the bounded health-cycle report.
			if periodic {
				logEmbeddingProbeCycleError(ctx, logger, search.ErrEmbeddingUnavailable)
			}
			return
		}
		if !periodic && snapshot.ActivationGeneration == observedGeneration {
			return
		}
		observedGeneration = snapshot.ActivationGeneration
		logEmbeddingProbeCycleError(ctx, logger, probeEmbeddingProviderSnapshot(ctx, repository, snapshot, logger))
	}
	if ctx.Err() != nil {
		return
	}
	cycle(true)
	for {
		select {
		case <-ctx.Done():
			return
		case <-healthTicks:
			cycle(true)
		case <-authorityTicks:
			cycle(false)
		}
	}
}

func logEmbeddingProbeCycleError(ctx context.Context, logger *slog.Logger, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}
	if errors.Is(err, search.ErrProviderConfigChanged) {
		logger.Debug("embedding provider health cycle crossed a runtime activation")
	} else {
		logger.Error("embedding provider health cycle failed", "error", err)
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
		if refinement, ok := reconciler.(interface {
			ReconcileDerivativePreparationRefinement(context.Context, int) error
		}); ok {
			refinementErr := refinement.ReconcileDerivativePreparationRefinement(pass, 256)
			if refinementErr != nil && ctx.Err() == nil && logger != nil {
				logger.Warn("finite preparation reconciliation failed", "error", refinementErr)
			}
		}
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

// startupRuntimeResolver keeps the startup decision independently testable
// without making resolver implementation details part of app's public API.
type startupRuntimeResolver interface {
	Resolve(context.Context) (runtimeconfig.Snapshot, error)
}

type semanticRuntimeResolver struct {
	resolver startupRuntimeResolver
}

func (resolver semanticRuntimeResolver) ResolveTextRuntime(ctx context.Context) (search.TextRuntime, error) {
	if resolver.resolver == nil {
		return search.TextRuntime{}, search.ErrEmbeddingUnavailable
	}
	snapshot, err := resolver.resolver.Resolve(ctx)
	if err != nil || snapshot.ActivationGeneration < 1 || snapshot.Registry == nil {
		return search.TextRuntime{}, search.ErrEmbeddingUnavailable
	}
	return search.TextRuntime{ActivationGeneration: snapshot.ActivationGeneration, Embedder: snapshot.Registry}, nil
}

// loadRuntimeCredentialMaterial loads the active and retained previous
// deployment keys exactly once for this process assembly. The same keyring
// serves connector encryption and runtime settings.
func loadRuntimeCredentialMaterial(cfg config.Config) (*identity.CredentialKeyring, error) {
	keyring, err := identity.LoadCredentialKeyring(
		cfg.CredentialKeyFile, cfg.CredentialKeyID, cfg.CredentialPreviousKeysFile)
	if err != nil {
		return nil, fmt.Errorf("load credential keys: %w", err)
	}
	return keyring, nil
}

// startupRuntimeActive reports whether search by meaning can work now. Settings
// that cannot be used must not keep the gallery from starting: the reason is
// logged and an administrator can put it right in the running app.
func startupRuntimeActive(ctx context.Context, resolver startupRuntimeResolver, logger *slog.Logger) bool {
	_, err := resolver.Resolve(ctx)
	if err != nil && !errors.Is(err, settings.ErrInactive) {
		logger.Error("search by meaning is off because its settings cannot be used", "error", err)
	}
	return err == nil
}
