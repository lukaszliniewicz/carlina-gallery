package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mapruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourceconfig"
)

const (
	setupDatabaseInitializeVersion             = 3
	setupDatabaseInitializeLegacyVersion       = 2
	maxSetupDatabaseInitializeDTO              = 4096
	setupDatabaseInitializeTimeout             = 2 * time.Minute
	setupDatabaseInitializeSynchronizeTimeout  = 15 * time.Second
	setupDatabaseInitializeActiveKeyFile       = "/etc/carlina-gallery/credential.key"
	setupDatabaseInitializePreviousKeyManifest = "/etc/carlina-gallery/credential-previous-keys.json"
	setupDatabaseInitializeServiceIdentity     = "nc-gallery"
	setupDatabaseInitializeSchemaPolicyEnv     = "CARLINA_SETUP_SCHEMA_POLICY"
)

var (
	errSetupDatabaseInitializeUnavailable = errors.New("setup database-initialize is unavailable")
	setupDatabaseInitializeKeyIDPattern   = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)
)

type setupDatabaseInitializeStatus string

const (
	setupDatabaseInitializeStatusCompleted setupDatabaseInitializeStatus = "completed"
	setupDatabaseInitializeStatusFailed    setupDatabaseInitializeStatus = "failed"
)

type setupDatabaseInitializeCheckpoint string

const (
	setupDatabaseInitializeCheckpointAdmission       setupDatabaseInitializeCheckpoint = "child_admission"
	setupDatabaseInitializeCheckpointDBConnect       setupDatabaseInitializeCheckpoint = "db_connect"
	setupDatabaseInitializeCheckpointDBCapabilities  setupDatabaseInitializeCheckpoint = "db_capabilities"
	setupDatabaseInitializeCheckpointSchemaPreflight setupDatabaseInitializeCheckpoint = "db_schema_preflight"
	setupDatabaseInitializeCheckpointMigrationApply  setupDatabaseInitializeCheckpoint = "migration_apply"
	setupDatabaseInitializeCheckpointDatabaseCurrent setupDatabaseInitializeCheckpoint = "database_current"
	setupDatabaseInitializeCheckpointAuthoritySync   setupDatabaseInitializeCheckpoint = "authority_synchronize"
	setupDatabaseInitializeCheckpointFinalDoctor     setupDatabaseInitializeCheckpoint = "final_doctor"
	setupDatabaseInitializeCheckpointLaunchProtocol  setupDatabaseInitializeCheckpoint = "child_launch_or_protocol"
)

type setupDatabaseInitializeDiagnostic struct {
	Checkpoint       setupDatabaseInitializeCheckpoint
	MigrationVersion uint32
	HasMigration     bool
}

func (diagnostic setupDatabaseInitializeDiagnostic) valid() bool {
	if diagnostic.Checkpoint == "" {
		return false
	}
	known := map[setupDatabaseInitializeCheckpoint]bool{
		setupDatabaseInitializeCheckpointAdmission:       true,
		setupDatabaseInitializeCheckpointDBConnect:       true,
		setupDatabaseInitializeCheckpointDBCapabilities:  true,
		setupDatabaseInitializeCheckpointSchemaPreflight: true,
		setupDatabaseInitializeCheckpointMigrationApply:  true,
		setupDatabaseInitializeCheckpointDatabaseCurrent: true,
		setupDatabaseInitializeCheckpointAuthoritySync:   true,
		setupDatabaseInitializeCheckpointFinalDoctor:     true,
		setupDatabaseInitializeCheckpointLaunchProtocol:  true,
	}
	if !known[diagnostic.Checkpoint] {
		return false
	}
	if diagnostic.HasMigration {
		return diagnostic.Checkpoint == setupDatabaseInitializeCheckpointMigrationApply && validSetupDatabaseInitializeMigrationVersion(diagnostic.MigrationVersion)
	}
	return diagnostic.MigrationVersion == 0
}

// setupDatabaseInitializeDTO is the complete, closed parent/child outcome.
// The success and failure forms are a strict union. It deliberately records
// no database, key, migration, or filesystem detail.
type setupDatabaseInitializeDTO struct {
	Version          int                               `json:"version"`
	Status           setupDatabaseInitializeStatus     `json:"status"`
	SchemaVersion    uint32                            `json:"schema_version,omitempty"`
	Checkpoint       setupDatabaseInitializeCheckpoint `json:"checkpoint,omitempty"`
	MigrationVersion uint32                            `json:"migration_version,omitempty"`
}

