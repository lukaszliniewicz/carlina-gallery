package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/capturetime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/managedpurge"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimeconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	gallerysource "github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourceconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/workers"
)

func runWorker(args []string, stdout io.Writer, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("worker requires a target; supported targets: media, source, embedding, credential")
	}
	switch args[0] {
	case "media":
		return runMediaWorker(args[1:], stdout, stderr)
	case "source":
		return runSourceWorker(args[1:], stdout, stderr)
	case "embedding":
		return runEmbeddingWorker(args[1:], stdout, stderr)
	case "credential":
		return runCredentialWorker(args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unsupported worker target %q; supported targets: media, source, embedding, credential", args[0])
	}
}

func runCredentialWorker(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd worker credential", flag.ContinueOnError)
	flags.SetOutput(stderr)
	maximumJobs := flags.Int("max-jobs", 1, "maximum currently queued jobs to consume")
	workerID := flags.String("worker-id", defaultWorkerID(), "durable lease owner identity")
	jobTimeout := flags.Duration("job-timeout", 15*time.Minute, "maximum time for one credential rewrap")
	batchSize := flags.Int("batch-size", 100, "envelopes processed by each rewrap transaction")
	watch := flags.Bool("watch", false, "continue polling for newly queued work")
	pollInterval := flags.Duration("poll-interval", 2*time.Second, "idle poll interval in watch mode")
	jsonOutput := flags.Bool("json", false, "write the summary as JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected credential worker argument %q", flags.Arg(0))
	}
	if *maximumJobs < 1 || *maximumJobs > 10_000 {
		return fmt.Errorf("--max-jobs must be between 1 and 10000")
	}
	if strings.TrimSpace(*workerID) == "" || len(strings.TrimSpace(*workerID)) > 200 {
		return fmt.Errorf("--worker-id must contain between 1 and 200 bytes")
	}
	if *jobTimeout < time.Second || *jobTimeout > 23*time.Hour {
		return fmt.Errorf("--job-timeout must be between 1s and 23h")
	}
	if *batchSize < 1 || *batchSize > 500 {
		return fmt.Errorf("--batch-size must be between 1 and 500")
	}
	if *pollInterval < 100*time.Millisecond || *pollInterval > 5*time.Minute {
		return fmt.Errorf("--poll-interval must be between 100ms and 5m")
	}
	if *watch && *jsonOutput {
		return fmt.Errorf("--json cannot be combined with --watch")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	credentialKeyring, err := loadCredentialWorkerKeyring(cfg)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	pool, err := database.Open(ctx, cfg.DatabaseURL, database.PoolSettings{
		MaxConnections: cfg.DatabaseMaxConns, MinConnections: 0, ConnectTimeout: cfg.DatabaseConnect,
	})
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := database.RequireCurrent(ctx, pool); err != nil {
		return err
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: *jobTimeout + time.Minute})
	if err != nil {
		return fmt.Errorf("credential worker authority is unavailable: %w", err)
	}
	credentialKeyAuthority, err := credentialkeys.NewService(pool, jobRepository, credentialKeyring)
	if err != nil {
		return fmt.Errorf("credential worker authority is unavailable: %w", err)
	}
	synchronizeContext, synchronizeCancel := context.WithTimeout(ctx, cfg.CredentialAuthorityTimeout)
	authorityErr := credentialKeyAuthority.Synchronize(synchronizeContext)
	synchronizeCancel()
	if authorityErr != nil {
		return fmt.Errorf("credential worker authority is unavailable: %w", authorityErr)
	}
	worker, err := workers.NewCredential(credentialKeyAuthority, jobRepository, workers.CredentialOptions{
		WorkerID: strings.TrimSpace(*workerID), JobTimeout: *jobTimeout, BatchSize: *batchSize,
	})
	if err != nil {
		return fmt.Errorf("credential worker authority is unavailable: %w", err)
	}
	return runCredentialWorkerBatches(ctx, worker, *maximumJobs, *watch, *pollInterval, *jsonOutput, stdout)
}

