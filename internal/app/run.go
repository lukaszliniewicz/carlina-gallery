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
	"slices"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/aisettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/announce"
	"github.com/lukaszliniewicz/carlina-gallery/internal/api"
	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/computer"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/consents"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/encryptionkey"
	"github.com/lukaszliniewicz/carlina-gallery/internal/faces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/managedpurge"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mapsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/people"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/queue"
	"github.com/lukaszliniewicz/carlina-gallery/internal/readiness"
	"github.com/lukaszliniewicz/carlina-gallery/internal/retention"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/searchmodel"
	"github.com/lukaszliniewicz/carlina-gallery/internal/secondlook"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/upload"
	"github.com/lukaszliniewicz/carlina-gallery/internal/workers"
)

// convertedPreviewBytes is the memory for JPEGs of previews that are JPEG XL: about 80
// large ones, or 1,200 for a grid.
const convertedPreviewBytes = 64 << 20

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
	previewStore, err := storage.NewLocalStore(cfg.PreviewStoreKey, cfg.PreviewDirectory)
	if err != nil {
		return fmt.Errorf("prepare preview store: %w", err)
	}
	browserStores := []storage.ObjectStore{previewStore}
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
		cfg.ManagedOriginalDirectory, cfg.PreviewDirectory)
	if err != nil {
		return fmt.Errorf("load the folders on this server: %w", err)
	}

	var databaseProbe readiness.DatabasePinger
	var mapSettings api.MapSettings
	var previewSettings api.PreviewSettings
	var previewSamples api.PreviewSamples
	var faceSettings api.FaceSettings
	var faceService *faces.Service
	var identityService identity.Service
	var firstAdministratorService api.FirstAdministratorService
	var administrationService identity.AdministrationService
	var timeZoneService identity.TimeZoneService
	var photoLists api.PhotoLists
	var onboardingService identity.OnboardingService
	var nextcloudSettings api.NextcloudSettings
	var nextcloudService nextcloud.Service
	var nextcloudCoordinator *nextcloud.Coordinator
	var sourceService source.Service
	var changeHook api.ChangeHook
	var galleryService catalog.GalleryService
	var repairPhotoList func(context.Context) (int, error)
	var uploads *upload.Repository
	var librarySearch api.LibrarySearch
	var aiSettings *aisettings.Service
	var givenConsents *consents.Service
	var secondLook api.SecondLook
	var uploadService upload.Service
	var tagsService tags.Service
	var albumChanges api.Albums
	var peopleInPhotos api.People
	var photoChanges api.PhotoChanges
	var changeLog *changelist.Repository
	var settingRecords *settings.Records
	var describing *queue.Service
	var describer *workers.DescribingWorker
	var retentionService retention.Service
	var managedPurgeService managedpurge.Service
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
		settingRecords = settings.NewRecords(pool)
		mapSettings = mapsettings.New(settingRecords)
		importSettings = importsettings.New(settingRecords)
		credentialCipher, credentialErr := encryptionkey.Load(ctx, pool, cfg.CredentialKeyFile)
		if credentialErr != nil {
			return credentialErr
		}
		changeHook = announce.NewHook(pool, credentialCipher, localRoots.Name)
		jobRepository, jobsErr := jobs.New(pool, jobs.Options{})
		if jobsErr != nil {
			return fmt.Errorf("prepare job repository: %w", jobsErr)
		}
		sourceMutationRepository, sourceMutationErr := sourcemutation.NewRepository(pool, jobRepository)
		if sourceMutationErr != nil {
			return fmt.Errorf("prepare source mutation repository: %w", sourceMutationErr)
		}
		tagsRepository, tagsErr := tags.NewRepository(pool)
		if tagsErr != nil {
			return fmt.Errorf("prepare taxonomy and user tags repository: %w", tagsErr)
		}
		tagsService = tagsRepository
		albumChanges = albums.NewRepository(pool)
		peopleInPhotos = people.New(pool)
		databaseProbe = database.HealthProbe{Pool: pool, Timeout: cfg.DatabaseHealth}
		converter := media.NewConverter(convertedPreviewBytes)
		if files, err := media.Confinement(ctx); err != nil {
			return fmt.Errorf("programs that open photos would have all rights of the gallery: %w", err)
		} else if !files {
			logger.Warn("the kernel of this computer has no Landlock, so a photo made to attack the gallery could read its files")
		}
		browserCatalog, catalogErr := catalog.NewBrowserCatalog(pool, browserStores, converter)
		if catalogErr != nil {
			return fmt.Errorf("prepare browser catalog: %w", catalogErr)
		}
		galleryService = browserCatalog
		previewRepository := previews.New(pool, jobRepository)
		previewSettings = previewRepository
		previewSamples = media.NewSampleMaker(converter)
		faceService = faces.NewService(faces.New(pool, jobRepository, previewRepository), cfg.ModelDirectory)
		faceSettings = faceService
		catalogRepository, repositoryErr := catalog.New(pool)
		if repositoryErr != nil {
			return fmt.Errorf("prepare catalog repository: %w", repositoryErr)
		}
		if managedOriginalStore != nil {
			managedIngestor, ingestorErr := catalog.NewIngestor(catalogRepository, managedOriginalStore)
			if ingestorErr != nil {
				return fmt.Errorf("prepare browser upload ingestor: %w", ingestorErr)
			}
			managedUploadIngestor = managedIngestor
		}
		passwordHasher, hasherErr := identity.NewArgon2idHasher(identity.DefaultArgon2Parameters())
		if hasherErr != nil {
			return fmt.Errorf("prepare password hasher: %w", hasherErr)
		}
		identityRepository, identityErr := identity.NewWithOptions(pool, passwordHasher, identity.SessionPolicy{
			IdleTimeout: cfg.AuthSessionIdle, AbsoluteTimeout: cfg.AuthSessionAbsolute,
			LoginFailureLimit: int(cfg.AuthLoginFailureLimit),
			LoginLockDuration: cfg.AuthLoginLockDuration, PasswordConcurrency: int(cfg.AuthPasswordConcurrency),
		}, identity.RepositoryOptions{
			CredentialCipher:        credentialCipher,
			ManagedOriginalStoreKey: cfg.ManagedOriginalStoreKey,
			PreviewStoreKey:         cfg.PreviewStoreKey,
		})
		if identityErr != nil {
			return fmt.Errorf("prepare identity repository: %w", identityErr)
		}
		identityService = identityRepository
		firstAdministratorService = identityRepository
		administrationService = identityRepository
		timeZoneService = identityRepository
		onboardingService = identityRepository
		retentionRepository, retentionErr := retention.NewRepository(pool)
		if retentionErr != nil {
			return fmt.Errorf("prepare retention repository: %w", retentionErr)
		}
		retentionService = retentionRepository
		managedPurgeRepository, managedPurgeErr := managedpurge.New(pool, jobRepository)
		if managedPurgeErr != nil {
			return fmt.Errorf("prepare managed purge repository: %w", managedPurgeErr)
		}
		managedPurgeService = managedPurgeRepository
		searchRepository, searchErr := search.NewRepository(pool, jobRepository)
		if searchErr != nil {
			return fmt.Errorf("prepare semantic-search repository: %w", searchErr)
		}
		here, err := computer.Look(cfg.PreviewDirectory)
		if err != nil {
			logger.Warn("the model for search runs as on a small computer, because this one cannot be measured", "error", observability.Cause(err))
		}
		// Somebody waits for each text, whatever the pace of the import is.
		ownModel := searchmodel.New(cfg.ModelDirectory, importsettings.PaceFull.ModelThreads(here))
		defer ownModel.Close()
		aiSettings = aisettings.New(pool, credentialCipher, searchRepository, ownModel)
		givenConsents = consents.New(pool)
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
		lists := photolist.New(pool)
		lists.ServerFolder = localRoots.Name
		lists.Model = search.NewTexts(pool, aiSettings, int(cfg.SemanticSearchPerMinute), int(cfg.SemanticSearchConcurrency), logger)
		photoLists = lists
		secondLook = secondlook.New(lists, searchRepository, aiSettings, browserCatalog, logger)
		changes := photochanges.New(pool, lists, sourceMutationRepository, tagsRepository, logger)
		photoChanges = changes
		changeLog = changelist.New(pool)
		describing = queue.New(pool, lists, changes)
		describer = workers.NewDescribing(describing, aiSettings, previewRepository, previewStore, converter, logger)
		repairPhotoList = func(ctx context.Context) (int, error) { return photos.Repair(ctx, pool) }
		librarySearch = searchRepository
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
		options := source.CoordinatorOptions{
			RemoteConcurrency: int(cfg.NextcloudConcurrency), ImportLimits: importSettings,
			OriginalTimeout: cfg.SourceOriginalTimeout, LocalRoots: localRoots,
		}
		sourceCoordinator, sourceErr := source.NewCoordinatorWithOptions(sourceRepository, identityRepository, nextcloudServers, options)
		if sourceErr != nil {
			return fmt.Errorf("prepare source coordinator: %w", sourceErr)
		}
		sourceService, changes.Files = sourceCoordinator, sourceCoordinator
		if managedUploadIngestor != nil {
			spoolRoot, absoluteErr := filepath.Abs(cfg.BrowserUploadSpoolDirectory)
			if absoluteErr != nil {
				return fmt.Errorf("prepare browser upload spool reference: %w", absoluteErr)
			}
			spool, spoolErr := upload.NewSpool(spoolRoot)
			if spoolErr != nil {
				return fmt.Errorf("prepare browser upload spool: %w", spoolErr)
			}
			uploads, err = upload.NewWithOptions(pool, managedUploadIngestor, upload.Options{
				Nextcloud: sourceCoordinator, Folders: sourceCoordinator, Spool: spool,
				ChunkThreshold: cfg.BrowserUploadChunkThreshold,
			})
			if err != nil {
				return fmt.Errorf("prepare browser upload service: %w", err)
			}
			uploadService = uploads
		}
	}
	if nextcloudCoordinator != nil {
		defer inBackground(func(ctx context.Context) {
			nextcloudCoordinator.RunCredentialCleanup(ctx, cfg.NextcloudCleanupInterval)
		})()
	}
	if managedPurgeService != nil {
		defer inBackground(func(ctx context.Context) {
			runManagedPurgeCleanupLoop(ctx, managedPurgeService, time.Minute, logger)
		})()
	}
	if aiSettings != nil {
		defer inBackground(func(ctx context.Context) {
			runAIProviderChecks(ctx, aiSettings, cfg.EmbeddingProbeInterval, logger)
		})()
		defer inBackground(func(ctx context.Context) { aiSettings.RunOwnModel(ctx, logger) })()
	}
	if faceService != nil {
		defer inBackground(func(ctx context.Context) { faceService.Run(ctx, logger) })()
	}
	if repairPhotoList != nil {
		defer inBackground(func(ctx context.Context) {
			runUpkeep(ctx, repairPhotoList, changeLog.Forget, 24*time.Hour, logger)
		})()
	}
	if describer != nil {
		defer inBackground(describer.Run)()
	}
	if describing != nil {
		defer inBackground(func(ctx context.Context) {
			// How often each entry looks for new photos, the queue decides.
			every(ctx, time.Minute, func() {
				if err := describing.LookForPhotos(ctx); err != nil && ctx.Err() == nil {
					logger.Error("look for new photos for the queue", "error", err)
				}
			})
		})()
	}

	if uploads != nil {
		expiryContext, expiryCancel := context.WithCancel(context.Background())
		expiryDone := make(chan struct{})
		go func() {
			defer close(expiryDone)
			runUploadExpiry(expiryContext, uploads, browserStores, time.Hour, logger)
		}()
		defer func() {
			expiryCancel()
			<-expiryDone
		}()
	}

	listener, err := net.Listen("tcp", cfg.ListenAddress)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.ListenAddress, err)
	}
	defer listener.Close()

	checker := readiness.New(cfg.PreviewDirectory, databaseProbe)
	server := &http.Server{
		Handler: api.New(api.Dependencies{
			Config: cfg, Version: build.Version, Readiness: checker, Settings: settingRecords, MapSettings: mapSettings,
			Identity: identityService, FirstAdministrator: firstAdministratorService, Admin: administrationService, Onboarding: onboardingService, TimeZones: timeZoneService, Photos: photoLists,
			Nextcloud: nextcloudService, NextcloudSettings: nextcloudSettings, ChangeHook: changeHook, ImportSettings: importSettings, PreviewSettings: previewSettings, PreviewSamples: previewSamples, FaceSettings: faceSettings, Logger: logger,
			Sources:       sourceService,
			Gallery:       galleryService,
			LibrarySearch: librarySearch,

			AISettings: aiSettings,
			SecondLook: secondLook,
			Consents:   givenConsents,

			Uploads: uploadService,

			Tags:         tagsService,
			Albums:       albumChanges,
			People:       peopleInPhotos,
			PhotoChanges: photoChanges,
			ChangeLog:    changeLog,
			Queue:        describing,

			Retention:    retentionService,
			ManagedPurge: managedPurgeService,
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
		"preview_directory", cfg.PreviewDirectory,
		"database_enabled", cfg.DatabaseURL != "",
		"nextcloud_enabled", nextcloudService != nil,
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

// inBackground runs something beside the server. The function that it returns stops
// it and waits for its end.
func inBackground(run func(context.Context)) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

// every runs something at once and then again after each interval, until the context
// ends.
func every(ctx context.Context, interval time.Duration, run func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		run()
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

type aiProviderChecker interface {
	CheckAll(context.Context) ([]providers.ProbeResult, error)
}

// The first wait after a provider did not work. It doubles up to the usual interval.
const aiProviderRetry = 15 * time.Second

// runAIProviderChecks tries the connected providers now and then every interval, and
// sooner while one of them does not work: a model on the same machine often starts
// later than the gallery. A provider that somebody connects in between was tested when
// it was saved.
func runAIProviderChecks(ctx context.Context, checker aiProviderChecker, interval time.Duration, logger *slog.Logger) {
	const fetching = "provider.fetching" // RunOwnModel checks the model of the gallery when it is there.
	retry := aiProviderRetry
	for ctx.Err() == nil {
		results, err := checker.CheckAll(ctx)
		if err != nil && ctx.Err() == nil {
			logger.Error("check the AI providers", "error", err)
		}
		wait := interval
		if err != nil || slices.ContainsFunc(results, func(result providers.ProbeResult) bool { return !result.Healthy && result.Code != fetching }) {
			wait = min(retry, interval)
			retry = min(2*retry, interval)
		} else {
			retry = aiProviderRetry
		}
		for _, result := range results {
			if result.Healthy {
				logger.Debug("AI provider works", "provider", result.ProviderKey,
					"kind", result.Kind, "dimension", result.Dimension, "latency_ms", result.LatencyMS)
			} else if result.Code != "" && result.Code != fetching {
				logger.Warn("AI provider does not work", "provider", result.ProviderKey,
					"kind", result.Kind, "code", result.Code, "latency_ms", result.LatencyMS)
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// runUpkeep compares the list of photos with the photos at the start and once a day.
// Nothing should be wrong, so a number in the log is a bug. It also forgets what
// programs have changed long ago.
func runUpkeep(ctx context.Context, repair func(context.Context) (int, error), forget func(context.Context) error, interval time.Duration, logger *slog.Logger) {
	every(ctx, interval, func() {
		if repaired, err := repair(ctx); err != nil && ctx.Err() == nil {
			logger.Error("compare the list of photos", "error", err)
		} else if repaired != 0 {
			logger.Warn("the list of photos was wrong and has been corrected", "photos", repaired)
		}
		if err := forget(ctx); err != nil && ctx.Err() == nil {
			logger.Error("forget old changes of programs", "error", err)
		}
	})
}

// runUploadExpiry ends the uploads that nobody finishes, and deletes the files
// that a stopped gallery has left half written.
func runUploadExpiry(ctx context.Context, uploads *upload.Repository, stores []storage.ObjectStore, interval time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		ended, err := uploads.Expire(ctx)
		for _, store := range stores {
			_, storeErr := store.CleanupStaging(ctx, time.Now().Add(-upload.UnfinishedFor), 1000)
			err = errors.Join(err, storeErr)
		}
		if err != nil && ctx.Err() == nil {
			logger.Error("clean up after uploads", "error", observability.Cause(err))
		}
		if ended > 0 {
			logger.Info("uploads that nobody finished have expired", "uploads", ended)
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

type managedPurgeConfirmationCleaner interface {
	CleanupExpiredConfirmations(context.Context, int) (int, error)
}

const (
	managedPurgeCleanupBatchSize = 256
	managedPurgeCleanupTimeout   = time.Minute
)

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
		cleanupContext, cancel := context.WithTimeout(ctx, managedPurgeCleanupTimeout)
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
