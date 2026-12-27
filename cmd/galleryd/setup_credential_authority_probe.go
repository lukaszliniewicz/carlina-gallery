package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
)

const (
	setupCredentialAuthorityProbeVersion = 1
	maxSetupCredentialAuthorityProbeDTO  = 4096
	setupCredentialAuthorityProbeTimeout = 30 * time.Second
)

var errSetupCredentialAuthorityProbeUnavailable = errors.New("setup credential authority probe is unavailable")

// setupCredentialAuthorityProbeDTO is the sole parent/child credential
// authority protocol. It carries no key, generation, count, job, path, or
// child-error information.
type setupCredentialAuthorityProbeDTO struct {
	Version int               `json:"version"`
	Status  setupcheck.Status `json:"status"`
}

type setupCredentialAuthorityProbeRunner interface {
	probe(context.Context, setup.InstallationDocument) setupcheck.Status
}

type setupCredentialAuthorityProbeService interface {
	Status(context.Context) (credentialkeys.Status, error)
}

type setupCredentialAuthorityProbeDependencies struct {
	openPool    func(context.Context) (*pgxpool.Pool, error)
	closePool   func(*pgxpool.Pool)
	loadKeyring func(setup.InstallationDocument) (*identity.CredentialKeyring, error)
	newJobs     func(*pgxpool.Pool) (*jobs.Repository, error)
	newService  func(*pgxpool.Pool, *jobs.Repository, *identity.CredentialKeyring) (setupCredentialAuthorityProbeService, error)
}

func newSetupCredentialAuthorityProbeDependencies() setupCredentialAuthorityProbeDependencies {
	return setupCredentialAuthorityProbeDependencies{
		openPool: func(ctx context.Context) (*pgxpool.Pool, error) {
			return database.Open(ctx, setupDatabaseDSN, database.PoolSettings{MaxConnections: 1, MinConnections: 0, ConnectTimeout: 5 * time.Second})
		},
		closePool: func(pool *pgxpool.Pool) { pool.Close() },
		loadKeyring: func(document setup.InstallationDocument) (*identity.CredentialKeyring, error) {
			return identity.LoadCredentialKeyring(document.ActiveKeyFile, document.ActiveKeyID, document.PreviousKeyManifestFile)
		},
		newJobs: func(pool *pgxpool.Pool) (*jobs.Repository, error) {
			return jobs.New(pool, jobs.Options{})
		},
		newService: func(pool *pgxpool.Pool, repository *jobs.Repository, keyring *identity.CredentialKeyring) (setupCredentialAuthorityProbeService, error) {
			return credentialkeys.NewService(pool, repository, keyring)
		},
	}
}

// runSetupCredentialAuthorityProbe is a hidden service-only observer. It
// receives installed authority through a fixed inherited descriptor on Linux;
// it does not accept configuration, key, or request arguments.
func runSetupCredentialAuthorityProbe(args []string, stdout io.Writer, stderr io.Writer) error {
	return runSetupCredentialAuthorityProbePlatform(args, stdout, stderr)
}

func runSetupCredentialAuthorityProbeWithDependencies(
	args []string,
	stdout io.Writer,
	isServiceIdentity func() bool,
	loadAuthority func() (setup.InstallationDocument, bool),
	inspect func(context.Context, setup.InstallationDocument) setupCredentialAuthorityProbeDTO,
) error {
	if len(args) != 0 {
		return errors.New("setup credential-authority-probe accepts no arguments")
	}
	if stdout == nil || isServiceIdentity == nil || loadAuthority == nil || inspect == nil || !isServiceIdentity() {
		return errSetupCredentialAuthorityProbeUnavailable
	}
	document, ok := loadAuthority()
	if !ok || !validSetupDatabaseInitializeDocument(document) {
		return errSetupCredentialAuthorityProbeUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), setupCredentialAuthorityProbeTimeout)
	defer cancel()
	dto := inspect(ctx, document)
	if !validSetupCredentialAuthorityProbeDTO(dto) {
		return errSetupCredentialAuthorityProbeUnavailable
	}
	if err := json.NewEncoder(stdout).Encode(dto); err != nil {
		return errors.New("write setup credential authority probe report")
	}
	return nil
}

