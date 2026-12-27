package testsupport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
)

// EnsureSchema54Runtime makes the shared disposable database executable for
// legacy catalog fixtures. It is deliberately setup-only: it does not alter
// production authority and leaves an already-active runtime untouched.
func EnsureSchema54Runtime(ctx context.Context, pool *pgxpool.Pool, suffix string) (int64, error) {
	var generation int64
	if err := pool.QueryRow(ctx, `
		SELECT media_runtime_activation_generation
		FROM carlina.installation WHERE singleton`).Scan(&generation); err != nil {
		return 0, fmt.Errorf("read schema54 runtime generation: %w", err)
	}
	if generation > 0 {
		return generation, nil
	}
	if suffix == "" {
		suffix = "runtime"
	}
	// Use a fixed-size hash for a stable, compact username and request
	// namespace.
	digest := sha256.Sum256([]byte(suffix))
	short := hex.EncodeToString(digest[:])[:16]
	actor, err := insertSchema54RuntimeActor(ctx, pool, short)
	if err != nil {
		return 0, err
	}
	repository, err := mediaruntime.NewRepository(pool)
	if err != nil {
		return 0, fmt.Errorf("create schema54 runtime repository: %w", err)
	}
	profile, err := repository.StageProfile(ctx, actor, mediaruntime.ProfileInput{
		MediaStackIdentity: "galleryd.catalog.fixture-v1",
		Limits: mediaruntime.Limits{
			MaximumInspectionSourceBytes: mediaruntime.DefaultMaximumInspectionSourceBytes,
			MaximumSourcePixels:          mediaruntime.DefaultMaximumSourcePixels,
			MaximumSourceDimension:       mediaruntime.DefaultMaximumSourceDimension,
			MaximumDerivativeBytes:       mediaruntime.DefaultMaximumDerivativeBytes,
			MaximumDecodeBytes:           mediaruntime.DefaultMaximumDecodeBytes,
			MaximumActiveMediaJobs:       mediaruntime.DefaultMaximumActiveMediaJobs,
			MaximumNativeThreadsPerJob:   mediaruntime.DefaultMaximumNativeThreadsPerJob,
		},
	})
	if err != nil {
		return 0, fmt.Errorf("stage schema54 catalog runtime: %w", err)
	}
	facts := mediaruntime.CapabilityFacts{
		ReleaseSuiteSuccess: true, JPEGQualified: true, WebPQualified: true,
		AVIFQualified: true, JPEGXLQualified: true, ICCQualified: true, RAWQualified: true,
	}
	validation, err := repository.RecordValidation(ctx, actor, mediaruntime.ValidationInput{
		ProfileID: profile.ProfileID, ExpectedMediaStackIdentity: profile.MediaStackIdentity,
		Status: "ok", ArtifactDigest: SyntheticMediaRuntimeArtifactDigest, Facts: facts,
	})
	if err != nil {
		return 0, fmt.Errorf("validate schema54 catalog runtime: %w", err)
	}
	var expected int64
	if err := pool.QueryRow(ctx, `SELECT media_runtime_activation_generation FROM carlina.installation WHERE singleton`).Scan(&expected); err != nil {
		return 0, fmt.Errorf("read schema54 catalog runtime CAS generation: %w", err)
	}
	snapshot, err := repository.Activate(ctx, actor, mediaruntime.ActivateInput{
		ExpectedGeneration: expected, ProfileID: profile.ProfileID, ValidationID: validation.ValidationID,
		Reason: "schema54 catalog integration fixture",
	})
	if err != nil {
		return 0, fmt.Errorf("activate schema54 catalog runtime: %w", err)
	}
	return snapshot.ActivationGeneration, nil
}

// Schema54ExecutableBinding is the scope needed by direct catalog fixture
// inserts. Production tests exercise the public derivativepolicy.Activate;
// this helper only gives older fixture constructors one exact executable
// baseline without scattering trigger-bypass SQL through each test.
type Schema54ExecutableBinding struct {
	BindingID  string
	Generation int64
	Actor      Schema54Actor
}

