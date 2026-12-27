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
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

const (
	defaultCredentialCommandTimeout = 2 * time.Minute
	maximumCredentialCommandTimeout = 30 * time.Minute
	maximumCredentialProofPathBytes = 4096
)

var credentialCommandKeyIDPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)

var (
	errCredentialCommandKeyMaterial = errors.New("credential key command key material is unavailable")
	errCredentialCommandDatabase    = errors.New("credential key command database is unavailable")
	errCredentialCommandAuthority   = errors.New("credential key command authority is unavailable")
)

// credentialCommandService is deliberately narrower than credentialkeys.Service
// so command parsing and its redacted projections can be tested without a
// database. It must not grow browser or session authority methods.
type credentialCommandService interface {
	Status(context.Context) (credentialkeys.Status, error)
	Rotate(context.Context, string, int64, string, string) (credentialkeys.Rotation, error)
	VerifyRestoreToFile(context.Context, string) (credentialkeys.RestoreVerification, error)
	Retire(context.Context, string, int64, string, string) (credentialkeys.Retirement, error)
}

type credentialCommandDependencies struct {
	pool    *pgxpool.Pool
	service credentialCommandService
}

func (dependencies *credentialCommandDependencies) Close() {
	if dependencies != nil && dependencies.pool != nil {
		dependencies.pool.Close()
	}
}

type credentialKeyringLoadMode uint8

const (
	credentialKeyringFull credentialKeyringLoadMode = iota + 1
	credentialKeyringActiveOnly
)

// These small construction seams let command tests prove which host key set
// is selected without replacing the credential-key service implementation.
var (
	credentialCommandKeyringLoader = loadCredentialCommandKeyring
	credentialCommandPoolOpener    = database.Open
	credentialCommandSchemaCheck   = database.RequireCurrent
	credentialCommandJobsNew       = jobs.New
	credentialCommandServiceNew    = func(pool *pgxpool.Pool, repository *jobs.Repository, keyring *identity.CredentialKeyring) (credentialCommandService, error) {
		return credentialkeys.NewService(pool, repository, keyring)
	}
)

func runCredentials(args []string, stdout io.Writer, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("credentials requires a target; supported targets: status, rotate, verify-restore, retire")
	}
	switch args[0] {
	case "status":
		return runCredentialStatus(args[1:], stdout, stderr)
	case "rotate":
		return runCredentialRotate(args[1:], stdout, stderr)
	case "verify-restore":
		return runCredentialVerifyRestore(args[1:], stdout, stderr)
	case "retire":
		return runCredentialRetire(args[1:], stdout, stderr)
	default:
		return errors.New("unsupported credentials target; supported targets: status, rotate, verify-restore, retire")
	}
}

func runCredentialStatus(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := newCredentialCommandFlagSet("galleryd credentials status", "Usage: galleryd credentials status [--timeout DURATION] [--json]", stderr)
	timeout := flags.Duration("timeout", defaultCredentialCommandTimeout, "bounded command timeout")
	jsonOutput := flags.Bool("json", false, "write the safe result as JSON")
	if err := parseCredentialCommandFlags(flags, args); err != nil {
		return err
	}
	if err := validateCredentialCommandArguments(flags, *timeout); err != nil {
		return err
	}

	ctx, stop := credentialCommandSignalContext(*timeout)
	defer stop()
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	dependencies, err := openCredentialCommandDependencies(ctx, cfg, credentialKeyringFull)
	if err != nil {
		return err
	}
	defer dependencies.Close()
	result, err := dependencies.service.Status(ctx)
	if err != nil {
		return err
	}
	return writeCredentialStatus(stdout, safeCredentialStatusProjection(result), *jsonOutput)
}

