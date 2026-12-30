//go:build integration

package source

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// claimSelectionActivationJob creates a real fenced attempt for exactly the
// pending work job, without consuming unrelated source jobs in shared fixtures.
func claimSelectionActivationJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, workID string) (jobs.Lease, SelectionActivationJob) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var lease jobs.Lease
	var attempt int16
	var payload SelectionActivationJob
	err = tx.QueryRow(ctx, `UPDATE carlina.jobs job SET state='running',attempt_count=attempt_count+1,
 lease_owner='selection-activation-integration',lease_token=gen_random_uuid(),lease_expires_at=clock_timestamp()+interval '30 seconds',
 started_at=COALESCE(started_at,clock_timestamp()),updated_at=clock_timestamp()
 FROM carlina.source_selection_activation_work work WHERE work.work_id=$1::uuid AND job.job_id=work.job_id
 AND job.kind='source.selection_activate' AND job.state='queued'
 RETURNING job.job_id::text,job.lease_owner,job.lease_token::text,job.attempt_count,work.work_id::text,work.sequence`, workID).Scan(
		&lease.JobID, &lease.WorkerID, &lease.Token, &attempt, &payload.WorkID, &payload.Sequence)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.job_attempts(job_id,attempt_number,worker_id,lease_token) VALUES($1::uuid,$2,$3,$4::uuid)`, lease.JobID, attempt, lease.WorkerID, lease.Token); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return lease, payload
}

// driveSelectionActivationWork finishes an activation. Each iteration verifies a separately committed <=500-object page and releases
// the binding lock before a newly constructed repository continues the cursor.
func driveSelectionActivationWork(t *testing.T, ctx context.Context, pool *pgxpool.Pool, coordinator *Coordinator,
	session identity.Session, bindingID string, result SelectionActivationResult,
) SelectionActivationResult {
	t.Helper()
	if result.Activation == nil {
		return result
	}
	id := result.Activation.ID
	checks := result.Activation.ChecksCompleted
	for iteration := 0; iteration < 10000; iteration++ {
		lease, payload := claimSelectionActivationJob(t, ctx, pool, id)
		restarted, err := NewRepository(pool)
		if err != nil {
			t.Fatal(err)
		}
		batch, err := restarted.ProcessSelectionActivationBatch(ctx, lease, payload)
		if err != nil {
			t.Fatalf("activation batch %d: %v", iteration, err)
		}
		if batch.ChecksCompleted-checks < 0 || batch.ChecksCompleted-checks > 500 {
			t.Fatalf("unbounded committed page: %d -> %d", checks, batch.ChecksCompleted)
		}
		checks = batch.ChecksCompleted
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT source_binding_id FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE NOWAIT`, bindingID); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("binding lock retained across batches: %v", err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if batch.State == "completed" {
			state, err := coordinator.GetSelection(ctx, session, bindingID)
			if err != nil {
				t.Fatal(err)
			}
			var document []byte
			if err := pool.QueryRow(ctx, `SELECT evaluation FROM carlina.source_selection_activation_work WHERE work_id=$1::uuid`, id).Scan(&document); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(document, &result.Evaluation); err != nil {
				t.Fatal(err)
			}
			result.State = state
			result.Activation = state.Activation
			result.Activated = true
			return result
		}
	}
	t.Fatal("activation exceeded finite fixture batch budget")
	return SelectionActivationResult{}
}

func TestResumableSelectionActivationPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 6, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	fixture := newCreateGrantBindingLockFixture(t, ctx, pool)
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET role='manager' WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.libraryID, fixture.targetUserID); err != nil {
		t.Fatal(err)
	}
	assertSelectionActivationAuthorityLocks(t, ctx, pool, fixture)
	coordinator := &Coordinator{repository: fixture.sources}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.source_objects(source_binding_id,source_grant_id,connector_account_id,library_id,external_id,identity_kind,path,name,media_type,etag,content_length)
 SELECT $1::uuid,$1::uuid,$2::uuid,$3::uuid,'activation-'||number,'fileid','/Existing/photo-'||number||'.jpg','photo-'||number||'.jpg','image/jpeg','v1',1
 FROM generate_series(1,50001) number`, fixture.bindingID, fixture.connectorID, fixture.libraryID); err != nil {
		t.Fatal(err)
	}
	faulty, err := coordinator.CreateSelectionPolicy(ctx, fixture.session, fixture.bindingID, CreateSelectionPolicyInput{Definition: SelectionDefinition{Name: "Fault", DefaultAction: SelectionExclude, CaseMode: SelectionCaseSensitive}}, "selection-activation-fault")
	if err != nil {
		t.Fatal(err)
	}
	assertSelectionActivationLatePageRollback(t, ctx, pool, coordinator, fixture.session, fixture.bindingID, faulty.Policy.ID)
	policy, err := coordinator.CreateSelectionPolicy(ctx, fixture.session, fixture.bindingID, CreateSelectionPolicyInput{Definition: SelectionDefinition{Name: "Async exclude", DefaultAction: SelectionExclude, CaseMode: SelectionCaseSensitive, Rules: []SelectionRule{{Action: SelectionInclude, Matcher: SelectionMatchExact, Pattern: "/photo-50001.jpg"}}}}, "selection-activation-policy")
	if err != nil {
		t.Fatal(err)
	}
	before, err := coordinator.GetSelection(ctx, fixture.session, fixture.bindingID)
	if err != nil {
		t.Fatal(err)
	}
	start := func() SelectionActivationResult {
		result, err := coordinator.ActivateSelectionPolicy(ctx, fixture.session, fixture.bindingID, policy.Policy.ID, "selection-activation-start", nil)
		if err != nil || result.Activation == nil || result.Activated {
			t.Fatalf("start=%+v error=%v", result, err)
		}
		return result
	}
	result := start()
	assertSelectionActivationIntentImmutable(t, ctx, pool, result.Activation.ID)

	replay := start()
	if result.Activation.ID != replay.Activation.ID {
		t.Fatal("pending activation replay created different work")
	}
	lease, payload := claimSelectionActivationJob(t, ctx, pool, result.Activation.ID)
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, lease.JobID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.sources.ProcessSelectionActivationBatch(ctx, lease, payload); !errors.Is(err, jobs.ErrLeaseLost) {
		t.Fatalf("expired lease=%v", err)
	}
	// ClaimKind owns expired-lease retry; no new activation queue/reaper is used.

	var job jobs.Job
	var found bool
	for attempt := 0; attempt < 150; attempt++ {
		job, found, err = fixture.sources.jobs.ClaimKind(ctx, "source", selectionActivationJobKind, "selection-activation-restarted")
		if err != nil || found {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || !found {
		t.Fatalf("reclaim found=%t error=%v", found, err)
	}
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	batch, err := fixture.sources.ProcessSelectionActivationBatch(ctx, job.CurrentLease(), payload)
	if err != nil || batch.ChecksCompleted != 500 {
		t.Fatalf("first batch=%+v error=%v", batch, err)
	}
	result.Activation.ChecksCompleted = batch.ChecksCompleted
	current, err := coordinator.GetSelection(ctx, fixture.session, fixture.bindingID)
	if err != nil || current.ActivePolicy.ID != before.ActivePolicy.ID || current.SelectionGeneration != before.SelectionGeneration {
		t.Fatalf("early authority switch=%+v error=%v", current, err)
	}
	var oldVisible int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_objects object
 JOIN carlina.source_bindings binding ON binding.source_binding_id=object.source_binding_id
 JOIN carlina.source_selection_decisions decision ON decision.source_object_id=object.source_object_id AND decision.policy_id=binding.active_policy_id
 WHERE object.source_binding_id=$1::uuid AND object.state='active' AND object.mutation_state='active' AND decision.action='include'`, fixture.bindingID).Scan(&oldVisible); err != nil || oldVisible != 50001 {
		t.Fatalf("pre-flip current selection visibility=%d error=%v", oldVisible, err)
	}
	// Production writers lock the binding. Insert an object below the persisted
	// UUID cursor and rename an already-decided object while keeping that order.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT source_binding_id FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, fixture.bindingID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.source_objects(source_object_id,source_binding_id,source_grant_id,connector_account_id,library_id,external_id,identity_kind,path,name,media_type,etag,content_length)
 VALUES('00000000-0000-4000-8000-000000000001',$1::uuid,$1::uuid,$2::uuid,$3::uuid,'activation-lower','fileid','/Existing/lower.jpg','lower.jpg','image/jpeg','v1',1)`, fixture.bindingID, fixture.connectorID, fixture.libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.source_objects SET path='/Existing/renamed.jpg',name='renamed.jpg' WHERE source_object_id=(SELECT decision.source_object_id FROM carlina.source_selection_decisions decision JOIN carlina.source_objects object USING(source_object_id) WHERE policy_id=$1::uuid AND object.path<>'/Existing/photo-50001.jpg' ORDER BY decision.source_object_id LIMIT 1)`, policy.Policy.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	result = driveSelectionActivationWork(t, ctx, pool, coordinator, fixture.session, fixture.bindingID, result)
	if _, err := coordinator.CancelSelectionActivation(ctx, fixture.session, fixture.bindingID, result.Activation.ID, "cancel-after-flip"); !errors.Is(err, ErrConflict) {
		t.Fatalf("cancel after flip=%v", err)
	}

	if result.State.ActivePolicy.ID != policy.Policy.ID || result.State.SelectionGeneration != before.SelectionGeneration+1 || result.Activation.Passes < 2 {
		t.Fatalf("completed selection=%+v", result)
	}
	if result.Evaluation != (SelectionEvaluation{Included: 1, Excluded: 50001, Changed: 50001, Hidden: 50001, Evaluated: 50002}) {
		t.Fatalf("evaluation=%+v", result.Evaluation)
	}
	var missing int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_objects object LEFT JOIN carlina.source_selection_decisions decision ON decision.source_object_id=object.source_object_id AND decision.policy_id=$2::uuid WHERE object.source_binding_id=$1::uuid AND (decision.source_object_id IS NULL OR decision.normalized_path<>substring(object.path FROM length('/Existing')+1))`, fixture.bindingID, policy.Policy.ID).Scan(&missing); err != nil || missing != 0 {
		t.Fatalf("current candidate coverage missing=%d error=%v", missing, err)
	}
	t.Run("cancel and authority fences", func(t *testing.T) {
		target := before.ActivePolicy.ID
		startPending := func() SelectionActivationResult {
			value, err := coordinator.ActivateSelectionPolicy(ctx, fixture.session, fixture.bindingID, target, "selection-activation-fence", nil)
			if err != nil || value.Activation == nil {
				t.Fatalf("start fence=%+v error=%v", value, err)
			}
			return value
		}
		cancelled := startPending()
		state, err := coordinator.CancelSelectionActivation(ctx, fixture.session, fixture.bindingID, cancelled.Activation.ID, "selection-activation-cancel")
		if err != nil || state.Activation.State != "cancelled" {
			t.Fatalf("cancel=%+v error=%v", state, err)
		}
		if _, err := coordinator.CancelSelectionActivation(ctx, fixture.session, fixture.bindingID, cancelled.Activation.ID, "selection-activation-cancel-replay"); err != nil {
			t.Fatal(err)
		}

		exhausted := startPending()
		exhaustedLease, _ := claimSelectionActivationJob(t, ctx, pool, exhausted.Activation.ID)
		if _, err := fixture.sources.jobs.Fail(ctx, exhaustedLease, jobs.Failure{Code: "source.selection_activation_exhausted", Retryable: false}); err != nil {
			t.Fatal(err)
		}
		if recovered, err := fixture.sources.RecoverSelectionActivations(ctx, 10); err != nil || recovered != 1 {
			t.Fatalf("terminal recovery=%d error=%v", recovered, err)
		}
		recoveredState, err := coordinator.GetSelection(ctx, fixture.session, fixture.bindingID)
		if err != nil || recoveredState.Activation.State != "failed" || recoveredState.ActivePolicy.ID != policy.Policy.ID {
			t.Fatalf("terminal recovery state=%+v error=%v", recoveredState, err)
		}
		deadline := startPending()
		deadlineLease, deadlinePayload := claimSelectionActivationJob(t, ctx, pool, deadline.Activation.ID)
		previousClock := fixture.sources.now
		fixture.sources.now = func() time.Time { return deadline.Activation.CreatedAt.Add(61 * time.Minute) }
		_, deadlineErr := fixture.sources.ProcessSelectionActivationBatch(ctx, deadlineLease, deadlinePayload)
		fixture.sources.now = previousClock
		if !errors.Is(deadlineErr, ErrConflict) {
			t.Fatalf("preparation deadline=%v", deadlineErr)
		}
		if _, err := fixture.sources.FailSelectionActivation(ctx, deadlineLease, jobs.Failure{Code: "source.selection_activation_stale", Retryable: false}); err != nil {
			t.Fatal(err)
		}
		drift := startPending()
		lease, payload := claimSelectionActivationJob(t, ctx, pool, drift.Activation.ID)
		authorityTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := authorityTx.Exec(ctx, `SELECT source_binding_id FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, fixture.bindingID); err != nil {
			_ = authorityTx.Rollback(ctx)
			t.Fatal(err)
		}
		if _, err := authorityTx.Exec(ctx, `UPDATE carlina.source_bindings SET authority_revision=authority_revision+1 WHERE source_binding_id=$1::uuid`, fixture.bindingID); err != nil {
			_ = authorityTx.Rollback(ctx)
			t.Fatal(err)
		}
		if _, err := authorityTx.Exec(ctx, `UPDATE carlina.source_grants SET grant_revision=grant_revision+1 WHERE source_grant_id=$1::uuid`, fixture.bindingID); err != nil {
			_ = authorityTx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := authorityTx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.sources.ProcessSelectionActivationBatch(ctx, lease, payload); !errors.Is(err, ErrConflict) {
			t.Fatalf("ABA authority drift=%v", err)
		}
		if _, err := fixture.sources.FailSelectionActivation(ctx, lease, jobs.Failure{Code: "source.selection_activation_stale", Retryable: false}); err != nil {
			t.Fatal(err)
		}
		lost := startPending()
		lease, payload = claimSelectionActivationJob(t, ctx, pool, lost.Activation.ID)
		if _, err := pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='test.revoked' WHERE session_id=$1::uuid`, fixture.session.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.sources.ProcessSelectionActivationBatch(ctx, lease, payload); !errors.Is(err, ErrForbidden) {
			t.Fatalf("lost session=%v", err)
		}
		if _, err := fixture.sources.FailSelectionActivation(ctx, lease, jobs.Failure{Code: "source.selection_activation_stale", Retryable: false}); err != nil {
			t.Fatal(err)
		}
	})
	t.Logf("selection activation qualified %d objects over %d passes", result.Evaluation.Evaluated, result.Activation.Passes)
}

func assertSelectionActivationIntentImmutable(t *testing.T, ctx context.Context, pool *pgxpool.Pool, workID string) {
	t.Helper()
	for _, assignment := range []string{
		"work_id=gen_random_uuid()", "source_binding_id=gen_random_uuid()", "policy_id=gen_random_uuid()", "previous_policy_id=gen_random_uuid()",
		"expected_selection_generation=expected_selection_generation+1", "expected_authority_revision=expected_authority_revision+1",
		"actor_user_id=gen_random_uuid()", "actor_session_id=gen_random_uuid()", "request_id=request_id||'-changed'", "created_at=created_at+interval '1 second'",
	} {
		_, err := pool.Exec(ctx, `UPDATE carlina.source_selection_activation_work SET `+assignment+` WHERE work_id=$1::uuid`, workID)
		var databaseError *pgconn.PgError
		if !errors.As(err, &databaseError) || databaseError.Code != "55000" {
			t.Fatalf("intent mutation %s error=%v", assignment, err)
		}
	}
}

// Other work retains membership SHARE before binding SHARE, while
// credential replacement obtains connector UPDATE before credential UPDATE.
func assertSelectionActivationAuthorityLocks(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture createGrantBindingLockFixture) {
	t.Helper()
	t.Run("activation permits the permission witnesses of other work", func(t *testing.T) {
		other, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer other.Rollback(ctx) //nolint:errcheck
		if _, err := other.Exec(ctx, `SELECT user_id FROM carlina.library_memberships WHERE library_id=$1::uuid AND user_id=$2::uuid FOR SHARE`, fixture.libraryID, fixture.targetUserID); err != nil {
			t.Fatal(err)
		}
		activation, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer activation.Rollback(ctx) //nolint:errcheck
		bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := fixture.sources.lockProcessingSelection(bounded, activation, fixture.session, fixture.bindingID)
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			_ = other.Rollback(ctx)
			cancel()
			<-done
			t.Fatal("activation permission locks conflict with the membership SHARE of other work")
		}
		// The helper retains binding UPDATE until its caller commits, so the
		// binding SHARE of the other work finishes immediately after that release.
		queryDone := make(chan error, 1)
		go func() {
			_, err := other.Exec(bounded, `SELECT source_binding_id FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR SHARE`, fixture.bindingID)
			queryDone <- err
		}()
		if err := activation.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-queryDone; err != nil {
			t.Fatal(err)
		}
		if err := other.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("activation leaves credential free while waiting for connector", func(t *testing.T) {
		replacement, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer replacement.Rollback(ctx) //nolint:errcheck
		if _, err := replacement.Exec(ctx, `SELECT connector_account_id FROM carlina.connector_accounts WHERE connector_account_id=$1::uuid FOR UPDATE`, fixture.connectorID); err != nil {
			t.Fatal(err)
		}
		activation, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer activation.Rollback(ctx) //nolint:errcheck
		var pid int32
		if err := activation.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := fixture.sources.lockProcessingSelection(bounded, activation, fixture.session, fixture.bindingID)
			done <- err
		}()
		// Observe the real connector wait rather than relying on scheduler timing.
		blocked := false
		for attempt := 0; attempt < 100; attempt++ {
			if err := pool.QueryRow(ctx, `SELECT COALESCE(wait_event_type='Lock',FALSE) FROM pg_stat_activity WHERE pid=$1`, pid).Scan(&blocked); err != nil {
				_ = replacement.Rollback(ctx)
				cancel()
				<-done
				t.Fatal(err)
			}
			if blocked {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !blocked {
			_ = replacement.Rollback(ctx)
			cancel()
			<-done
			t.Fatal("activation did not reach the connector lock barrier")
		}
		// A helper that takes credential SHARE before connector SHARE makes this
		// fail with lock_not_available and reproduces the former lock cycle.
		_, credentialErr := replacement.Exec(ctx, `SELECT credential_id FROM carlina.connector_credentials WHERE connector_account_id=$1::uuid AND secret_kind='app_password' AND state='active' ORDER BY credential_id LIMIT 1 FOR UPDATE NOWAIT`, fixture.connectorID)
		if err := replacement.Rollback(ctx); err != nil {
			cancel()
			<-done
			t.Fatal(err)
		}
		helperErr := <-done
		if credentialErr != nil {
			t.Fatalf("credential held before connector authority: %v", credentialErr)
		}
		if helperErr != nil {
			t.Fatalf("activation helper after replacement release: %v", helperErr)
		}
	})
}

// Whoever only adds photos can leave folders out while they add their own, also if it was
// there before with so many photos that this takes effect later. By then they may have
// lost the right to add photos.
func TestAContributorAddsAFolderWithManyPhotosAgain(t *testing.T) {
	for _, photos := range []int{selectionActivationPage, selectionActivationPage + 1} {
		t.Run(strconv.Itoa(photos), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 6, ConnectTimeout: 5 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			fixture := newCreateGrantBindingLockFixture(t, ctx, pool)
			addManyPhotos(t, pool, fixture.libraryID, photos)
			if err := fixture.identities.RevokeNextcloudConnector(ctx, fixture.session, fixture.connectorID, "test"); err != nil {
				t.Fatal(err)
			}
			testsupport.Exec(t, pool, `UPDATE carlina.connector_accounts SET state = 'active', revoked_at = NULL WHERE connector_account_id = $1::uuid`, fixture.connectorID)
			if err := insertCreateGrantBindingLockCredential(ctx, pool, fixture.connectorID); err != nil {
				t.Fatal(err)
			}
			if _, err := fixture.sources.createGrant(ctx, fixture.session, CreateGrantInput{ConnectorAccountID: fixture.connectorID, LibraryID: fixture.libraryID, RootPath: "/Existing",
				Selection: &SelectionDefinition{Name: "Folders", DefaultAction: SelectionExclude, CaseMode: SelectionCaseSensitive}}, "test"); err != nil {
				t.Fatal(err)
			}
			var work string
			if err := pool.QueryRow(ctx, `SELECT COALESCE((SELECT work_id::text FROM carlina.source_selection_activation_work WHERE state = 'queued'), '')`).Scan(&work); err != nil {
				t.Fatal(err)
			}
			if later := photos > selectionActivationPage; later != (work != "") {
				t.Fatalf("the choice takes effect later: %t, want %t", work != "", later)
			}
			role := func(role string) {
				t.Helper()
				testsupport.Exec(t, pool, `UPDATE carlina.library_memberships SET role = $3 WHERE library_id = $1::uuid AND user_id = $2::uuid`, fixture.libraryID, fixture.targetUserID, role)
			}
			for state := "queued"; work != "" && state != "completed"; {
				lease, payload := claimSelectionActivationJob(t, ctx, pool, work)
				role("viewer")
				if _, err := fixture.sources.ProcessSelectionActivationBatch(ctx, lease, payload); !errors.Is(err, ErrForbidden) {
					t.Fatalf("the choice of somebody who adds nothing any more: %v", err)
				}
				role("contributor")
				batch, err := fixture.sources.ProcessSelectionActivationBatch(ctx, lease, payload)
				if err != nil {
					t.Fatal(err)
				}
				state = batch.State
			}
			var chosen SelectionAction
			var left int
			if err := pool.QueryRow(ctx, `
				SELECT policy.default_action, (SELECT count(*) FROM carlina.source_selection_decisions AS decision WHERE decision.policy_id = policy.policy_id AND decision.action = 'exclude')
				FROM carlina.source_bindings AS binding JOIN carlina.source_selection_policies AS policy ON policy.policy_id = binding.active_policy_id
				WHERE binding.source_binding_id = $1::uuid`, fixture.bindingID).Scan(&chosen, &left); err != nil {
				t.Fatal(err)
			}
			if chosen != SelectionExclude || left != photos {
				t.Errorf("the rules %s and leave %d photos out, want %d", chosen, left, photos)
			}
		})
	}
}

func addManyPhotos(t *testing.T, pool *pgxpool.Pool, libraryID string, count int) {
	t.Helper()
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.source_objects (source_binding_id, source_grant_id, connector_account_id, library_id, external_id, identity_kind, path, name, media_type, etag, content_length)
		SELECT binding.source_binding_id, source_grant.source_grant_id, source_grant.connector_account_id, binding.library_id, 'many-' || number, 'fileid',
			'/Existing/many-' || number || '.jpg', 'many-' || number || '.jpg', 'image/jpeg', 'v1', 1
		FROM carlina.source_bindings AS binding JOIN carlina.source_grants AS source_grant ON source_grant.source_grant_id = binding.nextcloud_source_grant_id, generate_series(1, $2::int) AS number
		WHERE binding.library_id = $1::uuid`, libraryID, count)
}

