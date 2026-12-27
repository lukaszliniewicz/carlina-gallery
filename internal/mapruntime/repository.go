package mapruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
)

type Repository struct{ pool *pgxpool.Pool }

func NewRepository(pool *pgxpool.Pool) (*Repository, error) {
	if pool == nil {
		return nil, ErrInvalidInput
	}
	return &Repository{pool: pool}, nil
}

func DocumentDigest(input DocumentInput) (string, error) {
	if !input.valid() {
		return "", ErrInvalidInput
	}
	if input.Profile == ProfileDisabled {
		return digestText("carlina.map-runtime-document.v1", ProfileDisabled), nil
	}
	p := input.OpenVector
	return digestText("carlina.map-runtime-document.v1", ProfileOpenVector, p.StylePath, p.Attribution, p.AttributionURL,
		floatText(p.Center[0]), floatText(p.Center[1]), floatText(p.InitialZoom), boundsText(p.Bounds), optionalFloatText(p.MinZoom), optionalFloatText(p.MaxZoom)), nil
}

func ValidatorScopeDigest(parts ...string) string {
	return digestText(append([]string{"carlina.map-runtime-validator-scope.v1"}, parts...)...)
}

func ValidationDigest(documentDigest, scopeDigest, state string) (string, error) {
	if !validDigest(documentDigest) || !validDigest(scopeDigest) || (state != "succeeded" && state != "failed") {
		return "", ErrInvalidInput
	}
	return digestText("carlina.map-runtime-validation.v1", documentDigest, ValidationContract, scopeDigest, state), nil
}

func (r *Repository) Stage(ctx context.Context, actor Actor, input DocumentInput, idempotencyKey string) (Document, error) {
	if r == nil || r.pool == nil || !input.valid() {
		return Document{}, ErrInvalidInput
	}
	actor, ok := normalizeActor(actor)
	if !ok || !validIdempotency(idempotencyKey) {
		return Document{}, ErrInvalidInput
	}
	digest, _ := DocumentDigest(input)
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Document{}, fmt.Errorf("begin map document stage: %w", err)
	}
	defer rollback(tx)
	if err := requireActorLocked(ctx, tx, actor); err != nil {
		return Document{}, err
	}
	if document, found, err := replayDocument(ctx, tx, actor, idempotencyKey, "stage", digest); err != nil {
		return Document{}, err
	} else if found {
		if err := tx.Commit(ctx); err != nil {
			return Document{}, mapDatabaseError(err)
		}
		return document, nil
	}
	if document, found, err := loadDocumentByDigest(ctx, tx, digest, "FOR SHARE"); err != nil {
		return Document{}, err
	} else if found {
		if err := tx.Commit(ctx); err != nil {
			return Document{}, mapDatabaseError(err)
		}
		return document, nil
	}
	documentID, err := newUUID(ctx, tx)
	if err != nil {
		return Document{}, err
	}
	commandID, err := newUUID(ctx, tx)
	if err != nil {
		return Document{}, err
	}
	auditID, err := insertAudit(ctx, tx, actor, "map_runtime.document_staged", documentID)
	if err != nil {
		return Document{}, err
	}
	document, err := insertDocument(ctx, tx, documentID, input, digest, actor.UserID, actor.SessionID, auditID, commandID)
	if err != nil {
		return Document{}, err
	}
	if err := insertCommandID(ctx, tx, commandID, "stage", actor, idempotencyKey, digest, documentID, 0, 0, 0, auditID); err != nil {
		return Document{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Document{}, mapDatabaseError(err)
	}
	return document, nil
}

// PublishValidation appends one closed validation result for the exact staged
// document. Callers provide only the opaque bounded-scope digest; diagnostic
// material must remain with the validator and never reach this authority.
func (r *Repository) PublishValidation(ctx context.Context, actor Actor, input ValidationInput, idempotencyKey string) (Validation, error) {
	result, err := r.publishValidationOnce(ctx, actor, input, idempotencyKey)
	// The PostgreSQL cause stays inside this package.
	if database.IsTransactionConflict(err) {
		err = ErrConflict
	}
	return result, err
}