func inspectSetupCredentialAuthority(ctx context.Context, document setup.InstallationDocument) setupCredentialAuthorityProbeDTO {
	return inspectSetupCredentialAuthorityWithDependencies(ctx, document, newSetupCredentialAuthorityProbeDependencies())
}

func inspectSetupCredentialAuthorityWithDependencies(
	ctx context.Context,
	document setup.InstallationDocument,
	dependencies setupCredentialAuthorityProbeDependencies,
) setupCredentialAuthorityProbeDTO {
	blocked := blockedSetupCredentialAuthorityProbeDTO()
	if ctx == nil || ctx.Err() != nil || !validSetupDatabaseInitializeDocument(document) || dependencies.openPool == nil || dependencies.closePool == nil ||
		dependencies.loadKeyring == nil || dependencies.newJobs == nil || dependencies.newService == nil {
		return blocked
	}
	pool, err := dependencies.openPool(ctx)
	if err != nil || pool == nil {
		return blocked
	}
	defer dependencies.closePool(pool)
	keyring, err := dependencies.loadKeyring(document)
	if err != nil || keyring == nil || keyring.ActiveKeyID() != document.ActiveKeyID || !keyring.ContainsKey(document.ActiveKeyID) {
		return blocked
	}
	repository, err := dependencies.newJobs(pool)
	if err != nil || repository == nil {
		return blocked
	}
	authority, err := dependencies.newService(pool, repository, keyring)
	if err != nil || authority == nil {
		return blocked
	}
	status, err := authority.Status(ctx)
	if err != nil {
		return blocked
	}
	if credentialAuthorityReady(status) {
		return setupCredentialAuthorityProbeDTO{Version: setupCredentialAuthorityProbeVersion, Status: setupcheck.StatusPass}
	}
	return setupCredentialAuthorityProbeDTO{Version: setupCredentialAuthorityProbeVersion, Status: setupcheck.StatusFail}
}

func credentialAuthorityReady(status credentialkeys.Status) bool {
	return status.Initialized && status.ConfiguredAuthorityMatches && status.AttestationReady &&
		status.MissingReferencedKeyCount == 0 && status.RetiredPreviousKeyCount == 0
}

func blockedSetupCredentialAuthorityProbeDTO() setupCredentialAuthorityProbeDTO {
	return setupCredentialAuthorityProbeDTO{Version: setupCredentialAuthorityProbeVersion, Status: setupcheck.StatusBlocked}
}

func validSetupCredentialAuthorityProbeDTO(dto setupCredentialAuthorityProbeDTO) bool {
	return dto.Version == setupCredentialAuthorityProbeVersion && validSetupCredentialAuthorityProbeStatus(dto.Status)
}

func decodeSetupCredentialAuthorityProbeDTO(data []byte) (setupcheck.Status, bool) {
	if len(data) == 0 || len(data) > maxSetupCredentialAuthorityProbeDTO || bytes.IndexByte(data, 0) >= 0 {
		return setupcheck.StatusBlocked, false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return setupcheck.StatusBlocked, false
	}
	fields := make(map[string]json.RawMessage, 2)
	for decoder.More() {
		keyToken, tokenErr := decoder.Token()
		key, keyOK := keyToken.(string)
		if tokenErr != nil || !keyOK || key == "" {
			return setupcheck.StatusBlocked, false
		}
		if _, duplicate := fields[key]; duplicate {
			return setupcheck.StatusBlocked, false
		}
		var value json.RawMessage
		if decodeErr := decoder.Decode(&value); decodeErr != nil || len(value) == 0 {
			return setupcheck.StatusBlocked, false
		}
		fields[key] = value
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') || len(fields) != 2 {
		return setupcheck.StatusBlocked, false
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return setupcheck.StatusBlocked, false
	}
	var dto setupCredentialAuthorityProbeDTO
	if json.Unmarshal(fields["version"], &dto.Version) != nil || json.Unmarshal(fields["status"], &dto.Status) != nil || !validSetupCredentialAuthorityProbeDTO(dto) {
		return setupcheck.StatusBlocked, false
	}
	return dto.Status, true
}

func validSetupCredentialAuthorityProbeStatus(status setupcheck.Status) bool {
	return status == setupcheck.StatusPass || status == setupcheck.StatusFail || status == setupcheck.StatusBlocked
}
