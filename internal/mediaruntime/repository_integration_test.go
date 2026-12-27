//go:build integration

package mediaruntime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

const (
	syntheticNativeProof          = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	syntheticNativeProofSuccessor = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

func TestInstallationMediaRuntimeAuthorityPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := mediaRuntimeActor(t, ctx, pool)

	status, err := repository.Status(ctx)
	if err != nil || status.State != "inactive" || status.ActivationGeneration != 0 || !status.RestartRequired || status.Limits != nil || status.Capabilities != nil {
		t.Fatalf("fresh Status() = %#v, %v", status, err)
	}
	profile, err := repository.StageProfile(ctx, actor, testProfileInput())
	if err != nil {
		t.Fatalf("StageProfile: %v", err)
	}
	assertMediaRuntimeProfileV2NullThreadsRejected(t, ctx, pool, actor, testProfileInput())
	if profileID, version, threadsNull, err := insertHistoricalMediaRuntimeProfileV1(ctx, pool, actor, testProfileInput()); err != nil || profileID == "" || version != 1 || !threadsNull {
		t.Fatalf("historical v1 profile = %q version %d threads-null %v, %v; want retained v1 null-thread fact", profileID, version, threadsNull, err)
	}
	readForValidation, err := repository.ProfileForValidation(ctx, actor, profile.ProfileID)
	if err != nil || readForValidation != profile {
		t.Fatalf("ProfileForValidation() = %#v, %v; want %#v", readForValidation, err, profile)
	}
	replayed, err := repository.StageProfile(ctx, actor, testProfileInput())
	if err != nil || replayed.ProfileID != profile.ProfileID || replayed.ProfileDigest != profile.ProfileDigest {
		t.Fatalf("StageProfile(replay) = %#v, %v; want exact staged profile %#v", replayed, err, profile)
	}
	var profileAudits int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE event_type='media_runtime.profile_staged' AND subject_id=$1`, profile.ProfileID).Scan(&profileAudits); err != nil || profileAudits != 1 {
		t.Fatalf("profile stage audits = %d, %v; want one", profileAudits, err)
	}
	failed, err := repository.RecordValidation(ctx, actor, ValidationInput{ProfileID: profile.ProfileID,
		ExpectedMediaStackIdentity: profile.MediaStackIdentity, Status: "error"})
	if err != nil || failed.Status != "error" || failed.ArtifactDigest != "" {
		t.Fatalf("RecordValidation(error) = %#v, %v", failed, err)
	}
	wantFailedDigest, err := CapabilityDigest(profile.ProfileDigest, profile.MediaStackIdentity, "", CapabilityFacts{})
	if err != nil || failed.CapabilityDigest != wantFailedDigest {
		t.Fatalf("failed validation digest = %q, %v; want proof-bound missing-proof digest %q", failed.CapabilityDigest, err, wantFailedDigest)
	}
	var storedFailedArtifact string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(artifact_digest, '') FROM carlina.media_runtime_validations WHERE validation_id=$1`, failed.ValidationID).Scan(&storedFailedArtifact); err != nil || storedFailedArtifact != "" {
		t.Fatalf("stored failed artifact proof = %q, %v; want empty", storedFailedArtifact, err)
	}
	if _, err := repository.Activate(ctx, actor, ActivateInput{ExpectedGeneration: 0, ProfileID: profile.ProfileID, ValidationID: failed.ValidationID}); !errors.Is(err, ErrConflict) {
		t.Fatalf("activate failed validation error = %v, want ErrConflict", err)
	}
	facts := CapabilityFacts{ReleaseSuiteSuccess: true, JPEGQualified: true, WebPQualified: true, AVIFQualified: true, JPEGXLQualified: true, ICCQualified: true, RAWQualified: true}
	for _, proof := range []string{"", "not-hex", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"} {
		if _, err := repository.RecordValidation(ctx, actor, ValidationInput{ProfileID: profile.ProfileID,
			ExpectedMediaStackIdentity: profile.MediaStackIdentity, Status: "ok", ArtifactDigest: proof, Facts: facts}); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("RecordValidation(ok, proof %q) error = %v, want ErrInvalidInput", proof, err)
		}
	}
	valid, err := repository.RecordValidation(ctx, actor, ValidationInput{ProfileID: profile.ProfileID,
		ExpectedMediaStackIdentity: profile.MediaStackIdentity, Status: "ok", ArtifactDigest: syntheticNativeProof, Facts: facts})
	if err != nil {
		t.Fatalf("RecordValidation(ok): %v", err)
	}
	if valid.ArtifactDigest != syntheticNativeProof {
		t.Fatalf("successful validation proof = %q, want synthetic proof", valid.ArtifactDigest)
	}
	first, err := repository.Activate(ctx, actor, ActivateInput{ExpectedGeneration: 0, ProfileID: profile.ProfileID, ValidationID: valid.ValidationID, Reason: "initial"})
	if err != nil || first.ActivationGeneration != 1 || first.ArtifactDigest != syntheticNativeProof {
		t.Fatalf("Activate(initial) = %#v, %v", first, err)
	}
	if _, err := repository.Activate(ctx, actor, ActivateInput{ExpectedGeneration: 0, ProfileID: profile.ProfileID, ValidationID: valid.ValidationID}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale expected generation error = %v, want ErrConflict", err)
	}
	successor, err := repository.RecordValidation(ctx, actor, ValidationInput{ProfileID: profile.ProfileID,
		ExpectedMediaStackIdentity: profile.MediaStackIdentity, Status: "ok", ArtifactDigest: syntheticNativeProofSuccessor, Facts: facts})
	if err != nil || successor.CapabilityDigest == valid.CapabilityDigest {
		t.Fatalf("RecordValidation(changed proof) = %#v, %v; want changed capability digest", successor, err)
	}
	second, err := repository.Activate(ctx, actor, ActivateInput{ExpectedGeneration: 1, ProfileID: profile.ProfileID, ValidationID: successor.ValidationID, Reason: "recheck"})
	if err != nil || second.ActivationGeneration != 2 || second.ArtifactDigest != syntheticNativeProofSuccessor {
		t.Fatalf("Activate(reactivate) = %#v, %v", second, err)
	}
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.CheckActiveInTransaction(ctx, transaction, first); !errors.Is(err, ErrStale) {
		t.Fatalf("CheckActive(old) = %v, want ErrStale", err)
	}
	_ = transaction.Rollback(ctx)
	active, err := repository.ResolveActive(ctx)
	if err != nil || active.ArtifactDigest != second.ArtifactDigest || active.CapabilityDigest != second.CapabilityDigest {
		t.Fatalf("ResolveActive() proof tuple = %#v, %v; want activated successor proof", active, err)
	}
	historicalID, historicalDigest, err := insertHistoricalMediaRuntimeValidationV2(ctx, pool, actor, profile, facts)
	if err != nil {
		t.Fatalf("insert historical v2 validation: %v", err)
	}
	var historicalContract string
	var historicalArtifactIsNull bool
	var storedHistoricalDigest string
	if err := pool.QueryRow(ctx, `SELECT validation_contract,artifact_digest IS NULL,capability_digest
		FROM carlina.media_runtime_validations WHERE validation_id=$1`, historicalID).Scan(
		&historicalContract, &historicalArtifactIsNull, &storedHistoricalDigest); err != nil ||
		historicalContract != "media-doctor-release-v2" || !historicalArtifactIsNull || storedHistoricalDigest != historicalDigest {
		t.Fatalf("historical v2 validation = contract:%q artifact-null:%v digest:%q, %v; want original v2 fact unchanged", historicalContract, historicalArtifactIsNull, storedHistoricalDigest, err)
	}
	if _, err := repository.Activate(ctx, actor, ActivateInput{ExpectedGeneration: 2, ProfileID: profile.ProfileID, ValidationID: historicalID}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Activate(historical v2 validation) error = %v, want ErrUnavailable", err)
	}

	// The SQL checks reject missing successful proof and a capability digest
	// that does not bind the supplied proof, even when inserts bypass Go.
	assertMediaRuntimeSQLState(t, ctx, pool, "23514", func(transaction pgx.Tx) error {
		auditID, err := insertAudit(ctx, transaction, actor, "media_runtime.validation_recorded", profile.ProfileID)
		if err != nil {
			return err
		}
		missingProofDigest, err := CapabilityDigest(profile.ProfileDigest, profile.MediaStackIdentity, "", facts)
		if err != nil {
			return err
		}
		_, err = transaction.Exec(ctx, `INSERT INTO carlina.media_runtime_validations
			(profile_id,profile_version,profile_digest,expected_media_stack_identity,status,validation_contract,artifact_digest,
			 capability_digest,release_suite_success,jpeg_qualified,webp_qualified,avif_qualified,jpeg_xl_qualified,
			 icc_qualified,raw_qualified,created_by,actor_session_id,audit_event_id)
			VALUES($1::uuid,$2,$3,$4,'ok',$5,NULL,$6,true,true,true,true,true,true,true,$7::uuid,$8::uuid,$9)`,
			profile.ProfileID, profile.ProfileVersion, profile.ProfileDigest, profile.MediaStackIdentity,
			ValidationContract, missingProofDigest, actor.UserID, actor.SessionID, auditID)
		return err
	})
	assertMediaRuntimeSQLState(t, ctx, pool, "23514", func(transaction pgx.Tx) error {
		auditID, err := insertAudit(ctx, transaction, actor, "media_runtime.validation_recorded", profile.ProfileID)
		if err != nil {
			return err
		}
		correctDigest, err := CapabilityDigest(profile.ProfileDigest, profile.MediaStackIdentity, syntheticNativeProof, CapabilityFacts{})
		if err != nil {
			return err
		}
		wrongDigest := "0" + correctDigest[1:]
		if wrongDigest == correctDigest {
			wrongDigest = "1" + correctDigest[1:]
		}
		_, err = transaction.Exec(ctx, `INSERT INTO carlina.media_runtime_validations
			(profile_id,profile_version,profile_digest,expected_media_stack_identity,status,validation_contract,artifact_digest,
			 capability_digest,release_suite_success,jpeg_qualified,webp_qualified,avif_qualified,jpeg_xl_qualified,
			 icc_qualified,raw_qualified,created_by,actor_session_id,audit_event_id)
			VALUES($1::uuid,$2,$3,$4,'error',$5,$6,$7,false,false,false,false,false,false,false,$8::uuid,$9::uuid,$10)`,
			profile.ProfileID, profile.ProfileVersion, profile.ProfileDigest, profile.MediaStackIdentity,
			ValidationContract, syntheticNativeProof, wrongDigest, actor.UserID, actor.SessionID, auditID)
		return err
	})

	assertMediaRuntimeSQLState(t, ctx, pool, "55000", func(transaction pgx.Tx) error {
		_, err := transaction.Exec(ctx, `UPDATE carlina.media_runtime_profiles SET maximum_source_pixels=1 WHERE profile_id=$1::uuid`, profile.ProfileID)
		return err
	})
	assertMediaRuntimeSQLState(t, ctx, pool, "55000", func(transaction pgx.Tx) error {
		_, err := transaction.Exec(ctx, `UPDATE carlina.media_runtime_validations SET artifact_digest=$2 WHERE validation_id=$1`, valid.ValidationID, syntheticNativeProofSuccessor)
		return err
	})
	assertMediaRuntimeSQLState(t, ctx, pool, "55000", func(transaction pgx.Tx) error {
		_, err := transaction.Exec(ctx, `DELETE FROM carlina.media_runtime_validations WHERE validation_id=$1`, valid.ValidationID)
		return err
	})
	assertMediaRuntimeSQLStates(t, ctx, pool, []string{"55000", "0A000"}, func(transaction pgx.Tx) error {
		_, err := transaction.Exec(ctx, `TRUNCATE carlina.media_runtime_validations`)
		return err
	})
	assertMediaRuntimeSQLStates(t, ctx, pool, []string{"55000", "0A000"}, func(transaction pgx.Tx) error {
		_, err := transaction.Exec(ctx, `TRUNCATE carlina.media_runtime_profiles`)
		return err
	})
	// Even copied facts cannot forge a future head: its composite activation
	// target does not exist.
	assertMediaRuntimeSQLState(t, ctx, pool, "23503", func(transaction pgx.Tx) error {
		_, err := transaction.Exec(ctx, `UPDATE carlina.installation SET media_runtime_activation_generation=3,media_runtime_profile_id=$1::uuid,media_runtime_profile_version=$2,media_runtime_profile_digest=$3,media_runtime_validation_id=$4,media_runtime_capability_digest=$5 WHERE singleton`, profile.ProfileID, profile.ProfileVersion, profile.ProfileDigest, valid.ValidationID, valid.CapabilityDigest)
		return err
	})
	// A failed validation is not activation material; this reaches the exact
	// successful-validation FK before the deferred head link check.
	assertMediaRuntimeSQLState(t, ctx, pool, "23503", func(transaction pgx.Tx) error {
		_, err := transaction.Exec(ctx, `INSERT INTO carlina.media_runtime_activations(activation_generation,validation_id,profile_id,profile_version,profile_digest,capability_digest,actor_user_id,audit_event_id) VALUES(3,$1,$2::uuid,$3,$4,$5,$6::uuid,(SELECT audit_event_id FROM carlina.media_runtime_profiles WHERE profile_id=$2::uuid))`, failed.ValidationID, profile.ProfileID, profile.ProfileVersion, profile.ProfileDigest, failed.CapabilityDigest, actor.UserID)
		return err
	})
	// A same-transaction but wrong-kind audit cannot authorize a validation.
	assertMediaRuntimeSQLState(t, ctx, pool, "23514", func(transaction pgx.Tx) error {
		var auditID int64
		if err := transaction.QueryRow(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,event_type,subject_type,subject_id,outcome,details) VALUES($1::uuid,$2::uuid,'media_runtime.profile_staged','installation_media_runtime',$3,'success','{}'::jsonb) RETURNING event_id`, actor.UserID, actor.SessionID, profile.ProfileID).Scan(&auditID); err != nil {
			return err
		}
		wrongAuditDigest, err := CapabilityDigest(profile.ProfileDigest, profile.MediaStackIdentity, syntheticNativeProof, CapabilityFacts{})
		if err != nil {
			return err
		}
		_, err = transaction.Exec(ctx, `INSERT INTO carlina.media_runtime_validations
			(profile_id,profile_version,profile_digest,expected_media_stack_identity,status,validation_contract,artifact_digest,
			 capability_digest,release_suite_success,jpeg_qualified,webp_qualified,avif_qualified,jpeg_xl_qualified,
			 icc_qualified,raw_qualified,created_by,actor_session_id,audit_event_id)
			VALUES($1::uuid,$2,$3,$4,'error',$5,$6,$7,false,false,false,false,false,false,false,$8::uuid,$9::uuid,$10)`,
			profile.ProfileID, profile.ProfileVersion, profile.ProfileDigest, profile.MediaStackIdentity,
			ValidationContract, syntheticNativeProof, wrongAuditDigest, actor.UserID, actor.SessionID, auditID)
		return err
	})

	// An activation without the exact head update is rejected at deferred
	// constraint time, so it cannot occupy generation three and wedge progress.
	assertMediaRuntimeSQLState(t, ctx, pool, "23514", func(transaction pgx.Tx) error {
		var auditID int64
		if err := transaction.QueryRow(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,event_type,subject_type,subject_id,outcome,details) VALUES($1::uuid,$2::uuid,'media_runtime.activated','installation_media_runtime',$3,'success','{}'::jsonb) RETURNING event_id`, actor.UserID, actor.SessionID, profile.ProfileID).Scan(&auditID); err != nil {
			return err
		}
		_, err := transaction.Exec(ctx, `INSERT INTO carlina.media_runtime_activations(activation_generation,validation_id,profile_id,profile_version,profile_digest,capability_digest,actor_user_id,actor_session_id,audit_event_id) VALUES(3,$1,$2::uuid,$3,$4,$5,$6::uuid,$7::uuid,$8)`, successor.ValidationID, profile.ProfileID, profile.ProfileVersion, profile.ProfileDigest, successor.CapabilityDigest, actor.UserID, actor.SessionID, auditID)
		return err
	})
	var activations int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.media_runtime_activations`).Scan(&activations); err != nil || activations != 2 {
		t.Fatalf("activation residue = %d, %v; want 2", activations, err)
	}

	start := make(chan struct{})
	errorsOut := make(chan error, 2)
	var wait sync.WaitGroup
	for range 2 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			_, activateErr := repository.Activate(ctx, actor, ActivateInput{ExpectedGeneration: 2, ProfileID: profile.ProfileID, ValidationID: successor.ValidationID, Reason: "race"})
			errorsOut <- activateErr
		}()
	}
	close(start)
	wait.Wait()
	close(errorsOut)
	succeeded, conflicted := 0, 0
	for activateErr := range errorsOut {
		if activateErr == nil {
			succeeded++
		} else if errors.Is(activateErr, ErrConflict) {
			conflicted++
		} else {
			t.Fatalf("concurrent activation error = %v", activateErr)
		}
	}
	if succeeded != 1 || conflicted != 1 {
		t.Fatalf("concurrent activation outcomes = success:%d conflict:%d, want 1/1", succeeded, conflicted)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.media_runtime_activations`).Scan(&activations); err != nil || activations != 3 {
		t.Fatalf("activation count after CAS race = %d, %v; want 3", activations, err)
	}
}

