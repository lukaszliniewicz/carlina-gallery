package credentialkeys

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialpurpose"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

const (
	rewrapQueue       = "credential"
	rewrapKind        = "credential.rewrap"
	rewrapMaxAttempts = 5
)

var operatorUUIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// Service owns initialization, status, and planned-stop rotation of the
// database credential-key authority. It deliberately keeps durable key IDs
// and envelope data private to this package.
type Service struct {
	pool    *pgxpool.Pool
	jobs    *jobs.Repository
	keyring *identity.CredentialKeyring
}

// NewService validates the complete local authority dependency set.
func NewService(pool *pgxpool.Pool, jobRepository *jobs.Repository, keyring *identity.CredentialKeyring) (*Service, error) {
	if pool == nil {
		return nil, fmt.Errorf("credential key authority database pool is required")
	}
	if jobRepository == nil {
		return nil, fmt.Errorf("credential key authority jobs repository is required")
	}
	if keyring == nil || keyring.ActiveKeyID() == "" || !keyring.ContainsKey(keyring.ActiveKeyID()) {
		return nil, fmt.Errorf("credential key authority keyring is required")
	}
	return &Service{pool: pool, jobs: jobRepository, keyring: keyring}, nil
}

// Synchronize proves that configured key material and the durable installation
// authority agree. It initializes a genuinely envelope-free catalog and makes
// the current generation attestation durable when a migration-inferred
// generation one has none yet.
func (service *Service) Synchronize(ctx context.Context) error {
	if service == nil || service.pool == nil || service.keyring == nil || service.keyring.ActiveKeyID() == "" {
		return ErrUnavailable
	}
	transaction, err := service.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin credential key authority synchronization: %w", err)
	}
	defer rollback(transaction)
	if err := setSynchronizationLockTimeout(ctx, transaction); err != nil {
		return err
	}

	authority, err := lockAuthority(ctx, transaction)
	if err != nil {
		return err
	}
	if authority.generation == 0 {
		references, err := retainedReferences(ctx, transaction)
		if err != nil {
			return err
		}
		if len(references) != 0 {
			return ErrUnavailable
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.installation
			SET credential_active_key_id = $1, credential_key_generation = 1
			WHERE singleton`, service.keyring.ActiveKeyID()); err != nil {
			return collapseAuthorityMutationError(err)
		}
		authority.generation = 1
		authority.activeKeyID = service.keyring.ActiveKeyID()
	} else if authority.generation < 1 || authority.activeKeyID == "" {
		return ErrUnavailable
	} else if authority.activeKeyID != service.keyring.ActiveKeyID() {
		return ErrConfigurationMismatch
	}

	if retired, err := retiredPreviousKeyCount(ctx, transaction, service.keyring.PreviousKeyIDs()); err != nil {
		return err
	} else if retired != 0 {
		return ErrRetiredPreviousKey
	}
	references, err := retainedReferences(ctx, transaction)
	if err != nil {
		return err
	}
	if missingReferenceCount(references, service.keyring) != 0 {
		return ErrReferencedKeyUnavailable
	}
	if err := service.ensureCurrentAttestation(ctx, transaction, authority); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit credential key authority synchronization: %w", err)
	}
	return nil
}

// Status returns only aggregate, redacted authority state. It intentionally
// reports mismatches and readiness as booleans so status callers do not need
// durable key identities or envelope details to make a safe decision.
func (service *Service) Status(ctx context.Context) (Status, error) {
	if service == nil || service.pool == nil || service.keyring == nil || service.keyring.ActiveKeyID() == "" {
		return Status{}, ErrUnavailable
	}
	authority, err := readAuthority(ctx, service.pool, "")
	if err != nil {
		return Status{}, err
	}
	references, err := retainedReferences(ctx, service.pool)
	if err != nil {
		return Status{}, err
	}
	retired, err := retiredPreviousKeyCount(ctx, service.pool, service.keyring.PreviousKeyIDs())
	if err != nil {
		return Status{}, err
	}
	status := Status{
		Initialized:               authority.generation >= 1 && authority.activeKeyID != "",
		Generation:                authority.generation,
		ReferencedKeyCount:        int64(len(references)),
		MissingReferencedKeyCount: missingReferenceCount(references, service.keyring),
		RetiredPreviousKeyCount:   retired,
	}
	if !status.Initialized {
		return status, nil
	}
	status.ConfiguredAuthorityMatches = authority.activeKeyID == service.keyring.ActiveKeyID()
	status.AttestationReady, err = service.currentAttestationReady(ctx, service.pool, authority)
	if err != nil {
		return Status{}, err
	}
	status.CurrentRewrap, err = currentRewrapStatus(ctx, service.pool, authority)
	if err != nil {
		return Status{}, err
	}
	return status, nil
}

// Rotate advances the installation credential-key authority to the configured
// active key and atomically creates its attestation, rewrap job, and safe audit
// event. It is intentionally sessionless, but requires an active administrator
// row while holding the global installation lock. expectedSourceKeyID fences an
// operator request to the exact authority observed before the planned stop.
func (service *Service) Rotate(ctx context.Context, actorUserID string, expectedGeneration int64, expectedSourceKeyID, requestID string) (Rotation, error) {
	if service == nil || service.pool == nil || service.jobs == nil || service.keyring == nil || service.keyring.ActiveKeyID() == "" {
		return Rotation{}, ErrUnavailable
	}
	if !operatorUUIDPattern.MatchString(actorUserID) || expectedGeneration < 1 ||
		!validRewrapKeyID(expectedSourceKeyID) || !validRequestID(requestID) {
		return Rotation{}, ErrInvalidInput
	}

	transaction, err := service.pool.Begin(ctx)
	if err != nil {
		return Rotation{}, fmt.Errorf("begin credential key authority rotation: %w", err)
	}
	defer rollback(transaction)

	authority, err := lockAuthority(ctx, transaction)
	if err != nil {
		return Rotation{}, err
	}
	if authority.generation < 1 || authority.activeKeyID == "" {
		return Rotation{}, ErrUnavailable
	}
	if authority.generation != expectedGeneration {
		return Rotation{}, ErrGenerationConflict
	}
	if authority.activeKeyID != expectedSourceKeyID {
		return Rotation{}, ErrGenerationConflict
	}
	if err := requireAdminLocked(ctx, transaction, actorUserID); err != nil {
		return Rotation{}, err
	}
	if authority.activeKeyID == service.keyring.ActiveKeyID() {
		return Rotation{}, ErrAlreadyCurrent
	}
	if !configuredPreviousContains(service.keyring, expectedSourceKeyID) {
		return Rotation{}, ErrSourceKeyUnavailable
	}
	if retired, err := retiredPreviousKeyCount(ctx, transaction, service.keyring.PreviousKeyIDs()); err != nil {
		return Rotation{}, err
	} else if retired != 0 {
		return Rotation{}, ErrRetiredPreviousKey
	}
	if retired, err := isRetiredKey(ctx, transaction, service.keyring.ActiveKeyID()); err != nil {
		return Rotation{}, err
	} else if retired {
		return Rotation{}, ErrTargetKeyRetired
	}

	// A migration-inferred generation one predates attestations. Creating and
	// verifying it before the authority update is also required for rotations
	// invoked before normal process startup synchronization.
	if err := service.ensureCurrentAttestation(ctx, transaction, authority); err != nil {
		return Rotation{}, err
	}
	references, err := retainedReferences(ctx, transaction)
	if err != nil {
		return Rotation{}, err
	}
	if missingReferenceCount(references, service.keyring) != 0 {
		return Rotation{}, ErrReferencedKeyUnavailable
	}
	if authority.generation > 1 {
		retired, err := generationRetired(ctx, transaction, authority)
		if err != nil {
			return Rotation{}, err
		}
		if !retired {
			return Rotation{}, ErrRetirementIncomplete
		}
	}
	inProgress, err := outstandingRewrap(ctx, transaction)
	if err != nil {
		return Rotation{}, err
	}
	if inProgress {
		return Rotation{}, ErrRewrapInProgress
	}

	next := authority
	next.generation++
	next.activeKeyID = service.keyring.ActiveKeyID()
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.installation
		SET credential_active_key_id = $1, credential_key_generation = $2
		WHERE singleton`, next.activeKeyID, next.generation); err != nil {
		return Rotation{}, collapseAuthorityMutationError(err)
	}
	if err := service.insertAttestation(ctx, transaction, next); err != nil {
		return Rotation{}, err
	}
	payload, err := rewrapPayload(authority.activeKeyID, next.activeKeyID, next.generation)
	if err != nil {
		return Rotation{}, ErrUnavailable
	}
	enqueued, err := service.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
		Queue:          rewrapQueue,
		Kind:           rewrapKind,
		Payload:        payload,
		IdempotencyKey: rewrapIdempotencyKey(requestID),
		MaxAttempts:    rewrapMaxAttempts,
	})
	if err != nil {
		if errors.Is(err, jobs.ErrIdempotencyConflict) {
			return Rotation{}, ErrGenerationConflict
		}
		return Rotation{}, fmt.Errorf("enqueue credential rewrap job: %w", err)
	}
	if err := insertRotationAudit(ctx, transaction, actorUserID, requestID, next.generation, enqueued.Created); err != nil {
		return Rotation{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Rotation{}, fmt.Errorf("commit credential key authority rotation: %w", err)
	}
	return Rotation{
		Generation: next.generation,
		Rewrap:     redactRewrap(enqueued.Job),
		Replayed:   !enqueued.Created,
	}, nil
}

