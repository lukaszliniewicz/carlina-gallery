//go:build integration

package source

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
)

// The lock is deliberately retained until the operation has returned. Waiting
// for an object UPDATE would conceal a regression in authority-only denial.
func requireDAVDenialUnderObjectLock(t *testing.T, ctx context.Context, pool *pgxpool.Pool, objectID string, operation func() error) error {
	t.Helper()
	barrier, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = barrier.Rollback(cleanup)
	}()
	var locked string
	if err := barrier.QueryRow(ctx, `SELECT source_object_id::text FROM carlina.source_objects WHERE source_object_id=$1::uuid FOR UPDATE`, objectID).Scan(&locked); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	started := time.Now()
	go func() { done <- operation() }()
	select {
	case err := <-done:
		t.Logf("DAV authority denial completed while object lock held: %s", time.Since(started))
		return err
	case <-time.After(3 * time.Second):
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = barrier.Rollback(cleanup)
		cancel()
		select {
		case <-done:
		case <-time.After(16 * time.Second):
		}
		t.Fatal("DAV authority denial did not finish within three seconds while object lock held")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return nil
}

func assertDAVGrantState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, grantID, want string) int64 {
	t.Helper()
	var grantState, bindingState string
	var grantRevision, bindingRevision int64
	if err := pool.QueryRow(ctx, `SELECT g.state,b.state,g.grant_revision,b.authority_revision
 FROM carlina.source_grants g JOIN carlina.source_bindings b ON b.source_binding_id=g.source_grant_id
 WHERE g.source_grant_id=$1::uuid`, grantID).Scan(&grantState, &bindingState, &grantRevision, &bindingRevision); err != nil {
		t.Fatal(err)
	}
	if grantState != want || bindingState != want || (want != "revoked" && grantRevision != bindingRevision) {
		t.Fatalf("DAV authority state=%s/%s revision=%d/%d, want %s", grantState, bindingState, grantRevision, bindingRevision, want)
	}
	return grantRevision
}

