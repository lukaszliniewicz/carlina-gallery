//go:build linux

package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"syscall"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
	"golang.org/x/sys/unix"
)

const (
	setupRestoreDatabaseArchiveFD = 5
	setupRestoreDatabaseEnv       = "CARLINA_SETUP_RESTORE_DATABASE"
	setupRestoreModeEnv           = "CARLINA_SETUP_RESTORE_MODE"
	setupRestoreModeRestore       = "restore"
	setupRestoreModeInspect       = "inspect"
	setupRestoreCleanHostProtocol = 2
	setupRestoreCreatedbCommand   = "/usr/bin/createdb"
	setupRestorePsqlCommand       = "/usr/bin/psql"
	setupRestorePGRestoreCommand  = "/usr/bin/pg_restore"
	setupRestorePGDataDirectory   = "/var/lib/postgresql/16/main"
)

type restoreDatabaseAdmin interface {
	exists(context.Context, string) (bool, error)
	create(context.Context, string) error
	owner(context.Context, string) (string, bool, error)
	terminate(context.Context, ...string) error
	rename(context.Context, string, string) error
}

// restoreRoleAdmin is purpose-bound to the one clean-host prerequisite that
// may precede staging: the fixed application role. It intentionally contains
// no database or extension operation.
type restoreRoleAdmin interface {
	observeRole(context.Context) (restoreRoleState, error)
	createRole(context.Context) error
}

type restoreRoleState struct {
	postgresVersionNum      uint32
	dataDirectory           string
	canonicalDatabaseExists bool
	exists                  bool
	login                   bool
	superuser               bool
	createDB                bool
	createRole              bool
	replication             bool
	bypassRLS               bool
	membership              bool
}

func (state restoreRoleState) supportsCleanRoleCreation() bool {
	return state.postgresVersionNum >= database.SetupTopologyPostgreSQLMajor*10000 &&
		state.postgresVersionNum < (database.SetupTopologyPostgreSQLMajor+1)*10000 && state.dataDirectory == setupRestorePGDataDirectory &&
		!state.canonicalDatabaseExists && !state.exists
}

func (state restoreRoleState) isExactCleanRestoreRole() bool {
	return state.postgresVersionNum >= database.SetupTopologyPostgreSQLMajor*10000 &&
		state.postgresVersionNum < (database.SetupTopologyPostgreSQLMajor+1)*10000 && state.dataDirectory == setupRestorePGDataDirectory &&
		!state.canonicalDatabaseExists && state.exists && state.login && !state.superuser && !state.createDB && !state.createRole &&
		!state.replication && !state.bypassRLS && !state.membership
}

type linuxSetupRestoreDatabaseRunner struct {
	admin restoreDatabaseAdmin
	roles restoreRoleAdmin
	child func(context.Context, setup.InstallationDocument, *os.File, *os.File, string, bool) (setupRestoreDatabaseDTO, error)
}

func newSetupRestoreDatabaseRunner() setupapply.BackupDatabaseController {
	return newLinuxSetupRestoreDatabaseRunner()
}

// newSetupCleanRestoreDatabaseRunner returns the intentionally separate
// protocol-2 clean-host controller. Keeping this factory distinct preserves
// the ordinary restore caller's installed-host-only static type.
func newSetupCleanRestoreDatabaseRunner() setupapply.CleanRestoreDatabaseController {
	return newLinuxSetupRestoreDatabaseRunner()
}

func newLinuxSetupRestoreDatabaseRunner() linuxSetupRestoreDatabaseRunner {
	return linuxSetupRestoreDatabaseRunner{
		admin: postgresRestoreDatabaseAdmin{},
		roles: postgresRestoreRoleAdmin{run: runPostgresRestoreCommand},
		child: runSetupRestoreDatabaseChild,
	}
}

// EnsureCleanRestoreRole is the sole clean-host PostgreSQL bootstrap
// operation. It observes the fixed PostgreSQL 16/main topology and canonical
// database absence, creates only the fixed non-privileged application role
// when absent, then re-observes exact state. It deliberately cannot create a
// database, extension, or staging database.
func (runner linuxSetupRestoreDatabaseRunner) EnsureCleanRestoreRole(ctx context.Context, document setup.InstallationDocument) error {
	if ctx == nil || ctx.Err() != nil || runner.roles == nil || !validSetupDatabaseInitializeDocument(document) {
		return setupapply.ErrRestoreConflict
	}
	state, err := runner.roles.observeRole(ctx)
	if err != nil {
		return setupapply.ErrRestorePending
	}
	if state.isExactCleanRestoreRole() {
		return nil
	}
	if !state.supportsCleanRoleCreation() {
		return setupapply.ErrRestoreConflict
	}
	if err := runner.roles.createRole(ctx); err != nil {
		return setupapply.ErrRestorePending
	}
	state, err = runner.roles.observeRole(ctx)
	if err != nil {
		return setupapply.ErrRestorePending
	}
	if !state.isExactCleanRestoreRole() {
		return setupapply.ErrRestoreConflict
	}
	return nil
}