func TestMediaRuntimeArtifactProofMigrationPreservesHistoricalFactsPostgreSQL(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	checkpoint := errors.New("schema99 media runtime fixture checkpoint")
	if _, err := database.ApplyMigrationsWithPhases(ctx, pool, []database.MigrationPhase{{Version: 99, Apply: func(context.Context, pgx.Tx) error { return checkpoint }}}); !errors.Is(err, checkpoint) {
		t.Fatalf("schema99 migration checkpoint error = %v, want checkpoint sentinel", err)
	}
	var checkpointVersion int64
	if err := pool.QueryRow(ctx, `SELECT COALESCE(max(version), 0) FROM carlina.schema_migrations`).Scan(&checkpointVersion); err != nil || checkpointVersion != 99 {
		t.Fatalf("migration checkpoint version = %d, %v; want 99", checkpointVersion, err)
	}

	actor := mediaRuntimeActor(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := repository.StageProfile(ctx, actor, testProfileInput())
	if err != nil {
		t.Fatalf("stage current version-two profile at schema 99: %v", err)
	}
	if profile.ProfileVersion != ProfileVersion {
		t.Fatalf("staged profile version = %d, want current %d", profile.ProfileVersion, ProfileVersion)
	}
	if profileID, version, threadsNull, err := insertHistoricalMediaRuntimeProfileV1(ctx, pool, actor, testProfileInput()); err != nil || profileID == "" || version != 1 || !threadsNull {
		t.Fatalf("historical v1 profile = %q version %d threads-null %v, %v; want retained v1 null-thread fact", profileID, version, threadsNull, err)
	}
	facts := CapabilityFacts{ReleaseSuiteSuccess: true, JPEGQualified: true, WebPQualified: true, AVIFQualified: true, JPEGXLQualified: true, ICCQualified: true, RAWQualified: true}
	historicalValidationID, historicalDigest, err := insertHistoricalMediaRuntimeValidationV2(ctx, pool, actor, profile, facts)
	if err != nil {
		t.Fatalf("insert historical v2 validation at schema 99: %v", err)
	}
	if err := seedHistoricalMediaRuntimeActivationV2(ctx, pool, actor, profile, historicalValidationID); err != nil {
		t.Fatalf("seed historical v2 activation at schema 99: %v", err)
	}
	before := mediaRuntimeMigrationFactsSnapshot(t, ctx, pool)

	upgrade, err := database.ApplyMigrations(ctx, pool)
	if err != nil {
		t.Fatalf("apply media runtime artifact proof migration: %v", err)
	}
	if upgrade.CurrentVersion != 100 || upgrade.LatestVersion != 100 {
		t.Fatalf("migration run = %+v, want current/latest version 100", upgrade)
	}
	after := mediaRuntimeMigrationFactsSnapshot(t, ctx, pool)
	if before != after {
		t.Fatal("migration 100 changed existing profile, validation, activation, or installation JSON facts")
	}
	var historicalContract string
	var historicalArtifactIsNull bool
	var storedHistoricalDigest string
	if err := pool.QueryRow(ctx, `SELECT validation_contract,artifact_digest IS NULL,capability_digest
		FROM carlina.media_runtime_validations WHERE validation_id=$1`, historicalValidationID).Scan(
		&historicalContract, &historicalArtifactIsNull, &storedHistoricalDigest); err != nil ||
		historicalContract != "media-doctor-release-v2" || !historicalArtifactIsNull || storedHistoricalDigest != historicalDigest {
		t.Fatalf("historical v2 validation after migration = contract:%q artifact-null:%v digest:%q, %v; want original fact unchanged", historicalContract, historicalArtifactIsNull, storedHistoricalDigest, err)
	}
	if _, err := repository.ResolveActive(ctx); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ResolveActive(historical v2 head) error = %v, want ErrUnavailable", err)
	}
	if _, err := repository.Activate(ctx, actor, ActivateInput{ExpectedGeneration: 1, ProfileID: profile.ProfileID, ValidationID: historicalValidationID}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Activate(historical v2 validation) error = %v, want ErrUnavailable", err)
	}

	currentValidation, err := repository.RecordValidation(ctx, actor, ValidationInput{
		ProfileID: profile.ProfileID, ExpectedMediaStackIdentity: profile.MediaStackIdentity,
		Status: "ok", ArtifactDigest: syntheticNativeProof, Facts: facts,
	})
	if err != nil {
		t.Fatalf("record current v3 validation after migration: %v", err)
	}
	active, err := repository.Activate(ctx, actor, ActivateInput{
		ExpectedGeneration: 1, ProfileID: profile.ProfileID, ValidationID: currentValidation.ValidationID,
		Reason: "schema 100 artifact-proof migration acceptance",
	})
	if err != nil || active.ActivationGeneration != 2 || active.ArtifactDigest != syntheticNativeProof {
		t.Fatalf("activate v3 validation after migration = %#v, %v; want generation two and synthetic proof", active, err)
	}
	resolved, err := repository.ResolveActive(ctx)
	if err != nil || resolved.ActivationGeneration != active.ActivationGeneration ||
		resolved.ValidationID != currentValidation.ValidationID || resolved.ArtifactDigest != syntheticNativeProof ||
		resolved.CapabilityDigest != currentValidation.CapabilityDigest {
		t.Fatalf("ResolveActive(v3 after migration) = %#v, %v; want activated current proof tuple", resolved, err)
	}
}