func exerciseScopedDAVRecoveryControls(t *testing.T, ctx context.Context, pool *pgxpool.Pool, coordinator *Coordinator, fixture createGrantBindingLockFixture) {
	t.Helper()
	revision := assertDAVGrantState(t, ctx, pool, fixture.bindingID, "inaccessible")
	// Exact-root replay preserves identity and never restores access. Both the
	// parent root and a selected descendant continue to reserve the root scope.
	replay, err := fixture.sources.createGrant(ctx, fixture.session, CreateGrantInput{ConnectorAccountID: fixture.connectorID, LibraryID: fixture.libraryID, RootPath: "/Existing"}, "denied-root-replay")
	if err != nil || replay.Created || replay.Grant.ID != fixture.bindingID || replay.Grant.State != "inaccessible" {
		t.Fatalf("inaccessible replay=%+v, %v", replay, err)
	}
	for _, root := range []string{"/", "/Existing/Child"} {
		_, err := fixture.sources.createGrant(ctx, fixture.session, CreateGrantInput{ConnectorAccountID: fixture.connectorID, LibraryID: fixture.libraryID, RootPath: root}, "denied-overlap")
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("inaccessible overlap=%v", err)
		}
	}
	if assertDAVGrantState(t, ctx, pool, fixture.bindingID, "inaccessible") != revision {
		t.Fatal("root replay changed inaccessible revision")
	}
	if _, err := fixture.identities.SetMembership(ctx, fixture.adminID, fixture.libraryID, fixture.targetUserID, identity.SetMembershipInput{Role: identity.MembershipRoleManager, LocationPrecision: places.PrecisionCoarse}, "denied-selection-manager"); err != nil {
		t.Fatal(err)
	}
	state, err := coordinator.GetSelection(ctx, fixture.session, fixture.bindingID)
	if err != nil || state.State != "inaccessible" {
		t.Fatalf("denied selection read=%+v, %v", state, err)
	}
	policy, err := coordinator.CreateSelectionPolicy(ctx, fixture.session, fixture.bindingID, CreateSelectionPolicyInput{Definition: SelectionDefinition{Name: "Denied scope controls", DefaultAction: SelectionExclude, CaseMode: SelectionCaseSensitive, Rules: []SelectionRule{{Action: SelectionInclude, Matcher: SelectionMatchExact, Pattern: "/Existing"}}}}, "denied-selection-create")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.PreviewSelection(ctx, fixture.session, fixture.bindingID, PreviewSelectionInput{PolicyID: policy.Policy.ID}); err != nil {
		t.Fatal(err)
	}
	activation, err := coordinator.ActivateSelectionPolicy(ctx, fixture.session, fixture.bindingID, policy.Policy.ID, "denied-selection-activate")
	if err != nil || !activation.Activated {
		t.Fatalf("denied selection activation=%+v, %v", activation, err)
	}
	revision = assertDAVGrantState(t, ctx, pool, fixture.bindingID, "inaccessible")
	step, err := fixture.sources.acquireStep(ctx, fixture.session, fixture.bindingID, "denied-partial")
	if err != nil {
		t.Fatal(err)
	}
	partial, err := fixture.sources.applyStep(ctx, step, []discoveredObject{
		{ExternalID: "bulk-contention-root", IdentityKind: "fileid", Path: step.Directory, Name: "Existing", IsCollection: true},
		{ExternalID: "denied-child", IdentityKind: "fileid", Path: "/Existing/Child", Name: "Child", IsCollection: true},
	}, 0, testDAVBinding{})
	if err != nil || partial.State != "running" {
		t.Fatalf("partial recovery=%+v, %v", partial, err)
	}
	if assertDAVGrantState(t, ctx, pool, fixture.bindingID, "inaccessible") != revision {
		t.Fatal("partial recovery changed revision")
	}
	retry, err := fixture.sources.acquireStep(ctx, fixture.session, fixture.bindingID, "denied-404")
	if err != nil {
		t.Fatal(err)
	}
	if err := coordinator.persistFailure(retry, classifyDAVFailure(nextcloud.ErrDAVNotFound), testDAVBinding{}); err != nil {
		t.Fatal(err)
	}
	if assertDAVGrantState(t, ctx, pool, fixture.bindingID, "inaccessible") != revision {
		t.Fatal("failed recovery changed revision")
	}
	if err := coordinator.persistFailure(step, classifyDAVFailure(nextcloud.ErrUnauthorized), testDAVBinding{}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale scan lease/revision failure=%v", err)
	}
	assertDAVGrantState(t, ctx, pool, fixture.bindingID, "inaccessible")
	// Source revocation remains available while denied. Replaying a deliberately
	// revoked grant is the existing explicit new authority transition.
	if err := coordinator.RevokeGrant(ctx, fixture.session, fixture.bindingID, "denied-revoke"); err != nil {
		t.Fatal(err)
	}
	assertDAVGrantState(t, ctx, pool, fixture.bindingID, "revoked")
	restored, err := fixture.sources.createGrant(ctx, fixture.session, CreateGrantInput{ConnectorAccountID: fixture.connectorID, LibraryID: fixture.libraryID, RootPath: "/Existing"}, "revoked-explicit-replay")
	if err != nil || !restored.Created || restored.Grant.ID != fixture.bindingID {
		t.Fatalf("explicit revoked replay=%+v, %v", restored, err)
	}
	assertDAVGrantState(t, ctx, pool, fixture.bindingID, "active")
}

