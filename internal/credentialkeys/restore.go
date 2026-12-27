package credentialkeys

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialpurpose"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

const (
	maximumRestoreProofBytes          = 64 << 10
	maximumRestoreProofPlaintextBytes = 8 << 10
	maximumRestoreProofPathBytes      = 4096
)

var (
	// ErrActiveOnlyKeyring prevents a restore proof or retirement from being
	// accepted while a previous credential key remains configured.
	ErrActiveOnlyKeyring = errors.New("credential key restore operation requires an active-only keyring")
	// ErrRestoreProofInvalid deliberately covers missing, malformed, tampered,
	// wrong-key, and mismatched protected restore proofs.
	ErrRestoreProofInvalid = errors.New("credential key restore proof is invalid")
	// ErrRestoreProofWrite covers protected-proof creation failures without
	// exposing the host path or operating-system details.
	ErrRestoreProofWrite = errors.New("credential key restore proof cannot be written")
	// ErrRestoreVerificationFailed covers an incomplete, malformed, or
	// unauthenticated restored database state without identifying a row,
	// envelope, key, job, or database.
	ErrRestoreVerificationFailed = errors.New("credential key restore verification failed")
	// ErrRestoreRewrapInvalid means the required successful rewrap job cannot
	// be established from its strict durable payload and result.
	ErrRestoreRewrapInvalid = errors.New("credential key restore rewrap state is invalid")
	// ErrRestoreSourceRemaining means a prior-generation envelope remains.
	ErrRestoreSourceRemaining = errors.New("credential key restore still references a prior key")
	// ErrRestoreDatabaseMatchesLive prevents a proof generated against the live
	// database from authorizing retirement.
	ErrRestoreDatabaseMatchesLive = errors.New("credential key restore proof does not identify a restored database")
	// ErrRetirementRecorded rejects any existing retirement rather than treating
	// a second request as an idempotent success.
	ErrRetirementRecorded = errors.New("credential key retirement is already recorded")
)

// RestoreVerification is the intentionally redacted result of a successful
// restored-database proof. It contains only the authority generation and an
// aggregate number of authenticated retained envelopes.
type RestoreVerification struct {
	Generation            int64 `json:"generation"`
	VerifiedEnvelopeCount int64 `json:"verified_envelope_count"`
}

// RecoveryVerification is the redacted result of opening every retained
// envelope in an ordinary backup/restore snapshot with the configured
// active-plus-previous keyring. Unlike RestoreVerification, it is valid at
// generation one and can never authorize retirement.
type RecoveryVerification struct {
	Generation            int64 `json:"generation"`
	VerifiedEnvelopeCount int64 `json:"verified_envelope_count"`
}

// Retirement is the intentionally redacted result of recording one retired
// prior key. Replayed is always false: an existing retirement fails closed.
type Retirement struct {
	Generation int64     `json:"generation"`
	RetiredAt  time.Time `json:"retired_at"`
	Replayed   bool      `json:"replayed"`
}

type restoreProof struct {
	InstallationID         string
	Generation             int64
	ActiveKeyID            string
	SourceKeyID            string
	SuccessfulRewrapJobID  string
	RewrapResultDigest     string
	RewrapResultGeneration int64
	RestoredDatabaseName   string
	VerifiedEnvelopeCount  int64
}

type restoreOuterProof struct {
	Generation int64
	Nonce      []byte
	Ciphertext []byte
}

type successfulRestoreRewrap struct {
	jobID        string
	resultDigest string
	generation   int64
}

// VerifyRecovery verifies one restored database without writing a proof or
// requiring an active-only post-rotation keyring. Callers must separately bind
// database identity, schema/migration facts, and the authenticated backup
// manifest. This method has no retirement meaning.
func (service *Service) VerifyRecovery(ctx context.Context) (RecoveryVerification, error) {
	if service == nil || service.pool == nil || service.keyring == nil || service.keyring.ActiveKeyID() == "" ||
		!service.keyring.ContainsKey(service.keyring.ActiveKeyID()) {
		return RecoveryVerification{}, ErrUnavailable
	}
	transaction, err := service.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return RecoveryVerification{}, ErrUnavailable
	}
	committed := false
	defer func() {
		if !committed {
			rollback(transaction)
		}
	}()
	value, err := readAuthority(ctx, transaction, "")
	if err != nil || value.generation < 1 || value.activeKeyID != service.keyring.ActiveKeyID() ||
		!operatorUUIDPattern.MatchString(value.installationID) {
		return RecoveryVerification{}, ErrConfigurationMismatch
	}
	references, err := retainedReferences(ctx, transaction)
	if err != nil || missingReferenceCount(references, service.keyring) != 0 {
		return RecoveryVerification{}, ErrReferencedKeyUnavailable
	}
	retired, err := retiredPreviousKeyCount(ctx, transaction, service.keyring.PreviousKeyIDs())
	if err != nil || retired != 0 {
		return RecoveryVerification{}, ErrRetiredPreviousKey
	}
	verified, err := service.verifyAllRetainedEnvelopes(ctx, transaction)
	if err != nil {
		return RecoveryVerification{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return RecoveryVerification{}, ErrUnavailable
	}
	committed = true
	return RecoveryVerification{Generation: value.generation, VerifiedEnvelopeCount: verified}, nil
}