func loadCredentialWorkerKeyring(cfg config.Config) (*identity.CredentialKeyring, error) {
	if strings.TrimSpace(cfg.CredentialKeyFile) == "" {
		return nil, errors.New("credential worker key material is unavailable")
	}
	keyring, err := identity.LoadCredentialKeyring(
		cfg.CredentialKeyFile, cfg.CredentialKeyID, cfg.CredentialPreviousKeysFile)
	if err != nil {
		return nil, fmt.Errorf("credential worker key material is unavailable: %w", err)
	}
	return keyring, nil
}

func runEmbeddingWorker(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd worker embedding", flag.ContinueOnError)
	flags.SetOutput(stderr)
	maximumJobs := flags.Int("max-jobs", 1, "maximum currently queued jobs to consume")
	workerID := flags.String("worker-id", defaultWorkerID(), "durable lease owner identity")
	jobTimeout := flags.Duration("job-timeout", 5*time.Minute, "maximum time for one embedding operation")
	expansionSize := flags.Int("expansion-size", search.DefaultExpansionLimit, "assets enumerated by each run-expansion job")
	purgeSize := flags.Int("purge-size", 1000, "vectors deleted by each purge job")
	watch := flags.Bool("watch", false, "continue polling for newly queued work")
	pollInterval := flags.Duration("poll-interval", 2*time.Second, "idle poll interval in watch mode")
	jsonOutput := flags.Bool("json", false, "write the summary as JSON")
	observabilityAddress := flags.String("observability-address", "", "private metrics host:port; overrides CARLINA_OBSERVABILITY_ADDRESS")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected embedding worker argument %q", flags.Arg(0))
	}
	if *maximumJobs < 1 || *maximumJobs > 10_000 {
		return fmt.Errorf("--max-jobs must be between 1 and 10000")
	}
	if strings.TrimSpace(*workerID) == "" || len(strings.TrimSpace(*workerID)) > 200 {
		return fmt.Errorf("--worker-id must contain between 1 and 200 bytes")
	}
	if *jobTimeout < time.Second || *jobTimeout > 23*time.Hour {
		return fmt.Errorf("--job-timeout must be between 1s and 23h")
	}
	if *expansionSize < 1 || *expansionSize > 1000 {
		return fmt.Errorf("--expansion-size must be between 1 and 1000")
	}
	if *purgeSize < 1 || *purgeSize > 10_000 {
		return fmt.Errorf("--purge-size must be between 1 and 10000")
	}
	if *pollInterval < 100*time.Millisecond || *pollInterval > 5*time.Minute {
		return fmt.Errorf("--poll-interval must be between 100ms and 5m")
	}
	if *watch && *jsonOutput {
		return fmt.Errorf("--json cannot be combined with --watch")
	}

	cfg, err := loadWorkerConfiguration(*observabilityAddress)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, closeObservability, err := startWorkerObservability(ctx, cfg, "embedding", *observabilityAddress)
	if err != nil {
		return err
	}
	defer closeObservability()
	startupContext, finishStartup := observability.Start(ctx, observability.StartupRuntime)
	defer finishStartup(observability.Failed)
	dependencies, err := openRuntimeDependencies(startupContext, cfg, jobs.Options{LeaseDuration: *jobTimeout + time.Minute})
	if err != nil {
		return err
	}
	defer dependencies.Close()
	if _, err := dependencies.resolver.Resolve(ctx); err != nil && !errors.Is(err, settings.ErrInactive) {
		// The worker keeps waiting: an administrator can repair the settings in
		// the running gallery.
		fmt.Fprintf(stderr, "embedding work is paused because its settings cannot be used: %v\n", err)
	}
	stores, err := openEmbeddingStores(cfg)
	if err != nil {
		return err
	}
	worker, err := workers.NewEmbedding(dependencies.search, dependencies.jobs,
		embeddingWorkerRuntimeResolver{resolver: dependencies.resolver}, stores, workers.EmbeddingOptions{
			WorkerID: strings.TrimSpace(*workerID), JobTimeout: *jobTimeout,
			ExpansionSize: *expansionSize, PurgeSize: *purgeSize, MaximumBytes: cfg.EmbeddingMaxImageBytes,
		})
	if err != nil {
		return err
	}
	finishStartup(observability.OK)
	return runEmbeddingWorkerBatches(ctx, worker, *maximumJobs, *watch, *pollInterval, *jsonOutput, stdout)
}

