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
	"unicode"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimeconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

const (
	defaultSettingsTimeout = 2 * time.Minute
	maximumSettingsTimeout = 10 * time.Minute
)

var cliUUIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

var (
	errEmbeddingRuntimeInactive = errors.New("embedding runtime is inactive; import, validate, and activate a runtime revision first")
)

// runtimeDependencies is one explicit process-local construction of the
// database-backed embedding runtime authority. Provider-consuming callers also
// receive a resolver; recovery/status callers intentionally do not. No caller
// receives a manifest path or credential envelope.
type runtimeDependencies struct {
	pool     *pgxpool.Pool
	settings *settings.Repository
	jobs     *jobs.Repository
	search   *search.Repository
	resolver *runtimeconfig.Resolver
}

func (dependencies *runtimeDependencies) Close() {
	if dependencies != nil && dependencies.pool != nil {
		dependencies.pool.Close()
	}
}

// openRuntimeDependencies opens one current-schema database, then one
// installation keyring. Runtime-settings consumers require the host key even
// though keyless migration, bootstrap, and database diagnostics share Config.
func openRuntimeDependencies(ctx context.Context, cfg config.Config, jobOptions jobs.Options) (*runtimeDependencies, error) {
	pool, err := database.Open(ctx, cfg.DatabaseURL, database.PoolSettings{
		MaxConnections: cfg.DatabaseMaxConns,
		MinConnections: 0,
		ConnectTimeout: cfg.DatabaseConnect,
	})
	if err != nil {
		return nil, err
	}
	dependencies := &runtimeDependencies{pool: pool}
	if err := database.RequireCurrent(ctx, pool); err != nil {
		dependencies.Close()
		return nil, err
	}
	if strings.TrimSpace(cfg.CredentialKeyFile) == "" {
		dependencies.Close()
		return nil, errors.New("installation credential key is required for runtime settings")
	}
	keyring, err := identity.LoadCredentialKeyring(
		cfg.CredentialKeyFile, cfg.CredentialKeyID, cfg.CredentialPreviousKeysFile)
	if err != nil {
		dependencies.Close()
		return nil, err
	}
	jobRepository, err := jobs.New(pool, jobOptions)
	if err != nil {
		dependencies.Close()
		return nil, err
	}
	credentialKeyAuthority, err := credentialkeys.NewService(pool, jobRepository, keyring)
	if err != nil {
		dependencies.Close()
		return nil, err
	}
	// This process-assembly check is intentionally not a rotation path. A
	// future protected rotation command must use the dedicated authority
	// mutation flow rather than trying to synchronize a changed active key here.
	synchronizeContext, synchronizeCancel := context.WithTimeout(ctx, cfg.CredentialAuthorityTimeout)
	authorityErr := credentialKeyAuthority.Synchronize(synchronizeContext)
	synchronizeCancel()
	if authorityErr != nil {
		dependencies.Close()
		return nil, authorityErr
	}
	searchRepository, err := search.NewRepository(pool, jobRepository)
	if err != nil {
		dependencies.Close()
		return nil, err
	}
	settingsRepository, err := settings.NewRepository(pool, keyring)
	if err != nil {
		dependencies.Close()
		return nil, err
	}
	dependencies.resolver, err = runtimeconfig.NewResolver(settingsRepository, runtimeconfig.AdapterContract)
	if err != nil {
		dependencies.Close()
		return nil, err
	}
	dependencies.settings = settingsRepository
	dependencies.jobs = jobRepository
	dependencies.search = searchRepository
	return dependencies, nil
}

func newRuntimeService(dependencies *runtimeDependencies) (*runtimeconfig.Service, error) {
	if dependencies == nil {
		return nil, errors.New("runtime settings dependencies are unavailable")
	}
	return runtimeconfig.NewService(dependencies.settings, dependencies.search, runtimeconfig.AdapterContract)
}