type authority struct {
	installationID string
	generation     int64
	activeKeyID    string
}

type credentialQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

type synchronizationLockTimeoutSetter interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

// setSynchronizationLockTimeout bounds only the installation-row wait used by
// ordinary process assembly. The caller's context remains the total
// transaction deadline; a transaction-local PostgreSQL lock timeout prevents a
// stuck authority row from holding a startup path indefinitely.
func setSynchronizationLockTimeout(ctx context.Context, transaction synchronizationLockTimeoutSetter) error {
	deadline, ok := ctx.Deadline()
	if !ok {
		return nil
	}
	remaining := time.Until(deadline)
	if remaining < time.Millisecond {
		remaining = time.Millisecond
	}
	lockTimeout := strconv.FormatInt(remaining.Milliseconds(), 10) + "ms"
	if _, err := transaction.Exec(ctx, `SELECT set_config('lock_timeout', $1, true)`, lockTimeout); err != nil {
		return fmt.Errorf("set credential key authority lock timeout: %w", err)
	}
	return nil
}

func lockAuthority(ctx context.Context, transaction pgx.Tx) (authority, error) {
	return readAuthority(ctx, transaction, " FOR UPDATE")
}

func readAuthority(ctx context.Context, querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, lockClause string) (authority, error) {
	var value authority
	err := querier.QueryRow(ctx, `
		SELECT installation_id::text, credential_key_generation,
			COALESCE(credential_active_key_id, '')
		FROM carlina.installation
		WHERE singleton`+lockClause).Scan(&value.installationID, &value.generation, &value.activeKeyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return authority{}, ErrUnavailable
	}
	if err != nil {
		return authority{}, fmt.Errorf("read credential key authority: %w", err)
	}
	if value.generation < 0 || (value.generation == 0 && value.activeKeyID != "") ||
		(value.generation > 0 && value.activeKeyID == "") {
		return authority{}, ErrUnavailable
	}
	return value, nil
}

