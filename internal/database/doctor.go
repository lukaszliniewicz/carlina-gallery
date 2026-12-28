package database

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// minimumPostgreSQLVersion is the oldest one that the tests run with.
const minimumPostgreSQLVersion = 180000

var requiredExtensions = []string{"vector", "postgis"}

// ServerReport identifies the exact PostgreSQL instance and session identity.
type ServerReport struct {
	Version    string `json:"version,omitempty"`
	VersionNum int    `json:"version_num,omitempty"`
	Database   string `json:"database,omitempty"`
	User       string `json:"user,omitempty"`
}

// ExtensionReport records one required installed extension.
type ExtensionReport struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

// CapabilityProbe records an actual SQL behavior check.
type CapabilityProbe struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

// SchemaReport compares the migration ledger with the embedded files.
type SchemaReport struct {
	Status         string  `json:"status"`
	CurrentVersion int64   `json:"current_version"`
	LatestVersion  int64   `json:"latest_version"`
	Pending        []int64 `json:"pending"`
	Message        string  `json:"message,omitempty"`
}

// DoctorReport is the database deep-check result.
type DoctorReport struct {
	Status     string            `json:"status"`
	CheckedAt  time.Time         `json:"checked_at"`
	Server     ServerReport      `json:"server"`
	Extensions []ExtensionReport `json:"extensions"`
	Probes     []CapabilityProbe `json:"probes"`
	Schema     SchemaReport      `json:"schema"`
}

// Healthy reports whether the server, extensions, behavior probes, and schema
// all match this binary.
func (report DoctorReport) Healthy() bool {
	return report.Status == "ok"
}

type coreInspection struct {
	server     ServerReport
	extensions []ExtensionReport
	probes     []CapabilityProbe
	healthy    bool
	problem    string
}

// Inspect performs the read-only database doctor checks.
func Inspect(ctx context.Context, pool *pgxpool.Pool) DoctorReport {
	report := DoctorReport{
		Status:     "error",
		CheckedAt:  time.Now().UTC(),
		Extensions: make([]ExtensionReport, 0, len(requiredExtensions)),
		Probes:     make([]CapabilityProbe, 0, 3),
		Schema:     SchemaReport{Status: "error", Pending: make([]int64, 0)},
	}
	core := inspectCore(ctx, pool)
	report.Server = core.server
	report.Extensions = core.extensions
	report.Probes = core.probes

	plan, err := InspectSchema(ctx, pool)
	if err != nil {
		report.Schema.Message = err.Error()
		return report
	}
	report.Schema.CurrentVersion = plan.CurrentVersion
	report.Schema.LatestVersion = plan.LatestVersion
	for _, migration := range plan.Pending {
		report.Schema.Pending = append(report.Schema.Pending, migration.Version)
	}
	if len(plan.Pending) == 0 {
		report.Schema.Status = "ok"
	} else {
		report.Schema.Status = "pending"
		report.Schema.Message = fmt.Sprintf("%d migration(s) pending", len(plan.Pending))
	}
	if core.healthy && report.Schema.Status == "ok" {
		report.Status = "ok"
	}
	return report
}

