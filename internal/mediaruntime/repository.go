package mediaruntime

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
	"github.com/jackc/pgx/v5/pgxpool"
)

// Repository owns the media-runtime authority transaction boundaries. It does
// not run media doctor; callers first normalize a release-suite outcome into
// CapabilityFacts and this repository records only that closed vocabulary.
type Repository struct{ pool *pgxpool.Pool }

func NewRepository(pool *pgxpool.Pool) (*Repository, error) {
	if pool == nil {
		return nil, ErrInvalidInput
	}
	return &Repository{pool: pool}, nil
}

func ProfileDigest(input ProfileInput) (string, error) {
	if !input.valid() {
		return "", ErrInvalidInput
	}
	limits := input.Limits
	return digestText("carlina.media-runtime-profile.v2", input.MediaStackIdentity,
		fmt.Sprint(limits.MaximumInspectionSourceBytes), fmt.Sprint(limits.MaximumSourcePixels),
		fmt.Sprint(limits.MaximumSourceDimension), fmt.Sprint(limits.MaximumDerivativeBytes),
		fmt.Sprint(limits.MaximumDecodeBytes), fmt.Sprint(limits.MaximumActiveMediaJobs),
		fmt.Sprint(limits.MaximumNativeThreadsPerJob),
		fmt.Sprint(InspectionDecodeReservationBytes)), nil
}

func CapabilityDigest(profileDigest, stackIdentity, artifactDigest string, facts CapabilityFacts) (string, error) {
	if !validDigest(profileDigest) || !identityPattern.MatchString(stackIdentity) ||
		(artifactDigest != "" && !validDigest(artifactDigest)) {
		return "", ErrInvalidInput
	}
	return digestText("carlina.media-runtime-capabilities.v3", profileDigest, stackIdentity, ValidationContract, artifactDigest,
		boolText(facts.ReleaseSuiteSuccess), boolText(facts.JPEGQualified), boolText(facts.WebPQualified),
		boolText(facts.AVIFQualified), boolText(facts.JPEGXLQualified), boolText(facts.ICCQualified), boolText(facts.RAWQualified)), nil
}

func digestText(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])
}

func boolText(value bool) string {
	if value {
		return "1"
	}
	return "0"
}

func (repository *Repository) StageProfile(ctx context.Context, actor Actor, input ProfileInput) (Profile, error) {
	if repository == nil || repository.pool == nil || !input.valid() {
		return Profile{}, ErrInvalidInput
	}
	actor, ok := normalizeActor(actor)
	if !ok {
		return Profile{}, ErrInvalidInput
	}
	digest, _ := ProfileDigest(input)
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Profile{}, fmt.Errorf("begin media runtime profile: %w", err)
	}
	defer rollback(transaction)
	if err := requireActorLocked(ctx, transaction, actor); err != nil {
		return Profile{}, err
	}
	if existing, found, err := loadProfileByDigest(ctx, transaction, digest); err != nil {
		return Profile{}, err
	} else if found {
		if existing.MediaStackIdentity != input.MediaStackIdentity || existing.Limits != input.Limits {
			return Profile{}, ErrUnavailable
		}
		if err := transaction.Commit(ctx); err != nil {
			return Profile{}, mapDatabaseError(err)
		}
		return existing, nil
	}
	var profileID string
	if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&profileID); err != nil {
		return Profile{}, fmt.Errorf("allocate media runtime profile: %w", err)
	}
	auditID, err := insertAudit(ctx, transaction, actor, "media_runtime.profile_staged", profileID)
	if err != nil {
		return Profile{}, err
	}
	limits := input.Limits
	var createdAt Profile
	err = transaction.QueryRow(ctx, `
		INSERT INTO carlina.media_runtime_profiles
			(profile_id, profile_version, profile_digest, media_stack_identity,
			 maximum_inspection_source_bytes, maximum_source_pixels, maximum_source_dimension,
			 maximum_derivative_bytes, maximum_decode_bytes, maximum_active_media_jobs,
			 maximum_native_threads_per_job, inspection_decode_reservation_bytes,
			 created_by, actor_session_id, audit_event_id)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13::uuid, NULLIF($14, '')::uuid, $15)
		RETURNING profile_id::text, profile_version, profile_digest, media_stack_identity,
			maximum_inspection_source_bytes, maximum_source_pixels, maximum_source_dimension,
			maximum_derivative_bytes, maximum_decode_bytes, maximum_active_media_jobs,
			maximum_native_threads_per_job, created_at`,
		profileID, ProfileVersion, digest, input.MediaStackIdentity, limits.MaximumInspectionSourceBytes, limits.MaximumSourcePixels,
		limits.MaximumSourceDimension, limits.MaximumDerivativeBytes, limits.MaximumDecodeBytes,
		limits.MaximumActiveMediaJobs, limits.MaximumNativeThreadsPerJob, InspectionDecodeReservationBytes,
		actor.UserID, actor.SessionID, auditID,
	).Scan(&createdAt.ProfileID, &createdAt.ProfileVersion, &createdAt.ProfileDigest, &createdAt.MediaStackIdentity,
		&createdAt.Limits.MaximumInspectionSourceBytes, &createdAt.Limits.MaximumSourcePixels,
		&createdAt.Limits.MaximumSourceDimension, &createdAt.Limits.MaximumDerivativeBytes,
		&createdAt.Limits.MaximumDecodeBytes, &createdAt.Limits.MaximumActiveMediaJobs,
		&createdAt.Limits.MaximumNativeThreadsPerJob, &createdAt.CreatedAt)
	if err != nil {
		return Profile{}, mapDatabaseError(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return Profile{}, mapDatabaseError(err)
	}
	return createdAt, nil
}

