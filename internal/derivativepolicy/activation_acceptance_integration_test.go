//go:build integration

package derivativepolicy

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// TestSchema54RuntimeAndLibraryActivationSerializeRepeatableReadPostgreSQL
// starts both public activation commands behind the same installation row
// lock. The library activation asks for its share lock first, so it publishes
// a binding against the old runtime; the queued runtime activation then makes
// that immutable binding pending. This is a deterministic serialization of a
// real concurrent race, not a sleep-based timing test.
func TestSchema54RuntimeAndLibraryActivationSerializeRepeatableReadPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 4, MinConnections: 3, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	fixture, err := testsupport.NewSchema54Fixture(ctx, pool, testsupport.Schema54Suffix("policy-race"))
	if err != nil {
		t.Fatal(err)
	}
	recommended, err := Build(Selection{Mode: SelectionRecommended})
	if err != nil {
		t.Fatal(err)
	}
	installStatusV3Policy(t, ctx, pool, fixture.LibraryID, recommended, testsupport.Schema54Suffix("race-v3"))
	policyRepository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := Actor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
		CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema54.policy.race"}
	runtimeRepository, err := mediaruntime.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	runtimeActor := mediaruntime.Actor{UserID: actor.UserID, SessionID: actor.SessionID,
		RequestID: "schema54.runtime.race"}
	profile, err := runtimeRepository.StageProfile(ctx, runtimeActor, mediaruntime.ProfileInput{
		MediaStackIdentity: "galleryd.schema54.race-v3",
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
		t.Fatal(err)
	}
	validation, err := runtimeRepository.RecordValidation(ctx, runtimeActor, mediaruntime.ValidationInput{
		ProfileID: profile.ProfileID, ExpectedMediaStackIdentity: profile.MediaStackIdentity,
		Status: "ok", ArtifactDigest: testsupport.SyntheticMediaRuntimeArtifactDigest, Facts: mediaruntime.CapabilityFacts{
			ReleaseSuiteSuccess: true, JPEGQualified: true, WebPQualified: true,
			AVIFQualified: true, JPEGXLQualified: true, ICCQualified: true, RAWQualified: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	setPoolRepeatableRead(t, ctx, pool)

	blocker, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(ctx) //nolint:errcheck
	if _, err := blocker.Exec(ctx, `
		SELECT singleton FROM carlina.installation WHERE singleton FOR UPDATE`); err != nil {
		t.Fatal(err)
	}

	type policyResult struct {
		status Status
		err    error
	}
	policyDone := make(chan policyResult, 1)
	go func() {
		status, activateErr := policyRepository.Activate(ctx, actor, ActivationInput{
			LibraryID: fixture.LibraryID, ExpectedGeneration: 1,
			Selection: Selection{Mode: SelectionRecommended}, IdempotencyKey: "schema54-policy-race",
		})
		policyDone <- policyResult{status: status, err: activateErr}
	}()
	if err := waitForSchema54InstallationWaiter(ctx, pool, 1); err != nil {
		t.Fatal(err)
	}
	runtimeDone := make(chan error, 1)
	go func() {
		_, activateErr := runtimeRepository.Activate(ctx, runtimeActor, mediaruntime.ActivateInput{
			ExpectedGeneration: fixture.RuntimeGeneration, ProfileID: profile.ProfileID,
			ValidationID: validation.ValidationID, Reason: "schema54 deterministic race",
		})
		runtimeDone <- activateErr
	}()
	if err := waitForSchema54InstallationWaiter(ctx, pool, 2); err != nil {
		t.Fatal(err)
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	policyOutcome := <-policyDone
	runtimeErr := <-runtimeDone
	if policyOutcome.err != nil {
		t.Fatalf("library activation race = %#v, %v; want committed first course", policyOutcome.status, policyOutcome.err)
	}
	if runtimeErr != nil {
		t.Fatalf("runtime activation race = %v; want committed second course", runtimeErr)
	}

	var bindingGeneration, bindingRuntimeGeneration, installationGeneration int64
	var executableCount int
	if err := pool.QueryRow(ctx, `
		SELECT state.generation, binding.runtime_activation_generation,
			installation.media_runtime_activation_generation,
			(SELECT count(*) FROM carlina.library_derivative_policy_executable_current
			 WHERE library_id=$1::uuid)
		FROM carlina.library_derivative_policy_states state
		JOIN carlina.library_derivative_policy_bindings binding
		  ON binding.binding_id=state.current_binding_id AND binding.library_id=state.library_id
		CROSS JOIN carlina.installation
		WHERE state.library_id=$1::uuid AND installation.singleton`, fixture.LibraryID).
		Scan(&bindingGeneration, &bindingRuntimeGeneration, &installationGeneration, &executableCount); err != nil {
		t.Fatal(err)
	}
	if bindingGeneration != 2 || bindingRuntimeGeneration != fixture.RuntimeGeneration || installationGeneration != fixture.RuntimeGeneration+1 {
		t.Fatalf("serialized activation heads = binding gen %d/runtime gen %d/installation gen %d; want 2/%d/%d",
			bindingGeneration, bindingRuntimeGeneration, installationGeneration, fixture.RuntimeGeneration, fixture.RuntimeGeneration+1)
	}
	if executableCount != 0 {
		t.Fatalf("stale binding became executable after runtime activation: count=%d", executableCount)
	}
}

func setPoolRepeatableRead(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	connections := make([]*pgxpool.Conn, 0, 3)
	for i := 0; i < 3; i++ {
		connection, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := connection.Exec(ctx, `SET SESSION CHARACTERISTICS AS TRANSACTION ISOLATION LEVEL REPEATABLE READ`); err != nil {
			connection.Release()
			t.Fatal(err)
		}
		connections = append(connections, connection)
	}
	for _, connection := range connections {
		connection.Release()
	}
}

func waitForSchema54InstallationWaiter(ctx context.Context, pool *pgxpool.Pool, minimum int) error {
	for {
		var waiting int
		if err := pool.QueryRow(ctx, `
			SELECT count(DISTINCT lock.pid)
			FROM pg_locks AS lock
			JOIN pg_stat_activity AS activity ON activity.pid=lock.pid
			WHERE NOT lock.granted AND lock.locktype IN ('transactionid','tuple')
			  AND activity.query LIKE '%carlina.installation%'`).Scan(&waiting); err != nil {
			return fmt.Errorf("inspect schema54 installation waiters: %w", err)
		}
		if waiting >= minimum {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for %d schema54 installation waiters: %w", minimum, ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// TestSchema54ActivationLifecyclePostgreSQL exercises the public activation
// command against the exact schema-52 -> schema-53 starting state. It keeps
// the selected head and executable view distinct: a runtime-head change makes
// the old library binding pending until an explicit, CAS-fenced reactivation.
func TestSchema54ActivationLifecyclePostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 10, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	fixture, err := testsupport.NewSchema54Fixture(ctx, pool, testsupport.Schema54Suffix("policy"))
	if err != nil {
		t.Fatal(err)
	}
	legacyBytes := readFrozenCanonical(t, "frozen-v3-recommended.json")
	recommended, err := ValidateStoredV3(storedV3InputForCanonical(t, legacyBytes))
	if err != nil {
		t.Fatal(err)
	}
	// Schema 52's migration fixture starts at v1. Convert that historical
	// pointer to the exact generation-one effort-6 V3 selection before exercising the
	// schema-54 command; the helper keeps the migration fact deliberately
	// outside the production activation path.
	installStatusV3Policy(t, ctx, pool, fixture.LibraryID, recommended, testsupport.Schema54Suffix("initial-v3"))
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := Actor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
		CSRFHash: fixture.Actor.CSRFHash, RequestID: fixture.Actor.RequestID}

	initial, err := repository.Status(ctx, actor, fixture.LibraryID)
	if err != nil || initial.State != StatePendingActivation || initial.Generation != 1 {
		t.Fatalf("initial schema54 status = %#v, %v; want pending generation one", initial, err)
	}

	active, err := repository.Activate(ctx, actor, ActivationInput{
		LibraryID: fixture.LibraryID, ExpectedGeneration: 1,
		Selection: Selection{Mode: SelectionRecommended}, IdempotencyKey: "policy-generation-two",
	})
	if err != nil || active.State != StateActive || active.Generation != 2 {
		t.Fatalf("initial library activation = %#v, %v; want active generation two", active, err)
	}
	current, err := Build(Selection{Mode: SelectionRecommended})
	if err != nil {
		t.Fatal(err)
	}
	var legacyCanonical, currentDigest string
	var legacyEffort, currentEffort int
	if err := pool.QueryRow(ctx, `
		SELECT historical.canonical_definition, historical_format.effort,
			binding.policy_definition_digest, current_format.effort
		FROM carlina.derivative_policy_v3_definitions historical
		JOIN carlina.derivative_formats historical_format
		  ON historical_format.policy_id=historical.policy_id AND historical_format.format_key='avif'
		JOIN carlina.library_derivative_policy_executable_current binding ON binding.library_id=$1::uuid
		JOIN carlina.derivative_formats current_format
		  ON current_format.policy_id=binding.policy_id AND current_format.format_key='avif'
		WHERE historical.definition_digest=$2`, fixture.LibraryID, recommended.Digest).
		Scan(&legacyCanonical, &legacyEffort, &currentDigest, &currentEffort); err != nil {
		t.Fatal(err)
	}
	if legacyCanonical != string(legacyBytes) || legacyEffort != 6 || currentEffort != 4 ||
		currentDigest != current.Digest || currentDigest == recommended.Digest {
		t.Fatal("activation did not preserve the immutable legacy encoding beside its current successor")
	}
	var firstBinding, firstRuntime string
	if err := pool.QueryRow(ctx, `
		SELECT binding_id::text, runtime_profile_digest
		FROM carlina.library_derivative_policy_bindings
		WHERE library_id=$1::uuid AND generation=2`, fixture.LibraryID).Scan(&firstBinding, &firstRuntime); err != nil {
		t.Fatal(err)
	}
	if firstBinding == "" || firstRuntime == "" {
		t.Fatal("active binding did not retain its exact runtime tuple")
	}
	var executableCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.library_derivative_policy_executable_current
		WHERE library_id=$1::uuid AND binding_id=$2::uuid`, fixture.LibraryID, firstBinding).Scan(&executableCount); err != nil {
		t.Fatal(err)
	}
	if executableCount != 1 {
		t.Fatalf("executable binding count = %d, want one", executableCount)
	}
	// The deferred head witness must reject a direct state rewrite that claims
	// a new generation without publishing its matching immutable binding.
	stateRewrite, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stateRewrite.Exec(ctx, `
		UPDATE carlina.library_derivative_policy_states
		SET generation=generation+1, updated_at=clock_timestamp()
		WHERE library_id=$1::uuid`, fixture.LibraryID); err != nil {
		_ = stateRewrite.Rollback(ctx)
		t.Fatalf("inconsistent state rewrite was rejected before commit: %v", err)
	}
	commitErr := stateRewrite.Commit(ctx)
	if commitErr == nil {
		t.Fatal("inconsistent library policy state rewrite committed")
	}
	var postgresError *pgconn.PgError
	if !errors.As(commitErr, &postgresError) || postgresError.Code != "23514" {
		t.Fatalf("inconsistent state rewrite commit error = %v, want SQLSTATE 23514", commitErr)
	}

	// An unscoped automatic row is a deliberate negative: schema 54 must not
	// infer authority from policy_id or the selected compatibility pointer.
	if err := insertUnscopedDerivativeOperation(ctx, pool, fixture.LibraryID, testsupport.Schema54Suffix("unscoped")); err == nil {
		t.Fatal("unscoped derivative operation was accepted")
	}

	runtimeRepository, err := mediaruntime.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	runtimeActor := mediaruntime.Actor{UserID: actor.UserID, SessionID: actor.SessionID, RequestID: "policy.runtime.recheck"}
	profile, err := runtimeRepository.StageProfile(ctx, runtimeActor, mediaruntime.ProfileInput{
		MediaStackIdentity: "galleryd.schema54.recheck-v1",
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
		t.Fatal(err)
	}
	facts := mediaruntime.CapabilityFacts{ReleaseSuiteSuccess: true, JPEGQualified: true, WebPQualified: true,
		AVIFQualified: true, JPEGXLQualified: true, ICCQualified: true, RAWQualified: true}
	validation, err := runtimeRepository.RecordValidation(ctx, runtimeActor, mediaruntime.ValidationInput{
		ProfileID: profile.ProfileID, ExpectedMediaStackIdentity: profile.MediaStackIdentity,
		Status: "ok", ArtifactDigest: testsupport.SyntheticMediaRuntimeArtifactDigest, Facts: facts,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeRepository.Activate(ctx, runtimeActor, mediaruntime.ActivateInput{
		ExpectedGeneration: fixture.RuntimeGeneration, ProfileID: profile.ProfileID, ValidationID: validation.ValidationID,
		Reason: "schema54 pending reactivation",
	}); err != nil {
		t.Fatal(err)
	}
	pending, err := repository.Status(ctx, actor, fixture.LibraryID)
	if err != nil || pending.State != StatePendingActivation || pending.Generation != 2 {
		t.Fatalf("status after runtime activation = %#v, %v; want pending generation two", pending, err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.library_derivative_policy_executable_current
		WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&executableCount); err != nil {
		t.Fatal(err)
	}
	if executableCount != 0 {
		t.Fatalf("executable binding count after runtime change = %d, want zero", executableCount)
	}

	// The same policy is explicitly reactivated under generation three. Its
	// idempotency key and binding identity are distinct from generation two.
	second, err := repository.Activate(ctx, actor, ActivationInput{
		LibraryID: fixture.LibraryID, ExpectedGeneration: 2,
		Selection: Selection{Mode: SelectionRecommended}, IdempotencyKey: "policy-generation-three",
	})
	if err != nil || second.State != StateActive || second.Generation != 3 {
		t.Fatalf("reactivation = %#v, %v; want active generation three", second, err)
	}
	var secondBinding, secondRuntime, secondKey string
	if err := pool.QueryRow(ctx, `
		SELECT binding_id::text, runtime_profile_digest, idempotency_key
		FROM carlina.library_derivative_policy_bindings
		WHERE library_id=$1::uuid AND generation=3`, fixture.LibraryID).Scan(&secondBinding, &secondRuntime, &secondKey); err != nil {
		t.Fatal(err)
	}
	if secondBinding == firstBinding || secondRuntime == firstRuntime || secondKey == "policy-generation-two" {
		t.Fatalf("reactivation identity = binding %s runtime %s key %s; expected fresh identity", secondBinding, secondRuntime, secondKey)
	}
	if _, err := repository.Activate(ctx, actor, ActivationInput{
		LibraryID: fixture.LibraryID, ExpectedGeneration: 3,
		Selection: Selection{Mode: SelectionRecommended}, IdempotencyKey: "policy-generation-three",
	}); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("replayed generation-three command with changed CAS = %v, want replay conflict", err)
	}
}
