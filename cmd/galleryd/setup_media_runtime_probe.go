package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
)

const (
	setupMediaRuntimeProbeVersion                          = 1
	maxSetupMediaRuntimeProbeDTO                           = 4096
	setupMediaRuntimeProbeTimeout                          = 30 * time.Second
	setupMediaRuntimeProbeStatusActive   setupcheck.Status = "active"
	setupMediaRuntimeProbeStatusInactive setupcheck.Status = "inactive"
	setupMediaRuntimeProbeStatusBlocked  setupcheck.Status = "blocked"
)

var errSetupMediaRuntimeProbeUnavailable = errors.New("setup media-runtime-probe is unavailable")

// Keep the bounded entrypoint/factory available to the parent command wiring
// even while this slice deliberately does not edit setup.go.
var (
	_ setupMediaRuntimeProbeRunner = nil
	_                              = runSetupMediaRuntimeProbe
	_                              = newSetupMediaRuntimeProbeRunner
)

// setupMediaRuntimeProbeDTO is the sole parent/child media-runtime protocol.
// It carries only a closed lifecycle state; profile, generation, digest,
// limits, database details, and errors never cross this boundary.
type setupMediaRuntimeProbeDTO struct {
	Version int               `json:"version"`
	Status  setupcheck.Status `json:"status"`
}

type setupMediaRuntimeProbeRunner interface {
	probe(context.Context, setup.InstallationDocument) setupcheck.MediaRuntimeAuthorityState
}

type setupMediaRuntimeProbeRepository interface {
	ResolveActive(context.Context) (mediaruntime.Snapshot, error)
}

type setupMediaRuntimeProbeDependencies struct {
	openPool      func(context.Context) (*pgxpool.Pool, error)
	closePool     func(*pgxpool.Pool)
	newRepository func(*pgxpool.Pool) (setupMediaRuntimeProbeRepository, error)
}

func newSetupMediaRuntimeProbeDependencies() setupMediaRuntimeProbeDependencies {
	return setupMediaRuntimeProbeDependencies{
		openPool: func(ctx context.Context) (*pgxpool.Pool, error) {
			return database.Open(ctx, setupDatabaseDSN, database.PoolSettings{MaxConnections: 1, MinConnections: 0, ConnectTimeout: 5 * time.Second})
		},
		closePool: func(pool *pgxpool.Pool) {
			pool.Close()
		},
		newRepository: func(pool *pgxpool.Pool) (setupMediaRuntimeProbeRepository, error) {
			return mediaruntime.NewRepository(pool)
		},
	}
}

// runSetupMediaRuntimeProbe is a hidden service-only observer. The Linux
// platform adapter receives the sealed installation authority through the
// protected inherited descriptor; this function accepts no caller data.
func runSetupMediaRuntimeProbe(args []string, stdout io.Writer, stderr io.Writer) error {
	return runSetupMediaRuntimeProbePlatform(args, stdout, stderr)
}

func runSetupMediaRuntimeProbeWithDependencies(
	args []string,
	stdout io.Writer,
	isServiceIdentity func() bool,
	loadAuthority func() (setup.InstallationDocument, bool),
	inspect func(context.Context, setup.InstallationDocument) setupMediaRuntimeProbeDTO,
) error {
	if len(args) != 0 {
		return errors.New("setup media-runtime-probe accepts no arguments")
	}
	if stdout == nil || isServiceIdentity == nil || loadAuthority == nil || inspect == nil || !isServiceIdentity() {
		return errSetupMediaRuntimeProbeUnavailable
	}
	document, ok := loadAuthority()
	if !ok || !validSetupDatabaseInitializeDocument(document) {
		return errSetupMediaRuntimeProbeUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), setupMediaRuntimeProbeTimeout)
	defer cancel()
	dto := inspect(ctx, document)
	if !validSetupMediaRuntimeProbeDTO(dto) {
		return errSetupMediaRuntimeProbeUnavailable
	}
	if err := json.NewEncoder(stdout).Encode(dto); err != nil {
		return errors.New("write setup media-runtime-probe report")
	}
	return nil
}

func inspectSetupMediaRuntime(ctx context.Context, document setup.InstallationDocument) setupMediaRuntimeProbeDTO {
	return inspectSetupMediaRuntimeWithDependencies(ctx, document, newSetupMediaRuntimeProbeDependencies())
}

func inspectSetupMediaRuntimeWithDependencies(
	ctx context.Context,
	document setup.InstallationDocument,
	dependencies setupMediaRuntimeProbeDependencies,
) setupMediaRuntimeProbeDTO {
	blocked := blockedSetupMediaRuntimeProbeDTO()
	if ctx == nil || ctx.Err() != nil || !validSetupDatabaseInitializeDocument(document) ||
		dependencies.openPool == nil || dependencies.closePool == nil || dependencies.newRepository == nil {
		return blocked
	}
	pool, err := dependencies.openPool(ctx)
	if err != nil || pool == nil {
		return blocked
	}
	defer dependencies.closePool(pool)
	repository, err := dependencies.newRepository(pool)
	if err != nil || repository == nil {
		return blocked
	}
	snapshot, err := repository.ResolveActive(ctx)
	if errors.Is(err, mediaruntime.ErrInactive) {
		return setupMediaRuntimeProbeDTO{Version: setupMediaRuntimeProbeVersion, Status: setupMediaRuntimeProbeStatusInactive}
	}
	if err != nil || !validSetupMediaRuntimeSnapshot(snapshot) {
		return blocked
	}
	return setupMediaRuntimeProbeDTO{Version: setupMediaRuntimeProbeVersion, Status: setupMediaRuntimeProbeStatusActive}
}