func runCredentialRotate(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := newCredentialCommandFlagSet("galleryd credentials rotate", "Usage: galleryd credentials rotate --actor-user-id UUID --expected-generation N --expected-source-key-id KEY --request-id ID [--timeout DURATION] [--json]", stderr)
	actorUserID := flags.String("actor-user-id", "", "active administrator UUID recorded in the audit event")
	expectedGeneration := flags.Int64("expected-generation", 0, "current credential key generation")
	expectedSourceKeyID := flags.String("expected-source-key-id", "", "current durable credential key identifier")
	requestID := flags.String("request-id", "", "bounded idempotency request identifier")
	timeout := flags.Duration("timeout", defaultCredentialCommandTimeout, "bounded command timeout")
	jsonOutput := flags.Bool("json", false, "write the safe result as JSON")
	if err := parseCredentialCommandFlags(flags, args); err != nil {
		return err
	}
	if err := validateCredentialCommandArguments(flags, *timeout); err != nil {
		return err
	}
	if !validCredentialCommandActorID(*actorUserID) {
		return errors.New("--actor-user-id must be an administrator UUID")
	}
	if *expectedGeneration < 1 {
		return errors.New("--expected-generation must be at least 1")
	}
	if !validCredentialCommandKeyID(*expectedSourceKeyID) {
		return errors.New("--expected-source-key-id must be a credential key ID")
	}
	if !validCredentialCommandRequestID(*requestID) {
		return errors.New("--request-id must contain between 1 and 128 safe characters")
	}

	ctx, stop := credentialCommandSignalContext(*timeout)
	defer stop()
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	dependencies, err := openCredentialCommandDependencies(ctx, cfg, credentialKeyringFull)
	if err != nil {
		return err
	}
	defer dependencies.Close()
	result, err := executeCredentialRotate(ctx, dependencies.service, credentialRotateRequest{
		ActorUserID: *actorUserID, ExpectedGeneration: *expectedGeneration,
		ExpectedSourceKeyID: *expectedSourceKeyID, RequestID: *requestID,
	})
	if err != nil {
		return err
	}
	return writeCredentialRotation(stdout, result, *jsonOutput)
}

func runCredentialVerifyRestore(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := newCredentialCommandFlagSet("galleryd credentials verify-restore", "Usage: galleryd credentials verify-restore --proof-file PATH [--timeout DURATION] [--json]", stderr)
	proofFile := flags.String("proof-file", "", "absolute canonical protected proof output file")
	timeout := flags.Duration("timeout", defaultCredentialCommandTimeout, "bounded command timeout")
	jsonOutput := flags.Bool("json", false, "write the safe result as JSON")
	if err := parseCredentialCommandFlags(flags, args); err != nil {
		return err
	}
	if err := validateCredentialCommandArguments(flags, *timeout); err != nil {
		return err
	}
	if !validCredentialCommandProofPath(*proofFile) {
		return errors.New("--proof-file must be an absolute canonical path")
	}

	ctx, stop := credentialCommandSignalContext(*timeout)
	defer stop()
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	dependencies, err := openCredentialCommandDependencies(ctx, cfg, credentialKeyringActiveOnly)
	if err != nil {
		return err
	}
	defer dependencies.Close()
	result, err := dependencies.service.VerifyRestoreToFile(ctx, *proofFile)
	if err != nil {
		return err
	}
	return writeCredentialRestoreVerification(stdout, safeCredentialRestoreVerificationProjection(result), *jsonOutput)
}