// The entry in the log is done when the rules from before take effect, and not when
// somebody stops them on their way.
func TestTakingBackTheRulesOfManyPhotos(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 6, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	fixture := newCreateGrantBindingLockFixture(t, ctx, pool)
	coordinator := &Coordinator{repository: fixture.sources}
	testsupport.Exec(t, pool, `UPDATE carlina.library_memberships SET role = 'manager' WHERE library_id = $1::uuid`, fixture.libraryID)
	addManyPhotos(t, pool, fixture.libraryID, selectionActivationPage+1)
	if _, err := pool.Exec(ctx, `
		WITH session AS (UPDATE carlina.sessions SET kind = 'program' WHERE session_id = $1::uuid RETURNING session_id)
		INSERT INTO carlina.programs (session_id, name, scopes) SELECT session_id, 'Example', '{import}' FROM session`, fixture.session.ID); err != nil {
		t.Fatal(err)
	}
	log := func() (entries, open int, done bool) {
		t.Helper()
		if err := pool.QueryRow(ctx, `
			SELECT count(*), (SELECT count(*) FROM carlina.change_log_undo JOIN carlina.change_log USING (change_id) WHERE session_id = $1::uuid), COALESCE(bool_and(undone_at IS NOT NULL), FALSE)
			FROM carlina.change_log WHERE session_id = $1::uuid`, fixture.session.ID).Scan(&entries, &open, &done); err != nil {
			t.Fatal(err)
		}
		return entries, open, done
	}
	before, err := coordinator.GetSelection(ctx, fixture.session, fixture.bindingID)
	if err != nil {
		t.Fatal(err)
	}
	nothing, err := coordinator.CreateSelectionPolicy(ctx, fixture.session, fixture.bindingID, CreateSelectionPolicyInput{
		Definition: SelectionDefinition{Name: "Folders", DefaultAction: SelectionExclude, CaseMode: SelectionCaseSensitive}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	activate := func(ctx context.Context, policyID string) SelectionActivationResult {
		t.Helper()
		result, err := coordinator.ActivateSelectionPolicy(ctx, fixture.session, fixture.bindingID, policyID, "test", nil)
		if err != nil || result.Activation == nil || result.Activated {
			t.Fatalf("the rules take effect at once: %+v, %v", result, err)
		}
		return result
	}
	driveSelectionActivationWork(t, ctx, pool, coordinator, fixture.session, fixture.bindingID, activate(ctx, nothing.Policy.ID))
	if entries, open, done := log(); entries != 1 || open != 1 || done {
		t.Fatalf("after the change, the log has %d entries, %d can be taken back, done %t", entries, open, done)
	}

	var id string
	var text []byte
	if err := pool.QueryRow(ctx, `SELECT change_id::text, undo.change FROM carlina.change_log JOIN carlina.change_log_undo AS undo USING (change_id) WHERE session_id = $1::uuid`, fixture.session.ID).Scan(&id, &text); err != nil {
		t.Fatal(err)
	}
	var step changelog.SettingStep
	if err := json.Unmarshal(text, &step); err != nil {
		t.Fatal(err)
	}
	back := changelog.TakingBack(ctx, id, step)
	stopped := activate(back, before.ActivePolicy.ID)
	if _, err := coordinator.CancelSelectionActivation(ctx, fixture.session, fixture.bindingID, stopped.Activation.ID, "test"); err != nil {
		t.Fatal(err)
	}
	if entries, open, done := log(); entries != 1 || open != 1 || done {
		t.Errorf("after somebody stops it, the log has %d entries, %d can be taken back, done %t", entries, open, done)
	}

	// Somebody has chosen the rules from before, and then takes the entry back as well.
	chosen, same := activate(ctx, before.ActivePolicy.ID), activate(back, before.ActivePolicy.ID)
	if chosen.Activation.ID != same.Activation.ID {
		t.Errorf("the same rules are on their way twice")
	}
	another := changelog.TakingBack(ctx, "00000000-0000-4000-8000-000000000001", step)
	if _, err := coordinator.ActivateSelectionPolicy(another, fixture.session, fixture.bindingID, before.ActivePolicy.ID, "test", nil); !errors.Is(err, ErrConflict) {
		t.Errorf("another entry, while one is being taken back: %v", err)
	}
	driveSelectionActivationWork(t, ctx, pool, coordinator, fixture.session, fixture.bindingID, same)
	if entries, open, done := log(); entries != 1 || open != 0 || !done {
		t.Errorf("in the end, the log has %d entries, %d can be taken back, done %t", entries, open, done)
	}
}