func retainedReferences(ctx context.Context, querier credentialQuerier) ([]string, error) {
	rows, err := querier.Query(ctx, `
		SELECT DISTINCT key_id
		FROM (
			SELECT key_id FROM carlina.runtime_secret_materials
			UNION
			SELECT key_id FROM carlina.connector_credentials
			WHERE state IN ('active', 'superseded')
			UNION
			SELECT key_id FROM carlina.nextcloud_login_flows
			WHERE state = 'pending'
			UNION
			SELECT key_id FROM carlina.nextcloud_origin_validation_attempts
			WHERE state = 'pending'
			UNION
			SELECT key_id FROM carlina.nextcloud_credential_cleanups
			WHERE state = 'pending'
			UNION
			SELECT key_id FROM carlina.credential_key_attestations
		) AS retained
		WHERE key_id IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("read retained credential key references: %w", err)
	}
	defer rows.Close()
	var references []string
	for rows.Next() {
		var keyID string
		if err := rows.Scan(&keyID); err != nil {
			return nil, fmt.Errorf("read retained credential key references: %w", err)
		}
		references = append(references, keyID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read retained credential key references: %w", err)
	}
	return references, nil
}

func missingReferenceCount(references []string, keyring *identity.CredentialKeyring) int64 {
	var missing int64
	for _, keyID := range references {
		if !keyring.ContainsKey(keyID) {
			missing++
		}
	}
	return missing
}

func retiredPreviousKeyCount(ctx context.Context, querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, previous []string) (int64, error) {
	if len(previous) == 0 {
		return 0, nil
	}
	var count int64
	if err := querier.QueryRow(ctx, `
		SELECT count(*)
		FROM carlina.credential_retired_keys
		WHERE retired_key_id = ANY($1::text[])`, previous).Scan(&count); err != nil {
		return 0, fmt.Errorf("read retired configured credential keys: %w", err)
	}
	return count, nil
}

func isRetiredKey(ctx context.Context, querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, keyID string) (bool, error) {
	var retired bool
	if err := querier.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM carlina.credential_retired_keys WHERE retired_key_id = $1
		)`, keyID).Scan(&retired); err != nil {
		return false, fmt.Errorf("check credential key retirement: %w", err)
	}
	return retired, nil
}