// VerifyRestoreToFile verifies the entire retained envelope set in one
// read-only repeatable-read snapshot, then writes a fresh active-key-sealed
// proof only after that snapshot is closed. The returned projection never
// includes the proof path, key identities, database name, job identity, or
// envelope data.
func (service *Service) VerifyRestoreToFile(ctx context.Context, proofPath string) (RestoreVerification, error) {
	if err := service.requireActiveOnly(); err != nil {
		return RestoreVerification{}, err
	}
	if !validRestoreProofPath(proofPath) {
		return RestoreVerification{}, ErrInvalidInput
	}

	claims, err := service.verifyRestoreSnapshot(ctx)
	if err != nil {
		return RestoreVerification{}, err
	}
	defer claims.Wipe()

	if err := service.writeRestoreProof(proofPath, claims); err != nil {
		return RestoreVerification{}, err
	}
	return RestoreVerification{
		Generation:            claims.Generation,
		VerifiedEnvelopeCount: claims.VerifiedEnvelopeCount,
	}, nil
}

// Retire records the current generation's prior source key as retired only
// after proving that a protected active-only restore proof matches the live
// authority and a fresh transaction still has no source-key envelopes.
func (service *Service) Retire(
	ctx context.Context, actorUserID string, expectedGeneration int64, proofPath, requestID string,
) (Retirement, error) {
	if err := service.requireActiveOnly(); err != nil {
		return Retirement{}, err
	}
	if !operatorUUIDPattern.MatchString(actorUserID) || expectedGeneration < 2 ||
		!validRequestID(requestID) || !validRestoreProofPath(proofPath) {
		return Retirement{}, ErrInvalidInput
	}

	// This preliminary read is deliberately unlocked. The protected file is
	// opened before the later transaction and no filesystem I/O occurs while
	// the installation row is locked.
	preliminary, err := service.readRestoreAuthority(ctx, service.pool, "")
	if err != nil {
		return Retirement{}, err
	}
	if preliminary.generation != expectedGeneration {
		return Retirement{}, ErrGenerationConflict
	}
	proofDocument, err := identity.ReadProtectedArtifact(proofPath, maximumRestoreProofBytes)
	if err != nil {
		return Retirement{}, ErrRestoreProofInvalid
	}
	proofDigest := sha256.Sum256(proofDocument)
	claims, err := service.openRestoreProof(preliminary, proofDocument)
	wipe(proofDocument)
	if err != nil {
		return Retirement{}, err
	}
	defer claims.Wipe()
	if !sameRestoreAuthority(claims, preliminary) {
		return Retirement{}, ErrRestoreProofInvalid
	}

	transaction, err := service.pool.Begin(ctx)
	if err != nil {
		return Retirement{}, ErrUnavailable
	}
	committed := false
	defer func() {
		if !committed {
			rollback(transaction)
		}
	}()

	// This must remain the first lock in retirement. All later reads that need
	// authority are made after it, and no file or external I/O is introduced.
	live, err := service.readRestoreAuthority(ctx, transaction, " FOR UPDATE")
	if err != nil {
		return Retirement{}, err
	}
	if live.generation != expectedGeneration {
		return Retirement{}, ErrGenerationConflict
	}
	if !sameRestoreAuthority(claims, live) {
		return Retirement{}, ErrRestoreProofInvalid
	}
	if err := requireAdminLocked(ctx, transaction, actorUserID); err != nil {
		return Retirement{}, err
	}
	var liveDatabase string
	if err := transaction.QueryRow(ctx, `SELECT current_database()`).Scan(&liveDatabase); err != nil ||
		!validDatabaseName(liveDatabase) {
		return Retirement{}, ErrUnavailable
	}
	if subtle.ConstantTimeCompare([]byte(claims.RestoredDatabaseName), []byte(liveDatabase)) == 1 {
		return Retirement{}, ErrRestoreDatabaseMatchesLive
	}

	sourceKeyID, err := priorGenerationSource(ctx, transaction, live)
	if err != nil {
		return Retirement{}, err
	}
	if sourceKeyID != claims.SourceKeyID {
		return Retirement{}, ErrRestoreProofInvalid
	}
	job, err := successfulRewrapForRestore(ctx, transaction, live, sourceKeyID)
	if err != nil {
		return Retirement{}, err
	}
	if job.jobID != claims.SuccessfulRewrapJobID || job.resultDigest != claims.RewrapResultDigest ||
		job.generation != claims.RewrapResultGeneration {
		return Retirement{}, ErrRestoreProofInvalid
	}
	remaining, err := countRewrapRemaining(ctx, transaction, sourceKeyID)
	if err != nil {
		return Retirement{}, ErrUnavailable
	}
	if remaining != 0 {
		return Retirement{}, ErrRestoreSourceRemaining
	}
	liveEnvelopeCount, err := countRetainedEnvelopeRows(ctx, transaction)
	if err != nil {
		return Retirement{}, ErrUnavailable
	}
	if liveEnvelopeCount != claims.VerifiedEnvelopeCount {
		return Retirement{}, ErrRestoreProofInvalid
	}
	if exists, err := retirementExists(ctx, transaction, sourceKeyID, live, job.jobID); err != nil {
		return Retirement{}, ErrUnavailable
	} else if exists {
		return Retirement{}, ErrRetirementRecorded
	}

	var retiredAt time.Time
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.credential_retired_keys (
			retired_key_id, installation_id, target_key_generation, successful_rewrap_job_id,
			restore_proof_digest, retired_by_user_id
		) VALUES ($1, $2::uuid, $3, $4::uuid, $5, $6::uuid)
		RETURNING retired_at`,
		sourceKeyID, live.installationID, live.generation, job.jobID,
		hex.EncodeToString(proofDigest[:]), actorUserID).Scan(&retiredAt); err != nil {
		return Retirement{}, ErrRetirementRecorded
	}
	if err := insertRetirementAudit(ctx, transaction, actorUserID, requestID, live.generation); err != nil {
		return Retirement{}, ErrUnavailable
	}
	if err := transaction.Commit(ctx); err != nil {
		return Retirement{}, ErrUnavailable
	}
	committed = true
	return Retirement{Generation: live.generation, RetiredAt: retiredAt, Replayed: false}, nil
}

func (service *Service) requireActiveOnly() error {
	if service == nil || service.keyring == nil || service.keyring.ActiveKeyID() == "" ||
		!service.keyring.ContainsKey(service.keyring.ActiveKeyID()) {
		return ErrUnavailable
	}
	if len(service.keyring.PreviousKeyIDs()) != 0 {
		return ErrActiveOnlyKeyring
	}
	if service.pool == nil {
		return ErrUnavailable
	}
	return nil
}

func validRestoreProofPath(proofPath string) bool {
	return proofPath != "" && len(proofPath) <= maximumRestoreProofPathBytes && utf8.ValidString(proofPath) &&
		strings.TrimSpace(proofPath) == proofPath && filepath.IsAbs(proofPath) && filepath.Clean(proofPath) == proofPath
}

func (service *Service) verifyRestoreSnapshot(ctx context.Context) (restoreProof, error) {
	transaction, err := service.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return restoreProof{}, ErrUnavailable
	}
	committed := false
	defer func() {
		if !committed {
			rollback(transaction)
		}
	}()

	value, err := service.readRestoreAuthority(ctx, transaction, "")
	if err != nil {
		return restoreProof{}, err
	}
	sourceKeyID, err := priorGenerationSource(ctx, transaction, value)
	if err != nil {
		return restoreProof{}, err
	}
	remaining, err := countRewrapRemaining(ctx, transaction, sourceKeyID)
	if err != nil {
		return restoreProof{}, ErrUnavailable
	}
	if remaining != 0 {
		return restoreProof{}, ErrRestoreSourceRemaining
	}
	job, err := successfulRewrapForRestore(ctx, transaction, value, sourceKeyID)
	if err != nil {
		return restoreProof{}, err
	}
	verified, err := service.verifyAllRetainedEnvelopes(ctx, transaction)
	if err != nil {
		return restoreProof{}, err
	}
	var restoredDatabase string
	if err := transaction.QueryRow(ctx, `SELECT current_database()`).Scan(&restoredDatabase); err != nil ||
		!validDatabaseName(restoredDatabase) {
		return restoreProof{}, ErrRestoreVerificationFailed
	}
	if err := transaction.Commit(ctx); err != nil {
		return restoreProof{}, ErrUnavailable
	}
	committed = true
	return restoreProof{
		InstallationID:         value.installationID,
		Generation:             value.generation,
		ActiveKeyID:            value.activeKeyID,
		SourceKeyID:            sourceKeyID,
		SuccessfulRewrapJobID:  job.jobID,
		RewrapResultDigest:     job.resultDigest,
		RewrapResultGeneration: job.generation,
		RestoredDatabaseName:   restoredDatabase,
		VerifiedEnvelopeCount:  verified,
	}, nil
}

func (service *Service) readRestoreAuthority(ctx context.Context, querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, lockClause string) (authority, error) {
	value, err := readAuthority(ctx, querier, lockClause)
	if err != nil {
		return authority{}, ErrUnavailable
	}
	if value.generation < 2 || !validRewrapKeyID(value.activeKeyID) ||
		value.activeKeyID != service.keyring.ActiveKeyID() || !service.keyring.ContainsKey(value.activeKeyID) ||
		!operatorUUIDPattern.MatchString(value.installationID) {
		return authority{}, ErrConfigurationMismatch
	}
	return value, nil
}

func priorGenerationSource(ctx context.Context, querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, value authority) (string, error) {
	if value.generation < 2 {
		return "", ErrRestoreVerificationFailed
	}
	var sourceKeyID string
	err := querier.QueryRow(ctx, `
		SELECT active_key_id
		FROM carlina.credential_key_attestations
		WHERE installation_id = $1::uuid AND key_generation = $2`,
		value.installationID, value.generation-1).Scan(&sourceKeyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrRestoreVerificationFailed
	}
	if err != nil || !validRewrapKeyID(sourceKeyID) || sourceKeyID == value.activeKeyID {
		return "", ErrRestoreVerificationFailed
	}
	return sourceKeyID, nil
}

func successfulRewrapForRestore(ctx context.Context, querier credentialQuerier, value authority, sourceKeyID string) (successfulRestoreRewrap, error) {
	rows, err := querier.Query(ctx, `
		SELECT job_id::text, payload::text, COALESCE(result::text, '')
		FROM carlina.jobs
		WHERE queue = $1 AND kind = $2 AND state = 'succeeded'
		ORDER BY job_id`, rewrapQueue, rewrapKind)
	if err != nil {
		return successfulRestoreRewrap{}, ErrUnavailable
	}
	defer rows.Close()
	var match successfulRestoreRewrap
	matchCount := 0
	for rows.Next() {
		var jobID string
		var payload, result []byte
		if err := rows.Scan(&jobID, &payload, &result); err != nil {
			wipe(payload)
			wipe(result)
			return successfulRestoreRewrap{}, ErrUnavailable
		}
		request, payloadErr := decodeRewrapPayload(payload)
		wipe(payload)
		if payloadErr != nil || request.SourceKeyID != sourceKeyID || request.TargetKeyID != value.activeKeyID ||
			request.TargetKeyGeneration != value.generation {
			wipe(result)
			continue
		}
		generation, canonicalResult, resultErr := decodeRestoreRewrapResult(result)
		wipe(result)
		if resultErr != nil || generation != value.generation || !operatorUUIDPattern.MatchString(jobID) {
			wipe(canonicalResult)
			return successfulRestoreRewrap{}, ErrRestoreRewrapInvalid
		}
		digest := sha256.Sum256(canonicalResult)
		wipe(canonicalResult)
		matchCount++
		if matchCount > 1 {
			return successfulRestoreRewrap{}, ErrRestoreRewrapInvalid
		}
		match = successfulRestoreRewrap{jobID: jobID, resultDigest: hex.EncodeToString(digest[:]), generation: generation}
	}
	if err := rows.Err(); err != nil {
		return successfulRestoreRewrap{}, ErrUnavailable
	}
	if matchCount != 1 {
		return successfulRestoreRewrap{}, ErrRestoreRewrapInvalid
	}
	return match, nil
}

func decodeRestoreRewrapResult(document []byte) (int64, []byte, error) {
	values, err := strictRestoreObject(document, 1024, "schema_version", "target_key_generation")
	if err != nil {
		return 0, nil, err
	}
	var schemaVersion, generation int64
	if !decodeRewrapInt(values["schema_version"], &schemaVersion) ||
		!decodeRewrapInt(values["target_key_generation"], &generation) || schemaVersion != 1 || generation < 2 {
		return 0, nil, ErrRestoreRewrapInvalid
	}
	canonical, err := rewrapCompletionResult(generation)
	if err != nil {
		wipe(canonical)
		return 0, nil, ErrRestoreRewrapInvalid
	}
	return generation, canonical, nil
}

func (service *Service) verifyAllRetainedEnvelopes(ctx context.Context, querier credentialQuerier) (int64, error) {
	var verified int64
	for _, verifyClass := range []func(context.Context, credentialQuerier) (int64, error){
		service.verifyRuntimeMaterials,
		service.verifyConnectorCredentials,
		service.verifyPendingFlows,
		service.verifyPendingOriginValidationAttempts,
		service.verifyPendingCleanups,
		service.verifyAttestations,
	} {
		count, err := verifyClass(ctx, querier)
		if err != nil {
			return 0, err
		}
		if count > math.MaxInt64-verified {
			return 0, ErrRestoreVerificationFailed
		}
		verified += count
	}
	return verified, nil
}

// countRetainedEnvelopeRows mirrors the five classes opened by restore
// verification. Under the planned stop, the live database and the selected
// restored snapshot must retain the same aggregate set before retirement.
// The aggregate is deliberately compared without projecting class or row
// identities into an error or operator response.
func countRetainedEnvelopeRows(ctx context.Context, querier credentialQuerier) (int64, error) {
	var count int64
	err := querier.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.runtime_secret_materials) +
			(SELECT count(*) FROM carlina.connector_credentials
				WHERE state IN ('active', 'superseded')) +
			(SELECT count(*) FROM carlina.nextcloud_login_flows
				WHERE state = 'pending') +
			(SELECT count(*) FROM carlina.nextcloud_origin_validation_attempts
				WHERE state = 'pending') +
			(SELECT count(*) FROM carlina.nextcloud_credential_cleanups
				WHERE state = 'pending') +
			(SELECT count(*) FROM carlina.credential_key_attestations)`).Scan(&count)
	if err != nil || count < 0 {
		return 0, ErrUnavailable
	}
	return count, nil
}

