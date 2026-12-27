package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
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
	setupBootstrapIssueVersion    = 1
	maxSetupBootstrapIssueDTO     = 1024
	setupBootstrapIssueTimeout    = 2 * time.Minute
	setupBootstrapIssueProofBytes = 43
)

var (
	errSetupBootstrapIssueUnavailable = errors.New("setup bootstrap-issue is unavailable")
	setupBootstrapIssueProofPattern   = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
)

// setupBootstrapIssueDTO is deliberately smaller than identity's internal
// result. It never carries the bootstrap proof, path, request ID, user state,
// database data, or child diagnostics.
type setupBootstrapIssueDTO struct {
	Version int    `json:"version"`
	Status  string `json:"status"`
}

// setupBootstrapVerifyDTO is deliberately separate from issue output so a
// read-only verification child can never be decoded as an issuance success.
type setupBootstrapVerifyDTO struct {
	Version int    `json:"version"`
	Status  string `json:"status"`
}

type setupBootstrapIssueRunner interface {
	setupapply.BootstrapProofIssuer
	setupapply.BootstrapProofRotator
}

type setupBootstrapIssueRepository interface {
	IssueBootstrapProof(context.Context, string) (identity.IssuedBootstrapProof, error)
	RotateBootstrapProof(context.Context, string) (identity.IssuedBootstrapProof, error)
	VerifyBootstrapProof(context.Context, string) (identity.BootstrapProofVerification, error)
}

type setupBootstrapIssueDependencies struct {
	openPool          func(context.Context) (*pgxpool.Pool, error)
	closePool         func(*pgxpool.Pool)
	topology          func(context.Context, *pgxpool.Pool) database.SetupTopologyReport
	requireCurrent    func(context.Context, *pgxpool.Pool) error
	credentialReady   func(context.Context, *pgxpool.Pool, string) error
	newRepository     func(*pgxpool.Pool) (setupBootstrapIssueRepository, error)
	issue             func(context.Context, setupBootstrapIssueRepository, string) (identity.IssuedBootstrapProof, error)
	rotate            func(context.Context, setupBootstrapIssueRepository, string) (identity.IssuedBootstrapProof, error)
	verify            func(context.Context, setupBootstrapIssueRepository, string) (identity.BootstrapProofVerification, error)
	readProof         func(int) ([]byte, error)
	writeAndSyncProof func(int, []byte) error
}

func newSetupBootstrapIssueDependencies() setupBootstrapIssueDependencies {
	return setupBootstrapIssueDependencies{
		openPool: func(ctx context.Context) (*pgxpool.Pool, error) {
			return database.Open(ctx, setupDatabaseDSN, database.PoolSettings{MaxConnections: 1, MinConnections: 0, ConnectTimeout: 5 * time.Second})
		},
		closePool:       func(pool *pgxpool.Pool) { pool.Close() },
		topology:        database.InspectSetupTopology,
		requireCurrent:  database.RequireCurrent,
		credentialReady: requireSetupBootstrapIssueCredentialAuthority,
		newRepository:   newSetupBootstrapIssueRepository,
		issue: func(ctx context.Context, repository setupBootstrapIssueRepository, requestID string) (identity.IssuedBootstrapProof, error) {
			return repository.IssueBootstrapProof(ctx, requestID)
		},
		rotate: func(ctx context.Context, repository setupBootstrapIssueRepository, requestID string) (identity.IssuedBootstrapProof, error) {
			return repository.RotateBootstrapProof(ctx, requestID)
		},
		verify: func(ctx context.Context, repository setupBootstrapIssueRepository, proof string) (identity.BootstrapProofVerification, error) {
			return repository.VerifyBootstrapProof(ctx, proof)
		},
		readProof:         readSetupBootstrapVerifyProof,
		writeAndSyncProof: writeSetupBootstrapIssueProof,
	}
}

// runSetupBootstrapVerify is the fixed hidden service-only recovery check for
// an inherited proof descriptor. It is not a general bootstrap status API.
func runSetupBootstrapVerify(args []string, stdout io.Writer, stderr io.Writer) error {
	return runSetupBootstrapVerifyPlatform(args, stdout, stderr)
}

// runSetupBootstrapIssue is a hidden service-only command target. The Linux
// platform adapter loads only inherited protected descriptors; this base keeps
// the argument, identity, DTO, and database sequencing testable.
func runSetupBootstrapIssue(args []string, stdout io.Writer, stderr io.Writer) error {
	return runSetupBootstrapIssuePlatform(args, stdout, stderr)
}