func generationRetired(ctx context.Context, querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, value authority) (bool, error) {
	var retired bool
	if err := querier.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM carlina.credential_retired_keys AS retired_key
			JOIN carlina.jobs AS rewrap_job
			  ON rewrap_job.job_id = retired_key.successful_rewrap_job_id
			WHERE retired_key.installation_id = $1::uuid
			  AND retired_key.target_key_generation = $2
			  AND rewrap_job.queue = $3
			  AND rewrap_job.kind = $4
			  AND rewrap_job.state = 'succeeded'
			  AND rewrap_job.payload = jsonb_build_object(
				'schema_version', 1,
				'source_key_id', retired_key.retired_key_id,
				'target_key_id', $5::text,
				'target_key_generation', $2::bigint
			  )
		)`, value.installationID, value.generation, rewrapQueue, rewrapKind, value.activeKeyID).Scan(&retired); err != nil {
		return false, fmt.Errorf("check credential key generation retirement: %w", err)
	}
	return retired, nil
}

func outstandingRewrap(ctx context.Context, querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (bool, error) {
	var outstanding bool
	if err := querier.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM carlina.jobs
			WHERE queue = $1 AND kind = $2 AND state IN ('queued', 'running')
		)`, rewrapQueue, rewrapKind).Scan(&outstanding); err != nil {
		return false, fmt.Errorf("check outstanding credential rewrap: %w", err)
	}
	return outstanding, nil
}

func (service *Service) currentAttestationReady(ctx context.Context, querier credentialQuerier, value authority) (bool, error) {
	valid, err := service.validateCurrentAttestation(ctx, querier, value, "")
	return valid, err
}

func (service *Service) ensureCurrentAttestation(ctx context.Context, transaction pgx.Tx, value authority) error {
	valid, err := service.validateCurrentAttestation(ctx, transaction, value, " FOR UPDATE")
	if err != nil {
		return err
	}
	if valid {
		return nil
	}
	// An absent generation-one attestation is the one permitted migration
	// inference gap. A malformed, duplicate, or unauthenticated row must not be
	// mistaken for that absence.
	exists, err := currentAttestationExists(ctx, transaction, value, " FOR UPDATE")
	if err != nil {
		return err
	}
	if exists {
		return ErrAttestationInvalid
	}
	if value.generation != 1 {
		return ErrAttestationInvalid
	}
	return service.insertCurrentAttestation(ctx, transaction, value)
}

