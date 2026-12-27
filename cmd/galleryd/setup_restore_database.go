package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

const (
	setupRestoreDatabaseVersion = 1
	setupRestoreDatabaseTimeout = 60 * time.Minute
	maxSetupRestoreDatabaseDTO  = 16 << 10
)

var errSetupRestoreDatabaseUnavailable = errors.New("setup restore database is unavailable")

type setupRestoreDatabaseDTO struct {
	Version               int                          `json:"version"`
	InstallationID        string                       `json:"installation_id"`
	SchemaVersion         uint32                       `json:"schema_version"`
	MigrationDigest       string                       `json:"migration_digest"`
	CredentialGeneration  int64                        `json:"credential_generation"`
	ActiveKeyID           string                       `json:"active_key_id"`
	Extensions            []setupapply.BackupExtension `json:"extensions"`
	VerifiedEnvelopeCount int64                        `json:"verified_envelope_count"`
}

type setupRestoreDatabaseDependencies struct {
	restoreArchive func(context.Context, *os.File, string) error
	openPool       func(context.Context, string) (*pgxpool.Pool, error)
	closePool      func(*pgxpool.Pool)
	requireCurrent func(context.Context, *pgxpool.Pool) error
	readSnapshot   func(context.Context, setupBackupDatabaseQuerier) (setupBackupDatabaseSnapshot, error)
	verifyIdentity func(context.Context, *pgxpool.Pool, string) error
	verifyRecovery func(context.Context, *pgxpool.Pool, *identity.CredentialKeyring) (credentialkeys.RecoveryVerification, error)
	loadKeyring    func(string, string, string) (*identity.CredentialKeyring, error)
}

func newSetupRestoreDatabaseDependencies() setupRestoreDatabaseDependencies {
	return setupRestoreDatabaseDependencies{
		restoreArchive: runSetupRestorePGRestore,
		openPool: func(ctx context.Context, databaseName string) (*pgxpool.Pool, error) {
			return database.Open(ctx, setupRestoreDatabaseDSN(databaseName), database.PoolSettings{MaxConnections: 1, MinConnections: 0, ConnectTimeout: 5 * time.Second})
		},
		closePool: func(pool *pgxpool.Pool) { pool.Close() }, requireCurrent: database.RequireCurrent,
		readSnapshot: readSetupBackupDatabaseSnapshot, verifyIdentity: verifySetupRestoreDatabaseIdentity,
		verifyRecovery: func(ctx context.Context, pool *pgxpool.Pool, keyring *identity.CredentialKeyring) (credentialkeys.RecoveryVerification, error) {
			repository, err := jobs.New(pool, jobs.Options{})
			if err != nil {
				return credentialkeys.RecoveryVerification{}, errSetupRestoreDatabaseUnavailable
			}
			service, err := credentialkeys.NewService(pool, repository, keyring)
			if err != nil {
				return credentialkeys.RecoveryVerification{}, errSetupRestoreDatabaseUnavailable
			}
			return service.VerifyRecovery(ctx)
		},
		loadKeyring: identity.LoadCredentialKeyring,
	}
}

func runSetupRestoreDatabase(args []string, stdout io.Writer, _ io.Writer) error {
	return runSetupRestoreDatabaseWithDependencies(args, stdout, runningAsSetupDatabaseServiceIdentity,
		loadSetupDatabaseInitializeAuthority, loadSetupDatabaseInitializeCandidate, loadSetupRestoreDatabaseArchive,
		loadSetupRestoreDatabaseInvocation, newSetupRestoreDatabaseDependencies())
}