func (r *Repository) publishValidationOnce(ctx context.Context, actor Actor, input ValidationInput, idempotencyKey string) (Validation, error) {
	if r == nil || r.pool == nil || !validUUID(input.DocumentID) || !validDigest(input.ValidatorScopeDigest) || (input.State != "succeeded" && input.State != "failed") {
		return Validation{}, ErrInvalidInput
	}
	actor, ok := normalizeActor(actor)
	if !ok || !validIdempotency(idempotencyKey) {
		return Validation{}, ErrInvalidInput
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Validation{}, fmt.Errorf("begin map validation: %w", err)
	}
	defer rollback(tx)
	if err := requireActorLocked(ctx, tx, actor); err != nil {
		return Validation{}, err
	}
	document, err := loadDocument(ctx, tx, input.DocumentID, "FOR SHARE")
	if err != nil {
		return Validation{}, err
	}
	if document.Profile == ProfileDisabled && input.State != "succeeded" {
		return Validation{}, ErrInvalidInput
	}
	observation, _ := ValidationDigest(document.DocumentDigest, input.ValidatorScopeDigest, input.State)
	inputDigest := digestText("map_runtime.validate", document.DocumentID, input.ValidatorScopeDigest, input.State)
	if validation, found, err := replayValidation(ctx, tx, actor, idempotencyKey, inputDigest); err != nil {
		return Validation{}, err
	} else if found {
		if err := tx.Commit(ctx); err != nil {
			return Validation{}, mapDatabaseError(err)
		}
		return validation, nil
	}
	commandID, err := newUUID(ctx, tx)
	if err != nil {
		return Validation{}, err
	}
	auditID, err := insertAudit(ctx, tx, actor, "map_runtime.validation_published", document.DocumentID)
	if err != nil {
		return Validation{}, err
	}
	var validation Validation
	err = tx.QueryRow(ctx, `INSERT INTO carlina.map_runtime_validations
		(document_id,document_version,document_digest,validation_contract,validation_state,validator_scope_digest,observation_digest,created_by,actor_session_id,audit_event_id,command_id)
		VALUES ($1::uuid,$2,$3,$4,$5,$6,$7,$8::uuid,$9::uuid,$10,$11::uuid)
		RETURNING validation_id,document_id::text,document_version,document_digest,validation_state,validator_scope_digest,observation_digest,created_at`,
		document.DocumentID, document.DocumentVersion, document.DocumentDigest, ValidationContract, input.State, input.ValidatorScopeDigest, observation, actor.UserID, actor.SessionID, auditID, commandID,
	).Scan(&validation.ValidationID, &validation.DocumentID, &validation.DocumentVersion, &validation.DocumentDigest, &validation.State, &validation.ValidatorScopeDigest, &validation.ObservationDigest, &validation.CreatedAt)
	if err != nil {
		return Validation{}, mapDatabaseError(err)
	}
	if err := insertCommandID(ctx, tx, commandID, "validate", actor, idempotencyKey, inputDigest, document.DocumentID, validation.ValidationID, 0, 0, auditID); err != nil {
		return Validation{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Validation{}, mapDatabaseError(err)
	}
	return validation, nil
}

// RecordValidation is retained as an internal compatibility spelling while
// callers move to the explicit publication name.
func (r *Repository) RecordValidation(ctx context.Context, actor Actor, input ValidationInput, idempotencyKey string) (Validation, error) {
	return r.PublishValidation(ctx, actor, input, idempotencyKey)
}

func (r *Repository) Activate(ctx context.Context, actor Actor, input ActivateInput) (Snapshot, error) {
	result, err := database.Retry(ctx, func() (Snapshot, error) {
		return r.activateOnce(ctx, actor, input)
	})
	// The PostgreSQL cause stays inside this package.
	if database.IsTransactionConflict(err) {
		err = ErrConflict
	}
	return result, err
}

func (r *Repository) activateOnce(ctx context.Context, actor Actor, input ActivateInput) (Snapshot, error) {
	if r == nil || r.pool == nil || input.ExpectedGeneration < 1 || !validUUID(input.DocumentID) || input.ValidationID < 1 || !validIdempotency(input.IdempotencyKey) {
		return Snapshot{}, ErrInvalidInput
	}
	actor, ok := normalizeActor(actor)
	if !ok {
		return Snapshot{}, ErrInvalidInput
	}
	inputDigest := digestText("map_runtime.activate", strconv.FormatInt(input.ExpectedGeneration, 10), input.DocumentID, strconv.FormatInt(input.ValidationID, 10))
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return Snapshot{}, fmt.Errorf("begin map activation: %w", err)
	}
	defer rollback(tx)
	if err := requireActorLocked(ctx, tx, actor); err != nil {
		return Snapshot{}, err
	}
	if snapshot, found, err := replayActivation(ctx, tx, actor, input.IdempotencyKey, inputDigest); err != nil {
		return Snapshot{}, err
	} else if found {
		if err := tx.Commit(ctx); err != nil {
			return Snapshot{}, mapDatabaseError(err)
		}
		return snapshot, nil
	}
	var generation int64
	if err := tx.QueryRow(ctx, `SELECT activation_generation FROM carlina.map_runtime_head WHERE singleton FOR UPDATE`).Scan(&generation); err != nil {
		return Snapshot{}, mapDatabaseError(err)
	}
	if generation != input.ExpectedGeneration {
		return Snapshot{}, ErrConflict
	}
	document, err := loadDocument(ctx, tx, input.DocumentID, "FOR SHARE")
	if err != nil {
		return Snapshot{}, err
	}
	validation, err := loadSuccessfulValidation(ctx, tx, document, input.ValidationID)
	if err != nil {
		return Snapshot{}, err
	}
	commandID, err := newUUID(ctx, tx)
	if err != nil {
		return Snapshot{}, err
	}
	auditID, err := insertAudit(ctx, tx, actor, "map_runtime.activated", document.DocumentID)
	if err != nil {
		return Snapshot{}, err
	}
	next := generation + 1
	if err := insertCommandID(ctx, tx, commandID, "activate", actor, input.IdempotencyKey, inputDigest, document.DocumentID, validation.ValidationID, generation, next, auditID); err != nil {
		return Snapshot{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.map_runtime_activations(activation_generation,document_id,document_version,document_digest,validation_id,validation_state,validation_contract,validator_scope_digest,observation_digest,command_id,audit_event_id)
		VALUES ($1,$2::uuid,$3,$4,$5,'succeeded',$6,$7,$8,$9::uuid,$10)`, next, document.DocumentID, document.DocumentVersion, document.DocumentDigest, validation.ValidationID, ValidationContract, validation.ValidatorScopeDigest, validation.ObservationDigest, commandID, auditID); err != nil {
		return Snapshot{}, mapDatabaseError(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.map_runtime_head SET activation_generation=$1,document_id=$2::uuid,document_version=$3,document_digest=$4,validation_id=$5,validator_scope_digest=$6,observation_digest=$7,command_id=$8::uuid WHERE singleton`, next, document.DocumentID, document.DocumentVersion, document.DocumentDigest, validation.ValidationID, validation.ValidatorScopeDigest, validation.ObservationDigest, commandID); err != nil {
		return Snapshot{}, mapDatabaseError(err)
	}
	snapshot := Snapshot{ActivationGeneration: next, Document: document, Validation: validation}
	if err := tx.Commit(ctx); err != nil {
		return Snapshot{}, mapDatabaseError(err)
	}
	return snapshot, nil
}

// SynchronizeInitial records exactly one genesis profile. It is intended for
// setup/migration callers and is deliberately a no-op once any authority has
// been activated, so an installer retry can never overwrite an administrator
// successor.
func (r *Repository) SynchronizeInitial(ctx context.Context, input DocumentInput) (Snapshot, error) {
	result, err := database.Retry(ctx, func() (Snapshot, error) {
		return r.synchronizeInitialOnce(ctx, input)
	})
	// The PostgreSQL cause stays inside this package.
	if database.IsTransactionConflict(err) {
		err = ErrConflict
	}
	return result, err
}

func (r *Repository) synchronizeInitialOnce(ctx context.Context, input DocumentInput) (Snapshot, error) {
	if ctx == nil || r == nil || r.pool == nil || !input.valid() {
		return Snapshot{}, ErrInvalidInput
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return Snapshot{}, fmt.Errorf("begin map genesis: %w", err)
	}
	defer rollback(tx)
	snapshot, err := SynchronizeInitialTx(ctx, tx, input)
	if err != nil {
		return Snapshot{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Snapshot{}, mapDatabaseError(err)
	}
	return snapshot, nil
}

// SynchronizeInitialTx is SynchronizeInitial's transaction-taking form. It
// is used by migration/setup callers while the process-wide migration
// advisory lock is held, so a fresh authority cannot be observed between the
// schema migration and its genesis publication. The caller owns commit and
// rollback of tx.
func SynchronizeInitialTx(ctx context.Context, tx pgx.Tx, input DocumentInput) (Snapshot, error) {
	if ctx == nil || tx == nil || !input.valid() {
		return Snapshot{}, ErrInvalidInput
	}
	digest, _ := DocumentDigest(input)
	var generation int64
	if err := tx.QueryRow(ctx, `SELECT activation_generation FROM carlina.map_runtime_head WHERE singleton FOR UPDATE`).Scan(&generation); err != nil {
		return Snapshot{}, mapDatabaseError(err)
	}
	if generation > 0 {
		snapshot, err := loadSnapshot(ctx, tx, generation)
		if err != nil {
			return Snapshot{}, err
		}
		if generation == 1 && snapshot.Document.DocumentDigest != digest {
			return Snapshot{}, ErrConflict
		}
		return snapshot, nil
	}
	documentID, err := newUUID(ctx, tx)
	if err != nil {
		return Snapshot{}, err
	}
	document, err := insertDocument(ctx, tx, documentID, input, digest, "", "", 0, "")
	if err != nil {
		return Snapshot{}, err
	}
	commandID, err := newUUID(ctx, tx)
	if err != nil {
		return Snapshot{}, err
	}
	if err := insertSynchronizeCommand(ctx, tx, commandID, digest, document.DocumentID); err != nil {
		return Snapshot{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.map_runtime_activations(activation_generation,document_id,document_version,document_digest,command_id) VALUES (1,$1::uuid,$2,$3,$4::uuid)`, document.DocumentID, document.DocumentVersion, document.DocumentDigest, commandID); err != nil {
		return Snapshot{}, mapDatabaseError(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.map_runtime_head SET activation_generation=1,document_id=$1::uuid,document_version=$2,document_digest=$3,command_id=$4::uuid WHERE singleton`, document.DocumentID, document.DocumentVersion, document.DocumentDigest, commandID); err != nil {
		return Snapshot{}, mapDatabaseError(err)
	}
	snapshot := Snapshot{ActivationGeneration: 1, Document: document}
	return snapshot, nil
}

func (r *Repository) Status(ctx context.Context, actor Actor) (Status, error) {
	projection, err := r.AdministratorStatus(ctx, actor)
	return projection.Status, err
}

// AdministratorStatus returns the current authority and at most 64 staged
// candidates from one repeatable-read, read-only administrator transaction.
// The returned projection contains no document or validator digests.
func (r *Repository) AdministratorStatus(ctx context.Context, actor Actor) (AdministratorStatus, error) {
	if ctx == nil || r == nil || r.pool == nil {
		if r == nil || r.pool == nil {
			return AdministratorStatus{}, ErrUnavailable
		}
		return AdministratorStatus{}, ErrInvalidInput
	}
	actor, ok := normalizeActor(actor)
	if !ok {
		return AdministratorStatus{}, ErrInvalidInput
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return AdministratorStatus{}, err
	}
	defer rollback(tx)
	if err := requireActorReadonly(ctx, tx, actor); err != nil {
		return AdministratorStatus{}, err
	}
	snapshot, err := loadCurrentSnapshot(ctx, tx)
	if errors.Is(err, ErrInactive) {
		candidates, candidateErr := loadCandidates(ctx, tx, "")
		if candidateErr != nil {
			return AdministratorStatus{}, candidateErr
		}
		canActivate, candidateErr := hasEligibleCandidate(ctx, tx, "")
		if candidateErr != nil {
			return AdministratorStatus{}, candidateErr
		}
		if err := tx.Commit(ctx); err != nil {
			return AdministratorStatus{}, mapDatabaseError(err)
		}
		return AdministratorStatus{Status: Status{State: "inactive", CanActivate: canActivate}, Candidates: candidates}, nil
	}
	if err != nil {
		return AdministratorStatus{}, err
	}
	candidates, err := loadCandidates(ctx, tx, snapshot.Document.DocumentID)
	if err != nil {
		return AdministratorStatus{}, err
	}
	status := Status{State: "active", ActivationGeneration: snapshot.ActivationGeneration, DocumentID: snapshot.Document.DocumentID, Profile: snapshot.Document.Profile}
	if snapshot.ActivationGeneration == 1 {
		status.ValidationState = "genesis"
	} else {
		status.ValidationID = snapshot.Validation.ValidationID
		status.ValidationState = snapshot.Validation.State
	}
	status.CanActivate, err = hasEligibleCandidate(ctx, tx, snapshot.Document.DocumentID)
	if err != nil {
		return AdministratorStatus{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return AdministratorStatus{}, mapDatabaseError(err)
	}
	return AdministratorStatus{Status: status, Candidates: candidates}, nil
}

func (r *Repository) PublicConfig(ctx context.Context) (PublicConfig, error) {
	if r == nil || r.pool == nil {
		return PublicConfig{}, ErrUnavailable
	}
	snapshot, err := loadCurrentSnapshot(ctx, r.pool)
	if errors.Is(err, ErrInactive) {
		return PublicConfig{}, ErrInactive
	}
	if err != nil {
		return PublicConfig{}, err
	}
	if snapshot.Document.Profile == ProfileDisabled {
		return PublicConfig{Enabled: false, Profile: ProfileDisabled}, nil
	}
	return PublicConfig{Enabled: true, Profile: ProfileOpenVector, OpenVector: cloneOpenVector(snapshot.Document.OpenVector)}, nil
}

// CurrentPublic is the public map-config projection. It is intentionally an
// alias for the older package-local spelling so the route integration has one
// unambiguous authority read.
func (r *Repository) CurrentPublic(ctx context.Context) (PublicConfig, error) {
	return r.PublicConfig(ctx)
}

// Candidates returns at most 64 non-current staged documents. Only the latest
// validation is exposed and governs activation eligibility, preventing an old
// success from silently overriding a later failed revalidation.
func (r *Repository) Candidates(ctx context.Context, actor Actor) ([]Candidate, error) {
	projection, err := r.AdministratorStatus(ctx, actor)
	return projection.Candidates, err
}

// DocumentForValidation reads one immutable document under the current
// administrator/session authority. It is intentionally the only repository
// document read needed by Validator before it performs network validation.
func (r *Repository) DocumentForValidation(ctx context.Context, actor Actor, documentID string) (Document, error) {
	if ctx == nil {
		return Document{}, ErrInvalidInput
	}
	if r == nil || r.pool == nil {
		return Document{}, ErrUnavailable
	}
	if !validUUID(documentID) {
		return Document{}, ErrInvalidInput
	}
	actor, ok := normalizeActor(actor)
	if !ok {
		return Document{}, ErrInvalidInput
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Document{}, safeAuthorityError(err)
	}
	defer rollback(tx)
	if err := requireActorReadonly(ctx, tx, actor); err != nil {
		return Document{}, safeAuthorityError(err)
	}
	document, err := loadDocument(ctx, tx, documentID, "")
	if err != nil {
		return Document{}, safeAuthorityError(err)
	}
	document.OpenVector = cloneOpenVector(document.OpenVector)
	if err := tx.Commit(ctx); err != nil {
		return Document{}, safeAuthorityError(err)
	}
	return document, nil
}

// ReplayValidation returns the durable result for an already-committed
// validation request before the validator performs any remote observation.
// Reusing the same session-scoped key for another command or document remains
// a conflict; callers never receive the stored input or observation digests.
func (r *Repository) ReplayValidation(ctx context.Context, actor Actor, documentID, idempotencyKey string) (Validation, bool, error) {
	if ctx == nil {
		return Validation{}, false, ErrInvalidInput
	}
	if r == nil || r.pool == nil {
		return Validation{}, false, ErrUnavailable
	}
	if !validUUID(documentID) || !validIdempotency(idempotencyKey) {
		return Validation{}, false, ErrInvalidInput
	}
	actor, ok := normalizeActor(actor)
	if !ok {
		return Validation{}, false, ErrInvalidInput
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Validation{}, false, safeAuthorityError(err)
	}
	defer rollback(tx)
	if err := requireActorReadonly(ctx, tx, actor); err != nil {
		return Validation{}, false, safeAuthorityError(err)
	}
	var command, commandDocumentID string
	var validationID *int64
	err = tx.QueryRow(ctx, `SELECT command,document_id::text,validation_id FROM carlina.map_runtime_commands WHERE COALESCE(actor_session_id,actor_user_id)=COALESCE(NULLIF($1,'')::uuid,$2::uuid) AND idempotency_key=$3`, actor.SessionID, actor.UserID, idempotencyKey).Scan(&command, &commandDocumentID, &validationID)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.Commit(ctx); err != nil {
			return Validation{}, false, safeAuthorityError(err)
		}
		return Validation{}, false, nil
	}
	if err != nil {
		return Validation{}, false, safeAuthorityError(err)
	}
	if command != "validate" || commandDocumentID != documentID || validationID == nil || *validationID < 1 {
		return Validation{}, false, ErrConflict
	}
	var validation Validation
	err = tx.QueryRow(ctx, `SELECT validation_id,document_id::text,document_version,document_digest,validation_state,validator_scope_digest,observation_digest,created_at FROM carlina.map_runtime_validations WHERE validation_id=$1`, *validationID).Scan(&validation.ValidationID, &validation.DocumentID, &validation.DocumentVersion, &validation.DocumentDigest, &validation.State, &validation.ValidatorScopeDigest, &validation.ObservationDigest, &validation.CreatedAt)
	if err != nil {
		return Validation{}, false, safeAuthorityError(err)
	}
	expectedObservation, digestErr := ValidationDigest(validation.DocumentDigest, validation.ValidatorScopeDigest, validation.State)
	if digestErr != nil || validation.DocumentID != documentID || validation.DocumentVersion != DocumentVersion || validation.ObservationDigest != expectedObservation {
		return Validation{}, false, ErrUnavailable
	}
	if err := tx.Commit(ctx); err != nil {
		return Validation{}, false, safeAuthorityError(err)
	}
	return validation, true, nil
}

func hasEligibleCandidate(ctx context.Context, q queryer, currentDocumentID string) (bool, error) {
	var eligible bool
	err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.map_runtime_documents d LEFT JOIN LATERAL (SELECT validation_id,validation_state FROM carlina.map_runtime_validations v WHERE v.document_id=d.document_id ORDER BY validation_id DESC LIMIT 1) v ON true WHERE ($1='' OR d.document_id<>$1::uuid) AND NOT EXISTS(SELECT 1 FROM carlina.map_runtime_activations a WHERE a.document_id=d.document_id) AND v.validation_state='succeeded')`, currentDocumentID).Scan(&eligible)
	return eligible, mapDatabaseError(err)
}

func loadCandidates(ctx context.Context, q queryer, currentDocumentID string) ([]Candidate, error) {
	rows, err := q.Query(ctx, `SELECT d.document_id::text,d.document_version,d.document_digest,d.profile,d.style_path,d.attribution,d.attribution_url,d.center_longitude,d.center_latitude,d.initial_zoom,d.bounds_west,d.bounds_south,d.bounds_east,d.bounds_north,d.min_zoom,d.max_zoom,COALESCE(v.validation_id,0),COALESCE(v.validation_state,'') FROM carlina.map_runtime_documents d LEFT JOIN LATERAL (SELECT validation_id,validation_state FROM carlina.map_runtime_validations v WHERE v.document_id=d.document_id ORDER BY validation_id DESC LIMIT 1) v ON true WHERE ($1='' OR d.document_id<>$1::uuid) AND NOT EXISTS(SELECT 1 FROM carlina.map_runtime_activations a WHERE a.document_id=d.document_id) ORDER BY d.created_at DESC,d.document_id DESC LIMIT 64`, currentDocumentID)
	if err != nil {
		return nil, mapDatabaseError(err)
	}
	defer rows.Close()
	items := make([]Candidate, 0)
	for rows.Next() {
		var d Document
		var candidate Candidate
		var style, attr, attrURL *string
		var lon, lat, zoom, bw, bs, be, bn, min, max *float64
		if err := rows.Scan(&d.DocumentID, &d.DocumentVersion, &d.DocumentDigest, &d.Profile, &style, &attr, &attrURL, &lon, &lat, &zoom, &bw, &bs, &be, &bn, &min, &max, &candidate.ValidationID, &candidate.ValidationState); err != nil {
			return nil, mapDatabaseError(err)
		}
		if !candidateDocument(&d, style, attr, attrURL, lon, lat, zoom, bw, bs, be, bn, min, max) {
			return nil, ErrUnavailable
		}
		candidate.DocumentID, candidate.Profile = d.DocumentID, d.Profile
		candidate.OpenVector = cloneOpenVector(d.OpenVector)
		candidate.ActivationAllowed = candidate.ValidationState == "succeeded" && candidate.ValidationID > 0
		items = append(items, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, mapDatabaseError(err)
	}
	return items, nil
}

type queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

const snapshotColumns = `a.activation_generation,d.document_id::text,d.document_version,d.document_digest,d.profile,d.style_path,d.attribution,d.attribution_url,d.center_longitude,d.center_latitude,d.initial_zoom,d.bounds_west,d.bounds_south,d.bounds_east,d.bounds_north,d.min_zoom,d.max_zoom,v.validation_id,v.document_id::text,v.document_version,v.document_digest,v.validation_state,v.validator_scope_digest,v.observation_digest`

func loadCurrentSnapshot(ctx context.Context, q queryer) (Snapshot, error) {
	row := q.QueryRow(ctx, `SELECT `+snapshotColumns+` FROM carlina.map_runtime_head h JOIN carlina.map_runtime_activations a ON a.activation_generation=h.activation_generation AND a.document_id=h.document_id AND a.document_version=h.document_version AND a.document_digest=h.document_digest AND a.validation_id IS NOT DISTINCT FROM h.validation_id AND a.validator_scope_digest IS NOT DISTINCT FROM h.validator_scope_digest AND a.observation_digest IS NOT DISTINCT FROM h.observation_digest AND a.command_id=h.command_id JOIN carlina.map_runtime_documents d ON d.document_id=a.document_id AND d.document_version=a.document_version AND d.document_digest=a.document_digest LEFT JOIN carlina.map_runtime_validations v ON v.validation_id=a.validation_id AND v.document_id=d.document_id AND v.document_version=d.document_version AND v.document_digest=d.document_digest AND v.validation_state='succeeded' AND v.validator_scope_digest=a.validator_scope_digest AND v.observation_digest=a.observation_digest WHERE h.singleton`)
	return scanSnapshot(row, true)
}

// loadSnapshot reads immutable historical activation N, which intentionally
// remains available after the live head advances to a successor.
func loadSnapshot(ctx context.Context, q queryer, generation int64) (Snapshot, error) {
	row := q.QueryRow(ctx, `SELECT `+snapshotColumns+` FROM carlina.map_runtime_activations a JOIN carlina.map_runtime_documents d ON d.document_id=a.document_id AND d.document_version=a.document_version AND d.document_digest=a.document_digest LEFT JOIN carlina.map_runtime_validations v ON v.validation_id=a.validation_id AND v.document_id=d.document_id AND v.document_version=d.document_version AND v.document_digest=d.document_digest AND v.validation_state='succeeded' AND v.validator_scope_digest=a.validator_scope_digest AND v.observation_digest=a.observation_digest WHERE a.activation_generation=$1`, generation)
	return scanSnapshot(row, false)
}

func scanSnapshot(row pgx.Row, current bool) (Snapshot, error) {
	var s Snapshot
	var style, attr, attrURL *string
	var lon, lat, zoom, bw, bs, be, bn, min, max *float64
	var validationID *int64
	var validationDocumentID, validationDocumentDigest, validationState, validationScope, observation *string
	var validationDocumentVersion *int
	err := row.Scan(&s.ActivationGeneration, &s.Document.DocumentID, &s.Document.DocumentVersion, &s.Document.DocumentDigest, &s.Document.Profile, &style, &attr, &attrURL, &lon, &lat, &zoom, &bw, &bs, &be, &bn, &min, &max, &validationID, &validationDocumentID, &validationDocumentVersion, &validationDocumentDigest, &validationState, &validationScope, &observation)
	if errors.Is(err, pgx.ErrNoRows) {
		if current {
			return Snapshot{}, ErrInactive
		}
		return Snapshot{}, ErrUnavailable
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("read map runtime head: %w", err)
	}
	if s.ActivationGeneration < 1 || !validUUID(s.Document.DocumentID) || !validDigest(s.Document.DocumentDigest) || s.Document.DocumentVersion != DocumentVersion {
		return Snapshot{}, ErrUnavailable
	}
	if s.ActivationGeneration == 1 {
		if validationID != nil || validationDocumentID != nil || validationDocumentVersion != nil || validationDocumentDigest != nil || validationState != nil || validationScope != nil || observation != nil {
			return Snapshot{}, ErrUnavailable
		}
	} else {
		if validationID == nil || validationDocumentID == nil || validationDocumentVersion == nil || validationDocumentDigest == nil || validationState == nil || validationScope == nil || observation == nil || *validationID < 1 || *validationDocumentID != s.Document.DocumentID || *validationDocumentDigest != s.Document.DocumentDigest || *validationDocumentVersion != DocumentVersion || *validationState != "succeeded" || !validDigest(*validationScope) || !validDigest(*observation) {
			return Snapshot{}, ErrUnavailable
		}
		s.Validation = Validation{ValidationID: *validationID, DocumentID: *validationDocumentID, DocumentVersion: *validationDocumentVersion, DocumentDigest: *validationDocumentDigest, State: *validationState, ValidatorScopeDigest: *validationScope, ObservationDigest: *observation}
	}
	if s.Document.Profile == ProfileDisabled {
		if style != nil || attr != nil {
			return Snapshot{}, ErrUnavailable
		}
		calculated, _ := DocumentDigest(DocumentInput{Profile: ProfileDisabled})
		if calculated != s.Document.DocumentDigest || (s.ActivationGeneration > 1 && mustValidationDigest(calculated, s.Validation.ValidatorScopeDigest, s.Validation.State) != s.Validation.ObservationDigest) {
			return Snapshot{}, ErrUnavailable
		}
		return s, nil
	}
	if s.Document.Profile != ProfileOpenVector || style == nil || attr == nil || lon == nil || lat == nil || zoom == nil {
		return Snapshot{}, ErrUnavailable
	}
	p := &config.OpenVectorMapConfig{StylePath: *style, Attribution: *attr, AttributionURL: stringValue(attrURL), Center: [2]float64{*lon, *lat}, InitialZoom: *zoom}
	if bw != nil || bs != nil || be != nil || bn != nil {
		if bw == nil || bs == nil || be == nil || bn == nil {
			return Snapshot{}, ErrUnavailable
		}
		p.Bounds = &[4]float64{*bw, *bs, *be, *bn}
	}
	if min != nil {
		v := *min
		p.MinZoom = &v
	}
	if max != nil {
		v := *max
		p.MaxZoom = &v
	}
	if p.Validate() != nil {
		return Snapshot{}, ErrUnavailable
	}
	calculated, _ := DocumentDigest(DocumentInput{Profile: ProfileOpenVector, OpenVector: p})
	if calculated != s.Document.DocumentDigest || (s.ActivationGeneration > 1 && mustValidationDigest(calculated, s.Validation.ValidatorScopeDigest, s.Validation.State) != s.Validation.ObservationDigest) {
		return Snapshot{}, ErrUnavailable
	}
	s.Document.OpenVector = p
	return s, nil
}

func loadDocument(ctx context.Context, tx pgx.Tx, id, lock string) (Document, error) {
	d, found, err := loadDocumentWhere(ctx, tx, `document_id=$1::uuid`, lock, id)
	if err != nil {
		return Document{}, err
	}
	if !found {
		return Document{}, ErrConflict
	}
	return d, nil
}
func loadDocumentByDigest(ctx context.Context, tx pgx.Tx, digest, lock string) (Document, bool, error) {
	return loadDocumentWhere(ctx, tx, `document_digest=$1`, lock, digest)
}
func loadDocumentWhere(ctx context.Context, tx pgx.Tx, where, lock, arg string) (Document, bool, error) {
	var d Document
	var style, attr, attrURL *string
	var lon, lat, zoom, bw, bs, be, bn, min, max *float64
	err := tx.QueryRow(ctx, `SELECT document_id::text,document_version,document_digest,profile,style_path,attribution,attribution_url,center_longitude,center_latitude,initial_zoom,bounds_west,bounds_south,bounds_east,bounds_north,min_zoom,max_zoom,created_at FROM carlina.map_runtime_documents WHERE `+where+` `+lock, arg).Scan(&d.DocumentID, &d.DocumentVersion, &d.DocumentDigest, &d.Profile, &style, &attr, &attrURL, &lon, &lat, &zoom, &bw, &bs, &be, &bn, &min, &max, &d.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Document{}, false, nil
	}
	if err != nil {
		return Document{}, false, fmt.Errorf("read map document: %w", err)
	}
	if d.Profile == ProfileOpenVector && style != nil && attr != nil && lon != nil && lat != nil && zoom != nil {
		p := &config.OpenVectorMapConfig{StylePath: *style, Attribution: *attr, AttributionURL: stringValue(attrURL), Center: [2]float64{*lon, *lat}, InitialZoom: *zoom}
		if bw != nil && bs != nil && be != nil && bn != nil {
			p.Bounds = &[4]float64{*bw, *bs, *be, *bn}
		}
		if min != nil {
			v := *min
			p.MinZoom = &v
		}
		if max != nil {
			v := *max
			p.MaxZoom = &v
		}
		d.OpenVector = p
	}
	calculated, err := DocumentDigest(DocumentInput{Profile: d.Profile, OpenVector: d.OpenVector})
	if err != nil || calculated != d.DocumentDigest {
		return Document{}, false, ErrUnavailable
	}
	return d, true, nil
}

func candidateDocument(d *Document, style, attr, attrURL *string, lon, lat, zoom, bw, bs, be, bn, min, max *float64) bool {
	if d == nil || d.DocumentVersion != DocumentVersion || !validUUID(d.DocumentID) || !validDigest(d.DocumentDigest) {
		return false
	}
	if d.Profile == ProfileDisabled {
		digest, err := DocumentDigest(DocumentInput{Profile: ProfileDisabled})
		return style == nil && attr == nil && err == nil && digest == d.DocumentDigest
	}
	if d.Profile != ProfileOpenVector || style == nil || attr == nil || lon == nil || lat == nil || zoom == nil {
		return false
	}
	p := &config.OpenVectorMapConfig{StylePath: *style, Attribution: *attr, AttributionURL: stringValue(attrURL), Center: [2]float64{*lon, *lat}, InitialZoom: *zoom}
	if bw != nil || bs != nil || be != nil || bn != nil {
		if bw == nil || bs == nil || be == nil || bn == nil {
			return false
		}
		p.Bounds = &[4]float64{*bw, *bs, *be, *bn}
	}
	if min != nil {
		value := *min
		p.MinZoom = &value
	}
	if max != nil {
		value := *max
		p.MaxZoom = &value
	}
	digest, err := DocumentDigest(DocumentInput{Profile: ProfileOpenVector, OpenVector: p})
	if err != nil || digest != d.DocumentDigest {
		return false
	}
	d.OpenVector = p
	return true
}

func loadSuccessfulValidation(ctx context.Context, tx pgx.Tx, d Document, id int64) (Validation, error) {
	var v Validation
	err := tx.QueryRow(ctx, `SELECT validation_id,document_id::text,document_version,document_digest,validation_state,validator_scope_digest,observation_digest,created_at FROM carlina.map_runtime_validations WHERE validation_id=$1 AND document_id=$2::uuid AND validation_state='succeeded' FOR SHARE`, id, d.DocumentID).Scan(&v.ValidationID, &v.DocumentID, &v.DocumentVersion, &v.DocumentDigest, &v.State, &v.ValidatorScopeDigest, &v.ObservationDigest, &v.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Validation{}, ErrConflict
	}
	if err != nil {
		return Validation{}, err
	}
	expect, _ := ValidationDigest(d.DocumentDigest, v.ValidatorScopeDigest, v.State)
	if v.DocumentVersion != d.DocumentVersion || v.DocumentDigest != d.DocumentDigest || v.ObservationDigest != expect {
		return Validation{}, ErrUnavailable
	}
	return v, nil
}

func insertDocument(ctx context.Context, tx pgx.Tx, id string, input DocumentInput, digest, user, session string, audit int64, commandID string) (Document, error) {
	p := input.OpenVector
	var style, attr, attrURL any
	var lon, lat, zoom, bw, bs, be, bn, min, max any
	if p != nil {
		style, attr, attrURL = p.StylePath, p.Attribution, nullString(p.AttributionURL)
		lon, lat, zoom = p.Center[0], p.Center[1], p.InitialZoom
		if p.Bounds != nil {
			bw, bs, be, bn = p.Bounds[0], p.Bounds[1], p.Bounds[2], p.Bounds[3]
		}
		if p.MinZoom != nil {
			min = *p.MinZoom
		}
		if p.MaxZoom != nil {
			max = *p.MaxZoom
		}
	}
	var d Document
	err := tx.QueryRow(ctx, `INSERT INTO carlina.map_runtime_documents(document_id,document_version,profile,document_digest,style_path,attribution,attribution_url,center_longitude,center_latitude,initial_zoom,bounds_west,bounds_south,bounds_east,bounds_north,min_zoom,max_zoom,created_by,actor_session_id,audit_event_id,command_id) VALUES ($1::uuid,1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,NULLIF($16,'')::uuid,NULLIF($17,'')::uuid,NULLIF($18,0),NULLIF($19,'')::uuid) RETURNING document_id::text,document_version,document_digest,profile,created_at`, id, input.Profile, digest, style, attr, attrURL, lon, lat, zoom, bw, bs, be, bn, min, max, user, session, audit, commandID).Scan(&d.DocumentID, &d.DocumentVersion, &d.DocumentDigest, &d.Profile, &d.CreatedAt)
	if err != nil {
		return Document{}, mapDatabaseError(err)
	}
	d.OpenVector = cloneOpenVector(p)
	return d, nil
}

func replayDocument(ctx context.Context, tx pgx.Tx, a Actor, key, command, digest string) (Document, bool, error) {
	var id, gotCommand, gotDigest string
	err := tx.QueryRow(ctx, `SELECT command, input_digest, document_id::text FROM carlina.map_runtime_commands WHERE COALESCE(actor_session_id,actor_user_id)=COALESCE(NULLIF($1,'')::uuid,$2::uuid) AND idempotency_key=$3 FOR SHARE`, a.SessionID, a.UserID, key).Scan(&gotCommand, &gotDigest, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Document{}, false, nil
	}
	if err != nil {
		return Document{}, false, err
	}
	if gotCommand != command || gotDigest != digest {
		return Document{}, false, ErrConflict
	}
	d, err := loadDocument(ctx, tx, id, "FOR SHARE")
	return d, true, err
}
func replayValidation(ctx context.Context, tx pgx.Tx, a Actor, key, digest string) (Validation, bool, error) {
	var id int64
	var command, got string
	err := tx.QueryRow(ctx, `SELECT command,input_digest,validation_id FROM carlina.map_runtime_commands WHERE COALESCE(actor_session_id,actor_user_id)=COALESCE(NULLIF($1,'')::uuid,$2::uuid) AND idempotency_key=$3 FOR SHARE`, a.SessionID, a.UserID, key).Scan(&command, &got, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Validation{}, false, nil
	}
	if err != nil {
		return Validation{}, false, err
	}
	if command != "validate" || got != digest {
		return Validation{}, false, ErrConflict
	}
	var v Validation
	err = tx.QueryRow(ctx, `SELECT validation_id,document_id::text,document_version,document_digest,validation_state,validator_scope_digest,observation_digest,created_at FROM carlina.map_runtime_validations WHERE validation_id=$1`, id).Scan(&v.ValidationID, &v.DocumentID, &v.DocumentVersion, &v.DocumentDigest, &v.State, &v.ValidatorScopeDigest, &v.ObservationDigest, &v.CreatedAt)
	return v, true, err
}
func replayActivation(ctx context.Context, tx pgx.Tx, a Actor, key, digest string) (Snapshot, bool, error) {
	var command, got string
	var gen int64
	err := tx.QueryRow(ctx, `SELECT command,input_digest,result_generation FROM carlina.map_runtime_commands WHERE COALESCE(actor_session_id,actor_user_id)=COALESCE(NULLIF($1,'')::uuid,$2::uuid) AND idempotency_key=$3 FOR SHARE`, a.SessionID, a.UserID, key).Scan(&command, &got, &gen)
	if errors.Is(err, pgx.ErrNoRows) {
		return Snapshot{}, false, nil
	}
	if err != nil {
		return Snapshot{}, false, err
	}
	if command != "activate" || got != digest {
		return Snapshot{}, false, ErrConflict
	}
	s, err := loadSnapshot(ctx, tx, gen)
	return s, true, err
}

func insertCommandID(ctx context.Context, tx pgx.Tx, id, command string, a Actor, key, digest, doc string, validation, expected, result, audit int64) error {
	_, err := tx.Exec(ctx, `INSERT INTO carlina.map_runtime_commands(command_id,command,actor_user_id,actor_session_id,request_id,idempotency_key,input_digest,document_id,validation_id,expected_generation,result_generation,audit_event_id) VALUES($1::uuid,$2,$3::uuid,$4::uuid,$5,$6,$7,$8::uuid,CASE WHEN $2 IN ('validate','activate') THEN $9::bigint ELSE NULL END,CASE WHEN $2='activate' THEN $10::bigint ELSE NULL END,CASE WHEN $2='activate' THEN $11::bigint ELSE NULL END,$12)`, id, command, a.UserID, a.SessionID, a.RequestID, key, digest, doc, validation, expected, result, audit)
	return mapDatabaseError(err)
}
func insertSynchronizeCommand(ctx context.Context, tx pgx.Tx, id, digest, doc string) error {
	_, err := tx.Exec(ctx, `INSERT INTO carlina.map_runtime_commands(command_id,command,input_digest,document_id,expected_generation,result_generation) VALUES($1::uuid,'synchronize',$2,$3::uuid,0,1)`, id, digest, doc)
	return mapDatabaseError(err)
}
func newUUID(ctx context.Context, tx pgx.Tx) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id)
	return id, err
}
func requireActorLocked(ctx context.Context, tx pgx.Tx, a Actor) error {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id WHERE s.session_id=$1::uuid AND s.user_id=$2::uuid AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND u.system_role='admin' FOR SHARE OF s,u)`, a.SessionID, a.UserID).Scan(&ok)
	if err != nil {
		return mapDatabaseError(err)
	}
	if !ok {
		return ErrForbidden
	}
	return nil
}
func requireActorReadonly(ctx context.Context, tx pgx.Tx, a Actor) error {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id WHERE s.session_id=$1::uuid AND s.user_id=$2::uuid AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND u.system_role='admin')`, a.SessionID, a.UserID).Scan(&ok)
	if err != nil {
		return mapDatabaseError(err)
	}
	if !ok {
		return ErrForbidden
	}
	return nil
}
func insertAudit(ctx context.Context, tx pgx.Tx, a Actor, event, subject string) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,NULLIF($2,'')::uuid,$3,'installation_map_runtime',$4,'success',NULLIF($5,''),'{}'::jsonb) RETURNING event_id`, a.UserID, a.SessionID, event, subject, a.RequestID).Scan(&id)
	return id, err
}
func normalizeActor(a Actor) (Actor, bool) {
	a.UserID = strings.ToLower(strings.TrimSpace(a.UserID))
	a.SessionID = strings.ToLower(strings.TrimSpace(a.SessionID))
	a.RequestID = strings.TrimSpace(a.RequestID)
	return a, validUUID(a.UserID) && validUUID(a.SessionID) && a.RequestID != "" && utf8.ValidString(a.RequestID) && len([]rune(a.RequestID)) <= 128 && !strings.ContainsAny(a.RequestID, "\r\n\t")
}
func validIdempotency(v string) bool {
	v = strings.TrimSpace(v)
	return v != "" && utf8.ValidString(v) && len([]rune(v)) <= 512 && !strings.ContainsAny(v, "\r\n\t")
}
func digestText(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])
}