func assertMediaRuntimeProfileV2NullThreadsRejected(t *testing.T, ctx context.Context, pool interface {
	Begin(context.Context) (pgx.Tx, error)
}, actor Actor, input ProfileInput) {
	t.Helper()
	assertMediaRuntimeSQLState(t, ctx, pool, "23514", func(transaction pgx.Tx) error {
		var profileID string
		if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&profileID); err != nil {
			return err
		}
		auditID, err := insertAudit(ctx, transaction, actor, "media_runtime.profile_staged", profileID)
		if err != nil {
			return err
		}
		limits := input.Limits
		unverifiedDigest := fmt.Sprintf("%064x", time.Now().UnixNano())
		_, err = transaction.Exec(ctx, `INSERT INTO carlina.media_runtime_profiles
			(profile_id,profile_version,profile_digest,media_stack_identity,maximum_inspection_source_bytes,
			 maximum_source_pixels,maximum_source_dimension,maximum_derivative_bytes,maximum_decode_bytes,
			 maximum_active_media_jobs,maximum_native_threads_per_job,inspection_decode_reservation_bytes,
			 created_by,actor_session_id,audit_event_id)
			VALUES($1::uuid,2,$2,$3,$4,$5,$6,$7,$8,$9,NULL,$10,$11::uuid,$12::uuid,$13)`,
			profileID, unverifiedDigest, "galleryd.null-native-threads.v2", limits.MaximumInspectionSourceBytes,
			limits.MaximumSourcePixels, limits.MaximumSourceDimension, limits.MaximumDerivativeBytes,
			limits.MaximumDecodeBytes, limits.MaximumActiveMediaJobs, InspectionDecodeReservationBytes,
			actor.UserID, actor.SessionID, auditID)
		return err
	})
}

