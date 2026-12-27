package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
)

const (
	setupDatabaseProbeVersion = 1
	maxSetupDatabaseProbeDTO  = 4096
	setupDatabaseDSN          = "host=/var/run/postgresql dbname=carlina_gallery user=nc-gallery sslmode=disable"
)

// setupDatabaseProbeDTO is the sole parent/child database protocol. It is
// intentionally smaller than either database report and admits only closed
// statuses, preventing a child error or server value from becoming CLI output.
type setupDatabaseProbeDTO struct {
	Version      int               `json:"version"`
	Topology     setupcheck.Status `json:"topology"`
	Capabilities setupcheck.Status `json:"capabilities"`
	Schema       setupcheck.Status `json:"schema"`
}

type setupDatabaseProbeRunner interface {
	probe(context.Context) setupcheck.DatabaseObservation
}

func blockedSetupDatabaseObservation() setupcheck.DatabaseObservation {
	return setupcheck.DatabaseObservation{Topology: setupcheck.StatusBlocked, Capabilities: setupcheck.StatusBlocked, Schema: setupcheck.StatusBlocked}
}

func runSetupDatabaseProbe(args []string, stdout io.Writer, _ io.Writer) error {
	if len(args) != 0 {
		return errors.New("setup database-probe accepts no arguments")
	}
	if !runningAsSetupDatabaseServiceIdentity() {
		return errors.New("setup database-probe is unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dto := inspectSetupDatabase(ctx)
	if err := json.NewEncoder(stdout).Encode(dto); err != nil {
		return errors.New("write setup database-probe report")
	}
	return nil
}

func inspectSetupDatabase(ctx context.Context) setupDatabaseProbeDTO {
	blocked := setupDatabaseProbeDTO{Version: setupDatabaseProbeVersion, Topology: setupcheck.StatusBlocked, Capabilities: setupcheck.StatusBlocked, Schema: setupcheck.StatusBlocked}
	pool, err := database.Open(ctx, setupDatabaseDSN, database.PoolSettings{MaxConnections: 1, MinConnections: 0, ConnectTimeout: 5 * time.Second})
	if err != nil {
		return blocked
	}
	defer pool.Close()
	topology := database.InspectSetupTopology(ctx, pool)
	doctor := database.Inspect(ctx, pool)
	return setupDatabaseProbeDTO{
		Version:      setupDatabaseProbeVersion,
		Topology:     projectSetupTopologyStatus(topology.Status),
		Capabilities: projectDatabaseCapabilities(doctor),
		Schema:       projectDatabaseSchema(doctor.Schema.Status),
	}
}

func projectSetupTopologyStatus(status database.SetupTopologyStatus) setupcheck.Status {
	switch status {
	case database.SetupTopologyStatusPass:
		return setupcheck.StatusPass
	case database.SetupTopologyStatusFail:
		return setupcheck.StatusFail
	default:
		return setupcheck.StatusBlocked
	}
}

func projectDatabaseCapabilities(report database.DoctorReport) setupcheck.Status {
	if report.Status != "ok" && report.Status != "error" {
		return setupcheck.StatusBlocked
	}
	if containsDatabaseConnectionFailure(report) {
		return setupcheck.StatusBlocked
	}
	if requiredDatabaseCapabilitiesPass(report) {
		return setupcheck.StatusPass
	}
	if report.Status == "error" {
		return setupcheck.StatusFail
	}
	return setupcheck.StatusBlocked
}

func containsDatabaseConnectionFailure(report database.DoctorReport) bool {
	for _, probe := range report.Probes {
		if probe.Name == "connection" && probe.Status == "error" {
			return true
		}
	}
	return false
}

func requiredDatabaseCapabilitiesPass(report database.DoctorReport) bool {
	return exactOKExtensions(report.Extensions) && exactOKProbes(report.Probes)
}

func exactOKExtensions(values []database.ExtensionReport) bool {
	required := map[string]bool{"vector": false, "postgis": false}
	if len(values) != len(required) {
		return false
	}
	for _, value := range values {
		if _, found := required[value.Name]; !found || required[value.Name] || value.Status != "ok" {
			return false
		}
		required[value.Name] = true
	}
	return required["vector"] && required["postgis"]
}

func exactOKProbes(values []database.CapabilityProbe) bool {
	required := map[string]bool{"postgresql_version": false, "vector_distance": false, "postgis_point": false}
	if len(values) != len(required) {
		return false
	}
	for _, value := range values {
		if _, found := required[value.Name]; !found || required[value.Name] || value.Status != "ok" {
			return false
		}
		required[value.Name] = true
	}
	return required["postgresql_version"] && required["vector_distance"] && required["postgis_point"]
}

func projectDatabaseSchema(status string) setupcheck.Status {
	switch status {
	case "ok":
		return setupcheck.StatusPass
	case "pending":
		return setupcheck.StatusFail
	default:
		return setupcheck.StatusBlocked
	}
}

func decodeSetupDatabaseProbeDTO(data []byte) (setupcheck.DatabaseObservation, bool) {
	if len(data) == 0 || len(data) > maxSetupDatabaseProbeDTO || bytes.IndexByte(data, 0) >= 0 {
		return setupcheck.DatabaseObservation{}, false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return setupcheck.DatabaseObservation{}, false
	}
	fields := make(map[string]json.RawMessage, 4)
	for decoder.More() {
		keyToken, tokenErr := decoder.Token()
		key, keyOK := keyToken.(string)
		if tokenErr != nil || !keyOK || key == "" {
			return setupcheck.DatabaseObservation{}, false
		}
		if _, duplicate := fields[key]; duplicate {
			return setupcheck.DatabaseObservation{}, false
		}
		var value json.RawMessage
		if decodeErr := decoder.Decode(&value); decodeErr != nil || len(value) == 0 {
			return setupcheck.DatabaseObservation{}, false
		}
		fields[key] = value
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') || len(fields) != 4 {
		return setupcheck.DatabaseObservation{}, false
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return setupcheck.DatabaseObservation{}, false
	}
	if _, ok := fields["version"]; !ok {
		return setupcheck.DatabaseObservation{}, false
	}
	if _, ok := fields["topology"]; !ok {
		return setupcheck.DatabaseObservation{}, false
	}
	if _, ok := fields["capabilities"]; !ok {
		return setupcheck.DatabaseObservation{}, false
	}
	if _, ok := fields["schema"]; !ok {
		return setupcheck.DatabaseObservation{}, false
	}
	var dto setupDatabaseProbeDTO
	if json.Unmarshal(fields["version"], &dto.Version) != nil || json.Unmarshal(fields["topology"], &dto.Topology) != nil ||
		json.Unmarshal(fields["capabilities"], &dto.Capabilities) != nil || json.Unmarshal(fields["schema"], &dto.Schema) != nil {
		return setupcheck.DatabaseObservation{}, false
	}
	if dto.Version != setupDatabaseProbeVersion || !validDatabaseProbeStatus(dto.Topology) || !validDatabaseProbeStatus(dto.Capabilities) || !validDatabaseProbeStatus(dto.Schema) {
		return setupcheck.DatabaseObservation{}, false
	}
	return setupcheck.DatabaseObservation{Topology: dto.Topology, Capabilities: dto.Capabilities, Schema: dto.Schema}, true
}

func validDatabaseProbeStatus(status setupcheck.Status) bool {
	return status == setupcheck.StatusPass || status == setupcheck.StatusFail || status == setupcheck.StatusBlocked
}