func (service *Service) verifyRuntimeMaterials(ctx context.Context, querier credentialQuerier) (int64, error) {
	rows, err := querier.Query(ctx, `
		SELECT secret_slot_id::text, material_version, key_id, nonce, ciphertext
		FROM carlina.runtime_secret_materials
		ORDER BY secret_slot_id, material_version`)
	if err != nil {
		return 0, ErrUnavailable
	}
	defer rows.Close()
	var count int64
	for rows.Next() {
		var slotID, keyID string
		var version int64
		var nonce, ciphertext []byte
		if err := rows.Scan(&slotID, &version, &keyID, &nonce, &ciphertext); err != nil {
			wipe(nonce)
			wipe(ciphertext)
			return 0, ErrRestoreVerificationFailed
		}
		purpose, purposeErr := credentialpurpose.RuntimeMaterial(slotID, version)
		if purposeErr != nil || !service.verifyRestoreEnvelope(purpose, keyID, nonce, ciphertext) {
			wipe(nonce)
			wipe(ciphertext)
			return 0, ErrRestoreVerificationFailed
		}
		wipe(nonce)
		wipe(ciphertext)
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, ErrUnavailable
	}
	return count, nil
}

func (service *Service) verifyConnectorCredentials(ctx context.Context, querier credentialQuerier) (int64, error) {
	rows, err := querier.Query(ctx, `
		SELECT connector_account_id::text, key_id, nonce, ciphertext
		FROM carlina.connector_credentials
		WHERE state IN ('active', 'superseded')
		ORDER BY credential_id`)
	if err != nil {
		return 0, ErrUnavailable
	}
	defer rows.Close()
	var count int64
	for rows.Next() {
		var connectorID, keyID string
		var nonce, ciphertext []byte
		if err := rows.Scan(&connectorID, &keyID, &nonce, &ciphertext); err != nil {
			wipe(nonce)
			wipe(ciphertext)
			return 0, ErrRestoreVerificationFailed
		}
		purpose, purposeErr := credentialpurpose.NextcloudConnector(connectorID)
		if purposeErr != nil || !service.verifyRestoreEnvelope(purpose, keyID, nonce, ciphertext) {
			wipe(nonce)
			wipe(ciphertext)
			return 0, ErrRestoreVerificationFailed
		}
		wipe(nonce)
		wipe(ciphertext)
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, ErrUnavailable
	}
	return count, nil
}