type embeddingWorkerRuntimeResolver struct {
	resolver *runtimeconfig.Resolver
}

func (resolver embeddingWorkerRuntimeResolver) ResolveEmbeddingRuntime(ctx context.Context) (workers.EmbeddingRuntime, error) {
	if resolver.resolver == nil {
		return workers.EmbeddingRuntime{}, search.ErrEmbeddingUnavailable
	}
	snapshot, err := resolver.resolver.Resolve(ctx)
	if err != nil || snapshot.ActivationGeneration < 1 || snapshot.Registry == nil {
		return workers.EmbeddingRuntime{}, search.ErrEmbeddingUnavailable
	}
	return workers.EmbeddingRuntime{
		ActivationGeneration: snapshot.ActivationGeneration,
		Provider:             snapshot.Registry,
	}, nil
}

// openEmbeddingStores opens only pre-existing stores because embedding jobs
// consume immutable originals and derivatives. Keeping this separate from the
// writable media and source worker setup makes the read-only sandbox contract
// explicit and testable.
func openEmbeddingStores(cfg config.Config) ([]storage.ObjectStore, error) {
	stores := make([]storage.ObjectStore, 0, 2)
	if cfg.ManagedOriginalDirectory != "" {
		store, err := storage.NewReadOnlyLocalStore(cfg.ManagedOriginalStoreKey, cfg.ManagedOriginalDirectory)
		if err != nil {
			return nil, fmt.Errorf("open managed-original store: %w", err)
		}
		stores = append(stores, store)
	}
	derivativeStore, err := storage.NewReadOnlyLocalStore(cfg.DerivativeStoreKey, cfg.DerivativeDirectory)
	if err != nil {
		return nil, fmt.Errorf("open derivative store: %w", err)
	}
	stores = append(stores, derivativeStore)
	return stores, nil
}

// What one worker for images takes on. A photo beyond these limits is reported as
// too large instead of filling the memory.
const (
	maximumImageBytes   int64 = 2 << 30
	maximumImagePixels  int64 = 250_000_000
	maximumImageSide          = 65_535
	maximumPreviewBytes int64 = 512 << 20

	parallelImageJobs       = 2
	imageToolThreads        = 1
	imageMemoryBytes  int64 = 4 << 30

	imageToolCheckTimeout = 30 * time.Second
)

