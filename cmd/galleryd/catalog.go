package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

func runCatalog(args []string, stdout io.Writer, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("catalog requires a target; supported targets: ingest, reclaim-derivatives")
	}
	switch args[0] {
	case "ingest":
		return runCatalogIngest(args[1:], stdout, stderr)
	case "reclaim-derivatives":
		return runCatalogReclaimDerivatives(args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unsupported catalog target; supported targets: ingest, reclaim-derivatives")
	}
}

func runCatalogIngest(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd catalog ingest", flag.ContinueOnError)
	flags.SetOutput(stderr)
	libraryKey := flags.String("library-key", "", "stable target library key")
	filePath := flags.String("file", "", "source image file")
	filename := flags.String("filename", "", "catalog filename; defaults to source basename")
	mediaType := flags.String("media-type", "", "image media type; inferred from a known extension when omitted")
	idempotencyKey := flags.String("idempotency-key", "", "stable key for retrying this logical upload")
	jsonOutput := flags.Bool("json", false, "write the result as JSON")
	timeout := flags.Duration("timeout", 15*time.Minute, "overall operation timeout")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected ingest argument %q", flags.Arg(0))
	}
	if strings.TrimSpace(*libraryKey) == "" {
		return fmt.Errorf("--library-key is required")
	}
	if strings.TrimSpace(*filePath) == "" {
		return fmt.Errorf("--file is required")
	}
	if strings.TrimSpace(*idempotencyKey) == "" {
		return fmt.Errorf("--idempotency-key is required")
	}
	if *timeout <= 0 {
		return fmt.Errorf("--timeout must be positive")
	}
	if strings.TrimSpace(*filename) == "" {
		*filename = filepath.Base(*filePath)
	}
	if strings.TrimSpace(*mediaType) == "" {
		inferred, err := inferOriginalMediaType(*filePath)
		if err != nil {
			return err
		}
		*mediaType = inferred
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.ManagedOriginalDirectory == "" {
		return fmt.Errorf("CARLINA_MANAGED_ORIGINAL_DIRECTORY is required for managed-local catalog commands")
	}
	localStore, err := storage.NewLocalStore(cfg.ManagedOriginalStoreKey, cfg.ManagedOriginalDirectory)
	if err != nil {
		return fmt.Errorf("prepare managed-original store: %w", err)
	}

	source, err := os.Open(*filePath)
	if err != nil {
		return fmt.Errorf("open source image: %w", err)
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return fmt.Errorf("inspect source image: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("source image must be a regular file")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	operationContext, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	pool, repository, err := openCatalogRepository(operationContext, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	limits, err := importsettings.New(settings.NewRecords(pool)).Limits(operationContext)
	if err != nil {
		return err
	}
	if info.Size() > limits.LargestFileBytes {
		return fmt.Errorf("source image is larger than the largest file that the settings for importing allow")
	}
	library, err := repository.GetLibraryByKey(operationContext, *libraryKey)
	if err != nil {
		return err
	}
	if library.OriginalStoreKey != localStore.BackendKey() {
		return catalog.ErrStoreMismatch
	}
	ingestor, err := catalog.NewIngestor(repository, localStore)
	if err != nil {
		return err
	}
	result, err := ingestor.Ingest(operationContext, catalog.UploadRequest{
		IdempotencyKey: *idempotencyKey,
		MaximumBytes:   limits.LargestFileBytes,
		LibraryID:      library.ID,
		MediaType:      *mediaType,
		Filename:       *filename,
	}, source)
	if err != nil {
		return err
	}
	if *jsonOutput {
		if err := writeJSON(stdout, result); err != nil {
			return fmt.Errorf("write managed ingest JSON: %w", err)
		}
		return nil
	}
	action := "replayed"
	if result.Created {
		action = "created"
	}
	_, err = fmt.Fprintf(stdout, "Managed ingest %s: asset %s, revision %s, job %s\n",
		action, result.AssetID, result.RevisionID, result.JobID)
	return err
}

func openCatalogRepository(ctx context.Context, cfg config.Config) (*pgxpool.Pool, *catalog.Repository, error) {
	pool, err := database.Open(ctx, cfg.DatabaseURL, database.PoolSettings{
		MaxConnections: cfg.DatabaseMaxConns,
		MinConnections: 0,
		ConnectTimeout: cfg.DatabaseConnect,
	})
	if err != nil {
		return nil, nil, err
	}
	if err := database.RequireCurrent(ctx, pool); err != nil {
		pool.Close()
		return nil, nil, err
	}
	repository, err := catalog.New(pool)
	if err != nil {
		pool.Close()
		return nil, nil, err
	}
	return pool, repository, nil
}

func inferOriginalMediaType(filePath string) (string, error) {
	if descriptor, ok := imageformat.FromFilename(filePath); ok {
		return descriptor.MIME, nil
	}
	return "", fmt.Errorf("--media-type is required when the source extension is not recognized")
}