func insertHistoricalMediaRuntimeProfileV1(ctx context.Context, pool interface {
	Begin(context.Context) (pgx.Tx, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}, actor Actor, input ProfileInput) (string, int, bool, error) {
	transaction, err := pool.Begin(ctx)
	if err != nil {
		return "", 0, false, err
	}
	defer transaction.Rollback(context.Background())
	var profileID string
	if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&profileID); err != nil {
		return "", 0, false, err
	}
	auditID, err := insertAudit(ctx, transaction, actor, "media_runtime.profile_staged", profileID)
	if err != nil {
		return "", 0, false, err
	}
	limits := input.Limits
	var profileDigest string
	err = transaction.QueryRow(ctx, `INSERT INTO carlina.media_runtime_profiles
		(profile_id,profile_version,profile_digest,media_stack_identity,maximum_inspection_source_bytes,
		 maximum_source_pixels,maximum_source_dimension,maximum_derivative_bytes,maximum_decode_bytes,
		 maximum_active_media_jobs,maximum_native_threads_per_job,inspection_decode_reservation_bytes,
		 created_by,actor_session_id,audit_event_id)
		VALUES($1::uuid,1,carlina.media_runtime_profile_digest($2,$3,$4,$5,$6,$7,$8,$9),$2,$3,$4,$5,$6,$7,$8,NULL,$9,$10::uuid,$11::uuid,$12)
		RETURNING profile_digest`,
		profileID, "galleryd.historical-v1."+fmt.Sprintf("%x", time.Now().UnixNano()), limits.MaximumInspectionSourceBytes,
		limits.MaximumSourcePixels, limits.MaximumSourceDimension, limits.MaximumDerivativeBytes,
		limits.MaximumDecodeBytes, limits.MaximumActiveMediaJobs, InspectionDecodeReservationBytes,
		actor.UserID, actor.SessionID, auditID).Scan(&profileDigest)
	if err != nil {
		return "", 0, false, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return "", 0, false, err
	}
	var version int
	var threadsNull bool
	err = pool.QueryRow(ctx, `SELECT profile_version,maximum_native_threads_per_job IS NULL
		FROM carlina.media_runtime_profiles WHERE profile_id=$1::uuid`, profileID).Scan(&version, &threadsNull)
	return profileID, version, threadsNull, err
}