func runSettings(args []string, stdout io.Writer, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("settings requires a target; supported targets: prepare-embedding-profile, import-provider-manifest, validate, activate, status")
	}
	switch args[0] {
	case "prepare-embedding-profile":
		return runPrepareEmbeddingProfile(args[1:], stdout, stderr)
	case "import-provider-manifest":
		return runSettingsImport(args[1:], stdout, stderr)
	case "validate":
		return runSettingsValidate(args[1:], stdout, stderr)
	case "activate":
		return runSettingsActivate(args[1:], stdout, stderr)
	case "status":
		return runSettingsStatus(args[1:], stdout, stderr)
	default:
		return errors.New("unsupported settings target; supported targets: prepare-embedding-profile, import-provider-manifest, validate, activate, status")
	}
}

func runSettingsImport(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd settings import-provider-manifest", flag.ContinueOnError)
	flags.SetOutput(stderr)
	actorUserID := flags.String("actor-user-id", "", "administrator user UUID recorded in the audit event")
	manifestFile := flags.String("file", "", "legacy provider manifest to import once")
	timeout := flags.Duration("timeout", defaultSettingsTimeout, "bounded import timeout")
	jsonOutput := flags.Bool("json", false, "write the safe result as JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected import-provider-manifest argument")
	}
	if !validCLIActorID(*actorUserID) {
		return errors.New("--actor-user-id must be an administrator UUID")
	}
	if strings.TrimSpace(*manifestFile) == "" {
		return errors.New("--file is required")
	}
	if err := validateSettingsTimeout(*timeout); err != nil {
		return err
	}

	ctx, stop := settingsSignalContext(*timeout)
	defer stop()
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	dependencies, err := openRuntimeDependencies(ctx, cfg, jobs.Options{})
	if err != nil {
		return err
	}
	defer dependencies.Close()
	service, err := newRuntimeService(dependencies)
	if err != nil {
		return err
	}
	result, err := service.ImportLegacy(ctx, strings.TrimSpace(*actorUserID), strings.TrimSpace(*manifestFile), "cli-settings-import")
	if err != nil {
		return err
	}
	projection := safeImportProjection(result)
	if *jsonOutput {
		return writeJSON(stdout, projection)
	}
	if _, err := fmt.Fprintf(stdout, "Imported runtime revision %s (sequence %d)\n", projection.RevisionID, projection.CreationSequence); err != nil {
		return err
	}
	for _, provider := range projection.Providers {
		if _, err := fmt.Fprintf(stdout, "Provider %s: %s\n", provider.ProviderKey, provider.State); err != nil {
			return err
		}
	}
	return nil
}

func runSettingsValidate(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd settings validate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	actorUserID := flags.String("actor-user-id", "", "administrator user UUID recorded in the audit event")
	revisionID := flags.String("revision-id", "", "immutable runtime revision UUID")
	timeout := flags.Duration("timeout", defaultSettingsTimeout, "bounded validation timeout")
	jsonOutput := flags.Bool("json", false, "write the safe result as JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected validate argument")
	}
	if !validCLIActorID(*actorUserID) {
		return errors.New("--actor-user-id must be an administrator UUID")
	}
	if !validCLIRevisionID(*revisionID) {
		return errors.New("--revision-id must be a runtime revision UUID")
	}
	if err := validateSettingsTimeout(*timeout); err != nil {
		return err
	}

	ctx, stop := settingsSignalContext(*timeout)
	defer stop()
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	dependencies, err := openRuntimeDependencies(ctx, cfg, jobs.Options{})
	if err != nil {
		return err
	}
	defer dependencies.Close()
	service, err := newRuntimeService(dependencies)
	if err != nil {
		return err
	}
	result, operationErr := service.Validate(ctx, strings.TrimSpace(*actorUserID), strings.TrimSpace(*revisionID), "cli-settings-validate")
	// A provider/canary failure produces a persisted, safe validation result and
	// an operation error; show that result so the operator can select it for
	// diagnosis. Authorization or persistence failures have no validation ID and
	// must not print a misleading zero-value record.
	if operationErr != nil && result.ValidationID == 0 {
		return operationErr
	}
	if *jsonOutput {
		if err := writeJSON(stdout, result); err != nil {
			return err
		}
	} else if _, err := fmt.Fprintf(stdout, "Validation %d for revision %s: %s (%s)\n", result.ValidationID, result.RevisionID, result.Status, result.Code); err != nil {
		return err
	}
	if operationErr != nil {
		return operationErr
	}
	return nil
}