// floatText is the network-order IEEE-754 bit pattern used by PostgreSQL's
// float8send. It deliberately avoids GUC-dependent display formatting.
func floatText(v float64) string { return fmt.Sprintf("%016x", math.Float64bits(v)) }
func optionalFloatText(v *float64) string {
	if v == nil {
		return ""
	}
	return floatText(*v)
}
func boundsText(v *[4]float64) string {
	if v == nil {
		return ""
	}
	return floatText(v[0]) + "," + floatText(v[1]) + "," + floatText(v[2]) + "," + floatText(v[3])
}
func mustValidationDigest(documentDigest, scopeDigest, state string) string {
	digest, _ := ValidationDigest(documentDigest, scopeDigest, state)
	return digest
}
func cloneOpenVector(v *config.OpenVectorMapConfig) *config.OpenVectorMapConfig {
	if v == nil {
		return nil
	}
	copy := *v
	if v.Bounds != nil {
		x := *v.Bounds
		copy.Bounds = &x
	}
	if v.MinZoom != nil {
		x := *v.MinZoom
		copy.MinZoom = &x
	}
	if v.MaxZoom != nil {
		x := *v.MaxZoom
		copy.MaxZoom = &x
	}
	return &copy
}
func stringValue(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}
func nullString(v string) any {
	if v == "" {
		return nil
	}
	return v
}
func rollback(tx pgx.Tx) { _ = tx.Rollback(context.Background()) }
func mapDatabaseError(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "23505":
			return ErrConflict
		case "40001", "40P01":
			// The cause stays in the chain, so that Retry can see it.
			return fmt.Errorf("%w: %w", ErrConflict, err)
		case "23503", "23514", "22001", "22P02", "55000":
			return ErrInvalidInput
		}
	}
	return err
}

// safeAuthorityError keeps database driver details out of the validator's
// document-read boundary while preserving caller cancellation and the
// package's stable domain errors.
func safeAuthorityError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	for _, stable := range []error{ErrInvalidInput, ErrForbidden, ErrConflict, ErrInactive, ErrUnavailable} {
		if errors.Is(err, stable) {
			return stable
		}
	}
	return ErrUnavailable
}