func runCredentialRetire(args []string, stdout io.Writer, stderr io.Writer) error {
	flags := newCredentialCommandFlagSet("galleryd credentials retire", "Usage: galleryd credentials retire --actor-user-id UUID --expected-generation N --proof-file PATH --request-id ID [--timeout DURATION] [--json]", stderr)
	actorUserID := flags.String("actor-user-id", "", "active administrator UUID recorded in the audit event")
	expectedGeneration := flags.Int64("expected-generation", 0, "current credential key generation")
	proofFile := flags.String("proof-file", "", "absolute canonical protected proof input file")
	requestID := flags.String("request-id", "", "bounded audit request identifier")
	timeout := flags.Duration("timeout", defaultCredentialCommandTimeout, "bounded command timeout")
	jsonOutput := flags.Bool("json", false, "write the safe result as JSON")
	if err := parseCredentialCommandFlags(flags, args); err != nil {
		return err
	}
	if err := validateCredentialCommandArguments(flags, *timeout); err != nil {
		return err
	}
	if !validCredentialCommandActorID(*actorUserID) {
		return errors.New("--actor-user-id must be an administrator UUID")
	}
	if *expectedGeneration < 2 {
		return errors.New("--expected-generation must be at least 2")
	}
	if !validCredentialCommandProofPath(*proofFile) {
		return errors.New("--proof-file must be an absolute canonical path")
	}
	if !validCredentialCommandRequestID(*requestID) {
		return errors.New("--request-id must contain between 1 and 128 safe characters")
	}

	ctx, stop := credentialCommandSignalContext(*timeout)
	defer stop()
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	dependencies, err := openCredentialCommandDependencies(ctx, cfg, credentialKeyringActiveOnly)
	if err != nil {
		return err
	}
	defer dependencies.Close()
	result, err := dependencies.service.Retire(ctx, *actorUserID, *expectedGeneration, *proofFile, *requestID)
	if err != nil {
		return err
	}
	return writeCredentialRetirement(stdout, safeCredentialRetirementProjection(result), *jsonOutput)
}

func newCredentialCommandFlagSet(name, usage string, stderr io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	// Flag's default parser includes supplied values in errors. Protected CLI
	// arguments can contain host paths, so replace it with a constant boundary.
	flags.SetOutput(io.Discard)
	flags.Usage = func() { _, _ = fmt.Fprintln(stderr, usage) }
	return flags
}

func parseCredentialCommandFlags(flags *flag.FlagSet, args []string) error {
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return errors.New("credentials command arguments are invalid")
	}
	return nil
}

func validateCredentialCommandArguments(flags *flag.FlagSet, timeout time.Duration) error {
	if flags.NArg() != 0 {
		return errors.New("credentials command does not accept positional arguments")
	}
	if timeout < time.Second || timeout > maximumCredentialCommandTimeout {
		return fmt.Errorf("--timeout must be between 1s and %s", maximumCredentialCommandTimeout)
	}
	return nil
}

func credentialCommandSignalContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	root, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	bounded, cancel := context.WithTimeout(root, timeout)
	return bounded, func() {
		cancel()
		stopSignals()
	}
}

func validCredentialCommandKeyID(value string) bool {
	return credentialCommandKeyIDPattern.MatchString(value)
}

func validCredentialCommandActorID(value string) bool {
	return cliUUIDPattern.MatchString(value)
}

func validCredentialCommandRequestID(value string) bool {
	return value != "" && len(value) <= 128 && utf8.ValidString(value) && value == strings.TrimSpace(value) &&
		!strings.ContainsAny(value, "\r\n\t")
}

func validCredentialCommandProofPath(value string) bool {
	return value != "" && len(value) <= maximumCredentialProofPathBytes && utf8.ValidString(value) &&
		value == strings.TrimSpace(value) && filepath.IsAbs(value) && filepath.Clean(value) == value
}

// openCredentialCommandDependencies has no Synchronize call. Status observes
// state only, while rotation intentionally assembles a different configured
// active key plus its retained previous key before calling Rotate.
func openCredentialCommandDependencies(ctx context.Context, cfg config.Config, mode credentialKeyringLoadMode) (*credentialCommandDependencies, error) {
	pool, err := credentialCommandPoolOpener(ctx, cfg.DatabaseURL, database.PoolSettings{
		MaxConnections: cfg.DatabaseMaxConns, MinConnections: 0, ConnectTimeout: cfg.DatabaseConnect,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errCredentialCommandDatabase, err)
	}
	dependencies := &credentialCommandDependencies{pool: pool}
	if err := credentialCommandSchemaCheck(ctx, pool); err != nil {
		dependencies.Close()
		return nil, fmt.Errorf("%w: %w", errCredentialCommandDatabase, err)
	}
	keyring, err := credentialCommandKeyringLoader(cfg, mode)
	if err != nil {
		dependencies.Close()
		return nil, fmt.Errorf("%w: %w", errCredentialCommandKeyMaterial, err)
	}
	repository, err := credentialCommandJobsNew(pool, jobs.Options{})
	if err != nil {
		dependencies.Close()
		return nil, fmt.Errorf("%w: %w", errCredentialCommandAuthority, err)
	}
	service, err := credentialCommandServiceNew(pool, repository, keyring)
	if err != nil {
		dependencies.Close()
		return nil, fmt.Errorf("%w: %w", errCredentialCommandAuthority, err)
	}
	dependencies.service = service
	return dependencies, nil
}