func insertHistoricalMediaRuntimeValidationV2(ctx context.Context, pool interface {
	Begin(context.Context) (pgx.Tx, error)
}, actor Actor, profile Profile, facts CapabilityFacts) (int64, string, error) {
	transaction, err := pool.Begin(ctx)
	if err != nil {
		return 0, "", err
	}
	defer transaction.Rollback(context.Background())
	auditID, err := insertAudit(ctx, transaction, actor, "media_runtime.validation_recorded", profile.ProfileID)
	if err != nil {
		return 0, "", err
	}
	var validationID int64
	var capabilityDigest string
	err = transaction.QueryRow(ctx, `INSERT INTO carlina.media_runtime_validations
		(profile_id,profile_version,profile_digest,expected_media_stack_identity,status,validation_contract,
		 capability_digest,release_suite_success,jpeg_qualified,webp_qualified,avif_qualified,jpeg_xl_qualified,
		 icc_qualified,raw_qualified,created_by,actor_session_id,audit_event_id)
		VALUES($1::uuid,$2,$3,$4,'ok','media-doctor-release-v2',
		 carlina.media_runtime_capability_digest_v2($3,$4,'media-doctor-release-v2',$5,$6,$7,$8,$9,$10,$11),
		 $5,$6,$7,$8,$9,$10,$11,$12::uuid,$13::uuid,$14)
		RETURNING validation_id,capability_digest`,
		profile.ProfileID, profile.ProfileVersion, profile.ProfileDigest, profile.MediaStackIdentity,
		facts.ReleaseSuiteSuccess, facts.JPEGQualified, facts.WebPQualified, facts.AVIFQualified,
		facts.JPEGXLQualified, facts.ICCQualified, facts.RAWQualified, actor.UserID, actor.SessionID, auditID).Scan(&validationID, &capabilityDigest)
	if err != nil {
		return 0, "", err
	}
	if err := transaction.Commit(ctx); err != nil {
		return 0, "", err
	}
	return validationID, capabilityDigest, nil
}