// ActivateTypedBindingFixtureTx appends one validated generation to a typed
// schema-52 fixture inside its setup transaction. It mirrors the immutable
// facts emitted by derivativepolicy.Activate and is intentionally limited to
// tests that must construct already-published catalog rows.
func ActivateTypedBindingFixtureTx(ctx context.Context, tx pgx.Tx, libraryID, policyID, suffix string) (Schema54ExecutableBinding, error) {
	// InsertLibraryWithMigrationBindingTx flushes its historical setup
	// constraints immediately. Restore the schema-54 deferred publication
	// contract before appending the executable generation.
	if _, err := tx.Exec(ctx, `SET CONSTRAINTS ALL DEFERRED`); err != nil {
		return Schema54ExecutableBinding{}, fmt.Errorf("defer schema54 fixture constraints: %w", err)
	}
	var previousBinding, previousPolicy, previousDigest string
	var previousGeneration int64
	if err := tx.QueryRow(ctx, `
		SELECT current_binding_id::text, generation, policy_id::text, policy_definition_digest
		FROM carlina.library_derivative_policy_states
		WHERE library_id=$1::uuid FOR UPDATE`, libraryID).Scan(&previousBinding, &previousGeneration, &previousPolicy, &previousDigest); err != nil {
		return Schema54ExecutableBinding{}, fmt.Errorf("load schema54 fixture policy head: %w", err)
	}
	if previousGeneration < 1 {
		return Schema54ExecutableBinding{}, fmt.Errorf("schema54 fixture policy generation is %d", previousGeneration)
	}
	var policyDigest string
	if err := tx.QueryRow(ctx, `SELECT definition_digest FROM carlina.derivative_policies WHERE policy_id=$1::uuid AND version IN (2,3)`, policyID).Scan(&policyDigest); err != nil {
		return Schema54ExecutableBinding{}, fmt.Errorf("load schema54 fixture typed policy: %w", err)
	}
	var runtimeGeneration int64
	var profileID, profileDigest, capabilityDigest string
	var profileVersion, validationID int64
	if err := tx.QueryRow(ctx, `
		SELECT media_runtime_activation_generation, media_runtime_profile_id::text,
			media_runtime_profile_version, media_runtime_profile_digest,
			media_runtime_validation_id, media_runtime_capability_digest
		FROM carlina.installation WHERE singleton AND media_runtime_activation_generation>0
		FOR SHARE`).Scan(&runtimeGeneration, &profileID, &profileVersion, &profileDigest, &validationID, &capabilityDigest); err != nil {
		return Schema54ExecutableBinding{}, fmt.Errorf("load schema54 fixture runtime: %w", err)
	}
	digest := sha256.Sum256([]byte("schema54.catalog.binding." + suffix))
	short := hex.EncodeToString(digest[:])[:16]
	userID, sessionID, csrfHash, err := insertSchema54FixtureOwner(ctx, tx, libraryID, short)
	if err != nil {
		return Schema54ExecutableBinding{}, err
	}
	requestID := "schema54.catalog." + short
	idempotencyKey := "schema54.catalog." + short
	commandDigest := sha256.Sum256([]byte(requestID + "\n" + idempotencyKey + "\n" + policyDigest))
	commandSHA := hex.EncodeToString(commandDigest[:])
	var auditID int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.audit_events
			(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details)
		VALUES ($1::uuid,$2::uuid,$3::uuid,'derivative_policy.activated','library',$3::uuid::text,'success',$4,
			jsonb_build_object('operation','activate','generation',$5::bigint))
		RETURNING event_id`, userID, sessionID, libraryID, requestID, previousGeneration+1).Scan(&auditID); err != nil {
		return Schema54ExecutableBinding{}, fmt.Errorf("write schema54 fixture activation audit: %w", err)
	}
	var bindingID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.library_derivative_policy_bindings (
			library_id,generation,policy_id,policy_definition_digest,predecessor_binding_id,origin,activation_validation_state,
			runtime_activation_generation,runtime_profile_id,runtime_profile_version,runtime_profile_digest,
			runtime_validation_id,runtime_capability_digest,actor_user_id,actor_session_id,audit_event_id,
			request_id,idempotency_key,command_sha256)
		VALUES ($1::uuid,$2,$3::uuid,$4,$5::uuid,'activation','validated',$6,$7::uuid,$8,$9,$10,$11,
			$12::uuid,$13::uuid,$14,$15,$16,$17)
		RETURNING binding_id::text`, libraryID, previousGeneration+1, policyID, policyDigest, previousBinding,
		runtimeGeneration, profileID, profileVersion, profileDigest, validationID, capabilityDigest,
		userID, sessionID, auditID, requestID, idempotencyKey, commandSHA).Scan(&bindingID); err != nil {
		return Schema54ExecutableBinding{}, fmt.Errorf("insert schema54 fixture executable binding: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.library_derivative_policy_states
		SET current_binding_id=$2::uuid,generation=$3,policy_id=$4::uuid,policy_definition_digest=$5,updated_at=clock_timestamp()
		WHERE library_id=$1::uuid`, libraryID, bindingID, previousGeneration+1, policyID, policyDigest); err != nil {
		return Schema54ExecutableBinding{}, fmt.Errorf("advance schema54 fixture policy head: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.libraries SET derivative_policy_id=$2::uuid WHERE library_id=$1::uuid`, libraryID, policyID); err != nil {
		return Schema54ExecutableBinding{}, fmt.Errorf("mirror schema54 fixture policy pointer: %w", err)
	}
	return Schema54ExecutableBinding{
		BindingID: bindingID, Generation: previousGeneration + 1,
		Actor: Schema54Actor{UserID: userID, SessionID: sessionID, CSRFHash: csrfHash, RequestID: requestID},
	}, nil
}