// runSetupBootstrapRotate is a hidden service-only command target. It differs
// from initial issuance only in the repository action and its audit request
// domain; all authority and descriptor checks remain identical.
func runSetupBootstrapRotate(args []string, stdout io.Writer, stderr io.Writer) error {
	return runSetupBootstrapRotatePlatform(args, stdout, stderr)
}

func runSetupBootstrapIssueWithDependencies(
	args []string,
	stdout io.Writer,
	isServiceIdentity func() bool,
	loadAuthority func() (setup.InstallationDocument, bool),
	loadCandidate func() bool,
	loadProofSink func() (int, bool),
	issue func(context.Context, setup.InstallationDocument, int) (setupBootstrapIssueDTO, error),
) error {
	if len(args) != 0 {
		return errors.New("setup bootstrap-issue accepts no arguments")
	}
	if stdout == nil || isServiceIdentity == nil || loadAuthority == nil || loadCandidate == nil || loadProofSink == nil || issue == nil || !isServiceIdentity() {
		return errSetupBootstrapIssueUnavailable
	}
	document, ok := loadAuthority()
	if !ok || !validSetupDatabaseInitializeDocument(document) || !loadCandidate() {
		return errSetupBootstrapIssueUnavailable
	}
	proofSink, ok := loadProofSink()
	if !ok {
		return errSetupBootstrapIssueUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), setupBootstrapIssueTimeout)
	defer cancel()
	dto, err := issue(ctx, document, proofSink)
	if err != nil || !validSetupBootstrapIssueDTO(dto) {
		return errSetupBootstrapIssueUnavailable
	}
	if err := json.NewEncoder(stdout).Encode(dto); err != nil {
		return errors.New("write setup bootstrap-issue report")
	}
	return nil
}

func initializeSetupBootstrapIssueWithDependencies(
	ctx context.Context,
	document setup.InstallationDocument,
	proofSink int,
	dependencies setupBootstrapIssueDependencies,
) (setupBootstrapIssueDTO, error) {
	if ctx == nil || ctx.Err() != nil || proofSink < 0 || !validSetupDatabaseInitializeDocument(document) ||
		dependencies.openPool == nil || dependencies.closePool == nil || dependencies.topology == nil || dependencies.requireCurrent == nil ||
		dependencies.credentialReady == nil || dependencies.newRepository == nil || dependencies.issue == nil || dependencies.writeAndSyncProof == nil {
		return setupBootstrapIssueDTO{}, errSetupBootstrapIssueUnavailable
	}
	pool, err := dependencies.openPool(ctx)
	if err != nil || pool == nil {
		return setupBootstrapIssueDTO{}, errSetupBootstrapIssueUnavailable
	}
	defer dependencies.closePool(pool)
	if !dependencies.topology(ctx, pool).Healthy() || dependencies.requireCurrent(ctx, pool) != nil ||
		dependencies.credentialReady(ctx, pool, document.ActiveKeyID) != nil {
		return setupBootstrapIssueDTO{}, errSetupBootstrapIssueUnavailable
	}
	repository, err := dependencies.newRepository(pool)
	if err != nil || repository == nil {
		return setupBootstrapIssueDTO{}, errSetupBootstrapIssueUnavailable
	}
	requestID := setupBootstrapIssueRequestID(document)
	issued, err := dependencies.issue(ctx, repository, requestID)
	if errors.Is(err, identity.ErrAlreadyBootstrapped) {
		return setupBootstrapIssueDTO{Version: setupBootstrapIssueVersion, Status: string(setupapply.BootstrapProofIssueStatusClosed)}, nil
	}
	if errors.Is(err, identity.ErrBootstrapPending) {
		return setupBootstrapIssueDTO{Version: setupBootstrapIssueVersion, Status: string(setupapply.BootstrapProofIssueStatusPending)}, nil
	}
	if err != nil {
		return setupBootstrapIssueDTO{}, errSetupBootstrapIssueUnavailable
	}
	proof := []byte(issued.Proof)
	defer clearSetupBootstrapIssueBytes(proof)
	if !validSetupBootstrapIssueProof(proof) || dependencies.writeAndSyncProof(proofSink, proof) != nil {
		return setupBootstrapIssueDTO{}, errSetupBootstrapIssueUnavailable
	}
	return setupBootstrapIssueDTO{Version: setupBootstrapIssueVersion, Status: string(setupapply.BootstrapProofIssueStatusIssued)}, nil
}

