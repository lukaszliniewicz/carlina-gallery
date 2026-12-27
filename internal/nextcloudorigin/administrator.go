package nextcloudorigin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Repository owns schema-68's local administrator commands. It makes no
// network request and does not activate, validate, replace or retire origins.
type Repository struct{ pool *pgxpool.Pool }

func NewRepository(pool *pgxpool.Pool) *Repository { return &Repository{pool: pool} }

func validActor(actor Actor) bool {
	return uuidShape(actor.UserID) && uuidShape(actor.SessionID) && actor.RequestID == strings.TrimSpace(actor.RequestID) &&
		len(actor.RequestID) >= 1 && len(actor.RequestID) <= 128 && !containsControl(actor.RequestID)
}
func containsControl(value string) bool {
	for _, r := range value {
		if r <= 0x1f || r == 0x7f {
			return true
		}
	}
	return false
}
func validExpected(expected ExpectedAuthority) bool {
	return expected.Generation > 0 && uuidShape(expected.GenerationID) && digestShape(expected.Digest)
}

// AdministratorStatus returns a complete redacted current head only to an
// active administrator session.
func (repository *Repository) AdministratorStatus(ctx context.Context, actor Actor) (AdministratorStatus, error) {
	if ctx == nil || repository == nil || repository.pool == nil || !validActor(actor) {
		return AdministratorStatus{}, ErrInvalid
	}
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return AdministratorStatus{}, ErrUnavailable
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := authorizeAdministrator(ctx, tx, actor, false); err != nil {
		return AdministratorStatus{}, err
	}
	status, err := readAdministratorStatus(ctx, tx)
	if err != nil {
		return AdministratorStatus{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return AdministratorStatus{}, ErrUnavailable
	}
	return status, nil
}

func (repository *Repository) Stage(ctx context.Context, actor Actor, expected ExpectedAuthority, input StageInput) (AdministratorStatus, error) {
	canonical, err := NormalizeCanonicalOrigin(input.CanonicalOrigin)
	if ctx == nil || repository == nil || repository.pool == nil || !validActor(actor) || !validExpected(expected) || err != nil ||
		input.CanonicalOrigin != canonical || (input.NetworkPolicy != NetworkPublic && input.NetworkPolicy != NetworkPrivateLAN) {
		return AdministratorStatus{}, ErrInvalid
	}
	digest, _ := DefinitionDigest(canonical, input.NetworkPolicy)
	inputDigest := commandDigest("stage", expected, canonical, input.NetworkPolicy, "", 0, "")
	return repository.run(ctx, actor, expected, "stage", inputDigest, nil, func(tx pgx.Tx, status AdministratorStatus) error {
		// No same-canonical definition is allowed at this checkpoint, even when
		// the other network policy would be different.
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.nextcloud_origin_definitions WHERE canonical_origin=$1)`, canonical).Scan(&exists); err != nil {
			return ErrUnavailable
		}
		if exists || len(status.Origins) >= 64 {
			return ErrConflict
		}
		var revisionID string
		if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&revisionID); err != nil {
			return ErrUnavailable
		}
		commandID, replay, err := insertCommand(ctx, tx, actor, expected, "stage", inputDigest, revisionID, canonical, input.NetworkPolicy, 0, "")
		if err != nil || replay {
			return err
		}
		var originID, lifecycleID string
		if err := tx.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_definitions(canonical_origin,network_policy,definition_digest,command_id) VALUES($1,$2,$3,$4::uuid) RETURNING origin_id::text`, canonical, string(input.NetworkPolicy), digest, commandID).Scan(&originID); err != nil {
			return commandWriteError(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.nextcloud_origin_revisions(origin_revision_id,origin_id,definition_digest,provenance,command_id) VALUES($1::uuid,$2::uuid,$3,'administrator',$4::uuid)`, revisionID, originID, digest, commandID); err != nil {
			return commandWriteError(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.nextcloud_origin_pin_witnesses(origin_revision_id,origin_id,definition_digest,canonical_origin,command_id) VALUES($1::uuid,$2::uuid,$3,$4,$5::uuid)`, revisionID, originID, digest, canonical, commandID); err != nil {
			return commandWriteError(err)
		}
		if err := tx.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_lifecycle_revisions(origin_revision_id,origin_id,state,validation_state,provenance,command_id) VALUES($1::uuid,$2::uuid,'staged','unvalidated','administrator',$3::uuid) RETURNING lifecycle_revision_id::text`, revisionID, originID, commandID).Scan(&lifecycleID); err != nil {
			return commandWriteError(err)
		}
		var lifecycleGeneration int64
		if err := tx.QueryRow(ctx, `SELECT lifecycle_generation FROM carlina.nextcloud_origin_lifecycle_revisions WHERE lifecycle_revision_id=$1::uuid`, lifecycleID).Scan(&lifecycleGeneration); err != nil {
			return ErrUnavailable
		}
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.nextcloud_origin_lifecycle_heads(canonical_origin,origin_id,lifecycle_revision_id,lifecycle_generation,state,command_id) VALUES($1,$2::uuid,$3::uuid,$4,'staged',$5::uuid)`, canonical, originID, lifecycleID, lifecycleGeneration, commandID); err != nil {
			return commandWriteError(err)
		}
		status.Origins = append(status.Origins, AdministratorOrigin{OriginRevisionID: revisionID, CanonicalOrigin: canonical, NetworkPolicy: input.NetworkPolicy, LifecycleGeneration: lifecycleGeneration, State: LifecycleStaged, ValidationState: ValidationUnvalidated})
		return publishAuthority(ctx, tx, commandID, expected, status.Origins)
	})
}