func runSetupRestoreDatabaseWithDependencies(args []string, stdout io.Writer, isService func() bool,
	loadAuthority func() (setup.InstallationDocument, bool), loadCandidate func() bool, loadArchive func() (*os.File, bool),
	loadInvocation func() (string, bool, bool), dependencies setupRestoreDatabaseDependencies) error {
	if len(args) != 0 || stdout == nil || isService == nil || loadAuthority == nil || loadCandidate == nil || loadArchive == nil || loadInvocation == nil ||
		!isService() || dependencies.restoreArchive == nil || dependencies.openPool == nil || dependencies.closePool == nil || dependencies.requireCurrent == nil ||
		dependencies.readSnapshot == nil || dependencies.verifyIdentity == nil || dependencies.verifyRecovery == nil || dependencies.loadKeyring == nil {
		return errSetupRestoreDatabaseUnavailable
	}
	document, ok := loadAuthority()
	if !ok || !validSetupDatabaseInitializeDocument(document) || !loadCandidate() {
		return errSetupRestoreDatabaseUnavailable
	}
	archive, ok := loadArchive()
	if !ok || archive == nil {
		return errSetupRestoreDatabaseUnavailable
	}
	defer archive.Close() //nolint:errcheck
	databaseName, restore, ok := loadInvocation()
	if !ok || !validSetupRestoreInspectionDatabaseName(databaseName) || (restore && !validSetupRestoreDatabaseName(databaseName)) {
		return errSetupRestoreDatabaseUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), setupRestoreDatabaseTimeout)
	defer cancel()
	if restore && dependencies.restoreArchive(ctx, archive, databaseName) != nil {
		return errSetupRestoreDatabaseUnavailable
	}
	pool, err := dependencies.openPool(ctx, databaseName)
	if err != nil || pool == nil {
		return errSetupRestoreDatabaseUnavailable
	}
	defer dependencies.closePool(pool)
	if dependencies.verifyIdentity(ctx, pool, databaseName) != nil || dependencies.requireCurrent(ctx, pool) != nil {
		return errSetupRestoreDatabaseUnavailable
	}
	snapshot, err := dependencies.readSnapshot(ctx, pool)
	if err != nil || !validSetupBackupDatabaseSnapshot(snapshot, document) {
		return errSetupRestoreDatabaseUnavailable
	}
	keyring, err := dependencies.loadKeyring(document.ActiveKeyFile, document.ActiveKeyID, document.PreviousKeyManifestFile)
	if err != nil {
		return errSetupRestoreDatabaseUnavailable
	}
	verification, err := dependencies.verifyRecovery(ctx, pool, keyring)
	if err != nil || verification.Generation != snapshot.CredentialGeneration || verification.VerifiedEnvelopeCount < 0 {
		return errSetupRestoreDatabaseUnavailable
	}
	dto := setupRestoreDatabaseDTO{Version: setupRestoreDatabaseVersion, InstallationID: snapshot.InstallationID,
		SchemaVersion: snapshot.SchemaVersion, MigrationDigest: snapshot.MigrationDigest,
		CredentialGeneration: snapshot.CredentialGeneration, ActiveKeyID: snapshot.ActiveKeyID,
		Extensions: append([]setupapply.BackupExtension(nil), snapshot.Extensions...), VerifiedEnvelopeCount: verification.VerifiedEnvelopeCount}
	if err := json.NewEncoder(stdout).Encode(dto); err != nil {
		return errors.New("write setup restore database result")
	}
	return nil
}

func setupRestoreDatabaseDSN(databaseName string) string {
	return "host=/var/run/postgresql port=5432 dbname=" + databaseName + " user=nc-gallery sslmode=disable"
}

func decodeSetupRestoreDatabaseDTO(document []byte) (setupRestoreDatabaseDTO, bool) {
	if len(document) == 0 || len(document) > maxSetupRestoreDatabaseDTO {
		return setupRestoreDatabaseDTO{}, false
	}
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	var value setupRestoreDatabaseDTO
	if decoder.Decode(&value) != nil {
		return setupRestoreDatabaseDTO{}, false
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return setupRestoreDatabaseDTO{}, false
	}
	canonical, err := json.Marshal(value)
	trimmed := bytes.TrimSuffix(document, []byte{'\n'})
	if err != nil || !bytes.Equal(canonical, trimmed) || value.Version != setupRestoreDatabaseVersion || value.VerifiedEnvelopeCount < 0 {
		return setupRestoreDatabaseDTO{}, false
	}
	snapshot := setupBackupDatabaseSnapshot{InstallationID: value.InstallationID, SchemaVersion: value.SchemaVersion,
		MigrationDigest: value.MigrationDigest, CredentialGeneration: value.CredentialGeneration,
		ActiveKeyID: value.ActiveKeyID, Extensions: append([]setupapply.BackupExtension(nil), value.Extensions...)}
	return value, validSetupBackupDatabaseSnapshot(snapshot, setup.InstallationDocument{ActiveKeyID: value.ActiveKeyID})
}