func initializeSetupBootstrapRotateWithDependencies(
	ctx context.Context,
	document setup.InstallationDocument,
	proofSink int,
	dependencies setupBootstrapIssueDependencies,
) (setupBootstrapIssueDTO, error) {
	if ctx == nil || ctx.Err() != nil || proofSink < 0 || !validSetupDatabaseInitializeDocument(document) ||
		dependencies.openPool == nil || dependencies.closePool == nil || dependencies.topology == nil || dependencies.requireCurrent == nil ||
		dependencies.credentialReady == nil || dependencies.newRepository == nil || dependencies.rotate == nil || dependencies.writeAndSyncProof == nil {
		return setupBootstrapIssueDTO{}, errSetupBootstrapIssueUnavailable
	}
	pool, err := dependencies.openPool(ctx)
	if err != nil || pool == nil {
		return setupBootstrapIssueDTO{}, errSetupBootstrapIssueUnavailable
	}
	defer dependencies.closePool(pool)
	if !dependencies.topology(ctx, pool).Healthy() || dependencies.requireCurrent(ctx, pool) != nil ||
		dependencies.credentialReady(ctx, pool, document.ActiveKeyID) != nil {
		return setupBootstrapIssueDTO{}, errSetupBootstrapIssueUnavailable
	}
	repository, err := dependencies.newRepository(pool)
	if err != nil || repository == nil {
		return setupBootstrapIssueDTO{}, errSetupBootstrapIssueUnavailable
	}
	issued, err := dependencies.rotate(ctx, repository, setupBootstrapRotateRequestID(document))
	if errors.Is(err, identity.ErrAlreadyBootstrapped) {
		return setupBootstrapIssueDTO{Version: setupBootstrapIssueVersion, Status: string(setupapply.BootstrapProofIssueStatusClosed)}, nil
	}
	if errors.Is(err, identity.ErrBootstrapPending) {
		return setupBootstrapIssueDTO{Version: setupBootstrapIssueVersion, Status: string(setupapply.BootstrapProofIssueStatusPending)}, nil
	}
	if err != nil {
		return setupBootstrapIssueDTO{}, errSetupBootstrapIssueUnavailable
	}
	proof := []byte(issued.Proof)
	defer clearSetupBootstrapIssueBytes(proof)
	if !validSetupBootstrapIssueProof(proof) || dependencies.writeAndSyncProof(proofSink, proof) != nil {
		return setupBootstrapIssueDTO{}, errSetupBootstrapIssueUnavailable
	}
	return setupBootstrapIssueDTO{Version: setupBootstrapIssueVersion, Status: string(setupapply.BootstrapProofIssueStatusIssued)}, nil
}

func runSetupBootstrapVerifyWithDependencies(
	args []string,
	stdout io.Writer,
	isServiceIdentity func() bool,
	loadAuthority func() (setup.InstallationDocument, bool),
	loadCandidate func() bool,
	loadProof func() (int, bool),
	verify func(context.Context, setup.InstallationDocument, int) (setupBootstrapVerifyDTO, error),
) error {
	if len(args) != 0 {
		return errors.New("setup bootstrap-verify accepts no arguments")
	}
	if stdout == nil || isServiceIdentity == nil || loadAuthority == nil || loadCandidate == nil || loadProof == nil || verify == nil || !isServiceIdentity() {
		return errSetupBootstrapIssueUnavailable
	}
	document, ok := loadAuthority()
	if !ok || !validSetupDatabaseInitializeDocument(document) || !loadCandidate() {
		return errSetupBootstrapIssueUnavailable
	}
	proof, ok := loadProof()
	if !ok {
		return errSetupBootstrapIssueUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), setupBootstrapIssueTimeout)
	defer cancel()
	dto, err := verify(ctx, document, proof)
	if err != nil || !validSetupBootstrapVerifyDTO(dto) {
		return errSetupBootstrapIssueUnavailable
	}
	if err := json.NewEncoder(stdout).Encode(dto); err != nil {
		return errors.New("write setup bootstrap-verify report")
	}
	return nil
}

