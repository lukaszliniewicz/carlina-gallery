//go:build integration

package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// TestDerivativePreparationPublicationAuthorityLocksPostgreSQL proves the
// direct-DML validator's authority fence.  The helper is called by both run
// and command deferred publication validators, so these are two-session
// publication/revocation interleavings rather than a merely advisory read.
func TestDerivativePreparationPublicationAuthorityLocksPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 5, MinConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	fixture, err := testsupport.NewSchema54Fixture(ctx, pool, testsupport.Schema54Suffix("derprep-authority"))
	if err != nil {
		t.Fatal(err)
	}

	// A revoke that obtains its row lock first must make the later deferred
	// publication authority check wait, then fail closed.
	revokeFirst, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = revokeFirst.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='derivative_preparation_test' WHERE session_id=$1::uuid`, fixture.Actor.SessionID); err != nil {
		t.Fatal(err)
	}
	publication, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	publicationResult := make(chan error, 1)
	go func() {
		_, queryErr := publication.Exec(ctx, `SELECT carlina.require_library_derivative_preparation_live_actor($1::uuid,$2::uuid,$3::uuid,$4)`, fixture.LibraryID, fixture.Actor.UserID, fixture.Actor.SessionID, fixture.Actor.CSRFHash)
		publicationResult <- queryErr
	}()
	select {
	case err = <-publicationResult:
		t.Fatalf("publication authority check did not wait behind revoke: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err = revokeFirst.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-publicationResult; err == nil {
		t.Fatal("publication authority check succeeded after revoke committed")
	}
	_ = publication.Rollback(ctx)

	var liveSession string
	if err = pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) SELECT user_id,repeat('c',64),repeat('d',64),auth_revision,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours' FROM carlina.users WHERE user_id=$1::uuid RETURNING session_id::text`, fixture.Actor.UserID).Scan(&liveSession); err != nil {
		t.Fatal(err)
	}
	publicationFirst, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = publicationFirst.Exec(ctx, `SELECT carlina.require_library_derivative_preparation_live_actor($1::uuid,$2::uuid,$3::uuid,$4)`, fixture.LibraryID, fixture.Actor.UserID, liveSession, "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"); err != nil {
		t.Fatal(err)
	}
	revokeWait, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	revokeResult := make(chan error, 1)
	go func() {
		_, updateErr := revokeWait.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='derivative_preparation_test' WHERE session_id=$1::uuid`, liveSession)
		revokeResult <- updateErr
	}()
	select {
	case err = <-revokeResult:
		t.Fatalf("revoke did not wait behind publication authority lock: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err = publicationFirst.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-revokeResult; err != nil {
		t.Fatal(err)
	}
	if err = revokeWait.Commit(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatal(err)
	}
}

func TestDerivativePreparationFailRejectsCrossRunPayloadPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 6, MinConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	first, err := testsupport.NewSchema54Fixture(ctx, pool, testsupport.Schema54Suffix("derprep-fail-a"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := testsupport.NewSchema54Fixture(ctx, pool, testsupport.Schema54Suffix("derprep-fail-b"))
	if err != nil {
		t.Fatal(err)
	}
	policyID := ensureBrowserNegotiationV3Policy(t, ctx, pool)
	policyRepository, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []testsupport.Schema54Fixture{first, second} {
		if err = testsupport.SetLibraryPolicyWithMigrationBinding(ctx, pool, fixture.LibraryID, policyID); err != nil {
			t.Fatal(err)
		}
		actor := derivativepolicy.Actor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "derprep-fail-policy"}
		if _, err = policyRepository.Activate(ctx, actor, derivativepolicy.ActivationInput{LibraryID: fixture.LibraryID, ExpectedGeneration: 1, Selection: derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended}, IdempotencyKey: "derprep-fail-policy-" + fixture.LibraryID}); err != nil {
			t.Fatal(err)
		}
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []testsupport.Schema54Fixture{first, second} {
		actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "derprep-fail-start"}
		if _, err = repository.StartDerivativePreparation(ctx, actor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "derprep-fail-start-" + fixture.LibraryID}); err != nil {
			t.Fatal(err)
		}
	}
	payload, err := json.Marshal(derivativePreparationPayload{RunID: mustDerivativePreparationRunID(t, ctx, pool, second.LibraryID), LibraryID: second.LibraryID})
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = jobRepository.Enqueue(ctx, jobs.EnqueueRequest{Queue: "media", Kind: DerivativePreparationJobKind, Payload: payload, Priority: 100, MaxAttempts: 1, IdempotencyKey: "derprep-fail-unlinked-" + second.LibraryID}); err != nil {
		t.Fatal(err)
	}
	job, found, err := jobRepository.ClaimKind(ctx, "media", DerivativePreparationJobKind, "derprep-fail-worker")
	if err != nil || !found {
		t.Fatalf("claim malformed coordinator: found=%t err=%v", found, err)
	}
	if _, err = repository.FailDerivativePreparation(ctx, job, jobs.Failure{Code: "derivative_preparation.test", Message: "cross-run payload", Retryable: true}); err != nil {
		t.Fatal(err)
	}
	var runState, jobState string
	if err = pool.QueryRow(ctx, `SELECT state FROM carlina.library_derivative_preparation_runs WHERE library_id=$1::uuid`, second.LibraryID).Scan(&runState); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT state FROM carlina.jobs WHERE job_id=$1::uuid`, job.ID).Scan(&jobState); err != nil {
		t.Fatal(err)
	}
	if runState != "queued" || jobState != string(jobs.StateDead) {
		t.Fatalf("unlinked cross-run failure = run=%q job=%q", runState, jobState)
	}
	// Do not leave the two legitimate coordinators queued in the shared package
	// database: later acceptance cases claim by kind and must never inherit this
	// test's work.
	for _, fixture := range []testsupport.Schema54Fixture{first, second} {
		actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "derprep-fail-cleanup"}
		if _, err = repository.CancelDerivativePreparation(ctx, actor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 1, IdempotencyKey: "derprep-fail-cleanup-" + fixture.LibraryID}); err != nil {
			t.Fatal(err)
		}
	}
}

func mustDerivativePreparationRunID(t *testing.T, ctx context.Context, pool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, libraryID string) string {
	t.Helper()
	var runID string
	if err := pool.QueryRow(ctx, `SELECT run_id::text FROM carlina.library_derivative_preparation_runs WHERE library_id=$1::uuid`, libraryID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	return runID
}