func runMediaWorker(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd worker media", flag.ContinueOnError)
	flags.SetOutput(stderr)
	maximumJobs := flags.Int("max-jobs", 1, "maximum currently queued jobs to consume")
	workerID := flags.String("worker-id", defaultWorkerID(), "durable lease owner identity")
	jobTimeout := flags.Duration("job-timeout", 15*time.Minute, "maximum time for one inspection or derivative operation")
	var tools media.Tools
	flags.StringVar(&tools.VIPS, "vips-command", "vips", "name or path of libvips")
	flags.StringVar(&tools.VIPSHeader, "vipsheader-command", "carlina-vipsheader-fields", "name or path of the helper that describes images")
	flags.StringVar(&tools.LibRaw, "libraw-capabilities-command", "carlina-libraw-capabilities", "name or path of the helper that describes RAW photos")
	flags.StringVar(&tools.ICCProfile, "icc-profile", "", "path of an sRGB profile; without it, the profile of the system is used")
	watch := flags.Bool("watch", false, "continue polling for newly queued work")
	pollInterval := flags.Duration("poll-interval", 2*time.Second, "idle poll interval in watch mode")
	jsonOutput := flags.Bool("json", false, "write the summary as JSON")
	observabilityAddress := flags.String("observability-address", "", "private metrics host:port; overrides CARLINA_OBSERVABILITY_ADDRESS")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected media worker argument %q", flags.Arg(0))
	}
	if *maximumJobs < 1 || *maximumJobs > 10_000 {
		return fmt.Errorf("--max-jobs must be between 1 and 10000")
	}
	if strings.TrimSpace(*workerID) == "" || len(strings.TrimSpace(*workerID)) > 200 {
		return fmt.Errorf("--worker-id must contain between 1 and 200 bytes")
	}
	if *jobTimeout < time.Second || *jobTimeout > 23*time.Hour {
		return fmt.Errorf("--job-timeout must be between 1s and 23h")
	}
	if *pollInterval < 100*time.Millisecond || *pollInterval > 5*time.Minute {
		return fmt.Errorf("--poll-interval must be between 100ms and 5m")
	}
	if *watch && *jsonOutput {
		return fmt.Errorf("--json cannot be combined with --watch")
	}
	cfg, err := loadWorkerConfiguration(*observabilityAddress)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, closeObservability, err := startWorkerObservability(ctx, cfg, "media", *observabilityAddress)
	if err != nil {
		return err
	}
	defer closeObservability()
	startupContext, finishStartup := observability.Start(ctx, observability.StartupRuntime)
	defer finishStartup(observability.Failed)
	pool, err := database.Open(startupContext, cfg.DatabaseURL, database.PoolSettings{
		MaxConnections: cfg.DatabaseMaxConns,
		MinConnections: 0,
		ConnectTimeout: cfg.DatabaseConnect,
	})
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := database.RequireCurrent(ctx, pool); err != nil {
		return err
	}
	toolsContext, finishTools := observability.Start(startupContext, observability.StartupTools)
	tools, err = media.FindTools(tools)
	if err == nil {
		err = tools.Check(toolsContext, imageToolThreads, imageToolCheckTimeout)
	}
	finishTools(observability.OutcomeForError(err))
	if err != nil {
		return fmt.Errorf("the image tools do not work: %w", err)
	}

	stores := make([]storage.ObjectStore, 0, 2)
	if cfg.ManagedOriginalDirectory != "" {
		store, err := storage.NewLocalStore(cfg.ManagedOriginalStoreKey, cfg.ManagedOriginalDirectory)
		if err != nil {
			return fmt.Errorf("prepare managed-original store: %w", err)
		}
		stores = append(stores, store)
	}
	derivativeStore, err := storage.NewLocalStore(cfg.DerivativeStoreKey, cfg.DerivativeDirectory)
	if err != nil {
		return fmt.Errorf("prepare derivative cache store: %w", err)
	}
	stores = append(stores, derivativeStore)
	inspector, err := media.NewVIPSInspector(media.InspectionOptions{
		VIPSCommand:               tools.VIPS,
		RawCaptureMetadataCommand: tools.LibRaw,
		VIPSHeaderCommand:         tools.VIPSHeader,
		VIPSConcurrency:           imageToolThreads,
		MaximumBytes:              maximumImageBytes,
		MaximumPixels:             maximumImagePixels,
		MaximumDimension:          maximumImageSide,
	})
	if err != nil {
		return err
	}
	transformer, err := media.NewVIPSDerivativeTransformer(media.DerivativeOptions{
		VIPSCommand: tools.VIPS, VIPSHeaderCommand: tools.VIPSHeader, ICCProfile: tools.ICCProfile,
		VIPSConcurrency:    imageToolThreads,
		MaximumSourceBytes: maximumImageBytes, MaximumOutputBytes: maximumPreviewBytes,
	})
	if err != nil {
		return err
	}

	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: *jobTimeout + time.Minute})
	if err != nil {
		return err
	}
	catalogRepository, err := catalog.NewWithJobs(pool, jobRepository)
	if err != nil {
		return err
	}
	captureTimezoneResolver, err := capturetime.NewProductionResolver()
	if err != nil {
		return fmt.Errorf("prepare capture timezone resolver: %w", err)
	}
	captureTimezoneRepository, err := capturetime.NewRepository(pool, captureTimezoneResolver, jobRepository)
	if err != nil {
		return fmt.Errorf("prepare capture timezone policy repository: %w", err)
	}
	catalogRepository.SetCaptureTimezonePublisher(captureTimezoneRepository)
	worker, err := workers.NewMedia(
		catalogRepository,
		jobRepository,
		stores,
		inspector,
		workers.MediaOptions{
			WorkerID: strings.TrimSpace(*workerID), JobTimeout: *jobTimeout,
			MaximumConcurrentJobs: parallelImageJobs,
			DerivativeTransformer: transformer, MaximumDerivativeBytes: maximumPreviewBytes,
			MaximumDecodeBytes:         imageMemoryBytes,
			MaximumSourcePixels:        maximumImagePixels,
			MaximumSourceDimension:     maximumImageSide,
			CaptureTimezoneReprocessor: captureTimezoneRepository,
		},
	)
	if err != nil {
		return err
	}
	finishStartup(observability.OK)
	return runMediaWorkerBatches(ctx, worker, *maximumJobs, *watch, *pollInterval, *jsonOutput, stdout)
}

