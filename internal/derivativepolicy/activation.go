package derivativepolicy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ActivationInput is the one explicit, future-only selection command. It
// deliberately contains neither media identities nor any retrospective work.
type ActivationInput struct {
	LibraryID          string
	ExpectedGeneration int64
	Selection          Selection
	IdempotencyKey     string
}

type runtimeTuple struct {
	generation       int64
	profileID        string
	profileVersion   int
	profileDigest    string
	validationID     int64
	capabilityDigest string
}

func (repository *Repository) Activate(ctx context.Context, actor Actor, input ActivationInput) (Status, error) {
	actor = normalizeStatusActor(actor)
	input.LibraryID = strings.ToLower(strings.TrimSpace(input.LibraryID))
	input.IdempotencyKey = strings.TrimSpace(input.IdempotencyKey)
	if repository == nil || repository.pool == nil || !validStatusActor(actor) || !validStatusUUID(input.LibraryID) ||
		input.ExpectedGeneration < 1 || !validRequestID(actor.RequestID) || !validIdempotencyKey(input.IdempotencyKey) {
		return Status{}, ErrInvalidInput
	}
	definition, err := Build(input.Selection)
	if err != nil {
		return Status{}, ErrInvalidInput
	}
	command := activationCommandDigest(input.ExpectedGeneration, definition.Digest, input.IdempotencyKey)
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Status{}, fmt.Errorf("begin derivative policy activation: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// Installation authority deliberately comes first. Its share lock excludes a
	// concurrent runtime-head rewrite until this binding is atomically published.
	tuple, err := loadActiveRuntime(ctx, tx)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, ErrUnavailable
	}
	if err != nil {
		return Status{}, fmt.Errorf("lock active media runtime: %w", err)
	}

	var library string
	err = tx.QueryRow(ctx, `SELECT library_id::text FROM carlina.libraries WHERE library_id=$1::uuid FOR UPDATE`, input.LibraryID).Scan(&library)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, ErrAccessDenied
	}
	if err != nil {
		return Status{}, fmt.Errorf("lock derivative policy library: %w", err)
	}
	if err := requireActivationActor(ctx, tx, actor, library); err != nil {
		return Status{}, err
	}

	var prior string
	err = tx.QueryRow(ctx, `SELECT command_sha256 FROM carlina.library_derivative_policy_bindings
		WHERE library_id=$1::uuid AND actor_user_id=$2::uuid AND idempotency_key=$3 FOR UPDATE`, library, actor.UserID, input.IdempotencyKey).Scan(&prior)
	if err == nil {
		if prior != command {
			return Status{}, ErrReplayConflict
		}
		if err := tx.Commit(ctx); err != nil {
			return Status{}, mapActivationDBError(err)
		}
		return repository.Status(ctx, actor, library)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Status{}, fmt.Errorf("lock derivative policy replay: %w", err)
	}

	var currentBinding, currentPolicy, currentDigest string
	var currentGeneration int64
	err = tx.QueryRow(ctx, `SELECT current_binding_id::text,generation,policy_id::text,policy_definition_digest
		FROM carlina.library_derivative_policy_states WHERE library_id=$1::uuid FOR UPDATE`, library).
		Scan(&currentBinding, &currentGeneration, &currentPolicy, &currentDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, ErrUnavailable
	}
	if err != nil {
		return Status{}, fmt.Errorf("lock derivative policy head: %w", err)
	}
	if currentGeneration != input.ExpectedGeneration {
		return Status{}, ErrConflict
	}

	policyID, err := ensureStoredDefinition(ctx, tx, definition)
	if err != nil {
		return Status{}, err
	}
	auditID, err := insertActivationAudit(ctx, tx, actor, library, currentGeneration+1)
	if err != nil {
		return Status{}, err
	}
	var bindingID string
	err = tx.QueryRow(ctx, `INSERT INTO carlina.library_derivative_policy_bindings
		(library_id,generation,policy_id,policy_definition_digest,predecessor_binding_id,origin,activation_validation_state,
		 runtime_activation_generation,runtime_profile_id,runtime_profile_version,runtime_profile_digest,runtime_validation_id,runtime_capability_digest,
		 actor_user_id,actor_session_id,audit_event_id,request_id,idempotency_key,command_sha256)
		VALUES($1::uuid,$2,$3::uuid,$4,$5::uuid,'activation','validated',$6,$7::uuid,$8,$9,$10,$11,
		 $12::uuid,$13::uuid,$14,$15,$16,$17) RETURNING binding_id::text`,
		library, currentGeneration+1, policyID, definition.Digest, currentBinding,
		tuple.generation, tuple.profileID, tuple.profileVersion, tuple.profileDigest, tuple.validationID, tuple.capabilityDigest,
		actor.UserID, actor.SessionID, auditID, actor.RequestID, input.IdempotencyKey, command).Scan(&bindingID)
	if err != nil {
		return Status{}, mapActivationDBError(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_policy_states
		SET current_binding_id=$2::uuid,generation=$3,policy_id=$4::uuid,policy_definition_digest=$5,updated_at=clock_timestamp()
		WHERE library_id=$1::uuid`, library, bindingID, currentGeneration+1, policyID, definition.Digest); err != nil {
		return Status{}, mapActivationDBError(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.libraries SET derivative_policy_id=$2::uuid WHERE library_id=$1::uuid`, library, policyID); err != nil {
		return Status{}, mapActivationDBError(err)
	}
	if err = tx.Commit(ctx); err != nil {
		return Status{}, mapActivationDBError(err)
	}
	return repository.Status(ctx, actor, library)
}