func (repository *Repository) Pause(ctx context.Context, actor Actor, expected ExpectedAuthority, input LifecycleInput) (AdministratorStatus, error) {
	return repository.transition(ctx, actor, expected, input, "pause")
}
func (repository *Repository) Resume(ctx context.Context, actor Actor, expected ExpectedAuthority, input LifecycleInput) (AdministratorStatus, error) {
	return repository.transition(ctx, actor, expected, input, "resume")
}

// Retire is conservative and permanent for the current origin revision. It
// retains all facts and rejects every live dependency; disconnecting accounts
// or cancelling work remains an explicit operation in its owning subsystem.
func (repository *Repository) Retire(ctx context.Context, actor Actor, expected ExpectedAuthority, input LifecycleInput) (AdministratorStatus, error) {
	return repository.transition(ctx, actor, expected, input, "retire")
}

// PublishValidation atomically records a local outcome supplied by a later
// remote coordinator. This package accepts only its opaque digest, never the
// remote transcript, account, capability, credential, or error detail.
func (repository *Repository) PublishValidation(ctx context.Context, actor Actor, expected ExpectedAuthority, input ValidationInput) (AdministratorStatus, error) {
	if ctx == nil || repository == nil || repository.pool == nil || !validActor(actor) || !validExpected(expected) || !uuidShape(input.OriginRevisionID) ||
		input.ExpectedLifecycleGeneration < 1 || input.ExpectedLifecycleState != LifecycleStaged ||
		(input.Outcome != ValidationSucceeded && input.Outcome != ValidationOutcomeFailed) ||
		(input.Outcome == ValidationSucceeded && !digestShape(input.ProofDigest)) || (input.Outcome == ValidationOutcomeFailed && input.ProofDigest != "") {
		return AdministratorStatus{}, ErrInvalid
	}
	inputDigest := validationCommandDigest("validate", expected, input.OriginRevisionID, input.ExpectedLifecycleGeneration, input.ExpectedLifecycleState, input.Outcome, input.ProofDigest)
	var current targetLifecycle
	var index int
	return repository.run(ctx, actor, expected, "validate", inputDigest, func(tx pgx.Tx, status AdministratorStatus) error {
		var err error
		current, index, err = lockTargetLifecycle(ctx, tx, LifecycleInput{OriginRevisionID: input.OriginRevisionID, ExpectedLifecycleGeneration: input.ExpectedLifecycleGeneration, ExpectedLifecycleState: input.ExpectedLifecycleState})
		if err != nil {
			return err
		}
		if current.State != LifecycleStaged || (current.ValidationState != ValidationUnvalidated && current.ValidationState != ValidationFailed) {
			return ErrConflict
		}
		return nil
	}, func(tx pgx.Tx, status AdministratorStatus) error {
		commandID, _, err := insertValidationCommand(ctx, tx, actor, expected, "validate", inputDigest, input.OriginRevisionID, input.ExpectedLifecycleGeneration, input.ExpectedLifecycleState, input.Outcome, input.ProofDigest, 0)
		if err != nil {
			return err
		}
		var validationID int64
		if err = tx.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_validation_facts(origin_revision_id,validation_kind,validation_state,proof_digest,command_id) VALUES($1::uuid,'login_flow_ocs_dav',$2,NULLIF($3,''),$4::uuid) RETURNING validation_id`, input.OriginRevisionID, string(input.Outcome), input.ProofDigest, commandID).Scan(&validationID); err != nil {
			return commandWriteError(err)
		}
		validationState := ValidationValidated
		if input.Outcome == ValidationOutcomeFailed {
			validationState = ValidationFailed
		}
		var lifecycleID string
		var generation int64
		if err = tx.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_lifecycle_revisions(origin_revision_id,origin_id,state,validation_state,validation_fact_id,validation_fact_state,predecessor_lifecycle_revision_id,provenance,command_id) SELECT origin_revision_id,origin_id,'staged',$2,$3,$4,lifecycle_revision_id,'administrator',$5::uuid FROM carlina.nextcloud_origin_lifecycle_revisions WHERE lifecycle_revision_id=$1::uuid RETURNING lifecycle_revision_id::text,lifecycle_generation`, current.lifecycleID, string(validationState), validationID, string(input.Outcome), commandID).Scan(&lifecycleID, &generation); err != nil {
			return commandWriteError(err)
		}
		if _, err = tx.Exec(ctx, `UPDATE carlina.nextcloud_origin_lifecycle_heads SET lifecycle_revision_id=$2::uuid,lifecycle_generation=$3,state='staged',command_id=$4::uuid WHERE canonical_origin=$1`, current.CanonicalOrigin, lifecycleID, generation, commandID); err != nil {
			return commandWriteError(err)
		}
		status.Origins[index].LifecycleGeneration, status.Origins[index].State, status.Origins[index].ValidationState = generation, LifecycleStaged, validationState
		return publishAuthority(ctx, tx, commandID, expected, status.Origins)
	})
}