func runSourceWorker(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd worker source", flag.ContinueOnError)
	flags.SetOutput(stderr)
	maximumJobs := flags.Int("max-jobs", 1, "maximum currently queued jobs to consume")
	workerID := flags.String("worker-id", defaultWorkerID(), "durable lease owner identity")
	jobTimeout := flags.Duration("job-timeout", 15*time.Minute, "maximum time for one source materialization")
	watch := flags.Bool("watch", false, "continue polling for newly queued work")
	pollInterval := flags.Duration("poll-interval", 2*time.Second, "idle poll interval in watch mode")
	jsonOutput := flags.Bool("json", false, "write the summary as JSON")
	observabilityAddress := flags.String("observability-address", "", "private metrics host:port; overrides CARLINA_OBSERVABILITY_ADDRESS")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected source worker argument %q", flags.Arg(0))
	}
	if *maximumJobs < 1 || *maximumJobs > 10_000 {
		return fmt.Errorf("--max-jobs must be between 1 and 10000")
	}
	if strings.TrimSpace(*workerID) == "" || len(strings.TrimSpace(*workerID)) > 200 {
		return fmt.Errorf("--worker-id must contain between 1 and 200 bytes")
	}
	if *jobTimeout < time.Second || *jobTimeout > 23*time.Hour {
		return fmt.Errorf("--job-timeout must be between 1s and 23h")
	}
	if *pollInterval < 100*time.Millisecond || *pollInterval > 5*time.Minute {
		return fmt.Errorf("--poll-interval must be between 100ms and 5m")
	}
	if *watch && *jsonOutput {
		return fmt.Errorf("--json cannot be combined with --watch")
	}
	cfg, err := loadWorkerConfiguration(*observabilityAddress)
	if err != nil {
		return err
	}
	localRoots, err := gallerysource.OpenServerFolders(cfg.PhotoDirectory, cfg.LocalSourceRootsFile,
		gallerysource.LocalRootOptions{MaximumFileBytes: cfg.SourceOriginalMaxBytes},
		cfg.ManagedOriginalDirectory, cfg.DerivativeDirectory)
	if err != nil {
		return fmt.Errorf("load local read-only source roots: %w", err)
	}
	defer localRoots.Close() //nolint:errcheck
	if cfg.DatabaseURL != "" && cfg.CredentialKeyFile == "" {
		return fmt.Errorf("a credential key is required for the database-backed source worker")
	}
	cacheStore, err := storage.NewLocalStore(cfg.DerivativeStoreKey, cfg.DerivativeDirectory)
	if err != nil {
		return fmt.Errorf("prepare source cache store: %w", err)
	}
	var purgeStores []storage.ObjectStore
	if cfg.ManagedOriginalDirectory != "" {
		originalStore, openErr := storage.NewLocalStore(cfg.ManagedOriginalStoreKey, cfg.ManagedOriginalDirectory)
		if openErr != nil {
			return fmt.Errorf("prepare managed purge store: %w", openErr)
		}
		purgeStores = append(purgeStores, originalStore)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, closeObservability, err := startWorkerObservability(ctx, cfg, "source", *observabilityAddress)
	if err != nil {
		return err
	}
	defer closeObservability()
	startupContext, finishStartup := observability.Start(ctx, observability.StartupRuntime)
	defer finishStartup(observability.Failed)
	pool, err := database.Open(startupContext, cfg.DatabaseURL, database.PoolSettings{
		MaxConnections: cfg.DatabaseMaxConns, MinConnections: 0, ConnectTimeout: cfg.DatabaseConnect,
	})
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := database.RequireCurrent(ctx, pool); err != nil {
		return err
	}
	nextcloudRuntime, err := sourceconfig.ReadSupported(ctx, pool, cfg.NextcloudURL)
	if err != nil {
		return fmt.Errorf("source worker Nextcloud runtime authority is unavailable: %w", err)
	}
	if strings.TrimSpace(cfg.CredentialKeyFile) == "" {
		return errors.New("source worker credential key is unavailable")
	}
	credentialKeyring, err := identity.LoadCredentialKeyring(
		cfg.CredentialKeyFile, cfg.CredentialKeyID, cfg.CredentialPreviousKeysFile)
	if err != nil {
		return fmt.Errorf("source worker credential key is unavailable: %w", err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: *jobTimeout + time.Minute})
	if err != nil {
		return fmt.Errorf("source worker credential authority is unavailable: %w", err)
	}
	credentialKeyAuthority, err := credentialkeys.NewService(pool, jobRepository, credentialKeyring)
	if err != nil {
		return fmt.Errorf("source worker credential authority is unavailable: %w", err)
	}
	synchronizeContext, synchronizeCancel := context.WithTimeout(ctx, cfg.CredentialAuthorityTimeout)
	authorityErr := credentialKeyAuthority.Synchronize(synchronizeContext)
	synchronizeCancel()
	if authorityErr != nil {
		return fmt.Errorf("source worker credential authority is unavailable: %w", authorityErr)
	}
	passwordHasher, err := identity.NewArgon2idHasher(identity.DefaultArgon2Parameters())
	if err != nil {
		return fmt.Errorf("prepare source worker password hasher: %w", err)
	}
	identityRepository, err := identity.NewWithOptions(pool, passwordHasher, identity.SessionPolicy{
		IdleTimeout: cfg.AuthSessionIdle, AbsoluteTimeout: cfg.AuthSessionAbsolute,
		MapFilterTTL: cfg.AuthMapFilterTTL, LoginFailureLimit: int(cfg.AuthLoginFailureLimit),
		LoginLockDuration: cfg.AuthLoginLockDuration, PasswordConcurrency: int(cfg.AuthPasswordConcurrency),
	}, identity.RepositoryOptions{CredentialKeyring: credentialKeyring})
	if err != nil {
		return fmt.Errorf("prepare source worker identity repository: %w", err)
	}
	var nextcloudOriginGate *nextcloud.OriginGate
	if nextcloudRuntime.Active {
		nextcloudOriginGate, err = nextcloud.NewOriginGate(pool, cfg.NextcloudRequestTimeout, nextcloudRuntime.OriginRevisionID)
		if err != nil {
			return fmt.Errorf("prepare source worker Nextcloud origin gate: %w", err)
		}
		defer nextcloudOriginGate.Close() //nolint:errcheck
	}
	sourceRepository, err := gallerysource.NewRepository(pool)
	if err != nil {
		return err
	}
	if err := sourceRepository.SyncLocalRootRuntime(ctx, localRoots); err != nil {
		return fmt.Errorf("synchronize local source root runtime: %w", err)
	}
	catalogRepository, err := catalog.NewWithJobs(pool, jobRepository)
	if err != nil {
		return err
	}
	cacher, err := catalog.NewSourceInputMaterializer(catalogRepository, cacheStore, catalog.SourceInputOptions{
		MaximumBytes: cfg.SourceOriginalMaxBytes, BudgetBytes: cfg.SourceInputBudgetBytes,
		ObjectLimit: int(cfg.SourceInputObjectLimit), IdleSeconds: int(cfg.SourceInputIdleSeconds),
	})
	if err != nil {
		return err
	}
	options := gallerysource.CoordinatorOptions{
		RemoteConcurrency: int(cfg.NextcloudConcurrency), OriginalMaxBytes: cfg.SourceOriginalMaxBytes,
		OriginalTimeout: cfg.SourceOriginalTimeout, LocalRoots: localRoots,
		LocalOriginalSpoolDirectory: cfg.DerivativeDirectory,
		SourceInputAdmission:        cacher,
	}
	var materializer *gallerysource.Coordinator
	if nextcloudOriginGate != nil {
		materializer, err = gallerysource.NewCoordinatorWithOptions(sourceRepository, identityRepository, nextcloudOriginGate, options)
	} else {
		materializer, err = gallerysource.NewCoordinatorWithOptions(sourceRepository, nil, nil, options)
	}
	if err != nil {
		return fmt.Errorf("prepare source materializer: %w", err)
	}
	mutationRepository, err := sourcemutation.NewRepository(pool, jobRepository)
	if err != nil {
		return fmt.Errorf("prepare source mutation authority: %w", err)
	}
	mutationProcessor, err := sourcemutation.NewProcessor(mutationRepository, materializer)
	if err != nil {
		return fmt.Errorf("prepare nextcloud source mutation processor: %w", err)
	}
	worker, err := workers.NewSource(jobRepository, materializer, cacher, workers.SourceOptions{
		WorkerID: strings.TrimSpace(*workerID), JobTimeout: *jobTimeout,
	}, mutationProcessor)
	if err != nil {
		return err
	}
	purgeProcessor, err := managedpurge.NewProcessor(pool, jobRepository, purgeStores)
	if err != nil {
		return fmt.Errorf("prepare managed purge authority: %w", err)
	}
	worker.SetManagedPurgeProcessor(purgeProcessor)
	finishStartup(observability.OK)
	return runSourceWorkerBatches(ctx, worker, materializer, *maximumJobs, *watch, *pollInterval,
		cfg.NextcloudSchedulerInterval, cfg.NextcloudReconcileInterval, int(cfg.NextcloudScheduleBatch),
		*jsonOutput, stdout)
}