func (runner linuxSetupRestoreDatabaseRunner) PromoteDatabase(ctx context.Context, document setup.InstallationDocument, executable, archive *os.File,
	manifest setupapply.BackupManifest) (setupapply.RestoreDatabasePromotionResult, error) {
	return runner.promoteDatabase(ctx, document, executable, archive, manifest, false)
}

// PromoteCleanDatabase promotes a protocol-2 database staged by the explicit
// clean-host recovery coordinator. Unlike PromoteDatabase, it permits the
// canonical database to be absent and never fabricates a retained database.
func (runner linuxSetupRestoreDatabaseRunner) PromoteCleanDatabase(ctx context.Context, document setup.InstallationDocument, executable, archive *os.File,
	manifest setupapply.BackupManifest) (setupapply.RestoreDatabasePromotionResult, error) {
	if manifest.RestoreProtocol != setupRestoreCleanHostProtocol {
		return setupapply.RestoreDatabasePromotionResult{}, setupapply.ErrRestoreConflict
	}
	return runner.promoteDatabase(ctx, document, executable, archive, manifest, true)
}

func (runner linuxSetupRestoreDatabaseRunner) promoteDatabase(ctx context.Context, document setup.InstallationDocument, executable, archive *os.File,
	manifest setupapply.BackupManifest, cleanHost bool) (setupapply.RestoreDatabasePromotionResult, error) {
	if ctx == nil || ctx.Err() != nil || executable == nil || archive == nil || runner.admin == nil || runner.child == nil ||
		!validSetupDatabaseInitializeDocument(document) || manifest.SetupDigest != document.Digest || manifest.ActiveKeyID != document.ActiveKeyID {
		return setupapply.RestoreDatabasePromotionResult{}, setupapply.ErrRestoreConflict
	}
	staging, stagingErr := setupapply.RestoreStagingDatabaseName(manifest.BackupID)
	retained, retainedErr := setupapply.RestoreRetainedDatabaseName(manifest.BackupID)
	canonical := document.PostgreSQLDatabase
	if stagingErr != nil || retainedErr != nil || !validSetupRestoreDatabaseName(staging) || !validSetupRestoreRetainedDatabaseName(retained) ||
		canonical != database.SetupTopologyApplicationDatabase {
		return setupapply.RestoreDatabasePromotionResult{}, setupapply.ErrRestoreConflict
	}
	changed := false
	for step := 0; step < 3; step++ {
		canonicalOwner, canonicalExists, err := runner.admin.owner(ctx, canonical)
		if err != nil {
			return setupapply.RestoreDatabasePromotionResult{}, setupapply.ErrRestorePending
		}
		stagingOwner, stagingExists, err := runner.admin.owner(ctx, staging)
		if err != nil {
			return setupapply.RestoreDatabasePromotionResult{}, setupapply.ErrRestorePending
		}
		retainedOwner, retainedExists, err := runner.admin.owner(ctx, retained)
		if err != nil {
			return setupapply.RestoreDatabasePromotionResult{}, setupapply.ErrRestorePending
		}
		if (canonicalExists && canonicalOwner != database.SetupTopologyApplicationRole) ||
			(stagingExists && stagingOwner != database.SetupTopologyApplicationRole) ||
			(retainedExists && retainedOwner != database.SetupTopologyApplicationRole) {
			return setupapply.RestoreDatabasePromotionResult{}, setupapply.ErrRestoreConflict
		}
		// Clean-host promotion has exactly two resumable shapes: staging-only
		// before the no-retain rename, and canonical-only after it. Never fall
		// through to the installed-host state machine, because doing so could
		// retain and replace a pre-existing canonical database.
		if cleanHost && (retainedExists || canonicalExists == stagingExists) {
			return setupapply.RestoreDatabasePromotionResult{}, setupapply.ErrRestoreConflict
		}
		switch {
		case cleanHost && !canonicalExists && stagingExists && !retainedExists:
			// A protocol-2 clean-host restore has no pre-restore canonical
			// database to retain. Promote the verified deterministic staging
			// database directly, then re-observe and verify it below. Older
			// protocols and every other topology remain closed.
			if err := runner.admin.terminate(ctx, staging); err != nil || runner.admin.rename(ctx, staging, canonical) != nil {
				return setupapply.RestoreDatabasePromotionResult{}, setupapply.ErrRestorePending
			}
			changed = true
			continue
		case !cleanHost && canonicalExists && stagingExists && !retainedExists:
			if err := runner.admin.terminate(ctx, canonical, staging); err != nil || runner.admin.rename(ctx, canonical, retained) != nil {
				return setupapply.RestoreDatabasePromotionResult{}, setupapply.ErrRestorePending
			}
			changed = true
			continue
		case !cleanHost && !canonicalExists && stagingExists && retainedExists:
			if err := runner.admin.terminate(ctx, staging); err != nil || runner.admin.rename(ctx, staging, canonical) != nil {
				return setupapply.RestoreDatabasePromotionResult{}, setupapply.ErrRestorePending
			}
			changed = true
			continue
		case canonicalExists && !stagingExists && (retainedExists || cleanHost):
			dto, childErr := runner.child(ctx, document, executable, archive, canonical, false)
			if childErr != nil {
				return setupapply.RestoreDatabasePromotionResult{}, setupapply.ErrRestorePending
			}
			facts := setupapply.RestoreDatabaseFacts{InstallationID: dto.InstallationID, SchemaVersion: dto.SchemaVersion,
				MigrationDigest: dto.MigrationDigest, CredentialGeneration: dto.CredentialGeneration,
				ActiveKeyID: dto.ActiveKeyID, Extensions: append([]setupapply.BackupExtension(nil), dto.Extensions...),
				VerifiedEnvelopeCount: dto.VerifiedEnvelopeCount}
			if !restoreDatabaseFactsMatchManifest(facts, manifest) {
				return setupapply.RestoreDatabasePromotionResult{}, setupapply.ErrRestorePending
			}
			status := setupapply.RestoreDatabaseActivated
			if changed {
				status = setupapply.RestoreDatabasePromoted
			}
			return setupapply.RestoreDatabasePromotionResult{Status: status, Facts: facts}, nil
		default:
			return setupapply.RestoreDatabasePromotionResult{}, setupapply.ErrRestoreConflict
		}
	}
	return setupapply.RestoreDatabasePromotionResult{}, setupapply.ErrRestorePending
}

