package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/app"
	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mapruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourceconfig"
)

var (
	version        = "dev"
	commit         = "none"
	buildTime      = "unknown"
	sourceModified = "unknown"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "galleryd: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	build := buildinfo.Current(version, commit, buildTime, sourceModified)
	return runArgs(os.Args[1:], build, os.Stdout, os.Stderr)
}

func runArgs(args []string, build buildinfo.Info, stdout io.Writer, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "doctor" {
		return runDoctor(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "migrate" {
		return runMigrate(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "catalog" {
		return runCatalog(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "worker" {
		return runWorker(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "admin" {
		return runAdmin(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "settings" {
		return runSettings(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "media-runtime" {
		return runMediaRuntime(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "credentials" {
		return runCredentials(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "setup" {
		return runSetup(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "mcp" {
		return runMCP(args[1:], build, stdout, stderr)
	}

	flags := flag.NewFlagSet("galleryd", flag.ContinueOnError)
	flags.SetOutput(stderr)
	showVersion := flags.Bool("version", false, "print build information and exit")
	flags.Usage = func() {
		fmt.Fprintln(stderr, "Usage: galleryd [--version]")
		fmt.Fprintln(stderr, "       galleryd doctor media [--json] [--suite quick|release|cohort] [--iterations 1..20] [--raw-fixture ABSOLUTE_FILE] [--include-lightbox] [--cohort-target-profile recommended|browsing-jpeg] [--vips-command PATH] [--libraw-capabilities-command PATH] [--icc-profile PATH] [--timeout DURATION]")
		fmt.Fprintln(stderr, "       galleryd doctor database [--json] [--timeout DURATION]")
		fmt.Fprintln(stderr, "       galleryd doctor jobs [--json] [--timeout DURATION]")
		fmt.Fprintln(stderr, "       galleryd doctor embeddings [--json] [--timeout DURATION]")
		fmt.Fprintln(stderr, "       galleryd migrate [--json] [--timeout DURATION]")
		fmt.Fprintln(stderr, "       galleryd catalog ingest --library-key KEY --file PATH --idempotency-key KEY [--media-type TYPE] [--json]")
		fmt.Fprintln(stderr, "       galleryd catalog reclaim-derivatives --library-key KEY [--limit N] [--cursor TOKEN] [--confirm DIGEST] [--json]")
		fmt.Fprintln(stderr, "       galleryd worker media [--max-jobs N] [--worker-id ID] [--watch] [--poll-interval DURATION] --vips-command PATH --vipsheader-command PATH --libraw-capabilities-command PATH [--icc-profile PATH] [--json]")
		fmt.Fprintln(stderr, "       galleryd worker source [--max-jobs N] [--worker-id ID] [--job-timeout DURATION] [--watch] [--poll-interval DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd worker embedding [--max-jobs N] [--worker-id ID] [--job-timeout DURATION] [--expansion-size N] [--purge-size N] [--watch] [--poll-interval DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd worker credential [--max-jobs N] [--worker-id ID] [--job-timeout DURATION] [--batch-size N] [--watch] [--poll-interval DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd admin bootstrap --username USER --display-name NAME --password-file PATH [--email EMAIL] [--json]")
		fmt.Fprintln(stderr, "       galleryd settings import-provider-manifest --actor-user-id UUID --file PATH [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd settings validate --actor-user-id UUID --revision-id UUID [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd settings activate --actor-user-id UUID --revision-id UUID --validation-id N --expected-generation N [--reason TEXT] [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd settings status [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd media-runtime stage --actor-user-id UUID [--maximum-inspection-source-bytes BYTES] [--maximum-source-pixels N] [--maximum-source-dimension N] [--maximum-derivative-bytes BYTES] [--maximum-decode-bytes BYTES] [--maximum-active-media-jobs N] [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "         media-runtime stage byte flags are integer bytes and default to the authority's bounded defaults")
		fmt.Fprintln(stderr, "       galleryd media-runtime validate --actor-user-id UUID --profile-id UUID [--vips-command PATH] [--libraw-capabilities-command PATH] [--icc-profile PATH] [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd media-runtime activate --actor-user-id UUID --profile-id UUID --validation-id N --expected-generation N [--reason TEXT] [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd media-runtime status [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd credentials status [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd mcp serve --connection-file ABSOLUTE_FILE")
		fmt.Fprintln(stderr, "       galleryd mcp issue --actor-user-id UUID --library-id UUID --destination LABEL --approve-external-processing --endpoint ORIGIN --connection-file ABSOLUTE_FILE [--allow-managed] [--source-binding-id UUID] [--recipe catalogue|screen] [--expires-in DURATION]")
		fmt.Fprintln(stderr, "       galleryd mcp revoke --actor-user-id UUID --access-id UUID")
		fmt.Fprintln(stderr, "       galleryd credentials rotate --actor-user-id UUID --expected-generation N --expected-source-key-id KEY --request-id ID [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd credentials verify-restore --proof-file PATH [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd credentials retire --actor-user-id UUID --expected-generation N --proof-file PATH --request-id ID [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd setup apply --release-dir ABSOLUTE_DIR --public-origin ORIGIN --active-key-id ID [--nextcloud-origin ORIGIN] [--data-root ABSOLUTE_DIR] [--listen-origin ORIGIN] [--profile ubuntu-24.04|wsl2] [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd setup update --release-dir ABSOLUTE_DIR [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd setup rollback [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd setup recover [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd setup repair --yes [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd setup backup --receipt-file ABSOLUTE_FILE [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd setup restore --backup-dir ABSOLUTE_DIR --receipt-file ABSOLUTE_FILE --yes [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd setup restore --clean-host --release-dir ABSOLUTE_CANONICAL_DIR --backup-dir ABSOLUTE_DIR --receipt-file ABSOLUTE_FILE --yes [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd setup uninstall --yes [--timeout DURATION] [--json]")
		fmt.Fprintln(stderr, "       galleryd setup check [--json] [--timeout DURATION] [--target auto|current|candidate]")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if *showVersion {
		_, err := fmt.Fprintf(stdout, "Carlina Gallery %s (commit %s, built %s)\n", build.Version, build.Commit, build.BuildTime)
		return err
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	logger := newLogger(cfg.LogFormat)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return app.Run(ctx, cfg, build, logger)
}

func runDoctor(args []string, stdout io.Writer, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("doctor requires a target; supported targets: media, database, jobs, embeddings")
	}
	switch args[0] {
	case "media":
		return runMediaDoctor(args[1:], stdout, stderr)
	case "database":
		return runDatabaseDoctor(args[1:], stdout, stderr)
	case "jobs":
		return runJobsDoctor(args[1:], stdout, stderr)
	case "embeddings":
		return runEmbeddingDoctor(args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unsupported doctor target %q; supported targets: media, database, jobs, embeddings", args[0])
	}
}

func runJobsDoctor(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd doctor jobs", flag.ContinueOnError)
	flags.SetOutput(stderr)
	jsonOutput := flags.Bool("json", false, "write the report as JSON")
	timeout := flags.Duration("timeout", 15*time.Second, "overall probe timeout")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected jobs doctor argument %q", flags.Arg(0))
	}
	if *timeout <= 0 {
		return fmt.Errorf("--timeout must be positive")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	probeContext, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	pool, err := database.Open(probeContext, cfg.DatabaseURL, database.PoolSettings{
		MaxConnections: cfg.DatabaseMaxConns,
		MinConnections: cfg.DatabaseMinConns,
		ConnectTimeout: cfg.DatabaseConnect,
	})
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := database.RequireCurrent(probeContext, pool); err != nil {
		return err
	}

	report := jobs.Inspect(probeContext, pool)
	if *jsonOutput {
		if err := writeJSON(stdout, report); err != nil {
			return fmt.Errorf("write jobs doctor JSON: %w", err)
		}
	} else if err := jobs.WriteDoctorText(stdout, report); err != nil {
		return fmt.Errorf("write jobs doctor report: %w", err)
	}
	if !report.Healthy() {
		return fmt.Errorf("jobs doctor failed")
	}
	return nil
}

func runMediaDoctor(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd doctor media", flag.ContinueOnError)
	flags.SetOutput(stderr)
	jsonOutput := flags.Bool("json", false, "write the report as JSON")
	vipsCommand := flags.String("vips-command", "vips", "libvips command path")
	libRawCapabilitiesCommand := flags.String("libraw-capabilities-command", "", "private LibRaw capabilities command path")
	suite := flags.String("suite", media.DoctorSuiteRelease, "probe suite: quick, release, or cohort")
	iterations := flags.Int("iterations", 3, "cohort iterations (1..20)")
	rawFixture := flags.String("raw-fixture", "", "cohort-only absolute RAW fixture path")
	includeLightbox := flags.Bool("include-lightbox", false, "cohort-only: include the 1440-pixel lightbox target")
	cohortTargetProfile := flags.String("cohort-target-profile", media.CohortTargetProfileRecommended, "cohort targets: recommended or browsing-jpeg")
	iccProfile := flags.String("icc-profile", "", "bounded sRGB ICC profile path; release suite auto-discovers common system profiles")
	timeout := flags.Duration("timeout", 5*time.Minute, "overall probe timeout")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected media doctor argument %q", flags.Arg(0))
	}
	if strings.TrimSpace(*vipsCommand) == "" {
		return fmt.Errorf("--vips-command must not be empty")
	}
	if *suite != media.DoctorSuiteQuick && *suite != media.DoctorSuiteRelease && *suite != media.DoctorSuiteCohort {
		return fmt.Errorf("--suite must be quick, release, or cohort")
	}
	if !media.ValidCohortTargetProfile(*cohortTargetProfile) {
		return fmt.Errorf("--cohort-target-profile must be recommended or browsing-jpeg")
	}
	cohortOnly := false
	flags.Visit(func(current *flag.Flag) {
		if current.Name == "iterations" || current.Name == "raw-fixture" || current.Name == "include-lightbox" || current.Name == "cohort-target-profile" {
			cohortOnly = true
		}
	})
	if *suite != media.DoctorSuiteCohort && cohortOnly {
		return fmt.Errorf("--iterations, --raw-fixture, --include-lightbox, and --cohort-target-profile require --suite cohort")
	}
	if *suite == media.DoctorSuiteCohort && *cohortTargetProfile == media.CohortTargetProfileBrowsingJPEG && *includeLightbox {
		return fmt.Errorf("--include-lightbox cannot be combined with --cohort-target-profile browsing-jpeg")
	}
	if *suite == media.DoctorSuiteCohort && !media.ValidCohortIterations(*iterations) {
		return fmt.Errorf("--iterations must be between 1 and 20 for --suite cohort")
	}
	if *timeout <= 0 {
		return fmt.Errorf("--timeout must be positive")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	report := media.ProbeCodecs(ctx, media.DoctorOptions{
		VIPSCommand:               *vipsCommand,
		LibRawCapabilitiesCommand: *libRawCapabilitiesCommand,
		Timeout:                   *timeout,
		Suite:                     *suite,
		ICCProfile:                *iccProfile,
		CohortIterations:          *iterations,
		CohortRawFixture:          *rawFixture,
		CohortIncludeLightbox:     *includeLightbox,
		CohortTargetProfile:       *cohortTargetProfile,
	})

	if *jsonOutput {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(report); err != nil {
			return fmt.Errorf("write media doctor JSON: %w", err)
		}
	} else if err := media.WriteDoctorText(stdout, report); err != nil {
		return fmt.Errorf("write media doctor report: %w", err)
	}

	if !report.Healthy() {
		return fmt.Errorf("media doctor failed")
	}
	return nil
}

func runDatabaseDoctor(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd doctor database", flag.ContinueOnError)
	flags.SetOutput(stderr)
	jsonOutput := flags.Bool("json", false, "write the report as JSON")
	timeout := flags.Duration("timeout", 15*time.Second, "overall probe timeout")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected database doctor argument %q", flags.Arg(0))
	}
	if *timeout <= 0 {
		return fmt.Errorf("--timeout must be positive")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	probeContext, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	pool, err := database.Open(probeContext, cfg.DatabaseURL, database.PoolSettings{
		MaxConnections: cfg.DatabaseMaxConns,
		MinConnections: cfg.DatabaseMinConns,
		ConnectTimeout: cfg.DatabaseConnect,
	})
	if err != nil {
		return err
	}
	defer pool.Close()

	report := database.Inspect(probeContext, pool)
	if *jsonOutput {
		if err := writeJSON(stdout, report); err != nil {
			return fmt.Errorf("write database doctor JSON: %w", err)
		}
	} else if err := database.WriteDoctorText(stdout, report); err != nil {
		return fmt.Errorf("write database doctor report: %w", err)
	}
	if !report.Healthy() {
		return fmt.Errorf("database doctor failed")
	}
	return nil
}

func runMigrate(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd migrate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	jsonOutput := flags.Bool("json", false, "write the result as JSON")
	timeout := flags.Duration("timeout", 2*time.Minute, "migration timeout")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected migrate argument %q", flags.Arg(0))
	}
	if *timeout <= 0 {
		return fmt.Errorf("--timeout must be positive")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	migrationContext, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	pool, err := database.Open(migrationContext, cfg.DatabaseURL, database.PoolSettings{
		MaxConnections: cfg.DatabaseMaxConns,
		MinConnections: 0,
		ConnectTimeout: cfg.DatabaseConnect,
	})
	if err != nil {
		return err
	}
	defer pool.Close()

	// `galleryd migrate` is the standalone/manual-development bootstrap. It
	// seeds both schema-16's source authority and schema-72's map authority on
	// the migration connection, keeping a fresh retry atomic with the migration
	// advisory lock. Local fixtures are browser-only and therefore seed the
	// disabled database profile.
	mapInput := mapRuntimeDocumentInput(cfg)
	result, err := database.ApplyMigrationsWithPhases(migrationContext, pool, []database.MigrationPhase{
		{Version: 16, Apply: sourceconfig.InitializeEmptyIfFreshTx},
		{Version: 72, Apply: func(phaseCtx context.Context, tx pgx.Tx) error {
			_, err := mapruntime.SynchronizeInitialTx(phaseCtx, tx, mapInput)
			return err
		}},
	})
	if err != nil {
		return err
	}
	if *jsonOutput {
		if err := writeJSON(stdout, result); err != nil {
			return fmt.Errorf("write migration JSON: %w", err)
		}
		return nil
	}
	if _, err := fmt.Fprintf(stdout, "Database migration: %s (version %d/%d)\n", result.Status, result.CurrentVersion, result.LatestVersion); err != nil {
		return err
	}
	for _, migration := range result.Applied {
		if _, err := fmt.Fprintf(stdout, "applied %06d_%s (%d ms)\n", migration.Version, migration.Name, migration.ExecutionMS); err != nil {
			return err
		}
	}
	if len(result.Applied) == 0 {
		_, err := fmt.Fprintln(stdout, "no pending migrations")
		return err
	}
	return nil
}

func mapRuntimeDocumentInput(cfg config.Config) mapruntime.DocumentInput {
	input := mapruntime.DocumentInput{Profile: mapruntime.ProfileDisabled}
	if cfg.MapProfile == mapruntime.ProfileOpenVector {
		input.Profile = mapruntime.ProfileOpenVector
		input.OpenVector = cfg.MapOpenVector
	}
	return input
}

func writeJSON(writer io.Writer, value any) error {
	encoder := json.NewEncoder(writer)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func newLogger(format string) *slog.Logger {
	options := &slog.HandlerOptions{Level: slog.LevelInfo}
	if format == "json" {
		return slog.New(slog.NewJSONHandler(os.Stdout, options))
	}
	return slog.New(slog.NewTextHandler(os.Stdout, options))
}