func exerciseScheduledDAVPublicationFences(t *testing.T, ctx context.Context, pool *pgxpool.Pool, coordinator *Coordinator, fixture createGrantBindingLockFixture) {
	t.Helper()
	revision := assertDAVGrantState(t, ctx, pool, fixture.bindingID, "inaccessible")
	acquire := func() (scanStep, jobs.Job, ScheduledReconcile) {
		if _, err := pool.Exec(ctx, `UPDATE carlina.source_bindings SET next_reconcile_at=clock_timestamp()-interval '1 minute' WHERE source_binding_id=$1::uuid`, fixture.bindingID); err != nil {
			t.Fatal(err)
		}
		scheduled, err := fixture.sources.scheduleReconciliations(ctx, time.Minute, 1)
		if err != nil || scheduled.Created != 1 {
			t.Fatalf("schedule denied DAV=%+v, %v", scheduled, err)
		}
		job, claimed, err := fixture.sources.jobs.ClaimKind(ctx, "source", "source.reconcile", "denied-scheduled-fence")
		if err != nil || !claimed {
			t.Fatalf("claim denied DAV=%t, %v", claimed, err)
		}
		var payload ScheduledReconcile
		if err := json.Unmarshal(job.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		target, err := fixture.sources.resolveDAVScheduledTarget(ctx, payload)
		if err != nil || target.GrantID != fixture.bindingID {
			t.Fatalf("resolve denied DAV=%+v, %v", target, err)
		}
		step, err := fixture.sources.acquireScheduledStep(ctx, job.CurrentLease(), target)
		if err != nil {
			t.Fatal(err)
		}
		return step, job, target
	}
	cancelScan := func(step scanStep) {
		if _, err := pool.Exec(ctx, `UPDATE carlina.source_scans SET state='cancelled',completed_at=clock_timestamp(),lease_token=NULL,lease_expires_at=NULL WHERE scan_id=$1::uuid AND state='running'`, step.ScanID); err != nil {
			t.Fatal(err)
		}
	}
	assertRetired := func(old scanStep) {
		var state, code, connectorState string
		var stamp time.Time
		var lease *string
		if err := pool.QueryRow(ctx, `SELECT state,failure_code,connector_updated_at,lease_token::text FROM carlina.source_scans WHERE scan_id=$1::uuid`, old.ScanID).Scan(&state, &code, &stamp, &lease); err != nil || state != "failed" || code != "connector_credential_changed" || !stamp.Equal(old.ConnectorUpdatedAt) || lease != nil {
			t.Fatalf("retired scheduled scan=%s/%s lease=%v, %v", state, code, lease, err)
		}
		var current bool
		if err := pool.QueryRow(ctx, `SELECT g.reconcile_generation=$2 AND b.reconcile_generation=$2
		 AND g.reconcile_job_id IS NULL AND b.reconcile_job_id IS NULL
		 AND g.next_reconcile_at<=clock_timestamp() AND b.next_reconcile_at<=clock_timestamp()
		 FROM carlina.source_grants g JOIN carlina.source_bindings b ON b.source_binding_id=g.source_grant_id
		 WHERE g.source_grant_id=$1::uuid`, fixture.bindingID, old.Generation+1).Scan(&current); err != nil || !current {
			t.Fatalf("scheduled credential retirement schedule=%t, %v", current, err)
		}
		if err := pool.QueryRow(ctx, `SELECT state FROM carlina.connector_accounts WHERE connector_account_id=$1::uuid`, fixture.connectorID).Scan(&connectorState); err != nil || connectorState != "active" {
			t.Fatalf("scheduled credential retirement denied replacement connector=%s, %v", connectorState, err)
		}
		if assertDAVGrantState(t, ctx, pool, fixture.bindingID, "inaccessible") != revision {
			t.Fatal("scheduled credential retirement changed authority")
		}
	}
	for _, mutation := range []string{"expired", "reclaimed", "cancel_requested"} {
		step, job, _ := acquire()
		current := job
		switch mutation {
		case "expired", "reclaimed":
			if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, job.ID); err != nil {
				t.Fatal(err)
			}
			if mutation == "reclaimed" {
				if _, err := fixture.sources.jobs.ReapExpiredJobs(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET available_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, job.ID); err != nil {
					t.Fatal(err)
				}
				var found bool
				var err error
				current, found, err = fixture.sources.jobs.ClaimKind(ctx, "source", "source.reconcile", "denied-scheduled-reclaimed")
				if err != nil || !found || current.ID != job.ID {
					t.Fatalf("reclaimed job=%s, found=%t, error=%v", current.ID, found, err)
				}
			}
		case "cancel_requested":
			if _, err := fixture.sources.jobs.RequestCancellation(ctx, job.ID); err != nil {
				t.Fatal(err)
			}
		}
		if err := coordinator.persistFailure(step, classifyDAVFailure(nextcloud.ErrUnauthorized), testDAVBinding{}); !errors.Is(err, ErrConflict) {
			t.Fatalf("%s old scheduled401=%v", mutation, err)
		}
		if _, err := fixture.sources.applyStep(ctx, step, []discoveredObject{{ExternalID: "bulk-contention-root", IdentityKind: "fileid", Path: step.Directory, Name: "Existing", IsCollection: true}}, 0, testDAVBinding{}); !errors.Is(err, ErrConflict) {
			t.Fatalf("%s old scheduled completion=%v", mutation, err)
		}
		if assertDAVGrantState(t, ctx, pool, fixture.bindingID, "inaccessible") != revision {
			t.Fatal("stale scheduled worker changed authority revision")
		}
		var connectorState string
		if err := pool.QueryRow(ctx, `SELECT state FROM carlina.connector_accounts WHERE connector_account_id=$1::uuid`, fixture.connectorID).Scan(&connectorState); err != nil || connectorState != "active" {
			t.Fatalf("stale scheduled worker denied connector=%s, %v", connectorState, err)
		}
		if _, err := fixture.sources.jobs.RequestCancellation(ctx, current.ID); err != nil {
			t.Fatal(err)
		}
		if mutation == "expired" {
			if _, err := fixture.sources.jobs.ReapExpiredJobs(ctx); err != nil {
				t.Fatal(err)
			}
		} else if _, err := fixture.sources.jobs.AcknowledgeCancellation(ctx, current.CurrentLease()); err != nil {
			t.Fatal(err)
		}
		cancelScan(step)
	}
	// Hold only the job row while its lease expires. The publication check
	// must sample database time after acquiring that row, rather than reuse
	// a clock witness from before its observed lock wait.
	for _, outcome := range []string{"unauthorized", "success"} {
		step, job, _ := acquire()
		witness := func() string {
			var document string
			if err := pool.QueryRow(ctx, `SELECT jsonb_build_object(
			 'grant',to_jsonb(g),'binding',to_jsonb(b),'connector',to_jsonb(c),'scan',to_jsonb(s),
			 'objects',(SELECT jsonb_agg(to_jsonb(o) ORDER BY o.source_object_id) FROM carlina.source_objects o WHERE o.source_grant_id=g.source_grant_id))::text
			 FROM carlina.source_grants g JOIN carlina.source_bindings b ON b.source_binding_id=g.source_grant_id
			 JOIN carlina.connector_accounts c ON c.connector_account_id=g.connector_account_id
			 JOIN carlina.source_scans s ON s.scan_id=$2::uuid WHERE g.source_grant_id=$1::uuid`, fixture.bindingID, step.ScanID).Scan(&document); err != nil {
				t.Fatal(err)
			}
			return document
		}
		before := witness()
		if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()+interval '2 seconds' WHERE job_id=$1::uuid`, job.ID); err != nil {
			t.Fatal(err)
		}
		barrier, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		release := func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = barrier.Rollback(cleanup)
		}
		defer release()
		var barrierPID int
		var expires time.Time
		if err := barrier.QueryRow(ctx, `SELECT pg_backend_pid(),lease_expires_at FROM carlina.jobs WHERE job_id=$1::uuid FOR UPDATE`, job.ID).Scan(&barrierPID, &expires); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			if outcome == "unauthorized" {
				done <- coordinator.persistFailure(step, classifyDAVFailure(nextcloud.ErrUnauthorized), testDAVBinding{})
			} else {
				_, err := fixture.sources.applyStep(ctx, step, []discoveredObject{{ExternalID: "bulk-contention-root", IdentityKind: "fileid", Path: step.Directory, Name: "Existing", IsCollection: true}}, 0, testDAVBinding{})
				done <- err
			}
		}()
		observed := false
		observationDeadline := time.Now().Add(time.Second)
		for time.Now().Before(observationDeadline) {
			queryCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
			var blocked bool
			var dbNow time.Time
			err := pool.QueryRow(queryCtx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid))),clock_timestamp()`, barrierPID).Scan(&blocked, &dbNow)
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			if blocked {
				if !dbNow.Before(expires) {
					t.Fatal("job lock was not observed before lease expiry")
				}
				observed = true
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !observed {
			t.Fatal("scheduled publication job lock wait was not observed")
		}
		holdDeadline := time.Now().Add(3 * time.Second)
		for {
			queryCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
			var dbNow time.Time
			err := pool.QueryRow(queryCtx, `SELECT clock_timestamp()`).Scan(&dbNow)
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			if !dbNow.Before(expires) {
				break
			}
			if time.Now().After(holdDeadline) {
				t.Fatal("bounded job-lock hold did not cross database expiry")
			}
			time.Sleep(10 * time.Millisecond)
		}
		release()
		select {
		case err := <-done:
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("%s after observed job expiry wait=%v", outcome, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("scheduled publication did not return after expired job lock release")
		}
		if after := witness(); after != before {
			t.Fatalf("%s changed source authority, scan or objects after job expired during lock wait", outcome)
		}
		if _, err := fixture.sources.jobs.RequestCancellation(ctx, job.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.sources.jobs.ReapExpiredJobs(ctx); err != nil {
			t.Fatal(err)
		}
		cancelScan(step)
	}
	// Credential drift while an exact live step is outside the transaction must
	// retire its old success and old401 before either can publish authority.
	for _, outcome := range []string{"success", "unauthorized", "credential_changed"} {
		old, job, _ := acquire()
		if _, err := pool.Exec(ctx, `UPDATE carlina.connector_accounts SET updated_at=updated_at+interval '1 millisecond' WHERE connector_account_id=$1::uuid`, fixture.connectorID); err != nil {
			t.Fatal(err)
		}
		if outcome == "success" {
			if _, err := fixture.sources.applyStep(ctx, old, []discoveredObject{{ExternalID: "bulk-contention-root", IdentityKind: "fileid", Path: old.Directory, Name: "Existing", IsCollection: true}}, 0, testDAVBinding{}); !errors.Is(err, ErrConflict) {
				t.Fatalf("old scheduled credential success=%v", err)
			}
		} else {
			failure := classifyDAVFailure(nextcloud.ErrUnauthorized)
			if outcome == "credential_changed" {
				failure = stepFailure{Code: "connector_credential_changed", Terminal: true}
			}
			if err := coordinator.persistFailure(old, failure, testDAVBinding{}); err != nil {
				t.Fatalf("old scheduled credential %s=%v", outcome, err)
			}
		}
		assertRetired(old)
		fresh, freshJob, _ := acquire()
		if fresh.ScanID == old.ScanID || fresh.Directory != fresh.RootPath || fresh.ConnectorUpdatedAt.Equal(old.ConnectorUpdatedAt) {
			t.Fatal("within-step credential drift inherited old scan proof")
		}
		if _, err := fixture.sources.jobs.RequestCancellation(ctx, freshJob.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.sources.jobs.AcknowledgeCancellation(ctx, freshJob.CurrentLease()); err != nil {
			t.Fatal(err)
		}
		cancelScan(fresh)
		if _, err := fixture.sources.jobs.AcknowledgeCancellation(ctx, job.CurrentLease()); err != nil {
			t.Fatal(err)
		}
	}
	// A released scheduled continuation cannot inherit a replacement credential.
	old, job, target := acquire()
	if _, err := fixture.sources.applyStep(ctx, old, []discoveredObject{
		{ExternalID: "bulk-contention-root", IdentityKind: "fileid", Path: old.Directory, Name: "Existing", IsCollection: true},
		{ExternalID: "scheduled-child", IdentityKind: "fileid", Path: "/Existing/Child", Name: "Child", IsCollection: true},
	}, 0, testDAVBinding{}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.connector_accounts SET updated_at=updated_at+interval '1 millisecond' WHERE connector_account_id=$1::uuid`, fixture.connectorID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.sources.acquireScheduledStep(ctx, job.CurrentLease(), target); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed scheduled credential=%v", err)
	}
	assertRetired(old)
	fresh, freshJob, _ := acquire()
	if fresh.ScanID == old.ScanID || fresh.Directory != fresh.RootPath || fresh.ConnectorUpdatedAt.Equal(old.ConnectorUpdatedAt) {
		t.Fatal("fresh scheduled job inherited prior credential continuation")
	}
	if assertDAVGrantState(t, ctx, pool, fixture.bindingID, "inaccessible") != revision {
		t.Fatal("scheduled retirement restored or advanced authority")
	}
	if _, err := fixture.sources.jobs.RequestCancellation(ctx, freshJob.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.sources.jobs.AcknowledgeCancellation(ctx, freshJob.CurrentLease()); err != nil {
		t.Fatal(err)
	}
	cancelScan(fresh)
	// The retired job remains an old immutable job/scan pair, never a new scan's owner.
	if _, err := fixture.sources.jobs.AcknowledgeCancellation(ctx, job.CurrentLease()); err != nil {
		t.Fatal(err)
	}
}