func (service *Service) validateCurrentAttestation(ctx context.Context, querier credentialQuerier, value authority, lockClause string) (bool, error) {
	rows, err := querier.Query(ctx, `
		SELECT active_key_id, key_id, nonce, ciphertext
		FROM carlina.credential_key_attestations
		WHERE installation_id = $1::uuid AND key_generation = $2`+lockClause,
		value.installationID, value.generation)
	if err != nil {
		return false, fmt.Errorf("read credential key attestation: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return false, fmt.Errorf("read credential key attestation: %w", err)
		}
		return false, nil
	}
	var attestedActiveKeyID string
	var envelope identity.CredentialEnvelope
	if err := rows.Scan(&attestedActiveKeyID, &envelope.KeyID, &envelope.Nonce, &envelope.Ciphertext); err != nil {
		return false, fmt.Errorf("read credential key attestation: %w", err)
	}
	defer envelope.Wipe()
	if attestedActiveKeyID != value.activeKeyID {
		return false, nil
	}
	if rows.Next() {
		return false, nil
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("read credential key attestation: %w", err)
	}
	purpose, expected, err := canonicalAttestation(value)
	if err != nil {
		return false, ErrAttestationInvalid
	}
	defer wipe(expected)
	plaintext, err := service.keyring.Open(purpose, envelope.KeyID, envelope.Nonce, envelope.Ciphertext)
	if err != nil {
		return false, nil
	}
	defer wipe(plaintext)
	return subtle.ConstantTimeCompare(plaintext, expected) == 1, nil
}

func currentAttestationExists(ctx context.Context, querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, value authority, lockClause string) (bool, error) {
	var exists bool
	err := querier.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM carlina.credential_key_attestations
			WHERE installation_id = $1::uuid AND key_generation = $2`+lockClause+`
		)`, value.installationID, value.generation).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("read credential key attestation: %w", err)
	}
	return exists, nil
}

func (service *Service) insertAttestation(ctx context.Context, transaction pgx.Tx, value authority) error {
	return service.insertAttestationWithKeyID(ctx, transaction, value, service.keyring.ActiveKeyID())
}

// insertCurrentAttestation is the only path that may seal a missing
// migration-inferred current attestation with a retained previous cipher. The
// caller owns the installation FOR UPDATE lock and value.activeKeyID came from
// that locked row. Normal startup initialization and the next generation's
// attestation always use insertAttestation, which seals with configured active.
func (service *Service) insertCurrentAttestation(ctx context.Context, transaction pgx.Tx, value authority) error {
	if value.activeKeyID == service.keyring.ActiveKeyID() {
		return service.insertAttestation(ctx, transaction, value)
	}
	if !configuredPreviousContains(service.keyring, value.activeKeyID) {
		return ErrSourceKeyUnavailable
	}
	return service.insertAttestationWithKeyID(ctx, transaction, value, value.activeKeyID)
}

func (service *Service) insertAttestationWithKeyID(ctx context.Context, transaction pgx.Tx, value authority, sealKeyID string) error {
	purpose, plaintext, err := canonicalAttestation(value)
	if err != nil {
		return ErrUnavailable
	}
	defer wipe(plaintext)
	var envelope identity.CredentialEnvelope
	if sealKeyID == service.keyring.ActiveKeyID() {
		envelope, err = service.keyring.Seal(purpose, plaintext)
	} else {
		envelope, err = service.keyring.SealWithKeyID(sealKeyID, purpose, plaintext)
	}
	if err != nil {
		return ErrUnavailable
	}
	defer envelope.Wipe()
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.credential_key_attestations (
			installation_id, key_generation, active_key_id, key_id, nonce, ciphertext
		) VALUES ($1::uuid, $2, $3, $4, $5, $6)`,
		value.installationID, value.generation, value.activeKeyID,
		envelope.KeyID, envelope.Nonce, envelope.Ciphertext); err != nil {
		return collapseAttestationMutationError(err)
	}
	return nil
}

func canonicalAttestation(value authority) (string, []byte, error) {
	purpose, err := credentialpurpose.GenerationAttestation(value.installationID, value.generation, value.activeKeyID)
	if err != nil {
		return "", nil, err
	}
	payload, err := json.Marshal(struct {
		SchemaVersion  int64  `json:"schema_version"`
		InstallationID string `json:"installation_id"`
		KeyGeneration  int64  `json:"key_generation"`
		ActiveKeyID    string `json:"active_key_id"`
	}{
		SchemaVersion:  1,
		InstallationID: value.installationID,
		KeyGeneration:  value.generation,
		ActiveKeyID:    value.activeKeyID,
	})
	if err != nil {
		return "", nil, err
	}
	return purpose, payload, nil
}