func insertSchema54RuntimeActor(ctx context.Context, pool *pgxpool.Pool, short string) (mediaruntime.Actor, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return mediaruntime.Actor{}, fmt.Errorf("begin schema54 runtime actor: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	userID, sessionID, _, err := insertSchema54FixtureOwner(ctx, tx, "", "runtime."+short)
	if err != nil {
		return mediaruntime.Actor{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return mediaruntime.Actor{}, fmt.Errorf("commit schema54 runtime actor: %w", err)
	}
	return mediaruntime.Actor{UserID: userID, SessionID: sessionID, RequestID: "schema54.runtime." + short}, nil
}

func insertSchema54FixtureOwner(ctx context.Context, tx pgx.Tx, libraryID, short string) (string, string, string, error) {
	var userID string
	username := "schema54." + short
	if len(username) > 63 {
		username = username[:63]
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.users (username,display_name,system_role)
		VALUES ($1,$2,'admin') RETURNING user_id::text`, username, "Schema 54 fixture owner").Scan(&userID); err != nil {
		return "", "", "", fmt.Errorf("insert schema54 fixture owner: %w", err)
	}
	if libraryID != "" {
		if _, err := tx.Exec(ctx, `
			INSERT INTO carlina.library_memberships (library_id,user_id,role,created_by)
			VALUES ($1::uuid,$2::uuid,'owner',$2::uuid)`, libraryID, userID); err != nil {
			return "", "", "", fmt.Errorf("insert schema54 fixture owner membership: %w", err)
		}
	}
	digest := sha256.Sum256([]byte("schema54.session." + short))
	tokenHash := hex.EncodeToString(digest[:])
	csrfDigest := sha256.Sum256([]byte("schema54.csrf." + short))
	csrfHash := hex.EncodeToString(csrfDigest[:])
	var sessionID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.sessions
			(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at)
		SELECT user_id,$2,$3,auth_revision,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours'
		FROM carlina.users WHERE user_id=$1::uuid RETURNING session_id::text`, userID, tokenHash, csrfHash).Scan(&sessionID); err != nil {
		return "", "", "", fmt.Errorf("insert schema54 fixture owner session: %w", err)
	}
	return userID, sessionID, csrfHash, nil
}