// Activate promotes the exact successful candidate and atomically publishes a
// fresh schema-16 runtime selection pinned to that immutable origin revision.
func (repository *Repository) Activate(ctx context.Context, actor Actor, expected ExpectedAuthority, input ActivationInput) (AdministratorStatus, error) {
	if ctx == nil || repository == nil || repository.pool == nil || !validActor(actor) || !validExpected(expected) || !uuidShape(input.OriginRevisionID) || input.ExpectedLifecycleGeneration < 1 || input.ExpectedLifecycleState != LifecycleStaged {
		return AdministratorStatus{}, ErrInvalid
	}
	inputDigest := validationCommandDigest("activate", expected, input.OriginRevisionID, input.ExpectedLifecycleGeneration, input.ExpectedLifecycleState, "", "")
	var current targetLifecycle
	var index int
	return repository.run(ctx, actor, expected, "activate", inputDigest, func(tx pgx.Tx, status AdministratorStatus) error {
		var err error
		current, index, err = lockTargetLifecycle(ctx, tx, LifecycleInput(input))
		if err != nil {
			return err
		}
		if current.State != LifecycleStaged || current.ValidationState != ValidationValidated || current.validationID < 1 {
			return ErrConflict
		}
		// The migration bootstrap has an intentionally narrow admission
		// exception. Do not switch away from it while it still owns durable
		// work: after the selection advances, it can no longer be admitted.
		for _, origin := range status.Origins {
			if origin.OriginRevisionID != current.OriginRevisionID && origin.ValidationState == ValidationBootstrap && origin.Dependencies.CurrentRuntime && origin.Dependencies.HasLiveDependency() {
				return ErrConflict
			}
		}
		var exists bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.nextcloud_origin_lifecycle_revisions WHERE lifecycle_revision_id=$1::uuid AND validation_fact_id=$2 AND validation_fact_state='succeeded')`, current.lifecycleID, current.validationID).Scan(&exists); err != nil || !exists {
			return ErrConflict
		}
		return nil
	}, func(tx pgx.Tx, status AdministratorStatus) error {
		commandID, _, err := insertValidationCommand(ctx, tx, actor, expected, "activate", inputDigest, input.OriginRevisionID, input.ExpectedLifecycleGeneration, input.ExpectedLifecycleState, "", "", current.validationID)
		if err != nil {
			return err
		}
		var lifecycleID string
		var generation int64
		if err = tx.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_lifecycle_revisions(origin_revision_id,origin_id,state,validation_state,validation_fact_id,validation_fact_state,predecessor_lifecycle_revision_id,provenance,command_id) SELECT origin_revision_id,origin_id,'active',validation_state,validation_fact_id,validation_fact_state,lifecycle_revision_id,'administrator',$2::uuid FROM carlina.nextcloud_origin_lifecycle_revisions WHERE lifecycle_revision_id=$1::uuid RETURNING lifecycle_revision_id::text,lifecycle_generation`, current.lifecycleID, commandID).Scan(&lifecycleID, &generation); err != nil {
			return commandWriteError(err)
		}
		if _, err = tx.Exec(ctx, `UPDATE carlina.nextcloud_origin_lifecycle_heads SET lifecycle_revision_id=$2::uuid,lifecycle_generation=$3,state='active',command_id=$4::uuid WHERE canonical_origin=$1`, current.CanonicalOrigin, lifecycleID, generation, commandID); err != nil {
			return commandWriteError(err)
		}
		status.Origins[index].LifecycleGeneration, status.Origins[index].State = generation, LifecycleActive
		if err := publishAuthority(ctx, tx, commandID, expected, status.Origins); err != nil {
			return err
		}
		var selectionID string
		var selectionGeneration int64
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.nextcloud_runtime_revisions(origin,origin_revision_id,supersedes_revision_id,created_by)
			SELECT $1,$2::uuid,installation.nextcloud_runtime_revision_id,$3::uuid
			FROM carlina.installation AS installation WHERE installation.singleton
			RETURNING revision_id::text,generation`, current.CanonicalOrigin, current.OriginRevisionID, actor.UserID).Scan(&selectionID, &selectionGeneration); err != nil {
			return commandWriteError(err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE carlina.installation
			SET nextcloud_authority_initialized=true,nextcloud_runtime_revision_id=$1::uuid,nextcloud_runtime_generation=$2,nextcloud_runtime_origin=$3
			WHERE singleton`, selectionID, selectionGeneration, current.CanonicalOrigin); err != nil {
			return commandWriteError(err)
		}
		return nil
	})
}

