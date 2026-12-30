package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/announce"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/computer"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/encryptionkey"
	"github.com/lukaszliniewicz/carlina-gallery/internal/faces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/managedpurge"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	gallerysource "github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/workers"
	"golang.org/x/sync/errgroup"
)

func runWorker(args []string, stdout io.Writer, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("worker requires a target; supported targets: media, source, embedding")
	}
	switch args[0] {
	case "media":
		return runMediaWorker(args[1:], stdout, stderr)
	case "source":
		return runSourceWorker(args[1:], stdout, stderr)
	case "embedding":
		return runEmbeddingWorker(args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unsupported worker target %q; supported targets: media, source, embedding", args[0])
	}
}

func runEmbeddingWorker(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd worker embedding", flag.ContinueOnError)
	flags.SetOutput(stderr)
	timeout := flags.Duration("job-timeout", 5*time.Minute, "maximum time for one photo")
	watch := flags.Bool("watch", false, "keep looking for photos without a vector")
	pollInterval := flags.Duration("poll-interval", 2*time.Second, "shortest pause between two looks in watch mode")
	jsonOutput := flags.Bool("json", false, "write the summary as JSON")
	observabilityAddress := flags.String("observability-address", "", "private metrics host:port; overrides CARLINA_OBSERVABILITY_ADDRESS")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected embedding worker argument %q", flags.Arg(0))
	}
	if *timeout < time.Second || *timeout > 23*time.Hour {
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
	ctx, closeObservability, err := startWorkerObservability(ctx, cfg, "embedding", *observabilityAddress)
	if err != nil {
		return err
	}
	defer closeObservability()
	startupContext, finishStartup := observability.Start(ctx, observability.StartupRuntime)
	defer finishStartup(observability.Failed)
	dependencies, err := openEmbeddingDependencies(startupContext, cfg)
	if err != nil {
		return err
	}
	defer dependencies.Close()
	if _, err := dependencies.ai.Registry(ctx); err != nil {
		// The worker keeps waiting: an administrator can repair the settings in
		// the running gallery.
		fmt.Fprintf(stderr, "embedding work is paused because its settings cannot be used: %v\n", err)
	}
	stores, err := openEmbeddingStores(cfg)
	if err != nil {
		return err
	}
	if _, err := media.Confinement(ctx); err != nil {
		return fmt.Errorf("programs that open photos would have all rights of the gallery: %w", err)
	}
	worker, err := workers.NewEmbedding(dependencies.search, dependencies.ai, stores, media.NewConverter(0), // It sees every photo once.
		workers.EmbeddingOptions{Timeout: *timeout, MaximumBytes: cfg.EmbeddingMaxImageBytes})
	if err != nil {
		return err
	}
	finishStartup(observability.OK)
	return runEmbeddingPasses(ctx, worker, *watch, *pollInterval, *jsonOutput, stdout)
}

// openEmbeddingStores opens only pre-existing stores because embedding jobs
// consume immutable originals and previews. Keeping this separate from the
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
	previewStore, err := storage.NewReadOnlyLocalStore(cfg.PreviewStoreKey, cfg.PreviewDirectory)
	if err != nil {
		return nil, fmt.Errorf("open preview store: %w", err)
	}
	stores = append(stores, previewStore)
	return stores, nil
}

// What one worker for images takes on. A photo beyond these limits is reported as
// too large instead of filling the memory. How large a file may be is decided
// when it comes in, so its bytes are only bound by the highest setting.
const (
	maximumImageBytes         = importsettings.LargestAllowedBytes
	maximumImagePixels  int64 = 250_000_000
	maximumImageSide          = 65_535
	maximumPreviewBytes int64 = 512 << 20

	// Every program for images has one thread, because there are several at a time.
	imageToolThreads      = 1
	imageToolCheckTimeout = 30 * time.Second
)