func initializeSetupBootstrapVerifyWithDependencies(
	ctx context.Context,
	document setup.InstallationDocument,
	proofFD int,
	dependencies setupBootstrapIssueDependencies,
) (setupBootstrapVerifyDTO, error) {
	if ctx == nil || ctx.Err() != nil || proofFD < 0 || !validSetupDatabaseInitializeDocument(document) ||
		dependencies.openPool == nil || dependencies.closePool == nil || dependencies.topology == nil || dependencies.requireCurrent == nil ||
		dependencies.credentialReady == nil || dependencies.newRepository == nil || dependencies.verify == nil || dependencies.readProof == nil {
		return setupBootstrapVerifyDTO{}, errSetupBootstrapIssueUnavailable
	}
	proof, err := dependencies.readProof(proofFD)
	if err != nil {
		return setupBootstrapVerifyDTO{}, errSetupBootstrapIssueUnavailable
	}
	defer clearSetupBootstrapIssueBytes(proof)
	pool, err := dependencies.openPool(ctx)
	if err != nil || pool == nil {
		return setupBootstrapVerifyDTO{}, errSetupBootstrapIssueUnavailable
	}
	defer dependencies.closePool(pool)
	if !dependencies.topology(ctx, pool).Healthy() || dependencies.requireCurrent(ctx, pool) != nil ||
		dependencies.credentialReady(ctx, pool, document.ActiveKeyID) != nil {
		return setupBootstrapVerifyDTO{}, errSetupBootstrapIssueUnavailable
	}
	repository, err := dependencies.newRepository(pool)
	if err != nil || repository == nil {
		return setupBootstrapVerifyDTO{}, errSetupBootstrapIssueUnavailable
	}
	verification, err := dependencies.verify(ctx, repository, string(proof))
	if err != nil {
		return setupBootstrapVerifyDTO{}, errSetupBootstrapIssueUnavailable
	}
	switch verification.State {
	case identity.BootstrapProofVerificationUsable:
		return setupBootstrapVerifyDTO{Version: setupBootstrapIssueVersion, Status: string(setupapply.BootstrapProofVerificationStatusUsable)}, nil
	case identity.BootstrapProofVerificationPending:
		return setupBootstrapVerifyDTO{Version: setupBootstrapIssueVersion, Status: string(setupapply.BootstrapProofVerificationStatusPending)}, nil
	case identity.BootstrapProofVerificationClosed:
		return setupBootstrapVerifyDTO{Version: setupBootstrapIssueVersion, Status: string(setupapply.BootstrapProofVerificationStatusClosed)}, nil
	default:
		return setupBootstrapVerifyDTO{}, errSetupBootstrapIssueUnavailable
	}
}

func requireSetupBootstrapIssueCredentialAuthority(ctx context.Context, pool *pgxpool.Pool, activeKeyID string) error {
	if ctx == nil || ctx.Err() != nil || pool == nil || !validSetupDatabaseInitializeKeyID(activeKeyID) {
		return errSetupBootstrapIssueUnavailable
	}
	keyring, err := identity.LoadCredentialKeyring(
		setupDatabaseInitializeActiveKeyFile,
		activeKeyID,
		setupDatabaseInitializePreviousKeyManifest,
	)
	if err != nil || keyring == nil || keyring.ActiveKeyID() != activeKeyID || !keyring.ContainsKey(activeKeyID) {
		return errSetupBootstrapIssueUnavailable
	}
	jobRepository, err := jobs.New(pool, jobs.Options{})
	if err != nil || jobRepository == nil {
		return errSetupBootstrapIssueUnavailable
	}
	authority, err := credentialkeys.NewService(pool, jobRepository, keyring)
	if err != nil || authority == nil {
		return errSetupBootstrapIssueUnavailable
	}
	status, err := authority.Status(ctx)
	if err != nil || !status.Initialized || !status.ConfiguredAuthorityMatches || !status.AttestationReady ||
		status.MissingReferencedKeyCount != 0 || status.RetiredPreviousKeyCount != 0 {
		return errSetupBootstrapIssueUnavailable
	}
	return nil
}

func newSetupBootstrapIssueRepository(pool *pgxpool.Pool) (setupBootstrapIssueRepository, error) {
	hasher, err := identity.NewArgon2idHasher(identity.DefaultArgon2Parameters())
	if err != nil {
		return nil, errSetupBootstrapIssueUnavailable
	}
	return identity.New(pool, hasher, identity.DefaultSessionPolicy())
}

func setupBootstrapIssueRequestID(document setup.InstallationDocument) string {
	// The audit request identity is deterministic and locally derived from the
	// sealed non-secret authority digest. It is never passed through args, env,
	// stdout, stderr, or the root-facing DTO.
	sum := sha256.Sum256([]byte("carlina-gallery.bootstrap-proof.issue.v1\x00" + document.Digest))
	return "bootstrap-proof-" + hex.EncodeToString(sum[:])
}

