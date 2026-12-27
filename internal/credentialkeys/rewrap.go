package credentialkeys

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialpurpose"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

const (
	maxRewrapBatchSize    = 500
	maxRewrapPayloadBytes = 1024
	maxCredentialKeyIDLen = 100
)

var (
	credentialKeyIDPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)

	// ErrRewrapJobInvalid rejects a job that cannot safely identify one
	// credential rewrap operation. It deliberately does not disclose job or key
	// identities, including when the durable payload was malformed.
	ErrRewrapJobInvalid = errors.New("credential rewrap job is invalid")
	// ErrRewrapEnvelopeInvalid means a selected retained envelope did not
	// authenticate, could not be rewrapped, or did not verify under the active
	// key. It deliberately does not identify the affected row or key.
	ErrRewrapEnvelopeInvalid = errors.New("credential rewrap envelope is invalid")
	// ErrRewrapConflict means a selected envelope changed before its guarded
	// update. It intentionally carries no row, key, or envelope identity.
	ErrRewrapConflict = errors.New("credential rewrap could not be applied")
)

// RewrapBatchResult is the redacted outcome of one committed rewrap batch. It
// contains no durable job identity, credential key identity, row identity, or
// envelope data.
type RewrapBatchResult struct {
	Processed int   `json:"processed"`
	Remaining int64 `json:"remaining"`
	Completed bool  `json:"completed"`
}

type rewrapRequest struct {
	SourceKeyID         string
	TargetKeyID         string
	TargetKeyGeneration int64
}

// ProcessRewrap processes at most batchSize retained envelopes for one
// already-claimed credential.rewrap job. It keeps every domain update and the
// lease fence in one short transaction, so a lost lease or cancellation rolls
// back the batch and a crash safely resumes from source-key scans.
func (service *Service) ProcessRewrap(ctx context.Context, job jobs.Job, batchSize int) (RewrapBatchResult, error) {
	if service == nil || service.pool == nil || service.jobs == nil || service.keyring == nil || service.keyring.ActiveKeyID() == "" {
		return RewrapBatchResult{}, ErrUnavailable
	}
	if batchSize < 1 || batchSize > maxRewrapBatchSize {
		return RewrapBatchResult{}, ErrInvalidInput
	}
	request, err := decodeRewrapJob(job)
	if err != nil {
		return RewrapBatchResult{}, err
	}
	if job.CancelRequestedAt != nil {
		return RewrapBatchResult{}, jobs.ErrCancellationRequested
	}

	transaction, err := service.pool.Begin(ctx)
	if err != nil {
		return RewrapBatchResult{}, fmt.Errorf("begin credential rewrap batch: %w", err)
	}
	defer rollback(transaction)

	// This is deliberately the first lock acquired by every rewrap batch. A
	// shared lock fences authority changes while remaining compatible with the
	// envelope triggers' own shared authority checks.
	authority, err := readAuthority(ctx, transaction, " FOR SHARE")
	if err != nil {
		return RewrapBatchResult{}, err
	}
	if err := service.validateRewrapAuthority(authority, request); err != nil {
		return RewrapBatchResult{}, err
	}

	records, class, err := selectFirstRewrapClass(ctx, transaction, request.SourceKeyID, batchSize)
	if err != nil {
		return RewrapBatchResult{}, err
	}
	defer records.Wipe()
	if class == rewrapClassNone {
		result, err := rewrapCompletionResult(request.TargetKeyGeneration)
		if err != nil {
			return RewrapBatchResult{}, ErrUnavailable
		}
		if _, err := service.jobs.CompleteTx(ctx, transaction, job.CurrentLease(), jobs.Completion{Result: result}); err != nil {
			return RewrapBatchResult{}, err
		}
		if err := transaction.Commit(ctx); err != nil {
			return RewrapBatchResult{}, fmt.Errorf("commit credential rewrap completion: %w", err)
		}
		return RewrapBatchResult{Completed: true}, nil
	}

	for index := range records {
		if err := service.rewrapRecord(ctx, transaction, request, &records[index]); err != nil {
			return RewrapBatchResult{}, err
		}
	}
	remaining, err := countRewrapRemaining(ctx, transaction, request.SourceKeyID)
	if err != nil {
		return RewrapBatchResult{}, err
	}
	progress, err := rewrapBatchProgress(len(records), remaining, class)
	if err != nil {
		return RewrapBatchResult{}, ErrUnavailable
	}
	// Fence the durable lease last, after all domain work and progress have
	// been prepared. A failed fence therefore rolls back every envelope update.
	heartbeat, err := service.jobs.HeartbeatTx(ctx, transaction, job.CurrentLease(), progress)
	if err != nil {
		return RewrapBatchResult{}, err
	}
	if heartbeat.CancelRequestedAt != nil {
		return RewrapBatchResult{}, jobs.ErrCancellationRequested
	}
	if err := transaction.Commit(ctx); err != nil {
		return RewrapBatchResult{}, fmt.Errorf("commit credential rewrap batch: %w", err)
	}
	return RewrapBatchResult{Processed: len(records), Remaining: remaining}, nil
}

