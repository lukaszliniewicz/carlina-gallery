package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

const (
	setupBackupDatabaseVersion = 1
	setupBackupDatabaseTimeout = 60 * time.Minute
	maxSetupBackupDatabaseDTO  = 16 << 10
)

var errSetupBackupDatabaseUnavailable = errors.New("setup backup database is unavailable")

var (
	backupDatabaseSnapshotPattern = regexp.MustCompile(`^[0-9A-F]{8}-[0-9A-F]{8}-[1-9][0-9]*$`)
	backupDatabaseUUIDPattern     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

type setupBackupDatabaseDTO struct {
	Version              int                          `json:"version"`
	InstallationID       string                       `json:"installation_id"`
	SchemaVersion        uint32                       `json:"schema_version"`
	MigrationDigest      string                       `json:"migration_digest"`
	CredentialGeneration int64                        `json:"credential_generation"`
	ActiveKeyID          string                       `json:"active_key_id"`
	Extensions           []setupapply.BackupExtension `json:"extensions"`
}

type setupBackupDatabaseSnapshot struct {
	InstallationID       string
	SchemaVersion        uint32
	MigrationDigest      string
	CredentialGeneration int64
	ActiveKeyID          string
	Extensions           []setupapply.BackupExtension
}

type setupBackupDatabaseDependencies struct {
	openPool        func(context.Context) (*pgxpool.Pool, error)
	closePool       func(*pgxpool.Pool)
	topology        func(context.Context, *pgxpool.Pool) database.SetupTopologyReport
	requireCurrent  func(context.Context, *pgxpool.Pool) error
	archiveSnapshot func(context.Context, *pgxpool.Pool, *os.File) (setupBackupDatabaseSnapshot, error)
}

func newSetupBackupDatabaseDependencies() setupBackupDatabaseDependencies {
	return setupBackupDatabaseDependencies{
		openPool: func(ctx context.Context) (*pgxpool.Pool, error) {
			return database.Open(ctx, setupDatabaseDSN, database.PoolSettings{MaxConnections: 1, MinConnections: 0, ConnectTimeout: 5 * time.Second})
		},
		closePool: func(pool *pgxpool.Pool) { pool.Close() }, topology: database.InspectSetupTopology,
		requireCurrent: database.RequireCurrent, archiveSnapshot: archiveSetupBackupDatabaseSnapshot,
	}
}

func runSetupBackupDatabase(args []string, stdout io.Writer, _ io.Writer) error {
	return runSetupBackupDatabaseWithDependencies(args, stdout, runningAsSetupDatabaseServiceIdentity,
		loadSetupDatabaseInitializeAuthority, loadSetupDatabaseInitializeCandidate, loadSetupBackupDatabaseDestination,
		newSetupBackupDatabaseDependencies())
}

func runSetupBackupDatabaseWithDependencies(args []string, stdout io.Writer, isService func() bool,
	loadAuthority func() (setup.InstallationDocument, bool), loadCandidate func() bool, loadDestination func() (*os.File, bool),
	dependencies setupBackupDatabaseDependencies) error {
	if len(args) != 0 || stdout == nil || isService == nil || loadAuthority == nil || loadCandidate == nil || loadDestination == nil ||
		!isService() || dependencies.openPool == nil || dependencies.closePool == nil || dependencies.topology == nil ||
		dependencies.requireCurrent == nil || dependencies.archiveSnapshot == nil {
		return errSetupBackupDatabaseUnavailable
	}
	document, ok := loadAuthority()
	if !ok || !validSetupDatabaseInitializeDocument(document) || !loadCandidate() {
		return errSetupBackupDatabaseUnavailable
	}
	destination, ok := loadDestination()
	if !ok || destination == nil {
		return errSetupBackupDatabaseUnavailable
	}
	defer destination.Close() //nolint:errcheck
	ctx, cancel := context.WithTimeout(context.Background(), setupBackupDatabaseTimeout)
	defer cancel()
	pool, err := dependencies.openPool(ctx)
	if err != nil || pool == nil {
		return errSetupBackupDatabaseUnavailable
	}
	defer dependencies.closePool(pool)
	if !dependencies.topology(ctx, pool).Healthy() || dependencies.requireCurrent(ctx, pool) != nil {
		return errSetupBackupDatabaseUnavailable
	}
	after, err := dependencies.archiveSnapshot(ctx, pool, destination)
	if err != nil || !validSetupBackupDatabaseSnapshot(after, document) || !dependencies.topology(ctx, pool).Healthy() || dependencies.requireCurrent(ctx, pool) != nil {
		return errSetupBackupDatabaseUnavailable
	}
	dto := setupBackupDatabaseDTO{Version: setupBackupDatabaseVersion, InstallationID: after.InstallationID,
		SchemaVersion: after.SchemaVersion, MigrationDigest: after.MigrationDigest,
		CredentialGeneration: after.CredentialGeneration, ActiveKeyID: after.ActiveKeyID,
		Extensions: append([]setupapply.BackupExtension(nil), after.Extensions...)}
	if err := json.NewEncoder(stdout).Encode(dto); err != nil {
		return errors.New("write setup backup database result")
	}
	return nil
}

type setupBackupDatabaseQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func archiveSetupBackupDatabaseSnapshot(ctx context.Context, pool *pgxpool.Pool, destination *os.File) (result setupBackupDatabaseSnapshot, returnedErr error) {
	if ctx == nil || pool == nil || destination == nil {
		return setupBackupDatabaseSnapshot{}, errSetupBackupDatabaseUnavailable
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return setupBackupDatabaseSnapshot{}, errSetupBackupDatabaseUnavailable
	}
	defer func() {
		if returnedErr != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
		}
	}()
	var snapshotID string
	if tx.QueryRow(ctx, `SELECT pg_export_snapshot()`).Scan(&snapshotID) != nil || !backupDatabaseSnapshotPattern.MatchString(snapshotID) {
		return setupBackupDatabaseSnapshot{}, errSetupBackupDatabaseUnavailable
	}
	before, err := readSetupBackupDatabaseSnapshot(ctx, tx)
	if err != nil || runSetupBackupPGDump(ctx, destination, snapshotID) != nil {
		return setupBackupDatabaseSnapshot{}, errSetupBackupDatabaseUnavailable
	}
	after, err := readSetupBackupDatabaseSnapshot(ctx, tx)
	if err != nil || !sameSetupBackupDatabaseSnapshot(before, after) || tx.Commit(ctx) != nil {
		return setupBackupDatabaseSnapshot{}, errSetupBackupDatabaseUnavailable
	}
	return after, nil
}