func setupBootstrapRotateRequestID(document setup.InstallationDocument) string {
	sum := sha256.Sum256([]byte("carlina-gallery.bootstrap-proof.rotate.v1\x00" + document.Digest))
	return "bootstrap-rotate-" + hex.EncodeToString(sum[:])
}

func validSetupBootstrapIssueProof(proof []byte) bool {
	return len(proof) == setupBootstrapIssueProofBytes && setupBootstrapIssueProofPattern.Match(proof)
}

func clearSetupBootstrapIssueBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

func validSetupBootstrapIssueDTO(dto setupBootstrapIssueDTO) bool {
	return dto.Version == setupBootstrapIssueVersion &&
		(dto.Status == string(setupapply.BootstrapProofIssueStatusIssued) || dto.Status == string(setupapply.BootstrapProofIssueStatusClosed) || dto.Status == string(setupapply.BootstrapProofIssueStatusPending))
}

func validSetupBootstrapVerifyDTO(dto setupBootstrapVerifyDTO) bool {
	return dto.Version == setupBootstrapIssueVersion &&
		(dto.Status == string(setupapply.BootstrapProofVerificationStatusUsable) || dto.Status == string(setupapply.BootstrapProofVerificationStatusPending) || dto.Status == string(setupapply.BootstrapProofVerificationStatusClosed))
}

func decodeSetupBootstrapIssueDTO(data []byte) (setupBootstrapIssueDTO, bool) {
	if len(data) == 0 || len(data) > maxSetupBootstrapIssueDTO || bytes.IndexByte(data, 0) >= 0 {
		return setupBootstrapIssueDTO{}, false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return setupBootstrapIssueDTO{}, false
	}
	fields := make(map[string]json.RawMessage, 2)
	for decoder.More() {
		keyToken, tokenErr := decoder.Token()
		key, keyOK := keyToken.(string)
		if tokenErr != nil || !keyOK || key == "" {
			return setupBootstrapIssueDTO{}, false
		}
		if _, duplicate := fields[key]; duplicate {
			return setupBootstrapIssueDTO{}, false
		}
		var value json.RawMessage
		if decodeErr := decoder.Decode(&value); decodeErr != nil || len(value) == 0 {
			return setupBootstrapIssueDTO{}, false
		}
		fields[key] = value
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') || len(fields) != 2 {
		return setupBootstrapIssueDTO{}, false
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return setupBootstrapIssueDTO{}, false
	}
	if _, ok := fields["version"]; !ok {
		return setupBootstrapIssueDTO{}, false
	}
	if _, ok := fields["status"]; !ok {
		return setupBootstrapIssueDTO{}, false
	}
	var dto setupBootstrapIssueDTO
	if json.Unmarshal(fields["version"], &dto.Version) != nil || json.Unmarshal(fields["status"], &dto.Status) != nil || !validSetupBootstrapIssueDTO(dto) {
		return setupBootstrapIssueDTO{}, false
	}
	return dto, true
}

func decodeSetupBootstrapVerifyDTO(data []byte) (setupBootstrapVerifyDTO, bool) {
	if len(data) == 0 || len(data) > maxSetupBootstrapIssueDTO || bytes.IndexByte(data, 0) >= 0 {
		return setupBootstrapVerifyDTO{}, false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return setupBootstrapVerifyDTO{}, false
	}
	fields := make(map[string]json.RawMessage, 2)
	for decoder.More() {
		keyToken, tokenErr := decoder.Token()
		key, keyOK := keyToken.(string)
		if tokenErr != nil || !keyOK || key == "" {
			return setupBootstrapVerifyDTO{}, false
		}
		if _, duplicate := fields[key]; duplicate {
			return setupBootstrapVerifyDTO{}, false
		}
		var value json.RawMessage
		if decodeErr := decoder.Decode(&value); decodeErr != nil || len(value) == 0 {
			return setupBootstrapVerifyDTO{}, false
		}
		fields[key] = value
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') || len(fields) != 2 {
		return setupBootstrapVerifyDTO{}, false
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return setupBootstrapVerifyDTO{}, false
	}
	if _, ok := fields["version"]; !ok {
		return setupBootstrapVerifyDTO{}, false
	}
	if _, ok := fields["status"]; !ok {
		return setupBootstrapVerifyDTO{}, false
	}
	var dto setupBootstrapVerifyDTO
	if json.Unmarshal(fields["version"], &dto.Version) != nil || json.Unmarshal(fields["status"], &dto.Status) != nil || !validSetupBootstrapVerifyDTO(dto) {
		return setupBootstrapVerifyDTO{}, false
	}
	return dto, true
}
