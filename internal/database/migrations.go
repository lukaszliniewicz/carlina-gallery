package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	migrationfs "github.com/lukaszliniewicz/carlina-gallery/db"
)

// migrationApplyError keeps the database's own message out of what is printed,
// because it can quote stored data.
type migrationApplyError struct {
	version int64
	err     error
}

func (err *migrationApplyError) Error() string { return "database migration apply failed" }

func (err *migrationApplyError) Unwrap() error { return err.err }

const migrationAdvisoryLock int64 = 0x4361726c696e61

var migrationNamePattern = regexp.MustCompile(`^(\d{6})_([a-z][a-z0-9_]*)\.sql$`)

// Migration is one immutable embedded SQL migration.
type Migration struct {
	Version  int64  `json:"version"`
	Name     string `json:"name"`
	Checksum string `json:"checksum"`
	SQL      string `json:"-"`
}

// AppliedMigration is the durable ledger record for one committed migration.
type AppliedMigration struct {
	Version     int64     `json:"version"`
	Name        string    `json:"name"`
	Checksum    string    `json:"checksum"`
	AppliedAt   time.Time `json:"applied_at"`
	ExecutionMS int64     `json:"execution_ms"`
}

// SchemaPlan compares the database ledger with this binary.
type SchemaPlan struct {
	CurrentVersion int64       `json:"current_version"`
	LatestVersion  int64       `json:"latest_version"`
	Pending        []Migration `json:"pending"`
}

// MigrationRun is emitted by the migrate command.
type MigrationRun struct {
	Status         string             `json:"status"`
	CurrentVersion int64              `json:"current_version"`
	LatestVersion  int64              `json:"latest_version"`
	Applied        []AppliedMigration `json:"applied"`
}

type migrationQueryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

// LoadMigrations validates and hashes the migrations embedded in this binary.
func LoadMigrations() ([]Migration, error) {
	return loadMigrations(migrationfs.Migrations)
}

func loadMigrations(files fs.FS) ([]Migration, error) {
	names, err := fs.Glob(files, "migrations/*.sql")
	if err != nil {
		return nil, fmt.Errorf("list embedded migrations: %w", err)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("no embedded migrations")
	}
	sort.Strings(names)

	migrations := make([]Migration, 0, len(names))
	for index, filename := range names {
		base := path.Base(filename)
		parts := migrationNamePattern.FindStringSubmatch(base)
		if parts == nil {
			return nil, fmt.Errorf("invalid migration filename %q", base)
		}
		version, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse migration version %q: %w", parts[1], err)
		}
		expectedVersion := int64(index + 1)
		if version != expectedVersion {
			return nil, fmt.Errorf("migration %q has version %d, want contiguous version %d", base, version, expectedVersion)
		}
		contents, err := fs.ReadFile(files, filename)
		if err != nil {
			return nil, fmt.Errorf("read migration %q: %w", base, err)
		}
		if strings.TrimSpace(string(contents)) == "" {
			return nil, fmt.Errorf("migration %q is empty", base)
		}
		hash := sha256.Sum256(contents)
		migrations = append(migrations, Migration{
			Version:  version,
			Name:     parts[2],
			Checksum: hex.EncodeToString(hash[:]),
			SQL:      string(contents),
		})
	}
	return migrations, nil
}

// PlanMigrations rejects database drift and returns the ordered pending suffix.
func PlanMigrations(available []Migration, applied []AppliedMigration) (SchemaPlan, error) {
	plan := SchemaPlan{Pending: make([]Migration, 0)}
	if len(available) > 0 {
		plan.LatestVersion = available[len(available)-1].Version
	}
	// Until the first release there were 206 steps, which are one now.
	if len(applied) > 0 && applied[0].Name == "installation" {
		return SchemaPlan{}, fmt.Errorf("this database is from before the first release, and the gallery needs a new, empty one")
	}
	if len(applied) > len(available) {
		return SchemaPlan{}, fmt.Errorf("database schema is newer than this binary")
	}
	for index, record := range applied {
		expected := available[index]
		if record.Version != expected.Version {
			return SchemaPlan{}, fmt.Errorf("applied migration sequence has version %d, want %d", record.Version, expected.Version)
		}
		if record.Name != expected.Name {
			return SchemaPlan{}, fmt.Errorf("migration %06d name is %q, binary expects %q", record.Version, record.Name, expected.Name)
		}
		if record.Checksum != expected.Checksum {
			return SchemaPlan{}, fmt.Errorf("migration %06d checksum differs from this binary", record.Version)
		}
		plan.CurrentVersion = record.Version
	}
	plan.Pending = append(plan.Pending, available[len(applied):]...)
	return plan, nil
}

// InspectSchema reads the migration ledger without changing the database.
func InspectSchema(ctx context.Context, queryer migrationQueryer) (SchemaPlan, error) {
	available, err := LoadMigrations()
	if err != nil {
		return SchemaPlan{}, err
	}
	applied, err := readAppliedMigrations(ctx, queryer)
	if err != nil {
		return SchemaPlan{}, err
	}
	return PlanMigrations(available, applied)
}