func seedHistoricalMediaRuntimeActivationV2(ctx context.Context, pool interface {
	Begin(context.Context) (pgx.Tx, error)
}, actor Actor, profile Profile, validationID int64) error {
	transaction, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin historical v2 activation fixture: %w", err)
	}
	defer transaction.Rollback(context.Background())
	var generation int64
	if err := transaction.QueryRow(ctx, `SELECT media_runtime_activation_generation
		FROM carlina.installation WHERE singleton FOR UPDATE`).Scan(&generation); err != nil {
		return fmt.Errorf("lock historical v2 activation installation head: %w", err)
	}
	if generation != 0 {
		return fmt.Errorf("historical v2 activation fixture expected generation zero, got %d", generation)
	}
	var version int
	var profileDigest, stackIdentity, contract, capabilityDigest, status string
	if err := transaction.QueryRow(ctx, `SELECT profile.profile_version,profile.profile_digest,
		profile.media_stack_identity,validation.validation_contract,validation.capability_digest,validation.status
		FROM carlina.media_runtime_profiles AS profile
		JOIN carlina.media_runtime_validations AS validation
		  ON validation.profile_id=profile.profile_id AND validation.profile_version=profile.profile_version
		 AND validation.profile_digest=profile.profile_digest
		WHERE profile.profile_id=$1::uuid AND validation.validation_id=$2
		FOR SHARE OF profile,validation`, profile.ProfileID, validationID).Scan(
		&version, &profileDigest, &stackIdentity, &contract, &capabilityDigest, &status); err != nil {
		return fmt.Errorf("lock historical v2 profile and validation facts: %w", err)
	}
	if version != 2 || version != profile.ProfileVersion || profileDigest != profile.ProfileDigest ||
		stackIdentity != profile.MediaStackIdentity || contract != "media-doctor-release-v2" || status != "ok" {
		return fmt.Errorf("historical v2 activation fixture did not resolve its exact successful v2 facts")
	}
	if err := requireActorLocked(ctx, transaction, actor); err != nil {
		return fmt.Errorf("authorize historical v2 activation fixture: %w", err)
	}
	auditID, err := insertAudit(ctx, transaction, actor, "media_runtime.activated", profile.ProfileID)
	if err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `INSERT INTO carlina.media_runtime_activations
		(activation_generation,validation_id,validation_status,profile_id,profile_version,profile_digest,
		 capability_digest,actor_user_id,actor_session_id,audit_event_id,reason)
		VALUES(1,$1,'ok',$2::uuid,$3,$4,$5,$6::uuid,NULLIF($7,'')::uuid,$8,'schema 99 v2 fixture')`,
		validationID, profile.ProfileID, version, profileDigest, capabilityDigest, actor.UserID, actor.SessionID, auditID); err != nil {
		return fmt.Errorf("insert historical v2 activation fact: %w", err)
	}
	result, err := transaction.Exec(ctx, `UPDATE carlina.installation
		SET media_runtime_activation_generation=1,media_runtime_profile_id=$1::uuid,
			media_runtime_profile_version=$2,media_runtime_profile_digest=$3,
			media_runtime_validation_id=$4,media_runtime_capability_digest=$5
		WHERE singleton AND media_runtime_activation_generation=0`,
		profile.ProfileID, version, profileDigest, validationID, capabilityDigest)
	if err != nil {
		return fmt.Errorf("publish historical v2 installation head: %w", err)
	}
	if result.RowsAffected() != 1 {
		return fmt.Errorf("historical v2 activation fixture updated %d installation heads", result.RowsAffected())
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit historical v2 activation fixture: %w", err)
	}
	return nil
}