func currentRewrapStatus(ctx context.Context, querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, value authority) (*RewrapStatus, error) {
	var status RewrapStatus
	err := querier.QueryRow(ctx, `
		SELECT state, created_at, updated_at, started_at, finished_at
		FROM carlina.jobs
		WHERE queue = $1 AND kind = $2
			AND payload->>'target_key_generation' = $3::text
			AND payload->>'target_key_id' = $4
		ORDER BY created_at DESC
		LIMIT 1`, rewrapQueue, rewrapKind, strconv.FormatInt(value.generation, 10), value.activeKeyID).
		Scan(&status.State, &status.CreatedAt, &status.UpdatedAt, &status.StartedAt, &status.FinishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read current credential rewrap status: %w", err)
	}
	return &status, nil
}

func redactRewrap(job jobs.Job) RewrapStatus {
	return RewrapStatus{
		State: string(job.State), CreatedAt: job.CreatedAt, UpdatedAt: job.UpdatedAt,
		StartedAt: job.StartedAt, FinishedAt: job.FinishedAt,
	}
}

func rewrapPayload(sourceKeyID, targetKeyID string, generation int64) ([]byte, error) {
	return json.Marshal(struct {
		SchemaVersion       int64  `json:"schema_version"`
		SourceKeyID         string `json:"source_key_id"`
		TargetKeyID         string `json:"target_key_id"`
		TargetKeyGeneration int64  `json:"target_key_generation"`
	}{
		SchemaVersion: 1, SourceKeyID: sourceKeyID, TargetKeyID: targetKeyID, TargetKeyGeneration: generation,
	})
}

func insertRotationAudit(ctx context.Context, transaction pgx.Tx, actorUserID, requestID string, generation int64, created bool) error {
	details, err := json.Marshal(struct {
		Generation int64  `json:"generation"`
		RewrapJob  string `json:"rewrap_job"`
	}{
		Generation: generation,
		RewrapJob:  map[bool]string{true: "created", false: "replayed"}[created],
	})
	if err != nil {
		return fmt.Errorf("encode credential key rotation audit: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.audit_events (
			actor_user_id, event_type, subject_type, subject_id, outcome, request_id, details
		) VALUES ($1::uuid, 'credential.authority_rotated', 'credential_key_authority',
			'installation', 'success', $2, $3::jsonb)`, actorUserID, requestID, details); err != nil {
		return fmt.Errorf("record credential key rotation audit: %w", err)
	}
	return nil
}

func configuredPreviousContains(keyring *identity.CredentialKeyring, keyID string) bool {
	for _, previous := range keyring.PreviousKeyIDs() {
		if previous == keyID {
			return true
		}
	}
	return false
}

func requireAdminLocked(ctx context.Context, transaction pgx.Tx, actorUserID string) error {
	var state, role string
	err := transaction.QueryRow(ctx, `
		SELECT state, system_role
		FROM carlina.users
		WHERE user_id = $1::uuid
		FOR SHARE`, actorUserID).Scan(&state, &role)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrForbidden
	}
	if err != nil {
		return fmt.Errorf("authorize credential key administrator: %w", err)
	}
	if state != "active" || role != identity.SystemRoleAdmin {
		return ErrForbidden
	}
	return nil
}

func validRequestID(requestID string) bool {
	return requestID != "" && requestID == strings.TrimSpace(requestID) && utf8.ValidString(requestID) &&
		!strings.ContainsAny(requestID, "\r\n\t") && len(requestID) <= 128
}

func rewrapIdempotencyKey(requestID string) string {
	return "credential.rewrap:" + requestID
}

func collapseAuthorityMutationError(error) error {
	return ErrUnavailable
}

func collapseAttestationMutationError(error) error {
	return ErrAttestationInvalid
}

func wipe(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

func rollback(transaction pgx.Tx) {
	_ = transaction.Rollback(context.Background())
}