func runSettingsActivate(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd settings activate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	actorUserID := flags.String("actor-user-id", "", "administrator user UUID recorded in the audit event")
	revisionID := flags.String("revision-id", "", "validated runtime revision UUID")
	validationID := flags.Int64("validation-id", 0, "successful validation identity")
	expectedGeneration := flags.Int64("expected-generation", -1, "current runtime activation generation")
	reason := flags.String("reason", "", "optional bounded operator reason")
	timeout := flags.Duration("timeout", defaultSettingsTimeout, "bounded activation timeout")
	jsonOutput := flags.Bool("json", false, "write the safe result as JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected activate argument")
	}
	if !validCLIActorID(*actorUserID) {
		return errors.New("--actor-user-id must be an administrator UUID")
	}
	if !validCLIRevisionID(*revisionID) {
		return errors.New("--revision-id must be a runtime revision UUID")
	}
	if *validationID < 1 {
		return errors.New("--validation-id must be positive")
	}
	if *expectedGeneration < 0 {
		return errors.New("--expected-generation must be zero or greater")
	}
	if err := validateCLIActivationReason(*reason); err != nil {
		return err
	}
	if err := validateSettingsTimeout(*timeout); err != nil {
		return err
	}

	ctx, stop := settingsSignalContext(*timeout)
	defer stop()
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	dependencies, err := openRuntimeDependencies(ctx, cfg, jobs.Options{})
	if err != nil {
		return err
	}
	defer dependencies.Close()
	service, err := newRuntimeService(dependencies)
	if err != nil {
		return err
	}
	// The explicit operator CLI is the one trusted sessionless activation path.
	// Browser/API activation must supply and validate a current administrator
	// session in its own future command boundary.
	result, err := service.Activate(ctx, strings.TrimSpace(*actorUserID), "", *expectedGeneration, strings.TrimSpace(*revisionID),
		*validationID, strings.TrimSpace(*reason), "cli-settings-activate")
	if err != nil {
		return err
	}
	projection := safeActivationProjection(result)
	if *jsonOutput {
		return writeJSON(stdout, projection)
	}
	if _, err := fmt.Fprintf(stdout, "Activated runtime revision %s at generation %d\n", projection.RevisionID, projection.ActivationGeneration); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, "Running API and embedding workers acquire this generation on their next bounded provider operation.")
	return err
}

func runSettingsStatus(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := flag.NewFlagSet("galleryd settings status", flag.ContinueOnError)
	flags.SetOutput(stderr)
	timeout := flags.Duration("timeout", 15*time.Second, "bounded status timeout")
	jsonOutput := flags.Bool("json", false, "write the safe result as JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected status argument")
	}
	if err := validateSettingsTimeout(*timeout); err != nil {
		return err
	}

	ctx, stop := settingsSignalContext(*timeout)
	defer stop()
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	dependencies, err := openRuntimeDependencies(ctx, cfg, jobs.Options{})
	if err != nil {
		return err
	}
	defer dependencies.Close()
	// Status intentionally reads only the safe active-pointer projection; it
	// does not decrypt or contact a provider and remains available to recover
	// from an unknown/modified executable build.
	active, err := dependencies.settings.ReadActiveRuntime(ctx)
	if err != nil {
		return err
	}
	projection := safeStatusProjection(active)
	if *jsonOutput {
		return writeJSON(stdout, projection)
	}
	if projection.State == "inactive" {
		_, err := fmt.Fprintln(stdout, "Embedding runtime: inactive")
		return err
	}
	_, err = fmt.Fprintf(stdout, "Embedding runtime: active generation %d revision %s\n", projection.ActivationGeneration, projection.RevisionID)
	return err
}

func settingsSignalContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	root, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	bounded, cancel := context.WithTimeout(root, timeout)
	return bounded, func() {
		cancel()
		stopSignals()
	}
}

func validateSettingsTimeout(timeout time.Duration) error {
	if timeout < time.Second || timeout > maximumSettingsTimeout {
		return fmt.Errorf("--timeout must be between 1s and %s", maximumSettingsTimeout)
	}
	return nil
}

func validCLIActorID(value string) bool {
	return cliUUIDPattern.MatchString(strings.TrimSpace(value))
}

func validCLIRevisionID(value string) bool {
	return cliUUIDPattern.MatchString(strings.TrimSpace(value))
}

func validateCLIActivationReason(reason string) error {
	reason = strings.TrimSpace(reason)
	if len([]rune(reason)) > 300 {
		return errors.New("--reason must contain at most 300 characters")
	}
	for _, character := range reason {
		if unicode.IsControl(character) {
			return errors.New("--reason must not contain control characters")
		}
	}
	return nil
}

type safeProviderProjection struct {
	ProviderKey string `json:"provider_key"`
	State       string `json:"state"`
}

type safeImportResult struct {
	RevisionID       string                   `json:"revision_id"`
	CreationSequence int64                    `json:"creation_sequence"`
	RuntimeDigest    string                   `json:"runtime_digest"`
	CreatedAt        time.Time                `json:"created_at"`
	Providers        []safeProviderProjection `json:"providers"`
}

func safeImportProjection(result runtimeconfig.ImportResult) safeImportResult {
	providers := make([]safeProviderProjection, 0, len(result.Slots))
	for _, slot := range result.Slots {
		providers = append(providers, safeProviderProjection{ProviderKey: slot.ProviderKey, State: slot.State})
	}
	return safeImportResult{
		RevisionID: result.RevisionID, CreationSequence: result.CreationSequence,
		RuntimeDigest: result.RuntimeDigest, CreatedAt: result.CreatedAt, Providers: providers,
	}
}

type safeRuntimeStatus struct {
	State                string `json:"state"`
	ActivationGeneration int64  `json:"activation_generation"`
	RevisionID           string `json:"revision_id,omitempty"`
	RuntimeDigest        string `json:"runtime_digest,omitempty"`
	DefinitionSetDigest  string `json:"definition_set_digest,omitempty"`
}

type safeActivationResult struct {
	ActivationGeneration int64  `json:"activation_generation"`
	RevisionID           string `json:"revision_id"`
	RuntimeDigest        string `json:"runtime_digest"`
	DefinitionSetDigest  string `json:"definition_set_digest"`
	RestartRequired      bool   `json:"restart_required"`
}

func safeActivationProjection(result runtimeconfig.ActivationResult) safeActivationResult {
	return safeActivationResult{
		ActivationGeneration: result.ActivationGeneration,
		RevisionID:           result.RevisionID,
		RuntimeDigest:        result.RuntimeDigest,
		DefinitionSetDigest:  result.DefinitionSetDigest,
		RestartRequired:      false,
	}
}

func safeStatusProjection(active settings.ActiveRuntime) safeRuntimeStatus {
	if active.ActivationGeneration == 0 || active.RevisionID == nil || active.RuntimeDigest == nil || active.DefinitionSetDigest == nil {
		return safeRuntimeStatus{State: "inactive", ActivationGeneration: active.ActivationGeneration}
	}
	return safeRuntimeStatus{
		State: "active", ActivationGeneration: active.ActivationGeneration,
		RevisionID: *active.RevisionID, RuntimeDigest: *active.RuntimeDigest,
		DefinitionSetDigest: *active.DefinitionSetDigest,
	}
}
