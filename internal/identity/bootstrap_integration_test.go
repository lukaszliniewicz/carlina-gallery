//go:build integration

package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestBootstrapProofLifecycleAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var existingUsers int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.users`).Scan(&existingUsers); err != nil {
		t.Fatal(err)
	}
	if existingUsers != 0 {
		t.Skipf("bootstrap-proof integration requires an isolated database with no users; found %d", existingUsers)
	}
	var existingProofs int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.bootstrap_proofs`).Scan(&existingProofs); err != nil {
		t.Fatal(err)
	}
	if existingProofs != 0 {
		t.Skipf("bootstrap-proof integration requires an empty bootstrap ledger; found %d proof rows", existingProofs)
	}
	if err := clearBootstrapIntegrationState(ctx, pool); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupContext, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		_ = clearBootstrapIntegrationState(cleanupContext, pool)
	})

	hasher, err := NewArgon2idHasher(Argon2Parameters{
		Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC)
	now := base
	countingHasher := &bootstrapCountingPasswordHasher{delegate: hasher}
	repository, err := New(pool, countingHasher, bootstrapIntegrationSessionPolicy())
	if err != nil {
		t.Fatal(err)
	}
	repository.now = func() time.Time { return now }
	requestID := "bootstrap-proof-integration"

	// A public-shape but unknown cookie must be rejected before it can occupy
	// the shared Argon2 password workers used by ordinary authentication.
	hashCalls := countingHasher.hashCalls.Load()
	if _, err := repository.CreateBootstrapAdmin(ctx, strings.Repeat("A", 43), BootstrapInput{
		Username: "unknown.admin", DisplayName: "Unknown Admin", Password: []byte("a valid bootstrap password"),
	}, "integration", requestID); !errors.Is(err, ErrBootstrapUnavailable) {
		t.Fatalf("unknown bootstrap cookie = %v", err)
	}
	if got := countingHasher.hashCalls.Load(); got != hashCalls {
		t.Fatalf("unknown bootstrap cookie invoked password hash %d time(s)", got-hashCalls)
	}

	proof, err := repository.IssueBootstrapProof(ctx, requestID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.IssueBootstrapProof(ctx, requestID); !errors.Is(err, ErrBootstrapPending) {
		t.Fatalf("implicit bootstrap proof replacement = %v", err)
	}
	claim, err := repository.ClaimBootstrapProof(ctx, proof.Proof, requestID)
	if err != nil {
		t.Fatal(err)
	}
	reconstructed, err := New(pool, hasher, bootstrapIntegrationSessionPolicy())
	if err != nil {
		t.Fatal(err)
	}
	reconstructed.now = func() time.Time { return now }
	status, err := reconstructed.BootstrapStatus(ctx, claim.Cookie)
	if err != nil || status.State != BootstrapStateClaimed || status.ExpiresAt == nil || !status.ExpiresAt.Equal(claim.ExpiresAt) {
		t.Fatalf("reconstructed BootstrapStatus() = %+v, %v", status, err)
	}
	if _, err := repository.ClaimBootstrapProof(ctx, claim.Cookie, requestID); !errors.Is(err, ErrBootstrapUnavailable) {
		t.Fatalf("cookie cross-wired as proof = %v", err)
	}
	if _, err := repository.CreateBootstrapAdmin(ctx, proof.Proof, BootstrapInput{
		Username: "rollback.admin", DisplayName: "Rollback Admin", Password: []byte("a valid bootstrap password"),
	}, "integration", requestID); !errors.Is(err, ErrBootstrapUnavailable) {
		t.Fatalf("proof cross-wired as cookie = %v", err)
	}

	// Cancel immediately after the pre-transaction password hash has finished.
	// The transaction has already established the bootstrap row locks when it
	// next calls now, so this forces its first user write to roll back.
	rollbackContext, rollbackCancel := context.WithCancel(ctx)
	rollbackRepository := *repository
	rollbackRepository.now = func() time.Time {
		rollbackCancel()
		return now
	}
	_, err = rollbackRepository.CreateBootstrapAdmin(rollbackContext, claim.Cookie, BootstrapInput{
		Username: "rollback.admin", DisplayName: "Rollback Admin", Password: []byte("a valid bootstrap password"),
	}, "integration", requestID)
	rollbackCancel()
	if err == nil {
		t.Fatal("cancelled bootstrap creation unexpectedly succeeded")
	}
	assertBootstrapNoPartialAdmin(t, ctx, pool, "claimed", "claimed")
	if err := clearBootstrapIntegrationState(ctx, pool); err != nil {
		t.Fatal(err)
	}

	// Expiry is written as an explicit terminal state rather than inferred only
	// at read time.
	now = base
	expiring, err := repository.IssueBootstrapProof(ctx, requestID)
	if err != nil {
		t.Fatal(err)
	}
	now = expiring.ExpiresAt
	if _, err := repository.ClaimBootstrapProof(ctx, expiring.Proof, requestID); !errors.Is(err, ErrBootstrapUnavailable) {
		t.Fatalf("expired proof claim = %v", err)
	}
	assertBootstrapStates(t, ctx, pool, "expired", "")
	if err := clearBootstrapIntegrationState(ctx, pool); err != nil {
		t.Fatal(err)
	}

	// A claimed but abandoned browser flow is invalidated only by the explicit
	// operator rotation action.
	now = base
	abandoned, err := repository.IssueBootstrapProof(ctx, requestID)
	if err != nil {
		t.Fatal(err)
	}
	abandonedClaim, err := repository.ClaimBootstrapProof(ctx, abandoned.Proof, requestID)
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := repository.RotateBootstrapProof(ctx, requestID)
	if err != nil {
		t.Fatal(err)
	}
	oldStatus, err := repository.BootstrapStatus(ctx, abandonedClaim.Cookie)
	if err != nil || oldStatus.State != BootstrapStateExpired {
		t.Fatalf("rotated claim status = %+v, %v", oldStatus, err)
	}
	if _, err := repository.CreateBootstrapAdmin(ctx, abandonedClaim.Cookie, BootstrapInput{
		Username: "old.admin", DisplayName: "Old Admin", Password: []byte("a valid bootstrap password"),
	}, "integration", requestID); !errors.Is(err, ErrBootstrapUnavailable) {
		t.Fatalf("rotated claim accepted = %v", err)
	}
	if _, err := repository.ClaimBootstrapProof(ctx, replacement.Proof, requestID); err != nil {
		t.Fatalf("replacement proof claim = %v", err)
	}
	if err := clearBootstrapIntegrationState(ctx, pool); err != nil {
		t.Fatal(err)
	}

	// Invalid form submissions share the proof/session attempt budget and make
	// its terminal outcome intentionally indistinguishable from a bad cookie.
	now = base
	attemptProof, err := repository.IssueBootstrapProof(ctx, requestID)
	if err != nil {
		t.Fatal(err)
	}
	attemptClaim, err := repository.ClaimBootstrapProof(ctx, attemptProof.Proof, requestID)
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < bootstrapAttemptLimit; attempt++ {
		_, attemptErr := repository.CreateBootstrapAdmin(ctx, attemptClaim.Cookie, BootstrapInput{
			Username: "attempt.admin", DisplayName: "Attempt Admin", Password: []byte("short"),
		}, "integration", requestID)
		if attempt+1 == bootstrapAttemptLimit {
			if !errors.Is(attemptErr, ErrBootstrapUnavailable) {
				t.Fatalf("attempt exhaustion = %v", attemptErr)
			}
		} else if !errors.Is(attemptErr, ErrInvalidInput) {
			t.Fatalf("attempt %d = %v", attempt+1, attemptErr)
		}
	}
	if _, err := repository.CreateBootstrapAdmin(ctx, attemptClaim.Cookie, BootstrapInput{
		Username: "attempt.admin", DisplayName: "Attempt Admin", Password: []byte("a valid bootstrap password"),
	}, "integration", requestID); !errors.Is(err, ErrBootstrapUnavailable) {
		t.Fatalf("exhausted claim accepted = %v", err)
	}
	assertBootstrapStates(t, ctx, pool, "expired", "expired")
	if err := clearBootstrapIntegrationState(ctx, pool); err != nil {
		t.Fatal(err)
	}

	// Two browser submissions obtain exactly one administrator and only the
	// winner obtains the normal browser session.
	now = base
	browserProof, err := repository.IssueBootstrapProof(ctx, requestID)
	if err != nil {
		t.Fatal(err)
	}
	browserClaim, err := repository.ClaimBootstrapProof(ctx, browserProof.Proof, requestID)
	if err != nil {
		t.Fatal(err)
	}
	browserResults := make(chan bootstrapCreateResult, 2)
	var browserGroup sync.WaitGroup
	for index := 0; index < 2; index++ {
		browserGroup.Add(1)
		go func(index int) {
			defer browserGroup.Done()
			issued, createErr := repository.CreateBootstrapAdmin(ctx, browserClaim.Cookie, BootstrapInput{
				Username: fmt.Sprintf("browser%d.admin", index), DisplayName: "Browser Admin",
				Password: []byte("a valid bootstrap password"),
			}, "integration", requestID)
			browserResults <- bootstrapCreateResult{issued: issued, err: createErr}
		}(index)
	}
	browserGroup.Wait()
	close(browserResults)
	assertExactlyOneBootstrapSuccess(t, browserResults)
	assertBootstrapUserCount(t, ctx, pool, 1)
	assertBootstrapAuditRedacted(t, ctx, pool, requestID, browserProof.Proof, browserClaim.Cookie)
	if err := clearBootstrapIntegrationState(ctx, pool); err != nil {
		t.Fatal(err)
	}

	// The existing direct CLI method and the browser authority share the same
	// advisory lock, so either may win but both cannot create an administrator.
	now = base
	cliProof, err := repository.IssueBootstrapProof(ctx, requestID)
	if err != nil {
		t.Fatal(err)
	}
	cliClaim, err := repository.ClaimBootstrapProof(ctx, cliProof.Proof, requestID)
	if err != nil {
		t.Fatal(err)
	}
	// Pause browser creation after its users predicate while it owns the advisory
	// lock. The CLI then establishes a Serializable snapshot before waiting;
	// its post-wait insert must retry and classify the committed browser winner.
	browserLocked := make(chan struct{})
	releaseBrowser := make(chan struct{})
	var releaseBrowserOnce sync.Once
	unblockBrowser := func() { releaseBrowserOnce.Do(func() { close(releaseBrowser) }) }
	defer unblockBrowser()
	var bootstrapClockCalls atomic.Int32
	repository.now = func() time.Time {
		if bootstrapClockCalls.Add(1) == 2 { // precheck, then the creation transaction
			close(browserLocked)
			select {
			case <-releaseBrowser:
			case <-ctx.Done():
			}
		}
		return base
	}
	cliResult := make(chan error, 1)
	browserResult := make(chan bootstrapCreateResult, 1)
	go func() {
		issued, bootstrapErr := repository.CreateBootstrapAdmin(ctx, cliClaim.Cookie, BootstrapInput{
			Username: "browser.cli", DisplayName: "Browser CLI Admin", Password: []byte("a valid bootstrap password"),
		}, "integration", requestID)
		browserResult <- bootstrapCreateResult{issued: issued, err: bootstrapErr}
	}()
	select {
	case <-browserLocked:
	case <-ctx.Done():
		t.Fatal("browser bootstrap did not reach its locked creation barrier")
	}
	go func() {
		_, bootstrapErr := repository.BootstrapAdmin(ctx, BootstrapInput{
			Username: "cli.admin", DisplayName: "CLI Admin", Password: []byte("a valid bootstrap password"),
		}, requestID)
		cliResult <- bootstrapErr
	}()
	waitContext, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		if err := pool.QueryRow(waitContext, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database() AND pid <> pg_backend_pid()
				  AND wait_event_type = 'Lock'
				  AND query LIKE '%pg_advisory_xact_lock%'
			)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case <-ticker.C:
		case <-waitContext.Done():
			t.Fatal("CLI bootstrap did not wait on browser authority")
		}
	}
	unblockBrowser()
	cliErr := <-cliResult
	browserCreate := <-browserResult
	repository.now = func() time.Time { return now }
	if browserCreate.err != nil {
		t.Fatalf("locked browser bootstrap did not win: %v", browserCreate.err)
	}
	if (cliErr == nil) == (browserCreate.err == nil) {
		t.Fatalf("CLI/browser bootstrap results = %v, %v; want exactly one success", cliErr, browserCreate.err)
	}
	if cliErr != nil && !errors.Is(cliErr, ErrAlreadyBootstrapped) {
		t.Fatalf("CLI bootstrap loser = %v", cliErr)
	}
	if browserCreate.err != nil && !errors.Is(browserCreate.err, ErrAlreadyBootstrapped) {
		t.Fatalf("browser bootstrap loser = %v", browserCreate.err)
	}
	assertBootstrapUserCount(t, ctx, pool, 1)
	status, err = repository.BootstrapStatus(ctx, cliClaim.Cookie)
	if err != nil || status.State != BootstrapStateClosed {
		t.Fatalf("status after direct/bootstrap race = %+v, %v", status, err)
	}
	if err := clearBootstrapIntegrationState(ctx, pool); err != nil {
		t.Fatal(err)
	}

	// Verification uses the database clock rather than the test's earlier
	// historical lifecycle clock, and never mutates or explains a non-usable
	// proof. These cases model root recovery of a complete local artifact.
	repository.now = time.Now
	verificationProof, err := repository.IssueBootstrapProof(ctx, requestID)
	if err != nil {
		t.Fatal(err)
	}
	verification, err := repository.VerifyBootstrapProof(ctx, verificationProof.Proof)
	if err != nil || verification.State != BootstrapProofVerificationUsable {
		t.Fatalf("current issued proof verification = %+v, %v", verification, err)
	}
	verification, err = repository.VerifyBootstrapProof(ctx, strings.Repeat("A", 43))
	if err != nil || verification.State != BootstrapProofVerificationPending {
		t.Fatalf("wrong proof verification = %+v, %v", verification, err)
	}
	_, err = repository.ClaimBootstrapProof(ctx, verificationProof.Proof, requestID)
	if err != nil {
		t.Fatal(err)
	}
	verification, err = repository.VerifyBootstrapProof(ctx, verificationProof.Proof)
	if err != nil || verification.State != BootstrapProofVerificationPending {
		t.Fatalf("claimed proof verification = %+v, %v", verification, err)
	}
	if err := clearBootstrapIntegrationState(ctx, pool); err != nil {
		t.Fatal(err)
	}

	expiredVerification, err := repository.IssueBootstrapProof(ctx, requestID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.bootstrap_proofs
		SET issued_at = clock_timestamp() - interval '2 seconds',
			proof_expires_at = clock_timestamp() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	verification, err = repository.VerifyBootstrapProof(ctx, expiredVerification.Proof)
	if err != nil || verification.State != BootstrapProofVerificationPending {
		t.Fatalf("expired proof verification = %+v, %v", verification, err)
	}
	if err := clearBootstrapIntegrationState(ctx, pool); err != nil {
		t.Fatal(err)
	}

	oldVerification, err := repository.IssueBootstrapProof(ctx, requestID)
	if err != nil {
		t.Fatal(err)
	}
	newVerification, err := repository.RotateBootstrapProof(ctx, requestID)
	if err != nil {
		t.Fatal(err)
	}
	verification, err = repository.VerifyBootstrapProof(ctx, oldVerification.Proof)
	if err != nil || verification.State != BootstrapProofVerificationPending {
		t.Fatalf("rotated old proof verification = %+v, %v", verification, err)
	}
	verification, err = repository.VerifyBootstrapProof(ctx, newVerification.Proof)
	if err != nil || verification.State != BootstrapProofVerificationUsable {
		t.Fatalf("rotated current proof verification = %+v, %v", verification, err)
	}
	if err := clearBootstrapIntegrationState(ctx, pool); err != nil {
		t.Fatal(err)
	}

	closedVerification, err := repository.IssueBootstrapProof(ctx, requestID)
	if err != nil {
		t.Fatal(err)
	}
	closedClaim, err := repository.ClaimBootstrapProof(ctx, closedVerification.Proof, requestID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CreateBootstrapAdmin(ctx, closedClaim.Cookie, BootstrapInput{
		Username: "verify.admin", DisplayName: "Verify Admin", Password: []byte("a valid bootstrap password"),
	}, "integration", requestID); err != nil {
		t.Fatal(err)
	}
	hashCalls = countingHasher.hashCalls.Load()
	if _, err := repository.CreateBootstrapAdmin(ctx, closedClaim.Cookie, BootstrapInput{
		Username: "closed.admin", DisplayName: "Closed Admin", Password: []byte("another valid bootstrap password"),
	}, "integration", requestID); !errors.Is(err, ErrAlreadyBootstrapped) {
		t.Fatalf("closed bootstrap = %v", err)
	}
	if got := countingHasher.hashCalls.Load(); got != hashCalls {
		t.Fatalf("closed bootstrap invoked password hash %d time(s)", got-hashCalls)
	}
	verification, err = repository.VerifyBootstrapProof(ctx, closedVerification.Proof)
	if err != nil || verification.State != BootstrapProofVerificationClosed {
		t.Fatalf("post-admin proof verification = %+v, %v", verification, err)
	}
	failedPool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 1, MinConnections: 0, ConnectTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	failedPool.Close()
	failedRepository := *repository
	failedRepository.pool = failedPool
	if _, err := failedRepository.VerifyBootstrapProof(ctx, closedVerification.Proof); err == nil {
		t.Fatal("closed database verification unexpectedly succeeded")
	}
}

type bootstrapCreateResult struct {
	issued IssuedSession
	err    error
}

type bootstrapCountingPasswordHasher struct {
	delegate  PasswordHasher
	hashCalls atomic.Int64
}

func (hasher *bootstrapCountingPasswordHasher) Hash(password []byte) (string, error) {
	hasher.hashCalls.Add(1)
	return hasher.delegate.Hash(password)
}

func (hasher *bootstrapCountingPasswordHasher) Verify(password []byte, encoded string) (bool, error) {
	return hasher.delegate.Verify(password, encoded)
}

func bootstrapIntegrationSessionPolicy() SessionPolicy {
	return SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: 2 * time.Minute,
		PasswordConcurrency: 2, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}
}