func runMediaWorker(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd worker media", flag.ContinueOnError)
	flags.SetOutput(stderr)
	maximumJobs := flags.Int("max-jobs", 1, "maximum currently queued jobs to consume")
	workerID := flags.String("worker-id", defaultWorkerID(), "durable lease owner identity")
	jobTimeout := flags.Duration("job-timeout", 15*time.Minute, "maximum time for one inspection or preview operation")
	const models = "/usr/local/share/carlina-gallery/"
	tools := media.Tools{Pictures: media.PicturesProgram, Faces: "carlina-faces", FaceModel: models + "yunet.onnx", SFaceModel: models + "sface.onnx"}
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
	previewStore, err := storage.NewLocalStore(cfg.PreviewStoreKey, cfg.PreviewDirectory)
	if err != nil {
		return fmt.Errorf("prepare preview store: %w", err)
	}
	stores = append(stores, previewStore)
	inspector, err := media.NewVIPSInspector(media.InspectionOptions{
		VIPSCommand:               tools.VIPS,
		RawCaptureMetadataCommand: tools.LibRaw,
		VIPSHeaderCommand:         tools.VIPSHeader,
		PicturesCommand:           tools.Pictures,
		ICCProfile:                tools.ICCProfile,
		VIPSConcurrency:           imageToolThreads,
		MaximumBytes:              maximumImageBytes,
		MaximumPixels:             maximumImagePixels,
		MaximumDimension:          maximumImageSide,
	})
	if err != nil {
		return err
	}
	renderer, err := media.NewRenderer(media.RendererOptions{
		VIPSCommand: tools.VIPS, ICCProfile: tools.ICCProfile,
		VIPSConcurrency:    imageToolThreads,
		MaximumSourceBytes: maximumImageBytes, MaximumOutputBytes: maximumPreviewBytes,
		PicturesCommand: tools.Pictures, FacesCommand: tools.Faces, FaceModel: tools.FaceModel, SFaceModel: tools.SFaceModel,
		BuffaloLModel: filepath.Join(cfg.ModelDirectory, faces.BuffaloLFile), CameraPictureCommand: tools.LibRaw,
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
	previewRepository := previews.New(pool, jobRepository)
	logger := newLogger(cfg.LogFormat, stderr)
	here, err := computer.Look(cfg.PreviewDirectory)
	if err != nil {
		logger.Warn("photos are read as on a small computer, because the memory is not known", "error", observability.Cause(err))
	}
	importSettings := importsettings.New(settings.NewRecords(pool))
	worker, err := workers.NewMedia(
		catalogRepository,
		jobRepository,
		stores,
		inspector,
		workers.MediaOptions{
			WorkerID: strings.TrimSpace(*workerID), JobTimeout: *jobTimeout,
			Logger: logger,
			AtOnce: func(ctx context.Context) (int, error) {
				limits, err := importSettings.Limits(ctx)
				return limits.Pace.AtOnce(here), err
			},
			Memory:   importsettings.MemoryOn(here),
			Previews: previewRepository, PreviewRenderer: renderer,
			Faces: faces.New(pool, jobRepository, previewRepository), FaceFinder: renderer,
			DeepZoomRenderer: renderer, MaximumTileBytes: maximumPreviewBytes,
			MaximumSourcePixels:    maximumImagePixels,
			MaximumSourceDimension: maximumImageSide,
		},
	)
	if err != nil {
		return err
	}
	searchRepository, err := search.NewRepository(pool, jobRepository)
	if err != nil {
		return err
	}
	ownModel, err := worker.NewOwnModel(search.OwnModel{Repository: searchRepository}, workers.OwnModelOptions{
		Directory: cfg.ModelDirectory, Stores: stores, Logger: logger,
		Threads: func(ctx context.Context) (int, error) {
			limits, err := importSettings.Limits(ctx)
			return limits.Pace.ModelThreads(here), err
		},
	})
	if err != nil {
		return err
	}
	finishStartup(observability.OK)
	// The upkeep does not wait for a moment without photos, and no photo waits for it.
	group, groupContext := errgroup.WithContext(ctx)
	group.Go(func() error {
		return runMediaWorkerBatches(groupContext, worker, *maximumJobs, *watch, *pollInterval, jobRepository.Urgent(groupContext, "media"), *jsonOutput, stdout)
	})
	if *watch {
		group.Go(func() error { return keepPreviewsUp(groupContext, worker, *pollInterval, stderr) })
		group.Go(func() error {
			for groupContext.Err() == nil {
				if err := runEmbeddingPasses(groupContext, ownModel, true, *pollInterval, false, stdout); err != nil {
					logger.Error("search by meaning does not go on", "error", observability.Cause(err))
					waitForWorkerPoll(groupContext, time.Minute)
				}
			}
			return nil
		})
	}
	return group.Wait()
}

func runSourceWorker(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd worker source", flag.ContinueOnError)
	flags.SetOutput(stderr)
	maximumJobs := flags.Int("max-jobs", 1, "maximum currently queued jobs to consume, besides scans and imports")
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
		cfg.ManagedOriginalDirectory, cfg.PreviewDirectory)
	if err != nil {
		return fmt.Errorf("load the folders on this server: %w", err)
	}
	if cfg.DatabaseURL != "" && cfg.CredentialKeyFile == "" {
		return fmt.Errorf("a credential key is required for the database-backed source worker")
	}
	cacheStore, err := storage.NewLocalStore(cfg.PreviewStoreKey, cfg.PreviewDirectory)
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
	if strings.TrimSpace(cfg.CredentialKeyFile) == "" {
		return errors.New("source worker credential key is unavailable")
	}
	credentialCipher, err := encryptionkey.Load(ctx, pool, cfg.CredentialKeyFile)
	if err != nil {
		return err
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: *jobTimeout + time.Minute})
	if err != nil {
		return err
	}
	passwordHasher, err := identity.NewArgon2idHasher(identity.DefaultArgon2Parameters())
	if err != nil {
		return fmt.Errorf("prepare source worker password hasher: %w", err)
	}
	identityRepository, err := identity.NewWithOptions(pool, passwordHasher, identity.SessionPolicy{
		IdleTimeout: cfg.AuthSessionIdle, AbsoluteTimeout: cfg.AuthSessionAbsolute,
		LoginFailureLimit: int(cfg.AuthLoginFailureLimit),
		LoginLockDuration: cfg.AuthLoginLockDuration, PasswordConcurrency: int(cfg.AuthPasswordConcurrency),
	}, identity.RepositoryOptions{CredentialCipher: credentialCipher})
	if err != nil {
		return fmt.Errorf("prepare source worker identity repository: %w", err)
	}
	settingRecords := settings.NewRecords(pool)
	importSettings := importsettings.New(settingRecords)
	nextcloudServers, err := nextcloud.NewServers(
		nextcloudsettings.New(settingRecords, identityRepository), cfg.NextcloudRequestTimeout)
	if err != nil {
		return fmt.Errorf("prepare source worker Nextcloud connection: %w", err)
	}
	defer nextcloudServers.Close()
	sourceRepository, err := gallerysource.NewRepository(pool)
	if err != nil {
		return err
	}
	catalogRepository, err := catalog.NewWithJobs(pool, jobRepository)
	if err != nil {
		return err
	}
	cacher, err := catalog.NewSourceInputMaterializer(catalogRepository, cacheStore)
	if err != nil {
		return err
	}
	options := gallerysource.CoordinatorOptions{
		RemoteConcurrency: int(cfg.NextcloudConcurrency), ImportLimits: importSettings,
		OriginalTimeout: cfg.SourceOriginalTimeout, LocalRoots: localRoots,
		SourceInputAdmission: cacher,
	}
	materializer, err := gallerysource.NewCoordinatorWithOptions(sourceRepository, identityRepository, nextcloudServers, options)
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
	mutationProcessor.Folders, mutationProcessor.ErrorOutput = materializer, stderr
	workerOptions := workers.SourceOptions{WorkerID: strings.TrimSpace(*workerID), JobTimeout: *jobTimeout}
	worker, err := workers.NewSource(jobRepository, materializer, workerOptions, mutationProcessor)
	if err != nil {
		return err
	}
	imports, err := workers.NewImports(jobRepository, materializer, cacher, workerOptions)
	if err != nil {
		return err
	}
	purgeProcessor, err := managedpurge.NewProcessor(pool, jobRepository, purgeStores)
	if err != nil {
		return fmt.Errorf("prepare managed purge authority: %w", err)
	}
	purgeProcessor.Folders = materializer
	worker.SetManagedPurgeProcessor(purgeProcessor)
	teller := announce.NewTeller(pool, credentialCipher, materializer, localRoots.Name)
	finishStartup(observability.OK)
	// Each step can find something to do for the next one.
	steps := []func(context.Context) error{
		func(ctx context.Context) error {
			return runSourceWorkerBatches(ctx, worker, *maximumJobs, *watch, *pollInterval, *jsonOutput, stdout)
		},
		func(ctx context.Context) error { return materializer.RunScans(ctx, *pollInterval, !*watch, stderr) },
		func(ctx context.Context) error {
			return imports.Run(ctx, *pollInterval, jobRepository.Urgent(ctx, "source"), !*watch, stderr)
		},
		func(ctx context.Context) error {
			return teller.Run(ctx, *pollInterval, !*watch, stderr)
		},
	}
	if !*watch {
		for _, step := range steps {
			if err := step(ctx); err != nil {
				return err
			}
		}
		return materializer.CountPhotos(ctx)
	}
	// Here they do not wait for each other.
	group, groupContext := errgroup.WithContext(ctx)
	for _, step := range steps {
		group.Go(func() error { return step(groupContext) })
	}
	return group.Wait()
}