func readAppliedMigrations(ctx context.Context, queryer migrationQueryer) ([]AppliedMigration, error) {
	var ledgerExists bool
	if err := queryer.QueryRow(ctx,
		`SELECT to_regclass('carlina.schema_migrations') IS NOT NULL`,
	).Scan(&ledgerExists); err != nil {
		return nil, fmt.Errorf("inspect migration ledger: %w", err)
	}
	if !ledgerExists {
		return nil, nil
	}

	rows, err := queryer.Query(ctx, `
		SELECT version, name, checksum, applied_at, execution_ms
		FROM carlina.schema_migrations
		ORDER BY version
	`)
	if err != nil {
		return nil, fmt.Errorf("read migration ledger: %w", err)
	}
	defer rows.Close()

	applied := make([]AppliedMigration, 0)
	for rows.Next() {
		var record AppliedMigration
		if err := rows.Scan(&record.Version, &record.Name, &record.Checksum, &record.AppliedAt, &record.ExecutionMS); err != nil {
			return nil, fmt.Errorf("scan migration ledger: %w", err)
		}
		applied = append(applied, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate migration ledger: %w", err)
	}
	return applied, nil
}

// ApplyMigrations takes the process-wide database migration lock, validates
// extension capabilities and checksums, then applies each pending migration in
// its own transaction.
func ApplyMigrations(ctx context.Context, pool *pgxpool.Pool) (MigrationRun, error) {
	if err := requireCoreCapabilities(ctx, pool); err != nil {
		return MigrationRun{}, err
	}

	connection, err := pool.Acquire(ctx)
	if err != nil {
		return MigrationRun{}, fmt.Errorf("acquire migration connection: %w", err)
	}
	defer connection.Release()

	if _, err := connection.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrationAdvisoryLock); err != nil {
		return MigrationRun{}, fmt.Errorf("take migration lock: %w", err)
	}
	defer func() {
		unlockContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = connection.Exec(unlockContext, `SELECT pg_advisory_unlock($1)`, migrationAdvisoryLock)
	}()

	if err := ensureMigrationLedger(ctx, connection); err != nil {
		return MigrationRun{}, err
	}
	available, err := LoadMigrations()
	if err != nil {
		return MigrationRun{}, err
	}
	applied, err := readAppliedMigrations(ctx, connection)
	if err != nil {
		return MigrationRun{}, err
	}
	plan, err := PlanMigrations(available, applied)
	if err != nil {
		return MigrationRun{}, err
	}

	run := MigrationRun{
		Status:         "ok",
		CurrentVersion: plan.CurrentVersion,
		LatestVersion:  plan.LatestVersion,
		Applied:        make([]AppliedMigration, 0, len(plan.Pending)),
	}
	for _, migration := range plan.Pending {
		record, err := applyMigration(ctx, connection, migration)
		if err != nil {
			return MigrationRun{}, &migrationApplyError{version: migration.Version, err: err}
		}
		run.Applied = append(run.Applied, record)
		run.CurrentVersion = migration.Version
	}
	return run, nil
}

func ensureMigrationLedger(ctx context.Context, connection *pgxpool.Conn) error {
	transaction, err := connection.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin migration-ledger transaction: %w", err)
	}
	defer rollbackTransaction(transaction)

	if _, err := transaction.Exec(ctx, `CREATE SCHEMA IF NOT EXISTS carlina`); err != nil {
		return fmt.Errorf("create application schema: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS carlina.schema_migrations (
			version bigint PRIMARY KEY CHECK (version > 0),
			name text NOT NULL,
			checksum character(64) NOT NULL,
			applied_at timestamptz NOT NULL DEFAULT clock_timestamp(),
			execution_ms bigint NOT NULL CHECK (execution_ms >= 0)
		)
	`); err != nil {
		return fmt.Errorf("create migration ledger: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit migration ledger: %w", err)
	}
	return nil
}

func applyMigration(ctx context.Context, connection *pgxpool.Conn, migration Migration) (AppliedMigration, error) {
	transaction, err := connection.Begin(ctx)
	if err != nil {
		return AppliedMigration{}, fmt.Errorf("begin migration %06d: %w", migration.Version, err)
	}
	defer rollbackTransaction(transaction)

	started := time.Now()
	if _, err := transaction.Exec(ctx, migration.SQL, pgx.QueryExecModeSimpleProtocol); err != nil {
		return AppliedMigration{}, fmt.Errorf("apply migration %06d_%s: %w", migration.Version, migration.Name, err)
	}
	executionMS := time.Since(started).Milliseconds()
	var appliedAt time.Time
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.schema_migrations (version, name, checksum, execution_ms)
		VALUES ($1, $2, $3, $4)
		RETURNING applied_at
	`, migration.Version, migration.Name, migration.Checksum, executionMS).Scan(&appliedAt); err != nil {
		return AppliedMigration{}, fmt.Errorf("record migration %06d: %w", migration.Version, err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return AppliedMigration{}, fmt.Errorf("commit migration %06d: %w", migration.Version, err)
	}
	return AppliedMigration{
		Version:     migration.Version,
		Name:        migration.Name,
		Checksum:    migration.Checksum,
		AppliedAt:   appliedAt,
		ExecutionMS: executionMS,
	}, nil
}

func rollbackTransaction(transaction pgx.Tx) {
	rollbackContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = transaction.Rollback(rollbackContext)
}
