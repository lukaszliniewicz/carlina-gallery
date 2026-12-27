package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
)

const setupDatabaseForwardProbeVersion = 1

// setupDatabaseForwardProbeDTO is deliberately narrower than the ordinary
// setup check probe: it carries only a candidate-validated ledger version.
// It is an internal parent/child protocol, never a browser or public metrics
// surface.
type setupDatabaseForwardProbeDTO struct {
	Version       int    `json:"version"`
	Status        string `json:"status"`
	SchemaVersion uint32 `json:"schema_version"`
}

func validSetupDatabaseForwardProbeDTO(dto setupDatabaseForwardProbeDTO) bool {
	return dto.Version == setupDatabaseForwardProbeVersion && dto.Status == "completed" && dto.SchemaVersion != 0
}

// runSetupDatabaseForwardProbe is candidate-bound by the inherited fixed
// executable descriptor.  It intentionally accepts no arguments, opens no
// caller-supplied path, and emits no database/server error detail.
func runSetupDatabaseForwardProbe(args []string, stdout io.Writer, _ io.Writer) error {
	if len(args) != 0 || stdout == nil || !runningAsSetupDatabaseServiceIdentity() {
		return errSetupDatabaseInitializeUnavailable
	}
	document, ok := loadSetupDatabaseInitializeAuthority()
	if !ok || !validSetupDatabaseInitializeDocument(document) || !loadSetupDatabaseInitializeCandidate() {
		return errSetupDatabaseInitializeUnavailable
	}
	policy, ok := loadSetupDatabaseInitializeSchemaPolicy()
	if !ok || !policy.Valid() || !policy.ForwardAware {
		return errSetupDatabaseInitializeUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), setupDatabaseInitializeTimeout)
	defer cancel()
	pool, err := database.Open(ctx, setupDatabaseDSN, database.PoolSettings{MaxConnections: 1, MinConnections: 0, ConnectTimeout: 5 * time.Second})
	if err != nil || pool == nil {
		return errSetupDatabaseInitializeUnavailable
	}
	defer pool.Close()
	schema, err := database.InspectSchema(ctx, pool)
	if err != nil || schema.CurrentVersion < 1 || schema.CurrentVersion > schema.LatestVersion ||
		!policy.AcceptsForwardResume(schema.CurrentVersion) || !policy.AcceptsCandidateTarget(schema.LatestVersion) {
		return errSetupDatabaseInitializeUnavailable
	}
	dto := setupDatabaseForwardProbeDTO{Version: setupDatabaseForwardProbeVersion, Status: "completed", SchemaVersion: uint32(schema.CurrentVersion)}
	if !validSetupDatabaseForwardProbeDTO(dto) || json.NewEncoder(stdout).Encode(dto) != nil {
		return errors.New("write setup database-forward-probe report")
	}
	return nil
}

func decodeSetupDatabaseForwardProbeDTO(data []byte) (uint32, bool) {
	if len(data) == 0 || len(data) > maxSetupDatabaseInitializeDTO {
		return 0, false
	}
	var dto setupDatabaseForwardProbeDTO
	if json.Unmarshal(data, &dto) != nil || !validSetupDatabaseForwardProbeDTO(dto) {
		return 0, false
	}
	canonical, err := json.Marshal(dto)
	if err != nil || string(data) != string(append(canonical, '\n')) {
		return 0, false
	}
	return dto.SchemaVersion, true
}