type mediaWorkerBatchRunner interface {
	RunOnce(context.Context, int) (workers.MediaSummary, error)
}

func runMediaWorkerBatches(ctx context.Context, worker mediaWorkerBatchRunner, maximumJobs int, watch bool,
	pollInterval time.Duration, urgent <-chan struct{}, jsonOutput bool, stdout io.Writer) error {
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
		if summary.Claimed < maximumJobs && !waitForJobs(ctx, pollInterval, urgent) {
			return nil
		}
	}
}

type previewKeeper interface {
	MaintainPreviews(context.Context) error
}

func keepPreviewsUp(ctx context.Context, worker previewKeeper, pollInterval time.Duration, stderr io.Writer) error {
	for {
		if err := worker.MaintainPreviews(ctx); err != nil && ctx.Err() == nil {
			fmt.Fprintf(stderr, "the upkeep of previews failed: %v\n", err) //nolint:errcheck
		}
		if !waitForWorkerPoll(ctx, pollInterval) {
			return nil
		}
	}
}

type embeddingPasses interface {
	RunOnce(context.Context) (workers.EmbeddingSummary, error)
}

func runEmbeddingPasses(ctx context.Context, worker embeddingPasses, watch bool, pollInterval time.Duration,
	jsonOutput bool, stdout io.Writer,
) error {
	for {
		started := time.Now()
		summary, err := worker.RunOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if jsonOutput {
			err = writeJSON(stdout, summary)
		} else if !watch || summary.Embedded+summary.Failed > 0 {
			_, err = fmt.Fprintf(stdout, "Embedding worker: embedded %d, failed %d, skipped %d\n",
				summary.Embedded, summary.Failed, summary.Skipped)
		}
		if err != nil {
			return fmt.Errorf("write what the embedding worker did: %w", err)
		}
		if !watch {
			return nil
		}
		if summary.More {
			continue
		}
		// In a large gallery, a look without a result takes half a second. It must
		// not keep the database busy all day.
		pause := max(pollInterval, min(50*time.Since(started), time.Minute))
		if !waitForWorkerPoll(ctx, pause) {
			return nil
		}
	}
}

type sourceWorkerBatchRunner interface {
	RunOnce(context.Context, int) (workers.SourceSummary, error)
}

func runSourceWorkerBatches(ctx context.Context, worker sourceWorkerBatchRunner, maximumJobs int, watch bool,
	pollInterval time.Duration, jsonOutput bool, stdout io.Writer) error {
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
					return fmt.Errorf("write source worker JSON: %w", err)
				}
			} else if _, err := fmt.Fprintf(stdout,
				"Source worker: claimed %d, succeeded %d, retried %d, dead %d, cancelled %d\n",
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

func waitForWorkerPoll(ctx context.Context, interval time.Duration) bool {
	return waitForJobs(ctx, interval, nil)
}

// waitForJobs also ends when there is a job that somebody waits for.
func waitForJobs(ctx context.Context, interval time.Duration, urgent <-chan struct{}) bool {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-urgent:
		return true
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