func loadCredentialCommandKeyring(cfg config.Config, mode credentialKeyringLoadMode) (*identity.CredentialKeyring, error) {
	if strings.TrimSpace(cfg.CredentialKeyFile) == "" {
		return nil, errors.New("CARLINA_CREDENTIAL_KEY_FILE is not set")
	}
	previousManifestFile := ""
	if mode == credentialKeyringFull {
		previousManifestFile = cfg.CredentialPreviousKeysFile
	}
	return identity.LoadCredentialKeyring(cfg.CredentialKeyFile, cfg.CredentialKeyID, previousManifestFile)
}

type credentialRewrapProjection struct {
	State      string     `json:"state"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

type credentialStatusProjection struct {
	Initialized                bool                        `json:"initialized"`
	Generation                 int64                       `json:"generation"`
	ConfiguredAuthorityMatches bool                        `json:"configured_authority_matches"`
	ReferencedKeyCount         int64                       `json:"referenced_key_count"`
	MissingReferencedKeyCount  int64                       `json:"missing_referenced_key_count"`
	RetiredPreviousKeyCount    int64                       `json:"retired_previous_key_count"`
	AttestationReady           bool                        `json:"attestation_ready"`
	CurrentRewrap              *credentialRewrapProjection `json:"current_rewrap,omitempty"`
}

type credentialRotationProjection struct {
	Generation int64                      `json:"generation"`
	Rewrap     credentialRewrapProjection `json:"rewrap"`
	Replayed   bool                       `json:"replayed"`
}

type credentialRestoreVerificationProjection struct {
	Generation            int64 `json:"generation"`
	VerifiedEnvelopeCount int64 `json:"verified_envelope_count"`
}

type credentialRetirementProjection struct {
	Generation int64     `json:"generation"`
	RetiredAt  time.Time `json:"retired_at"`
	Replayed   bool      `json:"replayed"`
}

func safeCredentialRewrapProjection(status credentialkeys.RewrapStatus) credentialRewrapProjection {
	return credentialRewrapProjection{
		State: status.State, CreatedAt: status.CreatedAt, UpdatedAt: status.UpdatedAt,
		StartedAt: status.StartedAt, FinishedAt: status.FinishedAt,
	}
}

func safeCredentialStatusProjection(status credentialkeys.Status) credentialStatusProjection {
	projection := credentialStatusProjection{
		Initialized: status.Initialized, Generation: status.Generation,
		ConfiguredAuthorityMatches: status.ConfiguredAuthorityMatches,
		ReferencedKeyCount:         status.ReferencedKeyCount, MissingReferencedKeyCount: status.MissingReferencedKeyCount,
		RetiredPreviousKeyCount: status.RetiredPreviousKeyCount, AttestationReady: status.AttestationReady,
	}
	if status.CurrentRewrap != nil {
		current := safeCredentialRewrapProjection(*status.CurrentRewrap)
		projection.CurrentRewrap = &current
	}
	return projection
}

func safeCredentialRotationProjection(rotation credentialkeys.Rotation) credentialRotationProjection {
	return credentialRotationProjection{
		Generation: rotation.Generation, Rewrap: safeCredentialRewrapProjection(rotation.Rewrap), Replayed: rotation.Replayed,
	}
}

func safeCredentialRestoreVerificationProjection(verification credentialkeys.RestoreVerification) credentialRestoreVerificationProjection {
	return credentialRestoreVerificationProjection{
		Generation: verification.Generation, VerifiedEnvelopeCount: verification.VerifiedEnvelopeCount,
	}
}

func safeCredentialRetirementProjection(retirement credentialkeys.Retirement) credentialRetirementProjection {
	return credentialRetirementProjection{
		Generation: retirement.Generation, RetiredAt: retirement.RetiredAt, Replayed: retirement.Replayed,
	}
}

type credentialRotateRequest struct {
	ActorUserID         string
	ExpectedGeneration  int64
	ExpectedSourceKeyID string
	RequestID           string
}

func executeCredentialRotate(ctx context.Context, service credentialCommandService, request credentialRotateRequest) (credentialRotationProjection, error) {
	rotation, err := service.Rotate(ctx, request.ActorUserID, request.ExpectedGeneration, request.ExpectedSourceKeyID, request.RequestID)
	if err != nil {
		return credentialRotationProjection{}, err
	}
	return safeCredentialRotationProjection(rotation), nil
}

func writeCredentialStatus(stdout io.Writer, status credentialStatusProjection, jsonOutput bool) error {
	if jsonOutput {
		if err := writeJSON(stdout, status); err != nil {
			return fmt.Errorf("credential key status output could not be written: %w", err)
		}
		return nil
	}
	if _, err := fmt.Fprintf(stdout, "Credential key authority: initialized=%t generation=%d configured_authority_matches=%t referenced_keys=%d missing_referenced_keys=%d retired_previous_keys=%d attestation_ready=%t\n",
		status.Initialized, status.Generation, status.ConfiguredAuthorityMatches, status.ReferencedKeyCount,
		status.MissingReferencedKeyCount, status.RetiredPreviousKeyCount, status.AttestationReady); err != nil {
		return errors.New("credential key status output could not be written")
	}
	if status.CurrentRewrap == nil {
		return nil
	}
	if _, err := fmt.Fprintf(stdout, "Current rewrap: state=%s created_at=%s updated_at=%s\n", status.CurrentRewrap.State,
		status.CurrentRewrap.CreatedAt.UTC().Format(time.RFC3339), status.CurrentRewrap.UpdatedAt.UTC().Format(time.RFC3339)); err != nil {
		return errors.New("credential key status output could not be written")
	}
	return nil
}

func writeCredentialRotation(stdout io.Writer, rotation credentialRotationProjection, jsonOutput bool) error {
	if jsonOutput {
		if err := writeJSON(stdout, rotation); err != nil {
			return fmt.Errorf("credential key rotation output could not be written: %w", err)
		}
		return nil
	}
	if _, err := fmt.Fprintf(stdout, "Credential key rotation: generation=%d rewrap_state=%s created_at=%s replayed=%t\n",
		rotation.Generation, rotation.Rewrap.State, rotation.Rewrap.CreatedAt.UTC().Format(time.RFC3339), rotation.Replayed); err != nil {
		return errors.New("credential key rotation output could not be written")
	}
	return nil
}

func writeCredentialRestoreVerification(stdout io.Writer, verification credentialRestoreVerificationProjection, jsonOutput bool) error {
	if jsonOutput {
		if err := writeJSON(stdout, verification); err != nil {
			return fmt.Errorf("credential key restore verification output could not be written: %w", err)
		}
		return nil
	}
	if _, err := fmt.Fprintf(stdout, "Credential restore verification: generation=%d verified_envelopes=%d\n",
		verification.Generation, verification.VerifiedEnvelopeCount); err != nil {
		return errors.New("credential key restore verification output could not be written")
	}
	return nil
}

func writeCredentialRetirement(stdout io.Writer, retirement credentialRetirementProjection, jsonOutput bool) error {
	if jsonOutput {
		if err := writeJSON(stdout, retirement); err != nil {
			return fmt.Errorf("credential key retirement output could not be written: %w", err)
		}
		return nil
	}
	if _, err := fmt.Fprintf(stdout, "Credential key retirement: generation=%d retired_at=%s replayed=%t\n",
		retirement.Generation, retirement.RetiredAt.UTC().Format(time.RFC3339), retirement.Replayed); err != nil {
		return errors.New("credential key retirement output could not be written")
	}
	return nil
}