func (repository *Repository) transition(ctx context.Context, actor Actor, expected ExpectedAuthority, input LifecycleInput, action string) (AdministratorStatus, error) {
	if ctx == nil || repository == nil || repository.pool == nil || !validActor(actor) || !validExpected(expected) || !uuidShape(input.OriginRevisionID) || input.ExpectedLifecycleGeneration < 1 ||
		(input.ExpectedLifecycleState != LifecycleStaged && input.ExpectedLifecycleState != LifecycleActive && input.ExpectedLifecycleState != LifecyclePaused) {
		return AdministratorStatus{}, ErrInvalid
	}
	inputDigest := commandDigest(action, expected, "", "", input.OriginRevisionID, input.ExpectedLifecycleGeneration, string(input.ExpectedLifecycleState))
	var current targetLifecycle
	var index int
	return repository.run(ctx, actor, expected, action, inputDigest, func(tx pgx.Tx, status AdministratorStatus) error {
		var err error
		current, index, err = lockTargetLifecycle(ctx, tx, input)
		return err
	}, func(tx pgx.Tx, status AdministratorStatus) error {
		if action == "retire" {
			if current.State != LifecycleStaged && current.State != LifecycleActive && current.State != LifecyclePaused ||
				status.Origins[index].Dependencies.Blocked() {
				return ErrConflict
			}
		}
		if action == "pause" && current.State != LifecycleStaged && current.State != LifecycleActive {
			return ErrConflict
		}
		if action == "resume" {
			if current.State != LifecyclePaused {
				return ErrConflict
			}
			if current.ValidationState == ValidationUnvalidated || current.ValidationState == ValidationFailed {
				return ErrConflict
			}
			if current.ValidationState == ValidationBootstrap {
				var selected bool
				if err := tx.QueryRow(ctx, `SELECT runtime.origin_revision_id=$1::uuid AND installation.nextcloud_runtime_origin=$2 AND installation.nextcloud_runtime_generation>0 FROM carlina.installation AS installation JOIN carlina.nextcloud_runtime_revisions AS runtime ON runtime.revision_id=installation.nextcloud_runtime_revision_id WHERE installation.singleton`, current.OriginRevisionID, current.CanonicalOrigin).Scan(&selected); err != nil || !selected {
					return ErrConflict
				}
			}
		}
		commandID, replay, err := insertCommand(ctx, tx, actor, expected, action, inputDigest, input.OriginRevisionID, "", "", input.ExpectedLifecycleGeneration, string(input.ExpectedLifecycleState))
		if err != nil || replay {
			return err
		}
		newState := LifecyclePaused
		if action == "resume" {
			newState = LifecycleActive
		} else if action == "retire" {
			newState = LifecycleRetired
		}
		var lifecycleID string
		var lifecycleGeneration int64
		if err := tx.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_lifecycle_revisions(origin_revision_id,origin_id,state,validation_state,validation_fact_id,validation_fact_state,predecessor_lifecycle_revision_id,provenance,command_id) SELECT origin_revision_id,origin_id,$2,validation_state,validation_fact_id,validation_fact_state,lifecycle_revision_id,'administrator',$3::uuid FROM carlina.nextcloud_origin_lifecycle_revisions WHERE lifecycle_revision_id=$1::uuid RETURNING lifecycle_revision_id::text,lifecycle_generation`, current.lifecycleID, string(newState), commandID).Scan(&lifecycleID, &lifecycleGeneration); err != nil {
			return commandWriteError(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE carlina.nextcloud_origin_lifecycle_heads SET lifecycle_revision_id=$2::uuid,lifecycle_generation=$3,state=$4,command_id=$5::uuid WHERE canonical_origin=$1`, current.CanonicalOrigin, lifecycleID, lifecycleGeneration, string(newState), commandID); err != nil {
			return commandWriteError(err)
		}
		status.Origins[index].LifecycleGeneration = lifecycleGeneration
		status.Origins[index].State = newState
		return publishAuthority(ctx, tx, commandID, expected, status.Origins)
	})
}