func inspectCore(ctx context.Context, pool *pgxpool.Pool) coreInspection {
	inspection := coreInspection{
		extensions: make([]ExtensionReport, 0, len(requiredExtensions)),
		probes:     make([]CapabilityProbe, 0, 3),
		healthy:    true,
	}
	if pool == nil {
		inspection.healthy = false
		inspection.problem = "database pool is not configured"
		inspection.probes = append(inspection.probes, CapabilityProbe{
			Name: "connection", Status: "error", Message: inspection.problem,
		})
		return inspection
	}

	err := pool.QueryRow(ctx, `
		SELECT current_setting('server_version'),
		       current_setting('server_version_num')::integer,
		       current_database(),
		       current_user
	`).Scan(
		&inspection.server.Version,
		&inspection.server.VersionNum,
		&inspection.server.Database,
		&inspection.server.User,
	)
	if err != nil {
		inspection.healthy = false
		inspection.problem = "query PostgreSQL identity"
		inspection.probes = append(inspection.probes, CapabilityProbe{
			Name: "connection", Status: "error", Message: fmt.Sprintf("query PostgreSQL identity: %v", err),
		})
		return inspection
	}
	if inspection.server.VersionNum < minimumPostgreSQLVersion {
		inspection.healthy = false
		inspection.problem = fmt.Sprintf("PostgreSQL %s is older than required major version 18", inspection.server.Version)
		inspection.probes = append(inspection.probes, CapabilityProbe{
			Name: "postgresql_version", Status: "error", Message: inspection.problem,
		})
	} else {
		inspection.probes = append(inspection.probes, CapabilityProbe{Name: "postgresql_version", Status: "ok"})
	}

	installed := make(map[string]bool, len(requiredExtensions))
	for _, name := range requiredExtensions {
		extension := ExtensionReport{Name: name, Status: "error"}
		err := pool.QueryRow(ctx, `SELECT extversion FROM pg_extension WHERE extname = $1`, name).Scan(&extension.Version)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			extension.Message = "required extension is not installed in this database"
			inspection.healthy = false
			if inspection.problem == "" {
				inspection.problem = fmt.Sprintf("required extension %s is not installed", name)
			}
		case err != nil:
			extension.Message = fmt.Sprintf("inspect extension: %v", err)
			inspection.healthy = false
			if inspection.problem == "" {
				inspection.problem = fmt.Sprintf("inspect extension %s", name)
			}
		default:
			extension.Status = "ok"
			installed[name] = true
		}
		inspection.extensions = append(inspection.extensions, extension)
	}

	if installed["vector"] {
		var distance float64
		err := pool.QueryRow(ctx, `SELECT '[1,2,3]'::vector <=> '[1,2,4]'::vector`).Scan(&distance)
		if err != nil || math.IsNaN(distance) || math.IsInf(distance, 0) || distance <= 0 {
			inspection.healthy = false
			message := fmt.Sprintf("vector distance probe returned %v", distance)
			if err != nil {
				message = fmt.Sprintf("vector distance probe: %v", err)
			}
			inspection.probes = append(inspection.probes, CapabilityProbe{Name: "vector_distance", Status: "error", Message: message})
			if inspection.problem == "" {
				inspection.problem = "pgvector distance probe failed"
			}
		} else {
			inspection.probes = append(inspection.probes, CapabilityProbe{Name: "vector_distance", Status: "ok"})
		}
	}

	if installed["postgis"] {
		var spatialReferenceID int
		var pointText string
		err := pool.QueryRow(ctx, `
			SELECT ST_SRID(ST_SetSRID(ST_MakePoint(19.0, 52.0), 4326)),
			       ST_AsText(ST_SetSRID(ST_MakePoint(19.0, 52.0), 4326))
		`).Scan(&spatialReferenceID, &pointText)
		if err != nil || spatialReferenceID != 4326 || pointText != "POINT(19 52)" {
			inspection.healthy = false
			message := fmt.Sprintf("PostGIS point probe returned SRID %d and %q", spatialReferenceID, pointText)
			if err != nil {
				message = fmt.Sprintf("PostGIS point probe: %v", err)
			}
			inspection.probes = append(inspection.probes, CapabilityProbe{Name: "postgis_point", Status: "error", Message: message})
			if inspection.problem == "" {
				inspection.problem = "PostGIS point probe failed"
			}
		} else {
			inspection.probes = append(inspection.probes, CapabilityProbe{Name: "postgis_point", Status: "ok"})
		}
	}
	return inspection
}

func requireCoreCapabilities(ctx context.Context, pool *pgxpool.Pool) error {
	inspection := inspectCore(ctx, pool)
	if inspection.healthy {
		return nil
	}
	if inspection.problem == "" {
		inspection.problem = "unknown capability failure"
	}
	return fmt.Errorf("database capability preflight failed: %s", inspection.problem)
}

// RequireCurrent rejects startup when the database is unhealthy, drifted, or
// has migrations pending for this binary.
func RequireCurrent(ctx context.Context, pool *pgxpool.Pool) error {
	if err := requireCoreCapabilities(ctx, pool); err != nil {
		return err
	}
	plan, err := InspectSchema(ctx, pool)
	if err != nil {
		return fmt.Errorf("database schema check failed: %w", err)
	}
	if len(plan.Pending) != 0 {
		return fmt.Errorf("database schema has %d pending migration(s); run galleryd migrate", len(plan.Pending))
	}
	return nil
}

// WriteDoctorText prints a compact database doctor report.
func WriteDoctorText(writer io.Writer, report DoctorReport) error {
	if _, err := fmt.Fprintf(writer, "Database doctor: %s\n", report.Status); err != nil {
		return err
	}
	if report.Server.Version != "" {
		if _, err := fmt.Fprintf(writer, "PostgreSQL: %s (%s as %s)\n", report.Server.Version, report.Server.Database, report.Server.User); err != nil {
			return err
		}
	}
	for _, extension := range report.Extensions {
		if extension.Status == "ok" {
			if _, err := fmt.Fprintf(writer, "%s: ok (%s)\n", extension.Name, extension.Version); err != nil {
				return err
			}
		} else if _, err := fmt.Fprintf(writer, "%s: %s (%s)\n", extension.Name, extension.Status, extension.Message); err != nil {
			return err
		}
	}
	for _, probe := range report.Probes {
		if probe.Status == "ok" {
			if _, err := fmt.Fprintf(writer, "%s: ok\n", probe.Name); err != nil {
				return err
			}
		} else if _, err := fmt.Fprintf(writer, "%s: %s (%s)\n", probe.Name, probe.Status, probe.Message); err != nil {
			return err
		}
	}
	if report.Schema.Status == "ok" {
		_, err := fmt.Fprintf(writer, "schema: ok (version %d)\n", report.Schema.CurrentVersion)
		return err
	}
	_, err := fmt.Fprintf(writer, "schema: %s (current %d, latest %d, %s)\n",
		report.Schema.Status, report.Schema.CurrentVersion, report.Schema.LatestVersion, report.Schema.Message)
	return err
}