func validSetupMediaRuntimeSnapshot(snapshot mediaruntime.Snapshot) bool {
	if snapshot.ActivationGeneration < 1 || !validSetupMediaRuntimeUUID(snapshot.Profile.ProfileID) ||
		snapshot.Profile.ProfileVersion != mediaruntime.ProfileVersion || !validSetupMediaRuntimeDigest(snapshot.Profile.ProfileDigest) ||
		snapshot.ValidationID < 1 || snapshot.ValidationContract != mediaruntime.ValidationContract ||
		!validSetupMediaRuntimeDigest(snapshot.ArtifactDigest) ||
		!validSetupMediaRuntimeDigest(snapshot.CapabilityDigest) || snapshot.Profile.MediaStackIdentity == "" {
		return false
	}
	profileDigest, err := mediaruntime.ProfileDigest(mediaruntime.ProfileInput{
		MediaStackIdentity: snapshot.Profile.MediaStackIdentity,
		Limits:             snapshot.Profile.Limits,
	})
	if err != nil || profileDigest != snapshot.Profile.ProfileDigest {
		return false
	}
	capabilityDigest, err := mediaruntime.CapabilityDigest(snapshot.Profile.ProfileDigest, snapshot.Profile.MediaStackIdentity, snapshot.ArtifactDigest, snapshot.Facts)
	return err == nil && capabilityDigest == snapshot.CapabilityDigest
}

func validSetupMediaRuntimeUUID(value string) bool {
	if len(value) != 36 {
		return false
	}
	for index, character := range value {
		if index == 8 || index == 13 || index == 18 || index == 23 {
			if character != '-' {
				return false
			}
			continue
		}
		if !(character >= '0' && character <= '9' || character >= 'a' && character <= 'f') {
			return false
		}
	}
	return value[14] >= '1' && value[14] <= '8' && (value[19] == '8' || value[19] == '9' || value[19] == 'a' || value[19] == 'b')
}

func validSetupMediaRuntimeDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, character := range value {
		if !(character >= '0' && character <= '9' || character >= 'a' && character <= 'f') {
			return false
		}
	}
	return true
}

func blockedSetupMediaRuntimeProbeDTO() setupMediaRuntimeProbeDTO {
	return setupMediaRuntimeProbeDTO{Version: setupMediaRuntimeProbeVersion, Status: setupMediaRuntimeProbeStatusBlocked}
}

func validSetupMediaRuntimeProbeDTO(dto setupMediaRuntimeProbeDTO) bool {
	return dto.Version == setupMediaRuntimeProbeVersion && (dto.Status == setupMediaRuntimeProbeStatusActive || dto.Status == setupMediaRuntimeProbeStatusInactive || dto.Status == setupMediaRuntimeProbeStatusBlocked)
}

func decodeSetupMediaRuntimeProbeDTO(data []byte) (setupcheck.MediaRuntimeAuthorityState, bool) {
	if len(data) == 0 || len(data) > maxSetupMediaRuntimeProbeDTO || bytes.IndexByte(data, 0) >= 0 {
		return setupcheck.MediaRuntimeAuthorityBlocked, false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return setupcheck.MediaRuntimeAuthorityBlocked, false
	}
	fields := make(map[string]json.RawMessage, 2)
	for decoder.More() {
		keyToken, tokenErr := decoder.Token()
		key, keyOK := keyToken.(string)
		if tokenErr != nil || !keyOK || key == "" {
			return setupcheck.MediaRuntimeAuthorityBlocked, false
		}
		if _, duplicate := fields[key]; duplicate {
			return setupcheck.MediaRuntimeAuthorityBlocked, false
		}
		var value json.RawMessage
		if decodeErr := decoder.Decode(&value); decodeErr != nil || len(value) == 0 {
			return setupcheck.MediaRuntimeAuthorityBlocked, false
		}
		fields[key] = value
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') || len(fields) != 2 {
		return setupcheck.MediaRuntimeAuthorityBlocked, false
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return setupcheck.MediaRuntimeAuthorityBlocked, false
	}
	var dto setupMediaRuntimeProbeDTO
	if json.Unmarshal(fields["version"], &dto.Version) != nil || json.Unmarshal(fields["status"], &dto.Status) != nil || !validSetupMediaRuntimeProbeDTO(dto) {
		return setupcheck.MediaRuntimeAuthorityBlocked, false
	}
	return setupcheck.MediaRuntimeAuthorityState(dto.Status), true
}