func (runner linuxSetupRestoreDatabaseRunner) RestoreDatabase(ctx context.Context, document setup.InstallationDocument, executable, archive *os.File,
	manifest setupapply.BackupManifest) (setupapply.RestoreDatabaseResult, error) {
	if ctx == nil || ctx.Err() != nil || executable == nil || archive == nil || runner.admin == nil || runner.child == nil ||
		!validSetupDatabaseInitializeDocument(document) || manifest.SetupDigest != document.Digest || manifest.ActiveKeyID != document.ActiveKeyID {
		return setupapply.RestoreDatabaseResult{}, setupapply.ErrRestoreConflict
	}
	databaseName, err := setupapply.RestoreStagingDatabaseName(manifest.BackupID)
	retainedName, retainedErr := setupapply.RestoreRetainedDatabaseName(manifest.BackupID)
	if err != nil || retainedErr != nil || !validSetupRestoreDatabaseName(databaseName) || !validSetupRestoreRetainedDatabaseName(retainedName) {
		return setupapply.RestoreDatabaseResult{}, setupapply.ErrRestoreConflict
	}
	retainedOwner, retainedExists, retainedReadErr := runner.admin.owner(ctx, retainedName)
	if retainedReadErr != nil {
		return setupapply.RestoreDatabaseResult{}, setupapply.ErrRestorePending
	}
	if retainedExists {
		canonicalOwner, canonicalExists, ownerErr := runner.admin.owner(ctx, document.PostgreSQLDatabase)
		if ownerErr != nil || retainedOwner != database.SetupTopologyApplicationRole || !canonicalExists || canonicalOwner != database.SetupTopologyApplicationRole {
			return setupapply.RestoreDatabaseResult{}, setupapply.ErrRestorePending
		}
		dto, childErr := runner.child(ctx, document, executable, archive, document.PostgreSQLDatabase, false)
		if childErr != nil {
			return setupapply.RestoreDatabaseResult{}, setupapply.ErrRestorePending
		}
		facts := setupapply.RestoreDatabaseFacts{InstallationID: dto.InstallationID, SchemaVersion: dto.SchemaVersion,
			MigrationDigest: dto.MigrationDigest, CredentialGeneration: dto.CredentialGeneration,
			ActiveKeyID: dto.ActiveKeyID, Extensions: append([]setupapply.BackupExtension(nil), dto.Extensions...),
			VerifiedEnvelopeCount: dto.VerifiedEnvelopeCount}
		if !restoreDatabaseFactsMatchManifest(facts, manifest) {
			return setupapply.RestoreDatabaseResult{}, setupapply.ErrRestorePending
		}
		return setupapply.RestoreDatabaseResult{Status: setupapply.RestoreDatabaseUnchanged, Facts: facts}, nil
	}
	exists, err := runner.admin.exists(ctx, databaseName)
	if err != nil {
		return setupapply.RestoreDatabaseResult{}, setupapply.ErrRestorePending
	}
	created := false
	if !exists {
		if err := runner.admin.create(ctx, databaseName); err != nil {
			return setupapply.RestoreDatabaseResult{}, setupapply.ErrRestorePending
		}
		created = true
	}
	dto, err := runner.child(ctx, document, executable, archive, databaseName, created)
	if err != nil {
		return setupapply.RestoreDatabaseResult{}, setupapply.ErrRestorePending
	}
	facts := setupapply.RestoreDatabaseFacts{InstallationID: dto.InstallationID, SchemaVersion: dto.SchemaVersion,
		MigrationDigest: dto.MigrationDigest, CredentialGeneration: dto.CredentialGeneration,
		ActiveKeyID: dto.ActiveKeyID, Extensions: append([]setupapply.BackupExtension(nil), dto.Extensions...),
		VerifiedEnvelopeCount: dto.VerifiedEnvelopeCount}
	if !restoreDatabaseFactsMatchManifest(facts, manifest) {
		return setupapply.RestoreDatabaseResult{}, setupapply.ErrRestorePending
	}
	status := setupapply.RestoreDatabaseUnchanged
	if created {
		status = setupapply.RestoreDatabasePrepared
	}
	return setupapply.RestoreDatabaseResult{Status: status, Facts: facts}, nil
}