func assertExactlyOneBootstrapSuccess(t *testing.T, results <-chan bootstrapCreateResult) {
	t.Helper()
	successes := 0
	for result := range results {
		if result.err == nil {
			successes++
			if result.issued.Token == "" || result.issued.CSRFToken == "" {
				t.Fatal("successful browser bootstrap did not return an ordinary session")
			}
			continue
		}
		if !errors.Is(result.err, ErrAlreadyBootstrapped) {
			t.Fatalf("browser bootstrap loser = %v", result.err)
		}
	}
	if successes != 1 {
		t.Fatalf("bootstrap successes = %d, want 1", successes)
	}
}

func assertBootstrapNoPartialAdmin(t *testing.T, ctx context.Context, pool *pgxpool.Pool, proofState, sessionState string) {
	t.Helper()
	assertBootstrapUserCount(t, ctx, pool, 0)
	assertBootstrapStates(t, ctx, pool, proofState, sessionState)
}

func assertBootstrapUserCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, want int) {
	t.Helper()
	var got int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.users`).Scan(&got); err != nil || got != want {
		t.Fatalf("bootstrap user count = %d, %v; want %d", got, err, want)
	}
}

func assertBootstrapStates(t *testing.T, ctx context.Context, pool *pgxpool.Pool, proofState, sessionState string) {
	t.Helper()
	var proof string
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.bootstrap_proofs ORDER BY issued_at DESC LIMIT 1`).Scan(&proof); err != nil || proof != proofState {
		t.Fatalf("bootstrap proof state = %q, %v; want %q", proof, err, proofState)
	}
	if sessionState == "" {
		return
	}
	var session string
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.bootstrap_sessions ORDER BY claimed_at DESC LIMIT 1`).Scan(&session); err != nil || session != sessionState {
		t.Fatalf("bootstrap session state = %q, %v; want %q", session, err, sessionState)
	}
}

func assertBootstrapAuditRedacted(t *testing.T, ctx context.Context, pool *pgxpool.Pool, requestID, proof, cookie string) {
	t.Helper()
	var audit string
	if err := pool.QueryRow(ctx, `
		SELECT coalesce(string_agg(details::text || coalesce(request_id, ''), ' '), '')
		FROM carlina.audit_events
		WHERE subject_id = $1 OR request_id = $2`, bootstrapAuditSubject, requestID).Scan(&audit); err != nil {
		t.Fatal(err)
	}
	for _, prohibited := range []string{
		proof, cookie,
		hashBootstrapToken(bootstrapProofHashV1, proof),
		hashBootstrapToken(bootstrapCookieHashV1, cookie),
	} {
		if strings.Contains(audit, prohibited) {
			t.Fatalf("bootstrap audit contains protected credential material")
		}
	}
}

func clearBootstrapIntegrationState(ctx context.Context, pool *pgxpool.Pool) error {
	// This integration test requires an otherwise empty database and runs only
	// against its disposable URL. Proofs and pre-auth sessions deliberately
	// carry mutually restrictive state-shape references, so truncate both test
	// tables together before deleting a consumed test user.
	transaction, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if _, err := transaction.Exec(ctx, `DELETE FROM carlina.audit_events WHERE subject_id = $1 OR request_id = $2`,
		bootstrapAuditSubject, "bootstrap-proof-integration"); err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `DELETE FROM carlina.sessions WHERE user_id IN (
		SELECT user_id FROM carlina.users WHERE username LIKE 'browser%.admin' OR username IN ('cli.admin', 'browser.cli', 'rollback.admin', 'old.admin', 'attempt.admin', 'verify.admin'))`); err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `TRUNCATE TABLE carlina.bootstrap_sessions, carlina.bootstrap_proofs`); err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `DELETE FROM carlina.users WHERE username LIKE 'browser%.admin' OR username IN ('cli.admin', 'browser.cli', 'rollback.admin', 'old.admin', 'attempt.admin', 'verify.admin')`); err != nil {
		return err
	}
	return transaction.Commit(ctx)
}
