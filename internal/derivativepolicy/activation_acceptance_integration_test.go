//go:build integration

package derivativepolicy

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// TestSchema54ActivationLifecyclePostgreSQL exercises the public activation
// command against the state that a new library starts with.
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
	if err != nil || initial.State != StateActive || initial.Generation != 1 {
		t.Fatalf("initial schema54 status = %#v, %v; want active generation one", initial, err)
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
	var firstBinding string
	if err := pool.QueryRow(ctx, `
		SELECT binding_id::text
		FROM carlina.library_derivative_policy_bindings
		WHERE library_id=$1::uuid AND generation=2`, fixture.LibraryID).Scan(&firstBinding); err != nil {
		t.Fatal(err)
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

	// The same policy is explicitly reactivated under generation three. Its
	// idempotency key and binding identity are distinct from generation two.
	second, err := repository.Activate(ctx, actor, ActivationInput{
		LibraryID: fixture.LibraryID, ExpectedGeneration: 2,
		Selection: Selection{Mode: SelectionRecommended}, IdempotencyKey: "policy-generation-three",
	})
	if err != nil || second.State != StateActive || second.Generation != 3 {
		t.Fatalf("reactivation = %#v, %v; want active generation three", second, err)
	}
	var secondBinding, secondKey string
	if err := pool.QueryRow(ctx, `
		SELECT binding_id::text, idempotency_key
		FROM carlina.library_derivative_policy_bindings
		WHERE library_id=$1::uuid AND generation=3`, fixture.LibraryID).Scan(&secondBinding, &secondKey); err != nil {
		t.Fatal(err)
	}
	if secondBinding == firstBinding || secondKey == "policy-generation-two" {
		t.Fatalf("reactivation identity = binding %s key %s; expected fresh identity", secondBinding, secondKey)
	}
	if _, err := repository.Activate(ctx, actor, ActivationInput{
		LibraryID: fixture.LibraryID, ExpectedGeneration: 3,
		Selection: Selection{Mode: SelectionRecommended}, IdempotencyKey: "policy-generation-three",
	}); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("replayed generation-three command with changed CAS = %v, want replay conflict", err)
	}
}