func loadActiveRuntime(ctx context.Context, tx pgx.Tx) (runtimeTuple, error) {
	var value runtimeTuple
	err := tx.QueryRow(ctx, `SELECT installation.media_runtime_activation_generation,installation.media_runtime_profile_id::text,installation.media_runtime_profile_version,
		installation.media_runtime_profile_digest,installation.media_runtime_validation_id,installation.media_runtime_capability_digest
		FROM carlina.installation AS installation
		JOIN carlina.media_runtime_activations AS activation ON activation.activation_generation=installation.media_runtime_activation_generation
		 AND activation.profile_id=installation.media_runtime_profile_id AND activation.profile_version=installation.media_runtime_profile_version
		 AND activation.profile_digest=installation.media_runtime_profile_digest AND activation.validation_id=installation.media_runtime_validation_id
		 AND activation.capability_digest=installation.media_runtime_capability_digest
		JOIN carlina.media_runtime_validations AS validation ON validation.validation_id=activation.validation_id
		 AND validation.profile_id=activation.profile_id AND validation.profile_version=activation.profile_version
		 AND validation.profile_digest=activation.profile_digest AND validation.capability_digest=activation.capability_digest AND validation.status='ok'
		JOIN carlina.media_runtime_profiles AS profile ON profile.profile_id=activation.profile_id
		 AND profile.profile_version=activation.profile_version AND profile.profile_digest=activation.profile_digest
		WHERE installation.singleton AND installation.media_runtime_activation_generation>0
		FOR SHARE OF installation,activation,validation,profile`).Scan(
		&value.generation, &value.profileID, &value.profileVersion, &value.profileDigest, &value.validationID, &value.capabilityDigest)
	return value, err
}

func requireActivationActor(ctx context.Context, tx pgx.Tx, actor Actor, libraryID string) error {
	var found string
	err := tx.QueryRow(ctx, `SELECT membership.library_id::text FROM carlina.sessions AS session
		JOIN carlina.users AS gallery_user ON gallery_user.user_id=session.user_id
		JOIN carlina.library_memberships AS membership ON membership.user_id=session.user_id AND membership.library_id=$4::uuid
		WHERE session.session_id=$1::uuid AND session.user_id=$2::uuid AND session.csrf_hash=$3
		 AND session.revoked_at IS NULL AND session.auth_revision=gallery_user.auth_revision
		 AND session.idle_expires_at>clock_timestamp() AND session.absolute_expires_at>clock_timestamp()
		 AND gallery_user.state='active' AND membership.state='active' AND membership.role IN ('owner','manager')
		FOR SHARE OF session,gallery_user,membership`, actor.SessionID, actor.UserID, actor.CSRFHash, libraryID).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAccessDenied
	}
	if err != nil {
		return fmt.Errorf("validate derivative policy activation authority: %w", err)
	}
	return nil
}

func insertActivationAudit(ctx context.Context, tx pgx.Tx, actor Actor, libraryID string, generation int64) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `INSERT INTO carlina.audit_events
		(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details)
		VALUES($1::uuid,$2::uuid,$3::uuid,'derivative_policy.activated','library',$3::uuid::text,'success',$4,jsonb_build_object('operation','activate','generation',$5::bigint)) RETURNING event_id`,
		actor.UserID, actor.SessionID, libraryID, actor.RequestID, generation).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("write derivative policy activation audit: %w", err)
	}
	return id, nil
}

func activationCommandDigest(generation int64, definitionDigest, key string) string {
	sum := sha256.Sum256([]byte("carlina.derivative-policy-activation.v1\n" + fmt.Sprint(generation) + "\n" + definitionDigest + "\n" + key))
	return hex.EncodeToString(sum[:])
}

func validRequestID(value string) bool {
	return value != "" && len(value) <= 128 && utf8.ValidString(value) && value == strings.TrimSpace(value) && !strings.ContainsAny(value, "\r\n\t")
}
func validIdempotencyKey(value string) bool {
	return value != "" && len(value) <= 512 && utf8.ValidString(value) && value == strings.TrimSpace(value) && !strings.ContainsAny(value, "\r\n\t")
}
func mapActivationDBError(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == "23505" || pgErr.Code == "23514" || pgErr.Code == "40001") {
		return ErrConflict
	}
	return fmt.Errorf("persist derivative policy activation: %w", err)
}