func (repository *Repository) run(ctx context.Context, actor Actor, expected ExpectedAuthority, action, inputDigest string, prelock func(pgx.Tx, AdministratorStatus) error, body func(pgx.Tx, AdministratorStatus) error) (AdministratorStatus, error) {
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return AdministratorStatus{}, ErrUnavailable
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	// First lock is the singleton authority head. This interlocks with
	// Revalidate's FOR SHARE before any mutable source/connector lock exists.
	status, err := lockAndReadStatus(ctx, tx)
	if err != nil {
		return AdministratorStatus{}, err
	}
	// Probe the idempotency key after the authority lock. An exact replay is
	// authorized here and returns its historical result without locking today's
	// lifecycle head; this keeps replay independent of later commands.
	var priorDigest, priorAction, priorCommandID string
	err = tx.QueryRow(ctx, `SELECT command_id::text,input_digest,command FROM carlina.nextcloud_origin_commands WHERE actor_user_id=$1::uuid AND actor_session_id=$2::uuid AND request_id=$3`, actor.UserID, actor.SessionID, actor.RequestID).Scan(&priorCommandID, &priorDigest, &priorAction)
	if err == nil {
		if err = authorizeAdministrator(ctx, tx, actor, true); err != nil {
			return AdministratorStatus{}, err
		}
		if priorDigest != inputDigest || priorAction != action {
			return AdministratorStatus{}, ErrConflict
		}
		if err = tx.Commit(ctx); err != nil {
			return AdministratorStatus{}, ErrUnavailable
		}
		return repository.commandHistoricalStatus(ctx, actor, priorCommandID)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return AdministratorStatus{}, ErrUnavailable
	}
	if status.Authority != expected {
		return AdministratorStatus{}, ErrConflict
	}
	if prelock != nil {
		if err = prelock(tx, status); err != nil {
			return AdministratorStatus{}, err
		}
	}
	if err = authorizeAdministrator(ctx, tx, actor, true); err != nil {
		return AdministratorStatus{}, err
	}
	if err = body(tx, status); err != nil {
		return AdministratorStatus{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return AdministratorStatus{}, commandWriteError(err)
	}
	return repository.AdministratorStatus(ctx, actor)
}

func (repository *Repository) commandHistoricalStatus(ctx context.Context, actor Actor, commandID string) (AdministratorStatus, error) {
	// commandID is intentionally re-read under a fresh authorization snapshot;
	// replay never adopts the current authority head.
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return AdministratorStatus{}, ErrUnavailable
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err = authorizeAdministrator(ctx, tx, actor, false); err != nil {
		return AdministratorStatus{}, err
	}
	var s AdministratorStatus
	if err = tx.QueryRow(ctx, `SELECT result.authority_generation,result.authority_generation_id::text,result.authority_digest FROM carlina.nextcloud_origin_commands command JOIN carlina.nextcloud_origin_command_results result ON result.command_id=command.command_id WHERE command.command_id=$1::uuid AND command.actor_user_id=$2::uuid AND command.actor_session_id=$3::uuid`, commandID, actor.UserID, actor.SessionID).Scan(&s.Authority.Generation, &s.Authority.GenerationID, &s.Authority.Digest); err != nil {
		return AdministratorStatus{}, ErrUnavailable
	}
	s.Origins, err = readAdministratorOrigins(ctx, tx, s.Authority.Generation)
	if err != nil {
		return AdministratorStatus{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return AdministratorStatus{}, ErrUnavailable
	}
	return s, nil
}

func authorizeAdministrator(ctx context.Context, tx pgx.Tx, actor Actor, lock bool) error {
	query := `SELECT true
		FROM carlina.sessions AS session
		JOIN carlina.users AS user_row ON user_row.user_id=session.user_id
		WHERE session.session_id=$1::uuid
		  AND session.user_id=$2::uuid
		  AND session.revoked_at IS NULL
		  AND session.auth_revision=user_row.auth_revision
		  AND session.idle_expires_at>clock_timestamp()
		  AND session.absolute_expires_at>clock_timestamp()
		  AND user_row.state='active'
		  AND user_row.system_role='admin'
		LIMIT 1`
	if lock {
		query += ` FOR SHARE OF session,user_row`
	}
	var ok bool
	err := tx.QueryRow(ctx, query, actor.SessionID, actor.UserID).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrForbidden
	}
	if err != nil {
		return ErrUnavailable
	}
	if !ok {
		return ErrForbidden
	}
	return nil
}

func lockAndReadStatus(ctx context.Context, tx pgx.Tx) (AdministratorStatus, error) {
	var status AdministratorStatus
	if err := tx.QueryRow(ctx, `SELECT authority_generation,authority_generation_id::text,authority_digest FROM carlina.nextcloud_origin_authority_head WHERE singleton FOR UPDATE`).Scan(&status.Authority.Generation, &status.Authority.GenerationID, &status.Authority.Digest); err != nil {
		return AdministratorStatus{}, commandWriteError(err)
	}
	var err error
	status.Origins, err = readAdministratorOrigins(ctx, tx, status.Authority.Generation)
	if err != nil {
		return AdministratorStatus{}, err
	}
	return status, nil
}
func readAdministratorStatus(ctx context.Context, tx pgx.Tx) (AdministratorStatus, error) {
	var s AdministratorStatus
	if err := tx.QueryRow(ctx, `SELECT authority_generation,authority_generation_id::text,authority_digest FROM carlina.nextcloud_origin_authority_head WHERE singleton`).Scan(&s.Authority.Generation, &s.Authority.GenerationID, &s.Authority.Digest); err != nil {
		return s, ErrUnavailable
	}
	var err error
	s.Origins, err = readAdministratorOrigins(ctx, tx, s.Authority.Generation)
	return s, err
}
func readAdministratorOrigins(ctx context.Context, tx pgx.Tx, generation int64) ([]AdministratorOrigin, error) {
	rows, err := tx.Query(ctx, `
		SELECT lifecycle.origin_revision_id::text,definition.canonical_origin,definition.network_policy,lifecycle.lifecycle_generation,lifecycle.state,lifecycle.validation_state,
		 EXISTS(SELECT 1 FROM carlina.external_identities i WHERE i.origin_revision_id=lifecycle.origin_revision_id AND i.provider='nextcloud' AND i.state='linked'),
		 EXISTS(SELECT 1 FROM carlina.connector_accounts a WHERE a.origin_revision_id=lifecycle.origin_revision_id AND a.provider='nextcloud' AND a.state IN ('active','reauthorization_required')),
		 EXISTS(SELECT 1 FROM carlina.source_grants g JOIN carlina.connector_accounts a ON a.connector_account_id=g.connector_account_id LEFT JOIN carlina.source_bindings b ON b.nextcloud_source_grant_id=g.source_grant_id WHERE a.origin_revision_id=lifecycle.origin_revision_id AND (g.state IN ('active','inaccessible') OR b.state IN ('active','inaccessible'))),
		 EXISTS(SELECT 1 FROM carlina.source_scans s JOIN carlina.source_grants g ON g.source_grant_id=s.source_grant_id JOIN carlina.connector_accounts a ON a.connector_account_id=g.connector_account_id WHERE a.origin_revision_id=lifecycle.origin_revision_id AND s.state='running')
		   OR EXISTS(SELECT 1 FROM carlina.source_preparations p JOIN carlina.source_bindings b ON b.source_binding_id=p.source_binding_id JOIN carlina.source_grants g ON g.source_grant_id=b.nextcloud_source_grant_id JOIN carlina.connector_accounts a ON a.connector_account_id=g.connector_account_id WHERE a.origin_revision_id=lifecycle.origin_revision_id AND p.state IN ('queued','running'))
		   OR EXISTS(SELECT 1 FROM carlina.source_materializations m JOIN carlina.source_objects o ON o.source_object_id=m.source_object_id JOIN carlina.connector_accounts a ON a.connector_account_id=o.connector_account_id WHERE a.origin_revision_id=lifecycle.origin_revision_id AND m.state='requested'),
		 EXISTS(SELECT 1 FROM carlina.upload_intents u JOIN carlina.source_bindings b ON b.source_binding_id=u.source_binding_id JOIN carlina.source_grants g ON g.source_grant_id=b.nextcloud_source_grant_id JOIN carlina.connector_accounts a ON a.connector_account_id=g.connector_account_id WHERE a.origin_revision_id=lifecycle.origin_revision_id AND (u.state IN ('receiving','publishing','inspecting','reconciling') OR u.remote_outcome='pending')),
		 EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_targets t JOIN carlina.connector_accounts a ON a.connector_account_id=t.connector_account_id LEFT JOIN carlina.nextcloud_mutation_credential_holds h ON h.mutation_id=t.mutation_id LEFT JOIN carlina.nextcloud_mutation_remote_states r ON r.mutation_id=t.mutation_id WHERE a.origin_revision_id=lifecycle.origin_revision_id AND ((h.mutation_id IS NOT NULL AND h.released_at IS NULL) OR r.state IN ('request_started','reconcile_required'))),
		 EXISTS(SELECT 1 FROM carlina.nextcloud_origin_validation_attempts v WHERE v.origin_revision_id=lifecycle.origin_revision_id AND v.state IN ('starting','pending')),
		 EXISTS(SELECT 1 FROM carlina.nextcloud_origin_validation_attempts v WHERE v.origin_revision_id=lifecycle.origin_revision_id AND v.state IN ('ready_succeeded','ready_failed')),
		 EXISTS(SELECT 1 FROM carlina.nextcloud_credential_cleanups c WHERE c.origin_revision_id=lifecycle.origin_revision_id AND c.state='pending'),
		 EXISTS(SELECT 1 FROM carlina.nextcloud_login_flows f WHERE f.origin_revision_id=lifecycle.origin_revision_id AND f.state='pending'),
		 EXISTS(SELECT 1 FROM carlina.installation i JOIN carlina.nextcloud_runtime_revisions r ON r.revision_id=i.nextcloud_runtime_revision_id WHERE i.singleton AND r.origin_revision_id=lifecycle.origin_revision_id AND i.nextcloud_runtime_generation>0)
		FROM carlina.nextcloud_origin_authority_memberships AS membership
		JOIN carlina.nextcloud_origin_lifecycle_revisions AS lifecycle ON lifecycle.lifecycle_revision_id=membership.lifecycle_revision_id AND lifecycle.lifecycle_generation=membership.lifecycle_generation
		JOIN carlina.nextcloud_origin_definitions AS definition ON definition.origin_id=membership.origin_id
		WHERE membership.authority_generation=$1 ORDER BY definition.canonical_origin`, generation)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer rows.Close()
	var out []AdministratorOrigin
	for rows.Next() {
		var x AdministratorOrigin
		var policy, state, validation string
		if err := rows.Scan(&x.OriginRevisionID, &x.CanonicalOrigin, &policy, &x.LifecycleGeneration, &state, &validation,
			&x.Dependencies.LinkedIdentity, &x.Dependencies.LiveConnector, &x.Dependencies.ActiveSource, &x.Dependencies.ActiveSourceWork,
			&x.Dependencies.PendingUpload, &x.Dependencies.PendingMutation, &x.Dependencies.ActiveValidation, &x.Dependencies.OpenValidationOutcome,
			&x.Dependencies.PendingCleanup, &x.Dependencies.PendingLoginFlow, &x.Dependencies.CurrentRuntime); err != nil {
			return nil, ErrUnavailable
		}
		x.NetworkPolicy = NetworkPolicy(policy)
		x.State = LifecycleState(state)
		x.ValidationState = ValidationState(validation)
		out = append(out, x)
	}
	if rows.Err() != nil {
		return nil, ErrUnavailable
	}
	if len(out) > 64 {
		return nil, ErrConflict
	}
	return out, nil
}

type targetLifecycle struct {
	lifecycleID         string
	OriginRevisionID    string
	OriginID            string
	CanonicalOrigin     string
	State               LifecycleState
	ValidationState     ValidationState
	validationID        int64
	lifecycleGeneration int64
}

func lockTargetLifecycle(ctx context.Context, tx pgx.Tx, input LifecycleInput) (targetLifecycle, int, error) {
	var c targetLifecycle
	var state, validation string
	err := tx.QueryRow(ctx, `SELECT head.lifecycle_revision_id::text,revision.origin_revision_id::text,head.origin_id::text,head.canonical_origin,head.lifecycle_generation,head.state,lifecycle.validation_state,COALESCE(lifecycle.validation_fact_id,0) FROM carlina.nextcloud_origin_lifecycle_heads AS head JOIN carlina.nextcloud_origin_lifecycle_revisions AS lifecycle ON lifecycle.lifecycle_revision_id=head.lifecycle_revision_id JOIN carlina.nextcloud_origin_revisions AS revision ON revision.origin_revision_id=lifecycle.origin_revision_id WHERE revision.origin_revision_id=$1::uuid FOR UPDATE OF head`, input.OriginRevisionID).Scan(&c.lifecycleID, &c.OriginRevisionID, &c.OriginID, &c.CanonicalOrigin, &c.lifecycleGeneration, &state, &validation, &c.validationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, 0, ErrConflict
	}
	if err != nil {
		return c, 0, ErrUnavailable
	}
	c.State = LifecycleState(state)
	c.ValidationState = ValidationState(validation)
	if c.lifecycleGeneration != input.ExpectedLifecycleGeneration || c.State != input.ExpectedLifecycleState {
		return c, 0, ErrConflict
	}
	var locked bool
	if err = tx.QueryRow(ctx, `SELECT true
		FROM carlina.nextcloud_origin_lifecycle_revisions AS lifecycle
		JOIN carlina.nextcloud_origin_revisions AS revision
		  ON revision.origin_revision_id=lifecycle.origin_revision_id
		 AND revision.origin_id=lifecycle.origin_id
		JOIN carlina.nextcloud_origin_definitions AS definition
		  ON definition.origin_id=revision.origin_id
		 AND definition.canonical_origin=$4
		 AND definition.definition_digest=revision.definition_digest
		JOIN carlina.nextcloud_origin_pin_witnesses AS witness
		  ON witness.origin_revision_id=revision.origin_revision_id
		 AND witness.origin_id=revision.origin_id
		 AND witness.definition_digest=revision.definition_digest
		 AND witness.canonical_origin=definition.canonical_origin
		WHERE lifecycle.lifecycle_revision_id=$1::uuid
		  AND lifecycle.lifecycle_generation=$2
		  AND lifecycle.state=$3
		  AND lifecycle.validation_state=$5
		FOR SHARE OF lifecycle,revision,definition,witness`, c.lifecycleID, c.lifecycleGeneration, string(c.State), c.CanonicalOrigin, string(c.ValidationState)).Scan(&locked); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return c, 0, ErrConflict
		}
		return c, 0, ErrUnavailable
	}
	if c.ValidationState == ValidationValidated || c.ValidationState == ValidationFailed {
		if err = tx.QueryRow(ctx, `SELECT true
			FROM carlina.nextcloud_origin_lifecycle_revisions AS lifecycle
			JOIN carlina.nextcloud_origin_validation_facts AS fact
			  ON fact.validation_id=lifecycle.validation_fact_id
			 AND fact.origin_revision_id=lifecycle.origin_revision_id
			 AND fact.validation_state=lifecycle.validation_fact_state
			WHERE lifecycle.lifecycle_revision_id=$1::uuid
			FOR SHARE OF fact`, c.lifecycleID).Scan(&locked); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return c, 0, ErrConflict
			}
			return c, 0, ErrUnavailable
		}
	} else if c.ValidationState != ValidationBootstrap && c.ValidationState != ValidationUnvalidated {
		return c, 0, ErrConflict
	}
	var generation int64
	if err = tx.QueryRow(ctx, `SELECT authority_generation FROM carlina.nextcloud_origin_authority_head WHERE singleton`).Scan(&generation); err != nil {
		return c, 0, ErrUnavailable
	}
	origins, err := readAdministratorOrigins(ctx, tx, generation)
	if err != nil {
		return c, 0, err
	}
	for i, o := range origins {
		if o.OriginRevisionID == c.OriginRevisionID {
			return c, i, nil
		}
	}
	return c, 0, ErrConflict
}