func restoreDatabaseFactsMatchManifest(facts setupapply.RestoreDatabaseFacts, manifest setupapply.BackupManifest) bool {
	if facts.InstallationID != manifest.InstallationID || facts.SchemaVersion != manifest.SchemaVersion || facts.MigrationDigest != manifest.MigrationDigest ||
		facts.CredentialGeneration != manifest.CredentialGeneration || facts.ActiveKeyID != manifest.ActiveKeyID || facts.VerifiedEnvelopeCount < 0 ||
		len(facts.Extensions) != len(manifest.Extensions) {
		return false
	}
	for index := range facts.Extensions {
		if facts.Extensions[index] != manifest.Extensions[index] {
			return false
		}
	}
	return true
}

func runSetupRestoreDatabaseChild(ctx context.Context, document setup.InstallationDocument, executable, archive *os.File,
	databaseName string, restore bool) (setupRestoreDatabaseDTO, error) {
	identityValue, ok := lookupSetupDatabaseServiceIdentity()
	if !ok || identityValue.uid == 0 || identityValue.gid == 0 {
		return setupRestoreDatabaseDTO{}, errSetupRestoreDatabaseUnavailable
	}
	authority, ok := openSetupDatabaseInitializeAuthority(document)
	if !ok || authority == nil {
		return setupRestoreDatabaseDTO{}, errSetupRestoreDatabaseUnavailable
	}
	defer authority.Close() //nolint:errcheck
	mode := setupRestoreModeInspect
	if restore {
		mode = setupRestoreModeRestore
	}
	childContext, cancel := context.WithTimeout(ctx, setupRestoreDatabaseTimeout)
	defer cancel()
	stdout := newSetupDatabaseInitializeBoundedOutput(maxSetupRestoreDatabaseDTO)
	stderr := newSetupDatabaseInitializeBoundedOutput(maxSetupRestoreDatabaseDTO)
	command := exec.CommandContext(childContext, setupDatabaseInitializeCandidateExecutablePath, "setup", "restore-database")
	command.Dir = "/"
	command.Env = []string{"LC_ALL=C", "LANG=C", setupRestoreDatabaseEnv + "=" + databaseName, setupRestoreModeEnv + "=" + mode}
	command.ExtraFiles = []*os.File{authority, executable, archive}
	command.Stdout = stdout
	command.Stderr = stderr
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: identityValue.uid, Gid: identityValue.gid, Groups: []uint32{}}}
	if command.Run() != nil || childContext.Err() != nil || stdout.Truncated() || stderr.Truncated() {
		return setupRestoreDatabaseDTO{}, errSetupRestoreDatabaseUnavailable
	}
	dto, ok := decodeSetupRestoreDatabaseDTO(stdout.Bytes())
	if !ok {
		return setupRestoreDatabaseDTO{}, errSetupRestoreDatabaseUnavailable
	}
	return dto, nil
}