func (service *Service) verifyPendingFlows(ctx context.Context, querier credentialQuerier) (int64, error) {
	rows, err := querier.Query(ctx, `
		SELECT flow_id::text, key_id, nonce, poll_token_ciphertext
		FROM carlina.nextcloud_login_flows
		WHERE state = 'pending'
		ORDER BY flow_id`)
	if err != nil {
		return 0, ErrUnavailable
	}
	defer rows.Close()
	var count int64
	for rows.Next() {
		var flowID, keyID string
		var nonce, ciphertext []byte
		if err := rows.Scan(&flowID, &keyID, &nonce, &ciphertext); err != nil {
			wipe(nonce)
			wipe(ciphertext)
			return 0, ErrRestoreVerificationFailed
		}
		purpose, purposeErr := credentialpurpose.NextcloudFlow(flowID)
		if purposeErr != nil || !service.verifyRestoreEnvelope(purpose, keyID, nonce, ciphertext) {
			wipe(nonce)
			wipe(ciphertext)
			return 0, ErrRestoreVerificationFailed
		}
		wipe(nonce)
		wipe(ciphertext)
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, ErrUnavailable
	}
	return count, nil
}

func (service *Service) verifyPendingOriginValidationAttempts(ctx context.Context, querier credentialQuerier) (int64, error) {
	rows, err := querier.Query(ctx, `
		SELECT attempt_id::text, key_id, nonce, ciphertext
		FROM carlina.nextcloud_origin_validation_attempts
		WHERE state = 'pending'
		ORDER BY attempt_id`)
	if err != nil {
		return 0, ErrUnavailable
	}
	defer rows.Close()
	var count int64
	for rows.Next() {
		var attemptID, keyID string
		var nonce, ciphertext []byte
		if err := rows.Scan(&attemptID, &keyID, &nonce, &ciphertext); err != nil {
			wipe(nonce)
			wipe(ciphertext)
			return 0, ErrRestoreVerificationFailed
		}
		purpose, purposeErr := credentialpurpose.NextcloudOriginValidationFlow(attemptID)
		if purposeErr != nil || !service.verifyRestoreEnvelope(purpose, keyID, nonce, ciphertext) {
			wipe(nonce)
			wipe(ciphertext)
			return 0, ErrRestoreVerificationFailed
		}
		wipe(nonce)
		wipe(ciphertext)
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, ErrUnavailable
	}
	return count, nil
}