func mediaRuntimeMigrationFactsSnapshot(t *testing.T, ctx context.Context, queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) string {
	t.Helper()
	var snapshot string
	err := queryer.QueryRow(ctx, `SELECT jsonb_build_object(
		'profiles',COALESCE((SELECT jsonb_agg(to_jsonb(profile) ORDER BY profile.profile_id)
			FROM carlina.media_runtime_profiles AS profile),'[]'::jsonb),
		'validations',COALESCE((SELECT jsonb_agg((to_jsonb(validation)-'artifact_digest') ORDER BY validation.validation_id)
			FROM carlina.media_runtime_validations AS validation),'[]'::jsonb),
		'activations',COALESCE((SELECT jsonb_agg(to_jsonb(activation) ORDER BY activation.activation_generation,activation.activation_id)
			FROM carlina.media_runtime_activations AS activation),'[]'::jsonb),
		'installation',(SELECT to_jsonb(installation) FROM carlina.installation AS installation WHERE singleton)
	)::text`).Scan(&snapshot)
	if err != nil {
		t.Fatalf("capture media runtime migration JSON snapshot: %v", err)
	}
	return snapshot
}

func testProfileInput() ProfileInput {
	return ProfileInput{MediaStackIdentity: "galleryd.media.test-v1", Limits: Limits{MaximumInspectionSourceBytes: DefaultMaximumInspectionSourceBytes, MaximumSourcePixels: DefaultMaximumSourcePixels, MaximumSourceDimension: DefaultMaximumSourceDimension, MaximumDerivativeBytes: DefaultMaximumDerivativeBytes, MaximumDecodeBytes: DefaultMaximumDecodeBytes, MaximumActiveMediaJobs: DefaultMaximumActiveMediaJobs, MaximumNativeThreadsPerJob: DefaultMaximumNativeThreadsPerJob}}
}