func insertCommand(ctx context.Context, tx pgx.Tx, actor Actor, expected ExpectedAuthority, action, inputDigest, target, stageCanonical string, stagePolicy NetworkPolicy, previousGen int64, previousState string) (string, bool, error) {
	var id string
	err := tx.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_commands(command,actor_user_id,actor_session_id,request_id,input_digest,expected_authority_generation,expected_authority_generation_id,expected_authority_digest,target_origin_revision_id,stage_canonical_origin,stage_network_policy,previous_lifecycle_generation,previous_lifecycle_state) VALUES($1,$2::uuid,$3::uuid,$4,$5,$6,$7::uuid,$8,$9::uuid,NULLIF($10,''),NULLIF($11,''),NULLIF($12,0),NULLIF($13,'')) RETURNING command_id::text`, action, actor.UserID, actor.SessionID, actor.RequestID, inputDigest, expected.Generation, expected.GenerationID, expected.Digest, target, stageCanonical, string(stagePolicy), previousGen, previousState).Scan(&id)
	if err != nil {
		return "", false, commandWriteError(err)
	}
	return id, false, nil
}
func insertValidationCommand(ctx context.Context, tx pgx.Tx, actor Actor, expected ExpectedAuthority, action, inputDigest, target string, previousGen int64, previousState LifecycleState, outcome ValidationOutcome, proof string, validationID int64) (string, bool, error) {
	var id string
	err := tx.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_commands(command,actor_user_id,actor_session_id,request_id,input_digest,input_version,expected_authority_generation,expected_authority_generation_id,expected_authority_digest,target_origin_revision_id,previous_lifecycle_generation,previous_lifecycle_state,validation_outcome,validation_proof_digest,expected_validation_id) VALUES($1,$2::uuid,$3::uuid,$4,$5,2,$6,$7::uuid,$8,$9::uuid,$10,$11,NULLIF($12,''),NULLIF($13,''),NULLIF($14,0)) RETURNING command_id::text`, action, actor.UserID, actor.SessionID, actor.RequestID, inputDigest, expected.Generation, expected.GenerationID, expected.Digest, target, previousGen, string(previousState), string(outcome), proof, validationID).Scan(&id)
	if err != nil {
		return "", false, commandWriteError(err)
	}
	return id, false, nil
}
func publishAuthority(ctx context.Context, tx pgx.Tx, commandID string, expected ExpectedAuthority, origins []AdministratorOrigin) error {
	sort.Slice(origins, func(i, j int) bool { return origins[i].CanonicalOrigin < origins[j].CanonicalOrigin })
	model := make([]Origin, 0, len(origins))
	for _, o := range origins {
		var id, d string
		if err := tx.QueryRow(ctx, `SELECT revision.origin_id::text,revision.definition_digest FROM carlina.nextcloud_origin_revisions AS revision WHERE revision.origin_revision_id=$1::uuid`, o.OriginRevisionID).Scan(&id, &d); err != nil {
			return ErrUnavailable
		}
		var lifecycleID string
		if err := tx.QueryRow(ctx, `SELECT lifecycle_revision_id::text FROM carlina.nextcloud_origin_lifecycle_heads WHERE canonical_origin=$1`, o.CanonicalOrigin).Scan(&lifecycleID); err != nil {
			return ErrUnavailable
		}
		model = append(model, Origin{ID: id, RevisionID: o.OriginRevisionID, LifecycleRevisionID: lifecycleID, LifecycleGeneration: o.LifecycleGeneration, CanonicalOrigin: o.CanonicalOrigin, NetworkPolicy: o.NetworkPolicy, State: o.State, ValidationState: o.ValidationState, DefinitionDigest: d})
	}
	digest, err := authorityDigest(model)
	if err != nil {
		return ErrConflict
	}
	var generation int64
	var gid string
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_authority_generations(predecessor_authority_generation,authority_digest,provenance,command_id) VALUES($1,$2,'administrator',$3::uuid) RETURNING authority_generation,authority_generation_id::text`, expected.Generation, digest, commandID).Scan(&generation, &gid); err != nil {
		return commandWriteError(err)
	}
	for _, o := range origins {
		var id, lid string
		if err = tx.QueryRow(ctx, `SELECT origin_id::text,lifecycle_revision_id::text FROM carlina.nextcloud_origin_lifecycle_heads WHERE canonical_origin=$1`, o.CanonicalOrigin).Scan(&id, &lid); err != nil {
			return ErrUnavailable
		}
		if _, err = tx.Exec(ctx, `INSERT INTO carlina.nextcloud_origin_authority_memberships(authority_generation,origin_id,canonical_origin,lifecycle_revision_id,lifecycle_generation,state,command_id) VALUES($1,$2::uuid,$3,$4::uuid,$5,$6,$7::uuid)`, generation, id, o.CanonicalOrigin, lid, o.LifecycleGeneration, string(o.State), commandID); err != nil {
			return commandWriteError(err)
		}
	}
	var targetRevisionID, targetLifecycleID, targetState string
	var targetLifecycleGeneration int64
	if err = tx.QueryRow(ctx, `SELECT command.target_origin_revision_id::text,head.lifecycle_revision_id::text,head.lifecycle_generation,head.state FROM carlina.nextcloud_origin_commands command JOIN carlina.nextcloud_origin_revisions revision ON revision.origin_revision_id=command.target_origin_revision_id JOIN carlina.nextcloud_origin_definitions definition ON definition.origin_id=revision.origin_id JOIN carlina.nextcloud_origin_lifecycle_heads head ON head.canonical_origin=definition.canonical_origin WHERE command.command_id=$1::uuid`, commandID).Scan(&targetRevisionID, &targetLifecycleID, &targetLifecycleGeneration, &targetState); err != nil {
		return ErrUnavailable
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.nextcloud_origin_command_results(command_id,authority_generation,authority_generation_id,authority_digest,target_lifecycle_revision_id,target_lifecycle_generation,target_state) VALUES($1::uuid,$2,$3::uuid,$4,$5::uuid,$6,$7)`, commandID, generation, gid, digest, targetLifecycleID, targetLifecycleGeneration, targetState); err != nil {
		return commandWriteError(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,event_type,subject_type,subject_id,outcome,request_id,details) SELECT actor_user_id,actor_session_id,'nextcloud_origin.'||command,'nextcloud_origin',target_origin_revision_id::text,'success',request_id,jsonb_build_object('authority_generation',$2::bigint,'lifecycle_generation',$3::bigint,'state',$4::text) FROM carlina.nextcloud_origin_commands WHERE command_id=$1::uuid`, commandID, generation, targetLifecycleGeneration, targetState); err != nil {
		return commandWriteError(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.nextcloud_origin_authority_head SET authority_generation=$1,authority_generation_id=$2::uuid,authority_digest=$3,command_id=$4::uuid WHERE singleton`, generation, gid, digest, commandID); err != nil {
		return commandWriteError(err)
	}
	return nil
}
func commandDigest(action string, expected ExpectedAuthority, canonical string, policy NetworkPolicy, target string, previousGen int64, previousState string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{"carlina.nextcloud-origin-command.v1", action, fmt.Sprint(expected.Generation), expected.GenerationID, expected.Digest, canonical, string(policy), target, fmt.Sprint(previousGen), previousState}, "\n")))
	return hex.EncodeToString(sum[:])
}
func validationCommandDigest(action string, expected ExpectedAuthority, target string, previousGen int64, previousState LifecycleState, outcome ValidationOutcome, proof string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{"carlina.nextcloud-origin-command.v2", action, fmt.Sprint(expected.Generation), expected.GenerationID, expected.Digest, target, fmt.Sprint(previousGen), string(previousState), string(outcome), proof}, "\n")))
	return hex.EncodeToString(sum[:])
}
func commandWriteError(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505", "23514", "40001", "40P01":
			return ErrConflict
		}
	}
	return ErrUnavailable
}
