package derivativepolicy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ActivationInput is the one explicit, future-only selection command. It
// deliberately contains neither media identities nor any retrospective work.
var (
	ErrAccessDenied   = errors.New("derivative policy access is not permitted")
	ErrInvalidInput   = errors.New("derivative policy input is invalid")
	ErrUnavailable    = errors.New("derivative policy is unavailable")
	ErrConflict       = errors.New("derivative policy activation conflicts")
	ErrReplayConflict = errors.New("derivative policy activation idempotency replay conflicts")
	statusUUID        = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	statusDigest      = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Actor is a resolved session. It is checked again in the transaction.
type Actor struct {
	UserID    string
	SessionID string
	CSRFHash  string
	RequestID string
}

// Status names the policy generation of a library.
type Status struct {
	Generation int64
}

// Repository gives a library a new generation of its policy. Only tests do that
// now: those of search and AI, which must notice the change.
type Repository struct{ pool *pgxpool.Pool }

func NewRepository(pool *pgxpool.Pool) (*Repository, error) {
	if pool == nil {
		return nil, errors.New("derivative policy repository requires a database")
	}
	return &Repository{pool: pool}, nil
}

type ActivationInput struct {
	LibraryID          string
	ExpectedGeneration int64
	Selection          Selection
	IdempotencyKey     string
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
		return Status{Generation: input.ExpectedGeneration + 1}, nil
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
		(library_id,generation,policy_id,policy_definition_digest,predecessor_binding_id,origin,
		 actor_user_id,actor_session_id,audit_event_id,request_id,idempotency_key,command_sha256)
		VALUES($1::uuid,$2,$3::uuid,$4,$5::uuid,'activation',
		 $6::uuid,$7::uuid,$8,$9,$10,$11) RETURNING binding_id::text`,
		library, currentGeneration+1, policyID, definition.Digest, currentBinding,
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
	return Status{Generation: currentGeneration + 1}, nil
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

func normalizeStatusActor(actor Actor) Actor {
	actor.UserID = strings.ToLower(strings.TrimSpace(actor.UserID))
	actor.SessionID = strings.ToLower(strings.TrimSpace(actor.SessionID))
	actor.CSRFHash = strings.ToLower(strings.TrimSpace(actor.CSRFHash))
	actor.RequestID = strings.TrimSpace(actor.RequestID)
	return actor
}

func validStatusActor(actor Actor) bool {
	return validStatusUUID(actor.UserID) && validStatusUUID(actor.SessionID) && statusDigest.MatchString(actor.CSRFHash)
}

func validStatusUUID(value string) bool {
	return value == strings.ToLower(value) && statusUUID.MatchString(value)
}