func (service *Service) verifyPendingCleanups(ctx context.Context, querier credentialQuerier) (int64, error) {
	rows, err := querier.Query(ctx, `
		SELECT cleanup_id::text, key_id, nonce, ciphertext
		FROM carlina.nextcloud_credential_cleanups
		WHERE state = 'pending'
		ORDER BY cleanup_id`)
	if err != nil {
		return 0, ErrUnavailable
	}
	defer rows.Close()
	var count int64
	for rows.Next() {
		var cleanupID, keyID string
		var nonce, ciphertext []byte
		if err := rows.Scan(&cleanupID, &keyID, &nonce, &ciphertext); err != nil {
			wipe(nonce)
			wipe(ciphertext)
			return 0, ErrRestoreVerificationFailed
		}
		purpose, purposeErr := credentialpurpose.NextcloudCleanup(cleanupID)
		if purposeErr != nil || !service.verifyRestoreEnvelope(purpose, keyID, nonce, ciphertext) {
			wipe(nonce)
			wipe(ciphertext)
			return 0, ErrRestoreVerificationFailed
		}
		wipe(nonce)
		wipe(ciphertext)
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, ErrUnavailable
	}
	return count, nil
}

func (service *Service) verifyAttestations(ctx context.Context, querier credentialQuerier) (int64, error) {
	rows, err := querier.Query(ctx, `
		SELECT installation_id::text, key_generation, active_key_id, key_id, nonce, ciphertext
		FROM carlina.credential_key_attestations
		ORDER BY installation_id, key_generation`)
	if err != nil {
		return 0, ErrUnavailable
	}
	defer rows.Close()
	var count int64
	for rows.Next() {
		var installationID, activeKeyID, keyID string
		var generation int64
		var nonce, ciphertext []byte
		if err := rows.Scan(&installationID, &generation, &activeKeyID, &keyID, &nonce, &ciphertext); err != nil {
			wipe(nonce)
			wipe(ciphertext)
			return 0, ErrRestoreVerificationFailed
		}
		purpose, expected, purposeErr := canonicalAttestation(authority{
			installationID: installationID,
			generation:     generation,
			activeKeyID:    activeKeyID,
		})
		if purposeErr != nil {
			wipe(nonce)
			wipe(ciphertext)
			return 0, ErrRestoreVerificationFailed
		}
		plaintext, openErr := service.keyring.Open(purpose, keyID, nonce, ciphertext)
		valid := openErr == nil && subtle.ConstantTimeCompare(plaintext, expected) == 1
		wipe(plaintext)
		wipe(expected)
		wipe(nonce)
		wipe(ciphertext)
		if !valid {
			return 0, ErrRestoreVerificationFailed
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, ErrUnavailable
	}
	return count, nil
}

func (service *Service) verifyRestoreEnvelope(purpose, keyID string, nonce, ciphertext []byte) bool {
	plaintext, err := service.keyring.Open(purpose, keyID, nonce, ciphertext)
	if err != nil {
		return false
	}
	wipe(plaintext)
	return true
}

func (service *Service) writeRestoreProof(proofPath string, claims restoreProof) error {
	purpose, plaintext, err := canonicalRestoreProof(claims)
	if err != nil {
		return ErrRestoreVerificationFailed
	}
	defer wipe(plaintext)
	envelope, err := service.keyring.Seal(purpose, plaintext)
	if err != nil || envelope.KeyID != service.keyring.ActiveKeyID() {
		envelope.Wipe()
		return ErrRestoreProofWrite
	}
	defer envelope.Wipe()
	document, err := canonicalRestoreOuterProof(restoreOuterProof{
		Generation: claims.Generation, Nonce: envelope.Nonce, Ciphertext: envelope.Ciphertext,
	})
	if err != nil {
		return ErrRestoreProofWrite
	}
	defer wipe(document)
	if err := identity.WriteProtectedArtifact(proofPath, document, maximumRestoreProofBytes); err != nil {
		return ErrRestoreProofWrite
	}
	return nil
}

func (service *Service) openRestoreProof(value authority, document []byte) (restoreProof, error) {
	outer, err := decodeRestoreOuterProof(document)
	if err != nil || outer.Generation != value.generation {
		outer.Wipe()
		return restoreProof{}, ErrRestoreProofInvalid
	}
	defer outer.Wipe()
	purpose, err := credentialpurpose.RestoreProof(value.installationID, value.generation, value.activeKeyID)
	if err != nil {
		return restoreProof{}, ErrRestoreProofInvalid
	}
	plaintext, err := service.keyring.Open(purpose, value.activeKeyID, outer.Nonce, outer.Ciphertext)
	if err != nil {
		return restoreProof{}, ErrRestoreProofInvalid
	}
	defer wipe(plaintext)
	claims, err := decodeRestoreProof(plaintext)
	if err != nil {
		return restoreProof{}, ErrRestoreProofInvalid
	}
	return claims, nil
}

func canonicalRestoreProof(value restoreProof) (string, []byte, error) {
	if !validRestoreProofClaims(value) {
		return "", nil, ErrRestoreProofInvalid
	}
	purpose, err := credentialpurpose.RestoreProof(value.InstallationID, value.Generation, value.ActiveKeyID)
	if err != nil {
		return "", nil, err
	}
	document, err := json.Marshal(struct {
		SchemaVersion          int64  `json:"schema_version"`
		InstallationID         string `json:"installation_id"`
		Generation             int64  `json:"generation"`
		ActiveKeyID            string `json:"active_key_id"`
		SourceKeyID            string `json:"source_key_id"`
		SuccessfulRewrapJobID  string `json:"successful_rewrap_job_id"`
		RewrapResultDigest     string `json:"rewrap_result_digest"`
		RewrapResultGeneration int64  `json:"rewrap_result_generation"`
		RestoredDatabaseName   string `json:"restored_database_name"`
		VerifiedEnvelopeCount  int64  `json:"verified_envelope_count"`
	}{
		SchemaVersion:          1,
		InstallationID:         value.InstallationID,
		Generation:             value.Generation,
		ActiveKeyID:            value.ActiveKeyID,
		SourceKeyID:            value.SourceKeyID,
		SuccessfulRewrapJobID:  value.SuccessfulRewrapJobID,
		RewrapResultDigest:     value.RewrapResultDigest,
		RewrapResultGeneration: value.RewrapResultGeneration,
		RestoredDatabaseName:   value.RestoredDatabaseName,
		VerifiedEnvelopeCount:  value.VerifiedEnvelopeCount,
	})
	if err != nil || len(document) > maximumRestoreProofPlaintextBytes {
		wipe(document)
		return "", nil, ErrRestoreProofInvalid
	}
	return purpose, document, nil
}

func decodeRestoreProof(document []byte) (restoreProof, error) {
	values, err := strictRestoreObject(document, maximumRestoreProofPlaintextBytes,
		"schema_version", "installation_id", "generation", "active_key_id", "source_key_id",
		"successful_rewrap_job_id", "rewrap_result_digest", "rewrap_result_generation",
		"restored_database_name", "verified_envelope_count")
	if err != nil {
		return restoreProof{}, err
	}
	var schemaVersion int64
	var value restoreProof
	if !decodeRewrapInt(values["schema_version"], &schemaVersion) ||
		!decodeRewrapString(values["installation_id"], &value.InstallationID) ||
		!decodeRewrapInt(values["generation"], &value.Generation) ||
		!decodeRewrapString(values["active_key_id"], &value.ActiveKeyID) ||
		!decodeRewrapString(values["source_key_id"], &value.SourceKeyID) ||
		!decodeRewrapString(values["successful_rewrap_job_id"], &value.SuccessfulRewrapJobID) ||
		!decodeRewrapString(values["rewrap_result_digest"], &value.RewrapResultDigest) ||
		!decodeRewrapInt(values["rewrap_result_generation"], &value.RewrapResultGeneration) ||
		!decodeRewrapString(values["restored_database_name"], &value.RestoredDatabaseName) ||
		!decodeRewrapInt(values["verified_envelope_count"], &value.VerifiedEnvelopeCount) ||
		schemaVersion != 1 || !validRestoreProofClaims(value) {
		return restoreProof{}, ErrRestoreProofInvalid
	}
	_, canonical, err := canonicalRestoreProof(value)
	if err != nil || !bytes.Equal(document, canonical) {
		wipe(canonical)
		return restoreProof{}, ErrRestoreProofInvalid
	}
	wipe(canonical)
	return value, nil
}

func canonicalRestoreOuterProof(value restoreOuterProof) ([]byte, error) {
	if value.Generation < 2 || len(value.Nonce) < 12 || len(value.Nonce) > 32 ||
		len(value.Ciphertext) < 17 || len(value.Ciphertext) > maximumRestoreProofPlaintextBytes+32 {
		return nil, ErrRestoreProofInvalid
	}
	document, err := json.Marshal(struct {
		SchemaVersion int64  `json:"schema_version"`
		Generation    int64  `json:"generation"`
		Nonce         []byte `json:"nonce"`
		Ciphertext    []byte `json:"ciphertext"`
	}{SchemaVersion: 1, Generation: value.Generation, Nonce: value.Nonce, Ciphertext: value.Ciphertext})
	if err != nil || len(document) > maximumRestoreProofBytes {
		wipe(document)
		return nil, ErrRestoreProofInvalid
	}
	return document, nil
}

func decodeRestoreOuterProof(document []byte) (restoreOuterProof, error) {
	values, err := strictRestoreObject(document, maximumRestoreProofBytes, "schema_version", "generation", "nonce", "ciphertext")
	if err != nil {
		return restoreOuterProof{}, err
	}
	var schemaVersion int64
	var value restoreOuterProof
	if !decodeRewrapInt(values["schema_version"], &schemaVersion) ||
		!decodeRewrapInt(values["generation"], &value.Generation) ||
		json.Unmarshal(values["nonce"], &value.Nonce) != nil ||
		json.Unmarshal(values["ciphertext"], &value.Ciphertext) != nil || schemaVersion != 1 {
		value.Wipe()
		return restoreOuterProof{}, ErrRestoreProofInvalid
	}
	canonical, err := canonicalRestoreOuterProof(value)
	if err != nil || !bytes.Equal(document, canonical) {
		value.Wipe()
		wipe(canonical)
		return restoreOuterProof{}, ErrRestoreProofInvalid
	}
	wipe(canonical)
	return value, nil
}

func strictRestoreObject(document []byte, maximum int, fields ...string) (map[string]json.RawMessage, error) {
	if len(document) < 2 || len(document) > maximum {
		return nil, ErrRestoreProofInvalid
	}
	allowed := make(map[string]struct{}, len(fields))
	for _, field := range fields {
		allowed[field] = struct{}{}
	}
	decoder := json.NewDecoder(bytes.NewReader(document))
	token, err := decoder.Token()
	if err != nil {
		return nil, ErrRestoreProofInvalid
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != '{' {
		return nil, ErrRestoreProofInvalid
	}
	values := make(map[string]json.RawMessage, len(fields))
	for decoder.More() {
		nameToken, err := decoder.Token()
		if err != nil {
			return nil, ErrRestoreProofInvalid
		}
		name, ok := nameToken.(string)
		if !ok {
			return nil, ErrRestoreProofInvalid
		}
		if _, allowed := allowed[name]; !allowed {
			return nil, ErrRestoreProofInvalid
		}
		if _, duplicate := values[name]; duplicate {
			return nil, ErrRestoreProofInvalid
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return nil, ErrRestoreProofInvalid
		}
		values[name] = raw
	}
	closing, err := decoder.Token()
	if err != nil {
		return nil, ErrRestoreProofInvalid
	}
	if delimiter, ok := closing.(json.Delim); !ok || delimiter != '}' {
		return nil, ErrRestoreProofInvalid
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, ErrRestoreProofInvalid
	}
	if len(values) != len(fields) {
		return nil, ErrRestoreProofInvalid
	}
	return values, nil
}

func validRestoreProofClaims(value restoreProof) bool {
	return operatorUUIDPattern.MatchString(value.InstallationID) && value.Generation >= 2 &&
		validRewrapKeyID(value.ActiveKeyID) && validRewrapKeyID(value.SourceKeyID) &&
		value.ActiveKeyID != value.SourceKeyID && operatorUUIDPattern.MatchString(value.SuccessfulRewrapJobID) &&
		len(value.RewrapResultDigest) == sha256.Size*2 && isLowerHex(value.RewrapResultDigest) &&
		value.RewrapResultGeneration == value.Generation && validDatabaseName(value.RestoredDatabaseName) &&
		value.VerifiedEnvelopeCount >= 0
}

func validDatabaseName(value string) bool {
	return value != "" && len(value) <= 63 && utf8.ValidString(value) && strings.TrimSpace(value) == value &&
		!strings.ContainsAny(value, "\x00\r\n\t")
}

func isLowerHex(value string) bool {
	for _, character := range value {
		if !(character >= '0' && character <= '9' || character >= 'a' && character <= 'f') {
			return false
		}
	}
	return true
}

func sameRestoreAuthority(claims restoreProof, value authority) bool {
	return claims.InstallationID == value.installationID && claims.Generation == value.generation &&
		claims.ActiveKeyID == value.activeKeyID
}

func (value *restoreProof) Wipe() {
	if value == nil {
		return
	}
	*value = restoreProof{}
}

func (value *restoreOuterProof) Wipe() {
	if value == nil {
		return
	}
	wipe(value.Nonce)
	wipe(value.Ciphertext)
	*value = restoreOuterProof{}
}

func retirementExists(ctx context.Context, querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, sourceKeyID string, value authority, jobID string) (bool, error) {
	var exists bool
	err := querier.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM carlina.credential_retired_keys
			WHERE retired_key_id = $1 OR (installation_id = $2::uuid AND target_key_generation = $3)
				OR successful_rewrap_job_id = $4::uuid
		)`, sourceKeyID, value.installationID, value.generation, jobID).Scan(&exists)
	return exists, err
}

func insertRetirementAudit(ctx context.Context, transaction pgx.Tx, actorUserID, requestID string, generation int64) error {
	details, err := json.Marshal(struct {
		Generation int64  `json:"generation"`
		Retirement string `json:"retirement"`
	}{Generation: generation, Retirement: "created"})
	if err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.audit_events (
			actor_user_id, event_type, subject_type, subject_id, outcome, request_id, details
		) VALUES ($1::uuid, 'credential.key_retired', 'credential_key_authority',
			'installation', 'success', $2, $3::jsonb)`, actorUserID, requestID, details); err != nil {
		return fmt.Errorf("record credential key retirement audit: %w", err)
	}
	return nil
}