func readSetupBackupDatabaseSnapshot(ctx context.Context, querier setupBackupDatabaseQuerier) (setupBackupDatabaseSnapshot, error) {
	if ctx == nil || querier == nil {
		return setupBackupDatabaseSnapshot{}, errSetupBackupDatabaseUnavailable
	}
	var result setupBackupDatabaseSnapshot
	if err := querier.QueryRow(ctx, `
		SELECT installation_id::text, credential_key_generation, COALESCE(credential_active_key_id, '')
		FROM carlina.installation WHERE singleton`).Scan(&result.InstallationID, &result.CredentialGeneration, &result.ActiveKeyID); err != nil {
		return setupBackupDatabaseSnapshot{}, errSetupBackupDatabaseUnavailable
	}
	rows, err := querier.Query(ctx, `SELECT version, name, checksum FROM carlina.schema_migrations ORDER BY version`)
	if err != nil {
		return setupBackupDatabaseSnapshot{}, errSetupBackupDatabaseUnavailable
	}
	hash := sha256.New()
	var count int
	for rows.Next() {
		var version int64
		var name, checksum string
		if rows.Scan(&version, &name, &checksum) != nil || version <= 0 || version > math.MaxUint32 || name == "" || len(checksum) != 64 {
			rows.Close()
			return setupBackupDatabaseSnapshot{}, errSetupBackupDatabaseUnavailable
		}
		if _, err := fmt.Fprintf(hash, "%d:%s:%s\n", version, name, checksum); err != nil {
			rows.Close()
			return setupBackupDatabaseSnapshot{}, errSetupBackupDatabaseUnavailable
		}
		result.SchemaVersion = uint32(version)
		count++
	}
	if rows.Err() != nil || count == 0 {
		rows.Close()
		return setupBackupDatabaseSnapshot{}, errSetupBackupDatabaseUnavailable
	}
	rows.Close()
	result.MigrationDigest = hex.EncodeToString(hash.Sum(nil))
	extensionRows, err := querier.Query(ctx, `SELECT extname, extversion FROM pg_extension WHERE extname IN ('postgis', 'vector') ORDER BY extname`)
	if err != nil {
		return setupBackupDatabaseSnapshot{}, errSetupBackupDatabaseUnavailable
	}
	defer extensionRows.Close()
	for extensionRows.Next() {
		var extension setupapply.BackupExtension
		if extensionRows.Scan(&extension.Name, &extension.Version) != nil {
			return setupBackupDatabaseSnapshot{}, errSetupBackupDatabaseUnavailable
		}
		result.Extensions = append(result.Extensions, extension)
	}
	if extensionRows.Err() != nil {
		return setupBackupDatabaseSnapshot{}, errSetupBackupDatabaseUnavailable
	}
	return result, nil
}