func runCredentialWorkerBatches(ctx context.Context, worker *workers.CredentialWorker, maximumJobs int,
	watch bool, pollInterval time.Duration, jsonOutput bool, stdout io.Writer,
) error {
	for {
		summary, err := worker.RunOnce(ctx, maximumJobs)
		if err != nil {
			if errors.Is(err, context.Canceled) && ctx.Err() != nil {
				return nil
			}
			return err
		}
		if !watch || summary.Claimed > 0 {
			if jsonOutput {
				if err := writeJSON(stdout, summary); err != nil {
					return fmt.Errorf("write credential worker JSON: %w", err)
				}
			} else if _, err := fmt.Fprintf(stdout,
				"Credential worker: claimed %d, succeeded %d, retried %d, dead %d, cancelled %d, batches %d, envelopes %d\n",
				summary.Claimed, summary.Succeeded, summary.Retried, summary.Dead, summary.Cancelled,
				summary.Batches, summary.Envelopes,
			); err != nil {
				return err
			}
		}
		if !watch {
			return nil
		}
		if summary.Claimed >= maximumJobs {
			continue
		}
		if !waitForWorkerPoll(ctx, pollInterval) {
			return nil
		}
	}
}

type mediaWorkerBatchRunner interface {
	RunOnce(context.Context, int) (workers.MediaSummary, error)
}