func mediaRuntimeActor(t *testing.T, ctx context.Context, pool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) Actor {
	t.Helper()
	suffix := fmt.Sprintf("%x", time.Now().UnixNano())
	var userID, sessionID string
	err := pool.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name,system_role) VALUES($1,$2,'admin') RETURNING user_id::text`, "mr"+suffix[:12], "Media runtime").Scan(&userID)
	if err != nil {
		t.Fatal(err)
	}
	err = pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,lpad(md5($2),64,'a'),lpad(md5($2),64,'b'),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, userID, suffix).Scan(&sessionID)
	if err != nil {
		t.Fatal(err)
	}
	return Actor{UserID: userID, SessionID: sessionID, RequestID: "media-runtime-test"}
}

func assertMediaRuntimeSQLState(t *testing.T, ctx context.Context, pool interface {
	Begin(context.Context) (pgx.Tx, error)
}, want string, operation func(pgx.Tx) error) {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(context.Background())
	if err = operation(transaction); err == nil {
		err = transaction.Commit(ctx)
	}
	var postgres *pgconn.PgError
	if !errors.As(err, &postgres) || postgres.Code != want {
		t.Fatalf("SQLSTATE = %v, want %s", err, want)
	}
}

func assertMediaRuntimeSQLStates(t *testing.T, ctx context.Context, pool interface {
	Begin(context.Context) (pgx.Tx, error)
}, wants []string, operation func(pgx.Tx) error) {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(context.Background())
	if err = operation(transaction); err == nil {
		err = transaction.Commit(ctx)
	}
	var postgres *pgconn.PgError
	if !errors.As(err, &postgres) {
		t.Fatalf("SQLSTATE = %v, want one of %v", err, wants)
	}
	for _, want := range wants {
		if postgres.Code == want {
			return
		}
	}
	t.Fatalf("SQLSTATE = %s, want one of %v", postgres.Code, wants)
}