func loadSetupRestoreDatabaseArchive() (*os.File, bool) {
	fd := setupRestoreDatabaseArchiveFD
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_PATH != 0 || flags&unix.O_ACCMODE != unix.O_RDONLY {
		return nil, false
	}
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || uint32(stat.Mode)&unix.S_IFMT != unix.S_IFREG || stat.Uid != 0 || stat.Gid != 0 ||
		uint32(stat.Mode&0o7777) != setupBackupArchiveMode || stat.Size <= 0 || stat.Ino == 0 {
		return nil, false
	}
	file := os.NewFile(uintptr(fd), "carlina-setup-restore-database")
	return file, file != nil
}

func loadSetupRestoreDatabaseInvocation() (string, bool, bool) {
	databaseName := os.Getenv(setupRestoreDatabaseEnv)
	mode := os.Getenv(setupRestoreModeEnv)
	if !validSetupRestoreInspectionDatabaseName(databaseName) || (mode != setupRestoreModeRestore && mode != setupRestoreModeInspect) ||
		(mode == setupRestoreModeRestore && !validSetupRestoreDatabaseName(databaseName)) {
		return "", false, false
	}
	return databaseName, mode == setupRestoreModeRestore, true
}

func validSetupRestoreDatabaseName(value string) bool {
	if !strings.HasPrefix(value, "carlina_restore_") || len(value) != len("carlina_restore_")+32 {
		return false
	}
	for _, character := range strings.TrimPrefix(value, "carlina_restore_") {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

func validSetupRestoreRetainedDatabaseName(value string) bool {
	return validSetupRestorePrefixedName(value, "carlina_retained_")
}

func validSetupRestoreInspectionDatabaseName(value string) bool {
	return value == database.SetupTopologyApplicationDatabase || validSetupRestoreDatabaseName(value)
}

func validSetupRestorePrefixedName(value, prefix string) bool {
	if !strings.HasPrefix(value, prefix) || len(value) != len(prefix)+32 {
		return false
	}
	for _, character := range strings.TrimPrefix(value, prefix) {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

func runSetupRestorePGRestore(ctx context.Context, archive *os.File, databaseName string) error {
	if ctx == nil || ctx.Err() != nil || archive == nil || !validSetupRestoreDatabaseName(databaseName) {
		return errSetupRestoreDatabaseUnavailable
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return errSetupRestoreDatabaseUnavailable
	}
	stderr := newSetupDatabaseInitializeBoundedOutput(maxSetupRestoreDatabaseDTO)
	command := exec.CommandContext(ctx, setupRestorePGRestoreCommand, setupRestorePGRestoreArguments(databaseName)...)
	command.Dir = "/"
	command.Env = []string{"LC_ALL=C", "LANG=C", "PGAPPNAME=carlina-setup-restore"}
	command.Stdin = archive
	command.Stdout = io.Discard
	command.Stderr = stderr
	// A parent-side cancellation kills the hidden galleryd child. Bind the
	// restore subprocess to that child's lifetime so it cannot continue writing
	// the staging database after its verifier/owner has disappeared.
	command.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if command.Run() != nil || ctx.Err() != nil || stderr.Truncated() {
		return errSetupRestoreDatabaseUnavailable
	}
	return nil
}

func setupRestorePGRestoreArguments(databaseName string) []string {
	return []string{"--single-transaction", "--exit-on-error", "--no-owner", "--no-acl", "--dbname=" + setupRestoreDatabaseDSN(databaseName)}
}

func verifySetupRestoreDatabaseIdentity(ctx context.Context, pool *pgxpool.Pool, databaseName string) error {
	if ctx == nil || pool == nil || !validSetupRestoreInspectionDatabaseName(databaseName) {
		return errSetupRestoreDatabaseUnavailable
	}
	var sessionUser, currentUser, currentDatabase, version string
	if pool.QueryRow(ctx, `SELECT session_user, current_user, current_database(), current_setting('server_version_num')`).Scan(
		&sessionUser, &currentUser, &currentDatabase, &version) != nil || sessionUser != database.SetupTopologyApplicationRole ||
		currentUser != database.SetupTopologyApplicationRole || currentDatabase != databaseName || len(version) < 2 || !strings.HasPrefix(version, "16") {
		return errSetupRestoreDatabaseUnavailable
	}
	return nil
}

type postgresRestoreDatabaseAdmin struct{}

type postgresRestoreRoleAdmin struct {
	run func(context.Context, restoreAdminOperation, string, ...string) ([]byte, error)
}

func (admin postgresRestoreRoleAdmin) observeRole(ctx context.Context) (restoreRoleState, error) {
	if ctx == nil || ctx.Err() != nil || admin.run == nil {
		return restoreRoleState{}, errSetupRestoreDatabaseUnavailable
	}
	output, err := admin.run(ctx, restoreAdminInspectRole, database.SetupTopologyApplicationDatabase)
	if err != nil {
		return restoreRoleState{}, errSetupRestoreDatabaseUnavailable
	}
	return parseSetupRestoreRoleState(output)
}

func (admin postgresRestoreRoleAdmin) createRole(ctx context.Context) error {
	if ctx == nil || ctx.Err() != nil || admin.run == nil {
		return errSetupRestoreDatabaseUnavailable
	}
	_, err := admin.run(ctx, restoreAdminCreateRole, database.SetupTopologyApplicationDatabase)
	if err != nil {
		return errSetupRestoreDatabaseUnavailable
	}
	return nil
}

func parseSetupRestoreRoleState(output []byte) (restoreRoleState, error) {
	line := string(output)
	if !strings.HasSuffix(line, "\n") || strings.Count(line, "\n") != 1 {
		return restoreRoleState{}, errSetupRestoreDatabaseUnavailable
	}
	fields := strings.Split(strings.TrimSuffix(line, "\n"), "|")
	if len(fields) != 11 || fields[1] != setupRestorePGDataDirectory {
		return restoreRoleState{}, errSetupRestoreDatabaseUnavailable
	}
	major, err := strconv.ParseUint(fields[0], 10, 32)
	if err != nil {
		return restoreRoleState{}, errSetupRestoreDatabaseUnavailable
	}
	parseBit := func(field string) (bool, bool) {
		if field == "0" {
			return false, true
		}
		if field == "1" {
			return true, true
		}
		return false, false
	}
	canonicalDatabaseExists, canonicalOK := parseBit(fields[2])
	exists, existsOK := parseBit(fields[3])
	if !canonicalOK || !existsOK {
		return restoreRoleState{}, errSetupRestoreDatabaseUnavailable
	}
	// A missing role has seven intentionally empty attribute columns after the
	// role-exists flag. Any partially populated row is malformed rather than a
	// topology to repair.
	if !exists {
		for _, field := range fields[4:] {
			if field != "" {
				return restoreRoleState{}, errSetupRestoreDatabaseUnavailable
			}
		}
		return restoreRoleState{postgresVersionNum: uint32(major), dataDirectory: fields[1], canonicalDatabaseExists: canonicalDatabaseExists}, nil
	}
	values := make([]bool, 7)
	for index, field := range fields[4:] {
		value, ok := parseBit(field)
		if !ok {
			return restoreRoleState{}, errSetupRestoreDatabaseUnavailable
		}
		values[index] = value
	}
	return restoreRoleState{postgresVersionNum: uint32(major), dataDirectory: fields[1], canonicalDatabaseExists: canonicalDatabaseExists, exists: true,
		login: values[0], superuser: values[1], createDB: values[2], createRole: values[3], replication: values[4], bypassRLS: values[5], membership: values[6]}, nil
}

func (postgresRestoreDatabaseAdmin) exists(ctx context.Context, databaseName string) (bool, error) {
	_, exists, err := (postgresRestoreDatabaseAdmin{}).owner(ctx, databaseName)
	return exists, err
}

func (postgresRestoreDatabaseAdmin) owner(ctx context.Context, databaseName string) (string, bool, error) {
	output, err := runPostgresRestoreCommand(ctx, restoreAdminInspect, databaseName)
	if err != nil {
		return "", false, err
	}
	value := strings.TrimSuffix(string(output), "\n")
	if value == "" {
		return "", false, nil
	}
	prefix := databaseName + "|"
	if !strings.HasPrefix(value, prefix) || strings.Contains(strings.TrimPrefix(value, prefix), "\n") {
		return "", false, errSetupRestoreDatabaseUnavailable
	}
	return strings.TrimPrefix(value, prefix), true, nil
}

func (postgresRestoreDatabaseAdmin) create(ctx context.Context, databaseName string) error {
	if _, err := runPostgresRestoreCommand(ctx, restoreAdminCreate, databaseName); err != nil {
		return err
	}
	_, err := runPostgresRestoreCommand(ctx, restoreAdminExtensions, databaseName)
	return err
}

func (postgresRestoreDatabaseAdmin) terminate(ctx context.Context, databaseNames ...string) error {
	if len(databaseNames) == 0 {
		return errSetupRestoreDatabaseUnavailable
	}
	_, err := runPostgresRestoreCommand(ctx, restoreAdminTerminate, databaseNames[0], databaseNames[1:]...)
	return err
}

func (postgresRestoreDatabaseAdmin) rename(ctx context.Context, source, destination string) error {
	_, err := runPostgresRestoreCommand(ctx, restoreAdminRename, source, destination)
	return err
}

type restoreAdminOperation uint8

const (
	restoreAdminInspect restoreAdminOperation = iota + 1
	restoreAdminCreate
	restoreAdminExtensions
	restoreAdminTerminate
	restoreAdminRename
	restoreAdminInspectRole
	restoreAdminCreateRole
)

func runPostgresRestoreCommand(ctx context.Context, operation restoreAdminOperation, databaseName string, additional ...string) ([]byte, error) {
	if ctx == nil || ctx.Err() != nil || !validSetupRestoreAdminDatabaseName(databaseName) {
		return nil, errSetupRestoreDatabaseUnavailable
	}
	account, err := user.Lookup("postgres")
	if err != nil {
		return nil, errSetupRestoreDatabaseUnavailable
	}
	uid, uidErr := strconv.ParseUint(account.Uid, 10, 32)
	gid, gidErr := strconv.ParseUint(account.Gid, 10, 32)
	if uidErr != nil || gidErr != nil || uid == 0 || gid == 0 {
		return nil, errSetupRestoreDatabaseUnavailable
	}
	command, stdout, stderr, err := newPostgresRestoreCommand(ctx, uint32(uid), uint32(gid), operation, databaseName, additional...)
	if err != nil {
		return nil, errSetupRestoreDatabaseUnavailable
	}
	if command.Run() != nil || ctx.Err() != nil || stdout.Truncated() || stderr.Truncated() {
		return nil, errSetupRestoreDatabaseUnavailable
	}
	return append([]byte(nil), stdout.Bytes()...), nil
}

func newPostgresRestoreCommand(ctx context.Context, uid, gid uint32, operation restoreAdminOperation, databaseName string,
	additional ...string,
) (*exec.Cmd, *setupDatabaseInitializeBoundedOutput, *setupDatabaseInitializeBoundedOutput, error) {
	if ctx == nil || ctx.Err() != nil || uid == 0 || gid == 0 {
		return nil, nil, nil, errSetupRestoreDatabaseUnavailable
	}
	commandPath, arguments, ok := postgresRestoreCommand(operation, databaseName, additional...)
	if !ok {
		return nil, nil, nil, errSetupRestoreDatabaseUnavailable
	}
	stdout := newSetupDatabaseInitializeBoundedOutput(maxSetupRestoreDatabaseDTO)
	stderr := newSetupDatabaseInitializeBoundedOutput(maxSetupRestoreDatabaseDTO)
	command := exec.CommandContext(ctx, commandPath, arguments...)
	command.Dir = "/"
	command.Env = []string{"LC_ALL=C", "LANG=C", "PGAPPNAME=carlina-setup-restore-admin"}
	command.Stdout = stdout
	command.Stderr = stderr
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: gid, Groups: []uint32{}}}
	return command, stdout, stderr, nil
}

func postgresRestoreCommand(operation restoreAdminOperation, databaseName string, additional ...string) (string, []string, bool) {
	if !validSetupRestoreAdminDatabaseName(databaseName) {
		return "", nil, false
	}
	switch operation {
	case restoreAdminInspect:
		if len(additional) != 0 {
			return "", nil, false
		}
		query := "SELECT datname || '|' || pg_get_userbyid(datdba) FROM pg_database WHERE datname = '" + databaseName + "'"
		return setupRestorePsqlCommand, []string{"--no-psqlrc", "--quiet", "--tuples-only", "--no-align", "--host=/var/run/postgresql", "--port=5432", "--username=postgres", "--dbname=postgres", "--command=" + query}, true
	case restoreAdminCreate:
		if len(additional) != 0 || !validSetupRestoreDatabaseName(databaseName) {
			return "", nil, false
		}
		return setupRestoreCreatedbCommand, []string{"--host=/var/run/postgresql", "--port=5432", "--username=postgres", "--owner=" + database.SetupTopologyApplicationRole, "--template=template0", "--encoding=UTF8", databaseName}, true
	case restoreAdminExtensions:
		if len(additional) != 0 || !validSetupRestoreDatabaseName(databaseName) {
			return "", nil, false
		}
		return setupRestorePsqlCommand, []string{"--no-psqlrc", "--quiet", "--set=ON_ERROR_STOP=1", "--host=/var/run/postgresql", "--port=5432", "--username=postgres", "--dbname=" + databaseName, "--command=CREATE EXTENSION postgis; CREATE EXTENSION vector;"}, true
	case restoreAdminTerminate:
		names := append([]string{databaseName}, additional...)
		for _, name := range names {
			if !validSetupRestoreAdminDatabaseName(name) {
				return "", nil, false
			}
		}
		quoted := make([]string, len(names))
		for index, name := range names {
			quoted[index] = "'" + name + "'"
		}
		query := "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE pid <> pg_backend_pid() AND datname IN (" + strings.Join(quoted, ",") + ")"
		return setupRestorePsqlCommand, []string{"--no-psqlrc", "--quiet", "--set=ON_ERROR_STOP=1", "--host=/var/run/postgresql", "--port=5432", "--username=postgres", "--dbname=postgres", "--command=" + query}, true
	case restoreAdminRename:
		if len(additional) != 1 || !validSetupRestoreAdminDatabaseName(additional[0]) || additional[0] == databaseName {
			return "", nil, false
		}
		query := `ALTER DATABASE "` + databaseName + `" RENAME TO "` + additional[0] + `"`
		return setupRestorePsqlCommand, []string{"--no-psqlrc", "--quiet", "--set=ON_ERROR_STOP=1", "--host=/var/run/postgresql", "--port=5432", "--username=postgres", "--dbname=postgres", "--command=" + query}, true
	case restoreAdminInspectRole:
		if len(additional) != 0 || databaseName != database.SetupTopologyApplicationDatabase {
			return "", nil, false
		}
		query := "SELECT current_setting('server_version_num'), current_setting('data_directory'), " +
			"CASE WHEN EXISTS (SELECT 1 FROM pg_database WHERE datname = 'carlina_gallery') THEN '1' ELSE '0' END, " +
			"CASE WHEN EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'nc-gallery') THEN '1' ELSE '0' END, " +
			"COALESCE((SELECT CASE WHEN rolcanlogin THEN '1' ELSE '0' END FROM pg_roles WHERE rolname = 'nc-gallery'), ''), " +
			"COALESCE((SELECT CASE WHEN rolsuper THEN '1' ELSE '0' END FROM pg_roles WHERE rolname = 'nc-gallery'), ''), " +
			"COALESCE((SELECT CASE WHEN rolcreatedb THEN '1' ELSE '0' END FROM pg_roles WHERE rolname = 'nc-gallery'), ''), " +
			"COALESCE((SELECT CASE WHEN rolcreaterole THEN '1' ELSE '0' END FROM pg_roles WHERE rolname = 'nc-gallery'), ''), " +
			"COALESCE((SELECT CASE WHEN rolreplication THEN '1' ELSE '0' END FROM pg_roles WHERE rolname = 'nc-gallery'), ''), " +
			"COALESCE((SELECT CASE WHEN rolbypassrls THEN '1' ELSE '0' END FROM pg_roles WHERE rolname = 'nc-gallery'), ''), " +
			"COALESCE((SELECT CASE WHEN EXISTS (SELECT 1 FROM pg_auth_members membership WHERE membership.member = role.oid) THEN '1' ELSE '0' END FROM pg_roles role WHERE role.rolname = 'nc-gallery'), '');"
		return setupRestorePsqlCommand, []string{"--no-psqlrc", "--quiet", "--tuples-only", "--no-align", "--host=/var/run/postgresql", "--port=5432", "--username=postgres", "--dbname=postgres", "--command=" + query}, true
	case restoreAdminCreateRole:
		if len(additional) != 0 || databaseName != database.SetupTopologyApplicationDatabase {
			return "", nil, false
		}
		return setupRestorePsqlCommand, []string{"--no-psqlrc", "--quiet", "--set=ON_ERROR_STOP=1", "--host=/var/run/postgresql", "--port=5432", "--username=postgres", "--dbname=postgres", "--command=CREATE ROLE \"nc-gallery\" LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;"}, true
	default:
		return "", nil, false
	}
}

func validSetupRestoreAdminDatabaseName(value string) bool {
	return value == database.SetupTopologyApplicationDatabase || validSetupRestoreDatabaseName(value) || validSetupRestoreRetainedDatabaseName(value)
}

var _ setupapply.BackupDatabaseController = linuxSetupRestoreDatabaseRunner{}
var _ setupapply.CleanRestoreDatabaseController = linuxSetupRestoreDatabaseRunner{}
