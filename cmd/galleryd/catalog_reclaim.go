package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

var derivativeReclaimDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func runCatalogReclaimDerivatives(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd catalog reclaim-derivatives", flag.ContinueOnError)
	flags.SetOutput(stderr)
	libraryKey := flags.String("library-key", "", "stable target library key")
	limit := flags.Int("limit", 16, "maximum cached objects in this pass (1 to 50)")
	cursor := flags.String("cursor", "", "opaque next_cursor from the preceding preview")
	confirm := flags.String("confirm", "", "apply only the exact digest returned by a fresh preview")
	jsonOutput := flags.Bool("json", false, "write bounded aggregate results as JSON")
	timeout := flags.Duration("timeout", 5*time.Minute, "operation timeout (positive, at most 15m)")
	flags.Usage = func() {
		fmt.Fprintln(stderr, "Usage: galleryd catalog reclaim-derivatives --library-key KEY [options]")
		fmt.Fprintln(stderr, "Preview is the default. Add --confirm DIGEST with the same library, limit and cursor to apply that exact preview.")
		fmt.Fprintln(stderr, "Only obsolete cached derivatives are eligible; originals, current outputs and protected inputs remain.")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected derivative reclamation argument")
	}
	*libraryKey = strings.TrimSpace(*libraryKey)
	if *libraryKey == "" || len(*libraryKey) > 200 {
		return fmt.Errorf("--library-key is required and must be at most 200 bytes")
	}
	if *limit < 1 || *limit > 50 {
		return fmt.Errorf("--limit must be between 1 and 50")
	}
	if len(*cursor) > 2048 {
		return fmt.Errorf("--cursor is invalid")
	}
	if *confirm != "" && !derivativeReclaimDigestPattern.MatchString(*confirm) {
		return fmt.Errorf("--confirm must be the digest from a fresh preview")
	}
	if *timeout <= 0 || *timeout > 15*time.Minute {
		return fmt.Errorf("--timeout must be positive and at most 15m")
	}

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("derivative reclamation configuration is unavailable")
	}
	// Preview opens only the existing store. A typo must not create a new root,
	// staging directory, probe file or mutation-guard inode.
	readStore, err := storage.NewReadOnlyLocalStore(cfg.DerivativeStoreKey, cfg.DerivativeDirectory)
	if err != nil {
		return fmt.Errorf("configured derivative store is unavailable")
	}
	var store storage.ObjectStore = readStore
	if *confirm != "" {
		store, err = storage.NewLocalStore(cfg.DerivativeStoreKey, cfg.DerivativeDirectory)
		if err != nil {
			return fmt.Errorf("configured derivative store is not writable")
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	pool, repository, err := openCatalogRepository(ctx, cfg)
	if err != nil {
		return fmt.Errorf("derivative reclamation database is unavailable or needs migration")
	}
	defer pool.Close()
	library, err := repository.GetLibraryByKey(ctx, *libraryKey)
	if err != nil {
		return fmt.Errorf("derivative reclamation library is unavailable")
	}
	reclaimer, err := catalog.NewDerivativeReclaimer(repository, store)
	if err != nil {
		return derivativeReclaimCommandError(err)
	}
	request := catalog.DerivativeReclaimRequest{
		LibraryID: library.ID, Limit: *limit, Cursor: *cursor, ConfirmDigest: *confirm,
	}
	if *confirm == "" {
		preview, err := reclaimer.Preview(ctx, request)
		if err != nil {
			return derivativeReclaimCommandError(err)
		}
		if *jsonOutput {
			return writeJSON(stdout, preview)
		}
		if _, err = fmt.Fprintf(stdout, "Derivative reclamation preview: %d objects, %d logical cached bytes; mode %s; state %s.\n", preview.Candidates, preview.LogicalBytes, preview.Mode, preview.State); err != nil {
			return err
		}
		if preview.State == "busy" {
			_, err = fmt.Fprintln(stdout, "Image generation is active. Run a fresh preview after it settles.")
			return err
		}
		if preview.Candidates > 0 && preview.Digest != "" {
			if _, err = fmt.Fprintf(stdout, "Apply this preview with --confirm %s and the same library, limit and cursor.\n", preview.Digest); err != nil {
				return err
			}
		}
		if preview.NextCursor != "" {
			_, err = fmt.Fprintf(stdout, "Next scan cursor: %s\n", preview.NextCursor)
		}
		return err
	}
	result, executeErr := reclaimer.Execute(ctx, request)
	if result.State == "" || (result.Mode != "obsolete" && result.Mode != "resume") {
		if executeErr == nil {
			executeErr = catalog.ErrDerivativeReclaimUnavailable
		}
		return derivativeReclaimCommandError(executeErr)
	}
	if *jsonOutput {
		if err = writeJSON(stdout, result); err != nil {
			return err
		}
	} else {
		if _, err = fmt.Fprintf(stdout, "Derivative reclamation %s: %d reclaimed, %d already missing, %d retained; %d logical cached bytes retired.\n", result.State, result.Reclaimed, result.AlreadyMissing, result.Retained, result.ReclaimedLogicalBytes); err != nil {
			return err
		}
	}
	return derivativeReclaimCommandError(executeErr)
}

func derivativeReclaimCommandError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, catalog.ErrDerivativeReclaimInvalidInput):
		return fmt.Errorf("derivative reclamation input is invalid")
	case errors.Is(err, catalog.ErrDerivativeReclaimPreviewChanged):
		return fmt.Errorf("derivative reclamation changed; run a fresh preview before applying")
	case errors.Is(err, storage.ErrReclamationUnsupported):
		return fmt.Errorf("this store cannot safely reclaim derivatives")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("derivative reclamation interrupted; run a fresh preview to resume")
	default:
		return fmt.Errorf("derivative reclamation unavailable; run a fresh preview to inspect pending work")
	}
}