func validSetupBackupDatabaseSnapshot(value setupBackupDatabaseSnapshot, document setup.InstallationDocument) bool {
	return backupDatabaseUUIDPattern.MatchString(value.InstallationID) && value.SchemaVersion > 0 && len(value.MigrationDigest) == 64 &&
		value.CredentialGeneration > 0 && value.ActiveKeyID == document.ActiveKeyID &&
		len(value.Extensions) == 2 && value.Extensions[0].Name == "postgis" && value.Extensions[0].Version != "" &&
		value.Extensions[1].Name == "vector" && value.Extensions[1].Version != ""
}

func sameSetupBackupDatabaseSnapshot(first, second setupBackupDatabaseSnapshot) bool {
	if first.InstallationID != second.InstallationID || first.SchemaVersion != second.SchemaVersion || first.MigrationDigest != second.MigrationDigest ||
		first.CredentialGeneration != second.CredentialGeneration || first.ActiveKeyID != second.ActiveKeyID || len(first.Extensions) != len(second.Extensions) {
		return false
	}
	for index := range first.Extensions {
		if first.Extensions[index] != second.Extensions[index] {
			return false
		}
	}
	return true
}

func decodeSetupBackupDatabaseDTO(document []byte) (setupBackupDatabaseDTO, bool) {
	if len(document) == 0 || len(document) > maxSetupBackupDatabaseDTO {
		return setupBackupDatabaseDTO{}, false
	}
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	var value setupBackupDatabaseDTO
	if decoder.Decode(&value) != nil {
		return setupBackupDatabaseDTO{}, false
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return setupBackupDatabaseDTO{}, false
	}
	canonical, err := json.Marshal(value)
	trimmed := bytes.TrimSuffix(document, []byte{'\n'})
	if err != nil || !bytes.Equal(canonical, trimmed) {
		return setupBackupDatabaseDTO{}, false
	}
	snapshot := setupBackupDatabaseSnapshot{InstallationID: value.InstallationID, SchemaVersion: value.SchemaVersion,
		MigrationDigest: value.MigrationDigest, CredentialGeneration: value.CredentialGeneration,
		ActiveKeyID: value.ActiveKeyID, Extensions: append([]setupapply.BackupExtension(nil), value.Extensions...)}
	placeholder := setup.InstallationDocument{ActiveKeyID: value.ActiveKeyID}
	return value, value.Version == setupBackupDatabaseVersion && validSetupBackupDatabaseSnapshot(snapshot, placeholder)
}