func (service *Service) validateRewrapAuthority(authority authority, request rewrapRequest) error {
	if authority.generation != request.TargetKeyGeneration {
		return ErrGenerationConflict
	}
	if authority.activeKeyID != request.TargetKeyID || service.keyring.ActiveKeyID() != request.TargetKeyID ||
		!service.keyring.ContainsKey(request.TargetKeyID) {
		return ErrConfigurationMismatch
	}
	if !service.keyring.ContainsKey(request.SourceKeyID) || !configuredPreviousContains(service.keyring, request.SourceKeyID) {
		return ErrSourceKeyUnavailable
	}
	return nil
}

func decodeRewrapJob(job jobs.Job) (rewrapRequest, error) {
	if job.Queue != rewrapQueue || job.Kind != rewrapKind || job.State != jobs.StateRunning ||
		job.ID == "" || job.LeaseOwner == "" || job.LeaseToken == "" {
		return rewrapRequest{}, ErrRewrapJobInvalid
	}
	return decodeRewrapPayload(job.Payload)
}

// decodeRewrapPayload accepts exactly the immutable schema emitted at
// rotation. A hand-checked token stream is used because encoding/json's normal
// struct decoding accepts unknown and duplicate object members.
func decodeRewrapPayload(payload []byte) (rewrapRequest, error) {
	if len(payload) < 2 || len(payload) > maxRewrapPayloadBytes {
		return rewrapRequest{}, ErrRewrapJobInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	token, err := decoder.Token()
	if err != nil {
		return rewrapRequest{}, ErrRewrapJobInvalid
	}
	delimiter, ok := token.(json.Delim)
	if !ok || delimiter != '{' {
		return rewrapRequest{}, ErrRewrapJobInvalid
	}

	values := make(map[string]json.RawMessage, 4)
	for decoder.More() {
		nameToken, err := decoder.Token()
		if err != nil {
			return rewrapRequest{}, ErrRewrapJobInvalid
		}
		name, ok := nameToken.(string)
		if !ok || !isRewrapPayloadField(name) {
			return rewrapRequest{}, ErrRewrapJobInvalid
		}
		if _, duplicate := values[name]; duplicate {
			return rewrapRequest{}, ErrRewrapJobInvalid
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return rewrapRequest{}, ErrRewrapJobInvalid
		}
		values[name] = value
	}
	closing, err := decoder.Token()
	if err != nil {
		return rewrapRequest{}, ErrRewrapJobInvalid
	}
	if delimiter, ok := closing.(json.Delim); !ok || delimiter != '}' {
		return rewrapRequest{}, ErrRewrapJobInvalid
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return rewrapRequest{}, ErrRewrapJobInvalid
	}
	if len(values) != 4 {
		return rewrapRequest{}, ErrRewrapJobInvalid
	}

	var request rewrapRequest
	var schemaVersion int64
	if !decodeRewrapInt(values["schema_version"], &schemaVersion) || schemaVersion != 1 ||
		!decodeRewrapString(values["source_key_id"], &request.SourceKeyID) ||
		!decodeRewrapString(values["target_key_id"], &request.TargetKeyID) ||
		!decodeRewrapInt(values["target_key_generation"], &request.TargetKeyGeneration) ||
		!validRewrapKeyID(request.SourceKeyID) || !validRewrapKeyID(request.TargetKeyID) ||
		request.SourceKeyID == request.TargetKeyID || request.TargetKeyGeneration < 1 {
		return rewrapRequest{}, ErrRewrapJobInvalid
	}
	return request, nil
}

func isRewrapPayloadField(name string) bool {
	switch name {
	case "schema_version", "source_key_id", "target_key_id", "target_key_generation":
		return true
	default:
		return false
	}
}

func decodeRewrapString(value json.RawMessage, destination *string) bool {
	return len(value) != 0 && json.Unmarshal(value, destination) == nil
}

func decodeRewrapInt(value json.RawMessage, destination *int64) bool {
	return len(value) != 0 && json.Unmarshal(value, destination) == nil
}

func validRewrapKeyID(value string) bool {
	return len(value) <= maxCredentialKeyIDLen && credentialKeyIDPattern.MatchString(value)
}

type rewrapClass uint8

const (
	rewrapClassNone rewrapClass = iota
	rewrapClassRuntimeMaterial
	rewrapClassConnectorCredential
	rewrapClassNextcloudFlow
	rewrapClassNextcloudOriginValidationFlow
	rewrapClassNextcloudCleanup
	rewrapClassAttestation
)

func (class rewrapClass) progressName() string {
	switch class {
	case rewrapClassRuntimeMaterial:
		return "runtime_secret_materials"
	case rewrapClassConnectorCredential:
		return "connector_credentials"
	case rewrapClassNextcloudFlow:
		return "nextcloud_login_flows"
	case rewrapClassNextcloudOriginValidationFlow:
		return "nextcloud_origin_validation_attempts"
	case rewrapClassNextcloudCleanup:
		return "nextcloud_credential_cleanups"
	case rewrapClassAttestation:
		return "credential_key_attestations"
	default:
		return ""
	}
}

type rewrapRecord struct {
	class           rewrapClass
	primaryID       string
	secondaryID     int64
	purposeKeyID    string
	keyID           string
	nonce           []byte
	ciphertext      []byte
	envelopeVersion int64
}

func (record *rewrapRecord) Wipe() {
	if record == nil {
		return
	}
	wipe(record.nonce)
	wipe(record.ciphertext)
	record.nonce = nil
	record.ciphertext = nil
}

type rewrapRecords []rewrapRecord

func (records rewrapRecords) Wipe() {
	for index := range records {
		records[index].Wipe()
	}
}

func selectFirstRewrapClass(ctx context.Context, transaction pgx.Tx, sourceKeyID string, batchSize int) (rewrapRecords, rewrapClass, error) {
	for _, class := range []rewrapClass{
		rewrapClassRuntimeMaterial,
		rewrapClassConnectorCredential,
		rewrapClassNextcloudFlow,
		rewrapClassNextcloudOriginValidationFlow,
		rewrapClassNextcloudCleanup,
		rewrapClassAttestation,
	} {
		records, err := selectRewrapRecords(ctx, transaction, class, sourceKeyID, batchSize)
		if err != nil {
			return nil, rewrapClassNone, err
		}
		if len(records) != 0 {
			return records, class, nil
		}
	}
	return nil, rewrapClassNone, nil
}

func selectRewrapRecords(ctx context.Context, transaction pgx.Tx, class rewrapClass, sourceKeyID string, batchSize int) (rewrapRecords, error) {
	var query string
	switch class {
	case rewrapClassRuntimeMaterial:
		query = `
			SELECT secret_slot_id::text, material_version, key_id, nonce, ciphertext, envelope_version
			FROM carlina.runtime_secret_materials
			WHERE key_id = $1
			ORDER BY secret_slot_id, material_version
			LIMIT $2 FOR UPDATE`
	case rewrapClassConnectorCredential:
		query = `
			SELECT credential_id::text, connector_account_id::text, key_id, nonce, ciphertext, envelope_version
			FROM carlina.connector_credentials
			WHERE key_id = $1 AND state IN ('active', 'superseded')
			ORDER BY credential_id
			LIMIT $2 FOR UPDATE`
	case rewrapClassNextcloudFlow:
		query = `
			SELECT flow_id::text, key_id, nonce, poll_token_ciphertext, envelope_version
			FROM carlina.nextcloud_login_flows
			WHERE key_id = $1 AND state = 'pending'
			ORDER BY flow_id
			LIMIT $2 FOR UPDATE`
	case rewrapClassNextcloudOriginValidationFlow:
		query = `
			SELECT attempt_id::text, key_id, nonce, ciphertext, envelope_version
			FROM carlina.nextcloud_origin_validation_attempts
			WHERE key_id = $1 AND state = 'pending'
			ORDER BY attempt_id
			LIMIT $2 FOR UPDATE`
	case rewrapClassNextcloudCleanup:
		query = `
			SELECT cleanup_id::text, key_id, nonce, ciphertext, envelope_version
			FROM carlina.nextcloud_credential_cleanups
			WHERE key_id = $1 AND state = 'pending'
			ORDER BY cleanup_id
			LIMIT $2 FOR UPDATE`
	case rewrapClassAttestation:
		query = `
			SELECT installation_id::text, key_generation, active_key_id, key_id, nonce, ciphertext, envelope_version
			FROM carlina.credential_key_attestations
			WHERE key_id = $1
			ORDER BY installation_id, key_generation
			LIMIT $2 FOR UPDATE`
	default:
		return nil, ErrUnavailable
	}

	rows, err := transaction.Query(ctx, query, sourceKeyID, batchSize)
	if err != nil {
		return nil, fmt.Errorf("select credential rewrap records: %w", err)
	}
	defer rows.Close()
	records := make(rewrapRecords, 0, batchSize)
	for rows.Next() {
		record := rewrapRecord{class: class}
		var scanErr error
		switch class {
		case rewrapClassRuntimeMaterial:
			scanErr = rows.Scan(&record.primaryID, &record.secondaryID, &record.keyID, &record.nonce, &record.ciphertext, &record.envelopeVersion)
		case rewrapClassConnectorCredential:
			scanErr = rows.Scan(&record.primaryID, &record.purposeKeyID, &record.keyID, &record.nonce, &record.ciphertext, &record.envelopeVersion)
		case rewrapClassNextcloudFlow, rewrapClassNextcloudOriginValidationFlow, rewrapClassNextcloudCleanup:
			scanErr = rows.Scan(&record.primaryID, &record.keyID, &record.nonce, &record.ciphertext, &record.envelopeVersion)
		case rewrapClassAttestation:
			scanErr = rows.Scan(&record.primaryID, &record.secondaryID, &record.purposeKeyID, &record.keyID, &record.nonce, &record.ciphertext, &record.envelopeVersion)
		}
		if scanErr != nil {
			record.Wipe()
			records.Wipe()
			return nil, fmt.Errorf("scan credential rewrap records: %w", scanErr)
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		records.Wipe()
		return nil, fmt.Errorf("read credential rewrap records: %w", err)
	}
	return records, nil
}

func (service *Service) rewrapRecord(ctx context.Context, transaction pgx.Tx, request rewrapRequest, record *rewrapRecord) error {
	purpose, err := rewrapPurpose(record)
	if err != nil {
		return ErrUnavailable
	}
	envelope, err := service.keyring.RewrapAndVerify(purpose, record.keyID, record.nonce, record.ciphertext)
	if err != nil {
		return ErrRewrapEnvelopeInvalid
	}
	defer envelope.Wipe()
	if envelope.KeyID != request.TargetKeyID {
		return ErrConfigurationMismatch
	}
	if err := updateRewrapRecord(ctx, transaction, record, envelope); err != nil {
		return err
	}
	return nil
}

func rewrapPurpose(record *rewrapRecord) (string, error) {
	switch record.class {
	case rewrapClassRuntimeMaterial:
		return credentialpurpose.RuntimeMaterial(record.primaryID, record.secondaryID)
	case rewrapClassConnectorCredential:
		return credentialpurpose.NextcloudConnector(record.purposeKeyID)
	case rewrapClassNextcloudFlow:
		return credentialpurpose.NextcloudFlow(record.primaryID)
	case rewrapClassNextcloudOriginValidationFlow:
		return credentialpurpose.NextcloudOriginValidationFlow(record.primaryID)
	case rewrapClassNextcloudCleanup:
		return credentialpurpose.NextcloudCleanup(record.primaryID)
	case rewrapClassAttestation:
		return credentialpurpose.GenerationAttestation(record.primaryID, record.secondaryID, record.purposeKeyID)
	default:
		return "", ErrUnavailable
	}
}

func updateRewrapRecord(ctx context.Context, transaction pgx.Tx, record *rewrapRecord, envelope identity.CredentialEnvelope) error {
	var (
		command pgconnCommandTag
		err     error
	)
	switch record.class {
	case rewrapClassRuntimeMaterial:
		command, err = transaction.Exec(ctx, `
			UPDATE carlina.runtime_secret_materials
			SET key_id = $1, nonce = $2, ciphertext = $3, envelope_version = envelope_version + 1
			WHERE secret_slot_id = $4::uuid AND material_version = $5
				AND key_id = $6 AND envelope_version = $7`,
			envelope.KeyID, envelope.Nonce, envelope.Ciphertext,
			record.primaryID, record.secondaryID, record.keyID, record.envelopeVersion)
	case rewrapClassConnectorCredential:
		command, err = transaction.Exec(ctx, `
			UPDATE carlina.connector_credentials
			SET key_id = $1, nonce = $2, ciphertext = $3, envelope_version = envelope_version + 1
			WHERE credential_id = $4::uuid AND key_id = $5 AND envelope_version = $6
				AND state IN ('active', 'superseded')`,
			envelope.KeyID, envelope.Nonce, envelope.Ciphertext,
			record.primaryID, record.keyID, record.envelopeVersion)
	case rewrapClassNextcloudOriginValidationFlow:
		command, err = transaction.Exec(ctx, `
			UPDATE carlina.nextcloud_origin_validation_attempts
			SET key_id = $1, nonce = $2, ciphertext = $3, envelope_version = envelope_version + 1
			WHERE attempt_id = $4::uuid AND key_id = $5 AND envelope_version = $6 AND state = 'pending'`,
			envelope.KeyID, envelope.Nonce, envelope.Ciphertext,
			record.primaryID, record.keyID, record.envelopeVersion)
	case rewrapClassNextcloudFlow:
		command, err = transaction.Exec(ctx, `
			UPDATE carlina.nextcloud_login_flows
			SET key_id = $1, nonce = $2, poll_token_ciphertext = $3, envelope_version = envelope_version + 1
			WHERE flow_id = $4::uuid AND key_id = $5 AND envelope_version = $6 AND state = 'pending'`,
			envelope.KeyID, envelope.Nonce, envelope.Ciphertext,
			record.primaryID, record.keyID, record.envelopeVersion)
	case rewrapClassNextcloudCleanup:
		command, err = transaction.Exec(ctx, `
			UPDATE carlina.nextcloud_credential_cleanups
			SET key_id = $1, nonce = $2, ciphertext = $3, envelope_version = envelope_version + 1
			WHERE cleanup_id = $4::uuid AND key_id = $5 AND envelope_version = $6 AND state = 'pending'`,
			envelope.KeyID, envelope.Nonce, envelope.Ciphertext,
			record.primaryID, record.keyID, record.envelopeVersion)
	case rewrapClassAttestation:
		command, err = transaction.Exec(ctx, `
			UPDATE carlina.credential_key_attestations
			SET key_id = $1, nonce = $2, ciphertext = $3, envelope_version = envelope_version + 1
			WHERE installation_id = $4::uuid AND key_generation = $5
				AND key_id = $6 AND envelope_version = $7`,
			envelope.KeyID, envelope.Nonce, envelope.Ciphertext,
			record.primaryID, record.secondaryID, record.keyID, record.envelopeVersion)
	default:
		return ErrUnavailable
	}
	if err != nil {
		return fmt.Errorf("update credential rewrap record: %w", err)
	}
	if command.RowsAffected() != 1 {
		return ErrRewrapConflict
	}
	return nil
}

// pgconnCommandTag is the deliberately small part of pgconn.CommandTag used
// here. Keeping it local makes the guarded-update invariant explicit.
type pgconnCommandTag interface {
	RowsAffected() int64
}

func countRewrapRemaining(ctx context.Context, transaction pgx.Tx, sourceKeyID string) (int64, error) {
	var remaining int64
	err := transaction.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.runtime_secret_materials WHERE key_id = $1) +
			(SELECT count(*) FROM carlina.connector_credentials
				WHERE key_id = $1 AND state IN ('active', 'superseded')) +
			(SELECT count(*) FROM carlina.nextcloud_login_flows
				WHERE key_id = $1 AND state = 'pending') +
			(SELECT count(*) FROM carlina.nextcloud_origin_validation_attempts
				WHERE key_id = $1 AND state = 'pending') +
			(SELECT count(*) FROM carlina.nextcloud_credential_cleanups
				WHERE key_id = $1 AND state = 'pending') +
			(SELECT count(*) FROM carlina.credential_key_attestations WHERE key_id = $1)`, sourceKeyID).Scan(&remaining)
	if err != nil {
		return 0, fmt.Errorf("count remaining credential rewrap records: %w", err)
	}
	return remaining, nil
}

func rewrapBatchProgress(processed int, remaining int64, class rewrapClass) (json.RawMessage, error) {
	return json.Marshal(struct {
		SchemaVersion int64  `json:"schema_version"`
		Processed     int    `json:"processed"`
		Remaining     int64  `json:"remaining"`
		Class         string `json:"class"`
	}{
		SchemaVersion: 1,
		Processed:     processed,
		Remaining:     remaining,
		Class:         class.progressName(),
	})
}

func rewrapCompletionResult(generation int64) (json.RawMessage, error) {
	return json.Marshal(struct {
		SchemaVersion       int64 `json:"schema_version"`
		TargetKeyGeneration int64 `json:"target_key_generation"`
	}{
		SchemaVersion:       1,
		TargetKeyGeneration: generation,
	})
}