// setupDatabaseInitializeLegacySuccessDTO is the exact success wire shape
// understood by the installed v2 setup parent. Keep this separate from the
// current internal union: v2 has no status field and cannot carry a v3
// diagnostic failure.
type setupDatabaseInitializeLegacySuccessDTO struct {
	Version             int    `json:"version"`
	Migrations          bool   `json:"migrations"`
	CredentialAuthority bool   `json:"credential_authority"`
	Topology            bool   `json:"topology"`
	Capabilities        bool   `json:"capabilities"`
	Schema              bool   `json:"schema"`
	SchemaVersion       uint32 `json:"schema_version"`
}

type setupDatabaseInitializeFailure struct {
	diagnostic setupDatabaseInitializeDiagnostic
}

func (failure *setupDatabaseInitializeFailure) Error() string {
	return errSetupDatabaseInitializeUnavailable.Error()
}

func (failure *setupDatabaseInitializeFailure) Unwrap() error {
	return errSetupDatabaseInitializeUnavailable
}

func newSetupDatabaseInitializeFailure(checkpoint setupDatabaseInitializeCheckpoint, migrationVersion uint32) error {
	diagnostic := setupDatabaseInitializeDiagnostic{Checkpoint: checkpoint}
	if migrationVersion != 0 {
		diagnostic.MigrationVersion = migrationVersion
		diagnostic.HasMigration = true
	}
	if !diagnostic.valid() {
		return errSetupDatabaseInitializeUnavailable
	}
	return &setupDatabaseInitializeFailure{diagnostic: diagnostic}
}

func setupDatabaseInitializeDiagnosticFromError(err error) (setupDatabaseInitializeDiagnostic, bool) {
	var failure *setupDatabaseInitializeFailure
	if !errors.As(err, &failure) || failure == nil || !failure.diagnostic.valid() {
		return setupDatabaseInitializeDiagnostic{}, false
	}
	return failure.diagnostic, true
}

type setupDatabaseInitializeDiagnosticState struct {
	mu         sync.Mutex
	diagnostic setupDatabaseInitializeDiagnostic
	valid      bool
}

func (state *setupDatabaseInitializeDiagnosticState) reset() {
	if state == nil {
		return
	}
	state.mu.Lock()
	state.diagnostic = setupDatabaseInitializeDiagnostic{}
	state.valid = false
	state.mu.Unlock()
}

func (state *setupDatabaseInitializeDiagnosticState) set(diagnostic setupDatabaseInitializeDiagnostic) {
	if state == nil || !diagnostic.valid() {
		return
	}
	state.mu.Lock()
	state.diagnostic = diagnostic
	state.valid = true
	state.mu.Unlock()
}