func runMediaWorkerBatches(ctx context.Context, worker mediaWorkerBatchRunner, maximumJobs int, watch bool,
	pollInterval time.Duration, jsonOutput bool, stdout io.Writer) error {
	for {
		summary, err := worker.RunOnce(ctx, maximumJobs)
		if err != nil {
			if errors.Is(err, workers.ErrMediaJobProcessing) {
				return err
			}
			if errors.Is(err, context.Canceled) && ctx.Err() != nil {
				return nil
			}
			return err
		}
		if !watch || summary.Claimed > 0 {
			if jsonOutput {
				if err := writeJSON(stdout, summary); err != nil {
					return fmt.Errorf("write media worker JSON: %w", err)
				}
			} else if _, err := fmt.Fprintf(stdout,
				"Media worker: claimed %d, succeeded %d, retried %d, dead %d, cancelled %d\n",
				summary.Claimed, summary.Succeeded, summary.Retried, summary.Dead, summary.Cancelled,
			); err != nil {
				return err
			}
		}
		if !watch {
			return nil
		}
		if summary.Claimed >= maximumJobs {
			continue
		}
		if !waitForWorkerPoll(ctx, pollInterval) {
			return nil
		}
	}
}

func runEmbeddingWorkerBatches(ctx context.Context, worker *workers.EmbeddingWorker, maximumJobs int,
	watch bool, pollInterval time.Duration, jsonOutput bool, stdout io.Writer,
) error {
	for {
		summary, err := worker.RunOnce(ctx, maximumJobs)
		if err != nil {
			if errors.Is(err, context.Canceled) && ctx.Err() != nil {
				return nil
			}
			return err
		}
		if !watch || summary.Claimed > 0 {
			if jsonOutput {
				if err := writeJSON(stdout, summary); err != nil {
					return fmt.Errorf("write embedding worker JSON: %w", err)
				}
			} else if _, err := fmt.Fprintf(stdout,
				"Embedding worker: claimed %d, succeeded %d, retried %d, dead %d, cancelled %d\n",
				summary.Claimed, summary.Succeeded, summary.Retried, summary.Dead, summary.Cancelled); err != nil {
				return err
			}
		}
		if !watch {
			return nil
		}
		if summary.Claimed >= maximumJobs {
			continue
		}
		if !waitForWorkerPoll(ctx, pollInterval) {
			return nil
		}
	}
}