func (repository *Repository) RecordValidation(ctx context.Context, actor Actor, input ValidationInput) (Validation, error) {
	if repository == nil || repository.pool == nil || !input.valid() {
		return Validation{}, ErrInvalidInput
	}
	actor, ok := normalizeActor(actor)
	if !ok {
		return Validation{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Validation{}, fmt.Errorf("begin media runtime validation: %w", err)
	}
	defer rollback(transaction)
	if err := requireActorLocked(ctx, transaction, actor); err != nil {
		return Validation{}, err
	}
	profile, err := loadProfile(ctx, transaction, input.ProfileID, "FOR SHARE")
	if err != nil {
		return Validation{}, err
	}
	if profile.MediaStackIdentity != input.ExpectedMediaStackIdentity {
		return Validation{}, ErrConflict
	}
	if profile.ProfileVersion != ProfileVersion || !profile.Limits.valid() {
		return Validation{}, ErrUnavailable
	}
	capabilityDigest, _ := CapabilityDigest(profile.ProfileDigest, profile.MediaStackIdentity, input.ArtifactDigest, input.Facts)
	var validationID int64
	if err := transaction.QueryRow(ctx, `SELECT nextval(pg_get_serial_sequence('carlina.media_runtime_validations', 'validation_id'))`).Scan(&validationID); err != nil {
		return Validation{}, fmt.Errorf("allocate media runtime validation: %w", err)
	}
	auditID, err := insertAudit(ctx, transaction, actor, "media_runtime.validation_recorded", profile.ProfileID)
	if err != nil {
		return Validation{}, err
	}
	validation := Validation{}
	err = transaction.QueryRow(ctx, `
		INSERT INTO carlina.media_runtime_validations
			(validation_id, profile_id, profile_version, profile_digest, expected_media_stack_identity,
			 status, validation_contract, artifact_digest, capability_digest, release_suite_success, jpeg_qualified,
			 webp_qualified, avif_qualified, jpeg_xl_qualified, icc_qualified, raw_qualified,
			 created_by, actor_session_id, audit_event_id)
		OVERRIDING SYSTEM VALUE
		VALUES ($1, $2::uuid, $3, $4, $5, $6, $7, NULLIF($8, ''), $9, $10, $11, $12, $13, $14, $15, $16,
			$17::uuid, NULLIF($18, '')::uuid, $19)
		RETURNING validation_id, profile_id::text, profile_version, profile_digest, status,
			validation_contract, expected_media_stack_identity, COALESCE(artifact_digest, ''), capability_digest, release_suite_success,
			jpeg_qualified, webp_qualified, avif_qualified, jpeg_xl_qualified, icc_qualified, raw_qualified, created_at`,
		validationID, profile.ProfileID, profile.ProfileVersion, profile.ProfileDigest, profile.MediaStackIdentity,
		input.Status, ValidationContract, input.ArtifactDigest, capabilityDigest, input.Facts.ReleaseSuiteSuccess, input.Facts.JPEGQualified,
		input.Facts.WebPQualified, input.Facts.AVIFQualified, input.Facts.JPEGXLQualified, input.Facts.ICCQualified,
		input.Facts.RAWQualified, actor.UserID, actor.SessionID, auditID,
	).Scan(&validation.ValidationID, &validation.ProfileID, &validation.ProfileVersion, &validation.ProfileDigest,
		&validation.Status, &validation.ValidationContract, &validation.MediaStackIdentity, &validation.ArtifactDigest, &validation.CapabilityDigest,
		&validation.Facts.ReleaseSuiteSuccess, &validation.Facts.JPEGQualified, &validation.Facts.WebPQualified,
		&validation.Facts.AVIFQualified, &validation.Facts.JPEGXLQualified, &validation.Facts.ICCQualified,
		&validation.Facts.RAWQualified, &validation.CreatedAt)
	if err != nil {
		return Validation{}, mapDatabaseError(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return Validation{}, mapDatabaseError(err)
	}
	return validation, nil
}

func (repository *Repository) Activate(ctx context.Context, actor Actor, input ActivateInput) (Snapshot, error) {
	if repository == nil || repository.pool == nil || input.ExpectedGeneration < 0 || !validUUID(input.ProfileID) ||
		input.ValidationID < 1 || !validReason(input.Reason) {
		return Snapshot{}, ErrInvalidInput
	}
	actor, ok := normalizeActor(actor)
	if !ok {
		return Snapshot{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Snapshot{}, fmt.Errorf("begin media runtime activation: %w", err)
	}
	defer rollback(transaction)
	var currentGeneration int64
	if err := transaction.QueryRow(ctx, `SELECT media_runtime_activation_generation FROM carlina.installation WHERE singleton FOR UPDATE`).Scan(&currentGeneration); err != nil {
		return Snapshot{}, fmt.Errorf("lock media runtime installation: %w", err)
	}
	if currentGeneration != input.ExpectedGeneration {
		return Snapshot{}, ErrConflict
	}
	profile, validation, err := loadSuccessfulValidation(ctx, transaction, input.ProfileID, input.ValidationID)
	if err != nil {
		return Snapshot{}, err
	}
	if err := requireActorLocked(ctx, transaction, actor); err != nil {
		return Snapshot{}, err
	}
	auditID, err := insertAudit(ctx, transaction, actor, "media_runtime.activated", profile.ProfileID)
	if err != nil {
		return Snapshot{}, err
	}
	nextGeneration := currentGeneration + 1
	if _, err = transaction.Exec(ctx, `
		INSERT INTO carlina.media_runtime_activations
			(activation_generation, validation_id, validation_status, profile_id, profile_version,
			 profile_digest, capability_digest, actor_user_id, actor_session_id, audit_event_id, reason)
		VALUES ($1, $2, 'ok', $3::uuid, $4, $5, $6, $7::uuid, NULLIF($8, '')::uuid, $9, NULLIF($10, ''))`,
		nextGeneration, validation.ValidationID, profile.ProfileID, profile.ProfileVersion, profile.ProfileDigest,
		validation.CapabilityDigest, actor.UserID, actor.SessionID, auditID, strings.TrimSpace(input.Reason)); err != nil {
		return Snapshot{}, mapDatabaseError(err)
	}
	if _, err = transaction.Exec(ctx, `
		UPDATE carlina.installation
		SET media_runtime_activation_generation=$1, media_runtime_profile_id=$2::uuid,
			media_runtime_profile_version=$3, media_runtime_profile_digest=$4,
			media_runtime_validation_id=$5, media_runtime_capability_digest=$6
		WHERE singleton`, nextGeneration, profile.ProfileID, profile.ProfileVersion, profile.ProfileDigest,
		validation.ValidationID, validation.CapabilityDigest); err != nil {
		return Snapshot{}, mapDatabaseError(err)
	}
	snapshot := Snapshot{ActivationGeneration: nextGeneration, Profile: profile, ValidationID: validation.ValidationID,
		ValidationContract: validation.ValidationContract, ArtifactDigest: validation.ArtifactDigest,
		CapabilityDigest: validation.CapabilityDigest, Facts: validation.Facts}
	if err := transaction.Commit(ctx); err != nil {
		return Snapshot{}, mapDatabaseError(err)
	}
	return snapshot, nil
}

func (repository *Repository) Status(ctx context.Context) (Status, error) {
	if repository == nil || repository.pool == nil {
		return Status{}, ErrUnavailable
	}
	var generation int64
	err := repository.pool.QueryRow(ctx, `SELECT media_runtime_activation_generation FROM carlina.installation WHERE singleton`).Scan(&generation)
	if err != nil {
		return Status{}, fmt.Errorf("read media runtime status: %w", err)
	}
	if generation == 0 {
		return Status{State: "inactive", RestartRequired: true}, nil
	}
	snapshot, err := repository.resolve(ctx, "")
	if err != nil {
		return Status{}, err
	}
	limits, capabilities := snapshot.Profile.Limits, snapshot.Facts
	return Status{State: "active", ActivationGeneration: snapshot.ActivationGeneration,
		ValidationContract: snapshot.ValidationContract, Limits: &limits,
		Capabilities: &capabilities, RestartRequired: true}, nil
}

func (repository *Repository) ResolveActive(ctx context.Context) (Snapshot, error) {
	if repository == nil || repository.pool == nil {
		return Snapshot{}, ErrUnavailable
	}
	return repository.resolve(ctx, "")
}

// ProfileForValidation returns one immutable current-version profile only to a
// current administrator. Validation uses it to bind the native probe to the exact
// staged resource contract before recording any validation fact.
func (repository *Repository) ProfileForValidation(ctx context.Context, actor Actor, profileID string) (Profile, error) {
	if repository == nil || repository.pool == nil || !validUUID(profileID) {
		return Profile{}, ErrInvalidInput
	}
	actor, ok := normalizeActor(actor)
	if !ok {
		return Profile{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Profile{}, fmt.Errorf("begin media runtime profile read: %w", err)
	}
	defer rollback(transaction)
	if err := requireActorLocked(ctx, transaction, actor); err != nil {
		return Profile{}, err
	}
	profile, err := loadProfile(ctx, transaction, profileID, "FOR SHARE")
	if err != nil {
		return Profile{}, err
	}
	if profile.ProfileVersion != ProfileVersion || !profile.Limits.valid() {
		return Profile{}, ErrUnavailable
	}
	if err := transaction.Commit(ctx); err != nil {
		return Profile{}, mapDatabaseError(err)
	}
	return profile, nil
}

// CheckActiveInTransaction fences long-running media work against the exact
// active tuple visible at publication time. It does not create a transaction.
func (repository *Repository) CheckActiveInTransaction(ctx context.Context, transaction pgx.Tx, expected Snapshot) error {
	if repository == nil || transaction == nil || expected.ActivationGeneration < 1 ||
		!validUUID(expected.Profile.ProfileID) || !validDigest(expected.Profile.ProfileDigest) ||
		expected.ValidationID < 1 || !validDigest(expected.ArtifactDigest) || !validDigest(expected.CapabilityDigest) {
		return ErrInvalidInput
	}
	actual, err := resolveWith(ctx, transaction, "FOR SHARE OF installation")
	if err != nil {
		if errors.Is(err, ErrInactive) {
			return ErrStale
		}
		return err
	}
	if actual.ActivationGeneration != expected.ActivationGeneration || actual.Profile.ProfileID != expected.Profile.ProfileID ||
		actual.Profile.ProfileVersion != expected.Profile.ProfileVersion || actual.Profile.ProfileDigest != expected.Profile.ProfileDigest ||
		actual.ValidationID != expected.ValidationID || actual.ArtifactDigest != expected.ArtifactDigest ||
		actual.CapabilityDigest != expected.CapabilityDigest {
		return ErrStale
	}
	return nil
}

type queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (repository *Repository) resolve(ctx context.Context, suffix string) (Snapshot, error) {
	return resolveWith(ctx, repository.pool, suffix)
}

func resolveWith(ctx context.Context, query queryer, suffix string) (Snapshot, error) {
	statement := `
		SELECT installation.media_runtime_activation_generation,
			profile.profile_id::text, profile.profile_version, profile.profile_digest, profile.media_stack_identity,
			profile.maximum_inspection_source_bytes, profile.maximum_source_pixels, profile.maximum_source_dimension,
			profile.maximum_derivative_bytes, profile.maximum_decode_bytes, profile.maximum_active_media_jobs,
			profile.maximum_native_threads_per_job,
			validation.validation_id, validation.validation_contract, COALESCE(validation.artifact_digest, ''), validation.capability_digest,
			validation.release_suite_success, validation.jpeg_qualified, validation.webp_qualified,
			validation.avif_qualified, validation.jpeg_xl_qualified, validation.icc_qualified, validation.raw_qualified
		FROM carlina.installation AS installation
		LEFT JOIN carlina.media_runtime_activations AS activation
		  ON activation.activation_generation=installation.media_runtime_activation_generation
		 AND activation.profile_id=installation.media_runtime_profile_id
		 AND activation.profile_version=installation.media_runtime_profile_version
		 AND activation.profile_digest=installation.media_runtime_profile_digest
		 AND activation.validation_id=installation.media_runtime_validation_id
		 AND activation.capability_digest=installation.media_runtime_capability_digest
		LEFT JOIN carlina.media_runtime_validations AS validation
		  ON validation.validation_id=activation.validation_id AND validation.profile_id=activation.profile_id
		 AND validation.profile_version=activation.profile_version AND validation.profile_digest=activation.profile_digest
		 AND validation.capability_digest=activation.capability_digest AND validation.status='ok'
		LEFT JOIN carlina.media_runtime_profiles AS profile
		  ON profile.profile_id=validation.profile_id AND profile.profile_version=validation.profile_version
		 AND profile.profile_digest=validation.profile_digest
		WHERE installation.singleton ` + suffix
	var snapshot Snapshot
	var profileID, profileDigest, stackIdentity, contract, artifactDigest, capabilityDigest *string
	var profileVersion, validationID *int64
	var sourceBytes, sourcePixels, derivativeBytes, decodeBytes *int64
	var sourceDimension, activeJobs, nativeThreads *int
	var release, jpeg, webp, avif, jpegXL, icc, raw *bool
	err := query.QueryRow(ctx, statement).Scan(&snapshot.ActivationGeneration, &profileID, &profileVersion, &profileDigest,
		&stackIdentity, &sourceBytes, &sourcePixels, &sourceDimension, &derivativeBytes, &decodeBytes, &activeJobs,
		&nativeThreads, &validationID, &contract, &artifactDigest, &capabilityDigest, &release, &jpeg, &webp, &avif, &jpegXL, &icc, &raw)
	if err != nil {
		return Snapshot{}, fmt.Errorf("read active media runtime: %w", err)
	}
	if snapshot.ActivationGeneration == 0 {
		return Snapshot{}, ErrInactive
	}
	if profileID == nil || profileVersion == nil || profileDigest == nil || stackIdentity == nil || sourceBytes == nil ||
		sourcePixels == nil || sourceDimension == nil || derivativeBytes == nil || decodeBytes == nil || activeJobs == nil || nativeThreads == nil ||
		validationID == nil || contract == nil || artifactDigest == nil || capabilityDigest == nil || release == nil || jpeg == nil || webp == nil ||
		avif == nil || jpegXL == nil || icc == nil || raw == nil {
		return Snapshot{}, ErrUnavailable
	}
	snapshot.Profile = Profile{ProfileID: *profileID, ProfileVersion: int(*profileVersion), ProfileDigest: *profileDigest,
		MediaStackIdentity: *stackIdentity, Limits: Limits{MaximumInspectionSourceBytes: *sourceBytes,
			MaximumSourcePixels: *sourcePixels, MaximumSourceDimension: *sourceDimension,
			MaximumDerivativeBytes: *derivativeBytes, MaximumDecodeBytes: *decodeBytes, MaximumActiveMediaJobs: *activeJobs,
			MaximumNativeThreadsPerJob: *nativeThreads}}
	snapshot.ValidationID, snapshot.ValidationContract, snapshot.ArtifactDigest, snapshot.CapabilityDigest = *validationID, *contract, *artifactDigest, *capabilityDigest
	snapshot.Facts = CapabilityFacts{*release, *jpeg, *webp, *avif, *jpegXL, *icc, *raw}
	if snapshot.ActivationGeneration < 1 || snapshot.Profile.ProfileVersion != ProfileVersion || !validUUID(snapshot.Profile.ProfileID) ||
		!validDigest(snapshot.Profile.ProfileDigest) || !identityPattern.MatchString(snapshot.Profile.MediaStackIdentity) ||
		!snapshot.Profile.Limits.valid() || snapshot.ValidationID < 1 || snapshot.ValidationContract != ValidationContract ||
		!validDigest(snapshot.ArtifactDigest) || !validDigest(snapshot.CapabilityDigest) || !snapshot.Facts.validFor("ok") {
		return Snapshot{}, ErrUnavailable
	}
	calculated, _ := CapabilityDigest(snapshot.Profile.ProfileDigest, snapshot.Profile.MediaStackIdentity, snapshot.ArtifactDigest, snapshot.Facts)
	if calculated != snapshot.CapabilityDigest {
		return Snapshot{}, ErrUnavailable
	}
	return snapshot, nil
}

func loadProfile(ctx context.Context, transaction pgx.Tx, profileID, lock string) (Profile, error) {
	statement := `SELECT profile_id::text, profile_version, profile_digest, media_stack_identity,
		maximum_inspection_source_bytes, maximum_source_pixels, maximum_source_dimension,
		maximum_derivative_bytes, maximum_decode_bytes, maximum_active_media_jobs,
		COALESCE(maximum_native_threads_per_job, 0), created_at
		FROM carlina.media_runtime_profiles WHERE profile_id=$1::uuid ` + lock
	var profile Profile
	err := transaction.QueryRow(ctx, statement, profileID).Scan(&profile.ProfileID, &profile.ProfileVersion, &profile.ProfileDigest,
		&profile.MediaStackIdentity, &profile.Limits.MaximumInspectionSourceBytes, &profile.Limits.MaximumSourcePixels,
		&profile.Limits.MaximumSourceDimension, &profile.Limits.MaximumDerivativeBytes, &profile.Limits.MaximumDecodeBytes,
		&profile.Limits.MaximumActiveMediaJobs, &profile.Limits.MaximumNativeThreadsPerJob, &profile.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Profile{}, ErrConflict
	}
	if err != nil {
		return Profile{}, fmt.Errorf("lock media runtime profile: %w", err)
	}
	return profile, nil
}

func loadProfileByDigest(ctx context.Context, transaction pgx.Tx, digest string) (Profile, bool, error) {
	var profile Profile
	err := transaction.QueryRow(ctx, `SELECT profile_id::text, profile_version, profile_digest, media_stack_identity,
		maximum_inspection_source_bytes, maximum_source_pixels, maximum_source_dimension,
		maximum_derivative_bytes, maximum_decode_bytes, maximum_active_media_jobs,
		COALESCE(maximum_native_threads_per_job, 0), created_at
		FROM carlina.media_runtime_profiles WHERE profile_digest=$1 FOR SHARE`, digest).Scan(
		&profile.ProfileID, &profile.ProfileVersion, &profile.ProfileDigest, &profile.MediaStackIdentity,
		&profile.Limits.MaximumInspectionSourceBytes, &profile.Limits.MaximumSourcePixels,
		&profile.Limits.MaximumSourceDimension, &profile.Limits.MaximumDerivativeBytes,
		&profile.Limits.MaximumDecodeBytes, &profile.Limits.MaximumActiveMediaJobs,
		&profile.Limits.MaximumNativeThreadsPerJob, &profile.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Profile{}, false, nil
	}
	if err != nil {
		return Profile{}, false, fmt.Errorf("lock media runtime profile digest: %w", err)
	}
	return profile, true, nil
}

func loadSuccessfulValidation(ctx context.Context, transaction pgx.Tx, profileID string, validationID int64) (Profile, Validation, error) {
	profile, err := loadProfile(ctx, transaction, profileID, "FOR SHARE")
	if err != nil {
		return Profile{}, Validation{}, err
	}
	var validation Validation
	err = transaction.QueryRow(ctx, `
		SELECT validation_id, profile_id::text, profile_version, profile_digest, status, validation_contract,
			expected_media_stack_identity, COALESCE(artifact_digest, ''), capability_digest, release_suite_success, jpeg_qualified,
			webp_qualified, avif_qualified, jpeg_xl_qualified, icc_qualified, raw_qualified, created_at
		FROM carlina.media_runtime_validations
		WHERE validation_id=$1 AND profile_id=$2::uuid AND status='ok' FOR SHARE`, validationID, profileID).Scan(
		&validation.ValidationID, &validation.ProfileID, &validation.ProfileVersion, &validation.ProfileDigest, &validation.Status,
		&validation.ValidationContract, &validation.MediaStackIdentity, &validation.ArtifactDigest, &validation.CapabilityDigest,
		&validation.Facts.ReleaseSuiteSuccess, &validation.Facts.JPEGQualified, &validation.Facts.WebPQualified,
		&validation.Facts.AVIFQualified, &validation.Facts.JPEGXLQualified, &validation.Facts.ICCQualified,
		&validation.Facts.RAWQualified, &validation.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Profile{}, Validation{}, ErrConflict
	}
	if err != nil {
		return Profile{}, Validation{}, fmt.Errorf("lock successful media runtime validation: %w", err)
	}
	if validation.ProfileVersion != profile.ProfileVersion || validation.ProfileDigest != profile.ProfileDigest ||
		validation.MediaStackIdentity != profile.MediaStackIdentity || validation.ValidationContract != ValidationContract ||
		!validDigest(validation.ArtifactDigest) || !validDigest(validation.CapabilityDigest) || !validation.Facts.validFor("ok") {
		return Profile{}, Validation{}, ErrUnavailable
	}
	calculated, err := CapabilityDigest(validation.ProfileDigest, validation.MediaStackIdentity,
		validation.ArtifactDigest, validation.Facts)
	if err != nil || calculated != validation.CapabilityDigest {
		return Profile{}, Validation{}, ErrUnavailable
	}
	return profile, validation, nil
}

func requireActorLocked(ctx context.Context, transaction pgx.Tx, actor Actor) error {
	var authorized bool
	if actor.SessionID == "" {
		err := transaction.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM carlina.users WHERE user_id=$1::uuid AND state='active' AND system_role='admin' FOR SHARE)`, actor.UserID).Scan(&authorized)
		if err != nil {
			return fmt.Errorf("authorize media runtime administrator: %w", err)
		}
	} else {
		err := transaction.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM carlina.sessions AS session JOIN carlina.users AS actor ON actor.user_id=session.user_id
			WHERE session.session_id=$1::uuid AND session.user_id=$2::uuid AND session.revoked_at IS NULL
			  AND session.auth_revision=actor.auth_revision AND session.idle_expires_at>clock_timestamp()
			  AND session.absolute_expires_at>clock_timestamp() AND actor.state='active' AND actor.system_role='admin'
			FOR SHARE OF session, actor)`, actor.SessionID, actor.UserID).Scan(&authorized)
		if err != nil {
			return fmt.Errorf("authorize media runtime administrator session: %w", err)
		}
	}
	if !authorized {
		return ErrForbidden
	}
	return nil
}

func insertAudit(ctx context.Context, transaction pgx.Tx, actor Actor, event, profileID string) (int64, error) {
	var auditID int64
	err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.audit_events(actor_user_id, actor_session_id, event_type, subject_type, subject_id, outcome, request_id, details)
		VALUES ($1::uuid, NULLIF($2, '')::uuid, $3, 'installation_media_runtime', $4, 'success', NULLIF($5, ''), '{}'::jsonb)
		RETURNING event_id`, actor.UserID, actor.SessionID, event, profileID, actor.RequestID).Scan(&auditID)
	if err != nil {
		return 0, fmt.Errorf("write media runtime audit: %w", err)
	}
	return auditID, nil
}

func normalizeActor(actor Actor) (Actor, bool) {
	actor.UserID, actor.SessionID, actor.RequestID = strings.ToLower(strings.TrimSpace(actor.UserID)), strings.ToLower(strings.TrimSpace(actor.SessionID)), strings.TrimSpace(actor.RequestID)
	if !actor.valid() || !utf8.ValidString(actor.RequestID) || strings.ContainsAny(actor.RequestID, "\r\n\t") || len([]rune(actor.RequestID)) > 128 {
		return Actor{}, false
	}
	return actor, true
}

func validReason(value string) bool {
	value = strings.TrimSpace(value)
	return value == "" || (utf8.ValidString(value) && len(value) <= 300 && !strings.ContainsAny(value, "\r\n\t"))
}

func rollback(transaction pgx.Tx) { _ = transaction.Rollback(context.Background()) }

func mapDatabaseError(err error) error {
	var postgres *pgconn.PgError
	if errors.As(err, &postgres) {
		switch postgres.Code {
		case "23505", "40001", "40P01":
			return ErrConflict
		case "23503", "23514", "22001", "22P02", "55000":
			return ErrInvalidInput
		}
	}
	return err
}