func (state *setupDatabaseInitializeDiagnosticState) snapshot() (setupDatabaseInitializeDiagnostic, bool) {
	if state == nil {
		return setupDatabaseInitializeDiagnostic{}, false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.diagnostic, state.valid
}

// setupDatabaseInitializeRunner is the narrow root-to-service protocol. The
// release bridge supplies only a sealed authority document, a verified
// candidate executable descriptor, and a sealed-state schema policy.
type setupDatabaseInitializeRunner interface {
	setupapply.ReleaseDatabaseInitializer
}

type setupDatabaseInitializeDependencies struct {
	openPool                               func(context.Context) (*pgxpool.Pool, error)
	closePool                              func(*pgxpool.Pool)
	topology                               func(context.Context, *pgxpool.Pool) database.SetupTopologyReport
	applyMigrations                        func(context.Context, *pgxpool.Pool) (database.MigrationRun, error)
	applyMigrationsWithInitialAuthority    func(context.Context, *pgxpool.Pool, []string) (database.MigrationRun, error)
	applyMigrationsWithInitialMapAuthority func(context.Context, *pgxpool.Pool, []string, mapruntime.DocumentInput) (database.MigrationRun, error)
	requireCurrent                         func(context.Context, *pgxpool.Pool) error
	inspectSchema                          func(context.Context, *pgxpool.Pool) (database.SchemaPlan, error)
	synchronize                            func(context.Context, *pgxpool.Pool, string, []string) error
	mapRuntimeSynchronize                  func(context.Context, *pgxpool.Pool, mapruntime.DocumentInput) error
	mapRuntimeInput                        *mapruntime.DocumentInput
	inspect                                func(context.Context, *pgxpool.Pool) database.DoctorReport
}

func newSetupDatabaseInitializeDependencies() setupDatabaseInitializeDependencies {
	return setupDatabaseInitializeDependencies{
		openPool: func(ctx context.Context) (*pgxpool.Pool, error) {
			return database.Open(ctx, setupDatabaseDSN, database.PoolSettings{MaxConnections: 1, MinConnections: 0, ConnectTimeout: 5 * time.Second})
		},
		closePool:       func(pool *pgxpool.Pool) { pool.Close() },
		topology:        database.InspectSetupTopology,
		applyMigrations: database.ApplyMigrations,
		applyMigrationsWithInitialAuthority: func(ctx context.Context, pool *pgxpool.Pool, origins []string) (database.MigrationRun, error) {
			return database.ApplyMigrationsWithPhase(ctx, pool, 16, func(phaseCtx context.Context, tx pgx.Tx) error {
				return sourceconfig.SynchronizeInitialTx(phaseCtx, tx, origins)
			})
		},
		applyMigrationsWithInitialMapAuthority: func(ctx context.Context, pool *pgxpool.Pool, origins []string, input mapruntime.DocumentInput) (database.MigrationRun, error) {
			return database.ApplyMigrationsWithPhases(ctx, pool, []database.MigrationPhase{
				{Version: 16, Apply: func(phaseCtx context.Context, tx pgx.Tx) error {
					return sourceconfig.SynchronizeInitialTx(phaseCtx, tx, origins)
				}},
				{Version: 72, Apply: func(phaseCtx context.Context, tx pgx.Tx) error {
					_, err := mapruntime.SynchronizeInitialTx(phaseCtx, tx, input)
					return err
				}},
			})
		},
		mapRuntimeSynchronize: func(ctx context.Context, pool *pgxpool.Pool, input mapruntime.DocumentInput) error {
			repository, err := mapruntime.NewRepository(pool)
			if err != nil {
				return err
			}
			_, err = repository.SynchronizeInitial(ctx, input)
			return err
		},
		requireCurrent: database.RequireCurrent,
		inspectSchema: func(ctx context.Context, pool *pgxpool.Pool) (database.SchemaPlan, error) {
			return database.InspectSchema(ctx, pool)
		},
		synchronize: synchronizeSetupDatabaseAuthority,
		inspect:     database.Inspect,
	}
}

// runSetupDatabaseInitialize is a hidden service-only target. Its parent
// receives only a closed diagnostic report on a known child failure. It does
// not load normal runtime configuration.
func runSetupDatabaseInitialize(args []string, stdout io.Writer, _ io.Writer) error {
	return runSetupDatabaseInitializeWithAuthority(
		args,
		stdout,
		runningAsSetupDatabaseServiceIdentity,
		loadSetupDatabaseInitializeAuthority,
		loadSetupDatabaseInitializeCandidate,
		loadSetupDatabaseInitializeSchemaPolicy,
		func(ctx context.Context, document setup.InstallationDocument, policy setupapply.ReleaseDatabaseSchemaPolicy) (setupDatabaseInitializeDTO, error) {
			dependencies := newSetupDatabaseInitializeDependencies()
			mapInput := mapruntime.DocumentInput{Profile: document.MapProfile, OpenVector: document.MapOpenVector}
			dependencies.mapRuntimeInput = &mapInput
			return initializeSetupDatabaseWithDependencies(ctx, document.ActiveKeyID,
				document.AllowedNextcloudOrigins, policy, dependencies)
		},
	)
}

// runSetupDatabaseInitializeWithAuthority keeps the direct service entrypoint
// testable without allowing any caller-provided authority. In production its
// loader accepts only the descriptor installed by the privileged parent.
func runSetupDatabaseInitializeWithAuthority(
	args []string,
	stdout io.Writer,
	isServiceIdentity func() bool,
	loadAuthority func() (setup.InstallationDocument, bool),
	loadCandidate func() bool,
	loadPolicy func() (setupapply.ReleaseDatabaseSchemaPolicy, bool),
	initialize func(context.Context, setup.InstallationDocument, setupapply.ReleaseDatabaseSchemaPolicy) (setupDatabaseInitializeDTO, error),
) error {
	if len(args) != 0 {
		return errors.New("setup database-initialize accepts no arguments")
	}
	if stdout == nil {
		return errSetupDatabaseInitializeUnavailable
	}
	if isServiceIdentity == nil || loadAuthority == nil || loadCandidate == nil || loadPolicy == nil || initialize == nil || !isServiceIdentity() {
		return writeSetupDatabaseInitializeFailure(stdout, setupDatabaseInitializeCheckpointAdmission)
	}
	document, ok := loadAuthority()
	if !ok || !validSetupDatabaseInitializeDocument(document) {
		return writeSetupDatabaseInitializeFailure(stdout, setupDatabaseInitializeCheckpointAdmission)
	}
	if !loadCandidate() {
		return writeSetupDatabaseInitializeFailure(stdout, setupDatabaseInitializeCheckpointAdmission)
	}
	policy, ok := loadPolicy()
	if !ok || !policy.Valid() {
		return writeSetupDatabaseInitializeFailure(stdout, setupDatabaseInitializeCheckpointAdmission)
	}
	ctx, cancel := context.WithTimeout(context.Background(), setupDatabaseInitializeTimeout)
	defer cancel()
	dto, err := initialize(ctx, document, policy)
	if err != nil {
		if diagnostic, ok := setupDatabaseInitializeDiagnosticFromError(err); ok {
			if encodeErr := json.NewEncoder(stdout).Encode(setupDatabaseInitializeDTO{
				Version: setupDatabaseInitializeVersion, Status: setupDatabaseInitializeStatusFailed,
				Checkpoint: diagnostic.Checkpoint, MigrationVersion: diagnostic.MigrationVersion,
			}); encodeErr != nil {
				return errors.New("write setup database-initialize report")
			}
			return nil
		}
		return errSetupDatabaseInitializeUnavailable
	}
	if !validSetupDatabaseInitializeDTO(dto) {
		return errSetupDatabaseInitializeUnavailable
	}
	if err := writeSetupDatabaseInitializeSuccess(stdout, dto); err != nil {
		return errors.New("write setup database-initialize report")
	}
	return nil
}

func writeSetupDatabaseInitializeSuccess(stdout io.Writer, dto setupDatabaseInitializeDTO) error {
	if stdout == nil || !validSetupDatabaseInitializeDTO(dto) {
		return errSetupDatabaseInitializeUnavailable
	}
	return json.NewEncoder(stdout).Encode(setupDatabaseInitializeLegacySuccessDTO{
		Version:             setupDatabaseInitializeLegacyVersion,
		Migrations:          true,
		CredentialAuthority: true,
		Topology:            true,
		Capabilities:        true,
		Schema:              true,
		SchemaVersion:       dto.SchemaVersion,
	})
}

func writeSetupDatabaseInitializeFailure(stdout io.Writer, checkpoint setupDatabaseInitializeCheckpoint) error {
	if stdout == nil {
		return errSetupDatabaseInitializeUnavailable
	}
	dto := setupDatabaseInitializeDTO{
		Version: setupDatabaseInitializeVersion, Status: setupDatabaseInitializeStatusFailed,
		Checkpoint: checkpoint,
	}
	if !validSetupDatabaseInitializeDTO(dto) {
		return errSetupDatabaseInitializeUnavailable
	}
	if err := json.NewEncoder(stdout).Encode(dto); err != nil {
		return errors.New("write setup database-initialize report")
	}
	return nil
}

func initializeSetupDatabaseWithDependencies(
	ctx context.Context,
	activeKeyID string,
	allowedNextcloudOrigins []string,
	policy setupapply.ReleaseDatabaseSchemaPolicy,
	dependencies setupDatabaseInitializeDependencies,
) (setupDatabaseInitializeDTO, error) {
	dto, _, err := initializeSetupDatabaseWithDependenciesDiagnostic(ctx, activeKeyID, allowedNextcloudOrigins, policy, dependencies)
	return dto, err
}

func initializeSetupDatabaseWithDependenciesDiagnostic(
	ctx context.Context,
	activeKeyID string,
	allowedNextcloudOrigins []string,
	policy setupapply.ReleaseDatabaseSchemaPolicy,
	dependencies setupDatabaseInitializeDependencies,
) (setupDatabaseInitializeDTO, setupDatabaseInitializeDiagnostic, error) {
	if ctx == nil || ctx.Err() != nil || !validSetupDatabaseInitializeKeyID(activeKeyID) || !policy.Valid() ||
		dependencies.openPool == nil || dependencies.closePool == nil || dependencies.topology == nil ||
		dependencies.applyMigrations == nil || dependencies.requireCurrent == nil || dependencies.inspectSchema == nil || dependencies.synchronize == nil ||
		dependencies.inspect == nil {
		diagnostic := setupDatabaseInitializeDiagnostic{Checkpoint: setupDatabaseInitializeCheckpointAdmission}
		return setupDatabaseInitializeDTO{}, diagnostic, newSetupDatabaseInitializeFailure(diagnostic.Checkpoint, 0)
	}
	pool, err := dependencies.openPool(ctx)
	if err != nil || pool == nil {
		diagnostic := setupDatabaseInitializeDiagnostic{Checkpoint: setupDatabaseInitializeCheckpointDBConnect}
		return setupDatabaseInitializeDTO{}, diagnostic, newSetupDatabaseInitializeFailure(diagnostic.Checkpoint, 0)
	}
	defer dependencies.closePool(pool)

	// The service identity proves the exact fixed role/database/extension
	// topology before migrations can create the application schema.
	if !dependencies.topology(ctx, pool).Healthy() {
		diagnostic := setupDatabaseInitializeDiagnostic{Checkpoint: setupDatabaseInitializeCheckpointDBCapabilities}
		return setupDatabaseInitializeDTO{}, diagnostic, newSetupDatabaseInitializeFailure(diagnostic.Checkpoint, 0)
	}
	before, err := dependencies.inspectSchema(ctx, pool)
	if err != nil || !validSetupDatabaseInitializePreMigrationSchema(policy, before) {
		diagnostic := setupDatabaseInitializeDiagnostic{Checkpoint: setupDatabaseInitializeCheckpointSchemaPreflight}
		return setupDatabaseInitializeDTO{}, diagnostic, newSetupDatabaseInitializeFailure(diagnostic.Checkpoint, 0)
	}
	// Schema 66 imports schema 16's exact bootstrap revision. On a fresh
	// installation that bootstrap therefore has to be created between the
	// schema-16 prefix and the schema-17+ suffix under one advisory lock.
	origins := make([]string, len(allowedNextcloudOrigins))
	copy(origins, allowedNextcloudOrigins)
	var migrations database.MigrationRun
	mapRuntimeSynchronized := false
	if dependencies.mapRuntimeInput != nil && dependencies.applyMigrationsWithInitialMapAuthority != nil {
		migrations, err = dependencies.applyMigrationsWithInitialMapAuthority(ctx, pool, origins, *dependencies.mapRuntimeInput)
		mapRuntimeSynchronized = err == nil
	} else if dependencies.applyMigrationsWithInitialAuthority != nil {
		migrations, err = dependencies.applyMigrationsWithInitialAuthority(ctx, pool, origins)
	} else {
		migrations, err = dependencies.applyMigrations(ctx, pool)
	}
	if err != nil || migrations.Status != "ok" {
		if database.MigrationPhaseError(err) {
			diagnostic := setupDatabaseInitializeDiagnostic{Checkpoint: setupDatabaseInitializeCheckpointAuthoritySync}
			return setupDatabaseInitializeDTO{}, diagnostic, newSetupDatabaseInitializeFailure(diagnostic.Checkpoint, 0)
		}
		migrationVersion, hasMigration := database.MigrationApplyVersion(err)
		diagnostic := setupDatabaseInitializeDiagnostic{Checkpoint: setupDatabaseInitializeCheckpointMigrationApply, MigrationVersion: migrationVersion, HasMigration: hasMigration}
		return setupDatabaseInitializeDTO{}, diagnostic, newSetupDatabaseInitializeFailure(diagnostic.Checkpoint, migrationVersion)
	}
	if err := dependencies.requireCurrent(ctx, pool); err != nil {
		diagnostic := setupDatabaseInitializeDiagnostic{Checkpoint: setupDatabaseInitializeCheckpointDatabaseCurrent}
		return setupDatabaseInitializeDTO{}, diagnostic, newSetupDatabaseInitializeFailure(diagnostic.Checkpoint, 0)
	}
	if dependencies.mapRuntimeInput != nil && !mapRuntimeSynchronized {
		if dependencies.mapRuntimeSynchronize == nil {
			diagnostic := setupDatabaseInitializeDiagnostic{Checkpoint: setupDatabaseInitializeCheckpointAuthoritySync}
			return setupDatabaseInitializeDTO{}, diagnostic, newSetupDatabaseInitializeFailure(diagnostic.Checkpoint, 0)
		}
		synchronizeContext, synchronizeCancel := context.WithTimeout(ctx, setupDatabaseInitializeSynchronizeTimeout)
		synchronizeErr := dependencies.mapRuntimeSynchronize(synchronizeContext, pool, *dependencies.mapRuntimeInput)
		synchronizeCancel()
		if synchronizeErr != nil {
			diagnostic := setupDatabaseInitializeDiagnostic{Checkpoint: setupDatabaseInitializeCheckpointAuthoritySync}
			return setupDatabaseInitializeDTO{}, diagnostic, newSetupDatabaseInitializeFailure(diagnostic.Checkpoint, 0)
		}
	}
	synchronizeContext, synchronizeCancel := context.WithTimeout(ctx, setupDatabaseInitializeSynchronizeTimeout)
	synchronizeErr := dependencies.synchronize(synchronizeContext, pool, activeKeyID, origins)
	synchronizeCancel()
	if synchronizeErr != nil {
		diagnostic := setupDatabaseInitializeDiagnostic{Checkpoint: setupDatabaseInitializeCheckpointAuthoritySync}
		return setupDatabaseInitializeDTO{}, diagnostic, newSetupDatabaseInitializeFailure(diagnostic.Checkpoint, 0)
	}
	if !dependencies.topology(ctx, pool).Healthy() {
		diagnostic := setupDatabaseInitializeDiagnostic{Checkpoint: setupDatabaseInitializeCheckpointFinalDoctor}
		return setupDatabaseInitializeDTO{}, diagnostic, newSetupDatabaseInitializeFailure(diagnostic.Checkpoint, 0)
	}
	final := dependencies.inspect(ctx, pool)
	if !final.Healthy() || final.Schema.CurrentVersion != before.LatestVersion || final.Schema.LatestVersion != before.LatestVersion ||
		len(final.Schema.Pending) != 0 || !policy.AcceptsCandidateTarget(final.Schema.CurrentVersion) || !policy.AcceptsCandidateTarget(final.Schema.LatestVersion) {
		diagnostic := setupDatabaseInitializeDiagnostic{Checkpoint: setupDatabaseInitializeCheckpointFinalDoctor}
		return setupDatabaseInitializeDTO{}, diagnostic, newSetupDatabaseInitializeFailure(diagnostic.Checkpoint, 0)
	}
	return setupDatabaseInitializeDTO{
		Version: setupDatabaseInitializeVersion, Status: setupDatabaseInitializeStatusCompleted,
		SchemaVersion: uint32(before.LatestVersion),
	}, setupDatabaseInitializeDiagnostic{}, nil
}

// validSetupDatabaseInitializePreMigrationSchema permits a first install to
// resume from any ledger prefix already committed before a crash. A legacy
// update remains intersection-bound. A forward-aware update admits a prefix
// already committed by this exact candidate, while still requiring the
// candidate embedded head to be inside the candidate range.
func validSetupDatabaseInitializePreMigrationSchema(policy setupapply.ReleaseDatabaseSchemaPolicy, schema database.SchemaPlan) bool {
	if !policy.Valid() || schema.CurrentVersion < 0 || schema.CurrentVersion > schema.LatestVersion || !policy.AcceptsCandidateTarget(schema.LatestVersion) {
		return false
	}
	if !policy.HasAcceptedCurrent || policy.AcceptsPredecessorSafeStart(schema.CurrentVersion) {
		return true
	}
	return policy.AcceptsForwardResume(schema.CurrentVersion)
}

func formatSetupDatabaseInitializeSchemaPolicy(policy setupapply.ReleaseDatabaseSchemaPolicy) (string, bool) {
	if !policy.Valid() {
		return "", false
	}
	acceptedCurrent := "0"
	if policy.HasAcceptedCurrent {
		acceptedCurrent = "1"
	}
	version := "1"
	if policy.ForwardAware {
		version = "2"
	}
	return strings.Join([]string{
		version,
		strconv.FormatUint(uint64(policy.CandidateMinimum), 10),
		strconv.FormatUint(uint64(policy.CandidateMaximum), 10),
		acceptedCurrent,
		strconv.FormatUint(uint64(policy.CurrentMinimum), 10),
		strconv.FormatUint(uint64(policy.CurrentMaximum), 10),
	}, ":"), true
}

func loadSetupDatabaseInitializeSchemaPolicy() (setupapply.ReleaseDatabaseSchemaPolicy, bool) {
	var value string
	count := 0
	for _, item := range os.Environ() {
		name, candidate, found := strings.Cut(item, "=")
		if found && name == setupDatabaseInitializeSchemaPolicyEnv {
			value, count = candidate, count+1
		}
	}
	if count != 1 {
		return setupapply.ReleaseDatabaseSchemaPolicy{}, false
	}
	parts := strings.Split(value, ":")
	if len(parts) != 6 || (parts[0] != "1" && parts[0] != "2") || (parts[3] != "0" && parts[3] != "1") {
		return setupapply.ReleaseDatabaseSchemaPolicy{}, false
	}
	values := [4]uint32{}
	for index, position := range []int{1, 2, 4, 5} {
		parsed, err := strconv.ParseUint(parts[position], 10, 32)
		if err != nil {
			return setupapply.ReleaseDatabaseSchemaPolicy{}, false
		}
		values[index] = uint32(parsed)
	}
	policy := setupapply.ReleaseDatabaseSchemaPolicy{
		CandidateMinimum: values[0], CandidateMaximum: values[1], HasAcceptedCurrent: parts[3] == "1",
		CurrentMinimum: values[2], CurrentMaximum: values[3], ForwardAware: parts[0] == "2",
	}
	canonical, ok := formatSetupDatabaseInitializeSchemaPolicy(policy)
	return policy, ok && canonical == value
}

func synchronizeSetupDatabaseAuthority(ctx context.Context, pool *pgxpool.Pool, activeKeyID string, allowedNextcloudOrigins []string) error {
	if ctx == nil || pool == nil || !validSetupDatabaseInitializeKeyID(activeKeyID) {
		return errSetupDatabaseInitializeUnavailable
	}
	keyring, err := identity.LoadCredentialKeyring(
		setupDatabaseInitializeActiveKeyFile,
		activeKeyID,
		setupDatabaseInitializePreviousKeyManifest,
	)
	if err != nil || keyring == nil || keyring.ActiveKeyID() != activeKeyID || !keyring.ContainsKey(activeKeyID) {
		return errSetupDatabaseInitializeUnavailable
	}
	repository, err := jobs.New(pool, jobs.Options{})
	if err != nil || repository == nil {
		return errSetupDatabaseInitializeUnavailable
	}
	authority, err := credentialkeys.NewService(pool, repository, keyring)
	if err != nil || authority == nil {
		return errSetupDatabaseInitializeUnavailable
	}
	if err := authority.Synchronize(ctx); err != nil {
		return errSetupDatabaseInitializeUnavailable
	}
	if err := sourceconfig.SynchronizeInitial(ctx, pool, allowedNextcloudOrigins); err != nil {
		return errSetupDatabaseInitializeUnavailable
	}
	return nil
}

func validSetupDatabaseInitializeKeyID(value string) bool {
	return setupDatabaseInitializeKeyIDPattern.MatchString(value)
}

func validSetupDatabaseInitializeDocument(document setup.InstallationDocument) bool {
	if _, err := setup.MarshalInstallationDocument(document); err != nil {
		return false
	}
	return document.ServiceUser == setupDatabaseInitializeServiceIdentity && document.ServiceGroup == setupDatabaseInitializeServiceIdentity &&
		document.PostgreSQLCluster == "16/main" && document.PostgreSQLRole == database.SetupTopologyApplicationRole &&
		document.PostgreSQLDatabase == database.SetupTopologyApplicationDatabase &&
		document.ActiveKeyFile == setupDatabaseInitializeActiveKeyFile &&
		document.PreviousKeyManifestFile == setupDatabaseInitializePreviousKeyManifest &&
		validSetupDatabaseInitializeKeyID(document.ActiveKeyID)
}

func validSetupDatabaseInitializeMigrationVersion(version uint32) bool {
	if version == 0 {
		return false
	}
	migrations, err := database.LoadMigrations()
	return err == nil && len(migrations) > 0 && int64(version) <= migrations[len(migrations)-1].Version
}

func validSetupDatabaseInitializeDTO(dto setupDatabaseInitializeDTO) bool {
	if dto.Version != setupDatabaseInitializeVersion {
		return false
	}
	switch dto.Status {
	case setupDatabaseInitializeStatusCompleted:
		return dto.SchemaVersion > 0 && validSetupDatabaseInitializeMigrationVersion(dto.SchemaVersion) && dto.Checkpoint == "" && dto.MigrationVersion == 0
	case setupDatabaseInitializeStatusFailed:
		return setupDatabaseInitializeDiagnostic{Checkpoint: dto.Checkpoint, MigrationVersion: dto.MigrationVersion, HasMigration: dto.MigrationVersion != 0}.valid() && dto.SchemaVersion == 0
	default:
		return false
	}
}

func validSetupDatabaseInitializeLegacySuccessDTO(dto setupDatabaseInitializeLegacySuccessDTO) bool {
	return dto.Version == setupDatabaseInitializeLegacyVersion && dto.Migrations && dto.CredentialAuthority && dto.Topology &&
		dto.Capabilities && dto.Schema && dto.SchemaVersion > 0 && validSetupDatabaseInitializeMigrationVersion(dto.SchemaVersion)
}

func decodeSetupDatabaseInitializeDTO(data []byte) (setupDatabaseInitializeDTO, bool) {
	if len(data) == 0 || len(data) > maxSetupDatabaseInitializeDTO || bytes.IndexByte(data, 0) >= 0 {
		return setupDatabaseInitializeDTO{}, false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return setupDatabaseInitializeDTO{}, false
	}
	fields := make(map[string]json.RawMessage, 7)
	for decoder.More() {
		keyToken, tokenErr := decoder.Token()
		key, keyOK := keyToken.(string)
		if tokenErr != nil || !keyOK || key == "" {
			return setupDatabaseInitializeDTO{}, false
		}
		switch key {
		case "version", "status", "schema_version", "checkpoint", "migration_version",
			"migrations", "credential_authority", "topology", "capabilities", "schema":
		default:
			return setupDatabaseInitializeDTO{}, false
		}
		if _, duplicate := fields[key]; duplicate {
			return setupDatabaseInitializeDTO{}, false
		}
		var value json.RawMessage
		if decodeErr := decoder.Decode(&value); decodeErr != nil || len(value) == 0 {
			return setupDatabaseInitializeDTO{}, false
		}
		fields[key] = value
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') {
		return setupDatabaseInitializeDTO{}, false
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return setupDatabaseInitializeDTO{}, false
	}
	var version int
	if raw, ok := fields["version"]; !ok || json.Unmarshal(raw, &version) != nil {
		return setupDatabaseInitializeDTO{}, false
	}
	switch version {
	case setupDatabaseInitializeLegacyVersion:
		if len(fields) != 7 || !setupDatabaseInitializeHasExactFields(fields,
			"version", "migrations", "credential_authority", "topology", "capabilities", "schema", "schema_version") {
			return setupDatabaseInitializeDTO{}, false
		}
		var legacy setupDatabaseInitializeLegacySuccessDTO
		if json.Unmarshal(fields["version"], &legacy.Version) != nil ||
			json.Unmarshal(fields["migrations"], &legacy.Migrations) != nil ||
			json.Unmarshal(fields["credential_authority"], &legacy.CredentialAuthority) != nil ||
			json.Unmarshal(fields["topology"], &legacy.Topology) != nil ||
			json.Unmarshal(fields["capabilities"], &legacy.Capabilities) != nil ||
			json.Unmarshal(fields["schema"], &legacy.Schema) != nil ||
			json.Unmarshal(fields["schema_version"], &legacy.SchemaVersion) != nil ||
			!validSetupDatabaseInitializeLegacySuccessDTO(legacy) {
			return setupDatabaseInitializeDTO{}, false
		}
		return setupDatabaseInitializeDTO{
			Version: setupDatabaseInitializeVersion, Status: setupDatabaseInitializeStatusCompleted,
			SchemaVersion: legacy.SchemaVersion,
		}, true
	case setupDatabaseInitializeVersion:
		var dto setupDatabaseInitializeDTO
		if len(fields) != 3 && len(fields) != 4 {
			return setupDatabaseInitializeDTO{}, false
		}
		if json.Unmarshal(fields["version"], &dto.Version) != nil || json.Unmarshal(fields["status"], &dto.Status) != nil {
			return setupDatabaseInitializeDTO{}, false
		}
		switch dto.Status {
		case setupDatabaseInitializeStatusCompleted:
			if len(fields) != 3 || !setupDatabaseInitializeHasExactFields(fields, "version", "status", "schema_version") || json.Unmarshal(fields["schema_version"], &dto.SchemaVersion) != nil {
				return setupDatabaseInitializeDTO{}, false
			}
		case setupDatabaseInitializeStatusFailed:
			if len(fields) == 3 {
				if !setupDatabaseInitializeHasExactFields(fields, "version", "status", "checkpoint") {
					return setupDatabaseInitializeDTO{}, false
				}
			} else if !setupDatabaseInitializeHasExactFields(fields, "version", "status", "checkpoint", "migration_version") {
				return setupDatabaseInitializeDTO{}, false
			}
			if json.Unmarshal(fields["checkpoint"], &dto.Checkpoint) != nil {
				return setupDatabaseInitializeDTO{}, false
			}
			if raw, ok := fields["migration_version"]; ok && json.Unmarshal(raw, &dto.MigrationVersion) != nil {
				return setupDatabaseInitializeDTO{}, false
			}
			if _, hasMigration := fields["migration_version"]; hasMigration && dto.MigrationVersion == 0 {
				return setupDatabaseInitializeDTO{}, false
			}
		default:
			return setupDatabaseInitializeDTO{}, false
		}
		if !validSetupDatabaseInitializeDTO(dto) {
			return setupDatabaseInitializeDTO{}, false
		}
		return dto, true
	default:
		return setupDatabaseInitializeDTO{}, false
	}
}

func setupDatabaseInitializeWireVersion(data []byte) (int, bool) {
	var envelope struct {
		Version int `json:"version"`
	}
	if json.Unmarshal(data, &envelope) != nil || (envelope.Version != setupDatabaseInitializeLegacyVersion && envelope.Version != setupDatabaseInitializeVersion) {
		return 0, false
	}
	return envelope.Version, true
}

func setupDatabaseInitializeHasExactFields(fields map[string]json.RawMessage, required ...string) bool {
	if len(fields) != len(required) {
		return false
	}
	for _, field := range required {
		if _, ok := fields[field]; !ok {
			return false
		}
	}
	return true
}