type sourceReconcileScheduler interface {
	ScheduleReconciliations(context.Context, time.Duration, int) (gallerysource.ReconcileScheduleResult, error)
}

type sourceWorkerBatchRunner interface {
	RunOnce(context.Context, int) (workers.SourceSummary, error)
}

func runSourceWorkerBatches(ctx context.Context, worker sourceWorkerBatchRunner, scheduler sourceReconcileScheduler,
	maximumJobs int, watch bool, pollInterval, schedulerInterval, reconcileInterval time.Duration,
	scheduleBatch int, jsonOutput bool, stdout io.Writer) error {
	var nextSchedule time.Time
	cleanupFailureNoted := false
	for {
		if watch && (nextSchedule.IsZero() || !time.Now().Before(nextSchedule)) {
			scheduled, err := scheduler.ScheduleReconciliations(ctx, reconcileInterval, scheduleBatch)
			if err != nil {
				if errors.Is(err, context.Canceled) && ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("schedule source reconciliations: %w", err)
			}
			nextSchedule = time.Now().Add(schedulerInterval)
			if scheduled.Created > 0 {
				if _, err := fmt.Fprintf(stdout, "Source scheduler: eligible %d, queued %d\n",
					scheduled.Eligible, scheduled.Created); err != nil {
					return err
				}
			}
		}
		summary, err := worker.RunOnce(ctx, maximumJobs)
		if err != nil {
			if errors.Is(err, context.Canceled) && ctx.Err() != nil {
				return nil
			}
			return err
		}
		if !watch || summary.Claimed > 0 || summary.InputsReclaimed > 0 ||
			(summary.InputCleanupFailed > 0 && !cleanupFailureNoted) {
			if jsonOutput {
				if err := writeJSON(stdout, summary); err != nil {
					return fmt.Errorf("write source worker JSON: %w", err)
				}
			} else if _, err := fmt.Fprintf(stdout,
				"Source worker: claimed %d, succeeded %d, retried %d, dead %d, cancelled %d, inputs reclaimed %d, cleanup failures %d\n",
				summary.Claimed, summary.Succeeded, summary.Retried, summary.Dead, summary.Cancelled,
				summary.InputsReclaimed, summary.InputCleanupFailed); err != nil {
				return err
			}
		}
		cleanupFailureNoted = summary.InputCleanupFailed > 0
		if !watch {
			return nil
		}
		if summary.InputCapacityDeferred > 0 {
			if !waitForWorkerPoll(ctx, pollInterval) {
				return nil
			}
			continue
		}
		if summary.Claimed >= maximumJobs {
			continue
		}
		if !waitForWorkerPoll(ctx, pollInterval) {
			return nil
		}
	}
}

func waitForWorkerPoll(ctx context.Context, interval time.Duration) bool {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func defaultWorkerID() string {
	hostname, err := os.Hostname()
	if err != nil || strings.TrimSpace(hostname) == "" {
		hostname = "host"
	}
	identifier := fmt.Sprintf("%s:%d", hostname, os.Getpid())
	if len(identifier) > 200 {
		identifier = identifier[:200]
	}
	return identifier
}
